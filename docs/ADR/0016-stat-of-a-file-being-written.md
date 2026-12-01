# 0016: Stat of a file being written

- Status: Accepted
- Date: 2026-12-01

## Context

An uploaded object exists in S3 only after its file is closed (see ADR 0007). Stat was answered from S3 alone, so a file that a client had just opened for writing was reported as missing.

sshfs stats a file right after creating it. With the answer "no such file", `cp` into an sshfs mount failed for every file. The client compatibility run found this.

## Decision

The gateway keeps track of the files being written on a connection. A stat of such a file, by path or by handle, on the same connection reports a regular file with the number of contiguous bytes received so far and the current time as its modification time.

## Consequences

- sshfs works, and so does any client that stats or fstats what it is writing.
- Only the writing connection sees the file. Other connections, directory listings, and S3 itself show the state before the upload until the file is closed, as before.
- If the upload fails, the file that stat reported never comes to exist.
