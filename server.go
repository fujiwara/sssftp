package sssftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Server is an SFTP server that stores files in S3-compatible object storage.
//
// Set the fields before calling Serve. HostKeys and at least one of
// PublicKeyAuthenticator and PasswordAuthenticator are required.
type Server struct {
	// HostKeys are the SSH host keys. Instances behind one load balancer
	// must share them.
	//
	// There can be one of a type, as ssh-ed25519 or ssh-rsa are, and a
	// client is shown the one whose algorithm it asks for first. That is
	// how a key is replaced by one of another type: both are served
	// until clients know the new one.
	//
	// An RSA key signs with SHA-2 only (rsa-sha2-256, rsa-sha2-512), not
	// with the SHA-1 signature ssh-rsa, unless HostKeyAlgorithms says
	// otherwise.
	HostKeys []ssh.Signer

	// PublicKeyAuthenticator enables public key authentication when set.
	PublicKeyAuthenticator PublicKeyAuthenticator
	// PasswordAuthenticator enables password authentication when set.
	PasswordAuthenticator PasswordAuthenticator

	// AuthLimiter limits authentication attempts when set.
	// See MemoryAuthLimiter.
	AuthLimiter AuthLimiter

	// MaxConnections is the number of connections served at once,
	// connections that have not logged in yet included. Further
	// connections are closed as they arrive. Zero means no limit.
	MaxConnections int
	// MaxConnectionsPerUser is the number of connections one user
	// (Session.User) may have at once. A further login is closed right
	// after it authenticates. Zero means no limit.
	MaxConnectionsPerUser int

	// MaxConnectionsPerAddress is the number of connections one client
	// address may have at once, connections that have not logged in yet
	// included. Further connections are closed as they arrive. Zero
	// means no limit.
	//
	// An IPv6 client is counted by its /64, not by its address. The
	// address is the one the connection reports: behind a load balancer
	// that is the balancer's, unless the listener takes the client's
	// from the PROXY protocol. Clients that share an address, behind a
	// NAT or a proxy, share the limit.
	MaxConnectionsPerAddress int
	// MaxOpenFiles is the number of files and directories one connection
	// may have open at once, over all its sessions. An open past it is
	// refused. Each file open for writing can hold buffers of tens of
	// megabytes, and each open for reading up to 9 MiB, so this is what
	// bounds the memory one connection can take. If zero,
	// DefaultMaxOpenFiles is used; a negative value means no limit.
	MaxOpenFiles int
	// MaxUploads is the number of uploads, files open for writing, in
	// progress at once on the whole server. An open for writing past it
	// is refused. With it the memory of the server can be planned as
	// uploads times the cost of one. Zero means no limit.
	MaxUploads int
	// IdleTimeout closes a connection on which no SFTP request has been
	// served for this long. A request that is still being served, such
	// as the close that completes a large upload, is not idleness. If
	// zero, DefaultIdleTimeout is used; a negative value means
	// connections are never closed for being idle.
	IdleTimeout time.Duration
	// HandshakeTimeout is how long a connection may take to complete the
	// SSH handshake, authentication included. If zero,
	// DefaultHandshakeTimeout is used.
	HandshakeTimeout time.Duration

	// Observer is told what the server does, for metrics and traces.
	// See the otelsftp package.
	Observer Observer
	// S3Timeout bounds each call to S3 that carries no object data and is
	// answered at once: head, list, delete, and the start and the abort
	// of a multipart upload. All attempts of a call count. If zero,
	// DefaultS3Timeout is used; a negative value means no bound.
	S3Timeout time.Duration
	// S3StallTimeout fails a call to S3 when no byte has been sent or
	// received on its connection for this long. It is what ends a
	// transfer that has stalled, and it must be longer than S3 takes to
	// answer its slowest request in silence, which is the completion of a
	// large multipart upload or the copy of a large object. If zero,
	// DefaultS3StallTimeout is used; a negative value means no check. It
	// has no effect if ConfigureS3 sets an HTTP client.
	S3StallTimeout time.Duration
	// S3MaxAttempts is how often a call to S3 is attempted before it
	// fails. If zero, the SDK decides, which makes three attempts. What
	// is attempted again is what the SDK retries, and a call whose
	// answer was cut off in the middle.
	S3MaxAttempts int
	// S3MaxIdleConns is the number of idle connections to one host of
	// the storage service that are kept to be used again, over all SFTP
	// connections. Zero means no limit, which keeps at most as many as
	// were in use at once, each until it has been idle for a minute and
	// a half.
	//
	// A limit keeps down the connections the storage service has from
	// the gateway when little is going on. One that is lower than the
	// requests to the storage service at once costs more than it saves:
	// connections are then closed and opened again all the time. It has
	// no effect if ConfigureS3 sets an HTTP client.
	S3MaxIdleConns int
	// ConfigureS3Transport changes the transport of the HTTP client that
	// the S3 clients of all connections share, once, before it is first
	// used: the certificate authorities the storage service is trusted
	// by, a proxy, a dialer. It gets the transport with the defaults of
	// the SDK. Afterwards the Server sets what it needs itself: HTTP/1.1
	// only, the idle connections S3MaxIdleConns says, no limit on the
	// connections in use, and the stall timeout around the dialer.
	//
	// A TLS dialer set here (DialTLSContext) makes the handshake itself,
	// and must not offer HTTP/2 in it: the transport speaks HTTP/1.1 on
	// whatever connection it is given.
	ConfigureS3Transport func(*http.Transport)
	// ConfigureS3 changes the options of the S3 client made for each
	// connection, after the Session has been applied to them. It is the
	// place for tracing and metrics of the S3 calls, retries, and an HTTP
	// client of one's own. It must not set credentials: they are the
	// user's.
	//
	// The S3 clients of all connections use one HTTP client together,
	// which speaks HTTP/1.1, so that connections to the storage service
	// are used again across SFTP connections. Its transport is changed
	// with ConfigureS3Transport, not here: the client cannot be built
	// on. An HTTP client set here takes its place, and should likewise
	// be one for all calls of this function: a new one for every call
	// would open connections for every SFTP connection and leave them
	// to its idle timeout.
	ConfigureS3 func(*s3.Options)

	// DisableHomeDirectoryCheck turns off the check of the home directory
	// after each login. The check costs one request to S3 per login and
	// only warns: when the home directory does not exist or cannot be
	// reached, it logs a warning and emits an EventHomeUnavailable. It
	// never refuses a login.
	DisableHomeDirectoryCheck bool

	// EventHook receives login and file operation events.
	// If nil, events are written to Logger.
	EventHook EventHook
	// Logger is used for diagnostics. If nil, slog.Default() is used.
	Logger *slog.Logger

	// KeyExchanges, Ciphers, MACs, HostKeyAlgorithms and
	// PublicKeyAuthAlgorithms are the algorithms offered to clients. Each
	// defaults, when empty, to what the SSH library supports and does not
	// list as insecure (ssh.SupportedAlgorithms). That leaves out a few
	// SHA-1 algorithms the library would offer by default; a deployment
	// with clients that need one can name it here (see
	// ssh.InsecureAlgorithms). Serve fails on a name the library does not
	// know.
	//
	// HostKeyAlgorithms is about the signatures of the server's host
	// keys: each key in HostKeys signs with those of its algorithms that
	// are in the list. PublicKeyAuthAlgorithms is about the signatures of
	// users' keys.
	KeyExchanges            []string
	Ciphers                 []string
	MACs                    []string
	HostKeyAlgorithms       []string
	PublicKeyAuthAlgorithms []string
	// DisableHostKeyUpdate stops the server from telling a client that
	// has logged in of all its host keys, and from proving to it that it
	// holds them.
	//
	// An OpenSSH client learns that way the host keys it has not seen,
	// and forgets those the server no longer has (its UpdateHostKeys
	// option): a key that is added to HostKeys reaches the users of such
	// clients without anything for them to do. Other clients ignore what
	// they are told, as they do with an OpenSSH server, and the few that
	// an OpenSSH server knows to break on it are not told. Certificates
	// in HostKeys are not named.
	DisableHostKeyUpdate bool
	// MaxAuthTries is the number of authentication attempts allowed on
	// one connection. If zero, the default of the SSH library is used,
	// which is 6, with a separate allowance for public keys that are
	// offered and refused.
	MaxAuthTries int
	// MaxSessions is the number of session channels, and so of SFTP
	// sessions, one connection may have open at once. If zero,
	// DefaultMaxSessions is used.
	MaxSessions int

	// PartSize decides the size of each part of a multipart upload. If
	// nil, every part has DefaultPartSize bytes, which limits a file to
	// about 78 GiB. See PartSizer, SteppedPartSize and MaxUploadSize.
	PartSize PartSizer
	// UploadConcurrency is the number of parts of one file uploaded in
	// parallel. If zero, DefaultUploadConcurrency is used.
	UploadConcurrency int
	// ReorderBufferSize is the amount of out-of-order data, in bytes, held
	// in memory per file being uploaded. If zero, DefaultReorderBufferSize
	// is used.
	ReorderBufferSize int
	// UploadSpoolDir, if set, is a directory in which the parts of
	// uploads are kept in files, in place of memory. An upload then holds
	// a few megabytes of memory, where it holds its parts otherwise: one
	// that is being filled and those that are being sent. The directory
	// needs room for those parts of all uploads at once, and costs
	// processor time.
	//
	// The files are encrypted and authenticated with a key that is made
	// for each part and kept in memory only, so that nothing readable is
	// written, and nothing can be read back after the part was sent or
	// the process has ended. A file that was changed fails its upload.
	// The files have no names where the system allows it, and are gone
	// when the process ends. A file of less than 1 MiB is not written
	// to the directory, and neither is data that arrived out of order
	// (ReorderBufferSize).
	//
	// The directory should be on a disk. In a file system that is kept
	// in memory, such as tmpfs, the parts cost the memory they were to
	// save.
	//
	// Serve makes the directory if it is not there, for the user of the
	// process only (mode 0700). With a directory that is there and that
	// others than its owner can use, Serve fails: they could not read
	// the parts, but the directory is to be the gateway's own. That
	// rules out a shared directory such as /tmp itself; name one below
	// it.
	UploadSpoolDir string

	// MaxRenameSize is the size in bytes of the largest file that can be
	// renamed. If zero, DefaultMaxRenameSize is used: 5 GiB, which is
	// what the storage service copies in one call.
	//
	// A rename is a copy on the storage service followed by a delete. A
	// file larger than 5 GiB is copied in parts, which takes time in
	// proportion to its size, at a speed that is the storage service's:
	// the client waits for the answer that long. So how large a file may
	// be is for the deployment to say. While such a copy runs it counts
	// as an open file of its connection.
	MaxRenameSize int64

	limits   connLimits
	shutdown shutdownState
	// s3HTTP is the HTTP client the S3 clients of all connections share.
	s3HTTP struct {
		once   sync.Once
		client aws.HTTPClient
	}
}

