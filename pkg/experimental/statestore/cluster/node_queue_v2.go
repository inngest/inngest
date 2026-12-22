package cluster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// DefaultQueueDirectColdLeadMS is the default far-future scheduling lead
	// time (60s) above which Queue v2 routes newly enqueued items directly into
	// cold storage with zero hot arena bytes allocated.
	DefaultQueueDirectColdLeadMS int64 = 60_000
	// DefaultQueueMaxSegmentsPerSST is the default sealed coldlog segment fan-in
	// threshold triggering a coldstore SST flush.
	DefaultQueueMaxSegmentsPerSST int = 64
	// DefaultQueueMaxSSTDueSpanMS is the default due-timestamp span (30s)
	// triggering a coldstore SST flush.
	DefaultQueueMaxSSTDueSpanMS int64 = 30_000
	// DefaultQueueColdLogSegmentBytes is the default target size for sealed
	// Queue v2 coldlog segments (4 MiB).
	DefaultQueueColdLogSegmentBytes int64 = 4 << 20
	// DefaultQueueColdLogSealIdleAge is the default idle age before periodic
	// maintenance seals an active non-empty coldlog segment (30s).
	DefaultQueueColdLogSealIdleAge = 30 * time.Second
	// DefaultQueueReadPoolMaxBytes is the default node-wide read-buffer credit
	// cap shared across all mounted Queue v2 partitions (64 MiB).
	DefaultQueueReadPoolMaxBytes int64 = 64 << 20
	// DefaultQueueReadPoolMaxTenantBytes is the default per-tenant read-buffer
	// credit cap inside the shared Queue v2 ReadBufferPool (16 MiB).
	DefaultQueueReadPoolMaxTenantBytes int64 = 16 << 20
	// DefaultQueueV2NodeArenaBudgetBytes is the bounded default node-wide Queue
	// v2 ElasticArenaBudget (256 MiB) used when a Node is opened directly with
	// QueueV2: true without clusterfx memory planning or explicit arena sizing.
	DefaultQueueV2NodeArenaBudgetBytes int64 = 256 << 20
	// DefaultQueueColdLogMaxOpenFDs is the default node-wide open file descriptor
	// limit shared across all mounted Queue v2 coldlog stores.
	DefaultQueueColdLogMaxOpenFDs = 256
	// DefaultQueueSpillPoolNodeMaxBytes is the default node-wide coldstore spill
	// pool byte cap shared across all mounted Queue v2 partitions (64 MiB).
	DefaultQueueSpillPoolNodeMaxBytes int64 = 64 << 20
	maxAutoQueueSpillPoolNodeBytes    int64 = 256 << 20
	// queueV2ReplicaDigestIntervalMS is the minimum per-partition interval (10s)
	// between periodic OpReplicaDigest emissions on active primary partitions.
	queueV2ReplicaDigestIntervalMS int64 = 10_000
)

// ValidateQueueV2Config validates all Queue v2 configuration fields on NodeConfig.
func (c NodeConfig) ValidateQueueV2Config() error {
	return c.validateQueueV2Config()
}

func (c NodeConfig) validateQueueV2Config() error {
	if c.QueuePebblePoolDBs < 0 || c.QueuePebblePoolDBs > pebblepool.MaxNumDBs {
		return fmt.Errorf("cluster: NodeConfig.QueuePebblePoolDBs must be in [0, %d] (got %d): %w",
			pebblepool.MaxNumDBs, c.QueuePebblePoolDBs, statestore.ErrInvalidArg)
	}
	if c.QueueDirectColdLeadMS < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueDirectColdLeadMS must be >= 0 (got %d): %w",
			c.QueueDirectColdLeadMS, statestore.ErrInvalidArg)
	}
	if c.QueueMaxSegmentsPerSST < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueMaxSegmentsPerSST must be >= 0 (got %d): %w",
			c.QueueMaxSegmentsPerSST, statestore.ErrInvalidArg)
	}
	if c.QueueMaxSSTDueSpanMS < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueMaxSSTDueSpanMS must be >= 0 (got %d): %w",
			c.QueueMaxSSTDueSpanMS, statestore.ErrInvalidArg)
	}
	if c.QueueColdLogSegmentBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueColdLogSegmentBytes must be >= 0 (got %d): %w",
			c.QueueColdLogSegmentBytes, statestore.ErrInvalidArg)
	}
	if c.QueueColdLogSegmentBytes > 0 {
		minSeg := int64(coldlog.HeaderSize + coldlog.FooterSize)
		if c.QueueColdLogSegmentBytes < minSeg || c.QueueColdLogSegmentBytes%coldlog.PageSize != 0 {
			return fmt.Errorf("cluster: NodeConfig.QueueColdLogSegmentBytes (%d) must be a multiple of %d and at least %d: %w",
				c.QueueColdLogSegmentBytes, coldlog.PageSize, minSeg, statestore.ErrInvalidArg)
		}
	}
	if c.QueueColdLogSealIdleAge < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueColdLogSealIdleAge must be >= 0 (got %v): %w",
			c.QueueColdLogSealIdleAge, statestore.ErrInvalidArg)
	}
	if c.QueueReadPoolMaxBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueReadPoolMaxBytes must be >= 0 (got %d): %w",
			c.QueueReadPoolMaxBytes, statestore.ErrInvalidArg)
	}
	if c.QueueReadPoolMaxBytes > 0 && (c.QueueReadPoolMaxBytes < coldlog.PageSize || c.QueueReadPoolMaxBytes%coldlog.PageSize != 0) {
		return fmt.Errorf("cluster: NodeConfig.QueueReadPoolMaxBytes (%d) must be a positive multiple of %d: %w",
			c.QueueReadPoolMaxBytes, coldlog.PageSize, statestore.ErrInvalidArg)
	}
	if c.QueueReadPoolMaxTenantBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueReadPoolMaxTenantBytes must be >= 0 (got %d): %w",
			c.QueueReadPoolMaxTenantBytes, statestore.ErrInvalidArg)
	}
	if c.QueueReadPoolMaxTenantBytes > 0 && (c.QueueReadPoolMaxTenantBytes < coldlog.PageSize || c.QueueReadPoolMaxTenantBytes%coldlog.PageSize != 0) {
		return fmt.Errorf("cluster: NodeConfig.QueueReadPoolMaxTenantBytes (%d) must be 0 or a positive multiple of %d: %w",
			c.QueueReadPoolMaxTenantBytes, coldlog.PageSize, statestore.ErrInvalidArg)
	}
	effMaxNode := c.QueueReadPoolMaxBytes
	if effMaxNode == 0 {
		effMaxNode = DefaultQueueReadPoolMaxBytes
	}
	if c.QueueReadPoolMaxTenantBytes > effMaxNode {
		return fmt.Errorf("cluster: NodeConfig.QueueReadPoolMaxTenantBytes (%d) exceeds QueueReadPoolMaxBytes (%d): %w",
			c.QueueReadPoolMaxTenantBytes, effMaxNode, statestore.ErrInvalidArg)
	}
	if c.QueueColdLogMaxOpenFDs < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueColdLogMaxOpenFDs must be >= 0 (got %d): %w",
			c.QueueColdLogMaxOpenFDs, statestore.ErrInvalidArg)
	}
	if c.QueueSpillPoolNodeMaxBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueSpillPoolNodeMaxBytes must be >= 0 (got %d): %w",
			c.QueueSpillPoolNodeMaxBytes, statestore.ErrInvalidArg)
	}
	return nil
}

func (c NodeConfig) withQueueV2Defaults() NodeConfig {
	if c.QueuePebblePoolDBs == 0 {
		c.QueuePebblePoolDBs = pebblepool.DefaultQueueNumDBs
	}
	if c.QueueDirectColdLeadMS == 0 {
		c.QueueDirectColdLeadMS = DefaultQueueDirectColdLeadMS
	}
	if c.QueueMaxSegmentsPerSST == 0 {
		c.QueueMaxSegmentsPerSST = DefaultQueueMaxSegmentsPerSST
	}
	if c.QueueMaxSSTDueSpanMS == 0 {
		c.QueueMaxSSTDueSpanMS = DefaultQueueMaxSSTDueSpanMS
	}
	if c.QueueColdLogSegmentBytes == 0 {
		c.QueueColdLogSegmentBytes = DefaultQueueColdLogSegmentBytes
	}
	if c.QueueColdLogSealIdleAge == 0 {
		c.QueueColdLogSealIdleAge = DefaultQueueColdLogSealIdleAge
	}
	if c.QueueReadPoolMaxBytes == 0 {
		c.QueueReadPoolMaxBytes = DefaultQueueReadPoolMaxBytes
	}
	if c.QueueReadPoolMaxTenantBytes == 0 {
		c.QueueReadPoolMaxTenantBytes = min(DefaultQueueReadPoolMaxTenantBytes, c.QueueReadPoolMaxBytes)
	}
	if c.QueueColdLogMaxOpenFDs == 0 {
		c.QueueColdLogMaxOpenFDs = DefaultQueueColdLogMaxOpenFDs
	}
	return c
}

// QueueGroup returns the mounted *QueueGroup for a Queue v2 replication group
// (shardID), or nil if not hosted here or if QueueV2 is disabled.
func (n *Node) QueueGroup(shardID uint32) *QueueGroup {
	ms := n.mountedShardFast(shardID)
	if ms == nil {
		return nil
	}
	return ms.queueGroup
}

// QueueArenaBudget returns the node-wide Queue v2 ElasticArenaBudget, or nil
// if no QueueGroup has mounted on this node yet.
func (n *Node) QueueArenaBudget() *queuev2.ElasticArenaBudget {
	n.mu.RLock()
	b := n.queueArenaBudget
	n.mu.RUnlock()
	return b
}

// QueueReadBufferPool returns the node-wide Queue v2 coldlog.ReadBufferPool,
// or nil if no QueueGroup has mounted on this node yet.
func (n *Node) QueueReadBufferPool() *coldlog.ReadBufferPool {
	n.mu.RLock()
	rp := n.queueReadBufPool
	n.mu.RUnlock()
	return rp
}

// QueueColdIOPool returns the node-wide shared Queue v2 coldlog IOPool, or nil
// if no QueueGroup has mounted on this node yet.
func (n *Node) QueueColdIOPool() *sys.IOPool {
	n.mu.RLock()
	p := n.queueColdIOPool
	n.mu.RUnlock()
	return p
}

// QueueColdFDCache returns the node-wide bounded coldlog.SharedFDCache shared
// across all mounted Queue v2 partitions, or nil before the first QueueGroup mount.
func (n *Node) QueueColdFDCache() *coldlog.SharedFDCache {
	n.mu.RLock()
	fc := n.queueColdFDCache
	n.mu.RUnlock()
	return fc
}

// QueueSpillPoolBudget returns the shared node-wide coldstore spill-pool usage
// counter and byte cap, or (nil, 0) before the first QueueGroup mount.
func (n *Node) QueueSpillPoolBudget() (*atomic.Int64, int64) {
	n.mu.RLock()
	b, capBytes := n.queueSpillPoolBudget, n.queueSpillPoolMaxBytes
	n.mu.RUnlock()
	return b, capBytes
}

type queuePoolResources struct {
	pool          *pebblepool.Pool
	memPool       *pebblepool.MemPool
	arenaBudget   *queuev2.ElasticArenaBudget
	readPool      *coldlog.ReadBufferPool
	coldIOPool    *sys.IOPool
	coldFDCache   *coldlog.SharedFDCache
	spillBudget   *atomic.Int64
	spillMaxBytes int64
}

func (n *Node) getQueuePoolResources() queuePoolResources {
	n.mu.RLock()
	res := queuePoolResources{
		pool:          n.queuePool,
		memPool:       n.queueMemPool,
		arenaBudget:   n.queueArenaBudget,
		readPool:      n.queueReadBufPool,
		coldIOPool:    n.queueColdIOPool,
		coldFDCache:   n.queueColdFDCache,
		spillBudget:   n.queueSpillPoolBudget,
		spillMaxBytes: n.queueSpillPoolMaxBytes,
	}
	n.mu.RUnlock()
	return res
}

// effectiveQueuePoolDBCount returns the number of Queue Pebble DBs sharing the
// node's Pebble cache. In legacy mode (QueueV2 == false), each mounted Pebble
// QueueShard opens its own DB (1:1). In QueueV2 mode, once n.queuePool is open
// all NumDBs() DBs are live regardless of how many QueueGroups are mounted, and
// before ensureQueuePool() runs, mounting any QueueGroup opens the configured
// pool (QueuePebblePoolDBs, or pebblepool.DefaultQueueNumDBs when unset).
func (n *Node) effectiveQueuePoolDBCount(queueShardCount int) int {
	if !n.cfg.QueueV2 {
		return queueShardCount
	}
	n.mu.RLock()
	pool := n.queuePool
	n.mu.RUnlock()
	if pool != nil {
		return pool.NumDBs()
	}
	if queueShardCount <= 0 {
		return 0
	}
	poolDBs := n.cfg.QueuePebblePoolDBs
	if poolDBs <= 0 {
		poolDBs = pebblepool.DefaultQueueNumDBs
	}
	return poolDBs
}

func (n *Node) resolvedQueueV2ArenaBudgetBytes() int64 {
	if n.cfg.QueueArenaMaxBytes < 0 {
		return 0
	}
	if n.cfg.NodeQueueArenaBudgetBytes > 0 {
		return n.cfg.NodeQueueArenaBudgetBytes
	}
	if n.cfg.QueueArenaMaxBytes > 0 {
		return n.cfg.QueueArenaMaxBytes
	}
	if n.cfg.NodeMemoryTotalBytes > 0 {
		derived := percentOf(n.cfg.NodeMemoryTotalBytes, defaultNodeQueueArenaBudgetPercent)
		if derived >= MinPerShardQueueArenaBytes {
			return min(derived, DefaultPerShardMaxQueueArenaBytes)
		}
	}
	return DefaultQueueV2NodeArenaBudgetBytes
}

func (n *Node) resolvedQueueV2SpillPoolBudgetBytes() int64 {
	if n.cfg.QueueSpillPoolNodeMaxBytes > 0 {
		return n.cfg.QueueSpillPoolNodeMaxBytes
	}
	if n.cfg.NodeMemoryTotalBytes > 0 {
		derived := percentOf(n.cfg.NodeMemoryTotalBytes, 2)
		if derived < coldstore.DefaultSpillPoolMaxBytes {
			derived = coldstore.DefaultSpillPoolMaxBytes
		}
		return min(derived, maxAutoQueueSpillPoolNodeBytes)
	}
	return DefaultQueueSpillPoolNodeMaxBytes
}

// ensureQueuePool lazily opens the node-wide Queue v2 pebblepool (ClassQueue)
// or MemPool, ElasticArenaBudget, shared coldlog.ReadBufferPool, shared
// coldlog sys.IOPool, bounded coldlog.SharedFDCache, and node-wide coldstore
// spill-pool budget on the first QueueGroup mount. KV-only and Run-only nodes
// never call this and open zero Queue Pebble DBs.
func (n *Node) ensureQueuePool() error {
	n.queuePoolInitMu.Lock()
	defer n.queuePoolInitMu.Unlock()

	n.mu.RLock()
	closed := n.closed
	n.mu.RUnlock()
	if closed {
		return engine.ErrEngineClosed
	}

	res := n.getQueuePoolResources()
	pool, mp := res.pool, res.memPool
	ab, rp, iop, fc := res.arenaBudget, res.readPool, res.coldIOPool, res.coldFDCache
	spillBudget, spillMax := res.spillBudget, res.spillMaxBytes

	var (
		createdBudget      *queuev2.ElasticArenaBudget
		createdReadPool    *coldlog.ReadBufferPool
		createdIOPool      *sys.IOPool
		createdFDCache     *coldlog.SharedFDCache
		createdSpillBudget *atomic.Int64
	)
	cleanupCreated := func() {
		if createdBudget != nil {
			createdBudget.Close()
		}
		if createdReadPool != nil {
			createdReadPool.Close()
		}
		if createdIOPool != nil {
			createdIOPool.Close()
		}
		if createdFDCache != nil {
			createdFDCache.Close()
		}
	}

	if ab == nil {
		createdBudget = queuev2.NewElasticArenaBudget(queuev2.ArenaBudgetConfig{
			TotalBytes: n.resolvedQueueV2ArenaBudgetBytes(),
		})
		ab = createdBudget
	}
	if rp == nil {
		maxNode := n.cfg.QueueReadPoolMaxBytes
		if maxNode <= 0 {
			maxNode = DefaultQueueReadPoolMaxBytes
		}
		maxTenant := n.cfg.QueueReadPoolMaxTenantBytes
		if maxTenant <= 0 {
			maxTenant = min(DefaultQueueReadPoolMaxTenantBytes, maxNode)
		}
		var err error
		createdReadPool, err = coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
			MaxNodeBytes:   maxNode,
			MaxTenantBytes: maxTenant,
		})
		if err != nil {
			cleanupCreated()
			return fmt.Errorf("cluster: create queue read buffer pool: %w", err)
		}
		rp = createdReadPool
	}
	if iop == nil {
		workers := max(2, min(16, runtime.GOMAXPROCS(0)))
		createdIOPool = sys.NewIOPool(workers, n.cfg.QueueUseMemCold)
		iop = createdIOPool
	}
	if fc == nil {
		maxFDs := n.cfg.QueueColdLogMaxOpenFDs
		if maxFDs <= 0 {
			maxFDs = DefaultQueueColdLogMaxOpenFDs
		}
		createdFDCache = coldlog.NewSharedFDCache(maxFDs)
		fc = createdFDCache
	}
	if spillBudget == nil {
		createdSpillBudget = new(atomic.Int64)
		spillBudget = createdSpillBudget
		spillMax = n.resolvedQueueV2SpillPoolBudgetBytes()
	}

	installSharedLocked := func() {
		if n.queueArenaBudget == nil {
			n.queueArenaBudget = ab
		}
		if n.queueReadBufPool == nil {
			n.queueReadBufPool = rp
		}
		if n.queueColdIOPool == nil {
			n.queueColdIOPool = iop
		}
		if n.queueColdFDCache == nil {
			n.queueColdFDCache = fc
		}
		if n.queueSpillPoolBudget == nil {
			n.queueSpillPoolBudget = spillBudget
			n.queueSpillPoolMaxBytes = spillMax
		}
	}
	anySharedCreated := createdBudget != nil || createdReadPool != nil || createdIOPool != nil ||
		createdFDCache != nil || createdSpillBudget != nil

	if n.usesPebbleQueue() {
		if pool != nil {
			if anySharedCreated {
				n.mu.Lock()
				if n.closed {
					n.mu.Unlock()
					cleanupCreated()
					return engine.ErrEngineClosed
				}
				installSharedLocked()
				n.mu.Unlock()
			}
			return nil
		}
		pfs := n.cfg.QueuePebbleFS
		if pfs == nil {
			pfs = vfs.Default
		}
		poolDir := "queuepool"
		if n.cfg.DataDir != "" {
			poolDir = filepath.Join(n.cfg.DataDir, "queuepool")
		}
		numDBs := n.cfg.QueuePebblePoolDBs
		if numDBs <= 0 {
			numDBs = pebblepool.DefaultQueueNumDBs
		}
		sharedCache := n.getOrCreateKVCache()
		openedPool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           poolDir,
			FS:            pfs,
			Class:         pebblepool.ClassQueue,
			NumDBs:        numDBs,
			Cache:         sharedCache,
			Compactions:   n.pebbleCompactions,
			MemTableBytes: uint64(n.cfg.QueueColdIndexMemTableBytes),
			Logger:        n.logger,
			Clock:         n.clock,
		})
		if err != nil {
			cleanupCreated()
			return fmt.Errorf("cluster: open node queue pebblepool: %w", err)
		}
		n.mu.Lock()
		if n.closed {
			n.mu.Unlock()
			_ = openedPool.Close()
			cleanupCreated()
			return engine.ErrEngineClosed
		}
		n.queuePool = openedPool
		installSharedLocked()
		n.mu.Unlock()
		return nil
	}

	if mp != nil {
		if anySharedCreated {
			n.mu.Lock()
			if n.closed {
				n.mu.Unlock()
				cleanupCreated()
				return engine.ErrEngineClosed
			}
			installSharedLocked()
			n.mu.Unlock()
		}
		return nil
	}
	openedMP, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, n.clock)
	if err != nil {
		cleanupCreated()
		return fmt.Errorf("cluster: open node queue mempool: %w", err)
	}
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		_ = openedMP.Close()
		cleanupCreated()
		return engine.ErrEngineClosed
	}
	n.queueMemPool = openedMP
	installSharedLocked()
	n.mu.Unlock()
	return nil
}

