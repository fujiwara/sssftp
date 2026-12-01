# 0035: Events for what failed, and none for listings

- Status: Accepted
- Date: 2026-12-01

## Context

Events are the audit record (`Server.EventHook`). They covered what succeeded: a login, and each read, write, remove, mkdir, rmdir and rename, with the error of all but the read. They did not cover a failed login, a login that a limit closed, or a file that could not be opened, and the event of a read had no error, so a download that failed read like one that succeeded. An audit asks first for exactly these: who tried and was refused.

The failures were in the log, as text, and told to the observer, as counts.

## Decision

- Add `login_failed`: emitted for each wrong password, and once for a connection that offered public keys and ended without a login. This is how the authentication limit counts failures (ADR 0018), for the same reason: a client offers several keys before the right one. The error is `ErrAuthFailed` and nothing more specific.
- Add `login_refused`: a login that authenticated and was closed for the limit on the connections of the user or of the tenant. The error names the limit and wraps `ErrLimitExceeded`.
- Login events carry the method, `publickey` or `password`.
- A file that could not be opened emits the `read` or `write` event it would have ended with, with the error and no bytes. That includes an open a limit refused.
- The `read` event carries the error of the transfer.
- No events for listings and stats, and none for connections that end before authentication.
- The log lines that said the same as the new events are now at debug level, so that the default hook, which writes events to the log, does not say everything twice.

## Consequences

- An audit can be made from the events alone: logins, failed and refused logins, and every attempt on a file with its outcome.
- A program that counted `read` or `write` events as transfers now also gets the ones that failed to open, and has to look at `Err`.
- A deployment that sets its own `EventHook` and read refused logins from the log at warning level no longer finds them there: they are events.
- Clients probe. An SFTP client that opens a file to see whether it exists makes a `read` event with an error each time, and an attacker who tries passwords makes one event per try. The volume of events is no longer bounded by what succeeds; the authentication limit bounds the second.
- Listings and stats stay out because of volume: a client stats every file of a directory it shows, and sshfs does so continuously. Who looked at which names cannot be told from the events. A deployment that needs it has the observer, which is told of every operation with its path.
- A connection refused before it logs in (the limit on connections, the authentication limit, a failed handshake) is only logged.
