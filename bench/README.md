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
   (`VmHWM` in `/proc/<pid>/status`) gives the memory.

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

## What it does not show

- A connection with several files open at once.
- Slow clients or a slow storage service: everything is on one machine.
- Memory over hours, which a leak would need.
