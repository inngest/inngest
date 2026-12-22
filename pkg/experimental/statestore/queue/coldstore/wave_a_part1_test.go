package coldstore

import (
	"context"
	"encoding/binary"
	"math"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func TestStoreMetaCheckpointSeqRoundTripAndLegacyCompat(t *testing.T) {
	var buf [StoreMetaValLen]byte
	want := StoreMeta{
		AppliedWALSeq:   101,
		NextQueueID:     202,
		DurableDeltaSeq: 303,
		NextSegID:       404,
		CheckpointSeq:   505,
	}
	got, err := DecodeStoreMetaVal(EncodeStoreMetaVal(&buf, want))
	if err != nil {
		t.Fatalf("DecodeStoreMetaVal(40B): %v", err)
	}
	if got != want {
		t.Fatalf("StoreMeta round-trip = %+v, want %+v", got, want)
	}

	// Legacy 32-byte StoreMeta without CheckpointSeq must decode cleanly with CheckpointSeq == 0.
	var legacy [LegacyStoreMetaValLen]byte
	binary.BigEndian.PutUint64(legacy[0:8], 11)
	binary.BigEndian.PutUint64(legacy[8:16], 22)
	binary.BigEndian.PutUint64(legacy[16:24], 33)
	binary.BigEndian.PutUint64(legacy[24:32], 44)
	gotLegacy, err := DecodeStoreMetaVal(legacy[:])
	if err != nil {
		t.Fatalf("DecodeStoreMetaVal(32B legacy): %v", err)
	}
	wantLegacy := StoreMeta{
		AppliedWALSeq:   11,
		NextQueueID:     22,
		DurableDeltaSeq: 33,
		NextSegID:       44,
		CheckpointSeq:   0,
	}
	if gotLegacy != wantLegacy {
		t.Fatalf("legacy StoreMeta = %+v, want %+v", gotLegacy, wantLegacy)
	}

	// SetStoreMeta must advance CheckpointSeq monotonically and survive reopen.
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, nil)
	defer h.close()

	if err := h.store.SetStoreMeta(ctx, StoreMeta{AppliedWALSeq: 50, NextQueueID: 7, CheckpointSeq: 42}); err != nil {
		t.Fatalf("SetStoreMeta(42): %v", err)
	}
	// Monotonic check: a lower CheckpointSeq must not regress StoreMeta.CheckpointSeq.
	if err := h.store.SetStoreMeta(ctx, StoreMeta{AppliedWALSeq: 60, NextQueueID: 8, CheckpointSeq: 10}); err != nil {
		t.Fatalf("SetStoreMeta(10): %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
	if m := h.store.StoreMeta(); m.CheckpointSeq != 42 || m.AppliedWALSeq != 60 || m.NextQueueID != 8 {
		t.Fatalf("in-memory StoreMeta = %+v, want CheckpointSeq=42 AppliedWALSeq=60 NextQueueID=8", m)
	}

	if err := h.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	h.store = nil
	recPart, err := h.memPool.DBForGroup(1).OpenPartition(1, 1)
	if err != nil {
		t.Fatalf("OpenPartition: %v", err)
	}
	defer func() { _ = recPart.Close() }()
	recStore, err := Open(Config{ColdLog: h.clog, Mem: recPart, Clock: h.clk})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = recStore.Close() }()
	if m := recStore.StoreMeta(); m.CheckpointSeq != 42 || m.AppliedWALSeq != 60 || m.NextQueueID != 8 {
		t.Fatalf("reopened StoreMeta = %+v, want CheckpointSeq=42 AppliedWALSeq=60 NextQueueID=8", m)
	}
}

func TestScanDueOrderAfterInto_StatelessCursorContinuation(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.SingleCut = true
		cfg.DisableAutoSSTFlush = true
	})
	defer h.close()

	const qID uint64 = 99
	const total = 600
	const baseAt int64 = 10_000

	// Put first 400 into Pebble SSTs (many sharing the exact same AtMS to test
	// ItemKey tie-breaking in nextOrderFloor), next 100 in pendingByQueue, and
	// final 100 as Single-Cut rewrites.
	for i := 1; i <= 400; i++ {
		atMS := baseAt + int64((i-1)/25)*100
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    qID,
			AtMS:       atMS,
			ItemKey:    makeTestItemKey(uint64(i)),
			EnqueueSeq: uint64(i),
			WALSeq:     uint64(i),
			Payload:    makePayload(uint64(i), 32),
		}); err != nil {
			t.Fatalf("PutDirectCold(%d): %v", i, err)
		}
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}

	// Pending items interspersed with earlier and later timestamps.
	for i := 401; i <= 500; i++ {
		atMS := baseAt + int64((i-401)/10)*150 + 50
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    qID,
			AtMS:       atMS,
			ItemKey:    makeTestItemKey(uint64(i)),
			EnqueueSeq: uint64(i),
			WALSeq:     uint64(i),
			Payload:    makePayload(uint64(i), 32),
		}); err != nil {
			t.Fatalf("PutDirectCold pending(%d): %v", i, err)
		}
	}

	// Single-Cut activeCut rewrites (requires durableCutSeq > 0).
	h.store.EnableSingleCut(1000)
	for i := 501; i <= total; i++ {
		atMS := baseAt + int64((i-501)/10)*125 + 25
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    qID,
			AtMS:       atMS,
			ItemKey:    makeTestItemKey(uint64(i)),
			EnqueueSeq: uint64(i),
			WALSeq:     uint64(i),
			Payload:    makePayload(uint64(i), 32),
		}); err != nil {
			t.Fatalf("PutDirectCold rewrite(%d): %v", i, err)
		}
	}

	full, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, total+64)
	if err != nil {
		t.Fatalf("ScanDueOrder: %v", err)
	}
	if len(full) != total {
		t.Fatalf("full scan len = %d, want %d", len(full), total)
	}

	// Paginate strictly via stateless cursor continuation in prime-sized chunks.
	var paged []ColdItem
	var afterAtMS int64
	var afterKey queue.ItemKey
	hasCursor := false
	var scratch []ColdItem
	for {
		chunk, err := h.store.ScanDueOrderAfterInto(ctx, qID, afterAtMS, afterKey, hasCursor, math.MaxInt64, 37, scratch)
		if err != nil {
			t.Fatalf("ScanDueOrderAfterInto: %v", err)
		}
		scratch = chunk[:0]
		if len(chunk) == 0 {
			break
		}
		paged = append(paged, chunk...)
		last := chunk[len(chunk)-1]
		afterAtMS = last.AtMS
		afterKey = last.ItemKey
		hasCursor = true
		if len(chunk) < 37 {
			break
		}
	}

	if len(paged) != len(full) {
		t.Fatalf("paged len = %d, want %d", len(paged), len(full))
	}
	for i := range full {
		if paged[i].AtMS != full[i].AtMS || paged[i].ItemKey != full[i].ItemKey || paged[i].EnqueueSeq != full[i].EnqueueSeq {
			t.Fatalf("mismatch at %d: paged=(%d,%x,%d) full=(%d,%x,%d)",
				i, paged[i].AtMS, paged[i].ItemKey, paged[i].EnqueueSeq,
				full[i].AtMS, full[i].ItemKey, full[i].EnqueueSeq)
		}
	}

	// Cursor scans must NEVER mutate scanHeadFloor: insert an earlier item and
	// verify head scan immediately observes it.
	earlyKey := makeTestItemKey(9999)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID:    qID,
		AtMS:       baseAt - 500,
		ItemKey:    earlyKey,
		EnqueueSeq: 9999,
		WALSeq:     9999,
		Payload:    makePayload(9999, 32),
	}); err != nil {
		t.Fatalf("PutDirectCold(early): %v", err)
	}
	head, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 1)
	if err != nil || len(head) != 1 || head[0].ItemKey != earlyKey {
		t.Fatalf("head scan after cursor scan = %+v, err=%v; want earlyKey", head, err)
	}
}

