package relay

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"
)

func putPart(t *testing.T, url, span, key, meta string, length, attempt int, data []byte) *rawClient {
	t.Helper()
	head := fmt.Sprintf("PUT /send/clip?name=private.txt HTTP/1.1\r\nHost: localhost\r\nContent-Range: bytes %s\r\nContent-Length: %d\r\nHopper-Upload-Attempt: %d\r\n", span, length, attempt)
	if key != "" {
		head += fmt.Sprintf("Hopper-Resume-Key: %s\r\n", key)
	}
	if meta != "" {
		head += fmt.Sprintf("Hopper-Meta: %s\r\n", meta)
	}
	return dial(t, url, head+"\r\n"+string(data))
}

func TestPartUploadsKeepOneDownloadOpen(t *testing.T) {
	rl := newRelay(nil)
	rl.maxPauses = 0
	rl.guard = &testGuard{uploads: 1} // parts after the first must not use up the quota
	url := startServer(t, rl)
	file := make([]byte, 100_000)
	rand.Read(file)
	sender := putPart(t, url, "0-39999/100000", testResumeKey, "", 40_000, 1, file[:40_000])
	waitForWaiting(t, rl, 1)
	download := get(t, url+"/d/clip")
	if download.ContentLength != int64(len(file)) {
		t.Fatalf("download length = %d, want %d", download.ContentLength, len(file))
	}
	prefix := readPrefix(t, download.Body, 40_000)
	checkUploadResponse(t, sender, http.StatusOK, "sent 40000 bytes")
	status := rl.status("clip")
	if status.State != stateSending || status.Pause != 0 || status.Offset != nil {
		t.Fatalf("clean boundary reported a paused upload: %+v", status)
	}
	sender = putPart(t, url, "40000-69999/100000", testResumeKey, "", 30_000, 2, file[40_000:70_000])
	prefix = append(prefix, readPrefix(t, download.Body, 30_000)...)
	checkUploadResponse(t, sender, http.StatusOK, "sent 70000 bytes")
	sender = putPart(t, url, "70000-99999/100000", testResumeKey, "", 30_000, 3, file[70_000:])
	rest, err := io.ReadAll(download.Body)
	checkFileHash(t, file, prefix, rest, err)
	checkUploadResponse(t, sender, http.StatusOK, "sent 100000 bytes")
	checkSlots(t, rl, 0)
}

func TestRejectedPartsLeaveActiveUploadAlone(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)
	file := []byte("firstpart-finish")
	sender := putPart(t, url, "0-9/16", testResumeKey, "", 10, 1, file[:4])
	waitForWaiting(t, rl, 1)
	download := get(t, url+"/d/clip")
	prefix := readPrefix(t, download.Body, 4)
	for _, tc := range []struct {
		name, span, key string
		length, status  int
	}{
		{"wrong start", "3-8/16", testResumeKey, 6, 409},
		{"wrong total", "4-9/17", testResumeKey, 6, 409},
		{"wrong length", "4-9/16", testResumeKey, 5, 400},
		{"missing key", "4-9/16", "", 6, 409},
		{"wrong key", "4-9/16", "AAAAAAAAAAAAAAAAAAAAAA", 6, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			part := putPart(t, url, tc.span, tc.key, "", tc.length, 2, make([]byte, tc.length))
			response, _ := part.response(t)
			response.Body.Close()
			if response.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d", response.StatusCode, tc.status)
			}
			if s := rl.status("clip"); s.State != stateSending || *s.Bytes != 4 || s.Attempt != 1 {
				t.Fatalf("valid upload was disturbed: %+v", s)
			}
		})
	}
	if _, err := sender.Write(file[4:10]); err != nil {
		t.Fatal(err)
	}
	prefix = append(prefix, readPrefix(t, download.Body, 6)...)
	checkUploadResponse(t, sender, http.StatusOK, "sent 10 bytes")
	last := putPart(t, url, "10-15/16", testResumeKey, "", 6, 2, file[10:])
	rest, err := io.ReadAll(download.Body)
	checkFileHash(t, file, prefix, rest, err)
	checkUploadResponse(t, last, http.StatusOK, "sent 16 bytes")
}

