package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/engine"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

const (
	// DefaultQueueColdIndexMemTableBytes is the default Pebble memtable size
	// for each mounted queue shard's PebbleColdIndex (4 MiB).
	DefaultQueueColdIndexMemTableBytes int = stqueue.DefaultColdIndexMemTableBytes
	// MinQueueColdIndexMemTableBytes is the minimum allowed per-shard queue
	// PebbleColdIndex memtable size (1 MiB) when explicitly configured.
	MinQueueColdIndexMemTableBytes int64 = 1 << 20
	// MaxQueueColdIndexMemTableBytes is the maximum allowed per-shard queue
	// PebbleColdIndex memtable size (< 4 GiB).
	MaxQueueColdIndexMemTableBytes int64 = (4 << 30) - 1
	// DefaultQueueOverlayBytes is the default per-shard queue overlay memory
	// budget (64 MiB).
	DefaultQueueOverlayBytes int64 = stqueue.DefaultOverlayBytes
	// DefaultQueueLeaderInterval is the default interval between primary queue
	// promotion, unpark, scavenge, and ReadyHub deferral passes.
	DefaultQueueLeaderInterval = 50 * time.Millisecond
	// DefaultQueueMaintInterval is the default interval between all-replica
	// cold storage maintenance passes.
	DefaultQueueMaintInterval = 1 * time.Second
	// DefaultClaimWorkLimit is the default node-wide concurrent ClaimWork
	// long-poll admission limit (D8).
	DefaultClaimWorkLimit = 512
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
	return c
}

