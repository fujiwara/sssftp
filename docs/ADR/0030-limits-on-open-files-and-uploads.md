# 0030: Limits on open files per connection and on uploads per server

- Status: Accepted
- Date: 2026-12-01

## Context

The memory of the gateway is in its open files: up to about 24 MiB for a file opened for writing, held without anything having to reach S3, and up to 9 MiB for one opened for reading (ADR 0007, ADR 0029). A file holds it for as long as it is open.

Nothing limited how many files a connection had open. A connection could have 10 sessions (ADR 0023) and each session any number of files, since the SFTP library sets no limit. One authenticated connection could therefore ask for tens of gigabytes: a thousand files opened for writing, a little written to each. The limit on connections did not help, the idle timeout is avoided by a byte now and then, and in a multi-tenant service the user doing it takes the instance from all the others.

The load test also showed that the number of connections says little about memory: a connection that does nothing costs 0.2 MiB, an upload up to 65 MiB.

## Decision

Limit the files and directories a connection may have open at once, over all its sessions (`MaxOpenFiles`). The default is 32, which is on unless the embedding program turns it off.

Limit the uploads in progress at once on the whole server (`MaxUploads`), as a setting without a default.

Refuse an open past either limit with an SFTP failure that says which. Count before S3 is asked anything, so that refused opens cost nothing there. Log each refusal at warning level.

Rejected: a budget in bytes for the buffers of all uploads. It would say what an operator means, but what to do when it is reached in the middle of a transfer has no good answer: a write cannot wait for memory another client holds, and failing an upload that was allowed to start is worse than refusing one.

## Consequences

- One connection is bounded: with the defaults, to about 0.8 GiB of buffers for 32 uploads that are held without being sent on, about 1.3 GiB if all have parts on their way to S3, and about 2 GiB of resident memory by what an upload cost in the load test. Settings that enlarge the buffers of an upload raise it in proportion.
- An instance with `MaxUploads` set has a memory an operator can calculate.
- A client that opens more than 32 files at once on one connection fails for the ones past the limit. None of the clients tested does with its defaults; a parallel transfer setting above 32, or an application that keeps many files open on an sshfs mount, would.
- With `MaxUploads` reached, a legitimate upload is refused. The client sees a failure when it opens the file and has to try again; nothing queues.
- One connection can use all the uploads of a server, up to its 32 files. `MaxUploads` protects the instance, not the fairness between users.
- The limits are per process, like the others.
