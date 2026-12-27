package sssftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/pkg/sftp"
)

// handler serves the SFTP requests of one connection against S3.
type handler struct {
	ctx       context.Context
	client    s3API
	resolver  pathResolver
	uploadCfg uploadConfig
	// maxRenameSize is the size of the largest file that can be renamed,
	// or zero for DefaultMaxRenameSize.
	maxRenameSize int64
	emit          func(ev *Event)
	logger        *slog.Logger
	// act, if set, is told when a request is being served, for the idle
	// timeout.
	act *activity
	// home is the directory relative paths start at.
	home string
	// connGone, if set, is done when the connection has ended, or has
	// been told to by a Shutdown that stopped waiting. ctx is done only
	// after the sessions of the connection have ended as well.
	connGone context.Context
	// conn, if set, is told which files and directories are open, for
	// Shutdown.
	conn *connState
	// throttle, if set, slows the transfers down to the rates the
	// connection is limited to.
	throttle *throttle
	// acquireUpload, if set, counts an upload against the limits of the
	// server and of the tenant and returns the function that takes it
	// off again, or the error to refuse the upload with.
	acquireUpload func() (release func(), err error)
	// observer is told of each operation. user and tenant are what it is
	// told of the connection.
	observer Observer
	user     string
	tenant   string

	// uploads are the files being written on this connection. Their
	// objects do not exist in S3 until they are closed, but clients stat a
	// file they have just opened for writing.
	//
	// A path can be open more than once. Each open is kept until it is
	// closed, the newest last.
	uploadsMu sync.Mutex
	uploads   map[location][]*uploader
}

func (h *handler) addUpload(loc location, u *uploader) {
	h.uploadsMu.Lock()
	defer h.uploadsMu.Unlock()
	if h.uploads == nil {
		h.uploads = make(map[location][]*uploader)
	}
	h.uploads[loc] = append(h.uploads[loc], u)
}

func (h *handler) removeUpload(loc location, u *uploader) {
	h.uploadsMu.Lock()
	defer h.uploadsMu.Unlock()
	open := slices.DeleteFunc(h.uploads[loc], func(o *uploader) bool { return o == u })
	if len(open) == 0 {
		delete(h.uploads, loc)
		return
	}
	h.uploads[loc] = open
}

// notBeingWritten refuses an operation on a file that this connection has
// open for writing. Its object does not exist yet, or is still the one
// about to be replaced: a rename would fail or move the old content, and a
// removal would report success for a file that the close then stores.
func (h *handler) notBeingWritten(loc location) error {
	if h.upload(loc) != nil {
		return failure(loc.String() + " is open for writing")
	}
	return nil
}

// upload returns the upload of the newest open of loc for writing on this
// connection, or nil if it is not open.
func (h *handler) upload(loc location) *uploader {
	h.uploadsMu.Lock()
	defer h.uploadsMu.Unlock()
	open := h.uploads[loc]
	if len(open) == 0 {
		return nil
	}
	return open[len(open)-1]
}

// logRequest records an SFTP request at debug level. It shows which
// requests a client sends, which differs a lot between clients.
func (h *handler) logRequest(req *sftp.Request) {
	if !h.logger.Enabled(h.ctx, slog.LevelDebug) {
		return
	}
	attrs := []slog.Attr{slog.String("method", req.Method), slog.String("path", req.Filepath)}
	if req.Target != "" {
		attrs = append(attrs, slog.String("target", req.Target))
	}
	h.logger.LogAttrs(h.ctx, slog.LevelDebug, "sftp request", attrs...)
}

var (
	_ sftp.FileReader           = (*handler)(nil)
	_ sftp.FileWriter           = (*handler)(nil)
	_ sftp.PosixRenameFileCmder = (*handler)(nil)
	_ sftp.RealPathFileLister   = (*handler)(nil)
	_ sftp.StatVFSFileCmder     = (*handler)(nil)
)

func (h *handler) handlers() sftp.Handlers {
	return sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h}
}

// errTooManyUploads refuses to open a file for writing while the server has
// as many uploads in progress as it may.
var errTooManyUploads = fmt.Errorf("too many uploads in progress on the server: %w", errors.Join(sftp.ErrSSHFxFailure, ErrLimitExceeded))

