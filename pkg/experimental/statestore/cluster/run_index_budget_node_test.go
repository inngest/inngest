package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestRunIndexBudgetNodeSoftWatermarkRPCMetricsAndShrink(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	ensureClusterTestMeterProvider()

	// two Run shards share one 24,576 B RunIndexBudget.  each shard starts at
	// one 4,096 B page and grows to 12,288 B at 256 runs, so both shards at 256
	// runs put the budget past the 85% soft watermark.  RunMaxRuns is 512, so
	// the next growth of a shard needs 8,192 B more and is shed, not refused as full.
	const runMaxRuns = 512
	perShardEst, err := engine.EstimateInitialRunIndexBytes(256, 0, 1)
	require.NoError(t, err)
	budgetBytes := perShardEst * 2

	beforeSoftRejects, _ := clusterMetricValue(t, "inngest_statestore_run_index_soft_rejects_total", nil)
	beforeRPCRej, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{
		"shard_kind": "run",
		"reason":     "index_budget_soft_limit",
	})

	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	mt := NewMemTransport(clk)
	const (
		nodeID   = "n-budget"
		nodeAddr = "n-budget:9000"
		bootID   = "n-budget-boot-1"
	)

	_, err = coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{{
			ID:     nodeID,
			Addr:   nodeAddr,
			AZ:     "az-a",
			BootID: bootID,
			Voter:  true,
		}},
		RF:            1,
		NumRunShards:  2,
		NumIdemShards: 1,
		LeaseTTLMS:    (24 * time.Hour).Milliseconds(),
	})
	require.NoError(t, err)

	node, err := NewNode(NodeConfig{
		NodeID:              nodeID,
		Addr:                nodeAddr,
		AZ:                  "az-a",
		BootID:              bootID,
		Voter:               true,
		RF:                  1,
		InMemory:            true,
		Clock:               clk,
		Coordinator:         coord,
		Transport:           mt.Client(nodeAddr),
		KeyTTL:              24 * time.Hour,
		RunMaxRuns:          runMaxRuns,
		RunIndexSprigs:      1,
		RunArenaBytes:       4 << 20,
		RunMaintInterval:    -1,
		RunIndexBudgetBytes: budgetBytes,
		EngineOpts: []engine.Option{
			engine.WithInitialMaxRuns(16),
			engine.WithTombstoneTTL(5 * time.Second),
		},
	})
	require.NoError(t, err)
	defer func() { _ = node.Close() }()

	mt.Register(nodeAddr, node.HandleRPC)
	require.NoError(t, node.Start(ctx))

	tbl := coord.Table()
	var runShardIDs []uint32
	for _, sr := range tbl.Shards {
		if sr.Kind == ShardKindRun {
			runShardIDs = append(runShardIDs, sr.ShardID)
		}
	}
	require.Len(t, runShardIDs, 2)

	for _, sr := range tbl.Shards {
		rep := node.Replica(sr.ShardID)
		require.NotNil(t, rep)
		deadline := time.Now().Add(3 * time.Second)
		for !rep.IsOpen() && time.Now().Before(deadline) {
			_, _ = node.SendReport(ctx)
			time.Sleep(5 * time.Millisecond)
		}
		require.True(t, rep.IsOpen(), "shard %d did not open", sr.ShardID)
	}

	budget := node.RunIndexBudget()
	require.NotNil(t, budget)
	require.Equal(t, budgetBytes, budget.LimitBytes())
	initialUsed := budget.UsedBytes()
	require.Greater(t, initialUsed, int64(0))
	require.Less(t, initialUsed, budgetBytes)
	require.False(t, budget.SoftPressure())

	client, err := NewClient(ClientConfig{
		Transport:   mt.Client("client:1"),
		Coordinator: coord,
		Clock:       clk,
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	var seq uint64
	nextRunIDForShard := func(targetShard uint32) ulid.ULID {
		nowMS := uint64(clk.NowMS())
		for {
			seq++
			var id ulid.ULID
			id[0] = byte(nowMS >> 40)
			id[1] = byte(nowMS >> 32)
			id[2] = byte(nowMS >> 24)
			id[3] = byte(nowMS >> 16)
			id[4] = byte(nowMS >> 8)
			id[5] = byte(nowMS)
			id[6] = byte(seq >> 56)
			id[7] = byte(seq >> 48)
			id[8] = byte(seq >> 40)
			id[9] = byte(seq >> 32)
			id[10] = byte(seq >> 24)
			id[11] = byte(seq >> 16)
			id[12] = byte(seq >> 8)
			id[13] = byte(seq)
			id[14] = byte(targetShard)
			id[15] = byte(seq ^ 0xA5)
			sr, _, ok := tbl.RouteRun(id)
			if ok && sr.ShardID == targetShard {
				return id
			}
		}
	}

	var shard1Runs, shard2Runs []ulid.ULID

	// Grow both shards via RPC CreateRecord until the shared budget hits >= 85% soft pressure.
	for i := 0; i < 600 && !budget.SoftPressure(); i++ {
		targetShard := runShardIDs[i%2]
		runID := nextRunIDForShard(targetShard)
		_, cErr := client.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:   runID,
			Meta: statestore.RecordMeta{ID: runID, Body: []byte(`{"status":"running"}`)},
		})
		if errors.Is(cErr, engine.ErrIndexBudgetSoftLimit) {
			break
		}
		require.NoError(t, cErr)
		if targetShard == runShardIDs[0] {
			shard1Runs = append(shard1Runs, runID)
		} else {
			shard2Runs = append(shard2Runs, runID)
		}
	}
	require.True(t, budget.SoftPressure(), "expected shared budget to hit 85%% soft pressure (used=%d limit=%d)", budget.UsedBytes(), budget.LimitBytes())
	require.NotEmpty(t, shard1Runs)
	require.NotEmpty(t, shard2Runs)

	// 1. A create that fits a free slot is admitted under soft pressure.  Fill
	// shard 1 until a create needs a new index page.  The RPC must then return
	// engine.ErrIndexBudgetSoftLimit through client_codec.
	var (
		shedID  ulid.ULID
		shedErr error
	)
	for i := 0; i < runMaxRuns && shedErr == nil; i++ {
		shedID = nextRunIDForShard(runShardIDs[0])
		_, shedErr = client.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:   shedID,
			Meta: statestore.RecordMeta{ID: shedID, Body: []byte(`{"status":"shed"}`)},
		})
		if shedErr == nil {
			shard1Runs = append(shard1Runs, shedID)
		}
	}
	require.ErrorIs(t, shedErr, engine.ErrIndexBudgetSoftLimit)
	require.GreaterOrEqual(t, budget.SoftRejects(), uint64(1))

	// 2. Existing-run mutations (AppendItem / SaveStep) MUST still succeed under soft pressure!
	_, stepErr := client.AppendItem(ctx, statestore.AppendItemReq{
		ID:     shard1Runs[0],
		ItemID: "step-1",
		Data:   []byte(`{"ok":true}`),
	})
	require.NoError(t, stepErr)

	// 3. Node debug status JSON must expose budget bytes, used bytes, soft pressure, and rejects.
	st := node.Status()
	require.Equal(t, budgetBytes, st.RunIndexBudgetBytes)
	require.Equal(t, budget.UsedBytes(), st.RunIndexBudgetUsedBytes)
	require.True(t, st.RunIndexSoftPressure)
	require.GreaterOrEqual(t, st.RunIndexSoftRejects, uint64(1))
	rawJSON, err := json.Marshal(st)
	require.NoError(t, err)
	require.Contains(t, string(rawJSON), `"run_index_budget_bytes"`)
	require.Contains(t, string(rawJSON), `"run_index_budget_used_bytes"`)
	require.Contains(t, string(rawJSON), `"run_index_soft_pressure":true`)
	require.Contains(t, string(rawJSON), `"run_index_soft_rejects"`)

	// 4. FlushMetrics must export all 4 budget metrics and the soft-limit rejection reason.
	node.FlushMetrics(ctx, true)
	gotBudget, ok := clusterGaugeValue(t, "inngest_statestore_run_index_budget_bytes", nil)
	require.True(t, ok)
	require.Equal(t, budgetBytes, gotBudget)
	gotUsed, ok := clusterGaugeValue(t, "inngest_statestore_run_index_budget_used_bytes", nil)
	require.True(t, ok)
	require.Equal(t, budget.UsedBytes(), gotUsed)
	gotPress, ok := clusterGaugeValue(t, "inngest_statestore_run_index_soft_pressure", nil)
	require.True(t, ok)
	require.Equal(t, int64(1), gotPress)
	gotRejects, ok := clusterMetricValue(t, "inngest_statestore_run_index_soft_rejects_total", nil)
	require.True(t, ok)
	require.Greater(t, gotRejects, beforeSoftRejects)
	gotRPCRej, ok := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{
		"shard_kind": "run",
		"reason":     "index_budget_soft_limit",
	})
	require.True(t, ok)
	require.Greater(t, gotRPCRej, beforeRPCRej)

	// 5. DeleteRecord on all runs in shard 2 must succeed under soft pressure,
	// and after tombstone TTL elapses, expired tombstones are reclaimed and
	// ShrinkIdleSprigs returns bytes to the shared budget.
	for _, id := range shard2Runs {
		require.NoError(t, client.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id}))
	}
	clk.Advance(10 * time.Second)
	eng2 := node.Engine(runShardIDs[1])
	require.NotNil(t, eng2)
	// Trigger bounded expired-tombstone reclamation on shard 2 via public RPC
	// attempts until expired tombstones drain below the 25% shrink threshold.
	for range 40 {
		if eng2.IndexStats().Tombstones == 0 {
			break
		}
		probeID := nextRunIDForShard(runShardIDs[1])
		_, _ = client.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:   probeID,
			Meta: statestore.RecordMeta{ID: probeID, Body: []byte(`{"probe":true}`)},
		})
	}
	require.Zero(t, eng2.IndexStats().Tombstones, "expired tombstones on shard 2 should be reclaimed")
	var totalFreed int64
	for range 4 {
		s, f := eng2.ShrinkIdleSprigs()
		totalFreed += f
		if s == 0 {
			break
		}
	}
	require.Greater(t, totalFreed, int64(0), "ShrinkIdleSprigs must release off-heap bytes back to shared budget")
	require.False(t, budget.SoftPressure(), "budget should drop below 85%% soft watermark after shrink (used=%d limit=%d)", budget.UsedBytes(), budget.LimitBytes())

	// 6. After shrink, CreateRecord RPC succeeds again!
	_, okErr := client.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:   shedID,
		Meta: statestore.RecordMeta{ID: shedID, Body: []byte(`{"status":"recovered"}`)},
	})
	require.NoError(t, okErr)

	// 7. FlushMetrics(ctx, false) must zero budget live gauges cleanly on shutdown.
	node.FlushMetrics(ctx, false)
	for _, name := range []string{
		"inngest_statestore_run_index_budget_bytes",
		"inngest_statestore_run_index_budget_used_bytes",
		"inngest_statestore_run_index_soft_pressure",
	} {
		v, ok := clusterGaugeValue(t, name, nil)
		require.True(t, ok, name)
		require.Zero(t, v, name)
	}
}

