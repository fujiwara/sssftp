package sssftp

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/pkg/sftp"
)

// fakeUploadAPI is an in-memory uploadAPI.
type fakeUploadAPI struct {
	mu        sync.Mutex
	objects   map[string][]byte
	parts     map[int32][]byte
	created   int
	completed int
	aborted   int
	puts      int
	// failPart makes UploadPart of that part number fail.
	failPart int32
	// putStarted, if set, is closed when PutObject is called, which then
	// waits for putRelease to be closed.
	putStarted chan struct{}
	putRelease chan struct{}
}

func newFakeUploadAPI() *fakeUploadAPI {
	return &fakeUploadAPI{objects: map[string][]byte{}, parts: map[int32][]byte{}}
}

func (f *fakeUploadAPI) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if f.putStarted != nil {
		close(f.putStarted)
		<-f.putRelease
	}
	b, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	f.objects[*in.Key] = b
	return &s3.PutObjectOutput{}, nil
}

func (f *fakeUploadAPI) CreateMultipartUpload(_ context.Context, _ *s3.CreateMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created++
	return &s3.CreateMultipartUploadOutput{UploadId: new("upload-1")}, nil
}

func (f *fakeUploadAPI) UploadPart(_ context.Context, in *s3.UploadPartInput, _ ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	b, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if *in.PartNumber == f.failPart {
		return nil, errors.New("injected failure")
	}
	f.parts[*in.PartNumber] = b
	return &s3.UploadPartOutput{ETag: new(fmt.Sprintf("etag-%d", *in.PartNumber))}, nil
}

func (f *fakeUploadAPI) CompleteMultipartUpload(_ context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var obj []byte
	for i, p := range in.MultipartUpload.Parts {
		if *p.PartNumber != int32(i+1) {
			return nil, fmt.Errorf("part %d at position %d", *p.PartNumber, i)
		}
		obj = append(obj, f.parts[*p.PartNumber]...)
	}
	f.completed++
	f.objects[*in.Key] = obj
	return &s3.CompleteMultipartUploadOutput{}, nil
}

func (f *fakeUploadAPI) AbortMultipartUpload(_ context.Context, _ *s3.AbortMultipartUploadInput, _ ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aborted++
	return &s3.AbortMultipartUploadOutput{}, nil
}

var testUploadConfig = uploadConfig{partSize: 100, concurrency: 2, reorderLimit: 250}

func newTestUploader(t *testing.T, api *fakeUploadAPI) *uploader {
	t.Helper()
	return newUploader(t.Context(), api, "bucket", "key", testUploadConfig, nil)
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// writeChunks writes data in chunks of size chunk, in the given order of chunk indexes.
func writeChunks(t *testing.T, u *uploader, data []byte, chunk int, order []int) {
	t.Helper()
	for _, i := range order {
		start := i * chunk
		end := min(start+chunk, len(data))
		if _, err := u.WriteAt(data[start:end], int64(start)); err != nil {
			t.Fatalf("WriteAt(offset=%d): %v", start, err)
		}
	}
}

func TestUploaderSizes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		size      int
		wantPuts  int
		wantParts int
	}{
		{"empty", 0, 1, 0},
		{"smaller than a part", 99, 1, 0},
		{"exactly one part", 100, 0, 1},
		{"one part and a byte", 101, 0, 2},
		{"exactly three parts", 300, 0, 3},
		{"several parts and a rest", 1234, 0, 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeUploadAPI()
			u := newTestUploader(t, api)
			data := randomBytes(t, tc.size)
			for off := 0; off < len(data); off += 30 {
				end := min(off+30, len(data))
				if _, err := u.WriteAt(data[off:end], int64(off)); err != nil {
					t.Fatal(err)
				}
			}
			if err := u.Close(); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(api.objects["key"], data) {
				t.Error("uploaded object differs from the data written")
			}
			if api.puts != tc.wantPuts || len(api.parts) != tc.wantParts {
				t.Errorf("puts=%d parts=%d, want puts=%d parts=%d", api.puts, len(api.parts), tc.wantPuts, tc.wantParts)
			}
			if tc.wantParts > 0 && (api.created != 1 || api.completed != 1) {
				t.Errorf("created=%d completed=%d, want 1 and 1", api.created, api.completed)
			}
			if api.aborted != 0 {
				t.Errorf("aborted=%d, want 0", api.aborted)
			}
		})
	}
}

func TestUploaderOutOfOrder(t *testing.T) {
	api := newFakeUploadAPI()
	u := newTestUploader(t, api)
	data := randomBytes(t, 730)
	// 10-byte chunks, each group of 8 written in a scrambled order.
	var order []int
	for base := 0; base < 73; base += 8 {
		for _, i := range []int{3, 1, 7, 0, 2, 6, 5, 4} {
			if base+i < 73 {
				order = append(order, base+i)
			}
		}
	}
	writeChunks(t, u, data, 10, order)
	if err := u.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(api.objects["key"], data) {
		t.Error("uploaded object differs from the data written")
	}
}

