# Upload

## Problem

S3 objects are written whole, or as numbered parts of a multipart upload. There is no write at an arbitrary offset.

SFTP writes carry an offset. Clients send a file as many small writes, several in flight at once, and the server may see them slightly out of order. Some clients also use offsets to resume or append.

## Approach

Uploads are streamed to S3 through memory. No local disk is used.

```
WriteAt(offset, data)
      |
      v
reorder buffer  -- holds chunks that are ahead of the contiguous position
      |
      v  contiguous bytes
part buffer (8 MiB)  -- full --> UploadPart (bounded concurrency)
      |
Close --> CompleteMultipartUpload
```

1. Each open-for-write file tracks the contiguous position: the number of bytes received with no gap from offset 0.
2. A write at the contiguous position is appended to the current part buffer. Chunks waiting in the reorder buffer that now connect are appended too.
3. A write ahead of the contiguous position is held in the reorder buffer.
4. When the part buffer reaches the part size it is uploaded with UploadPart, and a new part buffer starts.
5. Close uploads the last partial part and calls CompleteMultipartUpload.

A file that never fills one part is sent with a single PutObject on close, without a multipart upload. This includes empty files.

## Part size

The part size is 8 MiB. S3 allows 10,000 parts per upload, so the largest file is 80,000 MiB (about 78 GiB). A write beyond that fails.

## Memory bound and backpressure

Memory per open file is bounded by:

- the part buffers being filled or uploaded (part size × upload concurrency), and
- the reorder buffer limit.

When all upload slots are busy, `WriteAt` blocks until one frees up. The SFTP client then slows down through the normal SSH flow control.

Both limits are `Server` settings. The defaults are an upload concurrency of 2 and a reorder buffer of 16 MiB, which bounds one upload at about 40 MiB: the part being filled, two parts being uploaded, and the reorder buffer. See [ADR 0014](../ADR/0014-upload-buffer-defaults.md).

## Unsupported write patterns

These cannot be expressed as a streamed multipart upload. Each returns an error to the client and aborts the upload.

| Pattern | Detection |
|---|---|
| Out-of-order data beyond the reorder buffer limit | The reorder buffer would exceed its limit |
| Append or resume of an existing object | Open with the append flag, or data that never starts at offset 0 |
| Overwriting a range already received | A write that overlaps bytes below the contiguous position or a chunk in the reorder buffer |
| A gap left at close | The reorder buffer is not empty at close |

Opening a file for writing always replaces the whole object.

## Requests that follow a close

A client may rename, read or remove a file right after closing it. The close is what completes the upload, and it can take as long as S3 takes to complete a multipart upload.

Nothing special is needed for this. The SFTP library handles the requests of a session one after the other, reads and writes excepted, so whatever follows a close is not looked at until the close has returned. See [ADR 0024](../ADR/0024-no-waiting-for-a-closing-upload.md).

A rename or a removal of a file that the same connection still has open for writing is refused, as is a rename onto such a file. Without that, the outcome would depend on what was there before: for a new file a rename would fail and a removal would report success for a file that the close then stores; for a file that replaces another, both would act on the old object.

## Visibility and failure

- The object appears, or replaces the previous one, only when Close succeeds. Until then readers see the old state.
- The exception is stat on the connection that is writing the file: it reports the file with the size received so far, because clients such as sshfs stat a file right after creating it. See [ADR 0016](../ADR/0016-stat-of-a-file-being-written.md).
- If the connection drops, or any write or part upload fails, the multipart upload is aborted. No partial object is left.
- A dropped connection is told apart from a normal close by the SFTP library, which reports a transfer error to the open file before closing it.
- An abort can itself fail (for example when the gateway process is killed). Operators should set a lifecycle rule on the storage service that removes incomplete multipart uploads.
