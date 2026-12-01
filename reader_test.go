package sssftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/pkg/sftp"
)

// fakeGetObjectAPI serves ranged reads of one object and counts requests.
type fakeGetObjectAPI struct {
	data []byte
	gets int
}

func (f *fakeGetObjectAPI) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	var off int
	if _, err := fmt.Sscanf(aws.ToString(in.Range), "bytes=%d-", &off); err != nil {
		return nil, err
	}
	f.gets++
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(f.data[off:]))}, nil
}

func newTestReader(t *testing.T, size int) (*reader, *fakeGetObjectAPI) {
	t.Helper()
	api := &fakeGetObjectAPI{data: randomBytes(t, size)}
	return newReader(t.Context(), api, "bucket", "key", int64(size), nil), api
}

func TestReaderSequential(t *testing.T) {
	const size = 10*1024*1024 + 123
	r, api := newTestReader(t, size)
	defer r.Close()
	got, err := io.ReadAll(io.NewSectionReader(r, 0, size))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, api.data) {
		t.Error("data read differs from the object")
	}
	if api.gets != 1 {
		t.Errorf("GetObject was called %d times, want 1", api.gets)
	}
}

func TestReaderOutOfOrder(t *testing.T) {
	const size, chunk = 12 * 1024 * 1024, 32 * 1024
	r, api := newTestReader(t, size)
	defer r.Close()
	got := make([]byte, size)
	// Chunks in groups of 8, each group read in a scrambled order.
	for base := 0; base < size; base += 8 * chunk {
		for _, i := range []int{3, 1, 7, 0, 2, 6, 5, 4} {
			off := base + i*chunk
			if off >= size {
				continue
			}
			if _, err := r.ReadAt(got[off:off+chunk], int64(off)); err != nil {
				t.Fatalf("ReadAt(offset=%d): %v", off, err)
			}
		}
	}
	if !bytes.Equal(got, api.data) {
		t.Error("data read differs from the object")
	}
	if api.gets != 1 {
		t.Errorf("GetObject was called %d times, want 1", api.gets)
	}
}

func TestReaderSeek(t *testing.T) {
	const size = 20 * 1024 * 1024
	r, api := newTestReader(t, size)
	defer r.Close()
	buf := make([]byte, 1000)
	for _, off := range []int64{0, 15 * 1024 * 1024, 100, 19 * 1024 * 1024} {
		if _, err := r.ReadAt(buf, off); err != nil {
			t.Fatalf("ReadAt(offset=%d): %v", off, err)
		}
		if !bytes.Equal(buf, api.data[off:off+1000]) {
			t.Errorf("data read at offset %d differs from the object", off)
		}
	}
	if api.gets != 4 {
		t.Errorf("GetObject was called %d times, want 4", api.gets)
	}
}

func TestReaderEOF(t *testing.T) {
	r, api := newTestReader(t, 100)
	defer r.Close()
	buf := make([]byte, 60)
	if n, err := r.ReadAt(buf, 0); n != 60 || err != nil {
		t.Errorf("ReadAt(0) = %d, %v, want 60, nil", n, err)
	}
	n, err := r.ReadAt(buf, 60)
	if n != 40 || err != io.EOF {
		t.Errorf("ReadAt(60) = %d, %v, want 40, EOF", n, err)
	}
	if !bytes.Equal(buf[:n], api.data[60:]) {
		t.Error("data read at the end differs from the object")
	}
	if n, err := r.ReadAt(buf, 100); n != 0 || err != io.EOF {
		t.Errorf("ReadAt(100) = %d, %v, want 0, EOF", n, err)
	}
}

