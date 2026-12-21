package cluster

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestNodeElasticReadyHubBudgetIntegration verifies that cluster.Node wires a
// shared ElasticReadyHubBudget across all mounted queue shards (replacing rigid
// QueueReadyHubMaxEntries / queueCount division), allowing an active shard to
// borrow idle capacity far beyond 1/N, promptly reclaiming floor capacity for
// newly active shards, and returning all credits cleanly on shard unmount.
func TestNodeElasticReadyHubBudgetIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	mt := NewMemTransport(clk)
	const addr = "127.0.0.1:19242"

	const (
		numQueueShards = 8
		totalEntries   = 1024
		rigidShare     = totalEntries / numQueueShards // 128
	)

	node, err := NewNode(NodeConfig{
		NodeID:                          "n1",
		Addr:                            addr,
		AZ:                              "az-a",
		BootID:                          "n1-boot-1",
		Voter:                           true,
		RF:                              1,
		Clock:                           clk,
		Coordinator:                     coord,
		Transport:                       mt.Client(addr),
		WALFS:                           sim.NewSimFS(sim.NewRand(7401)),
		ShardFSFactory:                  makeSimShardFSFactory(7500),
		KeyTTL:                          24 * time.Hour,
		QueueUseMemCold:                 true,
		QueueUseMemColdIndex:            true,
		QueueArenaMaxBytes:              16 << 20,
		QueueReadyHubMaxEntries:         totalEntries,
		QueueReadyHubMaxEntriesPerScope: totalEntries,
		QueueReadyHubMaxEntriesPerL1:    totalEntries,
	})
	require.NoError(t, err)
	mt.Register(addr, node.HandleRPC)
	t.Cleanup(func() { _ = node.Close() })

	queueIDs := make([]uint32, numQueueShards)
	for i := range queueIDs {
		queueIDs[i] = uint32(301 + i)
	}
	appendTermOneBarriers(t, node, queueIDs...)

	buildTable := func(version uint64, ids []uint32) *Table {
		tbl := NewTable()
		tbl.Version = version
		tbl.RF = 1
		tbl.Nodes["n1"] = NodeRow{ID: "n1", Addr: addr, BootID: "n1-boot-1", Voter: true}
		for _, id := range ids {
			tbl.Shards[id] = ShardRow{
				ShardID:          id,
				Kind:             ShardKindQueue,
				Replicas:         []string{"n1"},
				InSync:           []string{"n1"},
				Primary:          "n1",
				PrimaryBootID:    "n1-boot-1",
				Term:             1,
				MinCommittedTerm: 1,
				Epoch:            1,
			}
			tbl.QueueShardIDs = append(tbl.QueueShardIDs, id)
		}
		return tbl
	}

	require.NoError(t, node.ReconcileTable(ctx, buildTable(1, queueIDs)))

	budget := node.ReadyHubBudget()
	require.NotNil(t, budget)
	require.Equal(t, int64(totalEntries), budget.TotalEntries())
	require.Equal(t, int64(rigidShare), budget.EffectiveFloor())
	require.Equal(t, numQueueShards, budget.Stats().RegisteredHubs)

	nowMono := clk.MonoNow()
	nowMS := clk.NowMS()
	for _, qid := range queueIDs {
		rep := node.Replica(qid)
		require.NotNil(t, rep)
		rep.OnReportAckTagged(1, 1, nowMono, 30*time.Second, nowMS)
		require.True(t, rep.IsOpen())
		qs := node.QueueShard(qid)
		require.NotNil(t, qs)
		hub := qs.ReadyHub()
		require.NotNil(t, hub)
		require.Equal(t, queueengine.ReadyHubBudget(budget), hub.Budget())
		require.Equal(t, totalEntries, hub.MaxEntries(), "elastic hub must not be capped at rigid 1/N")
		queueWaitUntil(t, 5*time.Second, nil, func() bool {
			return !qs.IsFenced() && !hub.IsResyncing()
		}, "queue shard resync")
	}

	makePtr := func(tenant, fn, key uint64) stqueue.PointerKey {
		var l1, l4 [16]byte
		binary.BigEndian.PutUint64(l1[8:], tenant)
		binary.BigEndian.PutUint64(l4[8:], fn)
		return stqueue.PointerKey{
			Scope:     stqueue.ScopePath{L1: l1, L4: l4},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   key,
		}
	}

	// Drive active shard 0 with 1024 distinct ready pointers while shards 1..7
	// stay idle: active shard must borrow the full 1024 (8x rigid 128).
	hub0 := node.QueueShard(queueIDs[0]).ReadyHub()
	for k := uint64(1); k <= totalEntries; k++ {
		hub0.OnPointerReady(makePtr(1, 1, k), nowMS+int64(k), 1)
	}
	require.Equal(t, totalEntries, hub0.Len())
	require.Equal(t, int64(totalEntries), hub0.BudgetGranted())
	require.Greater(t, hub0.Len(), rigidShare*4)
	require.Zero(t, budget.Stats().FreeEntries)

	// Wake idle shard 1: reclamation must promptly return its guaranteed floor (128).
	hub1 := node.QueueShard(queueIDs[1]).ReadyHub()
	hub1.OnPointerReady(makePtr(2, 2, 1), nowMS, 1)
	require.Eventually(t, func() bool {
		return hub1.BudgetGranted() >= int64(rigidShare)
	}, 3*time.Second, time.Millisecond)
	for k := uint64(1); k <= rigidShare; k++ {
		hub1.OnPointerReady(makePtr(2, 2, k), nowMS+int64(k), 1)
	}
	require.Equal(t, rigidShare, hub1.Len())
	require.NoError(t, hub0.VerifyInvariants())
	require.NoError(t, hub1.VerifyInvariants())

	// Unmount shards 0..6 (leaving only shard 7 idle) and verify all credits
	// held by unmounted shards return cleanly to the node budget.
	require.NoError(t, node.ReconcileTable(ctx, buildTable(2, queueIDs[7:])))
	st := budget.Stats()
	require.Equal(t, 1, st.RegisteredHubs)
	require.Zero(t, st.GrantedEntries)
	require.Zero(t, st.UsedEntries)
	require.Equal(t, int64(totalEntries), st.FreeEntries)

	// Unmount the final shard and verify complete cleanup.
	require.NoError(t, node.ReconcileTable(ctx, buildTable(3, nil)))
	st = budget.Stats()
	require.Zero(t, st.RegisteredHubs)
	require.Zero(t, st.GrantedEntries)
	require.Equal(t, int64(totalEntries), st.FreeEntries)
}