// TestPurgeAboveSeqClampsStoreMetaCheckpointSeq verifies Finding #5 (A18 Fix A):
// PurgeAboveSeq(ctx, maxSeq) clamps StoreMeta.CheckpointSeq down to maxSeq and
// flushes it durably while preserving monotonic NextQueueID / NextSegID, so a
// crash between Phase 2a SetStoreMeta and Phase 2b rename cannot leave a stale
// high CheckpointSeq in Pebble that later bypasses cut-divergence detection.
func TestPurgeAboveSeqClampsStoreMetaCheckpointSeq(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.SingleCut = true
	})
	defer h.close()

	if err := h.store.SetStoreMeta(ctx, StoreMeta{
		AppliedWALSeq: 20,
		NextQueueID:   9,
		CheckpointSeq: 20,
	}); err != nil {
		t.Fatalf("SetStoreMeta: %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}

	if err := h.store.PurgeAboveSeq(ctx, 10); err != nil {
		t.Fatalf("PurgeAboveSeq(10): %v", err)
	}
	if m := h.store.StoreMeta(); m.CheckpointSeq != 10 || m.NextQueueID != 9 {
		t.Fatalf("StoreMeta after PurgeAboveSeq(10) = %+v, want CheckpointSeq=10 NextQueueID=9", m)
	}

	if err := h.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	h.store = nil
	recPart, err := h.memPool.DBForGroup(1).OpenPartition(1, 1)
	if err != nil {
		t.Fatalf("OpenPartition: %v", err)
	}
	defer func() { _ = recPart.Close() }()
	recStore, err := Open(Config{ColdLog: h.clog, Mem: recPart, Clock: h.clk})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = recStore.Close() }()
	if m := recStore.StoreMeta(); m.CheckpointSeq != 10 || m.NextQueueID != 9 {
		t.Fatalf("reopened StoreMeta after PurgeAboveSeq(10) = %+v, want CheckpointSeq=10 NextQueueID=9", m)
	}
}

