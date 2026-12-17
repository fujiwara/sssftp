package sssftp

import (
	"bytes"
	"context"
	"crypto/fips140"
	"crypto/md5"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/pkg/sftp"
)

func partETag(data []byte) *string {
	return new(fmt.Sprintf(`"%x"`, md5.Sum(data)))
}

// In FIPS 140 mode the ETag is not computed, and no upload is recognized
// by it: a completion that is answered NoSuchUpload has failed.
func TestMultipartETagInFIPSMode(t *testing.T) {
	if !fips140.Enabled() {
		t.Skip("not in FIPS 140 mode (GODEBUG=fips140=on)")
	}
	// The ETag of the part is not made with crypto/md5 here.
	parts := []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: new(`"1ba12a39b7ba9a4ee9ad1cdeb6ee5c4a"`)}}
	if got, ok := multipartETag(parts); ok {
		t.Errorf("ETag %q", got)
	}
	if multipartStored(t.Context(), headAPI{err: errors.New("asked")}, "bucket", "key", parts, 1000) {
		t.Error("an upload was taken for stored")
	}
}

func TestMultipartETag(t *testing.T) {
	if fips140.Enabled() {
		t.Skip("in FIPS 140 mode")
	}
	// What AWS S3 answered for an object of one part of 1000 times "x".
	one := []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: partETag(bytes.Repeat([]byte("x"), 1000))}}
	if got, ok := multipartETag(one); !ok || got != "94f8e164b9a2fbe8c9b1972cd9498362-1" {
		t.Errorf("ETag %q, %v", got, ok)
	}
	two := append(one[:1:1], types.CompletedPart{PartNumber: aws.Int32(2), ETag: partETag([]byte("y"))})
	if got, ok := multipartETag(two); !ok || !strings.HasSuffix(got, "-2") || strings.HasPrefix(got, "94f8e164") {
		t.Errorf("ETag of two parts %q, %v", got, ok)
	}
	for name, parts := range map[string][]types.CompletedPart{
		"no parts":             nil,
		"a part without ETag":  {{PartNumber: aws.Int32(1)}},
		"an ETag that is none": {{PartNumber: aws.Int32(1), ETag: new(`"etag-1"`)}},
		"an ETag of parts":     {{PartNumber: aws.Int32(1), ETag: new(`"94f8e164b9a2fbe8c9b1972cd9498362-1"`)}},
	} {
		if got, ok := multipartETag(parts); ok {
			t.Errorf("%s: ETag %q", name, got)
		}
	}
}

type headAPI struct {
	out *s3.HeadObjectOutput
	err error
}

func (a headAPI) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return a.out, a.err
}

func TestMultipartStored(t *testing.T) {
	if fips140.Enabled() {
		t.Skip("in FIPS 140 mode")
	}
	parts := []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: partETag(bytes.Repeat([]byte("x"), 1000))}}
	const etag = `"94f8e164b9a2fbe8c9b1972cd9498362-1"`
	head := func(etag string, size int64) headAPI {
		return headAPI{out: &s3.HeadObjectOutput{ETag: &etag, ContentLength: &size}}
	}
	for _, tc := range []struct {
		name string
		api  headAPI
		want bool
	}{
		{"the object of the upload", head(etag, 1000), true},
		{"its ETag without quotes, in capitals", head(strings.ToUpper(strings.Trim(etag, `"`)), 1000), true},
		{"another object", head(`"0123456789abcdef0123456789abcdef-1"`, 1000), false},
		{"an object that was not uploaded in parts", head(`"94f8e164b9a2fbe8c9b1972cd9498362"`, 1000), false},
		{"another size", head(etag, 999), false},
		{"no object", headAPI{err: &smithy.GenericAPIError{Code: "NotFound"}}, false},
	} {
		if got := multipartStored(t.Context(), tc.api, "bucket", "key", parts, 1000); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	// Without the ETag of a part, the object is not asked for.
	unknown := []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: new(`"etag-1"`)}}
	if multipartStored(t.Context(), headAPI{err: errors.New("asked")}, "bucket", "key", unknown, 1000) {
		t.Error("an upload whose ETag is not known was taken for stored")
	}
}

// NoSuchUpload comes with 404, and is not a file that is missing.
func TestSFTPErrorOfNoSuchUpload(t *testing.T) {
	err := sftpError(&smithy.GenericAPIError{Code: "NoSuchUpload", Message: "The specified upload does not exist."})
	if !errors.Is(err, sftp.ErrSSHFxFailure) || errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		t.Errorf("error %v", err)
	}
}

// The client is told a fixed text of a failure of the storage service.
// What happened is in the error that is logged.
func TestSFTPErrorHidesTheCause(t *testing.T) {
	api := &smithy.GenericAPIError{Code: "InternalError", Message: "We encountered an internal error."}
	refused := &url.Error{Op: "Head", URL: "http://10.0.0.5:9000/bucket/file.bin", Err: errors.New("dial tcp 10.0.0.5:9000: connect: connection refused")}
	for _, tc := range []struct {
		name  string
		cause error
		want  string
	}{
		{"an error of the API", fmt.Errorf("operation error S3: PutObject, https response error StatusCode: 500, RequestID: ABC, %w", api), "InternalError: failure"},
		{"a connection that is refused", fmt.Errorf("operation error S3: HeadObject, request send failed, %w", refused), "the request to the storage service failed: failure"},
		{"a timeout", fmt.Errorf("operation error S3: HeadObject, %w", context.DeadlineExceeded), "the storage service did not answer in time: failure"},
		{"a multipart upload that is gone", &smithy.GenericAPIError{Code: "NoSuchUpload", Message: "The specified upload does not exist."}, "the multipart upload is gone: failure"},
	} {
		err := sftpError(tc.cause)
		if err.Error() != tc.want {
			t.Errorf("%s: the client is told %q, want %q", tc.name, err, tc.want)
		}
		if !errors.Is(err, sftp.ErrSSHFxFailure) {
			t.Errorf("%s: %v is not an SFTP failure", tc.name, err)
		}
		// The SFTP library looks into the error for one of the network
		// to take the status from.
		if errors.Is(err, tc.cause) {
			t.Errorf("%s: the cause can be unwrapped from what the client is sent", tc.name)
		}
		logged := withCause(err)
		if got, want := logged.Error(), tc.want+": "+tc.cause.Error(); got != want {
			t.Errorf("%s: logged as %q, want %q", tc.name, got, want)
		}
		if !errors.Is(logged, tc.cause) || !errors.Is(logged, sftp.ErrSSHFxFailure) {
			t.Errorf("%s: what is logged does not wrap the cause and the status", tc.name)
		}
		// Wrapped again on its way, it is still found.
		interrupted := fmt.Errorf("upload interrupted: %w", err)
		if got := withCause(interrupted); !errors.Is(got, tc.cause) {
			t.Errorf("%s: the cause of %v was not found", tc.name, interrupted)
		}
		if again := sftpError(err); again != err {
			t.Errorf("%s: converted twice", tc.name)
		}
	}
	for _, err := range []error{nil, sftp.ErrSSHFxNoSuchFile, errors.New("another error")} {
		if got := withCause(err); got != err {
			t.Errorf("withCause(%v) = %v", err, got)
		}
	}
}
