# Testing

## Layers

| Layer | What it covers | Needs a storage server |
|---|---|---|
| Unit tests | Path resolver, reorder buffer and part assembly, attribute mapping, authenticator helpers | No |
| Integration tests | A real `sssftp.Server` on a local port, driven by the `github.com/pkg/sftp` client, against an S3-compatible server | Yes |

The upload logic is tested mostly at the unit level with a fake part uploader, because out-of-order and limit cases are hard to produce reliably through a real client.

## Storage server for local verification

Integration tests and manual verification run against a locally started S3-compatible server.

- [versitygw](https://github.com/versity/versitygw) is the default.
- [rustfs](https://github.com/rustfs/rustfs) is the second target, to check behavior against an implementation that is not backed by a POSIX filesystem.

MinIO is not used.

The tests take the endpoint and credentials from environment variables, so the same tests run against either server. Integration tests are skipped when those variables are not set.

The `Makefile` provides targets to start the storage server and to run the integration tests against it.

## Access key login in tests

S3 access key login needs no user file, so the integration tests log in with the storage server's own access key and secret. The public key path is tested with a static user file that carries the same credentials.
