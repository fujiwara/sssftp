# 0021: PROXY protocol in the reference server, not in the library

- Status: Accepted
- Date: 2026-12-01

## Context

Behind a layer 4 load balancer every connection has the balancer's address. The authentication limit (ADR 0018) counts by address and the audit events report it, so the gateway needs the client's address, which the balancer can send with the PROXY protocol.

`Serve` has taken a `net.Listener` from the start so that this could be a wrapper around the listener (ADR 0010). The question was whether the library should offer the wrapper itself.

A PROXY header is a claim. Believed from any source, it lets a client choose its own address.

## Decision

Keep the library as it is, and document how to wrap the listener. Implement the wrapping in the reference server with `github.com/pires/go-proxyproto`, behind `-proxy-protocol`.

Require the list of balancer networks (`-proxy-protocol-trusted`) with it. A connection from one of them must begin with a header. A connection from anywhere else is served with its own address, and nothing it sends is read as a header.

## Consequences

- The library gains no dependency and no setting, and an embedding program can use another implementation or policy.
- The reference server cannot be started in a way that believes a header from anywhere.
- A port reachable both through the balancer and directly works for both, each with the right address.
- A balancer that does not send the header, or a network missing from the list, shows as failed connections or as the balancer's address, not as an error at start.
- An untrusted client that sends a line looking like a PROXY header is not refused for it: the SSH handshake skips lines before the version string. Its address stays its own.
