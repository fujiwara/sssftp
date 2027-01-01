# Testing

## Layers

| Layer | What it covers | Needs a storage server |
|---|---|---|
| Unit tests | Path resolver, upload reordering and part assembly, read window | No |
| Scenario tests | What runs concurrently, in orders and with failures nobody wrote down. See [below](#scenario-tests) | No |
| Spec of the upload | Every order of the writes, the answers of the storage service, a lost connection and the close, in a model; and the uploader against that model. See [below](#spec-of-the-upload) | No |
| Integration tests | A real `sssftp.Server` on a local port, driven by the `github.com/pkg/sftp` client, against an S3-compatible server | Yes |
| Fault tests | The same server and storage server, with failures put into the HTTP requests of the S3 clients: a request that is lost, an answer that is lost, an error, a body that is cut off. See [below](#fault-tests) | Yes |
| Client compatibility run | The reference server, driven by real SFTP client programs. See [below](#client-compatibility-run) | Yes |
| Load test | Throughput and memory of the reference server under many transfers at once (`bench/run.sh`). Run by hand; a run is written up in [load-test.md](../load-test.md) | Yes |
| Chaos run | The reference server with connections cut in the middle of transfers and restarts under load, and what is left afterwards (`bench/chaos.sh`). Run by hand. See [below](#chaos-run) | Yes |

The upload logic is tested mostly at the unit level with a fake S3 API, because out-of-order and limit cases are hard to produce reliably through a real client.

## Scenario tests

The logic that runs concurrently is where a test of one case says least: the bug is in an order of events nobody thought of. For that logic a test makes scenarios instead of cases, and checks what must hold after any of them. See [ADR 0040](../ADR/0040-scenario-tests-for-concurrent-logic.md).

- **A scenario** is made from the bytes of an input: the sizes and order of the operations, how many goroutines make them, what the storage service does wrong and when, and when the connection ends.
- **The storage service** is a fake that keeps to the rules of the real one and records every call that breaks them: a part uploaded to an upload that was aborted, an upload completed while a part is still on its way, an abort made with a context that is already done.
- **What must hold** is checked at the end, whatever happened: a file that was reported stored is whole, one that was not has left nothing, a multipart upload ended once, no call is still in flight, and a scenario in which nothing went wrong succeeded.
- **The inputs** come from three places. `go test` runs a few that are written down, and a few thousand made at random, with a seed it prints on failure (`SSSFTP_TEST_SEED` runs it again). Go keeps the result of a test that passed and does not run it again while nothing changed, which would be the same scenarios as last time, that is none: `make test` runs with `-count=1`, and so should a `go test` by hand. `make fuzz` lets Go's fuzzer make new ones, guided by the code they reach, and keeps one that fails under `testdata/fuzz`, where it runs with the other tests from then on.
- **A test that finds nothing** proves little by itself, so each was tried on the code with bugs put in on purpose: an abort left out, a part's failure not looked at, a buffer not copied. The test has to catch them.

| Test | Logic |
|---|---|
| `FuzzUploader`, `TestUploaderRandomScenarios` | An upload: writes out of order from several goroutines, parts in flight, failures, a lost connection |
| `FuzzReader`, `TestReaderRandomScenarios` | A download: reads in order, out of order within and beyond the window, with parts left out, from several goroutines, over streams that give their data in pieces and fail. With the window and the buffer scaled down to bytes, so that a file of a few kilobytes wraps the ring many times |
| `FuzzCopyLarge`, `TestCopyLargeRandomScenarios` | The copy in parts of a rename: objects from under one part to more than 10,000 parts of the usual size, a storage service that fails, an object replaced while it is copied, a connection that ends during a call or between two |
| `FuzzConnDrain`, `TestConnDrainRandomScenarios` | A connection during a shutdown: opens, closes, replies written, a login and drains at many moments, in virtual time, with the instant it is closed compared with a model |

### Virtual time

What depends on time is tested with `testing/synctest`: inside its bubble a timer fires when the test has slept that long, at once and exactly then. So the tests of a draining connection assert the instant it is closed, to the microsecond: a tenth of a second after its last file was closed, later for every reply written meanwhile, no later than a second after it began to wait. The tests of the idle timeout let a request take three hours, and those of `Shutdown` wait two minutes for a transfer, in no time. A goroutine that is left when the test ends, such as a watcher that outlives its connection, fails it.

Two things to know when writing such a test. A mutex is not something the bubble waits for, so a test that deadlocks on one hangs instead of failing. And an event at the very instant a timer fires comes after the timer only if the test has waited for the bubble to settle (`synctest.Wait`) after its sleep, which the scenarios do before every event.

## Spec of the upload

The scenario tests try many orders of events, and not all. For the upload, a spec does: `spec/upload.qnt` describes in [Quint](https://quint.sh) what the uploader does with each event, and [goint](https://github.com/ymmt2005/goint) visits every state that the spec can reach. See [ADR 0059](../ADR/0059-spec-of-the-upload.md).

- **The model.** A file is a row of blocks, and a write brings one. Blocks ahead of the others are held, blocks in a row fill a part, a full part is sent while the next one fills, and the close stores the file with one request or completes a multipart upload. The events are the calls of the client (a write, the close), the end of the connection, the end of its context, and each answer of the storage service, good or bad, for each request by itself. After an event the uploader goes on until it waits, as the code does. It serves one call at a time, which is what its mutex makes of the writes of a session. The model is small: six blocks, parts of two, two parts at a time, two blocks held.
- **What must hold** in every state: the close reports a file as stored if and only if it is; a stored file is the blocks in their order, with every block whose write was accepted; a lost connection or a block written twice leaves no file; no write is accepted after a failure; the limits on held blocks and on parts on their way are kept; the completion, the abort and the end of the close find no part on its way; the storage service gets no request that it must refuse; a multipart upload is completed, or its abort is asked for, once. And in every run without end: a write returns and a close ends, if the storage service answers.
- **Mutants.** Above the line of each rule, a comment takes the rule away, and names what must notice. `goint check` fails if a mutant breaks nothing, and if an invariant has no mutant: a property that is true because it says nothing does not pass.
- **The code against the model.** `TestUploaderFollowsTheSpec` gets runs from the spec and makes each happen in a real uploader, over a storage service whose requests wait until the run answers them. After each step it compares the uploader and the storage service with the state of the spec: what is stored, which request waits, which parts are on their way, and, while no call holds the mutex, the fields of the uploader. It runs in a `testing/synctest` bubble, which says when the uploader has come to rest. So a change of the code that the spec does not have fails the test, and so does the reverse. goint chooses the runs: together they have every pair of facts about a step that the spec allows, such as the event and where the uploader waits, and a step that comes out differently for each mutant ([ADR 0060](../ADR/0060-goint-0.4.md)).

What the spec leaves out: writes of other sizes than a block, the files of parts, the limit on the number of parts, the rates of a tenant, and the goroutines themselves, which the scenario tests and the race detector have. Where a free slot and a context that is done meet, Go chooses which the uploader sees: the model has both, the test of the code neither. Before it was trusted, the test was run against the uploader with bugs put in on purpose.

## Fault tests

The scenario tests fail the calls of a fake S3 client, which answers once. What the AWS SDK does with a failure, and what its second attempt meets on a storage service that has done the first, is tested with [s3fault](https://github.com/fujiwara/s3fault): an HTTP transport that is put under the SDK, between the S3 clients of the server and the HTTP client they share, and fails the requests a test names. The others go to the storage server. See [ADR 0045](../ADR/0045-fault-tests-under-the-sdk.md).

- **Tests of one failure** are in `fault_test.go`. `setupFaults` is `setup` with a transport to inject faults with, and logs the requests it saw when the test fails.

  | Test | What must hold |
  |---|---|
  | `TestS3FaultThatIsRetried` | A call that fails once is not noticed: the request lost, the answer lost after the storage service did what was asked, throttling, a request body cut off, an error inside a 200 |
  | `TestS3FaultOfUpload` | An upload the storage service does not take fails at the client and leaves no object and no multipart upload, and the file that was there as it was |
  | `TestS3FaultHangingPart` | A part that is never answered ends with the connection, and the upload is aborted |
  | `TestS3FaultCompletionAnsweredNoSuchUpload` | A completion that is answered `NoSuchUpload` has succeeded if the object of the upload is there, and failed if it is not, for an upload and for a copy in parts |
| `TestS3FaultLostAnswerOfCreateMultipartUpload` | The start of a multipart upload whose answer is lost leaves an upload without parts, and nothing else: the file is stored |
| `TestS3FaultOfDownload` | A stream that breaks is opened again where it had got to and the download is whole; when every stream breaks at once the read fails, with nothing wrong delivered |
  | `TestDownloadOfAFileThatIsReplaced` | A read that needs a new stream of a file that was replaced fails, and the client gets bytes of one object only |
| `TestS3FaultOfListing` | A listing whose answer is cut off is asked for again; when that does not help it fails, and is not a shorter listing |
  | `TestS3FaultOfRename` | A copy that fails changes nothing; a delete that fails leaves both files and is reported |
  | `TestS3FaultWhatTheClientIsTold` | The client is told a fixed text of a failure of the storage service, and the event says what happened |
| `TestS3FaultAtLogin` | The check of an access key is made again when it fails once, and refuses the login when the storage service cannot be asked |
| `TestS3FaultTimeoutOfACallThatSucceeded` | A call that the storage service carried out and never answered fails after `S3Timeout` |

- **All integration tests under a fault.** With `SSSFTP_TEST_S3_FAULT` set, the first attempt of every call to the storage service meets that fault and the second passes, in every test that does not set up the S3 client itself. No test may notice.

  | Value | The first attempt | State |
  |---|---|---|
  | `conn-error` | does not reach the storage service | Passes. Runs in CI |
  | `slow-down` | is answered `503 SlowDown` | Passes. Takes minutes, for the waits between attempts |
  | `lost-reply` | is carried out, and its answer is lost: every call is made twice. The start of a multipart upload is the exception and does not reach the storage service, since the upload it would leave is accepted ([ADR 0047](../ADR/0047-upload-left-by-a-lost-answer.md)) | Passes. Runs in CI, against s3rp, which answers a repeated request least like AWS S3 |

  ```console
  $ SSSFTP_TEST_S3_FAULT=lost-reply make test-integration-s3rp
  ```

What they do not reach: a connection that stalls in the middle of a body, which the tests of the stall timeout cover.

## Chaos run

The scenario tests take the pieces one at a time, with a fake storage service. What they cannot show is the pieces together with the SFTP library and the SSH layer: a connection that goes away while a request is on its way in, a shutdown that arrives in the middle of everything. `bench/chaos.sh` does that to a real server in front of a real storage server, for as long as it is given, and then checks the end state instead of the steps: every object whole and one of the things its file may be, no multipart upload left, no data race or panic in a server built with the race detector, and no goroutine left that an idle server does not have. See [bench/README.md](../../bench/README.md#chaos-run) and [ADR 0040](../ADR/0040-scenario-tests-for-concurrent-logic.md).

## Storage server for local verification

Integration tests and manual verification run against a locally started S3-compatible server.

- [versitygw](https://github.com/versity/versitygw) with its POSIX backend is the default.
- [s3rp](https://github.com/fujiwara/s3rp) with its in-process object store is the second. It is a multi-tenant S3 gateway, so it also covers what versitygw as a single account cannot: tenants that must not see each other's buckets. See [ADR 0017](../ADR/0017-s3rp-as-a-test-backend.md).
- [rustfs](https://github.com/rustfs/rustfs) is a candidate that is not wired in yet.

MinIO is not used. See [ADR 0009](../ADR/0009-local-storage-servers-for-testing.md).

s3rp is run through its `s3tests-harness` command, which serves the gateway with fixed keys of three tenants and accepts CreateBucket and DeleteBucket.

## Running

| Command | What it does |
|---|---|
| `make test` | Unit tests and scenario tests. Integration tests are skipped |
| `make spec` | Checks the specs under `spec/` in every state, with their mutants |
| `make fuzz` | Each fuzz test for 30 seconds (`FUZZTIME`), making new scenarios |
| `make test-integration` | Starts versitygw, runs all tests, stops versitygw |
| `make test-integration-s3rp` | The same with s3rp, including the tenant isolation test |
| `make run-versitygw` | Runs versitygw in the foreground with a bucket named `test` |
| `make run-local` | Runs the reference server in front of that versitygw |

The integration tests read these environment variables and are skipped when the endpoint is not set, so they can run against any S3-compatible server:

| Variable | Meaning |
|---|---|
| `SSSFTP_TEST_S3_ENDPOINT` | Endpoint URL |
| `SSSFTP_TEST_S3_ACCESS_KEY` | Access key ID. Must be allowed to create and delete buckets |
| `SSSFTP_TEST_S3_SECRET_KEY` | Secret access key |
| `SSSFTP_TEST_S3_REGION` | Region. Defaults to `us-east-1` |
| `SSSFTP_TEST_S3_OTHER_ACCESS_KEY` | Access key ID of another tenant. Enables `TestTenantIsolation` |
| `SSSFTP_TEST_S3_OTHER_SECRET_KEY` | Secret access key of that tenant |
| `SSSFTP_TEST_UPLOAD_SPOOL` | If set, every test runs with the parts of uploads in files (`Server.UploadSpoolDir`). CI sets it for the run with lost answers, in which every part is read from its file twice |
| `SSSFTP_TEST_S3_FAULT` | What the first attempt of every call to the storage service meets: `conn-error`, `slow-down` or `lost-reply`. See [Fault tests](#fault-tests) |

Each test creates its own bucket and removes it afterwards.

versitygw and `s3tests-harness` must be on `PATH` for the `make` targets. Both are pinned in `mise.toml`: run `mise install`, then `mise exec -- make test-integration-s3rp` if mise is not activated in the shell.

## Logins used by the tests

- Password: S3 access key login with the storage server's own access key and secret.
- Public key: a `StaticAuthenticator` user that carries the same credentials.

## Client compatibility run

`clients/run.sh` runs real SFTP clients (OpenSSH, rclone, lftp, curl, Paramiko, PuTTY, sshfs, WinSCP) through common scenarios against the reference server in front of versitygw, or of s3rp with `BACKEND=s3rp`. It is modelled on the client compatibility run of [fujiwara/s3rp](https://github.com/fujiwara/s3rp). See [ADR 0015](../ADR/0015-client-compatibility-run.md).

- Scenarios are client-independent [runn](https://github.com/k1LoW/runn) runbooks. A client definition says how that client does each verb (put, get, list, and so on).
- Results are checked in the backend directly, not through the client under test.
- `clients/expected.tsv` (`clients/expected-s3rp.tsv` for s3rp) lists every scenario expected to fail, with the reason. The run fails on an unlisted failure and on a listed scenario that passes.
- The report shows, for each client, its SSH version string and the SFTP requests it sent. The reference server logs every request at debug level for this.

How to run it and how to add a client is in [clients/README.md](../../clients/README.md). What it found is in [docs/clients.md](../clients.md).

## Continuous integration

| Workflow | When | What |
|---|---|---|
| `test` | every push and pull request | The check of the specs, and unit and integration tests against versitygw and against s3rp, and once more against each with the first attempt of every call to the storage service failing (the request lost against versitygw, the answer lost against s3rp), on each supported Go version |
| `clients` | weekly, on demand, and on pull requests that touch `clients/` | The client compatibility run, once per backend |
| `clients-bump` | weekly and on demand | Bumps the pinned versions of the clients and the backends, as one pull request for a person to approve and merge |

The backends and the clients that mise can install are pinned in `mise.toml` and `clients/mise.toml`. How the pins are bumped is in [clients/README.md](../../clients/README.md#versions) and [ADR 0028](../ADR/0028-pins-bumped-by-a-weekly-pull-request.md).

## Known differences between the backends

- versitygw: the data directory must be given as an absolute path.
- A bucket that does not exist: versitygw answers "no such bucket", which the gateway reports as "no such file". s3rp answers "access denied", as it does for a bucket of another tenant, which the gateway reports as "permission denied". The tests accept both.
