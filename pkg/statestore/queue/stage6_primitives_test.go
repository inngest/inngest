package queue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

func makeScopedPtr(l1, l2, l3, l4 byte, bucketID, keyHash uint64) PointerKey {
	var sp ScopePath
	sp.L1[0] = l1
	sp.L2[0] = l2
	sp.L3[0] = l3
	sp.L4[0] = l4
	return PointerKey{
		Scope:    sp,
		BucketID: bucketID,
		KeyHash:  keyHash,
	}
}

func makeScopeID(b byte) [16]byte {
	var id [16]byte
	id[0] = b
	return id
}

// ============================================================================
// 1. Atomic 30-Min Pointer-Free seenRing Tests
// ============================================================================

func TestStage6_SeenRing_AckAndCommitLease_DuplicateAndExpiry(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(1, 2, 3, 4, 1, 10)
	gid1 := makeGroupIDWithTS(1000, 1)
	gid2 := makeGroupIDWithTS(1000, 2)
	gid3 := makeGroupIDWithTS(1000, 3)

	// 1. Enqueue item-1 and verify live duplicate returns ErrDuplicateItem + ExistingGroupID.
	resp1, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid1,
		AtMS:    clk.NowMS(),
		Payload: []byte("p1"),
	})
	if err != nil {
		t.Fatalf("Enqueue item-1: %v", err)
	}

	dupResp, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
		Payload: []byte("p1-dup"),
	})
	if !errors.Is(err, ErrDuplicateItem) {
		t.Fatalf("live duplicate err = %v, want ErrDuplicateItem", err)
	}
	if dupResp.ExistingGroupID != gid1 {
		t.Fatalf("live duplicate ExistingGroupID = %x, want %x", dupResp.ExistingGroupID, gid1)
	}

	// Claim item-1 and verify live duplicate while InProg ALSO returns ExistingGroupID.
	clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(clm.Items), err)
	}
	dupInProg, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
	})
	if !errors.Is(err, ErrDuplicateItem) || dupInProg.ExistingGroupID != gid1 {
		t.Fatalf("inProg live duplicate: err=%v existingGID=%x want %x", err, dupInProg.ExistingGroupID, gid1)
	}

	// 2. AckLease with 30-min IdempotencyTTLMS.
	const ttl30m = int64(30 * 60 * 1000)
	if err := tbl.AckLease(ctx, AckLeaseReq{
		ItemIDHash:       resp1.ItemIDHash,
		LeaseToken:       clm.Items[0].LeaseToken,
		IdempotencyTTLMS: ttl30m,
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}

	// Post-ack duplicate MUST return ErrIdempotentDuplicate with ZERO ExistingGroupID
	// and write 0 new WAL records (fast-fail pre-stage check).
	lsnBefore := log.LastLSN()
	idemResp, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
	})
	if !errors.Is(err, ErrIdempotentDuplicate) {
		t.Fatalf("post-ack duplicate err = %v, want ErrIdempotentDuplicate", err)
	}
	if idemResp.ExistingGroupID != ([16]byte{}) {
		t.Fatalf("post-ack duplicate ExistingGroupID = %x, want zero", idemResp.ExistingGroupID)
	}
	if log.LastLSN() != lsnBefore {
		t.Fatalf("post-ack duplicate wrote WAL record: before=%d after=%d", lsnBefore, log.LastLSN())
	}

	// 3. Test CommitLease inheriting AckLeaseReq.IdempotencyTTLMS atomically.
	resp2, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-2"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
		Payload: []byte("p2"),
	})
	if err != nil {
		t.Fatalf("Enqueue item-2: %v", err)
	}
	clm2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(clm2.Items) != 1 {
		t.Fatalf("ClaimBatch item-2: len=%d err=%v", len(clm2.Items), err)
	}
	_, err = tbl.CommitLease(ctx, CommitLeaseReq{
		Ack: AckLeaseReq{
			ItemIDHash:       resp2.ItemIDHash,
			LeaseToken:       clm2.Items[0].LeaseToken,
			IdempotencyTTLMS: 60_000, // 60s
		},
		Next: []EnqueueReq{{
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
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-2"),
		GroupID: gid3,
		AtMS:    clk.NowMS(),
	}); !errors.Is(err, ErrIdempotentDuplicate) {
		t.Fatalf("post-CommitLease duplicate err = %v, want ErrIdempotentDuplicate", err)
	}

	// 4. Advance clock by 61s -> item-2 expires and can be re-enqueued, while item-1 (30m) is still rejected!
	clk.Advance(61 * time.Second)
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-2"),
		GroupID: gid3,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("re-enqueue expired item-2 failed: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
	}); !errors.Is(err, ErrIdempotentDuplicate) {
		t.Fatalf("item-1 should still be in seenRing after 61s: err=%v", err)
	}

	// Advance past 30m -> item-1 expires and can be re-enqueued!
	clk.Advance(30 * time.Minute)
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-1"),
		GroupID: gid2,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("re-enqueue expired item-1 after 30m failed: %v", err)
	}
}

