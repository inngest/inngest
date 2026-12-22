package coldstore

import (
	"context"
	"math"
	"testing"
	"time"
)

func scanRawColdFamilies(t *testing.T, s *Store) (orders map[orderKey]OrderValue, eligs map[eligKey]uint32, exacts map[exactKey]ExactItemValue) {
	t.Helper()
	orders = make(map[orderKey]OrderValue)
	eligs = make(map[eligKey]uint32)
	exacts = make(map[exactKey]ExactItemValue)

	low, up := familyBounds(FamilyOrder)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		qID, atMS, ik, err := DecodeOrderKey(k)
		if err != nil {
			return err
		}
		ov, err := DecodeOrderVal(v)
		if err != nil {
			return err
		}
		orders[orderKey{queueID: qID, atMS: atMS, itemKey: ik}] = ov
		return nil
	}); err != nil {
		t.Fatalf("scan FamilyOrder: %v", err)
	}

	low, up = familyBounds(FamilyEligibility)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		atMS, qID, err := DecodeEligibilityKey(k)
		if err != nil {
			return err
		}
		cnt, _, _, err := DecodeEligibilityVal(v)
		if err != nil {
			return err
		}
		eligs[eligKey{atMS: atMS, queueID: qID}] = cnt
		return nil
	}); err != nil {
		t.Fatalf("scan FamilyEligibility: %v", err)
	}

	low, up = familyBounds(FamilyExactItem)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		ik, seq, err := DecodeExactItemKey(k)
		if err != nil {
			return err
		}
		ev, err := DecodeExactItemVal(v)
		if err != nil {
			return err
		}
		exacts[exactKey{queueID: ev.QueueID, itemKey: ik, enqueueSeq: seq}] = ev
		return nil
	}); err != nil {
		t.Fatalf("scan FamilyExactItem: %v", err)
	}

	return orders, eligs, exacts
}

