package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	// DefaultKVCacheBytes is the default shared Pebble cache size per node (1 GiB).
	DefaultKVCacheBytes int64 = 1 << 30
	// DefaultKVMemTableBytes is the Pebble memtable size of each mounted KV
	// shard when NodeConfig.KVMemTableBytes is zero.
	DefaultKVMemTableBytes int = kvpebble.DefaultMemTableBytes
	// MinKVMemTableBytes is the minimum allowed per-shard Pebble memtable size
	// (1 MiB) when explicitly configured.
	MinKVMemTableBytes int64 = 1 << 20
	// MaxKVMemTableBytes is the maximum allowed per-shard Pebble memtable size
	// (< 4 GiB, matching Pebble's memtable size limit).
	MaxKVMemTableBytes int64 = (4 << 30) - 1
	// DefaultKVOverlayBytes is the default per-shard KV overlay memory budget (128 MiB).
	DefaultKVOverlayBytes int64 = 128 << 20
	// DefaultKVCommitPersistInterval is the default periodic interval for the
	// node-wide KV commit-persistence loop.
	DefaultKVCommitPersistInterval = 150 * time.Millisecond
	// DefaultKVCommitPersistMinInterval is the minimum spacing enforced between
	// consecutive early overlay-pressure wal.ckpt rewrites.
	DefaultKVCommitPersistMinInterval = 10 * time.Millisecond
	// DefaultKVSweepInterval is the default interval between primary KV TTL
	// sweep passes.
	DefaultKVSweepInterval = 5 * time.Second
	// DefaultKVSweepBatchLimit is the default maximum number of meta records
	// scanned per KV shard during one sweep pass.
	DefaultKVSweepBatchLimit = 2048
	// maxAdaptiveSweepPasses caps consecutive bounded sweep passes per shard
	// within one kvSweepLoop tick when a shard is actively draining expirations.
	maxAdaptiveSweepPasses = 4
	// maxAdaptiveSweepTimePerShard caps wall-clock time spent sweeping a single
	// KV shard within one kvSweepLoop tick across adaptive passes.
	maxAdaptiveSweepTimePerShard = 200 * time.Millisecond
	// DefaultKVAckTimeout is the default replication ack timeout for KV shards,
	// sized to tolerate WAL group-commit queueing behind concurrent multi-MiB
	// KV writes while still detecting frozen or dead peers within seconds.
	DefaultKVAckTimeout = 2 * time.Second
	// KV slow-follower / slow-primary / anti-flap latency-SLA defaults are
	// colocated in controller.go (DefaultKVSlowFollowerThresholdUS et al.).
	// DefaultKVMaxConcurrentBulkReadsPerShard caps concurrent bulk read handlers
	// per mounted KV shard so one stalled shard cannot starve healthy shards on
	// the same node.
	DefaultKVMaxConcurrentBulkReadsPerShard = 64
	defaultKVMaxConcurrentBulkReadsPerShard = DefaultKVMaxConcurrentBulkReadsPerShard
)

// ErrKVBulkReadLimit is returned when a KV shard's per-shard concurrent bulk
// read semaphore is saturated. Excess reads are shed without blocking so one
// stalled shard cannot exhaust node-wide bulk transport slots; callers and
// clients may safely retry with backoff.
var ErrKVBulkReadLimit = errors.New("cluster: kv concurrent bulk read limit exceeded")

// ValidateKVMemTableBytes verifies that memTableBytes is either 0 (use default)
// or within [MinKVMemTableBytes, MaxKVMemTableBytes].
func ValidateKVMemTableBytes(memTableBytes int) error {
	if memTableBytes == 0 {
		return nil
	}
	v := int64(memTableBytes)
	if v < MinKVMemTableBytes || v > MaxKVMemTableBytes {
		return fmt.Errorf("cluster: KVMemTableBytes must be 0 or in [%d, %d] (got %d): %w",
			MinKVMemTableBytes, MaxKVMemTableBytes, memTableBytes, statestore.ErrInvalidArg)
	}
	return nil
}

func (c NodeConfig) validateKVConfig() error {
	if c.KVPebblePoolDBs < 0 || c.KVPebblePoolDBs > pebblepool.MaxNumDBs {
		return fmt.Errorf("cluster: NodeConfig.KVPebblePoolDBs must be in [0, %d] (got %d): %w", pebblepool.MaxNumDBs, c.KVPebblePoolDBs, statestore.ErrInvalidArg)
	}
	if c.KVCacheBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.KVCacheBytes must be >= 0 (got %d): %w", c.KVCacheBytes, statestore.ErrInvalidArg)
	}
	if err := ValidateKVMemTableBytes(c.KVMemTableBytes); err != nil {
		return err
	}
	if c.KVMinBlockCacheBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.KVMinBlockCacheBytes must be >= 0 (got %d): %w", c.KVMinBlockCacheBytes, statestore.ErrInvalidArg)
	}
	if c.KVOverlayBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.KVOverlayBytes must be >= 0 (got %d): %w", c.KVOverlayBytes, statestore.ErrInvalidArg)
	}
	if c.KVOverlayPressureBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.KVOverlayPressureBytes must be >= 0 (got %d): %w", c.KVOverlayPressureBytes, statestore.ErrInvalidArg)
	}
	if c.KVCommitPersistInterval < 0 {
		return fmt.Errorf("cluster: NodeConfig.KVCommitPersistInterval must be >= 0 (got %v): %w", c.KVCommitPersistInterval, statestore.ErrInvalidArg)
	}
	if c.KVCommitPersistMinInterval < 0 {
		return fmt.Errorf("cluster: NodeConfig.KVCommitPersistMinInterval must be >= 0 (got %v): %w", c.KVCommitPersistMinInterval, statestore.ErrInvalidArg)
	}
	if c.KVSweepInterval < 0 {
		return fmt.Errorf("cluster: NodeConfig.KVSweepInterval must be >= 0 (got %v): %w", c.KVSweepInterval, statestore.ErrInvalidArg)
	}
	if c.KVSweepBatchLimit < 0 {
		return fmt.Errorf("cluster: NodeConfig.KVSweepBatchLimit must be >= 0 (got %d): %w", c.KVSweepBatchLimit, statestore.ErrInvalidArg)
	}
	if c.KVMaxConcurrentBulkReadsPerShard < 0 {
		return fmt.Errorf("cluster: NodeConfig.KVMaxConcurrentBulkReadsPerShard must be >= 0 (got %d): %w", c.KVMaxConcurrentBulkReadsPerShard, statestore.ErrInvalidArg)
	}
	return nil
}

func (c NodeConfig) withKVDefaults() NodeConfig {
	if c.KVPebblePoolDBs == 0 {
		c.KVPebblePoolDBs = pebblepool.DefaultKVNumDBs
	}
	if c.KVCacheBytes == 0 {
		c.KVCacheBytes = DefaultKVCacheBytes
	}
	if c.KVMemTableBytes == 0 {
		c.KVMemTableBytes = DefaultKVMemTableBytes
	}
	if c.KVMinBlockCacheBytes == 0 {
		c.KVMinBlockCacheBytes = DefaultMinKVBlockCacheBytes
	}
	if c.KVOverlayBytes == 0 {
		c.KVOverlayBytes = DefaultKVOverlayBytes
	}
	if c.KVOverlayPressureBytes == 0 {
		c.KVOverlayPressureBytes = c.KVOverlayBytes / 2
	}
	if c.KVCommitPersistInterval == 0 {
		c.KVCommitPersistInterval = DefaultKVCommitPersistInterval
	}
	if c.KVCommitPersistMinInterval == 0 {
		c.KVCommitPersistMinInterval = DefaultKVCommitPersistMinInterval
	}
	if c.KVSweepInterval == 0 {
		c.KVSweepInterval = DefaultKVSweepInterval
	}
	if c.KVSweepBatchLimit == 0 {
		c.KVSweepBatchLimit = DefaultKVSweepBatchLimit
	}
	if c.KVMaxConcurrentBulkReadsPerShard == 0 {
		c.KVMaxConcurrentBulkReadsPerShard = DefaultKVMaxConcurrentBulkReadsPerShard
	}
	return c
}

// KVGroup returns the mounted *KVGroup for a KV replication group (shardID),
// or nil if not hosted here or if shardID is not a KV group.
func (n *Node) KVGroup(shardID uint32) *KVGroup {
	ms := n.mountedShardFast(shardID)
	if ms == nil {
		return nil
	}
	return ms.kvGroup
}

// KVShard returns the mounted *KVGroup for shardID. Retained as a compatibility
// alias for Node.KVGroup until Phase 9 cleanup.
func (n *Node) KVShard(shardID uint32) *KVGroup {
	return n.KVGroup(shardID)
}

func (n *Node) getKVPool() (*pebblepool.Pool, *pebblepool.MemPool) {
	n.mu.RLock()
	p, mp := n.kvPool, n.kvMemPool
	n.mu.RUnlock()
	return p, mp
}

