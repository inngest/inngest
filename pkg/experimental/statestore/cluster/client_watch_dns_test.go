package cluster

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type testDNSResolver struct {
	mu          sync.Mutex
	hosts       map[string][]string
	srvs        map[string][]*net.SRV
	hostErr     error
	srvErr      error
	hostCalls   atomic.Int32
	srvCalls    atomic.Int32
	blockLookup chan struct{}
	inLookup    chan struct{}
}

var _ clusternet.DNSResolver = (*testDNSResolver)(nil)

func newTestDNSResolver() *testDNSResolver {
	return &testDNSResolver{
		hosts: make(map[string][]string),
		srvs:  make(map[string][]*net.SRV),
	}
}

func (r *testDNSResolver) setHost(host string, ips ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]string, len(ips))
	copy(cp, ips)
	r.hosts[host] = cp
}

func (r *testDNSResolver) setSRV(name string, recs ...*net.SRV) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]*net.SRV, len(recs))
	copy(cp, recs)
	r.srvs[name] = cp
}

func (r *testDNSResolver) setErrors(hostErr, srvErr error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hostErr = hostErr
	r.srvErr = srvErr
}

func (r *testDNSResolver) setBlock(block, entered chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blockLookup = block
	r.inLookup = entered
}

func (r *testDNSResolver) LookupHost(ctx context.Context, host string) ([]string, error) {
	r.hostCalls.Add(1)
	r.mu.Lock()
	block := r.blockLookup
	entered := r.inLookup
	r.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hostErr != nil {
		return nil, r.hostErr
	}
	ips, ok := r.hosts[host]
	if !ok {
		return nil, errors.New("mock dns: host not found: " + host)
	}
	out := make([]string, len(ips))
	copy(out, ips)
	return out, nil
}

func (r *testDNSResolver) LookupSRV(ctx context.Context, _, _, addr string) (string, []*net.SRV, error) {
	r.srvCalls.Add(1)
	r.mu.Lock()
	block := r.blockLookup
	entered := r.inLookup
	r.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return "", nil, ctx.Err()
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.srvErr != nil {
		return "", nil, r.srvErr
	}
	recs, ok := r.srvs[addr]
	if !ok {
		return "", nil, errors.New("mock dns: srv not found: " + addr)
	}
	out := make([]*net.SRV, len(recs))
	copy(out, recs)
	return addr, out, nil
}

func TestSeedResolverStaticAndLogicalBypassDNS(t *testing.T) {
	dns := newTestDNSResolver()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sr := newSeedResolver(
		[]string{"127.0.0.1:7000", "[::1]:7001", "[fe80::1%eth0]:7002", "seed", "addr-n1", "127.0.0.1:7000"},
		dns,
		30*time.Second,
		clk,
		false,
	)

	require.False(t, sr.hasDynamicSeeds())
	want := []string{"127.0.0.1:7000", "[::1]:7001", "[fe80::1%eth0]:7002", "seed", "addr-n1"}
	require.Equal(t, want, sr.resolve(t.Context(), false))
	require.Equal(t, want, sr.resolve(t.Context(), true))
	require.Zero(t, dns.hostCalls.Load())
	require.Zero(t, dns.srvCalls.Load())
}

func TestSeedResolverMemTransportDSTSafetyAndInputHygiene(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	tr := NewMemTransport(clk)

	// Whitespace-only seeds are rejected when required.
	_, err := NewClient(ClientConfig{
		Transport: tr.Client("cli"),
		Seeds:     []string{"   ", "\t"},
		Clock:     clk,
	})
	require.Error(t, err)
	_, err = NewRemoteCoordinator(RemoteCoordinatorConfig{
		Transport: tr.Client("rc"),
		Seeds:     []string{"   "},
		Clock:     clk,
	})
	require.Error(t, err)

	// MemTransport + nil DNSResolver treats logical host:port seeds like
	// "coord-leader:9000" as static so DST tests with SimClock never hit OS DNS.
	cli, err := NewClient(ClientConfig{
		Transport: tr.Client("cli"),
		Seeds:     []string{"coord-leader:9000"},
		Clock:     clk,
	})
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()
	require.False(t, cli.seedRes.hasDynamicSeeds())
	require.Equal(t, []string{"coord-leader:9000"}, cli.seedRes.resolve(t.Context(), false))

	rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{
		Transport: tr.Client("rc"),
		Seeds:     []string{"coord-leader:9000"},
		Clock:     clk,
	})
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	require.False(t, rc.seedRes.hasDynamicSeeds())
	require.Equal(t, []string{"coord-leader:9000"}, rc.seedRes.resolve(t.Context(), false))
}

