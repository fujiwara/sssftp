# 0042: One HTTP client to the storage service for all SFTP connections

- Status: Accepted
- Date: 2026-12-02

## Context

Every SFTP connection had an S3 client with an HTTP transport of its own, and so connections of its own to the storage service, which were closed when it ended ([ADR 0041](0041-close-storage-connections-with-the-sftp-connection.md)). A login therefore paid for a connection to the storage service, and with TLS for a handshake, twice: once to verify the access key, once for its first request. For users who log in, move one file and leave, that was a large part of the work.

Measured with a storage server behind TLS, 200 workers that each log in, upload a file of 64 KiB and leave, 5,000 times in all:

| | Files per second | Processor time of the gateway | Connections made to the storage service |
|---|---|---|---|
| a client per SFTP connection | 1,125 | 29.1 s | 10,000 |
| one HTTP client for all | 1,699 | 17.7 s | 107 |

Sharing has a limit, and it was measured too. A transport keeps a number of idle connections per host, 10 by the default of the SDK. When more requests run at once than that, the connections beyond it are closed after use and made again for the next request, all the time. With 500 SFTP connections moving small files, a shared client that kept 100 idle connections was a fifth slower than no sharing at all, with ten to seventeen times the connections made. With 50 SFTP connections and the default of 10 it was a third slower.

Several shared clients in place of one were tried, since one might be thought to limit what can pass through it. Eight performed like one in every case measured, up to 500 SFTP connections and 3,500 files a second: the limit is the number of idle connections kept, and several clients only multiply it.

With HTTP/2 that would be different. All requests to a host would then share one TCP connection, of all users: its loss would end them all, one lost packet would hold them all up, and all transfers would share one congestion window. Today a client that speaks HTTP/2 has one such connection per SFTP connection. Amazon S3 does not speak HTTP/2: asked on 2026-12-02, four of its endpoints chose HTTP/1.1 when offered both.

## Decision

- One HTTP client for the S3 clients of all SFTP connections of a `Server`, made when the first of them logs in. The S3 client of a connection is still its own, with the credentials of its user.
- It speaks HTTP/1.1 only, whether or not there is a stall timeout to need that. One request has one connection.
- It keeps every idle connection by default: `Server.S3MaxIdleConns` is zero. There are then never more than were in use at once, and each is closed when it has been idle for a minute and a half. A deployment can set a limit per host of the storage service.
- No limit on the connections in use to a host, where the SDK's default of 2,048 would make requests wait.
- The check of an access key at a password login shares connections as well, among such checks, in a client of the package, since it has no `Server`.
- An HTTP client that the embedding program sets in `ConfigureS3` takes the place of the shared one, as before.
- The shared client is handed to the SDK frozen. The SDK copies a client that can be built on when an S3 client is made with another defaults mode than the legacy one, and every copy would have connections of its own: sharing would stop without a sign.
- `Server.ConfigureS3Transport` changes the transport of the shared client before it is first used, for what an embedding program could so far do to the client inside `ConfigureS3`: trusting a private certificate authority, a proxy, a dialer. What the Server needs is set after it.
- The connections are no longer closed with the SFTP connection: they are not its own any more. This supersedes ADR 0041 in that.

## Consequences

- A gateway that serves short connections does about half again the work with about 40% less processor time, against a storage service with TLS. Long transfers are unchanged.
- The connections to the storage service are as many as the requests at their peak, not as many as the logins, and fall back to none a minute and a half after the last request.
- A connection to the storage service is used by one user's request and then by another's. It carries no credentials: every request is signed for itself. What users share is the transport, as they share the network.
- Each request still has a connection to itself, so one that is lost fails one request.
- A deployment that had turned the stall timeout off got HTTP/2 where the storage service offers it, and now gets HTTP/1.1. One that wants HTTP/2 sets its own HTTP client, and decides how many connections its users share.
- A limit on idle connections below the requests at once makes the gateway slower than it was before this change. That is why there is none by default, and what the documentation of the setting says.
- Nothing closes the idle connections when a `Server` is shut down. They are closed by the idle timeout, or with the process.
- Rejected: several shared clients, for the reason measured above. It would matter with HTTP/2, which is not spoken.
- Rejected: sharing only where HTTP/1.1 is spoken and a client per connection otherwise. Two ways to keep working, for a protocol the main storage services do not offer.
