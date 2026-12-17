package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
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

// The ways a transfer can fail. Giving each one a name lets other code test
// for it with errors.Is instead of comparing message text.
var (
	errSenderLeft   = errors.New("sender disconnected")
	errReceiverLeft = errors.New("receiver disconnected")
	errNoReceiver   = errors.New("no receiver arrived in time")
	errStopping     = errors.New("server is shutting down")
)

// validID describes the IDs we accept. ^ and $ make the pattern cover the whole
// ID, not just some part of it.
var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Messages that both handlers use.
const (
	badID      = "ID must be 1 to 64 letters, digits, - or _"
	needHTTP11 = "HTTP/1.1 or newer is required"
)

// The states of a transfer. It only ever moves forward: from waiting to sending
// to one of the final states, or from waiting straight to a final state.
// GET /status/{id} reports these words, and send.js knows them too.
const (
	stateWaiting = "waiting" // no receiver yet
	stateSending = "sending" // a receiver has claimed it, and bytes are moving

	// The final states.
	stateDelivered = "delivered" // every byte was passed on
	stateFailed    = "failed"    // the receiver left before the end
	stateCancelled = "cancelled" // the sender left before the end
	stateExpired   = "expired"   // no receiver came in time
	stateStopped   = "stopped"   // the server was shutting down
)

// finalState picks the final state that fits the way a transfer ended.
func finalState(err error) string {
	switch {
	case err == nil:
		return stateDelivered
	case errors.Is(err, errReceiverLeft):
		return stateFailed
	case errors.Is(err, errNoReceiver):
		return stateExpired
	case errors.Is(err, errStopping):
		return stateStopped
	default:
		return stateCancelled
	}
}

// transfer is one file on its way from a sender to a receiver.
type transfer struct {
	id   string
	name string // file name offered to the receiver, already made safe
	size int64  // in bytes, or -1 if the sender did not say

	// The two ends of one pipe. Bytes written to writer come out of reader.
	// A pipe stores nothing: each Write waits until a Read has taken the
	// bytes. So a slow receiver slows the sender down, and memory use stays
	// small however big the file is. Both ends are safe to use from different
	// goroutines.
	writer *io.PipeWriter
	reader *io.PipeReader

	// claimed is closed when a receiver takes this transfer. A channel that
	// only gets closed, never sent to, is Go's usual "it happened" signal.
	claimed chan struct{}

	// received carries the final result from the receiver's handler to the
	// sender's: nil if every byte was passed on. It has room for one value, so
	// the receiver's handler can leave its result and go, without waiting for
	// the sender's handler to pick it up.
	received chan error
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
}

// relay introduces senders to receivers.
type relay struct {
	// net/http gives every connection its own goroutine (a lightweight thread
	// managed by Go). Requests on one connection are handled one after another,
	// but different connections are handled at the same time, so many handlers
	// may want the map at the same moment. Go maps break if two goroutines
	// change them at once. A mutex is a lock only one goroutine can hold: lock
	// it, use the map, unlock it.
	//
	// The habit is to put the mutex directly above what it protects.
	mu      sync.Mutex
	records map[string]*record // by ID

	stopping <-chan struct{} // closed when the server begins to shut down

	// Copies of the constants above. They are fields so that tests can use
	// much shorter times.
	maxWait        time.Duration
	heartbeatEvery time.Duration
	keepOutcome    time.Duration
}

func newRelay(stopping <-chan struct{}) *relay {
	return &relay{
		records:        make(map[string]*record),
		stopping:       stopping,
		maxWait:        maxWait,
		heartbeatEvery: heartbeatEvery,
		keepOutcome:    keepOutcome,
	}
}

// The next six methods are the only code that touches the map. Each holds the
// lock for a moment, never while waiting for the network.

// add puts a new transfer on the list. It reports false if the ID is in use or
// was used in the last hour.
func (rl *relay) add(t *transfer) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock() // defer runs this when the function returns, on any path

	if _, exists := rl.records[t.id]; exists {
		return false
	}
	rl.records[t.id] = &record{state: stateWaiting, transfer: t}
	return true
}

