package sssftp

import (
	"path"
	"strings"
)

// location is the S3 address that an SFTP path resolves to.
type location struct {
	Bucket string // empty for the root "/"
	Key    string // empty for the bucket itself. Never ends with "/"
}

func (l location) isRoot() bool   { return l.Bucket == "" }
func (l location) isBucket() bool { return l.Bucket != "" && l.Key == "" }

// dirPrefix returns the key prefix of objects under l seen as a directory.
func (l location) dirPrefix() string {
	if l.Key == "" {
		return ""
	}
	return l.Key + "/"
}

func (l location) String() string {
	return "/" + path.Join(l.Bucket, l.Key)
}

// pathResolver translates SFTP paths into S3 locations.
// LOGICAL-style mappings can be added as another implementation.
type pathResolver interface {
	Resolve(sftpPath string) (location, error)
}

// pathStyleResolver maps "/<bucket>/<key>" directly onto buckets and keys.
type pathStyleResolver struct{}

func (pathStyleResolver) Resolve(p string) (location, error) {
	p = cleanPath(p)
	if p == "/" {
		return location{}, nil
	}
	bucket, key, _ := strings.Cut(p[1:], "/")
	return location{Bucket: bucket, Key: key}, nil
}

// cleanPath returns p as a clean absolute path.
func cleanPath(p string) string {
	return path.Clean("/" + p)
}
