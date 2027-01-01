package sssftp

import (
	"bytes"
	"context"
	"crypto/fips140"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/pkg/sftp"
	"github.com/ymmt2005/goint/mbt"
)

// The spec of the upload, spec/upload.qnt, and its histories: runs of the
// spec, with its state after each step.
var (
	uploadSpecSizes     = mbt.Spec{File: "spec/upload.qnt", Module: "upload_sizes"}
	uploadSpecHistories = mbt.Spec{File: "spec/upload.qnt", Module: "upload_histories"}
)

// specBlock is the size of a block of the spec. Every byte of block b is b.
const specBlock = 4

func specBlockBytes(b int) []byte { return bytes.Repeat([]byte{byte(b)}, specBlock) }

// specBlocks returns the blocks that data is made of. A block that is not
// whole is -1.
func specBlocks(data []byte) []int {
	blocks := []int{}
	for len(data) > 0 {
		n := min(specBlock, len(data))
		b := int(data[0])
		if n < specBlock || !bytes.Equal(data[:n], specBlockBytes(b)) {
			b = -1
		}
		blocks = append(blocks, b)
		data = data[n:]
	}
	return blocks
}

// The state of the spec.
type (
	specState struct {
		Up    specUploader `json:"up"`
		Store specStorage  `json:"store"`
	}
	specUploader struct {
		Pc         mbt.Variant   `json:"pc"`
		Op         mbt.Variant   `json:"op"`
		Cur        int           `json:"cur"`
		Pos        int           `json:"pos"`
		Held       []int         `json:"held"`
		Part       []int         `json:"part"`
		HasUpload  bool          `json:"hasUpload"`
		PartNum    int           `json:"partNum"`
		InFlight   map[int][]int `json:"inFlight"`
		Done       []int         `json:"done"`
		PartFailed bool          `json:"partFailed"`
		Err        mbt.Variant   `json:"err"`
		Lost       bool          `json:"lost"`
		Canceled   bool          `json:"canceled"`
		Closed     bool          `json:"closed"`
		Result     mbt.Variant   `json:"result"`
		Acked      []int         `json:"acked"`
		Late       bool          `json:"late"`
	}
	specStorage struct {
		Upload mbt.Variant   `json:"upload"`
		Parts  map[int][]int `json:"parts"`
		Stored bool          `json:"stored"`
		Object []int         `json:"object"`
		Aborts int           `json:"aborts"`
		Misuse []string      `json:"misuse"`
	}
	specSizes struct {
		Part  int `json:"part"`
		Slots int `json:"slots"`
		Held  int `json:"held"`
	}
)

var (
	errSpecPart    = errors.New("the spec refuses the part")
	errSpecRefused = errors.New("the spec refuses the request")
)

// specCall is a request to the storage service that waits for its answer.
type specCall struct {
	kind   string // create, put, part, complete, abort
	part   int
	body   []int
	answer chan string // ok, err, lost
}

// specAPI is the storage service of the spec. A request waits until the
// test answers it as the history says, whatever its context does, and
// changes what is stored only then.
type specAPI struct {
	mu      sync.Mutex
	pending []*specCall

	// As Storage in the spec.
	upload     string
	parts      map[int][]int
	stored     bool
	object     []int
	objectETag string
	aborts     int
	misuse     []string
}

func (a *specAPI) misused(what string) { a.misuse = append(a.misuse, what) }

// call waits for the answer to a request.
func (a *specAPI) call(kind string, part int, body []int) string {
	c := &specCall{kind: kind, part: part, body: body, answer: make(chan string)}
	a.mu.Lock()
	a.pending = append(a.pending, c)
	a.mu.Unlock()
	answer := <-c.answer
	a.mu.Lock()
	a.pending = slices.DeleteFunc(a.pending, func(p *specCall) bool { return p == c })
	return answer // locked: the caller changes what is stored
}

// give answers the request of a kind, and of a part if it is one.
func (a *specAPI) give(kind string, part int, answer string) error {
	a.mu.Lock()
	i := slices.IndexFunc(a.pending, func(c *specCall) bool { return c.kind == kind && c.part == part })
	if i < 0 {
		a.mu.Unlock()
		return fmt.Errorf("the uploader waits for no answer to %s %d", kind, part)
	}
	c := a.pending[i]
	a.mu.Unlock()
	c.answer <- answer
	return nil
}

func (a *specAPI) storeObject(body []int, etag string) {
	if a.stored {
		a.misused("the object twice")
		return
	}
	a.stored, a.object, a.objectETag = true, body, etag
}

