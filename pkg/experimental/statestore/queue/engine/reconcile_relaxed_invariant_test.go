package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// overCountFixture is a run with a false count.  the tracker counts job b on
// the leader and on the follower, and b is gone.  job a is leased with token
// toks[a].
type overCountFixture struct {
	sc    queue.ScopePath
	ptr   queue.PointerKey
	runID [16]byte
	a     queue.ItemKey
	b     queue.ItemKey
	toks  map[queue.ItemKey]uint64
}

func setLeaderAutoCommit(h *reconcileHarness, on bool) {
	h.log.mu.Lock()
	h.log.AutoCommit = on
	h.log.mu.Unlock()
}

// overCountByAddMissingRace stages an AddMissing record for b after the ack
// of b applies, which gives a false count of b.  the ack of b has an
// idempotency TTL of ackTTLMS.  it fails the test when b is not counted and
// gone on both replicas.
func overCountByAddMissingRace(t *testing.T, h *reconcileHarness, fn uint64, ackTTLMS int64) overCountFixture {
	t.Helper()
	ctx := context.Background()
	sc := makeFullScope(fn, 1, 1, 900+fn)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), fn)
	start, startTok := h.startRun(ptr, runID, fmt.Sprintf("oc-start-%d", fn))
	a := h.enqueueStep(ptr, runID, fmt.Sprintf("oc-a-%d", fn), h.clk.NowMS())
	b := h.enqueueStep(ptr, runID, fmt.Sprintf("oc-b-%d", fn), h.clk.NowMS())
	h.ack(start, startTok)
	toks := h.claimAll(ptr, 2)
	h.both(func(tbl *Table) { dropTrackerJob(t, tbl, b) })

	tbl := h.leader
	adds := []reconcileAdd{{
		Key:     b,
		PtrHash: ptr.PointerHash(),
		Ptr:     ptr,
		HasPtr:  true,
	}}
	ackRec, err := tbl.prepareOverlayRec([]Mutation{{
		Op:               OpAckLease,
		ItemIDHash:       b,
		LeaseToken:       toks[b],
		NowMS:            h.clk.NowMS(),
		IdempotencyTTLMS: ackTTLMS,
	}}, false)
	if err != nil {
		t.Fatalf("prepareOverlayRec(ack): %v", err)
	}
	setLeaderAutoCommit(h, false)
	ackStaged, err := tbl.stagePreparedBypassLocked(ackRec)
	if err != nil {
		t.Fatalf("stage ack: %v", err)
	}
	if err := tbl.log.Finish(ctx, ackStaged); err != nil {
		t.Fatalf("Finish ack: %v", err)
	}
	setLeaderAutoCommit(h, true)

	st := tbl.stripeOf(ptr)
	tbl.coldGateMu.Lock()
	tbl.cmu.Lock()
	st.mu.Lock()
	if got := tbl.runs.notCountedUnder(runID, adds); len(got) != 1 || !tbl.jobInMemoryLive(b) {
		t.Fatalf("confirm of b: notCounted=%v live=%v", got, tbl.jobInMemoryLive(b))
	}
	tbl.cmu.Unlock()
	tbl.coldGateMu.Unlock()

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		tbl.AdvanceCommit(ackStaged.LSN)
	}()
	waitUntil(t, 10*time.Second, nil, func() bool {
		tbl.omu.Lock()
		empty := tbl.overlayHead == nil
		tbl.omu.Unlock()
		return empty
	}, "drain takes the ack out of the overlay")

	rec, err := tbl.prepareOverlayRec([]Mutation{{
		Op:            OpReconcileRun,
		ReconcileKind: ReconcileKindAddMissing,
		GroupID:       runID,
		Pointer:       queue.FinalizePointer(sc),
		NowMS:         h.clk.NowMS(),
		Payload:       encodeReconcileAdds(adds),
	}}, true)
	if err != nil {
		t.Fatalf("prepareOverlayRec(add): %v", err)
	}
	s, staged, _, err := tbl.stageAddMissingLocked(rec, runID, adds)
	st.mu.Unlock()
	if err != nil || !staged {
		t.Fatalf("stageAddMissingLocked: staged=%v err=%v", staged, err)
	}
	<-drained
	if err := tbl.finishReconcileRecord(ctx, s, rec); err != nil {
		t.Fatalf("finishReconcileRecord: %v", err)
	}
	h.replicate()
	for name, r := range h.replicas() {
		r.cmu.Lock()
		live := r.jobInMemoryLive(b)
		counted := r.runTrackerCountsItem(b)
		r.cmu.Unlock()
		if live || !counted {
			t.Fatalf("%s: the race must leave b counted and gone, live=%v counted=%v", name, live, counted)
		}
	}
	return overCountFixture{
		sc:    sc,
		ptr:   ptr,
		runID: runID,
		a:     a,
		b:     b,
		toks:  toks,
	}
}

