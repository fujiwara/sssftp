# 0009: versitygw and rustfs for local testing

- Status: Accepted
- Date: 2026-12-01

## Context

Integration tests and manual verification need an S3-compatible server that runs locally. MinIO was the usual choice, but its open source edition no longer looks maintained.

## Decision

Use versitygw as the default local storage server, and rustfs as a second target. Do not use MinIO.

Tests read the endpoint and credentials from environment variables so that the same tests run against either server.

## Consequences

- versitygw is a single binary and stores objects as plain files with its POSIX backend, which makes results easy to inspect.
- The POSIX backend is stricter than S3 in places, for example an object `a` and an object `a/b` cannot both exist. rustfs covers behavior of a server without that restriction.
- Neither is the production storage service. Behavior specific to that service still needs verification there.
