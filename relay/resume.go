package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	defaultResumeWait   = 10 * time.Minute
	maxResumePauses     = 20
	resumeKeyHeader     = "Hopper-Resume-Key"
	uploadAttemptHeader = "Hopper-Upload-Attempt"
	waitingForSender    = "sender"
	waitingForReceiver  = "receiver"
)

// A transfer owns one slot, even when neither HTTP request is running.
//
//	waiting -> sending -> delivered
//	           sending -> between parts -> sending (matching PUT)
//	           sending or between parts -> paused (sender) -> sending (matching PUT)
//	           sending or any open wait -> paused (receiver) -> paused (sender) (returning GET)
//
// A newer keyed PUT or a GET with a matching If-Range can move an attached
// connection through the same pause, even before its regular timeout.
// While paused, a timeout or too many disconnects can end the transfer.
// The relay's mutex guards every transition, so only one request can replace
// the missing side. A pause also gives an open download a signal to wait on.
type transferPause struct {
	waitingFor string
	between    bool // a clean part boundary, still reported as "sending"
	timer      *time.Timer
	ready      chan struct{}
	// Set before ready closes, so the waiting handler can safely read them.
	next *uploadAttempt
	err  error
}

func (rec *record) releasePause(err error) {
	if p := rec.pause; p != nil {
		p.timer.Stop()
		p.err = err
		close(p.ready)
		rec.pause = nil
	}
}

// pauseTransfer starts a new wait after a disconnect. The caller holds rl.mu.
func (rl *Relay) pauseTransfer(rec *record, side string, reason error) error {
	if rec.pauses >= rl.maxPauses {
		rl.end(rec.transfer.id, errPauseLimit)
		return errPauseLimit
	}
	rec.releasePause(reason)
	rec.pauses++
	rec.state = statePaused
	p := &transferPause{waitingFor: side, ready: make(chan struct{})}
	rec.pause = p
	rl.setResumeTimer(rec, p)
	return nil
}

func (rl *Relay) setResumeTimer(rec *record, p *transferPause) {
	id := rec.transfer.id
	p.timer = time.AfterFunc(rl.resumeWait, func() {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		// The alarm might already have begun when a reconnect stopped it.
		// Check that this is still the same pause before ending anything.
		if rl.records[id] == rec && rec.pause == p {
			rl.end(id, errResumeWait)
		}
	})
}

// Leave the GET open between parts. If the next PUT goes missing, give the
// sender the same resume window it would get after a dropped connection.
func (rl *Relay) waitBetweenParts(rec *record) *transferPause {
	p := &transferPause{waitingFor: waitingForSender, between: true, ready: make(chan struct{})}
	rec.pause = p
	id := rec.transfer.id
	p.timer = time.AfterFunc(rl.idle, func() {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		if rl.records[id] != rec || rec.pause != p {
			return
		}
		if rec.pauses >= rl.maxPauses {
			rl.end(id, errPauseLimit)
			return
		}
		rec.pauses++
		rec.state = statePaused
		p.between = false
		rl.setResumeTimer(rec, p)
	})
	return p
}

func hashResumeKey(key string) ([sha256.Size]byte, bool) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(key)
	if err != nil || len(raw) != 16 {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(raw), true
}

// The ETag stays with this one file transfer. Using a fresh, quoted value
// lets a browser use If-Range to check that a resumed download belongs to
// the same file, even if someone reuses the ID after its record expires.
func newETag() string {
	var tag [16]byte
	rand.Read(tag[:])
	return fmt.Sprintf(`"%x"`, tag)
}

// byteOffset accepts decimal byte positions without a sign.
func byteOffset(text string) (int64, bool) {
	n, err := strconv.ParseUint(text, 10, 63)
	return int64(n), err == nil
}

// An omitted number is for clients that only resume an already paused transfer.
func uploadNumber(values []string) (int64, bool) {
	if len(values) == 0 {
		return 0, true
	}
	number, valid := byteOffset(values[0])
	return number, len(values) == 1 && valid && number > 0
}

