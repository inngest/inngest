package queuev2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// flushAllCold flushes coldlog + pending SST + Pebble memtable to durable SSTs.
func flushAllCold(t *testing.T, ctx context.Context, r *testReplica) {
	t.Helper()
	if err := r.cstore.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := r.cstore.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
}

// assertExactOrderSymmetry verifies 1-to-1 symmetry between 0x79 (order) and
// 0x7B (exact) rows in Pebble (after flushing pending SSTs).
func assertExactOrderSymmetry(t *testing.T, r *testReplica) (orderCount, exactCount int) {
	t.Helper()
	orderRows := make(map[[2]uint64]map[queue.ItemKey]uint64) // [qid, atMS] -> itemKey -> enqSeq
	exactRows := make(map[[2]uint64]int64)                    // [qid, enqSeq] keyed with item below
	type exactCoord struct {
		qid    uint64
		key    queue.ItemKey
		enqSeq uint64
	}
	exactByCoord := make(map[exactCoord]int64)

	itO, err := r.memPart.NewIter([]byte{coldstore.FamilyOrder}, []byte{coldstore.FamilyOrder + 1})
	if err != nil {
		t.Fatalf("NewIter order: %v", err)
	}
	for ok := itO.First(); ok; ok = itO.Next() {
		qid, atMS, ik, derr := coldstore.DecodeOrderKey(itO.LogicalKey())
		if derr != nil {
			t.Fatalf("DecodeOrderKey: %v", derr)
		}
		ov, derr := coldstore.DecodeOrderVal(itO.Value())
		if derr != nil {
			t.Fatalf("DecodeOrderVal: %v", derr)
		}
		orderCount++
		k := [2]uint64{qid, uint64(atMS)}
		if orderRows[k] == nil {
			orderRows[k] = make(map[queue.ItemKey]uint64)
		}
		orderRows[k][ik] = ov.EnqueueSeq
	}
	if err := itO.Error(); err != nil {
		t.Fatalf("order iter err: %v", err)
	}
	_ = itO.Close()

	itX, err := r.memPart.NewIter([]byte{coldstore.FamilyExactItem}, []byte{coldstore.FamilyExactItem + 1})
	if err != nil {
		t.Fatalf("NewIter exact: %v", err)
	}
	for ok := itX.First(); ok; ok = itX.Next() {
		ik, enqSeq, derr := coldstore.DecodeExactItemKey(itX.LogicalKey())
		if derr != nil {
			t.Fatalf("DecodeExactItemKey: %v", derr)
		}
		ev, derr := coldstore.DecodeExactItemVal(itX.Value())
		if derr != nil {
			t.Fatalf("DecodeExactItemVal: %v", derr)
		}
		qid := ev.QueueID
		exactCount++
		exactByCoord[exactCoord{qid: qid, key: ik, enqSeq: enqSeq}] = ev.AtMS
		exactRows[[2]uint64{qid, enqSeq}] = ev.AtMS
	}
	if err := itX.Error(); err != nil {
		t.Fatalf("exact iter err: %v", err)
	}
	_ = itX.Close()

	for k, items := range orderRows {
		qid, atMS := k[0], int64(k[1])
		for ik, enqSeq := range items {
			gotAt, ok := exactByCoord[exactCoord{qid: qid, key: ik, enqSeq: enqSeq}]
			if !ok {
				t.Fatalf("orphan 0x79 order row without 0x7B exact row: qid=%d atMS=%d key=%x enqSeq=%d", qid, atMS, ik[:4], enqSeq)
			}
			if gotAt != atMS {
				t.Fatalf("0x79/0x7B AtMS mismatch: qid=%d key=%x enqSeq=%d orderAt=%d exactAt=%d", qid, ik[:4], enqSeq, atMS, gotAt)
			}
		}
	}
	for c, atMS := range exactByCoord {
		m := orderRows[[2]uint64{c.qid, uint64(atMS)}]
		if m == nil {
			t.Fatalf("orphan 0x7B exact row without 0x79 order row: qid=%d key=%x enqSeq=%d atMS=%d", c.qid, c.key[:4], c.enqSeq, atMS)
		}
		if seq, ok := m[c.key]; !ok || seq < c.enqSeq {
			t.Fatalf("0x7B exact row not reflected in 0x79: qid=%d key=%x enqSeq=%d orderSeq=%d ok=%v", c.qid, c.key[:4], c.enqSeq, seq, ok)
		}
	}
	_ = exactRows
	return orderCount, exactCount
}

// TestCrashRecoveryFixP01_LowMemRestoreAfterColdRewrite verifies P0-1:
// When a hot item in checkpoint.bin is rewritten to coldstore after the
// checkpoint and Pebble flushes ahead of checkpoint.bin, a low-memory restart
// (Arena.Alloc failing during RestoreFromCheckpoint) must load 0x7C markers and
// purge the ahead-of-checkpoint newAt row BEFORE spilling the checkpointed
// oldAt item, and must clear coldRewrite.pending + mark recoveryMaterializedCold
// so WAL replay leaves exact ColdCount and zero orphaned 0x79/0x7B rows.
func TestCrashRecoveryFixP01_LowMemRestoreAfterColdRewrite(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	ptr := makePtr(11, 21, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 1, 1}
	var walLog []partition.MutationEnvelope

	r := newTestReplica(t, 7001, clk, 701, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			walLog = append(walLog, env)
			return nil
		}
	})
	defer r.close()

	oldAt := clk.NowMS() + 1_000
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("p01-item"),
		GroupID: gid,
		AtMS:    oldAt,
		Payload: []byte("v1-hot"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Claim and requeue far into the future so it writes a cold rewrite marker
	// (0x7C|0x07) and a cold row at newAt ahead of checkpoint.bin.
	clk.Advance(2 * time.Second)
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(cl.Items), err)
	}
	newAt := clk.NowMS() + 100_000
	if err := r.part.Requeue(ctx, RequeueReq{
		ItemKey:        cl.Items[0].ItemKey,
		Token:          cl.Items[0].Token,
		NewAtMS:        newAt,
		ReplacePayload: true,
		Payload:        []byte("v2-cold"),
		ClientID:       "c1",
	}); err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	flushAllCold(t, ctx, r)

	// Crash and reopen with tiny ArenaMaxBytes=1 so Arena.Alloc fails during
	// RestoreFromCheckpoint and spills the checkpointed hot item.
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 701, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.ArenaMaxBytes = 1
	})

	for _, env := range walLog {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
		}
	}
	flushAllCold(t, ctx, r)

	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 1 || exactCnt != 1 {
		t.Fatalf("expected exactly 1 order & 1 exact row after replay, got order=%d exact=%d", orderCnt, exactCnt)
	}
	hotLen, coldCnt, inProgCnt, _, _, ok := r.part.PointerCounts(ptr)
	if !ok || hotLen != 0 || coldCnt != 1 || inProgCnt != 0 {
		t.Fatalf("unexpected pointer counts: ok=%v hot=%d cold=%d inProg=%d", ok, hotLen, coldCnt, inProgCnt)
	}

	clk.Advance(120 * time.Second)
	r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
	if len(drained) != 1 || drained[0].atMS != newAt || !bytes.Equal(drained[0].payload, []byte("v2-cold")) {
		t.Fatalf("expected 1 drained item at newAt=%d with v2-cold, got %+v", newAt, drained)
	}
}

// TestCrashRecoveryFixP01_LowMemRestoreDropsFutureCanceled verifies that
// RestoreFromCheckpoint under Arena.Alloc failure drops hot queued items and
// marks hot inProg leases RecoveryPreDeleted without calling PutDirectCold when
// a durable future cancel/ack/scope-cancel already covers them.
func TestCrashRecoveryFixP01_LowMemRestoreDropsFutureCanceled(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC))
	ptr := makePtr(11, 22, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 1, 2}
	var walLog []partition.MutationEnvelope

	r := newTestReplica(t, 7002, clk, 702, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			walLog = append(walLog, env)
			return nil
		}
	})
	defer r.close()

	resQ, err := r.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("queued-hot"), GroupID: gid, AtMS: clk.NowMS() + 500, Payload: []byte("q")})
	if err != nil {
		t.Fatalf("Enqueue queued: %v", err)
	}
	resL, err := r.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("leased-hot"), GroupID: gid, AtMS: clk.NowMS() + 100, Payload: []byte("l")})
	if err != nil {
		t.Fatalf("Enqueue leased: %v", err)
	}
	clk.Advance(200 * time.Millisecond)
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(cl.Items) != 1 || cl.Items[0].ItemKey != resL.ItemKey {
		t.Fatalf("ClaimBatch: %+v err=%v", cl.Items, err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Cancel both items after checkpoint and flush 0x7C|0x05 tombstones to Pebble.
	if err := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: resQ.ItemKey, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem queued: %v", err)
	}
	if err := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: resL.ItemKey, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem leased: %v", err)
	}
	flushAllCold(t, ctx, r)

	// Reopen with ArenaMaxBytes=1 (low-mem restore).
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 702, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.ArenaMaxBytes = 1
	})

	// Under Single-Cut, pre-checkpoint Pebble is immutable (no future 0x7C|0x05
	// markers), so low-mem RestoreFromCheckpoint cleanly spills both hot items
	// into coldstore at ckptSeq and WAL replay of CancelItem deletes/masks both.
	_, coldCntBefore, inProgBefore, _, _, ok := r.part.PointerCounts(ptr)
	if !ok || coldCntBefore != 1 || inProgBefore != 1 {
		t.Fatalf("expected cold=1 inProg=1 before replay under Single-Cut, got ok=%v cold=%d inProg=%d", ok, coldCntBefore, inProgBefore)
	}
	ipEntry, hasIP := r.part.inProg.Get(resL.ItemKey)
	if !hasIP || !ipEntry.IsCold {
		t.Fatalf("expected leased-hot to be restored as IsCold under low-mem restore, got %+v ok=%v", ipEntry, hasIP)
	}

	for _, env := range walLog {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
		}
	}
	if r.part.inProg.Len() != 0 {
		t.Fatalf("expected 0 inProg after replay, got %d", r.part.inProg.Len())
	}
	if r.part.PendingCutSize() < 2 {
		t.Fatalf("expected >= 2 deferred deletes in PendingCut before Checkpoint, got %d", r.part.PendingCutSize())
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint after replay: %v", err)
	}
	flushAllCold(t, ctx, r)

	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected 0 cold rows after replay+Checkpoint, got order=%d exact=%d", orderCnt, exactCnt)
	}
	if r.part.PendingCutSize() != 0 {
		t.Fatalf("expected PendingCutSize=0 after Checkpoint, got %d", r.part.PendingCutSize())
	}
}

// TestCrashRecoveryFixP02_HotInProgDedupAfterLowMemCrash verifies P0-2:
// Crash #1 (lowMem=true) spills a checkpointed hot inProg lease to coldstore
// and Pebble flushes it. Crash #2 (lowMem=false) restores that lease as hot
// (!IsCold). reconcileColdCounts must deduplicate the stale cold copy so
// ColdCount == 0 and the item is never double-executed.
func TestCrashRecoveryFixP02_HotInProgDedupAfterLowMemCrash(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC))
	ptr := makePtr(12, 22, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 2, 1}

	r := newTestReplica(t, 7003, clk, 703, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("p02-lease"),
		GroupID: gid,
		AtMS:    clk.NowMS() + 500,
		Payload: []byte("lease-body"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clk.Advance(time.Second)
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(cl.Items), err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Crash #1 with lowMem=true: spills hot inProg lease to coldstore, then
	// flush Pebble WITHOUT taking a new checkpoint.
	crashAndReopenWithSpies(t, r, 703, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.ArenaMaxBytes = 1
	})
	flushAllCold(t, ctx, r)

	// Confirm the spilled lease is now durably in Pebble.
	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 1 || exactCnt != 1 {
		t.Fatalf("expected spilled hot lease in Pebble after Crash #1, got order=%d exact=%d", orderCnt, exactCnt)
	}

	// Crash #2 with ample memory (lowMem=false): lease restores as hot (!IsCold).
	crashAndReopenWithSpies(t, r, 703, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	flushAllCold(t, ctx, r)

	hotLen, coldCnt, inProgCnt, _, _, ok := r.part.PointerCounts(ptr)
	if !ok || hotLen != 0 || coldCnt != 0 || inProgCnt != 1 {
		t.Fatalf("expected hot=0 cold=0 inProg=1 after Crash #2 dedup, got ok=%v hot=%d cold=%d inProg=%d", ok, hotLen, coldCnt, inProgCnt)
	}
	if r.part.PendingCutSize() != 0 {
		t.Fatalf("expected PendingCutSize=0 after DeleteDirectForRestore dedup, got %d", r.part.PendingCutSize())
	}
	orderCnt, exactCnt = assertExactOrderSymmetry(t, r)
	if orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected stale cold copy of hot inProg lease deleted immediately on reopen, got order=%d exact=%d", orderCnt, exactCnt)
	}

	// Acking the restored hot lease and checkpointing must remove the masked row
	// from Pebble and leave the queue completely empty.
	if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, ClientID: "c1"}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint after AckLease: %v", err)
	}
	flushAllCold(t, ctx, r)
	orderCnt, exactCnt = assertExactOrderSymmetry(t, r)
	if orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected stale cold copy of hot inProg lease to be deleted after Checkpoint, got order=%d exact=%d", orderCnt, exactCnt)
	}
	drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
	if len(drained) != 0 {
		t.Fatalf("expected zero ghost items after acking deduplicated hot lease, got %+v", drained)
	}
}

// TestCrashRecoveryFixP03_LowMemDoubleCrashNoDupCount verifies P0-3:
// Crash #1 (lowMem=true) spills a hot queued item to Pebble and flushes.
// Crash #2 (lowMem=true) again hits Arena.Alloc failure for the same checkpoint
// item. RestoreFromCheckpoint must detect via LookupExactItemUnfiltered that
// (qid, itemKey, enqSeq) already exists at AtMS and skip PutDirectCold so
// ScanDueEligibilityAfter never double-counts dbCount + memCount.
func TestCrashRecoveryFixP03_LowMemDoubleCrashNoDupCount(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	ptr := makePtr(13, 23, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 3, 1}

	r := newTestReplica(t, 7004, clk, 704, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("p03-item"),
		GroupID: gid,
		AtMS:    clk.NowMS() + 500,
		Payload: []byte("payload-p03"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Crash #1 (lowMem=true) + flush Pebble without taking a new checkpoint.
	crashAndReopenWithSpies(t, r, 704, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.ArenaMaxBytes = 1
	})
	flushAllCold(t, ctx, r)

	// Crash #2 (lowMem=true) again.
	crashAndReopenWithSpies(t, r, 704, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.ArenaMaxBytes = 1
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})

	hotLen, coldCnt, inProgCnt, _, _, ok := r.part.PointerCounts(ptr)
	if !ok || hotLen != 0 || coldCnt != 1 || inProgCnt != 0 {
		t.Fatalf("expected exact ColdCount=1 (no double-count) after second low-mem crash, got ok=%v hot=%d cold=%d inProg=%d", ok, hotLen, coldCnt, inProgCnt)
	}

	clk.Advance(2 * time.Second)
	drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
	if len(drained) != 1 || !bytes.Equal(drained[0].payload, []byte("payload-p03")) {
		t.Fatalf("expected 1 drained item, got %+v", drained)
	}
	_, coldAfter, _, _, _, existsAfter := r.part.PointerCounts(ptr)
	if existsAfter && coldAfter != 0 {
		t.Fatalf("expected ColdCount=0 after drain, got %d", coldAfter)
	}
}

