package raftcoord

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

var flagBootstrapSeeds = flag.Int("statestore.raft.bootstrap.seeds", 5, "seeds for TestRaftBootstrapAtMostOneCluster, seed 0 is two groups that cannot reach each other")

const (
	bsExpect            = 3
	bsDiscoveryInterval = 10 * time.Millisecond
	// bsRounds is the number of discovery rounds the partitioned phase runs.
	bsRounds = 8
)

type bsLink int

const (
	// bsAnswer delivers the probe and returns the reply.
	bsAnswer bsLink = iota
	// bsRefuse fails the probe at once, the same as a closed port.
	bsRefuse
	// bsHang keeps the probe open until the caller's context ends.
	bsHang
)

func (l bsLink) String() string {
	return [...]string{"answer", "refuse", "hang"}[l]
}

var errBSRefused = errors.New("connection refused")

// bsNet routes discovery and join calls between coordinators.  each directed
// link has its own behaviour, so one side can reach the other while the
// reverse probe hangs.
type bsNet struct {
	mu     sync.Mutex
	coords map[string]*RaftCoordinator
	links  map[[2]string]bsLink
}

func (n *bsNet) route(from, to string) (bsLink, *RaftCoordinator) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.links[[2]string{from, to}], n.coords[to]
}

func (n *bsNet) healAll() {
	n.mu.Lock()
	defer n.mu.Unlock()
	clear(n.links)
}

type bsClient struct {
	net  *bsNet
	from string
}

func (c bsClient) gate(ctx context.Context, to string) (*RaftCoordinator, error) {
	link, target := c.net.route(c.from, to)
	switch {
	case link == bsHang:
		<-ctx.Done()
		return nil, ctx.Err()
	case link == bsRefuse || target == nil:
		return nil, errBSRefused
	}
	return target, nil
}

func (c bsClient) Discover(ctx context.Context, addr string) (DiscoverReply, error) {
	target, err := c.gate(ctx, addr)
	if err != nil {
		return DiscoverReply{}, err
	}
	return target.HandleDiscover(), nil
}

func (c bsClient) Join(ctx context.Context, addr string, req JoinRequest) (JoinReply, error) {
	target, err := c.gate(ctx, addr)
	if err != nil {
		return JoinReply{}, err
	}
	return target.HandleJoin(ctx, req), nil
}

func bsTuneRaft(conf *raft.Config) {
	conf.HeartbeatTimeout = vtScaled(200 * time.Millisecond)
	conf.ElectionTimeout = vtScaled(200 * time.Millisecond)
	conf.LeaderLeaseTimeout = vtScaled(200 * time.Millisecond)
	conf.CommitTimeout = 5 * time.Millisecond
}

// bsDiscoveryTimeout is one Raft heartbeat timeout.  a shorter probe timeout
// marks a slow but live seed as failed.
func bsDiscoveryTimeout() time.Duration {
	conf := raft.DefaultConfig()
	bsTuneRaft(conf)
	return conf.HeartbeatTimeout
}

// bsWatch is how long the partitioned phase runs.  it allows bsRounds
// discovery rounds, each of which can wait one probe timeout and one join
// timeout, and then two elections in each cluster that forms.
func bsWatch() time.Duration {
	conf := raft.DefaultConfig()
	bsTuneRaft(conf)
	return bsRounds*(bsDiscoveryInterval+2*bsDiscoveryTimeout()) + 2*conf.HeartbeatTimeout + 4*conf.ElectionTimeout
}

// bsSettle is a watchdog for the healed phase, which ends as soon as every
// node is in one cluster.  it can take ten elections more than bsWatch.
func bsSettle() time.Duration {
	conf := raft.DefaultConfig()
	bsTuneRaft(conf)
	return bsWatch() + 20*conf.ElectionTimeout
}

type bsNode struct {
	id    string
	addr  string
	coord *RaftCoordinator
}

// bsComponents groups the given nodes by shared Raft configuration members.
// two nodes are in one component when a chain of configurations links them.
// more than one component means more than one Raft cluster.
func bsComponents(nodes []*bsNode) ([][]string, map[string][]string) {
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		if parent[x] == "" || parent[x] == x {
			parent[x] = x
			return x
		}
		parent[x] = find(parent[x])
		return parent[x]
	}
	configs := map[string][]string{}
	for _, n := range nodes {
		cfg, err := n.coord.Configuration()
		if err != nil || len(cfg.Servers) == 0 {
			continue
		}
		var ids []string
		for _, s := range cfg.Servers {
			ids = append(ids, string(s.ID))
		}
		sort.Strings(ids)
		configs[n.id] = ids
		root := find(ids[0])
		for _, id := range ids[1:] {
			parent[find(id)] = root
		}
	}
	groups := map[string][]string{}
	for id := range parent {
		r := find(id)
		groups[r] = append(groups[r], id)
	}
	var out [][]string
	for _, g := range groups {
		sort.Strings(g)
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out, configs
}