func (n *Node) closeQueuePool() error {
	n.queuePoolInitMu.Lock()
	defer n.queuePoolInitMu.Unlock()

	n.mu.Lock()
	pool := n.queuePool
	n.queuePool = nil
	mp := n.queueMemPool
	n.queueMemPool = nil
	ab := n.queueArenaBudget
	n.queueArenaBudget = nil
	rp := n.queueReadBufPool
	n.queueReadBufPool = nil
	iop := n.queueColdIOPool
	n.queueColdIOPool = nil
	fc := n.queueColdFDCache
	n.queueColdFDCache = nil
	n.queueSpillPoolBudget = nil
	n.queueSpillPoolMaxBytes = 0
	n.mu.Unlock()

	if ab != nil {
		ab.Close()
	}
	if rp != nil {
		rp.Close()
	}
	if iop != nil {
		iop.Close()
	}
	if fc != nil {
		fc.Close()
	}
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
	return firstErr
}

func newSimColdLogFSFactory(seed uint64) (func(partition.PartitionID) (sys.FileStore, error), func(partition.PartitionID) error) {
	var (
		mu   sync.Mutex
		byID = make(map[partition.PartitionID]*sim.SimFS)
	)
	openFn := func(partID partition.PartitionID) (sys.FileStore, error) {
		mu.Lock()
		defer mu.Unlock()
		if fs, ok := byID[partID]; ok {
			return fs, nil
		}
		fs := sim.NewSimFS(sim.NewRand(seed + uint64(partID)*17 + 1))
		byID[partID] = fs
		return fs, nil
	}
	removeFn := func(partID partition.PartitionID) error {
		mu.Lock()
		delete(byID, partID)
		mu.Unlock()
		return nil
	}
	return openFn, removeFn
}

func (n *Node) mountQueueGroup(sr ShardRow, coldFS sys.FileStore, ms *mountedShard, repCfg *ReplicaConfig, skipBudgetCheck bool) error {
	var (
		pebbleDB *pebblepool.DB
		memDB    *pebblepool.MemDB
		pfs      vfs.FS
		snapDir  string
		isPebble bool
	)
	if n.usesPebbleQueue() {
		if !skipBudgetCheck {
			kvCount, queueCount := n.mountedPebbleCounts()
			if err := n.validatePebbleQueueShardMount(sr, kvCount, queueCount+1); err != nil {
				return err
			}
		}
	}
	if err := n.ensureQueuePool(); err != nil {
		return err
	}
	qres := n.getQueuePoolResources()
	pool, mp := qres.pool, qres.memPool
	arenaBudget, readPool, coldIOPool := qres.arenaBudget, qres.readPool, qres.coldIOPool
	coldFDCache, spillBudget, spillMaxBytes := qres.coldFDCache, qres.spillBudget, qres.spillMaxBytes
	if n.usesPebbleQueue() {
		if pool == nil {
			return engine.ErrEngineClosed
		}
		pfs = n.cfg.QueuePebbleFS
		if pfs == nil {
			pfs = vfs.Default
		}
		if n.cfg.DataDir != "" {
			snapDir = filepath.Join(n.cfg.DataDir, fmt.Sprintf("queue_group_%d", sr.ShardID), "snap")
		} else {
			snapDir = fmt.Sprintf("queue_group_%d/snap", sr.ShardID)
		}
		parentDir := pfs.PathDir(snapDir)
		if err := pfs.MkdirAll(parentDir, 0o755); err != nil {
			return fmt.Errorf("cluster: mkdir queue group parent dir for shard %d: %w", sr.ShardID, err)
		}
		if err := pebblesnap.SyncDir(pfs, parentDir); err != nil {
			return fmt.Errorf("cluster: sync queue group parent dir for shard %d: %w", sr.ShardID, err)
		}
		grandparentDir := pfs.PathDir(parentDir)
		if grandparentDir != "" && grandparentDir != parentDir {
			if err := pebblesnap.SyncParentDir(pfs, grandparentDir); err != nil {
				return fmt.Errorf("cluster: sync queue group grandparent dir for shard %d: %w", sr.ShardID, err)
			}
		}
		pebbleDB = pool.DBForGroup(sr.ShardID)
		isPebble = true
	} else {
		if mp == nil {
			return engine.ErrEngineClosed
		}
		memDB = mp.DBForGroup(sr.ShardID)
	}

	var (
		coldLogDir       string
		coldLogFSFactory func(partition.PartitionID) (sys.FileStore, error)
		coldLogRemoveFS  func(partition.PartitionID) error
	)
	if n.cfg.queueColdLogFS != nil {
		coldLogFSFactory, coldLogRemoveFS = n.cfg.queueColdLogFS(sr.ShardID)
	} else if !n.cfg.QueueUseMemCold && n.cfg.DataDir != "" {
		coldLogDir = filepath.Join(n.cfg.DataDir, fmt.Sprintf("queue_group_%d", sr.ShardID), "coldlog")
		if err := os.MkdirAll(coldLogDir, 0o755); err != nil {
			return fmt.Errorf("cluster: mkdir queue group coldlog dir for shard %d: %w", sr.ShardID, err)
		}
	} else {
		coldLogFSFactory, coldLogRemoveFS = newSimColdLogFSFactory(uint64(sr.ShardID)*1000 + uint64(len(n.cfg.NodeID))*31 + 7)
	}

	sid := sr.ShardID
	readyOpts := &queueengine.ReadyHubOptions{
		Clock:                    n.clock,
		MaxEntries:               n.cfg.QueueReadyHubMaxEntries,
		MaxEntriesPerScope:       n.cfg.QueueReadyHubMaxEntriesPerScope,
		MaxEntriesPerL1:          n.cfg.QueueReadyHubMaxEntriesPerL1,
		OverflowProbeInterval:    n.cfg.QueueReadyHubOverflowProbeInterval,
		RotationDispatchInterval: n.cfg.QueueReadyHubRotationDispatchInterval,
		Budget:                   n.readyHubBudget,
	}

	qgCfg := QueueGroupConfig{
		GroupID:                        sr.ShardID,
		NodeID:                         n.cfg.NodeID,
		Clock:                          n.clock,
		WALCoord:                       n.WALCoordinatorForShard(sr.ShardID),
		WAL:                            n.shardWAL(sr.ShardID),
		DirtySet:                       &n.runtimeDirty,
		PebbleDB:                       pebbleDB,
		MemDB:                          memDB,
		PebbleFS:                       pfs,
		SnapshotDir:                    snapDir,
		MetaFS:                         coldFS,
		Logger:                         n.logger,
		StartFenced:                    true,
		InitialRole:                    queuev2.RoleFollower,
		CommitTracking:                 true,
		DeferEngineApply:               true,
		ColdLogDir:                     coldLogDir,
		ColdLogFSFactory:               coldLogFSFactory,
		ColdLogRemoveFS:                coldLogRemoveFS,
		ArenaBudget:                    arenaBudget,
		ReadBufferPool:                 readPool,
		ColdLogIOPool:                  coldIOPool,
		ColdLogSharedFDCache:           coldFDCache,
		ColdLogSegmentSize:             uint64(n.cfg.QueueColdLogSegmentBytes),
		ColdStoreSpillPoolBudget:       spillBudget,
		ColdStoreSpillPoolNodeMaxBytes: spillMaxBytes,
		ColdStoreDirectColdLeadMS:      n.cfg.QueueDirectColdLeadMS,
		ColdStoreMaxSegmentsPerSST:     n.cfg.QueueMaxSegmentsPerSST,
		ColdStoreMaxSSTDueSpanMS:       n.cfg.QueueMaxSSTDueSpanMS,
		DirectColdLeadMS:               n.cfg.QueueDirectColdLeadMS,
		ReadyHubOpts:                   readyOpts,
		OverlayBytes:                   n.cfg.QueueOverlayBytes,
		OverlayPressureBytes:           n.cfg.QueueOverlayPressureBytes,
		OnOverlayPressure:              n.signalCommitPersist,
		OnLifecycleChange: func() {
			if n.queueWakeHub != nil {
				n.queueWakeHub.NotifyTopologyChange(sid)
			}
		},
	}

	qg, err := OpenQueueGroup(qgCfg)
	if err != nil {
		return fmt.Errorf("cluster: open queue group %d: %w", sr.ShardID, err)
	}

	if curTbl := n.currentTable(); curTbl != nil {
		if err := qg.SyncPartitionsFromTable(curTbl); err != nil {
			_ = qg.Close()
			return fmt.Errorf("cluster: sync queue group %d partitions: %w", sr.ShardID, err)
		}
	} else if !qg.NeedsCatchup() {
		defaultID := defaultQueuePartitionIDForGroup(sr.ShardID)
		initEpoch := partition.OwnershipEpoch(1)
		if qg.reclaimedBelowFor(defaultID) <= initEpoch {
			qg.recordCPKnownEpoch(defaultID, initEpoch)
			qg.recordCPActivatedEpoch(defaultID, initEpoch)
			if _, err := qg.ensurePartition(context.Background(), defaultID, initEpoch, true, initEpoch); err != nil && !errors.Is(err, ErrPartReclaimed) {
				_ = qg.Close()
				return fmt.Errorf("cluster: ensure default queue partition %d: %w", defaultID, err)
			}
		}
	}

	ms.queueGroup = qg
	ms.queuePebble = isPebble
	ms.store = qg
	ms.snap = qg
	repCfg.Store = qg

	if hub := qg.ReadyHub(); hub != nil && n.queueWakeHub != nil {
		hub.SetWakeSink(func(wake int) {
			n.queueWakeHub.SignalShard(sid, wake)
		})
		hub.SetExternalWaiterCheck(n.queueWakeHub.HasWaiters)
	}
	qg.SetRotateProbeTrigger(n.triggerRotateProbeFn(sid))
	repCfg.OnPrimaryOpen = func() {
		n.queueLeaderDirty.MarkDirty(sid)
		n.queueMaintDirty.MarkDirty(sid)
		n.reclaimDirty.MarkDirty(sid)
		n.commitDirty.MarkDirty(sid)
		if n.queueWakeHub != nil {
			n.queueWakeHub.NotifyTopologyChange(sid)
		}
	}
	return nil
}

// --- Queue v2 Leader & Maintenance Ticks ---

func (n *Node) runQueueGroupLeaderTick(ctx context.Context, ms *mountedShard) {
	qg := ms.queueGroup
	if qg == nil || qg.UnhealthyError() != nil {
		return
	}
	if ms.replica == nil || ms.replica.Mode() != ModePrimary || !ms.replica.IsOpen() || qg.IsFenced() || ms.replica.CheckPrimaryWrite() != nil {
		if ms.replica != nil && ms.replica.Mode() == ModePrimary && (qg.HasLeaderWork() || qg.HasPendingReplicaDigest()) {
			n.queueLeaderDirty.MarkDirty(ms.shardID)
		}
		return
	}
	n.queueLeaderVisitedShards.Add(1)
	shardCtx, cancel := context.WithTimeout(ctx, queueLeaderShardTimeout)
	defer cancel()

	if qg.Role() != queuev2.RolePrimary {
		qg.OnBecamePrimary()
	}

	nowMS := n.clock.NowMS()
	hadErr := false
	hasPendingDigest := false
	for _, p := range qg.sortedPartitionsSnapshot() {
		if shardCtx.Err() != nil || qg.IsFenced() {
			break
		}
		ep, active := p.activePrimaryEpoch()
		if !active {
			continue
		}
		if _, err := qg.Scavenge(shardCtx, p.partID, ep, stqueue.ScavengeReq{}); err != nil {
			if errors.Is(err, shard.ErrNeedsCatchup) {
				n.wakeReport()
			}
			if !isIgnorableQueueLoopErr(err) && !isPartitionUnavailableErr(err) {
				hadErr = true
				n.log().Warn("cluster: queue v2 Scavenge failed",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"partition_id", p.partID,
					"err", err,
				)
			}
		}
		if shardCtx.Err() == nil && !qg.IsFenced() && p.qv2 != nil {
			appliedSeq := p.qv2.AppliedSeq()
			digestSeq := p.qv2.DigestSeq()
			baselineSeq := max(partition.PartitionSeq(p.lastEmittedDigestAppliedSeq.Load()), partition.PartitionSeq(digestSeq))
			// Skip idle partitions once a baseline digest is established and all
			// non-digest mutations have been verified so idle ticks emit 0 WAL ops.
			needDigest := appliedSeq > 0 && (digestSeq == 0 || appliedSeq > baselineSeq || p.qv2.HasUnverifiedDigestWork())
			if needDigest {
				lastEmitMS := p.lastDigestEmitMS.Load()
				if lastEmitMS == 0 || nowMS-lastEmitMS >= queueV2ReplicaDigestIntervalMS {
					if err := qg.EmitReplicaDigest(shardCtx, p.partID, ep); err != nil {
						if !isIgnorableQueueLoopErr(err) && !isPartitionUnavailableErr(err) {
							hadErr = true
							n.log().Warn("cluster: queue v2 EmitReplicaDigest failed",
								"node_id", n.cfg.NodeID,
								"shard_id", ms.shardID,
								"partition_id", p.partID,
								"err", err,
							)
						}
					} else {
						p.lastDigestEmitMS.Store(nowMS)
						p.lastEmittedDigestAppliedSeq.Store(uint64(max(p.qv2.AppliedSeq(), p.qv2.StagedSeq())))
						if p.qv2.HasUnverifiedDigestWork() {
							hasPendingDigest = true
						}
					}
				} else {
					hasPendingDigest = true
				}
			}
		}
	}
	if shardCtx.Err() == nil && !qg.IsFenced() {
		if _, err := qg.PromoteDueColdPointers(shardCtx, nowMS); err != nil && !isIgnorableQueueLoopErr(err) {
			hadErr = true
			n.log().Warn("cluster: queue v2 PromoteDueColdPointers failed",
				"node_id", n.cfg.NodeID,
				"shard_id", ms.shardID,
				"err", err,
			)
		}
	}
	if hub := qg.ReadyHub(); hub != nil {
		hub.ReleaseExpiredDeferralsContext(shardCtx, nowMS)
	}
	qg.PruneClaimReplays(nowMS)
	if qg.UnhealthyError() == nil && (hadErr || shardCtx.Err() != nil || qg.HasLeaderWork() || hasPendingDigest) {
		n.queueLeaderDirty.MarkDirty(ms.shardID)
	}
}

