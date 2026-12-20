package relay

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The helpers (startServer, send, get and so on) are in relay_test.go.

// readPage fetches a URL and returns the response together with its whole body.
func readPage(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	response := get(t, url)
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, string(body)
}

// checkStatus asks /status/{id} and compares the answer.
func checkStatus(t *testing.T, url, id string, wantCode int, wantState string) {
	t.Helper()
	response, body := readPage(t, url+"/status/"+id)
	var answer struct{ State string }
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatalf("the status %q is not JSON: %v", body, err)
	}
	if response.StatusCode != wantCode || answer.State != wantState {
		t.Errorf("status = %d %q, want %d %q", response.StatusCode, answer.State, wantCode, wantState)
	}
}

// checkPageHeaders checks the headers that all pages must have.
func checkPageHeaders(t *testing.T, response *http.Response) {
	t.Helper()
	for name, want := range map[string]string{
		"Content-Security-Policy": contentSecurityPolicy,
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
		"Cache-Control":           "no-store",
	} {
		if got := response.Header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestPagesAndFiles(t *testing.T) {
	url := startServer(t, newRelay(nil))

	for _, test := range []struct {
		path        string
		wantType    string
		wantContent string // some text that proves it is the right file
	}{
		{"/", "text/html; charset=utf-8", "Choose files"},
		{"/static/send.js", "text/javascript; charset=utf-8", "XMLHttpRequest"},
		{"/static/qr.js", "text/javascript; charset=utf-8", "qrMatrix"},
		{"/static/zip.js", "text/javascript; charset=utf-8", "makeZip"},
		{"/static/receive.js", "text/javascript; charset=utf-8", "Download started"},
		{"/static/gone.js", "text/javascript; charset=utf-8", "checkForDownload"},
		{"/static/crypt.js", "text/javascript; charset=utf-8", "encryptRange"},
		{"/static/download.js", "text/javascript; charset=utf-8", "decryptedStream"},
		{"/static/sw.js", "text/javascript; charset=utf-8", "respondWith"},
		{"/static/style.css", "text/css; charset=utf-8", "--accent"},
		{"/static/favicon.svg", "image/svg+xml", "<svg"},
	} {
		response, body := readPage(t, url+test.path)
		if response.StatusCode != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", test.path, response.StatusCode)
		}
		if got := response.Header.Get("Content-Type"); got != test.wantType {
			t.Errorf("%s: Content-Type = %q, want %q", test.path, got, test.wantType)
		}
		if !strings.Contains(body, test.wantContent) {
			t.Errorf("%s: %q is missing", test.path, test.wantContent)
		}
		checkPageHeaders(t, response)
	}
}

// The service worker may only take /dl/ addresses, so it can never answer
// for the pages, the status or the encrypted bytes themselves.
func TestServiceWorkerScope(t *testing.T) {
	url := startServer(t, func() *Relay { rl := newRelay(nil); rl.encrypt = true; return rl }())

	response, _ := readPage(t, url+"/static/sw.js")
	if got := response.Header.Get("Service-Worker-Allowed"); got != "/dl/" {
		t.Errorf("sw.js: Service-Worker-Allowed = %q, want /dl/", got)
	}
	response, _ = readPage(t, url+"/static/send.js")
	if got := response.Header.Get("Service-Worker-Allowed"); got != "" {
		t.Errorf("send.js: Service-Worker-Allowed = %q, want none", got)
	}

	// Reaching the server at /dl/ means the worker did not take the request.
	response, body := readPage(t, url+"/dl/abcdefghijklmnopqrstuv")
	if response.StatusCode != http.StatusNotFound || !strings.Contains(body, "Hopper link") {
		t.Errorf("/dl/: status %d, body %q; want 404 with a hint", response.StatusCode, body)
	}
	checkPageHeaders(t, response)
}

func TestUnknownPathsGet404(t *testing.T) {
	url := startServer(t, newRelay(nil))
	for _, path := range []string{
		"/nothing",
		"/index.html",
		"/r/",
		"/static/",
		"/static/missing.js",
		"/static/missing.txt",
		"/static/..%2Fsend.html", // only files in web/static are public
		"/static/..%2Fstatic%2Fsend.js",
	} {
		response, body := readPage(t, url+path)
		if response.StatusCode != http.StatusNotFound && response.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 404 or 400", path, response.StatusCode)
		}
		if strings.Contains(body, "<html") {
			t.Errorf("%s: got a page, want a plain error", path)
		}
		if strings.HasPrefix(path, "/static/") && path != "/static/" {
			checkPageHeaders(t, response)
		}
	}
}

// Chat apps open links to build a preview. However often that happens, the file
// must still be there for the person who presses Download.
func TestReceivePageDoesNotClaim(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)

	file := strings.Repeat("x", 1_500_000)
	replies := send(t.Context(), url+"/send/movie?name=my%20movie.mp4", strings.NewReader(file))
	waitForWaiting(t, rl, 1)

	for range 3 {
		response, body := readPage(t, url+"/r/movie")
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", response.StatusCode)
		}
		checkPageHeaders(t, response)
		for _, want := range []string{
			"<strong>my movie.mp4</strong>",
			"1.5 MB",
			`href="/d/movie"`,
			`<meta name="robots" content="noindex">`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the page does not contain %q", want)
			}
		}
	}

	body, err := io.ReadAll(get(t, url+"/d/movie").Body)
	if string(body) != file || err != nil {
		t.Errorf("received %d bytes, error %v; want %d bytes", len(body), err, len(file))
	}
	if got := waitForReply(t, replies); got.status != http.StatusOK {
		t.Errorf("sender reply = %+v, want status 200", got)
	}

	// Now the link is used up.
	response, usedPage := readPage(t, url+"/r/movie")
	if response.StatusCode != http.StatusNotFound {
		t.Errorf("status after the download = %d, want 404", response.StatusCode)
	}
	if strings.Contains(usedPage, "/static/gone.js") || strings.Contains(usedPage, "Check again") {
		t.Error("the used link offers to check for a download")
	}
}

