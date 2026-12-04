package cluster

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	"github.com/inngest/inngest/pkg/statestore/kvstore/kvpebble"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

const (
	// DefaultKVCacheBytes is the default shared Pebble cache size per node (1 GiB).
	DefaultKVCacheBytes int64 = 1 << 30
	// DefaultKVMemTableBytes is the default per-shard Pebble memtable size (20 MiB).
	DefaultKVMemTableBytes int = 20 << 20
	// DefaultKVOverlayBytes is the default per-shard KV overlay memory budget (64 MiB).
	DefaultKVOverlayBytes int64 = 64 << 20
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
	DefaultKVSweepBatchLimit = 256
)

func (c NodeConfig) validateKVConfig() error {
	if c.KVCacheBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.KVCacheBytes must be >= 0 (got %d): %w", c.KVCacheBytes, statestore.ErrInvalidArg)
	}
	if c.KVMemTableBytes < 0 {
		return fmt.Errorf("cluster: NodeConfig.KVMemTableBytes must be >= 0 (got %d): %w", c.KVMemTableBytes, statestore.ErrInvalidArg)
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
	return nil
}

func (c NodeConfig) withKVDefaults() NodeConfig {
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
	return c
}

// KVShard returns the mounted *KVShard for a KV shard, or nil if not hosted
// here or if shardID is not a KV shard.
func (n *Node) KVShard(shardID uint32) *KVShard {
	n.mu.RLock()
	ms := n.replicas[shardID]
	n.mu.RUnlock()
	if ms == nil {
		return nil
	}
	return ms.kv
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

func (n *Node) mountKVShard(sr ShardRow, kvFS sys.FileStore, ms *mountedShard, repCfg *ReplicaConfig) error {
	var backend KVSnapshotEngine
	if n.cfg.KVUseMemEngine || (n.cfg.DataDir == "" && n.cfg.KVPebbleFS == nil) {
		if kvFS != nil {
			backend = NewMemKVSnapshotterWithFS(nil, kvFS)
		} else {
			backend = NewMemKVSnapshotter(nil)
		}
	} else {
		pfs := n.cfg.KVPebbleFS
		if pfs == nil {
			pfs = vfs.Default
		}
		var kvDir string
		if n.cfg.DataDir != "" {
			kvDir = filepath.Join(n.cfg.DataDir, fmt.Sprintf("shard-%d", sr.ShardID), "kv")
		} else {
			kvDir = fmt.Sprintf("shard-%d/kv", sr.ShardID)
		}
		if err := pfs.MkdirAll(pfs.PathDir(kvDir), 0o755); err != nil {
			return fmt.Errorf("cluster: mkdir kv parent dir for shard %d: %w", sr.ShardID, err)
		}
		sharedCache := n.getOrCreateKVCache()
		var err error
		backend, err = NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           kvDir,
			FS:            pfs,
			Cache:         sharedCache,
			MemTableBytes: uint64(n.cfg.KVMemTableBytes),
		})
		if err != nil {
			return fmt.Errorf("cluster: create kv pebble snapshotter shard %d: %w", sr.ShardID, err)
		}
	}

	var w *wal.WAL
	if n.walCoord != nil {
		w = n.walCoord.WAL()
	}
	kvShard, err := OpenKVShard(KVShardConfig{
		ShardID:              sr.ShardID,
		Clock:                n.clock,
		WALCoord:             n.walCoord,
		WAL:                  w,
		Backend:              backend,
		CommitTracking:       true,
		StartFenced:          true,
		DeferEngineApply:     true,
		OverlayBytes:         n.cfg.KVOverlayBytes,
		OverlayPressureBytes: n.cfg.KVOverlayPressureBytes,
		OnOverlayPressure:    n.signalKVCommitPersist,
	})
	if err != nil {
		return fmt.Errorf("cluster: open kv shard %d: %w", sr.ShardID, err)
	}

	ms.kv = kvShard
	ms.store = kvShard
	ms.snap = kvShard
	repCfg.Store = kvShard
	return nil
}

func (n *Node) signalKVCommitPersist() {
	select {
	case n.kvPersistWakeCh <- struct{}{}:
	default:
	}
}