func (h *reconcileHarness) replicas() map[string]*Table {
	return map[string]*Table{
		"leader":   h.leader,
		"follower": h.fol.Table(),
	}
}

// trackerClean reports whether both replicas pass CheckRunTrackerAgainstTable.
func (h *reconcileHarness) trackerClean() bool {
	for _, r := range h.replicas() {
		if r.CheckRunTrackerAgainstTable(context.Background()) != nil {
			return false
		}
	}
	return true
}

// runState returns the tracked state of runID on tbl and whether its F is
// live in memory.
func runState(tbl *Table, runID [16]byte) (reconcileRunView, bool, bool) {
	tbl.cmu.Lock()
	defer tbl.cmu.Unlock()
	v, ok := tbl.runs.reconcileRunState(runID)
	return v, ok, tbl.finalizeInMemory(runID)
}

// otherStripePtr returns a pointer of sc in a stripe other than the stripe of
// ptr.
func otherStripePtr(t *testing.T, sc queue.ScopePath, ptr queue.PointerKey) queue.PointerKey {
	t.Helper()
	for bucket := uint64(2); bucket < 4096; bucket++ {
		p := makeRunTestPtr(sc, bucket)
		if p.StripeIndex() != ptr.StripeIndex() {
			return p
		}
	}
	t.Fatal("no pointer in another stripe")
	return queue.PointerKey{}
}

// P1.  one reconcile pass repairs the over-count of the AddMissing race on
// both replicas.  the run then finalizes once job a is acked, and the run
// ends after the F ack.
func TestReconcileRelaxed_OverCountRepairedInOnePass(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	fx := overCountByAddMissingRace(t, h, 51, 60_000)
	if h.trackerClean() {
		t.Fatal("the over-count must fail CheckRunTrackerAgainstTable before the repair")
	}

	passes := 0
	drops := 0
	for passes < 5 && !h.trackerClean() {
		stats := h.reconcile()
		passes++
		drops += stats.Staged[ReconcileKindDropMissing]
		if stats.Staged[ReconcileKindAddMissing] != 0 {
			t.Fatalf("pass %d staged AddMissing %+v", passes, stats.Staged)
		}
	}
	if passes != 1 || drops != 1 {
		t.Fatalf("repair took %d passes and %d DropMissing records, want 1 and 1", passes, drops)
	}
	h.assertConverged()
	for name, r := range h.replicas() {
		v, ok, fLive := runState(r, fx.runID)
		if !ok || v.NormalJobs != 1 || v.Finalizing || fLive {
			t.Fatalf("%s after repair: %+v tracked=%v fLive=%v, want job a only", name, v, ok, fLive)
		}
	}

	h.ack(fx.a, fx.toks[fx.a])
	for name, r := range h.replicas() {
		v, ok, fLive := runState(r, fx.runID)
		if !ok || v.NormalJobs != 0 || !v.Finalizing || !fLive {
			t.Fatalf("%s after the ack of a: %+v tracked=%v fLive=%v, want Finalizing with F", name, v, ok, fLive)
		}
	}
	h.assertConverged()
	fTok := h.claimFinalize(fx.sc, fx.runID)
	h.ack(queue.FinalizeItemKey(fx.runID), fTok)
	for name, r := range h.replicas() {
		if _, ok, _ := runState(r, fx.runID); ok {
			t.Fatalf("%s: the run must end after the F ack", name)
		}
	}
	h.assertConverged()
	if err := h.leader.CheckRunTrackerAgainstTable(ctx); err != nil {
		t.Fatal(err)
	}
}

