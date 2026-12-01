# 0004: Password authentication with S3 access keys

- Status: Accepted
- Date: 2026-12-01

## Context

Tenants of the storage service already hold S3 access keys. Letting them log in to SFTP with an access key ID as the user name and the secret access key as the password needs no separate SFTP user registration.

Public key authentication was the only method in the first draft of the design.

## Decision

Add a second, optional interface, `PasswordAuthenticator`. An authentication method is offered to clients only when the embedding program sets its authenticator, so an operator can enable public key, password, or both.

The library provides an S3 access key implementation of `PasswordAuthenticator`. How the key pair is verified (default: ListBuckets) and how the home directory is chosen (default: `/`) can be replaced by the embedding program.

The reference server includes it.

## Consequences

- No user management is needed for this mode, and the gateway still holds no secrets at rest.
- It makes local verification easy: a storage server and its access key are enough.
- The secret access key passes through the gateway in plain text. It must never be logged or put in events.
- A client that skips host key verification can leak a reusable secret to a man in the middle. Public key authentication does not have this weakness.
- Each attempt can trigger a call to the storage service, so authentication rate limiting is required before production use.
- Temporary credentials with a session token cannot be used.
