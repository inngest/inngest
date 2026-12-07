package raftcoord

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/stretchr/testify/require"
)

const (
	mdDeadAfter     = 1 * time.Second
	mdReplaceAfter  = 4 * time.Second
	mdCheckInterval = 20 * time.Millisecond
	mdStep          = mdDeadAfter / 4
	mdRealPause     = 30 * time.Millisecond
)

type mdSpec = struct {
	id    string
	az    string
	voter bool
}

// mdHook lets a test set OnBeforeAddVoter after the cluster starts.
type mdHook struct {
	fn atomic.Pointer[func(id string, prevIndex uint64)]
}

func (h *mdHook) call(id string, prevIndex uint64) {
	if fn := h.fn.Load(); fn != nil {
		(*fn)(id, prevIndex)
	}
}

func (h *mdHook) set(fn func(id string, prevIndex uint64)) {
	h.fn.Store(&fn)
}

func mdThreeVoters(nonvoters ...string) []mdSpec {
	specs := []mdSpec{
		{id: "v-a", az: "az-a", voter: true},
		{id: "v-b", az: "az-b", voter: true},
		{id: "v-c", az: "az-c", voter: true},
	}
	for _, id := range nonvoters {
		specs = append(specs, mdSpec{id: id, az: "az-" + id[len(id)-1:], voter: false})
	}
	return specs
}

func mdTimers(cfg *Config) {
	cfg.VoterReplaceAfter = mdReplaceAfter
	cfg.VoterDeadAfter = mdDeadAfter
	cfg.VoterReplaceCheckInterval = mdCheckInterval
}

// mdAdvance moves the mono clock in steps of mdStep and reports every live
// node except skip after each step.  the real pause lets Raft heartbeats and
// the replace loop run between steps.
func mdAdvance(ctx context.Context, ac *autoReplaceCluster, clk *testMonoClock, d time.Duration, done func() bool, skip ...string) bool {
	for moved := time.Duration(0); moved < d; moved += mdStep {
		clk.Advance(mdStep)
		ac.reportAllAlive(ctx, skip...)
		time.Sleep(mdRealPause)
		if done != nil && done() {
			return true
		}
	}
	return done != nil && done()
}

func mdSuffrage(ac *autoReplaceCluster, id string) (raft.ServerSuffrage, bool) {
	members, _ := ac.allMembersOnLeader()
	s, ok := members[id]
	return s, ok
}

// mdLiveCoords returns the coordinators of the live nodes of ac.
func mdLiveCoords(ac *autoReplaceCluster) []*RaftCoordinator {
	var coords []*RaftCoordinator
	for _, n := range ac.nodes {
		if !n.killed.Load() {
			coords = append(coords, n.coord)
		}
	}
	return coords
}

// mdRequireLastSeen waits until the routing table of each coordinator in
// coords shows want as LastSeenMS of id.  want is the leader clock value in
// the command, and every replica must store that value.
func mdRequireLastSeen(t *testing.T, coords []*RaftCoordinator, id string, want int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, c := range coords {
			row, ok := c.Table().Nodes[id]
			if !ok || row.LastSeenMS != want {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "LastSeenMS of %s must be %d on every node", id, want)
}

func mdTransfer(t *testing.T, from, to *autoReplaceNode) {
	t.Helper()
	require.NoError(t, from.coord.Raft().LeadershipTransferToServer(raft.ServerID(to.id), raft.ServerAddress(to.raddr)).Error())
	require.Eventually(t, to.coord.IsLeader, 5*time.Second, 10*time.Millisecond)
}

// TestMembershipOnBeforeAddVoterRunsBeforeRaftCall checks that the test hook
// runs after the term checks and before the AddVoter call to Raft.  a hook
// that moves leadership away makes the call fail, and no voter is added.
func TestMembershipOnBeforeAddVoterRunsBeforeRaftCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hook := &mdHook{}
	ac := newAutoReplaceCluster(t, nil, mdThreeVoters("nv-a"), func(cfg *Config) {
		cfg.DisableAutoVoterReplace = true
		cfg.OnBeforeAddVoter = hook.call
	})
	lead := ac.waitLeader()
	var other *autoReplaceNode
	for _, n := range ac.nodes {
		if n.voter && n != lead {
			other = n
			break
		}
	}
	nv := ac.nodeByID("nv-a")

	var calls atomic.Int32
	hook.set(func(id string, prevIndex uint64) {
		if id != nv.id {
			return
		}
		calls.Add(1)
		require.Zero(t, prevIndex)
		require.NoError(t, lead.coord.Raft().LeadershipTransferToServer(raft.ServerID(other.id), raft.ServerAddress(other.raddr)).Error())
	})
	err := lead.coord.AddVoter(ctx, nv.id, nv.raddr)
	require.Error(t, err)
	require.Equal(t, int32(1), calls.Load(), "the hook must run once before the AddVoter call")
	require.Eventually(t, other.coord.IsLeader, 5*time.Second, 10*time.Millisecond)
	s, ok := mdSuffrage(ac, nv.id)
	require.True(t, ok)
	require.Equal(t, raft.Nonvoter, s, "a decision made in the old term must not add a voter")
}