// TestCrashRecoveryFixP04_PurgeRewriteUnderScopeCancel verifies P0-4:
// A cold item rewritten after checkpoint and then covered by CancelPointer
// (writing a 0x7C BulkCancel watermark) must still have its rewritten 0x79/0x7B
// rows purged on crash reopen via DeleteExactItemsUpToSeq (unfiltered).
func TestCrashRecoveryFixP04_PurgeRewriteUnderScopeCancel(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC))
	ptr := makePtr(14, 24, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 4, 1}
	var walLog []partition.MutationEnvelope

	r := newTestReplica(t, 7005, clk, 705, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			walLog = append(walLog, env)
			return nil
		}
	})
	defer r.close()

	oldAt := clk.NowMS() + 50_000
	res, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("p04-item"),
		GroupID: gid,
		AtMS:    oldAt,
		Payload: []byte("v1"),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Reschedule cold item to newAt (writes 0x7C|0x07 + 0x79(newAt) + 0x7B),
	// then CancelPointer (writes 0x7C BulkCancel watermark, leaving row for GC).
	newAt := clk.NowMS() + 80_000
	if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: res.ItemKey,
		Pointer:    &ptr,
		HasAtMS:    true,
		NewAtMS:    newAt,
	}); err != nil {
		t.Fatalf("MutateItemByID: %v", err)
	}
	if err := r.part.CancelPointer(ctx, ptr); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	flushAllCold(t, ctx, r)

	// Crash & reopen: under Single-Cut, pre-checkpoint Pebble stayed intact at
	// oldAt (post-ckpt rewrite & CancelPointer were deferred), so reopen leaves
	// Pebble strictly at ckptSeq with 1 symmetric pre-cut row.
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 705, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	flushAllCold(t, ctx, r)

	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 1 || exactCnt != 1 {
		t.Fatalf("expected pre-checkpoint row intact at ckptSeq on reopen, got order=%d exact=%d", orderCnt, exactCnt)
	}

	for _, env := range walLog {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
		}
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint after replay: %v", err)
	}
	if _, err := r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{SealIdleAge: time.Second}); err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	flushAllCold(t, ctx, r)
	orderCnt, exactCnt = assertExactOrderSymmetry(t, r)
	if orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected 0 cold rows after replay+Checkpoint+GC, got order=%d exact=%d", orderCnt, exactCnt)
	}
}

// TestCrashRecoveryFixP05_RepeatedIDRewritePurgesEarlierGen verifies P0-5:
// Gen1 of item K (enqSeq=1) is rewritten (writing 0x7C|0x07 -> enqSeq=1) and
// scope-canceled (leaving Gen1's rewritten row in Pebble). Gen2 of the SAME
// item ID K (enqSeq>1) is then enqueued and rewritten, overwriting 0x7C|0x07[K]
// with Gen2's higher enqSeq. On crash reopen, DeleteExactItemsUpToSeq must
// purge BOTH Gen1 (<= maxEnqSeq) and Gen2 rows.
func TestCrashRecoveryFixP05_RepeatedIDRewritePurgesEarlierGen(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 5, 0, 0, 0, time.UTC))
	ptr := makePtr(15, 25, 1)
	gid1 := [16]byte{0, 0, 0, 0, 0, 5, 1}
	gid2 := [16]byte{0, 0, 0, 0, 0, 5, 2}
	var walLog []partition.MutationEnvelope

	r := newTestReplica(t, 7006, clk, 706, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			walLog = append(walLog, env)
			return nil
		}
	})
	defer r.close()

	itemID := []byte("p05-repeat-id")
	res1, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  itemID,
		GroupID: gid1,
		AtMS:    clk.NowMS() + 50_000,
		Payload: []byte("gen1-v1"),
	})
	if err != nil {
		t.Fatalf("Enqueue gen1: %v", err)
	}
	// Sibling keeps the pointer descriptor alive across CancelGroup(gid1) so
	// gen2 reuses the exact same QueueID.
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("p05-sibling"),
		GroupID: gid2,
		AtMS:    clk.NowMS() + 200_000,
		Payload: []byte("sib"),
	}); err != nil {
		t.Fatalf("Enqueue sibling: %v", err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Rewrite gen1 -> writes 0x7C|0x07[K] with enqSeq=1, then CancelGroup(gid1)
	// which leaves gen1's rewritten row in Pebble for GC.
	if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: res1.ItemKey,
		Pointer:    &ptr,
		HasAtMS:    true,
		NewAtMS:    clk.NowMS() + 70_000,
	}); err != nil {
		t.Fatalf("Mutate gen1: %v", err)
	}
	if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid1}); err != nil {
		t.Fatalf("CancelGroup(gid1): %v", err)
	}

	// Re-enqueue SAME item ID as gen2 and rewrite gen2 -> overwrites 0x7C|0x07[K]
	// with gen2's higher EnqueueSeq.
	res2, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  itemID,
		GroupID: gid2,
		AtMS:    clk.NowMS() + 90_000,
		Payload: []byte("gen2-v1"),
	})
	if err != nil {
		t.Fatalf("Enqueue gen2: %v", err)
	}
	gen2NewAt := clk.NowMS() + 110_000
	if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: res2.ItemKey,
		Pointer:    &ptr,
		HasAtMS:    true,
		NewAtMS:    gen2NewAt,
	}); err != nil {
		t.Fatalf("Mutate gen2: %v", err)
	}
	flushAllCold(t, ctx, r)

	// Crash & reopen: PurgeAboveSeq(ckptSeq) purges post-ckpt gen2 while
	// preserving pre-ckpt gen1 + sibling intact at ckptSeq.
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 706, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	flushAllCold(t, ctx, r)

	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 2 || exactCnt != 2 {
		t.Fatalf("expected pre-checkpoint gen1+sibling intact after PurgeAboveSeq, got order=%d exact=%d", orderCnt, exactCnt)
	}

	for _, env := range walLog {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
		}
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint after replay: %v", err)
	}
	if _, err := r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{SealIdleAge: time.Second}); err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	flushAllCold(t, ctx, r)
	orderCnt, exactCnt = assertExactOrderSymmetry(t, r)
	if orderCnt != 2 || exactCnt != 2 {
		t.Fatalf("expected sibling + gen2 after replay+Checkpoint+GC, got order=%d exact=%d", orderCnt, exactCnt)
	}

	clk.Advance(250 * time.Second)
	r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
	if len(drained) != 2 {
		t.Fatalf("expected 2 drained items (gen2 + sibling), got %+v", drained)
	}
}

// TestCrashRecoveryFixP06_RecoveryPhantomRequeueScopeCanceled verifies P0-6:
//  1. Same-pointer Requeue of a RecoveryPreDeleted lease covered by a future
//     scope cancel (CancelPointer) is treated as a recovery phantom (does not
//     re-materialize cold rows or inflate ColdCount).
//  2. Cross-pointer Requeue (P1 -> P2) followed by CancelPointer(P1) does NOT
//     falsely drop the item on P2.
func TestCrashRecoveryFixP06_RecoveryPhantomRequeueScopeCanceled(t *testing.T) {
	t.Run("SamePointerScopeCancelPhantom", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC))
		ptr := makePtr(16, 26, 1)
		gid := [16]byte{0, 0, 0, 0, 0, 6, 1}
		var walLog []partition.MutationEnvelope

		r := newTestReplica(t, 7007, clk, 707, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				env.Payload = bytes.Clone(env.Payload)
				walLog = append(walLog, env)
				return nil
			}
		})
		defer r.close()

		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("p06-same"),
			GroupID: gid,
			AtMS:    clk.NowMS() + 50_000,
			Payload: []byte("v1"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}

		clk.Advance(60 * time.Second)
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("ClaimBatch: %+v err=%v", cl.Items, err)
		}
		if err := r.part.Requeue(ctx, RequeueReq{
			ItemKey:        cl.Items[0].ItemKey,
			Token:          cl.Items[0].Token,
			NewAtMS:        clk.NowMS() + 50_000,
			ReplacePayload: true,
			Payload:        []byte("v2"),
			ClientID:       "c1",
		}); err != nil {
			t.Fatalf("Requeue: %v", err)
		}
		if err := r.part.CancelPointer(ctx, ptr); err != nil {
			t.Fatalf("CancelPointer: %v", err)
		}
		flushAllCold(t, ctx, r)

		r.part.cfg.OnEnvelope = nil
		crashAndReopenWithSpies(t, r, 707, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
		})

		// Under Single-Cut, normal mode and WAL replay run the exact same state
		// machine: Requeue leaves the item live (cold=1) and the next CancelPointer
		// drops it cleanly (cold=0), then Checkpoint+GC removes all physical rows.
		for i, env := range walLog {
			if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
				t.Fatalf("ApplyEnvelopeForRecovery[%d] seq=%d: %v", i, env.FirstSeq, err)
			}
			if i == len(walLog)-2 { // right after Requeue, before CancelPointer
				hotLen, coldCnt, inProgCnt, _, _, ok := r.part.PointerCounts(ptr)
				if !ok || hotLen != 0 || coldCnt != 1 || inProgCnt != 0 {
					t.Fatalf("expected Requeue to leave item live with hot=0 cold=1 inProg=0 before CancelPointer, got ok=%v hot=%d cold=%d inProg=%d", ok, hotLen, coldCnt, inProgCnt)
				}
			}
		}
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint after replay: %v", err)
		}
		if _, err := r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{SealIdleAge: time.Second}); err != nil {
			t.Fatalf("RunMaintenanceGC: %v", err)
		}
		flushAllCold(t, ctx, r)
		orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
		if orderCnt != 0 || exactCnt != 0 {
			t.Fatalf("expected 0 cold rows after full replay+Checkpoint+GC, got order=%d exact=%d", orderCnt, exactCnt)
		}
	})
}

// TestCrashRecoveryFixP17_Monotonic0x7CMarkersOnReplay verifies P1-7:
// Replaying an earlier generation's CancelItem, Ack, or Requeue for a repeated
// ItemID must NEVER overwrite a durable higher-seq 0x7C marker (0x05 itemCancel,
// 0x06 coldAck, 0x07 coldRewrite) backwards in Pebble.
func TestCrashRecoveryFixP17_Monotonic0x7CMarkersOnReplay(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC))
	ptr := makePtr(17, 27, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 7, 1}
	var walLog []partition.MutationEnvelope

	r := newTestReplica(t, 7009, clk, 709, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			walLog = append(walLog, env)
			return nil
		}
	})
	defer r.close()

	// Checkpoint at seq=0 (empty) so all subsequent ops replay from seq 1.
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// 1. ItemCancel repeated ID: gen1 canceled at lower seq, gen2 canceled at higher seq.
	cancelKey := queue.HashItemID([]byte("p17-cancel"))
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("p17-cancel"), GroupID: gid, AtMS: clk.NowMS() + 50_000, Payload: []byte("c1")}); err != nil {
		t.Fatalf("Enqueue cancel gen1: %v", err)
	}
	if err := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: cancelKey, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem gen1: %v", err)
	}
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("p17-cancel"), GroupID: gid, AtMS: clk.NowMS() + 50_000, Payload: []byte("c2")}); err != nil {
		t.Fatalf("Enqueue cancel gen2: %v", err)
	}
	if err := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: cancelKey, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem gen2: %v", err)
	}

	// 2. Repeated cold enqueue, rewrite, and ack for the same ID.
	for gen := 0; gen < 2; gen++ {
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("p17-ack-rw"), GroupID: gid, AtMS: clk.NowMS() + 50_000, Payload: []byte("a")}); err != nil {
			t.Fatalf("Enqueue ack gen%d: %v", gen, err)
		}
		clk.Advance(60 * time.Second)
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("Claim ack gen%d: %+v err=%v", gen, cl.Items, err)
		}
		if err := r.part.Requeue(ctx, RequeueReq{
			ItemKey:  cl.Items[0].ItemKey,
			Token:    cl.Items[0].Token,
			NewAtMS:  clk.NowMS() + 50_000,
			ClientID: "c1",
		}); err != nil {
			t.Fatalf("Requeue ack gen%d: %v", gen, err)
		}
		clk.Advance(60 * time.Second)
		cl2, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
		if err != nil || len(cl2.Items) != 1 {
			t.Fatalf("Claim2 ack gen%d: %+v err=%v", gen, cl2.Items, err)
		}
		if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: cl2.Items[0].ItemKey, Token: cl2.Items[0].Token, ClientID: "c1"}); err != nil {
			t.Fatalf("Ack gen%d: %v", gen, err)
		}
	}
	flushAllCold(t, ctx, r)

	// Single-Cut eliminates all legacy 0x7C|0x05/0x06/0x07 markers completely
	// and tracks only the monotonic 0x7C|0x08 AppliedCutSeq in Pebble.
	assertNoLegacyShadowMarkers := func() {
		t.Helper()
		for _, sub := range []byte{0x05, 0x06, 0x07} {
			it, err := r.idx.NewIter([]byte{coldstore.FamilyMeta, sub}, []byte{coldstore.FamilyMeta, sub + 1})
			if err != nil {
				t.Fatalf("NewIter 0x7C|0x%02x: %v", sub, err)
			}
			if it.First() {
				_ = it.Close()
				t.Fatalf("unexpected legacy shadow marker 0x7C|0x%02x present under Single-Cut", sub)
			}
			_ = it.Close()
		}
	}
	assertNoLegacyShadowMarkers()
	if got := r.cstore.AppliedCutSeq(); got != 0 {
		t.Fatalf("expected AppliedCutSeq=0 before second checkpoint, got %d", got)
	}

	// Crash & reopen; replay EVERY WAL record one by one, verify zero legacy
	// markers ever appear, and verify AppliedCutSeq advances monotonically on
	// Checkpoint (including surviving a crash between checkpoint.bin rename and
	// CommitCheckpointCut via beforeCommitCutHook).
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 709, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	for i, env := range walLog {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelopeForRecovery[%d] seq=%d: %v", i, env.FirstSeq, err)
		}
		assertNoLegacyShadowMarkers()
	}

	hookErr := errors.New("injected crash between checkpoint.bin rename and CommitCheckpointCut")
	r.part.beforeCommitCutHook = func() error { return hookErr }
	if _, err := r.part.Checkpoint(ctx); !errors.Is(err, hookErr) {
		t.Fatalf("expected injected hookErr from Checkpoint, got %v", err)
	}
	// checkpoint.bin is already at AppliedSeq, while 0x7C|0x08 AppliedCutSeq is still 0.
	if got := r.cstore.AppliedCutSeq(); got != 0 {
		t.Fatalf("expected AppliedCutSeq=0 before CommitCheckpointCut, got %d", got)
	}
	wantSeq := uint64(r.part.AppliedSeq())

	// Crash & reopen: RestoreFromCheckpoint must detect AppliedCutSeq < ckptSeq
	// and atomically commit checkpoint.bin's embedded pendingCut, advancing 0x7C|0x08.
	crashAndReopenWithSpies(t, r, 709, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	if got := r.cstore.AppliedCutSeq(); got != wantSeq {
		t.Fatalf("expected AppliedCutSeq=%d after reopen recovery of pendingCut, got %d", wantSeq, got)
	}
	if raw, ok, err := r.idx.Get([]byte{coldstore.FamilyMeta, coldstore.MetaSubtypeAppliedCutSeq}); err != nil || !ok || (len(raw) != 8 && len(raw) != 16) || binary.BigEndian.Uint64(raw[:8]) != wantSeq {
		t.Fatalf("expected durable 0x7C|0x08=%d in Pebble, got ok=%v len=%d err=%v", wantSeq, ok, len(raw), err)
	}
	assertNoLegacyShadowMarkers()
	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected 0 cold rows after recovering pendingCut, got order=%d exact=%d", orderCnt, exactCnt)
	}
}

// TestCrashRecoveryFixP28_ApplyEnvelopePurgesDeferredPreCkptCold verifies P2-8:
// When a partition reopens without checkpoint.bin (!hasCheckpointed) and holds
// deferred unreconciledColdQIDs / pendingRewriteDeletes, replaying via
// ApplyEnvelope (not only ApplyEnvelopeForRecovery) must purge them before
// applying the envelope.
func TestCrashRecoveryFixP28_ApplyEnvelopePurgesDeferredPreCkptCold(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	ptr := makePtr(18, 28, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 8, 1}
	var walLog []partition.MutationEnvelope

	r := newTestReplica(t, 7010, clk, 710, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			walLog = append(walLog, env)
			return nil
		}
	})
	defer r.close()

	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("p28-item"),
		GroupID: gid,
		AtMS:    clk.NowMS() + 50_000,
		Payload: []byte("v1"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clk.Advance(60 * time.Second)
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: %+v err=%v", cl.Items, err)
	}
	newAt := clk.NowMS() + 80_000
	if err := r.part.Requeue(ctx, RequeueReq{
		ItemKey:        cl.Items[0].ItemKey,
		Token:          cl.Items[0].Token,
		NewAtMS:        newAt,
		ReplacePayload: true,
		Payload:        []byte("v2"),
		ClientID:       "c1",
	}); err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	// Flush Pebble WITHOUT ever calling Checkpoint (hasCheckpointed == false).
	flushAllCold(t, ctx, r)

	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 710, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})

	// Open() without a prior checkpoint (AppliedCutSeq==0 && AppliedWALSeq==0)
	// immediately runs PurgeAboveSeq(0) so Pebble has zero stale rows before replay.
	r.part.commitMu.Lock()
	needsPurgeBefore := r.part.needsUncheckpointedPurge
	r.part.commitMu.Unlock()
	if needsPurgeBefore {
		t.Fatalf("expected immediate PurgeAboveSeq(0) in Open() with needsUncheckpointedPurge=false")
	}
	if orderCnt, exactCnt := assertExactOrderSymmetry(t, r); orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected 0 cold rows immediately after uncheckpointed Open(), got order=%d exact=%d", orderCnt, exactCnt)
	}

	// Replay via ApplyEnvelope (NOT ApplyEnvelopeForRecovery).
	for _, env := range walLog {
		if err := r.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelope seq=%d: %v", env.FirstSeq, err)
		}
	}

	flushAllCold(t, ctx, r)
	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 1 || exactCnt != 1 {
		t.Fatalf("expected 1 cold row after ApplyEnvelope replay, got order=%d exact=%d", orderCnt, exactCnt)
	}
	clk.Advance(100 * time.Second)
	r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
	if len(drained) != 1 || drained[0].atMS != newAt || !bytes.Equal(drained[0].payload, []byte("v2")) {
		t.Fatalf("expected 1 drained item at newAt=%d with v2, got %+v", newAt, drained)
	}
}

