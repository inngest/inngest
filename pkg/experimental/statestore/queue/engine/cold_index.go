package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// Common sentinel errors returned by ColdIndex implementations.
var (
	ErrColdIndexClosed           = errors.New("statestore/queue: cold index closed")
	ErrColdIndexDraining         = errors.New("statestore/queue: cold index draining for lifecycle transition")
	ErrColdIndexCorrupt          = errors.New("statestore/queue: corrupt cold index record")
	ErrColdIndexInvalidArg       = errors.New("statestore/queue: invalid cold index argument")
	ErrColdIndexInstallNotActive = errors.New("statestore/queue: cold index snapshot install is not active")
)

// EpochRange represents an inclusive range [From, To] of aborted spill epochs.
// Entries written during an aborted epoch (for example, spilled before a crash
// without being committed into a 0x13 checkpoint) are invisible to reads and
// reclaimed lazily on subsequent deletes or compactions.
type EpochRange struct {
	From uint64
	To   uint64
}

// IsEpochAborted reports whether epoch falls within any inclusive range in aborted.
func IsEpochAborted(epoch uint64, aborted []EpochRange) bool {
	for _, r := range aborted {
		if epoch >= r.From && epoch <= r.To {
			return true
		}
	}
	return false
}

// IsValidColdIdxEpoch reports whether epoch is visible under the explicit
// upper bound maxValid and aborted epoch ranges.
//
// Callers always pass an explicit maxValid (e.g., currentSpillEpoch at runtime
// or committedEpoch on recovery): maxValid == 0 means no valid epochs exist yet.
func IsValidColdIdxEpoch(epoch, maxValid uint64, aborted []EpochRange) bool {
	return epoch > 0 && epoch <= maxValid && !IsEpochAborted(epoch, aborted)
}

// ColdIndexEntry describes one spilled queue item indexed in ColdIndex.
//
// GetItem returns the full entry including ItemID. ItemsByGroup scans the
// compact group index and leaves ItemID nil.
type ColdIndexEntry struct {
	ItemIDHash  queue.ItemKey
	GroupID     [16]byte
	PointerHash coldqueue.PointerHash
	AtMS        int64
	EnqueueLSN  uint64
	MutLSN      uint64
	ColdLoc     coldqueue.ColdLocHint
	IsWheel     bool
	IsShallow   bool
	SpillEpoch  uint64
	ItemID      []byte
	deleted     bool // MVCC-epoch delete marker (coldIdxFlagDeleted); never returned to callers
}

// ColdIndexDeleteKey identifies the item and group index records to purge for
// an item when deleting entries up to a maximum spill epoch. When MaxMutLSN > 0,
// only records whose MutLSN <= MaxMutLSN are deleted so a deferred stale-copy
// delete never clobbers a newer mutated copy re-spilled in the same or earlier
// epoch.
type ColdIndexDeleteKey struct {
	ItemIDHash queue.ItemKey
	GroupID    [16]byte
	MaxMutLSN  uint64
}

// ColdIndexSnapshotFile describes one file exported by ColdIndex as part of a
// 2-family catchup snapshot (SnapshotFamilyAux).
type ColdIndexSnapshotFile struct {
	Name string
	Size int64
}

// ColdIndexScrubCursor tracks resumable scan progress across bounded ScrubStep
// calls over all ColdIndex key prefixes ('i', 'g', 'h', 'p', 'q', 's', 'r', 'b').
type ColdIndexScrubCursor struct {
	Phase   uint8  // coldIdxScrubPhaseItem..coldIdxScrubPhaseDone
	NextKey []byte // inclusive seek key for next logical key group
}

const (
	coldIdxScrubPhaseItem       uint8 = 0
	coldIdxScrubPhaseGroup      uint8 = 1
	coldIdxScrubPhaseHash       uint8 = 2
	coldIdxScrubPhasePtr        uint8 = 3
	coldIdxScrubPhaseQueue      uint8 = 4
	coldIdxScrubPhaseReadyPtr   uint8 = 5
	coldIdxScrubPhaseReadyScope uint8 = 6
	coldIdxScrubPhaseCutBinding uint8 = 7
	coldIdxScrubPhaseDone       uint8 = 8
)

// ColdStorageTier identifies where a cold pointer's FIFO backlog resides.
type ColdStorageTier uint8

const (
	// ColdStorageTierNone indicates the pointer has no cold FIFO items (e.g. cold timing wheel only).
	ColdStorageTierNone ColdStorageTier = 0
	// ColdStorageTierPebble indicates shallow cold FIFO items live in ColdIndex ('q').
	ColdStorageTierPebble ColdStorageTier = 1
	// ColdStorageTierODirect indicates deep cold FIFO items live in ODirectFIFOWheelStore.
	ColdStorageTierODirect ColdStorageTier = 2
)

// ColdPointerKeyRef uniquely identifies one cold pointer metadata record ('p').
type ColdPointerKeyRef struct {
	ScopeL4     [16]byte
	PointerHash coldqueue.PointerHash
}

// ColdPointerKeyRefOf derives a canonical ColdPointerKeyRef from ptr.
func ColdPointerKeyRefOf(ptr queue.PointerKey) ColdPointerKeyRef {
	return ColdPointerKeyRef{
		ScopeL4:     ptr.Scope.L4,
		PointerHash: ptr.PointerHash(),
	}
}

// ColdPointerMeta stores MVCC-versioned cold metadata for one evicted or
// cold-backed pointer ('p' + 'h').
type ColdPointerMeta struct {
	Pointer           queue.PointerKey
	PointerHash       coldqueue.PointerHash // optional on write (derived from Pointer if zero; validated if non-zero)
	ColdCount         int64
	ColdWheelCount    int64
	ColdFloorMS       int64
	ColdTailMaxAtMS   int64
	ColdWheelMinAtMS  int64
	Parked            bool
	WakeAtMS          int64
	LastUnparkedAtMS  int64
	Sequential        bool
	StorageTier        ColdStorageTier
	ShallowFIFOBytes   int64 // logically live item bytes stored in 'q'
	NormPoppedMaxAtMS  int64
	ShallowTombSafeLSN uint64
	SpillEpoch         uint64
	deleted            bool
}

// ColdReadyPtrKey identifies one MVCC per-scope ready pointer slot ('s').
type ColdReadyPtrKey struct {
	ScopeL4     [16]byte
	MinAtMS     int64
	PointerHash coldqueue.PointerHash
}

