package raftcoord

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

// genStaticPeers makes a discovery harness node use the static Peers n0, n1
// and n2 in place of Join and BootstrapExpect.
func genStaticPeers(cfg *Config) {
	cfg.Join = nil
	cfg.BootstrapExpect = 0
	cfg.DNSResolver = nil
	cfg.Peers = []Peer{
		{
			ID:       "n0",
			RaftAddr: "raft-n0",
			Addr:     "10.0.0.1:7000",
			Voter:    true,
		},
		{
			ID:       "n1",
			RaftAddr: "raft-n1",
			Addr:     "10.0.0.2:7000",
			Voter:    true,
		},
		{
			ID:       "n2",
			RaftAddr: "raft-n2",
			Addr:     "10.0.0.3:7000",
			Voter:    true,
		},
	}
}

func genEdits(edits ...func(*Config)) func(*Config) {
	return func(cfg *Config) {
		for _, e := range edits {
			e(cfg)
		}
	}
}

// genLostEntryElection runs the amnesia case on three voters.  an entry
// commits on the leader and the follower dead while the follower lag is cut
// from the leader.  dead stops, and a process with the node ID of dead and an
// empty Raft store starts on its Raft address with restart.  then the leader
// is cut from every node.  lag does not have the entry, so lag must never win
// an election.  lag can only win with the vote of the new process.
func genLostEntryElection(t *testing.T, start, restart func(dir string) func(*Config)) {
	h := newDiscHarness(t)
	nodes := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", start(t.TempDir())),
		h.startNode("n1", "10.0.0.2", "raft-n1", start(t.TempDir())),
		h.startNode("n2", "10.0.0.3", "raft-n2", start(t.TempDir())),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(nodes...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 30*time.Second, 15*time.Millisecond)
	for _, n := range nodes {
		require.Equal(t, n.id, nodeIDOf(raft.ServerID(n.coord.RaftID())))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var err error
	require.Eventually(t, func() bool {
		_, err = h.waitLeader().coord.Propose(ctx, cluster.Command{
			Type: cluster.CmdInit,
			Nodes: []cluster.NodeRow{
				{ID: "n0", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "b0", Voter: true},
				{ID: "n1", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "b1", Voter: true},
				{ID: "n2", Addr: "10.0.0.3:7000", AZ: "az-c", BootID: "b2", Voter: true},
			},
			RF:           2,
			NumRunShards: 2,
		})
		return err == nil || errors.Is(err, cluster.ErrAlreadyExists)
	}, 20*time.Second, 50*time.Millisecond, "CmdInit failed: %v", err)

	lead := h.waitLeader()
	var lag, dead *discNode
	for _, n := range nodes {
		switch {
		case n == lead:
		case lag == nil:
			lag = n
		default:
			dead = n
		}
	}
	mdCut(lead, lag)
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     "e-marker",
			Addr:   "10.0.0.99:7000",
			BootID: "e",
		},
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return dead.coord.Raft().LastIndex() >= lead.coord.Raft().LastIndex()
	}, 5*time.Second, 10*time.Millisecond, "dead must have the entry")
	h.kill(dead)
	for _, n := range nodes {
		if n != lead {
			mdCut(lead, n)
		}
	}
	p := h.startNode(dead.id, strings.TrimSuffix(dead.addr, ":7000"), dead.raddr, restart(t.TempDir()))
	mdCut(p, lead)

	deadline := time.Now().Add(vrElectionBound())
	for time.Now().Before(deadline) {
		require.NotEqual(t, raft.Leader, lag.coord.Raft().State(),
			"a follower without the committed entry won with the vote of a process with an empty Raft store.  joined=%v lastIndex=%d",
			p.coord.gate.joined.Load(), p.coord.Raft().LastIndex())
		time.Sleep(5 * time.Millisecond)
	}
}