// refused logs that an open was refused because of a limit, which an
// operator wants to know of, and returns err. The open of a file has an
// event that says so, and is logged at debug level; that of a directory
// has none, and is logged as a warning.
func (h *handler) refused(req *sftp.Request, err error, level slog.Level) error {
	if errors.Is(err, ErrLimitExceeded) {
		h.logger.LogAttrs(h.ctx, level, "open refused", slog.String("path", req.Filepath), slog.String("error", err.Error()))
	}
	return err
}

// observe tells the observer that an operation begins. It returns the
// context to make the operation's S3 calls with, and the function to call
// once with its outcome.
func (h *handler) observe(ctx context.Context, name, path, target string) (context.Context, func(err error, bytes int64)) {
	ctx, end := h.observeResult(ctx, name, path, target)
	return ctx, func(err error, bytes int64) { end(OperationResult{Err: err, Bytes: bytes}) }
}

// observeResult is observe for an operation that has more to tell than
// its error and its bytes.
func (h *handler) observeResult(ctx context.Context, name, path, target string) (context.Context, func(OperationResult)) {
	ctx, end := h.observer.OperationStarted(ctx, &Operation{Name: name, User: h.user, Tenant: h.tenant, Path: path, Target: target})
	// The rate of operations is waited for within the operation, whose
	// duration is then what the client waited. A change of attributes
	// does nothing and is not counted.
	var waited time.Duration
	if h.throttle != nil && name != OpSetstat {
		var ok bool
		if waited, ok = h.throttle.operation(); !ok {
			// The connection ended meanwhile: nothing is asked of the
			// storage service for it.
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			cancel()
		}
	}
	return ctx, func(res OperationResult) {
		// what the storage service said, which the client was not told
		res.Err = withCause(res.Err)
		res.Throttled += waited
		end(res)
	}
}

func unsupported(what string) error {
	return fmt.Errorf("%s is not supported: %w", what, sftp.ErrSSHFxOpUnsupported)
}

func failure(msg string) error {
	return fmt.Errorf("%s: %w", msg, sftp.ErrSSHFxFailure)
}

// objectLocation resolves p and requires it to be below a bucket.
func (h *handler) objectLocation(p string) (location, error) {
	loc, err := h.resolver.Resolve(p)
	if err != nil {
		return loc, err
	}
	if loc.isRoot() || loc.isBucket() {
		return loc, fmt.Errorf("%s is not a file: %w", loc, sftp.ErrSSHFxPermissionDenied)
	}
	return loc, nil
}

// isDir reports whether any object exists under loc seen as a directory.
func (h *handler) isDir(ctx context.Context, loc location) (bool, error) {
	out, err := h.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:  &loc.Bucket,
		Prefix:  new(loc.dirPrefix()),
		MaxKeys: aws.Int32(1),
	})
	if err != nil {
		return false, err
	}
	return len(out.Contents) > 0 || len(out.CommonPrefixes) > 0, nil
}

// stat returns the attributes of loc.
func (h *handler) stat(ctx context.Context, loc location) (*fileInfo, error) {
	if loc.isRoot() {
		return dirInfo("/", time.Time{}), nil
	}
	if loc.isBucket() {
		if _, err := h.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &loc.Bucket}); err != nil {
			return nil, sftpError(err)
		}
		return dirInfo(loc.Bucket, time.Time{}), nil
	}
	name := path.Base(loc.Key)
	if u := h.upload(loc); u != nil {
		// A file being written on this connection: what has arrived so far.
		return &fileInfo{name: name, size: u.received.Load(), modTime: time.Now()}, nil
	}
	head, err := h.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &loc.Bucket, Key: &loc.Key})
	if err == nil {
		return &fileInfo{name: name, size: aws.ToInt64(head.ContentLength), modTime: aws.ToTime(head.LastModified)}, nil
	}
	// Not there as a file, or not allowed to be asked about as one: a user
	// who may list "dir/" and read "dir/*" may still be denied the HEAD
	// of the key "dir" itself. Either way it can be a directory.
	headErr := err
	if !isNotFound(headErr) && !isForbidden(headErr) {
		return nil, sftpError(headErr)
	}
	dir, err := h.isDir(ctx, loc)
	switch {
	case err == nil && dir:
		return dirInfo(name, time.Time{}), nil
	case isForbidden(headErr):
		// not a directory the user can see, so the answer is the denial
		return nil, sftpError(headErr)
	case err != nil:
		return nil, sftpError(err)
	}
	return nil, sftp.ErrSSHFxNoSuchFile
}

