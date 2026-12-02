package sssftp

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	// DefaultS3Timeout bounds the calls to S3 that carry no object data
	// and are answered at once: head, list, delete, and the start and the
	// abort of a multipart upload.
	DefaultS3Timeout = 30 * time.Second
	// DefaultS3StallTimeout is how long a connection to S3 that is in use
	// may go without a byte sent or received.
	DefaultS3StallTimeout = 5 * time.Minute
)

// s3Settings are the settings of a Server for its S3 clients.
type s3Settings struct {
	// timeout bounds the quick calls. Zero means no bound.
	timeout time.Duration
	// stallTimeout fails a call when no byte moves for this long. Zero
	// means no such check.
	stallTimeout time.Duration
	// maxAttempts is the number of attempts of a call. Zero leaves it to
	// the SDK.
	maxAttempts int
	// configure changes the options last.
	configure func(*s3.Options)
	// conns, if set, is told of the connections the client opens, so
	// that they can be closed when the client is done with.
	conns *connTracker
}

// connTracker knows the connections an S3 client has open, to close them
// when the client is no longer used. The HTTP transport of a client keeps
// connections for the next request, and nothing else would close those of
// a client that makes no more requests until the transport's idle timeout
// has passed, a minute and a half later.
type connTracker struct {
	mu     sync.Mutex
	conns  map[*trackedConn]struct{}
	closed bool
}

// track returns conn as a connection the tracker knows of. After closeAll
// it closes conn and fails: the client is not to be used any more.
func (t *connTracker) track(conn net.Conn) (net.Conn, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		conn.Close()
		return nil, net.ErrClosed
	}
	if t.conns == nil {
		t.conns = make(map[*trackedConn]struct{})
	}
	tc := &trackedConn{Conn: conn, tracker: t}
	t.conns[tc] = struct{}{}
	return tc, nil
}

// isClosed reports whether closeAll has been called.
func (t *connTracker) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// closeAll closes the connections that are open, and every one that is
// opened later.
func (t *connTracker) closeAll() {
	t.mu.Lock()
	conns := t.conns
	t.conns, t.closed = nil, true
	t.mu.Unlock()
	for tc := range conns {
		tc.Conn.Close()
	}
}

// trackedConn is a connection its tracker knows of until it is closed.
type trackedConn struct {
	net.Conn
	tracker *connTracker
}

func (c *trackedConn) Close() error {
	c.tracker.mu.Lock()
	delete(c.tracker.conns, c)
	c.tracker.mu.Unlock()
	return c.Conn.Close()
}

// apply sets up opts for the settings, before the embedding program's own
// function.
func (st s3Settings) apply(opts *s3.Options) {
	if st.maxAttempts > 0 {
		opts.RetryMaxAttempts = st.maxAttempts
	}
	if st.stallTimeout > 0 || st.conns != nil {
		opts.HTTPClient = awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
			if st.stallTimeout > 0 {
				// One request per connection at a time. With HTTP/2
				// several requests share a connection, and the bytes of
				// one would hide the stall of another.
				tr.ForceAttemptHTTP2 = false
				tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
			}
			dial := tr.DialContext
			if dial == nil {
				dial = (&net.Dialer{}).DialContext
			}
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				// Not even a connection that is closed at once: the
				// client is done with. track looks again, for a client
				// that is done with while this one is being opened.
				if st.conns != nil && st.conns.isClosed() {
					return nil, net.ErrClosed
				}
				conn, err := dial(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				if st.stallTimeout > 0 {
					conn = &stallConn{Conn: conn, timeout: st.stallTimeout}
				}
				if st.conns != nil {
					return st.conns.track(conn)
				}
				return conn, nil
			}
		})
	}
	if st.configure != nil {
		st.configure(opts)
	}
}

// stallConn is a connection that fails a read or a write when no byte has
// moved on it, in either direction, for its timeout. It must carry one
// request at a time, which is why the transport does not use HTTP/2.
//
// It is what notices a transfer that has stalled: a call with a body, or a
// download, cannot have a deadline for the whole of it, since it takes as
// long as the file is large. The time is counted from the last byte, so a
// request that S3 works on in silence, such as the completion of a large
// multipart upload, has the timeout to be answered in.
type stallConn struct {
	net.Conn
	timeout time.Duration
}

func (c *stallConn) Read(p []byte) (int, error) {
	c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
	return c.Conn.Read(p)
}

// Write also puts off the deadline of a read that is waiting: the HTTP
// client reads ahead for the response while it sends the request.
func (c *stallConn) Write(p []byte) (int, error) {
	c.Conn.SetDeadline(time.Now().Add(c.timeout))
	return c.Conn.Write(p)
}

// quickTimeoutAPI bounds the calls to S3 that carry no object data and are
// answered at once. The others are left to the stall timeout: a transfer
// takes as long as the file is large, and a copy or the completion of a
// multipart upload as long as S3 needs for the object.
type quickTimeoutAPI struct {
	s3API
	timeout time.Duration
}

// withQuickTimeout returns api with its quick calls bounded by timeout.
func withQuickTimeout(api s3API, timeout time.Duration) s3API {
	if timeout <= 0 {
		return api
	}
	return quickTimeoutAPI{s3API: api, timeout: timeout}
}

func (a quickTimeoutAPI) ListBuckets(ctx context.Context, in *s3.ListBucketsInput, opts ...func(*s3.Options)) (*s3.ListBucketsOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	return a.s3API.ListBuckets(ctx, in, opts...)
}

func (a quickTimeoutAPI) HeadBucket(ctx context.Context, in *s3.HeadBucketInput, opts ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	return a.s3API.HeadBucket(ctx, in, opts...)
}

func (a quickTimeoutAPI) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	return a.s3API.HeadObject(ctx, in, opts...)
}

func (a quickTimeoutAPI) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, opts ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	return a.s3API.DeleteObject(ctx, in, opts...)
}

func (a quickTimeoutAPI) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	return a.s3API.ListObjectsV2(ctx, in, opts...)
}

func (a quickTimeoutAPI) CreateMultipartUpload(ctx context.Context, in *s3.CreateMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	return a.s3API.CreateMultipartUpload(ctx, in, opts...)
}

func (a quickTimeoutAPI) AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput, opts ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	return a.s3API.AbortMultipartUpload(ctx, in, opts...)
}
