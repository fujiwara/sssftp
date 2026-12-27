# Architecture

## Overview

```
SFTP client
    |  SSH (sftp subsystem only)
    v
+---------------------------------------------+
| sssftp.Server                               |
|   SSH handshake  ---> Authenticator (plugin)|
|        |                   returns Session  |
|        v                                    |
|   SFTP request handlers                     |
|        |                                    |
|   path resolver  (SFTP path -> bucket, key) |
|        |                                    |
|   S3 client built from Session              |
+---------------------------------------------+
    |  S3 API, with the tenant's own credentials
    v
S3-compatible object storage (existing service)
```

The gateway holds no storage credentials of its own. Each SSH connection gets an S3 client built from the credentials that authentication returned for that user, so authorization stays in the storage service. See [authentication.md](authentication.md).

The S3 clients of all connections use one HTTP client together, so a connection to the storage service is used again by the next request, whichever SSH connection makes it. A login then costs no connection to the storage service and no TLS handshake. The HTTP client speaks HTTP/1.1, so that every request has a connection to itself, and keeps its idle connections for a minute and a half, as many as were in use at once unless `S3MaxIdleConns` sets a limit. Connections carry no credentials: each request is signed for its user. See [ADR 0042](../ADR/0042-one-http-client-for-all-connections.md).