func TestRunIndexBudgetNodeUncappedGrowableMode(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	estInit, err := engine.EstimateInitialRunIndexBytes(0, 0, 0)
	require.NoError(t, err)
	budgetBytes := estInit * 4

	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err = coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{{
			ID:     "n1",
			Addr:   "n1:9000",
			AZ:     "az-a",
			BootID: "n1-boot-1",
			Voter:  true,
		}},
		RF:            1,
		NumRunShards:  2,
		NumIdemShards: 1,
		LeaseTTLMS:    (24 * time.Hour).Milliseconds(),
	})
	require.NoError(t, err)

	node, err := NewNode(NodeConfig{
		NodeID:              "n1",
		Addr:                "n1:9000",
		BootID:              "n1-boot-1",
		RF:                  1,
		InMemory:            true,
		Clock:               clk,
		Coordinator:         coord,
		KeyTTL:              time.Hour,
		RunMaxRuns:          0, // uncapped per shard, governed by node budget
		RunArenaBytes:       4 << 20,
		RunMaintInterval:    -1,
		RunIndexBudgetBytes: budgetBytes,
	})
	require.NoError(t, err)
	defer func() { _ = node.Close() }()

	budget := node.RunIndexBudget()
	require.NotNil(t, budget)
	require.Equal(t, estInit*2, budget.UsedBytes(), "2 uncapped growable run shards should initially reserve 2 * EstimateInitialRunIndexBytes(0,0,0)")
	require.False(t, budget.SoftPressure())
}