// PersistKVCommitsNow executes one synchronous node-wide KV commit-persistence
// and apply-notification pass. It persists all shards' recorded committed LSNs
// in a single WAL.PersistCommittedAll call (performing zero I/O when nothing
// advanced) and wakes every mounted KV shard that still has pending apply work
// or a recorded apply error.
func (n *Node) PersistKVCommitsNow() error {
	var persistErr error
	if n.walCoord != nil {
		if w := n.walCoord.WAL(); w != nil {
			if err := w.PersistCommittedAll(); err != nil && !errors.Is(err, wal.ErrWALClosed) {
				persistErr = err
			}
		}
	}

	n.mu.RLock()
	if n.closed {
		n.mu.RUnlock()
		return persistErr
	}
	kvShards := make([]*KVShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		if ms.kv != nil {
			kvShards = append(kvShards, ms.kv)
		}
	}
	n.mu.RUnlock()

	for _, kv := range kvShards {
		if kv.HasPendingApply() {
			kv.NotifyPersistedCommit()
		}
	}
	return persistErr
}

// kvCommitPersistLoop runs a single node-wide commit-persister goroutine that
// batches wal.ckpt persistence across all mounted shards on a periodic tick or
// rate-limited early wake from KV overlay pressure.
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

	var (
		hasPersisted    bool
		lastPersistMono time.Duration
	)
	runPass := func() {
		_ = n.PersistKVCommitsNow()
		lastPersistMono = n.clock.MonoNow()
		hasPersisted = true
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-periodicCh:
			cancelEarly()
			runPass()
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
			runPass()
		case <-n.kvPersistWakeCh:
			if hasPersisted {
				elapsed := n.clock.MonoNow() - lastPersistMono
				if elapsed < n.cfg.KVCommitPersistMinInterval {
					scheduleEarly(n.cfg.KVCommitPersistMinInterval - elapsed)
					continue
				}
			}
			cancelEarly()
			runPass()
		}
	}
}

// kvSweepLoop periodically sweeps expired KV keys on every mounted KV shard
// where this node is the open, unfenced primary.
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
	for {
		select {
		case <-ctx.Done():
			return
		case <-tickCh:
			n.sweepMountedKVShards(ctx, cursors)
			scheduleNext()
		}
	}
}

func (n *Node) sweepMountedKVShards(ctx context.Context, cursors map[uint32][]byte) {
	n.mu.RLock()
	if n.closed {
		n.mu.RUnlock()
		return
	}
	shards := make([]*mountedShard, 0, len(n.replicas))
	mountedIDs := make(map[uint32]struct{}, len(n.replicas))
	for id, ms := range n.replicas {
		if ms.kv != nil {
			shards = append(shards, ms)
			mountedIDs[id] = struct{}{}
		}
	}
	n.mu.RUnlock()

	for id := range cursors {
		if _, ok := mountedIDs[id]; !ok {
			delete(cursors, id)
		}
	}

	for _, ms := range shards {
		if ctx.Err() != nil {
			return
		}
		if ms.replica == nil || ms.replica.Mode() != ModePrimary || !ms.replica.IsOpen() || ms.kv.IsFenced() || ms.replica.CheckPrimaryWrite() != nil {
			delete(cursors, ms.shardID)
			continue
		}
		tbl := ms.kv.Table()
		if tbl == nil {
			continue
		}
		next, _, err := tbl.Sweep(ctx, cursors[ms.shardID], n.cfg.KVSweepBatchLimit)
		if err != nil {
			if errors.Is(err, engine.ErrFenced) || errors.Is(err, ErrNotPrimary) || errors.Is(err, engine.ErrEngineClosed) {
				delete(cursors, ms.shardID)
			}
			continue
		}
		if next == nil {
			delete(cursors, ms.shardID)
		} else {
			cursors[ms.shardID] = next
		}
	}
}

