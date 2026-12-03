package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/statestore"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// crashEnv opens an engine on SimFS with a WAL and a cold store and crashes
// it.  coldStore replaces the cold SimFS when a test wraps it.
type crashEnv struct {
	t         *testing.T
	ctx       context.Context
	clock     *sim.SimClock
	rng       *sim.Rand
	walFS     *sim.SimFS
	coldFS    *sim.SimFS
	coldStore sys.FileStore
	opts      []Option
	pclk      *processClock
	eng       *Engine
	acct      uuid.UUID
	env       uuid.UUID
	app       uuid.UUID
	fn        uuid.UUID
}

func newCrashEnv(t *testing.T, seed uint64, opts ...Option) *crashEnv {
	t.Helper()
	rng := sim.NewRand(seed)
	walFS, coldFS := newTieredSimFS(rng)
	return &crashEnv{
		t:         t,
		ctx:       context.Background(),
		clock:     sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)),
		rng:       rng,
		walFS:     walFS,
		coldFS:    coldFS,
		coldStore: coldFS,
		opts:      opts,
		acct:      rng.NewUUID(),
		env:       rng.NewUUID(),
		app:       rng.NewUUID(),
		fn:        rng.NewUUID(),
	}
}

func (h *crashEnv) open() {
	h.t.Helper()
	h.pclk = newProcessClock(h.clock)
	opts := []Option{
		WithClock(h.pclk),
		WithArenaBytes(64 << 20),
		WithMaxRuns(16 << 10),
		WithKeyTTL(24 * time.Hour),
		WithClaimTTL(24 * time.Hour),
		WithWALStore(h.walFS, wal.WithSegmentBytes(256<<10)),
		WithColdStore(h.coldStore, cold.WithSyncIO(true)),
	}
	eng, err := New(append(opts, h.opts...)...)
	if err != nil {
		h.t.Fatalf("New: %v", err)
	}
	h.eng = eng
}

func (h *crashEnv) crashAndReopen() {
	h.t.Helper()
	hardCrash(h.t, h.eng, h.pclk, h.walFS, h.coldFS, sim.PowerLossDropAll)
	h.open()
}

func (h *crashEnv) newID() statev2.ID {
	return makeTieredID(h.rng, h.clock, h.acct, h.env, h.app, h.fn)
}

