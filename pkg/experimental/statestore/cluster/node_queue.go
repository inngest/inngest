package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// DefaultQueueColdIndexMemTableBytes sizes each mounted queue shard's Pebble
	// cold-index write buffer (4 MiB; Pebble reserves 2× per shard in the shared
	// KVCacheBytes pool for active + recycled memtables). Kept at 4 MiB so dense
	// 100-256 shard nodes fit inside shared Pebble cache budgets alongside KV
	// memtables and DefaultMinKVBlockCacheBytes.
	// Higher: fewer L0 flushes and lower write-amp under heavy cold-index churn,
	// at the cost of 2× extra off-heap cache reservation per mounted queue shard.
	// Lower: leaves more shared block cache for SST reads, at the cost of more
	// frequent L0 flushes and compaction IOPS.
	DefaultQueueColdIndexMemTableBytes int = queueengine.DefaultColdIndexMemTableBytes
	// MinQueueColdIndexMemTableBytes floors explicit per-shard cold-index
	// memtables at 1 MiB to prevent degenerate tiny L0 SST storms when operators
	// shrink memtables for very high shard counts.
	MinQueueColdIndexMemTableBytes int64 = 1 << 20
	// MaxQueueColdIndexMemTableBytes caps explicit per-shard cold-index
	// memtables just below Pebble's 4 GiB uint32 memtable limit.
	MaxQueueColdIndexMemTableBytes int64 = (4 << 30) - 1
	// DefaultQueueOverlayBytes caps uncommitted in-flight WAL overlay memory per
	// queue shard (64 MiB) before primary writes reject with ErrOverlayFull;
	// cluster node memory planning scales this dynamically from NodeStagingBudgetBytes.
	// Higher: absorbs larger bursts while WAL/replication catches up, at the cost
	// of higher per-shard heap footprint and longer failover replay.
	// Lower: tighter heap bounds and faster backpressure, at the cost of earlier
	// ErrOverlayFull retries under bursty enqueue/claim load.
	DefaultQueueOverlayBytes int64 = queueengine.DefaultOverlayBytes
	// DefaultQueueLeaderInterval sets how often primary shards run L0 promotion,
	// unpark, lease scavenging, and ReadyHub deferral passes (50ms). Balances
	// sub-100ms due-item and expired-lease responsiveness against background CPU.
	// Higher: lower idle CPU across many shards, at the cost of coarser timer
	// promotion and slower expired-lease recovery.
	// Lower: tighter scheduling/scavenge precision, at the cost of higher lock
	// contention and maintenance CPU across all mounted primaries.
	DefaultQueueLeaderInterval = 50 * time.Millisecond
	// DefaultQueueMaintInterval sets how often all replicas run cold-storage
	// maintenance (spills, cold pointer/run eviction, defrag, and compaction) (1s).
	// Higher: fewer periodic cold I/O passes and lower background IOPS, at the
	// cost of slower DRAM reclamation and delayed cold tombstone/segment GC.
	// Lower: faster arena pressure relief and cold reclamation, at the cost of
	// higher Pebble/ODirect write-amp and maintenance lock churn.
	DefaultQueueMaintInterval = 1 * time.Second
	// DefaultClaimWorkLimit caps concurrent parked ClaimWork long-poll RPCs
	// node-wide (2048). Sized for 100+ executors polling across ~16 primary
	// queue shards/node (~1,600 parked RPCs) with burst headroom before shedding
	// excess callers with ErrLimitExceeded. clusterfx sizes
	// MaxConcurrentBulkHandlers >= ClaimWorkLimit + queueBulkHandlerHeadroom (512)
	// so parked long-polls never starve snapshots or bulk reads.
	// Higher: supports more concurrent executor polls per node, at the cost of
	// more parked goroutines, waiter state, and bulk transport handler slots.
	// Lower: caps node goroutine/transport footprint earlier, at the cost of
	// ErrLimitExceeded backoff churn when executor or shard counts grow.
	DefaultClaimWorkLimit = 2048

	// queueLoopConcurrency bounds parallel shard ticks in the node's leader and
	// maintenance loops (8) to utilize multiple cores without starving RPCs.
	queueLoopConcurrency    = 8
	queueLeaderShardTimeout = 2 * time.Second
	queueMaintShardTimeout  = 10 * time.Second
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
	if c.QueueFinalizePoolMaxBytes > 0 && c.QueueFinalizePoolMaxBytes < queueengine.MinFinalizePoolMaxBytes {
		return fmt.Errorf("cluster: NodeConfig.QueueFinalizePoolMaxBytes must be 0, negative (unlimited), or >= %d (got %d): %w",
			queueengine.MinFinalizePoolMaxBytes, c.QueueFinalizePoolMaxBytes, statestore.ErrInvalidArg)
	}
	if c.QueueColdRunEvictBatchSize < 0 {
		return fmt.Errorf("cluster: NodeConfig.QueueColdRunEvictBatchSize must be >= 0 (got %d): %w",
			c.QueueColdRunEvictBatchSize, statestore.ErrInvalidArg)
	}
	return c.validateQueueV2Config()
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
	return c.withQueueV2Defaults()
}

