# 0026: The part size is decided by the embedding program

- Status: Accepted
- Date: 2026-12-01
- Supersedes: [0008](0008-fixed-8mib-part-size.md)

## Context

ADR 0008 fixed the part size at 8 MiB. With the 10,000 parts S3 allows, that limits an upload to about 78 GiB, and the limit could not be changed without changing the library. ADR 0008 noted that growing the part size as an upload proceeds could come later.

The size of a file is not known when its upload starts, so one size for all parts trades the limit against the memory of every upload, small or large. How large files get, and how much memory an instance has, are known to the operator, not to the library.

## Decision

Add `Server.PartSize`, a function from the part number to the size of that part (`PartSizer`). Without it every part has 8 MiB, as before.

Provide `SteppedPartSize`, which builds one that changes the size at given part numbers, `FixedPartSize`, and `MaxUploadSize`, which tells the largest file a `PartSizer` allows.

Sizes outside what S3 accepts for a part (5 MiB to 5 GiB) are refused: by `SteppedPartSize` when it is called, and for any other `PartSizer` at the part it returns one for, which fails the upload there.

The reference server keeps the default and has no flag for it.

## Consequences

- An operator can allow files far larger than 78 GiB, up to what S3 accepts for an object.
- With parts that grow, small files cost what they did, and only an upload that gets large uses more memory.
- The memory of an upload is no longer one number: it depends on how far into the file the upload is. The largest part size times three (the part being filled and two being uploaded) is what an operator must plan for per concurrent large upload.
- A `PartSizer` is called for every part of every upload and must be fast and safe for concurrent use.
- A mistake in a hand-written `PartSizer` shows only when an upload reaches the part it is wrong for. `MaxUploadSize` checks all parts at start, for those who call it.
