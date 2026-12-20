package relay

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

const testResumeKey = "AAECAwQFBgcICQoLDA0ODw"

func putAttempt(t *testing.T, url, query, key string, length int, data []byte) *rawClient {
	t.Helper()
	return putWithNumber(t, url, query, key, length, data, 0)
}

func putWithNumber(t *testing.T, url, query, key string, length int, data []byte, number int) *rawClient {
	t.Helper()
	head := fmt.Sprintf("PUT /send/clip%s HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\nHopper-Resume-Key: %s\r\n", query, length, key)
	if number > 0 {
		head += fmt.Sprintf("%s: %d\r\n", uploadAttemptHeader, number)
	}
	return dial(t, url, head+"\r\n"+string(data))
}

func getRange(t *testing.T, url, headers string) *rawClient {
	t.Helper()
	return dial(t, url, "GET /d/clip HTTP/1.1\r\nHost: localhost\r\n"+headers+"\r\n")
}

func waitForStatus(t *testing.T, rl *Relay, state, side string) statusInfo {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		status := rl.status("clip")
		if status.State == state && status.WaitingFor == side {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("last status = %s waiting for %q, want %s waiting for %q", status.State, status.WaitingFor, state, side)
		}
		time.Sleep(time.Millisecond)
	}
}

func readPrefix(t *testing.T, body io.Reader, n int) []byte {
	t.Helper()
	prefix := make([]byte, n)
	if _, err := io.ReadFull(body, prefix); err != nil {
		t.Fatalf("read prefix of %d bytes: %v", n, err)
	}
	return prefix
}

func checkFileHash(t *testing.T, whole, prefix, rest []byte, err error) {
	t.Helper()
	if err != nil || sha256.Sum256(append(prefix, rest...)) != sha256.Sum256(whole) {
		t.Fatalf("download = %d + %d bytes, error %v; want SHA-256 of original %d bytes", len(prefix), len(rest), err, len(whole))
	}
}

func checkSlots(t *testing.T, rl *Relay, want int) {
	t.Helper()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.active != want || len(rl.activeByClient) != want {
		t.Errorf("slots = %d, client map entries = %d; want %d of each", rl.active, len(rl.activeByClient), want)
	}
}

func TestSenderResumesIntoOpenDownload(t *testing.T) {
	rl := newRelay(nil)
	rl.maxTransfers = 1
	url := startServer(t, rl)
	file := make([]byte, 256<<10)
	rand.Read(file)
	const n = 83_101
	sender := putAttempt(t, url, "", testResumeKey, len(file), file[:n])
	waitForWaiting(t, rl, 1)
	download := get(t, url+"/d/clip")
	prefix := readPrefix(t, download.Body, n)
	sender.Close()
	waitForStatus(t, rl, statePaused, waitingForSender)
	checkSlots(t, rl, 1)

	_, body := readPage(t, url+"/status/clip")
	var status statusInfo
	if err := json.Unmarshal([]byte(body), &status); err != nil || status.State != statePaused ||
		status.WaitingFor != waitingForSender || status.Bytes == nil || *status.Bytes != n ||
		status.Offset == nil || *status.Offset != n || status.Pause != 1 {
		t.Fatalf("paused status = %s, want sender, bytes and offset %d", body, n)
	}
	other := dial(t, url, "PUT /send/other HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1\r\n\r\nx")
	checkUploadResponse(t, other, http.StatusServiceUnavailable, "too many transfers right now")

	query := fmt.Sprintf("?offset=%d", n)
	const refusal = "this upload cannot resume at the requested offset"
	for _, tc := range []struct {
		query, key string
		length     int
	}{
		{query, "AQECAwQFBgcICQoLDA0ODw", len(file) - n},
		{query, "", len(file) - n},
		{"?offset=1", testResumeKey, len(file) - 1},
		{query, testResumeKey, len(file) - n + 1},
		{"?offset=+1", testResumeKey, len(file) - n},
		{query + "&offset=0", testResumeKey, len(file) - n},
	} {
		rejected := putAttempt(t, url, tc.query, tc.key, tc.length, nil)
		checkUploadResponse(t, rejected, http.StatusConflict, refusal)
		if status := rl.status("clip"); status.WaitingFor != waitingForSender || *status.Offset != n {
			t.Fatalf("refused PUT disturbed the pause: %+v", status)
		}
	}

	// Hold back a byte to test that a second copy of this PUT cannot claim it.
	resumed := putAttempt(t, url, query, testResumeKey, len(file)-n, file[n:len(file)-1])
	waitForStatus(t, rl, stateSending, "")
	checkUploadResponse(t, putAttempt(t, url, query, testResumeKey, len(file)-n, nil), http.StatusConflict, refusal)
	resumed.Write(file[len(file)-1:])
	rest, err := io.ReadAll(download.Body)
	checkFileHash(t, file, prefix, rest, err)
	checkUploadResponse(t, resumed, http.StatusOK, fmt.Sprintf("sent %d bytes", len(file)))
	checkStatus(t, url, "clip", http.StatusOK, stateDelivered)
	checkSlots(t, rl, 0)
}

