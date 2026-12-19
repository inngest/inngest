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
	ErrColdIndexStaleEpoch       = errors.New("statestore/queue: stale cold index MVCC version")
)

// MaxEvictableRunItems bounds the number of live items stored inside one
// evicted run metadata record ('t').
const MaxEvictableRunItems = 1024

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

// a later delete marker can expose an older mutation.  only discard a
// location if the checkpoint keeps another copy of the same mutation.
func (kept *ColdIndexEntry) supersedesLocation(older *ColdIndexEntry) bool {
	return kept.SpillEpoch > older.SpillEpoch && !kept.IsShallow && !older.IsShallow &&
		kept.ItemIDHash == older.ItemIDHash && kept.GroupID == older.GroupID &&
		kept.PointerHash == older.PointerHash && kept.AtMS == older.AtMS &&
		kept.EnqueueLSN == older.EnqueueLSN && kept.MutLSN == older.MutLSN &&
		kept.IsWheel == older.IsWheel && bytes.Equal(kept.ItemID, older.ItemID)
}

// ColdItemLookupResult holds the outcome of looking up one ItemKey in
// ColdIndex.GetItemsBatch.
type ColdItemLookupResult struct {
	Entry ColdIndexEntry
	Found bool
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
	Name     string
	Size     int64
	Checksum uint32
}

// ColdIndexScrubCursor tracks resumable scan progress across bounded ScrubStep
// calls over all ColdIndex key prefixes ('i', 'g', 'h', 'p', 'q', 's', 'r',
// 't', 'l', 'u', 'v', 'w', 'f', 'k', 'x', 'b').
type ColdIndexScrubCursor struct {
	Phase   uint8  // coldIdxScrubPhaseItem..coldIdxScrubPhaseDone
	NextKey []byte // inclusive seek key for next logical key group
}

