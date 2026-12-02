package sssftp

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
	return s3.New(opts)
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

// sftpError converts an error from S3 into an error carrying an SFTP status.
// Errors that already carry an SFTP status are returned as is.
func sftpError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case isSFTPStatus(err):
		return err
	case isNotFound(err):
		return sftp.ErrSSHFxNoSuchFile
	case isForbidden(err):
		return sftp.ErrSSHFxPermissionDenied
	}
	if ae, ok := errors.AsType[smithy.APIError](err); ok {
		return fmt.Errorf("%s: %w", ae.ErrorCode(), sftp.ErrSSHFxFailure)
	}
	return fmt.Errorf("%w: %w", sftp.ErrSSHFxFailure, err)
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
