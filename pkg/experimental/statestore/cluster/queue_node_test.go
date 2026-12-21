package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

// TestQueueNodeFailClosedAndSharedCacheBudget verifies:
//   - openShardFS for ShardKindQueue creates only shard-<id>/{queue,queue-idx,catchup}
//     and never cold/aux/kv;
//   - mountShardsParallel mounts QueueShard for ShardKindQueue and fails closed on unknown kinds;
//   - Node.mapFencedError preserves stqueue.ErrMutationOutcomeUnknown and converts
//     stqueue.ErrFenced into *NotPrimaryError;
//   - ValidateSharedPebbleCacheBudget enforces combined KV + Queue memtables +
//     minBlockCacheBytes with int64 overflow safety;
//   - mounting a Pebble KV shard and Pebble Queue shard on the same Node shares
//     one *pebble.Cache and rejects mounts that exceed the combined budget.
func TestQueueNodeFailClosedAndSharedCacheBudget(t *testing.T) {
	t.Run("openShardFS, mountShardsParallel, and mapFencedError", func(t *testing.T) {
		dataDir := t.TempDir()
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		n, err := NewNode(NodeConfig{
			NodeID:                      "n1",
			Addr:                        "n1:9000",
			Clock:                       clk,
			DataDir:                     dataDir,
			KeyTTL:                      time.Hour,
			ClaimTTL:                    time.Hour,
			KVCacheBytes:                128 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			QueueColdIndexMemTableBytes: 4 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n.Close() })

		// openShardFS for ShardKindQueue creates shard-12/{queue,queue-idx,catchup}
		// and NEVER cold, aux, or kv.
		coldFS, auxFS, catchupFS, err := n.openShardFS(12, ShardKindQueue)
		require.NoError(t, err)
		require.NotNil(t, coldFS)
		require.NotNil(t, auxFS)
		require.NotNil(t, catchupFS)

		for _, mustExist := range []string{"queue", "queue-idx", "catchup"} {
			info, statErr := os.Stat(filepath.Join(dataDir, "shard-12", mustExist))
			require.NoError(t, statErr, "expected dir %q to exist", mustExist)
			require.True(t, info.IsDir(), "expected %q to be a directory", mustExist)
		}
		for _, mustNotExist := range []string{"cold", "aux", "kv", "idem"} {
			_, statErr := os.Stat(filepath.Join(dataDir, "shard-12", mustNotExist))
			require.True(t, os.IsNotExist(statErr), "ShardKindQueue must not create %q dir", mustNotExist)
		}

		// Unknown shard kind fails closed without creating directories.
		_, _, _, err = n.openShardFS(13, ShardKind(99))
		require.ErrorIs(t, err, ErrInvalidCommand)
		_, statErr := os.Stat(filepath.Join(dataDir, "shard-13"))
		require.True(t, os.IsNotExist(statErr), "unknown shard kind must not create shard directory")

		// mountShardsParallel mounts a QueueShard with ReadyHub attached (not Engine/KV/Idem).
		mounted, mountErrs, _ := n.mountShardsParallel([]ShardRow{{ShardID: 14, Kind: ShardKindQueue}})
		require.NoError(t, mountErrs[14])
		require.NotNil(t, mounted[14])
		require.NotNil(t, n.QueueShard(14))
		require.NotNil(t, n.QueueShard(14).ReadyHub())
		require.NotNil(t, n.Replica(14))
		require.Equal(t, ShardKindQueue, n.Replica(14).Kind())
		require.Nil(t, n.Engine(14))
		require.Nil(t, n.KVShard(14))
		require.Nil(t, n.IdemStore(14))

		// mapFencedError preserves stqueue.ErrMutationOutcomeUnknown untouched and
		// converts stqueue.ErrFenced into *NotPrimaryError.
		ambig := fmt.Errorf("%w: %w", stqueue.ErrMutationOutcomeUnknown, stqueue.ErrFenced)
		mappedAmbig := n.mapFencedError(14, ambig)
		require.ErrorIs(t, mappedAmbig, stqueue.ErrMutationOutcomeUnknown)
		var npe *NotPrimaryError
		require.False(t, errors.As(mappedAmbig, &npe), "ErrMutationOutcomeUnknown must never be mapped to NotPrimaryError")

		mappedFenced := n.mapFencedError(14, stqueue.ErrFenced)
		require.True(t, errors.As(mappedFenced, &npe), "stqueue.ErrFenced must map to NotPrimaryError")
		require.Equal(t, uint32(14), npe.ShardID)
	})

	t.Run("ValidateSharedPebbleCacheBudget arithmetic and overflow safety", func(t *testing.T) {
		const MiB = int64(1 << 20)
		const GiB = int64(1 << 30)

		// Combined KV + Queue exact boundary:
		// 4 KV * 4 * 20 MiB (320 MiB) + 8 Queue * 2 * 4 MiB (64 MiB) + 256 MiB = 640 MiB.
		require.NoError(t, ValidateSharedPebbleCacheBudget(640*MiB, 256*MiB, 4, 20*MiB, 8, 4*MiB))
		require.NoError(t, ValidateSharedPebbleCacheBudget(1*GiB, 256*MiB, 4, 20*MiB, 8, 4*MiB))
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(640*MiB-1, 256*MiB, 4, 20*MiB, 8, 4*MiB), statestore.ErrInvalidArg)

		// Queue-only and zero-replica edge cases.
		require.NoError(t, ValidateSharedPebbleCacheBudget(320*MiB, 256*MiB, 0, 0, 8, 4*MiB))
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(320*MiB-1, 256*MiB, 0, 0, 8, 4*MiB), statestore.ErrInvalidArg)
		require.NoError(t, ValidateSharedPebbleCacheBudget(256*MiB, 256*MiB, 0, 0, 0, 0))
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(256*MiB-1, 256*MiB, 0, 0, 0, 0), statestore.ErrInvalidArg)

		// Invalid non-positive / negative inputs.
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(0, 0, 0, 0, 0, 0), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(-1, 0, 0, 0, 0, 0), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(1*GiB, -1, 0, 0, 0, 0), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(1*GiB, 0, -1, 4*MiB, 0, 0), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(1*GiB, 0, 0, 0, -1, 4*MiB), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(1*GiB, 0, 0, -1, 0, 0), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(1*GiB, 0, 0, 0, 0, -1), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(1*GiB, 0, 1, 0, 0, 0), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(1*GiB, 0, 0, 0, 1, 0), statestore.ErrInvalidArg)

		// Safe int64 overflow checks across every multiplication and addition.
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(math.MaxInt64, 0, 1, math.MaxInt64, 0, 0), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(math.MaxInt64, 0, 0, 0, 1, math.MaxInt64), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(math.MaxInt64, 0, 4, math.MaxInt64/4, 0, 0), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(math.MaxInt64, 0, 0, 0, 4, math.MaxInt64/4), statestore.ErrInvalidArg)
		// kvBudget + queueBudget overflow (each ~ MaxInt64/2 + 100).
		halfMem := int64(math.MaxInt64/4) + 100
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(math.MaxInt64, 0, 1, halfMem, 1, halfMem), statestore.ErrInvalidArg)
		// memTotal + minBlockCacheBytes overflow.
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(math.MaxInt64, math.MaxInt64-100, 1, 1*MiB, 0, 0), statestore.ErrInvalidArg)
		require.ErrorIs(t, ValidateSharedPebbleCacheBudget(math.MaxInt64, math.MaxInt64-100, 0, 0, 1, 1*MiB), statestore.ErrInvalidArg)

		// ValidateKVCacheBudget delegates to ValidateSharedPebbleCacheBudget.
		// 16 KV * 4 * 20 MiB (1280 MiB) + 256 MiB = 1536 MiB.
		require.NoError(t, ValidateKVCacheBudget(1536*MiB, 20*MiB, 16, 256*MiB))
		require.ErrorIs(t, ValidateKVCacheBudget(1536*MiB-1, 20*MiB, 16, 256*MiB), statestore.ErrInvalidArg)
	})

	t.Run("shared pebble cache between KV and Queue shards on one Node", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		// Budget = 32 MiB: fits 1 KV pool DB (4*4 MiB = 16 MiB) + 1 Queue (2*4 MiB = 8 MiB) + 8 MiB min block cache = 32 MiB.
		// Adding a 2nd Queue (+8 MiB = 40 MiB) exceeds 32 MiB and must fail,
		// whereas mounting a 2nd KV shard shares the already-open 1-DB KV pool and succeeds.
		n, err := NewNode(NodeConfig{
			NodeID:                      "n-shared",
			Addr:                        "n-shared:9000",
			Clock:                       clk,
			WALFS:                       sim.NewSimFS(sim.NewRand(8101)),
			ShardFSFactory:              makeQueueSimShardFSFactory(8100),
			KeyTTL:                      time.Hour,
			ClaimTTL:                    time.Hour,
			KVPebblePoolDBs:             1,
			KVCacheBytes:                32 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			KVPebbleFS:                  vfs.NewMem(),
			QueueColdIndexMemTableBytes: 4 << 20,
			QueuePebbleFS:               vfs.NewMem(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n.Close() })

		// Mount 1st Pebble shard (KV).
		_, mountErrs, _ := n.mountShardsParallel([]ShardRow{{ShardID: 1, Kind: ShardKindKV}})
		require.NoError(t, mountErrs[1])
		kvCnt, qCnt := n.mountedPebbleCounts()
		require.Equal(t, 1, kvCnt)
		require.Equal(t, 0, qCnt)

		n.kvCacheMu.Lock()
		sharedCache := n.kvSharedCache
		n.kvCacheMu.Unlock()
		require.NotNil(t, sharedCache)

		// Mount 2nd Pebble shard (Queue): must reuse the exact same *pebble.Cache.
		_, mountErrs, _ = n.mountShardsParallel([]ShardRow{{ShardID: 2, Kind: ShardKindQueue}})
		require.NoError(t, mountErrs[2])
		kvCnt, qCnt = n.mountedPebbleCounts()
		require.Equal(t, 1, kvCnt)
		require.Equal(t, 1, qCnt)

		n.kvCacheMu.Lock()
		afterQueueCache := n.kvSharedCache
		n.kvCacheMu.Unlock()
		require.Same(t, sharedCache, afterQueueCache, "KV and Queue Pebble shards must share one *pebble.Cache")

		// Mounting a 2nd Queue Pebble shard exceeds combined budget (40 MiB > 32 MiB).
		_, mountErrs, _ = n.mountShardsParallel([]ShardRow{{ShardID: 3, Kind: ShardKindQueue}})
		require.ErrorIs(t, mountErrs[3], statestore.ErrInvalidArg)
		require.Nil(t, n.QueueShard(3))

		// Mounting a 2nd KV shard shares the existing 1-DB KV pool (still 32 MiB <= 32 MiB).
		_, mountErrs, _ = n.mountShardsParallel([]ShardRow{{ShardID: 4, Kind: ShardKindKV}})
		require.NoError(t, mountErrs[4])
		require.NotNil(t, n.KVShard(4))

		kvCnt, qCnt = n.mountedPebbleCounts()
		require.Equal(t, 1, kvCnt)
		require.Equal(t, 1, qCnt)
	})

	t.Run("reject negative QueueReadyHub limits", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		_, err := NewNode(NodeConfig{
			NodeID:                  "n-neg-max",
			Addr:                    "n-neg-max:9000",
			Clock:                   clk,
			WALFS:                   sim.NewSimFS(sim.NewRand(8102)),
			ShardFSFactory:          makeQueueSimShardFSFactory(8102),
			KeyTTL:                  time.Hour,
			ClaimTTL:                time.Hour,
			QueueReadyHubMaxEntries: -1,
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)

		_, err = NewNode(NodeConfig{
			NodeID:                          "n-neg-scope",
			Addr:                            "n-neg-scope:9000",
			Clock:                           clk,
			WALFS:                           sim.NewSimFS(sim.NewRand(8103)),
			ShardFSFactory:                  makeQueueSimShardFSFactory(8103),
			KeyTTL:                          time.Hour,
			ClaimTTL:                        time.Hour,
			QueueReadyHubMaxEntriesPerScope: -1,
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)

		_, err = NewNode(NodeConfig{
			NodeID:                       "n-neg-l1",
			Addr:                         "n-neg-l1:9000",
			Clock:                        clk,
			WALFS:                        sim.NewSimFS(sim.NewRand(8104)),
			ShardFSFactory:               makeQueueSimShardFSFactory(8104),
			KeyTTL:                       time.Hour,
			ClaimTTL:                     time.Hour,
			QueueReadyHubMaxEntriesPerL1: -1,
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
	})
}

// TestSharedPebbleCacheBudgetCountsKVPoolDBs verifies Fix 2: mountShardsParallel
// and validatePebbleQueueShardMount count the KV pebblepool DB count (e.g. 4)
// rather than the number of mounted KV shards (e.g. 16), while never
// under-counting before openKVPool() runs.
func TestSharedPebbleCacheBudgetCountsKVPoolDBs(t *testing.T) {
	t.Run("16_kv_shards_and_4_queue_shards_in_one_mountShardsParallel", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		// Exact shared cache budget for 4 KV pool DBs + 4 Queue shards:
		//   4 KV pool DBs * 4 * 4 MiB = 64 MiB
		// + 4 Queue shards * 2 * 4 MiB = 32 MiB
		// + 8 MiB min block cache      =  8 MiB
		// Total                        = 104 MiB
		// (Counting 16 KV shards instead of 4 pool DBs would demand >= 296 MiB
		// and spuriously reject all Queue shards during bootstrap.)
		n, err := NewNode(NodeConfig{
			NodeID:                      "n-pool-budget",
			Addr:                        "n-pool-budget:9000",
			Clock:                       clk,
			WALFS:                       sim.NewSimFS(sim.NewRand(8201)),
			ShardFSFactory:              makeQueueSimShardFSFactory(8200),
			KeyTTL:                      time.Hour,
			ClaimTTL:                    time.Hour,
			KVPebblePoolDBs:             4,
			KVCacheBytes:                104 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			KVPebbleFS:                  vfs.NewMem(),
			QueueColdIndexMemTableBytes: 4 << 20,
			QueuePebbleFS:               vfs.NewMem(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n.Close() })

		rows := make([]ShardRow, 0, 20)
		for i := uint32(1); i <= 16; i++ {
			rows = append(rows, ShardRow{ShardID: i, Kind: ShardKindKV})
		}
		for i := uint32(17); i <= 20; i++ {
			rows = append(rows, ShardRow{ShardID: i, Kind: ShardKindQueue})
		}

		mounted, mountErrs, closed := n.mountShardsParallel(rows)
		require.False(t, closed)
		require.Empty(t, mountErrs, "16 KV shards + 4 Queue shards must mount with zero cache budget errors")
		require.Len(t, mounted, 20)
		for i := uint32(1); i <= 16; i++ {
			require.NotNil(t, n.KVShard(i), "KV shard %d must be mounted", i)
		}
		for i := uint32(17); i <= 20; i++ {
			require.NotNil(t, n.QueueShard(i), "Queue shard %d must be mounted", i)
		}

		kvDBs, queueCnt := n.mountedPebbleCounts()
		require.Equal(t, 4, kvDBs)
		require.Equal(t, 4, queueCnt)

		// A 5th Queue shard still exceeds the exact 104 MiB budget (112 MiB > 104 MiB)
		// and must fail closed.
		_, mountErrs, _ = n.mountShardsParallel([]ShardRow{{ShardID: 21, Kind: ShardKindQueue}})
		require.ErrorIs(t, mountErrs[21], statestore.ErrInvalidArg)
		require.Nil(t, n.QueueShard(21))
	})

	t.Run("unopened_kv_pool_never_undercounts_and_caps_at_pool_dbs", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		// ShardKinds = Queue-only keeps n.kvPool == nil in NewNode.
		nQueueOnly, err := NewNode(NodeConfig{
			NodeID:                      "n-q-only",
			Addr:                        "n-q-only:9000",
			Clock:                       clk,
			ShardKinds:                  NewShardKindSet(ShardKindQueue),
			WALFS:                       sim.NewSimFS(sim.NewRand(8202)),
			ShardFSFactory:              makeQueueSimShardFSFactory(8210),
			KeyTTL:                      time.Hour,
			ClaimTTL:                    time.Hour,
			KVPebblePoolDBs:             4,
			KVCacheBytes:                40 << 20, // enough for 4 queue shards (32+8=40 MiB), NOT enough for 4 KV pool DBs (64+8=72 MiB)
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			KVPebbleFS:                  vfs.NewMem(),
			QueueColdIndexMemTableBytes: 4 << 20,
			QueuePebbleFS:               vfs.NewMem(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = nQueueOnly.Close() })

		require.Nil(t, nQueueOnly.kvPool)
		require.Equal(t, 0, nQueueOnly.effectiveKVPoolDBCount(0))
		require.Equal(t, 4, nQueueOnly.effectiveKVPoolDBCount(1), "opening the first KV shard opens all KVPebblePoolDBs DBs")
		require.Equal(t, 4, nQueueOnly.effectiveKVPoolDBCount(16), "pool DB count must cap at KVPebblePoolDBs")

		// Mounting 4 Queue shards with 0 KV shards fits in 40 MiB (32 + 8 = 40 MiB).
		qRows := []ShardRow{
			{ShardID: 1, Kind: ShardKindQueue},
			{ShardID: 2, Kind: ShardKindQueue},
			{ShardID: 3, Kind: ShardKindQueue},
			{ShardID: 4, Kind: ShardKindQueue},
		}
		_, mountErrs, _ := nQueueOnly.mountShardsParallel(qRows)
		require.Empty(t, mountErrs)

		// Even 1 KV shard requires all 4 KV pool DBs (64 MiB), which exceeds 40 MiB and must fail closed.
		err = nQueueOnly.validatePebbleKVShardMount(ShardRow{ShardID: 5, Kind: ShardKindKV}, 1, 0)
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
	})

	t.Run("concurrent_lazy_openKVPool_and_budget_reads_race_free", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		n, err := NewNode(NodeConfig{
			NodeID:                      "n-lazy-pool-race",
			Addr:                        "n-lazy-pool-race:9000",
			Clock:                       clk,
			ShardKinds:                  NewShardKindSet(ShardKindQueue), // leaves kvPool nil until lazy open
			WALFS:                       sim.NewSimFS(sim.NewRand(8203)),
			ShardFSFactory:              makeQueueSimShardFSFactory(8220),
			KeyTTL:                      time.Hour,
			ClaimTTL:                    time.Hour,
			KVPebblePoolDBs:             4,
			KVCacheBytes:                96 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			KVPebbleFS:                  vfs.NewMem(),
			QueueColdIndexMemTableBytes: 4 << 20,
			QueuePebbleFS:               vfs.NewMem(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n.Close() })

		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = n.effectiveKVPoolDBCount(8)
				_, _ = n.mountedPebbleCounts()
				errCh <- n.openKVPool()
				_ = n.effectiveKVPoolDBCount(8)
			}()
		}
		wg.Wait()
		close(errCh)
		for e := range errCh {
			require.NoError(t, e)
		}
		kvCnt, _ := n.mountedPebbleCounts()
		require.Equal(t, 4, kvCnt)
	})

	t.Run("default_shard_kinds_lazy_kv_pool_mounts_queue_shards_on_small_cache", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		// Default zero-value ShardKinds accepts all kinds (including KV), yet
		// NewNode must NOT eagerly open the 4-DB kvPool (4*4*20 = 320 MiB > 64 MiB),
		// so Queue-only workloads mount cleanly within a 64 MiB shared cache.
		n, err := NewNode(NodeConfig{
			NodeID:                      "n-default-kinds-small-cache",
			Addr:                        "n-default-kinds-small-cache:9000",
			Clock:                       clk,
			WALFS:                       sim.NewSimFS(sim.NewRand(8204)),
			ShardFSFactory:              makeQueueSimShardFSFactory(8230),
			KeyTTL:                      time.Hour,
			ClaimTTL:                    time.Hour,
			KVCacheBytes:                64 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             20 << 20,
			KVPebbleFS:                  vfs.NewMem(),
			QueueColdIndexMemTableBytes: 4 << 20,
			QueuePebbleFS:               vfs.NewMem(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n.Close() })

		require.True(t, n.cfg.ShardKinds.Accepts(ShardKindKV))
		require.Nil(t, n.kvPool, "NewNode must lazily defer opening kvPool until the first KV shard mounts")

		// Mount 4 Queue shards (4 * 2 * 4 MiB + 8 MiB = 40 MiB <= 64 MiB).
		qRows := []ShardRow{
			{ShardID: 1, Kind: ShardKindQueue},
			{ShardID: 2, Kind: ShardKindQueue},
			{ShardID: 3, Kind: ShardKindQueue},
			{ShardID: 4, Kind: ShardKindQueue},
		}
		mounted, mountErrs, closed := n.mountShardsParallel(qRows)
		require.False(t, closed)
		require.Empty(t, mountErrs)
		require.Len(t, mounted, 4)
		require.Nil(t, n.kvPool, "mounting Queue shards must not open kvPool")

		kvDBs, queueCnt := n.mountedPebbleCounts()
		require.Equal(t, 0, kvDBs)
		require.Equal(t, 4, queueCnt)

		// Attempting to mount a KV shard still enforces the full 4-DB pool budget and fails closed.
		_, mountErrs, _ = n.mountShardsParallel([]ShardRow{{ShardID: 5, Kind: ShardKindKV}})
		require.ErrorIs(t, mountErrs[5], statestore.ErrInvalidArg)
		require.Nil(t, n.KVShard(5))
		require.Nil(t, n.kvPool)
	})
}

