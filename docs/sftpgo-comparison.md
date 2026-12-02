# Transfers next to SFTPGo

The load test ([load-test.md](load-test.md)) says what sssftp costs. It
does not say whether that is a lot. This page puts the same transfers
through [SFTPGo](https://github.com/drakkan/sftpgo) with its S3 backend,
on the same machine, to have something to measure sssftp against.

**This is a yardstick for tuning sssftp, not a comparison of the two
servers.** It was run to find where sssftp spends more than an
established server does for the same work, and that is all it is good
for:

- It covers transfers only, with one load program, over the loopback
  interface, with the storage service on the same machine.
- SFTPGo ran with its defaults, as someone who knows it would not
  necessarily run it for this load. sssftp's defaults were chosen with
  this very load test at hand.
- SFTPGo does far more than sssftp: other protocols and storage
  backends, a user database, quotas, an administration interface, resuming
  of uploads. None of that is measured, and some of it is why it works
  the way it does.
- The two make different trades on purpose. SFTPGo passes a transfer
  through a temporary file, which costs disk and saves memory. sssftp
  keeps what it needs in memory and uses no disk.

A figure here that favours sssftp says that sssftp has no obvious waste
there. It does not say that SFTPGo is slow.

## The run

2026-12-02, on the machine of the load test (16 cores, 15 GiB of memory):
sssftp at commit `0de88b4` and SFTPGo 2.7.6, each in front of versitygw
1.11.0, with `bench/run.sh` and `SERVER=sftpgo bench/run.sh`
([bench/README.md](../bench/README.md)). The same load program, user name,
password and SSH algorithms for both. Each case three times, the two
servers in turn; the tables have the medians.

SFTPGo ran in portable mode with one user on the bucket of the load,
bound to the loopback interface, without its limit of 20 connections from
an address, and with its defaults otherwise: parts of 5 MiB where sssftp
sends parts of 8 MiB, two at a time in both.

One file per connection:

| Transfers | Connections | File size | Server | Throughput | Peak memory | Per connection | Processor time | Temporary files |
|---|---|---|---|---|---|---|---|---|
| upload | 1 | 1024 MiB | sssftp | 151 MiB/s | 71 MiB | 54.0 MiB | 12.9 s | |
| | | | SFTPGo | 147 MiB/s | 88 MiB | 46.0 MiB | 14.4 s | 1024 MiB |
| upload | 10 | 128 MiB | sssftp | 533 MiB/s | 386 MiB | 36.9 MiB | 10.9 s | |
| | | | SFTPGo | 467 MiB/s | 408 MiB | 36.7 MiB | 14.4 s | 1280 MiB |
| upload | 50 | 32 MiB | sssftp | 528 MiB/s | 1341 MiB | 26.5 MiB | 15.2 s | |
| | | | SFTPGo | 473 MiB/s | 1345 MiB | 26.1 MiB | 19.3 s | 1112 MiB |
| upload | 100 | 16 MiB | sssftp | 507 MiB/s | 2000 MiB | 19.8 MiB | 16.7 s | |
| | | | SFTPGo | 469 MiB/s | 2027 MiB | 19.9 MiB | 19.9 s | 933 MiB |
| download | 1 | 1024 MiB | sssftp | 187 MiB/s | 31 MiB | 14.0 MiB | 10.0 s | |
| | | | SFTPGo | 170 MiB/s | 57 MiB | 16.0 MiB | 15.7 s | 1024 MiB |
| download | 10 | 128 MiB | sssftp | 916 MiB/s | 93 MiB | 7.6 MiB | 7.7 s | |
| | | | SFTPGo | 563 MiB/s | 134 MiB | 9.3 MiB | 14.5 s | 1273 MiB |
| download | 50 | 32 MiB | sssftp | 904 MiB/s | 293 MiB | 5.5 MiB | 10.7 s | |
| | | | SFTPGo | 591 MiB/s | 307 MiB | 5.3 MiB | 18.0 s | 1595 MiB |
| download | 100 | 16 MiB | sssftp | 871 MiB/s | 598 MiB | 5.8 MiB | 11.0 s | |
| | | | SFTPGo | 597 MiB/s | 311 MiB | 2.7 MiB | 17.8 s | 1350 MiB |

Small files, 50 connections each transferring its files one after
another:

| Transfers | Files of each | File size | Server | Files per second | Peak memory | Per connection | Processor time |
|---|---|---|---|---|---|---|---|
| upload | 200 | 64 KiB | sssftp | 1194 | 59 MiB | 0.8 MiB | 22.4 s |
| | | | SFTPGo | 703 | 488 MiB | 8.9 MiB | 75.6 s |
| download | 200 | 64 KiB | sssftp | 2337 | 61 MiB | 0.9 MiB | 26.4 s |
| | | | SFTPGo | 2115 | 137 MiB | 1.9 MiB | 33.4 s |
| upload | 40 | 1024 KiB | sssftp | 502 | 179 MiB | 3.2 MiB | 22.3 s |
| | | | SFTPGo | 386 | 525 MiB | 9.7 MiB | 35.9 s |
| download | 40 | 1024 KiB | sssftp | 583 | 147 MiB | 2.6 MiB | 21.8 s |
| | | | SFTPGo | 525 | 138 MiB | 1.9 MiB | 26.8 s |

Peak memory is the peak resident set size of the server process, started
anew for each row, and per connection is that less the memory of the
idle server, divided by the connections. Processor time is what the
server used while the transfers ran, without the logins. Temporary files
is the most the server held in files it had deleted and kept open,
sampled ten times a second, so that it is too low for the cases that take
a second or two: the transfer of 1024 MiB shows what it is, the size of
the file. That data is on disk and in the page cache, not in the
process's memory.

## What it says about sssftp

**Uploads hold as much memory as SFTPGo's.** With ten connections or more the two agree within a few percent, with
different designs behind them, which suggests the figure is what parts of this size in flight
cost and not something sssftp wastes. Lowering it means smaller parts or
fewer of them at once ([design/upload.md](design/upload.md)), not a
correction.

**Small uploads are where sssftp was already tuned.** A file of 64 KiB
costs sssftp a buffer of its own size, since the buffer of the first part
grows with what is written
([ADR 0032](ADR/0032-first-part-buffer-grows.md)). Before that change
sssftp took 676 MiB in this case, more than SFTPGo's 488 MiB here.

**Downloads were where sssftp held more than it needed, and partly still
does.** The first run of this comparison had sssftp at 9 MiB per download
against SFTPGo's 3 to 6 MiB. That led to the read window that starts at
2 MiB ([ADR 0037](ADR/0037-read-window-starts-small.md)), which is in the
table above: now level with SFTPGo up to fifty downloads, and still about
twice its memory with a hundred. What is left is the window itself, which
sssftp keeps in memory and SFTPGo keeps in its temporary file.

**Processor time is not where to look.** sssftp used less of it in every
case, so there is no sign of a hot spot that the other server avoids.

## What it does not say

- Anything about a real network or a storage service that is far away.
  On the loopback interface the server's processor is what limits the
  throughput. Elsewhere it is the network, and the differences in
  throughput above would mostly disappear.
- What SFTPGo does with other settings, such as larger parts or more of
  them at once.
- Anything about clients other than the load program, which is built on
  `pkg/sftp` as rclone is.
- What the temporary files cost a deployment: they need a disk as large
  as the transfers in progress, and are served from the page cache while
  memory lasts. Whether that is cheaper than memory depends on the
  machine.
