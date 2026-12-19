package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// run tracker anomaly kinds.  every replica finds each of them at the same
// LSN, so they are counted and repaired, and do not mark the shard unhealthy.
const (
	// RunTrackerAnomalyDuplicateFinalize is an F insert for a run whose F is
	// already in the hot window.
	RunTrackerAnomalyDuplicateFinalize uint8 = 1
	// RunTrackerAnomalyCrossRunAdd is a job counted under one run that was
	// added to another run.
	RunTrackerAnomalyCrossRunAdd uint8 = 2
	// RunTrackerAnomalyPreallocMiss is an F that apply enqueued with no arena
	// chunk allocated before the op changed state.
	RunTrackerAnomalyPreallocMiss uint8 = 3

	runTrackerAnomalyKindCount = 4
)

// RunTrackerAnomalyKinds lists every anomaly kind, for metric labels.
var RunTrackerAnomalyKinds = []uint8{
	RunTrackerAnomalyDuplicateFinalize,
	RunTrackerAnomalyCrossRunAdd,
	RunTrackerAnomalyPreallocMiss,
}

// ReconcileKinds lists every OpReconcileRun repair kind, for metric labels.
var ReconcileKinds = []uint8{
	ReconcileKindEnqueueFinalize,
	ReconcileKindRearm,
	ReconcileKindDropMissing,
	ReconcileKindRetrackFinalize,
	ReconcileKindAddMissing,
}

func runTrackerAnomalyName(kind uint8) string {
	switch kind {
	case RunTrackerAnomalyDuplicateFinalize:
		return "duplicate_finalize"
	case RunTrackerAnomalyCrossRunAdd:
		return "cross_run_add"
	case RunTrackerAnomalyPreallocMiss:
		return "prealloc_miss"
	default:
		return "unknown"
	}
}

// RunTrackerAnomalyName returns the metric label of an anomaly kind.
func RunTrackerAnomalyName(kind uint8) string {
	return runTrackerAnomalyName(kind)
}

// ReconcileKindName returns the metric label of an OpReconcileRun repair kind.
func ReconcileKindName(kind uint8) string {
	switch kind {
	case ReconcileKindEnqueueFinalize:
		return "enqueue_finalize"
	case ReconcileKindRearm:
		return "rearm"
	case ReconcileKindDropMissing:
		return "drop_missing"
	case ReconcileKindRetrackFinalize:
		return "retrack_finalize"
	case ReconcileKindAddMissing:
		return "add_missing"
	default:
		return "unknown"
	}
}

const (
	defaultReconcileMaxRuns        = 256
	defaultReconcileMaxItems       = 4096
	defaultReconcileMaxRepairs     = 32
	defaultReconcileStripesPerPass = 32

	// reconcileIntervalMS is the least time between two reconcile passes that
	// ReconcileRunTrackerTick runs.
	reconcileIntervalMS = 1000
	// trackerDigestIntervalMS is the least time between two OpTrackerDigest
	// records that ReconcileRunTrackerTick stages.
	trackerDigestIntervalMS = 10_000
	// maxUndercountSuspects is the most runs that InspectTrackedRun queues for
	// the next reconcile pass.
	maxUndercountSuspects = 1024
)

// reconcileState contains the run tracker anomaly and repair counters and the
// cursors of the reconcile pass.  the counters are not in the checkpoint.
type reconcileState struct {
	anomalies [runTrackerAnomalyKindCount]atomic.Uint64
	// repairs counts applied OpReconcileRun records that changed state, by
	// kind.  every replica counts them.
	repairs [reconcileKindCount]atomic.Uint64
	// found counts the problems that the reconcile pass on this replica found,
	// by the repair kind that it staged.
	found            [reconcileKindCount]atomic.Uint64
	digestChecks     atomic.Uint64
	digestMismatches atomic.Uint64
	// undercounts counts the InspectTrackedRun calls that found live jobs the
	// run tracker does not count.
	undercounts atomic.Uint64

	// suspects contains the runs, with their L4, that InspectTrackedRun found
	// undercounted.  the next reconcile pass checks them first.
	suspectMu sync.Mutex
	suspects  map[[16]byte][16]byte

	// queuedFinalize and oldestQueuedFinalizeAtMS are the result of the last
	// full scan of the finalize pointers.  scanDone is false until the first
	// full scan finishes.
	queuedFinalize           atomic.Int64
	oldestQueuedFinalizeAtMS atomic.Int64
	scanDone                 atomic.Bool

	// mu serializes reconcile passes.  a pass uses TryLock, so it never waits.
	mu                    sync.Mutex
	runCursor             uint32
	stripeCursor          int
	pendingFinCursor      [16]byte
	hasPendingFinCursor   bool
	coldRunHasCursor      bool
	coldRunAfterGID       [16]byte
	coldRunHasEpochCursor bool
	coldRunBeforeEpoch    uint64
	coldRunCursorMaxValid uint64
	coldRunCursorAborted  []EpochRange
	coldFinHasCursor      bool
	coldFinAfterLSN       uint64
	coldFinAfterGID       [16]byte
	coldFinHasEpochCursor bool
	coldFinBeforeEpoch    uint64
	coldFinCursorMaxValid uint64
	coldFinCursorAborted  []EpochRange
	scanCount             int64
	scanOldestMS          int64
	lastPassMS            int64
	lastDigestMS          int64
}

// ReconcileOptions bounds one reconcile pass.  a zero field takes its default.
type ReconcileOptions struct {
	// MaxRuns is the most tracked runs that one pass checks.
	MaxRuns int
	// MaxItems is the most counted jobs that one pass checks.
	MaxItems int
	// MaxRepairs is the most OpReconcileRun records that one pass stages.
	MaxRepairs int
	// StripesPerPass is the number of pointer stripes that one pass scans for
	// finalize jobs.
	StripesPerPass int
}

func (o *ReconcileOptions) withDefaults() ReconcileOptions {
	out := *o
	if out.MaxRuns <= 0 {
		out.MaxRuns = defaultReconcileMaxRuns
	}
	if out.MaxItems <= 0 {
		out.MaxItems = defaultReconcileMaxItems
	}
	if out.MaxRepairs <= 0 {
		out.MaxRepairs = defaultReconcileMaxRepairs
	}
	if out.StripesPerPass <= 0 {
		out.StripesPerPass = defaultReconcileStripesPerPass
	}
	if out.StripesPerPass > queue.StripeCount {
		out.StripesPerPass = queue.StripeCount
	}
	return out
}

// ReconcileStats summarizes one reconcile pass.
type ReconcileStats struct {
	RunsChecked  int
	ItemsChecked int
	// Staged counts the OpReconcileRun records that the pass staged, by kind.
	Staged [reconcileKindCount]int
}

// TotalStaged returns the number of OpReconcileRun records that the pass staged.
func (s ReconcileStats) TotalStaged() int {
	n := 0
	for _, c := range s.Staged {
		n += c
	}
	return n
}

// RunTrackerStats is a point-in-time view of the run tracker for metrics.
type RunTrackerStats struct {
	TrackedRuns         uint64
	FinalizeOnEmptyRuns uint64
	FinalizingRuns      uint64
	PendingFinalizeJobs uint64
	CountedJobs         uint64
	// QueuedFinalizeJobs is the number of finalize jobs in the hot window, L0,
	// or pendingFinalizes at the last full scan, or -1 before the first full scan.
	QueuedFinalizeJobs int64
	// OldestQueuedFinalizeAtMS is the earliest AtMS of those finalize jobs, or
	// 0 when there were none.
	OldestQueuedFinalizeAtMS int64
	Anomalies                [runTrackerAnomalyKindCount]uint64
	Repairs                  [reconcileKindCount]uint64
	Found                    [reconcileKindCount]uint64
	DigestChecks             uint64
	DigestMismatches         uint64
	Undercounts              uint64
}

// RunTrackerStats returns the run tracker gauges and counters across both
// resident DRAM runs and evicted ColdIndex runs/pending finalizes.
func (t *Table) RunTrackerStats() RunTrackerStats {
	var out RunTrackerStats
	t.runs.mu.RLock()
	out.TrackedRuns = uint64(int64(t.runs.runActive) + t.runs.evictedRunCount)
	out.FinalizeOnEmptyRuns = uint64(int64(t.runs.foeCount) + t.runs.evictedRunFOECount)
	out.FinalizingRuns = uint64(int64(t.runs.foeCount-t.runs.unfinalizedCount) + (t.runs.evictedRunFOECount - t.runs.evictedRunUnfinalizedCount))
	out.CountedJobs = uint64(int64(t.runs.itemActive) + t.runs.evictedRunItemCount)
	t.runs.mu.RUnlock()
	out.PendingFinalizeJobs = uint64(t.PendingFinalizeCount())
	if !t.recon.scanDone.Load() {
		out.QueuedFinalizeJobs = -1
	} else {
		out.QueuedFinalizeJobs = t.recon.queuedFinalize.Load()
		out.OldestQueuedFinalizeAtMS = t.recon.oldestQueuedFinalizeAtMS.Load()
	}
	for i := range out.Anomalies {
		out.Anomalies[i] = t.recon.anomalies[i].Load()
	}
	for i := range out.Repairs {
		out.Repairs[i] = t.recon.repairs[i].Load()
		out.Found[i] = t.recon.found[i].Load()
	}
	out.DigestChecks = t.recon.digestChecks.Load()
	out.DigestMismatches = t.recon.digestMismatches.Load()
	out.Undercounts = t.recon.undercounts.Load()
	return out
}

// RunTrackerDigest returns the current run tracker digest (resident + evicted).
// Two replicas that applied the same records return the same value regardless
// of which runs are evicted to ColdIndex. Uses odd/even runOwnerSeq retries
// (falling back to cmu) so concurrent wide cancels or restores never expose an
// intermediate half-applied digest.
func (t *Table) RunTrackerDigest() [2]uint64 {
	for attempt := 0; attempt < maxRunOwnerSeqlockRetries; attempt++ {
		seq1 := t.runOwnerSeq.Load()
		if seq1&1 != 0 {
			runtime.Gosched()
			continue
		}
		t.runs.mu.RLock()
		d := t.runs.totalDigestLocked()
		t.runs.mu.RUnlock()
		if t.runOwnerSeq.Load() == seq1 {
			return d
		}
	}
	t.cmu.Lock()
	t.runs.mu.RLock()
	d := t.runs.totalDigestLocked()
	t.runs.mu.RUnlock()
	t.cmu.Unlock()
	return d
}

// --- run tracker access for reconcile ---