func (n *Node) openKVPool() error {
	n.kvPoolInitMu.Lock()
	defer n.kvPoolInitMu.Unlock()

	n.mu.RLock()
	closed := n.closed
	n.mu.RUnlock()
	if closed {
		return engine.ErrEngineClosed
	}

	if n.usesPebbleKV() {
		if p, _ := n.getKVPool(); p != nil {
			return nil
		}
		pfs := n.cfg.KVPebbleFS
		if pfs == nil {
			pfs = vfs.Default
		}
		poolDir := "kvpool"
		if n.cfg.DataDir != "" {
			poolDir = filepath.Join(n.cfg.DataDir, "kvpool")
		}
		numDBs := n.cfg.KVPebblePoolDBs
		if numDBs <= 0 {
			numDBs = pebblepool.DefaultKVNumDBs
		}
		sharedCache := n.getOrCreateKVCache()
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           poolDir,
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        numDBs,
			Cache:         sharedCache,
			Compactions:   n.pebbleCompactions,
			MemTableBytes: uint64(n.cfg.KVMemTableBytes),
			Logger:        n.logger,
			Clock:         n.clock,
		})
		if err != nil {
			return fmt.Errorf("cluster: open node kv pebblepool: %w", err)
		}
		n.mu.Lock()
		if n.closed {
			n.mu.Unlock()
			_ = pool.Close()
			return engine.ErrEngineClosed
		}
		n.kvPool = pool
		n.mu.Unlock()
		n.metrics.flushMu.Lock()
		n.metrics.kvPoolClosed = false
		n.metrics.flushMu.Unlock()
		return nil
	}
	if _, mp := n.getKVPool(); mp != nil {
		return nil
	}
	mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, n.clock)
	if err != nil {
		return fmt.Errorf("cluster: open node kv mempool: %w", err)
	}
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		_ = mp.Close()
		return engine.ErrEngineClosed
	}
	n.kvMemPool = mp
	n.mu.Unlock()
	return nil
}