// QueueShard returns the mounted *QueueShard for a queue shard, or nil if not
// hosted here or if shardID is not a queue shard.
func (n *Node) QueueShard(shardID uint32) *QueueShard {
	ms := n.mountedShardFast(shardID)
	if ms == nil {
		return nil
	}
	return ms.queue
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
	if n.cfg.QueueV2 {
		return n.mountQueueGroup(sr, coldFS, ms, repCfg, skipBudgetCheck)
	}
	useMemColdIdx := !n.usesPebbleQueue()
	if !useMemColdIdx && !skipBudgetCheck {
		kvCount, queueCount := n.mountedPebbleCounts()
		if err := n.validatePebbleQueueShardMount(sr, kvCount, queueCount+1); err != nil {
			return err
		}
	}

	var (
		coldStore coldqueue.ColdQueueStore
		err       error
	)
	if n.cfg.QueueUseMemCold {
		memFS := sim.NewSimFS(sim.NewRand(uint64(sr.ShardID)*31 + 1))
		coldStore, err = coldqueue.Open(coldqueue.Options{
			FS:     memFS,
			Clock:  n.clock,
			Logger: n.logger,
			SyncIO: false,
		})
	} else {
		if coldFS == nil {
			return fmt.Errorf("cluster: mount queue shard %d requires cold FileStore unless QueueUseMemCold is set: %w", sr.ShardID, statestore.ErrInvalidArg)
		}
		coldStore, err = coldqueue.Open(coldqueue.Options{
			FS:     coldFS,
			Clock:  n.clock,
			Logger: n.logger,
			SyncIO: true,
		})
	}
	if err != nil {
		return fmt.Errorf("cluster: open queue cold store shard %d: %w", sr.ShardID, err)
	}

	var (
		coldIdx  queueengine.ColdIndex
		isPebble bool
	)
	if useMemColdIdx {
		if !n.cfg.QueueUseMemCold && n.cfg.DataDir != "" {
			n.log().Warn("cluster: queue shard mounted with in-memory cold index alongside on-disk cold store; cold index will not persist across restarts",
				"node_id", n.cfg.NodeID,
				"shard_id", sr.ShardID,
				"data_dir", n.cfg.DataDir,
			)
		}
		coldIdx = queueengine.NewMemColdIndex()
	} else {
		pfs := n.cfg.QueuePebbleFS
		if pfs == nil {
			pfs = vfs.Default
		}
		var idxDir string
		if n.cfg.DataDir != "" {
			idxDir = filepath.Join(n.cfg.DataDir, fmt.Sprintf("shard-%d", sr.ShardID), "queue-idx")
		} else {
			idxDir = fmt.Sprintf("shard-%d/queue-idx", sr.ShardID)
		}
		parentDir := pfs.PathDir(idxDir)
		if err := pfs.MkdirAll(parentDir, 0o755); err != nil {
			_ = coldStore.Close()
			return fmt.Errorf("cluster: mkdir queue-idx parent dir for shard %d: %w", sr.ShardID, err)
		}
		if err := pebblesnap.SyncDir(pfs, parentDir); err != nil {
			_ = coldStore.Close()
			return fmt.Errorf("cluster: sync queue-idx parent dir for shard %d: %w", sr.ShardID, err)
		}
		if n.cfg.DataDir != "" && pfs == vfs.Default {
			if err := syncOSDir(n.cfg.DataDir); err != nil {
				_ = coldStore.Close()
				return fmt.Errorf("cluster: sync queue data dir for shard %d: %w", sr.ShardID, err)
			}
		}
		sharedCache := n.getOrCreateKVCache()
		coldIdx, err = queueengine.OpenPebbleColdIndex(queueengine.PebbleColdIndexOptions{
			Dir:           idxDir,
			FS:            pfs,
			Cache:         sharedCache,
			Compactions:   n.pebbleCompactions,
			MemTableBytes: uint64(n.cfg.QueueColdIndexMemTableBytes),
			Logger:        n.logger,
		})
		if err != nil {
			_ = coldStore.Close()
			return fmt.Errorf("cluster: open queue pebble cold index shard %d: %w", sr.ShardID, err)
		}
		isPebble = true
	}

	qCfg := QueueShardConfig{
		ShardID:              sr.ShardID,
		VShard:               coldqueue.VShardID(sr.ShardID),
		Clock:                n.clock,
		WALCoord:             n.WALCoordinatorForShard(sr.ShardID),
		WAL:                  n.shardWAL(sr.ShardID),
		Logger:               n.logger,
		DirtySet:             &n.runtimeDirty,
		ColdStore:            coldStore,
		ColdIndex:            coldIdx,
		StartFenced:          true,
		CommitTracking:       true,
		DeferApply:           true,
		LeaseTokenPrefix:     stqueue.LeaseTokenPrefixForShard(sr.ShardID),
		OnOverlayPressure:    n.signalCommitPersist,
		OverlayBytes:         n.cfg.QueueOverlayBytes,
		OverlayPressureBytes: n.cfg.QueueOverlayPressureBytes,
		ArenaMaxBytes:        max(int64(0), n.cfg.QueueArenaMaxBytes),
		FinalizePoolMaxBytes: n.cfg.QueueFinalizePoolMaxBytes,
		// Cluster queue shards always mount a backing ColdStore and ColdIndex,
		// so allow adaptive K_hot to shrink to 0 under DRAM pressure and evict
		// idle ready pointers instead of pinning DefaultMinKHot items each.
		// Standalone queueengine.NewTable keeps AllowZeroMinKHot opt-in.
		AllowZeroMinKHot:                 true,
		DisableColdRunEviction:           n.cfg.QueueDisableColdRunEviction,
		ColdRunEvictBatchSize:            n.cfg.QueueColdRunEvictBatchSize,
		ReadyHubMaxEntries:               n.cfg.QueueReadyHubMaxEntries,
		ReadyHubMaxEntriesPerScope:       n.cfg.QueueReadyHubMaxEntriesPerScope,
		ReadyHubMaxEntriesPerL1:          n.cfg.QueueReadyHubMaxEntriesPerL1,
		ReadyHubOverflowProbeInterval:    n.cfg.QueueReadyHubOverflowProbeInterval,
		ReadyHubRotationDispatchInterval: n.cfg.QueueReadyHubRotationDispatchInterval,
		ReadyHubBudget:                   n.readyHubBudget,
		OnLifecycleChange: func() {
			if n.queueWakeHub != nil {
				n.queueWakeHub.NotifyTopologyChange(sr.ShardID)
			}
		},
	}
	if n.cfg.QueueTableOpts != nil {
		opts := n.cfg.QueueTableOpts(sr.ShardID)
		if opts.OverlayBytes > 0 {
			qCfg.OverlayBytes = opts.OverlayBytes
			if qCfg.OverlayPressureBytes <= 0 || qCfg.OverlayPressureBytes >= qCfg.OverlayBytes {
				qCfg.OverlayPressureBytes = qCfg.OverlayBytes / 2
			}
		}
		if opts.MaxHotDRAMBytes > 0 {
			qCfg.MaxHotDRAMBytes = opts.MaxHotDRAMBytes
		}
		if opts.ArenaMaxBytes > 0 {
			qCfg.ArenaMaxBytes = opts.ArenaMaxBytes
		}
		if opts.FinalizePoolMaxBytes != 0 {
			qCfg.FinalizePoolMaxBytes = opts.FinalizePoolMaxBytes
		}
		if opts.MaxKHot > 0 {
			qCfg.MaxKHot = opts.MaxKHot
		}
		if opts.MinKHot > 0 || opts.AllowZeroMinKHot {
			qCfg.MinKHot = opts.MinKHot
		}
		if opts.AllowZeroMinKHot {
			qCfg.AllowZeroMinKHot = true
		}
		if opts.L0SlotMaxBytes > 0 {
			qCfg.L0SlotMaxBytes = opts.L0SlotMaxBytes
		}
		if opts.MaxParkTTLMS > 0 {
			qCfg.MaxParkTTLMS = opts.MaxParkTTLMS
		}
		if opts.DefaultProvisionalTTLMS > 0 {
			qCfg.DefaultProvisionalTTLMS = opts.DefaultProvisionalTTLMS
		}
		if opts.DefaultLeaseTTLMS > 0 {
			qCfg.DefaultLeaseTTLMS = opts.DefaultLeaseTTLMS
		}
		if opts.PoisonOnFree {
			qCfg.PoisonOnFree = true
		}
		if opts.DisableColdRunEviction {
			qCfg.DisableColdRunEviction = true
		}
		if opts.ColdRunEvictBatchSize != 0 {
			qCfg.ColdRunEvictBatchSize = opts.ColdRunEvictBatchSize
		}
		if opts.Observer != nil {
			qCfg.Observer = opts.Observer
		}
	}

	qShard, err := OpenQueueShard(qCfg)
	if err != nil {
		_ = coldStore.Close()
		_ = coldIdx.Close()
		return fmt.Errorf("cluster: open queue shard %d: %w", sr.ShardID, err)
	}

	ms.queue = qShard
	ms.queuePebble = isPebble
	ms.queueHasMatPending = qShard.HasMaterializablePendingFinalizes
	ms.store = qShard
	ms.snap = qShard
	repCfg.Store = qShard
	sid := sr.ShardID
	ms.queueRotateTrigger = n.triggerRotateProbeFn(sid)
	if hub := qShard.ReadyHub(); hub != nil && n.queueWakeHub != nil {
		hub.SetWakeSink(func(wake int) {
			n.queueWakeHub.SignalShard(sid, wake)
		})
		hub.SetExternalWaiterCheck(n.queueWakeHub.HasWaiters)
	}
	repCfg.OnPrimaryOpen = func() {
		// a new primary can inherit pending work without receiving a
		// write.  leave the cold storage checks to the periodic passes.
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
		errors.Is(err, queuev2.ErrNotPrimary) ||
		errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, stqueue.ErrClosed) ||
		errors.Is(err, coldqueue.ErrStoreClosed) ||
		errors.Is(err, ErrNeedCatchup) ||
		errors.Is(err, stqueue.ErrNeedCatchup) ||
		errors.Is(err, coldqueue.ErrNeedsCatchup) ||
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
			if ms.queue != nil || ms.queueGroup != nil {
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
		if ms := n.replicas[id]; ms != nil && (ms.queue != nil || ms.queueGroup != nil) {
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
			if ms.queueGroup != nil {
				n.runQueueGroupLeaderTick(ctx, ms)
				return
			}
			if ms.queue == nil || ms.queue.UnhealthyError() != nil {
				return
			}
			if ms.replica == nil || ms.replica.Mode() != ModePrimary || !ms.replica.IsOpen() || ms.queue.IsFenced() || ms.replica.CheckPrimaryWrite() != nil {
				// a lease can reopen without a new write.  keep the mark
				// so delayed jobs still run.
				if ms.replica != nil && ms.replica.Mode() == ModePrimary && ms.queue.HasLeaderWork() {
					n.queueLeaderDirty.MarkDirty(ms.shardID)
				}
				return
			}
			n.queueLeaderVisitedShards.Add(1)
			shardCtx, cancel := context.WithTimeout(ctx, queueLeaderShardTimeout)
			defer cancel()
			nowMS := ms.queue.EffectiveNowMS(n.clock.NowMS())
			hadErr := false
			err := ms.queue.withMutation(shardCtx, func(shardCtx context.Context, tbl *queueengine.Table) error {
				if tbl.HasMaterializablePendingFinalizes() {
					if _, mErr := tbl.MaterializePendingFinalizes(256); mErr != nil && !isIgnorableQueueLoopErr(mErr) {
						hadErr = true
						n.log().Warn("cluster: queue MaterializePendingFinalizes failed",
							"node_id", n.cfg.NodeID,
							"shard_id", ms.shardID,
							"err", mErr,
						)
					}
				}
				if shardCtx.Err() != nil || ms.queue.IsFenced() {
					return nil
				}
				if _, pErr := tbl.PromoteDue(shardCtx, nowMS); pErr != nil && !isIgnorableQueueLoopErr(pErr) {
					hadErr = true
					n.log().Warn("cluster: queue PromoteDue failed",
						"node_id", n.cfg.NodeID,
						"shard_id", ms.shardID,
						"err", pErr,
					)
				}
				if shardCtx.Err() != nil || ms.queue.IsFenced() {
					return nil
				}
				if _, uErr := tbl.UnparkExpiredLimit(shardCtx, nowMS, 4096); uErr != nil && !isIgnorableQueueLoopErr(uErr) {
					hadErr = true
					n.log().Warn("cluster: queue UnparkExpired failed",
						"node_id", n.cfg.NodeID,
						"shard_id", ms.shardID,
						"err", uErr,
					)
				}
				if shardCtx.Err() != nil || ms.queue.IsFenced() {
					return nil
				}
				if _, sErr := tbl.Scavenge(shardCtx, stqueue.ScavengeReq{}); sErr != nil && !isIgnorableQueueLoopErr(sErr) {
					hadErr = true
					n.log().Warn("cluster: queue Scavenge failed",
						"node_id", n.cfg.NodeID,
						"shard_id", ms.shardID,
						"err", sErr,
					)
				}
				if shardCtx.Err() != nil || ms.queue.IsFenced() {
					return nil
				}
				// the reconcile tick repairs runs whose tracker state disagrees
				// with the table, through OpReconcileRun records.  it runs at most
				// once per second and checks a bounded batch of runs.
				if _, rErr := tbl.ReconcileRunTrackerTick(shardCtx, nowMS); rErr != nil && !isIgnorableQueueLoopErr(rErr) {
					hadErr = true
					n.log().Warn("cluster: queue run tracker reconcile failed",
						"node_id", n.cfg.NodeID,
						"shard_id", ms.shardID,
						"err", rErr,
					)
				}
				return nil
			})
			if err != nil && !isIgnorableQueueLoopErr(err) {
				hadErr = true
				n.log().Warn("cluster: queue leader pass failed",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"err", err,
				)
			}
			if hub := ms.queue.ReadyHub(); hub != nil {
				hub.ReleaseExpiredDeferralsContext(shardCtx, nowMS)
			}
			if replay := ms.queue.ClaimWorkReplay(); replay != nil {
				replay.PruneExpired(nowMS)
			}
			if ms.queue.UnhealthyError() == nil && (hadErr || shardCtx.Err() != nil || ms.queue.HasLeaderWork()) {
				n.queueLeaderDirty.MarkDirty(ms.shardID)
			}
		}(ms)
	}
	wg.Wait()
}