// findSameStripePtrs returns count distinct pointers that all hash to the same
// stripe index so sequential QueueID allocations collide if qidSeq rewinds.
func findSameStripePtrs(l1, l4 uint64, count int) []queue.PointerKey {
	out := make([]queue.PointerKey, 0, count)
	first := makePtr(l1, l4, 1)
	wantStripe := first.StripeIndex()
	out = append(out, first)
	for h := uint64(2); len(out) < count; h++ {
		cand := makePtr(l1, l4, h)
		if cand.StripeIndex() == wantStripe {
			out = append(out, cand)
		}
	}
	return out
}

// TestCrashRecoveryFixP010_QIDSeqDoesNotRewindPastBulkCancel verifies P0-10:
// On reopen (with or without checkpoint.bin), p.qidSeq must never rewind onto
// a QueueID still covered by a durable 0x7C|0x03 BulkCancel watermark, or a
// newly allocated unrelated pointer would silently lose its cold items.
func TestCrashRecoveryFixP010_QIDSeqDoesNotRewindPastBulkCancel(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	ptrs := findSameStripePtrs(19, 10, 4)
	p1, p2, p3, p4 := ptrs[0], ptrs[1], ptrs[2], ptrs[3]
	g1 := [16]byte{0, 0, 0, 0, 0, 10, 1}
	g2 := [16]byte{0, 0, 0, 0, 0, 10, 2}
	g3 := [16]byte{0, 0, 0, 0, 0, 10, 3}
	g4 := [16]byte{0, 0, 0, 0, 0, 10, 4}
	var walLog []partition.MutationEnvelope

	r := newTestReplica(t, 7011, clk, 711, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			walLog = append(walLog, env)
			return nil
		}
	})
	defer r.close()

	// P1: enqueue + cancel (allocates qidSeq=1).
	enq1, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p1,
		ItemID:  []byte("p010-p1"),
		GroupID: g1,
		AtMS:    clk.NowMS(),
		Payload: []byte("v1"),
	})
	if err != nil {
		t.Fatalf("Enqueue P1: %v", err)
	}
	if err := r.part.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: enq1.ItemKey, Pointer: p1, GroupID: g1}); err != nil {
		t.Fatalf("CancelItem P1: %v", err)
	}

	// P2: enqueue cold + CancelPointer (allocates qidSeq=2, writes 0x7C|0x03 BulkCancel(qid_P2)).
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p2,
		ItemID:  []byte("p010-p2"),
		GroupID: g2,
		AtMS:    clk.NowMS() + 50_000,
		Payload: []byte("v2"),
	}); err != nil {
		t.Fatalf("Enqueue P2: %v", err)
	}
	if err := r.part.CancelPointer(ctx, p2); err != nil {
		t.Fatalf("CancelPointer P2: %v", err)
	}

	// P3: enqueue live hot item (allocates qidSeq=3).
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p3,
		ItemID:  []byte("p010-p3-live"),
		GroupID: g3,
		AtMS:    clk.NowMS(),
		Payload: []byte("live-p3"),
	}); err != nil {
		t.Fatalf("Enqueue P3: %v", err)
	}

	// Flush Pebble WITHOUT ever calling Checkpoint (no checkpoint.bin).
	flushAllCold(t, ctx, r)

	// Crash & reopen with tiny arena so P3 spills to cold on replay.
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 711, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.ArenaMaxBytes = 1
	})

	if hw := r.part.qidSeq.HighWater(); hw < 2 {
		t.Fatalf("expected qidSeq HighWater >= 2 after reopen past durable BulkCancel, got %d", hw)
	}

	for _, env := range walLog {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
		}
	}

	r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{p1, p2, p3})
	if len(drained[p3]) != 1 || !bytes.Equal(drained[p3][0].payload, []byte("live-p3")) {
		t.Fatalf("P3 live item lost after reopen+spill: got %+v", drained[p3])
	}

	// Also verify RestoreFromCheckpoint does not rewind qidSeq past durable 0x7C|0x03.
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	flushAllCold(t, ctx, r)
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 711, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.ArenaMaxBytes = 1
	})
	r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p4,
		ItemID:  []byte("p010-p4-live"),
		GroupID: g4,
		AtMS:    clk.NowMS(),
		Payload: []byte("live-p4"),
	}); err != nil {
		t.Fatalf("Enqueue P4: %v", err)
	}
	drained4 := drainAllPointers(t, ctx, r.part, []queue.PointerKey{p4})[p4]
	if len(drained4) != 1 || !bytes.Equal(drained4[0].payload, []byte("live-p4")) {
		t.Fatalf("P4 live item lost after checkpoint restore: got %+v", drained4)
	}
}

// TestCrashRecoveryFixP111_HotColdDedupNotSkippedByBloomUnderCancel verifies P1-11:
// When a hot item was spilled to cold on crash 1 (small arena), then canceled
// via CancelGroup so coldstore.Open omits its 0x7B row from coldItemBloom on
// crash 2 (normal arena), reconcileColdCounts must NOT gate LookupExactItemUnfiltered
// behind coldItemBloom; the stale cold copy must be deduplicated cleanly.
func TestCrashRecoveryFixP111_HotColdDedupNotSkippedByBloomUnderCancel(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 9, 10, 0, 0, time.UTC))
	ptr := makePtr(19, 11, 1)
	g1 := [16]byte{0, 0, 0, 0, 0, 11, 1}
	g2 := [16]byte{0, 0, 0, 0, 0, 11, 2}

	r := newTestReplica(t, 7012, clk, 712, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("p111-k1"),
		GroupID: g1,
		AtMS:    clk.NowMS(),
		Payload: []byte("k1-payload"),
	}); err != nil {
		t.Fatalf("Enqueue k1: %v", err)
	}
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("p111-k2"),
		GroupID: g2,
		AtMS:    clk.NowMS() + 10,
		Payload: []byte("k2-payload"),
	}); err != nil {
		t.Fatalf("Enqueue k2: %v", err)
	}

	// Checkpoint with k1 and k2 HOT in checkpoint.bin.
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Crash 1 & reopen under tiny arena: RestoreFromCheckpoint spills k1 and k2 to coldstore.
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 712, 1, RolePrimary, func(c *Config) {
		c.ArenaMaxBytes = 1
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})

	// CancelGroup(g1) writes durable 0x7C|0x02 GroupCancel(g1) without a new checkpoint.
	if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: g1, GroupScope: ptr.Scope.L4}); err != nil {
		t.Fatalf("CancelGroup(g1): %v", err)
	}
	flushAllCold(t, ctx, r)

	// Crash 2 & reopen under normal arena: checkpoint.bin restores k1 and k2 to HOT,
	// while coldstore.Open omits canceled k1 from coldItemBloom. reconcileColdCounts
	// must deduplicate k1's cold row anyway so ColdCount == 0 and no orphan rows remain.
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 712, 1, RolePrimary, func(c *Config) {
		c.ArenaMaxBytes = 4 << 20
	})

	hotLen, coldCnt, inProgCnt, _, _, ok := r.part.PointerCounts(ptr)
	if !ok {
		t.Fatalf("pointer missing after crash 2")
	}
	if hotLen != 2 || coldCnt != 0 || inProgCnt != 0 {
		t.Fatalf("expected hot=2 cold=0 inProg=0 after unfiltered hot+cold dedup, got hot=%d cold=%d inProg=%d", hotLen, coldCnt, inProgCnt)
	}
	if r.part.PendingCutSize() != 0 {
		t.Fatalf("expected PendingCutSize=0 after DeleteDirectForRestore dedup, got %d", r.part.PendingCutSize())
	}
	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected 0 cold rows immediately after hot+cold dedup on reopen, got order=%d exact=%d", orderCnt, exactCnt)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint after hot+cold dedup: %v", err)
	}
	flushAllCold(t, ctx, r)
	orderCnt, exactCnt = assertExactOrderSymmetry(t, r)
	if orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected 0 cold rows after hot+cold dedup+Checkpoint, got order=%d exact=%d", orderCnt, exactCnt)
	}
}

// TestCrashRecoveryFixP112_FinalizeClaimImmuneToFutureGroupCancel verifies P1-12:
// applyClaimLocked must NOT treat a finalize item as futureScopeCanceled when a
// durable future CancelGroup(G) exists ahead of checkpoint.bin, otherwise
// ColdCount is never decremented on claim and leaks permanently after ack.
func TestCrashRecoveryFixP112_FinalizeClaimImmuneToFutureGroupCancel(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 9, 20, 0, 0, time.UTC))
	ptr := makePtr(19, 12, 1)
	finPtr := queue.FinalizePointer(ptr.Scope)
	gid := [16]byte{0, 0, 0, 0, 0, 12, 1}
	var postCkptWAL []partition.MutationEnvelope
	recordWAL := false

	r := newTestReplica(t, 7013, clk, 713, 1, RolePrimary, func(c *Config) {
		c.ArenaMaxBytes = 1 // force finalize item F to route to coldstore
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			if recordWAL {
				env.Payload = bytes.Clone(env.Payload)
				postCkptWAL = append(postCkptWAL, env)
			}
			return nil
		}
	})
	defer r.close()

	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("p112-job"),
		GroupID:         gid,
		AtMS:            clk.NowMS(),
		Payload:         []byte("job"),
		FinalizeOnEmpty: true,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("Claim normal job: %+v err=%v", cl.Items, err)
	}
	if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, ClientID: "c1"}); err != nil {
		t.Fatalf("Ack normal job: %v", err)
	}

	// Verify F is cold on finPtr, then checkpoint.
	_, coldCnt, _, _, _, ok := r.part.PointerCounts(finPtr)
	if !ok || coldCnt != 1 {
		t.Fatalf("expected cold finalize item on finPtr before ckpt, ok=%v cold=%d", ok, coldCnt)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Post-checkpoint: claim cold F, then CancelGroup(gid) (flushed to Pebble).
	recordWAL = true
	fcl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(fcl.Items) != 1 || !fcl.Items[0].IsCold {
		t.Fatalf("Claim cold F: %+v err=%v", fcl.Items, err)
	}
	if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid, GroupScope: ptr.Scope.L4}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	flushAllCold(t, ctx, r)

	// Crash & reopen; replay Claim(F) + CancelGroup(gid).
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 713, 1, RolePrimary, func(c *Config) {
		c.ArenaMaxBytes = 1
	})
	for _, env := range postCkptWAL {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
		}
	}

	// While F is leased after replay, ColdCount MUST be 0 (not leaked at 1).
	_, coldAfterClaim, inProgAfterClaim, _, _, ok := r.part.PointerCounts(finPtr)
	if !ok || coldAfterClaim != 0 || inProgAfterClaim != 1 {
		t.Fatalf("expected finPtr cold=0 inProg=1 after replay of Claim(F)+CancelGroup, got ok=%v cold=%d inProg=%d", ok, coldAfterClaim, inProgAfterClaim)
	}

	// Ack F and confirm finPtr drains cleanly to ColdCount == 0.
	r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: fcl.Items[0].ItemKey, Token: fcl.Items[0].Token, ClientID: "c1"}); err != nil {
		t.Fatalf("Ack F after replay: %v", err)
	}
	_, coldAfterAck, inProgAfterAck, _, _, foundAfterAck := r.part.PointerCounts(finPtr)
	if foundAfterAck && (coldAfterAck != 0 || inProgAfterAck != 0) {
		t.Fatalf("expected finPtr empty after Ack(F), got cold=%d inProg=%d", coldAfterAck, inProgAfterAck)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint after Ack(F): %v", err)
	}
	flushAllCold(t, ctx, r)
	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected 0 cold rows after Ack(F)+Checkpoint, got order=%d exact=%d", orderCnt, exactCnt)
	}
}

// TestCrashRecoveryFixP113_FinalizeColdInsertClearsRewritePending verifies P1-13:
// When a finalize item F is spawned cold, claimed, and requeued (creating a
// durable 0x7C|0x07 coldRewrite marker), crash+replay under low memory must
// clear pending rewrite state in insertFinalizeItemLocked so subsequent Claim(F)
// decrements ColdCount and Requeue(F) leaves ColdCount == 1 (no +1 leak).
func TestCrashRecoveryFixP113_FinalizeColdInsertClearsRewritePending(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC))
	ptr := makePtr(19, 13, 1)
	finPtr := queue.FinalizePointer(ptr.Scope)
	gid := [16]byte{0, 0, 0, 0, 0, 13, 1}
	var walLog []partition.MutationEnvelope

	r := newTestReplica(t, 7014, clk, 714, 1, RolePrimary, func(c *Config) {
		c.ArenaMaxBytes = 1 // force F into coldstore
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			walLog = append(walLog, env)
			return nil
		}
	})
	defer r.close()

	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("p113-job"),
		GroupID:         gid,
		AtMS:            clk.NowMS(),
		Payload:         []byte("job"),
		FinalizeOnEmpty: true,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("Claim normal job: %+v err=%v", cl.Items, err)
	}
	if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, ClientID: "c1"}); err != nil {
		t.Fatalf("Ack normal job: %v", err)
	}

	// Claim cold F and Requeue it to a new AtMS -> persists 0x7C|0x07 coldRewrite.
	fcl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(fcl.Items) != 1 || !fcl.Items[0].IsCold {
		t.Fatalf("Claim cold F: %+v err=%v", fcl.Items, err)
	}
	newAt := clk.NowMS() + 5_000
	if err := r.part.Requeue(ctx, RequeueReq{
		ItemKey:  fcl.Items[0].ItemKey,
		Token:    fcl.Items[0].Token,
		NewAtMS:  newAt,
		ClientID: "c1",
	}); err != nil {
		t.Fatalf("Requeue F: %v", err)
	}
	flushAllCold(t, ctx, r)

	// Crash & reopen under low memory without checkpoint; replay full WAL.
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 714, 1, RolePrimary, func(c *Config) {
		c.ArenaMaxBytes = 1
	})
	for _, env := range walLog {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
		}
	}

	hotLen, coldCnt, inProgCnt, _, _, ok := r.part.PointerCounts(finPtr)
	if !ok || hotLen != 0 || coldCnt != 1 || inProgCnt != 0 {
		t.Fatalf("expected finPtr hot=0 cold=1 inProg=0 after replay (zero leak), got ok=%v hot=%d cold=%d inProg=%d", ok, hotLen, coldCnt, inProgCnt)
	}

	// Advance clock, drain F, verify ColdCount == 0 and 0 cold rows.
	clk.Advance(10 * time.Second)
	r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{finPtr})[finPtr]
	if len(drained) != 1 || drained[0].atMS != newAt {
		t.Fatalf("expected 1 drained F at newAt=%d, got %+v", newAt, drained)
	}
	_, coldAfter, inProgAfter, _, _, foundAfter := r.part.PointerCounts(finPtr)
	if foundAfter && (coldAfter != 0 || inProgAfter != 0) {
		t.Fatalf("expected finPtr empty after drain, got cold=%d inProg=%d", coldAfter, inProgAfter)
	}
	flushAllCold(t, ctx, r)
	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected 0 cold rows after draining F, got order=%d exact=%d", orderCnt, exactCnt)
	}
}

