package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// commitRuleRecords returns the WAL records of a primary that creates run id
// and then saves steps s1 and s2, so the records are LSN 1, 2 and 3.
func commitRuleRecords(t *testing.T, clk *sim.SimClock, id repID) []wal.Record {
	t.Helper()
	ctx := context.Background()
	var recs []wal.Record
	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(4100)), wal.WithPerShardLSN(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			recs = append(recs, rec)
			return nil
		}),

		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new primary: %v", err)
	}
	defer func() { _ = prim.Close() }()
	prim.SetTerm(1)
	if _, err := extCreate(ctx, prim, makeRepCreateState(id, "commit-rule")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	prim.SetCommittedLSN(1)
	if _, err := extAppendItem(ctx, prim, id, "s1", []byte(`"v1"`), 0); err != nil {
		t.Fatalf("SaveStep s1: %v", err)
	}
	prim.SetCommittedLSN(2)
	if _, err := extAppendItem(ctx, prim, id, "s2", []byte(`"v2"`), 0); err != nil {
		t.Fatalf("SaveStep s2: %v", err)
	}
	prim.SetCommittedLSN(3)
	if len(recs) != 3 {
		t.Fatalf("primary records = %d, want 3", len(recs))
	}
	return recs
}

// openCommitRuleFollower opens a follower engine with the options that
// Node.openShardForMount uses.
func openCommitRuleFollower(t *testing.T, clk *sim.SimClock, walFS, coldFS *sim.SimFS) *engine.Engine {
	t.Helper()
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),

		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("open follower: %v", err)
	}
	return eng
}

// a truncate anchor is a record that the follower shares with the primary.
// it is not a commit point, so the follower keeps the primary's commit LSN.
func TestCommitRuleTruncateUnappliedSuffixKeepsLeaderCommit(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_760_400_000, 0))
	id := makeRepRunID(4101)
	recs := commitRuleRecords(t, clk, id)

	fol := openCommitRuleFollower(t, clk, sim.NewSimFS(sim.NewRand(4102)), sim.NewSimFS(sim.NewRand(4103)))
	defer func() { _ = fol.Close() }()
	if err := fol.ApplyReplicatedWithCommit(recs, 1); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit: %v", err)
	}
	anchor := recs[1]
	if err := fol.TruncateUnappliedSuffix(anchor.LSN, anchor.Term, anchor.PrefixHash); err != nil {
		t.Fatalf("TruncateUnappliedSuffix(2): %v", err)
	}
	if got := fol.CommittedLSN(); got != 1 {
		t.Fatalf("CommittedLSN after truncate to anchor 2 = %d, want the primary's commit 1", got)
	}
	if got := fol.AppliedLSN(); got != 1 {
		t.Fatalf("AppliedLSN after truncate to anchor 2 = %d, want 1", got)
	}

	// the record at the anchor commits when the primary's commit covers it.
	if err := fol.ApplyReplicatedWithCommit(nil, 2); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(commit 2): %v", err)
	}
	if got := fol.CommittedLSN(); got != 2 {
		t.Fatalf("CommittedLSN after commit 2 = %d, want 2", got)
	}
}

// a bounded rebuild to a truncate anchor keeps the commit point that the
// follower had.  it does not mark the replayed records up to the anchor
// committed.
func TestCommitRuleRebuildKeepsCommitBelowAnchor(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_760_400_000, 0))
	id := makeRepRunID(4111)
	recs := commitRuleRecords(t, clk, id)

	walFS := sim.NewSimFS(sim.NewRand(4112))
	coldFS := sim.NewSimFS(sim.NewRand(4113))
	fol := openCommitRuleFollower(t, clk, walFS, coldFS)
	if err := fol.ApplyReplicatedWithCommit(recs, 1); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit: %v", err)
	}
	_ = fol.Close()

	// startup stages uncommitted LSN 2 and 3 in ListStaging without applying
	// past the persisted commit watermark (strict A <= C on follower).
	re := openCommitRuleFollower(t, clk, walFS, coldFS)
	defer func() { _ = re.Close() }()
	before := re.CommittedLSN()
	if before >= 2 {
		t.Fatalf("CommittedLSN after restart = %d, want below 2", before)
	}
	if got := re.AppliedLSN(); got > before {
		t.Fatalf("AppliedLSN after restart = %d, want <= CommittedLSN %d", got, before)
	}
	anchor := recs[1]
	if err := re.TruncateWAL(anchor.Term, anchor.LSN, anchor.PrefixHash); err != nil {
		t.Fatalf("TruncateWAL(2): %v", err)
	}
	if err := re.RebuildFromWAL(anchor.LSN); err != nil {
		t.Fatalf("RebuildFromWAL(2): %v", err)
	}
	if got := re.CommittedLSN(); got != before {
		t.Fatalf("CommittedLSN after rebuild to anchor 2 = %d, want %d", got, before)
	}
	if got := re.AppliedLSN(); got != before {
		t.Fatalf("AppliedLSN after rebuild to anchor 2 = %d, want %d (VisibilityCommitOverlay enforces A <= C)", got, before)
	}
}

