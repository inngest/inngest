package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// newFinalizeReplicaPair returns a leader table bound to its own LocalLog and a
// follower table that receives the leader's WAL records through replicate.
func newFinalizeReplicaPair(t *testing.T, arenaMaxBytes int64) (leader, follower *Table, leaderLog *LocalLog, clk *sim.SimClock, replicate func()) {
	t.Helper()
	clk = sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	open := func() (*Table, *LocalLog) {
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:        1,
			Log:           log,
			Clock:         clk,
			ArenaMaxBytes: arenaMaxBytes,
			MaxKHot:       2,
			MinKHot:       1,
			PoisonOnFree:  true,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		log.BindTable(tbl)
		t.Cleanup(func() { _ = tbl.Close() })
		return tbl, log
	}
	leader, leaderLog = open()
	follower, _ = open()
	var replicatedTo uint64
	replicate = func() {
		t.Helper()
		for _, r := range leaderLog.RecordsAfter(replicatedTo) {
			if err := follower.AddReplicated(r.LSN, r.Payload); err != nil {
				t.Fatalf("follower AddReplicated(%d): %v", r.LSN, err)
			}
			if err := follower.Commit(r.LSN); err != nil {
				t.Fatalf("follower Commit(%d): %v", r.LSN, err)
			}
			follower.SetPersistedCommitLSN(r.LSN)
			if err := follower.Apply(r.LSN); err != nil {
				t.Fatalf("follower Apply(%d): %v", r.LSN, err)
			}
			replicatedTo = r.LSN
		}
	}
	return leader, follower, leaderLog, clk, replicate
}

// fillArenaTo allocates filler chunks in tbl's user-data arena until fewer than
// room bytes stay free under its limit.  it returns the filler handles.
func fillArenaTo(t *testing.T, tbl *Table, room int64) []ArenaHandle {
	t.Helper()
	var hs []ArenaHandle
	for tbl.arena.maxBytes-tbl.arena.AllocatedBytes() >= room {
		h, _, err := tbl.arena.Alloc(64)
		if err != nil {
			t.Fatalf("filler Alloc: %v", err)
		}
		hs = append(hs, h)
	}
	return hs
}

func assertTrackerHealthy(t *testing.T, tbl *Table) {
	t.Helper()
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}
	if err := tbl.LastApplyError(); err != nil {
		t.Fatalf("LastApplyError = %v", err)
	}
	if err := tbl.LastColdIdxFatalError(); err != nil {
		t.Fatalf("LastColdIdxFatalError = %v", err)
	}
}

// a follower whose arena is fuller than the leader's must still apply a lease
// confirm that the leader admitted, track the run, and enqueue F later.
func TestFinalizeApplySafety_FollowerConfirmIgnoresArenaLimit(t *testing.T) {
	ctx := context.Background()
	leader, follower, _, clk, replicate := newFinalizeReplicaPair(t, 1<<20)

	sc := makeFullScope(21, 1, 1, 901)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 1)

	start, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("b2-start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("start"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	cl, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  2000,
		ClientID:    "w1",
	})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(cl.Items), err)
	}
	replicate()

	// the follower has bytes in its user-data arena that the leader does not,
	// for example jobs it has not spilled yet.
	filler := fillArenaTo(t, follower, int64(arenaClassSizes[0]))
	defer func() {
		for _, h := range filler {
			_ = follower.arena.Free(h)
		}
	}()
	if _, _, err := follower.arena.Alloc(64); !errors.Is(err, errArenaOutOfMemory) {
		t.Fatalf("test setup: follower user-data arena still has room: err=%v", err)
	}

	if err := leader.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: start.ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
		LeaseTTLMS: 10_000,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("leader ConfirmLease: %v", err)
	}
	replicate()

	if got, want := follower.AppliedLSN(), leader.AppliedLSN(); got != want {
		t.Fatalf("follower AppliedLSN=%d, leader=%d", got, want)
	}
	if ins := follower.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 1 || ins.Finalizing {
		t.Fatalf("follower InspectRun = %+v, want tracked with one job", ins)
	}
	if !RunTrackerSnapshotsEqual(leader.RunTrackerSnapshot(), follower.RunTrackerSnapshot()) {
		t.Fatal("follower run tracker differs from leader")
	}
	assertTrackerHealthy(t, follower)

	// the ack on a full follower arena must still enqueue F from the reservation.
	if err := leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: start.ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("leader AckLease: %v", err)
	}
	replicate()
	if ins := follower.InspectRun(sc.L4, runID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
		t.Fatalf("follower InspectRun after ack = %+v, want Finalizing", ins)
	}
	if !RunTrackerSnapshotsEqual(leader.RunTrackerSnapshot(), follower.RunTrackerSnapshot()) {
		t.Fatal("follower run tracker differs from leader after ack")
	}
	assertTrackerHealthy(t, follower)
	assertTrackerHealthy(t, leader)
}

