package cluster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const (
	// DefaultQueueColdIndexMemTableBytes sizes each ClassQueue Pebble pool DB's
	// cold-index write buffer (4 MiB; Pebble reserves 2x per DB in the shared
	// KVCacheBytes pool for active + recycled memtables).
	DefaultQueueColdIndexMemTableBytes int = int(pebblepool.DefaultQueueMemTableBytes)
	// MinQueueColdIndexMemTableBytes floors explicit cold-index memtables at
	// 1 MiB to prevent degenerate tiny L0 SST storms.
	MinQueueColdIndexMemTableBytes int64 = 1 << 20
	// MaxQueueColdIndexMemTableBytes caps explicit cold-index memtables just
	// below Pebble's 4 GiB uint32 memtable limit.
	MaxQueueColdIndexMemTableBytes int64 = (4 << 30) - 1
	// DefaultQueueOverlayBytes caps uncommitted in-flight WAL overlay memory per
	// queue shard (64 MiB) before primary writes reject with ErrOverlayFull;
	// cluster node memory planning scales this dynamically from NodeStagingBudgetBytes.
	DefaultQueueOverlayBytes int64 = defaultQueueGroupOverlayBytes
	// DefaultQueueLeaderInterval sets how often primary shards run cold
	// promotion, lease scavenging, and ReadyHub deferral passes (50ms).
	DefaultQueueLeaderInterval = 50 * time.Millisecond
	// DefaultQueueMaintInterval sets how often all replicas run cold-storage
	// maintenance (SST flush, coldlog GC/relocation, and CRC scrub) (1s).
	DefaultQueueMaintInterval = 1 * time.Second
	// DefaultClaimWorkLimit caps concurrent parked ClaimWork long-poll RPCs
	// node-wide (2048).
	DefaultClaimWorkLimit = 2048

	// DefaultQueueDirectColdLeadMS is the default far-future scheduling lead
	// time (60s) above which Queue routes newly enqueued items directly into
	// cold storage with zero hot arena bytes allocated.
	DefaultQueueDirectColdLeadMS int64 = 60_000
	// DefaultQueueMaxSegmentsPerSST is the default sealed coldlog segment fan-in
	// threshold triggering a coldstore SST flush.
	DefaultQueueMaxSegmentsPerSST int = 64
	// DefaultQueueMaxSSTDueSpanMS is the default due-timestamp span (30s)
	// triggering a coldstore SST flush.
	DefaultQueueMaxSSTDueSpanMS int64 = 30_000
	// DefaultQueueColdLogSegmentBytes is the default target size for sealed
	// Queue coldlog segments (4 MiB).
	DefaultQueueColdLogSegmentBytes int64 = 4 << 20
	// DefaultQueueColdLogSealIdleAge is the default idle age before periodic
	// maintenance seals an active non-empty coldlog segment (30s).
	DefaultQueueColdLogSealIdleAge = 30 * time.Second
	// DefaultQueueReadPoolMaxBytes is the default node-wide read-buffer credit
	// cap shared across all mounted Queue partitions (64 MiB).
	DefaultQueueReadPoolMaxBytes int64 = 64 << 20
	// DefaultQueueReadPoolMaxTenantBytes is the default per-tenant read-buffer
	// credit cap inside the shared Queue ReadBufferPool (16 MiB).
	DefaultQueueReadPoolMaxTenantBytes int64 = 16 << 20
	// DefaultQueueNodeArenaBudgetBytes is the bounded default node-wide Queue
	// ElasticArenaBudget (256 MiB) used when a Node is opened directly without
	// clusterfx memory planning or explicit arena sizing.
	DefaultQueueNodeArenaBudgetBytes int64 = 256 << 20
	// DefaultQueueColdLogMaxOpenFDs is the default node-wide open file descriptor
	// limit shared across all mounted Queue coldlog stores.
	DefaultQueueColdLogMaxOpenFDs = 256
	// DefaultQueueSpillPoolNodeMaxBytes is the default node-wide coldstore spill
	// pool byte cap shared across all mounted Queue partitions (64 MiB).
	DefaultQueueSpillPoolNodeMaxBytes int64 = 64 << 20
	maxAutoQueueSpillPoolNodeBytes    int64 = 256 << 20
	// queueReplicaDigestIntervalMS is the minimum per-partition interval (10s)
	// between periodic OpReplicaDigest emissions on active primary partitions.
	queueReplicaDigestIntervalMS int64 = 10_000

	// queueLoopConcurrency bounds parallel shard ticks in the node's leader and
	// maintenance loops (8) to utilize multiple cores without starving RPCs.
	queueLoopConcurrency       = 8
	queueLeaderShardTimeout    = 2 * time.Second
	queueMaintShardTimeout     = 10 * time.Second
	maxQueueUnparkPerShardPass = 4096
)

