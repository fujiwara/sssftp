package sssftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/pkg/sftp"
)

const (
	// readWindow is the most data behind the newest byte read that stays
	// buffered, to serve requests that arrive out of order. It is what
	// clients need that send many requests at once: about 2 MiB for
	// rclone, 3 MiB for paramiko, and close to 4 MiB for OpenSSH asked
	// for requests larger than the server answers whole.
	readWindow = 4 * 1024 * 1024
	// readWindowInitial is the window an open file starts with: the 64
	// requests of 32 KiB that OpenSSH and rclone have outstanding at
	// once, which is as far out of order as they get, also when many
	// downloads share the processors. A request that shows it to be too
	// small makes it readWindow.
	readWindowInitial = 2 * 1024 * 1024
	// readSkipLimit is how far ahead of the stream a request may be before
	// the stream is restarted at the requested offset instead of read through.
	readSkipLimit = 4 * 1024 * 1024
	// readBehind is how far before the requested offset a new stream starts.
	// The first request to arrive is often not the one with the lowest offset.
	readBehind = 512 * 1024
	// readSlack is the room in the buffer beyond the window, for the
	// request being served. pkg/sftp answers at most 32 KiB at once.
	readSlack = 64 * 1024
	// readInitialBuffer is the size the buffer of an open file starts
	// with. It doubles as the file is read, up to maxReadBuffer.
	readInitialBuffer = 64 * 1024
	// maxReadBuffer is the size the buffer of an open file grows to, for
	// requests of up to readSlack bytes.
	maxReadBuffer = readWindow + readSlack
)

// readSizes are the sizes a reader works with. They are those of the
// constants above, except in tests, which read objects of kilobytes.
type readSizes struct {
	window, windowInitial, skipLimit, behind, slack, initialBuffer int64
}

var defaultReadSizes = readSizes{
	window:        readWindow,
	windowInitial: readWindowInitial,
	skipLimit:     readSkipLimit,
	behind:        readBehind,
	slack:         readSlack,
	initialBuffer: readInitialBuffer,
}

// maxBuffer is the size the buffer grows to, for requests of up to slack
// bytes.
func (sz readSizes) maxBuffer() int64 { return sz.window + sz.slack }

// reader serves the reads of one SFTP file handle from an S3 object.
//
// SFTP clients read a file as many small requests that are nearly, but not
// exactly, sequential. reader keeps one streaming GetObject open and a window
// of recently read data, so those requests do not each cost a request to S3.
// A request outside the window restarts the stream at its offset.
//
// The window is a ring: the newest data overwrites the oldest, so nothing
// is moved and the buffer is no larger than the window and one request.
// It starts small and grows when the client turns out to need more.
type reader struct {
	ctx    context.Context
	client getObjectAPI
	bucket string
	key    string
	size   int64
	// etag, if set, is the ETag of the object whose size is size. Every
	// stream is asked for on the condition that the object still has it,
	// so that a download is of one object: see open.
	etag *string
	// onClose is called once with the number of bytes served, the number
	// of streams that took, and the first error a read failed with.
	onClose func(read int64, streams int, err error)
	// act, if set, is told when a read is being served.
	act *activity
	// throttle, if set, makes a read wait for the bytes it asks for, and
	// throttled is how long that held the download up.
	throttle  *throttle
	throttled waitTime

	mu       sync.Mutex
	body     io.ReadCloser // stream positioned at bufStart+held
	buf      []byte        // ring holding data of the object from bufStart
	head     int           // index in buf of the byte at bufStart
	held     int           // bytes of the object in buf
	bufStart int64
	served   int64
	streams  int // streams opened: GetObject calls
	// sz are the sizes of the window and the buffer.
	sz readSizes
	// window is how much behind the newest byte read is kept:
	// sz.windowInitial, or sz.window once a request needed more.
	window int64
	// streamStart is the offset the stream began at.
	streamStart int64
	firstErr    error
	closed      bool
}

func newReader(ctx context.Context, client getObjectAPI, bucket, key string, size int64, onClose func(int64, int, error)) *reader {
	return &reader{ctx: ctx, client: client, bucket: bucket, key: key, size: size, onClose: onClose, sz: defaultReadSizes, window: defaultReadSizes.windowInitial}
}

