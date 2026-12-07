//go:build unix && !aix

package sys

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

var _ Locker = (*OSFileStore)(nil)

// Lock takes an exclusive, non-blocking flock on the file name in the store's
// directory.  The kernel releases the lock when the returned io.Closer closes
// the file or when the process exits, so a crashed owner never leaves a stale
// lock.  The lock file stays in the directory after release.
func (s *OSFileStore) Lock(name string) (io.Closer, error) {
	path := filepath.Join(s.dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	raw, err := f.SyscallConn()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	var lockErr error
	if err := raw.Control(func(fd uintptr) {
		for {
			lockErr = unix.Flock(int(fd), unix.LOCK_EX|unix.LOCK_NB)
			if !errors.Is(lockErr, unix.EINTR) {
				break
			}
		}
	}); err != nil {
		_ = f.Close()
		return nil, err
	}
	if lockErr != nil {
		_ = f.Close()
		if errors.Is(lockErr, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: %s", ErrLocked, path)
		}
		return nil, fmt.Errorf("flock %s: %w", path, lockErr)
	}
	return f, nil
}
