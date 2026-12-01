package sssftp

import "testing"

func TestCopySource(t *testing.T) {
	for _, tc := range []struct {
		loc  location
		want string
	}{
		{location{Bucket: "bucket", Key: "file.txt"}, "bucket/file.txt"},
		{location{Bucket: "bucket", Key: "dir/sub/file.txt"}, "bucket/dir/sub/file.txt"},
		{location{Bucket: "bucket", Key: "a b.txt"}, "bucket/a%20b.txt"},
		{location{Bucket: "bucket", Key: "a+b.txt"}, "bucket/a%2Bb.txt"},
		{location{Bucket: "bucket", Key: "a&b#c?d%e"}, "bucket/a%26b%23c%3Fd%25e"},
		{location{Bucket: "bucket", Key: "dir +/日本語"}, "bucket/dir%20%2B/%E6%97%A5%E6%9C%AC%E8%AA%9E"},
	} {
		if got := copySource(tc.loc); got != tc.want {
			t.Errorf("copySource(%v) = %q, want %q", tc.loc, got, tc.want)
		}
	}
}