// ValidateQueueColdIndexMemTableBytes verifies that memTableBytes is either 0
// (use default) or within [MinQueueColdIndexMemTableBytes, MaxQueueColdIndexMemTableBytes].
func ValidateQueueColdIndexMemTableBytes(memTableBytes int) error {
	if memTableBytes == 0 {
		return nil
	}
	v := int64(memTableBytes)
	if v < MinQueueColdIndexMemTableBytes || v > MaxQueueColdIndexMemTableBytes {
		return fmt.Errorf("cluster: QueueColdIndexMemTableBytes must be 0 or in [%d, %d] (got %d): %w",
			MinQueueColdIndexMemTableBytes, MaxQueueColdIndexMemTableBytes, memTableBytes, statestore.ErrInvalidArg)
	}
	return nil
}

// ValidateQueueConfig validates all Queue configuration fields on NodeConfig.
func (c NodeConfig) ValidateQueueConfig() error {
	return c.validateQueueConfig()
}

func (c NodeConfig) validateQueueConfig() error {
	if err := ValidateQueueColdIndexMemTableBytes(c.QueueColdIndexMemTableBytes); err != nil {
		return err
	}
	if c.QueueOverlayBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueOverlayBytes must be >= 0 (got %d): %w", c.QueueOverlayBytes, statestore.ErrInvalidArg)
	}
	if c.QueueOverlayPressureBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueOverlayPressureBytes must be >= 0 (got %d): %w", c.QueueOverlayPressureBytes, statestore.ErrInvalidArg)
	}
	if c.QueueLeaderInterval < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueLeaderInterval must be >= 0 (got %v): %w", c.QueueLeaderInterval, statestore.ErrInvalidArg)
	}
	if c.QueueMaintInterval < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueMaintInterval must be >= 0 (got %v): %w", c.QueueMaintInterval, statestore.ErrInvalidArg)
	}
	if c.ClaimWorkLimit < 0 {
		return fmt.Errorf("cluster: NodeConfig.ClaimWorkLimit must be >= 0 (got %d): %w", c.ClaimWorkLimit, statestore.ErrInvalidArg)
	}
	if c.QueueReadyHubMaxEntries < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueReadyHubMaxEntries must be >= 0 (got %d): %w", c.QueueReadyHubMaxEntries, statestore.ErrInvalidArg)
	}
	if c.QueueReadyHubMaxEntriesPerScope < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueReadyHubMaxEntriesPerScope must be >= 0 (got %d): %w", c.QueueReadyHubMaxEntriesPerScope, statestore.ErrInvalidArg)
	}
	if c.QueueReadyHubMaxEntriesPerL1 < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueReadyHubMaxEntriesPerL1 must be >= 0 (got %d): %w", c.QueueReadyHubMaxEntriesPerL1, statestore.ErrInvalidArg)
	}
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

func (c NodeConfig) withQueueDefaults() NodeConfig {
	if c.QueueColdIndexMemTableBytes == 0 {
		c.QueueColdIndexMemTableBytes = DefaultQueueColdIndexMemTableBytes
	}
	if c.QueueOverlayBytes == 0 {
		c.QueueOverlayBytes = DefaultQueueOverlayBytes
	}
	if c.QueueOverlayPressureBytes == 0 {
		c.QueueOverlayPressureBytes = c.QueueOverlayBytes / 2
	}
	if c.QueueLeaderInterval == 0 {
		c.QueueLeaderInterval = DefaultQueueLeaderInterval
	}
	if c.QueueMaintInterval == 0 {
		c.QueueMaintInterval = DefaultQueueMaintInterval
	}
	if c.ClaimWorkLimit == 0 {
		c.ClaimWorkLimit = DefaultClaimWorkLimit
	}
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

// ClaimWorkActive returns the number of ClaimWork long-poll RPCs currently
// admitted on this node.
func (n *Node) ClaimWorkActive() int64 {
	return n.claimWorkActive.Load()
}

// ClaimWorkLimitRejected returns the total number of ClaimWork RPCs rejected
// because the node-wide ClaimWorkLimit was reached.
func (n *Node) ClaimWorkLimitRejected() uint64 {
	return n.claimWorkRejected.Load()
}

func (n *Node) usesPebbleQueue() bool {
	return !n.cfg.QueueUseMemColdIndex && (n.cfg.DataDir != "" || n.cfg.QueuePebbleFS != nil)
}

func (n *Node) validatePebbleQueueShardMount(sr ShardRow, targetKVCount, targetQueueCount int) error {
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
		return fmt.Errorf("cluster: mount queue shard %d: %w", sr.ShardID, err)
	}
	return nil
}

