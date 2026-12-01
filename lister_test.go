package sssftp

import (
	"errors"
	"io"
	"os"
	"testing"
)

// failingLister lists one page and then fails.
type failingLister struct {
	err error
}

func (l failingLister) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	if offset > 0 {
		return 0, l.err
	}
	dst[0] = &fileInfo{name: "first"}
	return 1, nil
}

// An open directory reports, when it is closed, the first error a page of
// its listing failed with. The end of the listing is not an error.
func TestTrackedListerReportsTheFirstError(t *testing.T) {
	pageErr := errors.New("page failed")
	for _, tc := range []struct {
		name string
		list func(offset int64) error
		want error
	}{
		{"a page fails", failingLister{pageErr}.listErr, pageErr},
		{"the listing ends", failingLister{io.EOF}.listErr, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var closeErr error
			h := &handler{}
			l, err := h.openLister(failingLister{tc.list(1)}, func(err error) {
				calls++
				closeErr = err
			})
			if err != nil {
				t.Fatal(err)
			}
			page := make([]os.FileInfo, 10)
			if n, err := l.ListAt(page, 0); n != 1 || err != nil {
				t.Fatalf("first page: %d, %v", n, err)
			}
			l.ListAt(page, 1)
			l.ListAt(page, 1)
			l.(io.Closer).Close()
			if calls != 1 {
				t.Errorf("the close was reported %d times, want 1", calls)
			}
			if closeErr != tc.want {
				t.Errorf("the listing ended with %v, want %v", closeErr, tc.want)
			}
		})
	}
}

// listErr returns the error l fails with after its first page.
func (l failingLister) listErr(int64) error { return l.err }
