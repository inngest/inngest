package cluster

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/stretchr/testify/require"
)

func TestMemLimitCgroupV2Parsing(t *testing.T) {
	t.Run("max_unlimited", func(t *testing.T) {
		v, ok := parseCgroupV2MemoryMax([]byte("max\n"))
		require.False(t, ok)
		require.Zero(t, v)
	})

	t.Run("valid_numeric", func(t *testing.T) {
		v, ok := parseCgroupV2MemoryMax([]byte("  4294967296\n"))
		require.True(t, ok)
		require.Equal(t, int64(4<<30), v)
	})

	t.Run("huge_sentinel_ignored", func(t *testing.T) {
		v, ok := parseCgroupV2MemoryMax([]byte("9223372036854771712\n"))
		require.False(t, ok)
		require.Zero(t, v)
	})

	t.Run("malformed_or_non_positive", func(t *testing.T) {
		for _, in := range []string{"", "   ", "0", "-1024", "not-a-number", "123abc"} {
			v, ok := parseCgroupV2MemoryMax([]byte(in))
			require.False(t, ok, "input=%q", in)
			require.Zero(t, v, "input=%q", in)
		}
	})
}

func TestMemLimitCgroupV1Parsing(t *testing.T) {
	t.Run("valid_numeric", func(t *testing.T) {
		v, ok := parseCgroupV1MemoryLimit([]byte("2147483648\n"))
		require.True(t, ok)
		require.Equal(t, int64(2<<30), v)
	})

	t.Run("huge_sentinel_ignored", func(t *testing.T) {
		// Linux cgroup v1 unlimited sentinel: ~PAGE_ALIGN(LLONG_MAX)
		v, ok := parseCgroupV1MemoryLimit([]byte("9223372036854771712\n"))
		require.False(t, ok)
		require.Zero(t, v)

		// Boundary at 1<<60 is also rejected as sentinel.
		v, ok = parseCgroupV1MemoryLimit([]byte("1152921504606846976\n"))
		require.False(t, ok)
		require.Zero(t, v)
	})

	t.Run("malformed_or_zero", func(t *testing.T) {
		for _, in := range []string{"", "0", "-1", "max", "abc"} {
			v, ok := parseCgroupV1MemoryLimit([]byte(in))
			require.False(t, ok, "input=%q", in)
			require.Zero(t, v, "input=%q", in)
		}
	})
}

func TestMemLimitProcMemInfoParsing(t *testing.T) {
	sample := []byte(`MemTotal:       16384000 kB
MemFree:         4096000 kB
MemAvailable:    8192000 kB
`)
	v, ok := parseProcMemInfoTotal(sample)
	require.True(t, ok)
	require.Equal(t, int64(16384000)*1024, v)

	t.Run("malformed_and_missing", func(t *testing.T) {
		for _, in := range []string{
			"",
			"MemFree: 1000 kB\n",
			"MemTotal:\n",
			"MemTotal: 0 kB\n",
			"MemTotal: -10 kB\n",
			"MemTotal: 100 bogus\n",
			"MemTotal: 999999999999999999999 kB\n",
		} {
			v, ok := parseProcMemInfoTotal([]byte(in))
			require.False(t, ok, "input=%q", in)
			require.Zero(t, v, "input=%q", in)
		}
	})
}

func TestMemLimitEffectiveClampingAndAutoBudget(t *testing.T) {
	// Cgroup v2 smaller than host RAM -> uses cgroup v2.
	require.Equal(t, int64(4<<30), effectiveMemoryLimit(16<<30, 4<<30, 8<<30))
	// Cgroup v2 larger than host RAM -> clamped to host RAM.
	require.Equal(t, int64(8<<30), effectiveMemoryLimit(8<<30, 32<<30, 0))
	// Cgroup v2 absent -> falls back to cgroup v1, clamped by host RAM.
	require.Equal(t, int64(2<<30), effectiveMemoryLimit(16<<30, 0, 2<<30))
	require.Equal(t, int64(4<<30), effectiveMemoryLimit(4<<30, 0, 16<<30))
	// Neither cgroup set -> falls back to host RAM.
	require.Equal(t, int64(16<<30), effectiveMemoryLimit(16<<30, 0, 0))
	// Host RAM unknown -> uses cgroup directly.
	require.Equal(t, int64(4<<30), effectiveMemoryLimit(0, 4<<30, 0))
	// All unknown -> 0.
	require.Equal(t, int64(0), effectiveMemoryLimit(0, 0, 0))

	// Auto budget math: 40% with MinAutoRunIndexBudgetBytes floor and no overflow.
	require.Equal(t, MinAutoRunIndexBudgetBytes, autoRunIndexBudgetForMemory(0))
	require.Equal(t, MinAutoRunIndexBudgetBytes, autoRunIndexBudgetForMemory(-1))
	require.Equal(t, MinAutoRunIndexBudgetBytes, autoRunIndexBudgetForMemory(100<<20)) // 40 MiB < 64 MiB floor
	require.Equal(t, int64(4*(1<<30)), autoRunIndexBudgetForMemory(10<<30))            // 40% of 10 GiB = 4 GiB
	require.Greater(t, autoRunIndexBudgetForMemory(math.MaxInt64), int64(0))

	// Live platform check on macOS/Linux.
	detected := DetectSystemMemoryBytes()
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		require.Greater(t, detected, int64(0))
	}
	autoBudget := DefaultAutoRunIndexBudgetBytes()
	require.GreaterOrEqual(t, autoBudget, MinAutoRunIndexBudgetBytes)
	if detected > 0 {
		require.Equal(t, autoRunIndexBudgetForMemory(detected), autoBudget)
	}
}

