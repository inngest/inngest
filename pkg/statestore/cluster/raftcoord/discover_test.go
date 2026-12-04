package raftcoord

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/stretchr/testify/require"
)

type mockDNSResolver struct {
	mu          sync.Mutex
	hosts       map[string][]string
	srvs        map[string][]*net.SRV
	hostErr     map[string]error
	srvErr      map[string]error
	hostLookups atomic.Int64
	srvLookups  atomic.Int64
}

func newMockDNSResolver() *mockDNSResolver {
	return &mockDNSResolver{
		hosts:   map[string][]string{},
		srvs:    map[string][]*net.SRV{},
		hostErr: map[string]error{},
		srvErr:  map[string]error{},
	}
}

func (m *mockDNSResolver) setHost(host string, ips ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hosts[host] = slices.Clone(ips)
}

func (m *mockDNSResolver) setSRV(name string, recs ...*net.SRV) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.srvs[name] = slices.Clone(recs)
}

func (m *mockDNSResolver) LookupHost(_ context.Context, host string) ([]string, error) {
	m.hostLookups.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err, ok := m.hostErr[host]; ok {
		return nil, err
	}
	ips, ok := m.hosts[host]
	if !ok {
		return nil, fmt.Errorf("no host record for %q", host)
	}
	return slices.Clone(ips), nil
}

func (m *mockDNSResolver) LookupSRV(_ context.Context, service, proto, addr string) (string, []*net.SRV, error) {
	m.srvLookups.Add(1)
	key := addr
	if service != "" && proto != "" {
		key = fmt.Sprintf("_%s._%s.%s", service, proto, addr)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err, ok := m.srvErr[key]; ok {
		return "", nil, err
	}
	recs, ok := m.srvs[key]
	if !ok {
		return "", nil, fmt.Errorf("no SRV record for %q", key)
	}
	return key, slices.Clone(recs), nil
}

func TestResolveSeedStaticAndDNS(t *testing.T) {
	ctx := context.Background()
	res := newMockDNSResolver()
	res.setHost("statestore.default.svc", "10.0.1.1", "2001:db8::1", "10.0.1.1")
	res.setHost("pod-0.statestore.svc", "10.0.2.10")
	res.setHost("pod-1.statestore.svc", "2001:db8::11")
	res.setSRV("_raft._tcp.statestore.local",
		&net.SRV{Target: "pod-1.statestore.svc.", Port: 7001, Priority: 10, Weight: 5},
		&net.SRV{Target: "pod-0.statestore.svc.", Port: 7000, Priority: 5, Weight: 10},
		&net.SRV{Target: "pod-fallback.statestore.svc.", Port: 7002, Priority: 20, Weight: 1},
		&net.SRV{Target: "10.0.2.12", Port: 7003, Priority: 30, Weight: 1},
	)

	// Static IPv4 and IPv6 literals must not invoke DNS.
	got, err := ResolveSeed(ctx, res, "10.0.0.1:7000")
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.1:7000"}, got)

	got, err = ResolveSeed(ctx, res, "[::1]:7000")
	require.NoError(t, err)
	require.Equal(t, []string{"[::1]:7000"}, got)
	require.Zero(t, res.hostLookups.Load(), "static IPs must bypass DNS LookupHost")

	// DNS A/AAAA resolution deduplicates and preserves port.
	got, err = ResolveSeed(ctx, res, "statestore.default.svc:7100")
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.1.1:7100", "[2001:db8::1]:7100"}, got)

	// SRV resolution supports bare RFC 2782 names, srv://, and srv+ prefixes.
	expectedSRV := []string{
		"10.0.2.10:7000",
		"[2001:db8::11]:7001",
		"pod-fallback.statestore.svc:7002",
		"10.0.2.12:7003",
	}
	for _, seed := range []string{
		"_raft._tcp.statestore.local",
		"srv://_raft._tcp.statestore.local",
		"srv+_raft._tcp.statestore.local",
	} {
		got, err = ResolveSeed(ctx, res, seed)
		require.NoError(t, err, seed)
		require.Equal(t, expectedSRV, got, seed)
	}

	// ResolveSeeds merges and deduplicates across mixed seed types and ignores
	// failing seeds when at least one seed succeeds.
	got, err = ResolveSeeds(ctx, res, []string{
		"missing.invalid:7000",
		"10.0.1.1:7100",
		"statestore.default.svc:7100",
		"_raft._tcp.statestore.local",
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		"10.0.1.1:7100",
		"[2001:db8::1]:7100",
		"10.0.2.10:7000",
		"[2001:db8::11]:7001",
		"pod-fallback.statestore.svc:7002",
		"10.0.2.12:7003",
	}, got)

	// All seeds failing returns a joined error.
	_, err = ResolveSeeds(ctx, res, []string{"", "no-port-host", "missing.invalid:7000"})
	require.Error(t, err)
}

type testMonoClock struct {
	mu   sync.Mutex
	wall time.Time
	mono time.Duration
}

func newTestMonoClock() *testMonoClock {
	return &testMonoClock{
		wall: time.UnixMilli(1_700_000_000_000).UTC(),
		mono: 5 * time.Second,
	}
}

func (c *testMonoClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *testMonoClock) NowMS() int64 {
	return c.Now().UnixMilli()
}

func (c *testMonoClock) MonoNow() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mono
}

