package sssftp

import (
	"bytes"
	"errors"
	"testing"

	"github.com/pkg/sftp"
)

const (
	mib = 1024 * 1024
	gib = 1024 * mib
)

func TestSteppedPartSize(t *testing.T) {
	sizer, err := SteppedPartSize(8*mib, PartSizeStep{1001, 64 * mib}, PartSizeStep{5001, 512 * mib})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ part, want int }{
		{1, 8 * mib}, {1000, 8 * mib},
		{1001, 64 * mib}, {5000, 64 * mib},
		{5001, 512 * mib}, {MaxParts, 512 * mib},
	} {
		if got := sizer(tc.part); got != tc.want {
			t.Errorf("part %d has %d bytes, want %d", tc.part, got, tc.want)
		}
	}
	max, err := MaxUploadSize(sizer)
	if err != nil {
		t.Fatal(err)
	}
	// 1000 parts of 8 MiB, 4000 of 64 MiB, 5000 of 512 MiB
	if want := int64(1000*8+4000*64+5000*512) * mib; max != want {
		t.Errorf("the largest upload is %d bytes, want %d", max, want)
	}

	for _, tc := range []struct {
		name  string
		first int
		steps []PartSizeStep
	}{
		{"a first size below the minimum", MinPartSize - 1, nil},
		{"a first size above the maximum", MaxPartSize + 1, nil},
		{"a step size below the minimum", 8 * mib, []PartSizeStep{{100, mib}}},
		{"a step from part 1", 8 * mib, []PartSizeStep{{1, 16 * mib}}},
		{"steps out of order", 8 * mib, []PartSizeStep{{500, 16 * mib}, {100, 32 * mib}}},
		{"two steps from the same part", 8 * mib, []PartSizeStep{{500, 16 * mib}, {500, 32 * mib}}},
		{"a step past the last part", 8 * mib, []PartSizeStep{{MaxParts + 1, 16 * mib}}},
	} {
		if _, err := SteppedPartSize(tc.first, tc.steps...); err == nil {
			t.Errorf("%s was accepted", tc.name)
		}
	}
}

func TestMaxUploadSize(t *testing.T) {
	max, err := MaxUploadSize(FixedPartSize(DefaultPartSize))
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(MaxParts) * DefaultPartSize; max != want {
		t.Errorf("the largest upload with the default is %d bytes, want %d", max, want)
	}
	// The largest object S3 accepts is smaller than the largest parts add
	// up to; what a PartSizer allows is reported as it is.
	if max, err := MaxUploadSize(FixedPartSize(MaxPartSize)); err != nil || max != int64(MaxParts)*MaxPartSize {
		t.Errorf("MaxUploadSize with the largest parts: %d, %v", max, err)
	}
	if _, err := MaxUploadSize(FixedPartSize(mib)); err == nil {
		t.Error("a part size below the minimum was accepted")
	}
	if _, err := MaxUploadSize(func(part int) int {
		if part == 7000 {
			return 0
		}
		return 8 * mib
	}); err == nil {
		t.Error("a PartSizer that returns an invalid size for one part was accepted")
	}
	_ = gib
}

// An upload cuts its parts to the sizes its PartSizer gives.
func TestUploaderPartSizer(t *testing.T) {
	api := newFakeUploadAPI()
	// parts of 100, 100, 300, 300, 300, ... bytes
	cfg := uploadConfig{concurrency: 2, reorderLimit: 1000, partSizer: func(part int) (int, error) {
		if part <= 2 {
			return 100, nil
		}
		return 300, nil
	}}
	u := newUploader(t.Context(), api, "bucket", "key", cfg, nil)
	data := randomBytes(t, 100+100+300+300+50)
	for off := 0; off < len(data); off += 70 {
		end := min(off+70, len(data))
		if _, err := u.WriteAt(data[off:end], int64(off)); err != nil {
			t.Fatal(err)
		}
	}
	if err := u.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(api.objects["key"], data) {
		t.Error("the uploaded object differs from the data written")
	}
	want := map[int32]int{1: 100, 2: 100, 3: 300, 4: 300, 5: 50}
	if len(api.parts) != len(want) {
		t.Fatalf("%d parts were uploaded, want %d", len(api.parts), len(want))
	}
	for part, size := range want {
		if got := len(api.parts[part]); got != size {
			t.Errorf("part %d has %d bytes, want %d", part, got, size)
		}
	}
}

// A file smaller than its first part is sent in one request, whatever the
// later parts would be.
func TestUploaderPartSizerSmallFile(t *testing.T) {
	api := newFakeUploadAPI()
	cfg := uploadConfig{concurrency: 2, reorderLimit: 1000, partSizer: func(int) (int, error) { return 100, nil }}
	u := newUploader(t.Context(), api, "bucket", "key", cfg, nil)
	if _, err := u.WriteAt(make([]byte, 99), 0); err != nil {
		t.Fatal(err)
	}
	if err := u.Close(); err != nil {
		t.Fatal(err)
	}
	if api.puts != 1 || api.created != 0 {
		t.Errorf("puts=%d multipart uploads=%d, want 1 and 0", api.puts, api.created)
	}
}

// An upload whose PartSizer fails is aborted with that failure.
func TestUploaderPartSizerError(t *testing.T) {
	api := newFakeUploadAPI()
	sizeErr := errors.New("no size for this part")
	cfg := uploadConfig{concurrency: 2, reorderLimit: 1000, partSizer: func(part int) (int, error) {
		if part == 3 {
			return 0, sizeErr
		}
		return 100, nil
	}}
	u := newUploader(t.Context(), api, "bucket", "key", cfg, nil)
	_, err := u.WriteAt(make([]byte, 250), 0)
	if !errors.Is(err, sizeErr) || !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Fatalf("the write failed with %v, want the error of the PartSizer as an SFTP failure", err)
	}
	u.Close()
	if len(api.objects) != 0 {
		t.Error("an object was stored by a failed upload")
	}
	if api.created != api.aborted {
		t.Errorf("created=%d aborted=%d, want equal", api.created, api.aborted)
	}
}

// The Server turns the PartSizer of its configuration into one that
// refuses sizes S3 would refuse.
func TestServerPartSizer(t *testing.T) {
	cfg := (&Server{}).uploadConfig()
	if size, err := cfg.partSizer(1); err != nil || size != DefaultPartSize {
		t.Errorf("the default size of part 1 is %d, %v, want %d", size, err, DefaultPartSize)
	}
	if size, err := cfg.partSizer(MaxParts); err != nil || size != DefaultPartSize {
		t.Errorf("the default size of the last part is %d, %v, want %d", size, err, DefaultPartSize)
	}

	stepped, err := SteppedPartSize(8*mib, PartSizeStep{101, 16 * mib})
	if err != nil {
		t.Fatal(err)
	}
	cfg = (&Server{PartSize: stepped}).uploadConfig()
	if size, err := cfg.partSizer(101); err != nil || size != 16*mib {
		t.Errorf("the size of part 101 is %d, %v, want %d", size, err, 16*mib)
	}

	cfg = (&Server{PartSize: func(int) int { return mib }}).uploadConfig()
	if _, err := cfg.partSizer(1); !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Errorf("a part size below the minimum gave %v, want an SFTP failure", err)
	}
}
