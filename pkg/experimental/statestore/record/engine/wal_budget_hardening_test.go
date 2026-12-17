package engine

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// TestFlushForWALBudgetPinAwareClampsAndSkips verifies that while a catchup
// snapshot holds PinWAL(minPin), FlushForWALBudget clamps its cutoff to
// minPin-1 so it flushes runs below the pin without wasting cold I/O on runs
// at or above the pin, and skips scanning once CheckpointLSN reaches minPin-1.
func TestFlushForWALBudgetPinAwareClampsAndSkips(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 16, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(8101))
	coldFS := sim.NewSimFS(sim.NewRand(8102))

	const budget = 32 << 10
	eng, err := New(
		WithClock(clk),
		WithWALStore(walFS, wal.WithSegmentBytes(16<<10), wal.WithLZ4(false)),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithFlushAge(10*time.Minute),
		WithWALCheckpointBudget(budget),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	blob := bytes.Repeat([]byte("a"), 3000)
	mkRun := func(seq int) ulid.ULID {
		id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(seq), bytes.NewReader([]byte(fmt.Sprintf("pin-aware-%06d", seq))))
		if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"k":"v"}`)},
			Events: [][]byte{blob},
		}); err != nil {
			t.Fatalf("CreateRecord(%d): %v", seq, err)
		}
		return id
	}

	// Create 8 runs before the pin point.
	beforePin := make([]ulid.ULID, 8)
	for i := range beforePin {
		beforePin[i] = mkRun(i + 1)
	}
	pinSnapLSN := eng.Runtime().DurableLSN()
	if pinSnapLSN == 0 {
		t.Fatal("expected DurableLSN > 0 before pin")
	}

	// Pin WAL at pinSnapLSN+1 (matching PinCatchupSnapshotUpTo semantics).
	unpin := eng.Runtime().PinWAL(pinSnapLSN + 1)
	defer unpin()

	// Create 20 more runs after the pin so WAL grows well past budget across
	// multiple sealed segments.
	afterPin := make([]ulid.ULID, 20)
	for i := range afterPin {
		afterPin[i] = mkRun(100 + i)
	}
	if err := eng.Runtime().WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if wst := eng.WALStats(); wst.CurrentDiskBytes <= budget || wst.SealedSegments < 2 {
		t.Fatalf("expected WAL > budget with >=2 sealed segments, got disk=%d sealed=%d", wst.CurrentDiskBytes, wst.SealedSegments)
	}

	// FlushForWALBudget must flush ONLY the runs <= pinSnapLSN and leave every
	// post-pin run hot (never wasting cold I/O above an active catchup pin).
	flushed, err := eng.FlushForWALBudget()
	if err != nil {
		t.Fatalf("FlushForWALBudget(pinned): %v", err)
	}
	if flushed != len(beforePin) {
		t.Fatalf("FlushForWALBudget(pinned) flushed %d, want %d (only pre-pin runs)", flushed, len(beforePin))
	}
	for i, id := range beforePin {
		if ent, ok := eng.IndexLookup(id); !ok || ent.TierState() != TierCold {
			t.Fatalf("pre-pin run %d tier=%d ok=%v, want TierCold", i, ent.TierState(), ok)
		}
	}
	for i, id := range afterPin {
		if ent, ok := eng.IndexLookup(id); !ok || ent.TierState() != TierHot {
			t.Fatalf("post-pin run %d tier=%d ok=%v, want TierHot while pinned", i, ent.TierState(), ok)
		}
	}

	// Advance checkpoint to pinSnapLSN; subsequent FlushForWALBudget calls
	// while still pinned must exit immediately with 0 flushes and 0 cold syncs.
	if _, err := eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL(pinned): %v", err)
	}
	if got := eng.Runtime().CheckpointLSN(); got != pinSnapLSN {
		t.Fatalf("CheckpointLSN = %d, want %d", got, pinSnapLSN)
	}
	syncsBefore := coldFS.Stats().FdatasyncCount
	if n, err := eng.FlushForWALBudget(); err != nil || n != 0 {
		t.Fatalf("second FlushForWALBudget(pinned) = (%d, %v), want (0, nil)", n, err)
	}
	if syncs := coldFS.Stats().FdatasyncCount - syncsBefore; syncs != 0 {
		t.Fatalf("pinned no-op FlushForWALBudget issued %d cold syncs, want 0", syncs)
	}

	// Release the pin -> FlushForWALBudget now flushes post-pin excess runs and
	// ReclaimWAL reclaims the sealed segments.
	unpin()
	flushedAfter, err := eng.FlushForWALBudget()
	if err != nil || flushedAfter == 0 {
		t.Fatalf("FlushForWALBudget(unpinned) = (%d, %v), want (>0, nil)", flushedAfter, err)
	}
	reclaimed, err := eng.ReclaimWAL(0)
	if err != nil || reclaimed == 0 {
		t.Fatalf("ReclaimWAL(unpinned) = (%d, %v), want (>0, nil)", reclaimed, err)
	}
}

// TestFlushForWALBudgetBoundedSlicesAndIncrementalCheckpoint verifies that
// incremental WAL-budget flushing splits > walBudgetSliceRuns candidates into
// bounded lifecycleMu slices and advances CheckpointLSN + invokes
// WithOnWALCheckpointAdvance incrementally after each slice.
func TestFlushForWALBudgetBoundedSlicesAndIncrementalCheckpoint(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 16, 5, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(8103))
	coldFS := sim.NewSimFS(sim.NewRand(8104))

	var advanceCount atomic.Int64
	const totalRuns = walBudgetSliceRuns*2 + 40 // 552 runs -> 3 slices
	eng, err := New(
		WithClock(clk),
		WithWALStore(walFS, wal.WithSegmentBytes(32<<10), wal.WithLZ4(false)),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithFlushAge(10*time.Minute),
		WithWALCheckpointBudget(16<<10),
		WithOnWALCheckpointAdvance(func() {
			advanceCount.Add(1)
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	blob := bytes.Repeat([]byte("b"), 512)
	for i := 0; i < totalRuns; i++ {
		id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(i), bytes.NewReader([]byte(fmt.Sprintf("slice-%010d", i))))
		if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"s":1}`)},
			Events: [][]byte{blob},
		}); err != nil {
			t.Fatalf("CreateRecord(%d): %v", i, err)
		}
	}
	if err := eng.Runtime().WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}

	flushed, err := eng.flushForWALBudget(0, true)
	if err != nil {
		t.Fatalf("flushForWALBudget(incremental): %v", err)
	}
	if flushed <= walBudgetSliceRuns {
		t.Fatalf("expected > %d flushed runs across multiple slices, got %d", walBudgetSliceRuns, flushed)
	}
	if adv := advanceCount.Load(); adv < 2 {
		t.Fatalf("expected incremental checkpoint advance callbacks >= 2, got %d", adv)
	}
	if ckpt := eng.Runtime().CheckpointLSN(); ckpt == 0 {
		t.Fatal("expected CheckpointLSN > 0 after incremental flush")
	}
}