func (n *Node) closeKVPool() error {
	n.kvPoolInitMu.Lock()
	defer n.kvPoolInitMu.Unlock()

	n.mu.Lock()
	pool := n.kvPool
	n.kvPool = nil
	mp := n.kvMemPool
	n.kvMemPool = nil
	n.mu.Unlock()

	var firstErr error
	if pool != nil {
		if err := pool.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if mp != nil {
		if err := mp.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	n.metrics.flushMu.Lock()
	n.metrics.kvPoolClosed = true
	clear(n.metrics.prevKVPebbleHealth)
	n.metrics.prevKVPebbleHealth = nil
	n.metrics.flushMu.Unlock()
	return firstErr
}

func (n *Node) getOrCreateKVCache() *pebble.Cache {
	n.kvCacheMu.Lock()
	defer n.kvCacheMu.Unlock()
	if n.kvSharedCache != nil {
		return n.kvSharedCache
	}
	if n.cfg.KVSharedCache != nil {
		n.kvSharedCache = n.cfg.KVSharedCache
		return n.kvSharedCache
	}
	n.kvSharedCache = pebble.NewCache(n.cfg.KVCacheBytes)
	n.kvOwnedCache = true
	return n.kvSharedCache
}

// closeKVCache releases the node-owned shared Pebble cache after all mounted KV
// shards have closed their Pebble databases.
func (n *Node) closeKVCache() {
	n.kvCacheMu.Lock()
	if n.kvOwnedCache && n.kvSharedCache != nil {
		n.kvSharedCache.Unref()
		n.kvSharedCache = nil
		n.kvOwnedCache = false
	}
	n.kvCacheMu.Unlock()
}

// KVNodeMetrics reports operational counters and gauges across all KV shards
// mounted on a Node.
type KVNodeMetrics struct {
	MountedShards        int
	OverlayPressureWakes uint64
	OverlayBytes         int64
	OverlayBudgetBytes   int64
	MaxApplyLagLSN       uint64
	TotalApplyLagLSN     uint64
	PersistCalls         uint64
	PersistErrors        uint64
	LastPersistErr       string
	LastPersistLatencyNS int64
	MaxPersistLatencyNS  int64
	SweepPasses          uint64
	SweepKeysDeleted     uint64
	SweepErrors          uint64
	LastSweepErr         string
}

type kvNodeMetricsState struct {
	overlayPressureWakes atomic.Uint64
	persistCalls         atomic.Uint64
	persistErrors        atomic.Uint64
	lastPersistErr       atomic.Pointer[string]
	lastPersistLatencyNS atomic.Int64
	maxPersistLatencyNS  atomic.Int64
	sweepPasses          atomic.Uint64
	sweepKeysDeleted     atomic.Uint64
	sweepErrors          atomic.Uint64
	lastSweepErr         atomic.Pointer[string]
	persistErrWarn       storemetrics.WarnLimiter
	sweepErrWarn         storemetrics.WarnLimiter
}

func (n *Node) kvClockTimes() (time.Duration, time.Time) {
	if n.clock != nil {
		return n.clock.MonoNow(), n.clock.Now()
	}
	now := time.Now()
	return time.Duration(now.UnixNano()), now
}

func (n *Node) recordKVPersist(elapsedNS int64, err error) {
	n.kvMetrics.persistCalls.Add(1)
	if elapsedNS < 0 {
		elapsedNS = 0
	}
	n.metrics.observeKVPersist(elapsedNS / int64(time.Microsecond))
	n.kvMetrics.lastPersistLatencyNS.Store(elapsedNS)
	for {
		prev := n.kvMetrics.maxPersistLatencyNS.Load()
		if elapsedNS <= prev || n.kvMetrics.maxPersistLatencyNS.CompareAndSwap(prev, elapsedNS) {
			break
		}
	}
	if err != nil && !errors.Is(err, wal.ErrWALClosed) {
		n.kvMetrics.persistErrors.Add(1)
		msg := err.Error()
		n.kvMetrics.lastPersistErr.Store(&msg)
	}
}

// KVMetrics returns a point-in-time snapshot of KV operational metrics for all
// KV shards mounted on this node.
func (n *Node) KVMetrics() KVNodeMetrics {
	kvShards := n.mountedKVShards()
	out := KVNodeMetrics{
		MountedShards:        len(kvShards),
		OverlayPressureWakes: n.kvMetrics.overlayPressureWakes.Load(),
		PersistCalls:         n.kvMetrics.persistCalls.Load(),
		PersistErrors:        n.kvMetrics.persistErrors.Load(),
		LastPersistLatencyNS: n.kvMetrics.lastPersistLatencyNS.Load(),
		MaxPersistLatencyNS:  n.kvMetrics.maxPersistLatencyNS.Load(),
		SweepPasses:          n.kvMetrics.sweepPasses.Load(),
		SweepKeysDeleted:     n.kvMetrics.sweepKeysDeleted.Load(),
		SweepErrors:          n.kvMetrics.sweepErrors.Load(),
	}
	if msg := n.kvMetrics.lastPersistErr.Load(); msg != nil {
		out.LastPersistErr = *msg
	}
	if msg := n.kvMetrics.lastSweepErr.Load(); msg != nil {
		out.LastSweepErr = *msg
	}
	for _, kv := range kvShards {
		out.OverlayBytes += kv.OverlayBytes()
		out.OverlayBudgetBytes += kv.OverlayBudget()
		committed := kv.CommittedLSN()
		if w := n.shardWAL(kv.ShardID()); w != nil {
			if wc := w.CommittedLSN(kv.ShardID()); wc > committed {
				committed = wc
			}
		}
		applied := kv.AppliedLSN()
		if committed > applied {
			lag := committed - applied
			out.TotalApplyLagLSN += lag
			if lag > out.MaxApplyLagLSN {
				out.MaxApplyLagLSN = lag
			}
		}
	}
	return out
}

func (n *Node) mountedPebbleCounts() (kvCount, queueCount int) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.kvPool != nil {
		kvCount = n.kvPool.NumDBs()
	}
	if n.queuePool != nil {
		queueCount = n.queuePool.NumDBs()
	}
	return kvCount, queueCount
}

func (n *Node) usesPebbleKV() bool {
	return !n.cfg.KVUseMemEngine && (n.cfg.DataDir != "" || n.cfg.KVPebbleFS != nil)
}

// effectiveKVPoolDBCount returns the actual number of KV pebblepool DBs
// sharing the node's Pebble cache. Once n.kvPool is open, all NumDBs() DBs are
// live regardless of how many KV shards are mounted; before openKVPool() runs,
// mounting any KV shard opens the full configured pool (KVPebblePoolDBs, or
// pebblepool.DefaultKVNumDBs when unset).
func (n *Node) effectiveKVPoolDBCount(kvShardCount int) int {
	n.mu.RLock()
	pool := n.kvPool
	n.mu.RUnlock()
	if pool != nil {
		return pool.NumDBs()
	}
	if kvShardCount <= 0 {
		return 0
	}
	poolDBs := n.cfg.KVPebblePoolDBs
	if poolDBs <= 0 {
		poolDBs = pebblepool.DefaultKVNumDBs
	}
	return poolDBs
}

func (n *Node) validatePebbleKVShardMount(sr ShardRow, targetKVCount, targetQueueCount int) error {
	kvDBs := n.effectiveKVPoolDBCount(targetKVCount)
	queueDBs := n.effectiveQueuePoolDBCount(targetQueueCount)
	if err := ValidateSharedPebbleCacheBudget(
		n.cfg.KVCacheBytes,
		n.cfg.KVMinBlockCacheBytes,
		kvDBs,
		int64(n.cfg.KVMemTableBytes),
		queueDBs,
		int64(n.cfg.QueueColdIndexMemTableBytes),
	); err != nil {
		return fmt.Errorf("cluster: mount kv shard %d: %w", sr.ShardID, err)
	}
	return nil
}

func (n *Node) mountKVShard(sr ShardRow, kvFS sys.FileStore, ms *mountedShard, repCfg *ReplicaConfig, skipBudgetCheck bool) error {
	var (
		pebbleDB *pebblepool.DB
		memDB    *pebblepool.MemDB
		pfs      vfs.FS
		kvDir    string
		isPebble bool
	)
	if !n.usesPebbleKV() {
		_, mp := n.getKVPool()
		if mp == nil {
			if err := n.openKVPool(); err != nil {
				return err
			}
			_, mp = n.getKVPool()
			if mp == nil {
				return engine.ErrEngineClosed
			}
		}
		memDB = mp.DBForGroup(sr.ShardID)
	} else {
		if !skipBudgetCheck {
			kvCount, queueCount := n.mountedPebbleCounts()
			if err := n.validatePebbleKVShardMount(sr, kvCount+1, queueCount); err != nil {
				return err
			}
		}
		pool, _ := n.getKVPool()
		if pool == nil {
			if err := n.openKVPool(); err != nil {
				return err
			}
			pool, _ = n.getKVPool()
			if pool == nil {
				return engine.ErrEngineClosed
			}
		}
		pfs = n.cfg.KVPebbleFS
		if pfs == nil {
			pfs = vfs.Default
		}
		if n.cfg.DataDir != "" {
			kvDir = filepath.Join(n.cfg.DataDir, fmt.Sprintf("shard-%d", sr.ShardID), "kv")
		} else {
			kvDir = fmt.Sprintf("shard-%d/kv", sr.ShardID)
		}
		parentDir := pfs.PathDir(kvDir)
		if err := pfs.MkdirAll(parentDir, 0o755); err != nil {
			return fmt.Errorf("cluster: mkdir kv parent dir for shard %d: %w", sr.ShardID, err)
		}
		if err := pebblesnap.SyncDir(pfs, parentDir); err != nil {
			return fmt.Errorf("cluster: sync kv parent dir for shard %d: %w", sr.ShardID, err)
		}
		grandparentDir := pfs.PathDir(parentDir)
		if grandparentDir != "" && grandparentDir != parentDir {
			if err := pebblesnap.SyncParentDir(pfs, grandparentDir); err != nil {
				return fmt.Errorf("cluster: sync kv grandparent dir for shard %d: %w", sr.ShardID, err)
			}
		}
		pebbleDB = pool.DBForGroup(sr.ShardID)
		isPebble = true
	}

	sid := sr.ShardID
	kvGroup, err := OpenKVGroup(KVGroupConfig{
		GroupID:                    sr.ShardID,
		NodeID:                     n.cfg.NodeID,
		TraceSink:                  n.cfg.TraceSink,
		Clock:                      n.clock,
		WALCoord:                   n.WALCoordinatorForShard(sr.ShardID),
		WAL:                        n.shardWAL(sr.ShardID),
		DirtySet:                   &n.runtimeDirty,
		PebbleDB:                   pebbleDB,
		MemDB:                      memDB,
		PebbleFS:                   pfs,
		SnapshotDir:                kvDir,
		MetaFS:                     kvFS,
		CommitTracking:             true,
		StartFenced:                true,
		DeferEngineApply:           true,
		OverlayBytes:               n.cfg.KVOverlayBytes,
		OverlayPressureBytes:       n.cfg.KVOverlayPressureBytes,
		OnOverlayPressure:          n.signalCommitPersist,
		OnMigrationSessionActivity: func() { n.partMigDirty.MarkDirty(sid) },
		Logger:                     n.logger,
	})
	if err != nil {
		return fmt.Errorf("cluster: open kv group %d: %w", sr.ShardID, err)
	}
	if curTbl := n.currentTable(); curTbl != nil {
		if err := kvGroup.SyncPartitionsFromTable(curTbl); err != nil {
			_ = kvGroup.Close()
			return fmt.Errorf("cluster: sync kv group %d partitions: %w", sr.ShardID, err)
		}
	}

	ms.kvGroup = kvGroup
	ms.kvPebble = isPebble
	bulkReadCap := n.cfg.KVMaxConcurrentBulkReadsPerShard
	if bulkReadCap <= 0 {
		bulkReadCap = DefaultKVMaxConcurrentBulkReadsPerShard
	}
	ms.kvBulkReadSem = make(chan struct{}, bulkReadCap)
	ms.store = kvGroup
	ms.snap = kvGroup
	repCfg.Store = kvGroup
	repCfg.OnPrimaryOpen = func() {
		if kvGroup.HasSweepableData() {
			n.sweepDirty.MarkDirty(sid)
		}
		if kvGroup.HasPendingReclaim() || kvGroup.HasPendingApply() {
			n.reclaimDirty.MarkDirty(sid)
		}
		if kvGroup.HasPendingApply() {
			n.commitDirty.MarkDirty(sid)
		}
	}
	if repCfg.AckTimeout <= 0 {
		repCfg.AckTimeout = DefaultKVAckTimeout
	}
	if repCfg.SlowFollowerThresholdUS == 0 {
		repCfg.SlowFollowerThresholdUS = DefaultKVSlowFollowerThresholdUS
	}
	if repCfg.SlowFollowerDuration <= 0 {
		repCfg.SlowFollowerDuration = DefaultKVSlowFollowerDuration
	}
	return nil
}

type deferredApplyShard interface {
	ShardID() uint32
	HasPendingApply() bool
	HasUnpersistedCommit() bool
	SyncDurableCommitToWAL()
	NotifyPersistedCommit()
	NeedsCommitPersistToUnblock(walCommitted, walPersisted uint64) bool
	NeedsPersistedNotify(walPersisted uint64) bool
	TracesCommitPersist() bool
	OnCommitPersisted(persistedLSN uint64)
}

var (
	_ deferredApplyShard = (*KVShard)(nil)
	_ deferredApplyShard = (*KVGroup)(nil)
	_ deferredApplyShard = (*QueueGroup)(nil)
)

func (n *Node) signalCommitPersist() {
	n.kvMetrics.overlayPressureWakes.Add(1)
	select {
	case n.kvPersistWakeCh <- struct{}{}:
	default:
	}
}

func (n *Node) signalKVCommitPersist() {
	n.signalCommitPersist()
}

func (n *Node) mountedKVShards() []*KVGroup {
	n.mu.RLock()
	if n.closed {
		n.mu.RUnlock()
		return nil
	}
	kvShards := make([]*KVGroup, 0, len(n.replicas))
	for _, ms := range n.replicas {
		if ms.kvGroup != nil {
			kvShards = append(kvShards, ms.kvGroup)
		}
	}
	n.mu.RUnlock()
	return kvShards
}

func (n *Node) seedMountedRuntimeDirty(ms *mountedShard) {
	if ms == nil {
		return
	}
	sid := ms.shardID
	w := n.shardWAL(sid)
	var walC, walP uint64
	if w != nil {
		walC = w.CommittedLSN(sid)
		walP = w.PersistedCommittedLSN(sid)
	}
	if ms.kvGroup != nil {
		if ms.kvGroup.HasPendingReclaim() || ms.kvGroup.HasPendingApply() {
			n.reclaimDirty.MarkDirty(sid)
		}
		if ms.kvGroup.HasPendingApply() || ms.kvGroup.HasUnpersistedCommit() || walC > walP || ms.kvGroup.NeedsPersistedNotify(walP) {
			n.commitDirty.MarkDirty(sid)
		}
		if ms.kvGroup.HasSweepableData() {
			n.sweepDirty.MarkDirty(sid)
		}
		if ms.kvGroup.HasActiveMigrationSessions() {
			n.partMigDirty.MarkDirty(sid)
		}
		return
	}
	if ms.queueGroup != nil {
		if ms.queueGroup.HasPendingReclaim() || ms.queueGroup.HasPendingApply() {
			n.reclaimDirty.MarkDirty(sid)
		}
		if ms.queueGroup.HasPendingApply() || ms.queueGroup.HasUnpersistedCommit() || walC > walP || ms.queueGroup.NeedsPersistedNotify(walP) {
			n.commitDirty.MarkDirty(sid)
		}
		if ms.queueGroup.HasLeaderWork() || ms.queueGroup.HasPendingReplicaDigest() {
			n.queueLeaderDirty.MarkDirty(sid)
		}
		if ms.queueGroup.HasMaintenanceWork() {
			n.queueMaintDirty.MarkDirty(sid)
		}
		if ms.queueGroup.HasActiveMigrationSessions() {
			n.partMigDirty.MarkDirty(sid)
		}
	}
}

func (n *Node) takeDirtyDeferredApplyShards() []deferredApplyShard {
	if !n.dirtyTrackingEnabled {
		n.mu.RLock()
		if n.closed {
			n.mu.RUnlock()
			return nil
		}
		shards := make([]deferredApplyShard, 0, len(n.replicas))
		for _, ms := range n.replicas {
			if ms.kvGroup != nil {
				shards = append(shards, ms.kvGroup)
			} else if ms.queueGroup != nil {
				shards = append(shards, ms.queueGroup)
			}
		}
		n.mu.RUnlock()
		return shards
	}
	n.fanoutRuntimeDirty()
	ids := n.commitDirty.TakeDirty(nil)
	if len(ids) == 0 {
		return nil
	}
	n.mu.RLock()
	if n.closed {
		n.mu.RUnlock()
		return nil
	}
	shards := make([]deferredApplyShard, 0, len(ids))
	for _, id := range ids {
		ms := n.replicas[id]
		if ms == nil {
			continue
		}
		if ms.kvGroup != nil {
			shards = append(shards, ms.kvGroup)
		} else if ms.queueGroup != nil {
			shards = append(shards, ms.queueGroup)
		}
	}
	n.mu.RUnlock()
	return shards
}

func (n *Node) remarkDirtyDeferredApplyShards(shards []deferredApplyShard, persistErr error) {
	for _, sh := range shards {
		sid := sh.ShardID()
		w := n.shardWAL(sid)
		if w != nil && w.Halted() {
			continue
		}
		var walC, walP uint64
		if w != nil {
			walC = w.CommittedLSN(sid)
			walP = w.PersistedCommittedLSN(sid)
		}
		if persistErr != nil || sh.HasPendingApply() || sh.HasUnpersistedCommit() || walC > walP || sh.NeedsPersistedNotify(walP) {
			n.commitDirty.MarkDirty(sid)
		}
	}
}

// hasUnpersistedCommit checks whether a WAL sync can save a newer commit point
// for any selected shard.  it first pushes any buffered quorum commits whose
// WAL records have since flushed into the WAL's in-memory commit map.
func (n *Node) hasUnpersistedCommit(shards []deferredApplyShard) bool {
	found := false
	for _, sh := range shards {
		sid := sh.ShardID()
		w := n.shardWAL(sid)
		if w == nil || w.Halted() {
			continue
		}
		sh.SyncDurableCommitToWAL()
		if w.CommittedLSN(sid) > w.PersistedCommittedLSN(sid) {
			found = true
		}
	}
	return found
}

// hasBufferedUnpersistedCommit reports whether any selected shard still has a
// committed LSN ahead of its persisted WAL commit watermark (for example,
// waiting for local WAL durability to catch up to a buffered quorum commit).
func (n *Node) hasBufferedUnpersistedCommit(shards []deferredApplyShard) bool {
	for _, sh := range shards {
		if sh.HasUnpersistedCommit() {
			return true
		}
	}
	return false
}

// hasUnpersistedCommitBlockingApply identifies shards that need a commit sync
// before apply or a spill can continue.
func (n *Node) hasUnpersistedCommitBlockingApply(shards []deferredApplyShard) bool {
	found := false
	for _, sh := range shards {
		sid := sh.ShardID()
		w := n.shardWAL(sid)
		if w == nil || w.Halted() {
			continue
		}
		sh.SyncDurableCommitToWAL()
		if found {
			continue
		}
		if sh.NeedsCommitPersistToUnblock(w.CommittedLSN(sid), w.PersistedCommittedLSN(sid)) {
			found = true
		}
	}
	return found
}

func (n *Node) persistDeferredCommits(shards []deferredApplyShard) error {
	if len(shards) == 0 {
		return nil
	}
	n.persistVisitedShards.Add(uint64(len(shards)))
	if len(n.walCoords) <= 1 || len(shards) == 1 {
		return n.persistStripeCommits(shards)
	}

	// each stripe has its own wal.ckpt.  a failed sync must not stop
	// another stripe from applying its persisted commits.
	groups := make([][]deferredApplyShard, len(n.walCoords))
	for _, sh := range shards {
		i := n.walLayout.Stripe(sh.ShardID())
		groups[i] = append(groups[i], sh)
	}
	var wg sync.WaitGroup
	errs := make([]error, len(groups))
	for i, group := range groups {
		if len(group) == 0 {
			continue
		}
		if len(group) == len(shards) {
			return n.persistStripeCommits(group)
		}
		wg.Go(func() {
			if err := n.persistStripeCommits(group); err != nil {
				errs[i] = fmt.Errorf("persist WAL stripe %d: %w", i, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (n *Node) persistStripeCommits(shards []deferredApplyShard) error {
	w := n.shardWAL(shards[0].ShardID())
	var persistErr error
	var advanced map[uint32]uint64
	if w != nil && !w.Halted() && n.hasUnpersistedCommit(shards) {
		for _, sh := range shards {
			if sh.TracesCommitPersist() {
				advanced = make(map[uint32]uint64)
				break
			}
		}
		start := n.clock.MonoNow()
		err := w.PersistCommittedAllTrace(advanced)
		elapsedNS := (n.clock.MonoNow() - start).Nanoseconds()
		n.recordKVPersist(elapsedNS, err)
		if err != nil && !errors.Is(err, wal.ErrWALClosed) {
			persistErr = err
		}
	}

	for _, sh := range shards {
		sh.OnCommitPersisted(advanced[sh.ShardID()])
	}
	n.remarkDirtyDeferredApplyShards(shards, persistErr)
	return persistErr
}

// PersistKVCommitsNow saves pending commits for marked KV and queue
// shards.  records already synced with a WAL batch can reach the engine
// without another write to wal.ckpt.
func (n *Node) PersistKVCommitsNow() error {
	return n.persistDeferredCommits(n.takeDirtyDeferredApplyShards())
}

// kvCommitPersistLoop lets a WAL batch carry the commit point.  an idle WAL or
// a full overlay needs a separate sync so apply can continue.
func (n *Node) kvCommitPersistLoop(ctx context.Context) {
	periodicCh := make(chan struct{}, 1)
	earlyCh := make(chan struct{}, 1)

	var timerMu sync.Mutex
	stopped := false
	var periodicTimer sys.Timer
	var earlyTimer sys.Timer
	earlyScheduled := false

	schedulePeriodic := func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if stopped {
			return
		}
		periodicTimer = n.clock.AfterFunc(n.cfg.KVCommitPersistInterval, func() {
			select {
			case periodicCh <- struct{}{}:
			default:
			}
		})
	}

	cancelEarly := func() {
		timerMu.Lock()
		if earlyTimer != nil {
			earlyTimer.Stop()
			earlyTimer = nil
		}
		earlyScheduled = false
		timerMu.Unlock()
		select {
		case <-earlyCh:
		default:
		}
	}

	scheduleEarly := func(delay time.Duration) {
		timerMu.Lock()
		defer timerMu.Unlock()
		if stopped || earlyScheduled {
			return
		}
		earlyScheduled = true
		earlyTimer = n.clock.AfterFunc(delay, func() {
			select {
			case earlyCh <- struct{}{}:
			default:
			}
		})
	}

	schedulePeriodic()
	defer func() {
		timerMu.Lock()
		stopped = true
		if periodicTimer != nil {
			periodicTimer.Stop()
		}
		if earlyTimer != nil {
			earlyTimer.Stop()
		}
		timerMu.Unlock()
	}()

	ckptFallbackInterval := n.cfg.KVCommitPersistInterval * 6
	if n.cfg.KVCommitPersistInterval >= DefaultKVCommitPersistInterval && ckptFallbackInterval < time.Second {
		ckptFallbackInterval = time.Second
	}

	var (
		hasPersisted    bool
		lastPersistMono time.Duration
		lastCkptMono    = n.clock.MonoNow()
	)
	runPersistPass := func(shards []deferredApplyShard) {
		cancelEarly()
		if err := n.persistDeferredCommits(shards); err != nil {
			mono, wall := n.kvClockTimes()
			if shouldLog, consecutive, suppressed := n.kvMetrics.persistErrWarn.Fail(mono, wall, err); shouldLog {
				n.log().Error("cluster: persist kv commits failed",
					"node_id", n.cfg.NodeID,
					"err", err,
					"consecutive", consecutive,
					"suppressed", suppressed,
				)
			}
		} else {
			n.kvMetrics.persistErrWarn.Succeed()
		}
		now := n.clock.MonoNow()
		lastPersistMono = now
		lastCkptMono = now
		hasPersisted = true
	}

	runEarlyPass := func() {
		shards := n.takeDirtyDeferredApplyShards()
		if len(shards) == 0 {
			return
		}
		if n.hasUnpersistedCommitBlockingApply(shards) {
			runPersistPass(shards)
			return
		}
		// Skip wal.ckpt rewrite when no shard is blocked on an unpersisted
		// commit watermark; wake any shard with pending apply work (or a queue
		// shard whose Table needs a WAL-piggybacked persisted commit) with zero I/O.
		n.persistVisitedShards.Add(uint64(len(shards)))
		for _, sh := range shards {
			sh.OnCommitPersisted(0)
		}
		n.remarkDirtyDeferredApplyShards(shards, nil)
		lastPersistMono = n.clock.MonoNow()
		hasPersisted = true
	}

	runPeriodicPass := func() {
		shards := n.takeDirtyDeferredApplyShards()
		if len(shards) == 0 {
			return
		}
		now := n.clock.MonoNow()
		if now-lastCkptMono >= ckptFallbackInterval {
			if n.hasUnpersistedCommit(shards) {
				runPersistPass(shards)
				return
			}
			if !n.hasBufferedUnpersistedCommit(shards) {
				lastCkptMono = now
			}
		} else {
			for _, sh := range shards {
				sh.SyncDurableCommitToWAL()
			}
		}
		// Zero-I/O apply drain using WAL-piggybacked persisted commit watermarks.
		n.persistVisitedShards.Add(uint64(len(shards)))
		for _, sh := range shards {
			sh.OnCommitPersisted(0)
		}
		n.remarkDirtyDeferredApplyShards(shards, nil)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-periodicCh:
			runPeriodicPass()
			schedulePeriodic()
		case <-earlyCh:
			cancelEarly()
			if hasPersisted {
				elapsed := n.clock.MonoNow() - lastPersistMono
				if elapsed < n.cfg.KVCommitPersistMinInterval {
					scheduleEarly(n.cfg.KVCommitPersistMinInterval - elapsed)
					continue
				}
			}
			runEarlyPass()
		case <-n.kvPersistWakeCh:
			if hasPersisted {
				elapsed := n.clock.MonoNow() - lastPersistMono
				if elapsed < n.cfg.KVCommitPersistMinInterval {
					scheduleEarly(n.cfg.KVCommitPersistMinInterval - elapsed)
					continue
				}
			}
			runEarlyPass()
		}
	}
}

func kvSweepSeed(shardID uint32, bootID string, nowNano int64) uint64 {
	h := fnv.New64a()
	var buf [12]byte
	binary.LittleEndian.PutUint32(buf[0:4], shardID)
	binary.LittleEndian.PutUint64(buf[4:12], uint64(nowNano))
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte(bootID))
	return h.Sum64()
}

// kvSweepLoop expires keys on the primary.  followers apply the resulting WAL
// records so clock differences cannot change which keys survive.
func (n *Node) kvSweepLoop(ctx context.Context) {
	tickCh := make(chan struct{}, 1)
	var timerMu sync.Mutex
	stopped := false
	var timer sys.Timer

	scheduleNext := func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if stopped {
			return
		}
		timer = n.clock.AfterFunc(n.cfg.KVSweepInterval, func() {
			select {
			case tickCh <- struct{}{}:
			default:
			}
		})
	}
	scheduleNext()
	defer func() {
		timerMu.Lock()
		stopped = true
		if timer != nil {
			timer.Stop()
		}
		timerMu.Unlock()
	}()

	cursors := make(map[uint32][]byte)
	initialized := make(map[uint32]bool)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tickCh:
			n.sweepMountedKVShards(ctx, cursors, initialized)
			scheduleNext()
		}
	}
}

// evictExpiredPartMigrationSessions evicts expired live-move read sessions and
// idle staging install buffers on both Primary and Follower KVGroups and
// QueueGroups without requiring TTL sweepable data, queue maintenance work, or
// primary status. Strictly O(1) zero-work when partMigDirty is empty.
func (n *Node) evictExpiredPartMigrationSessions() {
	n.partMigEvictMu.Lock()
	defer n.partMigEvictMu.Unlock()

	var groups []*mountedShard
	if n.dirtyTrackingEnabled {
		dirtyIDs := n.partMigDirty.TakeDirty(nil)
		if len(dirtyIDs) == 0 {
			return
		}
		n.mu.RLock()
		if n.closed {
			n.mu.RUnlock()
			return
		}
		groups = make([]*mountedShard, 0, len(dirtyIDs))
		for _, id := range dirtyIDs {
			if ms := n.replicas[id]; ms != nil && (ms.kvGroup != nil || ms.queueGroup != nil) {
				groups = append(groups, ms)
			}
		}
		n.mu.RUnlock()
	} else {
		n.mu.RLock()
		if n.closed {
			n.mu.RUnlock()
			return
		}
		for _, ms := range n.replicas {
			if (ms.kvGroup != nil && ms.kvGroup.HasActiveMigrationSessions()) ||
				(ms.queueGroup != nil && ms.queueGroup.HasActiveMigrationSessions()) {
				groups = append(groups, ms)
			}
		}
		n.mu.RUnlock()
	}
	for _, ms := range groups {
		stillActive := false
		if ms.kvGroup != nil {
			ms.kvGroup.EvictExpiredMigrationSessions()
			stillActive = stillActive || ms.kvGroup.HasActiveMigrationSessions()
		}
		if ms.queueGroup != nil {
			ms.queueGroup.EvictExpiredMigrationSessions()
			stillActive = stillActive || ms.queueGroup.HasActiveMigrationSessions()
		}
		if n.dirtyTrackingEnabled && stillActive {
			n.partMigDirty.MarkDirty(ms.shardID)
		}
	}
}

func (n *Node) sweepMountedKVShards(ctx context.Context, cursors map[uint32][]byte, initialized map[uint32]bool) {
	n.evictExpiredPartMigrationSessions()

	var shards []*mountedShard
	if n.dirtyTrackingEnabled {
		n.fanoutRuntimeDirty()
		dirtyIDs := n.sweepDirty.TakeDirty(nil)
		if len(dirtyIDs) == 0 {
			return
		}
		n.mu.RLock()
		if n.closed {
			n.mu.RUnlock()
			return
		}
		shards = make([]*mountedShard, 0, len(dirtyIDs))
		for _, id := range dirtyIDs {
			ms := n.replicas[id]
			if ms == nil || ms.kvGroup == nil {
				delete(cursors, id)
				delete(initialized, id)
				continue
			}
			shards = append(shards, ms)
		}
		if len(cursors) > len(n.replicas) {
			for id := range cursors {
				if ms := n.replicas[id]; ms == nil || ms.kvGroup == nil {
					delete(cursors, id)
				}
			}
		}
		if len(initialized) > len(n.replicas) {
			for id := range initialized {
				if ms := n.replicas[id]; ms == nil || ms.kvGroup == nil {
					delete(initialized, id)
				}
			}
		}
		n.mu.RUnlock()
	} else {
		n.mu.RLock()
		if n.closed {
			n.mu.RUnlock()
			return
		}
		shards = make([]*mountedShard, 0, len(n.replicas))
		for _, ms := range n.replicas {
			if ms.kvGroup != nil {
				shards = append(shards, ms)
			}
		}
		n.mu.RUnlock()
	}

	clk := n.clock
	batchLimit := n.cfg.KVSweepBatchLimit
	if batchLimit <= 0 {
		batchLimit = DefaultKVSweepBatchLimit
	}
	for _, ms := range shards {
		if ctx.Err() != nil {
			n.sweepDirty.MarkDirty(ms.shardID)
			continue
		}
		if ms.replica == nil || ms.replica.Mode() != ModePrimary || !ms.replica.IsOpen() || ms.kvGroup.IsFenced() || ms.replica.CheckPrimaryWrite() != nil {
			ms.kvGroup.ResetSweepCursors()
			delete(cursors, ms.shardID)
			delete(initialized, ms.shardID)
			// a lease can reopen without another write. keep the mark so
			// existing keys still expire.
			if ms.replica != nil && ms.replica.Mode() == ModePrimary && ms.kvGroup.HasSweepableData() {
				n.sweepDirty.MarkDirty(ms.shardID)
			}
			continue
		}
		if n.dirtyTrackingEnabled && !ms.kvGroup.HasSweepableData() {
			continue
		}
		n.kvSweepVisitedShards.Add(1)
		preInitialized := initialized[ms.shardID]
		if !preInitialized {
			seed := kvSweepSeed(ms.shardID, n.cfg.BootID, clk.Now().UnixNano())
			cursors[ms.shardID] = kvengine.SweepStartCursor(seed)
			initialized[ms.shardID] = true
		}
		shardStartMono := clk.MonoNow()
		stillPrimary := true
		for pass := 0; pass < maxAdaptiveSweepPasses; pass++ {
			if ctx.Err() != nil {
				break
			}
			if pass > 0 && clk.MonoNow()-shardStartMono >= maxAdaptiveSweepTimePerShard {
				break
			}
			if pass > 0 && (ms.replica == nil || ms.replica.Mode() != ModePrimary || !ms.replica.IsOpen() || ms.kvGroup.IsFenced() || ms.replica.CheckPrimaryWrite() != nil) {
				ms.kvGroup.ResetSweepCursors()
				delete(cursors, ms.shardID)
				delete(initialized, ms.shardID)
				stillPrimary = ms.replica != nil && ms.replica.Mode() == ModePrimary
				break
			}
			if rep := ms.replica.Replicator(); rep != nil && rep.pacingActive.Load() {
				break
			}

			parts := ms.kvGroup.ActiveSweepPartitions(n.dirtyTrackingEnabled)
			if len(parts) == 0 {
				break
			}

			var (
				deleted int
				hasMore bool
				err     error
			)
			remaining := batchLimit
			for partIdx, part := range parts {
				if remaining <= 0 || ctx.Err() != nil {
					break
				}
				// Advance the round-robin cursor past this partition so the next
				// pass or sweep tick starts at the following PartitionID even if
				// this partition exhausts remaining budget or the 200ms time cap.
				ms.kvGroup.SetNextSweepPartitionID(part.partID + 1)
				useExternal := len(parts) == 1 && pass == 0 && preInitialized
				seed := kvSweepSeed(ms.shardID^uint32(part.partID), n.cfg.BootID, clk.Now().UnixNano())
				next := part.getSweepCursor(seed, cursors[ms.shardID], useExternal)
				partEpoch := part.ownershipEpoch()
				for remaining > 0 {
					var scanned, count int
					err = ms.kvGroup.withPartitionMutation(ctx, part, partEpoch, func(ctx context.Context, tbl *kvengine.Table) error {
						var sweepErr error
						next, scanned, count, sweepErr = tbl.SweepBatch(ctx, next, remaining)
						return sweepErr
					})
					if errors.Is(err, ErrPartFrozen) ||
						errors.Is(err, ErrPartReclaimed) ||
						errors.Is(err, ErrPartStaleEpoch) ||
						errors.Is(err, ErrPartFutureEpoch) ||
						errors.Is(err, ErrPartNotFound) {
						// Partition transitioned out of sweepable state mid-pass.
						err = nil
						next = nil
						break
					}
					deleted += count
					remaining -= scanned
					if err != nil {
						break
					}
					part.setSweepCursor(next)
					if len(parts) == 1 && partIdx == 0 {
						cursors[ms.shardID] = next
					}
					if next != nil {
						hasMore = true
					}
					if next == nil || scanned == 0 || remaining <= 0 {
						break
					}
					if rep := ms.replica.Replicator(); rep != nil && rep.pacingActive.Load() {
						break
					}
					if clk.MonoNow()-shardStartMono >= maxAdaptiveSweepTimePerShard || ms.replica.CheckPrimaryWrite() != nil {
						break
					}
				}
				if err != nil {
					break
				}
				if rep := ms.replica.Replicator(); rep != nil && rep.pacingActive.Load() {
					break
				}
				if clk.MonoNow()-shardStartMono >= maxAdaptiveSweepTimePerShard || ms.replica.CheckPrimaryWrite() != nil {
					break
				}
			}

			n.kvMetrics.sweepPasses.Add(1)
			if deleted > 0 {
				n.kvMetrics.sweepKeysDeleted.Add(uint64(deleted))
			}
			if err != nil {
				if errors.Is(err, engine.ErrFenced) || errors.Is(err, ErrNotPrimary) || errors.Is(err, engine.ErrEngineClosed) {
					ms.kvGroup.ResetSweepCursors()
					delete(cursors, ms.shardID)
					delete(initialized, ms.shardID)
					stillPrimary = !errors.Is(err, engine.ErrEngineClosed) && ms.replica != nil && ms.replica.Mode() == ModePrimary
					break
				}
				if errors.Is(err, context.Canceled) {
					break
				}
				n.kvMetrics.sweepErrors.Add(1)
				msg := err.Error()
				n.kvMetrics.lastSweepErr.Store(&msg)
				mono, wall := n.kvClockTimes()
				if shouldLog, consecutive, suppressed := n.kvMetrics.sweepErrWarn.Fail(mono, wall, err); shouldLog {
					n.log().Warn("cluster: kv ttl sweep failed",
						"node_id", n.cfg.NodeID,
						"shard_id", ms.shardID,
						"err", err,
						"consecutive", consecutive,
						"suppressed", suppressed,
					)
				}
				break
			}
			n.kvMetrics.sweepErrWarn.Succeed()
			if deleted == 0 || !hasMore {
				break
			}
		}
		// Keep active primary KV shards in sweepDirty so future TTLs expire on
		// schedule; idle never-written shards and followers are skipped.
		if stillPrimary && ms.kvGroup.HasSweepableData() {
			n.sweepDirty.MarkDirty(ms.shardID)
		}
	}
}

func (n *Node) primaryAddrForGroup(tbl *Table, groupID uint32) string {
	if tbl == nil || groupID == 0 {
		return ""
	}
	sr, ok := tbl.Shard(groupID)
	if !ok || sr.Primary == "" {
		return ""
	}
	return n.resolveNodeAddr(tbl, sr.Primary)
}

func (n *Node) maybePartitionMovedError(
	shardID uint32,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	err error,
) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, engine.ErrMutationOutcomeUnknown) || !partID.Valid() {
		return err
	}
	if !errors.Is(err, ErrPartNotFound) &&
		!errors.Is(err, ErrPartReclaimed) &&
		!errors.Is(err, ErrPartStaleEpoch) {
		return err
	}
	tbl := n.currentTable()
	if tbl == nil {
		return err
	}
	row, ok := tbl.Partition(partID)
	if !ok {
		return err
	}
	if row.OwnerGroupID != shardID || (reqEpoch > 0 && row.OwnershipEpoch > reqEpoch) {
		return &PartitionMovedError{
			PartitionID:    row.PartitionID,
			OwnerGroupID:   row.OwnerGroupID,
			OwnershipEpoch: row.OwnershipEpoch,
			PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
		}
	}
	return err
}

