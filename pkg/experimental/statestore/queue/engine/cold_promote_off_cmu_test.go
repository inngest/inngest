package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// hookPreadFS wraps a sys.FileStore to intercept File.Pread calls with an
// optional deterministic hook (used to pause PromoteDue inside cold disk reads).
type hookPreadFS struct {
	sys.FileStore
	mu      sync.Mutex
	onPread func(name string)
}

func (fs *hookPreadFS) setOnPread(fn func(name string)) {
	fs.mu.Lock()
	fs.onPread = fn
	fs.mu.Unlock()
}

func (fs *hookPreadFS) Open(name string) (sys.File, error) {
	f, err := fs.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &hookPreadFile{File: f, fs: fs, name: name}, nil
}

type hookPreadFile struct {
	sys.File
	fs   *hookPreadFS
	name string
}

func (f *hookPreadFile) Pread(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	fn := f.fs.onPread
	f.fs.mu.Unlock()
	if fn != nil {
		fn(f.name)
	}
	return f.File.Pread(p, off)
}

// hookColdStore embeds a real *coldqueue.ODirectFIFOWheelStore so it satisfies
// ColdQueueStore, ColdMaintenanceStore, and coldInspectionStore while exposing
// deterministic hooks on PutFuture, AppendFIFO, and AdvanceWheelWithStats.
type hookColdStore struct {
	*coldqueue.ODirectFIFOWheelStore
	mu             sync.Mutex
	onPutFuture    func(items []coldqueue.ColdItem) error
	onAppendFIFO   func(ptr coldqueue.PointerHash, lane coldqueue.LaneID, items []coldqueue.ColdItem) error
	onBeforeOnDue  func(batch []coldqueue.ColdItem, stormMode bool)
	forceStormMode bool
	watermarkCalls atomic.Int64
}

func (h *hookColdStore) ColdWatermarkMS(vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID) int64 {
	h.watermarkCalls.Add(1)
	return h.ODirectFIFOWheelStore.ColdWatermarkMS(vshard, ptr, lane)
}

func (h *hookColdStore) PutFuture(vshard coldqueue.VShardID, items []coldqueue.ColdItem) ([]coldqueue.ColdLocHint, error) {
	h.mu.Lock()
	fn := h.onPutFuture
	h.mu.Unlock()
	if fn != nil {
		if err := fn(items); err != nil {
			return nil, err
		}
	}
	return h.ODirectFIFOWheelStore.PutFuture(vshard, items)
}

func (h *hookColdStore) AppendFIFO(vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID, parked bool, items []coldqueue.ColdItem) ([]coldqueue.ColdLocHint, error) {
	h.mu.Lock()
	fn := h.onAppendFIFO
	h.mu.Unlock()
	if fn != nil {
		if err := fn(ptr, lane, items); err != nil {
			return nil, err
		}
	}
	return h.ODirectFIFOWheelStore.AppendFIFO(vshard, ptr, lane, parked, items)
}

func (h *hookColdStore) AdvanceWheelWithStats(
	ctx context.Context,
	vshard coldqueue.VShardID,
	nowMS int64,
	budget coldqueue.CascadeBudget,
	isCanceled coldqueue.ItemTombstoneCheck,
	onDue func(batch []coldqueue.ColdItem, stormMode bool) error,
) (coldqueue.AdvanceWheelStats, error) {
	wrappedOnDue := func(batch []coldqueue.ColdItem, stormMode bool) error {
		h.mu.Lock()
		fn := h.onBeforeOnDue
		forceStorm := h.forceStormMode
		h.mu.Unlock()
		if forceStorm {
			stormMode = true
		}
		if fn != nil {
			fn(batch, stormMode)
		}
		return onDue(batch, stormMode)
	}
	return h.ODirectFIFOWheelStore.AdvanceWheelWithStats(ctx, vshard, nowMS, budget, isCanceled, wrappedOnDue)
}

func openHookColdEnv(
	t *testing.T,
	seed uint64,
	mutCold func(*coldqueue.Options),
	mutShard func(*ShardOptions),
) (*Shard, *Table, *sim.SimClock, *hookPreadFS, *hookColdStore, *ReadyHub) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(seed*19 + 3))
	rawColdFS := sim.NewSimFS(sim.NewRand(seed*37 + 5))
	rawColdFS.SetRequireAlignedIO(coldqueue.PageSize)
	coldFS := &hookPreadFS{FileStore: rawColdFS}

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	cOpts := coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 4 << 10,
		MaxStagingBytes:       32 << 10,
	}
	if mutCold != nil {
		mutCold(&cOpts)
	}
	rawCold, err := coldqueue.Open(cOpts)
	if err != nil {
		_ = w.Close()
		t.Fatalf("coldqueue.Open: %v", err)
	}
	hc := &hookColdStore{ODirectFIFOWheelStore: rawCold}
	hub := NewReadyHub(clk, 0, 0)
	sOpts := ShardOptions{
		ShardID:                 21,
		VShard:                  21,
		WAL:                     w,
		Cold:                    hc,
		Clock:                   clk,
		Observer:                hub,
		MaxKHot:                 2,
		MinKHot:                 1,
		L0SlotMaxBytes:          1024,
		DefaultProvisionalTTLMS: 1000,
		DefaultLeaseTTLMS:       5000,
		PoisonOnFree:            true,
		AutoPersist:             true,
	}
	if mutShard != nil {
		mutShard(&sOpts)
	}
	sh, err := OpenShard(ctx, sOpts)
	if err != nil {
		_ = rawCold.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	t.Cleanup(func() {
		_ = sh.Close()
		_ = rawCold.Close()
		_ = w.Close()
	})
	return sh, sh.Table(), clk, coldFS, hc, hub
}

func hubHasReady(hub *ReadyHub, ptr queue.PointerKey) bool {
	hub.mu.Lock()
	_, ok := hub.ready[ptr]
	hub.mu.Unlock()
	return ok
}

func commitMutateOp(t *testing.T, ctx context.Context, tbl *Table, mut Mutation) {
	t.Helper()
	rec, err := tbl.prepareOverlayRec([]Mutation{mut}, true)
	if err != nil {
		t.Fatalf("prepareOverlayRec(OpMutateItemByID): %v", err)
	}
	s, err := tbl.stagePreparedLocked(rec)
	if err != nil {
		tbl.releaseOverlayRec(rec)
		t.Fatalf("stagePreparedLocked(OpMutateItemByID): %v", err)
	}
	if err := tbl.log.Finish(ctx, s); err != nil {
		tbl.releaseOverlayRec(rec)
		t.Fatalf("log.Finish(OpMutateItemByID): %v", err)
	}
	out := tbl.waitOverlayOutcome(s.LSN, rec)
	tbl.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		t.Fatalf("OpMutateItemByID apply outcome error: %v", out.err)
	}
}

