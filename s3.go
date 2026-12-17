package sssftp

import (
	"context"
	"crypto/fips140"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/pkg/sftp"
)

// uploadAPI is the part of the S3 API used to upload an object.
type uploadAPI interface {
	PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	CreateMultipartUpload(ctx context.Context, in *s3.CreateMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error)
	UploadPart(ctx context.Context, in *s3.UploadPartInput, opts ...func(*s3.Options)) (*s3.UploadPartOutput, error)
	CompleteMultipartUpload(ctx context.Context, in *s3.CompleteMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error)
	AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput, opts ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
	headObjectAPI
}

// headObjectAPI is the part of the S3 API used to look at an object.
type headObjectAPI interface {
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
}

// getObjectAPI is the part of the S3 API used to read an object.
type getObjectAPI interface {
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// s3API is the part of the S3 API used by the gateway.
type s3API interface {
	uploadAPI
	getObjectAPI
	ListBuckets(ctx context.Context, in *s3.ListBucketsInput, opts ...func(*s3.Options)) (*s3.ListBucketsOutput, error)
	HeadBucket(ctx context.Context, in *s3.HeadBucketInput, opts ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, opts ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
	CopyObject(ctx context.Context, in *s3.CopyObjectInput, opts ...func(*s3.Options)) (*s3.CopyObjectOutput, error)
	UploadPartCopy(ctx context.Context, in *s3.UploadPartCopyInput, opts ...func(*s3.Options)) (*s3.UploadPartCopyOutput, error)
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

// newS3Client builds an S3 client that acts with the credentials of sess,
// set up as st says. It has no connections of its own: its HTTP client is
// the one of the settings, shared with the other clients, or the one the
// embedding program sets.
func newS3Client(sess *Session, st s3Settings) *s3.Client {
	region := sess.Region
	if region == "" {
		region = "us-east-1"
	}
	opts := s3.Options{
		Region:       region,
		Credentials:  sess.Credentials,
		UsePathStyle: sess.UsePathStyle,
		// Checksums that S3 does not require are not understood by every
		// S3-compatible service.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	if sess.Endpoint != "" {
		opts.BaseEndpoint = aws.String(sess.Endpoint)
	}
	st.apply(&opts)
	return s3.New(opts, retryCutOffAnswers)
}

// retryCutOffAnswers makes the retryer of an S3 client, whichever it is,
// also send a call again whose answer was cut off. It is applied when the
// SDK has made the retryer that the options ask for, and before it puts
// the number of attempts of the options on it.
func retryCutOffAnswers(o *s3.Options) {
	switch r := o.Retryer.(type) {
	case nil:
	case aws.RetryerV2:
		o.Retryer = cutOffRetryerV2{r}
	default:
		o.Retryer = cutOffRetryer{r}
	}
}

// cutOffRetryer is a retryer that also retries a call whose answer was cut
// off.
type cutOffRetryer struct{ aws.Retryer }

func (r cutOffRetryer) IsErrorRetryable(err error) bool {
	return isCutOffAnswer(err) || r.Retryer.IsErrorRetryable(err)
}

// cutOffRetryerV2 is cutOffRetryer for a retryer of the newer kind, which
// the SDK treats differently.
type cutOffRetryerV2 struct{ aws.RetryerV2 }

func (r cutOffRetryerV2) IsErrorRetryable(err error) bool {
	return isCutOffAnswer(err) || r.RetryerV2.IsErrorRetryable(err)
}

// isCutOffAnswer reports whether err says that the answer to a call ended
// before it was whole: the connection broke in the middle of the response.
// The SDK retries a request that got no answer, but not this: to it the
// answer came, and could not be decoded. The calls whose answers are
// decoded can all be made again: see ADR 0049.
//
// The body of a GetObject is not decoded but handed on, and its end is the
// reader's to deal with.
func isCutOffAnswer(err error) bool {
	_, ok := errors.AsType[*smithy.DeserializationError](err)
	return ok && errors.Is(err, io.ErrUnexpectedEOF)
}

// isNotFound reports whether err from S3 means the bucket or object does not exist.
func isNotFound(err error) bool {
	if ae, ok := errors.AsType[smithy.APIError](err); ok {
		switch ae.ErrorCode() {
		case "NoSuchKey", "NoSuchBucket", "NotFound":
			return true
		}
	}
	if re, ok := errors.AsType[*awshttp.ResponseError](err); ok {
		return re.HTTPStatusCode() == http.StatusNotFound
	}
	return false
}

// isNoSuchUpload reports whether err from S3 means that the multipart
// upload is not there: it was aborted, or it was completed.
func isNoSuchUpload(err error) bool {
	ae, ok := errors.AsType[smithy.APIError](err)
	return ok && ae.ErrorCode() == "NoSuchUpload"
}

// multipartETag returns the ETag that S3 gives an object made of these
// parts: the MD5 of the MD5s of the parts, and their number. It reports
// false if the ETag of a part is not an MD5, as with some kinds of
// encryption, and the ETag of the object is then not known. Nor is it in
// FIPS 140 mode, where MD5 may not be allowed.
func multipartETag(parts []types.CompletedPart) (string, bool) {
	if len(parts) == 0 || fips140.Enabled() {
		return "", false
	}
	h := md5.New()
	for _, p := range parts {
		sum, err := hex.DecodeString(strings.Trim(aws.ToString(p.ETag), `"`))
		if err != nil || len(sum) != md5.Size {
			return "", false
		}
		h.Write(sum)
	}
	return fmt.Sprintf("%x-%d", h.Sum(nil), len(parts)), true
}

// multipartStored reports whether the object at key is what a multipart
// upload of these parts makes, by its size and its ETag.
//
// It is asked when the completion of the upload was answered NoSuchUpload.
// That is also the answer of a storage service to a completion it has
// carried out before: one whose answer was lost, so that the SDK sent it
// again. AWS S3 answers the repeated one as the first, others do not. The
// object then says whether the upload was completed or is gone. An object
// that is equal in every part is taken for it whoever stored it: what the
// client sent is there.
func multipartStored(ctx context.Context, client headObjectAPI, bucket, key string, parts []types.CompletedPart, size int64) bool {
	want, ok := multipartETag(parts)
	if !ok {
		return false
	}
	head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return false
	}
	return aws.ToInt64(head.ContentLength) == size && strings.EqualFold(strings.Trim(aws.ToString(head.ETag), `"`), want)
}

// isForbidden reports whether err from S3 means access was denied.
func isForbidden(err error) bool {
	if ae, ok := errors.AsType[smithy.APIError](err); ok {
		switch ae.ErrorCode() {
		case "AccessDenied", "Forbidden", "InvalidAccessKeyId", "SignatureDoesNotMatch":
			return true
		}
	}
	if re, ok := errors.AsType[*awshttp.ResponseError](err); ok {
		return re.HTTPStatusCode() == http.StatusForbidden
	}
	return false
}

// storageError is a failure of a call to the storage service, as the SFTP
// client is told of it: its text is the message of the SFTP status. What
// the storage service or the connection to it said is not in it. It can
// name the endpoint and the addresses of the storage service, which are
// not the client's to know, and goes to the events, the observer and the
// log instead: see withCause.
type storageError struct {
	// msg is what the client is told.
	msg string
	// cause is what happened.
	cause error
}

func (e *storageError) Error() string { return e.msg + ": " + sftp.ErrSSHFxFailure.Error() }

// Unwrap gives the SFTP status. The cause is not unwrapped: the SFTP
// library would take an error of the network in it for the status.
func (e *storageError) Unwrap() error { return sftp.ErrSSHFxFailure }

// withCause returns err as it is logged and given to the event hook and
// the observer: with what the storage service said, if err is a failure
// of a call to it. The result must not be sent to the client.
func withCause(err error) error {
	if se, ok := errors.AsType[*storageError](err); ok {
		return fmt.Errorf("%w: %w", err, se.cause)
	}
	return err
}

// sftpError converts an error from S3 into an error carrying an SFTP status,
// whose text is fit for the client. Errors that already carry an SFTP
// status are returned as is.
func sftpError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case isSFTPStatus(err):
		return err
	case isNoSuchUpload(err):
		// 404 as well, but it is not the file that is missing.
		return &storageError{msg: "the multipart upload is gone", cause: err}
	case isNotFound(err):
		return sftp.ErrSSHFxNoSuchFile
	case isForbidden(err):
		return sftp.ErrSSHFxPermissionDenied
	}
	if ae, ok := errors.AsType[smithy.APIError](err); ok {
		// The code of the error says what is wrong, and nothing about
		// the storage service that S3 does not say to anyone.
		return &storageError{msg: ae.ErrorCode(), cause: err}
	}
	// The answer never came, or not whole, or the request was given up.
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return &storageError{msg: "the storage service did not answer in time", cause: err}
	}
	return &storageError{msg: "the request to the storage service failed", cause: err}
}

func isSFTPStatus(err error) bool {
	for _, e := range []error{
		sftp.ErrSSHFxNoSuchFile,
		sftp.ErrSSHFxPermissionDenied,
		sftp.ErrSSHFxFailure,
		sftp.ErrSSHFxOpUnsupported,
		sftp.ErrSSHFxEOF,
	} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}
