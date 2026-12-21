package cluster

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func makeSimShardFSFactory(seed uint64) ShardFSFactory {
	var seq atomic.Uint64
	return func(shardID uint32, _ ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
		s := seq.Add(1)
		base := seed + uint64(shardID)*100 + s*10
		return sim.NewSimFS(sim.NewRand(base + 1)),
			sim.NewSimFS(sim.NewRand(base + 2)),
			sim.NewSimFS(sim.NewRand(base + 3)),
			nil
	}
}

func TestNodePebbleCompactionOptions(t *testing.T) {
	const rate = 32 << 20
	dir := t.TempDir()
	n, err := NewNode(NodeConfig{
		NodeID:                       "n1",
		DataDir:                      dir,
		KeyTTL:                       time.Hour,
		PebbleTargetByteDeletionRate: rate,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, n.Close()) })
	require.Equal(t, DefaultPebbleMaxConcurrentCompactions, n.cfg.PebbleMaxConcurrentCompactions)
	rows := []ShardRow{
		{ShardID: 1, Kind: ShardKindIdem},
		{ShardID: 2, Kind: ShardKindKV},
		{ShardID: 3, Kind: ShardKindQueue},
	}
	_, errs, _ := n.mountShardsParallel(rows)
	for _, row := range rows {
		require.NoError(t, errs[row.ShardID])
	}
	// 1 Idem DB + DefaultKVNumDBs (4) KV pool DBs + 1 Queue ColdIndex DB = 6.
	require.Equal(t, 2+pebblepool.DefaultKVNumDBs, n.pebbleCompactions.Stats().RegisteredDBs)
	paths := []string{"shard-1/idem", "shard-3/queue-idx"}
	for i := range pebblepool.DefaultKVNumDBs {
		paths = append(paths, fmt.Sprintf("kvpool/db-%d", i))
	}
	for _, path := range paths {
		files, err := filepath.Glob(filepath.Join(dir, path, "OPTIONS-*"))
		require.NoError(t, err)
		require.NotEmpty(t, files, path)
		data, err := os.ReadFile(files[len(files)-1])
		require.NoError(t, err)
		require.Contains(t, string(data), fmt.Sprintf("\n  min_deletion_rate=%d\n", rate), path)
		require.Contains(t, string(data), fmt.Sprintf("\n  bytes_per_sync=%d\n", 512<<10), path)
	}
}

func TestMountTimeIdemPebbleCacheValidation(t *testing.T) {
	require.Equal(t, int64(128<<20), DefaultIdemPebbleCacheBytes,
		"default Idem Pebble cache must cover 4 default Idem shards * 2 * 8 MiB + 64 MiB block cache")
	require.NoError(t, ValidateIdemPebbleCacheBudget(
		DefaultIdemPebbleCacheBytes,
		DefaultMinIdemBlockCacheBytes,
		4,
		DefaultIdemPebbleMemTableBytes,
	))

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	ctx := context.Background()

	_, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{
			ID:            "n1",
			Addr:          "127.0.0.1:19001",
			AZ:            "az-a",
			BootID:        "n1-boot-1",
			Voter:         true,
			FormatVersion: CurrentFormatVersion,
		},
	})
	require.NoError(t, err)

	// 64 MiB cache with 32 MiB min block cache and 8 MiB memtables fits 2 Idem
	// replicas (2 * 2 * 8 + 32 = 64 MiB), and rejects the 3rd (80 MiB > 64 MiB).
	node, err := NewNode(NodeConfig{
		NodeID:                  "n1",
		Addr:                    "127.0.0.1:19001",
		AZ:                      "az-a",
		BootID:                  "n1-boot-1",
		Voter:                   true,
		RF:                      1,
		Clock:                   clk,
		Coordinator:             coord,
		WALFS:                   sim.NewSimFS(sim.NewRand(6001)),
		IdemPebbleFS:            vfs.NewMem(),
		IdemPebbleCacheBytes:    64 << 20,
		IdemMinBlockCacheBytes:  32 << 20,
		IdemPebbleMemTableBytes: 8 << 20,
		KeyTTL:                  24 * time.Hour,
		MountConcurrency:        2,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })

	tbl, err := coord.Propose(ctx, Command{
		Type:          CmdInit,
		RF:            1,
		NumIdemShards: 3,
	})
	require.NoError(t, err)
	require.Len(t, tbl.IdemShardIDs, 3)

	err = node.ReconcileTable(ctx, tbl)
	require.ErrorIs(t, err, statestore.ErrInvalidArg)
	require.ErrorContains(t, err, "shared pebble idem cache")

	// First 2 Idem shards mounted cleanly in deterministic ShardID order; 3rd rejected.
	require.NotNil(t, node.IdemStore(tbl.IdemShardIDs[0]))
	require.NotNil(t, node.IdemStore(tbl.IdemShardIDs[1]))
	require.Nil(t, node.IdemStore(tbl.IdemShardIDs[2]))
}

