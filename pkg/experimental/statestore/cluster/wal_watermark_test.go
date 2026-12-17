package cluster

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func newSingleRunShardNodeForWatermarkTest(
	t *testing.T,
	clk *sim.SimClock,
	walFS *sim.SimFS,
	cfgOverride func(*NodeConfig),
) (*Node, uint32) {
	t.Helper()
	ctx := context.Background()
	coord := NewMemCoordinator(clk)
	mt := NewMemTransport(clk)
	const addr = "127.0.0.1:19401"

	_, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{
			ID:            "n1",
			Addr:          addr,
			AZ:            "az-a",
			BootID:        "n1-boot-1",
			Voter:         true,
			FormatVersion: CurrentFormatVersion,
		},
	})
	require.NoError(t, err)

	tbl, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		LeaseTTLMS:   30_000,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	require.Len(t, tbl.RunShardIDs, 1)
	runSID := tbl.RunShardIDs[0]

	cfg := NodeConfig{
		NodeID:           "n1",
		Addr:             addr,
		AZ:               "az-a",
		BootID:           "n1-boot-1",
		Voter:            true,
		RF:               1,
		Clock:            clk,
		Coordinator:      coord,
		Transport:        mt.Client(addr),
		WALFS:            walFS,
		ShardFSFactory:   makeSimShardFSFactory(8200),
		WALSegmentBytes:  32 << 10,
		DisableLZ4WAL:    true,
		ReportInterval:   10 * time.Second,
		KeyTTL:           24 * time.Hour,
		RunArenaBytes:    8 << 20,
		RunMaxRuns:       2048,
		RunIndexSprigs:   4,
		RunFlushAge:      10 * time.Minute,
		RunMaintInterval: 10 * time.Minute,
	}
	if cfgOverride != nil {
		cfgOverride(&cfg)
	}

	node, err := NewNode(cfg)
	require.NoError(t, err)
	mt.Register(addr, node.HandleRPC)
	t.Cleanup(func() { _ = node.Close() })

	require.NoError(t, node.Start(ctx))
	require.Eventually(t, func() bool {
		rep := node.Replica(runSID)
		return rep != nil && rep.IsOpen()
	}, 5*time.Second, 5*time.Millisecond, "run primary must open")
	return node, runSID
}

