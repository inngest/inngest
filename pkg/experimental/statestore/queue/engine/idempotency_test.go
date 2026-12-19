package engine

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ============================================================================
// 1. Atomic 30-Min Pointer-Free seenRing Tests
// ============================================================================

func TestSeenRing_AckAndCommitLease_DuplicateAndExpiry(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(1, 2, 3, 4, 1, 10)
	gid1 := makeGroupIDWithTS(1000, 1)
	gid2 := makeGroupIDWithTS(1000, 2)
	gid3 := makeGroupIDWithTS(1000, 3)

	// 1. Enqueue item-1 and verify live duplicate returns ErrDuplicateItem + ExistingGroupID.
	resp1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid1,
		AtMS:    clk.NowMS(),
		Payload: []byte("p1"),
	})
	if err != nil {
		t.Fatalf("Enqueue item-1: %v", err)
	}

	dupResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
		Payload: []byte("p1-dup"),
	})
	if !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("live duplicate err = %v, want ErrDuplicateItem", err)
	}
	if dupResp.ExistingGroupID != gid1 {
		t.Fatalf("live duplicate ExistingGroupID = %x, want %x", dupResp.ExistingGroupID, gid1)
	}

	// Claim item-1 and verify live duplicate while InProg ALSO returns ExistingGroupID.
	clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(clm.Items), err)
	}
	dupInProg, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
	})
	if !errors.Is(err, queue.ErrDuplicateItem) || dupInProg.ExistingGroupID != gid1 {
		t.Fatalf("inProg live duplicate: err=%v existingGID=%x want %x", err, dupInProg.ExistingGroupID, gid1)
	}

	// 2. AckLease with 30-min IdempotencyTTLMS.
	const ttl30m = int64(30 * 60 * 1000)
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash:       resp1.ItemIDHash,
		LeaseToken:       clm.Items[0].LeaseToken,
		IdempotencyTTLMS: ttl30m,
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}

	// Post-ack duplicate MUST return ErrIdempotentDuplicate with ZERO ExistingGroupID
	// and write 0 new WAL records (fast-fail pre-stage check).
	lsnBefore := log.LastLSN()
	idemResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
	})
	if !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("post-ack duplicate err = %v, want ErrIdempotentDuplicate", err)
	}
	if idemResp.ExistingGroupID != ([16]byte{}) {
		t.Fatalf("post-ack duplicate ExistingGroupID = %x, want zero", idemResp.ExistingGroupID)
	}
	if log.LastLSN() != lsnBefore {
		t.Fatalf("post-ack duplicate wrote WAL record: before=%d after=%d", lsnBefore, log.LastLSN())
	}

	// 3. Test CommitLease inheriting AckLeaseReq.IdempotencyTTLMS atomically.
	resp2, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-2"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
		Payload: []byte("p2"),
	})
	if err != nil {
		t.Fatalf("Enqueue item-2: %v", err)
	}
	clm2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(clm2.Items) != 1 {
		t.Fatalf("ClaimBatch item-2: len=%d err=%v", len(clm2.Items), err)
	}
	_, err = tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{
			ItemIDHash:       resp2.ItemIDHash,
			LeaseToken:       clm2.Items[0].LeaseToken,
			IdempotencyTTLMS: 60_000, // 60s
		},
		Next: []queue.EnqueueReq{{
			Pointer: ptr,
			ItemID:  []byte("item-3"),
			GroupID: gid3,
			AtMS:    clk.NowMS(),
			Payload: []byte("p3"),
		}},
	})
	if err != nil {
		t.Fatalf("CommitLease: %v", err)
	}
	// item-2 is now in seenRing for 60s.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-2"),
		GroupID: gid3,
		AtMS:    clk.NowMS(),
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("post-CommitLease duplicate err = %v, want ErrIdempotentDuplicate", err)
	}

	// 4. Advance clock by 61s -> item-2 expires and can be re-enqueued, while item-1 (30m) is still rejected!
	clk.Advance(61 * time.Second)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-2"),
		GroupID: gid3,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("re-enqueue expired item-2 failed: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("item-1 should still be in seenRing after 61s: err=%v", err)
	}

	// Advance past 30m -> item-1 expires and can be re-enqueued!
	clk.Advance(30 * time.Minute)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("re-enqueue expired item-1 after 30m failed: %v", err)
	}
}

