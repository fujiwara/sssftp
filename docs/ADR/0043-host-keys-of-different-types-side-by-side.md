# 0043: A host key is replaced by one of another type, served beside it

- Status: Accepted
- Date: 2026-12-09

## Context

A client remembers the host key of a server and refuses to connect when it has changed. A host key therefore cannot be swapped for another, and it will have to be one day: when its algorithm is no longer trusted.

The SSH protocol lets a server have several host keys, one of a type, and the client names the algorithms it wants in the key exchange. OpenSSH and the clients built on PuTTY ask first for the algorithms of the keys they know of a host. A server that adds a key of a new type therefore goes on showing the old key to the clients that know it.

`Server.HostKeys` took several keys already. The SSH library keeps one of a type: of two Ed25519 keys it keeps the last and says nothing. The reference server took one key, and created it when the file did not exist.

## Decision

- A host key is replaced in three steps: the new key, of another type, is served beside the old one; clients learn it; the old one is removed. The library and the reference server support the first and tell when the third is due.
- Two host keys of one type are an error at start, in place of one of them being dropped.
- The reference server takes `-host-key` more than once. It creates a key only when a single path is given: the keys it creates are all Ed25519, and several paths mean keys that were made on purpose. A path among several that does not exist is an error.
- It logs the type and the fingerprint of every host key at start, as `host_keys`, in place of `host_key_fingerprint`.
- The `login` and `login_refused` events say which host key algorithm the client was shown, so that an operator sees who still uses the old key.

## Consequences

- A key of a new type can be added without a client noticing, as far as clients ask for the keys they know. A client that pins a fingerprint and does not order its algorithms by it may be shown the new key and refuse. That is why the new fingerprint is published before, and why the clients a service cares about are tried first.
- The old key can be removed when no login shows its algorithm any more, or on a date that was announced. Until clients have the new key, they do not: an OpenSSH client can be told of it over a connection ([ADR 0044](0044-tell-clients-of-all-host-keys.md)), others need their user.
- A key cannot be replaced by another of the same type this way: an Ed25519 key that leaked needs a key of another type, or a break that users are told of.
- A program that passed two keys of one type to the library, and ran with one of them, now fails at start.
- A deployment that read `host_key_fingerprint` from the log of the reference server reads `host_keys` now.
- Not decided: a flag that refuses to create a key. A reference server that is given one path and finds no file still makes a key, which on one of several instances is a key the others do not have.