func TestReceivePageWithoutTransfer(t *testing.T) {
	url := startServer(t, newRelay(nil))

	for _, test := range []struct{ id, message string }{
		{"nobody", "The sender may still be preparing the files."},
		{"not%20valid", "expired or was already used"},
	} {
		response, body := readPage(t, url+"/r/"+test.id)
		if response.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", test.id, response.StatusCode)
		}
		if !strings.Contains(body, test.message) {
			t.Errorf("%s: missing %q", test.id, test.message)
		}
		unknown := test.id == "nobody"
		if strings.Contains(body, `src="/static/gone.js"`) != unknown ||
			strings.Contains(body, `data-id="nobody"`) != unknown {
			t.Errorf("%s: unexpected download check script or ID", test.id)
		}
		checkPageHeaders(t, response)
	}
}

// File names come from strangers, so HTML in them must be shown and never run.
func TestReceivePageEscapesFileName(t *testing.T) {
	// safeFileName already removes < and >, and everything before a slash. Put
	// the name into the transfer directly, to prove that the page is safe even
	// without that.
	rl := newRelay(nil)
	rl.add(&transfer{id: "evil", name: "<script>x</script>.mp4"}, 0)

	_, body := readPage(t, startServer(t, rl)+"/r/evil")
	if strings.Contains(body, "<script>x") {
		t.Error("the file name is in the page as real HTML")
	}
	if !strings.Contains(body, "<strong>&lt;script&gt;x&lt;/script&gt;.mp4</strong>") {
		t.Error("the escaped file name is missing")
	}
}

func TestStatus(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)

	checkStatus(t, url, "film", http.StatusNotFound, "unknown")

	// The upload stays open, so the test decides when the transfer ends.
	upload, uploadWriter := io.Pipe()
	t.Cleanup(func() { uploadWriter.Close() })
	replies := send(t.Context(), url+"/send/film", upload)
	waitForWaiting(t, rl, 1)

	// Asking twice gives the same answer, so asking does not claim.
	checkStatus(t, url, "film", http.StatusOK, "waiting")
	checkStatus(t, url, "film", http.StatusOK, "waiting")

	written := make(chan struct{})
	go func() {
		uploadWriter.Write(make([]byte, 100_000))
		close(written)
	}()
	download := get(t, url+"/d/film")
	checkStatus(t, url, "film", http.StatusOK, "sending")

	// Somebody who opens the link now is too late.
	if response, _ := readPage(t, url+"/r/film"); response.StatusCode != http.StatusNotFound {
		t.Errorf("/r status during the transfer = %d, want 404", response.StatusCode)
	}

	waitFor(t, written, "the upload to be read")
	uploadWriter.Close()
	if n, err := io.Copy(io.Discard, download.Body); n != 100_000 || err != nil {
		t.Errorf("received %d bytes, error %v; want 100000 bytes", n, err)
	}
	if got := waitForReply(t, replies); got.status != http.StatusOK {
		t.Errorf("sender reply = %+v, want status 200", got)
	}

	// The outcome can still be asked after the end.
	checkStatus(t, url, "film", http.StatusOK, "delivered")
}

// However a transfer ends, the sender can ask for the outcome afterwards.
func TestStatusShowsHowItEnded(t *testing.T) {
	t.Run("receiver left", func(t *testing.T) {
		rl := newRelay(nil)
		url := startServer(t, rl)
		replies := send(t.Context(), url+"/send/film", endless{})
		waitForWaiting(t, rl, 1)
		get(t, url+"/d/film").Body.Close()
		waitForReply(t, replies)
		checkStatus(t, url, "film", http.StatusOK, "failed")
	})

	t.Run("nobody came", func(t *testing.T) {
		rl := newRelay(nil)
		rl.maxWait = 20 * time.Millisecond
		url := startServer(t, rl)
		waitForReply(t, send(t.Context(), url+"/send/film", strings.NewReader("data")))
		checkStatus(t, url, "film", http.StatusOK, "expired")
	})

	t.Run("sender left", func(t *testing.T) {
		rl := newRelay(nil)
		rl.heartbeatEvery = 10 * time.Millisecond
		url := startServer(t, rl)
		ctx, disconnect := context.WithCancel(t.Context())
		defer disconnect()
		replies := send(ctx, url+"/send/film", endless{})
		waitForWaiting(t, rl, 1)
		disconnect()
		waitForReply(t, replies)
		waitForWaiting(t, rl, 0)
		checkStatus(t, url, "film", http.StatusOK, "cancelled")
	})

	t.Run("server stopping", func(t *testing.T) {
		stopping := make(chan struct{})
		rl := newRelay(stopping)
		url := startServer(t, rl)
		replies := send(t.Context(), url+"/send/film", strings.NewReader("data"))
		waitForWaiting(t, rl, 1)
		close(stopping)
		waitForReply(t, replies)
		checkStatus(t, url, "film", http.StatusOK, "stopped")
	})
}

func TestHumanSize(t *testing.T) {
	for bytes, want := range map[int64]string{
		-1:                "unknown size",
		0:                 "0 B",
		999:               "999 B",
		1000:              "1.0 KB",
		999_949:           "999.9 KB",
		999_950:           "1.0 MB",
		1_500_000_000:     "1.5 GB",
		2_000_000_000_000: "2.0 TB",
	} {
		if got := humanSize(bytes); got != want {
			t.Errorf("humanSize(%d) = %q, want %q", bytes, got, want)
		}
	}
}
