package sssftp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/pkg/sftp"
)

// newTestS3 returns a client for the S3 that handler pretends to be.
func newTestS3(t *testing.T, st s3Settings, handler http.HandlerFunc) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	// the HTTP client a Server with these settings would give its clients
	st.httpClient = newSharedHTTPClient(st.stallTimeout, 0, nil)
	return newS3Client(&Session{
		Endpoint:     srv.URL,
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", ""),
	}, st)
}

// A quick call to an S3 that does not answer ends at the timeout.
func TestQuickTimeout(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	client := newTestS3(t, s3Settings{maxAttempts: 1}, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	api := withQuickTimeout(client, 200*time.Millisecond)

	for name, call := range map[string]func(ctx context.Context) error{
		"HeadObject": func(ctx context.Context) error {
			_, err := api.HeadObject(ctx, &s3.HeadObjectInput{Bucket: new("bucket"), Key: new("key")})
			return err
		},
		"HeadBucket": func(ctx context.Context) error {
			_, err := api.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: new("bucket")})
			return err
		},
		"ListObjectsV2": func(ctx context.Context) error {
			_, err := api.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: new("bucket")})
			return err
		},
		"ListBuckets": func(ctx context.Context) error {
			_, err := api.ListBuckets(ctx, &s3.ListBucketsInput{})
			return err
		},
		"DeleteObject": func(ctx context.Context) error {
			_, err := api.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: new("bucket"), Key: new("key")})
			return err
		},
		"CreateMultipartUpload": func(ctx context.Context) error {
			_, err := api.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: new("bucket"), Key: new("key")})
			return err
		},
		"AbortMultipartUpload": func(ctx context.Context) error {
			_, err := api.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: new("bucket"), Key: new("key"), UploadId: new("id")})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			err := call(t.Context())
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("the call ended with %v, want a deadline error", err)
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Errorf("the call took %v", elapsed)
			}
			// The client is answered with an SFTP failure.
			if got := sftpError(err); !errors.Is(got, sftp.ErrSSHFxFailure) {
				t.Errorf("the SFTP error is %v, want a failure", got)
			}
		})
	}
}

// Without a timeout the client is used as it is.
func TestQuickTimeoutDisabled(t *testing.T) {
	client := newTestS3(t, s3Settings{}, func(http.ResponseWriter, *http.Request) {})
	if api := withQuickTimeout(client, 0); api != s3API(client) {
		t.Error("the client was wrapped although no timeout is set")
	}
}

// A download whose body stops coming ends at the stall timeout, and one
// that keeps coming, however slowly, does not.
func TestStallTimeout(t *testing.T) {
	const size = 1000
	body := make([]byte, size)
	// serve sends the first half, then the second after wait or never.
	serve := func(wait time.Duration, release <-chan struct{}) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(http.StatusOK)
			w.Write(body[:size/2])
			w.(http.Flusher).Flush()
			if wait > 0 {
				// in steps shorter than the stall timeout
				for range 4 {
					time.Sleep(wait / 4)
					w.Write(body[size/2 : size/2+1])
					w.(http.Flusher).Flush()
				}
				w.Write(body[size/2+4:])
				return
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	}
	get := func(t *testing.T, client *s3.Client) (int, error) {
		out, err := client.GetObject(t.Context(), &s3.GetObjectInput{Bucket: new("bucket"), Key: new("key")})
		if err != nil {
			return 0, err
		}
		defer out.Body.Close()
		got, err := io.ReadAll(out.Body)
		return len(got), err
	}

	t.Run("a body that stops", func(t *testing.T) {
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		client := newTestS3(t, s3Settings{stallTimeout: 300 * time.Millisecond, maxAttempts: 1}, serve(0, release))
		start := time.Now()
		n, err := get(t, client)
		if err == nil {
			t.Fatalf("the download of a body that stopped succeeded with %d bytes", n)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("the stall was noticed after %v", elapsed)
		}
	})

	t.Run("a slow body", func(t *testing.T) {
		// The whole body takes longer than the stall timeout, but no
		// pause in it does.
		client := newTestS3(t, s3Settings{stallTimeout: 400 * time.Millisecond, maxAttempts: 1}, serve(800*time.Millisecond, nil))
		n, err := get(t, client)
		if err != nil || n != size {
			t.Errorf("the slow download gave %d bytes and %v, want %d and no error", n, err, size)
		}
	})

	t.Run("no stall timeout", func(t *testing.T) {
		client := newTestS3(t, s3Settings{maxAttempts: 1}, serve(600*time.Millisecond, nil))
		n, err := get(t, client)
		if err != nil || n != size {
			t.Errorf("the download gave %d bytes and %v, want %d and no error", n, err, size)
		}
	})
}

