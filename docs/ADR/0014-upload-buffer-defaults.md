# 0014: Default upload concurrency and reorder buffer size

- Status: Accepted
- Date: 2026-12-01

## Context

ADR 0007 bounds the memory of an upload by the upload concurrency and the reorder buffer limit, and ADR 0008 fixes the part size at 8 MiB. The two limits need defaults.

Clients keep a bounded number of writes in flight. OpenSSH sends 32 KiB writes with up to 64 outstanding, about 2 MiB. Data can only be out of order within that window.

## Decision

Default to an upload concurrency of 2 parts per file and a reorder buffer of 16 MiB per file. Both are `Server` settings.

## Consequences

- One upload uses at most about 40 MiB: the part being filled, two parts being uploaded, and the reorder buffer.
- 16 MiB leaves a wide margin over what known clients send out of order.
- Memory use of the server scales with the number of concurrent uploads. A limit on connections is needed before production use (see ADR 0010).