// TestNodeElasticReadyHubNodeWideL1Cap verifies that cluster.Node wires
// QueueReadyHubMaxEntriesPerL1 into ElasticReadyHubBudget so a single tenant
// spread across multiple mounted queue shards cannot exceed the node-wide L1
// cap and starve other tenants.
func TestNodeElasticReadyHubNodeWideL1Cap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	mt := NewMemTransport(clk)
	const addr = "127.0.0.1:19243"

	const (
		numQueueShards  = 8
		totalEntries    = 1000
		maxEntriesPerL1 = 200
	)

	node, err := NewNode(NodeConfig{
		NodeID:                          "n1",
		Addr:                            addr,
		AZ:                              "az-a",
		BootID:                          "n1-boot-1",
		Voter:                           true,
		RF:                              1,
		Clock:                           clk,
		Coordinator:                     coord,
		Transport:                       mt.Client(addr),
		WALFS:                           sim.NewSimFS(sim.NewRand(7601)),
		ShardFSFactory:                  makeSimShardFSFactory(7700),
		KeyTTL:                          24 * time.Hour,
		QueueUseMemCold:                 true,
		QueueUseMemColdIndex:            true,
		QueueArenaMaxBytes:              16 << 20,
		QueueReadyHubMaxEntries:         totalEntries,
		QueueReadyHubMaxEntriesPerScope: maxEntriesPerL1,
		QueueReadyHubMaxEntriesPerL1:    maxEntriesPerL1,
	})
	require.NoError(t, err)
	mt.Register(addr, node.HandleRPC)
	t.Cleanup(func() { _ = node.Close() })

	queueIDs := make([]uint32, numQueueShards)
	for i := range queueIDs {
		queueIDs[i] = uint32(401 + i)
	}
	appendTermOneBarriers(t, node, queueIDs...)

	tbl := NewTable()
	tbl.Version = 1
	tbl.RF = 1
	tbl.Nodes["n1"] = NodeRow{ID: "n1", Addr: addr, BootID: "n1-boot-1", Voter: true}
	for _, id := range queueIDs {
		tbl.Shards[id] = ShardRow{
			ShardID:          id,
			Kind:             ShardKindQueue,
			Replicas:         []string{"n1"},
			InSync:           []string{"n1"},
			Primary:          "n1",
			PrimaryBootID:    "n1-boot-1",
			Term:             1,
			MinCommittedTerm: 1,
			Epoch:            1,
		}
		tbl.QueueShardIDs = append(tbl.QueueShardIDs, id)
	}
	require.NoError(t, node.ReconcileTable(ctx, tbl))

	budget := node.ReadyHubBudget()
	require.NotNil(t, budget)
	require.Equal(t, int64(maxEntriesPerL1), budget.MaxEntriesPerL1())

	nowMono := clk.MonoNow()
	nowMS := clk.NowMS()
	for _, qid := range queueIDs {
		rep := node.Replica(qid)
		rep.OnReportAckTagged(1, 1, nowMono, 30*time.Second, nowMS)
		qs := node.QueueShard(qid)
		hub := qs.ReadyHub()
		queueWaitUntil(t, 5*time.Second, nil, func() bool {
			return !qs.IsFenced() && !hub.IsResyncing()
		}, "queue shard resync")
	}

	makePtr := func(tenant, fn, key uint64) stqueue.PointerKey {
		var l1, l4 [16]byte
		binary.BigEndian.PutUint64(l1[8:], tenant)
		binary.BigEndian.PutUint64(l4[8:], fn)
		return stqueue.PointerKey{
			Scope:     stqueue.ScopePath{L1: l1, L4: l4},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   key,
		}
	}

	// Tenant 1 floods all 8 shards with 100 entries each (800 attempted).
	for i, qid := range queueIDs {
		hub := node.QueueShard(qid).ReadyHub()
		for k := uint64(1); k <= 100; k++ {
			hub.OnPointerReady(makePtr(1, uint64(i+1), k), nowMS+int64(k), 1)
		}
	}
	var totalT1 int
	for _, qid := range queueIDs {
		totalT1 += node.QueueShard(qid).ReadyHub().Len()
	}
	require.LessOrEqual(t, totalT1, maxEntriesPerL1,
		"Tenant 1 across all 8 shards must be bounded by node-wide QueueReadyHubMaxEntriesPerL1")

	// Tenant 2 on shard 7 must admit 100/100 entries cleanly.
	hubLast := node.QueueShard(queueIDs[numQueueShards-1]).ReadyHub()
	beforeLast := hubLast.Len()
	for k := uint64(1); k <= 100; k++ {
		hubLast.OnPointerReady(makePtr(2, 99, k), nowMS+int64(k), 1)
	}
	require.Equal(t, beforeLast+100, hubLast.Len())
	require.NoError(t, hubLast.VerifyInvariants())
}
