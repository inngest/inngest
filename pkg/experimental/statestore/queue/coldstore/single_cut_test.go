package coldstore

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func mustBeginCut(t *testing.T, s *Store, cutSeq uint64) CheckpointCut {
	t.Helper()
	cut, err := s.BeginCheckpointCut(cutSeq)
	if err != nil {
		t.Fatalf("BeginCheckpointCut(%d): %v", cutSeq, err)
	}
	return cut
}

func mustRawExactExists(t *testing.T, idx IndexBackend, qID uint64, key queue.ItemKey, enqSeq uint64) (ExactItemValue, bool) {
	t.Helper()
	var buf [ExactItemKeyLen]byte
	raw, ok, err := idx.Get(EncodeExactItemKey(&buf, key, enqSeq))
	if err != nil {
		t.Fatalf("raw index.Get(0x7B): %v", err)
	}
	if !ok {
		return ExactItemValue{}, false
	}
	ev, err := DecodeExactItemVal(raw)
	if err != nil {
		t.Fatalf("DecodeExactItemVal: %v", err)
	}
	if qID != 0 && ev.QueueID != qID {
		return ExactItemValue{}, false
	}
	return ev, true
}

func mustRawOrderExists(t *testing.T, idx IndexBackend, qID uint64, atMS int64, key queue.ItemKey) (OrderValue, bool) {
	t.Helper()
	var buf [OrderKeyLen]byte
	raw, ok, err := idx.Get(EncodeOrderKey(&buf, qID, atMS, key))
	if err != nil {
		t.Fatalf("raw index.Get(0x79): %v", err)
	}
	if !ok {
		return OrderValue{}, false
	}
	ov, err := DecodeOrderVal(raw)
	if err != nil {
		t.Fatalf("DecodeOrderVal: %v", err)
	}
	return ov, true
}

func TestSingleCutAppliedCutSeqCodec(t *testing.T) {
	var kBuf [2]byte
	k := EncodeAppliedCutSeqKey(&kBuf)
	if len(k) != 2 || k[0] != FamilyMeta || k[1] != MetaSubtypeAppliedCutSeq {
		t.Fatalf("unexpected AppliedCutSeq key: %x", k)
	}
	var v8 [8]byte
	raw8 := EncodeAppliedCutSeqVal(&v8, 0x0102030405060708)
	got, err := DecodeAppliedCutSeqVal(raw8)
	if err != nil || got != 0x0102030405060708 {
		t.Fatalf("DecodeAppliedCutSeqVal(8B): got=%x err=%v", got, err)
	}
	seq8, gen8, err := DecodeAppliedCutMetaVal(raw8)
	if err != nil || seq8 != 0x0102030405060708 || gen8 != 0 {
		t.Fatalf("DecodeAppliedCutMetaVal(8B): seq=%x gen=%x err=%v", seq8, gen8, err)
	}
	var v16 [AppliedCutSeqValLen]byte
	raw16 := EncodeAppliedCutMetaVal(&v16, 0x1122334455667788, 0x0000000000000042)
	seq16, gen16, err := DecodeAppliedCutMetaVal(raw16)
	if err != nil || seq16 != 0x1122334455667788 || gen16 != 0x42 {
		t.Fatalf("DecodeAppliedCutMetaVal(16B): seq=%x gen=%x err=%v", seq16, gen16, err)
	}
	got16, err := DecodeAppliedCutSeqVal(raw16)
	if err != nil || got16 != 0x1122334455667788 {
		t.Fatalf("DecodeAppliedCutSeqVal(16B): got=%x err=%v", got16, err)
	}
	if _, err := DecodeAppliedCutSeqVal([]byte{1, 2, 3}); !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("expected ErrCorruptIndex on short val, got %v", err)
	}
	if _, _, err := DecodeAppliedCutMetaVal([]byte{1, 2, 3}); !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("expected ErrCorruptIndex on short meta val, got %v", err)
	}
}

func TestSingleCutDeferredDeletesAndCancelsZeroPebbleIO(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		q1 uint64 = 1
		q2 uint64 = 2
	)
	g1 := makeTestGroupID(0xAA11)
	k1, k2, k3 := makeTestItemKey(1), makeTestItemKey(2), makeTestItemKey(3)
	for _, e := range []SpillEntry{
		{QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 256)},
		{QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 2, WALSeq: 2, GroupID: g1, Payload: makePayload(2, 256)},
		{QueueID: q2, AtMS: 1000, ItemKey: k3, EnqueueSeq: 3, WALSeq: 3, Payload: makePayload(3, 256)},
	} {
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold(%d): %v", e.EnqueueSeq, err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	h.store.EnableSingleCut(3)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 3}); err != nil {
		t.Fatalf("CommitCheckpointCut(3): %v", err)
	}
	if got := h.store.AppliedCutSeq(); got != 3 {
		t.Fatalf("AppliedCutSeq=%d, want 3", got)
	}

	applyBefore := h.store.applySeq.Load()

	// Pre-cut DeleteItem, CancelGroup, and BulkCancel must do ZERO Pebble I/O.
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 4); err != nil {
		t.Fatalf("DeleteItemWithWALSeq(k1): %v", err)
	}
	if err := h.store.CancelGroup(ctx, q1, g1, 5); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if err := h.store.BulkCancel(ctx, q2, 6); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}

	if got := h.store.applySeq.Load(); got != applyBefore {
		t.Fatalf("expected ZERO Pebble Apply calls during deferred ops, got %d", got-applyBefore)
	}
	if got := h.store.PendingCutSize(); got != 3 {
		t.Fatalf("PendingCutSize=%d, want 3", got)
	}
	if floor := h.store.WALReclaimFloor(); floor == 0 || floor > 4 {
		t.Fatalf("expected WALReclaimFloor pinned <= 4 by activeCut, got %d", floor)
	}

	// Verify raw Pebble still holds all pre-cut rows and NO uncommitted cancel markers.
	if _, ok := mustRawExactExists(t, h.store.index, q1, k1, 1); !ok {
		t.Fatalf("pre-cut k1 was mutated in Pebble before CommitCheckpointCut")
	}
	if _, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k1); !ok {
		t.Fatalf("pre-cut k1 0x79 was mutated in Pebble before CommitCheckpointCut")
	}
	if _, ok := mustRawExactExists(t, h.store.index, q1, k2, 2); !ok {
		t.Fatalf("pre-cut k2 was swept in Pebble before CommitCheckpointCut")
	}
	var bcBuf [BulkCancelKeyLen]byte
	if _, ok, err := h.store.index.Get(EncodeBulkCancelKey(&bcBuf, q2)); err != nil || ok {
		t.Fatalf("uncommitted bulk cancel leaked to Pebble: ok=%v err=%v", ok, err)
	}

	// Verify logical reads mask all three items.
	if items, err := h.store.ScanDueOrder(ctx, q1, 5000, 10); err != nil || len(items) != 0 {
		t.Fatalf("ScanDueOrder(q1): got %d items err=%v, want 0", len(items), err)
	}
	if items, err := h.store.ScanDueOrder(ctx, q2, 5000, 10); err != nil || len(items) != 0 {
		t.Fatalf("ScanDueOrder(q2): got %d items err=%v, want 0", len(items), err)
	}
	if _, ok, err := h.store.LookupExactItem(ctx, q1, k1, 1); err != nil || ok {
		t.Fatalf("LookupExactItem(k1): ok=%v err=%v, want false", ok, err)
	}
	if _, ok, err := h.store.LookupExactItem(ctx, q1, k2, 2); err != nil || ok {
		t.Fatalf("LookupExactItem(k2): ok=%v err=%v, want false", ok, err)
	}
	if _, ok, err := h.store.LookupByItemKey(ctx, q1, k1); err != nil || ok {
		t.Fatalf("LookupByItemKey(k1): ok=%v err=%v, want false", ok, err)
	}
	if !h.store.IsBulkCanceled(q2, 3) {
		t.Fatalf("IsBulkCanceled(q2, 3) = false, want true")
	}

	// Commit cut 6: Pebble receives deletes + cancels + AppliedCutSeq=6 atomically.
	cut := mustBeginCut(t, h.store, 6)
	if len(cut.Deletes) != 1 || len(cut.GroupCancels) != 1 || len(cut.BulkCancels) != 1 {
		t.Fatalf("unexpected cut snapshot: %+v", cut)
	}
	if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
		t.Fatalf("CommitCheckpointCut(6): %v", err)
	}
	if got := h.store.AppliedCutSeq(); got != 6 {
		t.Fatalf("AppliedCutSeq=%d, want 6", got)
	}
	if got := h.store.PendingCutSize(); got != 0 {
		t.Fatalf("PendingCutSize=%d, want 0", got)
	}
	if _, ok := mustRawExactExists(t, h.store.index, q1, k1, 1); ok {
		t.Fatalf("k1 still exists in Pebble after CommitCheckpointCut")
	}
	if _, ok := mustRawExactExists(t, h.store.index, q1, k2, 2); ok {
		t.Fatalf("k2 still exists in Pebble after CommitCheckpointCut exact 0x78 sweep")
	}
	var gBuf [GroupItemKeyLen]byte
	if _, ok, err := h.store.index.Get(EncodeGroupItemKey(&gBuf, g1, q1, k2, 2)); err != nil || ok {
		t.Fatalf("k2 0x78 row still exists in Pebble after CommitCheckpointCut: ok=%v err=%v", ok, err)
	}
	if _, ok, err := h.store.index.Get(EncodeBulkCancelKey(&bcBuf, q2)); err != nil || !ok {
		t.Fatalf("bulk cancel missing from Pebble after CommitCheckpointCut: ok=%v err=%v", ok, err)
	}
}

func TestSingleCutDoubleBufferedOverlayCommitAndAbort(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1, k2 := makeTestItemKey(10), makeTestItemKey(20)
	for _, e := range []SpillEntry{
		{QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 256)},
		{QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 2, WALSeq: 2, Payload: makePayload(2, 256)},
	} {
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold: %v", err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	h.store.EnableSingleCut(2)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 2}); err != nil {
		t.Fatalf("CommitCheckpointCut(2): %v", err)
	}

	// Reschedule k1 from 1000 -> 2000, then freeze into inFlightCut at cutSeq=3.
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 3); err != nil {
		t.Fatalf("DeleteItem k1@1000: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 2000, ItemKey: k1, EnqueueSeq: 1, MutSeq: 3, WALSeq: 3, Payload: makePayload(101, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold k1@2000: %v", err)
	}
	_ = mustBeginCut(t, h.store, 3)

	// Post-capture mutations while inFlightCut is active:
	// reschedule k1 again 2000 -> 3000, and delete k2@1000.
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 2000, k1, 1, 4); err != nil {
		t.Fatalf("DeleteItem k1@2000: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 3000, ItemKey: k1, EnqueueSeq: 1, MutSeq: 4, WALSeq: 4, Payload: makePayload(102, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold k1@3000: %v", err)
	}
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k2, 2, 4); err != nil {
		t.Fatalf("DeleteItem k2@1000: %v", err)
	}

	// Verify 3-layer read visibility before abort: ONLY k1@3000 is visible.
	got, err := h.store.ScanDueOrder(ctx, q1, 5000, 10)
	if err != nil || len(got) != 1 || got[0].ItemKey != k1 || got[0].AtMS != 3000 {
		t.Fatalf("ScanDueOrder mid-checkpoint: got=%+v err=%v, want [k1@3000]", got, err)
	}
	if it, ok, err := h.store.LookupExactItem(ctx, q1, k1, 1); err != nil || !ok || it.AtMS != 3000 {
		t.Fatalf("LookupExactItem(k1) mid-checkpoint: it=%+v ok=%v err=%v", it, ok, err)
	}

	// AbortCheckpointCut must merge inFlightCut underneath activeCut preserving k1's original AtMS=1000 delete!
	h.store.AbortCheckpointCut()
	got, err = h.store.ScanDueOrder(ctx, q1, 5000, 10)
	if err != nil || len(got) != 1 || got[0].ItemKey != k1 || got[0].AtMS != 3000 {
		t.Fatalf("ScanDueOrder after AbortCheckpointCut: got=%+v err=%v, want [k1@3000]", got, err)
	}

	// Now capture cut 4 and commit it.
	cut4 := mustBeginCut(t, h.store, 4)
	if err := h.store.CommitCheckpointCut(ctx, cut4); err != nil {
		t.Fatalf("CommitCheckpointCut(4): %v", err)
	}
	// Raw Pebble must have ONLY k1@3000 (old k1@1000 and k2@1000 physically deleted!).
	if _, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k1); ok {
		t.Fatalf("stale k1@1000 survived CommitCheckpointCut(4)")
	}
	if _, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k2); ok {
		t.Fatalf("deleted k2@1000 survived CommitCheckpointCut(4)")
	}
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 3000, k1); !ok || ov.EnqueueSeq != 1 {
		t.Fatalf("expected k1@3000 in Pebble, ok=%v ov=%+v", ok, ov)
	}

	// Now test CommitCheckpointCut preserving a post-capture activeCut delete!
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 3000, k1, 1, 5); err != nil {
		t.Fatalf("DeleteItem k1@3000: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 4000, ItemKey: k1, EnqueueSeq: 1, MutSeq: 5, WALSeq: 5, Payload: makePayload(103, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold k1@4000: %v", err)
	}
	cut5 := mustBeginCut(t, h.store, 5)

	// Post-capture Ack of k1@4000 lands in activeCut while cut5 is in flight.
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 4000, k1, 1, 6); err != nil {
		t.Fatalf("post-capture DeleteItem k1@4000: %v", err)
	}
	if err := h.store.CommitCheckpointCut(ctx, cut5); err != nil {
		t.Fatalf("CommitCheckpointCut(5): %v", err)
	}

	// k1@4000 is now in Pebble, but activeCut.deletes MUST still mask it!
	if got, err := h.store.ScanDueOrder(ctx, q1, 5000, 10); err != nil || len(got) != 0 {
		t.Fatalf("post-capture delete lost across CommitCheckpointCut(5): got=%+v err=%v", got, err)
	}
	if _, ok := mustRawOrderExists(t, h.store.index, q1, 4000, k1); !ok {
		t.Fatalf("expected k1@4000 in Pebble at cut5")
	}

	// Cut 6 commits the post-capture delete physically.
	cut6 := mustBeginCut(t, h.store, 6)
	if err := h.store.CommitCheckpointCut(ctx, cut6); err != nil {
		t.Fatalf("CommitCheckpointCut(6): %v", err)
	}
	if _, ok := mustRawOrderExists(t, h.store.index, q1, 4000, k1); ok {
		t.Fatalf("k1@4000 still in Pebble after CommitCheckpointCut(6)")
	}
}

