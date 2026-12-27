# sssftp

sssftp is an SFTP gateway for existing S3-compatible object storage.

It is a Go library for building an SFTP server whose files are objects in S3 buckets, plus a reference server. Users log in over SFTP and work on their buckets with their own S3 credentials. The gateway has no storage credentials of its own and keeps nothing on local disk.

**Status: not released yet, and not run in production yet.** It is tested against local S3-compatible servers (versitygw and s3rp) and with the SFTP clients listed below, and it has the limits, timeouts and observability a service needs. The API can still change.

## Features

- Paths are `/<bucket>/<key>`, like the PATH home directory type of AWS Transfer Family
- Public key authentication, and password authentication with an S3 access key ID and secret access key
- Authentication is an interface. Your implementation decides who may log in and which S3 credentials they get
- Uploads are streamed to S3 as multipart uploads through a bounded amount of memory
- List, stat, read, write, remove, mkdir, rmdir, and rename of files
- Limits for a multi-tenant service: connections in total, per client address and per user, open files per connection, uploads on the server, and connections, uploads and open files per tenant
- A limit on failed logins, an idle timeout, timeouts for calls to S3, and a shutdown that lets transfers finish
- Audit events, and metrics and traces with OpenTelemetry
- SSH algorithms without SHA-1 by default

## Limitations

- Resume and append of uploads are not supported. A file is always uploaded whole, over one connection
- An uploaded file appears when the client closes it. An upload whose connection is lost stores nothing. A client that closes a file it gave up on stores what it had sent: the gateway cannot tell that close from a complete one
- The largest file that can be uploaded is about 78 GiB (10,000 parts of 8 MiB) by default. A program that embeds the library can raise it with larger parts (`Server.PartSize`), at the cost of memory
- Directories cannot be renamed. Files larger than 5 GiB cannot be renamed unless the deployment allows it (`-max-rename-size`), and then the rename takes time in proportion to the size
- A connection may have 32 files and directories open at once by default
- Rename is a copy followed by a delete, and is not atomic
- Permissions, ownership, and times cannot be set. Requests to set them succeed and do nothing
- Symbolic links and hard links are not supported
- Only the SFTP subsystem is served: no shell, no exec, no port forwarding

## Try it locally

