package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/execution/state"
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

// TestFix3ColdRecoverySparseTombstoneNoiseZeroSpillReads populates auxSpill
// with 20,000 deleted runs (tombstone noise spread across multiple spill
// segments) alongside 2,000 live cold runs aged past a 1-hour auxSpillAge.
// Reopening after a hard crash must skip all cold keys at or below the durable
// spill watermark with zero spill page reads, zero hot idem re-insertions, and
// zero new spill segments while preserving exact idempotency for every live
// cold run and sampled deleted tombstones.
func TestFix3ColdRecoverySparseTombstoneNoiseZeroSpillReads(t *testing.T) {
	const (
		waves         = 10
		deletedPerWv  = 2_000
		livePerWv     = 200
		totalDeleted  = waves * deletedPerWv
		totalLive     = waves * livePerWv
	)

	h := newFix2Env(t, 7310)
	h.opts = []Option{
		WithArenaBytes(64 << 20),
		WithMaxRuns(32 << 10),
		WithFlushAge(time.Second),
		WithAuxSpillAge(time.Hour),
		WithWALStore(h.walFS, wal.WithSegmentBytes(2<<20)),
	}
	h.open()

	liveIDs := make([]statev2.ID, 0, totalLive)
	var sampledDeleted []struct {
		id  statev2.ID
		key string
	}

	for w := 0; w < waves; w++ {
		for i := 0; i < deletedPerWv; i++ {
			id := h.newID()
			key := fmt.Sprintf("tomb-%d-%d", w, i)
			if _, err := h.eng.Create(h.ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     id,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: key}),
				},
				Events: []json.RawMessage{[]byte(`"d"`)},
			}); err != nil {
				t.Fatalf("Create deleted w=%d i=%d: %v", w, i, err)
			}
			if err := h.eng.Delete(h.ctx, id); err != nil {
				t.Fatalf("Delete w=%d i=%d: %v", w, i, err)
			}
			if i%500 == 0 {
				sampledDeleted = append(sampledDeleted, struct {
					id  statev2.ID
					key string
				}{id: id, key: key})
			}
		}

		for i := 0; i < livePerWv; i++ {
			idx := len(liveIDs)
			id := h.newID()
			key := ""
			if idx%2 == 0 {
				key = fmt.Sprintf("live-cold-%d", idx)
			}
			if _, err := h.eng.Create(h.ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     id,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: key}),
				},
				Events: []json.RawMessage{[]byte(`"l"`)},
			}); err != nil {
				t.Fatalf("Create live %d: %v", idx, err)
			}
			liveIDs = append(liveIDs, id)
		}

		// Age past both flushAge (1s) and auxSpillAge (1h) + 1m watermark safety
		// margin; 10 waves x 62m = 10h20m < 24h so every key and tombstone stays active.
		h.clock.Advance(62 * time.Minute)
		if _, err := h.eng.FlushAgedRuns(); err != nil {
			t.Fatalf("FlushAgedRuns w=%d: %v", w, err)
		}
		if _, _, err := h.eng.SpillAux(); err != nil {
			t.Fatalf("SpillAux w=%d: %v", w, err)
		}
	}

	if err := h.eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}
	if err := h.eng.wal.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if _, err := h.eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}

	watermarkBefore := h.eng.auxSpill.IdemWatermarkExpMS()
	if watermarkBefore <= 0 {
		t.Fatalf("IdemWatermarkExpMS before crash = %d, want > 0", watermarkBefore)
	}
	if got := h.eng.idem.LiveCount(); got != 0 {
		t.Fatalf("hot idem LiveCount before crash = %d, want 0", got)
	}
	spillBefore := h.eng.AuxSpillStats()
	if spillBefore.IdemSegments < waves {
		t.Fatalf("IdemSegments before crash = %d, want >= %d", spillBefore.IdemSegments, waves)
	}

	hardCrash(t, h.eng, h.pclk, h.walFS, h.coldFS, sim.PowerLossDropAll)
	h.open()
	defer func() { _ = h.eng.Close() }()

	spillAfter := h.eng.AuxSpillStats()
	t.Logf("sparse tombstone startup: %d deleted tombstones + %d live cold runs across %d spill segments -> DiskReads=%d, hotIdem=%d, watermark=%d",
		totalDeleted, totalLive, spillAfter.IdemSegments, spillAfter.DiskReads, h.eng.idem.LiveCount(), h.eng.auxSpill.IdemWatermarkExpMS())

	if spillAfter.DiskReads != 0 {
		t.Fatalf("recovery DiskReads = %d, want 0", spillAfter.DiskReads)
	}
	if got := h.eng.idem.LiveCount(); got != 0 {
		t.Fatalf("hot idem LiveCount after recovery = %d, want 0", got)
	}
	if spillAfter.IdemSegments != spillBefore.IdemSegments {
		t.Fatalf("IdemSegments after recovery = %d, want %d (no new spill segments)", spillAfter.IdemSegments, spillBefore.IdemSegments)
	}
	if got := h.eng.auxSpill.IdemWatermarkExpMS(); got != watermarkBefore {
		t.Fatalf("IdemWatermarkExpMS after recovery = %d, want %d", got, watermarkBefore)
	}
	if got := h.eng.ResourceStats().LiveRuns; got != totalLive {
		t.Fatalf("LiveRuns after recovery = %d, want %d", got, totalLive)
	}

	// Every one of the 2,000 live cold runs must enforce exact idempotency.
	for i, id := range liveIDs {
		if i%2 == 0 {
			ie, err := h.eng.LookupIdempotency(h.ctx, id, fmt.Sprintf("live-cold-%d", i))
			if err != nil || ie == nil || ie.RunID != id.RunID || ie.IsTombstone {
				t.Fatalf("live explicit key %d after recovery = (%+v, %v), want live run %s", i, ie, err, id.RunID)
			}
		} else {
			got, err := lookupIdemDigest(h.eng, implicitIdemKey(id.Tenant.AccountID, id.FunctionID, id.RunID))
			if err != nil || !got.present || got.runID != id.RunID || got.isTombstone {
				t.Fatalf("live implicit key %d after recovery = (%+v, %v), want live run %s", i, got, err, id.RunID)
			}
		}
	}

	// Sampled deleted runs must remain tombstoned and block reuse.
	for i, del := range sampledDeleted {
		ie, err := h.eng.LookupIdempotency(h.ctx, del.id, del.key)
		if err != nil || ie == nil || !ie.IsTombstone || ie.RunID != del.id.RunID {
			t.Fatalf("deleted sample %d (%s) after recovery = (%+v, %v), want tombstone", i, del.key, ie, err)
		}
		if i < 5 {
			_, err = h.eng.Create(h.ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     h.newID(),
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: del.key}),
				},
			})
			if !errors.Is(err, state.ErrIdentifierTombstone) {
				t.Fatalf("Create with deleted key %s = %v, want ErrIdentifierTombstone", del.key, err)
			}
		}
	}
}

