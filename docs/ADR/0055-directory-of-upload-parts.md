# 0055: The directory of upload parts is the gateway's own

- Status: Accepted
- Date: 2026-12-24

## Context

`Server.UploadSpoolDir` names the directory in which the parts of uploads are kept in encrypted files ([ADR 0054](0054-upload-parts-in-encrypted-files.md)). `Serve` failed if the directory was not there, and did not look at who can use it.

The parts cannot be read or changed unnoticed by anyone who can use the directory: they are encrypted and authenticated with keys in memory. What is left for others to do in a directory that is open to them is little. Where a file could not be removed from the directory when it was made, they see that it is there, how large it is and since when. And they can fill the disk, which fails uploads.

## Decision

- `Serve` makes the directory, and those above it, if it is not there, with mode 0700.
- If the directory is there and the group or others have any permission on it, `Serve` fails. Its mode is not changed.
- On Windows the mode is not looked at: it says nothing there of who can use a directory.

## Consequences

- A deployment that names a new directory starts, with a directory that only the gateway can use.
- A shared directory such as `/tmp` cannot be named itself. A directory below it can, and is made.
- A directory that someone made with the usual mode of 0755 is refused until its mode is changed. The error names the directory and its mode.
- The check is of the mode of the directory itself. Access lists, the directories above it and who its owner is are not looked at.
- Rejected: a warning for an open directory. All it would keep working is a shared directory named directly, and a warning in a log is easily not read.
- Rejected: setting the mode of a directory that is there. It is not the gateway's to change, and other things may be using it.
