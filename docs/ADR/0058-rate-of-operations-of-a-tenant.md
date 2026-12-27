# 0058: The rate of operations of a tenant counts SFTP operations

- Status: Accepted
- Date: 2026-12-27

## Context

A tenant can be limited in how fast it transfers ([ADR 0057](0057-rates-of-a-tenant.md)). What is not data has no bound: a client that walks a large tree, or removes one, makes thousands of stats, listings and removals in a second, each of which is a call to the storage service or more ([#113](https://github.com/fujiwara/sssftp/issues/113)).

There are two things that could be counted: what the client asks of the gateway, or what the gateway asks of the storage service.

## Decision

- `TenantLimits.OperationsPerSecond` is a third bucket of the tenant, beside the two of bytes, with the same rules: a second of it at once, a wait and not a refusal, the rate of the last login for all connections.
- It counts operations as an `Observer` is told of them: an open of a file or a directory, a stat, a removal, a rename, the making and the removal of a directory.
- Not counted: the reads and writes of an open file and the entries of a listing, which belong to the operation that opened it; a close; and a change of attributes, which is accepted and ignored.
- The wait is where the operation is announced to the observer, after it and before anything else, so that the duration of the operation includes it. `OperationResult.Throttled` has it, added to what the rate of bytes held a transfer up.
- An operation that waits when its connection ends gets a context that is done.
- otelsftp reports all of it as `sssftp.operation.throttled` by operation, in place of `sssftp.transfer.throttled` by direction, which was not released.

## Consequences

- A tenant cannot flood the storage service with small requests through the gateway, nor take the processor of an instance with them.
- What is limited is what a client can see and an operator can explain: so many opens, stats and removals a second.
- It bounds the calls to the storage service only loosely. An operation is one call or a few, a listing one for every thousand entries, an upload one for every part. A tenant that lists huge directories, or uploads, makes more calls than its rate of operations; the rates of bytes bound the parts.
- A client that asks for many things at once has them answered at the rate, in order. A listing of a tree that took a second can take minutes with a low rate, and the client does not know why.
- Clients stat a great deal without being asked: before and after every transfer, and for every entry of some listings. A rate has to be set with that in mind, well above the number of files a tenant is to transfer in a second.
- The events of removals and the like do not say how long they waited; the observer does.
- Rejected: counting the calls to the storage service, in the SDK's middleware. It is the exact figure for the storage service, but the parts of uploads and the streams of downloads would be counted with it, twice with the rates of bytes, and a call that waits there holds up a transfer in the middle, with buffers full, where an operation that waits holds up nothing yet.
- Rejected: counting every SFTP request, reads and writes included. It would be a second limit on bandwidth, in packets.
- Rejected: counting a change of attributes. It would halve the rate for a client that uploads, for a request that does nothing.
