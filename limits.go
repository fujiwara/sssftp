package sssftp

import (
	"sync"
	"sync/atomic"
	"time"
)

// DefaultHandshakeTimeout is how long a connection may take to complete the
// SSH handshake, authentication included.
const DefaultHandshakeTimeout = 2 * time.Minute

// connLimits counts the connections of a Server against its limits.
// The zero value is ready to use.
type connLimits struct {
	mu     sync.Mutex
	total  int
	byUser map[string]int
}

// acquire takes a slot for a new connection. It reports false when max
// connections are open already. A max of zero means no limit.
func (l *connLimits) acquire(max int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if max > 0 && l.total >= max {
		return false
	}
	l.total++
	return true
}

func (l *connLimits) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
}

// acquireUser takes a slot for a connection of user. It reports false when
// the user has max connections already. A max of zero means no limit.
func (l *connLimits) acquireUser(user string, max int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if max > 0 && l.byUser[user] >= max {
		return false
	}
	if l.byUser == nil {
		l.byUser = make(map[string]int)
	}
	l.byUser[user]++
	return true
}

func (l *connLimits) releaseUser(user string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.byUser[user]--
	if l.byUser[user] <= 0 {
		delete(l.byUser, user)
	}
}

// activity tells whether a connection is idle: nothing is being served,
// and nothing has been for some time. A nil *activity records nothing.
type activity struct {
	busy atomic.Int64 // requests being served
	last atomic.Int64 // when the last one began or ended, in Unix nanoseconds
	now  func() time.Time
}

func newActivity() *activity {
	a := &activity{now: time.Now}
	a.last.Store(a.now().UnixNano())
	return a
}

// begin marks the start of serving a request and returns the function that
// marks its end. A request that takes long, such as the close that
// completes a large upload, keeps the connection from being idle.
func (a *activity) begin() (end func()) {
	if a == nil {
		return func() {}
	}
	a.busy.Add(1)
	a.last.Store(a.now().UnixNano())
	return func() {
		a.last.Store(a.now().UnixNano())
		a.busy.Add(-1)
	}
}

// idleFor returns how long nothing has been served, or zero while
// something is.
func (a *activity) idleFor() time.Duration {
	if a.busy.Load() > 0 {
		return 0
	}
	return a.now().Sub(time.Unix(0, a.last.Load()))
}
