package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// newFencedMarkerTestEngine opens a markerTestEngine fenced, the same as a
// replica opens its engine, and unfences it at term 1.
func newFencedMarkerTestEngine(t *testing.T, seed uint64) *markerTestEngine {
	t.Helper()
	m := &markerTestEngine{
		clk:    sim.NewSimClock(time.Unix(1_760_900_000, 0)),
		walFS:  sim.NewSimFS(sim.NewRand(seed)),
		coldFS: sim.NewSimFS(sim.NewRand(seed + 1)),
		auxFS:  sim.NewSimFS(sim.NewRand(seed + 2)),
	}
	m.commit.Store(true)
	m.eng = m.open(t, true)
	m.eng.Unfence(1)
	t.Cleanup(func() {
		if m.eng != nil {
			_ = m.eng.Close()
		}
	})
	return m
}

// restart closes the engine and opens it again from the same files.  the new
// engine starts fenced.
func (m *markerTestEngine) restart(t *testing.T) {
	t.Helper()
	if err := m.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	m.eng = m.open(t, true)
}

// claimToken returns the token of the hot claim for runID.
func (m *markerTestEngine) claimToken(t *testing.T, runID ulid.ULID) uint64 {
	t.Helper()
	ck := claimKey(makeFenceTestClaimKey(runID, ""))
	st := m.eng.claims.stripeFor(ck)
	st.mu.Lock()
	defer st.mu.Unlock()
	slot := st.findSlotLocked(ck)
	if slot == NilSlot {
		t.Fatalf("no hot claim for run %s", runID)
	}
	return st.slots[slot].token
}

// fillCommittedWALAgain writes more committed records for the filler run of
// seed and flushes it again, so the WAL seals more segments.
func (m *markerTestEngine) fillCommittedWALAgain(t *testing.T, ctx context.Context, seed uint64) {
	t.Helper()
	filler := makeFenceTestRunID(seed)
	for ver := 40; ver < 80; ver++ {
		if err := m.eng.UpdateRecordMeta(ctx, filler, testMetaPatch(int64(ver), time.Unix(1_700_000_000, 0).UTC(), false, false)); err != nil {
			t.Fatalf("UpdateRecordMeta filler %d: %v", ver, err)
		}
	}
	if err := m.eng.FlushRun(filler); err != nil {
		t.Fatalf("FlushRun filler: %v", err)
	}
}

