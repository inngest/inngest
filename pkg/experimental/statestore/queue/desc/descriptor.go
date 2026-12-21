package desc

import (
	"errors"
	"math"
)

// EmptyWatermarkMS is the sentinel value for ColdWheelMinAtMS when a queue has
// no cold timing-wheel items. It matches coldqueue.EmptyWatermarkMS so valid
// 0ms timestamps are never confused with an empty watermark.
const EmptyWatermarkMS int64 = math.MaxInt64

var (
	// ErrInvalidHandle is returned when a QueueHandle is zero, out of range,
	// freed, or carries a stale generation.
	ErrInvalidHandle = errors.New("queue/desc: invalid or stale queue handle")

	// ErrInvalidQueueID is returned when Create is called with queueID == 0.
	ErrInvalidQueueID = errors.New("queue/desc: queue id must be non-zero")

	// ErrDuplicatePointer is returned when Create is called for an already-live PointerKey.
	ErrDuplicatePointer = errors.New("queue/desc: pointer key already exists")

	// ErrDuplicateQueueID is returned when Create is called with an already-live QueueID.
	ErrDuplicateQueueID = errors.New("queue/desc: queue id already exists")

	// ErrQueueNotEmpty is returned by Release when a queue still has hot items,
	// L0 items, cold rows, cold timing-wheel items, in-progress leases,
	// provisional reservations, or active eviction pins.
	ErrQueueNotEmpty = errors.New("queue/desc: cannot release non-empty or pinned queue")
)

// QueueState identifies the depth-adaptive hot/cold storage representation
// encoded in Descriptor.Inline.
type QueueState uint8