func TestDetectCgroupMemoryFromFS(t *testing.T) {
	writeFile := func(t *testing.T, path, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	const hostRAM int64 = 64 << 30 // 64 GiB

	t.Run("v2_parent_slice_limit_with_leaf_max", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(root, "proc_self_cgroup")
		cgRoot := filepath.Join(root, "cgroup")

		writeFile(t, procCgroup, "0::/kubepods.slice/kubepods-burstable.slice/pod123.slice/container.scope\n")
		writeFile(t, filepath.Join(cgRoot, "memory.max"), "max\n")
		writeFile(t, filepath.Join(cgRoot, "kubepods.slice/memory.max"), "32212254720\n")                         // 30 GiB
		writeFile(t, filepath.Join(cgRoot, "kubepods.slice/kubepods-burstable.slice/memory.max"), "8589934592\n") // 8 GiB
		writeFile(t, filepath.Join(cgRoot, "kubepods.slice/kubepods-burstable.slice/pod123.slice/memory.max"), "max\n")
		writeFile(t, filepath.Join(cgRoot, "kubepods.slice/kubepods-burstable.slice/pod123.slice/container.scope/memory.max"), "max\n")

		got := detectCgroupMemoryFromFS(procCgroup, cgRoot, hostRAM)
		require.Equal(t, int64(8<<30), got)
	})

	t.Run("v2_nested_child_smaller_than_parent", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(root, "proc_self_cgroup")
		cgRoot := filepath.Join(root, "cgroup")

		writeFile(t, procCgroup, "0::/system.slice/app.service\n")
		writeFile(t, filepath.Join(cgRoot, "system.slice/memory.max"), "16106127360\n")            // 15 GiB
		writeFile(t, filepath.Join(cgRoot, "system.slice/app.service/memory.max"), "2147483648\n") // 2 GiB

		got := detectCgroupMemoryFromFS(procCgroup, cgRoot, hostRAM)
		require.Equal(t, int64(2<<30), got)
	})

	t.Run("v1_hierarchical_memory_limit_smaller_than_limit_in_bytes", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(root, "proc_self_cgroup")
		cgRoot := filepath.Join(root, "cgroup")

		writeFile(t, procCgroup, "5:cpu,memory:/kubepods/pod1/c1\n")
		leaf := filepath.Join(cgRoot, "memory/kubepods/pod1/c1")
		writeFile(t, filepath.Join(leaf, "memory.limit_in_bytes"), "9223372036854771712\n") // unlimited sentinel
		writeFile(t, filepath.Join(leaf, "memory.stat"), "cache 100\nhierarchical_memory_limit 4294967296\nrss 50\n")

		got := detectCgroupMemoryFromFS(procCgroup, cgRoot, hostRAM)
		require.Equal(t, int64(4<<30), got)
	})

	t.Run("v1_container_namespace_root_fallback", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(root, "proc_self_cgroup")
		cgRoot := filepath.Join(root, "cgroup")

		// Host path in /proc/self/cgroup does not exist under mounted /sys/fs/cgroup/memory;
		// walking up reaches /sys/fs/cgroup/memory/memory.limit_in_bytes.
		writeFile(t, procCgroup, "4:memory:/docker/abcdef123456\n")
		writeFile(t, filepath.Join(cgRoot, "memory/memory.limit_in_bytes"), "3221225472\n") // 3 GiB

		got := detectCgroupMemoryFromFS(procCgroup, cgRoot, hostRAM)
		require.Equal(t, int64(3<<30), got)
	})

	t.Run("all_unlimited_falls_back_to_host_ram", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(root, "proc_self_cgroup")
		cgRoot := filepath.Join(root, "cgroup")

		writeFile(t, procCgroup, "0::/user.slice\n")
		writeFile(t, filepath.Join(cgRoot, "memory.max"), "max\n")
		writeFile(t, filepath.Join(cgRoot, "user.slice/memory.max"), "max\n")

		got := detectCgroupMemoryFromFS(procCgroup, cgRoot, hostRAM)
		require.Equal(t, hostRAM, got)
	})
}

func TestValidateIdemPebbleCacheBudget(t *testing.T) {
	const MiB = int64(1 << 20)

	// 4 shards * 2 * 8 MiB memtables + 32 MiB min block cache = 96 MiB required.
	require.NoError(t, ValidateIdemPebbleCacheBudget(128*MiB, DefaultMinIdemBlockCacheBytes, 4, DefaultIdemPebbleMemTableBytes))
	require.NoError(t, ValidateIdemPebbleCacheBudget(96*MiB, DefaultMinIdemBlockCacheBytes, 4, DefaultIdemPebbleMemTableBytes))
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(96*MiB-1, DefaultMinIdemBlockCacheBytes, 4, DefaultIdemPebbleMemTableBytes), statestore.ErrInvalidArg)

	// 64 MiB for 4 shards leaves 0 block cache -> rejected.
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(64*MiB, DefaultMinIdemBlockCacheBytes, 4, DefaultIdemPebbleMemTableBytes), statestore.ErrInvalidArg)

	// Zero replicas still enforces minBlockCacheBytes.
	require.NoError(t, ValidateIdemPebbleCacheBudget(32*MiB, DefaultMinIdemBlockCacheBytes, 0, 0))
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(32*MiB-1, DefaultMinIdemBlockCacheBytes, 0, 0), statestore.ErrInvalidArg)

	// Invalid / negative / overflow arguments.
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(0, 0, 0, 0), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(-1, 0, 0, 0), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(128*MiB, -1, 0, 0), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(128*MiB, 0, -1, 8*MiB), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(128*MiB, 0, 1, 0), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(128*MiB, 0, 1, -1), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(math.MaxInt64, 0, 1, math.MaxInt64), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(math.MaxInt64, 0, 4, math.MaxInt64/4), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateIdemPebbleCacheBudget(math.MaxInt64, math.MaxInt64, 1, 8*MiB), statestore.ErrInvalidArg)
}

