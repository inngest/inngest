package cluster

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// a truncate task that fails after its op was replaced still latches catchup.
// the WAL can already be truncated while memory contains the discarded suffix.
func TestFailedTruncateLatchesCatchupForStaleOp(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(5501)), wal.WithPerShardLSN(true), wal.WithClock(clk))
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
		ShardID:  1,
		Kind:     ShardKindRun,
		NodeID:   "n1",
		BootID:   "n1-boot-1",
		SelfAddr: "n1:9000",
		Clock:    clk,
		WALCoord: walCoord,
		Engine:   eng,
	})
	require.NoError(t, err)
	defer rep.Stop()
	require.False(t, rep.follower.HasFatalDivergence())

	replyCh := make(chan error, 1)
	require.True(t, rep.postEvent(evTruncateDone{
		opID:    1 << 40,
		err:     engine.ErrNeedCatchup,
		replyCh: replyCh,
	}))
	require.ErrorIs(t, <-replyCh, ErrTermStale)
	require.True(t, rep.follower.HasFatalDivergence(), "a failed truncate of a replaced op did not latch catchup")
}