// P1 bound.  a pass reads the counted jobs of a run from the newest one and
// stops at MaxItems.  a false count behind MaxItems newer live jobs is not
// repaired by any number of passes.  it is repaired in the first pass after
// the run has fewer newer jobs, and the run then finalizes normally.
func TestReconcileRelaxed_OverCountBehindMaxItemsWaitsForNewerJobs(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	sc := makeFullScope(52, 1, 1, 952)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 52)
	start, startTok := h.startRun(ptr, runID, "mi-start")
	s1 := h.enqueueStep(ptr, runID, "mi-s1", h.clk.NowMS())
	phantom := queue.HashItemID([]byte("mi-phantom"))
	for name, r := range h.replicas() {
		if !r.AddPhantomRunTrackerJobForTest(runID, phantom, ptr.PointerHash()) {
			t.Fatalf("%s: AddPhantomRunTrackerJobForTest", name)
		}
	}
	s2 := h.enqueueStep(ptr, runID, "mi-s2", h.clk.NowMS())
	s3 := h.enqueueStep(ptr, runID, "mi-s3", h.clk.NowMS())
	h.ack(start, startTok)
	toks := h.claimAll(ptr, 3)

	pass := func(maxItems int) ReconcileStats {
		stats, err := h.leader.ReconcileRunTracker(ctx, ReconcileOptions{
			MaxItems:       maxItems,
			StripesPerPass: queue.StripeCount,
		})
		if err != nil {
			t.Fatalf("ReconcileRunTracker: %v", err)
		}
		h.replicate()
		return stats
	}
	for i := 0; i < 10; i++ {
		if st := pass(2); st.Staged[ReconcileKindDropMissing] != 0 {
			t.Fatalf("pass %d dropped the false count behind 2 newer jobs", i)
		}
	}
	if h.trackerClean() {
		t.Fatal("the false count must stay while 2 newer jobs are live")
	}
	h.ack(s3, toks[s3])
	if st := pass(2); st.Staged[ReconcileKindDropMissing] != 1 {
		t.Fatalf("first pass after the ack of s3 staged %+v, want one DropMissing", st.Staged)
	}
	h.assertConverged()
	h.ack(s2, toks[s2])
	h.ack(s1, toks[s1])
	for name, r := range h.replicas() {
		v, ok, fLive := runState(r, runID)
		if !ok || !v.Finalizing || !fLive || v.NormalJobs != 0 {
			t.Fatalf("%s: %+v tracked=%v fLive=%v, want Finalizing", name, v, ok, fLive)
		}
	}
	h.assertConverged()
}