func TestNodeMemoryBudgetScalingAndValidation(t *testing.T) {
	const (
		MiB = int64(1 << 20)
		GiB = int64(1 << 30)
	)

	type ramShardsCase struct {
		ram         int64
		shardCounts []int
	}
	matrix := []ramShardsCase{
		{ram: 16 * GiB, shardCounts: []int{1, 16, 256}},
		{ram: 64 * GiB, shardCounts: []int{1, 16, 256, 2048}},
		{ram: 256 * GiB, shardCounts: []int{1, 16, 256, 2048}},
	}

	for _, tc := range matrix {
		ram := tc.ram
		for _, total := range tc.shardCounts {
			// Distribute shards across all 4 kinds (for total=1, mount 1 Run shard).
			var runR, queueR, kvR, idemR int
			if total == 1 {
				runR = 1
			} else {
				runR = total / 4
				queueR = total / 4
				kvR = total / 4
				idemR = total - runR - queueR - kvR
			}

			for _, pebbleOffHeap := range []bool{true, false} {
				cfg := NodeMemoryBudgetConfig{
					NodeTotalBytes: ram,
					RunReplicas:    runR,
					QueueReplicas:  queueR,
					KVReplicas:     kvR,
					IdemReplicas:   idemR,
				}
				plan, err := planNodeMemoryBudget(cfg, pebbleOffHeap)
				require.NoError(t, err, "ram=%dGiB shards=%d pebbleOffHeap=%v", ram/GiB, total, pebbleOffHeap)
				require.Equal(t, ram, plan.NodeTotalBytes)
				require.GreaterOrEqual(t, plan.RecommendedGoMemLimit, MinGoMemLimitBytes)
				require.LessOrEqual(t, plan.OffHeapReservedBytes+plan.RecommendedGoMemLimit, ram)
				require.LessOrEqual(t, plan.GoHeapReservedBytes, plan.RecommendedGoMemLimit)
				require.LessOrEqual(t, plan.OffHeapReservedBytes, percentOf(ram, maxOffHeapReservePercent))
				require.LessOrEqual(t, plan.OffHeapReservedBytes+plan.GoHeapReservedBytes, percentOf(ram, maxTotalReservePercent))
				require.Greater(t, plan.NodeTailBudgetBytes, int64(0))
				require.Greater(t, plan.NodeStagingBudgetBytes, int64(0))

				if runR > 0 {
					require.GreaterOrEqual(t, plan.NodeRunArenaBudgetBytes, int64(runR)*MinPerShardRunArenaBytes)
					require.GreaterOrEqual(t, plan.PerShardRunArenaBytes, MinPerShardRunArenaBytes)
					require.LessOrEqual(t, plan.PerShardRunArenaBytes, DefaultPerShardMaxRunArenaBytes)
					require.Zero(t, plan.PerShardRunArenaBytes%MinPerShardArenaBytes, "Run arena cap must be 4 MiB aligned")
				} else {
					require.Zero(t, plan.NodeRunArenaBudgetBytes)
					require.Zero(t, plan.PerShardRunArenaBytes)
				}
				if queueR > 0 {
					require.GreaterOrEqual(t, plan.NodeQueueArenaBudgetBytes, int64(queueR)*MinPerShardQueueArenaBytes)
					require.GreaterOrEqual(t, plan.PerShardQueueArenaBytes, MinPerShardQueueArenaBytes)
					require.LessOrEqual(t, plan.PerShardQueueArenaBytes, DefaultPerShardMaxQueueArenaBytes)
					require.GreaterOrEqual(t, plan.NodeQueueFinalizeBudgetBytes, int64(queueR)*MinPerShardQueueFinalizePoolBytes)
					require.GreaterOrEqual(t, plan.PerShardQueueFinalizePoolBytes, MinPerShardQueueFinalizePoolBytes)
					require.LessOrEqual(t, plan.PerShardQueueFinalizePoolBytes, DefaultQueueFinalizePoolPerShardBytes)
					require.LessOrEqual(t, int64(queueR)*plan.PerShardQueueFinalizePoolBytes, plan.NodeQueueFinalizeBudgetBytes)
				} else {
					require.Zero(t, plan.NodeQueueArenaBudgetBytes)
					require.Zero(t, plan.PerShardQueueArenaBytes)
					require.Zero(t, plan.NodeQueueFinalizeBudgetBytes)
					require.Zero(t, plan.PerShardQueueFinalizePoolBytes)
				}
				require.GreaterOrEqual(t, plan.PerShardTailMaxBytes, MinPerShardTailBytes)
				require.LessOrEqual(t, plan.PerShardTailMaxBytes, MaxPerShardTailBytes)
				require.GreaterOrEqual(t, plan.PerShardStagingMaxBytes, MinPerShardStagingBytes)
				require.LessOrEqual(t, plan.PerShardStagingMaxBytes, MaxPerShardStagingBytes)
			}
		}
	}

	t.Run("rejects_4096_shards_on_small_ram_post_clamp", func(t *testing.T) {
		for _, ram := range []int64{4 * GiB, 16 * GiB} {
			cfg := NodeMemoryBudgetConfig{
				NodeTotalBytes: ram,
				RunReplicas:    1024,
				QueueReplicas:  1024,
				KVReplicas:     1024,
				IdemReplicas:   1024,
			}
			_, err := PlanNodeMemoryBudget(cfg)
			require.ErrorIs(t, err, statestore.ErrInvalidArg, "ram=%dGiB with 4096 shards must be rejected", ram/GiB)
		}
	})

	t.Run("rejects_tiny_100MiB_container_never_exceeds_total_with_gomemlimit", func(t *testing.T) {
		// Default budgets on 100 MiB exceed total RAM.
		_, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes: 100 * MiB,
			RunReplicas:    1,
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)

		// Even with tiny explicit budgets fitting under 65% off-heap and 90% total,
		// availForGo = 100 - 60 = 40 MiB < MinGoMemLimitBytes (64 MiB) must be rejected
		// instead of returning offHeap + RecommendedGoMemLimit > nodeTotal.
		_, err = PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:          100 * MiB,
			RunReplicas:             1,
			NodeRunArenaBudgetBytes: 60 * MiB,
			NodeTailBudgetBytes:     1 * MiB,
			NodeStagingBudgetBytes:  1 * MiB,
			WALMaxPendingBytes:      1 * MiB,
			ReplNodeByteBudgetBytes: 1 * MiB,
			BulkRecvBudgetBytes:     1 * MiB,
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "minimum GOMEMLIMIT")
	})

	t.Run("rejects_go_heap_exceeding_recommended_gomemlimit", func(t *testing.T) {
		// offHeap = 0, totalReserved = goHeap = 14 GiB (87.5% <= 90%), but
		// recommendedGoMemLimit = 85% of 16 GiB = 13.6 GiB < 14 GiB -> must reject.
		_, err := planNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:          16 * GiB,
			NodeTailBudgetBytes:     7 * GiB,
			NodeStagingBudgetBytes:  6 * GiB,
			WALMaxPendingBytes:      64 * MiB,
			ReplNodeByteBudgetBytes: 512 * MiB,
			BulkRecvBudgetBytes:     512 * MiB,
		}, true)
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "exceeds recommended GOMEMLIMIT")

		// Under CGO=0 (pebbleOffHeap=false), Pebble caches count against Go heap and
		// must also be rejected if they push GoHeapReservedBytes above RecommendedGoMemLimit.
		_, err = planNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:          16 * GiB,
			KVReplicas:              4,
			KVCacheBytes:            12 * GiB,
			NodeTailBudgetBytes:     1 * GiB,
			NodeStagingBudgetBytes:  1 * GiB,
			WALMaxPendingBytes:      64 * MiB,
			ReplNodeByteBudgetBytes: 64 * MiB,
			BulkRecvBudgetBytes:     64 * MiB,
		}, false)
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "exceeds recommended GOMEMLIMIT")
	})

	t.Run("derive_per_shard_memory_caps_helper", func(t *testing.T) {
		// 150 MiB / 4 = 37.5 MiB -> Run floors to 4 MiB alignment (36 MiB >= 32 MiB floor);
		// 30 MiB / 4 = 7.5 MiB -> Queue keeps 7.5 MiB (>= 4 MiB floor).
		runCap, qCap, tailCap := DerivePerShardMemoryCaps(
			150*MiB, 30*MiB, 16*MiB,
			64*MiB, 16*MiB,
			4, 4, 8,
		)
		require.Equal(t, int64(36*MiB), runCap)
		require.Equal(t, int64(30*MiB/4), qCap)
		require.Equal(t, int64(2*MiB), tailCap)

		// Below-floor budgets clamp to split Run (32 MiB) vs Queue (4 MiB) floors.
		runFloor, qFloor, tailFloor := DerivePerShardMemoryCaps(
			32*MiB, 4*MiB, 2*MiB,
			64*MiB, 16*MiB,
			4, 4, 8,
		)
		require.Equal(t, MinPerShardRunArenaBytes, runFloor)
		require.Equal(t, MinPerShardQueueArenaBytes, qFloor)
		require.Equal(t, MinPerShardTailBytes, tailFloor)

		// Finalize & staging cap helper honors per-shard floors and ceilings.
		finCap, stgCap := DerivePerShardFinalizeAndStagingCaps(20*MiB, 24*MiB, 16*MiB, 4, 8)
		require.Equal(t, int64(5*MiB), finCap)
		require.Equal(t, int64(3*MiB), stgCap)
		finFloor, stgFloor := DerivePerShardFinalizeAndStagingCaps(1*MiB, 1*MiB, 16*MiB, 4, 8)
		require.Equal(t, MinPerShardQueueFinalizePoolBytes, finFloor)
		require.Equal(t, MinPerShardStagingBytes, stgFloor)

		// Zero budgets yield zero caps without panicking.
		r0, q0, t0 := DerivePerShardMemoryCaps(0, 0, 0, 0, 0, 4, 4, 8)
		require.Zero(t, r0)
		require.Zero(t, q0)
		require.Zero(t, t0)
		f0, s0 := DerivePerShardFinalizeAndStagingCaps(0, 0, 0, 4, 8)
		require.Zero(t, f0)
		require.Zero(t, s0)
	})

	t.Run("cgo_vs_nocgo_pebble_cache_accounting", func(t *testing.T) {
		cfg := NodeMemoryBudgetConfig{
			NodeTotalBytes:       16 * GiB,
			RunReplicas:          4,
			QueueReplicas:        4,
			KVReplicas:           4,
			IdemReplicas:         4,
			KVCacheBytes:         1 * GiB,
			IdemPebbleCacheBytes: 128 * MiB,
		}
		cgoPlan, err := planNodeMemoryBudget(cfg, true)
		require.NoError(t, err)
		noCgoPlan, err := planNodeMemoryBudget(cfg, false)
		require.NoError(t, err)

		cacheTotal := cfg.KVCacheBytes + cfg.IdemPebbleCacheBytes
		require.Equal(t, cacheTotal, cgoPlan.OffHeapReservedBytes-noCgoPlan.OffHeapReservedBytes)
		require.Equal(t, cacheTotal, noCgoPlan.GoHeapReservedBytes-cgoPlan.GoHeapReservedBytes)
		require.Equal(t, cgoPlan.OffHeapReservedBytes+cgoPlan.GoHeapReservedBytes, noCgoPlan.OffHeapReservedBytes+noCgoPlan.GoHeapReservedBytes)
		require.Greater(t, noCgoPlan.RecommendedGoMemLimit, cgoPlan.RecommendedGoMemLimit)
	})

	t.Run("goroutine_stack_reserve_matches_shard_kinds", func(t *testing.T) {
		baseCfg := NodeMemoryBudgetConfig{
			NodeTotalBytes: 64 * GiB,
		}
		basePlan, err := PlanNodeMemoryBudget(baseCfg)
		require.NoError(t, err)

		withShards := baseCfg
		withShards.RunReplicas = 10
		withShards.KVReplicas = 20
		withShards.QueueReplicas = 30
		withShards.IdemReplicas = 40
		shardPlan, err := PlanNodeMemoryBudget(withShards)
		require.NoError(t, err)

		wantDelta := int64(20+30+40)*GoroutineReservePerPebbleShardBytes + int64(10)*GoroutineReservePerRunShardBytes
		require.Equal(t, wantDelta, shardPlan.GoHeapReservedBytes-basePlan.GoHeapReservedBytes)
	})

	t.Run("rejects_impossible_off_heap_budget_over_65_percent", func(t *testing.T) {
		cfg := NodeMemoryBudgetConfig{
			NodeTotalBytes:          16 * GiB,
			RunReplicas:             16,
			NodeRunArenaBudgetBytes: 11 * GiB, // 68.75% > 65%
		}
		_, err := PlanNodeMemoryBudget(cfg)
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "off-heap")
	})

	t.Run("rejects_impossible_combined_budget_over_90_percent", func(t *testing.T) {
		cfg := NodeMemoryBudgetConfig{
			NodeTotalBytes:          16 * GiB,
			RunReplicas:             16,
			NodeRunArenaBudgetBytes: 10 * GiB, // 62.5% <= 65%
			NodeTailBudgetBytes:     3 * GiB,
			NodeStagingBudgetBytes:  3 * GiB, // combined > 100% > 90%
		}
		_, err := PlanNodeMemoryBudget(cfg)
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "total memory reservation")
	})

	t.Run("rejects_negative_and_overflow_args", func(t *testing.T) {
		_, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{NodeTotalBytes: -1})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)

		_, err = PlanNodeMemoryBudget(NodeMemoryBudgetConfig{NodeTotalBytes: 16 * GiB, RunReplicas: -1})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)

		_, err = PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:          16 * GiB,
			NodeRunArenaBudgetBytes: math.MaxInt64,
			RunIndexBudgetBytes:     1,
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
	})
}

