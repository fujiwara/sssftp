package sssftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"runtime"
	"runtime/pprof"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// chooser turns the bytes of a fuzz input into choices. When the bytes run
// out, every choice is the first one, so that any input is a scenario.
type chooser struct {
	data []byte
}

// n returns a number in [0, max).
func (c *chooser) n(max int) int {
	if max <= 1 || len(c.data) == 0 {
		return 0
	}
	if max <= 256 {
		v := int(c.data[0])
		c.data = c.data[1:]
		return v % max
	}
	v := int(c.data[0])
	c.data = c.data[1:]
	if len(c.data) > 0 {
		v = v<<8 | int(c.data[0])
		c.data = c.data[1:]
	}
	return v % max
}

// oneIn reports true for one choice in n.
func (c *chooser) oneIn(n int) bool { return c.n(n) == n-1 }

// strictUploadAPI is a storage service that keeps to the rules of multipart
// uploads and records every call that breaks them. It fails and delays
// calls as it is told, and honours the context of a call.
type strictUploadAPI struct {
	// What to do wrong, by the number of the call of each kind (from 1),
	// or zero for nothing.
	failCreate, failPut, failComplete, failAbort bool
	failPart                                     int32
	// yields is how much the calls let other goroutines run, each call
	// taking its turn from the list.
	yields    []int
	yieldNext atomic.Int64

	mu         sync.Mutex
	object     []byte // the stored object, if stored is set
	stored     bool
	uploads    map[string]*strictUpload
	violations []string
	inFlight   int
	calls      int
}

type strictUpload struct {
	parts               map[int32][]byte
	completed, aborted  bool
	abortTried, created int
}

func (a *strictUploadAPI) violate(format string, args ...any) {
	a.violations = append(a.violations, fmt.Sprintf(format, args...))
}

// enter is called at the start of every call. It lets other goroutines
// run, and returns the function to call at the end, and how many other
// calls were in flight when this one began: taken before the delay, during
// which they can end.
func (a *strictUploadAPI) enter() (leave func(), others int) {
	a.mu.Lock()
	others = a.inFlight
	a.inFlight++
	a.calls++
	a.mu.Unlock()
	if len(a.yields) > 0 {
		n := a.yields[int(a.yieldNext.Add(1))%len(a.yields)]
		for range n {
			runtime.Gosched()
		}
		if n > 6 {
			time.Sleep(time.Duration(n) * 10 * time.Microsecond)
		}
	}
	return func() {
		a.mu.Lock()
		a.inFlight--
		a.mu.Unlock()
	}, others
}

func (a *strictUploadAPI) PutObject(ctx context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	leave, _ := a.enter()
	defer leave()
	b, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.uploads) > 0 {
		a.violate("PutObject on a key that has a multipart upload")
	}
	if a.stored {
		a.violate("the object was stored twice")
	}
	if a.failPut {
		return nil, errors.New("injected failure of PutObject")
	}
	a.object, a.stored = b, true
	return &s3.PutObjectOutput{}, nil
}

func (a *strictUploadAPI) CreateMultipartUpload(ctx context.Context, _ *s3.CreateMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	leave, _ := a.enter()
	defer leave()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failCreate {
		return nil, errors.New("injected failure of CreateMultipartUpload")
	}
	if len(a.uploads) > 0 {
		a.violate("a second multipart upload was created")
	}
	if a.uploads == nil {
		a.uploads = map[string]*strictUpload{}
	}
	id := fmt.Sprintf("upload-%d", len(a.uploads)+1)
	a.uploads[id] = &strictUpload{parts: map[int32][]byte{}}
	return &s3.CreateMultipartUploadOutput{UploadId: &id}, nil
}

// upload returns the upload of id if it can still be used. The caller
// holds a.mu.
func (a *strictUploadAPI) upload(call string, id *string) *strictUpload {
	up := a.uploads[aws.ToString(id)]
	switch {
	case up == nil:
		a.violate("%s of an upload that was not created: %q", call, aws.ToString(id))
		return nil
	case up.completed:
		a.violate("%s of an upload that was completed", call)
		return nil
	case up.aborted:
		a.violate("%s of an upload that was aborted", call)
		return nil
	}
	return up
}