// testHookHomeChecked, if set by a test, is called when the check of a
// user's home directory has ended and its event, if any, has been emitted.
var testHookHomeChecked func(user string)

// homeCheckTimeout bounds the check of the home directory after a login.
const homeCheckTimeout = 30 * time.Second

// DefaultMaxSessions is the number of session channels one connection may
// have open at once. It is what OpenSSH allows by default.
const DefaultMaxSessions = 10

// algorithms returns the SSH algorithms to offer: for each kind what the
// Server names, or else what the SSH library supports and does not list as
// insecure. It fails on a name the library does not know, which the
// library itself would drop without a word.
func (s *Server) algorithms() (ssh.Algorithms, error) {
	secure, insecure := ssh.SupportedAlgorithms(), ssh.InsecureAlgorithms()
	// An alias of curve25519-sha256 that the library knows and adds by
	// itself, but lists nowhere.
	secure.KeyExchanges = append(secure.KeyExchanges, "curve25519-sha256@libssh.org")
	choose := func(kind string, chosen, secure, insecure []string) ([]string, error) {
		if len(chosen) == 0 {
			return secure, nil
		}
		for _, name := range chosen {
			if !slices.Contains(secure, name) && !slices.Contains(insecure, name) {
				return nil, fmt.Errorf("sssftp: unknown %s algorithm %q", kind, name)
			}
		}
		return chosen, nil
	}
	var a ssh.Algorithms
	var err error
	if a.KeyExchanges, err = choose("key exchange", s.KeyExchanges, secure.KeyExchanges, insecure.KeyExchanges); err != nil {
		return a, err
	}
	if a.Ciphers, err = choose("cipher", s.Ciphers, secure.Ciphers, insecure.Ciphers); err != nil {
		return a, err
	}
	if a.MACs, err = choose("MAC", s.MACs, secure.MACs, insecure.MACs); err != nil {
		return a, err
	}
	if a.HostKeys, err = choose("host key", s.HostKeyAlgorithms, secure.HostKeys, insecure.HostKeys); err != nil {
		return a, err
	}
	if a.PublicKeyAuths, err = choose("public key authentication", s.PublicKeyAuthAlgorithms, secure.PublicKeyAuths, insecure.PublicKeyAuths); err != nil {
		return a, err
	}
	return a, nil
}

