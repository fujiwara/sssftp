package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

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

func TestS3MaxIdleConnsFlag(t *testing.T) {
	o, err := parseOptions([]string{"-s3-max-idle-conns", "500"})
	if err != nil || o.s3MaxIdle != 500 {
		t.Errorf("s3MaxIdle = %d, %v, want 500", o.s3MaxIdle, err)
	}
	if o, err = parseOptions(nil); err != nil || o.s3MaxIdle != 0 {
		t.Errorf("without the flag: %d, %v, want 0 for no limit", o.s3MaxIdle, err)
	}
	if _, err = parseOptions([]string{"-s3-max-idle-conns", "-1"}); err == nil {
		t.Error("a negative number was accepted")
	}
}

func writeHostKey(t *testing.T, path string, key any) ssh.PublicKey {
	t.Helper()
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer.PublicKey()
}

func TestHostKeyFlag(t *testing.T) {
	o, err := parseOptions([]string{"-host-key", "a", "-host-key", "b"})
	if err != nil || !slices.Equal(o.hostKeys, []string{"a", "b"}) {
		t.Errorf("hostKeys = %q, %v", o.hostKeys, err)
	}
	if o, err = parseOptions(nil); err != nil || len(o.hostKeys) != 0 {
		t.Errorf("without the flag: %q, %v", o.hostKeys, err)
	}
	if _, err = parseOptions([]string{"-host-key", ""}); err == nil {
		t.Error("an empty path was accepted")
	}
}

func TestLoadHostKeys(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	dir := t.TempDir()

	t.Run("no path is a temporary key", func(t *testing.T) {
		keys, err := loadHostKeys(nil, logger)
		if err != nil || len(keys) != 1 || keys[0].PublicKey().Type() != ssh.KeyAlgoED25519 {
			t.Fatalf("keys %v, %v", keys, err)
		}
	})

	t.Run("a single key is created and read again", func(t *testing.T) {
		path := filepath.Join(dir, "created")
		created, err := loadHostKeys([]string{path}, logger)
		if err != nil || len(created) != 1 {
			t.Fatalf("keys %v, %v", created, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("the key file has mode %o, want 600", perm)
		}
		again, err := loadHostKeys([]string{path}, logger)
		if err != nil || len(again) != 1 {
			t.Fatalf("keys %v, %v", again, err)
		}
		if !bytes.Equal(created[0].PublicKey().Marshal(), again[0].PublicKey().Marshal()) {
			t.Error("the key read is not the key created")
		}
	})

	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	edPath, rsaPath := filepath.Join(dir, "ed25519"), filepath.Join(dir, "rsa")
	edPub := writeHostKey(t, edPath, edKey)
	rsaPub := writeHostKey(t, rsaPath, rsaKey)

	t.Run("several keys in the order given", func(t *testing.T) {
		keys, err := loadHostKeys([]string{rsaPath, edPath}, logger)
		if err != nil || len(keys) != 2 {
			t.Fatalf("keys %v, %v", keys, err)
		}
		for i, want := range []ssh.PublicKey{rsaPub, edPub} {
			if !bytes.Equal(keys[i].PublicKey().Marshal(), want.Marshal()) {
				t.Errorf("key %d is of type %s, want %s", i, keys[i].PublicKey().Type(), want.Type())
			}
		}
		want := []string{
			"ssh-rsa " + ssh.FingerprintSHA256(rsaPub),
			"ssh-ed25519 " + ssh.FingerprintSHA256(edPub),
		}
		if got := hostKeyFingerprints(keys); !slices.Equal(got, want) {
			t.Errorf("fingerprints %q, want %q", got, want)
		}
	})

	t.Run("none of several is created", func(t *testing.T) {
		missing := filepath.Join(dir, "missing")
		if _, err := loadHostKeys([]string{edPath, missing}, logger); err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Errorf("error %v, want one that says the key does not exist", err)
		}
		if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the missing key was created: %v", err)
		}
	})

	t.Run("a file that is not a key", func(t *testing.T) {
		bad := filepath.Join(dir, "bad")
		if err := os.WriteFile(bad, []byte("not a key"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, paths := range [][]string{{bad}, {edPath, bad}} {
			if _, err := loadHostKeys(paths, logger); err == nil || !strings.Contains(err.Error(), bad) {
				t.Errorf("error %v, want one that names the file", err)
			}
		}
	})
}

func TestHostKeyUpdateFlag(t *testing.T) {
	if o, err := parseOptions(nil); err != nil || !o.hostKeyUpdate {
		t.Errorf("without the flag: %v, %v, want true", o.hostKeyUpdate, err)
	}
	if o, err := parseOptions([]string{"-host-key-update=false"}); err != nil || o.hostKeyUpdate {
		t.Errorf("-host-key-update=false: %v, %v", o.hostKeyUpdate, err)
	}
}

func TestUploadSpoolDirFlag(t *testing.T) {
	if o, err := parseOptions(nil); err != nil || o.uploadSpoolDir != "" {
		t.Errorf("without the flag: %q, %v, want parts in memory", o.uploadSpoolDir, err)
	}
	if o, err := parseOptions([]string{"-upload-spool-dir", "/var/spool/sssftp"}); err != nil || o.uploadSpoolDir != "/var/spool/sssftp" {
		t.Errorf("-upload-spool-dir: %q, %v", o.uploadSpoolDir, err)
	}
}