func TestSeedResolverTTLCacheCoalesceAndTransientFailure(t *testing.T) {
	dns := newTestDNSResolver()
	dns.setSRV("_ss._tcp.svc.local",
		&net.SRV{Target: "10.0.0.1", Port: 7000, Priority: 10, Weight: 10},
		&net.SRV{Target: "10.0.0.2", Port: 7000, Priority: 10, Weight: 10},
	)

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sr := newSeedResolver([]string{"srv://_ss._tcp.svc.local"}, dns, 10*time.Second, clk, false)
	require.True(t, sr.hasDynamicSeeds())

	// Concurrent initial lookups coalesce into a single DNS SRV call.
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	dns.setBlock(block, entered)

	const goroutines = 8
	results := make([][]string, goroutines)
	started := make(chan struct{}, goroutines)
	var wg sync.WaitGroup
	for i := range goroutines {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			started <- struct{}{}
			results[idx] = sr.resolve(t.Context(), false)
		}(i)
	}
	for range goroutines {
		<-started
	}
	<-entered
	// Ensure sibling goroutines have entered resolve and queued on lookupSem
	// (deterministic check via goroutine yield loop).
	for range 64 {
		runtime.Gosched()
	}
	close(block)
	wg.Wait()
	dns.setBlock(nil, nil)

	require.Equal(t, int32(1), dns.srvCalls.Load())
	for i := range goroutines {
		require.Equal(t, []string{"10.0.0.1:7000", "10.0.0.2:7000"}, results[i])
	}

	// Within TTL: served from cache without touching DNS.
	clk.Advance(5 * time.Second)
	require.Equal(t, []string{"10.0.0.1:7000", "10.0.0.2:7000"}, sr.resolve(t.Context(), false))
	require.Equal(t, int32(1), dns.srvCalls.Load())

	// Past TTL with transient DNS outage: retains last known good addresses
	// and enters short failure cooldown so non-forced callers don't hammer DNS.
	clk.Advance(6 * time.Second)
	dns.setErrors(nil, errors.New("temporary dns outage"))
	gotDuringOutage := sr.resolve(t.Context(), false)
	require.Equal(t, []string{"10.0.0.1:7000", "10.0.0.2:7000"}, gotDuringOutage)
	require.Equal(t, int32(2), dns.srvCalls.Load())

	// Non-forced call within failure cooldown returns cached addresses without hitting DNS.
	clk.Advance(200 * time.Millisecond)
	require.Equal(t, []string{"10.0.0.1:7000", "10.0.0.2:7000"}, sr.resolve(t.Context(), false))
	require.Equal(t, int32(2), dns.srvCalls.Load())

	// Force refresh bypasses cooldown and still retains cached addresses on failure.
	require.Equal(t, []string{"10.0.0.1:7000", "10.0.0.2:7000"}, sr.resolve(t.Context(), true))
	require.Equal(t, int32(3), dns.srvCalls.Load())

	// DNS recovers with rotated nodes -> picked up once cooldown elapses.
	dns.setErrors(nil, nil)
	dns.setSRV("_ss._tcp.svc.local",
		&net.SRV{Target: "10.0.1.1", Port: 7000, Priority: 10, Weight: 10},
		&net.SRV{Target: "10.0.1.2", Port: 7000, Priority: 10, Weight: 10},
	)
	clk.Advance(sr.failureCooldown() + time.Millisecond)
	require.Equal(t, []string{"10.0.1.1:7000", "10.0.1.2:7000"}, sr.resolve(t.Context(), false))
	require.Equal(t, int32(4), dns.srvCalls.Load())
}

func TestSeedResolverConcurrentForceCoalescing(t *testing.T) {
	dns := newTestDNSResolver()
	dns.setSRV("_ss._tcp.svc.local",
		&net.SRV{Target: "10.5.0.1", Port: 7000, Priority: 10, Weight: 10},
	)

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sr := newSeedResolver([]string{"srv://_ss._tcp.svc.local"}, dns, 30*time.Second, clk, false)

	// Seed initial cache.
	require.Equal(t, []string{"10.5.0.1:7000"}, sr.resolve(t.Context(), false))
	require.Equal(t, int32(1), dns.srvCalls.Load())

	// Update SRV and launch 8 concurrent force=true callers: they must coalesce
	// into a single DNS lookup via resolveGen.
	dns.setSRV("_ss._tcp.svc.local",
		&net.SRV{Target: "10.5.1.1", Port: 7000, Priority: 10, Weight: 10},
	)
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	dns.setBlock(block, entered)

	const goroutines = 8
	results := make([][]string, goroutines)
	started := make(chan struct{}, goroutines)
	var wg sync.WaitGroup
	for i := range goroutines {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			started <- struct{}{}
			results[idx] = sr.resolve(t.Context(), true)
		}(i)
	}
	for range goroutines {
		<-started
	}
	<-entered
	for range 64 {
		runtime.Gosched()
	}
	close(block)
	wg.Wait()
	dns.setBlock(nil, nil)

	require.Equal(t, int32(2), dns.srvCalls.Load(), "concurrent force=true lookups must coalesce")
	for i := range goroutines {
		require.Equal(t, []string{"10.5.1.1:7000"}, results[i])
	}

	// A subsequent sequential force=true call (even at the same SimClock instant)
	// must NOT be suppressed and must pick up the next update.
	dns.setSRV("_ss._tcp.svc.local",
		&net.SRV{Target: "10.5.2.1", Port: 7000, Priority: 10, Weight: 10},
	)
	require.Equal(t, []string{"10.5.2.1:7000"}, sr.resolve(t.Context(), true))
	require.Equal(t, int32(3), dns.srvCalls.Load())
}

func TestSeedResolverHostColdStartFailureCooldownAndRecovery(t *testing.T) {
	dns := newTestDNSResolver()
	dns.setErrors(errors.New("coredns unavailable at startup"), nil)

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sr := newSeedResolver([]string{"headless.default.svc:7000"}, dns, 30*time.Second, clk, false)

	// Cold start failure falls back to raw hostname:port and sets short cooldown (5s, NOT 30s TTL).
	require.Equal(t, []string{"headless.default.svc:7000"}, sr.resolve(t.Context(), false))
	require.Equal(t, int32(1), dns.hostCalls.Load())

	// Within cooldown: returns raw fallback without hitting DNS.
	clk.Advance(2 * time.Second)
	require.Equal(t, []string{"headless.default.svc:7000"}, sr.resolve(t.Context(), false))
	require.Equal(t, int32(1), dns.hostCalls.Load())

	// DNS recovers; after 5s cooldown (long before 30s TTL), non-forced resolve
	// retries DNS and expands all A/AAAA pod IPs.
	dns.setErrors(nil, nil)
	dns.setHost("headless.default.svc", "10.6.0.1", "10.6.0.2")
	clk.Advance(4 * time.Second) // total elapsed = 6s > 5s cooldown, << 30s TTL
	require.Equal(t, []string{"10.6.0.1:7000", "10.6.0.2:7000"}, sr.resolve(t.Context(), false))
	require.Equal(t, int32(2), dns.hostCalls.Load())
}

