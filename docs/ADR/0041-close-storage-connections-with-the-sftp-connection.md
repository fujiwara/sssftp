# 0041: Connections to the storage service are closed with the SFTP connection

- Status: Superseded by 0042: the connections are shared by all SFTP connections, and no longer closed with one
- Date: 2026-12-02

## Context

Every SFTP connection gets an S3 client of its own, built from the credentials of its user, and that client has an HTTP transport of its own. A transport keeps connections for the next request. When the SFTP connection ended, nothing closed them: they stayed until the transport's idle timeout, 90 seconds, each with a file descriptor and two goroutines in the gateway, and a connection on the storage service.

The chaos run found it, as goroutines in a server that had no client any more ([ADR 0040](0040-scenario-tests-for-concurrent-logic.md)). Measured with a storage server that keeps connections alive, 2,000 SFTP connections that each logged in, uploaded one small file and left, within a second and a half, left 4,000 connections to the storage service open for a minute and a half. A gateway that serves a few hundred short connections a second, as scripts and scheduled jobs make them, would hold tens of thousands of descriptors that way, more than a process usually may, and then can neither accept a client nor reach the storage service.

It did not show with versitygw, which closes its connections itself, and so not in the load test.

## Decision

- The gateway knows the connections that the S3 client of an SFTP connection has open, and closes them when the SFTP connection has ended: after its sessions have ended, and with them every call they made, the abort of an upload that was cut off included.
- The same for the client that verifies an access key at a password login: its connections are closed when the check is done.
- A client that is done with opens no more connections: a call on it fails.
- An HTTP client that the embedding program sets with `ConfigureS3` is left alone. Its connections are that program's to manage.

## Consequences

- After 2,000 such connections, none to the storage service is left a second later, where 4,000 were.
- Each SFTP connection still opens its own connections to the storage service, and pays the TCP and TLS handshake for them. A login is not made cheaper by this.
- Not done: one transport for all SFTP connections, so that connections to the storage service are reused across them. It would save that handshake and bound the idle connections of the whole server. It also shares connections between tenants, which carry no credentials but have so far not been shared, and it changes how the stall timeout and `ConfigureS3` apply. It is a decision of its own, to be made with measurements.
- Rejected: a shorter idle timeout on the transport. It would shorten the time, not end it with the connection, and would close connections that a connection in use is about to need again.
- A deployment that sets its own HTTP client, to share one for example, is not affected by the fault or by the fix, as long as its client is not made per connection.
