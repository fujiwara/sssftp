package sssftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The tests here run in virtual time (testing/synctest): a timer fires
// when the test has slept that long, at once, and exactly then. That makes
// "a moment after the last close" something to assert to the millisecond,
// and a goroutine left behind or a deadlock a failure of the test.

// drainEvent is something that happens to a connection.
type drainEvent struct {
	after time.Duration // since the event before
	kind  int
}

const (
	evOpen = iota
	evClose
	evWrite
	evDrain
	evLogin
	evKinds
)

// drainScenario is the life of one connection that is drained, made from
// the bytes of a fuzz input.
type drainScenario struct {
	events []drainEvent
}

func newDrainScenario(c *chooser) *drainScenario {
	s := &drainScenario{}
	for i := range 4 + c.n(40) {
		// Gaps around the two delays that matter, 100 ms and 1 s. Every
		// event is also a few microseconds later than a whole
		// millisecond, by another amount for each, so that none comes at
		// the very instant a timer set by another fires: that has no
		// order to assert.
		gap := time.Duration(c.n(40))*7*time.Millisecond + time.Duration(1+c.n(5))*time.Millisecond/2
		gap += time.Duration(i+1) * time.Microsecond
		s.events = append(s.events, drainEvent{after: gap, kind: c.n(evKinds)})
	}
	return s
}

// run plays the events on a connection in virtual time, and compares when
// the connection is closed with when it has to be.
func (s *drainScenario) run(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var (
			canceled  atomic.Int32
			cancelAt  time.Duration
			closeFns  []func()
			loggedIn  bool
			draining  bool
			files     int
			lingering bool          // the connection waits to be closed
			lingerEnd time.Duration // writes put the close off until then
			wantAt    = time.Duration(-1)
		)
		c := &connState{cancel: func() {
			if canceled.Add(1) == 1 {
				cancelAt = time.Since(start)
			}
		}}
		// closeSoon is what the model does where the connection does.
		closeSoon := func(now time.Duration) {
			if !lingering {
				lingering = true
				lingerEnd = now + lingerLimit
			}
			wantAt = now + lingerDelay
		}
		for i, ev := range s.events {
			time.Sleep(ev.after)
			synctest.Wait()
			now := time.Since(start)
			// The connection may have been closed while the test slept.
			gone := wantAt >= 0 && now > wantAt
			switch ev.kind {
			case evLogin:
				ok := c.setLoggedIn()
				if ok == draining {
					t.Errorf("event %d: a login on a connection with draining=%v was told %v", i, draining, ok)
				}
				loggedIn = true
			case evOpen:
				if !loggedIn {
					// no session yet to open a file in
					continue
				}
				closed, err := c.fileOpened()
				switch {
				case draining && !errors.Is(err, errShuttingDown):
					t.Errorf("event %d: a file was opened on a draining connection: %v", i, err)
				case !draining && err != nil:
					t.Errorf("event %d: a file could not be opened: %v", i, err)
				}
				if err == nil {
					closeFns = append(closeFns, closed)
					files++
				}
			case evClose:
				if len(closeFns) == 0 {
					continue
				}
				closeFns[0]()
				closeFns[0]() // a second call counts nothing
				closeFns = closeFns[1:]
				files--
				if draining && files == 0 && !gone {
					closeSoon(now)
				}
			case evWrite:
				c.wrote()
				if lingering && !gone && now < lingerEnd {
					closeSoon(now)
				}
			case evDrain:
				c.drain()
				if !draining {
					draining = true
					switch {
					case !loggedIn:
						wantAt = now // closed at once
					case files == 0:
						closeSoon(now)
					}
				} else if !gone {
					// A second drain is harmless, and like the first
					// it gives a connection without files a moment.
					switch {
					case !loggedIn:
						if wantAt < 0 {
							wantAt = now
						}
					case files == 0:
						closeSoon(now)
					}
				}
			}
			synctest.Wait()
			if n := canceled.Load(); n > 0 && wantAt < 0 {
				t.Fatalf("event %d: the connection was closed, and nothing asked for it", i)
			}
		}
		// Long enough for anything that is still to come.
		time.Sleep(lingerLimit + 2*lingerDelay)
		synctest.Wait()

		switch n := canceled.Load(); {
		case wantAt < 0 && n != 0:
			t.Errorf("the connection was closed after %v, and nothing asked for it", cancelAt)
		case wantAt >= 0 && n == 0:
			t.Errorf("the connection was not closed, want it closed after %v", wantAt)
		case wantAt >= 0 && cancelAt != wantAt && loggedInAtDrain(s.events):
			t.Errorf("the connection was closed after %v, want %v", cancelAt, wantAt)
		}
		// The files that are still open are closed now. That closes a
		// connection that was drained with them open, a moment later,
		// and no other.
		before := canceled.Load()
		closedLast := time.Since(start)
		for _, closed := range closeFns {
			closed()
		}
		time.Sleep(lingerLimit + 2*lingerDelay)
		synctest.Wait()
		n := canceled.Load()
		switch waited := draining && wantAt < 0 && len(closeFns) > 0; {
		case waited && n != 1:
			t.Errorf("a drained connection was closed %d times after its last file was closed, want once", n)
		case waited && cancelAt != closedLast+lingerDelay:
			t.Errorf("a drained connection was closed after %v, want %v: a moment after its last file", cancelAt, closedLast+lingerDelay)
		case !waited && n != before:
			t.Errorf("closing the files that were left closed the connection %d more times", n-before)
		}
	})
}