func (c *testMonoClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	return &realTimer{t: time.AfterFunc(d, fn)}
}

func (c *testMonoClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mono += d
	c.wall = c.wall.Add(d)
}

type realTimer struct{ t *time.Timer }

func (r *realTimer) Stop() bool                 { return r.t.Stop() }
func (r *realTimer) Reset(d time.Duration) bool { return r.t.Reset(d) }

func fastInternalRaft(conf *raft.Config) {
	conf.HeartbeatTimeout = 60 * time.Millisecond
	conf.ElectionTimeout = 60 * time.Millisecond
	conf.LeaderLeaseTimeout = 60 * time.Millisecond
	conf.CommitTimeout = 5 * time.Millisecond
	conf.SnapshotThreshold = 1024
}

type discNode struct {
	id     string
	addr   string
	raddr  string
	trans  *raft.InmemTransport
	coord  *RaftCoordinator
	killed bool
}

type discHarness struct {
	t     *testing.T
	clk   *testMonoClock
	net   *cluster.MemTransport
	dns   *mockDNSResolver
	nodes []*discNode
}

func newDiscHarness(t *testing.T) *discHarness {
	t.Helper()
	clk := newTestMonoClock()
	h := &discHarness{
		t:   t,
		clk: clk,
		net: cluster.NewMemTransport(clk),
		dns: newMockDNSResolver(),
	}
	t.Cleanup(func() {
		for _, n := range h.nodes {
			if !n.killed && n.coord != nil {
				_ = n.coord.Close()
			}
		}
	})
	return h
}

func (h *discHarness) addSeedHost(host, ip string) {
	h.dns.mu.Lock()
	defer h.dns.mu.Unlock()
	h.dns.hosts[host] = append(h.dns.hosts[host], ip)
}