const (
	coldIdxScrubPhaseItem            uint8 = 0
	coldIdxScrubPhaseGroup           uint8 = 1
	coldIdxScrubPhaseHash            uint8 = 2
	coldIdxScrubPhasePtr             uint8 = 3
	coldIdxScrubPhaseQueue           uint8 = 4
	coldIdxScrubPhaseReadyPtr        uint8 = 5
	coldIdxScrubPhaseReadyScope      uint8 = 6
	coldIdxScrubPhaseRun             uint8 = 7
	coldIdxScrubPhaseSingletonLock   uint8 = 8
	coldIdxScrubPhaseRunItem         uint8 = 9
	coldIdxScrubPhaseRunPtr          uint8 = 10
	coldIdxScrubPhaseRunScopeTS      uint8 = 11
	coldIdxScrubPhasePendingFin      uint8 = 12
	coldIdxScrubPhasePendingFinItem  uint8 = 13
	coldIdxScrubPhasePendingFinScope uint8 = 14
	coldIdxScrubPhaseCutBinding      uint8 = 15
	coldIdxScrubPhaseDone            uint8 = 16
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
	Pointer            queue.PointerKey
	PointerHash        coldqueue.PointerHash // optional on write (derived from Pointer if zero; validated if non-zero)
	ColdCount          int64
	ColdWheelCount     int64
	ColdFloorMS        int64
	ColdTailMaxAtMS    int64
	ColdWheelMinAtMS   int64
	Parked             bool
	WakeAtMS           int64
	LastUnparkedAtMS   int64
	Sequential         bool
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

// ColdReadyPtrListResult contains the output and budget state of one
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

// ColdReadyScanResult contains the output, cursor, wake hint, and budget state of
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

// ColdMVCCView identifies an explicit MVCC read view used for fenced
// ColdIndex batch validation and run/lock ownership checks.
type ColdMVCCView struct {
	MaxValidEpoch uint64
	Aborted       []EpochRange
}

// ColdRunItem identifies one live normal item belonging to an evicted run ('t').
type ColdRunItem struct {
	ItemIDHash  queue.ItemKey
	PointerHash coldqueue.PointerHash
}

// ColdRunMeta stores MVCC-versioned cold run-tracker metadata for one evicted
// run ('t') and its secondary indexes ('l', 'u', 'v', 'w').
type ColdRunMeta struct {
	GroupID                   [16]byte
	Scope                     queue.ScopePath
	FinalizeOnEmpty           bool
	Finalizing                bool
	SawEnqueueWhileFinalizing bool
	PendingFinalize           bool
	PendingFinLSN             uint64
	HasSingleton              bool
	SingletonKey              [16]byte
	NormalJobs                uint32
	Items                     []ColdRunItem
	SpillEpoch                uint64
}

// ColdSingletonLockKey identifies one MVCC evicted singleton lock slot ('l').
type ColdSingletonLockKey struct {
	ScopeL4 [16]byte
	KeyHash [16]byte
}

// ColdRunPtrKey identifies one MVCC pointer-to-run secondary index slot ('v').
type ColdRunPtrKey struct {
	PointerHash coldqueue.PointerHash
	GroupID     [16]byte
}

// ColdRunScopeTSKey identifies one MVCC scope-timestamp-to-run secondary index
// slot ('w').
type ColdRunScopeTSKey struct {
	ScopeL4 [16]byte
	GroupTS int64
	GroupID [16]byte
}

// ColdPendingFinalizeKey identifies one MVCC pending-finalize FIFO slot ('f')
// and its scope-indexed secondary slot ('x' when ScopeL4 and AtMS are populated
// or derived from 'k').
type ColdPendingFinalizeKey struct {
	EnqueueLSN uint64
	GroupID    [16]byte
	ScopeL4    [16]byte
	AtMS       int64
	HasAtMS    bool
}

// coldPendingFinSlotKey is the scope-independent 'f' logical key.
type coldPendingFinSlotKey struct {
	EnqueueLSN uint64
	GroupID    [16]byte
}

// coldPendingFinScopeKey is the scope-indexed 'x' logical key ordered by
// (ScopeL4 ASC, AtMS ASC, ItemIDHash ASC, EnqueueLSN ASC), where ItemIDHash is
// FinalizeItemKey(GroupID).
type coldPendingFinScopeKey struct {
	ScopeL4    [16]byte
	AtMS       int64
	ItemIDHash queue.ItemKey
	EnqueueLSN uint64
}

// ColdPendingFinalize stores one MVCC pending-finalize job record ('f' and 'k'),
// preserving the exact Scope captured when the pending finalize job was created.
type ColdPendingFinalize struct {
	EnqueueLSN uint64
	GroupID    [16]byte
	Scope      queue.ScopePath
	AtMS       int64
	SpillEpoch uint64
}

// ColdRunUpdate describes an MVCC-fenced, strictly shrink-only disk-to-disk
// update of an existing evicted run. WriteSpillBatch validates
// ExpectedPriorEpoch against the live 't' record in RunView and automatically
// derives the exact secondary 'l'/'u'/'v'/'w' retirements from old vs New.
type ColdRunUpdate struct {
	ExpectedPriorEpoch uint64
	New                ColdRunMeta
}

// ColdSingletonLockDeleteKey identifies one owner-scoped evicted singleton
// lock ('l') target for physical purging in DeleteRunKeys. GroupID must be
// non-zero so purging a retired lock never deletes a newer live owner.
type ColdSingletonLockDeleteKey struct {
	ScopeL4 [16]byte
	KeyHash [16]byte
	GroupID [16]byte
}

// ColdRunItemDeleteKey identifies one owner-scoped evicted run item ('u')
// target for physical purging in DeleteRunKeys. GroupID must be non-zero so
// purging a retired item mapping never deletes a newer live owner.
type ColdRunItemDeleteKey struct {
	ItemIDHash queue.ItemKey
	GroupID    [16]byte
}

// ColdRunDeleteKeys lists exact run-tracker and pending-finalize keys to purge
// physically at spillEpoch <= maxSpillEpoch after a checkpoint cut is durable.
// Callers must only invoke DeleteRunKeys for maxSpillEpoch <= committedEpoch
// so no live read view can lose a visible version, and should cap
// maxSpillEpoch at the original retireEpoch (not a later checkpoint epoch) so
// same-GroupID re-evictions at newer epochs remain protected.
type ColdRunDeleteKeys struct {
	Runs             [][16]byte
	SingletonLocks   []ColdSingletonLockDeleteKey
	Items            []ColdRunItemDeleteKey
	Ptrs             []ColdRunPtrKey
	ScopeTS          []ColdRunScopeTSKey
	PendingFinalizes []ColdPendingFinalizeKey // purges both 'f' and derived 'k' (FinalizeItemKey(GroupID))
}

// ColdRunByPointerListOptions configures paginated ListColdRunsByPointer scans
// over 'v' in ascending GroupID order for one PointerHash.
//
// Cursors (AfterGroupID + HasEpochCursor/BeforeEpoch) are bound to the
// (maxValidEpoch, aborted) MVCC view used to create them. Callers must pass
// the same (maxValidEpoch, aborted) across pages of a scan, or restart from
// the beginning when the view changes.
type ColdRunByPointerListOptions struct {
	PointerHash     coldqueue.PointerHash
	HasCursor       bool
	AfterGroupID    [16]byte
	HasEpochCursor  bool
	BeforeEpoch     uint64
	Limit           int
	MaxPhysicalKeys int // <= 0 means unlimited
}

// ColdRunByPointerEntry stores one live pointer-to-run entry from 'v'.
type ColdRunByPointerEntry struct {
	PointerHash coldqueue.PointerHash
	GroupID     [16]byte
	SpillEpoch  uint64
}

// ColdRunByPointerListResult contains the output, view-bound cursor, and physical
// budget state of one ListColdRunsByPointer call.
type ColdRunByPointerListResult struct {
	Entries              []ColdRunByPointerEntry
	HasMore              bool
	HasNextCursor        bool
	NextAfterGroupID     [16]byte
	HasNextEpochCursor   bool
	NextBeforeEpoch      uint64
	HitPhysicalBudget    bool
	PhysicalKeysExamined int
}

// ColdRunByScopeTSListOptions configures paginated ListColdRunsByScopeTS scans
// over 'w' in ascending (GroupTS, GroupID) order for one ScopeL4 within the
// optional inclusive [StartMS, EndMS] time bounds.
//
// Cursors (AfterGroupTS, AfterGroupID + HasEpochCursor/BeforeEpoch) are bound
// to the (maxValidEpoch, aborted) MVCC view used to create them. Callers must
// pass the same (maxValidEpoch, aborted) across pages of a scan, or restart
// from the beginning when the view changes.
type ColdRunByScopeTSListOptions struct {
	ScopeL4         [16]byte
	HasStartMS      bool
	StartMS         int64
	HasEndMS        bool
	EndMS           int64
	HasCursor       bool
	AfterGroupTS    int64
	AfterGroupID    [16]byte
	HasEpochCursor  bool
	BeforeEpoch     uint64
	Limit           int
	MaxPhysicalKeys int // <= 0 means unlimited
}

// ColdRunByScopeTSEntry stores one live scope-timestamp-to-run entry from 'w'.
type ColdRunByScopeTSEntry struct {
	ScopeL4    [16]byte
	GroupTS    int64
	GroupID    [16]byte
	SpillEpoch uint64
}

// ColdRunByScopeTSListResult contains the output, view-bound cursor, and physical
// budget state of one ListColdRunsByScopeTS call.
type ColdRunByScopeTSListResult struct {
	Entries              []ColdRunByScopeTSEntry
	HasMore              bool
	HasNextCursor        bool
	NextAfterGroupTS     int64
	NextAfterGroupID     [16]byte
	HasNextEpochCursor   bool
	NextBeforeEpoch      uint64
	HitPhysicalBudget    bool
	PhysicalKeysExamined int
}

// ColdRunListAllOptions configures paginated ListColdRunsAll scans over 't'
// in ascending GroupID order across the shard.
//
// Cursors (AfterGroupID + HasEpochCursor/BeforeEpoch) are bound to the
// (maxValidEpoch, aborted) MVCC view used to create them. Callers must pass
// the same (maxValidEpoch, aborted) across pages of a scan, or restart from
// the beginning when the view changes.
type ColdRunListAllOptions struct {
	HasCursor       bool
	AfterGroupID    [16]byte
	HasEpochCursor  bool
	BeforeEpoch     uint64
	Limit           int
	MaxPhysicalKeys int // <= 0 means unlimited
}

// ColdRunListAllResult contains the output, view-bound cursor, and physical
// budget state of one ListColdRunsAll call.
type ColdRunListAllResult struct {
	Runs                 []ColdRunMeta
	HasMore              bool
	HasNextCursor        bool
	NextAfterGroupID     [16]byte
	HasNextEpochCursor   bool
	NextBeforeEpoch      uint64
	HitPhysicalBudget    bool
	PhysicalKeysExamined int
}

// ColdPendingFinalizeListOptions configures paginated ListColdPendingFinalizes
// scans over 'f' in ascending (EnqueueLSN, GroupID) FIFO order across the shard.
//
// Cursors (AfterEnqueueLSN, AfterGroupID + HasEpochCursor/BeforeEpoch) are
// bound to the (maxValidEpoch, aborted) MVCC view used to create them. Callers
// must pass the same (maxValidEpoch, aborted) across pages of a scan, or
// restart from the beginning when the view changes.
type ColdPendingFinalizeListOptions struct {
	HasCursor       bool
	AfterEnqueueLSN uint64
	AfterGroupID    [16]byte
	HasEpochCursor  bool
	BeforeEpoch     uint64
	Limit           int
	MaxPhysicalKeys int // <= 0 means unlimited
}

// ColdPendingFinalizeScopeListOptions configures paginated
// ListColdPendingFinalizesByScope scans over 'x' in ascending
// (AtMS, FinalizeItemKey(GroupID), EnqueueLSN) order for a single exact Scope
// (scanning the 17-byte Bloom-prefixed 'x' + Scope.L4 range and filtering exact
// L1..L3).
//
// Callers may seek directly by setting HasCursor with HasAfterAtMS (or non-zero
// AfterItemIDHash) and (AfterAtMS, AfterItemIDHash, AfterEnqueueLSN); callers
// resuming with only (AfterEnqueueLSN, AfterGroupID) have AtMS resolved from
// 'k'. Cursors (+ HasEpochCursor/BeforeEpoch) are bound to the (maxValidEpoch,
// aborted) MVCC view used to create them.
type ColdPendingFinalizeScopeListOptions struct {
	Scope           queue.ScopePath
	HasCursor       bool
	HasAfterAtMS    bool
	AfterAtMS       int64
	AfterItemIDHash queue.ItemKey
	AfterEnqueueLSN uint64
	AfterGroupID    [16]byte
	HasEpochCursor  bool
	BeforeEpoch     uint64
	HasFromMS       bool
	FromMS          int64
	HasUntilMS      bool
	UntilMS         int64
	Limit           int
	MaxPhysicalKeys int // <= 0 means unlimited
}

// ColdPendingFinalizeListResult contains the output, view-bound cursor, and
// physical budget state of one ListColdPendingFinalizes or
// ListColdPendingFinalizesByScope call.
type ColdPendingFinalizeListResult struct {
	Entries              []ColdPendingFinalize
	HasMore              bool
	HasNextCursor        bool
	NextAfterAtMS        int64
	NextAfterItemIDHash  queue.ItemKey
	NextAfterEnqueueLSN  uint64
	NextAfterGroupID     [16]byte
	HasNextEpochCursor   bool
	NextBeforeEpoch      uint64
	HitPhysicalBudget    bool
	PhysicalKeysExamined int
}

// ColdSpillBatch groups live writes and retirement markers across all ColdIndex
// key families ('i', 'g', 'h', 'p', 'q', 's', 'r', 't', 'l', 'u', 'v', 'w',
// 'f', 'k') so spills, evictions, ready-head updates, shallow-FIFO moves, and
// run-tracker/pending-finalize mutations commit in a single atomic batch at
// spillEpoch.
type ColdSpillBatch struct {
	Items                  []ColdIndexEntry
	PtrMetas               []ColdPointerMeta
	ShallowItems           []ShallowFIFOItem
	ReadyPtrs              []ColdReadyPtrEntry
	ReadyScopes            []ColdReadyScopeEntry
	RetireItemKeys         []ColdIndexDeleteKey
	RetirePtrRefs          []ColdPointerKeyRef
	RetirePtrHash          bool // when true, RetirePtrRefs also writes 'h' delete markers
	RetireShallowKeys      []ShallowFIFOKey
	RetireReadyPtrKeys     []ColdReadyPtrKey
	RetireReadyScopeKeys   []ColdReadyScopeKey
	RunView                ColdMVCCView
	Runs                   []ColdRunMeta
	UpdateRuns             []ColdRunUpdate
	RetireRuns             []ColdRunMeta
	PendingFinalizes       []ColdPendingFinalize
	RetirePendingFinalizes []ColdPendingFinalizeKey
}

// ColdIndexScrubStats reports work performed by one bounded ScrubStep call.
type ColdIndexScrubStats struct {
	Scanned int
	Deleted int
	Done    bool
}

// ColdIndexCompactionStats reports Pebble LSM compaction backlog and L0 table
// pressure metrics for a ColdIndex backed by Pebble.
type ColdIndexCompactionStats struct {
	EstimatedDebtBytes uint64
	InProgressBytes    int64
	NumInProgress      int64
	L0Files            int64
	L0Sublevels        int32
	L0Bytes            int64
}

// CompactionStatsProvider is an optional interface implemented by ColdIndex
// implementations backed by an LSM engine (such as PebbleColdIndex).
type CompactionStatsProvider interface {
	CompactionStats() ColdIndexCompactionStats
}

// ColdCheckpointCutBinding binds a durable 0x13 checkpoint cut to the exact
// ColdIndex state flushed for that cut so slim/shallow restores verify Aux
// compatibility beyond an epoch high-water mark.
type ColdCheckpointCutBinding struct {
	CutEpoch                   uint64
	CheckpointLSN              uint64
	EvictedPtrCount            int64
	EvictedItemCount           int64
	EvictedWheelCount          int64
	ShallowFIFOPtrCount        int64
	ShallowFIFOItemCount       int64
	CutID                      [16]byte
	EvictedReadyPtrCount       int64
	EvictedShallowPtrCount     int64
	EvictedShallowItemCount    int64
	EvictedRunCount            int64
	EvictedRunItemCount        int64
	EvictedRunFOECount         int64
	EvictedRunUnfinalizedCount int64
	EvictedSingletonLockCount  int64
	EvictedPendingFinCount     int64
	EvictedRunDigest           [16]byte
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

	// ScrubStep removes aborted records, dead items and old locations from
	// 'i' and 'g' through the checkpoint at maxEpoch.  it removes each delete
	// marker in the same batch as the records it hides to prevent stale reads.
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

	// GetItemsBatch resolves a batch of item keys at (maxValidEpoch, aborted)
	// using sorted key order and iterator reuse (with bounded parallel chunks
	// for large batches). Returns nil when len(itemKeys) == 0; otherwise
	// returns a slice aligned 1:1 with itemKeys (missing or deleted keys have
	// Found == false).
	GetItemsBatch(itemKeys []queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([]ColdItemLookupResult, error)

	// ScanLiveItemKeys invokes fn for each distinct ItemIDHash that has a live
	// (non-deleted) 'i' record visible under (maxValidEpoch, aborted), stopping
	// early if fn returns false or ctx is canceled.
	ScanLiveItemKeys(ctx context.Context, maxValidEpoch uint64, aborted []EpochRange, fn func(queue.ItemKey) bool) error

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
	// markers across 'i', 'g', 'h', 'p', 'q', 's', 'r', 't', 'l', 'u', 'v',
	// 'w', 'f', and 'k' at spillEpoch. Validates every entry and checks
	// intra-batch, MVCC-fence, and same-epoch collisions before mutating any
	// key family or MaxWrittenEpoch.
	WriteSpillBatch(spillEpoch uint64, batch ColdSpillBatch) error

	// DeleteRunKeys physically purges 't', 'l', 'u', 'v', 'w', 'f', and derived
	// 'k' (FinalizeItemKey(GroupID)) records with spillEpoch <= maxSpillEpoch
	// without modifying MaxWrittenEpoch. 'l', 'u', and derived 'k' purges are
	// owner/LSN-scoped and retain delete markers whenever an older unmatched
	// live version remains beneath them. Callers must only pass
	// maxSpillEpoch <= committedEpoch after the checkpoint cut is durable, and
	// should cap maxSpillEpoch at the original retireEpoch (not a later
	// checkpoint epoch) so same-GroupID re-evictions at newer epochs remain
	// protected.
	DeleteRunKeys(maxSpillEpoch uint64, keys ColdRunDeleteKeys) error

	// GetColdRun returns the live evicted run record ('t') for groupID under
	// (maxValidEpoch, aborted).
	GetColdRun(groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdRunMeta, bool, error)

	// GetColdSingletonLock returns the owning GroupID for an evicted singleton
	// lock ('l') under (maxValidEpoch, aborted).
	GetColdSingletonLock(scopeL4, keyHash [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error)

	// GetColdRunByItem returns the owning GroupID for an evicted run item ('u')
	// under (maxValidEpoch, aborted).
	GetColdRunByItem(itemIDHash queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error)

	// GetColdPendingFinalize returns the live pending-finalize record ('f') for
	// (enqueueLSN, groupID) under (maxValidEpoch, aborted).
	GetColdPendingFinalize(enqueueLSN uint64, groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error)

	// GetColdPendingFinalizeByItemKey returns the live pending-finalize record
	// ('k') for itemKey (queue.FinalizeItemKey(groupID)) under
	// (maxValidEpoch, aborted).
	GetColdPendingFinalizeByItemKey(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error)

	// ListColdRunsByPointer returns live pointer-to-run entries ('v') for
	// opts.PointerHash in ascending GroupID order, bounded by Limit and
	// MaxPhysicalKeys.
	ListColdRunsByPointer(opts ColdRunByPointerListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunByPointerListResult, error)

	// ListColdRunsByScopeTS returns live scope-timestamp-to-run entries ('w')
	// for opts.ScopeL4 in ascending (GroupTS, GroupID) order within the
	// optional inclusive [StartMS, EndMS] bounds, bounded by Limit and
	// MaxPhysicalKeys.
	ListColdRunsByScopeTS(opts ColdRunByScopeTSListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunByScopeTSListResult, error)

	// ListColdRunsAll returns live evicted runs ('t') across the shard in
	// ascending GroupID order, bounded by Limit and MaxPhysicalKeys.
	ListColdRunsAll(opts ColdRunListAllOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunListAllResult, error)

	// ListColdPendingFinalizes returns live pending-finalize entries ('f')
	// across the shard in ascending (EnqueueLSN, GroupID) FIFO order, bounded
	// by Limit and MaxPhysicalKeys.
	ListColdPendingFinalizes(opts ColdPendingFinalizeListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error)

	// ListColdPendingFinalizesByScope returns live pending-finalize entries ('x')
	// matching opts.Scope in ascending (EnqueueLSN, GroupID) FIFO order, using
	// the 17-byte ('x' + Scope.L4) Bloom prefix and filtering exact L1..L3,
	// bounded by Limit and MaxPhysicalKeys.
	ListColdPendingFinalizesByScope(opts ColdPendingFinalizeScopeListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error)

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

	// FinalizeSnapshotFile unconditionally verifies the Castagnoli CRC32C of
	// file name against expectedChecksum (removing corrupt files; 0 matches
	// only empty files), fsyncs and finalizes snapshot file name in the active
	// install staging area, creating an empty file if name received no
	// WriteSnapshotChunk calls (e.g. 0-byte Pebble markers and log files).
	FinalizeSnapshotFile(name string, expectedChecksum uint32) error

	// CommitSnapshotInstall atomically swaps the staged snapshot into place and
	// reopens the index from the installed files.
	CommitSnapshotInstall() error

	// AbortSnapshotInstall discards any staged snapshot install state.
	AbortSnapshotInstall() error

	// Close releases all index resources and cleans up any active pins or
	// staging directories. Safe to call multiple times.
	Close() error
}

// twoPhaseColdIndex is an optional extension of ColdIndex implemented by
// PebbleColdIndex that splits snapshot pinning into a fast hard-link checkpoint
// phase (BeginPinSnapshot) and an off-lock CRC32C checksumming phase
// (FinishPinSnapshot) so callers can release coldGateMu and reclaim locks
// before hashing SST files.
type twoPhaseColdIndex interface {
	BeginPinSnapshot() (pinID uint64, err error)
	FinishPinSnapshot(pinID uint64) (files []ColdIndexSnapshotFile, unpin func(), err error)
	AbortPendingPin(pinID uint64)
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
		b.EvictedReadyPtrCount < 0 || b.EvictedShallowPtrCount < 0 || b.EvictedShallowItemCount < 0 ||
		b.EvictedRunCount < 0 || b.EvictedRunItemCount < 0 || b.EvictedRunFOECount < 0 ||
		b.EvictedRunUnfinalizedCount < 0 || b.EvictedSingletonLockCount < 0 || b.EvictedPendingFinCount < 0 {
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
	if b.EvictedRunFOECount > b.EvictedRunCount ||
		b.EvictedRunUnfinalizedCount > b.EvictedRunFOECount ||
		b.EvictedSingletonLockCount > b.EvictedRunCount {
		return false
	}
	var zeroDigest [16]byte
	if b.EvictedRunCount == 0 && (b.EvictedRunItemCount != 0 || b.EvictedRunFOECount != 0 ||
		b.EvictedRunUnfinalizedCount != 0 || b.EvictedSingletonLockCount != 0 ||
		b.EvictedRunDigest != zeroDigest) {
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
		len(b.RetireReadyScopeKeys) == 0 &&
		len(b.Runs) == 0 &&
		len(b.UpdateRuns) == 0 &&
		len(b.RetireRuns) == 0 &&
		len(b.PendingFinalizes) == 0 &&
		len(b.RetirePendingFinalizes) == 0
}

func cloneColdRunMeta(r ColdRunMeta) ColdRunMeta {
	if len(r.Items) > 0 {
		items := make([]ColdRunItem, len(r.Items))
		copy(items, r.Items)
		r.Items = items
	} else {
		r.Items = nil
	}
	return r
}

// validateColdRunMeta validates all run metadata invariants and returns a
// canonicalized copy with Items sorted in strictly ascending ItemIDHash order.
func validateColdRunMeta(r *ColdRunMeta, sentinel error) (ColdRunMeta, error) {
	var zero16 [16]byte
	var zeroItem queue.ItemKey
	var zeroPtr coldqueue.PointerHash

	if r.GroupID == zero16 {
		return ColdRunMeta{}, fmt.Errorf("statestore/queue: cold run GroupID must be non-zero: %w", sentinel)
	}
	if r.Scope.L4 == zero16 {
		return ColdRunMeta{}, fmt.Errorf("statestore/queue: cold run Scope.L4 must be non-zero: %w", sentinel)
	}
	if len(r.Items) > MaxEvictableRunItems {
		return ColdRunMeta{}, fmt.Errorf("statestore/queue: cold run item count %d exceeds max %d: %w", len(r.Items), MaxEvictableRunItems, sentinel)
	}
	if r.NormalJobs != uint32(len(r.Items)) {
		return ColdRunMeta{}, fmt.Errorf("statestore/queue: cold run NormalJobs %d != len(Items) %d: %w", r.NormalJobs, len(r.Items), sentinel)
	}
	if !r.HasSingleton && r.SingletonKey != zero16 {
		return ColdRunMeta{}, fmt.Errorf("statestore/queue: cold run non-zero SingletonKey with !HasSingleton: %w", sentinel)
	}
	if r.Finalizing {
		if r.HasSingleton || !r.FinalizeOnEmpty || r.NormalJobs != 0 || len(r.Items) != 0 || !r.PendingFinalize || r.PendingFinLSN == 0 {
			return ColdRunMeta{}, fmt.Errorf("statestore/queue: invalid finalizing cold run invariants: %w", sentinel)
		}
	} else {
		if r.NormalJobs == 0 || r.PendingFinalize || r.PendingFinLSN != 0 || r.SawEnqueueWhileFinalizing {
			return ColdRunMeta{}, fmt.Errorf("statestore/queue: invalid non-finalizing cold run invariants: %w", sentinel)
		}
	}

	out := cloneColdRunMeta(*r)
	for i := range out.Items {
		if out.Items[i].ItemIDHash == zeroItem {
			return ColdRunMeta{}, fmt.Errorf("statestore/queue: cold run item %d has zero ItemIDHash: %w", i, sentinel)
		}
		if out.Items[i].PointerHash == zeroPtr {
			return ColdRunMeta{}, fmt.Errorf("statestore/queue: cold run item %d has zero PointerHash: %w", i, sentinel)
		}
	}
	if len(out.Items) > 1 {
		// Sort in canonical ascending ItemIDHash order (insertion sort for small slices, standard sort otherwise).
		sorted := true
		for i := 1; i < len(out.Items); i++ {
			c := out.Items[i-1].ItemIDHash.Compare(out.Items[i].ItemIDHash)
			if c == 0 {
				return ColdRunMeta{}, fmt.Errorf("statestore/queue: duplicate ItemIDHash in cold run: %w", sentinel)
			}
			if c > 0 {
				sorted = false
				break
			}
		}
		if !sorted {
			sortColdRunItems(out.Items)
			for i := 1; i < len(out.Items); i++ {
				if out.Items[i-1].ItemIDHash == out.Items[i].ItemIDHash {
					return ColdRunMeta{}, fmt.Errorf("statestore/queue: duplicate ItemIDHash in cold run: %w", sentinel)
				}
			}
		}
	}
	return out, nil
}

func sortColdRunItems(items []ColdRunItem) {
	// Heapsort/quicksort via simple insertion + shell or standard slices.SortFunc?
	// Keep cold_index.go imports minimal; insertion/shell sort or sort package.
	for gap := len(items) / 2; gap > 0; gap /= 2 {
		for i := gap; i < len(items); i++ {
			cur := items[i]
			j := i
			for j >= gap && cur.ItemIDHash.Less(items[j-gap].ItemIDHash) {
				items[j] = items[j-gap]
				j -= gap
			}
			items[j] = cur
		}
	}
}

func validateColdPendingFinalize(pf *ColdPendingFinalize, sentinel error) error {
	var zero16 [16]byte
	if pf.EnqueueLSN == 0 {
		return fmt.Errorf("statestore/queue: pending finalize EnqueueLSN must be > 0: %w", sentinel)
	}
	if pf.GroupID == zero16 {
		return fmt.Errorf("statestore/queue: pending finalize GroupID must be non-zero: %w", sentinel)
	}
	if pf.Scope.L4 == zero16 {
		return fmt.Errorf("statestore/queue: pending finalize Scope.L4 must be non-zero: %w", sentinel)
	}
	return nil
}

func validateColdPendingFinalizeKey(pk *ColdPendingFinalizeKey) error {
	var zero16 [16]byte
	if pk.EnqueueLSN == 0 {
		return fmt.Errorf("statestore/queue: pending finalize key EnqueueLSN must be > 0: %w", ErrColdIndexInvalidArg)
	}
	if pk.GroupID == zero16 {
		return fmt.Errorf("statestore/queue: pending finalize key GroupID must be non-zero: %w", ErrColdIndexInvalidArg)
	}
	return nil
}

func validateColdRunByPointerListOptions(opts *ColdRunByPointerListOptions) error {
	if opts.HasEpochCursor && (!opts.HasCursor || opts.BeforeEpoch == 0) {
		return fmt.Errorf("statestore/queue: ListColdRunsByPointer HasEpochCursor requires HasCursor and BeforeEpoch > 0: %w", ErrColdIndexInvalidArg)
	}
	if opts.Limit <= 0 {
		return fmt.Errorf("statestore/queue: ListColdRunsByPointer limit %d must be > 0: %w", opts.Limit, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateColdRunByScopeTSListOptions(opts *ColdRunByScopeTSListOptions) error {
	if opts.HasEpochCursor && (!opts.HasCursor || opts.BeforeEpoch == 0) {
		return fmt.Errorf("statestore/queue: ListColdRunsByScopeTS HasEpochCursor requires HasCursor and BeforeEpoch > 0: %w", ErrColdIndexInvalidArg)
	}
	if opts.Limit <= 0 {
		return fmt.Errorf("statestore/queue: ListColdRunsByScopeTS limit %d must be > 0: %w", opts.Limit, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateColdRunListAllOptions(opts *ColdRunListAllOptions) error {
	if opts.HasEpochCursor && (!opts.HasCursor || opts.BeforeEpoch == 0) {
		return fmt.Errorf("statestore/queue: ListColdRunsAll HasEpochCursor requires HasCursor and BeforeEpoch > 0: %w", ErrColdIndexInvalidArg)
	}
	if opts.Limit <= 0 {
		return fmt.Errorf("statestore/queue: ListColdRunsAll limit %d must be > 0: %w", opts.Limit, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateColdPendingFinalizeListOptions(opts *ColdPendingFinalizeListOptions) error {
	if opts.HasEpochCursor && (!opts.HasCursor || opts.BeforeEpoch == 0) {
		return fmt.Errorf("statestore/queue: ListColdPendingFinalizes HasEpochCursor requires HasCursor and BeforeEpoch > 0: %w", ErrColdIndexInvalidArg)
	}
	if opts.Limit <= 0 {
		return fmt.Errorf("statestore/queue: ListColdPendingFinalizes limit %d must be > 0: %w", opts.Limit, ErrColdIndexInvalidArg)
	}
	return nil
}

func validateColdPendingFinalizeScopeListOptions(opts *ColdPendingFinalizeScopeListOptions) error {
	var zero16 [16]byte
	if opts.Scope.L4 == zero16 {
		return fmt.Errorf("statestore/queue: ListColdPendingFinalizesByScope Scope.L4 must be non-zero: %w", ErrColdIndexInvalidArg)
	}
	if opts.HasEpochCursor && (!opts.HasCursor || opts.BeforeEpoch == 0) {
		return fmt.Errorf("statestore/queue: ListColdPendingFinalizesByScope HasEpochCursor requires HasCursor and BeforeEpoch > 0: %w", ErrColdIndexInvalidArg)
	}
	if opts.Limit <= 0 {
		return fmt.Errorf("statestore/queue: ListColdPendingFinalizesByScope limit %d must be > 0: %w", opts.Limit, ErrColdIndexInvalidArg)
	}
	return nil
}

func compareRunScopeTSSlot(aTS int64, aGID [16]byte, bTS int64, bGID [16]byte) int {
	if aTS < bTS {
		return -1
	}
	if aTS > bTS {
		return 1
	}
	return bytes.Compare(aGID[:], bGID[:])
}

func comparePendingFinSlot(aLSN uint64, aGID [16]byte, bLSN uint64, bGID [16]byte) int {
	if aLSN < bLSN {
		return -1
	}
	if aLSN > bLSN {
		return 1
	}
	return bytes.Compare(aGID[:], bGID[:])
}

func comparePendingFinScopeSlot(aAt int64, aItem queue.ItemKey, aLSN uint64, bAt int64, bItem queue.ItemKey, bLSN uint64) int {
	if aAt < bAt {
		return -1
	}
	if aAt > bAt {
		return 1
	}
	if c := bytes.Compare(aItem[:], bItem[:]); c != 0 {
		return c
	}
	if aLSN < bLSN {
		return -1
	}
	if aLSN > bLSN {
		return 1
	}
	return 0
}

// coldRunBatchPlan contains the validated, resolved, collision-free writes and
// retirements across the seven run/pending-finalize key families ('t', 'l',
// 'u', 'v', 'w', 'f', 'k') for one WriteSpillBatch call.
type coldRunBatchPlan struct {
	liveRuns       []ColdRunMeta // from batch.Runs and batch.UpdateRuns
	retireRuns     [][16]byte    // from batch.RetireRuns
	liveLocks      []coldRunLiveLock
	retireLocks    []ColdSingletonLockKey
	liveItems      []coldRunLiveItem
	retireItems    []queue.ItemKey
	livePtrs       []ColdRunPtrKey
	retirePtrs     []ColdRunPtrKey
	liveScopeTS    []ColdRunScopeTSKey
	retireScopeTS  []ColdRunScopeTSKey
	livePendingFin []ColdPendingFinalize
	retirePending  []ColdPendingFinalizeKey
}

type coldRunLiveLock struct {
	Key     ColdSingletonLockKey
	GroupID [16]byte
}

type coldRunLiveItem struct {
	ItemIDHash queue.ItemKey
	GroupID    [16]byte
}

// validateColdRunUpdateShrinkOnly verifies the strict shrink-only invariants
// between old (from RunView) and next (canonicalized u.New), and returns the
// exact secondary keys to retire.
func validateColdRunUpdateShrinkOnly(old *ColdRunMeta, next *ColdRunMeta) (
	retireLock bool,
	retireItems []queue.ItemKey,
	retirePtrs []coldqueue.PointerHash,
	retireScopeTS bool,
	err error,
) {
	if old.Finalizing {
		return false, nil, nil, false, fmt.Errorf("statestore/queue: cannot shrink-update an already finalizing cold run: %w", ErrColdIndexInvalidArg)
	}
	if next.Scope != old.Scope {
		return false, nil, nil, false, fmt.Errorf("statestore/queue: cold run update cannot change Scope: %w", ErrColdIndexInvalidArg)
	}
	if next.SawEnqueueWhileFinalizing {
		return false, nil, nil, false, fmt.Errorf("statestore/queue: shrink-only cold run update cannot set SawEnqueueWhileFinalizing: %w", ErrColdIndexInvalidArg)
	}
	if next.FinalizeOnEmpty != old.FinalizeOnEmpty {
		return false, nil, nil, false, fmt.Errorf("statestore/queue: cold run update cannot change FinalizeOnEmpty: %w", ErrColdIndexInvalidArg)
	}
	if next.Finalizing {
		if !old.FinalizeOnEmpty || len(next.Items) != 0 || next.HasSingleton {
			return false, nil, nil, false, fmt.Errorf("statestore/queue: invalid finalizing cold run update: %w", ErrColdIndexInvalidArg)
		}
	} else {
		if len(next.Items) >= len(old.Items) {
			return false, nil, nil, false, fmt.Errorf("statestore/queue: cold run update must strictly shrink item count (%d -> %d): %w", len(old.Items), len(next.Items), ErrColdIndexInvalidArg)
		}
		if next.HasSingleton != old.HasSingleton || next.SingletonKey != old.SingletonKey {
			return false, nil, nil, false, fmt.Errorf("statestore/queue: non-finalizing cold run update cannot alter singleton lock: %w", ErrColdIndexInvalidArg)
		}
	}

	// Both old.Items and next.Items are strictly sorted ascending by ItemIDHash.
	// Merge-walk in O(|old| + |next|) to verify next is a strict subset with
	// identical PointerHash values and derive exact retired items and pointer counts.
	oldPtrCounts := make(map[coldqueue.PointerHash]int, len(old.Items))
	newPtrCounts := make(map[coldqueue.PointerHash]int, len(next.Items))
	i, j := 0, 0
	for i < len(old.Items) && j < len(next.Items) {
		c := old.Items[i].ItemIDHash.Compare(next.Items[j].ItemIDHash)
		switch {
		case c == 0:
			if old.Items[i].PointerHash != next.Items[j].PointerHash {
				return false, nil, nil, false, fmt.Errorf("statestore/queue: cold run update cannot change item PointerHash: %w", ErrColdIndexInvalidArg)
			}
			oldPtrCounts[old.Items[i].PointerHash]++
			newPtrCounts[next.Items[j].PointerHash]++
			i++
			j++
		case c < 0:
			oldPtrCounts[old.Items[i].PointerHash]++
			retireItems = append(retireItems, old.Items[i].ItemIDHash)
			i++
		default:
			return false, nil, nil, false, fmt.Errorf("statestore/queue: cold run update cannot add new item: %w", ErrColdIndexInvalidArg)
		}
	}
	if j < len(next.Items) {
		return false, nil, nil, false, fmt.Errorf("statestore/queue: cold run update cannot add new item: %w", ErrColdIndexInvalidArg)
	}
	for ; i < len(old.Items); i++ {
		oldPtrCounts[old.Items[i].PointerHash]++
		retireItems = append(retireItems, old.Items[i].ItemIDHash)
	}

	// Derive exact 'v' retirements: retire ptrHash iff old count > 0 && new count == 0.
	// Deduplicate in deterministic order by walking old.Items.
	seenRetiredPtr := make(map[coldqueue.PointerHash]struct{}, len(oldPtrCounts))
	for k := range old.Items {
		ph := old.Items[k].PointerHash
		if newPtrCounts[ph] == 0 {
			if _, dup := seenRetiredPtr[ph]; !dup {
				seenRetiredPtr[ph] = struct{}{}
				retirePtrs = append(retirePtrs, ph)
			}
		}
	}

	retireLock = old.HasSingleton && !next.HasSingleton
	retireScopeTS = !old.Finalizing && next.Finalizing
	return retireLock, retireItems, retirePtrs, retireScopeTS, nil
}

type coldRunViewLookup struct {
	getRun                 func(groupID [16]byte) (ColdRunMeta, bool, error)
	getLock                func(scopeL4, keyHash [16]byte) ([16]byte, bool, error)
	getRunByItem           func(itemKey queue.ItemKey) ([16]byte, bool, error)
	getFinByItem           func(itemKey queue.ItemKey) (ColdPendingFinalize, bool, error)
	hasInterveningRun      func(groupID [16]byte, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error)
	hasInterveningLock     func(key ColdSingletonLockKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error)
	hasInterveningItem     func(itemKey queue.ItemKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error)
	hasInterveningPtr      func(key ColdRunPtrKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error)
	hasInterveningScopeTS  func(key ColdRunScopeTSKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error)
	hasInterveningFin      func(key coldPendingFinSlotKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error)
	hasInterveningFinItem  func(itemKey queue.ItemKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error)
	hasInterveningFinScope func(key coldPendingFinScopeKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error)
}

// buildColdRunBatchPlan validates stateless inputs, checks RunView MVCC and
// ownership fences, derives all secondary writes/retirements, and rejects any
// intra-batch key collisions across 't', 'l', 'u', 'v', 'w', 'f', and 'k'.
func buildColdRunBatchPlan(spillEpoch, maxWrittenEpoch uint64, batch *ColdSpillBatch, view coldRunViewLookup) (*coldRunBatchPlan, error) {
	if len(batch.Runs) == 0 && len(batch.UpdateRuns) == 0 && len(batch.RetireRuns) == 0 &&
		len(batch.PendingFinalizes) == 0 && len(batch.RetirePendingFinalizes) == 0 {
		return nil, nil
	}
	if batch.RunView.MaxValidEpoch == 0 {
		if len(batch.UpdateRuns) > 0 || len(batch.RetireRuns) > 0 || len(batch.RetirePendingFinalizes) > 0 {
			return nil, fmt.Errorf("statestore/queue: ColdSpillBatch run updates and retirements require RunView.MaxValidEpoch > 0: %w", ErrColdIndexInvalidArg)
		}
		if maxWrittenEpoch > 0 && (len(batch.Runs) > 0 || len(batch.PendingFinalizes) > 0) {
			return nil, fmt.Errorf("statestore/queue: ColdSpillBatch run and pending-finalize writes on non-empty index require RunView.MaxValidEpoch > 0: %w", ErrColdIndexInvalidArg)
		}
	}
	if batch.RunView.MaxValidEpoch > 0 && spillEpoch <= batch.RunView.MaxValidEpoch {
		return nil, fmt.Errorf("statestore/queue: ColdSpillBatch spillEpoch %d must be > RunView.MaxValidEpoch %d: %w", spillEpoch, batch.RunView.MaxValidEpoch, ErrColdIndexInvalidArg)
	}

	plan := &coldRunBatchPlan{}
	hasView := batch.RunView.MaxValidEpoch > 0

	// Track every physical logical key touched in this batch across all 7 prefixes
	// to reject any intra-batch collision (live+live, live+retire, retire+retire).
	seenT := make(map[[16]byte]struct{}, len(batch.Runs)+len(batch.UpdateRuns)+len(batch.RetireRuns))
	seenL := make(map[ColdSingletonLockKey]struct{})
	seenU := make(map[queue.ItemKey]struct{})
	seenV := make(map[ColdRunPtrKey]struct{})
	seenW := make(map[ColdRunScopeTSKey]struct{})
	seenF := make(map[coldPendingFinSlotKey]struct{}, len(batch.PendingFinalizes)+len(batch.RetirePendingFinalizes))
	seenK := make(map[queue.ItemKey]struct{}, len(batch.PendingFinalizes)+len(batch.RetirePendingFinalizes))

	// 1. New evicted runs (batch.Runs).
	for i := range batch.Runs {
		r, err := validateColdRunMeta(&batch.Runs[i], ErrColdIndexInvalidArg)
		if err != nil {
			return nil, err
		}
		if _, dup := seenT[r.GroupID]; dup {
			return nil, fmt.Errorf("statestore/queue: ColdSpillBatch duplicate run GroupID: %w", ErrColdIndexInvalidArg)
		}
		seenT[r.GroupID] = struct{}{}
		if hasView {
			_, exists, err := view.getRun(r.GroupID)
			if err != nil {
				return nil, err
			}
			if exists {
				return nil, fmt.Errorf("statestore/queue: cold run already exists in view: %w", ErrColdIndexStaleEpoch)
			}
		}
		plan.liveRuns = append(plan.liveRuns, r)

		if r.HasSingleton {
			lk := ColdSingletonLockKey{ScopeL4: r.Scope.L4, KeyHash: r.SingletonKey}
			if _, dup := seenL[lk]; dup {
				return nil, fmt.Errorf("statestore/queue: ColdSpillBatch duplicate singleton lock key: %w", ErrColdIndexInvalidArg)
			}
			seenL[lk] = struct{}{}
			if hasView {
				owner, ok, err := view.getLock(lk.ScopeL4, lk.KeyHash)
				if err != nil {
					return nil, err
				}
				if ok && owner != r.GroupID {
					return nil, fmt.Errorf("statestore/queue: singleton lock owned by different run: %w", ErrColdIndexStaleEpoch)
				}
			}
			plan.liveLocks = append(plan.liveLocks, coldRunLiveLock{Key: lk, GroupID: r.GroupID})
		}

		seenPtrInRun := make(map[coldqueue.PointerHash]struct{}, len(r.Items))
		for j := range r.Items {
			it := r.Items[j]
			if _, dup := seenU[it.ItemIDHash]; dup {
				return nil, fmt.Errorf("statestore/queue: ColdSpillBatch duplicate run item key: %w", ErrColdIndexInvalidArg)
			}
			seenU[it.ItemIDHash] = struct{}{}
			if hasView {
				owner, ok, err := view.getRunByItem(it.ItemIDHash)
				if err != nil {
					return nil, err
				}
				if ok && owner != r.GroupID {
					return nil, fmt.Errorf("statestore/queue: run item owned by different run: %w", ErrColdIndexStaleEpoch)
				}
			}
			plan.liveItems = append(plan.liveItems, coldRunLiveItem{ItemIDHash: it.ItemIDHash, GroupID: r.GroupID})

			if _, dupPtr := seenPtrInRun[it.PointerHash]; !dupPtr {
				seenPtrInRun[it.PointerHash] = struct{}{}
				vk := ColdRunPtrKey{PointerHash: it.PointerHash, GroupID: r.GroupID}
				if _, dup := seenV[vk]; dup {
					return nil, fmt.Errorf("statestore/queue: ColdSpillBatch duplicate run pointer key: %w", ErrColdIndexInvalidArg)
				}
				seenV[vk] = struct{}{}
				plan.livePtrs = append(plan.livePtrs, vk)
			}
		}

		if !r.Finalizing && r.NormalJobs > 0 {
			wk := ColdRunScopeTSKey{
				ScopeL4: r.Scope.L4,
				GroupTS: coldqueue.GroupTimestampMS(r.GroupID),
				GroupID: r.GroupID,
			}
			if _, dup := seenW[wk]; dup {
				return nil, fmt.Errorf("statestore/queue: ColdSpillBatch duplicate run scope-ts key: %w", ErrColdIndexInvalidArg)
			}
			seenW[wk] = struct{}{}
			plan.liveScopeTS = append(plan.liveScopeTS, wk)
		}
	}

	// 2. Shrink-only updates (batch.UpdateRuns).
	for i := range batch.UpdateRuns {
		u := &batch.UpdateRuns[i]
		if u.ExpectedPriorEpoch == 0 {
			return nil, fmt.Errorf("statestore/queue: ColdRunUpdate ExpectedPriorEpoch must be > 0: %w", ErrColdIndexInvalidArg)
		}
		next, err := validateColdRunMeta(&u.New, ErrColdIndexInvalidArg)
		if err != nil {
			return nil, err
		}
		if _, dup := seenT[next.GroupID]; dup {
			return nil, fmt.Errorf("statestore/queue: ColdSpillBatch duplicate/colliding run GroupID: %w", ErrColdIndexInvalidArg)
		}
		seenT[next.GroupID] = struct{}{}

		old, ok, err := view.getRun(next.GroupID)
		if err != nil {
			return nil, err
		}
		if !ok || old.SpillEpoch != u.ExpectedPriorEpoch {
			return nil, fmt.Errorf("statestore/queue: cold run update expected prior epoch %d: %w", u.ExpectedPriorEpoch, ErrColdIndexStaleEpoch)
		}

		retireLock, retireItems, retirePtrs, retireScopeTS, err := validateColdRunUpdateShrinkOnly(&old, &next)
		if err != nil {
			return nil, err
		}

		plan.liveRuns = append(plan.liveRuns, next)

		if retireLock {
			lk := ColdSingletonLockKey{ScopeL4: old.Scope.L4, KeyHash: old.SingletonKey}
			if _, dup := seenL[lk]; dup {
				return nil, fmt.Errorf("statestore/queue: ColdSpillBatch singleton lock collision: %w", ErrColdIndexInvalidArg)
			}
			seenL[lk] = struct{}{}
			owner, lOK, err := view.getLock(lk.ScopeL4, lk.KeyHash)
			if err != nil {
				return nil, err
			}
			if !lOK || owner != old.GroupID {
				return nil, fmt.Errorf("statestore/queue: singleton lock owner mismatch on run update: %w", ErrColdIndexStaleEpoch)
			}
			plan.retireLocks = append(plan.retireLocks, lk)
		}

		for _, itemKey := range retireItems {
			if _, dup := seenU[itemKey]; dup {
				return nil, fmt.Errorf("statestore/queue: ColdSpillBatch run item collision: %w", ErrColdIndexInvalidArg)
			}
			seenU[itemKey] = struct{}{}
			owner, uOK, err := view.getRunByItem(itemKey)
			if err != nil {
				return nil, err
			}
			if !uOK || owner != old.GroupID {
				return nil, fmt.Errorf("statestore/queue: run item owner mismatch on run update: %w", ErrColdIndexStaleEpoch)
			}
			plan.retireItems = append(plan.retireItems, itemKey)
		}

		for _, ph := range retirePtrs {
			vk := ColdRunPtrKey{PointerHash: ph, GroupID: old.GroupID}
			if _, dup := seenV[vk]; dup {
				return nil, fmt.Errorf("statestore/queue: ColdSpillBatch run pointer collision: %w", ErrColdIndexInvalidArg)
			}
			seenV[vk] = struct{}{}
			plan.retirePtrs = append(plan.retirePtrs, vk)
		}

		if retireScopeTS {
			wk := ColdRunScopeTSKey{
				ScopeL4: old.Scope.L4,
				GroupTS: coldqueue.GroupTimestampMS(old.GroupID),
				GroupID: old.GroupID,
			}
			if _, dup := seenW[wk]; dup {
				return nil, fmt.Errorf("statestore/queue: ColdSpillBatch run scope-ts collision: %w", ErrColdIndexInvalidArg)
			}
			seenW[wk] = struct{}{}
			plan.retireScopeTS = append(plan.retireScopeTS, wk)
		}
	}

	// 3. MVCC-fenced & owner-fenced retirements (batch.RetireRuns).
	var zero16 [16]byte
	for i := range batch.RetireRuns {
		r := &batch.RetireRuns[i]
		if r.GroupID == zero16 || r.SpillEpoch == 0 {
			return nil, fmt.Errorf("statestore/queue: RetireRuns requires non-zero GroupID and SpillEpoch > 0: %w", ErrColdIndexInvalidArg)
		}
		if _, dup := seenT[r.GroupID]; dup {
			return nil, fmt.Errorf("statestore/queue: ColdSpillBatch duplicate/colliding run GroupID: %w", ErrColdIndexInvalidArg)
		}
		seenT[r.GroupID] = struct{}{}

		old, ok, err := view.getRun(r.GroupID)
		if err != nil {
			return nil, err
		}
		if !ok || old.SpillEpoch != r.SpillEpoch {
			return nil, fmt.Errorf("statestore/queue: cold run retire expected epoch %d: %w", r.SpillEpoch, ErrColdIndexStaleEpoch)
		}

		plan.retireRuns = append(plan.retireRuns, old.GroupID)

		if old.HasSingleton {
			lk := ColdSingletonLockKey{ScopeL4: old.Scope.L4, KeyHash: old.SingletonKey}
			if _, dup := seenL[lk]; dup {
				return nil, fmt.Errorf("statestore/queue: ColdSpillBatch singleton lock collision: %w", ErrColdIndexInvalidArg)
			}
			seenL[lk] = struct{}{}
			owner, lOK, err := view.getLock(lk.ScopeL4, lk.KeyHash)
			if err != nil {
				return nil, err
			}
			if !lOK || owner != old.GroupID {
				return nil, fmt.Errorf("statestore/queue: singleton lock owner mismatch on run retire: %w", ErrColdIndexStaleEpoch)
			}
			plan.retireLocks = append(plan.retireLocks, lk)
		}

		seenPtrInRun := make(map[coldqueue.PointerHash]struct{}, len(old.Items))
		for j := range old.Items {
			it := old.Items[j]
			if _, dup := seenU[it.ItemIDHash]; dup {
				return nil, fmt.Errorf("statestore/queue: ColdSpillBatch run item collision: %w", ErrColdIndexInvalidArg)
			}
			seenU[it.ItemIDHash] = struct{}{}
			owner, uOK, err := view.getRunByItem(it.ItemIDHash)
			if err != nil {
				return nil, err
			}
			if !uOK || owner != old.GroupID {
				return nil, fmt.Errorf("statestore/queue: run item owner mismatch on run retire: %w", ErrColdIndexStaleEpoch)
			}
			plan.retireItems = append(plan.retireItems, it.ItemIDHash)

			if _, dupPtr := seenPtrInRun[it.PointerHash]; !dupPtr {
				seenPtrInRun[it.PointerHash] = struct{}{}
				vk := ColdRunPtrKey{PointerHash: it.PointerHash, GroupID: old.GroupID}
				if _, dup := seenV[vk]; dup {
					return nil, fmt.Errorf("statestore/queue: ColdSpillBatch run pointer collision: %w", ErrColdIndexInvalidArg)
				}
				seenV[vk] = struct{}{}
				plan.retirePtrs = append(plan.retirePtrs, vk)
			}
		}

		if !old.Finalizing && old.NormalJobs > 0 {
			wk := ColdRunScopeTSKey{
				ScopeL4: old.Scope.L4,
				GroupTS: coldqueue.GroupTimestampMS(old.GroupID),
				GroupID: old.GroupID,
			}
			if _, dup := seenW[wk]; dup {
				return nil, fmt.Errorf("statestore/queue: ColdSpillBatch run scope-ts collision: %w", ErrColdIndexInvalidArg)
			}
			seenW[wk] = struct{}{}
			plan.retireScopeTS = append(plan.retireScopeTS, wk)
		}
	}

	// 4. Live pending finalizes ('f' + 'k' + 'x').
	batchPendingFinByGroup := make(map[[16]byte]ColdPendingFinalize, len(batch.PendingFinalizes))
	for i := range batch.PendingFinalizes {
		pf := batch.PendingFinalizes[i]
		if err := validateColdPendingFinalize(&pf, ErrColdIndexInvalidArg); err != nil {
			return nil, err
		}
		fk := coldPendingFinSlotKey{EnqueueLSN: pf.EnqueueLSN, GroupID: pf.GroupID}
		if _, dup := seenF[fk]; dup {
			return nil, fmt.Errorf("statestore/queue: ColdSpillBatch duplicate pending finalize key: %w", ErrColdIndexInvalidArg)
		}
		seenF[fk] = struct{}{}
		finKey := queue.FinalizeItemKey(pf.GroupID)
		if _, dup := seenK[finKey]; dup {
			return nil, fmt.Errorf("statestore/queue: ColdSpillBatch duplicate pending finalize item key: %w", ErrColdIndexInvalidArg)
		}
		seenK[finKey] = struct{}{}
		if hasView {
			_, kOK, err := view.getFinByItem(finKey)
			if err != nil {
				return nil, err
			}
			if kOK {
				return nil, fmt.Errorf("statestore/queue: pending finalize already exists for group: %w", ErrColdIndexStaleEpoch)
			}
		}
		batchPendingFinByGroup[pf.GroupID] = pf
		plan.livePendingFin = append(plan.livePendingFin, pf)
	}

	// 5. Retire pending finalizes ('f' + 'k' + 'x', fenced against RunView).
	retiredPendingFinByGroup := make(map[[16]byte]struct{}, len(batch.RetirePendingFinalizes))
	for i := range batch.RetirePendingFinalizes {
		pk := batch.RetirePendingFinalizes[i]
		if err := validateColdPendingFinalizeKey(&pk); err != nil {
			return nil, err
		}
		if !pk.HasAtMS && pk.AtMS != 0 {
			pk.HasAtMS = true
		}
		fk := coldPendingFinSlotKey{EnqueueLSN: pk.EnqueueLSN, GroupID: pk.GroupID}
		if _, dup := seenF[fk]; dup {
			return nil, fmt.Errorf("statestore/queue: ColdSpillBatch pending finalize live/retire collision: %w", ErrColdIndexInvalidArg)
		}
		seenF[fk] = struct{}{}
		finKey := queue.FinalizeItemKey(pk.GroupID)
		if _, dup := seenK[finKey]; dup {
			return nil, fmt.Errorf("statestore/queue: ColdSpillBatch pending finalize item key collision: %w", ErrColdIndexInvalidArg)
		}
		seenK[finKey] = struct{}{}
		if hasView {
			cur, kOK, err := view.getFinByItem(finKey)
			if err != nil {
				return nil, err
			}
			if kOK {
				if cur.EnqueueLSN != pk.EnqueueLSN || cur.GroupID != pk.GroupID {
					return nil, fmt.Errorf("statestore/queue: pending finalize reverse key mismatch: %w", ErrColdIndexStaleEpoch)
				}
				if pk.ScopeL4 == zero16 {
					pk.ScopeL4 = cur.Scope.L4
				} else if pk.ScopeL4 != cur.Scope.L4 {
					return nil, fmt.Errorf("statestore/queue: pending finalize scope mismatch: %w", ErrColdIndexStaleEpoch)
				}
				if !pk.HasAtMS {
					pk.AtMS = cur.AtMS
					pk.HasAtMS = true
				} else if pk.AtMS != cur.AtMS {
					return nil, fmt.Errorf("statestore/queue: pending finalize AtMS mismatch: %w", ErrColdIndexStaleEpoch)
				}
			}
		}
		retiredPendingFinByGroup[pk.GroupID] = struct{}{}
		plan.retirePending = append(plan.retirePending, pk)
	}

	// 6. Validate Finalizing + PendingFinalize runs pair with a matching 'f'/'k' record.
	var viewPairedFinItemKeys []queue.ItemKey
	for i := range len(batch.Runs) {
		r := &plan.liveRuns[i]
		if !r.Finalizing || !r.PendingFinalize {
			continue
		}
		if pf, ok := batchPendingFinByGroup[r.GroupID]; ok {
			if pf.GroupID != r.GroupID || pf.EnqueueLSN != r.PendingFinLSN || pf.Scope != r.Scope {
				return nil, fmt.Errorf("statestore/queue: finalizing cold run pending finalize mismatch: %w", ErrColdIndexInvalidArg)
			}
			continue
		}
		if !hasView {
			return nil, fmt.Errorf("statestore/queue: finalizing cold run requires matching PendingFinalizes record: %w", ErrColdIndexInvalidArg)
		}
		if _, retiring := retiredPendingFinByGroup[r.GroupID]; retiring {
			return nil, fmt.Errorf("statestore/queue: finalizing cold run cannot pair with retired pending finalize: %w", ErrColdIndexInvalidArg)
		}
		finKey := queue.FinalizeItemKey(r.GroupID)
		cur, kOK, err := view.getFinByItem(finKey)
		if err != nil {
			return nil, err
		}
		if !kOK || cur.GroupID != r.GroupID || cur.EnqueueLSN != r.PendingFinLSN || cur.Scope != r.Scope {
			return nil, fmt.Errorf("statestore/queue: finalizing cold run missing matching pending finalize record: %w", ErrColdIndexInvalidArg)
		}
		viewPairedFinItemKeys = append(viewPairedFinItemKeys, finKey)
	}
	for i := len(batch.Runs); i < len(plan.liveRuns); i++ {
		next := &plan.liveRuns[i]
		if !next.Finalizing || !next.PendingFinalize {
			continue
		}
		pf, ok := batchPendingFinByGroup[next.GroupID]
		if !ok || pf.GroupID != next.GroupID || pf.EnqueueLSN != next.PendingFinLSN || pf.Scope != next.Scope {
			return nil, fmt.Errorf("statestore/queue: finalizing cold run update requires matching PendingFinalizes record in batch: %w", ErrColdIndexInvalidArg)
		}
	}

	// 7. Fence every affected key against non-aborted intervening versions
	// strictly between RunView.MaxValidEpoch and spillEpoch. Short-circuit O(1)
	// when spillEpoch <= RunView.MaxValidEpoch+1 (no integers strictly between).
	if hasView && spillEpoch > batch.RunView.MaxValidEpoch+1 {
		afterEp := batch.RunView.MaxValidEpoch
		aborted := batch.RunView.Aborted
		for i := range plan.liveRuns {
			if hit, err := view.hasInterveningRun(plan.liveRuns[i].GroupID, afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening cold run version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
		for i := range plan.retireRuns {
			if hit, err := view.hasInterveningRun(plan.retireRuns[i], afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening cold run version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
		for i := range plan.liveLocks {
			if hit, err := view.hasInterveningLock(plan.liveLocks[i].Key, afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening singleton lock version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
		for i := range plan.retireLocks {
			if hit, err := view.hasInterveningLock(plan.retireLocks[i], afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening singleton lock version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
		for i := range plan.liveItems {
			if hit, err := view.hasInterveningItem(plan.liveItems[i].ItemIDHash, afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening run item version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
		for i := range plan.retireItems {
			if hit, err := view.hasInterveningItem(plan.retireItems[i], afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening run item version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
		for i := range plan.livePtrs {
			if hit, err := view.hasInterveningPtr(plan.livePtrs[i], afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening run pointer version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
		for i := range plan.retirePtrs {
			if hit, err := view.hasInterveningPtr(plan.retirePtrs[i], afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening run pointer version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
		for i := range plan.liveScopeTS {
			if hit, err := view.hasInterveningScopeTS(plan.liveScopeTS[i], afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening run scope-ts version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
		for i := range plan.retireScopeTS {
			if hit, err := view.hasInterveningScopeTS(plan.retireScopeTS[i], afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening run scope-ts version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
		for i := range plan.livePendingFin {
			pf := &plan.livePendingFin[i]
			fk := coldPendingFinSlotKey{EnqueueLSN: pf.EnqueueLSN, GroupID: pf.GroupID}
			if hit, err := view.hasInterveningFin(fk, afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening pending finalize version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
			if hit, err := view.hasInterveningFinItem(queue.FinalizeItemKey(pf.GroupID), afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening pending finalize item version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
			xk := coldPendingFinScopeKey{ScopeL4: pf.Scope.L4, AtMS: pf.AtMS, ItemIDHash: queue.FinalizeItemKey(pf.GroupID), EnqueueLSN: pf.EnqueueLSN}
			if hit, err := view.hasInterveningFinScope(xk, afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening pending finalize scope version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
		for i := range plan.retirePending {
			pk := plan.retirePending[i]
			fk := coldPendingFinSlotKey{EnqueueLSN: pk.EnqueueLSN, GroupID: pk.GroupID}
			if hit, err := view.hasInterveningFin(fk, afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening pending finalize version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
			finKey := queue.FinalizeItemKey(pk.GroupID)
			if hit, err := view.hasInterveningFinItem(finKey, afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening pending finalize item version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
			if pk.ScopeL4 != zero16 && pk.HasAtMS {
				xk := coldPendingFinScopeKey{ScopeL4: pk.ScopeL4, AtMS: pk.AtMS, ItemIDHash: finKey, EnqueueLSN: pk.EnqueueLSN}
				if hit, err := view.hasInterveningFinScope(xk, afterEp, spillEpoch, aborted); err != nil {
					return nil, err
				} else if hit {
					return nil, fmt.Errorf("statestore/queue: intervening pending finalize scope version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
				}
			}
		}
		for _, finKey := range viewPairedFinItemKeys {
			if hit, err := view.hasInterveningFinItem(finKey, afterEp, spillEpoch, aborted); err != nil {
				return nil, err
			} else if hit {
				return nil, fmt.Errorf("statestore/queue: intervening paired pending finalize item version in (%d, %d): %w", afterEp, spillEpoch, ErrColdIndexStaleEpoch)
			}
		}
	}

	return plan, nil
}

func validateColdRunDeleteKeys(keys *ColdRunDeleteKeys) error {
	var zero16 [16]byte
	for i := range keys.SingletonLocks {
		if keys.SingletonLocks[i].GroupID == zero16 {
			return fmt.Errorf("statestore/queue: DeleteRunKeys singleton lock GroupID must be non-zero: %w", ErrColdIndexInvalidArg)
		}
	}
	for i := range keys.Items {
		if keys.Items[i].GroupID == zero16 {
			return fmt.Errorf("statestore/queue: DeleteRunKeys item GroupID must be non-zero: %w", ErrColdIndexInvalidArg)
		}
	}
	return nil
}

type singletonLockDeleteTarget struct {
	key         ColdSingletonLockKey
	singleGroup [16]byte
	multiGroups map[[16]byte]struct{}
}

func (t *singletonLockDeleteTarget) matches(gid [16]byte) bool {
	if t.multiGroups != nil {
		_, ok := t.multiGroups[gid]
		return ok
	}
	return gid == t.singleGroup
}

func groupSingletonLockDeleteTargets(keys []ColdSingletonLockDeleteKey) []singletonLockDeleteTarget {
	if len(keys) == 0 {
		return nil
	}
	if len(keys) == 1 {
		return []singletonLockDeleteTarget{{
			key:         ColdSingletonLockKey{ScopeL4: keys[0].ScopeL4, KeyHash: keys[0].KeyHash},
			singleGroup: keys[0].GroupID,
		}}
	}
	out := make([]singletonLockDeleteTarget, 0, len(keys))
	byKey := make(map[ColdSingletonLockKey]int, len(keys))
	for i := range keys {
		lk := ColdSingletonLockKey{ScopeL4: keys[i].ScopeL4, KeyHash: keys[i].KeyHash}
		gid := keys[i].GroupID
		if idx, ok := byKey[lk]; ok {
			t := &out[idx]
			if t.multiGroups == nil {
				if t.singleGroup == gid {
					continue
				}
				t.multiGroups = map[[16]byte]struct{}{
					t.singleGroup: {},
					gid:           {},
				}
			} else {
				t.multiGroups[gid] = struct{}{}
			}
		} else {
			byKey[lk] = len(out)
			out = append(out, singletonLockDeleteTarget{
				key:         lk,
				singleGroup: gid,
			})
		}
	}
	return out
}

type runItemDeleteTarget struct {
	itemKey     queue.ItemKey
	singleGroup [16]byte
	multiGroups map[[16]byte]struct{}
}

func (t *runItemDeleteTarget) matches(gid [16]byte) bool {
	if t.multiGroups != nil {
		_, ok := t.multiGroups[gid]
		return ok
	}
	return gid == t.singleGroup
}

func groupRunItemDeleteTargets(keys []ColdRunItemDeleteKey) []runItemDeleteTarget {
	if len(keys) == 0 {
		return nil
	}
	if len(keys) == 1 {
		return []runItemDeleteTarget{{
			itemKey:     keys[0].ItemIDHash,
			singleGroup: keys[0].GroupID,
		}}
	}
	out := make([]runItemDeleteTarget, 0, len(keys))
	byItem := make(map[queue.ItemKey]int, len(keys))
	for i := range keys {
		ik := keys[i].ItemIDHash
		gid := keys[i].GroupID
		if idx, ok := byItem[ik]; ok {
			t := &out[idx]
			if t.multiGroups == nil {
				if t.singleGroup == gid {
					continue
				}
				t.multiGroups = map[[16]byte]struct{}{
					t.singleGroup: {},
					gid:           {},
				}
			} else {
				t.multiGroups[gid] = struct{}{}
			}
		} else {
			byItem[ik] = len(out)
			out = append(out, runItemDeleteTarget{
				itemKey:     ik,
				singleGroup: gid,
			})
		}
	}
	return out
}

type pendingFinDeleteTarget struct {
	itemKey   queue.ItemKey
	singleLSN uint64
	multiLSNs map[uint64]struct{}
}

func (t *pendingFinDeleteTarget) matches(enqLSN uint64) bool {
	if t.multiLSNs != nil {
		_, ok := t.multiLSNs[enqLSN]
		return ok
	}
	return enqLSN == t.singleLSN
}

func groupPendingFinalizeDeleteTargets(keys []ColdPendingFinalizeKey) []pendingFinDeleteTarget {
	if len(keys) == 0 {
		return nil
	}
	if len(keys) == 1 {
		return []pendingFinDeleteTarget{{
			itemKey:   queue.FinalizeItemKey(keys[0].GroupID),
			singleLSN: keys[0].EnqueueLSN,
		}}
	}
	out := make([]pendingFinDeleteTarget, 0, len(keys))
	byItem := make(map[queue.ItemKey]int, len(keys))
	for i := range keys {
		ik := queue.FinalizeItemKey(keys[i].GroupID)
		lsn := keys[i].EnqueueLSN
		if idx, ok := byItem[ik]; ok {
			t := &out[idx]
			if t.multiLSNs == nil {
				if t.singleLSN == lsn {
					continue
				}
				t.multiLSNs = map[uint64]struct{}{
					t.singleLSN: {},
					lsn:         {},
				}
			} else {
				t.multiLSNs[lsn] = struct{}{}
			}
		} else {
			byItem[ik] = len(out)
			out = append(out, pendingFinDeleteTarget{
				itemKey:   ik,
				singleLSN: lsn,
			})
		}
	}
	return out
}