// TestMembershipPromotionNeverExceedsVoterTarget adds another voter after
// the promotion decision and just before the AddVoter call of the candidate.
// the promotion must fail, and the cluster must never have more voters than
// the target.
func TestMembershipPromotionNeverExceedsVoterTarget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hook := &mdHook{}
	ac := newAutoReplaceCluster(t, nil, mdThreeVoters("nv-a", "nv-b"), func(cfg *Config) {
		cfg.DisableAutoVoterReplace = true
		cfg.OnBeforeAddVoter = hook.call
	})
	lead := ac.waitLeader()
	var gone *autoReplaceNode
	for _, n := range ac.nodes {
		if n.voter && n != lead {
			gone = n
			break
		}
	}
	ac.kill(gone)
	require.NoError(t, lead.coord.RemoveServer(ctx, gone.id))

	na, nb := ac.nodeByID("nv-a"), ac.nodeByID("nv-b")
	var fired atomic.Bool
	hook.set(func(id string, _ uint64) {
		if id != na.id || fired.Swap(true) {
			return
		}
		require.NoError(t, lead.coord.Raft().AddVoter(raft.ServerID(nb.id), raft.ServerAddress(nb.raddr), 0, 5*time.Second).Error())
	})
	term, ok := lead.coord.activeLeaderTerm()
	require.True(t, ok)
	err := lead.coord.promoteCaughtUpNonvoter(ctx, term, nonvoterCandidate{
		id:       na.id,
		raftAddr: na.raddr,
		appAddr:  na.addr,
	})
	require.True(t, fired.Load(), "the hook must run before the AddVoter call of the candidate")
	voters, _ := ac.votersOnLeader()
	require.Len(t, voters, lead.coord.targetVoters(), "the cluster must never have more voters than the target")
	require.False(t, voters[na.id])
	require.Error(t, err)
}

// TestMembershipReplaceVoterNeverExceedsVoterTarget adds another voter after
// ReplaceVoter removes the old voter and just before it promotes the new
// server.  the promotion must fail, and the cluster must never have more
// voters than the target.
func TestMembershipReplaceVoterNeverExceedsVoterTarget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hook := &mdHook{}
	ac := newAutoReplaceCluster(t, nil, mdThreeVoters("nv-a", "nv-b"), func(cfg *Config) {
		cfg.DisableAutoVoterReplace = true
		cfg.OnBeforeAddVoter = hook.call
	})
	lead := ac.waitLeader()
	var old *autoReplaceNode
	for _, n := range ac.nodes {
		if n.voter && n != lead {
			old = n
			break
		}
	}
	na, nb := ac.nodeByID("nv-a"), ac.nodeByID("nv-b")
	var fired atomic.Bool
	hook.set(func(id string, _ uint64) {
		if id != na.id || fired.Swap(true) {
			return
		}
		require.NoError(t, lead.coord.Raft().AddVoter(raft.ServerID(nb.id), raft.ServerAddress(nb.raddr), 0, 5*time.Second).Error())
	})
	err := lead.coord.ReplaceVoter(ctx, old.id, na.id, na.raddr, na.addr)
	require.True(t, fired.Load(), "the hook must run before the AddVoter call of the new server")
	voters, _ := ac.votersOnLeader()
	require.Len(t, voters, lead.coord.targetVoters(), "the cluster must never have more voters than the target")
	require.False(t, voters[na.id])
	require.Error(t, err)
}

// TestMembershipJoinRefusesAddressTakenBeforeCall gives the Raft address of
// a joining node to another server after the join decision and before the
// add.  two servers on one Raft address must never be in the configuration.
func TestMembershipJoinRefusesAddressTakenBeforeCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hook := &mdHook{}
	ac := newAutoReplaceCluster(t, nil, mdThreeVoters(), func(cfg *Config) {
		cfg.DisableAutoVoterReplace = true
		cfg.OnBeforeAddVoter = hook.call
	})
	lead := ac.waitLeader()
	const joinAddr = "raft-joiner"
	var taken atomic.Bool
	hook.set(func(id string, _ uint64) {
		if id != lead.id || taken.Swap(true) {
			return
		}
		require.NoError(t, lead.coord.Raft().AddNonvoter("squatter", joinAddr, 0, 5*time.Second).Error())
	})
	err := lead.coord.addJoiningMember(ctx, "joiner", joinAddr, "10.90.9.1:7000")
	require.True(t, taken.Load(), "the join must pin a configuration index before its add")
	require.Error(t, err)
	cfg, cerr := lead.coord.Configuration()
	require.NoError(t, cerr)
	n := 0
	for _, srv := range cfg.Servers {
		if string(srv.Address) == joinAddr {
			n++
		}
	}
	require.Equal(t, 1, n, "one Raft address must map to one server")
}

