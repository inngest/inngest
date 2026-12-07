package engine

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// TestDeleteColdRunReplayZeroColdReads verifies that deleting a TierCold run
// during WAL replay or follower ApplyReplicated performs zero cold Preads
// (global key metadata is already carried in RecDeleteRun).
func TestDeleteColdRunReplayZeroColdReads(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))

	// Part 1: Follower ApplyReplicated of RecDeleteRun on a TierCold run.
	primWALFS := sim.NewSimFS(sim.NewRand(7101))
	primColdFS := sim.NewSimFS(sim.NewRand(7102))
	follWALFS := sim.NewSimFS(sim.NewRand(7103))
	follColdFS := sim.NewSimFS(sim.NewRand(7104))

	prim, err := New(
		WithClock(clk),
		WithShardID(1),
		WithWALStore(primWALFS, wal.WithPerShardLSN(true)),
		WithColdStore(primColdFS, cold.WithSyncIO(true)),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	foll, err := New(
		WithClock(clk),
		WithShardID(1),
		WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
		WithColdStore(follColdFS, cold.WithSyncIO(true)),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	id := ulid.MustNew(uint64(clk.Now().UnixMilli()), bytes.NewReader([]byte("cold-del-replay0")))
	if _, err := prim.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:   id,
		Keys: statestore.RecordKeys{GlobalKey: &statestore.GlobalKeyRef{Namespace: "acct-1", Key: "gk-cold-del"}},
		Meta: statestore.RecordMeta{
			ID:   id,
			Body: []byte(`{"hello":"cold"}`),
		},
		Events: [][]byte{[]byte(`{"e":1}`)},
	}); err != nil {
		t.Fatalf("primary CreateRecord: %v", err)
	}
	createLSN := prim.DurableLSN()

	var createRecs []wal.Record
	if err := prim.wal.ReplayShard(1, 1, func(r wal.Record) error {
		createRecs = append(createRecs, cloneEngineWALRecord(r))
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard create: %v", err)
	}
	if err := foll.ApplyReplicated(createRecs); err != nil {
		t.Fatalf("follower ApplyReplicated create: %v", err)
	}
	if err := foll.FlushRun(id); err != nil {
		t.Fatalf("follower FlushRun: %v", err)
	}
	if ent, ok := foll.IndexLookup(id); !ok || ent.TierState() != TierCold {
		t.Fatalf("follower run tier = (%v, %d), want TierCold", ok, ent.TierState())
	}

	// Delete on primary and replicate RecDeleteRun to follower.
	if err := prim.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id}); err != nil {
		t.Fatalf("primary DeleteRecord: %v", err)
	}
	var delRecs []wal.Record
	if err := prim.wal.ReplayShard(1, createLSN+1, func(r wal.Record) error {
		delRecs = append(delRecs, cloneEngineWALRecord(r))
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard delete: %v", err)
	}
	if len(delRecs) == 0 {
		t.Fatal("expected RecDeleteRun in primary WAL")
	}

	preadBefore := foll.ColdStats().PreadCount
	if err := foll.ApplyReplicated(delRecs); err != nil {
		t.Fatalf("follower ApplyReplicated delete: %v", err)
	}
	preadAfter := foll.ColdStats().PreadCount
	if delta := preadAfter - preadBefore; delta != 0 {
		t.Fatalf("follower ApplyReplicated Delete on TierCold run performed %d cold Preads, want 0", delta)
	}
	if exists, err := foll.RecordExists(ctx, id); err != nil || exists {
		t.Fatalf("follower RecordExists = (%v, %v), want (false, nil)", exists, err)
	}
	recent := foll.ScanRecentDeletedTombstones(clk.Now().Add(-time.Minute))
	if len(recent) != 1 || recent[0].RunID != id || recent[0].GlobalKey.Key != "gk-cold-del" {
		t.Fatalf("follower ScanRecentDeletedTombstones = %+v, want global key gk-cold-del", recent)
	}

	// Part 2: WAL replay of RecDeleteRun on a TierCold run during crash recovery.
	recWALFS := sim.NewSimFS(sim.NewRand(7105))
	recColdFS := sim.NewSimFS(sim.NewRand(7106))
	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithWALStore(recWALFS, wal.WithPerShardLSN(true)),
		WithColdStore(recColdFS, cold.WithSyncIO(true)),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new rec engine: %v", err)
	}
	if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:   id,
		Keys: statestore.RecordKeys{GlobalKey: &statestore.GlobalKeyRef{Namespace: "acct-1", Key: "gk-cold-replay"}},
		Meta: statestore.RecordMeta{
			ID:   id,
			Body: []byte(`{"hello":"replay"}`),
		},
		Events: [][]byte{[]byte(`{"e":2}`)},
	}); err != nil {
		t.Fatalf("rec CreateRecord: %v", err)
	}
	if err := eng.FlushRun(id); err != nil {
		t.Fatalf("rec FlushRun: %v", err)
	}
	if err := eng.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id}); err != nil {
		t.Fatalf("rec DeleteRecord: %v", err)
	}
	// Crash both FSes before FlushTombstones so the run recovers as TierCold and
	// WAL replay must apply RecDeleteRun against the TierCold entry.
	recColdFS.Crash(sim.PowerLossDropAll)
	recWALFS.Crash(sim.PowerLossDropAll)
	eng.AbandonAfterCrash()

	// Measure baseline PreadCount of cold.Recover alone (without WAL replay).
	cStore, err := cold.Open(recColdFS, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("cold.Open: %v", err)
	}
	recState, err := cStore.Recover()
	if err != nil {
		_ = cStore.Close()
		t.Fatalf("cold.Recover: %v", err)
	}
	coldRecoverPreads := cStore.Stats().PreadCount
	_ = cStore.Close()
	if _, liveInCold := recState.LiveRuns[id]; !liveInCold {
		t.Fatalf("expected run %s to still be live in cold before WAL replay", id)
	}

	// Reopen full engine (cold.Recover + WAL replay of RecDeleteRun).
	eng2, err := New(
		WithClock(clk),
		WithShardID(1),
		WithWALStore(recWALFS, wal.WithPerShardLSN(true)),
		WithColdStore(recColdFS, cold.WithSyncIO(true)),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("reopen rec engine: %v", err)
	}
	defer func() { _ = eng2.Close() }()
	if delta := eng2.ColdStats().PreadCount - coldRecoverPreads; delta != 0 {
		t.Fatalf("WAL replay Delete on TierCold run performed %d extra cold Preads (total=%d, coldRecover=%d), want 0",
			delta, eng2.ColdStats().PreadCount, coldRecoverPreads)
	}
	if exists, err := eng2.RecordExists(ctx, id); err != nil || exists {
		t.Fatalf("reopened RecordExists = (%v, %v), want (false, nil)", exists, err)
	}
	recent2 := eng2.ScanRecentDeletedTombstones(clk.Now().Add(-time.Minute))
	if len(recent2) != 1 || recent2[0].GlobalKey.Key != "gk-cold-replay" {
		t.Fatalf("reopened ScanRecentDeletedTombstones = %+v, want gk-cold-replay", recent2)
	}
}

