//go:build linux || darwin

package sys

import "syscall"

// DiskSpace returns available (non-privileged) and total disk space in bytes
// for the filesystem backing the store's directory.
func (s *OSFileStore) DiskSpace() (freeBytes, totalBytes uint64, ok bool) {
	if s == nil || s.dir == "" {
		return 0, 0, false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.dir, &st); err != nil {
		return 0, 0, false
	}
	if st.Bsize <= 0 {
		return 0, 0, false
	}
	bsize := uint64(st.Bsize)
	var bavail uint64
	if st.Bavail > 0 {
		bavail = uint64(st.Bavail)
	}
	var blocks uint64
	if st.Blocks > 0 {
		blocks = uint64(st.Blocks)
	}
	return bavail * bsize, blocks * bsize, true
}
