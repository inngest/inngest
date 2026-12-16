package engine

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// getCountingColdIndex counts GetItem calls so a test can prove that an apply
// path makes no cold index read.
// postCommitUnknownWith reports whether err is the outcome unknown error of a
// committed record whose apply failed on this replica with cause.  the cause
// is kept only as text.
func postCommitUnknownWith(err, cause error) bool {
	return errors.Is(err, queue.ErrMutationOutcomeUnknown) && !errors.Is(err, cause) && strings.Contains(err.Error(), cause.Error())
}

type getCountingColdIndex struct {
	ColdIndex
	gets atomic.Int64
}

func (c *getCountingColdIndex) GetItem(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	c.gets.Add(1)
	return c.ColdIndex.GetItem(itemKey, maxValidEpoch, aborted)
}

func (c *getCountingColdIndex) GetItemsBatch(itemKeys []queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([]ColdItemLookupResult, error) {
	c.gets.Add(int64(len(itemKeys)))
	return c.ColdIndex.GetItemsBatch(itemKeys, maxValidEpoch, aborted)
}

type structuralReplica struct {
	tbl *Table
	log *LocalLog
	idx *getCountingColdIndex
}

// newStructuralReplicaPair returns a leader and a follower that each own a
// cold store and a cold index, so each replica spills on its own schedule.
// replicate copies the leader's new WAL records to the follower.
func newStructuralReplicaPair(t *testing.T, arenaMaxBytes int64) (leader, follower structuralReplica, clk *sim.SimClock, replicate func()) {
	t.Helper()
	clk = sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	seed := uint64(7300)
	open := func() structuralReplica {
		seed++
		fs := sim.NewSimFS(sim.NewRand(seed))
		fs.SetRequireAlignedIO(coldqueue.PageSize)
		cold, err := coldqueue.Open(coldqueue.Options{
			FS:     fs,
			Clock:  clk,
			SyncIO: true,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		t.Cleanup(func() { _ = cold.Close() })
		idx := &getCountingColdIndex{ColdIndex: NewMemColdIndex()}
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:        1,
			Log:           log,
			Clock:         clk,
			Cold:          cold,
			ColdIndex:     idx,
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
		return structuralReplica{
			tbl: tbl,
			log: log,
			idx: idx,
		}
	}
	leader = open()
	follower = open()
	var replicatedTo uint64
	replicate = func() {
		t.Helper()
		for _, r := range leader.log.RecordsAfter(replicatedTo) {
			if err := follower.tbl.AddReplicated(r.LSN, r.Payload); err != nil {
				t.Fatalf("follower AddReplicated(%d): %v", r.LSN, err)
			}
			if err := follower.tbl.Commit(r.LSN); err != nil {
				t.Fatalf("follower Commit(%d): %v", r.LSN, err)
			}
			follower.tbl.SetPersistedCommitLSN(r.LSN)
			if err := follower.tbl.Apply(r.LSN); err != nil {
				t.Fatalf("follower Apply(%d): %v", r.LSN, err)
			}
			replicatedTo = r.LSN
		}
	}
	return leader, follower, clk, replicate
}

// hotItemKeys returns the sorted ItemKeys in ptr's head window.
func hotItemKeys(tbl *Table, ptr queue.PointerKey) []queue.ItemKey {
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []queue.ItemKey
	if ps := st.ptrs[ptr]; ps != nil {
		ps.hw.ForEach(func(e hotEntry) bool {
			out = append(out, e.ItemIDHash)
			return true
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return string(out[i][:]) < string(out[j][:])
	})
	return out
}

// spillPointerKeepingPendingDrops spills ptr's head window down to one job
// while the deferred cold drops stay queued, then runs those drops.  this is
// the order a replica sees when coldGateMu is busy while records apply.
func spillPointerKeepingPendingDrops(t *testing.T, tbl *Table, ptr queue.PointerKey) {
	t.Helper()
	if err := tbl.spillPointerUpToLocked(ptr, 1, tbl.persistedCommitLSN.Load()); err != nil {
		t.Fatalf("spillPointerUpToLocked: %v", err)
	}
	if tbl.Stats().ColdItemCount == 0 {
		t.Fatal("test setup: nothing spilled to cold")
	}
	tbl.drainPendingColdOpsUnderGateLocked()
}

func refillAll(t *testing.T, tbl *Table, ptr queue.PointerKey) {
	t.Helper()
	for i := 0; i < 8 && tbl.Stats().ColdItemCount > 0; i++ {
		if err := tbl.refillPointerFromCold(context.Background(), ptr, 16, 16); err != nil {
			t.Fatalf("refillPointerFromCold: %v", err)
		}
	}
}

// a successor of a bulk-cancelled run that is enqueued after the rule is a
// live, counted job.  a replica that spills it and then runs the deferred
// bulk drop must keep it, so both replicas keep the same jobs and trackers.
func TestFinalizeStructural_BulkCancelSuccessorSurvivesDeferredDrop(t *testing.T) {
	ctx := context.Background()
	leader, follower, clk, replicate := newStructuralReplicaPair(t, 8<<20)

	sc := makeFullScope(41, 1, 1, 4101)
	ptr := makeRunTestPtr(sc, 1)
	now := clk.NowMS()
	runID := makeGroupIDWithTS(now, 1)
	confirmedFinalizeStart(t, leader.tbl, clk, ptr, runID, "b4-start")
	replicate()

	if err := leader.tbl.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: sc.L4,
		StartMS:    now - 1000,
		EndMS:      now + 60_000,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	if ins := leader.tbl.InspectRun(sc.L4, runID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
		t.Fatalf("leader InspectRun after BulkCancel = %+v, want Finalizing with no jobs", ins)
	}

	// coldGateMu stays locked on the follower, so its deferred drop for the
	// rule stays queued until after the successors spill.
	follower.tbl.coldGateMu.Lock()
	locked := true
	defer func() {
		if locked {
			follower.tbl.coldGateMu.Unlock()
		}
	}()
	replicate()

	for i, id := range []string{"b4-s1", "b4-s2", "b4-s3"} {
		if _, err := leader.tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			GroupID: runID,
			AtMS:    now + int64(i),
			Payload: []byte("step"),
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}
	replicate()
	spillPointerKeepingPendingDrops(t, follower.tbl, ptr)
	follower.tbl.coldGateMu.Unlock()
	locked = false

	refillAll(t, follower.tbl, ptr)
	refillAll(t, leader.tbl, ptr)

	lk, fk := hotItemKeys(leader.tbl, ptr), hotItemKeys(follower.tbl, ptr)
	if len(lk) != 3 || len(fk) != 3 {
		t.Fatalf("hot successors leader=%d follower=%d, want 3 on both", len(lk), len(fk))
	}
	for i := range lk {
		if lk[i] != fk[i] {
			t.Fatalf("leader and follower keep different successors")
		}
	}
	for _, r := range []structuralReplica{leader, follower} {
		if ins := r.tbl.InspectRun(sc.L4, runID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 3 {
			t.Fatalf("InspectRun = %+v, want Finalizing with 3 jobs", ins)
		}
	}
	if !RunTrackerSnapshotsEqual(leader.tbl.RunTrackerSnapshot(), follower.tbl.RunTrackerSnapshot()) {
		t.Fatal("follower run tracker differs from leader")
	}
	if l, f := leader.tbl.Stats().BacklogSize, follower.tbl.Stats().BacklogSize; l != f {
		t.Fatalf("BacklogSize leader=%d follower=%d", l, f)
	}
	assertTrackerHealthy(t, leader.tbl)
	assertTrackerHealthy(t, follower.tbl)
}

// applyRaw stages muts as one WAL record with no staging checks and returns
// its apply outcome, the way a follower applies a record that an older or
// faulty primary wrote.
func applyRaw(t *testing.T, tbl *Table, muts []Mutation) *applyOutcome {
	t.Helper()
	rec, err := tbl.prepareOverlayRec(muts, true)
	if err != nil {
		t.Fatalf("prepareOverlayRec: %v", err)
	}
	s, err := tbl.stagePreparedLocked(rec)
	if err != nil {
		t.Fatalf("stagePreparedLocked: %v", err)
	}
	if err := tbl.log.Finish(context.Background(), s); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	out := tbl.waitOverlayOutcome(s.LSN, rec)
	tbl.releaseOverlayRec(rec)
	return out
}

// claimOne claims one job of ptr with a provisional or confirmed lease.
func claimOne(t *testing.T, tbl *Table, ptr queue.PointerKey, provisional bool) queue.ClaimedItem {
	t.Helper()
	cl, err := tbl.ClaimBatch(context.Background(), queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		Provisional: provisional,
		LeaseTTLMS:  10_000,
		ClientID:    "w1",
	})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(cl.Items), err)
	}
	return cl.Items[0]
}

// a customer ItemID of the finalize form is rejected at Enqueue and at
// CommitLease, for the run's own GroupID and for any other GroupID.  apply
// rejects it too, so a record that has one changes nothing.
func TestFinalizeStructural_FinalizeFormItemIDRejectedAtEveryEntry(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 1<<20)
	sc := makeFullScope(42, 1, 1, 4201)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 1)
	otherRun := makeGroupIDWithTS(clk.NowMS(), 2)

	// staging rejects the ID, so no WAL record is written.
	for _, id := range [][]byte{queue.FinalizeItemID(runID), queue.FinalizeItemID(otherRun)} {
		before := tbl.AppliedLSN()
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  id,
			GroupID: runID,
			AtMS:    clk.NowMS(),
		})
		if !errors.Is(err, queue.ErrInvalidArg) || tbl.AppliedLSN() != before {
			t.Fatalf("Enqueue with finalize ItemID: err=%v lsn %d->%d, want ErrInvalidArg and no record", err, before, tbl.AppliedLSN())
		}
	}

	key, token := confirmedFinalizeStart(t, tbl, clk, ptr, runID, "h2-start")
	for _, id := range [][]byte{queue.FinalizeItemID(runID), queue.FinalizeItemID(otherRun)} {
		before := tbl.AppliedLSN()
		_, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{
				ItemIDHash: key,
				LeaseToken: token,
			},
			Next: []queue.EnqueueReq{{
				Pointer: ptr,
				ItemID:  id,
				GroupID: runID,
				AtMS:    clk.NowMS(),
			}},
		})
		if !errors.Is(err, queue.ErrInvalidArg) || tbl.AppliedLSN() != before {
			t.Fatalf("CommitLease with finalize ItemID: err=%v lsn %d->%d, want ErrInvalidArg and no record", err, before, tbl.AppliedLSN())
		}
	}

	// a record that skipped staging.
	fid := queue.FinalizeItemID(otherRun)
	out := applyRaw(t, tbl, []Mutation{{
		Op:         OpEnqueue,
		Pointer:    ptr,
		GroupID:    otherRun,
		ItemIDHash: queue.HashItemID(fid),
		ItemID:     fid,
		AtMS:       clk.NowMS(),
		NowMS:      clk.NowMS(),
	}})
	if out == nil || !errors.Is(out.err, queue.ErrInvalidArg) {
		t.Fatalf("raw OpEnqueue outcome = %+v, want ErrInvalidArg", out)
	}
	if _, err := tbl.GetItem(ctx, queue.HashItemID(fid)); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("GetItem(finalize-form job) err=%v, want ErrNotFound", err)
	}
	assertTrackerHealthy(t, tbl)
}