func TestClientDNSSRVBootstrapAndFullNodeRotationRefresh(t *testing.T) {
	ctx := t.Context()
	tr := NewMemTransport(nil)
	dns := newTestDNSResolver()

	// Initial cluster on old nodes.
	oldCoord := NewMemCoordinator(nil)
	defer oldCoord.Close()
	_, err := oldCoord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes: []NodeRow{
			{ID: "old-1", Addr: "10.0.0.1:7000", BootID: "b1", Voter: true},
			{ID: "old-2", Addr: "10.0.0.2:7000", BootID: "b2", Voter: true},
		},
	})
	require.NoError(t, err)
	oldNode1 := &Node{coord: oldCoord, clock: oldCoord.clock}
	oldNode2 := &Node{coord: oldCoord, clock: oldCoord.clock}
	tr.Register("10.0.0.1:7000", oldNode1.handleCoordinatorRPC)
	tr.Register("10.0.0.2:7000", oldNode2.handleCoordinatorRPC)

	dns.setSRV("_statestore._tcp.svc.local",
		&net.SRV{Target: "10.0.0.1", Port: 7000, Priority: 10, Weight: 10},
		&net.SRV{Target: "10.0.0.2", Port: 7000, Priority: 10, Weight: 10},
	)

	cli, err := NewClient(ClientConfig{
		Transport:      tr.Client("cli"),
		Seeds:          []string{"srv://_statestore._tcp.svc.local"},
		DNSResolver:    dns,
		SeedResolveTTL: time.Hour, // Long TTL proves forced refresh kicks in when all known nodes die.
	})
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()

	tbl, err := cli.RefreshTable(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl.Version)
	require.Equal(t, "10.0.0.1:7000", tbl.nodeAddr("old-1"))

	// Full cluster rotation: stop ALL old nodes and start replacement nodes at
	// brand-new IPs, updating only the DNS SRV record (zero client config change).
	tr.Unregister("10.0.0.1:7000")
	tr.Unregister("10.0.0.2:7000")

	newCoord := NewMemCoordinator(nil)
	defer newCoord.Close()
	_, err = newCoord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes: []NodeRow{
			{ID: "new-1", Addr: "10.0.2.1:7000", BootID: "b3", Voter: true},
			{ID: "new-2", Addr: "10.0.2.2:7000", BootID: "b4", Voter: true},
		},
	})
	require.NoError(t, err)
	drainTrue, drainFalse := true, false
	_, err = newCoord.Propose(ctx, Command{Type: CmdSetNodeDegraded, NodeID: "new-2", Drain: &drainTrue})
	require.NoError(t, err)
	_, err = newCoord.Propose(ctx, Command{Type: CmdSetNodeDegraded, NodeID: "new-2", Drain: &drainFalse})
	require.NoError(t, err)

	newNode1 := &Node{coord: newCoord, clock: newCoord.clock}
	tr.Register("10.0.2.1:7000", newNode1.handleCoordinatorRPC)
	dns.setSRV("_statestore._tcp.svc.local",
		&net.SRV{Target: "10.0.2.1", Port: 7000, Priority: 10, Weight: 10},
		&net.SRV{Target: "10.0.2.2", Port: 7000, Priority: 10, Weight: 10},
	)

	rotated, err := cli.RefreshTable(ctx)
	require.NoError(t, err)
	require.Equal(t, newCoord.Table().Version, rotated.Version)
	require.Equal(t, "10.0.2.1:7000", rotated.nodeAddr("new-1"))
}

