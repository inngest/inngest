package raftcoord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

// tsInit proposes CmdInit with a routing table row for each node of nodes.
// the boot ID of node nX is bX.
func tsInit(t *testing.T, h *discHarness, nodes []*discNode) *cluster.Table {
	t.Helper()
	rows := make([]cluster.NodeRow, 0, len(nodes))
	for i, n := range nodes {
		rows = append(rows, cluster.NodeRow{
			ID:     n.id,
			Addr:   n.addr,
			AZ:     fmt.Sprintf("az-%d", i%3),
			BootID: "b" + n.id[1:],
			Voter:  true,
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var err error
	require.Eventually(t, func() bool {
		_, err = h.waitLeader().coord.Propose(ctx, cluster.Command{
			Type:         cluster.CmdInit,
			Nodes:        rows,
			RF:           2,
			NumRunShards: 2,
		})
		return err == nil || errors.Is(err, cluster.ErrAlreadyExists)
	}, 20*time.Second, 50*time.Millisecond, "CmdInit failed: %v", err)
	return h.waitLeader().coord.Table()
}

// tsReport sends a heartbeat report for each live node of h to the leader.
func tsReport(ctx context.Context, h *discHarness) {
	lead := h.waitLeader()
	for _, n := range h.nodes {
		if n.killed {
			continue
		}
		_, _ = lead.coord.Report(ctx, cluster.NodeReport{
			NodeID:   n.id,
			BootID:   "b" + n.id[1:],
			SentMono: h.clk.MonoNow(),
		})
	}
}

// tsAdvance moves the clock in steps of mdStep and reports every live node
// after each step until done is true or d passed.
func tsAdvance(ctx context.Context, h *discHarness, d time.Duration, done func() bool) bool {
	for moved := time.Duration(0); moved < d; moved += mdStep {
		h.clk.Advance(mdStep)
		tsReport(ctx, h)
		time.Sleep(mdRealPause)
		if done() {
			return true
		}
	}
	return done()
}

func tsVoters(n *discNode) (voters, nonvoters []string) {
	f := n.coord.Raft().GetConfiguration()
	if f.Error() != nil {
		return nil, nil
	}
	for _, s := range f.Configuration().Servers {
		if s.Suffrage == raft.Voter {
			voters = append(voters, string(s.ID))
		} else {
			nonvoters = append(nonvoters, string(s.ID))
		}
	}
	return voters, nonvoters
}

func tsNodeByRaftID(h *discHarness, raftID string) *discNode {
	for _, n := range h.nodes {
		if !n.killed && n.coord.RaftID() == raftID {
			return n
		}
	}
	return nil
}

// TestTableVoterTargetFromTable bootstraps five voters with BootstrapExpect 5
// and adds two nodes that only join.  CmdInit writes the voter target 5 into
// the routing table.  a voter dies, and the leader promotes a join-only node.
// leadership moves to that node, which has no voter target in its config.
// when the next voter dies, it must promote the other join-only node, so the
// cluster has five voters again.
func TestTableVoterTargetFromTable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	h := newDiscHarness(t)
	// the slow Raft timeouts keep leadership on the node that gets it.
	five := func(cfg *Config) {
		cfg.BootstrapExpect = 5
		cfg.TuneRaft = mdDiskRaft
		mdTimers(cfg)
	}
	joinOnly := func(cfg *Config) {
		cfg.BootstrapExpect = 0
		cfg.TuneRaft = mdDiskRaft
		mdTimers(cfg)
	}
	var nodes []*discNode
	for i := range 5 {
		id := "n" + strconv.Itoa(i)
		nodes = append(nodes, h.startNode(id, fmt.Sprintf("10.0.0.%d", i+1), "raft-"+id, five))
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(nodes...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 5
	}, 30*time.Second, 15*time.Millisecond)
	nodes = append(nodes,
		h.startNode("n5", "10.0.0.6", "raft-n5", joinOnly),
		h.startNode("n6", "10.0.0.7", "raft-n6", joinOnly),
	)
	require.Eventually(t, func() bool {
		_, nv := tsVoters(h.waitLeader())
		return len(nv) == 2
	}, 20*time.Second, 15*time.Millisecond)
	tbl := tsInit(t, h, nodes)
	require.Equal(t, 5, tbl.TargetVoters, "CmdInit must write the voter target of the bootstrap config")

	// a voter that is not the leader dies.  the leader removes it, and the
	// replace loop promotes a join-only node to reach the target again.
	removeVoter := func() {
		lead := h.waitLeader()
		voters, _ := tsVoters(lead)
		for _, id := range voters {
			n := tsNodeByRaftID(h, id)
			if n == nil || n == lead || n.id == "n5" || n.id == "n6" {
				continue
			}
			require.NoError(t, lead.coord.RemoveServer(ctx, id))
			h.kill(n)
			return
		}
		t.Fatal("no voter to remove")
	}
	fiveVoters := func() bool {
		voters, _ := tsVoters(h.waitLeader())
		return len(voters) == 5
	}
	removeVoter()
	require.True(t, tsAdvance(ctx, h, 4*mdReplaceAfter, fiveVoters), "the bootstrap leader must promote a join-only node")

	lead := h.waitLeader()
	var promoted *discNode
	voters, _ := tsVoters(lead)
	for _, id := range voters {
		if n := tsNodeByRaftID(h, id); n != nil && (n.id == "n5" || n.id == "n6") {
			promoted = n
		}
	}
	require.NotNil(t, promoted)
	require.NoError(t, lead.coord.Raft().LeadershipTransferToServer(raft.ServerID(promoted.coord.RaftID()), raft.ServerAddress(promoted.raddr)).Error())
	require.Eventually(t, promoted.coord.IsLeader, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, 3, promoted.coord.configTargetVoters(), "the join-only leader has no voter target in its config")

	removeVoter()
	require.True(t, tsAdvance(ctx, h, 4*mdReplaceAfter, func() bool {
		require.True(t, promoted.coord.IsLeader(), "leadership must stay on the join-only node")
		return fiveVoters()
	}), "a join-only leader must restore the voter target of the routing table")
}

// TestTableMarkNodesSeenOutsideTable commits CmdMarkNodesSeen.  the table
// version must not change, the table must stay the same value and no table
// watcher may wake.  the last seen times must reach every node, survive a
// leader change and reach a node that gets the state from a Raft snapshot.
func TestTableMarkNodesSeenOutsideTable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newDiscHarness(t)
	snapshotted := func(cfg *Config) {
		cfg.DisableAutoVoterReplace = true
		cfg.TuneRaft = func(conf *raft.Config) {
			mdDiskRaft(conf)
			conf.TrailingLogs = 1
		}
	}
	nodes := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", snapshotted),
		h.startNode("n1", "10.0.0.2", "raft-n1", snapshotted),
		h.startNode("n2", "10.0.0.3", "raft-n2", snapshotted),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(nodes...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 20*time.Second, 15*time.Millisecond)
	tsInit(t, h, nodes)
	lead := h.waitLeader()
	before := lead.coord.Table()
	lead.coord.mu.Lock()
	changed := lead.coord.changed
	lead.coord.mu.Unlock()
	watched := make(chan error, 1)
	go func() {
		wctx, wcancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer wcancel()
		_, err := lead.coord.Watch(wctx, before.Version)
		watched <- err
	}()

	seenAt := h.clk.NowMS()
	_, err := lead.coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdMarkNodesSeen,
		SeenNodes:   []string{"n0", "n1"},
		LeaderNowMS: seenAt,
	})
	require.NoError(t, err)
	var coords []*RaftCoordinator
	for _, n := range nodes {
		coords = append(coords, n.coord)
	}
	mdRequireLastSeen(t, coords, "n0", seenAt)
	mdRequireLastSeen(t, coords, "n1", seenAt)
	for _, n := range nodes {
		require.Equal(t, before.Version, n.coord.Table().Version, "CmdMarkNodesSeen must not change the table version")
	}
	require.Same(t, before, lead.coord.Table(), "CmdMarkNodesSeen must not replace the table")
	select {
	case <-changed:
		t.Fatal("CmdMarkNodesSeen must not wake table watchers")
	default:
	}
	require.ErrorIs(t, <-watched, context.DeadlineExceeded, "a table watcher must not return without a new table version")

	// the leader writes a snapshot and keeps one log entry, so a new node gets
	// the state from the snapshot.
	require.NoError(t, lead.coord.Snapshot())
	late := h.startNode("n3", "10.0.0.4", "raft-n3", snapshotted)
	require.Eventually(t, late.coord.InCluster, 20*time.Second, 15*time.Millisecond)
	require.Eventually(t, func() bool {
		return late.coord.Raft().Stats()["last_snapshot_index"] != "0"
	}, 10*time.Second, 10*time.Millisecond, "the new node must install the snapshot of the leader")
	mdRequireLastSeen(t, []*RaftCoordinator{late.coord}, "n0", seenAt)
	mdRequireLastSeen(t, []*RaftCoordinator{late.coord}, "n1", seenAt)

	require.NoError(t, lead.coord.Raft().LeadershipTransfer().Error())
	next := h.waitLeader()
	require.NotEqual(t, lead, next)
	mdRequireLastSeen(t, []*RaftCoordinator{next.coord}, "n0", seenAt)
}

