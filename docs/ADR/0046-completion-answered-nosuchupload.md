# 0046: A completion that is answered NoSuchUpload is checked against the object

- Status: Accepted
- Date: 2026-12-17

## Context

When the answer to `CompleteMultipartUpload` is lost, the SDK sends the request again. AWS S3 answers the repeated request as it answered the first. Other storage services answer `404 NoSuchUpload`, since the upload is gone: it has been completed. s3rp is one of them.

The gateway took that for a failure. The close of an upload was answered "no such file" while the file was stored, whole. A rename above the size of one copy reported a failure after its destination had been written. The fault tests found this ([ADR 0045](0045-fault-tests-under-the-sdk.md), [#88](https://github.com/fujiwara/sssftp/issues/88)).

`NoSuchUpload` is also the answer when the upload was aborted, by a lifecycle rule or by someone else. The answer alone does not say which.

## Decision

When a completion is answered `NoSuchUpload`, look at the object with `HeadObject`. The completion has succeeded if the object has the size that was uploaded and the ETag that a multipart upload of these parts makes: the MD5 of the MD5s of the parts, and their number. It has failed otherwise.

This holds for the upload of a file and for the copy in parts of a rename.

A completion that failed this way is reported as a failure, not as "no such file": it is not the file that is missing.

## Consequences

- An upload whose completion was carried out is reported as stored, on storage services that do not repeat their answer.
- The check is content: an object with that ETag has these parts. If someone else stored the very same parts under the key meanwhile, the file the client sent is there all the same, and success is the right answer.
- It costs nothing unless the completion is answered `NoSuchUpload`: the ETag is computed from the ETags of the parts, which the storage service gave, not from the data.
- Where the ETag of a part is not an MD5, as with some kinds of server-side encryption, or the storage service makes the ETag of the object another way, the object is not recognized and the completion is reported as failed, as before. AWS S3, versitygw and s3rp make it this way. The same holds for a gateway that runs in the FIPS 140 mode of Go, where MD5 may not be used: the ETag is not computed there.
- Rejected: taking any object of the right size for the upload. An older file of the same size would pass for the new one.
- Rejected: a `HeadObject` before the completion, to compare with afterwards. It is a call more for every multipart upload, and tells less than the ETag.
- Rejected: leaving it to the storage service. s3rp could answer as AWS does, but the gateway is for storage services in general.
