// Package relay is Hopper's core. It connects a sender's upload to a
// receiver's download, streams the bytes from one to the other without saving
// them, and lets either side pick up again after a dropped connection. It works
// on its own on a home network. A public server adds limits and used-link
// storage through the plug-in points in options.go, without this package
// knowing where they come from.
package relay

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"mime"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	defaultIdle         = 2 * time.Minute
	defaultMaxTransfers = 20

	// maxWait is how long a sender may wait for a receiver to show up.
	maxWait = 10 * time.Minute

	// heartbeatEvery is how often we check that a waiting sender is still
	// connected. See waitForReceiver for why we have to ask.
	heartbeatEvery = 5 * time.Second

	// keepOutcome is how long we remember an ID after its transfer has ended.
	// See record.
	keepOutcome = time.Hour

	// drainTime is how long we go on reading an upload that we have refused.
	// See refuseUpload.
	drainTime = time.Second
)

// The ways a transfer can fail. Giving each one a name lets other code check
// which failure occurred without comparing message text.
var (
	errSenderLeft   = errors.New("sender disconnected")
	errReceiverLeft = errors.New("receiver disconnected")
	errSenderIdle   = errors.New("upload stalled")
	errReceiverIdle = errors.New("download stalled")
	errFileTooLarge = errors.New("file exceeds server size limit")
	errNoReceiver   = errors.New("no receiver arrived in time")
	errWaitReceiver = errors.New("waiting for the receiver to reconnect")
	errResumeWait   = errors.New("resume wait expired")
	errPauseLimit   = errors.New("transfer paused too many times")
	errStopping     = errors.New("server is shutting down")
)

// validID describes the IDs we accept. ^ and $ make the pattern cover the whole
// ID, not just some part of it.
var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Messages that both handlers use.
const (
	badID            = "ID must be 1 to 64 letters, digits, - or _"
	needHTTP11       = "HTTP/1.1 or newer is required"
	tooManyTransfers = "too many transfers from this IP"
	refusedID        = "this ID is in use or was used before, choose a new one"
)

// GET /status/{id} reports these states. See resume.go for the transitions.
const (
	stateWaiting = "waiting" // no receiver yet
	stateSending = "sending" // a receiver has claimed it, and bytes are moving
	statePaused  = "paused"  // a connection dropped and can still be replaced

	// The final states.
	stateDelivered = "delivered" // every byte was passed on
	stateFailed    = "failed"    // receiver left, a stall occurred or the file was too big
	stateCancelled = "cancelled" // the sender left before the end
	stateExpired   = "expired"   // no receiver came in time
	stateStopped   = "stopped"   // the server was shutting down
)

// finalState picks the final state that fits the way a transfer ended.
func finalState(err error) string {
	switch err {
	case nil:
		return stateDelivered
	case errReceiverLeft, errSenderIdle, errReceiverIdle, errFileTooLarge, errResumeWait, errPauseLimit:
		return stateFailed
	case errNoReceiver:
		return stateExpired
	case errStopping:
		return stateStopped
	default:
		return stateCancelled
	}
}

// transfer is one file on its way from a sender to a receiver.
type transfer struct {
	id     string
	name   string     // file name offered to the receiver, already made safe
	size   int64      // in bytes, or -1 if the sender did not say
	client netip.Addr // which client sent it (see Guard), used to return the slot

	started   time.Time
	first     *uploadAttempt // read and cleared under the relay lock
	resumable bool
	keyHash   [sha256.Size]byte
	etag      string
	parts     bool
	meta      string // encrypted file details, used only on the receive page

	// claimed is closed when a receiver takes this transfer. A channel that
	// only gets closed, never sent to, is Go's usual "it happened" signal.
	claimed chan struct{}
}

// record is what the relay knows about one ID.
//
// Think of a cloakroom ticket. Once the coat has been handed over, the ticket is
// marked as used, and nobody can hang up another coat with it. We keep the used
// ticket for an hour, for two reasons. The sender can still ask how it went, and
// a browser that repeats an upload by itself cannot bring a used link back to
// life.
type record struct {
	state    string
	transfer *transfer // nil once the transfer has ended, to free its memory
	bytes    int64     // position in the current download
	furthest int64     // highest position any download response accepted
	pauses   int
	pause    *transferPause
	upload   *uploadAttempt
	download *downloadWriter
	attempt  int64 // highest upload attempt number accepted from the sender
}

