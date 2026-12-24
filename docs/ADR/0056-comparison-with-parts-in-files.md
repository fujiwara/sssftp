# 0056: The comparison runs sssftp with the parts of uploads in files too

- Status: Accepted
- Date: 2026-12-24

## Context

The comparison with SFTPGo ([sftpgo-comparison.md](../sftpgo-comparison.md)) ran sssftp with its defaults, which keep everything in memory, next to a server that passes every transfer through a temporary file. Since [ADR 0054](0054-upload-parts-in-encrypted-files.md) sssftp can keep the parts of uploads in files as well (`UploadSpoolDir`). What that costs was measured once by hand and written down in [load-test.md](../load-test.md#upload-parts-in-files), apart from the yardstick and from the runs that are repeated after every change.

## Decision

- `bench/compare.sh` runs three servers in turn: sssftp with its defaults, sssftp with `-upload-spool-dir`, and SFTPGo. All cases are run with all three, the downloads too, though the setting does not touch them.
- The directory of the parts is in the directory of the run, on the disk of the repository, and is made by the gateway.
- The tables have a row for each, and the figures a bar: the third color of the palette for the new one, between the two there were, which keep their colors ([ADR 0053](0053-figures-of-the-comparison.md)).
- The table of small files has the column of temporary files too.

## Consequences

- What the setting costs and saves is measured again with every run of the comparison, on the same day and machine as what it is compared with.
- The run takes half as long again: about ten minutes.
- The downloads of the two sssftp differ by what one run differs from the next, and show how much that is.
- A figure has three bars for each case and is closer to its limit: a fourth server would need another figure.
- The runs kept from before have no third server. `TABLES_ONLY=1` refuses them, and the comparison is to be run again.
- The measurement in load-test.md stays as the record of the day the setting was added. The comparison is where its figures are kept up to date.
- Rejected: the cases of uploads only for the third server. It would save a few minutes and leave holes in the tables and figures.
- Rejected: a page of its own for the setting. Its reason to exist is what the comparison showed, and the reader wants the three side by side.
