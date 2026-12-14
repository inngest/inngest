package engine

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	reconcileFollowerShardID uint32 = 21
	reconcileFollowerTerm    uint64 = 2
	reconcileArenaBytes      int64  = 1 << 20
)

// reconcileHarness is a leader Table on a LocalLog with cold storage and a
// Pebble cold index, and a DeferApply follower Shard that receives the
// leader's WAL records.  both have a bounded arena.
type reconcileHarness struct {
	t            *testing.T
	clk          *sim.SimClock
	leader       *Table
	log          *LocalLog
	cold         *coldqueue.ODirectFIFOWheelStore
	fol            *Shard
	replicatedTo   uint64
	replicatedHash uint64
}

func newReconcileHarness(t *testing.T) *reconcileHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(4242))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	t.Cleanup(func() { _ = cold.Close() })
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/reconcile-leader-idx",
		FS:            vfs.NewMem(),
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	log := NewLocalLog()
	leader, err := NewTable(TableOptions{
		VShard:        1,
		Log:           log,
		Clock:         clk,
		Cold:          cold,
		ColdIndex:     idx,
		ArenaMaxBytes: reconcileArenaBytes,
		MaxKHot:       2,
		MinKHot:       1,
		PoisonOnFree:  true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(leader)
	t.Cleanup(func() { _ = leader.Close() })

	walFS := sim.NewSimFS(sim.NewRand(4243))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	fColdFS := sim.NewSimFS(sim.NewRand(4244))
	fColdFS.SetRequireAlignedIO(coldqueue.PageSize)
	fCold, err := coldqueue.Open(coldqueue.Options{
		FS:     fColdFS,
		Clock:  clk,
		SyncIO: true,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open follower: %v", err)
	}
	fIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/reconcile-follower-idx",
		FS:            vfs.NewMem(),
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		_ = fCold.Close()
		t.Fatalf("OpenPebbleColdIndex follower: %v", err)
	}
	fol, err := OpenShard(ctx, ShardOptions{
		ShardID:       reconcileFollowerShardID,
		VShard:        coldqueue.VShardID(reconcileFollowerShardID),
		WAL:           w,
		Cold:          fCold,
		ColdIndex:     fIdx,
		Clock:         clk,
		StartFenced:   true,
		DeferApply:    true,
		ArenaMaxBytes: reconcileArenaBytes,
		MaxKHot:       2,
		MinKHot:       1,
		PoisonOnFree:  true,
	})
	if err != nil {
		_ = fIdx.Close()
		_ = fCold.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	t.Cleanup(func() { _ = fol.Close() })
	fol.UnfenceFollower(reconcileFollowerTerm)

	return &reconcileHarness{
		t:      t,
		clk:    clk,
		leader: leader,
		log:    log,
		cold:   cold,
		fol:    fol,
	}
}

// replicate sends every committed leader record to the follower and waits
// until the follower applied them.
func (h *reconcileHarness) replicate() {
	h.t.Helper()
	recs := h.log.RecordsAfter(h.replicatedTo)
	if len(recs) == 0 {
		return
	}
	walRecs := make([]wal.Record, len(recs))
	prevHash := h.replicatedHash
	for i, r := range recs {
		hash := wal.NextPrefixHash(prevHash, reconcileFollowerTerm, r.LSN, DefaultQueueRecordType, r.Payload)
		prevHash = hash
		walRecs[i] = wal.Record{
			Type:       DefaultQueueRecordType,
			ShardID:    reconcileFollowerShardID,
			Term:       reconcileFollowerTerm,
			LSN:        r.LSN,
			Payload:    r.Payload,
			PrefixHash: hash,
		}
	}
	last := recs[len(recs)-1].LSN
	if err := h.fol.ApplyReplicatedWithCommit(walRecs, last); err != nil {
		h.t.Fatalf("follower ApplyReplicatedWithCommit(%d): %v", last, err)
	}
	h.replicatedTo = last
	h.replicatedHash = prevHash
	waitUntil(h.t, 10*time.Second, nil, func() bool {
		return h.fol.AppliedLSN() >= last && !h.fol.HasPendingApply()
	}, fmt.Sprintf("follower apply to %d (applied=%d err=%v)", last, h.fol.AppliedLSN(), h.fol.Table().LastApplyError()))
}

// both runs fn on the leader and on the follower table under cmu.
func (h *reconcileHarness) both(fn func(tbl *Table)) {
	h.t.Helper()
	for _, tbl := range []*Table{h.leader, h.fol.Table()} {
		tbl.cmu.Lock()
		fn(tbl)
		tbl.cmu.Unlock()
	}
}

// reconcile runs one reconcile pass on the leader, replicates, and returns
// the pass stats.
func (h *reconcileHarness) reconcile() ReconcileStats {
	h.t.Helper()
	stats, err := h.leader.ReconcileRunTracker(context.Background(), ReconcileOptions{
		StripesPerPass: queue.StripeCount,
	})
	if err != nil {
		h.t.Fatalf("ReconcileRunTracker: %v", err)
	}
	h.replicate()
	return stats
}

// assertConverged checks that both replicas are healthy, pass the
// tracker-vs-table invariant, and have equal trackers.
func (h *reconcileHarness) assertConverged() {
	h.t.Helper()
	h.replicate()
	ctx := context.Background()
	fTbl := h.fol.Table()
	for name, tbl := range map[string]*Table{
		"leader":   h.leader,
		"follower": fTbl,
	} {
		if err := tbl.VerifyRunTrackerInvariants(); err != nil {
			h.t.Fatalf("%s VerifyRunTrackerInvariants: %v", name, err)
		}
		if err := tbl.CheckRunTrackerAgainstTable(ctx); err != nil {
			h.t.Fatalf("%s CheckRunTrackerAgainstTable: %v", name, err)
		}
		if err := tbl.LastColdIdxFatalError(); err != nil {
			h.t.Fatalf("%s LastColdIdxFatalError: %v", name, err)
		}
		if err := tbl.LastApplyError(); err != nil {
			h.t.Fatalf("%s LastApplyError: %v", name, err)
		}
	}
	if err := h.fol.UnhealthyError(); err != nil {
		h.t.Fatalf("follower UnhealthyError: %v", err)
	}
	if !RunTrackerSnapshotsEqual(h.leader.RunTrackerSnapshot(), fTbl.RunTrackerSnapshot()) {
		h.t.Fatalf("trackers differ:\nleader   %+v\nfollower %+v", h.leader.RunTrackerSnapshot(), fTbl.RunTrackerSnapshot())
	}
	if h.leader.RunTrackerDigest() != fTbl.RunTrackerDigest() {
		h.t.Fatal("tracker digests differ")
	}
	if h.leader.ReservedFinalizeBytes() != fTbl.ReservedFinalizeBytes() {
		h.t.Fatalf("reserved finalize bytes leader=%d follower=%d", h.leader.ReservedFinalizeBytes(), fTbl.ReservedFinalizeBytes())
	}
}

// startRun enqueues, claims and confirms a FinalizeOnEmpty Start job on the
// leader and replicates.  it returns the Start key and lease token.
func (h *reconcileHarness) startRun(ptr queue.PointerKey, runID [16]byte, id string) (queue.ItemKey, uint64) {
	h.t.Helper()
	key, token := confirmedFinalizeStart(h.t, h.leader, h.clk, ptr, runID, id)
	h.replicate()
	return key, token
}

func (h *reconcileHarness) ack(key queue.ItemKey, token uint64) {
	h.t.Helper()
	if err := h.leader.AckLease(context.Background(), queue.AckLeaseReq{
		ItemIDHash: key,
		LeaseToken: token,
		ClientID:   "w1",
	}); err != nil {
		h.t.Fatalf("AckLease: %v", err)
	}
	h.replicate()
}

// claimFinalize leases the F of runID on the leader and replicates.
func (h *reconcileHarness) claimFinalize(sc queue.ScopePath, runID [16]byte) uint64 {
	h.t.Helper()
	cl, err := h.leader.ClaimBatch(context.Background(), queue.ClaimBatchReq{
		Pointer:    queue.FinalizePointer(sc),
		MaxItems:   1,
		LeaseTTLMS: 10_000,
		ClientID:   "w1",
	})
	if err != nil || len(cl.Items) != 1 || cl.Items[0].GroupID != runID {
		h.t.Fatalf("ClaimBatch(F): items=%+v err=%v", cl.Items, err)
	}
	h.replicate()
	return cl.Items[0].LeaseToken
}

// loseLeasedFinalize removes the leased F of runID from the table and leaves
// the run tracker alone, on one table.  the caller locks cmu.
func loseLeasedFinalize(t *testing.T, tbl *Table, runID [16]byte, token uint64) {
	t.Helper()
	m := Mutation{
		Op:         OpAckLease,
		ItemIDHash: queue.FinalizeItemKey(runID),
		LeaseToken: token,
		NowMS:      tbl.LastAppliedNowMS(),
	}
	acked, _, kept, _, err := tbl.applyAckLeaseLocked(tbl.AppliedLSN(), &m, false, true)
	if err != nil || !acked || kept == InvalidArenaHandle {
		t.Fatalf("applyAckLeaseLocked(F): acked=%v kept=%v err=%v", acked, kept, err)
	}
	if err := tbl.arena.Free(kept); err != nil {
		t.Fatalf("arena.Free: %v", err)
	}
}

func assertInvariantFails(t *testing.T, tbl *Table) {
	t.Helper()
	if err := tbl.CheckRunTrackerAgainstTable(context.Background()); err == nil {
		t.Fatal("CheckRunTrackerAgainstTable must report the injected anomaly")
	}
}

// a run that is Finalizing with no live F gets a new F from the reconcile
// pass, and the repair replicates to the follower.
func TestReconcile_EnqueueFinalizeForLostF(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(31, 1, 1, 931)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 1)
	key, token := h.startRun(ptr, runID, "lost-f-start")
	h.ack(key, token)
	fTok := h.claimFinalize(sc, runID)

	h.both(func(tbl *Table) { loseLeasedFinalize(t, tbl, runID, fTok) })
	assertInvariantFails(t, h.leader)
	assertInvariantFails(t, h.fol.Table())

	stats := h.reconcile()
	if stats.Staged[ReconcileKindEnqueueFinalize] != 1 || stats.TotalStaged() != 1 {
		t.Fatalf("staged = %+v, want one enqueue_finalize", stats.Staged)
	}
	for _, tbl := range []*Table{h.leader, h.fol.Table()} {
		if got := finalizeJobCount(t, tbl, runID); got != 1 {
			t.Fatalf("finalize jobs = %d, want 1", got)
		}
		if got := tbl.RunTrackerStats().Repairs[ReconcileKindEnqueueFinalize]; got != 1 {
			t.Fatalf("enqueue_finalize repairs = %d, want 1", got)
		}
	}
	h.assertConverged()

	// a second pass finds nothing.
	if stats := h.reconcile(); stats.TotalStaged() != 0 {
		t.Fatalf("second pass staged %+v", stats.Staged)
	}

	// the new F finishes the run.
	fTok = h.claimFinalize(sc, runID)
	h.ack(queue.FinalizeItemKey(runID), fTok)
	if ins := h.leader.InspectRun(sc.L4, runID); ins.Tracked {
		t.Fatalf("run still tracked after F ack: %+v", ins)
	}
	h.assertConverged()
}

// a FinalizeOnEmpty run with no counted jobs that missed its transition to
// Finalizing gets its F, from the run's own reservation.
func TestReconcile_EnqueueFinalizeForStuckRun(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(32, 1, 1, 932)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 2)
	key, token := h.startRun(ptr, runID, "stuck-start")

	// the tracker loses the Start job, so its ack does not reach 0.
	h.both(func(tbl *Table) {
		tbl.runs.mu.Lock()
		tbl.runs.unlinkItemFromBothLocked(tbl.runs.itemToIdx[key], true)
		tbl.runs.mu.Unlock()
	})
	h.ack(key, token)
	if got := finalizeJobCount(t, h.leader, runID); got != 0 {
		t.Fatalf("finalize jobs = %d, want 0 before reconcile", got)
	}
	assertInvariantFails(t, h.leader)

	stats := h.reconcile()
	if stats.Staged[ReconcileKindEnqueueFinalize] != 1 {
		t.Fatalf("staged = %+v, want one enqueue_finalize", stats.Staged)
	}
	if ins := h.leader.InspectRun(sc.L4, runID); !ins.Finalizing || ins.NormalJobs != 0 {
		t.Fatalf("InspectRun = %+v, want Finalizing", ins)
	}
	if got := h.leader.ReservedFinalizeBytes(); got != 0 {
		t.Fatalf("ReservedFinalizeBytes = %d, want 0", got)
	}
	h.assertConverged()
}

