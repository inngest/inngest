package coldqueue

import (
	"math/bits"
	"sync"
)

const (
	// Power-of-2 pool buckets covering 16 KiB (4 pages) through 4 MiB (BlockSize,
	// which covers DataPagesPerBlock*PageSize = 4,186,112 bytes).
	coldBufMinShift = 14 // 16 KiB
	coldBufMaxShift = 22 // 4 MiB
	coldBufBuckets  = coldBufMaxShift - coldBufMinShift + 1
	coldBufMaxCap   = 1 << coldBufMaxShift
)

var coldBufPools [coldBufBuckets]sync.Pool

func coldBufBucketForSize(n int) (idx int, bucketCap int, ok bool) {
	if n <= 0 {
		return 0, 1 << coldBufMinShift, true
	}
	if n > coldBufMaxCap {
		return -1, 0, false
	}
	if n <= 1<<coldBufMinShift {
		return 0, 1 << coldBufMinShift, true
	}
	shift := bits.Len(uint(n - 1))
	return shift - coldBufMinShift, 1 << shift, true
}

// getColdBuf returns a pointer to a pooled byte slice of exact length n
// (backed by a power-of-2 array in [16 KiB, 4 MiB]). Callers must not assume
// the contents are zeroed and must return the handle via putColdBuf once no
// references remain.
func getColdBuf(n int) *[]byte {
	idx, bucketCap, ok := coldBufBucketForSize(n)
	if !ok {
		b := make([]byte, n)
		return &b
	}
	if v := coldBufPools[idx].Get(); v != nil {
		p := v.(*[]byte)
		*p = (*p)[:n]
		return p
	}
	b := make([]byte, n, bucketCap)
	return &b
}

// getColdBufZeroLen returns a pooled byte slice with len == 0 and cap >= capHint.
func getColdBufZeroLen(capHint int) *[]byte {
	p := getColdBuf(capHint)
	*p = (*p)[:0]
	return p
}

// putColdBuf returns a slice handle obtained from getColdBuf to its power-of-2
// pool bucket. Oversized or non-bucket-sized buffers are left for GC.
func putColdBuf(p *[]byte) {
	if p == nil {
		return
	}
	c := cap(*p)
	if c < 1<<coldBufMinShift || c > coldBufMaxCap || (c&(c-1)) != 0 {
		return
	}
	idx := bits.TrailingZeros(uint(c)) - coldBufMinShift
	*p = (*p)[:c]
	coldBufPools[idx].Put(p)
}

// appendColdBuf appends src to pooled slice handle p, growing into the next
// power-of-2 pool bucket and returning the old buffer to the pool if needed.
func appendColdBuf(p *[]byte, src []byte) *[]byte {
	if p == nil {
		p = getColdBufZeroLen(len(src))
	}
	need := len(*p) + len(src)
	if need > cap(*p) {
		next := getColdBuf(need)
		n := copy(*next, *p)
		copy((*next)[n:], src)
		putColdBuf(p)
		return next
	}
	*p = append(*p, src...)
	return p
}
