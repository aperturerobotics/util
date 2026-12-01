//go:build linux

package fsutil

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// CloneFile makes dst a copy-on-write clone of the regular file src with
// permissions perm, sharing src's blocks until either file is written.
//
// dst keeps src's modification time, as clonefile(2) does on macOS, so a
// clone stays older than any index written after it and Git does not treat
// its stat data as racy. It never copies bytes and never follows a symlink at
// src. dst must not exist. When the filesystem cannot clone, such as ext4,
// tmpfs or a clone across filesystems, errors.Is(err, errors.ErrUnsupported)
// holds and dst is not left behind. On Linux this is the FICLONE ioctl, which
// XFS with reflink=1 and Btrfs support.
func CloneFile(dst, src string, perm os.FileMode) error {
	// Open the source without following a symlink or blocking on a FIFO.
	in, err := os.OpenFile(src, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return &os.PathError{Op: "clone", Path: src, Err: errors.New("not a regular file")}
	}

	// Create dst exclusively and share src's extents into it.
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
	if err == nil {
		// Carry src's mtime onto the clone and leave its atime alone.
		times := []unix.Timespec{
			{Nsec: unix.UTIME_OMIT},
			unix.NsecToTimespec(info.ModTime().UnixNano()),
		}
		err = unix.UtimesNanoAt(unix.AT_FDCWD, dst, times, unix.AT_SYMLINK_NOFOLLOW)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst)
		return &os.PathError{Op: "ficlone", Path: dst, Err: cloneUnsupported(err)}
	}
	return cloneFinish(dst, perm)
}
