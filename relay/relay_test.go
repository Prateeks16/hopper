package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

// testTimeout stops a test that would otherwise hang forever.
const testTimeout = 20 * time.Second

// ---- Helpers ----

// startServer runs a real HTTP server on a free port, using the real routes.
func startServer(t *testing.T, rl *Relay) string {
	t.Helper() // failures are reported at the caller's line, not in here
	server := httptest.NewServer(rl.Handler())
	t.Cleanup(server.Close) // runs when the test ends
	return server.URL
}

// startWatchedServer is like startServer, and also sends the request method on
// the returned channel each time a handler returns.
func startWatchedServer(t *testing.T, rl *Relay) (string, <-chan string) {
	t.Helper()
	returned := make(chan string, 10)
	handler := rl.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { returned <- r.Method }() // deferred, so it also runs after a panic
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL, returned
}

// waitFor receives one value from a channel, but never waits forever.
func waitFor[T any](t *testing.T, channel <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// rawClient is a client under full control of the test. http.Client always
// behaves well: it cannot hold back promised bytes or speak HTTP/1.0.
type rawClient struct {
	net.Conn
	reader *bufio.Reader
}

// dial connects to the server and sends it the start of a request.
func dial(t *testing.T, url, request string) *rawClient {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(testTimeout))
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatal(err)
	}
	return &rawClient{conn, bufio.NewReader(conn)}
}

// response reads the server's final answer. It also returns how many "102"
// replies came before it.
func (c *rawClient) response(t *testing.T) (response *http.Response, heartbeats int) {
	t.Helper()
	for {
		response, err := http.ReadResponse(c.reader, nil)
		if err != nil {
			t.Fatalf("no final answer after %d heartbeats: %v", heartbeats, err)
		}
		if response.StatusCode != http.StatusProcessing {
			return response, heartbeats
		}
		heartbeats++
	}
}

// isTimeout tells "nothing happened for too long" apart from a real failure.
func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// reply is what a sender got back from the server.
type reply struct {
	status int
	body   string
	err    error
}

// send starts an upload in the background, because an upload blocks until a
// receiver has taken the file. The reply arrives on the returned channel.
func send(ctx context.Context, url string, body io.Reader) <-chan reply {
	replies := make(chan reply, 1)
	go func() {
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, url, body)
		if err != nil {
			replies <- reply{err: err}
			return
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			replies <- reply{err: err}
			return
		}
		defer response.Body.Close()
		text, err := io.ReadAll(response.Body)
		replies <- reply{response.StatusCode, string(text), err}
	}()
	return replies
}

func waitForReply(t *testing.T, replies <-chan reply) reply {
	t.Helper()
	return waitFor(t, replies, "the reply to the sender")
}

// get makes a GET request. The caller reads the body.
func get(t *testing.T, url string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	t.Cleanup(cancel)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { response.Body.Close() })
	return response
}

func waitingCount(rl *Relay) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	count := 0
	for _, rec := range rl.records {
		if rec.state == stateWaiting {
			count++
		}
	}
	return count
}