// reconcileRunView is a copy of one tracked run for the reconcile pass.
type reconcileRunView struct {
	GroupID         [16]byte
	Scope           queue.ScopePath
	FinalizeOnEmpty bool
	Finalizing      bool
	NormalJobs      uint32
	Items           []RunTrackerSnapshotItem

	// slot is the runs slab index of the run.
	slot uint32
}

// reconcileBatch copies up to maxRuns tracked runs, and up to maxItems of
// their counted jobs, starting at runs slab index cursor.  it reads at most
// 8*maxRuns slab slots, so the time it locks mu stays bounded.  it returns
// the slab index where the next batch starts.
func (r *runTracker) reconcileBatch(cursor uint32, maxRuns, maxItems int) ([]reconcileRunView, uint32) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := uint32(len(r.runs))
	if n == 0 || r.runActive == 0 {
		return nil, 0
	}
	if cursor >= n {
		cursor = 0
	}
	maxScan := maxRuns * 8
	if maxScan > int(n) {
		maxScan = int(n)
	}
	out := make([]reconcileRunView, 0, min(maxRuns, int(r.runActive)))
	items := 0
	idx := cursor
	for scanned := 0; scanned < maxScan; scanned++ {
		slot := idx
		run := &r.runs[slot]
		if run.inUse {
			budget := maxItems - items
			if budget <= 0 && len(out) > 0 {
				break
			}
			if budget <= 0 {
				budget = 1
			}
			v := reconcileRunView{
				GroupID:         run.GroupID,
				Scope:           r.scopeAt(run.ScopeIdx).Scope,
				FinalizeOnEmpty: run.FinalizeOnEmpty,
				Finalizing:      run.Finalizing,
				NormalJobs:      run.NormalJobs,
				slot:            slot,
			}
			if run.NormalJobs > 0 {
				v.Items = make([]RunTrackerSnapshotItem, 0, min(int(run.NormalJobs), budget))
				for cur := run.HeadItem; cur != 0 && len(v.Items) < budget; cur = r.itemAt(cur).RunNext {
					it := r.itemAt(cur)
					v.Items = append(v.Items, RunTrackerSnapshotItem{
						ItemIDHash:  it.ItemHash,
						PointerHash: r.ptrAt(it.PtrIdx).Hash,
					})
				}
			}
			items += len(v.Items)
			out = append(out, v)
		}
		idx++
		if idx >= n {
			idx = 0
		}
		if len(out) >= maxRuns {
			break
		}
	}
	return out, idx
}

// reconcileRunState returns the current state of run groupID, without its jobs.
func (r *runTracker) reconcileRunState(groupID [16]byte) (reconcileRunView, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rIdx, ok := r.runIdx[groupID]
	if !ok {
		return reconcileRunView{}, false
	}
	run := r.runAt(rIdx)
	return reconcileRunView{
		GroupID:         run.GroupID,
		Scope:           r.scopeAt(run.ScopeIdx).Scope,
		FinalizeOnEmpty: run.FinalizeOnEmpty,
		Finalizing:      run.Finalizing,
		NormalJobs:      run.NormalJobs,
	}, true
}

// countedUnder reports whether itemKey is counted under run groupID.
func (r *runTracker) countedUnder(groupID [16]byte, itemKey queue.ItemKey) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rIdx, ok := r.runIdx[groupID]
	if !ok {
		return false
	}
	iIdx, ok := r.itemToIdx[itemKey]
	return ok && r.itemAt(iIdx).RunIdx == rIdx
}

// isTracked reports whether groupID has a tracked run.
func (r *runTracker) isTracked(groupID [16]byte) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.runIdx[groupID]
	return ok
}

// reconcileDropKeys removes the keys counted under run groupID and runs the
// same steps as OnItemRemoved when the run has no jobs left.  it returns the
// F specs to enqueue and the number of keys it removed.
func (r *runTracker) reconcileDropKeys(groupID [16]byte, keys []queue.ItemKey) ([]FinalizeSpec, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rIdx, ok := r.runIdx[groupID]
	if !ok {
		return nil, 0
	}
	var toFinalize []FinalizeSpec
	removed := 0
	for _, k := range keys {
		iIdx, ok := r.itemToIdx[k]
		if !ok || r.itemAt(iIdx).RunIdx != rIdx {
			continue
		}
		r.unlinkItemFromBothLocked(iIdx, true)
		removed++
		if r.runAt(rIdx).NormalJobs == 0 {
			r.onRunReachedZeroLocked(rIdx, &toFinalize)
			break
		}
	}
	r.compactIfEmptyLocked()
	return toFinalize, removed
}

// reconcileSetFinalizing sets Finalizing on a FinalizeOnEmpty run with no
// counted jobs and returns the spec of its F.
func (r *runTracker) reconcileSetFinalizing(groupID [16]byte) (FinalizeSpec, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rIdx, ok := r.runIdx[groupID]
	if !ok {
		return FinalizeSpec{}, false
	}
	run := r.runAt(rIdx)
	if !run.FinalizeOnEmpty || run.Finalizing || run.NormalJobs != 0 {
		return FinalizeSpec{}, false
	}
	var specs []FinalizeSpec
	r.onRunReachedZeroLocked(rIdx, &specs)
	if len(specs) != 1 {
		return FinalizeSpec{}, false
	}
	return specs[0], true
}

// reconcileRearm clears Finalizing on a run that has counted jobs, so the next
// time the run has no jobs it gets an F.
func (r *runTracker) reconcileRearm(groupID [16]byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rIdx, ok := r.runIdx[groupID]
	if !ok {
		return false
	}
	run := r.runAt(rIdx)
	if !run.Finalizing || !run.FinalizeOnEmpty || run.NormalJobs == 0 {
		return false
	}
	if run.PendingFinalize {
		run.PendingFinalize = false
		if r.pendingFinalizeCount > 0 {
			r.pendingFinalizeCount--
		}
	}
	r.updateRunLocked(rIdx, func(run *trackedRun) {
		run.Finalizing = false
		run.SawEnqueueWhileFinalizing = false
	})
	r.unfinalizedCount++
	return true
}

// reconcileRetrack tracks run groupID as FinalizeOnEmpty and Finalizing with
// no counted jobs.  it changes nothing when the run is already tracked.
func (r *runTracker) reconcileRetrack(groupID [16]byte, scope queue.ScopePath) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.runIdx[groupID]; ok {
		return false
	}
	rIdx := r.allocRunLocked(groupID, scope, true)
	r.updateRunLocked(rIdx, func(run *trackedRun) {
		run.Finalizing = true
	})
	r.unfinalizedCount--
	return true
}

// reconcileAdd is one job that a ReconcileKindAddMissing record counts.
type reconcileAdd struct {
	Key     queue.ItemKey
	PtrHash coldqueue.PointerHash
	Ptr     queue.PointerKey
	HasPtr  bool
}