func (h *crashEnv) create(id statev2.ID, key string, step []byte) {
	h.t.Helper()
	if _, err := testCreate(h.ctx, h.eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: key}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"test"}`)},
	}); err != nil {
		h.t.Fatalf("Create: %v", err)
	}
	if step != nil {
		if _, err := h.eng.SaveStep(h.ctx, id, "s1", step, 0, ""); err != nil {
			h.t.Fatalf("SaveStep: %v", err)
		}
	}
}

// makeColdOnly flushes id to the cold store and reclaims every WAL record, so
// the cold store is the only copy of the run.
func (h *crashEnv) makeColdOnly(ids ...statev2.ID) {
	h.t.Helper()
	for _, id := range ids {
		if err := h.eng.FlushRun(id.RunID); err != nil {
			h.t.Fatalf("FlushRun: %v", err)
		}
	}
	if err := h.eng.SealActiveColdBlock(); err != nil {
		h.t.Fatalf("SealActiveColdBlock: %v", err)
	}
	if err := h.eng.wal.SealActiveSegment(); err != nil {
		h.t.Fatalf("SealActiveSegment: %v", err)
	}
	if _, err := h.eng.ReclaimWAL(0); err != nil {
		h.t.Fatalf("ReclaimWAL: %v", err)
	}
	if got, want := h.eng.wal.OldestRetainedLSN(), h.eng.wal.LastLSN(); got <= want {
		h.t.Fatalf("OldestRetainedLSN=%d, want above LastLSN=%d", got, want)
	}
}

func (h *crashEnv) mustStep(id statev2.ID, want []byte) {
	h.t.Helper()
	st, err := h.eng.LoadState(h.ctx, id)
	if err != nil {
		h.t.Fatalf("LoadState: %v", err)
	}
	if !bytes.Equal(st.Steps["s1"], want) {
		h.t.Fatalf("step s1 = %q, want %q", st.Steps["s1"], want)
	}
}

// TestTermSurvivesReclaimAndReopen writes at a new term, reclaims every WAL
// record of that term and reopens.  the term must come back from the WAL
// segment header, so writes after the reopen are not rejected as stale.
func TestTermSurvivesReclaimAndReopen(t *testing.T) {
	h := newCrashEnv(t, 7101, WithShardID(3))
	h.open()
	r1 := h.newID()
	h.create(r1, "", []byte(`"r1"`))
	if _, err := h.eng.AppendTermBarrier(5); err != nil {
		t.Fatalf("AppendTermBarrier(5): %v", err)
	}
	// a barrier that the WAL rejects must not change the term.
	for _, term := range []uint64{4, 5} {
		if _, err := h.eng.AppendTermBarrier(term); !errors.Is(err, wal.ErrInvalidTermBarrier) {
			t.Fatalf("AppendTermBarrier(%d) err = %v, want ErrInvalidTermBarrier", term, err)
		}
		if got := h.eng.term.Load(); got != 5 {
			t.Fatalf("term after rejected barrier %d = %d, want 5", term, got)
		}
	}
	r2 := h.newID()
	h.create(r2, "", []byte(`"r2"`))
	h.makeColdOnly(r1, r2)
	if err := h.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	h.open()
	if got := h.eng.term.Load(); got != 5 {
		t.Fatalf("term after reopen = %d, want 5", got)
	}
	r3 := h.newID()
	h.create(r3, "", []byte(`"r3"`))
	if _, err := h.eng.AppendTermBarrier(6); err != nil {
		t.Fatalf("AppendTermBarrier(6) after reopen: %v", err)
	}
	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()
	if got := h.eng.term.Load(); got != 6 {
		t.Fatalf("term after crash = %d, want 6", got)
	}
	for _, id := range []statev2.ID{r1, r2, r3} {
		if ok, err := h.eng.Exists(h.ctx, id); err != nil || !ok {
			t.Fatalf("Exists(%s) = (%v, %v), want (true, nil)", id.RunID, ok, err)
		}
	}
}

// TestMigrateTombstoneWaitsForWAL migrates a run that only the cold store
// has, then makes the cold store write and seal every queued tombstone before
// the WAL record of the Migrate is durable.  after a crash the run must still
// have its durable state.
func TestMigrateTombstoneWaitsForWAL(t *testing.T) {
	h := newCrashEnv(t, 7102, WithWALDelay(time.Hour))
	h.open()
	r1 := h.newID()
	h.create(r1, "K", []byte(`"durable"`))
	h.makeColdOnly(r1)

	if err := testMigrate(h.ctx, h.eng, statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"migrated"}`)},
		Steps:  map[string]json.RawMessage{"s1": json.RawMessage(`"migrated"`)},
	}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if st := h.eng.WALStats(); st.DurableLSN >= st.StagedLSN {
		t.Fatalf("Migrate record is durable: durable=%d staged=%d", st.DurableLSN, st.StagedLSN)
	}
	if _, err := h.eng.cold.FlushTombstones(); err != nil {
		t.Fatalf("cold FlushTombstones: %v", err)
	}
	if err := h.eng.cold.SealActiveBlock(); err != nil {
		t.Fatalf("cold SealActiveBlock: %v", err)
	}

	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()
	h.mustStep(r1, []byte(`"durable"`))
}