func (a *strictUploadAPI) UploadPart(ctx context.Context, in *s3.UploadPartInput, _ ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	leave, _ := a.enter()
	defer leave()
	b, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	up := a.upload("UploadPart", in.UploadId)
	if up == nil {
		return nil, errors.New("NoSuchUpload")
	}
	n := aws.ToInt32(in.PartNumber)
	if n == a.failPart {
		return nil, errors.New("injected failure of UploadPart")
	}
	if _, dup := up.parts[n]; dup {
		a.violate("part %d was uploaded twice", n)
	}
	up.parts[n] = b
	return &s3.UploadPartOutput{ETag: new(fmt.Sprintf("etag-%d", n))}, nil
}

func (a *strictUploadAPI) CompleteMultipartUpload(ctx context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	leave, others := a.enter()
	defer leave()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	up := a.upload("CompleteMultipartUpload", in.UploadId)
	if up == nil {
		return nil, errors.New("NoSuchUpload")
	}
	if others > 0 {
		a.violate("the upload was completed with %d other calls in flight", others)
	}
	var obj []byte
	for i, p := range in.MultipartUpload.Parts {
		n := aws.ToInt32(p.PartNumber)
		body, ok := up.parts[n]
		switch {
		case n != int32(i+1):
			a.violate("part %d is listed at position %d", n, i+1)
		case !ok:
			a.violate("part %d is listed and was not uploaded", n)
		case aws.ToString(p.ETag) != fmt.Sprintf("etag-%d", n):
			a.violate("part %d is listed with the ETag %q", n, aws.ToString(p.ETag))
		}
		obj = append(obj, body...)
	}
	if len(in.MultipartUpload.Parts) != len(up.parts) {
		a.violate("%d parts are listed and %d were uploaded", len(in.MultipartUpload.Parts), len(up.parts))
	}
	if a.failComplete {
		return nil, errors.New("injected failure of CompleteMultipartUpload")
	}
	if a.stored {
		a.violate("the object was stored twice")
	}
	up.completed = true
	a.object, a.stored = obj, true
	return &s3.CompleteMultipartUploadOutput{}, nil
}

func (a *strictUploadAPI) AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput, _ ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	leave, others := a.enter()
	defer leave()
	if err := ctx.Err(); err != nil {
		a.mu.Lock()
		a.violate("the abort was made with a context that is done: %v", err)
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	up := a.uploads[aws.ToString(in.UploadId)]
	if up == nil {
		a.violate("abort of an upload that was not created")
		return nil, errors.New("NoSuchUpload")
	}
	up.abortTried++
	if up.completed {
		a.violate("abort of an upload that was completed")
	}
	if up.abortTried > 1 {
		a.violate("the upload was aborted %d times", up.abortTried)
	}
	if others > 0 {
		a.violate("the upload was aborted with %d other calls in flight", others)
	}
	if a.failAbort {
		return nil, errors.New("injected failure of AbortMultipartUpload")
	}
	up.aborted = true
	return &s3.AbortMultipartUploadOutput{}, nil
}

// uploadScenario is one run of an uploader, made from the bytes of a fuzz
// input.
type uploadScenario struct {
	cfg  uploadConfig
	data []byte
	// writes are the writes in the order they are made.
	writes []uploadWrite
	// workers is the number of goroutines that make the writes. One makes
	// them in order; more is what an SFTP session does.
	workers int
	// cancelAt, if not negative, is the write before which the connection
	// ends. The close is told of it. The writes after it are not made,
	// unless the context is canceled as well: that is a server that
	// closes the connection while its requests are still being served.
	cancelAt  int
	cancelCtx bool
	// closes is the number of times the file is closed.
	closes int
	// faulty is set if the scenario does anything that can make the
	// upload fail.
	faulty bool
	// mustFail is set if the scenario makes writes that an upload has to
	// refuse, whatever else happens: accepting them would store a file
	// the client did not send.
	mustFail bool
	// spool says that the parts are kept in files.
	spool bool
	api   *strictUploadAPI
}

type uploadWrite struct {
	off, n int
}