func (h *discHarness) startNode(id, ip, raddr string, edit func(*Config)) *discNode {
	h.t.Helper()
	addr := net.JoinHostPort(ip, "7000")
	_, trans := raft.NewInmemTransport(raft.ServerAddress(raddr))
	for _, other := range h.nodes {
		if other.killed {
			continue
		}
		other.trans.Connect(trans.LocalAddr(), trans)
		trans.Connect(other.trans.LocalAddr(), other.trans)
	}
	cfg := Config{
		ID:                id,
		Addr:              addr,
		RaftAddr:          raddr,
		Join:              []string{"seeds.statestore.local:7000"},
		BootstrapExpect:   3,
		DNSResolver:       h.dns,
		Transport:         h.net.Client(addr),
		DiscoveryInterval: 15 * time.Millisecond,
		DiscoveryTimeout:  500 * time.Millisecond,
		InMemory:          true,
		Clock:             h.clk,
		RaftTransport:     trans,
		TuneRaft:          fastInternalRaft,
	}
	if edit != nil {
		edit(&cfg)
	}
	coord, err := New(cfg)
	require.NoError(h.t, err)

	h.net.Register(addr, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		respID, respPayload, handled, rpcErr := coord.HandleDiscoveryRPC(ctx, msgID, payload)
		if !handled {
			return 0, nil, errors.New("unhandled rpc")
		}
		return respID, respPayload, rpcErr
	})
	h.addSeedHost("seeds.statestore.local", ip)

	node := &discNode{
		id:    id,
		addr:  addr,
		raddr: raddr,
		trans: trans,
		coord: coord,
	}
	h.nodes = append(h.nodes, node)
	return node
}

func (h *discHarness) kill(target *discNode) {
	h.t.Helper()
	target.killed = true
	h.net.Unregister(target.addr)
	for _, n := range h.nodes {
		if n != target && !n.killed {
			n.trans.Disconnect(target.trans.LocalAddr())
			target.trans.Disconnect(n.trans.LocalAddr())
		}
	}
	require.NoError(h.t, target.coord.Close())
}

func (h *discHarness) waitLeader() *discNode {
	h.t.Helper()
	var leader *discNode
	require.Eventually(h.t, func() bool {
		leader = nil
		for _, n := range h.nodes {
			if !n.killed && n.coord.IsLeader() {
				leader = n
				break
			}
		}
		return leader != nil
	}, 10*time.Second, 15*time.Millisecond, "timed out waiting for leader")
	return leader
}

func (h *discHarness) waitMembers(want map[string]bool) {
	h.t.Helper()
	require.Eventually(h.t, func() bool {
		var lead *discNode
		for _, n := range h.nodes {
			if !n.killed && n.coord.IsLeader() {
				lead = n
				break
			}
		}
		if lead == nil {
			return false
		}
		cfg, err := lead.coord.Configuration()
		if err != nil || len(cfg.Servers) != len(want) {
			return false
		}
		for _, srv := range cfg.Servers {
			voter, ok := want[string(srv.ID)]
			if !ok || (srv.Suffrage == raft.Voter) != voter {
				return false
			}
		}
		return true
	}, 10*time.Second, 15*time.Millisecond, "timed out waiting for expected Raft membership %v", want)
}

func TestDiscoverFormsOneClusterAndLateJoiner(t *testing.T) {
	h := newDiscHarness(t)
	h.dns.setSRV("_raft._tcp.statestore.local",
		&net.SRV{Target: "seeds.statestore.local.", Port: 7000, Priority: 10, Weight: 10},
	)
	useSRV := func(cfg *Config) {
		cfg.Join = []string{"_raft._tcp.statestore.local"}
	}

	h.startNode("n0", "10.0.0.1", "raft-n0", useSRV)
	h.startNode("n1", "10.0.0.2", "raft-n1", useSRV)
	h.startNode("n2", "10.0.0.3", "raft-n2", useSRV)

	h.waitMembers(map[string]bool{"n0": true, "n1": true, "n2": true})
	lead := h.waitLeader()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n0", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "b0", Voter: true},
			{ID: "n1", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "10.0.0.3:7000", AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 3,
	})
	require.NoError(t, err)

	// A 4th node starting later joins the existing cluster as a non-voter,
	// even if it contacts a follower first (relaying to the leader).
	late := h.startNode("n3", "10.0.0.4", "raft-n3", useSRV)
	h.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
		"n3": false,
	})
	tbl, err := late.coord.Watch(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl.Version)
	require.True(t, late.coord.InCluster())
}