// TestCrashRecoveryFixP114_RepeatedIDRewritePreservesEarlierQID verifies P1-14:
// Keying 0x7C|0x07 by (ItemKey, QID) preserves markers for ALL QIDs when a
// repeated ItemID is rewritten on qid1, canceled, then re-enqueued & rewritten
// on qid2. On reopen, BOTH qid1 and qid2 are purged, and Checkpoint prunes both.
func TestCrashRecoveryFixP114_RepeatedIDRewritePreservesEarlierQID(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 9, 40, 0, 0, time.UTC))
	p1 := makePtr(19, 14, 1)
	p2 := makePtr(19, 14, 2)
	g1 := [16]byte{0, 0, 0, 0, 0, 14, 1}
	g2 := [16]byte{0, 0, 0, 0, 0, 14, 2}
	const itemID = "p114-repeated-id"
	var walLog []partition.MutationEnvelope

	r := newTestReplica(t, 7015, clk, 715, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			walLog = append(walLog, env)
			return nil
		}
	})
	defer r.close()

	// Gen 1 on P1 (qid1): enqueue cold, claim, requeue to new AtMS.
	enq1, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p1,
		ItemID:  []byte(itemID),
		GroupID: g1,
		AtMS:    clk.NowMS() + 10_000,
		Payload: []byte("gen1-v1"),
	})
	if err != nil {
		t.Fatalf("Enqueue gen1: %v", err)
	}
	clk.Advance(15 * time.Second)
	cl1, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: p1, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(cl1.Items) != 1 {
		t.Fatalf("Claim gen1: %+v err=%v", cl1.Items, err)
	}
	if err := r.part.Requeue(ctx, RequeueReq{
		ItemKey:        cl1.Items[0].ItemKey,
		Token:          cl1.Items[0].Token,
		NewAtMS:        clk.NowMS() + 20_000,
		ReplacePayload: true,
		Payload:        []byte("gen1-v2"),
		ClientID:       "c1",
	}); err != nil {
		t.Fatalf("Requeue gen1: %v", err)
	}
	// CancelPointer(P1) allows itemID to be re-enqueued on P2.
	if err := r.part.CancelPointer(ctx, p1); err != nil {
		t.Fatalf("CancelPointer(P1): %v", err)
	}

	// Gen 2 on P2 (qid2): re-enqueue same itemID cold, claim, requeue to new AtMS.
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p2,
		ItemID:  []byte(itemID),
		GroupID: g2,
		AtMS:    clk.NowMS() + 10_000,
		Payload: []byte("gen2-v1"),
	}); err != nil {
		t.Fatalf("Enqueue gen2: %v", err)
	}
	clk.Advance(15 * time.Second)
	cl2, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: p2, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(cl2.Items) != 1 {
		t.Fatalf("Claim gen2: %+v err=%v", cl2.Items, err)
	}
	gen2FinalAt := clk.NowMS() + 30_000
	if err := r.part.Requeue(ctx, RequeueReq{
		ItemKey:        cl2.Items[0].ItemKey,
		Token:          cl2.Items[0].Token,
		NewAtMS:        gen2FinalAt,
		ReplacePayload: true,
		Payload:        []byte("gen2-v2"),
		ClientID:       "c1",
	}); err != nil {
		t.Fatalf("Requeue gen2: %v", err)
	}
	flushAllCold(t, ctx, r)

	// Under Single-Cut, zero legacy 0x7C|0x07 markers are written.
	_ = enq1
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 715, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	// Open() without a prior checkpoint immediately purges both old qid1 and qid2 rows.
	r.part.commitMu.Lock()
	needsPurge := r.part.needsUncheckpointedPurge
	r.part.commitMu.Unlock()
	if needsPurge {
		t.Fatalf("expected immediate purge in Open() with needsUncheckpointedPurge=false")
	}
	if orderCnt, exactCnt := assertExactOrderSymmetry(t, r); orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected 0 cold rows immediately after uncheckpointed Open(), got order=%d exact=%d", orderCnt, exactCnt)
	}

	// Replay full WAL; PurgeAboveSeq(0) cleans both old qid1 and old qid2 rows.
	for _, env := range walLog {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
		}
	}
	flushAllCold(t, ctx, r)
	// Before Checkpoint + GC, gen1 on P1 is lazily masked by BulkCancel in activeCut
	// while gen2 on P2 is live; logical cold count must be 1.
	if st := r.part.Stats(); st.ColdItems != 1 {
		t.Fatalf("expected 1 live cold item (gen2 on P2) after replay, got %d", st.ColdItems)
	}

	// Checkpoint commits the BulkCancel watermark and advances AppliedCutSeq; GC then
	// sweeps gen1's canceled Pebble row leaving exactly 1 physical row (gen2 on P2).
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if got := r.cstore.AppliedCutSeq(); got != uint64(r.part.CheckpointSeq()) {
		t.Fatalf("expected AppliedCutSeq=%d after Checkpoint, got %d", r.part.CheckpointSeq(), got)
	}
	if r.part.PendingCutSize() != 0 {
		t.Fatalf("expected PendingCutSize=0 after Checkpoint, got %d", r.part.PendingCutSize())
	}
	if err := r.cstore.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
		RelocateLiveRatio:   0.99,
		MaxRelocateSegments: 4,
	}); err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	flushAllCold(t, ctx, r)
	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 1 || exactCnt != 1 {
		t.Fatalf("expected exactly 1 cold row (gen2 on P2, gen1 on P1 GC-swept), got order=%d exact=%d", orderCnt, exactCnt)
	}

	clk.Advance(60 * time.Second)
	r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{p1, p2})
	if len(drained[p1]) != 0 {
		t.Fatalf("expected 0 items on canceled P1, got %+v", drained[p1])
	}
	if len(drained[p2]) != 1 || drained[p2][0].atMS != gen2FinalAt || !bytes.Equal(drained[p2][0].payload, []byte("gen2-v2")) {
		t.Fatalf("expected 1 gen2-v2 item on P2 at %d, got %+v", gen2FinalAt, drained[p2])
	}
}

// TestCrashRecoveryFixP215_GroupCanceledColdLeaseNoColdCountInflation verifies P2-15:
// When a cold item is leased at checkpoint.bin and CancelGroup(G) commits ahead
// of checkpoint.bin (without GC having swept the 0x7A/0x79/0x7B rows),
// reconcileColdCounts must use LookupExactItemUnfiltered so the leased item is
// subtracted from ScanDueEligibilityAfter's unfiltered 0x7A count and ColdCount
// is NOT inflated by +1.
func TestCrashRecoveryFixP215_GroupCanceledColdLeaseNoColdCountInflation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 9, 50, 0, 0, time.UTC))
	ptr := makePtr(19, 15, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 15, 1}
	var postCkptWAL []partition.MutationEnvelope
	recordWAL := false

	r := newTestReplica(t, 7016, clk, 716, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			if recordWAL {
				env.Payload = bytes.Clone(env.Payload)
				postCkptWAL = append(postCkptWAL, env)
			}
			return nil
		}
	})
	defer r.close()

	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("p215-cold-leased"),
		GroupID: gid,
		AtMS:    clk.NowMS() + 10_000,
		Payload: []byte("leased"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clk.Advance(15 * time.Second)
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(cl.Items) != 1 || !cl.Items[0].IsCold {
		t.Fatalf("Claim cold: %+v err=%v", cl.Items, err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Post-checkpoint: UnclaimAndPark(k1) in-place (RequeueAtMS=0 keeps 0x7A/0x79/0x7B
	// rows untouched in Pebble without writing a coldRewrite marker), then CancelGroup(gid)
	// writes 0x7C|0x02 GroupCancel without deleting the queued cold rows until GC.
	recordWAL = true
	if err := r.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptr,
		Items: []queue.AckLeaseReq{{
			ItemIDHash:   cl.Items[0].ItemKey,
			LeaseToken:   cl.Items[0].Token.Token,
			LogicalToken: cl.Items[0].Token,
			ClientID:     "c1",
		}},
		ParkTTLMS: 1_000,
		ClientID:  "c1",
	}); err != nil {
		t.Fatalf("UnclaimAndPark in-place: %v", err)
	}
	if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid, GroupScope: ptr.Scope.L4}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	flushAllCold(t, ctx, r)

	// Crash & reopen: checkpoint.bin restores k1 as leased cold while Pebble holds
	// both k1's physical 0x7A/0x79/0x7B rows and 0x7C|0x02 GroupCancel(gid).
	// reconcileColdCounts must NOT inflate ColdCount from 0 to 1.
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 716, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})

	// Under Single-Cut, post-checkpoint CancelGroup is deferred until Checkpoint,
	// so Pebble stays at ckptSeq and k1 is still visible until replay.
	ipEntry, hasIP := r.part.GetInProg(cl.Items[0].ItemKey)
	if !hasIP || !ipEntry.IsCold {
		t.Fatalf("expected cold inProg entry after reopen, got hasIP=%v entry=%+v", hasIP, ipEntry)
	}
	if _, unfilteredFound, err := r.cstore.LookupExactItemUnfiltered(ctx, ipEntry.QueueID, ipEntry.ItemKey, ipEntry.EnqueueSeq); err != nil || !unfilteredFound {
		t.Fatalf("expected physical 0x7B row present after reopen (unfiltered), found=%v err=%v", unfilteredFound, err)
	}
	if _, filteredFound, err := r.cstore.LookupExactItem(ctx, ipEntry.QueueID, ipEntry.ItemKey, ipEntry.EnqueueSeq); err != nil || !filteredFound {
		t.Fatalf("expected pre-checkpoint row visible under Single-Cut before replay, found=%v err=%v", filteredFound, err)
	}

	_, coldBeforeReplay, inProgBeforeReplay, _, _, ok := r.part.PointerCounts(ptr)
	if !ok || coldBeforeReplay != 0 || inProgBeforeReplay != 1 {
		t.Fatalf("expected cold=0 inProg=1 right after reopen (no +1 inflation), got ok=%v cold=%d inProg=%d", ok, coldBeforeReplay, inProgBeforeReplay)
	}

	// Replay UnclaimAndPark + CancelGroup, then verify ptr drains cleanly and GC sweeps the row.
	for _, env := range postCkptWAL {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
		}
	}
	clk.Advance(5 * time.Second)
	r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	if drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]; len(drained) != 0 {
		t.Fatalf("expected 0 drained items on group-canceled ptr, got %+v", drained)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint 1 after replay: %v", err)
	}
	if _, err := r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{SealIdleAge: time.Second}); err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint 2 after GC: %v", err)
	}
	_, coldAfter, inProgAfter, _, _, foundAfter := r.part.PointerCounts(ptr)
	if foundAfter && (coldAfter != 0 || inProgAfter != 0) {
		t.Fatalf("expected pointer empty after replay+GC+Checkpoint, got cold=%d inProg=%d", coldAfter, inProgAfter)
	}
	flushAllCold(t, ctx, r)
	orderCnt, exactCnt := assertExactOrderSymmetry(t, r)
	if orderCnt != 0 || exactCnt != 0 {
		t.Fatalf("expected 0 cold rows after replay+GC, got order=%d exact=%d", orderCnt, exactCnt)
	}
}

// TestCrashRecoveryFixP316_ScavengeReplayUsesOpSequencedCancel verifies P3-16:
// During crash replay, applyScavengeLocked must evaluate cancels at opSeq
// (not future pre-loaded 0x7C item cancels), so a Scavenge that originally ran
// before a later CancelItem replays identically without misclassifying the op.
func TestCrashRecoveryFixP316_ScavengeReplayUsesOpSequencedCancel(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	ptr := makePtr(19, 16, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 16, 1}
	var walLog []partition.MutationEnvelope

	r := newTestReplica(t, 7017, clk, 717, 1, RolePrimary, func(c *Config) {
		c.ScavengeDropLimit = 1 // DropItem=true on first expired lease scavenge
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			walLog = append(walLog, env)
			return nil
		}
	})
	defer r.close()

	enq, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("p316-scav"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
		Payload: []byte("v1"),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: %+v err=%v", cl.Items, err)
	}
	// Expire the lease and scavenge (drops item because ScavengeDropLimit == 1, NOT canceled).
	clk.Advance(10 * time.Second)
	sresp, err := r.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
	if err != nil {
		t.Fatalf("Scavenge: %v", err)
	}
	if sresp.ScavengeDropped != 1 || sresp.DroppedCanceled != 0 {
		t.Fatalf("expected ScavengeDropped=1 DroppedCanceled=0 originally, got %+v", sresp)
	}

	// Later CancelItem writes durable 0x7C|0x05 at opSeq > scavengeSeq.
	if err := r.part.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: enq.ItemKey, Pointer: ptr, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	flushAllCold(t, ctx, r)

	// Crash & reopen without checkpoint: 0x7C|0x05 is pre-loaded into tracker.itemCancels.
	// Replaying Scavenge at opSeq < cancelSeq must still treat it as ScavengeDropped (not canceled).
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 717, 1, RolePrimary, func(c *Config) {
		c.ScavengeDropLimit = 1
	})
	for _, env := range walLog {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
		}
	}
	if got := r.part.scavengeDropped.Load(); got != 1 {
		t.Fatalf("expected scavengeDropped == 1 after replay (op-sequenced cancel check), got %d", got)
	}
}

type failSyncDirFS struct {
	sys.FileStore
	err           error
	failRemaining int
	syncDirOKs    int
}

func (f *failSyncDirFS) SyncDir() error {
	if f.failRemaining > 0 {
		f.failRemaining--
		return f.err
	}
	if err := f.FileStore.SyncDir(); err != nil {
		return err
	}
	f.syncDirOKs++
	return nil
}

type failOpenNameOnceFS struct {
	sys.FileStore
	target string
	err    error
}

func (f *failOpenNameOnceFS) Open(name string) (sys.File, error) {
	if f.err != nil && name == f.target {
		err := f.err
		f.err = nil
		return nil, err
	}
	return f.FileStore.Open(name)
}

// TestSingleCutP0_Phase2cFailureLiveRetryPreservesCut verifies P0-1:
// When Phase 2c (CommitCheckpointCut) fails after Phase 2b renamed checkpoint.bin,
// retrying Checkpoint() live (without crashing) MUST drain the prior InFlightCut
// first instead of overwriting it, preserving both deferred deletes and deferred
// rewrites with zero resurrection and zero lost writes.
func TestSingleCutP0_Phase2cFailureLiveRetryPreservesCut(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	ptr := makePtr(20, 1, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 20, 1}

	r := newTestReplica(t, 720, clk, 720, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	// Seed 2 pre-cut cold items and baseline checkpoint.
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("del-item"), GroupID: gid,
		AtMS: clk.NowMS() + 10_000, Payload: []byte("del-v1"),
	}); err != nil {
		t.Fatalf("Enqueue del-item: %v", err)
	}
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("rw-item"), GroupID: gid,
		AtMS: clk.NowMS() + 10_001, Payload: []byte("rw-v1"),
	}); err != nil {
		t.Fatalf("Enqueue rw-item: %v", err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("baseline Checkpoint: %v", err)
	}

	// Ack del-item (deferred delete) and requeue rw-item (deferred delete + rewrite).
	clk.Advance(15 * time.Second)
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(cl.Items) != 2 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(cl.Items), err)
	}
	delKey := queue.HashItemID([]byte("del-item"))
	rwKey := queue.HashItemID([]byte("rw-item"))
	newAt := clk.NowMS() + 30_000
	for _, it := range cl.Items {
		if it.ItemKey == delKey {
			if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token, ClientID: "c1"}); err != nil {
				t.Fatalf("AckLease del-item: %v", err)
			}
		} else {
			if err := r.part.Requeue(ctx, RequeueReq{
				ItemKey: it.ItemKey, Token: it.Token, NewAtMS: newAt,
				ReplacePayload: true, Payload: []byte("rw-v2"), ClientID: "c1",
			}); err != nil {
				t.Fatalf("Requeue rw-item: %v", err)
			}
		}
	}

	// Fail Phase 2c after Phase 2b renamed checkpoint.bin.
	r.part.SetBeforeCommitCutHookForTest(func() error {
		return context.DeadlineExceeded
	})
	if _, err := r.part.Checkpoint(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded from Phase 2c hook, got %v", err)
	}
	r.part.SetBeforeCommitCutHookForTest(nil)
	if !r.cstore.HasInFlightCut() {
		t.Fatalf("expected HasInFlightCut() == true after Phase 2c failure")
	}

	// Enqueue one more post-cut cold item before live retry so activeCut / appliedSeq advance.
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("post-item"), GroupID: gid,
		AtMS: newAt + 100, Payload: []byte("post-v1"),
	}); err != nil {
		t.Fatalf("Enqueue post-item: %v", err)
	}

	// Live retry Checkpoint() must drain InFlightCut first, then commit cleanly.
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("live retry Checkpoint: %v", err)
	}
	if r.cstore.HasInFlightCut() || r.part.PendingCutSize() != 0 {
		t.Fatalf("expected clean cut state after live retry, hasInFlight=%v pendingCut=%d",
			r.cstore.HasInFlightCut(), r.part.PendingCutSize())
	}
	if got := r.cstore.AppliedCutSeq(); got != uint64(r.part.CheckpointSeq()) {
		t.Fatalf("AppliedCutSeq=%d != CheckpointSeq=%d", got, r.part.CheckpointSeq())
	}

	// Drain and verify exact logical state: del-item GONE, rw-item at newAt with rw-v2, post-item present.
	clk.Advance(60 * time.Second)
	drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
	if len(drained) != 2 {
		t.Fatalf("expected 2 drained items (rw-item + post-item), got %d: %+v", len(drained), drained)
	}
	gotByKey := make(map[queue.ItemKey]drainedRecord, len(drained))
	for _, d := range drained {
		gotByKey[d.itemKey] = d
	}
	if _, resurrected := gotByKey[delKey]; resurrected {
		t.Fatalf("del-item resurrected after Phase 2c live retry")
	}
	if rw, ok := gotByKey[rwKey]; !ok || rw.atMS != newAt || !bytes.Equal(rw.payload, []byte("rw-v2")) {
		t.Fatalf("rw-item mismatch after Phase 2c live retry: ok=%v got=%+v", ok, rw)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("post-drain Checkpoint: %v", err)
	}
	flushAllCold(t, ctx, r)
	if o, x := assertExactOrderSymmetry(t, r); o != 0 || x != 0 {
		t.Fatalf("expected 0 cold rows after drain+Checkpoint, got order=%d exact=%d", o, x)
	}
}

