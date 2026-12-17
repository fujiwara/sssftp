package sssftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/pkg/sftp"
)

const (
	// DefaultPartSize is the size of each part of a multipart upload,
	// unless the Server has a PartSize of its own.
	DefaultPartSize = 8 * 1024 * 1024
	// DefaultUploadConcurrency is the number of parts of one file uploaded in parallel.
	DefaultUploadConcurrency = 2
	// DefaultReorderBufferSize is the amount of out-of-order data held per file.
	DefaultReorderBufferSize = 16 * 1024 * 1024

	maxParts     = MaxParts
	abortTimeout = 30 * time.Second
)

// Errors for write patterns that cannot be streamed to S3.
var (
	errOutOfOrder = fmt.Errorf("data arrived too far out of order: %w", sftp.ErrSSHFxFailure)
	errOverwrite  = fmt.Errorf("overwriting data already written is not supported: %w", sftp.ErrSSHFxOpUnsupported)
	errGap        = fmt.Errorf("file has a gap (resume and append are not supported): %w", sftp.ErrSSHFxFailure)
	errTooLarge   = fmt.Errorf("file is too large: %w", sftp.ErrSSHFxFailure)
	errClosed     = fmt.Errorf("file is closed: %w", sftp.ErrSSHFxFailure)
)

// firstPartInitialSize is the capacity the buffer of the first part of an
// upload starts with.
const firstPartInitialSize = 64 << 10

type uploadConfig struct {
	// partSize is the size of every part. partSizer, if set, decides the
	// size of each part instead.
	partSize     int
	partSizer    func(partNumber int) (int, error)
	concurrency  int
	reorderLimit int
}

// uploader receives the writes of one SFTP file handle and streams them to S3.
//
// Writes can arrive out of order. Data ahead of the contiguous position waits
// in memory until the gap before it is filled. Contiguous data is cut into
// parts of a multipart upload. A file smaller than one part is sent with a
// single PutObject.
type uploader struct {
	ctx    context.Context
	client uploadAPI
	bucket string
	key    string
	cfg    uploadConfig
	// onClose is called once when the upload finishes or fails.
	onClose func(written int64, err error)
	// act, if set, is told when a write or the close is being served.
	act *activity

	// received is pos, readable without mu: Close holds mu for as long as
	// completing the upload takes.
	received atomic.Int64

	mu           sync.Mutex
	pos          int64            // contiguous position: bytes received without a gap
	part         []byte           // the part being filled
	partCap      int              // the size at which it is full
	pending      map[int64][]byte // chunks ahead of pos, keyed by offset
	pendingBytes int
	uploadID     string
	partNum      int32
	err          error // sticky error; the upload is aborted once it is set
	transferErr  error
	closed       bool

	uploadCtx    context.Context
	cancelUpload context.CancelFunc
	sem          chan struct{}
	wg           sync.WaitGroup

	resMu     sync.Mutex // guards parts and uploadErr, written by upload goroutines
	parts     []types.CompletedPart
	uploadErr error
}

func newUploader(ctx context.Context, client uploadAPI, bucket, key string, cfg uploadConfig, onClose func(int64, error)) *uploader {
	uploadCtx, cancel := context.WithCancel(ctx)
	return &uploader{
		ctx:          ctx,
		client:       client,
		bucket:       bucket,
		key:          key,
		cfg:          cfg,
		onClose:      onClose,
		pending:      make(map[int64][]byte),
		uploadCtx:    uploadCtx,
		cancelUpload: cancel,
		sem:          make(chan struct{}, cfg.concurrency),
	}
}

// WriteAt implements io.WriterAt. It is safe for concurrent use.
func (u *uploader) WriteAt(p []byte, off int64) (int, error) {
	defer u.act.begin()()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return 0, errClosed
	}
	if err := u.checkErr(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	switch {
	case off < u.pos:
		return 0, u.fail(errOverwrite)
	case off > u.pos:
		if _, dup := u.pending[off]; dup {
			return 0, u.fail(errOverwrite)
		}
		if u.pendingBytes+len(p) > u.cfg.reorderLimit {
			return 0, u.fail(errOutOfOrder)
		}
		// p is reused by the caller after WriteAt returns.
		u.pending[off] = bytes.Clone(p)
		u.pendingBytes += len(p)
		return len(p), nil
	}
	if err := u.appendData(p); err != nil {
		return 0, u.fail(err)
	}
	// Chunks that were waiting may now be contiguous.
	for {
		chunk, ok := u.pending[u.pos]
		if !ok {
			break
		}
		delete(u.pending, u.pos)
		u.pendingBytes -= len(chunk)
		if err := u.appendData(chunk); err != nil {
			return 0, u.fail(err)
		}
	}
	return len(p), nil
}