// TestNodeAutoDerivedWALSoftWatermark verifies that walSoftWatermarkBytes
// auto-derives from live WAL volume geometry without operator flags, tightens
// as free space shrinks, caps at DefaultWALSoftWatermarkMaxBytes, and updates
// mounted Run shards while respecting explicit WithWALCheckpointBudget overrides.
func TestNodeAutoDerivedWALSoftWatermark(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 16, 20, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(8201))

	node, runSID := newSingleRunShardNodeForWatermarkTest(t, clk, walFS, func(cfg *NodeConfig) {
		cfg.WALSegmentBytes = 64 << 20
	})
	eng := node.Engine(runSID)
	require.NotNil(t, eng)
	require.False(t, eng.HasCustomWALCheckpointBudget())

	// Unprobed SimFS falls back to engine default (>= 2*WALSegmentBytes = 128 MiB).
	require.Equal(t, engine.DefaultWALCheckpointBudget, node.walSoftWatermarkBytes())

	const GiB = uint64(1 << 30)
	cases := []struct {
		name  string
		total uint64
		free  uint64
		want  int64
	}{
		{"1TiB_plenty_free", 1024 * GiB, 900 * GiB, DefaultWALSoftWatermarkMaxBytes},
		{"100GiB_80GiB_free", 100 * GiB, 80 * GiB, DefaultWALSoftWatermarkMaxBytes},
		{"100GiB_16GiB_free", 100 * GiB, 16 * GiB, 1 << 30},     // half of 2 GiB stuckFenceCap
		{"100GiB_4GiB_free", 100 * GiB, 4 * GiB, 512 << 20},     // free/8 = 512 MiB
		{"100GiB_1GiB_free", 100 * GiB, 1 * GiB, 128 << 20},     // minFloor = 128 MiB
		{"100GiB_0_free", 100 * GiB, 0, 128 << 20},              // minFloor = 128 MiB (never disables)
		{"4GiB_3GiB_free", 4 * GiB, 3 * GiB, int64(4*GiB) / 20}, // 5% of 4 GiB = ~204.8 MiB
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node.walCoord.UpdateDiskSpace(tc.free, tc.total)
			got := node.walSoftWatermarkBytes()
			require.Equal(t, tc.want, got)
			node.syncRunWALBudgets()
			require.Equal(t, tc.want, eng.WALCheckpointBudget())
		})
	}

	// WALKeepReplayBytes must never be undercut by low free space or by
	// DefaultWALSoftWatermarkMaxBytes.
	t.Run("keep_replay_floor_preserved", func(t *testing.T) {
		clkK := sim.NewSimClock(time.Date(2026, 12, 16, 16, 22, 0, 0, time.UTC))
		walFSK := sim.NewSimFS(sim.NewRand(8210))
		nodeK, _ := newSingleRunShardNodeForWatermarkTest(t, clkK, walFSK, func(cfg *NodeConfig) {
			cfg.WALSegmentBytes = 64 << 20
			cfg.WALKeepReplayBytes = 2 << 30
		})
		nodeK.walCoord.UpdateDiskSpace(8*GiB, 100*GiB)
		wantFloor := int64(2<<30 + 128<<20)
		require.Equal(t, wantFloor, nodeK.walSoftWatermarkBytes())
		require.Equal(t, wantFloor, nodeK.walFastReclaimThresholdBytes())
	})

	// Tiny volume (< 128 MiB) scales down below total disk capacity instead of
	// returning a 128 MiB floor larger than the volume itself.
	t.Run("tiny_volume_scales_below_capacity", func(t *testing.T) {
		clkT := sim.NewSimClock(time.Date(2026, 12, 16, 16, 23, 0, 0, time.UTC))
		walFST := sim.NewSimFS(sim.NewRand(8211))
		nodeT, _ := newSingleRunShardNodeForWatermarkTest(t, clkT, walFST, func(cfg *NodeConfig) {
			cfg.WALSegmentBytes = 1 << 20
		})
		nodeT.walCoord.UpdateDiskSpace(80<<20, 100<<20)
		require.Equal(t, int64(5<<20), nodeT.walSoftWatermarkBytes())
	})

	// Direct NodeConfig without disk admission enabled still auto-discovers
	// WAL volume geometry from WAL.DiskSpace() without flipping DiskFull.
	t.Run("auto_discovery_without_disk_admission", func(t *testing.T) {
		clkA := sim.NewSimClock(time.Date(2026, 12, 16, 16, 24, 0, 0, time.UTC))
		walFSA := sim.NewSimFS(sim.NewRand(8212))
		walFSA.SetCapacityLimit(100 << 30) // 100 GiB simulated volume
		nodeA, runSIDA := newSingleRunShardNodeForWatermarkTest(t, clkA, walFSA, func(cfg *NodeConfig) {
			cfg.WALSegmentBytes = 64 << 20
			// Disk admission intentionally disabled (MinFreeDiskBytes == 0, DiskRejectUsedPct == 0).
		})
		require.Equal(t, DefaultWALSoftWatermarkMaxBytes, nodeA.walSoftWatermarkBytes())
		require.Equal(t, DefaultWALSoftWatermarkMaxBytes, nodeA.Engine(runSIDA).WALCheckpointBudget())
		require.False(t, nodeA.WALCoordinator().DiskFull())
	})

	// Explicit WithWALCheckpointBudget via EngineOpts must NOT be overwritten
	// by dynamic syncRunWALBudgets.
	clk2 := sim.NewSimClock(time.Date(2026, 12, 16, 16, 25, 0, 0, time.UTC))
	walFS2 := sim.NewSimFS(sim.NewRand(8202))
	const customBudget = int64(256 << 10)
	node2, runSID2 := newSingleRunShardNodeForWatermarkTest(t, clk2, walFS2, func(cfg *NodeConfig) {
		cfg.EngineOpts = []engine.Option{engine.WithWALCheckpointBudget(customBudget)}
	})
	eng2 := node2.Engine(runSID2)
	require.True(t, eng2.HasCustomWALCheckpointBudget())
	require.Equal(t, customBudget, eng2.WALCheckpointBudget())
	node2.walCoord.UpdateDiskSpace(900*GiB, 1024*GiB)
	node2.syncRunWALBudgets()
	require.Equal(t, customBudget, eng2.WALCheckpointBudget(), "explicit WithWALCheckpointBudget must be preserved")
}

