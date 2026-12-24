// Command sssftp is a reference SFTP gateway server for S3-compatible object storage.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/fujiwara/sssftp"
	"golang.org/x/crypto/ssh"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), signals()...)
	defer stop()
	// After the first signal, which starts the shutdown, the default
	// handling is back: a second signal ends the process at once.
	context.AfterFunc(ctx, stop)
	if err := run(ctx, os.Args[1:]); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

type options struct {
	listen         string
	hostKeys       []string
	endpoint       string
	region         string
	pathStyle      bool
	accessKeyLogin bool
	users          string
	maxConns       int
	maxUserConns   int
	maxAddrConns   int
	maxOpenFiles   int
	maxRenameSize  int64
	maxUploads     int
	uploadSpoolDir string
	idleTimeout    time.Duration
	shutdownWait   time.Duration
	otel           bool
	s3Timeout      time.Duration
	s3Stall        time.Duration
	s3MaxIdle      int
	s3Attempts     int
	legacyAlgos    bool
	hostKeyUpdate  bool
	proxyProtocol  bool
	proxyTrusted   []string
	authFailures   int
	authWindow     time.Duration
	debug          bool
	logFormat      string
	version        bool
}

func parseOptions(args []string) (*options, error) {
	var o options
	fl := flag.NewFlagSet("sssftp", flag.ContinueOnError)
	fl.StringVar(&o.listen, "listen", "127.0.0.1:2222", "address to listen on")
	fl.Func("host-key", "path to the SSH host private key; created if it does not exist. Without the flag, a temporary key is used. Can be given more than once, for keys of different types that all exist", func(v string) error {
		if v == "" {
			return errors.New("empty path")
		}
		o.hostKeys = append(o.hostKeys, v)
		return nil
	})
	fl.StringVar(&o.endpoint, "endpoint", "", "S3 endpoint URL for access key login (default: AWS)")
	fl.StringVar(&o.region, "region", "us-east-1", "S3 region for access key login")
	fl.BoolVar(&o.pathStyle, "path-style", true, "use path-style S3 addressing for access key login")
	fl.BoolVar(&o.accessKeyLogin, "access-key-login", true, "accept an S3 access key ID and secret access key as user name and password")
	fl.StringVar(&o.users, "users", "", "path to a JSON file of users for public key authentication")
	fl.IntVar(&o.maxConns, "max-connections", 0, "connections served at once; 0 means no limit")
	fl.IntVar(&o.maxUserConns, "max-connections-per-user", 0, "connections one user may have at once; 0 means no limit")
	fl.IntVar(&o.maxAddrConns, "max-connections-per-address", 0, "connections one client address may have at once, an IPv6 /64 counting as one address; 0 means no limit")
	fl.IntVar(&o.maxOpenFiles, "max-open-files", sssftp.DefaultMaxOpenFiles, "files and directories one connection may have open at once; 0 means no limit")
	fl.IntVar(&o.maxUploads, "max-uploads", 0, "uploads in progress at once on the whole server; 0 means no limit")
	fl.StringVar(&o.uploadSpoolDir, "upload-spool-dir", "", "directory in which the parts of uploads are kept in encrypted files, in place of memory; it should be on a disk and for the gateway only, is made with mode 0700 if it is not there, and is refused if others can use it. Without the flag they are kept in memory")
	fl.Func("max-rename-size", "largest file that can be renamed, as a number of bytes or with a unit, such as 100GiB. Files above 5GiB are copied in parts, which takes time in proportion to their size (default 5GiB)", func(v string) (err error) {
		o.maxRenameSize, err = parseSize(v)
		return err
	})
	fl.DurationVar(&o.idleTimeout, "idle-timeout", 10*time.Minute, "close a connection with no SFTP request for this long; 0 disables")
	fl.DurationVar(&o.s3Timeout, "s3-timeout", sssftp.DefaultS3Timeout, "bound of each call to S3 that carries no object data (head, list, delete); 0 means no bound")
	fl.DurationVar(&o.s3Stall, "s3-stall-timeout", sssftp.DefaultS3StallTimeout, "fail a call to S3 when no byte moves on its connection for this long; 0 means no check")
	fl.IntVar(&o.s3Attempts, "s3-max-attempts", 0, "attempts of a call to S3 before it fails; 0 leaves it to the SDK, which makes three")
	fl.IntVar(&o.s3MaxIdle, "s3-max-idle-conns", 0, "idle connections to a host of the storage service kept to be used again, over all SFTP connections; 0 means no limit")
	fl.BoolVar(&o.hostKeyUpdate, "host-key-update", true, "tell clients that have logged in of all host keys, so that OpenSSH clients learn one that was added (their UpdateHostKeys option)")
	fl.BoolVar(&o.legacyAlgos, "legacy-algorithms", false, "also offer SHA-1 algorithms for old clients: diffie-hellman-group14-sha1, hmac-sha1-96, and ssh-rsa signatures of public keys and of an RSA host key")
	fl.BoolVar(&o.otel, "otel", false, "report metrics and traces with OpenTelemetry over OTLP/HTTP, configured by the OTEL_* environment variables")
	var proxyTrusted string
	fl.BoolVar(&o.proxyProtocol, "proxy-protocol", false, "read the client address from a PROXY protocol header, for use behind a load balancer; needs -proxy-protocol-trusted")
	fl.StringVar(&proxyTrusted, "proxy-protocol-trusted", "", "comma-separated networks (CIDR) or addresses of the load balancers: connections from them must begin with a PROXY protocol header, and no header is believed from anywhere else")
	fl.DurationVar(&o.shutdownWait, "shutdown-timeout", 30*time.Second, "on SIGTERM or SIGINT, wait this long for transfers in progress before closing their connections")
	fl.IntVar(&o.authFailures, "auth-max-failures", 10, "failed authentication attempts allowed per remote address within -auth-failure-window; 0 disables the limit")
	fl.DurationVar(&o.authWindow, "auth-failure-window", time.Minute, "time window of -auth-max-failures")
	fl.BoolVar(&o.debug, "debug", false, "enable debug logging, including every SFTP request")
	fl.StringVar(&o.logFormat, "log-format", "text", "log format: text or json")
	fl.BoolVar(&o.version, "version", false, "show version")
	if err := fl.Parse(args); err != nil {
		return nil, err
	}
	if o.logFormat != "text" && o.logFormat != "json" {
		return nil, fmt.Errorf("invalid -log-format %q: must be text or json", o.logFormat)
	}
	if o.s3MaxIdle < 0 {
		return nil, errors.New("invalid -s3-max-idle-conns: must not be negative")
	}
	if o.maxConns < 0 || o.maxUserConns < 0 || o.maxAddrConns < 0 || o.maxOpenFiles < 0 || o.maxUploads < 0 {
		return nil, errors.New("invalid -max-connections, -max-connections-per-user, -max-connections-per-address, -max-open-files or -max-uploads: must not be negative")
	}
	trusted, err := parseTrustedNetworks(proxyTrusted)
	if err != nil {
		return nil, fmt.Errorf("invalid -proxy-protocol-trusted: %w", err)
	}
	o.proxyTrusted = trusted
	if o.proxyProtocol && len(trusted) == 0 {
		return nil, errors.New("-proxy-protocol needs -proxy-protocol-trusted: a PROXY header must not be believed from just anywhere")
	}
	if !o.proxyProtocol && len(trusted) > 0 {
		return nil, errors.New("-proxy-protocol-trusted is set without -proxy-protocol")
	}
	if o.s3Timeout < 0 || o.s3Stall < 0 || o.s3Attempts < 0 {
		return nil, errors.New("invalid -s3-timeout, -s3-stall-timeout or -s3-max-attempts: must not be negative")
	}
	if o.shutdownWait < 0 {
		return nil, fmt.Errorf("invalid -shutdown-timeout %v: must not be negative", o.shutdownWait)
	}
	if o.idleTimeout < 0 {
		return nil, fmt.Errorf("invalid -idle-timeout %v: must not be negative", o.idleTimeout)
	}
	if o.authFailures < 0 {
		return nil, fmt.Errorf("invalid -auth-max-failures %d: must not be negative", o.authFailures)
	}
	if o.authFailures > 0 && o.authWindow <= 0 {
		return nil, fmt.Errorf("invalid -auth-failure-window %v: must be positive", o.authWindow)
	}
	if !o.accessKeyLogin && o.users == "" {
		return nil, errors.New("no authentication method: set -users or enable -access-key-login")
	}
	return &o, nil
}

