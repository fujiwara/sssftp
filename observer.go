package sssftp

import (
	"context"
	"time"
)

// Observer is told what the server does, as it happens, so that it can be
// measured and traced. The otelsftp package implements it with
// OpenTelemetry.
//
// Unlike an EventHook, which gets a record of what a user did once it is
// done, an Observer sees both ends of everything, and gives each operation
// the context its S3 calls are made with. Implementations must be safe for
// concurrent use and must not block.
type Observer interface {
	// ConnectionOpened is called when a connection has been accepted and
	// counted, before the SSH handshake. The function it returns is called
	// when the connection has ended.
	ConnectionOpened(ctx context.Context) (closed func())

	// Login is called with the outcome of authentication, as it is
	// reported to an AuthLimiter: a failure for each wrong password and
	// once for a connection that ends without a login after it offered a
	// public key, and a success once per login. method is "password" or
	// "publickey".
	Login(ctx context.Context, method string, success bool)

	// OperationStarted is called when an SFTP operation begins. The
	// context it returns is the one the operation's S3 calls are made
	// with, and the function it returns is called once when the operation
	// has ended.
	//
	// An operation on an open file or directory lasts from the open to
	// the close of the handle, so a read or a write covers the whole
	// transfer.
	OperationStarted(ctx context.Context, op *Operation) (context.Context, func(OperationResult))
}

// Operation names.
const (
	OpRead    = "read"    // a file opened for reading, until it is closed
	OpWrite   = "write"   // a file opened for writing, until it is closed
	OpList    = "list"    // a directory opened for listing, until it is closed
	OpStat    = "stat"    // the attributes of a path
	OpRemove  = "remove"  // removal of a file
	OpMkdir   = "mkdir"   // creation of a directory
	OpRmdir   = "rmdir"   // removal of a directory
	OpRename  = "rename"  // rename of a file
	OpSetstat = "setstat" // a change of attributes, which is accepted and ignored
)

// Operation describes an SFTP operation to an Observer.
type Operation struct {
	// Name is one of the Op constants.
	Name string
	// User is the user of the connection.
	User string
	// Tenant is the tenant of the user, if the Session names one.
	Tenant string
	// Path is the SFTP path the operation applies to.
	Path string
	// Target is the destination path of a rename.
	Target string
}

// OperationResult describes how an operation ended.
type OperationResult struct {
	// Err is the error the client was answered with, or nil. For a read
	// or a write it is the first error of the transfer. When a call to
	// the storage service failed, it also says what the storage service
	// or the connection to it said, which the client is not told: it can
	// name the endpoint of the storage service.
	Err error
	// Bytes is the number of bytes read or written. It is zero for other
	// operations.
	Bytes int64
	// Streams is the number of streams a read took from the storage
	// service: GetObject calls. It is one for a file read from start to
	// end, one more for every time the client asked for data that is
	// before, or far ahead of, what the server keeps of the stream, and
	// one more for every stream that broke and was opened again. It
	// is zero for other operations, and for a file nothing was read of.
	Streams int
	// Throttled is how long the operation waited for the rates of its
	// tenant (TenantLimits): for the rate of operations before it
	// began, and for a read or a write also the time during which
	// requests of the file waited for the rate of bytes.
	Throttled time.Duration
}

// noopObserver is the Observer of a Server that has none.
type noopObserver struct{}

func (noopObserver) ConnectionOpened(context.Context) func() { return func() {} }

func (noopObserver) Login(context.Context, string, bool) {}

func (noopObserver) OperationStarted(ctx context.Context, _ *Operation) (context.Context, func(OperationResult)) {
	return ctx, func(OperationResult) {}
}
