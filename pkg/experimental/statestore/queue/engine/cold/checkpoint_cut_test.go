package coldqueue

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func openCutTestStore(t *testing.T, fs *sim.SimFS, clk *sim.SimClock, promoteBytes int64) *ODirectFIFOWheelStore {
	t.Helper()
	s, err := Open(Options{
		FS:                    fs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: promoteBytes,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func drainLane(t *testing.T, ctx context.Context, s *ODirectFIFOWheelStore, vshard VShardID, ptr PointerHash, lane LaneID) []ColdItem {
	t.Helper()
	var out []ColdItem
	for {
		ps, err := s.PopFIFO(ctx, vshard, ptr, lane, 64, 0, nil, &out)
		if err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
		if ps.ColdEmpty || ps.ItemsPopped == 0 {
			return out
		}
	}
}

// TestCheckpointCutPrunesPostCheckpointSharedBlockAndSlots verifies that
// PruneToCheckpoint trims both:
//  1. Trailing 0x11 shared slots written to an already-open shared block AFTER
//     the winning 0x13 checkpoint, and
//  2. Entire new 0x11 shared blocks allocated AFTER the winning checkpoint,
//
// while staying idempotent across a double crash before the next checkpoint and
// permanently retiring the pruned slots when a subsequent checkpoint commits.
func TestCheckpointCutPrunesPostCheckpointSharedBlockAndSlots(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(101))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS()

	const vshard VShardID = 1
	var ptr = PointerHashFromUint64(42)

	s1 := openCutTestStore(t, fs, clk, 1<<30) // stay in 0x11 shared slabs

	// Flush 3 slots (0..2) into shared block 1 and commit checkpoint C1.
	var preCkpt []ColdItem
	for i := uint64(1); i <= 3; i++ {
		it := makeTestItem(i, ptr, now+int64(i*100), now, i, 256)
		preCkpt = append(preCkpt, it)
		if _, err := s1.AppendFIFO(vshard, ptr, LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO pre %d: %v", i, err)
		}
		if err := s1.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo pre %d: %v", i, err)
		}
	}
	if err := s1.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      3,
		PersistedCommitLSN: 3,
		Payload:            []byte("c1"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint C1: %v", err)
	}

	// Post-checkpoint: fill the rest of shared block 1 AND spill into a brand-new
	// shared block 2, flushing every slot durably WITHOUT writing C2.
	for i := uint64(4); i <= uint64(SharedSlotsPerBlock+3); i++ {
		it := makeTestItem(i, ptr, now+int64(i*100), now, i, 256)
		if _, err := s1.AppendFIFO(vshard, ptr, LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO post %d: %v", i, err)
		}
		if err := s1.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo post %d: %v", i, err)
		}
	}

	// Crash #1 before C2, reopen, Recover, and PruneToCheckpoint.
	fs.Crash(sim.PowerLossDropAll)
	s2 := openCutTestStore(t, fs, clk, 1<<30)
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover #1: %v", err)
	}
	if err := s2.PruneToCheckpoint(ctx, vshard); err != nil {
		t.Fatalf("PruneToCheckpoint #1: %v", err)
	}
	st2 := s2.Stats()
	if st2.SharedSlabBlocks != 1 || st2.LiveSlots != 3 || st2.LiveItems != 3 {
		t.Fatalf("after PruneToCheckpoint #1: got stats=%+v, want SharedSlabBlocks=1 LiveSlots=3 LiveItems=3", st2)
	}

	// Double crash (#2) before any C2 commits: PruneToCheckpoint must remain 100% idempotent.
	fs.Crash(sim.PowerLossDropAll)
	s3 := openCutTestStore(t, fs, clk, 1<<30)
	if err := s3.Recover(ctx); err != nil {
		t.Fatalf("Recover #2: %v", err)
	}
	if err := s3.PruneToCheckpoint(ctx, vshard); err != nil {
		t.Fatalf("PruneToCheckpoint #2: %v", err)
	}
	st3 := s3.Stats()
	if st3.SharedSlabBlocks != 1 || st3.LiveSlots != 3 || st3.LiveItems != 3 {
		t.Fatalf("after PruneToCheckpoint #2: got stats=%+v, want SharedSlabBlocks=1 LiveSlots=3 LiveItems=3", st3)
	}

	// Commit C2 while block 1 is still live, then crash #3: pruned slots must
	// stay permanently retired in C2's RetiredSlots/LiveBlockCuts.
	if err := s3.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      3,
		PersistedCommitLSN: 3,
		Payload:            []byte("c2"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint C2: %v", err)
	}
	fs.Crash(sim.PowerLossDropAll)
	s4 := openCutTestStore(t, fs, clk, 1<<30)
	if err := s4.Recover(ctx); err != nil {
		t.Fatalf("Recover #3: %v", err)
	}
	if err := s4.PruneToCheckpoint(ctx, vshard); err != nil {
		t.Fatalf("PruneToCheckpoint #3: %v", err)
	}

	got := drainLane(t, ctx, s4, vshard, ptr, LaneNormal)
	assertDrained(t, got, preCkpt)
}

