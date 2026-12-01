# 0025: The home directory is checked after a login, and only warned about

- Status: Accepted
- Date: 2026-12-01

## Context

A login succeeded with any home directory. A user whose home directory did not exist, or whose credentials could not reach it, got "no such file" for everything, and nothing on the server said why.

Three ways to deal with it were considered: do nothing and leave the validity of a home directory to the authenticator, warn, or refuse the login.

## Decision

Check the home directory after each login and warn: a log line and a `home_unavailable` event. Never refuse the login.

Run the check in the background so that it does not delay the session. Do not check `/`.

Let the embedding program turn the check off (`DisableHomeDirectoryCheck`).

## Consequences

- A wrong home directory shows up on the server at the first login, with the user and the reason.
- A deployment that creates a user's bucket after the user can still let the user log in.
- Each login with a home directory other than `/` costs one or two requests to S3, made with the user's credentials.
- The warning can come after the client's first requests have already failed.
- Rejected: refusing the login. It would lock users out for a condition that may be temporary or intended, and it would make a login depend on the storage service being reachable for one more request.
