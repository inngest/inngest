package queue

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sort"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
)

const (
	// DefaultOverlayBytes is the default overlay memory budget (64 MiB).
	DefaultOverlayBytes int64 = 64 << 20
)

// errMutateStaleSnapshot is an internal sentinel returned via applyOutcome when
// an OpMutateItemByID fenced by ExpectedMutLSN observes a newer item revision
// at commit/apply time, prompting MutateItemByID to retry with a fresh snapshot.
var errMutateStaleSnapshot = errors.New("statestore/queue: stale mutate snapshot")

// coldInspectionStore is a local structural interface matching ColdQueueStore's
// optional point-lookup, non-destructive FIFO peek, and FIFO position estimation
// methods so queue/ compiles independently while seamlessly using
// ODirectFIFOWheelStore's inspection API.
type coldInspectionStore interface {
	ReadItemAt(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, itemIDHash uint64, enqueueLSN uint64,
		mutLSN uint64, atMS int64, hint coldqueue.ColdLocHint) (coldqueue.ColdItem, bool, error)
	PeekFIFO(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID,
		fromMS, untilMS int64, maxItems int, isCanceled func(item coldqueue.ColdItem) bool) ([]coldqueue.ColdItem, error)
	EstimatePositionFIFO(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash,
		itemIDHash uint64, enqueueLSN uint64, hint coldqueue.ColdLocHint,
		isCanceled func(item coldqueue.ColdItem) bool) (ahead int64, exact bool, found bool, err error)
}

// TableOptions configures a standalone per-shard queue Table.
type TableOptions struct {
	VShard coldqueue.VShardID
	Log    Log
	Clock  sys.Clock
	// Cold is an optional pluggable ColdQueueStore for >K_hot backlogs and >60s
	// future jobs. When nil, the Table runs purely in off-heap DRAM.
	Cold coldqueue.ColdQueueStore
	// Observer receives synchronous DRAM Ready/Empty/Parked pointer transitions.
	Observer ReadyObserver

	OverlayBytes            int64
	MaxHotDRAMBytes         int64
	ArenaMaxBytes           int64
	MaxKHot                 int
	MinKHot                 int
	L0SlotMaxBytes          int64
	MaxParkTTLMS            int64
	DefaultProvisionalTTLMS int64
	DefaultLeaseTTLMS       int64
	PoisonOnFree            bool
}

type pointerState struct {
	ptr                    PointerKey
	hw                     headWindow
	l0Count                int64
	coldCount              int64
	coldWheelCount         int64 // subset of coldCount residing in 0x12 Cold Wheel (not Cold FIFO)
	inProgCount            int64
	provisionalCount       int64 // subset of inProgCount with Provisional == true
	provisionalHoldUntilMS int64 // max LeaseExpiresAtMS across active provisional leases on ptr
	normPoppedMaxAtMS      int64 // highest AtMS popped from monotonic LaneNormal since last empty
	parked                 bool
	wakeAtMS               int64
	lastUnparkedAtMS       int64
	sequential             bool

	isReady              bool
	lastReadyMinAt       int64
	lastReadyAwaiting    bool
	lastReadyHoldUntilMS int64

	// Lazy per-bucket cardinality & heavy-hitter tracking (pure DRAM; sketch is
	// nil for single-key buckets and cleaned up on maybePrunePointerLocked).
	firstRawKeyHash uint64
	firstKeyCount   uint64
	firstKeySample  []byte
	sketch          *bucketStatsSketch

	// Per-bucket execution time EWMA & rolling 30s completion-rate windows
	// (pure DRAM, 32 bytes; cleaned up on maybePrunePointerLocked).
	hasExecEMA bool
	emaExecMS  float64
	ackWinIdx  int64
	ackWinCur  uint32
	ackWinPrev uint32
	lastAckMS  int64
}

func (ps *pointerState) addProvisionalLocked(expiresAtMS int64) {
	ps.provisionalCount++
	if expiresAtMS > ps.provisionalHoldUntilMS {
		ps.provisionalHoldUntilMS = expiresAtMS
	}
}

func (ps *pointerState) decProvisionalLocked() {
	if ps.provisionalCount > 0 {
		ps.provisionalCount--
	}
	if ps.provisionalCount == 0 {
		ps.provisionalHoldUntilMS = 0
	}
}

func newPointerState(ptr PointerKey) *pointerState {
	return &pointerState{
		ptr:               ptr,
		hw:                newHeadWindow(),
		normPoppedMaxAtMS: emptyColdTailMaxMS,
	}
}

// effectiveNormalWatermarkMS returns a sound lower bound on remaining items in
// LaneNormal. Because Table enforces strictly non-decreasing AtMS on LaneNormal
// appends and FIFO pop order, every remaining item in LaneNormal has
// AtMS >= max(rawWM1, ps.normPoppedMaxAtMS). This prevents stale block-head
// watermarks from partial dedicated-block reads from triggering false
// coldEarlierThanTarget / needRefill loops.
func (ps *pointerState) effectiveNormalWatermarkMS(rawWM1 int64) int64 {
	if rawWM1 == coldqueue.EmptyWatermarkMS {
		return coldqueue.EmptyWatermarkMS
	}
	if ps != nil && ps.normPoppedMaxAtMS != emptyColdTailMaxMS && ps.normPoppedMaxAtMS > rawWM1 {
		return ps.normPoppedMaxAtMS
	}
	return rawWM1
}

func (ps *pointerState) backlog() int64 {
	return int64(ps.hw.Len()) + ps.l0Count + ps.coldCount
}

func (ps *pointerState) minHotOrColdAtMS() (int64, bool) {
	has := false
	var best int64
	if e, ok := ps.hw.PeekMin(); ok {
		best = e.AtMS
		has = true
	}
	if ps.coldCount > ps.coldWheelCount && ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS {
		if !has || ps.hw.coldFloorMS < best {
			best = ps.hw.coldFloorMS
			has = true
		}
	}
	return best, has
}

func (ps *pointerState) canBeReady() bool {
	if ps.parked {
		return false
	}
	if ps.sequential && ps.inProgCount > 0 {
		return false
	}
	return ps.hw.Len() > 0 || (ps.coldCount > ps.coldWheelCount && ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS)
}

type pendingEnqueue struct {
	lsn     uint64
	groupID [16]byte
}

type stripe struct {
	mu              lockrank.Mutex[lockrank.QueueStripe]
	ptrs            map[PointerKey]*pointerState
	pendingEnqueues map[uint64]pendingEnqueue        // ItemIDHash -> staged LSN + GroupID
	pendingClaims   map[uint64]uint64                // ItemIDHash -> staged LSN
	pendingSeqClaim map[PointerKey]uint64            // sequential pointer -> staged LSN
	coldDirtyPtrs   map[coldqueue.PointerHash]struct{} // pointers that may have unpopped dead/mutated cold copies
}

func (st *stripe) markColdDirtyLocked(ptrHash coldqueue.PointerHash) {
	if st.coldDirtyPtrs == nil {
		st.coldDirtyPtrs = make(map[coldqueue.PointerHash]struct{})
	}
	st.coldDirtyPtrs[ptrHash] = struct{}{}
}

type inTransitColdItem struct {
	Pointer PointerKey
	Item    coldqueue.ColdItem
}

type pendingColdOpKind uint8

const (
	coldOpDecLive pendingColdOpKind = iota + 1
	coldOpDropPtr
	coldOpDropGroupTS
)

type poppedDedupKey struct {
	itemIDHash uint64
	enqueueLSN uint64
	mutLSN     uint64
}

type pendingColdOp struct {
	lsn        uint64
	kind       pendingColdOpKind
	itemIDHash uint64
	enqueueLSN uint64
	mutLSN     uint64
	blockID    uint32
	blockEpoch uint64
	count      int32
	ptrHash    coldqueue.PointerHash
	groupScope [16]byte
	startMS    int64
	endMS      int64
}

// Table is the 256-stripe per-shard hot queue engine implementing both
// QueueStore and Committer.
type Table struct {
	vshard   coldqueue.VShardID
	log      Log
	clock    sys.Clock
	cold     coldqueue.ColdQueueStore
	observer ReadyObserver

	overlayBudget    int64
	maxHotDRAMBytes  int64
	maxKHot          int
	minKHot          int
	maxParkTTLMS     int64
	defaultProvTTLMS int64
	defaultLeaseTTL  int64

	arena        *Arena
	l0           *l0Wheel
	inProg       *inProgStore
	seenRing     *seenRing
	scopeCtrl    *scopeControl
	telemetry    *telemetryTracker

	trackerMu     lockrank.Mutex[lockrank.QueueTracker]
	tracker       *groupJobTracker
	tombstones    *tombstoneStore
	inTransitCold map[uint64]inTransitColdItem
	ckptFlushLocs map[coldFlushLocKey]coldqueue.ColdLocHint

	stripes [StripeCount]stripe

	reclaimMu lockrank.Mutex[lockrank.QueueReclaim]
	// coldGateMu serializes non-WAL cold transitions (refill, wheel promotion,
	// spills, and deferred cold block drops) against checkpoint FlushUpTo and
	// WriteCheckpoint so Table.cmu can be released before checkpoint encoding
	// and disk fsyncs while keeping ColdQueueStore state consistent with the
	// captured snapshot.
	// Lock order: QueueReclaim (15) < QueueApply (16) < QueueColdGate (17) < QueueCommit (18).
	coldGateMu lockrank.Mutex[lockrank.QueueColdGate]
	cmu        lockrank.Mutex[lockrank.QueueCommit]
	qmu        lockrank.Mutex[lockrank.QueueOrder]

	// pendingColdOps defers ColdQueueStore block drops/live-item decrements
	// generated under cmu (applyClaimLocked / applyCancel*Locked) so they
	// execute strictly under coldGateMu and ONLY once op.lsn <= persistedCommitLSN.
	pendingColdOps    []pendingColdOp
	hasPendingColdOps atomic.Bool

	// poppedByRefillDedup records items already popped by refillPointerFromCold
	// (whose BlockTable[BlockID].liveItems was already decremented by PopFIFO)
	// that were concurrently canceled/mutated/claimed before refill cleared
	// jobFlagHasColdLoc. Checked in drainPendingColdOpsUpToUnderGateLocked so
	// concurrent coldOpDecLive never double-decrements liveItems.
	// Guarded by coldGateMu.
	poppedByRefillDedup map[poppedDedupKey]int

	overlayHead *overlayRec
	overlayTail *overlayRec
	overlayUsed atomic.Int64

	replDecode   []Mutation
	applyDecode  []Mutation
	lastApplyErr atomic.Pointer[error]

	// applyTelem is guarded by cmu.  applyTelemSpare is guarded by
	// telemetry.mu and is the slice that unlockCommit gives back after a replay.
	applyTelem      []applyTelemetry
	applyTelemSpare []applyTelemetry

	lastLSN            atomic.Uint64
	committed          atomic.Uint64
	persistedCommitLSN atomic.Uint64
	appliedLSN         atomic.Uint64
	checkpointLSN      atomic.Uint64
	restoreGen         atomic.Uint64
	nextLeaseToken     atomic.Uint64

	backlogSize       atomic.Int64
	hotItemCount      atomic.Int64
	l0ItemCount       atomic.Int64
	coldItemCount     atomic.Int64
	inProgCount       atomic.Int64
	readyPointerCount atomic.Int64

	// scavengeDropped counts items that a confirmed scavenge deleted at
	// ScavengeDropLimit since this table opened.  it is not in the checkpoint.
	scavengeDropped atomic.Int64

	closed atomic.Bool
}

// ScavengeDropLimit is the ScavengeCount at which a confirmed scavenge deletes
// the item.  the confirmed scavenge that raises ScavengeCount to this value
// removes the item and records its ID in the idempotency ring for
// MaxSeenRingTTLMS, so an enqueue of the same ID in that window is a duplicate.
// a provisional expiry does not raise ScavengeCount.
const ScavengeDropLimit = 20

var (
	_ QueueStore = (*Table)(nil)
	_ Committer  = (*Table)(nil)
)

// NewTable constructs a standalone per-shard queue Table.
func NewTable(o TableOptions) (*Table, error) {
	if o.Log == nil || o.Clock == nil {
		return nil, fmt.Errorf("statestore/queue: TableOptions requires Log and Clock: %w", ErrInvalidArg)
	}
	if o.OverlayBytes < 0 || o.MaxHotDRAMBytes < 0 || o.MaxKHot < 0 || o.MinKHot < 0 {
		return nil, fmt.Errorf("statestore/queue: negative option value: %w", ErrInvalidArg)
	}
	if o.OverlayBytes == 0 {
		o.OverlayBytes = DefaultOverlayBytes
	}
	if o.MaxHotDRAMBytes == 0 {
		o.MaxHotDRAMBytes = DefaultMaxHotDRAMBytes
	}
	if o.MaxKHot == 0 {
		o.MaxKHot = DefaultMaxKHot
	}
	if o.MinKHot == 0 {
		o.MinKHot = DefaultMinKHot
	}
	if o.MinKHot > o.MaxKHot {
		o.MinKHot = o.MaxKHot
	}
	if o.L0SlotMaxBytes <= 0 {
		o.L0SlotMaxBytes = DefaultL0SlotMaxBytes
	}
	if o.MaxParkTTLMS <= 0 {
		o.MaxParkTTLMS = DefaultMaxParkTTLMS
	}
	if o.DefaultProvisionalTTLMS <= 0 {
		o.DefaultProvisionalTTLMS = DefaultProvisionalTTLMS
	}
	if o.DefaultLeaseTTLMS <= 0 {
		o.DefaultLeaseTTLMS = DefaultLeaseTTLMS
	}

	tracker, err := newGroupJobTracker()
	if err != nil {
		return nil, err
	}
	tombs, err := newTombstoneStore()
	if err != nil {
		_ = tracker.Close()
		return nil, err
	}

	t := &Table{
		vshard:           o.VShard,
		log:              o.Log,
		clock:            o.Clock,
		cold:             o.Cold,
		observer:         o.Observer,
		overlayBudget:    o.OverlayBytes,
		maxHotDRAMBytes:  o.MaxHotDRAMBytes,
		maxKHot:          o.MaxKHot,
		minKHot:          o.MinKHot,
		maxParkTTLMS:     o.MaxParkTTLMS,
		defaultProvTTLMS: o.DefaultProvisionalTTLMS,
		defaultLeaseTTL:  o.DefaultLeaseTTLMS,
		arena:            NewArena(o.ArenaMaxBytes, o.PoisonOnFree),
		l0:               newL0Wheel(o.L0SlotMaxBytes, o.MaxParkTTLMS),
		inProg:           newInProgStore(),
		seenRing:         newSeenRing(),
		scopeCtrl:        newScopeControl(),
		telemetry:        newTelemetryTracker(),
		tracker:          tracker,
		tombstones:       tombs,
		inTransitCold:    make(map[uint64]inTransitColdItem),
	}
	for i := range t.stripes {
		t.stripes[i].ptrs = make(map[PointerKey]*pointerState)
		t.stripes[i].pendingEnqueues = make(map[uint64]pendingEnqueue)
		t.stripes[i].pendingClaims = make(map[uint64]uint64)
		t.stripes[i].pendingSeqClaim = make(map[PointerKey]uint64)
	}
	if obs, ok := o.Cold.(coldqueue.ColdLocObserver); ok {
		obs.SetLocUpdateHandler(o.VShard, t.applyColdLocUpdates)
	}
	return t, nil
}

type coldFlushLocKey struct {
	itemIDHash uint64
	enqueueLSN uint64
	mutLSN     uint64
	isFIFO     bool
}

// applyColdLocUpdates updates tracker ColdLocHints when ColdQueueStore flushes
// RAM staging slabs to 0x11 shared blocks or relocates items across physical
// blocks (wheel cascade/reinsert or defrag compaction). Invoked strictly
// outside QueueCold (s.mu).
func (t *Table) applyColdLocUpdates(updates []coldqueue.ColdLocUpdate) {
	if len(updates) == 0 || t.closed.Load() {
		return
	}
	t.trackerMu.Lock()
	defer t.trackerMu.Unlock()
	if t.closed.Load() {
		return
	}
	for _, u := range updates {
		if u.VShard != t.vshard {
			continue
		}
		isFIFO := u.OwnerKind == coldqueue.SlotOwnerFIFO
		if t.ckptFlushLocs != nil && u.OldBlockID == 0 && u.Hint.Valid {
			t.ckptFlushLocs[coldFlushLocKey{
				itemIDHash: u.ItemIDHash,
				enqueueLSN: u.EnqueueLSN,
				mutLSN:     u.MutLSN,
				isFIFO:     isFIFO,
			}] = u.Hint
		}
		if _, inTransit := t.inTransitCold[u.ItemIDHash]; inTransit {
			continue
		}
		t.tracker.UpdateItem(u.ItemIDHash, func(r *JobRef) {
			if r.StateFlags&jobFlagInCold == 0 || r.StateFlags&jobFlagCanceled != 0 {
				return
			}
			if r.EnqueueLSN != u.EnqueueLSN || r.mutLSN() != u.MutLSN {
				return
			}
			if (r.StateFlags&jobFlagInColdFIFO != 0) != isFIFO {
				return
			}
			if u.OldBlockID != 0 {
				// Relocation from a physical block (wheel cascade or defrag).
				if r.StateFlags&jobFlagHasColdLoc != 0 {
					if r.ColdBlockID != u.OldBlockID || r.ColdBlockEpoch != u.OldBlockEpoch {
						return
					}
				} else if !u.Hint.Valid {
					return
				}
			} else {
				// Flush from RAM staging slab or deferred L0 reinsert: only
				// backfill when the tracker has no block hint yet so a delayed
				// flush notification never overwrites a newer relocation.
				if !u.Hint.Valid || r.StateFlags&jobFlagHasColdLoc != 0 {
					return
				}
			}
			if u.Hint.Valid {
				r.StateFlags |= jobFlagHasColdLoc
				r.ColdBlockID = u.Hint.BlockID
				r.ColdBlockEpoch = u.Hint.BlockEpoch
				r.ColdSlot = u.Hint.SlotOrPage
				r.ColdBlkType = u.Hint.BlockType
			} else {
				r.StateFlags &^= jobFlagHasColdLoc
				r.ColdBlockID = 0
				r.ColdBlockEpoch = 0
				r.ColdSlot = 0
				r.ColdBlkType = 0
			}
		})
	}
}

// SetLastLSN monotonically raises the table's last-seen LSN floor.
func (t *Table) SetLastLSN(lsn uint64) {
	for {
		cur := t.lastLSN.Load()
		if lsn <= cur || t.lastLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

// CheckpointLSN returns the latest durably checkpointed LSN.
func (t *Table) CheckpointLSN() uint64 {
	return t.checkpointLSN.Load()
}

// LastApplyError returns the most recent infrastructure apply error (e.g.
// ErrArenaFull), or nil once a subsequent Apply succeeds or state is restored.
func (t *Table) LastApplyError() error {
	if p := t.lastApplyErr.Load(); p != nil {
		return *p
	}
	return nil
}

func packedItemSize(itemID, ck, payload []byte) int {
	return packedItemHeaderLen + len(itemID) + len(ck) + len(payload)
}

func coldItemMutLSN(ci *coldqueue.ColdItem) uint64 {
	if ci.LastMutLSN > ci.EnqueueLSN {
		return ci.LastMutLSN
	}
	return ci.EnqueueLSN
}

func (t *Table) reserveArenaCapacity(sizes ...int) (int64, error) {
	if n, ok := t.arena.ReservePacked(sizes...); ok {
		return n, nil
	}
	if t.cold != nil {
		t.spillForArenaHeadroom()
		if n, ok := t.arena.ReservePacked(sizes...); ok {
			return n, nil
		}
	}
	return 0, ErrArenaFull
}

func (t *Table) reserveArenaBytes(needed int64) (int64, error) {
	if needed <= 0 {
		return 0, nil
	}
	if n, ok := t.arena.ReserveBytes(needed); ok {
		return n, nil
	}
	if t.cold != nil {
		t.spillForArenaHeadroom()
		if n, ok := t.arena.ReserveBytes(needed); ok {
			return n, nil
		}
	}
	return 0, ErrArenaFull
}

func (t *Table) spillForArenaHeadroom() {
	persistedLSN := t.persistedCommitLSN.Load()
	if t.cold == nil || persistedLSN == 0 {
		return
	}
	kHot := t.minKHot
	if kHot < 1 {
		kHot = 1
	}
	var activePtrs []PointerKey
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if ps.hw.Len() > kHot {
				activePtrs = append(activePtrs, ptr)
			}
		}
		st.mu.Unlock()
	}
	for _, ptr := range activePtrs {
		t.spillPointerUpTo(ptr, kHot, persistedLSN)
	}
	_ = t.spillFutureUpTo(persistedLSN)
}

// AdaptiveKHot returns the current per-pointer HeadWindow capacity given DRAM pressure.
func (t *Table) AdaptiveKHot() int {
	return computeAdaptiveKHot(t.arena.AllocatedBytes(), t.maxHotDRAMBytes, t.minKHot, t.maxKHot)
}

func (t *Table) stripeOf(ptr PointerKey) *stripe {
	return &t.stripes[ptr.StripeIndex()]
}

func (t *Table) getOrCreatePointerLocked(st *stripe, ptr PointerKey) *pointerState {
	ps, ok := st.ptrs[ptr]
	if !ok {
		ps = newPointerState(ptr)
		st.ptrs[ptr] = ps
	}
	return ps
}

// maybePrunePointerLocked removes a completely idle, unparked, non-sequential
// pointer entry from st.ptrs so transient drained pointers do not accumulate
// unboundedly in DRAM. Caller holds st.mu.
func (t *Table) maybePrunePointerLocked(st *stripe, ps *pointerState) bool {
	if ps == nil {
		return false
	}
	if ps.backlog() != 0 || ps.inProgCount != 0 || ps.provisionalCount != 0 || ps.l0Count != 0 || ps.coldCount != 0 {
		return false
	}
	if ps.parked || ps.isReady || ps.sequential {
		return false
	}
	if _, hasPendingSeq := st.pendingSeqClaim[ps.ptr]; hasPendingSeq {
		return false
	}
	delete(st.ptrs, ps.ptr)
	return true
}

func (t *Table) clearPendingAboveLSN(lsn uint64) {
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for id, pe := range st.pendingEnqueues {
			if pe.lsn > lsn {
				delete(st.pendingEnqueues, id)
			}
		}
		for id, sLSN := range st.pendingClaims {
			if sLSN > lsn {
				delete(st.pendingClaims, id)
			}
		}
		for ptr, sLSN := range st.pendingSeqClaim {
			if sLSN > lsn {
				delete(st.pendingSeqClaim, ptr)
			}
		}
		st.mu.Unlock()
	}
}

func (t *Table) updatePointerReadinessLocked(ps *pointerState, events *[]ReadyEvent) {
	if ps.parked || t.scopeCtrl.IsPointerPaused(ps.ptr) {
		if ps.isReady {
			ps.isReady = false
			ps.lastReadyAwaiting = false
			ps.lastReadyHoldUntilMS = 0
			t.readyPointerCount.Add(-1)
		}
		return
	}
	if ps.canBeReady() {
		if minAt, hasMin := ps.minHotOrColdAtMS(); hasMin {
			awaiting := ps.provisionalCount > 0
			holdUntil := ps.provisionalHoldUntilMS
			if !ps.isReady {
				ps.isReady = true
				ps.lastReadyMinAt = minAt
				ps.lastReadyAwaiting = awaiting
				ps.lastReadyHoldUntilMS = holdUntil
				t.readyPointerCount.Add(1)
				if t.observer != nil {
					*events = append(*events, ReadyEvent{
						Kind:             ReadyEventReady,
						Pointer:          ps.ptr,
						MinAtMS:          minAt,
						Count:            ps.backlog(),
						Priority:         t.scopeCtrl.ResolvePriority(ps.ptr),
						ProvisionalCount: ps.provisionalCount,
						AwaitingConfirm:  awaiting,
						HoldUntilMS:      holdUntil,
					})
				}
			} else if minAt != ps.lastReadyMinAt || awaiting != ps.lastReadyAwaiting || holdUntil != ps.lastReadyHoldUntilMS {
				ps.lastReadyMinAt = minAt
				ps.lastReadyAwaiting = awaiting
				ps.lastReadyHoldUntilMS = holdUntil
				if t.observer != nil {
					*events = append(*events, ReadyEvent{
						Kind:             ReadyEventReady,
						Pointer:          ps.ptr,
						MinAtMS:          minAt,
						Count:            ps.backlog(),
						Priority:         t.scopeCtrl.ResolvePriority(ps.ptr),
						ProvisionalCount: ps.provisionalCount,
						AwaitingConfirm:  awaiting,
						HoldUntilMS:      holdUntil,
					})
				}
			}
			return
		}
	}
	if ps.isReady {
		ps.isReady = false
		ps.lastReadyAwaiting = false
		ps.lastReadyHoldUntilMS = 0
		t.readyPointerCount.Add(-1)
		if t.observer != nil {
			*events = append(*events, ReadyEvent{
				Kind:    ReadyEventEmpty,
				Pointer: ps.ptr,
			})
		}
	}
}

func (t *Table) emitEvents(events []ReadyEvent) {
	if t.observer == nil || len(events) == 0 {
		return
	}
	if evo, ok := t.observer.(ReadyEventObserver); ok {
		for _, ev := range events {
			evo.OnReadyEvent(ev)
		}
		return
	}
	for _, ev := range events {
		switch ev.Kind {
		case ReadyEventReady:
			t.observer.OnPointerReady(ev.Pointer, ev.MinAtMS, ev.Count)
		case ReadyEventEmpty:
			t.observer.OnPointerEmpty(ev.Pointer)
		case ReadyEventParked:
			t.observer.OnPointerParked(ev.Pointer, ev.WakeAtMS)
		}
	}
}

// ============================================================================
// Primary QueueStore API
// ============================================================================

func (t *Table) validateEnqueueReq(req *EnqueueReq) (uint64, error) {
	if len(req.ItemID) == 0 || len(req.ItemID) > MaxItemIDBytes {
		return 0, fmt.Errorf("statestore/queue: invalid ItemID length %d: %w", len(req.ItemID), ErrInvalidArg)
	}
	if len(req.ConstraintKeys) > MaxConstraintKeysBytes {
		return 0, fmt.Errorf("statestore/queue: ConstraintKeys too large: %w", ErrInvalidArg)
	}
	if len(req.Payload) > MaxItemPayloadBytes {
		return 0, fmt.Errorf("statestore/queue: Payload too large: %w", ErrInvalidArg)
	}
	return HashItemID(req.ItemID), nil
}

// Enqueue stages and commits one item onto req.Pointer.
func (t *Table) Enqueue(ctx context.Context, req EnqueueReq) (EnqueueResp, error) {
	if t.closed.Load() {
		return EnqueueResp{}, ErrClosed
	}
	itemHash, err := t.validateEnqueueReq(&req)
	if err != nil {
		return EnqueueResp{}, err
	}
	var prioMut Mutation
	hasPrioMut := false
	if req.PriorityHint > 0 {
		level := req.PriorityScopeLevel
		if level == 0 {
			level = ScopeLevelL4
		}
		if !isValidPriorityLevel(level) {
			return EnqueueResp{}, ErrInvalidArg
		}
		sid := scopeIDForLevel(req.Pointer, level)
		var zeroScope [16]byte
		if (level == ScopeLevelPointer || sid != zeroScope) &&
			t.scopeCtrl.NeedsPriorityMutation(level, sid, req.Pointer, req.PriorityHint, req.PriorityVersion, false) {
			prioMut = Mutation{
				Op:              OpSetScopePriority,
				ScopeLevel:      level,
				ScopeID:         sid,
				Pointer:         req.Pointer,
				Priority:        req.PriorityHint,
				PriorityVersion: req.PriorityVersion,
				Explicit:        false,
			}
			hasPrioMut = true
		}
	}

	reservedArena, err := t.reserveArenaCapacity(packedItemSize(req.ItemID, req.ConstraintKeys, req.Payload))
	if err != nil {
		return EnqueueResp{}, err
	}

	nowMS := t.clock.NowMS()
	mut := Mutation{
		Op:             OpEnqueue,
		Pointer:        req.Pointer,
		GroupID:        req.GroupID,
		ItemIDHash:     itemHash,
		ItemID:         req.ItemID,
		ConstraintKeys: req.ConstraintKeys,
		Payload:        req.Payload,
		AtMS:           req.AtMS,
		NowMS:          nowMS,
		Flags:          req.Flags,
		Attempt:        req.Attempt,
		Sequential:     req.Sequential || (req.PointerFlags&PointerFlagSequential != 0),
	}

	var muts []Mutation
	if hasPrioMut {
		muts = []Mutation{prioMut, mut}
	} else {
		muts = []Mutation{mut}
	}

	// Compute observability key hash before preparing the overlay record so
	// applyEnqueueLocked can fold ps.observeRawKeyLocked under st.mu.
	keyHash := observabilityKeyHash(req)

	// Encode mutation BEFORE acquiring stripe or qmu (QueueOrder).
	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		t.arena.ReleaseReserved(reservedArena)
		return EnqueueResp{}, err
	}
	rec.reservedArenaBytes.Store(reservedArena)
	rec.setSingleEnqueueObs(keyHash, req.KeySample)

	st := t.stripeOf(req.Pointer)
	st.mu.Lock()
	// Check committed live state (hot, in-prog, tracker/L0/Cold) BEFORE
	// speculative pendingEnqueues so ExistingGroupID always reflects the
	// committed owning group when present.
	if ps, ok := st.ptrs[req.Pointer]; ok {
		if existing, dup := ps.hw.GetByID(itemHash); dup {
			st.mu.Unlock()
			rec.refs = 1
			t.releaseOverlayRec(rec)
			return EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: existing.GroupID}, ErrDuplicateItem
		}
	}
	if ip, leased := t.inProg.Get(itemHash); leased {
		st.mu.Unlock()
		rec.refs = 1
		t.releaseOverlayRec(rec)
		return EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: ip.GroupID}, ErrDuplicateItem
	}
	t.trackerMu.Lock()
	_, existingGID, tracked := t.tracker.GetByItem(itemHash)
	canceled := false
	if !tracked && t.tombstones.HasAny() {
		if _, ok := t.tombstones.IsGroupCanceled(req.GroupID); ok {
			canceled = true
		} else if _, ok := t.tombstones.IsItemCanceled(itemHash); ok {
			canceled = true
		} else if _, ok := t.tombstones.IsPointerCanceled(req.Pointer.PointerHash()); ok {
			canceled = true
		}
	}
	t.trackerMu.Unlock()
	if tracked {
		st.mu.Unlock()
		rec.refs = 1
		t.releaseOverlayRec(rec)
		return EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: existingGID}, ErrDuplicateItem
	}
	if pe, dup := st.pendingEnqueues[itemHash]; dup {
		st.mu.Unlock()
		rec.refs = 1
		t.releaseOverlayRec(rec)
		return EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: pe.groupID}, ErrDuplicateItem
	}
	// Check post-ack idempotency ring (fast-fail without writing WAL).
	if t.seenRing.Contains(itemHash, msToSec(nowMS)) {
		st.mu.Unlock()
		rec.refs = 1
		t.releaseOverlayRec(rec)
		return EnqueueResp{ItemIDHash: itemHash}, ErrIdempotentDuplicate
	}
	if canceled {
		st.mu.Unlock()
		rec.refs = 1
		t.releaseOverlayRec(rec)
		return EnqueueResp{}, ErrCanceled
	}

	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		st.mu.Unlock()
		return EnqueueResp{}, err
	}
	st.pendingEnqueues[itemHash] = pendingEnqueue{lsn: s.LSN, groupID: req.GroupID}
	st.mu.Unlock()

	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		st.mu.Lock()
		if pe, ok := st.pendingEnqueues[itemHash]; ok && pe.lsn == s.LSN {
			delete(st.pendingEnqueues, itemHash)
		}
		st.mu.Unlock()
		t.releaseOverlayRec(rec)
		return EnqueueResp{}, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return EnqueueResp{ItemIDHash: itemHash, ExistingGroupID: out.existingGroupID}, out.err
	}

	// Update non-replicated DRAM observability sketches & rolling telemetry
	// under the single telemetry leaf mutex (per-bucket observeRawKeyLocked
	// already ran under st.mu inside applyEnqueueLocked).
	t.telemetry.RecordEnqueue(nowMS, req.Pointer, keyHash, req.KeySample)

	// Opportunistic cold spill if HeadWindow exceeded Priority Flood Guard / K_hot
	// and persistedCommitLSN covers older items.
	if t.cold != nil {
		t.maybeSpillPointer(req.Pointer)
	}

	return EnqueueResp{LSN: s.LSN, ItemIDHash: itemHash}, nil
}