// Over TLS, where the HTTP client would otherwise use HTTP/2 and share one
// connection between requests, a stalled request is still noticed while
// another one keeps moving.
func TestStallTimeoutWithConcurrentRequestsOverTLS(t *testing.T) {
	for _, dialer := range []string{"the transport's", "DialTLSContext", "DialTLS"} {
		t.Run(dialer, func(t *testing.T) { testStallTimeoutOverTLS(t, dialer) })
	}
}

// testStallTimeoutOverTLS has two downloads at once, of which one stalls,
// over connections made by the given TLS dialer of the transport.
func testStallTimeoutOverTLS(t *testing.T, dialer string) {
	release := make(chan struct{})
	var protocols sync.Map
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocols.Store(r.Proto, true)
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		w.Write(make([]byte, 10))
		w.(http.Flusher).Flush()
		if strings.HasSuffix(r.URL.Path, "/stalled") {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		// a body that keeps coming for longer than the stall timeout
		for range 99 {
			time.Sleep(15 * time.Millisecond)
			w.Write(make([]byte, 10))
			w.(http.Flusher).Flush()
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	client := newS3Client(&Session{
		Endpoint:     srv.URL,
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", ""),
	}, s3Settings{maxAttempts: 1, httpClient: newSharedHTTPClient(400*time.Millisecond, 0, func(tr *http.Transport) {
		// trust the test server
		cfg := &tls.Config{RootCAs: roots}
		tr.TLSClientConfig = cfg
		// A TLS dialer of the embedding program is used in place of
		// the plain one, and has to get the stall timeout as well.
		dialTLS := func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			c := cfg.Clone()
			c.ServerName = host
			return (&tls.Dialer{Config: c}).DialContext(ctx, network, addr)
		}
		switch dialer {
		case "DialTLSContext":
			tr.DialTLSContext = dialTLS
		case "DialTLS":
			tr.DialTLS = func(network, addr string) (net.Conn, error) {
				return dialTLS(context.Background(), network, addr)
			}
		}
	})})
	get := func(key string) (int, error) {
		out, err := client.GetObject(t.Context(), &s3.GetObjectInput{Bucket: new("bucket"), Key: &key})
		if err != nil {
			return 0, err
		}
		defer out.Body.Close()
		got, err := io.ReadAll(out.Body)
		return len(got), err
	}

	type result struct {
		n   int
		err error
	}
	moving, stalled := make(chan result, 1), make(chan result, 1)
	go func() { n, err := get("moving"); moving <- result{n, err} }()
	go func() { n, err := get("stalled"); stalled <- result{n, err} }()

	select {
	case res := <-stalled:
		if res.err == nil {
			t.Errorf("the stalled download succeeded with %d bytes", res.n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stalled download was not ended while another request was moving")
	}
	if res := <-moving; res.err != nil || res.n != 1000 {
		t.Errorf("the moving download gave %d bytes and %v, want 1000 and no error", res.n, res.err)
	}
	if _, ok := protocols.Load("HTTP/2.0"); ok {
		t.Error("a request was made over HTTP/2, where requests share a connection")
	}
}

// A request that S3 takes long to answer is not a stall as long as the
// answer comes within the timeout, counted from the end of the request.
func TestStallTimeoutCountsFromTheLastByte(t *testing.T) {
	var calls atomic.Int32
	client := newTestS3(t, s3Settings{stallTimeout: 600 * time.Millisecond, maxAttempts: 1}, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		time.Sleep(300 * time.Millisecond) // working in silence
		w.WriteHeader(http.StatusOK)
	})
	// Several requests on one connection, each answered after a pause: the
	// time a connection sat idle before a request does not count.
	for i := range 4 {
		time.Sleep(200 * time.Millisecond)
		if _, err := client.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: new("bucket"), Key: new("key")}); err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
	}
	if got := calls.Load(); got != 4 {
		t.Errorf("the server saw %d requests, want 4", got)
	}
}

