package relay

import (
	"net/http"
	"net/netip"
	"sync"
	"time"
)

// testGuard stands in for the internet package's limits in these tests. It
// takes the client from X-Forwarded-For, so one test can play many clients,
// and counts IPv6 addresses by their /64 as the real limits do.
type testGuard struct {
	mu      sync.Mutex
	uploads int // uploads still allowed; -1 means no limit
}

func (g *testGuard) ClientKey(r *http.Request) netip.Addr {
	ip, _ := netip.ParseAddr(r.Header.Get("X-Forwarded-For"))
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().Addr()
	}
	return ip
}

func (g *testGuard) Allow(kind string, r *http.Request) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if kind != "upload" || g.uploads < 0 {
		return 0
	}
	if g.uploads == 0 {
		return time.Hour
	}
	g.uploads--
	return 0
}
