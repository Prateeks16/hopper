package relay

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSenderStallsMidUpload(t *testing.T) {
	rl := newRelay(nil)
	rl.idle = 300 * time.Millisecond
	rl.heartbeatEvery = 150 * time.Millisecond
	url, returned := startWatchedServer(t, rl)
	sender := dial(t, url, "PUT /send/stalled HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1000000\r\n\r\n"+
		strings.Repeat("a", 32<<10))

	// Wait longer than the copy limit before claiming the transfer.
	for range 3 {
		heartbeat, err := http.ReadResponse(sender.reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		if heartbeat.StatusCode != http.StatusProcessing {
			t.Fatalf("while waiting: status = %d, want 102", heartbeat.StatusCode)
		}
	}
	download := get(t, url+"/d/stalled")
	n, err := io.Copy(io.Discard, download.Body)
	if n != 32<<10 || err == nil || isTimeout(err) {
		t.Errorf("download = %d bytes, error %v; want 32768 bytes and a broken response", n, err)
	}
	checkUploadResponse(t, sender, http.StatusRequestTimeout, errSenderIdle.Error())
	waitFor(t, returned, "the first handler to return")
	waitFor(t, returned, "the second handler to return")
	checkStatus(t, url, "stalled", 200, "failed")
}

func TestReceiverStallsMidDownload(t *testing.T) {
	rl := newRelay(nil)
	rl.idle = 500 * time.Millisecond
	url, returned := startWatchedServer(t, rl)
	const size = 64 << 20 // more than the operating system can buffer on these sockets
	sender := dial(t, url, fmt.Sprintf("PUT /send/stalled HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", size))
	waitForWaiting(t, rl, 1)

	receiver := dial(t, url, "")
	if err := receiver.Conn.(*net.TCPConn).SetReadBuffer(4096); err != nil {
		t.Fatal(err)
	}
	receiver.Write([]byte("GET /d/stalled HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	go io.CopyN(sender, endless{}, size)

	response, _ := receiver.response(t)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("download status = %d, want 200", response.StatusCode)
	}
	if _, err := io.CopyN(io.Discard, response.Body, 1024); err != nil {
		t.Fatal(err)
	}
	// Both handlers must finish while the receiver stays connected and unread.
	checkUploadResponse(t, sender, http.StatusBadGateway, errReceiverIdle.Error())
	waitFor(t, returned, "the first handler to return")
	waitFor(t, returned, "the second handler to return")
	if err := receiver.Conn.(*net.TCPConn).SetReadBuffer(1 << 20); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, response.Body); err == nil || isTimeout(err) {
		t.Errorf("stalled download ended with %v, want a broken response", err)
	}
	checkStatus(t, url, "stalled", 200, "failed")
}

func TestTransferCapAndSlotReuse(t *testing.T) {
	rl := newRelay(nil)
	rl.maxTransfers = 1
	url := startServer(t, rl)
	first := dial(t, url, "PUT /send/first HTTP/1.1\r\nHost: localhost\r\nContent-Length: 65537\r\n\r\n"+
		strings.Repeat("a", 65536))
	waitForWaiting(t, rl, 1)

	overCap := func() {
		t.Helper()
		other := dial(t, url, "PUT /send/next HTTP/1.1\r\nHost: localhost\r\nContent-Length: 4\r\n\r\n")
		checkUploadResponse(t, other, http.StatusServiceUnavailable, "too many transfers right now")
	}
	overCap()
	download := get(t, url+"/d/first")
	overCap()

	first.Write([]byte("b"))
	if n, err := io.Copy(io.Discard, download.Body); n != 65537 || err != nil {
		t.Fatalf("download = %d bytes, error %v; want 65537 bytes", n, err)
	}
	checkUploadResponse(t, first, http.StatusOK, "sent 65537 bytes")
	checkStatus(t, url, "first", 200, "delivered")

	next := send(t.Context(), url+"/send/next", strings.NewReader("data"))
	waitForWaiting(t, rl, 1)
	io.Copy(io.Discard, get(t, url+"/d/next").Body)
	if got := waitForReply(t, next); got.status != http.StatusOK {
		t.Errorf("next transfer = %+v, want 200", got)
	}
}

func TestTransferCapPerIP(t *testing.T) {
	for _, tc := range []struct {
		name, first, same, other string
	}{
		{"IPv4", "198.51.100.1", "198.51.100.1", "203.0.113.7"},
		{"IPv6", "2001:db8:1::1", "2001:db8:1::2", "2001:db8:2::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rl := newRelay(nil)
			rl.guard = &testGuard{uploads: -1}
			rl.maxPerClient = 5
			url := startServer(t, rl)
			start := func(id, ip string) *rawClient {
				t.Helper()
				return dial(t, url, fmt.Sprintf("PUT /send/%s HTTP/1.1\r\nHost: localhost\r\nX-Forwarded-For: %s\r\nContent-Length: 2\r\n\r\nx", id, ip))
			}
			var accepted []*rawClient
			for i := range 20 {
				sender := start(fmt.Sprintf("first%d", i), tc.first)
				if i < 5 {
					accepted = append(accepted, sender)
					waitForWaiting(t, rl, i+1)
				} else {
					checkUploadResponse(t, sender, http.StatusTooManyRequests, "too many transfers from this IP")
				}
			}

			firstDownload := get(t, url+"/d/first0")
			checkUploadResponse(t, start("next", tc.same), http.StatusTooManyRequests, "too many transfers from this IP")
			other := start("other", tc.other)
			waitForWaiting(t, rl, 5)
			io.WriteString(other, "y")
			io.Copy(io.Discard, get(t, url+"/d/other").Body)
			response, _ := other.response(t)
			response.Body.Close()
			t.Logf("20 attempts from one client: 5 accepted and 15 refused with 429; a second client got %d", response.StatusCode)
			if response.StatusCode != http.StatusOK {
				t.Fatalf("second client status = %d, want 200", response.StatusCode)
			}

			// Finishing a transfer frees a slot for the same IP. The ID from
			// the refused attempt is still available.
			io.WriteString(accepted[0], "y")
			io.Copy(io.Discard, firstDownload.Body)
			checkUploadResponse(t, accepted[0], http.StatusOK, "sent 2 bytes")
			next := start("next", tc.same)
			waitForWaiting(t, rl, 5)
			io.WriteString(next, "y")
			io.Copy(io.Discard, get(t, url+"/d/next").Body)
			checkUploadResponse(t, next, http.StatusOK, "sent 2 bytes")

			for i, sender := range accepted[1:] {
				io.WriteString(sender, "y")
				io.Copy(io.Discard, get(t, fmt.Sprintf("%s/d/first%d", url, i+1)).Body)
				checkUploadResponse(t, sender, http.StatusOK, "sent 2 bytes")
			}
			rl.mu.Lock()
			left := len(rl.activeByClient)
			rl.mu.Unlock()
			if left != 0 {
				t.Errorf("client slot map has %d entries after all transfers ended, want 0", left)
			}
		})
	}
}