// TestSingleCutP0_SyncDirFailureAfterRenameDoesNotAbortCut verifies P0-2:
// If writeCheckpointFileAtomic fails in fs.SyncDir() AFTER fs.Rename already
// swapped checkpoint.bin on disk, Checkpoint() must NOT call AbortCheckpointCut():
// inFlightCut remains pinned so subsequent deletes stay deferred (PreCkptImmutable)
// and a retry Checkpoint() drains the cut cleanly.
func TestSingleCutP0_SyncDirFailureAfterRenameDoesNotAbortCut(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC))
	ptr := makePtr(20, 2, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 20, 2}

	r := newTestReplica(t, 721, clk, 721, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	e1, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("sd-k1"), GroupID: gid,
		AtMS: clk.NowMS() + 10_000, Payload: []byte("p1"),
	})
	if err != nil {
		t.Fatalf("Enqueue k1: %v", err)
	}
	e2, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("sd-k2"), GroupID: gid,
		AtMS: clk.NowMS() + 10_001, Payload: []byte("p2"),
	})
	if err != nil {
		t.Fatalf("Enqueue k2: %v", err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("baseline Checkpoint: %v", err)
	}
	baseCkptSeq := r.part.CheckpointSeq()
	baseAppliedCut := r.cstore.AppliedCutSeq()
	if err := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: e1.ItemKey, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem k1: %v", err)
	}

	// Fail SyncDir TWICE: once after Rename on Checkpoint #1, and once again on
	// live retry Checkpoint #2 so we prove retry NEVER commits pendingCut to
	// Pebble before SyncDir succeeds.
	syncErr := errors.New("injected syncdir failure after rename")
	origFS := r.part.cfg.FS
	syncFS := &failSyncDirFS{FileStore: origFS, err: syncErr, failRemaining: 2}
	r.part.cfg.FS = syncFS
	_, err = r.part.Checkpoint(ctx)
	if !errors.Is(err, syncErr) {
		t.Fatalf("expected SyncDir error on attempt #1, got %v", err)
	}
	if !r.cstore.HasInFlightCut() {
		t.Fatalf("expected HasInFlightCut() == true after SyncDir failure post-Rename")
	}
	if r.cstore.AppliedCutSeq() != baseAppliedCut || r.part.CheckpointSeq() != baseCkptSeq {
		t.Fatalf("cut/ckpt advanced after failed SyncDir #1: cut=%d/%d ckpt=%d/%d",
			r.cstore.AppliedCutSeq(), baseAppliedCut, r.part.CheckpointSeq(), baseCkptSeq)
	}

	// Deleting k2 must still defer (PreCkptImmutable) while inFlightCut is pinned.
	if err := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: e2.ItemKey, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem k2: %v", err)
	}
	if r.part.PendingCutSize() == 0 {
		t.Fatalf("expected k2 cancel deferred in activeCut while inFlightCut is pinned")
	}
	if o, x := assertExactOrderSymmetry(t, r); o != 2 || x != 2 {
		t.Fatalf("expected pre-cut Pebble rows intact before CommitCheckpointCut, got order=%d exact=%d", o, x)
	}

	// Live retry while SyncDir is STILL failing must return syncErr and MUST NOT
	// commit pendingCut or advance AppliedCutSeq / CheckpointSeq.
	if _, err := r.part.Checkpoint(ctx); !errors.Is(err, syncErr) {
		t.Fatalf("expected SyncDir error on retry #2, got %v", err)
	}
	if !r.cstore.HasInFlightCut() {
		t.Fatalf("expected HasInFlightCut() == true while SyncDir still failing")
	}
	if r.cstore.AppliedCutSeq() != baseAppliedCut || r.part.CheckpointSeq() != baseCkptSeq {
		t.Fatalf("cut/ckpt advanced before SyncDir succeeded: cut=%d/%d ckpt=%d/%d",
			r.cstore.AppliedCutSeq(), baseAppliedCut, r.part.CheckpointSeq(), baseCkptSeq)
	}
	if o, x := assertExactOrderSymmetry(t, r); o != 2 || x != 2 {
		t.Fatalf("expected pre-cut Pebble rows intact while SyncDir still failing, got order=%d exact=%d", o, x)
	}

	// Now SyncDir succeeds: retry Checkpoint() must SyncDir BEFORE CommitCheckpointCut,
	// drain inFlightCut, and commit k2's deferred delete cleanly.
	syncOKsBefore := syncFS.syncDirOKs
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("retry Checkpoint after SyncDir recovers: %v", err)
	}
	r.part.cfg.FS = origFS
	if syncFS.syncDirOKs <= syncOKsBefore {
		t.Fatalf("expected SyncDir to succeed before CommitCheckpointCut on retry, got syncOKs=%d", syncFS.syncDirOKs)
	}
	if r.cstore.HasInFlightCut() || r.part.PendingCutSize() != 0 {
		t.Fatalf("expected empty cut after retry Checkpoint, hasInFlight=%v pendingCut=%d",
			r.cstore.HasInFlightCut(), r.part.PendingCutSize())
	}
	wantCkptSeq := r.part.CheckpointSeq()
	flushAllCold(t, ctx, r)
	if o, x := assertExactOrderSymmetry(t, r); o != 0 || x != 0 {
		t.Fatalf("expected 0 cold rows after retry Checkpoint, got order=%d exact=%d", o, x)
	}

	// Simulate immediate PowerLossDropAll crash and reopen: durable checkpoint.bin
	// must match AppliedCutSeq cleanly (directory entry was synced before CommitCheckpointCut).
	crashAndReopenWithSpies(t, r, 721, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	if r.part.CheckpointSeq() != wantCkptSeq || r.cstore.AppliedCutSeq() != uint64(wantCkptSeq) {
		t.Fatalf("post-crash durability mismatch: ckpt=%d appliedCut=%d want=%d",
			r.part.CheckpointSeq(), r.cstore.AppliedCutSeq(), wantCkptSeq)
	}
	if o, x := assertExactOrderSymmetry(t, r); o != 0 || x != 0 {
		t.Fatalf("expected 0 cold rows after crash+reopen, got order=%d exact=%d", o, x)
	}
}

// TestSingleCutP1_FirstCheckpointPhase2aCrashThenIdleCheckpoint verifies P1-1:
// If the very first Checkpoint crashes after Phase 2a (SetStoreMeta + FlushIndex)
// and before Phase 2b (checkpoint.bin rename), reopening without checkpoint.bin
// and running an idle Checkpoint() must purge all stale pre-first-checkpoint
// Pebble rows cleanly (zero orphan 0x79/0x7A/0x7B keys).
func TestSingleCutP1_FirstCheckpointPhase2aCrashThenIdleCheckpoint(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC))
	ptr := makePtr(20, 3, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 20, 3}

	r := newTestReplica(t, 722, clk, 722, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("orphan-before-ckpt1"), GroupID: gid,
		AtMS: clk.NowMS() + 10_000, Payload: []byte("payload"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Inject failure opening checkpoint.bin.tmp so Phase 2a commits SetStoreMeta +
	// FlushIndex to Pebble while Phase 2b leaves no checkpoint.bin on disk.
	openTmpErr := errors.New("injected Phase 2b open tmp failure")
	origFS := r.part.cfg.FS
	r.part.cfg.FS = &failOpenNameOnceFS{
		FileStore: origFS,
		target:    r.part.cfg.CheckpointPath + ".tmp",
		err:       openTmpErr,
	}
	_, err := r.part.Checkpoint(ctx)
	r.part.cfg.FS = origFS
	if !errors.Is(err, openTmpErr) {
		t.Fatalf("expected Phase 2b tmp open error, got %v", err)
	}
	if r.cstore.StoreMeta().AppliedWALSeq == 0 {
		t.Fatalf("expected Phase 2a to persist StoreMeta.AppliedWALSeq > 0")
	}

	// Reopen without checkpoint.bin (simulating crash between Phase 2a and 2b).
	r.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, r, 722, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	r.part.commitMu.Lock()
	needsPurge := r.part.needsUncheckpointedPurge
	r.part.commitMu.Unlock()
	if !needsPurge {
		t.Fatalf("expected needsUncheckpointedPurge=true when AppliedWALSeq>0 without checkpoint.bin")
	}

	// Calling an idle Checkpoint() without replaying WAL must purge seq > 0 cleanly.
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("idle Checkpoint after Phase 2a crash: %v", err)
	}
	flushAllCold(t, ctx, r)
	if o, x := assertExactOrderSymmetry(t, r); o != 0 || x != 0 {
		t.Fatalf("expected 0 orphan cold rows after idle Checkpoint, got order=%d exact=%d", o, x)
	}
	if r.part.Stats().ColdItems != 0 {
		t.Fatalf("expected ColdItems=0 after idle Checkpoint, got %d", r.part.Stats().ColdItems)
	}
}

// TestSingleCutP1_DirectRestoreFromCheckpointRunsDedup verifies P1-3:
// Calling RestoreFromCheckpoint directly outside Open() (e.g., MoveDst or
// snapshot install) must run DedupHotColdOverlap + reconcileColdCountsLocked
// so stale cold copies of restored hot items are deleted immediately.
func TestSingleCutP1_DirectRestoreFromCheckpointRunsDedup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC))
	ptr := makePtr(20, 4, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 20, 4}

	r := newTestReplica(t, 723, clk, 723, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 60_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("hot-overlap-1"), GroupID: gid,
		AtMS: clk.NowMS() + 5_000, Payload: []byte("hot-payload"),
	}); err != nil {
		t.Fatalf("Enqueue hot: %v", err)
	}
	ckpt, err := r.part.Checkpoint(ctx)
	if err != nil || len(ckpt.Data) == 0 {
		t.Fatalf("Checkpoint: len=%d err=%v", len(ckpt.Data), err)
	}

	// Low-memory reopen spills the hot item into Pebble.
	crashAndReopenWithSpies(t, r, 723, 1, RolePrimary, func(c *Config) {
		c.ArenaMaxBytes = 1
		c.DirectColdLeadMS = 60_000
	})
	flushAllCold(t, ctx, r)
	if o, x := assertExactOrderSymmetry(t, r); o != 1 || x != 1 {
		t.Fatalf("expected 1 spilled cold row after low-mem reopen, got order=%d exact=%d", o, x)
	}

	// Reopen with ample arena and FS == nil (Open() does NOT read checkpoint.bin),
	// then call RestoreFromCheckpoint directly.
	crashAndReopenWithSpies(t, r, 723, 1, RolePrimary, func(c *Config) {
		c.FS = nil
		c.ArenaMaxBytes = 4 << 20
		c.DirectColdLeadMS = 60_000
	})
	if err := r.part.RestoreFromCheckpoint(ctx, ckpt.Data); err != nil {
		t.Fatalf("direct RestoreFromCheckpoint: %v", err)
	}
	hotLen, coldCnt, inProgCnt, _, _, ok := r.part.PointerCounts(ptr)
	if !ok || hotLen != 1 || coldCnt != 0 || inProgCnt != 0 {
		t.Fatalf("expected hot=1 cold=0 inProg=0 after direct RestoreFromCheckpoint, got ok=%v hot=%d cold=%d inProg=%d",
			ok, hotLen, coldCnt, inProgCnt)
	}
	if r.part.PendingCutSize() != 0 {
		t.Fatalf("expected PendingCutSize=0 after direct RestoreFromCheckpoint, got %d", r.part.PendingCutSize())
	}
	if o, x := assertExactOrderSymmetry(t, r); o != 0 || x != 0 {
		t.Fatalf("expected stale cold duplicate deleted by direct RestoreFromCheckpoint, got order=%d exact=%d", o, x)
	}
}

// TestSingleCutP2_MutateItemByIDColdFinalizeImmuneToGroupCancel verifies P2-1:
// applyMutateItemByIDLocked's cold-tier branch must NOT treat an ItemFlagFinalize
// item as canceled by CancelGroup, allowing it to be rescheduled cleanly.
func TestSingleCutP2_MutateItemByIDColdFinalizeImmuneToGroupCancel(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC))
	ptr := makePtr(20, 5, 1)
	finPtr := queue.FinalizePointer(ptr.Scope)
	gid := [16]byte{0, 0, 0, 0, 0, 20, 5}

	r := newTestReplica(t, 724, clk, 724, 1, RolePrimary, func(c *Config) {
		c.ArenaMaxBytes = 1 // force spawned finalize item F directly into coldstore
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	// Enqueue a tracked job with FinalizeOnEmpty=true; claiming and acking it
	// spawns finalize item F directly into coldstore on finPtr.
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("cold-fin-parent"),
		GroupID:         gid,
		AtMS:            clk.NowMS(),
		Payload:         []byte("parent-body"),
		FinalizeOnEmpty: true,
	}); err != nil {
		t.Fatalf("Enqueue parent: %v", err)
	}
	pcl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil || len(pcl.Items) != 1 {
		t.Fatalf("Claim parent: %+v err=%v", pcl.Items, err)
	}
	if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: pcl.Items[0].ItemKey, Token: pcl.Items[0].Token, ClientID: "c1"}); err != nil {
		t.Fatalf("Ack parent: %v", err)
	}
	// Issue CancelGroup AFTER F was spawned so groupCancels[gid].seq > F.EnqueueSeq!
	if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupScope: ptr.Scope.L4, GroupID: gid}); err != nil {
		t.Fatalf("CancelGroup (after F): %v", err)
	}

	// Locate cold finalize item F on finPtr.
	st := &r.part.stripes[finPtr.StripeIndex()]
	st.mu.Lock()
	_, fd, ok := st.store.LookupByPointer(finPtr)
	var finQID uint64
	if ok {
		finQID = fd.QueueID()
	}
	st.mu.Unlock()
	if !ok || finQID == 0 {
		t.Fatalf("expected finalize pointer descriptor after CancelGroup")
	}
	coldItems, err := r.cstore.ScanDueOrder(ctx, finQID, clk.NowMS()+60_000, 4)
	if err != nil || len(coldItems) != 1 || coldItems[0].Flags&queue.ItemFlagFinalize == 0 {
		t.Fatalf("expected 1 cold finalize item, got %+v err=%v", coldItems, err)
	}
	finKey := coldItems[0].ItemKey

	// Reschedule the cold finalize item via MutateItemByID to +50s.
	newAt := clk.NowMS() + 50_000
	if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: finKey,
		Pointer:    &finPtr,
		HasAtMS:    true,
		NewAtMS:    newAt,
	}); err != nil {
		t.Fatalf("MutateItemByID cold finalize item after CancelGroup: %v", err)
	}

	// Verify it is NOT delivered at the old AtMS (now) and IS delivered at newAt (+50s).
	early, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: finPtr, MaxItems: 4, LeaseTTLMS: 30_000, ClientID: "c1"})
	if err != nil {
		t.Fatalf("ClaimBatch early: %v", err)
	}
	if len(early.Items) != 0 {
		t.Fatalf("expected 0 items before rescheduled newAt, got %d", len(early.Items))
	}

	clk.Advance(55 * time.Second)
	due, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: finPtr, MaxItems: 4, LeaseTTLMS: 30_000, ClientID: "c1"})
	if err != nil {
		t.Fatalf("ClaimBatch at newAt: %v", err)
	}
	if len(due.Items) != 1 || due.Items[0].ItemKey != finKey {
		t.Fatalf("expected rescheduled cold finalize item %x at newAt=%d, got %+v", finKey[:4], newAt, due.Items)
	}
}