// TestFSMRestoreRequiresTableKey verifies that fsm.Restore rejects snapshot
// JSON lacking a "table" key (such as empty `{}` or legacy raw-table payloads)
// without installing an empty table, and that valid envelope snapshots restore
// the table and prune stale/removed entries from lastSeenMS.
func TestFSMRestoreRequiresTableKey(t *testing.T) {
	tbl := cluster.NewTable()
	tbl, err := tbl.Apply(cluster.Command{
		Type:         cluster.CmdInit,
		RF:           1,
		NumRunShards: 2,
		TargetVoters: 3,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "b2"},
		},
	})
	require.NoError(t, err)
	tbl, err = tbl.Apply(cluster.Command{
		Type:   cluster.CmdRemoveNode,
		NodeID: "n2",
		Force:  true,
	})
	require.NoError(t, err)

	rawTable, err := tbl.MarshalBinary()
	require.NoError(t, err)

	_, trans := NewInmemTransport("raft-envelope-restore")
	c, err := New(Config{
		ID:            "n1",
		Addr:          "10.0.0.1:7000",
		RaftAddr:      "raft-envelope-restore",
		NoBootstrap:   true,
		InMemory:      true,
		RaftTransport: trans,
		TuneRaft:      fastInternalRaft,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	// Restoring a valid envelope snapshot must install the table, keep active
	// nodes in lastSeenMS, and prune removed/unknown entries.
	envBytes, err := json.Marshal(snapshotData{
		Table: rawTable,
		LastSeenMS: map[string]int64{
			"n1":      5000,
			"n2":      4000, // removed in table
			"unknown": 3000, // absent from table
		},
	})
	require.NoError(t, err)
	require.NoError(t, (*fsm)(c).Restore(io.NopCloser(bytes.NewReader(envBytes))))
	got := c.Table()
	require.Equal(t, tbl.Version, got.Version)
	require.Equal(t, 3, got.TargetVoters)
	require.Len(t, got.Shards, 2)
	require.Contains(t, got.Nodes, "n1")
	require.True(t, got.Nodes["n2"].Removed)
	require.Equal(t, map[string]int64{"n1": 5000}, c.lastSeenSnapshot())

	// Snapshots lacking a valid "table" key must be rejected and leave existing state untouched.
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{name: "empty object", body: []byte(`{}`)},
		{name: "raw table without envelope", body: rawTable},
		{name: "null table", body: []byte(`{"table":null}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (*fsm)(c).Restore(io.NopCloser(bytes.NewReader(tc.body)))
			require.Error(t, err)
			require.Equal(t, tbl.Version, c.Table().Version, "failed restore must not overwrite table")
			require.Equal(t, map[string]int64{"n1": 5000}, c.lastSeenSnapshot(), "failed restore must not overwrite lastSeenMS")
		})
	}
}

// TestFSMApplyCmdRemoveNodePrunesLastSeen verifies that applying CmdRemoveNode
// removes the node's entry from lastSeenMS while preserving other nodes.
func TestFSMApplyCmdRemoveNodePrunesLastSeen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	_, trans := NewInmemTransport("raft-remove-seen")
	c, err := New(Config{
		ID:                      "n1",
		Addr:                    "10.0.0.1:7000",
		RaftAddr:                "raft-remove-seen",
		Peers:                   []Peer{{ID: "n1", RaftAddr: "raft-remove-seen", Addr: "10.0.0.1:7000", Voter: true}},
		DisableAutoVoterReplace: true,
		InMemory:                true,
		RaftTransport:           trans,
		TuneRaft:                fastInternalRaft,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.Eventually(t, c.IsLeader, 5*time.Second, 10*time.Millisecond)

	_, err = c.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "b1", Voter: true},
		},
	})
	require.NoError(t, err)
	_, err = c.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "n2", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "b2"},
	})
	require.NoError(t, err)
	_, err = c.Propose(ctx, cluster.Command{
		Type:        cluster.CmdMarkNodesSeen,
		SeenNodes:   []string{"n1", "n2"},
		LeaderNowMS: 9000,
	})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"n1": 9000, "n2": 9000}, c.lastSeenSnapshot())

	_, err = c.Propose(ctx, cluster.Command{
		Type:   cluster.CmdRemoveNode,
		NodeID: "n2",
	})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"n1": 9000}, c.lastSeenSnapshot())
}

// TestAutoVoterReplaceSkippedBeforeCmdInit checks that dead-voter replacement
// does not start before CmdInit commits a TargetVoters above zero.  without
// this, a process that only joined can replace a voter and then commit CmdInit
// with the wrong target.
func TestAutoVoterReplaceSkippedBeforeCmdInit(t *testing.T) {
	h := newDiscHarness(t)
	voters := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", mdTimers),
		h.startNode("n1", "10.0.0.2", "raft-n1", mdTimers),
		h.startNode("n2", "10.0.0.3", "raft-n2", mdTimers),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(voters...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 20*time.Second, 15*time.Millisecond)

	n3 := h.startNode("n3", "10.0.0.4", "raft-n3", func(cfg *Config) {
		cfg.BootstrapExpect = 0
		mdTimers(cfg)
	})
	require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)

	lead := h.waitLeader()
	require.Zero(t, lead.coord.targetVoters(), "TargetVoters must be 0 before CmdInit")
	var victim *discNode
	for _, n := range voters {
		if n != lead {
			victim = n
			break
		}
	}
	require.NotNil(t, victim)
	victimRID := victim.coord.RaftID()
	h.kill(victim)

	settle := max(2*mdDeadAfter, maxLastSeenRefresh) + 2*mdReplaceAfter
	for moved := time.Duration(0); moved < settle; moved += mdStep {
		h.clk.Advance(mdStep)
		time.Sleep(mdRealPause)
	}

	lead = h.waitLeader()
	require.True(t, rjInConfig(lead, victimRID), "dead voter must not be replaced before CmdInit commits TargetVoters")
	dbg := lead.coord.AutoVoterReplaceDebug()
	require.Zero(t, dbg.AutoReplacementsOK)
	require.Empty(t, dbg.TrackedDeadVoters)
}