func TestClientFetchTableSkipsStaleNodeToForcedSRV(t *testing.T) {
	ctx := t.Context()
	tr := NewMemTransport(nil)
	dns := newTestDNSResolver()

	staleTbl := &Table{
		Version: 3,
		Nodes:   map[string]NodeRow{"old": {ID: "old", Addr: "10.7.0.1:7000", Voter: true}},
		Shards:  map[uint32]ShardRow{1: {ShardID: 1, Kind: ShardKindRun, Primary: "old"}},
	}
	midTbl := &Table{
		Version: 5,
		Nodes:   map[string]NodeRow{"old": {ID: "old", Addr: "10.7.0.1:7000", Voter: true}},
		Shards:  map[uint32]ShardRow{1: {ShardID: 1, Kind: ShardKindRun, Primary: "old"}},
	}
	freshTbl := &Table{
		Version: 7,
		Nodes:   map[string]NodeRow{"new": {ID: "new", Addr: "10.7.1.1:7000", Voter: true}},
		Shards:  map[uint32]ShardRow{1: {ShardID: 1, Kind: ShardKindRun, Primary: "new"}},
	}

	tr.Register("10.7.0.1:7000", func(_ context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		b, err := EncodeGetTableResp(staleTbl, "10.7.0.1:7000", nil)
		return MsgGetTableResp, b, err
	})
	tr.Register("10.7.1.1:7000", func(_ context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		b, err := EncodeGetTableResp(freshTbl, "10.7.1.1:7000", nil)
		return MsgGetTableResp, b, err
	})

	// DNS already updated to rotated node, while client cached old IP and v5.
	dns.setSRV("_ss._tcp.svc.local",
		&net.SRV{Target: "10.7.0.1", Port: 7000, Priority: 10, Weight: 10},
	)

	cli, err := NewClient(ClientConfig{
		Transport:      tr.Client("cli"),
		Seeds:          []string{"srv://_ss._tcp.svc.local"},
		DNSResolver:    dns,
		SeedResolveTTL: time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()
	cli.storeTableIfNewer(midTbl)
	cli.setLeaderAddr("10.7.0.1:7000")
	// Populate initial DNS cache with old node.
	require.Equal(t, []string{"10.7.0.1:7000"}, cli.seedRes.resolve(ctx, false))

	// Update SRV to new node; old node still responds with stale v3.
	dns.setSRV("_ss._tcp.svc.local",
		&net.SRV{Target: "10.7.1.1", Port: 7000, Priority: 10, Weight: 10},
	)

	// RefreshTable must NOT short-circuit on stale v3; it must force DNS SRV
	// and discover v7 on 10.7.1.1:7000!
	got, err := cli.RefreshTable(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(7), got.Version)
	require.Equal(t, "10.7.1.1:7000", cli.getLeaderAddr())

	// Verify the exact same behavior in RemoteCoordinator.RefreshTable.
	dns.setSRV("_ss._tcp.svc.local",
		&net.SRV{Target: "10.7.0.1", Port: 7000, Priority: 10, Weight: 10},
	)
	rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{
		Transport:      tr.Client("rc"),
		Seeds:          []string{"srv://_ss._tcp.svc.local"},
		DNSResolver:    dns,
		SeedResolveTTL: time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	rc.storeTableIfNewer(midTbl)
	rc.setLeaderAddr("10.7.0.1:7000")
	require.Equal(t, []string{"10.7.0.1:7000"}, rc.seedRes.resolve(ctx, false))

	dns.setSRV("_ss._tcp.svc.local",
		&net.SRV{Target: "10.7.1.1", Port: 7000, Priority: 10, Weight: 10},
	)
	gotRC, err := rc.RefreshTable(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(7), gotRC.Version)
	require.Equal(t, "10.7.1.1:7000", rc.LeaderAddr())
}

func TestClientDNSHostnameHeadlessExpansion(t *testing.T) {
	ctx := t.Context()
	tr := NewMemTransport(nil)
	dns := newTestDNSResolver()

	dns.setHost("statestore.default.svc", "10.1.0.1", "10.1.0.2")

	coord := NewMemCoordinator(nil)
	defer coord.Close()
	_, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes:        []NodeRow{{ID: "pod-2", Addr: "10.1.0.2:7000", BootID: "b1", Voter: true}},
	})
	require.NoError(t, err)
	node := &Node{coord: coord, clock: coord.clock}
	tr.Register("10.1.0.2:7000", node.handleCoordinatorRPC)

	cli, err := NewClient(ClientConfig{
		Transport:   tr.Client("cli"),
		Seeds:       []string{"statestore.default.svc:7000"},
		DNSResolver: dns,
	})
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()

	tbl, err := cli.RefreshTable(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl.Version)
	require.Equal(t, "10.1.0.2:7000", tbl.nodeAddr("pod-2"))
}

func TestClientWatchDNSSRVFullNodeRotation(t *testing.T) {
	ctx := t.Context()
	tr := NewMemTransport(nil)
	dns := newTestDNSResolver()

	oldCoord := NewMemCoordinator(nil)
	defer oldCoord.Close()
	_, err := oldCoord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes:        []NodeRow{{ID: "old-1", Addr: "10.2.0.1:7000", BootID: "b1", Voter: true}},
	})
	require.NoError(t, err)
	oldNode := &Node{coord: oldCoord, clock: oldCoord.clock}
	tr.Register("10.2.0.1:7000", oldNode.handleCoordinatorRPC)

	dns.setSRV("_statestore._tcp.svc.local",
		&net.SRV{Target: "10.2.0.1", Port: 7000, Priority: 10, Weight: 10},
	)

	cli, err := NewClient(ClientConfig{
		Transport:         tr.Client("cli"),
		Seeds:             []string{"_statestore._tcp.svc.local"}, // bare RFC 2782 SRV
		DNSResolver:       dns,
		SeedResolveTTL:    time.Hour,
		BackgroundWatch:   true,
		WatchTimeout:      150 * time.Millisecond,
		WatchRetryBackoff: 20 * time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()

	require.Eventually(t, func() bool {
		tbl := cli.Table()
		return tbl != nil && tbl.Version == 1 && tbl.nodeAddr("old-1") == "10.2.0.1:7000"
	}, 3*time.Second, 10*time.Millisecond)

	// Rotate the entire cluster to a new IP and close old node.
	tr.Unregister("10.2.0.1:7000")
	oldCoord.Close()

	newCoord := NewMemCoordinator(nil)
	defer newCoord.Close()
	_, err = newCoord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes:        []NodeRow{{ID: "new-1", Addr: "10.2.1.1:7000", BootID: "b2", Voter: true}},
	})
	require.NoError(t, err)
	drainTrue, drainFalse := true, false
	_, err = newCoord.Propose(ctx, Command{Type: CmdSetNodeDegraded, NodeID: "new-1", Drain: &drainTrue})
	require.NoError(t, err)
	_, err = newCoord.Propose(ctx, Command{Type: CmdSetNodeDegraded, NodeID: "new-1", Drain: &drainFalse})
	require.NoError(t, err)

	newNode := &Node{coord: newCoord, clock: newCoord.clock}
	tr.Register("10.2.1.1:7000", newNode.handleCoordinatorRPC)
	dns.setSRV("_statestore._tcp.svc.local",
		&net.SRV{Target: "10.2.1.1", Port: 7000, Priority: 10, Weight: 10},
	)

	require.Eventually(t, func() bool {
		tbl := cli.Table()
		return tbl != nil && tbl.Version == newCoord.Table().Version && tbl.nodeAddr("new-1") == "10.2.1.1:7000"
	}, 3*time.Second, 10*time.Millisecond)
}

func TestClientWatchPartialPartitionSurvivingNonVoterRecoversViaSRV(t *testing.T) {
	ctx := t.Context()
	tr := NewMemTransport(nil)
	dns := newTestDNSResolver()

	// Initial table has 1 voter (old-v) and 1 non-voter (surviving-nv).
	oldCoord := NewMemCoordinator(nil)
	defer oldCoord.Close()
	_, err := oldCoord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes: []NodeRow{
			{ID: "old-v", Addr: "10.8.0.1:7000", BootID: "b1", Voter: true},
			{ID: "surviving-nv", Addr: "10.8.0.2:7000", BootID: "b2", Voter: false},
		},
	})
	require.NoError(t, err)
	oldVoter := &Node{coord: oldCoord, clock: oldCoord.clock}
	survivingNV := &Node{coord: oldCoord, clock: oldCoord.clock}
	tr.Register("10.8.0.1:7000", oldVoter.handleCoordinatorRPC)
	tr.Register("10.8.0.2:7000", survivingNV.handleCoordinatorRPC)

	dns.setSRV("_ss._tcp.svc.local",
		&net.SRV{Target: "10.8.0.1", Port: 7000, Priority: 10, Weight: 10},
	)

	cli, err := NewClient(ClientConfig{
		Transport:         tr.Client("cli"),
		Seeds:             []string{"srv://_ss._tcp.svc.local"},
		DNSResolver:       dns,
		SeedResolveTTL:    time.Hour,
		BackgroundWatch:   true,
		WatchTimeout:      40 * time.Millisecond,
		WatchRetryBackoff: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()

	require.Eventually(t, func() bool {
		tbl := cli.Table()
		return tbl != nil && tbl.Version == 1
	}, 2*time.Second, 5*time.Millisecond)

	// Kill old voter, but leave surviving-nv reachable and returning clean watch
	// timeouts against the stale table! Meanwhile new voters are registered in SRV.
	tr.Unregister("10.8.0.1:7000")

	newCoord := NewMemCoordinator(nil)
	defer newCoord.Close()
	_, err = newCoord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes:        []NodeRow{{ID: "new-v", Addr: "10.8.1.1:7000", BootID: "b3", Voter: true}},
	})
	require.NoError(t, err)
	drainTrue := true
	_, err = newCoord.Propose(ctx, Command{Type: CmdSetNodeDegraded, NodeID: "new-v", Drain: &drainTrue})
	require.NoError(t, err)

	newVoter := &Node{coord: newCoord, clock: newCoord.clock}
	tr.Register("10.8.1.1:7000", newVoter.handleCoordinatorRPC)
	dns.setSRV("_ss._tcp.svc.local",
		&net.SRV{Target: "10.8.1.1", Port: 7000, Priority: 10, Weight: 10},
	)

	// Even though surviving-nv keeps answering Watch cleanly, after 2 idle
	// timeouts the client forces DNS SRV refresh and discovers the new voter!
	require.Eventually(t, func() bool {
		tbl := cli.Table()
		return tbl != nil && tbl.Version == newCoord.Table().Version && tbl.nodeAddr("new-v") == "10.8.1.1:7000"
	}, 3*time.Second, 10*time.Millisecond)
}