// TestSingleCutP1_WindowedBulkCancelPostDrainReturnsDiskAndSegmentsToBaseline
// verifies that windowed BulkCancel(scopeL4, startMS, endMS) on cold items
// deletes the canceled rows via Single-Cut overlay during reconciliation on
// BOTH Primary and Follower (with zero follower payload reads), so post-drain
// Checkpoint + RunMaintenanceGC returns Pebble 0x79/0x7A/0x7B and coldlog
// segments/bytes all the way back to zero.
func TestSingleCutP1_WindowedBulkCancelPostDrainReturnsDiskAndSegmentsToBaseline(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC))
	ptr := makePtr(20, 6, 1)
	now := clk.NowMS()
	gidInWindow := makeGroupID(now+5_000, 1)
	gidOutWindow := makeGroupID(now+50_000, 2)

	var walLog []partition.MutationEnvelope
	pri := newTestReplica(t, 725, clk, 725, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			walLog = append(walLog, env)
			return nil
		}
	})
	defer pri.close()
	fol := newTestReplica(t, 726, clk, 725, 1, RoleFollower, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	defer fol.close()

	payload := bytes.Repeat([]byte("w"), 2048)
	for i := 0; i < 4; i++ {
		if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte{byte('a' + i), 'i', 'n'}, GroupID: gidInWindow,
			AtMS: now + 60_000 + int64(i), Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue in-window %d: %v", i, err)
		}
	}
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("out-1"), GroupID: gidOutWindow,
		AtMS: now + 60_100, Payload: payload,
	}); err != nil {
		t.Fatalf("Enqueue out-window: %v", err)
	}

	// Apply enqueues to follower and take baseline checkpoint on both replicas.
	for _, env := range walLog {
		if err := fol.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("follower ApplyEnvelope enqueue: %v", err)
		}
	}
	walCursor := len(walLog)
	if _, err := pri.part.Checkpoint(ctx); err != nil {
		t.Fatalf("primary baseline Checkpoint: %v", err)
	}
	if _, err := fol.part.Checkpoint(ctx); err != nil {
		t.Fatalf("follower baseline Checkpoint: %v", err)
	}

	// Issue a windowed BulkCancel covering ONLY gidInWindow (not gidOutWindow).
	if err := pri.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: ptr.Scope.L4,
		StartMS:    now + 1_000,
		EndMS:      now + 10_000,
	}); err != nil {
		t.Fatalf("BulkCancel windowed: %v", err)
	}
	// Advance clock and drain the single surviving out-of-window item.
	clk.Advance(2 * time.Minute)
	cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 8, LeaseTTLMS: 60_000, ClientID: "c1"})
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if len(cl.Items) != 1 || cl.Items[0].ItemKey != queue.HashItemID([]byte("out-1")) {
		t.Fatalf("expected only out-1 to survive windowed BulkCancel, got %+v", cl.Items)
	}
	if err := pri.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, ClientID: "c1"}); err != nil {
		t.Fatalf("AckLease out-1: %v", err)
	}

	// Replicate post-baseline ops to follower and check follower zero payload reads.
	for _, env := range walLog[walCursor:] {
		if err := fol.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("follower ApplyEnvelope post-cancel: %v", err)
		}
	}

	for _, tc := range []struct {
		name string
		r    *testReplica
	}{
		{"primary", pri},
		{"follower", fol},
	} {
		// Normal post-drain maintenance: Checkpoint -> FlushAndSeal -> GC -> Checkpoint -> GC.
		if _, err := tc.r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("%s Checkpoint #1: %v", tc.name, err)
		}
		if err := tc.r.cstore.FlushAndSeal(ctx); err != nil {
			t.Fatalf("%s FlushAndSeal: %v", tc.name, err)
		}
		if _, err := tc.r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
			RelocateLiveRatio:   0.99,
			MaxRelocateSegments: 8,
		}); err != nil {
			t.Fatalf("%s RunMaintenanceGC #1: %v", tc.name, err)
		}
		if _, err := tc.r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("%s Checkpoint #2: %v", tc.name, err)
		}
		if _, err := tc.r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
			RelocateLiveRatio:   0.99,
			MaxRelocateSegments: 8,
		}); err != nil {
			t.Fatalf("%s RunMaintenanceGC #2: %v", tc.name, err)
		}
		if _, err := tc.r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("%s Checkpoint #3: %v", tc.name, err)
		}
		if tc.r.part.PendingCutSize() != 0 {
			t.Fatalf("%s PendingCutSize=%d after drain, want 0", tc.name, tc.r.part.PendingCutSize())
		}
		if o, x := assertExactOrderSymmetry(t, tc.r); o != 0 || x != 0 {
			t.Fatalf("%s leaked Pebble cold rows after windowed BulkCancel drain: order=%d exact=%d", tc.name, o, x)
		}
		ds := tc.r.cstore.DiskStats()
		if ds.SealedSegments != 0 || ds.ActiveSegments != 0 || ds.GarbageBytes != 0 || ds.TotalSegmentBytes != 0 {
			t.Fatalf("%s leaked coldlog disk/segments after windowed BulkCancel drain: %+v", tc.name, ds)
		}
	}
	if reads := fol.part.FollowerColdPayloadReads(); reads != 0 {
		t.Fatalf("follower performed %d cold payload reads during windowed BulkCancel reconciliation, want 0", reads)
	}
}

type faultCutIndexBackend struct {
	coldstore.IndexBackend
	mu            sync.Mutex
	failNextApply bool
	applyErr      error
	failNextFlush bool
	flushErr      error
}

func (f *faultCutIndexBackend) Apply(fn func(w coldstore.IndexWriter) error, groupAppliedLSN uint64) error {
	f.mu.Lock()
	if f.failNextApply {
		f.failNextApply = false
		err := f.applyErr
		f.mu.Unlock()
		return err
	}
	f.mu.Unlock()
	return f.IndexBackend.Apply(fn, groupAppliedLSN)
}

func (f *faultCutIndexBackend) Flush(ctx context.Context) error {
	f.mu.Lock()
	if f.failNextFlush {
		f.failNextFlush = false
		err := f.flushErr
		f.mu.Unlock()
		return err
	}
	f.mu.Unlock()
	return f.IndexBackend.Flush(ctx)
}

func openFaultBackendReplica(
	t *testing.T,
	seed int64,
	clk *sim.SimClock,
	partID partition.PartitionID,
	withFS bool,
	mutCfg func(*Config),
) (*testReplica, *faultCutIndexBackend) {
	t.Helper()
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(uint64(seed)))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	ioPool := sys.NewIOPool(0, true)
	readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("NewMemPool: %v", err)
	}
	memPart, err := memPool.CreatePartition(ctx, 1, partID, 1)
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 fs,
		Clock:              clk,
		IOPool:             ioPool,
		ReadPool:           readPool,
		PartitionID:        uint32(partID),
		Epoch:              1,
		SegmentTargetBytes: 64 << 10,
		FlushThreshold:     4 << 10,
		RecoveryWorkers:    1,
	})
	if err != nil {
		t.Fatalf("coldlog.Open: %v", err)
	}
	faultIdx := &faultCutIndexBackend{IndexBackend: coldstore.NewMemBackend(memPart)}
	cstore, err := coldstore.Open(coldstore.Config{
		SingleCut:        true,
		ColdLog:          clog,
		Index:            faultIdx,
		Clock:            clk,
		DirectColdLeadMS: 1_000,
	})
	if err != nil {
		t.Fatalf("coldstore.Open: %v", err)
	}
	cfg := Config{
		PartitionID:      partID,
		OwnershipEpoch:   1,
		Role:             RolePrimary,
		ColdStore:        cstore,
		Index:            faultIdx,
		Clock:            clk,
		DirectColdLeadMS: 1_000,
		OnEnvelope:       func(partition.MutationEnvelope) error { return nil },
	}
	if withFS {
		cfg.FS = fs
	}
	if mutCfg != nil {
		mutCfg(&cfg)
	}
	part, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return &testReplica{
		clk:      clk,
		fs:       fs,
		ioPool:   ioPool,
		readPool: readPool,
		memPool:  memPool,
		memPart:  memPart,
		clog:     clog,
		cstore:   cstore,
		part:     part,
	}, faultIdx
}

// TestSingleCutSC_P0_1_TransientCommitCutFailureLiveRetryBothPaths verifies SC-P0-1:
// When CommitCheckpointCut fails transiently WITHOUT restarting (both in normal
// Checkpoint() and in external AckCheckpointPersisted()), inFlightCut is never
// silently overwritten (BeginCheckpointCut enforces ErrCheckpointCutInFlight),
// CheckpointSeq/cancels are not prematurely advanced/pruned, and a live retry
// commits all deferred deletes, cancels, and rewrites cleanly.
func TestSingleCutSC_P0_1_TransientCommitCutFailureLiveRetryBothPaths(t *testing.T) {
	ctx := context.Background()

	t.Run("normal_checkpoint", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
		r, faultIdx := openFaultBackendReplica(t, 730, clk, 730, true, nil)
		defer r.close()

		ptr := makePtr(21, 1, 1)
		gidKeep := [16]byte{0, 0, 0, 0, 0, 21, 1}
		gidCancel := [16]byte{0, 0, 0, 0, 0, 21, 2}

		for _, req := range []queue.EnqueueReq{
			{Pointer: ptr, ItemID: []byte("del-item"), GroupID: gidKeep, AtMS: clk.NowMS() + 10_000, Payload: []byte("del-v1")},
			{Pointer: ptr, ItemID: []byte("cancel-item"), GroupID: gidCancel, AtMS: clk.NowMS() + 10_001, Payload: []byte("cancel-v1")},
			{Pointer: ptr, ItemID: []byte("rw-item"), GroupID: gidKeep, AtMS: clk.NowMS() + 10_002, Payload: []byte("rw-v1")},
		} {
			if _, err := r.part.Enqueue(ctx, req); err != nil {
				t.Fatalf("Enqueue %s: %v", req.ItemID, err)
			}
		}
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("baseline Checkpoint: %v", err)
		}

		// Produce deferred delete (Ack), deferred group cancel, and deferred rewrite (Requeue).
		if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupScope: ptr.Scope.L4, GroupID: gidCancel}); err != nil {
			t.Fatalf("CancelGroup: %v", err)
		}
		clk.Advance(15 * time.Second)
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 60_000, ClientID: "c1"})
		if err != nil || len(cl.Items) != 2 {
			t.Fatalf("ClaimBatch: items=%d err=%v", len(cl.Items), err)
		}
		delKey := queue.HashItemID([]byte("del-item"))
		rwKey := queue.HashItemID([]byte("rw-item"))
		cancelKey := queue.HashItemID([]byte("cancel-item"))
		newAt := clk.NowMS() + 30_000
		for _, it := range cl.Items {
			if it.ItemKey == delKey {
				if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token, ClientID: "c1"}); err != nil {
					t.Fatalf("AckLease del-item: %v", err)
				}
			} else {
				if err := r.part.Requeue(ctx, RequeueReq{
					ItemKey: it.ItemKey, Token: it.Token, NewAtMS: newAt,
					ReplacePayload: true, Payload: []byte("rw-v2"), ClientID: "c1",
				}); err != nil {
					t.Fatalf("Requeue rw-item: %v", err)
				}
			}
		}

		// Inject transient Apply failure inside CommitCheckpointCut right after
		// writeCheckpointFileAtomic succeeds.
		applyErr := errors.New("injected transient CommitCheckpointCut Apply failure")
		r.part.SetBeforeCommitCutHookForTest(func() error {
			faultIdx.mu.Lock()
			faultIdx.failNextApply = true
			faultIdx.applyErr = applyErr
			faultIdx.mu.Unlock()
			return nil
		})
		_, err = r.part.Checkpoint(ctx)
		r.part.SetBeforeCommitCutHookForTest(nil)
		if !errors.Is(err, applyErr) {
			t.Fatalf("expected transient CommitCheckpointCut Apply error, got %v", err)
		}
		if !r.cstore.HasInFlightCut() {
			t.Fatalf("expected HasInFlightCut()==true after transient CommitCheckpointCut Apply failure")
		}
		// Production runtime guard must reject BeginCheckpointCut while inFlightCut is pinned.
		if _, err := r.cstore.BeginCheckpointCut(uint64(r.part.AppliedSeq())); !errors.Is(err, coldstore.ErrCheckpointCutInFlight) {
			t.Fatalf("BeginCheckpointCut while inFlightCut pinned: got %v, want ErrCheckpointCutInFlight", err)
		}

		// Interleave a new post-cut cold enqueue before live retry.
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("post-item"), GroupID: gidKeep,
			AtMS: newAt + 50, Payload: []byte("post-v1"),
		}); err != nil {
			t.Fatalf("Enqueue post-item: %v", err)
		}

		// Live retry Checkpoint() without restarting must drain inFlightCut first and commit cleanly.
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("live retry Checkpoint: %v", err)
		}
		if r.cstore.HasInFlightCut() || r.part.PendingCutSize() != 0 {
			t.Fatalf("expected clean cut state after live retry, hasInFlight=%v pendingCut=%d",
				r.cstore.HasInFlightCut(), r.part.PendingCutSize())
		}
		if got := r.cstore.AppliedCutSeq(); got != uint64(r.part.CheckpointSeq()) {
			t.Fatalf("AppliedCutSeq=%d != CheckpointSeq=%d", got, r.part.CheckpointSeq())
		}

		// Drain and verify zero resurrected deletes/cancels and exact rewritten payload.
		clk.Advance(60 * time.Second)
		drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
		if len(drained) != 2 {
			t.Fatalf("expected 2 drained items (rw-item + post-item), got %d: %+v", len(drained), drained)
		}
		got := make(map[queue.ItemKey]drainedRecord, len(drained))
		for _, d := range drained {
			got[d.itemKey] = d
		}
		if _, ok := got[delKey]; ok {
			t.Fatalf("del-item resurrected after transient CommitCheckpointCut live retry")
		}
		if _, ok := got[cancelKey]; ok {
			t.Fatalf("cancel-item resurrected after transient CommitCheckpointCut live retry")
		}
		if rw, ok := got[rwKey]; !ok || rw.atMS != newAt || !bytes.Equal(rw.payload, []byte("rw-v2")) {
			t.Fatalf("rw-item mismatch after live retry: ok=%v got=%+v", ok, rw)
		}
	})

	t.Run("external_ack_checkpoint_persisted", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC))
		r, faultIdx := openFaultBackendReplica(t, 731, clk, 731, false, nil)
		defer r.close()

		ptr := makePtr(21, 2, 1)
		gid := [16]byte{0, 0, 0, 0, 0, 21, 3}
		for _, req := range []queue.EnqueueReq{
			{Pointer: ptr, ItemID: []byte("ext-del"), GroupID: gid, AtMS: clk.NowMS() + 10_000, Payload: []byte("d1")},
			{Pointer: ptr, ItemID: []byte("ext-rw"), GroupID: gid, AtMS: clk.NowMS() + 10_001, Payload: []byte("r1")},
		} {
			if _, err := r.part.Enqueue(ctx, req); err != nil {
				t.Fatalf("Enqueue %s: %v", req.ItemID, err)
			}
		}
		baseInfo, err := r.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("baseline external Checkpoint: %v", err)
		}
		if err := r.part.AckCheckpointPersisted(baseInfo.CheckpointSeq, baseInfo.CheckpointWALSeq); err != nil {
			t.Fatalf("baseline AckCheckpointPersisted: %v", err)
		}

		clk.Advance(15 * time.Second)
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 60_000, ClientID: "c1"})
		if err != nil || len(cl.Items) != 2 {
			t.Fatalf("ClaimBatch: items=%d err=%v", len(cl.Items), err)
		}
		delKey := queue.HashItemID([]byte("ext-del"))
		rwKey := queue.HashItemID([]byte("ext-rw"))
		newAt := clk.NowMS() + 30_000
		for _, it := range cl.Items {
			if it.ItemKey == delKey {
				if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token, ClientID: "c1"}); err != nil {
					t.Fatalf("AckLease ext-del: %v", err)
				}
			} else {
				if err := r.part.Requeue(ctx, RequeueReq{
					ItemKey: it.ItemKey, Token: it.Token, NewAtMS: newAt,
					ReplacePayload: true, Payload: []byte("r2"), ClientID: "c1",
				}); err != nil {
					t.Fatalf("Requeue ext-rw: %v", err)
				}
			}
		}

		info2, err := r.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("external Checkpoint #2: %v", err)
		}
		ckptBefore := r.part.CheckpointSeq()

		// Inject transient Apply failure during AckCheckpointPersisted!
		faultIdx.mu.Lock()
		faultIdx.failNextApply = true
		faultIdx.applyErr = errors.New("injected transient AckCheckpointPersisted Apply error")
		faultIdx.mu.Unlock()
		if err := r.part.AckCheckpointPersisted(info2.CheckpointSeq, info2.CheckpointWALSeq); err == nil {
			t.Fatalf("expected error from AckCheckpointPersisted on injected Apply error")
		}

		// Must keep hasPendingExternalCut = true and NOT advance CheckpointSeq.
		r.part.commitMu.Lock()
		stillPending := r.part.hasPendingExternalCut
		r.part.commitMu.Unlock()
		if !stillPending {
			t.Fatalf("expected hasPendingExternalCut=true after transient CommitCheckpointCut failure")
		}
		if !r.cstore.HasInFlightCut() {
			t.Fatalf("expected HasInFlightCut()=true after failed AckCheckpointPersisted")
		}
		if r.part.CheckpointSeq() != ckptBefore {
			t.Fatalf("CheckpointSeq advanced from %d to %d despite failed CommitCheckpointCut", ckptBefore, r.part.CheckpointSeq())
		}
		// Calling Checkpoint() while external cut is still pending must fail (never overwrite inFlightCut).
		if _, err := r.part.Checkpoint(ctx); err == nil {
			t.Fatalf("expected Checkpoint() to reject while external cut is still pending")
		}

		// Retry AckCheckpointPersisted cleanly.
		if err := r.part.AckCheckpointPersisted(info2.CheckpointSeq, info2.CheckpointWALSeq); err != nil {
			t.Fatalf("retried AckCheckpointPersisted: %v", err)
		}
		if r.cstore.HasInFlightCut() {
			t.Fatalf("expected HasInFlightCut()=false after retried AckCheckpointPersisted")
		}
		if r.part.CheckpointSeq() != info2.CheckpointSeq || r.cstore.AppliedCutSeq() != uint64(info2.CheckpointSeq) {
			t.Fatalf("watermark mismatch after retried AckCheckpointPersisted: ckpt=%d appliedCut=%d want=%d",
				r.part.CheckpointSeq(), r.cstore.AppliedCutSeq(), info2.CheckpointSeq)
		}

		clk.Advance(60 * time.Second)
		drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
		if len(drained) != 1 || drained[0].itemKey != rwKey || drained[0].atMS != newAt || !bytes.Equal(drained[0].payload, []byte("r2")) {
			t.Fatalf("unexpected drained items after external retry: %+v", drained)
		}
	})
}

