package cluster

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/stretchr/testify/require"
)

// TestShardDebug reads every replica while grants go on.  the race detector
// fails the test when ShardDebug reads a field without the lock that its
// writer takes.
func TestShardDebug(t *testing.T) {
	c := newNodeCluster(t, 3, 2, 3)
	rt := &testRouter{c: c}
	acct := newTestAccount(t, c, 0, 1_000_000)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			_, _ = acct.acquire(ctx, rt, constraintapi.CommitLevelAll)
		}
	}()
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		for _, name := range c.names {
			for shard := range 2 {
				_, ok := c.node(name).ShardDebug(shard)
				require.True(t, ok, "node %s shard %d", name, shard)
			}
		}
	}
	cancel()
	wg.Wait()

	row := c.Table().Shards[0]
	eventually(t, 5*time.Second, func() bool {
		d, _ := c.node(row.Primary).ShardDebug(0)
		return d.Replicator != nil && d.Replicator.Pending == 0
	}, "the primary of shard 0 kept records that wait")

	p, ok := c.node(row.Primary).ShardDebug(0)
	require.True(t, ok)
	require.Equal(t, "primary", p.Role)
	require.True(t, p.Open)
	require.Equal(t, row, p.Row)
	require.Nil(t, p.Follower)
	require.NotNil(t, p.Replicator)
	require.Positive(t, p.LastLSN)
	require.Equal(t, p.LastLSN, p.Replicator.LastLSN)
	require.Equal(t, p.LastLSN+1, p.Tail.NextLSN)
	require.Positive(t, p.Tail.Records)
	require.Positive(t, p.Tail.Bytes)
	require.Positive(t, p.Manager.NowMS)
	require.Len(t, p.Replicator.Followers, 2)
	for i, f := range p.Replicator.Followers {
		require.Equal(t, followersOf(row)[i], f.Node)
		require.True(t, f.InSync, f.Node)
		require.True(t, f.Connected, f.Node)
		require.True(t, f.Ready, f.Node)
		require.False(t, f.Broken, f.Node)
		require.Equal(t, p.LastLSN, f.Acked, f.Node)
		require.Equal(t, p.LastLSN+1, f.Next, f.Node)
	}

	for _, name := range followersOf(row) {
		f, ok := c.node(name).ShardDebug(0)
		require.True(t, ok, name)
		require.Equal(t, "follower", f.Role, name)
		require.Nil(t, f.Replicator, name)
		require.NotNil(t, f.Follower, name)
		require.Equal(t, row.Primary, f.Follower.Primary, name)
		require.True(t, f.Follower.Connected, name)
		require.Equal(t, p.LastLSN, f.LastLSN, name)
	}

	_, ok = c.node(row.Primary).ShardDebug(7)
	require.False(t, ok)
}
