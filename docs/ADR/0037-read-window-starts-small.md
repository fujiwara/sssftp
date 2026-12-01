# 0037: The read window starts at 2 MiB and grows once

- Status: Accepted
- Date: 2026-12-02

## Context

A file opened for reading keeps a window of 4 MiB behind its stream, because some clients are that far out of order (ADR 0036). Most are not. That decision left open a window that starts small and grows, for when downloads are what an instance runs out of memory for. A comparison with SFTPGo, which holds 3 to 6 MiB of memory per download where sssftp held 9, was the occasion to try it.

Two sizes to start with were tried, with 10 and 50 downloads by OpenSSH's `sftp` at once:

| Window at the start | Memory per download | Streams per file |
|---|---|---|
| 4 MiB (as before) | 11 MiB | 1 |
| 1 MiB | 11 MiB | 2 |
| 2 MiB | 7 MiB | 1 |

A single OpenSSH download is 0.4 MiB out of order, which made 1 MiB look ample. With several downloads at once it is not: every file missed the window, took a second stream, and ended with the full window, slower than before and no smaller. OpenSSH keeps 64 requests of 32 KiB outstanding, and when the processors are shared, a request can be overtaken by all the others. That is 2 MiB, and it is a bound: what the client has not sent cannot overtake.

## Decision

- A file starts with a window of 2 MiB: the 64 requests of 32 KiB that OpenSSH and rclone keep outstanding.
- A request that is behind the window, and that the buffer of the full window of 4 MiB would have held, makes the window 4 MiB for the rest of the file. The stream is started again where that buffer would begin and read up to where it was, so that the buffer is what it would have been, and the requests sent along with that one are served as well.
- A seek, which is a request further back than that or before where the stream began, starts a new stream as before and leaves the window as it is.

## Consequences

- A download by a client that keeps to 2 MiB costs about 6 MiB of resident memory instead of 9: a hundred at once took 567 MiB where they took 915 MiB. OpenSSH, scp, lftp, curl and rclone with its defaults keep to it, each tested with one stream per file.
- A client that needs more pays one more GetObject per file, and reads up to 4 MiB of it twice. In the tests that was OpenSSH with `-B 262144`. Paramiko was 3 MiB out of order with a file of 300 MiB and within 2 MiB with one of 64 MiB.
- A file costs one stream or two, where it was one. `sssftp.read.streams` against the reads shows how many clients need the larger window.
- The window does not shrink again. A file that needed 4 MiB once keeps it until it is closed.
- Rejected: starting at 1 MiB, for the reason above. It is what a single download suggests and what load refutes.
- Rejected: growing in steps. Each step would cost a stream, and the clients that need more than 2 MiB need most of 4.
