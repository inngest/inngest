package desc

import (
	"bytes"
	"errors"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// EmptyWatermarkMS is the sentinel timestamp used when a cold queue, cold
	// timing wheel, or cold floor has no items. It matches
	// coldqueue.EmptyWatermarkMS so valid 0ms timestamps are never confused
	// with an empty watermark.
	EmptyWatermarkMS int64 = math.MaxInt64

	// DefaultIdlePageReserve is the maximum number of empty pages kept warm
	// per pool to avoid allocator churn on steady-state empty/active cycles.
	DefaultIdlePageReserve = 2

	// maxQueueIDSeq is the maximum 56-bit sequence value representable in a
	// stripe-encoded QueueID.
	maxQueueIDSeq uint64 = (uint64(1) << 56) - 1
)

var (
	// ErrInvalidHandle is returned when a QueueHandle is zero, out of range,
	// freed, relocated by compaction, or carries a stale generation.
	ErrInvalidHandle = errors.New("queue/desc: invalid or stale queue handle")

	// ErrInvalidQueueID is returned when Create or RestoreColdOnly is called
	// with queueID == 0.
	ErrInvalidQueueID = errors.New("queue/desc: queue id must be non-zero")

	// ErrDuplicatePointer is returned when Create or RestoreColdOnly is called
	// for an already-live PointerKey.
	ErrDuplicatePointer = errors.New("queue/desc: pointer key already exists")

	// ErrDuplicateQueueID is returned when Create or RestoreColdOnly is called
	// with an already-live QueueID.
	ErrDuplicateQueueID = errors.New("queue/desc: queue id already exists")

	// ErrDuplicateItem is returned by PushHot when an item with the same
	// 128-bit ItemKey already exists in the queue's hot window.
	ErrDuplicateItem = errors.New("queue/desc: duplicate item key")

	// ErrQueueNotEmpty is returned by Release when a queue still has hot items,
	// L0 items, cold rows, cold timing-wheel items, in-progress leases,
	// provisional reservations, or active eviction pins.
	ErrQueueNotEmpty = errors.New("queue/desc: cannot release non-empty or pinned queue")

	// ErrQueueNotColdOnly is returned by EvictColdOnly or RestoreColdOnly when
	// the queue is not an eligible idle StateColdOnly queue.
	ErrQueueNotColdOnly = errors.New("queue/desc: queue is not eligible for cold-only eviction")

	// ErrCounterOverflow is returned by checked counter mutators when an
	// increment would exceed the counter's integer range (clamped to max in
	// release builds, panics under -tags=invariants).
	ErrCounterOverflow = errors.New("queue/desc: counter overflow")

	// ErrCounterUnderflow is returned by checked counter mutators when a
	// decrement would drop below zero (clamped to 0 in release builds, panics
	// under -tags=invariants).
	ErrCounterUnderflow = errors.New("queue/desc: counter underflow")
)

// QueueState identifies the depth-adaptive hot/cold storage representation
// encoded in Descriptor.
type QueueState uint8

const (
	// StateEmpty represents a queue with 0 hot items and 0 cold items.
	StateEmpty QueueState = iota
	// StateSingleton stores 1 hot item in a pointer-free 64-slot singleton
	// page with AtMS and a 64-bit key prefix cached in Descriptor.inline.
	StateSingleton
	// StateSmall stores 2..16 hot items in a sorted 16-item pointer-free slab
	// chunk with zero byID index overhead.
	StateSmall
	// StateDeep stores >16 hot items (demoting back to StateSmall at <=8 items)
	// in doubly-linked 64-item pointer-free pages plus a lazy pointer-free byID
	// open-addressed hash table.
	StateDeep
	// StateColdOnly represents a queue with 0 hot items and ColdCount > 0.
	// Descriptor.inline caches ColdMinAtMS, ColdHeadSeq, and ColdFloorMS.
	StateColdOnly
)

// String returns a human-readable name for QueueState.
func (s QueueState) String() string {
	switch s {
	case StateEmpty:
		return "empty"
	case StateSingleton:
		return "singleton"
	case StateSmall:
		return "small"
	case StateDeep:
		return "deep"
	case StateColdOnly:
		return "cold_only"
	default:
		return "unknown"
	}
}

