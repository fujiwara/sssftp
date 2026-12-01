package sssftp

import (
	"sync"
	"testing"
	"time"
)

func TestConnLimits(t *testing.T) {
	var l connLimits
	if !l.acquire(2) || !l.acquire(2) {
		t.Fatal("a connection within the limit was refused")
	}
	if l.acquire(2) {
		t.Error("a connection past the limit was allowed")
	}
	l.release()
	if !l.acquire(2) {
		t.Error("a connection was refused after one was released")
	}
	for range 100 {
		if !l.acquire(0) {
			t.Fatal("a connection was refused without a limit")
		}
	}
}

func TestConnLimitsByUser(t *testing.T) {
	var l connLimits
	if !l.acquireUser("alice", 1) {
		t.Fatal("the first connection of a user was refused")
	}
	if l.acquireUser("alice", 1) {
		t.Error("a connection past the user's limit was allowed")
	}
	if !l.acquireUser("bob", 1) {
		t.Error("a connection of another user was refused")
	}
	l.releaseUser("alice")
	if !l.acquireUser("alice", 1) {
		t.Error("a connection was refused after the user's other one was released")
	}
	l.releaseUser("alice")
	l.releaseUser("bob")
	if len(l.byUser) != 0 {
		t.Errorf("%d users are kept without connections", len(l.byUser))
	}
	for range 100 {
		if !l.acquireUser("carol", 0) {
			t.Fatal("a connection was refused without a limit")
		}
	}
}

func TestActivity(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	a := newActivity()
	a.now = func() time.Time { return now }
	a.last = now

	now = now.Add(10 * time.Second)
	if got := a.idleFor(); got != 10*time.Second {
		t.Errorf("idle for %v, want 10s", got)
	}

	// A request being served is not idleness, however long it takes.
	endFirst := a.begin()
	now = now.Add(time.Hour)
	if got := a.idleFor(); got != 0 {
		t.Errorf("idle for %v while a request is served, want 0", got)
	}
	endSecond := a.begin()
	endFirst()
	now = now.Add(time.Hour)
	if got := a.idleFor(); got != 0 {
		t.Errorf("idle for %v while another request is served, want 0", got)
	}
	endSecond()

	// Idleness is counted from the end of the last request.
	now = now.Add(3 * time.Second)
	if got := a.idleFor(); got != 3*time.Second {
		t.Errorf("idle for %v, want 3s", got)
	}

	// A nil activity records nothing and does not panic.
	var none *activity
	none.begin()()
}

// While requests are served without a pause, the connection is never seen
// as idle for long, whatever the interleaving with the check.
func TestActivityConcurrent(t *testing.T) {
	a := newActivity()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					a.begin()()
				}
			}
		})
	}
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		if idle := a.idleFor(); idle > 100*time.Millisecond {
			t.Errorf("idle for %v while requests are served", idle)
			break
		}
	}
	close(stop)
	wg.Wait()
}

func TestIdleTimeoutDefault(t *testing.T) {
	for _, tc := range []struct {
		set, want time.Duration
	}{
		{0, DefaultIdleTimeout},
		{time.Minute, time.Minute},
		{-1, 0},
	} {
		if got := (&Server{IdleTimeout: tc.set}).idleTimeout(); got != tc.want {
			t.Errorf("IdleTimeout %v gives a timeout of %v, want %v", tc.set, got, tc.want)
		}
	}
}
