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
	// MaxAutoBloomBits caps automatic Bloom filter growth at 16 MiB (128 Mbit).
	MaxAutoBloomBits  uint64 = 16 << 23
	bloomBitsPerItem  uint64 = 10
	minAutoBloomItems uint64 = 100_000
	bloomBlockWords          = 8 // 512-bit cache-line-aligned block
	bloomBlockBits           = bloomBlockWords * 64
	bloomProbes              = 5

	segFilterExactCap   = 32
	segFilterBloomWords = 32 // 2048 bits (256 bytes)
	segFilterBloomMask  = segFilterBloomWords*64 - 1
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

func (b *coldItemBloom) numBits() uint64 {
	if b == nil {
		return 0
	}
	return uint64(len(b.words)) * 64
}

func (b *coldItemBloom) capacityItems() uint64 {
	return b.numBits() / bloomBitsPerItem
}

func nextPow2U64(n uint64) uint64 {
	if n <= 1 {
		return 1
	}
	if n&(n-1) == 0 {
		return n
	}
	if bits.Len64(n) >= 64 {
		return 1 << 63
	}
	return 1 << bits.Len64(n)
}

func bloomBitsForCount(liveCount uint64) uint64 {
	n := liveCount
	if n < minAutoBloomItems {
		n = minAutoBloomItems
	}
	if n > MaxAutoBloomBits/bloomBitsPerItem {
		return MaxAutoBloomBits
	}
	b := nextPow2U64(n * bloomBitsPerItem)
	if b > MaxAutoBloomBits {
		b = MaxAutoBloomBits
	}
	return b
}

func mix64(z uint64) uint64 {
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// segIDFilter tracks group hashes or queue IDs present in one coldlog segment.
// Up to segFilterExactCap distinct IDs are stored exactly with zero false
// positives before promoting in place to a compact 256-byte Bloom filter.
type segIDFilter struct {
	exact []uint64
	bloom *[segFilterBloomWords]uint64
}

func (f *segIDFilter) Add(id uint64) {
	if id == 0 {
		return
	}
	if f.bloom != nil {
		f.addBloom(id)
		return
	}
	for _, existing := range f.exact {
		if existing == id {
			return
		}
	}
	if len(f.exact) < segFilterExactCap {
		f.exact = append(f.exact, id)
		return
	}
	var b [segFilterBloomWords]uint64
	f.bloom = &b
	for _, existing := range f.exact {
		f.addBloom(existing)
	}
	f.exact = nil
	f.addBloom(id)
}

func (f *segIDFilter) MayContain(id uint64) bool {
	if id == 0 {
		return false
	}
	if f.bloom != nil {
		h1 := mix64(id)
		h2 := mix64(id ^ 0x9e3779b97f4a7c15)
		for i := uint64(0); i < 4; i++ {
			pos := (h1 + i*h2) & segFilterBloomMask
			if f.bloom[pos>>6]&(uint64(1)<<(pos&63)) == 0 {
				return false
			}
		}
		return true
	}
	for _, existing := range f.exact {
		if existing == id {
			return true
		}
	}
	return false
}

func (f *segIDFilter) addBloom(id uint64) {
	h1 := mix64(id)
	h2 := mix64(id ^ 0x9e3779b97f4a7c15)
	for i := uint64(0); i < 4; i++ {
		pos := (h1 + i*h2) & segFilterBloomMask
		f.bloom[pos>>6] |= uint64(1) << (pos & 63)
	}
}
