package sssftp

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/pkg/sftp"
)

// stored returns the file of a part as it is on the disk.
func (s *spoolFile) storedBytes(t *testing.T) []byte {
	t.Helper()
	info, err := s.f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, info.Size())
	if _, err := s.f.ReadAt(b, 0); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	return b
}

func writeSpool(t *testing.T, dir string, data []byte, write int) (*spoolFile, io.ReadSeeker) {
	t.Helper()
	s, err := newSpoolFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	for off := 0; off < len(data); off += write {
		if err := s.write(data[off:min(off+write, len(data))]); err != nil {
			t.Fatal(err)
		}
	}
	body, err := s.body()
	if err != nil {
		t.Fatal(err)
	}
	return s, body
}

// A part comes back from its file as it was written, whole and from any
// offset, whatever its size is next to that of a chunk.
func TestSpoolFile(t *testing.T) {
	dir := t.TempDir()
	for _, size := range []int{1, spoolChunk - 1, spoolChunk, spoolChunk + 1, 3 * spoolChunk, 5*spoolChunk + 12345} {
		data := randomBytes(t, size)
		s, body := writeSpool(t, dir, data, 32768)
		for range 2 {
			got, err := io.ReadAll(body)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("size %d: read back %d bytes, %v", size, len(got), err)
			}
			if _, err := body.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}
		}
		for _, off := range []int{1, spoolChunk - 1, spoolChunk, spoolChunk + 1, size - 1, size} {
			if off < 0 || off > size {
				continue
			}
			if _, err := body.Seek(int64(off-size), io.SeekEnd); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(body)
			if err != nil || !bytes.Equal(got, data[off:]) {
				t.Errorf("size %d from %d: %d bytes, %v", size, off, len(got), err)
			}
		}
		// Nothing of it is in the file.
		stored := s.storedBytes(t)
		if len(stored) < size {
			t.Errorf("size %d: the file has %d bytes", size, len(stored))
		}
		if probe := data[:min(16, size)]; size >= 16 && bytes.Contains(stored, probe) {
			t.Errorf("size %d: the file has the data as it was written", size)
		}
	}
	// The files have no names.
	if runtimeRemovesOpenFiles() {
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("%d files have a name in the directory", len(entries))
		}
	}
}

// runtimeRemovesOpenFiles reports whether a file that is open can be
// removed here.
func runtimeRemovesOpenFiles() bool { return os.PathSeparator == '/' }

// Two parts with the same content are not the same on the disk: each has
// a key of its own.
func TestSpoolFileKeys(t *testing.T) {
	data := randomBytes(t, 1000)
	a, _ := writeSpool(t, t.TempDir(), data, 1000)
	b, _ := writeSpool(t, t.TempDir(), data, 1000)
	if bytes.Equal(a.storedBytes(t), b.storedBytes(t)) {
		t.Error("two files of the same data are the same")
	}
}

// A file that is not what was written fails the read: a byte that was
// changed, chunks that were exchanged, a file that was cut short, and one
// chunk put in place of another.
func TestSpoolFileThatWasChanged(t *testing.T) {
	const size = 3*spoolChunk + 1000
	for name, change := range map[string]func(t *testing.T, s *spoolFile){
		"a byte of the data": func(t *testing.T, s *spoolFile) {
			var b [1]byte
			s.f.ReadAt(b[:], s.storedChunk()+100)
			b[0] ^= 1
			s.f.WriteAt(b[:], s.storedChunk()+100)
		},
		"the last byte": func(t *testing.T, s *spoolFile) {
			stored := s.storedBytes(t)
			s.f.WriteAt([]byte{stored[len(stored)-1] ^ 0x80}, int64(len(stored)-1))
		},
		"two chunks exchanged": func(t *testing.T, s *spoolFile) {
			stored := s.storedBytes(t)
			n := s.storedChunk()
			s.f.WriteAt(stored[n:2*n], 0)
			s.f.WriteAt(stored[:n], n)
		},
		"cut short": func(t *testing.T, s *spoolFile) {
			if err := s.f.Truncate(2 * s.storedChunk()); err != nil {
				t.Fatal(err)
			}
		},
		"cut short within a chunk": func(t *testing.T, s *spoolFile) {
			if err := s.f.Truncate(3*s.storedChunk() + 10); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			data := randomBytes(t, size)
			s, body := writeSpool(t, t.TempDir(), data, 32768)
			change(t, s)
			got, err := io.ReadAll(body)
			if !errors.Is(err, errSpoolChanged) {
				t.Errorf("read %d bytes, %v", len(got), err)
			}
			// what was read before the change is of the part
			if !bytes.Equal(got, data[:len(got)]) {
				t.Error("data was read that was not written")
			}
		})
	}
}

func spoolConfig(t *testing.T, partSize, threshold int) uploadConfig {
	return uploadConfig{partSize: partSize, concurrency: 2, reorderLimit: partSize, spoolDir: t.TempDir(), spoolThreshold: threshold}
}