func (n *Node) validateKVShardAccess(
	hdr ClientHeader,
	key kvstore.Key,
	isWrite bool,
) (*mountedShard, *kvGroupPartition, kvPartReadToken, partition.OwnershipEpoch, uint64, error) {
	tbl := n.currentTable()
	var (
		tableVer   uint64
		expectedID uint32
		partRow    PartitionRow
		hasPartRow bool
	)
	if tbl != nil {
		tableVer = tbl.Version
		if row, sr, ok := tbl.RouteKVKeyPartition(key); ok {
			expectedID = sr.ShardID
			partRow = row
			hasPartRow = true
			if sr.ShardID != hdr.ShardID {
				if hdr.PartitionID == row.PartitionID {
					return nil, nil, kvPartReadToken{}, 0, 0, &PartitionMovedError{
						PartitionID:    row.PartitionID,
						OwnerGroupID:   row.OwnerGroupID,
						OwnershipEpoch: row.OwnershipEpoch,
						PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
					}
				}
				return nil, nil, kvPartReadToken{}, 0, 0, &WrongShardError{
					ShardID:         hdr.ShardID,
					ExpectedShardID: sr.ShardID,
					TableVersion:    tableVer,
					Reason:          "kv key routes to a different shard",
				}
			}
			if hdr.PartitionID != 0 && hdr.PartitionID != row.PartitionID {
				return nil, nil, kvPartReadToken{}, 0, 0, &WrongShardError{
					ShardID:         hdr.ShardID,
					ExpectedShardID: sr.ShardID,
					TableVersion:    tableVer,
					Reason:          "kv key routes to a different partition",
				}
			}
			if hdr.OwnershipEpoch != 0 && hdr.OwnershipEpoch < row.OwnershipEpoch {
				return nil, nil, kvPartReadToken{}, 0, 0, &PartitionMovedError{
					PartitionID:    row.PartitionID,
					OwnerGroupID:   row.OwnerGroupID,
					OwnershipEpoch: row.OwnershipEpoch,
					PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
				}
			}
		} else if expected, ok := tbl.RouteKVKey(key); ok {
			expectedID = expected.ShardID
			if expected.ShardID != hdr.ShardID {
				return nil, nil, kvPartReadToken{}, 0, 0, &WrongShardError{
					ShardID:         hdr.ShardID,
					ExpectedShardID: expected.ShardID,
					TableVersion:    tableVer,
					Reason:          "kv key routes to a different shard",
				}
			}
		}
	}

	ms := n.mountedShardFast(hdr.ShardID)
	if !mountedShardMatchesKind(ms, ShardKindKV) {
		if hasPartRow && partRow.OwnerGroupID != hdr.ShardID {
			return nil, nil, kvPartReadToken{}, 0, 0, &PartitionMovedError{
				PartitionID:    partRow.PartitionID,
				OwnerGroupID:   partRow.OwnerGroupID,
				OwnershipEpoch: partRow.OwnershipEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, partRow.OwnerGroupID),
			}
		}
		return nil, nil, kvPartReadToken{}, 0, 0, &WrongShardError{
			ShardID:         hdr.ShardID,
			ExpectedShardID: expectedID,
			TableVersion:    tableVer,
			Reason:          "kv shard not mounted on node",
		}
	}

	var termBefore uint64
	if isWrite {
		if err := ms.replica.CheckPrimaryWrite(); err != nil {
			return ms, nil, kvPartReadToken{}, 0, 0, err
		}
	} else {
		term, err := ms.replica.CheckPrimaryReadTerm()
		if err != nil {
			return ms, nil, kvPartReadToken{}, 0, 0, err
		}
		termBefore = term
	}

	partID := hdr.PartitionID
	reqEpoch := hdr.OwnershipEpoch
	if partID == 0 {
		if hasPartRow {
			partID = partRow.PartitionID
		} else {
			partID = defaultKVPartitionIDForGroup(hdr.ShardID)
		}
	}
	if reqEpoch == 0 {
		if hasPartRow && partRow.OwnershipEpoch > 0 {
			reqEpoch = partRow.OwnershipEpoch
		} else {
			reqEpoch = 1
		}
	}

	part, readTok, err := ms.kvGroup.PartitionForAccess(partID, reqEpoch, isWrite)
	if err != nil {
		return ms, nil, kvPartReadToken{}, reqEpoch, termBefore, n.maybePartitionMovedError(hdr.ShardID, partID, reqEpoch, err)
	}
	return ms, part, readTok, reqEpoch, termBefore, nil
}

