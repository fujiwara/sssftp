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

## Decision

The buffer of the first part of an upload starts at 64 KiB and doubles as it fills, up to the part size. The buffers of the other parts are allocated at their size at once.

Buffers are not pooled.

## Consequences

- A small upload holds memory in proportion to the file. Small files are also uploaded faster, since 8 MiB is no longer cleared for each.
- Uploads of large files are as before: only their first part is copied while it grows, at most once over in total.
- A pool saves the allocation but not the memory: a pooled buffer has the size of a part whatever the file, and every upload in progress holds one. It was a little faster than growing, and that is all it gave.
- A pool would also share buffers between the uploads of different users. A buffer handed to the HTTP client as a request body can still be read by it after the request has returned with an error, so a buffer returned to a pool too early would put one user's data into another user's request. Not pooling keeps that class of mistake out.
- The two could be combined, pooling only buffers of the full part size. The measurement gives no reason to: large uploads are bound by the transfer, not by allocation.
