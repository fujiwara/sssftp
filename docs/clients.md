# Using SFTP clients with sssftp

What works with which client. It is drawn from the
[client compatibility run](../clients/README.md), which runs each client
below through the same scenarios: a small file, a file of several
multipart parts, overwriting a file, renaming, directories, a directory
tree, a listing of more than a thousand entries, and names with spaces,
non-ASCII characters and `+`. What a client does outside those is not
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
default settings. `scp` only copies, and curl has no recursive upload.
sshfs passes with one thing to know, [below](#sshfs-a-file-is-stored-after-the-program-that-wrote-it-returns).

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
  (`<name>.filepart`). The rename is a server-side copy and a delete in
  S3, so such an upload costs a copy of the object.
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

- Resuming or appending to an upload (`reput` in OpenSSH, `put -c` in
  lftp, `-C -` in curl, WinSCP's resume of an interrupted transfer).
- Renaming a directory.
- Symbolic links.
