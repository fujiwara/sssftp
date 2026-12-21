# Transfers next to SFTPGo

The load test ([load-test.md](load-test.md)) says what sssftp costs. It
does not say whether that is a lot. This page puts the same transfers
through [SFTPGo](https://github.com/drakkan/sftpgo) with its S3 backend,
on the same machine, to have something to measure sssftp against.

- [What this page is for](#what-this-page-is-for)
- [In short](#in-short)
- [The run](#the-run)
- [Results](#results): [one file per connection](#one-file-per-connection),
  [small files](#small-files), [how the figures are measured](#how-the-figures-are-measured)
- [What it says about sssftp](#what-it-says-about-sssftp)
- [What it does not say](#what-it-does-not-say)

## What this page is for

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

## In short

What the run below says about sssftp, each with its reasons
[further down](#what-it-says-about-sssftp):

- Uploads hold as much memory as SFTPGo's: what parts of this size in
  flight cost.
- Small uploads are where sssftp was already tuned.
- Downloads are where sssftp held more than it needed, and with a hundred
  of them still holds more than SFTPGo.
- Processor time is not where to look.

## The run

2026-12-09, on the machine of the load test (16 cores, 15 GiB of memory):
sssftp at commit `f0722c6` and SFTPGo 2.7.6, each in front of versitygw
1.11.0, with `bench/compare.sh` ([bench/README.md](../bench/README.md)).
The same load program, user name, password and SSH algorithms for both.
Each case three times, the two servers in turn; the tables have the
medians. The run is repeated after every change that may affect
performance, and this page updated with it.

SFTPGo ran in portable mode with one user on the bucket of the load,
bound to the loopback interface, without its limit of 20 connections from
an address, and with its defaults otherwise: parts of 5 MiB where sssftp
sends parts of 8 MiB, two at a time in both.

## Results

Each figure has a row of panels for uploads and one for downloads, and a
column for each of three measurements. The title of a column says which
way is the better one: a higher bar for throughput, a lower one for
memory and processor time. The tables under them have the same medians,
and two columns more.

### One file per connection

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="img/sftpgo-comparison-transfers-dark.svg">
  <img src="img/sftpgo-comparison-transfers.svg" alt="Bars of throughput, peak memory and processor time of sssftp and SFTPGo, for uploads and downloads with 1, 10, 50 and 100 connections. The figures are in the table that follows.">
</picture>

| Transfers | Connections | File size | Server | Throughput | Peak memory | Per connection | Processor time | Temporary files |
|---|---|---|---|---|---|---|---|---|
| upload | 1 | 1024 MiB | sssftp | 148 MiB/s | 70 MiB | 53.0 MiB | 12.8 s | |
| | | | SFTPGo | 149 MiB/s | 88 MiB | 46.0 MiB | 14.4 s | 1024 MiB |
| download | 1 | 1024 MiB | sssftp | 188 MiB/s | 30 MiB | 13.0 MiB | 10.0 s | |
| | | | SFTPGo | 173 MiB/s | 56 MiB | 16.0 MiB | 15.8 s | 1023 MiB |
| upload | 10 | 128 MiB | sssftp | 539 MiB/s | 401 MiB | 38.4 MiB | 10.6 s | |
| | | | SFTPGo | 474 MiB/s | 403 MiB | 36.3 MiB | 14.0 s | 1280 MiB |
| download | 10 | 128 MiB | sssftp | 921 MiB/s | 87 MiB | 7.0 MiB | 7.8 s | |
| | | | SFTPGo | 580 MiB/s | 130 MiB | 9.0 MiB | 14.3 s | 1276 MiB |
| upload | 50 | 32 MiB | sssftp | 533 MiB/s | 1385 MiB | 27.4 MiB | 15.2 s | |
| | | | SFTPGo | 464 MiB/s | 1370 MiB | 26.6 MiB | 19.0 s | 1068 MiB |
| download | 50 | 32 MiB | sssftp | 914 MiB/s | 309 MiB | 5.8 MiB | 10.4 s | |
| | | | SFTPGo | 590 MiB/s | 296 MiB | 5.1 MiB | 18.0 s | 1599 MiB |
| upload | 100 | 16 MiB | sssftp | 515 MiB/s | 1851 MiB | 18.3 MiB | 16.5 s | |
| | | | SFTPGo | 480 MiB/s | 1982 MiB | 19.4 MiB | 19.7 s | 863 MiB |
| download | 100 | 16 MiB | sssftp | 860 MiB/s | 545 MiB | 5.3 MiB | 11.2 s | |
| | | | SFTPGo | 604 MiB/s | 313 MiB | 2.7 MiB | 17.4 s | 1398 MiB |

### Small files

50 connections, each transferring its files one after another.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="img/sftpgo-comparison-small-files-dark.svg">
  <img src="img/sftpgo-comparison-small-files.svg" alt="Bars of files per second, peak memory and processor time of sssftp and SFTPGo, for uploads and downloads of small files over 50 connections. The figures are in the table that follows.">
</picture>

| Transfers | Files of each | File size | Server | Files per second | Peak memory | Per connection | Processor time |
|---|---|---|---|---|---|---|---|
| upload | 200 | 64 KiB | sssftp | 1198 | 54 MiB | 0.7 MiB | 22.4 s |
| | | | SFTPGo | 715 | 495 MiB | 9.1 MiB | 75.4 s |
| download | 200 | 64 KiB | sssftp | 2370 | 62 MiB | 0.9 MiB | 26.0 s |
| | | | SFTPGo | 2196 | 135 MiB | 1.9 MiB | 32.7 s |
| upload | 40 | 1024 KiB | sssftp | 504 | 187 MiB | 3.4 MiB | 22.5 s |
| | | | SFTPGo | 394 | 535 MiB | 9.9 MiB | 35.9 s |
| download | 40 | 1024 KiB | sssftp | 585 | 146 MiB | 2.6 MiB | 21.6 s |
| | | | SFTPGo | 544 | 136 MiB | 1.9 MiB | 26.0 s |

### How the figures are measured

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
sssftp took 676 MiB in this case, more than SFTPGo's 495 MiB here.

**Downloads were where sssftp held more than it needed, and partly still
does.** The first run of this comparison had sssftp at 9 MiB per download
against SFTPGo's 3 to 6 MiB. That led to the read window that starts at
2 MiB ([ADR 0037](ADR/0037-read-window-starts-small.md)), which is in the
table above: now near SFTPGo up to fifty downloads, and still 545 MiB against its
313 MiB with a hundred. What is left is the window
itself, which sssftp keeps in memory and SFTPGo keeps in its temporary
file.

**Processor time is not where to look.** sssftp used less of it in every
case, so there is no sign of a hot spot that the other server avoids.

**Later changes left these figures where they were.** The run of commit
`0de88b4`, the first with the smaller read window, that of `7e56354` and
this one differ by no more than one run differs from the next. In between
came the copy in parts for renames, which no case here uses, and the HTTP
client to the storage service that all connections share
([ADR 0042](ADR/0042-one-http-client-for-all-connections.md)). That one is
for logins against a storage service with TLS, and its measurement is in
[load-test.md](load-test.md#logins-against-a-storage-service-with-tls):
here every connection stays for its transfer, and versitygw closes its
connections itself, so there is nothing to share. The last change before
this run tells every client that logs in of the host keys
([ADR 0044](ADR/0044-tell-clients-of-all-host-keys.md)): one packet per
connection, which costs a login about 1%, as measured there, and a
transfer nothing that shows here.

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