// recheckKVRead re-verifies primary lease/term continuity AND partition
// freeze/epoch validity after a linearizable KV read completes, closing the
// LinearizableReadsFresh race window with concurrent FreezePartition or epoch
// transitions.
func (n *Node) recheckKVRead(
	ms *mountedShard,
	part *kvGroupPartition,
	termBefore uint64,
	readTok kvPartReadToken,
	err error,
) error {
	if checkErr := recheckRead(ms, termBefore, nil); checkErr != nil {
		return checkErr
	}
	if part != nil {
		if checkErr := part.CheckReadStillValid(readTok); checkErr != nil {
			return n.maybePartitionMovedError(ms.shardID, part.partID, readTok.epoch, checkErr)
		}
	}
	return err
}

// acquireKVBulkReadSem claims a per-shard bulk read slot without blocking so a
// stalled shard cannot use node-wide transport bulk handler slots above its
// per-shard cap and starve healthy shards or run RPCs.
func acquireKVBulkReadSem(ctx context.Context, ms *mountedShard) (func(), error) {
	if ms.kvBulkReadSem == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, contextCauseOrErr(ctx)
	}
	select {
	case ms.kvBulkReadSem <- struct{}{}:
		return func() { <-ms.kvBulkReadSem }, nil
	default:
		return nil, fmt.Errorf("cluster: kv shard %d concurrent bulk read limit (%d) exceeded: %w: %w",
			ms.shardID, cap(ms.kvBulkReadSem), ErrKVBulkReadLimit, statestore.ErrLimitExceeded)
	}
}