func TestReceiverResumesFromSmallerOffset(t *testing.T) {
	for _, mode := range []string{"range", "plain restart", "If-Range mismatch"} {
		t.Run(mode, func(t *testing.T) {
			rl := newRelay(nil)
			url := startServer(t, rl)
			file := make([]byte, 256<<10)
			rand.Read(file)
			const sent, kept = 93_337, 11_011
			sender := putAttempt(t, url, "", testResumeKey, len(file), file[:sent])
			waitForWaiting(t, rl, 1)
			download := get(t, url+"/d/clip")
			tag := download.Header.Get("ETag")
			if len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' || download.Header.Get("Accept-Ranges") != "bytes" {
				t.Fatalf("download lacked a strong ETag or Accept-Ranges: %v", download.Header)
			}
			// Read all the way to sent so the server has passed sent bytes
			// through its response. Pretend the client only kept the prefix.
			prefix := readPrefix(t, download.Body, sent)[:kept]
			download.Body.Close()
			checkUploadResponse(t, sender, http.StatusFailedDependency, errWaitReceiver.Error())
			status := waitForStatus(t, rl, statePaused, waitingForReceiver)
			if *status.Bytes != sent {
				t.Fatalf("download position = %d, want %d", *status.Bytes, sent)
			}
			checkSlots(t, rl, 1)
			// Even the right key and length cannot restart the PUT while
			// Hopper still needs the receiver to pick a byte to start at.
			replay := putAttempt(t, url, "?offset=0", testResumeKey, len(file), nil)
			checkUploadResponse(t, replay, http.StatusConflict, "this upload cannot resume at the requested offset")
			checkUploadResponse(t, putAttempt(t, url, "", testResumeKey, len(file), file[:sent]), http.StatusConflict,
				"this ID is in use or was used before, choose a new one")
			for _, headers := range []string{
				"Range: bytes=-10\r\n",
				"Range: bytes=1-10\r\n",
				"Range: bytes=0-,1-\r\n",
				"Range: bytes=0-\r\nRange: bytes=1-\r\n",
				fmt.Sprintf("Range: bytes=%d-\r\n", sent+1),
				fmt.Sprintf("Range: bytes=%d-\r\n", len(file)),
			} {
				rejected, _ := getRange(t, url, headers).response(t)
				if rejected.StatusCode != http.StatusRequestedRangeNotSatisfiable ||
					rejected.Header.Get("Content-Range") != fmt.Sprintf("bytes */%d", len(file)) {
					t.Errorf("bad range %q: %d, %v", headers, rejected.StatusCode, rejected.Header)
				}
				rejected.Body.Close()
			}
			if status := rl.status("clip"); status.WaitingFor != waitingForReceiver || *status.Bytes != sent {
				t.Fatalf("rejected requests disturbed the pause: %+v", status)
			}
			page, _ := readPage(t, url+"/r/clip")
			if page.StatusCode != http.StatusOK {
				t.Fatalf("reopened link page got %d, want 200", page.StatusCode)
			}

			offset := kept
			headers := fmt.Sprintf("Range: bytes=%d-\r\nIf-Range: %s\r\n", offset, tag)
			wantCode := http.StatusPartialContent
			wantRange := fmt.Sprintf("bytes %d-%d/%d", offset, len(file)-1, len(file))
			if mode != "range" {
				offset, prefix, headers = 0, nil, ""
				wantCode, wantRange = http.StatusOK, ""
			}
			if mode == "If-Range mismatch" {
				headers = fmt.Sprintf("Range: bytes=%d-\r\nIf-Range: \"different-file\"\r\n", kept)
			}
			receiver := getRange(t, url, headers)
			status = waitForStatus(t, rl, statePaused, waitingForSender)
			if *status.Offset != int64(offset) {
				t.Fatalf("resume offset = %d, want %d", *status.Offset, offset)
			}
			resumed := putAttempt(t, url, fmt.Sprintf("?offset=%d", offset), testResumeKey, len(file)-offset, file[offset:])
			response, _ := receiver.response(t)
			if response.StatusCode != wantCode || response.ContentLength != int64(len(file)-offset) ||
				response.Header.Get("Content-Range") != wantRange || response.Header.Get("ETag") != tag {
				t.Fatalf("returning download: status %d, length %d, headers %v", response.StatusCode, response.ContentLength, response.Header)
			}
			rest, err := io.ReadAll(response.Body)
			response.Body.Close()
			checkFileHash(t, file, prefix, rest, err)
			checkUploadResponse(t, resumed, http.StatusOK, fmt.Sprintf("sent %d bytes", len(file)))
			checkSlots(t, rl, 0)
		})
	}
}

