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
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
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
			voter, ok := want[nodeIDOf(srv.ID)]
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
	reply := lead.coord.HandleJoin(ctx, JoinRequest{ID: keep.id, RaftID: keep.coord.RaftID(), RaftAddr: keep.raddr, Addr: keep.addr})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)

	// While still inside the leader's grace window, reusing dead's RaftAddr
	// must be refused.
	reply = lead.coord.HandleJoin(ctx, JoinRequest{ID: "n9", RaftID: "n9@g1", RaftAddr: dead.raddr, Addr: "10.0.0.9:7000"})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)

	// Advance past the grace window and renew leases for lead and keep only.
	h.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + time.Second)
	_, err = lead.coord.Report(ctx, cluster.NodeReport{NodeID: keep.id, BootID: "b1"})
	require.NoError(t, err)

	// Reusing keep's RaftAddr while keep has an active lease must be refused.
	reply = lead.coord.HandleJoin(ctx, JoinRequest{ID: "n9", RaftID: "n9@g1", RaftAddr: keep.raddr, Addr: "10.0.0.9:7000"})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)

	// kill dead and start n9 at the Raft address of `dead`.  the leader removes
	// dead and adds n9 as a nonvoter, and does not promote n9 because n9 has no
	// table row and sends no heartbeat.  TestDiscoverAddressReuseRestoresThreeVoters
	// shows the promotion back to three voters.
	h.kill(dead)
	h.startNode("n9", "10.0.0.9", dead.raddr, nil)
	h.waitMembers(map[string]bool{
		lead.id: true,
		keep.id: true,
		"n9":    false,
	})

	// Removing a node in the routing table prevents it from rejoining.
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "retired", Addr: "10.0.0.88:7000", AZ: "az-a", BootID: "br"},
	})
	require.NoError(t, err)
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdRemoveNode,
		NodeID: "retired",
	})
	require.NoError(t, err)
	reply = lead.coord.HandleJoin(ctx, JoinRequest{ID: "retired", RaftID: "retired@g1", RaftAddr: "raft-retired", Addr: "10.0.0.88:7000"})
	require.False(t, reply.OK)
	require.True(t, reply.Rejected)
}

func TestOnBecomeLeaderWaitsForBarrierBeforeAdvertisingLeadership(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	h := newDiscHarness(t)
	n0 := h.startNode("n0", "10.40.0.1", "raft-n0", nil)
	n1 := h.startNode("n1", "10.40.0.2", "raft-n1", nil)
	n2 := h.startNode("n2", "10.40.0.3", "raft-n2", nil)
	h.waitMembers(map[string]bool{"n0": true, "n1": true, "n2": true})
	lead := h.waitLeader()

	var target *discNode
	for _, n := range []*discNode{n0, n1, n2} {
		if n != lead {
			target = n
			break
		}
	}
	require.NotNil(t, target)

	// Commit version 1 and wait for target to apply it.
	_, err := lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: n0.id, Addr: n0.addr, AZ: "az-a", BootID: "b0", Voter: true},
			{ID: n1.id, Addr: n1.addr, AZ: "az-b", BootID: "b1", Voter: true},
			{ID: n2.id, Addr: n2.addr, AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	tbl1, err := target.coord.Watch(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl1.Version)

	// Pause target's FSM right before applying version 2.
	fsmBlocked := make(chan struct{})
	unblockFSM := make(chan struct{})
	var blockOnce sync.Once
	hook := func(_ *raft.Log) {
		blockOnce.Do(func() {
			close(fsmBlocked)
			select {
			case <-unblockFSM:
			case <-target.coord.ctx.Done():
			}
		})
	}
	target.coord.onBeforeFSMApply.Store(&hook)
	defer target.coord.onBeforeFSMApply.Store(nil)

	// Commit version 2 across quorum (lead + third voter); target receives the
	// log entry and blocks inside its FSM apply.
	tbl2, err := lead.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: n0.id,
		Drain:  new(true),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), tbl2.Version)

	select {
	case <-fsmBlocked:
	case <-time.After(5 * time.Second):
		close(unblockFSM)
		t.Fatal("timed out waiting for target FSM to block before version 2 apply")
	}
	require.Equal(t, uint64(1), target.coord.Table().Version)

	// Transfer Raft leadership to target while its FSM is still behind at v1.
	require.NoError(t, lead.coord.Raft().LeadershipTransferToServer(raft.ServerID(target.coord.RaftID()), raft.ServerAddress(target.raddr)).Error())
	require.Eventually(t, func() bool {
		return target.coord.Raft().State() == raft.Leader
	}, 5*time.Second, 10*time.Millisecond)

	// Even though Raft has transitioned target to Leader state, IsLeader()
	// MUST stay false until Barrier finishes applying version 2.
	time.Sleep(100 * time.Millisecond)
	require.False(t, target.coord.IsLeader(), "IsLeader must remain false until raft.Barrier completes FSM catch-up")
	require.Equal(t, uint64(1), target.coord.Table().Version)

	// Unblock FSM: Barrier completes and IsLeader() flips true with Table at v2.
	close(unblockFSM)
	require.Eventually(t, target.coord.IsLeader, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, uint64(2), target.coord.Table().Version, "Table must be fully caught up when IsLeader becomes true")

	// Verify Close() cancels cleanly if a new leader is blocked in Barrier.
	var secondTarget *discNode
	for _, n := range []*discNode{n0, n1, n2} {
		if n != target {
			secondTarget = n
			break
		}
	}
	require.NotNil(t, secondTarget)
	_, err = secondTarget.coord.Watch(ctx, 1)
	require.NoError(t, err)

	fsmBlocked2 := make(chan struct{})
	var blockOnce2 sync.Once
	hook2 := func(_ *raft.Log) {
		blockOnce2.Do(func() {
			close(fsmBlocked2)
			<-secondTarget.coord.ctx.Done()
		})
	}
	secondTarget.coord.onBeforeFSMApply.Store(&hook2)

	_, err = target.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: n0.id,
		Drain:  new(false),
	})
	require.NoError(t, err)
	select {
	case <-fsmBlocked2:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for secondTarget FSM to block")
	}
	require.NoError(t, target.coord.Raft().LeadershipTransferToServer(raft.ServerID(secondTarget.coord.RaftID()), raft.ServerAddress(secondTarget.raddr)).Error())
	require.Eventually(t, func() bool {
		return secondTarget.coord.Raft().State() == raft.Leader
	}, 5*time.Second, 10*time.Millisecond)
	require.False(t, secondTarget.coord.IsLeader())

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- secondTarget.coord.Close()
	}()
	select {
	case closeErr := <-closeDone:
		require.NoError(t, closeErr)
		secondTarget.killed = true
	case <-time.After(3 * time.Second):
		t.Fatal("Close hung while onBecomeLeader was blocked in Barrier")
	}
}

