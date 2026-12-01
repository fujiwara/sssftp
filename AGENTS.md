# AGENTS.md

sssftp is an SFTP gateway for existing S3-compatible object storage, written in Go.
It is structured as a library that server implementers embed, plus a reference server.

## Development process

### Design documents: `docs/design/`

- The design of sssftp lives under `docs/design/`.
- Split the design into one file per major concept when a single file gets too large.
- `docs/design/README.md` is the table of contents. Update it whenever a design document is added, renamed, or removed.
- Design documents describe the current design. When a change alters the design, update them in the same PR.

### Architecture Decision Records: `docs/ADR/`

- Record every decision made during design as an ADR under `docs/ADR/`.
- When a PR involves a decision (a choice between alternatives, a trade-off, or a deliberate limitation), add an ADR in that PR.
- One decision per file, named `NNNN-short-title.md` with a zero-padded sequential number (e.g. `0001-path-style-namespace.md`).
- Each ADR contains:
  - **Status**: `Accepted`, or `Superseded by NNNN`
  - **Context**: the problem and the constraints
  - **Decision**: what was decided
  - **Consequences**: what follows from it, including the downsides and the alternatives that were rejected
- Do not rewrite an accepted ADR when the decision changes. Add a new ADR and mark the old one as superseded.

### Relationship between the two

- Design documents say what the design is now. ADRs say why it became that way.
- Link from a design document to the ADRs behind it where that helps the reader.
