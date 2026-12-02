package sssftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// strictCopyAPI is a storage service with one object, which copies it in
// parts into a multipart upload as it is told to, and records every call
// that breaks the rules. It fails calls, and can have the object replaced
// by another while it is copied.
type strictCopyAPI struct {
	s3API
	size int64
	// What goes wrong: a call that fails, by its kind, and for the copy
	// of a part by its number (from 1), or zero.
	failHead, failCreate, failComplete, failAbort bool
	failPart                                      int32
	// replaceAfter, if not zero, is the number of copied parts after
	// which the object is replaced by another one.
	replaceAfter int
	// cancelAfter, if not zero, is the number of copies begun after which
	// the connection ends: cancel is called.
	cancelAfter int
	// cancelWhenCopied, if not zero, is the number of parts copied after
	// which the connection ends: no call need be in flight then, so that
	// nothing fails, and the copy has to notice by itself.
	cancelWhenCopied int
	cancel           context.CancelFunc
	yields           []int

	mu          sync.Mutex
	etag        string
	created     int
	copied      map[int32][2]int64 // part number -> first and last byte
	begun       int
	inFlight    int
	mostAtOnce  int
	completed   bool
	completedBy []types.CompletedPart
	abortTried  int
	aborted     bool
	injected    bool // whether something was made to go wrong
	violations  []string
}

func (a *strictCopyAPI) violate(format string, args ...any) {
	a.violations = append(a.violations, fmt.Sprintf(format, args...))
}

// enter counts a call in flight and lets other goroutines run. It returns
// the function to call at the end, and how many copies of parts were in
// flight when the call began.
func (a *strictCopyAPI) enter(copyOfPart bool) (leave func(), others int) {
	a.mu.Lock()
	others = a.inFlight
	if copyOfPart {
		a.inFlight++
		a.mostAtOnce = max(a.mostAtOnce, a.inFlight)
		a.begun++
		if a.cancelAfter > 0 && a.begun == a.cancelAfter {
			a.injected = true
			a.cancel()
		}
	}
	turn := a.begun
	a.mu.Unlock()
	if len(a.yields) > 0 {
		for range a.yields[turn%len(a.yields)] {
			runtime.Gosched()
		}
	}
	return func() {
		if copyOfPart {
			a.mu.Lock()
			a.inFlight--
			a.mu.Unlock()
		}
	}, others
}

func (a *strictCopyAPI) HeadObject(ctx context.Context, _ *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.failHead {
		a.injected = true
		return nil, errors.New("injected failure of HeadObject")
	}
	// a copy of the ETag: the caller keeps it, and the object can become
	// another one
	etag := a.etag
	return &s3.HeadObjectOutput{
		ContentLength: &a.size,
		ETag:          &etag,
		ContentType:   new("application/x-test"),
		Metadata:      map[string]string{"origin": "test"},
	}, nil
}

func (a *strictCopyAPI) CreateMultipartUpload(ctx context.Context, in *s3.CreateMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.failCreate {
		a.injected = true
		return nil, errors.New("injected failure of CreateMultipartUpload")
	}
	a.created++
	if a.created > 1 {
		a.violate("a second multipart upload was created")
	}
	if aws.ToString(in.ContentType) != "application/x-test" || in.Metadata["origin"] != "test" {
		a.violate("the upload was created without the content type and metadata of the object")
	}
	return &s3.CreateMultipartUploadOutput{UploadId: new("upload-1")}, nil
}

