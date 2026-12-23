package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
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

func TestNodeFastWALReclaimDoesNotFlushUnrelatedKVShards(t *testing.T) {
	n, _, kvID, _ := newQueueWALBlocker(t)
	rt := n.KVShard(kvID).Runtime()
	before := rt.CheckpointLSN()
	require.Greater(t, rt.AppliedLSN(), before)
	count, err := n.reclaimSharedWALFast()
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, kvID, n.walCoord.WAL().ReclaimBlockedBy().ShardID)
	require.Equal(t, before, rt.CheckpointLSN())
}

func newQueueWALBlocker(t *testing.T) (*Node, uint32, uint32, uint32) {
	t.Helper()
	h := newStuckWALNode(t, 8221)
	n, w := h.node, h.wal()
	n.cfg.WALKeepReplayBytes = 0
	queueID, kvID, idemID := h.queues[0], h.kvs[0], h.idems[0]
	// put the term barriers in their own segment so each subsequent
	// segment depends on exactly one shard.
	require.NoError(t, w.SealActiveSegment())
	_, err := n.ReclaimSharedWAL()
	require.NoError(t, err)
	require.NoError(t, h.writeQueue(queueID))
	require.NoError(t, w.SealActiveSegment())
	require.NoError(t, h.writeKV(kvID))
	require.NoError(t, w.SealActiveSegment())
	require.NoError(t, h.writeClaim(idemID))
	require.NoError(t, w.SealActiveSegment())
	h.applyKV(0)
	_, err = n.walCoord.Reclaim(0)
	require.NoError(t, err)
	require.Equal(t, queueID, w.ReclaimBlockedBy().ShardID)
	return n, queueID, kvID, idemID
}

func TestNodeFastWALReclaimFollowsFloorAcrossStores(t *testing.T) {
	n, queueID, kvID, idemID := newQueueWALBlocker(t)
	w := n.walCoord.WAL()
	for _, id := range []uint32{queueID, kvID, idemID} {
		b := w.ReclaimBlockedBy()
		require.Equal(t, "floor", b.Reason)
		require.Equal(t, id, b.ShardID)
		sd, ok := n.ShardDebug(id)
		require.True(t, ok)
		require.Equal(t, b.SafeLSN, sd.WALCoordSafeLSN)
		count, err := n.reclaimSharedWALFast()
		require.NoError(t, err)
		require.Equal(t, 1, count)
		require.Greater(t, w.Checkpoint(id), b.MaxLSN)
	}
	require.Empty(t, w.ReclaimBlockedBy())
}

