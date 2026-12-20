package clusterfx

import (
	"context"
	"runtime/debug"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/require"
)

func TestClusterFXConfigValidateAndDefaults(t *testing.T) {
	fourEngineBase := func() Config {
		return Config{
			NodeID:            "budget-node-1",
			BindAddr:          "127.0.0.1:9001",
			RaftAddr:          "127.0.0.1:9002",
			DataDir:           t.TempDir(),
			ShardCount:        16,
			IdemShardCount:    4,
			KVShardCount:      4,
			QueueShardCount:   4,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 16 << 30,
			},
		}
	}

	t.Run("default_four_engine_config_validates_and_populates_defaults", func(t *testing.T) {
		cfg := fourEngineBase()
		require.NoError(t, cfg.Validate())

		def := cfg.withDefaults()
		require.Equal(t, int64(128<<20), def.Tuning.IdemPebbleCacheBytes)
		require.Equal(t, queueengine.DefaultQueueArenaMaxBytes, def.Tuning.QueueArenaMaxBytes)
		require.Equal(t, queueengine.DefaultReadyHubMaxEntries, def.Tuning.QueueReadyHubMaxEntries)
		require.Equal(t, queueengine.DefaultReadyHubMaxEntriesPerScope, def.Tuning.QueueReadyHubMaxEntriesPerScope)
		require.Equal(t, queueengine.DefaultReadyHubMaxEntriesPerL1, def.Tuning.QueueReadyHubMaxEntriesPerL1)
		require.Equal(t, cluster.DefaultWALMaxPendingBytes, def.Admission.WALMaxPendingBytes)
		require.Equal(t, cluster.DefaultMinFreeDiskBytes, def.Admission.MinFreeDiskBytes)
		require.Equal(t, cluster.DefaultDiskRejectUsedPct, def.Admission.DiskRejectUsedPct)
		require.Equal(t, cluster.DefaultDiskRecoverUsedPct, def.Admission.DiskRecoverUsedPct)
		require.Equal(t, cluster.DefaultDiskProbeInterval, def.Admission.DiskProbeInterval)
		require.GreaterOrEqual(t, def.Tuning.RunIndexBudgetBytes, cluster.MinAutoRunIndexBudgetBytes)
		require.Equal(t, DefaultCatchupBandwidthBytesPerSec, def.Tuning.CatchupBandwidthBytesPerSec)

		// Large WALSegmentBytes raises default MinFreeDiskBytes to 2*WALSegmentBytes.
		bigSeg := fourEngineBase()
		bigSeg.Tuning.WALSegmentBytes = 2 << 30
		require.Equal(t, uint64(4<<30), bigSeg.withDefaults().Admission.MinFreeDiskBytes)

		// Negative QueueArenaMaxBytes / WALMaxPendingBytes / CatchupBandwidthBytesPerSec remain explicitly disabled.
		unlim := fourEngineBase()
		unlim.Tuning.QueueArenaMaxBytes = -1
		unlim.Admission.WALMaxPendingBytes = -1
		unlim.Tuning.CatchupBandwidthBytesPerSec = -1
		require.NoError(t, unlim.Validate())
		unlimDef := unlim.withDefaults()
		require.Equal(t, int64(-1), unlimDef.Tuning.QueueArenaMaxBytes)
		require.Equal(t, int64(-1), unlimDef.Admission.WALMaxPendingBytes)
		require.Equal(t, int64(-1), unlimDef.Tuning.CatchupBandwidthBytesPerSec)
		require.Equal(t, DefaultCatchupFlushBytesPerSec, unlimDef.Tuning.CatchupFlushBytesPerSec)
	})

	t.Run("rejects_undersized_idem_pebble_cache", func(t *testing.T) {
		cfg := fourEngineBase()
		// 4 idem replicas * 2 * 8 MiB + 32 MiB min block cache = 96 MiB required.
		cfg.Tuning.IdemPebbleCacheBytes = 64 << 20
		err := cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "shared pebble idem cache")

		cfg.Tuning.IdemPebbleCacheBytes = 96 << 20
		require.NoError(t, cfg.Validate())
	})

	t.Run("rejects_oversized_off_heap_budget", func(t *testing.T) {
		cfg := fourEngineBase()
		cfg.Admission.NodeRunArenaBudgetBytes = 12 << 30 // 75% of 16 GiB > 65%
		err := cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "off-heap")

		cfg2 := fourEngineBase()
		cfg2.Tuning.RunIndexBudgetBytes = 12 << 30 // explicit oversized RunIndex > 65%
		err = cfg2.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "off-heap")
	})

	t.Run("rejects_invalid_disk_and_queue_readyhub_options", func(t *testing.T) {
		cfg := fourEngineBase()
		cfg.Admission.DiskRejectUsedPct = 1
		require.ErrorIs(t, cfg.Validate(), statestore.ErrInvalidArg)

		cfg = fourEngineBase()
		cfg.Admission.DiskRejectUsedPct = 2
		require.NoError(t, cfg.Validate())
		def := cfg.withDefaults()
		require.Equal(t, 2, def.Admission.DiskRejectUsedPct)
		require.Equal(t, 1, def.Admission.DiskRecoverUsedPct)

		cfg = fourEngineBase()
		cfg.Admission.DiskRejectUsedPct = 100
		require.ErrorIs(t, cfg.Validate(), statestore.ErrInvalidArg)

		cfg = fourEngineBase()
		cfg.Admission.DiskRejectUsedPct = 85
		cfg.Admission.DiskRecoverUsedPct = 85
		require.ErrorIs(t, cfg.Validate(), statestore.ErrInvalidArg)

		cfg = fourEngineBase()
		cfg.Admission.DiskProbeInterval = -time.Millisecond
		require.ErrorIs(t, cfg.Validate(), statestore.ErrInvalidArg)

		cfg = fourEngineBase()
		cfg.Tuning.QueueReadyHubMaxEntries = -1
		require.ErrorIs(t, cfg.Validate(), statestore.ErrInvalidArg)

		cfg = fourEngineBase()
		cfg.Tuning.QueueReadyHubMaxEntriesPerScope = -1
		require.ErrorIs(t, cfg.Validate(), statestore.ErrInvalidArg)

		cfg = fourEngineBase()
		cfg.Tuning.QueueReadyHubMaxEntriesPerL1 = -1
		require.ErrorIs(t, cfg.Validate(), statestore.ErrInvalidArg)
	})
}

