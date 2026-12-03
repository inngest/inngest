package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// markerTestEngine is an engine with commit tracking and a replication hook.
// while commit is false, the hook does not commit a record and returns
// context.Canceled, the same as a caller that stops waiting for the quorum.
type markerTestEngine struct {
	eng    *Engine
	clk    *sim.SimClock
	walFS  *sim.SimFS
	coldFS *sim.SimFS
	auxFS  *sim.SimFS
	commit atomic.Bool
}

func newMarkerTestEngine(t *testing.T, seed uint64) *markerTestEngine {
	t.Helper()
	m := &markerTestEngine{
		clk:    sim.NewSimClock(time.Unix(1_760_900_000, 0)),
		walFS:  sim.NewSimFS(sim.NewRand(seed)),
		coldFS: sim.NewSimFS(sim.NewRand(seed + 1)),
		auxFS:  sim.NewSimFS(sim.NewRand(seed + 2)),
	}
	m.commit.Store(true)
	m.eng = m.open(t, false)
	m.eng.SetTerm(1)
	t.Cleanup(func() {
		if m.eng != nil {
			_ = m.eng.Close()
		}
	})
	return m
}

func (m *markerTestEngine) open(t *testing.T, startFenced bool) *Engine {
	t.Helper()
	hook := fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
		if !m.commit.Load() {
			return context.Canceled
		}
		m.eng.SetCommittedLSN(rec.LSN)
		return nil
	})
	opts := []Option{
		WithClock(m.clk),
		WithShardID(1),
		WithArenaBytes(16 << 20),
		WithMaxRuns(512),
		WithAuxMaxEntries(1024),
		WithWALStore(m.walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		WithColdStore(m.coldFS, cold.WithSyncIO(true)),
		WithAuxSpillStore(m.auxFS),
		WithClaimTTL(2 * time.Hour),
		WithCommitTracking(true),
		WithReplicationHook(hook),
	}
	if startFenced {
		opts = append(opts, WithStartFenced(true))
	}
	eng, err := New(opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng
}

// fillCommittedWAL writes committed records for a filler run and flushes it to
// cold, so the WAL has sealed segments that only the run under test can pin.
func (m *markerTestEngine) fillCommittedWAL(t *testing.T, ctx context.Context, seed uint64) {
	t.Helper()
	filler := makeFenceTestRunID(seed)
	if _, err := m.eng.Create(ctx, makeFenceTestCreateState(filler, "marker-filler")); err != nil {
		t.Fatalf("Create filler: %v", err)
	}
	for ver := 3; ver < 40; ver++ {
		if err := m.eng.UpdateMetadata(ctx, filler, statev2.MutableConfig{
			RequestVersion: ver,
			StartedAt:      time.Unix(1_700_000_000, 0).UTC(),
		}); err != nil {
			t.Fatalf("UpdateMetadata filler %d: %v", ver, err)
		}
	}
	if err := m.eng.FlushRun(filler.RunID); err != nil {
		t.Fatalf("FlushRun filler: %v", err)
	}
}

// rollBackTo truncates the WAL to the committed tip and rebuilds the engine
// from cold, the aux spill store and the WAL, as a deposed primary does.
func (m *markerTestEngine) rollBackTo(t *testing.T, term, lsn, hash uint64) {
	t.Helper()
	if _, _, _, err := m.eng.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if err := m.eng.TruncateWAL(term, lsn, hash); err != nil {
		t.Fatalf("TruncateWAL(%d): %v", lsn, err)
	}
	if err := m.eng.RebuildFromWAL(lsn); err != nil {
		t.Fatalf("RebuildFromWAL(%d): %v", lsn, err)
	}
	m.commit.Store(true)
	m.eng.Unfence(term)
}

func requireOutcomeUnknown(t *testing.T, op string, err error) {
	t.Helper()
	if !errors.Is(err, ErrMutationOutcomeUnknown) || !errors.Is(err, context.Canceled) {
		t.Fatalf("%s: err = %v, want ErrMutationOutcomeUnknown with context.Canceled", op, err)
	}
}

// snapshotMustWait checks that FlushDirtyForSnapshot(snapLSN) does not finish
// while a record above snapLSN that changed a committed run is not committed.
func snapshotMustWait(t *testing.T, eng *Engine, snapLSN uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := eng.FlushDirtyForSnapshot(ctx, snapLSN, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("FlushDirtyForSnapshot(%d) = %v, want it to wait for the uncommitted record", snapLSN, err)
	}
}

// TestFixMarkers_UncommittedRecordKeepsCommittedState checks that an
// uncommitted Delete, Migrate or claim renew record does not let a snapshot or
// WAL reclaim drop the committed state that the record replaces.
func TestFixMarkers_UncommittedRecordKeepsCommittedState(t *testing.T) {
	t.Run("hot delete", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9100)
		id := makeFenceTestRunID(9101)
		if _, err := m.eng.Create(ctx, makeFenceTestCreateState(id, "marker-delete")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		createLSN := m.eng.CommittedLSN()
		m.fillCommittedWAL(t, ctx, 9102)
		term, committed, _, hash := m.eng.WALState()
		if cp := m.eng.CheckpointLSN(); cp != createLSN {
			t.Fatalf("CheckpointLSN before Delete = %d, want %d", cp, createLSN)
		}

		m.commit.Store(false)
		requireOutcomeUnknown(t, "Delete", m.eng.Delete(ctx, id))

		if cp := m.eng.CheckpointLSN(); cp > createLSN {
			t.Errorf("CheckpointLSN after uncommitted Delete = %d, want <= %d", cp, createLSN)
		}
		snapshotMustWait(t, m.eng, committed)
		if _, err := m.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}

		m.rollBackTo(t, term, committed, hash)
		if ok, err := m.eng.Exists(ctx, id); err != nil || !ok {
			t.Fatalf("committed run after rollback of its Delete: exists=%v err=%v", ok, err)
		}
	})

	t.Run("hot migrate", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9110)
		id := makeFenceTestRunID(9111)
		cs := makeFenceTestCreateState(id, "marker-migrate")
		if _, err := m.eng.Create(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		createLSN := m.eng.CommittedLSN()
		m.fillCommittedWAL(t, ctx, 9112)
		term, committed, _, hash := m.eng.WALState()

		m.commit.Store(false)
		requireOutcomeUnknown(t, "Migrate", m.eng.Migrate(ctx, statev2.MigrateState{
			Metadata: cs.Metadata,
			Events:   []json.RawMessage{json.RawMessage(`{"name":"test/migrated","data":{}}`)},
		}))

		if cp := m.eng.CheckpointLSN(); cp > createLSN {
			t.Errorf("CheckpointLSN after uncommitted Migrate = %d, want <= %d", cp, createLSN)
		}
		snapshotMustWait(t, m.eng, committed)
		if _, err := m.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}

		m.rollBackTo(t, term, committed, hash)
		st, err := m.eng.LoadState(ctx, id)
		if err != nil {
			t.Fatalf("committed run after rollback of its Migrate: %v", err)
		}
		if len(st.Events) != 1 || !strings.Contains(string(st.Events[0]), "test/event") {
			t.Fatalf("events after rollback = %s, want the created event", st.Events)
		}
	})

	t.Run("renew claim replayed at restart", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9125)
		id := makeFenceTestRunID(9126)
		md := statev2.Metadata{ID: id}
		claim, err := m.eng.ClaimFinalization(ctx, md)
		if err != nil || !claim.Claimed() {
			t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
		}
		ck := claimKeyForMetadata(md)
		st := m.eng.claims.stripeFor(ck)
		st.mu.Lock()
		token := st.slots[st.findSlotLocked(ck)].token
		st.mu.Unlock()
		m.fillCommittedWAL(t, ctx, 9127)
		term, committed, _, hash := m.eng.WALState()

		m.commit.Store(false)
		err = writeClaimRenewRecord(ctx, m.eng, md, token, m.clk.NowMS()+(3*time.Hour).Milliseconds())
		requireOutcomeUnknown(t, "write renew record", err)
		if err := m.eng.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		m.eng = m.open(t, true)
		if got := m.eng.CommittedLSN(); got != committed {
			t.Fatalf("CommittedLSN after restart = %d, want %d", got, committed)
		}
		m.eng.Unfence(term)
		if _, err := m.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}

		m.rollBackTo(t, term, committed, hash)
		other, err := m.eng.ClaimFinalization(ctx, md)
		if err != nil {
			t.Fatalf("ClaimFinalization after rollback: %v", err)
		}
		if other.Claimed() {
			t.Fatalf("a second ClaimFinalization took the committed claim after rollback of its replayed renew")
		}
	})
}

