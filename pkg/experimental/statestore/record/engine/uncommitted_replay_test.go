package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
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

// TestReplayedUncommittedColdDeleteLeavesColdStore checks that a
// restart or a rebuild that replays an uncommitted Delete or Migrate of a cold
// manifest run does not change the cold store before the record commits.
func TestReplayedUncommittedColdDeleteLeavesColdStore(t *testing.T) {
	cases := []struct {
		name string
		op   func(ctx context.Context, eng *Engine, cs record.CreateRecordReq) error
	}{
		{
			name: "delete",
			op: func(ctx context.Context, eng *Engine, cs record.CreateRecordReq) error {
				return engDelete(ctx, eng, cs.ID)
			},
		},
		{
			name: "migrate",
			op: func(ctx context.Context, eng *Engine, cs record.CreateRecordReq) error {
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
				loc := cold.ColdLoc(ent.ColdLoc())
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
