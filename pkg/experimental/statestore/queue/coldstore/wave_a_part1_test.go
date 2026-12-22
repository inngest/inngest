package coldstore

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func TestStoreMetaCheckpointSeqRoundTripAndRejectLegacy32Byte(t *testing.T) {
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

	// Legacy 32-byte StoreMeta without CheckpointSeq must fail closed with ErrCorruptIndex.
	var legacy [32]byte
	binary.BigEndian.PutUint64(legacy[0:8], 11)
	binary.BigEndian.PutUint64(legacy[8:16], 22)
	binary.BigEndian.PutUint64(legacy[16:24], 33)
	binary.BigEndian.PutUint64(legacy[24:32], 44)
	if _, err := DecodeStoreMetaVal(legacy[:]); !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("DecodeStoreMetaVal(32B legacy) = %v, want ErrCorruptIndex", err)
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

// TestOpenRejectsLegacy32ByteStoreMeta verifies that Open fails closed with
// ErrCorruptIndex when 0x7C|0x04 contains an obsolete 32-byte StoreMeta value.
func TestOpenRejectsLegacy32ByteStoreMeta(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(cfg *Config) {
		cfg.SingleCut = true
	})
	defer h.close()

	if err := h.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	h.store = nil

	part, err := h.memPool.DBForGroup(1).OpenPartition(1, 1)
	if err != nil {
		t.Fatalf("OpenPartition: %v", err)
	}
	defer func() { _ = part.Close() }()

	var smK [StoreMetaKeyLen]byte
	var legacy [32]byte
	binary.BigEndian.PutUint64(legacy[0:8], 110)
	binary.BigEndian.PutUint64(legacy[8:16], 7)
	binary.BigEndian.PutUint64(legacy[16:24], 0)
	binary.BigEndian.PutUint64(legacy[24:32], 2)
	be := NewMemBackend(part)
	if err := be.Apply(func(w IndexWriter) error {
		return w.Set(EncodeStoreMetaKey(&smK), legacy[:])
	}, 0); err != nil {
		t.Fatalf("write 32-byte StoreMeta: %v", err)
	}
	if err := be.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	st, err := Open(Config{ColdLog: h.clog, Mem: part, Clock: h.clk, SingleCut: true})
	if st != nil {
		_ = st.Close()
	}
	if !errors.Is(err, ErrCorruptIndex) {
		t.Fatalf("Open(32-byte StoreMeta) = %v, want ErrCorruptIndex", err)
	}
}
