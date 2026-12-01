# 0029: One read buffer per open file

- Status: Superseded by 0036 in how the buffer is kept and how large it is; one buffer for as long as the file is open stands
- Date: 2026-12-01

## Context

A file opened for reading keeps a window of the data most recently read from its stream, to serve requests that arrive out of order (docs/design/filesystem.md). The window was kept by making a new buffer whenever the old one had grown past twice the window and copying the tail over.

The load test showed what that cost. Downloads used as much memory as uploads, about 40 MiB each with ten at once, although the window is 4 MiB: a new buffer of several megabytes for every few megabytes read is garbage faster than it is collected.

## Decision

Keep one buffer for as long as the file is open, and make room in it by moving the window to its front.

Size it for the window, a skip ahead, and one request: 9 MiB, or the size of the object if that is less. Make room before a skip ahead is read, so that the buffer does not grow, and never at the cost of data the request at hand is served from. A single request of more than 1 MiB can still make it grow.

Keep the buffer across a seek, which starts a new stream.

## Consequences

- A download costs about half the resident memory it did, and downloads are about half again as fast, on the machine of the load test.
- A file that is read a little and then left open holds more than before: the whole buffer, 9 MiB for a file that large, from its first read until it is closed, where it held 4 MiB. A client that reads the start of many large files and keeps them open therefore costs more than twice what it did. That trade is made for the continuous downloads, which are the common case, and it makes a limit on the files a connection may have open matter more.
- A client that opens many files and reads none holds nothing: the buffer is made at the first read.
- Moving the window costs a copy of up to 4 MiB for every 4 MiB read, which is what making a new buffer cost too.
- The same was tried for the part buffers of uploads and brought nothing measurable, so uploads still make a buffer per part.
