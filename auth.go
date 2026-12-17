package sssftp

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"golang.org/x/crypto/ssh"
)

// ErrAuthFailed is returned by authenticators to reject a login attempt.
var ErrAuthFailed = errors.New("authentication failed")

// AuthRequest describes a login attempt.
type AuthRequest struct {
	User       string
	RemoteAddr net.Addr
}

// Session is the result of a successful authentication.
// It tells the gateway how to reach S3 on behalf of the user.
type Session struct {
	// User is the name used in logs and events.
	User string
	// HomeDirectory is the initial directory, such as "/bucket/prefix".
	// An empty value means "/".
	HomeDirectory string
	// Endpoint is the base URL of the S3-compatible service.
	// An empty value means the default AWS endpoint for Region.
	Endpoint string
	// Region is the signing region.
	Region string
	// Credentials provides the user's own S3 credentials.
	Credentials aws.CredentialsProvider
	// UsePathStyle selects path-style addressing (http://host/bucket/key).
	UsePathStyle bool

	// Tenant names the tenant the user belongs to, for the limits a
	// tenant has over all its users and connections. It also appears in
	// events and traces. A session without a tenant is not limited in
	// this way.
	Tenant string
	// TenantLimits are the limits of Tenant. They are the tenant's, not
	// the session's: whenever this session asks for a connection, an
	// upload or an open file, what the tenant has in use on the server is
	// compared with these values. Sessions of one tenant may come with
	// different values, when the limits have changed between two logins;
	// what is in use already is never cut off.
	TenantLimits TenantLimits
}

// User is what a PublicKeyAuthenticator knows about a user name.
type User struct {
	// PublicKeys are the keys allowed to log in as this user.
	PublicKeys []ssh.PublicKey
	// Session is used when one of PublicKeys authenticates.
	Session *Session
}

// PublicKeyAuthenticator looks up a user for public key authentication.
// The Server matches the offered key against User.PublicKeys and verifies
// the signature.
//
// LookupUser must have no side effects: it is called before the client has
// proven possession of a key, and can be called several times per connection.
// Return ErrAuthFailed (or any error) for unknown users.
type PublicKeyAuthenticator interface {
	LookupUser(ctx context.Context, req *AuthRequest) (*User, error)
}

// PasswordAuthenticator verifies a user name and password.
// Return ErrAuthFailed (or any error) to reject.
type PasswordAuthenticator interface {
	AuthenticatePassword(ctx context.Context, req *AuthRequest, password string) (*Session, error)
}

// AccessKeyAuthenticator is a PasswordAuthenticator that treats the user name
// as an S3 access key ID and the password as its secret access key.
type AccessKeyAuthenticator struct {
	// Endpoint, Region and UsePathStyle are copied into the Session.
	Endpoint     string
	Region       string
	UsePathStyle bool

	// Verify checks that the credentials in the Session are valid.
	// If nil, the credentials are verified by calling ListBuckets.
	Verify func(ctx context.Context, sess *Session) error

	// HomeDirectory chooses the home directory of the Session.
	// If nil, the home directory is "/".
	HomeDirectory func(ctx context.Context, sess *Session) (string, error)

	// Prepare, if set, completes the Session after the credentials have
	// been verified: it is where the tenant of an access key and its
	// limits are set. An error refuses the login.
	Prepare func(ctx context.Context, sess *Session) error
}

var _ PasswordAuthenticator = (*AccessKeyAuthenticator)(nil)

// AuthenticatePassword implements PasswordAuthenticator.
func (a *AccessKeyAuthenticator) AuthenticatePassword(ctx context.Context, req *AuthRequest, password string) (*Session, error) {
	if req.User == "" || password == "" {
		return nil, ErrAuthFailed
	}
	sess := &Session{
		User:         req.User,
		Endpoint:     a.Endpoint,
		Region:       a.Region,
		UsePathStyle: a.UsePathStyle,
		Credentials:  credentials.NewStaticCredentialsProvider(req.User, password, ""),
	}
	verify := a.Verify
	if verify == nil {
		verify = VerifyByListBuckets
	}
	if err := verify(ctx, sess); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAuthFailed, err)
	}
	if a.HomeDirectory != nil {
		home, err := a.HomeDirectory(ctx, sess)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrAuthFailed, err)
		}
		sess.HomeDirectory = home
	}
	if a.Prepare != nil {
		if err := a.Prepare(ctx, sess); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrAuthFailed, err)
		}
	}
	return sess, nil
}

// VerifyByListBuckets verifies the credentials of sess by calling ListBuckets.
//
// With the context a Server gives an authenticator, the call is made as
// the calls of that Server's sessions are: over the HTTP client they share,
// with ConfigureS3Transport, ConfigureS3 and S3MaxAttempts applied. With
// any other context it is made with the defaults of the library.
func VerifyByListBuckets(ctx context.Context, sess *Session) error {
	st := s3Settings{httpClient: defaultHTTPClient()}
	if settings, ok := ctx.Value(s3SettingsKey{}).(func() s3Settings); ok {
		st = settings()
	}
	// The call is bounded by ctx, which the Server gives the deadline of
	// the handshake.
	client := newS3Client(sess, st)
	_, err := client.ListBuckets(ctx, &s3.ListBucketsInput{MaxBuckets: aws.Int32(1)})
	return err
}