// ColdReadyPtrEntry stores one live per-scope ready pointer record ('s').
type ColdReadyPtrEntry struct {
	ScopeL4     [16]byte
	MinAtMS     int64
	PointerHash coldqueue.PointerHash
	ColdCount   int64
	SpillEpoch  uint64
}

// ColdReadyScopeKey identifies one MVCC per-L4 ready scope head slot ('r').
type ColdReadyScopeKey struct {
	MinAtMS int64
	ScopeL4 [16]byte
}

// ColdReadyScopeEntry stores one live per-L4 earliest-due ready scope record ('r').
type ColdReadyScopeEntry struct {
	Scope      queue.ScopePath
	MinAtMS    int64
	SpillEpoch uint64
}

// ColdReadyPtrListOptions configures paginated ScanReadyPointersByScope scans
// over 's' in ascending (MinAtMS, PointerHash) order for one ScopeL4.
type ColdReadyPtrListOptions struct {
	ScopeL4          [16]byte
	HasCursor        bool
	AfterMinAtMS     int64
	AfterPointerHash coldqueue.PointerHash
	HasEpochCursor   bool
	BeforeEpoch      uint64
	Limit            int
	MaxPhysicalKeys  int
}

// ColdReadyPtrListResult holds the output and budget state of one
// ScanReadyPointersByScope call.
type ColdReadyPtrListResult struct {
	Entries              []ColdReadyPtrEntry
	HasMore              bool
	HasNextCursor        bool
	NextAfterMinAtMS     int64
	NextAfterPointerHash coldqueue.PointerHash
	HasNextEpochCursor   bool
	NextBeforeEpoch      uint64
	HitPhysicalBudget    bool
	PhysicalKeysExamined int
}

// ColdReadyScanStage identifies which intra-slot MVCC lookup stage a bounded
// ScanReadyCandidates cursor resumes from after hitting MaxPhysicalKeys.
type ColdReadyScanStage uint8

const (
	ColdReadyScanStageNone       ColdReadyScanStage = iota
	ColdReadyScanStageReadyScope                    // resume inside unresolved 'r' slot at ep < BeforeEpoch
	ColdReadyScanStageReadyPtr                      // resume inside unresolved 's' slot at ep < BeforeEpoch
	ColdReadyScanStagePtrHash                       // resume inside unresolved 'h' lookup for live 's' slot at ep < BeforeEpoch (0 = start from maxValidEpoch)
)

// ColdReadyScanOptions configures a single-view ready candidate scan across
// 'r' (per-L4 earliest due), 's' (per-scope ready pointers), and 'h'
// (pointer hash -> PointerKey).
type ColdReadyScanOptions struct {
	HasCutoffMS         bool
	CutoffMS            int64
	HasCursor           bool
	AfterMinAtMS        int64
	AfterScopeL4        [16]byte
	HasPtrCursor        bool
	AfterPtrMinAtMS     int64
	AfterPointerHash    coldqueue.PointerHash
	ResumeStage         ColdReadyScanStage
	BeforeEpoch         uint64
	ResumeColdCount     int64
	ResumeSpillEpoch    uint64
	MaxScopes           int
	MaxPointersPerScope int
	MaxTotalPointers    int
	MaxPhysicalKeys     int
	SkipScope           func(scope queue.ScopePath) bool
}

// ColdReadyCandidate describes one live ready cold pointer returned by
// ScanReadyCandidates.
type ColdReadyCandidate struct {
	Pointer     queue.PointerKey
	PointerHash coldqueue.PointerHash
	MinAtMS     int64
	ColdCount   int64
	SpillEpoch  uint64
}

// ColdReadyScanResult holds the output, cursor, wake hint, and budget state of
// one ScanReadyCandidates call.
type ColdReadyScanResult struct {
	Candidates           []ColdReadyCandidate
	HasNextCursor        bool
	NextAfterMinAtMS     int64
	NextAfterScopeL4     [16]byte
	HasNextPtrCursor     bool
	NextAfterPtrMinAtMS  int64
	NextAfterPointerHash coldqueue.PointerHash
	NextResumeStage      ColdReadyScanStage
	NextBeforeEpoch      uint64
	NextResumeColdCount  int64
	NextResumeSpillEpoch uint64
	Exhausted            bool
	HitPhysicalBudget    bool
	PhysicalKeysExamined int
	HasNextWakeAtMS      bool
	NextWakeAtMS         int64
}

// ShallowFIFOKey identifies one MVCC shallow cold FIFO slot ('q').
// When used in retirement markers or physical deletes, MaxMutLSN == 0 means
// delete-all; MaxMutLSN > 0 masks/deletes copies with effectiveMutLSN <= MaxMutLSN.
type ShallowFIFOKey struct {
	PointerHash coldqueue.PointerHash
	Lane        coldqueue.LaneID
	AtMS        int64
	ItemIDHash  queue.ItemKey
	MaxMutLSN   uint64
}

// ShallowFIFOItem stores one shallow cold FIFO ColdItem in 'q'.
type ShallowFIFOItem struct {
	Lane       coldqueue.LaneID
	Item       coldqueue.ColdItem
	SpillEpoch uint64
	deleted    bool
}

// ColdPointerListOptions configures paginated ListPointerMetaByScope scans.
type ColdPointerListOptions struct {
	ScopeL4     [16]byte
	HasCursor   bool
	CursorAfter coldqueue.PointerHash
	Limit       int
	// Optional ancestor filter (L1..L3) applied against resolved PointerKey.
	// When ScopeLevel is 0, only ScopeL4 is matched.
	ScopeFilter queue.ScopePath
	ScopeLevel  uint8
}

// ColdPointerListAllOptions configures paginated cross-L4 scans over 'p'
// ordered by (ScopeL4 ASC, PointerHash ASC).
type ColdPointerListAllOptions struct {
	HasCursor              bool
	CursorAfterScopeL4     [16]byte
	CursorAfterPointerHash coldqueue.PointerHash
	Limit                  int
	// Optional scope filter (L1..L4) applied against resolved PointerKey.
	// When ScopeLevel is 0, all live pointers across the shard are returned.
	ScopeFilter queue.ScopePath
	ScopeLevel  uint8
}

// ColdIndexScrubPtrInfo conveys pointer identity and checkpoint-cut liveness
// resolved from the scrub step's own read view at (maxEpoch, aborted) without
// re-entering ColdIndex locks.
type ColdIndexScrubPtrInfo struct {
	Pointer        queue.PointerKey
	HasPointerKey  bool
	HasLivePtrMeta bool // live 'p' record at (maxEpoch, aborted) with ColdCount > 0
	IsShallowQueue bool // true when ScrubStep is evaluating a 'q' shallow FIFO primary record
}