// queueMaintLoop cleans up cold storage on primaries and followers.  active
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
		if ms.queueGroup != nil {
			if ms.queueGroup.NeedsCatchup() {
				continue
			}
			if uerr := ms.queueGroup.UnhealthyError(); uerr != nil && !isRecoverableSpacePressureErr(uerr) {
				continue
			}
		} else if ms.queue == nil || ms.queue.NeedsCatchup() || ms.queue.UnhealthyError() != nil {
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
			if ms.queueGroup != nil {
				n.runQueueGroupMaintTick(ctx, ms)
				return
			}
			if ms.queue == nil || ms.queue.NeedsCatchup() || ms.queue.UnhealthyError() != nil {
				return
			}
			n.queueMaintVisitedShards.Add(1)
			shardCtx, cancel := context.WithTimeout(ctx, queueMaintShardTimeout)
			defer cancel()
			nowMS := ms.queue.EffectiveNowMS(n.clock.NowMS())
			stats, err := ms.queue.MaintainCold(shardCtx, nowMS)
			hadErr := false
			if err != nil && !isIgnorableQueueLoopErr(err) {
				hadErr = true
				n.log().Warn("cluster: queue MaintainCold failed",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"err", err,
				)
			}
			didWork := stats.FIFOItemsTrimmed > 0 ||
				stats.WheelItemsTrimmed > 0 ||
				stats.DefragReclaimed > 0 ||
				stats.BlocksFreed > 0 ||
				stats.TombstonesGCd > 0 ||
				stats.ColdIdxScrubbedKeys > 0
			if ms.queue.UnhealthyError() == nil && (hadErr || didWork || ms.queue.HasMaintenanceWork()) {
				n.queueMaintDirty.MarkDirty(ms.shardID)
			}
		}(ms)
	}
	wg.Wait()
}

// maybeRunDormantQueueScrubPass periodically wakes mounted Queue v2 shards with
// sealed coldlog segments on a coarse interval so dormant primaries and
// followers still get CRC-scrubbed while keeping idle 2s maintenance ticks O(1).
func (n *Node) maybeRunDormantQueueScrubPass(ctx context.Context) {
	if !n.cfg.QueueV2 || ctx.Err() != nil {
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
				n.log().Warn("cluster: queue v2 dormant ScrubColdSegments failed",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"err", serr,
				)
			}
		}(ms)
	}
	wg.Wait()
}

// --- Queue Client RPC Validation & Dispatch (128..191) ---

func (n *Node) validateQueueShardByGroup(hdr ClientHeader, groupScope [16]byte, isWrite bool) (*mountedShard, *Table, uint64, error) {
	return n.validateShardAccess(hdr, isWrite, shardAccessSpec{
		kind:             ShardKindQueue,
		routeReason:      "queue group routes to a different shard",
		notMountedReason: "queue shard not mounted on node",
		route: func(tbl *Table) (uint32, bool) {
			expected, ok := tbl.RouteQueueGroup(groupScope)
			return expected.ShardID, ok
		},
	})
}

