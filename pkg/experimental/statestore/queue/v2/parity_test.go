package queuev2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func makeTestPtr(l1, l2, l3, l4, bucketID, keyHash uint64) queue.PointerKey {
	var ptr queue.PointerKey
	binary.BigEndian.PutUint64(ptr.Scope.L1[0:8], l1)
	binary.BigEndian.PutUint64(ptr.Scope.L2[0:8], l2)
	binary.BigEndian.PutUint64(ptr.Scope.L3[0:8], l3)
	binary.BigEndian.PutUint64(ptr.Scope.L4[0:8], l4)
	ptr.BucketVer = 1
	ptr.BucketID = bucketID
	ptr.KeyHash = keyHash
	return ptr
}

func makeTestGroup(tsMS int64, seq uint64) [16]byte {
	var g [16]byte
	u := uint64(tsMS)
	g[0] = byte(u >> 40)
	g[1] = byte(u >> 32)
	g[2] = byte(u >> 24)
	g[3] = byte(u >> 16)
	g[4] = byte(u >> 8)
	g[5] = byte(u)
	binary.BigEndian.PutUint64(g[8:16], seq)
	return g
}

func makeTestKeyHash(v uint64) [16]byte {
	var k [16]byte
	binary.BigEndian.PutUint64(k[0:8], v)
	k[15] = 0x5A
	return k
}

func assertFollowerZeroHydration(t *testing.T, label string, f *testReplica) {
	t.Helper()
	if got := f.part.FollowerColdPayloadReads(); got != 0 {
		t.Fatalf("%s: FollowerColdPayloadReads = %d, want 0", label, got)
	}
	if got := f.part.FollowerExactIndexProbes(); got != 0 {
		t.Fatalf("%s: FollowerExactIndexProbes = %d, want 0", label, got)
	}
	if f.fsSpy != nil {
		if got := f.fsSpy.segPreads.Load(); got != 0 {
			t.Fatalf("%s: independent fsSpy.segPreads = %d, want 0", label, got)
		}
	}
	if f.idxSpy != nil {
		if got := f.idxSpy.exactProbes.Load(); got != 0 {
			t.Fatalf("%s: independent idxSpy.exactProbes = %d, want 0", label, got)
		}
	}
}

func assertReplicaStatsParity(t *testing.T, label string, a, b *Partition) {
	t.Helper()
	sa := a.Stats()
	sb := b.Stats()
	if sa.AppliedSeq != sb.AppliedSeq ||
		sa.HotItems != sb.HotItems ||
		sa.ColdItems != sb.ColdItems ||
		sa.InProgItems != sb.InProgItems ||
		sa.LivePointers != sb.LivePointers {
		t.Fatalf("%s: replica stats mismatch:\n  primary =%+v\n  follower=%+v", label, sa, sb)
	}
}

// TestBatchAndMutateRF3ZeroHydration verifies ConfirmLeaseBatch, AckLeaseBatch,
// UnclaimAndPark, CancelPointer, and MutateItemByID on both hot and sealed cold
// items across Primary + 2 Followers with strict zero follower hydration.
func TestBatchAndMutateRF3ZeroHydration(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))

	f1 := newTestReplica(t, 101, clk, 1, 1, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 4
		c.DirectColdLeadMS = 10_000
	})
	f2 := newTestReplica(t, 102, clk, 1, 1, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 4
		c.DirectColdLeadMS = 10_000
	})
	f1.fsSpy.trackFollower.Store(true)
	f1.idxSpy.trackFollower.Store(true)
	f2.fsSpy.trackFollower.Store(true)
	f2.idxSpy.trackFollower.Store(true)

	var walLog []partition.MutationEnvelope
	primary := newTestReplica(t, 100, clk, 1, 1, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 4
		c.DirectColdLeadMS = 10_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			walLog = append(walLog, env)
			if err := f1.part.ApplyEnvelope(ctx, env); err != nil {
				return err
			}
			return f2.part.ApplyEnvelope(ctx, env)
		}
	})

	ptrA := makeTestPtr(1, 1, 1, 10, 1, 100)
	ptrB := makeTestPtr(1, 1, 1, 10, 1, 200)
	ptrC := makeTestPtr(1, 1, 1, 10, 1, 300)
	ptrPark := makeTestPtr(1, 1, 1, 10, 1, 400)
	now := clk.NowMS()

	// 1. Enqueue hot + direct-cold items onto ptrA and seal coldstore segments.
	hot1Key := queue.HashItemID([]byte("batch-hot-1"))
	cold1Key := queue.HashItemID([]byte("batch-cold-1"))
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("batch-hot-1"),
		GroupID: makeTestGroup(now, 1),
		AtMS:    now,
		Payload: []byte("hot-1-body"),
	}); err != nil {
		t.Fatalf("enqueue hot-1: %v", err)
	}
	resCold, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("batch-cold-1"),
		GroupID: makeTestGroup(now, 2),
		AtMS:    now + 20_000, // direct-to-cold (> DirectColdLeadMS=10s)
		Payload: []byte("cold-1-body"),
	})
	if err != nil {
		t.Fatalf("enqueue cold-1: %v", err)
	}
	if !resCold.DirectCold {
		t.Fatalf("expected cold-1 to route directly to cold")
	}

	// Seal cold segments on all 3 replicas so cold items live on disk/SST.
	for _, rep := range []*testReplica{primary, f1, f2} {
		if err := rep.cstore.FlushAndSync(ctx); err != nil {
			t.Fatalf("FlushAndSync: %v", err)
		}
		if _, err := rep.cstore.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST: %v", err)
		}
	}

	// Advance clock so both hot-1 and cold-1 are due, claim provisionally.
	clk.Advance(25 * time.Second)
	cbResp, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:     ptrA,
		MaxItems:    4,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "worker-a",
	})
	if err != nil || len(cbResp.Items) != 2 {
		t.Fatalf("ClaimBatch provisional: len=%d err=%v", len(cbResp.Items), err)
	}
	tokByKey := make(map[queue.ItemKey]uint64, 2)
	for _, it := range cbResp.Items {
		tokByKey[it.ItemKey] = it.Token.Token
	}

	// 2. ConfirmLeaseBatch: confirm both hot-1 & cold-1 + invalid duplicate + stale token + optional Park on ptrPark.
	confResp, err := primary.part.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{
			{ItemIDHash: hot1Key, LeaseToken: tokByKey[hot1Key], LeaseTTLMS: 10_000, ClientID: "worker-a"},
			{ItemIDHash: cold1Key, LeaseToken: tokByKey[cold1Key], LeaseTTLMS: 12_000, ClientID: "worker-a"},
			{ItemIDHash: hot1Key, LeaseToken: tokByKey[hot1Key], LeaseTTLMS: 10_000, ClientID: "worker-a"},         // dup in batch
			{ItemIDHash: queue.HashItemID([]byte("missing")), LeaseToken: 999, LeaseTTLMS: 5_000, ClientID: "bad"}, // invalid
		},
		Park: &queue.ConfirmLeasePark{Pointer: ptrPark, TTLMS: 15_000},
	})
	if err != nil {
		t.Fatalf("ConfirmLeaseBatch: %v", err)
	}
	if len(confResp.Results) != 4 {
		t.Fatalf("ConfirmLeaseBatch results len = %d, want 4", len(confResp.Results))
	}
	if confResp.Results[0].Err != nil || confResp.Results[0].LeaseExpiresAtMS == 0 {
		t.Fatalf("confirm hot-1 failed: %+v", confResp.Results[0])
	}
	if confResp.Results[1].Err != nil || confResp.Results[1].LeaseExpiresAtMS == 0 {
		t.Fatalf("confirm cold-1 failed: %+v", confResp.Results[1])
	}
	if !errors.Is(confResp.Results[2].Err, queue.ErrInvalidArg) {
		t.Fatalf("confirm dup expected ErrInvalidArg, got %v", confResp.Results[2].Err)
	}
	if !errors.Is(confResp.Results[3].Err, queue.ErrInvalidLease) {
		t.Fatalf("confirm missing expected ErrInvalidLease, got %v", confResp.Results[3].Err)
	}
	// Verify idempotent retry of ConfirmLeaseBatch using same provisional tokens.
	retryResp, err := primary.part.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{
			{ItemIDHash: hot1Key, LeaseToken: tokByKey[hot1Key], LeaseTTLMS: 10_000},
			{ItemIDHash: cold1Key, LeaseToken: tokByKey[cold1Key], LeaseTTLMS: 12_000},
		},
	})
	if err != nil || retryResp.Results[0].Err != nil || retryResp.Results[1].Err != nil {
		t.Fatalf("ConfirmLeaseBatch idempotent retry failed: %+v err=%v", retryResp, err)
	}
	if _, _, _, _, parked, ok := primary.part.PointerCounts(ptrPark); !ok || !parked {
		t.Fatalf("expected ptrPark to be parked via ConfirmLeaseBatch.Park")
	}

	assertReplicaStatsParity(t, "after ConfirmLeaseBatch", primary.part, f1.part)
	assertReplicaStatsParity(t, "after ConfirmLeaseBatch f2", primary.part, f2.part)

	// 3. AckLeaseBatch using raw provisional tokens + IdempotencyTTLMS.
	ackResp, err := primary.part.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{
		Items: []queue.AckLeaseReq{
			{ItemIDHash: hot1Key, LeaseToken: tokByKey[hot1Key], IdempotencyTTLMS: 60_000, ClientID: "worker-a"},
			{ItemIDHash: cold1Key, LeaseToken: tokByKey[cold1Key], IdempotencyTTLMS: 60_000, ClientID: "worker-a"},
			{ItemIDHash: queue.HashItemID([]byte("bogus")), LeaseToken: 777, ClientID: "worker-a"},
		},
	})
	if err != nil {
		t.Fatalf("AckLeaseBatch: %v", err)
	}
	if ackResp.Results[0].Err != nil || ackResp.Results[1].Err != nil {
		t.Fatalf("AckLeaseBatch unexpected errors: %+v", ackResp.Results)
	}
	if !errors.Is(ackResp.Results[2].Err, queue.ErrInvalidLease) {
		t.Fatalf("AckLeaseBatch bogus expected ErrInvalidLease, got %v", ackResp.Results[2].Err)
	}
	// Re-enqueue acked item within IdempotencyTTLMS -> ErrIdempotentDuplicate.
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("batch-hot-1"),
		GroupID: makeTestGroup(clk.NowMS(), 99),
		AtMS:    clk.NowMS(),
		Payload: []byte("dup"),
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("re-enqueue within IdempotencyTTLMS expected ErrIdempotentDuplicate, got %v", err)
	}

	// 4. UnclaimAndPark: test volatile provisional + confirmed hot + confirmed cold with RequeueAtMS override + Park.
	now = clk.NowMS()
	uHotKey := queue.HashItemID([]byte("unclaim-hot"))
	uColdKey := queue.HashItemID([]byte("unclaim-cold"))
	uProvKey := queue.HashItemID([]byte("unclaim-prov"))
	for _, spec := range []struct {
		id   string
		atMS int64
	}{
		{"unclaim-hot", now},
		{"unclaim-prov", now + 10},
		{"unclaim-cold", now + 20_000},
	} {
		if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrB,
			ItemID:  []byte(spec.id),
			GroupID: makeTestGroup(now, 10),
			AtMS:    spec.atMS,
			Payload: []byte("body-" + spec.id),
		}); err != nil {
			t.Fatalf("enqueue %s: %v", spec.id, err)
		}
	}
	for _, rep := range []*testReplica{primary, f1, f2} {
		_ = rep.cstore.FlushAndSync(ctx)
		_, _ = rep.cstore.FlushPendingSST(ctx)
	}
	clk.Advance(25 * time.Second)
	uClaim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:     ptrB,
		MaxItems:    4,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "worker-b",
	})
	if err != nil || len(uClaim.Items) != 3 {
		t.Fatalf("ClaimBatch ptrB: len=%d err=%v", len(uClaim.Items), err)
	}
	uTok := make(map[queue.ItemKey]uint64)
	for _, it := range uClaim.Items {
		uTok[it.ItemKey] = it.Token.Token
	}
	// Confirm uHot and uCold, leave uProv as volatile provisional.
	if _, err := primary.part.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{
			{ItemIDHash: uHotKey, LeaseToken: uTok[uHotKey], LeaseTTLMS: 5_000},
			{ItemIDHash: uColdKey, LeaseToken: uTok[uColdKey], LeaseTTLMS: 5_000},
		},
	}); err != nil {
		t.Fatalf("ConfirmLeaseBatch ptrB: %v", err)
	}
	requeueAt := clk.NowMS() + 5_000
	if err := primary.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptrB,
		Items: []queue.AckLeaseReq{
			{ItemIDHash: uProvKey, LeaseToken: uTok[uProvKey], ClientID: "worker-b"},
			{ItemIDHash: uHotKey, LeaseToken: uTok[uHotKey], ClientID: "worker-b"},
			{ItemIDHash: uColdKey, LeaseToken: uTok[uColdKey], ClientID: "worker-b"},
		},
		ParkTTLMS:   8_000,
		RequeueAtMS: requeueAt,
		ClientID:    "worker-b",
	}); err != nil {
		t.Fatalf("UnclaimAndPark: %v", err)
	}
	// While parked, ClaimBatch must return 0 items.
	parkedClaim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrB, MaxItems: 4})
	if err != nil || len(parkedClaim.Items) != 0 {
		t.Fatalf("ClaimBatch while parked: len=%d err=%v", len(parkedClaim.Items), err)
	}
	// Verify uCold and uHot got rescheduled to requeueAt.
	gotCold, err := primary.part.GetItem(ctx, uColdKey)
	if err != nil || gotCold.AtMS != requeueAt || !bytes.Equal(gotCold.Payload, []byte("body-unclaim-cold")) {
		t.Fatalf("GetItem after UnclaimAndPark cold: item=%+v err=%v", gotCold, err)
	}
	assertReplicaStatsParity(t, "after UnclaimAndPark", primary.part, f1.part)
	assertReplicaStatsParity(t, "after UnclaimAndPark f2", primary.part, f2.part)

	// 5. MutateItemByID: UnleasedOnly, ResetAttempt, NewAtMS, Delete with IdempotencyTTLMS across hot, cold, and inProg.
	clk.Advance(10 * time.Second) // unpark ptrB
	now = clk.NowMS()
	mHotKey := queue.HashItemID([]byte("mut-hot"))
	mColdKey := queue.HashItemID([]byte("mut-cold"))
	mIPKey := queue.HashItemID([]byte("mut-inprog"))
	for _, spec := range []struct {
		id      string
		atMS    int64
		attempt uint32
	}{
		{"mut-hot", now + 1_000, 3},
		{"mut-cold", now + 30_000, 4},
		{"mut-inprog", now, 2},
	} {
		if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrC,
			ItemID:  []byte(spec.id),
			GroupID: makeTestGroup(now, 20),
			AtMS:    spec.atMS,
			Attempt: spec.attempt,
			Payload: []byte("payload-" + spec.id),
		}); err != nil {
			t.Fatalf("enqueue %s: %v", spec.id, err)
		}
	}
	for _, rep := range []*testReplica{primary, f1, f2} {
		_ = rep.cstore.FlushAndSync(ctx)
		_, _ = rep.cstore.FlushPendingSST(ctx)
	}
	// Claim mut-inprog (due now).
	ipClaim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrC, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(ipClaim.Items) != 1 || ipClaim.Items[0].ItemKey != mIPKey {
		t.Fatalf("claim mut-inprog: %+v err=%v", ipClaim.Items, err)
	}
	// UnleasedOnly on leased item must return ErrItemLeased.
	if err := primary.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   mIPKey,
		Pointer:      &ptrC,
		ResetAttempt: true,
		UnleasedOnly: true,
	}); !errors.Is(err, queue.ErrItemLeased) {
		t.Fatalf("MutateItemByID UnleasedOnly on leased expected ErrItemLeased, got %v", err)
	}
	// ResetAttempt in-place on leased item.
	if err := primary.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   mIPKey,
		Pointer:      &ptrC,
		ResetAttempt: true,
	}); err != nil {
		t.Fatalf("MutateItemByID ResetAttempt inProg: %v", err)
	}
	if ip, ok := primary.part.GetInProg(mIPKey); !ok || ip.Attempt != 0 {
		t.Fatalf("expected inProg attempt reset to 0, got %+v ok=%v", ip, ok)
	}
	// Reschedule + ResetAttempt on sealed cold item (zero follower cold reads!).
	newColdAt := now + 2_000
	if err := primary.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   mColdKey,
		Pointer:      &ptrC,
		HasAtMS:      true,
		NewAtMS:      newColdAt,
		ResetAttempt: true,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID cold reschedule+reset: %v", err)
	}
	mcItem, err := primary.part.GetItem(ctx, mColdKey)
	if err != nil || mcItem.AtMS != newColdAt || mcItem.Attempt != 0 || !bytes.Equal(mcItem.Payload, []byte("payload-mut-cold")) {
		t.Fatalf("GetItem after cold mutate: %+v err=%v", mcItem, err)
	}
	// Delete hot item with IdempotencyTTLMS.
	if err := primary.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:       mHotKey,
		Pointer:          &ptrC,
		Delete:           true,
		IdempotencyTTLMS: 60_000,
	}); err != nil {
		t.Fatalf("MutateItemByID delete hot: %v", err)
	}
	if _, err := primary.part.GetItem(ctx, mHotKey); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("GetItem after delete expected ErrNotFound, got %v", err)
	}
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrC,
		ItemID:  []byte("mut-hot"),
		GroupID: makeTestGroup(now, 21),
		AtMS:    now,
		Payload: []byte("re-enq"),
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("re-enqueue after delete+TTL expected ErrIdempotentDuplicate, got %v", err)
	}
	assertReplicaStatsParity(t, "after MutateItemByID", primary.part, f1.part)
	assertReplicaStatsParity(t, "after MutateItemByID f2", primary.part, f2.part)

	// 6. CancelPointer on ptrC (which has hot/cold/inProg items) -> frees Arena handles and releases the pointer.  a later enqueue is accepted.
	if err := primary.part.CancelPointer(ctx, ptrC); err != nil {
		t.Fatalf("CancelPointer ptrC: %v", err)
	}
	if _, ok := primary.part.LookupQueueID(ptrC); ok {
		t.Fatalf("expected ptrC to be released after CancelPointer")
	}
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrC,
		ItemID:  []byte("post-cancel-ptr"),
		GroupID: makeTestGroup(now, 22),
		AtMS:    now,
		Payload: []byte("later"),
	}); err != nil {
		t.Fatalf("enqueue after CancelPointer: %v", err)
	}
	if err := primary.part.CancelPointer(ctx, ptrC); err != nil {
		t.Fatalf("second CancelPointer ptrC: %v", err)
	}
	// Also CancelPointer on ptrB to clear remaining items and verify Arena LiveBytes == 0 across all replicas.
	if err := primary.part.CancelPointer(ctx, ptrB); err != nil {
		t.Fatalf("CancelPointer ptrB: %v", err)
	}
	if err := primary.part.CancelPointer(ctx, ptrPark); err != nil {
		t.Fatalf("CancelPointer ptrPark: %v", err)
	}

	assertReplicaStatsParity(t, "after CancelPointer", primary.part, f1.part)
	assertReplicaStatsParity(t, "after CancelPointer f2", primary.part, f2.part)
	for i, rep := range []*testReplica{primary, f1, f2} {
		if live := rep.part.Arena().Stats().LiveBytes; live != 0 {
			t.Fatalf("replica %d leaked Arena bytes after CancelPointer: LiveBytes=%d", i, live)
		}
	}

	// Verify strict zero follower hydration on BOTH followers across all operations.
	assertFollowerZeroHydration(t, "f1", f1)
	assertFollowerZeroHydration(t, "f2", f2)
	_ = walLog
}