// a counted job that is not in the table is removed from the tracker.  the
// run reaches 0 and gets its F in the same apply.  a counted job that is only
// in cold storage on the leader is not removed.
func TestReconcile_DropMissingJob(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	sc := makeFullScope(33, 1, 1, 933)
	ptr := makeRunTestPtr(sc, 1)
	ptrCold := makeRunTestPtr(sc, 2)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 3)
	coldRun := makeGroupIDWithTS(h.clk.NowMS(), 4)
	key, token := h.startRun(ptr, runID, "missing-start")
	coldKey, coldTok := h.startRun(ptr, coldRun, "cold-start")

	// coldRun gets jobs that the leader spills to cold storage.
	for i := 0; i < 4; i++ {
		if _, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrCold,
			ItemID:  []byte(fmt.Sprintf("cold-step-%d", i)),
			GroupID: coldRun,
			AtMS:    h.clk.NowMS() + int64(10+i),
			Payload: []byte("step"),
		}); err != nil {
			t.Fatalf("Enqueue cold step %d: %v", i, err)
		}
	}
	h.ack(coldKey, coldTok)
	if err := h.leader.spillPointerUpTo(ptrCold, 1, h.leader.Stats().PersistedCommitLSN); err != nil {
		t.Fatalf("spillPointerUpTo: %v", err)
	}
	if err := h.cold.FlushUpTo(ctx, 1, h.leader.Stats().PersistedCommitLSN); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if h.leader.Stats().ColdItemCount == 0 {
		t.Fatal("expected cold items on the leader")
	}

	phantom := queue.HashItemID([]byte("phantom-job"))
	h.both(func(tbl *Table) {
		tbl.runs.mu.Lock()
		tbl.runs.addItemLocked(tbl.runs.runIdx[runID], phantom, ptr.PointerHash())
		tbl.runs.mu.Unlock()
	})
	h.ack(key, token)
	if ins := h.leader.InspectRun(sc.L4, runID); ins.Finalizing || ins.NormalJobs != 1 {
		t.Fatalf("InspectRun = %+v, want one phantom job", ins)
	}
	assertInvariantFails(t, h.leader)

	stats := h.reconcile()
	if stats.Staged[ReconcileKindDropMissing] != 1 || stats.TotalStaged() != 1 {
		t.Fatalf("staged = %+v, want one drop_missing", stats.Staged)
	}
	for _, tbl := range []*Table{h.leader, h.fol.Table()} {
		if ins := tbl.InspectRun(sc.L4, runID); !ins.Finalizing || ins.NormalJobs != 0 {
			t.Fatalf("InspectRun = %+v, want Finalizing with no jobs", ins)
		}
		if got := finalizeJobCount(t, tbl, runID); got != 1 {
			t.Fatalf("finalize jobs = %d, want 1", got)
		}
		if ins := tbl.InspectRun(sc.L4, coldRun); ins.NormalJobs != 4 {
			t.Fatalf("cold run InspectRun = %+v, want 4 jobs", ins)
		}
	}
	h.assertConverged()
}