// TestFixMarkers_ReplayedUncommittedTailBlocksReads checks that after a restart
// a read of a run waits for the commit of a replayed record above the commit
// point, the same as after a live write.
func TestFixMarkers_ReplayedUncommittedTailBlocksReads(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 9130)
	id := makeFenceTestRunID(9131)
	if _, err := m.eng.Create(ctx, makeFenceTestCreateState(id, "marker-replay")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	createLSN := m.eng.CommittedLSN()
	m.commit.Store(false)
	requireOutcomeUnknown(t, "UpdateMetadata", m.eng.UpdateMetadata(ctx, id, statev2.MutableConfig{
		RequestVersion: 77,
		StartedAt:      time.Unix(1_700_000_000, 0).UTC(),
	}))
	_, tailLSN, _, _ := m.eng.WALState()
	if err := m.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	m.eng = m.open(t, true)
	m.eng.SetCommittedLSN(createLSN)
	if got := m.eng.CommittedLSN(); got >= tailLSN {
		t.Fatalf("CommittedLSN after restart = %d, want < %d", got, tailLSN)
	}
	m.eng.Unfence(1)

	readCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	md, err := m.eng.LoadMetadata(readCtx, id)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LoadMetadata before the tail commits: RequestVersion=%d err=%v, want a wait for LSN %d", md.Config.RequestVersion, err, tailLSN)
	}

	m.eng.SetCommittedLSN(tailLSN)
	md, err = m.eng.LoadMetadata(ctx, id)
	if err != nil || md.Config.RequestVersion != 77 {
		t.Fatalf("LoadMetadata after the tail commits: RequestVersion=%d err=%v, want 77", md.Config.RequestVersion, err)
	}
}