// Relay introduces senders to receivers. Its name starts with a capital letter,
// so main and the internet package can use it; lower-case names stay inside
// this package.
type Relay struct {
	// net/http gives every connection its own goroutine (a lightweight thread
	// managed by Go). Requests on one connection are handled one after another,
	// but different connections are handled at the same time, so many handlers
	// may want the map at the same moment. Go maps break if two goroutines
	// change them at once. A mutex is a lock only one goroutine can hold: lock
	// it, use the map, unlock it.
	//
	// The habit is to put the mutex directly above what it protects.
	mu             sync.Mutex
	records        map[string]*record // by ID
	active         int                // transfers waiting, sending, or paused
	activeByClient map[netip.Addr]int
	closing        bool // set by Stop: the server is shutting down

	stopping <-chan struct{} // closed when the server begins to shut down

	idle         time.Duration
	maxTransfers int
	maxFileSize  int64
	encrypt      bool
	linkBase     string

	// Set only for a public server; see Options.
	guard        Guard
	maxPerClient int
	outcomes     Outcomes

	// Copies of the constants above. They are fields so that tests can use
	// much shorter times.
	maxWait        time.Duration
	heartbeatEvery time.Duration
	keepOutcome    time.Duration
	resumeWait     time.Duration
	maxPauses      int
}

// newRelay makes a relay with the defaults. New in options.go adjusts it;
// the tests use it directly and then change the fields they need.
func newRelay(stopping <-chan struct{}) *Relay {
	return &Relay{
		records:        make(map[string]*record),
		activeByClient: make(map[netip.Addr]int),
		stopping:       stopping,
		idle:           defaultIdle,
		maxTransfers:   defaultMaxTransfers,
		maxWait:        maxWait,
		heartbeatEvery: heartbeatEvery,
		keepOutcome:    keepOutcome,
		resumeWait:     defaultResumeWait,
		maxPauses:      maxResumePauses,
	}
}

// add checks the ID and both slot limits under the same lock. Requests
// arriving together cannot claim more slots than either limit allows.
func (rl *Relay) add(t *transfer, attempt int64) int {
	rl.mu.Lock()
	defer rl.mu.Unlock() // defer runs this when the function returns, on any path

	if rl.records[t.id] != nil || rl.usedState(t.id) != "" {
		return http.StatusConflict
	}
	if rl.closing {
		return http.StatusServiceUnavailable
	}
	if rl.maxFileSize > 0 && t.size > rl.maxFileSize {
		return http.StatusRequestEntityTooLarge
	}
	if rl.maxPerClient > 0 && rl.activeByClient[t.client] >= rl.maxPerClient {
		return http.StatusTooManyRequests
	}
	if rl.active >= rl.maxTransfers {
		return http.StatusServiceUnavailable
	}
	rl.records[t.id] = &record{state: stateWaiting, transfer: t, attempt: attempt}
	rl.active++
	rl.activeByClient[t.client]++
	return http.StatusOK
}

// giveUp ends a transfer that is still waiting. It reports false, and changes
// nothing, if a receiver has just taken it.
func (rl *Relay) giveUp(id string, reason error) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if rec := rl.records[id]; rec == nil || rec.state != stateWaiting {
		return false
	}
	rl.end(id, reason)
	return true
}

// end writes down how a transfer ended, and keeps that note for a while. The
// caller must hold the lock.
func (rl *Relay) end(id string, err error) {
	rec := rl.records[id]
	t := rec.transfer
	rec.releasePause(err)
	client := t.client
	rl.active--
	rl.activeByClient[client]--
	if rl.activeByClient[client] == 0 {
		delete(rl.activeByClient, client)
	}
	if !t.started.IsZero() {
		logEnd(t, rec.bytes, t.started, err)
	}
	state := finalState(err)
	if rl.outcomes != nil && !rl.closing {
		rl.outcomes.Save(id, state) // so the link stays used after a restart
	}

	rl.records[id] = &record{state: state}
	// AfterFunc is like setting an alarm: it runs our function later, in its own
	// goroutine. Every note gets its own alarm, so old ones never pile up.
	time.AfterFunc(rl.keepOutcome, func() {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		delete(rl.records, id)
	})
}