// a run that is Finalizing with counted jobs and no live F is re-armed, so
// its F comes when its jobs finish.
func TestReconcile_RearmFinalizingWithJobs(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	sc := makeFullScope(34, 1, 1, 934)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 5)
	key, token := h.startRun(ptr, runID, "rearm-start")
	h.ack(key, token)
	fTok := h.claimFinalize(sc, runID)
	h.both(func(tbl *Table) { loseLeasedFinalize(t, tbl, runID, fTok) })

	step, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("rearm-step"),
		GroupID: runID,
		AtMS:    h.clk.NowMS(),
		Payload: []byte("step"),
	})
	if err != nil {
		t.Fatalf("Enqueue step: %v", err)
	}
	h.replicate()
	if ins := h.leader.InspectRun(sc.L4, runID); !ins.Finalizing || ins.NormalJobs != 1 {
		t.Fatalf("InspectRun = %+v, want Finalizing with one job", ins)
	}

	stats := h.reconcile()
	if stats.Staged[ReconcileKindRearm] != 1 || stats.TotalStaged() != 1 {
		t.Fatalf("staged = %+v, want one rearm", stats.Staged)
	}
	if ins := h.leader.InspectRun(sc.L4, runID); ins.Finalizing || ins.NormalJobs != 1 {
		t.Fatalf("InspectRun = %+v, want re-armed with one job", ins)
	}
	h.assertConverged()

	cl, err := h.leader.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 10_000,
		ClientID:   "w1",
	})
	if err != nil || len(cl.Items) != 1 || cl.Items[0].ItemIDHash != step.ItemIDHash {
		t.Fatalf("ClaimBatch(step): %+v %v", cl.Items, err)
	}
	h.replicate()
	h.ack(step.ItemIDHash, cl.Items[0].LeaseToken)
	if got := finalizeJobCount(t, h.leader, runID); got != 1 {
		t.Fatalf("finalize jobs = %d, want 1", got)
	}
	h.assertConverged()
}