// ShallowFIFOScanOptions configures ordered ScanShallowFIFO reads over 'q'.
// Items are returned in strict (AtMS ASC, ItemIDHash ASC) order for one
// (PointerHash, Lane). Time bounds are inclusive [FromMS, UntilMS].
type ShallowFIFOScanOptions struct {
	PointerHash coldqueue.PointerHash
	Lane        coldqueue.LaneID
	HasFromMS   bool
	FromMS      int64
	HasUntilMS  bool
	UntilMS     int64
	Limit       int
}

// ColdSpillBatch groups live writes and retirement markers across all ColdIndex
// key families ('i', 'g', 'h', 'p', 'q', 's', 'r') so spills, evictions,
// ready-head updates, and shallow-FIFO moves commit in a single atomic batch at
// spillEpoch.
type ColdSpillBatch struct {
	Items                []ColdIndexEntry
	PtrMetas             []ColdPointerMeta
	ShallowItems         []ShallowFIFOItem
	ReadyPtrs            []ColdReadyPtrEntry
	ReadyScopes          []ColdReadyScopeEntry
	RetireItemKeys       []ColdIndexDeleteKey
	RetirePtrRefs        []ColdPointerKeyRef
	RetirePtrHash        bool // when true, RetirePtrRefs also writes 'h' delete markers
	RetireShallowKeys    []ShallowFIFOKey
	RetireReadyPtrKeys   []ColdReadyPtrKey
	RetireReadyScopeKeys []ColdReadyScopeKey
}

// ColdIndexScrubStats reports work performed by one bounded ScrubStep call.
type ColdIndexScrubStats struct {
	Scanned int
	Deleted int
	Done    bool
}

// ColdCheckpointCutBinding binds a durable 0x13 checkpoint cut to the exact
// ColdIndex state flushed for that cut so slim/shallow restores verify Aux
// compatibility beyond an epoch high-water mark.
type ColdCheckpointCutBinding struct {
	CutEpoch                uint64
	CheckpointLSN           uint64
	EvictedPtrCount         int64
	EvictedItemCount        int64
	EvictedWheelCount       int64
	ShallowFIFOPtrCount     int64
	ShallowFIFOItemCount    int64
	CutID                   [16]byte
	EvictedReadyPtrCount    int64
	EvictedShallowPtrCount  int64
	EvictedShallowItemCount int64
}

