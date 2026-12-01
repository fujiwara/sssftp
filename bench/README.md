# Load test

Runs many SFTP transfers at once against the reference server in front of a
local versitygw, and records how fast they go and how much memory the
gateway uses. What a run showed is in
[docs/load-test.md](../docs/load-test.md).

```console
$ ./bench/run.sh                                        # the default cases
$ CASES="10:64 100:8" ./bench/run.sh                    # connections:MiB per file
$ GATEWAY_FLAGS="-max-connections 20" ./bench/run.sh    # extra flags for the gateway
```

It needs mise (for versitygw and jq) and Go, and disk space for the largest case (connections ×
file size, 1.6 GiB by default). The report is `bench/work/report.md`.

## What a run does

For each case it does two phases, upload and download, each against a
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

## What it does not show

- A connection with several files open at once.
- Slow clients or a slow storage service: everything is on one machine.
- Memory over hours, which a leak would need.
