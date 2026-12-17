# 0050: A download stream that breaks is opened again

- Status: Accepted
- Date: 2026-12-17

## Context

A download reads one `GetObject` stream for as long as the client reads in order. The SDK attempts the call again until it has an answer, but the body is read after the call has returned: a connection to the storage service that is lost in the middle of it is nobody's to retry. The read that needed the next bytes failed, and the SFTP client gave up the download, however far it had got ([#97](https://github.com/fujiwara/sssftp/issues/97)).

## Decision

When the stream breaks, the reader opens a new one at the offset the old one had reached and reads on. The buffer stays as it is: to the reads it is one stream.

One read opens at most two new streams. It does not open one

- when the connection of the client has ended, or
- when the stream was ended by the stall timeout: the client has then waited for `S3StallTimeout` already, and another stream could make it wait as long again.

## Consequences

- A download survives the loss of the connection it reads from, at the price of a `GetObject` for each loss.
- A storage service whose streams break again and again is read as long as each stream gives more than one request of the client asks for. If not, the read fails after three streams, as before after one.
- Each new stream counts in the streams that the observer is told of.
- The new stream is of the object as it is then. A download that mixes two versions of an object was possible before, when the client reads out of order, and is possible here: [#98](https://github.com/fujiwara/sssftp/issues/98).
- Nothing changes for a stream that does not break: the new code runs after a read of the stream has failed.
- Rejected: a number of retries per download instead of per read. A download of hours over a connection that is cut every few minutes would use it up, while it makes progress all the time.