// appendData adds contiguous data, uploading parts as they fill up.
func (u *uploader) appendData(data []byte) error {
	for len(data) > 0 {
		if u.part == nil {
			// Before the size of another part is asked for: a PartSizer
			// is promised part numbers up to MaxParts.
			if u.partNum >= maxParts {
				return errTooLarge
			}
			size := u.cfg.partSize
			if u.cfg.partSizer != nil {
				var err error
				if size, err = u.cfg.partSizer(int(u.partNum) + 1); err != nil {
					// The embedding program's own error, and its
					// text: not one of the storage service.
					if isSFTPStatus(err) {
						return err
					}
					return fmt.Errorf("%w: %w", sftp.ErrSSHFxFailure, err)
				}
			}
			u.partCap = size
			if u.partNum == 0 {
				// Most files are smaller than a part: the first part
				// starts small and grows with what is written. A file
				// that fills it has shown that it is large, and its
				// other parts are allocated whole.
				size = min(size, firstPartInitialSize)
			}
			u.part = make([]byte, 0, size)
		}
		n := min(u.partCap-len(u.part), len(data))
		if need := len(u.part) + n; need > cap(u.part) {
			// doubling, so that all the copying is less than the part
			grown := make([]byte, len(u.part), min(u.partCap, max(need, 2*cap(u.part))))
			copy(grown, u.part)
			u.part = grown
		}
		u.part = append(u.part, data[:n]...)
		u.pos += int64(n)
		u.received.Store(u.pos)
		data = data[n:]
		if len(u.part) == u.partCap {
			if err := u.flushPart(); err != nil {
				return err
			}
		}
	}
	return nil
}

// flushPart starts uploading the current part. It blocks while all upload
// slots are busy, which pushes back on the client.
func (u *uploader) flushPart() error {
	if u.partNum >= maxParts {
		return errTooLarge
	}
	if u.uploadID == "" {
		out, err := u.client.CreateMultipartUpload(u.uploadCtx, &s3.CreateMultipartUploadInput{
			Bucket: &u.bucket,
			Key:    &u.key,
		})
		if err != nil {
			return sftpError(err)
		}
		u.uploadID = aws.ToString(out.UploadId)
	}
	u.partNum++
	num, body := u.partNum, u.part
	u.part = nil

	select {
	case u.sem <- struct{}{}:
	case <-u.uploadCtx.Done():
		return sftpError(u.uploadCtx.Err())
	}
	u.wg.Go(func() {
		defer func() { <-u.sem }()
		out, err := u.client.UploadPart(u.uploadCtx, &s3.UploadPartInput{
			Bucket:     &u.bucket,
			Key:        &u.key,
			UploadId:   &u.uploadID,
			PartNumber: &num,
			Body:       bytes.NewReader(body),
		})
		u.resMu.Lock()
		defer u.resMu.Unlock()
		if err != nil {
			if u.uploadErr == nil {
				u.uploadErr = sftpError(err)
			}
			return
		}
		u.parts = append(u.parts, types.CompletedPart{ETag: out.ETag, PartNumber: &num})
	})
	return nil
}

// checkErr returns the sticky error, picking up failures of part uploads.
func (u *uploader) checkErr() error {
	if u.err != nil {
		return u.err
	}
	u.resMu.Lock()
	err := u.uploadErr
	u.resMu.Unlock()
	if err != nil {
		return u.fail(err)
	}
	return nil
}

// fail records err, aborts the upload, and releases buffers. It returns err.
func (u *uploader) fail(err error) error {
	if u.err != nil {
		return u.err
	}
	u.err = err
	u.cancelUpload()
	u.wg.Wait()
	if u.uploadID != "" {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(u.ctx), abortTimeout)
		defer cancel()
		// A failed abort leaves parts behind. Operators are expected to
		// expire incomplete multipart uploads on the storage service.
		_, _ = u.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
			Bucket:   &u.bucket,
			Key:      &u.key,
			UploadId: &u.uploadID,
		})
	}
	u.part = nil
	u.pending = nil
	u.pendingBytes = 0
	return err
}

// TransferError implements sftp.TransferError. It is called before Close when
// the connection ends while the file is still open.
func (u *uploader) TransferError(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.transferErr = err
}

// Close completes the upload. The object becomes visible only if Close succeeds.
func (u *uploader) Close() error {
	// Completing a large upload can take long; it is not idleness.
	defer u.act.begin()()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil
	}
	u.closed = true
	err := u.finish()
	u.cancelUpload()
	if u.onClose != nil {
		u.onClose(u.pos, err)
	}
	return err
}

func (u *uploader) finish() error {
	if u.transferErr != nil {
		return u.fail(fmt.Errorf("upload interrupted: %w", errors.Join(sftp.ErrSSHFxConnectionLost, u.transferErr)))
	}
	if err := u.checkErr(); err != nil {
		return err
	}
	if len(u.pending) > 0 {
		return u.fail(errGap)
	}
	if u.uploadID == "" {
		_, err := u.client.PutObject(u.uploadCtx, &s3.PutObjectInput{
			Bucket: &u.bucket,
			Key:    &u.key,
			Body:   bytes.NewReader(u.part),
		})
		u.part = nil
		if err != nil {
			return u.fail(sftpError(err))
		}
		return nil
	}
	if len(u.part) > 0 {
		if err := u.flushPart(); err != nil {
			return u.fail(err)
		}
	}
	u.wg.Wait()
	if err := u.checkErr(); err != nil {
		return err
	}
	slices.SortFunc(u.parts, func(a, b types.CompletedPart) int {
		return int(*a.PartNumber - *b.PartNumber)
	})
	_, err := u.client.CompleteMultipartUpload(u.uploadCtx, &s3.CompleteMultipartUploadInput{
		Bucket:          &u.bucket,
		Key:             &u.key,
		UploadId:        &u.uploadID,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: u.parts},
	})
	if err != nil {
		// The upload can be gone because it was completed: by a request
		// whose answer was lost.
		if isNoSuchUpload(err) && multipartStored(u.uploadCtx, u.client, u.bucket, u.key, u.parts, u.pos) {
			return nil
		}
		return u.fail(sftpError(err))
	}
	return nil
}
