# Writing a production server with sssftp

sssftp is a library. The reference server in `cmd/sssftp` is for trying it out; a service that offers SFTP to its own users writes its own server, a small program that plugs the service's user database into the library and sets the limits its instances can carry. This guide is for whoever writes that program.

It says what to do and points to the design documents for why. The code here is compiled with the tests, in [example_test.go](../example_test.go).

## What the program has to provide

| | What | Where it goes |
|---|---|---|
| Required | Who may log in, and the S3 credentials they get | `Server.PublicKeyAuthenticator`, `Server.PasswordAuthenticator` |
| Required | A host key that is the same on every instance | `Server.HostKeys` |
| Required | Limits that fit the memory of an instance | `Server.MaxConnections`, `Server.MaxUploads`, and the tenant's limits in the `Session` |
| Recommended | A limit on failed logins | `Server.AuthLimiter` |
| Recommended | An audit log | `Server.EventHook` |
| Recommended | Metrics and traces | `Server.Observer`, `Server.ConfigureS3` |
| Recommended | A shutdown that lets transfers finish | `Server.Shutdown` |

Everything else has a default that is meant for production: the SSH algorithms, the timeouts of calls to S3, 32 open files per connection, 10 sessions per connection, an idle timeout of 30 minutes, a handshake timeout of 2 minutes.

## Authentication

The gateway has no credentials of its own. Every user works on the storage service with credentials that are theirs, and it is the storage service that decides what they may read and write. The authenticator's job is to say who may log in and to hand over those credentials.

```go
// LookupUser returns the keys a user may log in with and the session they
// get. It only reads: it is called before the client has proven anything,
// and several times per connection.
func (a serviceAuth) LookupUser(ctx context.Context, req *sssftp.AuthRequest) (*sssftp.User, error) {
	acct, err := a.accounts.Find(ctx, req.User)
	if err != nil {
		// The client is told nothing but that the login failed.
		return nil, fmt.Errorf("%w: %w", sssftp.ErrAuthFailed, err)
	}
	return &sssftp.User{
		PublicKeys: acct.Keys,
		Session: &sssftp.Session{
			User:          acct.Name,
			HomeDirectory: "/" + acct.Bucket,
			Endpoint:      "https://s3.example.com",
			Region:        "us-east-1",
			Credentials: credentials.NewStaticCredentialsProvider(
				acct.AccessKeyID, acct.SecretAccessKey, acct.SessionToken),
			Tenant: acct.Tenant,
			TenantLimits: sssftp.TenantLimits{
				MaxConnections: acct.MaxConnections,
				MaxUploads:     acct.MaxUploads,
				MaxOpenFiles:   acct.MaxOpenFiles,
				// bytes per second over all transfers of the tenant
				UploadBytesPerSecond:   acct.UploadRate,
				DownloadBytesPerSecond: acct.DownloadRate,
				// opens, stats, removals and the like per second
				OperationsPerSecond: acct.OperationRate,
			},
		},
	}, nil
}
```

- **`LookupUser` must not change anything.** It is called before the client has proven that it holds a key, and more than once per connection. Do not count logins in it, do not issue credentials that cost something, and do not log a login. The library verifies the signature; a login that succeeded shows as an `EventLogin`.
- **`Credentials` is an `aws.CredentialsProvider`.** It is asked whenever the S3 client needs credentials, so a provider that issues short-lived credentials and renews them works, and is better than long-lived keys. Wrap it in `aws.NewCredentialsCache` if issuing is expensive.
- **The home directory restricts nothing.** It is where a session starts. A user can `cd /` and list every bucket their credentials can list. What a user may reach is decided by their credentials alone, so scope the credentials, not the path.
- **Password login** is a `PasswordAuthenticator`, which gets the password and returns the `Session`. `AccessKeyAuthenticator` is one that takes an S3 access key ID and secret access key as user name and password; its `Prepare` function is where to set the tenant of the key. With passwords, a user who accepts an unknown host key gives away a secret that can be used again, so publish the fingerprint of the host key.
- **The context has a deadline.** Authentication has to finish within the handshake timeout (`Server.HandshakeTimeout`, 2 minutes by default), and the context ends with it.