// ReadAt implements io.ReaderAt. It is safe for concurrent use.
func (r *reader) ReadAt(p []byte, off int64) (int, error) {
	defer r.act.begin()()
	// Before the lock, which a Close needs: for the bytes that the client
	// will be sent, which are fewer at the end of the file.
	if r.throttle != nil && off < r.size {
		start := time.Now()
		waited, ok := r.throttle.download(int(min(int64(len(p)), r.size-off)))
		r.throttled.add(start, waited)
		if !ok {
			return 0, errThrottledConnGone
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, errClosed
	}
	if off >= r.size {
		return 0, io.EOF
	}
	end := min(off+int64(len(p)), r.size)
	streamPos := r.bufStart + int64(r.held)
	if r.body != nil && off < r.bufStart && off >= r.streamStart && streamPos-off <= r.sz.maxBuffer() {
		// The stream has passed this request and its data is gone from
		// the buffer, but the buffer of the full window would have had
		// it: this client is further out of order than the window
		// allows for. It gets the whole window at once, and a new
		// stream that is read from where that buffer would begin up to
		// where the old one was, since the requests sent along with
		// this one can be anywhere in between, or just ahead. A new
		// stream is then paid for once per file.
		r.window = r.sz.window
		start := max(r.streamStart, streamPos-r.sz.maxBuffer())
		if err := r.restart(start); err != nil {
			r.failed(err)
			return 0, err
		}
		if err := r.fillResuming(max(start, streamPos-r.sz.slack), streamPos); err != nil {
			r.reset()
			err = sftpError(err)
			r.failed(err)
			return 0, err
		}
	} else if r.body == nil || off < r.bufStart || off > streamPos+r.sz.skipLimit {
		if err := r.restart(max(0, off-r.sz.behind)); err != nil {
			r.failed(err)
			return 0, err
		}
	}
	if err := r.fillResuming(off, end); err != nil {
		r.reset()
		err = sftpError(err)
		r.failed(err)
		return 0, err
	}
	n := r.copyOut(p[:end-off], off)
	r.served += int64(n)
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

// restart opens a new stream at off and drops what is buffered.
func (r *reader) restart(off int64) error {
	r.reset()
	body, err := r.open(off)
	if err != nil {
		return err
	}
	r.body = body
	r.bufStart = off
	r.streamStart = off
	return nil
}

// open asks for a stream of the object from off on.
//
// The size of the object was read when the file was opened, and a
// download can take several streams. An object that is replaced meanwhile
// would give the client bytes of two objects, cut or padded to the size of
// the first, and no error. So a stream is asked for on the condition that
// the object is still the one whose size was read, and the read fails if
// it is not.
func (r *reader) open(off int64) (io.ReadCloser, error) {
	r.streams++
	out, err := r.client.GetObject(r.ctx, &s3.GetObjectInput{
		Bucket:  &r.bucket,
		Key:     &r.key,
		Range:   new(fmt.Sprintf("bytes=%d-", off)),
		IfMatch: r.etag,
	})
	if err != nil {
		if ae, ok := errors.AsType[smithy.APIError](err); ok && ae.ErrorCode() == "PreconditionFailed" {
			return nil, &storageError{msg: "the file was replaced while it was read", cause: err}
		}
		return nil, sftpError(err)
	}
	return out.Body, nil
}

// streamRetries is how many new streams one read opens in place of a
// stream that broke, before it fails.
const streamRetries = 2

// fillResuming is fill, on a stream that is opened again where it broke.
//
// The SDK attempts a GetObject again until it has an answer, but the body
// is read after that, and a connection that is lost in the middle of it
// is nobody's to retry but the reader's. Without this, one such loss
// fails a download that may have run for hours.
func (r *reader) fillResuming(off, end int64) error {
	err := r.fill(off, end)
	for range streamRetries {
		if err == nil || !r.brokenStream(err) {
			return err
		}
		if err := r.resume(); err != nil {
			return err
		}
		err = r.fill(off, end)
	}
	return err
}

// brokenStream reports whether err, of a read of the stream, is one that
// a new stream can help: not when the connection of the client has ended,
// and not when the stream was ended by the stall timeout, after which the
// client has waited long enough.
func (r *reader) brokenStream(err error) bool {
	if r.ctx.Err() != nil {
		return false
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return false
	}
	return true
}

// resume opens a new stream where the one that broke had got to. What is
// buffered stays: to the reads it is the same stream.
func (r *reader) resume() error {
	r.body.Close()
	r.body = nil
	body, err := r.open(r.bufStart + int64(r.held))
	if err != nil {
		return err
	}
	r.body = body
	return nil
}

// fill reads the stream on until the buffer holds the object up to end,
// for a request that starts at offset off, which is not before what the
// buffer holds.
func (r *reader) fill(off, end int64) error {
	streamPos := r.bufStart + int64(r.held)
	if end <= streamPos {
		return nil
	}
	// The buffer has to hold the request whole, and holds the window
	// before it if it can. It is no larger than the object.
	limit := int(min(r.size, r.window+max(r.sz.slack, end-off)))
	if skip := end - streamPos - int64(limit); skip > 0 {
		// The request is further ahead than the buffer is large: what
		// would not stay in it is read and thrown away.
		n, err := io.CopyN(io.Discard, r.body, skip)
		r.head, r.held = 0, 0
		r.bufStart = streamPos + n
		if err != nil {
			return err
		}
		streamPos = r.bufStart
	}
	need := int(end - streamPos)
	if r.held+need > len(r.buf) && len(r.buf) < limit {
		r.grow(min(limit, max(r.held+need, 2*len(r.buf), int(r.sz.initialBuffer))))
	}
	if over := r.held + need - len(r.buf); over > 0 {
		// The newest data takes the place of the oldest. None of that is
		// part of the request: the buffer is at least as large as it.
		r.head = (r.head + over) % len(r.buf)
		r.held -= over
		r.bufStart += int64(over)
	}
	for need > 0 {
		// the free part of the ring up to its end, then from its start
		at := (r.head + r.held) % len(r.buf)
		n, err := io.ReadFull(r.body, r.buf[at:min(at+need, len(r.buf))])
		r.held += n
		need -= n
		if err != nil {
			return err
		}
	}
	return nil
}

// grow replaces the buffer with one of the given size, which is not less
// than what it holds.
func (r *reader) grow(size int) {
	grown := make([]byte, size)
	r.copyOut(grown[:r.held], r.bufStart)
	r.buf, r.head = grown, 0
}

// copyOut copies the data of the object at offset off, which the buffer
// holds, to p.
func (r *reader) copyOut(p []byte, off int64) int {
	if len(p) == 0 {
		return 0
	}
	at := (r.head + int(off-r.bufStart)) % len(r.buf)
	n := copy(p, r.buf[at:])
	return n + copy(p[n:], r.buf)
}

func (r *reader) reset() {
	if r.body != nil {
		r.body.Close()
		r.body = nil
	}
	// the buffer is kept for the next stream
	r.head, r.held = 0, 0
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
		r.onClose(r.served, r.streams, r.firstErr)
	}
	return nil
}