// peek looks an ID up and changes nothing, so it can be called any number of
// times. state is empty if the ID is unknown. t is nil if there is no transfer,
// or if it has ended.
func (rl *Relay) peek(id string) (t *transfer, state string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rec := rl.records[id]
	if rec == nil {
		return nil, rl.usedState(id)
	}
	return rec.transfer, rec.state
}

// handleSend serves PUT /send/{id}. The request body is the file.
func (rl *Relay) handleSend(w http.ResponseWriter, r *http.Request) {
	if len(r.Header.Values("Content-Range")) != 0 {
		rl.handlePart(w, r)
		return
	}
	if !rl.allow("upload", w, r) {
		return
	}
	// HTTP/1.0 has no "102" replies, which waitForReceiver depends on. It is
	// from 1996, and every current client speaks HTTP/1.1 or newer.
	if !r.ProtoAtLeast(1, 1) {
		refuseUpload(w, needHTTP11, http.StatusHTTPVersionNotSupported)
		return
	}

	id := r.PathValue("id")
	if !validID.MatchString(id) {
		refuseUpload(w, badID, http.StatusBadRequest)
		return
	}

	query := r.URL.Query()
	key := r.Header.Get(resumeKeyHeader)
	keyHash, validKey := hashResumeKey(key)
	number, validNumber := uploadNumber(r.Header.Values(uploadAttemptHeader))
	if query.Has("offset") {
		offset, validOffset := byteOffset(query.Get("offset"))
		if validKey && validNumber && validOffset && len(query["offset"]) == 1 {
			span := uploadSpan{offset: offset, length: r.ContentLength}
			if attempt := rl.resumeUpload(r.Context(), id, keyHash, span, number); attempt != nil {
				sent, err := rl.sendBody(w, r, attempt)
				replyToSender(w, sent, err)
				return
			}
		}
		refuseUpload(w, "this upload cannot resume at the requested offset", http.StatusConflict)
		return
	}
	if !validNumber {
		refuseUpload(w, "invalid upload attempt number", http.StatusBadRequest)
		return
	}
	if key != "" && !validKey {
		if _, state := rl.peek(id); state != "" {
			refuseUpload(w, refusedID, http.StatusConflict)
		} else {
			refuseUpload(w, "invalid resume key", http.StatusBadRequest)
		}
		return
	}

	rl.startUpload(w, r, id, keyHash, validKey, number, uploadSpan{length: r.ContentLength})
}

func (rl *Relay) startUpload(w http.ResponseWriter, r *http.Request, id string, keyHash [sha256.Size]byte, validKey bool, number int64, span uploadSpan) {
	size := span.length
	if span.isPart() {
		size = span.total
	}
	meta, valid := uploadMetadata(r.Header)
	if !valid || (meta != "" && (!validKey || size < 16)) {
		refuseUpload(w, "invalid encrypted metadata or upload size", http.StatusBadRequest)
		return
	}
	name := encryptedFileName
	if meta == "" {
		name = safeFileName(r.URL.Query().Get("name"))
	}
	attempt := newUploadAttempt()
	t := &transfer{
		id:        id,
		name:      name,
		size:      size,
		client:    rl.clientKey(r),
		started:   time.Now(),
		first:     attempt,
		resumable: validKey && size > 0,
		keyHash:   keyHash,
		claimed:   make(chan struct{}),
		parts:     span.isPart(),
		meta:      meta,
	}
	if t.resumable {
		t.etag = newETag()
	}
	switch rl.add(t, number) {
	case http.StatusConflict:
		refuseUpload(w, refusedID, http.StatusConflict)
		return
	case http.StatusRequestEntityTooLarge:
		refuseUpload(w, errFileTooLarge.Error(), http.StatusRequestEntityTooLarge)
		return
	case http.StatusTooManyRequests:
		w.Header().Set("Cache-Control", "no-store")
		refuseUpload(w, tooManyTransfers, http.StatusTooManyRequests)
		return
	case http.StatusServiceUnavailable:
		refuseUpload(w, "too many transfers right now", http.StatusServiceUnavailable)
		return
	}

	// If waiting failed, end the transfer and tell the sender why. But a receiver
	// may have claimed it at that very moment. Then giveUp reports false, and we
	// carry on, because the receiver is counting on us.
	if err := rl.waitForReceiver(w, r, t); err != nil && rl.giveUp(id, err) {
		replyToSender(w, 0, err)
		return
	}

	sent, err := rl.sendBody(w, r, attempt)
	replyToSender(w, sent, err)
}

