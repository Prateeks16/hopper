package internet

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"hopper/relay"
)

// limitedHandler is a relay with these limits plugged in, as main builds it
// for -internet.
func limitedHandler(l *Limits) http.Handler {
	return relay.New(relay.Options{Guard: l, MaxPerClient: 5}, nil).Handler()
}

func TestRateLimitRecoversAndDropsOldIPs(t *testing.T) {
	now := time.Unix(0, 0)
	limit := newRateLimit(1, time.Minute)
	limit.now = func() time.Time { return now }
	old := netip.MustParseAddr("192.0.2.1")
	current := netip.MustParseAddr("192.0.2.2")
	if got := limit.retryAfter(old); got != 0 {
		t.Fatalf("first request had to wait %v", got)
	}
	now = now.Add(59*time.Second + time.Millisecond)
	if got := limit.retryAfter(old); got != 999*time.Millisecond {
		t.Fatalf("retry = %v, want 999ms", got)
	}
	now = now.Add(999 * time.Millisecond)
	if got := limit.retryAfter(current); got != 0 {
		t.Fatalf("new window had to wait %v", got)
	}
	if _, found := limit.used[old]; found || len(limit.used) != 1 {
		t.Fatalf("old IP still in counters: %v", limit.used)
	}
	if got := limit.retryAfter(old); got != 0 {
		t.Errorf("old IP had to wait %v in the new window", got)
	}
}

func TestRateLimitBoundsMemoryWithinWindow(t *testing.T) {
	var output bytes.Buffer
	originalOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(originalOutput) })

	now := time.Unix(0, 0)
	limit := newRateLimit(2, time.Minute)
	limit.now = func() time.Time { return now }
	for window := 1; window <= 2; window++ {
		for i := range maxRateIPs {
			ip := netip.AddrFrom4([4]byte{192, 0, byte(i >> 8), byte(i)})
			if retry := limit.retryAfter(ip); retry != 0 {
				t.Fatalf("IP %d was refused with room in the map", i)
			}
		}
		for _, address := range []string{"198.51.100.1", "198.51.100.2"} {
			if got := limit.retryAfter(netip.MustParseAddr(address)); got != 0 {
				t.Errorf("new IP with a full map had to wait %v", got)
			}
		}
		tracked := netip.MustParseAddr("192.0.0.0")
		if got := limit.retryAfter(tracked); got != 0 {
			t.Errorf("tracked IP had to wait %v with allowance left", got)
		}
		if got := limit.retryAfter(tracked); got != time.Minute {
			t.Errorf("tracked IP over quota: retry = %v, want 1m", got)
		}
		if got := len(limit.used); got != maxRateIPs {
			t.Errorf("IP count = %d, want %d", got, maxRateIPs)
		}
		if got := strings.Count(output.String(), "counter full"); got != window {
			t.Errorf("warning count = %d, want %d", got, window)
		}
		now = now.Add(time.Minute)
	}
	t.Logf("full map: new clients admitted, tracked clients still limited\n%s", strings.TrimSpace(output.String()))
}

func TestIPv6PrefixRateLimit(t *testing.T) {
	limit := NewLimits(false).upload
	limit.now = func() time.Time { return time.Unix(0, 0) }
	refused := 0
	for i := range maxRateIPs {
		ip := netip.MustParseAddr(fmt.Sprintf("2001:db8::%x:%x", i>>16, i&0xffff))
		if limit.retryAfter(ip) > 0 {
			refused++
		}
	}
	if refused != maxRateIPs-60 || len(limit.used) != 1 {
		t.Fatalf("one /64: refused %d, stored %d counters, want %d and 1", refused, len(limit.used), maxRateIPs-60)
	}
	ipv4Wait := limit.retryAfter(netip.MustParseAddr("192.0.2.50"))
	otherPrefixWait := limit.retryAfter(netip.MustParseAddr("2001:db8:0:1::1"))
	if ipv4Wait != 0 || otherPrefixWait != 0 {
		t.Errorf("new clients had to wait: IPv4 %v, other /64 %v", ipv4Wait, otherPrefixWait)
	}
	t.Logf("after %d addresses from one /64: %d refused, new IPv4 wait %s, other /64 wait %s", maxRateIPs, refused, ipv4Wait, otherPrefixWait)
}

