# 0054: Upload parts can be kept in encrypted files

- Status: Accepted
- Date: 2026-12-21

## Context

An upload holds its parts in memory: the one being filled and those being sent, 8 MiB each by default. Measured, that is 20 to 65 MiB of resident memory per upload, three to ten times what a download costs, and it is what an instance with many uploads runs out of ([load-test.md](../load-test.md)). SFTPGo, which the transfers are measured against ([sftpgo-comparison.md](../sftpgo-comparison.md)), passes transfers through temporary files.

The gateway used no disk, and that was worth something: it runs on a read-only file system, and the data of a tenant is only ever in the memory of the connection it came through. A gateway serves several tenants. Their data readable in files on one disk, where a backup, a snapshot, another process or the remains of a crash can reach it, is not acceptable.

An experiment kept the parts in files, plain and encrypted ([#106](https://github.com/fujiwara/sssftp/issues/106)). Uploads then held between a quarter and a third of the memory. Encryption cost little on top of the files themselves.

For downloads the same was considered and dropped: of the 6 MiB a download costs, 2 MiB are the gateway's buffer, so there is little to gain.

## Decision

- `Server.UploadSpoolDir`, empty by default, is a directory in which the parts of uploads are kept in files. Without it everything is as before.
- The files are always encrypted. There is no setting for plain files.
- The encryption is authenticated: AES-256-GCM over chunks of 64 KiB, each sealed with a random nonce and the number of the chunk. The key is made for one part, kept in memory, and dropped with the part. The length of the part is kept in memory too.
- A file is removed from its directory as soon as it is made, where the system allows that.
- The first megabyte of a file stays in memory, and so does data that arrived out of order.

## Consequences

- With the directory set, an upload costs about as much memory as a download: 6 to 15 MiB where it was 20 to 55. It costs 20 to 40% more processor time, about a fifth of the throughput when ten or more upload at once, a disk with room for part size × (upload concurrency + 1) per upload, and the writes to it ([load-test.md](../load-test.md#upload-parts-in-files)).
- What is on the disk cannot be read by anything but the process, and not by the process either once the part is sent. After a crash there is nothing to read and nothing to clean up: the key is gone, and so is the file, which had no name.
- A file that was changed fails the upload when the part is read, before anything of it is sent as part of the object. Counter mode without authentication was measured too: it is faster in isolation (7 GB/s against 3 to 5 GB/s on one core), which was estimated at about 2% of the processor time of an upload, and not measured in the gateway. It was rejected for that little.
- The page cache holds what was written until the system writes it out. That is memory the system can take back, unlike the heap of the process, but it is counted against a memory limit of a container. How far such a limit can be lowered with the directory set was not measured.
- A directory on tmpfs keeps the parts in memory. The gateway does not check for it.
- Small files do not touch the disk, so the many small uploads that are the common case cost what they did.
- The uploader has two ways to hold a part. The scenario test and the integration suite run with both.
- Rejected: files as the default. It would take away the deployment without a disk, for a gain that only a deployment short of memory needs.
- Rejected: a choice of plain files, for speed. The cost of the encryption is small, and a setting that makes the data of tenants readable on the disk is one that would be switched on.
- Rejected: one key for the process. A key per part costs nothing, and limits what any one key protects to a part for as long as it is in flight.
- Rejected: the window of a download in a file, for the reason above.
