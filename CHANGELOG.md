# Changelog

## [v0.1.5](https://github.com/fujiwara/sssftp/compare/v0.1.4...v0.1.5) - 2027-01-02

- Add a spec of the upload, checked with goint by @fujiwara in https://github.com/fujiwara/sssftp/pull/119
- Move to goint 0.4.0 by @fujiwara in https://github.com/fujiwara/sssftp/pull/129
- Bump the pins of the client run and the test backends by @github-actions[bot] in https://github.com/fujiwara/sssftp/pull/117
- Bump jdx/mise-action from 5.3.0 to 5.8.0 by @dependabot[bot] in https://github.com/fujiwara/sssftp/pull/121
- Bump Songmu/tagpr from 1.22.0 to 1.22.1 by @dependabot[bot] in https://github.com/fujiwara/sssftp/pull/122
- Bump the aws-sdk-go-v2 group with 3 updates by @dependabot[bot] in https://github.com/fujiwara/sssftp/pull/123
- Bump go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp from 1.47.0 to 1.48.0 by @dependabot[bot] in https://github.com/fujiwara/sssftp/pull/126
- Bump golang.org/x/crypto to 0.62.0 by @fujiwara in https://github.com/fujiwara/sssftp/pull/130
- Bump github.com/aws/smithy-go/tracing/smithyoteltracing from 1.0.40 to 1.0.52 by @dependabot[bot] in https://github.com/fujiwara/sssftp/pull/124

## [v0.1.4](https://github.com/fujiwara/sssftp/compare/v0.1.3...v0.1.4) - 2026-12-27

- Limit the bandwidth of a tenant by @fujiwara in https://github.com/fujiwara/sssftp/pull/114
- Limit the rate of operations of a tenant by @fujiwara in https://github.com/fujiwara/sssftp/pull/115

## [v0.1.3](https://github.com/fujiwara/sssftp/compare/v0.1.2...v0.1.3) - 2026-12-24

- Add figures to the comparison with SFTPGo by @fujiwara in https://github.com/fujiwara/sssftp/pull/104
- Add an option to keep upload parts in encrypted files by @fujiwara in https://github.com/fujiwara/sssftp/pull/107
- Make the directory of upload parts, and refuse one that others can use by @fujiwara in https://github.com/fujiwara/sssftp/pull/109
- Name what was bumped in the output of clients/bump.sh by @fujiwara in https://github.com/fujiwara/sssftp/pull/110
- Bump the pins of the client run and the test backends by @github-actions[bot] in https://github.com/fujiwara/sssftp/pull/108
- Measure the comparison with SFTPGo again, with the parts of uploads in files by @fujiwara in https://github.com/fujiwara/sssftp/pull/111

## [v0.1.2](https://github.com/fujiwara/sssftp/compare/v0.1.1...v0.1.2) - 2026-12-17

- Add fault tests that inject failures under the SDK with s3fault by @fujiwara in https://github.com/fujiwara/sssftp/pull/91
- Check the object when a completion is answered NoSuchUpload by @fujiwara in https://github.com/fujiwara/sssftp/pull/93
- Accept the multipart upload that a lost answer leaves, and say so by @fujiwara in https://github.com/fujiwara/sssftp/pull/94
- Tell clients of a failure of the storage service in a fixed text by @fujiwara in https://github.com/fujiwara/sssftp/pull/95
- Retry a call whose answer was cut off by @fujiwara in https://github.com/fujiwara/sssftp/pull/99
- Open a download stream again where it broke by @fujiwara in https://github.com/fujiwara/sssftp/pull/100
- Check an access key with the S3 settings of the Server by @fujiwara in https://github.com/fujiwara/sssftp/pull/102
- Ask for the streams of a download with If-Match by @fujiwara in https://github.com/fujiwara/sssftp/pull/103
- Bump the pins of the client run and the test backends by @github-actions[bot] in https://github.com/fujiwara/sssftp/pull/80

## [v0.1.1](https://github.com/fujiwara/sssftp/compare/v0.1.0...v0.1.1) - 2026-12-09

- Record the host key algorithm in login events by @fujiwara in https://github.com/fujiwara/sssftp/pull/84
- cmd/sssftp: accept several host keys by @fujiwara in https://github.com/fujiwara/sssftp/pull/86
- Tell clients that have logged in of all host keys by @fujiwara in https://github.com/fujiwara/sssftp/pull/87

## [v0.1.0](https://github.com/fujiwara/sssftp/commits/v0.1.0) - 2026-12-02

