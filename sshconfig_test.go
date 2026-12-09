package sssftp_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fujiwara/sssftp"
	"golang.org/x/crypto/ssh"
)

// countingAuthenticator is a PasswordAuthenticator that accepts one
// password and counts how often it is asked.
type countingAuthenticator struct {
	password string
	mu       sync.Mutex
	asked    int
}

func (a *countingAuthenticator) AuthenticatePassword(_ context.Context, req *sssftp.AuthRequest, password string) (*sssftp.Session, error) {
	a.mu.Lock()
	a.asked++
	a.mu.Unlock()
	if password != a.password {
		return nil, sssftp.ErrAuthFailed
	}
	return &sssftp.Session{User: req.User}, nil
}

func (a *countingAuthenticator) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.asked
}

// bareServer is a server that needs no storage service: logging in and
// opening sessions do not reach S3.
type bareServer struct {
	addr     string
	hostKey  ssh.PublicKey
	password *countingAuthenticator
	rsaKey   ssh.Signer // a key of the user "alice"
}

func startBareServer(t *testing.T, configure func(*sssftp.Server)) *bareServer {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	users, err := sssftp.NewStaticAuthenticator([]sssftp.StaticUser{{
		Name:           "alice",
		AuthorizedKeys: []string{string(ssh.MarshalAuthorizedKey(rsaKey.PublicKey()))},
	}})
	if err != nil {
		t.Fatal(err)
	}
	host := newSigner(t)
	b := &bareServer{hostKey: host.PublicKey(), password: &countingAuthenticator{password: "right"}, rsaKey: rsaKey}
	srv := &sssftp.Server{
		HostKeys:               []ssh.Signer{host},
		PublicKeyAuthenticator: users,
		PasswordAuthenticator:  b.password,
	}
	if configure != nil {
		configure(srv)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b.addr = l.Addr().String()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, l) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return b
}

func (b *bareServer) dial(cfg *ssh.ClientConfig) (*ssh.Client, error) {
	cfg.HostKeyCallback = ssh.FixedHostKey(b.hostKey)
	cfg.Timeout = 10 * time.Second
	return ssh.Dial("tcp", b.addr, cfg)
}

func passwordConfig(password string) *ssh.ClientConfig {
	return &ssh.ClientConfig{User: "someone", Auth: []ssh.AuthMethod{ssh.Password(password)}}
}