func TestSingleCutFourWayHasOrderCollision(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		q1 uint64 = 1
	)
	g1 := makeTestGroupID(0x55AA)
	k1, k2, k3 := makeTestItemKey(1), makeTestItemKey(2), makeTestItemKey(3)
	for _, e := range []SpillEntry{
		{QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 256)},
		{QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 2, WALSeq: 2, GroupID: g1, Payload: makePayload(2, 256)},
		{QueueID: q1, AtMS: 1000, ItemKey: k3, EnqueueSeq: 3, WALSeq: 3, Payload: makePayload(3, 256)},
	} {
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold: %v", err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	h.store.EnableSingleCut(3)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 3}); err != nil {
		t.Fatalf("CommitCheckpointCut(3): %v", err)
	}

	// 1. Collision with activeCut.deletes: cancel k1(seq=1) then enqueue k1(seq=4) at SAME AtMS=1000.
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 4); err != nil {
		t.Fatalf("DeleteItem(k1): %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 4, WALSeq: 4, Payload: makePayload(4, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k1, seq=4): %v", err)
	}

	// 2. Collision with activeCut.groupCancels + live pre-cut Pebble row:
	// cancel group g1(seq=5), then enqueue k2(seq=6) at SAME AtMS=1000.
	if err := h.store.CancelGroup(ctx, q1, g1, 5); err != nil {
		t.Fatalf("CancelGroup(g1, 5): %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 6, WALSeq: 6, GroupID: g1, Payload: makePayload(6, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k2, seq=6): %v", err)
	}

	// FlushPendingSST MUST NOT clobber pre-cut k1(seq=1) or k2(seq=2) in Pebble!
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k1); !ok || ov.EnqueueSeq != 1 {
		t.Fatalf("pre-cut Pebble 0x79 for k1 was clobbered: ok=%v seq=%d", ok, ov.EnqueueSeq)
	}
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k2); !ok || ov.EnqueueSeq != 2 {
		t.Fatalf("pre-cut Pebble 0x79 for k2 was clobbered: ok=%v seq=%d", ok, ov.EnqueueSeq)
	}

	// Logical reads must see the NEW versions k1(seq=4), k2(seq=6), plus untouched k3(seq=3).
	got, err := h.store.ScanDueOrder(ctx, q1, 5000, 10)
	if err != nil || len(got) != 3 {
		t.Fatalf("ScanDueOrder: got %d items (%+v) err=%v, want 3", len(got), got, err)
	}
	gotSeqs := map[queue.ItemKey]uint64{}
	for _, it := range got {
		gotSeqs[it.ItemKey] = it.EnqueueSeq
	}
	if gotSeqs[k1] != 4 || gotSeqs[k2] != 6 || gotSeqs[k3] != 3 {
		t.Fatalf("unexpected visible seqs: k1=%d k2=%d k3=%d, want 4/6/3", gotSeqs[k1], gotSeqs[k2], gotSeqs[k3])
	}

	// 3. Collision with inFlightCut.rewrites: freeze cut 6 (which holds k1@1000 seq=4 in rewrites),
	// delete k1(seq=4) and enqueue k1(seq=7) at SAME AtMS=1000.
	cut6 := mustBeginCut(t, h.store, 6)
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 4, 7); err != nil {
		t.Fatalf("DeleteItem(k1, seq=4): %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 7, WALSeq: 7, Payload: makePayload(7, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k1, seq=7): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST mid-cut6: %v", err)
	}
	// Pebble must STILL have seq=1 (not clobbered by seq=7!).
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k1); !ok || ov.EnqueueSeq != 1 {
		t.Fatalf("k1 collided with inFlightCut.rewrites and clobbered Pebble: ok=%v seq=%d", ok, ov.EnqueueSeq)
	}
	if err := h.store.CommitCheckpointCut(ctx, cut6); err != nil {
		t.Fatalf("CommitCheckpointCut(6): %v", err)
	}
	// After cut6 commits, Pebble has k1(seq=4) and k2(seq=6); logical reads see k1(seq=7)!
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k1); !ok || ov.EnqueueSeq != 4 {
		t.Fatalf("after cut6, Pebble k1=%d ok=%v, want 4", ov.EnqueueSeq, ok)
	}
	if it, ok, err := h.store.LookupByItemKey(ctx, q1, k1); err != nil || !ok || it.EnqueueSeq != 7 {
		t.Fatalf("LookupByItemKey(k1) after cut6: it=%+v ok=%v err=%v", it, ok, err)
	}

	cut7 := mustBeginCut(t, h.store, 7)
	if err := h.store.CommitCheckpointCut(ctx, cut7); err != nil {
		t.Fatalf("CommitCheckpointCut(7): %v", err)
	}
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k1); !ok || ov.EnqueueSeq != 7 {
		t.Fatalf("after cut7, Pebble k1=%d ok=%v, want 7", ov.EnqueueSeq, ok)
	}

	// 4. Subtlety #3: Unmodified hot spill (MutSeq <= appliedCutSeq=7) writes directly to Pebble;
	// modified hot spill (MutSeq=8 > appliedCutSeq=7) defers to activeCut.rewrites.
	kUnmod, kMod := makeTestItemKey(100), makeTestItemKey(101)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 2000, ItemKey: kUnmod, EnqueueSeq: 2, MutSeq: 2, WALSeq: 2, Payload: makePayload(100, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(kUnmod): %v", err)
	}
	if got := h.store.PendingCutSize(); got != 0 {
		t.Fatalf("unmodified hot spill (MutSeq <= appliedCutSeq) should write directly, PendingCutSize=%d", got)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(kUnmod): %v", err)
	}
	if _, ok := mustRawExactExists(t, h.store.index, q1, kUnmod, 2); !ok {
		t.Fatalf("unmodified hot spill missing from Pebble after FlushPendingSST")
	}

	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 2000, ItemKey: kMod, EnqueueSeq: 3, MutSeq: 8, WALSeq: 8, Payload: makePayload(101, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(kMod): %v", err)
	}
	if got := h.store.PendingCutSize(); got != 1 {
		t.Fatalf("modified hot spill (MutSeq > appliedCutSeq) must defer, PendingCutSize=%d", got)
	}
}

func TestSingleCutCrashBeforeCommitAndIdempotency(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		q1 uint64 = 1
	)
	g1 := makeTestGroupID(0xCAFE)
	k1, k2, k3 := makeTestItemKey(1), makeTestItemKey(2), makeTestItemKey(3)
	for _, e := range []SpillEntry{
		{QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 256)},
		{QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 2, WALSeq: 2, Payload: makePayload(2, 256)},
	} {
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold: %v", err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	h.store.EnableSingleCut(2)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 2}); err != nil {
		t.Fatalf("CommitCheckpointCut(2): %v", err)
	}

	// Delete k1, reschedule k2 -> 2000 onto a new sealed segment, cancel group g1.
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 3); err != nil {
		t.Fatalf("DeleteItem(k1): %v", err)
	}
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k2, 2, 3); err != nil {
		t.Fatalf("DeleteItem(k2): %v", err)
	}
	rwPayload := makePayload(202, 512)
	rwItem, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 2000, ItemKey: k2, EnqueueSeq: 2, MutSeq: 3, WALSeq: 3, Payload: rwPayload,
	})
	if err != nil {
		t.Fatalf("PutDirectCold(k2@2000): %v", err)
	}
	if err := h.store.CancelGroup(ctx, q1, g1, 3); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}

	// Capture cut3 (embedded in checkpoint.bin), seal & sync rewrite segment,
	// AND flush a post-cut item k3(seq=4 > 3) into Pebble, then CRASH before CommitCheckpointCut(3)!
	cut3 := mustBeginCut(t, h.store, 3)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1500, ItemKey: k3, EnqueueSeq: 4, WALSeq: 4, Payload: makePayload(4, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k3): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(k3): %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}

	// Simulate crash + reopen!
	if err := h.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	h.store = nil

	reopened, err := Open(Config{
		ColdLog:             h.clog,
		Mem:                 h.memPart,
		Clock:               h.clk,
		DisableAutoSSTFlush: true,
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	h.store = reopened

	if got := h.store.AppliedCutSeq(); got != 2 {
		t.Fatalf("reopened AppliedCutSeq=%d, want 2", got)
	}
	if _, exists := h.clog.SegmentInfo(rwItem.Ref.SegmentID); !exists {
		t.Fatalf("Open() prematurely unlinked sealed rewrite segment %d before CommitCheckpointCut", rwItem.Ref.SegmentID)
	}

	// Execute Single-Cut recovery sequence: EnableSingleCut -> PurgeAboveSeq(3) -> CommitCheckpointCut(cut3).
	h.store.EnableSingleCut(3)
	if err := h.store.PurgeAboveSeq(ctx, 3); err != nil {
		t.Fatalf("PurgeAboveSeq(3): %v", err)
	}
	if _, ok := mustRawExactExists(t, h.store.index, q1, k3, 4); ok {
		t.Fatalf("post-cut k3(seq=4) survived PurgeAboveSeq(3)")
	}
	if err := h.store.CommitCheckpointCut(ctx, cut3); err != nil {
		t.Fatalf("CommitCheckpointCut(cut3): %v", err)
	}
	if got := h.store.AppliedCutSeq(); got != 3 {
		t.Fatalf("AppliedCutSeq after recovery=%d, want 3", got)
	}

	// Verify exact recovered state: ONLY k2@2000 with intact payload!
	items, err := h.store.ScanDueOrder(ctx, q1, 5000, 10)
	if err != nil || len(items) != 1 || items[0].ItemKey != k2 || items[0].AtMS != 2000 {
		t.Fatalf("ScanDueOrder after recovery: got=%+v err=%v, want [k2@2000]", items, err)
	}
	lease, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{items[0].Ref})
	if err != nil {
		t.Fatalf("ReadPayloadBatch(k2): %v", err)
	}
	if !bytes.Equal(lease.Payload(0), rwPayload) {
		lease.Release()
		t.Fatalf("recovered payload mismatch for k2")
	}
	lease.Release()

	// Verify strict idempotency (BugReapplyCommittedCut prevention):
	// move k2 -> 3000 at cut 5, then re-call stale CommitCheckpointCut(cut3).
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 2000, k2, 2, 5); err != nil {
		t.Fatalf("DeleteItem(k2@2000): %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 3000, ItemKey: k2, EnqueueSeq: 2, MutSeq: 5, WALSeq: 5, Payload: makePayload(205, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k2@3000): %v", err)
	}
	cut5 := mustBeginCut(t, h.store, 5)
	if err := h.store.CommitCheckpointCut(ctx, cut5); err != nil {
		t.Fatalf("CommitCheckpointCut(5): %v", err)
	}
	// Re-applying stale cut3 MUST be a strict no-op!
	if err := h.store.CommitCheckpointCut(ctx, cut3); err != nil {
		t.Fatalf("stale CommitCheckpointCut(cut3): %v", err)
	}
	if got := h.store.AppliedCutSeq(); got != 5 {
		t.Fatalf("stale CommitCheckpointCut regressed AppliedCutSeq to %d", got)
	}
	items, err = h.store.ScanDueOrder(ctx, q1, 5000, 10)
	if err != nil || len(items) != 1 || items[0].ItemKey != k2 || items[0].AtMS != 3000 {
		t.Fatalf("stale CommitCheckpointCut corrupted k2: got=%+v err=%v, want [k2@3000]", items, err)
	}
}

