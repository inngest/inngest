package constraintstore

import (
	"bytes"
	"testing"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
	"github.com/stretchr/testify/require"
)

// testStatus is a cluster of three nodes and one spare during a rolling
// restart.  the process at the address of c is the spare d.  e did not
// answer.
func testStatus() admin.ClusterStatus {
	tbl := &cluster.Table{
		Version: 7,
		RF:      3,
		Nodes: map[string]cluster.NodeInfo{
			"a": {
				Addr:   "10.0.0.1:7400",
				BootID: "aaaaaaaa-1",
			},
			"b": {
				Addr:   "10.0.0.2:7400",
				BootID: "bbbbbbbb-1",
			},
			"c": {
				Addr:   "10.0.0.3:7400",
				BootID: "cccccccc-1",
			},
			"d": {
				Addr:   "10.0.0.3:7400",
				BootID: "dddddddd-1",
			},
			"e": {
				Addr:   "10.0.0.5:7400",
				BootID: "eeeeeeee-1",
			},
		},
		Shards: []cluster.ShardRow{
			{
				Primary:  "a",
				Replicas: []string{"a", "b", "c"},
				InSync:   []string{"a", "b"},
			},
			{
				Primary:  "b",
				Replicas: []string{"b", "c", "a"},
				InSync:   []string{"b", "a"},
			},
		},
	}
	members := []raftcoord.Member{
		{
			ID:    "a",
			Voter: true,
		},
		{
			ID:    "b",
			Voter: true,
		},
		{
			ID:    "c",
			Voter: true,
		},
		{
			ID: "d",
		},
	}
	reply := func(name, boot string, draining bool, replicas ...cluster.ReplicaStatus) *admin.StatusReply {
		return &admin.StatusReply{
			Node: cluster.NodeStatus{
				Name:     name,
				BootID:   boot,
				Draining: draining,
				Replicas: replicas,
			},
			Table:   tbl,
			Members: members,
			Leader:  "b",
		}
	}
	d := reply("d", "dddddddd-1", false)
	return admin.ClusterStatus{
		Seed:  "10.0.0.1:7400",
		Table: tbl,
		Nodes: []admin.NodeView{
			{
				Name: "a",
				Addr: "10.0.0.1:7400",
				Status: reply("a", "aaaaaaaa-1", false,
					cluster.ReplicaStatus{
						Shard:   0,
						Role:    "primary",
						LastLSN: 100,
					},
					cluster.ReplicaStatus{
						Shard:   1,
						Role:    "follower",
						LastLSN: 47,
					},
				),
			},
			{
				Name: "b",
				Addr: "10.0.0.2:7400",
				Status: reply("b", "bbbbbbbb-1", true,
					cluster.ReplicaStatus{
						Shard:   0,
						Role:    "follower",
						LastLSN: 97,
					},
					cluster.ReplicaStatus{
						Shard:   1,
						Role:    "primary",
						LastLSN: 50,
					},
				),
			},
			{
				Name:   "c",
				Addr:   "10.0.0.3:7400",
				Status: d,
			},
			{
				Name:   "d",
				Addr:   "10.0.0.3:7400",
				Status: d,
			},
			{
				Name:  "e",
				Addr:  "10.0.0.5:7400",
				Error: "connection refused",
			},
		},
	}
}

func TestRenderStatus(t *testing.T) {
	var out bytes.Buffer
	renderStatus(&out, testStatus())
	want := `Raft leader:      b
Raft voters:      a, b, c
Raft non-voters:  d
table version:    7

NODE  ADDR           BOOT ID   REACHABLE                     DRAINING  SPARE  READY
a     10.0.0.1:7400  aaaaaaaa  yes                           no        no     yes
b     10.0.0.2:7400  bbbbbbbb  yes                           yes       no     no, the node drains
c     10.0.0.3:7400  cccccccc  no, d answers at the address  -         no     -
d     10.0.0.3:7400  dddddddd  yes                           no        yes    no, the node has no seat
e     10.0.0.5:7400  eeeeeeee  no, connection refused        -         yes    -

SHARD  PRIMARY  REPLICAS  IN SYNC  FOLLOWER LAG
0      a        a,b,c     a,b      b=3 c=?
1      b        b,c,a     b,a      c=? a=3
`
	require.Equal(t, want, out.String())
}