// TestSharedWALQuietPinningShardBoundedGrowth verifies that a quiet shard with
// a single continuously-touched run in the oldest WAL segment still flushes
// that pinning run when the shared node WAL exceeds budget, allowing old WAL
// segments to reclaim so node WAL disk usage stays bounded.
func TestSharedWALQuietPinningShardBoundedGrowth(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(7201))
	coldFS1 := sim.NewSimFS(sim.NewRand(7202))
	coldFS2 := sim.NewSimFS(sim.NewRand(7203))

	const segBytes = int64(32 << 10)
	const budget = int64(128 << 10)

	sharedW, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(segBytes),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = sharedW.Close() }()
	coord := wal.NewNodeWALCoordinator(sharedW, clk)

	eng1, err := New(
		WithClock(clk),
		WithShardID(1),
		WithSharedWAL(coord),
		WithColdStore(coldFS1, cold.WithSyncIO(true)),
		WithArenaBytes(8<<20),
		WithMaxRuns(512),
		WithFlushAge(time.Hour),
		WithWALCheckpointBudget(budget),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new eng1: %v", err)
	}
	defer func() { _ = eng1.Close() }()

	eng2, err := New(
		WithClock(clk),
		WithShardID(2),
		WithSharedWAL(coord),
		WithColdStore(coldFS2, cold.WithSyncIO(true)),
		WithArenaBytes(8<<20),
		WithMaxRuns(512),
		WithFlushAge(time.Hour),
		WithWALCheckpointBudget(budget),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new eng2: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	// Quiet Shard 2 creates a single small run in segment 1 and keeps saving
	// steps to it so FlushAgedRuns will never age it out.
	r2 := ulid.MustNew(uint64(clk.Now().UnixMilli()), bytes.NewReader([]byte("s2-quiet-pin-001")))
	if _, err := eng2.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     r2,
		Meta:   statestore.RecordMeta{ID: r2, Body: []byte(`{"shard":2}`)},
		Events: [][]byte{[]byte(`{"e":"quiet"}`)},
	}); err != nil {
		t.Fatalf("eng2 CreateRecord: %v", err)
	}

	blob := bytes.Repeat([]byte("B"), 14<<10)
	var maxDiskBytes int64
	quietFlushes := 0
	for round := 0; round < 12; round++ {
		// Continuously touch r2 so it stays hot/fresh.
		clk.Advance(time.Second)
		if _, err := eng2.AppendItem(ctx, statestore.AppendItemReq{
			ID:     r2,
			ItemID: fmt.Sprintf("step-%d", round),
			Data:   []byte(`{"ok":true}`),
		}); err != nil {
			t.Fatalf("eng2 AppendItem round %d: %v", round, err)
		}

		// Busy Shard 1 writes ~112 KiB per round (~1.3 MiB total = >10x budget).
		for j := 0; j < 8; j++ {
			id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(round*100+j+1), bytes.NewReader([]byte(fmt.Sprintf("s1-r%02d-j%02d-0000", round, j))))
			if _, err := eng1.CreateRecord(ctx, statestore.CreateRecordReq{
				ID:     id,
				Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{"shard":1}`)},
				Events: [][]byte{blob},
			}); err != nil {
				t.Fatalf("eng1 CreateRecord r=%d j=%d: %v", round, j, err)
			}
		}

		if _, err := eng1.FlushForWALBudget(); err != nil {
			t.Fatalf("eng1.FlushForWALBudget round %d: %v", round, err)
		}
		if n, err := eng2.FlushForWALBudget(); err != nil {
			t.Fatalf("eng2.FlushForWALBudget round %d: %v", round, err)
		} else {
			quietFlushes += n
		}
		if _, err := eng1.ReclaimWAL(0); err != nil {
			t.Fatalf("eng1.ReclaimWAL round %d: %v", round, err)
		}
		if _, err := eng2.ReclaimWAL(0); err != nil {
			t.Fatalf("eng2.ReclaimWAL round %d: %v", round, err)
		}
		if _, err := coord.Reclaim(0); err != nil {
			t.Fatalf("coord.Reclaim round %d: %v", round, err)
		}

		if cur := sharedW.Stats().CurrentDiskBytes; cur > maxDiskBytes {
			maxDiskBytes = cur
		}
	}

	wst := sharedW.Stats()
	if quietFlushes == 0 {
		t.Fatal("expected quiet pinning Shard 2 to flush its pinning run to unblock shared WAL reclaim")
	}
	if wst.ReclaimedSegments == 0 {
		t.Fatal("expected shared WAL to reclaim sealed segments")
	}
	// Shared WAL must stay bounded near budget (<= 2x budget after each pass),
	// never growing linearly to 10x+ budget.
	if maxDiskBytes > 2*budget {
		t.Fatalf("shared WAL grew to %d bytes (> 2x budget %d); quiet shard pinned WAL", maxDiskBytes, 2*budget)
	}
}

// TestSharedWALNonPinningShardDoesNotFlushEarly verifies that when Busy Shard 1
// pushes the shared WAL over budget across old sealed segments, Quiet Shard 2
// whose unflushed hot runs only live in recent tail segments within budget
// does NOT flush early (ShardExcessSealedMaxLSN == 0), while per-shard
// ShardRetainedBytes stays isolated across WAL reopen.
func TestSharedWALNonPinningShardDoesNotFlushEarly(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(7211))
	coldFS1 := sim.NewSimFS(sim.NewRand(7212))
	coldFS2 := sim.NewSimFS(sim.NewRand(7213))

	const segBytes = int64(32 << 10)
	const budget = int64(128 << 10)

	sharedW, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(segBytes),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	coord := wal.NewNodeWALCoordinator(sharedW, clk)

	eng1, err := New(
		WithClock(clk),
		WithShardID(1),
		WithSharedWAL(coord),
		WithColdStore(coldFS1, cold.WithSyncIO(true)),
		WithArenaBytes(8<<20),
		WithMaxRuns(512),
		WithFlushAge(time.Hour),
		WithWALCheckpointBudget(budget),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new eng1: %v", err)
	}
	eng2, err := New(
		WithClock(clk),
		WithShardID(2),
		WithSharedWAL(coord),
		WithColdStore(coldFS2, cold.WithSyncIO(true)),
		WithArenaBytes(8<<20),
		WithMaxRuns(512),
		WithFlushAge(time.Hour),
		WithWALCheckpointBudget(budget),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new eng2: %v", err)
	}

	// Write > 2x budget (~280 KiB) on Shard 1 across old sealed segments first.
	blob := bytes.Repeat([]byte("B"), 14<<10)
	for i := 0; i < 20; i++ {
		id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(i+1), bytes.NewReader([]byte(fmt.Sprintf("s1-heavy-%07d", i))))
		if _, err := eng1.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:     id,
			Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{"shard":1}`)},
			Events: [][]byte{blob},
		}); err != nil {
			t.Fatalf("eng1 CreateRecord %d: %v", i, err)
		}
	}

	// Now write a small hot run on Shard 2 (~2 KiB) in the newest tail segment
	// (within budget of the WAL head) and seal it so Shard 2 even has a sealed
	// segment, just not an excess one.
	r2 := ulid.MustNew(uint64(clk.Now().UnixMilli())+500, bytes.NewReader([]byte("s2-tail-run-0001")))
	if _, err := eng2.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     r2,
		Meta:   statestore.RecordMeta{ID: r2, Body: []byte(`{"shard":2}`)},
		Events: [][]byte{bytes.Repeat([]byte("q"), 2<<10)},
	}); err != nil {
		t.Fatalf("eng2 CreateRecord: %v", err)
	}
	if err := sharedW.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}

	wst := sharedW.Stats()
	if wst.CurrentDiskBytes <= budget {
		t.Fatalf("whole WAL CurrentDiskBytes=%d, want > budget %d", wst.CurrentDiskBytes, budget)
	}
	if sharedW.ShardSealedMaxLSN(2) == 0 {
		t.Fatal("expected Shard 2 to have a record in a sealed tail segment")
	}
	if got := sharedW.ShardExcessSealedMaxLSN(2, budget); got != 0 {
		t.Fatalf("ShardExcessSealedMaxLSN(2, budget) = %d, want 0 (Shard 2 is only in tail within budget)", got)
	}
	if got := sharedW.ShardExcessSealedMaxLSN(1, budget); got == 0 {
		t.Fatal("expected ShardExcessSealedMaxLSN(1, budget) > 0")
	}

	// Non-pinning Shard 2 must NOT flush its hot run early despite whole-node WAL >> budget.
	if flushed, err := eng2.FlushForWALBudget(); err != nil || flushed != 0 {
		t.Fatalf("eng2.FlushForWALBudget() = (%d, %v), want (0, nil)", flushed, err)
	}
	if ent, ok := eng2.IndexLookup(r2); !ok || ent.TierState() != TierHot {
		t.Fatalf("Shard 2 run should stay TierHot, found=%v tier=%d", ok, ent.TierState())
	}

	// Reopen WAL and verify per-shard retained bytes remain isolated across restart.
	_ = eng1.Close()
	_ = eng2.Close()
	_ = sharedW.Close()

	reopened, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(segBytes))
	if err != nil {
		t.Fatalf("reopen WAL: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if reopened.ShardRetainedBytes(1) <= budget {
		t.Fatalf("after reopen ShardRetainedBytes(1) = %d, want > %d", reopened.ShardRetainedBytes(1), budget)
	}
	if reopened.ShardRetainedBytes(2) >= budget/2 {
		t.Fatalf("after reopen ShardRetainedBytes(2) = %d, want << budget %d", reopened.ShardRetainedBytes(2), budget)
	}
}