func TestNodeConfigBudgetAndDiskValidation(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	baseCfg := func() NodeConfig {
		return NodeConfig{
			NodeID:   "n1",
			InMemory: true,
			Clock:    clk,
			KeyTTL:   time.Hour,
		}
	}

	for _, tc := range []struct {
		name   string
		mutate func(*NodeConfig)
		substr string
	}{
		{name: "negative_compactions", mutate: func(c *NodeConfig) { c.PebbleMaxConcurrentCompactions = -1 }, substr: "PebbleMaxConcurrentCompactions"},
		{name: "negative_deletion_rate", mutate: func(c *NodeConfig) { c.PebbleTargetByteDeletionRate = -1 }, substr: "PebbleTargetByteDeletionRate"},
		{name: "negative_node_mem", mutate: func(c *NodeConfig) { c.NodeMemoryTotalBytes = -1 }, substr: "NodeMemoryTotalBytes"},
		{name: "negative_run_arena_budget", mutate: func(c *NodeConfig) { c.NodeRunArenaBudgetBytes = -1 }, substr: "NodeRunArenaBudgetBytes"},
		{name: "negative_queue_arena_budget", mutate: func(c *NodeConfig) { c.NodeQueueArenaBudgetBytes = -1 }, substr: "NodeQueueArenaBudgetBytes"},
		{name: "negative_queue_finalize_budget", mutate: func(c *NodeConfig) { c.NodeQueueFinalizeBudgetBytes = -1 }, substr: "NodeQueueFinalizeBudgetBytes"},
		{name: "negative_tail_budget", mutate: func(c *NodeConfig) { c.NodeTailBudgetBytes = -1 }, substr: "NodeTailBudgetBytes"},
		{name: "negative_staging_budget", mutate: func(c *NodeConfig) { c.NodeStagingBudgetBytes = -1 }, substr: "NodeStagingBudgetBytes"},
		{name: "negative_idem_memtable", mutate: func(c *NodeConfig) { c.IdemPebbleMemTableBytes = -1 }, substr: "IdemPebbleMemTableBytes"},
		{name: "negative_idem_min_block", mutate: func(c *NodeConfig) { c.IdemMinBlockCacheBytes = -1 }, substr: "IdemMinBlockCacheBytes"},
		{name: "invalid_disk_reject_1", mutate: func(c *NodeConfig) { c.DiskRejectUsedPct = 1 }, substr: "DiskRejectUsedPct"},
		{name: "invalid_disk_reject_100", mutate: func(c *NodeConfig) { c.DiskRejectUsedPct = 100 }, substr: "DiskRejectUsedPct"},
		{name: "invalid_disk_recover_ge_reject", mutate: func(c *NodeConfig) { c.DiskRejectUsedPct = 85; c.DiskRecoverUsedPct = 85 }, substr: "DiskRecoverUsedPct"},
		{name: "negative_disk_probe_interval", mutate: func(c *NodeConfig) { c.DiskProbeInterval = -time.Second }, substr: "DiskProbeInterval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseCfg()
			tc.mutate(&cfg)
			_, err := NewNode(cfg)
			require.ErrorIs(t, err, statestore.ErrInvalidArg)
			require.ErrorContains(t, err, tc.substr)
		})
	}

	t.Run("disk_reject_pct_2_accepted_with_hysteresis", func(t *testing.T) {
		cfg := baseCfg()
		cfg.DiskRejectUsedPct = 2
		node, err := NewNode(cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = node.Close() })
		_, rej, rec := cfg.effectiveDiskLimits()
		require.Equal(t, 2, rej)
		require.Equal(t, 1, rec)
	})
}

