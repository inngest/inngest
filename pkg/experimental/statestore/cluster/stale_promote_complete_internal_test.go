package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// a promotion complete event from an older op must not complete the promotion
// that now runs in the task slot.  if it did, the replica would leave
// ModeInit with a replicator that the running promotion still owns.
func TestStalePromoteCompleteLeavesRunningPromotion(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_400_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	w, err := wal.Open(sim.NewSimFS(sim.NewRand(8501)), wal.WithPerShardLSN(true), wal.WithClock(clk))
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = walCoord.Close() }()
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithSharedWAL(walCoord),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),

		engine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()
	rep, err := NewReplica(ReplicaConfig{
		ShardID:     1,
		Kind:        ShardKindRun,
		NodeID:      "n1",
		BootID:      "n1-boot-1",
		SelfAddr:    "n1:9000",
		Clock:       clk,
		WALCoord:    walCoord,
		Coordinator: coord,
		Engine:      eng,
	})
	require.NoError(t, err)
	defer rep.Stop()

	tbl1, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot-1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-boot-1"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr1, ok := tbl1.Shard(1)
	require.True(t, ok)
	if sr1.Primary == "n1" {
		tbl1, err = coord.Propose(ctx, Command{
			Type:            CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   sr1.Epoch,
			ExpectedTerm:    sr1.Term,
			NodeID:          "n2",
			CandidateBootID: "n2-boot-1",
			NewInSync:       []string{"n2", "n1"},
			Force:           true,
		})
		require.NoError(t, err)
		sr1, _ = tbl1.Shard(1)
	}
	require.NoError(t, rep.ApplyTable(ctx, tbl1))

	// elect n1.  WaitLeaseBeforeOpen keeps the promotion task in its lease
	// wait on the sim clock, which this test does not advance.
	tbl2, err := coord.Propose(ctx, Command{
		Type:            CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr1.Epoch,
		ExpectedTerm:    sr1.Term,
		NodeID:          "n1",
		CandidateBootID: "n1-boot-1",
		NewInSync:       []string{"n1"},
		Force:           true,
	})
	require.NoError(t, err)
	sr2, _ := tbl2.Shard(1)
	require.True(t, sr2.WaitLeaseBeforeOpen)
	require.NoError(t, rep.ApplyTable(ctx, tbl2))
	wallLimit := time.Now().Add(30 * time.Second)
	for rep.Replicator() == nil {
		require.True(t, time.Now().Before(wallLimit), "the promotion did not attach its replicator")
		time.Sleep(time.Millisecond)
	}
	require.Equal(t, ModeInit, rep.Mode())
	require.Equal(t, sr2.Term, rep.CurrentTerm())

	// opID 0 is older than every op that nextOpID hands out.
	replyCh := make(chan error, 1)
	require.True(t, rep.postEvent(evPromoteComplete{
		opID:           0,
		term:           sr2.Term,
		rep:            rep.Replicator(),
		tbl:            tbl2,
		shard:          sr2,
		effectiveEpoch: sr2.Epoch,
		replyCh:        replyCh,
	}))
	select {
	case err := <-replyCh:
		require.ErrorIs(t, err, ErrTermStale)
	case <-time.After(10 * time.Second):
		t.Fatal("the stale promotion complete event got no reply")
	}
	require.Equal(t, ModeInit, rep.Mode(), "a stale promotion complete event must not change the mode")
	require.False(t, rep.IsOpen())
	require.True(t, eng.IsFenced(), "a stale promotion complete event must not unfence the store")

	// the running promotion still completes.
	clk.Advance(DefaultLeaseTTL + DefaultMaxLeaseDrift + 50*time.Millisecond)
	wallLimit = time.Now().Add(30 * time.Second)
	for rep.Mode() != ModePrimary || rep.CurrentTerm() != sr2.Term {
		require.True(t, time.Now().Before(wallLimit), "the running promotion did not complete")
		clk.Advance(5 * time.Millisecond)
		rep.OnReportAckTagged(sr2.Term, 0, clk.MonoNow(), 30*time.Second, clk.NowMS())
		time.Sleep(time.Millisecond)
	}
}
