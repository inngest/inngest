package cluster_test

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

// a forced election with data loss clears only the latch that an empty disk
// sets.  a replica with an empty WAL that latched a divergence for another
// reason, such as a failed truncate, must not become primary.  its store can
// contain records that no WAL has.
func TestForceElectAllowDataLossKeepsOtherDivergenceLatch(t *testing.T) {
	p := newConfirmedPair(t, 9850)
	ttl := p.leaseTTL()

	p.restartFollowerOnEmptyDisk(t, 9860, "b-diverged")
	require.NoError(t, p.fol.replica.ApplyTable(p.ctx, p.coord.Table()))
	require.True(t, p.fol.replica.Follower().EmptyDiskNeedsCatchup(), "the empty disk latch must be the current latch")

	p.fol.replica.Follower().SetNeedsCatchup(true)
	require.False(t, p.fol.replica.Follower().EmptyDiskNeedsCatchup(), "a later divergence latch must replace the empty disk latch")

	p.mt.Isolate(p.prim.addr)
	row := p.row(t)
	tbl, err := p.coord.Propose(p.ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   row.Epoch,
		ExpectedTerm:    row.Term,
		NodeID:          p.fol.id,
		CandidateBootID: "b-diverged",
		NewInSync:       []string{p.fol.id},
		Force:           true,
		AllowDataLoss:   true,
	})
	require.NoError(t, err)
	lossy, _ := tbl.Shard(1)
	require.Zero(t, lossy.MinCommittedTerm)

	_ = p.fol.replica.ApplyTable(p.ctx, tbl)
	for elapsed := time.Duration(0); elapsed < 4*ttl; elapsed += ttl / 100 {
		require.False(t, p.fol.replica.NeedsPromotionRetry(lossy), "a replica with a divergence latch must not retry promotion")
		require.NotEqual(t, cluster.ModePrimary, p.fol.replica.Mode(), "a replica with a divergence latch must not become primary")
		p.clk.Advance(ttl / 100)
		grantLease(p.fol.replica, p.clk, ttl)
	}
	require.True(t, p.fol.replica.NeedsCatchup(), "the divergence latch must stay set")
}