func TestUploaderConcurrentWrites(t *testing.T) {
	api := newFakeUploadAPI()
	u := newUploader(t.Context(), api, "bucket", "key", uploadConfig{partSize: 1000, concurrency: 2, reorderLimit: 1 << 20}, nil)
	data := randomBytes(t, 100_000)
	var wg sync.WaitGroup
	for off := 0; off < len(data); off += 100 {
		wg.Go(func() {
			if _, err := u.WriteAt(data[off:off+100], int64(off)); err != nil {
				t.Errorf("WriteAt(offset=%d): %v", off, err)
			}
		})
	}
	wg.Wait()
	if err := u.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(api.objects["key"], data) {
		t.Error("uploaded object differs from the data written")
	}
}

func TestUploaderRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		// write performs writes and returns the first error, from a write or from Close.
		write   func(u *uploader) error
		wantErr error
	}{
		{
			name: "out of order beyond the buffer limit",
			write: func(u *uploader) error {
				for off := int64(10); ; off += 50 {
					if _, err := u.WriteAt(make([]byte, 50), off); err != nil {
						return err
					}
				}
			},
			wantErr: errOutOfOrder,
		},
		{
			name: "overwrite of contiguous data",
			write: func(u *uploader) error {
				if _, err := u.WriteAt(make([]byte, 50), 0); err != nil {
					return err
				}
				_, err := u.WriteAt(make([]byte, 10), 20)
				return err
			},
			wantErr: errOverwrite,
		},
		{
			name: "overwrite of a waiting chunk",
			write: func(u *uploader) error {
				if _, err := u.WriteAt(make([]byte, 10), 50); err != nil {
					return err
				}
				_, err := u.WriteAt(make([]byte, 10), 50)
				return err
			},
			wantErr: errOverwrite,
		},
		{
			name: "resume from the middle",
			write: func(u *uploader) error {
				if _, err := u.WriteAt(make([]byte, 10), 150); err != nil {
					return err
				}
				return u.Close()
			},
			wantErr: errGap,
		},
		{
			name: "gap in the middle",
			write: func(u *uploader) error {
				if _, err := u.WriteAt(make([]byte, 150), 0); err != nil {
					return err
				}
				if _, err := u.WriteAt(make([]byte, 10), 160); err != nil {
					return err
				}
				return u.Close()
			},
			wantErr: errGap,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeUploadAPI()
			u := newTestUploader(t, api)
			err := tc.write(u)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got error %v, want %v", err, tc.wantErr)
			}
			// The error is sticky and nothing is stored.
			if _, err := u.WriteAt([]byte("x"), 0); err == nil {
				t.Error("WriteAt after a failure succeeded")
			}
			u.Close()
			if len(api.objects) != 0 {
				t.Error("an object was stored by a failed upload")
			}
			if api.created != api.aborted {
				t.Errorf("created=%d aborted=%d, want equal", api.created, api.aborted)
			}
		})
	}
}

func TestUploaderPartFailure(t *testing.T) {
	api := newFakeUploadAPI()
	api.failPart = 2
	u := newTestUploader(t, api)
	_, err := u.WriteAt(make([]byte, 350), 0)
	if err == nil {
		err = u.Close()
	}
	if !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Fatalf("got error %v, want an SFTP failure", err)
	}
	u.Close()
	if len(api.objects) != 0 {
		t.Error("an object was stored by a failed upload")
	}
	if api.aborted != 1 {
		t.Errorf("aborted=%d, want 1", api.aborted)
	}
}

func TestUploaderConnectionLost(t *testing.T) {
	for _, size := range []int{50, 250} {
		t.Run(fmt.Sprintf("%d bytes", size), func(t *testing.T) {
			api := newFakeUploadAPI()
			var closeErr error
			u := newUploader(t.Context(), api, "bucket", "key", testUploadConfig, func(_ int64, err error) { closeErr = err })
			if _, err := u.WriteAt(make([]byte, size), 0); err != nil {
				t.Fatal(err)
			}
			u.TransferError(io.ErrUnexpectedEOF)
			if err := u.Close(); err == nil {
				t.Error("Close after a lost connection succeeded")
			}
			if closeErr == nil {
				t.Error("onClose did not receive the error")
			}
			if len(api.objects) != 0 {
				t.Error("an object was stored by an interrupted upload")
			}
			if api.created != api.aborted {
				t.Errorf("created=%d aborted=%d, want equal", api.created, api.aborted)
			}
		})
	}
}