// isRecoverableSpacePressureErr is false for a halted coldlog, also when a full
// disk caused the halt.  a halted coldlog rejects writes and GC until the process
// opens it again.
func isRecoverableSpacePressureErr(err error) bool {
	if errors.Is(err, coldlog.ErrColdHalted) {
		return false
	}
	return errors.Is(err, coldlog.ErrNoSpace) || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

func (n *Node) runQueueGroupMaintTick(ctx context.Context, ms *mountedShard) {
	qg := ms.queueGroup
	if qg == nil || qg.NeedsCatchup() {
		return
	}
	if uerr := qg.UnhealthyError(); uerr != nil && !isRecoverableSpacePressureErr(uerr) {
		return
	}
	n.queueMaintVisitedShards.Add(1)
	shardCtx, cancel := context.WithTimeout(ctx, queueMaintShardTimeout)
	defer cancel()

	hadErr := false
	qg.EvictExpiredMigrationSessions()

	flushedSST, err := qg.FlushColdPendingSSTIfNeeded(shardCtx)
	if err != nil && !isIgnorableQueueLoopErr(err) {
		hadErr = true
		n.log().Warn("cluster: queue v2 FlushColdPendingSSTIfNeeded failed",
			"node_id", n.cfg.NodeID,
			"shard_id", ms.shardID,
			"err", err,
		)
	}
	gcSt, err := qg.RunColdGC(shardCtx, n.cfg.QueueColdLogSealIdleAge)
	if err != nil && !isIgnorableQueueLoopErr(err) {
		hadErr = true
		n.log().Warn("cluster: queue v2 RunColdGC failed",
			"node_id", n.cfg.NodeID,
			"shard_id", ms.shardID,
			"err", err,
		)
	}
	if shardCtx.Err() == nil {
		if _, serr := qg.MaybeScrubColdSegments(shardCtx); serr != nil && !isIgnorableQueueLoopErr(serr) {
			hadErr = true
			n.log().Warn("cluster: queue v2 MaybeScrubColdSegments failed",
				"node_id", n.cfg.NodeID,
				"shard_id", ms.shardID,
				"err", serr,
			)
		}
	}
	gcProgress := gcSt.SealedByAge > 0 || gcSt.RecycledSegments > 0 || gcSt.RelocatedSegments > 0 || gcSt.DeferredRelocations > 0 || gcSt.SweptWindowedBulkRows > 0 || gcSt.PendingWindowedBulkSweep
	uerr := qg.UnhealthyError()
	spacePressure := isRecoverableSpacePressureErr(uerr)
	if (uerr == nil && (hadErr || flushedSST || gcProgress || qg.HasMaintenanceWork())) || spacePressure {
		n.queueMaintDirty.MarkDirty(ms.shardID)
	}
}

// --- Wire LeaseToken Conversion Helpers ---

// wireLeaseTokenFromQueueV2 converts a v2 partition-local token (tag 0x1
// replicated or tag 0x2 volatile) into the shard-prefixed uint64 wire format
// expected by legacy Client.Queue* lease routing.
//
// Preconditions enforced by Table.Apply(CmdInit/CmdAddShards) and queuev2:
//   - shardID <= stqueue.MaxLegacyLeaseShardID (top 20 bits carry shardID).
//   - Replicated PartitionSeq <= stqueue.LeaseTokenReplicatedSeqMask (43 bits);
//     bit 43 is reserved for the volatile flag, so an out-of-range seq passes
//     through unmasked rather than silently aliasing a lower sequence.
//   - Volatile sequence <= stqueue.LeaseTokenVolatileSeqMask (35 bits).
func wireLeaseTokenFromQueueV2(shardID uint32, v2Tok uint64) uint64 {
	if v2Tok == 0 {
		return 0
	}
	if uint64(shardID) > stqueue.MaxLegacyLeaseShardID {
		return v2Tok
	}
	prefix := stqueue.LeaseTokenPrefixForShard(shardID)
	if seq, ok := stqueue.ParseLocalReplicatedToken(v2Tok); ok {
		if uint64(seq) > stqueue.LeaseTokenReplicatedSeqMask {
			return v2Tok
		}
		return prefix | uint64(seq)
	}
	if termTag, seq, ok := stqueue.ParseLocalVolatileToken(v2Tok); ok {
		return stqueue.FormatVolatileLeaseToken(prefix, termTag, seq)
	}
	return v2Tok
}

// queueV2TokenFromWire decodes a shard-prefixed uint64 wire lease token back
// into a versioned v2 local lease token. Already-versioned v2 tokens pass
// through unchanged.
func queueV2TokenFromWire(wireTok uint64) uint64 {
	if wireTok == 0 {
		return 0
	}
	if stqueue.IsValidLocalToken(wireTok) {
		return wireTok
	}
	if stqueue.IsVolatileLeaseToken(wireTok) {
		termTag := stqueue.TermTagFromVolatileLeaseToken(wireTok)
		seq := wireTok & stqueue.LeaseTokenVolatileSeqMask
		if tok, err := stqueue.FormatLocalVolatileToken(termTag, seq); err == nil {
			return tok
		}
		return wireTok
	}
	seq := wireTok & stqueue.LeaseTokenReplicatedSeqMask
	if seq == 0 {
		return wireTok
	}
	if tok, err := stqueue.FormatLocalReplicatedToken(partition.PartitionSeq(seq)); err == nil {
		return tok
	}
	return wireTok
}

// batchFailureIndex returns the index of the error that represents a batch in
// which every partition failed.  an unknown outcome has priority.  a retryable
// error in its place makes the client send the batch again, and the items that
// were committed the first time then fail as invalid leases.
func batchFailureIndex(errs []error) int {
	for i, err := range errs {
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) || errors.Is(err, stqueue.ErrMutationOutcomeUnknown) {
			return i
		}
	}
	return 0
}

func encodeClaimedItemsWireTokens(shardID uint32, items []stqueue.ClaimedItem) {
	for i := range items {
		items[i].LeaseToken = wireLeaseTokenFromQueueV2(shardID, items[i].LeaseToken)
	}
}

// releaseUnsentClaim returns the items of a claim response that is not sent.
// without it the items stay leased until the TTL ends, and no worker has them.
// call it before the nonce is released.  a retry must not read the cached
// response after its leases are gone.
func (n *Node) releaseUnsentClaim(ctx context.Context, ms *mountedShard, nonce queueengine.ClaimWorkNonceKey, ptr stqueue.PointerKey, items []stqueue.ClaimedItem) {
	if ms == nil || ms.queueGroup == nil || len(items) == 0 {
		return
	}
	g := ms.queueGroup
	tok := items[0].LogicalToken
	if part := g.partition(tok.PartitionID); part != nil {
		part.ensureClaimReplay().Delete(nonce)
	}
	if items[0].Provisional {
		// the engine compares local tokens, not tokens in wire format.
		for i := range items {
			items[i].LeaseToken = items[i].LogicalToken.Token
		}
		g.ReleaseVolatileTokens(tok.PartitionID, items)
		return
	}
	req := stqueue.UnclaimAndParkReq{
		Pointer: ptr,
		Items:   make([]stqueue.AckLeaseReq, len(items)),
	}
	for i := range items {
		req.Items[i] = stqueue.AckLeaseReq{
			ItemIDHash:   items[i].ItemIDHash,
			LeaseToken:   items[i].LogicalToken.Token,
			LogicalToken: items[i].LogicalToken,
			ClientID:     items[i].ClientID,
		}
	}
	if err := g.UnclaimAndPark(ctx, tok.PartitionID, tok.OwnershipEpoch, req); err != nil {
		n.log().Warn("cluster: unsent claim stays leased until its TTL ends",
			"node_id", n.cfg.NodeID,
			"shard_id", ms.shardID,
			"partition_id", tok.PartitionID,
			"items", len(items),
			"err", err,
		)
	}
}

// --- QueueGroup Validation, Partition Resolution & ClaimWorkNode Adapter ---

// validateQueueV2LocalPartition checks authoritative local QueueGroup state
// for partID before trusting cached node table ownership, so a stale node table
// never mis-rejects a locally owned partition or hides a local freeze/reclaim.
// Returns (handled=true, ms, tbl, termBefore, err) when local state decides the
// outcome, or handled=false to fall back to table routing.
func (n *Node) validateQueueV2LocalPartition(
	hdr ClientHeader,
	partID partition.PartitionID,
	tbl *Table,
	isWrite bool,
) (handled bool, ms *mountedShard, outTbl *Table, termBefore uint64, err error) {
	if !partID.Valid() {
		return false, nil, tbl, 0, nil
	}
	mounted := n.mountedShardFast(hdr.ShardID)
	if mounted == nil || mounted.queueGroup == nil {
		return false, nil, tbl, 0, nil
	}
	info := mounted.queueGroup.localPartitionInfo(partID)
	var (
		tblRow    PartitionRow
		hasTblRow bool
	)
	if tbl != nil {
		tblRow, hasTblRow = tbl.Partition(partID)
	}
	// If the cached table already recorded a strictly newer OwnershipEpoch than
	// local state, the table has progressed past this group's local view.
	if hasTblRow && info.localEpoch.Valid() && tblRow.OwnershipEpoch > info.localEpoch {
		if tblRow.OwnerGroupID != hdr.ShardID || (hdr.OwnershipEpoch != 0 && hdr.OwnershipEpoch < tblRow.OwnershipEpoch) {
			return true, nil, tbl, 0, &PartitionMovedError{
				PartitionID:    tblRow.PartitionID,
				OwnerGroupID:   tblRow.OwnerGroupID,
				OwnershipEpoch: tblRow.OwnershipEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, tblRow.OwnerGroupID),
			}
		}
	}
	switch info.state {
	case queueLocalPartActive:
		if hdr.OwnershipEpoch != 0 && hdr.OwnershipEpoch < info.localEpoch {
			return true, nil, tbl, 0, &PartitionMovedError{
				PartitionID:    partID,
				OwnerGroupID:   hdr.ShardID,
				OwnershipEpoch: info.localEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, hdr.ShardID),
			}
		}
		ms, outTbl, termBefore, err = n.validateQueueShardDirect(hdr, isWrite)
		return true, ms, outTbl, termBefore, err
	case queueLocalPartFrozen:
		ms, outTbl, termBefore, err = n.validateQueueShardDirect(hdr, isWrite)
		if err != nil {
			return true, ms, outTbl, termBefore, err
		}
		return true, ms, outTbl, termBefore, ErrPartFrozen
	case queueLocalPartReclaimed:
		if hasTblRow &&
			(!info.reclaimedBelow.Valid() || tblRow.OwnershipEpoch >= info.reclaimedBelow) &&
			(hdr.OwnershipEpoch == 0 || tblRow.OwnershipEpoch >= hdr.OwnershipEpoch) &&
			(tblRow.OwnerGroupID != hdr.ShardID || (hdr.OwnershipEpoch != 0 && tblRow.OwnershipEpoch > hdr.OwnershipEpoch)) {
			return true, nil, tbl, 0, &PartitionMovedError{
				PartitionID:    tblRow.PartitionID,
				OwnerGroupID:   tblRow.OwnerGroupID,
				OwnershipEpoch: tblRow.OwnershipEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, tblRow.OwnerGroupID),
			}
		}
		ms, outTbl, termBefore, err = n.validateQueueShardDirect(hdr, isWrite)
		if err != nil {
			return true, ms, outTbl, termBefore, err
		}
		return true, ms, outTbl, termBefore, ErrPartReclaimed
	case queueLocalPartInactive:
		if hasTblRow && tblRow.OwnerGroupID != hdr.ShardID && (!info.localEpoch.Valid() || tblRow.OwnershipEpoch > info.localEpoch) {
			return true, nil, tbl, 0, &PartitionMovedError{
				PartitionID:    tblRow.PartitionID,
				OwnerGroupID:   tblRow.OwnerGroupID,
				OwnershipEpoch: tblRow.OwnershipEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, tblRow.OwnerGroupID),
			}
		}
		if (hasTblRow && tblRow.OwnerGroupID == hdr.ShardID) ||
			(info.localEpoch.Valid() && (!hasTblRow || tblRow.OwnershipEpoch < info.localEpoch)) {
			ms, outTbl, termBefore, err = n.validateQueueShardDirect(hdr, isWrite)
			return true, ms, outTbl, termBefore, err
		}
	}
	return false, nil, tbl, 0, nil
}

// validateQueueV2ShardByGroup checks authoritative local QueueGroup partition
// state before falling back to cached table routing so a stale node table never
// mis-rejects requests for locally owned or moved partitions.
func (n *Node) validateQueueV2ShardByGroup(
	hdr ClientHeader,
	groupScope [16]byte,
	isWrite bool,
) (*mountedShard, *Table, uint64, error) {
	tbl := n.currentTable()
	partID := hdr.PartitionID
	if tbl != nil {
		if pidRaw, ok := tbl.QueueSlotPartitions.Route(QueueSlot(groupScope)); ok {
			slotPartID := partition.PartitionID(pidRaw)
			if partID != 0 && partID != slotPartID {
				expectedShard := uint32(0)
				if row, rok := tbl.Partition(slotPartID); rok {
					expectedShard = row.OwnerGroupID
				}
				return nil, tbl, 0, &WrongShardError{
					ShardID:         hdr.ShardID,
					ExpectedShardID: expectedShard,
					TableVersion:    tbl.Version,
					Reason:          "queue scope routes to a different partition",
				}
			}
			partID = slotPartID
		}
	}
	if handled, ms, outTbl, termBefore, err := n.validateQueueV2LocalPartition(hdr, partID, tbl, isWrite); handled {
		return ms, outTbl, termBefore, err
	}
	if tbl != nil {
		if row, sr, ok := tbl.RouteQueueGroupPartition(groupScope); ok {
			if sr.ShardID != hdr.ShardID {
				if hdr.PartitionID == 0 || hdr.PartitionID == row.PartitionID {
					return nil, tbl, 0, &PartitionMovedError{
						PartitionID:    row.PartitionID,
						OwnerGroupID:   row.OwnerGroupID,
						OwnershipEpoch: row.OwnershipEpoch,
						PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
					}
				}
				return nil, tbl, 0, &WrongShardError{
					ShardID:         hdr.ShardID,
					ExpectedShardID: sr.ShardID,
					TableVersion:    tbl.Version,
					Reason:          "queue scope routes to a different shard",
				}
			}
			if hdr.OwnershipEpoch != 0 && hdr.OwnershipEpoch < row.OwnershipEpoch {
				return nil, tbl, 0, &PartitionMovedError{
					PartitionID:    row.PartitionID,
					OwnerGroupID:   row.OwnerGroupID,
					OwnershipEpoch: row.OwnershipEpoch,
					PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
				}
			}
		} else if hdr.PartitionID != 0 {
			if row, ok := tbl.Partition(hdr.PartitionID); ok {
				if row.OwnerGroupID != hdr.ShardID || (hdr.OwnershipEpoch != 0 && hdr.OwnershipEpoch < row.OwnershipEpoch) {
					return nil, tbl, 0, &PartitionMovedError{
						PartitionID:    row.PartitionID,
						OwnerGroupID:   row.OwnerGroupID,
						OwnershipEpoch: row.OwnershipEpoch,
						PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
					}
				}
			}
		}
	}
	return n.validateQueueShardByGroup(hdr, groupScope, isWrite)
}

// validateQueueV2ShardDirect checks authoritative local QueueGroup partition
// state for hdr.PartitionID before falling back to the cached Table.
func (n *Node) validateQueueV2ShardDirect(
	hdr ClientHeader,
	isWrite bool,
) (*mountedShard, *Table, uint64, error) {
	if hdr.PartitionID != 0 {
		tbl := n.currentTable()
		if handled, ms, outTbl, termBefore, err := n.validateQueueV2LocalPartition(hdr, hdr.PartitionID, tbl, isWrite); handled {
			return ms, outTbl, termBefore, err
		}
		if tbl != nil {
			if row, ok := tbl.Partition(hdr.PartitionID); ok {
				if row.OwnerGroupID != hdr.ShardID || (hdr.OwnershipEpoch != 0 && hdr.OwnershipEpoch < row.OwnershipEpoch) {
					return nil, tbl, 0, &PartitionMovedError{
						PartitionID:    row.PartitionID,
						OwnerGroupID:   row.OwnerGroupID,
						OwnershipEpoch: row.OwnershipEpoch,
						PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
					}
				}
			}
		}
	}
	return n.validateQueueShardDirect(hdr, isWrite)
}

// validateQueueV2ShardByLease validates a lease RPC using LogicalLeaseToken
// when present (never rejecting moved partitions via ShardIDFromLeaseToken),
// falling back to legacy shard-prefixed lease validation when LogicalToken is zero.
func (n *Node) validateQueueV2ShardByLease(
	hdr ClientHeader,
	leaseToken uint64,
	logicalToken stqueue.LogicalLeaseToken,
	isWrite bool,
) (*mountedShard, *Table, uint64, error) {
	if hasLogicalLeaseToken(logicalToken) {
		if !logicalToken.IsValid() {
			return nil, n.currentTable(), 0, stqueue.ErrInvalidLeaseToken
		}
		if hdr.PartitionID != 0 && hdr.PartitionID != logicalToken.PartitionID {
			return nil, n.currentTable(), 0, stqueue.ErrInvalidLease
		}
		effHdr := hdr
		if effHdr.PartitionID == 0 {
			effHdr.PartitionID = logicalToken.PartitionID
		}
		return n.validateQueueV2ShardDirect(effHdr, isWrite)
	}
	return n.validateQueueShardByLease(hdr, leaseToken, isWrite)
}

func (n *Node) resolveQueueGroupPartition(hdr ClientHeader, qg *QueueGroup) (partition.PartitionID, partition.OwnershipEpoch, error) {
	if qg == nil {
		return 0, 0, ErrNotPrimary
	}
	partID := hdr.PartitionID
	reqEpoch := hdr.OwnershipEpoch
	if partID == 0 {
		var ok bool
		partID, reqEpoch, ok = qg.PrimaryPartitionIDForGroup()
		if !ok {
			if qg.IsFenced() {
				return 0, 0, engine.ErrFenced
			}
			if qg.Role() != queuev2.RolePrimary {
				return 0, 0, ErrNotPrimary
			}
			return 0, 0, ErrPartNotFound
		}
		if hdr.OwnershipEpoch != 0 {
			reqEpoch = hdr.OwnershipEpoch
		}
		return partID, reqEpoch, nil
	}
	if reqEpoch == 0 {
		if ep, ok := qg.PartitionEpoch(partID); ok && ep.Valid() {
			reqEpoch = ep
		} else if tbl := n.currentTable(); tbl != nil {
			if row, ok := tbl.Partition(partID); ok && row.OwnershipEpoch.Valid() {
				reqEpoch = row.OwnershipEpoch
			}
		}
		if reqEpoch == 0 {
			reqEpoch = 1
		}
	}
	return partID, reqEpoch, nil
}

func (n *Node) resolveQueueGroupPartitionEpoch(hdr ClientHeader, qg *QueueGroup, pid partition.PartitionID, fallbackEpoch partition.OwnershipEpoch) partition.OwnershipEpoch {
	if hdr.OwnershipEpoch != 0 {
		return hdr.OwnershipEpoch
	}
	if qg != nil {
		if ep, ok := qg.PartitionEpoch(pid); ok && ep.Valid() {
			return ep
		}
	}
	if tbl := n.currentTable(); tbl != nil {
		if row, ok := tbl.Partition(pid); ok && row.OwnershipEpoch.Valid() {
			return row.OwnershipEpoch
		}
	}
	if fallbackEpoch.Valid() {
		return fallbackEpoch
	}
	return 1
}

