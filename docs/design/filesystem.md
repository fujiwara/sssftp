# Filesystem mapping

## Path namespace

Paths follow the PATH home directory type of AWS Transfer Family.

| SFTP path | Meaning |
|---|---|
| `/` | The list of buckets visible to the user (ListBuckets) |
| `/<bucket>` | A bucket, shown as a directory |
| `/<bucket>/<key>` | An object, or a directory if `<key>/` is a prefix |

- The initial directory after login is `Session.HomeDirectory`.
- Users are not confined to the home directory. What they can reach is decided by their S3 credentials.
- Paths are cleaned before resolution, so `..` cannot produce anything outside this namespace.

### A home directory that is not there

A login does not depend on the home directory. A user whose home directory does not exist, is a file, or is out of reach of the user's credentials is logged in all the same, and then gets "no such file" for every relative path.

To make that visible, the gateway checks the home directory after each login, in the background. When something is wrong with it, it logs a warning and emits a `home_unavailable` event with the path and the reason. A home directory of `/` is not checked: it is always there.

The check costs one or two requests to S3 per login. `Server.DisableHomeDirectoryCheck` turns it off. See [ADR 0025](../ADR/0025-home-directory-check-warns.md).

### Path resolver

Translating an SFTP path into a bucket and key is a separate layer between the SFTP handlers and the S3 calls. LOGICAL-style mappings (an entry path mapped to a target `/bucket/prefix`, used for chroot and virtual directories) will be added in this layer, driven by extra fields in `Session`. The handlers and the S3 backend do not need to change for that.

## Directories

S3 has no directories. sssftp presents them as follows.

- A directory exists if at least one object key starts with `<path>/`.
- An empty directory is represented by a zero-byte marker object whose key ends with `/`. This is the convention used by the AWS console and AWS Transfer Family.
- Marker objects are not shown as entries in listings.

## Operations

| SFTP operation | S3 mapping |
|---|---|
| List directory | ListObjectsV2 with delimiter `/`. Common prefixes become directories, objects become files. Paginated |
| Stat | A file being written on the same connection is reported from memory ([ADR 0016](../ADR/0016-stat-of-a-file-being-written.md)). Otherwise HeadObject, and if not found, ListObjectsV2 on `<key>/` with one result to detect a directory |
| Read | GetObject with a range. See below |
| Write | Multipart upload. See [upload.md](upload.md) |
| Remove file | DeleteObject |
| Mkdir | PutObject of the marker `<key>/`. Fails directly under `/` (no bucket creation) |
| Rmdir | DeleteObject of the marker. Fails if the directory contains anything else. Fails directly under `/` (no bucket deletion) |
| Rename file | CopyObject, then DeleteObject of the source |
| Rename directory | Not supported, returns an error |
| Setstat (chmod, chown, utimes, truncate) | Does nothing and returns success |
| Symlink, readlink, hard link | Not supported, returns an error |

### Rename

- Not atomic. If the delete fails after the copy, both objects exist.
- Plain SFTP rename fails when the destination exists. `posix-rename@openssh.com` overwrites it. See [ADR 0012](../ADR/0012-rename-onto-existing-file.md).
- The source and destination can be in different buckets.
- Up to 5 GiB the copy is one CopyObject. A larger object cannot be copied that way. By default renaming one returns an error; a deployment can allow it up to a size it chooses (`Server.MaxRenameSize`). The object is then copied as a multipart upload whose parts the storage service copies, 256 MiB each and four at a time, on the condition that the object is not replaced meanwhile, and with its content type and metadata. No data passes through the gateway, but the request is answered only when the copy is complete, which takes time in proportion to the size. While it runs it counts as an open file of the connection, so that `Shutdown` waits for it, and it is aborted when the connection ends. A completion that is answered `NoSuchUpload` is checked against the object, as for an upload ([ADR 0046](../ADR/0046-completion-answered-nosuchupload.md)). See [ADR 0039](../ADR/0039-rename-above-5-gib-up-to-a-limit.md).
- The clients that rename large files are the ones that upload to a temporary name, and they can be told not to ([clients.md](../clients.md#winscp-and-rclone-turn-off-uploads-to-a-temporary-name)).
- Directory rename would have to copy and delete every object under the prefix, with time proportional to the object count and a half-moved result on failure. It is rejected instead.

### Setstat

Many clients set permissions or modification time after an upload. Returning an error would make them report the transfer as failed, so the request is accepted and ignored.

## File attributes

| Attribute | Value |
|---|---|
| Size | Object size. 0 for directories |
| Modification time | Object LastModified. Bucket creation date for buckets in the listing of `/`. The Unix epoch for other directories, which have no time in S3 |
| Mode | Regular file `0644`, directory `0755` |
| Owner | uid and gid 0 |

## Reads

SFTP clients read a file as many small requests, often several in parallel and slightly out of order. Issuing one GetObject per request would be slow and costly.

- An open file keeps one ranged GetObject stream and a window of the data most recently read from it, in one buffer that lasts as long as the file is open. The buffer is a ring, in which the newest data overwrites the oldest. It starts at 64 KiB and doubles as the file is read, up to the window and room for a request (64 KiB), and to no more than the file. It is larger only if a single request asks for more than 64 KiB, which pkg/sftp does not pass on.
- The window is 2 MiB at first: what OpenSSH and rclone, with 64 requests of 32 KiB outstanding, can be out of order by. A request that is behind it, and that a window of 4 MiB would have held, makes it 4 MiB for the rest of the file, at the cost of one new stream, which is read up to where the old one was. See [ADR 0037](../ADR/0037-read-window-starts-small.md).
- A request inside the window is served from memory. A request up to 4 MiB past the stream position is served by reading the stream forward.
- Any other request (a seek, or a request further out of order than the window) starts a new ranged GetObject. The number of streams a read took is told to the observer.
- Every stream is asked for on the condition that the object is still the one that was there when the file was opened (`If-Match` with its ETag). A file that is replaced while it is read fails the read that needs a new stream, so that a download is never of two objects. See [ADR 0052](../ADR/0052-download-of-one-object.md).
- A stream that breaks, because the connection to the storage service is lost, is opened again where it had got to, up to twice for one request of the client, and the buffer stays. Not when the stall timeout ended it, nor when the client is gone. See [ADR 0050](../ADR/0050-resume-a-broken-download-stream.md).
- The window is as large as it is because of clients, which send many requests at once, from several threads, or fetch ahead: OpenSSH and rclone are up to 2 MiB out of order, paramiko 3 MiB. A window too small for a client costs it a GetObject for many of its requests. See [ADR 0036](../ADR/0036-read-window-is-a-ring.md).
- A new stream starts 512 KiB before the requested offset, because the first request to arrive is often not the one with the lowest offset.
- The size is taken from HeadObject when the file is opened. A missing object is reported at open.

A file opened for both reading and writing is treated as opened for writing. Reading from it fails. See [ADR 0011](../ADR/0011-read-write-open-is-write-only.md).