func (a *strictCopyAPI) UploadPartCopy(ctx context.Context, in *s3.UploadPartCopyInput, _ ...func(*s3.Options)) (*s3.UploadPartCopyOutput, error) {
	// The context is looked at when the call arrives, as by a service
	// that has the request once it was sent: a connection that ends
	// later does not fail a copy that is on its way, and the caller has
	// to notice by itself that it ended.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	leave, _ := a.enter(true)
	defer leave()
	a.mu.Lock()
	defer a.mu.Unlock()
	n := aws.ToInt32(in.PartNumber)
	switch {
	case a.created == 0 || aws.ToString(in.UploadId) != "upload-1":
		a.violate("a part was copied into an upload that was not created")
		return nil, errors.New("NoSuchUpload")
	case a.completed:
		a.violate("part %d was copied after the upload was completed", n)
		return nil, errors.New("NoSuchUpload")
	case a.aborted:
		a.violate("part %d was copied after the upload was aborted", n)
		return nil, errors.New("NoSuchUpload")
	}
	if n < 1 || n > maxParts {
		a.violate("a part has the number %d", n)
	}
	var first, last int64
	if _, err := fmt.Sscanf(aws.ToString(in.CopySourceRange), "bytes=%d-%d", &first, &last); err != nil {
		a.violate("part %d has a range the storage service does not understand: %q", n, aws.ToString(in.CopySourceRange))
		return nil, err
	}
	if first < 0 || last < first || last >= a.size {
		a.violate("part %d has the range %d-%d of an object of %d bytes", n, first, last, a.size)
	}
	if last-first+1 > maxPartSize {
		a.violate("part %d has %d bytes, more than a part may", n, last-first+1)
	}
	if in.CopySourceIfMatch == nil {
		a.violate("part %d was copied without a condition on the object", n)
	}
	// The object as it is now, which can be another than was asked about.
	if aws.ToString(in.CopySourceIfMatch) != a.etag {
		return nil, errors.New("PreconditionFailed: the object was replaced")
	}
	if n == a.failPart {
		a.injected = true
		return nil, errors.New("injected failure of UploadPartCopy")
	}
	if _, dup := a.copied[n]; dup {
		a.violate("part %d was copied twice", n)
	}
	if a.copied == nil {
		a.copied = map[int32][2]int64{}
	}
	a.copied[n] = [2]int64{first, last}
	if a.replaceAfter > 0 && len(a.copied) == a.replaceAfter {
		a.injected = true
		a.etag = `"replaced"`
	}
	if a.cancelWhenCopied > 0 && len(a.copied) == a.cancelWhenCopied {
		a.injected = true
		a.cancel()
	}
	return &s3.UploadPartCopyOutput{CopyPartResult: &types.CopyPartResult{ETag: new(fmt.Sprintf(`"part-%d"`, n))}}, nil
}

