package queue

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/internal/lockrank"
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
	ReadItemAt(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, itemIDHash ItemKey, enqueueLSN uint64,
		mutLSN uint64, atMS int64, hint coldqueue.ColdLocHint) (coldqueue.ColdItem, bool, error)
	PeekFIFO(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID,
		fromMS, untilMS int64, maxItems int, isCanceled func(item coldqueue.ColdItem) bool) ([]coldqueue.ColdItem, error)
	EstimatePositionFIFO(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash,
		itemIDHash ItemKey, enqueueLSN uint64, hint coldqueue.ColdLocHint,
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
	ptr                     PointerKey
	hw                      headWindow
	l0Count                 int64
	coldCount               int64
	coldWheelCount          int64 // subset of coldCount residing in 0x12 Cold Wheel (not Cold FIFO)
	inProgCount             int64
	provisionalCount        int64 // subset of inProgCount with Provisional == true
	provisionalLeaseUntilMS int64 // max LeaseExpiresAtMS across active provisional leases on ptr
	normPoppedMaxAtMS       int64 // highest AtMS popped from monotonic LaneNormal since last empty
	parked                  bool
	wakeAtMS                int64
	lastUnparkedAtMS        int64
	sequential              bool

	isReady               bool
	lastReadyMinAt        int64
	lastReadyAwaiting     bool
	lastReadyLeaseUntilMS int64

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
	if expiresAtMS > ps.provisionalLeaseUntilMS {
		ps.provisionalLeaseUntilMS = expiresAtMS
	}
}

func (ps *pointerState) decProvisionalLocked() {
	if ps.provisionalCount > 0 {
		ps.provisionalCount--
	}
	if ps.provisionalCount == 0 {
		ps.provisionalLeaseUntilMS = 0
	}
}

// releaseInProgLocked removes one lease of e from the pointer's in-progress
// and provisional counts.  the caller locks the pointer's stripe.
func (ps *pointerState) releaseInProgLocked(e *InProgEntry) {
	if ps.inProgCount > 0 {
		ps.inProgCount--
	}
	if e.Provisional {
		ps.decProvisionalLocked()
	}
}

// releaseInProgCountsLocked removes one lease of e from the table's in-progress
// gauge and from its client's active count.  the caller locks cmu.
func (t *Table) releaseInProgCountsLocked(e *InProgEntry) {
	t.inProgCount.Add(-1)
	if e.ClientIDLen > 0 {
		t.bufferTelemetryLocked([16]byte{}, 0, 0, e.clientKey(), -1)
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
	pendingEnqueues map[ItemKey]pendingEnqueue         // ItemIDHash -> staged LSN + GroupID
	pendingClaims   map[ItemKey]uint64                 // ItemIDHash -> staged LSN
	pendingSeqClaim map[PointerKey]uint64              // sequential pointer -> staged LSN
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
	itemIDHash ItemKey
	enqueueLSN uint64
	mutLSN     uint64
}

type pendingColdOp struct {
	lsn        uint64
	kind       pendingColdOpKind
	itemIDHash ItemKey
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

	arena     *Arena
	l0        *l0Wheel
	inProg    *inProgStore
	seenRing  *seenRing
	scopeCtrl *scopeControl
	telemetry *telemetryTracker

	trackerMu     lockrank.Mutex[lockrank.QueueTracker]
	tracker       *groupJobTracker
	tombstones    *tombstoneStore
	inTransitCold map[ItemKey]inTransitColdItem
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
		inTransitCold:    make(map[ItemKey]inTransitColdItem),
	}
	for i := range t.stripes {
		t.stripes[i].ptrs = make(map[PointerKey]*pointerState)
		t.stripes[i].pendingEnqueues = make(map[ItemKey]pendingEnqueue)
		t.stripes[i].pendingClaims = make(map[ItemKey]uint64)
		t.stripes[i].pendingSeqClaim = make(map[PointerKey]uint64)
	}
	if obs, ok := o.Cold.(coldqueue.ColdLocObserver); ok {
		obs.SetLocUpdateHandler(o.VShard, t.applyColdLocUpdates)
	}
	return t, nil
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
// unboundedly in DRAM. Caller locks st.mu.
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
			ps.lastReadyLeaseUntilMS = 0
			t.readyPointerCount.Add(-1)
		}
		return
	}
	if ps.canBeReady() {
		if minAt, hasMin := ps.minHotOrColdAtMS(); hasMin {
			awaiting := ps.provisionalCount > 0
			leaseUntil := ps.provisionalLeaseUntilMS
			if !ps.isReady {
				ps.isReady = true
				ps.lastReadyMinAt = minAt
				ps.lastReadyAwaiting = awaiting
				ps.lastReadyLeaseUntilMS = leaseUntil
				t.readyPointerCount.Add(1)
				if t.observer != nil {
					*events = append(*events, ReadyEvent{
						Kind:                    ReadyEventReady,
						Pointer:                 ps.ptr,
						MinAtMS:                 minAt,
						Count:                   ps.backlog(),
						Priority:                t.scopeCtrl.ResolvePriority(ps.ptr),
						ProvisionalCount:        ps.provisionalCount,
						AwaitingConfirm:         awaiting,
						ProvisionalLeaseUntilMS: leaseUntil,
					})
				}
			} else if minAt != ps.lastReadyMinAt || awaiting != ps.lastReadyAwaiting || leaseUntil != ps.lastReadyLeaseUntilMS {
				ps.lastReadyMinAt = minAt
				ps.lastReadyAwaiting = awaiting
				ps.lastReadyLeaseUntilMS = leaseUntil
				if t.observer != nil {
					*events = append(*events, ReadyEvent{
						Kind:                    ReadyEventReady,
						Pointer:                 ps.ptr,
						MinAtMS:                 minAt,
						Count:                   ps.backlog(),
						Priority:                t.scopeCtrl.ResolvePriority(ps.ptr),
						ProvisionalCount:        ps.provisionalCount,
						AwaitingConfirm:         awaiting,
						ProvisionalLeaseUntilMS: leaseUntil,
					})
				}
			}
			return
		}
	}
	if ps.isReady {
		ps.isReady = false
		ps.lastReadyAwaiting = false
		ps.lastReadyLeaseUntilMS = 0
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
