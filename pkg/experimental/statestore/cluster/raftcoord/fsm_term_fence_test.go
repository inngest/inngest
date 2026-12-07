package raftcoord

import (
	"fmt"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

// newFSMReplica returns a coordinator with only the state that fsm.Apply
// uses.  it has no Raft instance, so the test calls Apply with each log
// entry in order, the same as Raft does on each replica.
func newFSMReplica() *fsm {
	c := &RaftCoordinator{
		leases:  cluster.NewCoordinatorLeaseBook(time.Second, 10*time.Millisecond),
		table:   cluster.NewTable(),
		addrs:   map[raft.ServerID]string{},
		changed: make(chan struct{}),
	}
	return (*fsm)(c)
}

func fenceLog(t *testing.T, index, term uint64, cmd cluster.Command) *raft.Log {
	t.Helper()
	data, err := cluster.EncodeCommand(cmd)
	require.NoError(t, err)
	return &raft.Log{
		Index: index,
		Term:  term,
		Type:  raft.LogCommand,
		Data:  data,
	}
}

func fenceRegister(id string, expectedTerm uint64) cluster.Command {
	return cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     id,
			Addr:   "10.90.0.9:7000",
			AZ:     "az-b",
			BootID: "boot-" + id,
		},
		ExpectedRaftTerm: expectedTerm,
	}
}

// TestFSMRejectsCommandFromOlderTerm applies one Raft log to three replicas.
// a leader of term 2 stamps a command with term 2, and a leader of term 3
// appends it.  every replica must refuse that entry and keep its table, and
// every replica must apply the next entry that has the term of its log entry.
// without the check, the table takes a change that a leader decided in a term
// that ended.
func TestFSMRejectsCommandFromOlderTerm(t *testing.T) {
	entries := []struct {
		name    string
		log     *raft.Log
		applied bool
		node    string
	}{
		{
			name: "init in term 2",
			log: fenceLog(t, 1, 2, cluster.Command{
				Type: cluster.CmdInit,
				Nodes: []cluster.NodeRow{{
					ID:     "n0",
					Addr:   "10.90.0.1:7000",
					AZ:     "az-a",
					BootID: "boot-n0",
					Voter:  true,
				}},
				RF:               1,
				NumRunShards:     1,
				ExpectedRaftTerm: 2,
			}),
			applied: true,
			node:    "n0",
		},
		{
			name:    "term 2 command in a term 3 entry",
			log:     fenceLog(t, 2, 3, fenceRegister("stale", 2)),
			applied: false,
			node:    "stale",
		},
		{
			name:    "term 3 command in a term 3 entry",
			log:     fenceLog(t, 3, 3, fenceRegister("current", 3)),
			applied: true,
			node:    "current",
		},
	}

	replicas := []*fsm{newFSMReplica(), newFSMReplica(), newFSMReplica()}
	for _, e := range entries {
		var tables []*cluster.Table
		for i, r := range replicas {
			c := (*RaftCoordinator)(r)
			before := c.Table()
			res, ok := r.Apply(e.log).(applyResult)
			require.True(t, ok, "%s: replica %d", e.name, i)
			after := c.Table()
			_, has := after.Node(e.node)
			if e.applied {
				require.NoError(t, res.err, "%s: replica %d", e.name, i)
				require.Equal(t, before.Version+1, after.Version, "%s: replica %d", e.name, i)
				require.True(t, has, "%s: replica %d does not have node %s", e.name, i, e.node)
			} else {
				require.ErrorIs(t, res.err, cluster.ErrNotLeader, "%s: replica %d", e.name, i)
				require.Nil(t, res.table, "%s: replica %d", e.name, i)
				require.Same(t, before, after, "%s: replica %d changed its table", e.name, i)
				require.False(t, has, "%s: replica %d has node %s", e.name, i, e.node)
			}
			tables = append(tables, after)
		}
		for i := 1; i < len(tables); i++ {
			require.Equal(t, tables[0], tables[i], fmt.Sprintf("%s: replica %d table differs from replica 0", e.name, i))
		}
	}
}
