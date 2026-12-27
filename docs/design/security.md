# Security

What the gateway exposes, what protects it, and what is left to the deployment. It records the review of the SSH server configuration ([ADR 0023](../ADR/0023-ssh-server-configuration.md)).

## What is exposed

One TCP port that speaks SSH. After authentication, only session channels are accepted and only the `sftp` subsystem is served on them.

| Request | Answer |
|---|---|
| Channel types other than `session` (port forwarding, X11, agent) | Rejected |
| `shell`, `exec`, `pty-req`, `env`, any subsystem but `sftp` | Refused |
| Global requests (`tcpip-forward`, keepalives) | Refused, which is a valid answer to a keepalive |
| Authentication method `none`, keyboard-interactive, host-based | Not offered |

The server identifies itself as `SSH-2.0-sssftp`, without a version, and sends no banner.

A request that fails because a call to the storage service did is answered with a fixed text: the code of the S3 error, that the storage service did not answer in time, or that the request to it failed. What the storage service or the connection to it said, which can name its endpoint and address, goes to the events, the observer and the log, not to the client. See [ADR 0048](../ADR/0048-short-errors-for-clients.md).

## Algorithms

The gateway offers what `golang.org/x/crypto/ssh` supports and does not list as insecure (`ssh.SupportedAlgorithms`). That is narrower than the library's own default, which still offers a few SHA-1 algorithms:

| Kind | Not offered by the gateway | Library default |
|---|---|---|
| Key exchange | `diffie-hellman-group14-sha1` | offered |
| MAC | `hmac-sha1-96` | offered |
| Public key signature | `ssh-rsa` (RSA with SHA-1) | accepted |
| Host key signature | `ssh-rsa`, for an RSA host key | offered |

RSA keys keep working, with the SHA-2 signatures (`rsa-sha2-256`, `rsa-sha2-512`) that clients have used for years. Every client of the [compatibility run](../clients.md) connects with the defaults.

`Server.KeyExchanges`, `Ciphers`, `MACs`, `HostKeyAlgorithms` and `PublicKeyAuthAlgorithms` replace a list for a deployment that must serve an old client. A name the library does not know is an error at start, since the library would drop it silently. The reference server has `-legacy-algorithms`, which adds the algorithms above.

Host keys are the embedding program's, and each signs with those of its algorithms that are in `HostKeyAlgorithms`. That list is separate from `PublicKeyAuthAlgorithms`, which is about the keys of users only. The library would sign with `ssh-rsa` as well for an RSA host key, so by default an RSA host key signs with SHA-2 only. A host key left without any allowed algorithm is an error at start. The reference server generates an Ed25519 key, and with an RSA key given to it signs with SHA-2 only unless `-legacy-algorithms` is set.

A server has one host key of a type, and can have keys of several types: two of one type are an error at start. The client is shown the key whose algorithm it asks for first, which for the common clients is the one they know. That is how a host key is replaced: the new one, of another type, is served beside the old one until clients know it, and the login events say which algorithm each client was shown. The reference server takes `-host-key` more than once for it. See [ADR 0043](../ADR/0043-host-keys-of-different-types-side-by-side.md).

A client that has logged in is told of all the host keys, with the request `hostkeys-00@openssh.com`, and can ask for proof that the server holds them (`hostkeys-prove-00@openssh.com`): a signature by each over the name of the request, the session identifier and the key. An OpenSSH client adds the proven keys it did not know to its known hosts and removes those the server no longer names, so a key that is added reaches its users by itself. The server signs for its own keys only, for no more keys in a request than it has, and one request of a connection at a time; an RSA key signs as the key exchange was signed if that was by an RSA key, and else with `rsa-sha2-512` if `HostKeyAlgorithms` allows it. Certificates are not named. Clients that an OpenSSH server does not tell, because they break on it, are not told. `Server.DisableHostKeyUpdate`, or `-host-key-update=false`, turns it off. See [ADR 0044](../ADR/0044-tell-clients-of-all-host-keys.md).

The library implements the strict key exchange extension against the Terrapin attack and uses it with clients that support it.

## Limits

| Limit | Setting | Default in the library | In the reference server |
|---|---|---|---|
| Authentication attempts per connection | `MaxAuthTries` | 6 | 6 |
| Failed authentications per address | `AuthLimiter` | none | 10 per minute |
| Time to complete the handshake | `HandshakeTimeout` | 2 minutes | 2 minutes |
| Connections | `MaxConnections` | unlimited | unlimited |
| Connections per client address | `MaxConnectionsPerAddress` | unlimited | unlimited |
| Connections per user | `MaxConnectionsPerUser` | unlimited | unlimited |
| Sessions per connection | `MaxSessions` | 10 | 10 |
| Open files and directories per connection | `MaxOpenFiles` | 32 | 32 |
| Uploads in progress on the server | `MaxUploads` | unlimited | unlimited |
| Size of a file that can be renamed | `MaxRenameSize` | 5 GiB | 5 GiB |
| Connections, uploads and open files of a tenant | `Session.TenantLimits` | none | what the user file says |
| Bytes per second of a tenant's uploads, and of its downloads | `Session.TenantLimits` | none | what the user file says |
| Operations per second of a tenant | `Session.TenantLimits` | none | what the user file says |
| Idle time | `IdleTimeout` | 30 minutes | 10 minutes |
| A call to S3 without object data | `S3Timeout` | 30 seconds | 30 seconds |
| A call to S3 on which nothing moves | `S3StallTimeout` | 5 minutes | 5 minutes |

### What one connection can take

An open file holds memory for as long as it is open, whether anything moves or not: up to about 24 MiB for a file opened for writing (the part being filled, and data written ahead of it), and up to 4 MiB for one opened for reading. A client does not have to send much to hold it, and a byte now and then keeps the idle timeout away.