// TestMembershipVoterInRaftContactNotReplaced stops the heartbeat reports of
// a voter that still answers Raft traffic.  the leader must not replace it.
// when the voter dies, the leader must replace it.
func TestMembershipVoterInRaftContactNotReplaced(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	clk := newTestMonoClock()
	ac := newAutoReplaceCluster(t, clk, mdThreeVoters("nv-a"), mdTimers)
	ac.reportAllAlive(ctx)
	lead := ac.waitLeader()
	var victim *autoReplaceNode
	for _, n := range ac.nodes {
		if n.voter && n != lead {
			victim = n
			break
		}
	}
	ac.passLeaderFloor(ctx)
	silentFor := 2 * mdReplaceAfter
	mdAdvance(ctx, ac, clk, silentFor, nil, victim.id)
	s, ok := mdSuffrage(ac, victim.id)
	require.True(t, ok)
	require.Equal(t, raft.Voter, s, "a voter in Raft contact must stay a voter when its reports stop")
	require.Zero(t, ac.waitLeader().coord.AutoVoterReplaceDebug().AutoReplacementsOK)

	ac.kill(victim)
	replaced := mdAdvance(ctx, ac, clk, 4*silentFor, func() bool {
		_, present := mdSuffrage(ac, victim.id)
		return !present
	}, victim.id)
	require.True(t, replaced, "a dead voter must be replaced")
}

// TestMembershipDeadTimeSurvivesLeaderChange kills a voter while a leader
// that does not replace voters runs, then moves leadership to a leader that
// does.  the new leader must wait max(2*VoterDeadAfter, 30s), and must then
// replace the voter before its own timer reaches VoterReplaceAfter.
func TestMembershipDeadTimeSurvivesLeaderChange(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	clk := newTestMonoClock()
	const replaceAfter = 40 * time.Second
	floor := max(2*mdDeadAfter, maxLastSeenRefresh)
	ac := newAutoReplaceCluster(t, clk, mdThreeVoters("nv-c"), func(cfg *Config) {
		mdTimers(cfg)
		cfg.VoterReplaceAfter = replaceAfter
		if cfg.ID == "v-a" {
			cfg.DisableAutoVoterReplace = true
		}
	})
	va, vb, vc := ac.nodeByID("v-a"), ac.nodeByID("v-b"), ac.nodeByID("v-c")
	ac.reportAllAlive(ctx)
	if lead := ac.waitLeader(); lead != vb {
		mdTransfer(t, lead, vb)
	}
	ac.reportAllAlive(ctx)
	mdRequireLastSeen(t, mdLiveCoords(ac), vc.id, clk.NowMS())

	mdTransfer(t, vb, va)
	ac.kill(vc)
	mdAdvance(ctx, ac, clk, replaceAfter, nil, vc.id)
	_, present := mdSuffrage(ac, vc.id)
	require.True(t, present, "the leader with replacement disabled must not replace")

	mdTransfer(t, va, vb)
	start := clk.MonoNow()
	gone := func() bool {
		_, present := mdSuffrage(ac, vc.id)
		return !present
	}
	require.False(t, mdAdvance(ctx, ac, clk, floor-2*mdStep, gone, vc.id),
		"a new leader must not replace a voter before max(2*VoterDeadAfter, 30s)")
	require.True(t, mdAdvance(ctx, ac, clk, replaceAfter/4, gone, vc.id),
		"the new leader must use LastSeenMS and replace before its own timer reaches VoterReplaceAfter")
	require.Less(t, clk.MonoNow()-start, replaceAfter)
}

// TestMembershipDeadNonvoterPruned kills a nonvoter that the routing table
// does not mark Removed.  the leader must remove it from the Raft
// configuration after VoterReplaceAfter and keep the live nonvoter.
func TestMembershipDeadNonvoterPruned(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	clk := newTestMonoClock()
	ac := newAutoReplaceCluster(t, clk, mdThreeVoters("nv-a", "nv-b"), mdTimers)
	ac.reportAllAlive(ctx)
	ac.passLeaderFloor(ctx)
	dead := ac.nodeByID("nv-b")
	ac.kill(dead)
	pruned := mdAdvance(ctx, ac, clk, 4*mdReplaceAfter, func() bool {
		_, present := mdSuffrage(ac, dead.id)
		return !present
	}, dead.id)
	require.True(t, pruned, "a dead nonvoter must leave the Raft configuration")
	row, ok := ac.waitLeader().coord.Table().Nodes[dead.id]
	require.True(t, ok)
	require.False(t, row.Removed)
	s, ok := mdSuffrage(ac, "nv-a")
	require.True(t, ok)
	require.Equal(t, raft.Nonvoter, s, "a live nonvoter must stay")
}

