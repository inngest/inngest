package coldqueue

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// appendCkptItems appends n items to ptr, flushes them and writes a checkpoint
// at LSN n.
func appendCkptItems(t *testing.T, ctx context.Context, s *ODirectFIFOWheelStore, vshard VShardID, ptr PointerHash, n uint64) []ColdItem {
	t.Helper()
	now := s.clock.NowMS()
	var items []ColdItem
	for i := uint64(1); i <= n; i++ {
		it := makeTestItem(i, ptr, now+int64(i*100), now, i, 256)
		items = append(items, it)
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO %d: %v", i, err)
		}
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if err := s.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      n,
		PersistedCommitLSN: n,
		Payload:            []byte("c1"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint C1: %v", err)
	}
	return items
}

// a pop between the cut and the write is not in the checkpoint.  the write
// must keep the pop offsets of the cut, and the block that the pop retires
// must stay on disk until the next checkpoint.  else a crash after the write
// loses the items.
func TestCutCheckpointWriteUsesPopStateOfCut(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		promoteBytes int64
	}{
		{
			name:         "shared slab",
			promoteBytes: 1 << 30,
		},
		{
			name:         "dedicated block",
			promoteBytes: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(211))
			fs.SetRequireAlignedIO(PageSize)
			clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
			const vshard VShardID = 1
			ptr := PointerHashFromUint64(7)

			s1 := openCutTestStore(t, fs, clk, tc.promoteBytes)
			items := appendCkptItems(t, ctx, s1, vshard, ptr, 3)

			w, err := s1.CutCheckpoint(vshard, CheckpointData{
				CheckpointLSN:      3,
				PersistedCommitLSN: 3,
				Payload:            []byte("c2"),
			})
			if err != nil {
				t.Fatalf("CutCheckpoint C2: %v", err)
			}
			if got := drainLane(t, ctx, s1, vshard, ptr, LaneNormal); len(got) != len(items) {
				t.Fatalf("pop after cut: got %d items, want %d", len(got), len(items))
			}
			if err := w.Write(ctx); err != nil {
				t.Fatalf("Write C2: %v", err)
			}
			if err := w.Commit(); err != nil {
				t.Fatalf("Commit C2: %v", err)
			}
			w.Recycle()

			fs.Crash(sim.PowerLossDropAll)
			s2 := openCutTestStore(t, fs, clk, tc.promoteBytes)
			if err := s2.Recover(ctx); err != nil {
				t.Fatalf("Recover: %v", err)
			}
			if err := s2.PruneToCheckpoint(ctx, vshard); err != nil {
				t.Fatalf("PruneToCheckpoint: %v", err)
			}
			ck, ok := s2.LatestCheckpoint(vshard)
			if !ok || string(ck.Payload) != "c2" {
				t.Fatalf("latest checkpoint = %q (ok=%v), want c2", ck.Payload, ok)
			}
			assertDrained(t, drainLane(t, ctx, s2, vshard, ptr, LaneNormal), items)
		})
	}
}

// the checkpoint after the one that was cut before the pop has the pop, so a
// crash after it does not bring the items back.
func TestCutCheckpointNextCheckpointKeepsPop(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(223))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	const vshard VShardID = 1
	ptr := PointerHashFromUint64(9)

	s1 := openCutTestStore(t, fs, clk, 1<<30)
	appendCkptItems(t, ctx, s1, vshard, ptr, 3)
	w, err := s1.CutCheckpoint(vshard, CheckpointData{
		CheckpointLSN:      3,
		PersistedCommitLSN: 3,
		Payload:            []byte("c2"),
	})
	if err != nil {
		t.Fatalf("CutCheckpoint C2: %v", err)
	}
	drainLane(t, ctx, s1, vshard, ptr, LaneNormal)
	if err := w.Write(ctx); err != nil {
		t.Fatalf("Write C2: %v", err)
	}
	if err := w.Commit(); err != nil {
		t.Fatalf("Commit C2: %v", err)
	}
	w.Recycle()
	if err := s1.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      4,
		PersistedCommitLSN: 4,
		Payload:            []byte("c3"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint C3: %v", err)
	}

	fs.Crash(sim.PowerLossDropAll)
	s2 := openCutTestStore(t, fs, clk, 1<<30)
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := s2.PruneToCheckpoint(ctx, vshard); err != nil {
		t.Fatalf("PruneToCheckpoint: %v", err)
	}
	if got := drainLane(t, ctx, s2, vshard, ptr, LaneNormal); len(got) != 0 {
		t.Fatalf("after C3: got %d items back, want 0", len(got))
	}
}

// a reset after the cut means the cut describes state that is gone.  the
// write must write nothing.
func TestCutCheckpointWriteAfterResetWritesNothing(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(227))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	const vshard VShardID = 1
	ptr := PointerHashFromUint64(11)

	s := openCutTestStore(t, fs, clk, 1<<30)
	appendCkptItems(t, ctx, s, vshard, ptr, 2)
	w, err := s.CutCheckpoint(vshard, CheckpointData{
		CheckpointLSN:      2,
		PersistedCommitLSN: 2,
		Payload:            []byte("c2"),
	})
	if err != nil {
		t.Fatalf("CutCheckpoint C2: %v", err)
	}
	if err := s.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := w.Write(ctx); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("Write after reset = %v, want ErrNeedsCatchup", err)
	}
	ck, ok := s.LatestCheckpoint(vshard)
	if !ok || string(ck.Payload) != "c1" {
		t.Fatalf("latest checkpoint = %q (ok=%v), want c1", ck.Payload, ok)
	}
}