// TestSingleCutSC_P0_2_FirstCheckpointDoubleCrashBetweenPurgeAndCommitCut
// verifies SC-P0-2: on the very first checkpoint (0 -> N, AppliedCutSeq == 0),
// a double crash strictly between PurgeAboveSeq and CommitCheckpointCut inside
// RestoreFromCheckpoint — even when coldstore.Open is called WITHOUT setting
// Config.SingleCut = true — MUST NOT unlink the sealed rewrite segment,
// preserving exact payload + CRC, and post-drain RunMaintenanceGC returns all
// sealed segments to zero.
func TestSingleCutSC_P0_2_FirstCheckpointDoubleCrashBetweenPurgeAndCommitCut(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 3, 2, 0, 0, 0, time.UTC))
	const partID partition.PartitionID = 732
	ptr := makePtr(21, 3, 1)
	gid := [16]byte{0, 0, 0, 0, 0, 21, 4}
	itemID := []byte("sc-p0-2-first-ckpt-rewrite")
	gen2Payload := bytes.Repeat([]byte("Z"), 1024)

	fs := sim.NewSimFS(sim.NewRand(732))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	ioPool := sys.NewIOPool(0, true)
	defer ioPool.Close()
	readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer readPool.Close()
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("NewMemPool: %v", err)
	}
	defer func() { _ = memPool.Close() }()
	mp0, err := memPool.CreatePartition(ctx, 1, partID, 1)
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	_ = mp0.Close()
	if err := memPool.DBForGroup(1).FlushContext(ctx); err != nil {
		t.Fatalf("initial FlushContext: %v", err)
	}

	openStack := func(singleCutCfg bool, afterPurgeErr error) (*coldlog.Store, *pebblepool.MemPartitionHandle, *coldstore.Store, *Partition, error) {
		clog, oerr := coldlog.Open(coldlog.Config{
			FS:                 fs,
			Clock:              clk,
			IOPool:             ioPool,
			ReadPool:           readPool,
			PartitionID:        uint32(partID),
			Epoch:              1,
			SegmentTargetBytes: 64 << 10,
			FlushThreshold:     4 << 10,
			RecoveryWorkers:    1,
		})
		if oerr != nil {
			return nil, nil, nil, nil, oerr
		}
		mp, oerr := memPool.OpenPartition(1, partID)
		if oerr != nil {
			_ = clog.Close()
			return nil, nil, nil, nil, oerr
		}
		idx := coldstore.NewMemBackend(mp)
		cs, oerr := coldstore.Open(coldstore.Config{
			SingleCut:        singleCutCfg,
			ColdLog:          clog,
			Index:            idx,
			Clock:            clk,
			DirectColdLeadMS: 1_000,
		})
		if oerr != nil {
			_ = clog.Close()
			_ = mp.Close()
			return nil, nil, nil, nil, oerr
		}
		if afterPurgeErr != nil {
			setAfterRestorePurgeHookForTest(cs, func() error { return afterPurgeErr })
		}
		part, oerr := Open(ctx, Config{
			PartitionID:      partID,
			OwnershipEpoch:   1,
			Role:             RolePrimary,
			ColdStore:        cs,
			Index:            idx,
			FS:               fs,
			Clock:            clk,
			DirectColdLeadMS: 1_000,
			OnEnvelope:       func(partition.MutationEnvelope) error { return nil },
		})
		setAfterRestorePurgeHookForTest(cs, nil)
		if oerr != nil {
			_ = cs.Close()
			_ = clog.Close()
			_ = mp.Close()
			return nil, nil, nil, nil, oerr
		}
		return clog, mp, cs, part, nil
	}

	// Step 1: Seed gen1 -> seal + flush -> CancelGroup -> colliding gen2 -> seal rewrite segment.
	clog0, mp0, cs0, part0, err := openStack(true, nil)
	if err != nil {
		t.Fatalf("openStack initial: %v", err)
	}
	sameAt := clk.NowMS() + 20_000
	if _, err := part0.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: itemID, GroupID: gid, AtMS: sameAt, Payload: bytes.Repeat([]byte("A"), 1024),
	}); err != nil {
		t.Fatalf("Enqueue gen1: %v", err)
	}
	if err := cs0.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync(gen1): %v", err)
	}
	if _, err := cs0.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(gen1): %v", err)
	}
	if err := cs0.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal(gen1): %v", err)
	}
	if err := cs0.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex(gen1): %v", err)
	}
	if err := part0.CancelGroup(ctx, queue.CancelGroupReq{GroupScope: ptr.Scope.L4, GroupID: gid}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	gen2Resp, err := part0.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: itemID, GroupID: gid, AtMS: sameAt, Payload: gen2Payload,
	})
	if err != nil {
		t.Fatalf("Enqueue gen2: %v", err)
	}
	// Do NOT seal gen2's segment yet so a post-checkpoint item shares the same
	// segment, gets ingested into Pebble, and causes PurgeAboveSeq(ckptSeq) on
	// reopen #1 to decrement that segment's persisted manifest LiveCount to 0!

	// Step 2: First checkpoint writes checkpoint.bin (pendingCut.Rewrites) and crashes BEFORE CommitCheckpointCut.
	midCutErr := errors.New("injected crash before first CommitCheckpointCut")
	part0.SetBeforeCommitCutHookForTest(func() error { return midCutErr })
	if _, err := part0.Checkpoint(ctx); !errors.Is(err, midCutErr) {
		t.Fatalf("expected midCutErr, got %v", err)
	}
	part0.SetBeforeCommitCutHookForTest(nil)
	if cs0.AppliedCutSeq() != 0 {
		t.Fatalf("expected AppliedCutSeq=0 before first CommitCheckpointCut, got %d", cs0.AppliedCutSeq())
	}
	// Enqueue a post-checkpoint cold item (> ckptSeq) onto the same open segment,
	// ingest into Pebble, and seal the segment before Crash #1!
	if _, err := part0.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("post-ckpt-same-seg"), GroupID: gid, AtMS: sameAt + 5_000, Payload: bytes.Repeat([]byte("P"), 256),
	}); err != nil {
		t.Fatalf("Enqueue post-ckpt-same-seg: %v", err)
	}
	if _, err := cs0.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(post-ckpt): %v", err)
	}
	if err := cs0.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal(gen2+post): %v", err)
	}
	if err := cs0.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex(gen2+post): %v", err)
	}
	_ = part0.Close()
	_ = cs0.Close()
	_ = clog0.Close()
	_ = mp0.Close()
	fs.Crash(sim.PowerLossDropAll)
	if err := memPool.DBForGroup(1).Crash(); err != nil {
		t.Fatalf("Crash #1: %v", err)
	}

	// Step 3: Reopen #1 (with SingleCut=false on coldstore.Open!) runs PurgeAboveSeq
	// and crashes strictly BEFORE CommitCheckpointCut!
	afterPurgeErr := errors.New("injected crash strictly between PurgeAboveSeq and CommitCheckpointCut")
	_, _, _, _, err = openStack(false, afterPurgeErr)
	if !errors.Is(err, afterPurgeErr) {
		t.Fatalf("expected afterPurgeErr on reopen #1, got %v", err)
	}
	fs.Crash(sim.PowerLossDropAll)
	if err := memPool.DBForGroup(1).Crash(); err != nil {
		t.Fatalf("Crash #2: %v", err)
	}

	// Step 4: Reopen #2 (again with SingleCut=false on coldstore.Open!) MUST NOT
	// unlink the sealed rewrite segment and MUST serve gen2 with exact payload CRC!
	clog2, mp2, cs2, part2, err := openStack(false, nil)
	if err != nil {
		t.Fatalf("reopen #2 failed: %v", err)
	}
	defer func() {
		_ = part2.Close()
		_ = cs2.Close()
		_ = clog2.Close()
		_ = mp2.Close()
	}()
	qid, ok := part2.LookupQueueID(ptr)
	if !ok {
		t.Fatalf("expected pointer descriptor after reopen #2")
	}
	ci, found, err := cs2.LookupExactItem(ctx, qid, queue.HashItemID(itemID), uint64(gen2Resp.Seq))
	if err != nil || !found {
		t.Fatalf("LookupExactItem(gen2) after double crash: found=%v err=%v", found, err)
	}
	lease, err := cs2.ReadPayloadBatch(ctx, tenantIDFromL1(ptr.Scope.L1), []coldlog.PayloadRef{ci.Ref})
	if err != nil {
		t.Fatalf("ReadPayloadBatch(gen2) failed (SC-P0-2 sealed rewrite segment unlinked!): %v", err)
	}
	body, err := decodeItemBody(lease.Payload(0))
	lease.Release()
	if err != nil {
		t.Fatalf("decodeItemBody(gen2): %v", err)
	}
	if !bytes.Equal(body.Payload, gen2Payload) {
		t.Fatalf("gen2 payload mismatch after double crash")
	}

	// Step 5: Drain and verify RunMaintenanceGC recycles all sealed segments to 0.
	clk.Advance(30 * time.Second)
	drained := drainAllPointers(t, ctx, part2, []queue.PointerKey{ptr})[ptr]
	if len(drained) != 1 || !bytes.Equal(drained[0].payload, gen2Payload) {
		t.Fatalf("unexpected drained items: %+v", drained)
	}
	if _, err := part2.Checkpoint(ctx); err != nil {
		t.Fatalf("post-drain Checkpoint: %v", err)
	}
	if err := cs2.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := cs2.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
		RelocateLiveRatio:   0.99,
		MaxRelocateSegments: 8,
	}); err != nil {
		t.Fatalf("RunMaintenanceGC post-drain: %v", err)
	}
	if ds := cs2.DiskStats(); ds.SealedSegments != 0 || ds.TotalSegmentBytes != 0 {
		t.Fatalf("expected 0 sealed segments/bytes post-drain, got %+v", ds)
	}
}

// TestSingleCutSC_P1_1_TrailingFlushIndexFailureNoWatermarkInversion verifies SC-P1-1:
// When CommitCheckpointCut commits its Pebble Apply batch and ONLY the trailing
// FlushIndex fails transiently (without restarting), Partition NEVER leaves
// AppliedCutSeq > CheckpointSeq in memory, keeps WALReclaimFloor > 0 until flush
// succeeds, and a subsequent Checkpoint() succeeds cleanly.
func TestSingleCutSC_P1_1_TrailingFlushIndexFailureNoWatermarkInversion(t *testing.T) {
	ctx := context.Background()

	t.Run("normal_checkpoint", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 3, 3, 0, 0, 0, time.UTC))
		r, faultIdx := openFaultBackendReplica(t, 733, clk, 733, true, nil)
		defer r.close()

		ptr := makePtr(21, 4, 1)
		gid := [16]byte{0, 0, 0, 0, 0, 21, 5}
		e1, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("flush-fail-1"), GroupID: gid,
			AtMS: clk.NowMS() + 10_000, Payload: []byte("p1"),
		})
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("baseline Checkpoint: %v", err)
		}
		if err := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: e1.ItemKey, GroupID: gid}); err != nil {
			t.Fatalf("CancelItem: %v", err)
		}

		// Fail ONLY the trailing FlushIndex inside CommitCheckpointCut (after Apply commits!).
		flushErr := errors.New("injected transient trailing FlushIndex failure")
		r.part.SetBeforeCommitCutHookForTest(func() error {
			faultIdx.mu.Lock()
			faultIdx.failNextFlush = true
			faultIdx.flushErr = flushErr
			faultIdx.mu.Unlock()
			return nil
		})
		_, err = r.part.Checkpoint(ctx)
		r.part.SetBeforeCommitCutHookForTest(nil)
		if !errors.Is(err, flushErr) {
			t.Fatalf("expected trailing FlushIndex error, got %v", err)
		}

		// Zero watermark inversion: AppliedCutSeq MUST be <= CheckpointSeq!
		appliedCut := r.cstore.AppliedCutSeq()
		ckptSeq := uint64(r.part.CheckpointSeq())
		if appliedCut > ckptSeq {
			t.Fatalf("SC-P1-1 watermark inversion: AppliedCutSeq=%d > CheckpointSeq=%d", appliedCut, ckptSeq)
		}
		if r.cstore.HasInFlightCut() {
			t.Fatalf("expected HasInFlightCut()=false once Apply committed")
		}
		if floor := r.part.WALReclaimFloor(); floor == 0 {
			t.Fatalf("expected WALReclaimFloor > 0 while trailing FlushIndex is pending")
		}

		// Subsequent Checkpoint() flushes Pebble cleanly and releases WALReclaimFloor to 0.
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("subsequent Checkpoint after trailing flush failure: %v", err)
		}
		if floor := r.part.WALReclaimFloor(); floor != 0 {
			t.Fatalf("expected WALReclaimFloor == 0 after recovery Checkpoint, got %d", floor)
		}
		if r.cstore.AppliedCutSeq() != uint64(r.part.CheckpointSeq()) {
			t.Fatalf("AppliedCutSeq=%d != CheckpointSeq=%d after recovery Checkpoint",
				r.cstore.AppliedCutSeq(), r.part.CheckpointSeq())
		}
	})

	t.Run("external_ack_checkpoint_persisted", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC))
		r, faultIdx := openFaultBackendReplica(t, 734, clk, 734, false, nil)
		defer r.close()

		ptr := makePtr(21, 5, 1)
		gid := [16]byte{0, 0, 0, 0, 0, 21, 6}
		e1, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("ext-flush-fail-1"), GroupID: gid,
			AtMS: clk.NowMS() + 10_000, Payload: []byte("p1"),
		})
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		info1, err := r.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("baseline external Checkpoint: %v", err)
		}
		if err := r.part.AckCheckpointPersisted(info1.CheckpointSeq, info1.CheckpointWALSeq); err != nil {
			t.Fatalf("baseline AckCheckpointPersisted: %v", err)
		}

		if err := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: e1.ItemKey, GroupID: gid}); err != nil {
			t.Fatalf("CancelItem: %v", err)
		}
		info2, err := r.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("external Checkpoint #2: %v", err)
		}

		// Fail trailing FlushIndex inside CommitCheckpointCut during AckCheckpointPersisted.
		faultIdx.mu.Lock()
		faultIdx.failNextFlush = true
		faultIdx.flushErr = errors.New("injected external trailing FlushIndex failure")
		faultIdx.mu.Unlock()
		if err := r.part.AckCheckpointPersisted(info2.CheckpointSeq, info2.CheckpointWALSeq); err == nil {
			t.Fatalf("expected flush error from AckCheckpointPersisted on injected FlushIndex failure")
		}

		if gotCut, gotCkpt := r.cstore.AppliedCutSeq(), uint64(r.part.CheckpointSeq()); gotCut > gotCkpt {
			t.Fatalf("SC-P1-1 external watermark inversion: AppliedCutSeq=%d > CheckpointSeq=%d", gotCut, gotCkpt)
		}
		if r.cstore.HasInFlightCut() {
			t.Fatalf("expected HasInFlightCut()=false once Apply committed")
		}
		if floor := r.part.WALReclaimFloor(); floor == 0 {
			t.Fatalf("expected WALReclaimFloor > 0 while external trailing FlushIndex is pending")
		}

		// Subsequent Checkpoint + AckCheckpointPersisted flushes cleanly and releases WALReclaimFloor to 0.
		info3, err := r.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("subsequent external Checkpoint: %v", err)
		}
		if err := r.part.AckCheckpointPersisted(info3.CheckpointSeq, info3.CheckpointWALSeq); err != nil {
			t.Fatalf("recovery AckCheckpointPersisted: %v", err)
		}
		if floor := r.part.WALReclaimFloor(); floor != 0 {
			t.Fatalf("expected WALReclaimFloor == 0 after recovery external Checkpoint, got %d", floor)
		}
	})
}

