package sssftp

import (
	"context"
	"crypto/tls"
	"math"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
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
	// httpClient, if set, is the HTTP client of the S3 client: the one
	// that all the clients of a Server share.
	httpClient aws.HTTPClient
}

// newSharedHTTPClient returns the HTTP client that the S3 clients of all
// connections use together, so that a connection to the storage service is
// used again by the next request, whichever SFTP connection makes it.
//
// It speaks HTTP/1.1 only, whatever the stall timeout: one request has one
// connection. With HTTP/2 the requests of all users would share one
// connection to a host, and the loss of that one would end them all.
//
// It keeps as many idle connections to a host as maxIdle says, and all of
// them if that is zero: there are never more than were in use at once, and
// each is closed after it has been idle for the SDK's default of a minute
// and a half. A limit below what is in use at once would have connections
// closed and opened again all the time. Nor is there a limit on the
// connections to a host in use: one would make requests wait.
//
// configure, if not nil, changes the transport first, from the defaults of
// the SDK: what is said above is set after it, and the stall timeout wraps
// the dialer it leaves.
//
// The client is frozen: the SDK copies a client it can build on when an
// S3 client is made with another defaults mode than the legacy one, and
// each copy would have connections of its own.
func newSharedHTTPClient(stallTimeout time.Duration, maxIdle int, configure func(*http.Transport)) aws.HTTPClient {
	return awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
		if configure != nil {
			configure(tr)
		}
		// HTTP/1.1 by every way a transport can be told otherwise.
		tr.ForceAttemptHTTP2 = false
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetHTTP1(true)
		if cfg := tr.TLSClientConfig; cfg != nil && len(cfg.NextProtos) > 0 {
			// A server that is offered h2 here would choose it, and
			// then be spoken to in HTTP/1.1.
			cfg = cfg.Clone()
			cfg.NextProtos = []string{"http/1.1"}
			tr.TLSClientConfig = cfg
		}
		tr.MaxIdleConns = 0
		tr.MaxIdleConnsPerHost = math.MaxInt32
		if maxIdle > 0 {
			tr.MaxIdleConnsPerHost = maxIdle
		}
		tr.MaxConnsPerHost = 0
		if stallTimeout <= 0 {
			return
		}
		// Every connection the transport makes, by whichever of its
		// dialers: one for TLS, if set, is used in place of the plain
		// one, and a connection it made would have no stall timeout.
		stalling := func(conn net.Conn, err error) (net.Conn, error) {
			if err != nil {
				return nil, err
			}
			return &stallConn{Conn: conn, timeout: stallTimeout}, nil
		}
		dial := tr.DialContext
		//lint:ignore SA1019 a transport may still have the deprecated dialer set
		if plain := tr.Dial; dial == nil && plain != nil {
			// the dialer the transport would use, were DialContext not
			// set here
			dial = func(_ context.Context, network, addr string) (net.Conn, error) { return plain(network, addr) }
		}
		if dial == nil {
			dial = (&net.Dialer{}).DialContext
		}
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return stalling(dial(ctx, network, addr))
		}
		if dialTLS := tr.DialTLSContext; dialTLS != nil {
			tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return stalling(dialTLS(ctx, network, addr))
			}
		}
		//lint:ignore SA1019 a transport may still have the deprecated dialer set
		if dialTLS := tr.DialTLS; dialTLS != nil {
			tr.DialTLS = func(network, addr string) (net.Conn, error) {
				return stalling(dialTLS(network, addr))
			}
		}
	}).Freeze()
}

// defaultHTTPClient is the HTTP client of the S3 clients that are made
// without a Server: those that verify an access key.
var defaultHTTPClient = sync.OnceValue(func() aws.HTTPClient {
	return newSharedHTTPClient(DefaultS3StallTimeout, 0, nil)
})

// apply sets up opts for the settings, before the embedding program's own
// function.
func (st s3Settings) apply(opts *s3.Options) {
	if st.maxAttempts > 0 {
		opts.RetryMaxAttempts = st.maxAttempts
	}
	if st.httpClient != nil {
		opts.HTTPClient = st.httpClient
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
