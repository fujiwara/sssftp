# 0047: The multipart upload that a lost answer leaves is not looked for

- Status: Accepted
- Date: 2026-12-17

## Context

When the storage service starts a multipart upload and its answer to `CreateMultipartUpload` is lost, the SDK sends the request again and gets a second upload ID. The gateway uploads to the second one, and completes or aborts it. The first is never aborted: nobody was told its ID. It has no parts. The fault tests found this ([ADR 0045](0045-fault-tests-under-the-sdk.md), [#89](https://github.com/fujiwara/sssftp/issues/89)), and it happens on AWS S3 as on versitygw and s3rp.

The only way to find such an upload is `ListMultipartUploads` for the key.

## Decision

Leave it. The gateway does not list the multipart uploads of a key to abort those it does not know.

The lifecycle rule that expires incomplete multipart uploads, which a deployment needs anyway for a gateway process that is killed, removes this one too.

## Consequences

- "A failed or interrupted upload leaves nothing" has a second exception besides the process that is killed, and so has an upload that succeeded: an upload without parts can stay until the lifecycle rule takes it. It costs nothing while it is there, as it holds no data.
- Rejected: listing the uploads of the key after the upload has ended and aborting the others. An upload of the same key by another writer, through the gateway or not, looks the same and would be aborted with its parts. It is also a call more for every multipart upload, and a permission (`s3:ListBucketMultipartUploads`) that tenants' credentials would have to carry for this alone.
- Rejected: not letting the SDK repeat `CreateMultipartUpload`. A start that failed for a reason that passes would then fail the upload, which happens far more often than a lost answer.
- In the tests, `SSSFTP_TEST_S3_FAULT=lost-reply` does not lose the answer to `CreateMultipartUpload`, since tests that count the uploads left would fail for what is accepted here. `TestS3FaultLostAnswerOfCreateMultipartUpload` shows what is left.
