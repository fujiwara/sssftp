# Load test

Runs many SFTP transfers at once against the reference server in front of a
local versitygw, and records how fast they go and how much memory the
gateway uses. What a run showed is in
[docs/load-test.md](../docs/load-test.md).

```console
$ ./bench/run.sh                         # the default cases
$ CASES="10:64 100:8" ./bench/run.sh     # connections:MiB per file
$ SMALL_CASES="50:200:64" ./bench/run.sh # connections:files of each:KiB per file
$ IDLE_CASES="5000" ./bench/run.sh       # connections that log in and do nothing
$ CHURN_CASES="50:100:64" ./bench/run.sh # workers:connections of each:KiB per file
$ GATEWAY_FLAGS="-idle-timeout 0" ./bench/run.sh    # extra flags for the gateway
$ GATEWAY_ENV="GOGC=400" ./bench/run.sh  # environment of the gateway
$ SERVER=sftpgo ./bench/run.sh           # SFTPGo in place of sssftp
```

A flag that limits connections, such as `-max-connections`, needs cases
that stay within it: a case that asks for more fails.

It needs mise (for versitygw and jq) and Go, and disk space for the largest case (connections ×
files of each × file size, 3.2 GiB by default). The report is `bench/work/report.md`.

## What a run does

First it measures connections that are logged in and do nothing. Then,
for each case, it does two phases, upload and download, each against a
gateway started for that phase:

1. `bench/load` opens the connections, logging in with the access key of
   the backend.
2. Every connection transfers one file at the same time: an upload of
   pseudo-random data made on the fly, or a download of the file the upload
   left, read and thrown away.
3. The time from the first transfer starting to the last one ending gives
   the throughput. The peak resident set size of the gateway process
   (`VmHWM` in `/proc/<pid>/status`) gives the memory. The report also
   has the processor time the gateway used for the transfers, which the
   load program reads from `/proc` when they start and end, and the
   most it held in files it had deleted and kept open, which a server
   that passes transfers through temporary files uses in place of memory.

Uploads are sent with several writes in flight at once, as OpenSSH sends
them, so the gateway reorders them.

The cases of small files run the same two phases, with every connection
transferring its files one after another. What they show is the cost of a
file that is opened, written and closed, many times over.

The churn cases send every file on a connection of its own: a worker logs
in, uploads one file and disconnects, as many times as the case says. For
these the report also has the processor time of the gateway and the number
of its garbage collections, which the gateway prints with
`GODEBUG=gctrace=1`.

A list of cases set to the empty string is left out.

## Comparing with SFTPGo

`SERVER=sftpgo` runs the same cases against
[SFTPGo](https://github.com/drakkan/sftpgo) with its S3 backend, in the
version of `bench/mise.toml`, in place of sssftp: the same machine,
backend, load program, user name and password. It runs in portable mode
with one user whose files are the bucket of the load, bound to the
loopback interface and without its limit of 20 connections from an
address, with its defaults otherwise. `GATEWAY_FLAGS` are then
flags of `sftpgo portable`, such as `--s3-upload-part-size 8`.

`bench/compare.sh` runs three servers, three times in turn (`ROUNDS`):
sssftp, sssftp with the parts of uploads in files (`-upload-spool-dir`
with a directory in `bench/work`), and SFTPGo. It writes
the medians as the tables of
[docs/sftpgo-comparison.md](../docs/sftpgo-comparison.md), which has a run
of it, into `bench/compare/tables.md`, and as its figures into `docs/img/`
(`bench/chart`: SVG files, one for a light and one for a dark page).
`TABLES_ONLY=1` makes both again from the runs that are kept. It takes about ten
minutes. It is to be run after a change that may affect performance, and the
page updated with it ([AGENTS.md](../AGENTS.md)). What to keep in mind when reading the two reports side by side:

- SFTPGo passes every transfer through a temporary file in the user's
  directory, so part of what sssftp holds in memory it holds on disk, and
  in the page cache. The column of temporary files is there for that. It
  is sampled ten times a second, so for transfers of a second or two it
  is less than what was held.
- The defaults differ: SFTPGo sends parts of 5 MiB, sssftp parts of
  8 MiB, both two at a time.
- A login costs each server something else, since SFTPGo checks a
  password it has hashed. Cases of connections that come and go compare
  that, not transfers.

## Chaos run

`bench/chaos.sh` is not about speed. It does to the server what users and
operations do to it at their worst, and then looks at what is left.

```console
$ ./bench/chaos.sh                         # a minute, 16 workers
$ DURATION=600 WORKERS=40 ./bench/chaos.sh  # ten minutes
$ SEED=123 ./bench/chaos.sh                # what the workers did in an earlier run
```

Workers upload, overwrite, download, rename, remove and list files of
their own. One operation in five cuts its connection in the middle of the
transfer, with no word to the server. Every connection sends requests of
another size, since with the usual 32 KiB no request ever lies across the
end of one of the server's buffers. Every twelve seconds
(`RESTART_EVERY`) the server gets a SIGTERM with a shutdown timeout of one
second, less than some transfers take, and is started again, except in
the last quarter of a minute. It allows
fewer connections and uploads than the workers want, so that its limits
are reached all the time. It is built with the race detector.

Each worker keeps a record of what each of its files may be now: after a
transfer that was reported stored, that file; after one that was cut off,
what was there before; after one whose outcome it could not learn, such as
a close whose answer never came, either. At the end:

- every object on the storage service is read, and has to be whole and one
  of the things its file may be; a file that has to be there is;
- no multipart upload is left in progress;
- no server has reported a data race, a panic or a fatal error;
- the last server, after the workers have gone, has the goroutines an idle
  server has and no others. It is sent SIGQUIT for that, which makes a Go
  program write its goroutines and exit.

What it finds depends on what it looks at, so it was tried on a server
with bugs put in on purpose. It reports a lost connection whose data is
stored all the same, an upload that is not aborted, a goroutine left by
every connection, a counter updated without its lock, a read buffer that
does not wrap, and a rename that leaves its source. Two of those it
missed at first: the goroutines, because their dump was summed up wrongly
and two empty lists compared equal, and the read buffer, until the sizes
of the requests varied.

Its first find in the server as it was: a connection to the storage
service left open for a minute and a half after every SFTP connection
([ADR 0041](../docs/ADR/0041-close-storage-connections-with-the-sftp-connection.md)).
The connections that the server now keeps on purpose, to use them again,
are left out of the comparison of goroutines.

A failure prints the seed. The same seed makes the workers choose the same
operations, though not at the same moments, so a problem may need several
runs to show again. The report is `bench/work/chaos/report.md`.

## What it does not show

- A connection with several files open at once.
- Slow clients or a slow storage service: everything is on one machine.
- Memory over hours, which a leak would need.