// checkHome reports what is wrong with the home directory, or nil: it does
// not exist, it is a file, or the user's credentials do not reach it. The
// root is always there, even for a user who may not list buckets.
func (h *handler) checkHome(ctx context.Context) error {
	loc, err := h.resolver.Resolve(h.home)
	if err != nil {
		return err
	}
	if loc.isRoot() {
		return nil
	}
	info, err := h.stat(ctx, loc)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return failure(loc.String() + " is not a directory")
	}
	return nil
}

// Fileread implements sftp.FileReader.
func (h *handler) Fileread(req *sftp.Request) (io.ReaderAt, error) {
	h.logRequest(req)
	defer h.act.begin()()
	// The operation lasts until the file is closed, so its context is the
	// connection's, not the request's.
	ctx, end := h.observeResult(h.ctx, OpRead, req.Filepath, "")
	r, err := h.openRead(ctx, req, end)
	if err != nil {
		end(OperationResult{Err: err})
		return nil, err
	}
	return r, nil
}

func (h *handler) openRead(ctx context.Context, req *sftp.Request, end func(OperationResult)) (_ *reader, err error) {
	// A file that could not be opened is an event too: an audit wants
	// the attempts that failed.
	path := req.Filepath
	defer func() {
		if err != nil {
			h.emit(&Event{Type: EventRead, Path: path, Err: err})
		}
	}()
	loc, err := h.objectLocation(req.Filepath)
	if err != nil {
		return nil, err
	}
	path = loc.String()
	// The handle is counted before S3 is asked, so that an open past the
	// limit costs nothing there.
	closed, err := h.conn.fileOpened()
	if err != nil {
		return nil, h.refused(req, err, slog.LevelDebug)
	}
	head, err := h.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &loc.Bucket, Key: &loc.Key})
	if err != nil {
		closed()
		return nil, sftpError(err)
	}
	var r *reader
	r = newReader(ctx, h.client, loc.Bucket, loc.Key, aws.ToInt64(head.ContentLength), func(n int64, streams int, err error) {
		throttled := r.throttled.load()
		h.emit(&Event{Type: EventRead, Path: loc.String(), Bytes: n, Throttled: throttled, Err: err})
		end(OperationResult{Err: err, Bytes: n, Streams: streams, Throttled: throttled})
		closed()
	})
	r.act = h.act
	r.throttle = h.throttle
	r.etag = head.ETag
	return r, nil
}

// Filewrite implements sftp.FileWriter.
//
// A file opened for writing always replaces the whole object. Files opened
// for both reading and writing are accepted, but can only be written.
func (h *handler) Filewrite(req *sftp.Request) (io.WriterAt, error) {
	h.logRequest(req)
	defer h.act.begin()()
	ctx, end := h.observeResult(h.ctx, OpWrite, req.Filepath, "")
	u, err := h.openWrite(ctx, req, end)
	if err != nil {
		end(OperationResult{Err: err})
		return nil, err
	}
	return u, nil
}

func (h *handler) openWrite(ctx context.Context, req *sftp.Request, end func(OperationResult)) (_ *uploader, err error) {
	path := req.Filepath
	defer func() {
		if err != nil {
			h.emit(&Event{Type: EventWrite, Path: path, Err: err})
		}
	}()
	loc, err := h.objectLocation(req.Filepath)
	if err != nil {
		return nil, err
	}
	path = loc.String()
	if req.Pflags().Append {
		return nil, unsupported("append")
	}
	// The handle and the upload are counted before S3 is asked, so that
	// an open past a limit costs nothing there.
	closed, err := h.conn.fileOpened()
	if err != nil {
		return nil, h.refused(req, err, slog.LevelDebug)
	}
	releaseUpload := func() {}
	if h.acquireUpload != nil {
		release, err := h.acquireUpload()
		if err != nil {
			closed()
			return nil, h.refused(req, err, slog.LevelDebug)
		}
		releaseUpload = release
	}
	dir, err := h.isDir(ctx, loc)
	if err == nil && dir {
		err = failure(loc.String() + " is a directory")
	}
	if err != nil {
		releaseUpload()
		closed()
		return nil, sftpError(err)
	}
	var u *uploader
	u = newUploader(ctx, h.client, loc.Bucket, loc.Key, h.uploadCfg, func(n int64, err error) {
		h.removeUpload(loc, u)
		throttled := u.throttled.load()
		h.emit(&Event{Type: EventWrite, Path: loc.String(), Bytes: n, Throttled: throttled, Err: err})
		end(OperationResult{Err: err, Bytes: n, Throttled: throttled})
		releaseUpload()
		// Last: this may close the connection of a server shutting down.
		closed()
	})
	u.act = h.act
	u.throttle = h.throttle
	h.addUpload(loc, u)
	// With the write event that ends it, this tells from the log whether
	// an upload is still open. An open that was refused begins none.
	h.logger.LogAttrs(ctx, slog.LevelDebug, "upload begun", slog.String("path", loc.String()))
	return u, nil
}

