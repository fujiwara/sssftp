# 0023: SSH server configuration after review

- Status: Accepted
- Date: 2026-12-01

## Context

The SSH server ran with the defaults of `golang.org/x/crypto/ssh`. Before the gateway is exposed, its configuration was reviewed: the algorithms offered, the attempts and channels a connection may use, what the server reveals, and what it logs. The full account is in docs/design/security.md.

Findings:

1. The library's default still offers SHA-1 algorithms that it lists as insecure itself: the key exchange `diffie-hellman-group14-sha1`, the MAC `hmac-sha1-96`, and the signature `ssh-rsa`, both for the keys of users and for an RSA host key.
2. A connection could open any number of session channels, each able to hold files open.
3. An algorithm name the library does not know is dropped silently, so a typing error in a configuration would go unnoticed.
4. The number of authentication attempts per connection was the library's 6 and could not be changed.

Nothing was found in what the server reveals or logs: no version in the identification string, no banner, no secret in a log or an event.

## Decision

1. Offer by default what the library supports and does not list as insecure. Let the embedding program replace each list (`KeyExchanges`, `Ciphers`, `MACs`, `HostKeyAlgorithms`, `PublicKeyAuthAlgorithms`). Each host key signs with those of its algorithms that are in the list, so an RSA host key signs with SHA-2 only by default.
2. Limit the session channels of a connection (`MaxSessions`, 10 by default, as OpenSSH).
3. Fail at start on an unknown algorithm name.
4. Make the attempts per connection a setting (`MaxAuthTries`), with the library's default.

## Consequences

- A client that can only use one of the SHA-1 algorithms cannot connect unless the deployment allows it. All clients of the compatibility run connect.
- The defaults follow the library: when it stops supporting an algorithm, or adds one, the gateway does too with the next update.
- A deployment that names its own lists takes over keeping them current.
- The files one session may have open are still not limited, because the SFTP library has no such limit. Memory per connection is bounded only by sessions times what the client opens.
- A host key that can sign with none of the allowed algorithms is an error at start.
