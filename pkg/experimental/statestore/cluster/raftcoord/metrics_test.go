package raftcoord

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

var (
	metricsReaderOnce sync.Once
	metricsReader     *sdkmetric.ManualReader
)

func init() {
	testMetricsReader()
}

func testMetricsReader() *sdkmetric.ManualReader {
	metricsReaderOnce.Do(func() {
		metricsReader = sdkmetric.NewManualReader()
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricsReader)))
	})
	return metricsReader
}

type metricPoint struct {
	name  string
	attrs attribute.Set
	value int64
}

func collectMetricPoints(t testing.TB, prefix string) []metricPoint {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, testMetricsReader().Collect(context.Background(), &rm))
	var out []metricPoint
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if !strings.HasPrefix(m.Name, prefix) {
				continue
			}
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					out = append(out, metricPoint{name: m.Name, attrs: p.Attributes, value: p.Value})
				}
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					out = append(out, metricPoint{name: m.Name, attrs: p.Attributes, value: p.Value})
				}
			case metricdata.Histogram[int64]:
				for _, p := range d.DataPoints {
					out = append(out, metricPoint{name: m.Name, attrs: p.Attributes, value: int64(p.Count)})
				}
			}
		}
	}
	return out
}

func sumMetric(t testing.TB, name string, tags map[string]string) int64 {
	t.Helper()
	var sum int64
	for _, p := range collectMetricPoints(t, name) {
		if p.name != name {
			continue
		}
		match := true
		for k, v := range tags {
			if got, ok := p.attrs.Value(attribute.Key(k)); !ok || got.Emit() != v {
				match = false
				break
			}
		}
		if match {
			sum += p.value
		}
	}
	return sum
}

func newMetricsTestCluster(t *testing.T, clk *testMonoClock, count int) ([]*RaftCoordinator, []*raft.InmemTransport) {
	t.Helper()
	peers := make([]Peer, count)
	transports := make([]*raft.InmemTransport, count)
	for i := range count {
		id := fmt.Sprintf("m%d", i)
		raddr := "raft-" + id
		_, tr := NewInmemTransport(raddr)
		transports[i] = tr
		peers[i] = Peer{
			ID:       id,
			RaftAddr: raddr,
			Addr:     fmt.Sprintf("10.1.0.%d:7000", i+1),
			Voter:    true,
		}
	}
	ConnectInmemTransports(transports...)

	sp := NewStaticNet(clk)
	coords := make([]*RaftCoordinator, count)
	for i, p := range peers {
		c, err := sp.Start(Config{
			ID:              p.ID,
			Addr:            p.Addr,
			RaftAddr:        p.RaftAddr,
			Peers:           peers,
			InMemory:        true,
			Clock:           clk,
			RaftTransport:   transports[i],
			TuneRaft:        fastInternalRaft,
			MetricsInterval: 50 * time.Millisecond,
		})
		require.NoError(t, err)
		coords[i] = c
	}
	t.Cleanup(func() {
		for _, c := range coords {
			_ = c.Close()
		}
	})
	return coords, transports
}

