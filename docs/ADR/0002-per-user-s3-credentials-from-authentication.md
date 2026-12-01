# 0002: Authentication returns the user's own S3 credentials

- Status: Accepted
- Date: 2026-12-01

## Context

The storage service already exists and already authorizes tenants for the S3 API. The gateway must give SFTP access to those same buckets without weakening tenant isolation.

## Decision

A successful authentication returns the S3 endpoint and credentials of that user. The gateway uses only those credentials for that connection. The gateway has no credentials of its own.

Credentials are returned as an `aws.CredentialsProvider` so that temporary credentials can be refreshed during a session.

## Consequences

- Authorization is enforced by the storage service. SFTP and direct S3 access have identical permissions.
- A bug in the gateway's path handling cannot reach another tenant's data.
- The authenticator must be able to obtain credentials for a user, for example from an internal API.
- Rejected: a privileged gateway credential with access checks in the gateway. Any mistake in those checks would cross tenant boundaries.
- Rejected: leaving S3 client construction entirely to the embedding program. It was more flexibility than needed and moves more security-relevant code out of the library.