func TestRemovedNodesPrunedFromLeaseBookAndProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	h := newDiscHarness(t)
	n0 := h.startNode("n0", "10.50.0.1", "raft-n0", nil)
	n1 := h.startNode("n1", "10.50.0.2", "raft-n1", nil)
	n2 := h.startNode("n2", "10.50.0.3", "raft-n2", nil)
	h.waitMembers(map[string]bool{"n0": true, "n1": true, "n2": true})
	lead := h.waitLeader()

	_, err := lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: n0.id, Addr: n0.addr, AZ: "az-a", BootID: "b0", Voter: true},
			{ID: n1.id, Addr: n1.addr, AZ: "az-b", BootID: "b1", Voter: true},
			{ID: n2.id, Addr: n2.addr, AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	// Add a 4th node as a non-voting learner and register it in the Table.
	n3 := h.startNode("n3", "10.50.0.4", "raft-n3", nil)
	h.waitMembers(map[string]bool{
		"n0": true,
		"n1": true,
		"n2": true,
		"n3": false,
	})
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "n3", Addr: n3.addr, AZ: "az-a", BootID: "b3"},
	})
	require.NoError(t, err)
	_, err = n3.coord.Watch(ctx, 1)
	require.NoError(t, err)

	// Record a heartbeat report for n3 on the leader.
	_, err = lead.coord.Report(ctx, cluster.NodeReport{NodeID: "n3", BootID: "b3"})
	require.NoError(t, err)

	// Confirm n3 is tracked in progress, addrs, and lease book before removal.
	require.Eventually(t, func() bool {
		lead.coord.progress.mu.Lock()
		_, hasMatched := lead.coord.progress.matched[raft.ServerID(n3.coord.RaftID())]
		lead.coord.progress.mu.Unlock()
		return hasMatched
	}, 5*time.Second, 15*time.Millisecond, "leader must track replication progress for learner n3")

	lead.coord.mu.Lock()
	_, hasAddr := lead.coord.addrs[raft.ServerID("n3")]
	lead.coord.mu.Unlock()
	require.True(t, hasAddr)
	_, hasLease := lead.coord.LeaseBook().GrantedUntil("n3")
	require.True(t, hasLease)
	require.Contains(t, lead.coord.LatestReports(), "n3")

	// Mark n3 removed in the Table and remove it from Raft configuration.
	_, err = lead.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdRemoveNode,
		NodeID: "n3",
	})
	require.NoError(t, err)
	require.NoError(t, lead.coord.RemoveServer(ctx, n3.coord.RaftID()))
	h.kill(n3)

	// progress.matched and addrs must be pruned immediately on RemoveServer.
	lead.coord.progress.mu.Lock()
	_, hasMatchedAfter := lead.coord.progress.matched[raft.ServerID(n3.coord.RaftID())]
	lead.coord.progress.mu.Unlock()
	require.False(t, hasMatchedAfter, "progressTracker.matched must be pruned on RemoveServer")

	lead.coord.mu.Lock()
	_, hasAddrAfter := lead.coord.addrs[raft.ServerID("n3")]
	lead.coord.mu.Unlock()
	require.False(t, hasAddrAfter, "RaftCoordinator.addrs must be pruned once removed and absent from Raft config")

	// While n3's lease upper bound has not yet elapsed, the lease book retains it.
	lead.coord.pruneRemovedState(h.clk.MonoNow())
	_, stillHasLease := lead.coord.LeaseBook().GrantedUntil("n3")
	require.True(t, stillHasLease, "lease book must retain removed node until grantedUntil elapses")

	// Once monotonic clock advances past grantedUntil, pruning removes both
	// grantedUntil and reports entries for n3.
	h.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + time.Second)
	lead.coord.FlushMetrics(ctx)
	_, leaseAfterExpiry := lead.coord.LeaseBook().GrantedUntil("n3")
	require.False(t, leaseAfterExpiry, "removed node grantedUntil must be pruned after lease expiry")
	require.NotContains(t, lead.coord.LatestReports(), "n3", "removed node report must be pruned after lease expiry")
}

