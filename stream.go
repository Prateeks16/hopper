package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// sendBody waits for the receiver's verdict as well as the end of the upload.
func (rl *relay) sendBody(w http.ResponseWriter, r *http.Request, t *transfer) (int64, error) {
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
	copied := make(chan int64, 1)
	go func() {
		n, err := io.Copy(t.writer, upload)
		// CloseWithError tells the other end of the pipe why the bytes stopped.
		// A normal end says the file is whole. If the upload broke partway
		// through, the receiver must see an error so it can abort the download.
		t.writer.CloseWithError(err)
		copied <- n
	}()

	err := <-t.received
	if err != nil {
		upload.interrupt()
	}
	// Wait for the copier even on failure. net/http can close r.Body after
	// the handler returns, so the goroutine must finish using it first.
	return <-copied, err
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

// receiveBody copies from the pipe to the receiver's connection.
func (rl *relay) receiveBody(w http.ResponseWriter, r *http.Request, t *transfer) error {
	// net/http cancels the request's context when the receiver disconnects.
	// AfterFunc then closes our end of the pipe, which wakes the copy even
	// if the sender was idle and no bytes were coming. Stop the callback
	// when this handler finishes copying.
	stop := context.AfterFunc(r.Context(), func() {
		t.reader.CloseWithError(errReceiverLeft)
	})
	defer stop()

	download := &downloadWriter{response: w, control: http.NewResponseController(w), idle: rl.idle}
	n, err := io.Copy(download, t.reader)
	if err == io.ErrClosedPipe {
		// The receiver's hook closed our end. A disconnect after the last
		// byte was written and flushed still counts as a complete file.
		err = errReceiverLeft
		if n == t.size {
			err = nil
		}
	}
	if err == nil && n == 0 {
		_, err = download.Write(nil) // send the headers for an empty file
	}
	t.reader.CloseWithError(err)
	return err
}

type downloadWriter struct {
	response http.ResponseWriter
	control  *http.ResponseController
	idle     time.Duration
}

func (d *downloadWriter) Write(p []byte) (int, error) {
	// Set a deadline for this piece. Write can succeed by putting bytes in
	// a buffer. Flush pushes them to the connection before we report success
	// for the piece. The same deadline applies if either operation gets stuck.
	if err := d.control.SetWriteDeadline(time.Now().Add(d.idle)); err != nil {
		return 0, errReceiverLeft
	}
	defer d.control.SetWriteDeadline(time.Time{})
	n, err := d.response.Write(p)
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