// a live F whose run is not tracked gets its run tracked again as Finalizing,
// so the F handler can finish it.
func TestReconcile_RetrackOrphanFinalize(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(35, 1, 1, 935)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 6)
	key, token := h.startRun(ptr, runID, "orphan-start")
	h.ack(key, token)

	h.both(func(tbl *Table) {
		tbl.runs.mu.Lock()
		tbl.runs.freeRunLocked(tbl.runs.runIdx[runID])
		tbl.runs.mu.Unlock()
	})
	if _, err := h.leader.InspectTrackedRun(sc.L4, runID); err == nil {
		t.Fatal("run must not be tracked after injection")
	}
	assertInvariantFails(t, h.leader)

	stats := h.reconcile()
	if stats.Staged[ReconcileKindRetrackFinalize] != 1 || stats.TotalStaged() != 1 {
		t.Fatalf("staged = %+v, want one retrack_finalize", stats.Staged)
	}
	for _, tbl := range []*Table{h.leader, h.fol.Table()} {
		if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
			t.Fatalf("InspectRun = %+v, want Finalizing with no jobs", ins)
		}
	}
	h.assertConverged()

	fTok := h.claimFinalize(sc, runID)
	h.ack(queue.FinalizeItemKey(runID), fTok)
	if ins := h.leader.InspectRun(sc.L4, runID); ins.Tracked {
		t.Fatalf("run still tracked after F ack: %+v", ins)
	}
	h.assertConverged()
}