// a MutateItemByID delete whose job moves from the cold index to a refill
// between its lookups must still delete the job and remove it from the run
// tracker.  the follower, which keeps the job hot, must end with the same
// jobs and the same tracker.
func TestFinalizeStructural_MutateDeleteRefillRaceKeepsReplicasEqual(t *testing.T) {
	ctx := context.Background()
	leader, follower, clk, replicate := newStructuralReplicaPair(t, 8<<20)

	sc := makeFullScope(43, 1, 1, 4301)
	startPtr := makeRunTestPtr(sc, 1)
	stepPtr := makeRunTestPtr(sc, 2)
	now := clk.NowMS()
	runID := makeGroupIDWithTS(now, 1)
	confirmedFinalizeStart(t, leader.tbl, clk, startPtr, runID, "h3-start")

	filler := makeGroupIDWithTS(now, 99)
	if _, err := leader.tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: stepPtr,
		ItemID:  []byte("h3-filler"),
		GroupID: filler,
		AtMS:    now,
	}); err != nil {
		t.Fatalf("Enqueue filler: %v", err)
	}
	step, err := leader.tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: stepPtr,
		ItemID:  []byte("h3-step"),
		GroupID: runID,
		AtMS:    now + 10,
	})
	if err != nil {
		t.Fatalf("Enqueue step: %v", err)
	}
	if err := leader.tbl.spillPointerUpTo(stepPtr, 1, leader.tbl.persistedCommitLSN.Load()); err != nil {
		t.Fatalf("spillPointerUpTo: %v", err)
	}
	if leader.tbl.Stats().ColdItemCount != 1 {
		t.Fatalf("test setup: leader ColdItemCount=%d, want the step in cold", leader.tbl.Stats().ColdItemCount)
	}
	replicate()
	if ins := follower.tbl.InspectRun(sc.L4, runID); ins.NormalJobs != 2 {
		t.Fatalf("follower InspectRun = %+v, want 2 jobs", ins)
	}

	// the hook runs inside the leader's apply.  a refill pops the step and
	// registers it in inTransitCold, then waits for cmu to insert it.
	refillDone := make(chan error, 1)
	var fired atomic.Bool
	mutateDeleteBeforeColdLookupHook = func() {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		go func() {
			refillDone <- leader.tbl.refillPointerFromCold(context.Background(), stepPtr, 16, 16)
		}()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			leader.tbl.trackerMu.Lock()
			_, inTransit := leader.tbl.inTransitCold[step.ItemIDHash]
			leader.tbl.trackerMu.Unlock()
			if inTransit {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Error("refill did not register the step in inTransitCold")
	}
	defer func() { mutateDeleteBeforeColdLookupHook = nil }()

	delErr := leader.tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: step.ItemIDHash,
		Delete:     true,
	})
	mutateDeleteBeforeColdLookupHook = nil
	if !fired.Load() {
		t.Fatal("test setup: the delete never reached the cold lookup")
	}
	if err := <-refillDone; err != nil {
		t.Fatalf("refillPointerFromCold: %v", err)
	}
	if delErr != nil {
		t.Fatalf("MutateItemByID(Delete): %v", delErr)
	}
	replicate()

	for _, r := range []structuralReplica{leader, follower} {
		if ins := r.tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 1 {
			t.Fatalf("InspectRun = %+v, want only the Start counted", ins)
		}
		if _, err := r.tbl.GetItem(ctx, step.ItemIDHash); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("GetItem(step) err=%v, want ErrNotFound", err)
		}
	}
	refillAll(t, leader.tbl, stepPtr)
	lk, fk := hotItemKeys(leader.tbl, stepPtr), hotItemKeys(follower.tbl, stepPtr)
	if len(lk) != 1 || len(fk) != 1 || lk[0] != fk[0] {
		t.Fatalf("step pointer jobs leader=%v follower=%v, want only the filler on both", lk, fk)
	}
	if !RunTrackerSnapshotsEqual(leader.tbl.RunTrackerSnapshot(), follower.tbl.RunTrackerSnapshot()) {
		t.Fatal("follower run tracker differs from leader")
	}
	assertTrackerHealthy(t, leader.tbl)
	assertTrackerHealthy(t, follower.tbl)
}

