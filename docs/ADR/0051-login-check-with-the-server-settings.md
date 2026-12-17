# 0051: The check of an access key uses the S3 settings of the Server

- Status: Accepted
- Date: 2026-12-17

## Context

`AccessKeyAuthenticator` verifies an access key by calling ListBuckets with it (`VerifyByListBuckets`), unless the embedding program gives it another check. An authenticator is not part of a `Server` and knew nothing of it, so that call was made with an S3 client of the library's defaults and an HTTP client of its own.

A `Server` whose storage service has a certificate of a private authority, or is reached through a proxy, is given that with `ConfigureS3Transport`. The sessions then worked and the check of the password did not: it could not trust the certificate, or went around the proxy ([#101](https://github.com/fujiwara/sssftp/issues/101)). Nor did `ConfigureS3` or `S3MaxAttempts` apply to it, and a login made its connection to the storage service in one pool and its session in another.

## Decision

The `Server` puts its S3 settings into the context it calls an authenticator with. `VerifyByListBuckets` makes its S3 client with them if they are there, and with the defaults of the library if not.

## Consequences

- What is set on the `Server` for the storage service holds for the check of an access key too: the transport, the options of `ConfigureS3`, the number of attempts.
- The check and the session that follows use the same connections to the storage service: one pool instead of two.
- `ConfigureS3` is called once more per login with an access key, and what it adds applies to that call: with the `otelsftp` package the ListBuckets of a login becomes a span.
- The API does not change. A check of the embedding program's own that calls `VerifyByListBuckets` with the context it was given gets the same.
- The settings travel in a context, which hides that the function depends on them. It is said in its documentation.
- Rejected: fields for the transport and the options on `AccessKeyAuthenticator`. The embedding program would have to set everything twice, and a deployment that forgot would find out at the first login.
- Rejected: giving the authenticator the `Server`. An authenticator is an interface of the embedding program, and most have no use for it.
