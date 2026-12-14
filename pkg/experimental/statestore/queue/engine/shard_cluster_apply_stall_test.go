package engine

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// TestApplierTransientColdIdxReadStallsAndHeals makes the cold index fail
// more than maxApplierTransientColdIdxRetries times in a row.  the shard must
// report a stall and stay healthy, and it must apply the record and clear the
// stall when the cold index recovers.
func TestApplierTransientColdIdxReadStallsAndHeals(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(9291)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	coldStore, err := coldqueue.Open(coldqueue.Options{
		FS:     sim.NewSimFS(sim.NewRand(9292)),
		Clock:  clk,
		SyncIO: false,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = coldStore.Close() }()

	idx := &transientGetItemColdIndex{
		ColdIndex: NewMemColdIndex(),
		err:       ErrColdIndexDraining,
	}
	sh, err := OpenShard(ctx, ShardOptions{
		WAL:            w,
		ShardID:        92,
		VShard:         92,
		Clock:          clk,
		Cold:           coldStore,
		ColdIndex:      idx,
		RecordType:     DefaultQueueRecordType,
		Term:           1,
		DeferApply:     true,
		CommitTracking: true,
		ArenaMaxBytes:  64 << 10,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	// a far-future item spills to cold storage, so the delete below reads the
	// cold index during apply.
	seed := AppendMutations(nil, []Mutation{{
		Op:         OpEnqueue,
		Pointer:    makePtr(1, 1, 9201),
		ItemID:     []byte("cold-seed"),
		ItemIDHash: queue.HashItemID([]byte("cold-seed")),
		GroupID:    makeGroupIDWithTS(clk.NowMS(), 1),
		AtMS:       clk.NowMS() + 10*60*1000,
		NowMS:      clk.NowMS(),
		Payload:    bytes.Repeat([]byte("c"), 1024),
	}})
	h1 := wal.NextPrefixHash(0, 1, 1, DefaultQueueRecordType, seed)
	if err := sh.ApplyReplicatedWithCommit([]wal.Record{{
		ShardID:    92,
		LSN:        1,
		Term:       1,
		Type:       DefaultQueueRecordType,
		Payload:    seed,
		PrefixHash: h1,
	}}, 1); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit seed: %v", err)
	}
	if err := sh.FlushPendingReplicatedContext(ctx); err != nil {
		t.Fatalf("FlushPendingReplicatedContext seed: %v", err)
	}
	if err := sh.PersistCommit(1); err != nil {
		t.Fatalf("PersistCommit: %v", err)
	}
	if _, _, err := sh.Table().SpillAndCheckpoint(ctx, 1); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}
	if sh.Table().coldItemCount.Load() == 0 {
		t.Fatalf("expected a cold item after spill")
	}

	const failures = 3 * maxApplierTransientColdIdxRetries
	idx.failRemaining.Store(failures)
	del := AppendMutations(nil, []Mutation{{
		Op:           OpMutateItemByID,
		ItemIDHash:   queue.HashItemID([]byte("cold-seed")),
		MutateDelete: true,
		NowMS:        clk.NowMS(),
	}})
	h2 := wal.NextPrefixHash(h1, 1, 2, DefaultQueueRecordType, del)
	if err := sh.ApplyReplicatedWithCommit([]wal.Record{{
		ShardID:    92,
		LSN:        2,
		Term:       1,
		Type:       DefaultQueueRecordType,
		Payload:    del,
		PrefixHash: h2,
	}}, 2); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit delete: %v", err)
	}

	// each clock step fires the applier retry timer.  stop when the shard
	// reports a stall, with more than maxApplierTransientColdIdxRetries
	// failures used.
	const testApplierMaxBackoff = 100 * time.Millisecond
	deadline := time.Now().Add(20 * time.Second)
	for !sh.ApplyStalled() || failures-idx.failRemaining.Load() <= maxApplierTransientColdIdxRetries {
		if time.Now().After(deadline) || idx.failRemaining.Load() <= 0 {
			t.Fatalf("no stall reported, failures used %d", failures-idx.failRemaining.Load())
		}
		if uerr := sh.UnhealthyError(); uerr != nil {
			t.Fatalf("transient cold index errors latched UnhealthyError after %d failures: %v", failures-idx.failRemaining.Load(), uerr)
		}
		clk.Advance(testApplierMaxBackoff)
		time.Sleep(200 * time.Microsecond)
	}
	if got := sh.AppliedLSN(); got != 1 {
		t.Fatalf("AppliedLSN = %d during the stall, want 1", got)
	}
	if lastErr := sh.Table().LastApplyError(); !errors.Is(lastErr, errTransientColdIdxRead) {
		t.Fatalf("LastApplyError = %v, want a transient cold index read error", lastErr)
	}
	if uerr := sh.UnhealthyError(); uerr != nil {
		t.Fatalf("UnhealthyError during the stall = %v, want nil", uerr)
	}

	// the cold index recovers.  the applier must apply record 2 with no other
	// call and clear the stall.
	idx.failRemaining.Store(0)
	deadline = time.Now().Add(20 * time.Second)
	for sh.AppliedLSN() < 2 || sh.ApplyStalled() {
		if time.Now().After(deadline) {
			t.Fatalf("shard did not heal: AppliedLSN %d stalled %v", sh.AppliedLSN(), sh.ApplyStalled())
		}
		clk.Advance(testApplierMaxBackoff)
		time.Sleep(200 * time.Microsecond)
	}
	if uerr := sh.UnhealthyError(); uerr != nil {
		t.Fatalf("UnhealthyError after recovery = %v, want nil", uerr)
	}
	if lastErr := sh.Table().LastApplyError(); lastErr != nil {
		t.Fatalf("LastApplyError after recovery = %v, want nil", lastErr)
	}
}
