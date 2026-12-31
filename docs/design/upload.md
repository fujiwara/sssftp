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

The buffer of the first part starts at 64 KiB and doubles as it fills, up to the part size. Most files are smaller than a part, and one that is should hold memory for what it contains, not for a part. A file that fills the first part has shown that it is large: its other parts are allocated at their size at once. See [ADR 0032](../ADR/0032-first-part-buffer-grows.md).

## Part size

Every part has 8 MiB by default. S3 allows 10,000 parts per upload, so the largest file is then 80,000 MiB (about 78 GiB). A write beyond the last part fails.

The embedding program can decide the size of each part with `Server.PartSize`, a function from the part number to a size. The size of a file is not known when its upload starts, so the way to allow larger files without making every upload expensive is to grow the parts as an upload goes on:

```go
// 8 MiB for the first 1,000 parts of a file (about 7.8 GiB), 64 MiB for
// the next 4,000 (250 GiB), 512 MiB after that: files of up to about
// 2.7 TiB.
srv.PartSize, err = sssftp.SteppedPartSize(8<<20,
    sssftp.PartSizeStep{FromPart: 1001, Size: 64 << 20},
    sssftp.PartSizeStep{FromPart: 5001, Size: 512 << 20},
)
```

`MaxUploadSize` tells the largest file a `PartSizer` allows.

Sizes must be within what S3 accepts for a part, from 5 MiB to 5 GiB. `SteppedPartSize` refuses others when it is called, and an upload fails at the part for which a `PartSizer` returns one.

The price of larger parts is memory, since parts are held in memory while they are filled and uploaded (below). With the example above an upload uses about 40 MiB until the file passes 7.8 GiB, about 200 MiB until it passes 258 GiB, and about 1.5 GiB after that. See [ADR 0026](../ADR/0026-part-size-decided-by-the-embedding-program.md).

## Memory bound and backpressure

Memory per open file is bounded by:

- the part buffers being filled or uploaded (part size × (upload concurrency + 1)), and
- the reorder buffer limit.

When all upload slots are busy, `WriteAt` blocks until one frees up. The SFTP client then slows down through the normal SSH flow control.

This bounds the buffers of an upload, not the memory of the process: measured, an upload costs 20 to 65 MiB of resident memory with the defaults, the more the larger and faster it is. See [load-test.md](../load-test.md).

### Parts in files

With `Server.UploadSpoolDir` set, the parts are kept in files in that directory in place of memory, and an upload costs 6 to 15 MiB of resident memory where it cost 20 to 55, for 20 to 40% more processor time and, with many uploads at once, about a fifth less throughput ([load-test.md](../load-test.md#upload-parts-in-files)). It is off by default: the gateway then needs no disk, as before. See [ADR 0054](../ADR/0054-upload-parts-in-encrypted-files.md).

- The first megabyte of a file stays in memory. Most files are smaller than that, and are sent as before. A file that grows past it is moved to a file, and the parts after the first are files from their first byte.
- A part is read from its file when it is sent, again from the start for another attempt.
- The file is encrypted and authenticated: AES-256-GCM over chunks of 64 KiB, with a key that is made for the part and exists only in memory. A gateway serves several tenants, and their data is not to lie readable on its disk. Each chunk is sealed with its number, and the length of the part is kept in memory, so that a file whose chunks were changed, exchanged or cut off fails the upload when the part is read.
- The file has no name once it is made, where the system allows that, and so it is gone when the process ends, however it ends. Nothing is to be cleaned up at the start.
- Data that arrived out of order waits in memory as before.
- The directory needs room for the parts of all uploads at once: part size × (upload concurrency + 1) for each. A part that cannot be written fails its upload.
- `Serve` makes the directory if it is not there, with mode 0700. With one that is there and that others than its owner can use, `Serve` fails. See [ADR 0055](../ADR/0055-directory-of-upload-parts.md).
- The directory should be on a disk. On a file system that is kept in memory, the parts cost the memory they were to save. What is written also goes through the page cache of the system, which is memory the system can take back, and not the process's.

Both limits are `Server` settings. The defaults are an upload concurrency of 2 and a reorder buffer of 16 MiB, which with parts of 8 MiB bounds one upload at about 40 MiB: the part being filled, two parts being uploaded, and the reorder buffer. See [ADR 0014](../ADR/0014-upload-buffer-defaults.md).

## Unsupported write patterns

These cannot be expressed as a streamed multipart upload. Each returns an error to the client and aborts the upload.

| Pattern | Detection |
|---|---|
| Out-of-order data beyond the reorder buffer limit | The reorder buffer would exceed its limit |
| Append or resume of an existing object | Open with the append flag, or data that never starts at offset 0 |
| Overwriting a range already received | A write that overlaps bytes below the contiguous position or a chunk in the reorder buffer |
| A gap left at close | The reorder buffer is not empty at close |

Opening a file for writing always replaces the whole object.

## The spec

What the uploader does with each write, each answer of the storage service, a lost connection and the close is also written down as a spec, `spec/upload.qnt`, with the rules that hold whatever the order of these events. A model checker visits every state of it, and a test replays its runs in the uploader, so a change of the uploader is a change of the spec as well. See [testing.md](testing.md#spec-of-the-upload) and [ADR 0059](../ADR/0059-spec-of-the-upload.md).

## Requests that follow a close

A client may rename, read or remove a file right after closing it. The close is what completes the upload, and it can take as long as S3 takes to complete a multipart upload.

Nothing special is needed for this. The SFTP library handles the requests of a session one after the other, reads and writes excepted, so whatever follows a close is not looked at until the close has returned. See [ADR 0024](../ADR/0024-no-waiting-for-a-closing-upload.md).

A rename or a removal of a file that the same connection still has open for writing is refused, as is a rename onto such a file. Without that, the outcome would depend on what was there before: for a new file a rename would fail and a removal would report success for a file that the close then stores; for a file that replaces another, both would act on the old object.

## Visibility and failure

- The object appears, or replaces the previous one, only when Close succeeds. Until then readers see the old state.
- The exception is stat on the connection that is writing the file: it reports the file with the size received so far, because clients such as sshfs stat a file right after creating it. See [ADR 0016](../ADR/0016-stat-of-a-file-being-written.md).
- If the connection drops, or any write or part upload fails, the multipart upload is aborted. No partial object is left.
- A completion that the storage service answers with `NoSuchUpload` is not taken for a failure at once. That is also the answer to a completion it has carried out before, when the first answer was lost and the SDK asked again; AWS S3 repeats its answer, others do not. The gateway then looks at the object: with the size that was uploaded and the ETag that these parts make, the upload is stored. See [ADR 0046](../ADR/0046-completion-answered-nosuchupload.md).
- A dropped connection is told apart from a normal close by the SFTP library, which reports a transfer error to the open file before closing it.
- An abort can itself fail (for example when the gateway process is killed). Operators should set a lifecycle rule on the storage service that removes incomplete multipart uploads.
- A multipart upload can also be left by an upload that went well: when the answer to `CreateMultipartUpload` is lost, the SDK asks again and the storage service starts a second upload. The first has no parts, and the gateway does not know its ID. It is left to the same lifecycle rule. See [ADR 0047](../ADR/0047-upload-left-by-a-lost-answer.md).