func TestSeenRing_CheckpointAndShardCrashRecovery(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(701))
	coldFS := sim.NewSimFS(sim.NewRand(702))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	openEnv := func() (*Shard, *wal.WAL, *coldqueue.ODirectFIFOWheelStore) {
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		cq, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:     1,
			VShard:      1,
			WAL:         w,
			Cold:        cq,
			Clock:       clk,
			AutoPersist: true,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		return sh, w, cq
	}

	ptr := makeScopedPtr(10, 20, 30, 40, 1, 99)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	// Session 1: Enqueue + Claim + Ack(TTL=30m) for item-ckpt, then checkpoint,
	// then Enqueue + Claim + Ack(TTL=30m) for item-wal (WAL tail only!).
	sh1, w1, cq1 := openEnv()
	if _, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-ckpt"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
		Payload: []byte("v1"),
	}); err != nil {
		t.Fatalf("Enqueue item-ckpt: %v", err)
	}
	c1, err := sh1.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(c1.Items) != 1 {
		t.Fatalf("ClaimBatch item-ckpt: len=%d err=%v", len(c1.Items), err)
	}
	if err := sh1.Table().AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash:       c1.Items[0].ItemIDHash,
		LeaseToken:       c1.Items[0].LeaseToken,
		IdempotencyTTLMS: 30 * 60 * 1000,
	}); err != nil {
		t.Fatalf("AckLease item-ckpt: %v", err)
	}

	// Write durable 0x13 checkpoint containing seenRing entry for item-ckpt.
	ckptLSN, err := sh1.FlushAndCheckpoint(ctx)
	if err != nil || ckptLSN == 0 {
		t.Fatalf("FlushAndCheckpoint: lsn=%d err=%v", ckptLSN, err)
	}

	// Now ack item-wal AFTER checkpoint so it must recover via WAL replay.
	if _, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-wal"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
		Payload: []byte("v2"),
	}); err != nil {
		t.Fatalf("Enqueue item-wal: %v", err)
	}
	c2, err := sh1.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(c2.Items) != 1 {
		t.Fatalf("ClaimBatch item-wal: len=%d err=%v", len(c2.Items), err)
	}
	if err := sh1.Table().AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash:       c2.Items[0].ItemIDHash,
		LeaseToken:       c2.Items[0].LeaseToken,
		IdempotencyTTLMS: 30 * 60 * 1000,
	}); err != nil {
		t.Fatalf("AckLease item-wal: %v", err)
	}

	// Simulate crash/reopen!
	_ = sh1.Close()
	_ = cq1.Close()
	_ = w1.Close()

	sh2, w2, cq2 := openEnv()
	defer func() {
		_ = sh2.Close()
		_ = cq2.Close()
		_ = w2.Close()
	}()

	// Both item-ckpt (from 0x13 checkpoint) and item-wal (from WAL replay) MUST reject with ErrIdempotentDuplicate!
	for _, id := range []string{"item-ckpt", "item-wal"} {
		resp, err := sh2.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			GroupID: gid,
			AtMS:    clk.NowMS(),
		})
		if !errors.Is(err, queue.ErrIdempotentDuplicate) {
			t.Fatalf("post-recovery Enqueue(%s) err = %v, want ErrIdempotentDuplicate", id, err)
		}
		if resp.ExistingGroupID != ([16]byte{}) {
			t.Fatalf("post-recovery Enqueue(%s) ExistingGroupID = %x, want zero", id, resp.ExistingGroupID)
		}
	}
}