// TestReplayedUncommittedColdDeleteLeavesColdStore checks that a
// restart or a rebuild that replays an uncommitted Delete or Migrate of a cold
// manifest run does not change the cold store before the record commits.
func TestReplayedUncommittedColdDeleteLeavesColdStore(t *testing.T) {
	cases := []struct {
		name string
		op   func(ctx context.Context, eng *Engine, cs statestore.CreateRecordReq) error
	}{
		{
			name: "delete",
			op: func(ctx context.Context, eng *Engine, cs statestore.CreateRecordReq) error {
				return engDelete(ctx, eng, cs.ID)
			},
		},
		{
			name: "migrate",
			op: func(ctx context.Context, eng *Engine, cs statestore.CreateRecordReq) error {
				mig := cs
				mig.Events = [][]byte{[]byte(`{"name":"test/migrated","data":{}}`)}
				mig.ReplaceIfExists = true
				_, err := eng.CreateRecord(ctx, mig)
				return err
			},
		},
	}
	for i, tc := range cases {
		for j, mode := range []string{"restart then truncate", "restart then commit", "rebuild then truncate"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				ctx := context.Background()
				seed := uint64(9300 + 30*i + 10*j)
				m := newFencedMarkerTestEngine(t, seed)
				id := makeFenceTestRunID(seed + 1)
				cs := makeFenceTestCreateState(id, "replayed-cold-"+tc.name)
				if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
					t.Fatalf("Create: %v", err)
				}
				big, _ := json.Marshal(strings.Repeat("x", 300<<10))
				if _, err := engAppendItem(ctx, m.eng, id, "big", big, 0); err != nil {
					t.Fatalf("AppendItem: %v", err)
				}
				if err := m.eng.FlushRun(id); err != nil {
					t.Fatalf("FlushRun: %v", err)
				}
				sp, bi, _ := m.eng.index.tryRLockSprig(id)
				_, ent, found := sp.findLocked(bi, id)
				loc := cold.ColdLoc(ent.ColdLoc)
				sp.mu.RUnlock()
				blockID, _, _, isManifest, _ := cold.DecodeColdLoc(loc)
				if !found || !isManifest {
					t.Fatalf("run is not a cold manifest run: found=%v loc=%x", found, uint64(loc))
				}
				before, _ := m.eng.cold.BlockMetaCopy(blockID)
				term, committed, _, hash := m.eng.WALState()

				m.commit.Store(false)
				requireOutcomeUnknown(t, tc.name, tc.op(ctx, m.eng, cs))
				opTerm, opLSN, _, opHash := m.eng.WALState()

				if mode == "rebuild then truncate" {
					if _, _, _, err := m.eng.Fence(); err != nil {
						t.Fatalf("Fence: %v", err)
					}
					if err := m.eng.TruncateWAL(opTerm, opLSN, opHash); err != nil {
						t.Fatalf("TruncateWAL(%d): %v", opLSN, err)
					}
					if err := m.eng.RebuildFromWAL(opLSN); err != nil {
						t.Fatalf("RebuildFromWAL(%d): %v", opLSN, err)
					}
				} else {
					m.restart(t)
				}
				if got := m.eng.CommittedLSN(); got != committed {
					t.Fatalf("CommittedLSN after replay = %d, want %d", got, committed)
				}
				if n := m.eng.cold.PendingTombstones(); n != 0 {
					t.Errorf("cold store has %d queued tombstones after a replay of an uncommitted %s", n, tc.name)
				}
				if after, _ := m.eng.cold.BlockMetaCopy(blockID); after.LiveBytes != before.LiveBytes {
					t.Errorf("manifest block LiveBytes = %d after a replay of an uncommitted %s, want %d", after.LiveBytes, tc.name, before.LiveBytes)
				}

				if mode != "restart then commit" {
					m.rollBackTo(t, term, committed, hash)
					st, err := engLoadAll(ctx, m.eng, id)
					if err != nil {
						t.Fatalf("committed run after rollback of its %s: %v", tc.name, err)
					}
					if len(st.Events) != 1 || !strings.Contains(string(st.Events[0]), "test/event") {
						t.Fatalf("events after rollback = %s, want the created event", st.Events)
					}
					if _, ok := st.Items["big"]; !ok {
						t.Fatalf("items after rollback = %d entries, want the saved item", len(st.Items))
					}
					if after, _ := m.eng.cold.BlockMetaCopy(blockID); after.LiveBytes != before.LiveBytes {
						t.Fatalf("manifest block LiveBytes = %d after rollback, want %d", after.LiveBytes, before.LiveBytes)
					}
					return
				}

				m.eng.Unfence(term)
				m.eng.SetCommittedLSN(opLSN)
				if err := m.eng.FlushTombstones(); err != nil {
					t.Fatalf("FlushTombstones: %v", err)
				}
				if got := m.eng.unpersistedColdDeleteLSN(id); got != 0 {
					t.Fatalf("cold delete at LSN %d is not durable after its record committed", got)
				}
				if after, _ := m.eng.cold.BlockMetaCopy(blockID); after.LiveBytes >= before.LiveBytes {
					t.Fatalf("manifest block LiveBytes = %d after the committed %s, want < %d", after.LiveBytes, tc.name, before.LiveBytes)
				}
			})
		}
	}
}

// holdUncommitted installs a replication hook that commits each record while
// m.commit is true.  while m.commit is false the hook sends the record's LSN
// on staged, waits for gate to close and returns context.Canceled without a
// commit, the same as a caller that stops waiting for the quorum.
func (m *markerTestEngine) holdUncommitted(staged chan<- uint64, gate <-chan struct{}) {
	m.eng.SetReplicationHook(fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
		if m.commit.Load() {
			m.eng.SetCommittedLSN(rec.LSN)
			return nil
		}
		staged <- rec.LSN
		<-gate
		return context.Canceled
	}))
}