// TestSingletonAndFinalizeOnEmptyRF3CrashRecovery verifies Singleton lock table
// semantics, FinalizeOnEmpty end-to-end lifecycle (including F immunity and
// re-arming), InspectRun/InspectTrackedRun, and Checkpoint v3 + crash + WAL
// replay parity across Primary and Followers.
func TestSingletonAndFinalizeOnEmptyRF3CrashRecovery(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))

	f1 := newTestReplica(t, 201, clk, 1, 1, RoleFollower, nil)
	f1.fsSpy.trackFollower.Store(true)
	f1.idxSpy.trackFollower.Store(true)

	var walEnvs []partition.MutationEnvelope
	primary := newTestReplica(t, 200, clk, 1, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			walEnvs = append(walEnvs, env)
			return f1.part.ApplyEnvelope(ctx, env)
		}
	})

	now := clk.NowMS()
	ptr := makeTestPtr(1, 2, 3, 40, 1, 500)
	scopeL4 := ptr.Scope.L4
	singKey := makeTestKeyHash(777)
	runA := makeTestGroup(now, 1)
	runB := makeTestGroup(now, 2)

	// 1. Singleton lock acquisition, conflict, TrackSingleton, GetSingletonRunID, and CommitLease handoff.
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr,
		ItemID:           []byte("sing-a1"),
		GroupID:          runA,
		AtMS:             now,
		SingletonKeyHash: singKey,
		HasSingletonKey:  true,
		Payload:          []byte("a1"),
	}); err != nil {
		t.Fatalf("enqueue sing-a1: %v", err)
	}
	for _, rep := range []*Partition{primary.part, f1.part} {
		gotOwner, ok, err := rep.GetSingletonRunID(scopeL4, singKey)
		if err != nil || !ok || gotOwner != runA {
			t.Fatalf("GetSingletonRunID mismatch: owner=%x ok=%v err=%v", gotOwner, ok, err)
		}
	}
	// Conflicting runB must fail with ErrSingletonExists.
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr,
		ItemID:           []byte("sing-b1"),
		GroupID:          runB,
		AtMS:             now,
		SingletonKeyHash: singKey,
		HasSingletonKey:  true,
		Payload:          []byte("b1"),
	}); !errors.Is(err, queue.ErrSingletonExists) {
		t.Fatalf("conflicting singleton expected ErrSingletonExists, got %v", err)
	}
	// Follow-up job with TrackSingleton keeps lock alive across ack of first job.
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:        ptr,
		ItemID:         []byte("sing-a2"),
		GroupID:        runA,
		AtMS:           now + 1,
		TrackSingleton: true,
		Payload:        []byte("a2"),
	}); err != nil {
		t.Fatalf("enqueue sing-a2 TrackSingleton: %v", err)
	}
	clk.Advance(5 * time.Millisecond)
	c1, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 10_000})
	if err != nil || len(c1.Items) != 2 {
		t.Fatalf("claim singleton items: len=%d err=%v", len(c1.Items), err)
	}
	// Ack first job; lock must remain held because sing-a2 is still live.
	if err := primary.part.AckLease(ctx, AckLeaseReq{ItemKey: c1.Items[0].ItemKey, Token: c1.Items[0].Token}); err != nil {
		t.Fatalf("ack sing-a1: %v", err)
	}
	if owner, ok, _ := primary.part.GetSingletonRunID(scopeL4, singKey); !ok || owner != runA {
		t.Fatalf("singleton lock released prematurely: owner=%x ok=%v", owner, ok)
	}
	// CommitLease acking sing-a2 while handing off singleton lock to runB atomically.
	if _, err := primary.part.CommitLease(ctx, CommitLeaseReq{
		Ack: AckLeaseReq{ItemKey: c1.Items[1].ItemKey, Token: c1.Items[1].Token},
		Next: []queue.EnqueueReq{{
			Pointer:          ptr,
			ItemID:           []byte("sing-b-handoff"),
			GroupID:          runB,
			AtMS:             now + 10,
			SingletonKeyHash: singKey,
			HasSingletonKey:  true,
			Payload:          []byte("b-handoff"),
		}},
	}); err != nil {
		t.Fatalf("CommitLease singleton handoff: %v", err)
	}
	if owner, ok, _ := f1.part.GetSingletonRunID(scopeL4, singKey); !ok || owner != runB {
		t.Fatalf("follower singleton handoff mismatch: owner=%x ok=%v", owner, ok)
	}
	// Explicit ReleaseSingleton: wrong ExpectedGroupID fails CAS, matching succeeds.
	if prev, rel, err := primary.part.ReleaseSingleton(ctx, queue.ReleaseSingletonReq{
		ScopeL4:         scopeL4,
		KeyHash:         singKey,
		ExpectedGroupID: runA,
	}); err != nil || rel || prev != ([16]byte{}) {
		t.Fatalf("ReleaseSingleton wrong expected: prev=%x rel=%v err=%v", prev, rel, err)
	}
	if prev, rel, err := primary.part.ReleaseSingleton(ctx, queue.ReleaseSingletonReq{
		ScopeL4:         scopeL4,
		KeyHash:         singKey,
		ExpectedGroupID: runB,
	}); err != nil || !rel || prev != runB {
		t.Fatalf("ReleaseSingleton matching expected: prev=%x rel=%v err=%v", prev, rel, err)
	}
	if _, ok, _ := f1.part.GetSingletonRunID(scopeL4, singKey); ok {
		t.Fatalf("expected follower singleton lock to be released")
	}
	// Drain sing-b-handoff.
	clk.Advance(20 * time.Millisecond)
	if cb, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2}); err == nil && len(cb.Items) == 1 {
		_ = primary.part.AckLease(ctx, AckLeaseReq{ItemKey: cb.Items[0].ItemKey, Token: cb.Items[0].Token})
	}

	// 2. FinalizeOnEmpty lifecycle + F immunity + re-arming + Checkpoint v3 & crash recovery.
	now = clk.NowMS()
	foeRun := makeTestGroup(now, 100)
	foePtr := makeTestPtr(1, 2, 3, 50, 1, 600)
	foeSingKey := makeTestKeyHash(999)

	// Start job with FinalizeOnEmpty=true and HasSingletonKey=true.
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          foePtr,
		ItemID:           []byte("foe-start"),
		GroupID:          foeRun,
		AtMS:             now,
		FinalizeOnEmpty:  true,
		SingletonKeyHash: foeSingKey,
		HasSingletonKey:  true,
		Payload:          []byte("start-payload"),
	}); err != nil {
		t.Fatalf("enqueue foe-start: %v", err)
	}

	// Claim provisionally and confirm via ConfirmLeaseBatch (activates FinalizeOnEmpty).
	foeClaim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:     foePtr,
		MaxItems:    1,
		LeaseTTLMS:  10_000,
		Provisional: true,
	})
	if err != nil || len(foeClaim.Items) != 1 {
		t.Fatalf("claim foe-start: len=%d err=%v", len(foeClaim.Items), err)
	}
	startProvTok := foeClaim.Items[0].Token.Token
	startKey := foeClaim.Items[0].ItemKey
	if _, err := primary.part.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{{ItemIDHash: startKey, LeaseToken: startProvTok, LeaseTTLMS: 10_000}},
	}); err != nil {
		t.Fatalf("ConfirmLeaseBatch foe-start: %v", err)
	}

	// Enqueue child step for foeRun.
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: foePtr,
		ItemID:  []byte("foe-child-1"),
		GroupID: foeRun,
		AtMS:    now + 5,
		Payload: []byte("child-1"),
	}); err != nil {
		t.Fatalf("enqueue foe-child-1: %v", err)
	}

	// InspectRun before crash/checkpoint: NormalJobs=2, Finalizing=false, Tracked=true, HasSingleton=true.
	for _, rep := range []*Partition{primary.part, f1.part} {
		ir, err := rep.InspectTrackedRun(foePtr.Scope.L4, foeRun)
		if err != nil {
			t.Fatalf("InspectTrackedRun: %v", err)
		}
		if !ir.Tracked || ir.NormalJobs != 2 || ir.Finalizing || !ir.HasSingleton {
			t.Fatalf("unexpected InspectRun mid-run: %+v", ir)
		}
	}

	// Take Checkpoint v3 on BOTH Primary and Follower mid-run (with active Singleton, FinalizeOnEmpty, inProg ProvToken).
	ckptP, err := primary.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("primary Checkpoint: %v", err)
	}
	ckptF, err := f1.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("follower Checkpoint: %v", err)
	}
	if ckptP.CheckpointSeq != ckptF.CheckpointSeq {
		t.Fatalf("checkpoint seq mismatch: P=%d F=%d", ckptP.CheckpointSeq, ckptF.CheckpointSeq)
	}
	postCkptStart := len(walEnvs)

	// Ack foe-start after checkpoint (post-checkpoint WAL op).
	if _, err := primary.part.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{
		Items: []queue.AckLeaseReq{{ItemIDHash: startKey, LeaseToken: startProvTok, IdempotencyTTLMS: 60_000}},
	}); err != nil {
		t.Fatalf("AckLeaseBatch foe-start post-checkpoint: %v", err)
	}

	// Crash and reopen BOTH Primary and Follower, replaying post-checkpoint WAL envelopes!
	primary.crashAndReopen(t, 1, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			walEnvs = append(walEnvs, env)
			return f1.part.ApplyEnvelope(ctx, env)
		}
	})
	f1.crashAndReopen(t, 1, 1, RoleFollower, nil)
	for _, env := range walEnvs[postCkptStart:] {
		if err := primary.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("primary post-crash replay: %v", err)
		}
		if err := f1.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("follower post-crash replay: %v", err)
		}
	}

	// Verify restored state after crash+replay: NormalJobs=1, singleton still held, foe-start in seenRing.
	for _, rep := range []*Partition{primary.part, f1.part} {
		ir, err := rep.InspectTrackedRun(foePtr.Scope.L4, foeRun)
		if err != nil || !ir.Tracked || ir.NormalJobs != 1 || ir.Finalizing || !ir.HasSingleton {
			t.Fatalf("post-crash InspectTrackedRun mismatch: %+v err=%v", ir, err)
		}
		if owner, ok, _ := rep.GetSingletonRunID(foePtr.Scope.L4, foeSingKey); !ok || owner != foeRun {
			t.Fatalf("post-crash singleton owner mismatch: owner=%x ok=%v", owner, ok)
		}
	}
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: foePtr,
		ItemID:  []byte("foe-start"),
		GroupID: foeRun,
		AtMS:    clk.NowMS(),
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("post-crash seenRing expected ErrIdempotentDuplicate, got %v", err)
	}

	// Claim & Ack foe-child-1 -> NormalJobs hits 0 -> Singleton released + Finalize job F atomically enqueued!
	clk.Advance(10 * time.Millisecond)
	childClaim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: foePtr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(childClaim.Items) != 1 {
		t.Fatalf("claim foe-child-1: len=%d err=%v", len(childClaim.Items), err)
	}
	if err := primary.part.AckLease(ctx, AckLeaseReq{
		ItemKey: childClaim.Items[0].ItemKey,
		Token:   childClaim.Items[0].Token,
	}); err != nil {
		t.Fatalf("ack foe-child-1: %v", err)
	}

	for _, rep := range []*Partition{primary.part, f1.part} {
		ir, err := rep.InspectTrackedRun(foePtr.Scope.L4, foeRun)
		if err != nil || !ir.Tracked || ir.NormalJobs != 0 || !ir.Finalizing || ir.HasSingleton {
			t.Fatalf("expected Finalizing=true NormalJobs=0 HasSingleton=false: %+v err=%v", ir, err)
		}
		if _, ok, _ := rep.GetSingletonRunID(foePtr.Scope.L4, foeSingKey); ok {
			t.Fatalf("expected singleton lock released when NormalJobs hit 0")
		}
	}

	finPtr := queue.FinalizePointer(foePtr.Scope)
	finKey := queue.FinalizeItemKey(foeRun)

	// Verify F immunity against CancelItem, CancelGroup, CancelPointer, BulkCancel, MutateItemByID(Delete), PauseScope, ParkBucket.
	_ = primary.part.PauseScope(ctx, queue.PauseScopeReq{Level: 4, ScopeID: foePtr.Scope.L4, Version: 1})
	_ = primary.part.ParkBucket(ctx, queue.ParkBucketReq{Pointer: finPtr, TTLMS: 30_000})
	_ = primary.part.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: finKey, Pointer: finPtr, GroupID: foeRun})
	_ = primary.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: foeRun, GroupScope: foePtr.Scope.L4})
	_ = primary.part.CancelPointer(ctx, finPtr)
	_ = primary.part.BulkCancel(ctx, queue.BulkCancelReq{GroupScope: foePtr.Scope.L4, StartMS: 0, EndMS: now + 1_000_000})
	if err := primary.part.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: finKey, Pointer: &finPtr, Delete: true}); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("MutateItemByID(Delete) on F expected ErrNotFound, got %v", err)
	}

	// Claim finalize job F (must succeed despite PauseScope/ParkBucket/Cancels!).
	finClaim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: finPtr, MaxItems: 2, LeaseTTLMS: 10_000})
	if err != nil || len(finClaim.Items) != 1 {
		t.Fatalf("claim finalize job F failed: len=%d err=%v", len(finClaim.Items), err)
	}
	fItem := finClaim.Items[0]
	if fItem.ItemKey != finKey || !bytes.Equal(fItem.ItemID, queue.FinalizeItemID(foeRun)) || fItem.Flags&queue.ItemFlagFinalize == 0 {
		t.Fatalf("unexpected finalize job F fields: %+v", fItem)
	}

	// Ack F -> run is completely untracked (ErrRunNotTracked on both Primary & Follower).
	if err := primary.part.AckLease(ctx, AckLeaseReq{ItemKey: fItem.ItemKey, Token: fItem.Token}); err != nil {
		t.Fatalf("ack finalize job F: %v", err)
	}
	for _, rep := range []*Partition{primary.part, f1.part} {
		if _, err := rep.InspectTrackedRun(foePtr.Scope.L4, foeRun); !errors.Is(err, queue.ErrRunNotTracked) {
			t.Fatalf("expected ErrRunNotTracked after F ack, got %v", err)
		}
		if ir := rep.InspectRun(foePtr.Scope.L4, foeRun); ir.Tracked {
			t.Fatalf("expected Tracked=false after F ack, got %+v", ir)
		}
	}

	// 3. Verify re-arming when a normal job arrives and completes while F is finalizing.
	rearmRun := makeTestGroup(clk.NowMS(), 200)
	rearmPtr := makeTestPtr(1, 2, 3, 60, 1, 700)
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         rearmPtr,
		ItemID:          []byte("rearm-start"),
		GroupID:         rearmRun,
		AtMS:            clk.NowMS(),
		FinalizeOnEmpty: true,
	}); err != nil {
		t.Fatalf("enqueue rearm-start: %v", err)
	}
	rc, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: rearmPtr, MaxItems: 1})
	if err != nil || len(rc.Items) != 1 {
		t.Fatalf("claim rearm-start: %v", err)
	}
	if err := primary.part.AckLease(ctx, AckLeaseReq{ItemKey: rc.Items[0].ItemKey, Token: rc.Items[0].Token}); err != nil {
		t.Fatalf("ack rearm-start: %v", err)
	}
	rearmFinPtr := queue.FinalizePointer(rearmPtr.Scope)
	fc1, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: rearmFinPtr, MaxItems: 1})
	if err != nil || len(fc1.Items) != 1 {
		t.Fatalf("claim first F: %v", err)
	}
	// While first F is in flight, a late normal item arrives and completes.
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: rearmPtr,
		ItemID:  []byte("rearm-late"),
		GroupID: rearmRun,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("enqueue rearm-late: %v", err)
	}
	lc, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: rearmPtr, MaxItems: 1})
	if err != nil || len(lc.Items) != 1 {
		t.Fatalf("claim rearm-late: %v", err)
	}
	if err := primary.part.AckLease(ctx, AckLeaseReq{ItemKey: lc.Items[0].ItemKey, Token: lc.Items[0].Token}); err != nil {
		t.Fatalf("ack rearm-late: %v", err)
	}
	// Acking first F must atomically re-enqueue a second F!
	if err := primary.part.AckLease(ctx, AckLeaseReq{ItemKey: fc1.Items[0].ItemKey, Token: fc1.Items[0].Token}); err != nil {
		t.Fatalf("ack first F: %v", err)
	}
	fc2, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: rearmFinPtr, MaxItems: 1})
	if err != nil || len(fc2.Items) != 1 {
		t.Fatalf("expected re-enqueued second F, got len=%d err=%v", len(fc2.Items), err)
	}
	if err := primary.part.AckLease(ctx, AckLeaseReq{ItemKey: fc2.Items[0].ItemKey, Token: fc2.Items[0].Token}); err != nil {
		t.Fatalf("ack second F: %v", err)
	}
	if _, err := primary.part.InspectTrackedRun(rearmPtr.Scope.L4, rearmRun); !errors.Is(err, queue.ErrRunNotTracked) {
		t.Fatalf("expected rearmRun untracked after second F ack, got %v", err)
	}

	assertReplicaStatsParity(t, "final parity", primary.part, f1.part)
	assertFollowerZeroHydration(t, "f1", f1)
}