// ClaimBatch leases up to req.MaxItems due items from req.Pointer.
// In sequential mode (PointerFlagSequential / req.Sequential), at most 1 item
// may be in-progress at a time for that pointer.
func (t *Table) ClaimBatch(ctx context.Context, req ClaimBatchReq) (ClaimBatchResp, error) {
	if t.closed.Load() {
		return ClaimBatchResp{}, ErrClosed
	}
	if req.MaxItems <= 0 {
		return ClaimBatchResp{}, ErrInvalidArg
	}
	if len(req.ClientID) > MaxClientIDBytes {
		return ClaimBatchResp{}, fmt.Errorf("statestore/queue: ClientID exceeds %d bytes: %w", MaxClientIDBytes, ErrInvalidArg)
	}

	nowMS := t.clock.NowMS()
	horizonMS := nowMS + max(L0ImmediateHorizonMS, req.LookaheadMS)
	claimCutoffMS := nowMS + req.LookaheadMS

	// Fast-fail if any ancestor scope is paused (before doing L0/Cold work).
	st := t.stripeOf(req.Pointer)
	if t.scopeCtrl.IsPointerPaused(req.Pointer) {
		st.mu.Lock()
		var resp ClaimBatchResp
		if ps := st.ptrs[req.Pointer]; ps != nil {
			resp.RemainingCount = ps.backlog()
			if minAt, ok := ps.minHotOrColdAtMS(); ok {
				resp.NextAtMS = minAt
			}
		}
		st.mu.Unlock()
		return resp, nil
	}

	// 1. Promote any due L0 items for this pointer (off QueueOrder).
	// Short-circuit immediately when shard or pointer has 0 L0 items without
	// even acquiring QueueWheel.
	if t.l0ItemCount.Load() > 0 {
		st.mu.Lock()
		hasL0 := false
		if ps := st.ptrs[req.Pointer]; ps != nil && ps.l0Count > 0 {
			hasL0 = true
		}
		st.mu.Unlock()
		if hasL0 {
			t.promoteDueForPointer(req.Pointer, horizonMS)
		}
	}

	// 2. Cold refill runs strictly OFF QueueStripe and QueueOrder locks!
	if t.cold != nil {
		kHot := t.AdaptiveKHot()
		ptrHash := req.Pointer.PointerHash()
		coldWM0 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
		coldWM1 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)
		st.mu.Lock()
		ps := st.ptrs[req.Pointer]
		needRefill := false
		if ps != nil && ps.coldCount > 0 {
			coldMinWM := min(coldWM0, ps.effectiveNormalWatermarkMS(coldWM1))
			floor := min(ps.hw.coldFloorMS, coldMinWM)
			if ps.hw.Len() < kHot/2 || ps.hw.Len() < req.MaxItems {
				needRefill = true
			} else if head, ok := ps.hw.PeekMin(); ok && coldMinWM < head.AtMS {
				needRefill = true
			} else if floor <= claimCutoffMS {
				// Priority Flood Guard: if cold has items at or earlier than the
				// claim cutoff, ensure HeadWindow holds at least req.MaxItems
				// strictly earlier than floor before claiming without refill.
				beforeCold := 0
				ps.hw.ForEach(func(e hotEntry) bool {
					if e.AtMS >= floor {
						return false
					}
					beforeCold++
					return beforeCold < req.MaxItems
				})
				if beforeCold < req.MaxItems {
					needRefill = true
				}
			}
		}
		st.mu.Unlock()
		if needRefill {
			if err := t.refillPointerFromCold(ctx, req.Pointer, kHot, req.MaxItems); err != nil {
				return ClaimBatchResp{}, err
			}
		}
	}

	ttlMS := req.LeaseTTLMS
	if ttlMS <= 0 {
		if req.Provisional {
			ttlMS = t.defaultProvTTLMS
		} else {
			ttlMS = t.defaultLeaseTTL
		}
	}
	leaseExpMS := nowMS + ttlMS

	st.mu.Lock()
	ps := st.ptrs[req.Pointer]
	if ps == nil {
		st.mu.Unlock()
		return ClaimBatchResp{}, nil
	}

	// Re-check scope pause under stripe lock before claiming or staging.
	if t.scopeCtrl.IsPointerPaused(req.Pointer) {
		resp := ClaimBatchResp{RemainingCount: ps.backlog()}
		if minAt, ok := ps.minHotOrColdAtMS(); ok {
			resp.NextAtMS = minAt
		}
		st.mu.Unlock()
		return resp, nil
	}

	// Check bucket parking state.
	needUnpark := false
	lastUnparked := ps.lastUnparkedAtMS
	if ps.parked {
		if nowMS < ps.wakeAtMS {
			resp := ClaimBatchResp{
				RemainingCount: ps.backlog(),
				Parked:         true,
				WakeAtMS:       ps.wakeAtMS,
			}
			st.mu.Unlock()
			return resp, nil
		}
		needUnpark = true
		lastUnparked = nowMS
	}

	seqMode := ps.sequential || req.Sequential
	if seqMode {
		if ps.inProgCount > 0 {
			resp := ClaimBatchResp{RemainingCount: ps.backlog()}
			if minAt, ok := ps.minHotOrColdAtMS(); ok {
				resp.NextAtMS = minAt
			}
			st.mu.Unlock()
			return resp, nil
		}
		if _, busy := st.pendingSeqClaim[req.Pointer]; busy {
			resp := ClaimBatchResp{RemainingCount: ps.backlog()}
			if minAt, ok := ps.minHotOrColdAtMS(); ok {
				resp.NextAtMS = minAt
			}
			st.mu.Unlock()
			return resp, nil
		}
	}

	maxTake := req.MaxItems
	if seqMode && maxTake > 1 {
		maxTake = 1
	}

	due := ps.hw.PeekDue(maxTake, claimCutoffMS, func(id uint64) bool {
		_, pending := st.pendingClaims[id]
		return pending
	}, nil)

	if len(due) == 0 {
		resp := ClaimBatchResp{RemainingCount: ps.backlog()}
		if minAt, ok := ps.minHotOrColdAtMS(); ok {
			resp.NextAtMS = minAt
		}
		st.mu.Unlock()
		return resp, nil
	}

	muts := make([]Mutation, 0, len(due)+1)
	maxBatchWire := overlayMaxPayload / 2
	batchWire := 0
	if needUnpark {
		unparkMut := Mutation{
			Op:                  OpUnparkBucket,
			GroupScope:          req.Pointer.Scope.L4,
			Pointer:             req.Pointer,
			HasPointer:          true,
			ConditionalOnExpiry: true,
			NowMS:               nowMS,
		}
		batchWire += mutationWireLen(&unparkMut)
		muts = append(muts, unparkMut)
	}

	// Exact fixed OpClaim wire overhead (excluding e.EncodedLen which equals
	// idLen(2)+id+ckLen(4)+ck+plLen(4)+pl, and optional ExpectedMutLSN(8)).
	cidLen := min(len(req.ClientID), MaxClientIDBytes)
	baseClaimFixed := 1 + pointerKeyWireLen + 8 + 8 + 8 + 16 + 8 + 1 + 1 + cidLen +
		16 + 8 + 8 + 2 + 4 + 4 + 4
	if req.LookaheadMS != 0 {
		baseClaimFixed += 8
	}

	claimed := make([]ClaimedItem, 0, len(due))
	for _, e := range due {
		estLen := baseClaimFixed + int(e.EncodedLen)
		if e.mutLSN() != 0 {
			estLen += 8
		}
		if len(claimed) > 0 && batchWire+estLen > maxBatchWire {
			break
		}
		idBytes, ckBytes, plBytes, err := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
		if err != nil {
			st.mu.Unlock()
			return ClaimBatchResp{}, err
		}
		tok := t.nextLeaseToken.Add(1)
		sysLat, sojLat := computeClaimLatency(nowMS, e.AtMS, lastUnparked)
		candMut := Mutation{
			Op:                  OpClaim,
			Pointer:             req.Pointer,
			GroupID:             e.GroupID,
			ItemIDHash:          e.ItemIDHash,
			ItemID:              idBytes,
			ConstraintKeys:      ckBytes,
			Payload:             plBytes,
			AtMS:                e.AtMS,
			EnqueueLSN:          e.EnqueueLSN,
			ExpectedMutLSN:      e.mutLSN(),
			LookaheadMS:         req.LookaheadMS,
			Flags:               e.Flags,
			Attempt:             e.Attempt,
			ScavengeCount:       e.ScavengeCount,
			ProvisionalExpiries: e.ProvisionalExpiries,
			LeaseToken:          tok,
			LeaseExpiresAt:      leaseExpMS,
			OwnerID:             req.OwnerID,
			ClientID:            []byte(req.ClientID),
			Provisional:         req.Provisional,
			Sequential:          seqMode,
			NowMS:               nowMS,
		}
		mLen := mutationWireLen(&candMut)
		if len(claimed) > 0 && batchWire+mLen > maxBatchWire {
			break
		}
		batchWire += mLen
		muts = append(muts, candMut)
		claimed = append(claimed, ClaimedItem{
			Pointer:             req.Pointer,
			ItemID:              idBytes,
			ItemIDHash:          e.ItemIDHash,
			GroupID:             e.GroupID,
			AtMS:                e.AtMS,
			EnqueueLSN:          e.EnqueueLSN,
			Flags:               e.Flags,
			ConstraintKeys:      ckBytes,
			Payload:             plBytes,
			LeaseToken:          tok,
			LeaseExpiresAtMS:    leaseExpMS,
			ClientID:            req.ClientID,
			Provisional:         req.Provisional,
			Attempt:             e.Attempt,
			ScavengeCount:       e.ScavengeCount,
			ProvisionalExpiries: e.ProvisionalExpiries,
			SystemLatencyMS:     sysLat,
			SojournLatencyMS:    sojLat,
		})
	}

	// Release QueueStripe BEFORE encoding the WAL batch and buggify yield so
	// large payload serialization and concurrent ParkBucket/ClaimBatch never
	// hold st.mu unnecessarily.
	st.mu.Unlock()

	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		return ClaimBatchResp{}, err
	}
	sim.BuggifyYield("queue.claim.before_stage")

	st.mu.Lock()
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		st.mu.Unlock()
		return ClaimBatchResp{}, err
	}
	for _, c := range claimed {
		st.pendingClaims[c.ItemIDHash] = s.LSN
	}
	if seqMode {
		st.pendingSeqClaim[req.Pointer] = s.LSN
	}
	st.mu.Unlock()

	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		st.mu.Lock()
		for _, c := range claimed {
			if pLSN, ok := st.pendingClaims[c.ItemIDHash]; ok && pLSN == s.LSN {
				delete(st.pendingClaims, c.ItemIDHash)
			}
		}
		if seqMode {
			if pLSN, ok := st.pendingSeqClaim[req.Pointer]; ok && pLSN == s.LSN {
				delete(st.pendingSeqClaim, req.Pointer)
			}
		}
		st.mu.Unlock()
		t.releaseOverlayRec(rec)
		return ClaimBatchResp{}, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return ClaimBatchResp{}, out.err
	}

	// Use authoritative committed outcome when available (guards against
	// concurrent ParkBucket, Cancel, or competing ClaimBatch committed before OpClaim).
	var liveClaimed []ClaimedItem
	if out != nil {
		liveClaimed = out.claimed
	} else {
		liveClaimed = claimed[:0]
		for _, c := range claimed {
			if _, ok := t.inProg.Validate(c.ItemIDHash, c.LeaseToken); ok {
				liveClaimed = append(liveClaimed, c)
			}
		}
	}
	t.telemetry.RecordClaimBatch(nowMS, req.Pointer, liveClaimed)

	st.mu.Lock()
	var rem int64
	var nextAt int64
	var parked bool
	var wakeAt int64
	if ps := st.ptrs[req.Pointer]; ps != nil {
		rem = ps.backlog()
		if m, ok := ps.minHotOrColdAtMS(); ok {
			nextAt = m
		}
		if len(liveClaimed) == 0 && ps.parked {
			parked = true
			wakeAt = ps.wakeAtMS
		}
	}
	st.mu.Unlock()

	return ClaimBatchResp{
		Items:          liveClaimed,
		RemainingCount: rem,
		NextAtMS:       nextAt,
		Parked:         parked,
		WakeAtMS:       wakeAt,
	}, nil
}

// ConfirmLease transitions a provisional lease (Provisional: true -> false)
// and extends its expiry by req.LeaseTTLMS (defaults to DefaultLeaseTTLMS).
func (t *Table) ConfirmLease(ctx context.Context, req ConfirmLeaseReq) error {
	ttl := req.LeaseTTLMS
	if ttl <= 0 {
		ttl = t.defaultLeaseTTL
	}
	return t.ExtendLease(ctx, ExtendLeaseReq{
		ItemIDHash:    req.ItemIDHash,
		LeaseToken:    req.LeaseToken,
		NewLeaseTTLMS: ttl,
		Confirm:       true,
		ClientID:      req.ClientID,
	})
}

// ExtendLease extends (and optionally confirms) an active lease.
func (t *Table) ExtendLease(ctx context.Context, req ExtendLeaseReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	if req.LeaseToken == 0 || req.NewLeaseTTLMS <= 0 {
		return ErrInvalidArg
	}
	nowMS := t.clock.NowMS()
	cur, ok := t.inProg.Get(req.ItemIDHash)
	if !ok {
		if t.tombstones.HasAny() {
			t.trackerMu.Lock()
			_, itemCanceled := t.tombstones.IsItemCanceled(req.ItemIDHash)
			t.trackerMu.Unlock()
			if itemCanceled {
				return ErrCanceled
			}
		}
		t.telemetry.RecordStaleTokenReject(nowMS, req.ClientID)
		return ErrInvalidLease
	}
	if cur.LeaseToken != req.LeaseToken {
		cid := req.ClientID
		if cid == "" {
			cid = cur.clientIDString()
		}
		t.telemetry.RecordStaleTokenReject(nowMS, cid)
		return ErrInvalidLease
	}
	if t.tombstones.HasAny() {
		t.trackerMu.Lock()
		_, gc := t.tombstones.IsGroupCanceled(cur.GroupID)
		_, ic := t.tombstones.IsItemCanceled(req.ItemIDHash)
		t.trackerMu.Unlock()
		if gc || ic {
			return ErrCanceled
		}
	}

	mut := Mutation{
		Op:             OpExtendLease,
		ItemIDHash:     req.ItemIDHash,
		LeaseToken:     req.LeaseToken,
		LeaseExpiresAt: nowMS + req.NewLeaseTTLMS,
		Confirm:        req.Confirm,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		if errors.Is(out.err, ErrInvalidLease) {
			cid := req.ClientID
			if cid == "" {
				cid = cur.clientIDString()
			}
			t.telemetry.RecordStaleTokenReject(nowMS, cid)
		}
		return out.err
	}
	return nil
}

// AckLease permanently acknowledges and removes an active lease.
func (t *Table) AckLease(ctx context.Context, req AckLeaseReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	if req.LeaseToken == 0 || req.IdempotencyTTLMS < 0 {
		return ErrInvalidArg
	}
	nowMS := t.clock.NowMS()
	cur, ok := t.inProg.Validate(req.ItemIDHash, req.LeaseToken)
	if !ok {
		cid := req.ClientID
		if cid == "" {
			if existing, exists := t.inProg.Get(req.ItemIDHash); exists {
				cid = existing.clientIDString()
			}
		}
		t.telemetry.RecordStaleTokenReject(nowMS, cid)
		return ErrInvalidLease
	}

	mut := Mutation{
		Op:               OpAckLease,
		ItemIDHash:       req.ItemIDHash,
		LeaseToken:       req.LeaseToken,
		NowMS:            nowMS,
		IdempotencyTTLMS: req.IdempotencyTTLMS,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		if errors.Is(out.err, ErrInvalidLease) {
			cid := req.ClientID
			if cid == "" {
				cid = cur.clientIDString()
			}
			t.telemetry.RecordStaleTokenReject(nowMS, cid)
		}
		return out.err
	}
	if out == nil || out.acked {
		execMS := nowMS - cur.ClaimedAtMS
		t.telemetry.RecordAck(nowMS, cur.Pointer, execMS)
	}
	return nil
}

// CommitLease atomically acknowledges req.Ack and enqueues all req.Next items
// in a single WAL record (zero crash window between ack and enqueue-next).
func (t *Table) CommitLease(ctx context.Context, req CommitLeaseReq) ([]EnqueueResp, error) {
	if t.closed.Load() {
		return nil, ErrClosed
	}
	if req.Ack.LeaseToken == 0 || req.Ack.IdempotencyTTLMS < 0 {
		return nil, ErrInvalidArg
	}
	nowMS := t.clock.NowMS()
	ackedCur, ok := t.inProg.Validate(req.Ack.ItemIDHash, req.Ack.LeaseToken)
	if !ok {
		cid := req.Ack.ClientID
		if cid == "" {
			if existing, exists := t.inProg.Get(req.Ack.ItemIDHash); exists {
				cid = existing.clientIDString()
			}
		}
		t.telemetry.RecordStaleTokenReject(nowMS, cid)
		return nil, ErrInvalidLease
	}
	muts := make([]Mutation, 0, 1+len(req.Next))
	muts = append(muts, Mutation{
		Op:               OpAckLease,
		ItemIDHash:       req.Ack.ItemIDHash,
		LeaseToken:       req.Ack.LeaseToken,
		NowMS:            nowMS,
		IdempotencyTTLMS: req.Ack.IdempotencyTTLMS,
	})

	var prioMuts []Mutation
	hashes := make([]uint64, len(req.Next))
	obsHashes := make([]uint64, len(req.Next))
	sizes := make([]int, len(req.Next))
	seenNext := make(map[uint64]struct{}, len(req.Next))
	for i := range req.Next {
		h, err := t.validateEnqueueReq(&req.Next[i])
		if err != nil {
			return nil, err
		}
		if h == req.Ack.ItemIDHash {
			return nil, ErrDuplicateItem
		}
		if _, dup := seenNext[h]; dup {
			return nil, ErrDuplicateItem
		}
		seenNext[h] = struct{}{}
		hashes[i] = h
		obsHashes[i] = observabilityKeyHash(req.Next[i])
		sizes[i] = packedItemSize(req.Next[i].ItemID, req.Next[i].ConstraintKeys, req.Next[i].Payload)
		if req.Next[i].PriorityHint > 0 {
			level := req.Next[i].PriorityScopeLevel
			if level == 0 {
				level = ScopeLevelL4
			}
			if !isValidPriorityLevel(level) {
				return nil, ErrInvalidArg
			}
			sid := scopeIDForLevel(req.Next[i].Pointer, level)
			var zeroScope [16]byte
			if (level == ScopeLevelPointer || sid != zeroScope) &&
				t.scopeCtrl.NeedsPriorityMutation(level, sid, req.Next[i].Pointer, req.Next[i].PriorityHint, req.Next[i].PriorityVersion, false) {
				prioMuts = append(prioMuts, Mutation{
					Op:              OpSetScopePriority,
					ScopeLevel:      level,
					ScopeID:         sid,
					Pointer:         req.Next[i].Pointer,
					Priority:        req.Next[i].PriorityHint,
					PriorityVersion: req.Next[i].PriorityVersion,
					Explicit:        false,
				})
			}
		}
		// Check canceled/duplicate for next items under QueueTracker.
		t.trackerMu.Lock()
		_, _, tracked := t.tracker.GetByItem(h)
		canceled := false
		if !tracked && t.tombstones.HasAny() {
			if _, ok := t.tombstones.IsGroupCanceled(req.Next[i].GroupID); ok {
				canceled = true
			} else if _, ok := t.tombstones.IsItemCanceled(h); ok {
				canceled = true
			} else if _, ok := t.tombstones.IsPointerCanceled(req.Next[i].Pointer.PointerHash()); ok {
				canceled = true
			}
		}
		t.trackerMu.Unlock()
		if tracked {
			return nil, ErrDuplicateItem
		}
		if t.seenRing.Contains(h, msToSec(nowMS)) {
			return nil, ErrIdempotentDuplicate
		}
		if canceled {
			return nil, ErrCanceled
		}
		muts = append(muts, Mutation{
			Op:             OpEnqueue,
			Pointer:        req.Next[i].Pointer,
			GroupID:        req.Next[i].GroupID,
			ItemIDHash:     h,
			ItemID:         req.Next[i].ItemID,
			ConstraintKeys: req.Next[i].ConstraintKeys,
			Payload:        req.Next[i].Payload,
			AtMS:           req.Next[i].AtMS,
			NowMS:          nowMS,
			Flags:          req.Next[i].Flags,
			Attempt:        req.Next[i].Attempt,
			Sequential:     req.Next[i].Sequential || (req.Next[i].PointerFlags&PointerFlagSequential != 0),
		})
	}
	muts = append(muts, prioMuts...)
	var reservedArena int64
	if len(sizes) > 0 {
		var err error
		reservedArena, err = t.reserveArenaCapacity(sizes...)
		if err != nil {
			return nil, err
		}
	}

	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		t.arena.ReleaseReserved(reservedArena)
		return nil, err
	}
	rec.reservedArenaBytes.Store(reservedArena)
	if len(req.Next) == 1 {
		rec.setSingleEnqueueObs(obsHashes[0], req.Next[0].KeySample)
	} else if len(req.Next) > 1 {
		obsMulti := make([]enqueueObs, len(req.Next))
		for i := range req.Next {
			obsMulti[i] = enqueueObs{
				rawKeyHash: obsHashes[i],
				keySample:  cloneCappedKeySample(req.Next[i].KeySample),
			}
		}
		rec.obsMulti = obsMulti
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return nil, err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return nil, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		if errors.Is(out.err, ErrInvalidLease) {
			cid := req.Ack.ClientID
			if cid == "" {
				cid = ackedCur.clientIDString()
			}
			t.telemetry.RecordStaleTokenReject(nowMS, cid)
		}
		return nil, out.err
	}

	ackExecMS := nowMS - ackedCur.ClaimedAtMS
	t.telemetry.RecordCommitLease(nowMS, ackedCur.Pointer, ackExecMS, req.Next, obsHashes)

	resps := make([]EnqueueResp, len(req.Next))
	for i := range req.Next {
		resps[i] = EnqueueResp{LSN: s.LSN, ItemIDHash: hashes[i]}
		if t.cold != nil {
			t.maybeSpillPointer(req.Next[i].Pointer)
		}
	}
	return resps, nil
}

// UnclaimAndPark returns leased items back to HeadWindow (or L0) and optionally
// parks the pointer in L0 up to MaxParkTTLMS.
func (t *Table) UnclaimAndPark(ctx context.Context, req UnclaimAndParkReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	if len(req.Items) == 0 && req.ParkWakeAtMS <= 0 && req.ParkTTLMS <= 0 {
		return ErrInvalidArg
	}
	nowMS := t.clock.NowMS()
	muts := make([]Mutation, 0, len(req.Items)+1)
	seen := make(map[uint64]struct{}, len(req.Items))
	for _, it := range req.Items {
		if it.LeaseToken == 0 {
			return ErrInvalidArg
		}
		if _, dup := seen[it.ItemIDHash]; dup {
			return ErrInvalidArg
		}
		seen[it.ItemIDHash] = struct{}{}
		cur, ok := t.inProg.Validate(it.ItemIDHash, it.LeaseToken)
		if !ok {
			cid := it.ClientID
			if cid == "" {
				cid = req.ClientID
			}
			t.telemetry.RecordStaleTokenReject(nowMS, cid)
			return ErrInvalidLease
		}
		if cur.Pointer != req.Pointer {
			return ErrInvalidArg
		}
		muts = append(muts, Mutation{
			Op:         OpUnclaim,
			Pointer:    req.Pointer,
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			AtMS:       req.RequeueAtMS,
			NowMS:      nowMS,
		})
	}
	if req.ParkWakeAtMS > 0 || req.ParkTTLMS > 0 {
		wake := clampParkWakeAtMS(nowMS, req.ParkWakeAtMS, req.ParkTTLMS, t.maxParkTTLMS)
		muts = append(muts, Mutation{
			Op:       OpParkBucket,
			Pointer:  req.Pointer,
			WakeAtMS: wake,
			NowMS:    nowMS,
		})
	}

	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		if errors.Is(out.err, ErrInvalidLease) {
			t.telemetry.RecordStaleTokenReject(nowMS, req.ClientID)
		}
		return out.err
	}
	if req.ParkWakeAtMS > 0 || req.ParkTTLMS > 0 {
		t.telemetry.RecordPark(nowMS, req.Pointer)
	}
	return nil
}

// Requeue returns a leased item back into the queue at req.NewAtMS.
func (t *Table) Requeue(ctx context.Context, req RequeueReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	if req.LeaseToken == 0 {
		return ErrInvalidArg
	}
	if req.ReplacePayload && len(req.Payload) > MaxItemPayloadBytes {
		return ErrInvalidArg
	}
	nowMS := t.clock.NowMS()
	var ok bool
	var extraArena int64
	if req.ReplacePayload {
		ok = t.inProg.WithValidatedEntry(req.ItemIDHash, req.LeaseToken, func(cur InProgEntry) {
			if idB, ckB, _, rErr := t.arena.ReadPackedItemCopy(cur.ArenaHandle, cur.EncodedLen); rErr == nil {
				newPacked := packedItemSize(idB, ckB, req.Payload)
				extraArena = arenaChunkBytes(newPacked) - arenaChunkBytes(int(cur.EncodedLen))
			}
		})
	} else {
		_, ok = t.inProg.Validate(req.ItemIDHash, req.LeaseToken)
	}
	if !ok {
		t.telemetry.RecordStaleTokenReject(nowMS, req.ClientID)
		return ErrInvalidLease
	}

	var reservedArena int64
	if extraArena > 0 {
		var err error
		reservedArena, err = t.reserveArenaBytes(extraArena)
		if err != nil {
			return err
		}
	}

	mut := Mutation{
		Op:             OpRequeue,
		ItemIDHash:     req.ItemIDHash,
		LeaseToken:     req.LeaseToken,
		AtMS:           req.NewAtMS,
		NowMS:          nowMS,
		ReplacePayload: req.ReplacePayload,
		Payload:        req.Payload,
	}
	if req.NewPointer != nil {
		mut.HasPointer = true
		mut.Pointer = *req.NewPointer
	}
	if req.Flags != nil {
		mut.HasFlags = true
		mut.Flags = *req.Flags
	}
	if req.Attempt != nil {
		mut.HasAttempt = true
		mut.Attempt = *req.Attempt
	}

	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		t.arena.ReleaseReserved(reservedArena)
		return err
	}
	rec.reservedArenaBytes.Store(reservedArena)
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		if errors.Is(out.err, ErrInvalidLease) {
			t.telemetry.RecordStaleTokenReject(nowMS, req.ClientID)
		}
		return out.err
	}
	return nil
}

