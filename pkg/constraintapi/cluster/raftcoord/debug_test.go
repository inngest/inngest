package raftcoord

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/stretchr/testify/require"
)

// readLoop calls read on its own goroutine until the test ends.  the race
// detector then sees the reads next to the writes of the running nodes.
func readLoop(t *testing.T, read func()) {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			read()
			time.Sleep(time.Millisecond)
		}
	}()
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
	})
}

// TestRaftStats reads the Raft state of every node of a cluster of three.
func TestRaftStats(t *testing.T) {
	tc := newTestCluster(t, 3, 10*time.Millisecond, time.Second)
	for _, node := range tc.nodes {
		readLoop(t, func() { node.coord.RaftStats() })
	}
	lead := tc.leader()

	for _, node := range tc.nodes {
		st := node.coord.RaftStats()
		require.Equal(t, node.id, st.ID)
		require.Equal(t, lead.id, st.Leader, node.id)
		require.Equal(t, 3, st.TargetVoters, node.id)
		require.Empty(t, st.MembersError, node.id)
		require.ElementsMatch(t, []Member{
			{
				ID:    "n0",
				Voter: true,
			},
			{
				ID:    "n1",
				Voter: true,
			},
			{
				ID:    "n2",
				Voter: true,
			},
		}, st.Members, node.id)
		want := raft.Follower.String()
		if node == lead {
			want = raft.Leader.String()
		}
		require.Equal(t, want, st.State, node.id)
		require.Equal(t, want, st.Stats["state"], node.id)
		require.Equal(t, 3, node.coord.TargetVoters(), node.id)
	}
}

// TestReports kills a voter with seats while a spare reports.  the
// controller of the leader does not plan, so the dead node stays in the
// table.  Reports shows the dead node, the live ones and the replace that
// the controller proposes once it plans.
func TestReports(t *testing.T) {
	tc, s := formFresh(t, func(cfg *Config) {
		cfg.ReplaceAfter = freshTimeout
	})
	spare := tc.startFresh(s, "n3", "raft-n3", nil)
	tc.up(spare)
	tc.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
		"n3": false,
	})
	for _, node := range tc.nodes {
		readLoop(t, func() { node.coord.Reports() })
	}

	lead := tc.leader()
	lead.coord.mu.Lock()
	lead.coord.graceUntil = time.Now().Add(time.Hour)
	lead.coord.mu.Unlock()
	dead := tc.other(lead, spare)
	tc.kill(dead)
	tc.leaveInSync(lead, dead.id, lead.id)

	want := []cluster.ReplaceNode{{
		Old:   dead.id,
		New:   spare.id,
		Voter: true,
	}}
	var got Reports
	eventually(t, func() bool {
		got = lead.coord.Reports()
		return len(got.Replace) == 1
	})
	require.Equal(t, want, got.Replace)
	require.Equal(t, lead.id, got.ID)
	require.Equal(t, lead.id, got.Leader)
	require.Equal(t, lead.id, got.LeaderAddr)
	require.True(t, got.IsLeader)
	require.Positive(t, got.Grace)
	require.Equal(t, freshTimeout, got.ReplaceAfter)
	require.Len(t, got.Nodes, 4)
	for _, nr := range got.Nodes {
		require.Equal(t, "boot-"+nr.Node, nr.BootID, nr.Node)
		require.True(t, nr.Reported, nr.Node)
		require.True(t, nr.InRaft, nr.Node)
		require.Equal(t, nr.Node != spare.id, nr.Voter, nr.Node)
		if nr.Node == dead.id {
			require.False(t, nr.Live, nr.Node)
			require.Greater(t, nr.DeadFor, freshTimeout, nr.Node)
			require.Equal(t, 3, nr.Seats, nr.Node)
			continue
		}
		require.True(t, nr.Live, nr.Node)
		require.Less(t, nr.Age, freshTimeout, nr.Node)
	}
	table, _ := lead.coord.Table()
	require.Empty(t, table.Removed, "Reports changed the table")

	follower := tc.other(lead, dead)
	fr := follower.coord.Reports()
	require.False(t, fr.IsLeader)
	require.Equal(t, lead.id, fr.Leader)
	require.Equal(t, lead.id, fr.LeaderAddr)
	require.Empty(t, fr.Replace)
	for _, nr := range fr.Nodes {
		require.False(t, nr.Reported, nr.Node)
	}
}

// TestDiscoverRound asks the seeds from a node with no cluster.  the round
// sees the three members of a cluster and the node itself, and the node
// does not join.
func TestDiscoverRound(t *testing.T) {
	tc, s := formFresh(t, nil)
	lead := tc.leader()
	// with no BootstrapExpect the node joins through the seed name, which
	// no node listens at, so only the round can reach the cluster.
	lone := tc.startFresh(s, "n3", "raft-n3", func(cfg *Config) {
		cfg.BootstrapExpect = 0
	})
	readLoop(t, func() { lone.coord.DiscoverRound(context.Background()) })

	d := lone.coord.DiscoverRound(context.Background())
	require.Equal(t, []string{"seeds"}, d.Seeds)
	require.Len(t, d.Replies, 4)
	for i, r := range d.Replies {
		id := []string{"n0", "n1", "n2", "n3"}[i]
		require.Equal(t, id, r.Addr)
		require.Equal(t, id, r.Reply.ID)
		require.Equal(t, "raft-"+id, r.Reply.RaftAddr)
		require.Equal(t, id != "n3", r.Reply.InCluster, id)
	}

	time.Sleep(20 * freshInterval)
	require.NotContains(t, members(t, lead), "n3")
	require.Empty(t, members(t, lone))
}