// a counted job that no tier has on this replica is still removed from the
// run tracker by a MutateItemByID delete, and the run gets F.
func TestFinalizeStructural_MutateDeleteRemovesCountedJobMissingFromTiers(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 1<<20)
	sc := makeFullScope(43, 1, 1, 4302)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 1)
	key, _ := confirmedFinalizeStart(t, tbl, clk, ptr, runID, "h3-missing")

	// drop the leased Start from InProg and the group job tracker without
	// telling the run tracker, the state a lost removal leaves.
	tbl.cmu.Lock()
	removed, found, _ := tbl.inProg.Remove(key, 0, false)
	if !found {
		tbl.cmu.Unlock()
		t.Fatal("test setup: Start not in InProg")
	}
	tbl.trackerMu.Lock()
	tbl.tracker.RemoveItem(key)
	tbl.trackerMu.Unlock()
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	if ps := st.ptrs[ptr]; ps != nil {
		ps.releaseInProgLocked(removed)
	}
	st.mu.Unlock()
	tbl.releaseInProgCountsLocked(removed)
	_ = tbl.arena.Free(removed.ArenaHandle)
	tbl.cmu.Unlock()

	out := applyRaw(t, tbl, []Mutation{{
		Op:           OpMutateItemByID,
		ItemIDHash:   key,
		NowMS:        clk.NowMS(),
		MutateDelete: true,
	}})
	if out == nil || !errors.Is(out.err, queue.ErrNotFound) {
		t.Fatalf("delete outcome = %+v, want ErrNotFound", out)
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
		t.Fatalf("InspectRun = %+v, want Finalizing with no jobs", ins)
	}
	if got := finalizeJobCount(t, tbl, runID); got != 1 {
		t.Fatalf("finalize jobs = %d, want 1", got)
	}
	if _, err := tbl.GetItem(ctx, key); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("GetItem(start) err=%v, want ErrNotFound", err)
	}
	assertTrackerHealthy(t, tbl)
}

