# 0012: Rename onto an existing file

- Status: Accepted
- Date: 2026-12-01

## Context

SFTP has two renames. The plain rename of protocol version 3 fails when the destination exists. The `posix-rename@openssh.com` extension replaces the destination, like `rename(2)`. S3 CopyObject always replaces the destination.

## Decision

Follow the protocol: plain rename fails when the destination exists, posix-rename overwrites it. Both fail when the destination is a directory.

## Consequences

- Clients get the semantics they asked for. OpenSSH uses posix-rename when the server offers it.
- The existence check and the copy are separate S3 calls, so a plain rename can still overwrite a destination created in between.
- Plain rename costs extra S3 requests for the check.
