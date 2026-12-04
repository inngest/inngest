package clusternet

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

type mockDNSResolver struct {
	mu          sync.Mutex
	hosts       map[string][]string
	srvs        map[string][]*net.SRV
	hostLookups atomic.Int64
	srvLookups  atomic.Int64
}

func newMockDNSResolver() *mockDNSResolver {
	return &mockDNSResolver{
		hosts: map[string][]string{},
		srvs:  map[string][]*net.SRV{},
	}
}

func (m *mockDNSResolver) LookupHost(_ context.Context, host string) ([]string, error) {
	m.hostLookups.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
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
	recs, ok := m.srvs[key]
	if !ok {
		return "", nil, fmt.Errorf("no SRV record for %q", key)
	}
	return key, slices.Clone(recs), nil
}

func TestResolveSeedAndResolveSeeds(t *testing.T) {
	ctx := context.Background()
	res := newMockDNSResolver()
	res.hosts["cluster.default.svc"] = []string{"10.0.1.1", "2001:db8::1", "10.0.1.1"}
	res.hosts["pod-0.cluster.svc"] = []string{"10.0.2.10"}
	res.hosts["pod-1.cluster.svc"] = []string{"2001:db8::11"}
	res.srvs["_raft._tcp.cluster.local"] = []*net.SRV{
		{Target: "pod-1.cluster.svc.", Port: 7001, Priority: 10, Weight: 5},
		{Target: "pod-0.cluster.svc.", Port: 7000, Priority: 5, Weight: 10},
		{Target: "pod-fallback.cluster.svc.", Port: 7002, Priority: 20, Weight: 1},
		{Target: "10.0.2.12", Port: 7003, Priority: 30, Weight: 1},
		{Target: "ignored-zero-port.svc.", Port: 0, Priority: 1, Weight: 1},
		nil,
	}

	// Static IPv4/IPv6 bypass DNS.
	got, err := ResolveSeed(ctx, res, "10.0.0.1:7000")
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.1:7000"}, got)

	got, err = ResolveSeed(ctx, res, "[::1]:7000")
	require.NoError(t, err)
	require.Equal(t, []string{"[::1]:7000"}, got)
	require.Zero(t, res.hostLookups.Load())

	// DNS A/AAAA deduplicates and preserves port.
	got, err = ResolveSeed(ctx, res, "cluster.default.svc:7100")
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.1.1:7100", "[2001:db8::1]:7100"}, got)

	// DNS SRV formats: bare _service._proto.name, srv://, srv+.
	expectedSRV := []string{
		"10.0.2.10:7000",
		"[2001:db8::11]:7001",
		"pod-fallback.cluster.svc:7002",
		"10.0.2.12:7003",
	}
	for _, seed := range []string{
		"_raft._tcp.cluster.local",
		"srv://_raft._tcp.cluster.local",
		"srv+_raft._tcp.cluster.local",
	} {
		got, err = ResolveSeed(ctx, res, seed)
		require.NoError(t, err, seed)
		require.Equal(t, expectedSRV, got, seed)
	}

	// ResolveSeeds merges, deduplicates, and tolerates partial failures.
	got, err = ResolveSeeds(ctx, res, []string{
		"missing.invalid:7000",
		"10.0.1.1:7100",
		"cluster.default.svc:7100",
		"_raft._tcp.cluster.local",
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		"10.0.1.1:7100",
		"[2001:db8::1]:7100",
		"10.0.2.10:7000",
		"[2001:db8::11]:7001",
		"pod-fallback.cluster.svc:7002",
		"10.0.2.12:7003",
	}, got)

	// Invalid seeds and total failures return errors.
	_, err = ResolveSeed(ctx, res, "")
	require.Error(t, err)
	_, err = ResolveSeed(ctx, res, "srv://")
	require.Error(t, err)
	_, err = ResolveSeed(ctx, res, ":7000")
	require.Error(t, err)
	_, err = ResolveSeeds(ctx, res, []string{"", "no-port", "missing.invalid:7000"})
	require.Error(t, err)
}
