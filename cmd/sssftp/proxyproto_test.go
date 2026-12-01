package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/fujiwara/sssftp"
	"golang.org/x/crypto/ssh"
)

func TestParseTrustedNetworks(t *testing.T) {
	got, err := parseTrustedNetworks(" 10.0.0.0/8, 192.0.2.1 ,,2001:db8::/32")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"10.0.0.0/8", "192.0.2.1", "2001:db8::/32"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	for _, bad := range []string{"10.0.0.0/33", "example.com", "10.0.0"} {
		if _, err := parseTrustedNetworks(bad); err == nil {
			t.Errorf("parseTrustedNetworks(%q) succeeded", bad)
		}
	}
}

func TestParseOptionsProxyProtocol(t *testing.T) {
	if _, err := parseOptions([]string{"-proxy-protocol"}); err == nil {
		t.Error("-proxy-protocol without trusted networks was accepted")
	}
	if _, err := parseOptions([]string{"-proxy-protocol", "-proxy-protocol-trusted", "nonsense"}); err == nil {
		t.Error("an invalid trusted network was accepted")
	}
	if _, err := parseOptions([]string{"-proxy-protocol-trusted", "10.0.0.0/8"}); err == nil {
		t.Error("-proxy-protocol-trusted without -proxy-protocol was accepted")
	}
	o, err := parseOptions([]string{"-proxy-protocol", "-proxy-protocol-trusted", "10.0.0.0/8,192.0.2.1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(o.proxyTrusted) != 2 {
		t.Errorf("trusted networks: %v", o.proxyTrusted)
	}
}

// loginRecorder is an EventHook that keeps the remote address of logins.
type loginRecorder struct {
	mu     sync.Mutex
	logins []net.Addr
}

func (r *loginRecorder) HandleEvent(_ context.Context, ev *sssftp.Event) {
	if ev.Type != sssftp.EventLogin {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logins = append(r.logins, ev.RemoteAddr)
}

func (r *loginRecorder) last() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.logins) == 0 {
		return ""
	}
	return r.logins[len(r.logins)-1].String()
}

func newTestSigner(t *testing.T) ssh.Signer {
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

// startProxyServer starts a server behind a listener that trusts the PROXY
// protocol from the given networks. Logging in needs no storage service.
func startProxyServer(t *testing.T, trusted string) (addr string, hostKey ssh.PublicKey, userKey ssh.Signer, logins *loginRecorder) {
	t.Helper()
	userKey = newTestSigner(t)
	users, err := sssftp.NewStaticAuthenticator([]sssftp.StaticUser{{
		Name:           "alice",
		AuthorizedKeys: []string{string(ssh.MarshalAuthorizedKey(userKey.PublicKey()))},
	}})
	if err != nil {
		t.Fatal(err)
	}
	host := newTestSigner(t)
	logins = &loginRecorder{}
	srv := &sssftp.Server{
		HostKeys:               []ssh.Signer{host},
		PublicKeyAuthenticator: users,
		EventHook:              logins,
		HandshakeTimeout:       2 * time.Second,
	}
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	networks, err := parseTrustedNetworks(trusted)
	if err != nil {
		t.Fatal(err)
	}
	l, err := withProxyProtocol(inner, networks)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, l) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return inner.Addr().String(), host.PublicKey(), userKey, logins
}

// login connects, sends header first if it is not empty, and logs in.
func login(t *testing.T, addr, header string, hostKey ssh.PublicKey, userKey ssh.Signer) error {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	nc.SetDeadline(time.Now().Add(10 * time.Second))
	if header != "" {
		if _, err := nc.Write([]byte(header)); err != nil {
			t.Fatal(err)
		}
	}
	conn, chans, globalReqs, err := ssh.NewClientConn(nc, addr, &ssh.ClientConfig{
		User:            "alice",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(userKey)},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
	})
	if err != nil {
		return err
	}
	defer conn.Close()
	go ssh.DiscardRequests(globalReqs)
	go func() {
		for newChan := range chans {
			newChan.Reject(ssh.Prohibited, "no channels to the client")
		}
	}()
	// The server accepts a channel only after it has emitted the login
	// event, which the caller is about to look at.
	ch, reqs, err := conn.OpenChannel("session", nil)
	if err != nil {
		t.Fatalf("session channel after login: %v", err)
	}
	go ssh.DiscardRequests(reqs)
	ch.Close()
	return nil
}

const proxyHeader = "PROXY TCP4 203.0.113.7 192.0.2.1 54321 22\r\n"

func TestProxyProtocol(t *testing.T) {
	t.Run("from a trusted network", func(t *testing.T) {
		addr, hostKey, userKey, logins := startProxyServer(t, "127.0.0.0/8")
		if err := login(t, addr, proxyHeader, hostKey, userKey); err != nil {
			t.Fatalf("login with a PROXY header: %v", err)
		}
		// The client's address is the one the header names.
		if got := logins.last(); got != "203.0.113.7:54321" {
			t.Errorf("remote address of the login is %q, want 203.0.113.7:54321", got)
		}
		// Without a header, a connection from a trusted network is refused.
		if err := login(t, addr, "", hostKey, userKey); err == nil {
			t.Error("login without a PROXY header from a trusted network succeeded")
		}
	})

	t.Run("from elsewhere", func(t *testing.T) {
		// The test connects from 127.0.0.1, which is not trusted here.
		addr, hostKey, userKey, logins := startProxyServer(t, "10.0.0.0/8")
		if err := login(t, addr, "", hostKey, userKey); err != nil {
			t.Fatalf("login without a PROXY header: %v", err)
		}
		if got := logins.last(); got == "" || got[:10] != "127.0.0.1:" {
			t.Errorf("remote address of the login is %q, want the client's own", got)
		}
		// A header from there is not believed. It is not read as one: the
		// SSH handshake takes it for a line before the version string,
		// which a peer may send, and the login is from the client's own
		// address.
		if err := login(t, addr, proxyHeader, hostKey, userKey); err != nil {
			t.Fatalf("login after a line that looks like a PROXY header: %v", err)
		}
		if got := logins.last(); got == "" || got[:10] != "127.0.0.1:" {
			t.Errorf("a PROXY header from an untrusted network was believed: remote address %q", got)
		}
	})
}