// Descriptor flag bits packed into Descriptor.flags (uint16: 14 caller bits
// plus 2 Store-owned internal bits).
const (
	FlagSequential        uint16 = 1 << 0
	FlagParked            uint16 = 1 << 1
	FlagIsReady           uint16 = 1 << 2
	FlagLastReadyAwaiting uint16 = 1 << 3
	FlagColdMetaLoaded    uint16 = 1 << 4
	FlagCancelClearedSeq  uint16 = 1 << 5

	// UserFlagMask selects all 14 caller-controlled flag bits.
	UserFlagMask uint16 = 0x3FFF

	// Store-owned internal flag bits masked out of SetFlag/ClearFlag/Flags.
	flagLRULinked    uint16 = 1 << 14
	flagHasSideData  uint16 = 1 << 15
	internalFlagMask uint16 = flagLRULinked | flagHasSideData
)

// EncodeQueueID packs a 56-bit monotonic sequence number and an 8-bit stripe
// identifier into a durable 64-bit QueueID.
func EncodeQueueID(seq uint64, stripe uint8) uint64 {
	return (seq << 8) | uint64(stripe)
}

// QueueIDStripe extracts the 8-bit stripe identifier from a QueueID.
func QueueIDStripe(id uint64) uint8 {
	return uint8(id & 0xFF)
}

// QueueIDSeqNum extracts the 56-bit sequence number from a QueueID.
func QueueIDSeqNum(id uint64) uint64 {
	return id >> 8
}

// QueueHandle is a 64-bit generation-checked runtime handle to a Descriptor slot.
// Low 32 bits store slotIndex + 1 (0 is InvalidHandle); high 32 bits store the
// monotonic 32-bit slot generation (4.29 billion recycles per slot).
type QueueHandle uint64

// InvalidHandle is the zero sentinel representing no queue.
const InvalidHandle QueueHandle = 0

func makeHandle(slot uint32, gen uint32) QueueHandle {
	return QueueHandle(uint64(gen)<<32 | uint64(slot+1))
}

// Slot returns the zero-based descriptor slot index encoded in h.
func (h QueueHandle) Slot() (uint32, bool) {
	low := uint32(h)
	if low == 0 {
		return 0, false
	}
	return low - 1, true
}

// Gen returns the 32-bit generation encoded in h.
func (h QueueHandle) Gen() uint32 {
	return uint32(h >> 32)
}

// IsValid reports whether h has non-zero slot and generation fields.
// Callers must still use Store.Resolve to verify liveness and generation match.
func (h QueueHandle) IsValid() bool {
	return uint32(h) != 0 && uint32(h>>32) != 0
}

// HotItem is a fixed-size, 72-byte, pointer-free hot queue entry matching
// queue/engine headWindow item semantics. Variable-length payload bytes live
// behind PayloadRef (hot arena handle or immutable coldlog ref) whose packed
// header carries EncodedLen.
//
// Layout (exact 72 bytes, zero Go pointers):
//
//	[ 0.. 8): AtMS (int64)
//	[ 8..16): EnqueueSeq (uint64)
//	[16..24): LastMutSeq (uint64)
//	[24..32): PayloadRef (uint64)
//	[32..48): ItemKey (queue.ItemKey, [16]byte)
//	[48..64): GroupID ([16]byte)
//	[64..65): Flags (uint8)
//	[65..66): Attempt (uint8)
//	[66..67): ScavengeCount (uint8)
//	[67..68): ProvisionalExpiries (uint8)
//	[68..72): reserved padding (4B)
type HotItem struct {
	AtMS                int64
	EnqueueSeq          uint64
	LastMutSeq          uint64
	PayloadRef          uint64
	ItemKey             queue.ItemKey
	GroupID             [16]byte
	Flags               uint8
	Attempt             uint8
	ScavengeCount       uint8
	ProvisionalExpiries uint8
	_                   uint32
}

// MutSeq returns the latest mutation sequence number affecting h
// (max(EnqueueSeq, LastMutSeq)).
func (h HotItem) MutSeq() uint64 {
	if h.LastMutSeq > h.EnqueueSeq {
		return h.LastMutSeq
	}
	return h.EnqueueSeq
}

// HotItemLess reports whether a sorts strictly before b in canonical
// deterministic (AtMS, ItemKey) ascending order.
func HotItemLess(a, b HotItem) bool {
	if a.AtMS != b.AtMS {
		return a.AtMS < b.AtMS
	}
	return bytes.Compare(a.ItemKey[:], b.ItemKey[:]) < 0
}

func hotItemCompareKey(a HotItem, atMS int64, key queue.ItemKey) int {
	if a.AtMS < atMS {
		return -1
	}
	if a.AtMS > atMS {
		return 1
	}
	return bytes.Compare(a.ItemKey[:], key[:])
}