func TestLeaderGauges(t *testing.T) {
	clk := newTestMonoClock()
	coords, _ := newMetricsTestCluster(t, clk, 3)

	var lead *RaftCoordinator
	require.Eventually(t, func() bool {
		for _, c := range coords {
			if c.IsLeader() {
				lead = c
				return true
			}
		}
		return false
	}, 10*time.Second, 15*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := lead.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "m0", Addr: "10.1.0.1:7000", AZ: "az-a", BootID: "b0", Voter: true},
			{ID: "m1", Addr: "10.1.0.2:7000", AZ: "az-b", BootID: "b1", Voter: true},
			{ID: "m2", Addr: "10.1.0.3:7000", AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 3,
	})
	require.NoError(t, err)

	// During the leadership grace window, leader gauges must report zeros.
	require.Equal(t, leaderGauges{}, lead.computeLeaderGauges(clk.MonoNow()))

	// Advance past grace window and report all 3 nodes.
	clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + time.Second)
	for i := range 3 {
		_, err = lead.Report(ctx, cluster.NodeReport{
			NodeID: fmt.Sprintf("m%d", i),
			BootID: fmt.Sprintf("b%d", i),
		})
		require.NoError(t, err)
	}

	g := lead.computeLeaderGauges(clk.MonoNow())
	require.Equal(t, int64(3), g.live)
	require.Equal(t, int64(0), g.dead)
	require.Equal(t, int64(0), g.removed)
	require.Equal(t, int64(0), g.withoutPrimary)

	// Followers must always report zeros.
	for _, c := range coords {
		if c != lead {
			require.Equal(t, leaderGauges{}, c.computeLeaderGauges(clk.MonoNow()))
		}
	}

	// Expire m2's lease while renewing m0 and m1.
	clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
	for _, i := range []int{0, 1} {
		_, err = lead.Report(ctx, cluster.NodeReport{
			NodeID: fmt.Sprintf("m%d", i),
			BootID: fmt.Sprintf("b%d", i),
		})
		require.NoError(t, err)
	}
	g = lead.computeLeaderGauges(clk.MonoNow())
	require.Equal(t, int64(2), g.live)
	require.Equal(t, int64(1), g.dead)
	require.Greater(t, g.reportAgeMax, cluster.DefaultLeaseTTL)
}

