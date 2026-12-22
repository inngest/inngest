package cluster

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestQueueGroupSnapshotFailsWhenPartitionListFails checks that a follower
// snapshot is not built without its partition tombstones.
func TestQueueGroupSnapshotFailsWhenPartitionListFails(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_700_000, 0))
	n := openTestQGroupNode(t, 603, "n1", clk, newTestQGroupBacking(9300), testQGroupOpts{})
	defer n.close()
	require.NotNil(t, n.group.memDB)

	_, _, _, release, err := n.group.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	release()

	require.NoError(t, n.group.memDB.Close())
	_, _, _, _, err = n.group.PinSnapshotWithHandle(0)
	require.ErrorIs(t, err, pebblepool.ErrClosed)
}

// TestKVGroupSnapshotFailsWhenPartitionListFails checks the same for a KV group.
func TestKVGroupSnapshotFailsWhenPartitionListFails(t *testing.T) {
	g, _, _ := openTestKVGroupPair(t, 604, false, false, nil)
	_, _, _, release, err := g.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	release()

	require.NoError(t, g.memDB.Close())
	_, _, _, _, err = g.PinSnapshotWithHandle(0)
	require.ErrorIs(t, err, pebblepool.ErrClosed)
}