// The server does not offer the SHA-1 algorithms the SSH library would
// offer by default, unless it is told to.
func TestAlgorithms(t *testing.T) {
	sha1Signer := func(t *testing.T, key ssh.Signer) ssh.Signer {
		t.Helper()
		signer, err := ssh.NewSignerWithAlgorithms(key.(ssh.AlgorithmSigner), []string{ssh.KeyAlgoRSA})
		if err != nil {
			t.Fatal(err)
		}
		return signer
	}
	for _, tc := range []struct {
		name string
		// client returns the configuration of a client that can only use
		// the old algorithm.
		client func(t *testing.T, b *bareServer) *ssh.ClientConfig
		// allow makes the server offer it.
		allow func(*sssftp.Server)
	}{
		{
			name: "key exchange diffie-hellman-group14-sha1",
			client: func(*testing.T, *bareServer) *ssh.ClientConfig {
				cfg := passwordConfig("right")
				cfg.KeyExchanges = []string{ssh.InsecureKeyExchangeDH14SHA1}
				return cfg
			},
			allow: func(srv *sssftp.Server) {
				srv.KeyExchanges = append(ssh.SupportedAlgorithms().KeyExchanges, ssh.InsecureKeyExchangeDH14SHA1)
			},
		},
		{
			name: "MAC hmac-sha1-96",
			client: func(*testing.T, *bareServer) *ssh.ClientConfig {
				cfg := passwordConfig("right")
				// a cipher that needs a MAC
				cfg.Ciphers = []string{ssh.CipherAES128CTR}
				cfg.MACs = []string{ssh.InsecureHMACSHA196}
				return cfg
			},
			allow: func(srv *sssftp.Server) {
				srv.MACs = append(ssh.SupportedAlgorithms().MACs, ssh.InsecureHMACSHA196)
			},
		},
		{
			name: "public key signature ssh-rsa",
			client: func(t *testing.T, b *bareServer) *ssh.ClientConfig {
				return &ssh.ClientConfig{User: "alice", Auth: []ssh.AuthMethod{ssh.PublicKeys(sha1Signer(t, b.rsaKey))}}
			},
			allow: func(srv *sssftp.Server) {
				srv.PublicKeyAuthAlgorithms = append(ssh.SupportedAlgorithms().PublicKeyAuths, ssh.KeyAlgoRSA)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := startBareServer(t, nil)
			if conn, err := b.dial(tc.client(t, b)); err == nil {
				conn.Close()
				t.Error("a client limited to the old algorithm connected to a server with the default algorithms")
			}
			b = startBareServer(t, tc.allow)
			conn, err := b.dial(tc.client(t, b))
			if err != nil {
				t.Fatalf("a client limited to the old algorithm could not connect to a server that allows it: %v", err)
			}
			conn.Close()
		})
	}

	t.Run("the alias of curve25519-sha256", func(t *testing.T) {
		b := startBareServer(t, func(srv *sssftp.Server) {
			srv.KeyExchanges = []string{"curve25519-sha256@libssh.org"}
		})
		cfg := passwordConfig("right")
		cfg.KeyExchanges = []string{"curve25519-sha256@libssh.org"}
		conn, err := b.dial(cfg)
		if err != nil {
			t.Fatalf("a server and a client that name only the alias: %v", err)
		}
		conn.Close()
	})

	t.Run("a modern client", func(t *testing.T) {
		b := startBareServer(t, nil)
		conn, err := b.dial(passwordConfig("right"))
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		// An RSA key works with the SHA-2 signatures clients use today.
		conn, err = b.dial(&ssh.ClientConfig{User: "alice", Auth: []ssh.AuthMethod{ssh.PublicKeys(b.rsaKey)}})
		if err != nil {
			t.Fatalf("login with an RSA key: %v", err)
		}
		conn.Close()
	})
}

// An RSA host key signs with SHA-2 only, unless the server is told to offer
// the SHA-1 signature too.
func TestRSAHostKeySignatures(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	// dial connects with a client that accepts only the given host key
	// algorithm.
	dial := func(t *testing.T, configure func(*sssftp.Server), algorithm string) error {
		b := startBareServer(t, func(srv *sssftp.Server) {
			srv.HostKeys = []ssh.Signer{hostKey}
			if configure != nil {
				configure(srv)
			}
		})
		conn, err := ssh.Dial("tcp", b.addr, &ssh.ClientConfig{
			User:              "someone",
			Auth:              []ssh.AuthMethod{ssh.Password("right")},
			HostKeyCallback:   ssh.FixedHostKey(hostKey.PublicKey()),
			HostKeyAlgorithms: []string{algorithm},
			Timeout:           10 * time.Second,
		})
		if err == nil {
			conn.Close()
		}
		return err
	}
	if err := dial(t, nil, ssh.KeyAlgoRSASHA256); err != nil {
		t.Errorf("a client that accepts rsa-sha2-256: %v", err)
	}
	if err := dial(t, nil, ssh.KeyAlgoRSASHA512); err != nil {
		t.Errorf("a client that accepts rsa-sha2-512: %v", err)
	}
	if err := dial(t, nil, ssh.KeyAlgoRSA); err == nil {
		t.Error("a client that accepts only ssh-rsa connected: the host key signed with SHA-1")
	}
	allowSHA1 := func(srv *sssftp.Server) {
		srv.HostKeyAlgorithms = append(ssh.SupportedAlgorithms().HostKeys, ssh.KeyAlgoRSA)
	}
	if err := dial(t, allowSHA1, ssh.KeyAlgoRSA); err != nil {
		t.Errorf("a client that accepts only ssh-rsa, with a server that offers it: %v", err)
	}
}