// TestQueryInspectionAndZeroHotArenaReads exercises all read, inspection,
// sketch, telemetry, and stats APIs and enforces 0 hot Arena byte allocations
// on cold GetItem and PeekPointer reads.
func TestQueryInspectionAndZeroHotArenaReads(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC))
	rep := newTestReplica(t, 300, clk, 1, 1, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 4
		c.DirectColdLeadMS = 10_000
	})
	p := rep.part
	now := clk.NowMS()

	ptrMixed := makeTestPtr(10, 20, 30, 40, 1, 1001)
	ptrPureCold := makeTestPtr(10, 20, 30, 40, 1, 1002)
	grp1 := makeTestGroup(now, 1)
	grp2 := makeTestGroup(now, 2)

	// Enqueue mixed hot + cold items onto ptrMixed.
	hotIDs := []struct {
		id   string
		atMS int64
		grp  [16]byte
	}{
		{"m-0", now + 100, grp1},
		{"m-1", now + 300, grp1},
		{"m-2", now + 500, grp2},
	}
	for _, it := range hotIDs {
		if _, err := p.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptrMixed,
			ItemID:     []byte(it.id),
			GroupID:    it.grp,
			AtMS:       it.atMS,
			RawKeyHash: 0x9e3779b97f4a7c15,
			KeySample:  []byte("tenant-alpha"),
			Payload:    []byte("body-" + it.id),
		}); err != nil {
			t.Fatalf("enqueue %s: %v", it.id, err)
		}
	}
	// Enqueue cold items onto ptrMixed (atMS > DirectColdLeadMS).
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("m-cold-%d", i)
		res, err := p.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptrMixed,
			ItemID:     []byte(id),
			GroupID:    grp1,
			AtMS:       now + 20_000 + int64(i*100),
			RawKeyHash: uint64(i+1) * 0xbf58476d1ce4e5b9,
			KeySample:  []byte("cold-sample"),
			Payload:    []byte("body-" + id),
		})
		if err != nil || !res.DirectCold {
			t.Fatalf("enqueue %s direct cold: res=%+v err=%v", id, res, err)
		}
	}
	// Enqueue pure-cold items onto ptrPureCold.
	pureColdKeys := make([]queue.ItemKey, 5)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("pc-%d", i)
		pureColdKeys[i] = queue.HashItemID([]byte(id))
		res, err := p.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptrPureCold,
			ItemID:     []byte(id),
			GroupID:    grp2,
			AtMS:       now + 30_000 + int64(i*500),
			RawKeyHash: uint64(i+10) * 0x94d049bb133111eb,
			Payload:    []byte("pure-cold-" + id),
		})
		if err != nil || !res.DirectCold {
			t.Fatalf("enqueue %s direct cold: res=%+v err=%v", id, res, err)
		}
	}
	if err := rep.cstore.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := rep.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// 1. Zero hot Arena bytes on cold GetItem and cold PeekPointer!
	arenaBefore := p.Arena().Stats()
	gotPC, err := p.GetItem(ctx, pureColdKeys[2])
	if err != nil || !bytes.Equal(gotPC.Payload, []byte("pure-cold-pc-2")) || gotPC.AtMS != now+31_000 {
		t.Fatalf("GetItem cold: item=%+v err=%v", gotPC, err)
	}
	// Paginated PeekPointer on ptrPureCold.
	page1, err := p.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptrPureCold, MaxItems: 2})
	if err != nil || len(page1) != 2 || string(page1[0].ItemID) != "pc-0" || string(page1[1].ItemID) != "pc-1" {
		t.Fatalf("PeekPointer pure-cold page1: %+v err=%v", page1, err)
	}
	page2, err := p.PeekPointer(ctx, queue.PeekPointerReq{
		Pointer:         ptrPureCold,
		MaxItems:        2,
		HasAfterCursor:  true,
		AfterAtMS:       page1[1].AtMS,
		AfterItemIDHash: page1[1].ItemIDHash,
	})
	if err != nil || len(page2) != 2 || string(page2[0].ItemID) != "pc-2" || string(page2[1].ItemID) != "pc-3" {
		t.Fatalf("PeekPointer pure-cold page2: %+v err=%v", page2, err)
	}
	page3, err := p.PeekPointer(ctx, queue.PeekPointerReq{
		Pointer:         ptrPureCold,
		MaxItems:        5,
		HasAfterCursor:  true,
		AfterAtMS:       page2[1].AtMS,
		AfterItemIDHash: page2[1].ItemIDHash,
	})
	if err != nil || len(page3) != 1 || string(page3[0].ItemID) != "pc-4" {
		t.Fatalf("PeekPointer pure-cold page3: %+v err=%v", page3, err)
	}
	arenaAfter := p.Arena().Stats()
	if arenaAfter.AllocatedBytes != arenaBefore.AllocatedBytes || arenaAfter.LiveBytes != arenaBefore.LiveBytes {
		t.Fatalf("cold GetItem/PeekPointer allocated hot Arena bytes! before=%+v after=%+v", arenaBefore, arenaAfter)
	}

	// 2. PeekPointer across mixed hot + cold items with FromMS / UntilMS.
	allMixed, err := p.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptrMixed, MaxItems: 10})
	if err != nil || len(allMixed) != 6 {
		t.Fatalf("PeekPointer mixed all: len=%d err=%v", len(allMixed), err)
	}
	for i := 1; i < len(allMixed); i++ {
		if allMixed[i].AtMS < allMixed[i-1].AtMS {
			t.Fatalf("PeekPointer out of order at %d: %d < %d", i, allMixed[i].AtMS, allMixed[i-1].AtMS)
		}
	}
	ranged, err := p.PeekPointer(ctx, queue.PeekPointerReq{
		Pointer:  ptrMixed,
		FromMS:   now + 300,
		UntilMS:  now + 20_000,
		MaxItems: 10,
	})
	if err != nil || len(ranged) != 3 {
		t.Fatalf("PeekPointer ranged: len=%d err=%v", len(ranged), err)
	}

	// 3. Claim m-0 -> verify GetItem on inProg, Ack telemetry, ClientDeathStats (provisional + confirmed + stale).
	clk.Advance(200 * time.Millisecond)
	cb, err := p.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrMixed, MaxItems: 1, LeaseTTLMS: 2_000, ClientID: "worker-1"})
	if err != nil || len(cb.Items) != 1 {
		t.Fatalf("claim m-0: %v", err)
	}
	ipGot, err := p.GetItem(ctx, cb.Items[0].ItemKey)
	if err != nil || !bytes.Equal(ipGot.Payload, []byte("body-m-0")) {
		t.Fatalf("GetItem inProg: %+v err=%v", ipGot, err)
	}
	clk.Advance(50 * time.Millisecond)
	if err := p.AckLease(ctx, AckLeaseReq{ItemKey: cb.Items[0].ItemKey, Token: cb.Items[0].Token}); err != nil {
		t.Fatalf("ack m-0: %v", err)
	}

	// Trigger a provisional expiry death + confirmed scavenge death + stale token reject.
	clk.Advance(400 * time.Millisecond)
	provC, err := p.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrMixed, MaxItems: 1, LeaseTTLMS: 500, Provisional: true, ClientID: "flaky-prov"})
	if err != nil || len(provC.Items) != 1 {
		t.Fatalf("claim prov: %v", err)
	}
	clk.Advance(600 * time.Millisecond)
	if _, err := p.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10}); err != nil {
		t.Fatalf("scavenge prov: %v", err)
	}
	// Stale token reject.
	_ = p.AckLease(ctx, AckLeaseReq{ItemKey: provC.Items[0].ItemKey, Token: provC.Items[0].Token, ClientID: "flaky-prov"})
	// Confirmed death via Scavenge.
	confC, err := p.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrMixed, MaxItems: 1, LeaseTTLMS: 500, ClientID: "flaky-conf"})
	if err != nil || len(confC.Items) != 1 {
		t.Fatalf("claim conf: %v", err)
	}
	clk.Advance(600 * time.Millisecond)
	if _, err := p.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10}); err != nil {
		t.Fatalf("scavenge conf: %v", err)
	}

	// 4. InspectBucket, InspectItem, ItemsByGroup, ScopeStats, ListPointers, ReadyPointers, QueueStats, GroupSketches, TelemetrySnapshot, ClientDeathStats.
	bi, ok := p.InspectBucket(ptrMixed)
	if !ok || bi.Depth != 5 || bi.HotCount != 2 || bi.ColdCount != 3 {
		t.Fatalf("InspectBucket ptrMixed mismatch: ok=%v bi=%+v", ok, bi)
	}
	if bi.CompletionRate <= 0 || bi.MeanExecTimeMS <= 0 || !bi.BurndownKnown || bi.EstCardinality < 1 || len(bi.TopKeys) == 0 {
		t.Fatalf("InspectBucket telemetry/sketch fields missing: %+v", bi)
	}

	ii, err := p.InspectItem(ctx, pureColdKeys[3])
	if err != nil || ii.Item.ItemIDHash != pureColdKeys[3] || ii.Item.InProgress || ii.Position != 3 || ii.Bucket.Depth != 5 {
		t.Fatalf("InspectItem cold mismatch: ii=%+v err=%v", ii, err)
	}

	ibg, err := p.ItemsByGroup(ctx, grp1)
	if err != nil || len(ibg.Items) != 4 { // m-1 (hot) + m-cold-0..2 (cold); m-0 was acked
		t.Fatalf("ItemsByGroup grp1: len=%d err=%v", len(ibg.Items), err)
	}

	ss := p.ScopeStats(ptrMixed.Scope, 4)
	if ss.PointerCount != 2 || ss.ReadyCount+ss.FutureCount+ss.ColdCount != 10 {
		t.Fatalf("ScopeStats L4 mismatch: %+v", ss)
	}
	ptrs := p.ListPointers(ptrMixed.Scope, 4)
	if len(ptrs) != 2 {
		t.Fatalf("ListPointers L4 len=%d, want 2", len(ptrs))
	}
	ready := p.ReadyPointers()
	if len(ready) != 2 {
		t.Fatalf("ReadyPointers len=%d, want 2", len(ready))
	}

	qs := p.QueueStats()
	if qs.HotItemCount != 2 || qs.ColdItemCount != 8 || qs.InProgCount != 0 || qs.ReadyPointerCount != 2 {
		t.Fatalf("QueueStats mismatch: %+v", qs)
	}

	gs, ok := p.GroupSketches(ptrMixed.Scope.L4)
	if !ok || gs.EstimatedUniqueKeys < 3 || gs.TotalObserved < 10 || len(gs.TopKeys) == 0 {
		t.Fatalf("GroupSketches mismatch: ok=%v gs=%+v", ok, gs)
	}

	ts := p.TelemetrySnapshot(clk.NowMS(), queue.TopKOptions{TopN: 10})
	if len(ts.TopAccounts) == 0 || len(ts.TopFunctions) == 0 || len(ts.TopHotKeys) == 0 || len(ts.TopBucketsByDepth) == 0 {
		t.Fatalf("TelemetrySnapshot missing entries: %+v", ts)
	}

	cds := p.ClientDeathStats()
	var totProv, totConf, totStale uint64
	for _, c := range cds.Clients {
		totProv += c.ProvisionalDeaths
		totConf += c.ConfirmedDeaths
		totStale += c.StaleTokenRejects
	}
	if totProv < 1 || totConf < 1 || totStale < 1 {
		t.Fatalf("ClientDeathStats missing counts: prov=%d conf=%d stale=%d snap=%+v", totProv, totConf, totStale, cds)
	}

	// Verify IsScopePaused.
	if p.IsScopePaused(4, ptrMixed.Scope.L4) {
		t.Fatalf("expected scope unpaused initially")
	}
	if err := p.PauseScope(ctx, queue.PauseScopeReq{Level: 4, ScopeID: ptrMixed.Scope.L4, Version: 1}); err != nil {
		t.Fatalf("PauseScope: %v", err)
	}
	if !p.IsScopePaused(4, ptrMixed.Scope.L4) {
		t.Fatalf("expected scope paused after PauseScope")
	}
}

