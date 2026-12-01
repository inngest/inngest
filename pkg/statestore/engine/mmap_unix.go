//go:build unix && !linux

package engine

import (
	"errors"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// mmapAnon allocates an anonymous private read/write memory mapping of size
// bytes on non-Linux Unix systems (macOS, BSD).
func mmapAnon(size int) ([]byte, error) {
	return syscall.Mmap(-1, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
}

// munmapAnon releases a mapping obtained from mmapAnon.
func munmapAnon(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	return syscall.Munmap(b)
}

// madviseDontNeed marks the physical pages backing b as reclaimable by the OS
// VM subsystem on non-Linux Unix systems (macOS, BSD).
func madviseDontNeed(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	err := unix.Madvise(b, unix.MADV_FREE)
	if errors.Is(err, unix.ENOSYS) {
		return nil
	}
	return err
}

// prefaultPages eagerly faults in the physical backing pages of b via a 4 KiB
// stride atomic write-touch that preserves existing bytes and cannot be elided
// by the compiler.
func prefaultPages(b []byte) {
	for i := 0; i+4 <= len(b); i += 4096 {
		atomic.AddUint32((*uint32)(unsafe.Pointer(&b[i])), 0)
	}
}