func TestDeleteItemWithWALSeqStaleAtMS_ZeroOrphans(t *testing.T) {
	ctx := context.Background()

	t.Run("pebble_stale_atMS_deletes_stored_order_and_elig", func(t *testing.T) {
		h := newAccountingHarness(t)
		k1 := makeTestItemKey(1)
		k2 := makeTestItemKey(2)
		k3 := makeTestItemKey(3)

		for _, e := range []SpillEntry{
			{QueueID: 1, AtMS: 5000, ItemKey: k1, EnqueueSeq: 10, WALSeq: 10, GroupID: makeTestGroupID(7), Payload: makePayload(10, 128)},
			{QueueID: 1, AtMS: 5000, ItemKey: k2, EnqueueSeq: 11, WALSeq: 11, GroupID: makeTestGroupID(7), Payload: makePayload(11, 128)},
			{QueueID: 1, AtMS: 6000, ItemKey: k3, EnqueueSeq: 12, WALSeq: 12, GroupID: makeTestGroupID(7), Payload: makePayload(12, 128)},
		} {
			_, err := h.store.PutDirectCold(ctx, e)
			h.must(err)
		}
		h.flush()

		// Delete k1 and k3 with stale caller atMS != stored AtMS.
		h.must(h.store.DeleteItemWithWALSeq(ctx, 1, 9999, k1, 10, 20))
		h.must(h.store.DeleteItemWithWALSeq(ctx, 1, 8888, k3, 12, 21))

		orders, eligs, exacts := scanRawColdFamilies(t, h.store)
		if len(exacts) != 1 {
			t.Fatalf("expected 1 exact row remaining, got %d: %+v", len(exacts), exacts)
		}
		if _, ok := exacts[exactKey{queueID: 1, itemKey: k2, enqueueSeq: 11}]; !ok {
			t.Fatalf("expected k2 exact row to survive, got %+v", exacts)
		}
		if len(orders) != 1 {
			t.Fatalf("expected 1 order row remaining (zero orphans), got %d: %+v", len(orders), orders)
		}
		if _, ok := orders[orderKey{queueID: 1, atMS: 5000, itemKey: k2}]; !ok {
			t.Fatalf("expected only k2 order row, got %+v", orders)
		}
		if len(eligs) != 1 || eligs[eligKey{atMS: 5000, queueID: 1}] != 1 {
			t.Fatalf("expected only elig(5000, 1)=1, got %+v", eligs)
		}
		h.requireExact("after stale atMS pebble deletes")
	})

	t.Run("pebble_preserves_newer_order_at_caller_atMS", func(t *testing.T) {
		h := newAccountingHarness(t)
		k1 := makeTestItemKey(1)

		// Older generation seq=10 at atMS=5000; newer generation seq=20 at atMS=9999.
		_, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 5000, ItemKey: k1, EnqueueSeq: 10, WALSeq: 10, Payload: makePayload(10, 128),
		})
		h.must(err)
		_, err = h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 9999, ItemKey: k1, EnqueueSeq: 20, WALSeq: 20, Payload: makePayload(20, 128),
		})
		h.must(err)
		h.flush()

		// Delete seq=10 passing stale caller atMS=9999 (which belongs to newer seq=20).
		// Must delete 0x7B(10) + 0x79(5000) + 0x7A(5000), while preserving 0x7B(20) + 0x79(9999) + 0x7A(9999).
		h.must(h.store.DeleteItemWithWALSeq(ctx, 1, 9999, k1, 10, 30))

		orders, eligs, exacts := scanRawColdFamilies(t, h.store)
		if len(exacts) != 1 {
			t.Fatalf("expected only seq=20 exact row, got %+v", exacts)
		}
		if _, ok := exacts[exactKey{queueID: 1, itemKey: k1, enqueueSeq: 20}]; !ok {
			t.Fatalf("missing seq=20 exact row: %+v", exacts)
		}
		if len(orders) != 1 {
			t.Fatalf("expected only atMS=9999 order row, got %+v", orders)
		}
		if ov, ok := orders[orderKey{queueID: 1, atMS: 9999, itemKey: k1}]; !ok || ov.EnqueueSeq != 20 {
			t.Fatalf("unexpected order rows: %+v", orders)
		}
		if len(eligs) != 1 || eligs[eligKey{atMS: 9999, queueID: 1}] != 1 {
			t.Fatalf("unexpected elig rows: %+v", eligs)
		}
		h.requireExact("after stale atMS preserving newer caller order")
	})

	t.Run("pendingExact_stale_atMS", func(t *testing.T) {
		h := newAccountingHarness(t)
		k1 := makeTestItemKey(1)

		_, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 5000, ItemKey: k1, EnqueueSeq: 10, WALSeq: 10, Payload: makePayload(10, 128),
		})
		h.must(err)
		h.must(h.store.FlushSpillBuffers(ctx))

		h.store.metaMu.Lock()
		inPending := len(h.store.pendingExact)
		h.store.metaMu.Unlock()
		if inPending != 1 {
			t.Fatalf("expected item in pendingExact, got len=%d", inPending)
		}

		// Delete with stale atMS=9999 != stored atMS=5000.
		h.must(h.store.DeleteItemWithWALSeq(ctx, 1, 9999, k1, 10, 20))

		h.store.metaMu.Lock()
		remExact := len(h.store.pendingExact)
		remByQ := len(h.store.pendingByQueue[1])
		h.store.metaMu.Unlock()
		if remExact != 0 || remByQ != 0 {
			t.Fatalf("stale atMS left pending state: pendingExact=%d pendingByQueue[1]=%d", remExact, remByQ)
		}

		if got, err := h.store.ScanDueOrder(ctx, 1, math.MaxInt64, 10); err != nil || len(got) != 0 {
			t.Fatalf("ScanDueOrder after pending stale delete = (%+v, %v), want empty", got, err)
		}
		h.flush()
		orders, eligs, exacts := scanRawColdFamilies(t, h.store)
		if len(orders) != 0 || len(eligs) != 0 || len(exacts) != 0 {
			t.Fatalf("expected zero raw rows after flush, got orders=%d eligs=%d exacts=%d", len(orders), len(eligs), len(exacts))
		}
		h.requireExact("after pendingExact stale atMS delete")
	})

	t.Run("buffered_stale_atMS", func(t *testing.T) {
		h := newAccountingHarness(t)
		k1 := makeTestItemKey(1)

		h.must(h.store.Spill(ctx, SpillEntry{
			QueueID: 1, AtMS: 5000, ItemKey: k1, EnqueueSeq: 10, WALSeq: 10, Payload: makePayload(10, 128),
		}))

		h.store.metaMu.Lock()
		inBuf := len(h.store.bufferedItems)
		h.store.metaMu.Unlock()
		if inBuf != 1 {
			t.Fatalf("expected item in bufferedItems, got len=%d", inBuf)
		}

		h.must(h.store.DeleteItemWithWALSeq(ctx, 1, 9999, k1, 10, 20))
		h.flush()

		orders, eligs, exacts := scanRawColdFamilies(t, h.store)
		if len(orders) != 0 || len(eligs) != 0 || len(exacts) != 0 {
			t.Fatalf("expected zero raw rows after flush, got orders=%d eligs=%d exacts=%d", len(orders), len(eligs), len(exacts))
		}
		h.requireExact("after buffered stale atMS delete")
	})

	t.Run("flushingExact_mid_build_stale_atMS", func(t *testing.T) {
		h := newAccountingHarness(t)
		k1 := makeTestItemKey(1)

		_, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 5000, ItemKey: k1, EnqueueSeq: 10, WALSeq: 10, Payload: makePayload(10, 128),
		})
		h.must(err)
		h.must(h.store.FlushSpillBuffers(ctx))

		h.hook.before = func() {
			h.must(h.store.DeleteItemWithWALSeq(ctx, 1, 9999, k1, 10, 20))
		}
		h.flush()
		h.hook.before = nil

		orders, eligs, exacts := scanRawColdFamilies(t, h.store)
		if len(orders) != 0 || len(eligs) != 0 || len(exacts) != 0 {
			t.Fatalf("expected zero raw rows after mid-build stale delete, got orders=%d eligs=%d exacts=%d", len(orders), len(eligs), len(exacts))
		}
		h.requireExact("after flushingExact mid-build stale atMS delete")
	})
}

