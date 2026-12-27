package sssftp

import (
	"fmt"
	"sync"
	"time"

	"github.com/pkg/sftp"
)

// errThrottledConnGone answers a read or a write that waited for its rate
// when the connection ended. Nobody is there to read it.
var errThrottledConnGone = fmt.Errorf("the connection ended: %w", sftp.ErrSSHFxConnectionLost)

// bucket is a token bucket: it holds up to a second of its rate, and what
// is taken from it past that is waited for. The zero value limits nothing.
type bucket struct {
	mu sync.Mutex
	// rate is what is added in a second, or zero for no limit.
	rate float64
	// tokens is what can be taken now. It is negative by what was taken
	// and is still being waited for.
	tokens float64
	last   time.Time
}

// setRate sets the rate, of which zero or less is no limit. What is being
// waited for stays owed.
func (b *bucket) setRate(rate int64, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := float64(max(rate, 0))
	if r == b.rate {
		return
	}
	b.fill(now)
	if b.rate == 0 {
		// from no limit: a full bucket
		b.tokens = r
	}
	b.rate = r
	b.tokens = min(b.tokens, r)
}

// fill adds what the time since the last call is worth. The caller holds
// b.mu.
func (b *bucket) fill(now time.Time) {
	if d := now.Sub(b.last); d > 0 {
		b.tokens = min(b.rate, b.tokens+d.Seconds()*b.rate)
	}
	b.last = now
}

// take takes n and returns how long the caller has to wait for it. More
// than the bucket holds can be taken: it is waited for the longer. Those
// who take while others wait are behind them.
func (b *bucket) take(n int64, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.rate == 0 {
		return 0
	}
	b.fill(now)
	b.tokens -= float64(n)
	if b.tokens >= 0 {
		return 0
	}
	return time.Duration(-b.tokens / b.rate * float64(time.Second))
}

// rateGroup is what limits the rates of a group of connections: those of
// a tenant. Nothing in it is about tenants, so that another group, such
// as the connections of a user, can have one of its own.
type rateGroup struct {
	upload, download bucket
	// operations is of SFTP operations, not of bytes.
	operations bucket
	// conns is the number of connections that have joined, guarded by
	// the mutex of the rateGroups it is in.
	conns int
}

// rateGroups keeps the rateGroup of each name that has connections. The
// zero value is ready to use.
type rateGroups struct {
	mu     sync.Mutex
	groups map[string]*rateGroup
}

// join adds a connection to the group of name, which gets the rates the
// connection came with: zero is no limit. The rates of a group are those
// of the connection that joined last, for all of them: a bucket has one
// rate. leave takes the connection out again; a group without connections
// is not kept.
func (g *rateGroups) join(name string, upload, download, operations int64) (group *rateGroup, leave func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	group = g.groups[name]
	if group == nil {
		group = &rateGroup{}
		if g.groups == nil {
			g.groups = make(map[string]*rateGroup)
		}
		g.groups[name] = group
	}
	group.conns++
	now := time.Now()
	group.upload.setRate(upload, now)
	group.download.setRate(download, now)
	group.operations.setRate(operations, now)
	return group, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		group.conns--
		if group.conns == 0 {
			delete(g.groups, name)
		}
	}
}

// waitTime adds up how long the requests of one file waited. Requests
// that wait at the same time count once: it is the time during which the
// transfer was held up, not the sum over its requests, of which a client
// sends many at once. The zero value is ready to use.
type waitTime struct {
	mu    sync.Mutex
	until time.Time
	total time.Duration
}

// add counts a wait of d that began at start.
func (w *waitTime) add(start time.Time, d time.Duration) {
	if d <= 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	end := start.Add(d)
	if start.After(w.until) {
		w.total += d
	} else if end.After(w.until) {
		w.total += end.Sub(w.until)
	}
	if end.After(w.until) {
		w.until = end
	}
}

func (w *waitTime) load() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.total
}

// throttle is what slows the transfers of one connection down: the groups
// it is in. A nil *throttle slows nothing.
type throttle struct {
	groups []*rateGroup
	// done, if set, ends a wait: the connection is gone.
	done <-chan struct{}
}

// upload waits until n bytes may be taken from the client, and returns
// how long that was. It reports false if the connection ended first.
func (t *throttle) upload(n int) (time.Duration, bool) {
	return t.wait(n, func(g *rateGroup) *bucket { return &g.upload })
}

// download is upload for bytes that are sent to the client.
func (t *throttle) download(n int) (time.Duration, bool) {
	return t.wait(n, func(g *rateGroup) *bucket { return &g.download })
}

// operation waits until another operation may begin.
func (t *throttle) operation() (time.Duration, bool) {
	return t.wait(1, func(g *rateGroup) *bucket { return &g.operations })
}

// wait takes n from the bucket of every group, one after another, and
// waits for each. With more than one group, what was taken from the
// first is not used while the next is waited for, so that the rate is a
// little below the lowest of them.
func (t *throttle) wait(n int, pick func(*rateGroup) *bucket) (waited time.Duration, ok bool) {
	if t == nil || n <= 0 {
		return 0, true
	}
	for _, g := range t.groups {
		d := pick(g).take(int64(n), time.Now())
		if d <= 0 {
			continue
		}
		timer := time.NewTimer(d)
		select {
		case <-timer.C:
			waited += d
		case <-t.done:
			timer.Stop()
			return waited, false
		}
	}
	return waited, true
}
