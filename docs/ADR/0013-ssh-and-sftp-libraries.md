# 0013: SSH and SFTP libraries

- Status: Accepted
- Date: 2026-12-01

## Context

sssftp needs an SSH server and an SFTP protocol implementation whose file operations can be backed by S3 instead of a local filesystem.

## Decision

Use `golang.org/x/crypto/ssh` for SSH and the request server of `github.com/pkg/sftp` for SFTP. Use `github.com/aws/aws-sdk-go-v2` for S3.

## Consequences

- The request server calls handler interfaces for read, write, list, and commands, which map directly onto S3 calls.
- It processes requests of one connection concurrently, so writes and reads of one file reach the handlers out of order. The upload and read paths are designed around that (see ADR 0007).
- It reports a transfer error to an open file when the connection drops, which is how interrupted uploads are detected and aborted.
- It speaks SFTP protocol version 3 only.