// FinalizeOnEmpty is accepted only on the first enqueue of a job.  staging
// rejects it on CommitLease successors and on a Requeue that changes it, and
// apply masks it in a record that skipped staging.
func TestFinalizeStructural_FinalizeOnEmptyOnlyOnFirstEnqueue(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 1<<20)
	sc := makeFullScope(44, 1, 1, 4401)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 1)
	key, token := confirmedFinalizeStart(t, tbl, clk, ptr, runID, "h4-start")

	for _, next := range []queue.EnqueueReq{
		{
			Pointer:         ptr,
			ItemID:          []byte("h4-succ-a"),
			GroupID:         runID,
			AtMS:            clk.NowMS(),
			FinalizeOnEmpty: true,
		},
		{
			Pointer: ptr,
			ItemID:  []byte("h4-succ-b"),
			GroupID: runID,
			AtMS:    clk.NowMS(),
			Flags:   queue.ItemFlagFinalizeOnEmpty,
		},
	} {
		_, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{
				ItemIDHash: key,
				LeaseToken: token,
			},
			Next: []queue.EnqueueReq{next},
		})
		if !errors.Is(err, queue.ErrInvalidArg) {
			t.Fatalf("CommitLease successor with FinalizeOnEmpty: err=%v, want ErrInvalidArg", err)
		}
	}

	// Requeue cannot clear the bit on the Start, or set it on a step.
	noFlags := uint16(0)
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: key,
		LeaseToken: token,
		Flags:      &noFlags,
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("Requeue clearing FinalizeOnEmpty: err=%v, want ErrInvalidArg", err)
	}
	stepPtr := makeRunTestPtr(sc, 2)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: stepPtr,
		ItemID:  []byte("h4-step"),
		GroupID: runID,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Enqueue step: %v", err)
	}
	step := claimOne(t, tbl, stepPtr, false)
	set := queue.ItemFlagFinalizeOnEmpty
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: step.ItemIDHash,
		LeaseToken: step.LeaseToken,
		Flags:      &set,
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("Requeue setting FinalizeOnEmpty: err=%v, want ErrInvalidArg", err)
	}

	// records that skipped staging.
	out := applyRaw(t, tbl, []Mutation{{
		Op:         OpRequeue,
		ItemIDHash: step.ItemIDHash,
		LeaseToken: step.LeaseToken,
		NowMS:      clk.NowMS(),
		HasFlags:   true,
		Flags:      queue.ItemFlagFinalizeOnEmpty,
	}})
	if out != nil && out.err != nil {
		t.Fatalf("raw Requeue outcome err=%v", out.err)
	}
	if it, err := tbl.GetItem(ctx, step.ItemIDHash); err != nil || it.Flags&queue.ItemFlagFinalizeOnEmpty != 0 {
		t.Fatalf("requeued step flags=%x err=%v, want no FinalizeOnEmpty", it.Flags, err)
	}
	succID := []byte("h4-raw-succ")
	out = applyRaw(t, tbl, []Mutation{
		{
			Op:         OpAckLease,
			ItemIDHash: key,
			LeaseToken: token,
			NowMS:      clk.NowMS(),
		},
		{
			Op:         OpEnqueue,
			Pointer:    ptr,
			GroupID:    runID,
			ItemIDHash: queue.HashItemID(succID),
			ItemID:     succID,
			AtMS:       clk.NowMS(),
			NowMS:      clk.NowMS(),
			Flags:      queue.ItemFlagFinalizeOnEmpty,
		},
	})
	if out == nil || out.err != nil || !out.acked {
		t.Fatalf("raw CommitLease outcome = %+v", out)
	}
	if it, err := tbl.GetItem(ctx, queue.HashItemID(succID)); err != nil || it.Flags&queue.ItemFlagFinalizeOnEmpty != 0 {
		t.Fatalf("successor flags=%x err=%v, want no FinalizeOnEmpty", it.Flags, err)
	}
	if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 2 || ins.Finalizing {
		t.Fatalf("InspectRun = %+v, want the step and the successor counted", ins)
	}
	assertTrackerHealthy(t, tbl)
}

