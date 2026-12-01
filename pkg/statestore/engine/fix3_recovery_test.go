package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// countWALRecords returns the records of the engine shard in the WAL and the
// records at or above from.
func countWALRecords(t *testing.T, eng *Engine, from uint64) (all, above int64) {
	t.Helper()
	if err := eng.wal.ReplayShard(eng.shardID, 0, func(r wal.Record) error {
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

// TestFix3ReplayStartsAtCheckpoint keeps every WAL segment for followers and
// reopens.  recovery must apply only the records at or above the checkpoint
// that ReclaimWAL wrote.  the kept segments contain the full history of every
// cold run, and replaying them makes startup scale with the kept WAL.
func TestFix3ReplayStartsAtCheckpoint(t *testing.T) {
	h := newFix2Env(t, 7301)
	h.opts = []Option{
		WithWALStore(h.walFS, wal.WithSegmentBytes(16<<10)),
	}
	h.open()

	ids := make([]statev2.ID, 60)
	for i := range ids {
		ids[i] = h.newID()
		h.create(ids[i], "", makeIncompressibleJSONString(h.rng, 2<<10))
	}
	for _, id := range ids {
		if err := h.eng.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
	}
	for _, id := range ids[:30] {
		if err := h.eng.Delete(h.ctx, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	if err := h.eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if err := h.eng.wal.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if _, err := h.eng.ReclaimWAL(1 << 40); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	hot := make([]statev2.ID, 5)
	for i := range hot {
		hot[i] = h.newID()
		h.create(hot[i], "", []byte(`"hot"`))
	}

	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()

	ckpt := h.eng.wal.Checkpoint(h.eng.shardID)
	if ckpt == 0 || h.eng.wal.OldestRetainedLSN() >= ckpt {
		t.Fatalf("checkpoint %d, oldest retained LSN %d: want kept records below the checkpoint",
			ckpt, h.eng.wal.OldestRetainedLSN())
	}
	all, above := countWALRecords(t, h.eng, ckpt)
	if got := h.eng.recovery.walRecords; got != above {
		t.Fatalf("replay applied %d records, want the %d at or above checkpoint %d (WAL keeps %d)", got, above, ckpt, all)
	}
	if want := int64(2 * len(hot)); above != want {
		t.Fatalf("%d records at or above the checkpoint, want %d (Create and SaveStep of each hot run)", above, want)
	}
	t.Logf("replayed %d of %d kept WAL records", above, all)

	for i, id := range append(append([]statev2.ID(nil), ids...), hot...) {
		ex, err := h.eng.Exists(h.ctx, id)
		if err != nil {
			t.Fatalf("Exists: %v", err)
		}
		if want := i >= 30; ex != want {
			t.Fatalf("run %d Exists = %v, want %v", i, ex, want)
		}
	}
}

// TestFix3ReplayDoesNotRebuildDeletedRuns flushes and deletes 400 runs of
// 200 KB through a 32 MiB arena, lets defrag drop their cold records and
// keeps their WAL segments.  recovery in the same arena must not use more hot
// memory than the live engine did.  replaying the kept records creates all
// 400 runs before their deletes, which needs 80 MB.
func TestFix3ReplayDoesNotRebuildDeletedRuns(t *testing.T) {
	h := newFix2Env(t, 7302)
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
	ids := make([]statev2.ID, 400)
	for i := range ids {
		ids[i] = h.newID()
		h.create(ids[i], "", step)
		sample()
		if err := h.eng.FlushRun(ids[i].RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
		sample()
	}
	for _, id := range ids {
		if err := h.eng.Delete(h.ctx, id); err != nil {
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
	if err := h.eng.wal.SealActiveSegment(); err != nil {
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

// TestFix3SecondEngineOnDataDirFailsAtNew opens two engines on one data
// directory.  the second New must fail with sys.ErrLocked and leave the first
// engine working, and New must succeed once the first engine closes.  two
// engines on one directory overwrite each other's WAL segments, cold blocks
// and spill segments.
func TestFix3SecondEngineOnDataDirFailsAtNew(t *testing.T) {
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
			opts := append(tc.opts(t), WithClock(clock), WithArenaBytes(16<<20))
			h := newFix2Env(t, 7304)

			first, err := New(opts...)
			if err != nil {
				t.Fatalf("New first: %v", err)
			}
			h.eng = first
			id := h.newID()
			h.create(id, "k", []byte(`"a"`))
			if err := first.FlushRun(id.RunID); err != nil {
				t.Fatalf("FlushRun: %v", err)
			}
			if err := first.wal.SealActiveSegment(); err != nil {
				t.Fatalf("SealActiveSegment: %v", err)
			}
			if _, err := first.ReclaimWAL(0); err != nil {
				t.Fatalf("ReclaimWAL: %v", err)
			}
			if _, _, err := first.SpillAux(); err != nil {
				t.Fatalf("SpillAux: %v", err)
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

// TestFix3ColdRecoveryReadsFootersOnly flushes about 20K runs into many sealed
// cold blocks, spills their idempotency keys and reopens. Recovery must build
// every RunIndexEntry and key from the block footers, read each spilled entry
// page at most once (<= 300 pages instead of one random read per key), skip
// re-inserting already-spilled keys into hot RAM, create no new spill segments,
// and read under 5% of the cold bytes.
func TestFix3ColdRecoveryReadsFootersOnly(t *testing.T) {
	const runs = 20_000
	h := newFix2Env(t, 7305)
	h.opts = []Option{
		WithArenaBytes(64 << 20),
		WithMaxRuns(32 << 10),
		WithFlushAge(time.Second),
		WithAuxSpillAge(time.Second),
		WithWALStore(h.walFS, wal.WithSegmentBytes(1<<20)),
	}
	h.open()

	// one 4 KiB page per run.  the events repeat one byte, so the WAL stays
	// small after LZ4.
	evt := makeJSONString(3<<10, 'e')
	ids := make([]statev2.ID, runs)
	for i := range ids {
		ids[i] = h.newID()
		key := ""
		if i%10 == 0 {
			key = fmt.Sprintf("k-%d", i)
		}
		if _, err := h.eng.Create(h.ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     ids[i],
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: key}),
			},
			Events: []json.RawMessage{evt},
		}); err != nil {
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
		if err := h.eng.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
		ids = append(ids, id)
	}
	if idem, _, err := h.eng.SpillAux(); err != nil || idem == 0 {
		t.Fatalf("SpillAux = (%d, %v), want spilled keys", idem, err)
	}
	hotIdemsBefore := h.eng.idem.LiveCount()
	spillSegsBefore := h.eng.AuxSpillStats().IdemSegments
	if err := h.eng.wal.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if _, err := h.eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	want := make([]RunIndexEntry, len(ids))
	for i, id := range ids {
		ent, ok := h.eng.index.Lookup(id.RunID)
		if !ok || ent.TierState != TierCold {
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
	spillStats := h.eng.AuxSpillStats()
	t.Logf("recovered %d runs from %d cold bytes: read %d bytes (%.2f%%), %d metadata reads, %d spill page reads, %d hot idems, %v",
		len(ids), data, read, 100*float64(read)/float64(data), h.eng.recovery.coldMetaReads, spillStats.DiskReads, h.eng.idem.LiveCount(), elapsed)

	if got := h.eng.ResourceStats().LiveRuns; got != int64(len(ids)) {
		t.Fatalf("LiveRuns = %d, want %d", got, len(ids))
	}
	if read*20 > data {
		t.Fatalf("recovery read %d of %d cold bytes, want under 5%%", read, data)
	}
	if got := h.eng.recovery.coldMetaReads; got != 0 {
		t.Fatalf("recovery read the metadata of %d runs, want 0", got)
	}
	if got := spillStats.DiskReads; got > 300 {
		t.Fatalf("recovery read %d spill entry pages, want <= 300", got)
	}
	if got := h.eng.idem.LiveCount(); got != hotIdemsBefore {
		t.Fatalf("hot idem LiveCount after recovery = %d, want %d (spilled keys stay in auxSpill)", got, hotIdemsBefore)
	}
	if got := spillStats.IdemSegments; got != spillSegsBefore {
		t.Fatalf("auxSpill IdemSegments after recovery = %d, want %d (no re-spilling on restart)", got, spillSegsBefore)
	}
	for i, id := range ids {
		got, ok := h.eng.index.Lookup(id.RunID)
		w := want[i]
		w.NextSlot, got.NextSlot = 0, 0
		if !ok || got != w {
			t.Fatalf("run %d RunIndexEntry after recovery = %+v, want %+v", i, got, w)
		}
	}
	for i := 0; i < runs; i += 10 {
		ie, err := h.eng.LookupIdempotency(h.ctx, ids[i], fmt.Sprintf("k-%d", i))
		if err != nil || ie == nil || ie.RunID != ids[i].RunID || ie.IsTombstone {
			t.Fatalf("key k-%d after recovery = (%+v, %v), want live run %d", i, ie, err, i)
		}
	}
	for _, i := range []int{1, 777, runs - 1} {
		got, err := lookupIdemDigest(h.eng, implicitIdemKey(ids[i].Tenant.AccountID, ids[i].FunctionID, ids[i].RunID))
		if err != nil || !got.present || got.runID != ids[i].RunID || got.isTombstone {
			t.Fatalf("implicit key of run %d after recovery = (%+v, %v), want live", i, got, err)
		}
	}
}

// TestFix3ColdRecoverySkipsAlreadySpilledIdems verifies that reopening 20K
// cold runs whose idempotency keys are already spilled to auxSpill (even when
// WAL segments containing RecCreateRun are retained) reads each spill page at
// most once (<= 300 reads), does not re-insert spilled keys into hot RAM, and
// does not create new spill segments — both when hot idemStore is smaller than
// 20K and when it has room for all 20K keys.
func TestFix3ColdRecoverySkipsAlreadySpilledIdems(t *testing.T) {
	const runs = 20_000
	cases := []struct {
		name           string
		maxIdemEntries int
	}{
		{name: "small_hot_idem", maxIdemEntries: 4096},
		{name: "large_hot_idem", maxIdemEntries: 32 << 10},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newFix2Env(t, 7306)
			h.opts = []Option{
				WithArenaBytes(64 << 20),
				WithMaxRuns(32 << 10),
				WithMaxIdemEntries(tc.maxIdemEntries),
				WithFlushAge(time.Second),
				WithAuxSpillAge(time.Second),
				WithWALStore(h.walFS, wal.WithSegmentBytes(2<<20)),
			}
			h.open()

			ids := make([]statev2.ID, runs)
			for i := range ids {
				ids[i] = h.newID()
				key := ""
				if i%10 == 0 {
					key = fmt.Sprintf("spilled-k-%d", i)
				}
				if _, err := h.eng.Create(h.ctx, statev2.CreateState{
					Metadata: statev2.Metadata{
						ID:     ids[i],
						Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: key}),
					},
					Events: []json.RawMessage{[]byte(`"e"`)},
				}); err != nil {
					t.Fatalf("Create %d: %v", i, err)
				}
				if i%1000 == 999 {
					h.clock.Advance(2 * time.Second)
					if _, err := h.eng.FlushAgedRuns(); err != nil {
						t.Fatalf("FlushAgedRuns: %v", err)
					}
					if _, _, err := h.eng.SpillAux(); err != nil {
						t.Fatalf("SpillAux: %v", err)
					}
				}
			}
			h.clock.Advance(2 * time.Second)
			if _, _, err := h.eng.SpillAux(); err != nil {
				t.Fatalf("final SpillAux: %v", err)
			}
			if got := h.eng.idem.LiveCount(); got != 0 {
				t.Fatalf("hot idem LiveCount before crash = %d, want 0", got)
			}
			spillSegsBefore := h.eng.AuxSpillStats().IdemSegments
			if spillSegsBefore == 0 {
				t.Fatalf("expected spilled idem segments before crash")
			}

			// Deliberately keep WAL segments (do NOT ReclaimWAL) so replayFromWAL
			// also visits RecCreateRun records with LSN <= coldFlushedLSN.
			hardCrash(t, h.eng, h.pclk, h.walFS, h.coldFS, sim.PowerLossDropAll)
			h.open()
			defer func() { _ = h.eng.Close() }()

			spillStats := h.eng.AuxSpillStats()
			t.Logf("%s: recovered %d runs, %d spill segments, %d spill page reads, %d hot idems",
				tc.name, h.eng.ResourceStats().LiveRuns, spillStats.IdemSegments, spillStats.DiskReads, h.eng.idem.LiveCount())

			if got := h.eng.ResourceStats().LiveRuns; got != runs {
				t.Fatalf("LiveRuns = %d, want %d", got, runs)
			}
			if got := spillStats.DiskReads; got > 300 {
				t.Fatalf("recovery read %d spill entry pages, want <= 300", got)
			}
			if got := h.eng.idem.LiveCount(); got != 0 {
				t.Fatalf("hot idem LiveCount after recovery = %d, want 0", got)
			}
			if got := spillStats.IdemSegments; got != spillSegsBefore {
				t.Fatalf("auxSpill IdemSegments after recovery = %d, want %d", got, spillSegsBefore)
			}

			for _, i := range []int{0, 5000, runs - 10} {
				ie, err := h.eng.LookupIdempotency(h.ctx, ids[i], fmt.Sprintf("spilled-k-%d", i))
				if err != nil || ie == nil || ie.RunID != ids[i].RunID || ie.IsTombstone {
					t.Fatalf("key spilled-k-%d after recovery = (%+v, %v), want live", i, ie, err)
				}
			}
			for _, i := range []int{1, 9999, runs - 1} {
				got, err := lookupIdemDigest(h.eng, implicitIdemKey(ids[i].Tenant.AccountID, ids[i].FunctionID, ids[i].RunID))
				if err != nil || !got.present || got.runID != ids[i].RunID || got.isTombstone {
					t.Fatalf("implicit key of run %d after recovery = (%+v, %v), want live", i, got, err)
				}
			}
		})
	}
}