func TestSingleCutGCSegmentSafetyInvariants(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		q1 uint64 = 1
	)
	g1 := makeTestGroupID(0xBEEF)
	k1, k2 := makeTestItemKey(1), makeTestItemKey(2)
	for _, e := range []SpillEntry{
		{QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 512)},
		{QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 2, WALSeq: 2, GroupID: g1, Payload: makePayload(2, 512)},
	} {
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold: %v", err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}

	ev1, ok := mustRawExactExists(t, h.store.index, q1, k1, 1)
	if !ok {
		t.Fatalf("k1 missing from Pebble")
	}
	seg1 := ev1.Ref.SegmentID

	h.store.EnableSingleCut(2)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 2}); err != nil {
		t.Fatalf("CommitCheckpointCut(2): %v", err)
	}

	// (a) Defer delete k1 and defer CancelGroup(g1) covering k2, then run GC.
	// Neither row may be dropped from Pebble, and seg1 must NOT be unlinked!
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 3); err != nil {
		t.Fatalf("DeleteItem(k1): %v", err)
	}
	if err := h.store.CancelGroup(ctx, q1, g1, 3); err != nil {
		t.Fatalf("CancelGroup(g1): %v", err)
	}
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateLiveRatio: 0.99}); err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	if _, exists := h.clog.SegmentInfo(seg1); !exists {
		t.Fatalf("GC prematurely unlinked seg1 %d with uncommitted deferred delete/cancel", seg1)
	}
	if _, ok := mustRawExactExists(t, h.store.index, q1, k1, 1); !ok {
		t.Fatalf("GC dropped pre-cut k1 before CommitCheckpointCut")
	}
	if _, ok := mustRawExactExists(t, h.store.index, q1, k2, 2); !ok {
		t.Fatalf("GC swept pre-cut k2 using uncommitted CancelGroup before CommitCheckpointCut")
	}

	// (b) Direct RelocateSegment on seg1 must treat BOTH deferred-deleted k1 and
	// uncommitted-canceled k2 as LIVE, relocating both to a new segment seg2!
	res, err := h.store.RelocateSegment(ctx, seg1)
	if err != nil {
		t.Fatalf("RelocateSegment(seg1): %v", err)
	}
	if res.LiveItemsMoved != 2 || len(res.NewSegmentIDs) != 1 {
		t.Fatalf("RelocateSegment(seg1) dropped uncommitted deferred/canceled rows: %+v", res)
	}
	seg2 := res.NewSegmentIDs[0]
	ev1Moved, ok := mustRawExactExists(t, h.store.index, q1, k1, 1)
	if !ok || ev1Moved.Ref.SegmentID != seg2 {
		t.Fatalf("k1 not relocated intact to seg2=%d: ok=%v ev=%+v", seg2, ok, ev1Moved)
	}

	// (c) Uncommitted rewrite on sealed segRW must pin segRW against BOTH GC and RelocateSegment!
	kRW := makeTestItemKey(99)
	rwItem, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 2000, ItemKey: kRW, EnqueueSeq: 1, MutSeq: 4, WALSeq: 4, Payload: makePayload(99, 512),
	})
	if err != nil {
		t.Fatalf("PutDirectCold(kRW): %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal(segRW): %v", err)
	}
	segRW := rwItem.Ref.SegmentID

	if _, err := h.store.RelocateSegment(ctx, segRW); !errors.Is(err, coldlog.ErrSegmentRelocating) {
		t.Fatalf("expected ErrSegmentRelocating on rewrite-pinned segRW=%d, got %v", segRW, err)
	}
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateLiveRatio: 0.99}); err != nil {
		t.Fatalf("RunMaintenanceGC with rewrite-pinned segRW: %v", err)
	}
	if _, exists := h.clog.SegmentInfo(segRW); !exists {
		t.Fatalf("GC unlinked rewrite-pinned segRW=%d before CommitCheckpointCut", segRW)
	}

	// Freeze into inFlightCut: segRW must STILL remain pinned!
	cut4 := mustBeginCut(t, h.store, 4)
	if _, err := h.store.RelocateSegment(ctx, segRW); !errors.Is(err, coldlog.ErrSegmentRelocating) {
		t.Fatalf("expected ErrSegmentRelocating on inFlightCut-pinned segRW=%d, got %v", segRW, err)
	}

	// Now commit cut4:
	// - k1 is deleted from Pebble and decrements seg2's manifest (NOT stale seg1!).
	// - CancelGroup(g1, 3) eagerly sweeps k2 via [0x78|g1] so seg2 hits LiveCount=0 and GC recycles seg2!
	// - kRW commits to Pebble on segRW, unpinning segRW from inFlightCut!
	if err := h.store.CommitCheckpointCut(ctx, cut4); err != nil {
		t.Fatalf("CommitCheckpointCut(4): %v", err)
	}
	m2, ok := h.store.SegmentManifest(seg2)
	if !ok || m2.LiveCount != 0 {
		t.Fatalf("seg2 manifest after CommitCheckpointCut(4): ok=%v m=%+v (want LiveCount=0 after eager 0x78 sweep of k2)", ok, m2)
	}
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateLiveRatio: 0.99}); err != nil {
		t.Fatalf("RunMaintenanceGC post-cut4: %v", err)
	}
	if _, exists := h.clog.SegmentInfo(seg2); exists {
		t.Fatalf("seg2 %d was not swept and recycled by GC after CommitCheckpointCut(4)", seg2)
	}

	// Delete kRW, commit cut 5, and verify GC recycles segRW cleanly!
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 2000, kRW, 1, 5); err != nil {
		t.Fatalf("DeleteItem(kRW): %v", err)
	}
	cut5 := mustBeginCut(t, h.store, 5)
	if err := h.store.CommitCheckpointCut(ctx, cut5); err != nil {
		t.Fatalf("CommitCheckpointCut(5): %v", err)
	}
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateLiveRatio: 0.99}); err != nil {
		t.Fatalf("RunMaintenanceGC post-cut5: %v", err)
	}
	if _, exists := h.clog.SegmentInfo(segRW); exists {
		t.Fatalf("segRW %d was not recycled by GC after CommitCheckpointCut(5)", segRW)
	}
}

func TestSingleCutTryDeleteIndexedBatchSplit(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const q1 uint64 = 1
	keys := make([]queue.ItemKey, 6)
	for i := 1; i <= 5; i++ {
		keys[i] = makeTestItemKey(uint64(i))
	}
	// Pre-cut items 1, 2, 3.
	for i := 1; i <= 3; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: q1, AtMS: 1000, ItemKey: keys[i], EnqueueSeq: uint64(i), WALSeq: uint64(i), Payload: makePayload(uint64(i), 256),
		}); err != nil {
			t.Fatalf("PutDirectCold(%d): %v", i, err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST pre-cut: %v", err)
	}
	h.store.EnableSingleCut(3)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 3}); err != nil {
		t.Fatalf("CommitCheckpointCut(3): %v", err)
	}

	// Post-cut items 4, 5.
	for i := 4; i <= 5; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: q1, AtMS: 1000, ItemKey: keys[i], EnqueueSeq: uint64(i), WALSeq: uint64(i), Payload: makePayload(uint64(i), 256),
		}); err != nil {
			t.Fatalf("PutDirectCold(%d): %v", i, err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST post-cut: %v", err)
	}

	// 1. All-deferred batch [1, 2] -> zero Pebble Apply calls!
	applyBefore := h.store.applySeq.Load()
	ok, err := h.store.TryDeleteIndexedBatch(ctx, []ColdItem{
		{QueueID: q1, AtMS: 1000, ItemKey: keys[1], EnqueueSeq: 1},
		{QueueID: q1, AtMS: 1000, ItemKey: keys[2], EnqueueSeq: 2},
	}, 6, nil)
	if err != nil || !ok {
		t.Fatalf("TryDeleteIndexedBatch(all-deferred): ok=%v err=%v", ok, err)
	}
	if got := h.store.applySeq.Load(); got != applyBefore {
		t.Fatalf("all-deferred TryDeleteIndexedBatch performed %d Pebble Applies, want 0", got-applyBefore)
	}
	for i := 1; i <= 2; i++ {
		if _, exists := mustRawExactExists(t, h.store.index, q1, keys[i], uint64(i)); !exists {
			t.Fatalf("pre-cut item %d mutated in Pebble before CommitCheckpointCut", i)
		}
	}

	// 2. Mixed batch [3 (deferred), 4 (direct), 5 (direct)].
	ok, err = h.store.TryDeleteIndexedBatch(ctx, []ColdItem{
		{QueueID: q1, AtMS: 1000, ItemKey: keys[3], EnqueueSeq: 3},
		{QueueID: q1, AtMS: 1000, ItemKey: keys[4], EnqueueSeq: 4},
		{QueueID: q1, AtMS: 1000, ItemKey: keys[5], EnqueueSeq: 5},
	}, 7, nil)
	if err != nil || !ok {
		t.Fatalf("TryDeleteIndexedBatch(mixed): ok=%v err=%v", ok, err)
	}
	// Pre-cut item 3 still in Pebble; post-cut items 4, 5 deleted directly from Pebble!
	if _, exists := mustRawExactExists(t, h.store.index, q1, keys[3], 3); !exists {
		t.Fatalf("pre-cut item 3 mutated in Pebble during mixed TryDeleteIndexedBatch")
	}
	for i := 4; i <= 5; i++ {
		if _, exists := mustRawExactExists(t, h.store.index, q1, keys[i], uint64(i)); exists {
			t.Fatalf("post-cut item %d still in Pebble after mixed TryDeleteIndexedBatch", i)
		}
	}
	if items, err := h.store.ScanDueOrder(ctx, q1, 5000, 10); err != nil || len(items) != 0 {
		t.Fatalf("ScanDueOrder after batch deletes: got=%+v err=%v, want empty", items, err)
	}

	// Commit cut 7 -> physically deletes 1, 2, 3 from Pebble and clears eligibility!
	cut7 := mustBeginCut(t, h.store, 7)
	if len(cut7.Deletes) != 3 {
		t.Fatalf("cut7.Deletes len=%d, want 3", len(cut7.Deletes))
	}
	if err := h.store.CommitCheckpointCut(ctx, cut7); err != nil {
		t.Fatalf("CommitCheckpointCut(7): %v", err)
	}
	for i := 1; i <= 3; i++ {
		if _, exists := mustRawExactExists(t, h.store.index, q1, keys[i], uint64(i)); exists {
			t.Fatalf("pre-cut item %d still in Pebble after CommitCheckpointCut(7)", i)
		}
	}
	if eligs, err := h.store.ScanDueEligibility(ctx, 5000, 10); err != nil || len(eligs) != 0 {
		t.Fatalf("ScanDueEligibility after cut7: got=%+v err=%v, want empty", eligs, err)
	}
}