func TestStage6_SeenRing_CheckpointAndShardCrashRecovery(t *testing.T) {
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
	if _, err := sh1.Table().Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-ckpt"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
		Payload: []byte("v1"),
	}); err != nil {
		t.Fatalf("Enqueue item-ckpt: %v", err)
	}
	c1, err := sh1.Table().ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(c1.Items) != 1 {
		t.Fatalf("ClaimBatch item-ckpt: len=%d err=%v", len(c1.Items), err)
	}
	if err := sh1.Table().AckLease(ctx, AckLeaseReq{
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
	if _, err := sh1.Table().Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-wal"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
		Payload: []byte("v2"),
	}); err != nil {
		t.Fatalf("Enqueue item-wal: %v", err)
	}
	c2, err := sh1.Table().ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(c2.Items) != 1 {
		t.Fatalf("ClaimBatch item-wal: len=%d err=%v", len(c2.Items), err)
	}
	if err := sh1.Table().AckLease(ctx, AckLeaseReq{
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
		resp, err := sh2.Table().Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			GroupID: gid,
			AtMS:    clk.NowMS(),
		})
		if !errors.Is(err, ErrIdempotentDuplicate) {
			t.Fatalf("post-recovery Enqueue(%s) err = %v, want ErrIdempotentDuplicate", id, err)
		}
		if resp.ExistingGroupID != ([16]byte{}) {
			t.Fatalf("post-recovery Enqueue(%s) ExistingGroupID = %x, want zero", id, resp.ExistingGroupID)
		}
	}
}

// ============================================================================
// 2. Replicated scopePriority + PriorityHint + PauseScope / UnpauseScope
// ============================================================================

