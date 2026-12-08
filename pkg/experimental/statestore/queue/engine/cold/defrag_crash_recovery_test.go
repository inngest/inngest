package coldqueue

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// defragCrashFixture is one store on a SimFS with one sealed 0x11 shared
// block.  The block contains the slots of pointer 1 and enough filler slots to
// seal it.  All filler pointers except two are dropped, so DefragStep takes
// the block as a candidate.
type defragCrashFixture struct {
	fs  *sim.SimFS
	clk *sim.SimClock
	s   *ODirectFIFOWheelStore
}

var defragCrashPtr = PointerHashFromUint64(1)

func newDefragCrashFixture(t *testing.T, seed uint64, segSizes []int) (*defragCrashFixture, []ColdItem) {
	t.Helper()
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(seed))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	s, err := Open(Options{
		FS:                    fs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	now := clk.NowMS()

	var items []ColdItem
	id := uint64(0)
	for _, n := range segSizes {
		var seg []ColdItem
		for i := 0; i < n; i++ {
			id++
			seg = append(seg, makeTestItem(id, defragCrashPtr, now+int64(id), now, id, 512))
		}
		if _, err := s.AppendFIFO(1, defragCrashPtr, LaneNormal, false, seg); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		items = append(items, seg...)
	}

	fillers := SharedSlotsPerBlock - len(segSizes)
	for p := 0; p < fillers; p++ {
		id++
		ptr := PointerHashFromUint64(uint64(1000 + p))
		it := makeTestItem(id, ptr, now+int64(id), now, id, 512)
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO filler: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo filler: %v", err)
		}
	}
	for p := 0; p < fillers-2; p++ {
		if _, err := s.DropPointerFIFO(1, PointerHashFromUint64(uint64(1000+p)), math.MaxUint64); err != nil {
			t.Fatalf("DropPointerFIFO: %v", err)
		}
	}
	return &defragCrashFixture{fs: fs, clk: clk, s: s}, items
}

func (f *defragCrashFixture) pop(t *testing.T, n int) {
	t.Helper()
	var dst []ColdItem
	if _, err := f.s.PopFIFO(context.Background(), 1, defragCrashPtr, LaneNormal, n, 0, nil, &dst); err != nil {
		t.Fatalf("PopFIFO: %v", err)
	}
	if len(dst) != n {
		t.Fatalf("PopFIFO got %d items, want %d", len(dst), n)
	}
}

func (f *defragCrashFixture) checkpoint(t *testing.T) {
	t.Helper()
	if err := f.s.WriteCheckpoint(context.Background(), 1, CheckpointData{
		CheckpointLSN:      1,
		PersistedCommitLSN: 1,
		Payload:            []byte("table-cut"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
}

func (f *defragCrashFixture) defrag(t *testing.T) int {
	t.Helper()
	f.clk.Advance(65 * time.Second)
	n, err := f.s.DefragStep(context.Background(), f.clk.NowMS(), nil)
	if err != nil {
		t.Fatalf("DefragStep: %v", err)
	}
	return n
}

// crashAndDrain cuts power, recovers a new store from the same files and
// returns every item of pointer 1 in pop order.
func (f *defragCrashFixture) crashAndDrain(t *testing.T) []ColdItem {
	t.Helper()
	ctx := context.Background()
	f.fs.Crash(sim.PowerLossDropAll)
	s2, err := Open(Options{
		FS:                    f.fs,
		Clock:                 f.clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = s2.Close() })
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	var out []ColdItem
	for {
		ps, err := s2.PopFIFO(ctx, 1, defragCrashPtr, LaneNormal, 16, 0, nil, &out)
		if err != nil {
			t.Fatalf("PopFIFO after recover: %v", err)
		}
		if ps.ColdEmpty || ps.ItemsPopped == 0 {
			return out
		}
	}
}

func assertDrained(t *testing.T, got, want []ColdItem) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("recovered %d items of pointer 1, want %d", len(got), len(want))
	}
	for i := range want {
		assertItemsEqual(t, got[i], want[i])
	}
}

// TestDefragAfterCheckpointThenCrashKeepsCheckpointedItems compacts a
// segment after the last checkpoint and cuts power before the next one.  the
// checkpoint is the only durable record of how far the segment was consumed,
// so recovery must give back every item the checkpoint still counts as cold.
func TestDefragAfterCheckpointThenCrashKeepsCheckpointedItems(t *testing.T) {
	t.Run("PopOffsetCoversCompactedCopy", func(t *testing.T) {
		// the checkpoint records 2 of 4 items consumed.  the compacted copy has
		// 2 items, so the recorded offset reaches the end of the copy.
		f, items := newDefragCrashFixture(t, 701, []int{4})
		f.pop(t, 2)
		f.checkpoint(t)
		if n := f.defrag(t); n != 1 {
			t.Fatalf("DefragStep reclaimed %d blocks, want 1", n)
		}
		assertDrained(t, f.crashAndDrain(t), items[2:])
	})

	t.Run("HeadPoppedAfterCheckpoint", func(t *testing.T) {
		// the checkpoint records 1 of 4 items consumed.  one more pop happens
		// after it, so the compacted copy does not have item 1.
		f, items := newDefragCrashFixture(t, 702, []int{4})
		f.pop(t, 1)
		f.checkpoint(t)
		f.pop(t, 1)
		f.defrag(t)
		assertDrained(t, f.crashAndDrain(t), items[1:])
	})

	t.Run("NextSegmentPoppedAfterCheckpoint", func(t *testing.T) {
		// at the checkpoint the second segment is not the head and no pop
		// offset names it.  after the checkpoint the first segment drains and
		// one item of the second segment is popped.
		f, items := newDefragCrashFixture(t, 703, []int{2, 3})
		f.checkpoint(t)
		f.pop(t, 3)
		f.defrag(t)
		assertDrained(t, f.crashAndDrain(t), items)
	})
}

// TestDefragBeforeCheckpointThenCrashUsesCompactedCopy compacts a segment and
// writes a checkpoint after it.  recovery must use the compacted copy and must
// not give back the items popped before that checkpoint.
func TestDefragBeforeCheckpointThenCrashUsesCompactedCopy(t *testing.T) {
	f, items := newDefragCrashFixture(t, 704, []int{4})
	f.pop(t, 1)
	f.checkpoint(t)
	if n := f.defrag(t); n != 1 {
		t.Fatalf("DefragStep reclaimed %d blocks, want 1", n)
	}
	f.pop(t, 1)
	f.checkpoint(t)
	assertDrained(t, f.crashAndDrain(t), items[2:])
}
