package main

import (
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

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

func (l *rateLimit) wrap(trustProxy bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if l.allow(w, r, trustProxy) {
			next(w, r)
		}
	}
}

func (l *rateLimit) allow(w http.ResponseWriter, r *http.Request, trustProxy bool) bool {
	retry := l.retryAfter(clientIP(r, trustProxy))
	if retry == 0 {
		return true
	}
	seconds := (retry + time.Second - 1) / time.Second // round up
	w.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodPut {
		refuseUpload(w, "too many requests", http.StatusTooManyRequests)
	} else {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
	}
	return false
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