func (n *Node) validateKVShardAccess(hdr ClientHeader, key kvstore.Key, isWrite bool) (*mountedShard, *Table, error) {
	tbl := n.currentTable()
	var tableVer uint64
	if tbl != nil {
		tableVer = tbl.Version
		if expected, ok := tbl.RouteKVKey(key); ok && expected.ShardID != hdr.ShardID {
			return nil, tbl, &WrongShardError{
				ShardID:         hdr.ShardID,
				ExpectedShardID: expected.ShardID,
				TableVersion:    tableVer,
				Reason:          "kv key routes to a different shard",
			}
		}
	}

	n.mu.RLock()
	ms := n.replicas[hdr.ShardID]
	n.mu.RUnlock()
	if ms == nil || ms.kv == nil {
		var expectedID uint32
		if tbl != nil {
			if expected, ok := tbl.RouteKVKey(key); ok {
				expectedID = expected.ShardID
			}
		}
		return nil, tbl, &WrongShardError{
			ShardID:         hdr.ShardID,
			ExpectedShardID: expectedID,
			TableVersion:    tableVer,
			Reason:          "kv shard not mounted on node",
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

func (n *Node) handleKVClientRPC(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	switch msgID {
	case MsgKVGet:
		req, err := DecodeKVGetReq(payload)
		if err != nil {
			b, encErr := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateKVShardAccess(req.Header, req.Key, false)
		if err != nil {
			b, encErr := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		kvTbl := ms.kv.Table()
		if kvTbl == nil {
			b, encErr := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(engine.ErrEngineClosed)})
			return msgID, b, encErr
		}
		meta, val, err := kvTbl.Get(ctx, req.Key, nil)
		if err = recheckRead(ms, err); err != nil {
			meta = kvstore.Meta{}
			val = nil
		}
		b, encErr := EncodeKVGetResp(KVGetResp{
			Err:   EncodeWireError(n.mapFencedError(req.Header.ShardID, err)),
			Meta:  meta,
			Value: val,
		})
		return msgID, b, encErr

	case MsgKVSet:
		req, err := DecodeKVSetReq(payload)
		if err != nil {
			b, encErr := EncodeKVSetResp(KVSetResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		if err != nil {
			b, encErr := EncodeKVSetResp(KVSetResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		kvTbl := ms.kv.Table()
		if kvTbl == nil {
			b, encErr := EncodeKVSetResp(KVSetResp{Err: EncodeWireError(engine.ErrEngineClosed)})
			return msgID, b, encErr
		}
		meta, err := kvTbl.Set(ctx, kvstore.SetReq{
			Key:         req.Key,
			Value:       req.Value,
			Expected:    req.Expected,
			TTL:         req.TTL,
			ExpiresAtMS: req.ExpiresAtMS,
		})
		b, encErr := EncodeKVSetResp(KVSetResp{
			Err:  EncodeWireError(n.mapFencedError(req.Header.ShardID, err)),
			Meta: meta,
		})
		return msgID, b, encErr

	case MsgKVDelete:
		req, err := DecodeKVDeleteReq(payload)
		if err != nil {
			b, encErr := EncodeKVDeleteResp(KVDeleteResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		if err != nil {
			b, encErr := EncodeKVDeleteResp(KVDeleteResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		kvTbl := ms.kv.Table()
		if kvTbl == nil {
			b, encErr := EncodeKVDeleteResp(KVDeleteResp{Err: EncodeWireError(engine.ErrEngineClosed)})
			return msgID, b, encErr
		}
		err = kvTbl.Delete(ctx, kvstore.DeleteReq{
			Key:                 req.Key,
			Expected:            req.Expected,
			ExpectedExpiresAtMS: req.ExpectedExpiresAtMS,
		})
		b, encErr := EncodeKVDeleteResp(KVDeleteResp{
			Err: EncodeWireError(n.mapFencedError(req.Header.ShardID, err)),
		})
		return msgID, b, encErr

	case MsgKVExtend:
		req, err := DecodeKVExtendReq(payload)
		if err != nil {
			b, encErr := EncodeKVExtendResp(KVExtendResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		if err != nil {
			b, encErr := EncodeKVExtendResp(KVExtendResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		kvTbl := ms.kv.Table()
		if kvTbl == nil {
			b, encErr := EncodeKVExtendResp(KVExtendResp{Err: EncodeWireError(engine.ErrEngineClosed)})
			return msgID, b, encErr
		}
		err = kvTbl.Extend(ctx, req.Key, req.ExpiresAtMS)
		b, encErr := EncodeKVExtendResp(KVExtendResp{
			Err: EncodeWireError(n.mapFencedError(req.Header.ShardID, err)),
		})
		return msgID, b, encErr

	case MsgKVListPush:
		req, err := DecodeKVListPushReq(payload)
		if err != nil {
			b, encErr := EncodeKVListPushResp(KVListPushResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		if err != nil {
			b, encErr := EncodeKVListPushResp(KVListPushResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		kvTbl := ms.kv.Table()
		if kvTbl == nil {
			b, encErr := EncodeKVListPushResp(KVListPushResp{Err: EncodeWireError(engine.ErrEngineClosed)})
			return msgID, b, encErr
		}
		pushed, err := kvTbl.Push(ctx, kvstore.PushReq{
			Key:         req.Key,
			Item:        req.Item,
			Overwrite:   req.Overwrite,
			MaxItems:    req.MaxItems,
			MaxBytes:    req.MaxBytes,
			TTL:         req.TTL,
			ExpiresAtMS: req.ExpiresAtMS,
		})
		b, encErr := EncodeKVListPushResp(KVListPushResp{
			Err:    EncodeWireError(n.mapFencedError(req.Header.ShardID, err)),
			Pushed: pushed,
		})
		return msgID, b, encErr

	case MsgKVListPeek:
		req, err := DecodeKVListPeekReq(payload)
		if err != nil {
			b, encErr := EncodeKVListPeekResp(KVListPeekResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateKVShardAccess(req.Header, req.Key, false)
		if err != nil {
			b, encErr := EncodeKVListPeekResp(KVListPeekResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		kvTbl := ms.kv.Table()
		if kvTbl == nil {
			b, encErr := EncodeKVListPeekResp(KVListPeekResp{Err: EncodeWireError(engine.ErrEngineClosed)})
			return msgID, b, encErr
		}
		items, err := kvTbl.Peek(ctx, req.Key, req.Limit, req.MaxSeq)
		if err = recheckRead(ms, err); err != nil {
			items = nil
		}
		b, encErr := EncodeKVListPeekResp(KVListPeekResp{
			Err:   EncodeWireError(n.mapFencedError(req.Header.ShardID, err)),
			Items: items,
		})
		return msgID, b, encErr

	case MsgKVListRemove:
		req, err := DecodeKVListRemoveReq(payload)
		if err != nil {
			b, encErr := EncodeKVListRemoveResp(KVListRemoveResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		if err != nil {
			b, encErr := EncodeKVListRemoveResp(KVListRemoveResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		kvTbl := ms.kv.Table()
		if kvTbl == nil {
			b, encErr := EncodeKVListRemoveResp(KVListRemoveResp{Err: EncodeWireError(engine.ErrEngineClosed)})
			return msgID, b, encErr
		}
		err = kvTbl.Remove(ctx, kvstore.RemoveReq{
			Key:         req.Key,
			IDs:         req.IDs,
			TTL:         req.TTL,
			ExpiresAtMS: req.ExpiresAtMS,
		})
		b, encErr := EncodeKVListRemoveResp(KVListRemoveResp{
			Err: EncodeWireError(n.mapFencedError(req.Header.ShardID, err)),
		})
		return msgID, b, encErr

	case MsgKVListClear:
		req, err := DecodeKVListClearReq(payload)
		if err != nil {
			b, encErr := EncodeKVListClearResp(KVListClearResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateKVShardAccess(req.Header, req.Key, true)
		if err != nil {
			b, encErr := EncodeKVListClearResp(KVListClearResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		kvTbl := ms.kv.Table()
		if kvTbl == nil {
			b, encErr := EncodeKVListClearResp(KVListClearResp{Err: EncodeWireError(engine.ErrEngineClosed)})
			return msgID, b, encErr
		}
		err = kvTbl.Clear(ctx, req.Key)
		b, encErr := EncodeKVListClearResp(KVListClearResp{
			Err: EncodeWireError(n.mapFencedError(req.Header.ShardID, err)),
		})
		return msgID, b, encErr

	case MsgKVListStat:
		req, err := DecodeKVListStatReq(payload)
		if err != nil {
			b, encErr := EncodeKVListStatResp(KVListStatResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		ms, _, err := n.validateKVShardAccess(req.Header, req.Key, false)
		if err != nil {
			b, encErr := EncodeKVListStatResp(KVListStatResp{Err: EncodeWireError(err)})
			return msgID, b, encErr
		}
		kvTbl := ms.kv.Table()
		if kvTbl == nil {
			b, encErr := EncodeKVListStatResp(KVListStatResp{Err: EncodeWireError(engine.ErrEngineClosed)})
			return msgID, b, encErr
		}
		stat, err := kvTbl.Stat(ctx, req.Key)
		if err = recheckRead(ms, err); err != nil {
			stat = kvstore.ListStat{}
		}
		b, encErr := EncodeKVListStatResp(KVListStatResp{
			Err:  EncodeWireError(n.mapFencedError(req.Header.ShardID, err)),
			Stat: stat,
		})
		return msgID, b, encErr

	default:
		return msgID, EncodeErrorResp(fmt.Errorf("%w: unsupported kv client msgID %d", ErrInvalidMessage, msgID)), nil
	}
}