// TestNodeFastWALReclaimAndBlockerKick verifies that when shared WAL bytes
// cross the soft watermark while a primary Run shard is waiting on a long
// RunFlushAge + RunMaintInterval, ReclaimSharedWAL kicks the blocking Run
// shard, which eagerly flushes, advances CheckpointLSN, wakes walReclaimLoop,
// and reclaims obsolete sealed segments without waiting 30s or RunFlushAge.
func TestNodeFastWALReclaimAndBlockerKick(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 16, 30, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(8203))

	const segBytes = 32 << 10
	const softWatermark = 96 << 10
	node, runSID := newSingleRunShardNodeForWatermarkTest(t, clk, walFS, func(cfg *NodeConfig) {
		cfg.WALSegmentBytes = segBytes
		cfg.WALSoftWatermarkBytes = softWatermark
		cfg.RunFlushAge = 10 * time.Minute
		cfg.RunMaintInterval = 10 * time.Minute
	})
	eng := node.Engine(runSID)
	require.NotNil(t, eng)
	require.Equal(t, int64(softWatermark), eng.WALCheckpointBudget())

	// Write enough hot runs to create several sealed WAL segments above the
	// soft watermark. Neither RunFlushAge (10m) nor RunMaintInterval (10m) nor
	// defaultWALReclaimInterval (30s) has elapsed on SimClock!
	blob := bytes.Repeat([]byte("w"), 4096)
	for i := 0; i < 64; i++ {
		id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(i), bytes.NewReader([]byte(fmt.Sprintf("wm-%013d", i))))
		_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"x":1}`)},
			Events: [][]byte{blob},
		})
		require.NoError(t, err)
	}
	w := node.WALCoordinator().WAL()
	require.NoError(t, w.SealActiveSegment())

	wstBefore := w.Stats()
	require.Greater(t, wstBefore.CurrentDiskBytes, int64(softWatermark))
	require.GreaterOrEqual(t, wstBefore.SealedSegments, 3)
	ckptBefore := eng.Runtime().CheckpointLSN()
	require.Less(t, ckptBefore, eng.Runtime().DurableLSN())

	// One ReclaimSharedWAL pass sees WAL > softWatermark and kicks the blocking
	// Run shard's walBudgetKick; the shard flushes, advances CheckpointLSN, and
	// wakes walReclaimLoop to unlink sealed segments immediately (SimClock
	// stays frozen at t=0!).
	_, err := node.ReclaimSharedWAL()
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		wst := w.Stats()
		return eng.Runtime().CheckpointLSN() > ckptBefore && wst.ReclaimedSegments > 0 && wst.CurrentDiskBytes <= int64(softWatermark)+segBytes
	}, 5*time.Second, 10*time.Millisecond, "expected blocker kick + fast reclaim wake to bound WAL without waiting 30s or RunFlushAge")
}

// TestNodeCatchupUnpinWakesWALReclaim verifies that releasing a primary catchup
// snapshot pin invokes OnCatchupUnpin and immediately wakes walReclaimLoop to
// unlink newly unpinned sealed WAL segments without waiting 30s.
func TestNodeCatchupUnpinWakesWALReclaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 16, 35, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(8204))

	const segBytes = 32 << 10
	node, runSID := newSingleRunShardNodeForWatermarkTest(t, clk, walFS, func(cfg *NodeConfig) {
		cfg.WALSegmentBytes = segBytes
		cfg.WALSoftWatermarkBytes = 128 << 10
		cfg.RunFlushAge = 10 * time.Minute
		cfg.RunMaintInterval = -1 // isolate pin/unpin reclaim wakeup
	})
	eng := node.Engine(runSID)
	rep := node.Replica(runSID)
	require.NotNil(t, eng)
	require.NotNil(t, rep)

	blob := bytes.Repeat([]byte("p"), 4096)
	for i := 0; i < 40; i++ {
		id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(i), bytes.NewReader([]byte(fmt.Sprintf("pin-%012d", i))))
		_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"p":1}`)},
			Events: [][]byte{blob},
		})
		require.NoError(t, err)
	}
	w := node.WALCoordinator().WAL()
	require.NoError(t, w.SealActiveSegment())
	require.GreaterOrEqual(t, w.Stats().SealedSegments, 2)

	// Start a catchup session (pins snapshot + WAL at snapLSN+1).
	resp := rep.HandleCatchupStart(ctx, CatchupStartReqMsg{
		ShardID:           runSID,
		FollowerID:        "n2",
		FollowerAddr:      "127.0.0.1:19402",
		Term:              rep.BuildReport().Term,
		NeedsFullSnapshot: true,
		SkipLiveStream:    true,
	})
	require.True(t, resp.OK, "HandleCatchupStart failed: %s", resp.ErrMsg)
	require.Greater(t, eng.Runtime().MinActivePinLSN(), uint64(0))

	// Write more records after the pin, flush them directly to cold (without
	// advancing SimClock past the 30s catchup watchdog), and seal so WAL would
	// be fully reclaimable except for the active catchup pin.
	for i := 40; i < 80; i++ {
		id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(i), bytes.NewReader([]byte(fmt.Sprintf("pin-%012d", i))))
		_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"p":2}`)},
			Events: [][]byte{blob},
		})
		require.NoError(t, err)
		require.NoError(t, eng.FlushRun(id))
	}
	require.NoError(t, w.SealActiveSegment())
	_, err := node.ReclaimSharedWAL()
	require.NoError(t, err)
	require.Greater(t, eng.Runtime().MinActivePinLSN(), uint64(0), "catchup pin must still be active")
	reclaimedWhilePinned := w.Stats().ReclaimedSegments
	sealedWhilePinned := w.Stats().SealedSegments
	require.GreaterOrEqual(t, sealedWhilePinned, 2, "catchup pin must keep post-snap sealed segments pinned")

	// Abort/finish the catchup session: OnCatchupUnpin must immediately wake
	// walReclaimLoop without advancing SimClock another 30s.
	doneResp := rep.HandleCatchupDone(CatchupDoneReqMsg{
		ShardID:   runSID,
		SessionID: resp.SessionID,
		Abort:     true,
	})
	require.True(t, doneResp.OK)
	require.Zero(t, eng.Runtime().MinActivePinLSN())

	require.Eventually(t, func() bool {
		return w.Stats().ReclaimedSegments > reclaimedWhilePinned && w.Stats().SealedSegments < sealedWhilePinned
	}, 5*time.Second, 10*time.Millisecond, "OnCatchupUnpin must wake walReclaimLoop immediately to reclaim unpinned segments")
}

// TestNodeFastWALReclaimDoesNotFlushUnrelatedKVShards verifies that
// reclaimSharedWALFast unlinks WAL segments and kicks Run blockers without
// invoking ReclaimWALContext (Pebble/cold flush) on unrelated dirty KV shards.
func TestNodeFastWALReclaimDoesNotFlushUnrelatedKVShards(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 16, 55, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(8220))

	node, client, _, _, runSID, _, kvSID, _ := newFourEngineNode(
		t, ctx, clk, walFS, 0, 0, 0, 0, 500*time.Millisecond,
	)

	// Write a KV record so the KV shard is dirty and has uncheckpointed state.
	kvShard := node.KVShard(kvSID)
	require.NotNil(t, kvShard)
	kvKey, err := kvstore.NewKey([32]byte{1}, kvstore.KindValue, "fast-reclaim", "k1")
	require.NoError(t, err)
	_, err = client.KVSet(ctx, kvstore.SetReq{
		Key:   kvKey,
		Value: []byte("val"),
		TTL:   time.Hour,
	})
	require.NoError(t, err)
	kvCkptBefore := kvShard.Runtime().CheckpointLSN()

	// Write hot Run records and seal WAL so WAL exceeds fast reclaim threshold.
	eng := node.Engine(runSID)
	require.NotNil(t, eng)
	blob := bytes.Repeat([]byte("r"), 4096)
	for i := 0; i < 40; i++ {
		id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(i), bytes.NewReader([]byte(fmt.Sprintf("kvno-%011d", i))))
		_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"r":1}`)},
			Events: [][]byte{blob},
		})
		require.NoError(t, err)
	}
	require.NoError(t, node.WALCoordinator().WAL().SealActiveSegment())

	// reclaimSharedWALFast must NOT flush the unrelated dirty KV shard.
	_, err = node.reclaimSharedWALFast()
	require.NoError(t, err)
	require.Equal(t, kvCkptBefore, kvShard.Runtime().CheckpointLSN(),
		"reclaimSharedWALFast must not flush unrelated KV shards")
}