func TestNodeFastWALReclaimMixedSegmentWithPin(t *testing.T) {
	h := newStuckWALNode(t, 8222)
	n, w := h.node, h.wal()
	n.cfg.WALKeepReplayBytes = 0
	kvID, queueID := h.kvs[0], h.queues[0]
	require.NoError(t, w.SealActiveSegment())
	_, err := n.ReclaimSharedWAL()
	require.NoError(t, err)
	require.NoError(t, h.writeKV(kvID))
	require.NoError(t, h.writeQueue(queueID))
	h.applyKV(0)
	require.NoError(t, w.SealActiveSegment())
	_, err = n.walCoord.Reclaim(0)
	require.NoError(t, err)
	require.Equal(t, kvID, w.ReclaimBlockedBy().ShardID)
	n.fastReclaimResetBackoff.Store(false)
	count, err := n.reclaimSharedWALFast()
	require.NoError(t, err)
	require.Zero(t, count)
	require.True(t, n.fastReclaimResetBackoff.Load())
	b := w.ReclaimBlockedBy()
	require.Equal(t, queueID, b.ShardID)

	rt := n.QueueGroup(queueID).Runtime()
	before := rt.CheckpointLSN()
	unpin := rt.PinWAL(b.MaxLSN)
	defer unpin()
	count, err = n.reclaimSharedWALFast()
	require.NoError(t, err)
	require.Zero(t, count)
	require.Equal(t, before, rt.CheckpointLSN())
	unpin()
	n.onCatchupUnpin(queueID)
	count, err = n.reclaimSharedWALFast()
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

type observedReclaimStore struct {
	shardStore
	check func()
}

func (s observedReclaimStore) ReclaimWALContext(ctx context.Context) error {
	s.check()
	return s.shardStore.(contextReclaimableStore).ReclaimWALContext(ctx)
}

func TestNodeReclaimSharedWALReleasesBlockerBeforeNextCheckpoint(t *testing.T) {
	t.Run("full", func(t *testing.T) { checkWALBlockerFirst(t, false) })
	t.Run("fast", func(t *testing.T) { checkWALBlockerFirst(t, true) })
}

func checkWALBlockerFirst(t *testing.T, fast bool) {
	t.Helper()
	n, queueID, kvID, _ := newQueueWALBlocker(t)
	w := n.walCoord.WAL()
	require.Less(t, kvID, queueID)
	kv := n.KVShard(kvID)
	before := w.Stats().ReclaimedSegments
	// the dirty set returns KV first.  at its checkpoint the queue segment
	// must already be gone, even if the KV flush never finishes.
	observed := observedReclaimStore{shardStore: kv, check: func() {
		require.Equal(t, before+1, w.Stats().ReclaimedSegments)
		require.Equal(t, kvID, w.ReclaimBlockedBy().ShardID)
	}}
	pass := &Node{
		clock: n.clock, walCoord: n.walCoord, dirtyTrackingEnabled: true,
		replicas: map[uint32]*mountedShard{
			kvID:    {shardID: kvID, kvGroup: kv, store: observed},
			queueID: {shardID: queueID, queueGroup: n.QueueGroup(queueID)},
		},
	}
	var count int
	var err error
	if fast {
		pass.replicasSnap.Store(&pass.replicas)
		pass.walUnpinnedShards.MarkDirty(kvID)
		count, err = pass.reclaimSharedWALFast()
	} else {
		pass.reclaimDirty.MarkDirty(kvID)
		pass.reclaimDirty.MarkDirty(queueID)
		count, err = pass.ReclaimSharedWAL()
	}
	require.NoError(t, err)
	require.Equal(t, 2, count)
}

func TestNodeReclaimSharedWALFollowsMixedSegmentBlockers(t *testing.T) {
	h := newStuckWALNode(t, 8222)
	n, w := h.node, h.wal()
	n.cfg.WALKeepReplayBytes = 0
	kvID, queueID, otherID := h.kvs[0], h.queues[0], h.kvs[1]
	require.Less(t, kvID, otherID)
	require.Less(t, otherID, queueID)
	require.NoError(t, w.SealActiveSegment())
	_, err := n.ReclaimSharedWAL()
	require.NoError(t, err)
	require.NoError(t, h.writeKV(kvID))
	require.NoError(t, h.writeQueue(queueID))
	h.applyKV(0)
	require.NoError(t, w.SealActiveSegment())
	require.NoError(t, h.writeKV(otherID))
	h.applyKV(0)
	_, err = n.walCoord.Reclaim(0)
	require.NoError(t, err)
	require.Equal(t, kvID, w.ReclaimBlockedBy().ShardID)
	base := w.Stats().ReclaimedSegments
	before := w.Checkpoint(kvID)
	queue := n.QueueGroup(queueID)
	other := n.KVShard(otherID)
	checkBatch := observedReclaimStore{shardStore: queue, check: func() {
		safe, ok := n.walCoord.EffectiveSafeLSN(kvID)
		require.True(t, ok)
		require.Greater(t, safe, w.ReclaimBlockedBy().MaxLSN)
		require.Equal(t, before, w.Checkpoint(kvID))
	}}
	checkUnlink := observedReclaimStore{shardStore: other, check: func() {
		require.Greater(t, w.Stats().ReclaimedSegments, base)
	}}
	pass := &Node{
		clock: n.clock, walCoord: n.walCoord, dirtyTrackingEnabled: true,
		replicas: map[uint32]*mountedShard{
			kvID:    {shardID: kvID, kvGroup: n.KVShard(kvID)},
			otherID: {shardID: otherID, kvGroup: other, store: checkUnlink},
			queueID: {shardID: queueID, queueGroup: queue, store: checkBatch},
		},
	}
	for _, id := range []uint32{kvID, otherID, queueID} {
		pass.reclaimDirty.MarkDirty(id)
	}
	_, err = pass.ReclaimSharedWAL()
	require.NoError(t, err)
	require.Equal(t, uint64(3), pass.reclaimVisitedShards.Load())
}

type waitingReclaimStore struct {
	shardStore
	entered chan struct{}
}

func (s waitingReclaimStore) ReclaimWALContext(ctx context.Context) error {
	close(s.entered)
	return s.shardStore.(contextReclaimableStore).ReclaimWALContext(ctx)
}

func TestNodeFastWALReclaimTimeoutWaitingForSnapshot(t *testing.T) {
	n, id, _, _ := newQueueWALBlocker(t)
	q := n.QueueGroup(id)
	entered := make(chan struct{})
	pass := &Node{clock: n.clock, walCoord: n.walCoord}
	mounts := map[uint32]*mountedShard{id: {shardID: id, queueGroup: q, store: waitingReclaimStore{q, entered}}}
	pass.replicasSnap.Store(&mounts)
	done := make(chan error, 1)
	require.NoError(t, q.Runtime().WithReclaim(func() error {
		go func() { _, err := pass.reclaimSharedWALFast(); done <- err }()
		<-entered
		n.clock.(*sim.SimClock).Advance(defaultShardReclaimTimeout)
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(3 * time.Second):
			t.Fatal("reclaim kept waiting for the snapshot after its deadline")
		}
		return nil
	}))
	require.Equal(t, []uint32{id}, pass.reclaimDirty.TakeDirty(nil))
	require.Equal(t, id, n.walCoord.WAL().ReclaimBlockedBy().ShardID)
}