The gateway keeps no state on local disk. With `UploadSpoolDir` it keeps the parts of uploads in progress there, encrypted with keys that are in memory only, in files that end with the process: nothing an instance needs to find again, or another instance to see ([upload.md](upload.md#parts-in-files)). Any number of instances can run behind a layer 4 load balancer as long as they share the SSH host key.

## Package layout

| Path | Content |
|---|---|
| `sssftp` (module root) | The library: `Server`, the interfaces, the SFTP handlers, the S3 backend |
| `otelsftp` | Metrics and traces with OpenTelemetry, as an `Observer` |
| `cmd/sssftp` | Reference server: static user file and S3 access key login |

## Dependencies

- `golang.org/x/crypto/ssh` for the SSH server
- `github.com/pkg/sftp` (request server) for the SFTP protocol
- `github.com/aws/aws-sdk-go-v2` for the S3 API

See [ADR 0013](../ADR/0013-ssh-and-sftp-libraries.md).

The S3 client is configured to send and validate checksums only where S3 requires them, because not every S3-compatible service understands the newer default checksums of the SDK.

## Server API

A sketch. Names may change during implementation.

```go
srv := &sssftp.Server{
    HostKeys:               []ssh.Signer{hostKey},
    PublicKeyAuthenticator: myAuth, // optional
    PasswordAuthenticator:  myAuth, // optional
    AuthLimiter:            sssftp.NewMemoryAuthLimiter(10, time.Minute), // optional
    EventHook:              myHook, // optional
    Observer:               obs,    // optional, see observability.md
    Logger:                 logger,
}
err := srv.Serve(ctx, listener)
```

- The embedding program supplies the host keys. sssftp does not generate or store them.
- At least one authenticator must be set. An authentication method is offered to clients only when its authenticator is set.
- `Serve` takes a `net.Listener` so the embedding program controls how connections arrive.
- `Serve` runs until its context is canceled or `Shutdown` is called. Canceling the context closes the listener and all connections at once, which aborts uploads in progress. `Shutdown` lets them finish. See [below](#shutdown).
- `UploadConcurrency` and `ReorderBufferSize` tune memory use per upload, and `UploadSpoolDir` moves the parts of uploads from memory into encrypted files. See [upload.md](upload.md).
- `MaxRenameSize` is the largest file that can be renamed, 5 GiB by default. See [filesystem.md](filesystem.md#rename).
- `MaxConnections`, `MaxConnectionsPerAddress`, `MaxConnectionsPerUser`, `IdleTimeout` and `HandshakeTimeout` limit connections. See [below](#limits-on-connections).

## Limits on connections

| Setting | Effect |
|---|---|
| `MaxConnections` | Connections served at once, those that have not logged in yet included. A further connection is closed as it arrives |
| `MaxConnectionsPerAddress` | Connections from one client address at once, those that have not logged in yet included, with an IPv6 /64 counted as one address. A further connection is closed as it arrives |
| `MaxConnectionsPerUser` | Connections of one user (`Session.User`) at once. A further login is closed right after it authenticates |
| `MaxOpenFiles` | Files and directories one connection may have open at once, over all its sessions. 32 by default. An open past it is refused |
| `MaxUploads` | Uploads in progress at once on the whole server. An open for writing past it is refused |
| `Session.TenantLimits` | Connections, uploads, open files and the rates of transfers of a tenant, over all its users. Returned by the authenticator, not a setting of the server. See [authentication.md](authentication.md#tenants-and-their-limits) |
| `IdleTimeout` | A connection on which no SFTP request has been served for this long is closed. 30 minutes by default; a negative value turns it off |
| `HandshakeTimeout` | A connection that has not completed the SSH handshake, authentication included, after this long is closed. Two minutes by default |

The handshake timeout, the idle timeout and the limit on open files are on by default in the library; the others are off. The reference server sets an idle timeout of ten minutes.

What idle means: no SFTP request is being served, and none has been for the timeout. A request that takes long, such as the close that completes a large upload, is not idleness. An open file on which nothing is read or written is: such a connection is closed, which aborts the upload. SSH keepalive messages are not SFTP requests and do not keep a connection open. See [ADR 0019](../ADR/0019-connection-limits-and-idle-timeout.md).

Memory is bounded by `MaxUploads` times the memory of an upload, plus that of the downloads and of the connections themselves. Without `MaxUploads` the bound is `MaxConnections` times `MaxOpenFiles` times the memory of an open file, which is more than an instance has. See [security.md](security.md#what-one-connection-can-take).

## Behind a load balancer

Behind a layer 4 load balancer the gateway sees the balancer's address as the remote address of every connection. That address is what the logs and events show and what the authentication limit counts by, so it has to be the client's.

The PROXY protocol solves this: the balancer sends the client's address in a header before the SSH stream. The library does not implement it. `Serve` takes a `net.Listener`, and a listener that reads the header and reports the client's address as `RemoteAddr` is all it takes:

```go
import "github.com/pires/go-proxyproto"

policy, err := proxyproto.PolicyFromRanges(balancerNetworks, proxyproto.REQUIRE, proxyproto.SKIP)
// ...
err = srv.Serve(ctx, &proxyproto.Listener{Listener: l, ConnPolicy: policy})
```

The header must be believed only from the balancers. From anywhere else a client could claim any address, and with it escape the authentication limit or put another address in the audit log. With the policy above, a connection from a balancer network must begin with a header, and a connection from anywhere else is served with its own address, without anything it sends being read as a header.

The reference server does this with `-proxy-protocol` and `-proxy-protocol-trusted`, which is required with it. See [ADR 0021](../ADR/0021-proxy-protocol-in-the-reference-server.md).

The header is read when the connection is first used, within the handshake timeout and with a timeout of its own of ten seconds, so a balancer that connects and sends nothing does not block other connections.

## Shutdown

`Server.Shutdown(ctx)` stops the server without cutting off transfers:

1. It stops accepting connections.
2. It closes every connection that has no file or directory open, and every connection that has not logged in yet.
3. It closes each other connection once the client has closed what it had open and has been sent the reply. Until then the client can go on with those files, but opening another file or directory is refused.
4. When `ctx` is done, it closes the connections that are left and cancels what they are waiting for in S3, which aborts their uploads, and returns the error of `ctx`.

`Serve` returns `ErrServerClosed` once every connection has ended. After a deadline that can be later than the return of `Shutdown`: a connection that was cut off still aborts its multipart uploads, so that their parts are not left in S3, and gives each abort up to 30 seconds when the storage service does not answer.

A connection gets time for the transfers in progress and nothing more: a client that would have gone on to its next file finds the connection closed and has to connect again, which behind a load balancer takes it to another instance.

The reply to the last close matters, because it tells the client whether its upload was stored. The SFTP library writes it after the handler has returned, so the connection is closed a moment (100 ms) after the last handle was closed and after the last write that follows. See [ADR 0020](../ADR/0020-graceful-shutdown.md).

The reference server calls `Shutdown` on SIGTERM and SIGINT and waits up to `-shutdown-timeout` (30 seconds by default). A second signal ends the process at once.

## SSH surface

Only the `sftp` subsystem is served. Shell, exec, port forwarding, and agent forwarding requests are rejected. The legacy SCP protocol (which needs exec) is therefore not available; SCP clients that use the SFTP protocol work.

One connection may have ten sessions open at once (`MaxSessions`). The algorithms offered and the other limits are in [security.md](security.md).

## Per-connection lifecycle

1. Accept a TCP connection.
2. SSH handshake. The authenticator is consulted and yields a `Session` on success.
3. Build an S3 client from the `Session`.
4. Serve SFTP requests. Every request resolves its path to a bucket and key, then calls S3.
5. On disconnect, abort any upload still in progress.

A `context.Context` scoped to the connection is passed through every layer down to the S3 calls.

## Calls to S3

Every SFTP request waits for S3, and the requests of a session other than reads and writes are served one after the other. A call to S3 that never returns would therefore hold a session, and with it a connection, for good. Three settings keep that from happening.

| Setting | Default | What it does |
|---|---|---|
| `S3Timeout` | 30 seconds | Bounds each call that carries no object data and is answered at once: head, list, delete, and the start and the abort of a multipart upload. All attempts of a call count |
| `S3StallTimeout` | 5 minutes | Fails a call when no byte has been sent or received on its connection to S3 for this long |
| `S3MaxAttempts` | the SDK's, three | How often a call is attempted before it fails |

The calls that move a file, and the two that S3 works on for as long as the object is large (CopyObject and CompleteMultipartUpload), cannot have a deadline for the whole call. For them the stall timeout is the bound: a transfer goes on for as long as bytes move, and ends when they stop. The time counts from the last byte in either direction, so S3 has the whole timeout to answer a request it works on in silence. A deployment whose storage takes longer than that to complete its largest uploads must raise it.

A call that times out is attempted again like any other failure, within the attempts allowed. So is a call whose answer was cut off in the middle, which the SDK by itself gives up ([ADR 0049](../ADR/0049-retry-answers-that-are-cut-off.md)). A download is the exception: once its body is being read, a stall fails the read of the client, which can ask again. A body that breaks for another reason is read on from a new stream ([ADR 0050](../ADR/0050-resume-a-broken-download-stream.md)).

The stall timeout is implemented in the connections of the HTTP client that the gateway gives the SDK, which speaks HTTP/1.1 only: with HTTP/2 several requests share a connection, and the bytes of one would hide the stall of another. It has no effect when `ConfigureS3` replaces that client. See [ADR 0027](../ADR/0027-timeouts-of-s3-calls.md).

The reference server has `-s3-timeout`, `-s3-stall-timeout`, `-s3-max-attempts` and `-s3-max-idle-conns`.

## Observability

Logs go to `Server.Logger`, audit events to `Server.EventHook`, and metrics and traces through `Server.Observer`, which the `otelsftp` package implements with OpenTelemetry. `Server.ConfigureS3` changes the options of the S3 client made for each connection, which is where the tracing of S3 calls, a retry policy, or an HTTP client of one's own is set. `Server.ConfigureS3Transport` changes the transport of the HTTP client those clients share, for TLS settings and proxies. See [observability.md](observability.md).

Events never contain secrets (passwords, secret access keys).