func TestDynamicMountRebalancingRunQueueTailReadyHub(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	mt := NewMemTransport(clk)
	const addr = "127.0.0.1:19101"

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
		WALFS:                           sim.NewSimFS(sim.NewRand(6101)),
		ShardFSFactory:                  makeSimShardFSFactory(6200),
		KeyTTL:                          24 * time.Hour,
		RunArenaBytes:                   128 << 20,
		RunMaxRuns:                      512,
		RunIndexSprigs:                  4,
		RunHighWaterMark:                0.75,
		RunMaintInterval:                -1,
		QueueUseMemColdIndex:            true,
		QueueArenaMaxBytes:              32 << 20,
		QueueReadyHubMaxEntries:         400,
		QueueReadyHubMaxEntriesPerScope: 150,
		QueueReadyHubMaxEntriesPerL1:    80,
		NodeMemoryTotalBytes:            16 << 30,
		NodeRunArenaBudgetBytes:         128 << 20, // 1->128MiB, 2->64MiB, 4->32MiB
		NodeQueueArenaBudgetBytes:       16 << 20,  // 1->16MiB, 2->8MiB, 4->4MiB
		NodeTailBudgetBytes:             8 << 20,   // 2->4MiB, 4->2MiB, 8->1MiB
		EngineOpts:                      []engine.Option{engine.WithMaxOverflowBytes(8 << 20)},
	})
	require.NoError(t, err)
	mt.Register(addr, node.HandleRPC)
	t.Cleanup(func() { _ = node.Close() })

	// Seed term-1 barriers in the shared WAL for all shards used across phases
	// so ReconcileTable can open them as primary without a coordinator round-trip.
	appendTermOneBarriers(t, node, 1, 2, 3, 4, 101, 102, 103, 104)

	buildTable := func(version uint64, runIDs, queueIDs []uint32) *Table {
		tbl := NewTable()
		tbl.Version = version
		tbl.RF = 1
		tbl.Nodes["n1"] = NodeRow{ID: "n1", Addr: addr, BootID: "n1-boot-1", Voter: true}
		for _, id := range runIDs {
			tbl.Shards[id] = ShardRow{
				ShardID:          id,
				Kind:             ShardKindRun,
				Replicas:         []string{"n1"},
				InSync:           []string{"n1"},
				Primary:          "n1",
				PrimaryBootID:    "n1-boot-1",
				Term:             1,
				MinCommittedTerm: 1,
				Epoch:            1,
			}
			tbl.RunShardIDs = append(tbl.RunShardIDs, id)
		}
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
		return tbl
	}

	// 1 Run shard + 1 Queue shard (2 total).
	tbl1 := buildTable(1, []uint32{1}, []uint32{101})
	require.NoError(t, node.ReconcileTable(ctx, tbl1))
	require.Equal(t, int64(128<<20), node.lastPerShardRunArenaBytes.Load())
	require.Equal(t, int64(16<<20), node.QueueShard(101).ArenaMaxBytes())
	require.Equal(t, 4<<20, node.Replica(1).Tail().MaxBytes())
	require.Equal(t, 4<<20, node.Replica(101).Tail().MaxBytes())

	// mount 2nd Run + 2nd Queue shard (4 total) -> caps halve dynamically.
	tbl2 := buildTable(2, []uint32{1, 2}, []uint32{101, 102})
	require.NoError(t, node.ReconcileTable(ctx, tbl2))
	require.Equal(t, int64(64<<20), node.lastPerShardRunArenaBytes.Load())
	for _, qid := range []uint32{101, 102} {
		require.Equal(t, int64(8<<20), node.QueueShard(qid).ArenaMaxBytes())
	}
	for _, sid := range []uint32{1, 2, 101, 102} {
		require.Equal(t, 2<<20, node.Replica(sid).Tail().MaxBytes())
	}

	// mount 4 Run + 4 Queue shards (8 total) -> caps tighten further.
	tbl3 := buildTable(3, []uint32{1, 2, 3, 4}, []uint32{101, 102, 103, 104})
	require.NoError(t, node.ReconcileTable(ctx, tbl3))
	require.Equal(t, int64(32<<20), node.lastPerShardRunArenaBytes.Load())
	for _, qid := range []uint32{101, 102, 103, 104} {
		require.Equal(t, int64(4<<20), node.QueueShard(qid).ArenaMaxBytes())
		// Elastic ReadyHub budget shares the node-wide cap (400) with a
		// clamped floor of 400 / 4 = 100 per shard while retaining full
		// per-scope (150) and per-L1 (80) caps.
		hub := node.QueueShard(qid).ReadyHub()
		require.Equal(t, 400, hub.MaxEntries())
		require.Equal(t, 150, hub.MaxEntriesPerScope())
		require.Equal(t, 80, hub.MaxEntriesPerL1())
	}
	require.NotNil(t, node.ReadyHubBudget())
	require.Equal(t, 4, node.ReadyHubBudget().Stats().RegisteredHubs)
	require.Equal(t, int64(100), node.ReadyHubBudget().EffectiveFloor())
	require.Equal(t, int64(80), node.ReadyHubBudget().MaxEntriesPerL1())
	for _, sid := range []uint32{1, 2, 3, 4, 101, 102, 103, 104} {
		require.Equal(t, 1<<20, node.Replica(sid).Tail().MaxBytes())
	}

	// Open primary leases for all 8 shards and verify real writes, flushes, and reads succeed.
	nowMono := clk.MonoNow()
	nowMS := clk.NowMS()
	for _, sid := range []uint32{1, 2, 3, 4, 101, 102, 103, 104} {
		rep := node.Replica(sid)
		require.NotNil(t, rep)
		rep.OnReportAckTagged(1, 1, nowMono, 30*time.Second, nowMS)
		require.True(t, rep.IsOpen(), "shard %d should be open", sid)
	}

	// Write, flush to cold, and read back on a tightened Run shard.
	eng := node.Engine(1)
	require.NotNil(t, eng)
	runID := ulid.MustNew(uint64(nowMS), nil)
	_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:     runID,
		Meta:   record.RecordMeta{ID: runID},
		Events: [][]byte{[]byte("initial-run-payload")},
	})
	require.NoError(t, err)
	_, err = eng.AppendItem(ctx, record.AppendItemReq{
		ID:     runID,
		ItemID: "step-1",
		Data:   []byte("step-1-data"),
	})
	require.NoError(t, err)
	require.NoError(t, eng.FlushRun(runID))
	secs, err := eng.LoadSections(ctx, runID, record.SectionMeta|record.SectionEvents)
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("initial-run-payload")}, secs.Events)

	// Enqueue and inspect on a tightened Queue shard.
	qs := node.QueueShard(101)
	require.NotNil(t, qs)
	var groupScope [16]byte
	binary.BigEndian.PutUint64(groupScope[8:], 42)
	var groupID [16]byte
	groupID[15] = 7
	ptr := stqueue.PointerKey{
		Scope:     stqueue.ScopePath{L4: groupScope},
		BucketVer: 1,
		BucketID:  1,
	}
	var enqLSN uint64
	err = qs.WithTable(func(qtbl *queueengine.Table) error {
		resp, enqErr := qtbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("item-tight-1"),
			GroupID: groupID,
			AtMS:    nowMS,
			Payload: []byte("tight-queue-payload"),
		})
		if enqErr != nil {
			return enqErr
		}
		enqLSN = resp.LSN
		return nil
	})
	require.NoError(t, err)
	require.Positive(t, enqLSN)

	// unmount back down to 1 Run + 1 Queue shard -> caps expand cleanly.
	tbl4 := buildTable(4, []uint32{1}, []uint32{101})
	require.NoError(t, node.ReconcileTable(ctx, tbl4))
	require.Equal(t, int64(128<<20), node.lastPerShardRunArenaBytes.Load())
	require.Equal(t, int64(16<<20), node.QueueShard(101).ArenaMaxBytes())
	require.Equal(t, 4<<20, node.Replica(1).Tail().MaxBytes())
	require.Equal(t, 4<<20, node.Replica(101).Tail().MaxBytes())
	hub := node.QueueShard(101).ReadyHub()
	require.Equal(t, 400, hub.MaxEntries())
	require.Equal(t, 150, hub.MaxEntriesPerScope())
}