func (n *Node) validateQueueShardByLease(hdr ClientHeader, leaseToken uint64, isWrite bool) (*mountedShard, *Table, uint64, error) {
	if leaseToken == 0 {
		return nil, n.currentTable(), 0, stqueue.ErrInvalidArg
	}
	return n.validateShardAccess(hdr, isWrite, shardAccessSpec{
		kind:             ShardKindQueue,
		routeReason:      "queue lease token routes to a different shard",
		notMountedReason: "queue shard not mounted on node",
		route: func(tbl *Table) (uint32, bool) {
			expected, ok := tbl.RouteQueueLease(leaseToken)
			return expected.ShardID, ok
		},
		extraHeaderCheck: func(tableVer uint64) error {
			if tokenShard := stqueue.ShardIDFromLeaseToken(leaseToken); tokenShard != hdr.ShardID {
				return &WrongShardError{
					ShardID:         hdr.ShardID,
					ExpectedShardID: tokenShard,
					TableVersion:    tableVer,
					Reason:          "queue lease token shard prefix mismatches header shard",
				}
			}
			return nil
		},
	})
}

func (n *Node) validateQueueShardDirect(hdr ClientHeader, isWrite bool) (*mountedShard, *Table, uint64, error) {
	return n.validateShardAccess(hdr, isWrite, shardAccessSpec{
		kind:             ShardKindQueue,
		routeReason:      "shard is not a queue shard",
		notMountedReason: "queue shard not mounted on node",
	})
}

func queueScopeFromPath(p stqueue.ScopePath) [16]byte {
	var zero [16]byte
	switch {
	case p.L1 != zero:
		return p.L1
	case p.L2 != zero:
		return p.L2
	case p.L3 != zero:
		return p.L3
	default:
		return p.L4
	}
}

func queueNonZero16(primary, fallback [16]byte) [16]byte {
	var zero [16]byte
	if primary != zero {
		return primary
	}
	return fallback
}

func queueScopeFromOptPointer(ptr *stqueue.PointerKey, fallback [16]byte) [16]byte {
	if ptr != nil {
		if sc := queueScopeFromPath(ptr.Scope); sc != ([16]byte{}) {
			return sc
		}
	}
	return fallback
}

func newQueueOutcome(scope, group [16]byte, writeBytes int64) clientRPCOutcome {
	var zero [16]byte
	out := clientRPCOutcome{
		shardKind:  ShardKindQueue,
		namespace:  "queue",
		writeBytes: writeBytes,
	}
	if scope != zero {
		out.queueScope = scope
		out.hasQueueScope = true
	}
	if group != zero {
		out.queueGroup = group
		out.hasQueueGroup = true
	}
	return out
}

func (out *clientRPCOutcome) attributeQueue(scope stqueue.ScopePath) {
	out.attribution.FunctionID = scope.L4
	out.attribution.AppID = scope.L3
	if scope.L1 != ([16]byte{}) {
		out.queueScope = scope.L1
		out.hasQueueScope = true
	}
}

func queueDecodeErrOutcome(err error) clientRPCOutcome {
	return clientRPCOutcome{
		shardKind: ShardKindQueue,
		namespace: "queue",
		wireErr:   err,
	}
}

func (s *QueueShard) withMutation(ctx context.Context, fn func(context.Context, *queueengine.Table) error) error {
	ctx, finish := engine.WithDeferredPostCommitWait(ctx)
	defer finish()
	return s.WithTable(func(tbl *queueengine.Table) error { return fn(ctx, tbl) })
}