func TestSingleCutDeleteDirectForRestoreAndEligibilityMasking(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1, k2, k3 := makeTestItemKey(1), makeTestItemKey(2), makeTestItemKey(3)
	for _, e := range []SpillEntry{
		{QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 128)},
		{QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 2, WALSeq: 2, Payload: makePayload(2, 128)},
		{QueueID: q1, AtMS: 2000, ItemKey: k3, EnqueueSeq: 3, WALSeq: 3, Payload: makePayload(3, 128)},
	} {
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold: %v", err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	h.store.EnableSingleCut(3)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 3}); err != nil {
		t.Fatalf("CommitCheckpointCut(3): %v", err)
	}

	// Defer delete k1@1000 and k3@2000: ScanDueEligibility MUST reflect exact live counts
	// (bucket 1000 drops from 2 -> 1; bucket 2000 disappears completely!).
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 4); err != nil {
		t.Fatalf("DeleteItem(k1): %v", err)
	}
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 2000, k3, 3, 4); err != nil {
		t.Fatalf("DeleteItem(k3): %v", err)
	}
	// Also test deleting a rewrite that was NEVER in Pebble at AtMS=1000: must NOT under-count k2!
	kHotOnly := makeTestItemKey(99)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: kHotOnly, EnqueueSeq: 2, MutSeq: 5, WALSeq: 5, Payload: makePayload(99, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(kHotOnly): %v", err)
	}
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, kHotOnly, 2, 5); err != nil {
		t.Fatalf("DeleteItem(kHotOnly): %v", err)
	}

	eligs, err := h.store.ScanDueEligibility(ctx, 5000, 10)
	if err != nil {
		t.Fatalf("ScanDueEligibility: %v", err)
	}
	if len(eligs) != 1 || eligs[0].AtMS != 1000 || eligs[0].QueueID != q1 || eligs[0].Count != 1 {
		t.Fatalf("ScanDueEligibility with deferred deletes: got=%+v, want [{AtMS:1000 Q:1 Count:1}]", eligs)
	}

	// Freeze into inFlightCut and confirm ScanDueEligibility STILL masks accurately.
	_ = mustBeginCut(t, h.store, 5)
	eligs, err = h.store.ScanDueEligibility(ctx, 5000, 10)
	if err != nil {
		t.Fatalf("ScanDueEligibility with inFlightCut: %v", err)
	}
	if len(eligs) != 1 || eligs[0].AtMS != 1000 || eligs[0].Count != 1 {
		t.Fatalf("ScanDueEligibility with inFlightCut: got=%+v, want [{AtMS:1000 Q:1 Count:1}]", eligs)
	}
	h.store.AbortCheckpointCut()

	// DeleteDirectForRestore must bypass Single-Cut deferral and immediately delete k2@1000 from Pebble!
	if err := h.store.DeleteDirectForRestore(ctx, q1, 1000, k2, 2); err != nil {
		t.Fatalf("DeleteDirectForRestore(k2): %v", err)
	}
	if _, ok := mustRawExactExists(t, h.store.index, q1, k2, 2); ok {
		t.Fatalf("DeleteDirectForRestore left k2 in Pebble 0x7B")
	}
	if _, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k2); ok {
		t.Fatalf("DeleteDirectForRestore left k2 in Pebble 0x79")
	}
	eligs, err = h.store.ScanDueEligibility(ctx, 5000, 10)
	if err != nil || len(eligs) != 0 {
		t.Fatalf("ScanDueEligibility after DeleteDirectForRestore: got=%+v err=%v, want empty", eligs, err)
	}
}

func TestSingleCutSameSeqNonEmptyCutGen(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1 := makeTestItemKey(1)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	h.store.EnableSingleCut(1)
	cut1 := mustBeginCut(t, h.store, 1)
	if cut1.CutGen != 1 {
		t.Fatalf("cut1.CutGen=%d, want 1", cut1.CutGen)
	}
	if err := h.store.CommitCheckpointCut(ctx, cut1); err != nil {
		t.Fatalf("CommitCheckpointCut(cut1): %v", err)
	}
	if h.store.AppliedCutSeq() != 1 || h.store.AppliedCutGen() != 1 {
		t.Fatalf("after cut1: seq=%d gen=%d, want 1/1", h.store.AppliedCutSeq(), h.store.AppliedCutGen())
	}

	// Simulate an unmodified/reclaim mutation landing in activeCut while WAL seq stays at 1!
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 1); err != nil {
		t.Fatalf("DeleteItem(k1): %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 2000, ItemKey: k1, EnqueueSeq: 1, MutSeq: 2, WALSeq: 1, Payload: makePayload(10, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k1@2000): %v", err)
	}

	// BeginCheckpointCut at the SAME CutSeq=1 with non-empty activeCut must bump CutGen to 2!
	cut1Gen2 := mustBeginCut(t, h.store, 1)
	if cut1Gen2.CutSeq != 1 || cut1Gen2.CutGen != 2 {
		t.Fatalf("cut1Gen2=(seq=%d, gen=%d), want (1, 2)", cut1Gen2.CutSeq, cut1Gen2.CutGen)
	}
	if err := h.store.CommitCheckpointCut(ctx, cut1Gen2); err != nil {
		t.Fatalf("CommitCheckpointCut(cut1Gen2): %v", err)
	}
	if h.store.AppliedCutSeq() != 1 || h.store.AppliedCutGen() != 2 {
		t.Fatalf("after cut1Gen2: seq=%d gen=%d, want 1/2", h.store.AppliedCutSeq(), h.store.AppliedCutGen())
	}
	if _, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k1); ok {
		t.Fatalf("same-CutSeq non-empty cut was dropped: old k1@1000 still in Pebble")
	}
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 2000, k1); !ok || ov.EnqueueSeq != 1 {
		t.Fatalf("same-CutSeq non-empty cut was dropped: k1@2000 missing from Pebble")
	}

	// Reopen and verify (AppliedCutSeq=1, AppliedCutGen=2) survived durably in 0x7C|0x08!
	if err := h.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	h.store = nil
	reopened, err := Open(Config{
		ColdLog:             h.clog,
		Mem:                 h.memPart,
		Clock:               h.clk,
		DisableAutoSSTFlush: true,
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	h.store = reopened
	if h.store.AppliedCutSeq() != 1 || h.store.AppliedCutGen() != 2 {
		t.Fatalf("reopened (seq=%d, gen=%d), want (1, 2)", h.store.AppliedCutSeq(), h.store.AppliedCutGen())
	}

	// Move k1 -> 3000 at (seq=1, gen=3), then verify re-applying stale cut1Gen2 is a strict idempotent no-op!
	h.store.EnableSingleCut(1)
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 2000, k1, 1, 1); err != nil {
		t.Fatalf("DeleteItem(k1@2000): %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 3000, ItemKey: k1, EnqueueSeq: 1, MutSeq: 3, WALSeq: 1, Payload: makePayload(11, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k1@3000): %v", err)
	}
	cut1Gen3 := mustBeginCut(t, h.store, 1)
	if cut1Gen3.CutGen != 3 {
		t.Fatalf("cut1Gen3.CutGen=%d, want 3", cut1Gen3.CutGen)
	}
	if err := h.store.CommitCheckpointCut(ctx, cut1Gen3); err != nil {
		t.Fatalf("CommitCheckpointCut(cut1Gen3): %v", err)
	}
	// Stale (seq=1, gen=2) must be ignored!
	if err := h.store.CommitCheckpointCut(ctx, cut1Gen2); err != nil {
		t.Fatalf("stale CommitCheckpointCut(cut1Gen2): %v", err)
	}
	if h.store.AppliedCutGen() != 3 {
		t.Fatalf("stale cut regressed AppliedCutGen to %d", h.store.AppliedCutGen())
	}
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 3000, k1); !ok || ov.EnqueueSeq != 1 {
		t.Fatalf("stale cut corrupted k1@3000: ok=%v ov=%+v", ok, ov)
	}
}

func TestSingleCutOverlayCancelCollisionAtZeroEffCut(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		q1 uint64 = 1
	)
	g1 := makeTestGroupID(0x7777)
	k1 := makeTestItemKey(1)
	k2 := makeTestItemKey(2)

	// Enable Single-Cut with durableCutSeq == 0 (no checkpoint yet!).
	h.store.EnableSingleCut(0)

	// 1. Pebble collision at effCut == 0: Put(k1, seq=2) -> FlushPendingSST -> CancelGroup(g1, 5) -> Put(k1, seq=9).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 2, WALSeq: 2, GroupID: g1, Payload: makePayload(2, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k1, seq=2): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(seq=2): %v", err)
	}

	// 2. Also test in-memory pendingExact collision at effCut == 0: Put(k2, seq=3) left in pendingExact!
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 3, WALSeq: 3, GroupID: g1, Payload: makePayload(3, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k2, seq=3): %v", err)
	}
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers: %v", err)
	}

	// CancelGroup(g1, 5) goes ONLY into activeCut.groupCancels (not Pebble!).
	if err := h.store.CancelGroup(ctx, q1, g1, 5); err != nil {
		t.Fatalf("CancelGroup(g1, 5): %v", err)
	}

	// Re-enqueue BOTH k1(seq=9) and k2(seq=10) at the EXACT SAME AtMS=1000!
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 9, WALSeq: 9, GroupID: g1, Payload: makePayload(9, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k1, seq=9): %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 10, WALSeq: 10, GroupID: g1, Payload: makePayload(10, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k2, seq=10): %v", err)
	}

	// FlushPendingSST MUST NOT clobber Pebble 0x79(k1, seq=2) or 0x79(k2, seq=3) before CommitCheckpointCut!
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(seq=9,10): %v", err)
	}
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k1); !ok || ov.EnqueueSeq != 2 {
		t.Fatalf("Pebble 0x79(k1) was clobbered at effCut==0 before CommitCheckpointCut: ok=%v seq=%d", ok, ov.EnqueueSeq)
	}
	// k2(seq=3) was still in pendingExact (> effCut=0) while activeCut.rewrites
	// held colliding k2(seq=10), so symmetric order-collision detection moves
	// k2(seq=3) into activeCut.rewrites too and leaves Pebble 0x79(k2) untouched.
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k2); ok && ov.EnqueueSeq != 3 {
		t.Fatalf("Pebble 0x79(k2) was clobbered at effCut==0 before CommitCheckpointCut: ok=%v seq=%d", ok, ov.EnqueueSeq)
	}

	// Logical reads must see k1(seq=9) and k2(seq=10)!
	items, err := h.store.ScanDueOrder(ctx, q1, 5000, 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("ScanDueOrder before cut: got=%+v err=%v, want 2 items", items, err)
	}
	seen := map[queue.ItemKey]uint64{}
	for _, it := range items {
		seen[it.ItemKey] = it.EnqueueSeq
	}
	if seen[k1] != 9 || seen[k2] != 10 {
		t.Fatalf("ScanDueOrder seqs: k1=%d k2=%d, want 9/10", seen[k1], seen[k2])
	}

	// CommitCheckpointCut atomically writes 0x7C|0x02 g1=5 AND 0x79(9,10) <-> 0x7B(9,10)!
	cut10 := mustBeginCut(t, h.store, 10)
	if err := h.store.CommitCheckpointCut(ctx, cut10); err != nil {
		t.Fatalf("CommitCheckpointCut(10): %v", err)
	}
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k1); !ok || ov.EnqueueSeq != 9 {
		t.Fatalf("after cut10, Pebble 0x79(k1): ok=%v seq=%d, want 9", ok, ov.EnqueueSeq)
	}
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k2); !ok || ov.EnqueueSeq != 10 {
		t.Fatalf("after cut10, Pebble 0x79(k2): ok=%v seq=%d, want 10", ok, ov.EnqueueSeq)
	}
}

func TestSingleCutWALFloorNeverMixesPartitionSeqOrStaleAppliedWAL(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		q1 uint64 = 1
		q2 uint64 = 2
	)
	g1 := makeTestGroupID(0x1234)
	k1 := makeTestItemKey(1)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 10, GroupID: g1, Payload: makePayload(1, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.store.SetStoreMeta(ctx, StoreMeta{AppliedWALSeq: 10}); err != nil {
		t.Fatalf("SetStoreMeta: %v", err)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}

	h.store.EnableSingleCut(3)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 3, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(3): %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("expected WALReclaimFloor=0 after durable checkpoint, got %d", floor)
	}

	// CancelGroup and BulkCancel take PartitionSeq (4, 5), NOT GroupLSN, and must
	// NOT pull WALReclaimFloor() backwards to PartitionSeq or stale AppliedWALSeq=10!
	if err := h.store.CancelGroup(ctx, q1, g1, 4); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if err := h.store.BulkCancel(ctx, q2, 5); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("CancelGroup/BulkCancel polluted WALReclaimFloor=%d, want 0", floor)
	}

	// DeleteItem (walSeq == 0) must NOT fall back to enqueueSeq=1 or AppliedWALSeq=10.
	if err := h.store.DeleteItem(ctx, q1, 1000, k1, 1); err != nil {
		t.Fatalf("DeleteItem(walSeq=0): %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("DeleteItem(walSeq=0) polluted WALReclaimFloor=%d, want 0", floor)
	}

	// DeleteItemWithWALSeq with genuine GroupLSN=25 MUST pin strictly at 25.
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 25); err != nil {
		t.Fatalf("DeleteItemWithWALSeq(walSeq=25): %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 25 {
		t.Fatalf("DeleteItemWithWALSeq(walSeq=25): WALReclaimFloor=%d, want 25", floor)
	}
}

