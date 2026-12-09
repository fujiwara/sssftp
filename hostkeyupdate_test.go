package sssftp_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"encoding/pem"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fujiwara/sssftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func newRSASigner(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// sshStrings returns the strings that b is made of.
func sshStrings(t *testing.T, b []byte) [][]byte {
	t.Helper()
	var out [][]byte
	for len(b) > 0 {
		if len(b) < 4 || uint64(binary.BigEndian.Uint32(b)) > uint64(len(b)-4) {
			t.Fatalf("not a sequence of strings: %x", b)
		}
		n := binary.BigEndian.Uint32(b)
		out = append(out, b[4:4+n])
		b = b[4+n:]
	}
	return out
}

func sshString(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)
}

// dialRaw logs in and returns the connection with its global requests,
// which an ssh.Client would answer itself.
func (b *bareServer) dialRaw(t *testing.T) (ssh.Conn, <-chan *ssh.Request) {
	t.Helper()
	nc, err := net.DialTimeout("tcp", b.addr, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cfg := passwordConfig("right")
	cfg.HostKeyCallback = ssh.FixedHostKey(b.hostKey)
	cfg.HostKeyAlgorithms = []string{b.hostKey.Type()}
	cfg.Timeout = 10 * time.Second
	conn, chans, reqs, err := ssh.NewClientConn(nc, b.addr, cfg)
	if err != nil {
		nc.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		for ch := range chans {
			ch.Reject(ssh.Prohibited, "")
		}
	}()
	return conn, reqs
}

const (
	hostKeysRequest      = "hostkeys-00@openssh.com"
	hostKeysProveRequest = "hostkeys-prove-00@openssh.com"
)

func TestHostKeyUpdate(t *testing.T) {
	second := newRSASigner(t)
	b := startBareServer(t, func(srv *sssftp.Server) { srv.HostKeys = append(srv.HostKeys, second) })
	conn, reqs := b.dialRaw(t)

	// The server names its keys, the one of the key exchange included.
	var named [][]byte
	select {
	case req := <-reqs:
		if req.Type != hostKeysRequest || req.WantReply {
			t.Fatalf("request %q, reply wanted %v", req.Type, req.WantReply)
		}
		named = sshStrings(t, req.Payload)
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not name its host keys")
	}
	if len(named) != 2 || !bytes.Equal(named[0], b.hostKey.Marshal()) || !bytes.Equal(named[1], second.PublicKey().Marshal()) {
		t.Fatalf("the server named %d keys, not its two in order", len(named))
	}

	// It proves that it holds the one this client has not seen.
	ok, reply, err := conn.SendRequest(hostKeysProveRequest, true, sshString(named[1]))
	if err != nil || !ok {
		t.Fatalf("proof refused: %v, %v", ok, err)
	}
	sigs := sshStrings(t, reply)
	if len(sigs) != 1 {
		t.Fatalf("%d signatures, want 1", len(sigs))
	}
	var sig ssh.Signature
	if err := ssh.Unmarshal(sigs[0], &sig); err != nil {
		t.Fatal(err)
	}
	signed := ssh.Marshal(struct {
		Request   string
		SessionID []byte
		Key       []byte
	}{hostKeysProveRequest, conn.SessionID(), named[1]})
	if err := second.PublicKey().Verify(signed, &sig); err != nil {
		t.Errorf("the proof does not verify: %v", err)
	}
	if sig.Format != ssh.KeyAlgoRSASHA512 {
		t.Errorf("the RSA key signed with %s, want %s", sig.Format, ssh.KeyAlgoRSASHA512)
	}

	// Not for a key it does not have, and the connection goes on.
	if ok, _, err := conn.SendRequest(hostKeysProveRequest, true, sshString(newSigner(t).PublicKey().Marshal())); err != nil || ok {
		t.Errorf("proof of a foreign key: %v, %v", ok, err)
	}
	// Other global requests are refused as before, and answered.
	if ok, _, err := conn.SendRequest("keepalive@openssh.com", true, nil); err != nil || ok {
		t.Errorf("keepalive: %v, %v, want a refusal", ok, err)
	}
}

func TestHostKeyUpdateNotSent(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		b := startBareServer(t, func(srv *sssftp.Server) {
			srv.HostKeys = append(srv.HostKeys, newRSASigner(t))
			srv.DisableHostKeyUpdate = true
		})
		expectNoHostKeys(t, b)
	})

	// A certificate is no key for a client to learn.
	t.Run("a server with a certificate only", func(t *testing.T) {
		key := newSigner(t)
		cert := &ssh.Certificate{
			Key:             key.PublicKey(),
			CertType:        ssh.HostCert,
			ValidPrincipals: []string{"127.0.0.1"},
			ValidBefore:     ssh.CertTimeInfinity,
		}
		if err := cert.SignCert(rand.Reader, newSigner(t)); err != nil {
			t.Fatal(err)
		}
		certified, err := ssh.NewCertSigner(cert, key)
		if err != nil {
			t.Fatal(err)
		}
		b := startBareServer(t, func(srv *sssftp.Server) { srv.HostKeys = []ssh.Signer{certified} })
		b.hostKey = certified.PublicKey()
		expectNoHostKeys(t, b)
	})
}

