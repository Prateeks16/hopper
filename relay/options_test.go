package relay

import (
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestSendPageSettings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		opts     Options
		want     []string
		dontWant []string
		dlHint   bool // whether /dl/ answers with the encrypted download hint
	}{
		{
			name: "home network",
			opts: Options{LinkBase: "http://192.168.1.9:8080"},
			want: []string{`data-encrypt="false"`, `data-link-base="http://192.168.1.9:8080"`, "Home network mode"},
		},
		{
			name:     "internet",
			opts:     Options{Encrypt: true},
			want:     []string{`data-encrypt="true"`, `data-link-base=""`},
			dontWant: []string{"Home network mode"},
			dlHint:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := startServer(t, New(tc.opts, nil))
			response, body := readPage(t, url+"/")
			if response.StatusCode != http.StatusOK {
				t.Fatalf("send page status = %d", response.StatusCode)
			}
			checkPageHeaders(t, response)
			for _, s := range tc.want {
				if !strings.Contains(body, s) {
					t.Errorf("send page is missing %q", s)
				}
			}
			for _, s := range tc.dontWant {
				if strings.Contains(body, s) {
					t.Errorf("send page contains %q", s)
				}
			}

			// /dl/ exists only for encrypted downloads.
			response, body = readPage(t, url+"/dl/token")
			if response.StatusCode != http.StatusNotFound || strings.Contains(body, "Open the download from its Hopper link.") != tc.dlHint {
				t.Errorf("/dl/: %d %q", response.StatusCode, body)
			}
		})
	}
}

// fakeOutcomes is an Outcomes that keeps everything in a map.
type fakeOutcomes struct {
	mu    sync.Mutex
	saved map[string]string
}

func (f *fakeOutcomes) Lookup(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.saved[id]
}

func (f *fakeOutcomes) Save(id, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saved[id] = state
}

func TestOutcomesAreSavedAndUsed(t *testing.T) {
	store := &fakeOutcomes{saved: map[string]string{"from-before": stateDelivered}}
	rl := New(Options{Outcomes: store}, nil)

	// An ID saved before a restart is refused, and its status is shown.
	if code := rl.add(&transfer{id: "from-before"}, 0); code != http.StatusConflict {
		t.Errorf("used ID: add = %d, want 409", code)
	}
	if got := rl.status("from-before").State; got != stateDelivered {
		t.Errorf("used ID: status = %q, want delivered", got)
	}

	// An ending is saved.
	if rl.add(&transfer{id: "ends-now"}, 0) != http.StatusOK || !rl.giveUp("ends-now", errNoReceiver) {
		t.Fatal("could not end transfer")
	}
	if got := store.Lookup("ends-now"); got != stateExpired {
		t.Errorf("saved state = %q, want expired", got)
	}
}

func TestStopSavesRunningTransfers(t *testing.T) {
	store := &fakeOutcomes{saved: map[string]string{}}
	rl := New(Options{Outcomes: store}, nil)
	if rl.add(&transfer{id: "waiting"}, 0) != http.StatusOK {
		t.Fatal("could not add transfer")
	}
	// A disconnected, resumable download can leave a paused transfer with
	// neither connection open.
	if rl.add(&transfer{id: "paused", resumable: true}, 0) != http.StatusOK {
		t.Fatal("could not add paused transfer")
	}
	rl.mu.Lock()
	rl.pauseTransfer(rl.records["paused"], waitingForReceiver, errReceiverLeft)
	rl.mu.Unlock()

	rl.Stop()
	for _, id := range []string{"paused", "waiting"} {
		if got := store.Lookup(id); got != stateStopped {
			t.Errorf("%s saved as %q, want stopped", id, got)
		}
	}
	// The transfers end when their connections are cut, after Stop. That
	// must not overwrite "stopped", and nothing new may start.
	rl.giveUp("waiting", errNoReceiver)
	if got := store.Lookup("waiting"); got != stateStopped {
		t.Errorf("after the end, waiting saved as %q, want stopped", got)
	}
	if code := rl.add(&transfer{id: "new"}, 0); code != http.StatusServiceUnavailable {
		t.Errorf("add after Stop = %d, want 503", code)
	}
}

func TestNoGuardMeansNoLimitPerClient(t *testing.T) {
	rl := New(Options{}, nil)
	for i := range defaultMaxTransfers {
		if code := rl.add(&transfer{id: strings.Repeat("x", i+1)}, 0); code != http.StatusOK {
			t.Fatalf("transfer %d from one client: %d, want 200", i+1, code)
		}
	}
	if code := rl.add(&transfer{id: "one-too-many"}, 0); code != http.StatusServiceUnavailable {
		t.Errorf("transfer over the total cap: %d, want 503", code)
	}
}