func TestClusterFXStartupAppliesGoMemLimit(t *testing.T) {
	prevLimit := debug.SetMemoryLimit(-1)
	prevGC := debug.SetGCPercent(-1)
	debug.SetGCPercent(prevGC)
	t.Cleanup(func() {
		debug.SetMemoryLimit(prevLimit)
		debug.SetGCPercent(prevGC)
	})

	newCfg := func(t *testing.T) Config {
		return Config{
			NodeID:            "node-gomemlimit",
			AZ:                "az-a",
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          reserveTCPAddr(t),
			DataDir:           t.TempDir(),
			ShardCount:        2,
			IdemShardCount:    1,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Observability: ObservabilityConfig{
				Metrics: MetricsNone,
			},
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 16 << 30,
				DisableDiskAdmission: true,
			},
			Tuning: TuningConfig{
				ReportInterval: 50 * time.Millisecond,
				StepInterval:   100 * time.Millisecond,
				EngineOpts:     testEngineOpts(),
				TuneRaft:       fastTestRaft,
			},
			Logger: logger.VoidLogger(),
		}
	}

	t.Run("default_library_store_does_not_mutate_process_gomemlimit", func(t *testing.T) {
		const sentinel int64 = 654 << 20
		debug.SetMemoryLimit(sentinel)
		t.Setenv("GOMEMLIMIT", "")

		cfg := newCfg(t)
		require.False(t, cfg.Admission.ApplyProcessGoMemLimit)
		s, err := New(cfg)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		require.NoError(t, s.Start(ctx))
		t.Cleanup(func() {
			s.CutDrain()
			_ = s.Stop(context.Background())
		})

		require.Nil(t, s.memLimitTuner)
		require.Equal(t, sentinel, debug.SetMemoryLimit(-1), "default library Store.Start must not mutate process-wide GOMEMLIMIT")
	})

	t.Run("applies_when_enabled_and_env_unset_without_touching_gogc", func(t *testing.T) {
		t.Setenv("GOMEMLIMIT", "")
		cfg := newCfg(t)
		cfg.Admission.ApplyProcessGoMemLimit = true
		s, err := New(cfg)
		require.NoError(t, err)
		wantPlan, _, err := s.cfg.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Positive(t, wantPlan.RecommendedGoMemLimit)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		require.NoError(t, s.Start(ctx))
		t.Cleanup(func() {
			s.CutDrain()
			_ = s.Stop(context.Background())
		})

		require.NotNil(t, s.memLimitTuner)
		limit := debug.SetMemoryLimit(-1)
		require.LessOrEqual(t, limit, wantPlan.RecommendedGoMemLimit)
		require.GreaterOrEqual(t, limit, max(cluster.MinGoMemLimitBytes, wantPlan.GoHeapReservedBytes))
		curGC := debug.SetGCPercent(-1)
		debug.SetGCPercent(curGC)
		require.Equal(t, prevGC, curGC, "startup must never modify GOGC")
	})

	t.Run("dynamic_opt_out_keeps_startup_limit", func(t *testing.T) {
		t.Setenv("GOMEMLIMIT", "")
		debug.SetMemoryLimit(1 << 20)
		cfg := newCfg(t)
		cfg.Admission.ApplyProcessGoMemLimit = true
		cfg.Admission.DisableDynamicGoMemLimit = true
		s, err := New(cfg)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		require.NoError(t, s.Start(ctx))
		t.Cleanup(func() {
			s.CutDrain()
			_ = s.Stop(context.Background())
		})
		require.Nil(t, s.memLimitTuner)
		require.GreaterOrEqual(t, debug.SetMemoryLimit(-1), cluster.MinGoMemLimitBytes)
	})

	t.Run("skips_when_enabled_and_GOMEMLIMIT_env_set", func(t *testing.T) {
		const sentinel int64 = 777 << 20
		debug.SetMemoryLimit(sentinel)
		t.Setenv("GOMEMLIMIT", "8GiB")

		cfg := newCfg(t)
		cfg.Admission.ApplyProcessGoMemLimit = true
		s, err := New(cfg)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		require.NoError(t, s.Start(ctx))
		t.Cleanup(func() {
			s.CutDrain()
			_ = s.Stop(context.Background())
		})

		require.Nil(t, s.memLimitTuner)
		require.Equal(t, sentinel, debug.SetMemoryLimit(-1), "explicit GOMEMLIMIT env must not be overridden")
	})
}

