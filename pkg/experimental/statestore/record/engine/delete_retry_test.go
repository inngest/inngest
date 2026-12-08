package engine

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// startUncommittedDelete creates a committed run and then deletes it while the
// replication hook does not commit.  it returns the run's create request and
// the WAL state before and after the Delete record.
func startUncommittedDelete(t *testing.T, m *markerTestEngine, seed uint64) (cs record.CreateRecordReq, term, committed, hash, delLSN uint64) {
	t.Helper()
	ctx := context.Background()
	id := makeFenceTestRunID(seed)
	cs = makeFenceTestCreateState(id, "delete-retry")
	if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
		t.Fatalf("Create: %v", err)
	}
	term, committed, _, hash = m.eng.WALState()

	m.commit.Store(false)
	requireOutcomeUnknown(t, "Delete", engDelete(ctx, m.eng, id))
	_, delLSN, _, _ = m.eng.WALState()
	if delLSN <= committed {
		t.Fatalf("Delete LSN = %d, want above the commit point %d", delLSN, committed)
	}
	return cs, term, committed, hash, delLSN
}

// TestRetriedDeleteWaitsForFirstDeleteCommit checks that a retried Delete
// returns only after the first Delete record commits, and that it returns the
// tombstone info the first Delete did not return.
func TestRetriedDeleteWaitsForFirstDeleteCommit(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 9300)
	cs, _, _, _, delLSN := startUncommittedDelete(t, m, 9301)
	req := record.DeleteRecordReq{ID: cs.ID}

	shortCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	infos, err := m.eng.DeleteRecordWithInfo(shortCtx, req)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("retried Delete before commit: infos=%d err=%v, want a wait for LSN %d", len(infos), err, delLSN)
	}

	type result struct {
		infos []DeletedTombstoneInfo
		err   error
	}
	done := make(chan result, 1)
	go func() {
		infos, err := m.eng.DeleteRecordWithInfo(ctx, req)
		done <- result{
			infos: infos,
			err:   err,
		}
	}()
	select {
	case r := <-done:
		t.Fatalf("retried Delete returned before commit: infos=%d err=%v", len(r.infos), r.err)
	case <-time.After(100 * time.Millisecond):
	}

	m.eng.SetCommittedLSN(delLSN)
	var r result
	select {
	case r = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("retried Delete did not return after the Delete record committed")
	}
	if r.err != nil {
		t.Fatalf("retried Delete after commit: %v", r.err)
	}
	if len(r.infos) != 1 || r.infos[0].RunID != cs.ID {
		t.Fatalf("retried Delete infos = %+v, want one entry for run %s", r.infos, cs.ID)
	}

	// a Delete of a run whose Delete is committed returns at once and sends
	// the tombstone info again.
	m.commit.Store(true)
	infos, err = m.eng.DeleteRecordWithInfo(ctx, req)
	if err != nil || len(infos) != 1 || infos[0].RunID != cs.ID {
		t.Fatalf("Delete of a deleted run: infos=%+v err=%v, want one entry for run %s", infos, err, cs.ID)
	}
	infos, err = m.eng.DeleteRecordWithInfo(ctx, record.DeleteRecordReq{
		ID:         cs.ID,
		SkipOutbox: true,
	})
	if err != nil || len(infos) != 0 {
		t.Fatalf("Delete of a deleted run with SkipOutbox: infos=%+v err=%v, want none", infos, err)
	}
	if ok, err := m.eng.RecordExists(ctx, cs.ID); err != nil || ok {
		t.Fatalf("run after committed Delete: exists=%v err=%v", ok, err)
	}
}