// A download whose connection ends before the file is closed is reported
// as interrupted, and an earlier error of a read is kept.
func TestReaderTransferError(t *testing.T) {
	api := &fakeGetObjectAPI{data: randomBytes(t, 1000)}
	var closeErr error
	r := newReader(t.Context(), api, "bucket", "key", 1000, func(_ int64, err error) { closeErr = err })
	if _, err := r.ReadAt(make([]byte, 100), 0); err != nil {
		t.Fatal(err)
	}
	r.TransferError(io.ErrUnexpectedEOF)
	r.Close()
	if !errors.Is(closeErr, sftp.ErrSSHFxConnectionLost) {
		t.Errorf("the download ended with %v, want connection lost", closeErr)
	}

	readErr := errors.New("read failed")
	r = newReader(t.Context(), api, "bucket", "key", 1000, func(_ int64, err error) { closeErr = err })
	r.mu.Lock()
	r.failed(readErr)
	r.mu.Unlock()
	r.TransferError(io.ErrUnexpectedEOF)
	r.Close()
	if closeErr != readErr {
		t.Errorf("the download ended with %v, want the first error", closeErr)
	}
}

// The buffer of an open file stays within its bound whatever the pattern
// of reads: sequential, out of order, skipping ahead as far as is served
// from the same stream, and seeking.
func TestReaderBufferIsBounded(t *testing.T) {
	const size = 64 * 1024 * 1024
	r, api := newTestReader(t, size)
	defer r.Close()
	buf := make([]byte, 32*1024)
	check := func(what string, off int64) {
		t.Helper()
		if _, err := r.ReadAt(buf, off); err != nil {
			t.Fatalf("%s: ReadAt(offset=%d): %v", what, off, err)
		}
		if !bytes.Equal(buf, api.data[off:off+int64(len(buf))]) {
			t.Fatalf("%s: data read at offset %d differs from the object", what, off)
		}
		if c := cap(r.buf); c > maxReadBuffer {
			t.Fatalf("%s: the buffer has %d bytes of capacity after a read at offset %d, want at most %d", what, c, off, maxReadBuffer)
		}
	}
	var off int64
	for ; off < 10*1024*1024; off += int64(len(buf)) {
		check("sequential", off)
	}
	// Skips ahead of just under the limit, each after the buffer has
	// filled up again.
	for range 4 {
		off += readSkipLimit - 1
		check("skip ahead", off)
		for range 150 {
			off += int64(len(buf))
			check("after a skip", off)
		}
	}
	gets := api.gets
	check("seek back", 1000)
	check("seek ahead", size-int64(len(buf)))
	if api.gets != gets+2 {
		t.Errorf("GetObject was called %d times for two seeks, want 2", api.gets-gets)
	}
	if gets != 1 {
		t.Errorf("GetObject was called %d times for sequential reads and skips, want 1", gets)
	}
}

// A request larger than the window that begins in what is buffered and
// ends beyond it is served whole.
func TestReaderLargeRequestAcrossTheBuffer(t *testing.T) {
	const size = 32 * 1024 * 1024
	r, api := newTestReader(t, size)
	defer r.Close()
	small := make([]byte, 32*1024)
	// fill the buffer to its usual size
	var off int64
	for ; off < 7*1024*1024; off += int64(len(small)) {
		if _, err := r.ReadAt(small, off); err != nil {
			t.Fatal(err)
		}
	}
	// 8 MiB from 5 MiB before the end of what is buffered: more than the
	// buffer has room for, so room is made, and not at the cost of the
	// 5 MiB the request begins with
	large := make([]byte, 8*1024*1024)
	start := off - 5*1024*1024
	if _, err := r.ReadAt(large, start); err != nil {
		t.Fatalf("ReadAt(offset=%d, %d bytes): %v", start, len(large), err)
	}
	if !bytes.Equal(large, api.data[start:start+int64(len(large))]) {
		t.Error("data of the large request differs from the object")
	}
	if api.gets != 1 {
		t.Errorf("GetObject was called %d times, want 1", api.gets)
	}
}

func TestReaderEmpty(t *testing.T) {
	r, api := newTestReader(t, 0)
	defer r.Close()
	if n, err := r.ReadAt(make([]byte, 10), 0); n != 0 || err != io.EOF {
		t.Errorf("ReadAt(0) = %d, %v, want 0, EOF", n, err)
	}
	if api.gets != 0 {
		t.Errorf("GetObject was called %d times, want 0", api.gets)
	}
}
