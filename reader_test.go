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