func TestSeenRing_TTLClampAndMinuteBucketPruning(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(1, 1, 1, 1, 1, 1)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	// Ack with TTL = 1 hour -> MUST be clamped to MaxSeenRingTTLMS (30 minutes).
	r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("clamp-1"), GroupID: gid, AtMS: clk.NowMS()})
	if err != nil {
		t.Fatalf("Enqueue clamp-1: %v", err)
	}
	c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(c1.Items) != 1 {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash:       r1.ItemIDHash,
		LeaseToken:       c1.Items[0].LeaseToken,
		IdempotencyTTLMS: 2 * MaxSeenRingTTLMS,
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}

	// Still rejected at 29m59s.
	clk.Advance(29*time.Minute + 59*time.Second)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("clamp-1"), GroupID: gid, AtMS: clk.NowMS()}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("at 29m59s err = %v, want ErrIdempotentDuplicate", err)
	}

	// Expired at 30m02s (clamped to 30m, NOT 1h!).
	clk.Advance(3 * time.Second)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("clamp-1"), GroupID: gid, AtMS: clk.NowMS()}); err != nil {
		t.Fatalf("after 30m clamp expiry re-enqueue failed: %v", err)
	}

	// Verify minute-bucket pruning removes expired buckets cleanly.
	clk.Advance(2 * time.Minute)
	tbl.seenRing.Prune(msToSec(clk.NowMS()))
	if n := tbl.seenRing.Len(); n != 0 {
		t.Fatalf("seenRing.Len() after Prune = %d, want 0", n)
	}
}

