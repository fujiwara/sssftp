package sssftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/pkg/sftp"
)

// strictGetAPI serves ranged reads of one object as streams that give their
// data in pieces, fail where they are told to, and have to be closed. It
// records what a reader does that it must not.
type strictGetAPI struct {
	data []byte
	// failGet is the number of the GetObject call that fails (from 1), or
	// zero. failBodyAt is how many bytes each stream gives before it
	// fails, or zero for streams that do not fail.
	failGet    int
	failBodyAt int
	// pieces are the sizes the streams give their data in, in turn.
	pieces []int

	mu         sync.Mutex
	gets       int
	open       int
	violations []string
	failed     bool // whether a failure was injected
}

func (a *strictGetAPI) violate(format string, args ...any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.violations = append(a.violations, fmt.Sprintf(format, args...))
}

func (a *strictGetAPI) GetObject(ctx context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	var off int
	if _, err := fmt.Sscanf(aws.ToString(in.Range), "bytes=%d-", &off); err != nil {
		a.violate("a range the storage service does not understand: %q", aws.ToString(in.Range))
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gets++
	if err := ctx.Err(); err != nil {
		a.failed = true
		return nil, err
	}
	if off < 0 || off >= len(a.data) {
		a.violations = append(a.violations, fmt.Sprintf("a stream was asked for from offset %d of an object of %d bytes", off, len(a.data)))
		return nil, errors.New("InvalidRange")
	}
	if a.gets == a.failGet {
		a.failed = true
		return nil, errors.New("injected failure of GetObject")
	}
	if a.open > 0 {
		a.violations = append(a.violations, "a stream was opened while another was open")
	}
	a.open++
	return &s3.GetObjectOutput{Body: &strictBody{api: a, ctx: ctx, rest: a.data[off:], failAt: a.failBodyAt}}, nil
}

// strictBody is the stream of a GetObject.
type strictBody struct {
	api    *strictGetAPI
	ctx    context.Context
	rest   []byte
	given  int
	failAt int
	closed atomic.Bool
	turn   int
}

func (b *strictBody) Read(p []byte) (int, error) {
	if b.closed.Load() {
		b.api.violate("a stream was read after it was closed")
		return 0, errors.New("read of a closed stream")
	}
	if err := b.ctx.Err(); err != nil {
		b.api.mu.Lock()
		b.api.failed = true
		b.api.mu.Unlock()
		return 0, err
	}
	if len(b.rest) == 0 {
		return 0, io.EOF
	}
	n := min(len(p), len(b.rest))
	if pieces := b.api.pieces; len(pieces) > 0 {
		n = min(n, 1+pieces[b.turn%len(pieces)])
		b.turn++
	}
	if b.failAt > 0 && b.given+n > b.failAt {
		n = b.failAt - b.given
		if n <= 0 {
			b.api.mu.Lock()
			b.api.failed = true
			b.api.mu.Unlock()
			return 0, errors.New("injected failure of the stream")
		}
	}
	copy(p, b.rest[:n])
	b.rest = b.rest[n:]
	b.given += n
	return n, nil
}

func (b *strictBody) Close() error {
	if b.closed.Swap(true) {
		b.api.violate("a stream was closed twice")
		return nil
	}
	b.api.mu.Lock()
	b.api.open--
	b.api.mu.Unlock()
	return nil
}

// readScenario is one run of a reader, made from the bytes of a fuzz
// input.
type readScenario struct {
	sz    readSizes
	api   *strictGetAPI
	reads []readRequest
	// workers is the number of goroutines that make the reads.
	workers int
	// closeAt, if not negative, is the read before which the file is
	// closed. lost says that the connection ended before the close.
	closeAt int
	lost    bool
	closes  int
	// orderly is set if the reads are made by one goroutine and none is
	// further behind the newest byte read than behindMost, the first
	// being at offset zero: the number of streams such a pattern may
	// take is known.
	orderly    bool
	behindMost int64
	skips      int // reads further ahead than is read through
}

type readRequest struct {
	off, n int
}

func newReadScenario(c *chooser) *readScenario {
	w0 := int64(32 + c.n(200))
	s := &readScenario{
		sz: readSizes{
			windowInitial: w0,
			window:        w0 * int64(2+c.n(2)),
			behind:        w0 / int64(2+c.n(6)),
			slack:         int64(8 + c.n(24)),
			initialBuffer: int64(8 + c.n(24)),
		},
		workers: 1,
		closeAt: -1,
		closes:  1,
		api:     &strictGetAPI{},
	}
	// from half the window to twice: the reader has to be right with
	// any, though it is run with the two equal
	s.sz.skipLimit = s.sz.window * int64(1+c.n(4)) / 2
	size := c.n(int(s.sz.window) * 12)
	if c.oneIn(10) {
		size = c.n(int(s.sz.initialBuffer) * 2) // a small file
	}
	s.api.data = make([]byte, size)
	for i := range s.api.data {
		s.api.data[i] = byte(i*131 + i>>8 + 7)
	}

	// The file from its start, in requests of about one size, as a
	// client asks for it.
	chunk := 1 + c.n(int(s.sz.slack))
	for off := 0; off < size+chunk; off += chunk {
		s.reads = append(s.reads, readRequest{off, chunk})
	}
	s.orderly = true
	switch c.n(8) {
	case 1, 2: // out of order within the window a file starts with
		s.disorder(c, s.sz.windowInitial-int64(chunk))
	case 3: // within the full window
		s.disorder(c, s.sz.window-int64(chunk))
	case 4: // anywhere
		for i := range s.reads {
			j := c.n(len(s.reads))
			s.reads[i], s.reads[j] = s.reads[j], s.reads[i]
		}
		s.orderly = false
	case 5: // with a part of the file left out
		if len(s.reads) > 2 {
			i := 1 + c.n(len(s.reads)-1)
			j := min(len(s.reads), i+1+c.n(len(s.reads)))
			s.reads = append(s.reads[:i], s.reads[j:]...)
		}
	}
	// Requests of other sizes: none at all, larger than the buffer has
	// room for besides the window, and past the end.
	for range c.n(4) {
		if len(s.reads) == 0 {
			break
		}
		i := c.n(len(s.reads))
		switch c.n(3) {
		case 0:
			s.reads[i].n = 0
		case 1:
			s.reads[i].n = int(s.sz.slack) + c.n(int(s.sz.window)*2)
			s.orderly = false
		case 2:
			s.reads[i].off = size + c.n(100)
			s.orderly = false
		}
	}
	if s.orderly {
		s.measure()
	}
	if c.oneIn(3) {
		s.workers = 2 + c.n(7)
		s.orderly = false
	}

	// What the storage service does.
	switch c.n(10) {
	case 1:
		s.api.failGet = 1 + c.n(3)
	case 2:
		s.api.failBodyAt = 1 + c.n(size+1)
	}
	for range c.n(5) {
		s.api.pieces = append(s.api.pieces, c.n(int(s.sz.slack)*2))
	}
	// What the client does.
	if c.oneIn(6) {
		s.closeAt = c.n(len(s.reads) + 1)
		s.lost = c.oneIn(2)
	}
	if c.oneIn(8) {
		s.closes = 2
	}
	return s
}

// disorder moves reads ahead of the ones before them, by no more than
// within bytes.
func (s *readScenario) disorder(c *chooser, within int64) {
	for i := 1; i < len(s.reads); i++ {
		j := i - c.n(8)
		// the first read stays first: it is where the stream begins
		if j < 1 || j == i || int64(s.reads[i].off+s.reads[i].n-s.reads[j].off) > within {
			continue
		}
		moved := s.reads[i]
		copy(s.reads[j+1:i+1], s.reads[j:i])
		s.reads[j] = moved
	}
}

// measure sets how far behind the newest byte the reads get, and how many
// are too far ahead to be read through.
func (s *readScenario) measure() {
	size := int64(len(s.api.data))
	var pos int64 // the newest byte read so far
	for i, r := range s.reads {
		off, end := int64(r.off), min(int64(r.off+r.n), size)
		if off >= size {
			continue
		}
		if i > 0 && off > pos+s.sz.skipLimit {
			s.skips++
		}
		s.behindMost = max(s.behindMost, pos-off)
		pos = max(pos, end)
	}
	if len(s.reads) > 0 && s.reads[0].off != 0 {
		s.orderly = false
	}
	// A read too far ahead starts a stream there, and a read that then
	// comes for what lies before it is a seek back: reads that do both
	// are no order the reader is made for.
	if s.skips > 0 && s.behindMost > 0 {
		s.orderly = false
	}
}

// run makes the reads and closes the file, and checks what was read and
// what is left.
func (s *readScenario) run(t *testing.T) {
	api, data := s.api, s.api.data
	size := int64(len(data))
	var (
		closeCalls            atomic.Int32
		closedServed          int64
		closedStreams         int
		closedErr             error
		served                atomic.Int64
		readFailed            atomic.Bool
		closing, closed       atomic.Bool  // the close has begun, and has returned
		largest               atomic.Int64 // the largest request so far
		grewBeyondFirstWindow atomic.Bool
	)
	r := newReader(t.Context(), api, "bucket", "key", size, func(n int64, streams int, err error) {
		closeCalls.Add(1)
		closedServed, closedStreams, closedErr = n, streams, err
	})
	r.sz, r.window = s.sz, s.sz.windowInitial

	read := func(req readRequest) {
		wasClosed := closed.Load()
		for {
			old := largest.Load()
			if int64(req.n) <= old || largest.CompareAndSwap(old, int64(req.n)) {
				break
			}
		}
		p := bytes.Repeat([]byte{0xEE}, req.n)
		n, err := r.ReadAt(p, int64(req.off))
		want := int(max(0, min(int64(req.off+req.n), size)-int64(req.off)))
		switch {
		case err != nil && err != io.EOF:
			if n != 0 {
				t.Errorf("a read that failed with %v reported %d bytes", err, n)
			}
			// Refused because the file is closed: no failure of the
			// transfer, and right only once the close has begun. Any
			// other error is one, and needs a cause, which is looked
			// for at the end.
			if errors.Is(err, errClosed) {
				if !closing.Load() {
					t.Error("a read was refused as on a closed file, and the file is open")
				}
				return
			}
			readFailed.Store(true)
			return
		case wasClosed:
			t.Errorf("a read after the close gave %d bytes, %v", n, err)
		case n != want:
			t.Errorf("a read of %d bytes at %d of %d gave %d bytes", req.n, req.off, size, n)
		case !bytes.Equal(p[:n], data[min(int64(req.off), size):min(int64(req.off), size)+int64(n)]):
			t.Errorf("a read of %d bytes at %d gave other bytes than the object has there", req.n, req.off)
		case (err == io.EOF) != (n < req.n || int64(req.off) >= size):
			t.Errorf("a read of %d bytes at %d of %d gave %d bytes and the error %v", req.n, req.off, size, n, err)
		}
		served.Add(int64(n))
		for _, b := range p[n:] {
			if b != 0xEE {
				t.Errorf("a read of %d bytes at %d changed the buffer beyond the %d it gave", req.n, req.off, n)
				break
			}
		}
		// The buffer stays within its bound: the window, and the slack or
		// the largest request if that is more, and never more than the
		// object.
		r.mu.Lock()
		bound := min(size, r.sz.window+max(r.sz.slack, largest.Load()))
		if int64(len(r.buf)) > bound {
			t.Errorf("the buffer has %d bytes, more than its bound of %d", len(r.buf), bound)
		}
		if r.window != r.sz.windowInitial {
			grewBeyondFirstWindow.Store(true)
		}
		r.mu.Unlock()
	}
	closeFile := func() {
		if s.lost {
			r.TransferError(io.ErrUnexpectedEOF)
		}
		closing.Store(true)
		if err := r.Close(); err != nil {
			t.Errorf("the close failed: %v", err)
		}
		closed.Store(true)
	}

	if s.workers == 1 {
		for i, req := range s.reads {
			if i == s.closeAt {
				closeFile()
			}
			read(req)
		}
	} else {
		queue := make(chan readRequest)
		var wg sync.WaitGroup
		for range s.workers {
			wg.Go(func() {
				for req := range queue {
					read(req)
				}
			})
		}
		for i, req := range s.reads {
			if i == s.closeAt {
				closeFile()
			}
			queue <- req
		}
		close(queue)
		wg.Wait()
	}
	if !closed.Load() {
		closeFile()
	}
	for range s.closes - 1 {
		if err := r.Close(); err != nil {
			t.Errorf("the second close failed: %v", err)
		}
	}
	if _, err := r.ReadAt(make([]byte, 1), 0); !errors.Is(err, errClosed) {
		t.Errorf("a read after the close ended with %v, want that the file is closed", err)
	}

	// --- what must hold, whatever happened
	api.mu.Lock()
	defer api.mu.Unlock()
	for _, v := range api.violations {
		t.Errorf("the storage service was misused: %s", v)
	}
	if api.open != 0 {
		t.Errorf("%d streams are left open after the close", api.open)
	}
	if n := closeCalls.Load(); n != 1 {
		t.Errorf("the end of the download was reported %d times, want once", n)
	}
	if closedStreams != api.gets {
		t.Errorf("%d streams are reported, and %d were asked for", closedStreams, api.gets)
	}
	if closedServed != served.Load() {
		t.Errorf("%d bytes are reported as read, and the reads gave %d", closedServed, served.Load())
	}
	// A read fails only if the storage service failed.
	if readFailed.Load() && !api.failed {
		t.Error("a read failed, and nothing was wrong")
	}
	// The download ends with the error of the first read that failed,
	// with the loss of the connection if none did, and with none
	// otherwise.
	switch {
	case readFailed.Load() && closedErr == nil:
		t.Error("a read failed and the download is reported to have ended without an error")
	case !readFailed.Load() && s.lost && !errors.Is(closedErr, sftp.ErrSSHFxConnectionLost):
		t.Errorf("the connection was lost and the download is reported to have ended with %v", closedErr)
	case !readFailed.Load() && !s.lost && closedErr != nil:
		t.Errorf("no read failed and the download is reported to have ended with %v", closedErr)
	}
	// Reads in an order whose distance is known take as many streams as
	// that explains: one, one more if the window had to grow, and one for
	// every read too far ahead to read through.
	if s.orderly && !api.failed && s.closeAt < 0 && size > 0 && len(s.reads) > 0 {
		want := 1 + s.skips
		switch {
		case s.behindMost > s.sz.window:
			want = -1 // further out of order than the reader allows for
		case s.behindMost > s.sz.windowInitial:
			want++
		}
		if want > 0 && api.gets > want {
			t.Errorf("reads at most %d bytes behind (windows of %d and %d), with %d skips ahead, took %d streams, want at most %d",
				s.behindMost, s.sz.windowInitial, s.sz.window, s.skips, api.gets, want)
		}
		if s.behindMost <= s.sz.windowInitial && grewBeyondFirstWindow.Load() {
			t.Errorf("reads at most %d bytes behind made the window grow beyond its first %d", s.behindMost, s.sz.windowInitial)
		}
	}
}

// FuzzReader makes a reader serve reads in many orders and sizes, from one
// or several goroutines, over streams that give their data in pieces and
// fail, and checks every byte it gives, the bound of its buffer, the
// streams it opens and closes, and what it reports at the end.
//
// Under go test it runs the inputs below; go test -fuzz=FuzzReader makes
// new ones.
func FuzzReader(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{100, 1, 3, 10, 10, 0, 7, 200, 0, 12, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	f.Add([]byte{40, 0, 0, 0, 0, 1, 9, 99, 0, 5, 1, 3, 2, 1, 0, 7, 7, 7, 3, 3, 3, 1, 2})
	f.Add([]byte{199, 1, 5, 23, 23, 1, 11, 250, 0, 30, 3, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4})
	f.Add(bytes.Repeat([]byte{77, 2, 250, 9}, 50))
	f.Fuzz(func(t *testing.T, input []byte) {
		s := newReadScenario(&chooser{data: input})
		runWithin(t, 30*time.Second, func() { s.run(t) })
	})
}

// TestReaderRandomScenarios runs FuzzReader's check on inputs made at
// random. A failure names the seed to run again with.
func TestReaderRandomScenarios(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	if v := os.Getenv("SSSFTP_TEST_SEED"); v != "" {
		if _, err := fmt.Sscan(v, &seed); err != nil {
			t.Fatalf("SSSFTP_TEST_SEED: %v", err)
		}
	}
	rounds := 2000
	if testing.Short() {
		rounds = 200
	}
	for i := range rounds {
		rng := rand.New(rand.NewPCG(seed, uint64(i)))
		input := make([]byte, rng.IntN(200))
		for j := range input {
			input[j] = byte(rng.Uint32())
		}
		ok := t.Run(fmt.Sprintf("seed=%d/round=%d", seed, i), func(t *testing.T) {
			s := newReadScenario(&chooser{data: input})
			runWithin(t, 30*time.Second, func() { s.run(t) })
		})
		if !ok {
			t.Fatalf("failed with SSSFTP_TEST_SEED=%d in round %d, input %v", seed, i, input)
		}
	}
}