// TestFixMarkers_UncommittedColdDeleteLeavesColdStore checks that a Delete or
// Migrate of a cold manifest run changes the cold store only after its record
// commits, also when the caller stops waiting first.
func TestFixMarkers_UncommittedColdDeleteLeavesColdStore(t *testing.T) {
	cases := []struct {
		name string
		op   func(ctx context.Context, eng *Engine, cs statev2.CreateState) error
	}{
		{
			name: "delete",
			op: func(ctx context.Context, eng *Engine, cs statev2.CreateState) error {
				return eng.Delete(ctx, cs.Metadata.ID)
			},
		},
		{
			name: "migrate",
			op: func(ctx context.Context, eng *Engine, cs statev2.CreateState) error {
				return eng.Migrate(ctx, statev2.MigrateState{
					Metadata: cs.Metadata,
					Events:   cs.Events,
				})
			},
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			seed := uint64(9140 + 10*i)
			m := newMarkerTestEngine(t, seed)
			id := makeFenceTestRunID(seed + 1)
			cs := makeFenceTestCreateState(id, "marker-cold-"+tc.name)
			if _, err := m.eng.Create(ctx, cs); err != nil {
				t.Fatalf("Create: %v", err)
			}
			big, _ := json.Marshal(strings.Repeat("x", 300<<10))
			if _, err := m.eng.SaveStep(ctx, id, "big", big); err != nil {
				t.Fatalf("SaveStep: %v", err)
			}
			if err := m.eng.FlushRun(id.RunID); err != nil {
				t.Fatalf("FlushRun: %v", err)
			}
			sp, bi, _ := m.eng.index.tryRLockSprig(id.RunID)
			_, ent, found := sp.findLocked(bi, id.RunID)
			loc := cold.ColdLoc(ent.ColdLoc)
			sp.mu.RUnlock()
			blockID, _, _, isManifest, _ := cold.DecodeColdLoc(loc)
			if !found || !isManifest {
				t.Fatalf("run is not a cold manifest run: found=%v loc=%x", found, uint64(loc))
			}
			before, _ := m.eng.cold.BlockMetaCopy(blockID)

			m.commit.Store(false)
			requireOutcomeUnknown(t, tc.name, tc.op(ctx, m.eng, cs))
			_, opLSN, _, _ := m.eng.WALState()

			if n := m.eng.cold.PendingTombstones(); n != 0 {
				t.Errorf("cold store has %d queued tombstones for an uncommitted %s", n, tc.name)
			}
			if after, _ := m.eng.cold.BlockMetaCopy(blockID); after.LiveBytes != before.LiveBytes {
				t.Errorf("manifest block LiveBytes = %d after an uncommitted %s, want %d", after.LiveBytes, tc.name, before.LiveBytes)
			}

			m.commit.Store(true)
			m.eng.SetCommittedLSN(opLSN)
			if err := m.eng.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones: %v", err)
			}
			if got := m.eng.unpersistedColdDeleteLSN(id.RunID); got != 0 {
				t.Fatalf("cold delete at LSN %d is not durable after its record committed", got)
			}
			if after, _ := m.eng.cold.BlockMetaCopy(blockID); after.LiveBytes >= before.LiveBytes {
				t.Fatalf("manifest block LiveBytes = %d after the committed %s, want < %d", after.LiveBytes, tc.name, before.LiveBytes)
			}
		})
	}
}