func TestLookupExactItemUnfiltered_IgnoresCancelWatermarks(t *testing.T) {
	ctx := context.Background()
	h := newAccountingHarness(t)

	kBulk := makeTestItemKey(1)
	kGroup := makeTestItemKey(2)
	kLive := makeTestItemKey(3)
	kBuf := makeTestItemKey(4)
	kPend := makeTestItemKey(5)

	groupID := makeTestGroupID(4242)
	groupTS := GroupTimestampMS(groupID)

	_, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 1, AtMS: 5000, ItemKey: kBulk, EnqueueSeq: 10, WALSeq: 10, GroupID: makeTestGroupID(111), Payload: makePayload(10, 128),
	})
	h.must(err)
	_, err = h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 2, AtMS: 6000, ItemKey: kGroup, EnqueueSeq: 12, WALSeq: 12, GroupID: groupID, Payload: makePayload(12, 128),
	})
	h.must(err)
	_, err = h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 2, AtMS: 7000, ItemKey: kLive, EnqueueSeq: 20, WALSeq: 20, GroupID: groupID, Payload: makePayload(20, 128),
	})
	h.must(err)
	h.flush()

	// Cancel kBulk via BulkCancel(queue 1, seq 15) and kGroup via BulkCancelWindow(queue 2, groupTS, seq 15).
	h.must(h.store.BulkCancel(ctx, 1, 15))
	h.must(h.store.BulkCancelWindow(ctx, 2, groupTS, groupTS, 15))

	// Put one item in pendingExact and one in bufferedItems.
	_, err = h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 3, AtMS: 8000, ItemKey: kPend, EnqueueSeq: 30, WALSeq: 30, Payload: makePayload(30, 128),
	})
	h.must(err)
	h.must(h.store.FlushSpillBuffers(ctx))
	h.must(h.store.Spill(ctx, SpillEntry{
		QueueID: 3, AtMS: 9000, ItemKey: kBuf, EnqueueSeq: 31, WALSeq: 31, Payload: makePayload(31, 128),
	}))

	verify := func(where string) {
		t.Helper()
		// Filtered LookupExactItem must hide BulkCancel and windowed BulkCancel items.
		if _, ok, err := h.store.LookupExactItem(ctx, 1, kBulk, 10); err != nil || ok {
			t.Fatalf("%s: LookupExactItem(kBulk) = (%v, %v), want (false, nil)", where, ok, err)
		}
		if _, ok, err := h.store.LookupExactItem(ctx, 2, kGroup, 12); err != nil || ok {
			t.Fatalf("%s: LookupExactItem(kGroup) = (%v, %v), want (false, nil)", where, ok, err)
		}

		// Unfiltered LookupExactItemUnfiltered must find BOTH canceled items.
		ci, ok, err := h.store.LookupExactItemUnfiltered(ctx, 1, kBulk, 10)
		if err != nil || !ok || ci.AtMS != 5000 || ci.EnqueueSeq != 10 {
			t.Fatalf("%s: LookupExactItemUnfiltered(kBulk) = (%+v, %v, %v), want found at 5000", where, ci, ok, err)
		}
		ci, ok, err = h.store.LookupExactItemUnfiltered(ctx, 2, kGroup, 12)
		if err != nil || !ok || ci.AtMS != 6000 || ci.EnqueueSeq != 12 || ci.GroupID != groupID {
			t.Fatalf("%s: LookupExactItemUnfiltered(kGroup) = (%+v, %v, %v), want found at 6000", where, ci, ok, err)
		}
		// Live item still found by both.
		if ci, ok, err := h.store.LookupExactItemUnfiltered(ctx, 2, kLive, 20); err != nil || !ok || ci.AtMS != 7000 {
			t.Fatalf("%s: LookupExactItemUnfiltered(kLive) = (%+v, %v, %v)", where, ci, ok, err)
		}
	}

	verify("before reopen")

	// Check buffered and pending items before flush/reopen.
	if ci, ok, err := h.store.LookupExactItemUnfiltered(ctx, 3, kPend, 30); err != nil || !ok || ci.AtMS != 8000 {
		t.Fatalf("LookupExactItemUnfiltered(kPend) = (%+v, %v, %v)", ci, ok, err)
	}
	if ci, ok, err := h.store.LookupExactItemUnfiltered(ctx, 3, kBuf, 31); err != nil || !ok || ci.AtMS != 9000 {
		t.Fatalf("LookupExactItemUnfiltered(kBuf) = (%+v, %v, %v)", ci, ok, err)
	}

	// Reopen rebuilds coldItemBloom omitting canceled rows; LookupExactItemUnfiltered
	// must still find the physically present canceled 0x7B rows in Pebble.
	h.flush()
	h.reopen()
	verify("after reopen")

	// Also verify RebuildBloom does not hide canceled rows from LookupExactItemUnfiltered.
	h.must(h.store.RebuildBloom(ctx))
	verify("after RebuildBloom")
}

