package sssftp_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/fujiwara/s3fault"
	"github.com/fujiwara/sssftp"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// envFault names what happens to the first attempt of every call to the
// storage service, in all integration tests that do not set up the S3
// client themselves. See firstAttemptFaults.
const envFault = "SSSFTP_TEST_S3_FAULT"

// firstAttemptFaults are the faults that a caller must not notice when
// they hit the first attempt of a call: the SDK tries again, and the
// second attempt is let through.
var firstAttemptFaults = map[string]s3fault.Fault{
	// the request does not reach the storage service
	"conn-error": s3fault.ConnError,
	// the storage service throttles
	"slow-down": s3fault.SlowDown,
	// the storage service does what is asked, and its answer is lost:
	// every call is made twice, but for the start of a multipart upload
	"lost-reply": s3fault.LostReply,
}

// sharedClient is the HTTP client that a Server makes for its S3 clients,
// which is known when the first connection has logged in.
type sharedClient struct {
	client atomic.Pointer[aws.HTTPClient]
}

func (c *sharedClient) Do(req *http.Request) (*http.Response, error) {
	return (*c.client.Load()).Do(req)
}

// injectFaults puts a Transport between the S3 clients of srv and the HTTP
// client they share, so that the faults meet the calls as the SDK makes
// them, with its retries, and what passes goes the way it always does.
func injectFaults(srv *sssftp.Server) *s3fault.Transport {
	base := &sharedClient{}
	faults := s3fault.NewWithClient(base)
	configure := srv.ConfigureS3
	srv.ConfigureS3 = func(o *s3.Options) {
		if configure != nil {
			configure(o)
		}
		var client aws.HTTPClient = o.HTTPClient
		base.client.CompareAndSwap(nil, &client)
		o.HTTPClient = faults
	}
	return faults
}

// failFirstAttempts makes the first attempt of every call of srv to the
// storage service meet the fault of that name.
func failFirstAttempts(t *testing.T, srv *sssftp.Server, name string) {
	t.Helper()
	fault, ok := firstAttemptFaults[name]
	if !ok {
		t.Fatalf("%s=%q is not a fault", envFault, name)
	}
	faults := injectFaults(srv)
	faults.SetHook(func(r s3fault.Request) s3fault.Fault {
		switch {
		case r.Attempt != 1:
			return s3fault.Pass
		case name == "lost-reply" && r.Op == s3fault.CreateMultipartUpload:
			// The answer to the start of a multipart upload is not
			// lost: the second start would leave the upload of the
			// first, which is accepted and which tests that count the
			// uploads left would fail for. See
			// TestS3FaultLostAnswerOfCreateMultipartUpload.
			return s3fault.ConnError
		}
		return fault
	})
}

// setupFaults is setup with a Transport to inject faults with. The requests
// it saw are logged when the test fails.
func setupFaults(t *testing.T, configure ...func(*sssftp.Server)) (*testEnv, *s3fault.Transport) {
	t.Helper()
	var faults *s3fault.Transport
	env := setup(t, append(configure, func(srv *sssftp.Server) { faults = injectFaults(srv) })...)
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, r := range faults.Requests() {
			t.Log(r)
		}
	})
	return env, faults
}

// multipartUploads returns how many multipart uploads are in progress in
// the bucket.
func (env *testEnv) multipartUploads(t *testing.T) int {
	t.Helper()
	out, err := env.s3.ListMultipartUploads(t.Context(), &s3.ListMultipartUploadsInput{Bucket: &env.bucket})
	if err != nil {
		t.Fatal(err)
	}
	return len(out.Uploads)
}

// object returns the content of an object, read without the gateway.
func (env *testEnv) object(t *testing.T, key string) []byte {
	t.Helper()
	out, err := env.s3.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &env.bucket, Key: &key})
	if err != nil {
		t.Fatalf("object %s: %v", key, err)
	}
	defer out.Body.Close()
	data, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatalf("object %s: %v", key, err)
	}
	return data
}

