package sssftp

import (
	"bytes"
	"encoding/binary"
	"testing"

	"golang.org/x/crypto/ssh"
)

// splitStrings returns the strings that b is made of.
func splitStrings(t testing.TB, b []byte) [][]byte {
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

func restricted(t testing.TB, key ssh.Signer, allowed ...string) ssh.Signer {
	t.Helper()
	if len(allowed) == 0 {
		allowed = ssh.SupportedAlgorithms().HostKeys
	}
	signer, err := restrictHostKey(key, allowed)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func TestHostKeysPayload(t *testing.T) {
	ed, rsaKey := restricted(t, testEd25519Signer(t)), restricted(t, testRSASigner(t))
	cert := restricted(t, hostCertificate(t, testEd25519Signer(t)))
	keys := plainHostKeys([]ssh.Signer{ed, cert, rsaKey})
	if len(keys) != 2 {
		t.Fatalf("%d plain keys, want 2: the certificate is left out", len(keys))
	}
	got := splitStrings(t, hostKeysPayload(keys))
	want := [][]byte{ed.PublicKey().Marshal(), rsaKey.PublicKey().Marshal()}
	if len(got) != len(want) || !bytes.Equal(got[0], want[0]) || !bytes.Equal(got[1], want[1]) {
		t.Errorf("payload names %d keys, not the two plain ones in order", len(got))
	}
	if p := hostKeysPayload(plainHostKeys([]ssh.Signer{cert})); p != nil {
		t.Errorf("payload %x for a server with a certificate only, want none", p)
	}
}

func TestBreaksOnHostKeys(t *testing.T) {
	for version, want := range map[string]bool{
		"SSH-2.0-OpenSSH_9.6p1 Ubuntu-3ubuntu13.20": false,
		"SSH-2.0-PuTTY_Release_0.81":                false,
		"SSH-2.0-Go":                                false,
		"SSH-2.0-Cisco-1.25":                        true,
		"SSH-1.99-Cisco-1.25":                       true,
		"SSH-2.0-Cisco-2.0":                         false,
		"SSH-2.0-TTSSH/2.72 Win32":                  true,
		"SSH-2.0-TTSSH/2.73 Win32":                  false,
		"SSH-2.0-TTSSH/2.1 Win32":                   true,
		"SSH-2.0-TTSSH/1.5.4 Win32":                 true,
		"SSH-2.0-TeraTerm SSH":                      true,
		"SSH-2.0-TTSSH/5.3 Win32":                   false,
		"garbage":                                   false,
		"":                                          false,
	} {
		if got := breaksOnHostKeys(version); got != want {
			t.Errorf("breaksOnHostKeys(%q) = %v, want %v", version, got, want)
		}
	}
}

func TestProveHostKeys(t *testing.T) {
	ed, rsaKey := restricted(t, testEd25519Signer(t)), restricted(t, testRSASigner(t))
	keys := []ssh.Signer{ed, rsaKey}
	sessionID := []byte("the session identifier")
	signed := func(key ssh.Signer) []byte {
		return ssh.Marshal(struct {
			Request   string
			SessionID []byte
			Key       []byte
		}{"hostkeys-prove-00@openssh.com", sessionID, key.PublicKey().Marshal()})
	}
	// prove asks for proof of asked and returns the signature formats,
	// having verified each signature.
	prove := func(t *testing.T, keys []ssh.Signer, kexAlgorithm string, asked ...ssh.Signer) []string {
		t.Helper()
		reply, err := proveHostKeys(keys, sessionID, kexAlgorithm, hostKeysPayload(asked))
		if err != nil {
			t.Fatal(err)
		}
		blobs := splitStrings(t, reply)
		if len(blobs) != len(asked) {
			t.Fatalf("%d signatures for %d keys", len(blobs), len(asked))
		}
		var formats []string
		for i, blob := range blobs {
			var sig ssh.Signature
			if err := ssh.Unmarshal(blob, &sig); err != nil {
				t.Fatal(err)
			}
			if err := asked[i].PublicKey().Verify(signed(asked[i]), &sig); err != nil {
				t.Errorf("the signature of the key of type %s: %v", asked[i].PublicKey().Type(), err)
			}
			formats = append(formats, sig.Format)
		}
		return formats
	}

	t.Run("each key signs, in the order asked", func(t *testing.T) {
		got := prove(t, keys, ssh.KeyAlgoED25519, rsaKey, ed)
		if got[0] != ssh.KeyAlgoRSASHA512 || got[1] != ssh.KeyAlgoED25519 {
			t.Errorf("signature formats %q", got)
		}
	})

	t.Run("an RSA key signs as the key exchange was signed", func(t *testing.T) {
		for _, kex := range []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512} {
			if got := prove(t, keys, kex, rsaKey); got[0] != kex {
				t.Errorf("signature format %q after a key exchange with %s", got[0], kex)
			}
		}
	})

	t.Run("an RSA key signs with what the server allows", func(t *testing.T) {
		only256 := restricted(t, rsaKey, ssh.KeyAlgoRSASHA256)
		if got := prove(t, []ssh.Signer{ed, only256}, ssh.KeyAlgoED25519, only256); got[0] != ssh.KeyAlgoRSASHA256 {
			t.Errorf("signature format %q, want %s", got[0], ssh.KeyAlgoRSASHA256)
		}
		// never SHA-1 while the server does not allow it for the host key
		if got := prove(t, keys, ssh.KeyAlgoRSA, rsaKey); got[0] != ssh.KeyAlgoRSASHA512 {
			t.Errorf("signature format %q, want %s", got[0], ssh.KeyAlgoRSASHA512)
		}
	})

	t.Run("a signature is of this session", func(t *testing.T) {
		reply, err := proveHostKeys(keys, []byte("another session"), ssh.KeyAlgoED25519, hostKeysPayload([]ssh.Signer{ed}))
		if err != nil {
			t.Fatal(err)
		}
		var sig ssh.Signature
		if err := ssh.Unmarshal(splitStrings(t, reply)[0], &sig); err != nil {
			t.Fatal(err)
		}
		if ed.PublicKey().Verify(signed(ed), &sig) == nil {
			t.Error("the proof of another session verifies in this one")
		}
	})

	other := testEd25519Signer(t)
	for name, payload := range map[string][]byte{
		"no keys":                       nil,
		"a key the server has not":      hostKeysPayload([]ssh.Signer{other}),
		"one of its keys and a foreign": hostKeysPayload([]ssh.Signer{ed, other}),
		"more keys than the server has": hostKeysPayload([]ssh.Signer{ed, ed, ed}),
		"a short length":                {0, 0},
		"a length past the end":         append([]byte{0, 0, 1, 0}, ed.PublicKey().Marshal()...),
		"bytes after the last key":      append(hostKeysPayload([]ssh.Signer{ed}), 1),
	} {
		t.Run("refused: "+name, func(t *testing.T) {
			if reply, err := proveHostKeys(keys, sessionID, ssh.KeyAlgoED25519, payload); err == nil {
				t.Errorf("answered with %d bytes", len(reply))
			}
		})
	}
}

func FuzzProveHostKeys(f *testing.F) {
	edKey, rsaKey := restricted(f, testEd25519Signer(f)), restricted(f, testRSASigner(f))
	keys := []ssh.Signer{edKey, rsaKey}
	f.Add(hostKeysPayload(keys))
	f.Add(hostKeysPayload(keys[:1]))
	f.Add([]byte{0, 0, 0, 1})
	f.Fuzz(func(t *testing.T, payload []byte) {
		reply, err := proveHostKeys(keys, []byte("session"), ssh.KeyAlgoED25519, payload)
		if err != nil {
			return
		}
		// An answer has a signature for every key asked, and they were
		// all keys of the server.
		asked := splitStrings(t, payload)
		if len(asked) == 0 || len(asked) > len(keys) || len(splitStrings(t, reply)) != len(asked) {
			t.Errorf("an answer of %d signatures to %d keys", len(splitStrings(t, reply)), len(asked))
		}
		for _, blob := range asked {
			if !bytes.Equal(blob, edKey.PublicKey().Marshal()) && !bytes.Equal(blob, rsaKey.PublicKey().Marshal()) {
				t.Errorf("proof for a key that is not the server's: %x", blob)
			}
		}
	})
}