// ColdIndex is a durable secondary index for cold-spilled queue items, keyed
// append-only by (ItemIDHash, ^SpillEpoch) and (GroupID, ItemIDHash, ^SpillEpoch)
// so re-spills in newer epochs never overwrite committed older epochs and crash
// recovery rolls back uncommitted epochs solely via (maxValidEpoch, aborted).
type ColdIndex interface {
	// PutBatch writes item ('i') and group ('g') records tagged with spillEpoch
	// and updates MaxWrittenEpoch in one atomic un-synced batch.
	// spillEpoch must be > 0.
	PutBatch(spillEpoch uint64, entries []ColdIndexEntry) error

	// MarkDeleted writes MVCC-epoch delete markers tagged with retireEpoch for
	// each key in keys and updates MaxWrittenEpoch. Markers flush durably with
	// the next Flush BEFORE WriteCheckpoint(0x13) so crashes after checkpoint
	// never resurrect retired entries, while crashes before checkpoint ignore
	// retireEpoch via abortedEpochs. retireEpoch must be > 0.
	MarkDeleted(retireEpoch uint64, keys []ColdIndexDeleteKey) error

	// DeleteKeys removes 'i' and 'g' records for each key whose
	// spillEpoch <= maxSpillEpoch so deferred deletes never touch entries
	// written in newer epochs.
	DeleteKeys(maxSpillEpoch uint64, keys []ColdIndexDeleteKey) error

	// ScrubStep performs one bounded, cursor-resumable scrub pass over 'i' and
	// 'g' records with SpillEpoch <= maxEpoch, deleting aborted-epoch entries,
	// dead live entries (masked by committed delete markers or where isDead
	// returns true), and committed delete markers in the same atomic batch as
	// the older versions they mask.
	ScrubStep(
		ctx context.Context,
		cursor *ColdIndexScrubCursor,
		maxKeys int,
		maxEpoch uint64,
		aborted []EpochRange,
		isDead func(ColdIndexEntry) bool,
	) (ColdIndexScrubStats, error)

	// ScrubStepWithPtrMeta behaves like ScrubStep but resolves pointer identity
	// ('h') and pointer metadata liveness ('p') at (maxEpoch, aborted) from the
	// scrub step's own read view before invoking isDead, avoiding re-entrant
	// ColdIndex calls (which would deadlock MemColdIndex or hit draining errors).
	ScrubStepWithPtrMeta(
		ctx context.Context,
		cursor *ColdIndexScrubCursor,
		maxKeys int,
		maxEpoch uint64,
		aborted []EpochRange,
		isDead func(ColdIndexEntry, ColdIndexScrubPtrInfo) bool,
	) (ColdIndexScrubStats, error)

	// GetItem returns the newest valid entry for itemKey with
	// IsValidColdIdxEpoch(entry.SpillEpoch, maxValidEpoch, aborted).
	// Callers always pass an explicit maxValidEpoch (0 means no valid epochs).
	GetItem(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error)

	// ItemsByGroup returns the newest valid entry per ItemIDHash in groupID,
	// deduplicated by ItemIDHash and ordered by ItemIDHash ascending.
	// Compact group records omit ItemID (returned entries have ItemID == nil).
	// Callers always pass an explicit maxValidEpoch (0 means no valid epochs).
	ItemsByGroup(groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([]ColdIndexEntry, error)

	// Flush persists all buffered writes to durable storage, respecting ctx
	// cancellation and surfacing background storage errors.
	Flush(ctx context.Context) error

	// MaxWrittenEpoch returns the highest spillEpoch passed to PutBatch and
	// observed by this index (persisted across reopens).
	MaxWrittenEpoch() uint64

	// RecordCommittedEpoch records the latest checkpoint-committed spill epoch
	// in index metadata (made durable by the subsequent Flush).
	RecordCommittedEpoch(committedEpoch uint64) error

	// CommittedEpoch returns the latest checkpoint-committed spill epoch
	// recorded via RecordCommittedEpoch (persisted across reopens/snapshots).
	CommittedEpoch() uint64

	// RecordCheckpointCut durably binds a 0x13 checkpoint cut (CutEpoch,
	// CheckpointLSN, and evicted pointer/item/wheel counts) in index storage
	// and advances CommittedEpoch to at least binding.CutEpoch (made durable
	// by the subsequent Flush).
	RecordCheckpointCut(binding ColdCheckpointCutBinding) error

	// GetCheckpointCut returns the durable cut binding recorded for cutEpoch,
	// or (_, false, nil) if none exists.
	GetCheckpointCut(cutEpoch uint64) (ColdCheckpointCutBinding, bool, error)

	// BackgroundError returns the most recent asynchronous storage error (e.g.
	// Pebble flush/compaction error), or nil if none is active.
	BackgroundError() error

	// PutPointerMeta writes 'h' (PointerHash -> PointerKey) and 'p'
	// ((ScopeL4, PointerHash) -> ColdPointerMeta) records under spillEpoch in
	// one atomic un-synced batch and updates MaxWrittenEpoch.
	PutPointerMeta(spillEpoch uint64, metas []ColdPointerMeta) error

	// MarkPointerMetaDeleted writes MVCC delete markers at retireEpoch for 'p'
	// (and 'h' when includeHash is true) and advances MaxWrittenEpoch.
	// Rejects colliding with an existing live record at the same epoch.
	MarkPointerMetaDeleted(retireEpoch uint64, refs []ColdPointerKeyRef, includeHash bool) error

	// DeletePointerMetaKeys physically removes 'p' (and 'h' when includeHash is
	// true) records with spillEpoch <= maxSpillEpoch without modifying
	// MaxWrittenEpoch.
	DeletePointerMetaKeys(maxSpillEpoch uint64, refs []ColdPointerKeyRef, includeHash bool) error

	// GetPointerKey resolves ptrHash -> PointerKey under (maxValidEpoch, aborted).
	GetPointerKey(ptrHash coldqueue.PointerHash, maxValidEpoch uint64, aborted []EpochRange) (queue.PointerKey, bool, error)

	// GetPointerMeta resolves 'p' and 'h' from a single consistent read view
	// under (maxValidEpoch, aborted). Returns ErrColdIndexCorrupt if a live 'p'
	// record has a missing or mismatched 'h' record.
	GetPointerMeta(scopeL4 [16]byte, ptrHash coldqueue.PointerHash, maxValidEpoch uint64, aborted []EpochRange) (ColdPointerMeta, bool, error)

	// ListPointerMetaByScope returns up to opts.Limit live ColdPointerMeta
	// records under opts.ScopeL4 ordered by PointerHash ascending, resolving
	// each record's canonical PointerKey from 'h' in the same read view.
	// Returns (metas, hasMore, err). opts.Limit <= 0 returns ErrColdIndexInvalidArg.
	ListPointerMetaByScope(opts ColdPointerListOptions, maxValidEpoch uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error)

	// ListPointerMetaAll returns up to opts.Limit live ColdPointerMeta records
	// across all ScopeL4 values in canonical (ScopeL4 ASC, PointerHash ASC)
	// order, resolving each PointerKey from 'h' in the same read view and
	// applying optional L1..L4 scope filtering.
	ListPointerMetaAll(opts ColdPointerListAllOptions, maxValidEpoch uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error)

	// PutShallowFIFO writes shallow cold FIFO items into 'q' under spillEpoch
	// and updates MaxWrittenEpoch.
	PutShallowFIFO(spillEpoch uint64, items []ShallowFIFOItem) error

	// MarkShallowFIFODeleted writes MVCC delete markers at retireEpoch for 'q'
	// slots and updates MaxWrittenEpoch. Rejects colliding with an existing
	// live record at the same epoch and merges retries at the same retireEpoch
	// using the broadest MaxMutLSN bound (0 absorbs any finite bound).
	MarkShallowFIFODeleted(retireEpoch uint64, keys []ShallowFIFOKey) error

	// DeleteShallowFIFOKeys physically removes 'q' records with
	// spillEpoch <= maxSpillEpoch (respecting MaxMutLSN against effectiveMutLSN)
	// without modifying MaxWrittenEpoch.
	DeleteShallowFIFOKeys(maxSpillEpoch uint64, keys []ShallowFIFOKey) error

	// ScanShallowFIFO returns up to opts.Limit live shallow cold FIFO items for
	// (opts.PointerHash, opts.Lane) in strict (AtMS ASC, ItemIDHash ASC) order,
	// honoring inclusive [FromMS, UntilMS] bounds and MVCC visibility.
	// opts.Limit <= 0 returns ErrColdIndexInvalidArg.
	ScanShallowFIFO(opts ShallowFIFOScanOptions, maxValidEpoch uint64, aborted []EpochRange) ([]ShallowFIFOItem, error)

	// DeleteReadyKeys physically removes 's' and 'r' records with
	// spillEpoch <= maxEpoch without modifying MaxWrittenEpoch.
	DeleteReadyKeys(maxEpoch uint64, ptrKeys []ColdReadyPtrKey, scopeKeys []ColdReadyScopeKey) error

	// ScanReadyPointersByScope returns live 's' entries for opts.ScopeL4 in
	// ascending (MinAtMS, PointerHash) order within one read view, bounded by
	// both opts.Limit and opts.MaxPhysicalKeys.
	ScanReadyPointersByScope(opts ColdReadyPtrListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdReadyPtrListResult, error)

	// ScanReadyCandidates scans 'r' -> 's' -> 'h' within one consistent read
	// view under (maxValidEpoch, aborted), filtering optional SkipScope and
	// CutoffMS and enforcing live and physical-key budgets.
	ScanReadyCandidates(opts ColdReadyScanOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdReadyScanResult, error)

	// WriteSpillBatch atomically applies mixed live writes and retirement
	// markers across 'i', 'g', 'h', 'p', 'q', 's', and 'r' at spillEpoch.
	// Validates every entry and checks intra-batch and same-epoch collisions
	// before mutating any key family or MaxWrittenEpoch.
	WriteSpillBatch(spillEpoch uint64, batch ColdSpillBatch) error

	// PinSnapshotWithHandle flushes and pins an immutable point-in-time snapshot
	// of the index for catchup transfer (SnapshotFamilyAux). Multiple pins may
	// overlap; each pin stays readable until its returned unpin callback runs.
	PinSnapshotWithHandle() (pinID uint64, files []ColdIndexSnapshotFile, unpin func(), err error)

	// ReadSnapshotChunkForPin reads up to len(buf) bytes from file name at byte
	// offset off inside the active snapshot pinID.
	ReadSnapshotChunkForPin(pinID uint64, name string, off int64, buf []byte) (int, error)

	// WipeForInstall closes/clears local index state and prepares a staging
	// area for receiving snapshot files via WriteSnapshotChunk/FinalizeSnapshotFile.
	WipeForInstall() error

	// WriteSnapshotChunk writes data at byte offset off of snapshot file name
	// in the active install staging area. Safe to call concurrently across
	// distinct files from multiple goroutines.
	WriteSnapshotChunk(name string, off int64, data []byte) error

	// FinalizeSnapshotFile fsyncs and finalizes snapshot file name in the active
	// install staging area, creating an empty file if name received no
	// WriteSnapshotChunk calls (e.g. 0-byte Pebble markers and log files).
	FinalizeSnapshotFile(name string) error

	// CommitSnapshotInstall atomically swaps the staged snapshot into place and
	// reopens the index from the installed files.
	CommitSnapshotInstall() error

	// AbortSnapshotInstall discards any staged snapshot install state.
	AbortSnapshotInstall() error

	// Close releases all index resources and cleans up any active pins or
	// staging directories. Safe to call multiple times.
	Close() error
}

func validColdIndexSnapshotFilename(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, "/\\")
}