func (a *specAPI) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	data, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	answer := a.call("put", 0, specBlocks(data))
	defer a.mu.Unlock()
	if answer != "ok" {
		return nil, errSpecRefused
	}
	if a.upload != "NoUpload" {
		a.misused("an object beside an upload")
	} else {
		a.storeObject(specBlocks(data), "")
	}
	return &s3.PutObjectOutput{}, nil
}

func (a *specAPI) CreateMultipartUpload(context.Context, *s3.CreateMultipartUploadInput, ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	answer := a.call("create", 0, nil)
	defer a.mu.Unlock()
	if answer != "ok" {
		return nil, errSpecRefused
	}
	if a.upload != "NoUpload" {
		a.misused("a second upload")
	} else {
		a.upload = "Open"
	}
	return &s3.CreateMultipartUploadOutput{UploadId: new("upload")}, nil
}

func (a *specAPI) UploadPart(_ context.Context, in *s3.UploadPartInput, _ ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	data, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	n := int(aws.ToInt32(in.PartNumber))
	answer := a.call("part", n, specBlocks(data))
	defer a.mu.Unlock()
	if answer != "ok" {
		return nil, errSpecPart
	}
	switch {
	case a.upload != "Open":
		a.misused("a part for an upload that is not open")
	case a.parts[n] != nil:
		a.misused("a part twice")
	default:
		a.parts[n] = specBlocks(data)
	}
	sum := md5.Sum(data)
	return &s3.UploadPartOutput{ETag: new(hex.EncodeToString(sum[:]))}, nil
}

func (a *specAPI) CompleteMultipartUpload(_ context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	answer := a.call("complete", 0, nil)
	defer a.mu.Unlock()
	if answer == "err" {
		return nil, errSpecRefused
	}
	var listed []int
	var body []int
	for _, p := range in.MultipartUpload.Parts {
		n := int(aws.ToInt32(p.PartNumber))
		listed = append(listed, n)
		body = append(body, a.parts[n]...)
	}
	switch {
	case a.upload != "Open":
		a.misused("the completion of an upload that is not open")
	case !slices.IsSorted(listed):
		a.misused("a completion that lists the parts out of order")
	case !slices.Equal(listed, slices.Sorted(maps.Keys(a.parts))):
		a.misused("a completion that does not list the parts that were stored")
	default:
		etag, _ := multipartETag(in.MultipartUpload.Parts)
		a.storeObject(body, etag)
		a.upload = "Completed"
	}
	if answer == "lost" {
		// The answer was lost, and this is what the request gets when
		// it is made again.
		return nil, &smithy.GenericAPIError{Code: "NoSuchUpload", Message: "the upload is gone"}
	}
	return &s3.CompleteMultipartUploadOutput{}, nil
}

func (a *specAPI) AbortMultipartUpload(context.Context, *s3.AbortMultipartUploadInput, ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	answer := a.call("abort", 0, nil)
	defer a.mu.Unlock()
	a.aborts++
	if a.upload != "Open" {
		a.misused("the abort of an upload that is not open")
	} else if answer == "ok" {
		a.upload = "Aborted"
	}
	if answer != "ok" {
		return nil, errSpecRefused
	}
	return &s3.AbortMultipartUploadOutput{}, nil
}

// HeadObject is asked after a completion that was told that there is no
// such upload. It does not wait: the spec has no step for it.
func (a *specAPI) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.stored {
		return nil, &smithy.GenericAPIError{Code: "NotFound"}
	}
	return &s3.HeadObjectOutput{ContentLength: new(int64(len(a.object) * specBlock)), ETag: &a.objectETag}, nil
}

// specDriver makes the steps of the spec happen in an uploader.
type specDriver struct {
	api    *specAPI
	u      *uploader
	cancel context.CancelFunc
	// returned gets the error of the write or the close that is being
	// served, and is nil if there is none.
	returned chan error
	closing  bool
	block    int

	acked      []int
	result     string
	closeCalls int
	closedN    int64
}

func newSpecDriver(t *testing.T, sizes specSizes) *specDriver {
	ctx, cancel := context.WithCancel(t.Context())
	d := &specDriver{
		api:    &specAPI{upload: "NoUpload", parts: map[int][]int{}},
		cancel: cancel,
		result: "Pending",
	}
	cfg := uploadConfig{
		partSize:     sizes.Part * specBlock,
		concurrency:  sizes.Slots,
		reorderLimit: sizes.Held * specBlock,
	}
	d.u = newUploader(ctx, d.api, "bucket", "key", cfg, func(n int64, _ error) {
		d.closeCalls++
		d.closedN = n
	})
	return d
}