// TestDeleteTombstoneWaitsForWAL deletes a run that only the cold store has
// and makes the cold store write and seal every queued tombstone before the
// WAL record of the Delete is durable.  after a crash the run either has its
// state from before the Delete, or it is gone and its key still tombstones it.
func TestDeleteTombstoneWaitsForWAL(t *testing.T) {
	h := newCrashEnv(t, 7103, WithWALDelay(time.Hour))
	h.open()
	r1 := h.newID()
	h.create(r1, "K", []byte(`"durable"`))
	h.makeColdOnly(r1)

	if err := h.eng.Delete(h.ctx, r1); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := h.eng.cold.FlushTombstones(); err != nil {
		t.Fatalf("cold FlushTombstones: %v", err)
	}
	if err := h.eng.cold.SealActiveBlock(); err != nil {
		t.Fatalf("cold SealActiveBlock: %v", err)
	}

	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()
	ok, err := h.eng.Exists(h.ctx, r1)
	if err != nil {
		t.Fatalf("Exists: %v", err)
	}
	if ok {
		h.mustStep(r1, []byte(`"durable"`))
		return
	}
	ie, err := testLookupIdem(h.ctx, h.eng, r1, "K")
	if err != nil || ie == nil || !ie.IsTombstone || ie.RunID != r1.RunID {
		t.Fatalf("key of deleted run = (%+v, %v), want a tombstone for %s", ie, err, r1.RunID)
	}
	r2 := h.newID()
	st, err := testCreate(h.ctx, h.eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r2,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"again"}`)},
	})
	if !errors.Is(err, statestore.ErrTombstoned) || st.Metadata.ID.RunID != r1.RunID {
		t.Fatalf("Create with the key of deleted run = (%s, %v), want ErrIdentifierTombstone for %s", st.Metadata.ID.RunID, err, r1.RunID)
	}
}

// TestDefragKeepsRunWithPendingTombstone deletes or migrates a run that only
// the cold store has, then defrags its block before the WAL record is durable.
// defrag must keep the record, because a crash rolls the run back.
func TestDefragKeepsRunWithPendingTombstone(t *testing.T) {
	cases := []struct {
		name     string
		stepSize int
		migrate  bool
		delta    bool
	}{
		{
			name:     "DeleteNormal",
			stepSize: 64,
		},
		{
			name:     "DeleteManifest",
			stepSize: 300 << 10,
		},
		{
			name:     "DeleteManifestDelta",
			stepSize: 300 << 10,
			delta:    true,
		},
		{
			name:     "MigrateNormal",
			stepSize: 64,
			migrate:  true,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newCrashEnv(t, 7110+uint64(i), WithWALDelay(time.Hour))
			h.open()
			r1 := h.newID()
			step := makeIncompressibleJSONString(h.rng, tc.stepSize)
			h.create(r1, "", step)
			if tc.delta {
				// the second flush appends a delta segment to the Manifest.
				if err := h.eng.FlushRun(r1.RunID); err != nil {
					t.Fatalf("FlushRun: %v", err)
				}
				if _, err := h.eng.SaveStep(h.ctx, r1, "s2", []byte(`"delta"`), 0, ""); err != nil {
					t.Fatalf("SaveStep: %v", err)
				}
			}
			h.makeColdOnly(r1)

			if tc.migrate {
				if err := testMigrate(h.ctx, h.eng, statev2.MigrateState{
					Metadata: statev2.Metadata{
						ID:     r1,
						Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2}),
					},
					Events: []json.RawMessage{json.RawMessage(`{"name":"migrated"}`)},
				}); err != nil {
					t.Fatalf("Migrate: %v", err)
				}
			} else if err := h.eng.Delete(h.ctx, r1); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if len(h.eng.cold.DefragEligible()) == 0 {
				t.Fatalf("no cold block is eligible for defrag")
			}
			for j := 0; j < 4; j++ {
				if _, err := h.eng.DefragStep(); err != nil {
					break
				}
			}

			h.crashAndReopen()
			defer func() { _ = h.eng.Close() }()
			h.mustStep(r1, step)
			if tc.delta {
				steps, err := h.eng.LoadSteps(h.ctx, r1)
				if err != nil || string(steps["s2"]) != `"delta"` {
					t.Fatalf("delta step s2 = (%q, %v), want %q", steps["s2"], err, `"delta"`)
				}
			}
		})
	}
}

// coldSyncGate wraps the cold FileStore.  while it is parked, every Fdatasync
// waits for unpark.  it records a parked Fdatasync that runs inside Delete or
// Migrate, which shows that a foreground call flushed the cold store.
type coldSyncGate struct {
	sys.FileStore
	mu         sync.Mutex
	parked     bool
	release    chan struct{}
	entered    chan struct{}
	enterOnce  sync.Once
	foreground atomic.Bool
}

func newColdSyncGate(fs sys.FileStore) *coldSyncGate {
	return &coldSyncGate{
		FileStore: fs,
		release:   make(chan struct{}),
		entered:   make(chan struct{}),
	}
}

func (g *coldSyncGate) park() {
	g.mu.Lock()
	g.parked = true
	g.mu.Unlock()
}

func (g *coldSyncGate) unpark() {
	g.mu.Lock()
	if g.parked {
		g.parked = false
		close(g.release)
	}
	g.mu.Unlock()
}

func (g *coldSyncGate) Open(name string) (sys.File, error) {
	f, err := g.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &coldSyncGateFile{
		File: f,
		gate: g,
	}, nil
}

type coldSyncGateFile struct {
	sys.File
	gate *coldSyncGate
}

func (f *coldSyncGateFile) Fdatasync() error {
	g := f.gate
	g.mu.Lock()
	parked, release := g.parked, g.release
	g.mu.Unlock()
	if parked {
		buf := make([]byte, 64<<10)
		stack := buf[:runtime.Stack(buf, false)]
		if bytes.Contains(stack, []byte("(*Engine).Delete(")) || bytes.Contains(stack, []byte("(*Engine).migrateInternal(")) {
			g.foreground.Store(true)
		}
		g.enterOnce.Do(func() { close(g.entered) })
		<-release
	}
	return f.File.Fdatasync()
}

// createColdRuns creates n runs and flushes all of them to the cold store.
func (h *crashEnv) createColdRuns(n int) []statev2.ID {
	h.t.Helper()
	ids := make([]statev2.ID, n)
	for i := range ids {
		ids[i] = h.newID()
		h.create(ids[i], "", nil)
	}
	h.clock.Advance(2 * time.Second)
	if got, err := h.eng.FlushAgedRuns(); err != nil || got != n {
		h.t.Fatalf("FlushAgedRuns = (%d, %v), want (%d, nil)", got, err, n)
	}
	return ids
}

// TestDeleteLeavesTombstoneFlushToFlusher parks every cold Fdatasync and
// deletes more cold runs than one tombstone page holds.  each Delete must
// return while the background flusher waits in Fdatasync, and the flusher
// must make the tombstones durable once the disk continues.
func TestDeleteLeavesTombstoneFlushToFlusher(t *testing.T) {
	h := newCrashEnv(t, 7120, WithFlushAge(time.Second))
	gate := newColdSyncGate(h.coldFS)
	h.coldStore = gate
	h.open()
	ids := h.createColdRuns(3 * cold.MaxTombstonesPerPage)

	gate.park()
	defer gate.unpark()
	done := make(chan error, 1)
	go func() {
		for _, id := range ids {
			if err := h.eng.Delete(h.ctx, id); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Delete: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Delete calls did not return while the cold Fdatasync was parked")
	}
	select {
	case <-gate.entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("the tombstone flusher did not start a cold Fdatasync")
	}
	if gate.foreground.Load() {
		t.Fatalf("a Delete call flushed the cold store")
	}
	gate.unpark()

	deadline := time.Now().Add(10 * time.Second)
	for h.eng.hasUnpersistedColdDeletes() {
		if time.Now().After(deadline) {
			t.Fatalf("the flusher left %d tombstones pending", h.eng.cold.PendingTombstones())
		}
		h.clock.Advance(coldTombFlushInterval)
		time.Sleep(time.Millisecond)
	}
	if err := h.eng.wal.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if _, err := h.eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()
	for _, id := range ids {
		if ok, err := h.eng.Exists(h.ctx, id); err != nil || ok {
			t.Fatalf("Exists(%s) after crash = (%v, %v), want (false, nil)", id.RunID, ok, err)
		}
	}
}

// TestDeleteWaitsAtTombstoneCap parks every cold Fdatasync while the WAL
// keeps every Delete record in memory.  the Delete that fills the pending
// tombstone cap waits for the flusher and does not flush the cold store.
// Close then releases the waiter and stops the flusher.
func TestDeleteWaitsAtTombstoneCap(t *testing.T) {
	h := newCrashEnv(t, 7121, WithFlushAge(time.Second), WithWALDelay(time.Hour))
	h.opts = append(h.opts, WithWALStore(h.walFS, wal.WithMaxBatchBytes(64<<20)))
	gate := newColdSyncGate(h.coldFS)
	h.coldStore = gate
	h.open()
	ids := h.createColdRuns(coldTombHardCap + cold.MaxTombstonesPerPage)

	gate.park()
	defer gate.unpark()
	var deleted atomic.Int64
	done := make(chan error, 1)
	go func() {
		for _, id := range ids {
			if err := h.eng.Delete(h.ctx, id); err != nil {
				done <- err
				return
			}
			deleted.Add(1)
		}
		done <- nil
	}()
	select {
	case <-gate.entered:
	case err := <-done:
		t.Fatalf("all Delete calls returned (err=%v) while the cold Fdatasync was parked", err)
	case <-time.After(10 * time.Second):
		t.Fatalf("no cold Fdatasync started")
	}
	if gate.foreground.Load() {
		t.Fatalf("a Delete call flushed the cold store")
	}
	select {
	case err := <-done:
		t.Fatalf("all Delete calls returned (err=%v) while the flusher was parked", err)
	case <-time.After(20 * time.Millisecond):
	}
	if n := deleted.Load(); n < coldTombHardCap-1 || n >= int64(len(ids)) {
		t.Fatalf("%d Delete calls returned, want the call at the cap of %d to wait", n, coldTombHardCap)
	}

	closed := make(chan error, 1)
	go func() { closed <- h.eng.Close() }()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, ErrEngineClosed) {
			t.Fatalf("Delete: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Close did not release the Delete that waits for the flusher")
	}
	gate.unpark()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Close did not return")
	}

	h.open()
	defer func() { _ = h.eng.Close() }()
	n := int(deleted.Load())
	for i, id := range ids {
		ok, err := h.eng.Exists(h.ctx, id)
		if err != nil {
			t.Fatalf("Exists: %v", err)
		}
		if i < n && ok {
			t.Fatalf("run %d exists after its Delete returned", i)
		}
		if i > n && !ok {
			t.Fatalf("run %d is gone but was never deleted", i)
		}
	}
}

// TestFlushAgedRunsOnePass ages many hot runs and some woken cold runs
// together.  one FlushAgedRuns pass must flush all of them, and the woken
// runs must not split the batches of hot runs into extra cold Fdatasyncs.
func TestFlushAgedRunsOnePass(t *testing.T) {
	const (
		hotRuns   = 2000
		deltaRuns = 16
	)
	h := newCrashEnv(t, 7130, WithFlushAge(time.Minute))
	h.open()
	defer func() { _ = h.eng.Close() }()

	deltas := make([]statev2.ID, deltaRuns)
	for i := range deltas {
		deltas[i] = h.newID()
		h.create(deltas[i], "", []byte(`"base"`))
		if err := h.eng.FlushRun(deltas[i].RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
		if _, err := h.eng.SaveStep(h.ctx, deltas[i], "s2", []byte(`"delta"`), 0, ""); err != nil {
			t.Fatalf("SaveStep: %v", err)
		}
		if ent, _ := h.eng.IndexLookup(deltas[i].RunID); ent.TierState != TierColdWithHotDelta {
			t.Fatalf("woken run tier = %d, want TierColdWithHotDelta", ent.TierState)
		}
	}
	hot := make([]statev2.ID, hotRuns)
	for i := range hot {
		hot[i] = h.newID()
		h.create(hot[i], "", []byte(fmt.Sprintf(`"hot-%d"`, i)))
	}
	h.clock.Advance(2 * time.Minute)

	before := h.coldFS.Stats().FdatasyncCount
	got, err := h.eng.FlushAgedRuns()
	if err != nil {
		t.Fatalf("FlushAgedRuns: %v", err)
	}
	syncs := h.coldFS.Stats().FdatasyncCount - before
	if got != hotRuns+deltaRuns {
		t.Fatalf("FlushAgedRuns flushed %d runs, want %d", got, hotRuns+deltaRuns)
	}
	for _, id := range append(hot, deltas...) {
		if ent, _ := h.eng.IndexLookup(id.RunID); ent.TierState != TierCold {
			t.Fatalf("run %s tier = %d after one pass, want TierCold", id.RunID, ent.TierState)
		}
	}
	if max := int64(deltaRuns + 16); syncs > max {
		t.Fatalf("FlushAgedRuns made %d cold Fdatasyncs, want at most %d", syncs, max)
	}
	t.Logf("cold Fdatasyncs %d", syncs)
}