func TestClientWatchProactiveTableUpdateZeroWastedRetries(t *testing.T) {
	ctx := t.Context()
	tr := NewMemTransport(nil)
	coord := NewMemCoordinator(nil)
	defer coord.Close()

	_, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           2,
		NumRunShards: 1,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "127.0.0.1:7101", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "127.0.0.1:7102", BootID: "b2", Voter: true},
		},
	})
	require.NoError(t, err)

	initTbl := coord.Table()
	initShard := initTbl.Shards[1]
	initialPrimary := initShard.Primary
	_, err = coord.Propose(ctx, Command{
		Type:           CmdConfirmTermBarrier,
		ShardID:        1,
		ExpectedEpoch:  initShard.Epoch,
		ExpectedTerm:   initShard.Term,
		Term:           initShard.Term,
		ProposerNodeID: initialPrimary,
		ProposerBootID: initTbl.Nodes[initialPrimary].BootID,
	})
	require.NoError(t, err)

	otherNode := "n2"
	if initialPrimary == "n2" {
		otherNode = "n1"
	}
	oldAddr := coord.Table().nodeAddr(initialPrimary)
	newAddr := coord.Table().nodeAddr(otherNode)

	coordNode := &Node{coord: coord, clock: coord.clock}
	var oldExistsCalls, newExistsCalls atomic.Int32

	makeHandler := func(addr string, existsCounter *atomic.Int32) Handler {
		return func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == MsgExists {
				existsCounter.Add(1)
				tbl := coord.Table()
				if tbl.nodeAddr(tbl.Shards[1].Primary) != addr {
					return MsgExists, EncodeBoolResp(false, &NotPrimaryError{
						ShardID:     1,
						PrimaryAddr: tbl.nodeAddr(tbl.Shards[1].Primary),
					}), nil
				}
				return MsgExists, EncodeBoolResp(true, nil), nil
			}
			return coordNode.handleCoordinatorRPC(ctx, msgID, payload)
		}
	}

	tr.Register(oldAddr, makeHandler(oldAddr, &oldExistsCalls))
	tr.Register(newAddr, makeHandler(newAddr, &newExistsCalls))

	cli, err := NewClient(ClientConfig{
		Transport:         tr.Client("cli"),
		Seeds:             []string{oldAddr, newAddr},
		BackgroundWatch:   true,
		WatchTimeout:      500 * time.Millisecond,
		WatchRetryBackoff: 20 * time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()

	initialVer := coord.Table().Version
	require.Eventually(t, func() bool {
		tbl := cli.Table()
		return tbl != nil && tbl.Version == initialVer
	}, 2*time.Second, 5*time.Millisecond)

	id := ulid.Make()
	exists, err := cli.RecordExists(ctx, id)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, int32(1), oldExistsCalls.Load())
	require.Equal(t, int32(0), newExistsCalls.Load())

	curTbl := coord.Table()
	sr := curTbl.Shards[1]
	_, err = coord.Propose(ctx, Command{
		Type:            CmdTransferPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		ProposerNodeID:  initialPrimary,
		ProposerBootID:  curTbl.Nodes[initialPrimary].BootID,
		CandidateBootID: curTbl.Nodes[otherNode].BootID,
		FromNode:        initialPrimary,
		ToNode:          otherNode,
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		tbl := cli.Table()
		return tbl != nil && tbl.Version == coord.Table().Version && tbl.Shards[1].Primary == otherNode
	}, 2*time.Second, 5*time.Millisecond)

	exists, err = cli.RecordExists(ctx, id)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, int32(1), oldExistsCalls.Load(), "old primary must receive zero wasted retry RPCs")
	require.Equal(t, int32(1), newExistsCalls.Load(), "new primary must handle the RPC on first attempt")
}

func TestClientWatchWithCoordinator(t *testing.T) {
	ctx := t.Context()
	tr := NewMemTransport(nil)
	coord := NewMemCoordinator(nil)
	defer coord.Close()

	_, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes:        []NodeRow{{ID: "n1", Addr: "127.0.0.1:7201", BootID: "b1", Voter: true}},
	})
	require.NoError(t, err)

	cli, err := NewClient(ClientConfig{
		Transport:         tr.Client("cli"),
		Coordinator:       coord,
		BackgroundWatch:   true,
		WatchRetryBackoff: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()

	require.Equal(t, uint64(1), cli.Table().Version)

	drainTrue := true
	_, err = coord.Propose(ctx, Command{Type: CmdSetNodeDegraded, NodeID: "n1", Drain: &drainTrue})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		tbl := cli.Table()
		return tbl != nil && tbl.Version == 2
	}, 2*time.Second, 5*time.Millisecond)
}