// step makes an event of the spec happen, and lets the uploader go on
// until it waits.
func (d *specDriver) step(event mbt.Variant) error {
	var n int
	if strings.Contains(string(event), "(") {
		if err := event.Decode(&n); err != nil {
			return err
		}
	}
	var err error
	switch name := event.Name(); name {
	case "Write", "Close":
		if d.returned != nil {
			return fmt.Errorf("%s while the uploader serves another call", name)
		}
		d.returned = make(chan error, 1)
		d.closing, d.block = name == "Close", n
		if d.closing {
			go func() { d.returned <- d.u.Close() }()
			break
		}
		go func() {
			data := specBlockBytes(n)
			written, err := d.u.WriteAt(data, int64(n*specBlock))
			if (err == nil) != (written == len(data)) || (err != nil && written != 0) {
				err = fmt.Errorf("a write of %d bytes reported %d written and the error %v", len(data), written, err)
			}
			d.returned <- err
		}()
	case "Lose":
		d.u.TransferError(io.ErrUnexpectedEOF)
	case "Cancel":
		d.cancel()
	case "CreateOk":
		err = d.api.give("create", 0, "ok")
	case "CreateErr":
		err = d.api.give("create", 0, "err")
	case "PartOk":
		err = d.api.give("part", n, "ok")
	case "PartErr":
		err = d.api.give("part", n, "err")
	case "PutOk":
		err = d.api.give("put", 0, "ok")
	case "PutErr":
		err = d.api.give("put", 0, "err")
	case "CompleteOk":
		err = d.api.give("complete", 0, "ok")
	case "CompleteErr":
		err = d.api.give("complete", 0, "err")
	case "CompleteLost":
		err = d.api.give("complete", 0, "lost")
	case "AbortOk":
		err = d.api.give("abort", 0, "ok")
	case "AbortErr":
		err = d.api.give("abort", 0, "err")
	default:
		return fmt.Errorf("the test has no step for %s", event)
	}
	if err != nil {
		return err
	}
	synctest.Wait()
	select {
	case err := <-d.returned:
		d.returned = nil
		switch {
		case !d.closing && err == nil:
			d.acked = append(d.acked, d.block)
		case !d.closing:
		case d.result != "Pending" && err != nil:
			return fmt.Errorf("the second close failed: %w", err)
		case d.result != "Pending":
		case err == nil:
			d.result = "Stored"
		default:
			d.result = "Failed"
		}
	default:
	}
	return nil
}

// reason returns the error of an upload as the spec names it.
func specReason(err error) string {
	se, _ := errors.AsType[*storageError](err)
	switch {
	case err == nil:
		return "NoError"
	case err == errOverwrite:
		return "Overwrite"
	case err == errOutOfOrder:
		return "OutOfOrder"
	case err == errGap:
		return "Gap"
	case errors.Is(err, sftp.ErrSSHFxConnectionLost):
		return "Interrupted"
	case se != nil && errors.Is(se.cause, errSpecPart):
		return "PartFailed"
	case se != nil && errors.Is(se.cause, context.Canceled):
		return "Canceled"
	case se != nil && errors.Is(se.cause, errSpecRefused):
		return "StorageFailed"
	}
	return err.Error()
}