// a record that a later op made stale changes nothing on any replica.
func TestReconcile_StaleRecordIsNoOp(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	sc := makeFullScope(36, 1, 1, 936)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 7)
	key, _ := h.startRun(ptr, runID, "stale-start")

	before := h.leader.RunTrackerSnapshot()
	for _, m := range []Mutation{
		{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindEnqueueFinalize,
			GroupID:       runID,
			Pointer:       queue.FinalizePointer(sc),
			NowMS:         h.clk.NowMS(),
		},
		{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindRearm,
			GroupID:       runID,
			Pointer:       queue.FinalizePointer(sc),
			NowMS:         h.clk.NowMS(),
		},
		{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindRetrackFinalize,
			GroupID:       runID,
			Pointer:       queue.FinalizePointer(sc),
			NowMS:         h.clk.NowMS(),
		},
		{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindDropMissing,
			GroupID:       makeGroupIDWithTS(h.clk.NowMS(), 99),
			Pointer:       queue.FinalizePointer(sc),
			NowMS:         h.clk.NowMS(),
			Payload:       encodeReconcileKeys([]queue.ItemKey{key}),
		},
	} {
		if err := h.leader.stageReconcileRecord(ctx, m); err != nil {
			t.Fatalf("stage kind %d: %v", m.ReconcileKind, err)
		}
	}
	h.replicate()
	if !RunTrackerSnapshotsEqual(before, h.leader.RunTrackerSnapshot()) {
		t.Fatal("stale records changed the leader tracker")
	}
	for _, tbl := range []*Table{h.leader, h.fol.Table()} {
		for _, kind := range ReconcileKinds {
			if got := tbl.RunTrackerStats().Repairs[kind]; got != 0 {
				t.Fatalf("%s repairs = %d, want 0", ReconcileKindName(kind), got)
			}
		}
	}
	h.assertConverged()
}

