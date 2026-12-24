# Load test

What the gateway does under many transfers at once, measured with
[bench/run.sh](../bench/README.md). The question it answers is how much
memory to plan for: the design bounds the memory of one upload
([design/upload.md](design/upload.md)), and this is what that comes to in
a running process.

## The run

2026-12-01, on one Linux machine with 16 cores and 15 GiB of memory: the
load program, the gateway (the reference server with its default settings,
Go 1.27.3) and versitygw 1.11.0 with its POSIX backend on a local disk,
connected over the loopback interface. Each connection transfers one file in the first table.

| Transfers | Connections | File size | Time | Throughput | Peak memory of the gateway | Per connection |
|---|---|---|---|---|---|---|
| upload | 1 | 1024 MiB | 6.8 s | 150 MiB/s | 80 MiB | 63.0 MiB |
| download | 1 | 1024 MiB | 5.4 s | 188 MiB/s | 30 MiB | 13.0 MiB |
| upload | 10 | 128 MiB | 2.6 s | 497 MiB/s | 395 MiB | 37.8 MiB |
| download | 10 | 128 MiB | 1.4 s | 910 MiB/s | 93 MiB | 7.6 MiB |
| upload | 50 | 32 MiB | 3.2 s | 496 MiB/s | 1445 MiB | 28.6 MiB |
| download | 50 | 32 MiB | 1.8 s | 894 MiB/s | 322 MiB | 6.1 MiB |
| upload | 100 | 16 MiB | 3.0 s | 537 MiB/s | 2132 MiB | 21.1 MiB |
| download | 100 | 16 MiB | 1.9 s | 862 MiB/s | 567 MiB | 5.5 MiB |

Peak memory is the peak resident set size of the gateway process, which is
started anew for each row. Per connection is that peak less the 17 MiB of
an idle gateway, divided by the connections. The rows of downloads are
of 2026-12-02, after the buffer of a download was made smaller twice (see below).

Connections that are logged in, have an SFTP session, and do nothing:

| Idle connections | Peak memory of the gateway | Per connection |
|---|---|---|
| 100 | 36 MiB | 194 KiB |
| 1000 | 147 MiB | 133 KiB |

Small files, each connection sending or fetching its files one after
another:

| Transfers | Connections | Files of each | File size | Time | Files per second | Peak memory of the gateway | Per connection |
|---|---|---|---|---|---|---|---|
| upload | 50 | 200 | 64 KiB | 8.6 s | 1156 | 63 MiB | 0.9 MiB |
| download | 50 | 200 | 64 KiB | 4.4 s | 2297 | 59 MiB | 0.8 MiB |
| upload | 50 | 40 | 1024 KiB | 4.0 s | 504 | 195 MiB | 3.6 MiB |
| download | 50 | 40 | 1024 KiB | 3.3 s | 608 | 148 MiB | 2.6 MiB |

Connections that come and go: every file is sent on a connection of its
own, which logs in, uploads and disconnects.

| Uploads, each on a connection of its own | At once | File size | Time | Files per second | Peak memory of the gateway | Processor time of the gateway | Garbage collections |
|---|---|---|---|---|---|---|---|
| 5000 | 50 | 64 KiB | 5.6 s | 898 | 49 MiB | 26.1 s | 775 |
| 100 | 10 | 32 MiB | 6.1 s | 16 | 398 MiB | 29.6 s | 154 |

The first of these again, with settings of the Go runtime for the gateway:

| Setting | Files per second | Peak memory of the gateway | Processor time of the gateway | Garbage collections |
|---|---|---|---|---|
| none | 898 | 49 MiB | 26.1 s | 775 |
| `GOGC=400` | 1067 | 85 MiB | 19.0 s | 104 |
| `GOGC=off GOMEMLIMIT=256MiB` | 1103 | 256 MiB | 17.7 s | 12 |

The figures move from run to run. Over three runs the single large upload
peaked between 52 and 63 MiB per connection, and the other rows stayed
within a few MiB of these.

## What it shows

**Memory grows with the number of transfers and with nothing else.** A file
sixty times larger does not cost sixty times the memory: the 1 GiB upload
used about three times what a 16 MiB one did.

**An upload costs 20 to 65 MiB of resident memory.** The design bounds the
buffers of one upload at about 40 MiB: the part being filled, two being
uploaded, and the reorder buffer. A large file on a fast connection gets
close to that bound, and the process holds more than its live buffers:
memory the Go runtime has not collected yet, and what the SSH, SFTP and S3
libraries use. So the bound of the design is not a bound of the process.
For an instance that serves large uploads, plan about 65 MiB per upload
that can run at once.