// The number of attempts of a call is the one set.
func TestS3MaxAttempts(t *testing.T) {
	for _, tc := range []struct{ set, want int32 }{{1, 1}, {4, 4}} {
		var calls atomic.Int32
		client := newTestS3(t, s3Settings{maxAttempts: int(tc.set)}, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		})
		if _, err := client.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: new("bucket"), Key: new("key")}); err == nil {
			t.Fatal("the call succeeded")
		}
		if got := calls.Load(); got != tc.want {
			t.Errorf("with %d attempts set, the server saw %d requests, want %d", tc.set, got, tc.want)
		}
	}
}

// The embedding program's function comes last and can replace what the
// settings set up.
func TestS3SettingsConfigureComesLast(t *testing.T) {
	var opts s3.Options
	own := &http.Client{}
	s3Settings{httpClient: newSharedHTTPClient(time.Minute, 0, nil), maxAttempts: 2, configure: func(o *s3.Options) {
		if o.HTTPClient == nil || o.RetryMaxAttempts != 2 {
			t.Errorf("the settings were not applied before the function: client=%v attempts=%d", o.HTTPClient, o.RetryMaxAttempts)
		}
		o.HTTPClient = own
	}}.apply(&opts)
	if opts.HTTPClient != own {
		t.Error("the HTTP client the function set was replaced")
	}
}

// countingS3 is a storage server that answers ListBuckets and counts its
// connections: those it has accepted, and those that are open.
type countingS3 struct {
	*httptest.Server
	accepted, open atomic.Int32
	protoMajor     atomic.Int32

	// The requests that are waited for to be in at once, if any.
	mu      sync.Mutex
	need    int
	waiting int
	release chan struct{}
}

// expect makes the next n requests wait for each other: none is answered
// until all are in, so that each has a connection of its own.
func (c *countingS3) expect(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.need, c.waiting, c.release = n, 0, make(chan struct{})
}

// arrive is called by a request. It returns when the requests that are
// waited for are all in.
func (c *countingS3) arrive() {
	c.mu.Lock()
	if c.need == 0 {
		c.mu.Unlock()
		return
	}
	release := c.release
	if c.waiting++; c.waiting == c.need {
		c.need = 0
		close(release)
	}
	c.mu.Unlock()
	<-release
}

func newCountingS3(t *testing.T, tlsWithHTTP2 bool) *countingS3 {
	t.Helper()
	c := &countingS3{}
	c.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.protoMajor.Store(int32(r.ProtoMajor))
		c.arrive()
		w.Header().Set("Content-Type", "application/xml")
		io.WriteString(w, `<ListAllMyBucketsResult><Buckets></Buckets></ListAllMyBucketsResult>`)
	}))
	c.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			c.open.Add(1)
			c.accepted.Add(1)
		case http.StateClosed, http.StateHijacked:
			c.open.Add(-1)
		}
	}
	if tlsWithHTTP2 {
		c.EnableHTTP2 = true
		c.StartTLS()
	} else {
		c.Start()
	}
	t.Cleanup(c.Close)
	return c
}

func (c *countingS3) session(key string) *Session {
	return &Session{
		Endpoint:     c.URL,
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(key, "secret", ""),
	}
}

