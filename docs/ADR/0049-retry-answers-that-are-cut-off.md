# 0049: A call whose answer is cut off is made again

- Status: Accepted
- Date: 2026-12-17

## Context

The SDK sends a request again when it got no answer: the connection could not be made, or broke before the response began. When the connection breaks in the middle of the response body, the SDK has an answer, fails to decode it, and gives up: an error of decoding is not among those it retries. One broken connection then failed a listing, where the same break a moment earlier would not have been noticed. The fault tests showed it ([ADR 0045](0045-fault-tests-under-the-sdk.md), [#96](https://github.com/fujiwara/sssftp/issues/96)).

## Decision

The S3 clients of the gateway retry a call whose answer could not be decoded because it ended early, as they retry a request that got no answer: within the attempts the retryer allows, and with its waits.

It is added to the retryer of the client whichever that is: the one the SDK makes for the retry mode of the options, or one that `ConfigureS3` sets.

## Consequences

- A listing, and every other call with an answer to decode, survives a connection that breaks in the middle of the answer.
- The calls concerned can be made again, since the storage service may have carried out the first:
  - head, list, delete, copy and the copy of a part have the same outcome twice;
  - the completion of a multipart upload is answered again as the first time, or with `NoSuchUpload`, which is checked against the object ([ADR 0046](0046-completion-answered-nosuchupload.md));
  - the start of a multipart upload starts a second one and leaves the first, as when its answer is lost whole ([ADR 0047](0047-upload-left-by-a-lost-answer.md)).
- The body of a download is not decoded by the SDK but handed on. Its end is not covered by this: see [#97](https://github.com/fujiwara/sssftp/issues/97).
- An embedding program whose retryer refuses to retry anything gets this one retry all the same. Setting `S3MaxAttempts` to 1 turns it off, as it does every retry.
- An answer that cannot be decoded for another reason, such as one that is not S3's, is not retried: only one that ended early.
- Rejected: retrying in the listing alone. The other calls have the same problem, and the retryer is where the attempts and the waits are counted.