**A small file costs about its size, not a part.** Fifty connections
sending files of 64 KiB took about 60 MiB together. The buffer of the first part
of an upload starts at 64 KiB and grows with what is written. Before it
did, the same case took 676 MiB and was a third slower: every file had a
buffer of 8 MiB allocated for it. The 65 MiB above is for uploads of files
larger than a few parts; a connection sending files of 1 MiB took about
4 MiB. See
[ADR 0032](ADR/0032-first-part-buffer-grows.md).

**With little memory in use, the garbage collector runs often.** The Go
runtime collects when the heap has doubled since the last collection. A
gateway whose clients send small files has a heap of a few tens of MiB, so
it collected 775 times in the 5.6 seconds of 5000 short connections, and
that took about a third of its processor time. Letting the heap grow
further before a collection gives the time back: `GOGC=400` made the same
run 19 % faster for 36 MiB more, and collecting only when a memory limit is
near (`GOGC=off` with `GOMEMLIMIT`) made it 23 % faster, with the memory at
the limit. For large files it changes little, since their time goes into
moving data. Pooling the buffers of uploads has the same effect by the
same means, a larger heap, and was not chosen for it
([ADR 0032](ADR/0032-first-part-buffer-grows.md)).

So a deployment that serves many small files or short connections should
set `GOGC` above its default of 100, or `GOMEMLIMIT` to somewhat below the
memory limit of the process with `GOGC=off`. `GOMEMLIMIT` is worth setting
in any case: without it the runtime does not know the limit, and can be
killed for memory it would have been able to free. It is a target the
runtime works towards, not a guarantee: `MaxUploads` is still what bounds
the memory that is in use.

**A download costs about 6 MiB**, and 13 MiB for the single fast one. Of that, the gateway's own buffer for the file is 2 MiB. It is 4 MiB, and the download about 10 MiB, for a client that reads further out of order than the load program does. The rest is what the garbage collector lets the heap grow by, and SSH, SFTP and the HTTP client.

**A connection that does nothing costs 130 to 200 KiB.** That is the
buffers of SSH, the workers of the SFTP session, and the S3 client of the
connection. It is two orders of magnitude below a transfer, so what
decides the memory is how many transfers run at once, not how many
clients are connected. It still adds up, to about 150 MiB for a thousand,
which is what the idle timeout is for.