// TestCheckpointCutTruncatesTrailingDedicatedPages verifies that trailing 4 KiB
// pages appended (and even sealed with Page 1023) into an already-open 0x10
// dedicated block after Checkpoint C1 are truncated back to C1's exact
// flushedPages boundary by PruneToCheckpoint.
func TestCheckpointCutTruncatesTrailingDedicatedPages(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(202))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS()

	const vshard VShardID = 1
	var ptr = PointerHashFromUint64(77)

	s1 := openCutTestStore(t, fs, clk, 8<<10) // tiny threshold to promote into 0x10 immediately

	// Promote to a 0x10 dedicated block and flush 8 items (partial flush, block stays open).
	var preCkpt []ColdItem
	for i := uint64(1); i <= 8; i++ {
		preCkpt = append(preCkpt, makeTestItem(i, ptr, now+int64(i*100), now, i, 2048))
	}
	if _, err := s1.AppendFIFO(vshard, ptr, LaneNormal, false, preCkpt); err != nil {
		t.Fatalf("AppendFIFO pre: %v", err)
	}
	if err := s1.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo pre: %v", err)
	}
	if st := s1.Stats(); st.DedicatedBlocks != 1 {
		t.Fatalf("expected 1 open 0x10 dedicated block before C1, got %+v", st)
	}
	if err := s1.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      8,
		PersistedCommitLSN: 8,
		Payload:            []byte("c1"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint C1: %v", err)
	}

	// Post-checkpoint: append 8 MORE items into the SAME open 0x10 dedicated block
	// and flush them durably (plus write enough to seal it if it fills) WITHOUT C2.
	var postCkpt []ColdItem
	for i := uint64(9); i <= 16; i++ {
		postCkpt = append(postCkpt, makeTestItem(i, ptr, now+int64(i*100), now, i, 2048))
	}
	if _, err := s1.AppendFIFO(vshard, ptr, LaneNormal, false, postCkpt); err != nil {
		t.Fatalf("AppendFIFO post: %v", err)
	}
	if err := s1.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo post: %v", err)
	}

	// Crash before C2, reopen, Recover, and PruneToCheckpoint.
	fs.Crash(sim.PowerLossDropAll)
	s2 := openCutTestStore(t, fs, clk, 8<<10)
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := s2.PruneToCheckpoint(ctx, vshard); err != nil {
		t.Fatalf("PruneToCheckpoint: %v", err)
	}

	if st := s2.Stats(); st.LiveItems != int64(len(preCkpt)) {
		t.Fatalf("after PruneToCheckpoint: LiveItems=%d, want %d (stats=%+v)", st.LiveItems, len(preCkpt), st)
	}
	got := drainLane(t, ctx, s2, vshard, ptr, LaneNormal)
	assertDrained(t, got, preCkpt)
}

// TestCheckpointCutDropsAllUncheckpointedBlocksWhenNoCheckpoint verifies that
// when no 0x13 checkpoint exists yet for vshard, Recover still reports
// MaxPersistedLSN for WAL-loss checks while PruneToCheckpoint removes every
// uncheckpointed 0x10, 0x11, and 0x12 block cleanly.
func TestCheckpointCutDropsAllUncheckpointedBlocksWhenNoCheckpoint(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(303))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS()

	const vshard VShardID = 1
	s1 := openCutTestStore(t, fs, clk, 8<<10)

	// Write 0x11 shared FIFO, 0x10 dedicated FIFO, and 0x12 wheel items with NO checkpoint.
	if _, err := s1.AppendFIFO(vshard, PointerHashFromUint64(10), LaneNormal, false, []ColdItem{
		makeTestItem(1, PointerHashFromUint64(10), now+100, now, 1, 256),
	}); err != nil {
		t.Fatalf("AppendFIFO 0x11: %v", err)
	}
	var ded []ColdItem
	for i := uint64(2); i <= 10; i++ {
		ded = append(ded, makeTestItem(i, PointerHashFromUint64(20), now+int64(i*100), now, i, 2048))
	}
	if _, err := s1.AppendFIFO(vshard, PointerHashFromUint64(20), LaneNormal, false, ded); err != nil {
		t.Fatalf("AppendFIFO 0x10: %v", err)
	}
	if _, err := s1.PutFuture(vshard, []ColdItem{
		makeTestItem(11, PointerHashFromUint64(30), now+120_000, now, 11, 256),
	}); err != nil {
		t.Fatalf("PutFuture: %v", err)
	}
	if err := s1.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	fs.Crash(sim.PowerLossDropAll)
	s2 := openCutTestStore(t, fs, clk, 8<<10)
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	// Before PruneToCheckpoint, Recover still exposes MaxPersistedLSN for WAL-loss detection.
	if s2.MaxPersistedLSN() < 11 {
		t.Fatalf("MaxPersistedLSN before prune = %d, want >= 11", s2.MaxPersistedLSN())
	}
	if err := s2.PruneToCheckpoint(ctx, vshard); err != nil {
		t.Fatalf("PruneToCheckpoint: %v", err)
	}
	st := s2.Stats()
	if st.LiveBlocks != 0 || st.LiveItems != 0 || st.LiveSlots != 0 {
		t.Fatalf("expected 0 live blocks/items/slots after pruning uncheckpointed vshard, got %+v", st)
	}
	if wm := s2.ColdWatermarkMS(vshard, PointerHashFromUint64(10), LaneNormal); wm != EmptyWatermarkMS {
		t.Fatalf("expected EmptyWatermarkMS for ptr 10, got %d", wm)
	}
	if wm := s2.ColdWatermarkMS(vshard, PointerHashFromUint64(20), LaneNormal); wm != EmptyWatermarkMS {
		t.Fatalf("expected EmptyWatermarkMS for ptr 20, got %d", wm)
	}
}