// TestMembershipPromotesUpToVoterTarget starts 5 voters and removes one.  the
// leader must promote a nonvoter until the voter count is 5 again.
func TestMembershipPromotesUpToVoterTarget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	specs := []mdSpec{
		{id: "v-1", az: "az-a", voter: true},
		{id: "v-2", az: "az-b", voter: true},
		{id: "v-3", az: "az-c", voter: true},
		{id: "v-4", az: "az-a", voter: true},
		{id: "v-5", az: "az-b", voter: true},
		{id: "nv-1", az: "az-c", voter: false},
	}
	ac := newAutoReplaceCluster(t, nil, specs, mdTimers)
	ac.reportAllAlive(ctx)
	lead := ac.waitLeader()
	require.Equal(t, 5, lead.coord.targetVoters())
	var gone *autoReplaceNode
	for _, n := range ac.nodes {
		if n.voter && n != lead {
			gone = n
			break
		}
	}
	ac.kill(gone)
	require.NoError(t, lead.coord.RemoveServer(ctx, gone.id))
	require.Eventually(t, func() bool {
		ac.reportAllAlive(ctx)
		voters, _ := ac.votersOnLeader()
		return len(voters) == 5 && voters["nv-1"]
	}, 15*time.Second, 20*time.Millisecond, "the leader must promote a nonvoter back to 5 voters")
}

// TestMembershipDiscoveryNamesMissingSeeds starts a node whose seeds include
// an address with no process and a name that does not resolve.  the node
// must not bootstrap, must name both in MissingSeeds and must log them.
func TestMembershipDiscoveryNamesMissingSeeds(t *testing.T) {
	var buf bytes.Buffer
	var bufMu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &bufMu, buf: &buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := newDiscHarness(t)
	h.addSeedHost("seeds.statestore.local", "10.0.0.9")
	n0 := h.startNode("n0", "10.0.0.1", "raft-n0", func(cfg *Config) {
		cfg.BootstrapExpect = 1
		cfg.Join = append(cfg.Join, "missing.statestore.local:7000")
	})
	want := []string{"10.0.0.9:7000", "missing.statestore.local:7000"}
	require.Eventually(t, func() bool {
		got := n0.coord.MissingSeeds()
		return len(got) == len(want) && got[0] == want[0] && got[1] == want[1]
	}, 5*time.Second, 10*time.Millisecond, "MissingSeeds must name every seed that did not answer")
	require.False(t, n0.coord.InCluster(), "discovery must not bootstrap while a seed is missing")
	require.Eventually(t, func() bool {
		bufMu.Lock()
		out := buf.String()
		bufMu.Unlock()
		return strings.Contains(out, "missing_seeds") && strings.Contains(out, want[0]) && strings.Contains(out, want[1])
	}, 5*time.Second, 10*time.Millisecond, "the discovery warning must name the missing seeds")
}

// mdDisk makes a discovery node keep its Raft store in dir, so the store has
// a generation.
func mdDisk(dir string) func(*Config) {
	return func(cfg *Config) {
		cfg.InMemory = false
		cfg.DataDir = dir
		cfg.TuneRaft = mdDiskRaft
	}
}

// mdDiskRaft uses timeouts long enough for an fsync of raft.db on a loaded
// host, so a leader does not step down while the test runs.
func mdDiskRaft(conf *raft.Config) {
	conf.HeartbeatTimeout = mdDiskElection
	conf.ElectionTimeout = mdDiskElection
	conf.LeaderLeaseTimeout = mdDiskElection / 2
	conf.CommitTimeout = 5 * time.Millisecond
}

const mdDiskElection = 500 * time.Millisecond

func mdCut(a, b *discNode) {
	a.trans.Disconnect(b.trans.LocalAddr())
	b.trans.Disconnect(a.trans.LocalAddr())
}

func mdLink(a, b *discNode) {
	a.trans.Connect(b.trans.LocalAddr(), b.trans)
	b.trans.Connect(a.trans.LocalAddr(), a.trans)
}

// mdDiskCluster starts 3 discovery nodes with Raft stores on disk and writes
// the first routing table.
func mdDiskCluster(t *testing.T, h *discHarness, extra ...func(*Config)) []*discNode {
	t.Helper()
	edit := func(dir string) func(*Config) {
		disk := mdDisk(dir)
		return func(cfg *Config) {
			disk(cfg)
			for _, e := range extra {
				e(cfg)
			}
		}
	}
	nodes := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", edit(t.TempDir())),
		h.startNode("n1", "10.0.0.2", "raft-n1", edit(t.TempDir())),
		h.startNode("n2", "10.0.0.3", "raft-n2", edit(t.TempDir())),
	}
	require.Eventually(t, func() bool {
		lead := h.waitLeader()
		n, err := lead.coord.VoterCount()
		return err == nil && n == 3
	}, 30*time.Second, 15*time.Millisecond)
	for _, n := range nodes {
		require.NotEqual(t, n.id, n.coord.RaftID(), "a new Raft store on disk must get a generation")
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
	return nodes
}