// Filecmd implements sftp.FileCmder.
func (h *handler) Filecmd(req *sftp.Request) error {
	h.logRequest(req)
	defer h.act.begin()()
	var name string
	var do func(ctx context.Context) error
	switch req.Method {
	case "Setstat":
		// Permissions, ownership and times cannot be stored. Clients often
		// set them after an upload, so the request is accepted and ignored.
		name, do = OpSetstat, func(context.Context) error { return nil }
	case "Rename":
		return h.renameObserved(req, false)
	case "Remove":
		name, do = OpRemove, func(ctx context.Context) error { return h.remove(ctx, req) }
	case "Mkdir":
		name, do = OpMkdir, func(ctx context.Context) error { return h.mkdir(ctx, req) }
	case "Rmdir":
		name, do = OpRmdir, func(ctx context.Context) error { return h.rmdir(ctx, req) }
	case "Link":
		return unsupported("hard link")
	case "Symlink":
		return unsupported("symbolic link")
	default:
		return unsupported(req.Method)
	}
	ctx, end := h.observe(req.Context(), name, req.Filepath, req.Target)
	err := do(ctx)
	end(err, 0)
	return err
}

// StatVFS implements sftp.StatVFSFileCmder. A bucket has no size or free
// space to report, so the request is refused, as the SFTP library does
// without this method; it is here so that these requests count for the
// idle timeout.
func (h *handler) StatVFS(req *sftp.Request) (*sftp.StatVFS, error) {
	h.logRequest(req)
	defer h.act.begin()()
	return nil, unsupported("statvfs")
}

// PosixRename implements sftp.PosixRenameFileCmder.
func (h *handler) PosixRename(req *sftp.Request) error {
	h.logRequest(req)
	defer h.act.begin()()
	return h.renameObserved(req, true)
}

// renameObserved renames and tells the observer of it.
func (h *handler) renameObserved(req *sftp.Request, overwrite bool) error {
	ctx, end := h.observe(req.Context(), OpRename, req.Filepath, req.Target)
	var release func()
	err := h.rename(ctx, req, overwrite, &release)
	end(err, 0)
	if release != nil {
		// Last, after the event and the outcome have been reported: this
		// may close the connection of a server shutting down.
		release()
	}
	return err
}

// rename renames a file. If it counts as an open file of the connection
// while it runs, it sets release to what the caller has to call when
// everything about the rename is done.
func (h *handler) rename(ctx context.Context, req *sftp.Request, overwrite bool, release *func()) (err error) {
	src, err := h.objectLocation(req.Filepath)
	if err != nil {
		return err
	}
	dst, err := h.objectLocation(req.Target)
	if err != nil {
		return err
	}
	defer func() {
		h.emit(&Event{Type: EventRename, Path: src.String(), Target: dst.String(), Err: err})
	}()

	if err := h.notBeingWritten(src); err != nil {
		return err
	}
	if err := h.notBeingWritten(dst); err != nil {
		return err
	}
	srcInfo, err := h.stat(ctx, src)
	if err != nil {
		return err
	}
	if srcInfo.IsDir() {
		return unsupported("renaming a directory")
	}
	if limit := h.renameLimit(); srcInfo.Size() > limit {
		return unsupported("renaming a file larger than " + sizeString(limit))
	}
	if src == dst {
		return nil
	}
	switch dstInfo, err := h.stat(ctx, dst); {
	case err == nil && dstInfo.IsDir():
		return failure(dst.String() + " is a directory")
	case err == nil && !overwrite:
		return failure(dst.String() + " already exists")
	case err != nil && err != sftp.ErrSSHFxNoSuchFile:
		return err
	}
	if srcInfo.Size() > maxCopySize {
		// The copy ends with the connection. The context of a request
		// does not: pkg/sftp cancels it when the session has ended, and
		// the session ends when its requests have been served. A copy
		// that can take hours would go on after the client is gone, or
		// after Shutdown has given up waiting, and then replace the
		// destination and delete the source.
		// That holds for the delete of the source as well.
		var stop func()
		ctx, stop = h.untilConnEnds(ctx)
		defer stop()
		// A copy in parts takes as long as the file is large. It counts
		// as an open file while it runs: Shutdown then waits for it as
		// for a transfer, a connection that is draining does not start
		// one, and the limits on open files bound how many run at once.
		done, openErr := h.conn.fileOpened()
		if openErr != nil {
			return h.refused(req, openErr, slog.LevelWarn)
		}
		*release = done
		err = h.copyLarge(ctx, src, dst)
	} else {
		_, err = h.client.CopyObject(ctx, &s3.CopyObjectInput{
			Bucket:     &dst.Bucket,
			Key:        &dst.Key,
			CopySource: new(copySource(src)),
		})
	}
	if err != nil {
		return sftpError(err)
	}
	// Not atomic: if this delete fails, both objects exist.
	_, err = h.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &src.Bucket, Key: &src.Key})
	return sftpError(err)
}

