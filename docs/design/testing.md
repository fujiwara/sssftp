# Testing

## Layers

| Layer | What it covers | Needs a storage server |
|---|---|---|
| Unit tests | Path resolver, upload reordering and part assembly, read window | No |
| Integration tests | A real `sssftp.Server` on a local port, driven by the `github.com/pkg/sftp` client, against an S3-compatible server | Yes |

The upload logic is tested mostly at the unit level with a fake S3 API, because out-of-order and limit cases are hard to produce reliably through a real client.

## Storage server for local verification

Integration tests and manual verification run against a locally started S3-compatible server.

- [versitygw](https://github.com/versity/versitygw) with its POSIX backend is the default.
- [rustfs](https://github.com/rustfs/rustfs) is the second target, to check behavior against an implementation that is not backed by a POSIX filesystem. It is not wired into the `Makefile` yet.

MinIO is not used. See [ADR 0009](../ADR/0009-local-storage-servers-for-testing.md).

## Running

| Command | What it does |
|---|---|
| `make test` | Unit tests. Integration tests are skipped |
| `make test-integration` | Starts versitygw, runs all tests, stops versitygw |
| `make run-versitygw` | Runs versitygw in the foreground with a bucket named `test` |
| `make run-local` | Runs the reference server in front of that versitygw |

The integration tests read these environment variables and are skipped when the endpoint is not set, so they can run against any S3-compatible server:

| Variable | Meaning |
|---|---|
| `SSSFTP_TEST_S3_ENDPOINT` | Endpoint URL |
| `SSSFTP_TEST_S3_ACCESS_KEY` | Access key ID. Must be allowed to create and delete buckets |
| `SSSFTP_TEST_S3_SECRET_KEY` | Secret access key |
| `SSSFTP_TEST_S3_REGION` | Region. Defaults to `us-east-1` |

Each test creates its own bucket and removes it afterwards.

## Logins used by the tests

- Password: S3 access key login with the storage server's own access key and secret.
- Public key: a `StaticAuthenticator` user that carries the same credentials.

## Known differences of versitygw

- The data directory must be given as an absolute path.
- versitygw 1.5.0 reads `+` in the key of a CopyObject source as a space, even when it is sent as `%2B`. Renaming a file whose name contains `+` fails there. The integration tests avoid `+` in rename sources.
