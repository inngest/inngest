package engine

import (
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// countWALRecords returns the records of the engine shard in the WAL and the
// records at or above from.
func countWALRecords(t *testing.T, eng *Engine, from uint64) (all, above int64) {
	t.Helper()
	if err := eng.rt.WAL().ReplayShard(eng.shardID, 0, func(r wal.Record) error {
		all++
		if r.LSN >= from {
			above++
		}
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	return all, above
}

// TestReplayStartsAtCheckpoint keeps every WAL segment for followers and
// reopens.  recovery must apply only the records at or above the checkpoint
// that ReclaimWAL wrote.  the kept segments contain the full history of every
// cold run, and replaying them makes startup scale with the kept WAL.
func TestReplayStartsAtCheckpoint(t *testing.T) {
	h := newCrashEnv(t, 7301)
	h.opts = []Option{
		WithWALStore(h.walFS, wal.WithSegmentBytes(16<<10)),
	}
	h.open()

	ids := make([]ulid.ULID, 60)
	for i := range ids {
		ids[i] = h.newID()
		h.create(ids[i], "", makeIncompressibleJSONString(h.rng, 2<<10))
	}
	for _, id := range ids {
		if err := h.eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
	}
	for _, id := range ids[:30] {
		if err := engDelete(h.ctx, h.eng, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	if err := h.eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if err := h.eng.rt.WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if _, err := h.eng.ReclaimWAL(1 << 40); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	hot := make([]ulid.ULID, 5)
	for i := range hot {
		hot[i] = h.newID()
		h.create(hot[i], "", []byte(`"hot"`))
	}

	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()

	ckpt := h.eng.rt.WAL().Checkpoint(h.eng.shardID)
	if ckpt == 0 || h.eng.rt.WAL().OldestRetainedLSN() >= ckpt {
		t.Fatalf("checkpoint %d, oldest retained LSN %d: want kept records below the checkpoint",
			ckpt, h.eng.rt.WAL().OldestRetainedLSN())
	}
	all, above := countWALRecords(t, h.eng, ckpt)
	if got := h.eng.recovery.walRecords; got != above {
		t.Fatalf("replay applied %d records, want the %d at or above checkpoint %d (WAL keeps %d)", got, above, ckpt, all)
	}
	if want := int64(2 * len(hot)); above != want {
		t.Fatalf("%d records at or above the checkpoint, want %d (Create and AppendItem of each hot run)", above, want)
	}
	t.Logf("replayed %d of %d kept WAL records", above, all)

	for i, id := range append(append([]ulid.ULID(nil), ids...), hot...) {
		ex, err := h.eng.RecordExists(h.ctx, id)
		if err != nil {
			t.Fatalf("RecordExists: %v", err)
		}
		if want := i >= 30; ex != want {
			t.Fatalf("run %d Exists = %v, want %v", i, ex, want)
		}
	}
}

// TestReplayDoesNotRebuildDeletedRuns flushes and deletes 400 runs of
// 200 KB through a 32 MiB arena, lets defrag drop their cold records and
// keeps their WAL segments.  recovery in the same arena must not use more hot
// memory than the live engine did.  replaying the kept records creates all
// 400 runs before their deletes, which needs 80 MB.
func TestReplayDoesNotRebuildDeletedRuns(t *testing.T) {
	h := newCrashEnv(t, 7302)
	h.opts = []Option{
		WithArenaBytes(32 << 20),
		WithWALStore(h.walFS, wal.WithSegmentBytes(1<<20)),
	}
	h.open()

	var livePeak int64
	sample := func() {
		livePeak = max(livePeak, h.eng.alloc.AllocatedBytes())
	}
	step := makeJSONString(200<<10, 'S')
	ids := make([]ulid.ULID, 400)
	for i := range ids {
		ids[i] = h.newID()
		h.create(ids[i], "", step)
		sample()
		if err := h.eng.FlushRun(ids[i]); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
		sample()
	}
	for _, id := range ids {
		if err := engDelete(h.ctx, h.eng, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		sample()
	}
	if err := h.eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	for i := 0; i < 200; i++ {
		if err := h.eng.SealActiveColdBlock(); err != nil {
			t.Fatalf("SealActiveColdBlock: %v", err)
		}
		if _, err := h.eng.DefragStep(); errors.Is(err, cold.ErrNoEligibleBlock) {
			break
		} else if err != nil {
			t.Fatalf("DefragStep: %v", err)
		}
	}
	if err := h.eng.rt.WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if _, err := h.eng.ReclaimWAL(1 << 40); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}

	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()
	if got := h.eng.ResourceStats().LiveRuns; got != 0 {
		t.Fatalf("LiveRuns = %d, want 0", got)
	}
	if got := h.eng.recovery.peakHotBytes; got > livePeak {
		t.Fatalf("replay peak hot bytes %d above live peak %d", got, livePeak)
	}
	t.Logf("live peak %d B, replay peak %d B, replayed %d records",
		livePeak, h.eng.recovery.peakHotBytes, h.eng.recovery.walRecords)
}

// TestSecondEngineOnDataDirFailsAtNew opens two engines on one data
// directory.  the second New must fail with sys.ErrLocked and leave the first
// engine working, and New must succeed once the first engine closes.  two
// engines on one directory overwrite each other's WAL segments, cold blocks
// and spill segments.
func TestSecondEngineOnDataDirFailsAtNew(t *testing.T) {
	cases := []struct {
		name string
		opts func(t *testing.T) []Option
	}{
		{
			name: "data_dir",
			opts: func(t *testing.T) []Option {
				if _, ok := any(&sys.OSFileStore{}).(sys.Locker); !ok {
					t.Skip("OSFileStore has no directory lock on this platform")
				}
				return []Option{WithDataDir(t.TempDir())}
			},
		},
		{
			name: "one_simfs",
			opts: func(t *testing.T) []Option {
				fs := sim.NewSimFS(sim.NewRand(7303))
				return []Option{
					WithWALStore(fs),
					WithColdStore(fs, cold.WithSyncIO(true)),
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			opts := append(tc.opts(t), WithClock(clock), WithArenaBytes(16<<20), WithKeyTTL(24*time.Hour))
			h := newCrashEnv(t, 7304)

			first, err := New(opts...)
			if err != nil {
				t.Fatalf("New first: %v", err)
			}
			h.eng = first
			id := h.newID()
			h.create(id, "k", []byte(`"a"`))
			if err := first.FlushRun(id); err != nil {
				t.Fatalf("FlushRun: %v", err)
			}
			if err := first.rt.WAL().SealActiveSegment(); err != nil {
				t.Fatalf("SealActiveSegment: %v", err)
			}
			if _, err := first.ReclaimWAL(0); err != nil {
				t.Fatalf("ReclaimWAL: %v", err)
			}

			if second, err := New(opts...); !errors.Is(err, sys.ErrLocked) {
				if second != nil {
					_ = second.Close()
				}
				t.Fatalf("New second: got %v, want sys.ErrLocked", err)
			}
			h.mustStep(id, []byte(`"a"`))
			if err := first.Close(); err != nil {
				t.Fatalf("Close first: %v", err)
			}

			reopened, err := New(opts...)
			if err != nil {
				t.Fatalf("New after Close: %v", err)
			}
			h.eng = reopened
			h.mustStep(id, []byte(`"a"`))
			if err := reopened.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

// TestColdRecoveryReadsFootersOnly flushes about 20K runs into many sealed
// cold blocks, spills their idempotency keys and reopens. Recovery must build
// every RunIndexEntry and key from the block footers, read each spilled entry
// page at most once (<= 300 pages instead of one random read per key), skip
// re-inserting already-spilled keys into hot RAM, create no new spill segments,
// and read under 5% of the cold bytes.
func TestColdRecoveryReadsFootersOnly(t *testing.T) {
	const runs = 20_000
	h := newCrashEnv(t, 7305)
	h.opts = []Option{
		WithArenaBytes(64 << 20),
		WithMaxRuns(32 << 10),
		WithFlushAge(time.Second),
		WithWALStore(h.walFS, wal.WithSegmentBytes(1<<20)),
	}
	h.open()

	// one 4 KiB page per run.  the events repeat one byte, so the WAL stays
	// small after LZ4.
	evt := makeJSONString(3<<10, 'e')
	ids := make([]ulid.ULID, runs)
	for i := range ids {
		ids[i] = h.newID()
		key := ""
		if i%10 == 0 {
			key = fmt.Sprintf("k-%d", i)
		}
		if _, err := h.eng.CreateRecord(h.ctx, testCreateReqFor(ids[i], h.acct, h.fn, key, evt)); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if i%1000 == 999 {
			h.clock.Advance(2 * time.Second)
			if _, err := h.eng.FlushAgedRuns(); err != nil {
				t.Fatalf("FlushAgedRuns: %v", err)
			}
		}
	}
	if err := h.eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}
	// a few runs in the active block, which recovery scans.
	for i := 0; i < 8; i++ {
		id := h.newID()
		h.create(id, "", []byte(`"active"`))
		if err := h.eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
		ids = append(ids, id)
	}
	if err := h.eng.rt.WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if _, err := h.eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	want := make([]RunIndexEntry, len(ids))
	for i, id := range ids {
		ent, ok := h.eng.index.Lookup(id)
		if !ok || ent.TierState() != TierCold {
			t.Fatalf("run %d before crash = (%+v, %v), want TierCold", i, ent, ok)
		}
		want[i] = ent
	}

	hardCrash(t, h.eng, h.pclk, h.walFS, h.coldFS, sim.PowerLossDropAll)
	readBefore := h.coldFS.Stats().BytesRead
	start := time.Now()
	h.open()
	elapsed := time.Since(start)
	defer func() { _ = h.eng.Close() }()
	read := h.coldFS.Stats().BytesRead - readBefore
	data := h.coldFS.Stats().TotalDurableBytes
	t.Logf("recovered %d runs from %d cold bytes: read %d bytes (%.2f%%), %d metadata reads, %v",
		len(ids), data, read, 100*float64(read)/float64(data), h.eng.recovery.coldMetaReads, elapsed)

	if got := h.eng.ResourceStats().LiveRuns; got != int64(len(ids)) {
		t.Fatalf("LiveRuns = %d, want %d", got, len(ids))
	}
	if read*20 > data {
		t.Fatalf("recovery read %d of %d cold bytes, want under 5%%", read, data)
	}
	if got := h.eng.recovery.coldMetaReads; got != 0 {
		t.Fatalf("recovery read the metadata of %d runs, want 0", got)
	}
	for i, id := range ids {
		got, ok := h.eng.index.Lookup(id)
		w := want[i]
		w.SetNextSlot(0)
		got.SetNextSlot(0)
		if !ok || got != w {
			t.Fatalf("run %d RunIndexEntry after recovery = %+v, want %+v", i, got, w)
		}
	}
}

// TestColdFlushedLSNFilteredDuringRecovery verifies that recoverFromCold skips
// populating coldFlushedLSN for historical cold runs below the retained WAL
// window while still restoring e.coldMaxFlushedLSN, preserving entries that
// overlap retained WAL records, preserving catchup dedup entries above walDur
// (and across ResetFromColdSnapshot), and preserving bounded rollback guards.
func TestColdFlushedLSNFilteredDuringRecovery(t *testing.T) {
	t.Run("reclaimed_wal_yields_empty_coldFlushedLSN", func(t *testing.T) {
		h := newCrashEnv(t, 7310)
		h.opts = []Option{
			WithArenaBytes(8 << 20),
			WithMaxRuns(512),
			WithWALStore(h.walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(16<<10)),
		}
		h.open()

		ids := make([]ulid.ULID, 25)
		for i := range ids {
			ids[i] = h.newID()
			h.create(ids[i], "", []byte(`"v"`))
			if err := h.eng.FlushRun(ids[i]); err != nil {
				t.Fatalf("FlushRun %d: %v", i, err)
			}
		}
		wantMaxFlushed := h.eng.coldMaxFlushedLSN.Load()
		if wantMaxFlushed == 0 {
			t.Fatal("expected coldMaxFlushedLSN > 0 after FlushRun")
		}
		if err := h.eng.rt.WAL().SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		if _, err := h.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}
		if got := h.eng.rt.WAL().ShardMinRetainedLSN(h.eng.shardID); got != 0 {
			t.Fatalf("ShardMinRetainedLSN after full reclaim = %d, want 0", got)
		}

		// Re-run recoverFromCold directly against the reclaimed WAL (zero
		// retained records): coldFlushedLSN must be empty while coldMaxFlushedLSN
		// is restored accurately.
		h.eng.lifecycleMu.LockAll()
		if err := h.eng.resetInMemoryStateAllLocked(); err != nil {
			h.eng.lifecycleMu.UnlockAll()
			t.Fatalf("resetInMemoryStateAllLocked: %v", err)
		}
		h.eng.coldMaxFlushedLSN.Store(0)
		coldFlushed, _, err := h.eng.recoverFromCold()
		h.eng.lifecycleMu.UnlockAll()
		if err != nil {
			t.Fatalf("recoverFromCold (all reclaimed): %v", err)
		}
		if len(coldFlushed) != 0 {
			t.Fatalf("len(coldFlushedLSN) with fully reclaimed WAL = %d, want 0", len(coldFlushed))
		}
		if got := h.eng.coldMaxFlushedLSN.Load(); got != wantMaxFlushed {
			t.Fatalf("coldMaxFlushedLSN = %d, want %d", got, wantMaxFlushed)
		}

		// Now append a new hot run strictly above all cold runs so WAL retains
		// records with walMinLSN > wantMaxFlushed: coldFlushedLSN must still be empty.
		hotID := h.newID()
		h.create(hotID, "", []byte(`"hot"`))
		if got := h.eng.rt.WAL().ShardMinRetainedLSN(h.eng.shardID); got <= wantMaxFlushed {
			t.Fatalf("ShardMinRetainedLSN = %d, want > %d", got, wantMaxFlushed)
		}

		h.eng.Runtime().PauseAndDrainApply()
		h.eng.lifecycleMu.LockAll()
		if err := h.eng.resetInMemoryStateAllLocked(); err != nil {
			h.eng.lifecycleMu.UnlockAll()
			h.eng.Runtime().ResumeApply()
			t.Fatalf("resetInMemoryStateAllLocked 2: %v", err)
		}
		h.eng.coldMaxFlushedLSN.Store(0)
		coldFlushed, _, err = h.eng.recoverFromCold()
		h.eng.lifecycleMu.UnlockAll()
		h.eng.Runtime().ResumeApply()
		if err != nil {
			t.Fatalf("recoverFromCold (retained WAL strictly newer): %v", err)
		}
		if len(coldFlushed) != 0 {
			t.Fatalf("len(coldFlushedLSN) when all cold flushedLSN < walMinLSN = %d, want 0", len(coldFlushed))
		}
		if got := h.eng.coldMaxFlushedLSN.Load(); got != wantMaxFlushed {
			t.Fatalf("coldMaxFlushedLSN (2) = %d, want %d", got, wantMaxFlushed)
		}

		// Full crash+reopen restores every cold run and the hot run.
		h.crashAndReopen()
		defer func() { _ = h.eng.Close() }()
		if got := h.eng.coldMaxFlushedLSN.Load(); got != wantMaxFlushed {
			t.Fatalf("reopened coldMaxFlushedLSN = %d, want %d", got, wantMaxFlushed)
		}
		for i, id := range append(ids, hotID) {
			if ex, err := h.eng.RecordExists(h.ctx, id); err != nil || !ex {
				t.Fatalf("run %d exists=(%v, %v), want (true, nil)", i, ex, err)
			}
		}
	})

	t.Run("overlapping_wal_retained_and_deduplicates_replay", func(t *testing.T) {
		h := newCrashEnv(t, 7311)
		h.opts = []Option{
			WithArenaBytes(8 << 20),
			WithMaxRuns(512),
			WithWALStore(h.walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(16<<10)),
		}
		h.open()

		// Old cold run whose WAL segment will be reclaimed.
		oldID := h.newID()
		h.create(oldID, "", []byte(`"old"`))
		if err := h.eng.FlushRun(oldID); err != nil {
			t.Fatalf("FlushRun oldID: %v", err)
		}
		if err := h.eng.rt.WAL().SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		if _, err := h.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}

		// Overlapping cold run whose WAL records stay in the active segment:
		// non-idempotent +50 before flush, then +25 after flush.
		overlapID := h.newID()
		h.create(overlapID, "", []byte(`"overlap"`))
		if err := h.eng.IncrementMetaSize(h.ctx, overlapID, 50); err != nil {
			t.Fatalf("IncrementMetaSize(+50): %v", err)
		}
		if err := h.eng.FlushRun(overlapID); err != nil {
			t.Fatalf("FlushRun overlapID: %v", err)
		}
		if err := h.eng.IncrementMetaSize(h.ctx, overlapID, 25); err != nil {
			t.Fatalf("IncrementMetaSize(+25): %v", err)
		}
		beforeMeta, _, err := engLoadMeta(h.ctx, h.eng, overlapID)
		if err != nil {
			t.Fatalf("engLoadMeta before crash: %v", err)
		}

		// Verify recoverFromCold retains ONLY overlapID (not oldID).
		h.eng.lifecycleMu.LockAll()
		if err := h.eng.resetInMemoryStateAllLocked(); err != nil {
			h.eng.lifecycleMu.UnlockAll()
			t.Fatalf("resetInMemoryStateAllLocked: %v", err)
		}
		coldFlushed, _, err := h.eng.recoverFromCold()
		h.eng.lifecycleMu.UnlockAll()
		if err != nil {
			t.Fatalf("recoverFromCold: %v", err)
		}
		if len(coldFlushed) != 1 {
			t.Fatalf("len(coldFlushedLSN) = %d, want 1 (only overlapID)", len(coldFlushed))
		}
		if _, ok := coldFlushed[overlapID]; !ok {
			t.Fatalf("expected overlapID in coldFlushedLSN")
		}
		if _, ok := coldFlushed[oldID]; ok {
			t.Fatalf("expected oldID (below walMinLSN) to be filtered out of coldFlushedLSN")
		}

		// Full crash+reopen must deduplicate the +50 already in cold and apply
		// the +25 post-flush WAL record exactly once.
		h.crashAndReopen()
		defer func() { _ = h.eng.Close() }()
		afterMeta, _, err := engLoadMeta(h.ctx, h.eng, overlapID)
		if err != nil {
			t.Fatalf("engLoadMeta after crash: %v", err)
		}
		if afterMeta.MetaSize != beforeMeta.MetaSize {
			t.Fatalf("overlapID MetaSize after replay = %d, want %d", afterMeta.MetaSize, beforeMeta.MetaSize)
		}
	})

	t.Run("catchup_dedup_above_walDur_preserved_across_reset_and_restart", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_760_720_000, 0))
		primWALFS := sim.NewSimFS(sim.NewRand(7312))
		primColdFS := sim.NewSimFS(sim.NewRand(7313))

		prim, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(4<<20),
			WithMaxRuns(256),
			WithWALStore(primWALFS, wal.WithPerShardLSN(true)),
			WithColdStore(primColdFS, cold.WithSyncIO(true)),
			WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("new primary: %v", err)
		}
		defer func() { _ = prim.Close() }()

		h := newCrashEnv(t, 7314)
		// Run 1 flushed BEFORE snapLSN (must be filtered out of catchupColdFlushedLSN).
		idBefore := h.newID()
		if _, err := prim.CreateRecord(h.ctx, testCreateReqFor(idBefore, h.acct, h.fn, "", []byte(`"before"`))); err != nil {
			t.Fatalf("Create idBefore: %v", err)
		}
		if err := prim.FlushRun(idBefore); err != nil {
			t.Fatalf("FlushRun idBefore: %v", err)
		}
		// Run 2 created before snapLSN, incremented (+70) AFTER snapLSN, then
		// flushed to cold so its cold flushedLSN > snapLSN.
		idAhead := h.newID()
		if _, err := prim.CreateRecord(h.ctx, testCreateReqFor(idAhead, h.acct, h.fn, "", []byte(`"ahead"`))); err != nil {
			t.Fatalf("Create idAhead: %v", err)
		}
		_, snapLSN, _, snapHash := prim.WALState()
		if err := prim.IncrementMetaSize(h.ctx, idAhead, 70); err != nil {
			t.Fatalf("IncrementMetaSize(+70): %v", err)
		}
		if err := prim.FlushRun(idAhead); err != nil {
			t.Fatalf("FlushRun idAhead: %v", err)
		}
		primMeta, _, err := engLoadMeta(h.ctx, prim, idAhead)
		if err != nil {
			t.Fatalf("prim engLoadMeta: %v", err)
		}

		snap, err := prim.PinCatchupSnapshotUpTo(snapLSN)
		if err != nil {
			t.Fatalf("PinCatchupSnapshotUpTo: %v", err)
		}
		defer snap.Unpin()

		// Prepare a follower whose pre-reset local WAL is HIGHER than snapLSN
		// and reclaimed, exercising that ResetFromColdSnapshot filters against
		// snapLSN rather than the stale pre-reset walDur.
		follWALFS := sim.NewSimFS(sim.NewRand(7315))
		follColdFS := sim.NewSimFS(sim.NewRand(7316))
		openFollower := func() *Engine {
			f, err := New(
				WithClock(clk),
				WithShardID(1),
				WithArenaBytes(4<<20),
				WithMaxRuns(256),
				WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
				WithColdStore(follColdFS, cold.WithSyncIO(true)),
				WithKeyTTL(24*time.Hour),
			)
			if err != nil {
				t.Fatalf("open follower: %v", err)
			}
			return f
		}
		foll := openFollower()
		for i := 0; i < 10; i++ {
			divID := h.newID()
			if _, err := foll.CreateRecord(h.ctx, testCreateReqFor(divID, h.acct, h.fn, "", []byte(`"div"`))); err != nil {
				t.Fatalf("divergent create %d: %v", i, err)
			}
			if err := foll.FlushRun(divID); err != nil {
				t.Fatalf("divergent flush %d: %v", i, err)
			}
		}
		if err := foll.rt.WAL().SealActiveSegment(); err != nil {
			t.Fatalf("foll SealActiveSegment: %v", err)
		}
		if _, err := foll.ReclaimWAL(0); err != nil {
			t.Fatalf("foll ReclaimWAL: %v", err)
		}
		if foll.shardDurableLSN() <= snapLSN {
			t.Fatalf("expected follower pre-reset durable LSN (%d) > snapLSN (%d)", foll.shardDurableLSN(), snapLSN)
		}

		if err := foll.WipeColdAndAuxForInstall(); err != nil {
			t.Fatalf("WipeColdAndAuxForInstall: %v", err)
		}
		buf := make([]byte, 64<<10)
		for _, b := range snap.ColdBlocks {
			var off int64
			for off < b.Size {
				want := min(int64(len(buf)), b.Size-off)
				n, rErr := prim.readColdBlockChunk(b.Filename, off, buf[:want])
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					t.Fatalf("readColdBlockChunk: %v", rErr)
				}
				if n == 0 {
					break
				}
				if err := foll.WriteColdBlockChunk(b.Filename, off, buf[:n]); err != nil {
					t.Fatalf("WriteColdBlockChunk: %v", err)
				}
				off += int64(n)
			}
			if err := foll.FinalizeColdBlock(b.Filename); err != nil {
				t.Fatalf("FinalizeColdBlock: %v", err)
			}
		}

		foll.CopyRunCutForTest(t, snap)
		if err := foll.ResetFromColdSnapshot(0, snapLSN, snapHash); err != nil {
			t.Fatalf("ResetFromColdSnapshot: %v", err)
		}
		if len(foll.catchupColdFlushedLSN) != 1 {
			t.Fatalf("after ResetFromColdSnapshot: len(catchupColdFlushedLSN) = %d, want 1", len(foll.catchupColdFlushedLSN))
		}
		if _, ok := foll.catchupColdFlushedLSN[idAhead]; !ok {
			t.Fatalf("after ResetFromColdSnapshot: expected idAhead in catchupColdFlushedLSN")
		}

		// Restart follower BEFORE applying post-snapshot WAL records; startup
		// recoverFromCold must STILL keep idAhead (> walDur == snapLSN) and drop
		// idBefore (<= walDur).
		if err := foll.Close(); err != nil {
			t.Fatalf("close follower: %v", err)
		}
		foll = openFollower()
		defer func() { _ = foll.Close() }()
		if len(foll.catchupColdFlushedLSN) != 1 {
			t.Fatalf("after follower restart: len(catchupColdFlushedLSN) = %d, want 1", len(foll.catchupColdFlushedLSN))
		}
		if _, ok := foll.catchupColdFlushedLSN[idAhead]; !ok {
			t.Fatalf("after follower restart: expected idAhead in catchupColdFlushedLSN")
		}

		var postRecs []wal.Record
		if err := prim.rt.WAL().ReplayShard(1, snapLSN+1, func(r wal.Record) error {
			cp := r
			cp.Payload = append([]byte(nil), r.Payload...)
			postRecs = append(postRecs, cp)
			return nil
		}); err != nil {
			t.Fatalf("ReplayShard: %v", err)
		}
		if err := foll.ApplyReplicated(postRecs); err != nil {
			t.Fatalf("ApplyReplicated: %v", err)
		}
		follMeta, _, err := engLoadMeta(h.ctx, foll, idAhead)
		if err != nil {
			t.Fatalf("foll engLoadMeta: %v", err)
		}
		if follMeta.MetaSize != primMeta.MetaSize {
			t.Fatalf("follower MetaSize = %d, want %d (must not double-apply +70)", follMeta.MetaSize, primMeta.MetaSize)
		}
	})

	t.Run("bounded_rebuild_refuses_rollback_past_filtered_cold", func(t *testing.T) {
		h := newCrashEnv(t, 7317)
		h.opts = []Option{
			WithArenaBytes(4 << 20),
			WithMaxRuns(256),
			WithWALStore(h.walFS, wal.WithPerShardLSN(true)),
		}
		h.open()
		defer func() { _ = h.eng.Close() }()

		id1 := h.newID()
		h.create(id1, "", []byte(`"a"`))
		_, lsn1, _, _ := h.eng.WALState()
		id2 := h.newID()
		h.create(id2, "", []byte(`"b"`))
		if err := h.eng.FlushRun(id1); err != nil {
			t.Fatalf("FlushRun id1: %v", err)
		}
		if err := h.eng.FlushRun(id2); err != nil {
			t.Fatalf("FlushRun id2: %v", err)
		}
		if err := h.eng.rt.WAL().SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		if _, err := h.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}
		// Simulate coldMaxFlushedLSN being 0 before RebuildFromWAL while WAL
		// has no retained records (so coldFlushedLSN is empty): RebuildFromWAL
		// must still refuse rollback past id2's flushed LSN using the restored
		// coldMaxFlushedLSN.
		h.eng.coldMaxFlushedLSN.Store(0)
		if err := h.eng.RebuildFromWAL(lsn1); !errors.Is(err, ErrNeedCatchup) {
			t.Fatalf("RebuildFromWAL(%d) after full WAL reclaim = %v, want ErrNeedCatchup", lsn1, err)
		}
		if !h.eng.NeedsCatchup() {
			t.Fatal("expected NeedsCatchup() == true after post-wipe rollback refusal")
		}
	})
}