func TestDeleteExactItemsUpToSeq_UnfilteredMultiGenAndPreservesNewerOrder(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		bulk   bool
		reopen bool
	}{
		{name: "bulk_cancel", bulk: true, reopen: false},
		{name: "group_cancel", bulk: false, reopen: false},
		{name: "bulk_cancel_reopen", bulk: true, reopen: true},
		{name: "group_cancel_reopen", bulk: false, reopen: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAccountingHarness(t)
			k1 := makeTestItemKey(1)
			groupID := makeTestGroupID(9001)
			groupTS := GroupTimestampMS(groupID)

			// Put repeated-ID generations sharing AtMS=5000 (seq 1, 4, 7) plus seq 2 at AtMS=3000.
			for _, e := range []SpillEntry{
				{QueueID: 1, AtMS: 5000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, GroupID: groupID, Payload: makePayload(1, 128)},
				{QueueID: 1, AtMS: 3000, ItemKey: k1, EnqueueSeq: 2, WALSeq: 2, GroupID: groupID, Payload: makePayload(2, 128)},
				{QueueID: 1, AtMS: 5000, ItemKey: k1, EnqueueSeq: 4, WALSeq: 4, GroupID: groupID, Payload: makePayload(4, 128)},
				{QueueID: 1, AtMS: 5000, ItemKey: k1, EnqueueSeq: 7, WALSeq: 7, GroupID: groupID, Payload: makePayload(7, 128)},
			} {
				_, err := h.store.PutDirectCold(ctx, e)
				h.must(err)
			}
			h.flush()

			// Cover seq 1, 2, 4 with a lazy cancel watermark while leaving seq 7 live.
			if tc.bulk {
				h.must(h.store.BulkCancel(ctx, 1, 5))
			} else {
				h.must(h.store.BulkCancelWindow(ctx, 1, groupTS, groupTS, 5))
			}
			if tc.reopen {
				h.reopen()
			}

			// Sanity: unfiltered lookup sees all 4 generations before purge.
			for _, seq := range []uint64{1, 2, 4, 7} {
				if _, ok, err := h.store.LookupExactItemUnfiltered(ctx, 1, k1, seq); err != nil || !ok {
					t.Fatalf("pre-purge LookupExactItemUnfiltered(seq=%d) = (%v, %v), want true", seq, ok, err)
				}
			}

			// Purge up to seq=5: must delete seq 1, 2, 4 (and atMS=3000 order/elig),
			// while preserving seq 7 and the shared atMS=5000 order/elig row (ov.EnqueueSeq=7 > 5).
			h.must(h.store.DeleteExactItemsUpToSeq(ctx, 1, k1, 5))

			orders, eligs, exacts := scanRawColdFamilies(t, h.store)
			if len(exacts) != 1 {
				t.Fatalf("expected only seq=7 exact row, got %+v", exacts)
			}
			if _, ok := exacts[exactKey{queueID: 1, itemKey: k1, enqueueSeq: 7}]; !ok {
				t.Fatalf("missing seq=7 exact row: %+v", exacts)
			}
			if len(orders) != 1 {
				t.Fatalf("expected only atMS=5000 order row, got %+v", orders)
			}
			if ov, ok := orders[orderKey{queueID: 1, atMS: 5000, itemKey: k1}]; !ok || ov.EnqueueSeq != 7 {
				t.Fatalf("expected atMS=5000 order row with EnqueueSeq=7, got %+v", orders)
			}
			if len(eligs) != 1 || eligs[eligKey{atMS: 5000, queueID: 1}] != 1 {
				t.Fatalf("expected elig(5000, 1)=1, got %+v", eligs)
			}
			for _, seq := range []uint64{1, 2, 4} {
				if _, ok, err := h.store.LookupExactItemUnfiltered(ctx, 1, k1, seq); err != nil || ok {
					t.Fatalf("post-purge LookupExactItemUnfiltered(seq=%d) = (%v, %v), want false", seq, ok, err)
				}
			}
			if ci, ok, err := h.store.LookupExactItem(ctx, 1, k1, 7); err != nil || !ok || ci.AtMS != 5000 {
				t.Fatalf("post-purge LookupExactItem(seq=7) = (%+v, %v, %v), want found", ci, ok, err)
			}
			h.requireExact("after DeleteExactItemsUpToSeq(5)")

			// Verify math.MaxUint64 boundary safely purges remaining seq=7 without overflow.
			h.must(h.store.DeleteExactItemsUpToSeq(ctx, 1, k1, math.MaxUint64))
			orders, eligs, exacts = scanRawColdFamilies(t, h.store)
			if len(orders) != 0 || len(eligs) != 0 || len(exacts) != 0 {
				t.Fatalf("after MaxUint64 purge: orders=%d eligs=%d exacts=%d, want all 0", len(orders), len(eligs), len(exacts))
			}
			h.requireExact("after DeleteExactItemsUpToSeq(MaxUint64)")
		})
	}

	t.Run("mixed_memory_and_pebble_generations", func(t *testing.T) {
		h := newAccountingHarness(t)
		k1 := makeTestItemKey(1)

		// seq=1 in Pebble, seq=4 in pendingExact, seq=6 in bufferedItems, seq=9 in Pebble (> maxSeq=7).
		_, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 5000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 128),
		})
		h.must(err)
		_, err = h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 5000, ItemKey: k1, EnqueueSeq: 9, WALSeq: 9, Payload: makePayload(9, 128),
		})
		h.must(err)
		h.flush()

		_, err = h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 4000, ItemKey: k1, EnqueueSeq: 4, WALSeq: 4, Payload: makePayload(4, 128),
		})
		h.must(err)
		h.must(h.store.FlushSpillBuffers(ctx))

		h.must(h.store.Spill(ctx, SpillEntry{
			QueueID: 1, AtMS: 3000, ItemKey: k1, EnqueueSeq: 6, WALSeq: 6, Payload: makePayload(6, 128),
		}))

		h.must(h.store.DeleteExactItemsUpToSeq(ctx, 1, k1, 7))
		h.flush()

		orders, eligs, exacts := scanRawColdFamilies(t, h.store)
		if len(exacts) != 1 {
			t.Fatalf("expected only seq=9 exact row, got %+v", exacts)
		}
		if _, ok := exacts[exactKey{queueID: 1, itemKey: k1, enqueueSeq: 9}]; !ok {
			t.Fatalf("missing seq=9 exact row: %+v", exacts)
		}
		if len(orders) != 1 {
			t.Fatalf("expected only atMS=5000 order row, got %+v", orders)
		}
		if ov, ok := orders[orderKey{queueID: 1, atMS: 5000, itemKey: k1}]; !ok || ov.EnqueueSeq != 9 {
			t.Fatalf("unexpected order row: %+v", orders)
		}
		if len(eligs) != 1 || eligs[eligKey{atMS: 5000, queueID: 1}] != 1 {
			t.Fatalf("unexpected elig rows: %+v", eligs)
		}
		h.requireExact("after mixed memory+pebble DeleteExactItemsUpToSeq")
	})
}