// TestSeenRing_NoReplicaDivergenceUnderClockSkewAndMaintenance verifies that
// local-clock Scavenge / PromoteDue / SpillAndCheckpoint on a +120s skewed
// follower never prune seenRing ahead of replicated WAL timestamps, and
// checkpoint+restore preserves SeenMaxSec deterministically.
func TestSeenRing_NoReplicaDivergenceUnderClockSkewAndMaintenance(t *testing.T) {
	ctx := context.Background()
	t0 := int64(1_700_000_100_000) // T = 100s
	leaderClk := sim.NewSimClock(time.UnixMilli(t0))
	followerClk := sim.NewSimClock(time.UnixMilli(t0 + 120_000)) // +120s skewed ahead!

	openCold := func(seed uint64, clk *sim.SimClock) *coldqueue.ODirectFIFOWheelStore {
		fs := sim.NewSimFS(sim.NewRand(seed))
		fs.SetRequireAlignedIO(coldqueue.PageSize)
		c, err := coldqueue.Open(coldqueue.Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		return c
	}

	leaderCold := openCold(101, leaderClk)
	defer func() { _ = leaderCold.Close() }()
	followerCold := openCold(202, followerClk)
	defer func() { _ = followerCold.Close() }()
	restoredCold := openCold(303, followerClk)
	defer func() { _ = restoredCold.Close() }()

	leaderLog := NewLocalLog()
	leader, err := NewTable(TableOptions{VShard: 1, Log: leaderLog, Clock: leaderClk, Cold: leaderCold})
	if err != nil {
		t.Fatalf("leader NewTable: %v", err)
	}
	defer func() { _ = leader.Close() }()
	leaderLog.BindTable(leader)

	followerLog := NewLocalLog()
	follower, err := NewTable(TableOptions{VShard: 1, Log: followerLog, Clock: followerClk, Cold: followerCold})
	if err != nil {
		t.Fatalf("follower NewTable: %v", err)
	}
	defer func() { _ = follower.Close() }()
	followerLog.BindTable(follower)

	restoredLog := NewLocalLog()
	restored, err := NewTable(TableOptions{VShard: 1, Log: restoredLog, Clock: followerClk, Cold: restoredCold})
	if err != nil {
		t.Fatalf("restored NewTable: %v", err)
	}
	defer func() { _ = restored.Close() }()
	restoredLog.BindTable(restored)

	ptr := makePtr(3, 4, 500)
	itemID := []byte("skew-idem-item-X")
	gid := makeGroupIDWithTS(t0, 1)

	// 1. Enqueue, claim, and ack X on leader at T=100s with 60s idempotency TTL (expires at T=160s).
	enqResp, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  itemID,
		GroupID: gid,
		AtMS:    t0,
		Payload: []byte("v1"),
	})
	if err != nil {
		t.Fatalf("leader Enqueue: %v", err)
	}
	cl, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "c1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("leader ClaimBatch: err=%v len=%d", err, len(cl.Items))
	}
	if err := leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash:       enqResp.ItemIDHash,
		LeaseToken:       cl.Items[0].LeaseToken,
		ClientID:         "c1",
		IdempotencyTTLMS: 60_000,
	}); err != nil {
		t.Fatalf("leader AckLease: %v", err)
	}

	// Replicate all leader WAL records up to this LSN onto follower.
	applyReplicated := func(dst *Table, lsn uint64, payload []byte) {
		if err := dst.AddReplicated(lsn, payload); err != nil {
			t.Fatalf("AddReplicated(%d): %v", lsn, err)
		}
		if err := dst.Commit(lsn); err != nil {
			t.Fatalf("Commit(%d): %v", lsn, err)
		}
		dst.SetPersistedCommitLSN(lsn)
	}
	appliedTo := uint64(0)
	for _, r := range leaderLog.RecordsAfter(0) {
		applyReplicated(follower, r.LSN, r.Payload)
		appliedTo = r.LSN
	}

	// 2. Follower runs maintenance + checkpoint using its +120s ahead clock (T=220s > expiry 160s!).
	if _, err := follower.PromoteDue(ctx, followerClk.NowMS()); err != nil {
		t.Fatalf("follower PromoteDue: %v", err)
	}
	if _, err := follower.Scavenge(ctx, queue.ScavengeReq{MaxItems: 16}); err != nil {
		t.Fatalf("follower Scavenge: %v", err)
	}
	ckptData, ok, err := follower.SpillAndCheckpoint(ctx, appliedTo)
	if err != nil || !ok || ckptData.CheckpointLSN != appliedTo {
		t.Fatalf("follower SpillAndCheckpoint: ok=%v lsn=%d want %d err=%v", ok, ckptData.CheckpointLSN, appliedTo, err)
	}
	if err := restored.RestoreFromCheckpoint(ckptData); err != nil {
		t.Fatalf("restored.RestoreFromCheckpoint: %v", err)
	}

	// 3. Leader advances to T=150s (< 160s expiry) and stages OpEnqueue(X, NowMS=150s).
	//    Apply the exact same WAL record to leader, follower, and restored.
	t150 := t0 + 50_000
	retryMut := Mutation{
		Op:         OpEnqueue,
		Pointer:    ptr,
		GroupID:    gid,
		ItemIDHash: enqResp.ItemIDHash,
		ItemID:     itemID,
		AtMS:       t150,
		NowMS:      t150,
		Payload:    []byte("dup-at-150s"),
	}
	payload150 := AppendMutation(nil, &retryMut)
	nextLSN := appliedTo + 1

	for name, tbl := range map[string]*Table{"leader": leader, "follower": follower, "restored": restored} {
		applyReplicated(tbl, nextLSN, payload150)
		if _, err := tbl.GetItem(ctx, enqResp.ItemIDHash); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("%s DIVERGED: duplicate at T=150s was accepted instead of rejected by seenRing (GetItem err=%v)", name, err)
		}
	}

	// 4. Leader advances to T=165s (> 160s expiry) and stages OpEnqueue(X, NowMS=165s).
	//    ALL THREE tables must accept identically!
	t165 := t0 + 65_000
	retryMut.AtMS = t165
	retryMut.NowMS = t165
	retryMut.Payload = []byte("fresh-at-165s")
	payload165 := AppendMutation(nil, &retryMut)
	nextLSN++

	for name, tbl := range map[string]*Table{"leader": leader, "follower": follower, "restored": restored} {
		applyReplicated(tbl, nextLSN, payload165)
		it, err := tbl.GetItem(ctx, enqResp.ItemIDHash)
		if err != nil {
			t.Fatalf("%s expected fresh enqueue at T=165s to succeed, got err=%v", name, err)
		}
		if !bytes.Equal(it.Payload, []byte("fresh-at-165s")) {
			t.Fatalf("%s payload=%q, want fresh-at-165s", name, it.Payload)
		}
	}
}