// TestFix3ColdRecoveryWithoutSpillWatermark verifies that when SpillAux has
// never run (watermark == 0 and auxSpill has no segments), cold runs recover
// cleanly with zero auxSpill disk reads and preserve all idempotency keys.
func TestFix3ColdRecoveryWithoutSpillWatermark(t *testing.T) {
	const runs = 200
	h := newFix2Env(t, 7311)
	h.opts = []Option{
		WithAuxSpillAge(time.Hour),
	}
	h.open()

	ids := make([]statev2.ID, runs)
	for i := range ids {
		ids[i] = h.newID()
		key := ""
		if i%2 == 0 {
			key = fmt.Sprintf("nospill-%d", i)
		}
		h.create(ids[i], key, []byte(`"v"`))
	}
	h.makeColdOnly(ids...)

	if got := h.eng.auxSpill.IdemWatermarkExpMS(); got != 0 {
		t.Fatalf("IdemWatermarkExpMS before crash = %d, want 0", got)
	}
	if got := h.eng.AuxSpillStats().IdemSegments; got != 0 {
		t.Fatalf("IdemSegments before crash = %d, want 0", got)
	}

	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()

	if got := h.eng.auxSpill.IdemWatermarkExpMS(); got != 0 {
		t.Fatalf("IdemWatermarkExpMS after recovery = %d, want 0", got)
	}
	if got := h.eng.AuxSpillStats().DiskReads; got != 0 {
		t.Fatalf("AuxSpill DiskReads after recovery = %d, want 0", got)
	}
	if got := h.eng.ResourceStats().LiveRuns; got != runs {
		t.Fatalf("LiveRuns = %d, want %d", got, runs)
	}
	if got := h.eng.idem.LiveCount(); got != runs {
		t.Fatalf("hot idem LiveCount = %d, want %d", got, runs)
	}

	for i, id := range ids {
		if i%2 == 0 {
			key := fmt.Sprintf("nospill-%d", i)
			ie, err := h.eng.LookupIdempotency(h.ctx, id, key)
			if err != nil || ie == nil || ie.RunID != id.RunID || ie.IsTombstone {
				t.Fatalf("explicit key %s after recovery = (%+v, %v), want live", key, ie, err)
			}
		} else {
			got, err := lookupIdemDigest(h.eng, implicitIdemKey(id.Tenant.AccountID, id.FunctionID, id.RunID))
			if err != nil || !got.present || got.runID != id.RunID || got.isTombstone {
				t.Fatalf("implicit key %d after recovery = (%+v, %v), want live", i, got, err)
			}
		}
	}
	_, err := h.eng.Create(h.ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     h.newID(),
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "nospill-0"}),
		},
	})
	if !errors.Is(err, state.ErrIdentifierExists) {
		t.Fatalf("duplicate Create after recovery = %v, want ErrIdentifierExists", err)
	}
}

