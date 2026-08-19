package web

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// One password and no lockout means an attacker gets as many guesses as they
// have patience for. This is the counter that ends that: failures are tracked
// per client address, and enough of them close that address out for a while.
//
// State is in memory, so a restart forgets it. That is the right trade for a
// single container: an attacker cannot restart it, and an operator who has
// locked themselves out can.
//
// The address comes from the connection, never from a header. Nothing in this
// app trusts X-Forwarded-For — the whole auth model rests on not doing that —
// so behind a reverse proxy every client looks like the proxy and the limit
// becomes global. Documented rather than papered over.

const (
	loginMaxFailures = 5
	loginLockout     = 15 * time.Minute

	// The OIDC start endpoint makes us call the provider, so it is worth a cap
	// of its own — looser, because it is a redirect rather than a guess.
	oidcMaxStarts = 30
	oidcWindow    = time.Minute
)

type limiter struct {
	mu      sync.Mutex
	entries map[string]*limitEntry
	max     int
	window  time.Duration
}

type limitEntry struct {
	count int
	until time.Time
}

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{entries: map[string]*limitEntry{}, max: max, window: window}
}

// blocked reports whether this address is currently shut out, and for how long.
func (l *limiter) blocked(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	e, ok := l.entries[key]
	if !ok {
		return false, 0
	}
	if time.Now().After(e.until) {
		delete(l.entries, key)
		return false, 0
	}
	if e.count < l.max {
		return false, 0
	}
	return true, time.Until(e.until)
}

// fail records one failure and reports whether that was the one that locked the
// address out.
func (l *limiter) fail(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	e, ok := l.entries[key]
	if !ok || now.After(e.until) {
		e = &limitEntry{}
		l.entries[key] = e
	}
	e.count++
	// Each failure extends the window, so a slow drip of guesses cannot outlast
	// it by pausing.
	e.until = now.Add(l.window)

	// Bounded memory: an attacker cycling source addresses must not be able to
	// grow this map without limit. Expired entries go on the way past.
	if len(l.entries) > 1024 {
		for k, v := range l.entries {
			if now.After(v.until) {
				delete(l.entries, k)
			}
		}
	}
	return e.count >= l.max
}

// succeed forgets an address, so one correct password clears the slate.
func (l *limiter) succeed(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, key)
}

// clientKey identifies the caller for rate-limiting purposes: the connection's
// address, without the port, since a browser uses a new port per connection.
func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
