package admin_test

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
	"github.com/stretchr/testify/require"
)

// TestDebugMessagesRoundTrip encodes and decodes every debug message.
func TestDebugMessagesRoundTrip(t *testing.T) {
	msgs := []cluster.Message{
		admin.DebugRaftRequest{},
		admin.DebugRaftReply{
			Stats: raftcoord.RaftStats{
				ID:           "n0",
				State:        "Leader",
				Leader:       "n0",
				TargetVoters: 3,
				Members: []raftcoord.Member{{
					ID:    "n0",
					Voter: true,
				}},
				Stats: map[string]string{
					"term": "2",
				},
			},
			Error: "none",
		},
		admin.DebugReportsRequest{},
		admin.DebugReportsReply{
			Reports: raftcoord.Reports{
				ID:               "n0",
				Leader:           "n0",
				LeaderAddr:       "a",
				IsLeader:         true,
				LeaderFor:        time.Second,
				Grace:            time.Millisecond,
				HeartbeatTimeout: time.Second,
				ReplaceAfter:     10 * time.Second,
				Nodes: []raftcoord.NodeReport{{
					Node:     "n1",
					BootID:   "boot",
					Reported: true,
					Age:      time.Millisecond,
					DeadFor:  time.Millisecond,
					Live:     true,
					Seats:    2,
					InRaft:   true,
					Voter:    true,
					LSN: map[int]uint64{
						3: 9,
					},
				}},
				Replace: []cluster.ReplaceNode{{
					Old:   "n1",
					New:   "n2",
					Voter: true,
				}},
			},
		},
		admin.DebugShardRequest{Shard: 3},
		admin.DebugShardReply{
			Node: "n0",
			Shard: cluster.ShardDebug{
				ReplicaStatus: cluster.ReplicaStatus{
					Shard:   3,
					Role:    "primary",
					Open:    true,
					LastLSN: 7,
				},
				Term:    2,
				Nonce:   5,
				Version: 9,
				Row: cluster.ShardRow{
					Primary:  "n0",
					Replicas: []string{"n0"},
					InSync:   []string{"n0"},
				},
				Tail: cluster.TailDebug{
					FirstLSN: 1,
					NextLSN:  8,
				},
				Replicator: &cluster.ReplicatorDebug{
					Term:    2,
					LastLSN: 7,
					Followers: []cluster.ReplicaFollowerDebug{{
						Node:      "n1",
						Connected: true,
						Silent:    time.Millisecond,
					}},
				},
				Follower: &cluster.FollowerDebug{
					Primary: "n1",
				},
				Manager: cluster.ManagerDebug{
					NowMS: 5,
				},
			},
		},
		admin.DebugDiscoverRequest{},
		admin.DebugDiscoverReply{
			Node: "n0",
			Discovery: raftcoord.Discovery{
				Seeds: []string{"seeds"},
				Replies: []raftcoord.SeedReply{{
					Addr: "a",
					Reply: raftcoord.DiscoverReply{
						ID:        "n0",
						InCluster: true,
					},
				}},
			},
		},
		admin.DebugReadyRequest{},
		admin.DebugReadyReply{
			Node:    "n0",
			Unready: "the node drains",
		},
	}
	for _, m := range msgs {
		b, err := cluster.EncodeMessage(nil, m)
		require.NoError(t, err)
		got, err := cluster.DecodeMessage(b)
		require.NoError(t, err)
		require.Equal(t, m, got)
	}
}

// TestDebugThroughARaftNode sends every debug request to a node that is not
// the Raft leader.  Reports goes on to the leader.
func TestDebugThroughARaftNode(t *testing.T) {
	net, procs := startRaftCluster(t)
	leader, others := leaderAndOthers(t, procs)
	follower := others[0]
	cl := admin.NewClient(net.Transport("admin"), []string{follower.name})
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()

	tbl, err := cl.InitWait(ctx, 3, 3, nil)
	require.NoError(t, err)
	require.Len(t, tbl.Shards, 3)
	require.Eventually(t, func() bool {
		tbl, _ := follower.coord.Table()
		return stable(tbl, procs)
	}, testWait, 5*time.Millisecond, "the cluster did not become stable")

	st, err := cl.RaftStats(ctx)
	require.NoError(t, err)
	require.Equal(t, follower.name, st.ID)
	require.Equal(t, "Follower", st.State)
	require.Equal(t, leader.name, st.Leader)
	require.Len(t, st.Members, 3)
	require.NotEmpty(t, st.Stats)

	require.Eventually(t, func() bool {
		r, err := cl.Reports(ctx)
		if err != nil || !r.IsLeader || r.ID != leader.name || len(r.Nodes) != 3 {
			return false
		}
		for _, n := range r.Nodes {
			if !n.Reported || !n.Live || n.Seats != 3 {
				return false
			}
		}
		return len(r.Replace) == 0
	}, testWait, 5*time.Millisecond, "the leader did not show three live nodes")

	d, err := cl.ShardDebug(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, 1, d.Shard)
	tbl, _ = follower.coord.Table()
	require.Equal(t, tbl.Shards[1].Primary == follower.name, d.Replicator != nil)
	_, err = cl.ShardDebug(ctx, 9)
	require.ErrorContains(t, err, "has no replica of shard 9")

	got, err := cl.Table(ctx)
	require.NoError(t, err)
	require.Equal(t, tbl.Version, got.Version)

	disc, err := cl.Discover(ctx)
	require.NoError(t, err)
	require.Empty(t, disc.Seeds)
	require.Empty(t, disc.Replies)

	require.Eventually(t, func() bool {
		ready, err := cl.Ready(ctx)
		return err == nil && ready.Node == follower.name && ready.Unready == ""
	}, testWait, 5*time.Millisecond, "the node did not become ready")
}

// TestDebugWithNoRaft sends the debug requests to a node that runs no Raft.
// the Raft requests fail, and the others answer.
func TestDebugWithNoRaft(t *testing.T) {
	net, _, procs := startMemCluster(t)
	cl := admin.NewClient(net.Transport("admin"), []string{"n0"})
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()

	_, err := cl.RaftStats(ctx)
	require.ErrorContains(t, err, "the node runs no Raft")
	_, err = cl.Reports(ctx)
	require.ErrorContains(t, err, "the node runs no Raft")
	_, err = cl.Discover(ctx)
	require.ErrorContains(t, err, "the node runs no Raft")

	ready, err := cl.Ready(ctx)
	require.NoError(t, err)
	require.Equal(t, admin.DebugReadyReply{Node: "n0"}, ready)
	_, err = cl.ShardDebug(ctx, 0)
	require.NoError(t, err)

	// a drain makes the node not ready, and the rows that changed come back.
	res, err := cl.DrainChanges(ctx, "n0", 10*time.Second)
	require.NoError(t, err)
	require.NoError(t, res.Err())
	require.Equal(t, "n0", res.Node)
	require.NotEmpty(t, res.Changed)
	for _, c := range res.Changed {
		require.Contains(t, c.Before.InSync, "n0", "shard %d", c.Shard)
		require.NotContains(t, c.After.InSync, "n0", "shard %d", c.Shard)
	}
	require.True(t, procs[0].node.Status().Draining)
	ready, err = cl.Ready(ctx)
	require.NoError(t, err)
	require.Equal(t, "the node drains", ready.Unready)

	// a replace that the table refuses fails before it is sent.
	err = cl.ReplaceWait(ctx, "n1", "n9", nil)
	require.EqualError(t, err, "n9 is not registered")
}
