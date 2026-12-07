package wal

import (
	"bytes"
	"math/bits"
	"sync"
)

const (
	// walPoolMinShift is log2(8 KiB), the smallest pooled buffer class.
	// Payloads <= walInlineArenaThreshold (4 KiB) are copied into pendingArena.
	walPoolMinShift = 13
	// walPoolMaxShift is log2(16 MiB), the largest pooled buffer class.
	// Buffers above 16 MiB fall back to unpooled heap allocations.
	walPoolMaxShift = 24
	walPoolMinBytes = 1 << walPoolMinShift
	walPoolMaxBytes = 1 << walPoolMaxShift
	walPoolClasses  = walPoolMaxShift - walPoolMinShift + 1
)

// walBufPools stores power-of-two *[]byte buffers from 8 KiB through 16 MiB.
// Storing *[]byte avoids interface-boxing allocations on Put.
var walBufPools [walPoolClasses]sync.Pool

// walBufPoolClass returns the pool index for size, or -1 if size is outside
// (0, walPoolMaxBytes].
func walBufPoolClass(size int) int {
	if size <= 0 || size > walPoolMaxBytes {
		return -1
	}
	if size <= walPoolMinBytes {
		return 0
	}
	return bits.Len(uint(size-1)) - walPoolMinShift
}

// getWALBuf acquires a pooled *[]byte with cap == len >= size from the
// matching power-of-two class, or returns nil when size exceeds walPoolMaxBytes.
func getWALBuf(size int) *[]byte {
	idx := walBufPoolClass(size)
	if idx < 0 {
		return nil
	}
	classSize := 1 << (walPoolMinShift + idx)
	if bp, ok := walBufPools[idx].Get().(*[]byte); ok && bp != nil && cap(*bp) == classSize {
		*bp = (*bp)[:classSize:classSize]
		return bp
	}
	b := make([]byte, classSize)
	return &b
}

// putWALBuf returns a buffer acquired from getWALBuf to its size-class pool.
func putWALBuf(bp *[]byte) {
	if bp == nil {
		return
	}
	c := cap(*bp)
	idx := walBufPoolClass(c)
	if idx < 0 || c != 1<<(walPoolMinShift+idx) {
		return
	}
	*bp = (*bp)[:c:c]
	walBufPools[idx].Put(bp)
}

// cloneLargePayload copies src into a pooled buffer when len(src) <= 16 MiB,
// returning the exact-length view and the owning pool handle. Payloads above
// 16 MiB fall back to bytes.Clone with a nil handle.
func cloneLargePayload(src []byte) ([]byte, *[]byte) {
	if bp := getWALBuf(len(src)); bp != nil {
		buf := (*bp)[:len(src):len(src)]
		copy(buf, src)
		return buf, bp
	}
	return bytes.Clone(src), nil
}

// releaseWALBufs returns every handle in bufs to its pool and clears the slice
// elements so no buffer pointer remains retained.
func releaseWALBufs(bufs []*[]byte) {
	for i, bp := range bufs {
		if bp != nil {
			putWALBuf(bp)
			bufs[i] = nil
		}
	}
}