// hookSpillRenameFS intercepts Rename/Remove/Open on aux-idem segments to
// simulate crashes immediately before or immediately after the atomic .tmp ->
// .seg rename during SpillAux.
type hookSpillRenameFS struct {
	sys.FileStore
	failBeforeRename atomic.Bool
	failAfterRename  atomic.Bool
	renamedSeg       atomic.Value // stores string
}

func (fs *hookSpillRenameFS) Rename(oldName, newName string) error {
	if strings.HasPrefix(newName, auxSpillIdemPrefix) && fs.failBeforeRename.CompareAndSwap(true, false) {
		return sim.ErrInjectedIO
	}
	if err := fs.FileStore.Rename(oldName, newName); err != nil {
		return err
	}
	if strings.HasPrefix(newName, auxSpillIdemPrefix) && fs.failAfterRename.Load() {
		fs.renamedSeg.Store(newName)
	}
	return nil
}

func (fs *hookSpillRenameFS) Remove(name string) error {
	// Keep the synced .tmp orphan on disk when simulating a crash right before
	// rename so reopen exercises orphan .tmp cleanup too.
	if strings.HasPrefix(name, auxSpillIdemPrefix) && strings.HasSuffix(name, auxSpillTmpSuffix) && fs.renamedSeg.Load() == "keep-tmp" {
		return nil
	}
	return fs.FileStore.Remove(name)
}

func (fs *hookSpillRenameFS) Open(name string) (sys.File, error) {
	if v := fs.renamedSeg.Load(); v != nil {
		if target, ok := v.(string); ok && target == name && fs.failAfterRename.CompareAndSwap(true, false) {
			return nil, sim.ErrInjectedIO
		}
	}
	return fs.FileStore.Open(name)
}

