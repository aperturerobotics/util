//go:build !darwin && !linux

package fsutil

import (
	"errors"
	"os"
)

// CloneFile reports that this platform has no copy-on-write file clone.
// errors.Is(err, errors.ErrUnsupported) holds for the result.
func CloneFile(dst, src string, perm os.FileMode) error {
	return &os.PathError{Op: "clone", Path: dst, Err: errors.ErrUnsupported}
}
