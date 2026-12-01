# 0024: No waiting for an upload that is being closed

- Status: Accepted
- Date: 2026-12-01

## Context

An object exists only after its file is closed, and the close can take long (ADR 0007). sshfs closes files in the background. It was assumed that a request following a write through sshfs, such as a rename, could reach the gateway while the close was still completing the upload, find no object, and fail. The plan was to make such requests wait for the close.

Looking into it showed two things.

The requests of a session are not handled concurrently, except reads and writes. The SFTP library gives everything else, closes included, to a single worker in the order it arrived. A rename that follows a close cannot start before the close has returned.

A request that arrives before the close, while the file is still open, cannot wait for it either: the close is behind it in the same queue.

A scenario was added to the client compatibility run that renames files through sshfs the moment they are written: a hundred small files, one of several multipart parts, and a hundred written and renamed within one process. It passes on both backends.

## Decision

Do not add waiting. Keep the scenario as a regression test, and correct the documents that described the failure.

Refuse a rename or a removal of a file that the same connection has open for writing, and a rename onto one. Until then the outcome depended on what was there before the upload: for a new file a rename failed, but a removal reported success and the close stored the file all the same; for a file replacing another, both acted on the old object.

## Consequences

- No mechanism for waiting is added, so nothing new can block the single worker of a session. The gateway does change in one way: it keeps track of every open upload of a path, to refuse the rename and the removal.
- The behavior depends on the SFTP library handling non-transfer requests in order. An update that changed this would be caught by the scenario.
- Renaming or removing a file that is still open for writing on the same connection is refused with a message that says why. Supporting it would mean applying the rename when the file is closed, which was not needed by any client tested.
- Another connection is not refused: it sees the state before the upload, as it does for everything else.
- Two sessions on one connection are independent queues. A rename in one session of a file being closed in another can still fail. No client tested works this way.
