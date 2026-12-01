# 0019: Connection limits and what an idle connection is

- Status: Superseded by 0033 in the default of the idle timeout; the rest stands
- Date: 2026-12-01

## Context

Nothing bounded the number of connections, while one upload can use about 40 MiB (ADR 0014). A connection could also stay open forever without doing anything, or without ever logging in.

An idle timeout needs a definition of idle. Bytes on the wire are a poor one: SSH keepalives would keep every connection alive, and a client that opened a file for writing and stopped would hold its buffers forever. Time since the last request is a poor one too: the close of a large upload is one request that can take long while the multipart upload completes.

## Decision

Add to `Server`: a maximum number of connections in total, a maximum per user, an idle timeout, and a handshake timeout. The first three are off unless set; the handshake timeout defaults to two minutes.

A connection is idle when no SFTP request is being served and none has been for the timeout. Requests include every read and write of an open file. A request in progress is never idleness.

The total counts connections from the moment they are accepted, so connections that have not logged in count. The per-user limit can only apply after authentication, so a login past it authenticates and is then closed.

## Consequences

- With `MaxConnections` set, memory is bounded by what that many connections can use.
- A stalled upload is closed and aborted by the idle timeout instead of holding memory.
- A slow completion of a large upload is not cut off by the idle timeout.
- SSH keepalives do not keep a connection open. A mount left idle is disconnected and has to reconnect.
- Connections that never log in can fill `MaxConnections` until the handshake timeout frees them. The authentication rate limit (ADR 0018) refuses an address with too many failures before it takes a slot for long, but does not stop many addresses.
- A login past the per-user limit still costs an authentication.
- The limits are per process. Behind a load balancer each instance applies its own.
