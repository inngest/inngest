package admin_test

import (
	"testing"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
	"github.com/stretchr/testify/require"
)

func TestUnready(t *testing.T) {
	tbl := &cluster.Table{
		Nodes: map[string]cluster.NodeInfo{
			"a": {
				BootID: "a1",
			},
			"b": {
				BootID: "b1",
			},
			"c": {
				BootID: "c1",
			},
		},
		Shards: []cluster.ShardRow{
			{
				Primary:  "a",
				Replicas: []string{"a", "b"},
				InSync:   []string{"a", "b"},
			},
			{
				Primary:  "b",
				Replicas: []string{"b", "a"},
				InSync:   []string{"b"},
			},
		},
	}
	tests := []struct {
		name       string
		st         cluster.NodeStatus
		tbl        *cluster.Table
		voters     int
		wantVoters int
		want       string
	}{
		{
			name: "ready",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			tbl:        tbl,
			voters:     3,
			wantVoters: 3,
		},
		{
			name: "voter check skipped",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			tbl: tbl,
		},
		{
			name: "replaced",
			st: cluster.NodeStatus{
				Name:    "b",
				BootID:  "b1",
				Removed: true,
			},
			tbl:  tbl,
			want: "the node was replaced",
		},
		{
			name: "draining",
			st: cluster.NodeStatus{
				Name:     "b",
				BootID:   "b1",
				Draining: true,
			},
			tbl:  tbl,
			want: "the node drains",
		},
		{
			name: "other boot ID",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b2",
			},
			tbl:  tbl,
			want: "the node is not registered",
		},
		{
			name: "no table",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			want: "the node is not registered",
		},
		{
			name: "no shards",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			tbl: &cluster.Table{
				Nodes: tbl.Nodes,
			},
			want: "the table has no shards",
		},
		{
			name: "no seat",
			st: cluster.NodeStatus{
				Name:   "c",
				BootID: "c1",
			},
			tbl:  tbl,
			want: "the node has no seat",
		},
		{
			name: "out of sync",
			st: cluster.NodeStatus{
				Name:   "a",
				BootID: "a1",
			},
			tbl:  tbl,
			want: "the node is not in sync in shard 1",
		},
		{
			name: "quorum of voters (2 of 3)",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			tbl:        tbl,
			voters:     2,
			wantVoters: 3,
		},
		{
			name: "too few voters for quorum",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			tbl:        tbl,
			voters:     1,
			wantVoters: 3,
			want:       "Raft has 1 of 2 voters needed for quorum (target 3)",
		},
		{
			name: "broken replica",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
				Replicas: []cluster.ReplicaStatus{
					{Shard: 0, Role: "broken"},
					{Shard: 1, Role: "primary", Open: true},
				},
			},
			tbl:  tbl,
			want: "replica for shard 0 is broken",
		},
		{
			name: "transferring replica",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
				Replicas: []cluster.ReplicaStatus{
					{Shard: 0, Role: "follower", Transferring: true},
					{Shard: 1, Role: "primary", Open: true},
				},
			},
			tbl:  tbl,
			want: "replica for shard 0 is transferring",
		},
		{
			name: "primary not open",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
				Replicas: []cluster.ReplicaStatus{
					{Shard: 0, Role: "follower"},
					{Shard: 1, Role: "primary", Open: false},
				},
			},
			tbl:  tbl,
			want: "primary replica for shard 1 is not open",
		},
		{
			name: "healthy replicas",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
				Replicas: []cluster.ReplicaStatus{
					{Shard: 0, Role: "follower"},
					{Shard: 1, Role: "primary", Open: true},
				},
			},
			tbl:        tbl,
			voters:     2,
			wantVoters: 3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, admin.Unready(tt.st, tt.tbl, tt.voters, tt.wantVoters))
			reason, why := admin.Readiness(tt.st, tt.tbl, tt.voters, tt.wantVoters)
			require.Equal(t, tt.want, why)
			if why == "" {
				require.Equal(t, admin.ReasonReady, reason)
				return
			}
			require.Contains(t, admin.UnreadyReasons, reason, "the metric tag of %q", why)
		})
	}
}

type fakeMembership struct {
	members []raftcoord.Member
	leader  string
	err     error
}

func (f fakeMembership) Members() ([]raftcoord.Member, error) { return f.members, f.err }
func (f fakeMembership) Leader() string                      { return f.leader }

func TestNodeReadinessQuorumAndLeader(t *testing.T) {
	_, _, procs := startMemCluster(t)
	node := procs[0].node

	twoVoters := []raftcoord.Member{
		{ID: "n0", Voter: true},
		{ID: "n1", Voter: true},
	}
	threeVoters := []raftcoord.Member{
		{ID: "n0", Voter: true},
		{ID: "n1", Voter: true},
		{ID: "n2", Voter: true},
	}

	// 2-of-3 voters with a known leader is Ready (no cascading 503 during single-node restart).
	reason, why := admin.NodeReadiness(node, fakeMembership{members: twoVoters, leader: "n0"}, 3)
	require.Equal(t, admin.ReasonReady, reason)
	require.Empty(t, why)

	// 3-of-3 voters with no leader (partitioned/quorum-less) is NotReady.
	reason, why = admin.NodeReadiness(node, fakeMembership{members: threeVoters, leader: ""}, 3)
	require.Equal(t, admin.ReasonNoLeader, reason)
	require.Equal(t, "Raft has no leader", why)
	require.Contains(t, admin.UnreadyReasons, reason)

	// 1-of-3 voters is below quorum and NotReady.
	reason, why = admin.NodeReadiness(node, fakeMembership{members: twoVoters[:1], leader: "n0"}, 3)
	require.Equal(t, admin.ReasonVoters, reason)
	require.Equal(t, "Raft has 1 of 2 voters needed for quorum (target 3)", why)
}