// waitForWaiting pauses the test until exactly want senders are waiting.
func waitForWaiting(t *testing.T, rl *Relay, want int) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for waitingCount(rl) != want {
		if time.Now().After(deadline) {
			t.Fatalf("waiting senders = %d, want %d", waitingCount(rl), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// endless is an upload that never finishes.
type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

// onlyReader hides everything about a reader except Read. The HTTP client then
// cannot find out the size, so it sends no Content-Length.
type onlyReader struct{ io.Reader }

// ---- Tests ----

func TestFileArrivesUnchanged(t *testing.T) {
	file := make([]byte, 50<<20) // 50 MB
	rand.Read(file)

	tests := []struct {
		name       string
		body       io.Reader
		wantLength int64
	}{
		{"size known", bytes.NewReader(file), int64(len(file))},
		{"size unknown", onlyReader{bytes.NewReader(file)}, -1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rl := newRelay(nil)
			url := startServer(t, rl)

			replies := send(t.Context(), url+"/send/movie?name=movie.mp4", test.body)
			waitForWaiting(t, rl, 1)

			response := get(t, url+"/d/movie")
			if response.StatusCode != http.StatusOK {
				t.Fatalf("receiver status = %d, want 200", response.StatusCode)
			}
			if got := response.Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			if response.ContentLength != test.wantLength {
				t.Errorf("Content-Length = %d, want %d", response.ContentLength, test.wantLength)
			}
			hash := sha256.New()
			if _, err := io.Copy(hash, response.Body); err != nil {
				t.Fatalf("download failed: %v", err)
			}
			if want := sha256.Sum256(file); !bytes.Equal(hash.Sum(nil), want[:]) {
				t.Error("the received file is different from the sent file")
			}

			if got := waitForReply(t, replies); got.status != http.StatusOK {
				t.Errorf("sender reply = %+v, want status 200", got)
			}
		})
	}
}

func TestEmptyFile(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)

	replies := send(t.Context(), url+"/send/empty", http.NoBody)
	waitForWaiting(t, rl, 1)

	response := get(t, url+"/d/empty")
	body, err := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || len(body) != 0 || err != nil {
		t.Errorf("got status %d, %d bytes, error %v; want 200, 0 bytes, no error",
			response.StatusCode, len(body), err)
	}
	if got := waitForReply(t, replies); got.status != http.StatusOK {
		t.Errorf("sender reply = %+v, want status 200", got)
	}
}

func TestReceiverFirstGets404(t *testing.T) {
	url := startServer(t, newRelay(nil))
	response := get(t, url+"/d/nobody")
	if response.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", response.StatusCode)
	}
	// If a cache kept this 404, the link would stay dead after a sender arrives.
	if got := response.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

func TestDuplicateSenderGets409(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)

	first := send(t.Context(), url+"/send/same", strings.NewReader("first"))
	waitForWaiting(t, rl, 1)

	second := waitForReply(t, send(t.Context(), url+"/send/same", strings.NewReader("second")))
	if second.status != http.StatusConflict {
		t.Errorf("second sender reply = %+v, want status 409", second)
	}

	// The first sender must not be disturbed by the second.
	body, err := io.ReadAll(get(t, url+"/d/same").Body)
	if string(body) != "first" || err != nil {
		t.Errorf("received %q, error %v; want \"first\"", body, err)
	}
	if got := waitForReply(t, first); got.status != http.StatusOK {
		t.Errorf("first sender reply = %+v, want status 200", got)
	}
}

func TestBadIDGets400(t *testing.T) {
	url := startServer(t, newRelay(nil))

	// %2F is an escaped slash and %0A an escaped line break.
	for _, id := range []string{"a.b", "a%20b", "a%2Fb", "abc%0A", "h%C3%A9", strings.Repeat("a", 65)} {
		if got := waitForReply(t, send(t.Context(), url+"/send/"+id, strings.NewReader("x"))); got.status != http.StatusBadRequest {
			t.Errorf("send with ID %q: reply = %+v, want status 400", id, got)
		}
		if got := get(t, url+"/d/"+id).StatusCode; got != http.StatusBadRequest {
			t.Errorf("receive with ID %q: status = %d, want 400", id, got)
		}
	}
}