func TestClientWatchVoterRotationCleanTimeoutAndStaleLeaderGuard(t *testing.T) {
	tr := NewMemTransport(nil)

	baseTbl := &Table{
		Version: 5,
		Nodes: map[string]NodeRow{
			"v1":  {ID: "v1", Addr: "127.0.0.1:7301", BootID: "b1", Voter: true},
			"v2":  {ID: "v2", Addr: "127.0.0.1:7302", BootID: "b2", Voter: true},
			"v3":  {ID: "v3", Addr: "127.0.0.1:7303", BootID: "b3", Voter: true},
			"nv1": {ID: "nv1", Addr: "127.0.0.1:7304", BootID: "b4", Voter: false},
		},
		Shards: map[uint32]ShardRow{
			1: {ShardID: 1, Kind: ShardKindRun, Primary: "v1", Replicas: []string{"v1"}, InSync: []string{"v1"}},
		},
	}

	var (
		v1Calls, v2Calls, v3Calls, nv1Calls atomic.Int32
		handlerErrs                         atomic.Int32
	)

	const watchTimeout = 30 * time.Millisecond
	makeCleanTimeoutHandler := func(counter *atomic.Int32, leader string) Handler {
		return func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == MsgGetTableReq {
				b, err := EncodeGetTableResp(baseTbl, leader, nil)
				return MsgGetTableResp, b, err
			}
			if msgID != MsgWatchTableReq {
				handlerErrs.Add(1)
				return 0, nil, fmt.Errorf("unexpected msgID %d", msgID)
			}
			req, err := DecodeWatchTableReq(payload)
			if err != nil {
				handlerErrs.Add(1)
				return 0, nil, err
			}
			counter.Add(1)
			if req.AfterVersion < baseTbl.Version {
				b, encErr := EncodeWatchTableResp(baseTbl, leader, nil)
				return MsgWatchTableResp, b, encErr
			}
			// Simulate a genuine long-poll timeout waiting watchTimeout.
			timer := time.NewTimer(watchTimeout)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
			b, encErr := EncodeWatchTableResp(nil, leader, nil)
			return MsgWatchTableResp, b, encErr
		}
	}

	tr.Register("127.0.0.1:7301", makeCleanTimeoutHandler(&v1Calls, "127.0.0.1:7301"))
	tr.Register("127.0.0.1:7302", makeCleanTimeoutHandler(&v2Calls, "127.0.0.1:7301"))
	tr.Register("127.0.0.1:7303", makeCleanTimeoutHandler(&v3Calls, "127.0.0.1:7301"))
	tr.Register("127.0.0.1:7304", makeCleanTimeoutHandler(&nv1Calls, "127.0.0.1:7301"))

	cli, err := NewClient(ClientConfig{
		Transport:         tr.Client("cli"),
		Seeds:             []string{"127.0.0.1:7301"},
		BackgroundWatch:   true,
		WatchTimeout:      watchTimeout,
		WatchRetryBackoff: 5 * time.Second, // Huge backoff proves genuine timeouts renew immediately!
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return v1Calls.Load() >= 2 && v2Calls.Load() >= 2 && v3Calls.Load() >= 2
	}, 2*time.Second, 10*time.Millisecond)
	require.Zero(t, nv1Calls.Load(), "watch must prefer live voters over non-voters")
	require.NoError(t, cli.Close())
	require.Zero(t, handlerErrs.Load())

	// Verify stale leaderAddr guard in RefreshTable: a partitioned node
	// returning an older table version must NOT overwrite leaderAddr.
	tr2 := NewMemTransport(nil)
	staleTbl := &Table{
		Version: 3,
		Nodes:   map[string]NodeRow{"old": {ID: "old", Addr: "127.0.0.1:7310", Voter: true}},
		Shards:  map[uint32]ShardRow{1: {ShardID: 1, Kind: ShardKindRun, Primary: "old"}},
	}
	freshTbl := &Table{
		Version: 6,
		Nodes:   map[string]NodeRow{"fresh": {ID: "fresh", Addr: "127.0.0.1:7311", Voter: true}},
		Shards:  map[uint32]ShardRow{1: {ShardID: 1, Kind: ShardKindRun, Primary: "fresh"}},
	}
	tr2.Register("127.0.0.1:7310", func(_ context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		b, err := EncodeGetTableResp(staleTbl, "127.0.0.1:7310", nil)
		return MsgGetTableResp, b, err
	})
	tr2.Register("127.0.0.1:7311", func(_ context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		b, err := EncodeGetTableResp(freshTbl, "127.0.0.1:7311", nil)
		return MsgGetTableResp, b, err
	})

	cli2, err := NewClient(ClientConfig{
		Transport: tr2.Client("cli2"),
		Seeds:     []string{"127.0.0.1:7311", "127.0.0.1:7310"},
	})
	require.NoError(t, err)
	defer func() { _ = cli2.Close() }()

	got, err := cli2.RefreshTable(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(6), got.Version)
	require.Equal(t, "127.0.0.1:7311", cli2.getLeaderAddr())

	tr2.Unregister("127.0.0.1:7311")
	got, err = cli2.RefreshTable(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(6), got.Version, "cached table must not regress")
	require.Equal(t, "127.0.0.1:7311", cli2.getLeaderAddr(), "stale node must not poison leaderAddr")

	// Verify realistic stale-leader Watch timeout reply matching node.go:6426-6429:
	// a lagging voter returns (tbl: nil, leaderAddr: staleLeader, err: nil).
	// That version-less nil reply MUST NOT overwrite a known leaderAddr!
	var nilTimeoutHits atomic.Int32
	tr3 := NewMemTransport(nil)
	tr3.Register("127.0.0.1:7320", func(ctx context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		if msgID == MsgWatchTableReq {
			nilTimeoutHits.Add(1)
			timer := time.NewTimer(25 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
			b, err := EncodeWatchTableResp(nil, "127.0.0.1:7320-stale-leader", nil)
			return MsgWatchTableResp, b, err
		}
		return 0, nil, errors.New("unexpected msg")
	})
	cli3, err := NewClient(ClientConfig{
		Transport:         tr3.Client("cli3"),
		Seeds:             []string{"127.0.0.1:7320"},
		WatchTimeout:      25 * time.Millisecond,
		WatchRetryBackoff: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	cli3.storeTableIfNewer(freshTbl)
	cli3.setLeaderAddr("127.0.0.1:7311")
	cli3.startBackgroundWatch()
	require.Eventually(t, func() bool {
		return nilTimeoutHits.Load() >= 2
	}, 2*time.Second, 5*time.Millisecond)
	require.NoError(t, cli3.Close())
	require.Equal(t, uint64(6), cli3.Table().Version)
	require.Equal(t, "127.0.0.1:7311", cli3.getLeaderAddr(), "version-less Watch timeout reply must not overwrite known leaderAddr")
}

func TestClientWatchAntiSpinFastNilAndStaleReplies(t *testing.T) {
	// Misbehaving peer returns immediate (nil, "", nil) or stale (tbl v3) replies
	// without waiting for WatchTimeout. Both Client.runBackgroundWatch and
	// RemoteCoordinator.Watch must sleep backoff instead of CPU-spinning.
	for _, tc := range []struct {
		name string
		tbl  *Table
	}{
		{name: "fast_nil_reply", tbl: nil},
		{name: "stale_table_reply", tbl: &Table{Version: 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewMemTransport(nil)
			var calls atomic.Int32
			tr.Register("127.0.0.1:7350", func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
				if msgID == MsgWatchTableReq {
					calls.Add(1)
					b, err := EncodeWatchTableResp(tc.tbl, "127.0.0.1:7350", nil)
					return MsgWatchTableResp, b, err
				}
				return 0, nil, errors.New("unexpected")
			})

			cli, err := NewClient(ClientConfig{
				Transport:         tr.Client("cli"),
				Seeds:             []string{"127.0.0.1:7350"},
				WatchTimeout:      2 * time.Second,
				WatchRetryBackoff: 80 * time.Millisecond,
			})
			require.NoError(t, err)
			cli.storeTableIfNewer(&Table{
				Version: 5,
				Nodes:   map[string]NodeRow{"n1": {ID: "n1", Addr: "127.0.0.1:7350", Voter: true}},
			})
			cli.startBackgroundWatch()
			time.Sleep(180 * time.Millisecond)
			require.NoError(t, cli.Close())
			// With 80ms -> 160ms backoff over 180ms, we expect at most ~3 calls (never hundreds/thousands).
			require.LessOrEqual(t, calls.Load(), int32(4), "watch must back off instead of busy-spinning on %s", tc.name)

			// Same anti-spin check for RemoteCoordinator.Watch.
			calls.Store(0)
			rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{
				Transport:    tr.Client("rc"),
				Seeds:        []string{"127.0.0.1:7350"},
				WatchTimeout: 2 * time.Second,
				RetryBackoff: 80 * time.Millisecond,
			})
			require.NoError(t, err)
			defer func() { _ = rc.Close() }()

			wCtx, cancel := context.WithTimeout(t.Context(), 180*time.Millisecond)
			defer cancel()
			_, err = rc.Watch(wCtx, 5)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.LessOrEqual(t, calls.Load(), int32(4), "RemoteCoordinator.Watch must back off on %s", tc.name)
		})
	}
}

