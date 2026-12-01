# 0032: The buffer of the first part grows; buffers are not pooled

- Status: Accepted
- Date: 2026-12-01

## Context

An upload allocated the buffer of each part at the part size, 8 MiB by default, when the first byte of the part arrived. A file of a few kilobytes therefore cost 8 MiB, allocated, cleared and thrown away. Many of the files a deployment sees are smaller than a part.

The load test had no case for it. With one added, fifty connections each sending 200 files of 64 KiB took 676 MiB of resident memory.

Two remedies were measured, each alone, on the same machine (peak resident memory of the gateway, and files per second, for 50 connections):

| Files | As it was | Buffers from a `sync.Pool` | First part grows |
|---|---|---|---|
| 16 KiB | 635 MiB, 761/s | 510 MiB, 1386/s | 50 MiB, 1282/s |
| 64 KiB | 676 MiB, 719/s | 592 MiB, 1278/s | 60 MiB, 1182/s |
| 1 MiB | 761 MiB, 326/s | 749 MiB, 481/s | 210 MiB, 411/s |
| 12 MiB | 1161 MiB, 41/s | 1302 MiB, 45/s | 1068 MiB, 41/s |

A pool was then measured where it should help most, with connections that come and go: 5000 uploads of 64 KiB, each on a connection of its own, 50 at once.

| | Files per second | Peak memory | Processor time | Garbage collections |
|---|---|---|---|---|
| First part grows | 898 | 49 MiB | 26.1 s | 775 |
| First part grows, full parts pooled | 892 | 51 MiB | 26.6 s | 758 |
| All parts pooled, none grows | 1078 | 438 MiB | 18.3 s | 23 |
| First part grows, `GOGC=400` | 1067 | 85 MiB | 19.0 s | 104 |
| First part grows, `GOGC=off GOMEMLIMIT=256MiB` | 1103 | 256 MiB | 17.7 s | 12 |

The pool is faster here, and not because buffers are reused: its buffers make the heap large, and the Go runtime collects when the heap has doubled. The same is had by telling the runtime to let the heap grow, for a fraction of the memory and with a number the operator chooses. With 100 uploads of 32 MiB on connections of their own, no variant differed by more than a tenth in time or processor time.

## Decision

The buffer of the first part of an upload starts at 64 KiB and doubles as it fills, up to the part size. The buffers of the other parts are allocated at their size at once.

Buffers are not pooled.

## Consequences

- A small upload holds memory in proportion to the file. Small files are also uploaded faster, since 8 MiB is no longer cleared for each.
- Uploads of large files are as before: only their first part is copied while it grows, at most once over in total.
- A pool saves the allocation but not the memory: a pooled buffer has the size of a part whatever the file, and every upload in progress holds one. It was a little faster than growing, and that is all it gave.
- A pool would also share buffers between the uploads of different users. A buffer handed to the HTTP client as a request body can still be read by it after the request has returned with an error, so a buffer returned to a pool too early would put one user's data into another user's request. Not pooling keeps that class of mistake out.
- The two could be combined, pooling only buffers of the full part size. The measurement gives no reason to: large uploads are bound by the transfer, not by allocation.
- A gateway with a small heap collects often, which costs about a third of its processor time when connections are short and files small. The remedy is a setting of the runtime (`GOGC`, `GOMEMLIMIT`), which the documentation of the load test recommends, not a pool.
