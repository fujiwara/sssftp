# Coming from AWS Transfer Family

sssftp follows AWS Transfer Family for SFTP with Amazon S3 storage where it can: the paths are those of its PATH home directory type, and most limits are the same. This page is for users and operators who know Transfer Family: what is the same, what differs, and which of the client settings AWS recommends are needed here.

It compares with what AWS documents in [Transferring files over a server endpoint using a client](https://docs.aws.amazon.com/transfer/latest/userguide/transfer-file.html) and in the [Transfer Family quotas](https://docs.aws.amazon.com/general/latest/gr/transfer-service.html), as read on 2026-12-01, and where it says "observed", with what a real server did on 2026-12-02 ([verify/aws-transfer-family](../verify/aws-transfer-family/README.md)). Only SFTP with S3 storage is compared. The reasons for the differences that were chosen are in [ADR 0034](ADR/0034-differences-from-aws-transfer-family.md).

## The same

| Topic | Both |
|---|---|
| Protocol | SFTP version 3 |
| SCP | The SCP protocol is not served. OpenSSH `scp` 9.0 or later works, since it uses SFTP. AWS needs a setting of the server for it, see below |
| Paths | `/<bucket>/<key>` |
| SFTP sessions on one connection | 10 |
| Idle connections | Closed after 30 minutes. The reference server of sssftp closes them after 10 by default |
| `rename` of a directory | Not supported |
| `rmdir` | Empty directories only |
| Symbolic links | Not supported |
| Resuming or appending to an upload | Not supported |

## Different

| Topic | AWS Transfer Family | sssftp |
|---|---|---|
| Changing permissions, owner or times of a file (SETSTAT) | An error, unless the server is set to `SetStatOption=ENABLE_NO_OP` | Always accepted and ignored. There is no setting |
| An upload whose connection is lost | The part that was received is stored as an object | Nothing is stored, and an object that was there before stays as it was |
| When an uploaded file can be seen | Not documented. Observed: when the upload has ended. During it, neither another SFTP session nor S3 had the file | When the client has closed it. Until then it cannot be read or listed by anyone, the connection that writes it included: a read gets the object that was there before, or fails for a new file. The one exception is `stat` on the connection that writes it, which reports the file with the size written so far |
| `rename` onto an existing file | Not supported. Observed: the plain rename fails and leaves both files as they were, and the `posix-rename@openssh.com` extension is not supported (the server announces no extensions) | The plain rename is refused. The `posix-rename@openssh.com` extension, which sshfs and rclone use, replaces the file |
| `rename` of a file larger than 5 GiB | Not documented. Observed: works. A file of 5.5 GiB was renamed in 12 seconds, about as fast as one of 4.5 GiB | Fails by default. Works up to the size the deployment allows (`Server.MaxRenameSize`): the file is then copied in parts on the storage service, and the client waits for as long as that takes |
| Largest file | 5 TB | About 78 GiB with the default parts of 8 MiB. More when the deployment sets larger parts (`Server.PartSize`): the gateway sends up to 10,000 parts of up to 5 GiB each, so the limit is then the largest object the storage service accepts |
| Files and directories open at once on one connection | Not documented | 32 by default |
| Connections to one server | 10,000 sessions | No limit unless the deployment sets one |
| A client that does not respond at all | Disconnected after 300 seconds | No separate timeout; the idle timeout closes it |
| Metadata of uploaded objects | `x-amz-meta-user-agent` and `x-amz-meta-user-agent-id`, which names the user | None. Who stored an object is in the audit events of the gateway |
| Directories | "Optimized directories" is a setting of the server | One way of listing only; there is nothing to set |

## The client settings AWS recommends

| Client | AWS says | Here |
|---|---|---|
| Any | Turn off the use of several connections for one transfer: large uploads can fail in unpredictable ways, leave multipart uploads behind, and corrupt data silently | An upload must come over one connection, in one piece. A part of a file that is written from somewhere other than its beginning is refused with an error, and what is stored is never a mixture. Downloads over several connections work (tried with `lftp pget` and with rclone's multi-thread downloads) |
| WinSCP | Turn off "Enable transfer resume/transfer to temporary filename" | Recommended here too. It works when left on, at the price of a copy on the storage service for every file, and fails for files above 5 GiB unless the deployment allows larger renames. See [clients.md](clients.md) |
| WinSCP | Turn off "Set permissions" and "Preserve timestamp", or set `SetStatOption` | Not needed. The requests are accepted and ignored, so the times and permissions are not kept either |
| OpenSSH `scp` | Version 9.0 or later, and a server set to use S3 optimized directory access | Version 9.0 or later. Nothing has to be set on the server |
| Perl `Net::SFTP::Foreign` before 1.92.02 | `queue_size => 1` | Version 1.93 works with its default queue size. Earlier versions were not tried |
| LFTP | Large downloads can fail because of packets out of order | Not seen: downloads and uploads of 300 MiB work |

## What to check when moving

- **Scripts that rely on partial files.** An interrupted upload stores nothing here. For a new file there is then no object. For a file that replaces one, the object that was there before is still there, whole and unchanged. A script that looked for a partial object, or compared sizes to detect one as AWS advises, finds nothing or the old file, and must not take the old file for the new one: its time and size are those of the earlier upload.
- **Tools that set times or permissions and check the result.** Both are ignored without an error. The time of a file is the time it was stored.
- **Renames of files above 5 GiB.** They work on Transfer Family. Here they fail unless the operator has allowed the size, and take time in proportion to it. That includes uploads by clients that write to a temporary name and rename, WinSCP and rclone by default: see [clients.md](clients.md) for the setting that avoids it.
- **Files above 78 GiB.** They need a deployment with larger parts. Ask the operator, or see [design/upload.md](design/upload.md) for `Server.PartSize`.
- **Many files open at once.** A client set to transfer more than 32 files in parallel on one connection gets errors for the ones past the limit.
- **Consumers of the object metadata.** Anything that read `x-amz-meta-user-agent-id` to learn who uploaded an object has to use the audit events instead.
