# 0005: Path-style namespace compatible with AWS Transfer Family

- Status: Accepted
- Date: 2026-12-01

## Context

The SFTP path namespace must map onto buckets and keys. AWS Transfer Family offers two home directory types: PATH, where clients see `/<bucket>/<key>` as is, and LOGICAL, where entry paths are mapped to target bucket paths to build a chroot or virtual directories. Matching a widely used service keeps client behavior unsurprising.

## Decision

Implement the PATH type: `/` lists buckets, `/<bucket>/<key>` addresses objects, and the session starts in a per-user home directory returned by authentication.

Keep path resolution as its own layer so that LOGICAL-style mappings can be added later by extending `Session`, without changing the SFTP handlers or the S3 backend.

## Consequences

- One connection can work with several buckets.
- Users are not confined to their home directory. Confinement comes from their S3 credentials (see ADR 0002).
- Users whose credentials cannot list buckets get an error when listing `/`, but can still use paths below a bucket.
- Chroot is not available until LOGICAL mappings are implemented.