// TestMembershipAddrReuseKeepsCommittedEntry ports the address reuse repro to
// raftcoord.  an entry commits on the leader and one follower while a second
// follower lags.  the follower that has the entry dies, a process with an
// empty Raft store starts on its Raft address, and the leader is cut off.
// the lagging follower must not win an election, and the entry must stay.
// in the append_entries case the leader also sends the new process one
// AppendEntries with the cluster configuration before the leader is cut off.
func TestMembershipAddrReuseKeepsCommittedEntry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		newID        func(dead string) string
		appendConfig bool
	}{
		{name: "same_node_id", newID: func(dead string) string { return dead }},
		{name: "new_node_id", newID: func(dead string) string { return dead + "-new" }},
		{name: "same_node_id_append_entries", newID: func(dead string) string { return dead }, appendConfig: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDiscHarness(t)
			nodes := mdDiskCluster(t, h)
			lead := h.waitLeader()
			var lag, dead *discNode
			for _, n := range nodes {
				if n == lead {
					continue
				}
				if lag == nil {
					lag = n
				} else {
					dead = n
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			mdCut(lead, lag)
			_, err := lead.coord.Propose(ctx, cluster.Command{
				Type: cluster.CmdRegisterNode,
				Node: cluster.NodeRow{
					ID:     "e-marker",
					Addr:   "10.0.0.99:7000",
					BootID: "e",
				},
			})
			require.NoError(t, err, "the entry must commit on the leader and one follower")

			h.kill(dead)
			ip := strings.TrimSuffix(dead.addr, ":7000")
			var p *discNode
			if tc.appendConfig {
				p = h.startNode(tc.newID(dead.id), ip, dead.raddr, mdDisk(t.TempDir()))
				err := mdAppendConfig(p, lead)
				t.Logf("one-entry AppendEntries to the new process: %v", err)
			}
			mdCut(lead, lag)
			for _, n := range nodes {
				if n != lead {
					mdCut(lead, n)
				}
			}
			if p == nil {
				p = h.startNode(tc.newID(dead.id), ip, dead.raddr, mdDisk(t.TempDir()))
			}
			mdCut(p, lead)

			electionWindow := 10 * mdDiskElection
			won := false
			deadline := time.Now().Add(electionWindow)
			for time.Now().Before(deadline) {
				if lag.coord.Raft().State() == raft.Leader {
					won = true
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			require.False(t, won, "a follower without the committed entry must not win with the vote of an empty store")

			mdLink(lead, lag)
			mdLink(lead, p)
			require.Eventually(t, func() bool {
				for _, n := range []*discNode{lead, lag} {
					if _, ok := n.coord.Table().Nodes["e-marker"]; !ok {
						return false
					}
				}
				return true
			}, 15*time.Second, 20*time.Millisecond, "the committed entry must stay on every node with a log")
			_, ok := h.waitLeader().coord.Table().Nodes["e-marker"]
			require.True(t, ok)
		})
	}
}

// TestMembershipRestartWithDiskKeepsRaftIDAndVotes restarts a voter on its
// Raft store.  it must keep its Raft server ID, answer Raft RPCs at once, and
// give the vote that the next election needs.
func TestMembershipRestartWithDiskKeepsRaftIDAndVotes(t *testing.T) {
	h := newDiscHarness(t)
	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	nodes := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", mdDisk(dirs[0])),
		h.startNode("n1", "10.0.0.2", "raft-n1", mdDisk(dirs[1])),
		h.startNode("n2", "10.0.0.3", "raft-n2", mdDisk(dirs[2])),
	}
	h.waitLeader()
	lead := h.waitLeader()
	var restart *discNode
	idx := 0
	for i, n := range nodes {
		if n != lead {
			restart, idx = n, i
			break
		}
	}
	oldID := restart.coord.RaftID()
	h.kill(restart)
	again := h.startNode(restart.id, strings.TrimSuffix(restart.addr, ":7000"), restart.raddr, mdDisk(dirs[idx]))
	require.Equal(t, oldID, again.coord.RaftID(), "a restart on the same Raft store must keep the Raft server ID")
	require.True(t, again.coord.gate.joined.Load(), "a store with state must answer Raft RPCs at once")

	// the leader dies.  the restarted voter must vote, or no leader is elected.
	h.kill(lead)
	require.Eventually(t, func() bool {
		for _, n := range h.nodes {
			if !n.killed && n.coord.IsLeader() {
				return true
			}
		}
		return false
	}, 10*time.Second, 10*time.Millisecond, "the two live voters must elect a leader")
}

// TestMembershipStoreWithoutGenerationKeepsNodeID opens a Raft store that has
// state but no generation in discovery mode.  the Raft server ID must stay
// the node ID, so an upgrade needs no Raft reconfiguration.
func TestMembershipStoreWithoutGenerationKeepsNodeID(t *testing.T) {
	dir := t.TempDir()
	_, trans := raft.NewInmemTransport("raft-old")
	cfg := Config{
		ID:       "old",
		Addr:     "10.0.0.1:7000",
		RaftAddr: "raft-old",
		Peers: []Peer{{
			ID:       "old",
			RaftAddr: "raft-old",
			Addr:     "10.0.0.1:7000",
			Voter:    true,
		}},
		DataDir:       dir,
		Clock:         newTestMonoClock(),
		RaftTransport: trans,
		TuneRaft:      mdDiskRaft,
	}
	c1, err := New(cfg)
	require.NoError(t, err)
	require.Eventually(t, c1.IsLeader, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, "old", c1.RaftID())
	require.NoError(t, c1.Close())

	_, trans2 := raft.NewInmemTransport("raft-old")
	cfg.RaftTransport = trans2
	cfg.Peers = nil
	cfg.Join = []string{"seeds.invalid:7000"}
	cfg.BootstrapExpect = 3
	cfg.Resolve = func(context.Context, string) ([]string, error) {
		return nil, errors.New("no seeds in this test")
	}
	c2, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c2.Close() })
	require.Equal(t, "old", c2.RaftID(), "a store with state and no generation must keep the node ID")
	require.True(t, c2.InCluster())
	require.Eventually(t, c2.IsLeader, 5*time.Second, 10*time.Millisecond, "the old store must keep its configuration and lead")
}

