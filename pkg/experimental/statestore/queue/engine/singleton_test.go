package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func newSingletonTestTable(t *testing.T, withCold bool) (*Table, *LocalLog, *sim.SimClock, *coldqueue.ODirectFIFOWheelStore) {
	t.Helper()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	var cold *coldqueue.ODirectFIFOWheelStore
	var coldStore coldqueue.ColdQueueStore
	if withCold {
		fs := sim.NewSimFS(sim.NewRand(4242))
		fs.SetRequireAlignedIO(coldqueue.PageSize)
		var err error
		cold, err = coldqueue.Open(coldqueue.Options{
			FS:     fs,
			Clock:  clk,
			SyncIO: true,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		coldStore = cold
		t.Cleanup(func() { _ = cold.Close() })
	}
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:       1,
		Log:          log,
		Clock:        clk,
		Cold:         coldStore,
		MaxKHot:      2,
		MinKHot:      1,
		PoisonOnFree: true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	t.Cleanup(func() { _ = tbl.Close() })
	return tbl, log, clk, cold
}

func TestSingletonLifecycleAndInvariants(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newSingletonTestTable(t, false)

	ptr1 := makePtr(10, 1, 100)
	ptr2 := makePtr(10, 2, 101)
	scopeL4 := ptr1.Scope.L4
	keyHash := queue.HashSingletonKey("sgl-key-1")
	run1 := makeGroupIDWithTS(clk.NowMS(), 1)
	run2 := makeGroupIDWithTS(clk.NowMS(), 2)

	// 1. Acquire singleton lock with item 1.
	enq1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("step-1"),
		GroupID:          run1,
		AtMS:             clk.NowMS(),
		Payload:          []byte("p1"),
		SingletonKeyHash: keyHash,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	if err != nil {
		t.Fatalf("Enqueue step-1: %v", err)
	}
	owner, held, err := tbl.GetSingletonRunID(scopeL4, keyHash)
	if err != nil || !held || owner != run1 {
		t.Fatalf("want owner=%x held=true err=nil, got owner=%x held=%v err=%v", run1, owner, held, err)
	}

	// 2. Duplicate item check runs BEFORE singleton check (returns ErrDuplicateItem even for another group).
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("step-1"),
		GroupID:          run2,
		AtMS:             clk.NowMS(),
		Payload:          []byte("p1-dup"),
		SingletonKeyHash: keyHash,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	}); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("duplicate live item must return ErrDuplicateItem before ErrSingletonExists, got %v", err)
	}

	// 3. Different run with same singleton key is rejected with ErrSingletonExists.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("run2-step-1"),
		GroupID:          run2,
		AtMS:             clk.NowMS(),
		Payload:          []byte("p2"),
		SingletonKeyHash: keyHash,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	}); !errors.Is(err, queue.ErrSingletonExists) {
		t.Fatalf("want ErrSingletonExists for run2, got %v", err)
	}

	// 4. Same run can enqueue another item with HasSingletonKey: true (no-op on lock)
	//    AND a follow-up item with HasSingletonKey: false, TrackSingleton: true,
	//    AND a system item with TrackSingleton: false (NOT tracked!).
	enq2, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:        ptr2,
		ItemID:         []byte("step-2"),
		GroupID:        run1,
		AtMS:           clk.NowMS(),
		Payload:        []byte("p2"),
		TrackSingleton: true,
	})
	if err != nil {
		t.Fatalf("Enqueue step-2: %v", err)
	}
	enqSys, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:        ptr2,
		ItemID:         []byte("sys-item"),
		GroupID:        run1,
		AtMS:           clk.NowMS(),
		Payload:        []byte("sys"),
		TrackSingleton: false,
	})
	if err != nil {
		t.Fatalf("Enqueue sys-item: %v", err)
	}
	if snap := tbl.SingletonSnapshot(); len(snap) != 1 || len(snap[0].Items) != 2 {
		t.Fatalf("expected 1 lock with 2 tracked non-system items, got %+v", snap)
	}

	// 5. Claim step-1, Requeue it to ptr2 -> lock & membership preserved!
	cl1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(cl1.Items) != 1 {
		t.Fatalf("ClaimBatch step-1: items=%d err=%v", len(cl1.Items), err)
	}
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: enq1.ItemIDHash,
		LeaseToken: cl1.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		NewPointer: &ptr2,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("Requeue step-1 -> ptr2: %v", err)
	}
	if err := tbl.VerifySingletonInvariants(); err != nil {
		t.Fatalf("VerifySingletonInvariants after Requeue: %v", err)
	}

	// 6. Claim step-1, step-2, and sys-item on ptr2 and CommitLease(Ack step-1, Next step-3 for run1).
	cl1b, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 3, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(cl1b.Items) != 3 {
		t.Fatalf("ClaimBatch ptr2: items=%d err=%v", len(cl1b.Items), err)
	}
	var tok1, tok2 uint64
	for _, it := range cl1b.Items {
		switch it.ItemIDHash {
		case enq1.ItemIDHash:
			tok1 = it.LeaseToken
		case enq2.ItemIDHash:
			tok2 = it.LeaseToken
		}
	}
	if tok1 == 0 || tok2 == 0 {
		t.Fatalf("missing lease tokens: tok1=%d tok2=%d", tok1, tok2)
	}

	// Ack step-2 first; lock stays held by step-1.
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: enq2.ItemIDHash, LeaseToken: tok2, ClientID: "w1"}); err != nil {
		t.Fatalf("AckLease step-2: %v", err)
	}
	if owner, held, err := tbl.GetSingletonRunID(scopeL4, keyHash); err != nil || !held || owner != run1 {
		t.Fatalf("lock must remain held while step-1 is live (err=%v)", err)
	}

	// CommitLease(Ack step-1 -> Enqueue step-3 for run1): lock MUST stay held without gap!
	nextResps, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{
			ItemIDHash:       enq1.ItemIDHash,
			LeaseToken:       tok1,
			ClientID:         "w1",
			IdempotencyTTLMS: 60_000,
		},
		Next: []queue.EnqueueReq{{
			Pointer:        ptr1,
			ItemID:         []byte("step-3"),
			GroupID:        run1,
			AtMS:           clk.NowMS(),
			Payload:        []byte("p3"),
			TrackSingleton: true,
		}},
	})
	if err != nil || len(nextResps) != 1 {
		t.Fatalf("CommitLease step-1 -> step-3: resps=%v err=%v", nextResps, err)
	}
	if owner, held, err := tbl.GetSingletonRunID(scopeL4, keyHash); err != nil || !held || owner != run1 {
		t.Fatalf("CommitLease must keep singleton lock held across step transition (err=%v)", err)
	}

	// Ack step-3 -> even though sys-item is STILL live, singleton lock MUST be atomically released!
	cl3, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1"})
	if err != nil || len(cl3.Items) != 1 {
		t.Fatalf("ClaimBatch step-3: items=%d err=%v", len(cl3.Items), err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash:       nextResps[0].ItemIDHash,
		LeaseToken:       cl3.Items[0].LeaseToken,
		ClientID:         "w1",
		IdempotencyTTLMS: 60_000,
	}); err != nil {
		t.Fatalf("AckLease step-3: %v", err)
	}
	if _, held, err := tbl.GetSingletonRunID(scopeL4, keyHash); err != nil || held {
		t.Fatalf("singleton lock must be released once all non-system items finish (even if sys-item %x is live, err=%v)", enqSys.ItemIDHash, err)
	}

	// 7. Retrying acked step-1 (in seenRing) with HasSingletonKey MUST NOT re-acquire lock!
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("step-1"),
		GroupID:          run2,
		AtMS:             clk.NowMS(),
		Payload:          []byte("retry-p1"),
		SingletonKeyHash: keyHash,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("seenRing retry must return ErrIdempotentDuplicate, got %v", err)
	}
	if _, held, err := tbl.GetSingletonRunID(scopeL4, keyHash); err != nil || held {
		t.Fatalf("seenRing retry must NOT acquire singleton lock (err=%v)", err)
	}
	if err := tbl.VerifySingletonInvariants(); err != nil {
		t.Fatalf("VerifySingletonInvariants final: %v", err)
	}
}