// loggedInAtDrain reports whether the connection has logged in before it
// is first drained. If not, the drain closes it at once, and a login and
// further drains after that can close it again: when it was closed first
// is all that is compared then.
func loggedInAtDrain(events []drainEvent) bool {
	for _, ev := range events {
		switch ev.kind {
		case evLogin:
			return true
		case evDrain:
			return false
		}
	}
	return true
}

// FuzzConnDrain plays opens, closes, writes, a login and drains on a
// connection at many moments, in virtual time, and checks that it is
// closed exactly when it has to be: a moment after its last file was
// closed, later for every reply written meanwhile, and no later than a
// second after it began to wait.
func FuzzConnDrain(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{10, 4, 0, 4, 1, 0, 0, 2, 1, 3, 5, 0, 1, 14, 0, 2, 3, 0, 2, 3, 0, 2})
	f.Add([]byte{30, 0, 0, 3, 3, 0, 2, 2, 0, 2, 2, 0, 2, 2, 0, 2, 2, 0, 2, 2, 0, 2})
	f.Add(bytes.Repeat([]byte{13, 1, 2, 9, 0, 3}, 20))
	f.Fuzz(func(t *testing.T, input []byte) {
		newDrainScenario(&chooser{data: input}).run(t)
	})
}

// TestConnDrainRandomScenarios runs FuzzConnDrain's check on inputs made at
// random. A failure names the seed to run again with.
func TestConnDrainRandomScenarios(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	if v := os.Getenv("SSSFTP_TEST_SEED"); v != "" {
		if _, err := fmt.Sscan(v, &seed); err != nil {
			t.Fatalf("SSSFTP_TEST_SEED: %v", err)
		}
	}
	rounds := 2000
	if testing.Short() {
		rounds = 200
	}
	for i := range rounds {
		rng := rand.New(rand.NewPCG(seed, uint64(i)))
		input := make([]byte, rng.IntN(150))
		for j := range input {
			input[j] = byte(rng.Uint32())
		}
		ok := t.Run(fmt.Sprintf("seed=%d/round=%d", seed, i), func(t *testing.T) {
			newDrainScenario(&chooser{data: input}).run(t)
		})
		if !ok {
			t.Fatalf("failed with SSSFTP_TEST_SEED=%d in round %d, input %v", seed, i, input)
		}
	}
}

// A connection whose last file is closed during a shutdown is closed a
// moment later, and a reply written in that moment puts it off, but not
// for ever.
func TestConnDrainLinger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var closedAfter time.Duration
		c := &connState{cancel: func() { closedAfter = time.Since(start) }}
		c.setLoggedIn()
		closed, err := c.fileOpened()
		if err != nil {
			t.Fatal(err)
		}
		c.drain()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if closedAfter != 0 {
			t.Fatalf("a connection with a file open was closed after %v", closedAfter)
		}
		// The file is closed at 10 s. A reply every 60 ms keeps the
		// connection for a second, and no longer.
		closed()
		for range 30 {
			time.Sleep(60 * time.Millisecond)
			c.wrote()
		}
		synctest.Wait()
		// The last write that counted was the one at 960 ms.
		if want := 10*time.Second + 960*time.Millisecond + lingerDelay; closedAfter != want {
			t.Errorf("the connection was closed after %v, want %v", closedAfter, want)
		}
	})
}

// recordingConn is a connection of which only the close is of interest.
type recordingConn struct {
	net.Conn
	closed atomic.Int32
	at     atomic.Int64 // when, in nanoseconds since the start
	start  time.Time
}

func (c *recordingConn) Close() error {
	if c.closed.Add(1) == 1 {
		c.at.Store(int64(time.Since(c.start)))
	}
	return nil
}