func (n *Node) dispatchQueueClientRPC(ctx context.Context, msgID uint8, payload []byte, poolResp bool) (uint8, []byte, clientRPCOutcome, error) {
	if n.cfg.QueueV2 && msgID != MsgQueueClaimWorkNode {
		return n.dispatchQueueGroupClientRPC(ctx, msgID, payload, poolResp)
	}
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
		ms, _, _, err := n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueEnqueueRespMaybePooled(poolResp, QueueEnqueueResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var res stqueue.EnqueueResp
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			var opErr error
			res, opErr = qTbl.Enqueue(ctx, req.Req)
			return opErr
		})
		err = n.mapFencedError(req.Header.ShardID, err)
		out.wireErr = err
		b, bp, encErr := encodeQueueEnqueueRespMaybePooled(poolResp, QueueEnqueueResp{
			Err:             EncodeWireError(err),
			LSN:             res.LSN,
			ItemIDHash:      res.ItemIDHash,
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
		ms, tbl, _, err := n.validateQueueShardByGroup(req.Header, first.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueEnqueueBatchRespMaybePooled(poolResp, QueueEnqueueBatchResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		if tbl != nil {
			for i := 1; i < len(req.Items); i++ {
				scopeL4 := req.Items[i].Pointer.Scope.L4
				if scopeL4 == first.Pointer.Scope.L4 {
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
		results := make([]QueueEnqueueBatchItemResp, len(req.Items))
		var (
			anyAttemptedWAL bool
			midBatchAbort   error
		)
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			for i := range req.Items {
				if ctxErr := ctx.Err(); ctxErr != nil {
					if !anyAttemptedWAL {
						return ctxErr
					}
					midBatchAbort = ctxErr
					mapped := EncodeWireError(ctxErr)
					for j := i; j < len(req.Items); j++ {
						results[j] = QueueEnqueueBatchItemResp{Err: mapped}
					}
					return nil
				}
				res, opErr := qTbl.Enqueue(ctx, req.Items[i])
				if opErr != nil {
					if isEnqueueBatchShardErr(opErr) {
						isUnknown := errors.Is(opErr, stqueue.ErrMutationOutcomeUnknown) || errors.Is(opErr, engine.ErrMutationOutcomeUnknown)
						if !anyAttemptedWAL && !isUnknown {
							return opErr
						}
						mappedErr := n.mapFencedError(req.Header.ShardID, opErr)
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
						return nil
					}
					results[i] = QueueEnqueueBatchItemResp{
						Err:             EncodeWireError(opErr),
						ItemIDHash:      res.ItemIDHash,
						ExistingGroupID: res.ExistingGroupID,
					}
					continue
				}
				anyAttemptedWAL = true
				results[i] = QueueEnqueueBatchItemResp{
					LSN:        res.LSN,
					ItemIDHash: res.ItemIDHash,
				}
			}
			return nil
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
			// Volatile ClaimBatch writes 0 WAL records on the normal path; use
			// write=false to capture live termBefore for post-claim recheckRead
			// (catching fence and Term 1->2->3 ABA) and also verify primary write gate.
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, false)
			if err == nil {
				err = ms.replica.CheckPrimaryWrite()
			}
		} else {
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueClaimBatchRespMaybePooled(poolResp, QueueClaimBatchResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var res stqueue.ClaimBatchResp
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			var opErr error
			res, opErr = qTbl.ClaimBatch(ctx, req.Req)
			return opErr
		})
		if req.Req.Provisional && err == nil {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				if len(res.Items) > 0 {
					_ = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
						qTbl.ReleaseVolatileTokens(req.Req.Pointer, res.Items)
						return nil
					})
					res = stqueue.ClaimBatchResp{}
				}
				err = rErr
			}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
		b, bp, encErr := encodeQueueClaimBatchRespMaybePooled(poolResp, QueueClaimBatchResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		if encErr == nil && err == nil && len(b) > queueBulkResponseMaxBytes() {
			releaseBinBuf(bp)
			bp = nil
			n.log().Warn("cluster: QueueClaimBatch response exceeded MaxQueueBulkResponseBytes",
				"node_id", n.cfg.NodeID,
				"shard_id", req.Header.ShardID,
				"encoded_bytes", len(b),
				"max_bytes", queueBulkResponseMaxBytes(),
			)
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
		ms, _, termBefore, err := n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, false)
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
		var expMS int64
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			var scope stqueue.ScopePath
			var opErr error
			expMS, scope, opErr = qTbl.ConfirmLeaseWithExpiryAndScope(ctx, req.Req)
			out.attributeQueue(scope)
			return opErr
		})
		if err == nil || errors.Is(err, stqueue.ErrInvalidLease) {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				err = rErr
				expMS = 0
			}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
			ms, _, termBefore, err = n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, false)
			if err == nil {
				err = ms.replica.CheckPrimaryWrite()
			}
		} else {
			ms, _, _, err = n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueExtendLeaseRespMaybePooled(poolResp, QueueExtendLeaseResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		var expMS int64
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			var scope stqueue.ScopePath
			var opErr error
			expMS, scope, opErr = qTbl.ExtendLeaseWithExpiryAndScope(ctx, req.Req)
			out.attributeQueue(scope)
			return opErr
		})
		if req.Req.Confirm && (err == nil || errors.Is(err, stqueue.ErrInvalidLease)) {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				err = rErr
				expMS = 0
			}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, _, err := n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueAckLeaseRespMaybePooled(poolResp, QueueAckLeaseResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			scope, opErr := qTbl.AckLeaseWithScope(ctx, req.Req)
			out.attributeQueue(scope)
			return opErr
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, tbl, _, err := n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueRequeueRespMaybePooled(poolResp, QueueRequeueResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		if req.Req.NewPointer != nil && tbl != nil {
			if target, ok := tbl.RouteQueueGroup(req.Req.NewPointer.Scope.L4); ok && target.ShardID != req.Header.ShardID {
				routeErr := fmt.Errorf("cluster: requeue NewPointer routes to shard %d, expected %d: %w",
					target.ShardID, req.Header.ShardID, stqueue.ErrInvalidArg)
				out.wireErr = routeErr
				b, bp, encErr := encodeQueueRequeueRespMaybePooled(poolResp, QueueRequeueResp{
					Err: EncodeWireError(routeErr),
				})
				out.respBP = bp
				return msgID, b, out, encErr
			}
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			scope, opErr := qTbl.RequeueWithScope(ctx, req.Req)
			out.attributeQueue(scope)
			return opErr
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
		// Pure volatile UnclaimAndPark (no park, volatile items only) writes
		// 0 WAL records; capture termBefore and run recheckRead on success.
		ms, _, termBefore, err := n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, false)
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			return qTbl.UnclaimAndPark(ctx, req.Req)
		})
		if err == nil {
			err = recheckRead(ms, termBefore, err)
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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

		// ClaimWork is always volatile (0 WAL); capture termBefore before
		// RunClaimWork and recheck primary lease/term continuity afterwards.
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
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
		cwReq.Provisional = true // ClaimWork is always provisional on the wire.
		if cwReq.LeaseTTLMS <= 0 {
			cwReq.LeaseTTLMS = stqueue.DefaultProvisionalLeaseTTL.Milliseconds()
		}
		if cwReq.ShardID == 0 {
			cwReq.ShardID = req.Header.ShardID
		}

		// Serialize with concurrent ClaimWorkNode / MsgQueueClaimWork calls on
		// this node sharing the same (OwnerID, Seq) nonce so a direct shard
		// claim and a node-wide claim can never claim duplicate items.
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

		claimCtx, finish := engine.WithDeferredPostCommitWait(ctx)
		defer finish()
		res, err := queueengine.RunClaimWork(claimCtx, queueengine.ClaimWorkDeps{
			Clock:                             n.clock,
			Hub:                               ms.queue.ReadyHub(),
			TablePinner:                       ms.queue,
			HasMaterializablePendingFinalizes: ms.hasMaterializablePendingFinalizesFn(),
			FenceCh:                           ms.queue.FenceCh(),
			CheckPrimaryWrite:                 ms.primaryWriteCheckFn(),
			ReadTermVerifier:                  ms,
			ReadTermBefore:                    termBefore,
			Replay:                            ms.queue.ClaimWorkReplay(),
			Margin:                            stqueue.DefaultClaimWorkMargin,
			MaxParkSlice:                      stqueue.MaxClaimWorkParkSlice,
			TriggerRotateProbe:                ms.queueRotateTrigger,
		}, cwReq)
		if err == nil {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				if len(res.Items) > 0 {
					_ = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
						qTbl.ReleaseVolatileTokens(res.Pointer, res.Items)
						return nil
					})
					res = stqueue.ClaimWorkResp{}
				}
				err = rErr
			}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
		b, bp, encErr := encodeQueueClaimWorkRespMaybePooled(poolResp, QueueClaimWorkResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		if encErr == nil && err == nil && len(b) > queueBulkResponseMaxBytes() {
			releaseBinBuf(bp)
			bp = nil
			// ClaimBatch already bounds claimed batches at overlayMaxPayload/2
			// (16 MiB < 32 MiB MaxQueueBulkResponseBytes < 40 MiB
			// tcp.MaxBulkFrameBytes). Guard defensively so an oversized wire
			// response never triggers a post-commit tcp.ErrFrameTooLarge.
			n.log().Warn("cluster: QueueClaimWork response exceeded MaxQueueBulkResponseBytes",
				"node_id", n.cfg.NodeID,
				"shard_id", req.Header.ShardID,
				"encoded_bytes", len(b),
				"max_bytes", queueBulkResponseMaxBytes(),
			)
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
		ms, tbl, _, err := n.validateQueueShardByLease(req.Header, req.Req.Ack.LeaseToken, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, bp, encErr := encodeQueueCommitLeaseRespMaybePooled(poolResp, QueueCommitLeaseResp{Err: EncodeWireError(err)})
			out.respBP = bp
			return msgID, b, out, encErr
		}
		if tbl != nil {
			for i := range req.Req.Next {
				if target, ok := tbl.RouteQueueGroup(req.Req.Next[i].Pointer.Scope.L4); ok && target.ShardID != req.Header.ShardID {
					routeErr := fmt.Errorf("cluster: commit lease next[%d] routes to shard %d, expected %d: %w",
						i, target.ShardID, req.Header.ShardID, stqueue.ErrInvalidArg)
					out.wireErr = routeErr
					b, bp, encErr := encodeQueueCommitLeaseRespMaybePooled(poolResp, QueueCommitLeaseResp{
						Err: EncodeWireError(routeErr),
					})
					out.respBP = bp
					return msgID, b, out, encErr
				}
			}
		}
		var results []stqueue.EnqueueResp
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			var scope stqueue.ScopePath
			var opErr error
			results, scope, opErr = qTbl.CommitLeaseWithScope(ctx, req.Req)
			out.attributeQueue(scope)
			return opErr
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		} else {
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueCancelItemResp(QueueCancelItemResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			return qTbl.CancelItem(ctx, req.Req)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, _, err := n.validateQueueShardByGroup(req.Header, req.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueCancelPointerResp(QueueCancelPointerResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			return qTbl.CancelPointer(ctx, req.Pointer)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.GroupScope, true)
		} else {
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueCancelGroupResp(QueueCancelGroupResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			return qTbl.CancelGroup(ctx, req.Req)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.GroupScope, true)
		} else {
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueBulkCancelResp(QueueBulkCancelResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			return qTbl.BulkCancel(ctx, req.Req)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, _, err := n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueParkBucketResp(QueueParkBucketResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			return qTbl.ParkBucket(ctx, req.Req)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
		// Use write=false so CheckPrimaryReadTerm returns the live non-zero
		// termBefore for recheckRead below (catching Term 1->2->3 ABA across
		// the zero-WAL WakeGroup fast path); Table.WakeGroup also enforces
		// runtimeWriteGate.checkPrimaryWrite() before taking the fast path.
		ms, _, termBefore, err := n.validateQueueShardByGroup(req.Header, wakeGroupScope(req.Req), false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueWakeGroupResp(QueueWakeGroupResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			return qTbl.WakeGroup(ctx, req.Req)
		})
		if err == nil {
			err = recheckRead(ms, termBefore, err)
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		// Volatile scavenge can complete with 0 WAL records; capture termBefore
		// and recheck primary lease/term continuity on success.
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		if err == nil {
			err = ms.replica.CheckPrimaryWrite()
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueScavengeResp(QueueScavengeResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var res stqueue.ScavengeResp
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			var opErr error
			res, opErr = qTbl.Scavenge(ctx, req.Req)
			return opErr
		})
		if err == nil {
			err = recheckRead(ms, termBefore, err)
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.Req.GroupScope, false)
		} else {
			ms, _, termBefore, err = n.validateQueueShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueItemsByGroupResp(QueueItemsByGroupResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var res stqueue.ItemsByGroupResp
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			var opErr error
			res, opErr = qTbl.ItemsByGroup(ctx, req.Req.GroupID)
			return opErr
		})
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			res = stqueue.ItemsByGroupResp{}
		} else {
			res.Items = filterItemsByGroupCursor(res.Items, req.HasAfterCursor, req.AfterItemIDHash)
			res.Items, truncated = truncateItemsByGroup(res.Items, queueBulkResponseMaxBytes())
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueStatsResp(QueueStatsResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var stats stqueue.QueueStats
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			stats = qTbl.Stats()
			return nil
		})
		if err = recheckRead(ms, termBefore, err); err != nil {
			stats = stqueue.QueueStats{}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, termBefore, err := n.validateQueueShardByGroup(req.Header, req.GroupScope, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueGroupSketchesResp(QueueGroupSketchesResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var (
			snap  stqueue.GroupSketchesSnapshot
			found bool
		)
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			snap, found = qTbl.GroupSketches(req.GroupScope)
			return nil
		})
		if err = recheckRead(ms, termBefore, err); err != nil {
			snap = stqueue.GroupSketchesSnapshot{}
			found = false
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueTelemetrySnapshotResp(QueueTelemetrySnapshotResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var snap stqueue.TopKSnapshot
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			snap = qTbl.TelemetrySnapshot(req.NowMS, req.Opts)
			return nil
		})
		if err = recheckRead(ms, termBefore, err); err != nil {
			snap = stqueue.TopKSnapshot{}
		} else {
			boundTelemetrySnapshot(&snap, queueBulkResponseMaxBytes(), req.Opts.IncludeLatency)
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueClientDeathStatsResp(QueueClientDeathStatsResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var snap stqueue.ClientDeathSnapshot
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			snap = qTbl.ClientDeathStats()
			return nil
		})
		if err = recheckRead(ms, termBefore, err); err != nil {
			snap = stqueue.ClientDeathSnapshot{}
		} else {
			boundClientDeathSnapshot(&snap, queueBulkResponseMaxBytes())
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, termBefore, err := n.validateQueueShardByGroup(req.Header, req.Pointer.Scope.L4, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueInspectBucketResp(QueueInspectBucketResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var (
			ins   stqueue.BucketInspection
			found bool
		)
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			var bErr error
			ins, found, bErr = qTbl.InspectBucketErr(req.Pointer)
			return bErr
		})
		if err = recheckRead(ms, termBefore, err); err != nil {
			ins = stqueue.BucketInspection{}
			found = false
		} else if found {
			boundBucketInspection(&ins, queueBulkResponseMaxBytes())
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueInspectItemResp(QueueInspectItemResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var ins stqueue.ItemInspection
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			var opErr error
			ins, opErr = qTbl.InspectItemByReq(ctx, req.Req)
			return opErr
		})
		if err = recheckRead(ms, termBefore, err); err != nil {
			ins = stqueue.ItemInspection{}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		if req.Req.Level == stqueue.ScopeLevelPointer {
			prioScope = queueScopeFromPath(req.Req.Pointer.Scope)
			prioGroup = req.Req.Pointer.Scope.L4
		}
		out := newQueueOutcome(prioScope, prioGroup, int64(len(payload)))
		var ms *mountedShard
		switch {
		case req.Req.Level == stqueue.ScopeLevelPointer:
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		case req.Req.Level == stqueue.ScopeLevelL4 && req.Req.ScopeID != zero16:
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.ScopeID, true)
		default:
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueSetScopePriorityResp(QueueSetScopePriorityResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			return qTbl.SetScopePriority(ctx, req.Req)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
		var ms *mountedShard
		if req.Req.Level == stqueue.ScopeLevelL4 && req.Req.ScopeID != zero16 {
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.ScopeID, true)
		} else {
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueuePauseScopeResp(QueuePauseScopeResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			return qTbl.PauseScope(ctx, req.Req)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
		var ms *mountedShard
		if req.Req.Level == stqueue.ScopeLevelL4 && req.Req.ScopeID != zero16 {
			ms, _, _, err = n.validateQueueShardByGroup(req.Header, req.Req.ScopeID, true)
		} else {
			ms, _, _, err = n.validateQueueShardDirect(req.Header, true)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueUnpauseScopeResp(QueueUnpauseScopeResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			return qTbl.UnpauseScope(ctx, req.Req)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
		)
		if req.Level == stqueue.ScopeLevelL4 && req.ScopeID != zero16 {
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.ScopeID, false)
		} else {
			ms, _, termBefore, err = n.validateQueueShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueIsScopePausedResp(QueueIsScopePausedResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var paused bool
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			paused = qTbl.IsScopePaused(req.Level, req.ScopeID)
			return nil
		})
		if err = recheckRead(ms, termBefore, err); err != nil {
			paused = false
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueGetItemResp(QueueGetItemResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var item stqueue.StoredItem
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			var opErr error
			item, opErr = qTbl.GetItemByReq(ctx, req.Req)
			return opErr
		})
		if err = recheckRead(ms, termBefore, err); err != nil {
			item = stqueue.StoredItem{}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, termBefore, err := n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueuePeekPointerResp(QueuePeekPointerResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var items []stqueue.StoredItem
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			var opErr error
			items, opErr = qTbl.PeekPointer(ctx, req.Req)
			return opErr
		})
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			items = nil
		} else {
			items, truncated = truncatePeekPointerItems(items, queueBulkResponseMaxBytes())
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		)
		if req.Level == stqueue.ScopeLevelL4 && req.Scope.L4 != zero16 {
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.Scope.L4, false)
		} else {
			ms, _, termBefore, err = n.validateQueueShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueScopeStatsResp(QueueScopeStatsResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var stats stqueue.ScopeStatsResp
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			var sErr error
			stats, sErr = qTbl.ScopeStatsErr(req.Scope, req.Level)
			return sErr
		})
		if err = recheckRead(ms, termBefore, err); err != nil {
			stats = stqueue.ScopeStatsResp{}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		)
		if req.Level == stqueue.ScopeLevelL4 && req.Scope.L4 != zero16 {
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.Scope.L4, false)
		} else {
			ms, _, termBefore, err = n.validateQueueShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueListPointersResp(QueueListPointersResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var ptrs []stqueue.PointerSummary
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			var lErr error
			ptrs, lErr = qTbl.ListPointersErr(req.Scope, req.Level)
			return lErr
		})
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			ptrs = nil
		} else {
			ptrs = filterListPointersCursor(ptrs, req.HasAfterCursor, req.AfterPointerHash)
			ptrs, truncated = truncateListPointers(ptrs, queueBulkResponseMaxBytes())
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, termBefore, err := n.validateQueueShardDirect(req.Header, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueReadyPointersResp(QueueReadyPointersResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var events []stqueue.ReadyEvent
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			var rErr error
			events, rErr = qTbl.ReadyPointersErr()
			return rErr
		})
		var truncated bool
		if err = recheckRead(ms, termBefore, err); err != nil {
			events = nil
		} else {
			events = filterReadyPointersCursor(events, req.HasAfterCursor, req.AfterPointerHash)
			events, truncated = truncateReadyPointers(events, queueBulkResponseMaxBytes())
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, _, err := n.validateQueueShardDirect(req.Header, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueMutateItemByIDResp(QueueMutateItemByIDResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			return qTbl.MutateItemByID(ctx, req.Req)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, termBefore, err := n.validateQueueShardByGroup(req.Header, req.ScopeL4, false)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueGetSingletonResp(QueueGetSingletonResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var (
			gid   [16]byte
			found bool
		)
		err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
			var gErr error
			gid, found, gErr = qTbl.GetSingletonRunID(req.ScopeL4, req.KeyHash)
			return gErr
		})
		if err = recheckRead(ms, termBefore, err); err != nil {
			gid = [16]byte{}
			found = false
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, _, _, err := n.validateQueueShardByGroup(req.Header, req.Req.ScopeL4, true)
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueReleaseSingletonResp(QueueReleaseSingletonResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		var (
			prevGID  [16]byte
			released bool
		)
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			var rErr error
			prevGID, released, rErr = qTbl.ReleaseSingleton(ctx, req.Req)
			return rErr
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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
			ms, _, termBefore, err = n.validateQueueShardByGroup(req.Header, req.ScopeL4, false)
		} else {
			ms, _, termBefore, err = n.validateQueueShardDirect(req.Header, false)
		}
		out.ms = ms
		if err != nil {
			out.wireErr = err
			b, encErr := EncodeQueueInspectRunResp(QueueInspectRunResp{Err: EncodeWireError(err)})
			return msgID, b, out, encErr
		}
		// a follower table can lag its WAL.  the read must start and end while
		// this replica is an open primary, or a stale "no jobs" answer for a run
		// that still has jobs can reach the finalize job during a promotion.
		var res stqueue.InspectRunResp
		err = recheckRead(ms, termBefore, nil)
		if err == nil {
			err = ms.queue.WithTable(func(qTbl *queueengine.Table) error {
				var inspErr error
				res, inspErr = qTbl.InspectTrackedRun(req.ScopeL4, req.GroupID)
				return inspErr
			})
		}
		if err = recheckRead(ms, termBefore, err); err != nil {
			res = stqueue.InspectRunResp{}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		var (
			ms         *mountedShard
			tbl        *Table
			termBefore uint64
		)
		if req.Req.Park != nil {
			out.attributeQueue(req.Req.Park.Pointer.Scope)
			ms, tbl, termBefore, err = n.validateQueueShardByGroup(req.Header, req.Req.Park.Pointer.Scope.L4, false)
		} else {
			ms, tbl, termBefore, err = n.validateQueueShardDirect(req.Header, false)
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
		for i := range req.Req.Items {
			tok := req.Req.Items[i].LeaseToken
			if tok == 0 {
				continue
			}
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
		var res stqueue.ConfirmLeaseBatchResp
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			var opErr error
			res, opErr = qTbl.ConfirmLeaseBatch(ctx, req.Req)
			return opErr
		})
		if err == nil {
			if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
				err = rErr
				res = stqueue.ConfirmLeaseBatchResp{}
			}
		}
		err = n.mapFencedError(req.Header.ShardID, err)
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
		ms, tbl, _, err := n.validateQueueShardDirect(req.Header, true)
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
		for i := range req.Req.Items {
			tok := req.Req.Items[i].LeaseToken
			if tok == 0 {
				continue
			}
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
		var res stqueue.AckLeaseBatchResp
		err = ms.queue.withMutation(ctx, func(ctx context.Context, qTbl *queueengine.Table) error {
			var opErr error
			res, opErr = qTbl.AckLeaseBatch(ctx, req.Req)
			return opErr
		})
		err = n.mapFencedError(req.Header.ShardID, err)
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

// isEnqueueBatchShardErr reports whether an enqueue error represents a shard,
// replication, overload, or context failure rather than a per-item logical
// rejection (such as duplicate, singleton conflict, canceled, or invalid arg).
func isEnqueueBatchShardErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, stqueue.ErrDuplicateItem) ||
		errors.Is(err, stqueue.ErrIdempotentDuplicate) ||
		errors.Is(err, stqueue.ErrSingletonExists) ||
		errors.Is(err, stqueue.ErrCanceled) ||
		errors.Is(err, stqueue.ErrInvalidArg) {
		return false
	}
	return true
}

// enqueueBatchUnattemptedTailErr returns a retryable non-unknown error for
// unattempted tail items after an earlier item failed with
// ErrMutationOutcomeUnknown, so callers can safely retry the unattempted tail.
func (n *Node) enqueueBatchUnattemptedTailErr(ctx context.Context, ms *mountedShard, shardID uint32) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if ms != nil && ms.replica != nil {
		if pwErr := ms.replica.CheckPrimaryWrite(); pwErr != nil {
			return pwErr
		}
	}
	return n.mapFencedError(shardID, stqueue.ErrFenced)
}

func wakeGroupScope(req stqueue.WakeGroupReq) [16]byte {
	var zero [16]byte
	if req.Pointer != nil && req.Pointer.Scope.L4 != zero {
		return req.Pointer.Scope.L4
	}
	return req.GroupScope
}

func truncatePeekPointerItems(items []stqueue.StoredItem, maxBytes int) ([]stqueue.StoredItem, bool) {
	if len(items) <= 1 {
		return items, false
	}
	total := queuePeekPointerRespHeaderBytes
	for i := range items {
		sz := queueStoredItemWireSize(&items[i])
		if i >= 1 && total+sz > maxBytes {
			return items[:i], true
		}
		total += sz
	}
	return items, false
}

func truncateListPointers(ptrs []stqueue.PointerSummary, maxBytes int) ([]stqueue.PointerSummary, bool) {
	if len(ptrs) <= 1 {
		return ptrs, false
	}
	total := queueListPointersRespHeaderBytes
	for i := range ptrs {
		if i >= 1 && total+queuePointerSummaryWireSize > maxBytes {
			return ptrs[:i], true
		}
		total += queuePointerSummaryWireSize
	}
	return ptrs, false
}

func truncateReadyPointers(events []stqueue.ReadyEvent, maxBytes int) ([]stqueue.ReadyEvent, bool) {
	if len(events) <= 1 {
		return events, false
	}
	total := queueReadyPointersRespHeaderBytes
	for i := range events {
		if i >= 1 && total+queueReadyEventWireSize > maxBytes {
			return events[:i], true
		}
		total += queueReadyEventWireSize
	}
	return events, false
}

func filterListPointersCursor(ptrs []stqueue.PointerSummary, hasCursor bool, afterHash [16]byte) []stqueue.PointerSummary {
	if len(ptrs) == 0 {
		return ptrs
	}
	slices.SortFunc(ptrs, func(a, b stqueue.PointerSummary) int {
		ha := a.Pointer.PointerHash()
		hb := b.Pointer.PointerHash()
		return bytes.Compare(ha[:], hb[:])
	})
	if !hasCursor {
		return ptrs
	}
	idx := sort.Search(len(ptrs), func(i int) bool {
		h := ptrs[i].Pointer.PointerHash()
		return bytes.Compare(h[:], afterHash[:]) > 0
	})
	return ptrs[idx:]
}

func filterReadyPointersCursor(events []stqueue.ReadyEvent, hasCursor bool, afterHash [16]byte) []stqueue.ReadyEvent {
	if len(events) == 0 {
		return events
	}
	slices.SortFunc(events, func(a, b stqueue.ReadyEvent) int {
		ha := a.Pointer.PointerHash()
		hb := b.Pointer.PointerHash()
		return bytes.Compare(ha[:], hb[:])
	})
	if !hasCursor {
		return events
	}
	idx := sort.Search(len(events), func(i int) bool {
		h := events[i].Pointer.PointerHash()
		return bytes.Compare(h[:], afterHash[:]) > 0
	})
	return events[idx:]
}

func filterItemsByGroupCursor(items []stqueue.GroupJobSummary, hasCursor bool, afterKey stqueue.ItemKey) []stqueue.GroupJobSummary {
	if len(items) == 0 {
		return items
	}
	slices.SortFunc(items, func(a, b stqueue.GroupJobSummary) int {
		return bytes.Compare(a.ItemIDHash[:], b.ItemIDHash[:])
	})
	if !hasCursor {
		return items
	}
	idx := sort.Search(len(items), func(i int) bool {
		return bytes.Compare(items[i].ItemIDHash[:], afterKey[:]) > 0
	})
	return items[idx:]
}

func truncateItemsByGroup(items []stqueue.GroupJobSummary, maxBytes int) ([]stqueue.GroupJobSummary, bool) {
	if len(items) <= 1 {
		return items, false
	}
	total := queueItemsByGroupRespHeaderBytes
	for i := range items {
		if i >= 1 && total+queueGroupJobSummaryWireSize > maxBytes {
			return items[:i], true
		}
		total += queueGroupJobSummaryWireSize
	}
	return items, false
}

func trimTopKeySliceToBudget(entries []stqueue.TopKeyEntry, budget int) ([]stqueue.TopKeyEntry, int) {
	if len(entries) == 0 || budget <= 4 {
		return nil, 4
	}
	used := 4
	for i := range entries {
		sz := queueTopKeyEntryMinWireSize + len(entries[i].KeySample)
		if used+sz > budget {
			return entries[:i], used
		}
		used += sz
	}
	return entries, used
}

func trimBucketRankingSliceToBudget(entries []stqueue.BucketRankingEntry, budget int) ([]stqueue.BucketRankingEntry, int) {
	if len(entries) == 0 || budget <= 4 {
		return nil, 4
	}
	used := 4
	for i := range entries {
		sz, err := bucketRankingEntryWireSize(&entries[i])
		if err != nil || used+sz > budget {
			return entries[:i], used
		}
		used += sz
	}
	return entries, used
}

func boundBucketInspection(ins *stqueue.BucketInspection, maxBytes int) {
	if ins == nil || maxBytes <= 0 {
		return
	}
	// WireError(2) + Found(1) + BucketRankingEntry + Priority(2) + Paused(1)
	fixed := 2 + 1 + queueBucketRankingMinWireSize - 4 + len(ins.BurndownSource) + 2 + 1
	budget := maxBytes - fixed
	if budget < 4 {
		ins.TopKeys = nil
		return
	}
	ins.TopKeys, _ = trimTopKeySliceToBudget(ins.TopKeys, budget)
}

func boundClientDeathSnapshot(snap *stqueue.ClientDeathSnapshot, maxBytes int) {
	if snap == nil || maxBytes <= 0 {
		return
	}
	// Reserve header (WireError(2) + 4 slice counts = 18 bytes).
	rem := maxBytes - 2
	if rem < 16 {
		snap.TopDeadClients = nil
		snap.TopProvisionalDeathClients = nil
		snap.TopZombieClients = nil
		snap.Clients = nil
		return
	}
	var used int
	snap.TopDeadClients, used = trimTopKeySliceToBudget(snap.TopDeadClients, max(rem/4, 4))
	rem -= used
	snap.TopProvisionalDeathClients, used = trimTopKeySliceToBudget(snap.TopProvisionalDeathClients, max(rem/3, 4))
	rem -= used
	snap.TopZombieClients, used = trimTopKeySliceToBudget(snap.TopZombieClients, max(rem/2, 4))
	rem -= used
	if rem <= 4 {
		snap.Clients = nil
		return
	}
	used = 4
	for i := range snap.Clients {
		sz := queueClientDeathEntryMinWireSize + len(snap.Clients[i].ClientID)
		if used+sz > rem {
			snap.Clients = snap.Clients[:i]
			return
		}
		used += sz
	}
}

func boundTelemetrySnapshot(s *stqueue.TopKSnapshot, maxBytes int, includeLatency bool) {
	if s == nil || maxBytes <= 0 {
		return
	}
	// Fixed header size of QueueTelemetrySnapshotResp (WireError(2) + fixed scalars + HLL + histograms + 10 slice counts).
	fixed := 2 + 8 + stqueue.HLLRegisters + 8*5 + 5*16*8 + 10*4
	if includeLatency {
		fixed += queueLatencyHeaderWireSize
	}
	if maxBytes <= fixed {
		s.TopAccounts = nil
		s.TopEnvs = nil
		s.TopFunctions = nil
		s.TopHotKeys = nil
		s.TopDeadClients = nil
		s.TopBucketsByDepth = nil
		s.TopBucketsByCardinality = nil
		s.TopBucketsByBurndown = nil
		s.EnvLittlesLaw = nil
		s.FunctionLittlesLaw = nil
		s.LatencyPartial = s.LatencyPartial || len(s.Latency) > 0
		s.Latency = nil
		return
	}
	rem := maxBytes - fixed

	trimFixed := func(n, elemSize int) int {
		if n <= 0 || elemSize <= 0 || rem <= 0 {
			return 0
		}
		maxN := rem / elemSize
		if n > maxN {
			n = maxN
		}
		rem -= n * elemSize
		return n
	}

	s.TopAccounts = s.TopAccounts[:trimFixed(len(s.TopAccounts), queueAccountTrafficWireSize)]
	s.TopEnvs = s.TopEnvs[:trimFixed(len(s.TopEnvs), queueEnvTrafficWireSize)]
	s.TopFunctions = s.TopFunctions[:trimFixed(len(s.TopFunctions), queueFunctionTrafficWireSize)]
	s.TopHotKeys = s.TopHotKeys[:trimFixed(len(s.TopHotKeys), queueHotKeyTrafficWireSize)]

	usedClients := 0
	for i := range s.TopDeadClients {
		sz := queueClientTrafficMinWireSize + len(s.TopDeadClients[i].ClientID)
		if usedClients+sz > rem {
			s.TopDeadClients = s.TopDeadClients[:i]
			break
		}
		usedClients += sz
	}
	rem -= usedClients

	var used int
	s.TopBucketsByDepth, used = trimBucketRankingSliceToBudget(s.TopBucketsByDepth, rem+4)
	rem -= max(used-4, 0)
	s.TopBucketsByCardinality, used = trimBucketRankingSliceToBudget(s.TopBucketsByCardinality, rem+4)
	rem -= max(used-4, 0)
	s.TopBucketsByBurndown, used = trimBucketRankingSliceToBudget(s.TopBucketsByBurndown, rem+4)
	rem -= max(used-4, 0)

	s.EnvLittlesLaw = s.EnvLittlesLaw[:trimFixed(len(s.EnvLittlesLaw), queueLittlesLawWireSize)]
	s.FunctionLittlesLaw = s.FunctionLittlesLaw[:trimFixed(len(s.FunctionLittlesLaw), queueLittlesLawWireSize)]
	if n := trimFixed(len(s.Latency), queueScopeLatencyWireSize); n < len(s.Latency) {
		s.LatencyPartial = true
		s.Latency = s.Latency[:n]
	}
}