// TestFix3ColdRecoveryMidSpillAuxCrash verifies both sides of the atomic
// .tmp -> .seg rename crash boundary in SpillAux: crashing right before rename
// leaves watermark == 0 and restores all cold keys into hot RAM, while crashing
// right after rename+SyncDir recovers watermark > 0, skips cold keys with zero
// spill page reads, and serves every key from auxSpill.
func TestFix3ColdRecoveryMidSpillAuxCrash(t *testing.T) {
	const runs = 60

	for _, crashAfterRename := range []bool{false, true} {
		name := "before_rename"
		if crashAfterRename {
			name = "after_rename"
		}
		t.Run(name, func(t *testing.T) {
			h := newFix2Env(t, 7312)
			spillSimFS := sim.NewSimFS(sim.NewRand(7313))
			spillSimFS.SetRequireAlignedIO(4096)
			hookFS := &hookSpillRenameFS{FileStore: spillSimFS}

			h.opts = []Option{
				WithAuxSpillStore(hookFS),
				WithAuxSpillAge(time.Hour),
			}
			h.open()

			ids := make([]statev2.ID, runs)
			for i := range ids {
				ids[i] = h.newID()
				key := ""
				if i%2 == 0 {
					key = fmt.Sprintf("midspill-%d", i)
				}
				h.create(ids[i], key, []byte(`"m"`))
			}
			h.makeColdOnly(ids...)
			h.clock.Advance(2 * time.Hour)

			if crashAfterRename {
				hookFS.failAfterRename.Store(true)
			} else {
				hookFS.renamedSeg.Store("keep-tmp")
				hookFS.failBeforeRename.Store(true)
			}

			if _, _, err := h.eng.SpillAux(); err == nil {
				t.Fatalf("expected SpillAux to fail at injected %s crash point", name)
			}
			hookFS.renamedSeg.Store("")

			hardCrash(t, h.eng, h.pclk, h.walFS, h.coldFS, sim.PowerLossDropAll)
			spillSimFS.Crash(sim.PowerLossDropAll)

			// Reopen directly on spillSimFS (clean disk after power loss).
			h.opts = []Option{
				WithAuxSpillStore(spillSimFS),
				WithAuxSpillAge(time.Hour),
			}
			h.open()
			defer func() { _ = h.eng.Close() }()

			if crashAfterRename {
				if got := h.eng.auxSpill.IdemWatermarkExpMS(); got <= 0 {
					t.Fatalf("after_rename: IdemWatermarkExpMS = %d, want > 0", got)
				}
				if got := h.eng.AuxSpillStats().DiskReads; got != 0 {
					t.Fatalf("after_rename: recovery DiskReads = %d, want 0", got)
				}
				if got := h.eng.idem.LiveCount(); got != 0 {
					t.Fatalf("after_rename: hot idem LiveCount = %d, want 0", got)
				}
			} else {
				if got := h.eng.auxSpill.IdemWatermarkExpMS(); got != 0 {
					t.Fatalf("before_rename: IdemWatermarkExpMS = %d, want 0", got)
				}
				if got := h.eng.AuxSpillStats().IdemSegments; got != 0 {
					t.Fatalf("before_rename: IdemSegments = %d, want 0", got)
				}
				if got := h.eng.idem.LiveCount(); got != runs {
					t.Fatalf("before_rename: hot idem LiveCount = %d, want %d", got, runs)
				}
			}

			for i, id := range ids {
				if i%2 == 0 {
					key := fmt.Sprintf("midspill-%d", i)
					ie, err := h.eng.LookupIdempotency(h.ctx, id, key)
					if err != nil || ie == nil || ie.RunID != id.RunID || ie.IsTombstone {
						t.Fatalf("%s: explicit key %s after recovery = (%+v, %v), want live", name, key, ie, err)
					}
				} else {
					got, err := lookupIdemDigest(h.eng, implicitIdemKey(id.Tenant.AccountID, id.FunctionID, id.RunID))
					if err != nil || !got.present || got.runID != id.RunID || got.isTombstone {
						t.Fatalf("%s: implicit key %d after recovery = (%+v, %v), want live", name, i, got, err)
					}
				}
			}
		})
	}
}

// steppableClock wraps a sys.Clock so wall-clock time (Now/NowMS) can be
// stepped backward to simulate NTP adjustments while keeping timers monotonic.
type steppableClock struct {
	sys.Clock
	offsetMS atomic.Int64
}

func (c *steppableClock) Now() time.Time {
	return time.UnixMilli(c.NowMS()).UTC()
}

func (c *steppableClock) NowMS() int64 {
	return c.Clock.NowMS() + c.offsetMS.Load()
}

