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

The gateway keeps no state on local disk. Any number of instances can run behind a layer 4 load balancer as long as they share the SSH host key.

## Package layout

| Path | Content |
|---|---|
| `sssftp` (module root) | The library: `Server`, the interfaces, the SFTP handlers, the S3 backend |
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
    Logger:                 logger,
}
err := srv.Serve(ctx, listener)
```

- The embedding program supplies the host keys. sssftp does not generate or store them.
- At least one authenticator must be set. An authentication method is offered to clients only when its authenticator is set.
- `Serve` takes a `net.Listener` so the embedding program controls how connections arrive.
- `Serve` runs until its context is canceled. It then closes the listener and all connections, which aborts uploads in progress. Waiting for transfers to finish is left to the future `Shutdown`.
- `UploadConcurrency` and `ReorderBufferSize` tune memory use per upload. See [upload.md](upload.md).

## SSH surface

Only the `sftp` subsystem is served. Shell, exec, port forwarding, and agent forwarding requests are rejected. The legacy SCP protocol (which needs exec) is therefore not available; SCP clients that use the SFTP protocol work.

## Per-connection lifecycle

1. Accept a TCP connection.
2. SSH handshake. The authenticator is consulted and yields a `Session` on success.
3. Build an S3 client from the `Session`.
4. Serve SFTP requests. Every request resolves its path to a bucket and key, then calls S3.
5. On disconnect, abort any upload still in progress.

A `context.Context` scoped to the connection is passed through every layer down to the S3 calls.

## Extension points for operations

These are not implemented in the proof of concept. The structure above leaves room for each.

| Feature | Where it attaches |
|---|---|
| PROXY protocol | A wrapped `net.Listener` passed to `Serve`. The real client address then appears in `AuthRequest.RemoteAddr` and in events |
| Audit events | `EventHook` receives login and file operation events. The default implementation logs them with `slog` |
| Metrics and traces | The connection context carries through all layers. Instrumentation attaches to the S3 client middleware and to `EventHook` |
| Connection limits, idle timeout | `Server` tracks connections. Limits become `Server` settings |
| Graceful shutdown | `Server.Shutdown(ctx)` stops accepting and waits for connections with transfers in progress |

Events must never contain secrets (passwords, secret access keys).
