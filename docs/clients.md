# Using SFTP clients with sssftp

What works with which client. It is drawn from the
[client compatibility run](../clients/README.md), which runs each client
below through the same scenarios: a small file, a file of several
multipart parts, overwriting a file, renaming, directories, a directory
tree, a listing of more than a thousand entries, names with spaces,
non-ASCII characters and `+`, and resuming an upload. What a client does outside those is not
covered here.

The run has two backends, versitygw and s3rp. The results are the same
on both.

## Clients

| Client | SSH and SFTP implementation | Login in the run |
|---|---|---|
| OpenSSH `sftp` | OpenSSH | public key |
| OpenSSH `scp` | OpenSSH (SFTP protocol) | public key |
| rclone (`sftp` backend) | Go: `x/crypto/ssh`, `pkg/sftp` | password |
| lftp | its own SFTP, over an `ssh` it runs | public key |
| curl | libssh2 | password |
| Paramiko | Paramiko (Python) | password |
| PuTTY `psftp` | PuTTY | password |
| sshfs | its own SFTP, over an `ssh` it runs, through FUSE | public key |
| WinSCP | PuTTY's SSH, its own SFTP | password |

All of them pass every scenario they have the commands for, with their
default settings, except resuming an upload, which the gateway does not
support ([below](#resuming-an-upload)). WinSCP and rclone work better with one setting changed
([below](#winscp-and-rclone-turn-off-uploads-to-a-temporary-name)), and rclone has one that must stay at its default
([below](#rclone-leave-the-chunk-size-at-32k)). `scp` only copies, and curl has no recursive upload.
sshfs passes with one thing to know, [below](#sshfs-a-file-is-stored-after-the-program-that-wrote-it-returns).

## WinSCP and rclone: turn off uploads to a temporary name

Both clients upload a file to a temporary name and rename it when it is
complete: WinSCP for files larger than 100 KB (`<name>.filepart`), rclone
for every file (`<name>.<random>.partial`). On a filesystem a rename costs
nothing. Here the files are objects, and a rename is a server-side copy
followed by a delete:

- every such upload is stored twice for a moment and costs a copy,
- the copy takes time in proportion to the size of the file, after the
  upload itself, and
- a file larger than 5 GiB cannot be renamed at all unless the deployment
  allows that size, so its upload fails at the very end, and where it is
  allowed, the copy of such a file takes minutes or more, during which
  the client waits.

The temporary name buys less here than on a filesystem. Its main purpose
is that nobody sees a half-written file, and the gateway already stores a
file only when it is closed: an upload that is cut off by a lost
connection leaves nothing behind and the previous file as it was.

One protection is given up with it. The gateway cannot tell a file that
the client closed because it was complete from one that the client closed
because it gave up, for example when it could not read the rest of the
local file or the user canceled the transfer. Either way the close stores
what was received. Under a temporary name that is a leftover to delete.
Under the final name it replaces the previous file with an incomplete
one, even if the client then removes it. Where an existing file must
never be lost to a failed upload, keep the temporary name for files up to
5 GiB (or up to what the deployment allows to be renamed), or upload
under a name of your own and rename.

Turn it off:

| Client | Setting |
|---|---|
| WinSCP | Preferences > Transfer > Endurance > "Enable transfer resume/transfer to temporary filename for": **Disable**. In a script, `put -resumesupport=off` |
| rclone | `--inplace`, or `RCLONE_INPLACE=true` |

With the setting, each client writes the file under its final name and
sends no rename, at the price described above. The compatibility run has both clients with and without
it (`winscp-direct`, `rclone-inplace`).

AWS Transfer Family gives the same advice for WinSCP with Amazon S3
storage, for the same reasons.

With rclone, the S3 backend is the better choice where the user has S3
credentials: it speaks to the storage directly.

## rclone: leave the chunk size at 32k

The gateway answers a read with at most 32 KiB, whatever the client asked
for. The protocol allows a short answer, and a client is meant to ask
again for the rest: OpenSSH's `sftp` does, also when told to ask for more
(`-B`).

rclone with `--sftp-chunk-size` above its default of `32k` does not. Its
SFTP library (`pkg/sftp`) takes the short answer as the end of the file,
and the download fails with "corrupted on transfer: sizes differ".
rclone notices and keeps nothing, so no wrong file is left. Leave the
option at its default, as rclone's own documentation says for servers
other than OpenSSH. Uploads are not affected.

Other programs that use `pkg/sftp` as their client with a larger packet
size (`MaxPacketUnchecked`) can be worse off: the library can hand back a
part of the file without an error
([pkg/sftp#658](https://github.com/pkg/sftp/issues/658),
[#677](https://github.com/pkg/sftp/issues/677)). A correction is under
review there. Until it is released, such a program must use the default
packet size of 32 KiB with the gateway, or check the size of what it
downloaded.

The limit is that of the SFTP library the gateway is built on, and other
servers built on it (SFTPGo, MinIO, `rclone serve sftp`) have the same.
The gateway keeps it: larger requests would arrive further out of order
than it keeps data for, and each would then cost a request to the storage
service ([ADR 0036](ADR/0036-read-window-is-a-ring.md)).

## Resuming an upload

The gateway does not support resuming or appending: a file is always
uploaded whole ([design](design/upload.md)). What a client's resume
command does about that differs, and one of them does not say that it
failed. The compatibility run stores the first half of a file and asks
each client to resume its upload.

| Client | Command | What happens |
|---|---|---|
| OpenSSH `sftp` | `reput` | Fails: "Operation unsupported". The file is opened for appending, which the gateway refuses |
| Paramiko | a file opened with mode `a` | Fails in the same way |
| lftp | `put -c` | Fails: "file has a gap (resume and append are not supported)". It writes from where it resumes, and the gateway refuses the file when it is closed |
| curl | `-C -` | **Exits with 0, and the file is not changed.** It writes from where it resumes like lftp, and does not report that the close failed |
| sshfs | a program that writes at the end of the file | **The program is told nothing, and the file is not changed.** The mount closes files in the background, so the failure of the close reaches nobody |
| WinSCP | `put -resume` | Works: it uploads the whole file again |
| PuTTY `psftp` | `reput` | Works: "restarting at file position 0", it uploads the whole file again |

After a resume that failed, the part that was stored is still there,
unchanged. The answer in every case is to upload the file again from the
start.

With curl, do not use `-C -` against the gateway: there is no way to tell
from its exit code that nothing was uploaded. The same goes for programs
that append to files or continue them through an sshfs mount.

rclone and `scp` have no resume.

## sshfs: a file is stored after the program that wrote it returns

With every other client, an upload is complete when the client reports
success. Through an sshfs mount it is not: FUSE closes a file in the
background, so `cp` returns once the data has been sent, and the SFTP
close that completes the upload in S3 happens afterwards.

- The object appears in S3 a moment after the program returns: for a
  large file, the time S3 takes to complete the multipart upload.
- A failure at that point is not reported to the program that wrote the
  file.
- An operation on the file right after writing it, such as a rename, is
  not affected. The gateway handles the requests of a session other than
  reads and writes one after the other, so a rename that follows a close
  waits for the close to complete the upload. The compatibility run
  renames files through sshfs as soon as they are written, some hundred
  times, without a failure.

This is how sshfs works with any server. It matters more here because
the object does not exist at all until the close. The compatibility run
waits for the object after each write through sshfs, before it looks for
it in the backend.

What is refused, with any client, is renaming or removing a file that the
same connection still has open for writing: until the close, its object
does not exist, or is still the one about to be replaced.

## Old clients

The gateway does not offer the SHA-1 algorithms `diffie-hellman-group14-sha1`
(key exchange), `hmac-sha1-96` (MAC) and `ssh-rsa` (signature, of a user's
key or of an RSA host key).
Every client above connects without them. A client that has nothing newer,
which means a very old one, fails to connect, usually with a message that
no matching algorithm was found. A
deployment can offer them again (`-legacy-algorithms` in the reference
server). RSA keys themselves are not affected: they sign with SHA-2.

## Many files at once

A connection may have 32 files and directories open at once by default.
The clients above open a few: rclone four with its default of
`--transfers 4`. A client told to do more in parallel than the server
allows, or a program that keeps many files open on an sshfs mount, gets a
failure for the opens past the limit ("too many open files on this
connection"). A deployment can also limit the uploads of the whole
server and what each of its tenants may have in use; an open past such a
limit fails with a message that names it, such as "too many uploads in
progress for the tenant", and can be tried again.

## Idle connections

A deployment can close a connection on which no SFTP request has been
served for some time (ten minutes in the reference server). SSH keepalive
messages, such as OpenSSH's `ServerAliveInterval`, do not count as
requests. A mount or a session left idle is therefore disconnected; sshfs
reconnects with `-o reconnect`.

## What clients do that the gateway had to allow for

These are not things to configure. They are why the gateway behaves as it
does.

- **Uploading to a temporary name.** rclone uploads every file to a
  temporary name and renames it, and WinSCP does so for a large file
  (`<name>.filepart`). That works, at the cost of a copy, up to 5 GiB,
  or up to the size the deployment allows to be renamed.
  It is better turned off
  ([above](#winscp-and-rclone-turn-off-uploads-to-a-temporary-name)).
- **Setting times and permissions after an upload.** OpenSSH, lftp, rclone
  and WinSCP send `setstat` after writing a file. The gateway accepts and
  ignores it.
- **The exit status of the session.** `scp` runs `ssh` as a subprocess and
  reports failure when the session ends without an exit status, even
  after a transfer that succeeded. The gateway sends one.
- **Stat of a file that was just created.** sshfs stats a file right after
  creating it, before any data is written, and `cp` fails if the file is
  reported missing. The object does not exist in S3 until the file is
  closed, so the gateway answers from what it knows of the upload.
- **Opening for reading and writing to upload.** Some client libraries
  open a file read-write just to write it. The gateway treats that as
  write-only.

## What does not work with any client

These are limits of the gateway, not of a client. See the
[design](design/README.md).

- Resuming or appending to an upload
  ([above](#resuming-an-upload)).
- Renaming a file larger than 5 GiB, which is also what an upload to a
  temporary name ends with, unless the deployment allows a larger size.
- Renaming a directory.
- Symbolic links.