// TestRecentDeleteRingWrapAndKeylessSkip verifies keyless deletes bypass the
// recent-delete ring, global-key deletes wrap around in O(1), and the newest
// maxRecentDeletedTombstones entries are retained in chronological order.
func TestRecentDeleteRingWrapAndKeylessSkip(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	eng, err := New(WithClock(clk), WithShardID(1), WithArenaBytes(4<<20), WithMaxRuns(128), WithKeyTTL(time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Keyless delete must not allocate or populate the ring.
	id0 := ulid.MustNew(uint64(clk.Now().UnixMilli()), bytes.NewReader([]byte("keyless-del-0001")))
	eng.recordRecentDeletedTombstone(DeletedTombstoneInfo{
		RunID:       id0,
		DeletedAtMS: clk.Now().UnixMilli(),
	})
	if got := eng.ScanRecentDeletedTombstones(clk.Now().Add(-time.Minute)); len(got) != 0 {
		t.Fatalf("expected 0 entries after keyless delete, got %d", len(got))
	}
	if eng.recentDeletes.buf != nil {
		t.Fatal("expected recentDeletes ring buffer to stay nil until first global-key delete")
	}

	// Push maxRecentDeletedTombstones + 100 entries and verify exact wraparound.
	const extra = 100
	total := maxRecentDeletedTombstones + extra
	baseMS := clk.Now().UnixMilli()
	var lastID ulid.ULID
	for i := 0; i < total; i++ {
		rid := ulid.MustNew(uint64(baseMS+int64(i)), bytes.NewReader([]byte(fmt.Sprintf("ring-%011d", i))))
		lastID = rid
		eng.recordRecentDeletedTombstone(DeletedTombstoneInfo{
			RunID:       rid,
			GlobalKey:   statestore.GlobalKeyRef{Namespace: "ns", Key: fmt.Sprintf("k-%d", i)},
			DeletedAtMS: baseMS + int64(i),
		})
	}

	all := eng.ScanRecentDeletedTombstones(time.UnixMilli(baseMS))
	if len(all) != maxRecentDeletedTombstones {
		t.Fatalf("ScanRecentDeletedTombstones len = %d, want %d", len(all), maxRecentDeletedTombstones)
	}
	if all[0].GlobalKey.Key != fmt.Sprintf("k-%d", extra) {
		t.Fatalf("oldest retained key = %q, want k-%d", all[0].GlobalKey.Key, extra)
	}
	if all[len(all)-1].GlobalKey.Key != fmt.Sprintf("k-%d", total-1) {
		t.Fatalf("newest retained key = %q, want k-%d", all[len(all)-1].GlobalKey.Key, total-1)
	}
	if found, ok := eng.recentDeletedTombstone(lastID); !ok || found.GlobalKey.Key != fmt.Sprintf("k-%d", total-1) {
		t.Fatalf("recentDeletedTombstone(lastID) = (%+v, %v), want k-%d", found, ok, total-1)
	}
}

// TestApplyReplicatedBufferDoesNotAliasCallerPayload verifies that buffered
// uncommitted records in ApplyReplicatedWithCommit own their decoded payloads
// even if the caller mutates the input wal.Record.Payload bytes immediately
// after ApplyReplicatedWithCommit returns.
func TestApplyReplicatedBufferDoesNotAliasCallerPayload(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	primWALFS := sim.NewSimFS(sim.NewRand(7301))
	follWALFS := sim.NewSimFS(sim.NewRand(7302))

	prim, err := New(
		WithClock(clk),
		WithShardID(1),
		WithWALStore(primWALFS, wal.WithPerShardLSN(true)),
		WithArenaBytes(4<<20),
		WithMaxRuns(128),
		WithKeyTTL(time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	foll, err := New(
		WithClock(clk),
		WithShardID(1),
		WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
		WithArenaBytes(4<<20),
		WithMaxRuns(128),
		WithKeyTTL(time.Hour),
	)
	if err != nil {
		t.Fatalf("new follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	id := ulid.MustNew(uint64(clk.Now().UnixMilli()), bytes.NewReader([]byte("alias-check-0001")))
	wantStep := []byte(`{"step":"must-stay-intact"}`)
	if _, err := prim.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     id,
		Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{"body":"intact"}`)},
		Events: [][]byte{[]byte(`{"ev":1}`)},
	}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if _, err := prim.AppendItem(ctx, statestore.AppendItemReq{
		ID:     id,
		ItemID: "step-1",
		Data:   wantStep,
	}); err != nil {
		t.Fatalf("AppendItem: %v", err)
	}

	var recs []wal.Record
	if err := prim.wal.ReplayShard(1, 1, func(r wal.Record) error {
		recs = append(recs, cloneEngineWALRecord(r))
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}

	// Replicate with leaderCommittedLSN=0 so all records remain buffered.
	if err := foll.ApplyReplicatedWithCommit(recs, 0); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(0): %v", err)
	}
	// Clobber caller's input buffers to catch any borrowed slice aliasing.
	for i := range recs {
		for j := range recs[i].Payload {
			recs[i].Payload[j] = 0xFF
		}
	}
	// Now advance leaderCommittedLSN to drain and apply buffered records.
	if err := foll.ApplyReplicatedWithCommit(nil, recs[len(recs)-1].LSN); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(drain): %v", err)
	}

	sec, err := foll.LoadSections(ctx, id, statestore.SectionItems)
	if err != nil {
		t.Fatalf("LoadSections: %v", err)
	}
	if len(sec.Items) != 1 || !bytes.Equal(sec.Items["step-1"], wantStep) {
		t.Fatalf("follower step data = %q, want %q", sec.Items["step-1"], wantStep)
	}
}

// BenchmarkEngineDeleteParallel benchmarks GOMAXPROCS parallel DeleteRecord
// calls on keyless runs (setup excluded from timed work) to verify elimination
// of global recentDelMu and shared atomic contention.
func BenchmarkEngineDeleteParallel(b *testing.B) {
	eng, clock := makeParallelBenchEngine(b)
	ctx := context.Background()
	evt := [][]byte{[]byte(`{"name":"bench/del"}`)}
	workers := runtime.GOMAXPROCS(0)
	const perWorker = 512
	batchSize := workers * perWorker
	ids := make([]ulid.ULID, batchSize)

	rng := sim.NewRand(7401)
	acct, fn := rng.NewUUID(), rng.NewUUID()

	refill := func() {
		clock.ms.Add(int64(testDefaultKeyTTL/time.Millisecond) + 1000)
		ts := uint64(clock.NowMS())
		for i := range ids {
			id := rng.NewULID(ts)
			ids[i] = id
			if _, err := eng.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evt)); err != nil {
				b.Fatalf("refill Create: %v", err)
			}
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	var totalDeletes int64
	for remaining := b.N; remaining > 0; {
		b.StopTimer()
		refill()
		b.StartTimer()

		n := min(remaining, batchSize)
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			start := (w * n) / workers
			end := ((w + 1) * n) / workers
			go func(slice []ulid.ULID) {
				defer wg.Done()
				for _, id := range slice {
					if err := engDelete(ctx, eng, id); err != nil {
						b.Errorf("Delete: %v", err)
						return
					}
				}
			}(ids[start:end])
		}
		wg.Wait()
		totalDeletes += int64(n)
		remaining -= n
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(max(totalDeletes, 1)), "ns/del")
}