// a claim that is not provisional confirms the lease at once.  apply tracks
// the run there, on the leader and on the follower, and a later ConfirmLease
// changes nothing.
func TestFinalizeStructural_NonProvisionalClaimTracksRun(t *testing.T) {
	ctx := context.Background()
	leader, follower, _, clk, replicate := newFinalizeReplicaPair(t, 1<<20)
	sc := makeFullScope(44, 1, 1, 4402)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 1)
	if _, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("h4-np-start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		FinalizeOnEmpty: true,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	c := claimOne(t, leader, ptr, false)
	replicate()
	fSize := finalizeArenaAllocBytes()
	for _, tbl := range []*Table{leader, follower} {
		if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 1 || ins.Finalizing {
			t.Fatalf("InspectRun after claim = %+v, want tracked with the Start", ins)
		}
		if got := tbl.ReservedFinalizeBytes(); got != 0 {
			t.Fatalf("ReservedFinalizeBytes = %d, want 0", got)
		}
		if got := tbl.FinalizePoolAllocatedBytes(); got != 0 {
			t.Fatalf("FinalizePoolAllocatedBytes before ack = %d, want 0", got)
		}
	}
	if err := leader.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: c.ItemIDHash,
		LeaseToken: c.LeaseToken,
		LeaseTTLMS: 10_000,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}
	if err := leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: c.ItemIDHash,
		LeaseToken: c.LeaseToken,
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}
	replicate()
	for _, tbl := range []*Table{leader, follower} {
		if ins := tbl.InspectRun(sc.L4, runID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
			t.Fatalf("InspectRun after ack = %+v, want Finalizing", ins)
		}
		if got := tbl.ReservedFinalizeBytes(); got != 0 {
			t.Fatalf("ReservedFinalizeBytes after F = %d, want 0", got)
		}
		if got := tbl.FinalizePoolAllocatedBytes(); got != fSize {
			t.Fatalf("FinalizePoolAllocatedBytes after F = %d, want %d", got, fSize)
		}
		assertTrackerHealthy(t, tbl)
	}
	if !RunTrackerSnapshotsEqual(leader.RunTrackerSnapshot(), follower.RunTrackerSnapshot()) {
		t.Fatal("follower run tracker differs from leader")
	}

	// with user-data arena completely full, non-provisional claim of a
	// FinalizeOnEmpty Start still succeeds because armed runs reserve 0 bytes
	// of user-data Arena capacity.
	run2 := makeGroupIDWithTS(clk.NowMS(), 2)
	if _, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("h4-np-start-2"),
		GroupID:         run2,
		AtMS:            clk.NowMS(),
		FinalizeOnEmpty: true,
	}); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	filler := fillArenaTo(t, leader, int64(arenaClassSizes[0]))
	defer func() {
		for _, h := range filler {
			_ = leader.arena.Free(h)
		}
	}()
	cl2, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 10_000,
		ClientID:   "w1",
	})
	if err != nil || len(cl2.Items) != 1 {
		t.Fatalf("ClaimBatch with full user-data arena: items=%d err=%v, want 1 item", len(cl2.Items), err)
	}
	if ins := leader.InspectRun(sc.L4, run2); !ins.Tracked || ins.NormalJobs != 1 {
		t.Fatalf("InspectRun run2 = %+v, want tracked with 1 job", ins)
	}
	assertTrackerHealthy(t, leader)
}

