# Observability

What a deployment can see of the gateway, and where it comes from.

| Signal | Source | For |
|---|---|---|
| Logs | `Server.Logger` (`slog`) | Diagnosis. With debug level, every SFTP request |
| Events | `Server.EventHook` | Audit: a record of each login, failed or refused login, and file operation, once it is done |
| Metrics and traces | `Server.Observer` | Monitoring: how much, how long, how often it fails |

Events carry the tenant of the user, when the session names one.

A `login`, and a `login_refused`, says which client it was and which host key it was shown: the version string of the client and the host key algorithm of the handshake. A server that has two host keys, while one replaces the other, sees there who still uses the old one.

What failed is an event too, since an audit wants the attempts:

- `login_failed` is a wrong password, each time, or a connection that offered public keys and ended without a login, once: a client offers several keys before the right one, and that is not several failures.
- `login_refused` is a login that authenticated and was closed for the limit on the connections of its user or tenant.
- A `read` or `write` has an error when the file could not be opened, when a limit refused the open, and when the transfer failed.
- The error of an operation that failed for a call to the storage service is the one the client was answered with, followed by what the storage service or the connection to it said. The client is told the first part only. See [ADR 0048](../ADR/0048-short-errors-for-clients.md).

A listing and a stat have no event. They are many, a client makes them without the user asking, and they change nothing; the observer is told of them. A connection that is closed before it authenticates has none either: there is no user to record. See [ADR 0035](../ADR/0035-events-of-failures.md).

Besides logins and file operations there is one event that reports a condition: `home_unavailable`, emitted after a login whose home directory is not there ([filesystem.md](filesystem.md#a-home-directory-that-is-not-there)).

Events and the observer overlap on purpose. An event is a record for people and audit systems, emitted when something is done. The observer sees both ends of everything, which is what a count of operations in progress, a duration, or a span needs, and it gives each operation the context its S3 calls are made with.

## The observer

`Observer` is an interface of the core package, without a dependency on any telemetry library:

- `ConnectionOpened` is called for each accepted connection, and the function it returns when the connection has ended.
- `Login` is called with each outcome of authentication, counted as for the authentication limit ([authentication.md](authentication.md#limiting-attempts)).
- `OperationStarted` is called when an SFTP operation begins. It returns the context for the operation and the function to call with its result.

An operation on an open file or directory lasts from the open to the close of the handle. A read or a write is therefore one operation for the whole transfer, with the number of bytes in its result.

| Operation | Lasts |
|---|---|
| `read`, `write`, `list` | from the open of the file or directory to its close |
| `stat`, `remove`, `mkdir`, `rmdir`, `rename`, `setstat` | one request |

Path lookups (`realpath`) and requests the gateway does not support are not operations.

## OpenTelemetry

The `otelsftp` package implements `Observer` with OpenTelemetry. It is a package of its own so that a program that does not import it does not link OpenTelemetry. See [ADR 0022](../ADR/0022-observer-and-opentelemetry-package.md).

```go
obs, err := otelsftp.NewObserver() // the global providers, or WithTracerProvider and WithMeterProvider
srv := &sssftp.Server{
    Observer:    obs,
    ConfigureS3: obs.ConfigureS3, // S3 calls as child spans
}
```

The reference server does this with `-otel`. It exports over OTLP/HTTP, and where to is configured by the standard environment variables, such as `OTEL_EXPORTER_OTLP_ENDPOINT` and `OTEL_SERVICE_NAME`.

### Metrics

| Metric | Kind | Unit | Attributes | Meaning |
|---|---|---|---|---|
| `sssftp.connections` | up-down counter | `{connection}` | | Connections that are open, those that have not logged in yet included |
| `sssftp.logins` | counter | `{login}` | `sssftp.auth.method`, `sssftp.outcome` | Outcomes of authentication |
| `sssftp.operations` | counter | `{operation}` | `sssftp.operation`, `sssftp.outcome` | Operations that have ended |
| `sssftp.operations.active` | up-down counter | `{operation}` | `sssftp.operation` | Operations in progress. For `read` and `write`, the open transfers |
| `sssftp.operation.duration` | histogram | `s` | `sssftp.operation`, `sssftp.outcome` | Duration of operations |
| `sssftp.transfer.bytes` | counter | `By` | `sssftp.direction` | Bytes read from or written to files |
| `sssftp.read.streams` | counter | `{stream}` | | Streams that reads of files took from the storage service: GetObject calls |
| `sssftp.operation.throttled` | counter | `s` | `sssftp.operation` | Time that operations waited for the rates of their tenants |

Attribute values:

| Attribute | Values |
|---|---|
| `sssftp.auth.method` | `password`, `publickey` |
| `sssftp.outcome` of a login | `success`, `failure` |
| `sssftp.operation` | the operations above |
| `sssftp.outcome` of an operation | `ok`, `not_found`, `permission_denied`, `unsupported`, `connection_lost`, `limit_exceeded`, `error` |
| `sssftp.direction` | `read`, `write` |

Things to know when reading them:

- `sssftp.logins` with `failure` counts each wrong password, and once a connection that ends without a login after it offered a public key. It is not the number of connections that failed to log in.
- `sssftp.transfer.bytes` is counted when a file is closed, not while it is transferred. A large transfer shows as one step at its end.
- `sssftp.read.streams` is counted when a file is closed too. A file read from start to end takes one stream, or two with a client that needs the larger window, so against `sssftp.operations` of `read` it should stay between one and two. Well above that means clients that seek, or that send their requests further out of order than the server keeps data for ([filesystem.md](filesystem.md#reads)): every such request is a GetObject of its own.
- `sssftp.operation.throttled` is counted when an operation ends: for a read or a write when the file is closed, with the time the rate of bytes held the transfer up, and for every operation with what it waited for the rate of operations ([authentication.md](authentication.md#rates)). Against `sssftp.operation.duration` it says how much of the time was the rates of the tenants and not the clients, the network or the storage service. The events of the transfers, which have `throttled` and the tenant, say whose.
- `not_found` is a normal outcome of `stat`: clients ask whether a path exists before they create it.
- `connection_lost` on a `write` is an upload that was aborted because the connection ended.
- `limit_exceeded` is an open that was refused because the connection, the tenant or the server had as many files open or uploads in progress as it may. A steady rate of it means a limit is too low for the load, or someone is testing it.
- No metric has the user, the tenant or the path as an attribute: each would multiply the number of series by something the gateway does not bound. The tenant is on the spans and in the events.

### Traces

Each operation is a span named `sftp.<operation>`, of kind server, with the attributes `sssftp.operation`, `sssftp.user`, `sssftp.path`, `sssftp.outcome`, and where they apply `sssftp.tenant`, `sssftp.target` (rename), `sssftp.bytes` (read, write), `sssftp.streams` (read) and `sssftp.throttled` (an operation that a rate held up, in seconds).

With `ConfigureS3` set, each S3 call made for an operation is a child span, from the AWS SDK's own instrumentation: the parts of a multipart upload under the `sftp.write` span, the ranged reads under `sftp.read`.

A span is marked as an error for every outcome but `ok` and `not_found`.

A span of a transfer is as long as the file is open, which for a mount or an idle client can be very long.

Spans carry the user name and the path. Whoever can read the traces can read both.

Connections and logins are not spans. There is no trace that spans a whole connection.

## What is not there

- Metrics of the S3 calls themselves (counts, durations, retries). The SDK can report them through `s3.Options.MeterProvider`, which `ConfigureS3` can set.
- Memory used by transfers. The process metrics of the Go runtime are the closest.
- A health check endpoint.