func TestDiscoverWaitsForExpectedCount(t *testing.T) {
	h := newDiscHarness(t)
	first := h.startNode("n0", "10.0.0.1", "raft-n0", nil)
	second := h.startNode("n1", "10.0.0.2", "raft-n1", nil)

	require.Eventually(t, func() bool {
		first.coord.mu.Lock()
		defer first.coord.mu.Unlock()
		return slices.Equal(first.coord.fresh, []string{"n0", "n1"})
	}, 5*time.Second, 15*time.Millisecond)

	// Neither node may bootstrap before the 3rd peer arrives.
	time.Sleep(100 * time.Millisecond)
	for _, n := range []*discNode{first, second} {
		require.False(t, n.coord.InCluster(), n.id)
		require.Empty(t, n.coord.LeaderID(), n.id)
	}

	h.startNode("n2", "10.0.0.3", "raft-n2", nil)
	h.waitMembers(map[string]bool{"n0": true, "n1": true, "n2": true})
	h.waitLeader()
}

func TestDiscoverNeverSplitBrainsWhenExistingClusterRejectsJoin(t *testing.T) {
	h := newDiscHarness(t)

	var joins atomic.Int32
	existingAddr := "10.0.0.99:7000"
	h.net.Register(existingAddr, func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		switch msgID {
		case MsgDiscoverReq:
			return MsgDiscoverResp, []byte(`{"id":"existing","raft_addr":"raft-existing","addr":"10.0.0.99:7000","in_cluster":true}`), nil
		case MsgJoinReq:
			joins.Add(1)
			return MsgJoinResp, []byte(`{"ok":false,"error":"cluster: not coordinator leader"}`), nil
		default:
			return 0, nil, errors.New("unexpected msg")
		}
	})
	h.addSeedHost("seeds.statestore.local", "10.0.0.99")

	fresh := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", nil),
		h.startNode("n1", "10.0.0.2", "raft-n1", nil),
		h.startNode("n2", "10.0.0.3", "raft-n2", nil),
	}

	require.Eventually(t, func() bool {
		return joins.Load() >= 3
	}, 5*time.Second, 15*time.Millisecond)
	time.Sleep(100 * time.Millisecond)

	for _, n := range fresh {
		require.False(t, n.coord.InCluster(), n.id)
		require.Empty(t, n.coord.LeaderID(), n.id)
		n.coord.mu.Lock()
		require.Empty(t, n.coord.fresh, n.id)
		n.coord.mu.Unlock()
	}
}

func TestDiscoverJoinOnlyModeNeverBootstraps(t *testing.T) {
	h := newDiscHarness(t)
	joinOnly := func(cfg *Config) {
		cfg.BootstrapExpect = 0
	}
	joiner := h.startNode("n1", "10.0.0.2", "raft-n1", joinOnly)
	time.Sleep(100 * time.Millisecond)
	require.False(t, joiner.coord.InCluster())

	// Now start a single-node bootstrapped cluster and register it as a seed.
	_, trans0 := raft.NewInmemTransport("raft-n0")
	trans0.Connect(joiner.trans.LocalAddr(), joiner.trans)
	joiner.trans.Connect(trans0.LocalAddr(), trans0)

	addr0 := "10.0.0.1:7000"
	leadCoord, err := New(Config{
		ID:       "n0",
		Addr:     addr0,
		RaftAddr: "raft-n0",
		Peers: []Peer{{
			ID:       "n0",
			RaftAddr: "raft-n0",
			Addr:     addr0,
			Voter:    true,
		}},
		InMemory:      true,
		Clock:         h.clk,
		RaftTransport: trans0,
		TuneRaft:      fastInternalRaft,
	})
	require.NoError(t, err)
	h.nodes = append(h.nodes, &discNode{
		id:    "n0",
		addr:  addr0,
		raddr: "raft-n0",
		trans: trans0,
		coord: leadCoord,
	})
	h.net.Register(addr0, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		respID, respPayload, handled, rpcErr := leadCoord.HandleDiscoveryRPC(ctx, msgID, payload)
		if !handled {
			return 0, nil, errors.New("unhandled")
		}
		return respID, respPayload, rpcErr
	})
	h.addSeedHost("seeds.statestore.local", "10.0.0.1")

	h.waitMembers(map[string]bool{
		"n0": true,
		"n1": false,
	})
}

