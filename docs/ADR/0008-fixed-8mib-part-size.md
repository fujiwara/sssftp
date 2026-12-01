# 0008: Fixed 8 MiB part size

- Status: Superseded by [0026](0026-part-size-decided-by-the-embedding-program.md)
- Date: 2026-12-01

## Context

A multipart upload has at most 10,000 parts. The file size is unknown when an SFTP upload starts, so the part size cannot be derived from it. The part size also determines memory use per upload (see ADR 0007).

## Decision

The part size is fixed at 8 MiB.

## Consequences

- The largest uploadable file is 80,000 MiB (about 78 GiB). Larger uploads fail.
- Memory per upload is easy to reason about.
- Rejected for now: growing the part size as the upload proceeds. It lifts the size limit but makes memory use depend on file size. It can be introduced later without changing any interface.