func (env *testEnv) putObject(t *testing.T, key string, data []byte) {
	t.Helper()
	if _, err := env.s3.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &env.bucket, Key: &key, Body: bytes.NewReader(data)}); err != nil {
		t.Fatalf("object %s: %v", key, err)
	}
}

// always is a hook that makes every request of an operation meet a fault.
func always(op string, fault s3fault.Fault) func(s3fault.Request) s3fault.Fault {
	return func(r s3fault.Request) s3fault.Fault {
		if r.Op == op {
			return fault
		}
		return s3fault.Pass
	}
}

// A call to the storage service that fails once is made again by the SDK,
// and the client of the gateway sees nothing of it: not when the request
// was lost, not when the storage service had done what was asked and its
// answer was lost, and not when it answered 200 with an error inside.
func TestS3FaultThatIsRetried(t *testing.T) {
	const multipart = sssftp.DefaultPartSize + 1000
	errorIn200 := s3fault.Status(http.StatusOK, "InternalError", "We encountered an internal error. Please try again.")
	type fault struct {
		op    string
		n     int
		fault s3fault.Fault
	}
	run := func(name string, f fault, do func(t *testing.T, env *testEnv, c *sftp.Client, inject func())) {
		t.Run(fmt.Sprintf("%s: %s of %s", name, f.fault, f.op), func(t *testing.T) {
			t.Parallel()
			env, faults := setupFaults(t)
			c := env.client(t)
			do(t, env, c, func() {
				faults.ResetCounts()
				faults.FailNext(f.op, f.n, f.fault)
			})
			if got, want := faults.Count(f.op), f.n+1; got < want {
				t.Errorf("%d requests of %s, want at least %d: the fault was not met", got, f.op, want)
			}
			if n := env.multipartUploads(t); n != 0 {
				t.Errorf("%d multipart uploads are left in progress", n)
			}
		})
	}

	upload := func(size int) func(*testing.T, *testEnv, *sftp.Client, func()) {
		return func(t *testing.T, env *testEnv, c *sftp.Client, inject func()) {
			data := randomData(t, size)
			inject()
			putFile(t, c, env.path("file.bin"), data)
			if !bytes.Equal(env.object(t, "file.bin"), data) {
				t.Error("the object is not what was uploaded")
			}
		}
	}
	for _, f := range []fault{
		{s3fault.PutObject, 1, s3fault.ConnError},
		{s3fault.PutObject, 1, s3fault.LostReply},
		{s3fault.PutObject, 1, s3fault.TruncateRequestBody(500)},
		{s3fault.PutObject, 2, s3fault.SlowDown},
	} {
		run("upload", f, upload(1000))
	}
	for _, f := range []fault{
		{s3fault.CreateMultipartUpload, 1, s3fault.ConnError},
		{s3fault.UploadPart, 1, s3fault.LostReply},
		{s3fault.UploadPart, 1, s3fault.TruncateRequestBody(100000)},
		{s3fault.UploadPart, 2, s3fault.SlowDown},
		{s3fault.CompleteMultipartUpload, 1, s3fault.ConnError},
		// The second completion is answered as the first by some
		// storage services, and with NoSuchUpload by others.
		{s3fault.CompleteMultipartUpload, 1, s3fault.LostReply},
		{s3fault.CompleteMultipartUpload, 1, errorIn200},
	} {
		run("multipart upload", f, upload(multipart))
	}

	download := func(t *testing.T, env *testEnv, c *sftp.Client, inject func()) {
		data := randomData(t, 300000)
		env.putObject(t, "file.bin", data)
		inject()
		if !bytes.Equal(getFile(t, c, env.path("file.bin")), data) {
			t.Error("the download is not the object")
		}
	}
	for _, f := range []fault{
		{s3fault.HeadObject, 1, s3fault.ConnError},
		{s3fault.GetObject, 1, s3fault.LostReply},
		{s3fault.GetObject, 2, s3fault.SlowDown},
	} {
		run("download", f, download)
	}

	rename := func(t *testing.T, env *testEnv, c *sftp.Client, inject func()) {
		data := randomData(t, 1000)
		env.putObject(t, "old.bin", data)
		inject()
		if err := c.Rename(env.path("old.bin"), env.path("new.bin")); err != nil {
			t.Fatalf("rename: %v", err)
		}
		if env.objectExists(t, "old.bin") {
			t.Error("the source is still there")
		}
		if !bytes.Equal(env.object(t, "new.bin"), data) {
			t.Error("the destination is not the source")
		}
	}
	for _, f := range []fault{
		{s3fault.CopyObject, 1, s3fault.LostReply},
		// A copy that was not made, reported with 200: taken for a
		// success, it would have the source deleted.
		{s3fault.CopyObject, 1, errorIn200},
		{s3fault.DeleteObject, 1, s3fault.LostReply},
	} {
		run("rename", f, rename)
	}

	run("remove", fault{s3fault.DeleteObject, 1, s3fault.LostReply}, func(t *testing.T, env *testEnv, c *sftp.Client, inject func()) {
		env.putObject(t, "file.bin", []byte("data"))
		inject()
		if err := c.Remove(env.path("file.bin")); err != nil {
			t.Fatalf("remove: %v", err)
		}
		if env.objectExists(t, "file.bin") {
			t.Error("the object is still there")
		}
	})
	run("mkdir", fault{s3fault.PutObject, 1, s3fault.LostReply}, func(t *testing.T, env *testEnv, c *sftp.Client, inject func()) {
		inject()
		if err := c.Mkdir(env.path("dir")); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if fi, err := c.Stat(env.path("dir")); err != nil || !fi.IsDir() {
			t.Errorf("stat of the new directory: %v, %v", fi, err)
		}
	})
	list := func(t *testing.T, env *testEnv, c *sftp.Client, inject func()) {
		for _, key := range []string{"a.txt", "b.txt", "dir/c.txt"} {
			env.putObject(t, key, []byte("data"))
		}
		inject()
		infos, err := c.ReadDir("/" + env.bucket)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if got, want := fmt.Sprint(names(infos)), "[a.txt b.txt dir/]"; got != want {
			t.Errorf("listed %s, want %s", got, want)
		}
	}
	run("list", fault{s3fault.ListObjectsV2, 1, s3fault.LostReply}, list)
}