func (rl *Relay) resumeUpload(ctx context.Context, id string, keyHash [sha256.Size]byte, span uploadSpan, number int64) *uploadAttempt {
	attempt, old := rl.claimUpload(id, keyHash, span, number, true)
	if old != nil {
		select {
		case <-old:
			// The download now knows exactly where the old copy stopped.
			// Do not interrupt another PUT that already claimed that pause.
			attempt, _ = rl.claimUpload(id, keyHash, span, number, false)
		case <-ctx.Done():
		}
	}
	return attempt
}

func (rl *Relay) claimUpload(id string, keyHash [sha256.Size]byte, span uploadSpan, number int64, replace bool) (*uploadAttempt, <-chan struct{}) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rec := rl.records[id]
	if rec == nil || rec.transfer == nil || !rec.transfer.resumable {
		return nil, nil
	}
	t := rec.transfer
	// Compare all bytes of the hashes, so timings do not reveal how much
	// of a guessed key matches. The link itself is shared with the receiver.
	if subtle.ConstantTimeCompare(t.keyHash[:], keyHash[:]) != 1 ||
		!span.matches(t, rec.bytes) ||
		(number != 0 && number <= rec.attempt) {
		return nil, nil
	}
	if replace && number > rec.attempt && rec.upload != nil {
		// Wake the download, even if the old sender's socket still looks
		// connected. Its verdict also interrupts any blocked upload read.
		rec.upload.writer.CloseWithError(errSenderLeft)
		return nil, rec.upload.done
	}
	if rec.pause == nil || rec.pause.waitingFor != waitingForSender || span.offset != rec.bytes {
		return nil, nil
	}
	attempt := newUploadAttempt()
	rec.upload = attempt
	rec.attempt = max(rec.attempt, number)
	rec.pause.next = attempt
	rec.state = stateSending
	rec.releasePause(nil)
	return attempt, nil
}

func (s uploadSpan) matches(t *transfer, delivered int64) bool {
	if s.isPart() {
		return t.parts && s.total == t.size && s.offset == delivered &&
			(s.meta == "" || s.meta == t.meta)
	}
	return !t.parts && s.offset < t.size && s.length == t.size-s.offset
}

type downloadClaim struct {
	file    *transfer
	offset  int64
	partial bool
	first   *uploadAttempt
	pause   *transferPause
	old     <-chan struct{} // wait for a replaced GET before claiming its place
}

func (rl *Relay) claimDownload(r *http.Request, id string, writer *downloadWriter) (downloadClaim, int) {
	d, code := rl.take(id, r.Header, writer, true)
	if d.old != nil {
		select {
		case <-d.old:
			return rl.take(id, r.Header, writer, false)
		case <-r.Context().Done():
			return downloadClaim{}, http.StatusNotFound
		}
	}
	return d, code
}