// bsLinks picks the probe behaviour of every directed link.  seed 0 splits the
// nodes into two groups of bsExpect that always answer inside the group and
// hang across it.  other seeds draw two groups of at least bsExpect nodes,
// make the links between them refuse or hang or answer in one direction only,
// and add noise inside the groups for every fourth seed.
func bsLinks(seed uint64, rng *rand.Rand, addrs []string) map[[2]string]bsLink {
	links := map[[2]string]bsLink{}
	n := len(addrs)
	group := make([]int, n)
	if seed == 0 {
		for i := range addrs {
			group[i] = i / bsExpect
		}
	} else {
		// two groups of at least bsExpect nodes each, with random members.
		perm := rng.Perm(n)
		sizeA := bsExpect + rng.IntN(n-2*bsExpect+1)
		for k, i := range perm {
			if k >= sizeA {
				group[i] = 1
			}
		}
	}
	// oneWay lets group 0 reach group 1 while group 1 cannot reach group 0.
	oneWay := seed != 0 && rng.IntN(3) == 0
	for i, from := range addrs {
		for j, to := range addrs {
			if i == j {
				continue
			}
			mode := bsAnswer
			switch {
			case seed == 0 && group[i] != group[j]:
				mode = bsHang
			case seed == 0:
			case group[i] != group[j] && oneWay && group[i] == 0:
			case group[i] != group[j]:
				mode = bsLink(1 + rng.IntN(2))
			case seed%4 == 3 && rng.IntN(8) == 0:
				mode = bsLink(1 + rng.IntN(2))
			}
			if mode != bsAnswer {
				links[[2]string{from, to}] = mode
			}
		}
	}
	return links
}

func runBootstrapSeed(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, seed^0x2545f4914f6cdd1d))
	count := 2 * bsExpect
	if seed != 0 {
		count = 2*bsExpect + rng.IntN(2)
	}
	clk := sim.NewSimClock(time.Time{})
	clk.Advance(time.Second)

	nw := &bsNet{
		coords: map[string]*RaftCoordinator{},
	}
	var addrs []string
	var transports []*raft.InmemTransport
	nodes := make([]*bsNode, count)
	for i := range count {
		nodes[i] = &bsNode{
			id:   fmt.Sprintf("n%d", i),
			addr: fmt.Sprintf("10.80.0.%d:7000", i+1),
		}
		addrs = append(addrs, nodes[i].addr)
		_, trans := NewInmemTransport("raft-" + nodes[i].id)
		transports = append(transports, trans)
	}
	ConnectInmemTransports(transports...)
	nw.links = bsLinks(seed, rng, addrs)
	var desc []string
	for k, v := range nw.links {
		desc = append(desc, fmt.Sprintf("%s>%s=%s", k[0], k[1], v))
	}
	sort.Strings(desc)
	t.Logf("seed %d: %d nodes, BootstrapExpect %d, links not answering %v", seed, count, bsExpect, desc)

	t.Cleanup(func() {
		for _, n := range nodes {
			if n.coord != nil {
				_ = n.coord.Close()
			}
		}
	})

	// nodes start in a random order a few discovery rounds apart, so early
	// probes to a node that has not started are refused.
	order := rng.Perm(count)
	for _, i := range order {
		n := nodes[i]
		coord, err := New(Config{
			ID:       n.id,
			Addr:     n.addr,
			RaftAddr: "raft-" + n.id,
			Join:     []string{"seeds.statestore.local"},
			Resolve: func(context.Context, string) ([]string, error) {
				return slices.Clone(addrs), nil
			},
			BootstrapExpect:         bsExpect,
			DiscoveryClient:         bsClient{net: nw, from: n.addr},
			DiscoveryInterval:       bsDiscoveryInterval,
			DiscoveryTimeout:        bsDiscoveryTimeout(),
			InMemory:                true,
			Clock:                   clk,
			RaftTransport:           transports[i],
			TuneRaft:                bsTuneRaft,
			DisableAutoVoterReplace: true,
		})
		require.NoError(t, err)
		n.coord = coord
		nw.mu.Lock()
		nw.coords[n.addr] = coord
		nw.mu.Unlock()
		time.Sleep(time.Duration(rng.IntN(3)) * bsDiscoveryInterval)
	}

	check := func(phase string) {
		comps, configs := bsComponents(nodes)
		if len(comps) > 1 {
			t.Fatalf("seed %d %s: %d Raft clusters formed %v, configurations %v", seed, phase, len(comps), comps, configs)
		}
	}
	watch := func(phase string, d time.Duration) {
		deadline := time.Now().Add(d)
		for time.Now().Before(deadline) {
			check(phase)
			time.Sleep(bsDiscoveryInterval)
		}
		check(phase)
	}

	watch("partitioned", bsWatch())

	// once every probe answers, every node must end up in the one cluster.
	// this shows that the nodes did not refuse to form any cluster at all.
	nw.healAll()
	deadline := time.Now().Add(bsSettle())
	for {
		check("healed")
		comps, configs := bsComponents(nodes)
		if len(comps) == 1 && len(comps[0]) == count {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("seed %d: after healing, nodes are not in one cluster within %s: %v, configurations %v",
				seed, bsSettle(), comps, configs)
		}
		time.Sleep(bsDiscoveryInterval)
	}
	var leaders []string
	for _, n := range nodes {
		if n.coord.IsLeader() {
			leaders = append(leaders, n.id)
		}
	}
	t.Logf("seed %d: one cluster, leaders %s", seed, strings.Join(leaders, ","))
}

// TestRaftBootstrapAtMostOneCluster starts nodes with the same seed list and
// BootstrapExpect, with each directed discovery link set to answer, refuse at
// once, or hang until the caller's context ends.  the Raft configurations of
// the nodes must never fall into two disjoint groups.  a probe that times out
// leaves the node unknown, and a node that drops it can bootstrap a second
// cluster with the nodes it can see.
func TestRaftBootstrapAtMostOneCluster(t *testing.T) {
	for seed := range uint64(*flagBootstrapSeeds) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			runBootstrapSeed(t, seed)
		})
	}
}