func newUploadScenario(c *chooser) *uploadScenario {
	partSize := 8 + c.n(120)
	s := &uploadScenario{
		cfg: uploadConfig{
			partSize:     partSize,
			concurrency:  1 + c.n(4),
			reorderLimit: partSize * (1 + c.n(4)),
		},
		workers:  1,
		cancelAt: -1,
		closes:   1,
		api:      &strictUploadAPI{},
	}
	size := c.n(partSize * 6)
	if c.oneIn(8) {
		size = partSize * c.n(5) // exactly whole parts, or nothing
	}
	s.data = make([]byte, size)
	for i := range s.data {
		s.data[i] = byte(i*31 + i>>8)
	}

	// The file in consecutive writes of several sizes.
	for off := 0; off < size; {
		n := min(1+c.n(partSize*3/2), size-off)
		s.writes = append(s.writes, uploadWrite{off, n})
		off += n
	}
	// Out of order as a client's pipeline makes them: a write moves
	// ahead of a few before it.
	if c.oneIn(2) {
		for i := range s.writes {
			if j := i - c.n(4); j >= 0 && j != i {
				s.writes[i], s.writes[j] = s.writes[j], s.writes[i]
			}
		}
	}
	// What a client must not do.
	if len(s.writes) > 0 {
		switch c.n(12) {
		case 1: // a write twice: at the end, or right away, when the
			// first may still be held for the ones before it
			i := c.n(len(s.writes))
			if c.oneIn(2) {
				s.writes = append(s.writes, s.writes[i])
			} else {
				s.writes = slices.Insert(s.writes, i+1, s.writes[i])
			}
			s.faulty, s.mustFail = true, true
		case 2: // a write left out
			i := c.n(len(s.writes))
			// Without the last one the file is only shorter. Without
			// another it has a gap.
			last := 0
			for j, w := range s.writes {
				if w.off > s.writes[last].off {
					last = j
				}
			}
			s.mustFail = i != last
			s.writes = append(s.writes[:i], s.writes[i+1:]...)
			s.faulty = true
		case 3: // far out of order
			i, j := c.n(len(s.writes)), c.n(len(s.writes))
			s.writes[i], s.writes[j] = s.writes[j], s.writes[i]
			s.faulty = true
		case 4: // a write that overlaps another
			w := s.writes[c.n(len(s.writes))]
			if w.n > 1 {
				s.writes = append(s.writes, uploadWrite{w.off + 1, w.n - 1})
				s.faulty, s.mustFail = true, true
			}
		}
	}
	// Writes out of order are held until the ones before them have come,
	// up to a limit: past it the upload fails, and rightly.
	if s.pastReorderLimit() {
		s.faulty = true
	}
	if c.oneIn(3) {
		s.workers = 2 + c.n(7)
		// Which write a worker gets first is the scheduler's choice, so
		// the reorder limit can be passed, unless the whole file is
		// within it: then any order has to work.
		if len(s.data) > s.cfg.reorderLimit {
			s.faulty = true
		}
	}

	// What the storage service does wrong.
	switch c.n(12) {
	case 1:
		s.api.failCreate, s.faulty = true, true
	case 2:
		s.api.failPut, s.faulty = true, true
	case 3:
		s.api.failComplete, s.faulty = true, true
	case 4:
		s.api.failPart, s.faulty = int32(1+c.n(7)), true
	}
	if c.oneIn(6) {
		s.api.failAbort = true
	}
	for range c.n(6) {
		s.api.yields = append(s.api.yields, c.n(10))
	}
	// What the connection does.
	if c.oneIn(5) {
		s.cancelAt, s.faulty = c.n(len(s.writes)+1), true
		s.cancelCtx = c.oneIn(2)
	}
	if c.oneIn(8) {
		s.closes = 2
	}
	// The parts in files, the first from some size on. It is chosen last,
	// so that the scenarios that were found before stay what they were.
	if c.oneIn(2) {
		s.spool = true
		s.cfg.spoolThreshold = c.n(partSize + 2)
	}
	return s
}

// pastReorderLimit reports whether the writes, made in their order, at
// some point need more held out of order than the limit allows.
func (s *uploadScenario) pastReorderLimit() bool {
	pos, held := 0, map[int]int{} // offset -> length of the writes ahead of pos
	heldBytes := 0
	for _, w := range s.writes {
		if w.off != pos {
			if heldBytes+w.n > s.cfg.reorderLimit {
				return true
			}
			held[w.off] = w.n
			heldBytes += w.n
			continue
		}
		pos += w.n
		for n, ok := held[pos]; ok; n, ok = held[pos] {
			delete(held, pos)
			heldBytes -= n
			pos += n
		}
	}
	return false
}

