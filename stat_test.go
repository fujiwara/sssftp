package sssftp

import (
	"context"
	"errors"
	"net/http"
	"testing"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/pkg/sftp"
)

// statAPI answers HeadObject and ListObjectsV2 as told. Any other call of
// the embedded nil interface panics, which no test here makes.
type statAPI struct {
	s3API
	head    error // the error of HeadObject, or nil for a file
	listed  bool  // whether ListObjectsV2 finds something under the prefix
	listErr error
}

func (a statAPI) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if a.head != nil {
		return nil, a.head
	}
	return &s3.HeadObjectOutput{ContentLength: new(int64(42))}, nil
}

func (a statAPI) ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if a.listErr != nil {
		return nil, a.listErr
	}
	out := &s3.ListObjectsV2Output{}
	if a.listed {
		out.Contents = []types.Object{{Key: new("home/file")}}
	}
	return out, nil
}

// s3Error is an error as the SDK returns for an HTTP status and error code.
func s3Error(status int, code string) error {
	return &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: code},
		},
	}
}

func TestStat(t *testing.T) {
	notFound := s3Error(http.StatusNotFound, "NotFound")
	forbidden := s3Error(http.StatusForbidden, "AccessDenied")
	broken := s3Error(http.StatusInternalServerError, "InternalError")
	loc := location{Bucket: "bucket", Key: "home"}

	for _, tc := range []struct {
		name    string
		api     statAPI
		wantDir bool
		wantErr error // nil for an entry
	}{
		{"a file", statAPI{}, false, nil},
		{"a directory", statAPI{head: notFound, listed: true}, true, nil},
		{"nothing", statAPI{head: notFound}, false, sftp.ErrSSHFxNoSuchFile},
		// A user who may list the prefix but not HEAD the key of the
		// directory itself still has the directory.
		{"a directory whose key may not be asked about", statAPI{head: forbidden, listed: true}, true, nil},
		{"denied, and nothing listed", statAPI{head: forbidden}, false, sftp.ErrSSHFxPermissionDenied},
		{"denied both ways", statAPI{head: forbidden, listErr: forbidden}, false, sftp.ErrSSHFxPermissionDenied},
		{"the listing fails", statAPI{head: notFound, listErr: broken}, false, sftp.ErrSSHFxFailure},
		{"the head fails", statAPI{head: broken, listed: true}, false, sftp.ErrSSHFxFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &handler{client: tc.api}
			info, err := h.stat(t.Context(), loc)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("stat returned %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if info.IsDir() != tc.wantDir {
				t.Errorf("stat reports a directory: %v, want %v", info.IsDir(), tc.wantDir)
			}
		})
	}
}

// The home directory of a user who may list it but not ask about its key
// is there.
func TestCheckHome(t *testing.T) {
	forbidden := s3Error(http.StatusForbidden, "AccessDenied")
	notFound := s3Error(http.StatusNotFound, "NotFound")
	for _, tc := range []struct {
		name    string
		home    string
		api     statAPI
		wantErr bool
	}{
		{"the root", "/", statAPI{head: forbidden, listErr: forbidden}, false},
		{"a directory", "/bucket/home", statAPI{head: notFound, listed: true}, false},
		{"a directory whose key may not be asked about", "/bucket/home", statAPI{head: forbidden, listed: true}, false},
		{"nothing", "/bucket/home", statAPI{head: notFound}, true},
		{"a file", "/bucket/home", statAPI{}, true},
		{"out of reach", "/bucket/home", statAPI{head: forbidden, listErr: forbidden}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &handler{client: tc.api, resolver: pathStyleResolver{}, home: tc.home}
			if err := h.checkHome(t.Context()); (err != nil) != tc.wantErr {
				t.Errorf("checkHome returned %v, want an error: %v", err, tc.wantErr)
			}
		})
	}
}
