package sssftp

import (
	"net"
	"net/netip"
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

func TestConnLimitsByAddr(t *testing.T) {
	var l connLimits
	a := netip.MustParsePrefix("192.0.2.1/32")
	b := netip.MustParsePrefix("2001:db8:1:2::/64")
	if !l.acquireAddr(a, 2) || !l.acquireAddr(a, 2) {
		t.Fatal("a connection within the limit was refused")
	}
	if l.acquireAddr(a, 2) {
		t.Error("a connection past the limit was allowed")
	}
	if !l.acquireAddr(b, 2) {
		t.Error("a connection from another address was refused")
	}
	l.releaseAddr(a)
	if !l.acquireAddr(a, 2) {
		t.Error("a connection was refused after one was released")
	}
	l.releaseAddr(a)
	l.releaseAddr(a)
	l.releaseAddr(b)
	if len(l.byAddr) != 0 {
		t.Errorf("addresses with no connection are still counted: %v", l.byAddr)
	}
}

func TestAddrCounted(t *testing.T) {
	tcp := func(s string) net.Addr { return net.TCPAddrFromAddrPort(netip.MustParseAddrPort(s)) }
	for _, tt := range []struct {
		name string
		addr net.Addr
		want string // empty: not counted
	}{
		{"IPv4", tcp("192.0.2.1:1234"), "192.0.2.1/32"},
		{"IPv4, another port", tcp("192.0.2.1:5678"), "192.0.2.1/32"},
		{"IPv4 written as IPv6", tcp("[::ffff:192.0.2.1]:1234"), "192.0.2.1/32"},
		{"IPv6", tcp("[2001:db8:1:2:3:4:5:6]:1234"), "2001:db8:1:2::/64"},
		{"IPv6, another address of the /64", tcp("[2001:db8:1:2:ffff::1]:1234"), "2001:db8:1:2::/64"},
		{"IPv6 with a zone", tcp("[fe80::1%eth0]:1234"), "fe80::/64"},
		{"not a TCP address, but one with a port", addrString("198.51.100.7:22"), "198.51.100.7/32"},
		{"a Unix socket", &net.UnixAddr{Name: "/run/sssftp.sock", Net: "unix"}, ""},
		{"a pipe", addrString("pipe"), ""},
		{"none", nil, ""},
	} {
		got, ok := addrCounted(tt.addr)
		if tt.want == "" {
			if ok {
				t.Errorf("%s: counted as %s, want not counted", tt.name, got)
			}
			continue
		}
		if !ok || got.String() != tt.want {
			t.Errorf("%s: counted as %v (%v), want %s", tt.name, got, ok, tt.want)
		}
	}
}

// addrString is an address that is nothing but its text.
type addrString string

func (a addrString) Network() string { return "test" }
func (a addrString) String() string  { return string(a) }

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