func TestClusterFXForwardsDerivedNodeBudgetsIntoNode(t *testing.T) {
	t.Run("default_zero_node_budgets_forward_derived_values_for_rebalancing", func(t *testing.T) {
		cfg := Config{
			NodeID:            "node-derived-budgets",
			AZ:                "az-a",
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          reserveTCPAddr(t),
			DataDir:           t.TempDir(),
			ShardCount:        2,
			IdemShardCount:    1,
			QueueShardCount:   2,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Observability: ObservabilityConfig{
				Metrics: MetricsNone,
			},
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 8 << 30, // 8 GiB -> tail=800MiB/5=128MiB(clamped); queue=min(1.2GiB, 512MiB)=512MiB/2=256MiB
				DisableDiskAdmission: true,
			},
			Tuning: TuningConfig{
				QueueUseMemCold:      true,
				QueueUseMemColdIndex: true,
				ReportInterval:       50 * time.Millisecond,
				StepInterval:         100 * time.Millisecond,
				EngineOpts:           testEngineOpts(),
				TuneRaft:             fastTestRaft,
			},
			Logger: logger.VoidLogger(),
		}
		// Explicitly tighten per-shard queue max to 64 MiB and tail to confirm
		// dynamic rebalancing visibly changes live shard caps from defaults.
		cfg.Tuning.QueueArenaMaxBytes = 64 << 20
		cfg.Admission.NodeMemoryTotalBytes = 4 << 30 // 4 GiB -> queue budget=min(600MiB,128MiB)=128MiB (64MiB/shard), tail=400MiB/5=80MiB (<128MiB default!)

		s, err := New(cfg)
		require.NoError(t, err)
		wantPlan, _, err := s.cfg.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Positive(t, wantPlan.NodeRunArenaBudgetBytes)
		require.Positive(t, wantPlan.NodeQueueArenaBudgetBytes)
		require.Positive(t, wantPlan.NodeTailBudgetBytes)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		require.NoError(t, s.Start(ctx))
		t.Cleanup(func() {
			s.CutDrain()
			_ = s.Stop(context.Background())
		})
		require.NoError(t, s.WaitReady(ctx))

		tbl := s.Coordinator().Table()
		require.NotNil(t, tbl)
		require.Len(t, tbl.QueueShardIDs, 2)
		require.Len(t, tbl.RunShardIDs, 2)

		node := s.Node()
		require.NotNil(t, node)
		for _, qid := range tbl.QueueShardIDs {
			qs := node.QueueShard(qid)
			require.NotNil(t, qs)
			require.Equal(t, wantPlan.PerShardQueueArenaBytes, qs.ArenaMaxBytes())
		}
		for _, sid := range tbl.RunShardIDs {
			rep := node.Replica(sid)
			require.NotNil(t, rep)
			require.Equal(t, int(wantPlan.PerShardTailMaxBytes), rep.Tail().MaxBytes())
		}
	})

	t.Run("explicit_unlimited_queue_arena_is_preserved", func(t *testing.T) {
		cfg := Config{
			NodeID:            "node-unlim-queue",
			AZ:                "az-a",
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          reserveTCPAddr(t),
			DataDir:           t.TempDir(),
			QueueShardCount:   2,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Observability: ObservabilityConfig{
				Metrics: MetricsNone,
			},
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 4 << 30,
				DisableDiskAdmission: true,
			},
			Tuning: TuningConfig{
				QueueUseMemCold:      true,
				QueueUseMemColdIndex: true,
				QueueArenaMaxBytes:   -1,
				ReportInterval:       50 * time.Millisecond,
				StepInterval:         100 * time.Millisecond,
				TuneRaft:             fastTestRaft,
			},
			Logger: logger.VoidLogger(),
		}

		s, err := New(cfg)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		require.NoError(t, s.Start(ctx))
		t.Cleanup(func() {
			s.CutDrain()
			_ = s.Stop(context.Background())
		})
		require.NoError(t, s.WaitReady(ctx))

		tbl := s.Coordinator().Table()
		require.NotNil(t, tbl)
		require.Len(t, tbl.QueueShardIDs, 2)
		node := s.Node()
		for _, qid := range tbl.QueueShardIDs {
			qs := node.QueueShard(qid)
			require.NotNil(t, qs)
			require.Zero(t, qs.ArenaMaxBytes(), "explicit QueueArenaMaxBytes < 0 must keep queue arena unlimited")
		}
	})
}

func TestClusterFX_DefaultFourEngine256ShardsOn64GiBPasses(t *testing.T) {
	base256 := func() Config {
		return Config{
			NodeID:            "n1",
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			Join:              []string{"127.0.0.1:9001"},
			ShardCount:        256,
			QueueShardCount:   256,
			KVShardCount:      256,
			IdemShardCount:    256,
			ReplicationFactor: 3,
			BootstrapExpect:   3,
			KeyTTL:            24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 96 << 30,
			},
		}
	}

	t.Run("default_256x4_on_96GiB_3_nodes_RF3_passes_and_auto_sizes_pebble_caches", func(t *testing.T) {
		cfg := base256()
		require.NoError(t, cfg.Validate())

		plan, runIdxBudget, err := cfg.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Positive(t, runIdxBudget)
		require.GreaterOrEqual(t, plan.PerShardRunArenaBytes, cluster.MinPerShardRunArenaBytes)
		require.GreaterOrEqual(t, plan.PerShardQueueArenaBytes, cluster.MinPerShardQueueArenaBytes)
		require.GreaterOrEqual(t, plan.PerShardQueueFinalizePoolBytes, cluster.MinPerShardQueueFinalizePoolBytes)
		require.GreaterOrEqual(t, plan.PerShardTailMaxBytes, cluster.MinPerShardTailBytes)
		require.GreaterOrEqual(t, plan.PerShardStagingMaxBytes, cluster.MinPerShardStagingBytes)
		require.LessOrEqual(t, int64(256)*plan.PerShardQueueFinalizePoolBytes, plan.NodeQueueFinalizeBudgetBytes)

		// Default zero Pebble caches auto-size to exact required memtable + block cache floors
		// (using pebblepool-kv's DefaultKVNumDBs * KVMemTableStopWritesThreshold = 4 * 4).
		def := cfg.withDefaults()
		wantKVCache := int64(pebblepool.DefaultKVNumDBs)*int64(pebblepool.KVMemTableStopWritesThreshold)*int64(cluster.DefaultKVMemTableBytes) +
			int64(256)*2*int64(cluster.DefaultQueueColdIndexMemTableBytes) +
			cluster.DefaultMinKVBlockCacheBytes
		wantIdemCache := int64(256)*2*cluster.DefaultIdemPebbleMemTableBytes +
			cluster.DefaultMinIdemBlockCacheBytes
		require.Equal(t, wantKVCache, def.Tuning.KVCacheBytes)
		require.Equal(t, wantIdemCache, def.Tuning.IdemPebbleCacheBytes)
		require.NoError(t, def.Validate())
	})

	t.Run("256x4_on_64GiB_passes_with_smaller_kv_memtable", func(t *testing.T) {
		cfg := base256()
		cfg.Admission.NodeMemoryTotalBytes = 64 << 30
		cfg.Tuning.KVMemTableBytes = 16 << 20
		require.NoError(t, cfg.Validate())
	})

	t.Run("explicit_too_small_caches_still_rejected", func(t *testing.T) {
		smallKV := base256()
		smallKV.Tuning.KVCacheBytes = 1 << 30 // explicit 1 GiB << 12.25 GiB required
		err := smallKV.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "shared pebble kv cache")

		smallIdem := base256()
		smallIdem.Tuning.IdemPebbleCacheBytes = 128 << 20 // explicit 128 MiB << 4.03 GiB required
		err = smallIdem.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "shared pebble idem cache")
	})

	t.Run("256x4_on_16GiB_still_rejected", func(t *testing.T) {
		smallRAM := base256()
		smallRAM.Admission.NodeMemoryTotalBytes = 16 << 30
		err := smallRAM.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
	})

	t.Run("joining_node_on_64GiB_reserves_full_16GiB_run_arena_budget", func(t *testing.T) {
		joinCfg := Config{
			NodeID:      "join-1",
			BindAddr:    "127.0.0.1:0",
			RaftAddr:    "127.0.0.1:0",
			DataDir:     t.TempDir(),
			NoBootstrap: true,
			KeyTTL:      24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 << 30,
			},
		}
		require.NoError(t, joinCfg.Validate())

		plan, _, err := joinCfg.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Equal(t, int64(16<<30), plan.NodeRunArenaBudgetBytes,
			"joining node must reserve full 25%% (16 GiB) Run arena budget, not 512 MiB")
		require.Greater(t, plan.NodeQueueArenaBudgetBytes, cluster.DefaultPerShardMaxQueueArenaBytes)
		require.Greater(t, plan.NodeQueueFinalizeBudgetBytes, cluster.DefaultQueueFinalizePoolPerShardBytes)
		require.LessOrEqual(t, plan.OffHeapReservedBytes+plan.RecommendedGoMemLimit, int64(64<<30))
	})
}