// take claims the first download, or the vacant receiver side of a pause.
// Invalid ranges leave the transfer as it was, so the browser can try again.
func (rl *Relay) take(id string, headers http.Header, writer *downloadWriter, replace bool) (downloadClaim, int) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rec := rl.records[id]
	if rec == nil || rec.transfer == nil {
		return downloadClaim{}, http.StatusNotFound
	}
	d := downloadClaim{file: rec.transfer}
	if rec.state == stateWaiting {
		// Clients sometimes send Range on their first request. Give them
		// the whole live stream, including the headers for a later resume.
		rec.state = stateSending
		d.first = d.file.first
		d.file.first = nil
		rec.upload = d.first
		rec.download = writer
		close(d.file.claimed)
		return d, http.StatusOK
	}

	returning := rec.pause != nil && rec.pause.waitingFor == waitingForReceiver
	ranges, validators := headers.Values("Range"), headers.Values("If-Range")
	matches := d.file.etag != "" && len(validators) == 1 && validators[0] == d.file.etag
	// A mismatched If-Range asks for the full file, like a GET without Range.
	if len(ranges) != 0 && (len(validators) == 0 || matches) {
		offset, valid := downloadOffset(ranges)
		if !d.file.resumable || !valid || offset >= d.file.size || offset > rec.furthest {
			return d, http.StatusRequestedRangeNotSatisfiable
		}
		if !returning {
			if !replace || !matches || rec.download == nil {
				return d, http.StatusRequestedRangeNotSatisfiable
			}
			rec.download.interrupt()
			if rec.upload != nil {
				rec.upload.reader.CloseWithError(errReceiverLeft)
			}
			d.old = rec.download.done
			return d, http.StatusOK
		}
		d.offset, d.partial = offset, true
	}
	if !returning {
		return d, http.StatusNotFound
	}
	// The sender needs to start at the byte the browser still has.
	// Use the rest of this pause's time for the sender to reconnect.
	rec.bytes = d.offset
	rec.pause.waitingFor = waitingForSender
	rec.download = writer
	d.pause = rec.pause
	return d, http.StatusOK
}

// Hopper can stream just one range: "send me everything from byte M on".
func downloadOffset(ranges []string) (int64, bool) {
	if len(ranges) != 1 {
		return 0, false
	}
	text, hasPrefix := strings.CutPrefix(ranges[0], "bytes=")
	number, hasSuffix := strings.CutSuffix(text, "-")
	offset, valid := byteOffset(number)
	return offset, valid && hasPrefix && hasSuffix
}

func (rl *Relay) waitForUpload(r *http.Request, t *transfer, p *transferPause, download *downloadWriter) (*uploadAttempt, error) {
	select {
	case <-p.ready:
	case <-r.Context().Done():
		rl.endDownloadWait(t, p, errReceiverLeft)
	case <-download.interrupted:
		rl.endDownloadWait(t, p, errReceiverLeft)
	case <-rl.stopping:
		rl.endDownloadWait(t, p, errStopping)
	}
	// If a PUT arrived at the same moment, it owns the next pipe. Let the
	// download handler close that pipe too, so the new PUT gets a verdict.
	<-p.ready
	return p.next, p.err
}

func (rl *Relay) endDownloadWait(t *transfer, p *transferPause, reason error) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rec := rl.records[t.id]
	if rec == nil || rec.pause != p {
		return
	}
	if reason == errStopping {
		rl.end(t.id, reason)
		return
	}
	rec.download = nil
	rl.pauseTransfer(rec, waitingForReceiver, reason)
}

func (rl *Relay) advance(id string, n int64) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rec := rl.records[id]
	rec.bytes += n
	rec.furthest = max(rec.furthest, rec.bytes)
}

// The download reports the result of each pipe. By then, all the writes
// from that pipe are accounted for, so a new PUT can start at an exact byte.
func (rl *Relay) finishAttempt(id string, err error) (next *transferPause, senderErr error) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rec := rl.records[id]
	if rec.upload != nil {
		defer close(rec.upload.done)
		rec.upload = nil
	}
	if rec.download != nil && rec.download.stopped() {
		err = errReceiverLeft
	}
	if err == nil && rec.transfer.parts && rec.bytes < rec.transfer.size {
		return rl.waitBetweenParts(rec), nil
	}
	if rec.transfer.resumable {
		switch err {
		case errSenderLeft, errSenderIdle:
			if pauseErr := rl.pauseTransfer(rec, waitingForSender, err); pauseErr != nil {
				return nil, pauseErr
			}
			return rec.pause, err
		case errReceiverLeft, errReceiverIdle:
			rec.download = nil
			if pauseErr := rl.pauseTransfer(rec, waitingForReceiver, err); pauseErr != nil {
				return nil, pauseErr
			}
			return nil, errWaitReceiver
		}
	}
	rl.end(id, err)
	return nil, err
}