func TestIDLengthLimit(t *testing.T) {
	for id, want := range map[string]bool{
		"":                      false,
		"a":                     true,
		"A-z_09":                true,
		strings.Repeat("a", 64): true,
		strings.Repeat("a", 65): false,
	} {
		if got := validID.MatchString(id); got != want {
			t.Errorf("validID(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestSecondReceiverGets404(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)

	// The upload stays open, so the first download is still running when the
	// second receiver asks.
	upload, uploadWriter := io.Pipe()
	t.Cleanup(func() { uploadWriter.Close() }) // ends the upload even if the test fails
	replies := send(t.Context(), url+"/send/once", upload)
	waitForWaiting(t, rl, 1)
	written := make(chan struct{})
	go func() {
		uploadWriter.Write(make([]byte, 100_000))
		close(written)
	}()

	first := get(t, url+"/d/once")
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first receiver status = %d, want 200", first.StatusCode)
	}
	if got := get(t, url+"/d/once").StatusCode; got != http.StatusNotFound {
		t.Errorf("second receiver status = %d, want 404", got)
	}

	// The first download must be able to finish normally.
	waitFor(t, written, "the upload to be read")
	uploadWriter.Close()
	if n, err := io.Copy(io.Discard, first.Body); n != 100_000 || err != nil {
		t.Errorf("first receiver got %d bytes, error %v; want 100000 bytes", n, err)
	}
	if got := waitForReply(t, replies); got.status != http.StatusOK {
		t.Errorf("sender reply = %+v, want status 200", got)
	}
}

// A HEAD request (link checkers send them) must not use up the transfer.
func TestHeadDoesNotClaimTransfer(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)

	replies := send(t.Context(), url+"/send/head", strings.NewReader("data"))
	waitForWaiting(t, rl, 1)

	response, err := http.Head(url + "/d/head")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("HEAD status = %d, want 405", response.StatusCode)
	}

	body, err := io.ReadAll(get(t, url+"/d/head").Body)
	if string(body) != "data" || err != nil {
		t.Errorf("received %q, error %v; want \"data\"", body, err)
	}
	waitForReply(t, replies)
}

func TestSenderLeavesMidway(t *testing.T) {
	// With a known size, the receiver notices that bytes are missing. With an
	// unknown size there is nothing to count, so the server has to break the
	// connection. Both have to work.
	for _, test := range []struct {
		name string
		size int64
	}{
		{"size known", 10 << 20},
		{"size unknown", -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			rl := newRelay(nil)
			url := startServer(t, rl)

			ctx, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			upload, uploadWriter := io.Pipe()
			t.Cleanup(func() { uploadWriter.Close() })
			request, err := http.NewRequestWithContext(ctx, http.MethodPut, url+"/send/cut", upload)
			if err != nil {
				t.Fatal(err)
			}
			request.ContentLength = test.size
			go func() {
				response, err := http.DefaultClient.Do(request)
				if err == nil {
					response.Body.Close()
				}
			}()
			waitForWaiting(t, rl, 1)

			// Send 1 MB, make sure some of it arrived, then pull the plug.
			go uploadWriter.Write(make([]byte, 1<<20))
			response := get(t, url+"/d/cut")
			if _, err := io.CopyN(io.Discard, response.Body, 500_000); err != nil {
				t.Fatal(err)
			}
			disconnect()

			// The download has to break off. Hanging until the test's own time
			// limit also gives an error, but it is not good enough.
			_, err = io.Copy(io.Discard, response.Body)
			if err == nil {
				t.Error("the receiver saw a complete download, want an error")
			} else if isTimeout(err) {
				t.Errorf("the download hung: %v", err)
			}
		})
	}
}

func TestReceiverLeavesMidway(t *testing.T) {
	rl := newRelay(nil)
	url, returned := startWatchedServer(t, rl)

	replies := send(t.Context(), url+"/send/left", endless{})
	waitForWaiting(t, rl, 1)

	response := get(t, url+"/d/left")
	if _, err := io.CopyN(io.Discard, response.Body, 1<<20); err != nil {
		t.Fatal(err)
	}
	response.Body.Close() // the receiver leaves

	waitFor(t, returned, "the first handler to return")
	waitFor(t, returned, "the second handler to return")
	if got := waitingCount(rl); got != 0 {
		t.Errorf("waiting senders = %d, want 0", got)
	}
	// The connection may break before the sender can read the reply, so an error
	// is fine here. A report of success is not.
	if got := waitForReply(t, replies); got.status == http.StatusOK {
		t.Error("the sender was told that the transfer succeeded")
	}
}