func TestSingletonColdSpillCancelsDeleteAndCheckpoint(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, cold := newSingletonTestTable(t, true)

	ptr1 := makePtr(20, 1, 200)
	ptr2 := makePtr(20, 2, 201)
	scopeL4 := ptr1.Scope.L4

	// Acquire 4 distinct singleton locks and spill items to cold!
	kItem := queue.HashSingletonKey("k-cancel-item")
	kGroup := queue.HashSingletonKey("k-cancel-group")
	kPtr := queue.HashSingletonKey("k-cancel-ptr")
	kBulk := queue.HashSingletonKey("k-bulk-cancel")
	kDel := queue.HashSingletonKey("k-delete")

	runItem := makeGroupIDWithTS(clk.NowMS(), 11)
	runGroup := makeGroupIDWithTS(clk.NowMS(), 12)
	runPtr := makeGroupIDWithTS(clk.NowMS(), 13)
	runBulk := makeGroupIDWithTS(clk.NowMS()+5000, 14)
	runDel := makeGroupIDWithTS(clk.NowMS(), 15)

	enq := func(ptr queue.PointerKey, id string, gid [16]byte, kh [16]byte, at int64) queue.ItemKey {
		t.Helper()
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr,
			ItemID:           []byte(id),
			GroupID:          gid,
			AtMS:             at,
			Payload:          []byte(id),
			SingletonKeyHash: kh,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		})
		if err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
		return r.ItemIDHash
	}

	hItem := enq(ptr1, "cold-item", runItem, kItem, clk.NowMS()+10)
	_ = enq(ptr1, "cold-group", runGroup, kGroup, clk.NowMS()+20)
	_ = enq(ptr2, "cold-ptr", runPtr, kPtr, clk.NowMS()+30)
	_ = enq(ptr1, "cold-bulk", runBulk, kBulk, clk.NowMS()+40)
	hDel := enq(ptr1, "cold-del", runDel, kDel, clk.NowMS()+50)

	// Force spill to cold storage + checkpoint + restore!
	if err := tbl.spillPointerUpTo(ptr1, 0, log.LastLSN()); err != nil {
		t.Fatalf("spillPointerUpTo ptr1: %v", err)
	}
	if err := tbl.spillPointerUpTo(ptr2, 0, log.LastLSN()); err != nil {
		t.Fatalf("spillPointerUpTo ptr2: %v", err)
	}
	if err := cold.FlushUpTo(ctx, 1, log.LastLSN()); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	// Verify all 5 locks survived cold spill untouched.
	snapBeforeCkpt := tbl.SingletonSnapshot()
	if len(snapBeforeCkpt) != 5 {
		t.Fatalf("expected 5 singleton locks after cold spill, got %d", len(snapBeforeCkpt))
	}

	// Checkpoint & Restore into a brand-new Table -> bit-for-bit identical singleton state!
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	tbl2, err := NewTable(TableOptions{
		VShard:       1,
		Log:          NewLocalLog(),
		Clock:        clk,
		Cold:         cold,
		MaxKHot:      2,
		MinKHot:      1,
		PoisonOnFree: true,
	})
	if err != nil {
		t.Fatalf("NewTable tbl2: %v", err)
	}
	defer func() { _ = tbl2.Close() }()
	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	if !SingletonSnapshotsEqual(snapBeforeCkpt, tbl2.SingletonSnapshot()) {
		t.Fatalf("checkpoint/restore singleton mismatch:\nbefore=%+v\nafter=%+v", snapBeforeCkpt, tbl2.SingletonSnapshot())
	}
	if err := tbl2.VerifySingletonInvariants(); err != nil {
		t.Fatalf("tbl2 VerifySingletonInvariants: %v", err)
	}

	// Now test every cold removal path on tbl:
	// 1. CancelItem on cold item -> releases kItem
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr1, ItemIDHash: hItem, GroupID: runItem}); err != nil {
		t.Fatalf("CancelItem cold: %v", err)
	}
	if _, held, err := tbl.GetSingletonRunID(scopeL4, kItem); err != nil || held {
		t.Fatalf("CancelItem on cold item must release singleton lock (err=%v)", err)
	}

	// 2. CancelGroup on cold item -> releases kGroup
	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: runGroup, GroupScope: scopeL4}); err != nil {
		t.Fatalf("CancelGroup cold: %v", err)
	}
	if _, held, err := tbl.GetSingletonRunID(scopeL4, kGroup); err != nil || held {
		t.Fatalf("CancelGroup on cold item must release singleton lock (err=%v)", err)
	}

	// 3. CancelPointer on ptr2 -> releases kPtr
	if err := tbl.CancelPointer(ctx, ptr2); err != nil {
		t.Fatalf("CancelPointer ptr2: %v", err)
	}
	if _, held, err := tbl.GetSingletonRunID(scopeL4, kPtr); err != nil || held {
		t.Fatalf("CancelPointer on cold item must release singleton lock (err=%v)", err)
	}

	// 4. BulkCancel matching runBulk's timestamp window -> releases kBulk (and NOT kDel!)
	if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: scopeL4,
		StartMS:    clk.NowMS() + 4000,
		EndMS:      clk.NowMS() + 6000,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	if _, held, err := tbl.GetSingletonRunID(scopeL4, kBulk); err != nil || held {
		t.Fatalf("BulkCancel on cold item must release singleton lock (err=%v)", err)
	}
	if owner, held, err := tbl.GetSingletonRunID(scopeL4, kDel); err != nil || !held || owner != runDel {
		t.Fatalf("BulkCancel must not release non-matching lock kDel (err=%v)", err)
	}

	// 5. MutateItemByID(Delete: true) on cold item -> releases kDel
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:       hDel,
		Delete:           true,
		IdempotencyTTLMS: 60_000,
	}); err != nil {
		t.Fatalf("MutateItemByID(Delete) cold: %v", err)
	}
	if _, held, err := tbl.GetSingletonRunID(scopeL4, kDel); err != nil || held {
		t.Fatalf("MutateItemByID(Delete) on cold item must release singleton lock (err=%v)", err)
	}
	if len(tbl.SingletonSnapshot()) != 0 {
		t.Fatalf("expected 0 singleton locks remaining, got %+v", tbl.SingletonSnapshot())
	}
	if err := tbl.VerifySingletonInvariants(); err != nil {
		t.Fatalf("VerifySingletonInvariants: %v", err)
	}
}