// splitCertType splits the name of a key type into the format of the key
// and, for a certificate, the suffix that its type and the host key
// algorithms it is offered with end in: "-cert-v01@openssh.com" for most,
// "-cert-v01@golang.org" for ML-DSA, and "-cert" alone for the composite of
// ML-DSA and Ed25519. The suffix is empty for a plain key.
func splitCertType(keyType string) (format, suffix string) {
	if i := strings.Index(keyType, "-cert-v01@"); i >= 0 {
		return keyType[:i], keyType[i:]
	}
	if format, ok := strings.CutSuffix(keyType, "-cert"); ok {
		return format, "-cert"
	}
	return keyType, ""
}

// restrictHostKey returns key limited to the host key algorithms in
// allowed. The library would offer every algorithm a key can sign with,
// which for an RSA key includes ssh-rsa, a SHA-1 signature.
//
// A host key algorithm names a signature and whether the key is presented
// as a certificate: a certificate that signs with ssh-ed25519 is offered as
// ssh-ed25519-cert-v01@openssh.com. The signer is restricted by signature,
// and allowed is matched by what the signature is offered as.
func restrictHostKey(key ssh.Signer, allowed []string) (ssh.Signer, error) {
	keyType := key.PublicKey().Type()
	format, certSuffix := splitCertType(keyType)
	offeredAs := func(signature string) string { return signature + certSuffix }
	noneAllowed := fmt.Errorf("sssftp: the host key of type %s has no allowed signature algorithm", keyType)

	signer, ok := key.(ssh.AlgorithmSigner)
	if !ok {
		// A signer that cannot choose signs with the one algorithm of its
		// key type.
		if !slices.Contains(allowed, keyType) {
			return nil, noneAllowed
		}
		return key, nil
	}
	// The signatures the key can make: what it says, or else what its
	// format allows.
	var signatures []string
	if multi, ok := key.(ssh.MultiAlgorithmSigner); ok {
		signatures = multi.Algorithms()
	} else {
		signatures = []string{format}
		if format == ssh.KeyAlgoRSA {
			signatures = []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSA}
		}
	}
	chosen := slices.DeleteFunc(slices.Clone(signatures), func(signature string) bool {
		return !slices.Contains(allowed, offeredAs(signature))
	})
	if len(chosen) == 0 {
		return nil, noneAllowed
	}
	if _, isMulti := key.(ssh.MultiAlgorithmSigner); isMulti && len(chosen) == len(signatures) {
		return key, nil
	}
	return ssh.NewSignerWithAlgorithms(signer, chosen)
}