func snapshotMutateRescheduleOp(t *testing.T, ctx context.Context, tbl *Table, id string, newAtMS, nowMS int64) Mutation {
	t.Helper()
	h := queue.HashItemID([]byte(id))
	cur, curMutLSN, err := tbl.getItemWithMutLSN(ctx, h)
	if err != nil {
		t.Fatalf("getItemWithMutLSN(%s): %v", id, err)
	}
	return Mutation{
		Op:                  OpMutateItemByID,
		ItemIDHash:          h,
		NowMS:               nowMS,
		MutateHasAtMS:       true,
		AtMS:                newAtMS,
		ExpectedMutLSN:      curMutLSN,
		MutateHasSnapshot:   true,
		Pointer:             cur.Pointer,
		GroupID:             cur.GroupID,
		EnqueueLSN:          cur.EnqueueLSN,
		Flags:               cur.Flags,
		Attempt:             cur.Attempt,
		ScavengeCount:       cur.ScavengeCount,
		ProvisionalExpiries: cur.ProvisionalExpiries,
		ItemID:              cur.ItemID,
		ConstraintKeys:      cur.ConstraintKeys,
		Payload:             cur.Payload,
	}
}

func assertPointerAbsent(t *testing.T, tbl *Table, ptr queue.PointerKey) {
	t.Helper()
	if _, registered := tbl.ptrReg.Lookup(ptr.PointerHash()); registered {
		t.Fatalf("canceled pointer %+v leaked in ptrReg", ptr)
	}
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	st.mu.Unlock()
	if ps != nil {
		t.Fatalf("canceled pointer %+v resurrected in stripe map: backlog=%d cold=%d wheel=%d",
			ptr, ps.backlog(), ps.coldCount, ps.coldWheelCount)
	}
}

