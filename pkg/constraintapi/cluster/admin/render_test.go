package admin_test

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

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
				Protocols: cluster.ProtocolRange{
					Min: 1,
					Max: 2,
				},
			},
			"b": {
				Addr:   "10.0.0.2:7400",
				BootID: "bbbbbbbb-1",
				Protocols: cluster.ProtocolRange{
					Min: 1,
					Max: 2,
				},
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
						Open:    true,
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
	require.NoError(t, admin.RenderStatus(&out, testStatus(), false))
	want := `Raft leader:      b
Raft voters:      a, b, c
Raft non-voters:  d
table version:    7
active protocol:  1

NODE  ADDR           BOOT ID   PROTOCOLS  REACHABLE                     DRAINING  SPARE  READY
a     10.0.0.1:7400  aaaaaaaa  1-2        yes                           no        no     yes
b     10.0.0.2:7400  bbbbbbbb  1-2        yes                           yes       no     no, the node drains
c     10.0.0.3:7400  cccccccc  1          no, d answers at the address  -         no     -
d     10.0.0.3:7400  dddddddd  1          yes                           no        yes    no, the node has no seat
e     10.0.0.5:7400  eeeeeeee  1          no, connection refused        -         yes    -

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
	require.NoError(t, admin.RenderStatus(&out, st, false))
	want := `Raft leader:      -
Raft voters:      -
Raft non-voters:  -
table version:    0
active protocol:  1

NODE  ADDR  BOOT ID  PROTOCOLS  REACHABLE  DRAINING  SPARE  READY

the table has no shards
`
	require.Equal(t, want, out.String())
}

func TestRenderDrain(t *testing.T) {
	before := testStatus().Table
	after := before.Clone()
	after.Shards[1].Primary = "a"
	after.Shards[1].InSync = []string{"a"}

	var out bytes.Buffer
	res := admin.DrainResult{
		Node:    "b",
		Changed: admin.ChangedRows(before, after),
	}
	require.NoError(t, admin.RenderDrain(&out, res, false))
	require.Equal(t, "shard 1: primary b -> a, in sync b,a -> a\n", out.String())

	out.Reset()
	require.NoError(t, admin.RenderDrain(&out, admin.DrainResult{Changed: admin.ChangedRows(before, before)}, false))
	require.Equal(t, "no shard row changed\n", out.String())
}

func TestReplaceBlocker(t *testing.T) {
	tbl := testStatus().Table
	require.Equal(t, "a is in the in-sync set of shards 0,1, drain it first", admin.ReplaceBlocker(tbl, "a", "d"))
	require.Equal(t, "x is not registered", admin.ReplaceBlocker(tbl, "c", "x"))
	require.Equal(t, "x is not in the table", admin.ReplaceBlocker(tbl, "x", "d"))
	require.Equal(t, "a is a replica of shard 0 already", admin.ReplaceBlocker(tbl, "c", "a"))
	require.Equal(t, "", admin.ReplaceBlocker(tbl, "c", "d"))

	done := tbl.Clone()
	done.Removed = map[string]string{
		"c": "d",
	}
	require.Equal(t, "", admin.ReplaceBlocker(done, "c", "d"))
	require.Equal(t, "c was replaced by d", admin.ReplaceBlocker(done, "c", "e"))
}

func TestReplaceProgress(t *testing.T) {
	st := testStatus()
	line, done := admin.ReplaceProgress(st, "c")
	require.Equal(t, "c is in sync in 0 of 2 shards, Raft voter yes", line)
	require.False(t, done)

	st.Table = st.Table.Clone()
	for i := range st.Table.Shards {
		st.Table.Shards[i].InSync = append(st.Table.Shards[i].InSync, "c")
	}
	line, done = admin.ReplaceProgress(st, "c")
	require.Equal(t, "c is in sync in 2 of 2 shards, Raft voter yes", line)
	require.True(t, done)

	line, done = admin.ReplaceProgress(st, "d")
	require.Equal(t, "d is in sync in 0 of 0 shards, Raft voter no", line)
	require.False(t, done)

	// a non-voter replacement finishes once every seat is in sync, even when
	// Raft does not give it a vote.
	nonVoter := testStatus()
	nonVoter.Table = nonVoter.Table.Clone()
	nonVoter.Table.Shards[0].Replicas = []string{"a", "b", "d"}
	nonVoter.Table.Shards[0].InSync = []string{"a", "b", "d"}
	line, done = admin.ReplaceProgress(nonVoter, "d")
	require.Equal(t, "d is in sync in 1 of 1 shards, Raft voter no", line)
	require.True(t, done)

	// when the table asks for a vote, it waits until Raft gives it one.
	info := nonVoter.Table.Nodes["d"]
	info.Voter = true
	nonVoter.Table.Nodes["d"] = info
	line, done = admin.ReplaceProgress(nonVoter, "d")
	require.Equal(t, "d is in sync in 1 of 1 shards, Raft voter no", line)
	require.False(t, done)
}

func TestRenderRaft(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, admin.RenderRaft(&out, raftcoord.RaftStats{
		ID:           "a",
		State:        "Follower",
		Leader:       "b",
		TargetVoters: 3,
		Members: []raftcoord.Member{
			{
				ID:    "a",
				Voter: true,
			},
			{
				ID: "d",
			},
		},
		Stats: map[string]string{
			"term":           "4",
			"last_log_index": "12",
		},
	}, false))
	want := `node:           a
state:          Follower
Raft leader:    b
target voters:  3

MEMBER  VOTER
a       yes
d       no

STAT            VALUE
last_log_index  12
term            4
`
	require.Equal(t, want, out.String())
}

func TestRenderReports(t *testing.T) {
	r := raftcoord.Reports{
		ID:               "b",
		Leader:           "b",
		LeaderAddr:       "10.0.0.2:7400",
		IsLeader:         true,
		LeaderFor:        90 * time.Second,
		HeartbeatTimeout: time.Second,
		ReplaceAfter:     10 * time.Second,
		Nodes: []raftcoord.NodeReport{
			{
				Node:     "a",
				BootID:   "aaaaaaaa-1",
				Reported: true,
				Age:      120 * time.Millisecond,
				DeadFor:  120 * time.Millisecond,
				Live:     true,
				Seats:    2,
				InRaft:   true,
				Voter:    true,
				LSN: map[int]uint64{
					1: 47,
					0: 100,
				},
			},
			{
				Node:    "c",
				BootID:  "cccccccc-1",
				DeadFor: 12 * time.Second,
				Seats:   2,
				InRaft:  true,
				Voter:   true,
			},
			{
				Node:     "d",
				BootID:   "dddddddd-1",
				Reported: true,
				Age:      80 * time.Millisecond,
				Live:     true,
				InRaft:   true,
			},
		},
		Replace: []cluster.ReplaceNode{{
			Old:   "c",
			New:   "d",
			Voter: true,
		}},
	}
	var out bytes.Buffer
	require.NoError(t, admin.RenderReports(&out, r, false))
	want := `node:               b, the Raft leader
Raft leader:        b
leader for:         1m30s
grace left:         -
heartbeat timeout:  1s
replace after:      10s

NODE  BOOT ID   LIVE  REPORT AGE  DEAD FOR  SEATS  RAFT       LSN
a     aaaaaaaa  yes   120ms       -         2      voter      0=100 1=47
c     cccccccc  no    -           12s       2      voter      -
d     dddddddd  yes   80ms        -         0      non-voter  -

replace now:
  the seats of c go to d, with the Raft vote
`
	require.Equal(t, want, out.String())

	out.Reset()
	r.IsLeader = false
	r.Nodes = nil
	r.Replace = nil
	r.LeaderFor = 0
	require.NoError(t, admin.RenderReports(&out, r, false))
	want = `node:               b, not the Raft leader, it has no reports
Raft leader:        b
leader for:         -
grace left:         -
heartbeat timeout:  1s
replace after:      10s

NODE  BOOT ID  LIVE  REPORT AGE  DEAD FOR  SEATS  RAFT  LSN

replace now:  none
`
	require.Equal(t, want, out.String())
}

func TestRenderShard(t *testing.T) {
	d := cluster.ShardDebug{
		ReplicaStatus: cluster.ReplicaStatus{
			Shard:      0,
			Role:       "primary",
			Open:       true,
			LastLSN:    100,
			AppliedLSN: 0,
		},
		Term:    3,
		Nonce:   9,
		Version: 7,
		Row: cluster.ShardRow{
			Epoch:    4,
			Term:     3,
			Primary:  "a",
			Replicas: []string{"a", "b", "c"},
			InSync:   []string{"a", "b"},
		},
		Tail: cluster.TailDebug{
			FirstLSN:  61,
			NextLSN:   101,
			Records:   40,
			Chunks:    2,
			Bytes:     2048,
			MaxBytes:  4096,
			Window:    10 * time.Second,
			OldestAge: 1500 * time.Millisecond,
		},
		Replicator: &cluster.ReplicatorDebug{
			Term:          3,
			Epoch:         4,
			LastLSN:       100,
			Pending:       2,
			PendingTwo:    1,
			OldestPending: 3 * time.Millisecond,
			Followers: []cluster.ReplicaFollowerDebug{
				{
					Node:      "b",
					InSync:    true,
					Connected: true,
					Acked:     97,
					Silent:    2 * time.Millisecond,
					Next:      101,
					Ready:     true,
				},
				{
					Node:           "c",
					Connected:      true,
					Acked:          90,
					Silent:         time.Millisecond,
					Next:           101,
					Ready:          true,
					Transfer:       true,
					Expanding:      true,
					ExpandTarget:   95,
					ExpandProposed: true,
				},
			},
		},
		Manager: cluster.ManagerDebug{
			NowMS:            5000,
			IdempotencyEndMS: 8000,
		},
	}
	var out bytes.Buffer
	require.NoError(t, admin.RenderShard(&out, d, false))
	want := `shard:          0
role:           primary, open
term:           3
nonce:          9
row:            version 7, epoch 4, term 3, primary a, replicas a,b,c, in sync a,b
last LSN:       100
applied LSN:    0
transferring:   no
tail:           LSN 61 to 101, 40 records in 2 chunks, 2048 of 4096 bytes, oldest 1.5s of 10s
manager clock:  5000 ms, idempotency records until 8000 ms
replicator:     term 3, epoch 4, last LSN 100, stopped no
pending:        2 cycles, 1 at level two, oldest 3ms

FOLLOWER  IN SYNC  CONNECTED  ACKED  BEHIND  SILENT  NEXT  READY  BROKEN  EXPANDING
b         yes      yes        97     3       2ms     101   yes    no      no
c         no       yes        90     10      1ms     101   yes    no      to 95, proposed
`
	require.Equal(t, want, out.String())

	out.Reset()
	d.Role = "follower"
	d.Open = false
	d.Replicator = nil
	d.Follower = &cluster.FollowerDebug{
		Primary:   "a",
		Term:      3,
		Connected: true,
	}
	require.NoError(t, admin.RenderShard(&out, d, false))
	require.Contains(t, out.String(), "role:           follower\n")
	require.Contains(t, out.String(), "follower:       primary a, term 3, connected yes\n")
	require.NotContains(t, out.String(), "replicator")
}

func TestRenderDiscover(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, admin.RenderDiscover(&out, raftcoord.Discovery{
		Seeds: []string{"store:7400"},
		Replies: []raftcoord.SeedReply{
			{
				Addr: "10.0.0.1:7400",
				Reply: raftcoord.DiscoverReply{
					ID:        "a",
					RaftAddr:  "10.0.0.1:7401",
					InCluster: true,
				},
			},
			{
				Addr: "10.0.0.9:7400",
				Reply: raftcoord.DiscoverReply{
					ID:       "e",
					RaftAddr: "10.0.0.9:7401",
					Fresh:    []string{"e", "f"},
				},
			},
		},
	}, false))
	want := `seeds:  store:7400

ADDR           NODE  RAFT ADDR      IN CLUSTER  FRESH NODES IT SAW
10.0.0.1:7400  a     10.0.0.1:7401  yes         -
10.0.0.9:7400  e     10.0.0.9:7401  no          e,f
`
	require.Equal(t, want, out.String())

	out.Reset()
	require.NoError(t, admin.RenderDiscover(&out, raftcoord.Discovery{}, false))
	require.Equal(t, "seeds:  -\n\nno address answered\n", out.String())
}

func TestRenderSmallAnswers(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, admin.RenderReady(&out, admin.DebugReadyReply{Node: "a"}, false))
	require.NoError(t, admin.RenderReady(&out, admin.DebugReadyReply{
		Node:    "d",
		Unready: "the node has no seat",
	}, false))
	require.NoError(t, admin.RenderReplace(&out, "c", "d", false))
	require.NoError(t, admin.RenderInit(&out, testStatus().Table, false))
	want := `a is ready
d is not ready, the node has no seat
d has the seats of c and is in sync in every one of them
the table has 2 shards with 3 replicas each
`
	require.Equal(t, want, out.String())
}

// TestRenderJSON writes every answer with asJSON.  the output is the value
// as indented JSON, and the table is JSON also without asJSON.
func TestRenderJSON(t *testing.T) {
	tbl := testStatus().Table
	var out bytes.Buffer
	require.NoError(t, admin.RenderTable(&out, tbl, false))
	var got cluster.Table
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	require.Equal(t, *tbl, got)

	out.Reset()
	require.NoError(t, admin.RenderReplace(&out, "c", "d", true))
	require.JSONEq(t, `{"Old":"c","New":"d"}`, out.String())

	out.Reset()
	require.NoError(t, admin.RenderReady(&out, admin.DebugReadyReply{Node: "a"}, true))
	require.JSONEq(t, `{"Node":"a"}`, out.String())

	out.Reset()
	res := admin.DrainResult{
		Node:  "b",
		Error: "late",
	}
	require.NoError(t, admin.RenderDrain(&out, res, true))
	require.JSONEq(t, `{"Node":"b","Error":"late","Changed":null}`, out.String())
	require.EqualError(t, res.Err(), "late")
	require.NoError(t, admin.DrainResult{}.Err())
}