func TestDiscoverWithHangingSeed(t *testing.T) {
	h := newDiscHarness(t)
	h.startNode("n0", "10.0.0.1", "raft-n0", nil)
	h.startNode("n1", "10.0.0.2", "raft-n1", nil)
	h.startNode("n2", "10.0.0.3", "raft-n2", nil)
	h.waitMembers(map[string]bool{"n0": true, "n1": true, "n2": true})

	// Register a hanging seed that blocks until ctx cancels.
	h.net.Register("10.0.0.250:7000", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		<-ctx.Done()
		return 0, nil, ctx.Err()
	})
	h.addSeedHost("seeds.statestore.local", "10.0.0.250")

	h.startNode("n3", "10.0.0.4", "raft-n3", func(cfg *Config) {
		cfg.DiscoveryTimeout = 100 * time.Millisecond
	})
	h.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
		"n3": false,
	})
}

func TestDiscoverAddressReuseAndJoinRejections(t *testing.T) {
	h := newDiscHarness(t)
	n0 := h.startNode("n0", "10.0.0.1", "raft-n0", nil)
	n1 := h.startNode("n1", "10.0.0.2", "raft-n1", nil)
	n2 := h.startNode("n2", "10.0.0.3", "raft-n2", nil)
	h.waitMembers(map[string]bool{"n0": true, "n1": true, "n2": true})

	lead := h.waitLeader()
	var dead, keep *discNode
	for _, n := range []*discNode{n0, n1, n2} {
		if n == lead {
			continue
		}
		if dead == nil {
			dead = n
		} else {
			keep = n
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: lead.id, Addr: lead.addr, AZ: "az-a", BootID: "b0", Voter: true},
			{ID: keep.id, Addr: keep.addr, AZ: "az-b", BootID: "b1", Voter: true},
			{ID: dead.id, Addr: dead.addr, AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	// Rejoining with an existing voter ID must be rejected.
	reply := lead.coord.HandleJoin(ctx, JoinRequest{ID: keep.id, RaftAddr: keep.raddr, Addr: keep.addr})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)

	// While still inside the leader's grace window, reusing dead's RaftAddr
	// must be refused.
	reply = lead.coord.HandleJoin(ctx, JoinRequest{ID: "n9", RaftAddr: dead.raddr, Addr: "10.0.0.9:7000"})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)

	// Advance past the grace window and renew leases for lead and keep only.
	h.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + time.Second)
	_, err = lead.coord.Report(ctx, cluster.NodeReport{NodeID: keep.id, BootID: "b1"})
	require.NoError(t, err)

	// Reusing keep's RaftAddr while keep has an active lease must be refused.
	reply = lead.coord.HandleJoin(ctx, JoinRequest{ID: "n9", RaftAddr: keep.raddr, Addr: "10.0.0.9:7000"})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)

	// Kill dead and start replacement n9 at dead's RaftAddr: leader evicts
	// dead and adds n9 as a nonvoter.
	h.kill(dead)
	h.startNode("n9", "10.0.0.9", dead.raddr, nil)
	h.waitMembers(map[string]bool{
		lead.id: true,
		keep.id: true,
		"n9":    false,
	})

	// Removing a node in the routing table prevents it from rejoining.
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdRegisterNode,
		Node:   cluster.NodeRow{ID: "retired", Addr: "10.0.0.88:7000", AZ: "az-a", BootID: "br"},
	})
	require.NoError(t, err)
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdRemoveNode,
		NodeID: "retired",
	})
	require.NoError(t, err)
	reply = lead.coord.HandleJoin(ctx, JoinRequest{ID: "retired", RaftAddr: "raft-retired", Addr: "10.0.0.88:7000"})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)
}