func (n *Node) mountQueueShard(sr ShardRow, coldFS sys.FileStore, ms *mountedShard, repCfg *ReplicaConfig, skipBudgetCheck bool) error {
	return n.mountQueueGroup(sr, coldFS, ms, repCfg, skipBudgetCheck)
}

func isIgnorableQueueLoopErr(err error) bool {
	if err == nil {
		return true
	}
	if _, ok := shard.IsOverload(err); ok && shard.Classify(err) != shard.ClassFatalStorage {
		return true
	}
	return errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, stqueue.ErrFenced) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, queueengine.ErrNotPrimary) ||
		errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, stqueue.ErrClosed) ||
		errors.Is(err, ErrNeedCatchup) ||
		errors.Is(err, stqueue.ErrNeedCatchup) ||
		errors.Is(err, engine.ErrMutationOutcomeUnknown) ||
		errors.Is(err, stqueue.ErrMutationOutcomeUnknown) ||
		errors.Is(err, stqueue.ErrArenaFull) ||
		errors.Is(err, stqueue.ErrOverlayFull) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

// queueLeaderLoop revisits active primary shards so delayed jobs and expired
// leases can become ready without another write.
func (n *Node) queueLeaderLoop(ctx context.Context) {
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
		timer = n.clock.AfterFunc(n.cfg.QueueLeaderInterval, func() {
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

	for {
		select {
		case <-ctx.Done():
			return
		case <-tickCh:
			n.runQueueLeaderPass(ctx)
			scheduleNext()
		}
	}
}

func (n *Node) takeDirtyQueueShards(ds *shard.DirtySet) []*mountedShard {
	if !n.dirtyTrackingEnabled {
		n.mu.RLock()
		if n.closed {
			n.mu.RUnlock()
			return nil
		}
		shards := make([]*mountedShard, 0, len(n.replicas))
		for _, ms := range n.replicas {
			if ms.queueGroup != nil {
				shards = append(shards, ms)
			}
		}
		n.mu.RUnlock()
		return shards
	}
	n.fanoutRuntimeDirty()
	ids := ds.TakeDirty(nil)
	if len(ids) == 0 {
		return nil
	}
	n.mu.RLock()
	if n.closed {
		n.mu.RUnlock()
		return nil
	}
	shards := make([]*mountedShard, 0, len(ids))
	for _, id := range ids {
		if ms := n.replicas[id]; ms != nil && ms.queueGroup != nil {
			shards = append(shards, ms)
		}
	}
	n.mu.RUnlock()
	return shards
}

func (n *Node) runQueueLeaderPass(ctx context.Context) {
	shards := n.takeDirtyQueueShards(&n.queueLeaderDirty)
	if len(shards) == 0 {
		return
	}
	sem := make(chan struct{}, min(queueLoopConcurrency, len(shards)))
	var wg sync.WaitGroup
	for _, ms := range shards {
		if ctx.Err() != nil {
			n.queueLeaderDirty.MarkDirty(ms.shardID)
			continue
		}
		wg.Add(1)
		go func(ms *mountedShard) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				n.queueLeaderDirty.MarkDirty(ms.shardID)
				return
			}
			n.runQueueGroupLeaderTick(ctx, ms)
		}(ms)
	}
	wg.Wait()
}