// An answer of the storage service to a listing that is cut off is asked
// for again. When that does not help, the listing fails: it must not be
// taken for a shorter one.
func TestS3FaultOfListing(t *testing.T) {
	for _, tc := range []struct {
		name string
		cuts int
		ok   bool
	}{
		{"cut off once", 1, true},
		{"cut off every time", 1000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, faults := setupFaults(t)
			c := env.client(t)
			for i := range 20 {
				env.putObject(t, fmt.Sprintf("file-%02d.txt", i), []byte("data"))
			}
			// Whole, the answer is of several kilobytes.
			faults.FailNext(s3fault.ListObjectsV2, tc.cuts, s3fault.TruncateBody(1500))
			infos, err := c.ReadDir("/" + env.bucket)
			if tc.ok {
				if err != nil || len(infos) != 20 {
					t.Errorf("the listing: %d entries, %v", len(infos), err)
				}
				if n := faults.Count(s3fault.ListObjectsV2); n != 2 {
					t.Errorf("%d requests, want 2", n)
				}
				return
			}
			wantStatus(t, "a listing that was cut off", err, sftp.ErrSSHFxFailure)
			if len(infos) != 0 {
				t.Errorf("%d entries of a listing that failed", len(infos))
			}
			if n := faults.Count(s3fault.ListObjectsV2); n != 3 {
				t.Errorf("%d requests, want the attempts of the SDK", n)
			}
		})
	}
}