func TestClientAdminNotLeaderRedirectSkipsForcedDNS(t *testing.T) {
	ctx := t.Context()
	tr := NewMemTransport(nil)
	dns := newTestDNSResolver()

	dns.setSRV("_admin._tcp.svc.local",
		&net.SRV{Target: "10.10.0.1", Port: 7000, Priority: 10, Weight: 10},
	)

	// Follower redirects to leader on 10.10.0.2:7000; leader succeeds.
	tr.Register("10.10.0.1:7000", func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		return msgID, EncodeErrorResp(&NotLeaderError{LeaderAddr: "10.10.0.2:7000"}), nil
	})
	tr.Register("10.10.0.2:7000", func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		if msgID == MsgGetTableReq {
			tbl := &Table{
				Version: 1,
				Nodes: map[string]NodeRow{
					"n1": {ID: "n1", Addr: "10.10.0.1:7000", Voter: true},
					"n2": {ID: "n2", Addr: "10.10.0.2:7000", Voter: true},
				},
				Shards: map[uint32]ShardRow{1: {ShardID: 1, Kind: ShardKindRun, Primary: "n1"}},
			}
			b, err := EncodeGetTableResp(tbl, "10.10.0.2:7000", nil)
			return MsgGetTableResp, b, err
		}
		return msgID, EncodeErrorResp(nil), nil
	})

	cli, err := NewClient(ClientConfig{
		Transport:      tr.Client("cli"),
		Seeds:          []string{"srv://_admin._tcp.svc.local"},
		DNSResolver:    dns,
		SeedResolveTTL: time.Hour,
		RetryBackoff:   5 * time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()

	// Populate initial SRV cache (1 DNS call) and point leader at follower to force a redirect.
	require.Equal(t, []string{"10.10.0.1:7000"}, cli.seedRes.resolve(ctx, false))
	require.Equal(t, int32(1), dns.srvCalls.Load())
	cli.setLeaderAddr("10.10.0.1:7000")

	// DrainNode gets NotLeaderError -> follows hint on attempt 1 -> succeeds with 0 extra DNS calls!
	require.NoError(t, cli.DrainNode(ctx, "n1", true))
	require.Equal(t, int32(1), dns.srvCalls.Load(), "single-hop NotLeaderError redirect must not force unnecessary DNS")

	// Ping-pong NotLeaderError hints between two stale nodes must NOT suppress
	// forced DNS refresh; once hints repeat (or attempt >= 2), DNS resolves the new leader.
	tr.Register("10.10.0.1:7000", func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		return msgID, EncodeErrorResp(&NotLeaderError{LeaderAddr: "10.10.0.2:7000"}), nil
	})
	tr.Register("10.10.0.2:7000", func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		return msgID, EncodeErrorResp(&NotLeaderError{LeaderAddr: "10.10.0.1:7000"}), nil
	})
	tr.Register("10.10.0.3:7000", func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		if msgID == MsgGetTableReq {
			tbl := &Table{
				Version: 2,
				Nodes:   map[string]NodeRow{"n3": {ID: "n3", Addr: "10.10.0.3:7000", Voter: true}},
				Shards:  map[uint32]ShardRow{1: {ShardID: 1, Kind: ShardKindRun, Primary: "n3"}},
			}
			b, err := EncodeGetTableResp(tbl, "10.10.0.3:7000", nil)
			return MsgGetTableResp, b, err
		}
		return msgID, EncodeErrorResp(nil), nil
	})
	dns.setSRV("_admin._tcp.svc.local",
		&net.SRV{Target: "10.10.0.3", Port: 7000, Priority: 10, Weight: 10},
	)
	require.NoError(t, cli.DrainNode(ctx, "n3", false))
	require.GreaterOrEqual(t, dns.srvCalls.Load(), int32(2), "ping-pong NotLeaderError hints must trigger forced DNS refresh")
	require.Equal(t, "10.10.0.3:7000", cli.getLeaderAddr())
}