func TestStage6_ScopePriority_HierarchyPrecedenceDedupAndPause(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, obs := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptrA := makeScopedPtr(1, 2, 3, 4, 1, 100)
	ptrB := makeScopedPtr(1, 2, 3, 5, 1, 200) // same L1/L2/L3, different L4

	// Default priority = 100.
	if p := tbl.ResolvePriority(ptrA); p != DefaultScopePriority {
		t.Fatalf("default priority = %d, want %d", p, DefaultScopePriority)
	}

	// Hierarchy: Pointer > L4 > L3 > L2 > L1 > Default.
	if err := tbl.SetScopePriority(ctx, SetScopePriorityReq{Level: ScopeLevelL1, ScopeID: makeScopeID(1), Priority: 110, Explicit: true}); err != nil {
		t.Fatalf("set L1: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 110 {
		t.Fatalf("L1 priority = %d, want 110", p)
	}
	if err := tbl.SetScopePriority(ctx, SetScopePriorityReq{Level: ScopeLevelL2, ScopeID: makeScopeID(2), Priority: 120, Explicit: true}); err != nil {
		t.Fatalf("set L2: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 120 {
		t.Fatalf("L2 priority = %d, want 120", p)
	}
	if err := tbl.SetScopePriority(ctx, SetScopePriorityReq{Level: ScopeLevelL3, ScopeID: makeScopeID(3), Priority: 130, Explicit: true}); err != nil {
		t.Fatalf("set L3: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 130 {
		t.Fatalf("L3 priority = %d, want 130", p)
	}
	if err := tbl.SetScopePriority(ctx, SetScopePriorityReq{Level: ScopeLevelL4, ScopeID: makeScopeID(4), Priority: 140, Explicit: true}); err != nil {
		t.Fatalf("set L4: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 140 {
		t.Fatalf("L4 priority = %d, want 140", p)
	}
	if p := tbl.ResolvePriority(ptrB); p != 130 {
		t.Fatalf("ptrB should inherit L3=130, got %d", p)
	}
	if err := tbl.SetScopePriority(ctx, SetScopePriorityReq{Level: ScopeLevelPointer, Pointer: ptrA, Priority: 150, Explicit: true}); err != nil {
		t.Fatalf("set Pointer: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 150 {
		t.Fatalf("Pointer priority = %d, want 150", p)
	}
	// Clear Pointer override (Priority == 0) -> falls back to L4 (140).
	if err := tbl.SetScopePriority(ctx, SetScopePriorityReq{Level: ScopeLevelPointer, Pointer: ptrA, Priority: 0, Explicit: true}); err != nil {
		t.Fatalf("clear Pointer: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 140 {
		t.Fatalf("after clear Pointer, priority = %d, want 140", p)
	}

	// Pre-stage deduplication + Explicit precedence on EnqueueReq.PriorityHint!
	// ptrB currently has NO L4 entry (inherits L3=130).
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	r1, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer:      ptrB,
		ItemID:       []byte("b-1"),
		GroupID:      gid,
		AtMS:         clk.NowMS(),
		PriorityHint: 250,
	})
	if err != nil {
		t.Fatalf("Enqueue b-1: %v", err)
	}
	if p := tbl.ResolvePriority(ptrB); p != 250 {
		t.Fatalf("ptrB after first hint = %d, want 250", p)
	}
	// Inspect WAL record for r1: MUST have 2 mutations ([OpSetScopePriority, OpEnqueue]).
	recs := log.RecordsAfter(r1.LSN - 1)
	if len(recs) != 1 {
		t.Fatalf("expected 1 WAL record for r1, got %d", len(recs))
	}
	muts1, err := DecodeMutations(nil, recs[0].Payload)
	if err != nil || len(muts1) != 2 || muts1[0].Op != OpSetScopePriority || muts1[1].Op != OpEnqueue {
		t.Fatalf("r1 WAL muts = %+v, err=%v, want [OpSetScopePriority, OpEnqueue]", muts1, err)
	}

	// Second Enqueue with identical PriorityHint=250 MUST emit 0 extra WAL mutations!
	r2, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer:      ptrB,
		ItemID:       []byte("b-2"),
		GroupID:      gid,
		AtMS:         clk.NowMS(),
		PriorityHint: 250,
	})
	if err != nil {
		t.Fatalf("Enqueue b-2: %v", err)
	}
	recs2 := log.RecordsAfter(r2.LSN - 1)
	muts2, err := DecodeMutations(nil, recs2[0].Payload)
	if err != nil || len(muts2) != 1 || muts2[0].Op != OpEnqueue {
		t.Fatalf("deduplicated Enqueue WAL muts = %+v, err=%v, want ONLY [OpEnqueue]", muts2, err)
	}

	// Explicit override with Version=10 blocks lower/equal version PriorityHint (0 extra WAL mutations!).
	if err := tbl.SetScopePriority(ctx, SetScopePriorityReq{
		Level:    ScopeLevelL4,
		ScopeID:  makeScopeID(5),
		Priority: 500,
		Version:  10,
		Explicit: true,
	}); err != nil {
		t.Fatalf("explicit SetScopePriority: %v", err)
	}
	r3, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer:         ptrB,
		ItemID:          []byte("b-3"),
		GroupID:         gid,
		AtMS:            clk.NowMS(),
		PriorityHint:    300,
		PriorityVersion: 10, // equal to explicit version -> superseded!
	})
	if err != nil {
		t.Fatalf("Enqueue b-3: %v", err)
	}
	if p := tbl.ResolvePriority(ptrB); p != 500 {
		t.Fatalf("explicit priority should remain 500, got %d", p)
	}
	muts3, err := DecodeMutations(nil, log.RecordsAfter(r3.LSN-1)[0].Payload)
	if err != nil || len(muts3) != 1 || muts3[0].Op != OpEnqueue {
		t.Fatalf("superseded hint should emit 0 extra WAL muts, got %+v", muts3)
	}

	// Higher PriorityVersion (11 > 10) supersedes explicit override!
	r4, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer:         ptrB,
		ItemID:          []byte("b-4"),
		GroupID:         gid,
		AtMS:            clk.NowMS(),
		PriorityHint:    350,
		PriorityVersion: 11,
	})
	if err != nil {
		t.Fatalf("Enqueue b-4: %v", err)
	}
	if p := tbl.ResolvePriority(ptrB); p != 350 {
		t.Fatalf("higher version hint should set 350, got %d", p)
	}
	muts4, err := DecodeMutations(nil, log.RecordsAfter(r4.LSN-1)[0].Payload)
	if err != nil || len(muts4) != 2 {
		t.Fatalf("higher version hint should piggyback OpSetScopePriority, got %d muts", len(muts4))
	}

	// PauseScope / UnpauseScope: enqueue on ptrA so both ptrA & ptrB are ready.
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("a-1"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Enqueue a-1: %v", err)
	}
	if ready := tbl.ReadyPointers(); len(ready) != 2 {
		t.Fatalf("ReadyPointers before pause = %d, want 2", len(ready))
	}

	// Pause L4 of ptrA -> emits ReadyEventParked for ptrA, ptrB remains ready!
	obs.Drain()
	if err := tbl.PauseScope(ctx, PauseScopeReq{Level: ScopeLevelL4, ScopeID: makeScopeID(4)}); err != nil {
		t.Fatalf("PauseScope L4: %v", err)
	}
	if !tbl.IsScopePaused(ScopeLevelL4, makeScopeID(4)) {
		t.Fatalf("IsScopePaused(L4, 4) = false, want true")
	}
	evs := obs.Drain()
	if len(evs) != 1 || evs[0].Kind != ReadyEventParked || evs[0].Pointer != ptrA {
		t.Fatalf("PauseScope events = %+v, want 1 ReadyEventParked for ptrA", evs)
	}
	if ready := tbl.ReadyPointers(); len(ready) != 1 || ready[0].Pointer != ptrB {
		t.Fatalf("ReadyPointers after L4 pause = %+v, want only ptrB", ready)
	}
	// Watchdog must NOT flag paused pointers as violations.
	if viols := tbl.VerifyWatchdogInvariants(clk.NowMS()); len(viols) != 0 {
		t.Fatalf("VerifyWatchdogInvariants flagged paused pointer: %+v", viols)
	}

	// Enqueuing a new item on paused ptrA MUST NOT emit ReadyEventReady!
	obs.Drain()
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("a-2"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Enqueue a-2 on paused scope: %v", err)
	}
	if evs := obs.Drain(); len(evs) != 0 {
		t.Fatalf("Enqueue on paused scope emitted events: %+v", evs)
	}

	// Also pause ancestor L1 -> ptrB becomes paused too!
	if err := tbl.PauseScope(ctx, PauseScopeReq{Level: ScopeLevelL1, ScopeID: makeScopeID(1)}); err != nil {
		t.Fatalf("PauseScope L1: %v", err)
	}
	if ready := tbl.ReadyPointers(); len(ready) != 0 {
		t.Fatalf("ReadyPointers after L1 pause = %d, want 0", len(ready))
	}

	// Unpause L4 while L1 is STILL paused -> ptrA must stay suppressed!
	obs.Drain()
	if err := tbl.UnpauseScope(ctx, PauseScopeReq{Level: ScopeLevelL4, ScopeID: makeScopeID(4)}); err != nil {
		t.Fatalf("UnpauseScope L4: %v", err)
	}
	if evs := obs.Drain(); len(evs) != 0 {
		t.Fatalf("UnpauseScope L4 while L1 paused should emit 0 events, got %+v", evs)
	}

	// Checkpoint & Restore while L1 is paused: priorities + paused state MUST survive!
	tbl.SetPersistedCommitLSN(log.LastLSN())
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	tbl2, _, _, _, obs2 := newTestTable(t)
	defer func() { _ = tbl2.Close() }()
	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	if !tbl2.IsScopePaused(ScopeLevelL1, makeScopeID(1)) {
		t.Fatalf("restored table lost L1 pause")
	}
	if p := tbl2.ResolvePriority(ptrA); p != 140 {
		t.Fatalf("restored ptrA priority = %d, want 140", p)
	}
	if p := tbl2.ResolvePriority(ptrB); p != 350 {
		t.Fatalf("restored ptrB priority = %d, want 350", p)
	}
	if ready := tbl2.ReadyPointers(); len(ready) != 0 {
		t.Fatalf("restored table should have 0 ready pointers while L1 paused, got %d", len(ready))
	}

	// Unpause L1 on restored table -> re-emits ReadyEventReady for both ptrA and ptrB!
	obs2.Drain()
	if err := tbl2.UnpauseScope(ctx, PauseScopeReq{Level: ScopeLevelL1, ScopeID: makeScopeID(1)}); err != nil {
		t.Fatalf("UnpauseScope L1 on restored table: %v", err)
	}
	if evs := obs2.Drain(); len(evs) != 2 {
		t.Fatalf("UnpauseScope L1 emitted %d events, want 2 (%+v)", len(evs), evs)
	}
	readyAfter := tbl2.ReadyPointers()
	if len(readyAfter) != 2 {
		t.Fatalf("ReadyPointers after L1 unpause = %d, want 2", len(readyAfter))
	}
	prioByPtr := make(map[PointerKey]uint16)
	for _, ev := range readyAfter {
		prioByPtr[ev.Pointer] = ev.Priority
	}
	if prioByPtr[ptrA] != 140 || prioByPtr[ptrB] != 350 {
		t.Fatalf("ReadyPointers priorities = %+v, want ptrA=140 ptrB=350", prioByPtr)
	}
}

