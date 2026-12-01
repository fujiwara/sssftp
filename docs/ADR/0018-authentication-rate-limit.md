# 0018: Authentication rate limit as an interface with an in-memory default

- Status: Accepted
- Date: 2026-12-01

## Context

Nothing limited how often a client could try to log in, and with S3 access key login every password attempt costs a call to the storage service (ADR 0004, ADR 0010).

A limit needs state. One instance can keep it in memory, but several instances behind a load balancer then each allow the full number of attempts, and only the operator knows whether a shared store exists.

## Decision

Add an `AuthLimiter` interface to `Server`, with `Allow` and `Record`, and ship `MemoryAuthLimiter`, which counts failures per remote address in a sliding time window. No limiter is set by default in the library; the reference server sets the in-memory one.

Count as failures each wrong password, and once a connection that ends without a login after a public key was refused. Do not count each refused key.

A success does not clear the failures of its address.

## Consequences

- A deployment with a shared store can enforce one limit for all instances by implementing the interface.
- A client whose agent holds several keys is not locked out for offering them.
- An attacker with one valid account cannot reset the count by logging in.
- Users behind one address, such as a NAT, share a count: one misconfigured client can lock the others out until its failures leave the window.
- The limit is by address only. Guessing spread over many addresses is not slowed down.
- The limiter must see the client's address, which behind a load balancer needs the PROXY protocol.
