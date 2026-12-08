//go:build linux

package engine

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// mmapAnon allocates an anonymous private read/write memory mapping of size
// bytes and best-effort hints transparent hugepages (MADV_HUGEPAGE) on Linux.
func mmapAnon(size int) ([]byte, error) {
	b, err := syscall.Mmap(-1, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return nil, err
	}
	_ = unix.Madvise(b, unix.MADV_HUGEPAGE)
	return b, nil
}

// munmapAnon releases a mapping obtained from mmapAnon.
func munmapAnon(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	return syscall.Munmap(b)
}