type coldIdxItemDeleteMarker struct {
	ItemIDHash queue.ItemKey
	GroupID    [16]byte
	MaxMutLSN  uint64
}

type coldIdxGroupDeleteMarker struct {
	GroupID    [16]byte
	ItemIDHash queue.ItemKey
	MaxMutLSN  uint64
}

type coldIdxGroupItemKey struct {
	GroupID    [16]byte
	ItemIDHash queue.ItemKey
}

// mergeColdIdxDeleteMaxMutLSN combines two MaxMutLSN bounds for the same
// delete marker key: 0 (delete-all) absorbs any finite bound; otherwise the
// larger bound wins so a later smaller entry in the same MarkDeleted batch
// never narrows an earlier delete marker.
func mergeColdIdxDeleteMaxMutLSN(existing, incoming uint64) uint64 {
	if existing == 0 || incoming == 0 {
		return 0
	}
	if incoming > existing {
		return incoming
	}
	return existing
}

// mergeDeleteKeysForMark deduplicates keys separately for item ('i') markers
// keyed by ItemIDHash and group ('g') markers keyed by (GroupID, ItemIDHash)
// so writing all markers at the same retireEpoch never lets a later entry in
// the batch overwrite a broader MaxMutLSN bound with a narrower one.
func mergeDeleteKeysForMark(keys []ColdIndexDeleteKey) ([]coldIdxItemDeleteMarker, []coldIdxGroupDeleteMarker) {
	if len(keys) == 0 {
		return nil, nil
	}
	if len(keys) == 1 {
		k := keys[0]
		return []coldIdxItemDeleteMarker{{
			ItemIDHash: k.ItemIDHash,
			GroupID:    k.GroupID,
			MaxMutLSN:  k.MaxMutLSN,
		}}, []coldIdxGroupDeleteMarker{{
			GroupID:    k.GroupID,
			ItemIDHash: k.ItemIDHash,
			MaxMutLSN:  k.MaxMutLSN,
		}}
	}

	itemMarkers := make([]coldIdxItemDeleteMarker, 0, len(keys))
	itemIdx := make(map[queue.ItemKey]int, len(keys))
	groupMarkers := make([]coldIdxGroupDeleteMarker, 0, len(keys))
	groupIdx := make(map[coldIdxGroupItemKey]int, len(keys))

	for i := range keys {
		k := &keys[i]
		if idx, ok := itemIdx[k.ItemIDHash]; ok {
			itemMarkers[idx].MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(itemMarkers[idx].MaxMutLSN, k.MaxMutLSN)
		} else {
			itemIdx[k.ItemIDHash] = len(itemMarkers)
			itemMarkers = append(itemMarkers, coldIdxItemDeleteMarker{
				ItemIDHash: k.ItemIDHash,
				GroupID:    k.GroupID,
				MaxMutLSN:  k.MaxMutLSN,
			})
		}

		gk := coldIdxGroupItemKey{GroupID: k.GroupID, ItemIDHash: k.ItemIDHash}
		if idx, ok := groupIdx[gk]; ok {
			groupMarkers[idx].MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(groupMarkers[idx].MaxMutLSN, k.MaxMutLSN)
		} else {
			groupIdx[gk] = len(groupMarkers)
			groupMarkers = append(groupMarkers, coldIdxGroupDeleteMarker{
				GroupID:    k.GroupID,
				ItemIDHash: k.ItemIDHash,
				MaxMutLSN:  k.MaxMutLSN,
			})
		}
	}
	return itemMarkers, groupMarkers
}

type shallowSlotKey struct {
	PointerHash coldqueue.PointerHash
	Lane        coldqueue.LaneID
	AtMS        int64
	ItemIDHash  queue.ItemKey
}

func shallowSlotKeyOfItem(it *ShallowFIFOItem) shallowSlotKey {
	return shallowSlotKey{
		PointerHash: it.Item.PointerHash,
		Lane:        it.Lane,
		AtMS:        it.Item.AtMS,
		ItemIDHash:  it.Item.ItemIDHash,
	}
}

func shallowSlotKeyOfDelete(k *ShallowFIFOKey) shallowSlotKey {
	return shallowSlotKey{
		PointerHash: k.PointerHash,
		Lane:        k.Lane,
		AtMS:        k.AtMS,
		ItemIDHash:  k.ItemIDHash,
	}
}

func effectiveColdItemMutLSN(enqueueLSN, lastMutLSN uint64) uint64 {
	if lastMutLSN > enqueueLSN {
		return lastMutLSN
	}
	return enqueueLSN
}

func cloneColdQueueItem(ci coldqueue.ColdItem) coldqueue.ColdItem {
	if len(ci.ItemID) > 0 {
		ci.ItemID = bytes.Clone(ci.ItemID)
	} else {
		ci.ItemID = nil
	}
	if len(ci.ConstraintKeys) > 0 {
		ci.ConstraintKeys = bytes.Clone(ci.ConstraintKeys)
	} else {
		ci.ConstraintKeys = nil
	}
	if len(ci.Payload) > 0 {
		ci.Payload = bytes.Clone(ci.Payload)
	} else {
		ci.Payload = nil
	}
	return ci
}