So the files a connection may have open are limited, over all its sessions: `MaxOpenFiles`, 32 by default. With it and the other defaults, the buffers of one connection come to about 0.8 GiB if it holds 32 uploads without sending them on, and to about 1.3 GiB if all 32 also have parts on their way to S3 (40 MiB each). The process uses more than its buffers, up to about 65 MiB for an upload in the load test, which makes about 2 GiB for such a connection. Larger parts (`Server.PartSize`), more concurrent parts or a larger reorder buffer raise all of this in proportion. It takes intent to get there. Without it, one user with a valid account could take all the memory of an instance and with it the service of every other tenant. See [ADR 0030](../ADR/0030-limits-on-open-files-and-uploads.md).

Sessions are limited for the same reason, and because each has workers of its own.

### What the server can take

`MaxOpenFiles` bounds a connection, and `MaxConnections` the number of connections. Their product is far more than an instance has. What an operator can plan with is `MaxUploads`, the uploads in progress at once on the whole server: memory is then about that many times 65 MiB, plus up to about 10 MiB for each download (about 6 MiB with the usual clients, but a client decides whether its downloads take the larger window, so a limit is planned with 10) and 0.2 MiB for each connection ([load-test.md](../load-test.md)). An upload past the limit is refused when its file is opened, and the client can try again.

A deployment exposed to users it does not trust needs `MaxConnections`, `MaxUploads`, and a memory limit on the process, with `GOMEMLIMIT` set somewhat below that limit so that the Go runtime collects before the process is killed ([load-test.md](../load-test.md#what-it-shows)).

### What one address can take

`MaxConnections` counts connections that have not logged in, and such a connection keeps its place until the handshake timeout. Without another limit, one client can open all of them and keep everybody else out for as long as it goes on. The limits per user and per tenant come after a login, and the limit on failed logins does not see a connection that never tries.

`MaxConnectionsPerAddress` is the limit before a login: the connections one client address may have at once. An IPv6 client is counted by its /64, since it has that many addresses to choose from. It is off by default, because users behind a NAT or a proxy share an address, and how many of them there are is known to the operator only. Behind a load balancer it needs the PROXY protocol, without which every connection comes from the balancer. See [ADR 0038](../ADR/0038-connections-per-address.md).

It does not help against many addresses. That is for a firewall or the provider's protection.

### What one tenant can take

The limits of the server protect the instance, not its tenants from each other: one tenant can use all the uploads the server allows. What keeps a share for the others are the limits of a tenant, which the authenticator returns with each session ([authentication.md](authentication.md#tenants-and-their-limits)). With the uploads of every tenant limited to a fraction of `MaxUploads`, no tenant can take the instance from the rest.

## Isolation between users

The gateway holds no storage credentials. After a login it acts on S3 only with the credentials the authenticator returned for that user, so what a user can reach is decided by the storage service. A mistake in the gateway's path handling cannot reach another tenant's bucket. `TestTenantIsolation` checks this against s3rp.

SFTP paths are cleaned before they are resolved to a bucket and key, so `..` cannot leave the namespace.

## What is written to disk

Nothing, by default: the data of a transfer is in memory only, for as long as the gateway needs it.

With `UploadSpoolDir`, the parts of uploads in progress are written to files in that directory ([upload.md](upload.md#parts-in-files)). They are encrypted and authenticated with AES-256-GCM, with a key that is made for each part and kept in memory only, and they have no names. So:

- Nothing that reads the disk, a backup or a snapshot can read the data of a tenant, during the upload or after it.
- After the process has ended there is nothing left to read: the keys are gone, and the files with them.
- A file that is changed on the disk fails the upload it belongs to.
- Others who can use the directory cannot read the parts, but where a file could not be removed from the directory they see that it is there, how large and since when, and they can fill the disk. So the directory is made for the user of the gateway only, and one that is open to others is refused at the start ([ADR 0055](../ADR/0055-directory-of-upload-parts.md)).
- What it does not protect against is what memory is not protected against either: a process that can read the memory of the gateway has the keys.

## What is logged

- A failed login is an event (`login_failed`) with the user name, the method and the remote address, which goes to the log unless the deployment handles events itself. Never with the password or the offered key. Every single attempt, each key a client offers included, is logged at debug level.
- With S3 access key login the user name is the access key ID. It is an identifier, not a secret, and it is what an audit needs.
- The secret access key reaches the gateway in plain text inside the SSH channel and is kept in memory for the life of the connection. It is not logged, not put in events, and not given to the observer.
- At debug level, every SFTP request is logged with its path.
- Traces carry the user name and the path of each operation.
- Errors of the storage service are logged at debug level when a handshake fails. They can name the access key ID and the endpoint.
- The event of an operation that failed for a call to the storage service carries what the storage service said, with its request ID, and what the connection to it said. That can name the endpoint as well.

## What the deployment must do

- Keep the host key secret and the same on every instance, and publish its fingerprint. With password login, a user who accepts an unknown host key gives a man in the middle a reusable secret.
- Set `MaxConnections` and `MaxUploads`, and a memory limit on the process.
- Return a tenant and its limits from the authenticator, so that one tenant cannot use the whole instance.
- Behind a load balancer, pass the client address with the PROXY protocol, and trust it from the balancers only ([architecture.md](architecture.md#behind-a-load-balancer)). Otherwise the authentication limit counts the balancer.
- Use an `AuthLimiter` on a shared store if a per-instance limit is not enough.
- Expire incomplete multipart uploads on the storage service ([upload.md](upload.md)).

## Not reviewed

- The SSH and SFTP libraries themselves.
- Resistance to resource exhaustion by many addresses at once.
