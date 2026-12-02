package sssftp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// copyAPI is a storage service that holds one object of a size and records
// how it is copied in parts. Any other call of the embedded nil interface
// panics.
type copyAPI struct {
	s3API
	size    int64
	failAt  int32 // the part number whose copy fails, if not zero
	mu      sync.Mutex
	created *s3.CreateMultipartUploadInput
	ranges  map[int32]string
	ifMatch map[string]bool
	done    []types.CompletedPart
	aborted bool
}

func (a *copyAPI) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return &s3.HeadObjectOutput{
		ContentLength: &a.size,
		ETag:          new(`"source-etag"`),
		ContentType:   new("text/csv"),
		Metadata:      map[string]string{"origin": "test"},
	}, nil
}

func (a *copyAPI) CreateMultipartUpload(_ context.Context, in *s3.CreateMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	a.created = in
	return &s3.CreateMultipartUploadOutput{UploadId: new("upload-1")}, nil
}

func (a *copyAPI) UploadPartCopy(ctx context.Context, in *s3.UploadPartCopyInput, _ ...func(*s3.Options)) (*s3.UploadPartCopyOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n := aws.ToInt32(in.PartNumber)
	if n == a.failAt {
		return nil, errors.New("the copy of a part failed")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ranges == nil {
		a.ranges = map[int32]string{}
		a.ifMatch = map[string]bool{}
	}
	a.ranges[n] = aws.ToString(in.CopySourceRange)
	a.ifMatch[aws.ToString(in.CopySourceIfMatch)] = true
	return &s3.UploadPartCopyOutput{CopyPartResult: &types.CopyPartResult{ETag: new(fmt.Sprintf(`"part-%d"`, n))}}, nil
}

func (a *copyAPI) CompleteMultipartUpload(_ context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	a.done = in.MultipartUpload.Parts
	return &s3.CompleteMultipartUploadOutput{}, nil
}

func (a *copyAPI) AbortMultipartUpload(context.Context, *s3.AbortMultipartUploadInput, ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	a.aborted = true
	return &s3.AbortMultipartUploadOutput{}, nil
}

func TestCopyLarge(t *testing.T) {
	const gib = 1 << 30
	src := location{Bucket: "bucket", Key: "dir/a b+c.bin"}
	dst := location{Bucket: "other", Key: "moved.bin"}

	t.Run("parts", func(t *testing.T) {
		// 6 GiB and one byte: 24 parts of 256 MiB and one of a byte
		api := &copyAPI{size: 6*gib + 1}
		h := &handler{client: api}
		if err := h.copyLarge(t.Context(), src, dst); err != nil {
			t.Fatal(err)
		}
		if len(api.done) != 25 {
			t.Fatalf("the upload was completed with %d parts, want 25", len(api.done))
		}
		var next int64
		for i, part := range api.done {
			n := int32(i + 1)
			if aws.ToInt32(part.PartNumber) != n || aws.ToString(part.ETag) != fmt.Sprintf(`"part-%d"`, n) {
				t.Fatalf("part %d was completed as number %d with ETag %s", n, aws.ToInt32(part.PartNumber), aws.ToString(part.ETag))
			}
			last := min(next+copyPartSize, api.size) - 1
			if want := fmt.Sprintf("bytes=%d-%d", next, last); api.ranges[n] != want {
				t.Fatalf("part %d was copied from %s, want %s", n, api.ranges[n], want)
			}
			next = last + 1
		}
		if next != api.size {
			t.Errorf("the parts cover %d bytes, want %d", next, api.size)
		}
		if len(api.ifMatch) != 1 || !api.ifMatch[`"source-etag"`] {
			t.Errorf("the parts were copied on the condition of the ETags %v, want that of the object", api.ifMatch)
		}
		if got := aws.ToString(api.created.Bucket) + "/" + aws.ToString(api.created.Key); got != "other/moved.bin" {
			t.Errorf("the upload was created at %s", got)
		}
		if aws.ToString(api.created.ContentType) != "text/csv" || api.created.Metadata["origin"] != "test" {
			t.Errorf("the content type and metadata of the object were not carried over: %q, %v",
				aws.ToString(api.created.ContentType), api.created.Metadata)
		}
		if api.aborted {
			t.Error("the upload was aborted")
		}
	})

	t.Run("more than 10,000 parts of the usual size", func(t *testing.T) {
		api := &copyAPI{size: 4 << 40} // 4 TiB
		h := &handler{client: api}
		if err := h.copyLarge(t.Context(), src, dst); err != nil {
			t.Fatal(err)
		}
		if len(api.done) > maxParts {
			t.Errorf("the upload was completed with %d parts, more than S3 allows", len(api.done))
		}
		numbers := make([]int32, 0, len(api.ranges))
		for n := range api.ranges {
			numbers = append(numbers, n)
		}
		if len(numbers) != len(api.done) || slices.Max(numbers) != int32(len(api.done)) {
			t.Errorf("%d parts were copied, the highest number %d, and %d completed", len(numbers), slices.Max(numbers), len(api.done))
		}
	})

	t.Run("a part fails", func(t *testing.T) {
		api := &copyAPI{size: 6 * gib, failAt: 7}
		h := &handler{client: api}
		err := h.copyLarge(t.Context(), src, dst)
		if err == nil || err.Error() != "the copy of a part failed" {
			t.Errorf("the copy ended with %v, want the error of the part", err)
		}
		if api.done != nil {
			t.Error("the upload was completed although a part failed")
		}
		if !api.aborted {
			t.Error("the upload was not aborted")
		}
	})

	t.Run("the connection ends", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		api := &copyAPI{size: 6 * gib}
		h := &handler{client: api}
		if err := h.copyLarge(ctx, src, dst); !errors.Is(err, context.Canceled) {
			t.Errorf("the copy ended with %v, want the cancellation", err)
		}
		if api.done != nil || !api.aborted {
			t.Errorf("completed: %v, aborted: %v, want an abort and no completion", api.done != nil, api.aborted)
		}
	})
}

func TestSizeString(t *testing.T) {
	for n, want := range map[int64]string{
		5 << 30:     "5 GiB",
		100 << 30:   "100 GiB",
		2 << 40:     "2 TiB",
		1536 << 20:  "1536 MiB",
		16 << 20:    "16 MiB",
		1000:        "1000 bytes",
		5<<30 + 1:   "5368709121 bytes",
		1 << 40:     "1 TiB",
		1<<40 + 1e6: "1099512627776 bytes",
	} {
		if got := sizeString(n); got != want {
			t.Errorf("sizeString(%d) = %q, want %q", n, got, want)
		}
	}
}