// Regression test for P0-1: first-checkpoint (appliedCutSeq==0) and double-crash
// reopen with Config.SingleCut=true must never unlink sealed rewrite segments
// before CommitCheckpointCut runs, and FlushAndSeal must persist dirty manifests.
func TestSingleCutFirstCheckpointDoubleCrashPreservesSealedRewriteSegment(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1 := makeTestItemKey(1)
	// Write initial row at effCut==0, flush to Pebble, then write a colliding
	// rewrite onto a fresh sealed segment BEFORE any checkpoint has ever committed
	// (appliedCutSeq == 0, appliedCutGen == 0).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=1): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal(seg1): %v", err)
	}

	rwPayload := makePayload(77, 512)
	rwItem, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 2, WALSeq: 2, Payload: rwPayload,
	})
	if err != nil {
		t.Fatalf("PutDirectCold(seq=2 colliding): %v", err)
	}
	if h.store.PendingCutSize() != 1 {
		t.Fatalf("expected colliding put at effCut==0 in activeCut, PendingCutSize=%d", h.store.PendingCutSize())
	}
	cut2 := mustBeginCut(t, h.store, 2)
	// Seal & persist dirty manifests via FlushAndSeal (no CommitCheckpointCut yet!).
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal(segRW): %v", err)
	}
	segRW := rwItem.Ref.SegmentID

	// Crash #1 + reopen with Config.SingleCut=true (without committing cut2 yet).
	_ = h.store.Close()
	h.store = nil
	s1, err := Open(Config{
		ColdLog:             h.clog,
		Mem:                 h.memPart,
		Clock:               h.clk,
		DisableAutoSSTFlush: true,
		SingleCut:           true,
	})
	if err != nil {
		t.Fatalf("reopen #1: %v", err)
	}
	if _, exists := h.clog.SegmentInfo(segRW); !exists {
		_ = s1.Close()
		t.Fatalf("reopen #1 unlinked sealed rewrite segment %d", segRW)
	}
	// Crash #2 immediately (double crash before CommitCheckpointCut!).
	_ = s1.Close()

	s2, err := Open(Config{
		ColdLog:             h.clog,
		Mem:                 h.memPart,
		Clock:               h.clk,
		DisableAutoSSTFlush: true,
		SingleCut:           true,
	})
	if err != nil {
		t.Fatalf("reopen #2: %v", err)
	}
	h.store = s2
	if _, exists := h.clog.SegmentInfo(segRW); !exists {
		t.Fatalf("reopen #2 (double crash) unlinked sealed rewrite segment %d", segRW)
	}

	h.store.EnableSingleCut(2)
	if err := h.store.CommitCheckpointCut(ctx, cut2); err != nil {
		t.Fatalf("CommitCheckpointCut(cut2): %v", err)
	}
	items, err := h.store.ScanDueOrder(ctx, q1, 5000, 10)
	if err != nil || len(items) != 1 || items[0].EnqueueSeq != 2 {
		t.Fatalf("ScanDueOrder after double-crash commit: items=%+v err=%v", items, err)
	}
	lease, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{items[0].Ref})
	if err != nil {
		t.Fatalf("ReadPayloadBatch(segRW): %v", err)
	}
	if !bytes.Equal(lease.Payload(0), rwPayload) {
		lease.Release()
		t.Fatalf("payload mismatch after double-crash recovery")
	}
	lease.Release()
}

// Regression test for P0-2: unmodified hot spill in pendingExact -> rescheduled into
// activeCut.rewrites -> CommitCheckpointCut (without FlushPendingSST) must prune the
// stale pendingExact copy so a later FlushPendingSST never resurrects the old AtMS.
func TestSingleCutUnmodifiedHotSpillRescheduleNoResurrection(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1 := makeTestItemKey(1)
	h.store.EnableSingleCut(5)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 5, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(5): %v", err)
	}

	// Unmodified hot spill (MutSeq=2 <= appliedCutSeq=5) enters pendingExact directly.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 2, MutSeq: 2, WALSeq: 2, Payload: makePayload(1, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(unmodified spill): %v", err)
	}
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers: %v", err)
	}

	// Reschedule k1 from 1000 -> 2000 into activeCut before FlushPendingSST runs.
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 2, 6); err != nil {
		t.Fatalf("DeleteItem(k1@1000): %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 2000, ItemKey: k1, EnqueueSeq: 2, MutSeq: 6, WALSeq: 6, Payload: makePayload(2, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(k1@2000): %v", err)
	}

	// CommitCheckpointCut WITHOUT calling FlushPendingSST first!
	cut6 := mustBeginCut(t, h.store, 6)
	if err := h.store.CommitCheckpointCut(ctx, cut6); err != nil {
		t.Fatalf("CommitCheckpointCut(6): %v", err)
	}
	// Now run FlushPendingSST: stale k1@1000 MUST NOT resurrect!
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST after cut6: %v", err)
	}
	if _, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k1); ok {
		t.Fatalf("stale k1@1000 resurrected from pendingExact into Pebble!")
	}
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 2000, k1); !ok || ov.EnqueueSeq != 2 {
		t.Fatalf("expected k1@2000 in Pebble, ok=%v ov=%+v", ok, ov)
	}
	items, err := h.store.ScanDueOrder(ctx, q1, 5000, 10)
	if err != nil || len(items) != 1 || items[0].AtMS != 2000 {
		t.Fatalf("ScanDueOrder: got=%+v err=%v, want [k1@2000]", items, err)
	}
}

// Regression test for P0-3: colliding PutDirectCold at effCut==0 routes directly
// into activeCut.rewrites (not pendingExact), and FlushPendingSST never moves a
// <= effectiveDurableCut item out of an already-captured checkpoint into activeCut.
func TestSingleCutEffCutZeroCollisionBeforeBeginCheckpoint(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1 := makeTestItemKey(1)
	h.store.EnableSingleCut(0)

	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=1): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(seq=1): %v", err)
	}

	// Colliding put at effCut==0 with NO overlay cancels yet must STILL detect
	// Pebble 0x79(seq=1) via bloom+Get and route directly to activeCut.rewrites.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 2, WALSeq: 2, Payload: makePayload(2, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=2): %v", err)
	}
	if h.store.PendingCutSize() != 1 {
		t.Fatalf("expected colliding put at effCut==0 in activeCut, PendingCutSize=%d", h.store.PendingCutSize())
	}

	cut2 := mustBeginCut(t, h.store, 2)
	if len(cut2.Rewrites) != 1 || cut2.Rewrites[0].EnqueueSeq != 2 {
		t.Fatalf("cut2.Rewrites=%+v, want [seq=2]", cut2.Rewrites)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST mid-cut2: %v", err)
	}
	if err := h.store.CommitCheckpointCut(ctx, cut2); err != nil {
		t.Fatalf("CommitCheckpointCut(2): %v", err)
	}
	if ov, ok := mustRawOrderExists(t, h.store.index, q1, 1000, k1); !ok || ov.EnqueueSeq != 2 {
		t.Fatalf("expected k1(seq=2) in Pebble after cut2, ok=%v ov=%+v", ok, ov)
	}
}

// Regression test for P1-2: CancelGroup/BulkCancel with maxCancelSeq <= appliedCutSeq
// always defer under Single-Cut (zero Pebble writes), and PutDirectCold with
// EnqueueSeq <= effCut and MutSeq == 0 fails closed into activeCut.rewrites.
func TestSingleCutSameSeqCancelAndMutSeqZeroFailClosed(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const (
		q1 uint64 = 1
		q2 uint64 = 2
	)
	g1 := makeTestGroupID(0x9999)
	h.store.EnableSingleCut(5)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 5, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(5): %v", err)
	}

	applyBefore := h.store.applySeq.Load()
	if err := h.store.CancelGroup(ctx, q1, g1, 3); err != nil {
		t.Fatalf("CancelGroup(seq=3 <= appliedCutSeq=5): %v", err)
	}
	if err := h.store.BulkCancel(ctx, q2, 3); err != nil {
		t.Fatalf("BulkCancel(seq=3 <= appliedCutSeq=5): %v", err)
	}
	if got := h.store.applySeq.Load(); got != applyBefore {
		t.Fatalf("CancelGroup/BulkCancel <= appliedCutSeq wrote directly to Pebble (%d applies)", got-applyBefore)
	}
	if h.store.PendingCutSize() != 2 {
		t.Fatalf("PendingCutSize=%d, want 2", h.store.PendingCutSize())
	}

	// MutSeq == 0 with EnqueueSeq=2 <= effCut=5 MUST fail closed into activeCut.rewrites!
	kFailClosed := makeTestItemKey(50)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: kFailClosed, EnqueueSeq: 2, MutSeq: 0, WALSeq: 2, Payload: makePayload(50, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(MutSeq=0): %v", err)
	}
	if h.store.PendingCutSize() != 3 {
		t.Fatalf("MutSeq==0 with EnqueueSeq<=effCut failed open into pendingExact, PendingCutSize=%d", h.store.PendingCutSize())
	}

	// Explicit MutSeq=2 <= appliedCutSeq=5 writes directly (not deferred).
	kDirect := makeTestItemKey(51)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: kDirect, EnqueueSeq: 2, MutSeq: 2, WALSeq: 2, Payload: makePayload(51, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(MutSeq=2): %v", err)
	}
	if h.store.PendingCutSize() != 3 {
		t.Fatalf("explicit MutSeq<=appliedCutSeq should not defer, PendingCutSize=%d", h.store.PendingCutSize())
	}
}

