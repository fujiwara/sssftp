package sssftp

import (
	"fmt"
	"slices"
)

const (
	// MinPartSize is the smallest size S3 accepts for a part of a
	// multipart upload other than the last.
	MinPartSize = 5 * 1024 * 1024
	// MaxPartSize is the largest size S3 accepts for a part. It does not
	// fit in an int where int has 32 bits; a part is held in memory, so
	// such a system could not use parts that large anyway.
	MaxPartSize = 5 * 1024 * 1024 * 1024
	// MaxParts is the largest number of parts S3 accepts in one upload.
	MaxParts = 10000
)

// PartSizer decides the size in bytes of each part of a multipart upload.
// It is called with the number of the part about to be filled, from 1 to
// MaxParts, and must return a size from MinPartSize to MaxPartSize. An
// upload whose PartSizer returns anything else fails.
//
// The sizes bound two things, in opposite directions:
//
//   - The largest file that can be uploaded is the sum of the sizes of all
//     MaxParts parts (MaxUploadSize).
//   - The memory of one upload is that of the parts being filled and
//     uploaded, UploadConcurrency+1 of them, each as large as the part at
//     that point of the file.
//
// A PartSizer that grows lets small files stay cheap and large files fit.
type PartSizer func(partNumber int) int

// FixedPartSize returns a PartSizer that gives every part the same size.
func FixedPartSize(size int) PartSizer {
	return func(int) int { return size }
}

// PartSizeStep is a step of SteppedPartSize: from part number FromPart on,
// parts have Size bytes.
type PartSizeStep struct {
	FromPart int
	Size     int
}

// SteppedPartSize returns a PartSizer that starts with parts of first bytes
// and changes the size at each step. For example,
//
//	SteppedPartSize(8<<20, PartSizeStep{1001, 64 << 20}, PartSizeStep{5001, 512 << 20})
//
// uploads the first 1,000 parts of a file (about 7.8 GiB) with 8 MiB each,
// the next 4,000 (250 GiB) with 64 MiB, and the rest with 512 MiB, for a
// largest file of about 2.7 TiB.
//
// It fails if a size is out of range, or if the steps do not come in
// increasing order of part numbers starting after part 1.
func SteppedPartSize(first int, steps ...PartSizeStep) (PartSizer, error) {
	if err := checkPartSize(first); err != nil {
		return nil, err
	}
	last := 1
	for _, step := range steps {
		if step.FromPart <= last || step.FromPart > MaxParts {
			return nil, fmt.Errorf("sssftp: part size step from part %d: steps must be in increasing order of part numbers from 2 to %d", step.FromPart, MaxParts)
		}
		if err := checkPartSize(step.Size); err != nil {
			return nil, err
		}
		last = step.FromPart
	}
	steps = slices.Clone(steps)
	return func(partNumber int) int {
		size := first
		for _, step := range steps {
			if partNumber < step.FromPart {
				break
			}
			size = step.Size
		}
		return size
	}, nil
}

func checkPartSize(size int) error {
	// As int64: where int has 32 bits, MaxPartSize does not fit in one,
	// and no size can exceed it.
	if size < MinPartSize || int64(size) > MaxPartSize {
		return fmt.Errorf("sssftp: part size %d is out of range: it must be from %d to %d bytes", size, MinPartSize, int64(MaxPartSize))
	}
	return nil
}

// MaxUploadSize returns the size in bytes of the largest file that can be
// uploaded with sizer: the sum of the sizes of all MaxParts parts. It
// fails if sizer returns a size that is out of range.
func MaxUploadSize(sizer PartSizer) (int64, error) {
	var total int64
	for part := 1; part <= MaxParts; part++ {
		size := sizer(part)
		if err := checkPartSize(size); err != nil {
			return 0, fmt.Errorf("part %d: %w", part, err)
		}
		total += int64(size)
	}
	return total, nil
}
