# 0031: Limits per tenant, returned by authentication and counted by the gateway

- Status: Accepted
- Date: 2026-12-01

## Context

The limits bounded a connection, a user and the server (ADR 0019, ADR 0030). In a multi-tenant service the unit that must not take the instance from the others is the tenant, which has several users. One tenant could use every upload the server allowed.

The first idea was to refuse logins in the authenticator. It cannot work: an authenticator is asked when a login is attempted and is never told when a connection ends; for public keys it is asked before the client has proven anything, several times per connection, and must have no side effects (ADR 0003); a login it accepted can still be closed by another limit; and uploads and open files come after the login.

The gateway is the one that knows when a connection ends, a file is closed, and an upload ends or is cut off. What it does not know is which tenant a user belongs to and what that tenant is allowed, which differs per tenant by plan or contract.

## Decision

The `Session` that authentication returns names the tenant and carries the tenant's limits: connections, uploads in progress, and open files and directories, each counted over all users and connections of the tenant on the server. Each can be left unset, and a session without a tenant is not counted.

The gateway counts and refuses: a login past the limit on connections is closed after it has authenticated, an open past the others is refused with a message that names the tenant's limit.

Every check compares what the tenant has in use at that moment with the limits of the session that asks. Limits that change between two logins therefore apply to new logins and new opens at once, and nothing in use is cut off.

Refusals because of any limit carry `ErrLimitExceeded`, which an observer can tell from other failures. Events and operations carry the tenant.

## Consequences

- An operator can give each tenant a share of an instance, and different tenants different shares.
- The authenticator stays free of side effects and state.
- The counting is per process. A tenant with connections on several instances has its limit on each. A limit over all instances would need a shared store and a different mechanism.
- While a tenant's limits differ between its sessions, which of them a request is judged by depends on which session makes it. A session that logged in under a higher limit keeps it until it disconnects.
- The tenant is a string the embedding program chooses. Two tenants given the same string share their limits.
- A login past the tenant's limit still costs an authentication, as with the limit per user.
- Rejected: limits of tenants as settings of the server. All tenants would have the same.
- Rejected: an interface that the embedding program implements to allow or refuse each connection and upload. It would allow a limit over several instances, at the price of every embedding program having to count correctly, including for connections that are cut off.
