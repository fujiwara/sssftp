package sssftp_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/fujiwara/sssftp"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// The integration tests need an S3-compatible server. They are skipped unless
// these environment variables are set. See `make test-integration`.
const (
	envEndpoint  = "SSSFTP_TEST_S3_ENDPOINT"
	envAccessKey = "SSSFTP_TEST_S3_ACCESS_KEY"
	envSecretKey = "SSSFTP_TEST_S3_SECRET_KEY"
	envRegion    = "SSSFTP_TEST_S3_REGION"
	// The key of another tenant of the same service, for TestTenantIsolation.
	envOtherAccessKey = "SSSFTP_TEST_S3_OTHER_ACCESS_KEY"
	envOtherSecretKey = "SSSFTP_TEST_S3_OTHER_SECRET_KEY"
)

// eventRecorder is an EventHook that keeps the events it receives.
type eventRecorder struct {
	mu     sync.Mutex
	events []sssftp.Event
}

func (r *eventRecorder) HandleEvent(_ context.Context, ev *sssftp.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, *ev)
}

// find returns the recorded events of the given type and path.
func (r *eventRecorder) find(typ sssftp.EventType, path string) []sssftp.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found []sssftp.Event
	for _, ev := range r.events {
		if ev.Type == typ && ev.Path == path {
			found = append(found, ev)
		}
	}
	return found
}

// operationRecorder is an Observer that keeps what it is told.
type operationRecorder struct {
	mu         sync.Mutex
	conns      int
	logins     []string // "method ok" or "method failed"
	started    int
	operations []observedOperation
}

type observedOperation struct {
	sssftp.Operation
	sssftp.OperationResult
}

func (r *operationRecorder) ConnectionOpened(context.Context) func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.conns++
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.conns--
	}
}

func (r *operationRecorder) Login(_ context.Context, method string, success bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if success {
		r.logins = append(r.logins, method+" ok")
	} else {
		r.logins = append(r.logins, method+" failed")
	}
}

type observedKey struct{}

func (r *operationRecorder) OperationStarted(ctx context.Context, op *sssftp.Operation) (context.Context, func(sssftp.OperationResult)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started++
	return context.WithValue(ctx, observedKey{}, op.Name), func(res sssftp.OperationResult) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.operations = append(r.operations, observedOperation{*op, res})
	}
}

// ended returns the operations of the given name and path that have ended.
func (r *operationRecorder) ended(name, path string) []observedOperation {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found []observedOperation
	for _, op := range r.operations {
		if op.Name == name && op.Path == path {
			found = append(found, op)
		}
	}
	return found
}

// testEnv is a running sssftp server in front of a test bucket.
type testEnv struct {
	addr      string
	hostKey   ssh.PublicKey
	accessKey string
	secretKey string
	userKey   ssh.Signer // key of the public key user "alice"
	bucket    string
	s3        *s3.Client
	events    *eventRecorder
	srv       *sssftp.Server
	// served receives what Serve returned.
	served chan error
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// buckets counts the test buckets, for their names: tests that run in
// parallel can ask for one in the same nanosecond of the clock.
var buckets atomic.Int64

// setup starts a server in front of a new test bucket. configure, if
// given, changes the server before it starts.
func setup(t *testing.T, configure ...func(*sssftp.Server)) *testEnv {
	t.Helper()
	endpoint := os.Getenv(envEndpoint)
	if endpoint == "" {
		t.Skipf("%s is not set", envEndpoint)
	}
	env := &testEnv{
		accessKey: os.Getenv(envAccessKey),
		secretKey: os.Getenv(envSecretKey),
		userKey:   newSigner(t),
		bucket:    fmt.Sprintf("sssftp-test-%d-%d", time.Now().UnixNano(), buckets.Add(1)),
		events:    &eventRecorder{},
	}
	region := os.Getenv(envRegion)
	if region == "" {
		region = "us-east-1"
	}
	ctx := t.Context()

	env.s3 = s3.New(s3.Options{
		Region:                     region,
		BaseEndpoint:               &endpoint,
		UsePathStyle:               true,
		Credentials:                credentials.NewStaticCredentialsProvider(env.accessKey, env.secretKey, ""),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	if _, err := env.s3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &env.bucket}); err != nil {
		t.Fatalf("failed to create the test bucket: %v", err)
	}
	t.Cleanup(func() { env.removeBucket(t) })

	users, err := sssftp.NewStaticAuthenticator([]sssftp.StaticUser{{
		Name:           "alice",
		AuthorizedKeys: []string{string(ssh.MarshalAuthorizedKey(env.userKey.PublicKey()))},
		HomeDirectory:  "/" + env.bucket,
		S3: sssftp.StaticS3{
			Endpoint:        endpoint,
			Region:          region,
			AccessKeyID:     env.accessKey,
			SecretAccessKey: env.secretKey,
			UsePathStyle:    true,
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	hostKey := newSigner(t)
	env.hostKey = hostKey.PublicKey()
	srv := &sssftp.Server{
		HostKeys:               []ssh.Signer{hostKey},
		PublicKeyAuthenticator: users,
		PasswordAuthenticator: &sssftp.AccessKeyAuthenticator{
			Endpoint:     endpoint,
			Region:       region,
			UsePathStyle: true,
		},
		EventHook: env.events,
	}
	for _, fn := range configure {
		fn(srv)
	}
	// A test that sets up the S3 client itself is left alone: it may count
	// on what its own client does.
	// The whole suite with the parts of uploads in files.
	if os.Getenv(envUploadSpool) != "" && srv.UploadSpoolDir == "" {
		// made by Serve, for the user of the tests only
		srv.UploadSpoolDir = filepath.Join(t.TempDir(), "spool")
	}
	if fault := os.Getenv(envFault); fault != "" && srv.ConfigureS3 == nil {
		failFirstAttempts(t, srv, fault)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	env.addr = l.Addr().String()
	serveCtx, stop := context.WithCancel(context.Background())
	env.srv = srv
	env.served = make(chan error, 1)
	go func() {
		err := srv.Serve(serveCtx, l)
		env.served <- err
		close(env.served)
	}()
	t.Cleanup(func() {
		stop()
		// nothing is left to receive if the test took Serve's result
		if err := <-env.served; err != nil && !errors.Is(err, sssftp.ErrServerClosed) {
			t.Errorf("Serve: %v", err)
		}
	})
	return env
}

func (env *testEnv) removeBucket(t *testing.T) {
	ctx := context.Background()
	p := s3.NewListObjectsV2Paginator(env.s3, &s3.ListObjectsV2Input{Bucket: &env.bucket})
	var keys []string
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			t.Logf("cleanup: %v", err)
			return
		}
		for _, obj := range page.Contents {
			keys = append(keys, *obj.Key)
		}
	}
	// Delete children before their directory markers.
	slices.Sort(keys)
	slices.Reverse(keys)
	for _, key := range keys {
		if _, err := env.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &env.bucket, Key: &key}); err != nil {
			t.Logf("cleanup: %v", err)
		}
	}
	if _, err := env.s3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &env.bucket}); err != nil {
		t.Logf("cleanup: %v", err)
	}
}

func (env *testEnv) dialSSH(user string, auth ssh.AuthMethod) (*ssh.Client, error) {
	return ssh.Dial("tcp", env.addr, &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{auth},
		HostKeyCallback: ssh.FixedHostKey(env.hostKey),
		Timeout:         10 * time.Second,
	})
}