// An upload with a directory for its parts stores what was written, as
// one object or in parts, and holds the parts in files: the first one
// from the threshold on.
func TestUploaderWithPartsInFiles(t *testing.T) {
	const partSize, threshold = 300_000, 100_000
	for name, size := range map[string]int{
		"a file below the threshold": threshold,
		"a file below a part":        partSize - 1,
		"a file of one part":         partSize,
		"a file of several parts":    3*partSize + 4567,
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeUploadAPI()
			u := newUploader(t.Context(), api, "bucket", "key", spoolConfig(t, partSize, threshold), nil)
			data := randomBytes(t, size)
			inFile := false
			for off := 0; off < size; off += 30_001 {
				if _, err := u.WriteAt(data[off:min(off+30_001, size)], int64(off)); err != nil {
					t.Fatal(err)
				}
				u.mu.Lock()
				inFile = inFile || u.partFile != nil
				if u.partFile == nil && u.partNum > 0 && u.partOpen {
					t.Error("a part after the first is in memory")
				}
				if len(u.part) > threshold {
					t.Errorf("%d bytes of a part are in memory, above the threshold of %d", len(u.part), threshold)
				}
				u.mu.Unlock()
			}
			if err := u.Close(); err != nil {
				t.Fatal(err)
			}
			if got := api.objects["key"]; !bytes.Equal(got, data) {
				t.Errorf("%d bytes are stored that are not the %d written", len(got), size)
			}
			if want := size > threshold; inFile != want {
				t.Errorf("a part was in a file: %v, want %v", inFile, want)
			}
			if n := u.spoolOpen.Load(); n != 0 {
				t.Errorf("%d files are open after the close", n)
			}
		})
	}
}

// An upload that fails leaves no file open.
func TestUploaderWithPartsInFilesThatFails(t *testing.T) {
	api := newFakeUploadAPI()
	u := newUploader(t.Context(), api, "bucket", "key", spoolConfig(t, 100_000, 10_000), nil)
	data := randomBytes(t, 250_000)
	if _, err := u.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	// a write over what was written
	if _, err := u.WriteAt(data[:10], 0); err == nil {
		t.Fatal("no error")
	}
	u.Close()
	if n := u.spoolOpen.Load(); n != 0 {
		t.Errorf("%d files are open after the upload has failed", n)
	}
	if api.aborted != 1 {
		t.Errorf("%d aborts, want 1", api.aborted)
	}
}

// A part that cannot be written to its directory fails the upload, and
// the client is not told where the directory is.
func TestUploaderWithoutASpoolDirectory(t *testing.T) {
	cfg := spoolConfig(t, 100_000, 10_000)
	cfg.spoolDir = filepath.Join(cfg.spoolDir, "missing")
	var closedErr error
	u := newUploader(t.Context(), newFakeUploadAPI(), "bucket", "key", cfg, func(_ int64, err error) { closedErr = err })
	_, err := u.WriteAt(randomBytes(t, 50_000), 0)
	if !errors.Is(err, sftp.ErrSSHFxFailure) || err.Error() != "the upload could not be buffered: failure" {
		t.Errorf("the write failed with %v", err)
	}
	u.Close()
	if closedErr == nil || !strings.Contains(withCause(closedErr).Error(), "missing") {
		t.Errorf("the upload ended with %v", closedErr)
	}
}

func TestPrepareSpoolDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	check := func(dir string) {
		t.Helper()
		if err := prepareSpoolDir(dir); err != nil {
			t.Fatal(err)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("the check left %d files", len(entries))
		}
	}
	check(dir)

	// a directory that is not there is made, for the owner only
	made := filepath.Join(dir, "a", "b")
	check(made)
	for _, d := range []string{made, filepath.Dir(made)} {
		info, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
			t.Errorf("%s was made with mode %o", d, info.Mode().Perm())
		}
	}

	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{file, filepath.Join(file, "below")} {
		if err := prepareSpoolDir(d); err == nil {
			t.Errorf("no error for %s, which cannot be a directory", d)
		}
	}

	if runtime.GOOS == "windows" {
		return
	}
	// one that only its owner can use, and in which this process cannot
	// write, is refused at the start and not at the first upload
	if os.Geteuid() != 0 {
		closed := filepath.Join(dir, "closed")
		if err := os.Mkdir(closed, 0o500); err != nil {
			t.Fatal(err)
		}
		if err := prepareSpoolDir(closed); err == nil {
			t.Error("no error for a directory in which no file can be made")
		}
	}

	// one that is there and open to others is refused, and left as it is
	shared := filepath.Join(dir, "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0o750, 0o701, 0o777 | os.ModeSticky} {
		if err := os.Chmod(shared, mode); err != nil {
			t.Fatal(err)
		}
		err := prepareSpoolDir(shared)
		if err == nil || !strings.Contains(err.Error(), "others") {
			t.Errorf("mode %v: %v", mode, err)
		}
		if info, _ := os.Stat(shared); info.Mode().Perm() != mode.Perm() {
			t.Errorf("mode %v was changed to %v", mode, info.Mode())
		}
	}
}