func mdHeader(id, addr string) raft.RPCHeader {
	return raft.RPCHeader{
		ProtocolVersion: raft.ProtocolVersionMax,
		ID:              []byte(id),
		Addr:            []byte(addr),
	}
}

// mdProbe sends one Raft RPC of kind to target from a separate in-memory
// transport and returns the transport error.
func mdProbe(t *testing.T, target *discNode, kind string, term uint64, leaderID, leaderAddr string) error {
	t.Helper()
	_, probe := raft.NewInmemTransport(raft.ServerAddress("probe-" + kind))
	probe.Connect(target.trans.LocalAddr(), target.trans)
	hdr := mdHeader(leaderID, leaderAddr)
	to := target.trans.LocalAddr()
	id := raft.ServerID(target.coord.RaftID())
	switch kind {
	case "append_entries":
		var resp raft.AppendEntriesResponse
		return probe.AppendEntries(id, to, &raft.AppendEntriesRequest{RPCHeader: hdr, Term: term}, &resp)
	case "install_snapshot":
		var resp raft.InstallSnapshotResponse
		return probe.InstallSnapshot(id, to, &raft.InstallSnapshotRequest{
			RPCHeader:       hdr,
			SnapshotVersion: raft.SnapshotVersionMax,
			Term:            term,
			LastLogIndex:    1,
			LastLogTerm:     term,
			Configuration: raft.EncodeConfiguration(raft.Configuration{Servers: []raft.Server{{
				Suffrage: raft.Voter,
				ID:       raft.ServerID(leaderID),
				Address:  raft.ServerAddress(leaderAddr),
			}}}),
			ConfigurationIndex: 1,
			Size:               4,
		}, &resp, bytes.NewReader([]byte("data")))
	case "request_vote":
		var resp raft.RequestVoteResponse
		err := probe.RequestVote(id, to, &raft.RequestVoteRequest{RPCHeader: hdr, Term: term + 1, LastLogIndex: 1 << 40, LastLogTerm: term + 1}, &resp)
		if err == nil && resp.Granted {
			return nil
		}
		if err == nil {
			return errors.New("vote not granted")
		}
		return err
	case "request_pre_vote":
		var resp raft.RequestPreVoteResponse
		return probe.RequestPreVote(id, to, &raft.RequestPreVoteRequest{RPCHeader: hdr, Term: term + 1, LastLogIndex: 1 << 40, LastLogTerm: term + 1}, &resp)
	case "timeout_now":
		var resp raft.TimeoutNowResponse
		return probe.TimeoutNow(id, to, &raft.TimeoutNowRequest{RPCHeader: hdr}, &resp)
	}
	t.Fatalf("unknown rpc kind %q", kind)
	return nil
}

// mdAppendConfig sends target one AppendEntries in the name of lead.  the one
// entry is the latest configuration of lead at index 1.
func mdAppendConfig(target, lead *discNode) error {
	fut := lead.coord.Raft().GetConfiguration()
	if err := fut.Error(); err != nil {
		return err
	}
	_, probe := raft.NewInmemTransport(raft.ServerAddress("probe-append-config"))
	probe.Connect(target.trans.LocalAddr(), target.trans)
	term := lead.coord.Raft().CurrentTerm()
	var resp raft.AppendEntriesResponse
	err := probe.AppendEntries(raft.ServerID(target.coord.RaftID()), target.trans.LocalAddr(), &raft.AppendEntriesRequest{
		RPCHeader: mdHeader(lead.coord.RaftID(), lead.raddr),
		Term:      term,
		Entries: []*raft.Log{{
			Index: 1,
			Term:  1,
			Type:  raft.LogConfiguration,
			Data:  raft.EncodeConfiguration(fut.Configuration()),
		}},
		LeaderCommitIndex: 1,
	}, &resp)
	if err == nil && !resp.Success {
		return errors.New("append entries not accepted")
	}
	return err
}

var mdRPCKinds = []string{"append_entries", "install_snapshot", "request_vote", "request_pre_vote", "timeout_now"}

