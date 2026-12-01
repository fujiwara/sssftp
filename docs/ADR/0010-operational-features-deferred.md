# 0010: Operational features deferred past the proof of concept

- Status: Accepted
- Date: 2026-12-01

## Context

Production use needs PROXY protocol support, audit events, metrics and traces, connection limits, idle timeout, and graceful shutdown. None is needed to prove the concept, but all will be implemented.

## Decision

Do not implement these in the proof of concept. Shape the proof of concept so each can be added without restructuring:

- `Server.Serve` takes a `net.Listener`, so PROXY protocol is a listener wrapper.
- An `EventHook` interface receives login and file operation events. The proof of concept only logs them.
- A per-connection `context.Context` passes through every layer down to the S3 calls, for traces and cancellation.
- `Server` owns the set of live connections, which limits and `Shutdown` will build on.

## Consequences

- The proof of concept stays small.
- The proof of concept is not safe to expose to the internet as is. In particular it has no rate limiting of authentication attempts (see ADR 0004).