// A host key that can sign with none of the allowed algorithms is an error
// at start, not a server no client can connect to.
func TestHostKeyWithoutAllowedAlgorithm(t *testing.T) {
	srv := &sssftp.Server{
		HostKeys:              []ssh.Signer{newSigner(t)}, // Ed25519
		PasswordAuthenticator: &countingAuthenticator{},
		HostKeyAlgorithms:     []string{ssh.KeyAlgoRSASHA256},
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := srv.Serve(t.Context(), l); err == nil || !strings.Contains(err.Error(), "host key") {
		t.Errorf("Serve returned %v, want an error about the host key", err)
	}
}

func TestUnknownAlgorithm(t *testing.T) {
	for _, configure := range []func(*sssftp.Server){
		func(srv *sssftp.Server) { srv.KeyExchanges = []string{"curve25519-sha256", "no-such-kex"} },
		func(srv *sssftp.Server) { srv.Ciphers = []string{"no-such-cipher"} },
		func(srv *sssftp.Server) { srv.MACs = []string{"no-such-mac"} },
		func(srv *sssftp.Server) { srv.HostKeyAlgorithms = []string{"no-such-host-key-algorithm"} },
		func(srv *sssftp.Server) { srv.PublicKeyAuthAlgorithms = []string{"no-such-signature"} },
	} {
		srv := &sssftp.Server{
			HostKeys:              []ssh.Signer{newSigner(t)},
			PasswordAuthenticator: &countingAuthenticator{},
		}
		configure(srv)
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		err = srv.Serve(t.Context(), l)
		l.Close()
		if err == nil || !strings.Contains(err.Error(), "unknown") {
			t.Errorf("Serve with an unknown algorithm returned %v, want an error that names it", err)
		}
	}
}

func TestMaxAuthTries(t *testing.T) {
	for _, tc := range []struct {
		name       string
		maxTries   int
		wantAsked  int
		wantLogin  bool
		rightAfter int // the client sends the right password after this many wrong ones
	}{
		{"the default allows six attempts", 0, 6, false, 100},
		{"a lower limit", 2, 2, false, 100},
		{"the right password within the limit", 3, 3, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := startBareServer(t, func(srv *sssftp.Server) { srv.MaxAuthTries = tc.maxTries })
			sent := 0
			passwords := ssh.PasswordCallback(func() (string, error) {
				sent++
				if sent > tc.rightAfter {
					return "right", nil
				}
				return "wrong", nil
			})
			conn, err := b.dial(&ssh.ClientConfig{
				User: "someone",
				Auth: []ssh.AuthMethod{ssh.RetryableAuthMethod(passwords, 20)},
			})
			if err == nil {
				conn.Close()
			}
			if (err == nil) != tc.wantLogin {
				t.Errorf("login: %v, want success=%v", err, tc.wantLogin)
			}
			if got := b.password.count(); got != tc.wantAsked {
				t.Errorf("the authenticator was asked %d times, want %d", got, tc.wantAsked)
			}
		})
	}
}

func TestMaxSessions(t *testing.T) {
	for _, tc := range []struct {
		name string
		max  int
		want int
	}{
		{"the default", 0, sssftp.DefaultMaxSessions},
		{"a lower limit", 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := startBareServer(t, func(srv *sssftp.Server) { srv.MaxSessions = tc.max })
			conn, err := b.dial(passwordConfig("right"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			var open []ssh.Channel
			for i := range tc.want {
				ch, reqs, err := conn.OpenChannel("session", nil)
				if err != nil {
					t.Fatalf("session %d: %v", i+1, err)
				}
				go ssh.DiscardRequests(reqs)
				open = append(open, ch)
			}
			if _, _, err := conn.OpenChannel("session", nil); err == nil {
				t.Errorf("session %d was opened, past the limit", tc.want+1)
			}
			// A slot is free again once a session has been closed.
			open[0].Close()
			eventually(t, "session after one was closed", func() error {
				ch, reqs, err := conn.OpenChannel("session", nil)
				if err != nil {
					return err
				}
				go ssh.DiscardRequests(reqs)
				ch.Close()
				return nil
			})
		})
	}
}

func TestTwoHostKeysOfOneType(t *testing.T) {
	srv := &sssftp.Server{
		HostKeys:              []ssh.Signer{newSigner(t), newSigner(t)},
		PasswordAuthenticator: &countingAuthenticator{},
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := srv.Serve(t.Context(), l); err == nil || !strings.Contains(err.Error(), "more than one host key of type ssh-ed25519") {
		t.Errorf("Serve returned %v, want an error about two host keys of a type", err)
	}
}
