# Using SFTP clients with sssftp

What works with which client. It is drawn from the
[client compatibility run](../clients/README.md), which runs each client
below through the same scenarios: a small file, a file of several
multipart parts, overwriting a file, renaming, directories, a directory
tree, a listing of more than a thousand entries, and names with spaces,
non-ASCII characters and `+`. What a client does outside those is not
covered here.

The run's backend is versitygw.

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
