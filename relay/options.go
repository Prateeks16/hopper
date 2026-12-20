package relay

import (
	"net/http"
	"net/netip"
	"strconv"
	"time"
)

// Options sets up a Relay. The zero value of every field means "use the
// default", so relay.New(relay.Options{}) is a working relay for a home network.
type Options struct {
	Idle         time.Duration // longest wait for progress during a copy (default 2 minutes)
	ResumeWait   time.Duration // how long a paused transfer may wait for its missing side (default 10 minutes)
	MaxTransfers int           // transfers at once, across everybody (default 20)
	MaxFileSize  int64         // in bytes; 0 means no limit

	// Encrypt makes the send page encrypt files in the browser before they
	// leave (see web/static/crypt.js). Browsers allow that only on https pages
	// and on localhost, so it is for the internet mode.
	Encrypt bool

	// LinkBase is the start of the links the send page shares, such as
	// "http://192.168.1.9:8080". Empty means the address the page was opened
	// at. On a home network the laptop may open the page as localhost, which
	// would mean nothing on a phone, so the local mode sets its Wi-Fi address.
	LinkBase string

	// The two plug-in points for a public server. Both stay nil on a home
	// network, where everybody on the Wi-Fi is trusted. The internet package
	// fills them in.
	Guard        Guard    // limits requests and transfers per client
	MaxPerClient int      // transfers at once from one client (only with a Guard)
	Outcomes     Outcomes // remembers used links across restarts
}

// Guard decides who may do what on a public server. An interface lists the
// methods a value must have; any type with these methods can be a Guard. The
// relay does not need to know how the counting works, only what it decides.
type Guard interface {
	// ClientKey says which client a request comes from, for counting
	// transfers per client.
	ClientKey(r *http.Request) netip.Addr

	// Allow counts one request of a kind ("page", "status" or "upload").
	// It returns zero to let it through, or how long the client must wait.
	Allow(kind string, r *http.Request) time.Duration
}

// Outcomes remembers how transfers ended, beyond the hour the relay keeps
// them in memory and across restarts, so that a used link stays used.
type Outcomes interface {
	Lookup(id string) string // the final state saved for an ID, or ""
	Save(id, state string)   // a transfer has ended this way
}

// New makes a relay. stopping is closed when the server begins to shut down,
// so that transfers waiting for a receiver can give up at once.
func New(opts Options, stopping <-chan struct{}) *Relay {
	rl := newRelay(stopping)
	if opts.Idle > 0 {
		rl.idle = opts.Idle
	}
	if opts.ResumeWait > 0 {
		rl.resumeWait = opts.ResumeWait
	}
	if opts.MaxTransfers > 0 {
		rl.maxTransfers = opts.MaxTransfers
	}
	rl.maxFileSize = opts.MaxFileSize
	rl.encrypt = opts.Encrypt
	rl.linkBase = opts.LinkBase
	rl.guard = opts.Guard
	rl.maxPerClient = opts.MaxPerClient
	rl.outcomes = opts.Outcomes
	return rl
}

// Stop runs once the server has stopped taking requests. Transfers still
// running are about to be cut off, so it saves them as stopped: after a
// restart their links must not work again.
func (rl *Relay) Stop() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.outcomes != nil {
		for id, rec := range rl.records {
			if rec.transfer != nil {
				rl.outcomes.Save(id, stateStopped)
			}
		}
	}
	rl.closing = true // from now on, refuse new transfers and save nothing more
}

// IsFinalState reports whether a state is one a transfer ends in. The
// internet package uses it to check the lines of its used-links file.
func IsFinalState(state string) bool {
	switch state {
	case stateDelivered, stateFailed, stateCancelled, stateExpired, stateStopped:
		return true
	}
	return false
}

// clientKey says which client a request comes from. Without a Guard every
// request counts as the same client, and there is no limit per client.
func (rl *Relay) clientKey(r *http.Request) netip.Addr {
	if rl.guard == nil {
		return netip.Addr{}
	}
	return rl.guard.ClientKey(r)
}

// usedState looks up an ID that is no longer in memory. The caller holds the lock.
func (rl *Relay) usedState(id string) string {
	if rl.outcomes == nil {
		return ""
	}
	return rl.outcomes.Lookup(id)
}

// allow asks the Guard whether a request may go ahead, and answers 429 Too Many
// Requests if not. Without a Guard everything is allowed.
func (rl *Relay) allow(kind string, w http.ResponseWriter, r *http.Request) bool {
	if rl.guard == nil {
		return true
	}
	retry := rl.guard.Allow(kind, r)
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

// limited wraps a page or status handler with allow.
func (rl *Relay) limited(kind string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if rl.allow(kind, w, r) {
			next(w, r)
		}
	}
}