// An upload whose parts the storage service does not take fails where the
// client sees it, and leaves nothing: no object, no multipart upload, and
// the file that was there before as it was.
func TestS3FaultOfUpload(t *testing.T) {
	const multipart = sssftp.DefaultPartSize + 1000
	for _, tc := range []struct {
		name string
		size int
		op   string
	}{
		{"an object", 1000, s3fault.PutObject},
		{"a part", multipart, s3fault.UploadPart},
		{"the completion", multipart, s3fault.CompleteMultipartUpload},
	} {
		for _, before := range []bool{false, true} {
			name := tc.name
			if before {
				name += ", over a file"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				env, faults := setupFaults(t)
				c := env.client(t)
				old := []byte("what was there before")
				if before {
					env.putObject(t, "file.bin", old)
				}
				faults.SetHook(always(tc.op, s3fault.InternalError))

				f, err := c.Create(env.path("file.bin"))
				if err != nil {
					t.Fatal(err)
				}
				// A part that failed can already fail a write.
				_, writeErr := f.ReadFrom(bytes.NewReader(randomData(t, tc.size)))
				closeErr := f.Close()
				if writeErr == nil && closeErr == nil {
					t.Fatal("the upload was reported stored")
				}
				if err := closeErr; err != nil {
					wantStatus(t, "close", err, sftp.ErrSSHFxFailure)
				}
				if n := faults.Count(tc.op); n < 3 {
					t.Errorf("%d requests of %s, want the attempts of the SDK", n, tc.op)
				}
				if tc.size == multipart {
					if n := faults.Count(s3fault.AbortMultipartUpload); n != 1 {
						t.Errorf("%d aborts, want 1", n)
					}
				}
				if n := env.multipartUploads(t); n != 0 {
					t.Errorf("%d multipart uploads are left in progress", n)
				}
				switch {
				case before:
					if got := env.object(t, "file.bin"); !bytes.Equal(got, old) {
						t.Errorf("the file that was there is now %d bytes", len(got))
					}
				case env.objectExists(t, "file.bin"):
					t.Error("an object was stored by an upload that failed")
				}
				eventually(t, "the write event", func() error {
					evs := env.events.find(sssftp.EventWrite, env.path("file.bin"))
					if len(evs) == 0 {
						return errors.New("none")
					}
					if evs[len(evs)-1].Err == nil {
						t.Error("the write event of a failed upload has no error")
					}
					return nil
				})
			})
		}
	}
}

// A part that the storage service never answers ends when the client goes
// away, and the upload is aborted.
func TestS3FaultHangingPart(t *testing.T) {
	env, faults := setupFaults(t)
	faults.SetHook(always(s3fault.UploadPart, s3fault.Hang))
	conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := c.Create(env.path("file.bin"))
	if err != nil {
		t.Fatal(err)
	}
	data := randomData(t, 2*sssftp.DefaultPartSize)
	// It ends with the connection, with an error.
	go f.ReadFrom(bytes.NewReader(data))
	eventually(t, "a part on its way", func() error {
		if faults.Count(s3fault.UploadPart) == 0 {
			return errors.New("none")
		}
		return nil
	})
	conn.Close()
	eventually(t, "the abort", func() error {
		if n := env.multipartUploads(t); n != 0 {
			return fmt.Errorf("%d multipart uploads in progress", n)
		}
		return nil
	})
	if env.objectExists(t, "file.bin") {
		t.Error("an object was stored by an interrupted upload")
	}
}

