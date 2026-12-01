package sssftp

import (
	"net"
	"testing"
	"time"
)

func authRequestFrom(ip string, port int) *AuthRequest {
	return &AuthRequest{RemoteAddr: &net.TCPAddr{IP: net.ParseIP(ip), Port: port}}
}

func TestMemoryAuthLimiter(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	l := NewMemoryAuthLimiter(3, time.Minute)
	l.now = func() time.Time { return now }
	ctx := t.Context()
	a, b := authRequestFrom("192.0.2.1", 1000), authRequestFrom("192.0.2.2", 1000)

	for i := range 3 {
		if !l.Allow(ctx, a) {
			t.Fatalf("attempt %d was refused", i+1)
		}
		l.Record(ctx, a, false)
		now = now.Add(10 * time.Second)
	}
	// failures at 0s, 10s, 20s; now is 30s
	if l.Allow(ctx, a) {
		t.Error("an attempt after three failures was allowed")
	}
	if l.Allow(ctx, authRequestFrom("192.0.2.1", 2000)) {
		t.Error("an attempt from another port of the same address was allowed")
	}
	if !l.Allow(ctx, b) {
		t.Error("an attempt from another address was refused")
	}

	// A success does not clear the failures.
	l.Record(ctx, a, true)
	if l.Allow(ctx, a) {
		t.Error("an attempt was allowed after a success")
	}

	now = now.Add(31 * time.Second) // 61s: the failure at 0s has left the window
	if !l.Allow(ctx, a) {
		t.Error("an attempt was refused after a failure left the window")
	}
	l.Record(ctx, a, false)
	if l.Allow(ctx, a) {
		t.Error("an attempt after the third failure in the window was allowed")
	}

	now = now.Add(2 * time.Minute)
	if !l.Allow(ctx, a) {
		t.Error("an attempt was refused after all failures left the window")
	}
	if len(l.failures) != 0 {
		t.Errorf("%d addresses are kept after their failures left the window", len(l.failures))
	}
}

// Attempts that were allowed at the same time can all fail, past the limit.
// The newest failures are the ones that count.
func TestMemoryAuthLimiterOverlappingFailures(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	l := NewMemoryAuthLimiter(1, time.Minute)
	l.now = func() time.Time { return now }
	ctx := t.Context()
	a := authRequestFrom("192.0.2.1", 1000)

	l.Record(ctx, a, false) // at 0s
	now = now.Add(50 * time.Second)
	l.Record(ctx, a, false) // at 50s, from an attempt allowed before 0s
	now = now.Add(11 * time.Second)
	if l.Allow(ctx, a) {
		t.Error("an attempt at 61s was allowed 11s after a failure")
	}
	now = now.Add(50 * time.Second)
	if !l.Allow(ctx, a) {
		t.Error("an attempt at 111s was refused 61s after the last failure")
	}
}

func TestNewMemoryAuthLimiterRejectsInvalidSettings(t *testing.T) {
	for _, tc := range []struct {
		maxFailures int
		window      time.Duration
	}{{0, time.Minute}, {-1, time.Minute}, {3, 0}, {3, -time.Second}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("NewMemoryAuthLimiter(%d, %v) did not panic", tc.maxFailures, tc.window)
				}
			}()
			NewMemoryAuthLimiter(tc.maxFailures, tc.window)
		}()
	}
}

func TestMemoryAuthLimiterSweep(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	l := NewMemoryAuthLimiter(3, time.Minute)
	l.now = func() time.Time { return now }
	ctx := t.Context()
	for i := range 500 {
		l.Record(ctx, authRequestFrom("198.51.100.1", 1).withIP(i), false)
	}
	now = now.Add(time.Hour)
	// Addresses that never come back are dropped while others are recorded.
	for range 2000 {
		l.Record(ctx, authRequestFrom("192.0.2.1", 1), false)
		now = now.Add(time.Hour)
	}
	if len(l.failures) > 1 {
		t.Errorf("%d addresses are kept, want at most 1", len(l.failures))
	}
}

// withIP returns a request from a distinct address derived from n.
func (r *AuthRequest) withIP(n int) *AuthRequest {
	return &AuthRequest{RemoteAddr: &net.TCPAddr{IP: net.IPv4(10, 0, byte(n>>8), byte(n)), Port: 1}}
}