// errAuthLimited refuses an authentication attempt because of the
// AuthLimiter. It is not a failure to report back to the limiter.
var errAuthLimited = errors.New("too many failed authentication attempts")

// sessionKey is the key of the Session in ssh.Permissions.ExtraData.
type sessionKey struct{}

func (s *Server) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Server) s3Settings() s3Settings {
	st := s3Settings{
		timeout:      s.S3Timeout,
		stallTimeout: s.S3StallTimeout,
		maxAttempts:  s.S3MaxAttempts,
		configure:    s.ConfigureS3,
	}
	if st.timeout == 0 {
		st.timeout = DefaultS3Timeout
	}
	if st.stallTimeout == 0 {
		st.stallTimeout = DefaultS3StallTimeout
	}
	// One HTTP client for the S3 clients of all connections, made with
	// the settings as they are when the first connection logs in.
	s.s3HTTP.once.Do(func() {
		s.s3HTTP.client = newSharedHTTPClient(st.stallTimeout, s.S3MaxIdleConns, s.ConfigureS3Transport)
	})
	st.httpClient = s.s3HTTP.client
	return st
}

// s3SettingsKey is the key under which a context carries the S3 settings
// of the Server that calls an authenticator with it.
type s3SettingsKey struct{}

// withS3Settings returns ctx with the S3 settings of the Server in it, for
// VerifyByListBuckets. They are made when they are asked for: the HTTP
// client of the Server is made at the first login.
func (s *Server) withS3Settings(ctx context.Context) context.Context {
	return context.WithValue(ctx, s3SettingsKey{}, s.s3Settings)
}

func (s *Server) observer() Observer {
	if s.Observer != nil {
		return s.Observer
	}
	return noopObserver{}
}

func (s *Server) eventHook() EventHook {
	if s.EventHook != nil {
		return s.EventHook
	}
	return logEventHook{logger: s.logger()}
}

func (s *Server) uploadConfig() uploadConfig {
	sizer := s.PartSize
	if sizer == nil {
		sizer = FixedPartSize(DefaultPartSize)
	}
	cfg := uploadConfig{
		// A size S3 would refuse fails the upload here, at the part it
		// is for, and not when S3 is asked to complete the upload.
		partSizer: func(partNumber int) (int, error) {
			size := sizer(partNumber)
			if err := checkPartSize(size); err != nil {
				return 0, fmt.Errorf("part %d: %w: %w", partNumber, err, sftp.ErrSSHFxFailure)
			}
			return size, nil
		},
		concurrency:    s.UploadConcurrency,
		reorderLimit:   s.ReorderBufferSize,
		spoolDir:       s.UploadSpoolDir,
		spoolThreshold: spoolThreshold,
	}
	if cfg.concurrency <= 0 {
		cfg.concurrency = DefaultUploadConcurrency
	}
	if cfg.reorderLimit <= 0 {
		cfg.reorderLimit = DefaultReorderBufferSize
	}
	return cfg
}

