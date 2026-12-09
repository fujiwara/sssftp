package sssftp_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/fujiwara/sssftp"
	"golang.org/x/crypto/ssh"
)

// account is what the example service knows about one of its users.
type account struct {
	Name   string
	Tenant string
	Bucket string
	Keys   []ssh.PublicKey
	// credentials for the storage service that are the user's own
	AccessKeyID, SecretAccessKey, SessionToken string
	// what the tenant's plan allows
	MaxConnections, MaxUploads, MaxOpenFiles int
}

// accounts is the user database of the example service.
type accounts interface {
	Find(ctx context.Context, name string) (*account, error)
}

// serviceAuth authenticates users of the example service by public key.
type serviceAuth struct {
	accounts accounts
}

// LookupUser returns the keys a user may log in with and the session they
// get. It only reads: it is called before the client has proven anything,
// and several times per connection.
func (a serviceAuth) LookupUser(ctx context.Context, req *sssftp.AuthRequest) (*sssftp.User, error) {
	acct, err := a.accounts.Find(ctx, req.User)
	if err != nil {
		// The client is told nothing but that the login failed.
		return nil, fmt.Errorf("%w: %w", sssftp.ErrAuthFailed, err)
	}
	return &sssftp.User{
		PublicKeys: acct.Keys,
		Session: &sssftp.Session{
			User:          acct.Name,
			HomeDirectory: "/" + acct.Bucket,
			Endpoint:      "https://s3.example.com",
			Region:        "us-east-1",
			Credentials: credentials.NewStaticCredentialsProvider(
				acct.AccessKeyID, acct.SecretAccessKey, acct.SessionToken),
			Tenant: acct.Tenant,
			TenantLimits: sssftp.TenantLimits{
				MaxConnections: acct.MaxConnections,
				MaxUploads:     acct.MaxUploads,
				MaxOpenFiles:   acct.MaxOpenFiles,
			},
		},
	}, nil
}

// auditLog writes the events of the server to the audit log of the service.
type auditLog struct {
	logger *slog.Logger
}

// HandleEvent replaces the hook that writes events to the Logger, so it
// records everything an audit needs: who, from where, what, and whether it
// failed.
func (a auditLog) HandleEvent(ctx context.Context, ev *sssftp.Event) {
	attrs := []slog.Attr{
		slog.Time("at", ev.Time),
		slog.String("event", string(ev.Type)),
		slog.String("user", ev.User),
		slog.String("tenant", ev.Tenant),
		slog.String("remote_addr", ev.RemoteAddr.String()),
	}
	if ev.Method != "" {
		attrs = append(attrs, slog.String("method", ev.Method)) // of a login
	}
	if ev.ClientVersion != "" {
		attrs = append(attrs, slog.String("client_version", ev.ClientVersion)) // of a login
	}
	if ev.HostKeyAlgorithm != "" {
		// of a login: which host key the client was shown, to see who
		// still uses a key that is being replaced
		attrs = append(attrs, slog.String("host_key_algorithm", ev.HostKeyAlgorithm))
	}
	if ev.Path != "" {
		attrs = append(attrs, slog.String("path", ev.Path))
	}
	if ev.Target != "" {
		attrs = append(attrs, slog.String("target", ev.Target)) // of a rename
	}
	if ev.Type == sssftp.EventRead || ev.Type == sssftp.EventWrite {
		attrs = append(attrs, slog.Int64("bytes", ev.Bytes))
	}
	level := slog.LevelInfo
	if ev.Err != nil {
		// A failed operation is an event too, and must not read like a
		// successful one.
		level = slog.LevelWarn
		attrs = append(attrs, slog.String("error", ev.Err.Error()))
	}
	a.logger.LogAttrs(ctx, level, "sftp", attrs...)
}

// A server for production: an authenticator of the service, limits, an
// audit log, and a shutdown that lets transfers finish.
func Example_server() {
	var db accounts // the user database of the service
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	// The host key is the same on every instance and comes from where
	// the service keeps its secrets.
	pem, err := os.ReadFile("/run/secrets/ssh_host_ed25519_key")
	if err != nil {
		logger.Error("host key", "error", err)
		return
	}
	hostKey, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		logger.Error("host key", "error", err)
		return
	}

	srv := &sssftp.Server{
		HostKeys:               []ssh.Signer{hostKey},
		PublicKeyAuthenticator: serviceAuth{accounts: db},
		Logger:                 logger,
		EventHook:              auditLog{logger: logger},

		// What the instance can carry: see the guide for how to choose.
		MaxConnections:           2000,
		MaxConnectionsPerAddress: 100,
		MaxConnectionsPerUser:    20,
		MaxUploads:               40,
		AuthLimiter:              sssftp.NewMemoryAuthLimiter(10, time.Minute),
	}

	l, err := net.Listen("tcp", ":2222")
	if err != nil {
		logger.Error("listen", "error", err)
		return
	}

	// On SIGTERM, stop accepting and let transfers in progress finish.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(context.Background(), l) }()
	select {
	case err := <-served:
		logger.Error("serve", "error", err)
		return
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("closed connections with transfers in progress", "error", err)
	}
	if err := <-served; err != nil && !errors.Is(err, sssftp.ErrServerClosed) {
		logger.Error("serve", "error", err)
	}
}

// Parts that grow with the file, so that large files fit without every
// upload paying for large parts.
func ExampleSteppedPartSize() {
	// 8 MiB for the first 1,000 parts, 64 MiB for the next 4,000, and
	// 512 MiB from there.
	sizer, err := sssftp.SteppedPartSize(8<<20,
		sssftp.PartSizeStep{FromPart: 1001, Size: 64 << 20},
		sssftp.PartSizeStep{FromPart: 5001, Size: 512 << 20},
	)
	if err != nil {
		fmt.Println(err)
		return
	}
	largest, err := sssftp.MaxUploadSize(sizer)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Printf("%.1f TiB\n", float64(largest)/(1<<40))
	// Output: 2.7 TiB
}