// a deterministic tracker anomaly is counted and leaves the shard healthy,
// and checkpoints keep running.
func TestReconcile_DeterministicAnomalyKeepsShardHealthy(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(37, 1, 1, 937)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 8)
	other := makeGroupIDWithTS(h.clk.NowMS(), 9)
	key, token := h.startRun(ptr, runID, "anomaly-start")

	// the same job is added to a second run on every replica.
	lk := singletonLockKey{
		ScopeL4: sc.L4,
		KeyHash: queue.HashSingletonKey("anomaly-lock"),
	}
	h.both(func(tbl *Table) {
		tbl.runs.OnEnqueue(lk, true, true, other, key, sc, ptr.PointerHash())
	})
	for name, tbl := range map[string]*Table{
		"leader":   h.leader,
		"follower": h.fol.Table(),
	} {
		if got := tbl.RunTrackerStats().Anomalies[RunTrackerAnomalyCrossRunAdd]; got != 1 {
			t.Fatalf("%s cross-run anomalies = %d, want 1", name, got)
		}
		if err := tbl.LastColdIdxFatalError(); err != nil {
			t.Fatalf("%s LastColdIdxFatalError = %v, want nil", name, err)
		}
		if got := tbl.RunTrackerFatalCount(); got != 0 {
			t.Fatalf("%s RunTrackerFatalCount = %d, want 0", name, got)
		}
	}
	if err := h.fol.UnhealthyError(); err != nil {
		t.Fatalf("follower UnhealthyError = %v, want nil", err)
	}
	if _, _, err := h.leader.SpillAndCheckpoint(context.Background(), h.leader.AppliedLSN()); err != nil {
		t.Fatalf("checkpoint after anomaly: %v", err)
	}

	// the job belongs to runID, which no longer counts it.  the reconcile
	// pass counts it under runID again, so runID gets no F while it runs.
	stats := h.reconcile()
	if stats.Staged[ReconcileKindAddMissing] != 1 || stats.TotalStaged() != 1 {
		t.Fatalf("staged = %+v, want one add_missing", stats.Staged)
	}
	for _, tbl := range []*Table{h.leader, h.fol.Table()} {
		if ins := tbl.InspectRun(sc.L4, runID); ins.NormalJobs != 1 || ins.Finalizing {
			t.Fatalf("InspectRun = %+v, want one job", ins)
		}
		if got := finalizeJobCount(t, tbl, runID); got != 0 {
			t.Fatalf("finalize jobs = %d, want 0", got)
		}
	}
	// the job's ack ends runID.
	h.ack(key, token)
	if got := finalizeJobCount(t, h.leader, runID); got != 1 {
		t.Fatalf("finalize jobs = %d, want 1", got)
	}
	h.assertConverged()
}