func (a *strictCopyAPI) CompleteMultipartUpload(ctx context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	leave, others := a.enter(false)
	defer leave()
	a.mu.Lock()
	defer a.mu.Unlock()
	// What is asked for is judged before the context is looked at: the
	// call is wrong if it lists parts that are not the object, whether
	// or not it would have got through.
	switch {
	case a.created == 0:
		a.violate("an upload that was not created was completed")
	case a.completed:
		a.violate("the upload was completed twice")
	case a.aborted:
		a.violate("the upload was completed after it was aborted")
	}
	if others > 0 {
		a.violate("the upload was completed with %d copies of parts in flight", others)
	}
	// The parts listed are the parts copied, in order, and together they
	// are the object, each byte once.
	var next int64
	for i, p := range in.MultipartUpload.Parts {
		n := aws.ToInt32(p.PartNumber)
		r, ok := a.copied[n]
		switch {
		case n != int32(i+1):
			a.violate("part %d is listed at position %d", n, i+1)
		case !ok:
			a.violate("part %d is listed and was not copied", n)
		case aws.ToString(p.ETag) != fmt.Sprintf(`"part-%d"`, n):
			a.violate("part %d is listed with the ETag %s", n, aws.ToString(p.ETag))
		case r[0] != next:
			a.violate("part %d begins at byte %d, and the parts before it end at %d", n, r[0], next)
		}
		next = r[1] + 1
	}
	if next != a.size {
		a.violate("the parts listed cover %d bytes of an object of %d", next, a.size)
	}
	if len(in.MultipartUpload.Parts) != len(a.copied) {
		a.violate("%d parts are listed and %d were copied", len(in.MultipartUpload.Parts), len(a.copied))
	}
	if len(in.MultipartUpload.Parts) > maxParts {
		a.violate("%d parts are listed, more than an upload may have", len(in.MultipartUpload.Parts))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.failComplete {
		a.injected = true
		return nil, errors.New("injected failure of CompleteMultipartUpload")
	}
	a.completed, a.completedBy = true, in.MultipartUpload.Parts
	return &s3.CompleteMultipartUploadOutput{}, nil
}

func (a *strictCopyAPI) AbortMultipartUpload(ctx context.Context, _ *s3.AbortMultipartUploadInput, _ ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	leave, others := a.enter(false)
	defer leave()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.abortTried++
	if err := ctx.Err(); err != nil {
		a.violate("the abort was made with a context that is done: %v", err)
		return nil, err
	}
	switch {
	case a.created == 0:
		a.violate("an upload that was not created was aborted")
	case a.completed:
		a.violate("the upload was aborted after it was completed")
	case a.abortTried > 1:
		a.violate("the upload was aborted %d times", a.abortTried)
	}
	if others > 0 {
		a.violate("the upload was aborted with %d copies of parts in flight", others)
	}
	if a.failAbort {
		return nil, errors.New("injected failure of AbortMultipartUpload")
	}
	a.aborted = true
	return &s3.AbortMultipartUploadOutput{}, nil
}

// copyScenario is one copy of a large object, made from the bytes of a
// fuzz input.
type copyScenario struct {
	partSize int64
	limit    int64
	api      *strictCopyAPI
}

func newCopyScenario(c *chooser) *copyScenario {
	s := &copyScenario{api: &strictCopyAPI{etag: `"source"`}}
	a := s.api
	// Sizes in units of the part, from under one part to more than an
	// upload may have of them, where the parts have to be larger.
	s.partSize = int64(1 + c.n(64))
	switch c.n(40) {
	case 0, 1, 2, 3, 4, 5:
		a.size = 1 + int64(c.n(int(s.partSize)))
	case 6, 7, 8, 9, 10, 11:
		a.size = s.partSize * int64(1+c.n(40)) // whole parts
	case 12:
		// more than 10,000 parts of this size: rare, since it is that
		// many calls
		a.size = s.partSize*maxParts + int64(c.n(int(s.partSize)*maxParts))
	default:
		a.size = s.partSize*int64(c.n(200)) + int64(1+c.n(int(s.partSize)))
	}
	s.limit = a.size + int64(c.n(3))
	if c.oneIn(10) {
		s.limit = max(1, a.size-1-int64(c.n(5))) // the object is larger than may be renamed
	}
	switch c.n(12) {
	case 1:
		a.failHead = true
	case 2:
		a.failCreate = true
	case 3:
		a.failComplete = true
	case 4:
		a.failPart = int32(1 + c.n(12))
	case 5:
		a.replaceAfter = 1 + c.n(12)
	case 6:
		a.cancelAfter = 1 + c.n(12)
	case 7:
		a.cancelWhenCopied = 1 + c.n(12)
	}
	if c.oneIn(6) {
		a.failAbort = true
	}
	for range c.n(6) {
		a.yields = append(a.yields, c.n(8))
	}
	return s
}

// run copies the object and checks what the storage service was asked to
// do.
func (s *copyScenario) run(t *testing.T) {
	a := s.api
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a.cancel = cancel
	defer func(old int64) { copyPartSize = old }(copyPartSize)
	copyPartSize = s.partSize

	h := &handler{client: a, maxRenameSize: s.limit}
	err := h.copyLarge(ctx, location{Bucket: "bucket", Key: "dir/a b+c"}, location{Bucket: "other", Key: "moved"})

	a.mu.Lock()
	defer a.mu.Unlock()
	for _, v := range a.violations {
		t.Errorf("the storage service was misused: %s", v)
	}
	if a.inFlight != 0 {
		t.Errorf("%d copies of parts are in flight after the copy returned", a.inFlight)
	}
	if a.mostAtOnce > copyConcurrency {
		t.Errorf("%d parts were copied at once, more than %d", a.mostAtOnce, copyConcurrency)
	}
	tooLarge := a.size > s.limit
	switch {
	case err == nil && !a.completed:
		t.Error("the copy succeeded and the upload was not completed")
	case err != nil && a.completed:
		t.Errorf("the copy failed with %v and the upload was completed", err)
	case err == nil && tooLarge:
		t.Errorf("an object of %d bytes was copied, with a limit of %d", a.size, s.limit)
	case err != nil && !a.injected && !tooLarge:
		t.Errorf("nothing was wrong and the copy failed: %v", err)
	case err == nil && (a.failHead || a.failCreate || a.failComplete):
		t.Error("the copy succeeded although a call it cannot do without failed")
	}
	if tooLarge && a.created > 0 {
		t.Error("an upload was created for an object above the limit")
	}
	// An upload that was created ends once: completed, or aborted. An
	// abort that fails leaves it to the storage service to expire.
	if a.created > 0 && !a.completed {
		switch {
		case a.abortTried == 0:
			t.Error("the upload was not completed, and no abort was tried")
		case !a.aborted && !a.failAbort:
			t.Error("the upload was neither completed nor aborted")
		}
	}
	// An object that was replaced before all its parts were copied is
	// not copied: the result would be parts of two objects.
	if a.completed && a.etag == `"replaced"` && a.replaceAfter < len(a.completedBy) {
		t.Errorf("the object was replaced after %d of %d parts, and the copy was completed", a.replaceAfter, len(a.completedBy))
	}
	if a.completed && a.abortTried > 0 {
		t.Error("the upload was completed and an abort was tried")
	}
}

// FuzzCopyLarge copies objects of many sizes in parts, with a storage
// service that fails, an object that is replaced meanwhile, and a
// connection that ends, and checks that the parts are the object, each
// byte once, and that the upload is completed or aborted, once.
func FuzzCopyLarge(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{7, 3, 20, 5, 1, 0, 0, 3, 1, 2, 3})
	f.Add([]byte{63, 2, 9, 9, 0, 0, 6, 4, 0, 5, 7, 7, 7, 7, 7})
	f.Add([]byte{0, 1, 39, 2, 0, 5, 3, 0, 2, 1, 1})
	f.Add(bytes.Repeat([]byte{31, 4, 177, 6}, 20))
	f.Fuzz(func(t *testing.T, input []byte) {
		s := newCopyScenario(&chooser{data: input})
		runWithin(t, 60*time.Second, func() { s.run(t) })
	})
}

// TestCopyLargeRandomScenarios runs FuzzCopyLarge's check on inputs made
// at random. A failure names the seed to run again with.
func TestCopyLargeRandomScenarios(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	if v := os.Getenv("SSSFTP_TEST_SEED"); v != "" {
		if _, err := fmt.Sscan(v, &seed); err != nil {
			t.Fatalf("SSSFTP_TEST_SEED: %v", err)
		}
	}
	rounds := 1000
	if testing.Short() {
		rounds = 100
	}
	for i := range rounds {
		rng := rand.New(rand.NewPCG(seed, uint64(i)))
		input := make([]byte, rng.IntN(40))
		for j := range input {
			input[j] = byte(rng.Uint32())
		}
		ok := t.Run(fmt.Sprintf("seed=%d/round=%d", seed, i), func(t *testing.T) {
			s := newCopyScenario(&chooser{data: input})
			runWithin(t, 60*time.Second, func() { s.run(t) })
		})
		if !ok {
			t.Fatalf("failed with SSSFTP_TEST_SEED=%d in round %d, input %v", seed, i, input)
		}
	}
}
