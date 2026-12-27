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
  keeps what it needs in memory and uses no disk, unless it is told to
  keep the parts of uploads in files (`UploadSpoolDir`,
  [design/upload.md](design/upload.md#parts-in-files)), which it then
  encrypts. It is run both ways here: **sssftp** is the default, and
  **sssftp, parts in files** the same with that setting.

A figure here that favours sssftp says that sssftp has no obvious waste
there. It does not say that SFTPGo is slow.

## In short

What the run below says about sssftp, each with its reasons
[further down](#what-it-says-about-sssftp):

- Uploads hold as much memory as SFTPGo's: what parts of this size in
  flight cost.
- With the parts in files, uploads hold a quarter to a third of that,
  for a fifth to two fifths more processor time and somewhat less
  throughput.
- Small uploads are where sssftp was already tuned. The parts in files do
  not touch them.
- Downloads are where sssftp held more than it needed, and with a hundred
  of them still holds more than SFTPGo.
- Processor time is not where to look.

## The run

2026-12-27, on the machine of the load test (16 cores, 15 GiB of memory,
an SSD with ext4 for the files): sssftp at commit `373ef50`, and SFTPGo
2.7.6, each in front of versitygw
1.12.0, with `bench/compare.sh` ([bench/README.md](../bench/README.md)).
The same load program, user name, password and SSH algorithms for all.
Each case three times, the servers in turn; the tables have the medians.
The run is repeated after every change that may affect performance, and
this page updated with it.

sssftp ran twice in every round: with its defaults, and with
`-upload-spool-dir` and a directory on the disk
([ADR 0056](ADR/0056-comparison-with-parts-in-files.md)).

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
  <img src="img/sftpgo-comparison-transfers.svg" alt="Bars of throughput, peak memory and processor time of sssftp, of sssftp with the parts of uploads in files, and of SFTPGo, for uploads and downloads with 1, 10, 50 and 100 connections. The figures are in the table that follows.">
</picture>

| Transfers | Connections | File size | Server | Throughput | Peak memory | Per connection | Processor time | Temporary files |
|---|---|---|---|---|---|---|---|---|
| upload | 1 | 1024 MiB | sssftp | 150 MiB/s | 70 MiB | 53.0 MiB | 13.0 s | |
| | | | sssftp, parts in files | 152 MiB/s | 32 MiB | 15.0 MiB | 15.5 s | 14 MiB |
| | | | SFTPGo | 147 MiB/s | 77 MiB | 36.0 MiB | 14.5 s | 1024 MiB |
| download | 1 | 1024 MiB | sssftp | 188 MiB/s | 31 MiB | 14.0 MiB | 10.1 s | |
| | | | sssftp, parts in files | 187 MiB/s | 30 MiB | 13.0 MiB | 10.0 s | |
| | | | SFTPGo | 177 MiB/s | 55 MiB | 16.0 MiB | 15.6 s | 1024 MiB |
| upload | 10 | 128 MiB | sssftp | 524 MiB/s | 388 MiB | 37.1 MiB | 10.8 s | |
| | | | sssftp, parts in files | 493 MiB/s | 91 MiB | 7.4 MiB | 15.3 s | 94 MiB |
| | | | SFTPGo | 488 MiB/s | 401 MiB | 36.1 MiB | 13.8 s | 1280 MiB |
| download | 10 | 128 MiB | sssftp | 896 MiB/s | 92 MiB | 7.5 MiB | 8.1 s | |
| | | | sssftp, parts in files | 921 MiB/s | 88 MiB | 7.1 MiB | 7.9 s | |
| | | | SFTPGo | 579 MiB/s | 131 MiB | 9.0 MiB | 14.5 s | 1270 MiB |
| upload | 50 | 32 MiB | sssftp | 553 MiB/s | 1365 MiB | 27.0 MiB | 15.4 s | |
| | | | sssftp, parts in files | 519 MiB/s | 321 MiB | 6.1 MiB | 19.6 s | 317 MiB |
| | | | SFTPGo | 495 MiB/s | 1358 MiB | 26.4 MiB | 18.7 s | 1057 MiB |
| download | 50 | 32 MiB | sssftp | 880 MiB/s | 316 MiB | 6.0 MiB | 10.9 s | |
| | | | sssftp, parts in files | 913 MiB/s | 300 MiB | 5.7 MiB | 10.8 s | |
| | | | SFTPGo | 582 MiB/s | 298 MiB | 5.2 MiB | 18.3 s | 1598 MiB |
| upload | 100 | 16 MiB | sssftp | 538 MiB/s | 2047 MiB | 20.3 MiB | 16.8 s | |
| | | | sssftp, parts in files | 507 MiB/s | 572 MiB | 5.5 MiB | 20.9 s | 549 MiB |
| | | | SFTPGo | 506 MiB/s | 1960 MiB | 19.2 MiB | 19.3 s | 853 MiB |
| download | 100 | 16 MiB | sssftp | 870 MiB/s | 553 MiB | 5.4 MiB | 11.4 s | |
| | | | sssftp, parts in files | 879 MiB/s | 573 MiB | 5.6 MiB | 11.4 s | |
| | | | SFTPGo | 613 MiB/s | 334 MiB | 2.9 MiB | 17.5 s | 1137 MiB |

### Small files

50 connections, each transferring its files one after another.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="img/sftpgo-comparison-small-files-dark.svg">
  <img src="img/sftpgo-comparison-small-files.svg" alt="Bars of files per second, peak memory and processor time of sssftp, of sssftp with the parts of uploads in files, and of SFTPGo, for uploads and downloads of small files over 50 connections. The figures are in the table that follows.">
</picture>

| Transfers | Files of each | File size | Server | Files per second | Peak memory | Per connection | Processor time | Temporary files |
|---|---|---|---|---|---|---|---|---|
| upload | 200 | 64 KiB | sssftp | 1213 | 57 MiB | 0.8 MiB | 22.4 s | |
| | | | sssftp, parts in files | 1210 | 63 MiB | 0.9 MiB | 22.7 s | |
| | | | SFTPGo | 712 | 513 MiB | 9.5 MiB | 77.3 s | 2 MiB |
| download | 200 | 64 KiB | sssftp | 2374 | 58 MiB | 0.8 MiB | 26.7 s | |
| | | | sssftp, parts in files | 2401 | 59 MiB | 0.8 MiB | 26.3 s | |
| | | | SFTPGo | 2143 | 135 MiB | 1.9 MiB | 34.0 s | 2 MiB |
| upload | 40 | 1024 KiB | sssftp | 520 | 188 MiB | 3.4 MiB | 22.7 s | |
| | | | sssftp, parts in files | 514 | 186 MiB | 3.4 MiB | 23.0 s | |
| | | | SFTPGo | 402 | 525 MiB | 9.7 MiB | 36.1 s | 28 MiB |
| download | 40 | 1024 KiB | sssftp | 565 | 151 MiB | 2.7 MiB | 22.7 s | |
| | | | sssftp, parts in files | 582 | 150 MiB | 2.7 MiB | 22.3 s | |
| | | | SFTPGo | 535 | 136 MiB | 1.9 MiB | 27.0 s | 43 MiB |

### How the figures are measured

Peak memory is the peak resident set size of the server process, started
anew for each row, and per connection is that less the memory of the
idle server, divided by the connections. Processor time is what the
server used while the transfers ran, without the logins. Temporary files
is the most the server held in files it had deleted and kept open,
sampled ten times a second, so that it is too low for the cases that take
a second or two. For SFTPGo the transfer of 1024 MiB shows what it is: the
size of the file. For sssftp with the parts in files it is the parts in
flight, up to three of 8 MiB for an upload, and nothing for a download or
for a file of 1 MiB or less. That data is on disk and in the page cache,
not in the process's memory.

## What it says about sssftp

**Uploads hold as much memory as SFTPGo's.** With ten connections or
more the two agree within a tenth, with different designs behind them,
which suggests the figure is what parts of this size in flight cost and
not something sssftp wastes. Lowering it means smaller parts, fewer of
them at once, or parts that are not in memory
([design/upload.md](design/upload.md)), not a correction.

**With the parts in files, uploads hold a quarter to a third of that.**
91 MiB where it was 388 with ten uploads, 572 MiB where it was 2047 with
a hundred: 5 to 8 MiB for an upload, which is what a download costs, and
15 MiB for one alone. What sssftp pays for it:

- Processor time: a fifth to two fifths more than without (15.3 s where
  it was 10.8 s with ten uploads), for the encryption and for reading
  every part back. It is then a little above SFTPGo's, by 5 to 11%, where
  it is below it otherwise.
- Throughput: the same with one upload, and 6% less with ten or more,
  which is about SFTPGo's. The run of 2026-12-24 had 18% less with ten,
  11% with fifty and 5% with a hundred, on a day when one round differed
  from another by more than that. So it costs some throughput, and how
  much is not settled: between a twentieth and a fifth.
- Disk: what is in flight, 549 MiB at most here.

It is a trade for a deployment that is short of memory, and so it is a
setting and not the default
([ADR 0054](ADR/0054-upload-parts-in-encrypted-files.md)).

**Small uploads are where sssftp was already tuned.** A file of 64 KiB
costs sssftp a buffer of its own size, since the buffer of the first part
grows with what is written
([ADR 0032](ADR/0032-first-part-buffer-grows.md)). Before that change
sssftp took 676 MiB in this case, more than SFTPGo's 513 MiB here. A file
of 1 MiB or less is not written to a file either way, so the two sssftp
are the same server in these cases, and differ by what one run differs
from the next.

**Downloads were where sssftp held more than it needed, and partly still
does.** The first run of this comparison had sssftp at 9 MiB per download
against SFTPGo's 3 to 6 MiB. That led to the read window that starts at
2 MiB ([ADR 0037](ADR/0037-read-window-starts-small.md)), which is in the
table above: now near SFTPGo up to fifty downloads, and still 553 MiB
against its 334 MiB with a hundred. What is left is the window itself,
which sssftp keeps in memory and SFTPGo keeps in its temporary file.
Keeping it in a file was considered with the parts of uploads and dropped:
of what a download costs, the window is a third.

**Processor time is not where to look.** With its defaults sssftp used
less of it in every case, so there is no sign of a hot spot that the other
server avoids. What the parts in files add is accounted for above.

**Throughput differs more from one day to another than from one commit
to the next.** The run of 2026-12-24 (`1906bca`) had about a tenth less
than this one and than that of 2026-12-09 (`f0722c6`), for sssftp and for
SFTPGo alike, which did not change: ten downloads made 827 MiB/s then, and
896 and 921 in the other two. So a difference in throughput between two
runs says something only if SFTPGo does not show it too. Memory and
processor time are the same in all three, within what one round differs
from the next.

**The changes since v0.1.2 left the figures of the default where they
were.** Most were to what happens when the storage service fails or an
object is replaced during a transfer: a check after an upload whose answer
was lost, a condition on every read of a download
([ADR 0052](ADR/0052-download-of-one-object.md)), and the login check with
the HTTP client of the server
([ADR 0051](ADR/0051-login-check-with-the-server-settings.md)). None of
them adds a request to a transfer that goes well. The last before this run
lets a tenant have a rate that its reads and writes wait for
([ADR 0057](ADR/0057-rates-of-a-tenant.md)). The load has no tenant, and a
connection without one pays a comparison with nil for each read and write:
nothing that shows. What a rate costs a transfer that is within it was not
measured.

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
  as the transfers in progress, or for sssftp as the parts in flight, and
  are served from the page cache while memory lasts. Whether that is
  cheaper than memory depends on the machine.
- What the parts in files cost on a slow disk, or under a memory limit of
  a container, which counts the page cache. This disk wrote faster than
  the uploads came in.