// a follower whose tracker differs from the primary's reports a digest
// mismatch at the next OpTrackerDigest record.  equal trackers report none.
func TestReconcile_TrackerDigestMismatch(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	sc := makeFullScope(38, 1, 1, 938)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 10)
	h.startRun(ptr, runID, "digest-start")

	stage := func() {
		t.Helper()
		if err := h.leader.StageTrackerDigest(ctx); err != nil {
			t.Fatalf("StageTrackerDigest: %v", err)
		}
		h.replicate()
	}
	stage()
	stage()
	fTbl := h.fol.Table()
	if got := fTbl.RunTrackerStats(); got.DigestChecks != 1 || got.DigestMismatches != 0 {
		t.Fatalf("follower digest checks=%d mismatches=%d, want 1 and 0", got.DigestChecks, got.DigestMismatches)
	}

	fTbl.cmu.Lock()
	fTbl.runs.mu.Lock()
	fTbl.runs.addItemLocked(fTbl.runs.runIdx[runID], queue.HashItemID([]byte("follower-only")), ptr.PointerHash())
	fTbl.runs.mu.Unlock()
	fTbl.cmu.Unlock()
	stage()
	stage()
	if got := fTbl.RunTrackerStats(); got.DigestMismatches != 1 {
		t.Fatalf("follower digest mismatches = %d, want 1", got.DigestMismatches)
	}
	if got := h.leader.RunTrackerStats(); got.DigestMismatches != 0 || got.DigestChecks != 3 {
		t.Fatalf("leader digest checks=%d mismatches=%d, want 3 and 0", got.DigestChecks, got.DigestMismatches)
	}
}

// one pass checks at most MaxRuns runs and stages nothing for healthy runs.
// passes visit every run.
func TestReconcile_PassIsBounded(t *testing.T) {
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 8<<20)
	sc := makeFullScope(39, 1, 1, 939)
	ptr := makeRunTestPtr(sc, 1)
	const runs = 40
	for i := 0; i < runs; i++ {
		confirmedFinalizeStart(t, tbl, clk, ptr, makeGroupIDWithTS(clk.NowMS(), uint64(100+i)), fmt.Sprintf("bounded-%d", i))
	}
	seen := 0
	for pass := 0; pass < 4; pass++ {
		stats, err := tbl.ReconcileRunTracker(context.Background(), ReconcileOptions{
			MaxRuns: 16,
		})
		if err != nil {
			t.Fatalf("ReconcileRunTracker: %v", err)
		}
		if stats.RunsChecked > 16 {
			t.Fatalf("pass %d checked %d runs, want <= 16", pass, stats.RunsChecked)
		}
		if stats.TotalStaged() != 0 {
			t.Fatalf("pass %d staged %+v for healthy runs", pass, stats.Staged)
		}
		seen += stats.RunsChecked
	}
	if seen < runs {
		t.Fatalf("passes checked %d runs, want >= %d", seen, runs)
	}
	if err := tbl.CheckRunTrackerAgainstTable(context.Background()); err != nil {
		t.Fatalf("CheckRunTrackerAgainstTable: %v", err)
	}
}

