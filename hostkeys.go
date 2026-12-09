package sssftp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
)

// The global requests by which an OpenSSH client learns the host keys of
// a server that it has not seen: the server names all its keys once a
// client has logged in, the client asks for proof that the server holds
// the ones it does not know, and adds those to its known hosts. See
// section 2.5 of PROTOCOL in the OpenSSH sources.
const (
	hostKeysRequest      = "hostkeys-00@openssh.com"
	hostKeysProveRequest = "hostkeys-prove-00@openssh.com"
)

// serveHostKeyUpdate tells the client of conn, which has logged in, of
// keys, the host keys of the server, and answers its requests to prove
// that the server holds them. Every other global request is refused, as
// one that is not known. It returns when the connection has ended.
func serveHostKeyUpdate(ctx context.Context, logger *slog.Logger, conn *ssh.ServerConn, reqs <-chan *ssh.Request, keys []ssh.Signer) {
	if len(keys) > 0 && !breaksOnHostKeys(string(conn.ClientVersion())) {
		// No reply is asked for: a client that does not know the request
		// ignores it.
		if _, _, err := conn.SendRequest(hostKeysRequest, false, hostKeysPayload(keys)); err != nil {
			logger.DebugContext(ctx, "failed to tell the client of the host keys", "error", err)
		}
	}
	var kexAlgorithm string
	if meta, ok := conn.Conn.(ssh.AlgorithmsConnMetadata); ok {
		kexAlgorithm = meta.Algorithms().HostKey
	}
	// One request at a time, so a client has one signature made at once.
	for req := range reqs {
		if req.Type != hostKeysProveRequest {
			if req.WantReply {
				req.Reply(false, nil)
			}
			continue
		}
		proof, err := proveHostKeys(keys, conn.SessionID(), kexAlgorithm, req.Payload)
		if err != nil {
			logger.DebugContext(ctx, "refused to prove host keys", "error", err)
			if req.WantReply {
				req.Reply(false, nil)
			}
			continue
		}
		logger.DebugContext(ctx, "proved the host keys to the client")
		if req.WantReply {
			req.Reply(true, proof)
		}
	}
}

// breaksOnHostKeys reports whether the client with the SSH version string
// version is one that cannot cope with being told of host keys. They are
// the ones an OpenSSH server does not tell either (SSH_BUG_HOSTKEYS in its
// compat.c): Cisco-1.* and Tera Term up to TTSSH 2.72.
func breaksOnHostKeys(version string) bool {
	_, software, ok := strings.Cut(strings.TrimPrefix(version, "SSH-"), "-")
	if !ok {
		return false
	}
	for _, prefix := range []string{
		"Cisco-1.", "TeraTerm SSH", "TTSSH/1.5.",
		"TTSSH/2.1", "TTSSH/2.2", "TTSSH/2.3", "TTSSH/2.4", "TTSSH/2.5", "TTSSH/2.6",
		"TTSSH/2.70", "TTSSH/2.71", "TTSSH/2.72",
	} {
		if strings.HasPrefix(software, prefix) {
			return true
		}
	}
	return false
}

// plainHostKeys returns those of keys that are shown to clients as a
// public key. A certificate is left out: a client that trusts its
// authority has no key of the host to learn, and OpenSSH ignores
// certificates in the list.
func plainHostKeys(keys []ssh.Signer) []ssh.Signer {
	return slices.DeleteFunc(slices.Clone(keys), func(key ssh.Signer) bool {
		_, isCert := key.PublicKey().(*ssh.Certificate)
		return isCert
	})
}

// hostKeysPayload is the payload of the request that names keys.
func hostKeysPayload(keys []ssh.Signer) []byte {
	var payload []byte
	for _, key := range keys {
		payload = appendString(payload, key.PublicKey().Marshal())
	}
	return payload
}

func appendString(b, s []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

// proveHostKeys answers a request to prove that the server holds the keys
// in payload, which have to be among keys: with a signature by each, in
// the order asked, over the name of the request, the identifier of the
// session and the key. The identifier binds the proof to this connection.
//
// kexAlgorithm is the host key algorithm of the key exchange. A key that
// can sign with it does: OpenSSH expects so of an RSA key when the key
// exchange was signed by one.
func proveHostKeys(keys []ssh.Signer, sessionID []byte, kexAlgorithm string, payload []byte) ([]byte, error) {
	var reply []byte
	// No more keys than there are: each is a signature to make, for a
	// client that only has to ask.
	for asked := 0; len(payload) > 0; asked++ {
		if asked == len(keys) {
			return nil, errors.New("more keys than the server has")
		}
		if len(payload) < 4 {
			return nil, errors.New("malformed request")
		}
		n := binary.BigEndian.Uint32(payload)
		payload = payload[4:]
		if uint64(n) > uint64(len(payload)) {
			return nil, errors.New("malformed request")
		}
		blob := payload[:n]
		payload = payload[n:]
		i := slices.IndexFunc(keys, func(key ssh.Signer) bool {
			return bytes.Equal(key.PublicKey().Marshal(), blob)
		})
		if i < 0 {
			return nil, errors.New("a key that is not a host key of the server")
		}
		data := ssh.Marshal(struct {
			Request   string
			SessionID []byte
			Key       []byte
		}{hostKeysProveRequest, sessionID, blob})
		sig, err := signProof(keys[i], kexAlgorithm, data)
		if err != nil {
			return nil, fmt.Errorf("signing with the host key of type %s: %w", keys[i].PublicKey().Type(), err)
		}
		reply = appendString(reply, ssh.Marshal(sig))
	}
	if reply == nil {
		return nil, errors.New("no keys")
	}
	return reply, nil
}

// signProof signs data with key: with kexAlgorithm if the key can, or
// else with the strongest of its algorithms, which for an RSA key is the
// SHA-2 signature with the longer hash that the server allows.
func signProof(key ssh.Signer, kexAlgorithm string, data []byte) (*ssh.Signature, error) {
	multi, ok := key.(ssh.MultiAlgorithmSigner)
	if !ok {
		return key.Sign(rand.Reader, data)
	}
	algorithms := multi.Algorithms()
	if len(algorithms) == 0 {
		return key.Sign(rand.Reader, data)
	}
	algorithm := algorithms[0]
	for _, preferred := range []string{kexAlgorithm, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256} {
		if slices.Contains(algorithms, preferred) {
			algorithm = preferred
			break
		}
	}
	return multi.SignWithAlgorithm(rand.Reader, data, algorithm)
}