func TestSingletonCodecRoundTrip(t *testing.T) {
	ptr := makePtr(3, 1, 42)
	id := []byte("codec-sgl-item")
	enq := Mutation{
		Op:               OpEnqueue,
		Pointer:          ptr,
		GroupID:          makeGroupIDWithTS(1000, 7),
		ItemIDHash:       queue.HashItemID(id),
		ItemID:           id,
		Payload:          []byte("payload"),
		AtMS:             1000,
		NowMS:            1000,
		Attempt:          2,
		SingletonKeyHash: queue.HashSingletonKey("k-codec"),
		HasSingletonKey:  true,
		TrackSingleton:   true,
	}
	relCAS := Mutation{
		Op:               OpReleaseSingleton,
		GroupScope:       ptr.Scope.L4,
		SingletonKeyHash: queue.HashSingletonKey("k-codec"),
		GroupID:          enq.GroupID,
	}
	relUncond := Mutation{
		Op:               OpReleaseSingleton,
		GroupScope:       ptr.Scope.L4,
		SingletonKeyHash: queue.HashSingletonKey("k-codec-2"),
	}

	for _, m := range []Mutation{enq, relCAS, relUncond} {
		enc := AppendMutation(nil, &m)
		if len(enc) != mutationWireLen(&m) {
			t.Fatalf("op=%d wire len mismatch: encoded=%d wireLen=%d", m.Op, len(enc), mutationWireLen(&m))
		}
		dec, err := DecodeMutations(nil, enc)
		if err != nil || len(dec) != 1 {
			t.Fatalf("op=%d DecodeMutations: len=%d err=%v", m.Op, len(dec), err)
		}
		got := dec[0]
		if got.Op != m.Op || got.GroupScope != m.GroupScope || got.GroupID != m.GroupID ||
			got.SingletonKeyHash != m.SingletonKeyHash || got.HasSingletonKey != m.HasSingletonKey ||
			got.TrackSingleton != m.TrackSingleton {
			t.Fatalf("op=%d roundtrip mismatch:\ngot =%+v\nwant=%+v", m.Op, got, m)
		}
	}
}