// sshConfig returns the configuration of the SSH server, and the host
// keys in it: each as it signs for clients, with the algorithms that are
// allowed.
func (s *Server) sshConfig(ctx context.Context) (*ssh.ServerConfig, []ssh.Signer, error) {
	if len(s.HostKeys) == 0 {
		return nil, nil, errors.New("sssftp: no host key")
	}
	if s.PublicKeyAuthenticator == nil && s.PasswordAuthenticator == nil {
		return nil, nil, errors.New("sssftp: no authenticator")
	}
	algorithms, err := s.algorithms()
	if err != nil {
		return nil, nil, err
	}
	cfg := &ssh.ServerConfig{
		KeyExchanges:            algorithms.KeyExchanges,
		Ciphers:                 algorithms.Ciphers,
		MACs:                    algorithms.MACs,
		PublicKeyAuthAlgorithms: algorithms.PublicKeyAuths,
		MaxAuthTries:            s.MaxAuthTries,
		// No software version: it would tell an attacker what to look up.
		ServerVersion: "SSH-2.0-sssftp",
	}
	hostKeys := make([]ssh.Signer, 0, len(s.HostKeys))
	for i, key := range s.HostKeys {
		// The SSH library would keep the last of them without a word,
		// and the others would never be shown to a client.
		keyType := key.PublicKey().Type()
		if slices.ContainsFunc(s.HostKeys[:i], func(other ssh.Signer) bool { return other.PublicKey().Type() == keyType }) {
			return nil, nil, fmt.Errorf("sssftp: more than one host key of type %s", keyType)
		}
		key, err := restrictHostKey(key, algorithms.HostKeys)
		if err != nil {
			return nil, nil, err
		}
		cfg.AddHostKey(key)
		hostKeys = append(hostKeys, key)
	}
	// An authenticator that calls the storage service does it as the
	// sessions do.
	authCtx := s.withS3Settings(ctx)
	if auth := s.PublicKeyAuthenticator; auth != nil {
		cfg.PublicKeyCallback = func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			user, err := auth.LookupUser(authCtx, &AuthRequest{User: conn.User(), RemoteAddr: conn.RemoteAddr()})
			if err != nil {
				return nil, err
			}
			if user == nil || user.Session == nil {
				return nil, ErrAuthFailed
			}
			offered := key.Marshal()
			for _, k := range user.PublicKeys {
				if bytes.Equal(k.Marshal(), offered) {
					return &ssh.Permissions{ExtraData: map[any]any{sessionKey{}: user.Session}}, nil
				}
			}
			return nil, ErrAuthFailed
		}
	}
	if auth := s.PasswordAuthenticator; auth != nil {
		cfg.PasswordCallback = func(conn ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			req := &AuthRequest{User: conn.User(), RemoteAddr: conn.RemoteAddr()}
			// Each password attempt may cost a call to the storage
			// service, so the limit is asked again for each.
			if s.AuthLimiter != nil && !s.AuthLimiter.Allow(ctx, req) {
				return nil, errAuthLimited
			}
			sess, err := auth.AuthenticatePassword(authCtx, req, string(password))
			if err != nil {
				return nil, err
			}
			if sess == nil {
				return nil, ErrAuthFailed
			}
			return &ssh.Permissions{ExtraData: map[any]any{sessionKey{}: sess}}, nil
		}
	}
	return cfg, hostKeys, nil
}

// Serve accepts connections on l until ctx is canceled, Shutdown is
// called, or l fails.
//
// When ctx is canceled, Serve closes l and all connections at once, which
// aborts uploads in progress, waits for the connections to end, and returns
// nil. To let transfers finish, call Shutdown instead: Serve then returns
// ErrServerClosed once every connection has ended.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	// Each connection gets a configuration of its own; this one is made
	// to report a misconfigured Server before listening.
	if _, _, err := s.sshConfig(ctx); err != nil {
		return err
	}
	if s.UploadSpoolDir != "" {
		if err := prepareSpoolDir(s.UploadSpoolDir); err != nil {
			return err
		}
	}
	removeListener, ok := s.shutdown.addListener(l)
	if !ok {
		l.Close()
		return ErrServerClosed
	}
	defer removeListener()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()

	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := l.Accept()
		if err != nil {
			if s.shutdown.isClosed() {
				// Shutdown closed l. The connections end on their own
				// time, which wg waits for.
				return ErrServerClosed
			}
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		wg.Go(func() { s.serveConn(ctx, conn) })
	}
}

