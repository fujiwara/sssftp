# 0006: Filesystem operations without an S3 equivalent

- Status: Accepted
- Date: 2026-12-01

## Context

SFTP assumes a filesystem. S3 has no directories, no rename, and no POSIX attributes. Each such operation must be emulated or refused.

## Decision

| Operation | Behavior |
|---|---|
| mkdir, rmdir | Supported with a zero-byte marker object whose key ends with `/`. rmdir requires an empty directory |
| Rename of a file | Supported with CopyObject followed by DeleteObject |
| Rename of a directory | Refused with an error |
| setstat | Accepted and ignored |
| Symlink, readlink, hard link | Refused with an error |
| Bucket creation and deletion through mkdir and rmdir | Refused with an error |

## Consequences

- Marker objects follow the convention of the AWS console and AWS Transfer Family, so directories created on either side look the same.
- File rename is needed in practice because many clients upload to a temporary name and rename. It is not atomic.
- Directory rename is refused because it costs time proportional to the number of objects and leaves a half-moved tree on failure.
- Ignoring setstat keeps clients that set permissions or times after upload from reporting failure. The requested attributes are silently not applied.