func TestApplyGoMemLimit(t *testing.T) {
	prevLimit := debug.SetMemoryLimit(-1)
	prevGC := debug.SetGCPercent(-1)
	debug.SetGCPercent(prevGC)
	t.Cleanup(func() {
		debug.SetMemoryLimit(prevLimit)
		debug.SetGCPercent(prevGC)
	})

	t.Run("respects_explicit_GOMEMLIMIT_env", func(t *testing.T) {
		const baseline int64 = 512 << 20
		debug.SetMemoryLimit(baseline)
		t.Setenv("GOMEMLIMIT", "4GiB")

		applied, skipped := ApplyGoMemLimit(256 << 20)
		require.True(t, skipped)
		require.Zero(t, applied)
		require.Equal(t, baseline, debug.SetMemoryLimit(-1))

		curGC := debug.SetGCPercent(-1)
		debug.SetGCPercent(curGC)
		require.Equal(t, prevGC, curGC, "ApplyGoMemLimit must never modify GOGC")
	})

	t.Run("applies_when_env_unset_without_touching_GOGC", func(t *testing.T) {
		t.Setenv("GOMEMLIMIT", "")
		const target int64 = 384 << 20

		applied, skipped := ApplyGoMemLimit(target)
		require.False(t, skipped)
		require.Equal(t, target, applied)
		require.Equal(t, target, debug.SetMemoryLimit(-1))

		curGC := debug.SetGCPercent(-1)
		debug.SetGCPercent(curGC)
		require.Equal(t, prevGC, curGC, "ApplyGoMemLimit must never modify GOGC")
	})

	t.Run("non_positive_limit_is_noop", func(t *testing.T) {
		t.Setenv("GOMEMLIMIT", "")
		const baseline int64 = 512 << 20
		debug.SetMemoryLimit(baseline)

		applied, skipped := ApplyGoMemLimit(0)
		require.False(t, skipped)
		require.Zero(t, applied)
		require.Equal(t, baseline, debug.SetMemoryLimit(-1))
	})
}