func sortedInts(s []int) []int {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

// compare compares the uploader and the storage service with a state of
// the spec.
func (d *specDriver) compare(want specState) error {
	var diffs []string
	differ := func(what string, got, want any) {
		if g, w := fmt.Sprint(got), fmt.Sprint(want); g != w {
			diffs = append(diffs, fmt.Sprintf("%s: %s, want %s", what, g, w))
		}
	}
	u, a := d.u, d.api

	// What the uploader waits for.
	a.mu.Lock()
	waits := "nothing"
	inFlight := map[int][]int{}
	for _, c := range a.pending {
		if c.kind == "part" {
			inFlight[c.part] = c.body
		} else {
			waits = c.kind
		}
	}
	wantWaits := map[mbt.Variant]string{"AwaitCreate": "create", "AwaitPut": "put", "AwaitComplete": "complete", "AwaitAbort": "abort"}[want.Up.Pc]
	if wantWaits == "" {
		wantWaits = "nothing"
	}
	differ("the request that the uploader waits for", waits, wantWaits)
	differ("the parts on their way", inFlight, want.Up.InFlight)

	// The storage service.
	differ("the upload", a.upload, want.Store.Upload)
	differ("the parts that are stored", a.parts, want.Store.Parts)
	differ("stored", a.stored, want.Store.Stored)
	differ("the object", a.object, want.Store.Object)
	differ("the aborts", a.aborts, want.Store.Aborts)
	differ("the misuse of the storage service", sortedStrings(a.misuse), sortedStrings(want.Store.Misuse))
	a.mu.Unlock()

	// What can be seen of the uploader while it serves a call.
	differ("a call is being served", d.returned != nil, want.Up.Op != "NoOp")
	differ("the bytes received", u.received.Load(), want.Up.Pos*specBlock)
	differ("the context of the requests is done", u.uploadCtx.Err() != nil, want.Up.Canceled)
	differ("the blocks whose writes were accepted", sortedInts(d.acked), sortedInts(want.Up.Acked))
	differ("the result of the close", d.result, want.Up.Result)
	u.resMu.Lock()
	done := []int{}
	for _, p := range u.parts {
		done = append(done, int(aws.ToInt32(p.PartNumber)))
	}
	differ("the parts that were confirmed", done, want.Up.Done)
	differ("a part has failed", u.uploadErr != nil, want.Up.PartFailed)
	u.resMu.Unlock()

	// The rest of it is behind its mutex, which a call that is being
	// served holds.
	if d.returned == nil {
		u.mu.Lock()
		held := []int{}
		for off := range u.pending {
			held = append(held, int(off)/specBlock)
		}
		differ("pos", u.pos, want.Up.Pos*specBlock)
		differ("the blocks that are held", sortedInts(held), sortedInts(want.Up.Held))
		differ("the part that is being filled", specBlocks(u.part), want.Up.Part)
		differ("the length of that part", u.partLen, len(want.Up.Part)*specBlock)
		differ("there is an upload", u.uploadID != "", want.Up.HasUpload)
		differ("the number of the last part", u.partNum, want.Up.PartNum)
		differ("the error", specReason(u.err), want.Up.Err)
		differ("the connection was lost", u.transferErr != nil, want.Up.Lost)
		differ("closed", u.closed, want.Up.Closed)
		u.mu.Unlock()
	}
	if want.Up.Pc == "Closed" {
		differ("the times the end of the upload was reported", d.closeCalls, 1)
		differ("the bytes it was reported with", d.closedN, want.Up.Pos*specBlock)
	} else {
		differ("the times the end of the upload was reported", d.closeCalls, 0)
	}
	if len(diffs) > 0 {
		return errors.New(strings.Join(diffs, "\n"))
	}
	return nil
}

func sortedStrings(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

// end lets the uploader come to its end, so that no goroutine is left:
// every request is refused, and the file is closed.
func (d *specDriver) end(t *testing.T) {
	closed := false
	for range 100 {
		synctest.Wait()
		d.api.mu.Lock()
		pending := slices.Clone(d.api.pending)
		d.api.mu.Unlock()
		for _, c := range pending {
			c.answer <- "err"
		}
		if len(pending) > 0 {
			continue
		}
		if d.returned != nil {
			<-d.returned
			d.returned = nil
		}
		if closed {
			d.cancel()
			return
		}
		closed = true
		d.returned = make(chan error, 1)
		go func() { d.returned <- d.u.Close() }()
	}
	t.Error("the uploader did not come to an end")
}

// TestUploaderFollowsTheSpec makes the runs of the spec happen in an
// uploader, and compares it and the storage service with the spec after
// each step. The storage service answers a request when the run says so,
// and until then the uploader waits as the spec says it does.
func TestUploaderFollowsTheSpec(t *testing.T) {
	sizes := mbt.Cases[specSizes](t, uploadSpecSizes)
	histories := mbt.Histories[specState](t, uploadSpecHistories)
	steps := 0
	for i, h := range histories {
		steps += len(h.States) - 1
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			// In FIPS 140 mode the uploader cannot tell that the object
			// is the one it sent (multipartETag), and takes a
			// completion whose answer was lost for a failure.
			events := make([]mbt.Variant, len(h.Steps))
			for n, s := range h.Steps[1:] {
				var with struct {
					E mbt.Variant `json:"e"`
				}
				if err := s.With(&with); err != nil {
					t.Fatal(err)
				}
				events[n+1] = with.E
			}
			if fips140.Enabled() && slices.Contains(events, "CompleteLost") {
				t.Skip("a lost completion is not recognized in FIPS 140 mode")
			}
			synctest.Test(t, func(t *testing.T) {
				d := newSpecDriver(t, sizes)
				defer d.end(t)
				h.Replay(t, func(n int) error { return d.step(events[n]) }, d.compare)
			})
		})
	}
	t.Logf("%d histories with %d steps", len(histories), steps)
}