// TestSetWALCheckpointBudgetDynamicAndKick verifies dynamic budget updates,
// HasCustomWALCheckpointBudget, and that KickWALBudgetFlush wakes the
// maintenance loop immediately without waiting for maintInterval.
func TestSetWALCheckpointBudgetDynamicAndKick(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 16, 10, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(8105))
	coldFS := sim.NewSimFS(sim.NewRand(8106))

	advancedCh := make(chan struct{}, 4)
	eng, err := New(
		WithClock(clk),
		WithWALStore(walFS, wal.WithSegmentBytes(16<<10), wal.WithLZ4(false)),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithFlushAge(10*time.Minute),
		WithBackgroundMaintenance(time.Hour), // periodic tick will NOT fire
		WithOnWALCheckpointAdvance(func() {
			select {
			case advancedCh <- struct{}{}:
			default:
			}
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if eng.HasCustomWALCheckpointBudget() {
		t.Fatal("expected HasCustomWALCheckpointBudget() == false for default budget")
	}
	if got := eng.WALCheckpointBudget(); got != DefaultWALCheckpointBudget {
		t.Fatalf("WALCheckpointBudget() = %d, want %d", got, DefaultWALCheckpointBudget)
	}

	eng.SetWALCheckpointBudget(16 << 10)
	if got := eng.WALCheckpointBudget(); got != 16<<10 {
		t.Fatalf("WALCheckpointBudget() after Set = %d, want %d", got, 16<<10)
	}

	blob := bytes.Repeat([]byte("c"), 3000)
	for i := 0; i < 16; i++ {
		id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(i), bytes.NewReader([]byte(fmt.Sprintf("kick-%011d", i))))
		if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"k":1}`)},
			Events: [][]byte{blob},
		}); err != nil {
			t.Fatalf("CreateRecord(%d): %v", i, err)
		}
	}
	if err := eng.Runtime().WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if ckpt := eng.Runtime().CheckpointLSN(); ckpt != 0 {
		t.Fatalf("precondition: CheckpointLSN = %d, want 0", ckpt)
	}

	// KickWALBudgetFlush must wake maintenanceLoop immediately even though
	// maintInterval is 1 hour on SimClock (never advanced).
	eng.KickWALBudgetFlush()

	select {
	case <-advancedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for KickWALBudgetFlush to advance WAL checkpoint")
	}
	if ckpt := eng.Runtime().CheckpointLSN(); ckpt == 0 {
		t.Fatal("expected CheckpointLSN > 0 after KickWALBudgetFlush")
	}
}

// slowSyncColdFS wraps a FileStore and advances a SimClock on every Fdatasync
// to simulate slow synchronous cold flushes deterministically.
type slowSyncColdFS struct {
	sys.FileStore
	clk   *sim.SimClock
	delay time.Duration
}

func (f *slowSyncColdFS) Open(name string) (sys.File, error) {
	inner, err := f.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &slowSyncColdFile{File: inner, clk: f.clk, delay: f.delay}, nil
}

type slowSyncColdFile struct {
	sys.File
	clk   *sim.SimClock
	delay time.Duration
}

func (f *slowSyncColdFile) Fdatasync() error {
	if err := f.File.Fdatasync(); err != nil {
		return err
	}
	if f.delay > 0 {
		f.clk.Advance(f.delay)
	}
	return nil
}

// TestFlushForWALBudgetEnforcesTimeBudgetBetweenColdChunks verifies that
// flushForWALBudget checks timeBudget between individual cold-write chunks
// inside a single slice (not only between 256-run slices) so slow cold syncs
// cannot overrun the 2s budget for many seconds while holding lifecycleMu.
func TestFlushForWALBudgetEnforcesTimeBudgetBetweenColdChunks(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 16, 45, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(8111))
	baseColdFS := sim.NewSimFS(sim.NewRand(8112))
	coldFS := &slowSyncColdFS{FileStore: baseColdFS, clk: clk, delay: 500 * time.Millisecond}

	eng, err := New(
		WithClock(clk),
		WithWALStore(walFS, wal.WithSegmentBytes(64<<10), wal.WithLZ4(false)),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithFlushAge(10*time.Minute),
		WithWALCheckpointBudget(32<<10),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// 64 runs (< walBudgetSliceRuns = 256) with 128 KiB events each = ~8 MiB =
	// 8 x 1 MiB cold chunks. Without chunk-level deadline checks, all 8 chunks
	// would run in a single slice (~4.5s+ of simulated sync time).
	blob := bytes.Repeat([]byte("z"), 128<<10)
	for i := 0; i < 64; i++ {
		id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(i), bytes.NewReader([]byte(fmt.Sprintf("budget-t-%07d", i))))
		if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"t":1}`)},
			Events: [][]byte{blob},
		}); err != nil {
			t.Fatalf("CreateRecord(%d): %v", i, err)
		}
	}
	if err := eng.Runtime().WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}

	start := clk.MonoNow()
	flushed, err := eng.flushForWALBudget(2*time.Second, true)
	elapsed := clk.MonoNow() - start
	if err != nil {
		t.Fatalf("flushForWALBudget: %v", err)
	}
	if flushed == 0 || flushed >= 64 {
		t.Fatalf("expected partial progress bounded by 2s chunk deadline (0 < flushed < 64), got %d (elapsed=%v)", flushed, elapsed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("flushForWALBudget(2s) took %v, want <= 3s", elapsed)
	}
}

