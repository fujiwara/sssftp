# Client compatibility

Runs SFTP clients that real deployments use against sssftp and checks that
what they do works. The integration tests drive the gateway with one
client library (`github.com/pkg/sftp`); this run uses the client programs
themselves, so a request, a sequence of requests or an expectation only
one client has is found here. What was found is in
[docs/clients.md](../docs/clients.md).

```console
$ ./clients/run.sh                 # every client in clients/defs
$ ./clients/run.sh openssh rclone  # the named ones
$ BACKEND=s3rp ./clients/run.sh    # default: versitygw
```

It needs mise, Go, FUSE and `sshfs` for sshfs, `psftp` (putty-tools) for
PuTTY, and Wine (32-bit, with xvfb) for WinSCP. It starts the backend on a
directory of its own, and for every client an sssftp serving a bucket of
its own, and runs every scenario against it. The backend is versitygw, or
with `BACKEND=s3rp` the [s3rp](https://github.com/fujiwara/s3rp) gateway
in front of its in-process object store (its `s3tests-harness`). The report is
`clients/work/results/report.md`: a client × scenario table, the expected
failures, and for each client its SSH version string and the SFTP
requests it sent.

## Layout

- `scenarios/*.yml` — what is checked, as [runn](https://github.com/k1LoW/runn)
  runbooks. They are client-independent: a step runs a *verb*
  (`{{ vars.client.verbs.put }}`) with its arguments in shell variables.
- `defs/<client>.yml` — how one client does each verb, one command line
  per verb, and what points it at the gateway (`env`, and a `setup` /
  `teardown` script for a client that needs a config file or a mount). A
  scenario using a verb the client lacks is skipped and reported as such.
- `own/<client>/*.yml` — scenarios for one client only, for what verbs do
  not express (sshfs: renaming files the moment they are written).
- `lib/` — the verbs of clients that need more than one command line: a
  batch or script file, or a library.
- `bin/` — checks and preparations that go to the backend directly
  (`same-object`, `no-object`, `count-objects`, `wait-object`,
  `put-object`, `seed-objects`), so they rest neither on the client under test nor on
  the gateway.
- `expected.tsv` — every scenario expected to fail (client, scenario),
  with a category and the reason. A run fails on an unlisted failure and
  on a listed scenario that passes. `expected-s3rp.tsv` is the list for
  `BACKEND=s3rp`.
- `bump.sh` — bumps every pin (see Versions).
- `mise.toml` — runn, yq, jq and the clients mise can install, pinned.
  The backends are pinned in the repository's `mise.toml`.
  WinSCP is downloaded by its definition's `setup` through `bin/fetch`,
  pinned there by URL and SHA-256. Paramiko is pinned in
  `lib/paramiko_client.py`. sshfs and psftp are the runner's packages and
  are not pinned.

## Versions

Everything the run uses is pinned to an exact version, except sshfs and
psftp, which are the runner's packages:

| What | Where it is pinned |
|---|---|
| runn, yq, jq, uv, rclone, OpenSSH, lftp, curl | `clients/mise.toml` |
| versitygw, the s3rp harness | `mise.toml` of the repository |
| Paramiko | `lib/paramiko_client.py` |
| WinSCP | `defs/winscp.yml` and `defs/winscp-direct.yml`, by URL and SHA-256 |

`./clients/bump.sh` bumps every pin to the latest release, and a run after
it says whether the bump holds. A release is held back for a week
(`minimum_release_age` in `mise.toml`, which the script applies to the
pins outside it too): one that is withdrawn or tampered with is usually
found within days. A pin is never moved back.

The weekly `clients-bump` workflow runs the script and opens a pull
request, or updates the one it opened before. A pull request that a
workflow opens or updates with its own token does not start other
workflows, so a person starts its checks after each update: by approving
the workflows on the pull request if it offers that, or else by closing
and reopening it. Merge once the `test` and `clients` runs have passed. A
bump of a backend alone runs the client run too: `mise.toml` is among the
paths that start it.

## Logins

The gateway of a run accepts both logins, and each definition uses one:

- password: the access key ID and secret access key of the backend, as
  `ACCESS_KEY` and `SECRET_KEY`. The home directory is `/`.
- public key: the user `USER_NAME` of a static user file, with the key
  `KEY_FILE`. The home directory is `/` as well.

## What fails a scenario

- a step's `test:`, or
- a line the gateway logged at error level while the scenario ran.

Each scenario leaves, under `work/results/<client>/`, the SFTP requests
the gateway logged for it (`<scenario>.requests.jsonl`), everything else
it logged (`<scenario>.server.jsonl`), and every command with its output
(`<scenario>.log`).

## Verbs

| verb | arguments | |
|---|---|---|
| `put` | `FILE`, `KEY` | |
| `get` | `KEY`, `OUT` | |
| `list` | `PREFIX` | prints one line per entry of the directory |
| `delete` | `KEY` | |
| `rename` | `SRC`, `DST` | |
| `mkdir` | `PREFIX` | |
| `rmdir` | `PREFIX` | |
| `put_tree` | `DIR`, `PREFIX` | the contents of `DIR` end up under `PREFIX` |
| `resume` | `FILE`, `KEY` | resumes the upload of `FILE` to `KEY`, of which the first part is stored |

`KEY`, `PREFIX`, `SRC` and `DST` are relative to the client's bucket: the
SFTP path is `/$BUCKET/$KEY`. The arguments are shell variables, not
environment: a verb that runs a script passes them on its command line.
In the environment are `HOST`, `PORT`, `BUCKET`, `ACCESS_KEY`,
`SECRET_KEY`, `USER_NAME`, `KEY_FILE`, `KNOWN_HOSTS` (the gateway's host
key as a known_hosts file), `HOST_FINGERPRINT` (the same as
`SHA256:<base64>`), `SSH_OPTS` (options for OpenSSH programs: the key,
the known_hosts file, nothing of the caller's configuration), `LIB`,
`TOOLS` (where `setup` keeps a downloaded client), `STATE_DIR` (a
directory for the client's own configuration) and `GATEWAY_LOG` (the log
of the gateway, which `wait-uploads-ended` reads to wait for the end of
an upload that a client does not wait for itself).

## Adding a client

Pin it in `mise.toml` if mise has it, write `defs/<client>.yml`, run it
(`./clients/run.sh <client>`), and look at the failures: one that is the
client's own doing goes in `expected.tsv`; one that is the gateway's is a
bug to fix or a decision to record. Add the client to docs/clients.md.

## Writing a scenario

Things runn does that are easy to trip on:

- `vars.client` is the client definition, so a verb name must be an
  identifier (`put_tree`, not `put-tree`).
- A command with an expression (`{{ ... }}`) and, anywhere in it, a colon
  followed by a space is run as one broken line, its newlines escaped.
  Keep ": " out of such commands.
- A command stops at its first line that fails. To go on after a verb
  that may fail, put `|| ...` on its line. A verb that must not be
  excused that way, because it could not even tell what happened, ends
  the step itself with `exit`.
- A scenario that would pass without doing anything proves nothing: check
  the result through `same-object` / `no-object` or the client's output,
  not the exit code alone.
