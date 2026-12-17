package sssftp

import (
	"bytes"
	"context"
	"crypto/fips140"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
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

// v1Retryer is a retryer of the older kind, which retries nothing.
type v1Retryer struct{ aws.Retryer }

func (v1Retryer) IsErrorRetryable(error) bool { return false }

// The S3 clients send a call again whose answer was cut off, with the
// retryer the SDK makes and with one of the embedding program, and within
// the attempts that are set.
func TestRetryOfCutOffAnswers(t *testing.T) {
	cutOff := fmt.Errorf("operation error S3: ListObjectsV2, %w", &smithy.DeserializationError{Err: fmt.Errorf("failed to decode response body, %w", io.ErrUnexpectedEOF)})
	for name, err := range map[string]error{
		"an answer that cannot be decoded":        &smithy.DeserializationError{Err: errors.New("expected element type <ListBucketResult>")},
		"a body that ends early, handed on":       io.ErrUnexpectedEOF,
		"an error of the API that is not retried": &smithy.GenericAPIError{Code: "AccessDenied"},
	} {
		if isCutOffAnswer(err) {
			t.Errorf("%s was taken for an answer that was cut off", name)
		}
	}
	if !isCutOffAnswer(cutOff) {
		t.Fatal("an answer that was cut off was not recognized")
	}

	sess := &Session{Credentials: credentials.NewStaticCredentialsProvider("key", "secret", "")}
	own := retry.NewStandard()
	for _, tc := range []struct {
		name     string
		st       s3Settings
		attempts int
	}{
		{"the retryer of the SDK", s3Settings{}, retry.DefaultMaxAttempts},
		{"with a number of attempts", s3Settings{maxAttempts: 5}, 5},
		{"a retryer of the embedding program", s3Settings{configure: func(o *s3.Options) { o.Retryer = own }}, retry.DefaultMaxAttempts},
		{"one of the older kind", s3Settings{maxAttempts: 2, configure: func(o *s3.Options) { o.Retryer = v1Retryer{own} }}, 2},
		{"the adaptive mode", s3Settings{configure: func(o *s3.Options) { o.RetryMode = aws.RetryModeAdaptive }}, retry.DefaultMaxAttempts},
	} {
		r := newS3Client(sess, tc.st).Options().Retryer
		if !r.IsErrorRetryable(cutOff) {
			t.Errorf("%s: an answer that was cut off is not retried", tc.name)
		}
		if got := r.MaxAttempts(); got != tc.attempts {
			t.Errorf("%s: %d attempts, want %d", tc.name, got, tc.attempts)
		}
		if _, ok := r.(aws.RetryerV2); !ok {
			t.Errorf("%s: the retryer is not of the newer kind", tc.name)
		}
		// what the retryer itself decides is left to it
		throttled := &smithy.GenericAPIError{Code: "SlowDown"}
		if got, want := r.IsErrorRetryable(throttled), tc.name != "one of the older kind"; got != want {
			t.Errorf("%s: throttling is retried: %v, want %v", tc.name, got, want)
		}
		if r.IsErrorRetryable(&smithy.GenericAPIError{Code: "AccessDenied"}) {
			t.Errorf("%s: a refusal is retried", tc.name)
		}
	}
}