// ============================================================================
// 3. GetItem across HeadWindow, l0Wheel, InProg, and Cold
// ============================================================================

func TestStage6_GetItem_AllTiers(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
	})
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(1, 2, 3, 4, 1, 7)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Missing item -> ErrNotFound.
	if _, err := tbl.GetItem(ctx, HashItemID([]byte("missing"))); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetItem(missing) err = %v, want ErrNotFound", err)
	}

	// Enqueue 4 immediate items so items 3 & 4 spill to Cold (K_hot=2).
	var hashes [4]uint64
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("imm-%d", i)
		r, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer:        ptr,
			ItemID:         []byte(id),
			GroupID:        gid,
			AtMS:           now + int64(i*10),
			Flags:          uint16(10 + i),
			ConstraintKeys: []byte(fmt.Sprintf("ck-%d", i)),
			Payload:        []byte(fmt.Sprintf("payload-%d", i)),
		})
		if err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
		hashes[i] = r.ItemIDHash
	}
	// Enqueue 1 L0 item (at now + 20s).
	l0Resp, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("l0-item"),
		GroupID: gid,
		AtMS:    now + 20_000,
		Flags:   77,
		Payload: []byte("l0-payload"),
	})
	if err != nil {
		t.Fatalf("Enqueue l0-item: %v", err)
	}

	// Spill tail to cold via SpillAndCheckpoint.
	tbl.SetPersistedCommitLSN(log.LastLSN())
	if _, _, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}

	// Claim imm-0 so it moves to InProg.
	clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  15_000,
		ClientID:    "worker-1",
		Provisional: true,
	})
	if err != nil || len(clm.Items) != 1 || clm.Items[0].ItemIDHash != hashes[0] {
		t.Fatalf("ClaimBatch: items=%+v err=%v", clm.Items, err)
	}

	// Check InProg item.
	gotInProg, err := tbl.GetItem(ctx, hashes[0])
	if err != nil {
		t.Fatalf("GetItem(InProg): %v", err)
	}
	if gotInProg.Location != ItemLocInProg || !gotInProg.InProgress || !gotInProg.Provisional ||
		gotInProg.LeaseToken != clm.Items[0].LeaseToken || gotInProg.ClientID != "worker-1" ||
		!bytes.Equal(gotInProg.Payload, []byte("payload-0")) {
		t.Fatalf("GetItem(InProg) unexpected: %+v", gotInProg)
	}

	// Check Hot item (imm-1).
	gotHot, err := tbl.GetItem(ctx, hashes[1])
	if err != nil {
		t.Fatalf("GetItem(Hot): %v", err)
	}
	if gotHot.Location != ItemLocHot || gotHot.InProgress || gotHot.Flags != 11 ||
		!bytes.Equal(gotHot.ItemID, []byte("imm-1")) ||
		!bytes.Equal(gotHot.ConstraintKeys, []byte("ck-1")) ||
		!bytes.Equal(gotHot.Payload, []byte("payload-1")) {
		t.Fatalf("GetItem(Hot) unexpected: %+v", gotHot)
	}

	// Check L0 item.
	gotL0, err := tbl.GetItem(ctx, l0Resp.ItemIDHash)
	if err != nil {
		t.Fatalf("GetItem(L0): %v", err)
	}
	if gotL0.Location != ItemLocL0 || gotL0.AtMS != now+20_000 || gotL0.Flags != 77 ||
		!bytes.Equal(gotL0.Payload, []byte("l0-payload")) {
		t.Fatalf("GetItem(L0) unexpected: %+v", gotL0)
	}

	// Check Cold item (imm-3, spilled past K_hot=2).
	gotCold, err := tbl.GetItem(ctx, hashes[3])
	if err != nil {
		t.Fatalf("GetItem(Cold): %v", err)
	}
	if gotCold.Location != ItemLocCold || gotCold.Flags != 13 ||
		!bytes.Equal(gotCold.ItemID, []byte("imm-3")) ||
		!bytes.Equal(gotCold.ConstraintKeys, []byte("ck-3")) ||
		!bytes.Equal(gotCold.Payload, []byte("payload-3")) {
		t.Fatalf("GetItem(Cold) unexpected: %+v", gotCold)
	}

	// Cancel cold item -> GetItem must return ErrNotFound!
	if err := tbl.CancelItem(ctx, CancelItemReq{Pointer: ptr, ItemIDHash: hashes[3], GroupID: gid}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	if _, err := tbl.GetItem(ctx, hashes[3]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetItem(canceled cold) err = %v, want ErrNotFound", err)
	}
}