func TestUploadContentLengthOverLimit(t *testing.T) {
	rl := newRelay(nil)
	rl.maxFileSize = 4
	url := startServer(t, rl)
	sender := dial(t, url, "PUT /send/large HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\nExpect: 100-continue\r\n\r\n")
	checkUploadResponse(t, sender, http.StatusRequestEntityTooLarge, errFileTooLarge.Error())
	checkStatus(t, url, "large", 404, "unknown")
}

func TestChunkedUploadSizeLimit(t *testing.T) {
	for _, size := range []int{4, 5} {
		t.Run(fmt.Sprintf("%d bytes", size), func(t *testing.T) {
			rl := newRelay(nil)
			rl.maxFileSize = 4
			url := startServer(t, rl)
			sender := dial(t, url, fmt.Sprintf("PUT /send/chunked HTTP/1.1\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n",
				size, strings.Repeat("a", size)))
			waitForWaiting(t, rl, 1)
			body, err := io.ReadAll(get(t, url+"/d/chunked").Body)
			if string(body) != "aaaa" {
				t.Errorf("download = %q, want four bytes", body)
			}
			if size == 4 {
				if err != nil {
					t.Errorf("download at the limit failed: %v", err)
				}
				checkUploadResponse(t, sender, http.StatusOK, "sent 4 bytes")
				checkStatus(t, url, "chunked", 200, "delivered")
			} else {
				if err == nil || isTimeout(err) {
					t.Errorf("oversized download ended with %v, want a broken response", err)
				}
				checkUploadResponse(t, sender, http.StatusRequestEntityTooLarge, errFileTooLarge.Error())
				checkStatus(t, url, "chunked", 200, "failed")
			}
		})
	}
}

func checkUploadResponse(t *testing.T, sender *rawClient, status int, message string) {
	t.Helper()
	response, _ := sender.response(t)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if response.StatusCode != status || strings.TrimSpace(string(body)) != message || err != nil {
		t.Errorf("upload response = %d, %q, %v; want %d, %q", response.StatusCode, body, err, status, message)
	}
}
