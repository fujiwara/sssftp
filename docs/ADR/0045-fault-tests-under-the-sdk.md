# 0045: Fault tests that inject failures under the SDK

- Status: Accepted
- Date: 2026-12-17

## Context

What the gateway does when the storage service fails was tested in two places. The scenario tests ([ADR 0040](0040-scenario-tests-for-concurrent-logic.md)) give the upload, the download and the copy in parts a fake of the S3 client that fails calls. The chaos run cuts SFTP connections and restarts the server in front of a storage server that works.

Neither has the AWS SDK between the gateway and a failure. A fake of the client's interface answers a call once: the SDK's retries, and what a second attempt meets on a storage service that has already done the first, are not there. Those are the cases in which a gateway reports the wrong thing: a request that was carried out and whose answer was lost, an error inside a 200, an answer that is cut off.

## Decision

Inject failures into the HTTP requests of the S3 clients, under the SDK, in the integration tests, with [s3fault](https://github.com/fujiwara/s3fault). Its `Transport` is put between the S3 clients of a `Server` and the HTTP client they share, through `Server.ConfigureS3`. A request that is let through goes to the storage server of the integration tests as it always does.

Two kinds of test use it:

1. **Tests of one failure** (`fault_test.go`): a fault on the requests of one operation, and what the client of the gateway and the storage server see afterwards.
2. **All integration tests under a fault**: with `SSSFTP_TEST_S3_FAULT` set, the first attempt of every call to the storage service meets that fault, and the second passes. A fault of that kind must not be noticed, so the tests have to pass as they are. `conn-error` runs in CI.

## Consequences

- The retries of the SDK are part of what is tested, on both backends, whose answers to a repeated request differ.
- s3fault is a dependency of the tests only. It imports the standard library, so it brings no module with it.
- `lost-reply` for all tests does not pass: it found that a completed upload is reported as failed when the storage service answers a repeated completion with `NoSuchUpload` ([#88](https://github.com/fujiwara/sssftp/issues/88)), and that a multipart upload whose start was answered into the void is left behind ([#89](https://github.com/fujiwara/sssftp/issues/89)). It is run by hand until those are settled.
- The login with an access key is not reached: `VerifyByListBuckets` makes its S3 client without `ConfigureS3`.
- A fault is per request. A connection that stalls in the middle of a body is still tested where the stall timeout is, with a listener of the test's own.
- Rejected: a proxy between the gateway and the storage server (toxiproxy, or s3fault's own handler). It knows connections and bytes, or needs a process of its own, where a test wants to say "the second `UploadPart` of this key". It remains the way to put faults into the chaos run, which is not done yet.
- Rejected: more failures in the fakes of the scenario tests. They stay as they are, for the orders of events; they cannot show what the SDK does.