This needs [versitygw](https://github.com/versity/versitygw) as the local S3-compatible server.

```console
$ make run-versitygw   # terminal 1: S3 server on 127.0.0.1:7070 with a bucket "test"
$ make run-local       # terminal 2: sssftp on 127.0.0.1:2222
$ sftp -P 2222 sssftp@127.0.0.1    # password: sssftp-secret
sftp> cd /test
sftp> put README.md
```

The user name and password are the access key ID and secret access key of the S3 server.

## Reference server

```console
$ sssftp -endpoint http://127.0.0.1:7070 -host-key ./host_key
```

| Flag | Default | Meaning |
|---|---|---|
| `-listen` | `127.0.0.1:2222` | Address to listen on |
| `-host-key` | (temporary key) | Path to the SSH host private key. Created, as an Ed25519 key, if it does not exist. Can be given more than once, for keys of different types that all exist: see [replacing the host key](docs/production.md#the-server) |
| `-access-key-login` | `true` | Accept an S3 access key ID and secret access key as user name and password |
| `-endpoint` | (AWS) | S3 endpoint URL for access key login |
| `-region` | `us-east-1` | S3 region for access key login |
| `-path-style` | `true` | Use path-style S3 addressing for access key login |
| `-users` | | Path to a JSON file of users for public key authentication |
| `-max-connections` | `0` | Connections served at once. `0` means no limit |
| `-max-connections-per-user` | `0` | Connections one user may have at once. `0` means no limit |
| `-max-connections-per-address` | `0` | Connections one client address may have at once, those that have not logged in included. An IPv6 /64 counts as one address. `0` means no limit |
| `-max-open-files` | `32` | Files and directories one connection may have open at once. `0` means no limit |
| `-max-rename-size` | `5GiB` | Largest file that can be renamed, in bytes or with a unit (`MiB`, `GiB`, `TiB`). Files above 5 GiB are copied in parts on the storage service, and the client waits that long |
| `-max-uploads` | `0` | Uploads in progress at once on the whole server. `0` means no limit |
| `-upload-spool-dir` | | Directory in which the parts of uploads are kept in encrypted files, in place of memory. It should be on a disk, and for the gateway only: it is made with mode 0700 if it is not there, and one that others can use is refused. Without the flag they are kept in memory |
| `-idle-timeout` | `10m` | Close a connection with no SFTP request for this long. `0` disables |
| `-s3-timeout` | `30s` | Bound of each call to S3 that carries no object data (head, list, delete). `0` means no bound |
| `-s3-stall-timeout` | `5m` | Fail a call to S3 when no byte moves on its connection for this long. `0` means no check |
| `-s3-max-attempts` | `0` | Attempts of a call to S3 before it fails. `0` leaves it to the SDK, which makes three |
| `-s3-max-idle-conns` | `0` | Idle connections to a host of the storage service kept to be used again, over all SFTP connections. `0` means no limit |
| `-host-key-update` | `true` | Tell clients that have logged in of all host keys, so that OpenSSH clients learn one that was added (their `UpdateHostKeys` option) |
| `-legacy-algorithms` | `false` | Also offer SHA-1 algorithms for old clients: `diffie-hellman-group14-sha1`, `hmac-sha1-96`, and `ssh-rsa` signatures of public keys and of an RSA host key |
| `-otel` | `false` | Report metrics and traces with OpenTelemetry over OTLP/HTTP, configured by the `OTEL_*` environment variables |
| `-proxy-protocol` | `false` | Read the client address from a PROXY protocol header (v1 or v2), for use behind a load balancer |
| `-proxy-protocol-trusted` | | Comma-separated networks (CIDR) or addresses of the load balancers. Required with `-proxy-protocol`: connections from them must begin with a header, and no header is believed from anywhere else |
| `-shutdown-timeout` | `30s` | On SIGTERM or SIGINT, wait this long for transfers in progress before closing their connections |
| `-auth-max-failures` | `10` | Failed authentication attempts allowed per remote address within the window. `0` disables the limit |
| `-auth-failure-window` | `1m` | Time window of `-auth-max-failures` |
| `-debug` | `false` | Enable debug logging, including every SFTP request |
| `-log-format` | `text` | Log format: `text` or `json` |
| `-version` | | Show the version and exit |

### Users for public key authentication

```json
{
  "users": [
    {
      "name": "alice",
      "authorized_keys": ["ssh-ed25519 AAAA... alice@example"],
      "home_directory": "/bucket/prefix",
      "s3": {
        "endpoint": "http://127.0.0.1:7070",
        "region": "us-east-1",
        "access_key_id": "...",
        "secret_access_key": "...",
        "use_path_style": true
      },
      "tenant": "acme",
      "tenant_limits": {"max_connections": 20, "max_uploads": 5, "max_open_files": 50, "upload_bytes_per_second": 10485760, "download_bytes_per_second": 10485760, "operations_per_second": 100}
    }
  ]
}
```

`tenant` and `tenant_limits` are optional, and so is each limit: they hold for all users of the tenant together. The rates, of bytes and of operations such as opens, stats and removals, slow a tenant down without failing anything.

This file holds secret access keys in plain text. It is meant for local use.

## Library

Implement `PublicKeyAuthenticator`, `PasswordAuthenticator`, or both, and run a `Server`.

**[docs/production.md](docs/production.md) is the guide for writing a production server with the library**: authentication, tenants, sizing, load balancers, shutdown, and a checklist.

```go
type myAuth struct{}

// LookupUser returns the public keys registered for a user name and the
// S3 access to use when one of them authenticates.
func (myAuth) LookupUser(ctx context.Context, req *sssftp.AuthRequest) (*sssftp.User, error) {
	keys, creds, err := lookupInMyService(ctx, req.User)
	if err != nil {
		return nil, sssftp.ErrAuthFailed
	}
	return &sssftp.User{
		PublicKeys: keys,
		Session: &sssftp.Session{
			User:          req.User,
			HomeDirectory: "/" + req.User + "-bucket",
			Endpoint:      "https://s3.example.com",
			Region:        "us-east-1",
			Credentials:   creds, // an aws.CredentialsProvider
		},
	}, nil
}

func main() {
	srv := &sssftp.Server{
		HostKeys:               []ssh.Signer{hostKey},
		PublicKeyAuthenticator: myAuth{},
	}
	l, _ := net.Listen("tcp", ":2222")
	log.Fatal(srv.Serve(context.Background(), l))
}
```

A `Session` can name the tenant of its user and the tenant's limits on connections, uploads and open files, which the server enforces over all users of the tenant.

`Server.EventHook` receives login and file operation events, for audit logs. `Server.Observer` is told of connections, logins and operations as they happen; the `otelsftp` package turns that into OpenTelemetry metrics and traces. See [docs/design/observability.md](docs/design/observability.md).

## Documentation

| | |
|---|---|
| [docs/production.md](docs/production.md) | Writing a production server with the library |
| [docs/clients.md](docs/clients.md) | The SFTP clients that are tested, and the settings they need |
| [docs/aws-transfer-family.md](docs/aws-transfer-family.md) | What is the same as AWS Transfer Family and what differs |
| [docs/load-test.md](docs/load-test.md) | The result of a load test, and what memory to plan for |
| [docs/sftpgo-comparison.md](docs/sftpgo-comparison.md) | The same transfers through SFTPGo, as a yardstick for tuning sssftp |
| [docs/design](docs/design/README.md) | The design |
| [docs/ADR](docs/ADR) | The decisions behind the design |

## Clients

OpenSSH (`sftp`, `scp`), rclone, lftp, curl, Paramiko, PuTTY (`psftp`), sshfs and WinSCP are run against sssftp regularly. See [docs/clients.md](docs/clients.md).

## Testing

```console
$ make test              # unit tests
$ make test-integration  # starts versitygw and runs all tests
$ make test-integration-s3rp   # the same against s3rp
$ SSSFTP_TEST_S3_FAULT=conn-error make test-integration   # with every call to S3 failing once
$ ./clients/run.sh       # runs real SFTP clients against sssftp
$ ./bench/run.sh         # load test: throughput and memory under many transfers
```

## LICENSE

MIT

## Author

FUJIWARA Shunichiro
