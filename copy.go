package sssftp

import (
	"context"
	"fmt"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// DefaultMaxRenameSize is the largest file that can be renamed if
// Server.MaxRenameSize is zero: what a single CopyObject copies.
const DefaultMaxRenameSize = 5 * 1024 * 1024 * 1024

const (
	// copyConcurrency is the number of parts of one object copied at once.
	copyConcurrency = 4
	// maxPartSize is the largest part S3 allows.
	maxPartSize = 5 * 1024 * 1024 * 1024
)

var (
	// maxCopySize is the largest object a single CopyObject can copy. A
	// larger one is copied in parts. It is a variable for tests, which
	// have no objects of that size.
	maxCopySize int64 = 5 * 1024 * 1024 * 1024
	// copyPartSize is the size of the parts a large object is copied in,
	// unless the object needs larger ones to fit in maxParts. A part is
	// one call to the storage service that carries no data and so says
	// nothing until it is done: it has to stay well within the stall
	// timeout on a storage service that copies slowly.
	copyPartSize int64 = 256 * 1024 * 1024
)

// copyLarge copies the object at src, which is larger than one CopyObject
// takes, to dst as a multipart upload whose parts are copied by the
// storage service. No data passes through the gateway.
//
// The copy is of the object as it was when its size was read: it fails if
// the object is replaced meanwhile. On any failure the multipart upload is
// aborted, and dst is as it was before.
func (h *handler) copyLarge(ctx context.Context, src, dst location) error {
	head, err := h.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &src.Bucket, Key: &src.Key})
	if err != nil {
		return err
	}
	size := aws.ToInt64(head.ContentLength)
	// This is the object that is copied, on the condition of its ETag.
	// It can be another one than the rename looked at a moment ago.
	if limit := h.renameLimit(); size > limit {
		return unsupported("renaming a file larger than " + sizeString(limit))
	}
	partSize := max(copyPartSize, (size+maxParts-1)/maxParts)
	if partSize > maxPartSize {
		return fmt.Errorf("an object of %d bytes cannot be copied in %d parts", size, maxParts)
	}

	// What CopyObject would have carried over by itself.
	created, err := h.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket:             &dst.Bucket,
		Key:                &dst.Key,
		ContentType:        head.ContentType,
		ContentEncoding:    head.ContentEncoding,
		ContentLanguage:    head.ContentLanguage,
		ContentDisposition: head.ContentDisposition,
		CacheControl:       head.CacheControl,
		Expires:            head.Expires,
		Metadata:           head.Metadata,
	})
	if err != nil {
		return err
	}
	uploadID := created.UploadId

	copyCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	source := copySource(src)
	count := int((size + partSize - 1) / partSize)
	parts := make([]types.CompletedPart, count)
	var (
		wg       sync.WaitGroup
		once     sync.Once
		firstErr error
	)
	sem := make(chan struct{}, copyConcurrency)
	for i := range count {
		select {
		case sem <- struct{}{}:
		case <-copyCtx.Done():
		}
		if copyCtx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			first := int64(i) * partSize
			last := min(first+partSize, size) - 1
			out, err := h.client.UploadPartCopy(copyCtx, &s3.UploadPartCopyInput{
				Bucket:            &dst.Bucket,
				Key:               &dst.Key,
				UploadId:          uploadID,
				PartNumber:        aws.Int32(int32(i + 1)),
				CopySource:        &source,
				CopySourceRange:   new(fmt.Sprintf("bytes=%d-%d", first, last)),
				CopySourceIfMatch: head.ETag,
			})
			if err != nil {
				once.Do(func() { firstErr = err })
				cancel()
				return
			}
			parts[i] = types.CompletedPart{PartNumber: aws.Int32(int32(i + 1))}
			if out.CopyPartResult != nil {
				parts[i].ETag = out.CopyPartResult.ETag
			}
		})
	}
	wg.Wait()
	err = firstErr
	if err == nil {
		// the connection ended, or the server is closing it
		err = ctx.Err()
	}
	if err == nil {
		_, err = h.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
			Bucket:          &dst.Bucket,
			Key:             &dst.Key,
			UploadId:        uploadID,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
		})
		// The upload can be gone because it was completed: by a request
		// whose answer was lost.
		if isNoSuchUpload(err) && multipartStored(ctx, h.client, dst.Bucket, dst.Key, parts, size) {
			err = nil
		}
	}
	if err != nil {
		abortCtx, cancelAbort := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
		defer cancelAbort()
		// A failed abort leaves parts behind. Operators are expected to
		// expire incomplete multipart uploads on the storage service.
		_, _ = h.client.AbortMultipartUpload(abortCtx, &s3.AbortMultipartUploadInput{
			Bucket:   &dst.Bucket,
			Key:      &dst.Key,
			UploadId: uploadID,
		})
		return err
	}
	return nil
}
