//go:build !(linux || darwin)

package sys

// DiskSpace reports disk space for the store's backing directory. On platforms
// other than Linux and macOS, disk space probing is unsupported and returns ok=false.
func (s *OSFileStore) DiskSpace() (freeBytes, totalBytes uint64, ok bool) {
	return 0, 0, false
}