func TestClusterFX_JoiningNodePebbleCacheSizing(t *testing.T) {
	t.Run("64GiB_joining_node_scales_pebble_caches_for_100plus_shards", func(t *testing.T) {
		cases := []struct {
			name string
			cfg  Config
		}{
			{
				name: "join",
				cfg: Config{
					NodeID:   "join-1",
					BindAddr: "127.0.0.1:0",
					RaftAddr: "127.0.0.1:0",
					DataDir:  t.TempDir(),
					Join:     []string{"127.0.0.1:9001"},
					KeyTTL:   24 * time.Hour,
					Admission: AdmissionConfig{
						NodeMemoryTotalBytes: 64 << 30,
					},
				},
			},
			{
				name: "seeds",
				cfg: Config{
					NodeID:   "seed-join-1",
					BindAddr: "127.0.0.1:0",
					DataDir:  t.TempDir(),
					Seeds:    []string{"127.0.0.1:9001"},
					KeyTTL:   24 * time.Hour,
					Admission: AdmissionConfig{
						NodeMemoryTotalBytes: 64 << 30,
					},
				},
			},
			{
				name: "no_bootstrap",
				cfg: Config{
					NodeID:      "noboot-1",
					BindAddr:    "127.0.0.1:0",
					RaftAddr:    "127.0.0.1:0",
					DataDir:     t.TempDir(),
					NoBootstrap: true,
					KeyTTL:      24 * time.Hour,
					Admission: AdmissionConfig{
						NodeMemoryTotalBytes: 64 << 30,
					},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				require.NoError(t, tc.cfg.Validate())

				kvResolved, err := tc.cfg.resolvedKVCacheBytes()
				require.NoError(t, err)
				idemResolved, err := tc.cfg.resolvedIdemPebbleCacheBytes()
				require.NoError(t, err)

				require.GreaterOrEqual(t, kvResolved, int64(4<<30))
				require.GreaterOrEqual(t, idemResolved, int64(2<<30))

				def := tc.cfg.withDefaults()
				require.Equal(t, kvResolved, def.Tuning.KVCacheBytes)
				require.Equal(t, idemResolved, def.Tuning.IdemPebbleCacheBytes)
				require.NoError(t, def.Validate())

				planBefore, runIdxBefore, err := tc.cfg.planNodeMemoryBudget()
				require.NoError(t, err)
				planAfter, runIdxAfter, err := def.planNodeMemoryBudget()
				require.NoError(t, err)
				require.Equal(t, planBefore, planAfter)
				require.Equal(t, runIdxBefore, runIdxAfter)
				require.Equal(t, int64(16<<30), planBefore.NodeRunArenaBudgetBytes)

				// Verify the resolved caches pass mount-time Pebble budget validation for dense shard layouts.
				require.NoError(t, cluster.ValidateSharedPebbleCacheBudget(
					def.Tuning.KVCacheBytes,
					cluster.DefaultMinKVBlockCacheBytes,
					pebblepool.DefaultKVNumDBs,
					int64(cluster.DefaultKVMemTableBytes),
					0,
					0,
				))
				require.NoError(t, cluster.ValidateSharedPebbleCacheBudget(
					def.Tuning.KVCacheBytes,
					cluster.DefaultMinKVBlockCacheBytes,
					pebblepool.MaxNumDBs,
					int64(cluster.DefaultKVMemTableBytes),
					45,
					int64(cluster.DefaultQueueColdIndexMemTableBytes),
				))
				require.NoError(t, cluster.ValidateIdemPebbleCacheBudget(
					def.Tuning.IdemPebbleCacheBytes,
					cluster.DefaultMinIdemBlockCacheBytes,
					150,
					cluster.DefaultIdemPebbleMemTableBytes,
				))
			})
		}
	})

	t.Run("joining_nodes_fit_cleanly_across_ram_tiers", func(t *testing.T) {
		tiers := []struct {
			name     string
			ramBytes int64
			wantKV   int64
			wantIdem int64
		}{
			{
				name:     "4GiB",
				ramBytes: 4 << 30,
				wantKV:   cluster.DefaultKVCacheBytes,
				wantIdem: percentOf(4<<30, joiningIdemCachePercent),
			},
			{
				name:     "8GiB",
				ramBytes: 8 << 30,
				wantKV:   cluster.DefaultKVCacheBytes,
				wantIdem: percentOf(8<<30, joiningIdemCachePercent),
			},
			{
				name:     "16GiB",
				ramBytes: 16 << 30,
				wantKV:   percentOf(16<<30, joiningKVCachePercent),
				wantIdem: percentOf(16<<30, joiningIdemCachePercent),
			},
			{
				name:     "64GiB",
				ramBytes: 64 << 30,
				wantKV:   percentOf(64<<30, joiningKVCachePercent),
				wantIdem: percentOf(64<<30, joiningIdemCachePercent),
			},
			{
				name:     "256GiB",
				ramBytes: 256 << 30,
				wantKV:   maxJoiningKVCacheBytes,
				wantIdem: maxJoiningIdemCacheBytes,
			},
		}

		for _, tc := range tiers {
			t.Run(tc.name, func(t *testing.T) {
				cfg := Config{
					NodeID:   "join-" + tc.name,
					BindAddr: "127.0.0.1:0",
					RaftAddr: "127.0.0.1:0",
					DataDir:  t.TempDir(),
					Join:     []string{"127.0.0.1:9001"},
					KeyTTL:   24 * time.Hour,
					Admission: AdmissionConfig{
						NodeMemoryTotalBytes: tc.ramBytes,
					},
				}
				require.NoError(t, cfg.Validate())
				plan, runIdxBudget, err := cfg.planNodeMemoryBudget()
				require.NoError(t, err)
				require.GreaterOrEqual(t, runIdxBudget, cluster.MinAutoRunIndexBudgetBytes)
				require.LessOrEqual(t, plan.OffHeapReservedBytes, percentOf(tc.ramBytes, 65))
				require.LessOrEqual(t, plan.OffHeapReservedBytes+plan.GoHeapReservedBytes, percentOf(tc.ramBytes, 90))

				def := cfg.withDefaults()
				require.Equal(t, tc.wantKV, def.Tuning.KVCacheBytes)
				require.Equal(t, tc.wantIdem, def.Tuning.IdemPebbleCacheBytes)
				require.NoError(t, def.Validate())
			})
		}
	})

	t.Run("explicit_small_caches_on_joining_node_are_honored", func(t *testing.T) {
		// 4 default KV pool DBs * 4 * 32 MiB + 256 MiB min block cache = 768 MiB floor.
		cfg := Config{
			NodeID:   "join-explicit",
			BindAddr: "127.0.0.1:0",
			RaftAddr: "127.0.0.1:0",
			DataDir:  t.TempDir(),
			Join:     []string{"127.0.0.1:9001"},
			KeyTTL:   24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 << 30,
			},
			Tuning: TuningConfig{
				KVCacheBytes:         768 << 20,
				IdemPebbleCacheBytes: 64 << 20,
			},
		}
		require.NoError(t, cfg.Validate())

		kvResolved, err := cfg.resolvedKVCacheBytes()
		require.NoError(t, err)
		idemResolved, err := cfg.resolvedIdemPebbleCacheBytes()
		require.NoError(t, err)
		require.Equal(t, int64(768<<20), kvResolved)
		require.Equal(t, int64(64<<20), idemResolved)

		def := cfg.withDefaults()
		require.Equal(t, int64(768<<20), def.Tuning.KVCacheBytes)
		require.Equal(t, int64(64<<20), def.Tuning.IdemPebbleCacheBytes)

		// Undersized explicit KVCacheBytes on a KV-accepting joining node is rejected.
		tooSmall := cfg
		tooSmall.Tuning.KVCacheBytes = (768 << 20) - 1
		require.ErrorIs(t, tooSmall.Validate(), statestore.ErrInvalidArg)
	})

	t.Run("kv_pebble_pool_4_and_8_dbs_64MiB_memtables_and_joining_node", func(t *testing.T) {
		const (
			MiB = int64(1 << 20)
			GiB = int64(1 << 30)
		)
		// 1) KVPebblePoolDBs=4, KVMemTableBytes=64 MiB -> required = 4*4*64 + 256 = 1280 MiB.
		cfg4 := Config{
			NodeID:            "kv-pool-4",
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindKV),
			KVShardCount:      4,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 4 * GiB,
			},
			Tuning: TuningConfig{
				KVPebblePoolDBs: 4,
				KVMemTableBytes: int(64 * MiB),
			},
		}
		require.NoError(t, cfg4.Validate())
		def4 := cfg4.withDefaults()
		require.GreaterOrEqual(t, def4.Tuning.KVCacheBytes, 1280*MiB)
		require.NoError(t, def4.Validate())

		cfg4Bad := cfg4
		cfg4Bad.Tuning.KVCacheBytes = 1280*MiB - 1
		require.ErrorIs(t, cfg4Bad.Validate(), statestore.ErrInvalidArg)
		cfg4Exact := cfg4
		cfg4Exact.Tuning.KVCacheBytes = 1280 * MiB
		require.NoError(t, cfg4Exact.Validate())

		// 2) KVPebblePoolDBs=8, KVMemTableBytes=64 MiB -> required = 8*4*64 + 256 = 2304 MiB.
		cfg8 := Config{
			NodeID:            "kv-pool-8",
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindKV),
			KVShardCount:      4,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 8 * GiB,
			},
			Tuning: TuningConfig{
				KVPebblePoolDBs: 8,
				KVMemTableBytes: int(64 * MiB),
			},
		}
		require.NoError(t, cfg8.Validate())
		def8 := cfg8.withDefaults()
		require.GreaterOrEqual(t, def8.Tuning.KVCacheBytes, 2304*MiB)
		require.NoError(t, def8.Validate())

		cfg8Bad := cfg8
		cfg8Bad.Tuning.KVCacheBytes = 2304*MiB - 1
		require.ErrorIs(t, cfg8Bad.Validate(), statestore.ErrInvalidArg)
		cfg8Exact := cfg8
		cfg8Exact.Tuning.KVCacheBytes = 2304 * MiB
		require.NoError(t, cfg8Exact.Validate())

		// 3) Joining node (!hasBootstrapShards) accepting KV with KVPebblePoolDBs=0 (->4)
		// and KVMemTableBytes=64 MiB must auto-size >= 1280 MiB and reject 1 GiB.
		join64 := Config{
			NodeID:      "kv-join-64",
			BindAddr:    "127.0.0.1:0",
			RaftAddr:    "127.0.0.1:0",
			DataDir:     t.TempDir(),
			NoBootstrap: true,
			KeyTTL:      24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 8 * GiB, // 8% of 8 GiB = 640 MiB < 1280 MiB floor
			},
			Tuning: TuningConfig{
				KVMemTableBytes: int(64 * MiB),
			},
		}
		require.NoError(t, join64.Validate())
		joinDef := join64.withDefaults()
		require.Equal(t, 1280*MiB, joinDef.Tuning.KVCacheBytes)
		require.NoError(t, joinDef.Validate())

		joinBad := join64
		joinBad.Tuning.KVCacheBytes = 1 * GiB
		require.ErrorIs(t, joinBad.Validate(), statestore.ErrInvalidArg)
	})
}