func TestPlanNodeMemoryBudgetRejectsUnderFloorInsteadOfRaising(t *testing.T) {
	const (
		KiB = int64(1 << 10)
		MiB = int64(1 << 20)
		GiB = int64(1 << 30)
	)

	// Verify split floor constants.
	require.Equal(t, int64(32*MiB), MinPerShardRunArenaBytes)
	require.Equal(t, int64(4*MiB), MinPerShardQueueArenaBytes)
	require.Equal(t, int64(1*MiB), MinPerShardQueueFinalizePoolBytes)

	t.Run("64GiB_with_4096_run_replicas_fails_startup", func(t *testing.T) {
		// 25% of 64 GiB = 16 GiB; 16 GiB / 4096 = 4 MiB < 32 MiB Run floor -> MUST fail!
		_, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes: 64 * GiB,
			RunReplicas:    4096,
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "per-shard run arena budget")
	})

	t.Run("run_arena_32MiB_floor_boundary", func(t *testing.T) {
		// 4 Run replicas with 124 MiB -> 31 MiB -> floors to 28 MiB < 32 MiB -> rejected.
		_, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:          16 * GiB,
			RunReplicas:             4,
			NodeRunArenaBudgetBytes: 124 * MiB,
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "per-shard run arena budget")

		// 4 Run replicas with 128 MiB -> 32 MiB == floor -> accepted.
		plan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:          16 * GiB,
			RunReplicas:             4,
			NodeRunArenaBudgetBytes: 128 * MiB,
		})
		require.NoError(t, err)
		require.Equal(t, int64(32*MiB), plan.PerShardRunArenaBytes)
	})

	t.Run("queue_arena_4MiB_floor_boundary", func(t *testing.T) {
		_, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:            16 * GiB,
			QueueReplicas:             4,
			NodeQueueArenaBudgetBytes: 12 * MiB, // 3 MiB/shard < 4 MiB floor
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "per-shard queue arena budget")

		plan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:            16 * GiB,
			QueueReplicas:             4,
			NodeQueueArenaBudgetBytes: 16 * MiB, // 4 MiB/shard == floor
		})
		require.NoError(t, err)
		require.Equal(t, int64(4*MiB), plan.PerShardQueueArenaBytes)
	})

	t.Run("queue_finalize_pool_1MiB_floor_and_exact_reservation", func(t *testing.T) {
		_, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:            16 * GiB,
			QueueReplicas:             4,
			QueueFinalizePoolMaxBytes: 2 * MiB, // 512 KiB/shard < 1 MiB floor
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "per-shard queue finalize pool budget")

		plan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:            16 * GiB,
			QueueReplicas:             4,
			QueueFinalizePoolMaxBytes: 4 * MiB, // 1 MiB/shard == floor
		})
		require.NoError(t, err)
		require.Equal(t, int64(4*MiB), plan.NodeQueueFinalizeBudgetBytes)
		require.Equal(t, int64(1*MiB), plan.PerShardQueueFinalizePoolBytes)

		// Default 4 Queue replicas on 64 GiB reserves exact 4 * 16 MiB = 64 MiB.
		defaultPlan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes: 64 * GiB,
			QueueReplicas:  4,
		})
		require.NoError(t, err)
		require.Equal(t, int64(64*MiB), defaultPlan.NodeQueueFinalizeBudgetBytes)
		require.Equal(t, DefaultQueueFinalizePoolPerShardBytes, defaultPlan.PerShardQueueFinalizePoolBytes)
		require.Equal(t, defaultPlan.NodeQueueFinalizeBudgetBytes, int64(4)*defaultPlan.PerShardQueueFinalizePoolBytes)

		// 512 Queue replicas on 64 GiB caps node finalize budget at 5% (3.2 GiB)
		// and derives per-shard <= 16 MiB such that replicas * perShard <= budget.
		densePlan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes: 64 * GiB,
			QueueReplicas:  512,
		})
		require.NoError(t, err)
		require.Equal(t, percentOf(64*GiB, defaultNodeQueueFinalizeBudgetPercent), densePlan.NodeQueueFinalizeBudgetBytes)
		require.GreaterOrEqual(t, densePlan.PerShardQueueFinalizePoolBytes, MinPerShardQueueFinalizePoolBytes)
		require.Less(t, densePlan.PerShardQueueFinalizePoolBytes, DefaultQueueFinalizePoolPerShardBytes)
		require.LessOrEqual(t, int64(512)*densePlan.PerShardQueueFinalizePoolBytes, densePlan.NodeQueueFinalizeBudgetBytes)
	})

	t.Run("tail_and_staging_1MiB_floor_boundaries", func(t *testing.T) {
		_, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:      16 * GiB,
			KVReplicas:          4,
			NodeTailBudgetBytes: 2 * MiB, // 512 KiB/shard < 1 MiB floor
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "per-shard tail budget")

		_, err = PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:         16 * GiB,
			KVReplicas:             4,
			NodeStagingBudgetBytes: 2 * MiB, // 512 KiB/shard < 1 MiB floor
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "per-shard staging budget")

		plan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:         16 * GiB,
			KVReplicas:             4,
			NodeTailBudgetBytes:    4 * MiB,
			NodeStagingBudgetBytes: 4 * MiB,
		})
		require.NoError(t, err)
		require.Equal(t, int64(1*MiB), plan.PerShardTailMaxBytes)
		require.Equal(t, int64(1*MiB), plan.PerShardStagingMaxBytes)
		require.Equal(t, int64(512*KiB)*2, MinPerShardTailBytes)
	})
}