func validateColdIndexEntryForBatch(e *ColdIndexEntry) error {
	if len(e.ItemID) > queue.MaxItemIDBytes {
		return fmt.Errorf("statestore/queue: cold index ItemID length %d exceeds max %d: %w", len(e.ItemID), queue.MaxItemIDBytes, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateColdPointerMeta(m *ColdPointerMeta) (coldqueue.PointerHash, error) {
	if m.StorageTier > ColdStorageTierODirect {
		return coldqueue.PointerHash{}, fmt.Errorf("statestore/queue: invalid cold storage tier %d: %w", m.StorageTier, ErrColdIndexInvalidArg)
	}
	if m.ColdCount < 0 || m.ColdWheelCount < 0 || m.ShallowFIFOBytes < 0 {
		return coldqueue.PointerHash{}, fmt.Errorf("statestore/queue: negative cold pointer count/bytes: %w", ErrColdIndexInvalidArg)
	}
	if m.ColdWheelCount > m.ColdCount {
		return coldqueue.PointerHash{}, fmt.Errorf("statestore/queue: coldWheelCount %d exceeds coldCount %d: %w", m.ColdWheelCount, m.ColdCount, ErrColdIndexInvalidArg)
	}
	derived := m.Pointer.PointerHash()
	var zeroHash coldqueue.PointerHash
	if m.PointerHash != zeroHash && m.PointerHash != derived {
		return coldqueue.PointerHash{}, fmt.Errorf("statestore/queue: pointerHash mismatch for pointer: %w", ErrColdIndexInvalidArg)
	}
	return derived, nil
}

func validateShallowLane(lane coldqueue.LaneID) error {
	if lane != coldqueue.LanePriority && lane != coldqueue.LaneNormal {
		return fmt.Errorf("statestore/queue: invalid shallow FIFO lane %d: %w", lane, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateShallowFIFOItem(it *ShallowFIFOItem) error {
	if err := validateShallowLane(it.Lane); err != nil {
		return err
	}
	if len(it.Item.ItemID) > queue.MaxItemIDBytes {
		return fmt.Errorf("statestore/queue: shallow FIFO ItemID length %d exceeds max %d: %w", len(it.Item.ItemID), queue.MaxItemIDBytes, ErrColdIndexInvalidArg)
	}
	if len(it.Item.ConstraintKeys) > queue.MaxConstraintKeysBytes {
		return fmt.Errorf("statestore/queue: shallow FIFO ConstraintKeys length %d exceeds max %d: %w", len(it.Item.ConstraintKeys), queue.MaxConstraintKeysBytes, ErrColdIndexInvalidArg)
	}
	if len(it.Item.Payload) > queue.MaxItemPayloadBytes {
		return fmt.Errorf("statestore/queue: shallow FIFO Payload length %d exceeds max %d: %w", len(it.Item.Payload), queue.MaxItemPayloadBytes, ErrColdIndexInvalidArg)
	}
	totalRec := coldqueue.ItemRecordOverhead + len(it.Item.ItemID) + len(it.Item.ConstraintKeys) + len(it.Item.Payload)
	if totalRec > coldqueue.MaxColdItemRecordBytes {
		return fmt.Errorf("statestore/queue: shallow FIFO record size %d exceeds max %d: %w", totalRec, coldqueue.MaxColdItemRecordBytes, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateShallowFIFOKey(k *ShallowFIFOKey) error {
	return validateShallowLane(k.Lane)
}

func validateColdPointerListOptions(opts *ColdPointerListOptions) error {
	if opts.Limit <= 0 {
		return fmt.Errorf("statestore/queue: ListPointerMetaByScope limit %d must be > 0: %w", opts.Limit, ErrColdIndexInvalidArg)
	}
	if opts.ScopeLevel != 0 && !isValidScopeLevel(opts.ScopeLevel) {
		return fmt.Errorf("statestore/queue: invalid scope filter level %d: %w", opts.ScopeLevel, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateColdPointerListAllOptions(opts *ColdPointerListAllOptions) error {
	if opts.Limit <= 0 {
		return fmt.Errorf("statestore/queue: ListPointerMetaAll limit %d must be > 0: %w", opts.Limit, ErrColdIndexInvalidArg)
	}
	if opts.ScopeLevel != 0 && !isValidScopeLevel(opts.ScopeLevel) {
		return fmt.Errorf("statestore/queue: invalid scope filter level %d: %w", opts.ScopeLevel, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateShallowFIFOScanOptions(opts *ShallowFIFOScanOptions) error {
	if err := validateShallowLane(opts.Lane); err != nil {
		return err
	}
	if opts.Limit <= 0 {
		return fmt.Errorf("statestore/queue: ScanShallowFIFO limit %d must be > 0: %w", opts.Limit, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateColdReadyPtrEntry(e *ColdReadyPtrEntry) error {
	if e.ColdCount <= 0 {
		return fmt.Errorf("statestore/queue: ready pointer ColdCount %d must be > 0: %w", e.ColdCount, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateColdReadyPtrListOptions(opts *ColdReadyPtrListOptions) error {
	if opts.HasEpochCursor && (!opts.HasCursor || opts.BeforeEpoch == 0) {
		return fmt.Errorf("statestore/queue: ScanReadyPointersByScope HasEpochCursor requires HasCursor and BeforeEpoch > 0: %w", ErrColdIndexInvalidArg)
	}
	if opts.Limit <= 0 {
		return fmt.Errorf("statestore/queue: ScanReadyPointersByScope limit %d must be > 0: %w", opts.Limit, ErrColdIndexInvalidArg)
	}
	if opts.MaxPhysicalKeys <= 0 {
		return fmt.Errorf("statestore/queue: ScanReadyPointersByScope MaxPhysicalKeys %d must be > 0: %w", opts.MaxPhysicalKeys, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateColdReadyScanOptions(opts *ColdReadyScanOptions) error {
	if opts.ResumeStage > ColdReadyScanStagePtrHash {
		return fmt.Errorf("statestore/queue: ScanReadyCandidates unknown ResumeStage %d: %w", opts.ResumeStage, ErrColdIndexInvalidArg)
	}
	if opts.ResumeStage != ColdReadyScanStageNone && !opts.HasCursor {
		return fmt.Errorf("statestore/queue: ScanReadyCandidates ResumeStage %d requires HasCursor: %w", opts.ResumeStage, ErrColdIndexInvalidArg)
	}
	if opts.HasPtrCursor && !opts.HasCursor {
		return fmt.Errorf("statestore/queue: ScanReadyCandidates HasPtrCursor requires HasCursor: %w", ErrColdIndexInvalidArg)
	}
	switch opts.ResumeStage {
	case ColdReadyScanStageReadyScope:
		if opts.HasPtrCursor || opts.BeforeEpoch == 0 {
			return fmt.Errorf("statestore/queue: ScanReadyCandidates ReadyScope resume requires !HasPtrCursor and BeforeEpoch > 0: %w", ErrColdIndexInvalidArg)
		}
	case ColdReadyScanStageReadyPtr:
		if !opts.HasPtrCursor || opts.BeforeEpoch == 0 {
			return fmt.Errorf("statestore/queue: ScanReadyCandidates ReadyPtr resume requires HasPtrCursor and BeforeEpoch > 0: %w", ErrColdIndexInvalidArg)
		}
	case ColdReadyScanStagePtrHash:
		if !opts.HasPtrCursor || opts.ResumeColdCount <= 0 || opts.ResumeSpillEpoch == 0 {
			return fmt.Errorf("statestore/queue: ScanReadyCandidates PtrHash resume requires HasPtrCursor, ResumeColdCount > 0, and ResumeSpillEpoch > 0: %w", ErrColdIndexInvalidArg)
		}
	}
	if opts.MaxScopes <= 0 {
		return fmt.Errorf("statestore/queue: ScanReadyCandidates MaxScopes %d must be > 0: %w", opts.MaxScopes, ErrColdIndexInvalidArg)
	}
	if opts.MaxPointersPerScope <= 0 {
		return fmt.Errorf("statestore/queue: ScanReadyCandidates MaxPointersPerScope %d must be > 0: %w", opts.MaxPointersPerScope, ErrColdIndexInvalidArg)
	}
	if opts.MaxTotalPointers <= 0 {
		return fmt.Errorf("statestore/queue: ScanReadyCandidates MaxTotalPointers %d must be > 0: %w", opts.MaxTotalPointers, ErrColdIndexInvalidArg)
	}
	if opts.MaxPhysicalKeys <= 0 {
		return fmt.Errorf("statestore/queue: ScanReadyCandidates MaxPhysicalKeys %d must be > 0: %w", opts.MaxPhysicalKeys, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateColdCheckpointCutBindingCounts(b *ColdCheckpointCutBinding) bool {
	if b.EvictedPtrCount < 0 || b.EvictedItemCount < 0 || b.EvictedWheelCount < 0 ||
		b.EvictedWheelCount > b.EvictedItemCount ||
		b.ShallowFIFOPtrCount < 0 || b.ShallowFIFOItemCount < 0 ||
		b.EvictedReadyPtrCount < 0 || b.EvictedShallowPtrCount < 0 || b.EvictedShallowItemCount < 0 {
		return false
	}
	if b.EvictedReadyPtrCount > b.EvictedPtrCount ||
		b.EvictedShallowPtrCount > b.EvictedPtrCount ||
		b.EvictedShallowItemCount > b.EvictedItemCount-b.EvictedWheelCount {
		return false
	}
	if b.EvictedShallowPtrCount == 0 && b.EvictedShallowItemCount > 0 {
		return false
	}
	return true
}

func readyPtrKeyOfEntry(e *ColdReadyPtrEntry) ColdReadyPtrKey {
	return ColdReadyPtrKey{
		ScopeL4:     e.ScopeL4,
		MinAtMS:     e.MinAtMS,
		PointerHash: e.PointerHash,
	}
}

func readyScopeKeyOfEntry(e *ColdReadyScopeEntry) ColdReadyScopeKey {
	return ColdReadyScopeKey{
		MinAtMS: e.MinAtMS,
		ScopeL4: e.Scope.L4,
	}
}

func compareReadyPtrSlot(aMinAtMS int64, aHash coldqueue.PointerHash, bMinAtMS int64, bHash coldqueue.PointerHash) int {
	if aMinAtMS < bMinAtMS {
		return -1
	}
	if aMinAtMS > bMinAtMS {
		return 1
	}
	return aHash.Compare(bHash)
}

func compareReadyScopeSlot(aMinAtMS int64, aL4 [16]byte, bMinAtMS int64, bL4 [16]byte) int {
	if aMinAtMS < bMinAtMS {
		return -1
	}
	if aMinAtMS > bMinAtMS {
		return 1
	}
	return bytes.Compare(aL4[:], bL4[:])
}

func mergeShallowDeleteKeysForMark(keys []ShallowFIFOKey) ([]ShallowFIFOKey, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	out := make([]ShallowFIFOKey, 0, len(keys))
	bySlot := make(map[shallowSlotKey]int, len(keys))
	for i := range keys {
		k := &keys[i]
		if err := validateShallowFIFOKey(k); err != nil {
			return nil, err
		}
		sk := shallowSlotKeyOfDelete(k)
		if idx, dup := bySlot[sk]; dup {
			out[idx].MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(out[idx].MaxMutLSN, k.MaxMutLSN)
		} else {
			bySlot[sk] = len(out)
			out = append(out, *k)
		}
	}
	return out, nil
}

func validateColdSpillBatch(batch *ColdSpillBatch) (
	derivedPtrHashes []coldqueue.PointerHash,
	itemMarkers []coldIdxItemDeleteMarker,
	groupMarkers []coldIdxGroupDeleteMarker,
	shallowMarkers []ShallowFIFOKey,
	err error,
) {
	hasRetireItems := len(batch.RetireItemKeys) > 0
	var liveItems map[queue.ItemKey][16]byte
	var liveGroups map[coldIdxGroupItemKey]struct{}
	if len(batch.Items) > 1 || hasRetireItems {
		liveItems = make(map[queue.ItemKey][16]byte, len(batch.Items))
	}
	if hasRetireItems && len(batch.Items) > 0 {
		liveGroups = make(map[coldIdxGroupItemKey]struct{}, len(batch.Items))
	}
	for i := range batch.Items {
		e := &batch.Items[i]
		if err := validateColdIndexEntryForBatch(e); err != nil {
			return nil, nil, nil, nil, err
		}
		if liveItems != nil {
			if prevGID, dup := liveItems[e.ItemIDHash]; dup && prevGID != e.GroupID {
				return nil, nil, nil, nil, fmt.Errorf("statestore/queue: ColdSpillBatch duplicate item with conflicting GroupIDs: %w", ErrColdIndexInvalidArg)
			}
			liveItems[e.ItemIDHash] = e.GroupID
		}
		if liveGroups != nil {
			liveGroups[coldIdxGroupItemKey{GroupID: e.GroupID, ItemIDHash: e.ItemIDHash}] = struct{}{}
		}
	}

	if len(batch.PtrMetas) > 0 {
		derivedPtrHashes = make([]coldqueue.PointerHash, len(batch.PtrMetas))
	}
	hasRetirePtrs := len(batch.RetirePtrRefs) > 0
	var livePtrs map[ColdPointerKeyRef]struct{}
	var liveHashes map[coldqueue.PointerHash]struct{}
	if hasRetirePtrs && len(batch.PtrMetas) > 0 {
		livePtrs = make(map[ColdPointerKeyRef]struct{}, len(batch.PtrMetas))
		if batch.RetirePtrHash {
			liveHashes = make(map[coldqueue.PointerHash]struct{}, len(batch.PtrMetas))
		}
	}
	for i := range batch.PtrMetas {
		h, vErr := validateColdPointerMeta(&batch.PtrMetas[i])
		if vErr != nil {
			return nil, nil, nil, nil, vErr
		}
		derivedPtrHashes[i] = h
		if livePtrs != nil {
			livePtrs[ColdPointerKeyRef{ScopeL4: batch.PtrMetas[i].Pointer.Scope.L4, PointerHash: h}] = struct{}{}
		}
		if liveHashes != nil {
			liveHashes[h] = struct{}{}
		}
	}

	hasRetireShallow := len(batch.RetireShallowKeys) > 0
	var liveShallow map[shallowSlotKey]struct{}
	if hasRetireShallow && len(batch.ShallowItems) > 0 {
		liveShallow = make(map[shallowSlotKey]struct{}, len(batch.ShallowItems))
	}
	for i := range batch.ShallowItems {
		if err := validateShallowFIFOItem(&batch.ShallowItems[i]); err != nil {
			return nil, nil, nil, nil, err
		}
		if liveShallow != nil {
			liveShallow[shallowSlotKeyOfItem(&batch.ShallowItems[i])] = struct{}{}
		}
	}

	itemMarkers, groupMarkers = mergeDeleteKeysForMark(batch.RetireItemKeys)
	for i := range itemMarkers {
		if _, dup := liveItems[itemMarkers[i].ItemIDHash]; dup {
			return nil, nil, nil, nil, fmt.Errorf("statestore/queue: ColdSpillBatch item live/retire collision at same epoch: %w", ErrColdIndexInvalidArg)
		}
	}
	for i := range groupMarkers {
		gk := coldIdxGroupItemKey{GroupID: groupMarkers[i].GroupID, ItemIDHash: groupMarkers[i].ItemIDHash}
		if _, dup := liveGroups[gk]; dup {
			return nil, nil, nil, nil, fmt.Errorf("statestore/queue: ColdSpillBatch group live/retire collision at same epoch: %w", ErrColdIndexInvalidArg)
		}
	}
	for i := range batch.RetirePtrRefs {
		ref := batch.RetirePtrRefs[i]
		if _, dup := livePtrs[ref]; dup {
			return nil, nil, nil, nil, fmt.Errorf("statestore/queue: ColdSpillBatch pointer meta live/retire collision at same epoch: %w", ErrColdIndexInvalidArg)
		}
		if batch.RetirePtrHash {
			if _, dup := liveHashes[ref.PointerHash]; dup {
				return nil, nil, nil, nil, fmt.Errorf("statestore/queue: ColdSpillBatch pointer hash live/retire collision at same epoch: %w", ErrColdIndexInvalidArg)
			}
		}
	}

	shallowMarkers, err = mergeShallowDeleteKeysForMark(batch.RetireShallowKeys)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	for i := range shallowMarkers {
		if _, dup := liveShallow[shallowSlotKeyOfDelete(&shallowMarkers[i])]; dup {
			return nil, nil, nil, nil, fmt.Errorf("statestore/queue: ColdSpillBatch shallow FIFO live/retire collision at same epoch: %w", ErrColdIndexInvalidArg)
		}
	}

	hasRetireReadyPtrs := len(batch.RetireReadyPtrKeys) > 0
	var liveReadyPtrs map[ColdReadyPtrKey]struct{}
	if hasRetireReadyPtrs && len(batch.ReadyPtrs) > 0 {
		liveReadyPtrs = make(map[ColdReadyPtrKey]struct{}, len(batch.ReadyPtrs))
	}
	for i := range batch.ReadyPtrs {
		if err := validateColdReadyPtrEntry(&batch.ReadyPtrs[i]); err != nil {
			return nil, nil, nil, nil, err
		}
		if liveReadyPtrs != nil {
			liveReadyPtrs[readyPtrKeyOfEntry(&batch.ReadyPtrs[i])] = struct{}{}
		}
	}
	for i := range batch.RetireReadyPtrKeys {
		if _, dup := liveReadyPtrs[batch.RetireReadyPtrKeys[i]]; dup {
			return nil, nil, nil, nil, fmt.Errorf("statestore/queue: ColdSpillBatch ready pointer live/retire collision at same epoch: %w", ErrColdIndexInvalidArg)
		}
	}

	hasRetireReadyScopes := len(batch.RetireReadyScopeKeys) > 0
	var liveReadyScopes map[ColdReadyScopeKey]queue.ScopePath
	if len(batch.ReadyScopes) > 1 || (hasRetireReadyScopes && len(batch.ReadyScopes) > 0) {
		liveReadyScopes = make(map[ColdReadyScopeKey]queue.ScopePath, len(batch.ReadyScopes))
	}
	for i := range batch.ReadyScopes {
		rs := &batch.ReadyScopes[i]
		rk := readyScopeKeyOfEntry(rs)
		if liveReadyScopes != nil {
			if prev, dup := liveReadyScopes[rk]; dup && prev != rs.Scope {
				return nil, nil, nil, nil, fmt.Errorf("statestore/queue: ColdSpillBatch duplicate ready scope with conflicting parents: %w", ErrColdIndexInvalidArg)
			}
			liveReadyScopes[rk] = rs.Scope
		}
	}
	for i := range batch.RetireReadyScopeKeys {
		if _, dup := liveReadyScopes[batch.RetireReadyScopeKeys[i]]; dup {
			return nil, nil, nil, nil, fmt.Errorf("statestore/queue: ColdSpillBatch ready scope live/retire collision at same epoch: %w", ErrColdIndexInvalidArg)
		}
	}

	return derivedPtrHashes, itemMarkers, groupMarkers, shallowMarkers, nil
}

func (b *ColdSpillBatch) isEmpty() bool {
	return len(b.Items) == 0 &&
		len(b.PtrMetas) == 0 &&
		len(b.ShallowItems) == 0 &&
		len(b.ReadyPtrs) == 0 &&
		len(b.ReadyScopes) == 0 &&
		len(b.RetireItemKeys) == 0 &&
		len(b.RetirePtrRefs) == 0 &&
		len(b.RetireShallowKeys) == 0 &&
		len(b.RetireReadyPtrKeys) == 0 &&
		len(b.RetireReadyScopeKeys) == 0
}
