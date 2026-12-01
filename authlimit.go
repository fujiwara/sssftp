package sssftp

import (
	"context"
	"net"
	"sync"
	"time"
)

// AuthLimiter limits authentication attempts.
//
// The Server asks Allow before it serves a new connection and before each
// password attempt, and reports failures and successes with Record.
// Implementations must be safe for concurrent use and should return
// quickly: they run in the SSH handshake.
type AuthLimiter interface {
	// Allow reports whether an authentication attempt may proceed.
	// req.User is empty when a connection has just been accepted.
	Allow(ctx context.Context, req *AuthRequest) bool
	// Record reports the outcome of authentication.
	//
	// A failure is reported for each wrong password, and once for a
	// connection that ends without a login after it offered a public key,
	// whether the key was unknown or its signature did not verify: a
	// client may offer several keys before the right one, and that is not
	// several failures. A success is reported once per login.
	Record(ctx context.Context, req *AuthRequest, success bool)
}

// MemoryAuthLimiter is an AuthLimiter that allows a remote address a number
// of failures within a time window. While an address has that many
// failures in the window, its attempts are refused. The Server does not
// record a refused attempt as a failure, so an address is allowed again as
// its failures age out.
//
// The state is in memory and belongs to one process. Behind a load
// balancer each instance counts on its own, and the server must see the
// client's address, not the balancer's.
type MemoryAuthLimiter struct {
	maxFailures int
	window      time.Duration
	now         func() time.Time

	mu       sync.Mutex
	failures map[string][]time.Time // by address, oldest first
	calls    int
}

var _ AuthLimiter = (*MemoryAuthLimiter)(nil)

// NewMemoryAuthLimiter returns a limiter that allows maxFailures failures
// per window from one remote address. It panics unless both are positive:
// with anything else the limiter would refuse everything or nothing.
func NewMemoryAuthLimiter(maxFailures int, window time.Duration) *MemoryAuthLimiter {
	if maxFailures <= 0 || window <= 0 {
		panic("sssftp: NewMemoryAuthLimiter needs a positive number of failures and a positive window")
	}
	return &MemoryAuthLimiter{
		maxFailures: maxFailures,
		window:      window,
		now:         time.Now,
		failures:    make(map[string][]time.Time),
	}
}

// limiterKey is the address without the port.
func limiterKey(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

// Allow implements AuthLimiter.
func (l *MemoryAuthLimiter) Allow(_ context.Context, req *AuthRequest) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(limiterKey(req.RemoteAddr))) < l.maxFailures
}

// Record implements AuthLimiter. A success does not clear the failures of
// its address: one valid login must not buy more guesses.
func (l *MemoryAuthLimiter) Record(_ context.Context, req *AuthRequest, success bool) {
	if success {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := limiterKey(req.RemoteAddr)
	recent := l.recent(key)
	// Attempts that were allowed at the same time can fail past the
	// limit. Keep the newest maxFailures: the address is refused until
	// the oldest of those leaves the window.
	if len(recent) >= l.maxFailures {
		recent = recent[len(recent)-l.maxFailures+1:]
	}
	l.failures[key] = append(recent, l.now())
	l.sweep()
}

// recent drops the failures of key that have left the window and returns
// the rest.
func (l *MemoryAuthLimiter) recent(key string) []time.Time {
	times, ok := l.failures[key]
	if !ok {
		return nil
	}
	cutoff := l.now().Add(-l.window)
	i := 0
	for i < len(times) && !times[i].After(cutoff) {
		i++
	}
	if i == len(times) {
		delete(l.failures, key)
		return nil
	}
	times = times[i:]
	l.failures[key] = times
	return times
}

// sweep drops addresses whose failures have all left the window, now and
// then, so that addresses that never come back do not accumulate.
func (l *MemoryAuthLimiter) sweep() {
	l.calls++
	if l.calls < 1024 {
		return
	}
	l.calls = 0
	for key := range l.failures {
		l.recent(key)
	}
}