func TestPlanNodeMemoryBudgetJoiningNodeReservesFullNodeBudget(t *testing.T) {
	const GiB = int64(1 << 30)

	base := NodeMemoryBudgetConfig{
		NodeTotalBytes:       64 * GiB,
		RunReplicas:          1,
		QueueReplicas:        1,
		KVReplicas:           1,
		IdemReplicas:         1,
		KVCacheBytes:         DefaultKVCacheBytes,
		IdemPebbleCacheBytes: DefaultIdemPebbleCacheBytes,
	}

	knownPlan, err := PlanNodeMemoryBudget(base)
	require.NoError(t, err)
	// Known 1-replica node caps Run arena to 512 MiB, Queue to 256 MiB, Finalize to 16 MiB.
	require.Equal(t, DefaultPerShardMaxRunArenaBytes, knownPlan.NodeRunArenaBudgetBytes)
	require.Equal(t, DefaultPerShardMaxQueueArenaBytes, knownPlan.NodeQueueArenaBudgetBytes)
	require.Equal(t, DefaultQueueFinalizePoolPerShardBytes, knownPlan.NodeQueueFinalizeBudgetBytes)

	joiningCfg := base
	joiningCfg.UnknownReplicaCounts = true
	joiningPlan, err := PlanNodeMemoryBudget(joiningCfg)
	require.NoError(t, err)

	// Joining node without known cluster size MUST reserve full default node percentages
	// (25% = 16 GiB Run, 15% = 9.6 GiB Queue, 5% = 3.2 GiB Finalize), NOT 512 MiB!
	require.Equal(t, int64(16*GiB), joiningPlan.NodeRunArenaBudgetBytes)
	require.Equal(t, percentOf(64*GiB, defaultNodeQueueArenaBudgetPercent), joiningPlan.NodeQueueArenaBudgetBytes)
	require.Equal(t, percentOf(64*GiB, defaultNodeQueueFinalizeBudgetPercent), joiningPlan.NodeQueueFinalizeBudgetBytes)
	require.Greater(t, joiningPlan.OffHeapReservedBytes, int64(28*GiB))
	require.Less(t, joiningPlan.RecommendedGoMemLimit, knownPlan.RecommendedGoMemLimit,
		"joining node GOMEMLIMIT must leave headroom for full off-heap arena reservations")
	require.LessOrEqual(t, joiningPlan.OffHeapReservedBytes+joiningPlan.RecommendedGoMemLimit, int64(64*GiB))
}