// confirmedFinalizeStart enqueues a FinalizeOnEmpty Start job, claims it and
// confirms its lease, so its run is tracked with one job.
func confirmedFinalizeStart(t *testing.T, tbl *Table, clk *sim.SimClock, ptr queue.PointerKey, runID [16]byte, id string) (queue.ItemKey, uint64) {
	t.Helper()
	ctx := context.Background()
	start, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte(id),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("start"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  2000,
		ClientID:    "w1",
	})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(cl.Items), err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: start.ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
		LeaseTTLMS: 10_000,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}
	return start.ItemIDHash, cl.Items[0].LeaseToken
}

// ackWithoutFinalizePrealloc acks the leased job the way a removal path does
// when its prediction found no F to allocate.  it returns the specs that the
// tracker emitted and commits them with no pre-allocated chunk.
func ackWithoutFinalizePrealloc(t *testing.T, tbl *Table, clk *sim.SimClock, key queue.ItemKey, token uint64, beforeCommit func()) []FinalizeSpec {
	t.Helper()
	tbl.cmu.Lock()
	defer tbl.cmu.Unlock()
	lsn := tbl.AppliedLSN() + 1
	m := Mutation{
		Op:         OpAckLease,
		ItemIDHash: key,
		LeaseToken: token,
		NowMS:      clk.NowMS(),
	}
	acked, _, kept, _, err := tbl.applyAckLeaseLocked(lsn, &m, false, true)
	if err != nil || !acked || kept != InvalidArenaHandle {
		t.Fatalf("applyAckLeaseLocked: acked=%v kept=%v err=%v", acked, kept, err)
	}
	specs := tbl.runs.OnItemRemoved(key)
	if beforeCommit != nil {
		beforeCommit()
	}
	tbl.commitFinalizeSpecsLocked(lsn, clk.NowMS(), specs)
	return specs
}

func finalizeJobCount(t *testing.T, tbl *Table, runID [16]byte) int {
	t.Helper()
	it, err := tbl.GetItem(context.Background(), queue.FinalizeItemKey(runID))
	if errors.Is(err, queue.ErrNotFound) {
		return 0
	}
	if err != nil {
		t.Fatalf("GetItem(F): %v", err)
	}
	if it.Flags&queue.ItemFlagFinalize == 0 {
		t.Fatalf("finalize item has flags %x", it.Flags)
	}
	return 1
}

// a finalize spec with no pre-allocated chunk must still enqueue F.
func TestFinalizeApplySafety_SpecWithoutChunkStillEnqueuesF(t *testing.T) {
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 1<<20)
	sc := makeFullScope(22, 1, 1, 902)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 2)
	key, token := confirmedFinalizeStart(t, tbl, clk, ptr, runID, "b3a-start")

	specs := ackWithoutFinalizePrealloc(t, tbl, clk, key, token, nil)
	if len(specs) != 1 {
		t.Fatalf("tracker emitted %d specs, want 1", len(specs))
	}
	if got := finalizeJobCount(t, tbl, runID); got != 1 {
		t.Fatalf("finalize jobs = %d, want 1", got)
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || !ins.Finalizing {
		t.Fatalf("InspectRun = %+v, want Finalizing", ins)
	}
	if got := tbl.FinalizePoolAllocatedBytes(); got != finalizeArenaAllocBytes() {
		t.Fatalf("FinalizePoolAllocatedBytes = %d, want %d", got, finalizeArenaAllocBytes())
	}
	if got := tbl.RunTrackerFatalCount(); got != 0 {
		t.Fatalf("RunTrackerFatalCount = %d, want 0", got)
	}
	assertTrackerHealthy(t, tbl)
}

