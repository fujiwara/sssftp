package sssftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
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
	r := newReader(t.Context(), api, "bucket", "key", 1000, func(_ int64, _ int, err error) { closeErr = err })
	if _, err := r.ReadAt(make([]byte, 100), 0); err != nil {
		t.Fatal(err)
	}
	r.TransferError(io.ErrUnexpectedEOF)
	r.Close()
	if !errors.Is(closeErr, sftp.ErrSSHFxConnectionLost) {
		t.Errorf("the download ended with %v, want connection lost", closeErr)
	}

	readErr := errors.New("read failed")
	r = newReader(t.Context(), api, "bucket", "key", 1000, func(_ int64, _ int, err error) { closeErr = err })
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
		if c := len(r.buf); c > maxReadBuffer {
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
	// 8 MiB from 512 KiB before the end of what is buffered: more than
	// the buffer has room for, so room is made, and not at the cost of
	// what the request begins with
	large := make([]byte, 8*1024*1024)
	start := off - 512*1024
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

// The buffer starts small and grows with what is read, to no more than the
// file.
func TestReaderBufferGrows(t *testing.T) {
	const size = 3 * 1024 * 1024
	r, api := newTestReader(t, size)
	defer r.Close()
	buf := make([]byte, 32*1024)
	if _, err := r.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if c := len(r.buf); c != readInitialBuffer {
		t.Errorf("the buffer has %d bytes after the first read, want %d", c, readInitialBuffer)
	}
	got, err := io.ReadAll(io.NewSectionReader(r, 0, size))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, api.data) {
		t.Error("data read differs from the object")
	}
	// io.ReadAll asks for more at once than the buffer has slack for,
	// which makes it larger, but not larger than the file.
	if c := len(r.buf); c < readWindowInitial || c > size {
		t.Errorf("the buffer has %d bytes after the file was read, want %d to %d", c, readWindowInitial, size)
	}
	if api.gets != 1 {
		t.Errorf("GetObject was called %d times, want 1", api.gets)
	}
}

// Requests that arrive as far out of order as the window is large are
// served from one stream, with requests of every size and the ring
// wrapping many times.
func TestReaderOutOfOrderWithinTheWindow(t *testing.T) {
	const size = 40*1024*1024 + 4567
	r, api := newTestReader(t, size)
	defer r.Close()
	rng := rand.New(rand.NewPCG(1, 2))
	// Cut the file into requests, and scramble them within stretches of
	// three quarters of the window, more than the window starts with. The first request stays first: a stream starts
	// near the request that opens it.
	type span struct{ off, n int }
	var spans []span
	for off := 0; off < size; {
		n := min(1+rng.IntN(64*1024), size-off)
		spans = append(spans, span{off, n})
		off += n
	}
	for i := 1; i < len(spans); {
		j := i
		for j < len(spans) && spans[j].off-spans[i].off < 3*readWindow/4 {
			j++
		}
		rng.Shuffle(j-i, func(a, b int) { spans[i+a], spans[i+b] = spans[i+b], spans[i+a] })
		i = j
	}
	got := make([]byte, size)
	for _, s := range spans {
		if n, err := r.ReadAt(got[s.off:s.off+s.n], int64(s.off)); n != s.n || (err != nil && err != io.EOF) {
			t.Fatalf("ReadAt(offset=%d, %d bytes) = %d, %v", s.off, s.n, n, err)
		}
		if c := len(r.buf); c > maxReadBuffer {
			t.Fatalf("the buffer has %d bytes, want at most %d", c, maxReadBuffer)
		}
	}
	if !bytes.Equal(got, api.data) {
		t.Error("data read differs from the object")
	}
	// One stream more than a file read in order: the first request that
	// misses the small window makes it the full one.
	if api.gets != 2 {
		t.Errorf("GetObject was called %d times, want 2", api.gets)
	}
}