// TestCheckpointCutDefragAfterCheckpointCrashPrefersCutBlock verifies that when
// DefragStep compacts a segment with consumedIdx == 0 (not named in PopOffsets)
// after Checkpoint C1 and drops a canceled item into a higher-epoch block,
// crashing before C2 recovers the exact C1 LiveBlockCut copy rather than the
// post-checkpoint defrag replacement.
func TestCheckpointCutDefragAfterCheckpointCrashPrefersCutBlock(t *testing.T) {
	ctx := context.Background()
	f, items := newDefragCrashFixture(t, 404, []int{4})
	t.Cleanup(func() { _ = f.s.Close() })

	// Commit C1 while consumedIdx == 0 (PopOffsets does NOT name pointer 1's segment).
	f.checkpoint(t)

	// Defrag AFTER C1 while filtering out item[0] (simulating a post-C1 cancel that
	// has not been checkpointed yet). The new compacted block has higher BlockEpoch
	// and only 3 items, while the C1-pinned source block still has all 4 items.
	f.clk.Advance(65 * time.Second)
	dropHash := items[0].ItemIDHash
	reclaimed, err := f.s.DefragStep(ctx, f.clk.NowMS(), func(it *ColdItem) bool {
		return it.ItemIDHash == dropHash
	})
	if err != nil {
		t.Fatalf("DefragStep: %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected DefragStep to compact source block")
	}

	// Crash before C2, reopen, Recover, and PruneToCheckpoint: ALL 4 checkpointed
	// items must survive intact (C1 cut block wins over higher-epoch defrag copy).
	f.fs.Crash(sim.PowerLossDropAll)
	s2 := openCutTestStore(t, f.fs, f.clk, 64<<10)
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := s2.PruneToCheckpoint(ctx, 1); err != nil {
		t.Fatalf("PruneToCheckpoint: %v", err)
	}
	got := drainLane(t, ctx, s2, 1, defragCrashPtr, LaneNormal)
	assertDrained(t, got, items)
}

func TestCheckpointDataOwnership(t *testing.T) {
	s, _, _ := openTestStore(t, 1, nil)
	offset := PopOffsetEntry{VShard: 1, Lane: LaneNormal, SeqNum: 1, ConsumedIdx: 1, ConsumedLSN: 1}
	data := CheckpointData{
		CheckpointLSN:      1,
		PersistedCommitLSN: 1,
		PopOffsets:         []PopOffsetEntry{offset},
		Payload:            []byte("saved"),
	}
	if err := s.WriteCheckpoint(context.Background(), 1, data); err != nil {
		t.Fatal(err)
	}
	data.Payload[0] = 'x'
	data.PopOffsets[0].ConsumedIdx++
	for range 2 {
		got, ok := s.LatestCheckpoint(1)
		if !ok || string(got.Payload) != "saved" {
			t.Fatalf("checkpoint payload %q, found %v", got.Payload, ok)
		}
		if len(got.PopOffsets) != 1 || got.PopOffsets[0] != offset {
			t.Fatalf("checkpoint offsets %v, want [%v]", got.PopOffsets, offset)
		}
		got.Payload[0] = 'y'
		got.PopOffsets[0].ConsumedIdx++
	}
}
