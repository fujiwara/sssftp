# 0033: An idle timeout by default

- Status: Accepted
- Date: 2026-12-01

## Context

ADR 0019 added the idle timeout as a setting that is off unless set. A connection that does nothing costs 130 to 200 KiB, and one that holds files open without moving anything costs their buffers, up to 24 MiB for each file opened for writing. Without a timeout it costs that for as long as the client likes. The limit on open files (ADR 0030) bounds how much one connection holds, not for how long.

An embedding program that does not think of the setting has no timeout. AWS Transfer Family, which sssftp is compared with, closes idle connections after 1800 seconds.

## Decision

`Server.IdleTimeout` of zero means `DefaultIdleTimeout`, 30 minutes. A negative value turns the timeout off.

The reference server keeps its default of ten minutes, and its `-idle-timeout 0` still turns the timeout off.

This supersedes ADR 0019 in one point, the default of the idle timeout. The rest of ADR 0019 stands: the limits on connections, the handshake timeout, and what idle means.

## Consequences

- A server that sets nothing no longer keeps abandoned connections, with their uploads, for ever.
- A program that embedded the library with the zero value now closes connections after 30 minutes without a request. One that wants none has to say so with a negative value.
- 30 minutes is the value of AWS, so clients set up for Transfer Family, with their keepalive and reconnect settings, meet the same.
- Interactive users who leave a session open are disconnected, and have to connect again.