func TestNodeOffHeapBudgetRatios(t *testing.T) {
	// Empty profile yields zero ratios.
	require.Equal(t, NodeOffHeapRatios{}, NodeOffHeapBudgetRatios(false, false, false, false))

	// Mixed 4-engine node preserves the exact baseline ratios (25/15/5/8/4 = 57%, leaving 8% RunIndex).
	mixed := NodeOffHeapBudgetRatios(true, true, true, true)
	require.Equal(t, NodeOffHeapRatios{
		RunArenaPercent:      25,
		QueueArenaPercent:    15,
		QueueFinalizePercent: 5,
		KVCachePercent:       8,
		IdemCachePercent:     4,
	}, mixed)

	// Dedicated single-role nodes redistribute unused off-heap budget to active pools.
	require.Equal(t, NodeOffHeapRatios{
		QueueArenaPercent:    45,
		QueueFinalizePercent: 5,
		KVCachePercent:       15,
	}, NodeOffHeapBudgetRatios(false, true, false, false))

	require.Equal(t, NodeOffHeapRatios{
		RunArenaPercent: 40,
	}, NodeOffHeapBudgetRatios(true, false, false, false))

	expectedPebbleOnly := int64(maxNodePebbleOnlyCachePercent)
	expectedKVIdem := NodeOffHeapRatios{KVCachePercent: 33, IdemCachePercent: 16}
	if !pebbleUsesOffHeapCGO {
		expectedPebbleOnly = maxNodePebbleOnlyCachePercentNoCGO
		expectedKVIdem = NodeOffHeapRatios{KVCachePercent: 26, IdemCachePercent: 13}
	}

	require.Equal(t, NodeOffHeapRatios{
		KVCachePercent: expectedPebbleOnly,
	}, NodeOffHeapBudgetRatios(false, false, true, false))

	require.Equal(t, NodeOffHeapRatios{
		IdemCachePercent: expectedPebbleOnly,
	}, NodeOffHeapBudgetRatios(false, false, false, true))

	// Partial combinations redistribute cleanly.
	require.Equal(t, NodeOffHeapRatios{
		QueueArenaPercent:    39,
		QueueFinalizePercent: 5,
		KVCachePercent:       20,
	}, NodeOffHeapBudgetRatios(false, true, true, false))

	require.Equal(t, expectedKVIdem, NodeOffHeapBudgetRatios(false, false, true, true))

	// Explicit CGO=1 vs CGO=0 ratio checks.
	require.Equal(t, NodeOffHeapRatios{KVCachePercent: 50}, nodeOffHeapBudgetRatios(false, false, false, true, false, true))
	require.Equal(t, NodeOffHeapRatios{KVCachePercent: 40}, nodeOffHeapBudgetRatios(false, false, false, true, false, false))
	require.Equal(t, NodeOffHeapRatios{KVCachePercent: 33, IdemCachePercent: 16}, nodeOffHeapBudgetRatios(false, false, false, true, true, true))
	require.Equal(t, NodeOffHeapRatios{KVCachePercent: 26, IdemCachePercent: 13}, nodeOffHeapBudgetRatios(false, false, false, true, true, false))

	// In-memory KV / Queue ColdIndex omit Pebble cache weights.
	require.Equal(t, NodeOffHeapRatios{
		QueueArenaPercent:    45,
		QueueFinalizePercent: 5,
	}, NodeOffHeapBudgetRatiosWithEngines(false, true, false, false, false))
	require.Equal(t, NodeOffHeapRatios{
		RunArenaPercent: 40,
	}, NodeOffHeapBudgetRatiosWithEngines(true, false, false, false, false))

	// Exhaustive invariant check across all 15 non-empty subsets of active shard kinds.
	for mask := 1; mask < 16; mask++ {
		hasRun := mask&1 != 0
		hasQueue := mask&2 != 0
		hasKV := mask&4 != 0
		hasIdem := mask&8 != 0

		r := NodeOffHeapBudgetRatios(hasRun, hasQueue, hasKV, hasIdem)
		sum := r.RunArenaPercent + r.QueueArenaPercent + r.QueueFinalizePercent + r.KVCachePercent + r.IdemCachePercent
		require.LessOrEqual(t, sum, int64(maxOffHeapReservePercent), "mask=%04b ratios=%+v", mask, r)
		if hasRun {
			require.GreaterOrEqual(t, r.RunArenaPercent, int64(defaultNodeRunArenaBudgetPercent))
			require.LessOrEqual(t, r.RunArenaPercent, int64(maxNodeRunArenaBudgetPercent))
			require.GreaterOrEqual(t, int64(maxOffHeapReservePercent)-sum, int64(defaultNodeRunIndexReservePercent),
				"Run nodes must preserve at least %d%% off-heap headroom for RunIndex (mask=%04b ratios=%+v)",
				defaultNodeRunIndexReservePercent, mask, r)
		} else {
			require.Zero(t, r.RunArenaPercent)
		}
		if hasQueue {
			require.GreaterOrEqual(t, r.QueueArenaPercent, int64(defaultNodeQueueArenaBudgetPercent))
			require.LessOrEqual(t, r.QueueArenaPercent, int64(maxNodeQueueArenaBudgetPercent))
			require.Equal(t, int64(defaultNodeQueueFinalizeBudgetPercent), r.QueueFinalizePercent)
		} else {
			require.Zero(t, r.QueueArenaPercent)
			require.Zero(t, r.QueueFinalizePercent)
		}
		if hasKV || hasQueue {
			require.Positive(t, r.KVCachePercent)
		} else {
			require.Zero(t, r.KVCachePercent)
		}
		if hasIdem {
			require.GreaterOrEqual(t, r.IdemCachePercent, int64(defaultNodeIdemCacheBudgetPercent))
		} else {
			require.Zero(t, r.IdemCachePercent)
		}
		if !hasRun && !hasQueue {
			require.LessOrEqual(t, sum, expectedPebbleOnly,
				"Pebble-only nodes must stay <= %d%% (mask=%04b)", expectedPebbleOnly, mask)
		}
	}
}