// the new ops survive the WAL codec, and a malformed record fails to decode.
func TestReconcile_CodecRoundTrip(t *testing.T) {
	sc := makeFullScope(40, 1, 1, 940)
	keys := []queue.ItemKey{
		queue.HashItemID([]byte("a")),
		queue.HashItemID([]byte("b")),
	}
	in := []Mutation{
		{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindDropMissing,
			GroupID:       makeGroupIDWithTS(1000, 1),
			Pointer:       queue.FinalizePointer(sc),
			NowMS:         1234,
			Payload:       encodeReconcileKeys(keys),
		},
		{
			Op:         OpTrackerDigest,
			EnqueueLSN: 77,
			GroupID:    makeGroupIDWithTS(2000, 2),
		},
	}
	enc := AppendMutations(nil, in)
	want := 0
	for i := range in {
		want += mutationWireLen(&in[i])
	}
	if len(enc) != want {
		t.Fatalf("encoded %d bytes, mutationWireLen says %d", len(enc), want)
	}
	out, err := DecodeMutations(nil, enc)
	if err != nil {
		t.Fatalf("DecodeMutations: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("decoded %d mutations", len(out))
	}
	if out[0].ReconcileKind != in[0].ReconcileKind || out[0].GroupID != in[0].GroupID || out[0].Pointer != in[0].Pointer || out[0].NowMS != in[0].NowMS {
		t.Fatalf("reconcile decoded %+v", out[0])
	}
	if got := decodeReconcileKeys(out[0].Payload); len(got) != 2 || got[0] != keys[0] || got[1] != keys[1] {
		t.Fatalf("keys decoded %x", got)
	}
	if out[1].EnqueueLSN != 77 || out[1].GroupID != in[1].GroupID {
		t.Fatalf("digest decoded %+v", out[1])
	}
	bad := AppendMutations(nil, in[:1])
	bad[1] = reconcileKindCount
	if _, err := DecodeMutations(nil, bad); err == nil {
		t.Fatal("unknown reconcile kind must fail to decode")
	}
	if _, err := DecodeMutations(nil, enc[:len(enc)-1]); err == nil {
		t.Fatal("truncated record must fail to decode")
	}
}

// buildSparseRunTracker returns a tracker with runs live runs of one counted
// job each, whose run and item slabs have nine times that capacity.
func buildSparseRunTracker(runs int) *runTracker {
	rt := newRunTracker()
	sc := makeFullScope(41, 1, 1, 941)
	ptr := makeRunTestPtr(sc, 1).PointerHash()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for i := 0; i < runs; i++ {
		var gid [16]byte
		binary.LittleEndian.PutUint64(gid[0:8], uint64(i+1))
		var key queue.ItemKey
		binary.LittleEndian.PutUint64(key[0:8], uint64(i+1))
		key[15] = 0x5A
		rIdx := rt.allocRunLocked(gid, sc, true)
		rt.addItemLocked(rIdx, key, ptr)
	}
	rt.runs = append(make([]trackedRun, 0, 9*len(rt.runs)), rt.runs...)
	rt.items = append(make([]itemNode, 0, 9*len(rt.items)), rt.items...)
	return rt
}

// CompactIfSparse locks the tracker for a bounded time at any size.  above
// runTrackerCompactMaxActive it does not rebuild, and at that size the rebuild
// takes far less than the 20 ms apply budget.
func TestRunTrackerCompactIfSparsePauseIsBounded(t *testing.T) {
	atBound := buildSparseRunTracker(runTrackerCompactMaxActive / 2)
	start := time.Now()
	atBound.CompactIfSparse()
	pause := time.Since(start)
	if cap(atBound.runs) >= 9*(runTrackerCompactMaxActive/2) {
		t.Fatalf("tracker at the bound was not compacted: cap=%d", cap(atBound.runs))
	}
	if err := atBound.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after compaction: %v", err)
	}
	t.Logf("rebuild pause at %d live runs and jobs: %v", runTrackerCompactMaxActive, pause)
	if pause > 20*time.Millisecond && !reconcileRaceEnabled {
		t.Fatalf("rebuild pause %v at the bound exceeds 20ms", pause)
	}

	large := buildSparseRunTracker(500_000)
	start = time.Now()
	large.CompactIfSparse()
	pause = time.Since(start)
	t.Logf("pause at 1,000,000 live runs and jobs: %v", pause)
	if pause > 5*time.Millisecond && !reconcileRaceEnabled {
		t.Fatalf("CompactIfSparse paused %v above the bound", pause)
	}
	if cap(large.runs) < 9*500_000 {
		t.Fatal("tracker above the bound must not be rebuilt")
	}
}

// BenchmarkRunTrackerCompactRebuild measures the full rebuild that
// CompactIfSparse no longer runs above runTrackerCompactMaxActive.  the time
// grows as n log n, so the 1M result times about 12 is the 10M cost.
func BenchmarkRunTrackerCompactRebuild(b *testing.B) {
	for _, runs := range []int{runTrackerCompactMaxActive / 2, 100_000, 500_000} {
		b.Run(fmt.Sprintf("runs=%d", runs), func(b *testing.B) {
			rt := buildSparseRunTracker(runs)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rt.mu.Lock()
				rt.compactRebuildLocked()
				rt.mu.Unlock()
			}
		})
	}
}
