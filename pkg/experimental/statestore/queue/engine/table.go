package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// DefaultOverlayBytes caps uncommitted in-flight WAL overlay memory per
	// shard (64 MiB) before primary writes shed with ErrOverlayFull. Cluster
	// nodes dynamically rebalance this from NodeStagingBudgetBytes.
	// Higher: absorbs deeper enqueue/claim bursts during replication lag, at the
	// cost of larger per-shard Go heap footprint and longer failover replay.
	// Lower: tighter heap ceiling and earlier backpressure, at the cost of
	// frequent ErrOverlayFull retries under bursty workloads.
	DefaultOverlayBytes int64 = 64 << 20
	// DefaultDefragAgeRewriteLSNWindow is the LSN age threshold (100k LSNs)
	// beyond which MaintainCold rewrites even 100%-live old sealed cold blocks
	// (e.g., long-lived L3 wheel segments) with ScrubBarrierLSN so they cannot
	// pin MinLiveSegmentLSN and block tombstone GC indefinitely.
	// Higher: lower defrag write-amp on long-lived delayed jobs, at the cost of
	// retaining cancel/ack tombstones longer in DRAM and ColdIndex.
	// Lower: faster tombstone GC, at the cost of extra cold block rewrites.
	DefaultDefragAgeRewriteLSNWindow uint64 = 100_000
	// DefaultShallowColdMaxBytes sets the per-pointer byte threshold (32 KiB)
	// below which cold FIFO backlogs live inline in ColdIndex ('q') instead of
	// allocating ODirect FIFO blocks; pointers crossing this threshold promote
	// to ODirectFIFOWheelStore. Avoids 64 KiB slab/block overhead for millions
	// of shallow key-queue buckets.
	// Higher: keeps more medium backlogs in Pebble without ODirect slab churn,
	// at the cost of higher Pebble write-amp and LSM size.
	// Lower: offloads backlogs to ODirect sooner (lower Pebble write-amp), at
	// the cost of more ODirect shared-slab fragmentation for tiny pointers.
	DefaultShallowColdMaxBytes int64 = 32 << 10
	// DefaultColdRunEvictBatchSize bounds how many idle cold-only tracked runs
	// or pending finalizes are evicted/spilled into ColdIndex per maintenance
	// pass (256), keeping each maintenance transaction latency-bounded.
	// Higher: reclaims tracked-run DRAM faster during huge backlog spikes, at
	// the cost of longer per-pass lock holds and larger Pebble commit batches.
	// Lower: smoother foreground tail latency, at the cost of slower DRAM
	// reclamation when millions of cold runs accumulate.
	DefaultColdRunEvictBatchSize = 256
	// DefaultReadyHubMaxEntries caps total ready+deferred pointer entries held
	// in a bounded ReadyHub (500k; cluster nodes divide this across mounted
	// queue shards). Raised from 100k to retain high-cardinality multi-tenant
	// L4/L5 working sets in DRAM before spilling to overflow probes.
	// Higher: fewer overflow probes under extreme pointer fan-out, at the cost
	// of larger ReadyHub Go heap (~hundreds of bytes per entry) and slower resync.
	// Lower: smaller Go heap footprint, at the cost of earlier overflow probing
	// and rotation overhead.
	DefaultReadyHubMaxEntries = 500_000
	// DefaultReadyHubMaxEntriesPerScope caps ready+deferred pointer entries per
	// L4 scope in a bounded ReadyHub (2,500 = 0.5% of DefaultReadyHubMaxEntries).
	// Prevents a single noisy L4 function with thousands of key-queue buckets
	// from filling the hub while preserving healthy per-shard shares under
	// rebalancePerShardMemoryCaps (156/shard at 16 shards/node, 39/shard at 64
	// shards/node). Note: this only bounds a single L4 function; multi-tenant
	// systems MUST ALSO configure ReadyHubOptions.MaxEntriesPerL1 so one L1
	// tenant with tens of thousands of distinct L4 functions cannot exhaust the
	// global MaxEntries budget and crowd out smaller tenants.
	// Higher: allows one wide L4 scope to keep more ready buckets resident, at
	// the cost of crowding out smaller functions when near the global cap.
	// Lower: stronger per-function isolation, at the cost of more overflow probes
	// for legitimate high-bucket-count functions.
	DefaultReadyHubMaxEntriesPerScope = 2_500
	// DefaultReadyHubMaxEntriesPerL1 is the recommended per-L1 (account/tenant)
	// ready+deferred pointer cap for multi-tenant bounded ReadyHub deployments
	// (10,000 = 2% of DefaultReadyHubMaxEntries; cluster nodes divide this
	// proportionally across mounted queue shards via rebalancePerShardMemoryCaps).
	//
	// OPERATIONAL REQUIREMENT (MULTI-TENANT SYSTEMS):
	// ReadyHubOptions.MaxEntriesPerL1 defaults to 0 (unbounded) for standalone
	// and single-tenant compatibility, which leaves global MaxEntries vulnerable
	// to a single tenant fanning out across thousands of distinct L4 functions
	// (each individually below MaxEntriesPerScope) and evicting smaller tenants'
	// entries into overflow probes. Multi-tenant production systems SHOULD always
	// set MaxEntriesPerL1 (e.g., DefaultReadyHubMaxEntriesPerL1 divided by local
	// shard count, or tuned via SetL1Limit) alongside MaxEntries and
	// MaxEntriesPerScope.
	// Higher: allows a single large tenant with thousands of active functions to
	// stay fully resident in DRAM without overflow probing, at the cost of
	// reducing resident headroom for other tenants during global cap pressure.
	// Lower: stronger cross-tenant DRAM isolation and faster discovery for small
	// tenants during whale bursts, at the cost of earlier overflow probing for
	// legitimate high-function-count enterprise tenants.
	DefaultReadyHubMaxEntriesPerL1 = 10_000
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
	ReadItemAt(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, itemIDHash queue.ItemKey, enqueueLSN uint64,
		mutLSN uint64, atMS int64, hint coldqueue.ColdLocHint) (coldqueue.ColdItem, bool, error)
	PeekFIFO(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID,
		fromMS, untilMS int64, maxItems int, isCanceled func(item coldqueue.ColdItem) bool) ([]coldqueue.ColdItem, error)
	EstimatePositionFIFO(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash,
		itemIDHash queue.ItemKey, enqueueLSN uint64, hint coldqueue.ColdLocHint,
		isCanceled func(item coldqueue.ColdItem) bool) (ahead int64, exact bool, found bool, err error)
}

type coldWheelInspectionStore interface {
	PeekWheel(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash,
		fromMS, untilMS int64, maxItems int, isCanceled func(item coldqueue.ColdItem) bool) ([]coldqueue.ColdItem, error)
}

type coldBatchReadStore interface {
	ReadItemsBatch(ctx context.Context, vshard coldqueue.VShardID, reqs []coldqueue.ReadItemReq) ([]coldqueue.ReadItemResult, error)
}

// TableOptions configures a standalone per-shard queue Table.
type TableOptions struct {
	VShard coldqueue.VShardID
	Log    Log
	Clock  sys.Clock
	Logger *slog.Logger
	// Cold is an optional pluggable ColdQueueStore for >K_hot backlogs and >60s
	// future jobs. When nil, the Table runs purely in off-heap DRAM.
	Cold coldqueue.ColdQueueStore
	// ColdIndex is an optional durable secondary index for cold-spilled items
	// (e.g. PebbleColdIndex). When Cold != nil and ColdIndex == nil, NewTable
	// defaults to an owned MemColdIndex.
	ColdIndex ColdIndex
	// Observer receives synchronous DRAM Ready/Empty/Parked pointer transitions.
	Observer queue.ReadyObserver

	OverlayBytes    int64
	MaxHotDRAMBytes int64
	ArenaMaxBytes   int64
	// FinalizePoolMaxBytes caps the dedicated 64-byte off-heap slab pool used
	// for live payload-free finalize jobs F (completely independent of
	// ArenaMaxBytes). Zero defaults to DefaultFinalizePoolMaxBytes (16 MiB =
	// 262,144 concurrent live F jobs); negative disables the cap (unlimited).
	FinalizePoolMaxBytes int64
	MaxKHot              int
	MinKHot              int
	// AllowZeroMinKHot opts into allowing MinKHot == 0 so ready pointers can
	// spill their entire HeadWindow to cold storage under DRAM pressure instead
	// of clamping MinKHot == 0 to DefaultMinKHot.
	AllowZeroMinKHot          bool
	L0SlotMaxBytes            int64
	MaxParkTTLMS              int64
	DefaultProvisionalTTLMS   int64
	DefaultLeaseTTLMS         int64
	DefragAgeRewriteLSNWindow uint64
	LeaseTokenPrefix          uint64
	InitTerm                  uint64
	PoisonOnFree              bool
	// DisableColdPointerEviction disables automatic eviction of Cold-Wheel-only
	// pointerState / ptrReg entries into ColdIndex ('h'/'p'). Defaults to false
	// (enabled whenever ColdIndex != nil).
	DisableColdPointerEviction bool
	// ShallowColdMaxBytes sets the per-pointer byte threshold for storing
	// shallow cold FIFO backlogs in ColdIndex ('q') before promoting/bypassing
	// to ODirectFIFOWheelStore. Defaults to DefaultShallowColdMaxBytes (32 KiB).
	ShallowColdMaxBytes int64
	// DisableShallowColdFIFO disables storing shallow cold FIFO backlogs in
	// ColdIndex ('q'), routing all cold FIFO spills straight to ColdQueueStore.
	DisableShallowColdFIFO bool
	// DisableColdRunEviction disables automatic eviction of cold-only tracked
	// runs and pending finalizes into ColdIndex ('t'/'l'/'u'/'v'/'w'/'f'/'k').
	// Defaults to false (enabled whenever ColdIndex != nil).
	DisableColdRunEviction bool
	// ColdRunEvictBatchSize bounds the number of tracked runs or pending
	// finalizes moved per maintenance eviction/spill batch. Zero defaults to
	// DefaultColdRunEvictBatchSize (256).
	ColdRunEvictBatchSize int
	// AsyncColdSpill controls whether opportunistic Enqueue / CommitLease cold
	// spills (> K_hot) run on a per-Table background worker or synchronously
	// inline via maybeSpillPointer. Defaults to AsyncColdSpillAuto (enabled on
	// real clocks; synchronous under deterministic *sim.SimClock so SimFS.Crash
	// simulations stay deterministic and never race leaked spill goroutines).
	AsyncColdSpill AsyncColdSpillMode
}

