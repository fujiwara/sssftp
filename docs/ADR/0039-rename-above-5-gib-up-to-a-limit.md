# 0039: Files above 5 GiB are renamed up to a limit the deployment sets

- Status: Accepted
- Date: 2026-12-02

## Context

A rename is a copy on the storage service followed by a delete, and one CopyObject copies 5 GiB at most. The gateway refused to rename a larger file. The clients that run into this are the ones that upload to a temporary name and rename it, WinSCP and rclone by default: their upload of a large file failed at the very end.

This was left as it was on the belief that AWS Transfer Family has the same limit. It does not: a real server renamed a file of 5.5 GiB in 12 seconds, about as fast as one of 4.5 GiB ([verify/aws-transfer-family](../../verify/aws-transfer-family/README.md)).

A larger object is copied as a multipart upload whose parts the storage service copies (UploadPartCopy). The gateway moves no data and needs no memory for it. What it costs is time. The SFTP request is answered when the copy is complete, and how long that takes is the storage service's affair: Amazon S3 copies about half a gibibyte per second, and the storage services sssftp is meant for are not Amazon S3. At that speed a terabyte takes over half an hour, and at a tenth of it most of a working day, during which the client waits for one answer.

## Decision

- `Server.MaxRenameSize` is the size of the largest file that can be renamed. It is 5 GiB by default, so nothing changes for a deployment that does not set it (`-max-rename-size` in the reference server).
- Up to 5 GiB a rename is one CopyObject as before, whatever the limit. Above, up to the limit, the object is copied in parts of 256 MiB, four at a time, or in larger parts if it would otherwise need more than 10,000.
- The parts are copied on the condition that the object still has the ETag it had when its size was read, so an object replaced during the copy fails the rename instead of being mixed.
- The new object gets the content type, the other content headers, the expiry and the metadata of the old one, which CopyObject carries over by itself and a multipart upload does not.
- If a part fails, the multipart upload is aborted and the destination is as it was. The source is deleted only when the copy is complete.
- The copy ends when the connection does, or when a `Shutdown` stops waiting, and is aborted then. So does the delete of the source that follows it: if the connection ends in between, both names exist. The context of an SFTP request is not enough for that: it is done only after the session has ended, which waits for the request. A rename up to 5 GiB is left as it was, one call that the storage service completes or does not.
- The limit is checked again on the object that is copied, which is the one the condition on the ETag holds for: it can have been replaced by a larger one since the rename looked.
- While a copy in parts runs it counts as an open file of its connection.
- A file above the limit is refused with an error that names the limit.

## Consequences

- A deployment decides how long a rename may take by how large a file may be, with its own storage service in mind: the gateway cannot know the speed.
- WinSCP and rclone can upload files above 5 GiB with their defaults, where the deployment allows the size. The copy still costs time and storage for a moment, so turning the temporary name off stays the better advice.
- The client waits without any sign of progress. A client with a timeout for answers shorter than the copy reports a failure while the copy goes on and completes. That was already so for a CopyObject of several gigabytes, and gets worse with the size. It is a reason to set the limit low rather than high.
- Counting as an open file does three things: `Shutdown` waits for the copy as for a transfer, a connection that is being drained does not start one, and `MaxOpenFiles` and the tenant's limit on open files bound how many run at once. A rename can therefore be refused with "too many open files", where a rename up to 5 GiB cannot.
- A part is a call that carries no data, so nothing moves on its connection until the storage service answers. A storage service that takes longer than the stall timeout (5 minutes by default) for 256 MiB, under 1 MiB/s, fails the copy.
- A copy that is cut off and whose abort fails leaves parts behind, like an upload. The lifecycle rule that expires incomplete multipart uploads covers it.
- Tags and the storage class of the object are not carried over by a copy in parts. The gateway sets neither, so only objects written by other means are affected.
- A rename is still not atomic, and with a long copy the time in which both names exist is longer.
- Rejected: no limit, as on AWS Transfer Family. On a slow storage service a single request could then hold a connection for hours, by the choice of the client.
- Rejected: answering at once and copying in the background. SFTP has no way to tell the client later that a rename failed.
