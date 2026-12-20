package relay

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// Each PUT gets its own pipe. Closing it wakes the download, which can switch
// to a fresh pipe after a pause without closing the download response itself.
type uploadAttempt struct {
	reader   *io.PipeReader
	writer   *io.PipeWriter
	done     chan struct{} // closed once the download accounts for this pipe
	received chan error
	bytes    int64 // set by the download before it sends the verdict
}

func newUploadAttempt() *uploadAttempt {
	reader, writer := io.Pipe()
	return &uploadAttempt{reader: reader, writer: writer, done: make(chan struct{}), received: make(chan error, 1)}
}

// sendBody waits for the receiver's verdict as well as the end of this PUT.
func (rl *Relay) sendBody(w http.ResponseWriter, r *http.Request, a *uploadAttempt) (int64, error) {
	body := r.Body
	if rl.maxFileSize > 0 && r.ContentLength < 0 {
		// A chunked upload gives us no size up front. MaxBytesReader passes
		// through at most the limit and reports an error if there is more.
		body = http.MaxBytesReader(w, body, rl.maxFileSize)
	}
	upload := &uploadReader{body: body, control: http.NewResponseController(w), idle: rl.idle}

	// A read can get stuck waiting for the sender. Run the copy in its own
	// goroutine so this handler can hear from the receiver and stop that read
	// right away if the receiver leaves.
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, err := io.Copy(a.writer, upload)
		a.writer.CloseWithError(err)
	}()

	err := <-a.received
	if err != nil {
		upload.interrupt()
	}
	// Wait for the copier even on failure. net/http can close r.Body after
	// the handler returns, so the goroutine must finish using it first.
	<-copied
	return a.bytes, err
}

type uploadReader struct {
	body    io.Reader
	control *http.ResponseController
	idle    time.Duration

	// Keep interrupt and Read's deadline changes in order. A read starting
	// just after an interrupt must never give itself more time.
	mu          sync.Mutex
	interrupted bool
}

func (u *uploadReader) setDeadline(deadline time.Time) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.interrupted {
		return errReceiverLeft
	}
	return u.control.SetReadDeadline(deadline)
}

func (u *uploadReader) interrupt() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.interrupted = true
	u.control.SetReadDeadline(time.Now())
}

func (u *uploadReader) Read(p []byte) (int, error) {
	// A deadline is a time when an unfinished network operation fails.
	// Each read gets a fresh deadline, so a large file can take much longer
	// than the idle limit as long as bytes keep arriving. A zero time clears
	// it. While the pipe waits for the receiver, the write deadline takes over.
	if err := u.setDeadline(time.Now().Add(u.idle)); err != nil {
		return 0, errSenderLeft
	}
	n, err := u.body.Read(p)
	u.setDeadline(time.Time{})

	var tooLarge *http.MaxBytesError
	switch {
	case err == nil || err == io.EOF:
		return n, err
	case errors.As(err, &tooLarge):
		return n, errFileTooLarge
	case timedOut(err):
		return n, errSenderIdle
	default:
		return n, errSenderLeft
	}
}

// receiveBody stays with one HTTP response while its upload attempts come and
// go. The headers go out once, even if the sender stalls before the first byte.
func (rl *Relay) receiveBody(r *http.Request, t *transfer, download *downloadWriter, a *uploadAttempt, offset int64) error {
	_, err := download.Write(nil)
	for {
		if err == nil {
			err = copyDownload(r.Context(), download, a.reader, t.size-offset)
		}
		next, senderErr := rl.finishAttempt(t.id, err)
		a.reader.CloseWithError(err)
		a.bytes = offset + download.bytes
		a.received <- senderErr
		if next == nil {
			if download.stopped() {
				return errReceiverLeft
			}
			return err
		}
		a, err = rl.waitForUpload(r, t, next, download)
		if err != nil {
			return err
		}
	}
}

func copyDownload(ctx context.Context, download *downloadWriter, reader *io.PipeReader, size int64) error {
	// net/http cancels the request's context when the receiver disconnects.
	// AfterFunc then closes our end of the pipe, which wakes the copy even
	// if the sender was idle and no bytes were coming. Stop the callback
	// when this handler finishes copying.
	stop := context.AfterFunc(ctx, func() {
		reader.CloseWithError(errReceiverLeft)
	})
	defer stop()

	_, err := io.Copy(download, reader)
	if err == io.ErrClosedPipe {
		// The receiver's hook closed our end. A disconnect after the last
		// byte was written and flushed still counts as a complete file.
		err = errReceiverLeft
		if download.bytes == size {
			err = nil
		}
	}
	return err
}

type downloadWriter struct {
	response http.ResponseWriter
	control  *http.ResponseController
	idle     time.Duration
	bytes    int64
	advance  func(int64)

	// Keep a replacement's deadline from being cleared by an old Write.
	mu          sync.Mutex
	interrupted chan struct{}
	done        chan struct{} // closed when this GET's handler leaves
}

func (d *downloadWriter) stopped() bool {
	select {
	case <-d.interrupted:
		return true
	default:
		return false
	}
}

func (d *downloadWriter) interrupt() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.stopped() {
		close(d.interrupted)
		d.control.SetWriteDeadline(time.Now())
	}
}

func (d *downloadWriter) setDeadline(deadline time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped() {
		return errReceiverLeft
	}
	return d.control.SetWriteDeadline(deadline)
}

func (d *downloadWriter) Write(p []byte) (int, error) {
	// Set a deadline for this piece. Write can succeed by putting bytes in
	// a buffer. Flush pushes them to the connection before we report success
	// for the piece. The same deadline applies if either operation gets stuck.
	if err := d.setDeadline(time.Now().Add(d.idle)); err != nil {
		return 0, errReceiverLeft
	}
	defer d.setDeadline(time.Time{})
	n, err := d.response.Write(p)
	if n > 0 {
		// Count what the response took, not what the pipe read ahead. If
		// Flush failed, the receiver may still have some of these bytes.
		d.bytes += int64(n)
		d.advance(int64(n))
	}
	if err == nil {
		err = d.control.Flush()
	}
	switch {
	case err == nil:
		return n, nil
	case timedOut(err):
		return n, errReceiverIdle
	default:
		return n, errReceiverLeft
	}
}

func timedOut(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}
