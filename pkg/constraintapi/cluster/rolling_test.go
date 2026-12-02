package cluster_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
	"github.com/stretchr/testify/require"
)

// the tests in this file run two releases in one process.  the new release
// speaks cluster.FutureVersion and knows cluster.FutureSetAddr.  the old
// release speaks only cluster.ProtocolVersion.

const rollingWait = 30 * time.Second

var (
	oldRelease = cluster.ProtocolRange{
		Min: cluster.ProtocolVersion,
		Max: cluster.ProtocolVersion,
	}
	newRelease = cluster.ProtocolRange{
		Min: cluster.ProtocolVersion,
		Max: cluster.FutureVersion,
	}
)

// rollingPeer is one node of the cluster.  voter nodes elect the Raft
// leader.  the other nodes get the Raft log with no vote.
type rollingPeer struct {
	id        string
	protocols cluster.ProtocolRange
	voter     bool
}

// startRolling starts a coordinator for every peer with in-memory Raft.
// pin is MaxActiveProtocol on every node.
func startRolling(t *testing.T, peers []rollingPeer, pin int) map[string]*raftcoord.Coordinator {
	t.Helper()
	network := cluster.NewMemNetwork()
	var members []raftcoord.Peer
	trans := map[string]*raft.InmemTransport{}
	for _, p := range peers {
		_, trans[p.id] = raft.NewInmemTransport(raft.ServerAddress("raft-" + p.id))
		members = append(members, raftcoord.Peer{
			ID:       p.id,
			RaftAddr: "raft-" + p.id,
			Addr:     p.id,
			Voter:    p.voter,
		})
	}
	for a, ta := range trans {
		for b, tb := range trans {
			if a != b {
				ta.Connect(tb.LocalAddr(), tb)
			}
		}
	}
	coords := map[string]*raftcoord.Coordinator{}
	for _, p := range peers {
		mux := cluster.NewMux()
		tr := network.Transport(p.id)
		_, err := tr.Listen(p.id, mux.Accept)
		require.NoError(t, err)
		c, err := raftcoord.New(raftcoord.Config{
			ID:                p.id,
			Addr:              p.id,
			Peers:             members,
			Transport:         tr,
			Mux:               mux,
			HeartbeatInterval: 20 * time.Millisecond,
			HeartbeatTimeout:  300 * time.Millisecond,
			Protocols:         p.protocols,
			MaxActiveProtocol: pin,
			RaftTransport:     trans[p.id],
			InMemory:          true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		coords[p.id] = c
	}
	return coords
}

// propose retries while no Raft leader is known.
func propose(t *testing.T, c *raftcoord.Coordinator, cmd cluster.Command) error {
	t.Helper()
	var err error
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		err = c.Propose(ctx, cmd)
		return !errors.Is(err, cluster.ErrUnavailable)
	}, rollingWait, 10*time.Millisecond)
	return err
}

func register(t *testing.T, c *raftcoord.Coordinator, id string, r cluster.ProtocolRange) error {
	t.Helper()
	return propose(t, c, cluster.RegisterNode{
		ID:        id,
		Addr:      id,
		BootID:    id + "-boot",
		Protocols: r,
	})
}

// waitAll waits until the table of every coordinator passes cond.
func waitAll(t *testing.T, step string, coords []*raftcoord.Coordinator, cond func(*cluster.Table) bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, c := range coords {
			if tbl, _ := c.Table(); !cond(tbl) {
				return false
			}
		}
		return true
	}, rollingWait, 10*time.Millisecond, step)
}