// when F cannot allocate from the finalize pool immediately, commitFinalizeSpecsLocked
// durably stages F in pendingFinalizes without corrupting the tracker, and
// MaterializePendingFinalizes promotes it once capacity is available.
func TestFinalizeApplySafety_SpecWithoutChunkAllocFailureStagesPending(t *testing.T) {
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 1<<20)
	sc := makeFullScope(23, 1, 1, 903)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 3)
	key, token := confirmedFinalizeStart(t, tbl, clk, ptr, runID, "b3a-fail")

	setClosed := func(v bool) {
		tbl.arena.mu.Lock()
		tbl.arena.closed = v
		tbl.arena.mu.Unlock()
	}
	ackWithoutFinalizePrealloc(t, tbl, clk, key, token, func() { setClosed(true) })
	setClosed(false)

	if err := tbl.LastColdIdxFatalError(); err != nil {
		t.Fatalf("LastColdIdxFatalError = %v, want nil (staged in pendingFinalizes)", err)
	}
	if got := tbl.RunTrackerFatalCount(); got != 0 {
		t.Fatalf("RunTrackerFatalCount = %d, want 0", got)
	}
	if got := tbl.PendingFinalizeCount(); got != 1 {
		t.Fatalf("PendingFinalizeCount = %d, want 1", got)
	}
	if got := tbl.FinalizePoolAllocatedBytes(); got != 0 {
		t.Fatalf("FinalizePoolAllocatedBytes = %d, want 0 while pending", got)
	}
	if st := tbl.Stats(); st.HotItemCount != 0 || st.PendingFinalizeCount != 1 || st.BacklogSize != 1 {
		t.Fatalf("Stats while pending = %+v, want hot=0 pendingFin=1 backlog=1", st)
	}
	if got := finalizeJobCount(t, tbl, runID); got != 1 {
		t.Fatalf("logical finalize jobs via GetItem = %d, want 1 while pending", got)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants while pending: %v", err)
	}
	n, err := tbl.MaterializePendingFinalizes(8)
	if err != nil || n != 1 {
		t.Fatalf("MaterializePendingFinalizes: n=%d err=%v, want 1", n, err)
	}
	if got := tbl.PendingFinalizeCount(); got != 0 {
		t.Fatalf("PendingFinalizeCount after materialize = %d, want 0", got)
	}
	if got := finalizeJobCount(t, tbl, runID); got != 1 {
		t.Fatalf("finalize jobs after materialize = %d, want 1", got)
	}
	assertTrackerHealthy(t, tbl)
}

// a requeue that drops a cancelled job decides the drop with the same
// predicate that allocated F, so F is enqueued from its pre-allocated chunk.
func TestFinalizeApplySafety_RequeueToCancelledPointerPreallocatesF(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 1<<20)
	sc := makeFullScope(24, 1, 1, 904)
	ptr := makeRunTestPtr(sc, 1)
	ptr2 := makeRunTestPtr(sc, 2)
	runID := makeGroupIDWithTS(clk.NowMS(), 4)
	key, token := confirmedFinalizeStart(t, tbl, clk, ptr, runID, "b3a-requeue")

	if err := tbl.CancelPointer(ctx, ptr2); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: key,
		LeaseToken: token,
		NewPointer: &ptr2,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	if got := finalizeJobCount(t, tbl, runID); got != 1 {
		t.Fatalf("finalize jobs = %d, want 1", got)
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
		t.Fatalf("InspectRun = %+v, want Finalizing with no jobs", ins)
	}
	if got := tbl.FinalizePreallocMissCount(); got != 0 {
		t.Fatalf("FinalizePreallocMissCount = %d, want 0", got)
	}
	assertTrackerHealthy(t, tbl)
}