// finalize jobs F never spill, from the head window or from L0, even under
// arena pressure, so F stays claimable from the arena.
func TestFinalizeStructural_FinalizeJobsNeverSpill(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, true, 2<<20)
	sc := makeFullScope(45, 1, 1, 4501)
	ptr := makeRunTestPtr(sc, 1)
	var runs [][16]byte
	for i := 0; i < 4; i++ {
		runID := makeGroupIDWithTS(clk.NowMS(), uint64(i+1))
		key, token := confirmedFinalizeStart(t, tbl, clk, ptr, runID, "h5-start-"+string(rune('a'+i)))
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: key,
			LeaseToken: token,
		}); err != nil {
			t.Fatalf("AckLease: %v", err)
		}
		runs = append(runs, runID)
	}
	fptr := queue.FinalizePointer(sc)
	if got := len(hotItemKeys(tbl, fptr)); got != len(runs) {
		t.Fatalf("hot F jobs = %d, want %d", got, len(runs))
	}

	// move one F to far-future L0 through a requeue with backoff.
	c := claimOne(t, tbl, fptr, false)
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: c.ItemIDHash,
		LeaseToken: c.LeaseToken,
		NewAtMS:    clk.NowMS() + L0MaxHorizonMS + 60_000,
	}); err != nil {
		t.Fatalf("Requeue F: %v", err)
	}

	// fill the arena with other jobs, then spill for headroom.
	other := makeRunTestPtr(sc, 2)
	for i := 0; i < 64; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: other,
			ItemID:  []byte{'h', '5', byte(i)},
			GroupID: makeGroupIDWithTS(clk.NowMS(), uint64(100+i)),
			AtMS:    clk.NowMS() + int64(i),
			Payload: make([]byte, 16<<10),
		}); err != nil {
			t.Fatalf("Enqueue filler %d: %v", i, err)
		}
	}
	tbl.SetPersistedCommitLSN(tbl.AppliedLSN())
	if err := tbl.spillForArenaHeadroom(); err != nil {
		t.Fatalf("spillForArenaHeadroom: %v", err)
	}
	if err := tbl.spillPointerUpTo(fptr, 1, tbl.persistedCommitLSN.Load()); err != nil {
		t.Fatalf("spillPointerUpTo(F pointer): %v", err)
	}
	if tbl.Stats().ColdItemCount == 0 {
		t.Fatal("test setup: no filler job spilled")
	}
	if got := len(hotItemKeys(tbl, fptr)); got != len(runs)-1 {
		t.Fatalf("hot F jobs after spill = %d, want %d", got, len(runs)-1)
	}
	if !tbl.l0.Has(c.ItemIDHash) {
		t.Fatal("the requeued F left L0")
	}
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    fptr,
		MaxItems:   len(runs),
		LeaseTTLMS: 10_000,
		ClientID:   "w1",
	})
	if err != nil || len(cl.Items) != len(runs)-1 {
		t.Fatalf("ClaimBatch(F pointer): items=%d err=%v, want %d", len(cl.Items), err, len(runs)-1)
	}
	assertTrackerHealthy(t, tbl)
}