// take finds a waiting transfer and marks it as sending in one locked step. If
// two receivers ask for the same ID at once, only one can get it. The other gets
// nil.
func (rl *relay) take(id string) *transfer {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rec := rl.records[id] // nil if the ID is not in the map
	if rec == nil || rec.state != stateWaiting {
		return nil
	}
	rec.state = stateSending
	close(rec.transfer.claimed)
	return rec.transfer
}

// giveUp ends a transfer that is still waiting. It reports false, and changes
// nothing, if a receiver has just taken it.
func (rl *relay) giveUp(id string, reason error) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if rl.records[id].state != stateWaiting {
		return false
	}
	rl.end(id, reason)
	return true
}

// finish ends a transfer that a receiver took. err is nil if all went well.
func (rl *relay) finish(id string, err error) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.end(id, err)
}

// end writes down how a transfer ended, and keeps that note for a while. The
// caller must hold the lock.
func (rl *relay) end(id string, err error) {
	rl.records[id] = &record{state: finalState(err)}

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
func (rl *relay) peek(id string) (t *transfer, state string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rec := rl.records[id]
	if rec == nil {
		return nil, ""
	}
	return rec.transfer, rec.state
}

// handleSend serves PUT /send/{id}. The request body is the file.
func (rl *relay) handleSend(w http.ResponseWriter, r *http.Request) {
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

	reader, writer := io.Pipe()
	t := &transfer{
		id:       id,
		name:     safeFileName(r.URL.Query().Get("name")),
		size:     r.ContentLength,
		writer:   writer,
		reader:   reader,
		claimed:  make(chan struct{}),
		received: make(chan error, 1),
	}
	if !rl.add(t) {
		refuseUpload(w, "this ID is in use or was used before, choose a new one", http.StatusConflict)
		return
	}

	started := time.Now()
	log.Printf("transfer start: tag=%s size=%d", logTag(id), t.size)

	// If waiting failed, end the transfer and tell the sender why. But a receiver
	// may have claimed it at that very moment. Then giveUp reports false, and we
	// carry on, because the receiver is counting on us.
	if err := rl.waitForReceiver(w, r, t); err != nil && rl.giveUp(id, err) {
		logEnd(t, 0, started, err)
		replyToSender(w, 0, err)
		return
	}

	started = time.Now() // from here on, count sending time and not waiting time
	sent, err := sendBody(w, r, t)
	rl.finish(id, err)
	logEnd(t, sent, started, err)
	replyToSender(w, sent, err)
}

// waitForReceiver blocks until a receiver claims t, and then returns nil. It
// returns an error if there is a reason to stop waiting first.
func (rl *relay) waitForReceiver(w http.ResponseWriter, r *http.Request, t *transfer) error {
	timeout := time.After(rl.maxWait)
	heartbeat := time.NewTicker(rl.heartbeatEvery)
	defer heartbeat.Stop()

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
			w.WriteHeader(http.StatusProcessing)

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

// sendBody copies the upload into the pipe and returns the number of bytes
// copied. It returns a nil error only if all of them were passed on to the
// receiver's connection.
func sendBody(w http.ResponseWriter, r *http.Request, t *transfer) (int64, error) {
	// The copying runs in its own goroutine, because it can get stuck: if the
	// sender pauses, it waits for bytes that may never come. This function
	// stays free to notice that the receiver has left, and to stop the copying.
	var sent int64
	copied := make(chan struct{})
	go func() {
		defer close(copied)

		// io.Copy moves the data through a small buffer. The pipe holds it back
		// until the receiver has taken each piece, so bytes do not pile up.
		n, err := io.Copy(t.writer, r.Body)
		sent = n

		// Copy fails if the receiver closed the pipe (errReceiverLeft) or if
		// the upload broke off. Label the second kind, but keep the details.
		if err != nil && !errors.Is(err, errReceiverLeft) {
			err = fmt.Errorf("%w: %v", errSenderLeft, err)
		}

		// Closing the pipe tells the receiver that no more bytes will come.
		// With a nil error they see a normal end of file. With any other error
		// they see that error, so half a file is never mistaken for a whole one.
		t.writer.CloseWithError(err)
	}()

	// The receiver's handler reports exactly once, however the transfer ends.
	// If the upload broke off, it learns that from the pipe and reports it here.
	err := <-t.received
	if err != nil {
		// The goroutine may still be waiting for the sender's next bytes. A
		// deadline of "now" makes that read fail at once.
		http.NewResponseController(w).SetReadDeadline(time.Now())
	}

	// Always wait for the goroutine: it uses r.Body, which is only valid until
	// the handler returns. After this line it is also safe to read sent.
	<-copied
	return sent, err
}

// replyToSender ends the sender's request with a status that fits the outcome.
func replyToSender(w http.ResponseWriter, sent int64, err error) {
	switch {
	case err == nil:
		fmt.Fprintf(w, "sent %d bytes\n", sent)
	case errors.Is(err, errNoReceiver):
		refuseUpload(w, err.Error(), http.StatusRequestTimeout)
	case errors.Is(err, errStopping):
		refuseUpload(w, err.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, errReceiverLeft):
		refuseUpload(w, err.Error(), http.StatusBadGateway)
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
func (rl *relay) handleReceive(w http.ResponseWriter, r *http.Request) {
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
	t := rl.take(id)
	if t == nil {
		http.Error(w, "no sender is waiting with this ID", http.StatusNotFound)
		return
	}

	header := w.Header()
	header.Set("Content-Type", "application/octet-stream") // plain bytes: save, do not display
	header.Set("X-Content-Type-Options", "nosniff")        // and do not guess a type either
	header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": t.name}))
	if t.size >= 0 {
		// Knowing the size, the receiver's client can show progress, and can
		// tell when a download ended too early.
		header.Set("Content-Length", strconv.FormatInt(t.size, 10))
	}

	err := receiveBody(w, r, t)
	t.received <- err
	if err != nil {
		// A normal return would tell net/http that the response is complete.
		// Panicking with this special value is the documented way to make it
		// drop the connection instead, so the client reports a failed download.
		// net/http catches the panic: the server keeps running.
		panic(http.ErrAbortHandler)
	}
}

// receiveBody copies the file out of the pipe into the response.
func receiveBody(w http.ResponseWriter, r *http.Request, t *transfer) error {
	// If the sender pauses, the copy below waits inside the pipe and would not
	// notice that the receiver has left. But the receiver's context is cancelled
	// when they disconnect. AfterFunc calls our function at that moment, and
	// closing the pipe ends the wait. stop removes the hook when we are done.
	stop := context.AfterFunc(r.Context(), func() {
		t.reader.CloseWithError(errReceiverLeft)
	})
	defer stop()

	n, err := io.Copy(w, t.reader)
	if n == t.size {
		// The receiver was given every byte. They may disconnect right after the
		// last one, before we see the end of the pipe. That is not a failure.
		err = nil
	}
	if err == nil {
		// net/http collects small writes in a buffer. Flush sends what is left
		// in it, so a failure shows up here and not after we reported success.
		err = http.NewResponseController(w).Flush()
	}

	// An error that did not come from the sender's end means that the receiver
	// has left.
	if err != nil && !errors.Is(err, errSenderLeft) {
		err = errReceiverLeft
	}

	// Closing our end makes the sender's next Write fail, so their upload stops
	// instead of waiting forever for someone to read it.
	t.reader.CloseWithError(err)
	return err
}

// logTag gives a transfer a short name for the log. The ID itself must stay out
// of the log, because it is the secret part of the link: whoever reads it could
// take the file. SHA-256 works in one direction only. The same ID always gives the
// same tag, so the lines of one transfer can be matched up, but nobody can work
// out a random ID from its tag.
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
	log.Printf("transfer end: tag=%s bytes=%d duration=%s outcome=%q", logTag(t.id), bytes, duration, outcome)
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
