package sssftp_test

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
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
func TestUploadSpoolDirThatIsMissing(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	srv := &sssftp.Server{
		HostKeys:              []ssh.Signer{newSigner(t)},
		PasswordAuthenticator: &sssftp.AccessKeyAuthenticator{},
		UploadSpoolDir:        filepath.Join(t.TempDir(), "missing"),
	}
	if err := srv.Serve(context.Background(), l); err == nil || !strings.Contains(err.Error(), "UploadSpoolDir") {
		t.Errorf("Serve returned %v", err)
	}
}