- Test against s3rp as a second backend by @fujiwara in https://github.com/fujiwara/sssftp/pull/5
- Rate limit authentication attempts by @fujiwara in https://github.com/fujiwara/sssftp/pull/21
- Limit connections and close idle ones by @fujiwara in https://github.com/fujiwara/sssftp/pull/22
- Add graceful shutdown by @fujiwara in https://github.com/fujiwara/sssftp/pull/23
- Add the PROXY protocol to the reference server by @fujiwara in https://github.com/fujiwara/sssftp/pull/24
- Add an observer interface, and metrics and traces with OpenTelemetry by @fujiwara in https://github.com/fujiwara/sssftp/pull/25
- Review the SSH server configuration by @fujiwara in https://github.com/fujiwara/sssftp/pull/26
- Requests around the close of an upload: an sshfs scenario, and no rename of open files by @fujiwara in https://github.com/fujiwara/sssftp/pull/27
- Warn when the home directory of a login is not there by @fujiwara in https://github.com/fujiwara/sssftp/pull/28
- Let the embedding program decide the size of each part by @fujiwara in https://github.com/fujiwara/sssftp/pull/30
- Document how to turn off uploads to a temporary name by @fujiwara in https://github.com/fujiwara/sssftp/pull/31
- Add timeouts and a retry setting for calls to S3 by @fujiwara in https://github.com/fujiwara/sssftp/pull/32
- Client run: scenarios for resuming an upload by @fujiwara in https://github.com/fujiwara/sssftp/pull/33
- Bump the pins of the client run with a weekly pull request by @fujiwara in https://github.com/fujiwara/sssftp/pull/34
- Add a load test, and keep one read buffer per download by @fujiwara in https://github.com/fujiwara/sssftp/pull/35
- Limit the open files of a connection and the uploads of the server by @fujiwara in https://github.com/fujiwara/sssftp/pull/38
- Add limits per tenant by @fujiwara in https://github.com/fujiwara/sssftp/pull/40
- Let the buffer of the first part of an upload grow by @fujiwara in https://github.com/fujiwara/sssftp/pull/42
- Close idle connections after 30 minutes by default by @fujiwara in https://github.com/fujiwara/sssftp/pull/44
- Compare with AWS Transfer Family by @fujiwara in https://github.com/fujiwara/sssftp/pull/45
- Bump jdx/mise-action from 5.2.9 to 5.3.0 by @dependabot[bot] in https://github.com/fujiwara/sssftp/pull/37
- Bump actions/setup-go from 7.0.0 to 7.1.0 by @dependabot[bot] in https://github.com/fujiwara/sssftp/pull/2
- Bump Songmu/tagpr from 1.21.0 to 1.22.0 by @dependabot[bot] in https://github.com/fujiwara/sssftp/pull/3
- Bump goreleaser/goreleaser-action from 7.2.3 to 7.3.0 by @dependabot[bot] in https://github.com/fujiwara/sssftp/pull/4
- Add a guide to writing a production server, and bring the README up to date by @fujiwara in https://github.com/fujiwara/sssftp/pull/46
- Emit events for what failed by @fujiwara in https://github.com/fujiwara/sssftp/pull/48
- Keep the read window in a ring, and count the streams of a read by @fujiwara in https://github.com/fujiwara/sssftp/pull/50
- Document that rclone must keep its chunk size at 32k by @fujiwara in https://github.com/fujiwara/sssftp/pull/52
- Let the load test run against SFTPGo by @fujiwara in https://github.com/fujiwara/sssftp/pull/54
- Start the read window at 2 MiB, and make it 4 MiB when a request misses by @fujiwara in https://github.com/fujiwara/sssftp/pull/57
- Document the transfers next to SFTPGo by @fujiwara in https://github.com/fujiwara/sssftp/pull/59
- Add a limit on connections per client address by @fujiwara in https://github.com/fujiwara/sssftp/pull/60
- Check AWS Transfer Family on a real server, and record what it does by @fujiwara in https://github.com/fujiwara/sssftp/pull/62
- Rename files above 5 GiB, up to a size the deployment sets by @fujiwara in https://github.com/fujiwara/sssftp/pull/63
- Test the uploader with scenarios made from data by @fujiwara in https://github.com/fujiwara/sssftp/pull/69
- Test the reader with scenarios made from data by @fujiwara in https://github.com/fujiwara/sssftp/pull/70
- Test the copy in parts with scenarios made from data by @fujiwara in https://github.com/fujiwara/sssftp/pull/71
- Test the shutdown and the idle timeout in virtual time by @fujiwara in https://github.com/fujiwara/sssftp/pull/72
- Add a chaos run against a real server by @fujiwara in https://github.com/fujiwara/sssftp/pull/73
- Close the connections to the storage service with the SFTP connection by @fujiwara in https://github.com/fujiwara/sssftp/pull/76
- Share one HTTP client to the storage service between all SFTP connections by @fujiwara in https://github.com/fujiwara/sssftp/pull/77
- Update the comparison with SFTPGo, and make running it a rule by @fujiwara in https://github.com/fujiwara/sssftp/pull/79