// settles reports whether the open connections become want.
func (c *countingS3) settles(want int32) bool {
	for range 200 {
		if c.open.Load() == want {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func listBuckets(t *testing.T, client *s3.Client) {
	t.Helper()
	if _, err := client.ListBuckets(t.Context(), &s3.ListBucketsInput{}); err != nil {
		t.Error(err)
	}
}

// The S3 clients of a Server use connections to the storage service
// together: the client of one SFTP connection uses the one that the client
// of another has left.
func TestS3ClientsShareConnections(t *testing.T) {
	storage := newCountingS3(t, false)
	srv := &Server{}
	for i := range 20 {
		// a client per SFTP connection, each of another user
		client := newS3Client(storage.session(fmt.Sprintf("key-%d", i)), srv.s3Settings())
		listBuckets(t, client)
	}
	if n := storage.accepted.Load(); n != 1 {
		t.Errorf("20 clients, one after the other, made %d connections, want 1", n)
	}
	// The check of an access key at a login shares connections too, among
	// such checks.
	before := storage.accepted.Load()
	for i := range 20 {
		if err := VerifyByListBuckets(t.Context(), storage.session(fmt.Sprintf("login-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if n := storage.accepted.Load() - before; n != 1 {
		t.Errorf("20 checks of access keys made %d connections, want 1", n)
	}
	// Sharing holds with a defaults mode of the SDK that is not the legacy
	// one, for which the SDK would copy a client that it can build on.
	before = storage.accepted.Load()
	modes := &Server{ConfigureS3: func(o *s3.Options) { o.DefaultsMode = aws.DefaultsModeStandard }}
	for i := range 20 {
		listBuckets(t, newS3Client(storage.session(fmt.Sprintf("mode-%d", i)), modes.s3Settings()))
	}
	if n := storage.accepted.Load() - before; n != 1 {
		t.Errorf("20 clients with another defaults mode made %d connections, want 1", n)
	}
	// Another Server has connections of its own.
	before = storage.accepted.Load()
	listBuckets(t, newS3Client(storage.session("other"), (&Server{}).s3Settings()))
	if n := storage.accepted.Load() - before; n != 1 {
		t.Errorf("a client of another Server made %d connections, want 1 of its own", n)
	}
}

// Idle connections are all kept by default, and as many as the Server says
// if it sets a limit.
func TestS3MaxIdleConns(t *testing.T) {
	for _, tc := range []struct {
		limit int
		want  int32
	}{{0, 8}, {3, 3}} {
		storage := newCountingS3(t, false)
		srv := &Server{S3MaxIdleConns: tc.limit}
		storage.expect(8)
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				listBuckets(t, newS3Client(storage.session(fmt.Sprintf("key-%d", i)), srv.s3Settings()))
			})
		}
		wg.Wait()
		if n := storage.accepted.Load(); n != 8 {
			t.Fatalf("limit %d: 8 calls at once made %d connections, want 8", tc.limit, n)
		}
		if !storage.settles(tc.want) {
			t.Errorf("limit %d: %d connections are kept after 8 calls at once, want %d", tc.limit, storage.open.Load(), tc.want)
		}
		// and they are used again
		before := storage.accepted.Load()
		listBuckets(t, newS3Client(storage.session("again"), srv.s3Settings()))
		if n := storage.accepted.Load() - before; n != 0 {
			t.Errorf("limit %d: a call with idle connections at hand made %d new ones", tc.limit, n)
		}
	}
}

// The shared client speaks HTTP/1.1 with a server that offers HTTP/2,
// also when there is no stall timeout to need it: with HTTP/2 all users
// would share one connection.
func TestSharedHTTPClientSpeaksHTTP1(t *testing.T) {
	// the ways a transport can be asked for HTTP/2
	asks := map[string]func(tr *http.Transport){
		"ForceAttemptHTTP2": func(tr *http.Transport) { tr.ForceAttemptHTTP2 = true },
		"Protocols": func(tr *http.Transport) {
			tr.Protocols = new(http.Protocols)
			tr.Protocols.SetHTTP1(true)
			tr.Protocols.SetHTTP2(true)
		},
		// offered to the server, which then chooses it
		"NextProtos": func(tr *http.Transport) { tr.TLSClientConfig.NextProtos = []string{"h2", "http/1.1"} },
	}
	for _, stall := range []time.Duration{-1, time.Minute} {
		for name, ask := range asks {
			testSharedHTTPClientSpeaksHTTP1(t, stall, name, ask)
		}
	}
}

func testSharedHTTPClientSpeaksHTTP1(t *testing.T, stall time.Duration, name string, ask func(*http.Transport)) {
	{
		storage := newCountingS3(t, true)
		roots := x509.NewCertPool()
		roots.AddCert(storage.Certificate())
		srv := &Server{S3StallTimeout: stall, ConfigureS3Transport: func(tr *http.Transport) {
			// trust the test server, and ask for HTTP/2, which the
			// Server is to refuse all the same
			tr.TLSClientConfig = &tls.Config{RootCAs: roots}
			ask(tr)
		}}
		client := newS3Client(storage.session("key"), srv.s3Settings())
		storage.expect(4)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { listBuckets(t, client) })
		}
		wg.Wait()
		if got := storage.protoMajor.Load(); got != 1 {
			t.Errorf("stall timeout %v, HTTP/2 asked for by %s: the request was made with HTTP/%d, want HTTP/1", stall, name, got)
		}
		if n := storage.accepted.Load(); n != 4 {
			t.Errorf("stall timeout %v, HTTP/2 asked for by %s: 4 calls at once made %d connections, want one each", stall, name, n)
		}
	}
}

// A dialer the embedding program gives the transport is the one that is
// used, with the stall timeout around it, whichever field it is set in.
func TestSharedHTTPClientKeepsTheDialer(t *testing.T) {
	for _, field := range []string{"DialContext", "Dial"} {
		storage := newCountingS3(t, false)
		var dialed atomic.Int32
		srv := &Server{ConfigureS3Transport: func(tr *http.Transport) {
			dial := func(network, addr string) (net.Conn, error) {
				dialed.Add(1)
				return net.Dial(network, addr)
			}
			tr.DialContext = nil
			switch field {
			case "DialContext":
				tr.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) { return dial(network, addr) }
			case "Dial":
				tr.Dial = dial
			}
		}}
		listBuckets(t, newS3Client(storage.session("key"), srv.s3Settings()))
		if dialed.Load() != 1 {
			t.Errorf("%s: the dialer of the embedding program was used %d times, want once", field, dialed.Load())
		}
	}
}