// ============================================================================
// 4. Non-Destructive PeekPointer, ScopeStats, and ReadyPointers
// ============================================================================

func TestStage6_PeekPointer_ScopeStats_ReadyPointers(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
	})
	defer func() { _ = tbl.Close() }()

	now := clk.NowMS()
	ptr1 := makeScopedPtr(1, 2, 3, 4, 1, 10)
	ptr2 := makeScopedPtr(1, 2, 3, 5, 1, 20)
	gid := makeGroupIDWithTS(now, 1)

	// Enqueue 4 immediate items on ptr1 (at now+0, now+100, now+200, now+300) + 1 L0 item (now+20s).
	for i := 0; i < 4; i++ {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr1,
			ItemID:  []byte(fmt.Sprintf("p1-imm-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*100),
			Payload: []byte(fmt.Sprintf("pl-%d", i)),
		}); err != nil {
			t.Fatalf("Enqueue p1-imm-%d: %v", i, err)
		}
	}
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr1,
		ItemID:  []byte("p1-l0"),
		GroupID: gid,
		AtMS:    now + 20_000,
		Payload: []byte("pl-l0"),
	}); err != nil {
		t.Fatalf("Enqueue p1-l0: %v", err)
	}

	// Spill tail of ptr1 to Cold so ptr1 spans Hot + L0 + Cold!
	tbl.SetPersistedCommitLSN(log.LastLSN())
	if _, _, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}

	// Verify PeekPointer merges Hot + Cold + L0 in exact ascending (AtMS, ItemIDHash) order, non-destructively!
	statsBefore := tbl.Stats()
	allPeek, err := tbl.PeekPointer(ctx, PeekPointerReq{
		Pointer:  ptr1,
		MaxItems: 10,
	})
	if err != nil {
		t.Fatalf("PeekPointer(all): %v", err)
	}
	if len(allPeek) != 5 {
		t.Fatalf("PeekPointer(all) len = %d, want 5", len(allPeek))
	}
	wantAt := []int64{now, now + 100, now + 200, now + 300, now + 20_000}
	for i, w := range wantAt {
		if allPeek[i].AtMS != w {
			t.Fatalf("PeekPointer[%d].AtMS = %d, want %d", i, allPeek[i].AtMS, w)
		}
	}
	// Non-destructive check.
	statsAfter := tbl.Stats()
	if statsBefore.BacklogSize != statsAfter.BacklogSize ||
		statsBefore.HotItemCount != statsAfter.HotItemCount ||
		statsBefore.L0ItemCount != statsAfter.L0ItemCount ||
		statsBefore.ColdItemCount != statsAfter.ColdItemCount {
		t.Fatalf("PeekPointer mutated stats: before=%+v after=%+v", statsBefore, statsAfter)
	}

	// Test [FromMS, UntilMS] filtering + MaxItems cap.
	rangePeek, err := tbl.PeekPointer(ctx, PeekPointerReq{
		Pointer:  ptr1,
		FromMS:   now + 100,
		UntilMS:  now + 300,
		MaxItems: 2,
	})
	if err != nil {
		t.Fatalf("PeekPointer(range): %v", err)
	}
	if len(rangePeek) != 2 || rangePeek[0].AtMS != now+100 || rangePeek[1].AtMS != now+200 {
		t.Fatalf("PeekPointer(range) = %+v, want [now+100, now+200]", rangePeek)
	}

	// Claim 1 item on ptr1 -> InProg, and enqueue 2 items on ptr2 then park ptr2!
	clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr1, MaxItems: 1})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("ClaimBatch ptr1: len=%d err=%v", len(clm.Items), err)
	}
	for i := 0; i < 2; i++ {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte(fmt.Sprintf("p2-%d", i)),
			GroupID: gid,
			AtMS:    now,
		}); err != nil {
			t.Fatalf("Enqueue p2-%d: %v", i, err)
		}
	}
	if err := tbl.ParkBucket(ctx, ParkBucketReq{Pointer: ptr2, TTLMS: 3000}); err != nil {
		t.Fatalf("ParkBucket ptr2: %v", err)
	}

	// ScopeStats at L4 (ptr1 only): 1 inProg, 1 L0 future, 2 cold, 1 future-hot (now+100 > now), 0 parked, 1 pointer.
	stL4 := tbl.ScopeStats(ptr1.Scope, ScopeLevelL4)
	if stL4.PointerCount != 1 || stL4.InProgCount != 1 || stL4.ParkedCount != 0 ||
		stL4.ReadyCount+stL4.FutureCount+stL4.ColdCount != 4 {
		t.Fatalf("ScopeStats(L4 ptr1) = %+v", stL4)
	}

	// ScopeStats at L3 (covers BOTH ptr1 and ptr2): 2 pointers, 1 parked pointer, 1 inProg, 2 ready (ptr2) + 4 remaining on ptr1.
	stL3 := tbl.ScopeStats(ptr1.Scope, ScopeLevelL3)
	if stL3.PointerCount != 2 || stL3.ParkedCount != 1 || stL3.InProgCount != 1 ||
		stL3.ReadyCount+stL3.FutureCount+stL3.ColdCount != 6 {
		t.Fatalf("ScopeStats(L3) = %+v", stL3)
	}

	// ReadyPointers MUST include ptr1 (unparked) and EXCLUDE ptr2 (parked)!
	ready := tbl.ReadyPointers()
	if len(ready) != 1 || ready[0].Pointer != ptr1 || ready[0].Count != 4 || ready[0].Priority != DefaultScopePriority {
		t.Fatalf("ReadyPointers = %+v, want only ptr1 with count=4 prio=100", ready)
	}
}

