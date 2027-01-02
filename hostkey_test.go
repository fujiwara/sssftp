package sssftp

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"io"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func testEd25519Signer(t testing.TB) ssh.Signer {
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

func testRSASigner(t testing.TB) ssh.Signer {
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

// hostCertificate returns key with a host certificate for it.
func hostCertificate(t *testing.T, key ssh.Signer) ssh.Signer {
	t.Helper()
	cert := &ssh.Certificate{
		Key:             key.PublicKey(),
		CertType:        ssh.HostCert,
		ValidPrincipals: []string{"sssftp.example.com"},
		ValidBefore:     ssh.CertTimeInfinity,
	}
	if err := cert.SignCert(rand.Reader, testEd25519Signer(t)); err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewCertSigner(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// algorithmSigner can choose its signature algorithm but does not say
// which it has, as the signer of a key held by an SSH agent.
type algorithmSigner struct {
	inner ssh.AlgorithmSigner
}

func (s algorithmSigner) PublicKey() ssh.PublicKey { return s.inner.PublicKey() }

func (s algorithmSigner) Sign(rand io.Reader, data []byte) (*ssh.Signature, error) {
	return s.inner.Sign(rand, data)
}

func (s algorithmSigner) SignWithAlgorithm(rand io.Reader, data []byte, algorithm string) (*ssh.Signature, error) {
	return s.inner.SignWithAlgorithm(rand, data, algorithm)
}

// plainSigner cannot choose its signature algorithm.
type plainSigner struct {
	inner ssh.Signer
}

func (s plainSigner) PublicKey() ssh.PublicKey { return s.inner.PublicKey() }

func (s plainSigner) Sign(rand io.Reader, data []byte) (*ssh.Signature, error) {
	return s.inner.Sign(rand, data)
}

func TestSplitCertType(t *testing.T) {
	for _, tc := range []struct{ keyType, format, suffix string }{
		{ssh.KeyAlgoED25519, "ssh-ed25519", ""},
		{ssh.KeyAlgoRSA, "ssh-rsa", ""},
		{ssh.CertAlgoED25519v01, "ssh-ed25519", "-cert-v01@openssh.com"},
		{ssh.CertAlgoRSAv01, "ssh-rsa", "-cert-v01@openssh.com"},
		{ssh.CertAlgoECDSA256v01, "ecdsa-sha2-nistp256", "-cert-v01@openssh.com"},
		// ML-DSA certificates are named by another authority.
		{ssh.KeyAlgoMLDSA65, "ssh-mldsa-65", ""},
		{ssh.CertAlgoMLDSA65v01Go, "ssh-mldsa-65", "-cert-v01@golang.org"},
		// The composite with Ed25519 has no version and no authority.
		{ssh.KeyAlgoMLDSA44Ed25519, "ssh-mldsa44-ed25519", ""},
		{ssh.CertAlgoMLDSA44Ed25519, "ssh-mldsa44-ed25519", "-cert"},
	} {
		format, suffix := splitCertType(tc.keyType)
		if format != tc.format || suffix != tc.suffix {
			t.Errorf("splitCertType(%q) = %q, %q, want %q, %q", tc.keyType, format, suffix, tc.format, tc.suffix)
		}
		// A signature of the key is offered under the name of its type.
		if format+suffix != tc.keyType {
			t.Errorf("splitCertType(%q) does not join back to the type", tc.keyType)
		}
	}
	// Every certificate algorithm the library has is recognized as one.
	all := append(ssh.SupportedAlgorithms().HostKeys, ssh.InsecureAlgorithms().HostKeys...)
	for _, name := range all {
		_, suffix := splitCertType(name)
		if isCert := strings.Contains(name, "cert"); isCert != (suffix != "") {
			t.Errorf("splitCertType(%q) has suffix %q", name, suffix)
		}
	}
}

func TestRestrictHostKey(t *testing.T) {
	secure := ssh.SupportedAlgorithms().HostKeys
	withSHA1 := append(slices.Clone(secure), ssh.KeyAlgoRSA)
	sha2 := []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}
	ed, rsaKey := testEd25519Signer(t), testRSASigner(t)

	for _, tc := range []struct {
		name    string
		key     ssh.Signer
		allowed []string
		// want is the signatures the key is left with, or nil for an error.
		want []string
	}{
		{"Ed25519", ed, secure, []string{ssh.KeyAlgoED25519}},
		{"RSA signs with SHA-2 only by default", rsaKey, secure, sha2},
		{"RSA with ssh-rsa allowed", rsaKey, withSHA1, []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSA}},
		{"RSA with one algorithm allowed", rsaKey, []string{ssh.KeyAlgoRSASHA512}, []string{ssh.KeyAlgoRSASHA512}},
		{"a key type that is not allowed", ed, sha2, nil},

		{"RSA that does not name its algorithms", algorithmSigner{rsaKey.(ssh.AlgorithmSigner)}, secure, sha2},
		{"Ed25519 that does not name its algorithms", algorithmSigner{ed.(ssh.AlgorithmSigner)}, secure, []string{ssh.KeyAlgoED25519}},
		{"a signer that cannot choose", plainSigner{ed}, secure, []string{ssh.KeyAlgoED25519}},
		// It would sign with ssh-rsa, which is not allowed.
		{"an RSA signer that cannot choose", plainSigner{rsaKey}, secure, nil},
		{"an RSA signer that cannot choose, with ssh-rsa allowed", plainSigner{rsaKey}, withSHA1, []string{ssh.KeyAlgoRSA}},

		// A certificate is offered under the certificate algorithm names.
		{"Ed25519 certificate", hostCertificate(t, ed), secure, []string{ssh.KeyAlgoED25519}},
		{"Ed25519 certificate, only the certificate algorithm allowed", hostCertificate(t, ed), []string{ssh.CertAlgoED25519v01}, []string{ssh.KeyAlgoED25519}},
		{"Ed25519 certificate, only the plain key algorithm allowed", hostCertificate(t, ed), []string{ssh.KeyAlgoED25519}, nil},
		{"RSA certificate signs with SHA-2 only by default", hostCertificate(t, rsaKey), secure, sha2},
		{"RSA certificate with one algorithm allowed", hostCertificate(t, rsaKey), []string{ssh.CertAlgoRSASHA256v01}, []string{ssh.KeyAlgoRSASHA256}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := restrictHostKey(tc.key, tc.allowed)
			if tc.want == nil {
				if err == nil {
					t.Fatal("a host key without an allowed algorithm was accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.PublicKey().Type() != tc.key.PublicKey().Type() {
				t.Errorf("the key type changed from %s to %s", tc.key.PublicKey().Type(), got.PublicKey().Type())
			}
			multi, ok := got.(ssh.MultiAlgorithmSigner)
			if !ok {
				// only a signer that cannot choose is left as it is
				if _, canChoose := tc.key.(ssh.AlgorithmSigner); canChoose {
					t.Fatal("the restricted key does not name its algorithms")
				}
				return
			}
			if algorithms := multi.Algorithms(); !slices.Equal(algorithms, tc.want) {
				t.Errorf("the key signs with %v, want %v", algorithms, tc.want)
			}
		})
	}
}
