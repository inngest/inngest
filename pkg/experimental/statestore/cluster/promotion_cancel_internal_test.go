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

// a finished promotion gives up the task slot's cancel function.  the next
// task start can then not cancel the context that completePromotion selects
// on, and completePromotion can not stop the replicator that it installed.
func TestFinishedPromotionReleasesOpCancel(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_400_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(9471)), wal.WithPerShardLSN(true), wal.WithClock(clk))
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
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot-1"},
		},
		RF:           1,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	rep, err := NewReplica(ReplicaConfig{
		ShardID:     tbl.RunShardIDs[0],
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

	require.NoError(t, rep.ApplyTable(ctx, tbl))
	deadline := time.Now().Add(3 * time.Second)
	for rep.Mode() != ModePrimary {
		require.True(t, time.Now().Before(deadline), "promotion did not finish")
		time.Sleep(time.Millisecond)
	}
	require.Nil(t, rep.opCancel, "the task slot still contains the cancel function of the finished promotion")
}