// notCountedUnder returns the jobs of adds that are not counted under run
// groupID.
func (r *runTracker) notCountedUnder(groupID [16]byte, adds []reconcileAdd) []reconcileAdd {
	if len(adds) == 0 {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	rIdx, tracked := r.runIdx[groupID]
	var out []reconcileAdd
	for _, a := range adds {
		if tracked {
			if iIdx, ok := r.itemToIdx[a.Key]; ok && r.itemAt(iIdx).RunIdx == rIdx {
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

// reconcileAddKeys counts each job of adds under the FinalizeOnEmpty run
// groupID when the run's L4 is l4.  a job counted under another run moves to
// groupID and is reported as a cross-run anomaly.  when the run is
// Finalizing, the F ack re-arms the run or enqueues a new F, and does not end
// the run.  it returns the number of jobs it counted.
func (r *runTracker) reconcileAddKeys(groupID, l4 [16]byte, adds []reconcileAdd) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	rIdx, ok := r.runIdx[groupID]
	if !ok {
		return 0
	}
	run := r.runAt(rIdx)
	if !run.FinalizeOnEmpty || r.scopeAt(run.ScopeIdx).Scope.L4 != l4 {
		return 0
	}
	fKey := queue.FinalizeItemKey(groupID)
	added := 0
	for _, a := range adds {
		if a.Key == fKey {
			continue
		}
		if iIdx, ok := r.itemToIdx[a.Key]; ok && r.itemAt(iIdx).RunIdx == rIdx {
			continue
		}
		if r.addItemLocked(rIdx, a.Key, a.PtrHash) {
			added++
		}
	}
	run = r.runAt(rIdx)
	if added > 0 && run.Finalizing && !run.SawEnqueueWhileFinalizing {
		r.updateRunLocked(rIdx, func(run *trackedRun) {
			run.SawEnqueueWhileFinalizing = true
		})
	}
	return added
}

// --- table presence checks ---

// finalizeInMemory reports whether the F of groupID is in pendingFinalizes,
// InProg, the hot window, L0, or moving between the hot window and cold
// storage.  apply uses it to decide repairs, so it reads no cold storage.
func (t *Table) finalizeInMemory(groupID [16]byte) bool {
	if t.pendingFinalizes.Has(groupID) {
		return true
	}
	return t.finalizeMaterializedInMemory(groupID)
}

// finalizeMaterializedInMemory reports whether the F of groupID is currently
// materialized in InProg, the hot window, L0, or inTransitCold (excluding
// t.pendingFinalizes).
func (t *Table) finalizeMaterializedInMemory(groupID [16]byte) bool {
	key := queue.FinalizeItemKey(groupID)
	if t.inProg.WithEntry(key, func(InProgEntry) {}) {
		return true
	}
	t.trackerMu.Lock()
	ok := t.tracker.HasItem(key)
	if !ok {
		_, ok = t.inTransitCold[key]
	}
	t.trackerMu.Unlock()
	return ok
}

// jobInMemoryLive reports whether the job is in InProg, or is a live job in
// the hot window, L0, or moving between the hot window and cold storage.  a
// job that a tombstone covers is not live.
func (t *Table) jobInMemoryLive(key queue.ItemKey) bool {
	if t.inProg.WithEntry(key, func(InProgEntry) {}) {
		return true
	}
	t.trackerMu.Lock()
	ref, gid, tracked := t.tracker.GetByItem(key)
	var it inTransitColdItem
	var inTransit bool
	if !tracked {
		it, inTransit = t.inTransitCold[key]
	}
	t.trackerMu.Unlock()
	if tracked {
		if !t.tombstones.HasAny() {
			return true
		}
		ptr, ok := t.ptrReg.Lookup(ref.PointerHash)
		if !ok {
			return true
		}
		return !t.tombstones.IsColdItemCanceled(ptr.Scope.L4, ref.PointerHash, gid, key, ref.EnqueueLSN, ref.mutLSN())
	}
	if inTransit {
		return !t.tombstones.IsColdItemDead(it.Pointer.Scope.L4, it.Pointer.PointerHash(), it.Item.GroupID, key, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item))
	}
	return false
}

// jobInMemoryLiveIn reports whether the job is live in memory as a job of
// groupID.  a job with the same key that is live under another run returns
// false.
func (t *Table) jobInMemoryLiveIn(key queue.ItemKey, groupID [16]byte) bool {
	var leasedGID [16]byte
	if t.inProg.WithEntry(key, func(e InProgEntry) { leasedGID = e.GroupID }) {
		return leasedGID == groupID
	}
	t.trackerMu.Lock()
	ref, gid, tracked := t.tracker.GetByItem(key)
	var it inTransitColdItem
	var inTransit bool
	if !tracked {
		it, inTransit = t.inTransitCold[key]
	}
	t.trackerMu.Unlock()
	if tracked {
		if gid != groupID {
			return false
		}
		if !t.tombstones.HasAny() {
			return true
		}
		ptr, ok := t.ptrReg.Lookup(ref.PointerHash)
		if !ok {
			return true
		}
		return !t.tombstones.IsColdItemCanceled(ptr.Scope.L4, ref.PointerHash, gid, key, ref.EnqueueLSN, ref.mutLSN())
	}
	if inTransit {
		return it.Item.GroupID == groupID &&
			!t.tombstones.IsColdItemDead(it.Pointer.Scope.L4, it.Pointer.PointerHash(), it.Item.GroupID, key, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item))
	}
	return false
}

// jobLive reports whether the job is live in memory or in cold storage.  a
// cold index read error is returned, never read as "missing".
//
// KNOWN LIMITATION: this does not check which run owns the job.  if a run
// counts a job that is gone, and another run has a live job with the same
// key, the count stays until that job finishes.  the first run finalizes late.
func (t *Table) jobLive(key queue.ItemKey) (bool, error) {
	if t.jobInMemoryLive(key) {
		return true, nil
	}
	_, _, ok, err := t.lookupLiveColdItemErr(key)
	return ok, err
}

// finalizeLive reports whether the F of groupID is in memory or in cold storage.
func (t *Table) finalizeLive(groupID [16]byte) (bool, error) {
	if t.finalizeInMemory(groupID) {
		return true, nil
	}
	fKey := queue.FinalizeItemKey(groupID)
	if t.coldIdx != nil {
		if _, ok, err := t.lookupColdPendingFinalizeByItemKeyWithSeqlock(fKey); err != nil {
			return false, err
		} else if ok {
			return true, nil
		}
	}
	_, _, ok, err := t.lookupLiveColdItemErr(fKey)
	return ok, err
}

// --- apply ---

func decodeReconcileKeys(payload []byte) []queue.ItemKey {
	n := len(payload) / 16
	if n == 0 {
		return nil
	}
	keys := make([]queue.ItemKey, n)
	for i := range keys {
		copy(keys[i][:], payload[i*16:(i+1)*16])
	}
	return keys
}

func encodeReconcileAdds(adds []reconcileAdd) []byte {
	out := make([]byte, 0, len(adds)*32)
	for i := range adds {
		out = append(out, adds[i].Key[:]...)
		out = append(out, adds[i].PtrHash[:]...)
	}
	return out
}

func decodeReconcileAdds(payload []byte) []reconcileAdd {
	out := make([]reconcileAdd, len(payload)/32)
	for i := range out {
		copy(out[i].Key[:], payload[i*32:i*32+16])
		copy(out[i].PtrHash[:], payload[i*32+16:(i+1)*32])
	}
	return out
}

func encodeReconcileKeys(keys []queue.ItemKey) []byte {
	out := make([]byte, 0, len(keys)*16)
	for i := range keys {
		out = append(out, keys[i][:]...)
	}
	return out
}

// applyReconcileRunLocked applies one OpReconcileRun record.  it checks the
// condition again under cmu, so a record that a later op made stale changes
// nothing.  it reads cold storage only through coldCache, which apply fills
// before it locks cmu.  the caller locks cmu.
func (t *Table) applyReconcileRunLocked(lsn uint64, m *Mutation, coldCache *applyColdCache) error {
	nowMS := m.NowMS
	if nowMS <= 0 {
		nowMS = t.lastAppliedNowMS.Load()
	}
	changed := false
	switch m.ReconcileKind {
	case ReconcileKindEnqueueFinalize:
		v, ok := t.runs.reconcileRunState(m.GroupID)
		if !ok || !v.FinalizeOnEmpty || v.NormalJobs != 0 || t.finalizeInMemory(m.GroupID) {
			return nil
		}
		spec := FinalizeSpec{
			GroupID: v.GroupID,
			Scope:   v.Scope,
		}
		if v.Finalizing {
			t.commitFinalizeSpecsLocked(lsn, nowMS, []FinalizeSpec{spec})
		} else {
			got, ok := t.runs.reconcileSetFinalizing(m.GroupID)
			if !ok {
				return nil
			}
			t.commitFinalizeSpecsLocked(lsn, nowMS, []FinalizeSpec{got})
		}
		changed = true

	case ReconcileKindRearm:
		v, ok := t.runs.reconcileRunState(m.GroupID)
		if !ok || !v.Finalizing || v.NormalJobs == 0 || t.finalizeInMemory(m.GroupID) {
			return nil
		}
		if t.runs.reconcileRearm(m.GroupID) {
			changed = true
		}

	case ReconcileKindDropMissing:
		keys := decodeReconcileKeys(m.Payload)
		if len(keys) == 0 {
			return nil
		}
		// an enqueue or a lease commit of a key that is already counted does not
		// add to the count.  if one applies after the leader's check, a drop
		// here lets the run finalize while the job is live.  every replica
		// finds the same jobs live at this LSN, in memory or in cold storage.
		gone := keys[:0]
		for _, k := range keys {
			if t.jobInMemoryLiveIn(k, m.GroupID) {
				continue
			}
			if ent, _, ok := coldCache.lookupLiveItem(t, k); ok && ent.GroupID == m.GroupID {
				continue
			}
			if coldCache != nil && t.coldSpillSeq.Load() != coldCache.spillSeq {
				return errApplyColdCacheStale
			}
			gone = append(gone, k)
		}
		if len(gone) == 0 {
			return nil
		}
		toFinalize, removed := t.runs.reconcileDropKeys(m.GroupID, gone)
		t.commitFinalizeSpecsLocked(lsn, nowMS, toFinalize)
		changed = removed > 0

	case ReconcileKindRetrackFinalize:
		if t.runs.isTracked(m.GroupID) || !t.finalizeInMemory(m.GroupID) {
			return nil
		}
		changed = t.runs.reconcileRetrack(m.GroupID, m.Pointer.Scope)
		if changed && t.pendingFinalizes.Has(m.GroupID) {
			t.runs.SetPendingFinalize(m.GroupID, true)
		}

	case ReconcileKindAddMissing:
		adds := decodeReconcileAdds(m.Payload)
		if len(adds) == 0 {
			return nil
		}
		changed = t.runs.reconcileAddKeys(m.GroupID, m.Pointer.Scope.L4, adds) > 0
	}
	if changed && int(m.ReconcileKind) < len(t.recon.repairs) {
		t.recon.repairs[m.ReconcileKind].Add(1)
	}
	return nil
}

// applyTrackerDigestLocked compares the digest in an OpTrackerDigest record
// with the digest this replica had at the same LSN, and stores the current
// digest for the next record.  a mismatch is counted and logged.  it never
// fails, so a mismatch never stops apply.  the caller locks cmu.
func (t *Table) applyTrackerDigestLocked(lsn uint64, m *Mutation) {
	r := t.runs
	r.mu.Lock()
	prevLSN, prev := r.digestLSN, r.digestAt
	r.digestLSN = lsn
	r.digestAt = r.totalDigestLocked()
	r.mu.Unlock()
	if m.EnqueueLSN == 0 || m.EnqueueLSN != prevLSN {
		return
	}
	t.recon.digestChecks.Add(1)
	want := trackerDigest{
		binary.LittleEndian.Uint64(m.GroupID[0:8]),
		binary.LittleEndian.Uint64(m.GroupID[8:16]),
	}
	if want == prev {
		return
	}
	n := t.recon.digestMismatches.Add(1)
	if n&(n-1) == 0 {
		t.slogger().Error("statestore/queue: run tracker digest differs from the primary",
			"vshard", t.vshard,
			"digest_lsn", prevLSN,
			"primary_digest", fmt.Sprintf("%016x%016x", want[0], want[1]),
			"local_digest", fmt.Sprintf("%016x%016x", prev[0], prev[1]),
			"count", n,
		)
	}
}

// --- primary reconcile pass ---

// ReconcileRunTrackerTick runs ReconcileRunTracker at most once per second
// and stages an OpTrackerDigest record at most once per 10 seconds.  the
// caller runs it only on the primary.
func (t *Table) ReconcileRunTrackerTick(ctx context.Context, nowMS int64) (ReconcileStats, error) {
	if t.closed.Load() {
		return ReconcileStats{}, queue.ErrClosed
	}
	if !t.recon.mu.TryLock() {
		return ReconcileStats{}, nil
	}
	defer t.recon.mu.Unlock()
	var stats ReconcileStats
	if nowMS-t.recon.lastPassMS >= reconcileIntervalMS {
		t.recon.lastPassMS = nowMS
		var err error
		stats, err = t.reconcilePassLocked(ctx, ReconcileOptions{})
		if err != nil {
			return stats, err
		}
	}
	if nowMS-t.recon.lastDigestMS >= trackerDigestIntervalMS {
		t.recon.lastDigestMS = nowMS
		if err := t.StageTrackerDigest(ctx); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

// StageTrackerDigest stages an OpTrackerDigest record that carries the digest
// this replica stored when it applied its last OpTrackerDigest record.
func (t *Table) StageTrackerDigest(ctx context.Context) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	t.runs.mu.RLock()
	lsn, d := t.runs.digestLSN, t.runs.digestAt
	t.runs.mu.RUnlock()
	m := Mutation{
		Op:         OpTrackerDigest,
		EnqueueLSN: lsn,
	}
	binary.LittleEndian.PutUint64(m.GroupID[0:8], d[0])
	binary.LittleEndian.PutUint64(m.GroupID[8:16], d[1])
	return t.stageReconcileRecord(ctx, m)
}

// ReconcileRunTracker checks a bounded batch of tracked runs against the jobs
// in the table and stages one OpReconcileRun record for each problem it
// finds.  it reads cold storage outside cmu and locks cmu only for in-memory
// checks.  it runs on the primary only.
func (t *Table) ReconcileRunTracker(ctx context.Context, opts ReconcileOptions) (ReconcileStats, error) {
	if t.closed.Load() {
		return ReconcileStats{}, queue.ErrClosed
	}
	t.recon.mu.Lock()
	defer t.recon.mu.Unlock()
	return t.reconcilePassLocked(ctx, opts)
}

func (t *Table) reconcilePassLocked(ctx context.Context, opts ReconcileOptions) (ReconcileStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	opts = opts.withDefaults()
	var stats ReconcileStats
	if err := t.reconcileSuspects(ctx, opts, &stats); err != nil {
		return stats, err
	}
	views, next := t.runs.reconcileBatch(t.recon.runCursor, opts.MaxRuns, opts.MaxItems)
	t.recon.runCursor = next
	for i := range views {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if stats.TotalStaged() >= opts.MaxRepairs {
			// the next pass starts at the first run this pass did not check.
			// if the cursor moves past it, a run after runs that need repairs
			// in every pass is never checked.
			t.recon.runCursor = views[i].slot
			break
		}
		if err := t.reconcileOneRun(ctx, &views[i], &stats); err != nil {
			return stats, err
		}
	}
	if err := t.reconcileColdRunsPass(ctx, opts, &stats); err != nil {
		return stats, err
	}
	if err := t.reconcileFinalizeScan(ctx, opts, &stats); err != nil {
		return stats, err
	}
	return stats, nil
}

// reconcileColdRunsPass checks a bounded paginated batch of evicted runs from
// ColdIndex ('t') with an explicit MaxPhysicalKeys budget.
func (t *Table) reconcileColdRunsPass(ctx context.Context, opts ReconcileOptions, stats *ReconcileStats) error {
	if t.coldIdx == nil || t.evictedRunCount.Load() == 0 {
		t.recon.coldRunHasCursor = false
		t.recon.coldRunAfterGID = [16]byte{}
		t.recon.coldRunHasEpochCursor = false
		t.recon.coldRunBeforeEpoch = 0
		t.recon.coldRunCursorMaxValid = 0
		t.recon.coldRunCursorAborted = nil
		return nil
	}
	if stats.TotalStaged() >= opts.MaxRepairs {
		return nil
	}
	maxValid, aborted := t.coldIdxReadState()
	if t.recon.coldRunHasEpochCursor &&
		(t.recon.coldRunCursorMaxValid != maxValid || !epochRangesEqual(t.recon.coldRunCursorAborted, aborted)) {
		t.recon.coldRunHasEpochCursor = false
		t.recon.coldRunBeforeEpoch = 0
	}
	res, err := t.coldIdx.ListColdRunsAll(ColdRunListAllOptions{
		HasCursor:       t.recon.coldRunHasCursor,
		AfterGroupID:    t.recon.coldRunAfterGID,
		HasEpochCursor:  t.recon.coldRunHasEpochCursor,
		BeforeEpoch:     t.recon.coldRunBeforeEpoch,
		Limit:           opts.MaxRuns,
		MaxPhysicalKeys: MaxColdCancelPhysicalKeys,
	}, maxValid, aborted)
	if err != nil {
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return queue.ErrClosed
		}
		return err
	}
	saveRunCursorAt := func(lastIdx int) {
		if lastIdx >= 0 {
			t.recon.coldRunHasCursor = true
			t.recon.coldRunAfterGID = res.Runs[lastIdx].GroupID
			t.recon.coldRunHasEpochCursor = false
			t.recon.coldRunBeforeEpoch = 0
			t.recon.coldRunCursorMaxValid = maxValid
			t.recon.coldRunCursorAborted = aborted
		}
	}
	itemsLeft := opts.MaxItems
	stoppedEarly := false
	for i := range res.Runs {
		if err := ctx.Err(); err != nil {
			saveRunCursorAt(i - 1)
			return err
		}
		if stats.TotalStaged() >= opts.MaxRepairs || itemsLeft <= 0 {
			saveRunCursorAt(i - 1)
			stoppedEarly = true
			break
		}
		m := &res.Runs[i]
		v := reconcileRunView{
			GroupID:         m.GroupID,
			Scope:           m.Scope,
			FinalizeOnEmpty: m.FinalizeOnEmpty,
			Finalizing:      m.Finalizing,
			NormalJobs:      m.NormalJobs,
		}
		if len(m.Items) > 0 {
			v.Items = make([]RunTrackerSnapshotItem, len(m.Items))
			for j, it := range m.Items {
				v.Items[j] = RunTrackerSnapshotItem{
					ItemIDHash:  it.ItemIDHash,
					PointerHash: it.PointerHash,
				}
			}
			itemsLeft -= len(m.Items)
		} else {
			itemsLeft--
		}
		if err := t.reconcileOneRun(ctx, &v, stats); err != nil {
			saveRunCursorAt(i - 1)
			return err
		}
	}
	if !stoppedEarly {
		if res.HasMore {
			t.recon.coldRunHasCursor = res.HasNextCursor
			t.recon.coldRunAfterGID = res.NextAfterGroupID
			t.recon.coldRunHasEpochCursor = res.HasNextEpochCursor
			t.recon.coldRunBeforeEpoch = res.NextBeforeEpoch
			t.recon.coldRunCursorMaxValid = maxValid
			t.recon.coldRunCursorAborted = aborted
		} else {
			t.recon.coldRunHasCursor = false
			t.recon.coldRunAfterGID = [16]byte{}
			t.recon.coldRunHasEpochCursor = false
			t.recon.coldRunBeforeEpoch = 0
			t.recon.coldRunCursorMaxValid = 0
			t.recon.coldRunCursorAborted = nil
		}
	}
	return nil
}

func (t *Table) reconcileOneRun(ctx context.Context, v *reconcileRunView, stats *ReconcileStats) error {
	stats.RunsChecked++
	var suspects []RunTrackerSnapshotItem
	for _, it := range v.Items {
		stats.ItemsChecked++
		live, err := t.jobLive(it.ItemIDHash)
		if err != nil {
			return err
		}
		if !live {
			suspects = append(suspects, it)
		}
	}
	if len(suspects) > 0 {
		// group the keys by the stripe of their pointer.  a stripe lock keeps
		// enqueue staging into that stripe out while the keys are checked
		// again and the record is staged.
		byStripe := make(map[*stripe][]queue.ItemKey)
		var order []*stripe
		for _, it := range suspects {
			var st *stripe
			if ptr, ok, _ := t.resolvePointerKey(it.PointerHash); ok {
				st = t.stripeOf(ptr)
			}
			if _, seen := byStripe[st]; !seen {
				order = append(order, st)
			}
			byStripe[st] = append(byStripe[st], it.ItemIDHash)
		}
		for _, st := range order {
			keys := byStripe[st]
			for len(keys) > 0 {
				n := min(len(keys), maxReconcileKeys)
				if err := t.reconcileDropMissing(ctx, v, st, keys[:n], stats); err != nil {
					return err
				}
				keys = keys[n:]
			}
		}
	}
	if v.FinalizeOnEmpty {
		if err := t.reconcileAddMissingRun(ctx, v, stats); err != nil {
			return err
		}
	}
	if !v.FinalizeOnEmpty || (!v.Finalizing && v.NormalJobs > uint32(len(suspects))) {
		return nil
	}
	fLive, err := t.finalizeLive(v.GroupID)
	if err != nil || fLive {
		return err
	}
	cur, fLive, err := t.confirmFinalizeState(v.GroupID)
	if err != nil || fLive {
		return err
	}
	kind := uint8(0)
	switch {
	case cur.FinalizeOnEmpty && cur.NormalJobs == 0:
		kind = ReconcileKindEnqueueFinalize
	case cur.Finalizing && cur.NormalJobs > 0:
		kind = ReconcileKindRearm
	default:
		return nil
	}
	t.recon.found[kind].Add(1)
	stats.Staged[kind]++
	return t.stageReconcileRecord(ctx, Mutation{
		Op:            OpReconcileRun,
		ReconcileKind: kind,
		GroupID:       cur.GroupID,
		Pointer:       queue.FinalizePointer(cur.Scope),
		NowMS:         t.stampedNowMS(),
	})
}

// confirmFinalizeState reads the run state and the in-memory F under cmu, so
// no apply is half done, and then reads cold storage under coldGateMu, so no
// refill moves F out of cold storage between the two reads.
func (t *Table) confirmFinalizeState(groupID [16]byte) (reconcileRunView, bool, error) {
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	t.cmu.Lock()
	cur, tracked := t.runs.reconcileRunState(groupID)
	inMem := t.finalizeInMemory(groupID)
	t.cmu.Unlock()
	if !tracked && t.coldIdx != nil && t.evictedRunCount.Load() > 0 {
		maxValid, aborted := t.coldIdxReadState()
		meta, ok, err := t.coldIdx.GetColdRun(groupID, maxValid, aborted)
		if err != nil {
			return reconcileRunView{}, false, err
		}
		if ok {
			tracked = true
			cur = reconcileRunView{
				GroupID:         meta.GroupID,
				Scope:           meta.Scope,
				FinalizeOnEmpty: meta.FinalizeOnEmpty,
				Finalizing:      meta.Finalizing,
				NormalJobs:      meta.NormalJobs,
			}
		}
	}
	if !tracked {
		return reconcileRunView{}, true, nil
	}
	if inMem {
		return cur, true, nil
	}
	fKey := queue.FinalizeItemKey(groupID)
	if t.coldIdx != nil && t.evictedPendingFinCount.Load() > 0 {
		maxValid, aborted := t.coldIdxReadState()
		if _, ok, err := t.coldIdx.GetColdPendingFinalizeByItemKey(fKey, maxValid, aborted); err != nil {
			return cur, false, err
		} else if ok {
			return cur, true, nil
		}
	}
	_, _, ok, err := t.lookupLiveColdItemErr(fKey)
	return cur, ok, err
}

// reconcileDropMissing checks keys again and stages one ReconcileKindDropMissing
// record with the keys that are still counted and still missing.  the
// in-memory check runs under cmu, the cold check runs strictly off cmu/st.mu
// under coldGateMu, and the record is staged under the keys' stripe lock after
// re-verifying in-memory/pending state, which keeps out an enqueue of the same
// keys into that stripe.  st is nil when the pointer is unknown.
func (t *Table) reconcileDropMissing(ctx context.Context, v *reconcileRunView, st *stripe, keys []queue.ItemKey, stats *ReconcileStats) error {
	unlockStripe := func() {
		if st != nil {
			st.mu.Unlock()
		}
	}
	t.coldGateMu.Lock()
	if t.stagedRunCancelEpochLoad() != 0 || t.partialApplyLSNAtomic.Load() != 0 {
		t.coldGateMu.Unlock()
		return nil
	}
	if !t.runs.isTracked(v.GroupID) && t.coldIdx != nil && t.evictedRunCount.Load() > 0 {
		if _, hErr := t.hydrateColdRunsUnderColdGateLocked([][16]byte{v.GroupID}, nil); hErr != nil {
			t.coldGateMu.Unlock()
			if errors.Is(hErr, errColdRunWideCancelActive) {
				return nil
			}
			return hErr
		}
	}
	t.cmu.Lock()
	if st != nil {
		st.mu.Lock()
	}
	confirmed := make([]queue.ItemKey, 0, len(keys))
	for _, k := range keys {
		if !t.runs.countedUnder(v.GroupID, k) || t.jobInMemoryLive(k) {
			continue
		}
		if st != nil {
			if _, pending := st.pendingEnqueues[k]; pending {
				continue
			}
		}
		confirmed = append(confirmed, k)
	}
	unlockStripe()
	t.cmu.Unlock()

	missing := confirmed[:0]
	for _, k := range confirmed {
		_, _, ok, err := t.lookupLiveColdItemErr(k)
		if err != nil {
			t.coldGateMu.Unlock()
			return err
		}
		if !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		t.coldGateMu.Unlock()
		return nil
	}

	// Re-acquire cmu -> st.mu (zero ColdIndex I/O) to re-check against any
	// foreground enqueue/apply that raced while st.mu was unlocked during the
	// ColdIndex lookups, keeping st.mu locked across staging.
	t.cmu.Lock()
	if st != nil {
		st.mu.Lock()
	}
	stillMissing := missing[:0]
	for _, k := range missing {
		if !t.runs.countedUnder(v.GroupID, k) || t.jobInMemoryLive(k) {
			continue
		}
		if st != nil {
			if _, pending := st.pendingEnqueues[k]; pending {
				continue
			}
		}
		stillMissing = append(stillMissing, k)
	}
	t.cmu.Unlock()
	t.coldGateMu.Unlock()
	missing = stillMissing
	if len(missing) == 0 {
		unlockStripe()
		return nil
	}
	rec, err := t.prepareOverlayRec([]Mutation{{
		Op:            OpReconcileRun,
		ReconcileKind: ReconcileKindDropMissing,
		GroupID:       v.GroupID,
		Pointer:       queue.FinalizePointer(v.Scope),
		NowMS:         t.stampedNowMS(),
		Payload:       encodeReconcileKeys(missing),
	}}, true)
	if err != nil {
		unlockStripe()
		return err
	}
	s, err := t.stagePreparedBypassLocked(rec)
	unlockStripe()
	if err != nil {
		return err
	}
	t.recon.found[ReconcileKindDropMissing].Add(1)
	stats.Staged[ReconcileKindDropMissing]++
	return t.finishReconcileRecord(ctx, s, rec)
}

// reconcileFinalizeScan scans the finalize pointers of a bounded number of
// stripes.  it counts the queued finalize jobs for metrics and stages a
// ReconcileKindRetrackFinalize record for each one whose run is not tracked.
// a leased F is not scanned.  it is acked or returns to the hot window.
func (t *Table) reconcileFinalizeScan(ctx context.Context, opts ReconcileOptions, stats *ReconcileStats) error {
	type seenF struct {
		groupID [16]byte
		ptr     queue.PointerKey
	}
	for i := 0; i < opts.StripesPerPass; i++ {
		idx := t.recon.stripeCursor
		t.recon.stripeCursor = (idx + 1) % queue.StripeCount
		if idx == 0 {
			t.recon.scanCount = 0
			t.recon.scanOldestMS = 0
		}
		st := &t.stripes[idx]
		var ptrs []queue.PointerKey
		var found []seenF
		note := func(groupID [16]byte, ptr queue.PointerKey, atMS int64) {
			t.recon.scanCount++
			if t.recon.scanOldestMS == 0 || atMS < t.recon.scanOldestMS {
				t.recon.scanOldestMS = atMS
			}
			found = append(found, seenF{
				groupID: groupID,
				ptr:     ptr,
			})
		}
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !queue.IsFinalizePointer(ptr) {
				continue
			}
			ptrs = append(ptrs, ptr)
			ps.hw.ForEach(func(e hotEntry) bool {
				if e.Flags&queue.ItemFlagFinalize != 0 {
					note(e.GroupID, ptr, e.AtMS)
				}
				return true
			})
		}
		st.mu.Unlock()
		for _, ptr := range ptrs {
			for _, ent := range t.l0.PeekForPointer(ptr, 0, 0) {
				if ent.Entry.Flags&queue.ItemFlagFinalize != 0 {
					note(ent.Entry.GroupID, ptr, ent.Entry.AtMS)
				}
			}
		}
		if idx == queue.StripeCount-1 {
			t.recon.scanCount += int64(t.PendingFinalizeCount())
			if pe, ok := t.pendingFinalizes.PeekFront(); ok && pe.AtMS > 0 && (t.recon.scanOldestMS == 0 || pe.AtMS < t.recon.scanOldestMS) {
				t.recon.scanOldestMS = pe.AtMS
			}
			if t.coldIdx != nil && t.evictedPendingFinCount.Load() > 0 {
				mv, ab := t.coldIdxReadState()
				if fRes, fErr := t.coldIdx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{
					Limit:           64,
					MaxPhysicalKeys: MaxColdCancelPhysicalKeys,
				}, mv, ab); fErr == nil {
					for _, pf := range fRes.Entries {
						if pf.AtMS > 0 && (t.recon.scanOldestMS == 0 || pf.AtMS < t.recon.scanOldestMS) {
							t.recon.scanOldestMS = pf.AtMS
						}
					}
				}
			}
			t.recon.queuedFinalize.Store(t.recon.scanCount)
			t.recon.oldestQueuedFinalizeAtMS.Store(t.recon.scanOldestMS)
			t.recon.scanDone.Store(true)
		}
		for _, f := range found {
			if stats.TotalStaged() >= opts.MaxRepairs {
				break
			}
			if t.runs.isTracked(f.groupID) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			t.cmu.Lock()
			orphan := !t.runs.isTracked(f.groupID) && t.finalizeInMemory(f.groupID)
			t.cmu.Unlock()
			if !orphan {
				continue
			}
			t.recon.found[ReconcileKindRetrackFinalize].Add(1)
			stats.Staged[ReconcileKindRetrackFinalize]++
			if err := t.stageReconcileRecord(ctx, Mutation{
				Op:            OpReconcileRun,
				ReconcileKind: ReconcileKindRetrackFinalize,
				GroupID:       f.groupID,
				Pointer:       f.ptr,
				NowMS:         t.stampedNowMS(),
			}); err != nil {
				return err
			}
		}
	}

	// Walk pendingFinalizes in bounded cursored pages so orphans past
	// opts.MaxItems are always discovered across consecutive reconcile passes.
	if t.pendingFinalizes.Len() == 0 {
		t.recon.pendingFinCursor = [16]byte{}
		t.recon.hasPendingFinCursor = false
	} else if stats.TotalStaged() < opts.MaxRepairs {
		page, nextGID, hasMore := t.pendingFinalizes.SnapshotPage(
			t.recon.pendingFinCursor,
			t.recon.hasPendingFinCursor,
			opts.MaxItems,
		)
		if len(page) == 0 {
			t.recon.pendingFinCursor = [16]byte{}
			t.recon.hasPendingFinCursor = false
		} else {
			stoppedEarly := false
			for j, pe := range page {
				if stats.TotalStaged() >= opts.MaxRepairs {
					if j > 0 {
						t.recon.pendingFinCursor = page[j-1].GroupID
						t.recon.hasPendingFinCursor = true
					}
					stoppedEarly = true
					break
				}
				if t.runs.isTracked(pe.GroupID) {
					continue
				}
				if err := ctx.Err(); err != nil {
					if j > 0 {
						t.recon.pendingFinCursor = page[j-1].GroupID
						t.recon.hasPendingFinCursor = true
					}
					return err
				}
				t.cmu.Lock()
				orphan := !t.runs.isTracked(pe.GroupID) && t.finalizeInMemory(pe.GroupID)
				t.cmu.Unlock()
				if !orphan {
					continue
				}
				t.recon.found[ReconcileKindRetrackFinalize].Add(1)
				stats.Staged[ReconcileKindRetrackFinalize]++
				if err := t.stageReconcileRecord(ctx, Mutation{
					Op:            OpReconcileRun,
					ReconcileKind: ReconcileKindRetrackFinalize,
					GroupID:       pe.GroupID,
					Pointer:       queue.FinalizePointer(pe.Scope),
					NowMS:         t.stampedNowMS(),
				}); err != nil {
					if j > 0 {
						t.recon.pendingFinCursor = page[j-1].GroupID
						t.recon.hasPendingFinCursor = true
					}
					return err
				}
			}
			if !stoppedEarly {
				if hasMore {
					t.recon.pendingFinCursor = nextGID
					t.recon.hasPendingFinCursor = true
				} else {
					t.recon.pendingFinCursor = [16]byte{}
					t.recon.hasPendingFinCursor = false
				}
			}
		}
	}

	// Walk spilled ColdIndex ('f') pending finalizes in bounded cursored pages
	// with explicit MaxPhysicalKeys to detect any orphaned spilled finalize jobs.
	if t.coldIdx == nil || t.evictedPendingFinCount.Load() == 0 {
		t.recon.coldFinHasCursor = false
		t.recon.coldFinAfterLSN = 0
		t.recon.coldFinAfterGID = [16]byte{}
		t.recon.coldFinHasEpochCursor = false
		t.recon.coldFinBeforeEpoch = 0
		t.recon.coldFinCursorMaxValid = 0
		t.recon.coldFinCursorAborted = nil
		return nil
	}
	if stats.TotalStaged() >= opts.MaxRepairs {
		return nil
	}
	maxValid, aborted := t.coldIdxReadState()
	if t.recon.coldFinHasEpochCursor &&
		(t.recon.coldFinCursorMaxValid != maxValid || !epochRangesEqual(t.recon.coldFinCursorAborted, aborted)) {
		t.recon.coldFinHasEpochCursor = false
		t.recon.coldFinBeforeEpoch = 0
	}
	cRes, cErr := t.coldIdx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{
		HasCursor:       t.recon.coldFinHasCursor,
		AfterEnqueueLSN: t.recon.coldFinAfterLSN,
		AfterGroupID:    t.recon.coldFinAfterGID,
		HasEpochCursor:  t.recon.coldFinHasEpochCursor,
		BeforeEpoch:     t.recon.coldFinBeforeEpoch,
		Limit:           opts.MaxItems,
		MaxPhysicalKeys: MaxColdCancelPhysicalKeys,
	}, maxValid, aborted)
	if cErr != nil {
		if t.closed.Load() && errors.Is(cErr, ErrColdIndexClosed) {
			return queue.ErrClosed
		}
		return cErr
	}
	saveFinCursorAt := func(lastIdx int) {
		if lastIdx >= 0 {
			t.recon.coldFinHasCursor = true
			t.recon.coldFinAfterLSN = cRes.Entries[lastIdx].EnqueueLSN
			t.recon.coldFinAfterGID = cRes.Entries[lastIdx].GroupID
			t.recon.coldFinHasEpochCursor = false
			t.recon.coldFinBeforeEpoch = 0
			t.recon.coldFinCursorMaxValid = maxValid
			t.recon.coldFinCursorAborted = aborted
		}
	}
	coldStoppedEarly := false
	for j, pf := range cRes.Entries {
		if stats.TotalStaged() >= opts.MaxRepairs {
			saveFinCursorAt(j - 1)
			coldStoppedEarly = true
			break
		}
		if err := ctx.Err(); err != nil {
			saveFinCursorAt(j - 1)
			return err
		}
		resp, _, _, iErr := t.inspectRunWithSeqlock([16]byte{}, pf.GroupID)
		if iErr != nil {
			saveFinCursorAt(j - 1)
			return iErr
		}
		if resp.Tracked {
			continue
		}
		// Re-verify under coldGateMu -> cmu (releasing cmu before ColdIndex I/O)
		// that the run is absent from both DRAM and ColdIndex 't' AND that its
		// finalize job is still live in DRAM or ColdIndex 'k'.
		t.coldGateMu.Lock()
		t.cmu.Lock()
		resTracked := t.runs.isTracked(pf.GroupID)
		inMem := t.finalizeInMemory(pf.GroupID)
		t.cmu.Unlock()
		orphan := false
		var verifyErr error
		if !resTracked {
			mv, ab := t.coldIdxReadState()
			var coldTracked bool
			if t.evictedRunCount.Load() > 0 {
				_, coldTracked, verifyErr = t.coldIdx.GetColdRun(pf.GroupID, mv, ab)
			}
			if verifyErr == nil && !coldTracked {
				if inMem {
					orphan = true
				} else if t.evictedPendingFinCount.Load() > 0 {
					_, inColdK, kErr := t.coldIdx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(pf.GroupID), mv, ab)
					if kErr != nil {
						verifyErr = kErr
					} else if inColdK {
						orphan = true
					}
				}
			}
		}
		t.coldGateMu.Unlock()
		if verifyErr != nil {
			saveFinCursorAt(j - 1)
			if t.closed.Load() && errors.Is(verifyErr, ErrColdIndexClosed) {
				return queue.ErrClosed
			}
			return verifyErr
		}
		if !orphan {
			continue
		}
		t.recon.found[ReconcileKindRetrackFinalize].Add(1)
		stats.Staged[ReconcileKindRetrackFinalize]++
		if err := t.stageReconcileRecord(ctx, Mutation{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindRetrackFinalize,
			GroupID:       pf.GroupID,
			Pointer:       queue.FinalizePointer(pf.Scope),
			NowMS:         t.stampedNowMS(),
		}); err != nil {
			saveFinCursorAt(j - 1)
			return err
		}
	}
	if !coldStoppedEarly {
		if cRes.HasMore {
			t.recon.coldFinHasCursor = cRes.HasNextCursor
			t.recon.coldFinAfterLSN = cRes.NextAfterEnqueueLSN
			t.recon.coldFinAfterGID = cRes.NextAfterGroupID
			t.recon.coldFinHasEpochCursor = cRes.HasNextEpochCursor
			t.recon.coldFinBeforeEpoch = cRes.NextBeforeEpoch
			t.recon.coldFinCursorMaxValid = maxValid
			t.recon.coldFinCursorAborted = aborted
		} else {
			t.recon.coldFinHasCursor = false
			t.recon.coldFinAfterLSN = 0
			t.recon.coldFinAfterGID = [16]byte{}
			t.recon.coldFinHasEpochCursor = false
			t.recon.coldFinBeforeEpoch = 0
			t.recon.coldFinCursorMaxValid = 0
			t.recon.coldFinCursorAborted = nil
		}
	}
	return nil
}

