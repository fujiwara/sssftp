# 0027: Timeouts of S3 calls

- Status: Accepted
- Date: 2026-12-01

## Context

Calls to S3 had no timeout of the gateway's own. A storage service that stopped answering held the SFTP request waiting for it, and since the requests of a session other than reads and writes are served one after the other, the whole session, for as long as the connection lived.

One deadline per call does not fit all calls. A head or a list is answered at once. An upload of a part or a download takes as long as the data is large and the client is fast. A CopyObject or a CompleteMultipartUpload is a small request that S3 can work on for minutes.

## Decision

Bound the calls that carry no object data and are answered at once with a deadline (`S3Timeout`, 30 seconds by default), all attempts included.

For everything else, detect a stall instead of bounding the call: fail when no byte has moved on the connection to S3 for some time (`S3StallTimeout`, 5 minutes by default), counted from the last byte in either direction. This is done in the connections of the HTTP client.

Make the number of attempts a setting (`S3MaxAttempts`), with the SDK's default.

## Consequences

- A storage service that stops answering is noticed within the timeouts, and the session goes on to its next request.
- A slow client is not cut off: as long as it sends or takes data, bytes move.
- A request that the storage service works on in silence for longer than the stall timeout fails, and is attempted again, which for the completion of an upload repeats the work. The timeout must be longer than the slowest such request. Amazon S3 sends whitespace while it works on these; other services may not.
- The gateway speaks HTTP/1.1 to S3, not HTTP/2: a connection must carry one request at a time for the time since its last byte to say anything about that request. Each concurrent call has a connection of its own.
- The stall timeout also closes a connection to S3 that sits unused for that long, which the HTTP client would do sooner by itself.
- An embedding program that sets its own HTTP client in `ConfigureS3` loses the stall timeout and has to provide for it.
- A download that stalls fails the client's read after the timeout. It is not resumed by the gateway.