// client logs in with the access key and returns an SFTP client.
func (env *testEnv) client(t *testing.T, opts ...sftp.ClientOption) *sftp.Client {
	t.Helper()
	conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
	if err != nil {
		t.Fatalf("failed to log in: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	c, err := sftp.NewClient(conn, opts...)
	if err != nil {
		t.Fatalf("failed to start sftp: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func (env *testEnv) path(name string) string {
	return "/" + env.bucket + "/" + name
}

func (env *testEnv) objectExists(t *testing.T, key string) bool {
	t.Helper()
	_, err := env.s3.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &env.bucket, Key: &key})
	return err == nil
}

func randomData(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func putFile(t *testing.T, c *sftp.Client, path string, data []byte) {
	t.Helper()
	f, err := c.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	if _, err := f.ReadFrom(bytes.NewReader(data)); err != nil {
		f.Close()
		t.Fatalf("write %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
}

func getFile(t *testing.T, c *sftp.Client, path string) []byte {
	t.Helper()
	f, err := c.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	var buf bytes.Buffer
	if _, err := f.WriteTo(&buf); err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return buf.Bytes()
}

func names(infos []os.FileInfo) []string {
	var ns []string
	for _, fi := range infos {
		n := fi.Name()
		if fi.IsDir() {
			n += "/"
		}
		ns = append(ns, n)
	}
	slices.Sort(ns)
	return ns
}

// wantStatus checks that err is an SFTP error with the status of want.
func wantStatus(t *testing.T, what string, err error, want error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s succeeded, want %v", what, want)
		return
	}
	if errors.Is(err, want) {
		return
	}
	// The client reports statuses without a dedicated Go error as *sftp.StatusError.
	if se, ok := errors.AsType[*sftp.StatusError](err); ok {
		if code, ok := statusCodes[want]; ok && se.Code == code {
			return
		}
	}
	t.Errorf("%s: got %v, want %v", what, err, want)
}

// wantMissingBucket checks that err is what an operation on a bucket that
// does not exist gives. A backend answers that with "no such bucket", or
// with "access denied" when it does not tell a missing bucket from one of
// another tenant (s3rp).
func wantMissingBucket(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s succeeded", what)
		return
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission) {
		t.Errorf("%s: got %v, want file does not exist or permission denied", what, err)
	}
}

// statusCodes are the SFTP status codes (SSH_FX_*) of errors used with wantStatus.
var statusCodes = map[error]uint32{
	sftp.ErrSSHFxFailure:       4,
	sftp.ErrSSHFxOpUnsupported: 8,
}

func TestLogin(t *testing.T) {
	env := setup(t)

	t.Run("access key", func(t *testing.T) {
		c := env.client(t)
		wd, err := c.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if wd != "/" {
			t.Errorf("working directory is %q, want /", wd)
		}
	})
	t.Run("wrong secret key", func(t *testing.T) {
		conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey+"x"))
		if err == nil {
			conn.Close()
			t.Error("login with a wrong secret key succeeded")
		}
	})
	t.Run("public key", func(t *testing.T) {
		conn, err := env.dialSSH("alice", ssh.PublicKeys(env.userKey))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		c, err := sftp.NewClient(conn)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		wd, err := c.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if want := "/" + env.bucket; wd != want {
			t.Errorf("working directory is %q, want %q", wd, want)
		}
		// Relative paths start at the home directory.
		putFile(t, c, "home.txt", []byte("hello"))
		if !env.objectExists(t, "home.txt") {
			t.Error("file written to a relative path is not in the home bucket")
		}
	})
	t.Run("unknown public key", func(t *testing.T) {
		conn, err := env.dialSSH("alice", ssh.PublicKeys(newSigner(t)))
		if err == nil {
			conn.Close()
			t.Error("login with an unknown key succeeded")
		}
	})
	t.Run("unknown user", func(t *testing.T) {
		conn, err := env.dialSSH("bob", ssh.PublicKeys(env.userKey))
		if err == nil {
			conn.Close()
			t.Error("login as an unknown user succeeded")
		}
	})
	t.Run("exit status", func(t *testing.T) {
		// scp runs ssh as a subprocess and fails without an exit status.
		conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ch, reqs, err := conn.OpenChannel("session", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ch.Close()
		ok, err := ch.SendRequest("subsystem", true, ssh.Marshal(struct{ Name string }{"sftp"}))
		if err != nil || !ok {
			t.Fatalf("the sftp subsystem was not started: ok=%v err=%v", ok, err)
		}
		// End the session as a client that is done does.
		if err := ch.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		for req := range reqs {
			if req.Type != "exit-status" {
				continue
			}
			var msg struct{ Status uint32 }
			if err := ssh.Unmarshal(req.Payload, &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Status != 0 {
				t.Errorf("exit status is %d, want 0", msg.Status)
			}
			return
		}
		t.Error("the sftp session ended without an exit status")
	})
	t.Run("only sftp is served", func(t *testing.T) {
		conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		sess, err := conn.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if err := sess.Run("id"); err == nil {
			t.Error("exec request succeeded")
		}
		if _, err := conn.Dial("tcp", "127.0.0.1:22"); err == nil {
			t.Error("port forwarding succeeded")
		}
	})
}

// signalingLimiter is an AuthLimiter that tells when a failure has been
// recorded. The server records a failed login after the client has seen it
// fail, so a test that counts failures must wait for the record.
type signalingLimiter struct {
	sssftp.AuthLimiter
	failures chan struct{}
}

func newSignalingLimiter(maxFailures int) *signalingLimiter {
	return &signalingLimiter{
		AuthLimiter: sssftp.NewMemoryAuthLimiter(maxFailures, time.Hour),
		failures:    make(chan struct{}, 100),
	}
}

func (l *signalingLimiter) Record(ctx context.Context, req *sssftp.AuthRequest, success bool) {
	l.AuthLimiter.Record(ctx, req, success)
	if !success {
		l.failures <- struct{}{}
	}
}

// waitFailures waits until n more failures have been recorded.
func (l *signalingLimiter) waitFailures(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-l.failures:
		case <-time.After(10 * time.Second):
			t.Fatal("the server did not record the failed login")
		}
	}
}

// badSigner offers a public key and signs with something else, as a client
// that knows a user's public key but not the private key can.
type badSigner struct {
	key   ssh.PublicKey
	other ssh.Signer
}

func (s badSigner) PublicKey() ssh.PublicKey { return s.key }

func (s badSigner) Sign(rand io.Reader, data []byte) (*ssh.Signature, error) {
	return s.other.Sign(rand, data)
}

func TestAuthLimit(t *testing.T) {
	login := func(env *testEnv, auth ssh.AuthMethod, user string) error {
		conn, err := env.dialSSH(user, auth)
		if err == nil {
			conn.Close()
		}
		return err
	}
	// setupLimited starts a server that allows three failures.
	setupLimited := func(t *testing.T) (*testEnv, *signalingLimiter) {
		limiter := newSignalingLimiter(3)
		return setup(t, func(srv *sssftp.Server) { srv.AuthLimiter = limiter }), limiter
	}

	t.Run("wrong passwords", func(t *testing.T) {
		env, limiter := setupLimited(t)
		for i := range 3 {
			if err := login(env, ssh.Password("wrong"), env.accessKey); err == nil {
				t.Fatalf("login %d with a wrong password succeeded", i+1)
			}
			limiter.waitFailures(t, 1)
		}
		if err := login(env, ssh.Password(env.secretKey), env.accessKey); err == nil {
			t.Error("login succeeded after the allowed number of failures")
		}
		if err := login(env, ssh.PublicKeys(env.userKey), "alice"); err == nil {
			t.Error("public key login succeeded after the allowed number of failures")
		}
	})

	t.Run("successes are not failures", func(t *testing.T) {
		env, _ := setupLimited(t)
		for i := range 10 {
			if err := login(env, ssh.Password(env.secretKey), env.accessKey); err != nil {
				t.Fatalf("login %d: %v", i+1, err)
			}
		}
	})

	t.Run("several keys offered are one failure at most", func(t *testing.T) {
		env, limiter := setupLimited(t)
		// Four unknown keys and then the right one, as an agent holding
		// several keys does: a login, and no failure.
		keys := []ssh.Signer{newSigner(t), newSigner(t), newSigner(t), newSigner(t), env.userKey}
		for i := range 5 {
			if err := login(env, ssh.PublicKeys(keys...), "alice"); err != nil {
				t.Fatalf("login %d offering several keys: %v", i+1, err)
			}
		}
		// Connections that end without a login count once each.
		for i := range 3 {
			if err := login(env, ssh.PublicKeys(newSigner(t), newSigner(t)), "alice"); err == nil {
				t.Fatalf("login %d with unknown keys succeeded", i+1)
			}
			limiter.waitFailures(t, 1)
		}
		if n := len(limiter.failures); n != 0 {
			t.Errorf("%d failures too many were recorded", n)
		}
	})

	t.Run("signatures that do not verify", func(t *testing.T) {
		env, limiter := setupLimited(t)
		forged := badSigner{key: env.userKey.PublicKey(), other: newSigner(t)}
		for i := range 3 {
			if err := login(env, ssh.PublicKeys(forged), "alice"); err == nil {
				t.Fatalf("login %d with a forged signature succeeded", i+1)
			}
			limiter.waitFailures(t, 1)
		}
		if err := login(env, ssh.PublicKeys(env.userKey), "alice"); err == nil {
			t.Error("login succeeded after the allowed number of forged signatures")
		}
		if err := login(env, ssh.PublicKeys(env.userKey), "alice"); err == nil {
			t.Error("login succeeded after the allowed number of failed connections")
		}
	})
}

// eventually retries fn until it returns nil, for what the server does a
// moment after the client sees a connection end.
func eventually(t *testing.T, what string, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := fn()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestObserver(t *testing.T) {
	rec := &operationRecorder{}
	env := setup(t, func(srv *sssftp.Server) { srv.Observer = rec })

	if conn, err := env.dialSSH(env.accessKey, ssh.Password("wrong")); err == nil {
		conn.Close()
		t.Fatal("login with a wrong password succeeded")
	}
	if conn, err := env.dialSSH("alice", ssh.PublicKeys(newSigner(t), newSigner(t))); err == nil {
		conn.Close()
		t.Fatal("login with unknown keys succeeded")
	}
	keyConn, err := env.dialSSH("alice", ssh.PublicKeys(newSigner(t), env.userKey))
	if err != nil {
		t.Fatal(err)
	}
	keyConn.Close()
	conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}

	data := randomData(t, 5000)
	file, moved := env.path("observed.bin"), env.path("observed-moved.bin")
	putFile(t, c, file, data)
	if got := getFile(t, c, file); !bytes.Equal(got, data) {
		t.Fatal("data read differs from the data written")
	}
	if _, err := c.Stat(env.path("missing")); err == nil {
		t.Fatal("stat of a missing file succeeded")
	}
	if err := c.Rename(file, moved); err != nil {
		t.Fatal(err)
	}
	if err := c.Chmod(moved, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Mkdir(env.path("observed-dir")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadDir(env.path("observed-dir")); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveDirectory(env.path("observed-dir")); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(moved); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Open(env.path("missing")); err == nil {
		t.Fatal("open of a missing file succeeded")
	}
	c.Close()
	conn.Close()

	// Everything has ended once the connections have.
	eventually(t, "end of the connections", func() error {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if rec.conns != 0 {
			return fmt.Errorf("%d connections are open", rec.conns)
		}
		return nil
	})
	rec.mu.Lock()
	logins, started, ended := slices.Clone(rec.logins), rec.started, len(rec.operations)
	rec.mu.Unlock()

	// Each wrong password is a failure, unknown keys are one per
	// connection, and a login is one success whatever was offered first.
	wantLogins := []string{"password failed", "publickey failed", "publickey ok", "password ok"}
	slices.Sort(logins)
	slices.Sort(wantLogins)
	if !slices.Equal(logins, wantLogins) {
		t.Errorf("logins: %v, want %v", logins, wantLogins)
	}
	if started != ended {
		t.Errorf("%d operations started and %d ended", started, ended)
	}

	one := func(name, path string) observedOperation {
		t.Helper()
		ops := rec.ended(name, path)
		if len(ops) != 1 {
			t.Fatalf("%d %s operations on %s, want 1", len(ops), name, path)
		}
		return ops[0]
	}
	if op := one(sssftp.OpWrite, file); op.Bytes != int64(len(data)) || op.Err != nil || op.User != env.accessKey {
		t.Errorf("write: bytes=%d err=%v user=%q", op.Bytes, op.Err, op.User)
	}
	if op := one(sssftp.OpRead, file); op.Bytes != int64(len(data)) || op.Err != nil {
		t.Errorf("read: bytes=%d err=%v", op.Bytes, op.Err)
	}
	if op := one(sssftp.OpRead, file); op.Streams != 1 {
		t.Errorf("the read took %d streams, want 1", op.Streams)
	}
	if op := one(sssftp.OpRename, file); op.Target != moved || op.Err != nil {
		t.Errorf("rename: target=%q err=%v", op.Target, op.Err)
	}
	for _, tc := range []struct{ name, path string }{
		{sssftp.OpSetstat, moved},
		{sssftp.OpMkdir, env.path("observed-dir")},
		{sssftp.OpList, env.path("observed-dir")},
		{sssftp.OpRmdir, env.path("observed-dir")},
		{sssftp.OpRemove, moved},
	} {
		if op := one(tc.name, tc.path); op.Err != nil {
			t.Errorf("%s: %v", tc.name, op.Err)
		}
	}
	if op := one(sssftp.OpRead, env.path("missing")); !errors.Is(op.Err, sftp.ErrSSHFxNoSuchFile) {
		t.Errorf("read of a missing file ended with %v, want no such file", op.Err)
	}
	missing := rec.ended(sssftp.OpStat, env.path("missing"))
	if len(missing) == 0 {
		t.Fatal("no stat operation on the missing file")
	}
	if !errors.Is(missing[0].Err, sftp.ErrSSHFxNoSuchFile) {
		t.Errorf("stat of a missing file ended with %v, want no such file", missing[0].Err)
	}
}

// A download whose connection ends before the file is closed is reported to
// the observer as interrupted, not as a success.
func TestObserverInterruptedDownload(t *testing.T) {
	rec := &operationRecorder{}
	env := setup(t, func(srv *sssftp.Server) { srv.Observer = rec })
	path := env.path("interrupted-download.bin")
	putFile(t, env.client(t), path, randomData(t, 100_000))

	conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := c.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadAt(make([]byte, 1000), 0); err != nil {
		t.Fatal(err)
	}
	// Drop the connection without closing the file.
	conn.Close()

	eventually(t, "end of the read operation", func() error {
		if len(rec.ended(sssftp.OpRead, path)) == 0 {
			return errors.New("the read has not ended")
		}
		return nil
	})
	op := rec.ended(sssftp.OpRead, path)[0]
	if !errors.Is(op.Err, sftp.ErrSSHFxConnectionLost) {
		t.Errorf("the interrupted download ended with %v, want connection lost", op.Err)
	}
	if op.Bytes != 1000 {
		t.Errorf("the interrupted download read %d bytes, want 1000", op.Bytes)
	}
	// The event says the same: a download that was cut off must not read
	// like one that was completed.
	evs := env.events.find(sssftp.EventRead, path)
	if len(evs) != 1 || !errors.Is(evs[0].Err, sftp.ErrSSHFxConnectionLost) || evs[0].Bytes != 1000 {
		t.Errorf("read events of the interrupted download: %+v, want one of 1000 bytes with connection lost", evs)
	}
}

func TestConnectionLimits(t *testing.T) {
	t.Run("in total", func(t *testing.T) {
		env := setup(t, func(srv *sssftp.Server) { srv.MaxConnections = 2 })
		first, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
		if err != nil {
			t.Fatal(err)
		}
		defer first.Close()
		second, err := env.dialSSH("alice", ssh.PublicKeys(env.userKey))
		if err != nil {
			t.Fatal(err)
		}
		defer second.Close()
		if conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey)); err == nil {
			conn.Close()
			t.Error("a connection past the limit was served")
		}
		// A slot is free again once a connection has ended.
		first.Close()
		eventually(t, "connection after one was closed", func() error {
			conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
			if err == nil {
				conn.Close()
			}
			return err
		})
	})

	t.Run("per address", func(t *testing.T) {
		env := setup(t, func(srv *sssftp.Server) { srv.MaxConnectionsPerAddress = 2 })
		// One connection that is logged in, and one that never says a
		// word: both count.
		first, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
		if err != nil {
			t.Fatal(err)
		}
		defer first.Close()
		silent, err := net.Dial("tcp", env.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer silent.Close()
		// The server sends its SSH version once it has counted the
		// connection, so the first byte of that says the silent one
		// has its place.
		silent.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := silent.Read(make([]byte, 1)); err != nil {
			t.Fatalf("the server's version on a connection within the limit: %v", err)
		}
		if conn, err := env.dialSSH("alice", ssh.PublicKeys(env.userKey)); err == nil {
			conn.Close()
			t.Error("a connection past the limit was served")
		}
		// A slot is free again once a connection has ended.
		silent.Close()
		eventually(t, "connection after one was closed", func() error {
			conn, err := env.dialSSH("alice", ssh.PublicKeys(env.userKey))
			if err == nil {
				conn.Close()
			}
			return err
		})
	})

	t.Run("per user", func(t *testing.T) {
		env := setup(t, func(srv *sssftp.Server) { srv.MaxConnectionsPerUser = 1 })
		first := env.client(t)
		// The second connection of the user authenticates and is then closed.
		conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
		if err == nil {
			_, err = sftp.NewClient(conn)
			conn.Close()
		}
		if err == nil {
			t.Error("a second connection of the user was served")
		}
		// Another user is not affected, and neither is the first connection.
		other, err := env.dialSSH("alice", ssh.PublicKeys(env.userKey))
		if err != nil {
			t.Fatalf("connection of another user: %v", err)
		}
		other.Close()
		if _, err := first.ReadDir("/"); err != nil {
			t.Errorf("the first connection of the user: %v", err)
		}
	})
}

// waitClosed waits until the connection of c has ended.
func waitClosed(t *testing.T, what string, c *sftp.Client) {
	t.Helper()
	closed := make(chan struct{})
	go func() {
		c.Wait()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s was not closed", what)
	}
}

// funcListener is a net.Listener that cannot be compared, as a wrapper
// with a function field is.
type funcListener struct {
	net.Listener
	onAccept func()
}

// Serve and Shutdown work with a listener that is not comparable.
func TestShutdownWithListenerThatIsNotComparable(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &sssftp.Server{
		HostKeys:              []ssh.Signer{newSigner(t)},
		PasswordAuthenticator: &sssftp.AccessKeyAuthenticator{},
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(context.Background(), funcListener{inner, func() {}}) }()
	// Give Serve the time to register the listener.
	eventually(t, "connection to the server", func() error {
		conn, err := net.Dial("tcp", inner.Addr().String())
		if err == nil {
			conn.Close()
		}
		return err
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
	select {
	case err := <-served:
		if !errors.Is(err, sssftp.ErrServerClosed) {
			t.Errorf("Serve returned %v, want ErrServerClosed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after Shutdown")
	}
}

func TestShutdown(t *testing.T) {
	t.Run("without transfers", func(t *testing.T) {
		env := setup(t)
		c := env.client(t)
		if _, err := c.ReadDir("/"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := env.srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		waitClosed(t, "a connection without transfers", c)
		if err := <-env.served; !errors.Is(err, sssftp.ErrServerClosed) {
			t.Errorf("Serve returned %v, want ErrServerClosed", err)
		}
		if conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey)); err == nil {
			conn.Close()
			t.Error("a connection was served after Shutdown")
		}
	})

	t.Run("waits for an upload", func(t *testing.T) {
		env := setup(t)
		idle := env.client(t)
		c := env.client(t)
		data := randomData(t, sssftp.DefaultPartSize+1000)
		f, err := c.Create(env.path("during-shutdown.bin"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(data[:len(data)/2]); err != nil {
			t.Fatal(err)
		}

		shutdown := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			shutdown <- env.srv.Shutdown(ctx)
		}()
		// The connection without a transfer is closed at once.
		waitClosed(t, "a connection without transfers", idle)
		select {
		case err := <-shutdown:
			t.Fatalf("Shutdown returned %v while an upload was in progress", err)
		case <-time.After(300 * time.Millisecond):
		}

		// Nothing new is started on the connection.
		if other, err := c.Create(env.path("started-during-shutdown.bin")); err == nil {
			other.Close()
			t.Error("a file was opened during shutdown")
		}
		if _, err := c.ReadDir("/" + env.bucket); err == nil {
			t.Error("a directory was opened during shutdown")
		}

		// The upload goes on and completes.
		if _, err := f.Write(data[len(data)/2:]); err != nil {
			t.Fatalf("write during shutdown: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close during shutdown: %v", err)
		}
		select {
		case err := <-shutdown:
			if err != nil {
				t.Errorf("Shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Shutdown did not return after the upload completed")
		}
		waitClosed(t, "the connection of the upload", c)

		got, err := env.s3.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &env.bucket, Key: new("during-shutdown.bin")})
		if err != nil {
			t.Fatalf("the upload was not stored: %v", err)
		}
		defer got.Body.Close()
		stored, err := io.ReadAll(got.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(stored, data) {
			t.Error("the stored object differs from the data written")
		}
	})

	t.Run("the reply to a close just before is delivered", func(t *testing.T) {
		env := setup(t)
		c := env.client(t)
		// Close a file and shut down at the same moment: the close must
		// be answered, not cut off.
		f, err := c.Create(env.path("just-before.bin"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		closed := make(chan error, 1)
		go func() { closed <- f.Close() }()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := env.srv.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if err := <-closed; err != nil {
			t.Errorf("close at the moment of shutdown: %v", err)
		}
		if !env.objectExists(t, "just-before.bin") {
			t.Error("the file closed at the moment of shutdown was not stored")
		}
	})

	t.Run("requests without a handle do not hold it up", func(t *testing.T) {
		env := setup(t)
		c := env.client(t)
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
					if _, err := c.Stat("/"); err != nil {
						return
					}
				}
			}
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		start := time.Now()
		if err := env.srv.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("Shutdown took %v with a client that only sends stat requests", elapsed)
		}
	})

	t.Run("ends a handshake that is waiting for an authenticator", func(t *testing.T) {
		auth := stalledAuthenticator{done: make(chan error, 1)}
		env := setup(t, func(srv *sssftp.Server) { srv.PasswordAuthenticator = auth })
		dialed := make(chan error, 1)
		go func() {
			conn, err := env.dialSSH("someone", ssh.Password("secret"))
			if err == nil {
				conn.Close()
			}
			dialed <- err
		}()
		// Wait until the login is in the authenticator's hands.
		time.Sleep(300 * time.Millisecond)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		start := time.Now()
		if err := env.srv.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		select {
		case err := <-env.served:
			if !errors.Is(err, sssftp.ErrServerClosed) {
				t.Errorf("Serve returned %v, want ErrServerClosed", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Serve did not return while an authenticator was stalled")
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("the shutdown took %v", elapsed)
		}
		if err := <-dialed; err == nil {
			t.Error("the login succeeded")
		}
	})

	t.Run("waits for a download and a listing", func(t *testing.T) {
		env := setup(t)
		c := env.client(t)
		data := randomData(t, 100_000)
		putFile(t, c, env.path("download.bin"), data)
		f, err := c.Open(env.path("download.bin"))
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 1000)
		if _, err := f.ReadAt(buf, 0); err != nil {
			t.Fatal(err)
		}

		shutdown := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			shutdown <- env.srv.Shutdown(ctx)
		}()
		time.Sleep(300 * time.Millisecond)
		if _, err := f.ReadAt(buf, 50_000); err != nil {
			t.Fatalf("read during shutdown: %v", err)
		}
		if !bytes.Equal(buf, data[50_000:51_000]) {
			t.Error("data read during shutdown differs")
		}
		f.Close()
		select {
		case err := <-shutdown:
			if err != nil {
				t.Errorf("Shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Shutdown did not return after the file was closed")
		}
	})

	t.Run("deadline", func(t *testing.T) {
		env := setup(t)
		c := env.client(t)
		p := env.path("abandoned.bin")
		f, err := c.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("never closed")); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		if err := env.srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown returned %v, want a deadline error", err)
		}
		waitClosed(t, "the connection of the abandoned upload", c)
		// The upload was aborted with the connection.
		eventually(t, "write event of the abandoned upload", func() error {
			if len(env.events.find(sssftp.EventWrite, p)) == 0 {
				return errors.New("no write event yet")
			}
			return nil
		})
		if env.objectExists(t, "abandoned.bin") {
			t.Error("an object was stored by an abandoned upload")
		}
		// Serve returns soon after the deadline.
		select {
		case err := <-env.served:
			if !errors.Is(err, sssftp.ErrServerClosed) {
				t.Errorf("Serve returned %v, want ErrServerClosed", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Serve did not return after the deadline of Shutdown")
		}
	})
}

// A connection may have only so many files and directories open at once,
// over all its sessions.
func TestMaxOpenFiles(t *testing.T) {
	env := setup(t, func(srv *sssftp.Server) { srv.MaxOpenFiles = 3 })
	conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	first, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	putFile(t, first, env.path("readable.bin"), []byte("x"))

	// Two uploads in one session and a download in the other.
	a, err := first.Create(env.path("open-a.bin"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := first.Create(env.path("open-b.bin"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := second.Open(env.path("readable.bin"))
	if err != nil {
		t.Fatal(err)
	}
	// A fourth of any kind is refused, in either session.
	_, err = second.Create(env.path("open-d.bin"))
	wantStatus(t, "a fourth open file, for writing", err, sftp.ErrSSHFxFailure)
	_, err = first.Open(env.path("readable.bin"))
	wantStatus(t, "a fourth open file, for reading", err, sftp.ErrSSHFxFailure)
	_, err = first.ReadDir("/" + env.bucket)
	wantStatus(t, "a directory as the fourth open handle", err, sftp.ErrSSHFxFailure)
	// What needs no handle still works.
	if _, err := first.Stat(env.path("readable.bin")); err != nil {
		t.Errorf("stat with all handles in use: %v", err)
	}
	// A refused upload has left nothing behind and holds no upload.
	if env.objectExists(t, "open-d.bin") {
		t.Error("an object was stored by a refused open")
	}
	// A slot is free once a handle is closed, and the files that were
	// open are not affected.
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := first.ReadDir("/" + env.bucket); err != nil {
		t.Errorf("listing after a handle was closed: %v", err)
	}
	for _, f := range []*sftp.File{a, b} {
		if _, err := f.Write([]byte("data")); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"open-a.bin", "open-b.bin"} {
		if got := getFile(t, first, env.path(name)); string(got) != "data" {
			t.Errorf("%s reads %q, want %q", name, got, "data")
		}
	}
	// Another connection has a count of its own.
	other := env.client(t)
	for i := range 3 {
		f, err := other.Create(env.path(fmt.Sprintf("other-%d.bin", i)))
		if err != nil {
			t.Fatalf("file %d of another connection: %v", i+1, err)
		}
		defer f.Close()
	}
}

// The default limit applies when none is set.
func TestMaxOpenFilesDefault(t *testing.T) {
	env := setup(t)
	c := env.client(t)
	putFile(t, c, env.path("readable.bin"), []byte("x"))
	var open []*sftp.File
	defer func() {
		for _, f := range open {
			f.Close()
		}
	}()
	for i := range sssftp.DefaultMaxOpenFiles {
		f, err := c.Open(env.path("readable.bin"))
		if err != nil {
			t.Fatalf("open file %d: %v", i+1, err)
		}
		open = append(open, f)
	}
	_, err := c.Open(env.path("readable.bin"))
	wantStatus(t, "an open file past the default limit", err, sftp.ErrSSHFxFailure)
}

// The server may have only so many uploads in progress at once, whichever
// connections they are on. Downloads do not count.
func TestMaxUploads(t *testing.T) {
	env := setup(t, func(srv *sssftp.Server) { srv.MaxUploads = 2 })
	clients := []*sftp.Client{env.client(t), env.client(t), env.client(t)}
	putFile(t, clients[0], env.path("readable.bin"), []byte("x"))

	a, err := clients[0].Create(env.path("upload-a.bin"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := clients[1].Create(env.path("upload-b.bin"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = clients[2].Create(env.path("upload-c.bin"))
	wantStatus(t, "a third upload", err, sftp.ErrSSHFxFailure)
	if got := getFile(t, clients[2], env.path("readable.bin")); string(got) != "x" {
		t.Errorf("a download with all uploads in use reads %q", got)
	}
	// An upload that is refused for another reason does not take a slot.
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := clients[2].Mkdir(env.path("a-directory")); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		_, err := clients[2].Create(env.path("a-directory"))
		wantStatus(t, "an upload over a directory", err, sftp.ErrSSHFxFailure)
	}
	// The slot that the first upload gave back is still there.
	c, err := clients[2].Create(env.path("upload-c.bin"))
	if err != nil {
		t.Fatalf("an upload after one has ended: %v", err)
	}
	// An upload cut off with its connection gives its slot back too.
	if _, err := b.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	clients[1].Close()
	eventually(t, "an upload after one was cut off", func() error {
		f, err := clients[0].Create(env.path("upload-d.bin"))
		if err != nil {
			return err
		}
		return f.Close()
	})
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

// The limits of a tenant hold over all its users and their connections.
func TestTenantLimits(t *testing.T) {
	endpoint, region := os.Getenv(envEndpoint), os.Getenv(envRegion)
	// setupTenants starts a server with users of two tenants. The users
	// of tenant "a" carry the given limits, "raised" the same tenant with
	// room for more connections, and "b1" another tenant with the limits
	// of "a".
	setupTenants := func(t *testing.T, limits sssftp.StaticTenantLimits) *testEnv {
		var env *testEnv
		env = setup(t, func(srv *sssftp.Server) {
			srv.PublicKeyAuthenticator = lazyUsers(func() sssftp.PublicKeyAuthenticator {
				user := func(name, tenant string, limits sssftp.StaticTenantLimits) sssftp.StaticUser {
					return sssftp.StaticUser{
						Name:           name,
						AuthorizedKeys: []string{string(ssh.MarshalAuthorizedKey(env.userKey.PublicKey()))},
						S3: sssftp.StaticS3{
							Endpoint: endpoint, Region: region, UsePathStyle: true,
							AccessKeyID: env.accessKey, SecretAccessKey: env.secretKey,
						},
						Tenant:       tenant,
						TenantLimits: limits,
					}
				}
				raised := limits
				raised.MaxConnections += 2
				auth, err := sssftp.NewStaticAuthenticator([]sssftp.StaticUser{
					user("a1", "a", limits),
					user("a2", "a", limits),
					user("raised", "a", raised),
					user("b1", "b", limits),
					user("none", "", limits),
				})
				if err != nil {
					t.Fatal(err)
				}
				return auth
			})
		})
		return env
	}
	// connect logs in as user and returns an SFTP client, or the error
	// of a connection that was refused, which shows when it is used.
	connect := func(t *testing.T, env *testEnv, user string) (*sftp.Client, error) {
		t.Helper()
		conn, err := env.dialSSH(user, ssh.PublicKeys(env.userKey))
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { conn.Close() })
		c, err := sftp.NewClient(conn)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { c.Close() })
		return c, nil
	}
	mustConnect := func(t *testing.T, env *testEnv, user string) *sftp.Client {
		t.Helper()
		c, err := connect(t, env, user)
		if err != nil {
			t.Fatalf("connection of %s: %v", user, err)
		}
		return c
	}

	t.Run("connections", func(t *testing.T) {
		env := setupTenants(t, sssftp.StaticTenantLimits{MaxConnections: 2})
		// the first is dialed here, to be closed in the middle of the test
		first, err := env.dialSSH("a1", ssh.PublicKeys(env.userKey))
		if err != nil {
			t.Fatal(err)
		}
		defer first.Close()
		if _, err := sftp.NewClient(first); err != nil {
			t.Fatal(err)
		}
		mustConnect(t, env, "a2")
		// A third connection of the tenant, by either user, is closed
		// after it has authenticated.
		if _, err := connect(t, env, "a1"); err == nil {
			t.Error("a third connection of the tenant was served")
		}
		if _, err := connect(t, env, "a2"); err == nil {
			t.Error("a third connection of the tenant was served, by its other user")
		}
		// Other tenants, and users without a tenant, are not affected.
		mustConnect(t, env, "b1")
		for range 3 {
			mustConnect(t, env, "none")
		}
		// A session that comes with a higher limit of the same tenant is
		// judged by that limit, and counted like the others.
		mustConnect(t, env, "raised")
		mustConnect(t, env, "raised")
		if _, err := connect(t, env, "raised"); err == nil {
			t.Error("a fifth connection of the tenant was served with a limit of 4")
		}
		// A connection that ends makes room, by the limit of who asks:
		// three are left, which is still too many for a limit of 2.
		first.Close()
		eventually(t, "a connection with the higher limit after one ended", func() error {
			_, err := connect(t, env, "raised")
			return err
		})
		if _, err := connect(t, env, "a1"); err == nil {
			t.Error("a connection was served with a limit of 2 and four connected")
		}
	})

	t.Run("uploads", func(t *testing.T) {
		env := setupTenants(t, sssftp.StaticTenantLimits{MaxUploads: 2})
		a1, a2, b1 := mustConnect(t, env, "a1"), mustConnect(t, env, "a2"), mustConnect(t, env, "b1")
		putFile(t, a1, env.path("readable.bin"), []byte("x"))

		first, err := a1.Create(env.path("tenant-upload-1.bin"))
		if err != nil {
			t.Fatal(err)
		}
		second, err := a2.Create(env.path("tenant-upload-2.bin"))
		if err != nil {
			t.Fatal(err)
		}
		defer second.Close()
		_, err = a1.Create(env.path("tenant-upload-3.bin"))
		wantStatus(t, "a third upload of the tenant", err, sftp.ErrSSHFxFailure)
		if err == nil || !strings.Contains(err.Error(), "tenant") {
			t.Errorf("the refusal does not name the tenant: %v", err)
		}
		// Downloads of the tenant and uploads of another are not affected.
		if got := getFile(t, a2, env.path("readable.bin")); string(got) != "x" {
			t.Errorf("a download with all uploads of the tenant in use reads %q", got)
		}
		other, err := b1.Create(env.path("tenant-upload-b.bin"))
		if err != nil {
			t.Fatalf("an upload of another tenant: %v", err)
		}
		other.Close()
		// An upload that ends makes room for another.
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		third, err := a2.Create(env.path("tenant-upload-3.bin"))
		if err != nil {
			t.Fatalf("an upload of the tenant after one ended: %v", err)
		}
		third.Close()
	})

	t.Run("open files", func(t *testing.T) {
		env := setupTenants(t, sssftp.StaticTenantLimits{MaxOpenFiles: 3})
		a1, a2, b1 := mustConnect(t, env, "a1"), mustConnect(t, env, "a2"), mustConnect(t, env, "b1")
		putFile(t, a1, env.path("readable.bin"), []byte("x"))

		var open []*sftp.File
		for i, c := range []*sftp.Client{a1, a2, a1} {
			f, err := c.Open(env.path("readable.bin"))
			if err != nil {
				t.Fatalf("open file %d of the tenant: %v", i+1, err)
			}
			open = append(open, f)
			defer f.Close()
		}
		_, err := a2.Open(env.path("readable.bin"))
		wantStatus(t, "a fourth open file of the tenant", err, sftp.ErrSSHFxFailure)
		_, err = a2.Create(env.path("tenant-file.bin"))
		wantStatus(t, "an upload as the fourth open file of the tenant", err, sftp.ErrSSHFxFailure)
		_, err = a1.ReadDir("/" + env.bucket)
		wantStatus(t, "a directory as the fourth open handle of the tenant", err, sftp.ErrSSHFxFailure)
		if f, err := b1.Open(env.path("readable.bin")); err != nil {
			t.Errorf("an open file of another tenant: %v", err)
		} else {
			f.Close()
		}
		// A refused upload has left nothing counted: with a file closed,
		// an upload fits.
		if err := open[0].Close(); err != nil {
			t.Fatal(err)
		}
		f, err := a2.Create(env.path("tenant-file.bin"))
		if err != nil {
			t.Fatalf("an upload of the tenant after a file was closed: %v", err)
		}
		f.Close()
	})

	t.Run("a connection that is cut off gives everything back", func(t *testing.T) {
		env := setupTenants(t, sssftp.StaticTenantLimits{MaxConnections: 1, MaxUploads: 1, MaxOpenFiles: 2})
		conn, err := env.dialSSH("a1", ssh.PublicKeys(env.userKey))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		c, err := sftp.NewClient(conn)
		if err != nil {
			t.Fatal(err)
		}
		f, err := c.Create(env.path("tenant-cut-off.bin"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("data")); err != nil {
			t.Fatal(err)
		}
		// Drop the connection with the upload open.
		conn.Close()
		eventually(t, "a connection and an upload of the tenant after one was cut off", func() error {
			again, err := connect(t, env, "a2")
			if err != nil {
				return err
			}
			g, err := again.Create(env.path("tenant-after.bin"))
			if err != nil {
				again.Close()
				return err
			}
			return g.Close()
		})
	})

	t.Run("rates", func(t *testing.T) {
		const rate = 1 << 20
		env := setupTenants(t, sssftp.StaticTenantLimits{UploadBytesPerSecond: rate, DownloadBytesPerSecond: rate})
		// A second of the rate is free, so three seconds of it take two.
		data := randomData(t, 3*rate)
		const atLeast, atMost = 1800 * time.Millisecond, 10 * time.Second
		throttled := func(kind sssftp.EventType, p string) time.Duration {
			t.Helper()
			events := env.events.find(kind, p)
			if len(events) != 1 {
				t.Fatalf("%d %s events of %s", len(events), kind, p)
			}
			return events[0].Throttled
		}

		c := mustConnect(t, env, "a1")
		p := env.path("rate.bin")
		start := time.Now()
		putFile(t, c, p, data)
		if d := time.Since(start); d < atLeast || d > atMost {
			t.Errorf("the upload of 3 MiB at 1 MiB/s took %v", d)
		}
		if d := throttled(sssftp.EventWrite, p); d < atLeast || d > atMost {
			t.Errorf("the write event says the upload waited %v", d)
		}

		// The download is of another user of the tenant, and has a rate
		// of its own direction: the upload has left it its second.
		c2 := mustConnect(t, env, "a2")
		start = time.Now()
		if got := getFile(t, c2, p); !bytes.Equal(got, data) {
			t.Error("the download is not what was uploaded")
		}
		if d := time.Since(start); d < atLeast || d > atMost {
			t.Errorf("the download of 3 MiB at 1 MiB/s took %v", d)
		}
		if d := throttled(sssftp.EventRead, p); d < atLeast || d > atMost {
			t.Errorf("the read event says the download waited %v", d)
		}

		// Two connections of the tenant share the rate: what the first
		// took, the second waits for.
		p2, p3 := env.path("rate-2.bin"), env.path("rate-3.bin")
		start = time.Now()
		var wg sync.WaitGroup
		wg.Go(func() { putFile(t, c, p2, data[:rate+rate/2]) })
		wg.Go(func() { putFile(t, c2, p3, data[:rate+rate/2]) })
		wg.Wait()
		if d := time.Since(start); d < atLeast || d > atMost {
			t.Errorf("two uploads of 1.5 MiB at 1 MiB/s for both took %v", d)
		}

		// Another tenant has a rate of its own, and a user without a
		// tenant none.
		other := mustConnect(t, env, "b1")
		pb := env.path("rate-b.bin")
		start = time.Now()
		putFile(t, other, pb, data[:rate])
		if d := time.Since(start); d > time.Second {
			t.Errorf("the first megabyte of another tenant took %v", d)
		}
		none := mustConnect(t, env, "none")
		pn := env.path("rate-none.bin")
		putFile(t, none, pn, data)
		if d := throttled(sssftp.EventWrite, pn); d != 0 {
			t.Errorf("the upload of a user without a tenant waited %v", d)
		}
	})

	t.Run("rate of operations", func(t *testing.T) {
		const rate = 10
		env := setupTenants(t, sssftp.StaticTenantLimits{OperationsPerSecond: rate})
		c := mustConnect(t, env, "a1")
		p := env.path("ops.bin")
		// A megabyte is dozens of writes and one operation.
		putFile(t, c, p, randomData(t, 1<<20))
		// Whatever the login and the upload took of the second that is
		// there at once: the 30 stats that follow take two seconds at
		// least, and three at most.
		start := time.Now()
		for range 3 * rate {
			if _, err := c.Stat(p); err != nil {
				t.Fatal(err)
			}
		}
		if d := time.Since(start); d < 1800*time.Millisecond || d > 10*time.Second {
			t.Errorf("%d stats at %d operations a second took %v", 3*rate, rate, d)
		}
		// Reads of a file that is open are not operations.
		start = time.Now()
		if got := getFile(t, c, p); len(got) != 1<<20 {
			t.Errorf("read %d bytes", len(got))
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("a download of a megabyte took %v with a rate of operations", d)
		}
		// Another tenant is not held up.
		other := mustConnect(t, env, "b1")
		start = time.Now()
		for range rate / 2 {
			if _, err := other.Stat(p); err != nil {
				t.Fatal(err)
			}
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("%d stats of another tenant took %v", rate/2, d)
		}
	})

	t.Run("events name the tenant", func(t *testing.T) {
		env := setupTenants(t, sssftp.StaticTenantLimits{})
		c := mustConnect(t, env, "a1")
		p := env.path("tenant-event.bin")
		putFile(t, c, p, []byte("x"))
		events := env.events.find(sssftp.EventWrite, p)
		if len(events) != 1 || events[0].Tenant != "a" || events[0].User != "a1" {
			t.Errorf("write events: %+v, want one of user a1 in tenant a", events)
		}
	})
}

func TestIdleTimeout(t *testing.T) {
	const timeout = 500 * time.Millisecond
	env := setup(t, func(srv *sssftp.Server) { srv.IdleTimeout = timeout })

	t.Run("an idle connection is closed", func(t *testing.T) {
		c := env.client(t)
		closed := make(chan struct{})
		go func() {
			c.Wait()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(10 * time.Second):
			t.Fatal("an idle connection was not closed")
		}
	})

	t.Run("a connection in use is kept", func(t *testing.T) {
		c := env.client(t)
		// Requests more often than the timeout, for several timeouts.
		for range 15 {
			if _, err := c.Stat("/"); err != nil {
				t.Fatalf("a connection in use was closed: %v", err)
			}
			time.Sleep(timeout / 5)
		}
	})

	t.Run("path lookups are requests too", func(t *testing.T) {
		c := env.client(t)
		// REALPATH is answered without touching S3, and still keeps the
		// connection from being idle.
		for range 15 {
			if _, err := c.RealPath("."); err != nil {
				t.Fatalf("a connection in use was closed: %v", err)
			}
			time.Sleep(timeout / 5)
		}
	})

	t.Run("an open file without requests is idle", func(t *testing.T) {
		c := env.client(t)
		f, err := c.Create(env.path("stalled.bin"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		closed := make(chan struct{})
		go func() {
			c.Wait()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(10 * time.Second):
			t.Fatal("a connection with a stalled upload was not closed")
		}
		// The upload was aborted with the connection.
		eventually(t, "write event of the stalled upload", func() error {
			if len(env.events.find(sssftp.EventWrite, env.path("stalled.bin"))) == 0 {
				return errors.New("no write event yet")
			}
			return nil
		})
		if env.objectExists(t, "stalled.bin") {
			t.Error("an object was stored by a stalled upload")
		}
	})
}

// stalledAuthenticator is a PasswordAuthenticator that does not answer
// until its context is done, as one waiting for a service that hangs.
type stalledAuthenticator struct {
	done chan error
}

func (a stalledAuthenticator) AuthenticatePassword(ctx context.Context, _ *sssftp.AuthRequest, _ string) (*sssftp.Session, error) {
	<-ctx.Done()
	a.done <- ctx.Err()
	return nil, ctx.Err()
}

// The handshake timeout also ends an authenticator that does not answer.
func TestHandshakeTimeoutOfAuthenticator(t *testing.T) {
	auth := stalledAuthenticator{done: make(chan error, 1)}
	env := setup(t, func(srv *sssftp.Server) {
		srv.HandshakeTimeout = 300 * time.Millisecond
		srv.MaxConnections = 1
		srv.PasswordAuthenticator = auth
	})
	start := time.Now()
	if conn, err := env.dialSSH("someone", ssh.Password("secret")); err == nil {
		conn.Close()
		t.Fatal("login through a stalled authenticator succeeded")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the connection was closed after %v", elapsed)
	}
	select {
	case err := <-auth.done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the authenticator's context ended with %v, want a deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the authenticator's context was not canceled")
	}
	// Its slot is free again.
	eventually(t, "connection after the stalled one was closed", func() error {
		c, err := env.dialSSH("alice", ssh.PublicKeys(env.userKey))
		if err == nil {
			c.Close()
		}
		return err
	})
}

// slowAddrListener hands out connections whose RemoteAddr does not return
// until the connection is closed, as that of a listener waiting for a PROXY
// protocol header from a peer that sends nothing.
type slowAddrListener struct {
	net.Listener
}

func (l slowAddrListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &slowAddrConn{Conn: conn, closed: make(chan struct{})}, nil
}

type slowAddrConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *slowAddrConn) RemoteAddr() net.Addr {
	<-c.closed
	return c.Conn.RemoteAddr()
}

func (c *slowAddrConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// A connection is counted, and under the handshake timeout and Shutdown,
// before anything is asked of it, its address included.
func TestConnectionIsGuardedBeforeItsAddressIsRead(t *testing.T) {
	start := func(t *testing.T, configure func(*sssftp.Server)) (*sssftp.Server, string, chan error) {
		srv := &sssftp.Server{
			HostKeys:              []ssh.Signer{newSigner(t)},
			PasswordAuthenticator: &sssftp.AccessKeyAuthenticator{},
		}
		configure(srv)
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		served := make(chan error, 1)
		ctx, stop := context.WithCancel(context.Background())
		go func() { served <- srv.Serve(ctx, slowAddrListener{l}) }()
		t.Cleanup(stop)
		return srv, l.Addr().String(), served
	}
	// closedByServer reports whether the server closes conn within d.
	closedByServer := func(conn net.Conn, d time.Duration) bool {
		conn.SetReadDeadline(time.Now().Add(d))
		_, err := io.Copy(io.Discard, conn)
		return err == nil
	}

	t.Run("handshake timeout", func(t *testing.T) {
		_, addr, _ := start(t, func(srv *sssftp.Server) { srv.HandshakeTimeout = 300 * time.Millisecond })
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if !closedByServer(conn, 10*time.Second) {
			t.Error("a connection whose address is not known yet was not closed by the handshake timeout")
		}
	})

	t.Run("connection limit", func(t *testing.T) {
		_, addr, _ := start(t, func(srv *sssftp.Server) { srv.MaxConnections = 1 })
		first, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer first.Close()
		// The first connection holds the only slot while its address is
		// waited for, so the second is refused.
		eventually(t, "refusal of a second connection", func() error {
			second, err := net.Dial("tcp", addr)
			if err != nil {
				return err
			}
			defer second.Close()
			if !closedByServer(second, 200*time.Millisecond) {
				return errors.New("the second connection was not closed")
			}
			return nil
		})
	})

	t.Run("shutdown", func(t *testing.T) {
		srv, addr, served := start(t, func(*sssftp.Server) {})
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		time.Sleep(200 * time.Millisecond) // let the server accept it
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		select {
		case err := <-served:
			if !errors.Is(err, sssftp.ErrServerClosed) {
				t.Errorf("Serve returned %v, want ErrServerClosed", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Serve did not return while a connection's address was waited for")
		}
	})
}

func TestHandshakeTimeout(t *testing.T) {
	env := setup(t, func(srv *sssftp.Server) {
		srv.HandshakeTimeout = 300 * time.Millisecond
		srv.MaxConnections = 1
	})
	// A client that connects and says nothing.
	conn, err := net.Dial("tcp", env.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	// The server sends its version line and then closes the connection.
	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Fatalf("the silent connection was not closed by the server: %v", err)
	}
	// Its slot is free again.
	eventually(t, "connection after the silent one was closed", func() error {
		c, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
		if err == nil {
			c.Close()
		}
		return err
	})
}

func TestFiles(t *testing.T) {
	env := setup(t)
	c := env.client(t)

	t.Run("small file", func(t *testing.T) {
		data := []byte("hello, sssftp\n")
		p := env.path("small.txt")
		putFile(t, c, p, data)
		if got := getFile(t, c, p); !bytes.Equal(got, data) {
			t.Errorf("read %q, want %q", got, data)
		}
		fi, err := c.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.IsDir() || fi.Size() != int64(len(data)) || fi.Name() != "small.txt" {
			t.Errorf("stat: name=%q size=%d dir=%v", fi.Name(), fi.Size(), fi.IsDir())
		}
		if time.Since(fi.ModTime()).Abs() > time.Hour {
			t.Errorf("stat: unexpected modification time %v", fi.ModTime())
		}
		if evs := env.events.find(sssftp.EventWrite, p); len(evs) != 1 || evs[0].Bytes != int64(len(data)) || evs[0].Err != nil {
			t.Errorf("unexpected write events: %+v", evs)
		}
		if evs := env.events.find(sssftp.EventRead, p); len(evs) != 1 || evs[0].Bytes != int64(len(data)) {
			t.Errorf("unexpected read events: %+v", evs)
		}
	})

	t.Run("empty file", func(t *testing.T) {
		p := env.path("empty")
		putFile(t, c, p, nil)
		if got := getFile(t, c, p); len(got) != 0 {
			t.Errorf("read %d bytes, want 0", len(got))
		}
	})

	t.Run("overwrite", func(t *testing.T) {
		p := env.path("overwrite.txt")
		putFile(t, c, p, []byte("first version, longer"))
		putFile(t, c, p, []byte("second"))
		if got := getFile(t, c, p); string(got) != "second" {
			t.Errorf("read %q, want %q", got, "second")
		}
	})

	t.Run("multipart file", func(t *testing.T) {
		// Two full parts and a rest.
		data := randomData(t, 2*sssftp.DefaultPartSize+12345)
		p := env.path("large.bin")
		putFile(t, c, p, data)
		if got := getFile(t, c, p); !bytes.Equal(got, data) {
			t.Error("data read differs from the data written")
		}
	})

	t.Run("multipart file with concurrent writes", func(t *testing.T) {
		cc := env.client(t, sftp.UseConcurrentWrites(true))
		data := randomData(t, 2*sssftp.DefaultPartSize+54321)
		p := env.path("large-concurrent.bin")
		putFile(t, cc, p, data)
		if got := getFile(t, cc, p); !bytes.Equal(got, data) {
			t.Error("data read differs from the data written")
		}
	})

	t.Run("random access read", func(t *testing.T) {
		data := randomData(t, 3*1024*1024)
		p := env.path("random.bin")
		putFile(t, c, p, data)
		f, err := c.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		buf := make([]byte, 1000)
		for _, off := range []int64{2_000_000, 0, 3*1024*1024 - 1000, 1_000_000} {
			if _, err := f.ReadAt(buf, off); err != nil {
				t.Fatalf("ReadAt(offset=%d): %v", off, err)
			}
			if !bytes.Equal(buf, data[off:off+1000]) {
				t.Errorf("data read at offset %d differs", off)
			}
		}
	})

	t.Run("names that need escaping", func(t *testing.T) {
		data := []byte("escaped")
		src := env.path("日本語 file+&#?%.txt")
		dst := env.path("renamed 日本語+&#?%.txt")
		putFile(t, c, src, data)
		if err := c.Rename(src, dst); err != nil {
			t.Fatal(err)
		}
		if got := getFile(t, c, dst); !bytes.Equal(got, data) {
			t.Errorf("read %q, want %q", got, data)
		}
		if !env.objectExists(t, "renamed 日本語+&#?%.txt") {
			t.Error("object is not stored under the expected key")
		}
		infos, err := c.ReadDir("/" + env.bucket)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(names(infos), "renamed 日本語+&#?%.txt") {
			t.Errorf("file is not listed under its name: %v", names(infos))
		}
	})

	t.Run("missing file", func(t *testing.T) {
		_, err := c.Open(env.path("missing"))
		wantStatus(t, "open", err, os.ErrNotExist)
		_, err = c.Stat(env.path("missing"))
		wantStatus(t, "stat", err, os.ErrNotExist)
		wantStatus(t, "remove", c.Remove(env.path("missing")), os.ErrNotExist)
		_, err = c.Stat("/sssftp-no-such-bucket/file")
		wantMissingBucket(t, "stat in a missing bucket", err)
	})

	t.Run("remove", func(t *testing.T) {
		p := env.path("remove.txt")
		putFile(t, c, p, []byte("x"))
		if err := c.Remove(p); err != nil {
			t.Fatal(err)
		}
		if env.objectExists(t, "remove.txt") {
			t.Error("object still exists after remove")
		}
	})

	t.Run("setstat is accepted", func(t *testing.T) {
		p := env.path("setstat.txt")
		putFile(t, c, p, []byte("x"))
		if err := c.Chmod(p, 0o600); err != nil {
			t.Errorf("chmod: %v", err)
		}
		if err := c.Chtimes(p, time.Now(), time.Now()); err != nil {
			t.Errorf("chtimes: %v", err)
		}
	})

	t.Run("unsupported operations", func(t *testing.T) {
		p := env.path("unsupported.txt")
		putFile(t, c, p, []byte("x"))
		_, err := c.OpenFile(p, os.O_WRONLY|os.O_APPEND)
		wantStatus(t, "open for append", err, sftp.ErrSSHFxOpUnsupported)
		wantStatus(t, "symlink", c.Symlink(p, env.path("link")), sftp.ErrSSHFxOpUnsupported)
		wantStatus(t, "hard link", c.Link(p, env.path("hardlink")), sftp.ErrSSHFxOpUnsupported)
		_, err = c.Create("/" + env.bucket)
		wantStatus(t, "create a file as a bucket", err, os.ErrPermission)
	})
}

func TestUnsupportedWrites(t *testing.T) {
	env := setup(t)
	c := env.client(t)

	t.Run("resume", func(t *testing.T) {
		p := env.path("resume.bin")
		putFile(t, c, p, []byte("0123456789"))
		f, err := c.OpenFile(p, os.O_WRONLY)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("abc"), 10); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err == nil {
			t.Error("close of a resumed upload succeeded")
		}
		// The failed upload leaves the previous object untouched.
		if got := getFile(t, c, p); string(got) != "0123456789" {
			t.Errorf("read %q, want the previous content", got)
		}
	})

	t.Run("overwrite of written data", func(t *testing.T) {
		p := env.path("rewrite.bin")
		f, err := c.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("0123456789"), 0); err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteAt([]byte("abc"), 2)
		wantStatus(t, "overwrite", err, sftp.ErrSSHFxOpUnsupported)
		f.Close()
		if env.objectExists(t, "rewrite.bin") {
			t.Error("an object was stored by a failed upload")
		}
	})
}

// TestTenantIsolation checks that the key of one tenant gives no access to
// the bucket of another. The gateway enforces nothing here: it acts with
// the credentials of the user who logged in, and the storage service
// decides. It needs a backend with tenants, such as s3rp.
func TestTenantIsolation(t *testing.T) {
	env := setup(t)
	otherKey, otherSecret := os.Getenv(envOtherAccessKey), os.Getenv(envOtherSecretKey)
	if otherKey == "" {
		t.Skipf("%s is not set", envOtherAccessKey)
	}
	owner := env.client(t)
	putFile(t, owner, env.path("secret.txt"), []byte("secret"))

	conn, err := env.dialSSH(otherKey, ssh.Password(otherSecret))
	if err != nil {
		t.Fatalf("failed to log in as the other tenant: %v", err)
	}
	defer conn.Close()
	other, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	infos, err := other.ReadDir("/")
	if err != nil {
		t.Fatalf("list of / as the other tenant: %v", err)
	}
	if slices.Contains(names(infos), env.bucket+"/") {
		t.Errorf("the other tenant sees the bucket in /: %v", names(infos))
	}
	if _, err := other.ReadDir("/" + env.bucket); err == nil {
		t.Error("the other tenant can list the bucket")
	}
	if _, err := other.Stat(env.path("secret.txt")); err == nil {
		t.Error("the other tenant can stat a file in the bucket")
	}
	if f, err := other.Open(env.path("secret.txt")); err == nil {
		f.Close()
		t.Error("the other tenant can open a file in the bucket")
	}
	if err := other.Remove(env.path("secret.txt")); err == nil {
		t.Error("the other tenant can remove a file in the bucket")
	}
	if err := other.Rename(env.path("secret.txt"), env.path("stolen.txt")); err == nil {
		t.Error("the other tenant can rename a file in the bucket")
	}
	if err := other.Mkdir(env.path("intruder")); err == nil {
		t.Error("the other tenant can make a directory in the bucket")
	}
	// A write is refused at the latest when the file is closed.
	if f, err := other.Create(env.path("intruder.txt")); err == nil {
		_, werr := f.Write([]byte("x"))
		cerr := f.Close()
		if werr == nil && cerr == nil {
			t.Error("the other tenant can write a file in the bucket")
		}
	}

	// Nothing of the above changed the bucket.
	if got := getFile(t, owner, env.path("secret.txt")); string(got) != "secret" {
		t.Errorf("the file was changed: %q", got)
	}
	for _, key := range []string{"stolen.txt", "intruder.txt", "intruder/"} {
		if env.objectExists(t, key) {
			t.Errorf("the other tenant created %s", key)
		}
	}
}

// A file that the connection has open for writing cannot be renamed or
// removed: its object is not what the client thinks it is until the close.
func TestRenameAndRemoveWhileWriting(t *testing.T) {
	env := setup(t)
	c := env.client(t)

	for _, tc := range []struct {
		name     string
		existing bool // the file replaces an object that exists
	}{
		{"a new file", false},
		{"a file that replaces another", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprintf("open-%v.bin", tc.existing)
			p := env.path(name)
			if tc.existing {
				putFile(t, c, p, []byte("old content"))
			}
			f, err := c.Create(p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write([]byte("new content")); err != nil {
				t.Fatal(err)
			}
			wantStatus(t, "rename of a file open for writing", c.Rename(p, env.path("moved-"+name)), sftp.ErrSSHFxFailure)
			wantStatus(t, "posix rename of a file open for writing", c.PosixRename(p, env.path("moved-"+name)), sftp.ErrSSHFxFailure)
			wantStatus(t, "remove of a file open for writing", c.Remove(p), sftp.ErrSSHFxFailure)
			putFile(t, c, env.path("other-"+name), []byte("other"))
			wantStatus(t, "posix rename onto a file open for writing", c.PosixRename(env.path("other-"+name), p), sftp.ErrSSHFxFailure)

			// Nothing was moved or removed, and the close stores the file.
			if env.objectExists(t, "moved-"+name) {
				t.Error("something was moved by a refused rename")
			}
			if tc.existing {
				if got := getFile(t, c, p); string(got) != "old content" {
					t.Errorf("before the close the file reads %q, want the old content", got)
				}
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if got := getFile(t, c, p); string(got) != "new content" {
				t.Errorf("after the close the file reads %q, want the new content", got)
			}
			// Once closed, it is a file like any other.
			if err := c.Rename(p, env.path("moved-"+name)); err != nil {
				t.Errorf("rename after the close: %v", err)
			}
			if err := c.Remove(env.path("moved-" + name)); err != nil {
				t.Errorf("remove after the close: %v", err)
			}
		})
	}
}

// A path opened for writing twice stays open for writing until both are
// closed, whichever is closed first.
func TestRenameWhileWritingTwice(t *testing.T) {
	env := setup(t)
	c := env.client(t)
	p := env.path("twice.bin")

	older, err := c.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := older.Write([]byte("older")); err != nil {
		t.Fatal(err)
	}
	newer, err := c.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newer.Write([]byte("newer")); err != nil {
		t.Fatal(err)
	}
	if err := newer.Close(); err != nil {
		t.Fatal(err)
	}
	// The older handle is still open.
	wantStatus(t, "rename with the older handle open", c.Rename(p, env.path("twice-moved.bin")), sftp.ErrSSHFxFailure)
	wantStatus(t, "remove with the older handle open", c.Remove(p), sftp.ErrSSHFxFailure)
	if fi, err := c.Stat(p); err != nil || fi.Size() != int64(len("older")) {
		t.Errorf("stat with the older handle open: %v, %v, want what the older handle has written", fi, err)
	}
	if err := older.Close(); err != nil {
		t.Fatal(err)
	}
	if env.objectExists(t, "twice-moved.bin") {
		t.Error("something was moved by a refused rename")
	}
	if err := c.Rename(p, env.path("twice-moved.bin")); err != nil {
		t.Errorf("rename after both were closed: %v", err)
	}
}

// A login with a home directory that is not there succeeds, and is reported.
func TestHomeDirectoryCheck(t *testing.T) {
	endpoint, region := os.Getenv(envEndpoint), os.Getenv(envRegion)
	// users makes a user for each home directory, with the key of alice
	// and the credentials of the test.
	users := func(t *testing.T, env *testEnv, homes map[string]string) sssftp.PublicKeyAuthenticator {
		var list []sssftp.StaticUser
		for name, home := range homes {
			list = append(list, sssftp.StaticUser{
				Name:           name,
				AuthorizedKeys: []string{string(ssh.MarshalAuthorizedKey(env.userKey.PublicKey()))},
				HomeDirectory:  home,
				S3: sssftp.StaticS3{
					Endpoint: endpoint, Region: region, UsePathStyle: true,
					AccessKeyID: env.accessKey, SecretAccessKey: env.secretKey,
				},
			})
		}
		auth, err := sssftp.NewStaticAuthenticator(list)
		if err != nil {
			t.Fatal(err)
		}
		return auth
	}
	// checked receives the user whose home directory has been checked.
	checked := make(chan string, 10)
	t.Cleanup(sssftp.SetHomeCheckedHook(func(user string) { checked <- user }))
	// login logs in as user and returns the events about its home
	// directory. checked is nil when no check is expected.
	login := func(t *testing.T, env *testEnv, checked chan string, user, home string) []sssftp.Event {
		conn, err := env.dialSSH(user, ssh.PublicKeys(env.userKey))
		if err != nil {
			t.Fatalf("login of %s: %v", user, err)
		}
		c, err := sftp.NewClient(conn)
		if err != nil {
			t.Fatal(err)
		}
		// The session works whatever the home directory is.
		if _, err := c.ReadDir("/" + env.bucket); err != nil {
			t.Errorf("listing as %s: %v", user, err)
		}
		// Disconnecting cancels a check in progress, so wait for it.
		// Other logins of the test are checked too; theirs are skipped.
		for waiting := checked != nil; waiting; {
			select {
			case got := <-checked:
				waiting = got != user
			case <-time.After(10 * time.Second):
				t.Fatalf("the home directory of %s was not checked", user)
			}
		}
		c.Close()
		conn.Close()
		var found []sssftp.Event
		for _, ev := range env.events.find(sssftp.EventHomeUnavailable, home) {
			if ev.User == user {
				found = append(found, ev)
			}
		}
		return found
	}

	var env *testEnv
	env = setup(t, func(srv *sssftp.Server) {
		// env is set by the time a login asks for the users
		srv.PublicKeyAuthenticator = lazyUsers(func() sssftp.PublicKeyAuthenticator {
			return users(t, env, map[string]string{
				"root":       "/",
				"empty":      "",
				"bucket":     "/" + env.bucket,
				"dir":        "/" + env.bucket + "/home",
				"nodir":      "/" + env.bucket + "/no-such-dir",
				"nobucket":   "/sssftp-no-such-bucket",
				"isfile":     "/" + env.bucket + "/home/file.txt",
				"unchecked":  "/sssftp-no-such-bucket",
				"notcleaned": "/" + env.bucket + "/home/../home/",
			})
		})
	})
	putFile(t, env.client(t), env.path("home/file.txt"), []byte("x"))

	for _, tc := range []struct {
		user, home string
		wantEvent  bool
	}{
		{"root", "/", false},
		{"empty", "/", false},
		{"bucket", "/" + env.bucket, false},
		{"dir", "/" + env.bucket + "/home", false},
		{"notcleaned", "/" + env.bucket + "/home", false},
		{"nodir", "/" + env.bucket + "/no-such-dir", true},
		{"nobucket", "/sssftp-no-such-bucket", true},
		{"isfile", "/" + env.bucket + "/home/file.txt", true},
	} {
		t.Run(tc.user, func(t *testing.T) {
			events := login(t, env, checked, tc.user, tc.home)
			if tc.wantEvent {
				if len(events) != 1 || events[0].Err == nil {
					t.Errorf("events about the home directory: %+v, want one with an error", events)
				}
			} else if len(events) != 0 {
				t.Errorf("events about a home directory that is there: %+v", events)
			}
		})
	}

	t.Run("disabled", func(t *testing.T) {
		var env *testEnv
		env = setup(t, func(srv *sssftp.Server) {
			srv.DisableHomeDirectoryCheck = true
			srv.PublicKeyAuthenticator = lazyUsers(func() sssftp.PublicKeyAuthenticator {
				return users(t, env, map[string]string{"unchecked": "/sssftp-no-such-bucket"})
			})
		})
		if events := login(t, env, nil, "unchecked", "/sssftp-no-such-bucket"); len(events) != 0 {
			t.Errorf("events about the home directory with the check disabled: %+v", events)
		}
		for {
			select {
			case user := <-checked:
				if user == "unchecked" {
					t.Error("the home directory was checked with the check disabled")
				}
				continue
			default:
			}
			break
		}
	})
}

// lazyUsers is a PublicKeyAuthenticator made when it is first asked.
type lazyUsers func() sssftp.PublicKeyAuthenticator

func (l lazyUsers) LookupUser(ctx context.Context, req *sssftp.AuthRequest) (*sssftp.User, error) {
	return l().LookupUser(ctx, req)
}

// An upload with parts of sizes that change is stored whole.
func TestPartSize(t *testing.T) {
	const mib = 1024 * 1024
	sizer, err := sssftp.SteppedPartSize(5*mib, sssftp.PartSizeStep{FromPart: 2, Size: 6 * mib}, sssftp.PartSizeStep{FromPart: 3, Size: 7 * mib})
	if err != nil {
		t.Fatal(err)
	}
	env := setup(t, func(srv *sssftp.Server) { srv.PartSize = sizer })
	c := env.client(t, sftp.UseConcurrentWrites(true))
	// parts of 5, 6 and 7 MiB, and a rest
	data := randomData(t, (5+6+7)*mib+4321)
	p := env.path("stepped.bin")
	putFile(t, c, p, data)
	if got := getFile(t, c, p); !bytes.Equal(got, data) {
		t.Error("data read differs from the data written")
	}
}

func TestStatWhileWriting(t *testing.T) {
	env := setup(t)
	c := env.client(t)
	p := env.path("writing.bin")

	// sshfs stats a file right after creating it, and cp fails if that
	// reports that the file does not exist.
	f, err := c.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := c.Stat(p)
	if err != nil {
		t.Fatalf("stat of a file just created: %v", err)
	}
	if fi.IsDir() || fi.Size() != 0 {
		t.Errorf("stat of a file just created: size=%d dir=%v", fi.Size(), fi.IsDir())
	}
	if _, err := f.Write(make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	fi, err = f.Stat()
	if err != nil {
		t.Fatalf("fstat of a file being written: %v", err)
	}
	if fi.Size() != 1000 {
		t.Errorf("fstat of a file being written: size=%d, want 1000", fi.Size())
	}
	// The object itself does not exist before the file is closed.
	if env.objectExists(t, "writing.bin") {
		t.Error("the object exists before the file is closed")
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err = c.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 1000 {
		t.Errorf("stat after close: size=%d, want 1000", fi.Size())
	}
}

func TestDirectories(t *testing.T) {
	env := setup(t)
	c := env.client(t)

	t.Run("root lists buckets", func(t *testing.T) {
		infos, err := c.ReadDir("/")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(names(infos), env.bucket+"/") {
			t.Errorf("bucket %s is not listed in /: %v", env.bucket, names(infos))
		}
		fi, err := c.Stat("/" + env.bucket)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.IsDir() {
			t.Error("bucket is not a directory")
		}
	})

	t.Run("mkdir and list", func(t *testing.T) {
		if err := c.Mkdir(env.path("dir")); err != nil {
			t.Fatal(err)
		}
		if !env.objectExists(t, "dir/") {
			t.Error("directory marker object does not exist")
		}
		fi, err := c.Stat(env.path("dir"))
		if err != nil {
			t.Fatal(err)
		}
		if !fi.IsDir() {
			t.Error("stat of a directory does not report a directory")
		}
		infos, err := c.ReadDir(env.path("dir"))
		if err != nil {
			t.Fatal(err)
		}
		if len(infos) != 0 {
			t.Errorf("new directory is not empty: %v", names(infos))
		}

		putFile(t, c, env.path("dir/a.txt"), []byte("a"))
		putFile(t, c, env.path("dir/sub/b.txt"), []byte("bb"))
		putFile(t, c, env.path("top.txt"), []byte("t"))

		infos, err = c.ReadDir(env.path("dir"))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := names(infos), []string{"a.txt", "sub/"}; !slices.Equal(got, want) {
			t.Errorf("listing of dir: %v, want %v", got, want)
		}
		infos, err = c.ReadDir("/" + env.bucket)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := names(infos), []string{"dir/", "top.txt"}; !slices.Equal(got, want) {
			t.Errorf("listing of the bucket: %v, want %v", got, want)
		}
		// A directory that exists only as a prefix.
		fi, err = c.Stat(env.path("dir/sub"))
		if err != nil {
			t.Fatal(err)
		}
		if !fi.IsDir() {
			t.Error("stat of an implicit directory does not report a directory")
		}
	})

	t.Run("mkdir errors", func(t *testing.T) {
		wantStatus(t, "mkdir of an existing directory", c.Mkdir(env.path("dir")), sftp.ErrSSHFxFailure)
		wantStatus(t, "mkdir over a file", c.Mkdir(env.path("top.txt")), sftp.ErrSSHFxFailure)
		wantStatus(t, "mkdir of a bucket", c.Mkdir("/sssftp-new-bucket"), os.ErrPermission)
	})

	t.Run("list errors", func(t *testing.T) {
		_, err := c.ReadDir(env.path("no-such-dir"))
		wantStatus(t, "list of a missing directory", err, os.ErrNotExist)
		_, err = c.ReadDir("/sssftp-no-such-bucket")
		wantMissingBucket(t, "list of a missing bucket", err)
	})

	t.Run("a directory is not a file", func(t *testing.T) {
		wantStatus(t, "remove of a directory", c.Remove(env.path("dir")), sftp.ErrSSHFxFailure)
		_, err := c.Create(env.path("dir"))
		wantStatus(t, "create over a directory", err, sftp.ErrSSHFxFailure)
	})

	t.Run("rmdir", func(t *testing.T) {
		wantStatus(t, "rmdir of a non-empty directory", c.RemoveDirectory(env.path("dir")), sftp.ErrSSHFxFailure)
		wantStatus(t, "rmdir of a missing directory", c.RemoveDirectory(env.path("no-such-dir")), os.ErrNotExist)
		wantStatus(t, "rmdir of a bucket", c.RemoveDirectory("/"+env.bucket), os.ErrPermission)

		if err := c.Mkdir(env.path("empty-dir")); err != nil {
			t.Fatal(err)
		}
		if err := c.RemoveDirectory(env.path("empty-dir")); err != nil {
			t.Fatal(err)
		}
		_, err := c.Stat(env.path("empty-dir"))
		wantStatus(t, "stat of a removed directory", err, os.ErrNotExist)
	})

	t.Run("large directory", func(t *testing.T) {
		const count = 1100 // more than one page of ListObjectsV2
		empty := bytes.NewReader(nil)
		for i := range count {
			key := fmt.Sprintf("many/file-%04d", i)
			if _, err := env.s3.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &env.bucket, Key: &key, Body: empty}); err != nil {
				t.Fatal(err)
			}
		}
		infos, err := c.ReadDir(env.path("many"))
		if err != nil {
			t.Fatal(err)
		}
		got := names(infos)
		if len(got) != count || got[0] != "file-0000" || got[count-1] != fmt.Sprintf("file-%04d", count-1) {
			t.Errorf("listed %d entries, want %d", len(got), count)
		}
	})
}

func TestRename(t *testing.T) {
	env := setup(t)
	c := env.client(t)

	t.Run("file", func(t *testing.T) {
		data := []byte("rename me")
		putFile(t, c, env.path("upload.tmp"), data)
		if err := c.Rename(env.path("upload.tmp"), env.path("moved/upload.dat")); err != nil {
			t.Fatal(err)
		}
		if env.objectExists(t, "upload.tmp") {
			t.Error("source still exists after rename")
		}
		if got := getFile(t, c, env.path("moved/upload.dat")); !bytes.Equal(got, data) {
			t.Errorf("read %q, want %q", got, data)
		}
	})

	t.Run("existing destination", func(t *testing.T) {
		putFile(t, c, env.path("src.txt"), []byte("new"))
		putFile(t, c, env.path("dst.txt"), []byte("old"))
		wantStatus(t, "rename onto an existing file", c.Rename(env.path("src.txt"), env.path("dst.txt")), sftp.ErrSSHFxFailure)
		if got := getFile(t, c, env.path("dst.txt")); string(got) != "old" {
			t.Errorf("destination was changed by a failed rename: %q", got)
		}
		if err := c.PosixRename(env.path("src.txt"), env.path("dst.txt")); err != nil {
			t.Fatalf("posix rename: %v", err)
		}
		if got := getFile(t, c, env.path("dst.txt")); string(got) != "new" {
			t.Errorf("read %q after posix rename, want %q", got, "new")
		}
		if env.objectExists(t, "src.txt") {
			t.Error("source still exists after posix rename")
		}
	})

	t.Run("errors", func(t *testing.T) {
		if err := c.Mkdir(env.path("rdir")); err != nil {
			t.Fatal(err)
		}
		putFile(t, c, env.path("file.txt"), []byte("x"))
		wantStatus(t, "rename of a directory", c.Rename(env.path("rdir"), env.path("rdir2")), sftp.ErrSSHFxOpUnsupported)
		wantStatus(t, "rename of a missing file", c.Rename(env.path("missing"), env.path("x")), os.ErrNotExist)
		wantStatus(t, "posix rename onto a directory", c.PosixRename(env.path("file.txt"), env.path("rdir")), sftp.ErrSSHFxFailure)
	})
}

// A file larger than one copy takes is renamed by copying it in parts, up
// to the size the server allows.
func TestRenameLargerThanOneCopy(t *testing.T) {
	// 5 MiB is the smallest part the storage service takes.
	const part = 5 * 1024 * 1024
	t.Cleanup(sssftp.SetCopySizes(part, part))
	env := setup(t, func(srv *sssftp.Server) { srv.MaxRenameSize = 3 * part })
	c := env.client(t)

	t.Run("within the limit", func(t *testing.T) {
		// two parts and a bit, with what an object can carry besides data
		data := randomData(t, 2*part+12345)
		_, err := env.s3.PutObject(t.Context(), &s3.PutObjectInput{
			Bucket:      &env.bucket,
			Key:         aws.String("big src+1.bin"),
			Body:        bytes.NewReader(data),
			ContentType: aws.String("application/x-test"),
			Metadata:    map[string]string{"origin": "test"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Rename(env.path("big src+1.bin"), env.path("moved/big.bin")); err != nil {
			t.Fatal(err)
		}
		if env.objectExists(t, "big src+1.bin") {
			t.Error("source still exists after rename")
		}
		if got := getFile(t, c, env.path("moved/big.bin")); !bytes.Equal(got, data) {
			t.Errorf("the renamed file has %d bytes that differ from the %d written", len(got), len(data))
		}
		head, err := env.s3.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &env.bucket, Key: aws.String("moved/big.bin")})
		if err != nil {
			t.Fatal(err)
		}
		if aws.ToString(head.ContentType) != "application/x-test" || head.Metadata["origin"] != "test" {
			t.Errorf("content type %q and metadata %v were not carried over", aws.ToString(head.ContentType), head.Metadata)
		}
		uploads, err := env.s3.ListMultipartUploads(t.Context(), &s3.ListMultipartUploadsInput{Bucket: &env.bucket})
		if err != nil {
			t.Fatal(err)
		}
		if len(uploads.Uploads) != 0 {
			t.Errorf("%d multipart uploads are left in progress", len(uploads.Uploads))
		}
	})

	t.Run("replacing a file", func(t *testing.T) {
		data := randomData(t, part+1)
		putFile(t, c, env.path("big2.bin"), data)
		putFile(t, c, env.path("old.bin"), []byte("old"))
		wantStatus(t, "rename onto an existing file", c.Rename(env.path("big2.bin"), env.path("old.bin")), sftp.ErrSSHFxFailure)
		if err := c.PosixRename(env.path("big2.bin"), env.path("old.bin")); err != nil {
			t.Fatalf("posix rename: %v", err)
		}
		if got := getFile(t, c, env.path("old.bin")); !bytes.Equal(got, data) {
			t.Error("the file was not replaced by the renamed one")
		}
	})

	t.Run("above the limit", func(t *testing.T) {
		data := randomData(t, 3*part+1)
		putFile(t, c, env.path("huge.bin"), data)
		err := c.Rename(env.path("huge.bin"), env.path("huge2.bin"))
		wantStatus(t, "rename of a file above the limit", err, sftp.ErrSSHFxOpUnsupported)
		if err == nil || !strings.Contains(err.Error(), "15 MiB") {
			t.Errorf("the error does not name the limit: %v", err)
		}
		if !env.objectExists(t, "huge.bin") || env.objectExists(t, "huge2.bin") {
			t.Error("a refused rename changed something")
		}
	})
}

// A copy in parts counts as an open file of its connection: that is what
// makes Shutdown wait for it, and what bounds how many run at once.
func TestRenameLargerThanOneCopyCountsAsOpenFile(t *testing.T) {
	const part = 5 * 1024 * 1024
	t.Cleanup(sssftp.SetCopySizes(part, part))
	env := setup(t, func(srv *sssftp.Server) {
		srv.MaxRenameSize = 3 * part
		srv.MaxOpenFiles = 1
	})
	c := env.client(t)
	putFile(t, c, env.path("big.bin"), randomData(t, part+1))
	putFile(t, c, env.path("small.bin"), []byte("small"))

	held, err := c.Open(env.path("small.bin"))
	if err != nil {
		t.Fatal(err)
	}
	err = c.Rename(env.path("big.bin"), env.path("big2.bin"))
	if err == nil || !strings.Contains(err.Error(), "too many open files") {
		t.Errorf("a copy in parts on a connection with all its files open: %v, want too many open files", err)
	}
	// A rename that is one copy is not counted.
	if err := c.Rename(env.path("small.bin"), env.path("small2.bin")); err != nil {
		t.Errorf("rename of a small file with all files open: %v", err)
	}
	held.Close()
	if err := c.Rename(env.path("big.bin"), env.path("big2.bin")); err != nil {
		t.Errorf("a copy in parts after the open file was closed: %v", err)
	}
}

// holdPartCopies is an HTTP transport that keeps the copy of a part from
// reaching the storage service until its request is given up.
type holdPartCopies struct {
	arrived  chan struct{} // closed when the first copy of a part arrives
	givenUp  chan struct{} // closed when one has been given up
	arriving sync.Once
	giving   sync.Once
}

func (h *holdPartCopies) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("x-amz-copy-source") == "" || !req.URL.Query().Has("partNumber") {
		return http.DefaultTransport.RoundTrip(req)
	}
	h.arriving.Do(func() { close(h.arrived) })
	<-req.Context().Done()
	h.giving.Do(func() { close(h.givenUp) })
	return nil, req.Context().Err()
}

// A copy in parts ends when its connection does: the destination is not
// written, the source stays, and the multipart upload is aborted.
func TestRenameLargerThanOneCopyEndsWithTheConnection(t *testing.T) {
	const part = 5 * 1024 * 1024
	t.Cleanup(sssftp.SetCopySizes(part, part))
	hold := &holdPartCopies{arrived: make(chan struct{}), givenUp: make(chan struct{})}
	env := setup(t, func(srv *sssftp.Server) {
		srv.MaxRenameSize = 3 * part
		srv.ConfigureS3 = func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: hold} }
	})
	data := randomData(t, 2*part+1)
	if _, err := env.s3.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: &env.bucket, Key: aws.String("big.bin"), Body: bytes.NewReader(data),
	}); err != nil {
		t.Fatal(err)
	}

	conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	renamed := make(chan error, 1)
	go func() { renamed <- c.Rename(env.path("big.bin"), env.path("big2.bin")) }()
	select {
	case <-hold.arrived:
	case err := <-renamed:
		t.Fatalf("the rename ended before a part was copied: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("no part was copied")
	}

	conn.Close()
	select {
	case <-hold.givenUp:
	case <-time.After(30 * time.Second):
		t.Fatal("the copy went on after the connection had ended")
	}
	eventually(t, "abort of the multipart upload", func() error {
		uploads, err := env.s3.ListMultipartUploads(t.Context(), &s3.ListMultipartUploadsInput{Bucket: &env.bucket})
		if err != nil {
			return err
		}
		if len(uploads.Uploads) != 0 {
			return fmt.Errorf("%d multipart uploads are in progress", len(uploads.Uploads))
		}
		return nil
	})
	if !env.objectExists(t, "big.bin") || env.objectExists(t, "big2.bin") {
		t.Error("the rename that was cut off changed something")
	}
}

func TestInterruptedUpload(t *testing.T) {
	env := setup(t)

	for _, tc := range []struct {
		name string
		file string
		size int
	}{
		{"before the first part", "interrupted-small.bin", 1000},
		{"during a multipart upload", "interrupted-large.bin", sssftp.DefaultPartSize + 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			c, err := sftp.NewClient(conn)
			if err != nil {
				t.Fatal(err)
			}
			p := env.path(tc.file)
			f, err := c.Create(p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(f, bytes.NewReader(randomData(t, tc.size))); err != nil {
				t.Fatal(err)
			}
			// Drop the connection without closing the file.
			conn.Close()

			// The server emits the write event once it has aborted the upload.
			deadline := time.Now().Add(10 * time.Second)
			for len(env.events.find(sssftp.EventWrite, p)) == 0 {
				if time.Now().After(deadline) {
					t.Fatal("the server did not finish the interrupted upload")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if evs := env.events.find(sssftp.EventWrite, p); evs[len(evs)-1].Err == nil {
				t.Error("the write event of an interrupted upload has no error")
			}
			if env.objectExists(t, tc.file) {
				t.Error("an object was stored by an interrupted upload")
			}
			out, err := env.s3.ListMultipartUploads(t.Context(), &s3.ListMultipartUploadsInput{Bucket: &env.bucket})
			if err != nil {
				t.Fatal(err)
			}
			if len(out.Uploads) != 0 {
				t.Errorf("%d multipart uploads were left behind", len(out.Uploads))
			}
		})
	}
}

// A client that sends one file over two connections, each writing its part
// of the file at its offset, does not get a file: the gateway cannot join
// what two handles write. It must fail where the client sees it, and must
// not store a mixture.
func TestUploadSplitOverConnections(t *testing.T) {
	env := setup(t)
	first, second := env.client(t), env.client(t)
	p := env.path("split.bin")
	data := randomData(t, 2<<20)
	half := len(data) / 2

	open := func(c *sftp.Client) *sftp.File {
		t.Helper()
		f, err := c.OpenFile(p, os.O_WRONLY|os.O_CREATE)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	a, b := open(first), open(second)
	if _, err := a.WriteAt(data[:half], 0); err != nil {
		t.Fatalf("the part at the start: %v", err)
	}
	// The part that does not start at the beginning of the file is
	// refused, when it is written or at the latest when it is closed.
	_, writeErr := b.WriteAt(data[half:], int64(half))
	closeErr := b.Close()
	if writeErr == nil && closeErr == nil {
		t.Error("the part at an offset was written and closed without an error")
	}
	if err := a.Close(); err != nil {
		t.Fatalf("closing the part at the start: %v", err)
	}
	// What is stored is what the handle that started at the beginning
	// wrote, and nothing of the other.
	if got := getFile(t, first, p); !bytes.Equal(got, data[:half]) {
		t.Errorf("the object has %d bytes that are not the first part of %d bytes", len(got), half)
	}
}

// byType returns the recorded events of the given type.
func (r *eventRecorder) byType(typ sssftp.EventType) []sssftp.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found []sssftp.Event
	for _, ev := range r.events {
		if ev.Type == typ {
			found = append(found, ev)
		}
	}
	return found
}

// What failed is an event too: an audit wants the attempts, not only what
// succeeded.
func TestEventsOfFailures(t *testing.T) {
	t.Run("a wrong password", func(t *testing.T) {
		env := setup(t)
		if conn, err := env.dialSSH(env.accessKey, ssh.Password("wrong")); err == nil {
			conn.Close()
			t.Fatal("a wrong password logged in")
		}
		eventually(t, "the event of the failed login", func() error {
			evs := env.events.byType(sssftp.EventLoginFailed)
			if len(evs) != 1 {
				return fmt.Errorf("%d events", len(evs))
			}
			ev := evs[0]
			if ev.User != env.accessKey || ev.Method != "password" || ev.Err == nil || ev.RemoteAddr == nil || ev.Time.IsZero() {
				t.Errorf("unexpected event: %+v", ev)
			}
			return nil
		})
		if evs := env.events.byType(sssftp.EventLogin); len(evs) != 0 {
			t.Errorf("login events after a failed login: %+v", evs)
		}
	})

	t.Run("public keys that are not the user's", func(t *testing.T) {
		env := setup(t)
		// Several keys are offered on one connection: one failure.
		if conn, err := env.dialSSH("alice", ssh.PublicKeys(newSigner(t), newSigner(t))); err == nil {
			conn.Close()
			t.Fatal("unknown keys logged in")
		}
		eventually(t, "the event of the failed login", func() error {
			evs := env.events.byType(sssftp.EventLoginFailed)
			if len(evs) != 1 {
				return fmt.Errorf("%d events", len(evs))
			}
			if ev := evs[0]; ev.User != "alice" || ev.Method != "publickey" || ev.Err == nil {
				t.Errorf("unexpected event: %+v", ev)
			}
			return nil
		})
	})

	t.Run("a login", func(t *testing.T) {
		env := setup(t)
		conn, err := env.dialSSH("alice", ssh.PublicKeys(env.userKey))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		eventually(t, "the login event", func() error {
			evs := env.events.byType(sssftp.EventLogin)
			if len(evs) != 1 {
				return fmt.Errorf("%d events", len(evs))
			}
			if ev := evs[0]; ev.User != "alice" || ev.Method != "publickey" || ev.Err != nil {
				t.Errorf("unexpected event: %+v", ev)
			}
			if got := evs[0].HostKeyAlgorithm; got != ssh.KeyAlgoED25519 {
				t.Errorf("host key algorithm %q, want %q", got, ssh.KeyAlgoED25519)
			}
			return nil
		})
		if evs := env.events.byType(sssftp.EventLoginFailed); len(evs) != 0 {
			t.Errorf("failed login events of a login that succeeded: %+v", evs)
		}
	})

	t.Run("logins with either of two host keys", func(t *testing.T) {
		rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		second, err := ssh.NewSignerFromKey(rsaKey)
		if err != nil {
			t.Fatal(err)
		}
		env := setup(t, func(srv *sssftp.Server) { srv.HostKeys = append(srv.HostKeys, second) })
		// A client that knows one of the keys asks for its algorithms.
		for _, c := range []struct {
			key        ssh.PublicKey
			algorithms []string
			want       string
		}{
			{env.hostKey, []string{ssh.KeyAlgoED25519}, ssh.KeyAlgoED25519},
			{second.PublicKey(), []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}, ssh.KeyAlgoRSASHA512},
		} {
			conn, err := ssh.Dial("tcp", env.addr, &ssh.ClientConfig{
				User:              "alice",
				Auth:              []ssh.AuthMethod{ssh.PublicKeys(env.userKey)},
				HostKeyCallback:   ssh.FixedHostKey(c.key),
				HostKeyAlgorithms: c.algorithms,
				Timeout:           10 * time.Second,
			})
			if err != nil {
				t.Fatalf("with the host key %s: %v", c.key.Type(), err)
			}
			conn.Close()
		}
		eventually(t, "the login events", func() error {
			evs := env.events.byType(sssftp.EventLogin)
			if len(evs) != 2 {
				return fmt.Errorf("%d events", len(evs))
			}
			// in either order: the server records each login by itself
			got := []string{evs[0].HostKeyAlgorithm, evs[1].HostKeyAlgorithm}
			slices.Sort(got)
			if want := []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoED25519}; !slices.Equal(got, want) {
				t.Errorf("host key algorithms %q, want %q", got, want)
			}
			return nil
		})
	})

	t.Run("a login past the limit of the user", func(t *testing.T) {
		env := setup(t, func(srv *sssftp.Server) { srv.MaxConnectionsPerUser = 1 })
		env.client(t)
		conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
		if err == nil {
			_, err = sftp.NewClient(conn)
			conn.Close()
		}
		if err == nil {
			t.Fatal("a second connection of the user was served")
		}
		eventually(t, "the event of the refused login", func() error {
			evs := env.events.byType(sssftp.EventLoginRefused)
			if len(evs) != 1 {
				return fmt.Errorf("%d events", len(evs))
			}
			ev := evs[0]
			if ev.User != env.accessKey || ev.Method != "password" || !errors.Is(ev.Err, sssftp.ErrLimitExceeded) {
				t.Errorf("unexpected event: %+v", ev)
			}
			if ev.HostKeyAlgorithm != ssh.KeyAlgoED25519 {
				t.Errorf("host key algorithm %q, want %q", ev.HostKeyAlgorithm, ssh.KeyAlgoED25519)
			}
			return nil
		})
		// It was not a login: one login event, of the first connection.
		if evs := env.events.byType(sssftp.EventLogin); len(evs) != 1 {
			t.Errorf("%d login events, want 1", len(evs))
		}
	})

	t.Run("files that cannot be opened", func(t *testing.T) {
		env := setup(t)
		c := env.client(t)
		missing := env.path("no-such-file.bin")
		if _, err := c.Open(missing); err == nil {
			t.Fatal("a file that does not exist was opened")
		}
		if evs := env.events.find(sssftp.EventRead, missing); len(evs) != 1 || evs[0].Err == nil || evs[0].Bytes != 0 {
			t.Errorf("read events of a file that does not exist: %+v", evs)
		}
		// A directory cannot be opened for writing.
		dir := env.path("a-directory")
		if err := c.Mkdir(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Create(dir); err == nil {
			t.Fatal("a directory was opened for writing")
		}
		if evs := env.events.find(sssftp.EventWrite, dir); len(evs) != 1 || evs[0].Err == nil {
			t.Errorf("write events of a directory: %+v", evs)
		}
	})

	t.Run("an open past the limit", func(t *testing.T) {
		env := setup(t, func(srv *sssftp.Server) { srv.MaxOpenFiles = 1 })
		c := env.client(t)
		p := env.path("one.bin")
		putFile(t, c, p, []byte("x"))
		f, err := c.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := c.Open(p); err == nil {
			t.Fatal("a second file was opened with a limit of one")
		}
		var refused []sssftp.Event
		for _, ev := range env.events.find(sssftp.EventRead, p) {
			if ev.Err != nil {
				refused = append(refused, ev)
			}
		}
		if len(refused) != 1 || !errors.Is(refused[0].Err, sssftp.ErrLimitExceeded) {
			t.Errorf("events of the refused open: %+v", refused)
		}
	})
}