func kvOutcomeForKey(k kvstore.Key) clientRPCOutcome {
	return clientRPCOutcome{
		shardKind: ShardKindKV,
		kvKey:     k,
		hasKVKey:  true,
	}
}

func (s *KVShard) withMutation(ctx context.Context, fn func(context.Context, *kvengine.Table) error) error {
	ctx, finish := engine.WithDeferredPostCommitWait(ctx)
	defer finish()
	return s.WithTable(func(tbl *kvengine.Table) error { return fn(ctx, tbl) })
}

func (n *Node) handleKVClientRPC(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	id, b, _, err := n.dispatchKVClientRPC(ctx, msgID, payload)
	return id, b, err
}

func (n *Node) dispatchKVClientRPC(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, clientRPCOutcome, error) {
	switch msgID {
	case MsgKVGet:
		req, err := DecodeKVGetReq(payload)
		if err != nil {
			b, encErr := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		out := kvOutcomeForKey(req.Key)
		ms, part, readTok, _, termBefore, err := n.validateKVShardAccess(req.Header, req.Key, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		release, err := acquireKVBulkReadSem(ctx, ms)
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		defer release()
		maxResp := tcp.MaxResponseBytes(ctx)
		maxValBytes := -1
		if maxResp > 0 {
			headerBytes := kvGetRespEncodedLen(0)
			if maxResp >= headerBytes {
				maxValBytes = maxResp - headerBytes
			} else {
				maxValBytes = 0
			}
		}
		var (
			encoded  []byte
			encErr   error
			valLen   int64
			tooLarge bool
		)
		err = ms.kvGroup.WithPartitionTable(part, func(kvTbl *kvengine.Table) error {
			getErr := kvTbl.GetViewWithMaxBytes(ctx, req.Key, maxValBytes, func(meta kvstore.Meta, val []byte) error {
				valLen = int64(len(val))
				if maxResp > 0 && kvGetRespEncodedLen(len(val)) > maxResp {
					tooLarge = true
					return nil
				}
				encoded, encErr = EncodeKVGetResp(KVGetResp{
					Meta:  meta,
					Value: val,
				})
				return nil
			})
			if maxResp > 0 && errors.Is(getErr, kvstore.ErrTooLarge) {
				tooLarge = true
				return nil
			}
			return getErr
		})
		if err = n.recheckKVRead(ms, part, termBefore, readTok, err); err != nil {
			err = n.mapFencedError(req.Header.ShardID, err)
			out.wireErr = err
			b, errEnc := EncodeKVGetResp(KVGetResp{
				Err: EncodeWireError(err),
			})
			return msgID, b, out, errEnc
		}
		if tooLarge {
			return msgID, nil, out, tcp.ErrFrameTooLarge
		}
		out.readBytes = valLen
		return msgID, encoded, out, encErr

	case MsgKVSet:
		req, err := decodeKVSetReqBorrowed(payload)
		if err != nil {
			b, encErr := EncodeKVSetResp(KVSetResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		out := kvOutcomeForKey(req.Key)
		out.writeBytes = int64(len(req.Value))
		ms, part, _, reqEpoch, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVSetResp(KVSetResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var meta kvstore.Meta
		err = ms.kvGroup.withPartitionMutation(ctx, part, reqEpoch, func(ctx context.Context, kvTbl *kvengine.Table) error {
			var setErr error
			meta, setErr = kvTbl.Set(ctx, kvstore.SetReq{
				Key:         req.Key,
				Value:       req.Value,
				Expected:    req.Expected,
				TTL:         req.TTL,
				ExpiresAtMS: req.ExpiresAtMS,
			})
			return setErr
		})
		err = n.maybePartitionMovedError(req.Header.ShardID, part.partID, reqEpoch, n.mapFencedError(req.Header.ShardID, err))
		out.wireErr = err
		b, encErr := EncodeKVSetResp(KVSetResp{
			Err:  EncodeWireError(err),
			Meta: meta,
		})
		return msgID, b, out, encErr

	case MsgKVDelete:
		req, err := DecodeKVDeleteReq(payload)
		if err != nil {
			b, encErr := EncodeKVDeleteResp(KVDeleteResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		out := kvOutcomeForKey(req.Key)
		out.writeBytes = int64(len(payload))
		ms, part, _, reqEpoch, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVDeleteResp(KVDeleteResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.kvGroup.withPartitionMutation(ctx, part, reqEpoch, func(ctx context.Context, kvTbl *kvengine.Table) error {
			return kvTbl.Delete(ctx, kvstore.DeleteReq{
				Key:                 req.Key,
				Expected:            req.Expected,
				ExpectedExpiresAtMS: req.ExpectedExpiresAtMS,
			})
		})
		err = n.maybePartitionMovedError(req.Header.ShardID, part.partID, reqEpoch, n.mapFencedError(req.Header.ShardID, err))
		out.wireErr = err
		b, encErr := EncodeKVDeleteResp(KVDeleteResp{
			Err: EncodeWireError(err),
		})
		return msgID, b, out, encErr

	case MsgKVExtend:
		req, err := DecodeKVExtendReq(payload)
		if err != nil {
			b, encErr := EncodeKVExtendResp(KVExtendResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		out := kvOutcomeForKey(req.Key)
		out.writeBytes = int64(len(payload))
		ms, part, _, reqEpoch, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVExtendResp(KVExtendResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.kvGroup.withPartitionMutation(ctx, part, reqEpoch, func(ctx context.Context, kvTbl *kvengine.Table) error {
			return kvTbl.Extend(ctx, req.Key, req.ExpiresAtMS)
		})
		err = n.maybePartitionMovedError(req.Header.ShardID, part.partID, reqEpoch, n.mapFencedError(req.Header.ShardID, err))
		out.wireErr = err
		b, encErr := EncodeKVExtendResp(KVExtendResp{
			Err: EncodeWireError(err),
		})
		return msgID, b, out, encErr

	case MsgKVListPush:
		req, err := decodeKVListPushReqBorrowed(payload)
		if err != nil {
			b, encErr := EncodeKVListPushResp(KVListPushResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		out := kvOutcomeForKey(req.Key)
		out.writeBytes = int64(len(req.Item.Value))
		ms, part, _, reqEpoch, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVListPushResp(KVListPushResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var pushed bool
		err = ms.kvGroup.withPartitionMutation(ctx, part, reqEpoch, func(ctx context.Context, kvTbl *kvengine.Table) error {
			var pushErr error
			pushed, pushErr = kvTbl.Push(ctx, kvstore.PushReq{
				Key:         req.Key,
				Item:        req.Item,
				Overwrite:   req.Overwrite,
				MaxItems:    req.MaxItems,
				MaxBytes:    req.MaxBytes,
				TTL:         req.TTL,
				ExpiresAtMS: req.ExpiresAtMS,
			})
			return pushErr
		})
		err = n.maybePartitionMovedError(req.Header.ShardID, part.partID, reqEpoch, n.mapFencedError(req.Header.ShardID, err))
		out.wireErr = err
		b, encErr := EncodeKVListPushResp(KVListPushResp{
			Err:    EncodeWireError(err),
			Pushed: pushed,
		})
		return msgID, b, out, encErr

	case MsgKVListPeek:
		req, err := DecodeKVListPeekReq(payload)
		if err != nil {
			b, encErr := EncodeKVListPeekResp(KVListPeekResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		out := kvOutcomeForKey(req.Key)
		ms, part, readTok, _, termBefore, err := n.validateKVShardAccess(req.Header, req.Key, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVListPeekResp(KVListPeekResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		release, err := acquireKVBulkReadSem(ctx, ms)
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVListPeekResp(KVListPeekResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		defer release()
		var (
			items     []kvstore.Item
			meta      kvstore.Meta
			truncated bool
		)
		err = ms.kvGroup.WithPartitionTable(part, func(kvTbl *kvengine.Table) error {
			var peekErr error
			items, meta, truncated, peekErr = kvTbl.PeekRangeBoundedWithMeta(
				ctx,
				req.Key,
				req.Limit,
				req.MinSeq,
				req.MaxSeq,
				MaxKVListPeekResponseBytes-KVListPeekRespHeaderBytes,
				KVListPeekItemWireOverhead,
			)
			return peekErr
		})
		if err = n.recheckKVRead(ms, part, termBefore, readTok, err); err != nil {
			items = nil
			meta = kvstore.Meta{}
			truncated = false
		}
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		if err == nil {
			var readBytes int64
			for i := range items {
				readBytes += int64(len(items[i].Value))
			}
			out.readBytes = readBytes
		}
		b, encErr := EncodeKVListPeekResp(KVListPeekResp{
			Err:       EncodeWireError(err),
			Items:     items,
			Version:   meta.Version,
			LastSeq:   meta.LastSeq,
			Truncated: truncated,
		})
		return msgID, b, out, encErr

	case MsgKVListRemove:
		req, err := DecodeKVListRemoveReq(payload)
		if err != nil {
			b, encErr := EncodeKVListRemoveResp(KVListRemoveResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		out := kvOutcomeForKey(req.Key)
		out.writeBytes = int64(len(payload))
		ms, part, _, reqEpoch, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVListRemoveResp(KVListRemoveResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.kvGroup.withPartitionMutation(ctx, part, reqEpoch, func(ctx context.Context, kvTbl *kvengine.Table) error {
			return kvTbl.Remove(ctx, kvstore.RemoveReq{
				Key:         req.Key,
				IDs:         req.IDs,
				TTL:         req.TTL,
				ExpiresAtMS: req.ExpiresAtMS,
			})
		})
		err = n.maybePartitionMovedError(req.Header.ShardID, part.partID, reqEpoch, n.mapFencedError(req.Header.ShardID, err))
		out.wireErr = err
		b, encErr := EncodeKVListRemoveResp(KVListRemoveResp{
			Err: EncodeWireError(err),
		})
		return msgID, b, out, encErr

	case MsgKVListClear:
		req, err := DecodeKVListClearReq(payload)
		if err != nil {
			b, encErr := EncodeKVListClearResp(KVListClearResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		out := kvOutcomeForKey(req.Key)
		out.writeBytes = int64(len(payload))
		ms, part, _, reqEpoch, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVListClearResp(KVListClearResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.kvGroup.withPartitionMutation(ctx, part, reqEpoch, func(ctx context.Context, kvTbl *kvengine.Table) error {
			return kvTbl.Clear(ctx, req.Key)
		})
		err = n.maybePartitionMovedError(req.Header.ShardID, part.partID, reqEpoch, n.mapFencedError(req.Header.ShardID, err))
		out.wireErr = err
		b, encErr := EncodeKVListClearResp(KVListClearResp{
			Err: EncodeWireError(err),
		})
		return msgID, b, out, encErr

	case MsgKVListStat:
		req, err := DecodeKVListStatReq(payload)
		if err != nil {
			b, encErr := EncodeKVListStatResp(KVListStatResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		out := kvOutcomeForKey(req.Key)
		ms, part, readTok, _, termBefore, err := n.validateKVShardAccess(req.Header, req.Key, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVListStatResp(KVListStatResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var stat kvstore.ListStat
		err = ms.kvGroup.WithPartitionTable(part, func(kvTbl *kvengine.Table) error {
			var statErr error
			stat, statErr = kvTbl.Stat(ctx, req.Key)
			return statErr
		})
		if err = n.recheckKVRead(ms, part, termBefore, readTok, err); err != nil {
			stat = kvstore.ListStat{}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		b, encErr := EncodeKVListStatResp(KVListStatResp{
			Err:  EncodeWireError(err),
			Stat: stat,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgKVRange:
		req, err := DecodeKVRangeReq(payload)
		if err != nil {
			b, encErr := EncodeKVRangeResp(KVRangeResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		if req.Kind != kvstore.KindValue {
			err := kvstore.ErrInvalidKey
			b, encErr := EncodeKVRangeResp(KVRangeResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		routeKey, err := kvstore.DirRouteKey(req.Tenant, req.Kind, req.Namespace, req.Directory)
		if err != nil {
			b, encErr := EncodeKVRangeResp(KVRangeResp{Err: EncodeWireError(err)})
			return msgID, b, clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, encErr
		}
		out := kvOutcomeForKey(routeKey)
		ms, part, readTok, _, termBefore, err := n.validateKVShardAccess(req.Header, routeKey, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVRangeResp(KVRangeResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		release, err := acquireKVBulkReadSem(ctx, ms)
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeKVRangeResp(KVRangeResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		defer release()
		limit := int(min(req.Limit, uint32(kvstore.MaxRangeLimit)))
		maxBytes := int(min(req.MaxBytes, uint32(kvstore.MaxRangeWireBytes)))
		maxResp := tcp.MaxResponseBytes(ctx)
		var (
			resp     kvstore.RangeResp
			tooLarge bool
		)
		err = ms.kvGroup.WithPartitionTable(part, func(kvTbl *kvengine.Table) error {
			var rangeErr error
			resp, rangeErr = kvTbl.RangeWithWireLimit(ctx, kvstore.RangeReq{
				Tenant:    req.Tenant,
				Kind:      req.Kind,
				Namespace: req.Namespace,
				Directory: req.Directory,
				Prefix:    req.Prefix,
				Start:     req.Start,
				End:       req.End,
				After:     req.After,
				Limit:     limit,
				MaxBytes:  maxBytes,
				KeysOnly:  req.KeysOnly,
				Reverse:   req.Reverse,
			}, maxResp)
			if maxResp > 0 && errors.Is(rangeErr, kvstore.ErrTooLarge) {
				tooLarge = true
				return nil
			}
			return rangeErr
		})
		if err = n.recheckKVRead(ms, part, termBefore, readTok, err); err != nil {
			resp = kvstore.RangeResp{}
			tooLarge = false
		}
		if tooLarge {
			return msgID, nil, out, tcp.ErrFrameTooLarge
		}
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		b, encErr := EncodeKVRangeResp(KVRangeResp{
			Err:        EncodeWireError(err),
			Entries:    resp.Entries,
			NextCursor: resp.NextCursor,
			HasMore:    resp.HasMore,
		})
		if encErr != nil {
			return msgID, nil, out, encErr
		}
		if maxResp > 0 && len(b) > maxResp {
			return msgID, nil, out, tcp.ErrFrameTooLarge
		}
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, nil

	default:
		err := fmt.Errorf("%w: unsupported kv client msgID %d", ErrInvalidMessage, msgID)
		return msgID, EncodeErrorResp(err), clientRPCOutcome{shardKind: ShardKindKV, wireErr: err}, nil
	}
}