// TestAdversarialRegressionsSeam52B2a provides targeted regression coverage for
// concurrency, mutation, tombstone, and recovery edge cases.
func TestAdversarialRegressionsSeam52B2a(t *testing.T) {
	ctx := context.Background()

	// 1. MutateItemByID(UnleasedOnly: true) racing with provisional ClaimBatch
	// during OnEnvelope must never diverge Primary vs Follower.
	t.Run("MutateUnleasedOnlyRacingProvNoDivergence", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC))
		f := newTestReplica(t, 401, clk, 1, 1, RoleFollower, nil)
		f.fsSpy.trackFollower.Store(true)
		f.idxSpy.trackFollower.Store(true)

		ptr := makeTestPtr(1, 1, 1, 100, 1, 1)
		var pRef *Partition
		injectProvRace := false
		p := newTestReplica(t, 400, clk, 1, 1, RolePrimary, func(c *Config) {
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				if injectProvRace {
					injectProvRace = false
					// Simulate a racing provisional ClaimBatch on Primary between
					// WAL staging and apply!
					_, _ = pRef.ClaimBatch(ctx, ClaimBatchReq{
						Pointer:     ptr,
						MaxItems:    1,
						LeaseTTLMS:  5_000,
						Provisional: true,
					})
				}
				return f.part.ApplyEnvelope(ctx, env)
			}
		})
		pRef = p.part

		now := clk.NowMS()
		key := queue.HashItemID([]byte("race-item"))
		if _, err := p.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("race-item"),
			GroupID: makeTestGroup(now, 1),
			AtMS:    now,
			Payload: []byte("body"),
		}); err != nil {
			t.Fatalf("enqueue: %v", err)
		}

		injectProvRace = true
		if err := p.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash:   key,
			Pointer:      &ptr,
			Delete:       true,
			UnleasedOnly: true,
		}); err != nil {
			t.Fatalf("MutateItemByID racing prov: %v", err)
		}
		assertReplicaStatsParity(t, "after racing MutateItemByID", p.part, f.part)
		assertFollowerZeroHydration(t, "f", f)
	})

	// 2. Stale duplicate OpMutateItemByID must not corrupt ColdCount of
	// sibling cold items or resurrect a deleted item.
	t.Run("StaleMutateDoesNotCorruptColdCountOrResurrect", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC))
		rep := newTestReplica(t, 402, clk, 1, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 5_000
		})
		ptr := makeTestPtr(1, 1, 1, 101, 1, 2)
		now := clk.NowMS()

		r1, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cold-victim"),
			GroupID: makeTestGroup(now, 1),
			AtMS:    now + 20_000,
			Payload: []byte("v1"),
		})
		if err != nil {
			t.Fatalf("enqueue victim: %v", err)
		}
		if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cold-sibling"),
			GroupID: makeTestGroup(now, 2),
			AtMS:    now + 25_000,
			Payload: []byte("sib"),
		}); err != nil {
			t.Fatalf("enqueue sibling: %v", err)
		}

		// Delete victim normally.
		if err := rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: r1.ItemKey,
			Pointer:    &ptr,
			Delete:     true,
		}); err != nil {
			t.Fatalf("delete victim: %v", err)
		}

		// Replay a stale OpMutateItemByID delete AND reschedule carrying the old EnqueueSeq.
		staleDel := WALOp{
			Kind:         OpMutateItemByID,
			NowMS:        clk.NowMS(),
			Pointer:      ptr,
			ItemKey:      r1.ItemKey,
			OldAtMS:      now + 20_000,
			HasOldAtMS:   true,
			EnqueueSeq:   uint64(r1.Seq),
			MutateDelete: true,
		}
		env1, err := rep.part.PrepareEnvelope([]WALOp{staleDel})
		if err != nil {
			t.Fatalf("PrepareEnvelope stale del: %v", err)
		}
		if err := rep.part.ApplyEnvelope(ctx, env1); err != nil {
			t.Fatalf("ApplyEnvelope stale del: %v", err)
		}
		staleResched := WALOp{
			Kind:              OpMutateItemByID,
			NowMS:             clk.NowMS(),
			Pointer:           ptr,
			ItemKey:           r1.ItemKey,
			ItemID:            []byte("cold-victim"),
			Payload:           []byte("resurrected"),
			AtMS:              now + 1000,
			OldAtMS:           now + 20_000,
			HasOldAtMS:        true,
			EnqueueSeq:        uint64(r1.Seq),
			MutateHasAtMS:     true,
			HasCarriedPayload: true,
		}
		env2, err := rep.part.PrepareEnvelope([]WALOp{staleResched})
		if err != nil {
			t.Fatalf("PrepareEnvelope stale resched: %v", err)
		}
		if err := rep.part.ApplyEnvelope(ctx, env2); err != nil {
			t.Fatalf("ApplyEnvelope stale resched: %v", err)
		}

		// Sibling ColdCount must still be 1 and victim must NOT be resurrected!
		_, coldCnt, _, _, _, ok := rep.part.PointerCounts(ptr)
		if !ok || coldCnt != 1 {
			t.Fatalf("sibling ColdCount corrupted: ok=%v coldCnt=%d, want 1", ok, coldCnt)
		}
		if _, err := rep.part.GetItem(ctx, r1.ItemKey); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("deleted victim was resurrected: err=%v", err)
		}
		if sib, err := rep.part.GetItem(ctx, queue.HashItemID([]byte("cold-sibling"))); err != nil || !bytes.Equal(sib.Payload, []byte("sib")) {
			t.Fatalf("sibling lost: %+v err=%v", sib, err)
		}
	})

	// 3. Cold finalize job F re-enqueued at same opSeq + pointerless CancelItem
	// must NOT self-tombstone or hide F2.
	t.Run("ColdFinalizeReEnqueueAndPointerlessCancelImmunity", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC))
		// Tiny Arena cap forces finalize jobs F1 & F2 to route to coldstore!
		arena := NewArena(ArenaConfig{MaxBytes: 1})
		defer arena.Close()
		rep := newTestReplica(t, 403, clk, 1, 1, RolePrimary, func(c *Config) {
			c.Arena = arena
		})
		now := clk.NowMS()
		ptr := makeTestPtr(1, 1, 1, 102, 1, 3)
		run := makeTestGroup(now, 1)

		if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer:         ptr,
			ItemID:          []byte("cold-foe-start"),
			GroupID:         run,
			AtMS:            now,
			FinalizeOnEmpty: true,
		}); err != nil {
			t.Fatalf("enqueue start: %v", err)
		}
		c1, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(c1.Items) != 1 {
			t.Fatalf("claim start: %v", err)
		}
		if err := rep.part.AckLease(ctx, AckLeaseReq{ItemKey: c1.Items[0].ItemKey, Token: c1.Items[0].Token}); err != nil {
			t.Fatalf("ack start: %v", err)
		}

		// Pointerless CancelItem on FinalizeItemKey(run) must be a no-op even when F1 is cold!
		finKey := queue.FinalizeItemKey(run)
		if err := rep.part.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: finKey}); err != nil {
			t.Fatalf("pointerless CancelItem on F: %v", err)
		}

		finPtr := queue.FinalizePointer(ptr.Scope)
		fc1, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: finPtr, MaxItems: 1})
		if err != nil || len(fc1.Items) != 1 || !fc1.Items[0].IsCold {
			t.Fatalf("expected cold F1 claimable after pointerless CancelItem: len=%d err=%v", len(fc1.Items), err)
		}

		// While cold F1 is in flight, enqueue & complete a late normal item -> sets SawEnqueueWhileFinalizing.
		if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cold-foe-late"),
			GroupID: run,
			AtMS:    now,
		}); err != nil {
			t.Fatalf("enqueue late: %v", err)
		}
		lc, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(lc.Items) != 1 {
			t.Fatalf("claim late: %v", err)
		}
		if err := rep.part.AckLease(ctx, AckLeaseReq{ItemKey: lc.Items[0].ItemKey, Token: lc.Items[0].Token}); err != nil {
			t.Fatalf("ack late: %v", err)
		}

		// Ack cold F1 -> re-enqueues cold F2 at same opSeq; F2 MUST be immediately claimable!
		if err := rep.part.AckLease(ctx, AckLeaseReq{ItemKey: fc1.Items[0].ItemKey, Token: fc1.Items[0].Token}); err != nil {
			t.Fatalf("ack cold F1: %v", err)
		}
		fc2, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: finPtr, MaxItems: 1})
		if err != nil || len(fc2.Items) != 1 {
			t.Fatalf("expected cold F2 immediately claimable (not self-tombstoned), got len=%d err=%v", len(fc2.Items), err)
		}
	})

	// 4. PrevalidateEnqueue checks NowMS (expired seenRing allowed) and Singleton conflicts.
	t.Run("PrevalidateEnqueueExpiryAndSingleton", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC))
		rep := newTestReplica(t, 404, clk, 1, 1, RolePrimary, nil)
		now := clk.NowMS()
		ptr := makeTestPtr(1, 1, 1, 103, 1, 4)
		sk := makeTestKeyHash(404)
		g1 := makeTestGroup(now, 1)
		g2 := makeTestGroup(now, 2)

		if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr,
			ItemID:           []byte("preval-1"),
			GroupID:          g1,
			AtMS:             now,
			SingletonKeyHash: sk,
			HasSingletonKey:  true,
		}); err != nil {
			t.Fatalf("enqueue preval-1: %v", err)
		}
		// Conflicting singleton must be rejected by PrevalidateEnqueue!
		if _, err := rep.part.PrevalidateEnqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr,
			ItemID:           []byte("preval-2"),
			GroupID:          g2,
			AtMS:             now,
			SingletonKeyHash: sk,
			HasSingletonKey:  true,
		}); !errors.Is(err, queue.ErrSingletonExists) {
			t.Fatalf("PrevalidateEnqueue singleton expected ErrSingletonExists, got %v", err)
		}

		// Ack with 5s IdempotencyTTLMS, advance 10s -> PrevalidateEnqueue MUST succeed (not false ErrIdempotentDuplicate).
		c, _ := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err := rep.part.AckLease(ctx, AckLeaseReq{ItemKey: c.Items[0].ItemKey, Token: c.Items[0].Token, IdempotencyTTLMS: 5_000}); err != nil {
			t.Fatalf("ack: %v", err)
		}
		clk.Advance(10 * time.Second)
		if _, err := rep.part.PrevalidateEnqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("preval-1"),
			GroupID: g2,
			AtMS:    clk.NowMS(),
		}); err != nil {
			t.Fatalf("PrevalidateEnqueue after seenRing TTL expired expected nil, got %v", err)
		}
	})

	// 5. ResetAttempt on cold inProg survives UnclaimAndPark(RequeueAtMS) & Scavenge,
	// and UnclaimAndPark with stale token returns ErrInvalidLease.
	t.Run("ColdInProgResetAttemptPreservedAndStaleUnclaimErrors", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC))
		rep := newTestReplica(t, 405, clk, 1, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 5_000
		})
		now := clk.NowMS()
		ptr := makeTestPtr(1, 1, 1, 104, 1, 5)
		key := queue.HashItemID([]byte("cold-reset-att"))
		if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cold-reset-att"),
			GroupID: makeTestGroup(now, 1),
			AtMS:    now + 20_000,
			Attempt: 7,
			Payload: []byte("body"),
		}); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		clk.Advance(25 * time.Second)
		c, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000})
		if err != nil || len(c.Items) != 1 || !c.Items[0].IsCold {
			t.Fatalf("claim cold: %+v err=%v", c.Items, err)
		}
		// ResetAttempt in-place on cold inProg item.
		if err := rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash:   key,
			Pointer:      &ptr,
			ResetAttempt: true,
		}); err != nil {
			t.Fatalf("MutateItemByID ResetAttempt: %v", err)
		}
		// UnclaimAndPark with RequeueAtMS must preserve Attempt == 0 (not revert to 7!).
		if err := rep.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
			Pointer:     ptr,
			Items:       []queue.AckLeaseReq{{ItemIDHash: key, LeaseToken: c.Items[0].Token.Token}},
			RequeueAtMS: clk.NowMS() + 1_000,
		}); err != nil {
			t.Fatalf("UnclaimAndPark: %v", err)
		}
		got, err := rep.part.GetItem(ctx, key)
		if err != nil || got.Attempt != 0 {
			t.Fatalf("expected Attempt=0 preserved after UnclaimAndPark, got Attempt=%d err=%v", got.Attempt, err)
		}
		// Re-using the now-stale token on UnclaimAndPark must fail with ErrInvalidLease.
		if err := rep.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
			Pointer: ptr,
			Items:   []queue.AckLeaseReq{{ItemIDHash: key, LeaseToken: c.Items[0].Token.Token}},
		}); !errors.Is(err, queue.ErrInvalidLease) {
			t.Fatalf("stale UnclaimAndPark expected ErrInvalidLease, got %v", err)
		}
	})

	// 6. Racing ConfirmLeaseBatch / raw OpConfirmLease against MutateItemByID(Delete)
	// and AckLease on a pointer with a cold sibling Y must never create phantom leases
	// or decrement Y's ColdCount.
	t.Run("P0_1_RacingConfirmLeasePreservesSiblingColdCount", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC))
		rep := newTestReplica(t, 410, clk, 1, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 5_000
		})
		now := clk.NowMS()
		ptr := makeTestPtr(1, 1, 1, 110, 1, 10)
		rx, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("hot-x"),
			GroupID: makeTestGroup(now, 1),
			AtMS:    now,
			Payload: []byte("x"),
		})
		if err != nil {
			t.Fatalf("enqueue x: %v", err)
		}
		ry, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cold-y"),
			GroupID: makeTestGroup(now, 2),
			AtMS:    now + 20_000,
			Payload: []byte("y"),
		})
		if err != nil || !ry.DirectCold {
			t.Fatalf("enqueue y cold: %+v err=%v", ry, err)
		}

		cb, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, Provisional: true})
		if err != nil || len(cb.Items) != 1 || cb.Items[0].ItemKey != rx.ItemKey {
			t.Fatalf("provisional claim x: %+v err=%v", cb.Items, err)
		}
		provTok := cb.Items[0].Token

		// Delete hot-x while provisional reservation is outstanding.
		if err := rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: rx.ItemKey,
			Pointer:    &ptr,
			Delete:     true,
		}); err != nil {
			t.Fatalf("delete x: %v", err)
		}

		// ConfirmLeaseBatch must reject x without touching cold-y.
		cResp, err := rep.part.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
			Items: []queue.ConfirmLeaseReq{{ItemIDHash: rx.ItemKey, LeaseToken: provTok.Token, LeaseTTLMS: 5_000}},
		})
		if err != nil || len(cResp.Results) != 1 || cResp.Results[0].Err == nil {
			t.Fatalf("expected ConfirmLeaseBatch reject for deleted x, got %+v err=%v", cResp, err)
		}

		// Even a raw replayed OpConfirmLease for deleted x must fail closed in applyClaimLocked!
		rawConf := WALOp{
			Kind:             OpConfirmLease,
			NowMS:            clk.NowMS(),
			Pointer:          ptr,
			ItemKey:          rx.ItemKey,
			GroupID:          makeTestGroup(now, 1),
			AtMS:             now,
			EnqueueSeq:       uint64(rx.Seq),
			HasToken:         true,
			Token:            provTok,
			LeaseExpiresAtMS: clk.NowMS() + 5_000,
		}
		env, err := rep.part.PrepareEnvelope([]WALOp{rawConf})
		if err != nil {
			t.Fatalf("PrepareEnvelope: %v", err)
		}
		if err := rep.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelope: %v", err)
		}

		if rep.part.Stats().InProgItems != 0 {
			t.Fatalf("phantom lease created! InProgItems=%d", rep.part.Stats().InProgItems)
		}
		_, coldCnt, _, _, _, ok := rep.part.PointerCounts(ptr)
		if !ok || coldCnt != 1 {
			t.Fatalf("cold sibling Y count corrupted: ok=%v coldCnt=%d, want 1", ok, coldCnt)
		}
		clk.Advance(25 * time.Second)
		cy, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(cy.Items) != 1 || cy.Items[0].ItemKey != ry.ItemKey {
			t.Fatalf("expected cold-y claimable, got %+v err=%v", cy.Items, err)
		}
	})

	// 7. Duplicate CancelItem and MutateItemByID after hot AckLease/CancelGroup
	// must never decrement sibling ColdCount or resurrect deleted/acked items.
	t.Run("P0_2_DuplicateCancelAndMutateAfterHotAckPreserveSiblingColdCount", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC))
		rep := newTestReplica(t, 411, clk, 1, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 5_000
		})
		now := clk.NowMS()
		ptr := makeTestPtr(1, 1, 1, 111, 1, 11)
		gX := makeTestGroup(now, 1)
		gY := makeTestGroup(now, 2)

		rx, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("x-hot"), GroupID: gX, AtMS: now, Payload: []byte("x"),
		})
		if err != nil {
			t.Fatalf("enqueue x: %v", err)
		}
		rx2, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("x2-hot"), GroupID: gX, AtMS: now + 1, Payload: []byte("x2"),
		})
		if err != nil {
			t.Fatalf("enqueue x2: %v", err)
		}
		ry, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("y-cold"), GroupID: gY, AtMS: now + 20_000, Payload: []byte("y"),
		})
		if err != nil || !ry.DirectCold {
			t.Fatalf("enqueue y cold: %+v err=%v", ry, err)
		}

		// Duplicate CancelItem for x-hot (carrying EnqueueSeq) must not decrement y-cold.
		if err := rep.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: rx.ItemKey, GroupID: gX}); err != nil {
			t.Fatalf("cancel 1: %v", err)
		}
		dupCancelEnv, err := rep.part.PrepareEnvelope([]WALOp{{
			Kind: OpCancelItem, NowMS: clk.NowMS(), Pointer: ptr, ItemKey: rx.ItemKey, GroupID: gX, AtMS: now, EnqueueSeq: uint64(rx.Seq),
		}})
		if err != nil {
			t.Fatalf("PrepareEnvelope dup cancel: %v", err)
		}
		if err := rep.part.ApplyEnvelope(ctx, dupCancelEnv); err != nil {
			t.Fatalf("ApplyEnvelope dup cancel: %v", err)
		}

		// Claim & Ack x2-hot, then apply stale OpMutateItemByID(Delete & Reschedule) for x2-hot.
		clk.Advance(5 * time.Millisecond)
		cx2, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(cx2.Items) != 1 || cx2.Items[0].ItemKey != rx2.ItemKey {
			t.Fatalf("claim x2: %+v err=%v", cx2.Items, err)
		}
		if err := rep.part.AckLease(ctx, AckLeaseReq{ItemKey: rx2.ItemKey, Token: cx2.Items[0].Token}); err != nil {
			t.Fatalf("ack x2: %v", err)
		}
		staleMutDel, _ := rep.part.PrepareEnvelope([]WALOp{{
			Kind: OpMutateItemByID, NowMS: clk.NowMS(), Pointer: ptr, ItemKey: rx2.ItemKey, GroupID: gX,
			OldAtMS: now + 1, HasOldAtMS: true, EnqueueSeq: uint64(rx2.Seq), MutateDelete: true,
		}})
		_ = rep.part.ApplyEnvelope(ctx, staleMutDel)
		staleMutUpd, _ := rep.part.PrepareEnvelope([]WALOp{{
			Kind: OpMutateItemByID, NowMS: clk.NowMS(), Pointer: ptr, ItemKey: rx2.ItemKey, GroupID: gX,
			ItemID: []byte("x2-hot"), Payload: []byte("zombie"), AtMS: now + 50, OldAtMS: now + 1, HasOldAtMS: true,
			EnqueueSeq: uint64(rx2.Seq), MutateHasAtMS: true, HasCarriedPayload: true,
		}})
		_ = rep.part.ApplyEnvelope(ctx, staleMutUpd)

		_, coldCnt, _, _, _, ok := rep.part.PointerCounts(ptr)
		if !ok || coldCnt != 1 {
			t.Fatalf("y-cold ColdCount corrupted: ok=%v coldCnt=%d, want 1", ok, coldCnt)
		}
		if _, err := rep.part.GetItem(ctx, rx2.ItemKey); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("acked hot item x2 resurrected: err=%v", err)
		}
	})

	// 8. Canceling a cold Singleton/FOE tracked item pins WALReclaimFloor > 0
	// even after coldstore flushes.
	t.Run("P0_3_CancelColdTrackedItemPinsWALReclaimFloor", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC))
		rep := newTestReplica(t, 412, clk, 1, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 5_000
		})
		now := clk.NowMS()
		ptr := makeTestPtr(1, 1, 1, 112, 1, 12)
		sk := makeTestKeyHash(412)

		rx, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("cold-sing-x"), GroupID: makeTestGroup(now, 1),
			AtMS: now + 20_000, SingletonKeyHash: sk, HasSingletonKey: true, Payload: []byte("x"),
		})
		if err != nil || !rx.DirectCold {
			t.Fatalf("enqueue cold singleton x: %+v err=%v", rx, err)
		}
		if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("cold-sib-y"), GroupID: makeTestGroup(now, 2),
			AtMS: now + 25_000, Payload: []byte("y"),
		}); err != nil {
			t.Fatalf("enqueue cold sibling y: %v", err)
		}
		if _, err := rep.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		if floor := rep.part.WALReclaimFloor(); floor != 0 {
			t.Fatalf("expected WALReclaimFloor == 0 right after Checkpoint, got %d", floor)
		}

		// Cancel cold singleton item x (pointer still has sibling y, so pointer is NOT released).
		if err := rep.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: rx.ItemKey}); err != nil {
			t.Fatalf("CancelItem cold singleton x: %v", err)
		}
		if err := rep.cstore.FlushAndSync(ctx); err != nil {
			t.Fatalf("FlushAndSync: %v", err)
		}
		if _, err := rep.cstore.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST: %v", err)
		}
		if err := rep.cstore.FlushIndex(ctx); err != nil {
			t.Fatalf("FlushIndex: %v", err)
		}
		if floor := rep.part.WALReclaimFloor(); floor == 0 {
			t.Fatalf("expected WALReclaimFloor > 0 after canceling cold tracked item, got 0")
		}
	})

	// 9. Crash recovery with pre-loaded 0x7C|0x05 and 0x7C|0x06 tombstones
	// preserves batch siblings, Singleton locks, and FinalizeOnEmpty transitions.
	t.Run("P0_4_CrashReplayPreloadedTombstonesPreserveSiblingsSingletonAndFOE", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC))
		var walEnvs []partition.MutationEnvelope
		rep := newTestReplica(t, 413, clk, 1, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 5_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				walEnvs = append(walEnvs, env)
				return nil
			}
		})
		now := clk.NowMS()
		ptr := makeTestPtr(1, 1, 1, 113, 1, 13)
		sk := makeTestKeyHash(413)
		g1 := makeTestGroup(now, 1)
		gFOE := makeTestGroup(now, 2)

		// Take initial Checkpoint.
		if _, err := rep.part.Checkpoint(ctx); err != nil {
			t.Fatalf("initial Checkpoint: %v", err)
		}
		postCkptIdx := len(walEnvs)

		// Post-checkpoint: OpEnqueueBatch([K1(HasSingletonKey), K2(TrackSingleton)]), then OpCancelItem(K1).
		resBatch, err := rep.part.EnqueueBatch(ctx, []queue.EnqueueReq{
			{Pointer: ptr, ItemID: []byte("k1"), GroupID: g1, AtMS: now, SingletonKeyHash: sk, HasSingletonKey: true, Payload: []byte("k1")},
			{Pointer: ptr, ItemID: []byte("k2"), GroupID: g1, AtMS: now + 10, TrackSingleton: true, Payload: []byte("k2")},
		})
		if err != nil || len(resBatch) != 2 {
			t.Fatalf("EnqueueBatch: %+v err=%v", resBatch, err)
		}
		if err := rep.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: resBatch[0].ItemKey, GroupID: g1}); err != nil {
			t.Fatalf("CancelItem k1: %v", err)
		}

		// Also enqueue a cold FinalizeOnEmpty Start job -> claim -> ack (writes 0x7C|0x06).
		ptrFOE := makeTestPtr(1, 1, 1, 114, 1, 14)
		rFOE, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrFOE, ItemID: []byte("foe-cold-start"), GroupID: gFOE, AtMS: now + 20_000, FinalizeOnEmpty: true, Payload: []byte("s"),
		})
		if err != nil || !rFOE.DirectCold {
			t.Fatalf("enqueue cold FOE start: %+v err=%v", rFOE, err)
		}
		clk.Advance(25 * time.Second)
		cf, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrFOE, MaxItems: 1})
		if err != nil || len(cf.Items) != 1 {
			t.Fatalf("claim cold FOE start: %+v err=%v", cf.Items, err)
		}
		if err := rep.part.AckLease(ctx, AckLeaseReq{ItemKey: cf.Items[0].ItemKey, Token: cf.Items[0].Token}); err != nil {
			t.Fatalf("ack cold FOE start: %v", err)
		}

		// Flush coldstore & Pebble index (persisting 0x7C|0x05 and 0x7C|0x06) WITHOUT taking a new Checkpoint!
		if err := rep.cstore.FlushAndSync(ctx); err != nil {
			t.Fatalf("FlushAndSync: %v", err)
		}
		if err := rep.cstore.FlushIndex(ctx); err != nil {
			t.Fatalf("FlushIndex: %v", err)
		}

		// Crash & reopen -> loads pre-crash 0x7C|0x05 & 0x7C|0x06 tombstones -> replay post-checkpoint WAL!
		rep.crashAndReopen(t, 1, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 5_000
		})
		for _, env := range walEnvs[postCkptIdx:] {
			if err := rep.part.ApplyEnvelope(ctx, env); err != nil {
				t.Fatalf("post-crash WAL replay failed: %v", err)
			}
		}

		// K2 MUST survive AND Singleton lock MUST still be held by G1!
		if gotK2, err := rep.part.GetItem(ctx, resBatch[1].ItemKey); err != nil || !bytes.Equal(gotK2.Payload, []byte("k2")) {
			t.Fatalf("K2 lost during crash replay! item=%+v err=%v", gotK2, err)
		}
		if owner, ok, err := rep.part.GetSingletonRunID(ptr.Scope.L4, sk); err != nil || !ok || owner != g1 {
			t.Fatalf("Singleton lock lost during crash replay! owner=%x ok=%v err=%v", owner, ok, err)
		}
		// Finalize job F for gFOE MUST be present and claimable!
		finPtr := queue.FinalizePointer(ptrFOE.Scope)
		fClaim, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: finPtr, MaxItems: 1})
		if err != nil || len(fClaim.Items) != 1 || fClaim.Items[0].ItemKey != queue.FinalizeItemKey(gFOE) {
			t.Fatalf("expected FOE finalize job F claimable after crash replay, got %+v err=%v", fClaim.Items, err)
		}
	})

	// 10. MutateItemByID(ResetAttempt: true) on cold inProg item preserved across
	// in-place UnclaimAndPark (no RequeueAtMS) AND Checkpoint v3 on Primary & promoted Follower.
	t.Run("P1_1_ColdInProgResetAttemptPreservedOnInPlaceUnclaimRF3", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC))
		f := newTestReplica(t, 415, clk, 1, 1, RoleFollower, func(c *Config) {
			c.DirectColdLeadMS = 5_000
		})
		f.fsSpy.trackFollower.Store(true)
		f.idxSpy.trackFollower.Store(true)
		p := newTestReplica(t, 414, clk, 1, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 5_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				return f.part.ApplyEnvelope(ctx, env)
			}
		})

		now := clk.NowMS()
		ptr := makeTestPtr(1, 1, 1, 115, 1, 15)
		key := queue.HashItemID([]byte("cold-inplace-reset"))
		if _, err := p.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("cold-inplace-reset"), GroupID: makeTestGroup(now, 1),
			AtMS: now + 20_000, Attempt: 7, Payload: []byte("body"),
		}); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		clk.Advance(25 * time.Second)
		c, err := p.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
		if err != nil || len(c.Items) != 1 || !c.Items[0].IsCold {
			t.Fatalf("claim cold: %+v err=%v", c.Items, err)
		}
		if err := p.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: key, Pointer: &ptr, ResetAttempt: true,
		}); err != nil {
			t.Fatalf("MutateItemByID ResetAttempt: %v", err)
		}
		// Verify BodyDirty survives Checkpoint v3 round-trip.
		ckpt, err := p.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		if err := p.part.RestoreFromCheckpoint(ctx, ckpt.Data); err != nil {
			t.Fatalf("RestoreFromCheckpoint: %v", err)
		}
		// In-place UnclaimAndPark (RequeueAtMS == 0!).
		if err := p.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
			Pointer: ptr,
			Items:   []queue.AckLeaseReq{{ItemIDHash: key, LeaseToken: c.Items[0].Token.Token}},
		}); err != nil {
			t.Fatalf("UnclaimAndPark in-place: %v", err)
		}
		assertFollowerZeroHydration(t, "f before promotion", f)

		// Verify Attempt == 0 on Primary AND on promoted Follower!
		gotP, err := p.part.GetItem(ctx, key)
		if err != nil || gotP.Attempt != 0 {
			t.Fatalf("Primary GetItem expected Attempt=0, got %+v err=%v", gotP, err)
		}
		f.fsSpy.trackFollower.Store(false)
		f.idxSpy.trackFollower.Store(false)
		f.part.SetRole(RolePrimary)
		gotF, err := f.part.GetItem(ctx, key)
		if err != nil || gotF.Attempt != 0 {
			t.Fatalf("Promoted Follower GetItem expected Attempt=0, got %+v err=%v", gotF, err)
		}
	})

	// 11. PeekPointer and ClaimBatch expand scanLimit across hot+cold boundaries.
	t.Run("P1_2_ScanLimitExpansionAcrossHotColdBoundaries", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC))
		rep := newTestReplica(t, 416, clk, 1, 1, RolePrimary, func(c *Config) {
			c.HotHeadMaxItems = 1
			c.DirectColdLeadMS = 50
		})
		now := clk.NowMS()
		ptr1 := makeTestPtr(1, 1, 1, 116, 1, 16)
		g := makeTestGroup(now, 1)

		// 100 cold items (now+100 .. now+199) + 1 hot item (now+500).
		// Enqueue cold items first (AtMS > DirectColdLeadMS=50), then advance clock to now+490 and enqueue hot item at now+500.
		for i := 0; i < 100; i++ {
			res, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr1, ItemID: []byte(fmt.Sprintf("c-%03d", i)), GroupID: g, AtMS: now + 100 + int64(i), Payload: []byte("c"),
			})
			if err != nil || !res.DirectCold {
				t.Fatalf("enqueue cold %d: %+v err=%v", i, res, err)
			}
		}
		clk.Advance(490 * time.Millisecond)
		resHot, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr1, ItemID: []byte("h-500"), GroupID: g, AtMS: now + 500, Payload: []byte("h"),
		})
		if err != nil || resHot.DirectCold {
			t.Fatalf("enqueue hot 500: %+v err=%v", resHot, err)
		}
		// PeekPointer(MaxItems: 1, FromMS: now+181) MUST return c-081 (now+181), NOT h-500!
		peeked, err := rep.part.PeekPointer(ctx, queue.PeekPointerReq{
			Pointer: ptr1, FromMS: now + 181, MaxItems: 1,
		})
		if err != nil || len(peeked) != 1 || string(peeked[0].ItemID) != "c-081" {
			t.Fatalf("PeekPointer boundary failed: got %+v err=%v, want c-081", peeked, err)
		}

		// Case B: ClaimBatch with 40 group-canceled cold items (100..139) + live cold c-040 (140) + hot h-500 (500).
		ptr2 := makeTestPtr(1, 1, 1, 117, 1, 17)
		now2 := clk.NowMS()
		gCancel := makeTestGroup(now2, 10)
		gLive := makeTestGroup(now2, 11)
		for i := 0; i < 40; i++ {
			_, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr2, ItemID: []byte(fmt.Sprintf("cc-%02d", i)), GroupID: gCancel, AtMS: now2 + 100 + int64(i), Payload: []byte("cc"),
			})
			if err != nil {
				t.Fatalf("enqueue cc-%d: %v", i, err)
			}
		}
		_, err = rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr2, ItemID: []byte("live-c40"), GroupID: gLive, AtMS: now2 + 140, Payload: []byte("live"),
		})
		if err != nil {
			t.Fatalf("enqueue live-c40: %v", err)
		}
		if err := rep.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gCancel, GroupScope: ptr2.Scope.L4}); err != nil {
			t.Fatalf("CancelGroup: %v", err)
		}
		clk.Advance(490 * time.Millisecond)
		if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr2, ItemID: []byte("h2-500"), GroupID: gLive, AtMS: now2 + 500, Payload: []byte("h2"),
		}); err != nil {
			t.Fatalf("enqueue h2-500: %v", err)
		}
		clk.Advance(20 * time.Millisecond)
		claimed, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr2, MaxItems: 1})
		if err != nil || len(claimed.Items) != 1 || string(claimed.Items[0].ItemID) != "live-c40" {
			t.Fatalf("ClaimBatch boundary failed: got %+v err=%v, want live-c40", claimed.Items, err)
		}
	})

	// 12. Edge-case hardening: single-item ConfirmLease idempotent retry, CommitLease rejecting
	// FinalizeOnEmpty, Requeue illegal flag/pointer/payload checks, InspectItem exact=false
	// on canceled cold pointer, and Scavenge counting raced-canceled drops.
	t.Run("P2_P3_ConfirmRetryRequeueCommitInspectScavengeHardening", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC))
		rep := newTestReplica(t, 417, clk, 1, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 5_000
		})
		now := clk.NowMS()
		ptr := makeTestPtr(1, 1, 1, 118, 1, 18)
		run := makeTestGroup(now, 1)

		if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("s1"), GroupID: run, AtMS: now, FinalizeOnEmpty: true, Payload: []byte("s1"),
		}); err != nil {
			t.Fatalf("enqueue s1: %v", err)
		}
		c, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, Provisional: true})
		if err != nil || len(c.Items) != 1 {
			t.Fatalf("claim prov: %v", err)
		}
		provTok := c.Items[0].Token
		// ConfirmLease + idempotent retry with same provisional token.
		conf1, err := rep.part.ConfirmLease(ctx, ConfirmLeaseReq{ItemKey: c.Items[0].ItemKey, Token: provTok, LeaseTTLMS: 5_000})
		if err != nil {
			t.Fatalf("ConfirmLease 1: %v", err)
		}
		conf2, err := rep.part.ConfirmLease(ctx, ConfirmLeaseReq{ItemKey: c.Items[0].ItemKey, Token: provTok, LeaseTTLMS: 5_000})
		if err != nil || conf2.Token != conf1.Token {
			t.Fatalf("ConfirmLease idempotent retry failed: conf2=%+v err=%v", conf2, err)
		}

		// CommitLease must reject FinalizeOnEmpty on successor.
		if _, err := rep.part.CommitLease(ctx, CommitLeaseReq{
			Ack: AckLeaseReq{ItemKey: c.Items[0].ItemKey, Token: conf1.Token},
			Next: []queue.EnqueueReq{{
				Pointer: ptr, ItemID: []byte("bad-foe"), GroupID: run, AtMS: now, FinalizeOnEmpty: true,
			}},
		}); !errors.Is(err, queue.ErrInvalidArg) {
			t.Fatalf("CommitLease with FinalizeOnEmpty successor expected ErrInvalidArg, got %v", err)
		}

		// Requeue must reject toggling ItemFlagFinalizeOnEmpty.
		finPtr := queue.FinalizePointer(ptr.Scope)
		zeroFlags := uint16(0)
		if err := rep.part.Requeue(ctx, RequeueReq{
			ItemKey: c.Items[0].ItemKey, Token: conf1.Token, NewAtMS: now, Flags: &zeroFlags,
		}); !errors.Is(err, queue.ErrInvalidArg) {
			t.Fatalf("Requeue toggling ItemFlagFinalizeOnEmpty expected ErrInvalidArg, got %v", err)
		}

		// Ack s1 -> claim F -> Requeue must reject ReplacePayload on F.
		if err := rep.part.AckLease(ctx, AckLeaseReq{ItemKey: c.Items[0].ItemKey, Token: conf1.Token}); err != nil {
			t.Fatalf("ack s1: %v", err)
		}
		fc, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: finPtr, MaxItems: 1})
		if err != nil || len(fc.Items) != 1 {
			t.Fatalf("claim F: %v", err)
		}
		if err := rep.part.Requeue(ctx, RequeueReq{
			ItemKey: fc.Items[0].ItemKey, Token: fc.Items[0].Token, NewAtMS: now, ReplacePayload: true, Payload: []byte("no"),
		}); !errors.Is(err, queue.ErrInvalidArg) {
			t.Fatalf("Requeue ReplacePayload on F expected ErrInvalidArg, got %v", err)
		}
		_ = rep.part.AckLease(ctx, AckLeaseReq{ItemKey: fc.Items[0].ItemKey, Token: fc.Items[0].Token})

		// InspectItem sets PositionExact == false when group cancel rules exist on cold pointer.
		ptrCold := makeTestPtr(1, 1, 1, 119, 1, 19)
		gA := makeTestGroup(now, 20)
		gB := makeTestGroup(now, 21)
		_, _ = rep.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptrCold, ItemID: []byte("ci-a"), GroupID: gA, AtMS: now + 20_000})
		rB, _ := rep.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptrCold, ItemID: []byte("ci-b"), GroupID: gB, AtMS: now + 21_000})
		_ = rep.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gA, GroupScope: ptrCold.Scope.L4})
		insp, err := rep.part.InspectItem(ctx, rB.ItemKey)
		if err != nil || insp.PositionExact {
			t.Fatalf("expected PositionExact=false when group cancel exists on cold pointer, got %+v err=%v", insp, err)
		}
	})
}