// The sender has stopped sending but is still connected, so no new bytes come
// along to reveal that the receiver has left. The server has to notice by itself.
func TestReceiverLeavesWhileSenderIsPaused(t *testing.T) {
	rl := newRelay(nil)
	url, returned := startWatchedServer(t, rl)

	// Promise 1,000,000 bytes, send 32,768, and then go quiet.
	sender := dial(t, url, "PUT /send/paused HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1000000\r\n\r\n"+
		strings.Repeat("a", 32<<10))
	waitForWaiting(t, rl, 1)

	receiver := get(t, url+"/d/paused")
	if _, err := io.CopyN(io.Discard, receiver.Body, 1000); err != nil {
		t.Fatal(err)
	}
	receiver.Body.Close()

	waitFor(t, returned, "the first handler to return")
	waitFor(t, returned, "the second handler to return")
	if response, _ := sender.response(t); response.StatusCode != http.StatusBadGateway {
		t.Errorf("sender status = %d, want 502", response.StatusCode)
	}
}

func TestSenderLeavesWhileWaiting(t *testing.T) {
	rl := newRelay(nil)
	rl.heartbeatEvery = 10 * time.Millisecond
	url := startServer(t, rl)

	// Ask the HTTP client to tell us about each interim reply. If the test has
	// not collected the earlier ones yet, drop the new one and do not block.
	heartbeats := make(chan int, 1)
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
			select {
			case heartbeats <- code:
			default:
			}
			return nil
		},
	})
	ctx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	replies := send(ctx, url+"/send/gone", endless{})

	// Heartbeats must arrive, and they must not end the wait.
	for range 3 {
		if code := waitFor(t, heartbeats, "a heartbeat"); code != http.StatusProcessing {
			t.Errorf("interim status = %d, want 102", code)
		}
	}
	if got := waitingCount(rl); got != 1 {
		t.Fatalf("waiting senders = %d, want 1", got)
	}

	disconnect()
	waitForReply(t, replies)
	waitForWaiting(t, rl, 0)
	if got := get(t, url+"/d/gone").StatusCode; got != http.StatusNotFound {
		t.Errorf("receiver status = %d, want 404", got)
	}
}

// These senders promise four bytes and never send them. The server must answer
// anyway, and not wait for the rest of the upload first.
func TestErrorsDoNotWaitForUpload(t *testing.T) {
	const request = "PUT /send/held HTTP/1.1\r\nHost: localhost\r\nContent-Length: 4\r\n\r\n"

	// check reads the answer, and makes sure the connection is not reused.
	check := func(t *testing.T, sender *rawClient, want int) {
		t.Helper()
		response, _ := sender.response(t)
		if response.StatusCode != want {
			t.Errorf("status = %d, want %d", response.StatusCode, want)
		}
		if !response.Close {
			t.Error(`the reply has no "Connection: close"`)
		}
	}

	t.Run("408 no receiver", func(t *testing.T) {
		rl := newRelay(nil)
		rl.maxWait = 50 * time.Millisecond
		check(t, dial(t, startServer(t, rl), request), http.StatusRequestTimeout)
		if got := waitingCount(rl); got != 0 {
			t.Errorf("waiting senders = %d, want 0", got)
		}
	})

	t.Run("409 duplicate ID", func(t *testing.T) {
		rl := newRelay(nil)
		rl.heartbeatEvery = 10 * time.Millisecond // notice quickly when the first sender leaves
		url := startServer(t, rl)
		dial(t, url, request)
		waitForWaiting(t, rl, 1)
		check(t, dial(t, url, request), http.StatusConflict)
	})

	t.Run("503 shutting down", func(t *testing.T) {
		stopping := make(chan struct{})
		rl := newRelay(stopping)
		sender := dial(t, startServer(t, rl), request)
		waitForWaiting(t, rl, 1)
		close(stopping)
		check(t, sender, http.StatusServiceUnavailable)
		if got := waitingCount(rl); got != 0 {
			t.Errorf("waiting senders = %d, want 0", got)
		}
	})
}

