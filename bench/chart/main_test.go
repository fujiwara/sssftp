package main

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTicks(t *testing.T) {
	for _, c := range []struct{ max, step, top float64 }{
		{921, 200, 1000},
		{1982, 500, 2000},
		{19.7, 5, 20},
		{75.4, 20, 80},
		{2370, 500, 2500},
		{535, 200, 600},
		{1, 0.2, 1},
		{0, 1, 1},
	} {
		if step, top := ticks(c.max); step != c.step || top != c.top {
			t.Errorf("ticks(%v) = %v, %v, want %v, %v", c.max, step, top, c.step, c.top)
		}
	}
}

func TestNumber(t *testing.T) {
	for v, want := range map[float64]string{0: "0", 800: "800", 1000: "1,000", 2500: "2,500", 0.2: "0.2"} {
		if got := number(v); got != want {
			t.Errorf("number(%v) = %q, want %q", v, got, want)
		}
	}
}

// The figures are written for both kinds of cases and both pages, are
// well-formed, and have a bar for every median of the three columns: of
// three servers in one figure, and of the two that the medians of the
// other have, with no place in the legend for the third.
func TestRun(t *testing.T) {
	in, out := t.TempDir(), t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(in, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("medians.results.tsv", strings.Join([]string{
		"upload\t1\t1024\tsssftp\t7\t148\t17\t70\t12.8\t0\t53",
		"upload\t1\t1024\tsssftp-files\t7\t141\t17\t32\t17\t14\t15",
		"upload\t1\t1024\tsftpgo\t7\t149\t40\t88\t14.4\t1024\t46",
		"download\t1\t1024\tsssftp\t5.6\t188\t17\t30\t10\t0\t13",
		"download\t1\t1024\tsssftp-files\t5.6\t176\t17\t30\t10.6\t0\t13",
		"download\t1\t1024\tsftpgo\t6\t173\t40\t56\t15.8\t1023\t16",
		"upload\t10\t128\tsssftp\t3\t539\t17\t401\t10.6\t0\t38.4",
		"upload\t10\t128\tsssftp-files\t3\t402\t17\t92\t14.9\t97\t7.5",
		"upload\t10\t128\tsftpgo\t3\t474\t40\t403\t14\t1280\t36.3",
		"download\t10\t128\tsssftp\t1.4\t921\t17\t87\t7.8\t0\t7",
		"download\t10\t128\tsssftp-files\t1.4\t817\t17\t90\t7.6\t0\t7.3",
		"download\t10\t128\tsftpgo\t2.4\t580\t40\t130\t14.3\t1276\t9",
	}, "\n")+"\n")
	write("medians.small.tsv", strings.Join([]string{
		"upload\t50\t200\t64\tsssftp\t8.5\t1198\t17\t54\t22.4\t0\t0.7",
		"upload\t50\t200\t64\tsftpgo\t14\t715\t40\t495\t75.4\t0\t9.1",
		"download\t50\t40\t1024\tsssftp\t3.5\t585\t17\t146\t21.6\t0\t2.6",
		"download\t50\t40\t1024\tsftpgo\t3.7\t544\t40\t136\t26\t0\t1.9",
	}, "\n")+"\n")
	if err := run(in, out); err != nil {
		t.Fatal(err)
	}
	for name, bars := range map[string]int{
		"sftpgo-comparison-transfers.svg":        36,
		"sftpgo-comparison-transfers-dark.svg":   36,
		"sftpgo-comparison-small-files.svg":      12,
		"sftpgo-comparison-small-files-dark.svg": 12,
	} {
		b, err := os.ReadFile(filepath.Join(out, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := xml.Unmarshal(b, new(struct{})); err != nil {
			t.Errorf("%s is not well-formed: %v", name, err)
		}
		// one column is the higher the better, two the lower
		if up, down := strings.Count(string(b), "↑ higher is better"), strings.Count(string(b), "↓ lower is better"); up != 1 || down != 2 {
			t.Errorf("%s says %d times that higher is better and %d times that lower is, want 1 and 2", name, up, down)
		}
		if n := strings.Count(string(b), "<path "); n != bars {
			t.Errorf("%s has %d bars, want %d", name, n, bars)
		}
		servers := 2
		if bars == 36 {
			servers = 3
		}
		if n := strings.Count(string(b), `<rect x="`); n != servers {
			t.Errorf("%s has %d servers in its legend, want %d", name, n, servers)
		}
		if files := strings.Contains(string(b), ">sssftp, upload parts in files<"); files != (bars == 36) {
			t.Errorf("%s: the server with the parts in files is in the legend: %v", name, files)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(out, "sftpgo-comparison-small-files.svg")); !strings.Contains(string(b), ">of 1 MiB<") || !strings.Contains(string(b), ">of 64 KiB<") {
		t.Error("the sizes of the small files are not written as 64 KiB and 1 MiB")
	}
}

func TestRunWithoutMedians(t *testing.T) {
	if err := run(t.TempDir(), t.TempDir()); err == nil {
		t.Error("no error without medians")
	}
}