// run makes the writes and closes the file, and checks what is left.
func (s *uploadScenario) run(t *testing.T) {
	ctx, lost := context.WithCancel(t.Context())
	defer lost()
	var (
		closeCalls        atomic.Int32
		closedN           int64
		closedErr         error
		acked             atomic.Int64 // the end of the highest write that was accepted
		writeFailed       atomic.Bool
		acceptedAfterFail atomic.Bool
	)
	cfg := s.cfg
	if s.spool {
		cfg.spoolDir = t.TempDir()
	}
	u := newUploader(ctx, s.api, "bucket", "key", cfg, func(n int64, err error) {
		closeCalls.Add(1)
		closedN, closedErr = n, err
	})

	write := func(w uploadWrite) {
		failedBefore := writeFailed.Load()
		// The SFTP library uses the buffer of a write again once the
		// write has returned.
		buf := bytes.Clone(s.data[w.off : w.off+w.n])
		n, err := u.WriteAt(buf, int64(w.off))
		for i := range buf {
			buf[i] = 0xEE
		}
		switch {
		case err != nil:
			writeFailed.Store(true)
			if n != 0 {
				t.Errorf("a write that failed reported %d bytes written", n)
			}
		case n != w.n:
			t.Errorf("a write of %d bytes reported %d written and no error", w.n, n)
		default:
			if failedBefore {
				acceptedAfterFail.Store(true)
			}
			for {
				end, old := int64(w.off+w.n), acked.Load()
				if end <= old || acked.CompareAndSwap(old, end) {
					break
				}
			}
		}
	}
	lostConn := false
	if s.workers == 1 {
		for i, w := range s.writes {
			if i == s.cancelAt {
				lostConn = true
				if !s.cancelCtx {
					break
				}
				lost()
			}
			write(w)
			u.mu.Lock()
			if u.pendingBytes > s.cfg.reorderLimit {
				t.Errorf("%d bytes are held out of order, more than the limit of %d", u.pendingBytes, s.cfg.reorderLimit)
			}
			u.mu.Unlock()
		}
	} else {
		queue := make(chan uploadWrite)
		var wg sync.WaitGroup
		for range s.workers {
			wg.Go(func() {
				for w := range queue {
					write(w)
				}
			})
		}
		for i, w := range s.writes {
			if i == s.cancelAt {
				lostConn = true
				if !s.cancelCtx {
					break
				}
				lost()
			}
			queue <- w
		}
		close(queue)
		wg.Wait()
	}
	if s.cancelAt == len(s.writes) {
		lostConn = true
		if s.cancelCtx {
			lost()
		}
	}
	if lostConn {
		// what the SFTP library does when the connection ends
		u.TransferError(io.ErrUnexpectedEOF)
	}
	err := u.Close()
	for range s.closes - 1 {
		if again := u.Close(); again != nil {
			t.Errorf("the second close failed: %v", again)
		}
	}
	if _, werr := u.WriteAt([]byte{1}, int64(len(s.data))); werr == nil {
		t.Error("a write after the close was accepted")
	}

	// --- what must hold, whatever happened
	api := s.api
	api.mu.Lock()
	defer api.mu.Unlock()
	for _, v := range api.violations {
		t.Errorf("the storage service was misused: %s", v)
	}
	if n := u.spoolOpen.Load(); n != 0 {
		t.Errorf("%d files of parts are open after the upload has ended", n)
	}
	if n := closeCalls.Load(); n != 1 {
		t.Errorf("the end of the upload was reported %d times, want once", n)
	}
	if closedErr != err {
		t.Errorf("the upload was reported to have ended with %v, and the close returned %v", closedErr, err)
	}
	if got := u.received.Load(); got != closedN {
		t.Errorf("%d bytes are reported as received, and the upload ended with %d", got, closedN)
	}
	if api.inFlight != 0 {
		t.Errorf("%d calls to the storage service are in flight after the close", api.inFlight)
	}
	if acceptedAfterFail.Load() && s.workers == 1 {
		t.Error("a write was accepted after one had failed")
	}
	if err == nil {
		// A file that is reported stored is stored, whole: every write
		// that was accepted is in it, and nothing else.
		switch {
		case !api.stored:
			t.Fatal("the close succeeded and no object is stored")
		case !bytes.Equal(api.object, s.data[:min(len(api.object), len(s.data))]):
			t.Error("the stored object differs from what was written")
		case int64(len(api.object)) != closedN:
			t.Errorf("the stored object has %d bytes and the upload reported %d", len(api.object), closedN)
		case acked.Load() > int64(len(api.object)):
			t.Errorf("a write up to byte %d was accepted and the stored object has %d", acked.Load(), len(api.object))
		}
		if lostConn {
			t.Error("the close succeeded after the connection was lost")
		}
	} else if api.stored {
		t.Errorf("the close failed with %v and an object is stored", err)
	}
	// A multipart upload ends once, completed or aborted. An abort that
	// fails leaves it for the storage service to expire.
	for id, up := range api.uploads {
		switch {
		case up.completed && err != nil:
			t.Errorf("%s was completed and the close failed with %v", id, err)
		case !up.completed && !up.aborted && !api.failAbort:
			t.Errorf("%s was neither completed nor aborted", id)
		case !up.completed && up.abortTried == 0:
			t.Errorf("%s was not completed, and no abort was tried", id)
		}
	}
	if s.mustFail && err == nil {
		t.Error("writes that must be refused were made and the close succeeded")
	}
	// A scenario in which nothing goes wrong ends with the file stored.
	if !s.faulty && err != nil {
		t.Errorf("nothing was wrong and the close failed: %v", err)
	}
	if !s.faulty && len(api.object) != len(s.data) {
		t.Errorf("nothing was wrong and %d of %d bytes are stored", len(api.object), len(s.data))
	}
}