// ============================================================================
// 5. Unleased MutateItemByID across Hot, L0, Cold, InProg + WAL Replay
// ============================================================================

func TestStage6_MutateItemByID_AllTiersAndReplay(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
	})
	defer func() { _ = tbl.Close() }()

	now := clk.NowMS()
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 55)
	gid := makeGroupIDWithTS(now, 1)

	// Missing item -> ErrNotFound.
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash: HashItemID([]byte("nope")),
		Delete:     true,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("MutateItemByID(missing) err = %v, want ErrNotFound", err)
	}

	// 1. Hot item: bump attempt via Claim+Requeue, then MutateItemByID(SetAtMS->L0, ResetAttempt, ReplacePayload).
	rHot, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("m-hot"),
		GroupID: gid,
		AtMS:    now,
		Payload: []byte("hot-old"),
	})
	if err != nil {
		t.Fatalf("Enqueue m-hot: %v", err)
	}
	cHot, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(cHot.Items) != 1 {
		t.Fatalf("ClaimBatch m-hot: %v", err)
	}
	if err := tbl.Requeue(ctx, RequeueReq{
		ItemIDHash: rHot.ItemIDHash,
		LeaseToken: cHot.Items[0].LeaseToken,
		NewAtMS:    now,
	}); err != nil {
		t.Fatalf("Requeue m-hot: %v", err)
	}
	if it, err := tbl.GetItem(ctx, rHot.ItemIDHash); err != nil || it.Attempt != 1 {
		t.Fatalf("m-hot before mutate: it=%+v err=%v", it, err)
	}

	// Mutate m-hot: push to L0 (now+25s) and reset attempt to 0!
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:   rHot.ItemIDHash,
		HasAtMS:      true,
		NewAtMS:      now + 25_000,
		ResetAttempt: true,
	}); err != nil {
		t.Fatalf("MutateItemByID(hot->L0): %v", err)
	}
	itHotMoved, err := tbl.GetItem(ctx, rHot.ItemIDHash)
	if err != nil {
		t.Fatalf("GetItem(m-hot after mutate): %v", err)
	}
	if itHotMoved.Location != ItemLocL0 || itHotMoved.AtMS != now+25_000 || itHotMoved.Attempt != 0 ||
		!bytes.Equal(itHotMoved.Payload, []byte("hot-old")) {
		t.Fatalf("m-hot after mutate = %+v", itHotMoved)
	}

	// 2. L0 item -> promote back to Hot via MutateItemByID(NewAtMS = now).
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash: rHot.ItemIDHash,
		HasAtMS:    true,
		NewAtMS:    now,
	}); err != nil {
		t.Fatalf("MutateItemByID(L0->hot): %v", err)
	}
	itBackHot, err := tbl.GetItem(ctx, rHot.ItemIDHash)
	if err != nil {
		t.Fatalf("GetItem(back-in-hot): %v", err)
	}
	if itBackHot.Location != ItemLocHot || itBackHot.AtMS != now ||
		!bytes.Equal(itBackHot.Payload, []byte("hot-old")) {
		t.Fatalf("m-hot back in hot = %+v", itBackHot)
	}

	// 3. InProg item: replace payload via leased Requeue, in-place ResetAttempt, then reschedule with HasAtMS!
	cHot2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(cHot2.Items) != 1 {
		t.Fatalf("ClaimBatch m-hot 2: %v", err)
	}
	// Requeue once with ReplacePayload to get Attempt=1, then claim again so InProg has Attempt=1.
	if err := tbl.Requeue(ctx, RequeueReq{
		ItemIDHash:     rHot.ItemIDHash,
		LeaseToken:     cHot2.Items[0].LeaseToken,
		NewAtMS:        now,
		ReplacePayload: true,
		Payload:        []byte("inprog-updated"),
	}); err != nil {
		t.Fatalf("Requeue m-hot 2: %v", err)
	}
	cHot3, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(cHot3.Items) != 1 || cHot3.Items[0].Attempt != 1 {
		t.Fatalf("ClaimBatch m-hot 3: items=%+v err=%v", cHot3.Items, err)
	}
	// In-place ResetAttempt while InProg (no HasAtMS).
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:   rHot.ItemIDHash,
		ResetAttempt: true,
	}); err != nil {
		t.Fatalf("MutateItemByID(InProg in-place): %v", err)
	}
	itIP, err := tbl.GetItem(ctx, rHot.ItemIDHash)
	if err != nil || itIP.Location != ItemLocInProg || !itIP.InProgress ||
		itIP.Attempt != 0 || !bytes.Equal(itIP.Payload, []byte("inprog-updated")) {
		t.Fatalf("InProg after in-place mutate: it=%+v err=%v", itIP, err)
	}
	// Reschedule InProg item with HasAtMS!
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash: rHot.ItemIDHash,
		HasAtMS:    true,
		NewAtMS:    now + 50,
	}); err != nil {
		t.Fatalf("MutateItemByID(InProg reschedule): %v", err)
	}
	itResched, err := tbl.GetItem(ctx, rHot.ItemIDHash)
	if err != nil || itResched.Location != ItemLocHot || itResched.InProgress || itResched.AtMS != now+50 {
		t.Fatalf("InProg after reschedule: it=%+v err=%v", itResched, err)
	}
	// Delete m-hot cleanly.
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{ItemIDHash: rHot.ItemIDHash, Delete: true}); err != nil {
		t.Fatalf("MutateItemByID(delete hot): %v", err)
	}
	if _, err := tbl.GetItem(ctx, rHot.ItemIDHash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted hot item still found: err=%v", err)
	}

	// 4. Cold item: spill items to cold, mutate one (SetAtMS) and delete another!
	var coldHashes [4]uint64
	for i := 0; i < 4; i++ {
		r, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("m-cold-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*100),
			Payload: []byte(fmt.Sprintf("cold-orig-%d", i)),
		})
		if err != nil {
			t.Fatalf("Enqueue m-cold-%d: %v", i, err)
		}
		coldHashes[i] = r.ItemIDHash
	}
	tbl.SetPersistedCommitLSN(log.LastLSN())
	if _, _, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}
	// Verify m-cold-2 and m-cold-3 are in Cold.
	if it2, err := tbl.GetItem(ctx, coldHashes[2]); err != nil || it2.Location != ItemLocCold {
		t.Fatalf("expected m-cold-2 in Cold: it=%+v err=%v", it2, err)
	}
	if it3, err := tbl.GetItem(ctx, coldHashes[3]); err != nil || it3.Location != ItemLocCold {
		t.Fatalf("expected m-cold-3 in Cold: it=%+v err=%v", it3, err)
	}

	// Mutate cold item m-cold-2: move AtMS to now-10 (earliest!) while preserving payload.
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash: coldHashes[2],
		HasAtMS:    true,
		NewAtMS:    now - 10,
	}); err != nil {
		t.Fatalf("MutateItemByID(cold mutate): %v", err)
	}
	// Delete cold item m-cold-3.
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash: coldHashes[3],
		Delete:     true,
	}); err != nil {
		t.Fatalf("MutateItemByID(cold delete): %v", err)
	}

	// Advance clock and claim ALL remaining items -> MUST get m-cold-2, m-cold-0, m-cold-1,
	// and NEVER the stale cold copy of m-cold-2 or deleted m-cold-3!
	clk.Advance(1 * time.Second)
	var claimedIDs []string
	var claimedPayloads []string
	for {
		c, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 10})
		if err != nil {
			t.Fatalf("ClaimBatch drain: %v", err)
		}
		if len(c.Items) == 0 {
			break
		}
		for _, it := range c.Items {
			claimedIDs = append(claimedIDs, string(it.ItemID))
			claimedPayloads = append(claimedPayloads, string(it.Payload))
			if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease drain: %v", err)
			}
		}
	}
	wantIDs := []string{"m-cold-2", "m-cold-0", "m-cold-1"}
	wantPLs := []string{"cold-orig-2", "cold-orig-0", "cold-orig-1"}
	if len(claimedIDs) != len(wantIDs) {
		t.Fatalf("claimedIDs = %v, want %v", claimedIDs, wantIDs)
	}
	for i := range wantIDs {
		if claimedIDs[i] != wantIDs[i] || claimedPayloads[i] != wantPLs[i] {
			t.Fatalf("claimed[%d] = (%s, %s), want (%s, %s)", i, claimedIDs[i], claimedPayloads[i], wantIDs[i], wantPLs[i])
		}
	}

	// Verify exact resource conservation (0 leaks!).
	st := tbl.Stats()
	if st.BacklogSize != 0 || st.InProgCount != 0 || st.HotItemCount != 0 || st.L0ItemCount != 0 ||
		st.ColdItemCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("conservation failed after MutateItemByID drain: %+v", st)
	}

	// 5. Verify 100% deterministic WAL replay from LSN 0 produces identical empty conserved state!
	replayTbl, _, _, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
	})
	defer func() { _ = replayTbl.Close() }()
	for _, rec := range log.RecordsAfter(0) {
		if err := replayTbl.AddReplicated(rec.LSN, rec.Payload); err != nil {
			t.Fatalf("replay AddReplicated(%d): %v", rec.LSN, err)
		}
		if err := replayTbl.Commit(rec.LSN); err != nil {
			t.Fatalf("replay Commit(%d): %v", rec.LSN, err)
		}
		replayTbl.SetPersistedCommitLSN(rec.LSN)
	}
	rst := replayTbl.Stats()
	if rst.BacklogSize != 0 || rst.InProgCount != 0 || rst.HotItemCount != 0 || rst.L0ItemCount != 0 ||
		rst.ColdItemCount != 0 || rst.AllocatedHotChunks != 0 {
		t.Fatalf("WAL replay conservation failed: %+v", rst)
	}
}