func TestMissingPartUsesIdleThenResumeWait(t *testing.T) {
	rl := newRelay(nil)
	rl.idle = 70 * time.Millisecond
	rl.resumeWait = 300 * time.Millisecond
	url := startServer(t, rl)
	first := putPart(t, url, "0-2/6", testResumeKey, "", 3, 1, []byte("abc"))
	waitForWaiting(t, rl, 1)
	download := get(t, url+"/d/clip")
	readPrefix(t, download.Body, 3)
	checkUploadResponse(t, first, http.StatusOK, "sent 3 bytes")
	s := waitForStatus(t, rl, statePaused, waitingForSender)
	if s.Pause != 1 || *s.Offset != 3 {
		t.Fatalf("missing part status = %+v", s)
	}
	waitForStatus(t, rl, stateFailed, "")
	if _, err := io.ReadAll(download.Body); err == nil {
		t.Fatal("short response appeared complete")
	}
	checkSlots(t, rl, 0)
}

func TestPartResumesAfterDropInsidePart(t *testing.T) {
	rl := newRelay(nil)
	url := startServer(t, rl)
	file := []byte("resume this part exactly")
	first := putPart(t, url, "0-15/24", testResumeKey, "", 16, 1, file[:7])
	waitForWaiting(t, rl, 1)
	download := get(t, url+"/d/clip")
	prefix := readPrefix(t, download.Body, 7)
	first.Close()
	s := waitForStatus(t, rl, statePaused, waitingForSender)
	if *s.Offset != 7 {
		t.Fatalf("resume offset = %d, want 7", *s.Offset)
	}
	last := putPart(t, url, "7-23/24", testResumeKey, "", 17, 2, file[7:])
	rest, err := io.ReadAll(download.Body)
	checkFileHash(t, file, prefix, rest, err)
	checkUploadResponse(t, last, http.StatusOK, "sent 24 bytes")
}

func TestPartMetadataOnlyAppearsEscapedOnReceivePage(t *testing.T) {
	var logs bytes.Buffer
	oldLog := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(oldLog) })
	rl := newRelay(nil)
	url := startServer(t, rl)
	file := bytes.Repeat([]byte{7}, 16)
	oversized := putPart(t, url, "0-15/16", testResumeKey, strings.Repeat("a", maxMetaSize+1), 16, 1, file)
	checkUploadResponse(t, oversized, http.StatusBadRequest, "invalid upload attempt number or encrypted metadata")

	meta := `" onmouseover="<opaque>&`
	first := putPart(t, url, "0-15/16", testResumeKey, meta, 16, 1, file)
	waitForWaiting(t, rl, 1)
	transfer, _ := rl.peek("clip")
	if transfer.meta != meta || transfer.name != encryptedFileName {
		t.Fatalf("stored metadata = %q, name = %q", transfer.meta, transfer.name)
	}
	_, page := readPage(t, url+"/r/clip")
	if !strings.Contains(page, `data-meta="&#34; onmouseover=&#34;&lt;opaque&gt;&amp;"`) ||
		strings.Contains(page, meta) || strings.Contains(page, "private.txt") {
		t.Fatalf("unexpected receive page: %s", page)
	}
	_, status := readPage(t, url+"/status/clip")
	download := get(t, url+"/d/clip")
	rest, err := io.ReadAll(download.Body)
	checkFileHash(t, file, nil, rest, err)
	checkUploadResponse(t, first, http.StatusOK, "sent 16 bytes")
	if h := download.Header.Get("Content-Disposition"); h != "attachment; filename=hopper-encrypted.bin" {
		t.Fatalf("encrypted content disposition = %q", h)
	}
	for _, output := range []string{logs.String(), status, fmt.Sprint(download.Header)} {
		if strings.Contains(output, "opaque") || strings.Contains(output, "private.txt") {
			t.Errorf("metadata appeared outside receive page: %s", output)
		}
	}
}