func (s *Server) serveConn(ctx context.Context, nc net.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { nc.Close() })
	defer stop()

	// Nothing is asked of nc before the connection is counted, known to
	// Shutdown and under the handshake timeout: with a listener that
	// reads a PROXY protocol header, even RemoteAddr waits for the peer.
	if !s.limits.acquire(s.MaxConnections) {
		nc.Close()
		s.logger().WarnContext(ctx, "connection refused: too many connections",
			"remote_addr", nc.RemoteAddr().String(), "max_connections", s.MaxConnections)
		return
	}
	defer s.limits.release()
	observer := s.observer()
	defer observer.ConnectionOpened(ctx)()
	state := &connState{cancel: cancel, maxFiles: s.MaxOpenFiles}
	if state.maxFiles == 0 {
		state.maxFiles = DefaultMaxOpenFiles
	}
	if !s.shutdown.addConn(state) {
		// accepted as the server began to shut down
		nc.Close()
		return
	}
	defer s.shutdown.removeConn(state)

	// A connection that does not complete the handshake in time is
	// closed, so that it does not hold a slot of MaxConnections. The
	// limiter and the authenticators get the same deadline through their
	// context: a stalled one must not keep the connection either.
	handshakeTimeout := s.HandshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = DefaultHandshakeTimeout
	}
	handshakeCtx, cancelHandshake := context.WithTimeout(ctx, handshakeTimeout)
	defer cancelHandshake()
	stopHandshakeTimeout := context.AfterFunc(handshakeCtx, func() { nc.Close() })
	defer stopHandshakeTimeout()

	logger := s.logger().With("remote_addr", nc.RemoteAddr().String())
	// The address is asked for here and not where the connection was
	// counted, for the reason given there. Until it is known, a
	// connection holds a slot of MaxConnections only.
	if counted, ok := addrCounted(nc.RemoteAddr()); ok && s.MaxConnectionsPerAddress > 0 {
		if !s.limits.acquireAddr(counted, s.MaxConnectionsPerAddress) {
			logger.WarnContext(ctx, "connection refused: too many connections from the address",
				"counted_as", counted.String(), "max_connections_per_address", s.MaxConnectionsPerAddress)
			nc.Close()
			return
		}
		defer s.limits.releaseAddr(counted)
	}
	limiter := s.AuthLimiter
	if limiter != nil && !limiter.Allow(handshakeCtx, &AuthRequest{RemoteAddr: nc.RemoteAddr()}) {
		logger.InfoContext(ctx, "connection refused by the authentication limit")
		nc.Close()
		return
	}
	// record tells the observer and the limiter an outcome. The limiter
	// gets a deadline of its own: the handshake's may have passed when a
	// failure is recorded.
	record := func(user, method string, success bool) {
		observer.Login(ctx, method, success)
		if limiter == nil {
			return
		}
		recordCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
		defer cancel()
		limiter.Record(recordCtx, &AuthRequest{User: user, RemoteAddr: nc.RemoteAddr()}, success)
	}

	// emitLogin emits an event about a login, or about one that failed.
	hook := s.eventHook()
	emitLogin := func(ev *Event) {
		ev.Time = time.Now()
		ev.RemoteAddr = nc.RemoteAddr()
		hook.HandleEvent(context.WithoutCancel(ctx), ev)
	}

	// What authentication on this connection came to, for the limiter.
	// The callback is called by the handshake below, on this goroutine's
	// behalf, before NewServerConn returns.
	var user, loginMethod string
	var publicKeyTried bool
	cfg, hostKeys, err := s.sshConfig(handshakeCtx)
	if err != nil {
		logger.ErrorContext(ctx, "invalid server configuration", "error", err)
		return
	}
	connCfg := *cfg
	if lookup := cfg.PublicKeyCallback; lookup != nil {
		// Not every failure reaches AuthLogCallback: the handshake ends at
		// once on a signature that does not verify. So note the attempt
		// here, where every offered key passes.
		connCfg.PublicKeyCallback = func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			publicKeyTried = true
			user = meta.User()
			return lookup(meta, key)
		}
	}
	connCfg.AuthLogCallback = func(meta ssh.ConnMetadata, method string, err error) {
		user = meta.User()
		if err == nil {
			loginMethod = method
		}
		if err == nil || method == "none" || errors.Is(err, errAuthLimited) {
			return
		}
		// Every attempt, for diagnosis. What counts as a failed login is
		// an event, below and after the handshake.
		logger.DebugContext(ctx, "authentication attempt failed", "user", meta.User(), "method", method)
		if method == "password" {
			record(meta.User(), "password", false)
			emitLogin(&Event{Type: EventLoginFailed, User: meta.User(), Method: "password", Err: ErrAuthFailed})
		}
	}
	conn, chans, reqs, err := ssh.NewServerConn(nc, &connCfg)
	// Stopped before the handshake context is canceled, which would
	// otherwise close the connection that has just logged in.
	if !stopHandshakeTimeout() && err == nil {
		// the timeout fired as the handshake completed
		conn.Close()
		return
	}
	if err != nil {
		logger.DebugContext(ctx, "ssh handshake failed", "error", err)
		// A client may offer several keys before the right one, so
		// public key attempts count as one failure, and only when the
		// connection ends without a login.
		if publicKeyTried {
			record(user, "publickey", false)
			emitLogin(&Event{Type: EventLoginFailed, User: user, Method: "publickey", Err: ErrAuthFailed})
		}
		return
	}
	defer conn.Close()
	record(conn.User(), loginMethod, true)
	if !state.setLoggedIn() {
		// the server began to shut down during the handshake
		return
	}
	sess, ok := conn.Permissions.ExtraData[sessionKey{}].(*Session)
	if !ok {
		logger.ErrorContext(ctx, "no session after authentication")
		return
	}
	user = sess.User
	if user == "" {
		user = conn.User()
	}
	// The algorithm of the host key the client was shown, which tells
	// an operator who serves two host keys who still uses the old one.
	var hostKeyAlgorithm string
	if meta, ok := conn.Conn.(ssh.AlgorithmsConnMetadata); ok {
		hostKeyAlgorithm = meta.Algorithms().HostKey
	}
	// refuse tells of a login that authenticated and is closed for a limit.
	refuse := func(err error) {
		emitLogin(&Event{
			Type: EventLoginRefused, User: user, Tenant: sess.Tenant, Method: loginMethod,
			ClientVersion: string(conn.ClientVersion()), HostKeyAlgorithm: hostKeyAlgorithm, Err: err,
		})
	}
	if !s.limits.acquireUser(user, s.MaxConnectionsPerUser) {
		logger.DebugContext(ctx, "connection refused: too many connections of the user",
			"user", user, "max_connections_per_user", s.MaxConnectionsPerUser)
		refuse(fmt.Errorf("too many connections of the user (%d): %w", s.MaxConnectionsPerUser, ErrLimitExceeded))
		return
	}
	defer s.limits.releaseUser(user)
	// The limits of the tenant, as this session has them.
	tenant := newTenantUse(&s.limits.tenants, sess)
	releaseTenantConn, ok := tenant.acquireConn()
	if !ok {
		logger.DebugContext(ctx, "connection refused: too many connections of the tenant",
			"user", user, "tenant", sess.Tenant, "max_connections", sess.TenantLimits.MaxConnections)
		refuse(fmt.Errorf("too many connections of the tenant (%d): %w", sess.TenantLimits.MaxConnections, ErrLimitExceeded))
		return
	}
	defer releaseTenantConn()
	state.setTenant(tenant)
	emit := func(ev *Event) {
		ev.Time = time.Now()
		ev.User = user
		ev.Tenant = sess.Tenant
		ev.RemoteAddr = conn.RemoteAddr()
		// what the storage service said, which the client was not told
		ev.Err = withCause(ev.Err)
		// The connection context may already be canceled when the last
		// events of a connection are emitted.
		hook.HandleEvent(context.WithoutCancel(ctx), ev)
	}
	emit(&Event{
		Type: EventLogin, ClientVersion: string(conn.ClientVersion()),
		HostKeyAlgorithm: hostKeyAlgorithm, Method: loginMethod,
	})
	defer emit(&Event{Type: EventLogout})

	// connGoneCtx is done when the connection has ended, which ctx is not
	// until the sessions have ended too, and when ctx is done, as by a
	// Shutdown that has stopped waiting.
	connGoneCtx, connGone := context.WithCancel(ctx)
	defer connGone()
	// What slows the connection down: the rates of its tenant. A tenant without rates has a group too, since a later
	// login can bring some.
	var slow *throttle
	if sess.Tenant != "" {
		rates, leave := s.limits.tenantRates.join(sess.Tenant, sess.TenantLimits.UploadBytesPerSecond, sess.TenantLimits.DownloadBytesPerSecond, int64(sess.TenantLimits.OperationsPerSecond))
		defer leave()
		slow = &throttle{groups: []*rateGroup{rates}, done: connGoneCtx.Done()}
	}
	st := s.s3Settings()
	s3Client := newS3Client(sess, st)
	h := &handler{
		ctx:           ctx,
		connGone:      connGoneCtx,
		client:        withQuickTimeout(s3Client, st.timeout),
		resolver:      pathStyleResolver{},
		uploadCfg:     s.uploadConfig(),
		maxRenameSize: s.MaxRenameSize,
		emit:          emit,
		logger:        logger.With("user", user),
		home:          cleanPath(sess.HomeDirectory),
		conn:          state,
		throttle:      slow,
		acquireUpload: func() (release func(), err error) {
			if !s.limits.acquireUpload(s.MaxUploads) {
				return nil, errTooManyUploads
			}
			releaseTenant, err := tenant.acquireUpload()
			if err != nil {
				s.limits.releaseUpload()
				return nil, err
			}
			return func() {
				releaseTenant()
				s.limits.releaseUpload()
			}, nil
		},
		observer: observer,
		user:     user,
		tenant:   sess.Tenant,
	}
	if !s.DisableHomeDirectoryCheck {
		// In the background: the login is not held up, and not refused.
		homeChecked := make(chan struct{})
		// When the connection ends, the check is not waited out: its
		// request to S3 is canceled first, so that a slow answer does not
		// hold the connection's slots.
		defer func() {
			cancel()
			<-homeChecked
		}()
		go func() {
			defer close(homeChecked)
			checkCtx, cancel := context.WithTimeout(ctx, homeCheckTimeout)
			defer cancel()
			if err := h.checkHome(checkCtx); err != nil && ctx.Err() == nil {
				logger.WarnContext(ctx, "the home directory is not available", "user", user, "home", h.home, "error", withCause(err))
				emit(&Event{Type: EventHomeUnavailable, Path: h.home, Err: err})
			}
			if testHookHomeChecked != nil {
				testHookHomeChecked(user)
			}
		}()
	}
	if timeout := s.idleTimeout(); timeout > 0 {
		h.act = newActivity()
		go closeWhenIdle(ctx, logger.With("user", user), nc, h.act, timeout)
	}

	if s.DisableHostKeyUpdate {
		go ssh.DiscardRequests(reqs)
	} else {
		go serveHostKeyUpdate(ctx, logger.With("user", user), conn, reqs, plainHostKeys(hostKeys), hostKeyAlgorithm)
	}
	maxSessions := s.MaxSessions
	if maxSessions <= 0 {
		maxSessions = DefaultMaxSessions
	}
	// A slot per session channel that is open: each can hold open files,
	// and with them memory.
	sessions := make(chan struct{}, maxSessions)
	var wg sync.WaitGroup
	defer wg.Wait()
	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			newChan.Reject(ssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		select {
		case sessions <- struct{}{}:
		default:
			newChan.Reject(ssh.ResourceShortage, "too many sessions on this connection")
			continue
		}
		ch, chReqs, err := newChan.Accept()
		if err != nil {
			<-sessions
			logger.DebugContext(ctx, "failed to accept channel", "error", err)
			continue
		}
		wg.Go(func() {
			defer func() { <-sessions }()
			s.serveSession(ctx, logger, ch, chReqs, h)
		})
	}
	// The client is gone. The sessions are waited for, and they end when
	// their requests have been served: a request that only the client
	// had an interest in is told to stop.
	connGone()
}

