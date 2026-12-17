# 0048: Clients are told of a failure of the storage service in a fixed text

- Status: Accepted
- Date: 2026-12-17

## Context

The message of an SFTP status is the text of the error a handler returns. For an error of the S3 API the gateway returned the code of the error (`InternalError: failure`). Any other error of a call to the storage service was returned whole: the text of the SDK, with the request and host IDs, and after it the error of `net/http`, which names the URL and the address of the storage service:

```
failure: operation error S3: HeadObject, exceeded maximum number of attempts, 3, https response error StatusCode: 0, RequestID: , HostID: , request send failed, Head "http://10.0.0.5:9000/bucket/file.bin": dial tcp 10.0.0.5:9000: connect: connection refused
```

A tenant learned where the storage service is, behind the gateway, from an error message. The fault tests showed it ([ADR 0045](0045-fault-tests-under-the-sdk.md), [#90](https://github.com/fujiwara/sssftp/issues/90)). The events and the observer, on the other side, got less than they need: for an error of the API only its code, without the message and the request ID.

## Decision

A failure of a call to the storage service has two texts.

- **The client** is told one of a few fixed texts: the code of an error of the S3 API as before, "the storage service did not answer in time" for a timeout, "the request to the storage service failed" for anything else.
- **The event hook, the observer and the log** get the same error with what the storage service or the connection to it said after it, for errors of the API too.

## Consequences

- No endpoint, address, request ID or text of the SDK reaches a client.
- An event of a failed operation, and the error of a span, now name the request ID of the storage service, which is what its operator asks for. They can name its endpoint: they are the operator's.
- A client's user sees less of why a request failed. What is left tells a timeout from a refusal by the storage service from the rest, which is what a user can act on.
- `Event.Err` and `OperationResult.Err` are no longer the very error the client was answered with, but that error and its cause. `errors.Is` finds both.
- The error of a `PartSizer` is the embedding program's own and is sent as it is, as before.
- Rejected: showing the client the request ID for support. An operator finds the request by the time, the user and the path, which the event has together with the ID.
- Rejected: logging the cause where the error is made, and leaving the events as they were. The event is what a deployment keeps, and it would need the log beside it to say why something failed.