// P2 control.  an enqueue of b into the stripe of b's counted pointer is in
// st.pendingEnqueues from before it is staged until it applies.  the
// DropMissing check under that stripe sees it and stages nothing, so the
// count stays.
func TestReconcileRelaxed_DropMissingSkipsSameStripeReenqueue(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	fx := overCountByAddMissingRace(t, h, 53, 0)

	setLeaderAutoCommit(h, false)
	before := h.log.LastLSN()
	enqDone := make(chan error, 1)
	go func() {
		_, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: fx.ptr,
			ItemID:  []byte("oc-b-53"),
			GroupID: fx.runID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("step"),
		})
		enqDone <- err
	}()
	waitUntil(t, 10*time.Second, nil, func() bool { return h.log.LastLSN() == before+1 }, "enqueue of b staged")
	stats, err := h.leader.ReconcileRunTracker(ctx, ReconcileOptions{
		StripesPerPass: queue.StripeCount,
	})
	if err != nil {
		t.Fatalf("ReconcileRunTracker: %v", err)
	}
	if stats.Staged[ReconcileKindDropMissing] != 0 || h.log.LastLSN() != before+1 {
		t.Fatalf("pass staged %+v with the enqueue of b pending", stats.Staged)
	}
	h.log.CommitUpTo(h.log.LastLSN(), true)
	if err := <-enqDone; err != nil {
		t.Fatalf("Enqueue b: %v", err)
	}
	setLeaderAutoCommit(h, true)
	h.replicate()
	for name, r := range h.replicas() {
		r.cmu.Lock()
		live, counted := r.jobInMemoryLive(fx.b), r.runTrackerCountsItem(fx.b)
		r.cmu.Unlock()
		if !live || !counted {
			t.Fatalf("%s: b live=%v counted=%v, want both", name, live, counted)
		}
	}
	h.assertConverged()
}

// dropMissingAfterStagedRevival stages a record that makes b live again with
// AutoCommit off, then runs one reconcile pass that stages DropMissing for
// the old false count of b, then commits both.  it returns the pass stats.
func dropMissingAfterStagedRevival(t *testing.T, h *reconcileHarness, revive func() error) ReconcileStats {
	t.Helper()
	ctx := context.Background()
	setLeaderAutoCommit(h, false)
	before := h.log.LastLSN()
	revDone := make(chan error, 1)
	go func() { revDone <- revive() }()
	waitUntil(t, 10*time.Second, nil, func() bool { return h.log.LastLSN() == before+1 }, "revival of b staged")

	type passResult struct {
		stats ReconcileStats
		err   error
	}
	passDone := make(chan passResult, 1)
	go func() {
		stats, err := h.leader.ReconcileRunTracker(ctx, ReconcileOptions{
			StripesPerPass: queue.StripeCount,
		})
		passDone <- passResult{
			stats: stats,
			err:   err,
		}
	}()
	var res passResult
	staged := false
	waitUntil(t, 10*time.Second, nil, func() bool {
		if h.log.LastLSN() >= before+2 {
			staged = true
			return true
		}
		select {
		case res = <-passDone:
			return true
		default:
			return false
		}
	}, "reconcile pass stages a record or returns")
	h.log.CommitUpTo(h.log.LastLSN(), true)
	if staged {
		res = <-passDone
	}
	if res.err != nil {
		t.Fatalf("ReconcileRunTracker: %v", res.err)
	}
	if err := <-revDone; err != nil {
		t.Fatalf("revival of b: %v", err)
	}
	setLeaderAutoCommit(h, true)
	h.replicate()
	return res.stats
}

// assertRevivedCountedUntilAcked checks both replicas after the revival of b.
// b is live and counted.  the ack of a does not finalize the run, and the ack
// of b does.
func assertRevivedCountedUntilAcked(t *testing.T, h *reconcileHarness, fx overCountFixture, ackA bool) {
	t.Helper()
	for name, r := range h.replicas() {
		r.cmu.Lock()
		live, counted := r.jobInMemoryLive(fx.b), r.runTrackerCountsItem(fx.b)
		r.cmu.Unlock()
		if !live || !counted {
			t.Fatalf("%s: b live=%v counted=%v, want both", name, live, counted)
		}
	}
	h.assertConverged()
	if ackA {
		h.ack(fx.a, fx.toks[fx.a])
	}
	for name, r := range h.replicas() {
		if v, _, fLive := runState(r, fx.runID); v.Finalizing || fLive || v.NormalJobs != 1 {
			t.Fatalf("%s: run %+v fLive=%v while b is live, want one job and no F", name, v, fLive)
		}
	}
	toks := h.claimAll(fx.ptr, 1)
	h.ack(fx.b, toks[fx.b])
	for name, r := range h.replicas() {
		v, ok, fLive := runState(r, fx.runID)
		if !ok || !v.Finalizing || !fLive || v.NormalJobs != 0 {
			t.Fatalf("%s after the ack of b: %+v tracked=%v fLive=%v, want Finalizing", name, v, ok, fLive)
		}
	}
	h.assertConverged()
}