func TestColdPromoteOffCMU_SlowPreadDoesNotBlockForegroundOps(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, coldFS, _, hub := openHookColdEnv(t, 4101, nil, nil)

	ptrCold := makePtr(4, 0, 5001)
	ptrFG := makePtr(4, 0, 5002)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Enqueue enough far-future payload (> PromoteThresholdBytes) so wheel items
	// flush to disk blocks and AdvanceWheelWithStats MUST perform File.Pread.
	payload := bytes.Repeat([]byte("P"), 2048)
	for i := 0; i < 4; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrCold,
			ItemID:  []byte(fmt.Sprintf("cold-wheel-%d", i)),
			GroupID: gid,
			AtMS:    now + 120_000 + int64(i),
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue cold-wheel-%d: %v", i, err)
		}
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount != 4 || st.L0ItemCount != 0 {
		t.Fatalf("expected 4 cold wheel items after checkpoint, got %+v", st)
	}

	// Arm a blocking Pread hook on cold disk files.
	inPread := make(chan struct{})
	releasePread := make(chan struct{})
	var armed atomic.Bool
	coldFS.setOnPread(func(_ string) {
		if armed.CompareAndSwap(false, true) {
			close(inPread)
			<-releasePread
		}
	})

	clk.Advance(125 * time.Second)
	promoteDone := make(chan error, 1)
	go func() {
		_, err := tbl.PromoteDue(ctx, clk.NowMS())
		promoteDone <- err
	}()

	select {
	case <-inPread:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PromoteDue to enter cold wheel Pread")
	}

	// While PromoteDue is blocked inside disk Pread, foreground Enqueue,
	// ClaimBatch, AckLease, and CancelItem MUST complete promptly (t.cmu is NOT held!).
	fgDone := make(chan error, 1)
	go func() {
		fgCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, err := tbl.Enqueue(fgCtx, queue.EnqueueReq{
			Pointer: ptrFG,
			ItemID:  []byte("fg-live"),
			GroupID: gid,
			AtMS:    clk.NowMS(),
			Payload: []byte("fast-foreground"),
		}); err != nil {
			fgDone <- fmt.Errorf("fg Enqueue: %w", err)
			return
		}
		if _, err := tbl.Enqueue(fgCtx, queue.EnqueueReq{
			Pointer: ptrFG,
			ItemID:  []byte("fg-cancel"),
			GroupID: gid,
			AtMS:    clk.NowMS() + 10,
			Payload: []byte("cancel-me"),
		}); err != nil {
			fgDone <- fmt.Errorf("fg Enqueue cancel: %w", err)
			return
		}
		if err := tbl.CancelItem(fgCtx, queue.CancelItemReq{
			Pointer:    ptrFG,
			ItemIDHash: queue.HashItemID([]byte("fg-cancel")),
			GroupID:    gid,
		}); err != nil {
			fgDone <- fmt.Errorf("fg CancelItem: %w", err)
			return
		}
		clm, err := tbl.ClaimBatch(fgCtx, queue.ClaimBatchReq{Pointer: ptrFG, MaxItems: 2})
		if err != nil {
			fgDone <- fmt.Errorf("fg ClaimBatch: %w", err)
			return
		}
		if len(clm.Items) != 1 || string(clm.Items[0].ItemID) != "fg-live" {
			fgDone <- fmt.Errorf("fg ClaimBatch unexpected items: %+v", clm.Items)
			return
		}
		if err := tbl.AckLease(fgCtx, queue.AckLeaseReq{
			ItemIDHash: clm.Items[0].ItemIDHash,
			LeaseToken: clm.Items[0].LeaseToken,
		}); err != nil {
			fgDone <- fmt.Errorf("fg AckLease: %w", err)
			return
		}
		fgDone <- nil
	}()

	select {
	case err := <-fgDone:
		if err != nil {
			close(releasePread)
			t.Fatalf("foreground ops failed while PromoteDue blocked in Pread: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(releasePread)
		t.Fatal("foreground Enqueue/Claim/Ack deadlocked behind PromoteDue Pread (t.cmu still held!)")
	}

	// Unblock Pread and verify PromoteDue completes and promotes all 4 cold items.
	close(releasePread)
	coldFS.setOnPread(nil)
	if err := <-promoteDone; err != nil {
		t.Fatalf("PromoteDue failed: %v", err)
	}

	st := tbl.Stats()
	if st.HotItemCount != 4 || st.ColdItemCount != 0 || st.BacklogSize != 4 {
		t.Fatalf("unexpected stats after PromoteDue: %+v", st)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("ReadyHub invariants failed: %v", err)
	}
}

func TestColdPromoteOffCMU_NonStormConcurrentMutationsAndSyncReadyHub(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, _, hc, hub := openHookColdEnv(t, 4102, nil, func(o *ShardOptions) {
		o.MaxKHot = 16
		o.MinKHot = 4
	})

	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 10)
	ptrCancelItem := makePtr(4, 0, 5101)
	ptrCancelPtr := makePtr(4, 0, 5102)
	ptrMutate := makePtr(4, 0, 5103)
	ptrLive := makePtr(4, 0, 5104)

	dueAt := now + 120_000
	items := []struct {
		ptr queue.PointerKey
		id  string
		at  int64
	}{
		{ptrCancelItem, "ns-ci-dead", dueAt},
		{ptrCancelItem, "ns-ci-live", dueAt + 1},
		{ptrCancelPtr, "ns-cp-1", dueAt + 2},
		{ptrCancelPtr, "ns-cp-2", dueAt + 3},
		{ptrMutate, "ns-mut-del", dueAt + 4},
		{ptrMutate, "ns-mut-resched", dueAt + 5},
		{ptrLive, "ns-live-1", dueAt + 6},
		{ptrLive, "ns-live-2", dueAt + 7},
	}
	for _, it := range items {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: it.ptr,
			ItemID:  []byte(it.id),
			GroupID: gid,
			AtMS:    it.at,
			Payload: bytes.Repeat([]byte("N"), 1024),
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", it.id, err)
		}
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount != int64(len(items)) || st.BacklogSize != int64(len(items)) {
		t.Fatalf("expected all %d items in cold wheel, got %+v", len(items), st)
	}

	// Capture pre-WAL MutateItemByID snapshot right before PromoteDue acquires
	// coldGateMu (modeling the real race where MutateItemByID finishes its cold
	// read before PromoteDue locks coldGateMu and commits its WAL mutation while
	// PromoteDue is running off t.cmu).
	clk.Advance(125 * time.Second)
	reschedAt := clk.NowMS() + 30_000 // stays in L0 wheel (5s..60s)
	mutReschedOp := snapshotMutateRescheduleOp(t, ctx, tbl, "ns-mut-resched", reschedAt, clk.NowMS())
	mutDelOp := Mutation{
		Op:           OpMutateItemByID,
		ItemIDHash:   queue.HashItemID([]byte("ns-mut-del")),
		NowMS:        clk.NowMS(),
		MutateDelete: true,
	}

	// Pause right as AdvanceWheelWithStats invokes onDue (after tombCheck saw
	// all items as live and before insertPromotedColdBatch acquires t.cmu).
	enteredOnDue := make(chan struct{})
	releaseOnDue := make(chan struct{})
	var hooked atomic.Bool
	hc.mu.Lock()
	hc.onBeforeOnDue = func(_ []coldqueue.ColdItem, _ bool) {
		if hooked.CompareAndSwap(false, true) {
			close(enteredOnDue)
			<-releaseOnDue
		}
	}
	hc.mu.Unlock()

	promoteDone := make(chan error, 1)
	go func() {
		_, err := tbl.PromoteDue(ctx, clk.NowMS())
		promoteDone <- err
	}()

	select {
	case <-enteredOnDue:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for non-storm PromoteDue to enter onDue")
	}

	// Race CancelItem, CancelPointer, MutateItemByID(Delete), and
	// MutateItemByID(Reschedule) while PromoteDue owns coldGateMu (off t.cmu).
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptrCancelItem,
		ItemIDHash: queue.HashItemID([]byte("ns-ci-dead")),
		GroupID:    gid,
	}); err != nil {
		close(releaseOnDue)
		t.Fatalf("concurrent CancelItem: %v", err)
	}
	if err := tbl.CancelPointer(ctx, ptrCancelPtr); err != nil {
		close(releaseOnDue)
		t.Fatalf("concurrent CancelPointer: %v", err)
	}
	commitMutateOp(t, ctx, tbl, mutDelOp)
	commitMutateOp(t, ctx, tbl, mutReschedOp)

	// Start concurrent SyncReadyHub hammer racing with PromoteDue's RAM commit.
	stopSync := make(chan struct{})
	var syncWG sync.WaitGroup
	syncWG.Add(1)
	go func() {
		defer syncWG.Done()
		for {
			select {
			case <-stopSync:
				return
			default:
				tbl.SyncReadyHub(hub)
			}
		}
	}()

	close(releaseOnDue)
	if err := <-promoteDone; err != nil {
		close(stopSync)
		syncWG.Wait()
		t.Fatalf("non-storm PromoteDue failed: %v", err)
	}
	close(stopSync)
	syncWG.Wait()

	// Verify canceled pointer was NOT resurrected.
	assertPointerAbsent(t, tbl, ptrCancelPtr)

	// Verify dead items are gone from GetItem.
	for _, deadID := range []string{"ns-ci-dead", "ns-cp-1", "ns-cp-2", "ns-mut-del"} {
		if _, err := tbl.GetItem(ctx, queue.HashItemID([]byte(deadID))); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("dead item %s resurrected in GetItem: err=%v", deadID, err)
		}
	}

	// Verify exact counts: 3 live hot items (ns-ci-live, ns-live-1, ns-live-2)
	// + 1 rescheduled L0 item (ns-mut-resched), 0 cold items!
	st := tbl.Stats()
	if st.HotItemCount != 3 || st.L0ItemCount != 1 || st.ColdItemCount != 0 || st.BacklogSize != 4 {
		t.Fatalf("unexpected stats after non-storm race: %+v", st)
	}

	// Verify ReadyHub invariants and that ready pointers are present without extra SyncReadyHub.
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("ReadyHub invariants failed: %v", err)
	}
	if !hubHasReady(hub, ptrCancelItem) || !hubHasReady(hub, ptrLive) {
		t.Fatalf("ReadyHub missing ready pointers after non-storm race (ci=%v live=%v)",
			hubHasReady(hub, ptrCancelItem), hubHasReady(hub, ptrLive))
	}
	if hubHasReady(hub, ptrCancelPtr) {
		t.Fatalf("ReadyHub contains canceled pointer %+v", ptrCancelPtr)
	}

	// Claim and ack all 3 currently due hot items.
	got := make(map[string]int)
	for _, ptr := range []queue.PointerKey{ptrCancelItem, ptrCancelPtr, ptrMutate, ptrLive} {
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 10})
		if err != nil {
			t.Fatalf("ClaimBatch(%+v): %v", ptr, err)
		}
		for _, it := range clm.Items {
			got[string(it.ItemID)]++
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease(%s): %v", it.ItemID, err)
			}
		}
	}
	if len(got) != 3 || got["ns-ci-live"] != 1 || got["ns-live-1"] != 1 || got["ns-live-2"] != 1 {
		t.Fatalf("unexpected due items claimed: %+v", got)
	}

	// Advance to rescheduled time, promote, claim & ack ns-mut-resched.
	clk.Advance(35 * time.Second)
	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("PromoteDue rescheduled: %v", err)
	}
	clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrMutate, MaxItems: 4})
	if err != nil || len(clm.Items) != 1 || string(clm.Items[0].ItemID) != "ns-mut-resched" {
		t.Fatalf("expected ns-mut-resched after advancing clock, got items=%+v err=%v", clm.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clm.Items[0].ItemIDHash, LeaseToken: clm.Items[0].LeaseToken}); err != nil {
		t.Fatalf("AckLease ns-mut-resched: %v", err)
	}

	st = tbl.Stats()
	if st.BacklogSize != 0 || st.HotItemCount != 0 || st.L0ItemCount != 0 || st.ColdItemCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("expected clean zero state after draining non-storm race, got %+v", st)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("final ReadyHub invariants failed: %v", err)
	}
}

