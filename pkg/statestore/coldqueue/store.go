// Package coldqueue defines the pluggable ColdQueueStore contract and the
// no-LSM 4 MiB O_DIRECT FIFO-segment + disk-backed hierarchical timing wheel
// implementation (ODirectFIFOWheelStore).
//
// ColdQueueStore is 100% domain-agnostic: it operates on opaque item payloads,
// opaque constraint-key blobs, opaque 16-byte GroupIDs (ULID timestamps used
// for O(1) time-range block drops), and 64-bit pointer hashes. All disk I/O
// flows through pkg/statestore/sys.FileStore and pkg/statestore/cold.IOPool so
// deterministic SimFS power-loss, torn-page, and EIO tests run with zero
// extra goroutines.
package coldqueue

import (
	"context"
	"errors"
	"math"
)

// VShardID identifies a logical virtual shard (0..4095) inside a cold store.
type VShardID uint16

// PointerHash is the 64-bit hash identifying one logical queue pointer/bucket.
type PointerHash uint64

// LaneID selects the FIFO priority lane for a pointer's cold backlog.
type LaneID uint8

const (
	// LanePriority holds overflowed urgent/retry items ahead of normal backlog.
	LanePriority LaneID = 0
	// LaneNormal holds standard immediate-horizon (<= now + 5s) backlog items.
	LaneNormal LaneID = 1
)

// BlockType identifies the 4 MiB block format written to Page 0 (write-once).
type BlockType uint8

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
	ErrOutOfBlocks      = errors.New("coldqueue: block space exhausted")
	ErrSnapshotTooNew   = errors.New("coldqueue: requested snapshot LSN exceeds persisted state")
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
	MaxColdConstraintKeysBytes = math.MaxUint16
)

// ColdLocHint records the physical block location and epoch of a spilled
// ColdItem so the hot queue's GroupJobTracker can decrement
// BlockTable[BlockID].liveItems in O(1) on individual cancels without ever
// touching a recycled block belonging to another pointer.
type ColdLocHint struct {
	BlockID    uint32
	BlockEpoch uint64
	SlotOrPage uint16
	BlockType  BlockType
	Valid      bool
}

// ColdItem is a single queue item stored in ColdQueueStore.
// All byte slices are opaque to ColdQueueStore.
type ColdItem struct {
	ItemIDHash          uint64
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

// TombstoneCheck returns true when the given cold item has been lazily canceled
// and must be discarded during PopFIFO or AdvanceWheel without decrementing
// BacklogSize a second time.
type TombstoneCheck func(groupID [16]byte, itemIDHash uint64, enqueueLSN uint64) (canceled bool)

// PopStats summarizes one PopFIFO refill batch.
type PopStats struct {
	ItemsPopped    int
	ItemsSkipped   int
	BytesRead      int64
	BlocksFreed    int
	NewWatermarkMS int64 // EmptyWatermarkMS when cold lane becomes empty
	ColdEmpty      bool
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

// RetiredSlotEntry records a mid-chain retired 0x11 shared-slab slot inside a
// still-live shared block so recovery never resurrects canceled/dropped slots
// above a live earlier SeqNum.
type RetiredSlotEntry struct {
	BlockID    uint32
	BlockEpoch uint64
	SlotIdx    uint16
}

// CheckpointData is stored durably inside a rotating 0x13 QueueCheckpointMeta
// block. Payload is opaque caller-owned bytes (e.g. active tombstones,
// BulkCancelRules, InProg leases, parked buckets).
type CheckpointData struct {
	CheckpointLSN      uint64
	PersistedCommitLSN uint64
	PopOffsets         []PopOffsetEntry
	WheelFastForwards  []WheelFastForwardEntry
	RetiredSlots       []RetiredSlotEntry
	Payload            []byte
}

// SnapshotFile describes one pinned file belonging to a ColdQueueStore catchup
// snapshot, aligned 1:1 with cluster.PinnedSnapshotStore.
type SnapshotFile struct {
	Name       string
	Size       int64
	BlockID    uint32
	BlockType  BlockType
	BlockEpoch uint64
}

// StoreStats reports exact block, staging-slab, and I/O accounting for
// observability and simulation conservation checks (0 leaks at quiescence).
type StoreStats struct {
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
		maxItems int, maxBytes int64, isCanceled TombstoneCheck, dst *[]ColdItem) (PopStats, error)
	DropPointerFIFO(vshard VShardID, ptr PointerHash, upToLSN uint64) (blocksFreed int, err error)
	DropBlocksInGroupTSRange(vshard VShardID, ptr PointerHash, startMS, endMS int64) (blocksFreed int, itemsDropped int64, err error)
	DecrementBlockLiveItems(blockID uint32, expectedEpoch uint64, count int32) (freed bool)
	SetPointerParked(vshard VShardID, ptr PointerHash, parked bool)
	ColdWatermarkMS(vshard VShardID, ptr PointerHash, lane LaneID) int64

	// Future Jobs (Disk Timing Wheel: L1 1m, L2 1h, L3 1d + L0 overflow)
	PutFuture(vshard VShardID, items []ColdItem) ([]ColdLocHint, error)
	AdvanceWheel(ctx context.Context, vshard VShardID, nowMS int64, budget CascadeBudget,
		isCanceled TombstoneCheck, onDue func(batch []ColdItem, stormMode bool) error) (promoted, skipped int, err error)

	// WAL Checkpointing, Defrag & Recovery
	MinUnflushedLSN(vshard VShardID) uint64
	MaxPersistedLSN() uint64
	FlushUpTo(ctx context.Context, vshard VShardID, targetLSN uint64) error
	WriteCheckpoint(ctx context.Context, vshard VShardID, ckpt CheckpointData) error
	LatestCheckpoint(vshard VShardID) (CheckpointData, bool)
	DefragStep(ctx context.Context, nowMS int64, isCanceled TombstoneCheck) (blocksReclaimed int, err error)
	Recover(ctx context.Context) error

	// Catchup Snapshot (PinnedSnapshotStore-aligned)
	SnapshotEngineTag() string
	NeedsCatchup() bool
	HasInstallMarker() bool
	WriteInstallMarker() error
	PinSnapshotWithHandle(minSnapLSN uint64) (pinID uint64, actualSnapLSN uint64, files []SnapshotFile, unpin func(), err error)
	ReadSnapshotChunkForPin(pinID uint64, name string, off int64, buf []byte) (int, error)
	WipeForInstall() error
	WriteSnapshotChunk(name string, off int64, data []byte) error
	FinalizeSnapshotFile(name string) error
	ResetFromSnapshot(ctx context.Context) error
	AbortSnapshotInstall() error

	// Accounting & Lifecycle
	Stats() StoreStats
	Close() error
}

// InstallPhasedColdStore is an optional extension interface implemented by
// ODirectFIFOWheelStore that splits ResetFromSnapshot into two phases so a
// caller (such as queue.Shard) can durably commit WAL reset metadata before
// removing the coldqueue.install.inprogress crash-safety marker.
type InstallPhasedColdStore interface {
	ReloadSnapshotFiles(ctx context.Context) error
	CompleteSnapshotInstall() error
}