func TestCoordinatorMetricsEndToEnd(t *testing.T) {
	testMetricsReader()

	const (
		prefix       = "inngest_statestore_raftcoord_"
		leaderChg    = prefix + "raft_leader_changes_total"
		raftApplies  = prefix + "raft_applies_total"
		applyDur     = prefix + "raft_apply_duration"
		proposals    = prefix + "table_proposals_total"
		commands     = prefix + "table_commands_total"
		reports      = prefix + "reports_total"
		membership   = prefix + "raft_membership_changes_total"
		raftVoters   = prefix + "raft_voters"
		tableVersion = prefix + "table_version"
	)

	beforeGained := sumMetric(t, leaderChg, map[string]string{"kind": "gained"})
	beforeInitApplied := sumMetric(t, commands, map[string]string{"kind": "init", "result": "applied"})
	beforeAppliesOK := sumMetric(t, raftApplies, map[string]string{"status": "ok"})
	beforeApplyDur := sumMetric(t, applyDur, nil)
	beforeReportsOK := sumMetric(t, reports, map[string]string{"status": "ok"})
	beforeReportsNotLeader := sumMetric(t, reports, map[string]string{"status": "not_leader"})
	beforeAddNonvoter := sumMetric(t, membership, map[string]string{"kind": "add_nonvoter", "result": "ok"})
	beforeRemove := sumMetric(t, membership, map[string]string{"kind": "remove_server", "result": "ok"})

	clk := newTestMonoClock()
	coords, transports := newMetricsTestCluster(t, clk, 3)

	var lead, follower *RaftCoordinator
	require.Eventually(t, func() bool {
		lead, follower = nil, nil
		for _, c := range coords {
			if c.IsLeader() {
				lead = c
			} else {
				follower = c
			}
		}
		return lead != nil && follower != nil
	}, 10*time.Second, 15*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Successful CmdInit proposal.
	_, err := lead.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "m0", Addr: "10.1.0.1:7000", AZ: "az-a", BootID: "b0", Voter: true},
			{ID: "m1", Addr: "10.1.0.2:7000", AZ: "az-b", BootID: "b1", Voter: true},
			{ID: "m2", Addr: "10.1.0.3:7000", AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	// Wait for every node to apply version 1.
	for _, c := range coords {
		_, watchErr := c.Watch(ctx, 0)
		require.NoError(t, watchErr)
	}

	// Proposal on follower increments not_leader.
	_, err = follower.Propose(ctx, cluster.Command{Type: cluster.CmdInit})
	require.ErrorIs(t, err, cluster.ErrNotLeader)

	// Report on leader and follower.
	_, err = lead.Report(ctx, cluster.NodeReport{NodeID: "m0", BootID: "b0"})
	require.NoError(t, err)
	_, err = follower.Report(ctx, cluster.NodeReport{NodeID: "m1", BootID: "b1"})
	require.ErrorIs(t, err, cluster.ErrNotLeader)

	// Membership add + remove.
	_, tr3 := NewInmemTransport("raft-m3")
	for _, tr := range transports {
		tr.Connect(tr3.LocalAddr(), tr3)
		tr3.Connect(tr.LocalAddr(), tr)
	}
	c3, err := New(Config{
		ID:            "m3",
		Addr:          "10.1.0.4:7000",
		RaftAddr:      "raft-m3",
		NoBootstrap:   true,
		InMemory:      true,
		Clock:         clk,
		RaftTransport: tr3,
		TuneRaft:      fastInternalRaft,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c3.Close() })

	require.NoError(t, lead.AddNonvoterWithAddr(ctx, c3.RaftID(), "raft-m3", "10.1.0.4:7000"))
	require.NoError(t, lead.RemoveServer(ctx, c3.RaftID()))

	// Flush metrics deterministically from every node.
	for _, c := range coords {
		c.FlushMetrics(ctx)
	}

	require.Greater(t, sumMetric(t, leaderChg, map[string]string{"kind": "gained"}), beforeGained)
	require.Equal(t, int64(3), sumMetric(t, commands, map[string]string{"kind": "init", "result": "applied"})-beforeInitApplied)
	require.Greater(t, sumMetric(t, raftApplies, map[string]string{"status": "ok"}), beforeAppliesOK)
	require.Greater(t, sumMetric(t, applyDur, nil), beforeApplyDur)
	require.Greater(t, sumMetric(t, proposals, map[string]string{"kind": "init", "status": "ok"}), int64(0))
	require.Greater(t, sumMetric(t, proposals, map[string]string{"kind": "init", "status": "not_leader"}), int64(0))
	require.Greater(t, sumMetric(t, reports, map[string]string{"status": "ok"}), beforeReportsOK)
	require.Greater(t, sumMetric(t, reports, map[string]string{"status": "not_leader"}), beforeReportsNotLeader)
	require.Greater(t, sumMetric(t, membership, map[string]string{"kind": "add_nonvoter", "result": "ok"}), beforeAddNonvoter)
	require.Greater(t, sumMetric(t, membership, map[string]string{"kind": "remove_server", "result": "ok"}), beforeRemove)
	require.Equal(t, int64(3), sumMetric(t, raftVoters, nil))
	require.GreaterOrEqual(t, sumMetric(t, tableVersion, nil), int64(1))

	// Enforce low-cardinality tags: only fixed keys, no node IDs or addresses.
	allowedKeys := []string{"status", "result", "kind", "role"}
	forbiddenVals := []string{"m0", "m1", "m2", "m3", "raft-", "10.1.0."}
	for _, p := range collectMetricPoints(t, prefix) {
		for _, kv := range p.attrs.ToSlice() {
			require.Contains(t, allowedKeys, string(kv.Key), "unexpected tag key on %s: %s=%s", p.name, kv.Key, kv.Value.Emit())
			for _, bad := range forbiddenVals {
				require.NotContains(t, kv.Value.Emit(), bad, "high-cardinality tag value on %s: %s=%s", p.name, kv.Key, kv.Value.Emit())
			}
		}
	}
}

func TestRoleOfAndStatusHelpers(t *testing.T) {
	roles := make([]string, 0, len(raftRoles))
	for _, s := range raftRoles {
		roles = append(roles, roleOf(s))
	}
	require.Equal(t, []string{"follower", "candidate", "leader", "shutdown"}, roles)
	require.Equal(t, "ok", resultOf(nil))
	require.Equal(t, "error", resultOf(context.Canceled))
	require.Equal(t, "ok", applyStatusOf(nil))
	require.Equal(t, "not_leader", applyStatusOf(cluster.ErrNotLeader))
	require.Equal(t, "canceled", applyStatusOf(context.DeadlineExceeded))
	require.Equal(t, "rejected", proposeStatusOf(cluster.ErrEpochMismatch))
	require.Equal(t, "ok", reportStatusOf(nil))
	require.Equal(t, "not_leader", reportStatusOf(cluster.ErrNotLeader))
}