func TestColdPromoteOffCMU_StormModeConcurrentMutationsAndSyncReadyHub(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, _, hc, hub := openHookColdEnv(t, 4103, func(o *coldqueue.Options) {
		o.StormThresholdBytes = 4 << 10
	}, func(o *ShardOptions) {
		o.MaxKHot = 2
		o.MinKHot = 1
	})
	hc.mu.Lock()
	hc.forceStormMode = true
	hc.mu.Unlock()

	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 20)
	ptrCancelPtr := makePtr(4, 0, 5201)
	ptrMixed := makePtr(4, 0, 5202)
	ptrMutate := makePtr(4, 0, 5203)
	ptrLive := makePtr(4, 0, 5204)
	ptrFG := makePtr(4, 0, 5205)

	dueAt := now + 120_000
	payload := bytes.Repeat([]byte("S"), 1024)

	// Each pointer gets 5 far-future items (> MaxKHot=2) so storm mode puts
	// earliest 2 into hotSlice and remaining 3 into coldSlice (via AppendFIFO).
	enqueueBatch := func(ptr queue.PointerKey, prefix string, n int) {
		for i := 0; i < n; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("%s-%d", prefix, i)),
				GroupID: gid,
				AtMS:    dueAt + int64(i)*10,
				Payload: payload,
			}); err != nil {
				t.Fatalf("Enqueue %s-%d: %v", prefix, i, err)
			}
		}
	}
	enqueueBatch(ptrCancelPtr, "st-cp", 5)
	enqueueBatch(ptrMixed, "st-mix", 5)
	enqueueBatch(ptrMutate, "st-mut", 5)
	enqueueBatch(ptrLive, "st-live", 5)

	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount != 20 || st.BacklogSize != 20 {
		t.Fatalf("expected 20 cold wheel items, got %+v", st)
	}

	// Capture pre-WAL MutateItemByID snapshots right before PromoteDue acquires coldGateMu.
	clk.Advance(125 * time.Second)
	reschedAt := clk.NowMS() + 30_000
	mutReschedHot := snapshotMutateRescheduleOp(t, ctx, tbl, "st-mut-0", reschedAt, clk.NowMS())
	mutReschedCold := snapshotMutateRescheduleOp(t, ctx, tbl, "st-mut-4", reschedAt, clk.NowMS())
	mutDelHot := Mutation{
		Op:           OpMutateItemByID,
		ItemIDHash:   queue.HashItemID([]byte("st-mut-1")),
		NowMS:        clk.NowMS(),
		MutateDelete: true,
	}
	mutDelCold := Mutation{
		Op:           OpMutateItemByID,
		ItemIDHash:   queue.HashItemID([]byte("st-mut-3")),
		NowMS:        clk.NowMS(),
		MutateDelete: true,
	}

	// Block inside storm-mode AppendFIFO (strictly OFF t.cmu).
	inAppend := make(chan struct{})
	releaseAppend := make(chan struct{})
	var hooked atomic.Bool
	hc.mu.Lock()
	hc.onAppendFIFO = func(_ coldqueue.PointerHash, _ coldqueue.LaneID, _ []coldqueue.ColdItem) error {
		if hooked.CompareAndSwap(false, true) {
			close(inAppend)
			<-releaseAppend
		}
		return nil
	}
	hc.mu.Unlock()

	promoteDone := make(chan error, 1)
	go func() {
		_, err := tbl.PromoteDue(ctx, clk.NowMS())
		promoteDone <- err
	}()

	select {
	case <-inAppend:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for storm-mode PromoteDue to enter AppendFIFO")
	}

	// 1. Prove foreground Enqueue does NOT block while PromoteDue is paused in AppendFIFO!
	fgCtx, fgCancel := context.WithTimeout(ctx, 2*time.Second)
	defer fgCancel()
	if _, err := tbl.Enqueue(fgCtx, queue.EnqueueReq{
		Pointer: ptrFG,
		ItemID:  []byte("st-fg-item"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
		Payload: []byte("fast"),
	}); err != nil {
		close(releaseAppend)
		t.Fatalf("foreground Enqueue blocked during storm-mode AppendFIFO: %v", err)
	}

	// 2.  Concurrent CancelPointer on ptrCancelPtr during the FIFO write.
	if err := tbl.CancelPointer(ctx, ptrCancelPtr); err != nil {
		close(releaseAppend)
		t.Fatalf("concurrent CancelPointer in storm %v", err)
	}

	// 3. Concurrent CancelItem on BOTH a hotSlice item (st-mix-0) AND a coldSlice item (st-mix-4).
	for _, id := range []string{"st-mix-0", "st-mix-4"} {
		if err := tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    ptrMixed,
			ItemIDHash: queue.HashItemID([]byte(id)),
			GroupID:    gid,
		}); err != nil {
			close(releaseAppend)
			t.Fatalf("concurrent CancelItem(%s) in storm %v", id, err)
		}
	}

	// 4. Concurrent MutateItemByID(Delete) on st-mut-1 (hotSlice) & st-mut-3 (coldSlice),
	//    plus MutateItemByID(Reschedule) on st-mut-0 (hotSlice) & st-mut-4 (coldSlice).
	commitMutateOp(t, ctx, tbl, mutDelHot)
	commitMutateOp(t, ctx, tbl, mutDelCold)
	commitMutateOp(t, ctx, tbl, mutReschedHot)
	commitMutateOp(t, ctx, tbl, mutReschedCold)

	// 5.  Concurrent SyncReadyHub hammer while the table commits under t.cmu.
	stopSync := make(chan struct{})
	var syncWG sync.WaitGroup
	syncWG.Add(1)
	go func() {
		defer syncWG.Done()
		for {
			select {
			case <-stopSync:
				return
			default:
				tbl.SyncReadyHub(hub)
			}
		}
	}()

	close(releaseAppend)
	if err := <-promoteDone; err != nil {
		close(stopSync)
		syncWG.Wait()
		t.Fatalf("storm-mode PromoteDue failed: %v", err)
	}
	close(stopSync)
	syncWG.Wait()

	hc.mu.Lock()
	hc.onAppendFIFO = nil
	hc.mu.Unlock()

	// Verify ptrCancelPtr was NEVER resurrected in st.ptrs or ptrReg.
	assertPointerAbsent(t, tbl, ptrCancelPtr)

	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("ReadyHub invariants failed after storm-mode race: %v", err)
	}
	if hubHasReady(hub, ptrCancelPtr) {
		t.Fatalf("ReadyHub contains canceled pointer %+v", ptrCancelPtr)
	}

	// Drain all currently due items across all pointers (exercising refillPointerFromCold
	// over the storm coldSlice items, which must skip dead/superseded copies cleanly!).
	claimed := make(map[string]int)
	drainDue := func() {
		for _, ptr := range []queue.PointerKey{ptrCancelPtr, ptrMixed, ptrMutate, ptrLive, ptrFG} {
			for {
				clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 4})
				if err != nil {
					t.Fatalf("ClaimBatch(%+v): %v", ptr, err)
				}
				if len(clm.Items) == 0 {
					break
				}
				for _, it := range clm.Items {
					id := string(it.ItemID)
					claimed[id]++
					if err := tbl.AckLease(ctx, queue.AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
					}); err != nil {
						t.Fatalf("AckLease(%s): %v", id, err)
					}
				}
			}
		}
	}
	drainDue()

	// Advance to rescheduled time, promote, and drain st-mut-0 & st-mut-4.
	clk.Advance(35 * time.Second)
	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("PromoteDue rescheduled: %v", err)
	}
	drainDue()

	// Run MaintainCold to trim any trailing dead cold copies on dirty pointers.
	if _, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0); err != nil {
		t.Fatalf("MaintainCold: %v", err)
	}

	// Expected live items:
	// - ptrFG: st-fg-item (1)
	// - ptrMixed: st-mix-1, st-mix-2, st-mix-3 (3)
	// - ptrMutate: st-mut-0 (resched), st-mut-2, st-mut-4 (resched) (3)
	// - ptrLive: st-live-0..4 (5)
	// Total = 12 live items, 0 dead items!
	wantLive := []string{
		"st-fg-item",
		"st-mix-1", "st-mix-2", "st-mix-3",
		"st-mut-0", "st-mut-2", "st-mut-4",
		"st-live-0", "st-live-1", "st-live-2", "st-live-3", "st-live-4",
	}
	if len(claimed) != len(wantLive) {
		t.Fatalf("claimed %d distinct items (%+v), want %d (%v)", len(claimed), claimed, len(wantLive), wantLive)
	}
	for _, id := range wantLive {
		if claimed[id] != 1 {
			t.Fatalf("item %s claimed %d times, want 1 (all=%+v)", id, claimed[id], claimed)
		}
	}

	assertPointerAbsent(t, tbl, ptrCancelPtr)
	st := tbl.Stats()
	if st.BacklogSize != 0 || st.HotItemCount != 0 || st.L0ItemCount != 0 || st.ColdItemCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("expected clean zero state after storm-mode drain, got %+v", st)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("final ReadyHub invariants failed: %v", err)
	}
}