// a second F insert for a run that already has a live F is an anomaly that
// every replica finds.  it is counted, the shard stays healthy, the extra
// chunk is freed and the live F stays.
func TestFinalizeApplySafety_DuplicateFinalizeInsertIsAnomaly(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 1<<20)
	sc := makeFullScope(25, 1, 1, 905)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 5)
	key, token := confirmedFinalizeStart(t, tbl, clk, ptr, runID, "h7-dup")
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: key,
		LeaseToken: token,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}
	if got := finalizeJobCount(t, tbl, runID); got != 1 {
		t.Fatalf("finalize jobs = %d, want 1", got)
	}
	baseFinBytes := tbl.FinalizePoolAllocatedBytes()

	tbl.cmu.Lock()
	idBuf := queue.FinalizeItemIDBuf(runID)
	h, encLen, err := tbl.arena.AllocPackedFinalizeItem(idBuf[:])
	if err != nil {
		tbl.cmu.Unlock()
		t.Fatalf("AllocPackedFinalizeItem: %v", err)
	}
	tbl.insertFinalizeItemLocked(tbl.AppliedLSN()+1, clk.NowMS(), FinalizeSpec{
		GroupID: runID,
		Scope:   sc,
	}, h, encLen)
	tbl.cmu.Unlock()

	if err := tbl.LastColdIdxFatalError(); err != nil {
		t.Fatalf("LastColdIdxFatalError = %v, want nil", err)
	}
	if got := tbl.RunTrackerFatalCount(); got != 0 {
		t.Fatalf("RunTrackerFatalCount = %d, want 0", got)
	}
	if got := tbl.RunTrackerStats().Anomalies[RunTrackerAnomalyDuplicateFinalize]; got != 1 {
		t.Fatalf("duplicate finalize anomalies = %d, want 1", got)
	}
	if got := tbl.FinalizePoolAllocatedBytes(); got != baseFinBytes {
		t.Fatalf("FinalizePoolAllocatedBytes = %d, want %d", got, baseFinBytes)
	}
	if got := finalizeJobCount(t, tbl, runID); got != 1 {
		t.Fatalf("finalize jobs = %d, want 1", got)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}
}

// a GroupJobTracker failure in direct insertFinalizeItemLocked is a fatal
// tracker corruption: the insert changes no queue state and frees its chunk.
func TestFinalizeApplySafety_FinalizeInsertTrackerFailureIsFatal(t *testing.T) {
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 1<<20)
	sc := makeFullScope(26, 1, 1, 906)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 6)
	key, token := confirmedFinalizeStart(t, tbl, clk, ptr, runID, "h7-tracker")

	tbl.cmu.Lock()
	lsn := tbl.AppliedLSN() + 1
	m := Mutation{
		Op:         OpAckLease,
		ItemIDHash: key,
		LeaseToken: token,
		NowMS:      clk.NowMS(),
	}
	acked, _, _, _, err := tbl.applyAckLeaseLocked(lsn, &m, false, true)
	if err != nil || !acked {
		tbl.cmu.Unlock()
		t.Fatalf("applyAckLeaseLocked: acked=%v err=%v", acked, err)
	}
	specs := tbl.runs.OnItemRemoved(key)
	baseFinBytes := tbl.FinalizePoolAllocatedBytes()
	idBuf := queue.FinalizeItemIDBuf(runID)
	h, encLen, err := tbl.arena.AllocPackedFinalizeItem(idBuf[:])
	if err != nil {
		tbl.cmu.Unlock()
		t.Fatalf("AllocPackedFinalizeItem: %v", err)
	}
	tbl.trackerMu.Lock()
	saved := tbl.tracker.tbl
	tbl.tracker.tbl = nil
	tbl.trackerMu.Unlock()
	tbl.insertFinalizeItemLocked(lsn, clk.NowMS(), specs[0], h, encLen)
	tbl.trackerMu.Lock()
	tbl.tracker.tbl = saved
	tbl.trackerMu.Unlock()
	tbl.cmu.Unlock()

	if !errors.Is(tbl.LastColdIdxFatalError(), ErrRunTrackerCorrupt) {
		t.Fatalf("LastColdIdxFatalError = %v, want ErrRunTrackerCorrupt", tbl.LastColdIdxFatalError())
	}
	if shard.Classify(tbl.LastColdIdxFatalError()) != shard.ClassFatalStorage {
		t.Fatal("tracker failure must count as a fatal shard error")
	}
	if got := tbl.RunTrackerFatalCount(); got != 1 {
		t.Fatalf("RunTrackerFatalCount = %d, want 1", got)
	}
	if got := tbl.FinalizePoolAllocatedBytes(); got != baseFinBytes {
		t.Fatalf("FinalizePoolAllocatedBytes = %d, want %d", got, baseFinBytes)
	}
	if got := finalizeJobCount(t, tbl, runID); got != 0 {
		t.Fatalf("finalize jobs = %d, want 0", got)
	}
	if err := tbl.runs.VerifyInvariants(); err != nil {
		t.Fatalf("runs.VerifyInvariants: %v", err)
	}
}