// CancelGroup cancels all live items belonging to req.GroupID and installs an
// off-heap tombstone for lazy cold skipping.
func (t *Table) CancelGroup(ctx context.Context, req CancelGroupReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	mut := Mutation{
		Op:      OpCancelGroup,
		GroupID: req.GroupID,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// CancelItem cancels one item by req.ItemIDHash and installs an off-heap
// tombstone for lazy cold skipping.
func (t *Table) CancelItem(ctx context.Context, req CancelItemReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	mut := Mutation{
		Op:         OpCancelItem,
		Pointer:    req.Pointer,
		ItemIDHash: req.ItemIDHash,
		GroupID:    req.GroupID,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// CancelPointer cancels an entire pointer and drops its cold FIFO chain.
func (t *Table) CancelPointer(ctx context.Context, ptr PointerKey) error {
	if t.closed.Load() {
		return ErrClosed
	}
	mut := Mutation{
		Op:      OpCancelPointer,
		Pointer: ptr,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// BulkCancel installs a BulkCancelRule for req.GroupScope and [StartMS, EndMS],
// canceling matching hot/L0/in-prog items and dropping matching cold blocks in O(1).
func (t *Table) BulkCancel(ctx context.Context, req BulkCancelReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	if req.EndMS < req.StartMS {
		return ErrInvalidArg
	}
	mut := Mutation{
		Op:         OpBulkCancel,
		GroupScope: req.GroupScope,
		StartMS:    req.StartMS,
		EndMS:      req.EndMS,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// ParkBucket parks req.Pointer out of ready dispatch until wakeAtMS (clamped to MaxParkTTLMS).
func (t *Table) ParkBucket(ctx context.Context, req ParkBucketReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	nowMS := t.clock.NowMS()
	wake := clampParkWakeAtMS(nowMS, req.WakeAtMS, req.TTLMS, t.maxParkTTLMS)
	mut := Mutation{
		Op:       OpParkBucket,
		Pointer:  req.Pointer,
		WakeAtMS: wake,
		NowMS:    nowMS,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	t.telemetry.RecordPark(nowMS, req.Pointer)
	return nil
}

// WakeGroup wakes either req.Pointer (when non-nil) or all parked pointers in req.GroupScope.
func (t *Table) WakeGroup(ctx context.Context, req WakeGroupReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	mut := Mutation{
		Op:         OpUnparkBucket,
		GroupScope: req.GroupScope,
		NowMS:      t.clock.NowMS(),
	}
	if req.Pointer != nil {
		mut.HasPointer = true
		mut.Pointer = *req.Pointer
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// SetScopePriority sets or clears a replicated dispatch priority for a scope
// (ScopeLevelL1..ScopeLevelL4 via req.ScopeID) or pointer (ScopeLevelPointer via req.Pointer).
func (t *Table) SetScopePriority(ctx context.Context, req SetScopePriorityReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	var zeroScope [16]byte
	if !isValidPriorityLevel(req.Level) || (req.Level != ScopeLevelPointer && req.ScopeID == zeroScope) {
		return ErrInvalidArg
	}
	mut := Mutation{
		Op:              OpSetScopePriority,
		ScopeLevel:      req.Level,
		ScopeID:         req.ScopeID,
		Pointer:         req.Pointer,
		Priority:        req.Priority,
		PriorityVersion: req.Version,
		Explicit:        req.Explicit,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// PauseScope pauses readiness dispatch for all pointers under (req.Level, req.ScopeID).
func (t *Table) PauseScope(ctx context.Context, req PauseScopeReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	var zeroScope [16]byte
	if !isValidScopeLevel(req.Level) || req.ScopeID == zeroScope {
		return ErrInvalidArg
	}
	mut := Mutation{
		Op:         OpPauseScope,
		ScopeLevel: req.Level,
		ScopeID:    req.ScopeID,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// UnpauseScope resumes readiness dispatch for pointers under (req.Level, req.ScopeID)
// whose remaining ancestor scopes are also unpaused.
func (t *Table) UnpauseScope(ctx context.Context, req PauseScopeReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	var zeroScope [16]byte
	if !isValidScopeLevel(req.Level) || req.ScopeID == zeroScope {
		return ErrInvalidArg
	}
	mut := Mutation{
		Op:         OpUnpauseScope,
		ScopeLevel: req.Level,
		ScopeID:    req.ScopeID,
	}
	rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// IsScopePaused reports whether (level, scopeID) is currently paused.
func (t *Table) IsScopePaused(level uint8, scopeID [16]byte) bool {
	return t.scopeCtrl.IsScopePaused(level, scopeID)
}

// ResolvePriority returns the resolved hierarchical dispatch priority for ptr:
// Pointer -> L4 -> L3 -> L2 -> L1 -> DefaultScopePriority (100).
func (t *Table) ResolvePriority(ptr PointerKey) uint16 {
	return t.scopeCtrl.ResolvePriority(ptr)
}

func storedItemFromCold(ptr PointerKey, ci *coldqueue.ColdItem) StoredItem {
	return StoredItem{
		Pointer:             ptr,
		ItemID:              cloneBytes(ci.ItemID),
		ItemIDHash:          ci.ItemIDHash,
		GroupID:             ci.GroupID,
		AtMS:                ci.AtMS,
		EnqueueLSN:          ci.EnqueueLSN,
		Flags:               ci.Flags,
		ConstraintKeys:      cloneBytes(ci.ConstraintKeys),
		Payload:             cloneBytes(ci.Payload),
		Attempt:             ci.Attempt,
		ScavengeCount:       ci.ScavengeCount,
		ProvisionalExpiries: ci.ProvisionalExpiries,
		Location:            ItemLocCold,
	}
}

// GetItem returns a complete point-in-time snapshot of the live item identified
// by itemIDHash across InProg, HeadWindow, L0 wheel, and ColdQueueStore.
// Returns ErrNotFound when missing or tombstoned.
func (t *Table) GetItem(ctx context.Context, itemIDHash uint64) (StoredItem, error) {
	item, _, err := t.getItemWithMutLSN(ctx, itemIDHash)
	return item, err
}

func (t *Table) getItemWithMutLSN(ctx context.Context, itemIDHash uint64) (StoredItem, uint64, error) {
	if t.closed.Load() {
		return StoredItem{}, 0, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return StoredItem{}, 0, err
	}

	for attempt := 0; attempt < 5; attempt++ {
		// 1. Fast check in InProg first (read arena bytes under QueueInProg so
		// concurrent AckLease/Cancel/Requeue cannot free or unmap the handle).
		var ip InProgEntry
		var idB, ckB, plB []byte
		var ipReadErr error
		if t.inProg.WithEntry(itemIDHash, func(e InProgEntry) {
			ip = e
			idB, ckB, plB, ipReadErr = t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
		}) && ipReadErr == nil {
			mutLSN := ip.LastMutLSN
			if mutLSN < ip.EnqueueLSN {
				mutLSN = ip.EnqueueLSN
			}
			return StoredItem{
				Pointer:             ip.Pointer,
				ItemID:              idB,
				ItemIDHash:          ip.ItemIDHash,
				GroupID:             ip.GroupID,
				AtMS:                ip.AtMS,
				EnqueueLSN:          ip.EnqueueLSN,
				Flags:               ip.Flags,
				ConstraintKeys:      ckB,
				Payload:             plB,
				Attempt:             ip.Attempt,
				ScavengeCount:       ip.ScavengeCount,
				ProvisionalExpiries: ip.ProvisionalExpiries,
				InProgress:          true,
				LeaseToken:          ip.LeaseToken,
				LeaseExpiresAtMS:    ip.LeaseExpiresAtMS,
				ClientID:            ip.clientIDString(),
				Provisional:         ip.Provisional,
				Location:            ItemLocInProg,
			}, mutLSN, nil
		}

		// 2. Look up live JobRef in GroupJobTracker.
		t.trackerMu.Lock()
		ref, gid, tracked := t.tracker.GetByItem(itemIDHash)
		var ptr PointerKey
		var hasPtr bool
		var canceled bool
		var inTransit inTransitColdItem
		var hasInTransit bool
		if tracked {
			ptr, hasPtr = t.tracker.LookupPointer(ref.PointerHash)
			if hasPtr && t.tombstones.HasAny() {
				canceled = t.tombstones.IsColdItemCanceled(ptr.Scope.L4, ref.PointerHash, gid, itemIDHash, ref.EnqueueLSN)
			}
			if !canceled && ref.StateFlags&jobFlagInCold != 0 {
				inTransit, hasInTransit = t.inTransitCold[itemIDHash]
			}
		}
		t.trackerMu.Unlock()

		if !tracked || !hasPtr || canceled {
			return StoredItem{}, 0, ErrNotFound
		}

		switch {
		case ref.StateFlags&jobFlagInProg != 0:
			// Retry loop will pick up InProg or new tier if it just transitioned.
			continue

		case ref.StateFlags&jobFlagInHot != 0:
			st := t.stripeOf(ptr)
			st.mu.Lock()
			ps := st.ptrs[ptr]
			var entry hotEntry
			var found bool
			var idB, ckB, plB []byte
			var readErr error
			if ps != nil {
				entry, found = ps.hw.GetByID(itemIDHash)
				if found {
					idB, ckB, plB, readErr = t.arena.ReadPackedItemCopy(entry.ArenaHandle, entry.EncodedLen)
				}
			}
			st.mu.Unlock()
			if found && readErr == nil {
				return StoredItem{
					Pointer:             ptr,
					ItemID:              idB,
					ItemIDHash:          entry.ItemIDHash,
					GroupID:             entry.GroupID,
					AtMS:                entry.AtMS,
					EnqueueLSN:          entry.EnqueueLSN,
					Flags:               entry.Flags,
					ConstraintKeys:      ckB,
					Payload:             plB,
					Attempt:             entry.Attempt,
					ScavengeCount:       entry.ScavengeCount,
					ProvisionalExpiries: entry.ProvisionalExpiries,
					Location:            ItemLocHot,
				}, entry.mutLSN(), nil
			}
			continue

		case ref.StateFlags&jobFlagInL0 != 0:
			st := t.stripeOf(ptr)
			st.mu.Lock()
			l0Ent, found := t.l0.Get(itemIDHash)
			var idB, ckB, plB []byte
			var readErr error
			if found {
				idB, ckB, plB, readErr = t.arena.ReadPackedItemCopy(l0Ent.Entry.ArenaHandle, l0Ent.Entry.EncodedLen)
			}
			st.mu.Unlock()
			if found && readErr == nil {
				return StoredItem{
					Pointer:             l0Ent.Pointer,
					ItemID:              idB,
					ItemIDHash:          l0Ent.Entry.ItemIDHash,
					GroupID:             l0Ent.Entry.GroupID,
					AtMS:                l0Ent.Entry.AtMS,
					EnqueueLSN:          l0Ent.Entry.EnqueueLSN,
					Flags:               l0Ent.Entry.Flags,
					ConstraintKeys:      ckB,
					Payload:             plB,
					Attempt:             l0Ent.Entry.Attempt,
					ScavengeCount:       l0Ent.Entry.ScavengeCount,
					ProvisionalExpiries: l0Ent.Entry.ProvisionalExpiries,
					Location:            ItemLocL0,
				}, l0Ent.Entry.mutLSN(), nil
			}
			continue

		case ref.StateFlags&jobFlagInCold != 0:
			if hasInTransit {
				mutLSN := max(ref.mutLSN(), coldItemMutLSN(&inTransit.Item))
				return storedItemFromCold(ptr, &inTransit.Item), mutLSN, nil
			}
			if t.cold == nil {
				return StoredItem{}, 0, ErrNotFound
			}
			ciStore, ok := t.cold.(coldInspectionStore)
			if !ok {
				return StoredItem{}, 0, ErrNotFound
			}
			t.coldGateMu.Lock()
			t.trackerMu.Lock()
			curRef, curGID, stillTracked := t.tracker.GetByItem(itemIDHash)
			var curInTransit inTransitColdItem
			var curHasInTransit bool
			curCanceled := false
			if stillTracked {
				if p2, pok := t.tracker.LookupPointer(curRef.PointerHash); pok {
					ptr = p2
				}
				if t.tombstones.HasAny() {
					curCanceled = t.tombstones.IsColdItemCanceled(ptr.Scope.L4, curRef.PointerHash, curGID, itemIDHash, curRef.EnqueueLSN)
				}
				if !curCanceled && curRef.StateFlags&jobFlagInCold != 0 {
					curInTransit, curHasInTransit = t.inTransitCold[itemIDHash]
				}
			}
			t.trackerMu.Unlock()
			if !stillTracked || curCanceled {
				t.coldGateMu.Unlock()
				return StoredItem{}, 0, ErrNotFound
			}
			if curHasInTransit {
				t.coldGateMu.Unlock()
				mutLSN := max(curRef.mutLSN(), coldItemMutLSN(&curInTransit.Item))
				return storedItemFromCold(ptr, &curInTransit.Item), mutLSN, nil
			}
			if curRef.StateFlags&jobFlagInCold == 0 {
				t.coldGateMu.Unlock()
				continue
			}
			var hint coldqueue.ColdLocHint
			if curRef.StateFlags&jobFlagHasColdLoc != 0 {
				hint = coldqueue.ColdLocHint{
					BlockID:    curRef.ColdBlockID,
					BlockEpoch: curRef.ColdBlockEpoch,
					SlotOrPage: curRef.ColdSlot,
					BlockType:  curRef.ColdBlkType,
					Valid:      true,
				}
			}
			coldItem, found, err := ciStore.ReadItemAt(ctx, t.vshard, curRef.PointerHash, itemIDHash, curRef.EnqueueLSN, curRef.mutLSN(), curRef.AtMS, hint)
			t.coldGateMu.Unlock()
			if err != nil {
				return StoredItem{}, 0, err
			}
			if !found {
				return StoredItem{}, 0, ErrNotFound
			}
			mutLSN := max(curRef.mutLSN(), coldItemMutLSN(&coldItem))
			return storedItemFromCold(ptr, &coldItem), mutLSN, nil

		default:
			return StoredItem{}, 0, ErrNotFound
		}
	}
	return StoredItem{}, 0, ErrNotFound
}

// PeekPointer non-destructively collects up to req.MaxItems queued items for
// req.Pointer across HeadWindow, L0 wheel, inTransitCold, and ColdQueueStore
// (both LanePriority and LaneNormal via coldInspectionStore), filtered to
// [FromMS, UntilMS] (0 = unbounded) and sorted by (AtMS, ItemIDHash).
func (t *Table) PeekPointer(ctx context.Context, req PeekPointerReq) ([]StoredItem, error) {
	if t.closed.Load() {
		return nil, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.MaxItems < 0 {
		return nil, ErrInvalidArg
	}
	maxItems := req.MaxItems
	if maxItems == 0 {
		maxItems = 256
	}
	if req.FromMS != 0 && req.UntilMS != 0 && req.UntilMS < req.FromMS {
		return nil, nil
	}

	inRange := func(atMS int64) bool {
		if req.FromMS != 0 && atMS < req.FromMS {
			return false
		}
		if req.UntilMS != 0 && atMS > req.UntilMS {
			return false
		}
		return true
	}

	seen := make(map[uint64]struct{})
	var out []StoredItem

	// 1. Collect from HeadWindow and L0 under QueueStripe so ArenaHandles stay pinned.
	st := t.stripeOf(req.Pointer)
	st.mu.Lock()
	ps := st.ptrs[req.Pointer]
	hasCold := ps != nil && ps.coldCount > 0
	hasColdWheel := ps != nil && ps.coldWheelCount > 0
	if ps != nil {
		hwCollected := 0
		ps.hw.ForEach(func(e hotEntry) bool {
			if req.UntilMS != 0 && e.AtMS > req.UntilMS {
				return false
			}
			if !inRange(e.AtMS) {
				return true
			}
			idB, ckB, plB, err := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
			if err != nil {
				return true
			}
			seen[e.ItemIDHash] = struct{}{}
			out = append(out, StoredItem{
				Pointer:             req.Pointer,
				ItemID:              idB,
				ItemIDHash:          e.ItemIDHash,
				GroupID:             e.GroupID,
				AtMS:                e.AtMS,
				EnqueueLSN:          e.EnqueueLSN,
				Flags:               e.Flags,
				ConstraintKeys:      ckB,
				Payload:             plB,
				Attempt:             e.Attempt,
				ScavengeCount:       e.ScavengeCount,
				ProvisionalExpiries: e.ProvisionalExpiries,
				Location:            ItemLocHot,
			})
			hwCollected++
			return hwCollected < maxItems
		})
	}
	l0Ents := t.l0.PeekForPointer(req.Pointer, req.FromMS, req.UntilMS)
	for _, ent := range l0Ents {
		if _, dup := seen[ent.Entry.ItemIDHash]; dup {
			continue
		}
		idB, ckB, plB, err := t.arena.ReadPackedItemCopy(ent.Entry.ArenaHandle, ent.Entry.EncodedLen)
		if err != nil {
			continue
		}
		seen[ent.Entry.ItemIDHash] = struct{}{}
		out = append(out, StoredItem{
			Pointer:             req.Pointer,
			ItemID:              idB,
			ItemIDHash:          ent.Entry.ItemIDHash,
			GroupID:             ent.Entry.GroupID,
			AtMS:                ent.Entry.AtMS,
			EnqueueLSN:          ent.Entry.EnqueueLSN,
			Flags:               ent.Entry.Flags,
			ConstraintKeys:      ckB,
			Payload:             plB,
			Attempt:             ent.Entry.Attempt,
			ScavengeCount:       ent.Entry.ScavengeCount,
			ProvisionalExpiries: ent.Entry.ProvisionalExpiries,
			Location:            ItemLocL0,
		})
	}
	st.mu.Unlock()

	// 2. Collect any inTransitCold items for req.Pointer.
	t.trackerMu.Lock()
	for id, it := range t.inTransitCold {
		if it.Pointer != req.Pointer {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if !inRange(it.Item.AtMS) {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, storedItemFromCold(req.Pointer, &it.Item))
	}
	t.trackerMu.Unlock()

	// 3. Collect from ColdQueueStore (LanePriority + LaneNormal) under coldGateMu.
	if hasCold && t.cold != nil {
		if ciStore, ok := t.cold.(coldInspectionStore); ok {
			ptrHash := req.Pointer.PointerHash()
			// isStale drops canceled items and copies older than the tracked
			// revision inside PeekFIFO, so they do not use up maxItems and the
			// page stays full.
			isStale := func(ci coldqueue.ColdItem) bool {
				return !t.tracker.IsLiveColdItemMut(true, ptrHash, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(&ci))
			}
			t.coldGateMu.Lock()
			prioItems, err := ciStore.PeekFIFO(ctx, t.vshard, ptrHash, coldqueue.LanePriority, req.FromMS, req.UntilMS, maxItems, isStale)
			var normItems []coldqueue.ColdItem
			if err == nil {
				normItems, err = ciStore.PeekFIFO(ctx, t.vshard, ptrHash, coldqueue.LaneNormal, req.FromMS, req.UntilMS, maxItems, isStale)
			}
			t.coldGateMu.Unlock()
			if err != nil {
				return nil, err
			}

			appendCold := func(items []coldqueue.ColdItem) {
				if len(items) == 0 {
					return
				}
				t.trackerMu.Lock()
				for i := range items {
					ci := &items[i]
					if _, dup := seen[ci.ItemIDHash]; dup {
						continue
					}
					if !inRange(ci.AtMS) {
						continue
					}
					ref, _, ok := t.tracker.GetByItem(ci.ItemIDHash)
					if !ok || ref.StateFlags&jobFlagInCold == 0 || ref.EnqueueLSN != ci.EnqueueLSN || coldItemMutLSN(ci) < ref.mutLSN() {
						continue
					}
					seen[ci.ItemIDHash] = struct{}{}
					out = append(out, storedItemFromCold(req.Pointer, ci))
				}
				t.trackerMu.Unlock()
			}
			appendCold(prioItems)
			appendCold(normItems)

			// 4. Collect from ColdQueueStore timing wheel (0x12 / 0x11 wheel slots)
			// when this pointer holds far-future (> L0 horizon) cold wheel items.
			if hasColdWheel {
				t.trackerMu.Lock()
				wheelRefs := t.tracker.ColdWheelRefsByPointer(ptrHash, req.FromMS, req.UntilMS)
				t.trackerMu.Unlock()
				if len(wheelRefs) > 0 {
					sort.Slice(wheelRefs, func(i, j int) bool {
						if wheelRefs[i].AtMS != wheelRefs[j].AtMS {
							return wheelRefs[i].AtMS < wheelRefs[j].AtMS
						}
						return wheelRefs[i].ItemIDHash < wheelRefs[j].ItemIDHash
					})
					var wheelItems []coldqueue.ColdItem
					t.coldGateMu.Lock()
					for _, ref := range wheelRefs {
						if len(wheelItems) >= maxItems {
							break
						}
						if _, dup := seen[ref.ItemIDHash]; dup {
							continue
						}
						var hint coldqueue.ColdLocHint
						if ref.StateFlags&jobFlagHasColdLoc != 0 {
							hint = coldqueue.ColdLocHint{
								BlockID:    ref.ColdBlockID,
								BlockEpoch: ref.ColdBlockEpoch,
								SlotOrPage: ref.ColdSlot,
								BlockType:  ref.ColdBlkType,
								Valid:      true,
							}
						}
						ci, found, rerr := ciStore.ReadItemAt(ctx, t.vshard, ptrHash, ref.ItemIDHash, ref.EnqueueLSN, ref.mutLSN(), ref.AtMS, hint)
						if rerr != nil {
							t.coldGateMu.Unlock()
							return nil, rerr
						}
						if found {
							wheelItems = append(wheelItems, ci)
						}
					}
					t.coldGateMu.Unlock()
					appendCold(wheelItems)
				}
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].AtMS != out[j].AtMS {
			return out[i].AtMS < out[j].AtMS
		}
		return out[i].ItemIDHash < out[j].ItemIDHash
	})
	if len(out) > maxItems {
		out = out[:maxItems]
	}
	return out, nil
}

// InspectBucket returns a point-in-time diagnostic snapshot for ptr including
// depth, cardinality, heavy-hitter keys, burndown, resolved priority, and
// pause state. Returns (zero, false) when ptr is empty/pruned or table closed.
func (t *Table) InspectBucket(ptr PointerKey) (BucketInspection, bool) {
	if t.closed.Load() {
		return BucketInspection{}, false
	}
	nowMS := t.clock.NowMS()
	funcMeanExecMS, funcCompRate := t.telemetry.FunctionRates(nowMS, ptr.Scope)
	prio := t.scopeCtrl.ResolvePriority(ptr)
	paused := t.scopeCtrl.IsPointerPaused(ptr)

	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps == nil {
		st.mu.Unlock()
		return BucketInspection{}, false
	}
	entry := ps.bucketRankingEntryLocked(nowMS, funcMeanExecMS, funcCompRate, bucketTopKCap)
	st.mu.Unlock()

	return BucketInspection{
		BucketRankingEntry: entry,
		Priority:           prio,
		Paused:             paused,
	}, true
}

// InspectItem returns a point-in-time diagnostic snapshot of the live item
// identified by itemIDHash, including its bucket telemetry, 0-based position
// ahead in its bucket (across Hot, Cold FIFO, L0, or InProg), and estimated
// start and finish ETAs.
func (t *Table) InspectItem(ctx context.Context, itemIDHash uint64) (ItemInspection, error) {
	if t.closed.Load() {
		return ItemInspection{}, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ItemInspection{}, err
	}

	item, err := t.GetItem(ctx, itemIDHash)
	if err != nil {
		return ItemInspection{}, err
	}

	nowMS := t.clock.NowMS()
	bucket, bucketOK := t.InspectBucket(item.Pointer)
	if !bucketOK {
		bucket.Pointer = item.Pointer
	}
	funcMeanExecMS, funcCompRate := t.telemetry.FunctionRates(nowMS, item.Pointer.Scope)
	scheduledWaitMS := max(int64(0), item.AtMS-nowMS)

	resp := ItemInspection{
		Item:            item,
		Bucket:          bucket,
		ScheduledWaitMS: scheduledWaitMS,
	}

	switch item.Location {
	case ItemLocInProg:
		resp.Position = 0
		resp.PositionExact = true
		resp.EstQueueWaitSec = 0
		resp.EstStartETASec = 0

		var elapsedMS int64
		if ip, ok := t.inProg.Get(itemIDHash); ok {
			elapsedMS = max(int64(0), nowMS-ip.ClaimedAtMS)
		}
		conc := float64(max(int64(1), bucket.InProgCount))
		var estExecMS float64
		switch {
		case bucket.MeanExecTimeMS > 0:
			estExecMS = bucket.MeanExecTimeMS
			resp.ETAKnown = true
			resp.ETASource = "bucket_exec_time"
		case funcMeanExecMS > 0:
			estExecMS = funcMeanExecMS
			resp.ETAKnown = true
			resp.ETASource = "function_exec_time"
		case bucket.CompletionRate > 0:
			estExecMS = (conc / bucket.CompletionRate) * 1000.0
			resp.ETAKnown = true
			resp.ETASource = "bucket_rate"
		case funcCompRate > 0:
			estExecMS = (conc / funcCompRate) * 1000.0
			resp.ETAKnown = true
			resp.ETASource = "function_rate"
		default:
			resp.ETAKnown = false
			resp.ETASource = "unknown"
		}
		if resp.ETAKnown {
			remMS := estExecMS - float64(elapsedMS)
			if remMS < 0 {
				remMS = 0
			}
			resp.EstFinishETASec = remMS / 1000.0
		}
		return resp, nil

	case ItemLocHot:
		st := t.stripeOf(item.Pointer)
		st.mu.Lock()
		var ahead int64
		exact := true
		if ps := st.ptrs[item.Pointer]; ps != nil {
			if ps.coldCount > 0 && ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS && ps.hw.coldFloorMS < item.AtMS {
				exact = false
			}
			ps.hw.ForEach(func(e hotEntry) bool {
				if hotEntryCompareKey(e, item.AtMS, item.ItemIDHash) < 0 {
					ahead++
					return true
				}
				return false
			})
		}
		st.mu.Unlock()
		resp.Position = ahead
		resp.PositionExact = exact

	case ItemLocCold:
		st := t.stripeOf(item.Pointer)
		ptrHash := item.Pointer.PointerHash()
		st.mu.Lock()
		var hotAhead, coldCount int64
		_, coldDirty := st.coldDirtyPtrs[ptrHash]
		if ps := st.ptrs[item.Pointer]; ps != nil {
			coldCount = ps.coldCount
			ps.hw.ForEach(func(e hotEntry) bool {
				if hotEntryCompareKey(e, item.AtMS, item.ItemIDHash) < 0 {
					hotAhead++
					return true
				}
				return false
			})
		}
		st.mu.Unlock()

		// Account for any inTransitCold items belonging to item.Pointer (already
		// popped from Cold FIFO and landing into HeadWindow).
		var inTransitSelf bool
		var inTransitAhead int64
		t.trackerMu.Lock()
		if _, ok := t.inTransitCold[itemIDHash]; ok {
			inTransitSelf = true
		}
		for id, it := range t.inTransitCold {
			if it.Pointer != item.Pointer || id == itemIDHash {
				continue
			}
			if it.Item.AtMS < item.AtMS || (it.Item.AtMS == item.AtMS && id < item.ItemIDHash) {
				inTransitAhead++
			}
		}
		t.trackerMu.Unlock()

		if inTransitSelf {
			resp.Position = hotAhead + inTransitAhead
			resp.PositionExact = true
		} else {
			var coldAhead int64
			var coldExact, found bool
			var estErr error
			if t.cold != nil {
				if ciStore, ok := t.cold.(coldInspectionStore); ok {
					ptrHash := item.Pointer.PointerHash()
					t.coldGateMu.Lock()
					t.trackerMu.Lock()
					ref, _, tracked := t.tracker.GetByItem(itemIDHash)
					var hint coldqueue.ColdLocHint
					if tracked && ref.StateFlags&jobFlagHasColdLoc != 0 {
						hint = coldqueue.ColdLocHint{
							BlockID:    ref.ColdBlockID,
							BlockEpoch: ref.ColdBlockEpoch,
							SlotOrPage: ref.ColdSlot,
							BlockType:  ref.ColdBlkType,
							Valid:      true,
						}
					}
					t.trackerMu.Unlock()

					// Filter against live cold tracker (including mutLSN
					// staleness) via leaf coldLiveMu whenever this pointer may
					// contain unpopped dead/mutated/canceled cold copies. When
					// clean, pass nil so EstimatePositionFIFO stays O(1) exact.
					var isCanceledFn func(coldqueue.ColdItem) bool
					if coldDirty || t.tombstones.HasAny() {
						isCanceledFn = func(ci coldqueue.ColdItem) bool {
							return !t.tracker.IsLiveColdItemMut(true, ptrHash, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(&ci))
						}
					}
					coldAhead, coldExact, found, estErr = ciStore.EstimatePositionFIFO(
						ctx, t.vshard, ptrHash, item.ItemIDHash, item.EnqueueLSN, hint, isCanceledFn,
					)
					t.coldGateMu.Unlock()
				}
			}
			if estErr != nil {
				return ItemInspection{}, estErr
			}
			if found {
				resp.Position = hotAhead + inTransitAhead + coldAhead
				resp.PositionExact = coldExact
			} else {
				// Item is in cold wheel or not matched in cold FIFO: estimate behind
				// hot items and remaining cold items.
				resp.Position = hotAhead + inTransitAhead + max(int64(0), coldCount-1-inTransitAhead)
				resp.PositionExact = false
			}
		}

	case ItemLocL0:
		st := t.stripeOf(item.Pointer)
		st.mu.Lock()
		var hotAhead, coldFIFOCount, l0Ahead int64
		if ps := st.ptrs[item.Pointer]; ps != nil {
			coldFIFOCount = max(int64(0), ps.coldCount-ps.coldWheelCount)
			ps.hw.ForEach(func(e hotEntry) bool {
				if hotEntryCompareKey(e, item.AtMS, item.ItemIDHash) < 0 {
					hotAhead++
					return true
				}
				return false
			})
		}
		l0Ents := t.l0.PeekForPointer(item.Pointer, 0, item.AtMS)
		for _, ent := range l0Ents {
			if ent.Entry.ItemIDHash == item.ItemIDHash {
				continue
			}
			if ent.Entry.AtMS < item.AtMS ||
				(ent.Entry.AtMS == item.AtMS && (ent.Entry.EnqueueLSN < item.EnqueueLSN ||
					(ent.Entry.EnqueueLSN == item.EnqueueLSN && ent.Entry.ItemIDHash < item.ItemIDHash))) {
				l0Ahead++
			}
		}
		st.mu.Unlock()
		resp.Position = hotAhead + coldFIFOCount + l0Ahead
		resp.PositionExact = (coldFIFOCount == 0)
	}

	// Compute queue wait & start/finish ETA using the same rate/exec hierarchy
	// as computeBurndownLocked.
	conc := float64(max(int64(1), bucket.InProgCount))
	var execSec float64
	switch {
	case bucket.CompletionRate > 0:
		resp.EstQueueWaitSec = float64(resp.Position) / bucket.CompletionRate
		resp.ETAKnown = true
		resp.ETASource = "bucket_rate"
		switch {
		case bucket.MeanExecTimeMS > 0:
			execSec = bucket.MeanExecTimeMS / 1000.0
		case funcMeanExecMS > 0:
			execSec = funcMeanExecMS / 1000.0
		default:
			execSec = conc / bucket.CompletionRate
		}
	case bucket.MeanExecTimeMS > 0:
		execSec = bucket.MeanExecTimeMS / 1000.0
		resp.EstQueueWaitSec = (float64(resp.Position) * execSec) / conc
		resp.ETAKnown = true
		resp.ETASource = "bucket_exec_time"
	case funcCompRate > 0:
		resp.EstQueueWaitSec = float64(resp.Position) / funcCompRate
		resp.ETAKnown = true
		resp.ETASource = "function_rate"
		if funcMeanExecMS > 0 {
			execSec = funcMeanExecMS / 1000.0
		} else {
			execSec = conc / funcCompRate
		}
	case funcMeanExecMS > 0:
		execSec = funcMeanExecMS / 1000.0
		resp.EstQueueWaitSec = (float64(resp.Position) * execSec) / conc
		resp.ETAKnown = true
		resp.ETASource = "function_exec_time"
	default:
		resp.ETAKnown = false
		resp.ETASource = "unknown"
	}

	schedSec := float64(scheduledWaitMS) / 1000.0
	resp.EstStartETASec = max(schedSec, resp.EstQueueWaitSec)
	if resp.ETAKnown {
		resp.EstFinishETASec = resp.EstStartETASec + execSec
	}
	return resp, nil
}

// ScopeStats walks the 256 stripes (locking one stripe at a time) and sums
// queue accounting metrics for all active pointers matching scope at level (L1..L4).
func (t *Table) ScopeStats(scope ScopePath, level uint8) ScopeStatsResp {
	if !isValidScopeLevel(level) {
		return ScopeStatsResp{}
	}
	nowMS := t.clock.NowMS()
	var resp ScopeStatsResp
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !pointerMatchesScopePath(ptr, scope, level) {
				continue
			}
			if ps.backlog() == 0 && ps.inProgCount == 0 && !ps.parked {
				continue
			}
			resp.PointerCount++
			resp.InProgCount += ps.inProgCount
			resp.ColdCount += ps.coldCount
			resp.FutureCount += ps.l0Count
			if ps.parked {
				resp.ParkedCount++
			}
			if ps.hw.Len() > 0 {
				var hwReady, hwFuture int64
				ps.hw.ForEach(func(e hotEntry) bool {
					if e.AtMS <= nowMS {
						hwReady++
					} else {
						hwFuture++
					}
					return true
				})
				resp.ReadyCount += hwReady
				resp.FutureCount += hwFuture
			}
		}
		st.mu.Unlock()
	}
	return resp
}

// ListPointers walks all 256 stripes (locking one stripe at a time, zero lock
// nesting) and returns summaries of ALL active live pointers matching scope at
// level (level == 0 returns all active pointers on the shard), including
// L0-only future pointers, parked pointers, paused pointers, and sequential-busy
// pointers.
func (t *Table) ListPointers(scope ScopePath, level uint8) []PointerSummary {
	if level != 0 && !isValidScopeLevel(level) {
		return nil
	}
	var out []PointerSummary
	var wheelOnlyIdxs []int
	var wheelTargets map[coldqueue.PointerHash]struct{}
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if level != 0 && !pointerMatchesScopePath(ptr, scope, level) {
				continue
			}
			if ps.backlog() == 0 && ps.inProgCount == 0 && !ps.parked {
				continue
			}
			minAt, hasMin := ps.minHotOrColdAtMS()
			if ps.l0Count > 0 {
				for _, ent := range t.l0.PeekForPointer(ptr, 0, 0) {
					if !hasMin || ent.Entry.AtMS < minAt {
						minAt = ent.Entry.AtMS
						hasMin = true
					}
				}
			}
			var parkWake int64
			if ps.parked {
				parkWake = ps.wakeAtMS
			}
			idx := len(out)
			out = append(out, PointerSummary{
				Pointer:          ptr,
				MinAtMS:          minAt,
				HotCount:         int64(ps.hw.Len()),
				L0Count:          ps.l0Count,
				ColdCount:        ps.coldCount,
				ColdWheelCount:   ps.coldWheelCount,
				InProgCount:      ps.inProgCount,
				ProvisionalCount: ps.provisionalCount,
				AwaitingConfirm:  ps.provisionalCount > 0,
				HoldUntilMS:      ps.provisionalHoldUntilMS,
				Parked:           ps.parked,
				ParkWakeAtMS:     parkWake,
				Paused:           t.scopeCtrl.IsPointerPaused(ptr),
				Sequential:       ps.sequential,
			})
			if !hasMin && ps.coldCount > 0 && ps.coldWheelCount == ps.coldCount {
				if wheelTargets == nil {
					wheelTargets = make(map[coldqueue.PointerHash]struct{})
				}
				wheelTargets[ptr.PointerHash()] = struct{}{}
				wheelOnlyIdxs = append(wheelOnlyIdxs, idx)
			}
		}
		st.mu.Unlock()
	}
	if len(wheelTargets) > 0 {
		t.trackerMu.Lock()
		minByPtr := t.tracker.ColdWheelMinAtByPointers(wheelTargets)
		t.trackerMu.Unlock()
		for _, idx := range wheelOnlyIdxs {
			if minAt, ok := minByPtr[out[idx].Pointer.PointerHash()]; ok {
				out[idx].MinAtMS = minAt
			}
		}
	}
	return out
}

// ReadyPointers returns a snapshot of all currently ready, non-parked,
// non-paused pointers across the 256 stripes with their MinAtMS, Count,
// resolved hierarchical Priority, and provisional-hold state.
func (t *Table) ReadyPointers() []ReadyEvent {
	var out []ReadyEvent
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !ps.isReady || ps.parked {
				continue
			}
			if t.scopeCtrl.IsPointerPaused(ptr) {
				continue
			}
			if !ps.canBeReady() {
				continue
			}
			minAt, hasMin := ps.minHotOrColdAtMS()
			if !hasMin {
				continue
			}
			out = append(out, ReadyEvent{
				Kind:             ReadyEventReady,
				Pointer:          ptr,
				MinAtMS:          minAt,
				Count:            ps.backlog(),
				Priority:         t.scopeCtrl.ResolvePriority(ptr),
				ProvisionalCount: ps.provisionalCount,
				AwaitingConfirm:  ps.provisionalCount > 0,
				HoldUntilMS:      ps.provisionalHoldUntilMS,
			})
		}
		st.mu.Unlock()
	}
	return out
}

// MutateItemByID mutates or deletes an item by ItemIDHash without requiring a
// LeaseToken or PointerKey, across HeadWindow, L0 wheel, ColdQueueStore, and InProg.
func (t *Table) MutateItemByID(ctx context.Context, req MutateItemByIDReq) error {
	if t.closed.Load() {
		return ErrClosed
	}
	if req.ItemIDHash == 0 || req.IdempotencyTTLMS < 0 {
		return ErrInvalidArg
	}
	if !req.Delete && !req.HasAtMS && !req.ResetAttempt {
		return ErrInvalidArg
	}

	const maxMutateRetries = 16
	for attempt := 0; attempt < maxMutateRetries; attempt++ {
		cur, curMutLSN, err := t.getItemWithMutLSN(ctx, req.ItemIDHash)
		if err != nil {
			return err
		}
		if req.UnleasedOnly && (cur.InProgress || cur.Location == ItemLocInProg) {
			return ErrItemLeased
		}

		nowMS := t.clock.NowMS()
		mut := Mutation{
			Op:                 OpMutateItemByID,
			ItemIDHash:         req.ItemIDHash,
			NowMS:              nowMS,
			MutateDelete:       req.Delete,
			IdempotencyTTLMS:   req.IdempotencyTTLMS,
			MutateHasAtMS:      req.HasAtMS,
			AtMS:               req.NewAtMS,
			MutateResetAttempt: req.ResetAttempt,
			MutateUnleasedOnly: req.UnleasedOnly,
		}

		var reservedArena int64
		if !req.Delete {
			finalAttempt := cur.Attempt
			if req.ResetAttempt {
				finalAttempt = 0
			}
			mut.ExpectedMutLSN = curMutLSN
			mut.MutateHasSnapshot = true
			mut.Pointer = cur.Pointer
			mut.GroupID = cur.GroupID
			mut.EnqueueLSN = cur.EnqueueLSN
			mut.Flags = cur.Flags
			mut.Attempt = finalAttempt
			mut.ScavengeCount = cur.ScavengeCount
			mut.ProvisionalExpiries = cur.ProvisionalExpiries
			mut.ItemID = cur.ItemID
			mut.ConstraintKeys = cur.ConstraintKeys
			mut.Payload = cur.Payload

			// When ColdQueueStore is configured, pre-reserve full packed item
			// bytes even if the item is currently Hot/L0 so that if it spills
			// to Cold before commit/apply, Cold->Hot promotion never fails with
			// unreserved ErrArenaFull.
			if cur.Location == ItemLocCold || t.cold != nil {
				newPacked := packedItemSize(cur.ItemID, cur.ConstraintKeys, cur.Payload)
				reservedArena, err = t.reserveArenaCapacity(newPacked)
				if err != nil {
					return err
				}
			}
		}

		rec, err := t.prepareOverlayRec([]Mutation{mut}, true)
		if err != nil {
			t.arena.ReleaseReserved(reservedArena)
			return err
		}
		rec.reservedArenaBytes.Store(reservedArena)
		s, err := t.stagePreparedLocked(rec)
		if err != nil {
			return err
		}
		finErr := t.log.Finish(ctx, s)
		if finErr != nil {
			t.releaseOverlayRec(rec)
			return finErr
		}
		out := t.waitOverlayOutcome(s.LSN, rec)
		t.releaseOverlayRec(rec)
		if out != nil && out.err != nil {
			if errors.Is(out.err, errMutateStaleSnapshot) && !req.Delete {
				continue
			}
			return out.err
		}
		return nil
	}
	return errMutateStaleSnapshot
}

// DetectExpiredLeases is the pure-read half of lease scavenging (no mutations).
func (t *Table) DetectExpiredLeases(nowMS int64, maxItems int) []ExpiredLease {
	if maxItems <= 0 {
		maxItems = 256
	}
	return t.inProg.DetectExpiredLeases(nowMS, maxItems)
}

// Scavenge detects expired active leases and stages explicit OpRequeue (or
// OpAckLease for canceled items) WAL records so followers never mutate on local
// timers.
func (t *Table) Scavenge(ctx context.Context, req ScavengeReq) (ScavengeResp, error) {
	if t.closed.Load() {
		return ScavengeResp{}, ErrClosed
	}
	maxItems := req.MaxItems
	if maxItems <= 0 {
		maxItems = 256
	}
	nowMS := t.clock.NowMS()
	expired := t.inProg.DetectExpiredLeases(nowMS, maxItems)
	if len(expired) == 0 {
		return ScavengeResp{}, nil
	}

	sim.BuggifyYield("queue.scavenge.before_stage")

	muts := make([]Mutation, 0, len(expired))
	var preResp ScavengeResp
	type deathRec struct {
		itemIDHash  uint64
		ptr         PointerKey
		clientID    string
		provisional bool
	}
	var deaths []deathRec

	for _, ex := range expired {
		canceled := false
		if t.tombstones.HasAny() {
			t.trackerMu.Lock()
			canceled = t.tombstones.IsColdItemCanceled(ex.Pointer.Scope.L4, ex.Pointer.PointerHash(), ex.GroupID, ex.ItemIDHash, ex.EnqueueLSN)
			t.trackerMu.Unlock()
		}
		if canceled {
			muts = append(muts, Mutation{
				Op:         OpAckLease,
				ItemIDHash: ex.ItemIDHash,
				LeaseToken: ex.LeaseToken,
				NowMS:      nowMS,
				IsScavenge: true,
			})
			preResp.DroppedCanceled++
		} else if ex.Provisional {
			// Provisional expiry (executor died before starting work): requeue at
			// original AtMS and increment ProvisionalExpiries (NOT ScavengeCount).
			muts = append(muts, Mutation{
				Op:                      OpRequeue,
				ItemIDHash:              ex.ItemIDHash,
				LeaseToken:              ex.LeaseToken,
				AtMS:                    ex.AtMS,
				NowMS:                   nowMS,
				ProvisionalExpiry:       true,
				IsScavenge:              true,
				ExpectedExpiresAtMS:     ex.LeaseExpiresAtMS,
				HasExpectedLeaseVersion: true,
				ExpectedLeaseVersion:    ex.LeaseVersion,
			})
			preResp.ProvisionalRequeued++
			preResp.Requeued++
			deaths = append(deaths, deathRec{itemIDHash: ex.ItemIDHash, ptr: ex.Pointer, clientID: ex.ClientID, provisional: true})
		} else {
			// Confirmed lease expiry (executor died mid-execution): increment
			// ScavengeCount; sequential pointers preserve head-of-line AtMS.
			newAt := nowMS + req.RequeueDelayMS
			st := t.stripeOf(ex.Pointer)
			st.mu.Lock()
			if ps := st.ptrs[ex.Pointer]; ps != nil && ps.sequential {
				newAt = ex.AtMS
			}
			st.mu.Unlock()

			muts = append(muts, Mutation{
				Op:                      OpRequeue,
				ItemIDHash:              ex.ItemIDHash,
				LeaseToken:              ex.LeaseToken,
				AtMS:                    newAt,
				NowMS:                   nowMS,
				ConfirmedScavenge:       true,
				IsScavenge:              true,
				ExpectedExpiresAtMS:     ex.LeaseExpiresAtMS,
				HasExpectedLeaseVersion: true,
				ExpectedLeaseVersion:    ex.LeaseVersion,
			})
			preResp.ConfirmedRequeued++
			preResp.Requeued++
			deaths = append(deaths, deathRec{itemIDHash: ex.ItemIDHash, ptr: ex.Pointer, clientID: ex.ClientID, provisional: false})
		}
	}

	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		return ScavengeResp{}, err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return ScavengeResp{}, err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return ScavengeResp{}, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return ScavengeResp{}, out.err
	}

	resp := preResp
	var scavengedSet map[uint64]struct{}
	if out != nil {
		resp = ScavengeResp{
			Requeued:            out.provisionalRequeued + out.confirmedRequeued,
			ProvisionalRequeued: out.provisionalRequeued,
			ConfirmedRequeued:   out.confirmedRequeued,
			DroppedCanceled:     out.droppedCanceled,
			ScavengeDropped:     out.scavengeDropped,
		}
		if len(out.scavengedIDs) > 0 {
			scavengedSet = make(map[uint64]struct{}, len(out.scavengedIDs))
			for _, id := range out.scavengedIDs {
				scavengedSet[id] = struct{}{}
			}
		}
	}
	for _, d := range deaths {
		if out != nil {
			if _, ok := scavengedSet[d.itemIDHash]; !ok {
				continue
			}
		}
		t.telemetry.RecordScavenge(nowMS, d.ptr, d.clientID, d.provisional)
	}
	return resp, nil
}

// CollectExpiredParks returns parked pointers whose WakeAtMS <= nowMS (pure read).
func (t *Table) CollectExpiredParks(nowMS int64) []PointerKey {
	return t.l0.CollectExpiredParks(nowMS)
}

// UnparkExpired stages explicit OpUnparkBucket WAL records for every parked
// pointer whose WakeAtMS <= nowMS.
func (t *Table) UnparkExpired(ctx context.Context, nowMS int64) (int, error) {
	if t.closed.Load() {
		return 0, ErrClosed
	}
	expired := t.l0.CollectExpiredParks(nowMS)
	if len(expired) == 0 {
		return 0, nil
	}
	muts := make([]Mutation, 0, len(expired))
	for _, ptr := range expired {
		muts = append(muts, Mutation{
			Op:                  OpUnparkBucket,
			GroupScope:          ptr.Scope.L4,
			Pointer:             ptr,
			HasPointer:          true,
			ConditionalOnExpiry: true,
			NowMS:               nowMS,
		})
	}
	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		return 0, err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return 0, err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return 0, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return 0, out.err
	}
	return len(expired), nil
}

// ItemsByGroup returns all live tracked jobs for groupID in O(1).
func (t *Table) ItemsByGroup(_ context.Context, groupID [16]byte) (ItemsByGroupResp, error) {
	if t.closed.Load() {
		return ItemsByGroupResp{}, ErrClosed
	}
	t.trackerMu.Lock()
	refs := t.tracker.GetGroup(groupID)
	items := make([]GroupJobSummary, 0, len(refs))
	for _, r := range refs {
		ptr, _ := t.tracker.LookupPointer(r.PointerHash)
		var loc coldqueue.ColdLocHint
		if r.StateFlags&jobFlagHasColdLoc != 0 {
			loc = coldqueue.ColdLocHint{
				BlockID:    r.ColdBlockID,
				BlockEpoch: r.ColdBlockEpoch,
				SlotOrPage: r.ColdSlot,
				BlockType:  r.ColdBlkType,
				Valid:      true,
			}
		}
		items = append(items, GroupJobSummary{
			ItemIDHash:  r.ItemIDHash,
			PointerHash: r.PointerHash,
			Pointer:     ptr,
			AtMS:        r.AtMS,
			EnqueueLSN:  r.EnqueueLSN,
			InProg:      r.StateFlags&jobFlagInProg != 0,
			InL0:        r.StateFlags&jobFlagInL0 != 0,
			InCold:      r.StateFlags&jobFlagInCold != 0,
			ColdLoc:     loc,
		})
	}
	t.trackerMu.Unlock()
	return ItemsByGroupResp{GroupID: groupID, Items: items}, nil
}

// GroupSketches returns a snapshot of the DRAM observability sketches for groupScope.
func (t *Table) GroupSketches(groupScope [16]byte) (GroupSketchesSnapshot, bool) {
	return t.telemetry.GroupSketches(groupScope)
}

// ClientDeathStats returns a mergeable snapshot of per-client death metrics and
// bounded Top-K death/zombie sketches (pure DRAM, 0 NVMe/WAL).
func (t *Table) ClientDeathStats() ClientDeathSnapshot {
	return t.telemetry.ClientDeathSnapshot()
}

// RotateSketches rotates cur -> prev on all active HyperLogLog windows.
func (t *Table) RotateSketches() {
	t.telemetry.RotateHLL()
}

// GCTombstones purges tombstones and BulkCancelRules older than all live cold
// blocks, retained WAL segments, and active catchup snapshots.
func (t *Table) GCTombstones(minLiveBlockEpoch, walOldestRetainedLSN, minCatchupSnapLSN uint64) int {
	t.reclaimMu.Lock()
	defer t.reclaimMu.Unlock()
	t.trackerMu.Lock()
	defer t.trackerMu.Unlock()
	return t.tombstones.GC(minLiveBlockEpoch, walOldestRetainedLSN, minCatchupSnapLSN)
}

// Stats returns exact queue accounting and resource conservation metrics.
func (t *Table) Stats() QueueStats {
	t.trackerMu.Lock()
	cg := int64(t.tombstones.groups.occupied)
	ci := int64(t.tombstones.items.occupied)
	cp := int64(t.tombstones.pointers.occupied)
	br := int64(len(t.tombstones.rules))
	t.trackerMu.Unlock()

	return QueueStats{
		BacklogSize:        t.backlogSize.Load(),
		InProgCount:        t.inProgCount.Load(),
		ReadyPointerCount:  t.readyPointerCount.Load(),
		ParkedPointerCount: t.l0.ParkedCount(),
		HotItemCount:       t.hotItemCount.Load(),
		L0ItemCount:        t.l0ItemCount.Load(),
		ColdItemCount:      t.coldItemCount.Load(),
		AllocatedHotChunks: t.arena.AllocatedChunks(),
		AllocatedHotBytes:  t.arena.AllocatedBytes(),
		AdaptiveKHot:       t.AdaptiveKHot(),
		OverlayBytes:       t.overlayUsed.Load(),
		CommittedLSN:       t.committed.Load(),
		PersistedCommitLSN: t.persistedCommitLSN.Load(),
		AppliedLSN:         t.appliedLSN.Load(),
		CheckpointLSN:      t.checkpointLSN.Load(),
		CanceledGroups:     cg,
		CanceledItems:      ci,
		CanceledPointers:   cp,
		BulkCancelRules:    br,
		ScavengeDropped:    t.scavengeDropped.Load(),
	}
}

// Close releases all off-heap mmap arenas, tracker tables, and tombstone tables.
func (t *Table) Close() error {
	if !t.closed.CompareAndSwap(false, true) {
		return nil
	}
	if obs, ok := t.cold.(coldqueue.ColdLocObserver); ok {
		obs.SetLocUpdateHandler(t.vshard, nil)
	}
	// Release any remaining uncommitted overlay records under coldGateMu -> cmu
	// so any in-flight off-cmu spill/refill completes before teardown.
	t.coldGateMu.Lock()
	t.cmu.Lock()
	t.qmu.Lock()
	r := t.overlayHead
	t.overlayHead = nil
	t.overlayTail = nil
	t.qmu.Unlock()
	for r != nil {
		next := r.next
		r.next = nil
		t.releaseOverlayReserved(r)
		t.releaseOverlayRec(r)
		r = next
	}
	t.pendingColdOps = nil
	t.hasPendingColdOps.Store(false)
	t.poppedByRefillDedup = nil
	t.cmu.Unlock()
	t.coldGateMu.Unlock()

	t.seenRing.Clear()
	t.scopeCtrl.Clear()
	e1 := t.arena.Close()
	t.trackerMu.Lock()
	e2 := t.tracker.Close()
	e3 := t.tombstones.Close()
	t.trackerMu.Unlock()
	if e1 != nil {
		return e1
	}
	if e2 != nil {
		return e2
	}
	return e3
}

// ============================================================================
// Pure Clockless Apply Path (called by AdvanceCommit / Apply / Commit)
// ============================================================================

func cloneBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp
}

// applyRecordLocked deterministically applies all mutations in one committed
// WAL record without reading any clock or RNG. Caller holds cmu (QueueCommit).
//
// Returns (outcome, infraErr). Deterministic logical rejections (e.g.
// ErrInvalidLease, ErrDuplicateItem, ErrCanceled) are recorded in outcome.err
// with infraErr == nil so appliedLSN advances identically across all replicas.
// Local capacity failures (ErrArenaFull) return non-nil infraErr without
// mutating state so drainCommittedLocked retains the record and does NOT
// advance appliedLSN.
func (t *Table) applyRecordLocked(lsn uint64, muts []Mutation, wantOutcome bool, rec *overlayRec) (*applyOutcome, error) {
	var out *applyOutcome
	if wantOutcome {
		out = &applyOutcome{}
	}
	if len(muts) == 0 {
		return out, nil
	}

	// Atomic all-or-nothing CommitLease ([OpAckLease, OpEnqueue...]).
	if len(muts) > 1 && muts[0].Op == OpAckLease && muts[1].Op == OpEnqueue {
		err := t.applyCommitLeaseLocked(lsn, muts, out, rec)
		return out, err
	}

	// Atomic Enqueue with piggybacked priority hint ([OpSetScopePriority, OpEnqueue]
	// or [OpEnqueue, OpSetScopePriority]): OpSetScopePriority must ONLY take effect
	// if OpEnqueue passes all validation (duplicate/idempotent/canceled) and arena
	// allocation succeeds!
	if len(muts) == 2 {
		obsHash, obsSample := rec.enqueueObsAt(0)
		if muts[0].Op == OpSetScopePriority && muts[1].Op == OpEnqueue {
			err := t.applyEnqueueLocked(lsn, &muts[1], &muts[0], out, obsHash, obsSample)
			return out, err
		}
		if muts[0].Op == OpEnqueue && muts[1].Op == OpSetScopePriority {
			err := t.applyEnqueueLocked(lsn, &muts[0], &muts[1], out, obsHash, obsSample)
			return out, err
		}
	}

	// Atomic UnclaimAndPark ([OpUnclaim..., OpParkBucket?]): validate all
	// LeaseTokens, pointer ownership, and uniqueness before mutating any lease
	// or parking the pointer.
	if muts[0].Op == OpUnclaim {
		seenUnclaim := make(map[uint64]struct{}, len(muts))
		for i := range muts {
			if muts[i].Op != OpUnclaim {
				continue
			}
			if _, dup := seenUnclaim[muts[i].ItemIDHash]; dup {
				if out != nil {
					out.err = ErrInvalidArg
				}
				return out, nil
			}
			seenUnclaim[muts[i].ItemIDHash] = struct{}{}
			cur, ok := t.inProg.Validate(muts[i].ItemIDHash, muts[i].LeaseToken)
			if !ok {
				if out != nil {
					out.err = ErrInvalidLease
				}
				return out, nil
			}
			if cur.Pointer != muts[i].Pointer {
				if out != nil {
					out.err = ErrInvalidArg
				}
				return out, nil
			}
		}
	}

	// Pre-allocate arena handles for all fromCold OpClaims in a ClaimBatch
	// BEFORE mutating OpUnparkBucket or any earlier OpClaim so ErrArenaFull
	// never leaves partial mutations before returning.
	type preAllocClaim struct {
		handle ArenaHandle
		encLen uint32
	}
	var preClaimHandles map[int]preAllocClaim
	hasClaimOp := false
	for i := range muts {
		if muts[i].Op == OpClaim {
			hasClaimOp = true
			break
		}
	}
	if hasClaimOp {
		for i := range muts {
			m := &muts[i]
			if m.Op != OpClaim {
				continue
			}
			if t.scopeCtrl.IsPointerPaused(m.Pointer) {
				continue
			}
			st := t.stripeOf(m.Pointer)
			st.mu.Lock()
			ps := st.ptrs[m.Pointer]
			needColdAlloc := false
			if ps != nil && !ps.hw.HasID(m.ItemIDHash) && !t.l0.Has(m.ItemIDHash) {
				cutoffMS := claimCutoffMS(m.NowMS, m.LookaheadMS)
				t.trackerMu.Lock()
				if ref, _, ok := t.tracker.GetByItem(m.ItemIDHash); ok &&
					ref.StateFlags&jobFlagInCold != 0 &&
					ref.PointerHash == m.Pointer.PointerHash() &&
					(m.ExpectedMutLSN == 0 || ref.mutLSN() == m.ExpectedMutLSN) &&
					ref.AtMS <= cutoffMS {
					needColdAlloc = true
				}
				t.trackerMu.Unlock()
			}
			st.mu.Unlock()
			if needColdAlloc {
				h, encLen, err := t.arena.AllocPackedItem(m.ItemID, m.ConstraintKeys, m.Payload)
				if err != nil {
					for _, pa := range preClaimHandles {
						_ = t.arena.Free(pa.handle)
					}
					if errors.Is(err, errArenaOutOfMemory) {
						err = ErrArenaFull
					}
					if out != nil {
						out.err = err
					}
					return out, err
				}
				if preClaimHandles == nil {
					preClaimHandles = make(map[int]preAllocClaim)
				}
				preClaimHandles[i] = preAllocClaim{handle: h, encLen: encLen}
			}
		}
		if len(preClaimHandles) > 0 {
			defer func() {
				for _, pa := range preClaimHandles {
					if pa.handle != InvalidArenaHandle {
						_ = t.arena.Free(pa.handle)
					}
				}
			}()
		}
	}

	// Detect scavenge batch so OpAckLease inside a Scavenge batch updates
	// droppedCanceled/scavenged rather than setting out.err = ErrInvalidLease on
	// an already-acked or already-canceled item.
	isScavengeBatch := false
	for i := range muts {
		if (muts[i].Op == OpRequeue || muts[i].Op == OpRequeueV2 || muts[i].Op == OpAckLease) && muts[i].IsScavenge {
			isScavengeBatch = true
			break
		}
	}

	enqIdx := 0
	for i := range muts {
		m := &muts[i]
		switch m.Op {
		case OpEnqueue:
			obsHash, obsSample := rec.enqueueObsAt(enqIdx)
			enqIdx++
			if err := t.applyEnqueueLocked(lsn, m, nil, out, obsHash, obsSample); err != nil {
				return out, err
			}
		case OpClaim:
			var paHandle ArenaHandle
			var paLen uint32
			if pa, ok := preClaimHandles[i]; ok {
				paHandle = pa.handle
				paLen = pa.encLen
				delete(preClaimHandles, i)
			}
			if err := t.applyClaimLocked(lsn, m, out, paHandle, paLen); err != nil {
				return out, err
			}
		case OpExtendLease:
			t.applyExtendLeaseLocked(lsn, m, out)
		case OpAckLease:
			acked, _ := t.applyAckLeaseLocked(m, false)
			if out != nil {
				if acked {
					out.acked = true
					out.droppedCanceled++
					out.scavenged++
				} else if !isScavengeBatch && len(muts) == 1 {
					out.err = ErrInvalidLease
				}
			}
		case OpUnclaim:
			if err := t.applyUnclaimLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, err
			}
		case OpRequeue, OpRequeueV2:
			if err := t.applyRequeueLocked(lsn, m, out); err != nil {
				return out, err
			}
		case OpCancelGroup:
			if err := t.applyCancelGroupLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, err
			}
		case OpCancelItem:
			if err := t.applyCancelItemLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, err
			}
		case OpCancelPointer:
			if err := t.applyCancelPointerLocked(lsn, m); err != nil {
				if out != nil {
					out.err = err
				}
				return out, err
			}
		case OpBulkCancel:
			t.applyBulkCancelLocked(lsn, m)
		case OpParkBucket:
			t.applyParkBucketLocked(m)
		case OpUnparkBucket:
			t.applyUnparkBucketLocked(m)
		case OpSetScopePriority:
			t.applySetScopePriorityLocked(m)
		case OpPauseScope:
			t.applyPauseScopeLocked(m)
		case OpUnpauseScope:
			t.applyUnpauseScopeLocked(m)
		case OpMutateItemByID:
			if err := t.applyMutateItemByIDLocked(lsn, m, out); err != nil {
				return out, err
			}
		}
	}
	return out, nil
}

// applyCommitLeaseLocked applies CommitLease(P, [S1..Sn]) all-or-nothing:
//  1. Validate P's LeaseToken under QueueInProg.
//  2. Validate ALL successors S1..Sn (duplicates, canceled, intra-batch dups).
//  3. Pre-allocate ALL arena handles before mutating ANY state.
//     If arena allocation fails, free all pre-allocated handles and return
//     ErrArenaFull WITHOUT mutating P or advancing appliedLSN.
//  4. Only when all validations and allocations succeed, commit Ack(P) + Enqueue(S1..Sn).
func (t *Table) applyCommitLeaseLocked(lsn uint64, muts []Mutation, out *applyOutcome, rec *overlayRec) error {
	ackMut := &muts[0]
	rest := muts[1:]
	splitIdx := 0
	for splitIdx < len(rest) && rest[splitIdx].Op == OpEnqueue {
		splitIdx++
	}
	succs := rest[:splitIdx]
	prioMuts := rest[splitIdx:]
	for i := range prioMuts {
		if prioMuts[i].Op != OpSetScopePriority {
			if out != nil {
				out.err = ErrInvalidArg
			}
			return nil
		}
	}

	// 1. Validate P's LeaseToken first.
	if _, ok := t.inProg.Validate(ackMut.ItemIDHash, ackMut.LeaseToken); !ok {
		if out != nil {
			out.err = ErrInvalidLease
		}
		return nil
	}

	// 2. Validate ALL successors before mutating any state.
	seen := make(map[uint64]struct{}, len(succs))
	for i := range succs {
		s := &succs[i]
		if s.Op != OpEnqueue {
			if out != nil {
				out.err = ErrInvalidArg
			}
			return nil
		}
		if s.ItemIDHash == ackMut.ItemIDHash {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		if _, dup := seen[s.ItemIDHash]; dup {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		seen[s.ItemIDHash] = struct{}{}

		if _, leased := t.inProg.Get(s.ItemIDHash); leased {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		if t.l0.Has(s.ItemIDHash) {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		st := t.stripeOf(s.Pointer)
		st.mu.Lock()
		dupHot := false
		if ps := st.ptrs[s.Pointer]; ps != nil && ps.hw.HasID(s.ItemIDHash) {
			dupHot = true
		}
		st.mu.Unlock()
		if dupHot {
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
	}

	t.trackerMu.Lock()
	var logicalErr error
	var trackerGrowErr error
	for i := range succs {
		s := &succs[i]
		if _, _, tracked := t.tracker.GetByItem(s.ItemIDHash); tracked {
			logicalErr = ErrDuplicateItem
			break
		}
		t.seenRing.Prune(msToSec(s.NowMS))
		if t.seenRing.Contains(s.ItemIDHash, msToSec(s.NowMS)) {
			logicalErr = ErrIdempotentDuplicate
			break
		}
		if t.tombstones.HasAny() {
			if _, ok := t.tombstones.IsGroupCanceled(s.GroupID); ok {
				logicalErr = ErrCanceled
				break
			}
			if _, ok := t.tombstones.IsItemCanceled(s.ItemIDHash); ok {
				logicalErr = ErrCanceled
				break
			}
			if _, ok := t.tombstones.IsPointerCanceled(s.Pointer.PointerHash()); ok {
				logicalErr = ErrCanceled
				break
			}
		}
	}
	if logicalErr == nil {
		trackerGrowErr = t.tracker.EnsureCapacity(len(succs))
	}
	t.trackerMu.Unlock()
	if logicalErr != nil {
		if out != nil {
			out.err = logicalErr
		}
		return nil
	}
	if trackerGrowErr != nil {
		if out != nil {
			out.err = trackerGrowErr
		}
		return trackerGrowErr
	}

	// 3. Pre-allocate ALL arena handles before mutating ANY state.
	handles := make([]ArenaHandle, len(succs))
	encLens := make([]uint32, len(succs))
	for i := range succs {
		s := &succs[i]
		h, encLen, err := t.arena.AllocPackedItem(s.ItemID, s.ConstraintKeys, s.Payload)
		if err != nil {
			for j := 0; j < i; j++ {
				_ = t.arena.Free(handles[j])
			}
			if errors.Is(err, errArenaOutOfMemory) {
				err = ErrArenaFull
			}
			if out != nil {
				out.err = err
			}
			return err
		}
		handles[i] = h
		encLens[i] = encLen
	}

	// 4. All validations and allocations succeeded: commit Ack(P) + PriorityHints + Enqueue(S1..Sn).
	// Defer pruning ackedPtr until after all successor items are inserted so
	// same-pointer CommitLease preserves per-bucket telemetry (EWMA, sketches).
	acked, ackedPtr := t.applyAckLeaseLocked(ackMut, true)
	if !acked {
		for _, h := range handles {
			_ = t.arena.Free(h)
		}
		if out != nil {
			out.err = ErrInvalidLease
		}
		return nil
	}
	if out != nil {
		out.acked = true
	}
	for i := range prioMuts {
		t.applySetScopePriorityLocked(&prioMuts[i])
	}
	for i := range succs {
		obsHash, obsSample := rec.enqueueObsAt(i)
		t.commitPreallocatedEnqueueLocked(lsn, &succs[i], handles[i], encLens[i], obsHash, obsSample)
	}
	ackSt := t.stripeOf(ackedPtr)
	ackSt.mu.Lock()
	if ps := ackSt.ptrs[ackedPtr]; ps != nil {
		t.maybePrunePointerLocked(ackSt, ps)
	}
	ackSt.mu.Unlock()
	return nil
}

func (t *Table) commitPreallocatedEnqueueLocked(lsn uint64, m *Mutation, h ArenaHandle, encLen uint32, obsRawKeyHash uint64, obsKeySample []byte) {
	var events []ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	if pe, ok := st.pendingEnqueues[m.ItemIDHash]; ok && pe.lsn <= lsn {
		delete(st.pendingEnqueues, m.ItemIDHash)
	}
	ps := t.getOrCreatePointerLocked(st, m.Pointer)
	if m.Sequential {
		ps.sequential = true
	}

	entry := hotEntry{
		AtMS:        m.AtMS,
		ItemIDHash:  m.ItemIDHash,
		GroupID:     m.GroupID,
		EnqueueLSN:  lsn,
		LastMutLSN:  lsn,
		Flags:       m.Flags,
		Attempt:     m.Attempt,
		ArenaHandle: h,
		EncodedLen:  encLen,
	}

	oldDepth := ps.backlog()
	toL0 := m.AtMS > m.NowMS+L0ImmediateHorizonMS
	if toL0 {
		farFuture := m.AtMS > m.NowMS+L0MaxHorizonMS
		added, _ := t.l0.Add(m.Pointer, entry, farFuture)
		if !added {
			_ = t.arena.Free(h)
			st.mu.Unlock()
			return
		}
		ps.l0Count++
		t.l0ItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		t.tracker.RegisterPointer(m.Pointer)
		_ = t.tracker.Upsert(m.GroupID, JobRef{
			ItemIDHash:  m.ItemIDHash,
			PointerHash: m.Pointer.PointerHash(),
			AtMS:        m.AtMS,
			EnqueueLSN:  lsn,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInL0,
		})
		t.trackerMu.Unlock()
	} else {
		if !ps.hw.Insert(entry) {
			_ = t.arena.Free(h)
			st.mu.Unlock()
			return
		}
		t.hotItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		t.tracker.RegisterPointer(m.Pointer)
		_ = t.tracker.Upsert(m.GroupID, JobRef{
			ItemIDHash:  m.ItemIDHash,
			PointerHash: m.Pointer.PointerHash(),
			AtMS:        m.AtMS,
			EnqueueLSN:  lsn,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInHot,
		})
		t.trackerMu.Unlock()
		t.updatePointerReadinessLocked(ps, &events)
	}
	if obsRawKeyHash != 0 {
		ps.observeRawKeyLocked(obsRawKeyHash, obsKeySample)
	}
	newDepth := ps.backlog()
	st.mu.Unlock()

	t.bufferTelemetryLocked(m.Pointer.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	t.emitEvents(events)
}

func (t *Table) applyEnqueueLocked(lsn uint64, m *Mutation, prioMut *Mutation, out *applyOutcome, obsRawKeyHash uint64, obsKeySample []byte) error {
	var events []ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	if pe, ok := st.pendingEnqueues[m.ItemIDHash]; ok && pe.lsn <= lsn {
		delete(st.pendingEnqueues, m.ItemIDHash)
	}
	// Skip live duplicates (returning ExistingGroupID), post-ack idempotent
	// duplicates, or already-canceled entries deterministically before allocating.
	if ps := st.ptrs[m.Pointer]; ps != nil {
		if existing, dup := ps.hw.GetByID(m.ItemIDHash); dup {
			st.mu.Unlock()
			if out != nil {
				out.err = ErrDuplicateItem
				out.existingGroupID = existing.GroupID
			}
			return nil
		}
	}
	if ip, leased := t.inProg.Get(m.ItemIDHash); leased {
		st.mu.Unlock()
		if out != nil {
			out.err = ErrDuplicateItem
			out.existingGroupID = ip.GroupID
		}
		return nil
	}
	t.trackerMu.Lock()
	_, existingGID, tracked := t.tracker.GetByItem(m.ItemIDHash)
	if tracked {
		t.trackerMu.Unlock()
		st.mu.Unlock()
		if out != nil {
			out.err = ErrDuplicateItem
			out.existingGroupID = existingGID
		}
		return nil
	}
	t.seenRing.Prune(msToSec(m.NowMS))
	if t.seenRing.Contains(m.ItemIDHash, msToSec(m.NowMS)) {
		t.trackerMu.Unlock()
		st.mu.Unlock()
		if out != nil {
			out.err = ErrIdempotentDuplicate
		}
		return nil
	}
	if t.tombstones.HasAny() {
		if _, ok := t.tombstones.IsGroupCanceled(m.GroupID); ok {
			t.trackerMu.Unlock()
			st.mu.Unlock()
			if out != nil {
				out.err = ErrCanceled
			}
			return nil
		}
		if _, ok := t.tombstones.IsItemCanceled(m.ItemIDHash); ok {
			t.trackerMu.Unlock()
			st.mu.Unlock()
			if out != nil {
				out.err = ErrCanceled
			}
			return nil
		}
		if _, ok := t.tombstones.IsPointerCanceled(m.Pointer.PointerHash()); ok {
			t.trackerMu.Unlock()
			st.mu.Unlock()
			if out != nil {
				out.err = ErrCanceled
			}
			return nil
		}
	}
	if err := t.tracker.EnsureCapacity(1); err != nil {
		t.trackerMu.Unlock()
		st.mu.Unlock()
		if out != nil {
			out.err = err
		}
		return err
	}
	t.trackerMu.Unlock()

	h, encLen, err := t.arena.AllocPackedItem(m.ItemID, m.ConstraintKeys, m.Payload)
	if err != nil {
		st.mu.Unlock()
		if errors.Is(err, errArenaOutOfMemory) {
			err = ErrArenaFull
		}
		if out != nil {
			out.err = err
		}
		return err
	}

	ps := t.getOrCreatePointerLocked(st, m.Pointer)
	if m.Sequential {
		ps.sequential = true
	}

	entry := hotEntry{
		AtMS:        m.AtMS,
		ItemIDHash:  m.ItemIDHash,
		GroupID:     m.GroupID,
		EnqueueLSN:  lsn,
		LastMutLSN:  lsn,
		Flags:       m.Flags,
		Attempt:     m.Attempt,
		ArenaHandle: h,
		EncodedLen:  encLen,
	}

	oldDepth := ps.backlog()
	toL0 := m.AtMS > m.NowMS+L0ImmediateHorizonMS
	if toL0 {
		farFuture := m.AtMS > m.NowMS+L0MaxHorizonMS
		added, _ := t.l0.Add(m.Pointer, entry, farFuture)
		if !added {
			_ = t.arena.Free(h)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		ps.l0Count++
		t.l0ItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		t.tracker.RegisterPointer(m.Pointer)
		_ = t.tracker.Upsert(m.GroupID, JobRef{
			ItemIDHash:  m.ItemIDHash,
			PointerHash: m.Pointer.PointerHash(),
			AtMS:        m.AtMS,
			EnqueueLSN:  lsn,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInL0,
		})
		t.trackerMu.Unlock()
		if prioMut != nil {
			t.applySetScopePriorityLocked(prioMut)
		}
	} else {
		if !ps.hw.Insert(entry) {
			_ = t.arena.Free(h)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			if out != nil {
				out.err = ErrDuplicateItem
			}
			return nil
		}
		t.hotItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		t.tracker.RegisterPointer(m.Pointer)
		_ = t.tracker.Upsert(m.GroupID, JobRef{
			ItemIDHash:  m.ItemIDHash,
			PointerHash: m.Pointer.PointerHash(),
			AtMS:        m.AtMS,
			EnqueueLSN:  lsn,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInHot,
		})
		t.trackerMu.Unlock()
		if prioMut != nil {
			t.applySetScopePriorityLocked(prioMut)
		}
		t.updatePointerReadinessLocked(ps, &events)
	}
	if obsRawKeyHash != 0 {
		ps.observeRawKeyLocked(obsRawKeyHash, obsKeySample)
	}
	newDepth := ps.backlog()
	st.mu.Unlock()

	t.bufferTelemetryLocked(m.Pointer.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	t.emitEvents(events)
	return nil
}

func claimCutoffMS(nowMS, lookaheadMS int64) int64 {
	if lookaheadMS > 0 && nowMS > math.MaxInt64-lookaheadMS {
		return math.MaxInt64
	}
	if lookaheadMS < 0 && nowMS < math.MinInt64-lookaheadMS {
		return math.MinInt64
	}
	return nowMS + lookaheadMS
}

func (t *Table) applyClaimLocked(lsn uint64, m *Mutation, out *applyOutcome, preAllocHandle ArenaHandle, preAllocLen uint32) error {
	freePreAlloc := func() {
		if preAllocHandle != InvalidArenaHandle {
			_ = t.arena.Free(preAllocHandle)
			preAllocHandle = InvalidArenaHandle
		}
	}
	var events []ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	if pLSN, ok := st.pendingClaims[m.ItemIDHash]; ok && pLSN <= lsn {
		delete(st.pendingClaims, m.ItemIDHash)
	}
	if pLSN, ok := st.pendingSeqClaim[m.Pointer]; ok && pLSN <= lsn {
		delete(st.pendingSeqClaim, m.Pointer)
	}
	ps := st.ptrs[m.Pointer]
	if ps == nil {
		st.mu.Unlock()
		freePreAlloc()
		return nil
	}
	if m.Sequential {
		ps.sequential = true
	}
	// Re-check parking, scope pause, and sequential exclusivity at commit/apply
	// time (guards against racing ParkBucket, PauseScope, or competing ClaimBatch).
	if ps.parked || t.scopeCtrl.IsPointerPaused(m.Pointer) {
		st.mu.Unlock()
		freePreAlloc()
		return nil
	}
	if ps.sequential && ps.inProgCount > 0 {
		st.mu.Unlock()
		freePreAlloc()
		return nil
	}

	cutoffMS := claimCutoffMS(m.NowMS, m.LookaheadMS)

	// Validate item strictly inside ps.hw of m.Pointer (or matching pointer/
	// revision/schedule/sequential-head in L0/Cold strictly for deterministic
	// follower/WAL replay where volatile L0 promotion or cold refill did not run).
	var entry hotEntry
	var fromL0, fromCold, fromColdWheel bool
	var coldDecBlock uint32
	var coldDecEpoch uint64
	var coldDecEnqLSN uint64
	var coldDecMutLSN uint64
	var hasColdDec bool
	if cand, ok := ps.hw.GetByID(m.ItemIDHash); ok {
		if m.ExpectedMutLSN != 0 && cand.mutLSN() != m.ExpectedMutLSN {
			st.mu.Unlock()
			freePreAlloc()
			return nil
		}
		if cand.AtMS > cutoffMS {
			st.mu.Unlock()
			freePreAlloc()
			return nil
		}
		if ps.sequential {
			minEntry, hasMin := ps.hw.PeekMin()
			if !hasMin || minEntry.ItemIDHash != m.ItemIDHash {
				st.mu.Unlock()
				freePreAlloc()
				return nil
			}
			if ps.l0Count > 0 && t.l0.HasEarlierForPointer(m.Pointer, cand.AtMS, cand.ItemIDHash) {
				st.mu.Unlock()
				freePreAlloc()
				return nil
			}
		}
		deleted, delOK := ps.hw.DeleteByID(m.ItemIDHash)
		if !delOK {
			st.mu.Unlock()
			freePreAlloc()
			return nil
		}
		entry = deleted
		freePreAlloc()
	} else {
		var l0Ent l0Entry
		var gotL0 bool
		if ps.l0Count > 0 {
			hwMin, hasHWMin := ps.hw.PeekMin()
			l0Ent, gotL0 = t.l0.RemoveIf(m.ItemIDHash, ps.sequential, func(ent l0Entry) bool {
				if ent.Pointer != m.Pointer {
					return false
				}
				if m.ExpectedMutLSN != 0 && ent.Entry.mutLSN() != m.ExpectedMutLSN {
					return false
				}
				if ent.Entry.AtMS > cutoffMS {
					return false
				}
				if ps.sequential && hasHWMin && hotEntryLess(hwMin, ent.Entry) {
					return false
				}
				return true
			})
		}
		if gotL0 {
			entry = l0Ent.Entry
			fromL0 = true
			freePreAlloc()
		} else {
			// Check if tracked as a live cold item on m.Pointer (e.g., follower
			// independently spilled or replay after checkpoint where item was in
			// ColdQueueStore).
			t.trackerMu.Lock()
			ref, _, ok := t.tracker.GetByItem(m.ItemIDHash)
			t.trackerMu.Unlock()
			if !ok || ref.StateFlags&jobFlagInCold == 0 || ref.PointerHash != m.Pointer.PointerHash() {
				st.mu.Unlock()
				freePreAlloc()
				return nil
			}
			if m.ExpectedMutLSN != 0 && ref.mutLSN() != m.ExpectedMutLSN {
				st.mu.Unlock()
				freePreAlloc()
				return nil
			}
			if ref.AtMS > cutoffMS {
				st.mu.Unlock()
				freePreAlloc()
				return nil
			}
			if ps.sequential {
				if minEntry, hasMin := ps.hw.PeekMin(); hasMin && hotEntryCompareKey(minEntry, m.AtMS, m.ItemIDHash) < 0 {
					st.mu.Unlock()
					freePreAlloc()
					return nil
				}
				if ps.l0Count > 0 && t.l0.HasEarlierForPointer(m.Pointer, m.AtMS, m.ItemIDHash) {
					st.mu.Unlock()
					freePreAlloc()
					return nil
				}
			}
			h := preAllocHandle
			encLen := preAllocLen
			preAllocHandle = InvalidArenaHandle
			if h == InvalidArenaHandle {
				var err error
				h, encLen, err = t.arena.AllocPackedItem(m.ItemID, m.ConstraintKeys, m.Payload)
				if err != nil {
					st.mu.Unlock()
					if errors.Is(err, errArenaOutOfMemory) {
						err = ErrArenaFull
					}
					if out != nil {
						out.err = err
					}
					return err
				}
			}
			entry = hotEntry{
				AtMS:                m.AtMS,
				ItemIDHash:          m.ItemIDHash,
				GroupID:             m.GroupID,
				EnqueueLSN:          m.EnqueueLSN,
				LastMutLSN:          lsn,
				Flags:               m.Flags,
				Attempt:             m.Attempt,
				ScavengeCount:       m.ScavengeCount,
				ProvisionalExpiries: m.ProvisionalExpiries,
				ArenaHandle:         h,
				EncodedLen:          encLen,
			}
			fromCold = true
			fromColdWheel = isColdWheelRef(ref)
			if ref.StateFlags&jobFlagHasColdLoc != 0 {
				coldDecBlock = ref.ColdBlockID
				coldDecEpoch = ref.ColdBlockEpoch
				coldDecEnqLSN = ref.EnqueueLSN
				coldDecMutLSN = ref.mutLSN()
				hasColdDec = true
			}
		}
	}

	t.seenRing.Prune(msToSec(m.NowMS))
	oldDepth := ps.backlog()
	switch {
	case fromL0:
		if ps.l0Count > 0 {
			ps.l0Count--
		}
		t.l0ItemCount.Add(-1)
	case fromCold:
		st.markColdDirtyLocked(m.Pointer.PointerHash())
		if ps.coldCount > 0 {
			ps.coldCount--
		}
		if fromColdWheel && ps.coldWheelCount > 0 {
			ps.coldWheelCount--
		}
		if ps.coldCount == 0 {
			ps.coldWheelCount = 0
			ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
			ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
			ps.normPoppedMaxAtMS = emptyColdTailMaxMS
		}
		t.coldItemCount.Add(-1)
	default:
		oldDepth++ // restore pre-delete backlog for sketch delta
		t.hotItemCount.Add(-1)
	}
	t.backlogSize.Add(-1)
	ps.inProgCount++
	if m.Provisional {
		ps.addProvisionalLocked(m.LeaseExpiresAt)
	}
	t.inProgCount.Add(1)

	// Keep nextLeaseToken >= observed LeaseToken for post-recovery monotonicity.
	for {
		cur := t.nextLeaseToken.Load()
		if m.LeaseToken <= cur || t.nextLeaseToken.CompareAndSwap(cur, m.LeaseToken) {
			break
		}
	}

	ipEntry := &InProgEntry{
		Pointer:             m.Pointer,
		ItemIDHash:          entry.ItemIDHash,
		GroupID:             entry.GroupID,
		AtMS:                entry.AtMS,
		EnqueueLSN:          entry.EnqueueLSN,
		LastMutLSN:          lsn,
		Flags:               entry.Flags,
		Attempt:             entry.Attempt,
		ScavengeCount:       entry.ScavengeCount,
		ProvisionalExpiries: entry.ProvisionalExpiries,
		ArenaHandle:         entry.ArenaHandle,
		EncodedLen:          entry.EncodedLen,
		LeaseToken:          m.LeaseToken,
		ClaimedAtMS:         m.NowMS,
		LeaseExpiresAtMS:    m.LeaseExpiresAt,
		OwnerID:             m.OwnerID,
		Provisional:         m.Provisional,
	}
	ipEntry.ClientIDLen = setFixedClientID(&ipEntry.ClientID, m.ClientID)
	t.inProg.Put(ipEntry)
	var claimClientKey clientKey
	if ipEntry.ClientIDLen > 0 {
		claimClientKey = ipEntry.clientKey()
	}

	t.trackerMu.Lock()
	delete(t.inTransitCold, entry.ItemIDHash)
	t.tracker.UpdateItem(entry.ItemIDHash, func(ref *JobRef) {
		ref.StateFlags = jobFlagInProg
		ref.LastMutLSN = lsn
		ref.ColdBlockID = 0
		ref.ColdBlockEpoch = 0
		ref.ColdSlot = 0
		ref.ColdBlkType = 0
	})
	t.trackerMu.Unlock()

	if out != nil {
		idBytes, ckBytes, plBytes, readErr := t.arena.ReadPackedItemCopy(entry.ArenaHandle, entry.EncodedLen)
		if readErr != nil {
			idBytes = cloneBytes(m.ItemID)
			ckBytes = cloneBytes(m.ConstraintKeys)
			plBytes = cloneBytes(m.Payload)
		}
		sysLat, sojLat := computeClaimLatency(m.NowMS, entry.AtMS, ps.lastUnparkedAtMS)
		out.claimed = append(out.claimed, ClaimedItem{
			Pointer:             m.Pointer,
			ItemID:              idBytes,
			ItemIDHash:          entry.ItemIDHash,
			GroupID:             entry.GroupID,
			AtMS:                entry.AtMS,
			EnqueueLSN:          entry.EnqueueLSN,
			Flags:               entry.Flags,
			ConstraintKeys:      ckBytes,
			Payload:             plBytes,
			LeaseToken:          m.LeaseToken,
			LeaseExpiresAtMS:    m.LeaseExpiresAt,
			ClientID:            ipEntry.clientIDString(),
			Provisional:         m.Provisional,
			Attempt:             entry.Attempt,
			ScavengeCount:       entry.ScavengeCount,
			ProvisionalExpiries: entry.ProvisionalExpiries,
			SystemLatencyMS:     sysLat,
			SojournLatencyMS:    sojLat,
		})
	}

	newDepth := ps.backlog()
	t.updatePointerReadinessLocked(ps, &events)
	st.mu.Unlock()

	if hasColdDec && t.cold != nil {
		t.enqueuePendingColdOpLocked(pendingColdOp{
			lsn:        lsn,
			kind:       coldOpDecLive,
			itemIDHash: entry.ItemIDHash,
			enqueueLSN: coldDecEnqLSN,
			mutLSN:     coldDecMutLSN,
			blockID:    coldDecBlock,
			blockEpoch: coldDecEpoch,
			count:      1,
		})
	}
	t.bufferTelemetryLocked(m.Pointer.Scope.L4, oldDepth, newDepth, claimClientKey, 1)
	t.emitEvents(events)
	return nil
}

func (t *Table) applyExtendLeaseLocked(lsn uint64, m *Mutation, out *applyOutcome) {
	found, matched, ptr, wasProvisional, stillProvisional := t.inProg.Extend(m.ItemIDHash, m.LeaseToken, m.LeaseExpiresAt, m.Confirm, lsn)
	if found && matched {
		t.trackerMu.Lock()
		t.tracker.UpdateItem(m.ItemIDHash, func(ref *JobRef) {
			if lsn > ref.LastMutLSN {
				ref.LastMutLSN = lsn
			}
		})
		t.trackerMu.Unlock()
		if wasProvisional {
			var events []ReadyEvent
			st := t.stripeOf(ptr)
			st.mu.Lock()
			if ps := st.ptrs[ptr]; ps != nil {
				if !stillProvisional {
					ps.decProvisionalLocked()
				} else if m.LeaseExpiresAt > ps.provisionalHoldUntilMS {
					ps.provisionalHoldUntilMS = m.LeaseExpiresAt
				} else if m.LeaseExpiresAt < ps.provisionalHoldUntilMS && ps.provisionalCount <= 1 {
					ps.provisionalHoldUntilMS = m.LeaseExpiresAt
				}
				t.updatePointerReadinessLocked(ps, &events)
			}
			st.mu.Unlock()
			t.emitEvents(events)
		}
		return
	}
	if out == nil {
		return
	}
	if !found && t.tombstones.HasAny() {
		t.trackerMu.Lock()
		_, itemCanceled := t.tombstones.IsItemCanceled(m.ItemIDHash)
		t.trackerMu.Unlock()
		if itemCanceled {
			out.err = ErrCanceled
			return
		}
	}
	out.err = ErrInvalidLease
}

func (t *Table) applyAckLeaseLocked(m *Mutation, deferPrune bool) (bool, PointerKey) {
	cur, ok := t.inProg.Validate(m.ItemIDHash, m.LeaseToken)
	if !ok {
		return false, PointerKey{}
	}
	var events []ReadyEvent
	var unparkCold bool
	ptr := cur.Pointer

	st := t.stripeOf(ptr)
	st.mu.Lock()
	removed, found, matched := t.inProg.Remove(m.ItemIDHash, m.LeaseToken, true)
	if !found || !matched {
		st.mu.Unlock()
		return false, PointerKey{}
	}
	_ = t.arena.Free(removed.ArenaHandle)
	t.inProgCount.Add(-1)
	if removed.ClientIDLen > 0 {
		t.bufferTelemetryLocked([16]byte{}, 0, 0, removed.clientKey(), -1)
	}

	t.trackerMu.Lock()
	t.tracker.RemoveItem(m.ItemIDHash)
	t.trackerMu.Unlock()

	// Record post-ack idempotency atomically while holding QueueStripe so there
	// is zero window between lease removal and seenRing visibility.
	if expSec, ok := seenExpirySec(m.NowMS, m.IdempotencyTTLMS); ok {
		t.seenRing.Add(m.ItemIDHash, expSec, msToSec(m.NowMS))
	} else {
		t.seenRing.Prune(msToSec(m.NowMS))
	}

	if ps := st.ptrs[ptr]; ps != nil {
		if ps.inProgCount > 0 {
			ps.inProgCount--
		}
		if removed.Provisional {
			ps.decProvisionalLocked()
		}
		if !m.IsScavenge {
			ps.recordAckLocked(m.NowMS, m.NowMS-removed.ClaimedAtMS)
		}
		// Automatic unpark on AckLease when pointer is parked (plan section 8).
		if ps.parked {
			ps.parked = false
			ps.wakeAtMS = 0
			ps.lastUnparkedAtMS = m.NowMS
			t.l0.ClearParked(ptr)
			unparkCold = true
		}
		t.updatePointerReadinessLocked(ps, &events)
		if !deferPrune {
			t.maybePrunePointerLocked(st, ps)
		}
	}
	st.mu.Unlock()

	if unparkCold && t.cold != nil {
		t.cold.SetPointerParked(t.vshard, ptr.PointerHash(), false)
	}
	t.emitEvents(events)
	return true, ptr
}

func (t *Table) applyUnclaimLocked(lsn uint64, m *Mutation) error {
	cur, ok := t.inProg.Validate(m.ItemIDHash, m.LeaseToken)
	if !ok {
		return nil
	}
	_, _, err := t.reinsertFromInProgLocked(lsn, cur.Pointer, m.ItemIDHash, m.LeaseToken, m.AtMS, m.NowMS, false, PointerKey{}, false, 0, false, 0, false, nil, false, false, false)
	return err
}

func (t *Table) applyRequeueLocked(lsn uint64, m *Mutation, out *applyOutcome) error {
	cur, ok := t.inProg.Validate(m.ItemIDHash, m.LeaseToken)
	if !ok {
		if !m.IsScavenge && out != nil {
			out.err = ErrInvalidLease
		}
		return nil
	}
	// ExtendLease / ConfirmLease vs. Scavenge race guard: if a racing renewal
	// or confirmation committed first (extending expiry, confirming provisional
	// -> confirmed, or incrementing LeaseVersion even with the same expiry),
	// treat this stale scavenge as a clean no-op!
	if m.IsScavenge {
		if cur.LeaseExpiresAtMS > m.NowMS {
			return nil
		}
		if m.ExpectedExpiresAtMS != 0 && cur.LeaseExpiresAtMS != m.ExpectedExpiresAtMS {
			return nil
		}
		if m.ProvisionalExpiry && !cur.Provisional {
			return nil
		}
		if m.HasExpectedLeaseVersion && cur.LeaseVersion != m.ExpectedLeaseVersion {
			return nil
		}
	}
	if m.ConfirmedScavenge && cur.ScavengeCount+1 >= ScavengeDropLimit {
		drop := Mutation{
			Op:               OpAckLease,
			ItemIDHash:       m.ItemIDHash,
			LeaseToken:       m.LeaseToken,
			NowMS:            m.NowMS,
			IsScavenge:       true,
			IdempotencyTTLMS: MaxSeenRingTTLMS,
		}
		if acked, _ := t.applyAckLeaseLocked(&drop, false); acked {
			t.scavengeDropped.Add(1)
			if out != nil {
				out.scavenged++
				out.scavengeDropped++
				out.scavengedIDs = append(out.scavengedIDs, m.ItemIDHash)
			}
		}
		return nil
	}
	targetPtr := cur.Pointer
	if m.HasPointer {
		targetPtr = m.Pointer
	}
	// a lease that ends by scavenge is a lost worker, not a run of the job, so
	// only the worker's own requeue raises Attempt.  the WAL record carries both
	// flags, so the leader, followers and replay give the same Attempt.
	bumpAttempt := !m.ProvisionalExpiry && !m.ConfirmedScavenge
	requeued, droppedCanceled, err := t.reinsertFromInProgLocked(lsn, cur.Pointer, m.ItemIDHash, m.LeaseToken, m.AtMS, m.NowMS,
		m.HasPointer && targetPtr != cur.Pointer, targetPtr, m.HasFlags, m.Flags, m.HasAttempt, m.Attempt, m.ReplacePayload, m.Payload,
		bumpAttempt, m.ProvisionalExpiry, m.ConfirmedScavenge)
	if err != nil {
		if out != nil {
			out.err = err
		}
		return err
	}
	if out != nil && m.IsScavenge {
		if droppedCanceled {
			out.droppedCanceled++
			out.scavenged++
		} else if requeued {
			out.scavenged++
			out.scavengedIDs = append(out.scavengedIDs, m.ItemIDHash)
			if m.ProvisionalExpiry {
				out.provisionalRequeued++
			} else {
				out.confirmedRequeued++
			}
		}
	}
	return nil
}

func (t *Table) reinsertFromInProgLocked(
	lsn uint64,
	oldPtr PointerKey,
	itemIDHash, leaseToken uint64,
	newAtMS, nowMS int64,
	movePtr bool,
	newPtr PointerKey,
	hasFlags bool,
	flags uint16,
	hasAttempt bool,
	explicitAttempt uint32,
	replacePayload bool,
	newPayload []byte,
	bumpAttempt bool,
	provisionalExpiry bool,
	confirmedScavenge bool,
) (requeued bool, droppedCanceled bool, err error) {
	// Pre-ensure tracker capacity before mutating any state.
	t.trackerMu.Lock()
	growErr := t.tracker.EnsureCapacity(1)
	t.trackerMu.Unlock()
	if growErr != nil {
		return false, false, growErr
	}

	// Step 1: remove from old pointer's stripe (never hold two QueueStripe locks!).
	var events []ReadyEvent
	stOld := t.stripeOf(oldPtr)
	stOld.mu.Lock()
	removed, found, matched := t.inProg.Remove(itemIDHash, leaseToken, true)
	if !found || !matched {
		stOld.mu.Unlock()
		return false, false, nil
	}
	t.inProgCount.Add(-1)
	if removed.ClientIDLen > 0 {
		t.bufferTelemetryLocked([16]byte{}, 0, 0, removed.clientKey(), -1)
	}
	if psOld := stOld.ptrs[oldPtr]; psOld != nil {
		if psOld.inProgCount > 0 {
			psOld.inProgCount--
		}
		if removed.Provisional {
			psOld.decProvisionalLocked()
		}
	}

	// Guard: if the item (or its target NewPointer when moving pointers) was
	// canceled while in-flight, NEVER re-enqueue or resurrect it!
	canceled := false
	if t.tombstones.HasAny() {
		t.trackerMu.Lock()
		canceled = t.tombstones.IsColdItemCanceled(oldPtr.Scope.L4, oldPtr.PointerHash(), removed.GroupID, removed.ItemIDHash, removed.EnqueueLSN)
		if !canceled && movePtr {
			canceled = t.tombstones.IsColdItemCanceled(newPtr.Scope.L4, newPtr.PointerHash(), removed.GroupID, removed.ItemIDHash, removed.EnqueueLSN)
			if !canceled {
				if _, ok := t.tombstones.IsPointerCanceled(newPtr.PointerHash()); ok {
					canceled = true
				}
			}
		}
		if canceled {
			t.tracker.RemoveItem(removed.ItemIDHash)
		}
		t.trackerMu.Unlock()
	}
	if canceled {
		_ = t.arena.Free(removed.ArenaHandle)
		if psOld := stOld.ptrs[oldPtr]; psOld != nil {
			t.updatePointerReadinessLocked(psOld, &events)
			t.maybePrunePointerLocked(stOld, psOld)
		}
		stOld.mu.Unlock()
		t.emitEvents(events)
		return false, true, nil
	}

	handle := removed.ArenaHandle
	encLen := removed.EncodedLen
	if replacePayload {
		idBytes, ckBytes, _, rErr := t.arena.ReadPackedItemCopy(handle, encLen)
		if rErr != nil {
			// Restore original lease untouched on unexpected read failure.
			t.inProg.Put(removed)
			t.inProgCount.Add(1)
			if removed.ClientIDLen > 0 {
				t.bufferTelemetryLocked([16]byte{}, 0, 0, removed.clientKey(), 1)
			}
			if psOld := stOld.ptrs[oldPtr]; psOld != nil {
				psOld.inProgCount++
				if removed.Provisional {
					psOld.addProvisionalLocked(removed.LeaseExpiresAtMS)
				}
			}
			stOld.mu.Unlock()
			return false, false, rErr
		}
		// Atomic arena payload swap: holds Arena.mu continuously so concurrent
		// refills cannot steal the freed chunk, and if capacity is insufficient
		// removed.ArenaHandle is NEVER freed and remains 100% valid!
		nh, nl, aErr := t.arena.ReallocPackedItem(handle, encLen, idBytes, ckBytes, newPayload)
		if aErr != nil {
			t.inProg.Put(removed)
			t.inProgCount.Add(1)
			if removed.ClientIDLen > 0 {
				t.bufferTelemetryLocked([16]byte{}, 0, 0, removed.clientKey(), 1)
			}
			if psOld := stOld.ptrs[oldPtr]; psOld != nil {
				psOld.inProgCount++
				if removed.Provisional {
					psOld.addProvisionalLocked(removed.LeaseExpiresAtMS)
				}
			}
			stOld.mu.Unlock()
			if errors.Is(aErr, errArenaOutOfMemory) {
				aErr = ErrArenaFull
			}
			return false, false, aErr
		}
		handle = nh
		encLen = nl
	}

	if movePtr {
		if psOld := stOld.ptrs[oldPtr]; psOld != nil {
			t.updatePointerReadinessLocked(psOld, &events)
			t.maybePrunePointerLocked(stOld, psOld)
		}
		stOld.mu.Unlock()
		t.emitEvents(events)
		events = events[:0]
	}

	targetPtr := oldPtr
	if movePtr {
		targetPtr = newPtr
	}

	atMS := removed.AtMS
	if newAtMS > 0 {
		atMS = newAtMS
	}
	itemFlags := removed.Flags
	if hasFlags {
		itemFlags = flags
	}

	attempt := removed.Attempt
	if hasAttempt {
		attempt = explicitAttempt
	} else if bumpAttempt {
		attempt++
	}
	scavCount := removed.ScavengeCount
	if confirmedScavenge {
		scavCount++
	}
	provExp := removed.ProvisionalExpiries
	if provisionalExpiry {
		provExp++
	}

	entry := hotEntry{
		AtMS:                atMS,
		ItemIDHash:          removed.ItemIDHash,
		GroupID:             removed.GroupID,
		EnqueueLSN:          removed.EnqueueLSN,
		LastMutLSN:          lsn,
		Flags:               itemFlags,
		Attempt:             attempt,
		ScavengeCount:       scavCount,
		ProvisionalExpiries: provExp,
		ArenaHandle:         handle,
		EncodedLen:          encLen,
	}

	// Step 2: insert into targetPtr (reuse stOld if same pointer).
	stDst := stOld
	if movePtr {
		stDst = t.stripeOf(targetPtr)
		stDst.mu.Lock()
	}
	ps := t.getOrCreatePointerLocked(stDst, targetPtr)
	oldDepth := ps.backlog()
	toL0 := atMS > nowMS+L0ImmediateHorizonMS
	if toL0 {
		farFuture := atMS > nowMS+L0MaxHorizonMS
		t.l0.Add(targetPtr, entry, farFuture)
		ps.l0Count++
		t.l0ItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		t.tracker.RegisterPointer(targetPtr)
		_ = t.tracker.Upsert(entry.GroupID, JobRef{
			ItemIDHash:  entry.ItemIDHash,
			PointerHash: targetPtr.PointerHash(),
			AtMS:        atMS,
			EnqueueLSN:  entry.EnqueueLSN,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInL0,
		})
		t.trackerMu.Unlock()
	} else {
		ps.hw.Insert(entry)
		t.hotItemCount.Add(1)
		t.backlogSize.Add(1)
		t.trackerMu.Lock()
		t.tracker.RegisterPointer(targetPtr)
		_ = t.tracker.Upsert(entry.GroupID, JobRef{
			ItemIDHash:  entry.ItemIDHash,
			PointerHash: targetPtr.PointerHash(),
			AtMS:        atMS,
			EnqueueLSN:  entry.EnqueueLSN,
			LastMutLSN:  lsn,
			StateFlags:  jobFlagInHot,
		})
		t.trackerMu.Unlock()
	}
	newDepth := ps.backlog()
	t.updatePointerReadinessLocked(ps, &events)
	stDst.mu.Unlock()

	t.bufferTelemetryLocked(targetPtr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	t.emitEvents(events)
	return true, false, nil
}

type coldBlockDec struct {
	id    uint32
	epoch uint64
}

func (t *Table) applyCancelGroupLocked(lsn uint64, m *Mutation) error {
	// 1. Install tombstone and detach all JobRefs atomically under QueueTracker.
	type resolvedRef struct {
		ptr PointerKey
		has bool
		ref JobRef
	}
	t.trackerMu.Lock()
	if err := t.tombstones.AddGroup(m.GroupID, lsn); err != nil {
		t.trackerMu.Unlock()
		return err
	}
	// Resolve pointer mappings BEFORE RemoveGroup because RemoveGroup prunes
	// zero-reference pointers from ptrByHash.
	preRefs := t.tracker.GetGroup(m.GroupID)
	resolved := make([]resolvedRef, 0, len(preRefs))
	for _, r := range preRefs {
		delete(t.inTransitCold, r.ItemIDHash)
		ptr, ok := t.tracker.LookupPointer(r.PointerHash)
		resolved = append(resolved, resolvedRef{ptr: ptr, has: ok, ref: r})
	}
	_ = t.tracker.RemoveGroup(m.GroupID)
	t.trackerMu.Unlock()

	// 2. Cancel each live item locking ONE QueueStripe at a time, collecting cold
	//    block decrements to execute OFF QueueStripe.
	type groupColdBlockDec struct {
		id         uint32
		epoch      uint64
		itemIDHash uint64
		enqueueLSN uint64
		mutLSN     uint64
	}
	var coldDecBlocks []groupColdBlockDec
	for _, rr := range resolved {
		if !rr.has {
			continue
		}
		if blkID, blkEpoch, ok := t.cancelSingleRef(rr.ptr, rr.ref); ok {
			coldDecBlocks = append(coldDecBlocks, groupColdBlockDec{
				id:         blkID,
				epoch:      blkEpoch,
				itemIDHash: rr.ref.ItemIDHash,
				enqueueLSN: rr.ref.EnqueueLSN,
				mutLSN:     rr.ref.mutLSN(),
			})
		}
	}
	if t.cold != nil {
		for _, dec := range coldDecBlocks {
			t.enqueuePendingColdOpLocked(pendingColdOp{
				lsn:        lsn,
				kind:       coldOpDecLive,
				itemIDHash: dec.itemIDHash,
				enqueueLSN: dec.enqueueLSN,
				mutLSN:     dec.mutLSN,
				blockID:    dec.id,
				blockEpoch: dec.epoch,
				count:      1,
			})
		}
	}
	return nil
}

func (t *Table) applyCancelItemLocked(lsn uint64, m *Mutation) error {
	t.trackerMu.Lock()
	if err := t.tombstones.AddItem(m.ItemIDHash, lsn); err != nil {
		t.trackerMu.Unlock()
		return err
	}
	delete(t.inTransitCold, m.ItemIDHash)
	ptr := m.Pointer
	if preRef, _, ok := t.tracker.GetByItem(m.ItemIDHash); ok {
		if p, pok := t.tracker.LookupPointer(preRef.PointerHash); pok {
			ptr = p
		}
	}
	ref, _, found := t.tracker.RemoveItem(m.ItemIDHash)
	t.trackerMu.Unlock()

	if !found {
		return nil
	}
	if blkID, blkEpoch, ok := t.cancelSingleRef(ptr, ref); ok && t.cold != nil {
		t.enqueuePendingColdOpLocked(pendingColdOp{
			lsn:        lsn,
			kind:       coldOpDecLive,
			itemIDHash: ref.ItemIDHash,
			enqueueLSN: ref.EnqueueLSN,
			mutLSN:     ref.mutLSN(),
			blockID:    blkID,
			blockEpoch: blkEpoch,
			count:      1,
		})
	}
	return nil
}

func (t *Table) cancelSingleRef(ptr PointerKey, ref JobRef) (coldBlockID uint32, coldBlockEpoch uint64, decColdBlock bool) {
	var events []ReadyEvent
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	var oldDepth, newDepth int64
	if ps != nil {
		oldDepth = ps.backlog()
	}

	switch {
	case ref.StateFlags&jobFlagInHot != 0:
		if ps != nil {
			if e, ok := ps.hw.DeleteByID(ref.ItemIDHash); ok {
				_ = t.arena.Free(e.ArenaHandle)
				t.hotItemCount.Add(-1)
				t.backlogSize.Add(-1)
			}
		}
	case ref.StateFlags&jobFlagInL0 != 0:
		if ent, ok := t.l0.Remove(ref.ItemIDHash); ok {
			_ = t.arena.Free(ent.Entry.ArenaHandle)
			if ps != nil && ps.l0Count > 0 {
				ps.l0Count--
			}
			t.l0ItemCount.Add(-1)
			t.backlogSize.Add(-1)
		}
	case ref.StateFlags&jobFlagInProg != 0:
		if removed, found, _ := t.inProg.Remove(ref.ItemIDHash, 0, false); found {
			_ = t.arena.Free(removed.ArenaHandle)
			if ps != nil {
				if ps.inProgCount > 0 {
					ps.inProgCount--
				}
				if removed.Provisional {
					ps.decProvisionalLocked()
				}
			}
			t.inProgCount.Add(-1)
			if removed.ClientIDLen > 0 {
				t.bufferTelemetryLocked([16]byte{}, 0, 0, removed.clientKey(), -1)
			}
		}
	case ref.StateFlags&jobFlagInCold != 0:
		st.markColdDirtyLocked(ptr.PointerHash())
		if ps != nil && ps.coldCount > 0 {
			ps.coldCount--
			if ref.StateFlags&jobFlagInColdFIFO == 0 && ps.coldWheelCount > 0 {
				ps.coldWheelCount--
			}
			if ps.coldCount == 0 {
				ps.coldWheelCount = 0
				ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
				ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				ps.normPoppedMaxAtMS = emptyColdTailMaxMS
			}
		}
		t.coldItemCount.Add(-1)
		t.backlogSize.Add(-1)
		if ref.StateFlags&jobFlagHasColdLoc != 0 {
			coldBlockID = ref.ColdBlockID
			coldBlockEpoch = ref.ColdBlockEpoch
			decColdBlock = true
		}
	}

	if ps != nil {
		newDepth = ps.backlog()
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
	}
	st.mu.Unlock()

	if ps != nil {
		t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
	}
	t.emitEvents(events)
	return coldBlockID, coldBlockEpoch, decColdBlock
}

func (t *Table) applyCancelPointerLocked(lsn uint64, m *Mutation) error {
	ptrHash := m.Pointer.PointerHash()
	t.trackerMu.Lock()
	if err := t.tombstones.AddPointer(ptrHash, lsn); err != nil {
		t.trackerMu.Unlock()
		return err
	}
	coldRefs := t.tracker.RemoveMatchingCold(func(_ [16]byte, ref JobRef) bool {
		return ref.PointerHash == ptrHash
	})
	for _, cr := range coldRefs {
		delete(t.inTransitCold, cr.ItemIDHash)
	}
	t.trackerMu.Unlock()

	var events []ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	ps := st.ptrs[m.Pointer]
	var oldDepth int64
	if ps != nil {
		oldDepth = ps.backlog()
		// Drain hot HeadWindow
		for {
			e, ok := ps.hw.PopMin()
			if !ok {
				break
			}
			_ = t.arena.Free(e.ArenaHandle)
			t.hotItemCount.Add(-1)
			t.backlogSize.Add(-1)
			t.trackerMu.Lock()
			t.tracker.RemoveItem(e.ItemIDHash)
			t.trackerMu.Unlock()
		}
		// Drain L0 entries for pointer
		removedL0 := t.l0.RemoveByPointer(m.Pointer)
		for _, ent := range removedL0 {
			_ = t.arena.Free(ent.Entry.ArenaHandle)
			if ps.l0Count > 0 {
				ps.l0Count--
			}
			t.l0ItemCount.Add(-1)
			t.backlogSize.Add(-1)
			t.trackerMu.Lock()
			t.tracker.RemoveItem(ent.Entry.ItemIDHash)
			t.trackerMu.Unlock()
		}
		// Drain InProg entries for pointer
		removedIP := t.inProg.RemoveByPointer(m.Pointer)
		for _, ip := range removedIP {
			_ = t.arena.Free(ip.ArenaHandle)
			if ps.inProgCount > 0 {
				ps.inProgCount--
			}
			if ip.Provisional {
				ps.decProvisionalLocked()
			}
			t.inProgCount.Add(-1)
			if ip.ClientIDLen > 0 {
				t.bufferTelemetryLocked([16]byte{}, 0, 0, ip.clientKey(), -1)
			}
			t.trackerMu.Lock()
			t.tracker.RemoveItem(ip.ItemIDHash)
			t.trackerMu.Unlock()
		}
		// Adjust cold count once for all removed cold refs
		if nCold := int64(len(coldRefs)); nCold > 0 {
			st.markColdDirtyLocked(ptrHash)
			var nColdWheel int64
			for _, cr := range coldRefs {
				if cr.StateFlags&jobFlagInColdFIFO == 0 {
					nColdWheel++
				}
			}
			if ps.coldCount >= nCold {
				ps.coldCount -= nCold
			} else {
				ps.coldCount = 0
			}
			if ps.coldWheelCount >= nColdWheel {
				ps.coldWheelCount -= nColdWheel
			} else {
				ps.coldWheelCount = 0
			}
			t.coldItemCount.Add(-nCold)
			t.backlogSize.Add(-nCold)
		}
		if ps.coldCount == 0 {
			ps.coldWheelCount = 0
			ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
			ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
			ps.normPoppedMaxAtMS = emptyColdTailMaxMS
		}
		if ps.parked {
			ps.parked = false
			ps.wakeAtMS = 0
			t.l0.ClearParked(m.Pointer)
		}
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
	}
	st.mu.Unlock()

	if oldDepth > 0 {
		t.bufferTelemetryLocked(m.Pointer.Scope.L4, oldDepth, 0, clientKey{}, 0)
	}
	t.emitEvents(events)

	if t.cold != nil {
		t.enqueuePendingColdOpLocked(pendingColdOp{
			lsn:     lsn,
			kind:    coldOpDropPtr,
			ptrHash: ptrHash,
		})
	}
	return nil
}

func (t *Table) applyBulkCancelLocked(lsn uint64, m *Mutation) {
	// 1. Install BulkCancelRule and collect matching pointers & cold refs under QueueTracker.
	t.trackerMu.Lock()
	t.tombstones.AddBulkRule(BulkCancelRule{
		GroupScope: m.GroupScope,
		StartMS:    m.StartMS,
		EndMS:      m.EndMS,
		CancelLSN:  lsn,
	})
	ptrs := t.tracker.PointersByGroupScope(m.GroupScope)
	ptrSet := make(map[coldqueue.PointerHash]PointerKey, len(ptrs))
	for _, p := range ptrs {
		ptrSet[p.PointerHash()] = p
	}
	coldRefs := t.tracker.RemoveMatchingCold(func(gid [16]byte, ref JobRef) bool {
		if _, ok := ptrSet[ref.PointerHash]; !ok {
			return false
		}
		if ref.EnqueueLSN > lsn {
			return false
		}
		ts := coldqueue.GroupTimestampMS(gid)
		return ts >= m.StartMS && ts <= m.EndMS
	})
	for _, cr := range coldRefs {
		delete(t.inTransitCold, cr.ItemIDHash)
	}
	t.trackerMu.Unlock()

	coldByPtr := make(map[coldqueue.PointerHash]int64)
	coldWheelByPtr := make(map[coldqueue.PointerHash]int64)
	for _, cr := range coldRefs {
		coldByPtr[cr.PointerHash]++
		if cr.StateFlags&jobFlagInColdFIFO == 0 {
			coldWheelByPtr[cr.PointerHash]++
		}
	}

	// 2. Visit each matching pointer locking ONE QueueStripe at a time.
	for _, ptr := range ptrs {
		var events []ReadyEvent
		st := t.stripeOf(ptr)
		st.mu.Lock()
		ps := st.ptrs[ptr]
		if ps == nil {
			st.mu.Unlock()
			continue
		}
		oldDepth := ps.backlog()

		// Scan HeadWindow for matching items.
		var toDelHot []uint64
		ps.hw.ForEach(func(e hotEntry) bool {
			if e.EnqueueLSN <= lsn {
				ts := coldqueue.GroupTimestampMS(e.GroupID)
				if ts >= m.StartMS && ts <= m.EndMS {
					toDelHot = append(toDelHot, e.ItemIDHash)
				}
			}
			return true
		})
		for _, id := range toDelHot {
			if e, ok := ps.hw.DeleteByID(id); ok {
				_ = t.arena.Free(e.ArenaHandle)
				t.hotItemCount.Add(-1)
				t.backlogSize.Add(-1)
				t.trackerMu.Lock()
				t.tracker.RemoveItem(id)
				t.trackerMu.Unlock()
			}
		}

		// Atomically remove matching L0 entries for this pointer in O(ptr's L0 items).
		l0Ents := t.l0.RemoveMatchingForPointer(ptr, func(ent l0Entry) bool {
			if ent.Entry.EnqueueLSN > lsn {
				return false
			}
			ts := coldqueue.GroupTimestampMS(ent.Entry.GroupID)
			return ts >= m.StartMS && ts <= m.EndMS
		})
		for _, ent := range l0Ents {
			_ = t.arena.Free(ent.Entry.ArenaHandle)
			if ps.l0Count > 0 {
				ps.l0Count--
			}
			t.l0ItemCount.Add(-1)
			t.backlogSize.Add(-1)
			t.trackerMu.Lock()
			t.tracker.RemoveItem(ent.Entry.ItemIDHash)
			t.trackerMu.Unlock()
		}

		// Atomically remove matching InProg entries for this pointer under a
		// single QueueInProg lock without ever removing unrelated live leases.
		ipList := t.inProg.RemoveMatching(func(ip *InProgEntry) bool {
			if ip.Pointer != ptr || ip.EnqueueLSN > lsn {
				return false
			}
			ts := coldqueue.GroupTimestampMS(ip.GroupID)
			return ts >= m.StartMS && ts <= m.EndMS
		})
		for _, ip := range ipList {
			_ = t.arena.Free(ip.ArenaHandle)
			if ps.inProgCount > 0 {
				ps.inProgCount--
			}
			if ip.Provisional {
				ps.decProvisionalLocked()
			}
			t.inProgCount.Add(-1)
			if ip.ClientIDLen > 0 {
				t.bufferTelemetryLocked([16]byte{}, 0, 0, ip.clientKey(), -1)
			}
			t.trackerMu.Lock()
			t.tracker.RemoveItem(ip.ItemIDHash)
			t.trackerMu.Unlock()
		}

		// Decrement coldCount ONCE for matching cold refs.
		if nCold := coldByPtr[ptr.PointerHash()]; nCold > 0 {
			st.markColdDirtyLocked(ptr.PointerHash())
			if ps.coldCount >= nCold {
				ps.coldCount -= nCold
			} else {
				ps.coldCount = 0
			}
			if nWheel := coldWheelByPtr[ptr.PointerHash()]; nWheel > 0 {
				if ps.coldWheelCount >= nWheel {
					ps.coldWheelCount -= nWheel
				} else {
					ps.coldWheelCount = 0
				}
			}
			if ps.coldCount == 0 {
				ps.coldWheelCount = 0
				ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
				ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				ps.normPoppedMaxAtMS = emptyColdTailMaxMS
			}
			t.coldItemCount.Add(-nCold)
			t.backlogSize.Add(-nCold)
		}

		newDepth := ps.backlog()
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()

		t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
		t.emitEvents(events)
	}

	// 3. Defer O(1) cold block drops until persisted and under coldGateMu.
	if t.cold != nil {
		for _, ptr := range ptrs {
			t.enqueuePendingColdOpLocked(pendingColdOp{
				lsn:        lsn,
				kind:       coldOpDropGroupTS,
				ptrHash:    ptr.PointerHash(),
				groupScope: m.GroupScope,
				startMS:    m.StartMS,
				endMS:      m.EndMS,
			})
		}
	}
}

func (t *Table) applyParkBucketLocked(m *Mutation) {
	var events []ReadyEvent
	st := t.stripeOf(m.Pointer)
	st.mu.Lock()
	ps := t.getOrCreatePointerLocked(st, m.Pointer)
	if ps.isReady {
		ps.isReady = false
		ps.lastReadyAwaiting = false
		ps.lastReadyHoldUntilMS = 0
		t.readyPointerCount.Add(-1)
	}
	ps.parked = true
	ps.wakeAtMS = m.WakeAtMS
	t.l0.SetParked(m.Pointer, m.WakeAtMS)
	if t.observer != nil {
		events = append(events, ReadyEvent{
			Kind:     ReadyEventParked,
			Pointer:  m.Pointer,
			WakeAtMS: m.WakeAtMS,
		})
	}
	st.mu.Unlock()

	if t.cold != nil {
		t.cold.SetPointerParked(t.vshard, m.Pointer.PointerHash(), true)
	}
	t.emitEvents(events)
}

func (t *Table) applyUnparkBucketLocked(m *Mutation) {
	var targets []PointerKey
	if m.HasPointer {
		targets = []PointerKey{m.Pointer}
	} else {
		targets = t.l0.ParkedByGroupScope(m.GroupScope)
	}

	for _, ptr := range targets {
		var events []ReadyEvent
		unparked := false
		st := t.stripeOf(ptr)
		st.mu.Lock()
		if ps := st.ptrs[ptr]; ps != nil && ps.parked {
			if m.ConditionalOnExpiry && ps.wakeAtMS > m.NowMS {
				// A fresh ParkBucket with a later wakeAtMS committed before
				// this expiry-triggered unpark: treat as a clean no-op.
				st.mu.Unlock()
				continue
			}
			ps.parked = false
			ps.wakeAtMS = 0
			ps.lastUnparkedAtMS = m.NowMS
			t.l0.ClearParked(ptr)
			t.updatePointerReadinessLocked(ps, &events)
			t.maybePrunePointerLocked(st, ps)
			unparked = true
		}
		st.mu.Unlock()
		if unparked && t.cold != nil {
			t.cold.SetPointerParked(t.vshard, ptr.PointerHash(), false)
		}
		t.emitEvents(events)
	}
}

func (t *Table) applySetScopePriorityLocked(m *Mutation) {
	t.scopeCtrl.ApplySetPriority(m.ScopeLevel, m.ScopeID, m.Pointer, m.Priority, m.PriorityVersion, m.Explicit)
}

func (t *Table) applyPauseScopeLocked(m *Mutation) {
	if !t.scopeCtrl.Pause(m.ScopeLevel, m.ScopeID) {
		return
	}
	var events []ReadyEvent
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !pointerMatchesScope(ptr, m.ScopeLevel, m.ScopeID) {
				continue
			}
			if ps.isReady {
				ps.isReady = false
				ps.lastReadyAwaiting = false
				ps.lastReadyHoldUntilMS = 0
				t.readyPointerCount.Add(-1)
				if t.observer != nil {
					events = append(events, ReadyEvent{
						Kind:     ReadyEventParked,
						Pointer:  ptr,
						WakeAtMS: 0,
					})
				}
			}
		}
		st.mu.Unlock()
	}
	t.emitEvents(events)
}

func (t *Table) applyUnpauseScopeLocked(m *Mutation) {
	if !t.scopeCtrl.Unpause(m.ScopeLevel, m.ScopeID) {
		return
	}
	var events []ReadyEvent
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !pointerMatchesScope(ptr, m.ScopeLevel, m.ScopeID) {
				continue
			}
			t.updatePointerReadinessLocked(ps, &events)
		}
		st.mu.Unlock()
	}
	t.emitEvents(events)
}

func (t *Table) applyMutateItemByIDLocked(lsn uint64, m *Mutation, out *applyOutcome) error {
	if m.MutateDelete {
		t.trackerMu.Lock()
		curRef, _, curTracked := t.tracker.GetByItem(m.ItemIDHash)
		if !curTracked {
			t.trackerMu.Unlock()
			if out != nil {
				out.err = ErrNotFound
			}
			return nil
		}
		if m.MutateUnleasedOnly && curRef.StateFlags&jobFlagInProg != 0 {
			t.trackerMu.Unlock()
			if out != nil {
				out.err = ErrItemLeased
			}
			return nil
		}
		ptr, hasPtr := t.tracker.LookupPointer(curRef.PointerHash)
		if !hasPtr {
			t.trackerMu.Unlock()
			if out != nil {
				out.err = ErrNotFound
			}
			return nil
		}
		if curRef.StateFlags&jobFlagInCold != 0 {
			// Do NOT add a cold-only item tombstone here: removing from tracker
			// already deletes the item from tracker.coldLive so IsLiveColdItem
			// skips any stale cold copy deterministically without causing Hot
			// Leader vs Cold Follower tombstone divergence!
			delete(t.inTransitCold, m.ItemIDHash)
		}
		removedRef, _, found := t.tracker.RemoveItem(m.ItemIDHash)
		if found {
			// Record post-delete idempotency atomically right after RemoveItem
			// while holding trackerMu (seenRing.mu is a strict leaf lock) ONLY
			// when the item actually existed and was deleted.
			if expSec, ok := seenExpirySec(m.NowMS, m.IdempotencyTTLMS); ok {
				t.seenRing.Add(m.ItemIDHash, expSec, msToSec(m.NowMS))
			} else {
				t.seenRing.Prune(msToSec(m.NowMS))
			}
		}
		t.trackerMu.Unlock()
		if !found {
			if out != nil {
				out.err = ErrNotFound
			}
			return nil
		}
		if blkID, blkEpoch, ok := t.cancelSingleRef(ptr, removedRef); ok && t.cold != nil {
			t.enqueuePendingColdOpLocked(pendingColdOp{
				lsn:        lsn,
				kind:       coldOpDecLive,
				itemIDHash: removedRef.ItemIDHash,
				enqueueLSN: removedRef.EnqueueLSN,
				mutLSN:     removedRef.mutLSN(),
				blockID:    blkID,
				blockEpoch: blkEpoch,
				count:      1,
			})
		}
		return nil
	}

	// Non-delete metadata mutation: bounded re-dispatch loop handles concurrent
	// off-cmu Cold -> Hot refill transitions cleanly without returning false
	// ErrNotFound, while ExpectedMutLSN fencing guarantees Hot Leader and Cold
	// Follower accept/reject identically.
	t.seenRing.Prune(msToSec(m.NowMS))
	for retry := 0; retry < 4; retry++ {
		t.trackerMu.Lock()
		ref, _, tracked := t.tracker.GetByItem(m.ItemIDHash)
		var ptr PointerKey
		var hasPtr bool
		if tracked {
			ptr, hasPtr = t.tracker.LookupPointer(ref.PointerHash)
		}
		t.trackerMu.Unlock()
		if !tracked || !hasPtr {
			if out != nil {
				out.err = ErrNotFound
			}
			return nil
		}
		if m.MutateUnleasedOnly && ref.StateFlags&jobFlagInProg != 0 {
			if out != nil {
				out.err = ErrItemLeased
			}
			return nil
		}
		if m.ExpectedMutLSN != 0 && ref.mutLSN() != m.ExpectedMutLSN {
			if out != nil {
				out.err = errMutateStaleSnapshot
			}
			return nil
		}

		var events []ReadyEvent
		switch {
		case ref.StateFlags&jobFlagInHot != 0:
			st := t.stripeOf(ptr)
			st.mu.Lock()
			ps := st.ptrs[ptr]
			if ps == nil {
				st.mu.Unlock()
				continue
			}
			e, ok := ps.hw.GetByID(m.ItemIDHash)
			if !ok {
				st.mu.Unlock()
				continue
			}
			if m.ExpectedMutLSN != 0 && e.mutLSN() != m.ExpectedMutLSN {
				st.mu.Unlock()
				if out != nil {
					out.err = errMutateStaleSnapshot
				}
				return nil
			}
			_, _ = ps.hw.DeleteByID(m.ItemIDHash)
			if m.MutateHasAtMS {
				e.AtMS = m.AtMS
			}
			if m.MutateResetAttempt {
				e.Attempt = 0
			}
			e.LastMutLSN = lsn

			if e.AtMS > m.NowMS+L0ImmediateHorizonMS {
				farFuture := e.AtMS > m.NowMS+L0MaxHorizonMS
				t.l0.Add(ptr, e, farFuture)
				ps.l0Count++
				t.hotItemCount.Add(-1)
				t.l0ItemCount.Add(1)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = e.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInL0
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
				t.trackerMu.Unlock()
			} else {
				ps.hw.Insert(e)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = e.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInHot
				})
				t.trackerMu.Unlock()
			}
			t.updatePointerReadinessLocked(ps, &events)
			st.mu.Unlock()
			t.emitEvents(events)
			return nil

		case ref.StateFlags&jobFlagInL0 != 0:
			st := t.stripeOf(ptr)
			st.mu.Lock()
			l0Ent, ok := t.l0.Get(m.ItemIDHash)
			if !ok {
				st.mu.Unlock()
				continue
			}
			e := l0Ent.Entry
			if m.ExpectedMutLSN != 0 && e.mutLSN() != m.ExpectedMutLSN {
				st.mu.Unlock()
				if out != nil {
					out.err = errMutateStaleSnapshot
				}
				return nil
			}
			if _, removed := t.l0.Remove(m.ItemIDHash); !removed {
				st.mu.Unlock()
				continue
			}
			if m.MutateHasAtMS {
				e.AtMS = m.AtMS
			}
			if m.MutateResetAttempt {
				e.Attempt = 0
			}
			e.LastMutLSN = lsn
			ps := t.getOrCreatePointerLocked(st, ptr)
			if e.AtMS > m.NowMS+L0ImmediateHorizonMS {
				farFuture := e.AtMS > m.NowMS+L0MaxHorizonMS
				t.l0.Add(ptr, e, farFuture)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = e.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInL0
				})
				t.trackerMu.Unlock()
			} else {
				ps.hw.Insert(e)
				if ps.l0Count > 0 {
					ps.l0Count--
				}
				t.l0ItemCount.Add(-1)
				t.hotItemCount.Add(1)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = e.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInHot
				})
				t.trackerMu.Unlock()
				t.updatePointerReadinessLocked(ps, &events)
			}
			st.mu.Unlock()
			t.emitEvents(events)
			return nil

		case ref.StateFlags&jobFlagInProg != 0:
			if m.MutateUnleasedOnly {
				if out != nil {
					out.err = ErrItemLeased
				}
				return nil
			}
			cur, ok := t.inProg.Get(m.ItemIDHash)
			if !ok {
				continue
			}
			curMutLSN := cur.LastMutLSN
			if curMutLSN < cur.EnqueueLSN {
				curMutLSN = cur.EnqueueLSN
			}
			if m.ExpectedMutLSN != 0 && curMutLSN != m.ExpectedMutLSN {
				if out != nil {
					out.err = errMutateStaleSnapshot
				}
				return nil
			}
			if !m.MutateHasAtMS {
				if !t.inProg.Mutate(m.ItemIDHash, func(e *InProgEntry) {
					if m.MutateResetAttempt {
						e.Attempt = 0
					}
					e.LastMutLSN = lsn
				}) {
					continue
				}
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.LastMutLSN = lsn
				})
				t.trackerMu.Unlock()
				return nil
			}

			// Reschedule InProg item out of lease back into HeadWindow / L0 at m.AtMS.
			st := t.stripeOf(cur.Pointer)
			st.mu.Lock()
			removed, found, _ := t.inProg.Remove(m.ItemIDHash, 0, false)
			if !found {
				st.mu.Unlock()
				continue
			}
			t.inProgCount.Add(-1)
			if removed.ClientIDLen > 0 {
				t.bufferTelemetryLocked([16]byte{}, 0, 0, removed.clientKey(), -1)
			}
			ps := t.getOrCreatePointerLocked(st, cur.Pointer)
			if ps.inProgCount > 0 {
				ps.inProgCount--
			}
			if removed.Provisional {
				ps.decProvisionalLocked()
			}
			oldDepth := ps.backlog()
			attempt := removed.Attempt
			if m.MutateResetAttempt {
				attempt = 0
			}
			entry := hotEntry{
				AtMS:                m.AtMS,
				ItemIDHash:          removed.ItemIDHash,
				GroupID:             removed.GroupID,
				EnqueueLSN:          removed.EnqueueLSN,
				LastMutLSN:          lsn,
				Flags:               removed.Flags,
				Attempt:             attempt,
				ScavengeCount:       removed.ScavengeCount,
				ProvisionalExpiries: removed.ProvisionalExpiries,
				ArenaHandle:         removed.ArenaHandle,
				EncodedLen:          removed.EncodedLen,
			}
			if entry.AtMS > m.NowMS+L0ImmediateHorizonMS {
				farFuture := entry.AtMS > m.NowMS+L0MaxHorizonMS
				t.l0.Add(cur.Pointer, entry, farFuture)
				ps.l0Count++
				t.l0ItemCount.Add(1)
				t.backlogSize.Add(1)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = entry.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInL0
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
				t.trackerMu.Unlock()
			} else {
				ps.hw.Insert(entry)
				t.hotItemCount.Add(1)
				t.backlogSize.Add(1)
				t.trackerMu.Lock()
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = entry.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInHot
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
				t.trackerMu.Unlock()
			}
			newDepth := ps.backlog()
			t.updatePointerReadinessLocked(ps, &events)
			st.mu.Unlock()
			t.bufferTelemetryLocked(cur.Pointer.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
			t.emitEvents(events)
			return nil

		case ref.StateFlags&jobFlagInCold != 0:
			if !m.MutateHasSnapshot {
				if out != nil {
					out.err = ErrNotFound
				}
				return nil
			}
			// Pre-allocate arena chunk BEFORE mutating any state so ErrArenaFull
			// aborts cleanly without partial mutations.
			h, encLen, aErr := t.arena.AllocPackedItem(m.ItemID, m.ConstraintKeys, m.Payload)
			if aErr != nil {
				if errors.Is(aErr, errArenaOutOfMemory) {
					aErr = ErrArenaFull
				}
				if out != nil {
					out.err = aErr
				}
				return aErr
			}

			st := t.stripeOf(ptr)
			st.mu.Lock()
			t.trackerMu.Lock()
			curRef, curGID, stillTracked := t.tracker.GetByItem(m.ItemIDHash)
			if !stillTracked {
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(h)
				if out != nil {
					out.err = ErrNotFound
				}
				return nil
			}
			if m.ExpectedMutLSN != 0 && curRef.mutLSN() != m.ExpectedMutLSN {
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(h)
				if out != nil {
					out.err = errMutateStaleSnapshot
				}
				return nil
			}
			if curRef.StateFlags&jobFlagInCold == 0 {
				// Concurrent refillPointerFromCold transitioned Cold -> Hot
				// before we acquired st.mu: free pre-alloc handle and
				// re-dispatch to the item's new tier!
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(h)
				continue
			}
			hasColdDec := curRef.StateFlags&jobFlagHasColdLoc != 0
			fromColdWheel := curRef.StateFlags&jobFlagInColdFIFO == 0
			coldDecBlock := curRef.ColdBlockID
			coldDecEpoch := curRef.ColdBlockEpoch
			coldDecEnqLSN := curRef.EnqueueLSN
			coldDecMutLSN := curRef.mutLSN()
			delete(t.inTransitCold, m.ItemIDHash)

			newAtMS := curRef.AtMS
			if m.MutateHasAtMS {
				newAtMS = m.AtMS
			}
			newAttempt := m.Attempt
			if m.MutateResetAttempt {
				newAttempt = 0
			}
			entry := hotEntry{
				AtMS:                newAtMS,
				ItemIDHash:          m.ItemIDHash,
				GroupID:             curGID,
				EnqueueLSN:          curRef.EnqueueLSN,
				LastMutLSN:          lsn,
				Flags:               m.Flags,
				Attempt:             newAttempt,
				ScavengeCount:       m.ScavengeCount,
				ProvisionalExpiries: m.ProvisionalExpiries,
				ArenaHandle:         h,
				EncodedLen:          encLen,
			}

			ps := t.getOrCreatePointerLocked(st, ptr)
			st.markColdDirtyLocked(ptr.PointerHash())
			oldDepth := ps.backlog()
			if ps.coldCount > 0 {
				ps.coldCount--
				if fromColdWheel && ps.coldWheelCount > 0 {
					ps.coldWheelCount--
				}
				if ps.coldCount == 0 {
					ps.coldWheelCount = 0
					ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
					ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
					ps.normPoppedMaxAtMS = emptyColdTailMaxMS
				}
			}
			t.coldItemCount.Add(-1)

			if entry.AtMS > m.NowMS+L0ImmediateHorizonMS {
				farFuture := entry.AtMS > m.NowMS+L0MaxHorizonMS
				t.l0.Add(ptr, entry, farFuture)
				ps.l0Count++
				t.l0ItemCount.Add(1)
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = entry.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInL0
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
			} else {
				ps.hw.Insert(entry)
				t.hotItemCount.Add(1)
				t.tracker.UpdateItem(m.ItemIDHash, func(r *JobRef) {
					r.AtMS = entry.AtMS
					r.LastMutLSN = lsn
					r.StateFlags = jobFlagInHot
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
			}
			t.trackerMu.Unlock()
			newDepth := ps.backlog()
			t.updatePointerReadinessLocked(ps, &events)
			st.mu.Unlock()

			if hasColdDec && t.cold != nil {
				t.enqueuePendingColdOpLocked(pendingColdOp{
					lsn:        lsn,
					kind:       coldOpDecLive,
					itemIDHash: m.ItemIDHash,
					enqueueLSN: coldDecEnqLSN,
					mutLSN:     coldDecMutLSN,
					blockID:    coldDecBlock,
					blockEpoch: coldDecEpoch,
					count:      1,
				})
			}
			t.bufferTelemetryLocked(ptr.Scope.L4, oldDepth, newDepth, clientKey{}, 0)
			t.emitEvents(events)
			return nil

		default:
			if out != nil {
				out.err = ErrNotFound
			}
			return nil
		}
	}
	if out != nil {
		out.err = ErrNotFound
	}
	return nil
}

// ============================================================================
// Deferred Cold Block Drops / Live-Item Decrements (QueueColdGate)
// ============================================================================

// enqueuePendingColdOpLocked records a ColdQueueStore block drop or live-item
// decrement produced under cmu so it executes strictly under coldGateMu and
// only after op.lsn <= persistedCommitLSN. Caller holds cmu.
func (t *Table) enqueuePendingColdOpLocked(op pendingColdOp) {
	t.pendingColdOps = append(t.pendingColdOps, op)
	t.hasPendingColdOps.Store(true)
}

// truncatePendingColdOpsLocked drops any deferred cold ops above keepLSN when
// uncommitted records are truncated. Caller holds cmu.
func (t *Table) truncatePendingColdOpsLocked(keepLSN uint64) {
	if len(t.pendingColdOps) == 0 {
		return
	}
	writeIdx := 0
	for _, op := range t.pendingColdOps {
		if op.lsn <= keepLSN {
			t.pendingColdOps[writeIdx] = op
			writeIdx++
		}
	}
	clear(t.pendingColdOps[writeIdx:])
	t.pendingColdOps = t.pendingColdOps[:writeIdx]
	t.hasPendingColdOps.Store(writeIdx > 0)
}

// drainPendingColdOpsUnderGateLocked executes all deferred cold ops whose LSN
// is <= persistedCommitLSN. Caller MUST hold coldGateMu and MUST NOT hold cmu.
func (t *Table) drainPendingColdOpsUnderGateLocked() {
	t.drainPendingColdOpsUpToUnderGateLocked(0)
}

// drainPendingColdOpsUpToUnderGateLocked executes all deferred cold ops whose
// LSN is <= min(persistedCommitLSN, maxLSN) (when maxLSN > 0).
// Caller MUST hold coldGateMu and MUST NOT hold cmu.
func (t *Table) drainPendingColdOpsUpToUnderGateLocked(maxLSN uint64) {
	if t.cold == nil {
		return
	}
	if !t.hasPendingColdOps.Load() {
		if len(t.poppedByRefillDedup) > 0 {
			// Acquire cmu briefly so any concurrent apply*Locked that raced with
			// refillPointerFromCold has finished enqueuing into pendingColdOps.
			t.cmu.Lock()
			empty := len(t.pendingColdOps) == 0
			t.cmu.Unlock()
			if empty {
				clear(t.poppedByRefillDedup)
				return
			}
		} else {
			return
		}
	}
	for {
		t.cmu.Lock()
		if len(t.pendingColdOps) == 0 {
			t.hasPendingColdOps.Store(false)
			t.cmu.Unlock()
			if len(t.poppedByRefillDedup) > 0 {
				clear(t.poppedByRefillDedup)
			}
			return
		}
		pLSN := t.persistedCommitLSN.Load()
		limit := pLSN
		if maxLSN > 0 && maxLSN < limit {
			limit = maxLSN
		}
		var ready []pendingColdOp
		writeIdx := 0
		for _, op := range t.pendingColdOps {
			if op.lsn <= limit {
				ready = append(ready, op)
			} else {
				t.pendingColdOps[writeIdx] = op
				writeIdx++
			}
		}
		clear(t.pendingColdOps[writeIdx:])
		if writeIdx == 0 && cap(t.pendingColdOps) > 1024 {
			t.pendingColdOps = nil
		} else {
			t.pendingColdOps = t.pendingColdOps[:writeIdx]
		}
		t.hasPendingColdOps.Store(writeIdx > 0)
		t.cmu.Unlock()

		for _, op := range ready {
			switch op.kind {
			case coldOpDecLive:
				if op.itemIDHash != 0 && len(t.poppedByRefillDedup) > 0 {
					dk := poppedDedupKey{
						itemIDHash: op.itemIDHash,
						enqueueLSN: op.enqueueLSN,
						mutLSN:     op.mutLSN,
					}
					if cnt := t.poppedByRefillDedup[dk]; cnt > 0 {
						if cnt == 1 {
							delete(t.poppedByRefillDedup, dk)
						} else {
							t.poppedByRefillDedup[dk] = cnt - 1
						}
						continue
					}
				}
				t.cold.DecrementBlockLiveItems(op.blockID, op.blockEpoch, op.count)
			case coldOpDropPtr:
				_, _ = t.cold.DropPointerFIFO(t.vshard, op.ptrHash, op.lsn)
			case coldOpDropGroupTS:
				_, _, _ = t.cold.DropBlocksInGroupTSRange(t.vshard, op.ptrHash, op.startMS, op.endMS)
			}
		}

		// When all queued pendingColdOps have been drained after acquiring cmu,
		// no earlier racing apply*Locked can still emit a matching coldOpDecLive.
		if writeIdx == 0 && len(t.poppedByRefillDedup) > 0 {
			clear(t.poppedByRefillDedup)
		}

		// Re-check once if persistedCommitLSN advanced concurrently while we
		// held coldGateMu so a racing SetPersistedCommitLSN whose TryLock
		// failed never leaves newly-persisted ops stranded.
		if writeIdx == 0 || (maxLSN > 0 && pLSN >= maxLSN) || t.persistedCommitLSN.Load() <= pLSN {
			return
		}
	}
}

// tryDrainPendingColdOps attempts a non-blocking drain of persisted pending
// cold ops. If a checkpoint currently holds coldGateMu, it returns immediately
// without blocking foreground commits; the checkpoint drains them after
// WriteCheckpoint finishes. Caller MUST NOT hold cmu or coldGateMu.
func (t *Table) tryDrainPendingColdOps() {
	if t.cold == nil || !t.hasPendingColdOps.Load() || t.closed.Load() {
		return
	}
	if !t.coldGateMu.TryLock() {
		return
	}
	t.drainPendingColdOpsUnderGateLocked()
	t.coldGateMu.Unlock()
}

// ============================================================================
// L0 Promotion, Cold Spill/Refill & Checkpoint/Restore
// ============================================================================

// PromoteDue promotes all due L0 items (AtMS <= nowMS + 5s) into their pointer
// HeadWindows and advances ColdQueueStore's disk timing wheel when configured.
func (t *Table) PromoteDue(ctx context.Context, nowMS int64) (int, error) {
	if t.closed.Load() {
		return 0, ErrClosed
	}
	horizonMS := nowMS + L0ImmediateHorizonMS
	due := t.l0.CollectDueL0(horizonMS)
	if len(due) > 0 {
		sim.BuggifyYield("queue.l0.after_detach")
	}
	promoted := 0
	for _, ent := range due {
		if t.insertPromotedL0Entry(ent) {
			promoted++
		}
	}

	if t.cold != nil {
		var coldEvents []ReadyEvent
		t.coldGateMu.Lock()
		t.drainPendingColdOpsUnderGateLocked()
		t.cmu.Lock()
		tombCheck := t.makeWheelCopyCheck()
		_, _, err := t.cold.AdvanceWheel(ctx, t.vshard, nowMS, coldqueue.CascadeBudget{
			MaxItems:          4096,
			MaxBytes:          16 << 20,
			PromoteDeadlineMS: horizonMS,
		}, tombCheck, func(batch []coldqueue.ColdItem, stormMode bool) error {
			n, bErr := t.insertPromotedColdBatchLocked(batch, stormMode, &coldEvents)
			promoted += n
			return bErr
		})
		t.cmu.Unlock()
		t.coldGateMu.Unlock()
		t.emitEvents(coldEvents)
		if err != nil {
			return promoted, err
		}
	}
	return promoted, nil
}

func (t *Table) promoteDueForPointer(ptr PointerKey, horizonMS int64) int {
	due := t.l0.CollectDueForPointer(ptr, horizonMS)
	if len(due) > 0 {
		sim.BuggifyYield("queue.l0.after_detach")
	}
	promoted := 0
	for _, ent := range due {
		if t.insertPromotedL0Entry(ent) {
			promoted++
		}
	}
	return promoted
}

func (t *Table) insertPromotedL0Entry(ent l0Entry) bool {
	var events []ReadyEvent
	t.cmu.Lock()
	st := t.stripeOf(ent.Pointer)
	st.mu.Lock()

	// Atomically claim the in-transit L0 entry under QueueCommit -> QueueStripe -> QueueTracker -> QueueWheel.
	// If a concurrent Cancel or Claim already removed it during queue.l0.after_detach,
	// TakeInTransit returns false and we must NOT double-free or double-decrement.
	t.trackerMu.Lock()
	claimedEnt, stillInTransit := t.l0.TakeInTransit(ent.Entry.ItemIDHash)
	if !stillInTransit {
		t.trackerMu.Unlock()
		st.mu.Unlock()
		t.cmu.Unlock()
		return false
	}
	ps := t.getOrCreatePointerLocked(st, claimedEnt.Pointer)
	if ps.l0Count > 0 {
		ps.l0Count--
	}
	t.l0ItemCount.Add(-1)

	_, _, stillTracked := t.tracker.GetByItem(claimedEnt.Entry.ItemIDHash)
	canceled := !stillTracked
	if !canceled && t.tombstones.HasAny() {
		canceled = t.tombstones.IsColdItemCanceled(
			claimedEnt.Pointer.Scope.L4,
			claimedEnt.Pointer.PointerHash(),
			claimedEnt.Entry.GroupID,
			claimedEnt.Entry.ItemIDHash,
			claimedEnt.Entry.EnqueueLSN,
		)
	}
	if canceled {
		if stillTracked {
			t.tracker.RemoveItem(claimedEnt.Entry.ItemIDHash)
		}
		t.trackerMu.Unlock()
		_ = t.arena.Free(claimedEnt.Entry.ArenaHandle)
		t.backlogSize.Add(-1)
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()
		t.cmu.Unlock()
		t.emitEvents(events)
		return false
	}

	if !ps.hw.Insert(claimedEnt.Entry) {
		t.trackerMu.Unlock()
		_ = t.arena.Free(claimedEnt.Entry.ArenaHandle)
		t.backlogSize.Add(-1)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()
		t.cmu.Unlock()
		return false
	}
	t.hotItemCount.Add(1)
	t.tracker.UpdateItem(claimedEnt.Entry.ItemIDHash, func(ref *JobRef) {
		ref.StateFlags = jobFlagInHot
		ref.ColdBlockID = 0
		ref.ColdBlockEpoch = 0
		ref.ColdSlot = 0
		ref.ColdBlkType = 0
	})
	t.trackerMu.Unlock()

	t.updatePointerReadinessLocked(ps, &events)
	st.mu.Unlock()
	t.cmu.Unlock()
	t.emitEvents(events)
	return true
}

// insertPromotedColdBatchLocked promotes due wheel items into hot HeadWindows
// (and, when stormMode is true, caps per-pointer HeadWindow insertions at K_hot
// while streaming excess due items directly into ColdFIFO via AppendFIFO with
// zero hot Arena allocations).
//
// In non-storm mode, returning ErrArenaFull before any mutation ensures
// ColdQueueStore.AdvanceWheel does NOT consume or retire the wheel segment.
// Caller holds coldGateMu and cmu (QueueCommit).
func (t *Table) insertPromotedColdBatchLocked(batch []coldqueue.ColdItem, stormMode bool, events *[]ReadyEvent) (int, error) {
	type livePromo struct {
		ptr    PointerKey
		ci     *coldqueue.ColdItem
		handle ArenaHandle
		encLen uint32
	}
	live := make([]livePromo, 0, len(batch))
	t.trackerMu.Lock()
	for i := range batch {
		ci := &batch[i]
		ptr, ok := t.tracker.LookupPointer(ci.PointerHash)
		if !ok {
			continue
		}
		ref, _, stillTracked := t.tracker.GetByItem(ci.ItemIDHash)
		if !stillTracked || ref.StateFlags&jobFlagInCold == 0 ||
			ref.StateFlags&jobFlagInColdFIFO != 0 ||
			(ref.StateFlags&jobFlagHasColdLoc != 0 && ref.ColdBlkType == coldqueue.BlockTypeFIFODedicated) ||
			ref.EnqueueLSN != ci.EnqueueLSN {
			continue
		}
		if coldItemMutLSN(ci) < ref.mutLSN() {
			// Discard stale cold copy from before a later Requeue/Unclaim.
			continue
		}
		live = append(live, livePromo{ptr: ptr, ci: ci})
	}
	t.trackerMu.Unlock()

	if len(live) == 0 {
		return 0, nil
	}

	if stormMode && t.cold != nil {
		// Group by pointer and sort each pointer's due items ascending so the
		// earliest items fill HeadWindow up to K_hot and excess items stream
		// directly into ColdFIFO without allocating hot arena pages.
		byPtr := make(map[PointerKey][]livePromo)
		ptrOrder := make([]PointerKey, 0, 8)
		for _, lp := range live {
			if _, exists := byPtr[lp.ptr]; !exists {
				ptrOrder = append(ptrOrder, lp.ptr)
			}
			byPtr[lp.ptr] = append(byPtr[lp.ptr], lp)
		}

		kHot := t.AdaptiveKHot()
		if kHot < 1 {
			kHot = 1
		}
		promoted := 0
		for _, ptr := range ptrOrder {
			items := byPtr[ptr]
			sort.Slice(items, func(i, j int) bool {
				if items[i].ci.AtMS != items[j].ci.AtMS {
					return items[i].ci.AtMS < items[j].ci.AtMS
				}
				return items[i].ci.ItemIDHash < items[j].ci.ItemIDHash
			})

			st := t.stripeOf(ptr)
			st.mu.Lock()
			ps := t.getOrCreatePointerLocked(st, ptr)
			hwLen := ps.hw.Len()
			parked := ps.parked
			coldFloor := ps.hw.coldFloorMS
			coldTailMax := ps.hw.coldTailMaxAtMS
			normPoppedMax := ps.normPoppedMaxAtMS
			st.mu.Unlock()

			hotRoom := kHot - hwLen
			if hotRoom < 0 {
				hotRoom = 0
			}
			if hotRoom > len(items) {
				hotRoom = len(items)
			}

			hotSlice := items[:hotRoom]
			coldSlice := items[hotRoom:]

			// Allocate hot arena handles up to hotRoom; if arena headroom runs
			// out in storm mode, overflow the remainder directly to coldSlice.
			hotAllocated := 0
			for i := range hotSlice {
				ci := hotSlice[i].ci
				h, encLen, err := t.arena.AllocPackedItemRespectingReserved(ci.ItemID, ci.ConstraintKeys, ci.Payload)
				if err != nil {
					if errors.Is(err, errArenaOutOfMemory) {
						rem := make([]livePromo, 0, len(hotSlice)-i+len(coldSlice))
						rem = append(rem, hotSlice[i:]...)
						rem = append(rem, coldSlice...)
						hotSlice = hotSlice[:i]
						coldSlice = rem
						break
					}
					for j := 0; j < hotAllocated; j++ {
						_ = t.arena.Free(hotSlice[j].handle)
					}
					return promoted, err
				}
				hotSlice[i].handle = h
				hotSlice[i].encLen = encLen
				hotAllocated++
			}

			// Route excess storm items straight into ColdFIFO OFF QueueStripe.
			var prioItems, normItems []coldqueue.ColdItem
			var prioHints, normHints []coldqueue.ColdLocHint
			minColdAtMS := coldqueue.EmptyWatermarkMS
			maxNormAtMS := emptyColdTailMaxMS
			if len(coldSlice) > 0 {
				for i := range coldSlice {
					ci := *coldSlice[i].ci
					routePriority := (coldFloor != coldqueue.EmptyWatermarkMS && ci.AtMS < coldFloor) ||
						(coldTailMax != emptyColdTailMaxMS && ci.AtMS < coldTailMax) ||
						(normPoppedMax != emptyColdTailMaxMS && ci.AtMS < normPoppedMax)
					if routePriority {
						prioItems = append(prioItems, ci)
					} else {
						normItems = append(normItems, ci)
						if ci.AtMS > coldTailMax {
							coldTailMax = ci.AtMS
						}
						if ci.AtMS > maxNormAtMS {
							maxNormAtMS = ci.AtMS
						}
					}
					if ci.AtMS < minColdAtMS {
						minColdAtMS = ci.AtMS
					}
					if ci.AtMS < coldFloor {
						coldFloor = ci.AtMS
					}
				}
				ptrHash := ptr.PointerHash()
				if len(prioItems) > 0 {
					var err error
					prioHints, err = t.cold.AppendFIFO(t.vshard, ptrHash, coldqueue.LanePriority, parked, prioItems)
					if err != nil {
						for j := 0; j < hotAllocated; j++ {
							_ = t.arena.Free(hotSlice[j].handle)
						}
						return promoted, err
					}
				}
				if len(normItems) > 0 {
					var err error
					normHints, err = t.cold.AppendFIFO(t.vshard, ptrHash, coldqueue.LaneNormal, parked, normItems)
					if err != nil {
						// Roll back LanePriority live-item counts if LanePriority
						// already succeeded so BlockTable.LiveItems never leaks.
						if len(prioHints) > 0 {
							st.mu.Lock()
							st.markColdDirtyLocked(ptrHash)
							st.mu.Unlock()
						}
						for _, h := range prioHints {
							if h.Valid {
								t.cold.DecrementBlockLiveItems(h.BlockID, h.BlockEpoch, 1)
							}
						}
						for j := 0; j < hotAllocated; j++ {
							_ = t.arena.Free(hotSlice[j].handle)
						}
						return promoted, err
					}
				}
			}

			st.mu.Lock()
			ps = t.getOrCreatePointerLocked(st, ptr)

			// Commit hotSlice items into HeadWindow.
			for i := range hotSlice {
				p := &hotSlice[i]
				ci := p.ci
				t.trackerMu.Lock()
				ref, _, stillTracked := t.tracker.GetByItem(ci.ItemIDHash)
				stillLiveCold := stillTracked && ref.StateFlags&jobFlagInCold != 0 &&
					ref.StateFlags&jobFlagInColdFIFO == 0 &&
					(ref.StateFlags&jobFlagHasColdLoc == 0 || ref.ColdBlkType != coldqueue.BlockTypeFIFODedicated) &&
					ref.EnqueueLSN == ci.EnqueueLSN && coldItemMutLSN(ci) >= ref.mutLSN()
				if stillLiveCold {
					mutLSN := coldItemMutLSN(ci)
					t.tracker.UpdateItem(ci.ItemIDHash, func(r *JobRef) {
						r.StateFlags = jobFlagInHot
						if mutLSN > r.LastMutLSN {
							r.LastMutLSN = mutLSN
						}
						r.ColdBlockID = 0
						r.ColdBlockEpoch = 0
						r.ColdSlot = 0
						r.ColdBlkType = 0
					})
				}
				t.trackerMu.Unlock()
				if !stillLiveCold {
					_ = t.arena.Free(p.handle)
					continue
				}
				if ps.coldCount > 0 {
					ps.coldCount--
					if ps.coldWheelCount > 0 {
						ps.coldWheelCount--
					}
					if ps.coldCount == 0 {
						ps.coldWheelCount = 0
						ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
						ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
						ps.normPoppedMaxAtMS = emptyColdTailMaxMS
					}
				}
				t.coldItemCount.Add(-1)
				if !ps.hw.Insert(hotEntry{
					AtMS:                ci.AtMS,
					ItemIDHash:          ci.ItemIDHash,
					GroupID:             ci.GroupID,
					EnqueueLSN:          ci.EnqueueLSN,
					LastMutLSN:          coldItemMutLSN(ci),
					Flags:               ci.Flags,
					Attempt:             ci.Attempt,
					ScavengeCount:       ci.ScavengeCount,
					ProvisionalExpiries: ci.ProvisionalExpiries,
					ArenaHandle:         p.handle,
					EncodedLen:          p.encLen,
				}) {
					_ = t.arena.Free(p.handle)
					t.backlogSize.Add(-1)
					continue
				}
				t.hotItemCount.Add(1)
				promoted++
			}

			// Update ColdLocHint and pointer watermarks for coldSlice items
			// streamed directly into ColdFIFO (coldCount & backlogSize stay
			// unchanged because they remain cold items).
			if len(coldSlice) > 0 {
				var movedFromWheel int64
				updateColdHints := func(cis []coldqueue.ColdItem, hints []coldqueue.ColdLocHint) {
					for i := range cis {
						ci := &cis[i]
						var hint coldqueue.ColdLocHint
						if i < len(hints) {
							hint = hints[i]
						}
						mutLSN := coldItemMutLSN(ci)
						t.tracker.UpdateItem(ci.ItemIDHash, func(r *JobRef) {
							if r.StateFlags&jobFlagInCold == 0 || r.StateFlags&jobFlagInColdFIFO != 0 {
								st.markColdDirtyLocked(ptr.PointerHash())
								return
							}
							movedFromWheel++
							if mutLSN > r.LastMutLSN {
								r.LastMutLSN = mutLSN
							}
							if hint.Valid {
								r.StateFlags = jobFlagInCold | jobFlagInColdFIFO | jobFlagHasColdLoc
								r.ColdBlockID = hint.BlockID
								r.ColdBlockEpoch = hint.BlockEpoch
								r.ColdSlot = hint.SlotOrPage
								r.ColdBlkType = hint.BlockType
							} else {
								r.StateFlags = jobFlagInCold | jobFlagInColdFIFO
								r.ColdBlockID = 0
								r.ColdBlockEpoch = 0
								r.ColdSlot = 0
								r.ColdBlkType = 0
							}
						})
					}
				}
				t.trackerMu.Lock()
				updateColdHints(prioItems, prioHints)
				updateColdHints(normItems, normHints)
				t.trackerMu.Unlock()

				if movedFromWheel > 0 {
					if ps.coldWheelCount >= movedFromWheel {
						ps.coldWheelCount -= movedFromWheel
					} else {
						ps.coldWheelCount = 0
					}
				}

				if minColdAtMS < ps.hw.coldFloorMS {
					ps.hw.coldFloorMS = minColdAtMS
				}
				if maxNormAtMS > ps.hw.coldTailMaxAtMS {
					ps.hw.coldTailMaxAtMS = maxNormAtMS
				}
				promoted += len(coldSlice)
			}

			t.updatePointerReadinessLocked(ps, events)
			st.mu.Unlock()
		}
		return promoted, nil
	}

	// Pre-allocate ALL arena handles before mutating ANY item, honoring bytes
	// pre-reserved for staged primary Enqueue/CommitLease/Requeue mutations.
	for i := range live {
		ci := live[i].ci
		h, encLen, err := t.arena.AllocPackedItemRespectingReserved(ci.ItemID, ci.ConstraintKeys, ci.Payload)
		if err != nil {
			for j := 0; j < i; j++ {
				_ = t.arena.Free(live[j].handle)
			}
			if errors.Is(err, errArenaOutOfMemory) {
				err = ErrArenaFull
			}
			return 0, err
		}
		live[i].handle = h
		live[i].encLen = encLen
	}

	promoted := 0
	for i := range live {
		p := &live[i]
		ci := p.ci
		st := t.stripeOf(p.ptr)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, p.ptr)

		t.trackerMu.Lock()
		ref, _, stillTracked := t.tracker.GetByItem(ci.ItemIDHash)
		stillLiveCold := stillTracked && ref.StateFlags&jobFlagInCold != 0 &&
			ref.StateFlags&jobFlagInColdFIFO == 0 &&
			(ref.StateFlags&jobFlagHasColdLoc == 0 || ref.ColdBlkType != coldqueue.BlockTypeFIFODedicated) &&
			ref.EnqueueLSN == ci.EnqueueLSN && coldItemMutLSN(ci) >= ref.mutLSN()
		if stillLiveCold {
			mutLSN := coldItemMutLSN(ci)
			t.tracker.UpdateItem(ci.ItemIDHash, func(r *JobRef) {
				r.StateFlags = jobFlagInHot
				if mutLSN > r.LastMutLSN {
					r.LastMutLSN = mutLSN
				}
				r.ColdBlockID = 0
				r.ColdBlockEpoch = 0
				r.ColdSlot = 0
				r.ColdBlkType = 0
			})
		}
		t.trackerMu.Unlock()
		if !stillLiveCold {
			_ = t.arena.Free(p.handle)
			st.mu.Unlock()
			continue
		}

		if ps.coldCount > 0 {
			ps.coldCount--
			if ps.coldWheelCount > 0 {
				ps.coldWheelCount--
			}
			if ps.coldCount == 0 {
				ps.coldWheelCount = 0
				ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
				ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				ps.normPoppedMaxAtMS = emptyColdTailMaxMS
			}
		}
		t.coldItemCount.Add(-1)

		inserted := ps.hw.Insert(hotEntry{
			AtMS:                ci.AtMS,
			ItemIDHash:          ci.ItemIDHash,
			GroupID:             ci.GroupID,
			EnqueueLSN:          ci.EnqueueLSN,
			LastMutLSN:          coldItemMutLSN(ci),
			Flags:               ci.Flags,
			Attempt:             ci.Attempt,
			ScavengeCount:       ci.ScavengeCount,
			ProvisionalExpiries: ci.ProvisionalExpiries,
			ArenaHandle:         p.handle,
			EncodedLen:          p.encLen,
		})
		if !inserted {
			_ = t.arena.Free(p.handle)
			t.backlogSize.Add(-1)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			continue
		}
		t.hotItemCount.Add(1)
		t.updatePointerReadinessLocked(ps, events)
		st.mu.Unlock()
		promoted++
	}
	return promoted, nil
}

// makeColdTombstoneCheck returns an O(1), zero-allocation TombstoneCheck backed
// by GroupJobTracker's leaf-locked coldLive index (zero full-shard scan and
// zero QueueCold -> QueueTracker lockrank inversions).
func (t *Table) makeColdTombstoneCheck() coldqueue.TombstoneCheck {
	return func(_ [16]byte, itemIDHash uint64, enqueueLSN uint64) bool {
		return !t.tracker.IsLiveColdItem(false, 0, itemIDHash, enqueueLSN)
	}
}

func (t *Table) makePointerTombstoneCheck(ptr PointerKey) coldqueue.TombstoneCheck {
	ptrHash := ptr.PointerHash()
	return func(_ [16]byte, itemIDHash uint64, enqueueLSN uint64) bool {
		return !t.tracker.IsLiveColdItem(true, ptrHash, itemIDHash, enqueueLSN)
	}
}

// makeWheelCopyCheck returns the check that AdvanceWheel uses.  It skips a
// copy that is canceled, that belongs to another pointer, or whose LastMutLSN
// is older than the tracker ref's mutLSN.  The mutate that made the copy stale
// decrements its block when the tracker ref has the block location, and a
// second decrement frees the block while another item in it is unread.
func (t *Table) makeWheelCopyCheck() coldqueue.ItemTombstoneCheck {
	return func(ci *coldqueue.ColdItem) bool {
		return !t.tracker.IsLiveColdItemMut(true, ci.PointerHash, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci))
	}
}

// makePointerCopyCheck returns the check that PopFIFO uses for ptr's cold FIFO.
// It skips stale copies for the same reason as makeWheelCopyCheck.
func (t *Table) makePointerCopyCheck(ptr PointerKey) coldqueue.ItemTombstoneCheck {
	ptrHash := ptr.PointerHash()
	return func(ci *coldqueue.ColdItem) bool {
		return !t.tracker.IsLiveColdItemMut(true, ptrHash, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci))
	}
}

// maybeSpillPointer spills excess HeadWindow items (with EnqueueLSN <=
// persistedCommitLSN) into ColdQueueStore, enforcing both adaptive K_hot and
// the Priority Flood Guard (evicting tail > 2*K_hot to LanePriority when ahead
// of coldFloorMS, else LaneNormal). Cold I/O executes strictly OFF QueueStripe!
func (t *Table) maybeSpillPointer(ptr PointerKey) {
	if t.cold == nil {
		return
	}
	persistedLSN := t.persistedCommitLSN.Load()
	if persistedLSN == 0 {
		return
	}
	kHot := t.AdaptiveKHot()
	// Fast path: skip coldGateMu/cmu entirely when HeadWindow is within K_hot.
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	needSpill := ps != nil && ps.hw.Len() > kHot
	st.mu.Unlock()
	if !needSpill {
		return
	}
	// Opportunistic spill must never block foreground Enqueue/CommitLease on a
	// background checkpoint WriteCheckpoint fsync.
	if !t.coldGateMu.TryLock() {
		return
	}
	defer t.coldGateMu.Unlock()
	t.drainPendingColdOpsUnderGateLocked()
	t.spillPointerUpToLocked(ptr, kHot, persistedLSN)
}

func (t *Table) spillPointerUpTo(ptr PointerKey, kHot int, persistedLSN uint64) {
	if t.cold == nil || persistedLSN == 0 {
		return
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	t.drainPendingColdOpsUpToUnderGateLocked(persistedLSN)
	t.spillPointerUpToLocked(ptr, kHot, persistedLSN)
}

func (t *Table) spillPointerUpToLocked(ptr PointerKey, kHot int, persistedLSN uint64) {
	if t.cold == nil || persistedLSN == 0 {
		return
	}
	// Caller holds coldGateMu (QueueColdGate), which serializes with
	// SpillAndCheckpoint, RestoreFromCheckpoint, refillPointerFromCold, and
	// drainPendingColdOps. Run strictly OFF QueueCommit (t.cmu) and QueueStripe
	// during ColdQueueStore.AppendFIFO so foreground WAL commits never block on
	// cold disk I/O!

	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps == nil {
		st.mu.Unlock()
		return
	}
	hwLen := ps.hw.Len()
	// Priority Flood Guard & strict NormalColdFIFO ordering: when cold already
	// has items (coldCount > 0), keep earlier items (AtMS < coldFloorMS or
	// AtMS < coldTailMaxAtMS) in HeadWindow up to 2*kHot before overflowing
	// them to LanePriority, so NormalColdFIFO remains strictly non-decreasing.
	limit := kHot
	if ps.coldCount > 0 && hwLen > kHot && hwLen <= 2*kHot {
		if maxEnt, ok := ps.hw.PeekMax(); ok &&
			(maxEnt.AtMS < ps.hw.coldFloorMS || (ps.hw.coldTailMaxAtMS != emptyColdTailMaxMS && maxEnt.AtMS < ps.hw.coldTailMaxAtMS)) {
			limit = 2 * kHot
		}
	}
	if hwLen <= limit {
		st.mu.Unlock()
		return
	}
	excess := hwLen - limit
	evicted := ps.hw.PopEvictableTail(excess, persistedLSN, nil)
	if len(evicted) == 0 {
		st.mu.Unlock()
		return
	}
	coldFloor := ps.hw.coldFloorMS
	hadCold := ps.coldCount > 0
	parked := ps.parked

	// PopEvictableTail returns entries in descending (AtMS, ItemIDHash) order;
	// reverse in place into ascending order so NormalColdFIFO receives strictly
	// non-decreasing AtMS without falsely routing monotonic batches to LanePriority.
	for i, j := 0, len(evicted)-1; i < j; i, j = i+1, j-1 {
		evicted[i], evicted[j] = evicted[j], evicted[i]
	}

	var prioItems, normItems []coldqueue.ColdItem
	var prioHandles, normHandles []ArenaHandle
	for _, e := range evicted {
		idB, ckB, plB, err := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
		if err != nil {
			// Put back on error.
			ps.hw.Insert(e)
			continue
		}
		ci := coldqueue.ColdItem{
			ItemIDHash:          e.ItemIDHash,
			GroupID:             e.GroupID,
			PointerHash:         ptr.PointerHash(),
			AtMS:                e.AtMS,
			EnqueueLSN:          e.EnqueueLSN,
			LastMutLSN:          e.mutLSN(),
			Flags:               e.Flags,
			Attempt:             e.Attempt,
			ScavengeCount:       e.ScavengeCount,
			ProvisionalExpiries: e.ProvisionalExpiries,
			ItemID:              idB,
			ConstraintKeys:      ckB,
			Payload:             plB,
		}
		// Route to LanePriority whenever appending to NormalColdFIFO would
		// violate non-decreasing AtMS order (e.AtMS < coldFloor, < coldTailMaxAtMS,
		// or < normPoppedMaxAtMS).
		routePriority := (coldFloor != coldqueue.EmptyWatermarkMS && e.AtMS < coldFloor) ||
			(hadCold && ps.hw.coldTailMaxAtMS != emptyColdTailMaxMS && e.AtMS < ps.hw.coldTailMaxAtMS) ||
			(hadCold && ps.normPoppedMaxAtMS != emptyColdTailMaxMS && e.AtMS < ps.normPoppedMaxAtMS)
		if routePriority {
			prioItems = append(prioItems, ci)
			prioHandles = append(prioHandles, e.ArenaHandle)
		} else {
			normItems = append(normItems, ci)
			normHandles = append(normHandles, e.ArenaHandle)
			if e.AtMS > ps.hw.coldTailMaxAtMS {
				ps.hw.coldTailMaxAtMS = e.AtMS
			}
		}
		t.hotItemCount.Add(-1)
		ps.coldCount++
		hadCold = true
		t.coldItemCount.Add(1)
		if e.AtMS < ps.hw.coldFloorMS {
			ps.hw.coldFloorMS = e.AtMS
		}
	}
	// Mark spilled items as jobFlagInCold|jobFlagInColdFIFO under QueueStripe -> QueueTracker
	// before releasing QueueStripe so GroupJobTracker stays coherent with ps.coldCount.
	if len(prioItems) > 0 || len(normItems) > 0 {
		t.trackerMu.Lock()
		for i := range prioItems {
			t.tracker.UpdateItem(prioItems[i].ItemIDHash, func(ref *JobRef) {
				ref.StateFlags = jobFlagInCold | jobFlagInColdFIFO
				ref.ColdBlockID = 0
				ref.ColdBlockEpoch = 0
				ref.ColdSlot = 0
				ref.ColdBlkType = 0
			})
		}
		for i := range normItems {
			t.tracker.UpdateItem(normItems[i].ItemIDHash, func(ref *JobRef) {
				ref.StateFlags = jobFlagInCold | jobFlagInColdFIFO
				ref.ColdBlockID = 0
				ref.ColdBlockEpoch = 0
				ref.ColdSlot = 0
				ref.ColdBlkType = 0
			})
		}
		t.trackerMu.Unlock()
	}
	st.mu.Unlock()

	// Perform ColdQueueStore.AppendFIFO strictly OFF QueueStripe!
	ptrHash := ptr.PointerHash()
	appendLane := func(lane coldqueue.LaneID, items []coldqueue.ColdItem, handles []ArenaHandle) {
		if len(items) == 0 {
			return
		}
		hints, err := t.cold.AppendFIFO(t.vshard, ptrHash, lane, parked, items)
		if err != nil {
			// Re-insert ONLY still-live, non-tombstoned items into HeadWindow on
			// cold error (never resurrecting a canceled or pruned pointer/item).
			var events []ReadyEvent
			st.mu.Lock()
			var ps2 *pointerState
			t.trackerMu.Lock()
			for i, ci := range items {
				ref, _, tracked := t.tracker.GetByItem(ci.ItemIDHash)
				canceled := !tracked || ref.StateFlags&jobFlagInCold == 0 ||
					ref.EnqueueLSN != ci.EnqueueLSN || coldItemMutLSN(&ci) < ref.mutLSN() ||
					(t.tombstones.HasAny() && t.tombstones.IsColdItemCanceled(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN))
				if canceled {
					_ = t.arena.Free(handles[i])
					continue
				}
				if ps2 == nil {
					ps2 = t.getOrCreatePointerLocked(st, ptr)
				}
				ps2.hw.Insert(hotEntry{
					AtMS:                ci.AtMS,
					ItemIDHash:          ci.ItemIDHash,
					GroupID:             ci.GroupID,
					EnqueueLSN:          ci.EnqueueLSN,
					LastMutLSN:          coldItemMutLSN(&ci),
					Flags:               ci.Flags,
					Attempt:             ci.Attempt,
					ScavengeCount:       ci.ScavengeCount,
					ProvisionalExpiries: ci.ProvisionalExpiries,
					ArenaHandle:         handles[i],
					EncodedLen:          uint32(packedItemHeaderLen + len(ci.ItemID) + len(ci.ConstraintKeys) + len(ci.Payload)),
				})
				if ps2.coldCount > 0 {
					ps2.coldCount--
					if ps2.coldCount == 0 {
						ps2.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
						ps2.hw.coldTailMaxAtMS = emptyColdTailMaxMS
						ps2.normPoppedMaxAtMS = emptyColdTailMaxMS
					}
				}
				t.coldItemCount.Add(-1)
				t.hotItemCount.Add(1)
				t.tracker.UpdateItem(ci.ItemIDHash, func(ref *JobRef) {
					ref.StateFlags = jobFlagInHot
					ref.ColdBlockID = 0
					ref.ColdBlockEpoch = 0
					ref.ColdSlot = 0
					ref.ColdBlkType = 0
				})
			}
			t.trackerMu.Unlock()
			if ps2 != nil {
				t.updatePointerReadinessLocked(ps2, &events)
			}
			st.mu.Unlock()
			t.emitEvents(events)
			return
		}
		// Free off-heap ArenaHandles and update GroupJobTracker with ColdLocHint
		// (including BlockEpoch so recycled blocks are never decremented).
		// If a concurrent Cancel*/MutateItemByID/Claim removed or mutated an item
		// while AppendFIFO ran off-cmu, jobFlagHasColdLoc was 0 so apply did not
		// queue coldOpDecLive — decrement BlockTable[BlockID].liveItems directly
		// under coldGateMu so blocks are never leaked and never double-decremented.
		var staleDecs []coldBlockDec
		t.trackerMu.Lock()
		hadStale := false
		for i, ci := range items {
			var hint coldqueue.ColdLocHint
			if i < len(hints) {
				hint = hints[i]
			}
			updated := false
			t.tracker.UpdateItem(ci.ItemIDHash, func(ref *JobRef) {
				if ref.StateFlags&jobFlagInCold == 0 || ref.EnqueueLSN != ci.EnqueueLSN || coldItemMutLSN(&ci) < ref.mutLSN() {
					return
				}
				updated = true
				if hint.Valid {
					ref.StateFlags |= jobFlagHasColdLoc
					ref.ColdBlockID = hint.BlockID
					ref.ColdBlockEpoch = hint.BlockEpoch
					ref.ColdSlot = hint.SlotOrPage
					ref.ColdBlkType = hint.BlockType
				}
			})
			if !updated {
				hadStale = true
				if hint.Valid {
					staleDecs = append(staleDecs, coldBlockDec{id: hint.BlockID, epoch: hint.BlockEpoch})
				}
			}
		}
		t.trackerMu.Unlock()
		if hadStale {
			st.mu.Lock()
			st.markColdDirtyLocked(ptrHash)
			st.mu.Unlock()
		}
		for _, dec := range staleDecs {
			t.cold.DecrementBlockLiveItems(dec.id, dec.epoch, 1)
		}
		for _, h := range handles {
			_ = t.arena.Free(h)
		}
	}

	appendLane(coldqueue.LanePriority, prioItems, prioHandles)
	appendLane(coldqueue.LaneNormal, normItems, normHandles)
}

// refillPointerFromCold pops from ColdQueueStore (merge-popping min(Lane0, Lane1))
// strictly OFF QueueStripe and QueueOrder locks, tracking detached items in
// inTransitCold across queue.pop.after_detach so concurrent Cancel and
// SpillAndCheckpoint never lose items or double-decrement BacklogSize.
//
// If a popped batch is 100% canceled/skipped by tombstones, refill loops
// (bounded) until valid items are loaded or ColdEmpty == true. If the arena
// fills during refill, uninserted items are cleanly preserved (re-appended to
// LanePriority or retained in inTransitCold) with zero item loss.
func (t *Table) refillPointerFromCold(ctx context.Context, ptr PointerKey, kHot, minNeed int) error {
	if t.cold == nil {
		return nil
	}
	ptrHash := ptr.PointerHash()

	// Determine how many items to refill.
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps == nil || ps.coldCount <= 0 {
		st.mu.Unlock()
		return nil
	}
	need := kHot - ps.hw.Len()
	if need < minNeed {
		need = minNeed
	}
	if need <= 0 {
		need = 1
	}
	parked := ps.parked
	st.mu.Unlock()

	insertedTotal := 0

	// Helper that inserts items registered in inTransitCold into HeadWindow.
	// Watermarks (coldFloorMS, normPoppedMaxAtMS, coldTailMaxAtMS) are updated
	// strictly under coldGateMu + cmu right after PopFIFO so an unlocked yield
	// at queue.pop.after_detach can NEVER overwrite newer watermarks with stale
	// pre-yield values.
	// Returns (insertedCount, arenaFull, coldEarlierThanTarget, uninserted).
	insertBatch := func(batch []coldqueue.ColdItem, checkColdEarlier bool) (int, bool, bool, []coldqueue.ColdItem) {
		var events []ReadyEvent
		inserted := 0
		var uninserted []coldqueue.ColdItem
		arenaFull := false
		coldEarlier := false

		st.mu.Lock()
		ps = st.ptrs[ptr]
		if ps == nil {
			st.mu.Unlock()
			return 0, false, false, nil
		}
		for i := range batch {
			ci := &batch[i]
			t.trackerMu.Lock()
			_, inTransit := t.inTransitCold[ci.ItemIDHash]
			ref, _, stillTracked := t.tracker.GetByItem(ci.ItemIDHash)
			stillLiveCold := inTransit && stillTracked && ref.StateFlags&jobFlagInCold != 0 &&
				ref.EnqueueLSN == ci.EnqueueLSN && coldItemMutLSN(ci) >= ref.mutLSN()
			if !stillLiveCold {
				delete(t.inTransitCold, ci.ItemIDHash)
				t.trackerMu.Unlock()
				continue
			}
			t.trackerMu.Unlock()

			h, encLen, err := t.arena.AllocPackedItemRespectingReserved(ci.ItemID, ci.ConstraintKeys, ci.Payload)
			if err != nil {
				// Arena exhausted (or remaining capacity reserved for staged writes):
				// stop cleanly and preserve remaining uninserted items.
				arenaFull = true
				for j := i; j < len(batch); j++ {
					uninserted = append(uninserted, batch[j])
				}
				break
			}
			// Re-verify under BOTH st.mu and trackerMu AFTER allocation so a
			// concurrent MutateItemByID(Delete/Reschedule) or Cancel* that ran
			// while AllocPackedItemRespectingReserved was in progress can NEVER
			// resurrect a deleted item, double-decrement coldCount, or overwrite
			// a newer mutation!
			mutLSN := coldItemMutLSN(ci)
			t.trackerMu.Lock()
			_, stillInTransit := t.inTransitCold[ci.ItemIDHash]
			curRef, _, stillTracked2 := t.tracker.GetByItem(ci.ItemIDHash)
			stillLiveCold2 := stillInTransit && stillTracked2 && curRef.StateFlags&jobFlagInCold != 0 &&
				curRef.EnqueueLSN == ci.EnqueueLSN && mutLSN >= curRef.mutLSN()
			if !stillLiveCold2 {
				delete(t.inTransitCold, ci.ItemIDHash)
				t.trackerMu.Unlock()
				_ = t.arena.Free(h)
				continue
			}
			if ps.hw.Insert(hotEntry{
				AtMS:                ci.AtMS,
				ItemIDHash:          ci.ItemIDHash,
				GroupID:             ci.GroupID,
				EnqueueLSN:          ci.EnqueueLSN,
				LastMutLSN:          mutLSN,
				Flags:               ci.Flags,
				Attempt:             ci.Attempt,
				ScavengeCount:       ci.ScavengeCount,
				ProvisionalExpiries: ci.ProvisionalExpiries,
				ArenaHandle:         h,
				EncodedLen:          encLen,
			}) {
				if ps.coldCount > 0 {
					ps.coldCount--
					if isColdWheelRef(curRef) && ps.coldWheelCount > 0 {
						ps.coldWheelCount--
					}
					if ps.coldCount == 0 {
						ps.coldWheelCount = 0
						ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
						ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
						ps.normPoppedMaxAtMS = emptyColdTailMaxMS
					}
				}
				t.coldItemCount.Add(-1)
				t.hotItemCount.Add(1)
				delete(t.inTransitCold, ci.ItemIDHash)
				t.tracker.UpdateItem(ci.ItemIDHash, func(r *JobRef) {
					r.StateFlags = jobFlagInHot
					if mutLSN > r.LastMutLSN {
						r.LastMutLSN = mutLSN
					}
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
				t.trackerMu.Unlock()
				inserted++
			} else {
				delete(t.inTransitCold, ci.ItemIDHash)
				t.trackerMu.Unlock()
				_ = t.arena.Free(h)
			}
		}
		if checkColdEarlier && !arenaFull && ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS && ps.coldCount > 0 && ps.hw.Len() > 0 {
			targetK := minNeed
			if targetK <= 0 {
				targetK = 1
			}
			seen := 0
			var kthAtMS int64
			ps.hw.ForEach(func(e hotEntry) bool {
				seen++
				kthAtMS = e.AtMS
				return seen < targetK
			})
			if seen > 0 && ps.hw.coldFloorMS <= kthAtMS {
				coldEarlier = true
			}
		}
		t.updatePointerReadinessLocked(ps, &events)
		st.mu.Unlock()
		t.emitEvents(events)
		return inserted, arenaFull, coldEarlier, uninserted
	}

	coldEarlierThanTarget := false

	// Step 0: drain any previously uninserted inTransitCold items for ptr first.
	var pendingInTransit []coldqueue.ColdItem
	t.trackerMu.Lock()
	for _, it := range t.inTransitCold {
		if it.Pointer == ptr {
			pendingInTransit = append(pendingInTransit, it.Item)
		}
	}
	t.trackerMu.Unlock()
	if len(pendingInTransit) > 0 {
		sort.Slice(pendingInTransit, func(i, j int) bool {
			if pendingInTransit[i].AtMS != pendingInTransit[j].AtMS {
				return pendingInTransit[i].AtMS < pendingInTransit[j].AtMS
			}
			return pendingInTransit[i].ItemIDHash < pendingInTransit[j].ItemIDHash
		})
		n, full, earlier, _ := insertBatch(pendingInTransit, true)
		insertedTotal += n
		coldEarlierThanTarget = earlier
		if full || (insertedTotal >= need && !coldEarlierThanTarget) {
			return nil
		}
	}

	const maxRefillBytes int64 = 16 << 20
	maxRounds := max(256, need+64)
	var refillBytes int64
	zeroInsertRounds := 0

	for round := 0; round < maxRounds && (insertedTotal < need || coldEarlierThanTarget); round++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if insertedTotal > 0 && refillBytes >= maxRefillBytes {
			break
		}
		tombCheck := t.makePointerCopyCheck(ptr)
		rem := need - insertedTotal
		if rem <= 0 {
			rem = 1
		}
		var roundPopped []coldqueue.ColdItem
		var newWM0, newWM1 int64

		// Serialize (single-lane PopFIFO + watermark update + inTransitCold
		// registration) with SpillAndCheckpoint / RestoreFromCheckpoint /
		// spillPointerUpToLocked / drainPendingColdOps strictly via coldGateMu
		// (QueueColdGate) WITHOUT holding QueueCommit (t.cmu), so foreground WAL
		// commits never stall on cold PopFIFO disk I/O!
		t.coldGateMu.Lock()
		wm0 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
		wm1 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)
		if wm0 == coldqueue.EmptyWatermarkMS && wm1 == coldqueue.EmptyWatermarkMS {
			st.mu.Lock()
			if psCur := st.ptrs[ptr]; psCur != nil {
				psCur.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
				psCur.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				psCur.normPoppedMaxAtMS = emptyColdTailMaxMS
			}
			st.mu.Unlock()
			t.coldGateMu.Unlock()
			return nil
		}

		// Read normPoppedMaxAtMS and parked fresh on every round inside
		// coldGateMu + st.mu (never cache across unlocked windows).
		st.mu.Lock()
		psCur := st.ptrs[ptr]
		if psCur == nil || psCur.coldCount <= 0 {
			st.mu.Unlock()
			t.coldGateMu.Unlock()
			return nil
		}
		normPoppedMax := psCur.normPoppedMaxAtMS
		parked = psCur.parked
		st.mu.Unlock()

		effWM1 := wm1
		if effWM1 != coldqueue.EmptyWatermarkMS && normPoppedMax != emptyColdTailMaxMS && normPoppedMax > effWM1 {
			effWM1 = normPoppedMax
		}

		// Pick strictly ONE lane per iteration so already-popped items from
		// Lane 0 are always registered and inserted before attempting Lane 1.
		// When BOTH lanes are non-empty, pop 1 item per iteration and re-check
		// wm0 vs effWM1 after each pop so skipping a canceled head item in
		// LaneNormal never jumps past an earlier item in LanePriority.
		var lane coldqueue.LaneID
		batchSize := rem
		if wm0 != coldqueue.EmptyWatermarkMS && wm1 != coldqueue.EmptyWatermarkMS {
			batchSize = 1
			if wm0 <= effWM1 {
				lane = coldqueue.LanePriority
			} else {
				lane = coldqueue.LaneNormal
			}
		} else if wm0 != coldqueue.EmptyWatermarkMS {
			lane = coldqueue.LanePriority
		} else {
			lane = coldqueue.LaneNormal
		}

		remBytes := maxRefillBytes - refillBytes
		if remBytes <= 0 {
			remBytes = maxRefillBytes
		}

		stats, popErr := t.cold.PopFIFO(ctx, t.vshard, ptrHash, lane, batchSize, remBytes, tombCheck, &roundPopped)
		if popErr != nil && len(roundPopped) == 0 {
			t.coldGateMu.Unlock()
			return popErr
		}

		newWM0 = t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
		newWM1 = t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)

		// Update coldFloorMS, normPoppedMaxAtMS, and coldTailMaxAtMS atomically
		// while still holding coldGateMu (BEFORE queue.pop.after_detach). Guard on
		// psCur.coldCount > 0 so a concurrent applyCancelPointerLocked cannot have
		// its empty watermarks overwritten by un-drained cold blocks.
		st.mu.Lock()
		if psCur := st.ptrs[ptr]; psCur != nil && psCur.coldCount > 0 {
			updatedNormPoppedMax := psCur.normPoppedMaxAtMS
			if newWM1 == coldqueue.EmptyWatermarkMS {
				updatedNormPoppedMax = emptyColdTailMaxMS
				psCur.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				psCur.normPoppedMaxAtMS = emptyColdTailMaxMS
			} else if lane == coldqueue.LaneNormal && len(roundPopped) > 0 {
				for i := range roundPopped {
					if roundPopped[i].AtMS > updatedNormPoppedMax {
						updatedNormPoppedMax = roundPopped[i].AtMS
					}
				}
				if updatedNormPoppedMax > psCur.normPoppedMaxAtMS {
					psCur.normPoppedMaxAtMS = updatedNormPoppedMax
				}
			}
			effNewWM1 := newWM1
			if effNewWM1 != coldqueue.EmptyWatermarkMS && updatedNormPoppedMax != emptyColdTailMaxMS && updatedNormPoppedMax > effNewWM1 {
				effNewWM1 = updatedNormPoppedMax
			}
			psCur.hw.coldFloorMS = min(newWM0, effNewWM1)
		}
		if newWM0 == coldqueue.EmptyWatermarkMS && newWM1 == coldqueue.EmptyWatermarkMS && st.coldDirtyPtrs != nil {
			delete(st.coldDirtyPtrs, ptrHash)
		}
		st.mu.Unlock()

		var validPopped []coldqueue.ColdItem
		staleSkipped := 0
		if len(roundPopped) > 0 {
			validPopped = make([]coldqueue.ColdItem, 0, len(roundPopped))
			t.trackerMu.Lock()
			for i := range roundPopped {
				ci := roundPopped[i]
				refillBytes += int64(coldqueue.ItemRecordOverhead + len(ci.ItemID) + len(ci.ConstraintKeys) + len(ci.Payload))
				if _, alreadyInTransit := t.inTransitCold[ci.ItemIDHash]; alreadyInTransit {
					staleSkipped++
					continue
				}
				ref, _, ok := t.tracker.GetByItem(ci.ItemIDHash)
				if !ok || ref.StateFlags&jobFlagInCold == 0 || ref.EnqueueLSN != ci.EnqueueLSN || coldItemMutLSN(&ci) < ref.mutLSN() {
					// Discard stale cold copy (e.g. concurrent Cancel/Claim/Mutate
					// while PopFIFO ran off-cmu, or pre-Requeue/ReplacePayload copy)
					// without touching the live JobRef's ColdLocHint. Record in
					// poppedByRefillDedup (under coldGateMu) so any concurrently
					// queued coldOpDecLive for this exact copy is skipped instead of
					// double-decrementing BlockTable[BlockID].liveItems.
					if t.poppedByRefillDedup == nil {
						t.poppedByRefillDedup = make(map[poppedDedupKey]int)
					}
					t.poppedByRefillDedup[poppedDedupKey{
						itemIDHash: ci.ItemIDHash,
						enqueueLSN: ci.EnqueueLSN,
						mutLSN:     coldItemMutLSN(&ci),
					}]++
					staleSkipped++
					continue
				}
				validPopped = append(validPopped, ci)
				t.inTransitCold[ci.ItemIDHash] = inTransitColdItem{
					Pointer: ptr,
					Item:    ci,
				}
				// PopFIFO already decremented BlockTable[BlockID].liveItems;
				// clear jobFlagHasColdLoc immediately so a Cancel during
				// queue.pop.after_detach NEVER double-decrements liveItems!
				t.tracker.UpdateItem(ci.ItemIDHash, func(r *JobRef) {
					r.StateFlags &^= jobFlagHasColdLoc
					r.ColdBlockID = 0
					r.ColdBlockEpoch = 0
					r.ColdSlot = 0
					r.ColdBlkType = 0
				})
			}
			t.trackerMu.Unlock()
		}
		t.coldGateMu.Unlock()

		// Yield OFF all locks so concurrent Cancel or SpillAndCheckpoint can
		// interleave cleanly across the in-transit window.
		if len(validPopped) > 0 && popErr == nil {
			sim.BuggifyYield("queue.pop.after_detach")
		}

		n, full, earlier, uninserted := insertBatch(validPopped, true)
		insertedTotal += n
		coldEarlierThanTarget = earlier

		if popErr != nil {
			// Every popped item from this interrupted PopFIFO has been registered
			// in inTransitCold and inserted into HeadWindow (or preserved safely in
			// inTransitCold if arena was full). Surface the error now.
			return popErr
		}

		if full {
			// Re-append uninserted items back to LanePriority (preserving order
			// and keeping them in inTransitCold if cold append fails).
			if len(uninserted) > 0 {
				var stillLive []coldqueue.ColdItem
				t.trackerMu.Lock()
				for _, ci := range uninserted {
					if _, inT := t.inTransitCold[ci.ItemIDHash]; inT {
						stillLive = append(stillLive, ci)
					}
				}
				t.trackerMu.Unlock()
				if len(stillLive) > 0 {
					t.coldGateMu.Lock()
					if hints, err := t.cold.AppendFIFO(t.vshard, ptrHash, coldqueue.LanePriority, parked, stillLive); err == nil {
						minAt := stillLive[0].AtMS
						for _, ci := range stillLive[1:] {
							if ci.AtMS < minAt {
								minAt = ci.AtMS
							}
						}
						st.mu.Lock()
						if ps2 := st.ptrs[ptr]; ps2 != nil && minAt < ps2.hw.coldFloorMS {
							ps2.hw.coldFloorMS = minAt
						}
						st.mu.Unlock()
						var canceledDecs []coldBlockDec
						t.trackerMu.Lock()
						for i, ci := range stillLive {
							delete(t.inTransitCold, ci.ItemIDHash)
							var hint coldqueue.ColdLocHint
							if i < len(hints) {
								hint = hints[i]
							}
							updated := false
							t.tracker.UpdateItem(ci.ItemIDHash, func(r *JobRef) {
								if r.StateFlags&jobFlagInCold == 0 || r.EnqueueLSN != ci.EnqueueLSN || coldItemMutLSN(&ci) < r.mutLSN() {
									return
								}
								updated = true
								r.StateFlags |= jobFlagInColdFIFO
								if hint.Valid {
									r.StateFlags |= jobFlagHasColdLoc
									r.ColdBlockID = hint.BlockID
									r.ColdBlockEpoch = hint.BlockEpoch
									r.ColdSlot = hint.SlotOrPage
									r.ColdBlkType = hint.BlockType
								}
							})
							if !updated && hint.Valid {
								canceledDecs = append(canceledDecs, coldBlockDec{id: hint.BlockID, epoch: hint.BlockEpoch})
							}
						}
						t.trackerMu.Unlock()
						if len(canceledDecs) > 0 {
							st.mu.Lock()
							st.markColdDirtyLocked(ptrHash)
							st.mu.Unlock()
						}
						for _, dec := range canceledDecs {
							t.cold.DecrementBlockLiveItems(dec.id, dec.epoch, 1)
						}
					}
					t.coldGateMu.Unlock()
				}
			}
			return nil
		}

		if n == 0 {
			zeroInsertRounds++
			if zeroInsertRounds >= 64 {
				break
			}
		} else {
			zeroInsertRounds = 0
		}

		coldEmpty := newWM0 == coldqueue.EmptyWatermarkMS && newWM1 == coldqueue.EmptyWatermarkMS
		zeroProgress := stats.ItemsPopped == 0 && stats.ItemsSkipped == 0
		stoppedByByteBudget := insertedTotal > 0 && (refillBytes >= maxRefillBytes || (stats.ItemsPopped > 0 && stats.ItemsPopped < batchSize && !stats.ColdEmpty))
		if (coldEmpty && !coldEarlierThanTarget) || zeroProgress || stoppedByByteBudget || (len(validPopped) == 0 && stats.ItemsSkipped == 0 && staleSkipped == 0 && !coldEarlierThanTarget) {
			break
		}
	}
	return nil
}

// spillFutureUpTo spills far-future / overflow L0 entries with
// max(EnqueueLSN, LastMutLSN) <= persistedLSN into ColdQueueStore.PutFuture.
// Serializes each batch with SpillAndCheckpoint and Cancel* via QueueCommit
// (rank 17) while keeping popped entries in l0.inTransit until PutFuture
// succeeds so nothing is ever invisible or double-counted.
func (t *Table) spillFutureUpTo(persistedLSN uint64) error {
	if t.cold == nil || persistedLSN == 0 {
		return nil
	}
	for {
		t.coldGateMu.Lock()
		t.cmu.Lock()
		batch := t.l0.CollectSpillableFuture(256, persistedLSN)
		if len(batch) == 0 {
			t.cmu.Unlock()
			t.coldGateMu.Unlock()
			return nil
		}
		coldItems := make([]coldqueue.ColdItem, 0, len(batch))
		kept := make([]l0Entry, 0, len(batch))
		for _, ent := range batch {
			idB, ckB, plB, err := t.arena.ReadPackedItemCopy(ent.Entry.ArenaHandle, ent.Entry.EncodedLen)
			if err != nil {
				t.l0.PutBackInTransit(ent)
				continue
			}
			coldItems = append(coldItems, coldqueue.ColdItem{
				ItemIDHash:          ent.Entry.ItemIDHash,
				GroupID:             ent.Entry.GroupID,
				PointerHash:         ent.Pointer.PointerHash(),
				AtMS:                ent.Entry.AtMS,
				EnqueueLSN:          ent.Entry.EnqueueLSN,
				LastMutLSN:          ent.Entry.mutLSN(),
				Flags:               ent.Entry.Flags,
				Attempt:             ent.Entry.Attempt,
				ScavengeCount:       ent.Entry.ScavengeCount,
				ProvisionalExpiries: ent.Entry.ProvisionalExpiries,
				ItemID:              idB,
				ConstraintKeys:      ckB,
				Payload:             plB,
			})
			kept = append(kept, ent)
		}
		if len(coldItems) == 0 {
			t.cmu.Unlock()
			t.coldGateMu.Unlock()
			return nil
		}
		hints, err := t.cold.PutFuture(t.vshard, coldItems)
		if err != nil {
			for _, ent := range kept {
				t.l0.PutBackInTransit(ent)
			}
			t.cmu.Unlock()
			t.coldGateMu.Unlock()
			return err
		}
		var canceledDecs []coldBlockDec
		for i, ent := range kept {
			var hint coldqueue.ColdLocHint
			if i < len(hints) {
				hint = hints[i]
			}
			st := t.stripeOf(ent.Pointer)
			st.mu.Lock()
			t.trackerMu.Lock()
			claimedEnt, stillInTransit := t.l0.TakeInTransit(ent.Entry.ItemIDHash)
			if !stillInTransit {
				t.trackerMu.Unlock()
				st.mu.Unlock()
				if hint.Valid {
					canceledDecs = append(canceledDecs, coldBlockDec{id: hint.BlockID, epoch: hint.BlockEpoch})
				}
				continue
			}
			_, _, stillTracked := t.tracker.GetByItem(claimedEnt.Entry.ItemIDHash)
			canceled := !stillTracked || (t.tombstones.HasAny() && t.tombstones.IsColdItemCanceled(
				claimedEnt.Pointer.Scope.L4,
				claimedEnt.Pointer.PointerHash(),
				claimedEnt.Entry.GroupID,
				claimedEnt.Entry.ItemIDHash,
				claimedEnt.Entry.EnqueueLSN,
			))
			ps := t.getOrCreatePointerLocked(st, claimedEnt.Pointer)
			if ps.l0Count > 0 {
				ps.l0Count--
			}
			t.l0ItemCount.Add(-1)
			if canceled {
				if stillTracked {
					t.tracker.RemoveItem(claimedEnt.Entry.ItemIDHash)
				}
				t.backlogSize.Add(-1)
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(claimedEnt.Entry.ArenaHandle)
				if hint.Valid {
					canceledDecs = append(canceledDecs, coldBlockDec{id: hint.BlockID, epoch: hint.BlockEpoch})
				}
				continue
			}
			ps.coldCount++
			ps.coldWheelCount++
			t.coldItemCount.Add(1)
			mutLSN := claimedEnt.Entry.mutLSN()
			t.tracker.UpdateItem(claimedEnt.Entry.ItemIDHash, func(ref *JobRef) {
				ref.StateFlags = jobFlagInCold
				if mutLSN > ref.LastMutLSN {
					ref.LastMutLSN = mutLSN
				}
				if hint.Valid {
					ref.StateFlags |= jobFlagHasColdLoc
					ref.ColdBlockID = hint.BlockID
					ref.ColdBlockEpoch = hint.BlockEpoch
					ref.ColdSlot = hint.SlotOrPage
					ref.ColdBlkType = hint.BlockType
				}
			})
			t.trackerMu.Unlock()
			st.mu.Unlock()
			_ = t.arena.Free(claimedEnt.Entry.ArenaHandle)
		}
		for _, dec := range canceledDecs {
			t.cold.DecrementBlockLiveItems(dec.id, dec.epoch, 1)
		}
		t.cmu.Unlock()
		t.coldGateMu.Unlock()
	}
}

// SpillAndCheckpoint flushes cold-eligible items (LSN <= persistedCommitLSN),
// calls ColdQueueStore.FlushUpTo, and writes a consistent 0x13 checkpoint
// whenever appliedLSN <= persistedCommitLSN.
func (t *Table) SpillAndCheckpoint(ctx context.Context, persistedCommitLSN uint64) (coldqueue.CheckpointData, bool, error) {
	if t.closed.Load() {
		return coldqueue.CheckpointData{}, false, ErrClosed
	}
	t.reclaimMu.Lock()
	defer t.reclaimMu.Unlock()

	if persistedCommitLSN > 0 {
		t.SetPersistedCommitLSN(persistedCommitLSN)
	}
	return t.spillAndCheckpointUnlocked(ctx, t.persistedCommitLSN.Load(), nil)
}

// spillAndCheckpointUnlocked performs cold spilling, captures a consistent
// in-memory checkpoint cut at applied <= effective persistedCommitLSN, flushes
// ColdQueueStore up to applied under coldGateMu (off QueueCommit), and writes
// the durable 0x13 checkpoint. When maxPersistedFn is non-nil, the effective
// persisted bound is clamped to min(t.persistedCommitLSN, maxPersistedFn()) so
// Shard.FlushAndCheckpoint never checkpoints above ShardDurableLSN or
// committedLSN while still advancing smoothly under continuous load.
// Caller must already hold QueueReclaim (Table.reclaimMu or Shard.reclaimMu).
func (t *Table) spillAndCheckpointUnlocked(ctx context.Context, persistedCommitLSN uint64, maxPersistedFn func() uint64) (coldqueue.CheckpointData, bool, error) {
	if t.closed.Load() {
		return coldqueue.CheckpointData{}, false, ErrClosed
	}
	if persistedCommitLSN > 0 {
		t.SetPersistedCommitLSN(persistedCommitLSN)
	}
	effectivePersisted := func() uint64 {
		p := t.persistedCommitLSN.Load()
		if maxPersistedFn != nil {
			if bound := maxPersistedFn(); bound < p {
				p = bound
			}
		}
		return p
	}

	// 1. Spill eligible hot tail and far-future L0 items strictly <= current
	//    effective persistedCommitLSN. Re-read per pointer so spills never
	//    exceed the durable/persisted bound while remaining fresh under load.
	if t.cold != nil && effectivePersisted() > 0 {
		kHot := t.AdaptiveKHot()
		var activePtrs []PointerKey
		for i := range t.stripes {
			st := &t.stripes[i]
			st.mu.Lock()
			for ptr, ps := range st.ptrs {
				if ps.hw.Len() > kHot {
					activePtrs = append(activePtrs, ptr)
				}
			}
			st.mu.Unlock()
		}
		for _, ptr := range activePtrs {
			if p := effectivePersisted(); p > 0 {
				t.spillPointerUpTo(ptr, kHot, p)
			}
		}
		if p := effectivePersisted(); p > 0 {
			if err := t.spillFutureUpTo(p); err != nil {
				return coldqueue.CheckpointData{}, false, err
			}
		}
	}

	sim.BuggifyYield("queue.checkpoint.before_capture")

	// 2. Capture a consistent in-memory checkpoint cut under coldGateMu + cmu,
	//    draining persisted pendingColdOps BEFORE capturing snap so all ops
	//    <= applied are cleanly reflected in ColdQueueStore, then RELEASE cmu
	//    BEFORE FlushUpTo, payload encoding, and WriteCheckpoint so foreground
	//    commits never stall on cold disk I/O.
	//
	//    If applied > curPersisted (e.g. a concurrent LocalLog/BenchLog Finish
	//    between AdvanceCommit and SetPersistedCommitLSN, or consensus/quorum
	//    mode with autoPersist=false), release BOTH cmu and coldGateMu before
	//    yielding so foreground AdvanceCommit is never stalled!
	const maxPersistWaitYields = 16
	var applied, curPersisted uint64
	for attempt := 0; ; attempt++ {
		t.coldGateMu.Lock()
		if p := effectivePersisted(); p > 0 {
			t.drainPendingColdOpsUpToUnderGateLocked(p)
		}
		t.cmu.Lock()
		applied = t.appliedLSN.Load()
		curPersisted = effectivePersisted()
		if applied <= curPersisted {
			break
		}
		t.cmu.Unlock()
		t.coldGateMu.Unlock()
		if attempt >= maxPersistWaitYields {
			return coldqueue.CheckpointData{}, false, nil
		}
		runtime.Gosched()
	}
	defer t.coldGateMu.Unlock()
	restoreGen := t.restoreGen.Load()

	seenEntries, seenMaxSec := t.seenRing.Snapshot()
	snap := ckptSnapshot{
		NextLeaseToken: t.nextLeaseToken.Load(),
		SeenMaxSec:     seenMaxSec,
		SeenEntries:    seenEntries,
	}
	snap.ScopePriorities, snap.PausedScopes = t.scopeCtrl.Snapshot()

	// Snapshot L0 (including inTransit L0 promotions) BEFORE scanning stripes
	// so any item promoted L0 -> HeadWindow during the scan is deduplicated
	// rather than lost.
	l0Snap := t.l0.SnapshotEntries()

	t.trackerMu.Lock()
	snap.TombEpochSeq = t.tombstones.epochSeq
	snap.GroupTombs = t.tombstones.groups.Snapshot()
	snap.ItemTombs = t.tombstones.items.Snapshot()
	snap.PointerTombs = t.tombstones.pointers.Snapshot()
	snap.BulkRules = append(snap.BulkRules, t.tombstones.rules...)
	rawColdRefs := t.tracker.collectColdRefsLocked()
	var inTransitSnap []inTransitColdItem
	if len(t.inTransitCold) > 0 {
		inTransitSnap = make([]inTransitColdItem, 0, len(t.inTransitCold))
		for _, it := range t.inTransitCold {
			inTransitSnap = append(inTransitSnap, it)
		}
	}
	t.trackerMu.Unlock()

	seenHot := make(map[uint64]struct{})
	ptrIdx := make(map[PointerKey]int)
	type deadColdPtr struct {
		stripeIdx int
		ptrHash   coldqueue.PointerHash
	}
	var deadColdPtrs []deadColdPtr

	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		var liveColdPtrs map[coldqueue.PointerHash]struct{}
		if len(st.coldDirtyPtrs) > 0 {
			liveColdPtrs = make(map[coldqueue.PointerHash]struct{}, len(st.ptrs))
		}
		for ptr, ps := range st.ptrs {
			if liveColdPtrs != nil && ps.coldCount > 0 {
				liveColdPtrs[ptr.PointerHash()] = struct{}{}
			}
			if ps.backlog() == 0 && ps.inProgCount == 0 && !ps.parked && ps.lastUnparkedAtMS == 0 && !ps.sequential {
				continue
			}
			ptrIdx[ptr] = len(snap.Pointers)
			snap.Pointers = append(snap.Pointers, ckptPointerMeta{
				Pointer:          ptr,
				ColdCount:        ps.coldCount,
				ColdFloorMS:      ps.hw.coldFloorMS,
				ColdTailMaxAtMS:  ps.hw.coldTailMaxAtMS,
				Parked:           ps.parked,
				WakeAtMS:         ps.wakeAtMS,
				LastUnparkedAtMS: ps.lastUnparkedAtMS,
				Sequential:       ps.sequential,
			})
			ps.hw.ForEach(func(e hotEntry) bool {
				idB, ckB, plB, err := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
				if err != nil {
					return true
				}
				seenHot[e.ItemIDHash] = struct{}{}
				snap.HeadItems = append(snap.HeadItems, ckptHotItem{
					Pointer:             ptr,
					AtMS:                e.AtMS,
					ItemIDHash:          e.ItemIDHash,
					GroupID:             e.GroupID,
					EnqueueLSN:          e.EnqueueLSN,
					LastMutLSN:          e.mutLSN(),
					Flags:               e.Flags,
					Attempt:             e.Attempt,
					ScavengeCount:       e.ScavengeCount,
					ProvisionalExpiries: e.ProvisionalExpiries,
					ItemID:              idB,
					ConstraintKeys:      ckB,
					Payload:             plB,
				})
				return true
			})
		}
		for ptrHash := range st.coldDirtyPtrs {
			if _, hasLive := liveColdPtrs[ptrHash]; !hasLive {
				deadColdPtrs = append(deadColdPtrs, deadColdPtr{stripeIdx: i, ptrHash: ptrHash})
			}
		}
		st.mu.Unlock()
	}

	// Include any popped in-transit cold items that haven't landed in HeadWindow
	// yet: ColdQueueStore's PopOffsets already advanced past them, so storing
	// them in HeadItems (and adjusting ColdCount / ColdRefs) guarantees zero
	// crash loss across queue.pop.after_detach!
	inTransitIncluded := make(map[uint64]struct{}, len(inTransitSnap))
	for _, it := range inTransitSnap {
		ci := &it.Item
		if _, alreadyHot := seenHot[ci.ItemIDHash]; alreadyHot {
			continue
		}
		inTransitIncluded[ci.ItemIDHash] = struct{}{}
		seenHot[ci.ItemIDHash] = struct{}{}
		snap.HeadItems = append(snap.HeadItems, ckptHotItem{
			Pointer:             it.Pointer,
			AtMS:                ci.AtMS,
			ItemIDHash:          ci.ItemIDHash,
			GroupID:             ci.GroupID,
			EnqueueLSN:          ci.EnqueueLSN,
			LastMutLSN:          coldItemMutLSN(ci),
			Flags:               ci.Flags,
			Attempt:             ci.Attempt,
			ScavengeCount:       ci.ScavengeCount,
			ProvisionalExpiries: ci.ProvisionalExpiries,
			ItemID:              cloneBytes(ci.ItemID),
			ConstraintKeys:      cloneBytes(ci.ConstraintKeys),
			Payload:             cloneBytes(ci.Payload),
		})
		if idx, ok := ptrIdx[it.Pointer]; ok && snap.Pointers[idx].ColdCount > 0 {
			snap.Pointers[idx].ColdCount--
		}
	}

	// Exclude items already materialized in HeadItems from ColdRefs.
	for _, cr := range rawColdRefs {
		if _, inHot := seenHot[cr.Ref.ItemIDHash]; inHot {
			continue
		}
		if _, inT := inTransitIncluded[cr.Ref.ItemIDHash]; inT {
			continue
		}
		snap.ColdRefs = append(snap.ColdRefs, cr)
	}

	for _, ent := range l0Snap {
		if _, alreadyHot := seenHot[ent.Entry.ItemIDHash]; alreadyHot {
			continue
		}
		idB, ckB, plB, err := t.arena.ReadPackedItemCopy(ent.Entry.ArenaHandle, ent.Entry.EncodedLen)
		if err != nil {
			continue
		}
		snap.L0Items = append(snap.L0Items, ckptHotItem{
			Pointer:             ent.Pointer,
			AtMS:                ent.Entry.AtMS,
			ItemIDHash:          ent.Entry.ItemIDHash,
			GroupID:             ent.Entry.GroupID,
			EnqueueLSN:          ent.Entry.EnqueueLSN,
			LastMutLSN:          ent.Entry.mutLSN(),
			Flags:               ent.Entry.Flags,
			Attempt:             ent.Entry.Attempt,
			ScavengeCount:       ent.Entry.ScavengeCount,
			ProvisionalExpiries: ent.Entry.ProvisionalExpiries,
			FarFuture:           ent.farFuture,
			ItemID:              idB,
			ConstraintKeys:      ckB,
			Payload:             plB,
		})
	}

	for _, ip := range t.inProg.Snapshot() {
		idB, ckB, plB, err := t.arena.ReadPackedItemCopy(ip.ArenaHandle, ip.EncodedLen)
		if err != nil {
			continue
		}
		var cid []byte
		if ip.ClientIDLen > 0 {
			cid = append([]byte(nil), ip.ClientID[:ip.ClientIDLen]...)
		}
		ipMutLSN := ip.LastMutLSN
		if ipMutLSN < ip.EnqueueLSN {
			ipMutLSN = ip.EnqueueLSN
		}
		snap.InProgItems = append(snap.InProgItems, ckptInProgItem{
			Pointer:             ip.Pointer,
			AtMS:                ip.AtMS,
			ItemIDHash:          ip.ItemIDHash,
			GroupID:             ip.GroupID,
			EnqueueLSN:          ip.EnqueueLSN,
			LastMutLSN:          ipMutLSN,
			Flags:               ip.Flags,
			Attempt:             ip.Attempt,
			ScavengeCount:       ip.ScavengeCount,
			ProvisionalExpiries: ip.ProvisionalExpiries,
			LeaseToken:          ip.LeaseToken,
			LeaseVersion:        ip.LeaseVersion,
			ClaimedAtMS:         ip.ClaimedAtMS,
			LeaseExpiresAtMS:    ip.LeaseExpiresAtMS,
			OwnerID:             ip.OwnerID,
			ClientID:            cid,
			Provisional:         ip.Provisional,
			ItemID:              idB,
			ConstraintKeys:      ckB,
			Payload:             plB,
		})
	}

	// All mutable DRAM state has been deep-copied into snap: release QueueCommit
	// now so foreground commits proceed immediately during cold flush, encoding,
	// and checkpoint disk sync.
	t.cmu.Unlock()

	sim.BuggifyYield("queue.checkpoint.after_capture")

	// 3. While still holding coldGateMu (preventing any concurrent spill,
	//    refill, promotion, or deferred cold block drop from mutating
	//    ColdQueueStore between snapshot capture and WriteCheckpoint) and OFF
	//    cmu, drop any dead cold FIFO copies for pointers whose coldCount is 0
	//    at the snapshot cut (reclaiming dead staging slabs and unsealed 0x11
	//    slots before FlushUpTo), then durably flush all cold blocks up to
	//    applied (<= curPersisted) BEFORE committing 0x13.
	if t.cold != nil && len(deadColdPtrs) > 0 {
		for _, dp := range deadColdPtrs {
			if _, err := t.cold.DropPointerFIFO(t.vshard, dp.ptrHash, math.MaxUint64); err == nil {
				st := &t.stripes[dp.stripeIdx]
				st.mu.Lock()
				delete(st.coldDirtyPtrs, dp.ptrHash)
				st.mu.Unlock()
			}
		}
	}
	if t.cold != nil && applied > 0 {
		needFlushLocs := false
		for i := range snap.ColdRefs {
			if snap.ColdRefs[i].Ref.StateFlags&jobFlagHasColdLoc == 0 {
				needFlushLocs = true
				break
			}
		}
		if needFlushLocs {
			t.trackerMu.Lock()
			t.ckptFlushLocs = make(map[coldFlushLocKey]coldqueue.ColdLocHint)
			t.trackerMu.Unlock()
		}
		flushErr := t.cold.FlushUpTo(ctx, t.vshard, applied)
		var flushedLocs map[coldFlushLocKey]coldqueue.ColdLocHint
		if needFlushLocs {
			t.trackerMu.Lock()
			flushedLocs = t.ckptFlushLocs
			t.ckptFlushLocs = nil
			t.trackerMu.Unlock()
		}
		if flushErr != nil {
			return coldqueue.CheckpointData{}, false, flushErr
		}
		if len(flushedLocs) > 0 {
			for i := range snap.ColdRefs {
				r := &snap.ColdRefs[i].Ref
				if r.StateFlags&jobFlagHasColdLoc != 0 {
					continue
				}
				k := coldFlushLocKey{
					itemIDHash: r.ItemIDHash,
					enqueueLSN: r.EnqueueLSN,
					mutLSN:     r.mutLSN(),
					isFIFO:     r.StateFlags&jobFlagInColdFIFO != 0,
				}
				if hint, ok := flushedLocs[k]; ok && hint.Valid {
					r.StateFlags |= jobFlagHasColdLoc
					r.ColdBlockID = hint.BlockID
					r.ColdBlockEpoch = hint.BlockEpoch
					r.ColdSlot = hint.SlotOrPage
					r.ColdBlkType = hint.BlockType
				}
			}
		}
	}

	payload := encodeCheckpointPayload(&snap)
	ckpt := coldqueue.CheckpointData{
		CheckpointLSN:      applied,
		PersistedCommitLSN: curPersisted,
		Payload:            payload,
	}
	if t.cold != nil {
		if err := t.cold.WriteCheckpoint(ctx, t.vshard, ckpt); err != nil {
			return coldqueue.CheckpointData{}, false, err
		}
	}

	t.cmu.Lock()
	if !t.closed.Load() && t.restoreGen.Load() == restoreGen && applied > t.checkpointLSN.Load() {
		t.checkpointLSN.Store(applied)
	}
	t.cmu.Unlock()

	// 4. Drain any persisted pendingColdOps queued while FlushUpTo and
	//    WriteCheckpoint ran, now that WriteCheckpoint has published seq so
	//    any freed blocks get RecycleAfterCkptSeq = seq + 1 and never corrupt
	//    the just-written checkpoint.
	t.drainPendingColdOpsUnderGateLocked()
	return ckpt, true, nil
}

// RestoreFromCheckpoint deterministically restores Table DRAM state from a
// 0x13 checkpoint cut (100% pure: no clock, no RNG, no disk I/O).
func (t *Table) RestoreFromCheckpoint(ckpt coldqueue.CheckpointData) error {
	t.reclaimMu.Lock()
	defer t.reclaimMu.Unlock()
	return t.restoreFromCheckpointUnlocked(ckpt)
}

func (t *Table) restoreFromCheckpointUnlocked(ckpt coldqueue.CheckpointData) error {
	// Acquire coldGateMu (rank 17) before cmu (rank 18) so any in-flight
	// off-cmu cold spill/refill completes before DRAM state is wiped.
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	t.cmu.Lock()
	defer t.cmu.Unlock()
	t.restoreGen.Add(1)

	var snap *ckptSnapshot
	if len(ckpt.Payload) > 0 {
		var err error
		snap, err = decodeCheckpointPayload(ckpt.Payload)
		if err != nil {
			return err
		}
	} else {
		snap = &ckptSnapshot{}
	}

	// Pre-validate item bounds and arena capacity BEFORE clearing existing
	// state or advancing ANY LSN watermark!
	var totalArenaNeeded int64
	validateAndCount := func(itemID, ck, pl []byte) error {
		if len(itemID) > MaxItemIDBytes || len(ck) > MaxConstraintKeysBytes || len(pl) > MaxItemPayloadBytes {
			return errBadCheckpoint
		}
		totalArenaNeeded += arenaChunkBytes(packedItemSize(itemID, ck, pl))
		return nil
	}
	for i := range snap.HeadItems {
		it := &snap.HeadItems[i]
		if err := validateAndCount(it.ItemID, it.ConstraintKeys, it.Payload); err != nil {
			return err
		}
	}
	for i := range snap.L0Items {
		it := &snap.L0Items[i]
		if err := validateAndCount(it.ItemID, it.ConstraintKeys, it.Payload); err != nil {
			return err
		}
	}
	for i := range snap.InProgItems {
		ip := &snap.InProgItems[i]
		if err := validateAndCount(ip.ItemID, ip.ConstraintKeys, ip.Payload); err != nil {
			return err
		}
	}
	if t.arena.maxBytes > 0 && totalArenaNeeded > t.arena.maxBytes {
		return ErrArenaFull
	}

	// 1. Clear all existing volatile DRAM state & free off-heap ArenaHandles.
	t.qmu.Lock()
	r := t.overlayHead
	t.overlayHead = nil
	t.overlayTail = nil
	t.qmu.Unlock()
	for r != nil {
		next := r.next
		r.next = nil
		t.releaseOverlayReserved(r)
		t.releaseOverlayRec(r)
		r = next
	}
	t.lastApplyErr.Store(nil)
	t.pendingColdOps = nil
	t.hasPendingColdOps.Store(false)
	t.poppedByRefillDedup = nil

	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for _, ps := range st.ptrs {
			for {
				e, ok := ps.hw.PopMin()
				if !ok {
					break
				}
				_ = t.arena.Free(e.ArenaHandle)
			}
		}
		clear(st.ptrs)
		clear(st.pendingEnqueues)
		clear(st.pendingClaims)
		clear(st.pendingSeqClaim)
		clear(st.coldDirtyPtrs)
		st.mu.Unlock()
	}
	for _, ent := range t.l0.Clear() {
		_ = t.arena.Free(ent.Entry.ArenaHandle)
	}
	for _, ip := range t.inProg.Clear() {
		_ = t.arena.Free(ip.ArenaHandle)
	}
	t.trackerMu.Lock()
	t.tracker.Clear()
	t.tombstones.Clear()
	clear(t.inTransitCold)
	t.trackerMu.Unlock()
	t.telemetry.Clear()
	t.seenRing.Clear()
	t.scopeCtrl.Clear()

	t.backlogSize.Store(0)
	t.hotItemCount.Store(0)
	t.l0ItemCount.Store(0)
	t.coldItemCount.Store(0)
	t.inProgCount.Store(0)
	t.readyPointerCount.Store(0)
	t.checkpointLSN.Store(0)
	t.appliedLSN.Store(0)
	t.committed.Store(0)
	t.lastLSN.Store(0)
	t.persistedCommitLSN.Store(0)

	// 2. Pre-allocate ALL arena handles before installing state or advancing watermarks.
	type allocSlot struct {
		h      ArenaHandle
		encLen uint32
	}
	headHandles := make([]allocSlot, len(snap.HeadItems))
	l0Handles := make([]allocSlot, len(snap.L0Items))
	inProgHandles := make([]allocSlot, len(snap.InProgItems))
	freeAllPreAlloc := func() {
		for _, s := range headHandles {
			if s.h != InvalidArenaHandle {
				_ = t.arena.Free(s.h)
			}
		}
		for _, s := range l0Handles {
			if s.h != InvalidArenaHandle {
				_ = t.arena.Free(s.h)
			}
		}
		for _, s := range inProgHandles {
			if s.h != InvalidArenaHandle {
				_ = t.arena.Free(s.h)
			}
		}
	}
	for i := range snap.HeadItems {
		it := &snap.HeadItems[i]
		h, encLen, err := t.arena.AllocPackedItem(it.ItemID, it.ConstraintKeys, it.Payload)
		if err != nil {
			freeAllPreAlloc()
			if errors.Is(err, errArenaOutOfMemory) {
				return ErrArenaFull
			}
			return err
		}
		headHandles[i] = allocSlot{h: h, encLen: encLen}
	}
	for i := range snap.L0Items {
		it := &snap.L0Items[i]
		h, encLen, err := t.arena.AllocPackedItem(it.ItemID, it.ConstraintKeys, it.Payload)
		if err != nil {
			freeAllPreAlloc()
			if errors.Is(err, errArenaOutOfMemory) {
				return ErrArenaFull
			}
			return err
		}
		l0Handles[i] = allocSlot{h: h, encLen: encLen}
	}
	for i := range snap.InProgItems {
		ip := &snap.InProgItems[i]
		h, encLen, err := t.arena.AllocPackedItem(ip.ItemID, ip.ConstraintKeys, ip.Payload)
		if err != nil {
			freeAllPreAlloc()
			if errors.Is(err, errArenaOutOfMemory) {
				return ErrArenaFull
			}
			return err
		}
		inProgHandles[i] = allocSlot{h: h, encLen: encLen}
	}

	// 3. Pre-ensure tracker capacity and restore tombstones & ColdRefs.
	t.trackerMu.Lock()
	if err := t.tracker.EnsureCapacity(len(snap.ColdRefs) + len(snap.HeadItems) + len(snap.L0Items) + len(snap.InProgItems)); err != nil {
		t.trackerMu.Unlock()
		freeAllPreAlloc()
		return err
	}
	for _, gt := range snap.GroupTombs {
		if _, err := t.tombstones.groups.Put(gt.GroupID, gt.CancelLSN, gt.Epoch); err != nil {
			t.trackerMu.Unlock()
			freeAllPreAlloc()
			return err
		}
	}
	for _, it := range snap.ItemTombs {
		if _, err := t.tombstones.items.Put(it.Key, it.CancelLSN, it.Epoch); err != nil {
			t.trackerMu.Unlock()
			freeAllPreAlloc()
			return err
		}
	}
	for _, pt := range snap.PointerTombs {
		if _, err := t.tombstones.pointers.Put(pt.Key, pt.CancelLSN, pt.Epoch); err != nil {
			t.trackerMu.Unlock()
			freeAllPreAlloc()
			return err
		}
	}
	t.tombstones.rules = append(t.tombstones.rules[:0], snap.BulkRules...)
	t.tombstones.epochSeq = snap.TombEpochSeq
	t.tombstones.recomputeCount()

	// Restore tracked cold JobRefs and tally per-pointer Cold Wheel counts.
	coldWheelByPtr := make(map[coldqueue.PointerHash]int64)
	for _, cr := range snap.ColdRefs {
		if err := t.tracker.Upsert(cr.GroupID, cr.Ref); err != nil {
			t.trackerMu.Unlock()
			freeAllPreAlloc()
			return err
		}
		if isColdWheelRef(cr.Ref) {
			coldWheelByPtr[cr.Ref.PointerHash]++
		}
	}
	t.trackerMu.Unlock()

	// 4. Restore pointer metadata.
	for _, pm := range snap.Pointers {
		st := t.stripeOf(pm.Pointer)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, pm.Pointer)
		ps.coldCount = pm.ColdCount
		ps.coldWheelCount = min(pm.ColdCount, coldWheelByPtr[pm.Pointer.PointerHash()])
		ps.hw.coldFloorMS = pm.ColdFloorMS
		ps.hw.coldTailMaxAtMS = pm.ColdTailMaxAtMS
		ps.parked = pm.Parked
		ps.wakeAtMS = pm.WakeAtMS
		ps.lastUnparkedAtMS = pm.LastUnparkedAtMS
		ps.sequential = pm.Sequential
		if pm.Parked {
			t.l0.SetParked(pm.Pointer, pm.WakeAtMS)
		}
		if pm.ColdCount > 0 {
			st.markColdDirtyLocked(pm.Pointer.PointerHash())
			t.coldItemCount.Add(pm.ColdCount)
			t.backlogSize.Add(pm.ColdCount)
			t.trackerMu.Lock()
			t.tracker.RegisterPointer(pm.Pointer)
			t.trackerMu.Unlock()
		}
		st.mu.Unlock()
	}

	// 5. Restore hot HeadWindow items.
	for i, it := range snap.HeadItems {
		h, encLen := headHandles[i].h, headHandles[i].encLen
		headHandles[i].h = InvalidArenaHandle
		mutLSN := it.LastMutLSN
		if mutLSN < it.EnqueueLSN {
			mutLSN = it.EnqueueLSN
		}
		st := t.stripeOf(it.Pointer)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, it.Pointer)
		if ps.hw.Insert(hotEntry{
			AtMS:                it.AtMS,
			ItemIDHash:          it.ItemIDHash,
			GroupID:             it.GroupID,
			EnqueueLSN:          it.EnqueueLSN,
			LastMutLSN:          mutLSN,
			Flags:               it.Flags,
			Attempt:             it.Attempt,
			ScavengeCount:       it.ScavengeCount,
			ProvisionalExpiries: it.ProvisionalExpiries,
			ArenaHandle:         h,
			EncodedLen:          encLen,
		}) {
			t.hotItemCount.Add(1)
			t.backlogSize.Add(1)
			t.trackerMu.Lock()
			t.tracker.RegisterPointer(it.Pointer)
			_ = t.tracker.Upsert(it.GroupID, JobRef{
				ItemIDHash:  it.ItemIDHash,
				PointerHash: it.Pointer.PointerHash(),
				AtMS:        it.AtMS,
				EnqueueLSN:  it.EnqueueLSN,
				LastMutLSN:  mutLSN,
				StateFlags:  jobFlagInHot,
			})
			t.trackerMu.Unlock()
		} else {
			_ = t.arena.Free(h)
		}
		st.mu.Unlock()
	}

	// 6. Restore L0 wheel items.
	for i, it := range snap.L0Items {
		h, encLen := l0Handles[i].h, l0Handles[i].encLen
		l0Handles[i].h = InvalidArenaHandle
		mutLSN := it.LastMutLSN
		if mutLSN < it.EnqueueLSN {
			mutLSN = it.EnqueueLSN
		}
		st := t.stripeOf(it.Pointer)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, it.Pointer)
		added, _ := t.l0.Add(it.Pointer, hotEntry{
			AtMS:                it.AtMS,
			ItemIDHash:          it.ItemIDHash,
			GroupID:             it.GroupID,
			EnqueueLSN:          it.EnqueueLSN,
			LastMutLSN:          mutLSN,
			Flags:               it.Flags,
			Attempt:             it.Attempt,
			ScavengeCount:       it.ScavengeCount,
			ProvisionalExpiries: it.ProvisionalExpiries,
			ArenaHandle:         h,
			EncodedLen:          encLen,
		}, it.FarFuture)
		if added {
			ps.l0Count++
			t.l0ItemCount.Add(1)
			t.backlogSize.Add(1)
			t.trackerMu.Lock()
			t.tracker.RegisterPointer(it.Pointer)
			_ = t.tracker.Upsert(it.GroupID, JobRef{
				ItemIDHash:  it.ItemIDHash,
				PointerHash: it.Pointer.PointerHash(),
				AtMS:        it.AtMS,
				EnqueueLSN:  it.EnqueueLSN,
				LastMutLSN:  mutLSN,
				StateFlags:  jobFlagInL0,
			})
			t.trackerMu.Unlock()
		} else {
			_ = t.arena.Free(h)
		}
		st.mu.Unlock()
	}

	// 7. Restore active InProg leases.
	for i, ip := range snap.InProgItems {
		h, encLen := inProgHandles[i].h, inProgHandles[i].encLen
		inProgHandles[i].h = InvalidArenaHandle
		mutLSN := ip.LastMutLSN
		if mutLSN < ip.EnqueueLSN {
			mutLSN = ip.EnqueueLSN
		}
		st := t.stripeOf(ip.Pointer)
		st.mu.Lock()
		ps := t.getOrCreatePointerLocked(st, ip.Pointer)
		ps.inProgCount++
		if ip.Provisional {
			ps.addProvisionalLocked(ip.LeaseExpiresAtMS)
		}
		t.inProgCount.Add(1)
		restoredIP := &InProgEntry{
			Pointer:             ip.Pointer,
			ItemIDHash:          ip.ItemIDHash,
			GroupID:             ip.GroupID,
			AtMS:                ip.AtMS,
			EnqueueLSN:          ip.EnqueueLSN,
			LastMutLSN:          mutLSN,
			Flags:               ip.Flags,
			Attempt:             ip.Attempt,
			ScavengeCount:       ip.ScavengeCount,
			ProvisionalExpiries: ip.ProvisionalExpiries,
			ArenaHandle:         h,
			EncodedLen:          encLen,
			LeaseToken:          ip.LeaseToken,
			LeaseVersion:        ip.LeaseVersion,
			ClaimedAtMS:         ip.ClaimedAtMS,
			LeaseExpiresAtMS:    ip.LeaseExpiresAtMS,
			OwnerID:             ip.OwnerID,
			Provisional:         ip.Provisional,
		}
		restoredIP.ClientIDLen = setFixedClientID(&restoredIP.ClientID, ip.ClientID)
		t.inProg.Put(restoredIP)
		if restoredIP.ClientIDLen > 0 {
			t.telemetry.AdjustClientActiveKey(restoredIP.clientKey(), 1)
		}
		t.trackerMu.Lock()
		t.tracker.RegisterPointer(ip.Pointer)
		_ = t.tracker.Upsert(ip.GroupID, JobRef{
			ItemIDHash:  ip.ItemIDHash,
			PointerHash: ip.Pointer.PointerHash(),
			AtMS:        ip.AtMS,
			EnqueueLSN:  ip.EnqueueLSN,
			LastMutLSN:  mutLSN,
			StateFlags:  jobFlagInProg,
		})
		t.trackerMu.Unlock()
		st.mu.Unlock()
	}

	// 8. Only after all items, tombstones, and leases are cleanly restored,
	//    restore seenRing, scopeControl, LSN watermarks, and lease counter.
	t.seenRing.Restore(snap.SeenEntries, snap.SeenMaxSec)
	t.scopeCtrl.Restore(snap.ScopePriorities, snap.PausedScopes)
	t.checkpointLSN.Store(ckpt.CheckpointLSN)
	t.appliedLSN.Store(ckpt.CheckpointLSN)
	t.committed.Store(ckpt.CheckpointLSN)
	t.lastLSN.Store(ckpt.CheckpointLSN)
	t.persistedCommitLSN.Store(max(ckpt.PersistedCommitLSN, ckpt.CheckpointLSN))
	t.nextLeaseToken.Store(snap.NextLeaseToken)

	// 9. Recompute readiness & sketches for all restored pointers.
	var events []ReadyEvent
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for _, ps := range st.ptrs {
			if d := ps.backlog(); d > 0 {
				t.telemetry.UpdateBucketDepth(ps.ptr.Scope.L4, 0, d)
			}
			t.updatePointerReadinessLocked(ps, &events)
		}
		st.mu.Unlock()
	}
	t.emitEvents(events)
	return nil
}