func run(ctx context.Context, args []string) error {
	o, err := parseOptions(args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if o.version {
		fmt.Println(sssftp.Version)
		return nil
	}
	level := slog.LevelInfo
	if o.debug {
		level = slog.LevelDebug
	}
	var logHandler slog.Handler = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})
	if o.logFormat == "json" {
		logHandler = slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level})
	}
	logger := slog.New(logHandler)

	hostKeys, err := loadHostKeys(o.hostKeys, logger)
	if err != nil {
		return err
	}
	srv := &sssftp.Server{
		HostKeys:                 hostKeys,
		DisableHostKeyUpdate:     !o.hostKeyUpdate,
		Logger:                   logger,
		MaxConnections:           o.maxConns,
		MaxConnectionsPerUser:    o.maxUserConns,
		MaxConnectionsPerAddress: o.maxAddrConns,
		MaxRenameSize:            o.maxRenameSize,
		MaxOpenFiles:             o.maxOpenFiles,
		MaxUploads:               o.maxUploads,
		UploadSpoolDir:           o.uploadSpoolDir,
		IdleTimeout:              o.idleTimeout,
		S3Timeout:                orDisabled(o.s3Timeout),
		S3StallTimeout:           orDisabled(o.s3Stall),
		S3MaxAttempts:            o.s3Attempts,
		S3MaxIdleConns:           o.s3MaxIdle,
	}
	if o.legacyAlgos {
		logger.Warn("offering SHA-1 algorithms for old clients")
		secure := ssh.SupportedAlgorithms()
		srv.KeyExchanges = append(secure.KeyExchanges, ssh.InsecureKeyExchangeDH14SHA1)
		srv.MACs = append(secure.MACs, ssh.InsecureHMACSHA196)
		srv.PublicKeyAuthAlgorithms = append(secure.PublicKeyAuths, ssh.KeyAlgoRSA)
		srv.HostKeyAlgorithms = append(secure.HostKeys, ssh.KeyAlgoRSA)
	}
	if o.authFailures > 0 {
		srv.AuthLimiter = sssftp.NewMemoryAuthLimiter(o.authFailures, o.authWindow)
	}
	// the 0 of the flag means no limit, which is negative to the Server,
	// for which 0 means the default
	if o.maxOpenFiles == 0 {
		srv.MaxOpenFiles = -1
	}
	if o.idleTimeout == 0 {
		srv.IdleTimeout = -1
	}
	if o.accessKeyLogin {
		srv.PasswordAuthenticator = &sssftp.AccessKeyAuthenticator{
			Endpoint:     o.endpoint,
			Region:       o.region,
			UsePathStyle: o.pathStyle,
		}
	}
	if o.users != "" {
		auth, err := sssftp.LoadStaticAuthenticator(o.users)
		if err != nil {
			return err
		}
		srv.PublicKeyAuthenticator = auth
	}

	if o.otel {
		stopTelemetry, err := setupTelemetry(ctx, srv)
		if err != nil {
			return fmt.Errorf("failed to set up OpenTelemetry: %w", err)
		}
		// After the server has stopped, so that the last operations are
		// exported too.
		defer func() {
			flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := stopTelemetry(flushCtx); err != nil {
				logger.Warn("failed to export the last metrics and traces", "error", err)
			}
		}()
	}

	l, err := net.Listen("tcp", o.listen)
	if err != nil {
		return err
	}
	if o.proxyProtocol {
		if l, err = withProxyProtocol(l, o.proxyTrusted); err != nil {
			return err
		}
	}
	logger.Info("sssftp started",
		"version", sssftp.Version,
		"listen", l.Addr().String(),
		"host_keys", hostKeyFingerprints(hostKeys),
		"access_key_login", o.accessKeyLogin,
		"public_key_login", o.users != "",
		"proxy_protocol", o.proxyProtocol,
		"otel", o.otel,
	)
	// ctx is done on the first SIGTERM or SIGINT. The server then stops
	// accepting connections and lets transfers in progress finish.
	served := make(chan error, 1)
	go func() { served <- srv.Serve(context.Background(), l) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	logger.Info("shutting down", "timeout", o.shutdownWait.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), o.shutdownWait)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("closed connections with transfers in progress", "error", err)
	}
	if err := <-served; err != nil && !errors.Is(err, sssftp.ErrServerClosed) {
		return err
	}
	logger.Info("stopped")
	return nil
}