func TestColdPromoteOffCMU_SpillFutureConcurrentCancelAndMutate(t *testing.T) {
	ctx := context.Background()

	t.Run("success_with_concurrent_cancel_mutate_enqueue", func(t *testing.T) {
		_, tbl, clk, _, hc, hub := openHookColdEnv(t, 4104, nil, nil)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 30)
		ptr1 := makePtr(4, 0, 5301)
		ptr2 := makePtr(4, 0, 5302)
		ptrFG := makePtr(4, 0, 5303)

		dueAt := now + 120_000
		for _, tc := range []struct {
			ptr queue.PointerKey
			id  string
			at  int64
		}{
			{ptr1, "sf-cancel", dueAt},
			{ptr1, "sf-resched", dueAt + 1},
			{ptr1, "sf-live", dueAt + 2},
			{ptr2, "sf-ptr-dead", dueAt + 3},
		} {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: tc.ptr,
				ItemID:  []byte(tc.id),
				GroupID: gid,
				AtMS:    tc.at,
				Payload: []byte("future-payload"),
			}); err != nil {
				t.Fatalf("Enqueue %s: %v", tc.id, err)
			}
		}
		if st := tbl.Stats(); st.L0ItemCount != 4 || st.BacklogSize != 4 {
			t.Fatalf("expected 4 L0 items before spillFutureUpTo, got %+v", st)
		}

		// Pause inside PutFuture (strictly OFF t.cmu).
		inPutFuture := make(chan struct{})
		releasePutFuture := make(chan struct{})
		var hooked atomic.Bool
		hc.mu.Lock()
		hc.onPutFuture = func(_ []coldqueue.ColdItem) error {
			if hooked.CompareAndSwap(false, true) {
				close(inPutFuture)
				<-releasePutFuture
			}
			return nil
		}
		hc.mu.Unlock()

		persistedLSN := tbl.Stats().PersistedCommitLSN
		spillDone := make(chan error, 1)
		go func() {
			spillDone <- tbl.spillFutureUpTo(persistedLSN)
		}()

		select {
		case <-inPutFuture:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for spillFutureUpTo to enter PutFuture")
		}

		// Foreground Enqueue MUST NOT stall behind PutFuture!
		fgCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, err := tbl.Enqueue(fgCtx, queue.EnqueueReq{
			Pointer: ptrFG,
			ItemID:  []byte("sf-fg"),
			GroupID: gid,
			AtMS:    clk.NowMS(),
			Payload: []byte("fg"),
		}); err != nil {
			close(releasePutFuture)
			t.Fatalf("foreground Enqueue blocked during PutFuture: %v", err)
		}

		// Race CancelItem, MutateItemByID(Reschedule), and CancelPointer during PutFuture.
		if err := tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    ptr1,
			ItemIDHash: queue.HashItemID([]byte("sf-cancel")),
			GroupID:    gid,
		}); err != nil {
			close(releasePutFuture)
			t.Fatalf("concurrent CancelItem during PutFuture: %v", err)
		}
		reschedAt := now + 200_000
		if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: queue.HashItemID([]byte("sf-resched")),
			HasAtMS:    true,
			NewAtMS:    reschedAt,
		}); err != nil {
			close(releasePutFuture)
			t.Fatalf("concurrent MutateItemByID(Reschedule) during PutFuture: %v", err)
		}
		if err := tbl.CancelPointer(ctx, ptr2); err != nil {
			close(releasePutFuture)
			t.Fatalf("concurrent CancelPointer during PutFuture: %v", err)
		}

		close(releasePutFuture)
		if err := <-spillDone; err != nil {
			t.Fatalf("spillFutureUpTo failed: %v", err)
		}
		hc.mu.Lock()
		hc.onPutFuture = nil
		hc.mu.Unlock()

		// Advance clock past dueAt (+125s): sf-live promotes, sf-cancel and
		// old sf-resched are skipped cleanly without stealing sf-live's count!
		clk.Advance(125 * time.Second)
		if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
			t.Fatalf("PromoteDue(+125s): %v", err)
		}
		assertPointerAbsent(t, tbl, ptr2)

		clm1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 5})
		if err != nil || len(clm1.Items) != 1 || string(clm1.Items[0].ItemID) != "sf-live" {
			t.Fatalf("expected only sf-live at +125s, got items=%+v err=%v", clm1.Items, err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clm1.Items[0].ItemIDHash, LeaseToken: clm1.Items[0].LeaseToken}); err != nil {
			t.Fatalf("AckLease sf-live: %v", err)
		}

		// Claim + ack foreground item on ptrFG.
		clmFG, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFG, MaxItems: 2})
		if err != nil || len(clmFG.Items) != 1 || string(clmFG.Items[0].ItemID) != "sf-fg" {
			t.Fatalf("expected sf-fg, got items=%+v err=%v", clmFG.Items, err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clmFG.Items[0].ItemIDHash, LeaseToken: clmFG.Items[0].LeaseToken}); err != nil {
			t.Fatalf("AckLease sf-fg: %v", err)
		}

		// Advance clock past reschedAt (+205s total): sf-resched promotes and claims cleanly.
		clk.Advance(80 * time.Second)
		if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
			t.Fatalf("PromoteDue(+205s): %v", err)
		}
		clm2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 5})
		if err != nil || len(clm2.Items) != 1 || string(clm2.Items[0].ItemID) != "sf-resched" {
			t.Fatalf("expected sf-resched at +205s, got items=%+v err=%v", clm2.Items, err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clm2.Items[0].ItemIDHash, LeaseToken: clm2.Items[0].LeaseToken}); err != nil {
			t.Fatalf("AckLease sf-resched: %v", err)
		}

		st := tbl.Stats()
		if st.BacklogSize != 0 || st.HotItemCount != 0 || st.L0ItemCount != 0 || st.ColdItemCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("expected clean zero state after spillFutureUpTo race, got %+v", st)
		}
		if err := hub.VerifyInvariants(); err != nil {
			t.Fatalf("ReadyHub invariants failed: %v", err)
		}
	})

	t.Run("putfuture_error_rollback_with_concurrent_cancel", func(t *testing.T) {
		_, tbl, clk, _, hc, _ := openHookColdEnv(t, 4105, nil, nil)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 31)
		ptr := makePtr(4, 0, 5310)

		dueAt := now + 120_000
		for _, id := range []string{"rb-cancel", "rb-live"} {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(id),
				GroupID: gid,
				AtMS:    dueAt,
				Payload: []byte("rb-payload"),
			}); err != nil {
				t.Fatalf("Enqueue %s: %v", id, err)
			}
		}

		injectedErr := fmt.Errorf("injected PutFuture I/O failure: %w", ErrColdIndexDraining)
		inPutFuture := make(chan struct{})
		releasePutFuture := make(chan struct{})
		var hooked atomic.Bool
		hc.mu.Lock()
		hc.onPutFuture = func(_ []coldqueue.ColdItem) error {
			if hooked.CompareAndSwap(false, true) {
				close(inPutFuture)
				<-releasePutFuture
				return injectedErr
			}
			return nil
		}
		hc.mu.Unlock()

		persistedLSN := tbl.Stats().PersistedCommitLSN
		spillDone := make(chan error, 1)
		go func() {
			spillDone <- tbl.spillFutureUpTo(persistedLSN)
		}()

		select {
		case <-inPutFuture:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for PutFuture")
		}

		if err := tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: queue.HashItemID([]byte("rb-cancel")),
			GroupID:    gid,
		}); err != nil {
			close(releasePutFuture)
			t.Fatalf("CancelItem during failing PutFuture: %v", err)
		}

		close(releasePutFuture)
		if err := <-spillDone; !errors.Is(err, injectedErr) {
			t.Fatalf("expected injectedErr from spillFutureUpTo, got %v", err)
		}
		hc.mu.Lock()
		hc.onPutFuture = nil
		hc.mu.Unlock()

		// rb-cancel must be dropped and freed; rb-live must be rolled back to L0 cleanly!
		st := tbl.Stats()
		if st.L0ItemCount != 1 || st.ColdItemCount != 0 || st.BacklogSize != 1 || st.AllocatedHotChunks != 1 {
			t.Fatalf("unexpected stats after PutFuture rollback: %+v", st)
		}

		clk.Advance(125 * time.Second)
		if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
			t.Fatalf("PromoteDue after rollback: %v", err)
		}
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5})
		if err != nil || len(clm.Items) != 1 || string(clm.Items[0].ItemID) != "rb-live" {
			t.Fatalf("expected only rb-live after rollback, got items=%+v err=%v", clm.Items, err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clm.Items[0].ItemIDHash, LeaseToken: clm.Items[0].LeaseToken}); err != nil {
			t.Fatalf("AckLease rb-live: %v", err)
		}
		st = tbl.Stats()
		if st.BacklogSize != 0 || st.HotItemCount != 0 || st.L0ItemCount != 0 || st.ColdItemCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("expected clean zero state after draining rb-live, got %+v", st)
		}
	})
}

