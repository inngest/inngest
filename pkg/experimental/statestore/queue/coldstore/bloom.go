package coldstore

import (
	"encoding/binary"
	"math/bits"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// DefaultBloomBits is the default size of the lock-free coldItemBloom (1 Mbit = 128 KiB).
	DefaultBloomBits uint64 = 1 << 20
	bloomBlockWords         = 8 // 512-bit cache-line-aligned block
	bloomBlockBits          = bloomBlockWords * 64
	bloomProbes             = 5
)

// coldItemBloom is a lock-free cache-line-blocked Bloom filter over
// (QueueID, ItemKey). Reads and writes use atomic word operations with zero
// mutex contention so negative LookupExactItem and HasItem checks avoid Pebble.
type coldItemBloom struct {
	words     []atomic.Uint64
	blockMask uint64
}

func newColdItemBloom(numBits uint64) *coldItemBloom {
	if numBits < bloomBlockBits {
		numBits = bloomBlockBits
	}
	blocks := numBits / bloomBlockBits
	if blocks == 0 {
		blocks = 1
	}
	// Round up to power of two for fast bitmask indexing.
	if blocks&(blocks-1) != 0 {
		blocks = 1 << bits.Len64(blocks)
	}
	return &coldItemBloom{
		words:     make([]atomic.Uint64, blocks*bloomBlockWords),
		blockMask: blocks - 1,
	}
}

// Add inserts (queueID, itemKey) into the filter without taking any lock.
func (b *coldItemBloom) Add(queueID uint64, itemKey queue.ItemKey) {
	h1, h2 := hashQueueItem(queueID, itemKey)
	base := (h1 & b.blockMask) * bloomBlockWords

	var masks [bloomBlockWords]uint64
	for i := uint64(0); i < bloomProbes; i++ {
		bitPos := (h1 + i*h2) & (bloomBlockBits - 1)
		masks[bitPos>>6] |= uint64(1) << (bitPos & 63)
	}
	for w := uint64(0); w < bloomBlockWords; w++ {
		if m := masks[w]; m != 0 {
			// Fast read-before-RMW avoids dirtying cache lines when bits are already set.
			if b.words[base+w].Load()&m != m {
				b.words[base+w].Or(m)
			}
		}
	}
}

// MayContain reports whether (queueID, itemKey) may exist in the cold store.
// A false return is guaranteed exact (zero false negatives).
func (b *coldItemBloom) MayContain(queueID uint64, itemKey queue.ItemKey) bool {
	h1, h2 := hashQueueItem(queueID, itemKey)
	base := (h1 & b.blockMask) * bloomBlockWords
	for i := uint64(0); i < bloomProbes; i++ {
		bitPos := (h1 + i*h2) & (bloomBlockBits - 1)
		word := b.words[base+(bitPos>>6)].Load()
		if word&(uint64(1)<<(bitPos&63)) == 0 {
			return false
		}
	}
	return true
}

func hashQueueItem(queueID uint64, itemKey queue.ItemKey) (uint64, uint64) {
	k0 := binary.LittleEndian.Uint64(itemKey[0:8])
	k1 := binary.LittleEndian.Uint64(itemKey[8:16])
	h1 := mix64(queueID ^ mix64(k0^0x9e3779b97f4a7c15))
	h2 := mix64(k1 ^ (queueID * 0xbf58476d1ce4e5b9) ^ 0x94d049bb133111eb)
	h1 ^= h2 >> 17
	// Keep h2 odd so probes walk cleanly across the 512-bit block.
	h2 |= 1
	return h1, h2
}

func mix64(z uint64) uint64 {
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}