// orDisabled turns the 0 of a flag, which means "off", into the negative
// value that means "off" to the Server, for which 0 means "the default".
func orDisabled(d time.Duration) time.Duration {
	if d == 0 {
		return -1
	}
	return d
}

// loadHostKeys reads the host keys at paths. A single one is created if it
// does not exist, and no path yields a key that lasts only for this
// process. Several must all exist: keys created here are all of one type,
// and a server has one key of a type.
func loadHostKeys(paths []string, logger *slog.Logger) ([]ssh.Signer, error) {
	if len(paths) <= 1 {
		path := ""
		if len(paths) == 1 {
			path = paths[0]
		}
		key, err := loadHostKey(path, logger)
		if err != nil {
			return nil, err
		}
		return []ssh.Signer{key}, nil
	}
	keys := make([]ssh.Signer, 0, len(paths))
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("host key %s does not exist: a key is created only if it is the only one", path)
			}
			return nil, err
		}
		key, err := ssh.ParsePrivateKey(b)
		if err != nil {
			return nil, fmt.Errorf("host key %s: %w", path, err)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// hostKeyFingerprints describes keys for the log, each as its type and
// its fingerprint, which is what a client shows of an unknown host key.
func hostKeyFingerprints(keys []ssh.Signer) []string {
	fps := make([]string, len(keys))
	for i, key := range keys {
		fps[i] = key.PublicKey().Type() + " " + ssh.FingerprintSHA256(key.PublicKey())
	}
	return fps
}

// loadHostKey reads the host key at path, creating it if it does not exist.
// An empty path yields a key that lasts only for this process.
func loadHostKey(path string, logger *slog.Logger) (ssh.Signer, error) {
	if path != "" {
		b, err := os.ReadFile(path)
		if err == nil {
			key, err := ssh.ParsePrivateKey(b)
			if err != nil {
				return nil, fmt.Errorf("host key %s: %w", path, err)
			}
			return key, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if path == "" {
		logger.Warn("using a temporary host key; set -host-key to keep it across restarts")
	} else {
		block, err := ssh.MarshalPrivateKey(priv, "sssftp host key")
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			return nil, err
		}
		logger.Info("created a host key", "path", path)
	}
	return ssh.NewSignerFromKey(priv)
}

// parseSize parses a size: a positive number of bytes, or one with the
// unit MiB, GiB or TiB.
func parseSize(v string) (int64, error) {
	unit := int64(1)
	for suffix, size := range map[string]int64{"MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40} {
		if rest, ok := strings.CutSuffix(v, suffix); ok {
			v, unit = rest, size
			break
		}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/unit {
		return 0, errors.New("must be a positive number of bytes, or one with the unit MiB, GiB or TiB")
	}
	return n * unit, nil
}