// TestColdPromoteOffCMU_SpillFutureClampsStalePersistedLSNAndRestoreGen
// verifies spillFutureUpTo/spillFutureBatch never spills unpersisted
// L0 items even if invoked with a stale persistedLSN from before a
// RestoreFromCheckpoint rollback, and aborts cleanly if restoreGen advances
// between 256-item batches.
func TestColdPromoteOffCMU_SpillFutureClampsStalePersistedLSNAndRestoreGen(t *testing.T) {
	ctx := context.Background()

	t.Run("stale_persistedLSN_clamped_under_coldGateMu", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
		rawColdFS := sim.NewSimFS(sim.NewRand(7701))
		rawColdFS.SetRequireAlignedIO(coldqueue.PageSize)
		rawCold, err := coldqueue.Open(coldqueue.Options{FS: rawColdFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = rawCold.Close() }()
		hc := &hookColdStore{ODirectFIFOWheelStore: rawCold}

		var putFutureCalls atomic.Int32
		hc.mu.Lock()
		hc.onPutFuture = func(_ []coldqueue.ColdItem) error {
			putFutureCalls.Add(1)
			return nil
		}
		hc.mu.Unlock()

		log := NewLocalLog()
		log.AutoPersist = false
		tbl, err := NewTable(TableOptions{
			VShard:  22,
			Log:     log,
			Cold:    hc,
			Clock:   clk,
			MaxKHot: 4,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := makePtr(9, 0, 7701)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 7701)

		// Enqueue item 1 and persist it (persistedCommitLSN = 1).
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("persisted-1"), GroupID: gid, AtMS: now, Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue persisted-1: %v", err)
		}
		tbl.SetPersistedCommitLSN(tbl.Stats().AppliedLSN)

		// Enqueue far-future item 2 WITHOUT advancing persistedCommitLSN.
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("unpersisted-future"), GroupID: gid, AtMS: now + 180_000, Payload: []byte("u"),
		}); err != nil {
			t.Fatalf("Enqueue unpersisted-future: %v", err)
		}
		applied := tbl.Stats().AppliedLSN
		if applied <= tbl.Stats().PersistedCommitLSN {
			t.Fatalf("expected applied (%d) > persisted (%d)", applied, tbl.Stats().PersistedCommitLSN)
		}

		// Invoke spillFutureUpTo with a stale persistedLSN > live persistedCommitLSN.
		if err := tbl.spillFutureUpTo(applied + 50); err != nil {
			t.Fatalf("spillFutureUpTo: %v", err)
		}
		if got := putFutureCalls.Load(); got != 0 {
			t.Fatalf("stale persistedLSN leaked unpersisted items to PutFuture (%d calls)", got)
		}
		if st := tbl.Stats(); st.L0ItemCount != 1 || st.ColdItemCount != 0 {
			t.Fatalf("expected unpersisted item to stay in L0, got %+v", st)
		}
	})

	t.Run("restoreGen_change_aborts_next_batch", func(t *testing.T) {
		sh, tbl, clk, _, hc, _ := openHookColdEnv(t, 7702, nil, nil)
		defer func() { _ = sh.Close() }()

		ptr := makePtr(9, 0, 7702)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 7702)
		// Seed 300 far-future items (> 256 batch size) so spillFutureUpTo would
		// normally run 2 batches.
		for i := 0; i < 300; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("ff-gen-%d", i)),
				GroupID: gid,
				AtMS:    now + 180_000 + int64(i)*100,
				Payload: []byte("g"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}

		var putFutureCalls atomic.Int32
		hc.mu.Lock()
		hc.onPutFuture = func(_ []coldqueue.ColdItem) error {
			if putFutureCalls.Add(1) == 1 {
				// Simulate a concurrent RestoreFromCheckpoint advancing restoreGen
				// before batch 2 begins.
				tbl.restoreGen.Add(1)
			}
			return nil
		}
		hc.mu.Unlock()

		if err := tbl.spillFutureUpTo(tbl.Stats().PersistedCommitLSN); err != nil {
			t.Fatalf("spillFutureUpTo: %v", err)
		}
		if got := putFutureCalls.Load(); got != 1 {
			t.Fatalf("expected batch 2 to abort after restoreGen bump; got %d PutFuture calls", got)
		}
		if st := tbl.Stats(); st.L0ItemCount != 44 || st.ColdItemCount != 256 {
			t.Fatalf("expected 256 spilled and 44 remaining in L0, got %+v", st)
		}
	})
}

