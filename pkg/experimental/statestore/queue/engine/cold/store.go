// Package coldqueue stores large queue backlogs and distant timers on disk
// so the queue can keep memory for jobs that are due soon.  the
// ODirectFIFOWheelStore uses 4 MiB O_DIRECT blocks for FIFO segments and for
// timer buckets grouped by due time.  it uses sys.FileStore and sys.IOPool
// so tests can run the same recovery code against power loss, torn pages,
// and I/O errors from a simulated disk without scheduling I/O workers.
package coldqueue

import (
	"context"
	"encoding/binary"
	"errors"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

type ItemKey = queue.ItemKey

func HashItemKey(itemID []byte) ItemKey {
	return queue.HashItemID(itemID)
}

// ItemKeyFromUint64 constructs an ItemKey from a uint64 (big-endian in low 8
// bytes) so numeric order matches ItemKey.Compare order. Useful for tests.
func ItemKeyFromUint64(v uint64) ItemKey {
	var out ItemKey
	binary.BigEndian.PutUint64(out[8:16], v)
	return out
}

// VShardID identifies a logical virtual shard (0..4095) inside a cold store.
type VShardID uint16

type PointerHash = queue.PointerHash

// PointerHashFromUint64 constructs a PointerHash from a uint64 (big-endian in
// low 8 bytes) so numeric order matches PointerHash.Compare order. Useful for
// tests.
func PointerHashFromUint64(v uint64) PointerHash {
	var out PointerHash
	binary.BigEndian.PutUint64(out[8:16], v)
	return out
}

// LaneID selects the FIFO priority lane for a pointer's cold backlog.
type LaneID uint8

const (
	// LanePriority contains overflowed urgent/retry items ahead of normal backlog.
	LanePriority LaneID = 0
	// LaneNormal contains standard immediate-horizon (<= now + 5s) backlog items.
	LaneNormal LaneID = 1
)

type BlockType = queue.BlockType

const (
	// BlockTypeFIFODedicated is a dedicated 4 MiB FIFO segment for 1 heavy pointer.
	BlockTypeFIFODedicated BlockType = 0x10
	// BlockTypeFIFOSharedSlab packs up to 62 × 64 KiB sub-segments from medium
	// pointers or small timing-wheel buckets into one shared 4 MiB block.
	BlockTypeFIFOSharedSlab BlockType = 0x11
	// BlockTypeWheelBucket is a dedicated 4 MiB segment for a disk timing-wheel bucket.
	BlockTypeWheelBucket BlockType = 0x12
	// BlockTypeCheckpointMeta stores rotating snapshots of pop offsets, wheel
	// fast-forward remaps, and caller-opaque hot-queue checkpoint state to unpin WAL.
	BlockTypeCheckpointMeta BlockType = 0x13
)

// SnapshotEngineTagODirect is the snapshot format tag returned by
// ODirectFIFOWheelStore.SnapshotEngineTag for catchup compatibility checks.
const SnapshotEngineTagODirect = "coldqueue-odirect/v1"

// Common sentinel errors returned by ColdQueueStore implementations.
var (
	ErrStoreClosed      = errors.New("coldqueue: store closed")
	ErrCorruptData      = errors.New("coldqueue: corrupt on-disk data")
	ErrInvalidArg       = errors.New("coldqueue: invalid argument")
	ErrItemTooLarge     = errors.New("coldqueue: item exceeds maximum record size")
	ErrSnapshotNotFound = errors.New("coldqueue: snapshot handle not found")
	ErrNeedsCatchup     = errors.New("coldqueue: store requires catchup install")
	// ErrCheckpointSuperseded means a checkpoint with a higher seq committed
	// first.  the store discards this one, so it does not describe the disk.
	ErrCheckpointSuperseded = errors.New("coldqueue: checkpoint superseded by a later checkpoint")
	ErrOutOfBlocks          = errors.New("coldqueue: block space exhausted")
	ErrSnapshotTooNew       = errors.New("coldqueue: requested snapshot LSN exceeds persisted state")
)

// EmptyWatermarkMS is returned by ColdWatermarkMS / PopStats.NewWatermarkMS
// when a pointer lane has no remaining cold items.
const EmptyWatermarkMS int64 = math.MaxInt64

// Shared on-disk capacity bounds exported so callers (e.g. pkg/statestore/queue)
// enforce the exact same record-size ceiling as ODirectFIFOWheelStore.
const (
	// MaxColdItemRecordBytes is the maximum encoded size of one ColdItem record
	// (including header and CRC32C) that fits in a dedicated 0x10/0x12 4 MiB block
	// (1022 data pages × 4064 usable payload bytes/page).
	MaxColdItemRecordBytes = 1022 * 4064
	// MaxColdConstraintKeysBytes is the uint16 wire ceiling for ConstraintKeys.
	MaxColdConstraintKeysBytes = queue.MaxConstraintKeysBytes
)

type ColdLocHint = queue.ColdLocHint

// ColdItem stores a queue item with a 128-bit pointer hash, a 16-byte GroupID,
// and opaque byte slices for the item ID, constraint keys, and payload.  the
// ULID timestamp in GroupID lets the store drop whole blocks covered by a time
// range without scanning individual items.
type ColdItem struct {
	ItemIDHash          ItemKey
	GroupID             [16]byte // ULID bytes; top 48 bits encode big-endian unix ms timestamp
	PointerHash         PointerHash
	AtMS                int64
	EnqueueLSN          uint64
	LastMutLSN          uint64 // WAL LSN of latest mutation (Enqueue/Requeue/Unclaim); 0 defaults to EnqueueLSN
	Flags               uint16
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	ItemID              []byte
	ConstraintKeys      []byte
	Payload             []byte
}

// GroupTimestampMS extracts the 48-bit ULID millisecond timestamp from GroupID.
func GroupTimestampMS(groupID [16]byte) int64 {
	return int64(uint64(groupID[0])<<40 |
		uint64(groupID[1])<<32 |
		uint64(groupID[2])<<24 |
		uint64(groupID[3])<<16 |
		uint64(groupID[4])<<8 |
		uint64(groupID[5]))
}

// ItemTombstoneCheck returns true when a physical copy of an item is dead
// (canceled or superseded by a newer mutation with a higher LastMutLSN).
// PopFIFO, AdvanceWheel, TrimDeadHead, TrimDeadWheel, and DefragStepItems skip
// copies where isDead(&item) is true and decrement BlockMeta.LiveItems on both
// consumed/promoted and skipped items.
type ItemTombstoneCheck func(item *ColdItem) (skip bool)

// ColdIndexKey uniquely identifies a physical copy of a cold item for
// tombstone/index cleanup when skipped, trimmed, or dropped during maintenance.
type ColdIndexKey struct {
	ItemIDHash  ItemKey
	GroupID     [16]byte
	PointerHash PointerHash
	EnqueueLSN  uint64
	LastMutLSN  uint64 // effective mutation LSN (max(EnqueueLSN, LastMutLSN))
}

// PopStats summarizes one PopFIFO refill batch.
type PopStats struct {
	ItemsPopped    int
	ItemsSkipped   int
	SkippedKeys    []ColdIndexKey
	BytesRead      int64
	BlocksFreed    int
	NewWatermarkMS int64 // EmptyWatermarkMS when cold lane becomes empty
	ColdEmpty      bool
}

// TrimStats summarizes one TrimDeadHead reclamation batch.
type TrimStats struct {
	ItemsTrimmed   int
	BlocksFreed    int
	TrimmedKeys    []ColdIndexKey
	NewWatermarkMS int64
	ColdEmpty      bool
}

// AdvanceWheelStats summarizes one AdvanceWheelWithStats pass.
type AdvanceWheelStats struct {
	Promoted     int
	Skipped      int
	SkippedByPtr map[PointerHash]int64
	SkippedKeys  []ColdIndexKey
	// BudgetHit is true if cascade or promotion stopped early due to CascadeBudget.
	BudgetHit bool
	// ScheduleKnown is true only when the store inspected remaining wheel
	// buckets after this pass and populated HasNextBucket and
	// NextPromoteDeadlineSec. Callers must fail safe when ScheduleKnown is false.
	ScheduleKnown bool
	// HasNextBucket is true if any wheel bucket (L0/L1/L2/L3) remains in vshard
	// after this pass, and NextPromoteDeadlineSec is the earliest deadlineSec
	// (floorDiv(PromoteDeadlineMS, 1000)) at which a future pass can cascade or
	// promote another bucket.
	HasNextBucket          bool
	NextPromoteDeadlineSec int64
}

// TrimWheelStats summarizes one TrimDeadWheel reclamation pass.
type TrimWheelStats struct {
	ItemsTrimmed int
	BlocksFreed  int
	TrimmedByPtr map[PointerHash]int64
	TrimmedKeys  []ColdIndexKey
}

// DefragOptions configures one DefragStepItems maintenance pass.
type DefragOptions struct {
	// MaxRelocations limits the number of index updates per pass.  zero skips collection.
	MaxRelocations int
	// WheelScrubCooldownMS delays optional wheel scrubs that would copy
	// more than three quarters of the remaining items.  zero disables the delay.
	WheelScrubCooldownMS int64
	NowMS                int64
	MaxDeadLSN           uint64
	MaxScrubBlocks       int
	MinAgeRewriteLSN     uint64
	ScrubBarrierLSN      uint64
	// CanStampScrubBarrier, when non-nil, is queried after evaluating isDead
	// across a candidate block's items and before stamping ScrubBarrierLSN on
	// replacement blocks/slots. Returning false keeps each original segment's
	// scrubBarrierLSN instead of advancing it.
	CanStampScrubBarrier func() bool
}

// Relocation identifies a surviving copy after a segment moves.  a
// shared slot can hold either FIFO or wheel items.
type Relocation struct {
	ColdIndexKey
	VShard      VShardID
	IsWheel     bool
	AtMS        int64
	Destination ColdLocHint
}

// DefragStats summarizes one DefragStepItems maintenance pass.
type DefragStats struct {
	Relocations       []Relocation
	Survivors         int
	AgeRewrites       int
	ScrubRewrites     int
	SparseRewrites    int
	BlocksReclaimed   int
	DroppedFIFOByPtr  map[PointerHash]int64
	DroppedWheelByPtr map[PointerHash]int64
	DroppedKeys       []ColdIndexKey
}

// FIFOPointerSummary summarizes cold FIFO metadata for one pointer across both
// Priority and Normal lanes.
type FIFOPointerSummary struct {
	PointerHash       PointerHash
	UnconsumedCount   int64
	MinAtMS           int64
	LaneNormalMaxAtMS int64
}

// CascadeBudget bounds CPU, I/O, and DRAM work done during one AdvanceWheel call.
type CascadeBudget struct {
	MaxItems          int
	MaxBytes          int64
	PromoteDeadlineMS int64 // optional deadline hint; <= 0 uses nowMS
}

// PopOffsetEntry persists the consumed progress of a live cold FIFO head block
// so recovery does not re-emit already popped items.
type PopOffsetEntry struct {
	VShard      VShardID
	PointerHash PointerHash
	Lane        LaneID
	BlockID     uint32
	BlockEpoch  uint64
	SeqNum      uint64
	SlotIdx     uint16 // used for 0x11 shared-slab sub-segments
	ConsumedIdx uint32 // number of items consumed within the head segment
	ConsumedLSN uint64
}

// WheelFastForwardEntry records a zero-copy whole-block promotion (L3->L2->L1)
// so Page 0 remains strictly write-once while recovery restores the promoted level.
type WheelFastForwardEntry struct {
	BlockID       uint32
	BlockEpoch    uint64
	VShard        VShardID
	WheelLevel    uint8
	BucketTimeSec int64
}

// WheelPopOffset persists the consumed progress of a live disk timing-wheel
// segment (0x12 dedicated bucket or 0x11 shared-slab slot) so recovery does
// not resurrect already promoted or trimmed wheel items.
type WheelPopOffset struct {
	Level         uint8
	BucketTimeSec int64
	BlockID       uint32
	BlockEpoch    uint64
	SlotIdx       uint16
	ConsumedIdx   uint32
}

// RetiredSlotEntry records a mid-chain retired 0x11 shared-slab slot inside a
// still-live shared block so recovery never resurrects canceled/dropped slots
// above a live earlier SeqNum.
type RetiredSlotEntry struct {
	BlockID    uint32
	BlockEpoch uint64
	SlotIdx    uint16
}

// LiveBlockCut records the exact durable boundary of a live data block
// (0x10/0x11/0x12) at the moment a 0x13 checkpoint cut was persisted:
//   - BlockTypeFIFOSharedSlab (0x11): ValidLimit is the number of durable slots
//     (slot indices 0..ValidLimit-1); any slot >= ValidLimit flushed after the
//     checkpoint is pruned on recovery.
//   - BlockTypeFIFODedicated (0x10) and BlockTypeWheelBucket (0x12): ValidLimit
//     is the durable flushed page count (pages 1..ValidLimit); any page >
//     ValidLimit flushed after the checkpoint is truncated on recovery.
//
// Any data block belonging to the vshard whose (BlockID, BlockEpoch) is absent
// from LiveBlockCuts was allocated after the checkpoint and is retired and
// recycled when PruneToCheckpoint runs.
type LiveBlockCut struct {
	BlockID    uint32
	BlockEpoch uint64
	ValidLimit uint16
}

// CheckpointData records the queue state in a rotating QueueCheckpointMeta
// block (0x13), including what the queue has read from cold blocks and which
// parts of each block belong to the checkpoint.  recovery uses this boundary
// to discard later cold writes before replaying the WAL, so an item is not
// restored twice.  Payload is opaque to the cold store and carries queue
// state such as active tombstones, bulk cancel rules, in-progress leases,
// and parked buckets.
type CheckpointData struct {
	CheckpointLSN      uint64
	PersistedCommitLSN uint64
	PopOffsets         []PopOffsetEntry
	WheelFastForwards  []WheelFastForwardEntry
	WheelPopOffsets    []WheelPopOffset
	RetiredSlots       []RetiredSlotEntry
	LiveBlockCuts      []LiveBlockCut
	Payload            []byte
}

// CheckpointWriter writes one checkpoint that CutCheckpoint cut.  the caller
// can unlock its own locks before Write, because the cut has all the state
// that the checkpoint contains.
type CheckpointWriter interface {
	// Write makes the checkpoint durable.  a crash after it returns nil
	// recovers from this checkpoint.  it returns ErrNeedsCatchup and writes
	// nothing if the store was reset after the cut.  call it once.
	Write(ctx context.Context) error
	// Commit makes a written checkpoint the latest one, and frees the previous
	// checkpoint and the blocks retired before the cut.  it writes nothing to
	// disk.  it returns ErrNeedsCatchup and changes nothing if the store was
	// reset after the cut.  call it once, after Write returns nil.
	Commit() error
	// Recycle removes the data of the blocks that Commit freed, so the store
	// can use them again.  the caller can unlock its own locks before Recycle.
	// without it the previous 0x13 chain keeps its disk space until the next
	// restart.
	Recycle()
}

// SnapshotFile describes one pinned block file of a ColdQueueStore catchup
// snapshot.  the queue shard copies each one into the engine.SnapshotFile list
// that the primary sends to a follower.
type SnapshotFile struct {
	Name       string
	Size       int64
	Checksum   uint32
	BlockID    uint32
	BlockType  BlockType
	BlockEpoch uint64
}

// InspectionStats counts point lookups and wheel scans.  BytesRead and
// Restarts also include peeks and position estimates.  a stale hint names
// a block or slot that no longer matches the stored location.
type InspectionStats struct {
	Items                 int64 `json:"items"`
	SingleReads           int64 `json:"single_reads"`
	MissingHints          int64 `json:"missing_hints"`
	BypassedHints         int64 `json:"bypassed_hints"`
	StaleHints            int64 `json:"stale_hints"`
	LiveHintMisses        int64 `json:"live_hint_misses"`
	WheelFallbackItems    int64 `json:"wheel_fallback_items"`
	WheelFallbackSegments int64 `json:"wheel_fallback_segments"`
	Restarts              int64 `json:"restarts"`
	BytesRead             int64 `json:"bytes_read"`
}

// StoreStats reports exact block, staging-slab, and I/O accounting for
// observability and simulation conservation checks (0 leaks at quiescence).
type StoreStats struct {
	Inspection            InspectionStats
	LiveBlocks            int64
	DedicatedBlocks       int64
	SharedSlabBlocks      int64
	WheelBlocks           int64
	CheckpointBlocks      int64
	AllocatedStagingSlabs int64
	PinnedBlocks          int64
	LiveItems             int64
	LiveSlots             int64
	BytesWritten          int64
	BytesRead             int64
	BlocksFreed           int64
	DefragCycles          int64
	FastForwards          int64
}

// ColdQueueStore is the pluggable cold-tail storage contract for the queue
// engine (receiving ONLY > K_hot backlogs and future jobs beyond DRAM L0).
//
// Durability invariant: callers must only spill or checkpoint records with
// LSN <= wal.PersistedCommittedLSN so cold storage never materializes an
// uncommitted or unpersisted-commit record outside the WAL.
type ColdQueueStore interface {
	// Per-Pointer Cold FIFO
	AppendFIFO(vshard VShardID, ptr PointerHash, lane LaneID, parked bool, items []ColdItem) ([]ColdLocHint, error)
	PopFIFO(ctx context.Context, vshard VShardID, ptr PointerHash, lane LaneID,
		maxItems int, maxBytes int64, isCanceled ItemTombstoneCheck, dst *[]ColdItem) (PopStats, error)
	DropPointerFIFO(vshard VShardID, ptr PointerHash, upToLSN uint64) (blocksFreed int, err error)
	// DropBlocksInGroupTSRange drops only segments whose items all have an
	// effective LSN at or below upToLSN.  a job enqueued after the bulk cancel
	// at upToLSN is live, so a drop that ignored the LSN would delete it on
	// the replicas that run the drop and keep it on the others.
	DropBlocksInGroupTSRange(vshard VShardID, ptr PointerHash, startMS, endMS int64, upToLSN uint64) (blocksFreed int, itemsDropped int64, err error)
	SetPointerParked(vshard VShardID, ptr PointerHash, parked bool)
	ColdWatermarkMS(vshard VShardID, ptr PointerHash, lane LaneID) int64

	// Future Jobs (Disk Timing Wheel: L1 1m, L2 1h, L3 1d + L0 overflow)
	PutFuture(vshard VShardID, items []ColdItem) ([]ColdLocHint, error)
	AdvanceWheel(ctx context.Context, vshard VShardID, nowMS int64, budget CascadeBudget,
		isCanceled ItemTombstoneCheck, onDue func(batch []ColdItem, stormMode bool) error) (promoted, skipped int, err error)

	// WAL Checkpointing, Defrag & Recovery
	MinUnflushedLSN(vshard VShardID) uint64
	// MaxPersistedLSN includes durable blocks and checkpoints across all
	// vshards.  WAL truncation cannot undo either write.
	MaxPersistedLSN() uint64
	FlushUpTo(ctx context.Context, vshard VShardID, targetLSN uint64) error
	// CutCheckpoint copies the pop state of vshard into ckpt.  a block retired
	// after the cut stays on disk until the checkpoint after this one.
	CutCheckpoint(vshard VShardID, ckpt CheckpointData) (CheckpointWriter, error)
	LatestCheckpoint(vshard VShardID) (CheckpointData, bool)
	DefragStep(ctx context.Context, nowMS int64, isDead ItemTombstoneCheck) (blocksReclaimed int, err error)
	Recover(ctx context.Context) error

	// Catchup Snapshot (FileSnapshotStore-aligned)
	SnapshotEngineTag() string
	NeedsCatchup() bool
	HasInstallMarker() bool
	HasInstallMarkerErr() (bool, error)
	WriteInstallMarker() error
	PinSnapshotWithHandle(minSnapLSN uint64) (pinID uint64, actualSnapLSN uint64, files []SnapshotFile, unpin func(), err error)
	ReadSnapshotChunkForPin(pinID uint64, name string, off int64, buf []byte) (int, error)
	WipeForInstall() error
	WriteSnapshotChunk(name string, off int64, data []byte) error
	FinalizeSnapshotFile(name string, expectedChecksum uint32) error
	ResetFromSnapshot(ctx context.Context) error
	AbortSnapshotInstall() error

	// Accounting & Lifecycle
	// HasPendingBlockWork reports in O(1) (without scanning all blocks or
	// staging slabs) whether the store has any non-checkpoint live or
	// pending-recycle blocks, staging slabs, dedicated buffers, pins, or
	// retired metadata that require periodic maintenance.
	HasPendingBlockWork() bool
	Stats() StoreStats
	Close() error
}

// InstallPhasedColdStore lets a queue shard reload snapshot files before
// writing the matching WAL reset to disk.  the shard calls
// CompleteSnapshotInstall to remove install.inprogress after the
// reset is durable.  if the process crashes earlier, the marker forces
// catchup on restart so the shard does not open the new snapshot files with
// the old WAL state.
type InstallPhasedColdStore interface {
	ReloadSnapshotFiles(ctx context.Context) error
	CompleteSnapshotInstall() error
}

// CheckpointCutPruner is an optional extension interface implemented by
// ODirectFIFOWheelStore that trims any post-checkpoint cold writes (blocks,
// 0x11 shared slots, and trailing 0x10/0x12 pages flushed after the winning
// 0x13 checkpoint, or all data blocks for vshard when no checkpoint exists yet)
// so cold storage matches the exact checkpoint cut restored by the caller.
type CheckpointCutPruner interface {
	PruneToCheckpoint(ctx context.Context, vshard VShardID) error
}

// TwoPhaseSnapshotStore is an optional extension interface implemented by
// ODirectFIFOWheelStore that splits snapshot pinning into a fast locked phase
// (BeginPinSnapshot, which seals/pins immutable blocks without reading or
// checksumming block files) and an off-lock phase (FinishPinSnapshot, which
// stats and CRC32C-checksums the pinned blocks after the caller releases
// coldGateMu and reclaim locks).
type TwoPhaseSnapshotStore interface {
	BeginPinSnapshot(minSnapLSN uint64) (pinID uint64, actualSnapLSN uint64, err error)
	FinishPinSnapshot(pinID uint64) (files []SnapshotFile, unpin func(), err error)
	AbortPendingPin(pinID uint64)
}

// ColdInspectionStore is an optional extension interface implemented by
// ODirectFIFOWheelStore for O(1) cold payload lookup and non-destructive peek.
type ColdInspectionStore interface {
	// ReadItemAt looks up a specific item (by itemIDHash + enqueueLSN) in cold
	// storage using its ColdLocHint (and falling back to the pointer's open RAM
	// staging slab, dedicated RAM buffer, or live segments when hint is unset or
	// RAM-staged). Returns (item, true, nil) if found, (zero, false, nil) if not
	// found or retired. Never advances read cursors or mutates block state.
	// mutLSN is the effective LSN of the current copy and atMS is its due
	// time.  with mutLSN set, older copies do not match and the search stops at
	// the first match.  with atMS set, the wheel search reads one bucket per
	// level.  0 means unknown for both.
	ReadItemAt(ctx context.Context, vshard VShardID, ptr PointerHash, itemIDHash ItemKey, enqueueLSN uint64,
		mutLSN uint64, atMS int64, hint ColdLocHint) (ColdItem, bool, error)

	// PeekFIFO non-destructively reads up to maxItems live (non-canceled) items
	// for (vshard, ptr, lane) whose AtMS falls within [fromMS, untilMS] (0 means
	// unbounded on either end) without advancing read cursors or mutating block
	// state. For LanePriority, returned items are ordered by (AtMS, ItemIDHash).
	// items that isCanceled rejects do not count toward maxItems.
	PeekFIFO(ctx context.Context, vshard VShardID, ptr PointerHash, lane LaneID,
		fromMS, untilMS int64, maxItems int, isCanceled func(item ColdItem) bool) ([]ColdItem, error)

	// EstimatePositionFIFO returns the number of unconsumed, non-canceled items
	// strictly ahead of (itemIDHash, enqueueLSN) in (vshard, ptr)'s cold FIFO
	// queues (LanePriority followed by LaneNormal).
	//
	// It sums live item counts of preceding segments in O(segments) from RAM
	// metadata (zero disk I/O for preceding segments) and reads only the target
	// segment (outside s.mu, with ReadPins + activeOffLockIO taken) to determine
	// the exact offset within that segment.
	EstimatePositionFIFO(
		ctx context.Context,
		vshard VShardID,
		ptr PointerHash,
		itemIDHash ItemKey,
		enqueueLSN uint64,
		hint ColdLocHint,
		isCanceled func(item ColdItem) bool,
	) (ahead int64, exact bool, found bool, err error)
}

// ReadItemReq describes one point lookup inside ColdBatchReadStore.ReadItemsBatch.
type ReadItemReq struct {
	Ptr        PointerHash
	ItemIDHash ItemKey
	EnqueueLSN uint64
	MutLSN     uint64
	AtMS       int64
	Hint       ColdLocHint
}

// ReadItemResult is the per-request result returned by ColdBatchReadStore.ReadItemsBatch.
type ReadItemResult struct {
	Item  ColdItem
	Found bool
}

// ColdBatchReadStore is an optional extension interface implemented by
// ODirectFIFOWheelStore that coalesces multiple cold item lookups targeting
// the same physical block/slot or FIFO pointer into minimal O_DIRECT reads.
type ColdBatchReadStore interface {
	ReadItemsBatch(ctx context.Context, vshard VShardID, reqs []ReadItemReq) ([]ReadItemResult, error)
}

// ColdWheelInspectionStore is an optional extension interface implemented by
// ODirectFIFOWheelStore for non-destructive timing-wheel inspection.
type ColdWheelInspectionStore interface {
	// PeekWheel non-destructively reads up to maxItems live (non-canceled) items
	// for (vshard, ptr) stored in disk timing-wheel buckets (L0/L1/L2/L3) whose
	// AtMS falls within [fromMS, untilMS] (0 means unbounded on either end),
	// ordered by (AtMS, ItemIDHash), without advancing read cursors.
	PeekWheel(ctx context.Context, vshard VShardID, ptr PointerHash,
		fromMS, untilMS int64, maxItems int, isCanceled func(item ColdItem) bool) ([]ColdItem, error)
}

// ColdMaintenanceStore is an optional extension interface implemented by
// ODirectFIFOWheelStore providing follower/maintenance reclamation, enhanced
// wheel/defrag accounting, recovery metadata queries, and timing-wheel peeking.
type ColdMaintenanceStore interface {
	ColdWheelInspectionStore
	TrimDeadHead(ctx context.Context, vshard VShardID, ptr PointerHash, lane LaneID,
		maxItems int, isDead ItemTombstoneCheck) (TrimStats, error)
	AdvanceWheelWithStats(ctx context.Context, vshard VShardID, nowMS int64, budget CascadeBudget,
		isCanceled ItemTombstoneCheck, onDue func(batch []ColdItem, stormMode bool) error) (AdvanceWheelStats, error)
	TrimDeadWheel(ctx context.Context, vshard VShardID, maxBucketTimeSec int64, budget CascadeBudget,
		isDead ItemTombstoneCheck) (TrimWheelStats, error)
	DefragStepItems(ctx context.Context, opts DefragOptions, isDead ItemTombstoneCheck) (DefragStats, error)
	MinLiveSegmentLSN(vshard VShardID) uint64
	FIFOPointerSummaries(vshard VShardID) []FIFOPointerSummary
}