// A close that takes long to complete the upload is a request being served,
// not idleness, so the idle timeout does not cut it off.
func TestUploaderCloseIsNotIdle(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var clock sync.Mutex
	act := newActivity()
	act.now = func() time.Time {
		clock.Lock()
		defer clock.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clock.Lock()
		defer clock.Unlock()
		now = now.Add(d)
	}
	act.last = now

	api := newFakeUploadAPI()
	api.putStarted, api.putRelease = make(chan struct{}), make(chan struct{})
	u := newTestUploader(t, api)
	u.act = act
	if _, err := u.WriteAt([]byte("data"), 0); err != nil {
		t.Fatal(err)
	}

	closed := make(chan error, 1)
	go func() { closed <- u.Close() }()
	<-api.putStarted
	advance(time.Hour)
	if idle := act.idleFor(); idle != 0 {
		t.Errorf("idle for %v while the close is completing the upload, want 0", idle)
	}
	close(api.putRelease)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	// Idleness is counted from the end of the close.
	advance(time.Minute)
	if idle := act.idleFor(); idle != time.Minute {
		t.Errorf("idle for %v after the close, want 1m", idle)
	}
}

func TestUploaderTooLarge(t *testing.T) {
	api := newFakeUploadAPI()
	u := newUploader(t.Context(), api, "bucket", "key", uploadConfig{partSize: 1, concurrency: 2, reorderLimit: 10}, nil)
	var err error
	for off := int64(0); off <= maxParts && err == nil; off++ {
		_, err = u.WriteAt([]byte{0}, off)
	}
	if !errors.Is(err, errTooLarge) {
		t.Fatalf("got error %v, want %v", err, errTooLarge)
	}
}

// The buffer of the first part grows with what is written, so that a small
// file does not take the memory of a whole part.
func TestUploaderFirstPartGrows(t *testing.T) {
	const partSize = 4 * firstPartInitialSize
	cfg := uploadConfig{partSize: partSize, concurrency: 2, reorderLimit: partSize}
	// partCap reports the capacity of the part being filled.
	partCap := func(u *uploader) int {
		u.mu.Lock()
		defer u.mu.Unlock()
		return cap(u.part)
	}
	// write sends data in chunks whose size does not divide the capacities.
	write := func(t *testing.T, u *uploader, data []byte, from int) {
		t.Helper()
		const chunk = 30_001
		for off := from; off < len(data); off += chunk {
			if _, err := u.WriteAt(data[off:min(off+chunk, len(data))], int64(off)); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("a small file", func(t *testing.T) {
		api := newFakeUploadAPI()
		u := newUploader(t.Context(), api, "bucket", "key", cfg, nil)
		data := randomBytes(t, 1000)
		write(t, u, data, 0)
		if got := partCap(u); got != firstPartInitialSize {
			t.Errorf("the buffer of a file of 1000 bytes has a capacity of %d, want %d", got, firstPartInitialSize)
		}
		if err := u.Close(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(api.objects["key"], data) {
			t.Error("uploaded object differs from the data written")
		}
	})

	t.Run("a file of less than a part", func(t *testing.T) {
		api := newFakeUploadAPI()
		u := newUploader(t.Context(), api, "bucket", "key", cfg, nil)
		data := randomBytes(t, firstPartInitialSize+firstPartInitialSize/2)
		write(t, u, data, 0)
		if got := partCap(u); got < len(data) || got >= partSize {
			t.Errorf("the buffer of a file of %d bytes has a capacity of %d, want less than a part of %d", len(data), got, partSize)
		}
		if err := u.Close(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(api.objects["key"], data) || api.puts != 1 {
			t.Errorf("puts=%d, or the object differs from the data written", api.puts)
		}
	})

	t.Run("a file of several parts", func(t *testing.T) {
		api := newFakeUploadAPI()
		u := newUploader(t.Context(), api, "bucket", "key", cfg, nil)
		data := randomBytes(t, 2*partSize+partSize/2)
		// into the second part, which is allocated whole
		middle := partSize + 30_001
		write(t, u, data[:middle], 0)
		if got := partCap(u); got != partSize {
			t.Errorf("the buffer of the second part has a capacity of %d, want %d", got, partSize)
		}
		write(t, u, data, middle)
		if err := u.Close(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(api.objects["key"], data) || len(api.parts) != 3 {
			t.Errorf("parts=%d, or the object differs from the data written", len(api.parts))
		}
		for num, part := range api.parts {
			if want := min(partSize, len(data)-int(num-1)*partSize); len(part) != want {
				t.Errorf("part %d has %d bytes, want %d", num, len(part), want)
			}
		}
	})

	// A part smaller than the initial capacity is not given more than it needs.
	t.Run("parts smaller than the initial capacity", func(t *testing.T) {
		api := newFakeUploadAPI()
		u := newTestUploader(t, api)
		if _, err := u.WriteAt([]byte("x"), 0); err != nil {
			t.Fatal(err)
		}
		if got := partCap(u); got != testUploadConfig.partSize {
			t.Errorf("the buffer has a capacity of %d, want the part size of %d", got, testUploadConfig.partSize)
		}
	})
}

// HeadObject is asked only after a completion that was answered
// NoSuchUpload, which this storage service does not do.
func (f *fakeUploadAPI) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return nil, errors.New("HeadObject was not expected")
}
