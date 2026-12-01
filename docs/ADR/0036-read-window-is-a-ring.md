# 0036: The read window is a ring of 4 MiB

- Status: Superseded by 0037 in the size the window starts with; the ring and the size it can reach stand
- Date: 2026-12-02

## Context

A file opened for reading held a buffer of 9 MiB: a window of 4 MiB behind the stream, which was let grow to 8 MiB before the older half was dropped by moving the rest to the front, and room for the request (ADR 0029). In the load test a download cost about 20 MiB of resident memory, and with a hundred downloads at once the gateway took 1.8 GiB.

The question was whether a download could be streamed with no buffer, or with a much smaller one. The window exists because requests do not arrive in order, so how far out of order they arrive was measured, as the distance between a request and the newest byte the stream had reached, for a file of 300 MiB:

| Client | Furthest behind the stream |
|---|---|
| OpenSSH sftp and scp, curl | 0.4 MiB |
| lftp | 0.5 MiB |
| rclone | 2 MiB |
| paramiko | 3 MiB |
| OpenSSH sftp asked for requests of 256 KiB (`-B 262144`) | 3.8 MiB |

Two things were learned.

- The disorder is the client's, not the server's. pkg/sftp serves reads with 8 workers, which accounts for the 0.4 MiB of OpenSSH, a client that sends its requests in order. The rest is clients that send many requests at once from several threads (rclone, 64 of them), that fetch ahead (paramiko), or that ask again for what a short answer left out (OpenSSH with large requests). Giving the gateway one or two processors instead of sixteen did not change it.
- A window that is too small does not degrade gently. A request before the window starts a new stream, the requests that were sent with it are then ahead of that stream or behind it again, and a client that is always 2 MiB out of order pays a GetObject for a large share of its requests.

## Decision

- Keep the window at 4 MiB. It is what the tested clients need, with little to spare for the worst of them.
- Keep it in a ring: the newest data overwrites the oldest. The buffer is the window and one request, 4 MiB and 64 KiB, instead of twice the window, and nothing is moved.
- Let the buffer start at 64 KiB and double as the file is read, to no more than the file.
- A request so far ahead that the buffer cannot hold what lies between is served by reading that and throwing it away, up to the 4 MiB a request may be ahead before a new stream is started.
- Report the number of streams a read took (`OperationResult.Streams`, and `sssftp.read.streams` in otelsftp), so that a client the window is too small for can be seen.

## Consequences

- A download costs about half the resident memory it did: with a hundred at once the gateway took 0.9 GiB where it took 1.8 GiB. Throughput is unchanged.
- A file that is opened, read a little and left open holds what was read, up to 4 MiB, where it held 9 MiB from the first read.
- A client more than 4 MiB out of order gets its data, at a GetObject for each request that falls outside. The stream count shows it; nothing else does.
- Rejected: a smaller window. One of 1 MiB would be enough for OpenSSH, lftp and curl, and would make rclone and paramiko pay a GetObject for many requests.
- Rejected: fewer workers, or making a request that is ahead wait for the ones before it. Both put reads of one file in order on the server, which would need no window, if clients sent them in order. They do not, and the workers of pkg/sftp are a constant of the library. A request that waits for one the client has not sent yet can only be ended by a timeout.
- Not done: a window that starts small and grows when a request misses it. It would give the clients that read in order a buffer of under 1 MiB, at one or two more GetObject calls per file for the others. It can be added if downloads are what an instance runs out of memory for.
