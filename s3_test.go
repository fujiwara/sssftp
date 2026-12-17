package sssftp

import (
	"bytes"
	"context"
	"crypto/fips140"
	"crypto/md5"
	"errors"
	"fmt"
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