// TestFlushForWALBudgetZeroCandsAdvancesCheckpoint verifies that when all runs
// <= cutoffLSN are already flushed/deleted (len(cands) == 0), incremental
// flushForWALBudget still advances CheckpointLSN and fires onWALCheckpointAdvance.
func TestFlushForWALBudgetZeroCandsAdvancesCheckpoint(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 16, 50, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(8113))
	coldFS := sim.NewSimFS(sim.NewRand(8114))

	var advanced atomic.Int64
	eng, err := New(
		WithClock(clk),
		WithWALStore(walFS, wal.WithSegmentBytes(16<<10), wal.WithLZ4(false)),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithFlushAge(10*time.Minute),
		WithWALCheckpointBudget(16<<10),
		WithOnWALCheckpointAdvance(func() { advanced.Add(1) }),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	blob := bytes.Repeat([]byte("q"), 3000)
	for i := 0; i < 16; i++ {
		id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(i), bytes.NewReader([]byte(fmt.Sprintf("zeroc-%010d", i))))
		if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"q":1}`)},
			Events: [][]byte{blob},
		}); err != nil {
			t.Fatalf("CreateRecord(%d): %v", i, err)
		}
		// Flush directly without advancing WAL checkpoint.
		if err := eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun(%d): %v", i, err)
		}
	}
	if err := eng.Runtime().WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if eng.Runtime().CheckpointLSN() != 0 {
		t.Fatalf("precondition: CheckpointLSN=%d, want 0", eng.Runtime().CheckpointLSN())
	}

	flushed, err := eng.flushForWALBudget(2*time.Second, true)
	if err != nil {
		t.Fatalf("flushForWALBudget: %v", err)
	}
	if flushed != 0 {
		t.Fatalf("flushed=%d, want 0 (already cold)", flushed)
	}
	if eng.Runtime().CheckpointLSN() == 0 {
		t.Fatal("expected CheckpointLSN > 0 even when len(cands) == 0")
	}
	if advanced.Load() == 0 {
		t.Fatal("expected onWALCheckpointAdvance callback to fire")
	}
}