// QueueShard returns the mounted *QueueShard for a queue shard, or nil if not
// hosted here or if shardID is not a queue shard.
func (n *Node) QueueShard(shardID uint32) *QueueShard {
	n.mu.RLock()
	ms := n.replicas[shardID]
	n.mu.RUnlock()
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
// because the node-wide ClaimWorkLimit was reached (Stage 5 D8).
func (n *Node) ClaimWorkLimitRejected() uint64 {
	return n.claimWorkRejected.Load()
}

func (n *Node) mountQueueShard(sr ShardRow, coldFS, _ sys.FileStore, ms *mountedShard, repCfg *ReplicaConfig) error {
	useMemColdIdx := n.cfg.QueueUseMemColdIndex || (n.cfg.DataDir == "" && n.cfg.QueuePebbleFS == nil)
	if !useMemColdIdx {
		kvCount, queueCount := n.mountedPebbleCounts()
		if err := ValidateSharedPebbleCacheBudget(
			n.cfg.KVCacheBytes,
			n.cfg.KVMinBlockCacheBytes,
			kvCount,
			int64(n.cfg.KVMemTableBytes),
			queueCount+1,
			int64(n.cfg.QueueColdIndexMemTableBytes),
		); err != nil {
			return fmt.Errorf("cluster: mount queue shard %d: %w", sr.ShardID, err)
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
			SyncIO: false,
		})
	} else {
		if coldFS == nil {
			return fmt.Errorf("cluster: mount queue shard %d requires cold FileStore unless QueueUseMemCold is set: %w", sr.ShardID, statestore.ErrInvalidArg)
		}
		coldStore, err = coldqueue.Open(coldqueue.Options{
			FS:     coldFS,
			Clock:  n.clock,
			SyncIO: true,
		})
	}
	if err != nil {
		return fmt.Errorf("cluster: open queue cold store shard %d: %w", sr.ShardID, err)
	}

	var (
		coldIdx  stqueue.ColdIndex
		isPebble bool
	)
	if useMemColdIdx {
		coldIdx = stqueue.NewMemColdIndex()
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
		if err := syncVFSDir(pfs, parentDir); err != nil {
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
		coldIdx, err = stqueue.OpenPebbleColdIndex(stqueue.PebbleColdIndexOptions{
			Dir:           idxDir,
			FS:            pfs,
			Cache:         sharedCache,
			MemTableBytes: uint64(n.cfg.QueueColdIndexMemTableBytes),
		})
		if err != nil {
			_ = coldStore.Close()
			return fmt.Errorf("cluster: open queue pebble cold index shard %d: %w", sr.ShardID, err)
		}
		isPebble = true
	}

	var w *wal.WAL
	if n.walCoord != nil {
		w = n.walCoord.WAL()
	}

	qCfg := QueueShardConfig{
		ShardID:              sr.ShardID,
		VShard:               coldqueue.VShardID(sr.ShardID),
		Clock:                n.clock,
		WALCoord:             n.walCoord,
		WAL:                  w,
		ColdStore:            coldStore,
		ColdIndex:            coldIdx,
		StartFenced:          true,
		CommitTracking:       true,
		DeferApply:           true,
		LeaseTokenPrefix:     stqueue.LeaseTokenPrefixForShard(sr.ShardID),
		OnOverlayPressure:    n.signalCommitPersist,
		OverlayBytes:         n.cfg.QueueOverlayBytes,
		OverlayPressureBytes: n.cfg.QueueOverlayPressureBytes,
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
		if opts.MaxKHot > 0 {
			qCfg.MaxKHot = opts.MaxKHot
		}
		if opts.MinKHot > 0 {
			qCfg.MinKHot = opts.MinKHot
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
	ms.store = qShard
	ms.snap = qShard
	repCfg.Store = qShard
	return nil
}

func (n *Node) mountedQueueShards() []*mountedShard {
	n.mu.RLock()
	if n.closed {
		n.mu.RUnlock()
		return nil
	}
	shards := make([]*mountedShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		if ms.queue != nil {
			shards = append(shards, ms)
		}
	}
	n.mu.RUnlock()
	return shards
}

func isIgnorableQueueLoopErr(err error) bool {
	if err == nil {
		return true
	}
	return errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, stqueue.ErrFenced) ||
		errors.Is(err, ErrNotPrimary) ||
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

// queueLeaderLoop periodically promotes due future items, unparks expired
// buckets, scavenges expired leases, and releases expired ReadyHub deferrals
// on every mounted queue shard where this node is the open, unfenced primary.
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

func (n *Node) runQueueLeaderPass(ctx context.Context) {
	shards := n.mountedQueueShards()
	for _, ms := range shards {
		if ctx.Err() != nil {
			return
		}
		if ms.replica == nil || ms.replica.Mode() != ModePrimary || !ms.replica.IsOpen() || ms.queue.IsFenced() || ms.replica.CheckPrimaryWrite() != nil {
			continue
		}
		nowMS := n.clock.NowMS()
		err := ms.queue.WithTable(func(tbl *stqueue.Table) error {
			if _, pErr := tbl.PromoteDue(ctx, nowMS); pErr != nil && !isIgnorableQueueLoopErr(pErr) {
				slog.Warn("cluster: queue PromoteDue failed",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"err", pErr,
				)
			}
			if ctx.Err() != nil || ms.queue.IsFenced() {
				return nil
			}
			if _, uErr := tbl.UnparkExpired(ctx, nowMS); uErr != nil && !isIgnorableQueueLoopErr(uErr) {
				slog.Warn("cluster: queue UnparkExpired failed",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"err", uErr,
				)
			}
			if ctx.Err() != nil || ms.queue.IsFenced() {
				return nil
			}
			if _, sErr := tbl.Scavenge(ctx, stqueue.ScavengeReq{}); sErr != nil && !isIgnorableQueueLoopErr(sErr) {
				slog.Warn("cluster: queue Scavenge failed",
					"node_id", n.cfg.NodeID,
					"shard_id", ms.shardID,
					"err", sErr,
				)
			}
			return nil
		})
		if err != nil && !isIgnorableQueueLoopErr(err) {
			slog.Warn("cluster: queue leader pass failed",
				"node_id", n.cfg.NodeID,
				"shard_id", ms.shardID,
				"err", err,
			)
		}
		if hub := ms.queue.ReadyHub(); hub != nil {
			hub.ReleaseExpiredDeferrals(nowMS)
		}
	}
}

// queueMaintLoop periodically runs bounded cold-storage maintenance
// (MaintainCold using the store-side MinActiveSnapLSN pin watermark per D9) on
// ALL mounted queue shards (both primaries and followers).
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
	shards := n.mountedQueueShards()
	for _, ms := range shards {
		if ctx.Err() != nil {
			return
		}
		if ms.queue == nil || ms.queue.NeedsCatchup() {
			continue
		}
		if _, err := ms.queue.MaintainCold(ctx, n.clock.NowMS()); err != nil && !isIgnorableQueueLoopErr(err) {
			slog.Warn("cluster: queue MaintainCold failed",
				"node_id", n.cfg.NodeID,
				"shard_id", ms.shardID,
				"err", err,
			)
		}
	}
}

// --- Queue Client RPC Validation & Dispatch (128..191) ---

func (n *Node) validateQueueShardByGroup(hdr ClientHeader, groupScope [16]byte, isWrite bool) (*mountedShard, *Table, error) {
	tbl := n.currentTable()
	var tableVer uint64
	if tbl != nil {
		tableVer = tbl.Version
		if expected, ok := tbl.RouteQueueGroup(groupScope); ok && expected.ShardID != hdr.ShardID {
			return nil, tbl, &WrongShardError{
				ShardID:         hdr.ShardID,
				ExpectedShardID: expected.ShardID,
				TableVersion:    tableVer,
				Reason:          "queue group routes to a different shard",
			}
		}
	}

	n.mu.RLock()
	ms := n.replicas[hdr.ShardID]
	n.mu.RUnlock()
	if ms == nil || ms.queue == nil {
		var expectedID uint32
		if tbl != nil {
			if expected, ok := tbl.RouteQueueGroup(groupScope); ok {
				expectedID = expected.ShardID
			}
		}
		return nil, tbl, &WrongShardError{
			ShardID:         hdr.ShardID,
			ExpectedShardID: expectedID,
			TableVersion:    tableVer,
			Reason:          "queue shard not mounted on node",
		}
	}

	if isWrite {
		if err := ms.replica.CheckPrimaryWrite(); err != nil {
			return nil, tbl, err
		}
	} else {
		if err := ms.replica.CheckPrimaryRead(); err != nil {
			return nil, tbl, err
		}
	}
	return ms, tbl, nil
}

func (n *Node) validateQueueShardByLease(hdr ClientHeader, leaseToken uint64, isWrite bool) (*mountedShard, *Table, error) {
	tbl := n.currentTable()
	if leaseToken == 0 {
		return nil, tbl, stqueue.ErrInvalidArg
	}
	var tableVer uint64
	if tbl != nil {
		tableVer = tbl.Version
		if expected, ok := tbl.RouteQueueLease(leaseToken); ok && expected.ShardID != hdr.ShardID {
			return nil, tbl, &WrongShardError{
				ShardID:         hdr.ShardID,
				ExpectedShardID: expected.ShardID,
				TableVersion:    tableVer,
				Reason:          "queue lease token routes to a different shard",
			}
		}
	}
	if tokenShard := stqueue.ShardIDFromLeaseToken(leaseToken); tokenShard != hdr.ShardID {
		return nil, tbl, &WrongShardError{
			ShardID:         hdr.ShardID,
			ExpectedShardID: tokenShard,
			TableVersion:    tableVer,
			Reason:          "queue lease token shard prefix mismatches header shard",
		}
	}

	n.mu.RLock()
	ms := n.replicas[hdr.ShardID]
	n.mu.RUnlock()
	if ms == nil || ms.queue == nil {
		var expectedID uint32
		if tbl != nil {
			if expected, ok := tbl.RouteQueueLease(leaseToken); ok {
				expectedID = expected.ShardID
			}
		}
		return nil, tbl, &WrongShardError{
			ShardID:         hdr.ShardID,
			ExpectedShardID: expectedID,
			TableVersion:    tableVer,
			Reason:          "queue shard not mounted on node",
		}
	}

	if isWrite {
		if err := ms.replica.CheckPrimaryWrite(); err != nil {
			return nil, tbl, err
		}
	} else {
		if err := ms.replica.CheckPrimaryRead(); err != nil {
			return nil, tbl, err
		}
	}
	return ms, tbl, nil
}

func (n *Node) validateQueueShardDirect(hdr ClientHeader, isWrite bool) (*mountedShard, *Table, error) {
	tbl := n.currentTable()
	var tableVer uint64
	if tbl != nil {
		tableVer = tbl.Version
		sr, ok := tbl.Shard(hdr.ShardID)
		if !ok || sr.Kind != ShardKindQueue {
			return nil, tbl, &WrongShardError{
				ShardID:      hdr.ShardID,
				TableVersion: tableVer,
				Reason:       "shard is not a queue shard",
			}
		}
	}

	n.mu.RLock()
	ms := n.replicas[hdr.ShardID]
	n.mu.RUnlock()
	if ms == nil || ms.queue == nil {
		return nil, tbl, &WrongShardError{
			ShardID:      hdr.ShardID,
			TableVersion: tableVer,
			Reason:       "queue shard not mounted on node",
		}
	}

	if isWrite {
		if err := ms.replica.CheckPrimaryWrite(); err != nil {
			return nil, tbl, err
		}
	} else {
		if err := ms.replica.CheckPrimaryRead(); err != nil {
			return nil, tbl, err
		}
	}
	return ms, tbl, nil
}

func (n *Node) handleQueueClientRPC(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	switch msgID {
	case MsgQueueEnqueue:
		req, err := DecodeQueueEnqueueReq(payload)
		if err != nil {
			b, encErr := EncodeQueueEnqueueResp(QueueEnqueueResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		if err != nil {
			b, encErr := EncodeQueueEnqueueResp(QueueEnqueueResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		var res stqueue.EnqueueResp
		err = ms.queue.WithTable(func(qTbl *stqueue.Table) error {
			var opErr error
			res, opErr = qTbl.Enqueue(ctx, req.Req)
			return opErr
		})
		err = n.mapFencedError(req.Header.ShardID, err)
		b, encErr := EncodeQueueEnqueueResp(QueueEnqueueResp{
			Err:             EncodeWireError(err),
			LSN:             res.LSN,
			ItemIDHash:      res.ItemIDHash,
			ExistingGroupID: res.ExistingGroupID,
		})
		return msgID, b, encErr

	case MsgQueueClaimBatch:
		req, err := DecodeQueueClaimBatchReq(payload)
		if err != nil {
			b, encErr := EncodeQueueClaimBatchResp(QueueClaimBatchResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		if err != nil {
			b, encErr := EncodeQueueClaimBatchResp(QueueClaimBatchResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		var res stqueue.ClaimBatchResp
		err = ms.queue.WithTable(func(qTbl *stqueue.Table) error {
			var opErr error
			res, opErr = qTbl.ClaimBatch(ctx, req.Req)
			return opErr
		})
		err = n.mapFencedError(req.Header.ShardID, err)
		b, encErr := EncodeQueueClaimBatchResp(QueueClaimBatchResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		return msgID, b, encErr

	case MsgQueueConfirmLease:
		req, err := DecodeQueueConfirmLeaseReq(payload)
		if err != nil {
			b, encErr := EncodeQueueConfirmLeaseResp(QueueConfirmLeaseResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, true)
		if err != nil {
			b, encErr := EncodeQueueConfirmLeaseResp(QueueConfirmLeaseResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		var expMS int64
		err = ms.queue.WithTable(func(qTbl *stqueue.Table) error {
			var opErr error
			expMS, opErr = qTbl.ConfirmLeaseWithExpiry(ctx, req.Req)
			return opErr
		})
		err = n.mapFencedError(req.Header.ShardID, err)
		b, encErr := EncodeQueueConfirmLeaseResp(QueueConfirmLeaseResp{
			Err:              EncodeWireError(err),
			LeaseExpiresAtMS: expMS,
		})
		return msgID, b, encErr

	case MsgQueueExtendLease:
		req, err := DecodeQueueExtendLeaseReq(payload)
		if err != nil {
			b, encErr := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, true)
		if err != nil {
			b, encErr := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		var expMS int64
		err = ms.queue.WithTable(func(qTbl *stqueue.Table) error {
			var opErr error
			expMS, opErr = qTbl.ExtendLeaseWithExpiry(ctx, req.Req)
			return opErr
		})
		err = n.mapFencedError(req.Header.ShardID, err)
		b, encErr := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{
			Err:              EncodeWireError(err),
			LeaseExpiresAtMS: expMS,
		})
		return msgID, b, encErr

	case MsgQueueAckLease:
		req, err := DecodeQueueAckLeaseReq(payload)
		if err != nil {
			b, encErr := EncodeQueueAckLeaseResp(QueueAckLeaseResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, true)
		if err != nil {
			b, encErr := EncodeQueueAckLeaseResp(QueueAckLeaseResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		err = ms.queue.WithTable(func(qTbl *stqueue.Table) error {
			return qTbl.AckLease(ctx, req.Req)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
		b, encErr := EncodeQueueAckLeaseResp(QueueAckLeaseResp{
			Err: EncodeWireError(err),
		})
		return msgID, b, encErr

	case MsgQueueRequeue:
		req, err := DecodeQueueRequeueReq(payload)
		if err != nil {
			b, encErr := EncodeQueueRequeueResp(QueueRequeueResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, tbl, err := n.validateQueueShardByLease(req.Header, req.Req.LeaseToken, true)
		if err != nil {
			b, encErr := EncodeQueueRequeueResp(QueueRequeueResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		if req.Req.NewPointer != nil && tbl != nil {
			if target, ok := tbl.RouteQueueGroup(req.Req.NewPointer.Scope.L4); ok && target.ShardID != req.Header.ShardID {
				b, encErr := EncodeQueueRequeueResp(QueueRequeueResp{
					Err: EncodeWireError(fmt.Errorf("cluster: requeue NewPointer routes to shard %d, expected %d: %w",
						target.ShardID, req.Header.ShardID, stqueue.ErrInvalidArg)),
				})
				return msgID, b, encErr
			}
		}
		err = ms.queue.WithTable(func(qTbl *stqueue.Table) error {
			return qTbl.Requeue(ctx, req.Req)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
		b, encErr := EncodeQueueRequeueResp(QueueRequeueResp{
			Err: EncodeWireError(err),
		})
		return msgID, b, encErr

	case MsgQueueUnclaimAndPark:
		req, err := DecodeQueueUnclaimAndParkReq(payload)
		if err != nil {
			b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateQueueShardByGroup(req.Header, req.Req.Pointer.Scope.L4, true)
		if err != nil {
			b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		err = ms.queue.WithTable(func(qTbl *stqueue.Table) error {
			return qTbl.UnclaimAndPark(ctx, req.Req)
		})
		err = n.mapFencedError(req.Header.ShardID, err)
		b, encErr := EncodeQueueUnclaimAndParkResp(QueueUnclaimAndParkResp{
			Err: EncodeWireError(err),
		})
		return msgID, b, encErr

	case MsgQueueClaimWork:
		req, err := DecodeQueueClaimWorkReq(payload)
		if err != nil {
			b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		limit := n.cfg.ClaimWorkLimit
		if limit <= 0 {
			limit = DefaultClaimWorkLimit
		}
		if cur := n.claimWorkActive.Add(1); cur > int64(limit) {
			n.claimWorkActive.Add(-1)
			n.claimWorkRejected.Add(1)
			b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{
				Err: EncodeWireError(fmt.Errorf("cluster: node ClaimWork limit %d exceeded: %w", limit, statestore.ErrLimitExceeded)),
			})
			return msgID, b, encErr
		}
		defer n.claimWorkActive.Add(-1)

		ms, _, err := n.validateQueueShardDirect(req.Header, true)
		if err != nil {
			b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}

		cwReq := req.Req
		cwReq.Provisional = true // D5: ClaimWork is always provisional on the wire.
		if cwReq.LeaseTTLMS <= 0 {
			cwReq.LeaseTTLMS = stqueue.DefaultProvisionalLeaseTTL.Milliseconds()
		}
		if cwReq.ShardID == 0 {
			cwReq.ShardID = req.Header.ShardID
		}

		res, err := stqueue.RunClaimWork(ctx, stqueue.ClaimWorkDeps{
			Clock:             n.clock,
			Hub:               ms.queue.ReadyHub(),
			WithTable:         ms.queue.WithTable,
			FenceCh:           ms.queue.FenceCh(),
			CheckPrimaryWrite: ms.replica.CheckPrimaryWrite,
			Replay:            ms.queue.ClaimWorkReplay(),
			Margin:            stqueue.DefaultClaimWorkMargin,
			MaxParkSlice:      stqueue.MaxClaimWorkParkSlice,
		}, cwReq)
		err = n.mapFencedError(req.Header.ShardID, err)
		b, encErr := EncodeQueueClaimWorkResp(QueueClaimWorkResp{
			Err:  EncodeWireError(err),
			Resp: res,
		})
		return msgID, b, encErr

	default:
		return msgID, EncodeErrorResp(fmt.Errorf("%w: unsupported queue client msgID %d", ErrInvalidMessage, msgID)), nil
	}
}
