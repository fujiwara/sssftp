package main

import "testing"

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{
		"5368709120": 5 << 30,
		"100GiB":     100 << 30,
		"512MiB":     512 << 20,
		"2TiB":       2 << 40,
		"1":          1,
	} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "-1", "GiB", "5GB", "1.5GiB", "9999999999TiB", "ten"} {
		if got, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) = %d, want an error", in, got)
		}
	}
}

func TestMaxRenameSizeFlag(t *testing.T) {
	o, err := parseOptions([]string{"-max-rename-size", "100GiB"})
	if err != nil {
		t.Fatal(err)
	}
	if o.maxRenameSize != 100<<30 {
		t.Errorf("maxRenameSize = %d, want %d", o.maxRenameSize, int64(100<<30))
	}
	if o, err = parseOptions(nil); err != nil || o.maxRenameSize != 0 {
		t.Errorf("without the flag: %d, %v, want 0 for the default of the library", o.maxRenameSize, err)
	}
	if _, err = parseOptions([]string{"-max-rename-size", "lots"}); err == nil {
		t.Error("an invalid size was accepted")
	}
}