// a reset between the write and the commit means the cut describes state that
// is gone.  the commit must change nothing.
func TestCutCheckpointCommitAfterResetChangesNothing(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(229))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	const vshard VShardID = 1
	ptr := PointerHashFromUint64(13)

	s := openCutTestStore(t, fs, clk, 1<<30)
	appendCkptItems(t, ctx, s, vshard, ptr, 2)
	w, err := s.CutCheckpoint(vshard, CheckpointData{
		CheckpointLSN:      2,
		PersistedCommitLSN: 2,
		Payload:            []byte("c2"),
	})
	if err != nil {
		t.Fatalf("CutCheckpoint C2: %v", err)
	}
	if err := w.Write(ctx); err != nil {
		t.Fatalf("Write C2: %v", err)
	}
	s.mu.Lock()
	s.resetInMemoryLocked()
	s.mu.Unlock()
	if err := w.Commit(); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("Commit after reset = %v, want ErrNeedsCatchup", err)
	}
	if ck, ok := s.LatestCheckpoint(vshard); ok {
		t.Fatalf("latest checkpoint after reset = %q, want none", ck.Payload)
	}
}

// the footer is durable when Write returns, so a crash before the commit
// recovers from the new checkpoint.
func TestCutCheckpointCrashBeforeCommitRecoversWrite(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(233))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	const vshard VShardID = 1
	ptr := PointerHashFromUint64(17)

	s1 := openCutTestStore(t, fs, clk, 1<<30)
	items := appendCkptItems(t, ctx, s1, vshard, ptr, 3)
	w, err := s1.CutCheckpoint(vshard, CheckpointData{
		CheckpointLSN:      3,
		PersistedCommitLSN: 3,
		Payload:            []byte("c2"),
	})
	if err != nil {
		t.Fatalf("CutCheckpoint C2: %v", err)
	}
	if err := w.Write(ctx); err != nil {
		t.Fatalf("Write C2: %v", err)
	}
	if ck, _ := s1.LatestCheckpoint(vshard); string(ck.Payload) != "c1" {
		t.Fatalf("latest checkpoint before commit = %q, want c1", ck.Payload)
	}

	fs.Crash(sim.PowerLossDropAll)
	s2 := openCutTestStore(t, fs, clk, 1<<30)
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := s2.PruneToCheckpoint(ctx, vshard); err != nil {
		t.Fatalf("PruneToCheckpoint: %v", err)
	}
	if ck, _ := s2.LatestCheckpoint(vshard); string(ck.Payload) != "c2" {
		t.Fatalf("latest checkpoint after crash = %q, want c2", ck.Payload)
	}
	assertDrained(t, drainLane(t, ctx, s2, vshard, ptr, LaneNormal), items)
}

// a checkpoint cut first and committed last must not replace the later one.
func TestCutCheckpointCommitAfterLaterCheckpointIsSuperseded(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(241))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	const vshard VShardID = 1
	ptr := PointerHashFromUint64(17)

	s1 := openCutTestStore(t, fs, clk, 1<<30)
	items := appendCkptItems(t, ctx, s1, vshard, ptr, 3)
	cut := func(payload string) CheckpointWriter {
		w, err := s1.CutCheckpoint(vshard, CheckpointData{
			CheckpointLSN:      3,
			PersistedCommitLSN: 3,
			Payload:            []byte(payload),
		})
		if err != nil {
			t.Fatalf("CutCheckpoint %s: %v", payload, err)
		}
		return w
	}
	early := cut("early")
	late := cut("late")
	if err := late.Write(ctx); err != nil {
		t.Fatalf("Write late: %v", err)
	}
	if err := late.Commit(); err != nil {
		t.Fatalf("Commit late: %v", err)
	}
	late.Recycle()
	if err := early.Write(ctx); err != nil {
		t.Fatalf("Write early: %v", err)
	}
	if err := early.Commit(); !errors.Is(err, ErrCheckpointSuperseded) {
		t.Fatalf("Commit early = %v, want ErrCheckpointSuperseded", err)
	}
	early.Recycle()
	if ck, _ := s1.LatestCheckpoint(vshard); string(ck.Payload) != "late" {
		t.Fatalf("latest checkpoint = %q, want late", ck.Payload)
	}

	fs.Crash(sim.PowerLossDropAll)
	s2 := openCutTestStore(t, fs, clk, 1<<30)
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := s2.PruneToCheckpoint(ctx, vshard); err != nil {
		t.Fatalf("PruneToCheckpoint: %v", err)
	}
	if ck, _ := s2.LatestCheckpoint(vshard); string(ck.Payload) != "late" {
		t.Fatalf("latest checkpoint after crash = %q, want late", ck.Payload)
	}
	assertDrained(t, drainLane(t, ctx, s2, vshard, ptr, LaneNormal), items)
}
