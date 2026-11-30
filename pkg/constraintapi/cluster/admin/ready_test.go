package admin_test

import (
	"testing"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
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
			name: "too few voters",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			tbl:        tbl,
			voters:     2,
			wantVoters: 3,
			want:       "Raft has 2 of 3 voters",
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