func TestStage6_SeenRing_TTLClampAndMinuteBucketPruning(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(1, 1, 1, 1, 1, 1)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	// Ack with TTL = 1 hour -> MUST be clamped to MaxSeenRingTTLMS (30 minutes).
	r1, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptr, ItemID: []byte("clamp-1"), GroupID: gid, AtMS: clk.NowMS()})
	if err != nil {
		t.Fatalf("Enqueue clamp-1: %v", err)
	}
	c1, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(c1.Items) != 1 {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if err := tbl.AckLease(ctx, AckLeaseReq{
		ItemIDHash:       r1.ItemIDHash,
		LeaseToken:       c1.Items[0].LeaseToken,
		IdempotencyTTLMS: 2 * MaxSeenRingTTLMS,
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}

	// Still rejected at 29m59s.
	clk.Advance(29*time.Minute + 59*time.Second)
	if _, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptr, ItemID: []byte("clamp-1"), GroupID: gid, AtMS: clk.NowMS()}); !errors.Is(err, ErrIdempotentDuplicate) {
		t.Fatalf("at 29m59s err = %v, want ErrIdempotentDuplicate", err)
	}

	// Expired at 30m02s (clamped to 30m, NOT 1h!).
	clk.Advance(3 * time.Second)
	if _, err := tbl.Enqueue(ctx, EnqueueReq{Pointer: ptr, ItemID: []byte("clamp-1"), GroupID: gid, AtMS: clk.NowMS()}); err != nil {
		t.Fatalf("after 30m clamp expiry re-enqueue failed: %v", err)
	}

	// Verify minute-bucket pruning removes expired buckets cleanly.
	clk.Advance(2 * time.Minute)
	tbl.seenRing.Prune(msToSec(clk.NowMS()))
	if n := tbl.seenRing.Len(); n != 0 {
		t.Fatalf("seenRing.Len() after Prune = %d, want 0", n)
	}
}