// A client that sends its requests in order, which arrive a few requests
// out of order, is served from one stream and the small window.
func TestReaderSmallWindowForRequestsInOrder(t *testing.T) {
	const size, chunk = 24 * 1024 * 1024, 32 * 1024
	r, api := newTestReader(t, size)
	defer r.Close()
	got := make([]byte, size)
	// 48 requests at a time, scrambled: a megabyte and a half out of order
	rng := rand.New(rand.NewPCG(3, 4))
	for base := 0; base < size; base += 48 * chunk {
		order := rng.Perm(48)
		if base == 0 {
			// the first request opens the stream
			i := slices.Index(order, 0)
			order[0], order[i] = order[i], order[0]
		}
		for _, i := range order {
			off := base + i*chunk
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
	if c := len(r.buf); c > readWindowInitial+readSlack {
		t.Errorf("the buffer has %d bytes, want at most %d", c, readWindowInitial+readSlack)
	}
}

// A seek back does not make the window larger: only a request the full
// window would have held does.
func TestReaderSeekKeepsTheSmallWindow(t *testing.T) {
	const size = 32 * 1024 * 1024
	r, _ := newTestReader(t, size)
	defer r.Close()
	buf := make([]byte, 32*1024)
	for off := int64(0); off < 20*1024*1024; off += int64(len(buf)) {
		if _, err := r.ReadAt(buf, off); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.ReadAt(buf, 1000); err != nil {
		t.Fatal(err)
	}
	if r.window != readWindowInitial {
		t.Errorf("the window is %d bytes after a seek back, want %d", r.window, readWindowInitial)
	}
}

// The number of streams a download took is reported when the file is
// closed.
func TestReaderCountsStreams(t *testing.T) {
	api := &fakeGetObjectAPI{data: randomBytes(t, 20*1024*1024)}
	streams := -1
	r := newReader(t.Context(), api, "bucket", "key", int64(len(api.data)), func(_ int64, n int, _ error) { streams = n })
	buf := make([]byte, 1000)
	for _, off := range []int64{0, 1000, 15 * 1024 * 1024, 100} {
		if _, err := r.ReadAt(buf, off); err != nil {
			t.Fatal(err)
		}
	}
	r.Close()
	if streams != 3 {
		t.Errorf("the download is reported with %d streams, want 3", streams)
	}
}

// A request that only the slack of the full buffer would have held makes
// the window grow too, instead of being taken for a seek every time.
func TestReaderGrowsForARequestInTheSlack(t *testing.T) {
	const chunk, batch = 32 * 1024, 130
	const size = 5 * batch * chunk
	r, api := newTestReader(t, size)
	defer r.Close()
	got := make([]byte, size)
	// In every batch the first request, the last, and then the rest: the
	// second one is as far behind the last as the full buffer is large.
	for base := 0; base < size; base += batch * chunk {
		order := []int{0, batch - 1}
		for i := 1; i < batch-1; i++ {
			order = append(order, i)
		}
		for _, i := range order {
			off := base + i*chunk
			if _, err := r.ReadAt(got[off:off+chunk], int64(off)); err != nil {
				t.Fatalf("ReadAt(offset=%d): %v", off, err)
			}
		}
	}
	if !bytes.Equal(got, api.data) {
		t.Error("data read differs from the object")
	}
	if api.gets != 2 {
		t.Errorf("GetObject was called %d times, want 2", api.gets)
	}
}

// When the window grows, the new stream is read up to where the old one
// was, so that requests around that position are not taken for seeks.
func TestReaderGrowthKeepsTheStreamPosition(t *testing.T) {
	const size, chunk = 16 * 1024 * 1024, 32 * 1024
	r, api := newTestReader(t, size)
	defer r.Close()
	buf := make([]byte, chunk)
	read := func(off int64) {
		t.Helper()
		if _, err := r.ReadAt(buf, off); err != nil {
			t.Fatalf("ReadAt(offset=%d): %v", off, err)
		}
		if !bytes.Equal(buf, api.data[off:off+chunk]) {
			t.Fatalf("data read at offset %d differs from the object", off)
		}
	}
	// everything up to 3 MiB but one request, which then comes late
	for off := int64(0); off < 3*1024*1024; off += chunk {
		if off != 2*chunk {
			read(off)
		}
	}
	read(2 * chunk)
	// ahead of where the stream was, within what is read through, and
	// back to where it was
	read(5 * 1024 * 1024)
	read(3 * 1024 * 1024)
	if api.gets != 2 {
		t.Errorf("GetObject was called %d times, want 2", api.gets)
	}
}

// breakingAPI serves ranged reads of one object as streams that break:
// each gives breakAfter bytes and then fails with breakErr, as long as
// breaks are left.
type breakingAPI struct {
	data       []byte
	breakAfter int
	breakErr   error
	breaks     int
	ranges     []int // the offsets asked for
	// conditions are the ETags the streams were asked for with.
	conditions []string
	// onBreak, if set, is called when a stream breaks.
	onBreak func()
}

func (a *breakingAPI) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	var off int
	if _, err := fmt.Sscanf(aws.ToString(in.Range), "bytes=%d-", &off); err != nil {
		return nil, err
	}
	a.ranges = append(a.ranges, off)
	a.conditions = append(a.conditions, aws.ToString(in.IfMatch))
	body := io.Reader(bytes.NewReader(a.data[off:]))
	if a.breaks > 0 {
		a.breaks--
		body = io.MultiReader(io.LimitReader(body, int64(a.breakAfter)), errReader{a.breakErr, a.onBreak})
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(body)}, nil
}

type errReader struct {
	err    error
	before func()
}

func (r errReader) Read([]byte) (int, error) {
	if r.before != nil {
		r.before()
	}
	return 0, r.err
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// A stream that breaks is opened again where it had got to, and the
// download goes on. A read gives up after the streams it may open.
func TestReaderResumesABrokenStream(t *testing.T) {
	const size, chunk = 1 << 20, 32 * 1024
	read := func(t *testing.T, api *breakingAPI, ctx context.Context) ([]byte, int, error) {
		t.Helper()
		var streams int
		var closedErr error
		r := newReader(ctx, api, "bucket", "key", size, func(_ int64, n int, err error) { streams, closedErr = n, err })
		// in requests of the size a client makes
		var got []byte
		var err error
		for off := 0; off < size && err == nil; off += chunk {
			p := make([]byte, chunk)
			var n int
			n, err = r.ReadAt(p, int64(off))
			got = append(got, p[:n]...)
		}
		r.Close()
		if (err == nil) != (closedErr == nil) {
			t.Errorf("the read ended with %v and the download with %v", err, closedErr)
		}
		if streams != len(api.ranges) {
			t.Errorf("%d streams reported, %d asked for", streams, len(api.ranges))
		}
		if !bytes.Equal(got, api.data[:len(got)]) {
			t.Error("data read differs from the object")
		}
		return got, streams, err
	}
	broken := errors.New("connection reset by peer")

	t.Run("once", func(t *testing.T) {
		api := &breakingAPI{data: randomBytes(t, size), breakAfter: 300000, breakErr: broken, breaks: 1}
		got, _, err := read(t, api, t.Context())
		if err != nil || len(got) != size {
			t.Fatalf("read %d bytes, %v", len(got), err)
		}
		if want := []int{0, 300000}; !slices.Equal(api.ranges, want) {
			t.Errorf("streams at %v, want %v", api.ranges, want)
		}
	})
	t.Run("the body ends early without an error", func(t *testing.T) {
		api := &breakingAPI{data: randomBytes(t, size), breakAfter: 300000, breakErr: io.EOF, breaks: 1}
		if got, _, err := read(t, api, t.Context()); err != nil || len(got) != size {
			t.Fatalf("read %d bytes, %v", len(got), err)
		}
	})
	t.Run("again and again, with progress", func(t *testing.T) {
		// Every stream gives more than a request, so every read ends.
		api := &breakingAPI{data: randomBytes(t, size), breakAfter: 3 * chunk, breakErr: broken, breaks: 1 << 30}
		got, streams, err := read(t, api, t.Context())
		if err != nil || len(got) != size {
			t.Fatalf("read %d bytes, %v", len(got), err)
		}
		if streams < size/(3*chunk) {
			t.Errorf("%d streams", streams)
		}
	})
	t.Run("more often than a read tries", func(t *testing.T) {
		// A request needs more than three streams of 100 bytes.
		api := &breakingAPI{data: randomBytes(t, size), breakAfter: 100, breakErr: broken, breaks: 1 << 30}
		got, streams, err := read(t, api, t.Context())
		if !errors.Is(err, sftp.ErrSSHFxFailure) || len(got) != 0 {
			t.Errorf("read %d bytes, %v", len(got), err)
		}
		if want := 1 + streamRetries; streams != want {
			t.Errorf("%d streams, want %d", streams, want)
		}
		if want := []int{0, 100, 200}; !slices.Equal(api.ranges, want) {
			t.Errorf("streams at %v, want %v", api.ranges, want)
		}
	})
	t.Run("by the stall timeout", func(t *testing.T) {
		api := &breakingAPI{data: randomBytes(t, size), breakAfter: 300000, breakErr: timeoutError{}, breaks: 1}
		got, streams, err := read(t, api, t.Context())
		if !errors.Is(err, sftp.ErrSSHFxFailure) || len(got) >= size || streams != 1 {
			t.Errorf("read %d bytes with %d streams, %v", len(got), streams, err)
		}
	})
	t.Run("when the connection has ended", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		api := &breakingAPI{data: randomBytes(t, size), breakAfter: 300000, breakErr: broken, breaks: 1, onBreak: cancel}
		got, streams, err := read(t, api, ctx)
		if err == nil || len(got) >= size || streams != 1 {
			t.Errorf("read %d bytes with %d streams, %v", len(got), streams, err)
		}
	})
}

// replacedAPI answers every GetObject as a storage service does whose
// object is not the one of the condition any more.
type replacedAPI struct{ gets int }

func (a *replacedAPI) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	a.gets++
	return nil, &smithy.GenericAPIError{Code: "PreconditionFailed", Message: "At least one of the pre-conditions you specified did not hold"}
}

// Every stream of a download is asked for on the condition that the
// object is the one whose size was read: the first, one for a read that is
// out of order, and one in place of a stream that broke.
func TestReaderAsksForTheObjectItOpened(t *testing.T) {
	const size, chunk = 12 << 20, 32 * 1024
	api := &breakingAPI{data: randomBytes(t, size), breakAfter: 100000, breakErr: errors.New("connection reset by peer"), breaks: 1}
	r := newReader(t.Context(), api, "bucket", "key", size, nil)
	r.etag = new(`"etag-1"`)
	p := make([]byte, chunk)
	// in order across the break, far ahead, and back to the start
	for _, off := range []int64{0, chunk, 2 * chunk, 3 * chunk, 10 << 20, 0} {
		if _, err := r.ReadAt(p, off); err != nil {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
	r.Close()
	if len(api.conditions) != 4 {
		t.Errorf("%d streams at %v, want 4", len(api.conditions), api.ranges)
	}
	for i, etag := range api.conditions {
		if etag != `"etag-1"` {
			t.Errorf("stream %d at %d was asked for with the condition %q", i, api.ranges[i], etag)
		}
	}

	// Without an ETag there is no condition.
	api = &breakingAPI{data: randomBytes(t, chunk)}
	r = newReader(t.Context(), api, "bucket", "key", chunk, nil)
	if _, err := r.ReadAt(p, 0); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	r.Close()
	if len(api.conditions) != 1 || api.conditions[0] != "" {
		t.Errorf("conditions %q of a download without an ETag", api.conditions)
	}
}

// A read of an object that was replaced fails, and says so.
func TestReaderOfAnObjectThatWasReplaced(t *testing.T) {
	api := &replacedAPI{}
	var closedErr error
	r := newReader(t.Context(), api, "bucket", "key", 1000, func(_ int64, _ int, err error) { closedErr = err })
	r.etag = new(`"etag-1"`)
	n, err := r.ReadAt(make([]byte, 100), 0)
	if n != 0 || !errors.Is(err, sftp.ErrSSHFxFailure) || err.Error() != "the file was replaced while it was read: failure" {
		t.Errorf("read %d bytes, %v", n, err)
	}
	r.Close()
	if closedErr == nil || !strings.Contains(withCause(closedErr).Error(), "PreconditionFailed") {
		t.Errorf("the download ended with %v", closedErr)
	}
	if api.gets != 1 {
		t.Errorf("%d streams were asked for, want 1", api.gets)
	}
}