func TestResumeWaitExpires(t *testing.T) {
	for _, side := range []string{waitingForSender, waitingForReceiver} {
		t.Run(side, func(t *testing.T) {
			rl := newRelay(nil)
			rl.resumeWait = 500 * time.Millisecond
			rl.keepOutcome = 500 * time.Millisecond
			url := startServer(t, rl)
			sender := putAttempt(t, url, "", testResumeKey, 10, []byte("some"))
			waitForWaiting(t, rl, 1)
			download := get(t, url+"/d/clip")
			readPrefix(t, download.Body, 4)
			if side == waitingForSender {
				sender.Close()
			} else {
				download.Body.Close()
				checkUploadResponse(t, sender, http.StatusFailedDependency, errWaitReceiver.Error())
			}
			waitForStatus(t, rl, statePaused, side)
			checkSlots(t, rl, 1)
			if side == waitingForSender {
				if _, err := io.ReadAll(download.Body); err == nil || isTimeout(err) {
					t.Errorf("open download ended with %v, want a broken response", err)
				}
			}
			waitForStatus(t, rl, stateFailed, "")
			checkStatus(t, url, "clip", http.StatusOK, stateFailed)
			checkSlots(t, rl, 0)
			// The paused transfer now follows the same record lifetime as
			// other transfers. After that record expires, the ID can be used.
			waitForStatus(t, rl, "unknown", "")
			next := putAttempt(t, url, "", testResumeKey, 4, []byte("new!"))
			waitForWaiting(t, rl, 1)
			got, err := io.ReadAll(get(t, url+"/d/clip").Body)
			if string(got) != "new!" || err != nil {
				t.Errorf("new download = %q, %v", got, err)
			}
			checkUploadResponse(t, next, http.StatusOK, "sent 4 bytes")
		})
	}
}

