package sssftp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/pkg/sftp"
)

// newTestS3 returns a client for the S3 that handler pretends to be.
func newTestS3(t *testing.T, st s3Settings, handler http.HandlerFunc) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client, closeConns := newS3Client(&Session{
		Endpoint:     srv.URL,
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", ""),
	}, st)
	t.Cleanup(closeConns)
	return client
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
	client, closeConns := newS3Client(&Session{
		Endpoint:     srv.URL,
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", ""),
	}, s3Settings{stallTimeout: 400 * time.Millisecond, maxAttempts: 1, configure: func(o *s3.Options) {
		// trust the test server, keeping the transport the settings made
		o.HTTPClient = o.HTTPClient.(*awshttp.BuildableClient).WithTransportOptions(func(tr *http.Transport) {
			tr.TLSClientConfig = &tls.Config{RootCAs: roots}
		})
	}})
	t.Cleanup(closeConns)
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
	s3Settings{stallTimeout: time.Minute, maxAttempts: 2, configure: func(o *s3.Options) {
		if o.HTTPClient == nil || o.RetryMaxAttempts != 2 {
			t.Errorf("the settings were not applied before the function: client=%v attempts=%d", o.HTTPClient, o.RetryMaxAttempts)
		}
		o.HTTPClient = own
	}}.apply(&opts)
	if opts.HTTPClient != own {
		t.Error("the HTTP client the function set was replaced")
	}
}

// The connections a client has to the storage service are closed when the
// client is done with, and not left to the idle timeout of its transport.
func TestS3ClientClosesItsConnections(t *testing.T) {
	var open, accepted atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		io.WriteString(w, `<ListAllMyBucketsResult><Buckets></Buckets></ListAllMyBucketsResult>`)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
			accepted.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	sess := &Session{
		Endpoint:     srv.URL,
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", ""),
	}
	settled := func(want int32) bool {
		for range 200 {
			if open.Load() == want {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}

	for _, st := range []s3Settings{{}, {stallTimeout: time.Minute}} {
		client, closeConns := newS3Client(sess, st)
		// Several calls at once, so that the client has several
		// connections, and keeps them for the next call.
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if _, err := client.ListBuckets(t.Context(), &s3.ListBucketsInput{}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if !settled(open.Load()) || open.Load() == 0 {
			t.Fatalf("stall timeout %v: the client keeps %d connections after its calls, want some", st.stallTimeout, open.Load())
		}
		closeConns()
		if !settled(0) {
			t.Errorf("stall timeout %v: %d connections are open after the client was done with", st.stallTimeout, open.Load())
		}
		// A client that is done with opens no more, not even one that
		// is closed at once.
		before := accepted.Load()
		if _, err := client.ListBuckets(t.Context(), &s3.ListBucketsInput{}); err == nil {
			t.Errorf("stall timeout %v: a call was made on a client that was done with", st.stallTimeout)
		}
		time.Sleep(50 * time.Millisecond)
		if n := accepted.Load() - before; n != 0 || open.Load() != 0 {
			t.Errorf("stall timeout %v: a call on a client that was done with opened %d connections, of which %d are open", st.stallTimeout, n, open.Load())
		}
	}

	// A check of credentials leaves none either.
	if err := VerifyByListBuckets(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	if !settled(0) {
		t.Errorf("%d connections are open after the credentials were verified", open.Load())
	}
}