type checkpointOnlyStore struct {
	shardStore
	coord *wal.NodeWALCoordinator
	id    uint32
}

func (s checkpointOnlyStore) ReclaimWALContext(context.Context) error {
	s.coord.UpdateCheckpoint(s.id, 2)
	return nil
}

func newWALCheckpointPass(t *testing.T, shards uint32, separate bool) (*Node, *sim.SimFS) {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	fs := sim.NewSimFS(sim.NewRand(42))
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = coord.Close() })
	n := &Node{clock: clk, walCoord: coord, replicas: make(map[uint32]*mountedShard)}
	for id := uint32(1); id <= shards; id++ {
		coord.RegisterShard(id)
		_, err := w.Append(wal.Record{ShardID: id, Type: wal.RecKVOp, Term: 1})
		require.NoError(t, err)
		if separate || id == shards {
			require.NoError(t, w.SealActiveSegment())
		}
		n.replicas[id] = &mountedShard{shardID: id, store: checkpointOnlyStore{coord: coord, id: id}}
	}
	_, err = coord.Reclaim(0)
	require.NoError(t, err)
	require.Equal(t, uint32(1), w.ReclaimBlockedBy().ShardID)
	return n, fs
}

func TestNodeReclaimSharedWALBatchesCheckpointSyncs(t *testing.T) {
	const shards = 64
	n, fs := newWALCheckpointPass(t, shards, true)
	before := fs.Stats()
	count, err := n.ReclaimSharedWAL()
	require.NoError(t, err)
	require.Equal(t, shards, count)
	after := fs.Stats()
	require.LessOrEqual(t, int(after.FdatasyncCount-before.FdatasyncCount), 2)
	// WAL reclaim calls SyncDir once per unlinked segment to prevent POSIX
	// unlink reordering gaps, plus <= 4 directory syncs for the batched wal.ckpt writes.
	require.LessOrEqual(t, int(after.SyncDirCount-before.SyncDirCount), shards+4)
}

func TestNodeReclaimSharedWALCheckpointSyncFault(t *testing.T) {
	n, fs := newWALCheckpointPass(t, 2, true)
	w := n.walCoord.WAL()
	before := w.Stats().SealedSegments
	fs.InjectSyncError(errors.New("checkpoint sync failed"), 1)
	count, err := n.ReclaimSharedWAL()
	require.Error(t, err)
	require.Zero(t, count)
	require.True(t, w.Halted())
	require.Equal(t, before, w.Stats().SealedSegments)
}

func TestNodeReclaimSharedWALSkipsSupersededSpans(t *testing.T) {
	for _, op := range []string{"reset", "truncate"} {
		t.Run(op, func(t *testing.T) {
			n, _ := newWALCheckpointPass(t, 2, false)
			w := n.walCoord.WAL()
			if op == "reset" {
				require.NoError(t, w.AppendShardReset(2, 2, 0, 0))
				n.walCoord.ResetShardCheckpoint(2, 0)
			} else {
				require.NoError(t, w.AppendShardTruncate(2, 0, 0, 0))
			}
			second := n.replicas[2]
			second.store = observedReclaimStore{shardStore: second.store, check: func() {
				require.EqualValues(t, 1, w.Stats().ReclaimedSegments)
			}}
			count, err := n.ReclaimSharedWAL()
			require.NoError(t, err)
			require.Equal(t, 1, count)
		})
	}
}
