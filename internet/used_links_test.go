package internet

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hopper/relay"
)

// serve runs a relay that remembers used links in store, as main builds it
// for -internet, and returns its address.
func serve(t *testing.T, store *UsedLinks) string {
	t.Helper()
	server := httptest.NewServer(relay.New(relay.Options{Outcomes: store}, nil).Handler())
	t.Cleanup(server.Close)
	return server.URL
}

func do(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(data)
}

// waitForState asks /status until the transfer reaches state.
func waitForState(t *testing.T, url, id, state string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if _, body := do(t, "GET", url+"/status/"+id, ""); strings.Contains(body, `"state":"`+state+`"`) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never reached %s", id, state)
}

func TestUsedLinkSurvivesRestart(t *testing.T) {
	const id = "one-use-link-private-ID"
	path := filepath.Join(t.TempDir(), "used-links")
	store, err := OpenUsedLinks(path)
	if err != nil {
		t.Fatal(err)
	}
	url := serve(t, store)
	uploaded := make(chan int, 1)
	go func() {
		code, _ := do(t, "PUT", url+"/send/"+id+"?name=private-file.txt", "the file contents")
		uploaded <- code
	}()
	waitForState(t, url, id, "waiting")
	if code, body := do(t, "GET", url+"/d/"+id, ""); code != http.StatusOK || body != "the file contents" {
		t.Fatalf("download = %d %q", code, body)
	}
	if code := <-uploaded; code != http.StatusOK {
		t.Fatalf("upload = %d, want 200", code)
	}

	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(saved))
	wantHash := fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	if len(fields) != 3 || fields[0] != wantHash || fields[1] != "delivered" {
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

	// A new relay, as after a restart, with the same file.
	restarted, err := OpenUsedLinks(path)
	if err != nil {
		t.Fatal(err)
	}
	url = serve(t, restarted)
	if code, _ := do(t, "PUT", url+"/send/"+id, "replay"); code != http.StatusConflict {
		t.Errorf("replay = %d, want 409", code)
	}
	if code, body := do(t, "GET", url+"/r/"+id, ""); code != http.StatusNotFound || !strings.Contains(body, "expired or was already used") {
		t.Errorf("old link = %d, want the gone page", code)
	}
	if code, body := do(t, "GET", url+"/status/"+id, ""); code != http.StatusOK || !strings.Contains(body, `"delivered"`) {
		t.Errorf("status = %d %s, want delivered", code, body)
	}
}

func TestLoadCompactsUsedLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "used-links")
	now := time.Now().UTC()
	line := func(id, state string, expiry time.Time) string {
		return fmt.Sprintf("%x %s %s\n", sha256.Sum256([]byte(id)), state, expiry.Format(time.RFC3339Nano))
	}
	live := line("live", "cancelled", now.Add(time.Hour))
	// Put corrupt lines before a valid one to show loading continues.
	seed := "broken line\n" + strings.Repeat("x", 10_000) + "\n" +
		line("bad-state", "waiting", now.Add(time.Hour)) +
		line("expired", "delivered", now.Add(-time.Minute)) + live
	if err := os.WriteFile(path, []byte(seed), 0600); err != nil {
		t.Fatal(err)
	}

	store, err := OpenUsedLinks(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := store.Lookup("live"); got != "cancelled" {
		t.Errorf("live state = %q, want cancelled", got)
	}
	for _, id := range []string{"expired", "bad-state"} {
		if got := store.Lookup(id); got != "" {
			t.Errorf("%s state = %q, want none", id, got)
		}
	}
	saved, err := os.ReadFile(path)
	if err != nil || string(saved) != live {
		t.Errorf("rewritten state file = %q, %v, want %q", saved, err, live)
	}
}

func TestRestoredLinkExpiresAtSavedTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "used-links")
	expires := time.Now().Add(300 * time.Millisecond)
	line := fmt.Sprintf("%x failed %s\n", linkHash("ends-soon"), expires.Format(time.RFC3339Nano))
	if err := os.WriteFile(path, []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenUsedLinks(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := store.Lookup("ends-soon"); got != "failed" {
		t.Fatalf("state before expiry = %q", got)
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		if store.Lookup("ends-soon") == "" {
			if time.Now().Before(expires) {
				t.Fatal("restored link was forgotten early")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("restored link was not forgotten at its saved expiry")
}

func TestAppendTriggersCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "used-links")
	store, err := OpenUsedLinks(path)
	if err != nil {
		t.Fatal(err)
	}
	old := fmt.Sprintf("%x delivered %s\n", linkHash("old"), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	// Use the same compaction path without ending 10,000 transfers.
	store.lines = 1
	store.compactAt = 2
	store.Save("new", "expired")
	saved, err := os.ReadFile(path)
	if err != nil || strings.Count(string(saved), "\n") != 1 || !strings.Contains(string(saved), fmt.Sprintf("%x ", linkHash("new"))) {
		t.Errorf("compacted state file = %q, %v", saved, err)
	}
}

func TestBadStatePathFailsAtStart(t *testing.T) {
	if _, err := OpenUsedLinks(filepath.Join(t.TempDir(), "missing", "used-links")); err == nil {
		t.Error("a state file in a missing folder opened without an error")
	}
}
