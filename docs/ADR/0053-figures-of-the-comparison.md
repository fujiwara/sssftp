# 0053: The figures of the comparison are SVG files made by the run

- Status: Accepted
- Date: 2026-12-21

## Context

`docs/sftpgo-comparison.md` had two tables of medians, twenty-four rows in all, and the reader had to compare neighbouring rows to see anything. Figures make that visible at a glance. The page is updated after every change that may affect performance, so a figure has to change with the tables, and must not be something drawn by hand that goes stale.

## Decision

`bench/compare.sh` writes the figures together with the tables, from the same medians, with a small Go program (`bench/chart`) that writes SVG files into `docs/img/`. There is a file for a light and one for a dark page, and the page picks one with a `<picture>` element. The tables stay, under the figures.

## Consequences

- Tables and figures cannot differ: both are made of the medians that the run keeps, and `TABLES_ONLY=1` makes both again.
- No tool is needed that the repository does not already need. A plotting library or program would have been one more thing to install and pin for one page.
- SVG is text: a new run shows as a diff, and the files are small.
- The program draws these two figures and nothing else. Another kind of figure is code to write.
- The colors are fixed in the program: two that can be told apart with any kind of color vision, chosen for each of the two surfaces. One of them has little contrast on a white page, which is why the tables stay.
- An image in a Markdown page cannot show a value under the pointer. The tables have the values.
- Rejected: PNG files. They need a renderer, are larger, and say nothing in a diff.
- Rejected: Mermaid charts in the page. Its bar charts have no groups of two series with a legend, and no panels.
