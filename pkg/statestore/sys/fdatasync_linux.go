//go:build linux

package sys

import (
	"errors"

	"golang.org/x/sys/unix"
)

// Fdatasync flushes file data and size-critical metadata without forcing full
// inode metadata syncs via fsync.
func (o *osFile) Fdatasync() error {
	raw, err := o.f.SyscallConn()
	if err != nil {
		return err
	}
	var syncErr error
	if err := raw.Control(func(fd uintptr) {
		for {
			syncErr = unix.Fdatasync(int(fd))
			if !errors.Is(syncErr, unix.EINTR) {
				break
			}
		}
	}); err != nil {
		return err
	}
	return syncErr
}

// Preallocate reserves up to size bytes of disk extents via fallocate with
// FALLOC_FL_KEEP_SIZE so logical file Size() remains unchanged while avoiding
// incremental extent-tree allocations during sequential appends.
func (o *osFile) Preallocate(size int64) error {
	if size <= 0 {
		return nil
	}
	raw, err := o.f.SyscallConn()
	if err != nil {
		return err
	}
	var allocErr error
	if err := raw.Control(func(fd uintptr) {
		for {
			allocErr = unix.Fallocate(int(fd), unix.FALLOC_FL_KEEP_SIZE, 0, size)
			if !errors.Is(allocErr, unix.EINTR) {
				break
			}
		}
	}); err != nil {
		return err
	}
	if errors.Is(allocErr, unix.EOPNOTSUPP) || errors.Is(allocErr, unix.ENOSYS) {
		return nil
	}
	return allocErr
}

// AdviseDontNeed hints via posix_fadvise(POSIX_FADV_DONTNEED) that pages in
// [off, off+length) (or the whole file when length == 0) can be evicted from
// the OS page cache.
func (o *osFile) AdviseDontNeed(off, length int64) error {
	if off < 0 || length < 0 {
		return nil
	}
	raw, err := o.f.SyscallConn()
	if err != nil {
		return err
	}
	var advErr error
	if err := raw.Control(func(fd uintptr) {
		for {
			advErr = unix.Fadvise(int(fd), off, length, unix.FADV_DONTNEED)
			if !errors.Is(advErr, unix.EINTR) {
				break
			}
		}
	}); err != nil {
		return err
	}
	if errors.Is(advErr, unix.EOPNOTSUPP) || errors.Is(advErr, unix.ENOSYS) {
		return nil
	}
	return advErr
}
