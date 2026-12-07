//go:build unix && !linux

package cold

import (
	"fmt"
	"syscall"
)

// mmapAnon allocates an anonymous private read/write memory mapping of size
// bytes on non-Linux Unix systems (macOS, BSD).
func mmapAnon(size int) ([]byte, error) {
	if size <= 0 {
		return nil, fmt.Errorf("cold: invalid mmap size %d", size)
	}
	return syscall.Mmap(-1, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
}

// munmapAnon releases a mapping obtained from mmapAnon.
func munmapAnon(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	return syscall.Munmap(b)
}