**Without a limit on uploads, memory has no limit.** A hundred uploads at
once took 2.1 GiB. `MaxUploads` is what bounds it
([design/security.md](design/security.md#what-the-server-can-take)): the
memory to give an instance is about 20 MiB, plus 65 MiB for every upload
allowed at once, plus what the downloads and the connections take. `MaxConnections` limits connections, not transfers: many clients can stay
connected while `MaxUploads` lets only some of them upload at once.

**Throughput on this machine is about 500 MiB/s for uploads and 800 MiB/s
for downloads** with ten or more connections, and 150 and 186 MiB/s on a
single connection. These say more about the machine than about a
deployment, where the network and the storage service set the pace. What
carries over is that many connections together move several times what
one does.

[sftpgo-comparison.md](sftpgo-comparison.md) has the same transfers
through SFTPGo, to judge these figures by.

## What it changed

The first run showed downloads using as much memory as uploads, about
40 MiB each with ten connections, where the design promised a window of a
few megabytes. The gateway made a new buffer every few megabytes it read.
It now keeps one buffer per open file. That halved the memory of a download
and raised the throughput of downloads by about half (from 522 to
819 MiB/s with ten connections).

That buffer was 9 MiB: a window of 4 MiB of what was last read, let grow to
twice that before the older half was dropped. It is now a ring of 4 MiB, in
which new data overwrites the oldest, and it grows as the file is read.
That halved the memory of a download again, from about 20 MiB to about 10,
at the same throughput. The window itself could not be made smaller: the
clients decide how far out of order requests arrive, and rclone and
paramiko need 2 and 3 MiB of it. See
[ADR 0036](ADR/0036-read-window-is-a-ring.md).

It can start smaller, though. The window is now 2 MiB, which is as far out
of order as OpenSSH and rclone get, and becomes 4 MiB for a file whose
client needs more. That took a download from about 10 MiB to about 6. A
window of 1 MiB to start with, which one download alone suggested, was no
gain at all with many at once. See
[ADR 0037](ADR/0037-read-window-starts-small.md).

The same idea was tried for uploads, keeping the buffers of uploaded parts
for the parts to come. It made no measurable difference and was not kept.

## Logins against a storage service with TLS

Everything above is against versitygw without TLS on the same machine,
where a connection to the storage service costs next to nothing. With TLS
it costs a handshake, and the gateway made two for every login: one to
verify the access key, one for the first request. A run on 2026-12-02
against s3rp behind a TLS proxy, with workers that log in, upload one file
of 64 KiB and leave:

| Workers | Logins | | Files per second | Processor time of the gateway | Connections made to the storage service |
|---|---|---|---|---|---|
| 50 | 5,000 | a client per SFTP connection | 808 | 35.2 s | 10,000 |
| | | one HTTP client for all | 1,276 | 21.4 s | 109 |
| 200 | 5,000 | a client per SFTP connection | 1,125 | 29.1 s | 10,000 |
| | | one HTTP client for all | 1,699 | 17.7 s | 107 |

The S3 clients of all SFTP connections now use one HTTP client, and with
it each other's connections to the storage service
([ADR 0042](ADR/0042-one-http-client-for-all-connections.md)). Connections
that stay, 50 or 500 of them moving small files, were as fast as before.

In that run the check of the access key at a login had an HTTP client
of its own, and so a pool of connections beside that of the sessions.
Since [ADR 0051](ADR/0051-login-check-with-the-server-settings.md) it
uses the HTTP client of the server, and a login and its session share
connections. The run was not repeated: a test counts one connection to
the storage service for twenty logins and their sessions, one after the
other, where there were two.

What that depends on is how many idle connections are kept. With 500 SFTP
connections and a limit of 100, connections were closed and made again
without end, and the gateway was a fifth slower than with a client per
connection. So there is no limit unless a deployment sets one
(`S3MaxIdleConns`).

## Upload parts in files

With `UploadSpoolDir` the parts of uploads are kept in encrypted files in
place of memory ([design/upload.md](design/upload.md#parts-in-files)). A
run on 2026-12-21, the commit after `bede55c`, on the machine above with
the directory on its disk (LVM on an SSD, ext4): the cases of one file per
connection, three rounds, without and with the directory in turn, the
medians.

| Uploads | File size | Parts | Throughput | Peak memory | Per connection | Processor time |
|---|---|---|---|---|---|---|
| 1 | 1024 MiB | in memory | 136 MiB/s | 71 MiB | 54.0 MiB | 13.2 s |
| | | in files | 134 MiB/s | 32 MiB | 15.0 MiB | 16.8 s |
| 10 | 128 MiB | in memory | 432 MiB/s | 388 MiB | 37.1 MiB | 10.5 s |
| | | in files | 349 MiB/s | 92 MiB | 7.5 MiB | 14.9 s |
| 50 | 32 MiB | in memory | 387 MiB/s | 1357 MiB | 26.8 MiB | 13.9 s |
| | | in files | 312 MiB/s | 331 MiB | 6.3 MiB | 19.3 s |
| 100 | 16 MiB | in memory | 474 MiB/s | 2074 MiB | 20.6 MiB | 15.5 s |
| | | in files | 366 MiB/s | 591 MiB | 5.7 MiB | 18.9 s |

**An upload then costs 6 to 15 MiB**, about what a download costs, where
it cost 20 to 55 MiB. **It costs 20 to 40% more processor time**: the
encryption, and reading each part back. **Throughput with ten uploads or
more was about a fifth lower**, and that of a single upload the same. The
throughput varied much from round to round on that day, with both: a round
of ten uploads in memory made 226 MiB/s and another 468 MiB/s. Downloads
and the uploads of small files, which stay in memory, were as without the
directory.

The memory is the resident memory of the process. What is written to the
files passes through the page cache, which the system can take back but a
memory limit of a container counts; how low such a limit can be set was
not measured. Nor was a slow disk: this one wrote faster than the uploads
came in.

The comparison with SFTPGo has run both ways since
([sftpgo-comparison.md](sftpgo-comparison.md)), and is where these figures
are kept up to date.

To run it by itself, with a directory on the disk that is to be measured:

```console
$ IDLE_CASES="" CHURN_CASES="" ./bench/run.sh
$ IDLE_CASES="" CHURN_CASES="" GATEWAY_FLAGS="-upload-spool-dir /var/tmp/sssftp-spool" ./bench/run.sh
```

## What it does not show

- A connection with several files open at once.
- Slow clients, a slow or distant storage service, or TLS to it.
- Memory over hours.
- Parts larger than 8 MiB (`Server.PartSize`), which cost memory in
  proportion.