// untilConnEnds returns a context that is done when ctx is, and when the
// connection ends. The function it returns releases it.
func (h *handler) untilConnEnds(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	if h.connGone == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(h.connGone, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// renameLimit is the size of the largest file that can be renamed.
func (h *handler) renameLimit() int64 {
	if h.maxRenameSize > 0 {
		return h.maxRenameSize
	}
	return DefaultMaxRenameSize
}

// sizeString is a size in the largest binary unit it is a whole number of.
func sizeString(n int64) string {
	for _, u := range []struct {
		size int64
		name string
	}{{1 << 40, "TiB"}, {1 << 30, "GiB"}, {1 << 20, "MiB"}} {
		if n >= u.size && n%u.size == 0 {
			return fmt.Sprintf("%d %s", n/u.size, u.name)
		}
	}
	return fmt.Sprintf("%d bytes", n)
}

// copySource returns loc in the form CopyObject expects: the bucket and key
// with each path segment URL-encoded.
//
// The receiver decodes "+" as a space, so "+" must be sent as "%2B".
// url.PathEscape leaves "+" as is; url.QueryEscape encodes it, and encodes a
// space as "+", which is turned into "%20" here.
func copySource(loc location) string {
	segments := strings.Split(loc.Key, "/")
	for i, seg := range segments {
		segments[i] = strings.ReplaceAll(url.QueryEscape(seg), "+", "%20")
	}
	return loc.Bucket + "/" + strings.Join(segments, "/")
}

func (h *handler) remove(ctx context.Context, req *sftp.Request) (err error) {
	loc, err := h.objectLocation(req.Filepath)
	if err != nil {
		return err
	}
	defer func() { h.emit(&Event{Type: EventRemove, Path: loc.String(), Err: err}) }()

	if err := h.notBeingWritten(loc); err != nil {
		return err
	}

	info, err := h.stat(ctx, loc)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return failure(loc.String() + " is a directory")
	}
	_, err = h.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &loc.Bucket, Key: &loc.Key})
	return sftpError(err)
}

func (h *handler) mkdir(ctx context.Context, req *sftp.Request) (err error) {
	loc, err := h.resolver.Resolve(req.Filepath)
	if err != nil {
		return err
	}
	defer func() { h.emit(&Event{Type: EventMkdir, Path: loc.String(), Err: err}) }()

	if loc.isRoot() || loc.isBucket() {
		return fmt.Errorf("creating a bucket is not supported: %w", sftp.ErrSSHFxPermissionDenied)
	}
	switch _, err := h.stat(ctx, loc); {
	case err == nil:
		return failure(loc.String() + " already exists")
	case err != sftp.ErrSSHFxNoSuchFile:
		return err
	}
	// An empty directory is a zero-byte object whose key ends with "/".
	_, err = h.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &loc.Bucket,
		Key:    new(loc.dirPrefix()),
		Body:   bytes.NewReader(nil),
	})
	return sftpError(err)
}