// runWithin runs fn, and fails with the stacks of all goroutines if it has
// not returned in time: a deadlock.
func runWithin(t *testing.T, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		pprof.Lookup("goroutine").WriteTo(os.Stderr, 2)
		t.Fatalf("not done after %v: see the goroutines above", d)
	}
}

// FuzzUploader makes an uploader take writes in many orders, from one or
// several goroutines, over a storage service that fails, with a connection
// that ends, and checks what is left afterwards: a file that is reported
// stored is whole, one that is not has left nothing, and its multipart
// upload was completed or aborted, once.
//
// Under go test it runs the inputs below; go test -fuzz=FuzzUploader makes
// new ones.
func FuzzUploader(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{100, 1, 2, 0, 200, 0, 7, 50, 60, 70, 80, 90, 100, 110, 120})
	f.Add([]byte{20, 3, 0, 1, 44, 0, 9, 9, 9, 9, 9, 9, 9, 9, 9, 1, 1, 2, 3, 0, 4})
	f.Add([]byte{8, 0, 0, 0, 48, 7, 1, 1, 1, 1, 1, 1, 1, 0, 2, 4, 3, 5, 2, 9, 9, 4, 0})
	f.Add(bytes.Repeat([]byte{255, 3, 17, 80}, 40))
	f.Fuzz(func(t *testing.T, input []byte) {
		s := newUploadScenario(&chooser{data: input})
		runWithin(t, 30*time.Second, func() { s.run(t) })
	})
}

// TestUploaderRandomScenarios runs FuzzUploader's check on inputs made at
// random, so that every run of the tests tries scenarios nobody wrote down.
// A failure names the seed to run again with.
func TestUploaderRandomScenarios(t *testing.T) {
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
		input := make([]byte, rng.IntN(120))
		for j := range input {
			input[j] = byte(rng.Uint32())
		}
		ok := t.Run(fmt.Sprintf("seed=%d/round=%d", seed, i), func(t *testing.T) {
			s := newUploadScenario(&chooser{data: input})
			runWithin(t, 30*time.Second, func() { s.run(t) })
		})
		if !ok {
			t.Fatalf("failed with SSSFTP_TEST_SEED=%d in round %d, input %v", seed, i, input)
		}
	}
}

// HeadObject is asked only after a completion that was answered
// NoSuchUpload, which this storage service does not do.
func (a *strictUploadAPI) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return nil, errors.New("HeadObject was not expected")
}