// resolveQueueGroupLocalScopePartition resolves a static QueueSlotPartitions
// mapping for groupScope against authoritative local QueueGroup state before
// trusting cached table ownership. When allowZeroScope is true, a zero
// groupScope is routed through QueueSlot(zero16) rather than treated as an
// unscoped broadcast.
func (n *Node) resolveQueueGroupLocalScopePartition(
	hdr ClientHeader,
	qg *QueueGroup,
	groupScope [16]byte,
	allowZeroScope bool,
) (partID partition.PartitionID, epoch partition.OwnershipEpoch, handled bool, err error) {
	var zero16 [16]byte
	if !allowZeroScope && groupScope == zero16 {
		return 0, 0, false, nil
	}
	tbl := n.currentTable()
	if tbl == nil {
		return 0, 0, false, nil
	}
	pidRaw, ok := tbl.QueueSlotPartitions.Route(QueueSlot(groupScope))
	if !ok {
		return 0, 0, false, nil
	}
	partID = partition.PartitionID(pidRaw)
	row, hasRow := tbl.Partition(partID)
	info := qg.localPartitionInfo(partID)

	if hasRow && info.localEpoch.Valid() && row.OwnershipEpoch > info.localEpoch && row.OwnerGroupID != hdr.ShardID {
		return 0, 0, true, &PartitionMovedError{
			PartitionID:    row.PartitionID,
			OwnerGroupID:   row.OwnerGroupID,
			OwnershipEpoch: row.OwnershipEpoch,
			PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
		}
	}
	switch info.state {
	case queueLocalPartActive:
		ep := hdr.OwnershipEpoch
		if ep == 0 {
			ep = info.localEpoch
		}
		return partID, ep, true, nil
	case queueLocalPartFrozen:
		return 0, 0, true, ErrPartFrozen
	case queueLocalPartReclaimed:
		if hasRow &&
			(!info.reclaimedBelow.Valid() || row.OwnershipEpoch >= info.reclaimedBelow) &&
			(hdr.OwnershipEpoch == 0 || row.OwnershipEpoch >= hdr.OwnershipEpoch) &&
			(row.OwnerGroupID != hdr.ShardID || (hdr.OwnershipEpoch != 0 && row.OwnershipEpoch > hdr.OwnershipEpoch)) {
			return 0, 0, true, &PartitionMovedError{
				PartitionID:    row.PartitionID,
				OwnerGroupID:   row.OwnerGroupID,
				OwnershipEpoch: row.OwnershipEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
			}
		}
		return 0, 0, true, ErrPartReclaimed
	}
	if hasRow {
		if row.OwnerGroupID != hdr.ShardID {
			return 0, 0, true, &PartitionMovedError{
				PartitionID:    row.PartitionID,
				OwnerGroupID:   row.OwnerGroupID,
				OwnershipEpoch: row.OwnershipEpoch,
				PrimaryAddr:    n.primaryAddrForGroup(tbl, row.OwnerGroupID),
			}
		}
		ep := n.resolveQueueGroupPartitionEpoch(hdr, qg, row.PartitionID, row.OwnershipEpoch)
		return row.PartitionID, ep, true, nil
	}
	return 0, 0, false, nil
}

func (n *Node) resolveQueueGroupPartitionForScope(
	hdr ClientHeader,
	qg *QueueGroup,
	groupScope [16]byte,
) (partition.PartitionID, partition.OwnershipEpoch, error) {
	if hdr.PartitionID == 0 {
		if pid, ep, handled, err := n.resolveQueueGroupLocalScopePartition(hdr, qg, groupScope, true); handled {
			return pid, ep, err
		}
	}
	return n.resolveQueueGroupPartition(hdr, qg)
}

// resolveQueueGroupTargetsForScope returns either the exact partition matching
// hdr.PartitionID / groupScope (checking authoritative local QueueGroup state
// before cached table ownership), or all active primary partitions hosted on qg
// when both hdr.PartitionID and groupScope are zero. A drained primary
// QueueGroup with 0 active partitions cleanly returns (nil, nil).
func (n *Node) resolveQueueGroupTargetsForScope(
	hdr ClientHeader,
	qg *QueueGroup,
	groupScope [16]byte,
) ([]queueGroupPartitionTarget, error) {
	return n.resolveQueueGroupTargetsForScopeMode(hdr, qg, groupScope, false)
}

func (n *Node) resolveQueueGroupTargetsForScopeMode(
	hdr ClientHeader,
	qg *QueueGroup,
	groupScope [16]byte,
	allowZeroScope bool,
) ([]queueGroupPartitionTarget, error) {
	if hdr.PartitionID != 0 {
		pid, ep, err := n.resolveQueueGroupPartition(hdr, qg)
		if err != nil {
			return nil, err
		}
		return []queueGroupPartitionTarget{{partID: pid, epoch: ep}}, nil
	}
	if pid, ep, handled, err := n.resolveQueueGroupLocalScopePartition(hdr, qg, groupScope, allowZeroScope); handled {
		if err != nil {
			return nil, err
		}
		return []queueGroupPartitionTarget{{partID: pid, epoch: ep}}, nil
	}
	return n.resolveQueueGroupTargetPartitions(hdr, qg)
}

// resolveQueueGroupTargetsForItemLookup resolves target partitions for
// scatter-gather item lookups/mutations (GetItem, InspectItem, MutateItemByID).
// When hdr.PartitionID != 0, it targets only that exact partition. When
// hdr.PartitionID == 0 (scatter-gather), it returns all active primary
// partitions on qg, ordering any local hint-matched partition first so fallback
// scans across sibling shards never bounce on stale hint scopes.
func (n *Node) resolveQueueGroupTargetsForItemLookup(
	hdr ClientHeader,
	qg *QueueGroup,
	hintScope [16]byte,
) ([]queueGroupPartitionTarget, error) {
	if hdr.PartitionID != 0 {
		pid, ep, err := n.resolveQueueGroupPartition(hdr, qg)
		if err != nil {
			return nil, err
		}
		return []queueGroupPartitionTarget{{partID: pid, epoch: ep}}, nil
	}
	targets, err := n.resolveQueueGroupTargetPartitions(hdr, qg)
	if err != nil || len(targets) <= 1 {
		return targets, err
	}
	var zero16 [16]byte
	if hintScope != zero16 {
		if tbl := n.currentTable(); tbl != nil {
			if row, sr, ok := tbl.RouteQueueGroupPartition(hintScope); ok && sr.ShardID == hdr.ShardID {
				for i := range targets {
					if targets[i].partID == row.PartitionID {
						if i > 0 {
							targets[0], targets[i] = targets[i], targets[0]
						}
						break
					}
				}
			}
		}
	}
	return targets, nil
}

type queueGroupPartitionTarget struct {
	partID partition.PartitionID
	epoch  partition.OwnershipEpoch
}

func (n *Node) resolveQueueGroupTargetPartitions(
	hdr ClientHeader,
	qg *QueueGroup,
) ([]queueGroupPartitionTarget, error) {
	if hdr.PartitionID != 0 {
		pid, ep, err := n.resolveQueueGroupPartition(hdr, qg)
		if err != nil {
			return nil, err
		}
		return []queueGroupPartitionTarget{{partID: pid, epoch: ep}}, nil
	}
	if qg == nil {
		return nil, ErrNotPrimary
	}
	if qg.IsFenced() {
		return nil, engine.ErrFenced
	}
	if qg.Role() != queuev2.RolePrimary {
		return nil, ErrNotPrimary
	}
	pids := qg.PrimaryPartitionIDs()
	if len(pids) == 0 {
		// An open primary QueueGroup whose partitions have all migrated away
		// legitimately hosts zero active partitions; shard-wide queries return
		// empty results rather than ErrPartNotFound.
		return nil, nil
	}
	out := make([]queueGroupPartitionTarget, 0, len(pids))
	for _, pid := range pids {
		ep := n.resolveQueueGroupPartitionEpoch(hdr, qg, pid, 0)
		out = append(out, queueGroupPartitionTarget{partID: pid, epoch: ep})
	}
	return out, nil
}

func (n *Node) resolveQueueGroupPartitionForLease(
	ctx context.Context,
	hdr ClientHeader,
	qg *QueueGroup,
	itemKey stqueue.ItemKey,
	rawTok uint64,
) (partition.PartitionID, partition.OwnershipEpoch, error) {
	if hdr.PartitionID == 0 && qg != nil && rawTok != 0 {
		if pid, ep, ok := qg.ResolvePartitionForLease(ctx, itemKey, rawTok); ok {
			ep = n.resolveQueueGroupPartitionEpoch(hdr, qg, pid, ep)
			return pid, ep, nil
		}
	}
	return n.resolveQueueGroupPartition(hdr, qg)
}

func (n *Node) mapQueueGroupRPCErr(shardID uint32, partID partition.PartitionID, reqEpoch partition.OwnershipEpoch, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, coldlog.ErrColdHalted) {
		if qg := n.QueueGroup(shardID); qg != nil {
			qg.observeColdErr(err)
		}
		return err
	}
	if errors.Is(err, queuev2.ErrNotPrimary) && !errors.Is(err, ErrNotPrimary) {
		err = fmt.Errorf("%w: %w", ErrNotPrimary, err)
	}
	if partID.Valid() && isPartitionUnavailableErr(err) {
		err = n.maybePartitionMovedError(shardID, partID, reqEpoch, err)
	}
	return n.mapFencedError(shardID, err)
}

func (n *Node) tryClaimWorkNodeQueueGroup(
	ctx context.Context,
	ms *mountedShard,
	cwReq *stqueue.ClaimWorkNodeReq,
	hasNonce bool,
	nonceKey queueengine.ClaimWorkNonceKey,
) (claimed stqueue.ClaimWorkResp, ok bool, nextWakeMS int64, immediateRetry bool, overloadErr error, fatalErr error) {
	qg := ms.queueGroup
	if qg == nil {
		return stqueue.ClaimWorkResp{}, false, 0, false, nil, nil
	}
	if rep := ms.replica.Replicator(); rep.claimBackpressured() {
		if !rep.claimProbe.CompareAndSwap(false, true) {
			retryMS := n.clock.NowMS() + claimWorkLimitBaseBackoff.Milliseconds()
			return stqueue.ClaimWorkResp{}, false, retryMS, false, statestore.ErrLimitExceeded, nil
		}
		defer rep.claimProbe.Store(false)
	}
	termBefore, termErr := ms.replica.CheckPrimaryReadTerm()
	if termErr != nil {
		return stqueue.ClaimWorkResp{}, false, 0, false, nil, nil
	}
	singleReq := stqueue.ClaimWorkReq{
		OwnerID:     cwReq.OwnerID,
		Seq:         cwReq.Seq,
		ClientID:    cwReq.ClientID,
		MaxItems:    cwReq.MaxItems,
		LeaseTTLMS:  cwReq.LeaseTTLMS,
		Provisional: true,
		LookaheadMS: cwReq.LookaheadMS,
		MaxWait:     0,
		ShardID:     ms.shardID,
	}
	_, resp, tryErr := qg.ClaimWorkAnyPartitionVerified(ctx, singleReq, func() error {
		return recheckRead(ms, termBefore, nil)
	})
	if tryErr != nil {
		if errors.Is(tryErr, stqueue.ErrMutationOutcomeUnknown) || errors.Is(tryErr, engine.ErrMutationOutcomeUnknown) {
			if hasNonce {
				n.queueWakeHub.markUnknown(nonceKey, cwReq.LeaseTTLMS)
			}
			return stqueue.ClaimWorkResp{}, false, 0, false, nil, tryErr
		}
		if ctx.Err() != nil {
			return stqueue.ClaimWorkResp{}, false, 0, false, nil, ctx.Err()
		}
		if isSkippableClaimWorkNodeShardErr(tryErr) || errors.Is(tryErr, queuev2.ErrNotPrimary) || isPartitionUnavailableErr(tryErr) {
			return stqueue.ClaimWorkResp{}, false, 0, false, nil, nil
		}
		if errors.Is(tryErr, stqueue.ErrOverlayFull) || errors.Is(tryErr, stqueue.ErrArenaFull) {
			return stqueue.ClaimWorkResp{}, false, 0, false, tryErr, nil
		}
		return stqueue.ClaimWorkResp{}, false, 0, false, nil, tryErr
	}
	if len(resp.Items) > 0 {
		encodeClaimedItemsWireTokens(ms.shardID, resp.Items)
		return resp, true, 0, false, nil, nil
	}
	wakeMS := qg.NextReadyWakeMS(n.clock.NowMS(), cwReq.LookaheadMS)
	return stqueue.ClaimWorkResp{}, false, wakeMS, false, nil, nil
}

// --- Queue v2 Client RPC Dispatch (All 40 MsgQueue* RPCs) ---