// ============================================================================
// 4. seenRing bounded eviction, Snapshot pruning, & MutateItemByID(Delete+TTL)
// ============================================================================

func TestSeenRing_BoundedEvictionAndMutateDeleteIdempotency(t *testing.T) {
	// 1. Direct unit test of deterministic oldest-bucket eviction and Snapshot pruning.
	r := newSeenRing()
	r.maxEntries = 4
	r.Add(coldqueue.ItemKeyFromUint64(1), 120, 60) // bucket 2
	r.Add(coldqueue.ItemKeyFromUint64(2), 125, 60) // bucket 2
	r.Add(coldqueue.ItemKeyFromUint64(3), 180, 60) // bucket 3
	r.Add(coldqueue.ItemKeyFromUint64(4), 240, 60) // bucket 4
	if r.Len() != 4 {
		t.Fatalf("Len = %d, want 4", r.Len())
	}
	// Adding 5th entry deterministically evicts oldest minute bucket (bucket 2: items 1 and 2).
	r.Add(coldqueue.ItemKeyFromUint64(5), 300, 60) // bucket 5
	if r.Contains(coldqueue.ItemKeyFromUint64(1), 60) || r.Contains(coldqueue.ItemKeyFromUint64(2), 60) {
		t.Fatalf("expected oldest bucket (items 1,2) evicted")
	}
	if !r.Contains(coldqueue.ItemKeyFromUint64(3), 60) || !r.Contains(coldqueue.ItemKeyFromUint64(4), 60) || !r.Contains(coldqueue.ItemKeyFromUint64(5), 60) {
		t.Fatalf("expected newer items 3,4,5 retained")
	}
	// Snapshot after replicated Prune(200) is lossless: bucket 3 (expSec=180,
	// mk=3 == 200/60) is still live in r.itemExp, so Snapshot preserves all 3
	// items (3, 4, 5) to prevent eviction divergence on restored replicas.
	r.Prune(200)
	snap, maxSec := r.Snapshot()
	if len(snap) != 3 || maxSec != 200 {
		t.Fatalf("Snapshot() after Prune(200) len = %d maxSec = %d, want 3, 200 (items 3,4,5)", len(snap), maxSec)
	}
	// Once maxSeenSec advances into minute bucket 4 (240s), Prune drops bucket 3.
	r.Prune(240)
	snap2, maxSec2 := r.Snapshot()
	if len(snap2) != 2 || maxSec2 != 240 {
		t.Fatalf("Snapshot() after Prune(240) len = %d maxSec = %d, want 2, 240 (items 4,5)", len(snap2), maxSec2)
	}
	// MaxSeenRingTTLMS must be 30 minutes.
	if MaxSeenRingTTLMS != 30*60*1000 {
		t.Fatalf("MaxSeenRingTTLMS = %d, want %d", MaxSeenRingTTLMS, 30*60*1000)
	}

	// 2. MutateItemByID(Delete=true, IdempotencyTTLMS) records ONLY when item existed.
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(1, 2, 3, 4, 1, 1)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	missingHash := queue.HashItemID([]byte("never-existed"))
	err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:       missingHash,
		Delete:           true,
		IdempotencyTTLMS: 60_000,
	})
	if !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("MutateItemByID(missing) err = %v, want ErrNotFound", err)
	}
	// Must NOT have poisoned seenRing!
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("never-existed"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Enqueue after ErrNotFound delete failed (seenRing poisoned!): %v", err)
	}

	// Now delete the existing item with IdempotencyTTLMS -> MUST record in seenRing!
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:       missingHash,
		Delete:           true,
		IdempotencyTTLMS: 60_000,
	}); err != nil {
		t.Fatalf("MutateItemByID(existing) err = %v", err)
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("never-existed"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("Enqueue after existing delete with TTL: err = %v, want ErrIdempotentDuplicate", err)
	}
}