// TestColdPromoteOffCMU_CloseRacingBetweenL0AndColdDoesNotDropWheelItems
// verifies if Table.Close() runs between L0 promotion and acquiring
// coldGateMu in PromoteDue while the shared ColdQueueStore is still open,
// PromoteDue returns queue.ErrClosed and does NOT skip/retire live cold-wheel
// segments on disk.
func TestColdPromoteOffCMU_CloseRacingBetweenL0AndColdDoesNotDropWheelItems(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	rawColdFS := sim.NewSimFS(sim.NewRand(7703))
	rawColdFS.SetRequireAlignedIO(coldqueue.PageSize)
	rawCold, err := coldqueue.Open(coldqueue.Options{FS: rawColdFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = rawCold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  23,
		Log:     log,
		Cold:    rawCold,
		Clock:   clk,
		MaxKHot: 4,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)

	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 7703)
	ptrCold := makePtr(9, 0, 7703)
	ptrL0 := makePtr(9, 0, 7704)

	// Put one far-future item in cold wheel via SpillAndCheckpoint.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrCold, ItemID: []byte("cold-live"), GroupID: gid, AtMS: now + 180_000, Payload: []byte("cold-data"),
	}); err != nil {
		t.Fatalf("Enqueue cold-live: %v", err)
	}
	if _, _, err := tbl.SpillAndCheckpoint(ctx, 0); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}
	if got := rawCold.Stats().LiveItems; got != 1 {
		t.Fatalf("expected 1 live item in cold wheel, got %d", got)
	}

	// Put one L0 item so PromoteDue triggers queue.l0.after_detach.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrL0, ItemID: []byte("l0-trigger"), GroupID: gid, AtMS: now + 20_000, Payload: []byte("l0-data"),
	}); err != nil {
		t.Fatalf("Enqueue l0-trigger: %v", err)
	}

	clk.Advance(200 * time.Second)

	// Close the Table right inside queue.l0.after_detach (leaving rawCold open).
	var closedOnce atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "queue.l0.after_detach" && closedOnce.CompareAndSwap(false, true) {
			_ = tbl.Close()
		}
	})
	defer sim.SetPointHook(nil)

	_, pErr := tbl.PromoteDue(ctx, clk.NowMS())
	if !errors.Is(pErr, queue.ErrClosed) {
		t.Fatalf("expected queue.ErrClosed when Table closes mid-PromoteDue, got %v", pErr)
	}
	if got := rawCold.Stats().LiveItems; got != 1 {
		t.Fatalf("Table.Close() race destroyed live cold wheel item! cold LiveItems=%d, want 1", got)
	}
}

