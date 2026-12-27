package sssftp

import (
	"net"
	"net/netip"
	"sync"
	"time"
)

// DefaultMaxOpenFiles is the number of files and directories one connection
// may have open at once.
const DefaultMaxOpenFiles = 32

// DefaultIdleTimeout is how long a connection may go without an SFTP
// request, if Server.IdleTimeout is zero.
const DefaultIdleTimeout = 30 * time.Minute

// DefaultHandshakeTimeout is how long a connection may take to complete the
// SSH handshake, authentication included.
const DefaultHandshakeTimeout = 2 * time.Minute

// connLimits counts the connections of a Server against its limits.
// The zero value is ready to use.
type connLimits struct {
	mu      sync.Mutex
	total   int
	byUser  map[string]int
	byAddr  map[netip.Prefix]int
	uploads int
	// tenants counts what each tenant has in use.
	tenants tenantCounts
	// tenantRates limits the rates of each tenant.
	tenantRates rateGroups
}

// acquireUpload takes a slot for an upload. It reports false when max
// uploads are in progress already. A max of zero means no limit.
func (l *connLimits) acquireUpload(max int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if max > 0 && l.uploads >= max {
		return false
	}
	l.uploads++
	return true
}

func (l *connLimits) releaseUpload() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.uploads--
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

// acquireAddr takes a slot for a connection from the network that addr is
// counted as. It reports false when that network has max connections
// already. A max of zero means no limit.
func (l *connLimits) acquireAddr(addr netip.Prefix, max int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if max > 0 && l.byAddr[addr] >= max {
		return false
	}
	if l.byAddr == nil {
		l.byAddr = make(map[netip.Prefix]int)
	}
	l.byAddr[addr]++
	return true
}

func (l *connLimits) releaseAddr(addr netip.Prefix) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.byAddr[addr]--
	if l.byAddr[addr] <= 0 {
		delete(l.byAddr, addr)
	}
}

// addrCounted returns what the connections from addr are counted
// together as for MaxConnectionsPerAddress: the address itself for IPv4,
// and its /64 for IPv6, since a client there has a network of that size
// to take addresses from. It reports false for an address that is not an
// IP address, which is not limited.
func addrCounted(addr net.Addr) (netip.Prefix, bool) {
	var ip netip.Addr
	switch a := addr.(type) {
	case *net.TCPAddr:
		ip = a.AddrPort().Addr()
	case nil:
		return netip.Prefix{}, false
	default:
		ap, err := netip.ParseAddrPort(addr.String())
		if err != nil {
			return netip.Prefix{}, false
		}
		ip = ap.Addr()
	}
	if !ip.IsValid() {
		return netip.Prefix{}, false
	}
	// an IPv4 address written as IPv6 is the IPv4 address
	ip = ip.Unmap().WithZone("")
	bits := 64
	if ip.Is4() {
		bits = 32
	}
	return netip.PrefixFrom(ip, bits).Masked(), true
}

// activity tells whether a connection is idle: nothing is being served,
// and nothing has been for some time. A nil *activity records nothing.
type activity struct {
	now func() time.Time

	// One lock for both fields: read apart, a request that starts between
	// the two reads would look like a long idle time.
	mu   sync.Mutex
	busy int       // requests being served
	last time.Time // when the last one began or ended
}

func newActivity() *activity {
	a := &activity{now: time.Now}
	a.last = a.now()
	return a
}

// begin marks the start of serving a request and returns the function that
// marks its end. A request that takes long, such as the close that
// completes a large upload, keeps the connection from being idle.
func (a *activity) begin() (end func()) {
	if a == nil {
		return func() {}
	}
	a.mu.Lock()
	a.busy++
	a.last = a.now()
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		a.last = a.now()
		a.busy--
		a.mu.Unlock()
	}
}

// idleFor returns how long nothing has been served, or zero while
// something is.
func (a *activity) idleFor() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy > 0 {
		return 0
	}
	return a.now().Sub(a.last)
}