func (h *handler) rmdir(ctx context.Context, req *sftp.Request) (err error) {
	loc, err := h.resolver.Resolve(req.Filepath)
	if err != nil {
		return err
	}
	defer func() { h.emit(&Event{Type: EventRmdir, Path: loc.String(), Err: err}) }()

	if loc.isRoot() || loc.isBucket() {
		return fmt.Errorf("deleting a bucket is not supported: %w", sftp.ErrSSHFxPermissionDenied)
	}
	marker := loc.dirPrefix()
	out, err := h.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:    &loc.Bucket,
		Prefix:    &marker,
		Delimiter: new("/"),
		MaxKeys:   aws.Int32(2),
	})
	if err != nil {
		return sftpError(err)
	}
	if len(out.Contents) == 0 && len(out.CommonPrefixes) == 0 {
		return sftp.ErrSSHFxNoSuchFile
	}
	if len(out.CommonPrefixes) > 0 {
		return failure(loc.String() + " is not empty")
	}
	for _, obj := range out.Contents {
		if aws.ToString(obj.Key) != marker {
			return failure(loc.String() + " is not empty")
		}
	}
	_, err = h.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &loc.Bucket, Key: &marker})
	return sftpError(err)
}

// Filelist implements sftp.FileLister.
func (h *handler) Filelist(req *sftp.Request) (sftp.ListerAt, error) {
	h.logRequest(req)
	defer h.act.begin()()
	switch req.Method {
	case "List":
		// The operation lasts until the directory is closed.
		ctx, end := h.observe(h.ctx, OpList, req.Filepath, "")
		l, err := h.openList(ctx, req, func(err error) { end(err, 0) })
		if err != nil {
			end(err, 0)
			return nil, err
		}
		return l, nil
	case "Stat":
		ctx, end := h.observe(req.Context(), OpStat, req.Filepath, "")
		l, err := h.statLister(ctx, req)
		end(err, 0)
		return l, err
	}
	return nil, unsupported(req.Method)
}

func (h *handler) statLister(ctx context.Context, req *sftp.Request) (sftp.ListerAt, error) {
	loc, err := h.resolver.Resolve(req.Filepath)
	if err != nil {
		return nil, err
	}
	info, err := h.stat(ctx, loc)
	if err != nil {
		return nil, err
	}
	return staticLister{info}, nil
}

// openList opens a directory for listing. closed is called when the client
// closes it, with the first error the listing failed with.
func (h *handler) openList(ctx context.Context, req *sftp.Request, closed func(error)) (sftp.ListerAt, error) {
	loc, err := h.resolver.Resolve(req.Filepath)
	if err != nil {
		return nil, err
	}
	// The handle is counted before S3 is asked, so that an open past the
	// limit costs nothing there.
	handleClosed, err := h.conn.fileOpened()
	if err != nil {
		return nil, h.refused(req, err, slog.LevelWarn)
	}
	l, err := h.list(ctx, loc)
	if err != nil {
		handleClosed()
		return nil, err
	}
	return &trackedLister{ListerAt: l, act: h.act, closed: func(err error) {
		closed(err)
		handleClosed()
	}}, nil
}

// list returns the lister of the directory at loc, with its first page
// loaded, so that a missing directory is reported when it is opened.
func (h *handler) list(ctx context.Context, loc location) (sftp.ListerAt, error) {
	if loc.isRoot() {
		return h.listBuckets(ctx)
	}
	l := &objectLister{ctx: ctx, client: h.client, loc: loc}
	if err := l.fetch(); err != nil {
		return nil, sftpError(err)
	}
	if len(l.entries) == 0 && l.done && !loc.isBucket() && !l.sawMarker {
		return nil, sftp.ErrSSHFxNoSuchFile
	}
	return l, nil
}

func (h *handler) listBuckets(ctx context.Context) (sftp.ListerAt, error) {
	var entries staticLister
	var token *string
	for {
		out, err := h.client.ListBuckets(ctx, &s3.ListBucketsInput{ContinuationToken: token})
		if err != nil {
			return nil, sftpError(err)
		}
		for _, b := range out.Buckets {
			entries = append(entries, dirInfo(aws.ToString(b.Name), aws.ToTime(b.CreationDate)))
		}
		token = out.ContinuationToken
		if aws.ToString(token) == "" {
			return entries, nil
		}
	}
}

// trackedLister is an open directory handle. It tells act when a page of
// the listing is being served, and closed when the client closes it.
type trackedLister struct {
	sftp.ListerAt
	act *activity
	// closed is called once with the first error of the listing.
	closed func(error)

	mu       sync.Mutex
	firstErr error
}

func (l *trackedLister) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	defer l.act.begin()()
	n, err := l.ListerAt.ListAt(dst, offset)
	if err != nil && err != io.EOF {
		l.failed(err)
	}
	return n, err
}