// Regression test for P1-3: draining the last rewrite or delete from activeCut
// resets minWALSeq to 0 so WALReclaimFloor() does not remain permanently stuck.
func TestSingleCutDrainedOverlayClearsWALFloor(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1 := makeTestItemKey(1)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=1): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	h.store.EnableSingleCut(1)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 1, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(1): %v", err)
	}

	// 1. Colliding post-cut rewrite pins activeCut.minWALSeq = 42, then deleting it
	// drains activeCut to size 0 and clears minWALSeq (after syncing coldlog).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 2, WALSeq: 42, Payload: makePayload(2, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=2): %v", err)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 42 {
		t.Fatalf("expected WALReclaimFloor=42 while rewrite active, got %d", floor)
	}
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 2, 43); err != nil {
		t.Fatalf("DeleteItem(seq=2): %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("WALReclaimFloor stuck at %d after activeCut rewrite drained", floor)
	}

	// 2. Sole deferred delete pins activeCut.minWALSeq = 50, then DeleteDirectForRestore
	// removes it and clears minWALSeq.
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 50); err != nil {
		t.Fatalf("DeleteItem(seq=1): %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 50 {
		t.Fatalf("expected WALReclaimFloor=50 while delete active, got %d", floor)
	}
	if err := h.store.DeleteDirectForRestore(ctx, q1, 1000, k1, 1); err != nil {
		t.Fatalf("DeleteDirectForRestore: %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("WALReclaimFloor stuck at %d after activeCut delete removed", floor)
	}
}

// Regression test for P1-5: TryDeleteIndexedBatch all-deferred path with a failing
// tombstones callback must leave activeCut untouched.
func TestSingleCutTryDeleteIndexedBatchTombstoneErrorLeavesActiveCutUntouched(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1, k2 := makeTestItemKey(1), makeTestItemKey(2)
	for i, k := range []queue.ItemKey{k1, k2} {
		seq := uint64(i + 1)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: q1, AtMS: 1000, ItemKey: k, EnqueueSeq: seq, WALSeq: seq, Payload: makePayload(seq, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold: %v", err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	h.store.EnableSingleCut(2)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 2, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(2): %v", err)
	}

	errBoom := errors.New("injected tombstone write failure")
	ok, err := h.store.TryDeleteIndexedBatch(ctx, []ColdItem{
		{QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1},
		{QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 2},
	}, 3, func(w IndexWriter) error {
		return errBoom
	})
	if !errors.Is(err, errBoom) || ok {
		t.Fatalf("expected (false, errBoom), got (%v, %v)", ok, err)
	}
	if h.store.PendingCutSize() != 0 {
		t.Fatalf("failing tombstones callback mutated activeCut: PendingCutSize=%d", h.store.PendingCutSize())
	}
	items, err := h.store.ScanDueOrder(ctx, q1, 5000, 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("items lost after failed TryDeleteIndexedBatch: got=%+v err=%v", items, err)
	}
}

// Concurrent -race pipeline stress test exercising concurrent PutDirectCold
// (collisions + unmodified hot spills), DeleteItemWithWALSeq, FlushPendingSST,
// BeginCheckpointCut/AbortCheckpointCut/CommitCheckpointCut, reads, and RunMaintenanceGC,
// verifying strict raw Pebble 0x79 <-> 0x7B <-> 0x7A bijection and zero resurrections.
func TestSingleCutConcurrentFlushAndCommitCutRace(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 32<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	h.store.EnableSingleCut(0)

	const (
		numQueues  = 3
		numKeys    = 12
		iterations = 40
	)
	var (
		errCh = make(chan error, 16)
		done  = make(chan struct{})
	)
	reportErr := func(err error) {
		if err != nil {
			select {
			case errCh <- err:
			default:
			}
		}
	}

	// Background SST flusher goroutine.
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		for {
			select {
			case <-done:
				return
			default:
				if _, err := h.store.FlushPendingSST(ctx); err != nil {
					reportErr(err)
					return
				}
			}
		}
	}()

	// Background reader goroutine exercising all 3-layer read paths concurrently.
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
				qID := uint64((i % numQueues) + 1)
				if _, err := h.store.ScanDueOrder(ctx, qID, 10_000, 32); err != nil {
					reportErr(err)
					return
				}
				if _, err := h.store.ScanDueEligibility(ctx, 10_000, 32); err != nil {
					reportErr(err)
					return
				}
				k := makeTestItemKey(uint64((i % numKeys) + 1))
				if _, _, err := h.store.LookupByItemKey(ctx, qID, k); err != nil {
					reportErr(err)
					return
				}
			}
		}
	}()

	// Background GC goroutine.
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		for {
			select {
			case <-done:
				return
			default:
				if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateLiveRatio: 0.75}); err != nil {
					reportErr(err)
					return
				}
			}
		}
	}()

	// Main mutator + checkpointer loop tracking ground-truth logical live state.
	type liveRec struct {
		atMS   int64
		enqSeq uint64
	}
	type itemSlot struct {
		qID uint64
		key queue.ItemKey
	}
	oracle := make(map[itemSlot]liveRec)
	var seq uint64

	for iter := 1; iter <= iterations; iter++ {
		qID := uint64((iter % numQueues) + 1)
		key := makeTestItemKey(uint64((iter % numKeys) + 1))
		slot := itemSlot{qID: qID, key: key}
		atMS := int64(1000 + (iter%4)*100)

		if cur, alive := oracle[slot]; alive {
			seq++
			if iter%3 == 0 {
				// Ack / delete existing item.
				if err := h.store.DeleteItemWithWALSeq(ctx, qID, cur.atMS, key, cur.enqSeq, seq); err != nil {
					t.Fatalf("iter %d DeleteItem: %v", iter, err)
				}
				delete(oracle, slot)
			} else {
				// Reschedule existing item (including same-AtMS and new-AtMS rewrites).
				if err := h.store.DeleteItemWithWALSeq(ctx, qID, cur.atMS, key, cur.enqSeq, seq); err != nil {
					t.Fatalf("iter %d reschedule DeleteItem: %v", iter, err)
				}
				if _, err := h.store.PutDirectCold(ctx, SpillEntry{
					QueueID: qID, AtMS: atMS, ItemKey: key, EnqueueSeq: cur.enqSeq, MutSeq: seq, WALSeq: seq,
					Payload: makePayload(seq, 256),
				}); err != nil {
					t.Fatalf("iter %d reschedule PutDirectCold: %v", iter, err)
				}
				oracle[slot] = liveRec{atMS: atMS, enqSeq: cur.enqSeq}
			}
		} else {
			seq++
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID: qID, AtMS: atMS, ItemKey: key, EnqueueSeq: seq, WALSeq: seq,
				Payload: makePayload(seq, 256),
			}); err != nil {
				t.Fatalf("iter %d enqueue PutDirectCold: %v", iter, err)
			}
			oracle[slot] = liveRec{atMS: atMS, enqSeq: seq}
		}

		if iter%5 == 0 {
			// Exercise AbortCheckpointCut mid-stream.
			_ = mustBeginCut(t, h.store, seq)
			h.store.AbortCheckpointCut()
		}
		if iter%4 == 0 {
			cut := mustBeginCut(t, h.store, seq)
			if _, err := h.store.FlushPendingSST(ctx); err != nil {
				t.Fatalf("iter %d FlushPendingSST: %v", iter, err)
			}
			if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
				t.Fatalf("iter %d CommitCheckpointCut: %v", iter, err)
			}
		}
	}

	close(done)
	<-flushDone
	<-readDone
	<-gcDone
	select {
	case err := <-errCh:
		t.Fatalf("concurrent goroutine error: %v", err)
	default:
	}

	// Final checkpoint cut to materialize all remaining overlay entries into Pebble.
	finalCut := mustBeginCut(t, h.store, seq)
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("final FlushPendingSST: %v", err)
	}
	if err := h.store.CommitCheckpointCut(ctx, finalCut); err != nil {
		t.Fatalf("final CommitCheckpointCut: %v", err)
	}

	// Verify exact logical state + strict raw Pebble 0x79 <-> 0x7B <-> 0x7A bijection!
	rawExact := make(map[exactKey]ExactItemValue)
	low, up := familyBounds(FamilyExactItem)
	if err := h.store.scanRange(low, up, func(k, v []byte) error {
		ik, enqSeq, err := DecodeExactItemKey(k)
		if err != nil {
			return err
		}
		ev, err := DecodeExactItemVal(v)
		if err != nil {
			return err
		}
		rawExact[exactKey{queueID: ev.QueueID, itemKey: ik, enqueueSeq: enqSeq}] = ev
		return nil
	}); err != nil {
		t.Fatalf("scan 0x7B: %v", err)
	}

	rawOrder := make(map[orderKey]OrderValue)
	low, up = familyBounds(FamilyOrder)
	if err := h.store.scanRange(low, up, func(k, v []byte) error {
		qID, atMS, ik, err := DecodeOrderKey(k)
		if err != nil {
			return err
		}
		ov, err := DecodeOrderVal(v)
		if err != nil {
			return err
		}
		rawOrder[orderKey{queueID: qID, atMS: atMS, itemKey: ik}] = ov
		return nil
	}); err != nil {
		t.Fatalf("scan 0x79: %v", err)
	}

	if len(rawExact) != len(oracle) || len(rawOrder) != len(oracle) {
		t.Fatalf("raw Pebble count mismatch: 0x7B=%d 0x79=%d oracle=%d", len(rawExact), len(rawOrder), len(oracle))
	}
	wantElig := make(map[eligKey]uint32)
	for slot, rec := range oracle {
		ek := exactKey{queueID: slot.qID, itemKey: slot.key, enqueueSeq: rec.enqSeq}
		ev, ok := rawExact[ek]
		if !ok || ev.AtMS != rec.atMS {
			t.Fatalf("missing/mismatched 0x7B for %+v: ok=%v ev=%+v wantAt=%d", slot, ok, ev, rec.atMS)
		}
		okKey := orderKey{queueID: slot.qID, atMS: rec.atMS, itemKey: slot.key}
		ov, ok := rawOrder[okKey]
		if !ok || ov.EnqueueSeq != rec.enqSeq {
			t.Fatalf("missing/mismatched 0x79 for %+v: ok=%v ov=%+v wantSeq=%d", slot, ok, ov, rec.enqSeq)
		}
		wantElig[eligKey{atMS: rec.atMS, queueID: slot.qID}]++
	}

	gotElig := make(map[eligKey]uint32)
	low, up = familyBounds(FamilyEligibility)
	if err := h.store.scanRange(low, up, func(k, v []byte) error {
		atMS, qID, err := DecodeEligibilityKey(k)
		if err != nil {
			return err
		}
		cnt, _, _, err := DecodeEligibilityVal(v)
		if err != nil {
			return err
		}
		gotElig[eligKey{atMS: atMS, queueID: qID}] = cnt
		return nil
	}); err != nil {
		t.Fatalf("scan 0x7A: %v", err)
	}
	if len(gotElig) != len(wantElig) {
		t.Fatalf("0x7A bucket count=%d, want %d (got=%v want=%v)", len(gotElig), len(wantElig), gotElig, wantElig)
	}
	for el, wantCnt := range wantElig {
		if gotElig[el] != wantCnt {
			t.Fatalf("0x7A[%+v] count=%d, want %d", el, gotElig[el], wantCnt)
		}
	}
}

// Regression test for Reviewer 2 P0: HasInFlightCut / InFlightCut inspection and
// defensive BeginCheckpointCut merge when an uncommitted inFlightCut still exists.
func TestSingleCutInFlightInspectionAndBeginMergeGuard(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1, k2 := makeTestItemKey(1), makeTestItemKey(2)
	for _, e := range []SpillEntry{
		{QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 128)},
		{QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 2, WALSeq: 2, Payload: makePayload(2, 128)},
	} {
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold: %v", err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	h.store.EnableSingleCut(2)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 2, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(2): %v", err)
	}

	if h.store.HasInFlightCut() {
		t.Fatalf("expected HasInFlightCut()==false initially")
	}
	if _, ok := h.store.InFlightCut(); ok {
		t.Fatalf("expected InFlightCut() ok==false initially")
	}

	// Delete k1 and freeze into inFlightCut at cutSeq=3.
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 3); err != nil {
		t.Fatalf("DeleteItem(k1): %v", err)
	}
	cut3 := mustBeginCut(t, h.store, 3)
	if !h.store.HasInFlightCut() {
		t.Fatalf("expected HasInFlightCut()==true after BeginCheckpointCut")
	}
	snap, ok := h.store.InFlightCut()
	if !ok || snap.CutSeq != cut3.CutSeq || snap.CutGen != cut3.CutGen || len(snap.Deletes) != 1 {
		t.Fatalf("InFlightCut() mismatch: ok=%v snap=%+v want=%+v", ok, snap, cut3)
	}

	// Simulate Phase 2c failure leaving cut3 uncommitted, followed by deleting k2
	// and calling BeginCheckpointCut(4) directly without draining cut3 first!
	// Production state guard (SC-P0-1) MUST reject with ErrCheckpointCutInFlight
	// and keep BOTH inFlightCut (k1) and activeCut (k2) intact.
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k2, 2, 4); err != nil {
		t.Fatalf("DeleteItem(k2): %v", err)
	}
	if _, err := h.store.BeginCheckpointCut(4); !errors.Is(err, ErrCheckpointCutInFlight) {
		t.Fatalf("BeginCheckpointCut(4) with active inFlightCut: got err=%v, want ErrCheckpointCutInFlight", err)
	}
	// Verify inFlightCut is still cut3 (unchanged) and activeCut still holds k2.
	snapAfter, ok := h.store.InFlightCut()
	if !ok || snapAfter.CutSeq != cut3.CutSeq || snapAfter.CutGen != cut3.CutGen || len(snapAfter.Deletes) != 1 {
		t.Fatalf("inFlightCut mutated after rejected BeginCheckpointCut: ok=%v snap=%+v want=%+v", ok, snapAfter, cut3)
	}
	if h.store.PendingCutSize() != 1 {
		t.Fatalf("expected activeCut to retain k2 (PendingCutSize=1), got %d", h.store.PendingCutSize())
	}

	// Drain cut3 cleanly, then BeginCheckpointCut(4) succeeds and captures k2!
	if err := h.store.CommitCheckpointCut(ctx, cut3); err != nil {
		t.Fatalf("CommitCheckpointCut(3): %v", err)
	}
	if h.store.HasInFlightCut() {
		t.Fatalf("expected HasInFlightCut()==false after CommitCheckpointCut(3)")
	}
	cut4 := mustBeginCut(t, h.store, 4)
	if cut4.CutSeq != 4 || cut4.CutGen <= cut3.CutGen || len(cut4.Deletes) != 1 {
		t.Fatalf("expected monotonic cut4=(seq=4, gen>%d, deletes=1), got %+v", cut3.CutGen, cut4)
	}
	if err := h.store.CommitCheckpointCut(ctx, cut4); err != nil {
		t.Fatalf("CommitCheckpointCut(4): %v", err)
	}
	if h.store.HasInFlightCut() {
		t.Fatalf("expected HasInFlightCut()==false after CommitCheckpointCut(4)")
	}
	if _, ok := mustRawExactExists(t, h.store.index, q1, k1, 1); ok {
		t.Fatalf("k1 from prior inFlightCut was lost and survived in Pebble")
	}
	if _, ok := mustRawExactExists(t, h.store.index, q1, k2, 2); ok {
		t.Fatalf("k2 survived in Pebble after cut4")
	}
}

