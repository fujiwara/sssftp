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
connected over the loopback interface. Each connection transfers one file.

| Transfers | Connections | File size | Time | Throughput | Peak memory of the gateway | Per connection |
|---|---|---|---|---|---|---|
| upload | 1 | 1024 MiB | 6.8 s | 150 MiB/s | 80 MiB | 63.0 MiB |
| download | 1 | 1024 MiB | 5.5 s | 186 MiB/s | 43 MiB | 26.0 MiB |
| upload | 10 | 128 MiB | 2.6 s | 497 MiB/s | 395 MiB | 37.8 MiB |
| download | 10 | 128 MiB | 1.6 s | 819 MiB/s | 214 MiB | 19.7 MiB |
| upload | 50 | 32 MiB | 3.2 s | 496 MiB/s | 1445 MiB | 28.6 MiB |
| download | 50 | 32 MiB | 1.9 s | 846 MiB/s | 941 MiB | 18.5 MiB |
| upload | 100 | 16 MiB | 3.0 s | 537 MiB/s | 2132 MiB | 21.1 MiB |
| download | 100 | 16 MiB | 2.0 s | 814 MiB/s | 1753 MiB | 17.4 MiB |

Peak memory is the peak resident set size of the gateway process, which is
started anew for each row. Per connection is that peak less the 17 MiB of
an idle gateway, divided by the connections.

Connections that are logged in, have an SFTP session, and do nothing:

| Idle connections | Peak memory of the gateway | Per connection |
|---|---|---|
| 100 | 36 MiB | 194 KiB |
| 1000 | 147 MiB | 133 KiB |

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

**A download costs about 20 MiB**, and 26 MiB for the single fast one. Of that, the gateway's own buffer for the file is 9 MiB.

**A connection that does nothing costs 130 to 200 KiB.** That is the
buffers of SSH, the workers of the SFTP session, and the S3 client of the
connection. It is two orders of magnitude below a transfer, so what
decides the memory is how many transfers run at once, not how many
clients are connected. It still adds up, to about 150 MiB for a thousand,
which is what the idle timeout is for.

**Without a limit on connections, memory has no limit.** A hundred uploads
at once took 2.1 GiB. `MaxConnections` is what bounds it
([design/security.md](design/security.md#limits)): the memory to give an
instance is about 20 MiB plus 65 MiB for every connection allowed, if each
uploads one file at a time. A connection may open several files, and each
upload counts. `MaxConnections` limits connections, not transfers: there
is no setting that lets many clients stay connected while only some
transfer at once.

**Throughput on this machine is about 500 MiB/s for uploads and 800 MiB/s
for downloads** with ten or more connections, and 150 and 186 MiB/s on a
single connection. These say more about the machine than about a
deployment, where the network and the storage service set the pace. What
carries over is that many connections together move several times what
one does.

## What it changed

The first run showed downloads using as much memory as uploads, about
40 MiB each with ten connections, where the design promised a window of a
few megabytes. The gateway made a new buffer every few megabytes it read.
It now keeps one buffer per open file. That halved the memory of a download
and raised the throughput of downloads by about half (from 522 to
819 MiB/s with ten connections).

The same idea was tried for uploads, keeping the buffers of uploaded parts
for the parts to come. It made no measurable difference and was not kept.

## What it does not show

- A connection with several files open at once.
- Slow clients, a slow or distant storage service, or TLS to it.
- Memory over hours.
- Parts larger than 8 MiB (`Server.PartSize`), which cost memory in
  proportion.
