package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUsedLinkSurvivesRestart(t *testing.T) {
	const id = "one-use-link-private-ID"
	path := filepath.Join(t.TempDir(), "used-links")
	rl := newRelay(nil)
	if err := rl.loadUsedLinks(path); err != nil {
		t.Fatal(err)
	}
	url := startServer(t, rl)
	upload := send(t.Context(), url+"/send/"+id+"?name=private-file.txt", strings.NewReader("the file contents"))
	waitForWaiting(t, rl, 1)
	if body, err := io.ReadAll(get(t, url+"/d/"+id).Body); err != nil || string(body) != "the file contents" {
		t.Fatalf("download = %q, %v", body, err)
	}
	if got := waitForReply(t, upload); got.status != http.StatusOK {
		t.Fatalf("upload = %+v, want 200", got)
	}

	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(saved))
	wantHash := fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	if len(fields) != 3 || fields[0] != wantHash || fields[1] != stateDelivered {
		t.Fatalf("saved outcome = %q", saved)
	}
	expiry, err := time.Parse(time.RFC3339Nano, fields[2])
	if err != nil || time.Until(expiry) < 59*time.Minute || time.Until(expiry) > time.Hour {
		t.Errorf("expiry = %s, %v", expiry, err)
	}
	for _, private := range []string{id, "private-file.txt", "the file contents"} {
		if strings.Contains(string(saved), private) {
			t.Errorf("state file contains %q", private)
		}
	}

	restarted := newRelay(nil)
	if err := restarted.loadUsedLinks(path); err != nil {
		t.Fatal(err)
	}
	url = startServer(t, restarted)
	replay := send(t.Context(), url+"/send/"+id, strings.NewReader("replay"))
	if got := waitForReply(t, replay); got.status != http.StatusConflict {
		t.Errorf("replay = %+v, want 409", got)
	}
	response, body := readPage(t, url+"/r/"+id)
	if response.StatusCode != http.StatusNotFound || !strings.Contains(body, "expired or was already used") {
		t.Errorf("old link = %d, want the gone page", response.StatusCode)
	}
	checkStatus(t, url, id, http.StatusOK, stateDelivered)
}

func TestLoadCompactsUsedLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "used-links")
	now := time.Now().UTC()
	line := func(id, state string, expiry time.Time) string {
		return fmt.Sprintf("%x %s %s\n", sha256.Sum256([]byte(id)), state, expiry.Format(time.RFC3339Nano))
	}
	live := line("live", stateCancelled, now.Add(time.Hour))
	// Put corrupt lines before a valid one to show loading continues.
	seed := "broken line\n" + strings.Repeat("x", 10_000) + "\n" +
		line("bad-state", stateWaiting, now.Add(time.Hour)) +
		line("expired", stateDelivered, now.Add(-time.Minute)) + live
	if err := os.WriteFile(path, []byte(seed), 0600); err != nil {
		t.Fatal(err)
	}

	rl := newRelay(nil)
	if err := rl.loadUsedLinks(path); err != nil {
		t.Fatal(err)
	}
	if got := rl.status("live").State; got != stateCancelled {
		t.Errorf("live state = %q, want cancelled", got)
	}
	for _, id := range []string{"expired", "bad-state"} {
		if got := rl.status(id).State; got != "unknown" {
			t.Errorf("%s state = %q, want unknown", id, got)
		}
	}
	saved, err := os.ReadFile(path)
	if err != nil || string(saved) != live {
		t.Errorf("rewritten state file = %q, %v, want %q", saved, err, live)
	}
}

func TestRestoredLinkExpiresAtSavedTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "used-links")
	hash := sha256.Sum256([]byte("ends-soon"))
	expires := time.Now().Add(300 * time.Millisecond)
	line := fmt.Sprintf("%x failed %s\n", hash, expires.Format(time.RFC3339Nano))
	if err := os.WriteFile(path, []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	rl := newRelay(nil)
	if err := rl.loadUsedLinks(path); err != nil {
		t.Fatal(err)
	}
	if got := rl.status("ends-soon").State; got != stateFailed {
		t.Fatalf("state before expiry = %q", got)
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		rl.mu.Lock()
		_, exists := rl.usedLinks.entries[hash]
		rl.mu.Unlock()
		if !exists {
			if time.Now().Before(expires) {
				t.Fatal("restored link was forgotten early")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("restored link was not forgotten at its saved expiry")
}

func TestEmptyStatePathKeepsOutcomesInMemory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	rl := newRelay(nil)
	if err := rl.loadUsedLinks(""); err != nil {
		t.Fatal(err)
	}
	if rl.add(&transfer{id: "memory-only"}, 0) != http.StatusOK || !rl.giveUp("memory-only", errNoReceiver) {
		t.Fatal("could not end transfer")
	}
	if got := rl.status("memory-only").State; got != stateExpired {
		t.Errorf("state = %q, want expired", got)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Errorf("files created with an empty state path: %v, %v", files, err)
	}
}

func TestShutdownSavesStoppedLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "used-links")
	stopping := make(chan struct{})
	rl := newRelay(stopping)
	if err := rl.loadUsedLinks(path); err != nil {
		t.Fatal(err)
	}
	url := startServer(t, rl)
	upload := send(t.Context(), url+"/send/waiting", strings.NewReader("waiting"))
	waitForWaiting(t, rl, 1)

	// A disconnected, resumable download can leave a paused transfer with
	// neither connection open.
	if rl.add(&transfer{id: "paused", resumable: true}, 0) != http.StatusOK {
		t.Fatal("could not add paused transfer")
	}
	rl.mu.Lock()
	rl.pauseTransfer(rl.records["paused"], waitingForReceiver, errReceiverLeft)
	rl.mu.Unlock()
	close(stopping)
	if got := waitForReply(t, upload); got.status != http.StatusServiceUnavailable {
		t.Errorf("waiting upload = %+v, want 503", got)
	}
	rl.saveStoppedTransfers()

	restarted := newRelay(nil)
	if err := restarted.loadUsedLinks(path); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"paused", "waiting"} {
		if got := restarted.status(id).State; got != stateStopped {
			t.Errorf("%s state = %q, want stopped", id, got)
		}
	}
}

func TestAppendTriggersCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "used-links")
	rl := newRelay(nil)
	if err := rl.loadUsedLinks(path); err != nil {
		t.Fatal(err)
	}
	old := fmt.Sprintf("%x delivered %s\n", linkHash("old"), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	// Use the same compaction path without ending 10,000 transfers.
	rl.usedLinks.lines = 1
	rl.usedLinks.compactAt = 2
	if rl.add(&transfer{id: "new"}, 0) != http.StatusOK || !rl.giveUp("new", errNoReceiver) {
		t.Fatal("could not end transfer")
	}
	saved, err := os.ReadFile(path)
	if err != nil || strings.Count(string(saved), "\n") != 1 || !strings.Contains(string(saved), fmt.Sprintf("%x ", linkHash("new"))) {
		t.Errorf("compacted state file = %q, %v", saved, err)
	}
}
