# 0052: A download is of the object that was opened

- Status: Accepted
- Date: 2026-12-17

## Context

When a file is opened for reading, the gateway reads the size of the object with `HeadObject`. The data comes later, from one `GetObject` stream or several: another one for a client that reads out of order, and one in place of a stream that broke ([ADR 0050](0050-resume-a-broken-download-stream.md)). They were asked for without a condition.

An object that was replaced between the head and a stream, or between two streams, gave the client bytes of two objects, cut or padded to the size of the first, and no error ([#98](https://github.com/fujiwara/sssftp/issues/98)). The copy in parts of a rename guards against the same with `CopySourceIfMatch`.

## Decision

Every `GetObject` of a download carries `If-Match` with the ETag that the head returned. When the storage service answers that the condition does not hold, the read fails, and the client is told that the file was replaced while it was read.

## Consequences

- A download is of one object, or fails.
- A client that reads a file while it is replaced gets an error where it got a mixture. It has to open the file again. A download that is in the middle of one stream when the object is replaced is not affected: the storage service goes on sending the object the stream was opened for.
- It is a header on a request that was made anyway.
- It depends on the storage service honouring `If-Match` on a ranged GET. AWS S3, versitygw and s3rp do: tried on 2026-12-17. One that ignores the header behaves as before.
- An object replaced by one with the same ETag, which for an object that was not uploaded in parts means the same content, passes. That is the same file.
- Rejected: a switch to turn it off, for a storage service that refuses the header. None is known, and a deployment that needs one can say so.
- Rejected: comparing the ETag of each `GetObject` answer with that of the head, in the gateway. The storage service has then sent the start of the wrong object already, and the check is the same as the one it can do itself.
