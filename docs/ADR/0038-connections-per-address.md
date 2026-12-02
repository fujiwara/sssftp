# 0038: A limit on connections per client address

- Status: Accepted
- Date: 2026-12-02

## Context

The limits on connections were for the whole server (`MaxConnections`), per user and per tenant. The last two apply after a login. Before one, nothing stood between a single client and all of `MaxConnections`: it could open that many connections, authenticate on none, and each held its place until the handshake timeout, two minutes by default. Nobody else could connect meanwhile. The limit on failed logins per address (`AuthLimiter`) does not see a connection that never tries to log in.

## Decision

- `Server.MaxConnectionsPerAddress`: the connections one client address may have at once, those that have not logged in included. A further connection is closed as it arrives.
- No limit by default, in the library and in the reference server (`-max-connections-per-address`), like the other limits on connections. Many users can share an address, behind a NAT or a company's proxy, and how many is known to the operator only.
- An IPv4 client is counted by its address, an IPv6 client by its /64. A /64 is what one customer of an access network has, so counting single addresses would limit nobody who wants around it.
- The address is the one the connection reports, so it is the client's behind a listener that reads the PROXY protocol, and the load balancer's without one.
- It is counted where the address is first asked for, which is after the connection is counted against `MaxConnections` and put under the handshake timeout: a listener that reads a PROXY protocol header answers only once the header has come.
- A refused connection is logged at warning level with the address and what it was counted as. There is no event, as for the other refusals before authentication (ADR 0035).
- An address that is not an IP address, such as a Unix socket, is not limited.

## Consequences

- One address can no longer keep all others out, where the operator sets the limit below `MaxConnections`.
- It does not stop many addresses. That takes a firewall or the provider's protection, and `MaxConnections` keeps the instance alive meanwhile.
- Users behind one address share the limit, and the 21st connection from an office is refused like the 21st of an attacker. The limit has to be chosen with the largest legitimate group in mind, which is why there is no default.
- Different users in one IPv6 /64, as some hosting networks have them, count as one address.
- The prefix length is not a setting. It can become one if a deployment needs /56 or /48.
- Behind a load balancer without the PROXY protocol the limit counts the balancer and must not be set.
- A connection whose PROXY protocol header has not come is not counted per address yet. It can only come from a trusted balancer, and it holds a place of `MaxConnections` until the handshake timeout.
- Rejected: leaving it to a wrapper around the `net.Listener`. It works, but every deployment that is reachable from the internet needs it, and the wrapper would have to know about the PROXY protocol listener's address as the server does.
