//go:build !unix

package engine

// mmapAnon allocates a zeroed buffer of size bytes on non-Unix platforms
// (e.g. Windows) where POSIX mmap is unavailable.
func mmapAnon(size int) ([]byte, error) {
	return make([]byte, size), nil
}

// munmapAnon is a no-op for heap-backed buffers on non-Unix platforms.
func munmapAnon(b []byte) error {
	return nil
}

// madviseDontNeed is a no-op on non-Unix platforms where POSIX madvise is
// unavailable.
func madviseDontNeed(b []byte) error {
	return nil
}

// prefaultPages is a no-op for heap-backed buffers on non-Unix platforms.
func prefaultPages(b []byte) {}