// a truncate below the commit point that wal.ckpt persisted is refused and
// writes nothing.  cold storage already contains state up to that point.
func TestCommitRuleTruncateBelowPersistedCommitRefused(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_400_000, 0))
	id := makeRepRunID(4121)
	recs := commitRuleRecords(t, clk, id)

	fol := openCommitRuleFollower(t, clk, sim.NewSimFS(sim.NewRand(4122)), sim.NewSimFS(sim.NewRand(4123)))
	defer func() { _ = fol.Close() }()
	if err := fol.ApplyReplicatedWithCommit(recs, 3); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit: %v", err)
	}
	if err := fol.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	err := fol.TruncateWAL(recs[0].Term, recs[0].LSN, recs[0].PrefixHash)
	if !errors.Is(err, wal.ErrTruncateBelowCommitted) {
		t.Fatalf("TruncateWAL(1) below persisted commit 3 = %v, want ErrTruncateBelowCommitted", err)
	}
	if _, dur, _, _ := fol.WALState(); dur != 3 {
		t.Fatalf("DurableLSN after refused truncate = %d, want 3", dur)
	}
	fol.Unfence(1)
	steps, err := extLoadItems(ctx, fol, id)
	if err != nil {
		t.Fatalf("LoadSteps: %v", err)
	}
	if string(steps["s2"]) != `"v2"` {
		t.Fatalf("committed step s2 = %q after refused truncate, want \"v2\"", steps["s2"])
	}
}

// a follower whose leader committed LSN 1 truncates to anchor 2.  a later
// leader truncates it to LSN 1.  after a crash, LSN 2 is not visible unless
// the engine asks for a full catchup.
func TestCommitRuleTruncateChainKeepsDiscardedRecordOut(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_400_000, 0))
	id := makeRepRunID(4131)
	recs := commitRuleRecords(t, clk, id)

	walFS := sim.NewSimFS(sim.NewRand(4132))
	coldFS := sim.NewSimFS(sim.NewRand(4133))
	fol := openCommitRuleFollower(t, clk, walFS, coldFS)
	if err := fol.ApplyReplicatedWithCommit(recs, 1); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit: %v", err)
	}
	if err := fol.TruncateUnappliedSuffix(recs[1].LSN, recs[1].Term, recs[1].PrefixHash); err != nil {
		t.Fatalf("TruncateUnappliedSuffix(2): %v", err)
	}
	if err := fol.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	// runTruncateTask order: Fence, TruncateWAL, RebuildFromWAL.
	if _, _, _, err := fol.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	truncErr := fol.TruncateWAL(recs[0].Term, recs[0].LSN, recs[0].PrefixHash)
	var rebuildErr error
	if truncErr == nil {
		rebuildErr = fol.RebuildFromWAL(recs[0].LSN)
	}
	t.Logf("TruncateWAL(1) = %v, RebuildFromWAL(1) = %v", truncErr, rebuildErr)

	fol.AbandonAfterCrash()
	walFS.Crash(sim.PowerLossDropAll)
	coldFS.Crash(sim.PowerLossDropAll)
	re := openCommitRuleFollower(t, clk, walFS, coldFS)
	defer func() { _ = re.Close() }()
	if re.NeedsCatchup() {
		return
	}
	_, dur, _, _ := re.WALState()
	re.Unfence(1)
	steps, err := extLoadItems(ctx, re, id)
	if err != nil {
		t.Fatalf("LoadSteps after restart: %v", err)
	}
	if _, ok := steps["s1"]; ok && dur < recs[1].LSN {
		t.Fatalf("step s1 from discarded LSN 2 is visible after restart with WAL tip %d and no catchup latch", dur)
	}
}

// TestFollowerRejectsRecordTypesItCannotApply checks that a Run shard
// follower rejects a record type that no Run shard writes.  the follower does
// not write the record to its WAL or advance its applied LSN.
func TestFollowerRejectsRecordTypesItCannotApply(t *testing.T) {
	types := []wal.RecordType{
		wal.RecCheckpoint,
		wal.RecConsumePause,
		wal.RecClaimFinalization,
		wal.RecReleaseFinalization,
		wal.RecKVOp,
		wal.RecordType(99),
	}
	for _, typ := range types {
		t.Run(typ.String(), func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_760_400_000, 0))
			recs := commitRuleRecords(t, clk, makeRepRunID(9101))
			last := recs[len(recs)-1]
			lsn := last.LSN + 1
			payload := []byte{0xde, 0xad}
			recs = append(recs, wal.Record{
				Type:       typ,
				ShardID:    1,
				Term:       last.Term,
				LSN:        lsn,
				PrefixHash: wal.NextPrefixHash(last.PrefixHash, last.Term, lsn, typ, payload),
				Payload:    payload,
			})
			walFS := sim.NewSimFS(sim.NewRand(9102))
			coldFS := sim.NewSimFS(sim.NewRand(9103))

			fol := openCommitRuleFollower(t, clk, walFS, coldFS)
			err := fol.ApplyReplicatedWithCommit(recs, lsn)
			if !errors.Is(err, wal.ErrInvalidRecord) {
				t.Fatalf("apply record type %s: err = %v, want wal.ErrInvalidRecord", typ, err)
			}
			if got := fol.AppliedLSN(); got >= lsn {
				t.Fatalf("applied LSN = %d after a rejected record at LSN %d", got, lsn)
			}
			_ = fol.Close()

			fol = openCommitRuleFollower(t, clk, walFS, coldFS)
			defer func() { _ = fol.Close() }()
			if got := fol.AppliedLSN(); got >= lsn {
				t.Fatalf("applied LSN after reopen = %d, want below the rejected record at LSN %d", got, lsn)
			}
		})
	}
}