func TestResumePauseLimit(t *testing.T) {
	rl := newRelay(nil)
	rl.maxPauses = 1
	url := startServer(t, rl)
	sender := putAttempt(t, url, "", testResumeKey, 6, []byte("ab"))
	waitForWaiting(t, rl, 1)
	download := get(t, url+"/d/clip")
	readPrefix(t, download.Body, 2)
	sender.Close()
	waitForStatus(t, rl, statePaused, waitingForSender)
	resume := putAttempt(t, url, "?offset=2", testResumeKey, 4, []byte("cd"))
	readPrefix(t, download.Body, 2)
	resume.Close()
	if _, err := io.ReadAll(download.Body); err == nil || isTimeout(err) {
		t.Errorf("download after two pauses ended with %v, want a broken response", err)
	}
	checkStatus(t, url, "clip", http.StatusOK, stateFailed)
	checkSlots(t, rl, 0)
}

func TestRangeWithoutKnownSize(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)
	sender := dial(t, url, "PUT /send/clip HTTP/1.1\r\nHost: localhost\r\nHopper-Resume-Key: "+testResumeKey+
		"\r\nTransfer-Encoding: chunked\r\n\r\n4\r\nfile\r\n0\r\n\r\n")
	waitForWaiting(t, rl, 1)
	download, _ := getRange(t, url, "Range: bytes=0-\r\n").response(t)
	defer download.Body.Close()
	got, err := io.ReadAll(download.Body)
	if download.StatusCode != http.StatusOK || !bytes.Equal(got, []byte("file")) || err != nil ||
		download.Header.Get("Accept-Ranges") != "" || download.Header.Get("ETag") != "" {
		t.Errorf("normal download = %q, %v, %v", got, err, download.Header)
	}
	checkUploadResponse(t, sender, http.StatusOK, "sent 4 bytes")
	checkSlots(t, rl, 0)
}

func TestReceiverLeavesDuringSenderPause(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)
	sender := putAttempt(t, url, "", testResumeKey, 9, []byte("one"))
	waitForWaiting(t, rl, 1)
	download := get(t, url+"/d/clip")
	readPrefix(t, download.Body, 3)
	sender.Close()
	waitForStatus(t, rl, statePaused, waitingForSender)
	download.Body.Close()
	waitForStatus(t, rl, statePaused, waitingForReceiver)

	again := getRange(t, url, "Range: bytes=3-\r\n")
	waitForStatus(t, rl, statePaused, waitingForSender)
	again.Close() // the returning receiver drops before the sender can join
	waitForStatus(t, rl, statePaused, waitingForReceiver)
	last := getRange(t, url, "Range: bytes=3-\r\n")
	waitForStatus(t, rl, statePaused, waitingForSender)
	resumed := putAttempt(t, url, "?offset=3", testResumeKey, 6, []byte("two"))
	response, _ := last.response(t)
	if got := string(readPrefix(t, response.Body, 3)); response.StatusCode != http.StatusPartialContent || got != "two" {
		t.Fatalf("returning download = %d, %q", response.StatusCode, got)
	}
	last.Close()
	checkUploadResponse(t, resumed, http.StatusFailedDependency, errWaitReceiver.Error())
	waitForStatus(t, rl, statePaused, waitingForReceiver)

	// This is the same key, offset and length as a PUT we just accepted.
	replayed := putAttempt(t, url, "?offset=3", testResumeKey, 6, []byte("twosix"))
	checkUploadResponse(t, replayed, http.StatusConflict, "this upload cannot resume at the requested offset")
	if status := rl.status("clip"); status.WaitingFor != waitingForReceiver || *status.Offset != 6 {
		t.Fatalf("replayed PUT changed the transfer: %+v", status)
	}

	finalReceiver := getRange(t, url, "Range: bytes=6-\r\n")
	waitForStatus(t, rl, statePaused, waitingForSender)
	finalSender := putAttempt(t, url, "?offset=6", testResumeKey, 3, []byte("six"))
	response, _ = finalReceiver.response(t)
	text, err := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusPartialContent || string(text) != "six" || err != nil {
		t.Errorf("returning download = %d, %q, %v", response.StatusCode, text, err)
	}
	checkUploadResponse(t, finalSender, http.StatusOK, "sent 9 bytes")
	checkSlots(t, rl, 0)
}

