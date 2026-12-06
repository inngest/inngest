//go:build !unix

package cold

import "fmt"

// mmapAnon allocates a zeroed buffer of size bytes on non-Unix platforms
// (e.g. Windows) where POSIX mmap is unavailable.
func mmapAnon(size int) ([]byte, error) {
	if size <= 0 {
		return nil, fmt.Errorf("cold: invalid mmap size %d", size)
	}
	return make([]byte, size), nil
}

// munmapAnon is a no-op for heap-backed buffers on non-Unix platforms.
func munmapAnon(b []byte) error {
	return nil
}
