# 0017: s3rp as a second test backend

- Status: Accepted
- Date: 2026-12-01

## Context

All verification so far ran against versitygw (see ADR 0009). versitygw is run as a single account, so nothing tested that one tenant cannot reach another tenant's buckets through the gateway, which is the property ADR 0002 relies on the storage service for.

fujiwara/s3rp is a multi-tenant S3 gateway. Its `s3gw/localbackend` package is an object store in the gateway's own process, and its `s3tests-harness` command serves the gateway on that store with fixed keys of three tenants. That gives a multi-tenant S3 service in one process, with the real signature verification and tenant isolation of s3rp.

## Decision

Use s3rp, through `s3tests-harness` with its in-process store, as a second backend of the integration tests and of the client compatibility run. Pin it in `mise.toml`, where mise builds it with `go install`.

Add `TestTenantIsolation`, which runs when the key of a second tenant is configured.

versitygw stays the default backend.

## Consequences

- Tenant isolation through the gateway is tested.
- Differences between backends show up. The first: s3rp answers "access denied" for a bucket that does not exist, where versitygw answers "no such bucket", so the tests accept both.
- `s3tests-harness` is a test tool of s3rp, not a product. Its flags and keys can change with an s3rp release, which the pin guards against.
- The pinned version is built from source, which needs a Go toolchain that s3rp's `go.mod` accepts.
- The run still does not cover the production storage behind a real s3rp deployment.