// an enqueue of b into a pointer in another stripe has its pendingEnqueues
// entry in that other stripe.  DropMissing checks only the stripe of b's
// counted pointer, so it stages after the enqueue, and the enqueue applies
// first and finds b already counted.  DropMissing apply finds b live and keeps
// the count.
func TestReconcileRelaxed_DropMissingKeepsReenqueueInOtherStripe(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	fx := overCountByAddMissingRace(t, h, 54, 0)
	ptr2 := otherStripePtr(t, fx.sc, fx.ptr)
	stats := dropMissingAfterStagedRevival(t, h, func() error {
		_, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte("oc-b-54"),
			GroupID: fx.runID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("step"),
		})
		return err
	})
	if stats.Staged[ReconcileKindDropMissing] != 1 {
		t.Fatalf("pass staged %+v, want one DropMissing", stats.Staged)
	}
	fx.ptr = ptr2
	assertRevivedCountedUntilAcked(t, h, fx, true)
}

// a CommitLease successor has no pendingEnqueues entry.  the ack of a with
// successor b is staged before the DropMissing check and applies before it.
// DropMissing apply finds b live and keeps the count, so the run does not
// reach zero.
func TestReconcileRelaxed_DropMissingKeepsCommitLeaseSuccessor(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	fx := overCountByAddMissingRace(t, h, 55, 0)
	stats := dropMissingAfterStagedRevival(t, h, func() error {
		_, err := h.leader.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{
				ItemIDHash: fx.a,
				LeaseToken: fx.toks[fx.a],
				ClientID:   "w1",
			},
			Next: []queue.EnqueueReq{{
				Pointer: fx.ptr,
				ItemID:  []byte("oc-b-55"),
				GroupID: fx.runID,
				AtMS:    h.clk.NowMS(),
				Payload: []byte("step"),
			}},
		})
		return err
	})
	if stats.Staged[ReconcileKindDropMissing] != 1 {
		t.Fatalf("pass staged %+v, want one DropMissing", stats.Staged)
	}
	assertRevivedCountedUntilAcked(t, h, fx, false)
}

