# sssftp design

sssftp is an SFTP gateway for existing S3-compatible object storage.
It targets multi-tenant cloud services that already offer an S3-compatible storage service and want to give the same tenants SFTP access to the same buckets.

sssftp is a library. A service operator embeds it in their own server binary and plugs in implementations of its interfaces (authentication first of all). The repository also ships a reference server for proof of concept and local use.

## Contents

| Document | Topic |
|---|---|
| [architecture.md](architecture.md) | Components, package layout, the server API, extension points planned for operations |
| [authentication.md](authentication.md) | SSH authentication, the authenticator interfaces, how S3 credentials reach the gateway |
| [filesystem.md](filesystem.md) | Path namespace, mapping of SFTP operations to S3, reads |
| [upload.md](upload.md) | Writes: in-memory reordering and streaming multipart upload, parts in memory or in encrypted files |
| [security.md](security.md) | What is exposed, SSH algorithms, limits, what is written to disk, what is logged, what the deployment must do |
| [observability.md](observability.md) | Logs, audit events, metrics and traces |
| [testing.md](testing.md) | The layers of tests, the spec of the upload, fault tests, local verification and integration tests |

Decisions and their reasons are recorded in [../ADR/](../ADR/).

For whoever embeds the library, [../production.md](../production.md) is the guide to writing a production server with it.

## Scope of the proof of concept

Included:

- SFTP subsystem over SSH, public key and password authentication
- Path-style namespace (`/<bucket>/<key>`)
- List, stat, read, write, remove, mkdir, rmdir, rename of files
- Reference server with a static user file and with S3 access key login

Added since:

- Authentication rate limit, connection limits, idle timeout, graceful shutdown
- Limits on the open files of a connection, on the uploads of the server, and on the connections, uploads, open files, bandwidth and rate of operations of a tenant
- Timeouts for calls to S3, and a choice of SSH algorithms
- Part sizes that the embedding program decides
- PROXY protocol in the reference server
- Metrics and traces with OpenTelemetry

Designed for but not implemented yet:

- LOGICAL-style path mappings (chroot, virtual directories)
