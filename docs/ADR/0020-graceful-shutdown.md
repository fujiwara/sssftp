# 0020: Graceful shutdown waits for open files, not for connections

- Status: Accepted
- Date: 2026-12-01

## Context

Stopping the server closed every connection at once. An upload in progress was aborted, and since the object does not exist until the file is closed (ADR 0007), all of it was lost. A deployment restarts instances regularly.

SFTP connections have no natural end: a client can stay connected for hours. Waiting for connections to close would mean waiting for the timeout every time.

## Decision

Add `Server.Shutdown(ctx)`. It stops accepting connections, closes at once every connection that has no file or directory open, and closes each of the others once its open handles are closed. When `ctx` is done it closes what is left.

The unit of waiting is the open handle: an upload, a download, or a directory listing in progress. A connection that is waited for cannot open another handle.

The connection is closed a moment after the last handle was closed and after the last write that follows, so that the reply to the close reaches the client.

Canceling the context of `Serve` still closes everything at once.

## Consequences

- A restart does not lose uploads that complete within the timeout.
- A restart is quick when no transfer is in progress, however many clients are connected.
- A client in the middle of a batch is disconnected between two files, not during one, and has to reconnect. Clients that do not reconnect fail the rest of the batch.
- A request without an open handle, such as a rename or the stat of a path, can be cut off when the shutdown begins.
- The moment between the last close and the connection's end is a fixed delay, because the SFTP library gives no signal when a reply has been written. A client slower than that to receive the reply could still miss it.
- An upload that does not finish within the timeout is aborted, as before.
- After the timeout, the process can take longer to end than the timeout says: aborting an interrupted multipart upload is worth waiting for, since its parts would otherwise stay in S3, and is given up to 30 seconds per upload when the storage service does not answer.
