//go:build darwin

package fsutil

import (
	"os"

	"golang.org/x/sys/unix"
)

// CloneFile makes dst a copy-on-write clone of the regular file src with
// permissions perm, sharing src's blocks until either file is written.
//
// dst keeps src's modification time. It never copies bytes and never follows
// a symlink at src. dst must not exist. When the filesystem cannot clone, such
// as across volumes or on a filesystem without clones,
// errors.Is(err, errors.ErrUnsupported) holds and dst is not created. On macOS
// this is clonefile(2) on APFS.
func CloneFile(dst, src string, perm os.FileMode) error {
	// Share src's blocks into a new dst without following a symlink.
	if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW|unix.CLONE_NOOWNERCOPY); err != nil {
		return &os.PathError{Op: "clonefile", Path: dst, Err: cloneUnsupported(err)}
	}
	return cloneFinish(dst, perm)
}