func (n *Node) dispatchQueueGroupClientRPC(ctx context.Context, msgID uint8, payload []byte, poolResp bool) (uint8, []byte, clientRPCOutcome, error) {
	var zero16 [16]byte
	switch msgID {
	case MsgQueueEnqueue:
		req, err := decodeQueueEnqueueReqBorrowed(payload)
		if err != nil {
			b, bp, encErr := encodeQueueEnqueueRespMaybePooled(poolResp, QueueEnqueueResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			queueNonZero16(req.Req.GroupID, req.Req.Pointer.Scope.L4),
			int64(len(payload)),
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		ms, _, _, err := n.validateQueueV2ShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueEnqueueRespMaybePooled(poolResp, QueueEnqueueResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Req.Pointer.Scope.L4)
		var res queuev2.EnqueueResp
		if err == nil {
			res, err = ms.queueGroup.Enqueue(ctx, partID, epoch, req.Req)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, bp, encErr := encodeQueueEnqueueRespMaybePooled(poolResp, QueueEnqueueResp{
			Err:             EncodeWireError(err),
			LSN:             uint64(res.Seq),
			ItemIDHash:      res.ItemKey,
			ExistingGroupID: res.ExistingGroupID,
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueEnqueueBatch:
		req, err := decodeQueueEnqueueBatchReqBorrowed(payload)
		if err != nil {
			b, bp, encErr := encodeQueueEnqueueBatchRespMaybePooled(poolResp, QueueEnqueueBatchResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		first := &req.Items[0]
		out := newQueueOutcome(
			queueScopeFromPath(first.Pointer.Scope),
			queueNonZero16(first.GroupID, first.Pointer.Scope.L4),
			int64(len(payload)),
		)
		out.attributeQueue(first.Pointer.Scope)
		ms, tbl, _, err := n.validateQueueV2ShardByGroup(req.Header, first.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueEnqueueBatchRespMaybePooled(poolResp, QueueEnqueueBatchResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		if tbl != nil {
			firstRow, _, hasFirstPart := tbl.RouteQueueGroupPartition(first.Pointer.Scope.L4)
			firstLocalActive := hasFirstPart && ms.queueGroup.localPartitionInfo(firstRow.PartitionID).state == queueLocalPartActive
			for i := 1; i < len(req.Items); i++ {
				scopeL4 := req.Items[i].Pointer.Scope.L4
				if scopeL4 == first.Pointer.Scope.L4 {
					continue
				}
				if hasFirstPart {
					itemRow, itemSR, ok := tbl.RouteQueueGroupPartition(scopeL4)
					if !ok || itemRow.PartitionID != firstRow.PartitionID || (!firstLocalActive && itemSR.ShardID != req.Header.ShardID) {
						reason := "queue enqueue batch item routes to a different shard"
						if ok && itemSR.ShardID == req.Header.ShardID {
							reason = "queue enqueue batch item routes to a different partition"
						}
						routeErr := &WrongShardError{
							ShardID:         req.Header.ShardID,
							ExpectedShardID: itemSR.ShardID,
							TableVersion:    tbl.Version,
							Reason:          reason,
						}
						out.wireErr = routeErr
						b, bp, encErr := encodeQueueEnqueueBatchRespMaybePooled(poolResp, QueueEnqueueBatchResp{Err: EncodeWireError(routeErr)})
						out.respBP = bp
						return msgID, b, out, encErr
					}
					continue
				}
				expected, ok := tbl.RouteQueueGroup(scopeL4)
				if !ok || expected.ShardID != req.Header.ShardID {
					routeErr := &WrongShardError{
						ShardID:         req.Header.ShardID,
						ExpectedShardID: expected.ShardID,
						TableVersion:    tbl.Version,
						Reason:          "queue enqueue batch item routes to a different shard",
					}
					out.wireErr = routeErr
					b, bp, encErr := encodeQueueEnqueueBatchRespMaybePooled(poolResp, QueueEnqueueBatchResp{Err: EncodeWireError(routeErr)})
					out.respBP = bp
					return msgID, b, out, encErr
				}
			}
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, first.Pointer.Scope.L4)
		var (
			results       []QueueEnqueueBatchItemResp
			midBatchAbort error
		)
		if err == nil {
			// Fast path: single WAL envelope via QueueGroup.EnqueueBatch with
			// direct-to-cold routing for AtMS > now + DirectColdLeadMS.
			batchResps, batchErr := ms.queueGroup.EnqueueBatch(ctx, partID, epoch, req.Items)
			if batchErr == nil {
				results = make([]QueueEnqueueBatchItemResp, len(req.Items))
				for i := range batchResps {
					results[i] = QueueEnqueueBatchItemResp{
						LSN:        uint64(batchResps[i].Seq),
						ItemIDHash: batchResps[i].ItemKey,
					}
				}
			} else if !isEnqueueBatchShardErr(batchErr) {
				// Prevalidation rejected at least one item before WAL staging;
				// fall back to per-item enqueue to preserve exact per-item
				// QueueEnqueueBatchItemResp semantics (duplicates, cancels, etc.).
				results = make([]QueueEnqueueBatchItemResp, len(req.Items))
				anyAttemptedWAL := false
				for i := range req.Items {
					if ctxErr := ctx.Err(); ctxErr != nil {
						if !anyAttemptedWAL {
							err = ctxErr
							break
						}
						midBatchAbort = ctxErr
						mapped := EncodeWireError(ctxErr)
						for j := i; j < len(req.Items); j++ {
							results[j] = QueueEnqueueBatchItemResp{Err: mapped}
						}
						break
					}
					res, opErr := ms.queueGroup.Enqueue(ctx, partID, epoch, req.Items[i])
					if opErr != nil {
						if isEnqueueBatchShardErr(opErr) {
							isUnknown := errors.Is(opErr, stqueue.ErrMutationOutcomeUnknown) || errors.Is(opErr, engine.ErrMutationOutcomeUnknown)
							if !anyAttemptedWAL && !isUnknown {
								err = opErr
								break
							}
							mappedErr := n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, opErr)
							midBatchAbort = mappedErr
							results[i] = QueueEnqueueBatchItemResp{Err: EncodeWireError(mappedErr)}
							if i+1 < len(req.Items) {
								tailErr := mappedErr
								if isUnknown {
									tailErr = n.enqueueBatchUnattemptedTailErr(ctx, ms, req.Header.ShardID)
								}
								tailWire := EncodeWireError(tailErr)
								for j := i + 1; j < len(req.Items); j++ {
									results[j] = QueueEnqueueBatchItemResp{Err: tailWire}
								}
							}
							break
						}
						results[i] = QueueEnqueueBatchItemResp{
							Err:             EncodeWireError(opErr),
							ItemIDHash:      res.ItemKey,
							ExistingGroupID: res.ExistingGroupID,
						}
						continue
					}
					anyAttemptedWAL = true
					results[i] = QueueEnqueueBatchItemResp{
						LSN:        uint64(res.Seq),
						ItemIDHash: res.ItemKey,
					}
				}
			} else {
				err = batchErr
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		if err != nil {
			out.wireErr = err
		} else if midBatchAbort != nil {
			out.wireErr = midBatchAbort
		}
		wireResp := QueueEnqueueBatchResp{Err: EncodeWireError(err)}
		if err == nil {
			wireResp.Results = results
		}
		b, bp, encErr := encodeQueueEnqueueBatchRespMaybePooled(poolResp, wireResp)
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueClaimBatch:
		req, err := DecodeQueueClaimBatchReq(payload)
		if err != nil {
			b, bp, encErr := encodeQueueClaimBatchRespMaybePooled(poolResp, QueueClaimBatchResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			req.Req.Pointer.Scope.L4,
			int64(len(payload)),
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		var (
			ms         *mountedShard
			termBefore uint64
		)
		if req.Req.Provisional {
			ms, _, termBefore, err = n.validateQueueV2ShardByGroup(req.Header, req.Req.Pointer.Scope.L4, false)
			if err == nil {
				err = ms.replica.CheckPrimaryWrite()
			}
		} else {
			ms, _, _, err = n.validateQueueV2ShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueClaimBatchRespMaybePooled(poolResp, QueueClaimBatchResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Req.Pointer.Scope.L4)
		var res stqueue.ClaimBatchResp
		if err == nil {
			// ClaimBatch can return empty with RetrySelection=true when head
			// candidates are dropped by a cancel, a concurrent cold read
			// collision, or a sequential-mode flip. Do a small bounded number
			// of fast server-side retries (flushing only when deferEngineApply
			// has unapplied committed work for this pointer/partition) and
			// return RetrySelection on the wire if still busy so RPC workers
			// are never pinned for long sleeps.
			const maxClaimBatchRetrySelection = 5
			claimReq := queuev2.ClaimBatchReq{
				Pointer:     req.Req.Pointer,
				MaxItems:    req.Req.MaxItems,
				LookaheadMS: req.Req.LookaheadMS,
				LeaseTTLMS:  req.Req.LeaseTTLMS,
				Provisional: req.Req.Provisional,
				Sequential:  req.Req.Sequential,
				ClientID:    req.Req.ClientID,
			}
			var v2Resp queuev2.ClaimBatchResp
			backoff := time.Millisecond
			for attempt := 0; ; attempt++ {
				v2Resp, err = ms.queueGroup.ClaimBatch(ctx, partID, epoch, claimReq)
				if err != nil || len(v2Resp.Items) > 0 || v2Resp.Parked || !v2Resp.RetrySelection || attempt >= maxClaimBatchRetrySelection {
					break
				}
				if ferr := ms.queueGroup.flushPendingForClaimRetry(ctx, partID, req.Req.Pointer); ferr != nil {
					err = ferr
					break
				}
				if attempt > 0 {
					timer := time.NewTimer(backoff)
					select {
					case <-ctx.Done():
						timer.Stop()
						err = ctx.Err()
					case <-timer.C:
					}
					if err != nil {
						break
					}
					if backoff < 8*time.Millisecond {
						backoff *= 2
					}
				}
			}
			if err == nil {
				items := convertClaimedItems(v2Resp.Items, n.clock.NowMS())
				res = stqueue.ClaimBatchResp{
					Items:          items,
					RemainingCount: v2Resp.RemainingCount,
					NextAtMS:       v2Resp.NextAtMS,
					Parked:         v2Resp.Parked,
					WakeAtMS:       v2Resp.WakeAtMS,
					RetrySelection: v2Resp.RetrySelection,
				}
			}
		}
		if req.Req.Provisional && err == nil {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				if len(res.Items) > 0 {
					ms.queueGroup.ReleaseVolatileTokens(partID, res.Items)
					res = stqueue.ClaimBatchResp{}
				}
				err = rErr
			}
		}
		if err == nil && len(res.Items) > 0 {
			encodeClaimedItemsWireTokens(req.Header.ShardID, res.Items)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		b, bp, encErr := encodeQueueClaimBatchRespMaybePooled(poolResp, QueueClaimBatchResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		if encErr == nil && err == nil && claimResponseTooLarge(len(b), len(res.Items)) {
			releaseBinBuf(bp)
			bp = nil
			n.log().Warn("cluster: QueueClaimBatch response exceeded MaxQueueBulkResponseBytes",
				"node_id", n.cfg.NodeID,
				"shard_id", req.Header.ShardID,
				"encoded_bytes", len(b),
				"max_bytes", queueBulkResponseMaxBytes(),
			)
			n.releaseUnsentClaim(ctx, ms, queueengine.ClaimWorkNonceKey{}, req.Req.Pointer, res.Items)
			err = fmt.Errorf("cluster: QueueClaimBatch response size %d exceeds max bulk response size %d: %w",
				len(b), queueBulkResponseMaxBytes(), stqueue.ErrMutationOutcomeUnknown)
			b, bp, encErr = encodeQueueClaimBatchRespMaybePooled(poolResp, QueueClaimBatchResp{
				Err: EncodeWireError(err),
			})
		}
		out.respBP = bp
		out.wireErr = err
		if err == nil && len(res.Items) > 0 {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueConfirmLease:
		req, err := DecodeQueueConfirmLeaseReq(payload)
		if err != nil {
			b, bp, encErr := encodeQueueConfirmLeaseRespMaybePooled(poolResp, QueueConfirmLeaseResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(zero16, [16]byte(req.Req.ItemIDHash), int64(len(payload)))
		ms, _, termBefore, err := n.validateQueueV2ShardByLease(req.Header, req.Req.LeaseToken, req.Req.LogicalToken, false)
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueConfirmLeaseRespMaybePooled(poolResp, QueueConfirmLeaseResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
			rawTok uint64
		)
		if hasLogicalLeaseToken(req.Req.LogicalToken) {
			partID = req.Req.LogicalToken.PartitionID
			epoch = n.resolveQueueGroupPartitionEpoch(req.Header, ms.queueGroup, partID, 0)
			rawTok = req.Req.LogicalToken.Token
		} else {
			rawTok = queueV2TokenFromWire(req.Req.LeaseToken)
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, req.Header, ms.queueGroup, req.Req.ItemIDHash, rawTok)
		}
		var expMS int64
		if err == nil {
			var scope stqueue.ScopePath
			expMS, scope, err = ms.queueGroup.ConfirmLeaseLogicalWire(
				ctx, partID, epoch, req.Req.ItemIDHash,
				rawTok, req.Req.LogicalToken,
				req.Req.LeaseTTLMS, req.Req.ClientID,
			)
			out.attributeQueue(scope)
		}
		if err == nil || errors.Is(err, stqueue.ErrInvalidLease) {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				err = rErr
				expMS = 0
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, bp, encErr := encodeQueueConfirmLeaseRespMaybePooled(poolResp, QueueConfirmLeaseResp{
			Err:              EncodeWireError(err),
			LeaseExpiresAtMS: expMS,
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueExtendLease:
		req, err := DecodeQueueExtendLeaseReq(payload)
		if err != nil {
			b, bp, encErr := encodeQueueExtendLeaseRespMaybePooled(poolResp, QueueExtendLeaseResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(zero16, [16]byte(req.Req.ItemIDHash), int64(len(payload)))
		var (
			ms         *mountedShard
			termBefore uint64
		)
		if req.Req.Confirm {
			ms, _, termBefore, err = n.validateQueueV2ShardByLease(req.Header, req.Req.LeaseToken, req.Req.LogicalToken, false)
			if err == nil {
				err = ms.replica.CheckPrimaryWrite()
			}
		} else {
			ms, _, _, err = n.validateQueueV2ShardByLease(req.Header, req.Req.LeaseToken, req.Req.LogicalToken, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueExtendLeaseRespMaybePooled(poolResp, QueueExtendLeaseResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
			rawTok uint64
		)
		if hasLogicalLeaseToken(req.Req.LogicalToken) {
			partID = req.Req.LogicalToken.PartitionID
			epoch = n.resolveQueueGroupPartitionEpoch(req.Header, ms.queueGroup, partID, 0)
			rawTok = req.Req.LogicalToken.Token
		} else {
			rawTok = queueV2TokenFromWire(req.Req.LeaseToken)
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, req.Header, ms.queueGroup, req.Req.ItemIDHash, rawTok)
		}
		var expMS int64
		if err == nil {
			var scope stqueue.ScopePath
			expMS, scope, err = ms.queueGroup.ExtendLeaseLogicalWire(
				ctx, partID, epoch, req.Req.ItemIDHash,
				rawTok, req.Req.LogicalToken,
				req.Req.NewLeaseTTLMS, req.Req.ClientID, req.Req.Confirm,
			)
			out.attributeQueue(scope)
		}
		if req.Req.Confirm && (err == nil || errors.Is(err, stqueue.ErrInvalidLease)) {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				err = rErr
				expMS = 0
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, bp, encErr := encodeQueueExtendLeaseRespMaybePooled(poolResp, QueueExtendLeaseResp{
			Err:              EncodeWireError(err),
			LeaseExpiresAtMS: expMS,
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueAckLease:
		req, err := DecodeQueueAckLeaseReq(payload)
		if err != nil {
			b, bp, encErr := encodeQueueAckLeaseRespMaybePooled(poolResp, QueueAckLeaseResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(zero16, [16]byte(req.Req.ItemIDHash), int64(len(payload)))
		ms, _, _, err := n.validateQueueV2ShardByLease(req.Header, req.Req.LeaseToken, req.Req.LogicalToken, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueAckLeaseRespMaybePooled(poolResp, QueueAckLeaseResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
			rawTok uint64
		)
		if hasLogicalLeaseToken(req.Req.LogicalToken) {
			partID = req.Req.LogicalToken.PartitionID
			epoch = n.resolveQueueGroupPartitionEpoch(req.Header, ms.queueGroup, partID, 0)
			rawTok = req.Req.LogicalToken.Token
		} else {
			rawTok = queueV2TokenFromWire(req.Req.LeaseToken)
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, req.Header, ms.queueGroup, req.Req.ItemIDHash, rawTok)
		}
		if err == nil {
			var scope stqueue.ScopePath
			scope, err = ms.queueGroup.AckLeaseLogicalWire(
				ctx, partID, epoch, req.Req.ItemIDHash,
				rawTok, req.Req.LogicalToken,
				req.Req.ClientID, req.Req.IdempotencyTTLMS,
			)
			out.attributeQueue(scope)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, bp, encErr := encodeQueueAckLeaseRespMaybePooled(poolResp, QueueAckLeaseResp{
			Err: EncodeWireError(err),
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueRequeue:
		req, err := decodeQueueRequeueReqBorrowed(payload)
		if err != nil {
			b, bp, encErr := encodeQueueRequeueRespMaybePooled(poolResp, QueueRequeueResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		out := newQueueOutcome(
			queueScopeFromOptPointer(req.Req.NewPointer, zero16),
			[16]byte(req.Req.ItemIDHash),
			int64(len(payload)),
		)
		ms, tbl, _, err := n.validateQueueV2ShardByLease(req.Header, req.Req.LeaseToken, req.Req.LogicalToken, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueRequeueRespMaybePooled(poolResp, QueueRequeueResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
			rawTok uint64
		)
		if hasLogicalLeaseToken(req.Req.LogicalToken) {
			partID = req.Req.LogicalToken.PartitionID
			epoch = n.resolveQueueGroupPartitionEpoch(req.Header, ms.queueGroup, partID, 0)
			rawTok = req.Req.LogicalToken.Token
		} else {
			rawTok = queueV2TokenFromWire(req.Req.LeaseToken)
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, req.Header, ms.queueGroup, req.Req.ItemIDHash, rawTok)
		}
		if err == nil && req.Req.NewPointer != nil && tbl != nil {
			if pr, sr, ok := tbl.RouteQueueGroupPartition(req.Req.NewPointer.Scope.L4); ok {
				if pr.PartitionID != 0 && partID != 0 {
					if pr.PartitionID != partID {
						err = fmt.Errorf("cluster: requeue NewPointer routes to partition %d, expected %d: %w",
							pr.PartitionID, partID, stqueue.ErrInvalidArg)
					}
				} else if sr.ShardID != req.Header.ShardID {
					err = fmt.Errorf("cluster: requeue NewPointer routes to shard %d, expected %d: %w",
						sr.ShardID, req.Header.ShardID, stqueue.ErrInvalidArg)
				}
			} else if target, ok := tbl.RouteQueueGroup(req.Req.NewPointer.Scope.L4); ok && target.ShardID != req.Header.ShardID {
				err = fmt.Errorf("cluster: requeue NewPointer routes to shard %d, expected %d: %w",
					target.ShardID, req.Header.ShardID, stqueue.ErrInvalidArg)
			}
		}
		if err == nil {
			var scope stqueue.ScopePath
			scope, err = ms.queueGroup.RequeueLogicalWire(ctx, partID, epoch, req.Req, rawTok, req.Req.LogicalToken)
			out.attributeQueue(scope)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, bp, encErr := encodeQueueRequeueRespMaybePooled(poolResp, QueueRequeueResp{
			Err: EncodeWireError(err),
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueUnclaimAndPark:
		req, err := DecodeQueueUnclaimAndParkReq(payload)
		if err != nil {
			b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			req.Req.Pointer.Scope.L4,
			int64(len(payload)),
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		effHdr := req.Header
		var logicalPartID partition.PartitionID
		for i := range req.Req.Items {
			lt := req.Req.Items[i].LogicalToken
			if !hasLogicalLeaseToken(lt) {
				continue
			}
			if !lt.IsValid() {
				out.wireErr = stqueue.ErrInvalidLeaseToken
				b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(stqueue.ErrInvalidLeaseToken)})
				return msgID, b, out, encErr
			}
			if logicalPartID == 0 {
				logicalPartID = lt.PartitionID
			} else if logicalPartID != lt.PartitionID {
				out.wireErr = stqueue.ErrInvalidArg
				b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(stqueue.ErrInvalidArg)})
				return msgID, b, out, encErr
			}
		}
		if logicalPartID.Valid() {
			if effHdr.PartitionID != 0 && effHdr.PartitionID != logicalPartID {
				out.wireErr = stqueue.ErrInvalidLease
				b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(stqueue.ErrInvalidLease)})
				return msgID, b, out, encErr
			}
			effHdr.PartitionID = logicalPartID
		}
		var (
			ms         *mountedShard
			tbl        *Table
			termBefore uint64
		)
		if logicalPartID.Valid() {
			ms, tbl, termBefore, err = n.validateQueueV2ShardDirect(effHdr, false)
			if err == nil && tbl != nil {
				if pidRaw, ok := tbl.QueueSlotPartitions.Route(QueueSlot(req.Req.Pointer.Scope.L4)); ok && partition.PartitionID(pidRaw) != logicalPartID {
					err = stqueue.ErrInvalidArg
				}
			}
		} else {
			ms, tbl, termBefore, err = n.validateQueueV2ShardByGroup(effHdr, req.Req.Pointer.Scope.L4, false)
		}
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		v2Req := req.Req
		var firstKey stqueue.ItemKey
		var firstRawTok uint64
		if len(v2Req.Items) > 0 {
			itemsCopy := make([]stqueue.AckLeaseReq, len(v2Req.Items))
			for i := range v2Req.Items {
				itemsCopy[i] = v2Req.Items[i]
				if hasLogicalLeaseToken(v2Req.Items[i].LogicalToken) {
					itemsCopy[i].LeaseToken = v2Req.Items[i].LogicalToken.Token
				} else {
					tok := v2Req.Items[i].LeaseToken
					if tok != 0 {
						if tokenShard := stqueue.ShardIDFromLeaseToken(tok); tokenShard != req.Header.ShardID {
							var tableVer uint64
							if tbl != nil {
								tableVer = tbl.Version
							}
							err = &WrongShardError{
								ShardID:         req.Header.ShardID,
								ExpectedShardID: tokenShard,
								TableVersion:    tableVer,
								Reason:          "queue lease token shard prefix mismatches header shard",
							}
							out.wireErr = err
							b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(err)})
							return msgID, b, out, encErr
						}
					}
					itemsCopy[i].LeaseToken = queueV2TokenFromWire(tok)
				}
				if firstRawTok == 0 && itemsCopy[i].LeaseToken != 0 {
					firstKey = itemsCopy[i].ItemIDHash
					firstRawTok = itemsCopy[i].LeaseToken
				}
			}
			v2Req.Items = itemsCopy
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
		)
		if logicalPartID.Valid() {
			partID = logicalPartID
			epoch = n.resolveQueueGroupPartitionEpoch(effHdr, ms.queueGroup, partID, 0)
		} else if firstRawTok != 0 {
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, effHdr, ms.queueGroup, firstKey, firstRawTok)
		} else {
			partID, epoch, err = n.resolveQueueGroupPartitionForScope(effHdr, ms.queueGroup, req.Req.Pointer.Scope.L4)
		}
		if err == nil {
			err = ms.queueGroup.UnclaimAndPark(ctx, partID, epoch, v2Req)
		}
		if err == nil {
			err = recheckRead(ms, termBefore, err)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{
			Err: EncodeWireError(err),
		})
		return msgID, b, out, encErr

	case MsgQueueClaimWork:
		req, err := DecodeQueueClaimWorkReq(payload)
		if err != nil {
			b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, req.Req.OwnerID, int64(len(payload)))
		limit := n.cfg.ClaimWorkLimit
		if limit <= 0 {
			limit = DefaultClaimWorkLimit
		}
		if cur := n.claimWorkActive.Add(1); cur > int64(limit) {
			n.claimWorkActive.Add(-1)
			n.claimWorkRejected.Add(1)
			limitErr := fmt.Errorf("cluster: node ClaimWork limit %d exceeded: %w", limit, statestore.ErrLimitExceeded)
			out.wireErr = limitErr
			b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{
				Err: EncodeWireError(limitErr),
			})
			return msgID, b, out, encErr
		}
		defer n.claimWorkActive.Add(-1)

		ms, _, termBefore, err := n.validateQueueV2ShardDirect(req.Header, false)
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}

		cwReq := req.Req
		cwReq.Provisional = true
		if cwReq.LeaseTTLMS <= 0 {
			cwReq.LeaseTTLMS = stqueue.DefaultProvisionalLeaseTTL.Milliseconds()
		}
		if cwReq.ShardID == 0 {
			cwReq.ShardID = req.Header.ShardID
		}

		if cwReq.Seq != 0 && cwReq.OwnerID != zero16 && n.queueWakeHub != nil {
			nonceKey := queueengine.ClaimWorkNonceKey{OwnerID: cwReq.OwnerID, Seq: cwReq.Seq}
			if err := n.queueWakeHub.AcquireNonce(ctx, nonceKey); err != nil {
				err = n.mapFencedError(req.Header.ShardID, err)
				out.wireErr = err
				b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{Err: EncodeWireError(err)})
				return msgID, b, out, encErr
			}
			defer n.queueWakeHub.ReleaseNonce(nonceKey)
		}

		var (
			winPartID partition.PartitionID
			epoch     partition.OwnershipEpoch
			res       stqueue.ClaimWorkResp
		)
		verifyRead := func() error {
			return recheckRead(ms, termBefore, nil)
		}
		if req.Header.PartitionID != 0 {
			winPartID, epoch, err = n.resolveQueueGroupPartition(req.Header, ms.queueGroup)
			if err == nil {
				res, err = ms.queueGroup.ClaimWorkVerified(ctx, winPartID, epoch, cwReq, verifyRead)
			}
		} else {
			winPartID, res, err = ms.queueGroup.ClaimWorkAnyPartitionVerified(ctx, cwReq, verifyRead)
		}
		if err == nil && len(res.Items) == 0 {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				err = rErr
			}
		}
		if err == nil && len(res.Items) > 0 {
			encodeClaimedItemsWireTokens(req.Header.ShardID, res.Items)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, winPartID, epoch, err)
		b, bp, encErr := encodeQueueClaimWorkRespMaybePooled(poolResp, QueueClaimWorkResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		if encErr == nil && err == nil && claimResponseTooLarge(len(b), len(res.Items)) {
			releaseBinBuf(bp)
			bp = nil
			n.log().Warn("cluster: QueueClaimWork response exceeded MaxQueueBulkResponseBytes",
				"node_id", n.cfg.NodeID,
				"shard_id", req.Header.ShardID,
				"encoded_bytes", len(b),
				"max_bytes", queueBulkResponseMaxBytes(),
			)
			n.releaseUnsentClaim(ctx, ms, queueengine.ClaimWorkNonceKey{OwnerID: cwReq.OwnerID, Seq: cwReq.Seq}, res.Pointer, res.Items)
			err = fmt.Errorf("cluster: QueueClaimWork response size %d exceeds max bulk response size %d: %w",
				len(b), queueBulkResponseMaxBytes(), stqueue.ErrMutationOutcomeUnknown)
			b, bp, encErr = encodeQueueClaimWorkRespMaybePooled(poolResp, QueueClaimWorkResp{
				Err: EncodeWireError(err),
			})
		}
		out.respBP = bp
		out.wireErr = err
		if err == nil && len(res.Items) > 0 {
			out.readBytes = int64(len(b))
			out.attributeQueue(res.Pointer.Scope)
			if sc := queueScopeFromPath(res.Pointer.Scope); sc != zero16 {
				out.queueScope = sc
				out.hasQueueScope = true
			}
			if grp := queueNonZero16(res.Items[0].GroupID, res.Pointer.Scope.L4); grp != zero16 {
				out.queueGroup = grp
				out.hasQueueGroup = true
			}
		}
		return msgID, b, out, encErr

	case MsgQueueClaimWorkNode:
		ctx, finish := engine.WithDeferredPostCommitWait(ctx)
		defer finish()
		return n.handleQueueClaimWorkNode(ctx, msgID, payload, poolResp)

	case MsgQueueCommitLease:
		req, err := decodeQueueCommitLeaseReqBorrowed(payload)
		if err != nil {
			b, bp, encErr := encodeQueueCommitLeaseRespMaybePooled(poolResp, QueueCommitLeaseResp{Err: EncodeWireError(err)})
			decOut := queueDecodeErrOutcome(err)
			decOut.respBP = bp
			return msgID, b, decOut, encErr
		}
		var commitScope [16]byte
		if len(req.Req.Next) > 0 {
			commitScope = queueScopeFromPath(req.Req.Next[0].Pointer.Scope)
		}
		out := newQueueOutcome(commitScope, [16]byte(req.Req.Ack.ItemIDHash), int64(len(payload)))
		ms, tbl, _, err := n.validateQueueV2ShardByLease(req.Header, req.Req.Ack.LeaseToken, req.Req.Ack.LogicalToken, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueCommitLeaseRespMaybePooled(poolResp, QueueCommitLeaseResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var (
			partID partition.PartitionID
			epoch  partition.OwnershipEpoch
			rawTok uint64
		)
		if hasLogicalLeaseToken(req.Req.Ack.LogicalToken) {
			partID = req.Req.Ack.LogicalToken.PartitionID
			epoch = n.resolveQueueGroupPartitionEpoch(req.Header, ms.queueGroup, partID, 0)
			rawTok = req.Req.Ack.LogicalToken.Token
		} else {
			rawTok = queueV2TokenFromWire(req.Req.Ack.LeaseToken)
			partID, epoch, err = n.resolveQueueGroupPartitionForLease(ctx, req.Header, ms.queueGroup, req.Req.Ack.ItemIDHash, rawTok)
		}
		if err == nil && tbl != nil {
			for i := range req.Req.Next {
				if pr, sr, ok := tbl.RouteQueueGroupPartition(req.Req.Next[i].Pointer.Scope.L4); ok {
					if pr.PartitionID != 0 && partID != 0 {
						if pr.PartitionID != partID {
							err = fmt.Errorf("cluster: commit lease next[%d] routes to partition %d, expected %d: %w",
								i, pr.PartitionID, partID, stqueue.ErrInvalidArg)
							break
						}
					} else if sr.ShardID != req.Header.ShardID {
						err = fmt.Errorf("cluster: commit lease next[%d] routes to shard %d, expected %d: %w",
							i, sr.ShardID, req.Header.ShardID, stqueue.ErrInvalidArg)
						break
					}
				} else if target, ok := tbl.RouteQueueGroup(req.Req.Next[i].Pointer.Scope.L4); ok && target.ShardID != req.Header.ShardID {
					err = fmt.Errorf("cluster: commit lease next[%d] routes to shard %d, expected %d: %w",
						i, target.ShardID, req.Header.ShardID, stqueue.ErrInvalidArg)
					break
				}
			}
		}
		var results []stqueue.EnqueueResp
		if err == nil {
			var scope stqueue.ScopePath
			results, scope, err = ms.queueGroup.CommitLeaseLogicalWire(ctx, partID, epoch, req.Req, rawTok, req.Req.Ack.LogicalToken)
			out.attributeQueue(scope)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		if err != nil {
			results = nil
		}
		b, bp, encErr := encodeQueueCommitLeaseRespMaybePooled(poolResp, QueueCommitLeaseResp{
			Err:     EncodeWireError(err),
			Results: results,
		})
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueCancelItem:
		req, err := DecodeQueueCancelItemReq(payload)
		if err != nil {
			b, encErr := EncodeQueueCancelItemResp(QueueCancelItemResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			queueNonZero16(req.Req.GroupID, [16]byte(req.Req.ItemIDHash)),
			int64(len(payload)),
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		var ms *mountedShard
		if req.Req.Pointer.Scope.L4 != zero16 {
			ms, _, _, err = n.validateQueueV2ShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		} else {
			ms, _, _, err = n.validateQueueV2ShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueCancelItemResp(QueueCancelItemResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, req.Req.Pointer.Scope.L4)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if cerr := ms.queueGroup.CancelItem(ctx, tgt.partID, tgt.epoch, req.Req); cerr != nil {
					err = cerr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueCancelItemResp(QueueCancelItemResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueCancelPointer:
		req, err := DecodeQueueCancelPointerReq(payload)
		if err != nil {
			b, encErr := EncodeQueueCancelPointerResp(QueueCancelPointerResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Pointer.Scope),
			req.Pointer.Scope.L4,
			int64(len(payload)),
		)
		out.attributeQueue(req.Pointer.Scope)
		ms, _, _, err := n.validateQueueV2ShardByGroup(req.Header, req.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueCancelPointerResp(QueueCancelPointerResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScopeMode(req.Header, ms.queueGroup, req.Pointer.Scope.L4, true)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if cerr := ms.queueGroup.CancelPointer(ctx, tgt.partID, tgt.epoch, req.Pointer); cerr != nil {
					err = cerr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueCancelPointerResp(QueueCancelPointerResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueCancelGroup:
		req, err := DecodeQueueCancelGroupReq(payload)
		if err != nil {
			b, encErr := EncodeQueueCancelGroupResp(QueueCancelGroupResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.Req.GroupScope, req.Req.GroupID, int64(len(payload)))
		var ms *mountedShard
		if req.Req.GroupScope != zero16 {
			ms, _, _, err = n.validateQueueV2ShardByGroup(req.Header, req.Req.GroupScope, true)
		} else {
			ms, _, _, err = n.validateQueueV2ShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueCancelGroupResp(QueueCancelGroupResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, req.Req.GroupScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if cerr := ms.queueGroup.CancelGroup(ctx, tgt.partID, tgt.epoch, req.Req); cerr != nil {
					err = cerr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueCancelGroupResp(QueueCancelGroupResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueBulkCancel:
		req, err := DecodeQueueBulkCancelReq(payload)
		if err != nil {
			b, encErr := EncodeQueueBulkCancelResp(QueueBulkCancelResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.Req.GroupScope, req.Req.GroupScope, int64(len(payload)))
		var ms *mountedShard
		if req.Req.GroupScope != zero16 {
			ms, _, _, err = n.validateQueueV2ShardByGroup(req.Header, req.Req.GroupScope, true)
		} else {
			ms, _, _, err = n.validateQueueV2ShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueBulkCancelResp(QueueBulkCancelResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, req.Req.GroupScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if cerr := ms.queueGroup.BulkCancel(ctx, tgt.partID, tgt.epoch, req.Req); cerr != nil {
					err = cerr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueBulkCancelResp(QueueBulkCancelResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueParkBucket:
		req, err := DecodeQueueParkBucketReq(payload)
		if err != nil {
			b, encErr := EncodeQueueParkBucketResp(QueueParkBucketResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			req.Req.Pointer.Scope.L4,
			int64(len(payload)),
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		ms, _, _, err := n.validateQueueV2ShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueParkBucketResp(QueueParkBucketResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScopeMode(req.Header, ms.queueGroup, req.Req.Pointer.Scope.L4, true)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if perr := ms.queueGroup.ParkBucket(ctx, tgt.partID, tgt.epoch, req.Req); perr != nil {
					err = perr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueParkBucketResp(QueueParkBucketResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueWakeGroup:
		req, err := DecodeQueueWakeGroupReq(payload)
		if err != nil {
			b, encErr := EncodeQueueWakeGroupResp(QueueWakeGroupResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromOptPointer(req.Req.Pointer, req.Req.GroupScope),
			wakeGroupScope(req.Req),
			int64(len(payload)),
		)
		if req.Req.Pointer == nil && req.Req.GroupScope == zero16 {
			out.wireErr = stqueue.ErrInvalidArg
			b, encErr := EncodeQueueWakeGroupResp(QueueWakeGroupResp{Err: EncodeWireError(stqueue.ErrInvalidArg)})
			return msgID, b, out, encErr
		}
		ms, _, termBefore, err := n.validateQueueV2ShardByGroup(req.Header, wakeGroupScope(req.Req), false)
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueWakeGroupResp(QueueWakeGroupResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScopeMode(req.Header, ms.queueGroup, wakeGroupScope(req.Req), req.Req.Pointer != nil)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if werr := ms.queueGroup.WakeGroup(ctx, tgt.partID, tgt.epoch, req.Req); werr != nil {
					err = werr
					break
				}
			}
		}
		if err == nil {
			err = recheckRead(ms, termBefore, err)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueWakeGroupResp(QueueWakeGroupResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueScavenge:
		req, err := DecodeQueueScavengeReq(payload)
		if err != nil {
			b, encErr := EncodeQueueScavengeResp(QueueScavengeResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, zero16, int64(len(payload)))
		ms, _, termBefore, err := n.validateQueueV2ShardDirect(req.Header, false)
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueScavengeResp(QueueScavengeResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetPartitions(req.Header, ms.queueGroup)
		var (
			res        stqueue.ScavengeResp
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				partRes, serr := ms.queueGroup.Scavenge(ctx, tgt.partID, tgt.epoch, req.Req)
				if serr != nil {
					if errors.Is(serr, shard.ErrNeedsCatchup) {
						n.wakeReport()
					}
					err = serr
					break
				}
				res.Requeued += partRes.Requeued
				res.ProvisionalRequeued += partRes.ProvisionalRequeued
				res.ConfirmedRequeued += partRes.ConfirmedRequeued
				res.DroppedCanceled += partRes.DroppedCanceled
				res.ScavengeDropped += partRes.ScavengeDropped
			}
		}
		if err == nil {
			err = recheckRead(ms, termBefore, err)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		if err != nil {
			res = stqueue.ScavengeResp{}
		}
		b, encErr := EncodeQueueScavengeResp(QueueScavengeResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		return msgID, b, out, encErr

	case MsgQueueItemsByGroup:
		req, err := DecodeQueueItemsByGroupReq(payload)
		if err != nil {
			b, encErr := EncodeQueueItemsByGroupResp(QueueItemsByGroupResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.Req.GroupScope, req.Req.GroupID, 0)
		var (
			ms         *mountedShard
			termBefore uint64
		)
		if req.Req.GroupScope != zero16 {
			ms, _, termBefore, err = n.validateQueueV2ShardByGroup(req.Header, req.Req.GroupScope, false)
		} else {
			ms, _, termBefore, err = n.validateQueueV2ShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueItemsByGroupResp(QueueItemsByGroupResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, req.Req.GroupScope)
		res := stqueue.ItemsByGroupResp{GroupID: req.Req.GroupID}
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				partRes, serr := ms.queueGroup.ItemsByGroup(ctx, tgt.partID, tgt.epoch, req.Req.GroupID)
				if serr != nil {
					err = serr
					break
				}
				res.Items = append(res.Items, partRes.Items...)
			}
		}
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			res = stqueue.ItemsByGroupResp{}
		} else {
			res.Items = filterItemsByGroupCursor(res.Items, req.HasAfterCursor, req.AfterItemIDHash)
			res.Items, truncated = truncateItemsByGroup(res.Items, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueItemsByGroupResp(QueueItemsByGroupResp{
			Err:       EncodeWireError(err),
			GroupID:   res.GroupID,
			Items:     res.Items,
			Truncated: truncated,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueStats:
		req, err := DecodeQueueStatsReq(payload)
		if err != nil {
			b, encErr := EncodeQueueStatsResp(QueueStatsResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, zero16, 0)
		ms, _, termBefore, err := n.validateQueueV2ShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueStatsResp(QueueStatsResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetPartitions(req.Header, ms.queueGroup)
		var (
			stats      stqueue.QueueStats
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				ps, serr := ms.queueGroup.Stats(ctx, tgt.partID, tgt.epoch)
				if serr != nil {
					err = serr
					break
				}
				stats.BacklogSize += ps.BacklogSize
				stats.InProgCount += ps.InProgCount
				stats.ReadyPointerCount += ps.ReadyPointerCount
				stats.ParkedPointerCount += ps.ParkedPointerCount
				stats.HotItemCount += ps.HotItemCount
				stats.L0ItemCount += ps.L0ItemCount
				stats.ColdItemCount += ps.ColdItemCount
				stats.PendingFinalizeCount += ps.PendingFinalizeCount
				stats.AllocatedHotChunks += ps.AllocatedHotChunks
				stats.AllocatedHotBytes += ps.AllocatedHotBytes
				stats.CanceledGroups += ps.CanceledGroups
				stats.CanceledItems += ps.CanceledItems
				stats.CanceledPointers += ps.CanceledPointers
				stats.BulkCancelRules += ps.BulkCancelRules
				stats.ScavengeDropped += ps.ScavengeDropped
				if ps.CommittedLSN > stats.CommittedLSN {
					stats.CommittedLSN = ps.CommittedLSN
				}
				if ps.PersistedCommitLSN > stats.PersistedCommitLSN {
					stats.PersistedCommitLSN = ps.PersistedCommitLSN
				}
				if ps.AppliedLSN > stats.AppliedLSN {
					stats.AppliedLSN = ps.AppliedLSN
				}
				if ps.CheckpointLSN > stats.CheckpointLSN {
					stats.CheckpointLSN = ps.CheckpointLSN
				}
			}
			if err == nil {
				stats.OverlayBytes = ms.queueGroup.OverlayBytes()
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			stats = stqueue.QueueStats{}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueStatsResp(QueueStatsResp{
			Err:   EncodeWireError(err),
			Stats: stats,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueGroupSketches:
		req, err := DecodeQueueGroupSketchesReq(payload)
		if err != nil {
			b, encErr := EncodeQueueGroupSketchesResp(QueueGroupSketchesResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.GroupScope, req.GroupScope, 0)
		ms, _, termBefore, err := n.validateQueueV2ShardByGroup(req.Header, req.GroupScope, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueGroupSketchesResp(QueueGroupSketchesResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.GroupScope)
		var (
			snap  stqueue.GroupSketchesSnapshot
			found bool
		)
		if err == nil {
			snap, found, err = ms.queueGroup.GroupSketches(ctx, partID, epoch, req.GroupScope)
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			snap = stqueue.GroupSketchesSnapshot{}
			found = false
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueGroupSketchesResp(QueueGroupSketchesResp{
			Err:      EncodeWireError(err),
			Found:    found,
			Snapshot: snap,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueTelemetrySnapshot:
		req, err := DecodeQueueTelemetrySnapshotReq(payload)
		if err != nil {
			b, encErr := EncodeQueueTelemetrySnapshotResp(QueueTelemetrySnapshotResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, zero16, 0)
		ms, _, termBefore, err := n.validateQueueV2ShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueTelemetrySnapshotResp(QueueTelemetrySnapshotResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetPartitions(req.Header, ms.queueGroup)
		var (
			snap       stqueue.TopKSnapshot
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil && len(targets) > 0 {
			if len(targets) == 1 {
				lastPartID, lastEpoch = targets[0].partID, targets[0].epoch
				snap, err = ms.queueGroup.TelemetrySnapshot(ctx, targets[0].partID, targets[0].epoch, req.NowMS, req.Opts)
			} else {
				snaps := make([]stqueue.TopKSnapshot, 0, len(targets))
				for _, tgt := range targets {
					lastPartID, lastEpoch = tgt.partID, tgt.epoch
					ps, serr := ms.queueGroup.TelemetrySnapshot(ctx, tgt.partID, tgt.epoch, req.NowMS, req.Opts)
					if serr != nil {
						err = serr
						break
					}
					snaps = append(snaps, ps)
				}
				if err == nil {
					snap = queueengine.MergeTopKSnapshots(snaps...)
				}
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			snap = stqueue.TopKSnapshot{}
		} else {
			boundTelemetrySnapshot(&snap, queueBulkResponseMaxBytes(), req.Opts.IncludeLatency)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := encodeQueueTelemetrySnapshotResp(QueueTelemetrySnapshotResp{
			Err:      EncodeWireError(err),
			Snapshot: snap,
		}, req.Opts.IncludeLatency)
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueClientDeathStats:
		req, err := DecodeQueueClientDeathStatsReq(payload)
		if err != nil {
			b, encErr := EncodeQueueClientDeathStatsResp(QueueClientDeathStatsResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, zero16, 0)
		ms, _, termBefore, err := n.validateQueueV2ShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueClientDeathStatsResp(QueueClientDeathStatsResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetPartitions(req.Header, ms.queueGroup)
		var (
			snap       stqueue.ClientDeathSnapshot
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil && len(targets) > 0 {
			if len(targets) == 1 {
				lastPartID, lastEpoch = targets[0].partID, targets[0].epoch
				snap, err = ms.queueGroup.ClientDeathStats(ctx, targets[0].partID, targets[0].epoch)
			} else {
				snaps := make([]stqueue.ClientDeathSnapshot, 0, len(targets))
				for _, tgt := range targets {
					lastPartID, lastEpoch = tgt.partID, tgt.epoch
					ps, serr := ms.queueGroup.ClientDeathStats(ctx, tgt.partID, tgt.epoch)
					if serr != nil {
						err = serr
						break
					}
					snaps = append(snaps, ps)
				}
				if err == nil {
					snap = queueengine.MergeClientDeathSnapshots(snaps...)
				}
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			snap = stqueue.ClientDeathSnapshot{}
		} else {
			boundClientDeathSnapshot(&snap, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueClientDeathStatsResp(QueueClientDeathStatsResp{
			Err:      EncodeWireError(err),
			Snapshot: snap,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueInspectBucket:
		req, err := DecodeQueueInspectBucketReq(payload)
		if err != nil {
			b, encErr := EncodeQueueInspectBucketResp(QueueInspectBucketResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(queueScopeFromPath(req.Pointer.Scope), req.Pointer.Scope.L4, 0)
		out.attributeQueue(req.Pointer.Scope)
		ms, _, termBefore, err := n.validateQueueV2ShardByGroup(req.Header, req.Pointer.Scope.L4, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueInspectBucketResp(QueueInspectBucketResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Pointer.Scope.L4)
		var (
			ins   stqueue.BucketInspection
			found bool
		)
		if err == nil {
			ins, found, err = ms.queueGroup.InspectBucket(ctx, partID, epoch, req.Pointer)
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			ins = stqueue.BucketInspection{}
			found = false
		} else if found {
			boundBucketInspection(&ins, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueInspectBucketResp(QueueInspectBucketResp{
			Err:        EncodeWireError(err),
			Found:      found,
			Inspection: ins,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueInspectItem:
		req, err := DecodeQueueInspectItemReq(payload)
		if err != nil {
			b, encErr := EncodeQueueInspectItemResp(QueueInspectItemResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromOptPointer(req.Req.Pointer, req.Req.GroupScope),
			[16]byte(req.Req.ItemIDHash),
			0,
		)
		ms, _, termBefore, err := n.validateQueueV2ShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueInspectItemResp(QueueInspectItemResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		inspScope := req.Req.GroupScope
		if inspScope == zero16 && req.Req.Pointer != nil {
			inspScope = req.Req.Pointer.Scope.L4
		}
		targets, err := n.resolveQueueGroupTargetsForItemLookup(req.Header, ms.queueGroup, inspScope)
		var (
			ins        stqueue.ItemInspection
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			if len(targets) == 0 {
				err = stqueue.ErrNotFound
			} else {
				found := false
				for _, tgt := range targets {
					lastPartID, lastEpoch = tgt.partID, tgt.epoch
					pi, serr := ms.queueGroup.InspectItem(ctx, tgt.partID, tgt.epoch, req.Req.ItemIDHash)
					if serr == nil {
						ins = pi
						found = true
						break
					}
					if errors.Is(serr, stqueue.ErrNotFound) {
						continue
					}
					err = serr
					break
				}
				if err == nil && !found {
					err = stqueue.ErrNotFound
				}
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			ins = stqueue.ItemInspection{}
		} else if ins.Item.LeaseToken != 0 {
			ins.Item.LeaseToken = wireLeaseTokenFromQueueV2(req.Header.ShardID, ins.Item.LeaseToken)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueInspectItemResp(QueueInspectItemResp{
			Err:        EncodeWireError(err),
			Inspection: ins,
		})
		if err == nil {
			out.attributeQueue(ins.Item.Pointer.Scope)
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueSetScopePriority:
		req, err := DecodeQueueSetScopePriorityReq(payload)
		if err != nil {
			b, encErr := EncodeQueueSetScopePriorityResp(QueueSetScopePriorityResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		prioScope := req.Req.ScopeID
		prioGroup := req.Req.ScopeID
		var routeScope [16]byte
		if req.Req.Level == stqueue.ScopeLevelPointer {
			prioScope = queueScopeFromPath(req.Req.Pointer.Scope)
			prioGroup = req.Req.Pointer.Scope.L4
			routeScope = req.Req.Pointer.Scope.L4
		} else if req.Req.Level == stqueue.ScopeLevelL4 {
			routeScope = req.Req.ScopeID
		}
		out := newQueueOutcome(prioScope, prioGroup, int64(len(payload)))
		var ms *mountedShard
		switch {
		case req.Req.Level == stqueue.ScopeLevelPointer:
			ms, _, _, err = n.validateQueueV2ShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		case req.Req.Level == stqueue.ScopeLevelL4 && req.Req.ScopeID != zero16:
			ms, _, _, err = n.validateQueueV2ShardByGroup(req.Header, req.Req.ScopeID, true)
		default:
			ms, _, _, err = n.validateQueueV2ShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueSetScopePriorityResp(QueueSetScopePriorityResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if serr := ms.queueGroup.SetScopePriority(ctx, tgt.partID, tgt.epoch, req.Req); serr != nil {
					err = serr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueSetScopePriorityResp(QueueSetScopePriorityResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueuePauseScope:
		req, err := DecodeQueuePauseScopeReq(payload)
		if err != nil {
			b, encErr := EncodeQueuePauseScopeResp(QueuePauseScopeResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.Req.ScopeID, req.Req.ScopeID, int64(len(payload)))
		var (
			ms         *mountedShard
			routeScope [16]byte
		)
		if req.Req.Level == stqueue.ScopeLevelL4 && req.Req.ScopeID != zero16 {
			routeScope = req.Req.ScopeID
			ms, _, _, err = n.validateQueueV2ShardByGroup(req.Header, req.Req.ScopeID, true)
		} else {
			ms, _, _, err = n.validateQueueV2ShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueuePauseScopeResp(QueuePauseScopeResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if serr := ms.queueGroup.PauseScope(ctx, tgt.partID, tgt.epoch, req.Req); serr != nil {
					err = serr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueuePauseScopeResp(QueuePauseScopeResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueUnpauseScope:
		req, err := DecodeQueueUnpauseScopeReq(payload)
		if err != nil {
			b, encErr := EncodeQueueUnpauseScopeResp(QueueUnpauseScopeResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.Req.ScopeID, req.Req.ScopeID, int64(len(payload)))
		var (
			ms         *mountedShard
			routeScope [16]byte
		)
		if req.Req.Level == stqueue.ScopeLevelL4 && req.Req.ScopeID != zero16 {
			routeScope = req.Req.ScopeID
			ms, _, _, err = n.validateQueueV2ShardByGroup(req.Header, req.Req.ScopeID, true)
		} else {
			ms, _, _, err = n.validateQueueV2ShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueUnpauseScopeResp(QueueUnpauseScopeResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				if serr := ms.queueGroup.UnpauseScope(ctx, tgt.partID, tgt.epoch, req.Req); serr != nil {
					err = serr
					break
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueUnpauseScopeResp(QueueUnpauseScopeResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueIsScopePaused:
		req, err := DecodeQueueIsScopePausedReq(payload)
		if err != nil {
			b, encErr := EncodeQueueIsScopePausedResp(QueueIsScopePausedResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.ScopeID, req.ScopeID, 0)
		var (
			ms         *mountedShard
			termBefore uint64
			routeScope [16]byte
		)
		if req.Level == stqueue.ScopeLevelL4 && req.ScopeID != zero16 {
			routeScope = req.ScopeID
			ms, _, termBefore, err = n.validateQueueV2ShardByGroup(req.Header, req.ScopeID, false)
		} else {
			ms, _, termBefore, err = n.validateQueueV2ShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueIsScopePausedResp(QueueIsScopePausedResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			paused     bool
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				pp, serr := ms.queueGroup.IsScopePaused(ctx, tgt.partID, tgt.epoch, req.Level, req.ScopeID)
				if serr != nil {
					err = serr
					break
				}
				if pp {
					paused = true
					break
				}
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			paused = false
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueIsScopePausedResp(QueueIsScopePausedResp{
			Err:    EncodeWireError(err),
			Paused: paused,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueGetItem:
		req, err := DecodeQueueGetItemReq(payload)
		if err != nil {
			b, encErr := EncodeQueueGetItemResp(QueueGetItemResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromOptPointer(req.Req.Pointer, req.Req.GroupScope),
			[16]byte(req.Req.ItemIDHash),
			0,
		)
		ms, _, termBefore, err := n.validateQueueV2ShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueGetItemResp(QueueGetItemResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		getScope := req.Req.GroupScope
		if getScope == zero16 && req.Req.Pointer != nil {
			getScope = req.Req.Pointer.Scope.L4
		}
		targets, err := n.resolveQueueGroupTargetsForItemLookup(req.Header, ms.queueGroup, getScope)
		var (
			item       stqueue.StoredItem
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			if len(targets) == 0 {
				err = stqueue.ErrNotFound
			} else {
				found := false
				for _, tgt := range targets {
					lastPartID, lastEpoch = tgt.partID, tgt.epoch
					it, serr := ms.queueGroup.GetItem(ctx, tgt.partID, tgt.epoch, req.Req.ItemIDHash)
					if serr == nil {
						item = it
						found = true
						break
					}
					if errors.Is(serr, stqueue.ErrNotFound) {
						continue
					}
					err = serr
					break
				}
				if err == nil && !found {
					err = stqueue.ErrNotFound
				}
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			item = stqueue.StoredItem{}
		} else if item.LeaseToken != 0 {
			item.LeaseToken = wireLeaseTokenFromQueueV2(req.Header.ShardID, item.LeaseToken)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueGetItemResp(QueueGetItemResp{
			Err:  EncodeWireError(err),
			Item: item,
		})
		if err == nil {
			out.attributeQueue(item.Pointer.Scope)
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueuePeekPointer:
		req, err := DecodeQueuePeekPointerReq(payload)
		if err != nil {
			b, encErr := EncodeQueuePeekPointerResp(QueuePeekPointerResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromPath(req.Req.Pointer.Scope),
			req.Req.Pointer.Scope.L4,
			0,
		)
		out.attributeQueue(req.Req.Pointer.Scope)
		ms, _, termBefore, err := n.validateQueueV2ShardByGroup(req.Header, req.Req.Pointer.Scope.L4, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueuePeekPointerResp(QueuePeekPointerResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Req.Pointer.Scope.L4)
		var items []stqueue.StoredItem
		if err == nil {
			items, err = ms.queueGroup.PeekPointer(ctx, partID, epoch, req.Req)
		}
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			items = nil
		} else {
			for i := range items {
				if items[i].LeaseToken != 0 {
					items[i].LeaseToken = wireLeaseTokenFromQueueV2(req.Header.ShardID, items[i].LeaseToken)
				}
			}
			items, truncated = truncatePeekPointerItems(items, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, encErr := EncodeQueuePeekPointerResp(QueuePeekPointerResp{
			Err:       EncodeWireError(err),
			Items:     items,
			Truncated: truncated,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueScopeStats:
		req, err := DecodeQueueScopeStatsReq(payload)
		if err != nil {
			b, encErr := EncodeQueueScopeStatsResp(QueueScopeStatsResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(queueScopeFromPath(req.Scope), req.Scope.L4, 0)
		out.attributeQueue(req.Scope)
		var (
			ms         *mountedShard
			termBefore uint64
			routeScope [16]byte
		)
		if req.Level == stqueue.ScopeLevelL4 && req.Scope.L4 != zero16 {
			routeScope = req.Scope.L4
			ms, _, termBefore, err = n.validateQueueV2ShardByGroup(req.Header, req.Scope.L4, false)
		} else {
			ms, _, termBefore, err = n.validateQueueV2ShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueScopeStatsResp(QueueScopeStatsResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			stats      stqueue.ScopeStatsResp
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				ps, serr := ms.queueGroup.ScopeStats(ctx, tgt.partID, tgt.epoch, req.Scope, req.Level)
				if serr != nil {
					err = serr
					break
				}
				stats.ReadyCount += ps.ReadyCount
				stats.FutureCount += ps.FutureCount
				stats.InProgCount += ps.InProgCount
				stats.ParkedCount += ps.ParkedCount
				stats.ColdCount += ps.ColdCount
				stats.PointerCount += ps.PointerCount
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			stats = stqueue.ScopeStatsResp{}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueScopeStatsResp(QueueScopeStatsResp{
			Err:   EncodeWireError(err),
			Stats: stats,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueListPointers:
		req, err := DecodeQueueListPointersReq(payload)
		if err != nil {
			b, encErr := EncodeQueueListPointersResp(QueueListPointersResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(queueScopeFromPath(req.Scope), req.Scope.L4, 0)
		out.attributeQueue(req.Scope)
		var (
			ms         *mountedShard
			termBefore uint64
			routeScope [16]byte
		)
		if req.Level == stqueue.ScopeLevelL4 && req.Scope.L4 != zero16 {
			routeScope = req.Scope.L4
			ms, _, termBefore, err = n.validateQueueV2ShardByGroup(req.Header, req.Scope.L4, false)
		} else {
			ms, _, termBefore, err = n.validateQueueV2ShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueListPointersResp(QueueListPointersResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, routeScope)
		var (
			ptrs       []stqueue.PointerSummary
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				pp, serr := ms.queueGroup.ListPointers(ctx, tgt.partID, tgt.epoch, req.Scope, req.Level)
				if serr != nil {
					err = serr
					break
				}
				ptrs = append(ptrs, pp...)
			}
		}
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			ptrs = nil
		} else {
			ptrs = filterListPointersCursor(ptrs, req.HasAfterCursor, req.AfterPointerHash)
			ptrs, truncated = truncateListPointers(ptrs, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueListPointersResp(QueueListPointersResp{
			Err:       EncodeWireError(err),
			Pointers:  ptrs,
			Truncated: truncated,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueReadyPointers:
		req, err := DecodeQueueReadyPointersReq(payload)
		if err != nil {
			b, encErr := EncodeQueueReadyPointersResp(QueueReadyPointersResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(zero16, zero16, 0)
		ms, _, termBefore, err := n.validateQueueV2ShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueReadyPointersResp(QueueReadyPointersResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		targets, err := n.resolveQueueGroupTargetPartitions(req.Header, ms.queueGroup)
		var (
			events     []stqueue.ReadyEvent
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				pe, serr := ms.queueGroup.ReadyPointers(ctx, tgt.partID, tgt.epoch)
				if serr != nil {
					err = serr
					break
				}
				events = append(events, pe...)
			}
		}
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			events = nil
		} else {
			events = filterReadyPointersCursor(events, req.HasAfterCursor, req.AfterPointerHash)
			events, truncated = truncateReadyPointers(events, queueBulkResponseMaxBytes())
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueReadyPointersResp(QueueReadyPointersResp{
			Err:       EncodeWireError(err),
			Events:    events,
			Truncated: truncated,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueMutateItemByID:
		req, err := DecodeQueueMutateItemByIDReq(payload)
		if err != nil {
			b, encErr := EncodeQueueMutateItemByIDResp(QueueMutateItemByIDResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			queueScopeFromOptPointer(req.Req.Pointer, req.Req.GroupScope),
			[16]byte(req.Req.ItemIDHash),
			int64(len(payload)),
		)
		ms, _, _, err := n.validateQueueV2ShardDirect(req.Header, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueMutateItemByIDResp(QueueMutateItemByIDResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		mutScope := req.Req.GroupScope
		if mutScope == zero16 && req.Req.Pointer != nil {
			mutScope = req.Req.Pointer.Scope.L4
		}
		targets, err := n.resolveQueueGroupTargetsForItemLookup(req.Header, ms.queueGroup, mutScope)
		var (
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
		)
		if err == nil {
			if len(targets) == 0 {
				err = stqueue.ErrNotFound
			} else {
				found := false
				for _, tgt := range targets {
					lastPartID, lastEpoch = tgt.partID, tgt.epoch
					merr := ms.queueGroup.MutateItemByID(ctx, tgt.partID, tgt.epoch, req.Req)
					if merr == nil {
						found = true
						break
					}
					if errors.Is(merr, stqueue.ErrNotFound) {
						continue
					}
					err = merr
					break
				}
				if err == nil && !found {
					err = stqueue.ErrNotFound
				}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueMutateItemByIDResp(QueueMutateItemByIDResp{Err: EncodeWireError(err)})
		return msgID, b, out, encErr

	case MsgQueueGetSingleton:
		req, err := DecodeQueueGetSingletonReq(payload)
		if err != nil {
			b, encErr := EncodeQueueGetSingletonResp(QueueGetSingletonResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.ScopeL4, req.KeyHash, 0)
		ms, _, termBefore, err := n.validateQueueV2ShardByGroup(req.Header, req.ScopeL4, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueGetSingletonResp(QueueGetSingletonResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.ScopeL4)
		var (
			gid   [16]byte
			found bool
		)
		if err == nil {
			gid, found, err = ms.queueGroup.GetSingletonRunID(ctx, partID, epoch, req.ScopeL4, req.KeyHash)
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			gid = [16]byte{}
			found = false
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueGetSingletonResp(QueueGetSingletonResp{
			Err:     EncodeWireError(err),
			Found:   found,
			GroupID: gid,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueReleaseSingleton:
		req, err := DecodeQueueReleaseSingletonReq(payload)
		if err != nil {
			b, encErr := EncodeQueueReleaseSingletonResp(QueueReleaseSingletonResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(
			req.Req.ScopeL4,
			queueNonZero16(req.Req.ExpectedGroupID, req.Req.KeyHash),
			int64(len(payload)),
		)
		ms, _, _, err := n.validateQueueV2ShardByGroup(req.Header, req.Req.ScopeL4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueReleaseSingletonResp(QueueReleaseSingletonResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Req.ScopeL4)
		var (
			prevGID  [16]byte
			released bool
		)
		if err == nil {
			prevGID, released, err = ms.queueGroup.ReleaseSingleton(ctx, partID, epoch, req.Req)
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		if err != nil {
			prevGID = [16]byte{}
			released = false
		}
		b, encErr := EncodeQueueReleaseSingletonResp(QueueReleaseSingletonResp{
			Err:         EncodeWireError(err),
			Released:    released,
			PrevGroupID: prevGID,
		})
		return msgID, b, out, encErr

	case MsgQueueInspectRun:
		req, err := DecodeQueueInspectRunReq(payload)
		if err != nil {
			b, encErr := EncodeQueueInspectRunResp(QueueInspectRunResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		out := newQueueOutcome(req.ScopeL4, req.GroupID, 0)
		var (
			ms         *mountedShard
			termBefore uint64
		)
		if req.ScopeL4 != zero16 {
			ms, _, termBefore, err = n.validateQueueV2ShardByGroup(req.Header, req.ScopeL4, false)
		} else {
			ms, _, termBefore, err = n.validateQueueV2ShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueInspectRunResp(QueueInspectRunResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var (
			targets    []queueGroupPartitionTarget
			lastPartID partition.PartitionID
			lastEpoch  partition.OwnershipEpoch
			res        stqueue.InspectRunResp
		)
		err = recheckRead(ms, termBefore, nil)
		if err == nil {
			targets, err = n.resolveQueueGroupTargetsForScope(req.Header, ms.queueGroup, req.ScopeL4)
		}
		if err == nil {
			for _, tgt := range targets {
				lastPartID, lastEpoch = tgt.partID, tgt.epoch
				pr, serr := ms.queueGroup.InspectRun(ctx, tgt.partID, tgt.epoch, req.ScopeL4, req.GroupID)
				if serr != nil {
					if errors.Is(serr, stqueue.ErrRunNotTracked) {
						continue
					}
					err = serr
					break
				}
				res.NormalJobs += pr.NormalJobs
				res.Finalizing = res.Finalizing || pr.Finalizing
				res.Tracked = res.Tracked || pr.Tracked
				res.HasSingleton = res.HasSingleton || pr.HasSingleton
			}
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			res = stqueue.InspectRunResp{}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, lastPartID, lastEpoch, err)
		out.wireErr = err
		b, encErr := EncodeQueueInspectRunResp(QueueInspectRunResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		if err == nil {
			out.readBytes = int64(len(b))
		}
		return msgID, b, out, encErr

	case MsgQueueConfirmLeaseBatch:
		req, err := DecodeQueueConfirmLeaseBatchReq(payload)
		if err != nil {
			b, encErr := EncodeQueueConfirmLeaseBatchResp(QueueConfirmLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		var firstItem [16]byte
		if len(req.Req.Items) > 0 {
			firstItem = [16]byte(req.Req.Items[0].ItemIDHash)
		}
		out := newQueueOutcome(zero16, firstItem, int64(len(payload)))
		effHdr := req.Header
		if effHdr.PartitionID == 0 {
			var singlePID partition.PartitionID
			samePID := true
			for i := range req.Req.Items {
				lt := req.Req.Items[i].LogicalToken
				if !hasLogicalLeaseToken(lt) || !lt.PartitionID.Valid() {
					samePID = false
					break
				}
				if singlePID == 0 {
					singlePID = lt.PartitionID
				} else if singlePID != lt.PartitionID {
					samePID = false
					break
				}
			}
			if samePID && singlePID.Valid() && req.Req.Park == nil {
				effHdr.PartitionID = singlePID
			}
		}
		var (
			ms         *mountedShard
			tbl        *Table
			termBefore uint64
		)
		if req.Req.Park != nil {
			out.attributeQueue(req.Req.Park.Pointer.Scope)
			ms, tbl, termBefore, err = n.validateQueueV2ShardByGroup(effHdr, req.Req.Park.Pointer.Scope.L4, false)
		} else {
			ms, tbl, termBefore, err = n.validateQueueV2ShardDirect(effHdr, false)
		}
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueConfirmLeaseBatchResp(QueueConfirmLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		if len(req.Req.Items) > stqueue.MaxLeaseBatchItems {
			err = stqueue.ErrInvalidArg
			out.wireErr = err
			b, encErr := EncodeQueueConfirmLeaseBatchResp(QueueConfirmLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		v2Items := make([]stqueue.ConfirmLeaseReq, len(req.Req.Items))
		for i := range req.Req.Items {
			v2Items[i] = req.Req.Items[i]
			if hasLogicalLeaseToken(req.Req.Items[i].LogicalToken) {
				v2Items[i].LeaseToken = req.Req.Items[i].LogicalToken.Token
				continue
			}
			tok := req.Req.Items[i].LeaseToken
			if tok != 0 {
				if tokenShard := stqueue.ShardIDFromLeaseToken(tok); tokenShard != req.Header.ShardID {
					var tableVer uint64
					if tbl != nil {
						tableVer = tbl.Version
					}
					err = &WrongShardError{
						ShardID:         req.Header.ShardID,
						ExpectedShardID: tokenShard,
						TableVersion:    tableVer,
						Reason:          "queue lease token shard prefix mismatches header shard",
					}
					out.wireErr = err
					b, encErr := EncodeQueueConfirmLeaseBatchResp(QueueConfirmLeaseBatchResp{Err: EncodeWireError(err)})
					return msgID, b, out, encErr
				}
			}
			v2Items[i].LeaseToken = queueV2TokenFromWire(tok)
		}
		var firstKey stqueue.ItemKey
		var firstRawTok uint64
		for i := range v2Items {
			if v2Items[i].LeaseToken != 0 {
				firstKey = v2Items[i].ItemIDHash
				firstRawTok = v2Items[i].LeaseToken
				break
			}
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForLease(ctx, effHdr, ms.queueGroup, firstKey, firstRawTok)
		var res stqueue.ConfirmLeaseBatchResp
		if err == nil {
			if effHdr.PartitionID == 0 && (len(v2Items) > 1 || req.Req.Park != nil) {
				// Group items by their owning partition so batches spanning
				// multiple partitions hosted by this QueueGroup confirm cleanly.
				type partBatch struct {
					partID  partition.PartitionID
					epoch   partition.OwnershipEpoch
					indices []int
					items   []stqueue.ConfirmLeaseReq
					park    *stqueue.ConfirmLeasePark
				}
				byPart := make(map[partition.PartitionID]*partBatch, 2)
				var order []partition.PartitionID
				for i := range v2Items {
					var (
						pid partition.PartitionID
						ep  partition.OwnershipEpoch
					)
					if hasLogicalLeaseToken(v2Items[i].LogicalToken) && v2Items[i].LogicalToken.PartitionID.Valid() {
						pid = v2Items[i].LogicalToken.PartitionID
						ep = n.resolveQueueGroupPartitionEpoch(effHdr, ms.queueGroup, pid, 0)
					} else if rpid, rep, ok := ms.queueGroup.ResolvePartitionForLease(ctx, v2Items[i].ItemIDHash, v2Items[i].LeaseToken); ok {
						pid = rpid
						ep = n.resolveQueueGroupPartitionEpoch(effHdr, ms.queueGroup, pid, rep)
					} else {
						pid, ep = partID, epoch
					}
					pb := byPart[pid]
					if pb == nil {
						pb = &partBatch{partID: pid, epoch: ep}
						byPart[pid] = pb
						order = append(order, pid)
					}
					pb.indices = append(pb.indices, i)
					pb.items = append(pb.items, v2Items[i])
				}
				if req.Req.Park != nil {
					parkPID, parkEp, parkErr := n.resolveQueueGroupPartitionForScope(req.Header, ms.queueGroup, req.Req.Park.Pointer.Scope.L4)
					if parkErr != nil {
						err = parkErr
					} else {
						pb := byPart[parkPID]
						if pb == nil {
							pb = &partBatch{partID: parkPID, epoch: parkEp}
							byPart[parkPID] = pb
							order = append(order, parkPID)
						}
						pb.park = req.Req.Park
					}
				}
				if err == nil && len(order) == 1 {
					pb := byPart[order[0]]
					partID, epoch = pb.partID, pb.epoch
					v2Req := req.Req
					v2Req.Items = pb.items
					v2Req.Park = pb.park
					res, err = ms.queueGroup.ConfirmLeaseBatch(ctx, partID, epoch, v2Req)
				} else if err == nil {
					type partOutcome struct {
						res stqueue.ConfirmLeaseBatchResp
						err error
					}
					outcomes := make([]partOutcome, len(order))
					var wg sync.WaitGroup
					wg.Add(len(order))
					for bi, pid := range order {
						pb := byPart[pid]
						go func(idx int, b *partBatch) {
							defer wg.Done()
							subRes, subErr := ms.queueGroup.ConfirmLeaseBatch(ctx, b.partID, b.epoch, stqueue.ConfirmLeaseBatchReq{
								Items: b.items,
								Park:  b.park,
							})
							outcomes[idx] = partOutcome{res: subRes, err: subErr}
						}(bi, pb)
					}
					wg.Wait()

					anyCommitted := false
					for bi := range outcomes {
						if outcomes[bi].err == nil {
							anyCommitted = true
							break
						}
					}
					if !anyCommitted {
						errs := make([]error, len(outcomes))
						for bi := range outcomes {
							errs[bi] = outcomes[bi].err
						}
						failed := batchFailureIndex(errs)
						pb := byPart[order[failed]]
						partID, epoch = pb.partID, pb.epoch
						err = errs[failed]
						res = stqueue.ConfirmLeaseBatchResp{}
					} else {
						res.Results = make([]stqueue.ConfirmLeaseItemResult, len(v2Items))
						for bi, pid := range order {
							pb := byPart[pid]
							if outcomes[bi].err != nil {
								mappedSubErr := n.mapQueueGroupRPCErr(req.Header.ShardID, pb.partID, pb.epoch, outcomes[bi].err)
								for _, origIdx := range pb.indices {
									res.Results[origIdx] = stqueue.ConfirmLeaseItemResult{Err: mappedSubErr}
								}
								continue
							}
							subRes := outcomes[bi].res
							for j, origIdx := range pb.indices {
								if j < len(subRes.Results) {
									res.Results[origIdx] = subRes.Results[j]
								}
							}
						}
					}
				}
			} else {
				v2Req := req.Req
				v2Req.Items = v2Items
				res, err = ms.queueGroup.ConfirmLeaseBatch(ctx, partID, epoch, v2Req)
			}
		}
		if err == nil {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				err = rErr
				res = stqueue.ConfirmLeaseBatchResp{}
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		wireResp := QueueConfirmLeaseBatchResp{
			Err: EncodeWireError(err),
		}
		if err == nil && len(res.Results) > 0 {
			wireResp.Results = make([]QueueConfirmLeaseBatchItemResp, len(res.Results))
			for i := range res.Results {
				wireResp.Results[i] = QueueConfirmLeaseBatchItemResp{
					Err:              EncodeWireError(res.Results[i].Err),
					LeaseExpiresAtMS: res.Results[i].LeaseExpiresAtMS,
				}
			}
		}
		b, bp, encErr := encodeQueueConfirmLeaseBatchRespMaybePooled(poolResp, wireResp)
		out.respBP = bp
		return msgID, b, out, encErr

	case MsgQueueAckLeaseBatch:
		req, err := DecodeQueueAckLeaseBatchReq(payload)
		if err != nil {
			b, encErr := EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, queueDecodeErrOutcome(err), encErr
		}
		var firstItem [16]byte
		if len(req.Req.Items) > 0 {
			firstItem = [16]byte(req.Req.Items[0].ItemIDHash)
		}
		out := newQueueOutcome(zero16, firstItem, int64(len(payload)))
		effHdr := req.Header
		if effHdr.PartitionID == 0 {
			var singlePID partition.PartitionID
			samePID := true
			for i := range req.Req.Items {
				lt := req.Req.Items[i].LogicalToken
				if !hasLogicalLeaseToken(lt) || !lt.PartitionID.Valid() {
					samePID = false
					break
				}
				if singlePID == 0 {
					singlePID = lt.PartitionID
				} else if singlePID != lt.PartitionID {
					samePID = false
					break
				}
			}
			if samePID && singlePID.Valid() {
				effHdr.PartitionID = singlePID
			}
		}
		ms, tbl, _, err := n.validateQueueV2ShardDirect(effHdr, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		if len(req.Req.Items) > stqueue.MaxLeaseBatchItems {
			err = stqueue.ErrInvalidArg
			out.wireErr = err
			b, encErr := EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		v2Items := make([]stqueue.AckLeaseReq, len(req.Req.Items))
		for i := range req.Req.Items {
			v2Items[i] = req.Req.Items[i]
			if hasLogicalLeaseToken(req.Req.Items[i].LogicalToken) {
				v2Items[i].LeaseToken = req.Req.Items[i].LogicalToken.Token
				continue
			}
			tok := req.Req.Items[i].LeaseToken
			if tok != 0 {
				if tokenShard := stqueue.ShardIDFromLeaseToken(tok); tokenShard != req.Header.ShardID {
					var tableVer uint64
					if tbl != nil {
						tableVer = tbl.Version
					}
					err = &WrongShardError{
						ShardID:         req.Header.ShardID,
						ExpectedShardID: tokenShard,
						TableVersion:    tableVer,
						Reason:          "queue lease token shard prefix mismatches header shard",
					}
					out.wireErr = err
					b, encErr := EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{Err: EncodeWireError(err)})
					return msgID, b, out, encErr
				}
			}
			v2Items[i].LeaseToken = queueV2TokenFromWire(tok)
		}
		var firstKey stqueue.ItemKey
		var firstRawTok uint64
		for i := range v2Items {
			if v2Items[i].LeaseToken != 0 {
				firstKey = v2Items[i].ItemIDHash
				firstRawTok = v2Items[i].LeaseToken
				break
			}
		}
		partID, epoch, err := n.resolveQueueGroupPartitionForLease(ctx, effHdr, ms.queueGroup, firstKey, firstRawTok)
		var res stqueue.AckLeaseBatchResp
		if err == nil {
			if effHdr.PartitionID == 0 && len(v2Items) > 1 {
				type partBatch struct {
					partID  partition.PartitionID
					epoch   partition.OwnershipEpoch
					indices []int
					items   []stqueue.AckLeaseReq
				}
				byPart := make(map[partition.PartitionID]*partBatch, 2)
				var order []partition.PartitionID
				for i := range v2Items {
					var (
						pid partition.PartitionID
						ep  partition.OwnershipEpoch
					)
					if hasLogicalLeaseToken(v2Items[i].LogicalToken) && v2Items[i].LogicalToken.PartitionID.Valid() {
						pid = v2Items[i].LogicalToken.PartitionID
						ep = n.resolveQueueGroupPartitionEpoch(effHdr, ms.queueGroup, pid, 0)
					} else if rpid, rep, ok := ms.queueGroup.ResolvePartitionForLease(ctx, v2Items[i].ItemIDHash, v2Items[i].LeaseToken); ok {
						pid = rpid
						ep = n.resolveQueueGroupPartitionEpoch(effHdr, ms.queueGroup, pid, rep)
					} else {
						pid, ep = partID, epoch
					}
					pb := byPart[pid]
					if pb == nil {
						pb = &partBatch{partID: pid, epoch: ep}
						byPart[pid] = pb
						order = append(order, pid)
					}
					pb.indices = append(pb.indices, i)
					pb.items = append(pb.items, v2Items[i])
				}
				if len(order) == 1 {
					pb := byPart[order[0]]
					partID, epoch = pb.partID, pb.epoch
					v2Req := req.Req
					v2Req.Items = pb.items
					res, err = ms.queueGroup.AckLeaseBatch(ctx, partID, epoch, v2Req)
				} else {
					type partOutcome struct {
						res stqueue.AckLeaseBatchResp
						err error
					}
					outcomes := make([]partOutcome, len(order))
					var wg sync.WaitGroup
					wg.Add(len(order))
					for bi, pid := range order {
						pb := byPart[pid]
						go func(idx int, b *partBatch) {
							defer wg.Done()
							subRes, subErr := ms.queueGroup.AckLeaseBatch(ctx, b.partID, b.epoch, stqueue.AckLeaseBatchReq{Items: b.items})
							outcomes[idx] = partOutcome{res: subRes, err: subErr}
						}(bi, pb)
					}
					wg.Wait()

					anyCommitted := false
					for bi := range outcomes {
						if outcomes[bi].err == nil {
							anyCommitted = true
							break
						}
					}
					if !anyCommitted {
						errs := make([]error, len(outcomes))
						for bi := range outcomes {
							errs[bi] = outcomes[bi].err
						}
						failed := batchFailureIndex(errs)
						pb := byPart[order[failed]]
						partID, epoch = pb.partID, pb.epoch
						err = errs[failed]
						res = stqueue.AckLeaseBatchResp{}
					} else {
						res.Results = make([]stqueue.AckLeaseItemResult, len(v2Items))
						for bi, pid := range order {
							pb := byPart[pid]
							if outcomes[bi].err != nil {
								mappedSubErr := n.mapQueueGroupRPCErr(req.Header.ShardID, pb.partID, pb.epoch, outcomes[bi].err)
								for _, origIdx := range pb.indices {
									res.Results[origIdx] = stqueue.AckLeaseItemResult{Err: mappedSubErr}
								}
								continue
							}
							subRes := outcomes[bi].res
							for j, origIdx := range pb.indices {
								if j < len(subRes.Results) {
									res.Results[origIdx] = subRes.Results[j]
								}
							}
						}
					}
				}
			} else {
				v2Req := req.Req
				v2Req.Items = v2Items
				res, err = ms.queueGroup.AckLeaseBatch(ctx, partID, epoch, v2Req)
			}
		}
		err = n.mapQueueGroupRPCErr(req.Header.ShardID, partID, epoch, err)
		out.wireErr = err
		wireResp := QueueAckLeaseBatchResp{
			Err: EncodeWireError(err),
		}
		if err == nil && len(res.Results) > 0 {
			wireResp.Results = make([]QueueAckLeaseBatchItemResp, len(res.Results))
			for i := range res.Results {
				wireResp.Results[i] = QueueAckLeaseBatchItemResp{
					Err: EncodeWireError(res.Results[i].Err),
				}
			}
		}
		b, bp, encErr := encodeQueueAckLeaseBatchRespMaybePooled(poolResp, wireResp)
		out.respBP = bp
		return msgID, b, out, encErr

	default:
		err := fmt.Errorf("%w: unsupported queue client msgID %d", ErrInvalidMessage, msgID)
		return msgID, EncodeErrorResp(err), queueDecodeErrOutcome(err), nil
	}
}