// A download whose stream breaks goes on with a new stream from where the
// old one had got to. When no stream gives what a read asks for, the read
// fails: the client gets no byte that is not of the file, and no end of
// file before its end.
func TestS3FaultOfDownload(t *testing.T) {
	t.Run("a stream that breaks", func(t *testing.T) {
		t.Parallel()
		env, faults := setupFaults(t)
		c := env.client(t)
		data := randomData(t, 300000)
		env.putObject(t, "file.bin", data)
		faults.FailNext(s3fault.GetObject, 1, s3fault.TruncateBody(100000))
		if !bytes.Equal(getFile(t, c, env.path("file.bin")), data) {
			t.Error("the download is not the object")
		}
		if n := faults.Count(s3fault.GetObject); n != 2 {
			t.Errorf("%d streams, want 2", n)
		}
	})
	t.Run("every stream breaks", func(t *testing.T) {
		t.Parallel()
		env, faults := setupFaults(t)
		c := env.client(t)
		data := randomData(t, 300000)
		env.putObject(t, "file.bin", data)
		// less than one request of the client
		faults.SetHook(always(s3fault.GetObject, s3fault.TruncateBody(1000)))
		f, err := c.Open(env.path("file.bin"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		got, err := io.ReadAll(f)
		wantStatus(t, "a read of streams that break", err, sftp.ErrSSHFxFailure)
		if len(got) >= len(data) || !bytes.Equal(got, data[:len(got)]) {
			t.Errorf("%d bytes were read that are not the start of the file", len(got))
		}
		if n := faults.Count(s3fault.GetObject); n < 3 {
			t.Errorf("%d streams, want the three of a read at least", n)
		}
	})
}

// A rename is a copy and a delete. When the copy fails, nothing has
// changed. When the delete fails, both files are there, and the client is
// told that the rename failed.
func TestS3FaultOfRename(t *testing.T) {
	for _, tc := range []struct {
		op        string
		wantNew   bool
		wantCalls int
	}{
		{s3fault.CopyObject, false, 3},
		{s3fault.DeleteObject, true, 3},
	} {
		t.Run(tc.op, func(t *testing.T) {
			t.Parallel()
			env, faults := setupFaults(t)
			c := env.client(t)
			data := randomData(t, 1000)
			env.putObject(t, "old.bin", data)
			faults.SetHook(always(tc.op, s3fault.InternalError))
			err := c.Rename(env.path("old.bin"), env.path("new.bin"))
			wantStatus(t, "rename", err, sftp.ErrSSHFxFailure)
			if !bytes.Equal(env.object(t, "old.bin"), data) {
				t.Error("the source is not what it was")
			}
			if got := env.objectExists(t, "new.bin"); got != tc.wantNew {
				t.Errorf("the destination exists: %v, want %v", got, tc.wantNew)
			}
			if n := faults.Count(tc.op); n != tc.wantCalls {
				t.Errorf("%d requests of %s, want %d", n, tc.op, tc.wantCalls)
			}
		})
	}
}

// A call that is answered at once has S3Timeout to be answered in. When
// the storage service has done what was asked and the answer does not
// come, the client is told of a failure, in that time.
func TestS3FaultTimeoutOfACallThatSucceeded(t *testing.T) {
	env, faults := setupFaults(t, func(srv *sssftp.Server) { srv.S3Timeout = 500 * time.Millisecond })
	c := env.client(t)
	env.putObject(t, "file.bin", []byte("data"))
	faults.SetHook(always(s3fault.DeleteObject, s3fault.HangReply))
	start := time.Now()
	// Which error is not looked at: after a remove that failed, the
	// client of pkg/sftp tries the removal of a directory and then a
	// stat, and reports what the stat said.
	if err := c.Remove(env.path("file.bin")); err == nil {
		t.Error("a remove whose answer never came succeeded")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the remove took %s", took)
	}
	if env.objectExists(t, "file.bin") {
		t.Error("the object is still there: the request was not sent")
	}
	eventually(t, "the remove event", func() error {
		evs := env.events.find(sssftp.EventRemove, env.path("file.bin"))
		if len(evs) == 0 {
			return errors.New("none")
		}
		if evs[0].Err == nil {
			t.Error("the remove event of a call that timed out has no error")
		}
		return nil
	})
}

// noSuchUpload is what a storage service answers when a multipart upload
// is not there.
var noSuchUpload = s3fault.Status(http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist. The upload ID may be invalid, or the upload may have been aborted or completed.")

// completionHooks are what happens to the completions of a multipart
// upload in TestS3FaultCompletionAnsweredNoSuchUpload.
var completionHooks = []struct {
	name string
	// done says whether the storage service has completed the upload.
	done bool
	hook func() func(s3fault.Request) s3fault.Fault
}{
	// The storage service completes the upload, its answer is lost, and
	// it answers the request that the SDK sends again with NoSuchUpload,
	// whatever the storage service of the test would answer.
	{"after it was completed", true, func() func(s3fault.Request) s3fault.Fault {
		sent := false
		return func(r s3fault.Request) s3fault.Fault {
			switch {
			case r.Op != s3fault.CompleteMultipartUpload:
				return s3fault.Pass
			case !sent:
				sent = true
				return s3fault.LostReply
			}
			return noSuchUpload
		}
	}},
	// The upload is gone, and was not completed.
	{"without a completion", false, func() func(s3fault.Request) s3fault.Fault {
		return always(s3fault.CompleteMultipartUpload, noSuchUpload)
	}},
}

// A completion that is answered NoSuchUpload has succeeded if the object
// of the upload is there: the storage service had completed it, and the
// answer to that was lost. It has failed if the object is not there, or is
// another one.
func TestS3FaultCompletionAnsweredNoSuchUpload(t *testing.T) {
	for _, tc := range completionHooks {
		t.Run("an upload, "+tc.name, func(t *testing.T) {
			env, faults := setupFaults(t)
			c := env.client(t)
			old := []byte("what was there before")
			env.putObject(t, "file.bin", old)
			data := randomData(t, sssftp.DefaultPartSize+1000)
			faults.SetHook(tc.hook())

			f, err := c.Create(env.path("file.bin"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.ReadFrom(bytes.NewReader(data)); err != nil {
				t.Fatal(err)
			}
			err = f.Close()
			want := old
			if tc.done {
				want = data
				if err != nil {
					t.Errorf("close: %v", err)
				}
			} else {
				// not "no such file": it is not the file that is missing
				wantStatus(t, "close", err, sftp.ErrSSHFxFailure)
			}
			if !bytes.Equal(env.object(t, "file.bin"), want) {
				t.Error("the object is not what it has to be")
			}
			if n := env.multipartUploads(t); n != 0 {
				t.Errorf("%d multipart uploads are left in progress", n)
			}
			eventually(t, "the write event", func() error {
				evs := env.events.find(sssftp.EventWrite, env.path("file.bin"))
				if len(evs) == 0 {
					return errors.New("none")
				}
				if failed := evs[len(evs)-1].Err != nil; failed == tc.done {
					t.Errorf("the write event has an error: %v", failed)
				}
				return nil
			})
		})

		t.Run("a copy in parts, "+tc.name, func(t *testing.T) {
			const part = 5 * 1024 * 1024
			t.Cleanup(sssftp.SetCopySizes(part, part))
			env, faults := setupFaults(t, func(srv *sssftp.Server) { srv.MaxRenameSize = 3 * part })
			c := env.client(t)
			data := randomData(t, 2*part+1)
			env.putObject(t, "old.bin", data)
			faults.SetHook(tc.hook())

			err := c.Rename(env.path("old.bin"), env.path("new.bin"))
			if tc.done {
				if err != nil {
					t.Errorf("rename: %v", err)
				}
				if env.objectExists(t, "old.bin") {
					t.Error("the source is still there")
				}
				if !bytes.Equal(env.object(t, "new.bin"), data) {
					t.Error("the destination is not the source")
				}
			} else {
				wantStatus(t, "rename", err, sftp.ErrSSHFxFailure)
				if !bytes.Equal(env.object(t, "old.bin"), data) {
					t.Error("the source is not what it was")
				}
				if env.objectExists(t, "new.bin") {
					t.Error("the destination was written")
				}
			}
			if n := faults.Count(s3fault.UploadPartCopy); n != 3 {
				t.Errorf("%d parts were copied, want 3", n)
			}
			if n := env.multipartUploads(t); n != 0 {
				t.Errorf("%d multipart uploads are left in progress", n)
			}
		})
	}
}

// When the answer to the start of a multipart upload is lost, the SDK
// starts a second one, and the first is left: nobody knows its ID. The
// upload of the file is not affected, and what is left has no parts. A
// lifecycle rule of the storage service is what removes it.
func TestS3FaultLostAnswerOfCreateMultipartUpload(t *testing.T) {
	env, faults := setupFaults(t)
	c := env.client(t)
	data := randomData(t, sssftp.DefaultPartSize+1000)
	faults.FailNext(s3fault.CreateMultipartUpload, 1, s3fault.LostReply)
	putFile(t, c, env.path("file.bin"), data)
	if !bytes.Equal(env.object(t, "file.bin"), data) {
		t.Error("the object is not what was uploaded")
	}
	if n := faults.Count(s3fault.CreateMultipartUpload); n != 2 {
		t.Errorf("%d starts of a multipart upload, want 2", n)
	}

	out, err := env.s3.ListMultipartUploads(t.Context(), &s3.ListMultipartUploadsInput{Bucket: &env.bucket})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Uploads) != 1 {
		t.Fatalf("%d multipart uploads are left, want the one of the lost answer", len(out.Uploads))
	}
	left := out.Uploads[0]
	parts, err := env.s3.ListParts(t.Context(), &s3.ListPartsInput{Bucket: &env.bucket, Key: left.Key, UploadId: left.UploadId})
	if err != nil {
		t.Fatal(err)
	}
	if len(parts.Parts) != 0 {
		t.Errorf("the upload that is left has %d parts", len(parts.Parts))
	}
	// The bucket of a test is removed with nothing in it.
	if _, err := env.s3.AbortMultipartUpload(t.Context(), &s3.AbortMultipartUploadInput{Bucket: &env.bucket, Key: left.Key, UploadId: left.UploadId}); err != nil {
		t.Error(err)
	}
}

// A client is told a fixed text when a call to the storage service fails:
// nothing of what the SDK or the connection said, which can name the
// endpoint of the storage service. The event of the operation says it.
func TestS3FaultWhatTheClientIsTold(t *testing.T) {
	for _, tc := range []struct {
		name  string
		op    string
		fault s3fault.Fault
		want  string // what the client is told
		cause string // what the event says besides
	}{
		{"a connection that fails", s3fault.HeadObject, s3fault.ConnError, "the request to the storage service failed", "injected connection failure"},
		{"no answer", s3fault.HeadObject, s3fault.Hang, "the storage service did not answer in time", "context deadline exceeded"},
		{"an error of the API", s3fault.GetObject, s3fault.InternalError, "InternalError", "We encountered an internal error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, faults := setupFaults(t, func(srv *sssftp.Server) { srv.S3Timeout = 500 * time.Millisecond })
			c := env.client(t)
			env.putObject(t, "file.bin", []byte("data"))
			faults.SetHook(always(tc.op, tc.fault))

			// The open fails, or the read does.
			f, err := c.Open(env.path("file.bin"))
			if err == nil {
				_, err = io.ReadAll(f)
				f.Close()
			}
			wantStatus(t, "a read", err, sftp.ErrSSHFxFailure)
			if err != nil {
				if got, want := err.Error(), fmt.Sprintf("sftp: %q (SSH_FX_FAILURE)", tc.want+": failure"); got != want {
					t.Errorf("the client was told %s, want %s", got, want)
				}
			}
			eventually(t, "the read event", func() error {
				evs := env.events.find(sssftp.EventRead, env.path("file.bin"))
				if len(evs) == 0 {
					return errors.New("none")
				}
				ev := evs[len(evs)-1]
				if ev.Err == nil || !strings.HasPrefix(ev.Err.Error(), tc.want+": failure: ") || !strings.Contains(ev.Err.Error(), tc.cause) {
					t.Errorf("the event says %v, want what the client was told and %q", ev.Err, tc.cause)
				}
				return nil
			})
		})
	}
}

// The check of an access key at a login is a call to the storage service
// like the others: one that fails once is made again, and the client logs
// in. When the storage service cannot be asked, the login is refused.
func TestS3FaultAtLogin(t *testing.T) {
	t.Run("the check fails once", func(t *testing.T) {
		t.Parallel()
		env, faults := setupFaults(t)
		faults.FailNext(s3fault.ListBuckets, 1, s3fault.ConnError)
		conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey))
		if err != nil {
			t.Fatalf("login: %v", err)
		}
		conn.Close()
		if n := faults.Count(s3fault.ListBuckets); n != 2 {
			t.Errorf("%d checks, want 2", n)
		}
	})
	t.Run("the check fails every time", func(t *testing.T) {
		t.Parallel()
		env, faults := setupFaults(t)
		faults.SetHook(always(s3fault.ListBuckets, s3fault.ConnError))
		if conn, err := env.dialSSH(env.accessKey, ssh.Password(env.secretKey)); err == nil {
			conn.Close()
			t.Fatal("a login whose access key could not be checked succeeded")
		}
		if n := faults.Count(s3fault.ListBuckets); n != 3 {
			t.Errorf("%d checks, want the attempts of the SDK", n)
		}
		eventually(t, "the event of the failed login", func() error {
			if len(env.events.byType(sssftp.EventLoginFailed)) == 0 {
				return errors.New("none")
			}
			return nil
		})
		if evs := env.events.byType(sssftp.EventLogin); len(evs) != 0 {
			t.Errorf("login events: %+v", evs)
		}
	})
}

// A download is of the object that was there when the file was opened. If
// the object is replaced, a read that needs a new stream fails: the client
// must not get bytes of two objects.
func TestDownloadOfAFileThatIsReplaced(t *testing.T) {
	const size = 300000
	t.Run("before the first read", func(t *testing.T) {
		t.Parallel()
		env, _ := setupFaults(t)
		c := env.client(t)
		env.putObject(t, "file.bin", randomData(t, size))
		f, err := c.Open(env.path("file.bin"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		env.putObject(t, "file.bin", randomData(t, size))
		got, err := io.ReadAll(f)
		wantStatus(t, "a read of a file that was replaced", err, sftp.ErrSSHFxFailure)
		if err != nil && !strings.Contains(err.Error(), "the file was replaced while it was read") {
			t.Errorf("the client was told %v", err)
		}
		if len(got) != 0 {
			t.Errorf("%d bytes were read", len(got))
		}
	})
	t.Run("before a stream that takes the place of one that broke", func(t *testing.T) {
		t.Parallel()
		env, faults := setupFaults(t)
		c := env.client(t)
		old := randomData(t, size)
		env.putObject(t, "file.bin", old)
		faults.FailNext(s3fault.GetObject, 1, s3fault.TruncateBody(100000))
		f, err := c.Open(env.path("file.bin"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		start := make([]byte, 50000)
		if _, err := io.ReadFull(f, start); err != nil {
			t.Fatal(err)
		}
		env.putObject(t, "file.bin", randomData(t, size))
		rest, err := io.ReadAll(f)
		wantStatus(t, "a read of a file that was replaced", err, sftp.ErrSSHFxFailure)
		// what was read is of the first object, as far as it goes
		if got := append(start, rest...); len(got) >= size || !bytes.Equal(got, old[:len(got)]) {
			t.Errorf("%d bytes were read that are not the start of the object that was opened", len(got))
		}
		if n := faults.Count(s3fault.GetObject); n != 2 {
			t.Errorf("%d streams were asked for, want 2", n)
		}
	})
	// A file that is not replaced is read with the condition as without.
	t.Run("not at all", func(t *testing.T) {
		t.Parallel()
		env, faults := setupFaults(t)
		c := env.client(t)
		data := randomData(t, size)
		env.putObject(t, "file.bin", data)
		var conditional atomic.Int32
		faults.SetHook(func(r s3fault.Request) s3fault.Fault {
			if r.Op == s3fault.GetObject && r.Conditional {
				conditional.Add(1)
			}
			return s3fault.Pass
		})
		if !bytes.Equal(getFile(t, c, env.path("file.bin")), data) {
			t.Error("the download is not the object")
		}
		if n, all := conditional.Load(), faults.Count(s3fault.GetObject); n == 0 || int(n) != all {
			t.Errorf("%d of %d streams were asked for with a condition", n, all)
		}
	})
}