func TestStalledKeyedUploadCanResumeAtZero(t *testing.T) {
	rl := newRelay(nil)
	rl.idle = 300 * time.Millisecond
	url := startServer(t, rl)
	sender := putAttempt(t, url, "", testResumeKey, 4, nil)
	waitForWaiting(t, rl, 1)
	download := get(t, url+"/d/clip")
	checkUploadResponse(t, sender, http.StatusRequestTimeout, errSenderIdle.Error())
	status := waitForStatus(t, rl, statePaused, waitingForSender)
	if *status.Offset != 0 {
		t.Fatalf("stalled before first byte, offset = %d", *status.Offset)
	}
	checkUploadResponse(t, putAttempt(t, url, "", testResumeKey, 4, nil), http.StatusConflict,
		"this ID is in use or was used before, choose a new one")
	resumed := putAttempt(t, url, "?offset=0", testResumeKey, 4, []byte("file"))
	data, err := io.ReadAll(download.Body)
	if string(data) != "file" || err != nil {
		t.Errorf("resumed download = %q, %v", data, err)
	}
	checkUploadResponse(t, resumed, http.StatusOK, "sent 4 bytes")
}

func TestFirstRangeProbeCanRestartFromZero(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)
	file := make([]byte, 128<<10)
	rand.Read(file)
	sender := putAttempt(t, url, "", testResumeKey, len(file), file[:2])
	waitForWaiting(t, rl, 1)
	probe := getRange(t, url, "Range: bytes=0-1\r\n")
	first, _ := probe.response(t)
	if first.StatusCode != http.StatusOK || first.ContentLength != int64(len(file)) ||
		first.Header.Get("Content-Range") != "" || first.Header.Get("ETag") == "" {
		t.Fatalf("first response = %d, length %d, headers %v", first.StatusCode, first.ContentLength, first.Header)
	}
	if data := readPrefix(t, first.Body, 2); !bytes.Equal(data, file[:2]) {
		t.Fatalf("probe read the wrong two bytes: %x", data)
	}
	probe.Close()
	checkUploadResponse(t, sender, http.StatusFailedDependency, errWaitReceiver.Error())

	full := getRange(t, url, "")
	status := waitForStatus(t, rl, statePaused, waitingForSender)
	if *status.Offset != 0 {
		t.Fatalf("plain GET requested byte %d, want 0", *status.Offset)
	}
	resume := putAttempt(t, url, "?offset=0", testResumeKey, len(file), file)
	second, _ := full.response(t)
	defer second.Body.Close()
	got, err := io.ReadAll(second.Body)
	if second.StatusCode != http.StatusOK || second.ContentLength != first.ContentLength {
		t.Fatalf("full response = %d, length %d", second.StatusCode, second.ContentLength)
	}
	checkFileHash(t, file, nil, got, err)
	checkUploadResponse(t, resume, http.StatusOK, fmt.Sprintf("sent %d bytes", len(file)))
}

