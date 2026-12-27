# Authentication

## Model

Authentication answers two questions at once:

1. Is this SSH client allowed in?
2. Which S3 credentials does the gateway use on its behalf?

Both answers come from an authenticator that the embedding program supplies. The gateway has no privileged storage credentials. After login it acts on S3 only with the credentials of the authenticated user, so a bug in the gateway cannot cross tenant boundaries that the storage service enforces.

This follows the custom identity provider model of AWS Transfer Family, with S3 credentials taking the place of an IAM role.

## Interfaces

A sketch. Names may change during implementation.

```go
type AuthRequest struct {
    User       string
    RemoteAddr net.Addr
}

type Session struct {
    User          string
    HomeDirectory string                  // e.g. "/bucket/prefix". "/" if empty
    Endpoint      string
    Region        string
    Credentials   aws.CredentialsProvider
    UsePathStyle  bool
    Tenant        string       // the tenant of the user, for the limits below
    TenantLimits  TenantLimits // MaxConnections, MaxUploads, MaxOpenFiles, and rates
}

// PublicKeyAuthenticator looks up a user by name.
type PublicKeyAuthenticator interface {
    LookupUser(ctx context.Context, req *AuthRequest) (*User, error)
}

type User struct {
    PublicKeys []ssh.PublicKey
    Session    *Session
}

// PasswordAuthenticator verifies a user name and password.
type PasswordAuthenticator interface {
    AuthenticatePassword(ctx context.Context, req *AuthRequest, password string) (*Session, error)
}
```

`Session.Credentials` is a provider rather than a fixed key pair so that implementations can hand out temporary credentials and refresh them during a long session.

`Session` is where LOGICAL-style path mappings will be added later. See [filesystem.md](filesystem.md).

## Public key authentication

The authenticator returns the public keys registered for the user name. sssftp compares the key offered by the client against that list and verifies the signature.

- Matching keys is done by the library, not by the embedding program, to keep that security-critical step in one place.
- `LookupUser` must have no side effects. SSH clients probe whether a key is acceptable before signing with it, so the lookup runs for connections that never complete authentication.
- A login event is emitted only after the SSH handshake has completed.

## Password authentication

The authenticator receives the user name and password and decides.

The library ships one implementation: **S3 access key login**. The user name is an access key ID and the password is its secret access key. The resulting `Session` uses that key pair as its credentials.

- The embedding program can replace how the key pair is verified. The default verifies it by calling ListBuckets. That call is made as the calls of the sessions are: with the transport and the options of the `Server`, and over the same connections. See [ADR 0051](../ADR/0051-login-check-with-the-server-settings.md).
- The embedding program can replace how the home directory is chosen. The default is `/`.
- Temporary credentials that need a session token cannot be used this way.

Points the embedding program must take care of:

- The secret access key reaches the gateway in plain text inside the SSH channel. It must not be logged or included in events.
- A client that does not verify the host key can leak a reusable secret to a man in the middle. Publish the host key fingerprint to users.
- Each attempt can cause a call to the storage service. Set an `AuthLimiter` ([below](#limiting-attempts)).

## Tenants and their limits

A service has tenants, a tenant has users, and what must be bounded is what a tenant takes of an instance: otherwise the users of one tenant, each with several connections, can use everything the server allows and leave nothing for the others.

Only the authenticator knows which tenant a user belongs to and what that tenant is allowed. So the `Session` it returns names the tenant and carries the tenant's limits:

| Limit | Counted over all users and connections of the tenant | Past it |
|---|---|---|
| `MaxConnections` | connections | the login authenticates and is then closed |
| `MaxUploads` | files open for writing | the open is refused |
| `MaxOpenFiles` | files and directories open | the open is refused |
| `UploadBytesPerSecond` | bytes of files that clients send | the write waits |
| `DownloadBytesPerSecond` | bytes of files that clients are sent | the read waits |
| `OperationsPerSecond` | operations begun | the operation waits |

A limit left at zero does not apply. A session without a tenant is not counted.

The gateway does the counting. An authenticator could not: it is asked when a login is attempted and never told when a connection ends, for public keys it is asked before the client has proven anything and several times per connection, and uploads come after the login.

The limits a session carries are the tenant's as they were when that session logged in. When they change, sessions of one tenant carry different values for a while. Every check compares what the tenant has in use at that moment with the limits of the session that asks, so a new login is judged by the new limits, and nothing that is in use already is cut off.

The rates are different in that, since a rate is shared: the rates of a tenant are those of the session that logged in last, for all its connections. See [Rates](#rates).

`AccessKeyAuthenticator` has a `Prepare` function to set the tenant of an access key, and the static user file has `tenant` and `tenant_limits`. See [ADR 0031](../ADR/0031-limits-per-tenant.md).

### Rates

A tenant within its connections could still take all the bandwidth of an instance. `UploadBytesPerSecond` and `DownloadBytesPerSecond` bound it, each over all transfers of the tenant in that direction. See [ADR 0057](../ADR/0057-rates-of-a-tenant.md).

- Each direction has a token bucket that holds a second of the rate. Up to that much goes through at once after a pause, and the rate holds over any longer time.
- A read or a write past the rate waits. SFTP has no answer that says "later", and an error would end the transfer. The client is answered later, has fewer requests answered in a second, and so sends or asks for less: nothing piles up in the gateway.
- The bytes are counted where they pass between the client and the gateway. A rename, which copies on the storage service, is not counted.
- Requests wait in the order they came, over all connections of the tenant, so a tenant's transfers share its rate about evenly by request, not by connection or user.
- A wait ends when the connection does. A request that waits counts as activity for the idle timeout.
- How long a transfer was held up is in its event (`throttled`), in `OperationResult.Throttled` and in the metric `sssftp.operation.throttled`. Requests that waited at the same time count once.
- When the rates of a tenant change, the next login brings the new ones and they hold for the connections there are, at once.
- Per process, as the other limits: a tenant on several instances has its rate on each.
- With a rate far below what a client expects, its requests take long: a request of 32 KiB at 1 KiB a second is answered after half a minute. Rates of less than about a hundred kilobytes a second are not what this is for.

`OperationsPerSecond` is a third bucket, of operations: what an `Observer` is told of as an `Operation` ([observability.md](observability.md#the-observer)). See [ADR 0058](../ADR/0058-rate-of-operations-of-a-tenant.md).

- An open of a file or of a directory is one operation, and so is a stat, a removal, a rename, the making or removal of a directory. The reads and writes of an open file are not, nor the entries of a listing, nor a close: the rates of bytes are for the data.
- A change of attributes is not counted. It is accepted and ignored, and clients send one after every upload.
- An operation past the rate waits before anything is asked of the storage service, within its duration as the observer sees it, and its result says for how long.
- It bounds the calls to the storage service loosely. An operation is one call or a few, a listing one for every thousand entries, and an upload one for every part.

What keeps the buckets is not about tenants: a group of connections with a name. A limit for a user, or for anything else that connections can be grouped by, would be another group that a connection is in, and a transfer waits for every group of its connection.

## Limiting attempts

`Server.AuthLimiter` limits authentication attempts. It is an interface with two methods: `Allow`, asked before a new connection is served and before each password attempt, and `Record`, told the outcome.

What counts as a failure:

- each wrong password, and
- once, a connection that ends without a login after it offered a public key. A client may offer several keys before the right one, so refused keys are not counted one by one.

`MemoryAuthLimiter` is the implementation that ships with the library. It allows a remote address a number of failures within a time window and refuses the address while it has that many. A refused attempt is not a failure, and a success does not clear failures.

Its state belongs to one process. Behind a load balancer each instance counts on its own, and the server must see the client's address rather than the balancer's, which takes the PROXY protocol ([architecture.md](architecture.md#behind-a-load-balancer)). A deployment that needs one count for all instances implements `AuthLimiter` on a shared store. See [ADR 0018](../ADR/0018-authentication-rate-limit.md).

## Reference server

`cmd/sssftp` supports both methods:

- Public key: a static JSON file (`-users`) that lists users with their authorized keys, home directory, and S3 credentials. The library exposes this as `StaticAuthenticator`.
- Password: S3 access key login (`-access-key-login`, on by default) against the endpoint given with `-endpoint`.

It uses a `MemoryAuthLimiter` of 10 failures per minute per address (`-auth-max-failures`, `-auth-failure-window`).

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

`tenant` and `tenant_limits` are optional.

The static file holds secret access keys in plain text. It is for proof of concept and local use only.