// TestFix3ColdRecoveryBackwardClockStepPreservesAllIdems creates run A, steps
// the wall clock backward by 30s, creates run B in the same idempotency stripe,
// flushes both to cold, advances past auxSpillAge, runs SpillAux, and crashes.
// Keeping idemStripe FIFO sorted by ascending expiresAtMS ensures SpillAux's
// early stop never skips B behind A, so both A and B retain their idempotency
// keys after recovery.
func TestFix3ColdRecoveryBackwardClockStepPreservesAllIdems(t *testing.T) {
	h := newFix2Env(t, 7314)
	var wallOffsetMS atomic.Int64
	openWithStepClock := func() {
		h.t.Helper()
		h.pclk = newProcessClock(h.clock)
		sclk := &steppableClock{Clock: h.pclk}
		sclk.offsetMS.Store(wallOffsetMS.Load())
		opts := []Option{
			WithClock(sclk),
			WithArenaBytes(64 << 20),
			WithMaxRuns(16 << 10),
			WithAuxSpillAge(10 * time.Second),
			WithWALStore(h.walFS, wal.WithSegmentBytes(256<<10)),
			WithColdStore(h.coldStore, cold.WithSyncIO(true)),
		}
		eng, err := New(opts...)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		h.eng = eng
	}
	openWithStepClock()
	sclk := h.eng.clock.(*steppableClock)

	// Pick keys A and B that land in the exact same idemStripe so B follows A
	// in the same FIFO list after the backward wall-clock jump.
	keyA := "ntp-key-A"
	stripeA := auxStripeIndex(explicitIdemKey(h.acct, keyA))
	keyB := ""
	for n := 0; keyB == ""; n++ {
		cand := fmt.Sprintf("ntp-key-B-%d", n)
		if auxStripeIndex(explicitIdemKey(h.acct, cand)) == stripeA {
			keyB = cand
		}
	}

	// Anchor run C created earlier so SpillAux always has at least one aged
	// entry and advances the spill watermark even if a broken FIFO skipped B.
	idC := h.newID()
	h.create(idC, "ntp-key-C", []byte(`"c"`))

	h.clock.Advance(30 * time.Second)
	idA := h.newID()
	h.create(idA, keyA, []byte(`"a"`))

	// Step wall clock backward by 30s and create B in the same stripe as A.
	wallOffsetMS.Add(-30_000)
	sclk.offsetMS.Store(wallOffsetMS.Load())
	idB := h.newID()
	h.create(idB, keyB, []byte(`"b"`))

	h.makeColdOnly(idC, idA, idB)

	// Advance 35s so B (aged 35s) is <= watermarkExpMS (cutoff - 5s margin = +20s)
	// while A (aged 5s) is still > spillCutoffExpMS (+25s). Without FIFO expiry
	// ordering, A would block SpillAux from spilling B even as C advances the
	// watermark past B.
	h.clock.Advance(35 * time.Second)
	if _, _, err := h.eng.SpillAux(); err != nil {
		t.Fatalf("SpillAux(partial): %v", err)
	}

	hardCrash(t, h.eng, h.pclk, h.walFS, h.coldFS, sim.PowerLossDropAll)
	openWithStepClock()

	for _, tc := range []struct {
		name string
		id   statev2.ID
		key  string
	}{
		{"A", idA, keyA},
		{"B", idB, keyB},
		{"C", idC, "ntp-key-C"},
	} {
		ie, err := h.eng.LookupIdempotency(h.ctx, tc.id, tc.key)
		if err != nil || ie == nil || ie.RunID != tc.id.RunID || ie.IsTombstone {
			t.Fatalf("after partial spill crash: key %s (%s) = (%+v, %v), want live run %s", tc.name, tc.key, ie, err, tc.id.RunID)
		}
	}

	// Also advance past auxSpillAge for A as well, spill, crash, and reopen.
	h.clock.Advance(30 * time.Second)
	if _, _, err := h.eng.SpillAux(); err != nil {
		t.Fatalf("SpillAux(all): %v", err)
	}
	hardCrash(t, h.eng, h.pclk, h.walFS, h.coldFS, sim.PowerLossDropAll)
	openWithStepClock()
	defer func() { _ = h.eng.Close() }()

	if got := h.eng.AuxSpillStats().DiskReads; got != 0 {
		t.Fatalf("after full spill crash: recovery DiskReads = %d, want 0", got)
	}
	for _, tc := range []struct {
		name string
		id   statev2.ID
		key  string
	}{
		{"A", idA, keyA},
		{"B", idB, keyB},
		{"C", idC, "ntp-key-C"},
	} {
		ie, err := h.eng.LookupIdempotency(h.ctx, tc.id, tc.key)
		if err != nil || ie == nil || ie.RunID != tc.id.RunID || ie.IsTombstone {
			t.Fatalf("after full spill crash: key %s (%s) = (%+v, %v), want live run %s", tc.name, tc.key, ie, err, tc.id.RunID)
		}
	}
}