// The check of an access key at a login is made as the calls of the
// Server's sessions are, when it is given the context of the Server: with
// its transport, over its connections, and with its options.
func TestVerifyByListBucketsWithTheSettingsOfTheServer(t *testing.T) {
	storage := newCountingS3(t, true)
	roots := x509.NewCertPool()
	roots.AddCert(storage.Certificate())
	var configured atomic.Int32
	srv := &Server{
		// The storage service has a certificate that only this trusts.
		ConfigureS3Transport: func(tr *http.Transport) { tr.TLSClientConfig = &tls.Config{RootCAs: roots} },
		ConfigureS3:          func(*s3.Options) { configured.Add(1) },
	}
	ctx := srv.withS3Settings(t.Context())
	for i := range 20 {
		if err := VerifyByListBuckets(ctx, storage.session(fmt.Sprintf("login-%d", i))); err != nil {
			t.Fatal(err)
		}
		// the first call of the session that follows
		listBuckets(t, newS3Client(storage.session(fmt.Sprintf("login-%d", i)), srv.s3Settings()))
	}
	if n := storage.accepted.Load(); n != 1 {
		t.Errorf("20 logins and their sessions made %d connections, want 1", n)
	}
	if n := configured.Load(); n != 40 {
		t.Errorf("ConfigureS3 was called %d times, want once per client", n)
	}
	// Without the Server, the check does not know its transport.
	if err := VerifyByListBuckets(t.Context(), storage.session("alone")); err == nil {
		t.Error("a check without the settings of the Server trusted the certificate")
	}
}