func (l *trackedLister) failed(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.firstErr == nil {
		l.firstErr = err
	}
}

// Close is called when the client closes the directory handle, and when the
// connection ends while it is open. The SFTP library does not tell the two
// apart for a directory, so a listing that was cut off ends without an
// error unless a page of it failed.
func (l *trackedLister) Close() error {
	l.act.begin()()
	l.mu.Lock()
	err := l.firstErr
	l.mu.Unlock()
	l.closed(err)
	return nil
}

// RealPath implements sftp.RealPathFileLister. It resolves a path against
// the home directory as the SFTP library does without it; it is here so
// that these requests count for the idle timeout.
func (h *handler) RealPath(p string) (string, error) {
	defer h.act.begin()()
	if !path.IsAbs(p) {
		p = path.Join(h.home, p)
	}
	return cleanPath(p), nil
}

// staticLister lists a fixed set of entries.
type staticLister []os.FileInfo

func (l staticLister) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(dst, l[offset:])
	if n < len(dst) {
		return n, io.EOF
	}
	return n, nil
}

// objectLister lists the entries of a directory page by page.
// ListAt is called with increasing offsets, so pages already returned are dropped.
type objectLister struct {
	ctx    context.Context
	client s3API
	loc    location

	entries   []os.FileInfo // entries fetched and not yet returned
	base      int64         // offset of entries[0]
	token     *string
	done      bool
	sawMarker bool
}

// fetch loads the next page of entries.
func (l *objectLister) fetch() error {
	prefix := l.loc.dirPrefix()
	out, err := l.client.ListObjectsV2(l.ctx, &s3.ListObjectsV2Input{
		Bucket:            &l.loc.Bucket,
		Prefix:            &prefix,
		Delimiter:         new("/"),
		ContinuationToken: l.token,
	})
	if err != nil {
		return err
	}
	for _, p := range out.CommonPrefixes {
		name := strings.TrimSuffix(strings.TrimPrefix(aws.ToString(p.Prefix), prefix), "/")
		if name != "" {
			l.entries = append(l.entries, dirInfo(name, time.Time{}))
		}
	}
	for _, obj := range out.Contents {
		name := strings.TrimPrefix(aws.ToString(obj.Key), prefix)
		if name == "" {
			// The marker object of this directory itself.
			l.sawMarker = true
			continue
		}
		l.entries = append(l.entries, &fileInfo{name: name, size: aws.ToInt64(obj.Size), modTime: aws.ToTime(obj.LastModified)})
	}
	l.token = out.NextContinuationToken
	l.done = !aws.ToBool(out.IsTruncated) || aws.ToString(l.token) == ""
	return nil
}

func (l *objectLister) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	if offset < l.base {
		return 0, failure("directory listing cannot be rewound")
	}
	skip := int(offset - l.base)
	for skip >= len(l.entries) && !l.done {
		skip -= len(l.entries)
		l.base += int64(len(l.entries))
		l.entries = l.entries[:0]
		if err := l.fetch(); err != nil {
			return 0, sftpError(err)
		}
	}
	if skip >= len(l.entries) {
		return 0, io.EOF
	}
	n := copy(dst, l.entries[skip:])
	l.entries = l.entries[skip+n:]
	l.base = offset + int64(n)
	if len(l.entries) == 0 && l.done {
		return n, io.EOF
	}
	return n, nil
}

// fileInfo describes a file or directory to SFTP clients.
type fileInfo struct {
	name    string
	size    int64
	modTime time.Time
	dir     bool
}

// dirInfo describes a directory. Directories other than buckets have no
// modification time in S3; pass the zero time to report the Unix epoch.
func dirInfo(name string, modTime time.Time) *fileInfo {
	if modTime.IsZero() {
		modTime = time.Unix(0, 0)
	}
	return &fileInfo{name: name, modTime: modTime, dir: true}
}

var _ os.FileInfo = (*fileInfo)(nil)

func (fi *fileInfo) Name() string       { return fi.name }
func (fi *fileInfo) Size() int64        { return fi.size }
func (fi *fileInfo) ModTime() time.Time { return fi.modTime }
func (fi *fileInfo) IsDir() bool        { return fi.dir }
func (fi *fileInfo) Sys() any           { return nil }

func (fi *fileInfo) Mode() fs.FileMode {
	if fi.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