// idleTimeout is the idle timeout in effect: zero if there is none.
func (s *Server) idleTimeout() time.Duration {
	switch {
	case s.IdleTimeout == 0:
		return DefaultIdleTimeout
	case s.IdleTimeout < 0:
		return 0
	}
	return s.IdleTimeout
}

// closeWhenIdle closes nc once nothing has been served on it for timeout.
// It returns when ctx, the context of the connection, is done.
func closeWhenIdle(ctx context.Context, logger *slog.Logger, nc net.Conn, act *activity, timeout time.Duration) {
	// Checked a few times per timeout, so a connection is closed at most
	// a quarter of the timeout late.
	ticker := time.NewTicker(max(timeout/4, time.Millisecond))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if act.idleFor() >= timeout {
				logger.InfoContext(ctx, "closing an idle connection", "idle_timeout", timeout.String())
				nc.Close()
				return
			}
		}
	}
}

// serveSession serves one session channel. Only the sftp subsystem is allowed.
func (s *Server) serveSession(ctx context.Context, logger *slog.Logger, ch ssh.Channel, reqs <-chan *ssh.Request, h *handler) {
	defer ch.Close()
	for req := range reqs {
		if req.Type != "subsystem" || !isSFTPSubsystem(req.Payload) {
			if req.WantReply {
				req.Reply(false, nil)
			}
			continue
		}
		if req.WantReply {
			req.Reply(true, nil)
		}
		go ssh.DiscardRequests(reqs)
		srv := sftp.NewRequestServer(notifyingChannel{ch, h.conn}, h.handlers(), sftp.WithStartDirectory(h.home))
		status := uint32(0)
		if err := srv.Serve(); err != nil && !errors.Is(err, io.EOF) {
			logger.DebugContext(ctx, "sftp session ended", "error", err)
			status = 1
		}
		// Clients that run ssh as a subprocess take a session that ends
		// without an exit status as a failure: scp then exits with 1 after
		// a transfer that succeeded.
		ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
		srv.Close()
		return
	}
}

// notifyingChannel tells the connection's state of each write to the
// client. See connState.wrote.
type notifyingChannel struct {
	ssh.Channel
	state *connState
}

func (c notifyingChannel) Write(p []byte) (int, error) {
	n, err := c.Channel.Write(p)
	c.state.wrote()
	return n, err
}

func isSFTPSubsystem(payload []byte) bool {
	var msg struct{ Name string }
	if err := ssh.Unmarshal(payload, &msg); err != nil {
		return false
	}
	return msg.Name == "sftp"
}

// ListenAndServe listens on the TCP address addr and calls Serve.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("sssftp: %w", err)
	}
	return s.Serve(ctx, l)
}