// the revived b is in cold storage on the leader when DropMissing applies,
// and in memory on the follower.  apply reads the cold index through the
// apply cold cache, finds b live, and keeps the count on both replicas.
func TestReconcileRelaxed_DropMissingKeepsRevivedJobInColdStorage(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	fx := overCountByAddMissingRace(t, h, 60, 0)
	ptr2 := otherStripePtr(t, fx.sc, fx.ptr)
	setLeaderAutoCommit(h, false)
	before := h.log.LastLSN()
	enqDone := make(chan error, 1)
	go func() {
		_, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte("oc-b-60"),
			GroupID: fx.runID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("step"),
		})
		enqDone <- err
	}()
	waitUntil(t, 10*time.Second, nil, func() bool { return h.log.LastLSN() == before+1 }, "enqueue of b staged")
	passDone := make(chan error, 1)
	var stats ReconcileStats
	go func() {
		var err error
		stats, err = h.leader.ReconcileRunTracker(ctx, ReconcileOptions{
			StripesPerPass: queue.StripeCount,
		})
		passDone <- err
	}()
	waitUntil(t, 10*time.Second, nil, func() bool { return h.log.LastLSN() == before+2 }, "DropMissing staged")
	h.log.CommitUpTo(before+1, true)
	if err := <-enqDone; err != nil {
		t.Fatalf("Enqueue b: %v", err)
	}
	if err := h.leader.spillPointerUpTo(ptr2, 0, before+1); err != nil {
		t.Fatalf("spillPointerUpTo: %v", err)
	}
	if err := h.cold.FlushUpTo(ctx, 1, before+1); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	h.leader.cmu.Lock()
	inMemory := h.leader.jobInMemoryLive(fx.b)
	h.leader.cmu.Unlock()
	if inMemory {
		t.Fatal("b must be in cold storage on the leader before DropMissing applies")
	}
	h.log.CommitUpTo(before+2, true)
	if err := <-passDone; err != nil {
		t.Fatalf("ReconcileRunTracker: %v", err)
	}
	setLeaderAutoCommit(h, true)
	if stats.Staged[ReconcileKindDropMissing] != 1 {
		t.Fatalf("pass staged %+v, want one DropMissing", stats.Staged)
	}
	h.replicate()
	for name, r := range h.replicas() {
		r.cmu.Lock()
		counted := r.runTrackerCountsItem(fx.b)
		r.cmu.Unlock()
		live, err := r.jobLive(fx.b)
		if err != nil || !live || !counted {
			t.Fatalf("%s: b live=%v counted=%v err=%v, want live and counted", name, live, counted, err)
		}
	}
	h.assertConverged()
}

// canceled and leased.  the reconcile pass lists job b as live and not
// counted, then CancelItem of the leased b applies, then the AddMissing check
// runs.  the cancel takes b out of InProg, so the check finds b gone and
// stages nothing.  the run finalizes once a is acked, and the ack of the
// canceled b is refused.
func TestReconcileRelaxed_AddMissingSkipsCanceledLeasedJob(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	sc := makeFullScope(59, 1, 1, 959)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 59)
	start, startTok := h.startRun(ptr, runID, "cl-start")
	a := h.enqueueStep(ptr, runID, "cl-a", h.clk.NowMS())
	b := h.enqueueStep(ptr, runID, "cl-b", h.clk.NowMS())
	h.ack(start, startTok)
	toks := h.claimAll(ptr, 2)
	h.both(func(tbl *Table) { dropTrackerJob(t, tbl, b) })

	missing, err := h.leader.uncountedRunJobs(runID, sc.L4)
	if err != nil || len(missing) != 1 || missing[0].Key != b {
		t.Fatalf("uncountedRunJobs = %+v, %v, want job b", missing, err)
	}
	if err := h.leader.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptr,
		ItemIDHash: b,
		GroupID:    runID,
	}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	h.replicate()
	for name, r := range h.replicas() {
		if _, inProg := r.inProg.Get(b); inProg {
			t.Fatalf("%s: canceled b is still in InProg", name)
		}
	}
	v, _ := h.leader.runs.reconcileRunState(runID)
	var stats ReconcileStats
	if err := h.leader.reconcileAddMissing(ctx, &v, h.leader.stripeOf(ptr), missing, &stats); err != nil {
		t.Fatalf("reconcileAddMissing: %v", err)
	}
	if stats.TotalStaged() != 0 || h.leader.runTrackerCountsItem(b) {
		t.Fatalf("AddMissing staged %+v for the canceled b", stats.Staged)
	}
	h.assertConverged()
	if err := h.leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: b,
		LeaseToken: toks[b],
		ClientID:   "w1",
	}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("AckLease of canceled b = %v, want ErrInvalidLease", err)
	}
	h.ack(a, toks[a])
	for name, r := range h.replicas() {
		v, ok, fLive := runState(r, runID)
		if !ok || !v.Finalizing || !fLive || v.NormalJobs != 0 {
			t.Fatalf("%s after the ack of a: %+v tracked=%v fLive=%v, want Finalizing", name, v, ok, fLive)
		}
	}
	h.assertConverged()
}