// when storm-mode AppendFIFO succeeds on pointer A and
// fails on pointer B, commitWrittenColdPlan safely accounts pointer A off cmu,
// retrying PromoteDue completes cleanly without duplicating or losing items,
// and pendingIdxRetired masks coalesce without duplicate entries.
func TestColdPromoteOffCMU_StormModePartialAppendFIFOFailureAndRetry(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, _, hc, hub := openHookColdEnv(t, 7704, nil, func(o *ShardOptions) {
		o.MaxKHot = 2
		o.MinKHot = 1
	})
	defer func() { _ = sh.Close() }()

	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 7704)
	ptrA := makePtr(9, 0, 7710)
	ptrB := makePtr(9, 0, 7711)
	dueAt := now + 180_000

	// Enqueue 5 items per pointer (> MaxKHot=2) into the same L1 minute bucket
	// so storm mode sends 2 to HeadWindow and 3 to ColdFIFO for each pointer.
	for i := 0; i < 5; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrA, ItemID: []byte(fmt.Sprintf("sa-%d", i)), GroupID: gid, AtMS: dueAt + int64(i), Payload: []byte("pa"),
		}); err != nil {
			t.Fatalf("Enqueue sa-%d: %v", i, err)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrB, ItemID: []byte(fmt.Sprintf("sb-%d", i)), GroupID: gid, AtMS: dueAt + int64(i), Payload: []byte("pb"),
		}); err != nil {
			t.Fatalf("Enqueue sb-%d: %v", i, err)
		}
	}
	if _, _, err := tbl.SpillAndCheckpoint(ctx, 0); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}

	clk.Advance(190 * time.Second)

	injectedErr := fmt.Errorf("injected storm AppendFIFO failure on 2nd pointer: %w", ErrColdIndexDraining)
	var appendCalls atomic.Int32
	hc.mu.Lock()
	hc.forceStormMode = true
	hc.onAppendFIFO = func(_ coldqueue.PointerHash, _ coldqueue.LaneID, _ []coldqueue.ColdItem) error {
		if appendCalls.Add(1) == 2 {
			return injectedErr
		}
		return nil
	}
	hc.mu.Unlock()

	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); !errors.Is(err, injectedErr) {
		t.Fatalf("expected injectedErr on partial storm failure, got %v", err)
	}

	// Clear the failure hook and retry PromoteDue.
	hc.mu.Lock()
	hc.onAppendFIFO = nil
	hc.mu.Unlock()

	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("retry PromoteDue: %v", err)
	}

	// Verify pendingIdxRetired masks coalesced cleanly (no duplicate masks per key).
	tbl.pendingIdxRetiredMu.RLock()
	for id, it := range tbl.pendingIdxRetired {
		masks := it.masks
		if len(masks) > 1 {
			tbl.pendingIdxRetiredMu.RUnlock()
			t.Fatalf("item %x accumulated %d duplicate retiredIdxMask entries: %+v", id, len(masks), masks)
		}
	}
	tbl.pendingIdxRetiredMu.RUnlock()

	// Drain both pointers and confirm all 10 items are delivered exactly once.
	gotIDs := make(map[string]int)
	for _, ptr := range []queue.PointerKey{ptrA, ptrB} {
		for {
			clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 10})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(clm.Items) == 0 {
				break
			}
			for _, it := range clm.Items {
				gotIDs[string(it.ItemID)]++
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("AckLease %s: %v", string(it.ItemID), err)
				}
			}
		}
	}
	if len(gotIDs) != 10 {
		t.Fatalf("expected 10 unique items drained after partial storm retry, got %d: %v", len(gotIDs), gotIDs)
	}
	for id, cnt := range gotIDs {
		if cnt != 1 {
			t.Fatalf("item %s delivered %d times, want 1", id, cnt)
		}
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.HotItemCount != 0 || st.ColdItemCount != 0 {
		t.Fatalf("expected zero state after drain, got %+v", st)
	}
	if err := hub.VerifyInvariants(); err != nil {
		t.Fatalf("ReadyHub.VerifyInvariants: %v", err)
	}
}

// TestL0WheelPutBackInTransitUsesLiveEntry verifies PutBackInTransit
// restores the live entry stored in w.inTransit rather than the caller's stale
// copy.
func TestL0WheelPutBackInTransitUsesLiveEntry(t *testing.T) {
	w := newL0Wheel(DefaultL0SlotMaxBytes, DefaultMaxParkTTLMS)
	ptr := makePtr(9, 0, 7720)
	id := queue.HashItemID([]byte("live-in-transit"))

	oldEnt := hotEntry{AtMS: 100_000, ItemIDHash: id, EnqueueLSN: 1, ArenaHandle: ArenaHandle(11)}
	newEnt := hotEntry{AtMS: 200_000, ItemIDHash: id, EnqueueLSN: 2, ArenaHandle: ArenaHandle(22)}

	w.Add(ptr, oldEnt, true)
	detached := w.CollectSpillableFuture(1, 10)
	if len(detached) != 1 {
		t.Fatalf("expected 1 detached entry, got %d", len(detached))
	}

	// Simulate the item being canceled and a newer revision entering inTransit.
	if _, ok := w.Remove(id); !ok {
		t.Fatalf("Remove old entry failed")
	}
	w.Add(ptr, newEnt, true)
	detached2 := w.CollectSpillableFuture(1, 10)
	if len(detached2) != 1 {
		t.Fatalf("expected 1 detached new entry, got %d", len(detached2))
	}

	// PutBackInTransit called with the stale snapshot must preserve newEnt.
	if !w.PutBackInTransit(detached[0]) {
		t.Fatalf("PutBackInTransit returned false")
	}
	got, ok := w.Get(id)
	if !ok {
		t.Fatalf("entry missing after PutBackInTransit")
	}
	if got.Entry.ArenaHandle != newEnt.ArenaHandle || got.Entry.AtMS != newEnt.AtMS || !got.farFuture {
		t.Fatalf("PutBackInTransit restored stale entry %+v, want live %+v", got.Entry, newEnt)
	}
}