// waitForReceiver blocks until a receiver claims t, and then returns nil. It
// returns an error if there is a reason to stop waiting first.
func (rl *Relay) waitForReceiver(w http.ResponseWriter, r *http.Request, t *transfer) error {
	timeout := time.After(rl.maxWait)
	heartbeat := time.NewTicker(rl.heartbeatEvery)
	defer heartbeat.Stop()
	control := http.NewResponseController(w)

	for {
		// select waits until one of these channels is ready and runs its case.
		// If several are ready at once, Go picks one of them at random.
		select {
		case <-t.claimed:
			return nil

		case <-heartbeat.C:
			// While an upload is sitting unread, Go cannot notice that the
			// sender has gone. So we write to them now and then: status 102
			// means "still working on it", and clients ignore it. If the
			// sender is gone the write fails, and net/http then cancels the
			// request's context, which triggers the next case. It can take two
			// heartbeats, as the first write after they left may still succeed.
			control.SetWriteDeadline(time.Now().Add(rl.idle))
			w.WriteHeader(http.StatusProcessing)
			control.SetWriteDeadline(time.Time{})

		case <-r.Context().Done():
			// A context tells running code when to give up. Each request has
			// one, and it is cancelled when the client's connection is lost.
			return errSenderLeft

		case <-timeout:
			return errNoReceiver

		case <-rl.stopping:
			return errStopping
		}
	}
}

// replyToSender ends the sender's request with a status that fits the outcome.
func replyToSender(w http.ResponseWriter, sent int64, err error) {
	switch err {
	case nil:
		fmt.Fprintf(w, "sent %d bytes\n", sent)
	case errNoReceiver, errSenderIdle:
		refuseUpload(w, err.Error(), http.StatusRequestTimeout)
	case errFileTooLarge:
		refuseUpload(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errStopping:
		refuseUpload(w, err.Error(), http.StatusServiceUnavailable)
	case errReceiverLeft, errReceiverIdle, errPauseLimit:
		refuseUpload(w, err.Error(), http.StatusBadGateway)
	case errWaitReceiver:
		refuseUpload(w, err.Error(), http.StatusFailedDependency)
	default:
		// The upload broke off, so most likely nobody is there to read this.
		refuseUpload(w, "upload was cut short", http.StatusBadRequest)
	}
}

// refuseUpload sends an error to a sender whose file we have not read, or not
// to the end.
func refuseUpload(w http.ResponseWriter, message string, status int) {
	// Normally net/http reads the rest of a small upload before it replies, so
	// that the connection can be used for another request. A sender that is
	// holding bytes back would then never see our reply. "Connection: close"
	// gives up the connection, so the reply goes out first.
	w.Header().Set("Connection", "close")

	// After the reply, net/http still reads a little of the upload. That is
	// useful: closing a connection with unread bytes in it can destroy a reply
	// that is still on its way. The deadline keeps that reading short.
	http.NewResponseController(w).SetReadDeadline(time.Now().Add(drainTime))

	http.Error(w, message, status)
}

// handleReceive serves GET /d/{id}. The response body is the file.
func (rl *Relay) handleReceive(w http.ResponseWriter, r *http.Request) {
	// A 404 turns into a file as soon as a sender arrives, and back into a 404
	// once the file has been taken. So no browser or proxy may keep a copy of
	// any reply, good or bad, to answer a later request with.
	w.Header().Set("Cache-Control", "no-store")

	// A "GET" route also matches HEAD, which asks for the headers only. That
	// must not use up the transfer, so refuse it.
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "use GET to download", http.StatusMethodNotAllowed)
		return
	}

	// In HTTP/1.0, the end of a file of unknown size is marked only by closing
	// the connection. A broken transfer closes it too, so the receiver could
	// not tell half a file from a whole one. Refuse before taking the transfer.
	if !r.ProtoAtLeast(1, 1) {
		http.Error(w, needHTTP11, http.StatusHTTPVersionNotSupported)
		return
	}

	id := r.PathValue("id")
	if !validID.MatchString(id) {
		http.Error(w, badID, http.StatusBadRequest)
		return
	}
	download := &downloadWriter{
		response:    w,
		control:     http.NewResponseController(w),
		idle:        rl.idle,
		advance:     func(n int64) { rl.advance(id, n) },
		interrupted: make(chan struct{}),
		done:        make(chan struct{}),
	}
	defer close(download.done)
	d, code := rl.claimDownload(r, id, download)
	if code == http.StatusRequestedRangeNotSatisfiable {
		if d.file.size >= 0 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", d.file.size))
		}
		http.Error(w, "this byte range is unavailable", code)
		return
	}
	if code == http.StatusNotFound {
		http.Error(w, "no sender is waiting with this ID", http.StatusNotFound)
		return
	}
	attempt := d.first
	if d.pause != nil {
		var err error
		attempt, err = rl.waitForUpload(r, d.file, d.pause, download)
		if err != nil {
			http.Error(w, err.Error(), http.StatusRequestTimeout)
			return
		}
	}

	t := d.file
	header := w.Header()
	header.Set("Content-Type", "application/octet-stream") // plain bytes: save, do not display
	header.Set("X-Content-Type-Options", "nosniff")        // and do not guess a type either
	header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": t.name}))
	if t.size >= 0 {
		// Knowing the size, the receiver's client can show progress, and can
		// tell when a download ended too early.
		header.Set("Content-Length", strconv.FormatInt(t.size-d.offset, 10))
	}
	if t.resumable {
		header.Set("Accept-Ranges", "bytes")
		header.Set("ETag", t.etag)
	}
	if d.partial {
		// 206 tells the browser to append this part to the bytes it kept.
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", d.offset, t.size-1, t.size))
		w.WriteHeader(http.StatusPartialContent)
	}

	if err := rl.receiveBody(r, t, download, attempt, d.offset); err != nil {
		// A normal return would tell net/http that the response is complete.
		// Panicking with this special value is the documented way to make it
		// drop the connection instead, so the client reports a failed download.
		// net/http catches the panic: the server keeps running.
		panic(http.ErrAbortHandler)
	}
}

