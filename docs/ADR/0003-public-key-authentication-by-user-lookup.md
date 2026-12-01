# 0003: Public key authentication by user lookup

- Status: Accepted
- Date: 2026-12-01

## Context

For public key authentication the authenticator interface could take one of two shapes:

1. Receive the user name and the offered key, and return accept or reject.
2. Receive the user name, and return the list of keys registered for that user. The library does the matching.

AWS Transfer Family custom identity providers use the second shape. The SSH library calls the public key callback before the client has proven possession of the key, so the authenticator runs for attempts that never complete.

## Decision

Use the second shape. `PublicKeyAuthenticator.LookupUser` returns the user's public keys and session. sssftp matches the offered key and verifies the signature.

`LookupUser` must have no side effects. Login events are emitted after the handshake completes.

## Consequences

- Key matching, a security-critical step, lives in the library rather than in every embedding program.
- The interface matches the AWS model, which eases migration of existing identity provider logic.
- Being called before signature verification is harmless for a pure lookup.
- An implementation cannot find the user from the key fingerprint alone, since it never sees the offered key. No such requirement exists today.
