//go:build darwin || linux

package fsutil

import (
	"errors"
	"os"
	"syscall"
)

// cloneUnsupported marks an error that says the filesystem cannot clone src
// into dst, such as a filesystem without reflinks or a clone across two
// filesystems, so that errors.Is(err, errors.ErrUnsupported) holds for it.
func cloneUnsupported(err error) error {
	switch {
	case errors.Is(err, syscall.ENOTSUP),
		errors.Is(err, syscall.EOPNOTSUPP),
		errors.Is(err, syscall.EXDEV),
		errors.Is(err, syscall.EINVAL),
		errors.Is(err, syscall.ENOTTY),
		errors.Is(err, syscall.ENOSYS):
		return errors.Join(errors.ErrUnsupported, err)
	}
	return err
}

// cloneFinish sets the clone's permissions and confirms it is a regular file,
// removing dst when either fails.
func cloneFinish(dst string, perm os.FileMode) error {
	// Set the requested permissions on the new file.
	err := os.Chmod(dst, perm)

	// Refuse anything but a regular file, such as a cloned directory.
	if err == nil {
		var info os.FileInfo
		info, err = os.Lstat(dst)
		if err == nil && !info.Mode().IsRegular() {
			err = errors.New("clone source is not a regular file")
		}
	}
	if err != nil {
		_ = os.RemoveAll(dst)
	}
	return err
}
