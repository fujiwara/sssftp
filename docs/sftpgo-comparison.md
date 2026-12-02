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
sssftp at commit `7e56354` and SFTPGo 2.7.6, each in front of versitygw
1.11.0, with `bench/compare.sh` ([bench/README.md](../bench/README.md)).
The same load program, user name, password and SSH algorithms for both.
Each case three times, the two servers in turn; the tables have the
medians. The run is repeated after every change that may affect
performance, and this page updated with it.

SFTPGo ran in portable mode with one user on the bucket of the load,
bound to the loopback interface, without its limit of 20 connections from
an address, and with its defaults otherwise: parts of 5 MiB where sssftp
sends parts of 8 MiB, two at a time in both.

One file per connection:

| Transfers | Connections | File size | Server | Throughput | Peak memory | Per connection | Processor time | Temporary files |
|---|---|---|---|---|---|---|---|---|
| upload | 1 | 1024 MiB | sssftp | 152 MiB/s | 74 MiB | 57.0 MiB | 12.8 s | |
| | | | SFTPGo | 149 MiB/s | 88 MiB | 47.0 MiB | 14.4 s | 1024 MiB |
| download | 1 | 1024 MiB | sssftp | 186 MiB/s | 30 MiB | 13.0 MiB | 9.9 s | |
| | | | SFTPGo | 172 MiB/s | 56 MiB | 16.0 MiB | 15.8 s | 1015 MiB |
| upload | 10 | 128 MiB | sssftp | 531 MiB/s | 385 MiB | 36.8 MiB | 10.8 s | |
| | | | SFTPGo | 476 MiB/s | 413 MiB | 37.2 MiB | 14.0 s | 1280 MiB |
| download | 10 | 128 MiB | sssftp | 895 MiB/s | 92 MiB | 7.5 MiB | 7.8 s | |
| | | | SFTPGo | 574 MiB/s | 134 MiB | 9.4 MiB | 14.3 s | 1276 MiB |
| upload | 50 | 32 MiB | sssftp | 529 MiB/s | 1383 MiB | 27.3 MiB | 15.5 s | |
| | | | SFTPGo | 476 MiB/s | 1352 MiB | 26.2 MiB | 19.2 s | 1114 MiB |
| download | 50 | 32 MiB | sssftp | 911 MiB/s | 328 MiB | 6.2 MiB | 10.7 s | |
| | | | SFTPGo | 603 MiB/s | 281 MiB | 4.8 MiB | 17.7 s | 1597 MiB |
| upload | 100 | 16 MiB | sssftp | 521 MiB/s | 1876 MiB | 18.6 MiB | 16.6 s | |
| | | | SFTPGo | 476 MiB/s | 1979 MiB | 19.4 MiB | 19.7 s | 874 MiB |
| download | 100 | 16 MiB | sssftp | 871 MiB/s | 537 MiB | 5.2 MiB | 11.1 s | |
| | | | SFTPGo | 599 MiB/s | 334 MiB | 3.0 MiB | 17.4 s | 1202 MiB |

Small files, 50 connections each transferring its files one after
another:

| Transfers | Files of each | File size | Server | Files per second | Peak memory | Per connection | Processor time |
|---|---|---|---|---|---|---|---|
| upload | 200 | 64 KiB | sssftp | 1194 | 60 MiB | 0.9 MiB | 22.6 s |
| | | | SFTPGo | 715 | 498 MiB | 9.2 MiB | 75.0 s |
| download | 200 | 64 KiB | sssftp | 2369 | 60 MiB | 0.9 MiB | 26.1 s |
| | | | SFTPGo | 2127 | 135 MiB | 1.9 MiB | 33.8 s |
| upload | 40 | 1024 KiB | sssftp | 502 | 199 MiB | 3.6 MiB | 22.5 s |
| | | | SFTPGo | 396 | 529 MiB | 9.8 MiB | 35.5 s |
| download | 40 | 1024 KiB | sssftp | 578 | 157 MiB | 2.8 MiB | 21.8 s |
| | | | SFTPGo | 540 | 137 MiB | 1.9 MiB | 26.1 s |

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
sssftp took 676 MiB in this case, more than SFTPGo's 498 MiB here.

**Downloads were where sssftp held more than it needed, and partly still
does.** The first run of this comparison had sssftp at 9 MiB per download
against SFTPGo's 3 to 6 MiB. That led to the read window that starts at
2 MiB ([ADR 0037](ADR/0037-read-window-starts-small.md)), which is in the
table above: now near SFTPGo up to fifty downloads, and still about one
and a half times its memory with a hundred. What is left is the window
itself, which sssftp keeps in memory and SFTPGo keeps in its temporary
file.

**Processor time is not where to look.** sssftp used less of it in every
case, so there is no sign of a hot spot that the other server avoids.

**Later changes left these figures where they were.** The run of commit
`0de88b4`, the first with the smaller read window, and this one differ by
no more than one run differs from the next. In between came the copy in
parts for renames, which no case here uses, and the HTTP client to the
storage service that all connections share
([ADR 0042](ADR/0042-one-http-client-for-all-connections.md)). That one is
for logins against a storage service with TLS, and its measurement is in
[load-test.md](load-test.md#logins-against-a-storage-service-with-tls):
here every connection stays for its transfer, and versitygw closes its
connections itself, so there is nothing to share.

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