// Regression test for seed_27_dropall orphan 0x7B: when an order rewrite overwrites
// a CancelGroup-covered 0x79 row at the exact same (qid, atMS, itemKey),
// CommitCheckpointCut must delete the superseded 0x7B row in the same batch so
// draining the new generation leaves ZERO 0x79/0x7A/0x7B keys in Pebble.
func TestSingleCutOrderRewriteDeletesSupersededExactRow(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const (
		q1 uint64 = 1
	)
	g1 := makeTestGroupID(0xDEAD)
	k1 := makeTestItemKey(1)

	// Enqueue gen1(seq=1) in group g1 and commit cut 1.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, GroupID: g1, Payload: makePayload(1, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=1): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(seq=1): %v", err)
	}
	h.store.EnableSingleCut(1)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 1, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(1): %v", err)
	}

	// CancelGroup(g1, 2) + re-enqueue SAME (q1, 1000, k1) at gen2(seq=3).
	if err := h.store.CancelGroup(ctx, q1, g1, 2); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 3, WALSeq: 3, GroupID: g1, Payload: makePayload(3, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=3): %v", err)
	}
	cut3 := mustBeginCut(t, h.store, 3)
	if err := h.store.CommitCheckpointCut(ctx, cut3); err != nil {
		t.Fatalf("CommitCheckpointCut(3): %v", err)
	}

	// Superseded 0x7B(seq=1) must already be deleted alongside 0x79(seq=3) <-> 0x7B(seq=3)!
	if _, ok := mustRawExactExists(t, h.store.index, q1, k1, 1); ok {
		t.Fatalf("superseded 0x7B(seq=1) was orphaned by CommitCheckpointCut(3)")
	}
	if _, ok := mustRawExactExists(t, h.store.index, q1, k1, 3); !ok {
		t.Fatalf("expected 0x7B(seq=3) in Pebble")
	}

	// Delete gen2(seq=3) and commit cut 4 -> ZERO 0x79, 0x7A, 0x7B keys remain!
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 3, 4); err != nil {
		t.Fatalf("DeleteItem(seq=3): %v", err)
	}
	cut4 := mustBeginCut(t, h.store, 4)
	if err := h.store.CommitCheckpointCut(ctx, cut4); err != nil {
		t.Fatalf("CommitCheckpointCut(4): %v", err)
	}

	for _, fam := range []byte{FamilyOrder, FamilyEligibility, FamilyExactItem} {
		count := 0
		low, up := familyBounds(fam)
		if err := h.store.scanRange(low, up, func(_, _ []byte) error {
			count++
			return nil
		}); err != nil {
			t.Fatalf("scan family 0x%x: %v", fam, err)
		}
		if count != 0 {
			t.Fatalf("post-drain family 0x%x has %d orphaned keys, want 0", fam, count)
		}
	}
}

// TestSingleCutTryDeleteIndexedBatchAbortFallback verifies P0-2: if a
// concurrent AbortCheckpointCut lowers effectiveDurableCut while TryDeleteIndexedBatch
// is off metaMu (during ApplyMetaBatch or tryDeleteIndexedBatchDirect), items
// initially classified as deferred whose EnqueueSeq is now > effCut fall back
// to direct DeleteItemWithWALSeq instead of being silently dropped.
func TestSingleCutTryDeleteIndexedBatchAbortFallback(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
		cfg.SingleCut = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1 := makeTestItemKey(1)
	k2 := makeTestItemKey(2)
	k3 := makeTestItemKey(3)
	k4 := makeTestItemKey(4)
	k5 := makeTestItemKey(5)

	items := []SpillEntry{
		{QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 5, WALSeq: 5, Payload: makePayload(5, 128)},
		{QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 15, WALSeq: 15, Payload: makePayload(15, 128)},
		{QueueID: q1, AtMS: 1000, ItemKey: k3, EnqueueSeq: 16, WALSeq: 16, Payload: makePayload(16, 128)},
		{QueueID: q1, AtMS: 1000, ItemKey: k4, EnqueueSeq: 25, WALSeq: 25, Payload: makePayload(25, 128)},
		{QueueID: q1, AtMS: 1000, ItemKey: k5, EnqueueSeq: 26, WALSeq: 26, Payload: makePayload(26, 128)},
	}
	for _, e := range items {
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold(seq=%d): %v", e.EnqueueSeq, err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	h.store.EnableSingleCut(10)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 10, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(10): %v", err)
	}

	// Case 1: All-deferred path (seq=5 and seq=15 both <= effCut=20),
	// AbortCheckpointCut runs during tombstones lowering effCut back to 10.
	_ = mustBeginCut(t, h.store, 20)
	ok, err := h.store.TryDeleteIndexedBatch(ctx, []ColdItem{
		{QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 5},
		{QueueID: q1, AtMS: 1000, ItemKey: k2, EnqueueSeq: 15},
	}, 21, func(w IndexWriter) error {
		done := make(chan struct{})
		go func() {
			h.store.AbortCheckpointCut()
			close(done)
		}()
		<-done
		return nil
	})
	if err != nil || !ok {
		t.Fatalf("TryDeleteIndexedBatch(all-deferred): ok=%v err=%v", ok, err)
	}
	// seq=15 became > effCut(10) and must have fallen back to direct Pebble delete.
	if _, exists := mustRawExactExists(t, h.store.index, q1, k2, 15); exists {
		t.Fatalf("seq=15 still in Pebble after AbortCheckpointCut fallback")
	}
	if _, found, err := h.store.LookupExactItem(ctx, q1, k2, 15); err != nil || found {
		t.Fatalf("LookupExactItem(seq=15): found=%v err=%v, want false", found, err)
	}
	// seq=5 remains <= effCut(10): still in Pebble, masked via activeCut.deletes.
	if _, exists := mustRawExactExists(t, h.store.index, q1, k1, 5); !exists {
		t.Fatalf("pre-cut seq=5 unexpectedly removed from Pebble before CommitCheckpointCut")
	}
	if _, found, err := h.store.LookupExactItem(ctx, q1, k1, 5); err != nil || found {
		t.Fatalf("LookupExactItem(seq=5): found=%v err=%v, want false", found, err)
	}

	// Case 2: Mixed deferred + direct path ({seq=16} deferred <= 20, {seq=25,26} direct > 20),
	// AbortCheckpointCut runs during tombstones lowering effCut back to 10.
	_ = mustBeginCut(t, h.store, 20)
	ok, err = h.store.TryDeleteIndexedBatch(ctx, []ColdItem{
		{QueueID: q1, AtMS: 1000, ItemKey: k3, EnqueueSeq: 16},
		{QueueID: q1, AtMS: 1000, ItemKey: k4, EnqueueSeq: 25},
		{QueueID: q1, AtMS: 1000, ItemKey: k5, EnqueueSeq: 26},
	}, 27, func(w IndexWriter) error {
		done := make(chan struct{})
		go func() {
			h.store.AbortCheckpointCut()
			close(done)
		}()
		<-done
		return nil
	})
	if err != nil || !ok {
		t.Fatalf("TryDeleteIndexedBatch(mixed): ok=%v err=%v", ok, err)
	}
	for _, tc := range []struct {
		key queue.ItemKey
		seq uint64
	}{
		{k3, 16},
		{k4, 25},
		{k5, 26},
	} {
		if _, exists := mustRawExactExists(t, h.store.index, q1, tc.key, tc.seq); exists {
			t.Fatalf("seq=%d still in Pebble after mixed AbortCheckpointCut fallback", tc.seq)
		}
		if _, found, err := h.store.LookupExactItem(ctx, q1, tc.key, tc.seq); err != nil || found {
			t.Fatalf("LookupExactItem(seq=%d): found=%v err=%v, want false", tc.seq, found, err)
		}
	}
}

// TestSingleCutCommitCutBlocksConcurrentFlushPendingSST verifies P0-3:
// CommitCheckpointCut holds cutCommitActive so a concurrent FlushPendingSST
// cannot start mid-commit and race against cut pruning / Pebble apply.
func TestSingleCutCommitCutBlocksConcurrentFlushPendingSST(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
		cfg.SingleCut = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1 := makeTestItemKey(1)
	k2 := makeTestItemKey(2)

	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=1): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(1): %v", err)
	}
	h.store.EnableSingleCut(1)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 1, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(1): %v", err)
	}

	// Stage k2(seq=2) in pendingExact and defer delete of k1(seq=1).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 2000, ItemKey: k2, EnqueueSeq: 2, WALSeq: 2, Payload: makePayload(2, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=2): %v", err)
	}
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 3); err != nil {
		t.Fatalf("DeleteItem(seq=1): %v", err)
	}
	cut3 := mustBeginCut(t, h.store, 3)

	enteredCut := make(chan struct{})
	releaseCut := make(chan struct{})
	h.store.metaMu.Lock()
	h.store.beforeCommitCutApplyHook = func() {
		close(enteredCut)
		<-releaseCut
	}
	h.store.metaMu.Unlock()

	commitErr := make(chan error, 1)
	go func() {
		commitErr <- h.store.CommitCheckpointCut(ctx, cut3)
	}()
	<-enteredCut

	flushDone := make(chan error, 1)
	go func() {
		_, err := h.store.FlushPendingSST(ctx)
		flushDone <- err
	}()

	select {
	case err := <-flushDone:
		close(releaseCut)
		t.Fatalf("FlushPendingSST completed while CommitCheckpointCut held cutCommitActive (err=%v)", err)
	case <-time.After(40 * time.Millisecond):
	}

	close(releaseCut)
	if err := <-commitErr; err != nil {
		t.Fatalf("CommitCheckpointCut(3): %v", err)
	}
	if err := <-flushDone; err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	if _, exists := mustRawExactExists(t, h.store.index, q1, k1, 1); exists {
		t.Fatalf("k1(seq=1) still in Pebble after CommitCheckpointCut(3)")
	}
	if _, exists := mustRawExactExists(t, h.store.index, q1, k2, 2); !exists {
		t.Fatalf("k2(seq=2) missing from Pebble after FlushPendingSST")
	}
}

// TestSingleCutExactEnqueueSeqOwnershipOnAbortedRewrite verifies P1-1:
// deleting a colliding generation (seq=30) from inFlightCut.rewrites followed
// by AbortCheckpointCut leaves DeferredDelete(seq=30) in activeCut.deletes while
// Pebble still holds older generation seq=10 at the same orderKey. Neither
// ScanDueEligibility nor CommitCheckpointCut may subtract or delete gen 10's
// 0x79 row (which would orphan 0x7B(10)).
func TestSingleCutExactEnqueueSeqOwnershipOnAbortedRewrite(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.DisableAutoSSTFlush = true
		cfg.SingleCut = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1 := makeTestItemKey(1)

	// Gen 10 committed in Pebble at (q1, 1000, k1).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 10, WALSeq: 10, Payload: makePayload(10, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=10): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(seq=10): %v", err)
	}
	h.store.EnableSingleCut(10)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 10, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(10): %v", err)
	}

	// Colliding gen 30 at same (q1, 1000, k1) lands in activeCut.rewrites.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 30, WALSeq: 30, Payload: makePayload(30, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=30): %v", err)
	}
	// Capture gen 30 into inFlightCut, then delete gen 30 into activeCut.deletes,
	// then AbortCheckpointCut() so activeCut.deletes holds DeferredDelete(30)
	// with no gen 30 rewrite anywhere and Pebble still owning gen 10.
	_ = mustBeginCut(t, h.store, 30)
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 30, 31); err != nil {
		t.Fatalf("DeleteItem(seq=30): %v", err)
	}
	h.store.AbortCheckpointCut()

	// ScanDueEligibility must NOT subtract gen 10 using DeferredDelete(seq=30).
	elig, err := h.store.ScanDueEligibility(ctx, 2000, 10)
	if err != nil {
		t.Fatalf("ScanDueEligibility: %v", err)
	}
	if len(elig) != 1 || elig[0].QueueID != q1 || elig[0].AtMS != 1000 || elig[0].Count != 1 {
		t.Fatalf("ScanDueEligibility = %+v, want [{AtMS:1000 QueueID:1 Count:1}]", elig)
	}

	// CommitCheckpointCut must NOT delete gen 10's 0x79 row (exact EnqueueSeq ownership).
	cut31 := mustBeginCut(t, h.store, 31)
	if err := h.store.CommitCheckpointCut(ctx, cut31); err != nil {
		t.Fatalf("CommitCheckpointCut(31): %v", err)
	}
	ov, okO := mustRawOrderExists(t, h.store.index, q1, 1000, k1)
	if !okO || ov.EnqueueSeq != 10 {
		t.Fatalf("raw 0x79 after CommitCheckpointCut(31): ok=%v ov=%+v, want EnqueueSeq=10", okO, ov)
	}
	if _, okX := mustRawExactExists(t, h.store.index, q1, k1, 10); !okX {
		t.Fatalf("raw 0x7B(10) missing after CommitCheckpointCut(31)")
	}
	it, found, err := h.store.LookupExactItem(ctx, q1, k1, 10)
	if err != nil || !found || it.EnqueueSeq != 10 {
		t.Fatalf("LookupExactItem(10): found=%v it=%+v err=%v", found, it, err)
	}
}