func TestSenderTakesOverStalledUpload(t *testing.T) {
	for _, staleOffset := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale offset=%v", staleOffset), func(t *testing.T) {
			rl := newRelay(nil)
			rl.idle = 15 * time.Second
			url := startServer(t, rl)
			file := make([]byte, 128<<10)
			rand.Read(file)
			const prefixSize = 65_291
			const refusal = "this upload cannot resume at the requested offset"
			old := putWithNumber(t, url, "", testResumeKey, len(file), file[:prefixSize], 1)
			waitForWaiting(t, rl, 1)
			download := get(t, url+"/d/clip")
			prefix := readPrefix(t, download.Body, prefixSize)
			started := time.Now()

			number := 2
			if staleOffset {
				// The old upload got one byte farther than the new PUT
				// expected. Its reply asks the sender to read the offset again.
				wrong := putWithNumber(t, url, fmt.Sprintf("?offset=%d", prefixSize-1), testResumeKey, len(file)-prefixSize+1, nil, number)
				checkUploadResponse(t, wrong, http.StatusConflict, refusal)
				status := waitForStatus(t, rl, statePaused, waitingForSender)
				if *status.Offset != prefixSize || status.Attempt != 1 {
					t.Fatalf("retry position = %d, previous attempt = %d", *status.Offset, status.Attempt)
				}
				number++
			}
			query := fmt.Sprintf("?offset=%d", prefixSize)
			length := len(file) - prefixSize
			current := putWithNumber(t, url, query, testResumeKey, length, file[prefixSize:len(file)-1], number)
			checkUploadResponse(t, old, http.StatusBadRequest, "upload was cut short")
			status := waitForStatus(t, rl, stateSending, "")
			if status.Attempt != int64(number) {
				t.Fatalf("active attempt = %d, want %d", status.Attempt, number)
			}

			for _, replay := range []int{1, number} {
				checkUploadResponse(t, putWithNumber(t, url, query, testResumeKey, length, nil, replay), http.StatusConflict, refusal)
			}
			current.Write(file[len(file)-1:])
			rest, err := io.ReadAll(download.Body)
			checkFileHash(t, file, prefix, rest, err)
			checkUploadResponse(t, current, http.StatusOK, fmt.Sprintf("sent %d bytes", len(file)))
			if elapsed := time.Since(started); elapsed >= rl.idle/2 {
				t.Errorf("takeover took %s with a %s idle deadline", elapsed, rl.idle)
			}
			checkSlots(t, rl, 0)
		})
	}
}

func TestReceiverTakesOverWithMatchingIfRange(t *testing.T) {
	rl := newRelay(nil)
	rl.idle = 15 * time.Second
	url := startServer(t, rl)
	file := make([]byte, 128<<10)
	rand.Read(file)
	const sent, kept = 73_331, 12_099
	sender := putAttempt(t, url, "", testResumeKey, len(file), file[:sent])
	waitForWaiting(t, rl, 1)
	original := get(t, url+"/d/clip")
	prefix := readPrefix(t, original.Body, kept)
	tag := original.Header.Get("ETag")
	rangeHeader := fmt.Sprintf("Range: bytes=%d-\r\n", kept)
	for _, tc := range []struct {
		validator string
		status    int
	}{
		{"", http.StatusRequestedRangeNotSatisfiable},
		{"If-Range: \"different-file\"\r\n", http.StatusNotFound},
	} {
		rejected, _ := getRange(t, url, rangeHeader+tc.validator).response(t)
		rejected.Body.Close()
		if rejected.StatusCode != tc.status {
			t.Fatalf("replacement with If-Range %q got %d, want %d", tc.validator, rejected.StatusCode, tc.status)
		}
	}
	checkStatus(t, url, "clip", http.StatusOK, stateSending)

	started := time.Now()
	receiver := getRange(t, url, rangeHeader+"If-Range: "+tag+"\r\n")
	status := waitForStatus(t, rl, statePaused, waitingForSender)
	if *status.Offset != kept || status.Pause != 1 {
		t.Fatalf("new receiver requested byte %d on pause %d", *status.Offset, status.Pause)
	}
	checkUploadResponse(t, sender, http.StatusFailedDependency, errWaitReceiver.Error())
	if _, err := io.ReadAll(original.Body); err == nil || isTimeout(err) {
		t.Errorf("old download ended with %v, want an interrupted response", err)
	}
	current := putAttempt(t, url, fmt.Sprintf("?offset=%d", kept), testResumeKey, len(file)-kept, file[kept:])
	part, _ := receiver.response(t)
	defer part.Body.Close()
	if part.StatusCode != http.StatusPartialContent || part.Header.Get("ETag") != tag {
		t.Fatalf("replacement download = %d, %v", part.StatusCode, part.Header)
	}
	rest, err := io.ReadAll(part.Body)
	checkFileHash(t, file, prefix, rest, err)
	checkUploadResponse(t, current, http.StatusOK, fmt.Sprintf("sent %d bytes", len(file)))
	if elapsed := time.Since(started); elapsed >= rl.idle/2 {
		t.Errorf("takeover took %s with a %s idle deadline", elapsed, rl.idle)
	}
	checkSlots(t, rl, 0)
}