See [design/authentication.md](design/authentication.md).

## Tenants

A service has tenants, and a tenant has users. Without limits per tenant, the users of one tenant can use every upload the server allows and leave nothing for the others.

Return the tenant and its limits in the `Session`, as above. The server counts connections, uploads in progress and open files over all users and connections of the tenant, and refuses what goes past a limit. Limits can differ per tenant, by plan or contract. When they change, new logins are judged by the new values and nothing in use is cut off.

Give every tenant a fraction of `Server.MaxUploads`. Then no tenant can take the instance from the rest.

A tenant within those limits can still take the bandwidth of an instance, and the calls to the storage service that go with it. `UploadBytesPerSecond` and `DownloadBytesPerSecond` bound how fast it transfers, over all its users and connections. A transfer past the rate is slowed down, not failed, and its event says for how long (`throttled`). `OperationsPerSecond` does the same for what is not data: opens, stats, listings, removals and renames, which a client that walks a large tree makes by the thousand. Unlike the other limits, the rates of a tenant are those of its last login, for the connections it has already too. See [design/authentication.md](design/authentication.md#rates).

The counting is per process. A tenant with connections on several instances has its limits on each, and its rates.

## Sizing an instance

Memory is decided by the transfers in progress, not by the connections. These are measurements of one load test with the defaults ([load-test.md](load-test.md)), on one machine with the storage service next to it. They are what to start from, not bounds: slow clients, a distant storage service, TLS to it and hours of running were not measured.

| | Resident memory |
|---|---|
| An upload of a large file | up to about 65 MiB |
| An upload of a large file, with its parts in files (`UploadSpoolDir`) | up to about 15 MiB |
| An upload of a file smaller than a part (8 MiB) | a few times the file |
| A download | about 6 MiB, and about 10 MiB with a client that reads far out of order. Plan with 10: the client decides which it is |
| A connection that does nothing | 0.2 MiB |
| The process itself | about 20 MiB |

1. **Set `MaxUploads`** to what the memory of the instance carries, with headroom: for an instance with 4 GiB, 40 uploads come to an estimated 2.6 GiB, which leaves room for downloads, connections, and for the estimate being off. Then run a load that looks like yours against it ([bench/](../bench/README.md)) before relying on the number.
2. **Set `MaxConnections`**, to a number the instance can hold even if all of them log in: connections that are being authenticated count too.
3. **Set `MaxConnectionsPerAddress`** well below `MaxConnections`, so that one client cannot take every connection without logging in. Choose it for the largest group of your users behind one address, a company's NAT for example: they share it. An IPv6 /64 counts as one address.
4. **Set a memory limit on the process and `GOMEMLIMIT` somewhat below it**, so that the Go runtime collects garbage before the process is killed. With many small files or short connections, also raise `GOGC` (to 400, for example): a gateway with a small heap otherwise spends a third of its processor time collecting.
5. **Leave `MaxOpenFiles` at 32** unless your clients need more. It is what bounds the memory one connection can hold.

Budget downloads apart from uploads: `MaxUploads` does not limit them, and there is no limit on the downloads of the whole server. A connection can have up to `MaxOpenFiles` files open for reading at up to about 10 MiB each, so what bounds downloads is the connections times that, and the limits on open files of the tenants. Where downloads are many, it is the tenants' `MaxOpenFiles` that keeps them within the instance.

**If uploads are what the memory goes to**, set `UploadSpoolDir` to a directory on a disk. The parts of uploads are then kept there in files, and an upload costs about 15 MiB where it cost up to 65, for 20 to 40% more processor time and somewhat less throughput when many upload at once ([load-test.md](load-test.md#upload-parts-in-files)). The files are encrypted with keys that are kept in memory only, and they end with the process, so the data of your tenants is not readable on the disk and nothing has to be cleaned up. The disk needs room for three parts (24 MiB with the defaults) for every upload allowed at once, so set `MaxUploads` all the same. Give the gateway a directory of its own that only its user can use (mode 0700): it makes the directory so if it is not there, and does not start with one that others can use. They could not read the parts, but they could see how many there are and fill the disk. So not `/tmp` itself, but a directory below it will do. Do not put the directory on tmpfs: that is memory. A memory limit of a container counts the page cache that the files pass through, though the system can take it back, so lower such a limit in steps and watch.

**Renames of files above 5 GiB** are refused unless you set `MaxRenameSize`. Such a file is copied in parts on the storage service, and the client waits for one answer as long as that takes, so choose the size from how fast your storage service copies: measure a rename of a few gigabytes against it, and allow what stays within the time your users' clients wait for an answer. A copy in progress counts as an open file of its connection, and a shutdown waits for it. Leave the limit at its default if your users can turn off uploads to a temporary name ([clients.md](clients.md)): then nothing renames large files.

Files larger than about 78 GiB need larger parts. Let them grow with the file, so that small uploads do not pay for it:

```go
// 8 MiB for the first 1,000 parts, 64 MiB for the next 4,000, and
// 512 MiB from there: files of up to 2.7 TiB.
srv.PartSize, err = sssftp.SteppedPartSize(8<<20,
	sssftp.PartSizeStep{FromPart: 1001, Size: 64 << 20},
	sssftp.PartSizeStep{FromPart: 5001, Size: 512 << 20},
)
```

An upload holds up to three parts at once, so an upload that has reached parts of 512 MiB holds 1.5 GiB. Count that when choosing `MaxUploads`. See [design/upload.md](design/upload.md).

## The server

```go
srv := &sssftp.Server{
	HostKeys:               []ssh.Signer{hostKey},
	PublicKeyAuthenticator: serviceAuth{accounts: db},
	Logger:                 logger,
	EventHook:              auditLog{logger: logger},

	MaxConnections:           2000,
	MaxConnectionsPerAddress: 100,
	MaxConnectionsPerUser:    20,
	MaxUploads:               40,
	AuthLimiter:              sssftp.NewMemoryAuthLimiter(10, time.Minute),
}
```

- **Host key.** Every instance behind one address must have the same key, or clients see the key change and refuse to connect. Keep it where the service keeps its secrets, and publish its fingerprint. Ed25519 is enough for current clients; add an RSA key if old ones must connect.
- **Replacing the host key.** A client refuses a server whose key has changed, so a key is not swapped: the new one, of another algorithm, is served beside the old one in `Server.HostKeys` (the reference server: `-host-key` once for each). Two keys of the same type cannot be served together: that is an error at start. See [ADR 0043](ADR/0043-host-keys-of-different-types-side-by-side.md).
  - OpenSSH and the clients built on PuTTY ask for the algorithms of the keys they know of a host, and so go on being shown the old key. Not every client does: one that pins the old fingerprint and asks for the new algorithm first, as a program on a Go or Java SSH library may, is shown the new key and refuses it. That fails in the handshake, before there is any event. So publish the new fingerprint before the key is added, and try the clients your users have.
  - Users of OpenSSH get the new key by themselves. The server tells every client that has logged in of all its host keys, and an OpenSSH client (`ssh`, `sftp`, `scp`, and what runs them, such as lftp and sshfs) adds those it did not know to its known hosts, and removes one the server has dropped: its `UpdateHostKeys` option, on by default unless the user has set another known hosts file. They need one login between the day the key is added and the day the old one is removed. Users of other clients have to accept the new fingerprint. See [ADR 0044](ADR/0044-tell-clients-of-all-host-keys.md).
  - The `login` events say which algorithm each client was shown (`host_key_algorithm` in the default log; a hook of your own has to record `Event.HostKeyAlgorithm`, as `auditLog` in [example_test.go](../example_test.go) does): who still uses the old key, and after the new one was added, that logins did not drop. An RSA key shows as the signature it made, `rsa-sha2-256` or `rsa-sha2-512` (or `ssh-rsa`, where that is allowed): all of them are the one RSA key. Remove the old key when none of its algorithms shows there any more and users have had the new fingerprint for as long as you announced. That an algorithm no longer shows does not by itself say that every client has the new key.
- **`AuthLimiter`.** `MemoryAuthLimiter` counts failed logins per client address in the process. With several instances an attacker gets the allowance on each; implement `AuthLimiter` on a shared store if that matters.
- **Old clients.** The defaults leave out SHA-1. A client that needs `ssh-rsa` signatures or an old key exchange is refused until the program names those algorithms in `Server.KeyExchanges`, `MACs`, `HostKeyAlgorithms` and `PublicKeyAuthAlgorithms`. See [design/security.md](design/security.md#algorithms).

## Behind a load balancer

A load balancer hides the address of the client: every connection comes from the balancer. The limit on failed logins and the limit on connections per address then count the balancer, and the audit log names it.

Use the PROXY protocol. The library does not read it itself; `Serve` takes a `net.Listener`, and one that reads the header is enough:

```go
import "github.com/pires/go-proxyproto"

policy, err := proxyproto.PolicyFromRanges(balancerNetworks, proxyproto.REQUIRE, proxyproto.SKIP)
// ...
err = srv.Serve(ctx, &proxyproto.Listener{Listener: l, ConnPolicy: policy})
```

Believe the header from the balancers only, as this policy does. A header believed from anywhere lets a client choose the address it is counted and logged under. See [design/architecture.md](design/architecture.md#behind-a-load-balancer).

Set the idle timeout of the balancer above `Server.IdleTimeout`, so that it is the gateway that closes idle connections and says so in its log.

## Shutdown and deploys

```go
ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
defer stop()
served := make(chan error, 1)
go func() { served <- srv.Serve(context.Background(), l) }()
select {
case err := <-served:
	logger.Error("serve", "error", err)
	return
case <-ctx.Done():
}
shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
defer cancel()
if err := srv.Shutdown(shutdownCtx); err != nil {
	logger.Warn("closed connections with transfers in progress", "error", err)
}
// Serve returns once every connection has ended.
if err := <-served; err != nil && !errors.Is(err, sssftp.ErrServerClosed) {
	logger.Error("serve", "error", err)
}
```

`Shutdown` stops accepting connections, closes the ones that have no file open, and waits for the others to close their files. A transfer in progress finishes; a new one is refused. When the context ends, what is left is closed and its uploads are aborted. `Serve` returns after that, once the aborts have been answered, which can take up to 30 seconds each when the storage service is slow.

Give it as long as your largest transfers take, and tell the orchestrator to wait longer than that before it kills the process, by a minute or so: the aborts come after the deadline of `Shutdown`, and a process that is killed before they are done leaves the parts it had sent on the storage service, where they are charged for until a lifecycle rule removes them. The client of an upload that is cut off has to send the file again from the start: uploads cannot be resumed.

## Logs, audit and metrics

- **`Logger`** gets diagnostics: connections refused before they log in, failures of the storage service, and at debug level every request. What users did, and what they were refused, is in the events.
- **`EventHook`** gets the events an audit needs, each with the time, the user, the tenant and the client address:
  - `login`, with how the user authenticated, the version string of the client and the algorithm of the host key it was shown, and `logout`
  - `login_failed`: a wrong password, each time, or a connection that offered public keys and ended without a login, once
  - `login_refused`: a login that authenticated and was closed because the user or the tenant had as many connections as it may
  - `read`, `write`, `remove`, `mkdir`, `rmdir`, `rename`, with the path, the target of a rename, the bytes of a read or write, and the error if it failed. A file that could not be opened has a `read` or `write` event with the error, and so has an open that a limit refused
  - There is no event for a listing or a stat, which are many and change nothing, and none for a connection that is closed before it authenticates. Every operation, those included, is told to the `Observer`.

  Setting the hook replaces the default, which writes the events to `Logger`, so record all of this: `auditLog` in [example_test.go](../example_test.go) does. It is called on the path of the request, so hand events to something that does not block.
- **`Observer`** is told of connections, logins and operations as they happen. The `otelsftp` package turns that into OpenTelemetry metrics and traces, the calls to S3 included:

```go
obs, err := otelsftp.NewObserver(otelsftp.WithTracerProvider(tp), otelsftp.WithMeterProvider(mp))
// ...
srv.Observer = obs
srv.ConfigureS3 = obs.ConfigureS3
```

Worth an alert: operations with the outcome `limit_exceeded` (a limit is too low, or someone is testing it), failed logins, and the memory of the process against its limit. See [design/observability.md](design/observability.md).

## On the storage service

- **Expire incomplete multipart uploads** with a lifecycle rule. The gateway aborts an upload whose connection is lost, but a process that is killed cannot, and the parts it had sent stay and are charged for. An upload without parts can also be left when the answer of the storage service to the start of an upload is lost on its way: the request is sent again and starts a second upload, and the gateway never learns of the first.
- **Scope the credentials.** They are the only access control there is.
- **Timeouts.** A call to S3 that is answered at once (head, list, delete, and the start and the abort of a multipart upload) is given 30 seconds (`S3Timeout`). Calls that carry data or take as long as the object is large have no such bound: reads, the upload of parts, the completion of a multipart upload, and the copy behind a rename. What ends those when they hang is `S3StallTimeout`, which fails a call when no byte has moved on its connection for 5 minutes. A storage service that takes longer than that to complete a large multipart upload or a copy in silence needs a longer one.
- **An HTTP client of your own removes the stall timeout.** It is built into the HTTP client the library makes. If `ConfigureS3` sets another, nothing ends a stalled transfer unless that client does: give it an equivalent, a deadline on reads and writes of its connections that is renewed while bytes move.
- **A storage service with a certificate of a private authority, or behind a proxy:** set `ConfigureS3Transport`, which changes the transport of the HTTP client the library shares between all connections. That keeps the sharing and the stall timeout, which an HTTP client of your own does not have. The check of an access key at a login (`VerifyByListBuckets`) uses that transport too.
- **An HTTP client of your own is for all connections.** The library gives the S3 clients of all SFTP connections one HTTP client, so that connections to the storage service are used again and a login costs no handshake with it. A client you set in `ConfigureS3` takes its place: set one that all calls of the function share, not a new one in every call, or every SFTP connection opens connections of its own and leaves them to their idle timeout. A service with many short connections runs out of file descriptors that way.
- **The connections to the storage service** are as many as the requests at their peak: a few for an SFTP connection that uploads, since parts go two at a time, and one for one that downloads. They are kept for a minute and a half and then closed. Leave `S3MaxIdleConns` at zero unless the storage service must see fewer when little is going on, and then set it no lower than the requests you expect at once: below that the gateway is slower than without any sharing, since connections are closed and made again all the time. The library speaks HTTP/1.1 to the storage service, so that every request has a connection to itself.

## What to tell your users

- Uploads cannot be resumed or appended to, and a file appears when its upload is complete.
- Permissions, owners and times cannot be set; requests to set them succeed and do nothing.
- WinSCP and rclone upload to a temporary name and rename, which here costs a copy on the storage service for every file and fails above 5 GiB, or above `MaxRenameSize` if you set it. Turning that off is faster and cheaper, with one trade-off to tell users about: a client that closes a file it gave up on, after a canceled transfer or a local read error, then replaces the existing file with an incomplete one. Users who must never lose an existing file to a failed upload should keep the temporary name for files up to 5 GiB, or upload under another name and rename. See [clients.md](clients.md), which has the settings for each client that is tested.
- rclone must keep `--sftp-chunk-size` at its default of 32k: with a larger value its downloads fail. Programs built on the same library (`pkg/sftp`) with a larger packet size can get a part of a file without an error. See [clients.md](clients.md#rclone-leave-the-chunk-size-at-32k).
- Users who come from AWS Transfer Family: [aws-transfer-family.md](aws-transfer-family.md).

## Checklist

- [ ] The authenticator only reads, and returns credentials scoped to the user
- [ ] The `Session` names the tenant and its limits
- [ ] One host key on all instances, its fingerprint published
- [ ] `MaxConnections` and `MaxUploads` set from the memory of an instance
- [ ] `MaxConnectionsPerAddress` set, below `MaxConnections`
- [ ] A memory limit on the process, and `GOMEMLIMIT` below it
- [ ] `AuthLimiter` set
- [ ] PROXY protocol from the load balancer, trusted from the balancers only
- [ ] `Shutdown` on SIGTERM, with a grace period that the orchestrator honours
- [ ] `EventHook` writing the audit log, `Observer` reporting metrics
- [ ] A lifecycle rule that expires incomplete multipart uploads
- [ ] Larger parts (`PartSize`) if files above 78 GiB are expected
