package sssftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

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
	HostKeys []ssh.Signer

	// PublicKeyAuthenticator enables public key authentication when set.
	PublicKeyAuthenticator PublicKeyAuthenticator
	// PasswordAuthenticator enables password authentication when set.
	PasswordAuthenticator PasswordAuthenticator

	// EventHook receives login and file operation events.
	// If nil, events are written to Logger.
	EventHook EventHook
	// Logger is used for diagnostics. If nil, slog.Default() is used.
	Logger *slog.Logger

	// UploadConcurrency is the number of parts of one file uploaded in
	// parallel. If zero, DefaultUploadConcurrency is used.
	UploadConcurrency int
	// ReorderBufferSize is the amount of out-of-order data, in bytes, held
	// in memory per file being uploaded. If zero, DefaultReorderBufferSize
	// is used.
	ReorderBufferSize int
}

// sessionKey is the key of the Session in ssh.Permissions.ExtraData.
type sessionKey struct{}

func (s *Server) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Server) eventHook() EventHook {
	if s.EventHook != nil {
		return s.EventHook
	}
	return logEventHook{logger: s.logger()}
}

func (s *Server) uploadConfig() uploadConfig {
	cfg := uploadConfig{
		partSize:     DefaultPartSize,
		concurrency:  s.UploadConcurrency,
		reorderLimit: s.ReorderBufferSize,
	}
	if cfg.concurrency <= 0 {
		cfg.concurrency = DefaultUploadConcurrency
	}
	if cfg.reorderLimit <= 0 {
		cfg.reorderLimit = DefaultReorderBufferSize
	}
	return cfg
}

func (s *Server) sshConfig(ctx context.Context) (*ssh.ServerConfig, error) {
	if len(s.HostKeys) == 0 {
		return nil, errors.New("sssftp: no host key")
	}
	if s.PublicKeyAuthenticator == nil && s.PasswordAuthenticator == nil {
		return nil, errors.New("sssftp: no authenticator")
	}
	cfg := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-sssftp",
		AuthLogCallback: func(conn ssh.ConnMetadata, method string, err error) {
			if err != nil && method != "none" {
				s.logger().InfoContext(ctx, "authentication attempt failed",
					"user", conn.User(), "remote_addr", conn.RemoteAddr().String(), "method", method)
			}
		},
	}
	for _, key := range s.HostKeys {
		cfg.AddHostKey(key)
	}
	if auth := s.PublicKeyAuthenticator; auth != nil {
		cfg.PublicKeyCallback = func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			user, err := auth.LookupUser(ctx, &AuthRequest{User: conn.User(), RemoteAddr: conn.RemoteAddr()})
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
			sess, err := auth.AuthenticatePassword(ctx, &AuthRequest{User: conn.User(), RemoteAddr: conn.RemoteAddr()}, string(password))
			if err != nil {
				return nil, err
			}
			if sess == nil {
				return nil, ErrAuthFailed
			}
			return &ssh.Permissions{ExtraData: map[any]any{sessionKey{}: sess}}, nil
		}
	}
	return cfg, nil
}

// Serve accepts connections on l until ctx is canceled or l fails.
// When ctx is canceled, Serve closes l and all connections, waits for them
// to finish, and returns nil.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	cfg, err := s.sshConfig(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()

	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		wg.Go(func() { s.serveConn(ctx, conn, cfg) })
	}
}

func (s *Server) serveConn(ctx context.Context, nc net.Conn, cfg *ssh.ServerConfig) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { nc.Close() })
	defer stop()

	logger := s.logger().With("remote_addr", nc.RemoteAddr().String())
	conn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		logger.DebugContext(ctx, "ssh handshake failed", "error", err)
		return
	}
	defer conn.Close()
	sess, ok := conn.Permissions.ExtraData[sessionKey{}].(*Session)
	if !ok {
		logger.ErrorContext(ctx, "no session after authentication")
		return
	}
	user := sess.User
	if user == "" {
		user = conn.User()
	}
	hook := s.eventHook()
	emit := func(ev *Event) {
		ev.Time = time.Now()
		ev.User = user
		ev.RemoteAddr = conn.RemoteAddr()
		// The connection context may already be canceled when the last
		// events of a connection are emitted.
		hook.HandleEvent(context.WithoutCancel(ctx), ev)
	}
	emit(&Event{Type: EventLogin, ClientVersion: string(conn.ClientVersion())})
	defer emit(&Event{Type: EventLogout})

	h := &handler{
		ctx:       ctx,
		client:    newS3Client(sess),
		resolver:  pathStyleResolver{},
		uploadCfg: s.uploadConfig(),
		emit:      emit,
		logger:    logger.With("user", user),
	}
	home := cleanPath(sess.HomeDirectory)

	go ssh.DiscardRequests(reqs)
	var wg sync.WaitGroup
	defer wg.Wait()
	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			newChan.Reject(ssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		ch, chReqs, err := newChan.Accept()
		if err != nil {
			logger.DebugContext(ctx, "failed to accept channel", "error", err)
			continue
		}
		wg.Go(func() { s.serveSession(ctx, logger, ch, chReqs, h, home) })
	}
}

// serveSession serves one session channel. Only the sftp subsystem is allowed.
func (s *Server) serveSession(ctx context.Context, logger *slog.Logger, ch ssh.Channel, reqs <-chan *ssh.Request, h *handler, home string) {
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
		srv := sftp.NewRequestServer(ch, h.handlers(), sftp.WithStartDirectory(home))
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