// TestRollingDeploy runs a cluster with nodes of both releases.  the Raft
// leader activates the next version only after the last node of the old
// release left the table.  the command of the next version then applies on
// every node of the new release.  a node of the old release that is still in
// Raft stops, and a node of the old release cannot register any more.
func TestRollingDeploy(t *testing.T) {
	coords := startRolling(t, []rollingPeer{
		{
			id:        "n0",
			protocols: newRelease,
			voter:     true,
		},
		{
			id:        "n1",
			protocols: newRelease,
			voter:     true,
		},
		{
			id:        "n2",
			protocols: newRelease,
			voter:     true,
		},
		{
			id:        "old",
			protocols: oldRelease,
		},
		{
			id:        "listener",
			protocols: oldRelease,
		},
	}, 0)
	newNodes := []*raftcoord.Coordinator{coords["n0"], coords["n1"], coords["n2"]}
	for _, id := range []string{"n0", "n1", "n2"} {
		require.NoError(t, register(t, coords[id], id, newRelease))
	}
	require.NoError(t, register(t, coords["old"], "old", oldRelease))
	waitAll(t, "register", newNodes, func(tbl *cluster.Table) bool {
		return len(tbl.Nodes) == 4
	})

	// the old node is in the table, so the version stays.
	time.Sleep(time.Second)
	waitAll(t, "no raise", newNodes, func(tbl *cluster.Table) bool {
		return tbl.ActiveProtocol() == cluster.ProtocolVersion
	})
	// Pick a non-leader voter to test FutureSetAddr so moving its table address
	// does not break follower -> leader proposal forwarding.
	target := "n1"
	if leader := coords["n0"].Leader(); leader == target {
		target = "n0"
	}
	setAddr := cluster.FutureSetAddr{
		Node: target,
		Addr: target + "-moved",
	}
	err := propose(t, coords[target], setAddr)
	require.ErrorIs(t, err, cluster.ErrRejected)
	require.ErrorContains(t, err, "protocol version")

	// the old node leaves the table.
	ctx, cancel := context.WithTimeout(context.Background(), rollingWait)
	defer cancel()
	require.NoError(t, coords["n2"].ReplaceNode(ctx, "old", "n0"))
	waitAll(t, "raise", newNodes, func(tbl *cluster.Table) bool {
		return tbl.ActiveProtocol() == cluster.FutureVersion
	})
	require.NoError(t, propose(t, coords["n2"], setAddr))
	waitAll(t, "next command", newNodes, func(tbl *cluster.Table) bool {
		return tbl.Nodes[target].Addr == target+"-moved"
	})

	// the node of the old release that gets the Raft log stops at the
	// raise and never applies the command of the next version.
	listener := coords["listener"]
	select {
	case <-listener.Failed():
	case <-time.After(rollingWait):
		t.Fatal("the node of the old release did not stop")
	}
	require.ErrorContains(t, listener.Err(), "protocol version")
	tbl, _ := listener.Table()
	require.Equal(t, target, tbl.Nodes[target].Addr)

	// Restore target's routable address before testing follower -> leader
	// forwarding in case leadership shifts onto target.
	require.NoError(t, propose(t, coords[target], cluster.FutureSetAddr{
		Node: target,
		Addr: target,
	}))
	waitAll(t, "restore addr", newNodes, func(tbl *cluster.Table) bool {
		return tbl.Nodes[target].Addr == target
	})

	// a node of the old release cannot register after the raise.  the
	// refusal passes through the Raft leader to a node that is not it.
	var follower *raftcoord.Coordinator
	for _, c := range newNodes {
		if c.Leader() != "" && c.Leader() != idOf(coords, c) {
			follower = c
			break
		}
	}
	require.NotNil(t, follower)
	err = register(t, follower, "late", oldRelease)
	require.ErrorIs(t, err, cluster.ErrUnsupportedProtocol)
	for _, c := range newNodes {
		require.NoError(t, c.Err())
	}
}

// TestPinStopsRaise runs a cluster where every node speaks the next version
// and MaxActiveProtocol is the current one.  the version stays, so a node of
// the old release can still join.
func TestPinStopsRaise(t *testing.T) {
	coords := startRolling(t, []rollingPeer{
		{
			id:        "n0",
			protocols: newRelease,
			voter:     true,
		},
		{
			id:        "n1",
			protocols: newRelease,
			voter:     true,
		},
	}, cluster.ProtocolVersion)
	all := []*raftcoord.Coordinator{coords["n0"], coords["n1"]}
	require.NoError(t, register(t, coords["n0"], "n0", newRelease))
	require.NoError(t, register(t, coords["n1"], "n1", newRelease))
	time.Sleep(time.Second)
	waitAll(t, "pinned", all, func(tbl *cluster.Table) bool {
		return len(tbl.Nodes) == 2 && tbl.ActiveProtocol() == cluster.ProtocolVersion
	})
	require.NoError(t, register(t, coords["n0"], "old", oldRelease))
}

func idOf(coords map[string]*raftcoord.Coordinator, c *raftcoord.Coordinator) string {
	for id, x := range coords {
		if x == c {
			return id
		}
	}
	return ""
}