// TestUncommittedReleaseKeepsCommittedClaim checks that while a
// release of a hot claim waits for its record to commit, a snapshot and a WAL
// reclaim still read the committed claim.
func TestUncommittedReleaseKeepsCommittedClaim(t *testing.T) {
	setup := func(t *testing.T, seed uint64) (*markerTestEngine, ulid.ULID, uint64) {
		t.Helper()
		ctx := context.Background()
		m := newFencedMarkerTestEngine(t, seed)
		runID := makeFenceTestRunID(seed + 1)
		claim, _, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(runID, ""))
		if err != nil || !claim.Claimed() {
			t.Fatalf("AcquireLease: claimed=%v err=%v", claim.Claimed(), err)
		}
		token := m.claimToken(t, runID)
		m.fillCommittedWAL(t, ctx, seed+2)
		return m, runID, token
	}
	// releaseInWait starts a release of token and returns when its record is
	// staged and its wait for the commit has started.  finish ends the wait
	// without a commit and returns the release error.
	releaseInWait := func(m *markerTestEngine, runID ulid.ULID, token uint64) (finish func() error) {
		staged := make(chan uint64, 1)
		gate := make(chan struct{})
		m.holdUncommitted(staged, gate)
		m.commit.Store(false)
		relErr := make(chan error, 1)
		go func() {
			relErr <- m.eng.ReleaseLease(context.Background(), makeFenceTestClaimKey(runID, ""), token)
		}()
		<-staged
		return func() error {
			close(gate)
			return <-relErr
		}
	}

	t.Run("reclaim", func(t *testing.T) {
		ctx := context.Background()
		m, runID, token := setup(t, 9400)
		term, committed, _, hash := m.eng.WALState()

		finish := releaseInWait(m, runID, token)
		_, reclaimErr := m.eng.ReclaimWAL(0)
		requireOutcomeUnknown(t, "ReleaseLease", finish())
		if reclaimErr != nil {
			t.Fatalf("ReclaimWAL: %v", reclaimErr)
		}

		m.rollBackTo(t, term, committed, hash)
		other, _, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(runID, ""))
		if err != nil {
			t.Fatalf("AcquireLease after rollback: %v", err)
		}
		if other.Claimed() {
			t.Fatalf("a second AcquireLease took the committed claim after rollback of its release")
		}
	})

	t.Run("snapshot", func(t *testing.T) {
		ctx := context.Background()
		m, runID, token := setup(t, 9410)
		_, committed, _, _ := m.eng.WALState()

		finish := releaseInWait(m, runID, token)
		if err := m.eng.FlushDirtyForSnapshot(ctx, committed, 0); err != nil {
			t.Errorf("FlushDirtyForSnapshot: %v", err)
		}
		ck := claimKey(makeFenceTestClaimKey(runID, ""))
		m.eng.auxSpillMu.Lock()
		spilled, found, err := m.eng.auxSpill.LookupClaim(ck, m.eng.nowMS())
		m.eng.auxSpillMu.Unlock()
		if err != nil || !found || spilled.Token != token || spilled.IsReleased {
			t.Errorf("snapshot at %d has no committed claim: found=%v token=%d released=%v err=%v", committed, found, spilled.Token, spilled.IsReleased, err)
		}
		requireOutcomeUnknown(t, "ReleaseLease", finish())
	})

	t.Run("release frees the claim after its record commits", func(t *testing.T) {
		ctx := context.Background()
		m, runID, token := setup(t, 9420)
		ck128 := makeFenceTestClaimKey(runID, "")

		m.commit.Store(false)
		requireOutcomeUnknown(t, "ReleaseLease", m.eng.ReleaseLease(ctx, ck128, token))
		_, relLSN, _, _ := m.eng.WALState()
		requireClaimHeld(t, m.eng, runID, "after a release with a failed wait")
		m.commit.Store(true)
		m.eng.SetCommittedLSN(relLSN)
		other, _, err := engAcquireLease(ctx, m.eng, ck128)
		if err != nil || !other.Claimed() {
			t.Fatalf("AcquireLease after the release record committed: claimed=%v err=%v", other.Claimed(), err)
		}
		otherToken := m.claimToken(t, runID)
		if err := m.eng.ReleaseLease(ctx, ck128, otherToken); err != nil {
			t.Fatalf("ReleaseLease: %v", err)
		}
		again, _, err := engAcquireLease(ctx, m.eng, ck128)
		if err != nil || !again.Claimed() {
			t.Fatalf("AcquireLease after a committed release: claimed=%v err=%v", again.Claimed(), err)
		}
	})
}

// TestReTombstoneKeepsCommittedIdemLSN checks that an uncommitted
// Delete that tombstones an idempotency key again does not let a WAL reclaim
// drop the committed tombstone, also when a restart replays the Delete.
func TestReTombstoneKeepsCommittedIdemLSN(t *testing.T) {
	t.Run("live", func(t *testing.T) {
		testReTombstoneKeepsCommittedIdemLSN(t, 9500, false)
	})
	t.Run("replayed at restart", func(t *testing.T) {
		testReTombstoneKeepsCommittedIdemLSN(t, 9510, true)
	})
}

func testReTombstoneKeepsCommittedIdemLSN(t *testing.T, seed uint64, restart bool) {
	ctx := context.Background()
	m := newFencedMarkerTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	cs := makeFenceTestCreateState(id, "retomb")
	if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := engDelete(ctx, m.eng, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	m.fillCommittedWAL(t, ctx, seed+2)
	mig := cs
	mig.ReplaceIfExists = true
	if _, err := m.eng.CreateRecord(ctx, mig); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	m.fillCommittedWALAgain(t, ctx, seed+2)
	term, committed, _, hash := m.eng.WALState()

	m.commit.Store(false)
	requireOutcomeUnknown(t, "Delete", engDelete(ctx, m.eng, id))
	if restart {
		m.restart(t)
		m.eng.Unfence(term)
	}
	if _, err := m.eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}

	m.rollBackTo(t, term, committed, hash)
	other := makeFenceTestCreateState(makeFenceTestRunID(seed+4), "retomb")
	if _, err := m.eng.CreateRecord(ctx, other); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("Create with the tombstoned key after rollback: err=%v, want ErrTombstoned", err)
	}
}
