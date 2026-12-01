# 0011: A file opened for reading and writing is write-only

- Status: Accepted
- Date: 2026-12-01

## Context

An upload is streamed to S3 and the object does not exist until the file is closed (see ADR 0007), so an open file cannot be both read and written.

The first design refused such opens. During implementation it turned out that common clients open files this way just to upload: `Create` of the `github.com/pkg/sftp` client uses read-write, create, truncate.

## Decision

Accept an open for both reading and writing and treat it as an open for writing. A read on that handle fails.

## Consequences

- Uploads from clients that open read-write work.
- A client that really reads back what it is writing gets an error on the read rather than on the open.
