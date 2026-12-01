package sssftp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/pkg/sftp"
)

// ErrServerClosed is returned by Serve after Shutdown.
var ErrServerClosed = errors.New("sssftp: server closed")

// connState is what the Server knows of one connection for Shutdown.
// A nil *connState tracks nothing.
type connState struct {
	// cancel ends the context of the connection. That closes the
	// connection and ends what is being done for it: an authenticator
	// in the handshake, the S3 calls of a request.
	cancel context.CancelFunc

	// maxFiles is the number of handles the connection may have open at
	// once. Zero or less means no limit.
	maxFiles int
	// tenant counts the handles against the limit of the tenant. It is
	// set once the connection has logged in.
	tenant *tenantUse

	mu       sync.Mutex
	files    int  // open file and directory handles
	loggedIn bool // the SSH handshake has completed
	draining bool // no new handles; close once the open ones are closed
	// linger closes a draining connection a moment after its last handle
	// was closed and nothing has been written to it since. lingerGen
	// tells its callback whether a later one has replaced it.
	linger    *time.Timer
	lingerGen int
	// lingerEnd is when writes stop putting the close off.
	lingerEnd time.Time
}

// lingerDelay is how long a draining connection stays open after its last
// handle was closed, and after each write that follows. The reply to the
// close is written after the handler has returned, and the client must
// still receive it: it tells whether the upload was stored.
const lingerDelay = 100 * time.Millisecond

// lingerLimit bounds how long writes can put the close of a draining
// connection off. A client that keeps sending requests that need no
// handle, such as stat, would otherwise keep it open until the deadline.
const lingerLimit = time.Second

// errShuttingDown refuses to open a file or directory on a connection that
// is being closed for a shutdown.
var errShuttingDown = fmt.Errorf("the server is shutting down: %w", sftp.ErrSSHFxFailure)

// errTooManyOpenFiles refuses to open a file or directory on a connection
// that has as many open as it may.
var errTooManyOpenFiles = fmt.Errorf("too many open files on this connection: %w", errors.Join(sftp.ErrSSHFxFailure, ErrLimitExceeded))

// fileOpened counts a file or directory handle the client is opening. The
// function it returns counts the close of the handle, once however often
// it is called. It fails, and the handle must not be opened, on a
// connection that has as many handles open as it may
// (errTooManyOpenFiles), and on a draining connection (errShuttingDown):
// the transfers in progress are let to finish, and nothing new is started.
func (c *connState) fileOpened() (closed func(), err error) {
	if c == nil {
		return func() {}, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.draining {
		return nil, errShuttingDown
	}
	if c.maxFiles > 0 && c.files >= c.maxFiles {
		return nil, errTooManyOpenFiles
	}
	releaseTenant, err := c.tenant.acquireFile()
	if err != nil {
		return nil, err
	}
	c.files++
	return sync.OnceFunc(func() {
		releaseTenant()
		c.mu.Lock()
		defer c.mu.Unlock()
		c.files--
		if c.draining && c.files == 0 {
			c.closeSoon()
		}
	}), nil
}

// closeSoon closes the connection after lingerDelay, replacing an earlier
// such close. The caller holds c.mu.
func (c *connState) closeSoon() {
	if c.linger != nil {
		c.linger.Stop()
	} else {
		c.lingerEnd = time.Now().Add(lingerLimit)
	}
	// A timer that has fired cannot be stopped, and its callback may be
	// waiting for c.mu right now. The generation tells it that it has
	// been replaced.
	c.lingerGen++
	gen := c.lingerGen
	c.linger = time.AfterFunc(lingerDelay, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.lingerGen == gen {
			c.cancel()
		}
	})
}

// wrote is told of each SFTP packet written to the client. While the
// connection waits to be closed, a write puts the close off again, so that
// the replies still being written are not cut short.
func (c *connState) wrote() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.linger != nil && time.Now().Before(c.lingerEnd) {
		c.closeSoon()
	}
}

// setTenant sets what the handles of the connection are counted against,
// once the session is known.
func (c *connState) setTenant(tenant *tenantUse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tenant = tenant
}

// setLoggedIn marks the handshake as complete. It reports false if the
// connection is to be closed instead of served, because the server began
// to shut down during the handshake.
func (c *connState) setLoggedIn() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loggedIn = true
	return !c.draining
}

// drain closes the connection once its last open handle has been closed
// and the reply to that has been sent. A connection that has not logged in
// is closed now.
func (c *connState) drain() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.draining = true
	switch {
	case !c.loggedIn:
		c.cancel()
	case c.files == 0:
		// Not at once: the reply to a close that came just before the
		// shutdown may still be on its way out.
		c.closeSoon()
	}
}

// shutdownState is the part of a Server that Shutdown works on.
// The zero value is ready to use.
type shutdownState struct {
	mu     sync.Mutex
	closed bool
	// by pointer: a net.Listener need not be comparable
	listeners map[*net.Listener]struct{}
	conns     map[*connState]struct{}
}

func (s *shutdownState) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// addListener registers l and returns the function that removes it.
// It reports false after Shutdown.
func (s *shutdownState) addListener(l net.Listener) (remove func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false
	}
	if s.listeners == nil {
		s.listeners = make(map[*net.Listener]struct{})
	}
	key := &l
	s.listeners[key] = struct{}{}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.listeners, key)
	}, true
}

// addConn registers a connection that has just been accepted. It reports
// false after Shutdown: the connection is then not to be served.
func (s *shutdownState) addConn(c *connState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if s.conns == nil {
		s.conns = make(map[*connState]struct{})
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *shutdownState) removeConn(c *connState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
}

func (s *shutdownState) connCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// Shutdown stops the server without cutting off transfers.
//
// It stops accepting connections, closes the connections that have no file
// or directory open (a moment later, for a reply that may still be on its
// way out), and closes each of the others as soon as the client
// has closed what it had open and has been sent the reply. Such a
// connection may finish its transfers but not open another file or
// directory. Shutdown returns nil once every connection is
// closed. If ctx is done before that, it closes the remaining connections,
// which aborts their uploads, and returns the error of ctx.
//
// A connection is not given time for anything but the transfers in
// progress: a client that would have gone on to its next file finds the
// connection closed.
//
// After Shutdown, Serve returns ErrServerClosed and the Server cannot be
// used again. Serve returns once every connection has ended, which after
// the deadline of ctx can be later than Shutdown: a connection that was cut
// off still aborts its multipart uploads, and waits up to 30 seconds for
// the storage service to answer each.
func (s *Server) Shutdown(ctx context.Context) error {
	st := &s.shutdown
	st.mu.Lock()
	st.closed = true
	for l := range st.listeners {
		(*l).Close()
	}
	conns := make([]*connState, 0, len(st.conns))
	for c := range st.conns {
		conns = append(conns, c)
	}
	st.mu.Unlock()

	for _, c := range conns {
		c.drain()
	}

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for st.connCount() > 0 {
		select {
		case <-ctx.Done():
			// Canceling the connection's context also ends what it is
			// waiting for in S3, such as the completion of an upload,
			// so that Serve returns soon after.
			st.mu.Lock()
			for c := range st.conns {
				c.cancel()
			}
			st.mu.Unlock()
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}