type pointerState struct {
	ptr                     queue.PointerKey
	hw                      headWindow
	l0Count                 int64
	coldCount               int64
	coldWheelCount          int64 // subset of coldCount residing in Cold Timing Wheel (not Cold FIFO)
	coldWheelMinAtMS        int64 // lower bound on AtMS for items in Cold Timing Wheel (EmptyWatermarkMS when empty)
	coldStorageTier         ColdStorageTier
	shallowFIFOBytes        int64  // exact encoded 'q' bytes for live shallow cold FIFO items
	shallowTombSafeLSN      uint64 // minimum tombstone LSN still potentially needed by 'q' copies (0 when no shallow items)
	inTransitCount          int64  // items popped from Cold FIFO awaiting insertion into HeadWindow
	inProgCount             int64
	provisionalCount        int64 // active primary-local volatile reservations in ps.hw (tracked in t.prov)
	provisionalLeaseUntilMS int64 // max LeaseExpiresAtMS across active provisional leases on ptr
	// provLimit is the primary-local AIMD provisional concurrency window (in
	// items, effective value clamped to [1, DefaultMaxProvisionalWindow]). Starts
	// at 1 (strict single-probe after cold start, failover, unclaim, park, or
	// provisional expiry) and grows on clean ConfirmLease applies so healthy hot
	// buckets can pipeline multiple provisional batches across executors without
	// stalling on ConfirmLeaseBatch RTT.
	provLimit         int64
	normPoppedMaxAtMS int64 // highest AtMS popped from monotonic LaneNormal since last empty
	parked            bool
	wakeAtMS          int64
	lastUnparkedAtMS  int64
	sequential        bool
	// cancelClearedSeq marks an unhydrated delta whose pre-existing evicted
	// cold items were logically emptied (via CancelPointer or BulkCancel/cancel
	// tombstones) before post-cancel enqueues arrived, so hydration and cold
	// readers never resurrect meta.Sequential from the stale evicted 'p' record.
	cancelClearedSeq bool
	// coldMetaLoaded is true when this pointerState owns its cold metadata (or
	// has none). It is false for a lightweight delta pointerState created by
	// foreground Enqueue/Claim while evicted cold pointers exist in ColdIndex.
	coldMetaLoaded bool
	// stateRev increments on every mutation to ps under st.mu so staged
	// eviction can detect concurrent foreground changes before publishing.
	stateRev uint64
	// evictPinCount prevents concurrent cold-pointer eviction or pruning while
	// ClaimBatch / refillPointerFromCold actively uses ps across unlocked I/O.
	evictPinCount int32

	isReady               bool
	lastReadyMinAt        int64
	lastReadyAwaiting     bool
	lastReadyLeaseUntilMS int64
	readyEventSeq         uint64

	// Intrusive per-stripe access-recency LRU links (strictly guarded by st.mu).
	// lruHead is most-recently active; lruTail is least-recently active.
	lruPrev       *pointerState
	lruNext       *pointerState
	lruLinked     bool
	lastAccessSeq uint64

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

// DefaultMaxProvisionalWindow caps the per-pointer AIMD provisional concurrency
// window (256 items = 8 x 32-item claim batches). A fresh, cold, post-failover,
// or recently parked/unclaimed bucket starts at provLimit = 1 so only one
// executor probes it against CapacityManager / external constraints before
// parking on rejection. Each clean ConfirmLease grows provLimit by 1 up to
// DefaultMaxProvisionalWindow, allowing healthy hot buckets to pipeline up to
// 8 concurrent provisional batches across executors instead of stalling on a
// ConfirmLeaseBatch RTT. Any OpUnclaim, OpRequeue of a provisional lease,
// OpParkBucket, or provisional scavenge expiry snaps provLimit back to 1 to
// prevent constraint-check thundering herds.
// Higher: more concurrent provisional batches pipelined on a single hot L5
// bucket, at the cost of a wider blast radius if it suddenly hits a limit.
// Lower (1 = strict single-probe): eliminates concurrent probes on sudden
// throttling, at the cost of capping a single L5 bucket to
// batchSize / (claimRTT + confirmRTT).
const DefaultMaxProvisionalWindow int64 = 256

func (ps *pointerState) effectiveProvLimitLocked() int64 {
	if ps.sequential || ps.provLimit <= 1 {
		return 1
	}
	return ps.provLimit
}

func (ps *pointerState) awaitingConfirmLocked() bool {
	return ps.provisionalCount >= ps.effectiveProvLimitLocked()
}

func (ps *pointerState) onProvisionalConfirmedLocked() {
	if ps.sequential {
		ps.provLimit = 1
		return
	}
	if ps.provLimit < 1 {
		ps.provLimit = 1
	}
	if ps.provLimit < DefaultMaxProvisionalWindow {
		ps.provLimit++
	}
}

func (ps *pointerState) resetProvisionalWindowLocked() {
	ps.provLimit = 1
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

// releaseInProgLocked removes one confirmed lease of e from the pointer's
// in-progress count. The caller locks the pointer's stripe.
func (ps *pointerState) releaseInProgLocked(_ *InProgEntry) {
	if ps.inProgCount > 0 {
		ps.inProgCount--
	}
}

// releaseInProgCountsLocked removes one lease of e from the table's in-progress
// gauge and from its client's active count.  the caller locks cmu.
func (t *Table) releaseInProgCountsLocked(e *InProgEntry) {
	t.inProgCount.Add(-1)
	if e.Flags&queue.ItemFlagFinalize != 0 {
		t.inProgFinCount.Add(-1)
	}
	if e.ClientIDLen > 0 {
		t.bufferTelemetryLocked([16]byte{}, 0, 0, e.clientKey(), -1)
	}
}

func newPointerState(ptr queue.PointerKey) *pointerState {
	return &pointerState{
		ptr:               ptr,
		hw:                newHeadWindow(),
		coldWheelMinAtMS:  coldqueue.EmptyWatermarkMS,
		normPoppedMaxAtMS: emptyColdTailMaxMS,
		coldMetaLoaded:    true,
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

func (ps *pointerState) coldFIFOCount() int64 {
	if ps.coldCount <= ps.coldWheelCount {
		return 0
	}
	return ps.coldCount - ps.coldWheelCount
}

// setColdStorageTierLocked transitions ps.coldStorageTier while keeping
// t.shallowColdPtrCount exact. Caller locks st.mu.
func (ps *pointerState) setColdStorageTierLocked(t *Table, next ColdStorageTier) {
	if ps.coldStorageTier == next {
		return
	}
	if ps.coldStorageTier == ColdStorageTierPebble {
		t.shallowColdPtrCount.Add(-1)
	}
	if next == ColdStorageTierPebble {
		t.shallowColdPtrCount.Add(1)
		t.hasEverUsedShallowCold.Store(true)
	}
	ps.coldStorageTier = next
}

// noteShallowWriteLocked lowers ps.shallowTombSafeLSN to cover newly written
// 'q' copies so tombstone GC never drops a tombstone still required by 'q'.
// Caller locks st.mu.
func (ps *pointerState) noteShallowWriteLocked(minMutLSN uint64) {
	if minMutLSN == 0 {
		minMutLSN = 1
	}
	if ps.shallowTombSafeLSN == 0 || minMutLSN < ps.shallowTombSafeLSN {
		ps.shallowTombSafeLSN = minMutLSN
	}
}

func (ps *pointerState) backlog() int64 {
	return int64(ps.hw.Len()) + ps.l0Count + ps.coldCount + ps.inTransitCount
}

// volatileProvCountLocked returns the number of primary-local volatile
// reservations on ps in O(1). Caller locks st.mu.
func (t *Table) volatileProvCountLocked(ps *pointerState) int64 {
	return ps.provisionalCount
}

// unreservedHotLenLocked returns the number of unreserved items in ps.hw.
// Caller locks st.mu.
func (t *Table) unreservedHotLenLocked(ps *pointerState) int64 {
	n := int64(ps.hw.Len()) - t.volatileProvCountLocked(ps)
	if n < 0 {
		return 0
	}
	return n
}

// unreservedBacklogLocked returns the pointer's queued backlog excluding
// primary-local volatile provisional reservations. Caller locks st.mu.
func (t *Table) unreservedBacklogLocked(ps *pointerState) int64 {
	n := ps.backlog() - t.volatileProvCountLocked(ps)
	if n < 0 {
		return 0
	}
	return n
}

// peekMinUnreservedLocked returns the earliest entry in ps.hw that is not
// currently held by a volatile provisional reservation. Caller locks st.mu.
func (t *Table) peekMinUnreservedLocked(ps *pointerState) (hotEntry, bool) {
	if t.prov.Len() == 0 {
		return ps.hw.PeekMin()
	}
	var best hotEntry
	var found bool
	ps.hw.ForEach(func(e hotEntry) bool {
		if t.prov.Has(e.ItemIDHash) {
			return true
		}
		best = e
		found = true
		return false
	})
	return best, found
}

// minUnreservedHotOrColdAtMSLocked returns the earliest AtMS among unreserved
// hot items and cold FIFO items on ps. Caller locks st.mu.
func (t *Table) minUnreservedHotOrColdAtMSLocked(ps *pointerState) (int64, bool) {
	has := false
	var best int64
	if e, ok := t.peekMinUnreservedLocked(ps); ok {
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

// canBeReadyLocked reports whether ps has claimable unreserved work and is
// neither parked nor blocked by sequential exclusivity (confirmed or volatile).
// Caller locks st.mu.
func (t *Table) canBeReadyLocked(ps *pointerState) bool {
	if ps.parked {
		return false
	}
	if ps.sequential && (ps.inProgCount > 0 || t.volatileProvCountLocked(ps) > 0) {
		return false
	}
	return t.unreservedHotLenLocked(ps) > 0 || (ps.coldCount > ps.coldWheelCount && ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS)
}

// deleteProvisionalForItemLocked drops any primary-local volatile reservation
// for itemIDHash belonging to ps.ptr and updates ps.provisionalCount /
// ps.provisionalLeaseUntilMS. Caller locks st.mu.
func (t *Table) deleteProvisionalForItemLocked(ps *pointerState, itemIDHash queue.ItemKey) bool {
	if ps == nil || t.prov.Len() == 0 {
		return false
	}
	if _, deleted := t.prov.DeleteIfPointer(itemIDHash, ps.ptr); !deleted {
		return false
	}
	ps.decProvisionalLocked()
	if ps.provisionalCount > 0 {
		ps.provisionalLeaseUntilMS = t.prov.MaxExpiryForPointer(ps.ptr)
	}
	return true
}

// deleteProvisionalForItemIfTokenLocked drops the primary-local volatile
// reservation for itemIDHash only if both its token and pointer match.
// Caller locks st.mu.
func (t *Table) deleteProvisionalForItemIfTokenLocked(ps *pointerState, itemIDHash queue.ItemKey, leaseToken uint64) bool {
	if ps == nil || t.prov.Len() == 0 {
		return false
	}
	if _, deleted := t.prov.DeleteIfTokenAndPointer(itemIDHash, leaseToken, ps.ptr); !deleted {
		return false
	}
	ps.decProvisionalLocked()
	if ps.provisionalCount > 0 {
		ps.provisionalLeaseUntilMS = t.prov.MaxExpiryForPointer(ps.ptr)
	}
	return true
}

// deleteProvisionalsForPointerLocked drops all primary-local volatile
// reservations on ps.ptr. Caller locks st.mu.
func (t *Table) deleteProvisionalsForPointerLocked(ps *pointerState) int {
	if ps == nil || t.prov.Len() == 0 {
		return 0
	}
	removed := t.prov.DeletePointer(ps.ptr)
	if len(removed) == 0 {
		return 0
	}
	for range removed {
		ps.decProvisionalLocked()
	}
	if ps.provisionalCount > 0 {
		ps.provisionalLeaseUntilMS = t.prov.MaxExpiryForPointer(ps.ptr)
	}
	return len(removed)
}

const unassignedPendingLSN = math.MaxUint64

type pendingClaimRef struct {
	lsn atomic.Uint64
}

type pendingEnqueueRef struct {
	lsn        atomic.Uint64
	stagedDone atomic.Bool
	mu         sync.Mutex
	readyCh    chan struct{}
	groupID    [16]byte
}

func newPendingEnqueueRef(groupID [16]byte) *pendingEnqueueRef {
	r := &pendingEnqueueRef{groupID: groupID}
	r.lsn.Store(unassignedPendingLSN)
	return r
}

func (p *pendingEnqueueRef) finishStage(lsn uint64) {
	if p == nil {
		return
	}
	if lsn != unassignedPendingLSN {
		p.lsn.Store(lsn)
	}
	p.mu.Lock()
	p.stagedDone.Store(true)
	if p.readyCh != nil {
		close(p.readyCh)
	}
	p.mu.Unlock()
}

func (p *pendingEnqueueRef) waitStaged(ctx context.Context) (uint64, bool) {
	if p.stagedDone.Load() {
		lsn := p.lsn.Load()
		return lsn, lsn != unassignedPendingLSN
	}
	p.mu.Lock()
	if p.stagedDone.Load() {
		p.mu.Unlock()
		lsn := p.lsn.Load()
		return lsn, lsn != unassignedPendingLSN
	}
	if p.readyCh == nil {
		p.readyCh = make(chan struct{})
	}
	ch := p.readyCh
	p.mu.Unlock()

	select {
	case <-ch:
		lsn := p.lsn.Load()
		return lsn, lsn != unassignedPendingLSN
	case <-ctx.Done():
		return 0, false
	}
}

type stripe struct {
	mu              lockrank.TimedMutex[lockrank.QueueStripe]
	ptrs            map[queue.PointerKey]*pointerState
	ptrPeak         int
	lruHead         *pointerState                         // most recently active pointer in this stripe
	lruTail         *pointerState                         // least recently active pointer in this stripe
	lruCount        int                                   // exact node count in intrusive LRU list
	readyList       []queue.PointerKey                    // resident pointers with ps.isReady == true
	readyIdx        map[queue.PointerKey]int              // pointer -> index in readyList
	readyRemoveGen  *atomic.Uint64                        // shared Table counter bumped on readyList swap/remove
	pendingEnqueues map[queue.ItemKey]*pendingEnqueueRef  // ItemIDHash -> in-flight enqueue ref
	pendingClaims   map[queue.ItemKey]*pendingClaimRef    // ItemIDHash -> in-flight claim ref
	pendingSeqClaim map[queue.PointerKey]*pendingClaimRef // sequential pointer -> in-flight claim ref
	coldDirtyPtrs   map[coldqueue.PointerHash]struct{}    // pointers that may have unpopped dead/mutated cold copies
	coldDirtyGen    uint64                                // incremented on every markColdDirtyLocked
}

func (st *stripe) insertPointerLocked(ps *pointerState, seq uint64) {
	st.ptrs[ps.ptr] = ps
	st.ptrPeak = max(st.ptrPeak, len(st.ptrs))
	st.linkPointerLRUHeadLocked(ps, seq)
}

func (st *stripe) removePointerLocked(ps *pointerState) {
	delete(st.ptrs, ps.ptr)
	st.unlinkPointerLRULocked(ps)
	if !shouldShrink(len(st.ptrs), st.ptrPeak) {
		return
	}
	// walk the LRU list so a large sparse map cannot stall the stripe.
	next := make(map[queue.PointerKey]*pointerState, len(st.ptrs))
	for cur := st.lruHead; cur != nil; cur = cur.lruNext {
		next[cur.ptr] = cur
	}
	st.ptrs = next
	st.ptrPeak = len(next)
}

func (st *stripe) linkPointerLRUHeadLocked(ps *pointerState, seq uint64) {
	if ps == nil {
		return
	}
	ps.lastAccessSeq = seq
	if ps.lruLinked {
		if st.lruHead == ps {
			return
		}
		st.unlinkPointerLRULocked(ps)
	}
	ps.lruPrev = nil
	ps.lruNext = st.lruHead
	if st.lruHead != nil {
		st.lruHead.lruPrev = ps
	} else {
		st.lruTail = ps
	}
	st.lruHead = ps
	ps.lruLinked = true
	st.lruCount++
}

func (st *stripe) touchPointerLRULocked(ps *pointerState, seq uint64) {
	if ps == nil {
		return
	}
	if ps.lruLinked && st.lruHead == ps {
		ps.lastAccessSeq = seq
		return
	}
	st.linkPointerLRUHeadLocked(ps, seq)
}

func (st *stripe) unlinkPointerLRULocked(ps *pointerState) {
	if ps == nil || !ps.lruLinked {
		return
	}
	if ps.lruPrev != nil {
		ps.lruPrev.lruNext = ps.lruNext
	} else {
		st.lruHead = ps.lruNext
	}
	if ps.lruNext != nil {
		ps.lruNext.lruPrev = ps.lruPrev
	} else {
		st.lruTail = ps.lruPrev
	}
	ps.lruPrev = nil
	ps.lruNext = nil
	ps.lruLinked = false
	st.lruCount--
}

func (st *stripe) clearLRULocked() {
	for cur := st.lruHead; cur != nil; {
		next := cur.lruNext
		cur.lruPrev = nil
		cur.lruNext = nil
		cur.lruLinked = false
		cur = next
	}
	st.lruHead = nil
	st.lruTail = nil
	st.lruCount = 0
}

// VerifyStripeLRUInvariants validates that every stripe's intrusive LRU list
// matches st.ptrs with zero cycles, zero dangling pointers, and valid links.
func (t *Table) VerifyStripeLRUInvariants() error {
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		if st.lruCount != len(st.ptrs) {
			gotCount, wantCount := st.lruCount, len(st.ptrs)
			st.mu.Unlock()
			return fmt.Errorf("stripe[%d]: lruCount=%d != len(ptrs)=%d", i, gotCount, wantCount)
		}
		if st.lruCount == 0 {
			if st.lruHead != nil || st.lruTail != nil {
				st.mu.Unlock()
				return fmt.Errorf("stripe[%d]: empty LRU has non-nil head/tail", i)
			}
			st.mu.Unlock()
			continue
		}
		if st.lruHead == nil || st.lruTail == nil {
			st.mu.Unlock()
			return fmt.Errorf("stripe[%d]: non-empty LRU has nil head/tail", i)
		}
		if st.lruHead.lruPrev != nil {
			st.mu.Unlock()
			return fmt.Errorf("stripe[%d]: lruHead.lruPrev != nil", i)
		}
		if st.lruTail.lruNext != nil {
			st.mu.Unlock()
			return fmt.Errorf("stripe[%d]: lruTail.lruNext != nil", i)
		}
		walked := 0
		var prev *pointerState
		for cur := st.lruHead; cur != nil; cur = cur.lruNext {
			walked++
			if walked > len(st.ptrs) {
				st.mu.Unlock()
				return fmt.Errorf("stripe[%d]: cycle detected in LRU list", i)
			}
			if cur.lruPrev != prev {
				st.mu.Unlock()
				return fmt.Errorf("stripe[%d]: broken lruPrev link at pos %d", i, walked)
			}
			if !cur.lruLinked {
				st.mu.Unlock()
				return fmt.Errorf("stripe[%d]: node in LRU list has lruLinked=false", i)
			}
			if mapped, ok := st.ptrs[cur.ptr]; !ok || mapped != cur {
				st.mu.Unlock()
				return fmt.Errorf("stripe[%d]: dangling node in LRU list not in st.ptrs", i)
			}
			prev = cur
		}
		if prev != st.lruTail || walked != len(st.ptrs) {
			st.mu.Unlock()
			return fmt.Errorf("stripe[%d]: walked=%d len=%d tailMatch=%v", i, walked, len(st.ptrs), prev == st.lruTail)
		}
		for _, ps := range st.ptrs {
			if !ps.lruLinked {
				st.mu.Unlock()
				return fmt.Errorf("stripe[%d]: pointer in st.ptrs missing from LRU list", i)
			}
		}
		st.mu.Unlock()
	}
	return nil
}

func (st *stripe) addReadyLocked(ptr queue.PointerKey) {
	if _, ok := st.readyIdx[ptr]; ok {
		return
	}
	if st.readyIdx == nil {
		st.readyIdx = make(map[queue.PointerKey]int)
	}
	st.readyIdx[ptr] = len(st.readyList)
	st.readyList = append(st.readyList, ptr)
}

func (st *stripe) removeReadyLocked(ptr queue.PointerKey) {
	idx, ok := st.readyIdx[ptr]
	if !ok {
		return
	}
	lastIdx := len(st.readyList) - 1
	if idx != lastIdx {
		lastPtr := st.readyList[lastIdx]
		st.readyList[idx] = lastPtr
		st.readyIdx[lastPtr] = idx
	}
	st.readyList[lastIdx] = queue.PointerKey{}
	st.readyList = st.readyList[:lastIdx]
	delete(st.readyIdx, ptr)
	if shouldShrink(len(st.readyList), cap(st.readyList)) {
		next := make([]queue.PointerKey, len(st.readyList))
		copy(next, st.readyList)
		st.readyList = next
		st.readyIdx = make(map[queue.PointerKey]int, len(next))
		for i, p := range next {
			st.readyIdx[p] = i
		}
	}
	if st.readyRemoveGen != nil {
		st.readyRemoveGen.Add(1)
	}
}

func (st *stripe) clearReadyLocked() {
	hadAny := len(st.readyList) > 0
	st.readyList = nil
	st.readyIdx = nil
	if hadAny && st.readyRemoveGen != nil {
		st.readyRemoveGen.Add(1)
	}
}

func (st *stripe) markColdDirtyLocked(ptrHash coldqueue.PointerHash) {
	if st.coldDirtyPtrs == nil {
		st.coldDirtyPtrs = make(map[coldqueue.PointerHash]struct{})
	}
	st.coldDirtyPtrs[ptrHash] = struct{}{}
	st.coldDirtyGen++
}

type inTransitColdItem struct {
	Pointer   queue.PointerKey
	Item      coldqueue.ColdItem
	FromSpill bool // true while spillPointerUpToLocked or spillFutureBatch is writing cold + ColdIndex off st.mu
}

type pendingColdOpKind uint8

const (
	coldOpDropPtr pendingColdOpKind = iota + 1
	coldOpDropGroupTS
	coldOpMarkGroupDirty
	coldOpDropScopeGroupTS
)

type pendingColdOp struct {
	lsn        uint64
	kind       pendingColdOpKind
	ptr        queue.PointerKey
	ptrHash    coldqueue.PointerHash
	groupID    [16]byte
	groupScope [16]byte
	startMS    int64
	endMS      int64
}

type coldIdxViewSnapshot struct {
	maxValid             uint64
	aborted              []EpochRange
	rawAborted           []EpochRange
	stagedRunCancelEpoch uint64
}

type pendingRunIdxDeleteBatch struct {
	retireEpoch uint64
	keys        ColdRunDeleteKeys
	approxBytes int64
}

type coldPendingFinalizeScanCursor struct {
	hasCursor              bool
	afterEnqueueLSN        uint64
	afterGroupID           [16]byte
	hasEpochCursor         bool
	beforeEpoch            uint64
	prevCompletedHasCursor bool
	prevCompletedLSN       uint64
	prevCompletedGID       [16]byte
	viewMaxValid           uint64
	abortedPruneGen        uint64
	currentKeyMutated      bool
}

type pendingIdxDeleteBatch struct {
	upToEpoch      uint64
	keys           []ColdIndexDeleteKey
	shallowKeys    []ShallowFIFOKey
	readyPtrKeys   []ColdReadyPtrKey
	readyScopeKeys []ColdReadyScopeKey
}

type retiredIdxMask struct {
	upToEpoch uint64
	maxMutLSN uint64
}

// Table is the 256-stripe per-shard hot queue engine implementing both
// QueueStore and Committer.
type Table struct {
	vshard           coldqueue.VShardID
	log              Log
	clock            sys.Clock
	logger           *slog.Logger
	cold             coldqueue.ColdQueueStore
	coldIdx          ColdIndex
	ownsColdIdx      bool
	asyncSpill       *asyncSpillWorker
	followerPrefetch *followerColdPrefetcher
	observer         queue.ReadyObserver

	overlayBudget             int64
	maxHotDRAMBytes           int64
	maxKHot                   int
	minKHot                   int
	allowZeroMinKHot          bool
	maxParkTTLMS              int64
	defaultProvTTLMS          int64
	defaultLeaseTTL           int64
	defragAgeRewriteLSNWindow uint64
	defragStats               atomic.Pointer[ColdDefragStats]
	leaseTokenPrefix          uint64
	coldPtrEvictionEnabled    bool
	coldRunEvictionEnabled    bool
	coldRunEvictBatchSize     int
	shallowColdMaxBytes       int64
	shallowColdEnabled        bool

	arena            *Arena
	l0               *l0Wheel
	inProg           *inProgStore
	prov             *provStore
	scavengeTurn     atomic.Uint32
	seenRing         *seenRing
	runs             *runTracker
	pendingFinalizes *pendingFinalizeQueue
	scopeCtrl        *scopeControl
	telemetry        *telemetryTracker
	ptrReg           *pointerRegistry

	trackerMu        lockrank.Mutex[lockrank.QueueTracker]
	tracker          *groupJobTracker
	tombstones       *tombstoneStore
	inTransitCold    map[queue.ItemKey]inTransitColdItem
	inTransitByGroup map[[16]byte]int

	stripes [queue.StripeCount]stripe

	reclaimMu lockrank.Mutex[lockrank.QueueReclaim]
	// coldGateMu serializes non-WAL cold transitions (refill, wheel promotion,
	// spills, maintenance, and deferred cold block drops) against checkpoint
	// FlushUpTo and WriteCheckpoint so Table.cmu can be released before
	// checkpoint encoding and disk fsyncs while keeping ColdQueueStore and
	// ColdIndex consistent with the captured snapshot.
	// Lock order: QueueReclaim (15) < QueueApply (16) < QueueColdGate (17) < QueueCommit (18).
	coldGateMu lockrank.TimedContextMutex[lockrank.QueueColdGate]
	cmu        lockrank.TimedMutex[lockrank.QueueCommit]
	// qmu is the order lock.  a stager read-locks it until its record is in
	// the overlay.  Cancel, the reconcile AddMissing stage and Truncate
	// write-lock it, so no other record gets an LSN in their window.
	qmu lockrank.RWMutex[lockrank.QueueOrder]
	// omu guards overlayHead, overlayTail and pendingCancels.  apply takes
	// records out of the overlay under it, and the stage hook puts them in
	// under it.
	omu lockrank.Mutex[lockrank.QueueOverlay]
	// floorMu guards stageFloors.  it locks no other lock.  the WAL locks it
	// under its own lock when it gives a stage its LSN, so it must stay short.
	floorMu sync.Mutex

	// pendingColdOps defers ColdQueueStore block drops and ColdIndex group
	// dirty-mark scans generated under cmu (applyCancelPointerLocked /
	// applyBulkCancelLocked / applyCancelGroupLocked) so they execute strictly
	// under coldGateMu and ONLY once op.lsn <= persistedCommitLSN.
	pendingColdOps    []pendingColdOp
	hasPendingColdOps atomic.Bool
	// coldNextPromoteMS is the earliest nowMS at which the cold timing wheel
	// can cascade or promote another bucket (0 = unknown/due now, math.MaxInt64
	// = wheel empty). Updated strictly under coldGateMu by PromoteDue, PutFuture,
	// and Reset/RestoreFromCheckpoint so PromoteDueForClaim can skip coldGateMu
	// lock-free when no cold wheel bucket is within the 5s promotion horizon.
	coldNextPromoteMS atomic.Int64

	// ColdIndex epoch & deferred-delete state.
	// coldIdxMetaMu is a strict leaf mutex synchronizing currentSpillEpoch,
	// rawColdIdxAborted, stagedRunCancelEpoch, and the atomic coldIdxView
	// snapshot so lock-free coldIdxReadState() always observes a consistent pair
	// and never exposes an in-flight stagedRunCancelEpoch even when an unrelated
	// pointer hydration publishes a newer epoch.
	coldIdxMetaMu              sync.Mutex
	coldIdxView                atomic.Pointer[coldIdxViewSnapshot]
	rawColdIdxAborted          []EpochRange
	stagedRunCancelEpoch       uint64
	stagedRunCancelEpochAtomic atomic.Uint64
	currentSpillEpoch          atomic.Uint64
	maxStagedEpoch             uint64 // highest staged/written epoch (guarded by coldGateMu; >= currentSpillEpoch)
	committedSpillEpoch        atomic.Uint64
	ckptTombSafeLSN            atomic.Uint64 // lowest LSN a cold record had at the last checkpoint; math.MaxUint64 if none, 0 before the first
	coldGate                   coldGateRecorder
	coldIdxAborted             atomic.Pointer[[]EpochRange]
	pendingIdxDeletes          []pendingIdxDeleteBatch
	pendingRunIdxDeletes        []pendingRunIdxDeleteBatch
	pendingRunIdxDeleteBytes    int64         // guarded by coldGateMu
	pendingRunIdxDeleteMinEpoch atomic.Uint64 // min retireEpoch in pendingRunIdxDeletes (0 when empty); updated under coldGateMu
	failedIdxDeletes           int                           // guarded by coldGateMu; number of failed batches at the front of pendingIdxDeletes
	runIdxDeleteFailed         bool                          // guarded by coldGateMu; pendingRunIdxDeletes contains a failed batch
	idxDeleteCond              *sync.Cond                    // guarded by coldGateMu; signaled when idxDeleteInFlight reaches 0
	idxDeleteInFlight          int                           // guarded by coldGateMu; off-gate cold index delete calls currently running
	idxDeleteFailedInFlight    int                           // guarded by coldGateMu; subset of idxDeleteInFlight retrying failed batches
	idxDeleteDraining          int                           // guarded by coldGateMu; lifecycle ops (Restore/Close) waiting for idxDeleteInFlight == 0
	idxDeleteInFlightEpochs    []uint64                      // guarded by coldGateMu; upToEpoch for each in-flight off-gate delete
	idxDeleteMaintBehind       atomic.Int32                  // MaintainCold passes in a row that stopped with keys left
	coldPendingFinCursor       coldPendingFinalizeScanCursor // guarded by coldGateMu
	coldIdxAbortedPruneGen     uint64                        // guarded by coldGateMu; bumped only when aborted epochs are pruned or reset
	pendingFinSpillCursorGID   [16]byte                      // guarded by coldGateMu
	pendingFinSpillHasCursor   bool                          // guarded by coldGateMu
	hasPendingIdxDeletes       atomic.Bool
	// Odd/even runOwnerSeq seqlock wrapping every run/pending-finalize ownership
	// transfer between DRAM and ColdIndex under cmu (odd = transfer in flight,
	// even = quiescent).
	runOwnerSeq                atomic.Uint64
	evictedRunCount            atomic.Int64
	evictedPendingFinCount     atomic.Int64
	dramFinMaterializeStreak   atomic.Int32
	ckptEvictedRunCount        int64 // guarded by coldGateMu
	ckptEvictedPendingFinCount int64 // guarded by coldGateMu
	coldRunVersionWriteSeq     atomic.Uint64
	coldRunVersionScrubbedSeq  atomic.Uint64
	coldScrubStartRunVerSeq    uint64 // guarded by coldGateMu
	// wideCancelBetweenChunksHook is an optional test hook invoked between
	// bounded disk-to-disk wide-cancel chunks (strictly nil in production).
	wideCancelBetweenChunksHook func()
	// idxDeleteBetweenStepsHook is an optional test hook.  it runs after a
	// delete step unlocks coldGateMu and before the next step.
	idxDeleteBetweenStepsHook atomic.Pointer[func()]
	// addMissingBeforeStageHook is an optional test hook.  it runs in
	// reconcileAddMissing after the last check and before the record is
	// staged.
	addMissingBeforeStageHook atomic.Pointer[func()]
	// Cold pointer eviction & ownership state.
	// Odd/even ptrOwnerSeq seqlock: normal DRAM <-> Pebble pointer ownership
	// transitions add 2 (preserving even parity while invalidating readers),
	// and RestoreFromCheckpoint adds 1 on entry and 1 on exit so ptrOwnerSeq
	// stays odd across the entire clear-and-reinstall window. Multi-scan
	// readers retry on odd or changed values and escalate under coldGateMu.
	ptrOwnerSeq               atomic.Uint64
	readyGen                  atomic.Uint64
	lruAccessSeq              atomic.Uint64
	spillStripeCursor         atomic.Uint32
	coldEvictedPtrCount       atomic.Int64
	evictedSeqPtrCount        atomic.Int64
	evictedSeqMayExist        atomic.Bool
	evictedColdItemCount      atomic.Int64
	evictedColdWheelCount     atomic.Int64
	evictedReadyPtrCount      atomic.Int64
	evictedShallowPtrCount    atomic.Int64
	evictedShallowItemCount   atomic.Int64
	unhydratedDeltaCount      atomic.Int64
	shallowColdPtrCount       atomic.Int64
	shallowSpillInFlight      atomic.Int64
	hasEverUsedShallowCold    atomic.Bool
	pendingHintWrites         uint64 // guarded by coldGateMu
	coldPtrVersionWriteSeq    atomic.Uint64
	coldPtrVersionScrubbedSeq atomic.Uint64
	// Conservative minimum tombstone LSN still potentially required by any
	// evicted Pebble 'q' shallow cold FIFO pointer (guarded by coldGateMu,
	// mirrored in atomic for lock-free GCTombstones bounds).
	evictedShallowTombSafeLSN       uint64
	evictedShallowTombSafeLSNAtomic atomic.Uint64
	evictedShallowSweepActive       bool
	evictedShallowSweepReadyToFlush bool
	evictedShallowSweepHasCursor    bool
	evictedShallowSweepCursorL4     [16]byte
	evictedShallowSweepCursorHash   coldqueue.PointerHash
	evictedShallowSweepMinSafeLSN   uint64
	evictedShallowSweepTargetLSN    uint64
	// evictedCancelMu is a strict leaf mutex (never held across any other lock)
	// recording CancelPointer LSNs that targeted an evicted/delta pointer whose
	// Pebble 'p' coldCount has not yet been retired and subtracted from gauges.
	evictedCancelMu      sync.Mutex
	evictedCancelPending map[coldqueue.PointerHash]uint64
	// pendingEvictedWheelDecs retains wheel removal deltas whose ColdQueueStore
	// records were already consumed (PromoteDue / TrimDeadWheel / DefragStepItems)
	// when Pebble metadata update failed with a retryable error. Retried
	// exactly-once under coldGateMu and blocks 0x13 checkpoint capture until empty.
	pendingEvictedWheelDecs map[coldqueue.PointerHash]pendingWheelDec
	pendingWheelDecCount    atomic.Int64
	// pendingEvictedFIFODecs retains FIFO removal deltas whose ColdQueueStore or
	// Pebble 'q' records were already consumed when evicted metadata update failed
	// with a retryable error. Retried under coldGateMu and blocks 0x13 checkpoints.
	pendingEvictedFIFODecs map[coldqueue.PointerHash]droppedColdFIFODelta
	pendingFIFODecCount    atomic.Int64
	// applyDraining, applyQuiesceWaiters, partialApplyLSN, and applyCond
	// (guarded by cmu) coordinate drainCommittedLocked with lifecycle
	// operations (Close / RestoreFromCheckpoint / Truncate) and checkpoints:
	//  - applyQuiesceWaiters blocks new drains from starting while an in-flight
	//    drain finishes without lifecycle ops owning coldGateMu.
	//  - partialApplyLSN is non-zero whenever a multi-mutation record has
	//    already mutated live DRAM state ahead of appliedLSN (whether mid-retry
	//    or re-attached to overlayHead awaiting retry), deferring checkpoints.
	applyDraining             bool
	applyForceArena           bool // guarded by cmu + applyDraining: forces arena allocs during current apply record
	applyArenaNeeded          atomic.Int64
	applyArenaIndex           atomic.Int64
	arenaShrinkBarrierLSN     atomic.Uint64
	applyQuiesceWaiters       int
	applyQuiesceWaitersAtomic atomic.Int32
	partialApplyLSN           uint64
	partialApplyLSNAtomic     atomic.Uint64
	applyCond                 *sync.Cond
	// Cursor-resumable ColdIndex background scrub pass state (guarded by coldGateMu).
	// ckptLiveColdPtrs records the exact set of DRAM PointerHashes with
	// ColdCount > 0 at the latest committed 0x13 checkpoint.
	// ckptColdItemCount records the total cold items (DRAM + evicted) live at
	// the latest committed 0x13 checkpoint so MaintainCold O(1) drop clearance
	// never aborts epochs that are still live at the durable 0x13 cut.
	// coldScrubCkptLivePtrs pins the exact map matching coldScrubMaxEpoch for
	// the entire scrub pass so a newer checkpoint moving ownership to Pebble
	// cannot create a mismatched liveness view mid-pass.
	ckptLiveColdPtrs  map[coldqueue.PointerHash]struct{}
	ckptColdItemCount int64
	// ckptCutPending counts checkpoints that are cut and not yet committed.
	// while one is pending, the ckpt fields above describe an older checkpoint
	// than the 0x13 on disk, so MaintainCold must not abort epochs.
	ckptCutPending          int
	coldScrubCkptLivePtrs   map[coldqueue.PointerHash]struct{}
	coldSpillSeq            atomic.Uint64
	coldScrubStartPtrVerSeq uint64
	coldScrubActive         atomic.Bool
	coldScrubDeferred       bool
	coldScrubTargetDropLSN  uint64
	coldScrubMaxEpoch       uint64
	coldScrubPersistedLSN   uint64
	coldScrubCursor         ColdIndexScrubCursor
	coldScrubAborted        []EpochRange
	// pendingIdxRetired mirrors pendingIdxDeletes in memory under a strict leaf
	// RWMutex so readers never observe ColdIndex records that were already popped
	// from coldqueue (e.g. refilled -> claimed -> acked) before the next
	// checkpoint commits and pendingIdxDeletes is drained.
	pendingIdxRetiredMu sync.RWMutex
	pendingIdxRetired   map[queue.ItemKey]retiredIdxItem
	// stormPromotedInFlight tracks items physically written to ColdFIFO by a
	// storm-mode insertPromotedColdBatch call that subsequently returned
	// an error (partial AppendFIFO or PutBatch failure) so retrying PromoteDue
	// skips them even if they were already claimed+acked or ColdIndex PutBatch
	// failed. Guarded by coldGateMu; cleared on clean PromoteDue and restore.
	stormPromotedInFlight map[queue.ItemKey]uint64
	unscrubbedDropLSN     atomic.Uint64
	lastColdFatalErr      atomic.Pointer[error]
	lastColdMaintErr      atomic.Pointer[error]
	lastColdIdxFatalErr   atomic.Pointer[error]
	lastColdIdxRetryErr   atomic.Pointer[error]
	lastIdxDeleteErr      atomic.Pointer[error]
	hasEverSpilled        atomic.Bool

	overlayHead *overlayRec
	// pendingCancels can keep cancels at or below appliedLSN until the next
	// drain prunes them.  readers skip those entries.
	pendingCancels []stagedCancel
	// pendingCancelN is len(pendingCancels), so a stager with no cancel
	// pending does not lock omu.
	pendingCancelN atomic.Int64
	overlayTail    *overlayRec
	overlayUsed    atomic.Int64
	// stageFloors has the lower bound of each stage that can have an LSN and
	// is not in the overlay yet, in ascending order.  apply does not pass the
	// lowest bound.  a stage through LocalLog or a runtime adds its bound when
	// it gets its LSN, and other stages add it before Stage.
	stageFloors []stageFloor
	// stageFloorMin is the lowest bound in stageFloors, or math.MaxUint64.
	stageFloorMin atomic.Uint64
	// stageExit wakes callers of waitStagesBelow when a stage leaves
	// stageFloors.  it uses omu.
	stageExit *sync.Cond

	// Linearizability barrier for WakeGroup's zero-WAL fast path:
	// pendingParkCount is > 0 while any ParkBucket / UnclaimAndPark(park) call
	// is in flight, and maxStagedParkLSN tracks the highest staged/replicated
	// LSN containing OpParkBucket (updated/clamped under omu).
	pendingParkCount atomic.Int64
	maxStagedParkLSN atomic.Uint64

	replDecode   []Mutation
	applyDecode  []Mutation
	lastApplyErr atomic.Pointer[error]

	// applyTelem is guarded by cmu.  applyTelemSpare is guarded by
	// telemetry.applyMu and is the slice that unlockCommit gives back after a replay.
	applyTelem      []applyTelemetry
	applyTelemSpare []applyTelemetry

	// applyTrackAsyncSpill and applyAsyncSpillPtrs are guarded by cmu.
	// During follower/replicated apply (rec.hasCaller == false), pointers
	// crossing needsAsyncSpillLocked are buffered here and enqueued to
	// asyncSpillWorker strictly after unlockCommit().
	applyTrackAsyncSpill bool
	applyAsyncSpillPtrs  []queue.PointerKey

	lastLSN               atomic.Uint64
	committed             atomic.Uint64
	persistedCommitLSN    atomic.Uint64
	appliedLSN            atomic.Uint64
	checkpointLSN         atomic.Uint64
	restoreGen            atomic.Uint64
	maxReplicatedClaimLSN atomic.Uint64
	coldPrefetchGen       atomic.Uint64
	nextLeaseToken        atomic.Uint64
	lastAppliedNowMS      atomic.Int64

	backlogSize       atomic.Int64
	hotItemCount      atomic.Int64
	l0ItemCount       atomic.Int64
	coldItemCount     atomic.Int64
	inTransitCount    atomic.Int64
	inProgCount       atomic.Int64
	hotFinCount       atomic.Int64
	l0FinCount        atomic.Int64
	inProgFinCount    atomic.Int64
	hotFinMinAtMS     atomic.Int64
	hotFinHeap        hotFinMinHeap // guarded by cmu; tracks min hw AtMS across active FinalizePointers
	readyPointerCount atomic.Int64
	readyRemoveGen    atomic.Uint64

	// scavengeDropped counts items that a confirmed scavenge deleted at
	// ScavengeDropLimit since this table opened.  it is not in the checkpoint.
	scavengeDropped atomic.Int64

	// finalizeRearms counts re-arms (F acked while NormalJobs > 0, re-arming
	// FinalizeOnEmpty for the next 0 transition).
	finalizeRearms atomic.Uint64

	// runTrackerFatals counts infrastructure failures in apply that left the
	// run tracker and the queue out of agreement.  each one also latches
	// ErrRunTrackerCorrupt.
	runTrackerFatals atomic.Uint64

	// finalizePreallocMisses counts finalize jobs F that apply had to
	// allocate because the op did not allocate a chunk before it changed state.
	finalizePreallocMisses atomic.Uint64

	// recon contains the run tracker anomaly and repair counters and the
	// state of the primary reconcile pass.
	recon reconcileState

	// coldProbePhysicalKeyBudget overrides the per-call physical key scan budget
	// in ProbeOverflowIntoHub when positive (primarily for deterministic budget tests).
	coldProbePhysicalKeyBudget atomic.Int64

	// Lock-free-read Bloom filters for cold items ('i') and evicted run families
	// ('t', 'l', 'u', 'k'). Lazily allocated only on first cold spill/eviction.
	coldItemBloom        coldBloom
	coldRunBloom         coldBloom
	coldLockBloom        coldBloom
	coldRunItemBloom     coldBloom
	coldPendingFinBloom  coldBloom
	bloomRebuildInFlight atomic.Bool

	closed atomic.Bool
}

// ScavengeDropLimit is the ScavengeCount at which a confirmed scavenge deletes
// the item.  the confirmed scavenge that raises ScavengeCount to this value
// removes the item and records its ID in the idempotency ring for
// MaxSeenRingTTLMS, so an enqueue of the same ID in that window is a duplicate.
// a provisional expiry does not raise ScavengeCount.
const ScavengeDropLimit = 20

var (
	_ queue.QueueStore = (*Table)(nil)
	_ Committer        = (*Table)(nil)
)

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

func (t *Table) slogger() *slog.Logger {
	return defaultLogger(t.logger)
}

// NewTable constructs a standalone per-shard queue Table.
func NewTable(o TableOptions) (*Table, error) {
	if o.Log == nil || o.Clock == nil {
		return nil, fmt.Errorf("statestore/queue: TableOptions requires Log and Clock: %w", queue.ErrInvalidArg)
	}
	if o.OverlayBytes < 0 || o.MaxHotDRAMBytes < 0 || o.MaxKHot < 0 || o.MinKHot < 0 || o.ShallowColdMaxBytes < 0 || o.ColdRunEvictBatchSize < 0 {
		return nil, fmt.Errorf("statestore/queue: negative option value: %w", queue.ErrInvalidArg)
	}
	if o.FinalizePoolMaxBytes > 0 && o.FinalizePoolMaxBytes < arenaFinalizeChunkSize {
		return nil, fmt.Errorf("statestore/queue: FinalizePoolMaxBytes (%d) must be 0, negative (unlimited), or >= %d: %w",
			o.FinalizePoolMaxBytes, arenaFinalizeChunkSize, queue.ErrInvalidArg)
	}
	if o.LeaseTokenPrefix&queue.LeaseTokenSeqMask != 0 {
		return nil, fmt.Errorf("statestore/queue: LeaseTokenPrefix %#x has non-zero sequence bits: %w", o.LeaseTokenPrefix, queue.ErrInvalidArg)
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
	if o.MinKHot == 0 && !o.AllowZeroMinKHot {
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
		o.DefaultProvisionalTTLMS = queue.DefaultProvisionalTTLMS
	}
	if o.DefaultLeaseTTLMS <= 0 {
		o.DefaultLeaseTTLMS = queue.DefaultLeaseTTLMS
	}
	if o.DefragAgeRewriteLSNWindow == 0 {
		o.DefragAgeRewriteLSNWindow = DefaultDefragAgeRewriteLSNWindow
	}
	shallowMaxBytes := o.ShallowColdMaxBytes
	if shallowMaxBytes == 0 {
		shallowMaxBytes = DefaultShallowColdMaxBytes
	}
	coldRunBatchSize := o.ColdRunEvictBatchSize
	if coldRunBatchSize == 0 {
		coldRunBatchSize = DefaultColdRunEvictBatchSize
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

	coldIdx := o.ColdIndex
	ownsColdIdx := false
	if o.Cold != nil && coldIdx == nil {
		coldIdx = NewMemColdIndex()
		ownsColdIdx = true
	}

	t := &Table{
		vshard:                    o.VShard,
		log:                       o.Log,
		clock:                     o.Clock,
		logger:                    o.Logger,
		cold:                      o.Cold,
		coldIdx:                   coldIdx,
		ownsColdIdx:               ownsColdIdx,
		observer:                  o.Observer,
		overlayBudget:             o.OverlayBytes,
		maxHotDRAMBytes:           o.MaxHotDRAMBytes,
		maxKHot:                   o.MaxKHot,
		minKHot:                   o.MinKHot,
		allowZeroMinKHot:          o.AllowZeroMinKHot,
		maxParkTTLMS:              o.MaxParkTTLMS,
		defaultProvTTLMS:          o.DefaultProvisionalTTLMS,
		defaultLeaseTTL:           o.DefaultLeaseTTLMS,
		defragAgeRewriteLSNWindow: o.DefragAgeRewriteLSNWindow,
		leaseTokenPrefix:          o.LeaseTokenPrefix,
		coldPtrEvictionEnabled:    o.ColdIndex != nil && !o.DisableColdPointerEviction,
		coldRunEvictionEnabled:    o.ColdIndex != nil && !o.DisableColdRunEviction,
		coldRunEvictBatchSize:     coldRunBatchSize,
		shallowColdMaxBytes:       shallowMaxBytes,
		shallowColdEnabled:        o.Cold != nil && o.ColdIndex != nil && !o.DisableShallowColdFIFO && shallowMaxBytes > 0,
		arena:                     NewArenaWithFinalizePool(o.ArenaMaxBytes, o.FinalizePoolMaxBytes, o.PoisonOnFree),
		l0:                        newL0Wheel(o.L0SlotMaxBytes, o.MaxParkTTLMS),
		inProg:                    newInProgStore(),
		prov:                      newProvStore(o.LeaseTokenPrefix, o.InitTerm),
		seenRing:                  newSeenRing(),
		runs:                      newRunTracker(),
		pendingFinalizes:          newPendingFinalizeQueue(),
		scopeCtrl:                 newScopeControl(),
		telemetry:                 newTelemetryTracker(),
		ptrReg:                    newPointerRegistry(),
		tracker:                   tracker,
		tombstones:                tombs,
		inTransitCold:             make(map[queue.ItemKey]inTransitColdItem),
		inTransitByGroup:          make(map[[16]byte]int),
	}
	t.setCurrentSpillEpoch(1)
	t.maxStagedEpoch = 1
	t.hotFinMinAtMS.Store(math.MaxInt64)
	t.applyCond = sync.NewCond(&t.cmu)
	t.idxDeleteCond = sync.NewCond(&t.coldGateMu)
	t.stageExit = sync.NewCond(&t.omu)
	t.stageFloorMin.Store(math.MaxUint64)
	t.nextLeaseToken.Store(o.LeaseTokenPrefix)
	t.runs.onCorrupt = t.recordRunTrackerAnomaly
	t.initColdBlooms()
	for i := range t.stripes {
		t.stripes[i].ptrs = make(map[queue.PointerKey]*pointerState)
		t.stripes[i].readyIdx = make(map[queue.PointerKey]int)
		t.stripes[i].readyRemoveGen = &t.readyRemoveGen
		t.stripes[i].pendingEnqueues = make(map[queue.ItemKey]*pendingEnqueueRef)
		t.stripes[i].pendingClaims = make(map[queue.ItemKey]*pendingClaimRef)
		t.stripes[i].pendingSeqClaim = make(map[queue.PointerKey]*pendingClaimRef)
	}
	if t.cold != nil && shouldStartAsyncSpill(o.AsyncColdSpill, o.Clock) {
		t.asyncSpill = newAsyncSpillWorker(t, defaultAsyncSpillQueueCap)
		if t.coldIdx != nil {
			t.followerPrefetch = newFollowerColdPrefetcher(t, maxFollowerPrefetchEntries, maxFollowerPrefetchBytes)
		}
	}
	t.coldGate.lastTombGC.Store(int64(t.clock.MonoNow()))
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

// AppliedLSN returns the latest WAL LSN applied to volatile DRAM.
func (t *Table) AppliedLSN() uint64 {
	return t.appliedLSN.Load()
}

// ReadyGen returns a monotonically increasing generation counter bumped on
// readiness transitions, scope pause/unpause, pointer eviction/hydration, and
// checkpoint restore.
func (t *Table) ReadyGen() uint64 {
	return t.readyGen.Load()
}

func (t *Table) pendingEvictedColdDecCount() int64 {
	return t.pendingWheelDecCount.Load() + t.pendingFIFODecCount.Load()
}

// PartialApplyLSN returns the LSN of any partially applied multi-mutation
// record that has already mutated DRAM ahead of AppliedLSN, or 0 if none.
func (t *Table) PartialApplyLSN() uint64 {
	return t.partialApplyLSNAtomic.Load()
}

func (t *Table) setPartialApplyLSNLocked(lsn uint64) {
	t.partialApplyLSN = lsn
	t.partialApplyLSNAtomic.Store(lsn)
}

// OverlayBudget returns the configured overlay memory budget in bytes.
func (t *Table) OverlayBudget() int64 {
	return atomic.LoadInt64(&t.overlayBudget)
}

// SetOverlayBudget dynamically updates the table's overlay memory budget in
// bytes (<= 0 resets to DefaultOverlayBytes).
func (t *Table) SetOverlayBudget(maxBytes int64) {
	if maxBytes <= 0 {
		maxBytes = DefaultOverlayBytes
	}
	atomic.StoreInt64(&t.overlayBudget, maxBytes)
}

// OverlayBytes returns the overlay memory currently used in bytes.
func (t *Table) OverlayBytes() int64 {
	return t.overlayUsed.Load()
}

// ArenaMaxBytes returns the configured off-heap arena capacity limit in bytes (0 = unbounded).
func (t *Table) ArenaMaxBytes() int64 {
	return t.arena.MaxBytes()
}

// ArenaOverLimitBytes returns the off-heap user-data arena bytes currently
// allocated above ArenaMaxBytes (0 when unbounded or within cap).
func (t *Table) ArenaOverLimitBytes() int64 {
	if t == nil || t.arena == nil {
		return 0
	}
	return t.arena.OverLimitBytes()
}

// MaxHotDRAMBytes returns the current hot DRAM budget used for adaptive K_hot sizing.
func (t *Table) MaxHotDRAMBytes() int64 {
	return atomic.LoadInt64(&t.maxHotDRAMBytes)
}

func (t *Table) raiseArenaShrinkBarrierLSN(lsn uint64) {
	if lsn == 0 {
		return
	}
	for {
		cur := t.arenaShrinkBarrierLSN.Load()
		if lsn <= cur || t.arenaShrinkBarrierLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

// SetArenaMaxBytes dynamically updates the off-heap user-data arena cap and
// (when maxBytes > 0) updates the adaptive K_hot hot DRAM budget to match.
// Existing live slabs and allocations are untouched and drain naturally via
// spill and ack while new reservations enforce the updated cap immediately.
// When shrinking the cap, records already staged (lsn <= lastLSN) are covered
// by arenaShrinkBarrierLSN so committed WAL records always apply cleanly even
// if a primary caller cancels post-stage.  it reports whether the cap shrank.
// lastLSN does not include a record that has its WAL LSN and is not in the
// overlay yet, so a caller with a WAL must also raise the barrier to the WAL
// staged LSN.
func (t *Table) SetArenaMaxBytes(maxBytes int64) bool {
	if maxBytes < 0 {
		maxBytes = 0
	}
	prev := t.arena.MaxBytes()
	shrinking := maxBytes > 0 && (prev <= 0 || maxBytes < prev)
	if shrinking {
		t.raiseArenaShrinkBarrierLSN(t.lastLSN.Load())
	}
	t.arena.SetMaxBytes(maxBytes)
	if shrinking {
		t.raiseArenaShrinkBarrierLSN(t.lastLSN.Load())
		if t.asyncSpill != nil {
			t.asyncSpill.resetHeadroomBackoff()
		}
	}
	if maxBytes > 0 {
		atomic.StoreInt64(&t.maxHotDRAMBytes, maxBytes)
	}
	return shrinking
}

// ArenaMappedBytes includes the finalize pool.  its slabs share the arena mapping count.
func (t *Table) ArenaMappedBytes() int64 {
	return t.arena.MappedBytes()
}

// ArenaAllocatedBytes returns the exact off-heap chunk bytes currently allocated in the arena.
func (t *Table) ArenaAllocatedBytes() int64 {
	return t.arena.AllocatedBytes()
}

// ReservedFinalizeBytes returns the user-data arena bytes reserved for armed
// FinalizeOnEmpty runs. Armed runs allocate live finalize jobs from the
// dedicated decoupled 64-byte finalize slab pool and reserve 0 bytes of
// user-data Arena capacity.
func (t *Table) ReservedFinalizeBytes() int64 {
	return 0
}

// FinalizePoolMaxBytes returns the configured cap in bytes for the dedicated
// 64-byte finalize slab pool (0 = unlimited).
func (t *Table) FinalizePoolMaxBytes() int64 {
	return t.arena.FinalizeMaxBytes()
}

// SetFinalizePoolMaxBytes dynamically updates the cap in bytes for the
// dedicated 64-byte finalize slab pool (<= 0 disables the cap; positive values
// below arenaFinalizeChunkSize clamp to arenaFinalizeChunkSize).
func (t *Table) SetFinalizePoolMaxBytes(maxBytes int64) {
	if t == nil || t.arena == nil {
		return
	}
	t.arena.SetFinalizeMaxBytes(maxBytes)
}

// FinalizePoolAllocatedBytes returns the exact off-heap bytes currently
// allocated in the dedicated 64-byte finalize slab pool.
func (t *Table) FinalizePoolAllocatedBytes() int64 {
	return t.arena.FinalizeAllocatedBytes()
}

// PendingFinalizeCount returns the number of finalized runs whose F job is
// currently staged in DRAM pendingFinalizes or spilled to ColdIndex ('f'/'k')
// awaiting a free finalize pool slot. Uses odd/even runOwnerSeq retries
// (falling back to cmu) so concurrent spill, materialization, or restore
// transitions never expose a torn count.
func (t *Table) PendingFinalizeCount() int {
	for attempt := 0; attempt < maxRunOwnerSeqlockRetries; attempt++ {
		seq1 := t.runOwnerSeq.Load()
		if seq1&1 != 0 {
			runtime.Gosched()
			continue
		}
		n := t.pendingFinalizes.Len() + int(t.evictedPendingFinCount.Load())
		if t.runOwnerSeq.Load() == seq1 {
			return n
		}
	}
	t.cmu.Lock()
	n := t.pendingFinalizes.Len() + int(t.evictedPendingFinCount.Load())
	t.cmu.Unlock()
	return n
}

const maxDRAMFinStreakWhenColdPending = 2

func (t *Table) shouldReserveFinalizeSlotForCold() bool {
	return t.evictedPendingFinCount.Load() > 0 &&
		t.stagedRunCancelEpochLoad() == 0 &&
		t.dramFinMaterializeStreak.Load() >= maxDRAMFinStreakWhenColdPending
}

func (t *Table) noteDRAMFinalizeMaterialized(n int) {
	if n <= 0 {
		return
	}
	if t.evictedPendingFinCount.Load() == 0 {
		if t.dramFinMaterializeStreak.Load() != 0 {
			t.dramFinMaterializeStreak.Store(0)
		}
		return
	}
	if t.dramFinMaterializeStreak.Load() < maxDRAMFinStreakWhenColdPending {
		t.dramFinMaterializeStreak.Add(int32(n))
	}
}

// HasMaterializablePendingFinalizes reports without taking Table.cmu whether
// at least one pending finalize job (DRAM or ColdIndex 'f'/'k') is ready to
// materialize either into a free 64-byte finalize pool slot or via the single
// anti-starvation progress slot when all materialized finalize jobs are
// sleeping future retries.
func (t *Table) HasMaterializablePendingFinalizes() bool {
	if t.closed.Load() {
		return false
	}
	hasDRAM := t.pendingFinalizes.Len() > 0
	hasCold := t.evictedPendingFinCount.Load() > 0 && t.partialApplyLSNAtomic.Load() == 0 && t.stagedRunCancelEpochLoad() == 0
	if !hasDRAM && !hasCold {
		return false
	}
	if t.arena.FinalizeAvailableBytes() >= finalizeArenaAllocBytes() {
		return true
	}
	if t.inProgFinCount.Load() != 0 {
		return false
	}
	nowMS := t.EffectiveNowMS(t.clock.NowMS())
	hotFin := t.hotFinCount.Load()
	if hotFin > 0 {
		if t.hotFinMinAtMS.Load() <= nowMS {
			return false
		}
	} else if t.l0FinCount.Load() == 0 {
		return false
	}
	if hasDRAM {
		if pe, ok := t.pendingFinalizes.PeekFront(); ok && pe.AtMS <= nowMS {
			return true
		}
	}
	return hasCold
}

type hotFinHeapEntry struct {
	ptr     queue.PointerKey
	minAtMS int64
}

type hotFinMinHeap struct {
	items []hotFinHeapEntry
	idx   map[queue.PointerKey]int
}

func (h *hotFinMinHeap) Upsert(ptr queue.PointerKey, minAtMS int64) {
	if h.idx == nil {
		h.idx = make(map[queue.PointerKey]int)
	}
	if i, ok := h.idx[ptr]; ok {
		old := h.items[i].minAtMS
		if old == minAtMS {
			return
		}
		h.items[i].minAtMS = minAtMS
		if minAtMS < old {
			h.siftUp(i)
		} else {
			h.siftDown(i)
		}
		return
	}
	i := len(h.items)
	h.items = append(h.items, hotFinHeapEntry{ptr: ptr, minAtMS: minAtMS})
	h.idx[ptr] = i
	h.siftUp(i)
}

func (h *hotFinMinHeap) Remove(ptr queue.PointerKey) {
	if h.idx == nil {
		return
	}
	i, ok := h.idx[ptr]
	if !ok {
		return
	}
	last := len(h.items) - 1
	delete(h.idx, ptr)
	if i != last {
		h.items[i] = h.items[last]
		h.idx[h.items[i].ptr] = i
	}
	h.items[last] = hotFinHeapEntry{}
	h.items = h.items[:last]
	if i < len(h.items) {
		h.siftUp(i)
		h.siftDown(i)
	}
}

func (h *hotFinMinHeap) MinAtMS() int64 {
	if len(h.items) == 0 {
		return math.MaxInt64
	}
	return h.items[0].minAtMS
}

func (h *hotFinMinHeap) Clear() {
	clear(h.items)
	h.items = h.items[:0]
	clear(h.idx)
}

func (h *hotFinMinHeap) siftUp(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if h.items[p].minAtMS <= h.items[i].minAtMS {
			break
		}
		h.swap(i, p)
		i = p
	}
}

func (h *hotFinMinHeap) siftDown(i int) {
	n := len(h.items)
	for {
		l := 2*i + 1
		if l >= n {
			break
		}
		smallest := l
		if r := l + 1; r < n && h.items[r].minAtMS < h.items[l].minAtMS {
			smallest = r
		}
		if h.items[i].minAtMS <= h.items[smallest].minAtMS {
			break
		}
		h.swap(i, smallest)
		i = smallest
	}
}

func (h *hotFinMinHeap) swap(i, j int) {
	h.items[i], h.items[j] = h.items[j], h.items[i]
	h.idx[h.items[i].ptr] = i
	h.idx[h.items[j].ptr] = j
}

// syncHotFinPointerLocked updates the hot finalize min-AtMS heap after a
// FinalizePointer's hw changes. Caller locks cmu and st.mu.
func (t *Table) syncHotFinPointerLocked(ps *pointerState) {
	if !queue.IsFinalizePointer(ps.ptr) {
		return
	}
	if e, ok := ps.hw.PeekMin(); ok {
		t.hotFinHeap.Upsert(ps.ptr, e.AtMS)
	} else {
		t.hotFinHeap.Remove(ps.ptr)
	}
	t.hotFinMinAtMS.Store(t.hotFinHeap.MinAtMS())
}

// FinalizeRearmCount returns the number of times a finalize job F was acked
// while NormalJobs > 0, re-arming F for the next 0 transition.
func (t *Table) FinalizeRearmCount() uint64 {
	return t.finalizeRearms.Load()
}

// RunTrackerFatalCount returns the number of infrastructure failures that
// left the run tracker and the queue out of agreement since this table opened.
func (t *Table) RunTrackerFatalCount() uint64 {
	return t.runTrackerFatals.Load()
}

// FinalizePreallocMissCount returns the number of finalize jobs F that apply
// allocated without a chunk from before the op changed state.
func (t *Table) FinalizePreallocMissCount() uint64 {
	return t.finalizePreallocMisses.Load()
}

// LastAppliedNowMS returns the highest wall-clock timestamp (ms) observed on
// any applied mutation (or restored from a 0x13 checkpoint).
func (t *Table) LastAppliedNowMS() int64 {
	return t.lastAppliedNowMS.Load()
}

// EffectiveNowMS clamps rawNowMS monotonically at or above LastAppliedNowMS so
// a primary with a slightly lagging local clock after failover never skips
// pointers promoted at lastAppliedNowMS or computes negative ages.
func (t *Table) EffectiveNowMS(rawNowMS int64) int64 {
	return max(rawNowMS, t.lastAppliedNowMS.Load())
}

// stampedNowMS returns a wall-clock timestamp clamped monotonically at or above
// the highest NowMS already applied from the WAL so leader failovers onto a
// slightly lagging host clock never stamp backwards WAL timestamps.
func (t *Table) stampedNowMS() int64 {
	return t.EffectiveNowMS(t.clock.NowMS())
}

// allocLeaseToken atomically advances the 43-bit replicated per-shard lease
// sequence (bit 43 = 0, strictly below LeaseTokenVolatileBit) while preserving
// the top-20-bit leaseTokenPrefix.
func (t *Table) allocLeaseToken() uint64 {
	prefix := t.leaseTokenPrefix
	for {
		cur := t.nextLeaseToken.Load()
		seq := ((cur & queue.LeaseTokenReplicatedSeqMask) + 1) & queue.LeaseTokenReplicatedSeqMask
		if seq == 0 {
			seq = 1
		}
		next := prefix | seq
		if t.nextLeaseToken.CompareAndSwap(cur, next) {
			return next
		}
	}
}

// advanceLastAppliedNowMS monotonically raises the highest applied WAL NowMS.
func (t *Table) advanceLastAppliedNowMS(nowMS int64) {
	if nowMS <= 0 {
		return
	}
	for {
		cur := t.lastAppliedNowMS.Load()
		if nowMS <= cur || t.lastAppliedNowMS.CompareAndSwap(cur, nowMS) {
			return
		}
	}
}

// LastApplyError returns the most recent infrastructure apply error (e.g.
// ErrArenaFull), or nil once a subsequent Apply succeeds or state is restored.
func (t *Table) LastApplyError() error {
	if p := t.lastApplyErr.Load(); p != nil {
		return *p
	}
	return nil
}

func isIgnorableColdErr(err error) bool {
	return err == nil ||
		errors.Is(err, queue.ErrArenaFull) ||
		errors.Is(err, queue.ErrOverlayFull) ||
		errors.Is(err, queue.ErrFenced) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, queue.ErrClosed) ||
		errors.Is(err, coldqueue.ErrStoreClosed) ||
		errors.Is(err, coldqueue.ErrNeedsCatchup) ||
		errors.Is(err, coldqueue.ErrSnapshotTooNew)
}

// recordColdFatalErr latches a critical data-path cold storage I/O error
// (AppendFIFO, PutFuture, FlushUpTo, WriteCheckpoint, PopFIFO, AdvanceWheel*,
// DropPointerFIFO, DropBlocksInGroupTSRange), ignoring benign cancellation,
// close, pressure, and catchup/snapshot-bound sentinels, so Shard.UnhealthyError
// surfaces fatal ENOSPC/EIO failures.
func (t *Table) recordColdFatalErr(err error) {
	if isIgnorableColdErr(err) {
		return
	}
	errCopy := err
	t.lastColdFatalErr.Store(&errCopy)
}

// recordColdMaintErr records an optional cold maintenance I/O error
// (TrimDeadHead, TrimDeadWheel, DefragStepItems) surfaced via BackgroundError
// ONLY (never Shard.UnhealthyError) and cleared automatically on the next
// clean MaintainCold pass.
func (t *Table) recordColdMaintErr(err error) {
	if isIgnorableColdErr(err) {
		return
	}
	errCopy := err
	t.lastColdMaintErr.Store(&errCopy)
}

// clearColdMaintErr clears any previously recorded optional maintenance cold error.
func (t *Table) clearColdMaintErr() {
	t.lastColdMaintErr.Store(nil)
}

// LastColdFatalError returns the most recent critical data-path cold storage
// or fatal ColdIndex error recorded on this Table, or nil when healthy.
func (t *Table) LastColdFatalError() error {
	if p := t.lastColdFatalErr.Load(); p != nil {
		return *p
	}
	if p := t.lastColdIdxFatalErr.Load(); p != nil {
		return *p
	}
	return nil
}

// LastColdMaintError returns the most recent optional cold maintenance I/O
// error recorded on this Table, or nil once cleared by a clean MaintainCold pass.
func (t *Table) LastColdMaintError() error {
	if p := t.lastColdMaintErr.Load(); p != nil {
		return *p
	}
	return nil
}

// LastColdError returns the most recent cold storage I/O error recorded on this
// Table (prioritizing critical data-path fatal errors over optional maintenance
// errors), or nil when healthy.
func (t *Table) LastColdError() error {
	if err := t.LastColdFatalError(); err != nil {
		return err
	}
	return t.LastColdMaintError()
}

// recordColdIdxFatalErr latches an unrecoverable ColdIndex write-divergence
// error (PutBatch / MarkDeleted) that blocks future 0x13 checkpoints until
// state is restored.
func (t *Table) recordColdIdxFatalErr(err error) {
	if err == nil {
		return
	}
	errCopy := err
	t.lastColdIdxFatalErr.Store(&errCopy)
}

// recordColdIdxRetryErr records a retryable ColdIndex error
// (RecordCommittedEpoch or read-only dirty-mark lookup) surfaced via
// LastColdIdxError / Shard.BackgroundError without permanently blocking
// subsequent checkpoints once the transient condition clears.
func (t *Table) recordColdIdxRetryErr(err error) {
	if err == nil {
		return
	}
	errCopy := err
	t.lastColdIdxRetryErr.Store(&errCopy)
}

// recordColdIdxErr classifies err and records permanent storage failures via
// recordColdIdxFatalErr (surfacing through LastColdFatalError /
// Shard.UnhealthyError) and transient errors via recordColdIdxRetryErr.
func (t *Table) recordColdIdxErr(err error) {
	if err == nil || (t.closed.Load() && errors.Is(err, ErrColdIndexClosed)) {
		return
	}
	if isFatalColdStorageErr(err) {
		t.recordColdIdxFatalErr(err)
	} else if isRetryableColdIdxErr(err) {
		t.recordColdIdxRetryErr(err)
	}
}

// LastColdIdxFatalError returns the most recent unrecoverable ColdIndex
// write-divergence error (PutBatch / MarkDeleted), ignoring retryable
// scrub/read/delete errors.
func (t *Table) LastColdIdxFatalError() error {
	if p := t.lastColdIdxFatalErr.Load(); p != nil {
		return *p
	}
	return nil
}

func (t *Table) lastColdIdxFatalError() error {
	return t.LastColdIdxFatalError()
}

// LastColdIdxError returns the most recent ColdIndex error recorded on this
// Table (prioritizing fatal write-divergence errors over retryable errors),
// or nil when healthy.
func (t *Table) LastColdIdxError() error {
	if p := t.lastColdIdxFatalErr.Load(); p != nil {
		return *p
	}
	if p := t.lastColdIdxRetryErr.Load(); p != nil {
		return *p
	}
	if p := t.lastIdxDeleteErr.Load(); p != nil {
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
		var needed int64
		for _, sz := range sizes {
			needed += arenaChunkBytes(sz)
		}
		_ = t.spillForArenaHeadroomForBytes(needed)
		if n, ok := t.arena.ReservePacked(sizes...); ok {
			return n, nil
		}
	}
	return 0, queue.ErrArenaFull
}

func (t *Table) reserveArenaBytes(needed int64) (int64, error) {
	if needed <= 0 {
		return 0, nil
	}
	if n, ok := t.arena.ReserveBytes(needed); ok {
		return n, nil
	}
	if t.cold != nil {
		_ = t.spillForArenaHeadroomForBytes(needed)
		if n, ok := t.arena.ReserveBytes(needed); ok {
			return n, nil
		}
	}
	return 0, queue.ErrArenaFull
}

// AdaptiveKHot returns the current per-pointer HeadWindow capacity given
// user-data DRAM pressure (independent of armed FinalizeOnEmpty runs and the
// dedicated finalize slab pool).
func (t *Table) AdaptiveKHot() int {
	return computeAdaptiveKHot(t.arena.AllocatedBytes(), atomic.LoadInt64(&t.maxHotDRAMBytes), t.minKHot, t.maxKHot)
}

func (t *Table) stripeOf(ptr queue.PointerKey) *stripe {
	return &t.stripes[ptr.StripeIndex()]
}

func (t *Table) getOrCreatePointerLocked(st *stripe, ptr queue.PointerKey) *pointerState {
	ps, ok := st.ptrs[ptr]
	if !ok {
		ps = newPointerState(ptr)
		if t.coldEvictedPtrCount.Load() > 0 {
			ps.coldMetaLoaded = false
			t.unhydratedDeltaCount.Add(1)
		}
		st.insertPointerLocked(ps, t.lruAccessSeq.Add(1))
		t.ptrReg.Register(ptr)
	}
	return ps
}

// maybePrunePointerLocked removes a completely idle, unparked pointer entry
// from st.ptrs so drained pointers (including sequential pointers) do not
// accumulate unboundedly in DRAM. When a loaded pointer has zero live backlog
// and zero in-progress leases, ps.sequential is cleared immediately even if
// the entry stays resident (e.g. parked or temporarily pinned). Caller locks st.mu.
func (t *Table) maybePrunePointerLocked(st *stripe, ps *pointerState) bool {
	if ps == nil {
		return false
	}
	if !ps.coldMetaLoaded {
		return false
	}
	if ps.backlog() != 0 || ps.inProgCount != 0 || ps.provisionalCount != 0 || ps.l0Count != 0 || ps.coldCount != 0 || ps.inTransitCount != 0 {
		return false
	}
	ps.sequential = false
	ps.cancelClearedSeq = false
	ps.resetProvisionalWindowLocked()
	if ps.evictPinCount != 0 {
		return false
	}
	if ps.parked || ps.isReady {
		return false
	}
	if _, hasPendingSeq := st.pendingSeqClaim[ps.ptr]; hasPendingSeq {
		return false
	}
	st.removePointerLocked(ps)
	st.removeReadyLocked(ps.ptr)
	t.ptrReg.Unregister(ps.ptr)
	return true
}

func (t *Table) hasPossibleEvictedSequential() bool {
	return t.coldEvictedPtrCount.Load() > 0 && (t.evictedSeqPtrCount.Load() > 0 || t.evictedSeqMayExist.Load())
}

func (t *Table) decEvictedSeqPtrCount(wasSeq bool) {
	if wasSeq {
		for {
			cur := t.evictedSeqPtrCount.Load()
			if cur <= 0 {
				break
			}
			if t.evictedSeqPtrCount.CompareAndSwap(cur, cur-1) {
				break
			}
		}
	}
	if t.coldEvictedPtrCount.Load() <= 0 {
		t.evictedSeqMayExist.Store(false)
		t.evictedSeqPtrCount.Store(0)
	}
}

// decPointerColdCountLocked decrements ps.coldCount (and ps.coldWheelCount for
// wheelDec) clamped to available counts so concurrent CancelPointer zeroing
// never underflows Table gauges. Adjusts t.coldItemCount (and t.backlogSize
// when decBacklog is true) by the exact delta removed. Caller locks st.mu.
func (t *Table) decPointerColdCountLocked(ps *pointerState, fifoDec, wheelDec int64, decBacklog bool) int64 {
	if ps == nil || ps.coldCount <= 0 {
		return 0
	}
	oldWheel := ps.coldWheelCount
	if oldWheel > ps.coldCount {
		oldWheel = ps.coldCount
	}
	availFIFO := ps.coldCount - oldWheel

	var actualWheel int64
	if wheelDec > 0 && oldWheel > 0 {
		actualWheel = min(oldWheel, wheelDec)
		ps.coldWheelCount = oldWheel - actualWheel
	}
	var actualFIFO int64
	if fifoDec > 0 && availFIFO > 0 {
		actualFIFO = min(availFIFO, fifoDec)
	}
	total := actualFIFO + actualWheel
	if total > ps.coldCount {
		total = ps.coldCount
	}
	if total > 0 {
		ps.coldCount -= total
		t.coldItemCount.Add(-total)
		if decBacklog {
			t.backlogSize.Add(-total)
		}
	}
	if ps.coldWheelCount <= 0 {
		ps.coldWheelCount = 0
		ps.coldWheelMinAtMS = coldqueue.EmptyWatermarkMS
	}
	if ps.coldCount <= ps.coldWheelCount {
		ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
		ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
		ps.normPoppedMaxAtMS = emptyColdTailMaxMS
		ps.setColdStorageTierLocked(t, ColdStorageTierNone)
		ps.shallowFIFOBytes = 0
		ps.shallowTombSafeLSN = 0
	}
	return total
}

func (t *Table) rebuildColdIdxViewLocked() {
	maxValid := t.currentSpillEpoch.Load()
	var raw []EpochRange
	if len(t.rawColdIdxAborted) > 0 {
		raw = append([]EpochRange(nil), t.rawColdIdxAborted...)
	}
	eff := raw
	if t.stagedRunCancelEpoch != 0 {
		tmp := make([]EpochRange, 0, len(raw)+1)
		tmp = append(tmp, raw...)
		tmp = append(tmp, EpochRange{From: t.stagedRunCancelEpoch, To: t.stagedRunCancelEpoch})
		eff = coalesceEpochRanges(tmp)
	}
	snap := &coldIdxViewSnapshot{
		maxValid:             maxValid,
		aborted:              eff,
		rawAborted:           raw,
		stagedRunCancelEpoch: t.stagedRunCancelEpoch,
	}
	t.coldIdxView.Store(snap)
	if len(eff) == 0 {
		t.coldIdxAborted.Store(nil)
	} else {
		effCopy := eff
		t.coldIdxAborted.Store(&effCopy)
	}
	t.stagedRunCancelEpochAtomic.Store(t.stagedRunCancelEpoch)
}

func (t *Table) coldIdxReadState() (maxValid uint64, aborted []EpochRange) {
	if v := t.coldIdxView.Load(); v != nil {
		return v.maxValid, v.aborted
	}
	maxValid = t.currentSpillEpoch.Load()
	if p := t.coldIdxAborted.Load(); p != nil {
		aborted = *p
	}
	return maxValid, aborted
}

func (t *Table) coldIdxRawAbortedState() []EpochRange {
	if v := t.coldIdxView.Load(); v != nil {
		return v.rawAborted
	}
	if p := t.coldIdxAborted.Load(); p != nil {
		return *p
	}
	return nil
}

func (t *Table) stagedRunCancelEpochLoad() uint64 {
	return t.stagedRunCancelEpochAtomic.Load()
}

func (t *Table) setCurrentSpillEpoch(ep uint64) {
	t.coldIdxMetaMu.Lock()
	t.currentSpillEpoch.Store(ep)
	t.rebuildColdIdxViewLocked()
	t.coldIdxMetaMu.Unlock()
}

func (t *Table) setStagedRunCancelEpochLocked(stageEp uint64) {
	t.coldIdxMetaMu.Lock()
	t.stagedRunCancelEpoch = stageEp
	t.rebuildColdIdxViewLocked()
	t.coldIdxMetaMu.Unlock()
}

func (t *Table) publishRunCancelEpochLocked(stageEp uint64) {
	t.coldIdxMetaMu.Lock()
	if t.stagedRunCancelEpoch == stageEp {
		t.stagedRunCancelEpoch = 0
	}
	if stageEp > t.currentSpillEpoch.Load() {
		t.currentSpillEpoch.Store(stageEp)
	}
	t.rebuildColdIdxViewLocked()
	t.coldIdxMetaMu.Unlock()
	if stageEp > t.maxStagedEpoch {
		t.maxStagedEpoch = stageEp
	}
}

func (t *Table) abortRunCancelEpochLocked(stageEp uint64) {
	if stageEp == 0 {
		return
	}
	t.coldIdxMetaMu.Lock()
	if t.stagedRunCancelEpoch == stageEp {
		t.stagedRunCancelEpoch = 0
	}
	next := make([]EpochRange, 0, len(t.rawColdIdxAborted)+1)
	next = append(next, t.rawColdIdxAborted...)
	next = append(next, EpochRange{From: stageEp, To: stageEp})
	t.rawColdIdxAborted = coalesceEpochRanges(next)
	t.rebuildColdIdxViewLocked()
	t.coldIdxMetaMu.Unlock()
}

func (t *Table) pruneAbortedEpochsUpToLocked(scrubbed []EpochRange, maxEpoch uint64) {
	t.coldIdxMetaMu.Lock()
	// Bump coldPrefetchGen BEFORE subtracting aborted ranges so a prefetched
	// entry read under an old aborted-range view cannot slip past validation.
	t.coldPrefetchGen.Add(1)
	t.rawColdIdxAborted = coalesceEpochRanges(subtractAbortedEpochsUpTo(t.rawColdIdxAborted, scrubbed, maxEpoch))
	t.rebuildColdIdxViewLocked()
	t.coldIdxMetaMu.Unlock()
	t.coldIdxAbortedPruneGen++
}

// noteColdPendingFinKeyMutLocked marks the active mid-key pending-finalize
// scan cursor as mutated only when key matches the exact unfinished logical
// key (EnqueueLSN, GroupID). Unrelated 'f' writes or retirements leave the
// mid-key epoch cursor intact so concurrent traffic cannot reset a scan over a
// deep aborted version stack. Caller locks coldGateMu.
func (t *Table) noteColdPendingFinKeyMutLocked(key ColdPendingFinalizeKey) {
	if t.coldPendingFinCursor.hasCursor &&
		t.coldPendingFinCursor.hasEpochCursor &&
		t.coldPendingFinCursor.afterEnqueueLSN == key.EnqueueLSN &&
		t.coldPendingFinCursor.afterGroupID == key.GroupID {
		t.coldPendingFinCursor.currentKeyMutated = true
	}
}

func (t *Table) putInTransitColdLocked(id queue.ItemKey, item inTransitColdItem) {
	if old, existed := t.inTransitCold[id]; existed {
		if old.Item.GroupID != item.Item.GroupID {
			t.decInTransitGroupLocked(old.Item.GroupID)
			t.inTransitByGroup[item.Item.GroupID]++
		}
	} else {
		t.inTransitByGroup[item.Item.GroupID]++
	}
	t.inTransitCold[id] = item
}

func (t *Table) deleteInTransitColdLocked(id queue.ItemKey) {
	if old, existed := t.inTransitCold[id]; existed {
		delete(t.inTransitCold, id)
		t.decInTransitGroupLocked(old.Item.GroupID)
	}
}

func (t *Table) decInTransitGroupLocked(gid [16]byte) {
	if n := t.inTransitByGroup[gid]; n <= 1 {
		delete(t.inTransitByGroup, gid)
	} else {
		t.inTransitByGroup[gid] = n - 1
	}
}

func (t *Table) clearInTransitColdLocked() {
	clear(t.inTransitCold)
	clear(t.inTransitByGroup)
}

func (t *Table) incApplyQuiesceWaitersLocked() {
	t.applyQuiesceWaiters++
	t.applyQuiesceWaitersAtomic.Store(int32(t.applyQuiesceWaiters))
}

func (t *Table) decApplyQuiesceWaitersLocked() {
	t.applyQuiesceWaiters--
	t.applyQuiesceWaitersAtomic.Store(int32(t.applyQuiesceWaiters))
	if t.applyQuiesceWaiters == 0 {
		t.applyCond.Broadcast()
	}
}

func coalesceEpochRanges(ranges []EpochRange) []EpochRange {
	if len(ranges) == 0 {
		return nil
	}
	valid := make([]EpochRange, 0, len(ranges))
	for _, r := range ranges {
		if r.From == 0 || r.To < r.From {
			continue
		}
		valid = append(valid, r)
	}
	if len(valid) <= 1 {
		return valid
	}
	sort.Slice(valid, func(i, j int) bool {
		if valid[i].From != valid[j].From {
			return valid[i].From < valid[j].From
		}
		return valid[i].To < valid[j].To
	})
	out := valid[:1]
	for i := 1; i < len(valid); i++ {
		r := valid[i]
		last := &out[len(out)-1]
		if last.To == math.MaxUint64 || r.From <= last.To+1 {
			if r.To > last.To {
				last.To = r.To
			}
		} else {
			out = append(out, r)
		}
	}
	return out
}

func (t *Table) setColdIdxAborted(ranges []EpochRange) {
	t.coldIdxMetaMu.Lock()
	t.rawColdIdxAborted = coalesceEpochRanges(ranges)
	t.rebuildColdIdxViewLocked()
	t.coldIdxMetaMu.Unlock()
}

func (t *Table) resetColdScrubLocked() {
	t.coldScrubActive.Store(false)
	t.coldScrubDeferred = false
	t.coldScrubTargetDropLSN = 0
	t.coldScrubMaxEpoch = 0
	t.coldScrubPersistedLSN = 0
	t.coldScrubCursor = ColdIndexScrubCursor{}
	t.coldScrubAborted = nil
	t.coldScrubCkptLivePtrs = nil
	t.coldScrubStartPtrVerSeq = 0
	t.coldScrubStartRunVerSeq = 0
}

func hasAbortedUpTo(aborted []EpochRange, maxEpoch uint64) bool {
	if maxEpoch == 0 {
		return false
	}
	for _, r := range aborted {
		if r.From > 0 && r.From <= r.To && r.From <= maxEpoch {
			return true
		}
	}
	return false
}

// subtractAbortedEpochsUpTo removes from cur every epoch <= maxEpoch that was
// covered by scrubbed, preserving any aborted epochs > maxEpoch or added after
// the scrub pass began.
func subtractAbortedEpochsUpTo(cur, scrubbed []EpochRange, maxEpoch uint64) []EpochRange {
	if len(cur) == 0 || len(scrubbed) == 0 || maxEpoch == 0 {
		return cur
	}
	var done []EpochRange
	for _, r := range scrubbed {
		if r.From == 0 || r.To < r.From || r.From > maxEpoch {
			continue
		}
		to := r.To
		if to > maxEpoch {
			to = maxEpoch
		}
		done = append(done, EpochRange{From: r.From, To: to})
	}
	done = coalesceEpochRanges(done)
	if len(done) == 0 {
		return cur
	}
	normCur := coalesceEpochRanges(cur)
	var out []EpochRange
	di := 0
	for _, r := range normCur {
		from, to := r.From, r.To
		for di < len(done) && done[di].To < from {
			di++
		}
		exhausted := false
		for j := di; j < len(done) && done[j].From <= to; j++ {
			d := done[j]
			if d.From > from {
				out = append(out, EpochRange{From: from, To: d.From - 1})
			}
			if d.To >= to {
				exhausted = true
				break
			}
			from = d.To + 1
		}
		if !exhausted && from <= to {
			out = append(out, EpochRange{From: from, To: to})
		}
	}
	return out
}

// isColdIdxEntryRetired reports whether a ColdIndex entry has already been
// consumed from coldqueue and queued in pendingIdxDeletes awaiting the next
// durable checkpoint cut. Uses a lock-free fast path when no deletes are pending.
func (t *Table) isColdIdxEntryRetired(key queue.ItemKey, spillEpoch, mutLSN uint64) bool {
	if !t.hasPendingIdxDeletes.Load() {
		return false
	}
	t.pendingIdxRetiredMu.RLock()
	masks := t.pendingIdxRetired[key].masks
	for _, m := range masks {
		if spillEpoch <= m.upToEpoch && (m.maxMutLSN == 0 || mutLSN <= m.maxMutLSN) {
			t.pendingIdxRetiredMu.RUnlock()
			return true
		}
	}
	t.pendingIdxRetiredMu.RUnlock()
	return false
}

// errTransientColdIdxRead tags transient ColdIndex read errors surfaced during
// Apply (e.g. lookupLiveColdItemErr -> coldIdx.GetItem) so runApplierStep
// retries with backoff rather than immediately fencing/killing the shard.
var errTransientColdIdxRead = errors.New("queue: transient cold index read error")

// lookupLiveColdItemErr queries ColdIndex for itemKey (only when coldItemCount > 0)
// and filters through pendingIdxRetired, pointerRegistry (falling back to
// ColdIndex 'h' for evicted pointers), and leaf-locked tombstones +
// coldSuperseded, surfacing any ColdIndex storage error.
// the caller must not own cmu, st.mu, or trackerMu.
func (t *Table) lookupLiveColdItemErr(itemKey queue.ItemKey) (ColdIndexEntry, queue.PointerKey, bool, error) {
	if t.coldIdx == nil || t.coldItemCount.Load() <= 0 {
		return ColdIndexEntry{}, queue.PointerKey{}, false, nil
	}
	// a scrub can remove the old location after a checkpoint commits
	// the new one.  retry if that checkpoint passed this reader's view.
	for {
		maxValid, aborted := t.coldIdxReadState()
		ent, ptr, found, err := t.lookupLiveColdItemErrAt(itemKey, maxValid, aborted)
		if err != nil || maxValid >= t.committedSpillEpoch.Load() {
			return ent, ptr, found, err
		}
	}
}

func (t *Table) lookupLiveColdItemErrAt(itemKey queue.ItemKey, maxValid uint64, aborted []EpochRange) (ColdIndexEntry, queue.PointerKey, bool, error) {
	if t.coldIdx == nil || t.coldItemCount.Load() <= 0 || !t.coldItemBloomMayContain(itemKey) {
		return ColdIndexEntry{}, queue.PointerKey{}, false, nil
	}
	ent, found, err := t.coldIdx.GetItem(itemKey, maxValid, aborted)
	if err != nil {
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return ColdIndexEntry{}, queue.PointerKey{}, false, nil
		}
		if errors.Is(err, ErrColdIndexClosed) {
			return ColdIndexEntry{}, queue.PointerKey{}, false, err
		}
		if isFatalColdStorageErr(err) {
			t.recordColdIdxFatalErr(err)
			return ColdIndexEntry{}, queue.PointerKey{}, false, err
		}
		if isCallerValidationColdIdxErr(err) {
			return ColdIndexEntry{}, queue.PointerKey{}, false, err
		}
		t.recordColdIdxErr(err)
		return ColdIndexEntry{}, queue.PointerKey{}, false, fmt.Errorf("%w: %w", errTransientColdIdxRead, err)
	}
	if !found {
		return ColdIndexEntry{}, queue.PointerKey{}, false, nil
	}
	if t.isColdIdxEntryRetired(ent.ItemIDHash, ent.SpillEpoch, ent.MutLSN) {
		return ColdIndexEntry{}, queue.PointerKey{}, false, nil
	}
	ptr, hasPtr, pErr := t.resolvePointerKeyAt(ent.PointerHash, maxValid, aborted)
	if pErr != nil {
		return ColdIndexEntry{}, queue.PointerKey{}, false, pErr
	}
	if !hasPtr {
		return ColdIndexEntry{}, queue.PointerKey{}, false, nil
	}
	if t.tombstones.IsColdItemDead(ptr.Scope.L4, ent.PointerHash, ent.GroupID, ent.ItemIDHash, ent.EnqueueLSN, ent.MutLSN) {
		return ColdIndexEntry{}, queue.PointerKey{}, false, nil
	}
	return ent, ptr, true, nil
}

// lookupLiveColdItem queries ColdIndex for itemKey (only when coldItemCount > 0)
// and filters through pendingIdxRetired, pointerRegistry, and leaf-locked
// tombstones + coldSuperseded.
func (t *Table) lookupLiveColdItem(itemKey queue.ItemKey) (ColdIndexEntry, queue.PointerKey, bool) {
	ent, ptr, ok, _ := t.lookupLiveColdItemErr(itemKey)
	return ent, ptr, ok
}

func dedupColdIndexDeleteKeys(keys []ColdIndexDeleteKey) []ColdIndexDeleteKey {
	if len(keys) <= 1 {
		return append([]ColdIndexDeleteKey(nil), keys...)
	}
	type deleteGroupItemKey struct {
		gid [16]byte
		id  queue.ItemKey
	}
	byKey := make(map[deleteGroupItemKey]int, len(keys))
	out := make([]ColdIndexDeleteKey, 0, len(keys))
	for _, k := range keys {
		dk := deleteGroupItemKey{gid: k.GroupID, id: k.ItemIDHash}
		if idx, dup := byKey[dk]; dup {
			cur := &out[idx]
			if cur.MaxMutLSN == 0 || k.MaxMutLSN == 0 {
				cur.MaxMutLSN = 0
			} else if k.MaxMutLSN > cur.MaxMutLSN {
				cur.MaxMutLSN = k.MaxMutLSN
			}
		} else {
			byKey[dk] = len(out)
			out = append(out, k)
		}
	}
	return out
}

// recordPendingIdxDeleteBatchLocked registers already-written MVCC retirement
// markers (at retireEpoch) for in-memory read masking and post-checkpoint
// physical key purging. Caller locks coldGateMu.
func (t *Table) recordPendingIdxDeleteBatchLocked(retireEpoch uint64, keys []ColdIndexDeleteKey, shallowKeys []ShallowFIFOKey) {
	if len(keys) == 0 && len(shallowKeys) == 0 {
		return
	}
	cpKeys := dedupColdIndexDeleteKeys(keys)
	var cpShallow []ShallowFIFOKey
	if len(shallowKeys) > 0 {
		cpShallow = append([]ShallowFIFOKey(nil), shallowKeys...)
	}
	t.maskPendingIdxKeysLocked(retireEpoch, cpKeys)
	t.appendPendingIdxDeletesLocked(pendingIdxDeleteBatch{
		upToEpoch:   retireEpoch,
		keys:        cpKeys,
		shallowKeys: cpShallow,
	})
}

// recordPendingReadyIdxDeletesLocked queues retired 's' and 'r' ready-index
// keys for physical deletion once checkpoint cut >= retireEpoch is durable.
// Caller locks coldGateMu.
func (t *Table) recordPendingReadyIdxDeletesLocked(retireEpoch uint64, readyPtrKeys []ColdReadyPtrKey, readyScopeKeys []ColdReadyScopeKey) {
	if len(readyPtrKeys) == 0 && len(readyScopeKeys) == 0 {
		return
	}
	var cpPtrs []ColdReadyPtrKey
	if len(readyPtrKeys) > 0 {
		cpPtrs = append([]ColdReadyPtrKey(nil), readyPtrKeys...)
	}
	var cpScopes []ColdReadyScopeKey
	if len(readyScopeKeys) > 0 {
		cpScopes = append([]ColdReadyScopeKey(nil), readyScopeKeys...)
	}
	t.appendPendingIdxDeletesLocked(pendingIdxDeleteBatch{
		upToEpoch:      retireEpoch,
		readyPtrKeys:   cpPtrs,
		readyScopeKeys: cpScopes,
	})
}

// queuePendingIdxDeletesLocked writes MVCC-epoch delete markers into ColdIndex
// at retireEpoch = currentSpillEpoch+1 (flushed durably BEFORE the next 0x13
// checkpoint commit, and ignored via abortedEpochs on crashes before that
// checkpoint), schedules physical purge in pendingIdxDeletes after checkpoint
// commit, and advances currentSpillEpoch to retireEpoch+1 so subsequent
// re-spills sort strictly ahead of the delete marker. Caller locks coldGateMu.
func (t *Table) queuePendingIdxDeletesLocked(keys []ColdIndexDeleteKey) {
	if t.coldIdx == nil || len(keys) == 0 {
		return
	}
	retireEpoch := t.allocStagedEpochLocked()
	cp := dedupColdIndexDeleteKeys(keys)
	if err := t.coldIdx.MarkDeleted(retireEpoch, cp); err != nil {
		t.recordColdIdxFatalErr(err)
	}
	t.recordPendingIdxDeleteBatchLocked(retireEpoch, cp, nil)
	nextEp := t.allocStagedEpochLocked()
	t.setCurrentSpillEpoch(nextEp)
}

// reconcileColdIndexOnOpenLocked aligns currentSpillEpoch and abortedEpochs
// with ColdIndex.MaxWrittenEpoch() on open/restore so uncommitted pre-crash
// spill epochs are permanently invisible. Caller locks coldGateMu (or owns Table exclusively).
func (t *Table) reconcileColdIndexOnOpenLocked(committedEpoch uint64, savedAborted []EpochRange) {
	t.resetPendingIdxDeletesLocked()
	t.coldPendingFinCursor = coldPendingFinalizeScanCursor{}
	t.coldIdxAbortedPruneGen++
	t.dramFinMaterializeStreak.Store(0)
	t.pendingFinSpillCursorGID = [16]byte{}
	t.pendingFinSpillHasCursor = false
	t.resetColdScrubLocked()
	t.pendingHintWrites = 0
	t.committedSpillEpoch.Store(committedEpoch)

	if t.coldIdx != nil && committedEpoch > 0 {
		// the delete queue was only in memory.  without a scrub, the records it
		// contained stay on disk.
		t.coldPtrVersionWriteSeq.Add(coldPtrVersionScrubThreshold)
	}

	var aborted []EpochRange
	if len(savedAborted) > 0 {
		aborted = append(aborted, savedAborted...)
	}
	var nextEpoch uint64
	if t.coldIdx != nil {
		maxWritten := t.coldIdx.MaxWrittenEpoch()
		if maxWritten > committedEpoch {
			aborted = append(aborted, EpochRange{From: committedEpoch + 1, To: maxWritten})
		}
		nextEpoch = max(committedEpoch, maxWritten) + 1
	} else {
		nextEpoch = committedEpoch + 1
	}
	if nextEpoch == 0 {
		nextEpoch = 1
	}
	t.coldIdxMetaMu.Lock()
	t.stagedRunCancelEpoch = 0
	t.currentSpillEpoch.Store(nextEpoch)
	t.rawColdIdxAborted = coalesceEpochRanges(aborted)
	t.rebuildColdIdxViewLocked()
	t.coldIdxMetaMu.Unlock()
	t.maxStagedEpoch = nextEpoch
}

func (t *Table) raiseUnscrubbedDropLSN(lsn uint64) {
	for {
		cur := t.unscrubbedDropLSN.Load()
		if lsn <= cur || t.unscrubbedDropLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (t *Table) raiseMaxStagedParkLSN(lsn uint64) {
	for {
		cur := t.maxStagedParkLSN.Load()
		if lsn <= cur || t.maxStagedParkLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (t *Table) raiseMaxReplicatedClaimLSN(lsn uint64) {
	for {
		cur := t.maxReplicatedClaimLSN.Load()
		if lsn <= cur || t.maxReplicatedClaimLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (t *Table) clearPendingAboveLSN(lsn uint64) {
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		// an entry with no LSN belongs to a stage that has not reached the WAL.
		// it stages after the truncate, and its owner removes the entry if the
		// stage fails.  without the entry, reconcile can drop the count of the
		// job and a duplicate enqueue is not seen.
		for id, pe := range st.pendingEnqueues {
			if l := pe.lsn.Load(); l > lsn && l != unassignedPendingLSN {
				delete(st.pendingEnqueues, id)
			}
		}
		for id, ref := range st.pendingClaims {
			if l := ref.lsn.Load(); l > lsn && l != unassignedPendingLSN {
				delete(st.pendingClaims, id)
			}
		}
		for ptr, ref := range st.pendingSeqClaim {
			if l := ref.lsn.Load(); l > lsn && l != unassignedPendingLSN {
				delete(st.pendingSeqClaim, ptr)
			}
		}
		st.mu.Unlock()
	}
}

type readyExternalNotifier interface {
	NotifyExternalReady()
}

type readyPriorityNotifier interface {
	OnScopePriorityChanged(level uint8, scopeID [16]byte, ptr queue.PointerKey)
}

func (t *Table) notifyExternalReady() {
	if t.observer == nil {
		return
	}
	if n, ok := t.observer.(readyExternalNotifier); ok {
		n.NotifyExternalReady()
	}
}

func (t *Table) notifyScopePriorityChanged(level uint8, scopeID [16]byte, ptr queue.PointerKey) {
	if t.observer == nil {
		return
	}
	if n, ok := t.observer.(readyPriorityNotifier); ok {
		n.OnScopePriorityChanged(level, scopeID, ptr)
	}
}

func (t *Table) recordUnhydratedAwaitingTransitionLocked(ps *pointerState, wasAwaiting bool, events *[]queue.ReadyEvent) bool {
	if ps == nil || ps.coldMetaLoaded || t.canBeReadyLocked(ps) {
		return false
	}
	nowAwaiting := ps.awaitingConfirmLocked()
	if wasAwaiting == nowAwaiting {
		return false
	}
	seq := t.readyGen.Add(1)
	ps.readyEventSeq = seq
	if !ps.parked && !t.scopeCtrl.IsPointerPaused(ps.ptr) {
		if _, isEventObs := t.observer.(queue.ReadyEventObserver); isEventObs {
			var leaseUntil int64
			if nowAwaiting {
				leaseUntil = ps.provisionalLeaseUntilMS
			}
			*events = append(*events, queue.ReadyEvent{
				Kind:                    queue.ReadyEventReady,
				Pointer:                 ps.ptr,
				MinAtMS:                 math.MaxInt64,
				Count:                   t.unreservedBacklogLocked(ps),
				Priority:                t.scopeCtrl.ResolvePriority(ps.ptr),
				ProvisionalCount:        ps.provisionalCount,
				AwaitingConfirm:         nowAwaiting,
				ProvisionalLeaseUntilMS: leaseUntil,
				IsDelta:                 true,
				EventSeq:                seq,
			})
		}
	}
	return wasAwaiting && !nowAwaiting
}

func (t *Table) updatePointerReadinessLocked(ps *pointerState, events *[]queue.ReadyEvent) {
	st := t.stripeOf(ps.ptr)
	// ps.isReady and st.readyList track pointer-local readiness, independent of
	// ancestor scope pauses so PauseScope/UnpauseScope execute in strict O(1).
	if ps.parked {
		if ps.isReady {
			ps.isReady = false
			ps.lastReadyAwaiting = false
			ps.lastReadyLeaseUntilMS = 0
			st.removeReadyLocked(ps.ptr)
			t.readyPointerCount.Add(-1)
			ps.readyEventSeq = t.readyGen.Add(1)
		}
		return
	}
	if t.canBeReadyLocked(ps) {
		if minAt, hasMin := t.minUnreservedHotOrColdAtMSLocked(ps); hasMin {
			awaiting := ps.awaitingConfirmLocked()
			var leaseUntil int64
			if awaiting {
				leaseUntil = ps.provisionalLeaseUntilMS
			}
			isDelta := !ps.coldMetaLoaded
			if !ps.isReady {
				ps.isReady = true
				ps.lastReadyMinAt = minAt
				ps.lastReadyAwaiting = awaiting
				ps.lastReadyLeaseUntilMS = leaseUntil
				st.addReadyLocked(ps.ptr)
				t.readyPointerCount.Add(1)
				seq := t.readyGen.Add(1)
				ps.readyEventSeq = seq
				if t.observer != nil && !t.scopeCtrl.IsPointerPaused(ps.ptr) {
					*events = append(*events, queue.ReadyEvent{
						Kind:                    queue.ReadyEventReady,
						Pointer:                 ps.ptr,
						MinAtMS:                 minAt,
						Count:                   t.unreservedBacklogLocked(ps),
						Priority:                t.scopeCtrl.ResolvePriority(ps.ptr),
						ProvisionalCount:        ps.provisionalCount,
						AwaitingConfirm:         awaiting,
						ProvisionalLeaseUntilMS: leaseUntil,
						IsDelta:                 isDelta,
						EventSeq:                seq,
					})
				}
			} else if minAt != ps.lastReadyMinAt || awaiting != ps.lastReadyAwaiting || leaseUntil != ps.lastReadyLeaseUntilMS {
				ps.lastReadyMinAt = minAt
				ps.lastReadyAwaiting = awaiting
				ps.lastReadyLeaseUntilMS = leaseUntil
				seq := t.readyGen.Add(1)
				ps.readyEventSeq = seq
				if t.observer != nil && !t.scopeCtrl.IsPointerPaused(ps.ptr) {
					*events = append(*events, queue.ReadyEvent{
						Kind:                    queue.ReadyEventReady,
						Pointer:                 ps.ptr,
						MinAtMS:                 minAt,
						Count:                   t.unreservedBacklogLocked(ps),
						Priority:                t.scopeCtrl.ResolvePriority(ps.ptr),
						ProvisionalCount:        ps.provisionalCount,
						AwaitingConfirm:         awaiting,
						ProvisionalLeaseUntilMS: leaseUntil,
						IsDelta:                 isDelta,
						EventSeq:                seq,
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
		st.removeReadyLocked(ps.ptr)
		t.readyPointerCount.Add(-1)
		seq := t.readyGen.Add(1)
		ps.readyEventSeq = seq
		// Never emit ReadyEventEmpty for an unhydrated delta: its evicted cold
		// base in 's'/'r' may still contain ready items.
		if t.observer != nil && ps.coldMetaLoaded {
			*events = append(*events, queue.ReadyEvent{
				Kind:     queue.ReadyEventEmpty,
				Pointer:  ps.ptr,
				EventSeq: seq,
			})
		}
	}
}

func (t *Table) emitEvents(events []queue.ReadyEvent) {
	if t.observer == nil || len(events) == 0 {
		return
	}
	if evo, ok := t.observer.(queue.ReadyEventObserver); ok {
		for _, ev := range events {
			evo.OnReadyEvent(ev)
		}
		return
	}
	for _, ev := range events {
		switch ev.Kind {
		case queue.ReadyEventReady:
			t.observer.OnPointerReady(ev.Pointer, ev.MinAtMS, ev.Count)
		case queue.ReadyEventEmpty:
			t.observer.OnPointerEmpty(ev.Pointer)
		case queue.ReadyEventParked:
			t.observer.OnPointerParked(ev.Pointer, ev.WakeAtMS)
		}
	}
}

// Close releases all off-heap mmap arenas, tracker tables, and tombstone tables.
func (t *Table) Close() error {
	if !t.closed.CompareAndSwap(false, true) {
		return nil
	}
	// a checkpoint writes its 0x13 with coldGateMu unlocked and keeps reclaimMu
	// locked until its commit.  without this, the 0x13 can land after Close.
	t.reclaimMu.Lock()
	defer t.reclaimMu.Unlock()
	if t.asyncSpill != nil {
		t.asyncSpill.beginStop()
	}
	if t.followerPrefetch != nil {
		t.followerPrefetch.beginStop()
	}
	// Quiesce any in-flight drainCommittedLocked strictly OFF coldGateMu so an
	// apply retry that needs coldGateMu to resume can observe closed and exit
	// without deadlocking, while applyQuiesceWaiters blocks new drains.
	t.cmu.Lock()
	t.incApplyQuiesceWaitersLocked()
	t.applyCond.Broadcast()
	for t.applyDraining {
		t.applyCond.Wait()
	}
	t.cmu.Unlock()

	// Wait for the async cold spill and follower prefetch workers to exit
	// strictly OFF coldGateMu / cmu so any in-flight background work finishes
	// cleanly before teardown closes cold index and off-heap arenas.
	if t.asyncSpill != nil {
		t.asyncSpill.waitStopped()
	}
	if t.followerPrefetch != nil {
		t.followerPrefetch.waitStopped()
	}

	// Acquire coldGateMu -> cmu so any in-flight off-cmu spill/refill and
	// off-gate cold index deletes complete before teardown.
	t.coldGateMu.Lock()
	t.idxDeleteDraining++
	t.waitIdxDeletesQuiescedLocked()
	t.idxDeleteDraining--
	t.cmu.Lock()
	t.qmu.Lock()
	t.omu.Lock()
	r := t.overlayHead
	t.overlayHead = nil
	t.overlayTail = nil
	t.omu.Unlock()
	t.qmu.Unlock()
	for r != nil {
		next := r.next
		r.next = nil
		t.releaseOverlayReserved(r)
		t.releaseOverlayRec(r)
		r = next
	}
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		st.ptrs = make(map[queue.PointerKey]*pointerState)
		st.ptrPeak = 0
		st.clearLRULocked()
		st.clearReadyLocked()
		clear(st.coldDirtyPtrs)
		st.coldDirtyGen++
		st.mu.Unlock()
	}
	t.setPartialApplyLSNLocked(0)
	t.applyTrackAsyncSpill = false
	t.applyAsyncSpillPtrs = nil
	t.pendingColdOps = nil
	t.hasPendingColdOps.Store(false)
	t.resetPendingIdxDeletesLocked()
	t.coldPendingFinCursor = coldPendingFinalizeScanCursor{}
	t.coldIdxAbortedPruneGen++
	t.dramFinMaterializeStreak.Store(0)
	t.pendingFinSpillCursorGID = [16]byte{}
	t.pendingFinSpillHasCursor = false
	t.stormPromotedInFlight = nil
	t.ckptLiveColdPtrs = nil
	t.ckptColdItemCount = 0
	t.ckptEvictedRunCount = 0
	t.ckptEvictedPendingFinCount = 0
	t.evictedRunCount.Store(0)
	t.evictedPendingFinCount.Store(0)
	t.coldIdxMetaMu.Lock()
	t.stagedRunCancelEpoch = 0
	t.rebuildColdIdxViewLocked()
	t.coldIdxMetaMu.Unlock()
	t.evictedCancelMu.Lock()
	t.evictedCancelPending = nil
	t.evictedCancelMu.Unlock()
	t.coldEvictedPtrCount.Store(0)
	t.evictedSeqPtrCount.Store(0)
	t.evictedSeqMayExist.Store(false)
	t.evictedColdItemCount.Store(0)
	t.evictedColdWheelCount.Store(0)
	t.evictedReadyPtrCount.Store(0)
	t.evictedShallowPtrCount.Store(0)
	t.evictedShallowItemCount.Store(0)
	t.unhydratedDeltaCount.Store(0)
	t.pendingEvictedWheelDecs = nil
	t.pendingWheelDecCount.Store(0)
	t.pendingEvictedFIFODecs = nil
	t.pendingFIFODecCount.Store(0)
	t.setEvictedShallowTombSafeLSNLocked(0)
	t.resetEvictedShallowSweepLocked()
	t.resetColdScrubLocked()
	t.resetColdBloomsOnCloseLocked()
	t.decApplyQuiesceWaitersLocked()
	t.applyCond.Broadcast()
	t.cmu.Unlock()
	t.coldGateMu.Unlock()

	t.pendingFinalizes.Clear()
	t.seenRing.Clear()
	t.prov.Clear()
	t.scopeCtrl.Clear()
	t.ptrReg.Clear()
	e1 := t.arena.Close()
	t.trackerMu.Lock()
	t.clearInTransitColdLocked()
	e2 := t.tracker.Close()
	t.trackerMu.Unlock()
	e3 := t.tombstones.Close()
	var e4 error
	if t.ownsColdIdx && t.coldIdx != nil {
		e4 = t.coldIdx.Close()
	}
	if e1 != nil {
		return e1
	}
	if e2 != nil {
		return e2
	}
	if e3 != nil {
		return e3
	}
	return e4
}

// ClearVolatileProvisionals drops every primary-local volatile provisional
// reservation and rotates the volatile term tag (using newTerm when non-zero).
// Called on shard fence, promotion/unfence, snapshot wipe/reset, and close so
// stale primary tokens never block or collide with a new primary term.
func (t *Table) ClearVolatileProvisionals(newTerm uint64) {
	if t == nil || t.prov == nil {
		return
	}
	t.prov.SetTerm(newTerm)
	if t.prov.Len() == 0 {
		return
	}
	ptrs := t.prov.ListPointers()
	for _, ptr := range ptrs {
		var events []queue.ReadyEvent
		var notifyExternal bool
		st := t.stripeOf(ptr)
		st.mu.Lock()
		removed := t.prov.DeletePointer(ptr)
		ps := st.ptrs[ptr]
		if len(removed) > 0 && ps != nil {
			wasAwaiting := ps.awaitingConfirmLocked()
			ps.provisionalCount = 0
			ps.provisionalLeaseUntilMS = 0
			ps.resetProvisionalWindowLocked()
			if t.recordUnhydratedAwaitingTransitionLocked(ps, wasAwaiting, &events) {
				notifyExternal = true
			} else if !ps.coldMetaLoaded && wasAwaiting && !ps.awaitingConfirmLocked() {
				ps.readyEventSeq = t.readyGen.Add(1)
				notifyExternal = true
			}
			t.updatePointerReadinessLocked(ps, &events)
			t.maybePrunePointerLocked(st, ps)
		}
		st.mu.Unlock()
		t.emitEvents(events)
		if notifyExternal {
			t.notifyExternalReady()
		}
	}
}

// ReleaseVolatileTokens drops the exact (ItemIDHash, LeaseToken) volatile
// reservations on ptr in DRAM (0 WAL). Used when a post-claim primary read
// recheck fails so stale reservations do not linger if this node re-promotes.
func (t *Table) ReleaseVolatileTokens(ptr queue.PointerKey, items []queue.ClaimedItem) {
	if t == nil || t.prov == nil || len(items) == 0 {
		return
	}
	var events []queue.ReadyEvent
	var notifyExternal bool
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	var wasAwaiting bool
	if ps != nil {
		wasAwaiting = ps.awaitingConfirmLocked()
	}
	releasedAny := false
	for _, it := range items {
		if _, deleted := t.prov.DeleteIfToken(it.ItemIDHash, it.LeaseToken); deleted {
			releasedAny = true
			if ps != nil {
				ps.decProvisionalLocked()
			}
		}
	}
	if releasedAny && ps != nil {
		if ps.provisionalCount > 0 {
			ps.provisionalLeaseUntilMS = t.prov.MaxExpiryForPointer(ptr)
		}
		if t.recordUnhydratedAwaitingTransitionLocked(ps, wasAwaiting, &events) {
			notifyExternal = true
		} else if !ps.coldMetaLoaded && wasAwaiting && !ps.awaitingConfirmLocked() {
			ps.readyEventSeq = t.readyGen.Add(1)
			notifyExternal = true
		}
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
	}
	st.mu.Unlock()
	t.emitEvents(events)
	if notifyExternal {
		t.notifyExternalReady()
	}
}

// ResolveScopePriority returns the strict per-tier dispatch priority for
// (level, scope) without downward leaf leakage (L1 checks L1 only; L2 checks
// L2->L1; L3 checks L3->L2->L1; L4 checks L4->L3->L2->L1).
func (t *Table) ResolveScopePriority(level uint8, scope queue.ScopePath) uint16 {
	return t.scopeCtrl.ResolveScopePriority(level, scope)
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