func TestSetCancelPruneCutoff_RetainsAheadOfCkptAndPrunesAfterCkpt(t *testing.T) {
	ctx := context.Background()
	h := newAccountingHarness(t)

	h.store.SetCancelPruneCutoff(2)

	g1 := makeTestGroupID(77)
	g1TS := GroupTimestampMS(g1)
	k1 := makeTestItemKey(901)
	k2 := makeTestItemKey(902)
	_, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1,
		GroupID: g1, Payload: makePayload(1, 128),
	})
	h.must(err)
	_, err = h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 2, AtMS: 2000, ItemKey: k2, EnqueueSeq: 2, WALSeq: 2,
		GroupID: makeTestGroupID(88), Payload: makePayload(2, 128),
	})
	h.must(err)
	h.flush()

	// Cancel queue 1 via windowed BulkCancel and queue 2 via full BulkCancel at seq=5 (> cutoff=2).
	h.must(h.store.BulkCancelWindow(ctx, 1, g1TS, g1TS, 5))
	h.must(h.store.BulkCancel(ctx, 2, 5))
	h.must(h.store.FlushIndex(ctx))

	// Run GC before checkpoint advances past seq=5: segments may be swept,
	// but 0x7C bulk cancel markers MUST survive in Pebble.
	h.clk.Advance(5 * time.Second)
	st1, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		SealIdleAge:       time.Second,
		RelocateLiveRatio: 0.99,
	})
	h.must(err)
	if st1.PrunedGroupCancels != 0 || st1.PrunedBulkCancels != 0 {
		t.Fatalf("expected 0 pruned cancels while cancelSeq=5 > cutoff=2, got %+v", st1)
	}
	h.must(h.store.FlushIndex(ctx))

	// Reopen and verify both 0x7C markers survived crash before checkpoint.
	h.reopen()
	h.store.SetCancelPruneCutoff(2)
	h.store.metaMu.Lock()
	wbLen := len(h.store.windowedBulkCancels[1])
	bSeq := h.store.bulkCancels[2]
	h.store.metaMu.Unlock()
	if wbLen != 1 || bSeq != 5 {
		t.Fatalf("expected windowedBulkCancel=1 and bulkCancel=5 after reopen, got win=%d bulk=%d", wbLen, bSeq)
	}

	// Advance checkpoint cutoff past seq=5 and run GC: both markers must prune back to baseline.
	h.store.SetCancelPruneCutoff(5)
	h.clk.Advance(5 * time.Second)
	st2, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		SealIdleAge:       time.Second,
		RelocateLiveRatio: 0.99,
	})
	h.must(err)
	if st2.PrunedBulkCancels != 2 {
		t.Fatalf("expected 2 bulk cancels (1 windowed + 1 full) pruned once cutoff=5 >= cancelSeq=5, got %+v", st2)
	}
	h.store.metaMu.Lock()
	remWB, remB := len(h.store.windowedBulkCancels), len(h.store.bulkCancels)
	h.store.metaMu.Unlock()
	if remWB != 0 || remB != 0 {
		t.Fatalf("expected 0 residual cancel maps after post-ckpt GC, got win=%d bulk=%d", remWB, remB)
	}
}