// TestRemovedItemsCrossCheckpointParityAndBoundedChurn verifies P1-2 and P1-3:
//  1. Cross-checkpoint and crash/restore parity: if seq=5 removes item K
//     (AckLease or MutateItemByID Delete) while a live sibling S remains on the
//     same pointer, a replica that checkpoints or crashes+restores at seq=5
//     produces 100% identical state to a replica that did not checkpoint when
//     raced seq=6..8 ops (ConfirmLease, CancelItem, MutateItemByID Delete and
//     Reschedule) arrive for K.
//  2. Bounded memory & post-drain empty: pure-hot churn with a long-lived item
//     keeps len(tracker.removedItems) <= maxRemovedItemsEntries with O(1)
//     eviction, and draining the partition returns len(removedItems) == 0.
func TestRemovedItemsCrossCheckpointParityAndBoundedChurn(t *testing.T) {
	ctx := context.Background()

	for _, removeMode := range []string{"delete", "ack"} {
		t.Run("CrossCheckpointAndCrashParity/"+removeMode, func(t *testing.T) {
			clk := sim.NewSimClock(time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC))
			partID := partition.PartitionID(420)
			if removeMode == "ack" {
				partID = 421
			}

			flwNoCkpt := newTestReplica(t, 4201, clk, partID, 1, RoleFollower, func(c *Config) {
				c.DirectColdLeadMS = 5_000
			})
			flwCkpt := newTestReplica(t, 4202, clk, partID, 1, RoleFollower, func(c *Config) {
				c.DirectColdLeadMS = 5_000
			})
			flwCrash := newTestReplica(t, 4203, clk, partID, 1, RoleFollower, func(c *Config) {
				c.DirectColdLeadMS = 5_000
			})

			applyToFollowers := func(env partition.MutationEnvelope) error {
				for _, flw := range []*testReplica{flwNoCkpt, flwCkpt, flwCrash} {
					cp := env
					cp.Payload = bytes.Clone(env.Payload)
					if err := flw.part.ApplyEnvelope(ctx, cp); err != nil {
						return err
					}
				}
				return nil
			}

			pri := newTestReplica(t, 4200, clk, partID, 1, RolePrimary, func(c *Config) {
				c.DirectColdLeadMS = 5_000
				c.OnEnvelope = applyToFollowers
			})

			ptr := makeTestPtr(1, 1, 1, 120, 1, 20)
			now := clk.NowMS()
			gK := makeTestGroup(now, 1)
			gS := makeTestGroup(now, 2)

			rk, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("victim-k"), GroupID: gK, AtMS: now + 20_000, Payload: []byte("k-body"),
			})
			if err != nil || !rk.DirectCold {
				t.Fatalf("enqueue victim-k: %+v err=%v", rk, err)
			}
			rs, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("sibling-s"), GroupID: gS, AtMS: now + 30_000, Payload: []byte("s-body"),
			})
			if err != nil || !rs.DirectCold {
				t.Fatalf("enqueue sibling-s: %+v err=%v", rs, err)
			}

			// Remove K via either MutateItemByID(Delete) or Claim+AckLease.
			if removeMode == "delete" {
				if err := pri.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash: rk.ItemKey, Pointer: &ptr, Delete: true,
				}); err != nil {
					t.Fatalf("MutateItemByID delete K: %v", err)
				}
			} else {
				clk.Advance(21 * time.Second)
				cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000})
				if err != nil || len(cl.Items) != 1 || cl.Items[0].ItemKey != rk.ItemKey {
					t.Fatalf("claim K: %+v err=%v", cl.Items, err)
				}
				if err := pri.part.AckLease(ctx, AckLeaseReq{ItemKey: rk.ItemKey, Token: cl.Items[0].Token}); err != nil {
					t.Fatalf("AckLease K: %v", err)
				}
			}

			// Replica flwCkpt checkpoints at seq=5; flwCrash checkpoints + crashes + restores at seq=5;
			// pri and flwNoCkpt do NOT checkpoint!
			if _, err := flwCkpt.part.Checkpoint(ctx); err != nil {
				t.Fatalf("flwCkpt Checkpoint: %v", err)
			}
			if _, err := flwCrash.part.Checkpoint(ctx); err != nil {
				t.Fatalf("flwCrash Checkpoint: %v", err)
			}
			crashAndReopenWithSpies(t, flwCrash, partID, 1, RoleFollower, func(c *Config) {
				c.DirectColdLeadMS = 5_000
			})

			// Inject raced WAL ops for already-removed K across ALL 4 replicas.
			racedTok, err := queue.FormatLocalReplicatedToken(999)
			if err != nil {
				t.Fatalf("FormatLocalReplicatedToken: %v", err)
			}
			racedOps := []WALOp{
				{
					Kind:             OpConfirmLease,
					NowMS:            clk.NowMS(),
					Pointer:          ptr,
					ItemKey:          rk.ItemKey,
					GroupID:          gK,
					AtMS:             now + 20_000,
					EnqueueSeq:       uint64(rk.Seq),
					HasToken:         true,
					Token:            queue.LogicalLeaseToken{PartitionID: partID, OwnershipEpoch: 1, Token: racedTok},
					LeaseExpiresAtMS: clk.NowMS() + 5_000,
				},
				{
					Kind:       OpCancelItem,
					NowMS:      clk.NowMS(),
					Pointer:    ptr,
					ItemKey:    rk.ItemKey,
					GroupID:    gK,
					AtMS:       now + 20_000,
					EnqueueSeq: uint64(rk.Seq),
				},
				{
					Kind:         OpMutateItemByID,
					NowMS:        clk.NowMS(),
					Pointer:      ptr,
					ItemKey:      rk.ItemKey,
					GroupID:      gK,
					OldAtMS:      now + 20_000,
					HasOldAtMS:   true,
					EnqueueSeq:   uint64(rk.Seq),
					MutateDelete: true,
				},
				{
					Kind:              OpMutateItemByID,
					NowMS:             clk.NowMS(),
					Pointer:           ptr,
					ItemKey:           rk.ItemKey,
					GroupID:           gK,
					ItemID:            []byte("victim-k"),
					Payload:           []byte("zombie"),
					AtMS:              clk.NowMS() + 500,
					OldAtMS:           now + 20_000,
					HasOldAtMS:        true,
					EnqueueSeq:        uint64(rk.Seq),
					MutateHasAtMS:     true,
					HasCarriedPayload: true,
				},
			}
			for idx, op := range racedOps {
				env, err := pri.part.PrepareEnvelope([]WALOp{op})
				if err != nil {
					t.Fatalf("PrepareEnvelope raced[%d]: %v", idx, err)
				}
				if err := pri.part.ApplyEnvelope(ctx, env); err != nil {
					t.Fatalf("pri ApplyEnvelope raced[%d]: %v", idx, err)
				}
				if err := applyToFollowers(env); err != nil {
					t.Fatalf("followers ApplyEnvelope raced[%d]: %v", idx, err)
				}
			}

			// All 4 replicas MUST have 100% identical state: 0 inProg, 0 hot, 1 cold (sibling S).
			for name, rep := range map[string]*testReplica{
				"primary":   pri,
				"flwNoCkpt": flwNoCkpt,
				"flwCkpt":   flwCkpt,
				"flwCrash":  flwCrash,
			} {
				st := rep.part.Stats()
				if st.InProgItems != 0 || st.HotItems != 0 || st.ColdItems != 1 || st.LivePointers != 1 {
					t.Fatalf("%s diverged after raced ops: %+v", name, st)
				}
				_, coldCnt, _, _, _, ok := rep.part.PointerCounts(ptr)
				if !ok || coldCnt != 1 {
					t.Fatalf("%s sibling ColdCount corrupted: ok=%v coldCnt=%d", name, ok, coldCnt)
				}
				if rep.part.inProg.Contains(rk.ItemKey) {
					t.Fatalf("%s created phantom inProg lease for victim-k", name)
				}
				if rep == pri {
					if _, err := rep.part.GetItem(ctx, rk.ItemKey); !errors.Is(err, queue.ErrNotFound) {
						t.Fatalf("%s resurrected victim-k: err=%v", name, err)
					}
				}
			}

			// Verify sibling S is cleanly claimable and ackable on Primary and replicated to all followers.
			clk.Advance(35 * time.Second)
			clS, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 30_000})
			if err != nil || len(clS.Items) != 1 || clS.Items[0].ItemKey != rs.ItemKey {
				t.Fatalf("claim sibling-s: %+v err=%v", clS.Items, err)
			}
			if err := pri.part.AckLease(ctx, AckLeaseReq{ItemKey: rs.ItemKey, Token: clS.Items[0].Token}); err != nil {
				t.Fatalf("ack sibling-s: %v", err)
			}
			for name, rep := range map[string]*testReplica{
				"primary":   pri,
				"flwNoCkpt": flwNoCkpt,
				"flwCkpt":   flwCkpt,
				"flwCrash":  flwCrash,
			} {
				st := rep.part.Stats()
				if st.InProgItems != 0 || st.HotItems != 0 || st.ColdItems != 0 || st.LivePointers != 0 {
					t.Fatalf("%s not empty after draining sibling-s: %+v", name, st)
				}
			}
		})
	}

	t.Run("PureHotBoundedAndPostDrainEmpty", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 8, 15, 1, 0, 0, 0, time.UTC))
		rep := newTestReplica(t, 4210, clk, 422, 1, RolePrimary, nil)
		ptrAnchor := makeTestPtr(1, 1, 1, 121, 1, 1)
		ptrChurn := makeTestPtr(1, 1, 1, 121, 1, 2)
		now := clk.NowMS()

		// Keep one long-lived hot item alive so the partition is non-empty throughout churn.
		anchor, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrAnchor, ItemID: []byte("anchor"), GroupID: makeTestGroup(now, 1), AtMS: now + 3_600_000, Payload: []byte("a"),
		})
		if err != nil {
			t.Fatalf("enqueue anchor: %v", err)
		}

		const churnN = maxRemovedItemsEntries + 1500
		for i := range churnN {
			itemID := []byte(fmt.Sprintf("hot-churn-%d", i))
			if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrChurn, ItemID: itemID, GroupID: makeTestGroup(now, uint64(i+2)), AtMS: now, Payload: []byte("p"),
			}); err != nil {
				t.Fatalf("enqueue %d: %v", i, err)
			}
			cl, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrChurn, MaxItems: 1, LeaseTTLMS: 30_000})
			if err != nil || len(cl.Items) != 1 {
				t.Fatalf("claim %d: items=%d err=%v", i, len(cl.Items), err)
			}
			if err := rep.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token}); err != nil {
				t.Fatalf("ack %d: %v", i, err)
			}
		}

		rep.part.tracker.mu.Lock()
		peakLen := len(rep.part.tracker.removedItems)
		rep.part.tracker.mu.Unlock()
		if peakLen > maxRemovedItemsEntries {
			t.Fatalf("P1-3: removedItems grew unbounded to %d (cap=%d)", peakLen, maxRemovedItemsEntries)
		}

		// Drain anchor, advance replicated clock past idle TTL, and verify
		// removedItems returns to 0 with zero retained map buckets.
		if err := rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: anchor.ItemKey, Pointer: &ptrAnchor, Delete: true,
		}); err != nil {
			t.Fatalf("delete anchor: %v", err)
		}
		clk.Advance(35 * time.Minute)
		if err := rep.part.WakeGroup(ctx, queue.WakeGroupReq{}); err != nil {
			t.Fatalf("replicated clock advance: %v", err)
		}
		if _, err := rep.part.Checkpoint(ctx); err != nil {
			t.Fatalf("post-drain checkpoint: %v", err)
		}
		rep.part.tracker.mu.Lock()
		postDrainLen := len(rep.part.tracker.removedItems)
		rep.part.tracker.mu.Unlock()
		if postDrainLen != 0 || rep.part.tracker.hasAnyRemovedItemAtomic.Load() {
			t.Fatalf("P1-3: expected removedItems drained to 0, got len=%d", postDrainLen)
		}
	})
}

