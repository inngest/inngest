package queue

import (
	"encoding/binary"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldqueue"
	"github.com/zeebo/xxh3"
)

const (
	// SlotCount is the number of virtual routing slots (0..4095), matching
	// kvstore.SlotCount and coldqueue.VShardID.
	SlotCount = 4096

	// StripeCount is the number of per-pointer lock stripes in Table.
	// Must be a power of two (256).
	StripeCount = 256

	// pointerKeyWireLen is the fixed canonical byte length of PointerKey:
	// 4×16 (ScopePath) + 4 (BucketVer) + 8 (BucketID) + 8 (KeyHash) = 84 bytes.
	pointerKeyWireLen = 64 + 4 + 8 + 8

	// PointerFlagSequential opts a pointer into strict sequential FIFO mode:
	// at most 1 item may be in-progress at a time for that pointer.
	PointerFlagSequential uint16 = 1 << 0

	// queue-reserved item flags occupy the high bits of Item.Flags so callers
	// may continue to use lower bits for opaque application flags.
	//
	// ItemFlagFinalizeOnEmpty marks a Start job so confirming its lease opts
	// its run into runTracker and atomically enqueues F when NormalJobs hits 0.
	ItemFlagFinalizeOnEmpty uint16 = 1 << 15
	// ItemFlagFinalize marks a queue-generated finalize job F, which is immune
	// to cancellations, deletes, scavenge drops, scope pause, and seenRing.
	ItemFlagFinalize uint16 = 1 << 14

	// DefaultScopePriority is the default dispatch priority resolved when no
	// pointer or ancestor scope priority override is active.
	DefaultScopePriority uint16 = 100

	// Scope level constants for hierarchical priority resolution, pausing, and stats.
	ScopeLevelL1      uint8 = 1
	ScopeLevelL2      uint8 = 2
	ScopeLevelL3      uint8 = 3
	ScopeLevelL4      uint8 = 4
	ScopeLevelPointer uint8 = 5
)

// ScopePath is a fixed-size, pointer-free, stack-allocated, comparable opaque
// 4-level hierarchy path (e.g., L1=Account, L2=Env, L3=App, L4=Group/Function).
type ScopePath struct {
	L1 [16]byte
	L2 [16]byte
	L3 [16]byte
	L4 [16]byte
}

// PointerKey is a fixed-size, pointer-free, stack-allocated, comparable queue
// pointer identifier.
type PointerKey struct {
	Scope     ScopePath
	BucketVer uint32
	BucketID  uint64
	KeyHash   uint64
}

// appendCanonical writes the fixed 84-byte little-endian canonical form of p
// into buf without allocating.
func (p PointerKey) encodeCanonical(buf *[pointerKeyWireLen]byte) {
	copy(buf[0:16], p.Scope.L1[:])
	copy(buf[16:32], p.Scope.L2[:])
	copy(buf[32:48], p.Scope.L3[:])
	copy(buf[48:64], p.Scope.L4[:])
	binary.LittleEndian.PutUint32(buf[64:68], p.BucketVer)
	binary.LittleEndian.PutUint64(buf[68:76], p.BucketID)
	binary.LittleEndian.PutUint64(buf[76:84], p.KeyHash)
}

// decodePointerKey reads a PointerKey from an 84-byte canonical slice.
func decodePointerKey(b []byte) PointerKey {
	var p PointerKey
	copy(p.Scope.L1[:], b[0:16])
	copy(p.Scope.L2[:], b[16:32])
	copy(p.Scope.L3[:], b[32:48])
	copy(p.Scope.L4[:], b[48:64])
	p.BucketVer = binary.LittleEndian.Uint32(b[64:68])
	p.BucketID = binary.LittleEndian.Uint64(b[68:76])
	p.KeyHash = binary.LittleEndian.Uint64(b[76:84])
	return p
}

// RouteHash returns the deterministic 64-bit xxhash64 routing hash of p with
// zero heap allocations.
func (p PointerKey) RouteHash() uint64 {
	var buf [pointerKeyWireLen]byte
	p.encodeCanonical(&buf)
	return xxhash.Sum64(buf[:])
}

// Slot returns the routing virtual-shard slot of p in [0, SlotCount-1].
func (p PointerKey) Slot() uint16 {
	return uint16(p.RouteHash() & (SlotCount - 1))
}

// PointerHash returns the deterministic 128-bit coldqueue.PointerHash for p
// (xxh3.Hash128 over the canonical 84-byte encoding, zero heap allocations).
func (p PointerKey) PointerHash() coldqueue.PointerHash {
	var buf [pointerKeyWireLen]byte
	p.encodeCanonical(&buf)
	h := xxh3.Hash128(buf[:])
	var out coldqueue.PointerHash
	binary.BigEndian.PutUint64(out[0:8], h.Hi)
	binary.BigEndian.PutUint64(out[8:16], h.Lo)
	return out
}

// StripeIndex returns the lock-stripe index in [0, 255] derived from high hash
// bits uncorrelated with the low 12 routing slot bits.
func (p PointerKey) StripeIndex() uint8 {
	return uint8((p.RouteHash() >> 32) & (StripeCount - 1))
}

// ItemKey is a fixed-size, pointer-free 128-bit item identifier (xxh3.Hash128).
type ItemKey = coldqueue.ItemKey

// HashItemID computes the 128-bit xxh3 ItemKey of an opaque item identifier.
func HashItemID(itemID []byte) ItemKey {
	return coldqueue.HashItemKey(itemID)
}

// ReadyEventKind identifies a pointer readiness state transition.
type ReadyEventKind uint8

const (
	ReadyEventReady ReadyEventKind = iota + 1
	ReadyEventEmpty
	ReadyEventParked
)

// ReadyEvent describes a pointer transition emitted to a ReadyObserver or
// returned by ReadyPointers.
type ReadyEvent struct {
	Kind                    ReadyEventKind
	Pointer                 PointerKey
	MinAtMS                 int64
	Count                   int64
	WakeAtMS                int64
	Priority                uint16
	ProvisionalCount        int64
	AwaitingConfirm         bool
	ProvisionalLeaseUntilMS int64
}

// ReadyObserver receives synchronous DRAM notifications when pointers become
// ready, empty, or parked. Implementations must not call back into Table while
// executing a callback and must not block.
type ReadyObserver interface {
	OnPointerReady(ptr PointerKey, minAtMS int64, count int64)
	OnPointerEmpty(ptr PointerKey)
	OnPointerParked(ptr PointerKey, wakeAtMS int64)
}

// ReadyEventObserver is an optional extension of ReadyObserver. When a Table's
// Observer implements ReadyEventObserver, emitEvents delivers full ReadyEvent
// payloads (including Priority, ProvisionalCount, AwaitingConfirm, and
// ProvisionalLeaseUntilMS) instead of the 3-argument callbacks.
type ReadyEventObserver interface {
	ReadyObserver
	OnReadyEvent(ev ReadyEvent)
}
