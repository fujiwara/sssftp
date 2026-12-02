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

A run of both is in
[docs/sftpgo-comparison.md](../docs/sftpgo-comparison.md). What to keep in mind when reading the two reports side by side:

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

## What it does not show

- A connection with several files open at once.
- Slow clients or a slow storage service: everything is on one machine.
- Memory over hours, which a leak would need.