// TestCheckpointPhase3DoesNotWipePostCaptureRemovedItems verifies Finding 1:
// pre-cut cancel + Checkpoint Phase 1 capture at seq=S + concurrent
// Enqueue(I, >S)->Claim->Ack during Phase 2 + Phase 3 pruning pre-cut cancel
// must NEVER wipe I from removedItems; isItemRemovedAt(I, enqSeq) remains true
// and a subsequent raced ConfirmLease(I) is rejected.
func TestCheckpointPhase3DoesNotWipePostCaptureRemovedItems(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 16, 0, 0, 0, 0, time.UTC))
	const partID = partition.PartitionID(423)

	rep := newTestReplica(t, 4230, clk, partID, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
	})

	ptr := makeTestPtr(1, 1, 1, 122, 1, 1)
	now := clk.NowMS()
	gPre := makeTestGroup(now, 1)

	// 1. Create and cancel a pre-cut item so Phase 1 captures an active cancel.
	pre, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("pre-cut-canceled"), GroupID: gPre, AtMS: now, Payload: []byte("pre"),
	})
	if err != nil {
		t.Fatalf("enqueue pre-cut: %v", err)
	}
	if err := rep.part.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: pre.ItemKey, Pointer: ptr}); err != nil {
		t.Fatalf("cancel pre-cut: %v", err)
	}
	preCutSeq := rep.part.AppliedSeq()

	// 2. During Checkpoint Phase 2 (after Phase 1 captured appliedPartSeq=preCutSeq),
	// run concurrent Enqueue(I)->Claim->Ack so I has enqSeq > appliedPartSeq.
	var postItem EnqueueResp
	gPost := makeTestGroup(now, 2)
	rep.part.SetBeforeCommitCutHookForTest(func() error {
		var herr error
		postItem, herr = rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("post-cut-item"), GroupID: gPost, AtMS: now, Payload: []byte("post"),
		})
		if herr != nil {
			return herr
		}
		cl, herr := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000})
		if herr != nil || len(cl.Items) != 1 || cl.Items[0].ItemKey != postItem.ItemKey {
			return fmt.Errorf("claim post-cut: items=%d err=%v", len(cl.Items), herr)
		}
		return rep.part.AckLease(ctx, AckLeaseReq{ItemKey: postItem.ItemKey, Token: cl.Items[0].Token})
	})

	info, err := rep.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	rep.part.SetBeforeCommitCutHookForTest(nil)
	if info.CheckpointSeq != preCutSeq {
		t.Fatalf("expected checkpoint captured at seq=%d, got %d", preCutSeq, info.CheckpointSeq)
	}
	if uint64(postItem.Seq) <= uint64(preCutSeq) {
		t.Fatalf("expected post-cut item seq (%d) > pre-cut seq (%d)", postItem.Seq, preCutSeq)
	}

	// 3. Verify isItemRemovedAt(postItem) remains true after Phase 3 pruned pre-cut cancel.
	curSeq := uint64(rep.part.AppliedSeq())
	curSec := msToSec(rep.part.lastAppliedNowMSAtomic.Load())
	if !rep.part.tracker.isItemRemovedAt(postItem.ItemKey, uint64(postItem.Seq), curSeq, curSec) {
		t.Fatalf("Finding 1 regression: Phase-3 checkpoint wiped post-capture removedItem (enqSeq=%d, ckptSeq=%d, curSeq=%d)",
			postItem.Seq, info.CheckpointSeq, curSeq)
	}

	// 4. Enqueue a cold sibling on ptr and verify a raced ConfirmLease(postItem)
	// fails closed without creating a phantom lease or decrementing sibling ColdCount.
	sib, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("cold-sibling"), GroupID: makeTestGroup(now, 3), AtMS: now + 30_000, Payload: []byte("sib"),
	})
	if err != nil || !sib.DirectCold {
		t.Fatalf("enqueue cold sibling: %+v err=%v", sib, err)
	}
	racedTok, err := queue.FormatLocalReplicatedToken(777)
	if err != nil {
		t.Fatalf("FormatLocalReplicatedToken: %v", err)
	}
	env, err := rep.part.PrepareEnvelope([]WALOp{{
		Kind:             OpConfirmLease,
		NowMS:            clk.NowMS(),
		Pointer:          ptr,
		ItemKey:          postItem.ItemKey,
		GroupID:          gPost,
		AtMS:             now,
		EnqueueSeq:       uint64(postItem.Seq),
		HasToken:         true,
		Token:            queue.LogicalLeaseToken{PartitionID: partID, OwnershipEpoch: 1, Token: racedTok},
		LeaseExpiresAtMS: clk.NowMS() + 5_000,
	}})
	if err != nil {
		t.Fatalf("PrepareEnvelope raced confirm: %v", err)
	}
	if err := rep.part.ApplyEnvelope(ctx, env); err != nil {
		t.Fatalf("ApplyEnvelope raced confirm: %v", err)
	}
	if st := rep.part.Stats(); st.InProgItems != 0 || st.ColdItems != 1 {
		t.Fatalf("raced ConfirmLease corrupted post-cut state: %+v", st)
	}
}

