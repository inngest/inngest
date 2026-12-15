package engine

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// overdraftTestEngine opens a run shard with 2 sprigs of 64 slots, which is
// 8 KiB of run index.
func overdraftTestEngine(t *testing.T, clk *sim.SimClock, shardID uint32, budget *RunIndexBudget, walFS, coldFS *sim.SimFS, extra ...Option) (*Engine, error) {
	t.Helper()
	opts := []Option{
		WithShardID(shardID),
		WithClock(clk),
		WithArenaBytes(16 << 20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(budget),
		WithCommitTracking(true),
		WithKeyTTL(testDefaultKeyTTL),
		WithWALStore(walFS),
		WithColdStore(coldFS),
	}
	eng, err := New(append(opts, extra...)...)
	if err != nil {
		return nil, err
	}
	eng.stopMaintenance()
	return eng, nil
}

// applyReplicatedCreates applies n replicated creates that all land in sprig
// 0 of eng.  more than 64 creates grow sprig 0 from 64 to 128 slots, which is
// 4 KiB more run index.
func applyReplicatedCreates(t *testing.T, eng *Engine, seq *uint64, n int) {
	t.Helper()
	_, _, _, prevHash := eng.WALState()
	recs := make([]wal.Record, 0, n)
	for i := 0; i < n; i++ {
		id := nextIDForSprig(eng.index, seq, 0)
		rec, err := makeReplicatedCreateWALRecord(eng, id, uint64(i+1))
		if err != nil {
			t.Fatalf("makeReplicatedCreateWALRecord: %v", err)
		}
		rec.PrefixHash = wal.NextPrefixHash(prevHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
		prevHash = rec.PrefixHash
		recs = append(recs, rec)
	}
	if err := eng.ApplyReplicatedWithCommit(recs, uint64(n)); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit: %v", err)
	}
	if err := eng.rt.WAL().PersistCommittedLSN(eng.shardID, uint64(n)); err != nil {
		t.Fatalf("PersistCommittedLSN: %v", err)
	}
}

func errorRecords(recs []slog.Record) []slog.Record {
	var out []slog.Record
	for _, r := range recs {
		if r.Level == slog.LevelError {
			out = append(out, r)
		}
	}
	return out
}

// TestReplicatedApplyOverdraftLogsErrorAndSetsMetric checks that a follower
// replicated apply that takes run index bytes above the budget logs an error
// with the shard, the overdraft and the limit, and sets the replicated apply
// overdraft gauge and counter.  the gauge goes back to zero when the budget is
// back within its limit.  a WAL replay overdraft on the next start does not
// log the error or change the replicated apply metrics.  without the alert, a
// follower grows its run index with no ceiling and nothing tells operators.
func TestReplicatedApplyOverdraftLogsErrorAndSetsMetric(t *testing.T) {
	logs := captureOverdraftWarns(t)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS, coldFS := newTieredSimFS(sim.NewRand(0xA1E871))
	const limit = int64(8 << 10)
	budget := NewRunIndexBudget(limit)

	foll, err := overdraftTestEngine(t, clk, 21, budget, walFS, coldFS)
	if err != nil {
		t.Fatalf("New(foll): %v", err)
	}
	if budget.ReplicatedApplyOverdrafts() != 0 || budget.ReplicatedApplyOverdraftBytes() != 0 {
		t.Fatalf("replicated apply overdraft metrics set before any apply: count=%d bytes=%d",
			budget.ReplicatedApplyOverdrafts(), budget.ReplicatedApplyOverdraftBytes())
	}

	var seq uint64 = 120_000
	applyReplicatedCreates(t, foll, &seq, 70)
	if got := budget.OverdraftBytes(); got != 4<<10 {
		t.Fatalf("OverdraftBytes after replicated apply = %d, want %d", got, 4<<10)
	}
	errs := errorRecords(logs.snapshot())
	if len(errs) == 0 {
		t.Fatalf("expected an error log for the replicated apply overdraft, got %d records", len(logs.snapshot()))
	}
	attrs := recordAttrsMap(errs[0])
	if attrs["shard_id"] != uint64(21) || attrs["overdraft_bytes"] != int64(4<<10) || attrs["limit_bytes"] != limit {
		t.Fatalf("error log attrs = %v, want shard_id=21 overdraft_bytes=%d limit_bytes=%d", attrs, 4<<10, limit)
	}
	if got := budget.ReplicatedApplyOverdrafts(); got == 0 {
		t.Fatalf("ReplicatedApplyOverdrafts = 0 after a replicated apply overdraft")
	}
	if got := budget.ReplicatedApplyOverdraftBytes(); got != 4<<10 {
		t.Fatalf("ReplicatedApplyOverdraftBytes = %d, want %d", got, 4<<10)
	}

	// close releases the run index, so the budget is back within its limit.
	if err := foll.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := budget.ReplicatedApplyOverdraftBytes(); got != 0 {
		t.Fatalf("ReplicatedApplyOverdraftBytes after the overdraft is gone = %d, want 0", got)
	}
	count := budget.ReplicatedApplyOverdrafts()

	// the next start replays the same records from the WAL above the budget.
	logs.reset()
	reopened, err := overdraftTestEngine(t, clk, 21, budget, walFS, coldFS)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if budget.OverdraftBytes() == 0 {
		t.Fatalf("setup error: reopen did not replay above the budget")
	}
	if errs := errorRecords(logs.snapshot()); len(errs) != 0 {
		t.Fatalf("WAL replay logged %d replicated apply errors, want 0 (%v)", len(errs), recordAttrsMap(errs[0]))
	}
	if got := budget.ReplicatedApplyOverdrafts(); got != count {
		t.Fatalf("ReplicatedApplyOverdrafts after WAL replay = %d, want %d", got, count)
	}
	if got := budget.ReplicatedApplyOverdraftBytes(); got != 0 {
		t.Fatalf("ReplicatedApplyOverdraftBytes after WAL replay = %d, want 0", got)
	}
}

// TestBrandNewShardRefusedWhileOverdraftPresent checks that a new run shard
// with no WAL or cold state cannot open while another shard keeps the budget
// above its limit.  the node reserves the initial index of every new shard
// before the parallel mount, so a new shard that gets no reservation must not
// add more overdraft.
func TestBrandNewShardRefusedWhileOverdraftPresent(t *testing.T) {
	_ = captureOverdraftWarns(t)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS1, coldFS1 := newTieredSimFS(sim.NewRand(0xA1E872))
	walFS2, coldFS2 := newTieredSimFS(sim.NewRand(0xA1E873))
	budget := NewRunIndexBudget(8 << 10)

	foll, err := overdraftTestEngine(t, clk, 22, budget, walFS1, coldFS1)
	if err != nil {
		t.Fatalf("New(foll): %v", err)
	}
	defer func() { _ = foll.Close() }()
	var seq uint64 = 130_000
	applyReplicatedCreates(t, foll, &seq, 70)
	over := budget.OverdraftBytes()
	used := budget.UsedBytes()
	if over == 0 {
		t.Fatalf("setup error: no overdraft after replicated apply")
	}

	_, err = overdraftTestEngine(t, clk, 23, budget, walFS2, coldFS2)
	if !errors.Is(err, ErrIndexFull) {
		t.Fatalf("brand-new shard while the budget is %d bytes over = %v, want ErrIndexFull", over, err)
	}
	if budget.UsedBytes() != used {
		t.Fatalf("refused brand-new shard changed UsedBytes from %d to %d", used, budget.UsedBytes())
	}
}

// TestInitialReopenOverdraftLogsDelta checks that the warning of a shard that
// reopens above the budget logs the bytes that the reopen reserved, not the
// whole index.  the node reserved part of the index before the mount, so the
// two differ.
func TestInitialReopenOverdraftLogsDelta(t *testing.T) {
	logs := captureOverdraftWarns(t)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS, coldFS := newTieredSimFS(sim.NewRand(0xA1E874))

	setup, err := overdraftTestEngine(t, clk, 24, NewRunIndexBudget(64<<10), walFS, coldFS)
	if err != nil {
		t.Fatalf("New(setup): %v", err)
	}
	var seq uint64 = 140_000
	applyReplicatedCreates(t, setup, &seq, 4)
	if err := setup.Close(); err != nil {
		t.Fatalf("Close(setup): %v", err)
	}

	// the node reserved 4 KiB of the 8 KiB index before the mount, and a
	// sibling shard uses the rest of the budget.
	const preReserved = int64(4 << 10)
	budget := NewRunIndexBudget(8 << 10)
	if !budget.Reserve(preReserved) || !budget.Reserve(4<<10) {
		t.Fatalf("setup error: reserve failed")
	}
	logs.reset()
	eng, err := overdraftTestEngine(t, clk, 24, budget, walFS, coldFS,
		WithPreReservedRunIndexBytes(preReserved, func() {}))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = eng.Close() }()

	var found bool
	for _, r := range logs.snapshot() {
		attrs := recordAttrsMap(r)
		if attrs["source"] != "initial_reopen" {
			continue
		}
		found = true
		if want := eng.index.allocatedBytes.Load() - preReserved; attrs["delta_bytes"] != want {
			t.Fatalf("initial_reopen delta_bytes = %v, want %d (index %d bytes, %d reserved before the mount)",
				attrs["delta_bytes"], want, eng.index.allocatedBytes.Load(), preReserved)
		}
	}
	if !found {
		t.Fatalf("expected an initial_reopen overdraft warning")
	}
}
