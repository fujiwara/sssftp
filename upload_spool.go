package sssftp

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
)

const (
	// spoolChunk is how much of a part is encrypted at once, and so what
	// a part in a file costs in memory: a chunk as it was written and one
	// as it is stored, while the part is filled and while it is sent.
	spoolChunk = 64 << 10
	// spoolThreshold is how large the first part of an upload gets in
	// memory before it is moved to a file. Most files are small, and one
	// that small is not worth a file. The parts after the first are files
	// from their first byte.
	spoolThreshold = 1 << 20
)

// errSpoolChanged is the failure of an upload whose file of a part does
// not hold what was written to it.
var errSpoolChanged = errors.New("sssftp: the file of an upload part is not as it was written")

// spoolFile keeps one part of an upload in a file, for a Server with an
// UploadSpoolDir.
//
// The file is encrypted and authenticated, AES-256-GCM over chunks of
// spoolChunk bytes, with a key made for this part that is never written
// anywhere: a gateway serves several tenants, and their data is not to lie
// readable on its disk, nor to be changed there unnoticed. Each chunk is
// sealed with a nonce of its own and its number, so that chunks cannot be
// exchanged, and the length of the part is kept here, so that the file
// cannot be cut short.
//
// The file has no name once it is made, where the system allows that.
type spoolFile struct {
	f    *os.File
	aead cipher.AEAD
	// named is the name of the file, if it could not be removed while
	// open.
	named string
	// n is the length of the part: what was written.
	n int64
	// sealed is the number of chunks in the file.
	sealed int64
	// plain is the chunk being filled, and stored is where a chunk is
	// sealed. They are released when the part is whole.
	plain, stored []byte
}

func newSpoolFile(dir string) (*spoolFile, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	// a nonce of 96 random bits for each chunk, kept in front of it
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "sssftp-part-*")
	if err != nil {
		return nil, err
	}
	s := &spoolFile{f: f, aead: aead, plain: make([]byte, 0, spoolChunk)}
	if err := os.Remove(f.Name()); err != nil {
		s.named = f.Name()
	}
	return s, nil
}

// storedChunk is the size of a whole chunk in the file.
func (s *spoolFile) storedChunk() int64 { return spoolChunk + int64(s.aead.Overhead()) }

// write appends p to the part.
func (s *spoolFile) write(p []byte) error {
	for len(p) > 0 {
		n := min(spoolChunk-len(s.plain), len(p))
		s.plain = append(s.plain, p[:n]...)
		s.n += int64(n)
		p = p[n:]
		if len(s.plain) == spoolChunk {
			if err := s.seal(); err != nil {
				return err
			}
		}
	}
	return nil
}

// seal writes the chunk being filled to the file.
func (s *spoolFile) seal() error {
	var number [8]byte
	binary.BigEndian.PutUint64(number[:], uint64(s.sealed))
	s.stored = s.aead.Seal(s.stored[:0], nil, s.plain, number[:])
	if _, err := s.f.WriteAt(s.stored, s.sealed*s.storedChunk()); err != nil {
		return err
	}
	s.sealed++
	s.plain = s.plain[:0]
	return nil
}

// body ends the part and returns it for a request to read. A part has one
// body at a time.
func (s *spoolFile) body() (io.ReadSeeker, error) {
	if len(s.plain) > 0 {
		if err := s.seal(); err != nil {
			return nil, err
		}
	}
	s.plain, s.stored = nil, nil
	return &spoolBody{s: s, loaded: -1}, nil
}

// close removes the file.
func (s *spoolFile) close() {
	s.f.Close()
	if s.named != "" {
		os.Remove(s.named)
	}
}

// spoolBody reads a part from its file. It can be read again from any
// offset, as the SDK does for a checksum and for another attempt.
type spoolBody struct {
	s   *spoolFile
	pos int64
	// plain is the chunk with the number loaded, and stored is where a
	// chunk is read from the file.
	loaded        int64
	plain, stored []byte
}

func (b *spoolBody) Read(p []byte) (int, error) {
	if b.pos >= b.s.n {
		return 0, io.EOF
	}
	number := b.pos / spoolChunk
	if number != b.loaded {
		if err := b.load(number); err != nil {
			return 0, err
		}
	}
	n := copy(p, b.plain[b.pos-number*spoolChunk:])
	b.pos += int64(n)
	return n, nil
}

// load reads a chunk from the file and verifies it.
func (b *spoolBody) load(number int64) error {
	b.loaded = -1
	// what the chunk holds is known from the length of the part, and not
	// from the file
	size := min(spoolChunk, b.s.n-number*spoolChunk) + int64(b.s.aead.Overhead())
	if int64(cap(b.stored)) < size {
		b.stored = make([]byte, b.s.storedChunk())
	}
	stored := b.stored[:size]
	if _, err := b.s.f.ReadAt(stored, number*b.s.storedChunk()); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return fmt.Errorf("%w: chunk %d is cut short", errSpoolChanged, number)
		}
		return err
	}
	var aad [8]byte
	binary.BigEndian.PutUint64(aad[:], uint64(number))
	plain, err := b.s.aead.Open(b.plain[:0], nil, stored, aad[:])
	if err != nil {
		return fmt.Errorf("%w: chunk %d", errSpoolChanged, number)
	}
	b.plain, b.loaded = plain, number
	return nil
}

func (b *spoolBody) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += b.pos
	case io.SeekEnd:
		offset += b.s.n
	default:
		return 0, os.ErrInvalid
	}
	if offset < 0 {
		return 0, os.ErrInvalid
	}
	b.pos = offset
	return offset, nil
}

// prepareSpoolDir makes dir if it is not there, for the user of the
// process only, and reports whether parts can be kept in it. A directory
// that others than its owner can use is an error: the parts in it are not
// readable to them, but they can see how many there are and fill the
// disk.
func prepareSpoolDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("sssftp: UploadSpoolDir: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("sssftp: UploadSpoolDir: %w", err)
	}
	// the bits say nothing of who can use a directory on Windows
	if mode := info.Mode().Perm(); mode&0o077 != 0 && runtime.GOOS != "windows" {
		return fmt.Errorf("sssftp: UploadSpoolDir: %s has mode %04o, which lets others than its owner use it; it must be a directory for the gateway only (mode 0700)", dir, mode)
	}
	s, err := newSpoolFile(dir)
	if err != nil {
		return fmt.Errorf("sssftp: UploadSpoolDir: %w", err)
	}
	s.close()
	return nil
}