const (
	// StateEmpty represents a queue with 0 hot items and 0 cold items.
	StateEmpty QueueState = iota
	// StateSingleton stores 1 hot item directly inside Descriptor.Inline.
	StateSingleton
	// StateSmall stores 2..16 hot items in a fixed-size pointer-free slab chunk.
	StateSmall
	// StateDeep stores >16 hot items in linked fixed-size pointer-free ring pages.
	StateDeep
	// StateColdOnly represents a queue with 0 hot items and ColdCount > 0.
	// Descriptor.Inline holds ColdMinAtMS and ColdHeadSeq.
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

// Caller-controlled Descriptor flag bits packed into Descriptor.Flags (1 byte).
const (
	FlagSequential        uint8 = 1 << 0
	FlagParked            uint8 = 1 << 1
	FlagIsReady           uint8 = 1 << 2
	FlagLastReadyAwaiting uint8 = 1 << 3
	FlagColdMetaLoaded    uint8 = 1 << 4
	FlagCancelClearedSeq  uint8 = 1 << 5

	// Store-owned internal flag bits masked out of SetFlag/ClearFlag.
	flagLRULinked    uint8 = 1 << 6
	flagHasSideData  uint8 = 1 << 7
	internalFlagMask uint8 = flagLRULinked | flagHasSideData
)

// QueueHandle is a 64-bit generation-checked runtime handle to a Descriptor slot.
// Low 32 bits store slotIndex + 1 (0 is InvalidHandle); high 32 bits store the
// monotonic 32-bit slot generation.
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
// Callers must still use Store.Resolve to check liveness and generation match.
func (h QueueHandle) IsValid() bool {
	return uint32(h) != 0 && uint32(h>>32) != 0
}

// ItemRef is a compact 24-byte pointer-free reference to one hot queue item.
type ItemRef struct {
	AtMS       int64
	ItemIDHash uint64
	PayloadRef uint64
}

// Descriptor is a fixed-size, 128-byte, pointer-free queue descriptor stored
// in non-relocating noscan slab pages.
//
// Layout (exact 128 bytes, zero Go pointers):
//
//	[  0.. 56): 7 x 8-byte fields (56B)
//	[ 56.. 80): Inline [3]uint64 union (24B)
//	[ 80..120): 10 x 4-byte fields (40B)
//	[120..124): 2 x 2-byte fields (4B)
//	[124..126): 2 x 1-byte fields (2B)
//	[126..128): reserved (2B)
type Descriptor struct {
	QueueID          uint64
	BucketID         uint64
	KeyHash          uint64
	ColdWheelMinAtMS int64
	LastReadyMinAt   int64
	StateRev         uint64
	ReadyEventSeq    uint64

	Inline [3]uint64

	ScopeHandle    uint32
	BucketVer      uint32
	Gen            uint32
	L0Count        uint32
	ColdCount      uint32
	ColdWheelCount uint32
	InProgCount    uint32
	EvictPinCount  uint32
	LRUPrev        uint32
	LRUNext        uint32

	ProvisionalCount uint16
	ProvLimit        uint16
	State            QueueState
	Flags            uint8
	_                uint16
}

// HasFlag reports whether all bits in flag are set on d.
func (d *Descriptor) HasFlag(flag uint8) bool {
	return d.Flags&flag == flag
}

// SetFlag sets caller-controlled flag bits on d. Store-owned internal bits
// (LRU membership and side-table presence) are masked out and ignored.
func (d *Descriptor) SetFlag(flag uint8) {
	d.Flags |= flag &^ internalFlagMask
}

// ClearFlag clears caller-controlled flag bits on d. Store-owned internal bits
// (LRU membership and side-table presence) are masked out and ignored.
func (d *Descriptor) ClearFlag(flag uint8) {
	d.Flags &^= flag &^ internalFlagMask
}

// IsLRULinked reports whether d is currently linked in Store's intrusive LRU list.
func (d *Descriptor) IsLRULinked() bool {
	return d.Flags&flagLRULinked != 0
}

// HasSideData reports whether d currently has any lazy side-table entries.
func (d *Descriptor) HasSideData() bool {
	return d.Flags&flagHasSideData != 0
}

// HotLen returns the number of hot items stored in d in O(1).
func (d *Descriptor) HotLen() uint32 {
	switch d.State {
	case StateSingleton:
		return 1
	case StateSmall:
		return uint32(d.Inline[2] & 0xFFFF)
	case StateDeep:
		return uint32(d.Inline[2] >> 32)
	default:
		return 0
	}
}

// HotMinAtMS returns the minimum AtMS across hot items in d in O(1).
func (d *Descriptor) HotMinAtMS() (int64, bool) {
	if d.HotLen() == 0 {
		return 0, false
	}
	return int64(d.Inline[0]), true
}

// ColdOnlyMeta returns (coldMinAtMS, coldHeadSeq, true) when d is in
// StateColdOnly. For queues with both hot and cold items, use Store.ColdMeta.
func (d *Descriptor) ColdOnlyMeta() (int64, uint64, bool) {
	if d.State != StateColdOnly {
		return 0, 0, false
	}
	return int64(d.Inline[0]), d.Inline[1], true
}

// CanRelease reports whether all active counts and pins on d are zero so its
// QueueID and slot can be safely released.
//
// Pruning contract: status flags (FlagParked, FlagIsReady, FlagColdMetaLoaded)
// are not checked here because Store does not own the external parked heap,
// ReadyHub, or cold metadata store. Phase 5 callers must unpark, emit
// ReadyEventEmpty, and reconcile cold metadata before calling Store.Release.
func (d *Descriptor) CanRelease() bool {
	return d.HotLen() == 0 &&
		d.ColdCount == 0 &&
		d.ColdWheelCount == 0 &&
		d.L0Count == 0 &&
		d.InProgCount == 0 &&
		d.ProvisionalCount == 0 &&
		d.EvictPinCount == 0
}

// QueueIDSeq is a deterministic monotonic QueueID allocator for tests and
// Phase 5 replicated partition apply paths. Because a single replicated batch
// at one PartitionSeq may create multiple queues, QueueID is assigned from
// this counter rather than derived from PartitionSeq alone.
type QueueIDSeq struct {
	next uint64
}

// NewQueueIDSeq creates a QueueIDSeq whose first call to Next returns start
// (clamped to at least 1 so QueueID 0 is never issued).
func NewQueueIDSeq(start uint64) *QueueIDSeq {
	if start == 0 {
		start = 1
	}
	return &QueueIDSeq{next: start}
}

// Next returns the next deterministic non-zero QueueID.
func (q *QueueIDSeq) Next() uint64 {
	if q.next == 0 {
		q.next = 1
	}
	id := q.next
	q.next++
	if q.next == 0 {
		q.next = 1
	}
	return id
}

// Peek returns the next QueueID that Next will issue without advancing.
func (q *QueueIDSeq) Peek() uint64 {
	if q.next == 0 {
		return 1
	}
	return q.next
}

// AdvanceTo ensures future calls to Next return values strictly greater than id
// (used during checkpoint or WAL recovery replay).
func (q *QueueIDSeq) AdvanceTo(id uint64) {
	if id >= q.next {
		q.next = id + 1
		if q.next == 0 {
			q.next = 1
		}
	}
}