func TestHTTP10IsRefused(t *testing.T) {
	rl := newRelay(nil)
	rl.heartbeatEvery = 10 * time.Millisecond
	url := startServer(t, rl)

	sender := dial(t, url, "PUT /send/old HTTP/1.0\r\nContent-Length: 4\r\n\r\ndata")
	response, heartbeats := sender.response(t)
	if response.StatusCode != http.StatusHTTPVersionNotSupported || heartbeats != 0 {
		t.Errorf("sender got status %d after %d heartbeats, want 505 after 0", response.StatusCode, heartbeats)
	}

	// A refused receiver must not use up the transfer.
	replies := send(t.Context(), url+"/send/new", strings.NewReader("data"))
	waitForWaiting(t, rl, 1)
	receiver := dial(t, url, "GET /d/new HTTP/1.0\r\n\r\n")
	if response, _ := receiver.response(t); response.StatusCode != http.StatusHTTPVersionNotSupported {
		t.Errorf("receiver status = %d, want 505", response.StatusCode)
	}
	body, err := io.ReadAll(get(t, url+"/d/new").Body)
	if string(body) != "data" || err != nil {
		t.Errorf("received %q, error %v; want \"data\"", body, err)
	}
	waitForReply(t, replies)
}

// An ID works for one upload only. A browser may repeat an upload by itself when
// the first one broke, and that must not bring a used link back to life.
func TestUsedIDIsRefused(t *testing.T) {
	// refused tries to use the ID again. Nothing may change because of that.
	refused := func(t *testing.T, url, id, wantState string) {
		t.Helper()
		again := waitForReply(t, send(t.Context(), url+"/send/"+id, strings.NewReader("second")))
		if again.status != http.StatusConflict {
			t.Errorf("second upload: reply = %+v, want status 409", again)
		}
		checkStatus(t, url, id, http.StatusOK, wantState)
	}

	t.Run("while the first is sending", func(t *testing.T) {
		rl := newRelay(nil)
		url := startServer(t, rl)
		upload, uploadWriter := io.Pipe()
		t.Cleanup(func() { uploadWriter.Close() })
		replies := send(t.Context(), url+"/send/film", upload)
		waitForWaiting(t, rl, 1)
		go func() {
			uploadWriter.Write([]byte("first"))
			uploadWriter.Close()
		}()
		download := get(t, url+"/d/film")

		// The server may or may not have passed everything on by now, so this
		// only checks the refusal and that the first upload is not disturbed.
		again := waitForReply(t, send(t.Context(), url+"/send/film", strings.NewReader("second")))
		if again.status != http.StatusConflict {
			t.Errorf("second upload: reply = %+v, want status 409", again)
		}
		if body, err := io.ReadAll(download.Body); string(body) != "first" || err != nil {
			t.Errorf("received %q, error %v; want \"first\"", body, err)
		}
		if got := waitForReply(t, replies); got.status != http.StatusOK {
			t.Errorf("first upload: reply = %+v, want status 200", got)
		}
	})

	t.Run("after delivery", func(t *testing.T) {
		rl := newRelay(nil)
		url := startServer(t, rl)
		replies := send(t.Context(), url+"/send/film", strings.NewReader("first"))
		waitForWaiting(t, rl, 1)
		io.Copy(io.Discard, get(t, url+"/d/film").Body)
		waitForReply(t, replies)
		refused(t, url, "film", "delivered")
	})

	t.Run("after the receiver left", func(t *testing.T) {
		rl := newRelay(nil)
		url := startServer(t, rl)
		sender := dial(t, url, "PUT /send/film HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1000000\r\n\r\n"+
			strings.Repeat("a", 32<<10))
		waitForWaiting(t, rl, 1)
		get(t, url+"/d/film").Body.Close()
		if response, _ := sender.response(t); response.StatusCode != http.StatusBadGateway {
			t.Errorf("first upload: status = %d, want 502", response.StatusCode)
		}
		refused(t, url, "film", "failed")
		if got := get(t, url+"/d/film").StatusCode; got != http.StatusNotFound {
			t.Errorf("a used link gave status %d, want 404", got)
		}
	})

	t.Run("after nobody came", func(t *testing.T) {
		rl := newRelay(nil)
		rl.maxWait = 20 * time.Millisecond
		url := startServer(t, rl)
		if got := waitForReply(t, send(t.Context(), url+"/send/film", strings.NewReader("first"))); got.status != http.StatusRequestTimeout {
			t.Errorf("first upload: reply = %+v, want status 408", got)
		}
		refused(t, url, "film", "expired")
	})
}

