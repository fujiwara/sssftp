package sssftp

import "testing"

func TestPathStyleResolver(t *testing.T) {
	for _, tc := range []struct {
		path       string
		wantBucket string
		wantKey    string
		wantString string
	}{
		{"/", "", "", "/"},
		{"", "", "", "/"},
		{".", "", "", "/"},
		{"/bucket", "bucket", "", "/bucket"},
		{"/bucket/", "bucket", "", "/bucket"},
		{"bucket/file", "bucket", "file", "/bucket/file"},
		{"/bucket/dir/file.txt", "bucket", "dir/file.txt", "/bucket/dir/file.txt"},
		{"/bucket/dir/", "bucket", "dir", "/bucket/dir"},
		{"/bucket//dir/./file", "bucket", "dir/file", "/bucket/dir/file"},
		{"/bucket/dir/../file", "bucket", "file", "/bucket/file"},
		{"/bucket/../other/file", "other", "file", "/other/file"},
		{"/../../bucket/file", "bucket", "file", "/bucket/file"},
		{"/bucket/..", "", "", "/"},
	} {
		loc, err := pathStyleResolver{}.Resolve(tc.path)
		if err != nil {
			t.Errorf("Resolve(%q): %v", tc.path, err)
			continue
		}
		if loc.Bucket != tc.wantBucket || loc.Key != tc.wantKey {
			t.Errorf("Resolve(%q) = bucket %q key %q, want bucket %q key %q", tc.path, loc.Bucket, loc.Key, tc.wantBucket, tc.wantKey)
		}
		if got := loc.String(); got != tc.wantString {
			t.Errorf("Resolve(%q).String() = %q, want %q", tc.path, got, tc.wantString)
		}
	}
}

func TestLocationDirPrefix(t *testing.T) {
	for _, tc := range []struct {
		loc  location
		want string
	}{
		{location{Bucket: "bucket"}, ""},
		{location{Bucket: "bucket", Key: "dir"}, "dir/"},
		{location{Bucket: "bucket", Key: "a/b"}, "a/b/"},
	} {
		if got := tc.loc.dirPrefix(); got != tc.want {
			t.Errorf("%v.dirPrefix() = %q, want %q", tc.loc, got, tc.want)
		}
	}
}
