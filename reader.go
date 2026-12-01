package sssftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/pkg/sftp"
)

const (
	// readWindow is how much data behind the newest byte read stays buffered,
	// to serve requests that arrive slightly out of order.
	readWindow = 4 * 1024 * 1024
	// readSkipLimit is how far ahead of the stream a request may be before
	// the stream is restarted at the requested offset instead of read through.
	readSkipLimit = 4 * 1024 * 1024
	// readBehind is how far before the requested offset a new stream starts.
	// The first request to arrive is often not the one with the lowest offset.
	readBehind = 512 * 1024
)

// reader serves the reads of one SFTP file handle from an S3 object.
//
// SFTP clients read a file as many small requests that are nearly, but not
// exactly, sequential. reader keeps one streaming GetObject open and a window
// of recently read data, so those requests do not each cost a request to S3.
// A request outside the window restarts the stream at its offset.
type reader struct {
	ctx    context.Context
	client getObjectAPI
	bucket string
	key    string
	size   int64
	// onClose is called once with the number of bytes served and the
	// first error a read failed with.
	onClose func(read int64, err error)
	// act, if set, is told when a read is being served.
	act *activity

	mu       sync.Mutex
	body     io.ReadCloser // stream positioned at bufStart+len(buf)
	buf      []byte        // data of the object starting at bufStart
	bufStart int64
	served   int64
	firstErr error
	closed   bool
}

func newReader(ctx context.Context, client getObjectAPI, bucket, key string, size int64, onClose func(int64, error)) *reader {
	return &reader{ctx: ctx, client: client, bucket: bucket, key: key, size: size, onClose: onClose}
}

// ReadAt implements io.ReaderAt. It is safe for concurrent use.
func (r *reader) ReadAt(p []byte, off int64) (int, error) {
	defer r.act.begin()()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, errClosed
	}
	if off >= r.size {
		return 0, io.EOF
	}
	end := min(off+int64(len(p)), r.size)
	streamPos := r.bufStart + int64(len(r.buf))
	if r.body == nil || off < r.bufStart || off > streamPos+readSkipLimit {
		streamPos = max(0, off-readBehind)
		if err := r.restart(streamPos); err != nil {
			r.failed(err)
			return 0, err
		}
	}
	if need := end - streamPos; need > 0 {
		if err := r.fill(int(need), off); err != nil {
			r.reset()
			err = sftpError(err)
			r.failed(err)
			return 0, err
		}
	}
	n := copy(p, r.buf[off-r.bufStart:end-r.bufStart])
	r.served += int64(n)
	r.trim()
	if end == r.size && n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// failed remembers the first error of the transfer. The caller holds r.mu.
func (r *reader) failed(err error) {
	if r.firstErr == nil {
		r.firstErr = err
	}
}

// TransferError implements sftp.TransferError. It is called before Close
// when the connection ends while the file is still open: the download was
// interrupted, however the reads so far went.
func (r *reader) TransferError(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failed(fmt.Errorf("download interrupted: %w", errors.Join(sftp.ErrSSHFxConnectionLost, err)))
}

// restart opens a new stream at off and drops the buffer.
func (r *reader) restart(off int64) error {
	r.reset()
	out, err := r.client.GetObject(r.ctx, &s3.GetObjectInput{
		Bucket: &r.bucket,
		Key:    &r.key,
		Range:  new(fmt.Sprintf("bytes=%d-", off)),
	})
	if err != nil {
		return sftpError(err)
	}
	r.body = out.Body
	r.bufStart = off
	return nil
}

// readSlack is the room in the buffer beyond what trimming and skipping
// leave in it, for the request being served.
const readSlack = 1024 * 1024

// maxReadBuffer is the size the buffer of an open file is made with, and
// stays at for requests of up to readSlack bytes: the window, a skip
// ahead, and the request.
const maxReadBuffer = readWindow + readSkipLimit + readSlack

// fill reads n more bytes from the stream into the buffer, for a request
// that starts at offset off of the object.
func (r *reader) fill(n int, off int64) error {
	cur := len(r.buf)
	if cap(r.buf)-cur < n && cur > readWindow {
		// Make room first by dropping all but the window: a request that
		// skips ahead reads more at once than the buffer has room for
		// behind what it already holds. Nothing the request itself is
		// served from is dropped.
		if n := min(cur-readWindow, int(off-r.bufStart)); n > 0 {
			r.drop(n)
			cur = len(r.buf)
		}
	}
	if cap(r.buf)-cur < n {
		// One buffer serves the whole file: room is made in it instead of
		// a new one being made, which at a few megabytes for every few
		// megabytes read was most of the memory of a download. It is no
		// larger than the rest of the object, and grows past
		// maxReadBuffer only for a single request larger than readSlack.
		rest := r.size - r.bufStart
		size := max(cur+n, int(min(rest, maxReadBuffer)))
		grown := make([]byte, cur, size)
		copy(grown, r.buf)
		r.buf = grown
	}
	r.buf = r.buf[:cur+n]
	read, err := io.ReadFull(r.body, r.buf[cur:])
	r.buf = r.buf[:cur+read]
	return err
}

// trim drops old data once the buffer holds more than twice the window. It
// moves what is kept to the front of the same buffer.
func (r *reader) trim() {
	if len(r.buf) > 2*readWindow {
		r.drop(len(r.buf) - readWindow)
	}
}

// drop removes the first n bytes of the buffer, moving the rest to its
// front.
func (r *reader) drop(n int) {
	kept := copy(r.buf, r.buf[n:])
	r.buf = r.buf[:kept]
	r.bufStart += int64(n)
}

func (r *reader) reset() {
	if r.body != nil {
		r.body.Close()
		r.body = nil
	}
	// the buffer is kept for the next stream
	r.buf = r.buf[:0]
	r.bufStart = 0
}

// Close releases the stream.
func (r *reader) Close() error {
	defer r.act.begin()()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.reset()
	r.buf = nil
	if r.onClose != nil {
		r.onClose(r.served, r.firstErr)
	}
	return nil
}