type countingInspectionColdStore struct {
	*fakeColdQueueStore
	readItemCalls atomic.Int64
	peekFIFOCalls atomic.Int64
}

func (c *countingInspectionColdStore) ReadItemAt(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, itemIDHash uint64, enqueueLSN uint64, mutLSN uint64, atMS int64, hint coldqueue.ColdLocHint) (coldqueue.ColdItem, bool, error) {
	c.readItemCalls.Add(1)
	return c.fakeColdQueueStore.ReadItemAt(ctx, vshard, ptr, itemIDHash, enqueueLSN, mutLSN, atMS, hint)
}

func (c *countingInspectionColdStore) PeekFIFO(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID,
	fromMS, untilMS int64, maxItems int, isCanceled func(item coldqueue.ColdItem) bool) ([]coldqueue.ColdItem, error) {
	c.peekFIFOCalls.Add(1)
	return c.fakeColdQueueStore.PeekFIFO(ctx, vshard, ptr, lane, fromMS, untilMS, maxItems, isCanceled)
}

func TestStage6_ColdInspection_MockInterfaceAndConcurrency(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	log := NewLocalLog()
	coldMock := &countingInspectionColdStore{fakeColdQueueStore: newFakeColdQueueStore()}

	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		Cold:    coldMock,
		MaxKHot: 2,
		MinKHot: 2,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() {
		_ = tbl.Close()
		_ = coldMock.Close()
	}()

	now := clk.NowMS()
	ptr := makeScopedPtr(7, 8, 9, 10, 1, 42)
	gid := makeGroupIDWithTS(now, 1)

	var hashes [5]uint64
	for i := 0; i < 5; i++ {
		r, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("ci-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*10),
			Payload: []byte(fmt.Sprintf("val-%d", i)),
		})
		if err != nil {
			t.Fatalf("Enqueue ci-%d: %v", i, err)
		}
		hashes[i] = r.ItemIDHash
	}
	tbl.SetPersistedCommitLSN(log.LastLSN())
	if _, _, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}

	// Verify GetItem invokes coldInspectionStore.ReadItemAt on a cold item.
	got, err := tbl.GetItem(ctx, hashes[4])
	if err != nil || got.Location != ItemLocCold || !bytes.Equal(got.Payload, []byte("val-4")) {
		t.Fatalf("GetItem(cold): got=%+v err=%v", got, err)
	}
	if coldMock.readItemCalls.Load() != 1 {
		t.Fatalf("readItemCalls = %d, want 1", coldMock.readItemCalls.Load())
	}

	// Verify PeekPointer invokes PeekFIFO on both LanePriority and LaneNormal.
	peeked, err := tbl.PeekPointer(ctx, PeekPointerReq{Pointer: ptr, MaxItems: 10})
	if err != nil || len(peeked) != 5 {
		t.Fatalf("PeekPointer: len=%d err=%v", len(peeked), err)
	}
	if coldMock.peekFIFOCalls.Load() != 2 {
		t.Fatalf("peekFIFOCalls = %d, want 2 (LanePriority + LaneNormal)", coldMock.peekFIFOCalls.Load())
	}

	// Concurrent reads + scope controls + mutations under -race -tags lockrank!
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			_, _ = tbl.GetItem(ctx, hashes[i%5])
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			_, _ = tbl.PeekPointer(ctx, PeekPointerReq{Pointer: ptr, MaxItems: 5})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			_ = tbl.ScopeStats(ptr.Scope, ScopeLevelL1)
			_ = tbl.ReadyPointers()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_ = tbl.SetScopePriority(ctx, SetScopePriorityReq{
				Level:    ScopeLevelL4,
				ScopeID:  ptr.Scope.L4,
				Priority: uint16(100 + i),
				Version:  uint64(i + 1),
				Explicit: true,
			})
			_ = tbl.MutateItemByID(ctx, MutateItemByIDReq{
				ItemIDHash: hashes[0],
				HasAtMS:    true,
				NewAtMS:    now + int64(i),
			})
		}
	}()
	wg.Wait()
}