// TestMembershipUnjoinedProcessRefusesEveryRPC starts a process with an empty
// Raft store on the Raft address of a dead voter.  until it joins, it must
// refuse every Raft RPC, and its term must not move.
func TestMembershipUnjoinedProcessRefusesEveryRPC(t *testing.T) {
	h := newDiscHarness(t)
	nodes := mdDiskCluster(t, h)
	lead := h.waitLeader()
	var dead *discNode
	for _, n := range nodes {
		if n != lead {
			dead = n
			break
		}
	}
	h.kill(dead)
	// the leader is inside its grace window, so it refuses to evict the dead
	// voter, and the new process stays out of the cluster.
	p := h.startNode(dead.id, strings.TrimSuffix(dead.addr, ":7000"), dead.raddr, mdDisk(t.TempDir()))
	for _, kind := range mdRPCKinds {
		t.Run(kind, func(t *testing.T) {
			require.False(t, p.coord.gate.joined.Load())
			err := mdProbe(t, p, kind, lead.coord.Raft().CurrentTerm(), lead.coord.RaftID(), lead.raddr)
			require.Error(t, err)
			require.ErrorContains(t, err, "raftcoord: refused")
			require.Zero(t, p.coord.Raft().CurrentTerm(), "a refused RPC must not move the term")
			require.Zero(t, p.coord.Raft().LastIndex())
		})
	}
}

// TestMembershipJoinedNonvoterVotesRefused joins a fourth process as a
// nonvoter.  it must get the log through AppendEntries, refuse RequestVote,
// RequestPreVote and TimeoutNow, and a leadership transfer to it must fail.
func TestMembershipJoinedNonvoterVotesRefused(t *testing.T) {
	h := newDiscHarness(t)
	mdDiskCluster(t, h)
	lead := h.waitLeader()
	start := time.Now()
	late := h.startNode("n3", "10.0.0.4", "raft-n3", mdDisk(t.TempDir()))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tbl, err := late.coord.Watch(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl.Version, "a joined nonvoter must get the log")
	t.Logf("join and first table took %v", time.Since(start))
	require.True(t, late.coord.gate.joined.Load())
	require.True(t, late.coord.InCluster())

	term := lead.coord.Raft().CurrentTerm()
	require.NoError(t, mdProbe(t, late, "append_entries", term, lead.coord.RaftID(), lead.raddr), "a joined nonvoter must accept AppendEntries")
	for _, kind := range []string{"request_vote", "request_pre_vote", "timeout_now"} {
		err := mdProbe(t, late, kind, term, lead.coord.RaftID(), lead.raddr)
		require.ErrorContains(t, err, "not a voter", kind)
	}
	require.Equal(t, term, late.coord.Raft().CurrentTerm(), "a refused vote must not move the term")

	err = lead.coord.Raft().LeadershipTransferToServer(raft.ServerID(late.coord.RaftID()), raft.ServerAddress(late.raddr)).Error()
	require.Error(t, err, "a leadership transfer to a nonvoter must fail")
	require.Never(t, func() bool {
		return lead.coord.Raft().CurrentTerm() != term || !lead.coord.IsLeader()
	}, 500*time.Millisecond, 10*time.Millisecond, "the leader must keep its term after a refused transfer")
}

// mdBootIDs are the boot IDs of the routing table rows that mdDiskCluster and
// the tests on disk write.
var mdBootIDs = map[string]string{
	"n0": "b0",
	"n1": "b1",
	"n2": "b2",
	"n3": "b3",
}

// mdReportDisc sends a heartbeat report for each live node of h except skip
// to the leader.  a report names the node ID, not the Raft server ID.
func mdReportDisc(ctx context.Context, h *discHarness, skip ...string) {
	lead := h.waitLeader()
	for _, n := range h.nodes {
		if n.killed || slices.Contains(skip, n.id) {
			continue
		}
		_, _ = lead.coord.Report(ctx, cluster.NodeReport{
			NodeID:   n.id,
			BootID:   mdBootIDs[n.id],
			SentMono: h.clk.MonoNow(),
		})
	}
}

// mdAdvanceDisc is mdAdvance for a discovery harness.
func mdAdvanceDisc(ctx context.Context, h *discHarness, d time.Duration, done func() bool, skip ...string) bool {
	for moved := time.Duration(0); moved < d; moved += mdStep {
		h.clk.Advance(mdStep)
		mdReportDisc(ctx, h, skip...)
		time.Sleep(mdRealPause)
		if done != nil && done() {
			return true
		}
	}
	return done != nil && done()
}

func mdInConfig(n *discNode, raftID string) (raft.ServerSuffrage, bool) {
	f := n.coord.Raft().GetConfiguration()
	if f.Error() != nil {
		return 0, false
	}
	for _, s := range f.Configuration().Servers {
		if string(s.ID) == raftID {
			return s.Suffrage, true
		}
	}
	return 0, false
}

