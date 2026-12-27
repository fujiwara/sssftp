# 0057: The bandwidth of a tenant is limited by making its transfers wait

- Status: Accepted
- Date: 2026-12-27

## Context

A tenant is limited in connections, uploads and open files ([ADR 0031](0031-limits-per-tenant.md)). Within them it transfers as fast as the instance and the storage service let it, and so can take the bandwidth of an instance from the others ([#112](https://github.com/fujiwara/sssftp/issues/112)).

SFTP has no answer that tells a client to come back later. A request can be answered, late or with an error, and an error ends the transfer.

## Decision

- `TenantLimits` gets `UploadBytesPerSecond` and `DownloadBytesPerSecond`, each over all transfers of the tenant in that direction on the process.
- Each is a token bucket that holds a second of its rate. A read or a write takes its bytes from it and waits for what is not there, in the order of arrival. More than the bucket holds can be taken, and is waited for the longer.
- The wait is in `ReadAt` and `WriteAt`, before the lock of the file, for the bytes that pass between the client and the gateway. It ends when the connection does.
- The rates of a tenant are those of the session that logged in last, and hold for all its connections at once.
- How long a transfer was held up is reported: `Event.Throttled`, `OperationResult.Throttled`, and `sssftp.transfer.throttled` in otelsftp. Requests of a file that wait at the same time count once.
- The buckets are kept by name for a group of connections, and a connection has a list of groups. Tenants are the one kind of group there is.

## Consequences

- A tenant can be given a share of the bandwidth of an instance, and with it of the calls to the storage service that its transfers make.
- A client sees a slow server, not a failure. It has a number of requests in flight, and what is answered late is not followed by more.
- What waits is held by the client or, for writes, is the few packets that the workers of a connection have taken. No buffer grows.
- A second of the rate can pass at once. Over any longer time the rate holds.
- The rates differ from the other limits of a tenant, which are judged with the values of the session that asks: a bucket has one rate. Sessions that logged in before a change get the new rate with the next login of the tenant, and not before.
- Per process, as ADR 0031: a tenant on several instances has its rate on each.
- A copy on the storage service, for a rename, is not counted: nothing of it passes the gateway.
- A session without a tenant has no rate. A service without tenants can name each user as its own tenant.
- A limit per user, or per connection, is another group in the list of a connection, with no change to the transfers. A transfer in two groups waits for one after the other, and is then a little below the lower rate.
- With a very low rate a single request takes long, and a client may give up on it. No lower bound is enforced.
- A download that waits leaves its stream from the storage service unread for that long. The stall timeout of five minutes is far above what a rate worth setting makes a request wait.
- Rejected: an error for a request past the rate. Clients fail the transfer.
- Rejected: slowing the connection down below SSH, by reading from or writing to the socket more slowly. It would hold up everything on the connection, listings and the answers to other files included, and could not tell uploads from downloads or count over connections without the same buckets.
- Rejected: limiting the calls to the storage service. It is the client's bytes that a tenant is sold, and the parts of an upload are sent after the client's writes were answered: the client would not be slowed down until the buffers were full.
- Rejected: the sum of the waits of all requests as the time reported. A client has dozens of requests in flight, and their waits overlap: a download that took two seconds reported fifteen.
- Rejected: `golang.org/x/time/rate`. It refuses a request for more than the bucket holds, and the bucket would have had to be made as large as the largest packet.