// an error that apply returns after the record is in the WAL matches only
// ErrMutationOutcomeUnknown.  a deterministic logical reject is unchanged.
func TestFinalizeStructural_PostCommitErrorIsOutcomeUnknownOnly(t *testing.T) {
	tbl, _, _, _ := newFinalizeTestTable(t, false, 1<<20)
	definite := []error{
		queue.ErrArenaFull,
		queue.ErrNotFound,
		queue.ErrDuplicateItem,
		queue.ErrIdempotentDuplicate,
		queue.ErrInvalidLease,
		queue.ErrItemLeased,
		queue.ErrInvalidArg,
		queue.ErrCanceled,
		queue.ErrSingletonExists,
		queue.ErrOverlayFull,
	}
	for _, in := range []error{
		queue.ErrArenaFull,
		errors.Join(queue.ErrMutationOutcomeUnknown, queue.ErrArenaFull),
		errors.Join(queue.ErrNotFound, queue.ErrArenaFull),
		errTransientColdIdxRead,
		errors.New("mmap failed"),
	} {
		rec := &overlayRec{}
		rec.outcome.Store(&applyOutcome{err: in})
		out := tbl.waitOverlayOutcome(1, rec)
		if out == nil || !errors.Is(out.err, queue.ErrMutationOutcomeUnknown) {
			t.Fatalf("post-commit %v: got %v, want ErrMutationOutcomeUnknown", in, out)
		}
		for _, d := range definite {
			if errors.Is(out.err, d) {
				t.Fatalf("post-commit %v: got %v, which matches %v", in, out.err, d)
			}
		}
	}
	for _, in := range definite[1:9] {
		if got := wrapPostCommitApplyErr(in); got != in {
			t.Fatalf("logical reject %v became %v", in, got)
		}
	}
	assertTrackerHealthy(t, tbl)
}

// CancelItem apply decides F immunity with no cold index read, so a follower
// that has the job in cold installs the same tombstones as a leader that has
// it hot.
func TestFinalizeStructural_CancelItemNoColdIndexReadInApply(t *testing.T) {
	ctx := context.Background()
	leader, follower, clk, replicate := newStructuralReplicaPair(t, 8<<20)
	sc := makeFullScope(46, 1, 1, 4601)
	startPtr := makeRunTestPtr(sc, 1)
	stepPtr := makeRunTestPtr(sc, 2)
	now := clk.NowMS()
	runID := makeGroupIDWithTS(now, 1)
	startKey, startToken := confirmedFinalizeStart(t, leader.tbl, clk, startPtr, runID, "replay-start")

	if _, err := leader.tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: stepPtr,
		ItemID:  []byte("replay-filler"),
		GroupID: makeGroupIDWithTS(now, 9),
		AtMS:    now,
	}); err != nil {
		t.Fatalf("Enqueue filler: %v", err)
	}
	step, err := leader.tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: stepPtr,
		ItemID:  []byte("replay-step"),
		GroupID: runID,
		AtMS:    now + 10,
	})
	if err != nil {
		t.Fatalf("Enqueue step: %v", err)
	}
	replicate()
	if err := follower.tbl.spillPointerUpTo(stepPtr, 1, follower.tbl.persistedCommitLSN.Load()); err != nil {
		t.Fatalf("follower spill: %v", err)
	}
	if follower.tbl.Stats().ColdItemCount != 1 || leader.tbl.Stats().ColdItemCount != 0 {
		t.Fatalf("test setup: cold leader=%d follower=%d, want the step cold only on the follower",
			leader.tbl.Stats().ColdItemCount, follower.tbl.Stats().ColdItemCount)
	}

	// ack the Start, so the run has only the step and a cancel of the step
	// enqueues F.
	if err := leader.tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: startKey,
		LeaseToken: startToken,
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}
	replicate()

	follower.idx.gets.Store(0)
	if err := leader.tbl.CancelItem(ctx, queue.CancelItemReq{
		ItemIDHash: step.ItemIDHash,
		GroupID:    runID,
	}); err != nil {
		t.Fatalf("CancelItem(step): %v", err)
	}
	if err := leader.tbl.CancelItem(ctx, queue.CancelItemReq{
		ItemIDHash: queue.FinalizeItemKey(runID),
	}); err != nil {
		t.Fatalf("CancelItem(F): %v", err)
	}
	replicate()
	if n := follower.idx.gets.Load(); n != 0 {
		t.Fatalf("follower CancelItem apply read the cold index %d times", n)
	}

	lt, ft := leader.tbl.tombstones.Snapshot(), follower.tbl.tombstones.Snapshot()
	if len(lt.Items) != 1 || len(ft.Items) != 1 || lt.Items[0].Key != ft.Items[0].Key || lt.Items[0].CancelLSN != ft.Items[0].CancelLSN {
		t.Fatalf("item tombstones leader=%+v follower=%+v, want the same single step tombstone", lt.Items, ft.Items)
	}
	for _, r := range []structuralReplica{leader, follower} {
		if ins := r.tbl.InspectRun(sc.L4, runID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
			t.Fatalf("InspectRun = %+v, want Finalizing", ins)
		}
		if got := finalizeJobCount(t, r.tbl, runID); got != 1 {
			t.Fatalf("finalize jobs = %d, want 1", got)
		}
	}
	refillAll(t, follower.tbl, stepPtr)
	lk, fk := hotItemKeys(leader.tbl, stepPtr), hotItemKeys(follower.tbl, stepPtr)
	if len(lk) != 1 || len(fk) != 1 || lk[0] != fk[0] {
		t.Fatalf("step pointer jobs leader=%v follower=%v, want only the filler", lk, fk)
	}
	if !RunTrackerSnapshotsEqual(leader.tbl.RunTrackerSnapshot(), follower.tbl.RunTrackerSnapshot()) {
		t.Fatal("follower run tracker differs from leader")
	}
	assertTrackerHealthy(t, leader.tbl)
	assertTrackerHealthy(t, follower.tbl)
}