// TestMembershipDiskGenerationIDsReplaceLoop runs the voter replacement loop
// on Raft stores on disk, where each Raft server ID has a generation.  the
// loop must write LastSeenMS under the node ID, count the heartbeat reports
// of a voter that Raft cannot reach, and replace a drained voter.
func TestMembershipDiskGenerationIDsReplaceLoop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	h := newDiscHarness(t)
	nodes := mdDiskCluster(t, h, mdTimers)
	lead := h.waitLeader()
	var victim *discNode
	for _, n := range nodes {
		if n != lead {
			victim = n
			break
		}
	}
	n3 := h.startNode("n3", "10.0.0.4", "raft-n3", func(cfg *Config) {
		mdDisk(t.TempDir())(cfg)
		mdTimers(cfg)
	})
	require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)
	_, err := lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     "n3",
			Addr:   "10.0.0.4:7000",
			AZ:     lead.coord.Table().Nodes[victim.id].AZ,
			BootID: "b3",
		},
	})
	require.NoError(t, err)

	mdReportDisc(ctx, h)
	var coords []*RaftCoordinator
	for _, n := range h.nodes {
		coords = append(coords, n.coord)
	}
	for _, n := range nodes {
		mdRequireLastSeen(t, coords, n.id, h.clk.NowMS())
	}
	passFloor(h.clk, lead.coord, func() { mdReportDisc(ctx, h) })

	for _, n := range h.nodes {
		if n != victim {
			mdCut(n, victim)
		}
	}
	mdAdvanceDisc(ctx, h, 2*mdReplaceAfter, nil)
	require.Empty(t, lead.coord.AutoVoterReplaceDebug().TrackedDeadVoters, "the reports of a voter must keep it live when Raft cannot reach it")
	s, ok := mdInConfig(lead, victim.coord.RaftID())
	require.True(t, ok)
	require.Equal(t, raft.Voter, s)
	for _, n := range h.nodes {
		if n != victim {
			mdLink(n, victim)
		}
	}

	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: victim.id,
		Drain:  new(true),
	})
	require.NoError(t, err)
	replaced := mdAdvanceDisc(ctx, h, 4*mdReplaceAfter, func() bool {
		lead := h.waitLeader()
		old, oldIn := mdInConfig(lead, victim.coord.RaftID())
		s, ok := mdInConfig(lead, n3.coord.RaftID())
		return (!oldIn || old != raft.Voter) && ok && s == raft.Voter
	})
	require.True(t, replaced, "the leader must replace a drained voter with the live nonvoter")
}

// mdSkewClock is the shared test clock with a wall clock offset.
type mdSkewClock struct {
	*testMonoClock
	skew time.Duration
}

func (c mdSkewClock) Now() time.Time {
	return c.testMonoClock.Now().Add(c.skew)
}

func (c mdSkewClock) NowMS() int64 {
	return c.Now().UnixMilli()
}

// TestMembershipLastSeenUsesLeaderClock gives each node another wall clock.
// LastSeenMS must be the clock value of the leader that sent the command, on
// every node, also after leadership moves.
func TestMembershipLastSeenUsesLeaderClock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clk := newTestMonoClock()
	skews := map[string]time.Duration{
		"v-a": 0,
		"v-b": 37 * time.Millisecond,
		"v-c": 74 * time.Millisecond,
	}
	clocks := map[string]mdSkewClock{}
	ac := newAutoReplaceCluster(t, clk, mdThreeVoters(), func(cfg *Config) {
		mdTimers(cfg)
		c := mdSkewClock{
			testMonoClock: clk,
			skew:          skews[cfg.ID],
		}
		clocks[cfg.ID] = c
		cfg.Clock = c
	})
	ac.reportAllAlive(ctx)
	lead := ac.waitLeader()
	for _, n := range ac.nodes {
		mdRequireLastSeen(t, mdLiveCoords(ac), n.id, clocks[lead.id].NowMS())
	}

	var next *autoReplaceNode
	for _, n := range ac.nodes {
		if n != lead {
			next = n
			break
		}
	}
	mdTransfer(t, lead, next)
	// a LastSeenMS from a clock that is ahead looks newer, so the step also
	// covers the largest skew.
	clk.Advance(min(maxLastSeenRefresh, mdReplaceAfter/2) + skews["v-c"])
	ac.reportAllAlive(ctx)
	for _, n := range ac.nodes {
		mdRequireLastSeen(t, mdLiveCoords(ac), n.id, clocks[next.id].NowMS())
	}
}

// TestMembershipRemovedNodeRejoinsAfterRestart removes a connected nonvoter
// from the Raft configuration, and the nonvoter gets its own removal.  after
// a restart on the same Raft store it must join again.
func TestMembershipRemovedNodeRejoinsAfterRestart(t *testing.T) {
	h := newDiscHarness(t)
	mdDiskCluster(t, h)
	dir := t.TempDir()
	n3 := h.startNode("n3", "10.0.0.4", "raft-n3", mdDisk(dir))
	require.Eventually(t, n3.coord.InCluster, 20*time.Second, 15*time.Millisecond)
	rid := n3.coord.RaftID()
	lead := h.waitLeader()
	require.NoError(t, lead.coord.Raft().RemoveServer(raft.ServerID(rid), 0, 5*time.Second).Error())
	require.Eventually(t, func() bool {
		_, ok := mdInConfig(n3, rid)
		return !ok
	}, 10*time.Second, 10*time.Millisecond, "n3 must get its own removal")
	h.kill(n3)
	again := h.startNode("n3", "10.0.0.4", "raft-n3", mdDisk(dir))
	require.Equal(t, rid, again.coord.RaftID())
	require.Eventually(t, func() bool {
		_, ok := mdInConfig(h.waitLeader(), rid)
		return ok
	}, 15*time.Second, 20*time.Millisecond, "a removed node must join again after a restart")
}