// logTag gives a transfer a short name for the log. The ID itself must stay out
// of the log, because it is the secret part of the link: whoever reads it could
// take the file. SHA-256 works in one direction only. The same ID always gives the
// same tag, but nobody can work out a random ID from its tag.
func logTag(id string) string {
	hash := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%x", hash[:4]) // 4 bytes make 8 hexadecimal digits
}

// logEnd writes the closing log line of a transfer.
func logEnd(t *transfer, bytes int64, started time.Time, err error) {
	outcome := "complete"
	if err != nil {
		outcome = err.Error()
	}
	duration := time.Since(started).Round(time.Millisecond)
	log.Printf("transfer: tag=%s bytes=%d duration=%s outcome=%q", logTag(t.id), bytes, duration, outcome)
}

// reservedName matches names that Windows keeps for devices, such as NUL or
// COM1. They are reserved with any extension too, so NUL.txt is just as bad.
// (?i) makes the pattern ignore upper and lower case.
var reservedName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|(com|lpt)[1-9¹²³]) *(\.|$)`)

// safeFileName turns the name a sender asked for into one that is safe to offer
// to the receiver. The sender could be anyone, so a name like "../../secrets"
// must not be able to point at another folder on the receiver's computer.
func safeFileName(name string) string {
	// Keep only what follows the last slash. Windows also uses backslashes, and
	// the two people may be on different systems, so always look for both.
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}

	// Drop invisible characters and those Windows does not allow in file names.
	// strings.Map calls the function for each character; -1 means "leave out".
	name = strings.Map(func(c rune) rune {
		if !unicode.IsPrint(c) || strings.ContainsRune(`<>:"|?*`, c) {
			return -1
		}
		return c
	}, name)

	// Windows ignores dots and spaces at the end of a name. Trimming them also
	// turns "." and ".." into an empty name.
	name = strings.TrimRight(name, ". ")
	name = strings.TrimLeft(name, " ")
	if name == "" {
		return "download"
	}
	if reservedName.MatchString(name) {
		return "_" + name
	}
	return name
}