func TestRebalanceWiresAllCapsAndReadyHubPerScopeAt10PlusShards(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	mt := NewMemTransport(clk)
	const addr = "127.0.0.1:19112"

	const (
		runBudget      int64 = 128 << 20 // 2 Run -> 64 MiB; 1 Run -> 128 MiB
		queueBudget    int64 = 96 << 20  // 12 Queue -> 8 MiB; 1 Queue -> 96 MiB
		finalizeBudget int64 = 48 << 20  // 12 Queue -> 4 MiB (< 16 MiB default!); 1 Queue -> 16 MiB
		tailBudget     int64 = 32 << 20  // 16 total -> 2 MiB; 4 total -> 8 MiB
		stagingBudget  int64 = 64 << 20  // 16 total -> 4 MiB; 4 total -> 16 MiB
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
		WALFS:                           sim.NewSimFS(sim.NewRand(6301)),
		ShardFSFactory:                  makeSimShardFSFactory(6400),
		KeyTTL:                          24 * time.Hour,
		RunArenaBytes:                   128 << 20,
		RunMaxRuns:                      512,
		RunIndexSprigs:                  4,
		RunMaintInterval:                -1,
		KVUseMemEngine:                  true,
		QueueUseMemCold:                 true,
		QueueUseMemColdIndex:            true,
		QueueArenaMaxBytes:              128 << 20,
		QueueReadyHubMaxEntries:         100_000,
		QueueReadyHubMaxEntriesPerScope: 10_000,
		NodeMemoryTotalBytes:            64 << 30,
		NodeRunArenaBudgetBytes:         runBudget,
		NodeQueueArenaBudgetBytes:       queueBudget,
		NodeQueueFinalizeBudgetBytes:    finalizeBudget,
		NodeTailBudgetBytes:             tailBudget,
		NodeStagingBudgetBytes:          stagingBudget,
		EngineOpts:                      []engine.Option{engine.WithMaxOverflowBytes(8 << 20)},
	})
	require.NoError(t, err)
	mt.Register(addr, node.HandleRPC)
	t.Cleanup(func() { _ = node.Close() })

	runIDs := []uint32{1, 2}
	kvIDs := []uint32{201}
	idemIDs := []uint32{301}
	queueIDs := make([]uint32, 12)
	for i := range queueIDs {
		queueIDs[i] = uint32(101 + i)
	}
	var allIDs []uint32
	allIDs = append(allIDs, runIDs...)
	allIDs = append(allIDs, kvIDs...)
	allIDs = append(allIDs, idemIDs...)
	allIDs = append(allIDs, queueIDs...)
	appendTermOneBarriers(t, node, allIDs...)

	buildTable := func(version uint64, runs, queues, kvs, idems []uint32) *Table {
		tbl := NewTable()
		tbl.Version = version
		tbl.RF = 1
		tbl.Nodes["n1"] = NodeRow{ID: "n1", Addr: addr, BootID: "n1-boot-1", Voter: true}
		addKind := func(ids []uint32, kind ShardKind, list *[]uint32) {
			for _, id := range ids {
				tbl.Shards[id] = ShardRow{
					ShardID:          id,
					Kind:             kind,
					Replicas:         []string{"n1"},
					InSync:           []string{"n1"},
					Primary:          "n1",
					PrimaryBootID:    "n1-boot-1",
					Term:             1,
					MinCommittedTerm: 1,
					Epoch:            1,
				}
				*list = append(*list, id)
			}
		}
		addKind(runs, ShardKindRun, &tbl.RunShardIDs)
		addKind(queues, ShardKindQueue, &tbl.QueueShardIDs)
		addKind(kvs, ShardKindKV, &tbl.KVShardIDs)
		addKind(idems, ShardKindIdem, &tbl.IdemShardIDs)
		return tbl
	}

	plan := NodeMemoryPlan{
		NodeRunArenaBudgetBytes:      runBudget,
		NodeQueueArenaBudgetBytes:    queueBudget,
		NodeQueueFinalizeBudgetBytes: finalizeBudget,
		OffHeapReservedBytes:         runBudget + queueBudget + finalizeBudget,
		GoHeapReservedBytes:          tailBudget + stagingBudget,
	}
	require.Equal(t, startupPools(plan), node.memoryPools(plan))

	// 2 Run + 12 Queue + 1 KV + 1 Idem = 16 total shards.
	require.NoError(t, node.ReconcileTable(ctx, buildTable(1, runIDs, queueIDs, kvIDs, idemIDs)))

	pools := node.memoryPools(plan)
	require.True(t, pools.mounted)
	require.Equal(t, plan.OffHeapReservedBytes, pools.capacity)
	require.Equal(t, plan.GoHeapReservedBytes+2*GoroutineReservePerRunShardBytes+14*GoroutineReservePerPebbleShardBytes, pools.floor)

	// Run arena + follower staging caps.
	for _, rid := range runIDs {
		eng := node.Engine(rid)
		require.NotNil(t, eng)
		require.Equal(t, int64(64<<20), eng.MaxActiveArenaBytes())
		require.Equal(t, int64(4<<20), eng.MaxFollowerStagingBytes())
		require.Equal(t, 2<<20, node.Replica(rid).Tail().MaxBytes())
	}

	// Queue arena, finalize pool, overlay, tail, and elastic ReadyHub budget at 12 shards.
	require.NotNil(t, node.ReadyHubBudget())
	require.Equal(t, 12, node.ReadyHubBudget().Stats().RegisteredHubs)
	require.Equal(t, int64(queueengine.DefaultReadyHubBudgetPerHubFloor), node.ReadyHubBudget().EffectiveFloor())
	for _, qid := range queueIDs {
		qs := node.QueueShard(qid)
		require.NotNil(t, qs)
		require.Equal(t, int64(8<<20), qs.ArenaMaxBytes())
		require.Equal(t, int64(4<<20), qs.FinalizePoolMaxBytes())
		require.Equal(t, int64(4<<20), qs.MaxOverlayBytes())
		require.Equal(t, 2<<20, node.Replica(qid).Tail().MaxBytes())

		hub := qs.ReadyHub()
		require.NotNil(t, hub)
		require.Equal(t, 100_000, hub.MaxEntries())
		require.Equal(t, 10_000, hub.MaxEntriesPerScope())
	}

	// KV overlay + tail caps.
	kv := node.KVShard(kvIDs[0])
	require.NotNil(t, kv)
	require.Equal(t, int64(4<<20), kv.MaxOverlayBytes())
	require.Equal(t, int64(4<<20), kv.Table().OverlayBudget())
	require.Equal(t, 2<<20, node.Replica(kvIDs[0]).Tail().MaxBytes())

	// Idem staging + tail caps.
	idem := node.IdemStore(idemIDs[0])
	require.NotNil(t, idem)
	require.Equal(t, int64(4<<20), idem.MaxStagingBytes())
	require.Equal(t, 2<<20, node.Replica(idemIDs[0]).Tail().MaxBytes())

	// unmount down to 1 of each (4 total shards) -> all caps expand dynamically.
	require.NoError(t, node.ReconcileTable(ctx, buildTable(2, runIDs[:1], queueIDs[:1], kvIDs, idemIDs)))

	pools = node.memoryPools(plan)
	require.True(t, pools.mounted)
	require.Equal(t, runBudget+queueBudget+DefaultQueueFinalizePoolPerShardBytes, pools.capacity)

	require.Equal(t, int64(128<<20), node.Engine(runIDs[0]).MaxActiveArenaBytes())
	require.Equal(t, int64(16<<20), node.Engine(runIDs[0]).MaxFollowerStagingBytes())
	require.Equal(t, 8<<20, node.Replica(runIDs[0]).Tail().MaxBytes())

	qs0 := node.QueueShard(queueIDs[0])
	require.Equal(t, int64(96<<20), qs0.ArenaMaxBytes())
	require.Equal(t, DefaultQueueFinalizePoolPerShardBytes, qs0.FinalizePoolMaxBytes())
	require.Equal(t, int64(16<<20), qs0.MaxOverlayBytes())
	require.Equal(t, 8<<20, node.Replica(queueIDs[0]).Tail().MaxBytes())
	require.Equal(t, 100_000, qs0.ReadyHub().MaxEntries())
	require.Equal(t, 10_000, qs0.ReadyHub().MaxEntriesPerScope())

	require.Equal(t, int64(16<<20), node.KVShard(kvIDs[0]).MaxOverlayBytes())
	require.Equal(t, int64(16<<20), node.KVShard(kvIDs[0]).Table().OverlayBudget())
	require.Equal(t, 8<<20, node.Replica(kvIDs[0]).Tail().MaxBytes())

	require.Equal(t, int64(16<<20), node.IdemStore(idemIDs[0]).MaxStagingBytes())
	require.Equal(t, 8<<20, node.Replica(idemIDs[0]).Tail().MaxBytes())
}

