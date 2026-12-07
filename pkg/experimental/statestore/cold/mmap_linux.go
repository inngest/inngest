//go:build linux

package cold

import (
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

const hugepageMinBytes = 16 << 20

// mmapAnon allocates an anonymous private read/write memory mapping of size
// bytes. On Linux, transparent hugepages (MADV_HUGEPAGE) are hinted only for
// mappings >= 16 MiB so small tables do not prematurely fault 2 MiB pages.
func mmapAnon(size int) ([]byte, error) {
	if size <= 0 {
		return nil, fmt.Errorf("cold: invalid mmap size %d", size)
	}
	b, err := syscall.Mmap(-1, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return nil, err
	}
	if size >= hugepageMinBytes {
		_ = unix.Madvise(b, unix.MADV_HUGEPAGE)
	}
	return b, nil
}

// munmapAnon releases a mapping obtained from mmapAnon.
func munmapAnon(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	return syscall.Munmap(b)
}