// TestSingleCutSC_P0_2_OpenWithoutSingleCutFlagPreservesSealedRewrite verifies
// SC-P0-2: even when a caller reopens coldstore.Open without setting
// Config.SingleCut=true (relying on Partition.RestoreFromCheckpoint to call
// EnableSingleCut later), a first-checkpoint (AppliedCutSeq==0) double crash
// between PurgeAboveSeq and CommitCheckpointCut MUST NOT unlink a sealed
// rewrite segment whose only reference sits in checkpoint.bin pendingCut.
// Post-drain RunMaintenanceGC must still recycle truly dead sealed segments.
func TestSingleCutSC_P0_2_OpenWithoutSingleCutFlagPreservesSealedRewrite(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const (
		q1 uint64 = 1
	)
	g1 := makeTestGroupID(0xCAFE)
	k1 := makeTestItemKey(1)
	gen2Payload := makePayload(2, 512)

	// Gen 1 flushed & sealed before any checkpoint (AppliedCutSeq == 0).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, GroupID: g1, Payload: makePayload(1, 512),
	}); err != nil {
		t.Fatalf("PutDirectCold(1): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(1): %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal(1): %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex(1): %v", err)
	}

	// CancelGroup + colliding same-ID same-AtMS gen2 -> activeCut.rewrites on open segRW.
	if err := h.store.CancelGroup(ctx, q1, g1, 2); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	rwItem, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 3, WALSeq: 3, GroupID: g1, Payload: gen2Payload,
	})
	if err != nil {
		t.Fatalf("PutDirectCold(3): %v", err)
	}
	cut3 := mustBeginCut(t, h.store, 3)

	// A post-cut item (seq=4 > cutSeq=3) shares the same open segment segRW,
	// then segRW is sealed and flushed to Pebble. On reopen #1, PurgeAboveSeq(3)
	// purges seq=4 and persists segRW's manifest with LiveCount=0 to Pebble!
	kPost := makeTestItemKey(2)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 2000, ItemKey: kPost, EnqueueSeq: 4, WALSeq: 4, Payload: makePayload(4, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(4): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(4): %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal(rw+post): %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex(rw+post): %v", err)
	}
	segRW := rwItem.Ref.SegmentID

	// Crash #1 before CommitCheckpointCut, then reopen #1 WITHOUT Config.SingleCut
	// and run PurgeAboveSeq(3) (simulating RestoreFromCheckpoint up to PurgeAboveSeq),
	// then Crash #2 before CommitCheckpointCut!
	reopenNoFlag := func(label string) {
		t.Helper()
		_ = h.store.Close()
		_ = h.clog.Close()
		var oerr error
		h.clog, oerr = coldlog.Open(coldlog.Config{
			FS:                 h.fs,
			Clock:              h.clk,
			IOPool:             h.ioPool,
			ReadPool:           h.readPool,
			PartitionID:        1,
			Epoch:              1,
			SegmentTargetBytes: 64 << 10,
			FlushThreshold:     4 << 10,
		})
		if oerr != nil {
			t.Fatalf("%s coldlog.Open: %v", label, oerr)
		}
		h.store, oerr = Open(Config{
			ColdLog:             h.clog,
			Mem:                 h.memPart,
			Clock:               h.clk,
			DisableAutoSSTFlush: true,
			SingleCut:           false, // intentionally false!
		})
		if oerr != nil {
			t.Fatalf("%s coldstore.Open: %v", label, oerr)
		}
	}

	reopenNoFlag("reopen1-before-purge")
	if _, exists := h.clog.SegmentInfo(segRW); !exists {
		t.Fatalf("SC-P0-2: reopen #1 unlinked sealed rewrite segment %d at AppliedCutSeq=0", segRW)
	}
	h.store.EnableSingleCut(3)
	if err := h.store.PurgeAboveSeq(ctx, 3); err != nil {
		t.Fatalf("PurgeAboveSeq(3): %v", err)
	}

	// Crash #2 strictly between PurgeAboveSeq and CommitCheckpointCut!
	reopenNoFlag("reopen2-after-purge")
	if _, exists := h.clog.SegmentInfo(segRW); !exists {
		t.Fatalf("SC-P0-2: reopen #2 after PurgeAboveSeq unlinked sealed rewrite segment %d", segRW)
	}
	h.store.EnableSingleCut(3)
	if err := h.store.PurgeAboveSeq(ctx, 3); err != nil {
		t.Fatalf("PurgeAboveSeq(3) #2: %v", err)
	}
	if err := h.store.CommitCheckpointCut(ctx, cut3); err != nil {
		t.Fatalf("CommitCheckpointCut(3): %v", err)
	}

	gotItem, found, err := h.store.LookupExactItem(ctx, q1, k1, 3)
	if err != nil || !found {
		t.Fatalf("LookupExactItem(3): found=%v err=%v", found, err)
	}
	lease, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{gotItem.Ref})
	if err != nil {
		t.Fatalf("ReadPayloadBatch(3) failed (segment unlinked?): %v", err)
	}
	gotBody := bytes.Clone(lease.Payload(0))
	lease.Release()
	if !bytes.Equal(gotBody, gen2Payload) {
		t.Fatalf("gen2 payload mismatch after double crash")
	}

	// Drain and verify RunMaintenanceGC returns sealed segments to 0 (Rule 2).
	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 3, 4); err != nil {
		t.Fatalf("DeleteItem(3): %v", err)
	}
	cut4 := mustBeginCut(t, h.store, 4)
	if err := h.store.CommitCheckpointCut(ctx, cut4); err != nil {
		t.Fatalf("CommitCheckpointCut(4): %v", err)
	}
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateLiveRatio: 0.99, MaxRelocateSegments: 8}); err != nil {
		t.Fatalf("RunMaintenanceGC post-drain: %v", err)
	}
	if ds := h.store.DiskStats(); ds.SealedSegments != 0 || ds.TotalSegmentBytes != 0 {
		t.Fatalf("expected 0 sealed segments/bytes post-drain, got %+v", ds)
	}
}

type failNextFlushIndexBackend struct {
	IndexBackend
	failNextFlush bool
	flushErr      error
}

func (f *failNextFlushIndexBackend) Flush(ctx context.Context) error {
	if f.failNextFlush {
		f.failNextFlush = false
		return f.flushErr
	}
	return f.IndexBackend.Flush(ctx)
}

// TestSingleCutSC_P1_1_CommitTrailingFlushFailureWrapsSentinel verifies SC-P1-1
// at the coldstore layer: when CommitCheckpointCut applies the cut batch to
// Pebble memtable and only the trailing FlushIndex fails, it wraps the error
// with ErrCutAppliedFlushFailed, drops inFlightCut, keeps WALReclaimFloor > 0,
// and an idempotent retry flushes cleanly and clears WALReclaimFloor to 0.
func TestSingleCutSC_P1_1_CommitTrailingFlushFailureWrapsSentinel(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	flushErr := errors.New("injected trailing FlushIndex failure")
	wrapIdx := &failNextFlushIndexBackend{IndexBackend: h.store.index, flushErr: flushErr}
	h.store.index = wrapIdx

	const q1 uint64 = 1
	k1 := makeTestItemKey(1)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	h.store.EnableSingleCut(1)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 1, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(1): %v", err)
	}

	if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 2); err != nil {
		t.Fatalf("DeleteItem: %v", err)
	}
	cut2 := mustBeginCut(t, h.store, 2)

	wrapIdx.failNextFlush = true
	err := h.store.CommitCheckpointCut(ctx, cut2)
	if !errors.Is(err, ErrCutAppliedFlushFailed) || !errors.Is(err, flushErr) {
		t.Fatalf("CommitCheckpointCut trailing flush error = %v, want wrapped ErrCutAppliedFlushFailed + flushErr", err)
	}
	if h.store.AppliedCutSeq() != 2 {
		t.Fatalf("expected AppliedCutSeq=2 after memtable apply, got %d", h.store.AppliedCutSeq())
	}
	if h.store.HasInFlightCut() {
		t.Fatalf("expected HasInFlightCut()==false once applyIndex committed")
	}
	if floor := h.store.WALReclaimFloor(); floor == 0 {
		t.Fatalf("expected WALReclaimFloor > 0 while trailing FlushIndex is pending")
	}

	// Idempotent retry completes FlushIndex and releases WALReclaimFloor to 0.
	if err := h.store.CommitCheckpointCut(ctx, cut2); err != nil {
		t.Fatalf("retry CommitCheckpointCut(2): %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("expected WALReclaimFloor == 0 after retry FlushIndex, got %d", floor)
	}
}

// TestSingleCutOrderCollisionActiveCutHigherSeqRewrite verifies Finding 4:
// activeCut.rewriteByQueue detects an order-key collision symmetrically with
// inFlightCut.rewriteByQueue even when the activeCut rewrite has a higher
// EnqueueSeq (seq=30) than the candidate being checked (seq=20) at the exact
// same (queueID, atMS, itemKey).
func TestSingleCutOrderCollisionActiveCutHigherSeqRewrite(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const (
		q1   uint64 = 1
		atMS int64  = 1000
	)
	k1 := makeTestItemKey(1)

	// Commit baseline item at seq=10 so Single-Cut durableCutSeq=10.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: atMS, ItemKey: k1, EnqueueSeq: 10, WALSeq: 10, Payload: makePayload(10, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(10): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(10): %v", err)
	}
	h.store.EnableSingleCut(10)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 10, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(10): %v", err)
	}

	// Put a colliding rewrite at seq=30 into activeCut.rewrites (colliding with
	// pre-cut base item at (q1, atMS, k1)).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: atMS, ItemKey: k1, EnqueueSeq: 30, WALSeq: 30, Payload: makePayload(30, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(30): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(30): %v", err)
	}

	// Verify activeCut holds seq=30 in rewriteByQueue and reports an order
	// collision for seq=20 at the same (q1, atMS, k1).
	h.store.metaMu.Lock()
	activeHit := h.store.hasOrderCollisionWithOverlayMetaLocked(q1, atMS, k1, 20)
	_, hasRewrite30 := h.store.activeCut.rewrites[exactKey{queueID: q1, itemKey: k1, enqueueSeq: 30}]
	h.store.metaMu.Unlock()
	if !hasRewrite30 {
		t.Fatalf("expected seq=30 to be routed into activeCut.rewrites")
	}
	if !activeHit {
		t.Fatalf("expected activeCut.rewriteByQueue(seq=30) to report order collision for seq=20")
	}

	// Verify symmetry with inFlightCut after BeginCheckpointCut(30).
	cut30 := mustBeginCut(t, h.store, 30)
	h.store.metaMu.Lock()
	inFlightHit := h.store.hasOrderCollisionWithOverlayMetaLocked(q1, atMS, k1, 20)
	h.store.metaMu.Unlock()
	if !inFlightHit {
		t.Fatalf("expected inFlightCut.rewriteByQueue(seq=30) to report order collision for seq=20")
	}
	if err := h.store.CommitCheckpointCut(ctx, cut30); err != nil {
		t.Fatalf("CommitCheckpointCut(30): %v", err)
	}
}