func (t *Table) stageReconcileRecord(ctx context.Context, m Mutation) error {
	rec, err := t.prepareOverlayRec([]Mutation{m}, true)
	if err != nil {
		return err
	}
	s, err := t.stagePreparedBypassLocked(rec)
	if err != nil {
		return err
	}
	return t.finishReconcileRecord(ctx, s, rec)
}

func (t *Table) finishReconcileRecord(ctx context.Context, s Staged, rec *overlayRec) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := t.log.Finish(ctx, s); err != nil {
		t.releaseOverlayRec(rec)
		return err
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// --- undercount repair ---

// ErrRunTrackerUndercount reports that the table has a live job of a
// FinalizeOnEmpty run that the run tracker does not count.  the finalize job
// that gets it must retry, because the run can still have running jobs.
var ErrRunTrackerUndercount = errors.New("statestore/queue: run tracker does not count a live job")

// noteUndercountSuspect queues groupID for the next reconcile pass.
func (t *Table) noteUndercountSuspect(groupID, l4 [16]byte) {
	t.recon.suspectMu.Lock()
	defer t.recon.suspectMu.Unlock()
	if t.recon.suspects == nil {
		t.recon.suspects = make(map[[16]byte][16]byte)
	}
	if len(t.recon.suspects) < maxUndercountSuspects {
		t.recon.suspects[groupID] = l4
	}
}

// reconcileSuspects stages ReconcileKindAddMissing records for the runs that
// InspectTrackedRun found undercounted.  a run that it does not reach stays
// queued for the next pass.
func (t *Table) reconcileSuspects(ctx context.Context, opts ReconcileOptions, stats *ReconcileStats) error {
	t.recon.suspectMu.Lock()
	groups := make([][16]byte, 0, min(len(t.recon.suspects), opts.MaxRuns))
	for gid := range t.recon.suspects {
		if len(groups) >= opts.MaxRuns {
			break
		}
		groups = append(groups, gid)
	}
	t.recon.suspectMu.Unlock()
	for _, gid := range groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		if stats.TotalStaged() >= opts.MaxRepairs {
			return nil
		}
		t.recon.suspectMu.Lock()
		delete(t.recon.suspects, gid)
		t.recon.suspectMu.Unlock()
		resp, foe, scope, iErr := t.inspectRunWithSeqlock([16]byte{}, gid)
		if iErr != nil {
			return iErr
		}
		if !resp.Tracked || !foe {
			continue
		}
		v := reconcileRunView{
			GroupID:         gid,
			Scope:           scope,
			FinalizeOnEmpty: true,
			Finalizing:      resp.Finalizing,
			NormalJobs:      resp.NormalJobs,
		}
		if err := t.reconcileAddMissingRun(ctx, &v, stats); err != nil {
			return err
		}
	}
	return nil
}