// a job counted under one run and added to another is an anomaly that every
// replica finds.  it is counted and the shard stays healthy.  a singleton-only
// old run with no jobs left is freed.
func TestFinalizeApplySafety_CrossRunAddIsAnomaly(t *testing.T) {
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 1<<20)
	sc := makeFullScope(27, 1, 1, 907)
	p1 := makeRunTestPtr(sc, 1).PointerHash()
	p2 := makeRunTestPtr(sc, 2).PointerHash()
	shared := queue.HashItemID([]byte("h7-shared"))
	g1 := makeGroupIDWithTS(clk.NowMS(), 7)
	g2 := makeGroupIDWithTS(clk.NowMS(), 8)
	lk1 := singletonLockKey{
		ScopeL4: sc.L4,
		KeyHash: queue.HashSingletonKey("h7-k1"),
	}
	lk2 := singletonLockKey{
		ScopeL4: sc.L4,
		KeyHash: queue.HashSingletonKey("h7-k2"),
	}

	tbl.runs.OnEnqueue(lk1, true, true, g1, shared, sc, p1)
	if got := tbl.RunTrackerFatalCount(); got != 0 {
		t.Fatalf("RunTrackerFatalCount = %d, want 0", got)
	}
	tbl.runs.OnEnqueue(lk2, true, true, g2, shared, sc, p2)

	if err := tbl.LastColdIdxFatalError(); err != nil {
		t.Fatalf("LastColdIdxFatalError = %v, want nil", err)
	}
	if got := tbl.RunTrackerFatalCount(); got != 0 {
		t.Fatalf("RunTrackerFatalCount = %d, want 0", got)
	}
	if got := tbl.RunTrackerStats().Anomalies[RunTrackerAnomalyCrossRunAdd]; got != 1 {
		t.Fatalf("cross-run anomalies = %d, want 1", got)
	}
	if ins := tbl.InspectRun(sc.L4, g1); ins.Tracked {
		t.Fatalf("old singleton-only run should be freed, got %+v", ins)
	}
	if ins := tbl.InspectRun(sc.L4, g2); !ins.Tracked || ins.NormalJobs != 1 {
		t.Fatalf("new run should count the job, got %+v", ins)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}
}

