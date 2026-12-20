package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

func TestFailover(t *testing.T) {
	for _, mode := range []string{"transfer", "external"} {
		t.Run(mode, func(t *testing.T) { checkFailover(t, mode) })
	}
}

func checkFailover(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	clock := sys.NewRealClock()
	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{Clock: clock, LeaderID: "a", LeaderAddr: "a"})
	defer coord.Close()
	tr := cluster.NewMemTransport(clock)
	var rows []cluster.NodeRow
	for _, id := range []string{"a", "b", "c"} {
		rows = append(rows, cluster.NodeRow{ID: id, Addr: id, AZ: id, BootID: id + "-1", Voter: true, FormatVersion: cluster.CurrentFormatVersion})
	}
	tbl, err := coord.Propose(ctx, cluster.Command{Type: cluster.CmdInit, RF: 3, Nodes: rows, NumQueueShards: 1, LeaseTTLMS: 1200})
	require.NoError(t, err)
	sid := tbl.QueueShardIDs[0]
	for i, row := range rows {
		if row.ID == tbl.Shards[sid].Primary {
			rows[i], rows[2] = rows[2], rows[i]
			break
		}
	}
	nodes := make(map[string]*cluster.Node)
	for _, row := range rows {
		n, err := cluster.NewNode(cluster.NodeConfig{NodeID: row.ID, Addr: row.Addr, AZ: row.AZ, BootID: row.BootID, Voter: true, Clock: clock, Coordinator: coord, Transport: tr.Client(row.ID), ReportInterval: 50 * time.Millisecond, KeyTTL: time.Hour, DataDir: t.TempDir(), WALStripes: 4, WALSegmentBytes: 1 << 20})
		require.NoError(t, err)
		defer n.Close()
		tr.Register(row.ID, n.HandleRPC)
		nodes[row.ID] = n
	}
	primary := tbl.Shards[sid].Primary
	for name, node := range nodes {
		if name != primary {
			require.NoError(t, node.Start(ctx))
		}
	}
	require.NoError(t, nodes[primary].Start(ctx))
	require.Eventually(t, func() bool {
		s := coord.Table().Shards[sid]
		return s.Primary != "" && s.MinCommittedTerm >= s.Term && nodes[s.Primary].Replica(sid) != nil && nodes[s.Primary].Replica(sid).IsOpen()
	}, 5*time.Second, 10*time.Millisecond)
	connections := 0
	o := options{mode: mode, jobs: 103, queues: 5, workers: 8, ttl: time.Minute, seeds: []string{"a", "b", "c"},
		connect: func(seeds []string) (*cluster.Client, func(), error) {
			connections++
			if connections == 2 {
				require.Equal(t, "external", mode)
				require.NotContains(t, seeds, primary)
				require.Len(t, seeds, 2)
				tr.Isolate(primary)
				require.NoError(t, nodes[primary].Close())
				current := coord.Table()
				sr := current.Shards[sid]
				target := seeds[0]
				_, err := coord.Propose(ctx, cluster.Command{
					Type: cluster.CmdElectPrimary, ShardID: sid, ExpectedEpoch: sr.Epoch, ExpectedTerm: sr.Term,
					NodeID: target, CandidateBootID: current.Nodes[target].BootID, CandidateTerm: sr.Term, NewInSync: seeds,
				})
				require.NoError(t, err)
			}
			cl, err := cluster.NewClient(cluster.ClientConfig{Seeds: seeds, Transport: tr.Client("load"), Clock: clock})
			return cl, func() { _ = cl.Close() }, err
		},
		inspect: func(_ context.Context, node cluster.NodeRow, sid uint32) (cluster.ShardDebug, error) {
			d, ok := nodes[node.ID].ShardDebug(sid)
			if !ok {
				return d, errors.New("missing shard")
			}
			return d, nil
		},
	}
	require.NoError(t, o.verify(ctx))
}

func TestRouting(t *testing.T) {
	tbl := &cluster.Table{RF: 3, QueueShardIDs: []uint32{1, 2}, Shards: map[uint32]cluster.ShardRow{}}
	for i := range 2 {
		sid := uint32(i + 1)
		tbl.Shards[sid] = cluster.ShardRow{ShardID: sid, Primary: fmt.Sprintf("n%d", i), Term: 3, MinCommittedTerm: 3, InSync: []string{"n0", "n1", "n2"}}
	}
	opts := options{prefer: "n1"}
	owner, target, err := opts.selectShard(tbl)
	require.NoError(t, err)
	require.Equal(t, "n1", owner.Primary)
	require.Equal(t, "n0", target)
	opts.to = "n2"
	_, target, err = opts.selectShard(tbl)
	require.NoError(t, err)
	require.Equal(t, "n2", target)
	tbl.RF = 2
	_, _, err = opts.selectShard(tbl)
	require.Error(t, err)
}
