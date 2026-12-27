package sssftp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"golang.org/x/crypto/ssh"
)

// StaticUsersFile is the format of a static user file.
type StaticUsersFile struct {
	Users []StaticUser `json:"users"`
}

// StaticUser is a user in a static user file.
type StaticUser struct {
	Name           string   `json:"name"`
	AuthorizedKeys []string `json:"authorized_keys"`
	HomeDirectory  string   `json:"home_directory"`
	S3             StaticS3 `json:"s3"`
	// Tenant and TenantLimits are the tenant of the user and its limits.
	// Users of one tenant are expected to carry the same limits.
	Tenant       string             `json:"tenant,omitempty"`
	TenantLimits StaticTenantLimits `json:"tenant_limits,omitzero"`
}

// StaticTenantLimits are the limits of the tenant of a StaticUser.
type StaticTenantLimits struct {
	MaxConnections int `json:"max_connections,omitempty"`
	MaxUploads     int `json:"max_uploads,omitempty"`
	MaxOpenFiles   int `json:"max_open_files,omitempty"`
	// Bytes in a second, over all transfers of the tenant.
	UploadBytesPerSecond   int64 `json:"upload_bytes_per_second,omitempty"`
	DownloadBytesPerSecond int64 `json:"download_bytes_per_second,omitempty"`
	// Operations begun in a second, over all connections of the tenant.
	OperationsPerSecond int `json:"operations_per_second,omitempty"`
}

// StaticS3 is the S3 access configuration of a StaticUser.
type StaticS3 struct {
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	UsePathStyle    bool   `json:"use_path_style"`
}

// StaticAuthenticator is a PublicKeyAuthenticator backed by a fixed set of
// users. It is meant for proof of concept and local use.
type StaticAuthenticator struct {
	users map[string]*User
}

var _ PublicKeyAuthenticator = (*StaticAuthenticator)(nil)

// LoadStaticAuthenticator reads a static user file in JSON format.
func LoadStaticAuthenticator(path string) (*StaticAuthenticator, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f StaticUsersFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", path, err)
	}
	return NewStaticAuthenticator(f.Users)
}

// NewStaticAuthenticator creates a StaticAuthenticator from users.
func NewStaticAuthenticator(users []StaticUser) (*StaticAuthenticator, error) {
	a := &StaticAuthenticator{users: make(map[string]*User, len(users))}
	for _, u := range users {
		if u.Name == "" {
			return nil, fmt.Errorf("user name is required")
		}
		if _, dup := a.users[u.Name]; dup {
			return nil, fmt.Errorf("duplicate user %q", u.Name)
		}
		keys := make([]ssh.PublicKey, 0, len(u.AuthorizedKeys))
		for _, line := range u.AuthorizedKeys {
			key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
			if err != nil {
				return nil, fmt.Errorf("invalid authorized key of user %q: %w", u.Name, err)
			}
			keys = append(keys, key)
		}
		a.users[u.Name] = &User{
			PublicKeys: keys,
			Session: &Session{
				User:          u.Name,
				HomeDirectory: u.HomeDirectory,
				Endpoint:      u.S3.Endpoint,
				Region:        u.S3.Region,
				UsePathStyle:  u.S3.UsePathStyle,
				Credentials:   credentials.NewStaticCredentialsProvider(u.S3.AccessKeyID, u.S3.SecretAccessKey, ""),
				Tenant:        u.Tenant,
				TenantLimits:  TenantLimits(u.TenantLimits),
			},
		}
	}
	return a, nil
}

// LookupUser implements PublicKeyAuthenticator.
func (a *StaticAuthenticator) LookupUser(_ context.Context, req *AuthRequest) (*User, error) {
	u, ok := a.users[req.User]
	if !ok {
		return nil, ErrAuthFailed
	}
	return u, nil
}