// EvictedColdMeta holds the durable state captured when unloading an idle
// StateColdOnly queue from DRAM via Store.EvictColdOnly so it can later be
// rehydrated via Store.RestoreColdOnly with its exact QueueID and watermarks.
type EvictedColdMeta struct {
	Pointer          queue.PointerKey
	QueueID          uint64
	ColdCount        uint32
	ColdWheelCount   uint32
	ColdWheelMinAtMS int64
	ColdMinAtMS      int64
	ColdHeadSeq      uint64
	ColdFloorMS      int64
	Flags            uint16
}

// Descriptor is a fixed-size, 128-byte, pointer-free queue descriptor stored
// in 64-slot (8 KiB) noscan pages. All fields are unexported to enforce
// invariant preservation through Store methods and read-only accessors.
//
// Layout (exact 128 bytes, zero Go pointers):
//
//	[  0.. 56): 7 x 8-byte fields (56B)
//	[ 56.. 80): inline [3]uint64 union (24B)
//	[ 80..120): 10 x 4-byte fields (40B)
//	[120..126): 3 x 2-byte fields (6B)
//	[126..127): state (1B)
//	[127..128): reserved padding (1B)
type Descriptor struct {
	queueID          uint64
	bucketID         uint64
	keyHash          uint64
	coldWheelMinAtMS int64
	lastReadyMinAt   int64
	stateRev         uint64
	readyEventSeq    uint64

	inline [3]uint64

	scopeHandle    uint32
	bucketVer      uint32
	gen            uint32
	l0Count        uint32
	coldCount      uint32
	coldWheelCount uint32
	inProgCount    uint32
	evictPinCount  uint32
	lruPrev        uint32
	lruNext        uint32

	provisionalCount uint16
	provLimit        uint16
	flags            uint16
	state            QueueState
	_                uint8
}

// QueueID returns the durable stripe-encoded queue identifier.
func (d *Descriptor) QueueID() uint64 { return d.queueID }

// BucketID returns the queue pointer's bucket identifier.
func (d *Descriptor) BucketID() uint64 { return d.bucketID }

// KeyHash returns the queue pointer's key hash.
func (d *Descriptor) KeyHash() uint64 { return d.keyHash }

// BucketVer returns the queue pointer's bucket version.
func (d *Descriptor) BucketVer() uint32 { return d.bucketVer }

// State returns the queue's current depth-adaptive storage state.
func (d *Descriptor) State() QueueState { return d.state }

// Gen returns the slot's current 32-bit monotonic generation.
func (d *Descriptor) Gen() uint32 { return d.gen }

// L0Count returns the number of items resident in the L0 timing wheel.
func (d *Descriptor) L0Count() uint32 { return d.l0Count }

// ColdCount returns the number of items persisted in the cold tier.
func (d *Descriptor) ColdCount() uint32 { return d.coldCount }

// ColdWheelCount returns the number of items in the cold timing wheel.
func (d *Descriptor) ColdWheelCount() uint32 { return d.coldWheelCount }

// InProgCount returns the number of in-progress leased items.
func (d *Descriptor) InProgCount() uint32 { return d.inProgCount }

// ProvisionalCount returns the number of provisional reservations.
func (d *Descriptor) ProvisionalCount() uint16 { return d.provisionalCount }

// ProvLimit returns the provisional reservation limit.
func (d *Descriptor) ProvLimit() uint16 { return d.provLimit }

// EvictPinCount returns the active eviction pin reference count.
func (d *Descriptor) EvictPinCount() uint32 { return d.evictPinCount }

// ReadyEventSeq returns the monotonic ready-notification sequence number.
func (d *Descriptor) ReadyEventSeq() uint64 { return d.readyEventSeq }

// StateRev returns the monotonic descriptor state revision.
func (d *Descriptor) StateRev() uint64 { return d.stateRev }

// ColdWheelMinAtMS returns the earliest timestamp in the cold timing wheel, or
// EmptyWatermarkMS when empty.
func (d *Descriptor) ColdWheelMinAtMS() int64 { return d.coldWheelMinAtMS }

// LastReadyMinAt returns the last advertised ready minimum timestamp.
func (d *Descriptor) LastReadyMinAt() int64 { return d.lastReadyMinAt }

// ColdFloorMS returns the inline cold floor timestamp when d is in
// StateColdOnly, or EmptyWatermarkMS otherwise. For queues that may hold both
// hot and cold items, use Store.ColdFloorMS to consult lazy cold metadata.
func (d *Descriptor) ColdFloorMS() int64 {
	if d.state == StateColdOnly {
		return int64(d.inline[2])
	}
	return EmptyWatermarkMS
}