func TestNodeConfig_QueueFinalizePoolMaxBytes(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	for _, bad := range []int64{1, 32, queueengine.MinFinalizePoolMaxBytes - 1} {
		_, err := NewNode(NodeConfig{
			NodeID:                    "n-bad-fin-pool",
			Addr:                      "n-bad-fin-pool:9000",
			Clock:                     clk,
			WALFS:                     sim.NewSimFS(sim.NewRand(8110)),
			ShardFSFactory:            makeQueueSimShardFSFactory(8110),
			KeyTTL:                    time.Hour,
			ClaimTTL:                  time.Hour,
			QueueFinalizePoolMaxBytes: bad,
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg, "QueueFinalizePoolMaxBytes=%d must be rejected", bad)
	}
	for _, good := range []int64{0, -1, queueengine.MinFinalizePoolMaxBytes} {
		n, err := NewNode(NodeConfig{
			NodeID:                    "n-good-fin-pool",
			Addr:                      "n-good-fin-pool:9000",
			Clock:                     clk,
			WALFS:                     sim.NewSimFS(sim.NewRand(8111)),
			ShardFSFactory:            makeQueueSimShardFSFactory(8111),
			KeyTTL:                    time.Hour,
			ClaimTTL:                  time.Hour,
			QueueFinalizePoolMaxBytes: good,
		})
		require.NoError(t, err, "QueueFinalizePoolMaxBytes=%d must be accepted", good)
		require.NoError(t, n.Close())
	}
}

type queueSimClusterOpts struct {
	numNodes                         int
	numQueueShards                   int
	rf                               int
	useMemColdIdx                    bool
	tableOpts                        func(nodeID string, shardID uint32) queueengine.TableOptions
	readyHubMaxEntries               int
	readyHubMaxEntriesPerScope       int
	readyHubOverflowProbeInterval    uint64
	readyHubRotationDispatchInterval uint64
}

type queueSimTestCluster struct {
	t         *testing.T
	clk       *sim.SimClock
	coord     *MemCoordinator
	mt        *MemTransport
	nodes     map[string]*Node
	nodeOrder []string
	addrs     map[string]string
	ctrl      *Controller
	ctx       context.Context
	cancel    context.CancelFunc

	closedMu    sync.Mutex
	closedNodes map[string]bool
}

func makeQueueSimShardFSFactory(seedBase uint64) ShardFSFactory {
	var seq atomic.Uint64
	return func(shardID uint32, kind ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
		n := seq.Add(1)
		base := seedBase + uint64(shardID)*31 + n*7
		catchupFS := sim.NewSimFS(sim.NewRand(base + 3))
		if kind == ShardKindIdem || kind == ShardKindKV {
			return nil, nil, catchupFS, nil
		}
		coldFS := sim.NewSimFS(sim.NewRand(base + 1))
		if kind == ShardKindQueue {
			coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		}
		auxFS := sim.NewSimFS(sim.NewRand(base + 2))
		return coldFS, auxFS, catchupFS, nil
	}
}

func newQueueSimTestCluster(t *testing.T, opts queueSimClusterOpts) *queueSimTestCluster {
	t.Helper()
	if opts.numNodes == 0 {
		opts.numNodes = 3
	}
	if opts.numQueueShards == 0 {
		opts.numQueueShards = 2
	}
	if opts.rf == 0 {
		opts.rf = 2
	}

	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	leaseTTL := 600 * time.Millisecond
	maxDrift := 100 * time.Millisecond

	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "mem-leader",
		LeaderAddr: "mem-leader",
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})
	mt := NewMemTransport(clk)

	nodeIDs := make([]string, opts.numNodes)
	azs := []string{"az-a", "az-b", "az-c"}
	addrs := make(map[string]string, opts.numNodes)
	initNodes := make([]NodeRow, opts.numNodes)
	for i := range opts.numNodes {
		id := fmt.Sprintf("n%d", i+1)
		nodeIDs[i] = id
		addrs[id] = id + ":9000"
		initNodes[i] = NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i%len(azs)],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          initNodes,
		RF:             opts.rf,
		NumQueueShards: opts.numQueueShards,
		LeaseTTLMS:     leaseTTL.Milliseconds(),
		MaxDriftMS:     maxDrift.Milliseconds(),
	})
	if err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	nodes := make(map[string]*Node, opts.numNodes)
	for i, id := range nodeIDs {
		seedBase := uint64((i + 1) * 10_000)
		nodeID := id
		ncfg := NodeConfig{
			NodeID:                      id,
			Addr:                        addrs[id],
			AZ:                          azs[i%len(azs)],
			BootID:                      id + "-boot-1",
			Clock:                       clk,
			Coordinator:                 coord,
			Transport:                   mt.Client(addrs[id]),
			WALFS:                       sim.NewSimFS(sim.NewRand(seedBase)),
			ShardFSFactory:              makeQueueSimShardFSFactory(seedBase + 100),
			ReportInterval:              80 * time.Millisecond,
			KeyTTL:                      24 * time.Hour,
			ClaimTTL:                    24 * time.Hour,
			KVCacheBytes:                64 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			KVCommitPersistInterval:     25 * time.Millisecond,
			KVCommitPersistMinInterval:  5 * time.Millisecond,
			QueueUseMemCold:                       false,
			QueueUseMemColdIndex:                  opts.useMemColdIdx,
			QueueColdIndexMemTableBytes:           4 << 20,
			QueueReadyHubMaxEntries:               opts.readyHubMaxEntries,
			QueueReadyHubMaxEntriesPerScope:       opts.readyHubMaxEntriesPerScope,
			QueueReadyHubOverflowProbeInterval:    opts.readyHubOverflowProbeInterval,
			QueueReadyHubRotationDispatchInterval: opts.readyHubRotationDispatchInterval,
			QueueLeaderInterval:                   40 * time.Millisecond,
			QueueMaintInterval:          200 * time.Millisecond,
		}
		if !opts.useMemColdIdx {
			ncfg.QueuePebbleFS = vfs.NewMem()
		}
		if opts.tableOpts != nil {
			ncfg.QueueTableOpts = func(shardID uint32) queueengine.TableOptions {
				return opts.tableOpts(nodeID, shardID)
			}
		}

		node, err := NewNode(ncfg)
		if err != nil {
			cancel()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		nodes[id] = node
		mt.Register(addrs[id], node.HandleRPC)
	}

	for _, id := range nodeIDs {
		if err := nodes[id].Start(ctx); err != nil {
			cancel()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	tc := &queueSimTestCluster{
		t:           t,
		clk:         clk,
		coord:       coord,
		mt:          mt,
		nodes:       nodes,
		nodeOrder:   nodeIDs,
		addrs:       addrs,
		ctx:         ctx,
		cancel:      cancel,
		closedNodes: make(map[string]bool),
	}

	tc.waitUntil(10*time.Second, "all queue primaries open, unfenced, resynced, and synced with followers", func() bool {
		tbl := coord.Table()
		for _, sid := range tbl.QueueShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sid)
			qs := nodes[sr.Primary].QueueShard(sid)
			if rep == nil || qs == nil || !rep.IsOpen() || qs.IsFenced() || qs.ReadyHub().IsResyncing() {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if nodes[peer].Replica(sid) == nil || nodes[peer].QueueShard(sid) == nil {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		return true
	})

	for _, id := range nodeIDs {
		_, err := nodes[id].SendReport(ctx)
		require.NoError(t, err, "initial SendReport %s", id)
	}

	t.Cleanup(tc.close)
	return tc
}

func (tc *queueSimTestCluster) startControllerOn(nodeID string) *Controller {
	tc.t.Helper()
	ctrl := NewController(tc.coord, tc.nodes[nodeID].ControllerConfig(ControllerConfig{
		Clock:         tc.clk,
		LeaseTTL:      600 * time.Millisecond,
		MaxDrift:      100 * time.Millisecond,
		NodeDeadAfter: 500 * time.Millisecond,
		StepInterval:  50 * time.Millisecond,
	}))
	ctrl.Start(tc.ctx)
	tc.ctrl = ctrl
	tc.t.Cleanup(ctrl.Stop)
	return ctrl
}

func (tc *queueSimTestCluster) stopNode(id string) {
	tc.t.Helper()
	tc.closedMu.Lock()
	if tc.closedNodes[id] {
		tc.closedMu.Unlock()
		return
	}
	tc.closedNodes[id] = true
	n := tc.nodes[id]
	tc.closedMu.Unlock()

	tc.mt.Isolate(tc.addrs[id])
	if n != nil {
		_ = n.Close()
	}
}

func (tc *queueSimTestCluster) close() {
	tc.cancel()
	if tc.ctrl != nil {
		tc.ctrl.Stop()
	}
	for _, id := range tc.nodeOrder {
		tc.stopNode(id)
	}
	_ = tc.coord.Close()
}

func (tc *queueSimTestCluster) waitUntil(timeout time.Duration, desc string, cond func() bool) {
	tc.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		tc.clk.Advance(15 * time.Millisecond)
		time.Sleep(3 * time.Millisecond)
	}
	if cond() {
		return
	}
	tc.t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

func findQueuePointersForShard(t *testing.T, tbl *Table, shardID uint32, count int) []stqueue.PointerKey {
	t.Helper()
	out := make([]stqueue.PointerKey, 0, count)
	for i := uint64(1); i < 100_000 && len(out) < count; i++ {
		ptr := queueTestPtr(1, i, i)
		sr, ok := tbl.RouteQueueGroup(ptr.Scope.L4)
		if ok && sr.ShardID == shardID {
			out = append(out, ptr)
		}
	}
	require.Len(t, out, count, "failed to find %d pointers routing to queue shard %d", count, shardID)
	return out
}

// TestQueueCluster3NodeLifecycleAndFailover exercises a 3-node SimFS cluster
// with 2 queue shards (ODirectFIFOWheelStore on SimFS + PebbleColdIndex on
// vfs.NewMem()): Enqueue, ClaimBatch, ConfirmLease (verifying top-20-bit
// shardID prefix), AckLease, ReadyHub resync, primary kill & failover, active
// confirmed lease survival across failover (ExtendLease + AckLease on new
// primary), and queueLeaderLoop promotion of due future items.
func TestQueueCluster3NodeLifecycleAndFailover(t *testing.T) {
	tc := newQueueSimTestCluster(t, queueSimClusterOpts{
		numNodes:       3,
		numQueueShards: 2,
		rf:             2,
		useMemColdIdx:  false,
	})

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 2)
	targetSID := tbl.QueueShardIDs[0]
	sr, ok := tbl.Shard(targetSID)
	require.True(t, ok)
	origPrimary := sr.Primary
	var survivingFollower string
	for _, r := range sr.InSync {
		if r != origPrimary {
			survivingFollower = r
			break
		}
	}
	require.NotEmpty(t, survivingFollower)

	tc.startControllerOn(survivingFollower)

	ptrs := findQueuePointersForShard(t, tbl, targetSID, 2)
	ptr1, ptr2 := ptrs[0], ptrs[1]

	primaryQS := tc.nodes[origPrimary].QueueShard(targetSID)
	require.NotNil(t, primaryQS)
	nowMS := tc.clk.NowMS()

	// Enqueue 3 due items on ptr1, 1 due item on ptr2, and 1 future item on ptr2.
	require.NoError(t, primaryQS.WithTable(func(qt *queueengine.Table) error {
		for i := range 3 {
			if _, err := qt.Enqueue(tc.ctx, stqueue.EnqueueReq{
				Pointer: ptr1,
				ItemID:  fmt.Appendf(nil, "p1-item-%d", i),
				GroupID: queueTestGroupID(uint64(100 + i)),
				AtMS:    nowMS - 10 + int64(i),
				Payload: fmt.Appendf(nil, "payload-p1-%d", i),
			}); err != nil {
				return err
			}
		}
		if _, err := qt.Enqueue(tc.ctx, stqueue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte("p2-due-0"),
			GroupID: queueTestGroupID(200),
			AtMS:    nowMS,
			Payload: []byte("payload-p2-due-0"),
		}); err != nil {
			return err
		}
		if _, err := qt.Enqueue(tc.ctx, stqueue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte("p2-future-1"),
			GroupID: queueTestGroupID(201),
			AtMS:    nowMS + 10_000,
			Payload: []byte("payload-p2-future-1"),
		}); err != nil {
			return err
		}
		return nil
	}))

	// Verify primary ReadyHub is not resyncing and reports due ready pointers.
	require.False(t, primaryQS.ReadyHub().IsResyncing())
	require.True(t, primaryQS.ReadyHub().HasDueWork(tc.clk.NowMS(), 0))

	// Claim 2 items provisionally from ptr1, verify LeaseToken >> 44 == shardID,
	// confirm both, ack the first, and leave the second actively leased.
	var claimed []stqueue.ClaimedItem
	require.NoError(t, primaryQS.WithTable(func(qt *queueengine.Table) error {
		resp, err := qt.ClaimBatch(tc.ctx, stqueue.ClaimBatchReq{
			Pointer:     ptr1,
			MaxItems:    2,
			Provisional: true,
			LeaseTTLMS:  2_000,
			ClientID:    "worker-a",
		})
		if err != nil {
			return err
		}
		claimed = resp.Items
		return nil
	}))
	require.Len(t, claimed, 2)
	for _, it := range claimed {
		require.Equal(t, uint64(targetSID), it.LeaseToken>>44, "LeaseToken top 20 bits must encode shardID")
	}

	require.NoError(t, primaryQS.WithTable(func(qt *queueengine.Table) error {
		for _, it := range claimed {
			if err := qt.ConfirmLease(tc.ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				LeaseTTLMS: 30_000,
				ClientID:   "worker-a",
			}); err != nil {
				return err
			}
		}
		// Ack item 0; keep item 1 actively leased across primary crash.
		return qt.AckLease(tc.ctx, stqueue.AckLeaseReq{
			ItemIDHash: claimed[0].ItemIDHash,
			LeaseToken: claimed[0].LeaseToken,
			ClientID:   "worker-a",
		})
	}))
	activeLease := claimed[1]

	// Kill the original primary node and wait for failover + promotion + ReadyHub resync.
	tc.stopNode(origPrimary)

	tc.waitUntil(10*time.Second, "surviving follower promoted to primary and ReadyHub resynced", func() bool {
		cur, exists := tc.coord.Table().Shard(targetSID)
		if !exists || cur.Primary != survivingFollower || cur.MinCommittedTerm < cur.Term {
			return false
		}
		rep := tc.nodes[survivingFollower].Replica(targetSID)
		qs := tc.nodes[survivingFollower].QueueShard(targetSID)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary &&
			qs != nil && !qs.IsFenced() && !qs.ReadyHub().IsResyncing()
	})

	newPrimaryQS := tc.nodes[survivingFollower].QueueShard(targetSID)
	require.NotNil(t, newPrimaryQS)
	require.False(t, newPrimaryQS.ReadyHub().IsResyncing())

	// ReadyHub resynced on promotion and sees due ready work (ptr1 and ptr2).
	tc.waitUntil(3*time.Second, "new primary ReadyHub reports due work after resync", func() bool {
		return !newPrimaryQS.ReadyHub().IsResyncing() && newPrimaryQS.ReadyHub().HasDueWork(tc.clk.NowMS(), 0)
	})

	// Actively leased item survived failover; ExtendLease and AckLease succeed
	// with the original LeaseToken on the new primary.
	require.NoError(t, newPrimaryQS.WithTable(func(qt *queueengine.Table) error {
		got, err := qt.GetItem(tc.ctx, activeLease.ItemIDHash)
		if err != nil {
			return err
		}
		require.True(t, got.InProgress, "active lease must survive failover")
		require.False(t, got.Provisional, "confirmed lease must remain confirmed after failover")
		require.Equal(t, activeLease.LeaseToken, got.LeaseToken)

		if err := qt.ExtendLease(tc.ctx, stqueue.ExtendLeaseReq{
			ItemIDHash:    activeLease.ItemIDHash,
			LeaseToken:    activeLease.LeaseToken,
			NewLeaseTTLMS: 30_000,
			ClientID:      "worker-a",
		}); err != nil {
			return err
		}
		return qt.AckLease(tc.ctx, stqueue.AckLeaseReq{
			ItemIDHash: activeLease.ItemIDHash,
			LeaseToken: activeLease.LeaseToken,
			ClientID:   "worker-a",
		})
	}))

	// Remaining due items on ptr1 (1 item) and ptr2 (1 item) are claimable and ackable.
	var rem1, rem2 []stqueue.ClaimedItem
	require.NoError(t, newPrimaryQS.WithTable(func(qt *queueengine.Table) error {
		r1, err := qt.ClaimBatch(tc.ctx, stqueue.ClaimBatchReq{
			Pointer:    ptr1,
			MaxItems:   10,
			LeaseTTLMS: 10_000,
			ClientID:   "worker-b",
		})
		if err != nil {
			return err
		}
		rem1 = r1.Items
		r2, err := qt.ClaimBatch(tc.ctx, stqueue.ClaimBatchReq{
			Pointer:    ptr2,
			MaxItems:   10,
			LeaseTTLMS: 10_000,
			ClientID:   "worker-b",
		})
		if err != nil {
			return err
		}
		rem2 = r2.Items
		for _, it := range append(rem1, rem2...) {
			require.Equal(t, uint64(targetSID), it.LeaseToken>>44)
			if err := qt.AckLease(tc.ctx, stqueue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "worker-b",
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	require.Len(t, rem1, 1)
	require.Len(t, rem2, 1)
	require.Equal(t, "p1-item-2", string(rem1[0].ItemID))
	require.Equal(t, "p2-due-0", string(rem2[0].ItemID))

	// Advance clock past the future item's AtMS (+10s) and verify queueLeaderLoop
	// promotes it so it becomes claimable on the new primary.
	tc.clk.Advance(10 * time.Second)
	tc.waitUntil(5*time.Second, "queueLeaderLoop promotes future item on new primary", func() bool {
		var claimedFuture []stqueue.ClaimedItem
		err := newPrimaryQS.WithTable(func(qt *queueengine.Table) error {
			resp, err := qt.ClaimBatch(tc.ctx, stqueue.ClaimBatchReq{
				Pointer:    ptr2,
				MaxItems:   10,
				LeaseTTLMS: 10_000,
				ClientID:   "worker-b",
			})
			if err != nil {
				return err
			}
			claimedFuture = resp.Items
			for _, it := range claimedFuture {
				if err := qt.AckLease(tc.ctx, stqueue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "worker-b",
				}); err != nil {
					return err
				}
			}
			return nil
		})
		return err == nil && len(claimedFuture) == 1 && string(claimedFuture[0].ItemID) == "p2-future-1"
	})

	stats := newPrimaryQS.Table().Stats()
	require.Equal(t, int64(0), stats.BacklogSize)
	require.Equal(t, int64(0), stats.InProgCount)
}

// TestQueueCluster3NodeFollowerArenaPressure configures a follower queue shard
// with a tight ArenaMaxBytes, drives enough enqueues on the primary to trigger
// transient ErrArenaFull on the follower, and verifies the follower stays
// healthy (never diverges or enters catchup), persists + spills via the
// generalized commitPersistLoop + per-shard applier, catches up cleanly, and
// promotes to primary with every item intact.
func TestQueueCluster3NodeFollowerArenaPressure(t *testing.T) {
	// Configure tight ArenaMaxBytes on non-n1 nodes (CmdInit places primary of
	// shard 1 on n1 and follower on n2/n3; we assert the placement below).
	tc := newQueueSimTestCluster(t, queueSimClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		rf:             2,
		useMemColdIdx:  true,
		tableOpts: func(nodeID string, _ uint32) queueengine.TableOptions {
			if nodeID == "n1" {
				return queueengine.TableOptions{
					OverlayBytes:  4 << 20,
					ArenaMaxBytes: 8 << 20,
					MaxKHot:       64,
					MinKHot:       4,
				}
			}
			return queueengine.TableOptions{
				OverlayBytes:   4 << 20,
				ArenaMaxBytes:  16 << 10, // Tight arena to force ErrArenaFull on follower.
				MaxKHot:        2,
				MinKHot:        1,
				L0SlotMaxBytes: 1024,
			}
		},
	})

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]
	sr, ok := tbl.Shard(sid)
	require.True(t, ok)
	require.Equal(t, "n1", sr.Primary, "expected n1 as initial primary so follower has tight arena")

	var followerID string
	for _, r := range sr.InSync {
		if r != sr.Primary {
			followerID = r
			break
		}
	}
	require.NotEmpty(t, followerID)

	tc.startControllerOn(followerID)

	primaryQS := tc.nodes[sr.Primary].QueueShard(sid)
	followerQS := tc.nodes[followerID].QueueShard(sid)
	followerRep := tc.nodes[followerID].Replica(sid)
	require.NotNil(t, primaryQS)
	require.NotNil(t, followerQS)
	require.NotNil(t, followerRep)
	require.Equal(t, int64(16<<10), followerQS.Table().ArenaMaxBytes())

	ptr := findQueuePointersForShard(t, tbl, sid, 1)[0]
	nowMS := tc.clk.NowMS()

	// Drive 40 enqueues of 2 KiB payloads (~80 KiB >> 16 KiB follower arena).
	const totalItems = 40
	payload := make([]byte, 2048)
	for i := range payload {
		payload[i] = byte('a' + (i % 26))
	}
	expectedIDs := make(map[string]bool, totalItems)
	for i := range totalItems {
		itemID := fmt.Sprintf("arena-item-%03d", i)
		expectedIDs[itemID] = true
		require.NoError(t, primaryQS.WithTable(func(qt *queueengine.Table) error {
			_, err := qt.Enqueue(tc.ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(itemID),
				GroupID: queueTestGroupID(uint64(1000 + i)),
				AtMS:    nowMS + int64(i),
				Payload: payload,
			})
			return err
		}))
		if i%5 == 4 {
			// Advance SimClock periodically so commitPersistLoop & applier tick.
			tc.clk.Advance(10 * time.Millisecond)
		}
	}

	targetCommitted := primaryQS.CommittedLSN()
	require.GreaterOrEqual(t, targetCommitted, uint64(totalItems))

	// Wait for the follower's applier + generalized commitPersistLoop to persist
	// commits, spill to cold storage, and catch up AppliedLSN cleanly.
	tc.waitUntil(10*time.Second, "pressured follower spills and applies all committed records", func() bool {
		return followerQS.AppliedLSN() >= targetCommitted &&
			followerQS.LastApplyError() == nil &&
			!followerQS.HasPendingApply()
	})

	// Follower must remain healthy and must NEVER enter catchup / divergence.
	require.NoError(t, followerQS.UnhealthyError())
	require.False(t, followerQS.NeedsCatchup())
	require.False(t, followerRep.NeedsCatchup())
	require.Greater(t, followerQS.Table().Stats().ColdItemCount, int64(0),
		"follower under tight arena pressure must have spilled items to cold storage")

	// Kill the primary and promote the pressured follower to primary.
	tc.stopNode(sr.Primary)

	tc.waitUntil(10*time.Second, "pressured follower promoted cleanly to primary", func() bool {
		cur, exists := tc.coord.Table().Shard(sid)
		if !exists || cur.Primary != followerID || cur.MinCommittedTerm < cur.Term {
			return false
		}
		return followerRep.IsOpen() &&
			followerRep.Mode() == ModePrimary &&
			!followerQS.IsFenced() &&
			!followerQS.ReadyHub().IsResyncing()
	})

	// Claim and ack every single item from the newly promoted primary (draining
	// both hot HeadWindow and cold FIFO refills).
	seenIDs := make(map[string]bool, totalItems)
	tc.waitUntil(10*time.Second, "all items claimed and acked on promoted follower", func() bool {
		if len(seenIDs) == totalItems {
			return true
		}
		_ = followerQS.WithTable(func(qt *queueengine.Table) error {
			resp, err := qt.ClaimBatch(tc.ctx, stqueue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    2,
				LookaheadMS: 5_000,
				LeaseTTLMS:  30_000,
				ClientID:    "worker-after-failover",
			})
			if err != nil {
				return err
			}
			for _, it := range resp.Items {
				require.Equal(t, uint64(sid), it.LeaseToken>>44)
				seenIDs[string(it.ItemID)] = true
				if err := qt.AckLease(tc.ctx, stqueue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "worker-after-failover",
				}); err != nil {
					return err
				}
			}
			return nil
		})
		return len(seenIDs) == totalItems
	})

	require.Equal(t, expectedIDs, seenIDs, "every enqueued item must survive follower arena pressure and promotion")
	stats := followerQS.Table().Stats()
	require.Equal(t, int64(0), stats.BacklogSize)
	require.Equal(t, int64(0), stats.InProgCount)

	// Verify queueTestPtr helper didn't collide on scope bits.
	var scopeCheck [16]byte
	binary.LittleEndian.PutUint64(scopeCheck[:8], 1)
	require.Equal(t, scopeCheck, ptr.Scope.L1)
}
