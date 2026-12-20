package coldqueue

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func assertPendingBlockWorkExact(t *testing.T, s *ODirectFIFOWheelStore, stage string) bool {
	t.Helper()
	// Calling HasPendingBlockWork while holding s.mu proves it is lock-free and
	// verifies exact parity with computePendingBlockWorkLocked.
	s.mu.Lock()
	want := s.computePendingBlockWorkLocked()
	got := s.HasPendingBlockWork()
	s.mu.Unlock()
	if got != want {
		t.Fatalf("%s: HasPendingBlockWork()=%v, want %v", stage, got, want)
	}
	return got
}

func TestHasPendingBlockWorkExactAcrossTransitions(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(10_000))
	sfs := sim.NewSimFS(sim.NewRand(1234))
	sfs.SetRequireAlignedIO(PageSize)

	openStore := func() *ODirectFIFOWheelStore {
		t.Helper()
		st, err := Open(Options{
			FS:                    sfs,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 8 << 10,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		return st
	}

	writeCkpt := func(st *ODirectFIFOWheelStore, lsn uint64) {
		t.Helper()
		w, err := st.CutCheckpoint(1, CheckpointData{CheckpointLSN: lsn})
		if err != nil {
			t.Fatalf("CutCheckpoint(%d): %v", lsn, err)
		}
		if err := w.Write(ctx); err != nil {
			t.Fatalf("Write(%d): %v", lsn, err)
		}
		if err := w.Commit(); err != nil {
			t.Fatalf("Commit(%d): %v", lsn, err)
		}
		w.Recycle()
	}

	st := openStore()
	defer func() { _ = st.Close() }()

	if assertPendingBlockWorkExact(t, st, "fresh open") {
		t.Fatalf("expected fresh empty store to have no pending block work")
	}

	// 1. Append to FIFO staging slab -> true.
	ptr := PointerHash{1, 2, 3}
	item1 := makeTestItem(1, ptr, 10_000, 10_000, 1, 256)
	if _, err := st.AppendFIFO(1, ptr, LaneID(0), false, []ColdItem{item1}); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if !assertPendingBlockWorkExact(t, st, "after AppendFIFO staging") {
		t.Fatalf("expected staging slab to mark pending block work")
	}

	// 2. Pop from RAM staging slab before flush -> slab detached, returns to false.
	var popped []ColdItem
	if _, err := st.PopFIFO(ctx, 1, ptr, LaneID(0), 10, 1<<20, nil, &popped); err != nil {
		t.Fatalf("PopFIFO staging: %v", err)
	}
	if len(popped) != 1 {
		t.Fatalf("expected 1 popped item, got %d", len(popped))
	}
	if assertPendingBlockWorkExact(t, st, "after draining staging slab") {
		t.Fatalf("expected draining staging slab to clear pending block work")
	}

	// 3. Append, FlushUpTo to 0x11 shared block, pin/abort/unpin, pop, checkpoint & recycle.
	item2 := makeTestItem(2, ptr, 10_100, 10_100, 2, 256)
	if _, err := st.AppendFIFO(1, ptr, LaneID(0), false, []ColdItem{item2}); err != nil {
		t.Fatalf("AppendFIFO 2: %v", err)
	}
	if err := st.FlushUpTo(ctx, 1, 2); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if !assertPendingBlockWorkExact(t, st, "after FlushUpTo to shared block") {
		t.Fatalf("expected flushed shared block to report pending block work")
	}

	// 4. BeginPinSnapshot + AbortPendingPin, then BeginPinSnapshot + FinishPinSnapshot + unpin.
	pin1, _, err := st.BeginPinSnapshot(0)
	if err != nil {
		t.Fatalf("BeginPinSnapshot 1: %v", err)
	}
	if !assertPendingBlockWorkExact(t, st, "after BeginPinSnapshot") {
		t.Fatalf("expected pending pin to report pending block work")
	}
	st.AbortPendingPin(pin1)
	assertPendingBlockWorkExact(t, st, "after AbortPendingPin")

	pin2, _, err := st.BeginPinSnapshot(0)
	if err != nil {
		t.Fatalf("BeginPinSnapshot 2: %v", err)
	}
	_, unpin, err := st.FinishPinSnapshot(pin2)
	if err != nil {
		t.Fatalf("FinishPinSnapshot: %v", err)
	}
	if !assertPendingBlockWorkExact(t, st, "while snapshot pinned") {
		t.Fatalf("expected active pin to report pending block work")
	}
	unpin()
	assertPendingBlockWorkExact(t, st, "after snapshot unpin")

	// 5. Pop item2, write superseding checkpoints to unpin & recycle all data blocks, leaving only 0x13 checkpoint block.
	popped = popped[:0]
	if _, err := st.PopFIFO(ctx, 1, ptr, LaneID(0), 10, 1<<20, nil, &popped); err != nil || len(popped) != 1 {
		t.Fatalf("PopFIFO 2: len=%d err=%v", len(popped), err)
	}
	assertPendingBlockWorkExact(t, st, "after PopFIFO 2")

	for seq := uint64(3); seq <= 5; seq++ {
		writeCkpt(st, seq)
		assertPendingBlockWorkExact(t, st, "after WriteCheckpoint")
	}
	if assertPendingBlockWorkExact(t, st, "only checkpoint block remains") {
		t.Fatalf("expected checkpoint-only store with all data blocks recycled to report false")
	}

	// 6. Dedicated promotion + wheel future item + flush + defrag.
	bigItems := make([]ColdItem, 0, 12)
	for i := uint64(0); i < 12; i++ {
		bigItems = append(bigItems, makeTestItem(100+i, ptr, 10_200, 10_200, 10+i, 2048))
	}
	if _, err := st.AppendFIFO(1, ptr, LaneID(0), false, bigItems); err != nil {
		t.Fatalf("AppendFIFO dedicated: %v", err)
	}
	if !assertPendingBlockWorkExact(t, st, "after dedicated promotion") {
		t.Fatalf("expected dedicated block to report pending block work")
	}
	wheelItem := makeTestItem(200, ptr, clk.NowMS()+120_000, clk.NowMS(), 30, 512)
	if _, err := st.PutFuture(1, []ColdItem{wheelItem}); err != nil {
		t.Fatalf("PutFuture: %v", err)
	}
	if !assertPendingBlockWorkExact(t, st, "after PutFuture") {
		t.Fatalf("expected wheel staging item to report pending block work")
	}
	if err := st.FlushUpTo(ctx, 1, 30); err != nil {
		t.Fatalf("FlushUpTo dedicated+wheel: %v", err)
	}
	assertPendingBlockWorkExact(t, st, "after FlushUpTo dedicated+wheel")

	if _, err := st.DefragStep(ctx, clk.NowMS()+120_000, nil); err != nil {
		t.Fatalf("DefragStep: %v", err)
	}
	assertPendingBlockWorkExact(t, st, "after DefragStep")

	// 7. Close -> false; Reopen + Recover -> true; PruneToCheckpoint -> false; Close -> false.
	if err := st.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}
	if assertPendingBlockWorkExact(t, st, "after Close 1") {
		t.Fatalf("expected closed store to report false")
	}

	st2 := openStore()
	defer func() { _ = st2.Close() }()
	if err := st2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if !assertPendingBlockWorkExact(t, st2, "after Recover with live blocks") {
		t.Fatalf("expected recovered store with live blocks to report pending block work")
	}

	if err := st2.PruneToCheckpoint(ctx, 1); err != nil {
		t.Fatalf("PruneToCheckpoint: %v", err)
	}
	if assertPendingBlockWorkExact(t, st2, "after PruneToCheckpoint to empty ckpt") {
		t.Fatalf("expected checkpoint-only store after PruneToCheckpoint to report false")
	}

	if err := st2.Close(); err != nil {
		t.Fatalf("Close 2: %v", err)
	}
	if assertPendingBlockWorkExact(t, st2, "after Close 2") {
		t.Fatalf("expected closed store to report false")
	}
}