func TestPlanNodeMemoryBudgetRoleAwareAllocation(t *testing.T) {
	const GiB = int64(1 << 30)

	t.Run("dedicated_queue_only_claims_45_percent_queue_arena", func(t *testing.T) {
		// 64 GiB Queue-only node with 64 Queue shards gets 45% (28.8 GiB) instead of 15% (9.6 GiB).
		plan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes: 64 * GiB,
			QueueReplicas:  64,
			KVCacheBytes:   percentOf(64*GiB, 15),
		})
		require.NoError(t, err)
		require.Equal(t, percentOf(64*GiB, 45), plan.NodeQueueArenaBudgetBytes)
		require.Equal(t, percentOf(64*GiB, 45)/64, plan.PerShardQueueArenaBytes)
		require.Zero(t, plan.NodeRunArenaBudgetBytes)
		require.LessOrEqual(t, plan.OffHeapReservedBytes, percentOf(64*GiB, maxOffHeapReservePercent))

		// Joining Queue-only node reserves full 45% Queue arena + 5% finalize + 15% ColdIndex Pebble.
		joinPlan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:       64 * GiB,
			QueueReplicas:        1,
			KVCacheBytes:         percentOf(64*GiB, 15),
			UnknownReplicaCounts: true,
		})
		require.NoError(t, err)
		require.Equal(t, percentOf(64*GiB, 45), joinPlan.NodeQueueArenaBudgetBytes)
		require.Equal(t, percentOf(64*GiB, 5), joinPlan.NodeQueueFinalizeBudgetBytes)
		wantJoinOffHeap := percentOf(64*GiB, 45) + percentOf(64*GiB, 5)
		if pebbleUsesOffHeapCGO {
			wantJoinOffHeap += percentOf(64*GiB, 15)
		}
		require.Equal(t, wantJoinOffHeap, joinPlan.OffHeapReservedBytes)
		if !pebbleUsesOffHeapCGO {
			require.GreaterOrEqual(t, joinPlan.GoHeapReservedBytes, percentOf(64*GiB, 15))
		}
	})

	t.Run("dedicated_run_only_claims_40_percent_run_arena", func(t *testing.T) {
		plan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes: 64 * GiB,
			RunReplicas:    64,
		})
		require.NoError(t, err)
		require.Equal(t, percentOf(64*GiB, 40), plan.NodeRunArenaBudgetBytes)
		require.Zero(t, plan.NodeQueueArenaBudgetBytes)

		joinPlan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:       64 * GiB,
			RunReplicas:          1,
			UnknownReplicaCounts: true,
		})
		require.NoError(t, err)
		require.Equal(t, percentOf(64*GiB, 40), joinPlan.NodeRunArenaBudgetBytes)
	})

	t.Run("explicit_override_is_always_honored", func(t *testing.T) {
		plan, err := PlanNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:            64 * GiB,
			QueueReplicas:             32,
			NodeQueueArenaBudgetBytes: 8 * GiB,
		})
		require.NoError(t, err)
		require.Equal(t, int64(8*GiB), plan.NodeQueueArenaBudgetBytes)
	})

	t.Run("nocgo_pebble_only_fits_safely_from_2GiB_to_64GiB", func(t *testing.T) {
		for _, ram := range []int64{2 * GiB, 2*GiB + 400*(1<<20), 4 * GiB, 8 * GiB, 64 * GiB} {
			kvRatios := nodeOffHeapBudgetRatios(false, false, false, true, false, false)
			require.Equal(t, int64(maxNodePebbleOnlyCachePercentNoCGO), kvRatios.KVCachePercent)
			kvPlan, err := planNodeMemoryBudget(NodeMemoryBudgetConfig{
				NodeTotalBytes: ram,
				KVReplicas:     16,
				KVCacheBytes:   percentOf(ram, kvRatios.KVCachePercent),
			}, false)
			require.NoError(t, err, "no-CGO KV-only at %d bytes must fit within GOMEMLIMIT", ram)
			require.Zero(t, kvPlan.OffHeapReservedBytes)
			require.LessOrEqual(t, kvPlan.GoHeapReservedBytes, kvPlan.RecommendedGoMemLimit)
			require.Greater(t, kvPlan.RecommendedGoMemLimit-kvPlan.GoHeapReservedBytes, percentOf(ram, 5),
				"no-CGO KV-only at %d bytes should keep >5%% Go heap headroom", ram)

			kvIdemRatios := nodeOffHeapBudgetRatios(false, false, false, true, true, false)
			kvIdemPlan, err := planNodeMemoryBudget(NodeMemoryBudgetConfig{
				NodeTotalBytes:       ram,
				KVReplicas:           8,
				IdemReplicas:         8,
				KVCacheBytes:         percentOf(ram, kvIdemRatios.KVCachePercent),
				IdemPebbleCacheBytes: percentOf(ram, kvIdemRatios.IdemCachePercent),
			}, false)
			require.NoError(t, err, "no-CGO KV+Idem at %d bytes must fit within GOMEMLIMIT", ram)
			require.Zero(t, kvIdemPlan.OffHeapReservedBytes)
			require.LessOrEqual(t, kvIdemPlan.GoHeapReservedBytes, kvIdemPlan.RecommendedGoMemLimit)
		}
	})

	t.Run("in_memory_kv_and_cold_index_do_not_steal_pebble_cache_weight", func(t *testing.T) {
		// Queue + KV(mem): Queue gets full 45% arena (not 39% diluted by KV Pebble cache)
		// while KV replicas still count in totalShards for tail/staging/goroutines.
		memKVPlan, err := planNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:  64 * GiB,
			QueueReplicas:   32,
			KVReplicas:      32,
			KVUsesMemEngine: true,
			KVCacheBytes:    percentOf(64*GiB, 15),
		}, true)
		require.NoError(t, err)
		require.Equal(t, percentOf(64*GiB, 45), memKVPlan.NodeQueueArenaBudgetBytes)
		// Tail budget divided across 64 total shards (32 Queue + 32 KV).
		require.Equal(t, memKVPlan.NodeTailBudgetBytes/64, memKVPlan.PerShardTailMaxBytes)

		// Run + Queue(mem cold index): neither reserves ColdIndex Pebble weight, giving
		// RunArena 31% and QueueArena 18% instead of 28%/17%.
		memColdPlan, err := planNodeMemoryBudget(NodeMemoryBudgetConfig{
			NodeTotalBytes:        64 * GiB,
			RunReplicas:           64,
			QueueReplicas:         64,
			QueueUsesMemColdIndex: true,
		}, true)
		require.NoError(t, err)
		require.Equal(t, percentOf(64*GiB, 31), memColdPlan.NodeRunArenaBudgetBytes)
		require.Equal(t, percentOf(64*GiB, 18), memColdPlan.NodeQueueArenaBudgetBytes)
	})
}
