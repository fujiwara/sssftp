# 0040: Scenario tests for the logic that runs concurrently

- Status: Superseded by 0059 in rejecting a formal model; the rest stands
- Date: 2026-12-02

## Context

An upload takes writes from several goroutines, out of order, while parts are on their way to the storage service, and can fail or lose its connection at any point. A download, a copy in parts, and a connection that is being shut down are of the same kind. Their tests were cases: this order of writes, that failure. Several bugs of this code were found by review instead, in orders of events no case had: a copy that went on after its connection had ended, a handle released before its outcome was reported.

Tests of cases do not find what their author did not think of. Go has no tool that tries every interleaving of goroutines, as loom does for Rust.

## Decision

Test this logic with scenarios, in three ways that complement each other.

1. **Scenarios made from data, with a strict fake and invariants.** For each piece of logic behind an interface (the uploader, the reader, the copy in parts), a test turns the bytes of an input into a scenario: operations, their order and sizes, the number of goroutines, the failures of the storage service, the end of the connection. The fake storage service keeps to the rules of the real one and records what breaks them. At the end the test checks what must hold whatever happened. The inputs are a few written down, a few thousand at random on every run of the tests, and what Go's fuzzer makes (`make fuzz`).
2. **`testing/synctest` for what depends on time.** The linger of a draining connection, the idle timeout, the handshake timeout: in virtual time, so that the moment a timer fires can be placed between two events, and a deadlock or a goroutine left behind fails the test.
3. **A chaos run against a real server.** Clients killed at random, shutdowns during transfers, limits reached, and afterwards the backend and the process looked at: no multipart upload left, every object whole, goroutines back to where they were. This covers what the first two cannot: pkg/sftp and the SSH layer together with the gateway.

Each scenario test is checked against the code with bugs put in on purpose before it is trusted.

## Consequences

- A run of the tests tries scenarios nobody wrote down, differently each time. A failure prints the seed, and `SSSFTP_TEST_SEED` runs it again. With several goroutines the scheduler has a say too, so such a failure may need several runs to show again.
- The invariants are the specification of the logic, in one place: what a stored file is, when an upload must be aborted.
- The fake is more code than the fakes of the case tests, and has to stay as strict as the real service is. Where it is laxer, a bug passes.
- What an invariant does not say is not tested. Putting bugs in on purpose shows such gaps: the first version of the uploader's test missed a close that ignored a lost connection, because its scenario also canceled the context, which no real connection does at that moment.
- Rejected: a formal model (TLA+) of the shutdown and the upload. It would find orders of events too, but it checks a model, and keeping the model true to the code is work the tests do not need.
- Not decided: running the fuzzer in CI on a schedule. It is run by hand for now.