// TestLegacyStoreMetaFlagAndPurgeAboveSeqZeroUpgrade verifies P1-1 (A18 Fix A):
//   - Opening a 32-byte legacy StoreMeta sets IsLegacyStoreMeta() == true.
//   - PurgeAboveSeq(0) rewrites 0x7C|0x04 in the 40-byte format and clears
//     IsLegacyStoreMeta() both live and across reopen.
//   - SetStoreMeta also clears IsLegacyStoreMeta().
func TestLegacyStoreMetaFlagAndPurgeAboveSeqZeroUpgrade(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.SingleCut = true
	})
	defer h.close()

	if h.store.IsLegacyStoreMeta() {
		t.Fatal("fresh store must not report IsLegacyStoreMeta=true")
	}

	writeLegacy := func(appliedWAL uint64) *Store {
		t.Helper()
		if h.store != nil {
			if err := h.store.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			h.store = nil
		}
		part, err := h.memPool.DBForGroup(1).OpenPartition(1, 1)
		if err != nil {
			t.Fatalf("OpenPartition: %v", err)
		}
		t.Cleanup(func() { _ = part.Close() })
		var smK [StoreMetaKeyLen]byte
		var legacy [LegacyStoreMetaValLen]byte
		binary.BigEndian.PutUint64(legacy[0:8], appliedWAL)
		binary.BigEndian.PutUint64(legacy[8:16], 7)
		binary.BigEndian.PutUint64(legacy[16:24], 0)
		binary.BigEndian.PutUint64(legacy[24:32], 2)
		be := NewMemBackend(part)
		if err := be.Apply(func(w IndexWriter) error {
			return w.Set(EncodeStoreMetaKey(&smK), legacy[:])
		}, 0); err != nil {
			t.Fatalf("write legacy StoreMeta: %v", err)
		}
		if err := be.Flush(ctx); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		st, err := Open(Config{ColdLog: h.clog, Mem: part, Clock: h.clk, SingleCut: true})
		if err != nil {
			t.Fatalf("Open(legacy): %v", err)
		}
		return st
	}

	// 1. Legacy 32-byte StoreMeta -> IsLegacyStoreMeta() == true, then
	// PurgeAboveSeq(0) upgrades to 40-byte non-legacy both live and post-reopen.
	st1 := writeLegacy(110)
	if !st1.IsLegacyStoreMeta() {
		t.Fatal("expected IsLegacyStoreMeta() == true for 32-byte StoreMeta")
	}
	if err := st1.PurgeAboveSeq(ctx, 0); err != nil {
		t.Fatalf("PurgeAboveSeq(0): %v", err)
	}
	if st1.IsLegacyStoreMeta() {
		t.Fatal("expected IsLegacyStoreMeta() == false after PurgeAboveSeq(0)")
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("Close st1: %v", err)
	}

	part2, err := h.memPool.DBForGroup(1).OpenPartition(1, 1)
	if err != nil {
		t.Fatalf("OpenPartition 2: %v", err)
	}
	defer func() { _ = part2.Close() }()
	var smK [StoreMetaKeyLen]byte
	raw, ok, err := part2.Get(EncodeStoreMetaKey(&smK))
	if err != nil || !ok || len(raw) != StoreMetaValLen {
		t.Fatalf("0x7C|0x04 after PurgeAboveSeq(0): ok=%v len=%d err=%v, want len=%d", ok, len(raw), err, StoreMetaValLen)
	}
	st2, err := Open(Config{ColdLog: h.clog, Mem: part2, Clock: h.clk, SingleCut: true})
	if err != nil {
		t.Fatalf("reopen after PurgeAboveSeq(0): %v", err)
	}
	if st2.IsLegacyStoreMeta() {
		t.Fatal("reopened store after PurgeAboveSeq(0) must report IsLegacyStoreMeta() == false")
	}
	if m := st2.StoreMeta(); m.AppliedWALSeq != 110 || m.CheckpointSeq != 0 {
		t.Fatalf("reopened StoreMeta = %+v, want AppliedWALSeq=110 CheckpointSeq=0", m)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}

	// 2. SetStoreMeta on a legacy 32-byte StoreMeta also clears IsLegacyStoreMeta().
	st3 := writeLegacy(120)
	if !st3.IsLegacyStoreMeta() {
		t.Fatal("expected IsLegacyStoreMeta() == true before SetStoreMeta")
	}
	if err := st3.SetStoreMeta(ctx, StoreMeta{AppliedWALSeq: 120, NextQueueID: 7, CheckpointSeq: 5}); err != nil {
		t.Fatalf("SetStoreMeta: %v", err)
	}
	if st3.IsLegacyStoreMeta() {
		t.Fatal("expected IsLegacyStoreMeta() == false after SetStoreMeta")
	}
	if err := st3.Close(); err != nil {
		t.Fatalf("Close st3: %v", err)
	}
}