func TestClientWatchCloseIdempotentNoLeak(t *testing.T) {
	tr := NewMemTransport(nil)
	inWatch := make(chan struct{}, 1)
	watchCancelled := make(chan struct{}, 1)

	tr.Register("127.0.0.1:7401", func(ctx context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		if msgID == MsgWatchTableReq {
			select {
			case inWatch <- struct{}{}:
			default:
			}
			<-ctx.Done()
			select {
			case watchCancelled <- struct{}{}:
			default:
			}
			return 0, nil, ctx.Err()
		}
		return 0, nil, errors.New("unexpected msg")
	})

	before := runtime.NumGoroutine()

	cli, err := NewClient(ClientConfig{
		Transport:       tr.Client("cli"),
		Seeds:           []string{"127.0.0.1:7401"},
		BackgroundWatch: true,
		WatchTimeout:    30 * time.Second,
	})
	require.NoError(t, err)

	select {
	case <-inWatch:
	case <-time.After(2 * time.Second):
		t.Fatal("background watch did not start")
	}

	// Close concurrently from multiple goroutines without calling require inside goroutines.
	start := time.Now()
	const closers = 4
	errCh := make(chan error, closers)
	var wg sync.WaitGroup
	for range closers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errCh <- cli.Close()
		}()
	}
	wg.Wait()
	close(errCh)
	for closeErr := range errCh {
		require.NoError(t, closeErr)
	}
	require.Less(t, time.Since(start), 2*time.Second, "Close must unblock in-flight watch promptly")

	require.NoError(t, cli.Close())

	select {
	case <-watchCancelled:
	case <-time.After(time.Second):
		t.Fatal("in-flight watch RPC context was not cancelled on Close")
	}

	require.Eventually(t, func() bool {
		return runtime.NumGoroutine() <= before+1
	}, 2*time.Second, 10*time.Millisecond)
}

func TestClientWatchDisabledByDefaultAndLogicalSeeds(t *testing.T) {
	ctx := t.Context()
	tr := NewMemTransport(nil)
	var watchCalls atomic.Int32

	tbl := &Table{
		Version: 2,
		Nodes:   map[string]NodeRow{"n1": {ID: "n1", Addr: "seed", Voter: true}},
		Shards:  map[uint32]ShardRow{1: {ShardID: 1, Kind: ShardKindRun, Primary: "n1", Replicas: []string{"n1"}, InSync: []string{"n1"}}},
		Epochs:  []PlacementEpoch{{StartMS: 0, Shards: []WeightedShard{{ShardID: 1, Weight: 1}}}},
	}

	tr.Register("seed", func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		if msgID == MsgWatchTableReq {
			watchCalls.Add(1)
			b, err := EncodeWatchTableResp(tbl, "seed", nil)
			return MsgWatchTableResp, b, err
		}
		if msgID == MsgGetTableReq {
			b, err := EncodeGetTableResp(tbl, "seed", nil)
			return MsgGetTableResp, b, err
		}
		return MsgExists, EncodeBoolResp(true, nil), nil
	})

	cli, err := NewClient(ClientConfig{
		Transport: tr.Client("cli"),
		Seeds:     []string{"seed"},
	})
	require.NoError(t, err)

	got, err := cli.RefreshTable(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(2), got.Version)

	exists, err := cli.RecordExists(ctx, ulid.Make())
	require.NoError(t, err)
	require.True(t, exists)

	time.Sleep(50 * time.Millisecond)
	require.Zero(t, watchCalls.Load(), "BackgroundWatch must be opt-in and send zero MsgWatchTableReq by default")
	require.NoError(t, cli.Close())
}

func TestRemoteCoordinatorDNSSRVBootstrapAndVoterRotation(t *testing.T) {
	ctx := t.Context()
	tr := NewMemTransport(nil)
	dns := newTestDNSResolver()

	oldCoord := NewMemCoordinator(nil)
	defer oldCoord.Close()
	_, err := oldCoord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes:        []NodeRow{{ID: "v-old", Addr: "10.9.0.1:7000", BootID: "b1", Voter: true}},
	})
	require.NoError(t, err)
	oldNode := &Node{coord: oldCoord, clock: oldCoord.clock}
	tr.Register("10.9.0.1:7000", oldNode.handleCoordinatorRPC)

	dns.setSRV("_voters._tcp.svc.local",
		&net.SRV{Target: "10.9.0.1", Port: 7000, Priority: 10, Weight: 10},
	)

	rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{
		Transport:      tr.Client("nv-1"),
		Seeds:          []string{"srv://_voters._tcp.svc.local"},
		DNSResolver:    dns,
		SeedResolveTTL: time.Hour,
		WatchTimeout:   150 * time.Millisecond,
		RetryBackoff:   20 * time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()

	tbl, err := rc.RefreshTable(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl.Version)
	require.Equal(t, "10.9.0.1:7000", tbl.nodeAddr("v-old"))

	// Full voter rotation: stop old voter, bring up new voter at a new IP, and
	// update DNS SRV. Watch and Propose must recover seamlessly.
	tr.Unregister("10.9.0.1:7000")
	oldCoord.Close()

	newCoord := NewMemCoordinator(nil)
	defer newCoord.Close()
	_, err = newCoord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes:        []NodeRow{{ID: "v-new", Addr: "10.9.1.1:7000", BootID: "b2", Voter: true}},
	})
	require.NoError(t, err)
	drainTrue, drainFalse := true, false
	_, err = newCoord.Propose(ctx, Command{Type: CmdSetNodeDegraded, NodeID: "v-new", Drain: &drainTrue})
	require.NoError(t, err)
	_, err = newCoord.Propose(ctx, Command{Type: CmdSetNodeDegraded, NodeID: "v-new", Drain: &drainFalse})
	require.NoError(t, err)

	newNode := &Node{coord: newCoord, clock: newCoord.clock}
	tr.Register("10.9.1.1:7000", newNode.handleCoordinatorRPC)
	dns.setSRV("_voters._tcp.svc.local",
		&net.SRV{Target: "10.9.1.1", Port: 7000, Priority: 10, Weight: 10},
	)

	watchCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	watched, err := rc.Watch(watchCtx, 1)
	require.NoError(t, err)
	require.Equal(t, newCoord.Table().Version, watched.Version)
	require.Equal(t, "10.9.1.1:7000", watched.nodeAddr("v-new"))

	proposed, err := rc.Propose(ctx, Command{
		Type:   CmdSetNodeDegraded,
		NodeID: "v-new",
		Drain:  &drainTrue,
	})
	require.NoError(t, err)
	require.Equal(t, newCoord.Table().Version, proposed.Version)
	require.True(t, proposed.Nodes["v-new"].Drain)
}