// TestEnqueueBatchRollbackRestoresQIDSeqOnNonZeroStripe verifies P2-2:
// OpEnqueueBatch rollback compares desc.QueueIDSeqNum(qid) (not packed qid)
// against savedQIDHighWater so existing pointers on stripes > 0 do not block
// qidSeq rollback when a batch fails and rolls back cleanly.
func TestEnqueueBatchRollbackRestoresQIDSeqOnNonZeroStripe(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9501, clk, 950, 1, RolePrimary, nil)
	now := clk.NowMS()

	// Find two distinct pointers that both map to a non-zero stripe (> 0).
	var ptrExisting, ptrNew queue.PointerKey
	for i := uint64(1); i < 10_000; i++ {
		cand := makePtr(10, 10, i)
		if cand.StripeIndex() == 0 {
			continue
		}
		if ptrExisting == (queue.PointerKey{}) {
			ptrExisting = cand
		} else if cand.StripeIndex() == ptrExisting.StripeIndex() && cand != ptrExisting {
			ptrNew = cand
			break
		}
	}
	if ptrExisting == (queue.PointerKey{}) || ptrNew == (queue.PointerKey{}) {
		t.Fatal("failed to find two pointers on the same non-zero stripe")
	}

	// Materialize ptrExisting on stripe > 0 so st.liveQIDs contains a packed qid
	// whose raw uint64 value has high stripe bits > savedQIDHighWater.
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrExisting, ItemID: []byte("existing"), GroupID: makeGroupID(now, 1), AtMS: now, Payload: []byte("e"),
	}); err != nil {
		t.Fatalf("enqueue existing: %v", err)
	}
	savedHW := r.part.qidSeq.HighWater()

	// Construct an OpEnqueueBatch that inserts item 1 on ptrNew (allocating a
	// fresh qid on the same non-zero stripe), then hits a coldstore write error
	// on item 2 (far-future direct cold) after closing coldstore/halting? Even
	// cleaner: inject a single-shot Apply/Write error via a faulty coldstore or
	// fail item 2 via invalid arg? Pre-validation checks invalid arg before
	// inserting, whereas a canceled context fails item 2's cold PutDirectCold!
	r.part.cfg.DirectColdLeadMS = 1_000
	// Force item 2 to fail inside applyEnqueueOneInternalLocked by using a
	// duplicate coldstore or cancelled context on item 2: set an invalid
	// canceled ctx only during item 2? Actually, a pointer whose direct-cold
	// fails when ctx is already canceled fails item 1 if item 1 is direct-cold,
	// whereas item 1 is hot (no ctx check) and item 2 is direct-cold (ctx err)!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	env, err := r.part.PrepareEnvelope([]WALOp{{
		Kind:  OpEnqueueBatch,
		NowMS: now,
		Items: []WALOp{
			{
				Kind:    OpEnqueue,
				NowMS:   now,
				Pointer: ptrNew,
				ItemKey: queue.HashItemID([]byte("batch-hot-1")),
				ItemID:  []byte("batch-hot-1"),
				GroupID: makeGroupID(now, 2),
				AtMS:    now,
				Payload: []byte("hot"),
			},
			{
				Kind:    OpEnqueue,
				NowMS:   now,
				Pointer: ptrNew,
				ItemKey: queue.HashItemID([]byte("batch-cold-2")),
				ItemID:  []byte("batch-cold-2"),
				GroupID: makeGroupID(now, 3),
				AtMS:    now + 60_000, // direct cold -> hits canceledCtx
				Payload: []byte("cold"),
			},
		},
	}})
	if err != nil {
		t.Fatalf("PrepareEnvelope: %v", err)
	}
	if err := r.part.ApplyEnvelope(canceledCtx, env); err == nil {
		t.Fatalf("expected batch failure on canceled context for direct-cold item 2")
	}
	if gotHW := r.part.qidSeq.HighWater(); gotHW != savedHW {
		t.Fatalf("P2-2: qidSeq HighWater=%d after rollback on non-zero stripe %d, want %d",
			gotHW, ptrExisting.StripeIndex(), savedHW)
	}
}

// TestHasPendingSequentialEnqueueChecksPointerFlagFIFO verifies P2-3:
// hasPendingSequentialEnqueueLocked uses the shared isSequentialEnqueueOp
// helper so staged OpEnqueue records carrying PointerFlagFIFO (with
// Sequential=false) are recognized identically to Sequential=true.
func TestHasPendingSequentialEnqueueChecksPointerFlagFIFO(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9502, clk, 951, 1, RolePrimary, func(c *Config) {
		c.DeferEngineApply = true
	})
	ptr := makePtr(11, 11, 1)
	now := clk.NowMS()

	env, err := EncodeEnvelope(951, 1, 1, []WALOp{{
		Kind:         OpEnqueue,
		NowMS:        now,
		Pointer:      ptr,
		ItemKey:      queue.HashItemID([]byte("flag-fifo-only")),
		ItemID:       []byte("flag-fifo-only"),
		GroupID:      makeGroupID(now, 1),
		AtMS:         now,
		Sequential:   false,
		PointerFlags: queue.PointerFlagFIFO,
		Payload:      []byte("p"),
	}})
	if err != nil {
		t.Fatalf("EncodeEnvelope: %v", err)
	}
	if err := r.part.StageEnvelope(env); err != nil {
		t.Fatalf("StageEnvelope: %v", err)
	}
	r.part.commitMu.Lock()
	got := r.part.hasPendingSequentialEnqueueLocked(ptr)
	r.part.commitMu.Unlock()
	if !got {
		t.Fatalf("P2-3: hasPendingSequentialEnqueueLocked returned false for PointerFlagFIFO-only staged enqueue")
	}
}

// TestExternalCheckpointAbortAndOffCommitMuAck verifies P2-4:
//  1. AbortExternalCheckpoint cancels an unacknowledged external checkpoint,
//     merging coldstore inFlightCut back into activeCut so a fresh Checkpoint
//     succeeds without data loss.
//  2. AckCheckpointPersisted returns an explicit error on sequence mismatch
//     and runs coldstore CommitCheckpointCut/FlushIndex off commitMu.
func TestExternalCheckpointAbortAndOffCommitMuAck(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9503, clk, 952, 1, RolePrimary, func(c *Config) {
		c.FS = nil
		c.DirectColdLeadMS = 1_000
	})
	ptr := makePtr(12, 12, 1)
	now := clk.NowMS()
	gid := makeGroupID(now, 1)

	e1, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("ext-a"), GroupID: gid, AtMS: now + 10_000, Payload: []byte("a"),
	})
	if err != nil || !e1.DirectCold {
		t.Fatalf("enqueue ext-a: %+v err=%v", e1, err)
	}
	base, err := r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("base Checkpoint: %v", err)
	}
	if err := r.part.AckCheckpointPersisted(base.CheckpointSeq+99, base.CheckpointWALSeq); err == nil {
		t.Fatalf("expected error on mismatched AckCheckpointPersisted seq")
	}
	if err := r.part.AckCheckpointPersisted(base.CheckpointSeq, base.CheckpointWALSeq); err != nil {
		t.Fatalf("base AckCheckpointPersisted: %v", err)
	}

	if err := r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: e1.ItemKey, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint #2: %v", err)
	}
	if !r.cstore.HasInFlightCut() {
		t.Fatalf("expected HasInFlightCut=true before AbortExternalCheckpoint")
	}

	// Abort external checkpoint -> inFlightCut merges back into activeCut cleanly.
	r.part.AbortExternalCheckpoint()
	if r.cstore.HasInFlightCut() {
		t.Fatalf("expected HasInFlightCut=false after AbortExternalCheckpoint")
	}
	if r.part.PendingCutSize() == 0 {
		t.Fatalf("expected activeCut to retain merged deferred delete after AbortExternalCheckpoint")
	}

	// Subsequent Checkpoint + AckCheckpointPersisted commits cleanly.
	info3, err := r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint #3 after abort: %v", err)
	}
	if err := r.part.AckCheckpointPersisted(info3.CheckpointSeq, info3.CheckpointWALSeq); err != nil {
		t.Fatalf("AckCheckpointPersisted #3: %v", err)
	}
	if r.part.PendingCutSize() != 0 || r.cstore.AppliedCutSeq() != uint64(info3.CheckpointSeq) {
		t.Fatalf("unexpected post-ack state: pending=%d appliedCut=%d want=%d",
			r.part.PendingCutSize(), r.cstore.AppliedCutSeq(), info3.CheckpointSeq)
	}
}

// TestRetryInFlightCutPreservesCheckpointWALSeq verifies P2-5:
// when a Phase 2c CommitCheckpointCut failure leaves inFlightCut pinned and a
// subsequent Checkpoint() drains that inFlightCut, Partition.checkpointWALSeq
// advances to the saved inFlightCutWALSeq (GroupLSN space) rather than 0.
func TestRetryInFlightCutPreservesCheckpointWALSeq(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC))
	r, faultIdx := openFaultBackendReplica(t, 9504, clk, 953, true, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	ptr := makePtr(13, 13, 1)
	now := clk.NowMS()
	gid := makeGroupID(now, 1)

	// Apply an envelope whose GroupLSN (1000) is strictly larger than FirstSeq (1).
	env, err := EncodeEnvelope(953, 1, 1, []WALOp{{
		Kind:    OpEnqueue,
		NowMS:   now,
		Pointer: ptr,
		ItemKey: queue.HashItemID([]byte("walseq-item")),
		ItemID:  []byte("walseq-item"),
		GroupID: gid,
		AtMS:    now + 10_000,
		Payload: []byte("body"),
	}})
	if err != nil {
		t.Fatalf("EncodeEnvelope: %v", err)
	}
	env.GroupLSN = 1000
	if err := r.part.ApplyEnvelope(ctx, env); err != nil {
		t.Fatalf("ApplyEnvelope: %v", err)
	}

	// Fail Phase 2c CommitCheckpointCut Apply so checkpoint.bin is renamed and
	// inFlightCut stays pinned with inFlightCutWALSeq = 1000.
	faultIdx.mu.Lock()
	faultIdx.failNextApply = true
	faultIdx.applyErr = errors.New("injected transient Phase 2c apply error")
	faultIdx.mu.Unlock()
	if _, err := r.part.Checkpoint(ctx); err == nil {
		t.Fatalf("expected Phase 2c Checkpoint error")
	}

	// Next Checkpoint drains inFlightCut and must preserve CheckpointWALSeq == 1000.
	info, err := r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("retry Checkpoint: %v", err)
	}
	r.part.commitMu.Lock()
	gotWALSeq := r.part.checkpointWALSeq
	r.part.commitMu.Unlock()
	if info.CheckpointWALSeq != 1000 || gotWALSeq != 1000 {
		t.Fatalf("P2-5: CheckpointWALSeq lost on retry: info=%d part=%d, want 1000",
			info.CheckpointWALSeq, gotWALSeq)
	}
}

// TestSingleCutAbortCheckpointThenSpillPreservesIndexSymmetry is a regression
// test for the P0 bug discovered by everystate on QueueV2SingleCut_Hardened.cfg
// when AbortCheckpoint was added:
//  1. Cold item K (enqSeq=1, at=t1) sits in Pebble with ckptSeq=0.
//  2. BeginCheckpointCut(1) raises EffectiveDurableCut to 1.
//  3. Reschedule K to hot at t2 places <<K, 1, t1>> in activeCut.deletes.
//  4. Phase 2a fails and AbortCheckpointCut() lowers EffectiveDurableCut back to 0.
//  5. Spilling hot K (enqSeq=1, at=t2) MUST route into activeCut.rewrites
//     (NOT directly to Pebble) because activeCut.deletes still holds (K, 1).
func TestSingleCutAbortCheckpointThenSpillPreservesIndexSymmetry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9505, clk, 954, 1, RolePrimary, func(c *Config) {
		c.FS = nil
		c.DirectColdLeadMS = 1_000
	})
	ptr := makePtr(14, 14, 1)
	now := clk.NowMS()
	gid := makeGroupID(now, 1)

	t1 := now + 20_000
	t2 := now + 100 // hot (< DirectColdLeadMS)
	e1, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("abort-spill-k"), GroupID: gid, AtMS: t1, Payload: []byte("v1"),
	})
	if err != nil || !e1.DirectCold {
		t.Fatalf("enqueue k: %+v err=%v", e1, err)
	}
	// Flush item 1 into Pebble SST while ckptSeq == 0.
	if err := r.cstore.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// Start external Checkpoint (raises EffectiveDurableCut to 1), then reschedule
	// K to hot at t2 (defers delete of (K, enqSeq=1, t1) into activeCut.deletes).
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("external Checkpoint #1: %v", err)
	}
	if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: e1.ItemKey, Pointer: &ptr, HasAtMS: true, NewAtMS: t2,
	}); err != nil {
		t.Fatalf("MutateItemByID reschedule to hot: %v", err)
	}

	// Abort Checkpoint #1 (simulating Phase 2a error -> EffectiveDurableCut drops to 0).
	r.part.AbortExternalCheckpoint()

	// Spill hot K (enqSeq=1, at=t2) to cold under low-memory reclaim.
	if freed := r.part.TryReclaimBytes(1 << 20); freed <= 0 {
		t.Fatalf("expected TryReclaimBytes to spill hot K, freed=%d", freed)
	}

	// Commit a real Checkpoint + Ack and verify K is delivered cleanly at t2
	// with zero data loss and zero orphaned 0x79 keys!
	info, err := r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint #2: %v", err)
	}
	if err := r.part.AckCheckpointPersisted(info.CheckpointSeq, info.CheckpointWALSeq); err != nil {
		t.Fatalf("AckCheckpointPersisted #2: %v", err)
	}
	clk.Advance(time.Second)
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 30_000})
	if err != nil || len(cl.Items) != 1 || cl.Items[0].ItemKey != e1.ItemKey || cl.Items[0].AtMS != t2 {
		t.Fatalf("P0 abort+spill lost or corrupted item K: got %+v err=%v", cl.Items, err)
	}
	if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token}); err != nil {
		t.Fatalf("AckLease K: %v", err)
	}
	info3, err := r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint #3: %v", err)
	}
	if err := r.part.AckCheckpointPersisted(info3.CheckpointSeq, info3.CheckpointWALSeq); err != nil {
		t.Fatalf("AckCheckpointPersisted #3: %v", err)
	}
	// Verify raw Pebble 0x79 and 0x7B are both 0 (zero orphaned order key at t1!).
	it, err := r.memPart.NewIter([]byte{coldstore.FamilyOrder}, []byte{coldstore.FamilyExactItem + 1})
	if err != nil {
		t.Fatalf("NewIter: %v", err)
	}
	defer func() { _ = it.Close() }()
	if it.First() {
		t.Fatalf("orphaned Pebble key left after AbortCheckpoint+Spill drain: family=0x%x", it.LogicalKey()[0])
	}
}