func TestRequestLimitsAndHealth(t *testing.T) {
	l := NewLimits(false)
	now := time.Unix(0, 0)
	l.page = newRateLimit(2, time.Minute)
	l.status = newRateLimit(1, time.Minute)
	l.upload = newRateLimit(1, time.Hour)
	l.page.now = func() time.Time { return now }
	l.upload.now = l.page.now
	l.status.now = l.page.now
	handler := limitedHandler(l)

	check := func(method, path string, code int, retry string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code || w.Header().Get("Retry-After") != retry {
			t.Errorf("%s %s: got %d, Retry-After %q; want %d, %q",
				method, path, w.Code, w.Header().Get("Retry-After"), code, retry)
		}
		return w
	}
	check("GET", "/", 200, "")
	check("GET", "/status/missing", 404, "")
	check("GET", "/status/missing", 429, "60")
	check("GET", "/r/missing", 404, "")
	now = now.Add(59 * time.Second)
	check("GET", "/r/missing", 429, "1")
	check("PUT", "/send/bad.id", 400, "") // a separate quota from pages
	check("PUT", "/send/bad.id", 429, "3541")
	if w := check("GET", "/healthz", 200, ""); w.Body.String() != "ok\n" {
		t.Errorf("health response = %q, want ok", w.Body.String())
	}
	now = now.Add(time.Second)
	check("GET", "/r/missing", 404, "")
	check("GET", "/status/missing", 404, "")
	check("PUT", "/send/bad.id", 429, "3540")
	now = now.Add(59 * time.Minute)
	check("PUT", "/send/bad.id", 400, "")
}

func TestTenMinutesOfStatusPolling(t *testing.T) {
	l := NewLimits(false)
	now := time.Unix(0, 0)
	l.status.now = func() time.Time { return now }
	h := limitedHandler(l)
	for range 10 * 60 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/status/example", nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("status at %s = %d, want 404 for an unknown ID", now, w.Code)
		}
		now = now.Add(time.Second)
	}
}

func TestSharedIPPolling(t *testing.T) {
	l := NewLimits(false)
	now := time.Unix(0, 0)
	l.page.now = func() time.Time { return now }
	l.status.now = l.page.now
	handler := limitedHandler(l)
	got429 := 0
	for range 60 {
		for tab := range 3 {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("GET", fmt.Sprintf("/status/tab%d", tab), nil))
			switch w.Code {
			case http.StatusTooManyRequests:
				got429++
			case http.StatusNotFound: // these IDs are unknown, which is fine here
			default:
				t.Fatalf("status request returned %d, want 404", w.Code)
			}
		}
		now = now.Add(time.Second)
	}
	// Stay in the same window to catch a receive page that lost its allowance.
	now = now.Add(-time.Second)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/r/tab0", nil))
	t.Logf("3 tabs polling for one minute: %d status replies were 429; a receive page from the same IP then got %d", got429, w.Code)
	if got429 != 0 || w.Code == http.StatusTooManyRequests {
		t.Error("status polling interfered with the receive page")
	}
}

func TestClientIP(t *testing.T) {
	for _, test := range []struct {
		name, peer, header, want string
		trust                    bool
	}{
		{"off", "127.0.0.1:1234", "192.0.2.1", "127.0.0.1", false},
		{"last address", "[::1]:1234", "192.0.2.1, 2001:db8::2", "2001:db8::2", true},
		{"non-loopback", "192.0.2.3:1234", "192.0.2.1", "192.0.2.3", true},
		{"missing header", "127.0.0.1:1234", "", "127.0.0.1", true},
		{"bad last entry", "127.0.0.1:1234", "192.0.2.1, invalid", "127.0.0.1", true},
		{"mapped IPv4", "[::ffff:127.0.0.1]:1234", "::ffff:192.0.2.1", "192.0.2.1", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = test.peer
			r.Header.Add("X-Forwarded-For", "192.0.2.99")
			r.Header.Add("X-Forwarded-For", test.header)
			if got := clientIP(r, test.trust).String(); got != test.want {
				t.Errorf("client IP = %s, want %s", got, test.want)
			}
		})
	}
}

func TestRateLimitUsesProxyIPWhenEnabled(t *testing.T) {
	for _, trust := range []bool{false, true} {
		t.Run(fmt.Sprintf("trust=%v", trust), func(t *testing.T) {
			l := NewLimits(trust)
			l.page = newRateLimit(1, time.Minute)
			l.page.now = func() time.Time { return time.Unix(0, 0) }
			h := limitedHandler(l)
			for i, forwarded := range []string{"192.0.2.1, 192.0.2.2", "192.0.2.3, 192.0.2.4", "192.0.2.5, 192.0.2.2"} {
				r := httptest.NewRequest("GET", "/", nil)
				r.RemoteAddr = "127.0.0.1:9000"
				r.Header.Set("X-Forwarded-For", forwarded)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				want := http.StatusTooManyRequests
				if i == 0 || (trust && i == 1) {
					want = http.StatusOK
				}
				if w.Code != want {
					t.Errorf("request %d: status = %d, want %d", i+1, w.Code, want)
				}
			}
		})
	}
}