func TestRenderStatusWithNoShards(t *testing.T) {
	st := testStatus()
	st.Table = &cluster.Table{}
	st.Nodes = nil
	var out bytes.Buffer
	renderStatus(&out, st)
	want := `Raft leader:      -
Raft voters:      -
Raft non-voters:  -
table version:    0

NODE  ADDR  BOOT ID  REACHABLE  DRAINING  SPARE  READY

the table has no shards
`
	require.Equal(t, want, out.String())
}

func TestRenderChanges(t *testing.T) {
	before := testStatus().Table
	after := before.Clone()
	after.Shards[1].Primary = "a"
	after.Shards[1].InSync = []string{"a"}

	var out bytes.Buffer
	renderChanges(&out, changedRows(before, after))
	require.Equal(t, "shard 1: primary b -> a, in sync b,a -> a\n", out.String())

	out.Reset()
	renderChanges(&out, changedRows(before, before))
	require.Equal(t, "no shard row changed\n", out.String())
}

func TestReplaceBlocker(t *testing.T) {
	tbl := testStatus().Table
	require.Equal(t, "a is in the in-sync set of shards 0,1, drain it first", replaceBlocker(tbl, "a", "d"))
	require.Equal(t, "x is not registered", replaceBlocker(tbl, "c", "x"))
	require.Equal(t, "x is not in the table", replaceBlocker(tbl, "x", "d"))
	require.Equal(t, "a is a replica of shard 0 already", replaceBlocker(tbl, "c", "a"))
	require.Equal(t, "", replaceBlocker(tbl, "c", "d"))

	done := tbl.Clone()
	done.Removed = map[string]string{
		"c": "d",
	}
	require.Equal(t, "", replaceBlocker(done, "c", "d"))
	require.Equal(t, "c was replaced by d", replaceBlocker(done, "c", "e"))
}

func TestReplaceProgress(t *testing.T) {
	st := testStatus()
	line, done := replaceProgress(st, "c")
	require.Equal(t, "c is in sync in 0 of 2 shards, Raft voter yes", line)
	require.False(t, done)

	st.Table = st.Table.Clone()
	for i := range st.Table.Shards {
		st.Table.Shards[i].InSync = append(st.Table.Shards[i].InSync, "c")
	}
	line, done = replaceProgress(st, "c")
	require.Equal(t, "c is in sync in 2 of 2 shards, Raft voter yes", line)
	require.True(t, done)

	line, done = replaceProgress(st, "d")
	require.Equal(t, "d is in sync in 0 of 0 shards, Raft voter no", line)
	require.False(t, done)

	// a non-voter replacement finishes once every seat is in sync, even when
	// Raft does not give it a vote.
	nonVoter := testStatus()
	nonVoter.Table = nonVoter.Table.Clone()
	nonVoter.Table.Shards[0].Replicas = []string{"a", "b", "d"}
	nonVoter.Table.Shards[0].InSync = []string{"a", "b", "d"}
	line, done = replaceProgress(nonVoter, "d")
	require.Equal(t, "d is in sync in 1 of 1 shards, Raft voter no", line)
	require.True(t, done)

	// when the table asks for a vote, it waits until Raft gives it one.
	info := nonVoter.Table.Nodes["d"]
	info.Voter = true
	nonVoter.Table.Nodes["d"] = info
	line, done = replaceProgress(nonVoter, "d")
	require.Equal(t, "d is in sync in 1 of 1 shards, Raft voter no", line)
	require.False(t, done)
}