func TestSeenRingCheckpointKeyOrder(t *testing.T) {
	entries := []seenRingEntry{
		{ItemIDHash: queue.ItemKey{0: 128}},
		{ItemIDHash: queue.ItemKey{7: 1}},
		{ItemIDHash: queue.ItemKey{8: 1}},
		{ItemIDHash: queue.ItemKey{15: 255}},
		{ItemIDHash: queue.ItemKey{8: 128}},
		{ItemIDHash: queue.ItemKey{}},
	}
	sortSeenRingEntries(entries)
	for i := 1; i < len(entries); i++ {
		if !entries[i-1].ItemIDHash.Less(entries[i].ItemIDHash) {
			t.Fatalf("out of order keys %x and %x", entries[i-1].ItemIDHash, entries[i].ItemIDHash)
		}
	}
}

func TestSeenRing_LastPrunedMinKeyFastPathAndResets(t *testing.T) {
	r := newSeenRing()
	k1 := coldqueue.ItemKeyFromUint64(1)
	k2 := coldqueue.ItemKeyFromUint64(2)
	k3 := coldqueue.ItemKeyFromUint64(3)

	// Add in minute 3 (nowSec=180, expSec=210 -> mk=3).
	r.Add(k1, 210, 180)
	if got := r.lastPrunedMinKey.Load(); got != 3 {
		t.Fatalf("lastPrunedMinKey after first Add = %d, want 3", got)
	}
	// Same-second / same-minute Prune fast-path keeps k1 intact and advances maxSeenSec.
	r.Prune(180)
	r.Prune(200)
	if !r.Contains(k1, 200) || r.Len() != 1 {
		t.Fatalf("k1 prematurely pruned at t=200")
	}
	if _, maxSec := r.Snapshot(); maxSec != 200 {
		t.Fatalf("maxSeenSec = %d, want 200", maxSec)
	}

	// Out-of-order Add into an earlier minute bucket (mk=2 < lastPrunedMinKey=3)
	// must clamp lastPrunedMinKey down so subsequent Prune(200) reclaims mk=2.
	r.Add(k2, 150, 140)
	if got := r.lastPrunedMinKey.Load(); got != 2 {
		t.Fatalf("lastPrunedMinKey after out-of-order Add = %d, want 2", got)
	}
	r.Prune(200)
	if r.Contains(k2, 140) {
		t.Fatal("out-of-order bucket mk=2 was not pruned by Prune(200)")
	}
	if !r.Contains(k1, 200) || r.lastPrunedMinKey.Load() != 3 {
		t.Fatalf("expected k1 retained and lastPrunedMinKey=3, got len=%d lastMK=%d", r.Len(), r.lastPrunedMinKey.Load())
	}

	// Restore resets lastPrunedMinKey to 0 so a restored expired bucket is pruned on next Prune.
	r2 := newSeenRing()
	r2.Restore([]seenRingEntry{
		{ItemIDHash: k2, ExpSec: 150}, // mk=2 (< 200/60=3)
		{ItemIDHash: k3, ExpSec: 250}, // mk=4
	}, 200)
	if got := r2.lastPrunedMinKey.Load(); got != 0 {
		t.Fatalf("lastPrunedMinKey after Restore = %d, want 0", got)
	}
	r2.Prune(200)
	if r2.Contains(k2, 140) || !r2.Contains(k3, 200) || r2.Len() != 1 {
		t.Fatalf("Prune(200) after Restore failed to drop stale mk=2: len=%d", r2.Len())
	}

	// Clear resets lastPrunedMinKey and maxSeenSecAtomic.
	r2.Clear()
	if r2.lastPrunedMinKey.Load() != 0 || r2.maxSeenSecAtomic.Load() != 0 || r2.nonEmpty.Load() {
		t.Fatalf("Clear did not reset atomic metadata: lastMK=%d maxSec=%d nonEmpty=%v",
			r2.lastPrunedMinKey.Load(), r2.maxSeenSecAtomic.Load(), r2.nonEmpty.Load())
	}
}