// Flags returns all caller-controlled flag bits set on d. Store-owned internal
// bits are masked out.
func (d *Descriptor) Flags() uint16 {
	return d.flags &^ internalFlagMask
}

// HasFlag reports whether all caller-controlled bits in flag are set on d.
func (d *Descriptor) HasFlag(flag uint16) bool {
	masked := flag &^ internalFlagMask
	if masked == 0 {
		return false
	}
	return d.flags&masked == masked
}

// IsLRULinked reports whether d is currently linked in Store's intrusive LRU list.
func (d *Descriptor) IsLRULinked() bool {
	return d.flags&flagLRULinked != 0
}

// HasSideData reports whether d currently has any lazy side-table entries.
func (d *Descriptor) HasSideData() bool {
	return d.flags&flagHasSideData != 0
}

// HotLen returns the number of hot items stored in d in O(1).
func (d *Descriptor) HotLen() uint32 {
	switch d.state {
	case StateSingleton:
		return 1
	case StateSmall:
		return uint32(d.inline[2] & 0xFFFF)
	case StateDeep:
		return uint32(d.inline[2] >> 32)
	default:
		return 0
	}
}

// HotMinAtMS returns the minimum AtMS across hot items in d in O(1).
func (d *Descriptor) HotMinAtMS() (int64, bool) {
	if d.HotLen() == 0 {
		return 0, false
	}
	return int64(d.inline[0]), true
}

// ColdOnlyMeta returns (coldMinAtMS, coldHeadSeq, true) when d is in
// StateColdOnly. For queues with both hot and cold items, use Store.ColdMeta.
func (d *Descriptor) ColdOnlyMeta() (int64, uint64, bool) {
	if d.state != StateColdOnly {
		return EmptyWatermarkMS, 0, false
	}
	return int64(d.inline[0]), d.inline[1], true
}

// CanRelease reports whether all active counts and pins on d are zero so its
// QueueID and descriptor slot can be safely released.
func (d *Descriptor) CanRelease() bool {
	return d.HotLen() == 0 &&
		d.coldCount == 0 &&
		d.coldWheelCount == 0 &&
		d.l0Count == 0 &&
		d.inProgCount == 0 &&
		d.provisionalCount == 0 &&
		d.evictPinCount == 0
}

// CanEvictColdOnly reports whether d is an idle, unparked StateColdOnly
// descriptor that can be unloaded from DRAM via Store.EvictColdOnly.
func (d *Descriptor) CanEvictColdOnly() bool {
	return d.state == StateColdOnly &&
		!d.HasFlag(FlagParked) &&
		d.HotLen() == 0 &&
		d.coldCount > 0 &&
		d.l0Count == 0 &&
		d.inProgCount == 0 &&
		d.provisionalCount == 0 &&
		d.evictPinCount == 0
}

// QueueIDSeq is a checkpointable deterministic monotonic QueueID allocator
// encoding an 8-bit stripe tag into every issued QueueID.
type QueueIDSeq struct {
	highWater uint64
}

// NewQueueIDSeq creates a QueueIDSeq initialized with the given highWater
// sequence number (0 means the first call to Next issues sequence 1).
func NewQueueIDSeq(highWater uint64) *QueueIDSeq {
	if highWater > maxQueueIDSeq {
		highWater = maxQueueIDSeq
	}
	return &QueueIDSeq{highWater: highWater}
}

// HighWater returns the highest 56-bit sequence number issued or restored so far.
func (q *QueueIDSeq) HighWater() uint64 {
	return q.highWater
}

// Restore monotonically advances the sequence high-water mark to at least
// highWater (used during checkpoint or WAL recovery). It never rewinds over
// already-issued sequence numbers.
func (q *QueueIDSeq) Restore(highWater uint64) {
	if highWater > maxQueueIDSeq {
		highWater = maxQueueIDSeq
	}
	if highWater > q.highWater {
		q.highWater = highWater
	}
}

// Next advances the monotonic sequence counter and returns the next non-zero
// stripe-encoded QueueID.
func (q *QueueIDSeq) Next(stripe uint8) uint64 {
	if q.highWater >= maxQueueIDSeq {
		q.highWater = 1
	} else {
		q.highWater++
	}
	return EncodeQueueID(q.highWater, stripe)
}

// Peek returns the next QueueID that Next(stripe) will issue without advancing.
func (q *QueueIDSeq) Peek(stripe uint8) uint64 {
	next := q.highWater + 1
	if q.highWater >= maxQueueIDSeq {
		next = 1
	}
	return EncodeQueueID(next, stripe)
}
