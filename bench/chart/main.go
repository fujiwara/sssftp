// Command chart draws the medians of bench/compare.sh as the figures of
// docs/sftpgo-comparison.md. See bench/README.md.
//
//	go run ./bench/chart bench/compare docs/img
//
// It reads medians.results.tsv and medians.small.tsv from the first
// directory and writes four SVG files into the second: a figure for the
// cases of one file per connection and one for the small files, each for a
// light and for a dark page.
package main

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// A row is one case of one server: what identifies the case, then the
// medians.
type row struct {
	mode   string // upload or download
	label  [2]string
	server string // sssftp, sssftp-files or sftpgo
	values map[string]float64
}

// A metric is one column of panels.
type metric struct {
	key, title string
	// higher says which way is the better one: a longer bar, or a shorter.
	higher bool
}

// A figure is a grid of panels: a row for uploads and one for downloads, a
// column for each metric.
type figure struct {
	file, title, desc, groups string
	metrics                   []metric
	rows                      []row
}

type theme struct {
	suffix                               string
	surface, text, muted, grid, baseline string
	series                               [3]string // as servers
}

// The colors are the first three of a palette of which any two can be
// told apart with any kind of color vision, stepped for each surface.
// SFTPGo has the second, as it had before sssftp had two bars.
var themes = []theme{
	{"", "#ffffff", "#191919", "#666666", "#e7e7e7", "#b4b4b4", [3]string{"#257de0", "#00b894", "#f47230"}},
	{"-dark", "#191919", "#efefef", "#9c9c9c", "#303030", "#5c5c5c", [3]string{"#338ced", "#00a888", "#e76624"}},
}

// The servers of a run, in the order of their bars: sssftp as it is by
// default, sssftp with the parts of uploads in files (UploadSpoolDir), and
// SFTPGo. A figure has those that its medians have.
var servers = [3]string{"sssftp", "sssftp-files", "sftpgo"}
var serverNames = [3]string{"sssftp", "sssftp, upload parts in files", "SFTPGo"}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: chart DIRECTORY-OF-MEDIANS DIRECTORY-OF-FIGURES")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "chart:", err)
		os.Exit(1)
	}
}

func run(in, out string) error {
	// mode conns mib | server | seconds rate idle peak cpu temp per-connection
	transfers, err := read(filepath.Join(in, "medians.results.tsv"), 3, func(f []string) [2]string {
		return [2]string{f[1], f[2] + " MiB"}
	})
	if err != nil {
		return err
	}
	// mode conns files kib | server | seconds rate idle peak cpu temp per-connection
	small, err := read(filepath.Join(in, "medians.small.tsv"), 4, func(f []string) [2]string {
		size := f[3] + " KiB"
		if kib, err := strconv.Atoi(f[3]); err == nil && kib >= 1024 && kib%1024 == 0 {
			size = strconv.Itoa(kib/1024) + " MiB"
		}
		return [2]string{f[2] + " files", "of " + size}
	})
	if err != nil {
		return err
	}
	figures := []figure{
		{
			file:   "sftpgo-comparison-transfers",
			title:  "One file per connection: sssftp, without and with the parts of uploads in files, and SFTPGo",
			desc:   "Bars of throughput, peak memory and processor time of sssftp, of sssftp with the parts of uploads in files, and of SFTPGo, for uploads and downloads with 1, 10, 50 and 100 connections. The figures are in the table that follows.",
			groups: "connections, and the size of the file of each",
			metrics: []metric{
				{"rate", "Throughput, MiB/s", true},
				{"peak", "Peak memory, MiB", false},
				{"cpu", "Processor time, s", false},
			},
			rows: transfers,
		},
		{
			file:   "sftpgo-comparison-small-files",
			title:  "Small files over 50 connections: sssftp, without and with the parts of uploads in files, and SFTPGo",
			desc:   "Bars of files per second, peak memory and processor time of sssftp, of sssftp with the parts of uploads in files, and of SFTPGo, for uploads and downloads of small files over 50 connections. The figures are in the table that follows.",
			groups: "files of each connection, and their size",
			metrics: []metric{
				{"rate", "Files per second", true},
				{"peak", "Peak memory, MiB", false},
				{"cpu", "Processor time, s", false},
			},
			rows: small,
		},
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	for _, f := range figures {
		for _, th := range themes {
			name := filepath.Join(out, f.file+th.suffix+".svg")
			if err := os.WriteFile(name, []byte(f.svg(th)), 0o644); err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, "figure:", name)
		}
	}
	return nil
}

// read reads the medians of a kind of cases: keys columns that say which
// case, the server, and the medians.
func read(name string, keys int, label func([]string) [2]string) ([]row, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	columns := []string{"seconds", "rate", "idle", "peak", "cpu", "temp", "per-connection"}
	var rows []row
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Split(sc.Text(), "\t")
		if len(fields) != keys+1+len(columns) {
			return nil, fmt.Errorf("%s: %d columns in %q, want %d", name, len(fields), sc.Text(), keys+1+len(columns))
		}
		r := row{mode: fields[0], label: label(fields), server: fields[keys], values: map[string]float64{}}
		for i, c := range columns {
			v, err := strconv.ParseFloat(fields[keys+1+i], 64)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			r.values[c] = v
		}
		rows = append(rows, r)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%s: no medians", name)
	}
	return rows, nil
}

// ticks returns the step and the top of an axis from zero that holds max,
// with four to six round steps.
func ticks(max float64) (step, top float64) {
	if max <= 0 {
		return 1, 1
	}
	exp := math.Pow(10, math.Floor(math.Log10(max)))
	for _, m := range []float64{0.2, 0.25, 0.5, 1, 2, 2.5, 5, 10} {
		step = m * exp
		if max/step <= 5 {
			break
		}
	}
	return step, math.Ceil(max/step-1e-9) * step
}

