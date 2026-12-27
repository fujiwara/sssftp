package sssftp

import (
	"context"
	"log/slog"
	"net"
	"time"
)

// EventType identifies the kind of an Event.
type EventType string

// Event types.
const (
	EventLogin EventType = "login"
	// EventLoginFailed is an authentication that failed: a wrong
	// password, each time, or a connection that offered public keys and
	// ended without a login, once. Err says no more than that it failed.
	EventLoginFailed EventType = "login_failed"
	// EventLoginRefused is a login that authenticated and was then
	// closed because the user or the tenant had as many connections as
	// it may. Err names the limit.
	EventLoginRefused EventType = "login_refused"
	EventLogout       EventType = "logout"
	EventRead         EventType = "read"
	EventWrite        EventType = "write"
	EventRemove       EventType = "remove"
	EventMkdir        EventType = "mkdir"
	EventRmdir        EventType = "rmdir"
	EventRename       EventType = "rename"
	// EventHomeUnavailable reports, after a login, that the home directory
	// of the user does not exist or cannot be reached with the user's
	// credentials. The login is not refused. Path is the home directory
	// and Err says what is wrong with it.
	EventHomeUnavailable EventType = "home_unavailable"
)

// Event describes something a user did. It never contains secrets.
type Event struct {
	Time time.Time
	Type EventType
	User string
	// Tenant is the tenant of the user, if the Session names one.
	Tenant     string
	RemoteAddr net.Addr
	// ClientVersion is the SSH version string of the client, such as
	// "SSH-2.0-OpenSSH_9.6". It is set on login events, where it is
	// known.
	ClientVersion string
	// HostKeyAlgorithm is the algorithm the server's host key signed the
	// key exchange with, such as "ssh-ed25519" or "rsa-sha2-512": it
	// tells which of the host keys the client was shown. It is set on
	// the events of a login that authenticated.
	HostKeyAlgorithm string
	// Method is how the user authenticated or tried to: "publickey" or
	// "password". It is set on login events.
	Method string
	// Path is the SFTP path the operation applied to.
	Path string
	// Target is the destination path of a rename.
	Target string
	// Bytes is the number of bytes transferred by a read or write.
	Bytes int64
	// Throttled is how long a limit on the rate of transfers
	// (TenantLimits) held a read or write up.
	Throttled time.Duration
	// Err is the error of a failed operation, or nil. A read or a write
	// has one when the file could not be opened, and when the transfer
	// failed or was cut off. When a call to the storage service failed,
	// it also says what the storage service or the connection to it
	// said, which the client is not told: it can name the endpoint of
	// the storage service.
	Err error
}

// EventHook receives events. Implementations must be safe for concurrent use
// and should return quickly.
type EventHook interface {
	HandleEvent(ctx context.Context, ev *Event)
}

// logEventHook is the default EventHook. It writes events to a logger.
type logEventHook struct {
	logger *slog.Logger
}

func (h logEventHook) HandleEvent(ctx context.Context, ev *Event) {
	attrs := []slog.Attr{
		slog.String("event", string(ev.Type)),
		slog.String("user", ev.User),
	}
	if ev.Tenant != "" {
		attrs = append(attrs, slog.String("tenant", ev.Tenant))
	}
	if ev.RemoteAddr != nil {
		attrs = append(attrs, slog.String("remote_addr", ev.RemoteAddr.String()))
	}
	if ev.ClientVersion != "" {
		attrs = append(attrs, slog.String("client_version", ev.ClientVersion))
	}
	if ev.HostKeyAlgorithm != "" {
		attrs = append(attrs, slog.String("host_key_algorithm", ev.HostKeyAlgorithm))
	}
	if ev.Method != "" {
		attrs = append(attrs, slog.String("method", ev.Method))
	}
	if ev.Path != "" {
		attrs = append(attrs, slog.String("path", ev.Path))
	}
	if ev.Target != "" {
		attrs = append(attrs, slog.String("target", ev.Target))
	}
	if ev.Type == EventRead || ev.Type == EventWrite {
		attrs = append(attrs, slog.Int64("bytes", ev.Bytes))
		if ev.Throttled > 0 {
			attrs = append(attrs, slog.Duration("throttled", ev.Throttled))
		}
	}
	level := slog.LevelInfo
	if ev.Err != nil {
		level = slog.LevelWarn
		attrs = append(attrs, slog.String("error", ev.Err.Error()))
	}
	h.logger.LogAttrs(ctx, level, "sftp event", attrs...)
}
