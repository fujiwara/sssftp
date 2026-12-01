# 0028: Pins are bumped by a weekly pull request

- Status: Accepted
- Date: 2026-12-01

## Context

The client compatibility run pins the clients it tests and the backends it tests against (ADR 0015, ADR 0017), so that a run changes only when the gateway does. Pins that nobody moves go stale: the run would keep testing clients nobody uses any more, and miss what a new release of a client does. ADR 0015 left the bumping to hand.

Dependabot does not know the places these pins are in: mise configuration files, a version in a Python script header, and a download URL with a checksum.

## Decision

Add `clients/bump.sh`, which moves every pin to the latest release, and a weekly workflow that runs it and opens one pull request on a fixed branch, or rewrites the one that is open. This follows fujiwara/s3rp.

Hold a release back for a week before it is taken.

The workflow does not merge. A pull request opened with the workflow's token does not start other workflows, so a person approves its checks and merges it when the `test` and `clients` runs have passed.

## Consequences

- A new release of a client is tested within about two weeks of its publication, and what it breaks shows in a pull request, not on the main branch.
- Merging stays a person's decision, at the cost of a click to start the checks.
- The week of delay is some protection against a release that is withdrawn or malicious. It is no guarantee.
- WinSCP has no published checksum. The script pins what the download site serves on the day of the bump, which the pull request shows.
- sshfs and psftp are not pinned and not bumped: they follow the runner image.
- The workflow has permission to push a branch and to open pull requests in this repository.