// every combination of the four tracked-run flags survives the 0x13 encoder
// and decoder.  restore accepts exactly the combinations the tracker can
// produce, and a reserved flag bit fails the decode.
func TestFinalizeApplySafety_TrackedRunFlagsRoundTrip(t *testing.T) {
	sc := makeFullScope(28, 1, 1, 908)
	ph := makeRunTestPtr(sc, 1).PointerHash()
	for mask := 0; mask < 16; mask++ {
		e := RunTrackerSnapshotEntry{
			GroupID:                   makeGroupIDWithTS(1000, uint64(mask+1)),
			Scope:                     sc,
			FinalizeOnEmpty:           mask&1 != 0,
			Finalizing:                mask&2 != 0,
			HasSingleton:              mask&4 != 0,
			SawEnqueueWhileFinalizing: mask&8 != 0,
			Items: []RunTrackerSnapshotItem{{
				ItemIDHash:  queue.HashItemID([]byte{byte(mask)}),
				PointerHash: ph,
			}},
		}
		if e.HasSingleton {
			e.SingletonKey = queue.HashSingletonKey("k")
		}
		raw := encodeCheckpointPayload(&ckptSnapshot{
			TrackedRuns: []RunTrackerSnapshotEntry{e},
		})
		got, err := decodeCheckpointPayload(raw)
		if err != nil {
			t.Fatalf("mask %04b: decode: %v", mask, err)
		}
		if len(got.TrackedRuns) != 1 || !RunTrackerSnapshotsEqual(got.TrackedRuns, []RunTrackerSnapshotEntry{e}) {
			t.Fatalf("mask %04b: decoded %+v, want %+v", mask, got.TrackedRuns, e)
		}

		valid := (!e.Finalizing || e.FinalizeOnEmpty) &&
			(!e.SawEnqueueWhileFinalizing || e.Finalizing) &&
			(e.FinalizeOnEmpty || e.HasSingleton)
		rt := newRunTracker()
		rErr := rt.Restore(got.TrackedRuns)
		if valid {
			if rErr != nil {
				t.Fatalf("mask %04b: Restore: %v", mask, rErr)
			}
			if !RunTrackerSnapshotsEqual(rt.Snapshot(), got.TrackedRuns) {
				t.Fatalf("mask %04b: restored snapshot differs", mask)
			}
			if err := rt.VerifyInvariants(); err != nil {
				t.Fatalf("mask %04b: VerifyInvariants: %v", mask, err)
			}
		} else if !errors.Is(rErr, errBadCheckpoint) {
			t.Fatalf("mask %04b: Restore = %v, want errBadCheckpoint", mask, rErr)
		}

		if !e.HasSingleton {
			// the flag byte comes right before the item count, one item, and the
			// fixed 80-byte empty v1 trailer.
			const emptyTrailerLen = 24 + 4 + 16 + 32 + 4
			bad := append([]byte(nil), raw...)
			bad[len(bad)-emptyTrailerLen-4-32-1] |= 1 << 4
			if _, err := decodeCheckpointPayload(bad); !errors.Is(err, errBadCheckpoint) {
				t.Fatalf("mask %04b: reserved flag bit decode = %v, want errBadCheckpoint", mask, err)
			}
		}
	}
}

// MutateItemByID(Delete) of a leased job is allowed unless UnleasedOnly is
// set.  deleting the last job of a tracked run enqueues F.
func TestFinalizeApplySafety_MutateDeleteOfLeasedJobEnqueuesF(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 1<<20)
	sc := makeFullScope(29, 1, 1, 909)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 9)
	key, _ := confirmedFinalizeStart(t, tbl, clk, ptr, runID, "b3c-delete")

	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   key,
		Delete:       true,
		UnleasedOnly: true,
	}); !errors.Is(err, queue.ErrItemLeased) {
		t.Fatalf("MutateItemByID(Delete, UnleasedOnly) = %v, want ErrItemLeased", err)
	}
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: key,
		Delete:     true,
	}); err != nil {
		t.Fatalf("MutateItemByID(Delete): %v", err)
	}
	if _, err := tbl.GetItem(ctx, key); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("GetItem(start) = %v, want ErrNotFound", err)
	}
	if got := finalizeJobCount(t, tbl, runID); got != 1 {
		t.Fatalf("finalize jobs = %d, want 1", got)
	}
	assertTrackerHealthy(t, tbl)
}
