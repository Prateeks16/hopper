// Package internet holds what only a public server needs: limits on how much
// one client may do, the client's real address behind a proxy, and a file
// that keeps used links used across restarts. On a home network none of this
// runs. The relay package works without it, and main plugs it in only when
// Hopper starts with -internet.
package internet

import (
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Limits is the relay's Guard plug-in (see relay.Options). It counts requests
// per client in fixed windows and says who each client is.
type Limits struct {
	TrustProxy bool // believe X-Forwarded-For from a proxy on this computer

	upload *rateLimit // new uploads per client per hour
	page   *rateLimit // pages, files and downloads per client per minute
	status *rateLimit // status checks per client per minute
}

// NewLimits makes the limits a public Hopper uses.
func NewLimits(trustProxy bool) *Limits {
	return &Limits{
		TrustProxy: trustProxy,
		upload:     newRateLimit(60, time.Hour),
		page:       newRateLimit(120, time.Minute),
		// Each sender checks its status once a second, so status gets its
		// own, bigger allowance.
		status: newRateLimit(600, time.Minute),
	}
}

// ClientKey says which client a request comes from: its IPv4 address, or the
// /64 prefix of its IPv6 address.
func (l *Limits) ClientKey(r *http.Request) netip.Addr {
	return clientKey(clientIP(r, l.TrustProxy))
}

// Allow counts one request of a kind and returns how long the client must
// wait, or zero to let it through.
func (l *Limits) Allow(kind string, r *http.Request) time.Duration {
	limit := l.page
	switch kind {
	case "upload":
		limit = l.upload
	case "status":
		limit = l.status
	}
	return limit.retryAfter(clientIP(r, l.TrustProxy))
}

// A fixed window gives each client a fresh allowance at the start of the next
// minute (pages or status) or hour (uploads). We discard the counters when
// the next window starts. The cap bounds memory within a window.
const maxRateIPs = 16_384

type rateLimit struct {
	quota  int
	window time.Duration
	now    func() time.Time

	mu         sync.Mutex
	reset      time.Time
	used       map[netip.Addr]int
	warnedFull bool
}

func newRateLimit(quota int, window time.Duration) *rateLimit {
	return &rateLimit{quota: quota, window: window, now: time.Now}
}

// retryAfter counts one request and returns zero if it can go ahead.
func (l *rateLimit) retryAfter(ip netip.Addr) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	if !now.Before(l.reset) {
		l.reset = now.Truncate(l.window).Add(l.window)
		l.used = make(map[netip.Addr]int)
		l.warnedFull = false
	}
	key := clientKey(ip)
	count, tracked := l.used[key]
	if count >= l.quota {
		return l.reset.Sub(now)
	}
	if !tracked && len(l.used) >= maxRateIPs {
		// Keep counting known clients. Let newcomers through without adding
		// entries so a full map cannot lock them out for the whole window.
		if !l.warnedFull {
			log.Printf("rate limit: counter full at %d clients (%d requests per %s); allowing new clients until reset", maxRateIPs, l.quota, l.window)
			l.warnedFull = true
		}
		return 0
	}
	l.used[key]++
	return 0
}

func clientKey(ip netip.Addr) netip.Addr {
	// Devices can use many IPv6 addresses on the same /64. Count that
	// prefix as one client so changing the last 64 bits buys no new slots.
	ip = ip.Unmap()
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().Addr()
	}
	return ip
}

func clientIP(r *http.Request, trustProxy bool) netip.Addr {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	peer, _ := netip.ParseAddr(host)
	peer = peer.WithZone("").Unmap()

	// Anyone can send X-Forwarded-For and change it on each request to dodge
	// the limit. Only a trusted local proxy gets to tell us the client IP.
	if !trustProxy || !peer.IsLoopback() {
		return peer
	}
	fields := r.Header.Values("X-Forwarded-For")
	if len(fields) > 0 {
		last := fields[len(fields)-1]
		ip, err := netip.ParseAddr(strings.TrimSpace(last[strings.LastIndexByte(last, ',')+1:]))
		if err == nil {
			return ip.WithZone("").Unmap()
		}
	}
	return peer
}