// the replay flush threshold counts only user-data arena bytes a spill can
// free.  armed runs and the dedicated 64-byte finalize pool never count.
func TestFinalizeStructural_ReplayFlushThresholdExcludesFinalizePool(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, true, 1<<20)
	sc := makeFullScope(47, 1, 1, 4701)
	ptr := makeRunTestPtr(sc, 1)
	for i := 0; i < 3; i++ {
		key, tok := confirmedFinalizeStart(t, tbl, clk, ptr, makeGroupIDWithTS(clk.NowMS(), uint64(i+1)), "pool-start-"+string(rune('a'+i)))
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: key, LeaseToken: tok, ClientID: "w1"}); err != nil {
			t.Fatalf("AckLease %d: %v", i, err)
		}
	}
	if tbl.ReservedFinalizeBytes() != 0 {
		t.Fatalf("ReservedFinalizeBytes = %d, want 0", tbl.ReservedFinalizeBytes())
	}
	if got := tbl.FinalizePoolAllocatedBytes(); got != 3*finalizeArenaAllocBytes() {
		t.Fatalf("FinalizePoolAllocatedBytes = %d, want %d", got, 3*finalizeArenaAllocBytes())
	}
	if got, want := tbl.replaySpillPressureBytes(), tbl.ArenaAllocatedBytes(); got != want || got != 0 {
		t.Fatalf("replaySpillPressureBytes = %d, want user-data allocated bytes %d (0)", got, want)
	}
	assertTrackerHealthy(t, tbl)
}

// a Requeue that moves a counted job to a pointer with another L4 is rejected
// at staging, and apply keeps the job on its pointer if a record has the move.
// a job that no tracked run counts can still move.
func TestFinalizeStructural_RequeueAcrossL4RejectedForCountedJob(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 1<<20)
	sc := makeFullScope(48, 1, 1, 4801)
	otherSc := makeFullScope(48, 1, 1, 4802)
	ptr := makeRunTestPtr(sc, 1)
	otherPtr := makeRunTestPtr(otherSc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 1)
	key, token := confirmedFinalizeStart(t, tbl, clk, ptr, runID, "retry-start")

	// staging rejects the move, so no WAL record is written.
	appliedBefore := tbl.AppliedLSN()
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: key,
		LeaseToken: token,
		NewPointer: &otherPtr,
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("Requeue of a counted job across L4: err=%v, want ErrInvalidArg", err)
	}
	if got := tbl.AppliedLSN(); got != appliedBefore {
		t.Fatalf("AppliedLSN after a rejected Requeue = %d, want %d", got, appliedBefore)
	}
	out := applyRaw(t, tbl, []Mutation{{
		Op:         OpRequeue,
		ItemIDHash: key,
		LeaseToken: token,
		NowMS:      clk.NowMS(),
		HasPointer: true,
		Pointer:    otherPtr,
	}})
	if out == nil || !errors.Is(out.err, queue.ErrInvalidArg) {
		t.Fatalf("raw Requeue across L4 outcome = %+v, want ErrInvalidArg", out)
	}
	if it, err := tbl.GetItem(ctx, key); err != nil || it.Pointer != ptr || !it.InProgress {
		t.Fatalf("Start after raw Requeue = %+v err=%v, want still leased on its pointer", it, err)
	}

	// a job of an untracked run moves freely.
	free := makeGroupIDWithTS(clk.NowMS(), 2)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("retry-free"),
		GroupID: free,
		AtMS:    clk.NowMS() - 1,
	}); err != nil {
		t.Fatalf("Enqueue free: %v", err)
	}
	c := claimOne(t, tbl, ptr, false)
	if c.GroupID != free {
		t.Fatalf("test setup: claimed %x, want the untracked job", c.GroupID)
	}
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: c.ItemIDHash,
		LeaseToken: c.LeaseToken,
		NewPointer: &otherPtr,
	}); err != nil {
		t.Fatalf("Requeue of an untracked job across L4: %v", err)
	}
	if it, err := tbl.GetItem(ctx, c.ItemIDHash); err != nil || it.Pointer != otherPtr {
		t.Fatalf("untracked job after Requeue = %+v err=%v, want on the other pointer", it, err)
	}
	assertTrackerHealthy(t, tbl)
}