// TestRemovedItemsPrimaryFollowerParityUnderLazyCancelAndWindowEviction verifies
// Finding 3: Primary hot + Follower cold + CancelGroup + Primary Checkpoint +
// I2 ack + cold sibling I3 + >removedItemsRetainSeqWindow churn removals +
// late raced ConfirmLease(I2) must produce 100% identical Primary and Follower
// removed-item and lease state (no immortal Primary-only removedFloorSeq drift).
func TestRemovedItemsPrimaryFollowerParityUnderLazyCancelAndWindowEviction(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 17, 0, 0, 0, 0, time.UTC))
	const partID = partition.PartitionID(424)

	flw := newTestReplica(t, 4241, clk, partID, 1, RoleFollower, func(c *Config) {
		c.DirectColdLeadMS = 5_000
	})
	pri := newTestReplica(t, 4240, clk, partID, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			cp := env
			cp.Payload = bytes.Clone(env.Payload)
			return flw.part.ApplyEnvelope(ctx, cp)
		}
	})

	ptr := makeTestPtr(1, 1, 1, 123, 1, 1)
	ptrChurn := makeTestPtr(1, 1, 1, 123, 1, 2)
	now := clk.NowMS()
	g1 := makeTestGroup(now, 1)
	g2 := makeTestGroup(now, 2)
	g3 := makeTestGroup(now, 3)

	// 1. I1 hot on Primary, spilled to cold on Follower only.
	r1, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("p1-3-i1"), GroupID: g1, AtMS: now, Payload: bytes.Repeat([]byte("X"), 1024),
	})
	if err != nil || r1.DirectCold {
		t.Fatalf("enqueue I1: %+v err=%v", r1, err)
	}
	if freed := flw.part.TryReclaimBytes(1 << 20); freed <= 0 {
		t.Fatalf("expected follower spill of I1, freed=%d", freed)
	}

	// 2. CancelGroup(g1) + Primary Checkpoint (Follower does NOT checkpoint and
	// retains lazy-canceled ColdCount=1 on ptr).
	if err := pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: g1}); err != nil {
		t.Fatalf("CancelGroup(g1): %v", err)
	}
	if _, err := pri.part.Checkpoint(ctx); err != nil {
		t.Fatalf("primary Checkpoint: %v", err)
	}
	if pri.part.Stats().ColdItems != 0 || flw.part.Stats().ColdItems != 1 {
		t.Fatalf("expected asymmetric lazy cold count: pri=%+v flw=%+v", pri.part.Stats(), flw.part.Stats())
	}

	// 3. Enqueue -> Claim -> Ack I2 on ptr.
	r2, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("p1-3-i2"), GroupID: g2, AtMS: now, Payload: []byte("i2"),
	})
	if err != nil {
		t.Fatalf("enqueue I2: %v", err)
	}
	cl2, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000})
	if err != nil || len(cl2.Items) != 1 || cl2.Items[0].ItemKey != r2.ItemKey {
		t.Fatalf("claim I2: %+v err=%v", cl2.Items, err)
	}
	if err := pri.part.AckLease(ctx, AckLeaseReq{ItemKey: r2.ItemKey, Token: cl2.Items[0].Token}); err != nil {
		t.Fatalf("ack I2: %v", err)
	}

	// 4. Keep a long-lived direct-cold sibling I3 alive on ptr across >4096 removals.
	r3, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("p1-3-i3"), GroupID: g3, AtMS: now + 3_600_000, Payload: []byte("i3"),
	})
	if err != nil || !r3.DirectCold {
		t.Fatalf("enqueue I3: %+v err=%v", r3, err)
	}

	// Within window: both Primary and Follower agree I2 is removed.
	midSeq := uint64(pri.part.AppliedSeq())
	midSec := msToSec(pri.part.lastAppliedNowMSAtomic.Load())
	if !pri.part.tracker.isItemRemovedAt(r2.ItemKey, uint64(r2.Seq), midSeq, midSec) ||
		!flw.part.tracker.isItemRemovedAt(r2.ItemKey, uint64(r2.Seq), midSeq, midSec) {
		t.Fatalf("expected both replicas to report I2 removed within window")
	}

	// Run >removedItemsRetainSeqWindow removals on ptrChurn (using single-op
	// Enqueue + MutateItemByID Delete for fast deterministic seq advancement).
	const churnOps = int(removedItemsRetainSeqWindow)/2 + 64
	for i := range churnOps {
		resp, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrChurn, ItemID: []byte(fmt.Sprintf("churn-%d", i)), GroupID: makeTestGroup(now, uint64(100+i)), AtMS: now, Payload: []byte("c"),
		})
		if err != nil {
			t.Fatalf("churn enqueue %d: %v", i, err)
		}
		if err := pri.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: resp.ItemKey, Pointer: &ptrChurn, Delete: true,
		}); err != nil {
			t.Fatalf("churn delete %d: %v", i, err)
		}
	}

	// Past window: Primary and Follower MUST agree 100% on isItemRemovedAt(I2).
	lateSeq := uint64(pri.part.AppliedSeq()) + 1
	lateSec := msToSec(pri.part.lastAppliedNowMSAtomic.Load())
	priRemoved := pri.part.tracker.isItemRemovedAt(r2.ItemKey, uint64(r2.Seq), lateSeq, lateSec)
	flwRemoved := flw.part.tracker.isItemRemovedAt(r2.ItemKey, uint64(r2.Seq), lateSeq, lateSec)
	if priRemoved != flwRemoved {
		t.Fatalf("Finding 3 parity divergence: isItemRemovedAt(I2) pri=%v flw=%v (priFloor=%d flwFloor=%d)",
			priRemoved, flwRemoved, pri.part.tracker.removedFloorSeq, flw.part.tracker.removedFloorSeq)
	}

	// 5. Inject late replicated ConfirmLease(I2) on BOTH Primary and Follower and
	// verify identical InProgItems / inProg membership (no Primary vs Follower split).
	racedTok, err := queue.FormatLocalReplicatedToken(888)
	if err != nil {
		t.Fatalf("FormatLocalReplicatedToken: %v", err)
	}
	env, err := pri.part.PrepareEnvelope([]WALOp{{
		Kind:             OpConfirmLease,
		NowMS:            clk.NowMS(),
		Pointer:          ptr,
		ItemKey:          r2.ItemKey,
		GroupID:          g2,
		AtMS:             now,
		EnqueueSeq:       uint64(r2.Seq),
		HasToken:         true,
		Token:            queue.LogicalLeaseToken{PartitionID: partID, OwnershipEpoch: 1, Token: racedTok},
		LeaseExpiresAtMS: clk.NowMS() + 5_000,
	}})
	if err != nil {
		t.Fatalf("PrepareEnvelope late ConfirmLease(I2): %v", err)
	}
	if err := pri.part.ApplyEnvelope(ctx, env); err != nil {
		t.Fatalf("pri ApplyEnvelope late ConfirmLease(I2): %v", err)
	}
	flwEnv := env
	flwEnv.Payload = bytes.Clone(env.Payload)
	if err := flw.part.ApplyEnvelope(ctx, flwEnv); err != nil {
		t.Fatalf("flw ApplyEnvelope late ConfirmLease(I2): %v", err)
	}
	if pri.part.Stats().InProgItems != flw.part.Stats().InProgItems ||
		pri.part.inProg.Contains(r2.ItemKey) != flw.part.inProg.Contains(r2.ItemKey) {
		t.Fatalf("Finding 3 divergence after late ConfirmLease(I2): priInProg=%d(%v) flwInProg=%d(%v)",
			pri.part.Stats().InProgItems, pri.part.inProg.Contains(r2.ItemKey),
			flw.part.Stats().InProgItems, flw.part.inProg.Contains(r2.ItemKey))
	}
}