// TestRetriedDeleteFailsWhenFirstDeleteIsTruncated checks that a retried
// Delete that waits on a Delete record returns an error when a failover
// truncates that record, and that the run is live after the truncate.
func TestRetriedDeleteFailsWhenFirstDeleteIsTruncated(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 9310)
	cs, term, committed, hash, _ := startUncommittedDelete(t, m, 9311)

	done := make(chan error, 1)
	go func() {
		done <- engDelete(ctx, m.eng, cs.ID)
	}()
	select {
	case err := <-done:
		t.Fatalf("retried Delete returned before commit: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	m.rollBackTo(t, term, committed, hash)
	select {
	case err := <-done:
		if !errors.Is(err, ErrFenced) {
			t.Fatalf("retried Delete during a truncate: err = %v, want ErrFenced", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retried Delete did not return after the engine was fenced")
	}

	if ok, err := m.eng.RecordExists(ctx, cs.ID); err != nil || !ok {
		t.Fatalf("run after truncate of its Delete: exists=%v err=%v", ok, err)
	}
	infos, err := m.eng.DeleteRecordWithInfo(ctx, record.DeleteRecordReq{ID: cs.ID})
	if err != nil || len(infos) != 1 {
		t.Fatalf("Delete after truncate: infos=%d err=%v, want one entry", len(infos), err)
	}
	if ok, err := m.eng.RecordExists(ctx, cs.ID); err != nil || ok {
		t.Fatalf("run after second Delete: exists=%v err=%v", ok, err)
	}
}

// TestMutationOnUncommittedDeleteWaits checks that a write to a run whose
// Delete record is not committed waits for that commit.  it returns not-found
// once the Delete commits, and succeeds when a truncate removes the Delete.
func TestMutationOnUncommittedDeleteWaits(t *testing.T) {
	ctx := context.Background()
	step := []byte(`{"data":"step"}`)

	t.Run("delete commits", func(t *testing.T) {
		m := newMarkerTestEngine(t, 9320)
		cs, _, _, _, delLSN := startUncommittedDelete(t, m, 9321)

		shortCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		_, err := engAppendItem(shortCtx, m.eng, cs.ID, "step-1", step, 0)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("AppendItem before the Delete commits: err = %v, want a wait for LSN %d", err, delLSN)
		}

		m.eng.SetCommittedLSN(delLSN)
		if _, err := engAppendItem(ctx, m.eng, cs.ID, "step-1", step, 0); !errors.Is(err, statestore.ErrNotFound) {
			t.Fatalf("AppendItem after the Delete commits: err = %v, want ErrNotFound", err)
		}
	})

	t.Run("delete truncated", func(t *testing.T) {
		m := newMarkerTestEngine(t, 9330)
		cs, term, committed, hash, _ := startUncommittedDelete(t, m, 9331)
		m.rollBackTo(t, term, committed, hash)
		if _, err := engAppendItem(ctx, m.eng, cs.ID, "step-1", step, 0); err != nil {
			t.Fatalf("AppendItem after truncate of the Delete: %v", err)
		}
	})
}

// coldReadGateFS stops the first cold file read after armed is set.  the read
// signals entered and continues when release is closed.  a test uses it to
// stop a caller after it unlocks the sprig for a cold read.
type coldReadGateFS struct {
	*sim.SimFS
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (g *coldReadGateFS) Open(name string) (sys.File, error) {
	f, err := g.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &coldReadGateFile{
		File: f,
		g:    g,
	}, nil
}

type coldReadGateFile struct {
	sys.File
	g *coldReadGateFS
}

func (f *coldReadGateFile) Pread(p []byte, off int64) (int, error) {
	if f.g.armed.CompareAndSwap(true, false) {
		close(f.g.entered)
		<-f.g.release
	}
	return f.File.Pread(p, off)
}

// newColdGateTestEngine is newMarkerTestEngine with its cold store behind a
// coldReadGateFS.
func newColdGateTestEngine(t *testing.T, seed uint64) (*markerTestEngine, *coldReadGateFS) {
	t.Helper()
	m := &markerTestEngine{
		clk:    sim.NewSimClock(time.Unix(1_760_900_000, 0)),
		walFS:  sim.NewSimFS(sim.NewRand(seed)),
		coldFS: sim.NewSimFS(sim.NewRand(seed + 1)),
	}
	g := &coldReadGateFS{
		SimFS:   m.coldFS,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	m.commit.Store(true)
	hook := fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
		if !m.commit.Load() {
			return context.Canceled
		}
		m.eng.SetCommittedLSN(rec.LSN)
		return nil
	})
	eng, err := New(
		WithClock(m.clk),
		WithShardID(1),
		WithArenaBytes(16<<20),
		WithMaxRuns(512),
		WithWALStore(m.walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		WithColdStore(g, cold.WithSyncIO(true)),
		WithKeyTTL(24*time.Hour),
		WithCommitTracking(true),
		WithReplicationHook(hook),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	m.eng = eng
	m.eng.SetTerm(1)
	t.Cleanup(func() { _ = m.eng.Close() })
	return m, g
}

// deleteDuringColdRead creates a committed run in TierCold and starts op.  while
// op is stopped in its cold read, a Delete writes the run's tombstone and its
// record does not commit.  it then lets op continue and checks that op waits.
// it returns op's result channel, the WAL state before the Delete and the
// Delete's LSN.
func deleteDuringColdRead(t *testing.T, m *markerTestEngine, g *coldReadGateFS, seed uint64, op func(id ulid.ULID) error) (done chan error, id ulid.ULID, term, committed, hash, delLSN uint64) {
	t.Helper()
	ctx := context.Background()
	cs := makeFenceTestCreateState(makeFenceTestRunID(seed), "delete-retry-cold")
	if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(cs.ID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	if ent, ok := m.eng.IndexLookup(cs.ID); !ok || ent.TierState() != TierCold {
		t.Fatalf("run tier = %d found=%v, want TierCold", ent.TierState(), ok)
	}
	term, committed, _, hash = m.eng.WALState()

	m.commit.Store(false)
	g.armed.Store(true)
	done = make(chan error, 1)
	go func() {
		done <- op(cs.ID)
	}()
	select {
	case <-g.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("op did not reach its cold read")
	}
	requireOutcomeUnknown(t, "Delete", engDelete(ctx, m.eng, cs.ID))
	_, delLSN, _, _ = m.eng.WALState()
	if delLSN <= committed {
		t.Fatalf("Delete LSN = %d, want above the commit point %d", delLSN, committed)
	}
	close(g.release)

	select {
	case err := <-done:
		t.Fatalf("op returned before the Delete committed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	return done, cs.ID, term, committed, hash, delLSN
}

// TestRetriedDeleteOfColdRunWaitsAfterColdRead checks that a Delete of a cold
// run waits for a Delete that writes its tombstone while the first Delete
// reads cold storage.
func TestRetriedDeleteOfColdRunWaitsAfterColdRead(t *testing.T) {
	ctx := context.Background()

	t.Run("delete commits", func(t *testing.T) {
		m, g := newColdGateTestEngine(t, 9340)
		var infos []DeletedTombstoneInfo
		done, id, _, _, _, delLSN := deleteDuringColdRead(t, m, g, 9341, func(id ulid.ULID) error {
			var err error
			infos, err = m.eng.DeleteRecordWithInfo(ctx, record.DeleteRecordReq{ID: id})
			return err
		})

		m.eng.SetCommittedLSN(delLSN)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Delete after the other Delete commits: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Delete did not return after the other Delete committed")
		}
		if len(infos) != 1 || infos[0].RunID != id {
			t.Fatalf("Delete infos = %+v, want one entry for run %s", infos, id)
		}
	})

	t.Run("delete truncated", func(t *testing.T) {
		m, g := newColdGateTestEngine(t, 9350)
		done, id, term, committed, hash, _ := deleteDuringColdRead(t, m, g, 9351, func(id ulid.ULID) error {
			return engDelete(ctx, m.eng, id)
		})

		m.rollBackTo(t, term, committed, hash)
		select {
		case err := <-done:
			if !errors.Is(err, ErrFenced) {
				t.Fatalf("Delete during a truncate: err = %v, want ErrFenced", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Delete did not return after the engine was fenced")
		}
		if ok, err := m.eng.RecordExists(ctx, id); err != nil || !ok {
			t.Fatalf("run after truncate of its Delete: exists=%v err=%v", ok, err)
		}
	})
}

// TestColdRunMutationWaitsForDeleteAfterColdRead checks that a write to a cold
// run waits for a Delete that writes its tombstone while the write reads cold
// storage.
func TestColdRunMutationWaitsForDeleteAfterColdRead(t *testing.T) {
	ctx := context.Background()
	step := []byte(`{"data":"step"}`)
	appendStep := func(m *markerTestEngine) func(id ulid.ULID) error {
		return func(id ulid.ULID) error {
			_, err := engAppendItem(ctx, m.eng, id, "step-1", step, 0)
			return err
		}
	}

	t.Run("delete commits", func(t *testing.T) {
		m, g := newColdGateTestEngine(t, 9360)
		done, _, _, _, _, delLSN := deleteDuringColdRead(t, m, g, 9361, appendStep(m))

		m.eng.SetCommittedLSN(delLSN)
		select {
		case err := <-done:
			if !errors.Is(err, statestore.ErrNotFound) {
				t.Fatalf("AppendItem after the Delete commits: err = %v, want ErrNotFound", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("AppendItem did not return after the Delete committed")
		}
	})

	t.Run("delete truncated", func(t *testing.T) {
		m, g := newColdGateTestEngine(t, 9370)
		done, id, term, committed, hash, _ := deleteDuringColdRead(t, m, g, 9371, appendStep(m))

		m.rollBackTo(t, term, committed, hash)
		select {
		case err := <-done:
			if !errors.Is(err, ErrFenced) {
				t.Fatalf("AppendItem during a truncate: err = %v, want ErrFenced", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("AppendItem did not return after the engine was fenced")
		}
		if _, err := engAppendItem(ctx, m.eng, id, "step-1", step, 0); err != nil {
			t.Fatalf("AppendItem after truncate of the Delete: %v", err)
		}
	})
}
