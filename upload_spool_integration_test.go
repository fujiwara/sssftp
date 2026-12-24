package sssftp_test

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/fujiwara/s3fault"
	"github.com/fujiwara/sssftp"
	"golang.org/x/crypto/ssh"
)

// envUploadSpool, if set, runs every test with the parts of uploads in
// files.
const envUploadSpool = "SSSFTP_TEST_UPLOAD_SPOOL"

// With a directory for the parts of uploads, files of every size arrive
// as they were sent, and nothing is left in the directory.
func TestUploadWithPartsInFiles(t *testing.T) {
	dir := t.TempDir()
	env, faults := setupFaults(t, func(srv *sssftp.Server) { srv.UploadSpoolDir = dir })
	c := env.client(t)
	for name, size := range map[string]int{
		"empty.bin":     0,
		"small.bin":     1000,
		"megabyte.bin":  1 << 20,
		"below.bin":     sssftp.DefaultPartSize - 1,
		"part.bin":      sssftp.DefaultPartSize,
		"parts.bin":     2*sssftp.DefaultPartSize + 12345,
		"more-part.bin": 5 * sssftp.DefaultPartSize,
	} {
		data := randomData(t, size)
		putFile(t, c, env.path(name), data)
		if got := env.object(t, name); !bytes.Equal(got, data) {
			t.Errorf("%s: %d bytes are stored that are not the %d sent", name, len(got), size)
		}
	}
	// A part that has to be sent twice is read from its file twice.
	faults.FailNext(s3fault.UploadPart, 2, s3fault.ConnError)
	data := randomData(t, 3*sssftp.DefaultPartSize)
	putFile(t, c, env.path("again.bin"), data)
	if got := env.object(t, "again.bin"); !bytes.Equal(got, data) {
		t.Errorf("a file whose parts were sent twice: %d bytes are stored that are not the %d sent", len(got), len(data))
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("%d files are left in the directory", len(entries))
	}
}

// A Server whose directory for the parts cannot be written to does not
// start.
func TestUploadSpoolDir(t *testing.T) {
	serve := func(dir string) (string, error) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		var logs bytes.Buffer
		srv := &sssftp.Server{
			HostKeys:              []ssh.Signer{newSigner(t)},
			PasswordAuthenticator: &sssftp.AccessKeyAuthenticator{},
			UploadSpoolDir:        dir,
			Logger:                slog.New(slog.NewTextHandler(&logs, nil)),
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err = srv.Serve(ctx, l)
		return logs.String(), err
	}
	const warning = "can be used by others"

	t.Run("that cannot be made", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := serve(filepath.Join(file, "below")); err == nil || !strings.Contains(err.Error(), "UploadSpoolDir") {
			t.Errorf("Serve returned %v", err)
		}
	})
	t.Run("that is missing", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "missing")
		logs, err := serve(dir)
		if err != nil && strings.Contains(err.Error(), "UploadSpoolDir") {
			t.Fatal(err)
		}
		if _, err := os.Stat(dir); err != nil {
			t.Error(err)
		}
		if strings.Contains(logs, warning) {
			t.Errorf("a warning for a directory that was made: %s", logs)
		}
	})
	t.Run("that others can use", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no such modes")
		}
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		logs, err := serve(dir)
		if err != nil && strings.Contains(err.Error(), "UploadSpoolDir") {
			t.Fatal(err)
		}
		if !strings.Contains(logs, warning) {
			t.Errorf("no warning: %s", logs)
		}
	})
}