// number writes a tick: whole numbers with a comma for the thousands.
func number(v float64) string {
	if v != math.Trunc(v) {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	s := strconv.Itoa(int(v))
	if len(s) > 3 {
		s = s[:len(s)-3] + "," + s[len(s)-3:]
	}
	return s
}

const (
	width      = 860
	top        = 62  // the legend and the titles of the columns
	plotHeight = 150 // of a panel
	rowHeight  = 208 // a panel, its labels, and the space under them
	left       = 30  // the names of the rows
	gutter     = 46  // the ticks of a panel
	right      = 8
	bottom     = 22 // what the groups are
)

func (f figure) svg(th theme) string {
	modes := []string{"upload", "download"}
	// the groups, in the order of the medians
	var groups [][2]string
	seen := map[[2]string]bool{}
	for _, r := range f.rows {
		if !seen[r.label] {
			seen[r.label] = true
			groups = append(groups, r.label)
		}
	}
	value := func(mode string, group [2]string, server, key string) (float64, bool) {
		for _, r := range f.rows {
			if r.mode == mode && r.label == group && r.server == server {
				return r.values[key], true
			}
		}
		return 0, false
	}
	height := top + rowHeight*len(modes) + bottom
	panel := float64(width-left-right) / float64(len(f.metrics))
	plotWidth := panel - gutter - 14

	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	w(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" role="img" aria-labelledby="title desc" font-family="system-ui, -apple-system, 'Segoe UI', Helvetica, Arial, sans-serif" font-size="11">`, width, height, width, height)
	w(`<title id="title">%s</title>`, f.title)
	w(`<desc id="desc">%s</desc>`, f.desc)
	w(`<rect width="%d" height="%d" rx="6" fill="%s"/>`, width, height, th.surface)
	// the legend
	x := float64(left)
	var shown []int // the servers that have medians
	for i, server := range servers {
		if !slices.ContainsFunc(f.rows, func(r row) bool { return r.server == server }) {
			continue
		}
		shown = append(shown, i)
		w(`<rect x="%.1f" y="14" width="12" height="12" rx="3" fill="%s"/>`, x, th.series[i])
		w(`<text x="%.1f" y="24.5" font-size="12" fill="%s">%s</text>`, x+18, th.text, serverNames[i])
		x += 18 + 6.6*float64(len(serverNames[i])) + 22
	}
	for mi, m := range f.metrics {
		x0 := float64(left) + panel*float64(mi) + gutter
		// one scale for a column, so that uploads and downloads compare
		max := 0.0
		for _, r := range f.rows {
			max = math.Max(max, r.values[m.key])
		}
		step, axisTop := ticks(max)
		// which way is the better one, said with the title: the bars of
		// one column are the longer the better, those of another the
		// shorter
		better := "↓ lower is better"
		if m.higher {
			better = "↑ higher is better"
		}
		w(`<text x="%.1f" y="50" font-size="12" fill="%s"><tspan font-weight="600">%s</tspan><tspan dx="8" font-size="11" fill="%s">%s</tspan></text>`, x0, th.text, m.title, th.muted, better)
		for ri, mode := range modes {
			y0 := float64(top + rowHeight*ri)
			base := y0 + plotHeight
			for v := 0.0; v <= axisTop+step/2; v += step {
				y := base - v/axisTop*plotHeight
				color := th.grid
				if v == 0 {
					color = th.baseline
				}
				w(`<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" stroke="%s" stroke-width="1"/>`, x0, x0+plotWidth, y, y, color)
				w(`<text x="%.1f" y="%.1f" text-anchor="end" fill="%s">%s</text>`, x0-6, y+3.5, th.muted, number(v))
			}
			slot := plotWidth / float64(len(groups))
			bar := math.Min(22, (slot-14)/float64(len(shown)))
			bars := float64(len(shown))*(bar+2) - 2
			for gi, g := range groups {
				center := x0 + slot*(float64(gi)+0.5)
				for n, si := range shown {
					v, ok := value(mode, g, servers[si], m.key)
					if !ok {
						continue
					}
					// the bars with the surface between them
					bx := center - bars/2 + float64(n)*(bar+2)
					h := math.Max(v/axisTop*plotHeight, 1)
					r := math.Min(4, h)
					w(`<path d="M%.1f %.1fV%.1fa%.1f %.1f 0 0 1 %.1f -%.1fH%.1fa%.1f %.1f 0 0 1 %.1f %.1fV%.1fZ" fill="%s"/>`,
						bx, base, base-h+r, r, r, r, r, bx+bar-r, r, r, r, r, base, th.series[si])
				}
				w(`<text x="%.1f" y="%.1f" text-anchor="middle" fill="%s">%s</text>`, center, base+15, th.text, g[0])
				w(`<text x="%.1f" y="%.1f" text-anchor="middle" fill="%s">%s</text>`, center, base+28, th.muted, g[1])
			}
		}
	}
	for ri, mode := range modes {
		y := float64(top+rowHeight*ri) + plotHeight/2
		w(`<text transform="translate(16 %.1f) rotate(-90)" text-anchor="middle" font-size="12" font-weight="600" fill="%s">%s</text>`, y, th.text, strings.ToUpper(mode[:1])+mode[1:]+"s")
	}
	w(`<text x="%d" y="%d" fill="%s">Under the bars: %s. Each bar is the median of the rounds.</text>`, left, height-10, th.muted, f.groups)
	w(`</svg>`)
	return b.String()
}
