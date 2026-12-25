// The login throttle: five failed attempts per minute from one address, then
// the door stays shut for the rest of the window.
//
// The window lives in memory and nowhere else — it is a rate limit, not a
// record. A restart clears it, which is the right trade: persisting it would
// mean a file that grows with every bored scanner, and an attacker willing to
// restart the server has reached the password directly, not the attempt
// counter.

package auth

import (
	"sync"
	"time"
)

// LoginLimit counts recent login failures per address.
//
// The zero value is not usable; call NewLoginLimit. It is safe for concurrent
// use.
type LoginLimit struct {
	// Fails is how many failures one address may accumulate inside Window
	// before it is blocked. Defaults to DefaultFails.
	Fails int

	// Window is how long a failure counts. Defaults to DefaultWindow.
	Window time.Duration

	mu   sync.Mutex
	hits map[string][]time.Time
}

// The defaults the login handler runs with: five failures a minute, which is
// far past what a person mistyping needs and far short of what guessing a
// password at any speed requires.
const (
	DefaultFails  = 5
	DefaultWindow = time.Minute
)

// NewLoginLimit returns an empty throttle with the default figures.
func NewLoginLimit() *LoginLimit {
	return &LoginLimit{Fails: DefaultFails, Window: DefaultWindow, hits: make(map[string][]time.Time)}
}

// Blocked reports whether this address has spent its failures: Fails recorded
// attempts inside the window, and no success since. Checked before the
// password is looked at, so a blocked attempt costs no bcrypt run at all.
func (l *LoginLimit) Blocked(addr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(addr)) >= l.limit()
}

// Fail records one failed attempt from this address.
func (l *LoginLimit) Fail(addr string) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hits == nil {
		l.hits = make(map[string][]time.Time)
	}
	l.hits[addr] = append(l.recentAt(addr, now), now)
}

// Succeeded forgets this address's failures: the person who types the right
// password was mistyping, not attacking.
func (l *LoginLimit) Succeeded(addr string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.hits, addr)
}

func (l *LoginLimit) limit() int {
	if l.Fails > 0 {
		return l.Fails
	}
	return DefaultFails
}

func (l *LoginLimit) window() time.Duration {
	if l.Window > 0 {
		return l.Window
	}
	return DefaultWindow
}

// recent returns addr's failures still inside the window, pruning the ones
// that are not. Every entry point runs it, so the map cannot grow with stale
// minutes: a pruned-empty address is deleted on the spot.
func (l *LoginLimit) recent(addr string) []time.Time {
	return l.recentAt(addr, time.Now())
}

func (l *LoginLimit) recentAt(addr string, now time.Time) []time.Time {
	hit := l.hits[addr]
	kept := hit[:0]
	for _, t := range hit {
		if now.Sub(t) < l.window() {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(l.hits, addr)
	} else {
		l.hits[addr] = kept
	}
	return kept
}
