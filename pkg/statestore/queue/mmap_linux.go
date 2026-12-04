//go:build linux

package queue

import (
	"errors"
	"sync/atomic"
	"syscall"
	"unsafe"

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

// madviseDontNeed advises the Linux kernel to immediately discard the backing
// physical pages of b and zero-fill them on next access.
func madviseDontNeed(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	err := unix.Madvise(b, unix.MADV_DONTNEED)
	if errors.Is(err, unix.ENOSYS) {
		return nil
	}
	return err
}

// prefaultPages eagerly faults in the physical backing pages of b.
func prefaultPages(b []byte) {
	if len(b) == 0 {
		return
	}
	_ = unix.Madvise(b, unix.MADV_WILLNEED)
	for i := 0; i+4 <= len(b); i += 4096 {
		atomic.AddUint32((*uint32)(unsafe.Pointer(&b[i])), 0)
	}
}