// expectNoHostKeys logs in and fails if the server names host keys, or
// proves that it holds the one of the key exchange.
func expectNoHostKeys(t *testing.T, b *bareServer) {
	t.Helper()
	conn, reqs := b.dialRaw(t)
	// The refusal comes after anything the server sent on its own.
	if ok, _, err := conn.SendRequest(hostKeysProveRequest, true, sshString(b.hostKey.Marshal())); err != nil || ok {
		t.Errorf("proof: %v, %v, want a refusal", ok, err)
	}
	select {
	case req := <-reqs:
		t.Errorf("the server sent the request %q", req.Type)
	default:
	}
}

// An OpenSSH client learns the host keys of the server that it has not
// seen, and forgets those the server no longer has.
func TestHostKeyUpdateOpenSSH(t *testing.T) {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh in PATH")
	}
	_, userPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	userKey, err := ssh.NewSignerFromKey(userPriv)
	if err != nil {
		t.Fatal(err)
	}
	users, err := sssftp.NewStaticAuthenticator([]sssftp.StaticUser{{
		Name:           "alice",
		AuthorizedKeys: []string{string(ssh.MarshalAuthorizedKey(userKey.PublicKey()))},
	}})
	if err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(t.TempDir(), "id")
	block, err := ssh.MarshalPrivateKey(userPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(identity, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	authorized := func(key ssh.PublicKey) string {
		return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	}
	// connect runs ssh against b, with the keys known as its known hosts,
	// until the file is as done says, and returns the file.
	connect := func(t *testing.T, b *bareServer, known []ssh.PublicKey, done func(knownHosts string) bool) string {
		t.Helper()
		knownHosts := filepath.Join(t.TempDir(), "known_hosts")
		var lines strings.Builder
		for _, key := range known {
			lines.WriteString(knownhosts.Line([]string{b.addr}, key) + "\n")
		}
		if err := os.WriteFile(knownHosts, []byte(lines.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		host, port, err := net.SplitHostPort(b.addr)
		if err != nil {
			t.Fatal(err)
		}
		// -N: logged in, and no session. The client is stopped when it
		// has changed its known hosts.
		cmd := exec.CommandContext(t.Context(), sshPath, "-N", "-F", "/dev/null", "-p", port, "-i", identity,
			"-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "BatchMode=yes",
			"-o", "UserKnownHostsFile="+knownHosts, "-o", "GlobalKnownHostsFile=/dev/null",
			"-o", "StrictHostKeyChecking=yes", "-o", "UpdateHostKeys=yes",
			"alice@"+host)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		// Closed when ssh has ended and its output has all been copied:
		// stderr is not to be read before.
		var waitErr error
		exited := make(chan struct{})
		go func() {
			waitErr = cmd.Wait()
			close(exited)
		}()
		stop := func() string {
			cmd.Process.Kill()
			<-exited
			return stderr.String()
		}
		defer stop()
		deadline := time.After(20 * time.Second)
		for {
			got, err := os.ReadFile(knownHosts)
			if err != nil {
				t.Fatal(err)
			}
			if done(string(got)) {
				return string(got)
			}
			select {
			case <-exited:
				t.Fatalf("ssh ended before its known hosts had changed: %v\n%s", waitErr, stderr.String())
			case <-deadline:
				t.Fatalf("the known hosts of ssh did not change:\n%s\n%s", got, stop())
			case <-time.After(50 * time.Millisecond):
			}
		}
	}

	t.Run("a key that was added", func(t *testing.T) {
		second := newRSASigner(t)
		b := startBareServer(t, func(srv *sssftp.Server) {
			srv.HostKeys = append(srv.HostKeys, second)
			srv.PublicKeyAuthenticator = users
		})
		// The client knows the first key, as one that has connected before.
		got := connect(t, b, []ssh.PublicKey{b.hostKey}, func(knownHosts string) bool {
			return strings.Contains(knownHosts, authorized(second.PublicKey()))
		})
		if !strings.Contains(got, authorized(b.hostKey)) {
			t.Errorf("the key the client knew is gone from its known hosts:\n%s", got)
		}
	})

	t.Run("a key that was removed", func(t *testing.T) {
		b := startBareServer(t, func(srv *sssftp.Server) { srv.PublicKeyAuthenticator = users })
		removed := newRSASigner(t).PublicKey()
		got := connect(t, b, []ssh.PublicKey{removed, b.hostKey}, func(knownHosts string) bool {
			return !strings.Contains(knownHosts, authorized(removed))
		})
		if !strings.Contains(got, authorized(b.hostKey)) {
			t.Errorf("the key of the server is gone from the known hosts:\n%s", got)
		}
	})
}
