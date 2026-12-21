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
	block, probes := hashQueueItem(queueID, itemKey)
	base := (block & b.blockMask) * bloomBlockWords

	var masks [bloomBlockWords]uint64
	for range bloomProbes {
		bitPos := probes & (bloomBlockBits - 1)
		probes >>= 9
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
	block, probes := hashQueueItem(queueID, itemKey)
	base := (block & b.blockMask) * bloomBlockWords
	for range bloomProbes {
		bitPos := probes & (bloomBlockBits - 1)
		probes >>= 9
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
	// use both halves of the key for each hash.  sharing the block
	// bits with the probes gives every key in a block the same first bit.
	seed := mix64(queueID ^ mix64(k0^0x9e3779b97f4a7c15) ^ k1)
	return seed, mix64(seed ^ 0x94d049bb133111eb)
}

func mix64(z uint64) uint64 {
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}
