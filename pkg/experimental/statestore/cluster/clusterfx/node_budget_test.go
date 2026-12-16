package clusterfx

import (
	"context"
	"runtime/debug"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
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

		require.Equal(t, wantPlan.RecommendedGoMemLimit, debug.SetMemoryLimit(-1))
		curGC := debug.SetGCPercent(-1)
		debug.SetGCPercent(curGC)
		require.Equal(t, prevGC, curGC, "startup must never modify GOGC")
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
				NodeMemoryTotalBytes: 64 << 30,
			},
		}
	}

	t.Run("default_256x4_on_64GiB_3_nodes_RF3_passes_and_auto_sizes_pebble_caches", func(t *testing.T) {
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

		// Default zero Pebble caches auto-size to exact required memtable + block cache floors.
		def := cfg.withDefaults()
		wantKVCache := int64(256)*2*int64(cluster.DefaultKVMemTableBytes) +
			int64(256)*2*int64(cluster.DefaultQueueColdIndexMemTableBytes) +
			cluster.DefaultMinKVBlockCacheBytes
		wantIdemCache := int64(256)*2*cluster.DefaultIdemPebbleMemTableBytes +
			cluster.DefaultMinIdemBlockCacheBytes
		require.Equal(t, wantKVCache, def.Tuning.KVCacheBytes)
		require.Equal(t, wantIdemCache, def.Tuning.IdemPebbleCacheBytes)
		require.NoError(t, def.Validate())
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

				// Verify the resolved caches pass mount-time Pebble budget validation for 100+ shards.
				require.NoError(t, cluster.ValidateSharedPebbleCacheBudget(
					def.Tuning.KVCacheBytes,
					cluster.DefaultMinKVBlockCacheBytes,
					120,
					int64(cluster.DefaultKVMemTableBytes),
					0,
					0,
				))
				require.NoError(t, cluster.ValidateSharedPebbleCacheBudget(
					def.Tuning.KVCacheBytes,
					cluster.DefaultMinKVBlockCacheBytes,
					100,
					int64(cluster.DefaultKVMemTableBytes),
					100,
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
				KVCacheBytes:         512 << 20,
				IdemPebbleCacheBytes: 64 << 20,
			},
		}
		require.NoError(t, cfg.Validate())

		kvResolved, err := cfg.resolvedKVCacheBytes()
		require.NoError(t, err)
		idemResolved, err := cfg.resolvedIdemPebbleCacheBytes()
		require.NoError(t, err)
		require.Equal(t, int64(512<<20), kvResolved)
		require.Equal(t, int64(64<<20), idemResolved)

		def := cfg.withDefaults()
		require.Equal(t, int64(512<<20), def.Tuning.KVCacheBytes)
		require.Equal(t, int64(64<<20), def.Tuning.IdemPebbleCacheBytes)
	})
}
