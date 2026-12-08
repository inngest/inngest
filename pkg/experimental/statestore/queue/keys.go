package queue

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"

	"github.com/zeebo/xxh3"
)

// ItemKey is a fixed-size, pointer-free 128-bit item identifier (xxh3.Hash128).
type ItemKey [16]byte

// HashItemID computes the 128-bit xxh3 ItemKey of an opaque item identifier.
func HashItemID(itemID []byte) ItemKey {
	h := xxh3.Hash128(itemID)
	var out ItemKey
	binary.BigEndian.PutUint64(out[0:8], h.Hi)
	binary.BigEndian.PutUint64(out[8:16], h.Lo)
	return out
}

// IsZero reports whether k is the all-zero ItemKey.
func (k ItemKey) IsZero() bool { return k == (ItemKey{}) }

// Compare returns -1 if k < other, 0 if k == other, or +1 if k > other.
func (k ItemKey) Compare(other ItemKey) int { return bytes.Compare(k[:], other[:]) }

// Less reports whether k sorts strictly before other in canonical byte order.
func (k ItemKey) Less(other ItemKey) bool { return bytes.Compare(k[:], other[:]) < 0 }

// Hash64 returns a well-distributed 64-bit probe hash of k.
func (k ItemKey) Hash64() uint64 { return xxh3.Hash(k[:]) }

// String returns the lowercase hex encoding of k.
func (k ItemKey) String() string { return hex.EncodeToString(k[:]) }

// PointerHash is the fixed-size, pointer-free 128-bit hash identifying one
// logical queue pointer/bucket.
type PointerHash [16]byte

// IsZero reports whether p is the all-zero PointerHash.
func (p PointerHash) IsZero() bool { return p == (PointerHash{}) }

// Compare returns -1 if p < other, 0 if p == other, or +1 if p > other.
func (p PointerHash) Compare(other PointerHash) int { return bytes.Compare(p[:], other[:]) }

// Less reports whether p sorts strictly before other in canonical byte order.
func (p PointerHash) Less(other PointerHash) bool { return bytes.Compare(p[:], other[:]) < 0 }

// Hash64 returns a well-distributed 64-bit probe hash of p (for hash-table
// bucket probing with full 128-bit key equality checks).
func (p PointerHash) Hash64() uint64 { return xxh3.Hash(p[:]) }

// String returns the lowercase hex encoding of p.
func (p PointerHash) String() string { return hex.EncodeToString(p[:]) }
