# 0015: Client compatibility run with real SFTP clients

- Status: Accepted
- Date: 2026-12-01

## Context

The integration tests use one SFTP client library, `github.com/pkg/sftp`. Real clients differ in what they send: which rename they use, whether they upload to a temporary name, whether they set attributes after an upload, how they open files, and what they expect when a session ends. Those differences decide whether the gateway works for users, and they cannot be seen through one library.

fujiwara/s3rp has a run of this kind for S3 clients.

## Decision

Add a client compatibility run under `clients/`, modelled on the one of s3rp:

- client-independent scenarios as runn runbooks, written in terms of verbs
- one definition per client that maps each verb to a command line
- checks that read the backend directly
- `expected.tsv`, an exact list of expected failures with reasons
- a report of what each client sent, taken from the gateway's debug log

It runs in its own workflow, weekly and on demand, not on every push.

## Consequences

- A behavior only one client has is found before a user finds it. The first run found that `scp` fails without an exit status of the session.
- The run needs FUSE and Wine, and takes minutes, which is why it is not part of the checks of every push.
- sshfs and psftp come from the runner's packages and are not pinned, so a run can change when the runner image does.
- Pins are bumped by hand for now. s3rp automates this with a weekly workflow, which can be added later.