// TestRebalanceTightensReadyHubL1BeforeGlobalCap verifies that mounting a
// second queue shard atomically tightens ReadyHub caps via SetAllLimits so an
// over-quota whale tenant (even with older timestamps) is trimmed to the new
// per-L1 cap before global cap eviction runs, preserving smaller tenants'
// newer entries.
func TestRebalanceTightensReadyHubL1BeforeGlobalCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	mt := NewMemTransport(clk)
	const addr = "127.0.0.1:19113"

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
		WALFS:                           sim.NewSimFS(sim.NewRand(6301)),
		ShardFSFactory:                  makeSimShardFSFactory(6400),
		KeyTTL:                          24 * time.Hour,
		QueueUseMemColdIndex:            true,
		QueueArenaMaxBytes:              32 << 20,
		QueueReadyHubMaxEntries:         40, // 1 shard -> 40, 2 shards -> 20
		QueueReadyHubMaxEntriesPerScope: 30, // 1 shard -> 30, 2 shards -> 15
		QueueReadyHubMaxEntriesPerL1:    24, // 1 shard -> 24, 2 shards -> 12
	})
	require.NoError(t, err)
	mt.Register(addr, node.HandleRPC)
	t.Cleanup(func() { _ = node.Close() })

	appendTermOneBarriers(t, node, 201, 202)

	buildTable := func(version uint64, queueIDs []uint32) *Table {
		tbl := NewTable()
		tbl.Version = version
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
		return tbl
	}

	// Mount Shard 1 only: global=40, perScope=30, perL1=24.
	require.NoError(t, node.ReconcileTable(ctx, buildTable(1, []uint32{201})))
	nowMono := clk.MonoNow()
	nowMS := clk.NowMS()
	rep1 := node.Replica(201)
	require.NotNil(t, rep1)
	rep1.OnReportAckTagged(1, 1, nowMono, 30*time.Second, nowMS)
	require.True(t, rep1.IsOpen())

	qs1 := node.QueueShard(201)
	require.NotNil(t, qs1)
	hub1 := qs1.ReadyHub()
	require.NotNil(t, hub1)
	queueWaitUntil(t, 5*time.Second, nil, func() bool {
		return !qs1.IsFenced() && !hub1.IsResyncing()
	}, "shard 201 ReadyHub resync")

	require.Equal(t, 40, hub1.MaxEntries())
	require.Equal(t, 30, hub1.MaxEntriesPerScope())
	require.Equal(t, 24, hub1.MaxEntriesPerL1())

	var whaleL1, smallL1 [16]byte
	whaleL1[15] = 1
	smallL1[15] = 2

	makePtr := func(l1 [16]byte, scopeIdx, keyIdx uint64) stqueue.PointerKey {
		var l4 [16]byte
		binary.BigEndian.PutUint64(l4[:8], scopeIdx)
		l4[15] = l1[15]
		return stqueue.PointerKey{
			Scope: stqueue.ScopePath{
				L1: l1,
				L4: l4,
			},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   keyIdx,
		}
	}

	// Populate Shard 1's ReadyHub with 24 Whale entries (older timestamps across
	// 2 scopes of 12 each, so per-scope cap 15 won't trim them) and 8 Small
	// tenant entries (newer timestamps). Total = 32 <= 40.
	const (
		whaleInitial = 24
		smallInitial = 8
	)
	for i := 0; i < whaleInitial; i++ {
		ptr := makePtr(whaleL1, uint64(i/12+1), uint64(i+1))
		hub1.OnPointerReady(ptr, nowMS-2000+int64(i), 1)
	}
	for i := 0; i < smallInitial; i++ {
		ptr := makePtr(smallL1, 1, uint64(100+i))
		hub1.OnPointerReady(ptr, nowMS-100+int64(i), 1)
	}
	require.Equal(t, whaleInitial+smallInitial, hub1.Len())

	// Mount Shard 2 (idle): strictly lazy floors perform zero eager eviction
	// from Shard 1 while Shard 2 has 0 entries.
	require.NoError(t, node.ReconcileTable(ctx, buildTable(2, []uint32{201, 202})))
	rep2 := node.Replica(202)
	require.NotNil(t, rep2)
	rep2.OnReportAckTagged(1, 1, nowMono, 30*time.Second, nowMS)
	require.True(t, rep2.IsOpen())
	qs2 := node.QueueShard(202)
	require.NotNil(t, qs2)
	hub2 := qs2.ReadyHub()
	require.NotNil(t, hub2)
	queueWaitUntil(t, 5*time.Second, nil, func() bool {
		return !qs2.IsFenced() && !hub2.IsResyncing()
	}, "shard 202 ReadyHub resync")

	require.Equal(t, 40, hub1.MaxEntries())
	require.Equal(t, 30, hub1.MaxEntriesPerScope())
	require.Equal(t, 24, hub1.MaxEntriesPerL1())
	require.Equal(t, 32, hub1.Len(), "mounting an idle shard must not eagerly evict busy shard entries")
	require.Zero(t, hub2.BudgetGranted(), "idle newly mounted shard must not hoard credits")

	// When a third tenant activates on Shard 2, Shard 2 reclaims its guaranteed
	// floor (40 / 2 = 20) from Shard 1 (while node-wide MaxEntriesPerL1 = 24
	// remains enforced across both shards).
	var tenant3L1 [16]byte
	tenant3L1[15] = 3
	hub2.OnPointerReady(makePtr(tenant3L1, 2, 500), nowMS, 1)
	require.Eventually(t, func() bool {
		return hub2.BudgetGranted() >= 20
	}, 2*time.Second, time.Millisecond)
	for i := 0; i < 20; i++ {
		hub2.OnPointerReady(makePtr(tenant3L1, 2, uint64(500+i)), nowMS+int64(i), 1)
	}
	require.Equal(t, 20, hub2.Len())
	require.Equal(t, 20, hub1.Len())
	require.Equal(t, int64(20), hub1.BudgetGranted())
	require.Equal(t, int64(20), hub2.BudgetGranted())
	require.NoError(t, hub1.VerifyInvariants())
	require.NoError(t, hub2.VerifyInvariants())

	// Drain Shard 1's ReadyHub and confirm tenant-aware reclamation trimmed
	// Whale from 24 to 12 while preserving all 8 of Small's newer entries.
	var whaleSurvived, smallSurvived int
	for {
		ptr, _, _, _, ok := hub1.SelectNext(nowMS+10_000, 0)
		if !ok {
			break
		}
		switch ptr.Scope.L1 {
		case whaleL1:
			whaleSurvived++
		case smallL1:
			smallSurvived++
		default:
			t.Fatalf("unexpected L1 tenant %x in ReadyHub", ptr.Scope.L1)
		}
		hub1.OnPointerEmpty(ptr)
	}
	require.Equal(t, 12, whaleSurvived, "whale tenant must be reclaimed first (24 -> 12)")
	require.Equal(t, smallInitial, smallSurvived, "small tenant's newer entries must survive elastic reclamation")
}