// queueMaintLoop cleans up cold storage on primaries and followers. Active
// snapshots still need the files protected by MinActiveSnapLSN.
func (n *Node) queueMaintLoop(ctx context.Context) {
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
		timer = n.clock.AfterFunc(n.cfg.QueueMaintInterval, func() {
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

	for {
		select {
		case <-ctx.Done():
			return
		case <-tickCh:
			n.runQueueMaintPass(ctx)
			scheduleNext()
		}
	}
}

func (n *Node) runQueueMaintPass(ctx context.Context) {
	n.evictExpiredPartMigrationSessions()
	defer n.maybeRunDormantQueueScrubPass(ctx)
	shards := n.takeDirtyQueueShards(&n.queueMaintDirty)
	if len(shards) == 0 {
		return
	}
	sem := make(chan struct{}, min(queueLoopConcurrency, len(shards)))
	var wg sync.WaitGroup
	for _, ms := range shards {
		if ctx.Err() != nil {
			n.queueMaintDirty.MarkDirty(ms.shardID)
			continue
		}
		if ms.queueGroup == nil || ms.queueGroup.NeedsCatchup() {
			continue
		}
		if uerr := ms.queueGroup.UnhealthyError(); uerr != nil && !isRecoverableSpacePressureErr(uerr) {
			continue
		}
		wg.Add(1)
		go func(ms *mountedShard) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				n.queueMaintDirty.MarkDirty(ms.shardID)
				return
			}
			n.runQueueGroupMaintTick(ctx, ms)
		}(ms)
	}
	wg.Wait()
}

// maybeRunDormantQueueScrubPass periodically wakes mounted Queue shards with
// sealed coldlog segments on a coarse interval so dormant primaries and
// followers still get CRC-scrubbed while keeping idle 2s maintenance ticks O(1).
func (n *Node) maybeRunDormantQueueScrubPass(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := int64(n.clock.MonoNow())
	last := n.lastQueueScrubCheckMono.Load()
	if now-last < int64(defaultQueueColdScrubInterval) {
		return
	}
	if !n.lastQueueScrubCheckMono.CompareAndSwap(last, now) {
		return
	}
	snap := n.replicasSnap.Load()
	if snap == nil || len(*snap) == 0 {
		return
	}
	var dormant []*mountedShard
	for _, ms := range *snap {
		if ms == nil || ms.queueGroup == nil {
			continue
		}
		if ms.queueGroup.NeedsCatchup() {
			continue
		}
		if uerr := ms.queueGroup.UnhealthyError(); uerr != nil && !isRecoverableSpacePressureErr(uerr) {
			continue
		}
		if ms.queueGroup.HasSealedColdSegments() {
			dormant = append(dormant, ms)
		}
	}
	if len(dormant) == 0 {
		return
	}
	sem := make(chan struct{}, min(queueLoopConcurrency, len(dormant)))
	var wg sync.WaitGroup
	for _, ms := range dormant {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(ms *mountedShard) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			shardCtx, cancel := context.WithTimeout(ctx, queueMaintShardTimeout)
			defer cancel()
			if _, serr := ms.queueGroup.MaybeScrubColdSegments(shardCtx); serr != nil && !isIgnorableQueueLoopErr(serr) {
				n.log().Warn("cluster: queue dormant ScrubColdSegments failed",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"err", serr,
				)
			}
		}(ms)
	}
	wg.Wait()
}

// QueueGroup returns the mounted *QueueGroup for a Queue replication group
// (shardID), or nil if not hosted here.
func (n *Node) QueueGroup(shardID uint32) *QueueGroup {
	ms := n.mountedShardFast(shardID)
	if ms == nil {
		return nil
	}
	return ms.queueGroup
}

// QueueArenaBudget returns the node-wide Queue ElasticArenaBudget, or nil
// if no QueueGroup has mounted on this node yet.
func (n *Node) QueueArenaBudget() *queueengine.ElasticArenaBudget {
	n.mu.RLock()
	b := n.queueArenaBudget
	n.mu.RUnlock()
	return b
}

// QueueReadBufferPool returns the node-wide Queue coldlog.ReadBufferPool,
// or nil if no QueueGroup has mounted on this node yet.
func (n *Node) QueueReadBufferPool() *coldlog.ReadBufferPool {
	n.mu.RLock()
	rp := n.queueReadBufPool
	n.mu.RUnlock()
	return rp
}

// QueueColdIOPool returns the node-wide shared Queue coldlog IOPool, or nil
// if no QueueGroup has mounted on this node yet.
func (n *Node) QueueColdIOPool() *sys.IOPool {
	n.mu.RLock()
	p := n.queueColdIOPool
	n.mu.RUnlock()
	return p
}