func TestClusterFX_RoleAwareNodeMemoryAllocation(t *testing.T) {
	const GiB = int64(1 << 30)

	t.Run("dedicated_queue_only_bootstrap_and_joining_on_64GiB", func(t *testing.T) {
		// Bootstrap 64 GiB Queue-only node with 32 Queue shards:
		// Queue arena gets 45% (28.8 GiB -> 921 MiB/shard), ColdIndex Pebble gets 15% (9.6 GiB).
		bootCfg := Config{
			NodeID:            "q-boot-1",
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindQueue),
			QueueShardCount:   32,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, bootCfg.Validate())
		def := bootCfg.withDefaults()
		require.NoError(t, def.Validate())
		require.Equal(t, percentOf(64*GiB, 15), def.Tuning.KVCacheBytes)
		require.Zero(t, def.Tuning.RunIndexBudgetBytes)

		plan, runIdx, err := def.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Zero(t, runIdx)
		require.Equal(t, percentOf(64*GiB, 45), plan.NodeQueueArenaBudgetBytes)
		require.Equal(t, percentOf(64*GiB, 45)/32, plan.PerShardQueueArenaBytes)
		require.Equal(t, int64(32)*cluster.DefaultQueueFinalizePoolPerShardBytes, plan.NodeQueueFinalizeBudgetBytes)
		require.Zero(t, plan.NodeRunArenaBudgetBytes)
		require.LessOrEqual(t, plan.OffHeapReservedBytes, percentOf(64*GiB, 65))

		// Joining 64 GiB Queue-only node reserves full 45% Queue arena + 5% finalize + 15% ColdIndex Pebble.
		joinCfg := Config{
			NodeID:      "q-join-1",
			BindAddr:    "127.0.0.1:0",
			RaftAddr:    "127.0.0.1:0",
			DataDir:     t.TempDir(),
			ShardKinds:  cluster.NewShardKindSet(cluster.ShardKindQueue),
			NoBootstrap: true,
			KeyTTL:      24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, joinCfg.Validate())
		joinDef := joinCfg.withDefaults()
		require.NoError(t, joinDef.Validate())
		require.Equal(t, percentOf(64*GiB, 15), joinDef.Tuning.KVCacheBytes)

		joinPlan, joinRunIdx, err := joinDef.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Zero(t, joinRunIdx)
		require.Equal(t, percentOf(64*GiB, 45), joinPlan.NodeQueueArenaBudgetBytes)
		require.Equal(t, percentOf(64*GiB, 5), joinPlan.NodeQueueFinalizeBudgetBytes)
		wantJoinOffHeap := percentOf(64*GiB, 45) + percentOf(64*GiB, 5)
		if cluster.PebbleUsesOffHeapCGO() {
			wantJoinOffHeap += percentOf(64*GiB, 15)
		}
		require.Equal(t, wantJoinOffHeap, joinPlan.OffHeapReservedBytes)
		require.LessOrEqual(t, joinPlan.OffHeapReservedBytes+joinPlan.RecommendedGoMemLimit, 64*GiB)

		// Small 4 GiB and 2 GiB Queue-only nodes scale down ColdIndex Pebble cache
		// cleanly without forcing a 1 GiB floor or rejecting startup.
		smallCfg := joinCfg
		smallCfg.DataDir = t.TempDir()
		smallCfg.Admission.NodeMemoryTotalBytes = 4 * GiB
		require.NoError(t, smallCfg.Validate())
		smallDef := smallCfg.withDefaults()
		require.Equal(t, percentOf(4*GiB, 15), smallDef.Tuning.KVCacheBytes)
		smallPlan, _, err := smallDef.planNodeMemoryBudget()
		require.NoError(t, err)
		require.LessOrEqual(t, smallPlan.OffHeapReservedBytes, percentOf(4*GiB, 65))
		require.LessOrEqual(t, smallPlan.OffHeapReservedBytes+smallPlan.RecommendedGoMemLimit, 4*GiB)

		tinyCfg := joinCfg
		tinyCfg.DataDir = t.TempDir()
		tinyCfg.Admission.NodeMemoryTotalBytes = 2 * GiB
		require.NoError(t, tinyCfg.Validate())
		tinyDef := tinyCfg.withDefaults()
		require.Equal(t, percentOf(2*GiB, 15), tinyDef.Tuning.KVCacheBytes)
		tinyPlan, _, err := tinyDef.planNodeMemoryBudget()
		require.NoError(t, err)
		require.LessOrEqual(t, tinyPlan.OffHeapReservedBytes, percentOf(2*GiB, 65))
		require.LessOrEqual(t, tinyPlan.OffHeapReservedBytes+tinyPlan.RecommendedGoMemLimit, 2*GiB)
	})

	t.Run("dedicated_run_only_on_64GiB", func(t *testing.T) {
		cfg := Config{
			NodeID:      "run-join-1",
			BindAddr:    "127.0.0.1:0",
			RaftAddr:    "127.0.0.1:0",
			DataDir:     t.TempDir(),
			ShardKinds:  cluster.NewShardKindSet(cluster.ShardKindRun),
			NoBootstrap: true,
			KeyTTL:      24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, cfg.Validate())
		def := cfg.withDefaults()
		require.NoError(t, def.Validate())

		plan, runIdx, err := def.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Equal(t, percentOf(64*GiB, 40), plan.NodeRunArenaBudgetBytes)
		require.Equal(t, percentOf(64*GiB, 25), runIdx)
		require.Zero(t, plan.NodeQueueArenaBudgetBytes)
		require.Equal(t, percentOf(64*GiB, 65), plan.OffHeapReservedBytes)
	})

	t.Run("dedicated_kv_only_and_idem_only_on_64GiB", func(t *testing.T) {
		wantPebbleOnlyPct := int64(50)
		if !cluster.PebbleUsesOffHeapCGO() {
			wantPebbleOnlyPct = 40
		}

		kvCfg := Config{
			NodeID:            "kv-only-1",
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindKV),
			KVShardCount:      32,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, kvCfg.Validate())
		kvDef := kvCfg.withDefaults()
		require.NoError(t, kvDef.Validate())
		require.Equal(t, percentOf(64*GiB, wantPebbleOnlyPct), kvDef.Tuning.KVCacheBytes)

		// Small 2 GiB KV-only node must also validate cleanly under both CGO=1 and CGO=0.
		kvSmall := kvCfg
		kvSmall.DataDir = t.TempDir()
		kvSmall.KVShardCount = 4
		kvSmall.Admission.NodeMemoryTotalBytes = 2 * GiB
		require.NoError(t, kvSmall.Validate())
		kvSmallDef := kvSmall.withDefaults()
		require.NoError(t, kvSmallDef.Validate())
		kvSmallPlan, _, err := kvSmallDef.planNodeMemoryBudget()
		require.NoError(t, err)
		require.LessOrEqual(t, kvSmallPlan.GoHeapReservedBytes, kvSmallPlan.RecommendedGoMemLimit)

		idemCfg := Config{
			NodeID:            "idem-only-1",
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindIdem),
			IdemShardCount:    32,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, idemCfg.Validate())
		idemDef := idemCfg.withDefaults()
		require.NoError(t, idemDef.Validate())
		require.Equal(t, percentOf(64*GiB, wantPebbleOnlyPct), idemDef.Tuning.IdemPebbleCacheBytes)
	})

	t.Run("partial_queue_plus_kv_and_kv_plus_idem_on_64GiB", func(t *testing.T) {
		qkvCfg := Config{
			NodeID:      "qkv-1",
			BindAddr:    "127.0.0.1:0",
			RaftAddr:    "127.0.0.1:0",
			DataDir:     t.TempDir(),
			ShardKinds:  cluster.NewShardKindSet(cluster.ShardKindQueue, cluster.ShardKindKV),
			NoBootstrap: true,
			KeyTTL:      24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, qkvCfg.Validate())
		qkvDef := qkvCfg.withDefaults()
		require.NoError(t, qkvDef.Validate())
		require.Equal(t, percentOf(64*GiB, 20), qkvDef.Tuning.KVCacheBytes)
		qkvPlan, _, err := qkvDef.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Equal(t, percentOf(64*GiB, 39), qkvPlan.NodeQueueArenaBudgetBytes)
		require.Equal(t, percentOf(64*GiB, 5), qkvPlan.NodeQueueFinalizeBudgetBytes)

		kvIdemCfg := Config{
			NodeID:      "kvidem-1",
			BindAddr:    "127.0.0.1:0",
			RaftAddr:    "127.0.0.1:0",
			DataDir:     t.TempDir(),
			ShardKinds:  cluster.NewShardKindSet(cluster.ShardKindKV, cluster.ShardKindIdem),
			NoBootstrap: true,
			KeyTTL:      24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, kvIdemCfg.Validate())
		kvIdemDef := kvIdemCfg.withDefaults()
		require.NoError(t, kvIdemDef.Validate())
		if cluster.PebbleUsesOffHeapCGO() {
			require.Equal(t, percentOf(64*GiB, 33), kvIdemDef.Tuning.KVCacheBytes)
			require.Equal(t, percentOf(64*GiB, 16), kvIdemDef.Tuning.IdemPebbleCacheBytes)
		} else {
			require.Equal(t, percentOf(64*GiB, 26), kvIdemDef.Tuning.KVCacheBytes)
			require.Equal(t, percentOf(64*GiB, 13), kvIdemDef.Tuning.IdemPebbleCacheBytes)
		}
	})

	t.Run("explicit_budgets_on_dedicated_queue_node_are_honored", func(t *testing.T) {
		cfg := Config{
			NodeID:      "q-explicit-1",
			BindAddr:    "127.0.0.1:0",
			RaftAddr:    "127.0.0.1:0",
			DataDir:     t.TempDir(),
			ShardKinds:  cluster.NewShardKindSet(cluster.ShardKindQueue),
			NoBootstrap: true,
			KeyTTL:      24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes:      64 * GiB,
				NodeQueueArenaBudgetBytes: 12 * GiB,
			},
			Tuning: TuningConfig{
				KVCacheBytes: 2 * GiB,
			},
		}
		require.NoError(t, cfg.Validate())
		def := cfg.withDefaults()
		require.Equal(t, int64(2*GiB), def.Tuning.KVCacheBytes)
		plan, _, err := def.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Equal(t, int64(12*GiB), plan.NodeQueueArenaBudgetBytes)
	})

	t.Run("joining_queue_only_with_bootstrap_expect_or_peers_and_no_shards_reserves_full_role_budget", func(t *testing.T) {
		joinExpect := Config{
			NodeID:          "q-join-expect",
			BindAddr:        "127.0.0.1:0",
			RaftAddr:        "127.0.0.1:0",
			DataDir:         t.TempDir(),
			ShardKinds:      cluster.NewShardKindSet(cluster.ShardKindQueue),
			Join:            []string{"127.0.0.1:9001"},
			BootstrapExpect: 3,
			KeyTTL:          24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, joinExpect.Validate())
		jeDef := joinExpect.withDefaults()
		require.NoError(t, jeDef.Validate())
		require.Equal(t, percentOf(64*GiB, 15), jeDef.Tuning.KVCacheBytes)
		jePlan, jeRunIdx, err := jeDef.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Zero(t, jeRunIdx)
		require.Equal(t, percentOf(64*GiB, 45), jePlan.NodeQueueArenaBudgetBytes)
		require.Equal(t, percentOf(64*GiB, 5), jePlan.NodeQueueFinalizeBudgetBytes)

		noBootPeers := Config{
			NodeID:      "q-noboot-peers",
			BindAddr:    "127.0.0.1:0",
			RaftAddr:    "127.0.0.1:0",
			DataDir:     t.TempDir(),
			ShardKinds:  cluster.NewShardKindSet(cluster.ShardKindQueue),
			NoBootstrap: true,
			Peers: []PeerConfig{
				{ID: "q-noboot-peers", RaftAddr: "127.0.0.1:9102", Addr: "127.0.0.1:9101", Voter: true},
				{ID: "q-peer-2", RaftAddr: "127.0.0.1:9202", Addr: "127.0.0.1:9201", Voter: true},
			},
			KeyTTL: 24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, noBootPeers.Validate())
		npDef := noBootPeers.withDefaults()
		require.NoError(t, npDef.Validate())
		require.Equal(t, percentOf(64*GiB, 15), npDef.Tuning.KVCacheBytes)
		npPlan, npRunIdx, err := npDef.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Zero(t, npRunIdx)
		require.Equal(t, percentOf(64*GiB, 45), npPlan.NodeQueueArenaBudgetBytes)
		require.Equal(t, percentOf(64*GiB, 5), npPlan.NodeQueueFinalizeBudgetBytes)
	})

	t.Run("all_kinds_zero_run_shards_does_not_reserve_phantom_run_index", func(t *testing.T) {
		kvOnlyCount := Config{
			NodeID:            "all-kinds-kv-only",
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			KVShardCount:      32,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, kvOnlyCount.Validate())
		kvDef := kvOnlyCount.withDefaults()
		require.Zero(t, kvDef.Tuning.RunIndexBudgetBytes)
		kvPlan, kvRunIdx, err := kvDef.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Zero(t, kvRunIdx)
		require.Zero(t, kvPlan.NodeRunArenaBudgetBytes)

		qOnlyCount := Config{
			NodeID:            "all-kinds-q-only",
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			QueueShardCount:   32,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, qOnlyCount.Validate())
		qDef := qOnlyCount.withDefaults()
		require.Zero(t, qDef.Tuning.RunIndexBudgetBytes)
		qPlan, qRunIdx, err := qDef.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Zero(t, qRunIdx)
		require.Equal(t, percentOf(64*GiB, 45), qPlan.NodeQueueArenaBudgetBytes)
	})

	t.Run("kv_mem_engine_and_queue_mem_cold_index_align_budgets", func(t *testing.T) {
		// Queue + KV with KVUseMemEngine=true -> Queue gets 45% arena and 15% ColdIndex (not 39% / 20%).
		qMemKV := Config{
			NodeID:      "q-memkv",
			BindAddr:    "127.0.0.1:0",
			RaftAddr:    "127.0.0.1:0",
			DataDir:     t.TempDir(),
			ShardKinds:  cluster.NewShardKindSet(cluster.ShardKindQueue, cluster.ShardKindKV),
			NoBootstrap: true,
			KeyTTL:      24 * time.Hour,
			Tuning: TuningConfig{
				KVUseMemEngine: true,
			},
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, qMemKV.Validate())
		qMemKVDef := qMemKV.withDefaults()
		require.Equal(t, percentOf(64*GiB, 15), qMemKVDef.Tuning.KVCacheBytes)
		qMemKVPlan, _, err := qMemKVDef.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Equal(t, percentOf(64*GiB, 45), qMemKVPlan.NodeQueueArenaBudgetBytes)

		// Queue + Run with QueueUseMemColdIndex=true -> no ColdIndex Pebble cache reserved.
		runMemCold := Config{
			NodeID:      "run-q-memcold",
			BindAddr:    "127.0.0.1:0",
			RaftAddr:    "127.0.0.1:0",
			DataDir:     t.TempDir(),
			ShardKinds:  cluster.NewShardKindSet(cluster.ShardKindRun, cluster.ShardKindQueue),
			NoBootstrap: true,
			KeyTTL:      24 * time.Hour,
			Tuning: TuningConfig{
				QueueUseMemColdIndex: true,
			},
			Admission: AdmissionConfig{
				NodeMemoryTotalBytes: 64 * GiB,
			},
		}
		require.NoError(t, runMemCold.Validate())
		rmDef := runMemCold.withDefaults()
		rmPlan, _, err := rmDef.planNodeMemoryBudget()
		require.NoError(t, err)
		require.Equal(t, percentOf(64*GiB, 31), rmPlan.NodeRunArenaBudgetBytes)
		require.Equal(t, percentOf(64*GiB, 18), rmPlan.NodeQueueArenaBudgetBytes)
	})
}