// uncountedRunJobs returns the live non-F jobs of groupID under l4 that the
// run tracker does not count under groupID.  it reads the hot window, L0,
// InProg, the jobs moving to or from cold storage, and the run tracker under
// cmu, so no apply is half done.  it reads the cold index after cmu is
// unlocked.  coldGateMu is locked during all reads, so no spill or refill
// moves a job between the tiers.  a cold index error is returned and is never
// read as "no jobs".
func (t *Table) uncountedRunJobs(groupID, l4 [16]byte) ([]reconcileAdd, error) {
	fKey := queue.FinalizeItemKey(groupID)
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()

	t.cmu.Lock()
	t.trackerMu.Lock()
	refs := t.tracker.GetGroup(groupID)
	var transit []inTransitColdItem
	for _, it := range t.inTransitCold {
		if it.Item.GroupID == groupID {
			transit = append(transit, it)
		}
	}
	t.trackerMu.Unlock()
	seen := make(map[queue.ItemKey]struct{}, len(refs)+len(transit))
	var live []reconcileAdd
	for _, ref := range refs {
		seen[ref.ItemIDHash] = struct{}{}
		if ref.ItemIDHash == fKey {
			continue
		}
		ptr, ok := t.ptrReg.Lookup(ref.PointerHash)
		if !ok || ptr.Scope.L4 != l4 || queue.IsFinalizePointer(ptr) {
			continue
		}
		if t.tombstones.HasAny() && t.tombstones.IsColdItemCanceled(l4, ref.PointerHash, groupID, ref.ItemIDHash, ref.EnqueueLSN, ref.mutLSN()) {
			continue
		}
		live = append(live, reconcileAdd{
			Key:     ref.ItemIDHash,
			PtrHash: ref.PointerHash,
			Ptr:     ptr,
			HasPtr:  true,
		})
	}
	for _, it := range transit {
		key := it.Item.ItemIDHash
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if key == fKey || it.Pointer.Scope.L4 != l4 || queue.IsFinalizePointer(it.Pointer) {
			continue
		}
		ptrHash := it.Pointer.PointerHash()
		if t.tombstones.IsColdItemDead(l4, ptrHash, groupID, key, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) {
			continue
		}
		live = append(live, reconcileAdd{
			Key:     key,
			PtrHash: ptrHash,
			Ptr:     it.Pointer,
			HasPtr:  true,
		})
	}
	residentTracked := t.runs.isTracked(groupID)
	var missing []reconcileAdd
	if residentTracked {
		missing = t.runs.notCountedUnder(groupID, live)
	}
	t.cmu.Unlock()

	var coldCounted map[queue.ItemKey]struct{}
	if !residentTracked {
		if t.coldIdx == nil || t.evictedRunCount.Load() == 0 {
			return nil, nil
		}
		maxValid, aborted := t.coldIdxReadState()
		meta, ok, err := t.coldIdx.GetColdRun(groupID, maxValid, aborted)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		coldCounted = make(map[queue.ItemKey]struct{}, len(meta.Items))
		for _, it := range meta.Items {
			coldCounted[it.ItemIDHash] = struct{}{}
		}
		for _, a := range live {
			if _, counted := coldCounted[a.Key]; !counted {
				missing = append(missing, a)
			}
		}
	}

	if t.coldIdx == nil || t.coldItemCount.Load() <= 0 {
		return missing, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	ents, err := t.coldIdx.ItemsByGroup(groupID, maxValid, aborted)
	if err != nil {
		return nil, err
	}
	var cold []reconcileAdd
	for _, ent := range ents {
		if _, dup := seen[ent.ItemIDHash]; dup || ent.ItemIDHash == fKey {
			continue
		}
		if t.isColdIdxEntryRetired(ent.ItemIDHash, ent.SpillEpoch, ent.MutLSN) {
			continue
		}
		ptr, ok, pErr := t.resolvePointerKeyAt(ent.PointerHash, maxValid, aborted)
		if pErr != nil {
			return nil, pErr
		}
		if !ok || ptr.Scope.L4 != l4 || queue.IsFinalizePointer(ptr) {
			continue
		}
		if t.tombstones.IsColdItemDead(l4, ent.PointerHash, groupID, ent.ItemIDHash, ent.EnqueueLSN, ent.MutLSN) {
			continue
		}
		seen[ent.ItemIDHash] = struct{}{}
		cold = append(cold, reconcileAdd{
			Key:     ent.ItemIDHash,
			PtrHash: ent.PointerHash,
			Ptr:     ptr,
			HasPtr:  true,
		})
	}
	if residentTracked {
		return append(missing, t.runs.notCountedUnder(groupID, cold)...), nil
	}
	for _, a := range cold {
		if _, counted := coldCounted[a.Key]; !counted {
			missing = append(missing, a)
		}
	}
	return missing, nil
}

// reconcileAddMissingRun stages ReconcileKindAddMissing records for the live
// jobs of run v that the run tracker does not count.
func (t *Table) reconcileAddMissingRun(ctx context.Context, v *reconcileRunView, stats *ReconcileStats) error {
	missing, err := t.uncountedRunJobs(v.GroupID, v.Scope.L4)
	if err != nil || len(missing) == 0 {
		return err
	}
	byStripe := make(map[*stripe][]reconcileAdd)
	var order []*stripe
	for _, a := range missing {
		var st *stripe
		if a.HasPtr {
			st = t.stripeOf(a.Ptr)
		} else if ptr, ok := t.ptrReg.Lookup(a.PtrHash); ok {
			st = t.stripeOf(ptr)
		}
		if _, seen := byStripe[st]; !seen {
			order = append(order, st)
		}
		byStripe[st] = append(byStripe[st], a)
	}
	for _, st := range order {
		adds := byStripe[st]
		for len(adds) > 0 {
			n := min(len(adds), maxReconcileAdds)
			if err := t.reconcileAddMissing(ctx, v, st, adds[:n], stats); err != nil {
				return err
			}
			adds = adds[n:]
		}
	}
	return nil
}

// reconcileAddMissing checks adds again and stages one
// ReconcileKindAddMissing record with the jobs that are still live and still
// not counted.  it uses the locks of reconcileDropMissing.  it does not stage
// a job that an overlay record not yet applied removes.
//
// cmu stays locked from the last check until the record is staged, and the
// pass stages nothing while a drain has records out of the overlay that it has
// not applied.  without this, an ack that applies after the check makes the
// record count a job that is gone, and if another run counts a job with the
// same ItemID, that run can finalize while its job is live.
func (t *Table) reconcileAddMissing(ctx context.Context, v *reconcileRunView, st *stripe, adds []reconcileAdd, stats *ReconcileStats) error {
	fKey := queue.FinalizeItemKey(v.GroupID)
	unlockStripe := func() {
		if st != nil {
			st.mu.Unlock()
		}
	}
	t.coldGateMu.Lock()
	if t.stagedRunCancelEpochLoad() != 0 || t.partialApplyLSNAtomic.Load() != 0 {
		t.coldGateMu.Unlock()
		return nil
	}
	if !t.runs.isTracked(v.GroupID) && t.coldIdx != nil && t.evictedRunCount.Load() > 0 {
		if _, hErr := t.hydrateColdRunsUnderColdGateLocked([][16]byte{v.GroupID}, nil); hErr != nil {
			t.coldGateMu.Unlock()
			if errors.Is(hErr, errColdRunWideCancelActive) {
				return nil
			}
			return hErr
		}
	}
	t.cmu.Lock()
	if st != nil {
		st.mu.Lock()
	}
	cur, ok := t.runs.reconcileRunState(v.GroupID)
	if !ok || !cur.FinalizeOnEmpty || cur.Scope.L4 != v.Scope.L4 {
		unlockStripe()
		t.cmu.Unlock()
		t.coldGateMu.Unlock()
		return nil
	}
	var confirmed, coldCheck []reconcileAdd
	for _, a := range t.runs.notCountedUnder(v.GroupID, adds) {
		if a.Key == fKey {
			continue
		}
		ptr := a.Ptr
		hasPtr := a.HasPtr
		if !hasPtr {
			ptr, hasPtr = t.ptrReg.Lookup(a.PtrHash)
		}
		if !hasPtr || ptr.Scope.L4 != v.Scope.L4 || queue.IsFinalizePointer(ptr) {
			continue
		}
		if st != nil {
			if _, pending := st.pendingEnqueues[a.Key]; pending {
				continue
			}
		}
		if t.jobInMemoryLive(a.Key) {
			confirmed = append(confirmed, a)
		} else {
			coldCheck = append(coldCheck, a)
		}
	}
	if len(coldCheck) > 0 {
		// Release st.mu and cmu before ColdIndex I/O (keeping coldGateMu so
		// cold items cannot move across tiers mid-check), then re-acquire
		// cmu -> st.mu to re-verify pending/run state before staging.
		unlockStripe()
		t.cmu.Unlock()
		var coldLive []reconcileAdd
		type coldCopy struct {
			ent ColdIndexEntry
			ptr queue.PointerKey
		}
		coldCopies := make(map[queue.ItemKey]coldCopy, len(coldCheck))
		for _, a := range coldCheck {
			ent, ptr, ok, err := t.lookupLiveColdItemErr(a.Key)
			if err != nil {
				t.coldGateMu.Unlock()
				return err
			}
			if ok && ent.GroupID == v.GroupID {
				coldLive = append(coldLive, a)
				coldCopies[a.Key] = coldCopy{
					ent: ent,
					ptr: ptr,
				}
			}
		}
		if len(confirmed) == 0 && len(coldLive) == 0 {
			t.coldGateMu.Unlock()
			return nil
		}
		t.cmu.Lock()
		if st != nil {
			st.mu.Lock()
		}
		cur, ok = t.runs.reconcileRunState(v.GroupID)
		if !ok || !cur.FinalizeOnEmpty || cur.Scope.L4 != v.Scope.L4 {
			unlockStripe()
			t.cmu.Unlock()
			t.coldGateMu.Unlock()
			return nil
		}
		// cmu was unlocked during the cold reads, so a record applied then
		// can have removed a job.  coldGateMu keeps each cold copy in place.
		// a claim moves the job to memory, and a cancel marks the copy dead.
		allCands := append(confirmed, coldLive...)
		reconfirmed := allCands[:0]
		for _, a := range t.runs.notCountedUnder(v.GroupID, allCands) {
			if st != nil {
				if _, pending := st.pendingEnqueues[a.Key]; pending {
					continue
				}
			}
			live := t.jobInMemoryLive(a.Key)
			if c, ok := coldCopies[a.Key]; !live && ok {
				live = !t.isColdIdxEntryRetired(c.ent.ItemIDHash, c.ent.SpillEpoch, c.ent.MutLSN) &&
					!t.tombstones.IsColdItemDead(c.ptr.Scope.L4, c.ent.PointerHash, c.ent.GroupID, c.ent.ItemIDHash, c.ent.EnqueueLSN, c.ent.MutLSN)
			}
			if live {
				reconfirmed = append(reconfirmed, a)
			}
		}
		confirmed = reconfirmed
	}
	t.coldGateMu.Unlock()
	if t.applyDraining {
		unlockStripe()
		t.cmu.Unlock()
		return nil
	}
	unlockAll := func() {
		unlockStripe()
		t.cmu.Unlock()
	}
	if hook := t.addMissingBeforeStageHook.Load(); hook != nil {
		(*hook)()
	}

	// cmu and the stripe stay locked until the record is staged.  they are
	// unlocked before the wait for apply, which locks cmu.
	for attempt := 0; attempt < 2 && len(confirmed) > 0; attempt++ {
		rec, err := t.prepareOverlayRec([]Mutation{{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindAddMissing,
			GroupID:       v.GroupID,
			Pointer:       queue.FinalizePointer(cur.Scope),
			NowMS:         t.stampedNowMS(),
			Payload:       encodeReconcileAdds(confirmed),
		}}, true)
		if err != nil {
			unlockAll()
			return err
		}
		s, staged, removed, err := t.stageAddMissingLocked(rec, v.GroupID, confirmed)
		if err != nil {
			unlockAll()
			return err
		}
		if staged {
			unlockAll()
			t.recon.found[ReconcileKindAddMissing].Add(1)
			stats.Staged[ReconcileKindAddMissing]++
			return t.finishReconcileRecord(ctx, s, rec)
		}
		if removed == nil {
			unlockAll()
			return nil
		}
		kept := confirmed[:0]
		for _, a := range confirmed {
			if _, gone := removed[a.Key]; !gone {
				kept = append(kept, a)
			}
		}
		confirmed = kept
	}
	unlockAll()
	return nil
}

// stageAddMissingLocked stages rec under the write-locked qmu unless an
// overlay record that is not applied yet removes one of the jobs in adds.
// with qmu write-locked no other record can be staged between the overlay
// check and rec.  the caller locks cmu and saw applyDraining false, so apply
// has no record out of the overlay that it did not apply.  when it does not
// stage rec it releases rec and returns the keys that the overlay removes, or
// nil when an overlay record cancels a whole group, pointer or time range
// that can contain the jobs.
func (t *Table) stageAddMissingLocked(rec *overlayRec, groupID [16]byte, adds []reconcileAdd) (Staged, bool, map[queue.ItemKey]struct{}, error) {
	keys := make(map[queue.ItemKey]struct{}, len(adds))
	ptrs := make(map[coldqueue.PointerHash]struct{}, len(adds))
	for _, a := range adds {
		keys[a.Key] = struct{}{}
		ptrs[a.PtrHash] = struct{}{}
	}
	removed := make(map[queue.ItemKey]struct{})
	wide := false
	var muts []Mutation
	t.qmu.Lock()
	t.omu.Lock()
	for r := t.overlayHead; r != nil && !wide; r = r.next {
		var err error
		muts, err = DecodeMutations(muts[:0], r.payload)
		if err != nil {
			wide = true
			break
		}
		for i := range muts {
			m := &muts[i]
			switch m.Op {
			case OpEnqueue, OpClaim, OpExtendLease, OpReconcileRun, OpTrackerDigest:
			case OpCancelGroup:
				if m.GroupID == groupID {
					wide = true
				}
			case OpCancelPointer:
				if _, ok := ptrs[m.Pointer.PointerHash()]; ok {
					wide = true
				}
			case OpBulkCancel:
				wide = true
			default:
				if _, ok := keys[m.ItemIDHash]; ok {
					removed[m.ItemIDHash] = struct{}{}
				}
			}
		}
	}
	t.omu.Unlock()
	if wide || len(removed) > 0 {
		t.qmu.Unlock()
		rec.refs = 1
		t.releaseOverlayRec(rec)
		if wide {
			return Staged{}, false, nil, nil
		}
		return Staged{}, false, removed, nil
	}
	s, err := t.stageOrderedWithAdmission(rec, true, nil)
	t.qmu.Unlock()
	if err != nil {
		return Staged{}, false, nil, err
	}
	return s, true, nil, nil
}

// --- full tracker-vs-table invariant ---

// CheckRunTrackerAgainstTable compares the run tracker with the jobs in the
// table and returns every disagreement it finds, up to 32.  it checks that
// every counted job is live in memory or in cold storage, that a
// FinalizeOnEmpty run counts every live job of its GroupID and L4, that a run
// is Finalizing exactly when its F is live (materialized or pending), that no
// F in the hot window, L0, InProg, or pendingFinalizes lacks a tracked run,
// and that finalize pool byte accounting matches materialized F jobs.  it
// reads cold storage and takes no cmu, so a consistent result needs a table
// with no writes in progress.
func (t *Table) CheckRunTrackerAgainstTable(ctx context.Context) error {
	if t.closed.Load() {
		return queue.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var errs []error
	add := func(err error) {
		if len(errs) < 32 {
			errs = append(errs, err)
		}
	}
	snap, err := t.RunTrackerSnapshotErr()
	if err != nil {
		return err
	}
	tracked := make(map[[16]byte]struct{}, len(snap))
	finalizingTracked := make(map[[16]byte]struct{})
	for i := range snap {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := &snap[i]
		tracked[e.GroupID] = struct{}{}
		if e.Finalizing {
			finalizingTracked[e.GroupID] = struct{}{}
		}
		counted := make(map[queue.ItemKey]struct{}, len(e.Items))
		for _, it := range e.Items {
			counted[it.ItemIDHash] = struct{}{}
			live, err := t.jobLive(it.ItemIDHash)
			if err != nil {
				return err
			}
			if !live {
				add(fmt.Errorf("run %x counts job %x that is not in the table", e.GroupID, it.ItemIDHash))
			}
		}
		if e.FinalizeOnEmpty {
			liveJobs, err := t.liveRunJobs(e.GroupID, e.Scope.L4)
			if err != nil {
				return err
			}
			for k := range liveJobs {
				if _, ok := counted[k]; !ok {
					add(fmt.Errorf("run %x does not count its live job %x", e.GroupID, k))
				}
			}
		}
		fLive, err := t.finalizeLive(e.GroupID)
		if err != nil {
			return err
		}
		switch {
		case e.Finalizing && !fLive:
			add(fmt.Errorf("run %x is Finalizing with no live finalize job", e.GroupID))
		case !e.Finalizing && fLive:
			add(fmt.Errorf("run %x has a live finalize job and is not Finalizing", e.GroupID))
		}
		if e.FinalizeOnEmpty && !e.Finalizing && len(e.Items) == 0 {
			add(fmt.Errorf("run %x has no jobs and no finalize job", e.GroupID))
		}
	}
	matF := t.finalizeJobsInMemory()
	matSet := make(map[[16]byte]struct{}, len(matF))
	for _, gid := range matF {
		matSet[gid] = struct{}{}
		if _, ok := tracked[gid]; !ok {
			add(fmt.Errorf("finalize job of run %x has no tracked run", gid))
		}
	}
	pendF := t.pendingFinalizes.Snapshot()
	pendSet := make(map[[16]byte]struct{}, len(pendF))
	for _, pe := range pendF {
		pendSet[pe.GroupID] = struct{}{}
		if _, ok := finalizingTracked[pe.GroupID]; !ok {
			add(fmt.Errorf("pending finalize job of run %x has no Finalizing tracked run", pe.GroupID))
		}
		if _, dup := matSet[pe.GroupID]; dup {
			add(fmt.Errorf("run %x has finalize job in both materialized queue and pendingFinalizes", pe.GroupID))
		}
	}
	if t.coldIdx != nil && t.evictedPendingFinCount.Load() > 0 {
		maxValid, aborted := t.coldIdxReadState()
		coldPend, err := t.listAllColdPendingFinalizes(maxValid, aborted)
		if err != nil {
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return queue.ErrClosed
			}
			return err
		}
		if int64(len(coldPend)) != t.evictedPendingFinCount.Load() {
			add(fmt.Errorf("evictedPendingFinCount=%d != cold pending finalizes=%d", t.evictedPendingFinCount.Load(), len(coldPend)))
		}
		coldPendSet := make(map[[16]byte]struct{}, len(coldPend))
		for _, pf := range coldPend {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, dup := coldPendSet[pf.GroupID]; dup {
				add(fmt.Errorf("cold pending finalizes contains duplicate run %x", pf.GroupID))
			}
			coldPendSet[pf.GroupID] = struct{}{}
			if _, ok := finalizingTracked[pf.GroupID]; !ok {
				add(fmt.Errorf("cold pending finalize job of run %x has no Finalizing tracked run", pf.GroupID))
			}
			if _, dup := matSet[pf.GroupID]; dup {
				add(fmt.Errorf("run %x has finalize job in both materialized queue and cold pending finalizes", pf.GroupID))
			}
			if _, dup := pendSet[pf.GroupID]; dup {
				add(fmt.Errorf("run %x has finalize job in both DRAM pendingFinalizes and cold pending finalizes", pf.GroupID))
			}
		}
	}
	wantFinBytes := int64(len(matF)) * finalizeArenaAllocBytes()
	if got := t.arena.FinalizeAllocatedBytes(); got != wantFinBytes {
		add(fmt.Errorf("finalizePoolAllocatedBytes=%d != %d", got, wantFinBytes))
	}
	return errors.Join(errs...)
}

// liveRunJobs returns the keys of the live non-F jobs of groupID under l4 in
// memory and in cold storage.
func (t *Table) liveRunJobs(groupID [16]byte, l4 [16]byte) (map[queue.ItemKey]struct{}, error) {
	out := make(map[queue.ItemKey]struct{})
	fKey := queue.FinalizeItemKey(groupID)
	t.trackerMu.Lock()
	refs := t.tracker.GetGroup(groupID)
	var transit []inTransitColdItem
	for _, it := range t.inTransitCold {
		if it.Item.GroupID == groupID {
			transit = append(transit, it)
		}
	}
	t.trackerMu.Unlock()
	for _, ref := range refs {
		if ref.ItemIDHash == fKey {
			continue
		}
		ptr, ok := t.ptrReg.Lookup(ref.PointerHash)
		if !ok || ptr.Scope.L4 != l4 || queue.IsFinalizePointer(ptr) {
			continue
		}
		if t.tombstones.HasAny() && t.tombstones.IsColdItemCanceled(l4, ref.PointerHash, groupID, ref.ItemIDHash, ref.EnqueueLSN, ref.mutLSN()) {
			continue
		}
		out[ref.ItemIDHash] = struct{}{}
	}
	for _, it := range transit {
		if it.Item.ItemIDHash == fKey || it.Pointer.Scope.L4 != l4 || queue.IsFinalizePointer(it.Pointer) {
			continue
		}
		if t.tombstones.IsColdItemDead(l4, it.Pointer.PointerHash(), groupID, it.Item.ItemIDHash, it.Item.EnqueueLSN, coldItemMutLSN(&it.Item)) {
			continue
		}
		out[it.Item.ItemIDHash] = struct{}{}
	}
	if t.coldIdx == nil || t.coldItemCount.Load() <= 0 {
		return out, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	ents, err := t.coldIdx.ItemsByGroup(groupID, maxValid, aborted)
	if err != nil {
		return nil, err
	}
	for _, ent := range ents {
		if ent.ItemIDHash == fKey {
			continue
		}
		if _, ok := out[ent.ItemIDHash]; ok {
			continue
		}
		live, err := t.jobLive(ent.ItemIDHash)
		if err != nil {
			return nil, err
		}
		if !live {
			continue
		}
		ptr, ok, pErr := t.resolvePointerKey(ent.PointerHash)
		if pErr != nil {
			return nil, pErr
		}
		if !ok || ptr.Scope.L4 != l4 || queue.IsFinalizePointer(ptr) {
			continue
		}
		out[ent.ItemIDHash] = struct{}{}
	}
	return out, nil
}

// finalizeJobsInMemory returns the GroupIDs of every F in the hot window, L0
// and InProg.
func (t *Table) finalizeJobsInMemory() [][16]byte {
	var out [][16]byte
	for i := range t.stripes {
		st := &t.stripes[i]
		var ptrs []queue.PointerKey
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !queue.IsFinalizePointer(ptr) {
				continue
			}
			ptrs = append(ptrs, ptr)
			ps.hw.ForEach(func(e hotEntry) bool {
				if e.Flags&queue.ItemFlagFinalize != 0 {
					out = append(out, e.GroupID)
				}
				return true
			})
		}
		st.mu.Unlock()
		for _, ptr := range ptrs {
			for _, ent := range t.l0.PeekForPointer(ptr, 0, 0) {
				if ent.Entry.Flags&queue.ItemFlagFinalize != 0 {
					out = append(out, ent.Entry.GroupID)
				}
			}
		}
	}
	for _, e := range t.inProg.Snapshot() {
		if e.Flags&queue.ItemFlagFinalize != 0 {
			out = append(out, e.GroupID)
		}
	}
	return out
}

// AddPhantomRunTrackerJobForTest counts key under the tracked run groupID with
// no job in the table, which is the state a missed removal leaves.  it exists
// so tests outside this package can check the reconcile pass.  it returns
// false when groupID is not tracked or key is already counted.
func (t *Table) AddPhantomRunTrackerJobForTest(groupID [16]byte, key queue.ItemKey, ptrHash coldqueue.PointerHash) bool {
	t.cmu.Lock()
	defer t.cmu.Unlock()
	t.runs.mu.Lock()
	defer t.runs.mu.Unlock()
	rIdx, ok := t.runs.runIdx[groupID]
	if !ok {
		return false
	}
	if _, counted := t.runs.itemToIdx[key]; counted {
		return false
	}
	return t.runs.addItemLocked(rIdx, key, ptrHash)
}