// QueueColdFDCache returns the node-wide bounded coldlog.SharedFDCache shared
// across all mounted Queue partitions, or nil before the first QueueGroup mount.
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
	arenaBudget   *queueengine.ElasticArenaBudget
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
// node's Pebble cache. Once n.queuePool is open all NumDBs() DBs are live
// regardless of how many QueueGroups are mounted, and before ensureQueuePool()
// runs, mounting any QueueGroup opens the configured pool (QueuePebblePoolDBs,
// or pebblepool.DefaultQueueNumDBs when unset).
func (n *Node) effectiveQueuePoolDBCount(queueShardCount int) int {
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

func (n *Node) resolvedQueueArenaBudgetBytes() int64 {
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
	return DefaultQueueNodeArenaBudgetBytes
}

func (n *Node) resolvedQueueSpillPoolBudgetBytes() int64 {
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

// ensureQueuePool lazily opens the node-wide Queue pebblepool (ClassQueue)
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
		createdBudget      *queueengine.ElasticArenaBudget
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
		createdBudget = queueengine.NewElasticArenaBudget(queueengine.ArenaBudgetConfig{
			TotalBytes: n.resolvedQueueArenaBudgetBytes(),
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
		spillMax = n.resolvedQueueSpillPoolBudgetBytes()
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

// prefixFileStore namespaces one partition's coldlog/checkpoint files inside a
// shared sys.FileStore (such as ShardFSFactory's coldFS in sim crash tests) so
// QueueGroup partitions survive Node restarts and SimFS power-loss crashes
// without colliding with install.inprogress.
type prefixFileStore struct {
	base   sys.FileStore
	prefix string
}

func (p *prefixFileStore) Open(name string) (sys.File, error) {
	return p.base.Open(p.prefix + name)
}

func (p *prefixFileStore) Remove(name string) error {
	return p.base.Remove(p.prefix + name)
}

func (p *prefixFileStore) Rename(oldName, newName string) error {
	return p.base.Rename(p.prefix+oldName, p.prefix+newName)
}

func (p *prefixFileStore) List() ([]string, error) {
	names, err := p.base.List()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if rest, ok := strings.CutPrefix(n, p.prefix); ok {
			out = append(out, rest)
		}
	}
	return out, nil
}

func (p *prefixFileStore) SyncDir() error {
	return p.base.SyncDir()
}

func newPrefixColdLogFSFactory(base sys.FileStore) (func(partition.PartitionID) (sys.FileStore, error), func(partition.PartitionID) error) {
	openFn := func(partID partition.PartitionID) (sys.FileStore, error) {
		return &prefixFileStore{
			base:   base,
			prefix: fmt.Sprintf("cl_p%d__", partID),
		}, nil
	}
	removeFn := func(partID partition.PartitionID) error {
		pfs := &prefixFileStore{
			base:   base,
			prefix: fmt.Sprintf("cl_p%d__", partID),
		}
		names, err := pfs.List()
		if err != nil {
			return err
		}
		for _, name := range names {
			if rmErr := pfs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return rmErr
			}
		}
		return pfs.SyncDir()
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
	} else if coldFS != nil {
		coldLogFSFactory, coldLogRemoveFS = newPrefixColdLogFSFactory(coldFS)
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
		InitialRole:                    queueengine.RoleFollower,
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
		OnMigrationSessionActivity:     func() { n.partMigDirty.MarkDirty(sid) },
		OnLifecycleChange: func() {
			if n.queueWakeHub != nil {
				n.queueWakeHub.NotifyTopologyChange(sid)
			}
		},
		OnParkExpiredLag: func(lagMS int64) {
			metrics.RecordIntHistogramMetric(context.Background(), lagMS, metrics.HistogramOpt{
				PkgName:     "statestore",
				MetricName:  "statestore_queue_park_expiry_lag_ms",
				Description: "Lag in milliseconds between a pointer park deadline and applied conditional unpark",
			})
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
		if qg.meta.ReclaimedBelowFor(defaultID) <= initEpoch {
			qg.meta.RecordCPKnownEpoch(defaultID, initEpoch)
			qg.meta.RecordCPActivatedEpoch(defaultID, initEpoch)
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
	trig := n.triggerRotateProbeFn(sid)
	ms.queueRotateTrigger = trig
	qg.SetRotateProbeTrigger(trig)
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

// --- Queue Leader & Maintenance Ticks ---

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

	if qg.Role() != queueengine.RolePrimary {
		qg.OnBecamePrimary()
	}

	nowMS := n.clock.NowMS()
	hadErr := false
	hasPendingDigest := false
	unparkBudget := maxQueueUnparkPerShardPass
	hasRemainingExpiredParks := false
	parts := qg.sortedPartitionsSnapshot()
	startIdx := qg.NextLeaderMaintStartIdx(len(parts))
	for i := range parts {
		if shardCtx.Err() != nil || qg.IsFenced() {
			break
		}
		p := parts[(startIdx+i)%len(parts)]
		ep, active := p.activePrimaryEpoch()
		if !active {
			continue
		}
		_, unparkRes, scavErr, unparkErr := qg.RunPartitionLeaderMaint(
			shardCtx, p.PartID, ep, nowMS, stqueue.ScavengeReq{}, unparkBudget,
		)
		if unparkRes.Staged > 0 {
			if unparkRes.Staged >= unparkBudget {
				unparkBudget = 0
			} else {
				unparkBudget -= unparkRes.Staged
			}
		}
		if unparkRes.HasMore {
			hasRemainingExpiredParks = true
		}
		if scavErr != nil {
			if errors.Is(scavErr, shard.ErrNeedsCatchup) {
				n.wakeReport()
			}
			if !isIgnorableQueueLoopErr(scavErr) && !isPartitionUnavailableErr(scavErr) {
				hadErr = true
				n.log().Warn("cluster: queue Scavenge failed",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"partition_id", p.PartID,
					"err", scavErr,
				)
			}
		}
		if unparkErr != nil {
			if errors.Is(unparkErr, shard.ErrNeedsCatchup) {
				n.wakeReport()
			}
			if !isIgnorableQueueLoopErr(unparkErr) && !isPartitionUnavailableErr(unparkErr) {
				hadErr = true
				n.log().Warn("cluster: queue UnparkExpired failed",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"partition_id", p.PartID,
					"err", unparkErr,
				)
			}
		}
		if shardCtx.Err() == nil && !qg.IsFenced() && p.qv2 != nil {
			appliedSeq := p.qv2.AppliedSeq()
			digestSeq := p.qv2.DigestSeq()
			baselineSeq := max(partition.PartitionSeq(p.lastEmittedDigestAppliedSeq.Load()), partition.PartitionSeq(digestSeq))
			// Skip idle partitions once a baseline digest is established and all
			// non-digest mutations have been verified so idle ticks emit 0 WAL ops.
			// Include pending deferred applies so a fresh enqueue still in
			// applyQueue triggers EmitReplicaDigest (which flushes once per 10s
			// window) without forcing a group-wide apply flush every 50ms.
			needDigest := (appliedSeq > 0 && (digestSeq == 0 || appliedSeq > baselineSeq || p.qv2.HasUnverifiedDigestWork())) ||
				qg.needsFlushForPartition(p.PartID)
			if needDigest {
				lastEmitMS := p.lastDigestEmitMS.Load()
				if lastEmitMS == 0 || nowMS-lastEmitMS >= queueReplicaDigestIntervalMS {
					if err := qg.EmitReplicaDigest(shardCtx, p.PartID, ep); err != nil {
						if !isIgnorableQueueLoopErr(err) && !isPartitionUnavailableErr(err) {
							hadErr = true
							n.log().Warn("cluster: queue EmitReplicaDigest failed",
								"node_id", n.cfg.NodeID,
								"shard_id", ms.shardID,
								"partition_id", p.PartID,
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
	if hasRemainingExpiredParks && unparkBudget == 0 {
		qg.RecordParkExpiryBudgetExhausted()
	}
	if shardCtx.Err() == nil && !qg.IsFenced() {
		if _, err := qg.PromoteDueColdPointers(shardCtx, nowMS); err != nil && !isIgnorableQueueLoopErr(err) {
			hadErr = true
			n.log().Warn("cluster: queue PromoteDueColdPointers failed",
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
	if qg.UnhealthyError() == nil && (hadErr || shardCtx.Err() != nil || hasRemainingExpiredParks || qg.HasLeaderWork() || hasPendingDigest) {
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
		n.log().Warn("cluster: queue FlushColdPendingSSTIfNeeded failed",
			"node_id", n.cfg.NodeID,
			"shard_id", ms.shardID,
			"err", err,
		)
	}
	gcSt, err := qg.RunColdGC(shardCtx, n.cfg.QueueColdLogSealIdleAge)
	if err != nil && !isIgnorableQueueLoopErr(err) {
		hadErr = true
		n.log().Warn("cluster: queue RunColdGC failed",
			"node_id", n.cfg.NodeID,
			"shard_id", ms.shardID,
			"err", err,
		)
	}
	if shardCtx.Err() == nil {
		if _, serr := qg.MaybeScrubColdSegments(shardCtx); serr != nil && !isIgnorableQueueLoopErr(serr) {
			hadErr = true
			n.log().Warn("cluster: queue MaybeScrubColdSegments failed",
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
