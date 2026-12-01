# 0007: Streaming upload with in-memory reordering

- Status: Accepted
- Date: 2026-12-01

## Context

SFTP writes carry offsets and can arrive slightly out of order, because clients keep several writes in flight. S3 accepts only whole objects or sequential parts. Three approaches were considered:

1. Accept strictly sequential writes only and stream them.
2. Buffer the whole file on local disk and upload on close.
3. Reorder in memory within a bounded window and stream.

## Decision

Use the third approach. Writes ahead of the contiguous position wait in a bounded in-memory buffer. Contiguous data is assembled into parts and sent as a multipart upload. Backpressure blocks writes when the upload slots are full.

Everything that does not fit is an error that aborts the upload:

- out-of-order data beyond the buffer limit
- append to or resume of an existing object
- overwriting a range already received
- a gap left at close

## Consequences

- No local disk, so the gateway stays stateless and close does not stall on a large upload.
- Memory use per open file is bounded and predictable.
- Clients that write in parallel work, unlike with the strictly sequential approach.
- Resume and append do not work. Users must upload the file again.
- Rejected: supporting append with UploadPartCopy. It depends on backend support and adds a second code path for a case that can be retried.