// TestGenerationStaticPeersEmptyDiskRestart restarts a voter of a static
// Peers cluster with an empty Raft store on disk.  the process must not vote
// as the voter that acknowledged the lost log.
func TestGenerationStaticPeersEmptyDiskRestart(t *testing.T) {
	disk := func(dir string) func(*Config) {
		return genEdits(mdDisk(dir), vrNoReplace, genStaticPeers)
	}
	genLostEntryElection(t, disk, disk)
}

// TestGenerationInMemorySameIDRestart restarts a voter of a discovery cluster
// with an in-memory Raft store, the same node ID and the same Raft address.
// the process must not vote as the voter that acknowledged the lost log.
func TestGenerationInMemorySameIDRestart(t *testing.T) {
	mem := func(string) func(*Config) {
		return vrNoReplace
	}
	genLostEntryElection(t, mem, mem)
}

// TestGenerationStaticPeersFormOneCluster starts three static Peers with
// empty stores.  they must bootstrap one cluster that has each of them as a
// voter under its Raft server ID, and a fourth node must join it.
func TestGenerationStaticPeersFormOneCluster(t *testing.T) {
	h := newDiscHarness(t)
	nodes := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", genStaticPeers),
		h.startNode("n1", "10.0.0.2", "raft-n1", genStaticPeers),
		h.startNode("n2", "10.0.0.3", "raft-n2", genStaticPeers),
	}
	want := map[string]bool{}
	for _, n := range nodes {
		want[n.id] = true
	}
	h.waitMembers(want)
	late := h.startNode("n3", "10.0.0.4", "raft-n3", genEdits(genStaticPeers, func(cfg *Config) {
		cfg.Peers = append(cfg.Peers, Peer{
			ID:       "n3",
			RaftAddr: "raft-n3",
			Addr:     "10.0.0.4:7000",
		})
	}))
	want[late.id] = false
	h.waitMembers(want)
	lead := h.waitLeader()
	cfg, err := lead.coord.Configuration()
	require.NoError(t, err)
	for _, n := range append(nodes, late) {
		require.True(t, slices.ContainsFunc(cfg.Servers, func(srv raft.Server) bool {
			return string(srv.ID) == n.coord.RaftID()
		}), "the configuration must name %s by its Raft server ID", n.id)
	}
}

// TestGenerationRefusesStoreWithoutGeneration opens a Raft store that has
// state but no generation.  New must refuse it, because the Raft server ID
// of the store is not known.
func TestGenerationRefusesStoreWithoutGeneration(t *testing.T) {
	dir := t.TempDir()
	store, err := raftboltdb.NewBoltStore(filepath.Join(dir, "raft.db"))
	require.NoError(t, err)
	require.NoError(t, store.SetUint64([]byte("CurrentTerm"), 3))
	require.NoError(t, store.Close())

	_, trans := raft.NewInmemTransport("raft-n0")
	_, err = New(Config{
		ID:            "n0",
		RaftAddr:      "raft-n0",
		DataDir:       dir,
		RaftTransport: trans,
		TuneRaft:      fastInternalRaft,
	})
	require.ErrorContains(t, err, "no store generation")
}

// TestGenerationRefusesAtInNodeID checks that New refuses a node ID or a peer
// ID with '@', because a Raft server ID is the node ID, '@' and the store
// generation.
func TestGenerationRefusesAtInNodeID(t *testing.T) {
	_, trans := raft.NewInmemTransport("raft-n0")
	_, err := New(Config{
		ID:            "n0@g1",
		RaftAddr:      "raft-n0",
		InMemory:      true,
		RaftTransport: trans,
	})
	require.ErrorContains(t, err, "must not contain '@'")
	_, err = New(Config{
		ID:       "n0",
		RaftAddr: "raft-n0",
		Peers: []Peer{
			{
				ID:       "n1@x",
				RaftAddr: "raft-n1",
				Addr:     "10.0.0.2:7000",
				Voter:    true,
			},
		},
		InMemory:      true,
		RaftTransport: trans,
	})
	require.ErrorContains(t, err, "must not contain '@'")
}