type boundedProbeClient struct {
	blocking    atomic.Bool
	gate        chan struct{}
	calls       atomic.Int64
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
}

func (b *boundedProbeClient) Discover(ctx context.Context, addr string) (DiscoverReply, error) {
	b.calls.Add(1)
	cur := b.inFlight.Add(1)
	for {
		prev := b.maxInFlight.Load()
		if cur <= prev || b.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer b.inFlight.Add(-1)

	if b.blocking.Load() {
		select {
		case <-b.gate:
		case <-ctx.Done():
			return DiscoverReply{}, ctx.Err()
		}
	}
	return DiscoverReply{
		ID:       "peer-" + addr,
		RaftAddr: "raft-" + addr,
		Addr:     addr,
	}, nil
}

func (b *boundedProbeClient) Join(_ context.Context, _ string, _ JoinRequest) (JoinReply, error) {
	return JoinReply{}, errors.New("unexpected join")
}

func TestDiscoverRoundCoalescesConcurrentProbesAndBoundsAskSeeds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const numSeeds = 20
	seedAddrs := make([]string, numSeeds)
	for i := range numSeeds {
		seedAddrs[i] = fmt.Sprintf("10.60.0.%d:7000", i+1)
	}

	client := &boundedProbeClient{gate: make(chan struct{})}
	_, trans := NewInmemTransport("raft-coalesce")
	coord, err := New(Config{
		ID:                "probe-node",
		Addr:              "10.60.0.100:7000",
		RaftAddr:          "raft-coalesce",
		Join:              []string{"seeds.local:7000"},
		BootstrapExpect:   0,
		DiscoveryInterval: time.Hour,
		DiscoveryTimeout:  5 * time.Second,
		Resolve: func(_ context.Context, _ string) ([]string, error) {
			return seedAddrs, nil
		},
		DiscoveryClient: client,
		InMemory:        true,
		RaftTransport:   trans,
		TuneRaft:        fastInternalRaft,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = coord.Close() })

	// Wait for the initial background discoverLoop round to finish and enter its
	// 1h sleep so measurements reflect only our concurrent DiscoverRound batch.
	require.Eventually(t, func() bool {
		return client.calls.Load() == numSeeds && client.inFlight.Load() == 0
	}, 5*time.Second, 5*time.Millisecond)
	client.calls.Store(0)
	client.maxInFlight.Store(0)
	client.blocking.Store(true)

	const callers = 6
	results := make([]DiscoveryDebug, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := range callers {
		go func(idx int) {
			defer wg.Done()
			results[idx] = coord.DiscoverRound(ctx)
		}(i)
	}

	// Wait until all 8 semaphore slots are filled by the single in-flight probe,
	// then give the remaining callers time to coalesce before releasing gate.
	require.Eventually(t, func() bool {
		return client.inFlight.Load() == maxAskSeedsConcurrency
	}, 5*time.Second, 5*time.Millisecond)
	time.Sleep(30 * time.Millisecond)

	close(client.gate)
	wg.Wait()

	for i, res := range results {
		require.True(t, res.Configured, "caller %d", i)
		require.Empty(t, res.Error, "caller %d", i)
		require.Len(t, res.Replies, numSeeds, "caller %d", i)
	}
	require.LessOrEqual(t, client.maxInFlight.Load(), int64(maxAskSeedsConcurrency),
		"askSeeds must cap concurrent probe workers to semaphore limit")
	require.Equal(t, int64(numSeeds), client.calls.Load(),
		"concurrent DiscoverRound callers must coalesce onto a single probe flight")
}