// A connection is closed when nothing has been served on it for the idle
// timeout, counted from the end of the last request, and never while one
// is being served.
func TestCloseWhenIdleInVirtualTime(t *testing.T) {
	const timeout = 10 * time.Minute
	logger := slog.New(slog.DiscardHandler)

	t.Run("idle from the start", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			nc := &recordingConn{start: time.Now()}
			go closeWhenIdle(t.Context(), logger, nc, newActivity(), timeout)
			time.Sleep(timeout - time.Second)
			synctest.Wait()
			if nc.closed.Load() != 0 {
				t.Fatal("the connection was closed before the timeout")
			}
			time.Sleep(timeout/4 + 2*time.Second)
			synctest.Wait()
			if nc.closed.Load() != 1 {
				t.Fatalf("the connection was closed %d times, want once", nc.closed.Load())
			}
			// checked a few times per timeout, so at most a quarter late
			if at := time.Duration(nc.at.Load()); at < timeout || at > timeout+timeout/4 {
				t.Errorf("the connection was closed after %v, want between %v and %v", at, timeout, timeout+timeout/4)
			}
		})
	})

	t.Run("a request that takes long", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			nc := &recordingConn{start: time.Now()}
			act := newActivity()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go closeWhenIdle(ctx, logger, nc, act, timeout)
			// A request that begins at five minutes and takes three
			// hours: the close of a large upload, say.
			time.Sleep(5 * time.Minute)
			end := act.begin()
			time.Sleep(3 * time.Hour)
			synctest.Wait()
			if nc.closed.Load() != 0 {
				t.Fatal("the connection was closed while a request was being served")
			}
			end()
			ended := time.Since(nc.start)
			time.Sleep(timeout - time.Second)
			synctest.Wait()
			if nc.closed.Load() != 0 {
				t.Fatal("the connection was closed before it had been idle for the timeout")
			}
			time.Sleep(timeout/4 + 2*time.Second)
			synctest.Wait()
			if at := time.Duration(nc.at.Load()); nc.closed.Load() != 1 || at < ended+timeout || at > ended+timeout+timeout/4 {
				t.Errorf("closed %d times, after %v; want once, between %v and %v after the request ended at %v",
					nc.closed.Load(), at, timeout, timeout+timeout/4, ended)
			}
		})
	})

	t.Run("requests now and then", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			nc := &recordingConn{start: time.Now()}
			act := newActivity()
			ctx, cancel := context.WithCancel(t.Context())
			go closeWhenIdle(ctx, logger, nc, act, timeout)
			// A request just before every timeout, for a day.
			for range 150 {
				time.Sleep(timeout - time.Second)
				act.begin()()
			}
			synctest.Wait()
			if nc.closed.Load() != 0 {
				t.Error("a connection that is used was closed as idle")
			}
			// The connection ends: the watcher has to end with it, or
			// the test fails for a goroutine that is left.
			cancel()
			synctest.Wait()
		})
	})
}

// Shutdown waits for the connections to end, and when its context is done
// closes the ones that are left and returns the context's error.
func TestShutdownInVirtualTime(t *testing.T) {
	t.Run("the connections end in time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &Server{}
			c := &connState{}
			// What serveConn does when the connection has been closed,
			// and as it does it: on a goroutine of its own, not in the
			// cancel, which Shutdown calls with its lock held.
			c.cancel = func() { go s.shutdown.removeConn(c) }
			c.setLoggedIn()
			closed, err := c.fileOpened()
			if err != nil {
				t.Fatal(err)
			}
			s.shutdown.addConn(c)

			start := time.Now()
			done := make(chan error, 1)
			go func() { done <- s.Shutdown(t.Context()) }()
			// a transfer that takes two more minutes
			time.Sleep(2 * time.Minute)
			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("Shutdown returned %v while a file was open", err)
			default:
			}
			closed()
			if err := <-done; err != nil {
				t.Errorf("Shutdown returned %v", err)
			}
			// the moment for the reply, and the tick Shutdown looks in
			if took := time.Since(start); took < 2*time.Minute+lingerDelay || took > 2*time.Minute+lingerDelay+10*time.Millisecond {
				t.Errorf("Shutdown returned after %v, want %v and at most 10 ms more", took, 2*time.Minute+lingerDelay)
			}
		})
	})

	t.Run("the deadline comes first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &Server{}
			var cut atomic.Int32
			c := &connState{}
			c.cancel = func() {
				cut.Add(1)
				go s.shutdown.removeConn(c)
			}
			c.setLoggedIn()
			if _, err := c.fileOpened(); err != nil {
				t.Fatal(err)
			}
			s.shutdown.addConn(c)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			start := time.Now()
			err := s.Shutdown(ctx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Shutdown returned %v, want the deadline", err)
			}
			if took := time.Since(start); took != 30*time.Second {
				t.Errorf("Shutdown returned after %v, want 30s", took)
			}
			if cut.Load() != 1 {
				t.Errorf("the connection that was left was closed %d times, want once", cut.Load())
			}
		})
	})
}