// Used IDs are forgotten after a while. Otherwise memory would grow for as long
// as the server runs.
func TestOldRecordsAreForgotten(t *testing.T) {
	rl := newRelay(nil)
	rl.keepOutcome = 50 * time.Millisecond

	for i := range 100 {
		id := fmt.Sprintf("old%d", i)
		rl.add(&transfer{id: id, claimed: make(chan struct{})}, 0)
		rl.take(id, nil, nil, false)
		rl.finishAttempt(id, nil)
	}
	rl.add(&transfer{id: "running", claimed: make(chan struct{})}, 0)

	recordCount := func() int {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		return len(rl.records)
	}
	deadline := time.Now().Add(testTimeout)
	for recordCount() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("records = %d, want 1", recordCount())
		}
		time.Sleep(time.Millisecond)
	}
	// A transfer that has not ended is kept, however long it takes.
	if _, state := rl.peek("running"); state != stateWaiting {
		t.Errorf("the running transfer has state %q, want waiting", state)
	}
}

// The ID is the secret part of the link, so it must not be in the log.
func TestLogDoesNotContainID(t *testing.T) {
	var output bytes.Buffer
	normal := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(normal) })

	rl := newRelay(nil)
	url := startServer(t, rl)
	replies := send(t.Context(), url+"/send/my-secret-id", strings.NewReader("data"))
	waitForWaiting(t, rl, 1)
	io.Copy(io.Discard, get(t, url+"/d/my-secret-id").Body)
	waitForReply(t, replies)

	log.SetOutput(normal) // nothing writes to output any more, so it is safe to read
	if strings.Contains(output.String(), "my-secret-id") {
		t.Errorf("the log contains the ID:\n%s", output.String())
	}
	if got := strings.Count(output.String(), "tag="+logTag("my-secret-id")); got != 1 {
		t.Errorf("the tag is in %d log lines, want 1:\n%s", got, output.String())
	}
}

func TestFileNameIsMadeSafe(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)

	for i, test := range []struct {
		query string // as written in the URL, so special characters are escaped
		want  string
	}{
		{"?name=movie.mp4", "movie.mp4"},
		{"?name=my%20movie.mp4", "my movie.mp4"},
		{"?name=%E0%A4%AB%E0%A4%BC%E0%A4%BF%E0%A4%B2%E0%A5%8D%E0%A4%AE.mp4", "फ़िल्म.mp4"},
		{"?name=../x", "x"},
		{"?name=a/b", "b"},
		{"?name=..%5C..%5Cevil.exe", "evil.exe"}, // ..\..\evil.exe
		{"?name=C:%5Cx.txt", "x.txt"},
		{"?name=a%22%3B%20filename=%22b", "a; filename=b"}, // a"; filename="b
		{"?name=a%0D%0AX-Bad:%201", "aX-Bad 1"},            // a line break
		{"?name=NUL.txt", "_NUL.txt"},                      // Windows reserves these names for devices
		{"?name=con", "_con"},
		{"?name=Com1.tar.gz", "_Com1.tar.gz"},
		{"?name=LPT9%20.txt", "_LPT9 .txt"},
		{"?name=../aux.", "_aux"},
		{"?name=console.txt", "console.txt"}, // these only look similar
		{"?name=COM10.txt", "COM10.txt"},
		{"?name=a/", "download"},
		{"?name=..", "download"},
		{"?name=.", "download"},
		{"?name=", "download"},
		{"", "download"},
	} {
		id := fmt.Sprintf("name%d", i) // an ID works only once
		replies := send(t.Context(), url+"/send/"+id+test.query, strings.NewReader("data"))
		waitForWaiting(t, rl, 1)
		response := get(t, url+"/d/"+id)
		io.Copy(io.Discard, response.Body)
		waitForReply(t, replies)

		header := response.Header.Get("Content-Disposition")
		kind, params, err := mime.ParseMediaType(header)
		if err != nil || kind != "attachment" || params["filename"] != test.want {
			t.Errorf("query %q: Content-Disposition = %q, want an attachment named %q", test.query, header, test.want)
		}
	}
}
