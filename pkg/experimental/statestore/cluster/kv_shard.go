package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// DefaultMinKVBlockCacheBytes is the minimum block cache headroom reserved for
// SST index, Bloom filter, and hot meta blocks after accounting for active and
// recycled memtables across all KV replicas mounted on a node.
const DefaultMinKVBlockCacheBytes int64 = 256 << 20

// RequiredSharedPebbleCacheBytes returns the minimum shared Pebble cache size
// in bytes needed to fit two memtables (active plus recycled) for every
// mounted KV replica and every mounted Queue PebbleColdIndex replica while
// retaining at least minBlockCacheBytes for index, filter, and hot data blocks.
func RequiredSharedPebbleCacheBytes(
	minBlockCacheBytes int64,
	kvReplicas int, kvMemTableBytes int64,
	queueReplicas int, queueMemTableBytes int64,
) (int64, error) {
	if minBlockCacheBytes < 0 || kvReplicas < 0 || kvMemTableBytes < 0 || queueReplicas < 0 || queueMemTableBytes < 0 {
		return 0, fmt.Errorf(
			"cluster: shared pebble cache budget arguments invalid (minBlock=%d kvReplicas=%d kvMem=%d queueReplicas=%d queueMem=%d): %w",
			minBlockCacheBytes, kvReplicas, kvMemTableBytes, queueReplicas, queueMemTableBytes, statestore.ErrInvalidArg,
		)
	}
	const kvMemTableCountPerShard = int64(pebblepool.KVMemTableStopWritesThreshold)
	var kvBudget int64
	if kvReplicas > 0 {
		if kvMemTableBytes <= 0 {
			return 0, fmt.Errorf("cluster: kv memtable size must be > 0 when kvReplicas=%d: %w",
				kvReplicas, statestore.ErrInvalidArg)
		}
		if kvMemTableBytes > math.MaxInt64/kvMemTableCountPerShard {
			return 0, fmt.Errorf("cluster: shared pebble cache budget overflow for kvMemTableBytes=%d: %w",
				kvMemTableBytes, statestore.ErrInvalidArg)
		}
		perKV := kvMemTableCountPerShard * kvMemTableBytes
		if int64(kvReplicas) > math.MaxInt64/perKV {
			return 0, fmt.Errorf("cluster: shared pebble cache budget overflow for kvReplicas=%d kvMemTableBytes=%d: %w",
				kvReplicas, kvMemTableBytes, statestore.ErrInvalidArg)
		}
		kvBudget = int64(kvReplicas) * perKV
	}
	var queueBudget int64
	if queueReplicas > 0 {
		if queueMemTableBytes <= 0 {
			return 0, fmt.Errorf("cluster: queue cold index memtable size must be > 0 when queueReplicas=%d: %w",
				queueReplicas, statestore.ErrInvalidArg)
		}
		if queueMemTableBytes > math.MaxInt64/2 {
			return 0, fmt.Errorf("cluster: shared pebble cache budget overflow for queueMemTableBytes=%d: %w",
				queueMemTableBytes, statestore.ErrInvalidArg)
		}
		perQueue := 2 * queueMemTableBytes
		if int64(queueReplicas) > math.MaxInt64/perQueue {
			return 0, fmt.Errorf("cluster: shared pebble cache budget overflow for queueReplicas=%d queueMemTableBytes=%d: %w",
				queueReplicas, queueMemTableBytes, statestore.ErrInvalidArg)
		}
		queueBudget = int64(queueReplicas) * perQueue
	}
	if kvBudget > math.MaxInt64-queueBudget {
		return 0, fmt.Errorf("cluster: shared pebble cache budget overflow combining kv (%d) and queue (%d): %w",
			kvBudget, queueBudget, statestore.ErrInvalidArg)
	}
	memTotal := kvBudget + queueBudget
	if memTotal > math.MaxInt64-minBlockCacheBytes {
		return 0, fmt.Errorf("cluster: shared pebble cache budget overflow combining memtables (%d) and minBlockCache (%d): %w",
			memTotal, minBlockCacheBytes, statestore.ErrInvalidArg)
	}
	return memTotal + minBlockCacheBytes, nil
}

// ValidateSharedPebbleCacheBudget verifies that a node's shared Pebble cache is
// large enough to fit KVMemTableStopWritesThreshold (4) memtables for every
// KV pebblepool DB and two memtables (active plus recycled) for every mounted
// Queue PebbleColdIndex replica while retaining at least minBlockCacheBytes
// for index, filter, and hot data blocks.
func ValidateSharedPebbleCacheBudget(
	cacheBytes, minBlockCacheBytes int64,
	kvReplicas int, kvMemTableBytes int64,
	queueReplicas int, queueMemTableBytes int64,
) error {
	if cacheBytes <= 0 || minBlockCacheBytes < 0 || kvReplicas < 0 || kvMemTableBytes < 0 || queueReplicas < 0 || queueMemTableBytes < 0 {
		return fmt.Errorf(
			"cluster: shared pebble cache budget arguments invalid (cache=%d minBlock=%d kvReplicas=%d kvMem=%d queueReplicas=%d queueMem=%d): %w",
			cacheBytes, minBlockCacheBytes, kvReplicas, kvMemTableBytes, queueReplicas, queueMemTableBytes, statestore.ErrInvalidArg,
		)
	}
	required, err := RequiredSharedPebbleCacheBytes(minBlockCacheBytes, kvReplicas, kvMemTableBytes, queueReplicas, queueMemTableBytes)
	if err != nil {
		return err
	}
	if cacheBytes < required {
		return fmt.Errorf(
			"cluster: shared pebble kv cache %d bytes < required %d bytes (%d kv replicas * %d * %d + %d queue replicas * 2 * %d + %d min block cache): %w",
			cacheBytes, required, kvReplicas, pebblepool.KVMemTableStopWritesThreshold, kvMemTableBytes, queueReplicas, queueMemTableBytes, minBlockCacheBytes, statestore.ErrInvalidArg,
		)
	}
	return nil
}

// ValidateKVCacheBudget verifies that a node's shared Pebble cache is large
// enough to fit KVMemTableStopWritesThreshold (4) memtables per KV pool DB
// while retaining at least minBlockCacheBytes for index, filter, and hot data
// blocks.
func ValidateKVCacheBudget(cacheBytes, memTableBytes int64, replicasPerNode int, minBlockCacheBytes int64) error {
	return ValidateSharedPebbleCacheBudget(cacheBytes, minBlockCacheBytes, replicasPerNode, memTableBytes, 0, 0)
}

// KVShardConfig supplies the WAL, backing store and limits for one KV shard.
type KVShardConfig struct {
	ShardID         uint32
	Clock           sys.Clock
	WALCoord        *wal.NodeWALCoordinator
	WAL             *wal.WAL
	DirtySet        *shard.DirtySet
	Backend         KVSnapshotEngine
	OverlayBytes    int64
	ApplyBatchBytes int
	CommitTracking  bool
	StartFenced     bool

	// DeferEngineApply lets the replicator publish the commit before the node
	// saves it.  reads use the overlay until the node calls
	// NotifyPersistedCommit and the engine catches up.  without it, the
	// caller persists and applies committed writes.
	DeferEngineApply bool

	// OnOverlayPressure wakes the node early so committed records can leave
	// the overlay before it fills.
	OnOverlayPressure func()

	// OverlayPressureBytes defaults to half the overlay budget.
	OverlayPressureBytes int64

	// NodeID identifies the hosting node in KV.* trace events when TraceSink is set.
	NodeID string

	// TraceSink, when non-nil, receives structured KV.* pipeline transition
	// events for trace conformance checking against spec/KVPipeline.tla.
	TraceSink func(TraceEvent)

	// Logger is an optional *slog.Logger (defaults to slog.Default() when nil).
	Logger *slog.Logger
}

// KVHealthStats reports operational apply, flush, and Pebble background error /
// write-stall health counters for a KVShard.
type KVHealthStats struct {
	ApplyErrors  uint64
	FlushErrors  uint64
	LastApplyErr string
	LastFlushErr string
	Pebble       kvpebble.PebbleHealthStats
}

type kvAsyncFlush struct {
	eng  kvengine.Engine
	done chan struct{}
	lsn  uint64
	err  error
}

type pebbleHealthStatsEngine interface {
	HealthStats() kvpebble.PebbleHealthStats
}

const defaultKVReclaimFlushTimeout = 10 * time.Second

type flushContextEngine interface {
	FlushContext(ctx context.Context) (uint64, error)
}

type bgErrorEngine interface {
	BackgroundError() error
}

// ErrNotFenced is returned when a truncate operation is called on a shard
// whose primary writes are not fenced.
var ErrNotFenced = errors.New("cluster: kv shard must be fenced before truncate")

// KVShard keeps committed writes visible in the overlay while the backing
// store waits for the WAL to sync.
type KVShard struct {
	shardID              uint32
	nodeID               string
	traceSink            func(TraceEvent)
	clock                sys.Clock
	logger               *slog.Logger
	walCoord             *wal.NodeWALCoordinator
	wal                  *wal.WAL
	backend              KVSnapshotEngine
	overlayBytes         int64
	overlayBytesOverride atomic.Int64
	applyBatchBytes      int
	deferEngineApply     bool

	rt         *shard.Runtime
	engAdapter *kvShardEngine
	eng        kvengine.Engine

	statsMu         sync.Mutex
	lastApplyErr    error
	applyErrors     atomic.Uint64
	flushErrors     atomic.Uint64
	lastApplyMsg    atomic.Pointer[string]
	lastFlushMsg    atomic.Pointer[string]
	applyErrWarn    storemetrics.WarnLimiter
	flushErrWarn    storemetrics.WarnLimiter
	beforeApplyHook atomic.Pointer[func()]
	afterApplyHook  atomic.Pointer[func()]
}

var (
	_ shardStore                  = (*KVShard)(nil)
	_ followerStore               = (*KVShard)(nil)
	_ commitTrackedStore          = (*KVShard)(nil)
	_ contextFlushPendingStore    = (*KVShard)(nil)
	_ healthCheckStore            = (*KVShard)(nil)
	_ reclaimableStore            = (*KVShard)(nil)
	_ contextReclaimableStore     = (*KVShard)(nil)
	_ stuckFencedEscalatableStore = (*KVShard)(nil)
	_ deferredApplyShard          = (*KVShard)(nil)
	_ io.Closer                   = (*KVShard)(nil)
	_ FileSnapshotStore           = (*KVShard)(nil)
	_ ReusableSnapshotStore       = (*KVShard)(nil)
	_ kvengine.Log                = (*kvShardLog)(nil)
	_ kvengine.BypassAdmissionLog = (*kvShardLog)(nil)
)

func (s *KVShard) log() *slog.Logger {
	return defaultLogger(s.logger)
}

// OpenKVShard checks the backing store against the WAL before replay.  an
// incomplete install or missing WAL prefix leaves the shard waiting for a
// snapshot.
func OpenKVShard(cfg KVShardConfig) (*KVShard, error) {
	if cfg.Backend == nil {
		return nil, fmt.Errorf("cluster: KVShardConfig.Backend is required: %w", statestore.ErrInvalidArg)
	}
	if cfg.OverlayBytes < 0 || cfg.ApplyBatchBytes < 0 || cfg.OverlayPressureBytes < 0 {
		return nil, fmt.Errorf("cluster: KVShardConfig sizes must be non-negative: %w", statestore.ErrInvalidArg)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	w := shard.ResolveWAL(cfg.WAL, cfg.WALCoord)
	overlayLimit := cfg.OverlayBytes
	if overlayLimit == 0 {
		overlayLimit = kvengine.DefaultOverlayBytes
	}
	pressureBytes := cfg.OverlayPressureBytes
	if pressureBytes == 0 {
		pressureBytes = overlayLimit / 2
	}

	s := &KVShard{
		shardID:          cfg.ShardID,
		nodeID:           cfg.NodeID,
		traceSink:        cfg.TraceSink,
		clock:            clk,
		logger:           cfg.Logger,
		walCoord:         cfg.WALCoord,
		wal:              w,
		backend:          cfg.Backend,
		overlayBytes:     cfg.OverlayBytes,
		applyBatchBytes:  cfg.ApplyBatchBytes,
		deferEngineApply: cfg.DeferEngineApply,
	}
	s.engAdapter = &kvShardEngine{shard: s}

	var pressureFn func()
	var pressureThreshold int64
	if cfg.DeferEngineApply && cfg.OnOverlayPressure != nil {
		pressureFn = cfg.OnOverlayPressure
		pressureThreshold = pressureBytes
	}

	var rtTraceSink shard.TraceSink
	if cfg.TraceSink != nil {
		rtTraceSink = s.bridgeRuntimeTrace
	}

	localCommit := shard.LocalCommitPersist
	applyMode := shard.ApplyModeManual
	if cfg.DeferEngineApply {
		localCommit = shard.LocalCommitDeferred
		if w != nil {
			applyMode = shard.ApplyModeExternalPersist
		} else {
			applyMode = shard.ApplyModeBackground
		}
	}

	rt, err := shard.OpenRuntime(context.Background(), shard.RuntimeConfig{
		ShardID:                   cfg.ShardID,
		RecordType:                wal.RecKVOp,
		VisibilityMode:            shard.VisibilityCommitOverlay,
		ApplyNeedsPersistedCommit: true,
		ApplyMode:                 applyMode,
		Engine:                    s.engAdapter,
		WAL:                       w,
		WALCoord:                  cfg.WALCoord,
		Clock:                     clk,
		Logger:                    cfg.Logger,
		DirtySet:                  cfg.DirtySet,
		StartFenced:               cfg.StartFenced,
		CommitTracking:            cfg.CommitTracking,
		LocalCommitPolicy:         localCommit,
		OnStagingPressure:         pressureFn,
		StagingPressureBytes:      pressureThreshold,
		ReplayDrainBytes:          max(overlayLimit/2, 1),
		NodeID:                    cfg.NodeID,
		TraceSink:                 rtTraceSink,
		OnRuntimeCreated: func(r *shard.Runtime) {
			r.SetBackgroundApplyProbes(
				func() {
					if hookPtr := s.beforeApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
						(*hookPtr)()
					}
				},
				func() {
					if hookPtr := s.afterApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
						(*hookPtr)()
					}
				},
			)
		},
	})
	if err != nil {
		_ = s.engAdapter.Close()
		return nil, err
	}
	s.rt = rt
	// a shard with no recorded term starts at zero.  the first term comes
	// from the replica or a WAL barrier.
	if w == nil {
		rt.SetTerm(0)
	} else if st, ok := w.ShardState(cfg.ShardID); !ok || st.LastTerm == 0 {
		rt.SetTerm(0)
	}
	s.emitKVTrace("KV.Open", nil, nil)
	return s, nil
}

// Runtime returns the underlying shared shard.Runtime.
func (s *KVShard) Runtime() *shard.Runtime { return s.rt }

// Watermarks reports the shard's progress without stopping writes.
func (s *KVShard) Watermarks() shard.Watermarks { return s.rt.Watermarks() }

// ShardID returns this shard's identifier.
func (s *KVShard) ShardID() uint32 { return s.shardID }

// ShardKind returns ShardKindKV.
func (s *KVShard) ShardKind() ShardKind { return ShardKindKV }

// Table returns the active kvengine.Table backed by this shard's engine and WAL.
func (s *KVShard) Table() *kvengine.Table { return s.engAdapter.tbl.Load() }

// SetMaxOverlayBytes dynamically updates the overlay memory budget on both the
// active kvengine.Table and its follower ShardStaging adapter, persisting the
// cap across subsequent Table replacements (such as snapshot installs). Values
// <= 0 reset to kvengine.DefaultOverlayBytes.
func (s *KVShard) SetMaxOverlayBytes(maxBytes int64) {
	if s == nil {
		return
	}
	if maxBytes <= 0 {
		maxBytes = kvengine.DefaultOverlayBytes
	}
	s.overlayBytesOverride.Store(maxBytes)
	if s.engAdapter != nil {
		if tbl := s.engAdapter.tbl.Load(); tbl != nil {
			tbl.SetOverlayBudget(maxBytes)
		}
		if stPtr := s.engAdapter.stagingPtr.Load(); stPtr != nil && *stPtr != nil {
			if wrap, ok := (*stPtr).(*kvStagingWrapper); ok {
				if ss, ok := wrap.inner.(*kvengine.ShardStaging); ok && s.deferEngineApply {
					ss.SetMaxOverlayBytes(maxBytes)
				}
			}
		}
	}
}

// MaxOverlayBytes returns the shard's current effective overlay memory budget
// in bytes.
func (s *KVShard) MaxOverlayBytes() int64 {
	if s == nil {
		return 0
	}
	if s.engAdapter != nil {
		if stPtr := s.engAdapter.stagingPtr.Load(); stPtr != nil && *stPtr != nil {
			if wrap, ok := (*stPtr).(*kvStagingWrapper); ok {
				if ss, ok := wrap.inner.(*kvengine.ShardStaging); ok {
					if capBytes := ss.MaxOverlayBytes(); capBytes > 0 {
						return capBytes
					}
				}
			}
		}
		if tbl := s.engAdapter.tbl.Load(); tbl != nil {
			return tbl.OverlayBudget()
		}
	}
	if v := s.overlayBytesOverride.Load(); v > 0 {
		return v
	}
	if s.overlayBytes > 0 {
		return s.overlayBytes
	}
	return kvengine.DefaultOverlayBytes
}

// WithTable runs fn against the shard's active kvengine.Table while pinning the
// underlying engine open so concurrent snapshot installs or Close wait for fn
// to return before closing the engine.  While WipeForInstall is active, reads
// fail immediately with a transient error without waiting for the wipe.
func (s *KVShard) WithTable(fn func(tbl *kvengine.Table) error) error {
	if s.rt.Wiping() {
		return fmt.Errorf("%w: %w", engine.ErrFenced, shard.ErrFenced)
	}
	err := s.rt.WithEngine(func(shard.Engine) error {
		tbl := s.engAdapter.tbl.Load()
		if tbl == nil || s.engAdapter.rawEngine() == nil {
			return engine.ErrFenced
		}
		return fn(tbl)
	})
	if err != nil {
		if errors.Is(err, shard.ErrClosed) {
			return fmt.Errorf("%w: %w", engine.ErrEngineClosed, err)
		}
		if errors.Is(err, shard.ErrNeedsCatchup) || errors.Is(err, shard.ErrFenced) {
			return fmt.Errorf("%w: %w", engine.ErrFenced, err)
		}
	}
	return err
}

// EngineAppliedLSN returns the underlying kvengine.Engine's AppliedLSN (the
// highest LSN applied to the engine, which is always <= persistedCommitted).
func (s *KVShard) EngineAppliedLSN() uint64 {
	eng := s.engAdapter.rawEngine()
	if eng == nil {
		return 0
	}
	return eng.AppliedLSN()
}

// SetReplicationHook installs or clears the replication hook invoked after
// staging a primary KV mutation into the WAL.
func (s *KVShard) SetReplicationHook(hook engine.ReplicationHook) {
	if hook == nil {
		s.rt.SetReplicationHook(nil)
		return
	}
	if lsh, ok := hook.(localSyncReplicationHook); ok {
		s.rt.SetReplicationHook(&kvLocalSyncHookAdapter{base: hook, inner: lsh})
		return
	}
	s.rt.SetReplicationHook(&kvRepHookAdapter{inner: hook})
}

type kvRepHookAdapter struct {
	inner engine.ReplicationHook
}

func (a *kvRepHookAdapter) OnMutation(ctx context.Context, rec wal.Record) error {
	return a.inner.OnMutation(ctx, rec)
}

type kvLocalSyncHookAdapter struct {
	base  engine.ReplicationHook
	inner localSyncReplicationHook
}

func (a *kvLocalSyncHookAdapter) OnMutation(ctx context.Context, rec wal.Record) error {
	return a.base.OnMutation(ctx, rec)
}

func (a *kvLocalSyncHookAdapter) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	return a.inner.OnMutationWithLocalSync(ctx, rec, waitLocal)
}

type kvTailAdapter struct {
	tail *Tail
}

func (a kvTailAdapter) Publish(rec wal.Record) {
	a.tail.Append(rec)
}

// SetTail wires an optional live replication Tail notified on primary Finish.
func (s *KVShard) SetTail(tail *Tail) {
	if tail == nil {
		s.rt.SetTail(nil)
		return
	}
	s.rt.SetTail(kvTailAdapter{tail: tail})
}

// EnableCommitTracking explicitly enables or disables committed-only visibility
// tracking.
func (s *KVShard) EnableCommitTracking(enabled bool) {
	s.rt.SetCommitTracking(enabled)
}

type kvReadWaiterAdapter struct {
	inner engine.ReadCommitWaiter
}

func (a *kvReadWaiterAdapter) WaitCommitted(ctx context.Context, lsn uint64) error {
	err := a.inner(ctx, lsn)
	if errors.Is(err, ErrNotPrimary) {
		return fmt.Errorf("%w: %w", shard.ErrFenced, err)
	}
	return err
}

// SetReadCommitWaiter installs or clears the waiter invoked when a reader or
// writer encounters an uncommitted overlay record.
func (s *KVShard) SetReadCommitWaiter(fn engine.ReadCommitWaiter) {
	if fn == nil {
		s.rt.SetReadCommitWaiter(nil)
		return
	}
	s.rt.SetReadCommitWaiter(&kvReadWaiterAdapter{inner: fn})
}

// CommittedLSN returns the highest WAL LSN confirmed committed on this shard.
func (s *KVShard) CommittedLSN() uint64 {
	if s.rt == nil {
		return 0
	}
	return s.rt.CommittedLSN()
}

// AppliedLSN returns the highest WAL LSN applied on this shard.
func (s *KVShard) AppliedLSN() uint64 {
	if s.rt == nil {
		return s.EngineAppliedLSN()
	}
	return s.rt.AppliedLSN()
}

// SetCommittedLSN makes committed writes visible in the overlay.  with
// DeferEngineApply the node saves the commit later so replication does not
// wait for engine writes.
func (s *KVShard) SetCommittedLSN(lsn uint64) {
	if s.rt.Closed() || lsn == 0 {
		return
	}
	if lsn <= s.rt.CommittedLSN() {
		if s.rt.AppliedLSN() < lsn {
			s.rt.SetCommittedLSN(lsn)
			if !s.deferEngineApply {
				_ = s.PersistAndApplyCommitted()
			}
		}
		return
	}
	s.rt.SetCommittedLSN(lsn)
	if !s.deferEngineApply {
		_ = s.PersistAndApplyCommitted()
	}
}

// LastApplyError returns the most recent error returned by Engine.Apply during
// deferred apply, or nil once a subsequent apply succeeds or the shard resets.
func (s *KVShard) LastApplyError() error {
	s.statsMu.Lock()
	err := s.lastApplyErr
	s.statsMu.Unlock()
	if err != nil {
		return err
	}
	return s.rt.UnhealthyError()
}

// UnhealthyError returns a non-nil error if the shard has latched a fatal
// storage error, WAL halt, or active Pebble background error.
func (s *KVShard) UnhealthyError() error {
	return s.rt.UnhealthyError()
}

// HealthStats returns a point-in-time snapshot of KV shard apply, flush, and
// Pebble background error and write-stall health counters.
func (s *KVShard) HealthStats() KVHealthStats {
	out := KVHealthStats{
		ApplyErrors: s.applyErrors.Load(),
		FlushErrors: s.flushErrors.Load(),
	}
	if msg := s.lastApplyMsg.Load(); msg != nil {
		out.LastApplyErr = *msg
	}
	if msg := s.lastFlushMsg.Load(); msg != nil {
		out.LastFlushErr = *msg
	}
	if pe, ok := s.engAdapter.rawEngine().(pebbleHealthStatsEngine); ok {
		out.Pebble = pe.HealthStats()
	}
	return out
}

// HasSweepableData keeps the expiry sweep active after writes stop.  a shard
// with only a new term barrier has no keys to expire.
func (s *KVShard) HasSweepableData() bool {
	if s == nil || s.engAdapter == nil || s.engAdapter.rawEngine() == nil {
		return false
	}
	tbl := s.Table()
	return tbl != nil && tbl.HasSweepableData()
}

// HasPendingReclaim reports whether the shard still has WAL records,
// uncheckpointed applies, snapshot pins, or a fenced state requiring reclaim.
func (s *KVShard) HasPendingReclaim() bool {
	return s.rt.HasPendingReclaim()
}

// HasPendingApply reports work the engine can retry or apply now.  a commit
// that the WAL has yet to save cannot reach the backing store.
func (s *KVShard) HasPendingApply() bool {
	if s.rt.Closed() || s.rt.Installing() || s.rt.NeedsCatchup() {
		return false
	}
	if s.rt.UnhealthyError() != nil {
		return false
	}
	s.statsMu.Lock()
	lastErr := s.lastApplyErr
	s.statsMu.Unlock()
	if lastErr != nil {
		return true
	}
	eng := s.engAdapter.rawEngine()
	if eng == nil {
		return false
	}
	target := s.rt.CommittedLSN()
	if s.wal != nil {
		if persisted := s.wal.PersistedCommittedLSN(s.shardID); persisted < target {
			target = persisted
		}
	}
	return eng.AppliedLSN() < target
}

// NotifyPersistedCommit pushes the latest persisted commit watermark into
// shard.Runtime and wakes its background apply worker.
func (s *KVShard) NotifyPersistedCommit() {
	if !s.deferEngineApply {
		return
	}
	s.rt.NotifyPersistedCommit()
}

// HasUnpersistedCommit reports whether committed work on this shard is still
// ahead of its durably persisted WAL commit watermark (including buffered
// quorum commits waiting for local WAL durability).
func (s *KVShard) HasUnpersistedCommit() bool {
	return s.rt.HasUnpersistedCommit()
}

// SyncDurableCommitToWAL advances the WAL's in-memory commit watermark up to
// min(C, D) without performing disk I/O.
func (s *KVShard) SyncDurableCommitToWAL() {
	s.rt.SyncDurableCommitToWAL()
}

// NeedsCommitPersistToUnblock reports whether persisting wal.ckpt now will
// immediately unblock deferred KV apply (the engine has drained previously
// persisted records while a newer WAL commit awaits persistence).
func (s *KVShard) NeedsCommitPersistToUnblock(walCommitted, walPersisted uint64) bool {
	return walCommitted > walPersisted && !s.HasPendingApply()
}

// NeedsPersistedNotify reports whether this KV shard needs a commit-persist
// notification pass to apply pending persisted records.
func (s *KVShard) NeedsPersistedNotify(_ uint64) bool {
	return s.HasPendingApply()
}

// TracesCommitPersist reports whether commit-persist passes should record
// per-shard persisted LSN advances for KV trace emission.
func (s *KVShard) TracesCommitPersist() bool {
	return s.traceSink != nil
}

// OnCommitPersisted emits the KV.PersistCommit trace when persistedLSN > 0 and
// wakes deferred apply when persisted work is pending.
func (s *KVShard) OnCommitPersisted(persistedLSN uint64) {
	if persistedLSN > 0 && s.traceSink != nil {
		s.emitKVTrace("KV.PersistCommit", []any{persistedLSN}, map[string]any{"lsn": persistedLSN})
	}
	if s.HasPendingApply() {
		s.NotifyPersistedCommit()
	}
}

// ApplyPersisted applies committed overlay records up to
// min(CommittedLSN(), persistedLSN, wal.PersistedCommittedLSN(shardID)) into
// the underlying kvengine.Engine via shard.Runtime.
func (s *KVShard) ApplyPersisted(persistedLSN uint64) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	gen := s.rt.ResetGen()
	if hookPtr := s.beforeApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)()
	}
	err := s.applyPersistedWithGen(persistedLSN, gen)
	if hookPtr := s.afterApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)()
	}
	return mapKVShardErr(err)
}

func (s *KVShard) applyPersistedWithGen(persistedLSN, gen uint64) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if persistedLSN == 0 {
		return nil
	}
	for {
		progressed, needRetry, err := s.rt.StepApplyUpToWithGen(context.Background(), persistedLSN, gen)
		if err != nil {
			return err
		}
		if needRetry || !progressed || s.rt.ResetGen() != gen {
			return nil
		}
		target := min(persistedLSN, s.rt.CommittedLSN())
		if s.wal != nil {
			if p := s.wal.PersistedCommittedLSN(s.shardID); p < target {
				target = p
			}
		}
		if s.rt.AppliedLSN() >= target {
			return nil
		}
	}
}

// PersistAndApplyCommitted explicitly persists the current CommittedLSN in
// wal.ckpt and drains all committed overlay records up to that LSN into the
// engine.
func (s *KVShard) PersistAndApplyCommitted() error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	target := s.rt.CommittedLSN()
	if target == 0 {
		return nil
	}
	if s.wal != nil && s.rt.DurableLSN() < target {
		if err := s.rt.FlushWAL(); err != nil {
			return mapKVShardErr(err)
		}
	}
	return mapKVShardErr(s.rt.PersistCommitAndApply(context.Background(), target))
}

// ApplyWALRecords adds decoded WAL records into the table overlay and updates
// shard watermarks without writing to the WAL and without applying uncommitted
// records to the engine.
func (s *KVShard) ApplyWALRecords(recs []wal.Record) error {
	return mapKVShardErr(s.rt.ApplyLocalWALRecords(recs))
}

// ApplyReplicated durably appends replicated WAL records for this shard and
// commits them.
func (s *KVShard) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return s.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

// ApplyReplicatedWithCommit durably appends recs into the local WAL, adds
// RecKVOp records to the table overlay, and advances the commit watermark up
// to min(leaderCommittedLSN, durableLSN).
func (s *KVShard) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if len(recs) > 0 {
		if err := s.rt.AppendReplicated(recs); err != nil {
			return mapKVShardErr(err)
		}
	}
	if leaderCommittedLSN > 0 {
		s.rt.AdvanceCommit(leaderCommittedLSN)
		if !s.deferEngineApply {
			if err := s.PersistAndApplyCommitted(); err != nil {
				return err
			}
		}
	}
	return nil
}

// StageReplicated validates recs against overlay budget, appends them to the
// WAL without waiting for fsync, and stages them into the uncommitted overlay.
func (s *KVShard) StageReplicated(recs []wal.Record) (shard.ReplicatedStage, error) {
	if s.rt.Closed() {
		return shard.ReplicatedStage{}, engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return shard.ReplicatedStage{}, err
	}
	st, err := s.rt.StageReplicated(recs)
	if err != nil {
		return shard.ReplicatedStage{}, mapKVShardErr(err)
	}
	return st, nil
}

// WaitReplicatedDurable awaits WAL fsync durability for stage without holding
// Runtime.applyMu.
func (s *KVShard) WaitReplicatedDurable(stage shard.ReplicatedStage) error {
	return mapKVShardErr(s.rt.WaitReplicatedDurable(stage))
}

// CompleteReplicatedWithCommit finalizes runtime watermarks after
// WaitReplicatedDurable succeeds and advances the commit watermark up to
// min(leaderCommittedLSN, DurableLSN) under stage's generation/role guard.
func (s *KVShard) CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if err := s.rt.CompleteReplicatedWithCommit(stage, leaderCommittedLSN); err != nil {
		return mapKVShardErr(err)
	}
	if leaderCommittedLSN > 0 && !s.deferEngineApply {
		if err := s.PersistAndApplyCommitted(); err != nil {
			return err
		}
	}
	return nil
}

// FlushPendingReplicated drains any already-committed overlay records into the
// underlying engine without applying uncommitted records above CommittedLSN.
func (s *KVShard) FlushPendingReplicated() error {
	return s.PersistAndApplyCommitted()
}

func contextCauseOrErr(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

// FlushPendingReplicatedContext waits for the engine to reach the commit point
// seen on entry.  canceling a caller leaves the shared flush running for other
// callers.
func (s *KVShard) FlushPendingReplicatedContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if s.rt.Installing() || s.rt.NeedsCatchup() {
		return ErrNeedCatchup
	}

	target := s.rt.CommittedLSN()
	if target == 0 {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if s.rt.Closed() {
			return engine.ErrEngineClosed
		}
		if err := s.rt.UnhealthyError(); err != nil {
			return err
		}
		if s.rt.Installing() || s.rt.NeedsCatchup() {
			return ErrNeedCatchup
		}
		needTarget := min(target, s.rt.CommittedLSN())
		if needTarget == 0 || s.rt.AppliedLSN() >= needTarget {
			return nil
		}

		done, getErr, _, ok := s.rt.StartOrJoinSharedFlush(s.FlushPendingReplicated)
		if !ok {
			return engine.ErrEngineClosed
		}

		select {
		case <-done:
			if err := getErr(); err != nil {
				return err
			}
			if s.rt.Closed() {
				return engine.ErrEngineClosed
			}
			if err := s.rt.UnhealthyError(); err != nil {
				return err
			}
			if s.rt.Installing() || s.rt.NeedsCatchup() {
				return ErrNeedCatchup
			}
			needTarget = min(target, s.rt.CommittedLSN())
			if needTarget == 0 || s.rt.AppliedLSN() >= needTarget {
				return nil
			}
			// a pause or retry can end a flush before it reaches the
			// target.  wait before asking for another pass.
			timer := time.NewTimer(time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return contextCauseOrErr(ctx)
			}
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

// TruncateUnappliedSuffix discards uncommitted writes above the anchor.  both
// stageGen and resetGen change so a waiter cannot accept a new write at a
// reused LSN.
func (s *KVShard) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	err := s.rt.Truncate(anchorTerm, anchorLSN, anchorHash)
	if err != nil {
		return mapTruncateErr(err)
	}
	return nil
}

// TruncateWAL durably appends a RecShardTruncate record discarding WAL records
// above targetLSN and drops overlay records above targetLSN without touching
// the engine. The shard must be fenced before calling TruncateWAL.
func (s *KVShard) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !s.rt.Fenced() {
		return ErrNotFenced
	}
	err := s.rt.Truncate(targetTerm, targetLSN, targetHash)
	if err != nil {
		return mapTruncateErr(err)
	}
	return nil
}

// AppendShardTruncate is an explicit alias for TruncateWAL.
func (s *KVShard) AppendShardTruncate(targetTerm, targetLSN, targetHash uint64) error {
	return s.TruncateWAL(targetTerm, targetLSN, targetHash)
}

// AppendShardReset durably appends a RecShardReset anchor for this shard and
// updates the WAL coordinator checkpoint.
func (s *KVShard) AppendShardReset(term, lsn, prefixHash uint64) error {
	return mapKVShardErr(s.rt.AppendShardReset(term, lsn, prefixHash))
}

// RebuildFromWAL drops uncommitted overlay records above maxLSN without
// touching the engine. If the engine has already applied records above maxLSN,
// it persists install.inprogress, latches NeedsCatchup, and returns ErrNeedCatchup.
func (s *KVShard) RebuildFromWAL(maxLSN uint64) error {
	err := s.rt.RollbackOverlayOrCatchup(maxLSN)
	if err != nil {
		if errors.Is(err, shard.ErrNeedsCatchup) {
			return fmt.Errorf("%w: %w", ErrNeedCatchup, err)
		}
		return mapKVShardErr(err)
	}
	s.emitKVTrace("KV.TruncateOverlay", []any{maxLSN}, map[string]any{"target_lsn": maxLSN})
	return nil
}

// Fence blocks new primary writes, wakes commit waiters, drains in-flight WAL
// staging calls, flushes the WAL, and returns the durable (term, lastLSN, prefixHash).
func (s *KVShard) Fence() (term, lastLSN, prefixHash uint64, err error) {
	term, lastLSN, prefixHash, err = s.rt.Fence()
	return term, lastLSN, prefixHash, mapKVShardErr(err)
}

// SetFenced explicitly sets or clears the fenced flag. Clearing the fence is
// ignored while needsCatchup is latched.
func (s *KVShard) SetFenced(fenced bool) {
	s.rt.SetFenced(fenced)
	if fenced {
		s.emitKVTrace("KV.Fence", nil, nil)
	} else if !s.rt.Fenced() {
		s.emitKVTrace("KV.Unfence", nil, nil)
	}
}

// Unfence sets the replication term and re-enables primary writes. It refuses
// to unfence while needsCatchup or installing is latched.
func (s *KVShard) Unfence(newTerm uint64) {
	_ = s.rt.Unfence(newTerm)
}

// UnfenceFollower clears the fenced flag for a follower while keeping client
// primary writes blocked until the next Unfence.
func (s *KVShard) UnfenceFollower(newTerm uint64) {
	_ = s.rt.UnfenceFollower(newTerm)
}

// IsFenced reports whether writes are currently fenced.
func (s *KVShard) IsFenced() bool {
	if s.rt == nil {
		return true
	}
	return s.rt.Fenced()
}

// FlushWAL forces an immediate Fdatasync of any buffered WAL records.
func (s *KVShard) FlushWAL() error { return mapKVShardErr(s.rt.FlushWAL()) }

// AppendTermBarrier durably appends a RecTermBarrier starting term on this
// shard's WAL stream.
func (s *KVShard) AppendTermBarrier(term uint64) (uint64, error) {
	lsn, err := s.rt.AppendTermBarrier(term)
	return lsn, mapKVShardErr(err)
}

// SetTerm updates the shard's current replication term.
func (s *KVShard) SetTerm(term uint64) { s.rt.SetTerm(term) }

// Term returns the shard's current replication term.
func (s *KVShard) Term() uint64 { return s.rt.Term() }

// DurableLSN returns the highest WAL LSN durably persisted for this shard.
func (s *KVShard) DurableLSN() uint64 {
	if s.wal == nil {
		return s.rt.DurableLSN()
	}
	if s.wal.PerShardLSN() {
		return s.wal.ShardDurableLSN(s.shardID)
	}
	return s.wal.DurableLSN()
}

// WALState returns the shard's current (term, durableLSN, stagedLSN, prefixHash).
func (s *KVShard) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	return s.rt.WALState()
}

// EscalateStuckFenced moves a fenced KVShard that pins the shared WAL into
// NeedsCatchup and forgets it from the WAL coordinator while preserving P and R.
func (s *KVShard) EscalateStuckFenced() (bool, error) {
	escalated, err := s.rt.EscalateStuckFenced()
	return escalated, mapKVShardErr(err)
}

// ReclaimWAL flushes the underlying kvengine.Engine to disk with a bounded
// timeout, persists the committed LSN watermark, and advances the shard's WAL
// coordinator checkpoint to at most flushedLSN+1.
func (s *KVShard) ReclaimWAL() error {
	ctx, cancel := withClockTimeout(context.Background(), s.clock, defaultKVReclaimFlushTimeout)
	defer cancel()
	return s.ReclaimWALContext(ctx)
}

// ReclaimWALContext flushes the underlying kvengine.Engine to disk while
// respecting ctx cancellation and advances the WAL reclaim floor via shard.Runtime.
func (s *KVShard) ReclaimWALContext(ctx context.Context) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if s.wal == nil || s.walCoord == nil {
		return nil
	}
	return mapKVShardErr(s.rt.ReclaimWAL(ctx))
}

// -----------------------------------------------------------------------------
// FileSnapshotStore implementation
// -----------------------------------------------------------------------------

// SnapshotEngineTag returns the snapshot file format tag of the backing engine.
func (s *KVShard) SnapshotEngineTag() string { return s.backend.EngineTag() }

// NeedsCatchup reports whether the local engine requires a full snapshot
// catchup before serving or participating in primary elections.
func (s *KVShard) NeedsCatchup() bool {
	if s.rt == nil {
		return false
	}
	return s.rt.NeedsCatchup()
}

// FlushForSnapshot ensures every committed record up to snapLSN is persisted in
// wal.ckpt, applied to the engine, and flushed to disk.
func (s *KVShard) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if s.rt.Wiping() {
		return fmt.Errorf("%w: %w", engine.ErrFenced, shard.ErrFenced)
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}

	if snapLSN > 0 {
		if s.rt.CommitTracking() && s.rt.CommittedLSN() < snapLSN {
			return fmt.Errorf("%w: kv committed lsn %d < snap lsn %d", ErrCatchupAborted, s.rt.CommittedLSN(), snapLSN)
		}
		if s.wal != nil && snapLSN > s.DurableLSN() {
			// Under WALDelay > 0 at RF>=2, a record can quorum-commit via peers
			// while still buffered in the primary's local WAL. Sync it before
			// failing on DurableLSN.
			if err := s.rt.FlushWAL(); err != nil {
				return mapKVShardErr(err)
			}
			if snapLSN > s.DurableLSN() {
				return fmt.Errorf("%w: kv snap lsn %d exceeds durable wal lsn %d", ErrCatchupAborted, snapLSN, s.DurableLSN())
			}
		}
		if !s.rt.CommitTracking() && s.rt.CommittedLSN() < snapLSN {
			s.rt.AdvanceCommit(snapLSN)
		}
		if err := s.rt.PersistCommitAndApply(ctx, snapLSN); err != nil {
			return mapKVShardErr(err)
		}
	}

	var flushedLSN uint64
	err := s.rt.WithEnginePinned(true, func(shard.Engine) error {
		eng := s.engAdapter.rawEngine()
		if eng == nil {
			return engine.ErrEngineClosed
		}
		var flushErr error
		flushedLSN, flushErr = s.engAdapter.flushEngineContext(ctx, eng)
		if flushErr != nil {
			s.engAdapter.recordFlushStats(flushErr)
			s.rt.RecordEngineOpError(flushErr)
			return flushErr
		}
		if snapLSN > 0 && flushedLSN < snapLSN {
			flushedLSN, flushErr = s.engAdapter.flushEngineContext(ctx, eng)
			if flushErr != nil {
				s.engAdapter.recordFlushStats(flushErr)
				s.rt.RecordEngineOpError(flushErr)
				return flushErr
			}
			if flushedLSN < snapLSN {
				return fmt.Errorf("%w: kv flushed lsn %d < snap lsn %d", ErrCatchupAborted, flushedLSN, snapLSN)
			}
		}
		return nil
	})
	if err != nil {
		return mapKVShardErr(err)
	}
	s.emitKVTrace("KV.FlushEngine", []any{flushedLSN}, map[string]any{"flushed_lsn": flushedLSN})
	return ctx.Err()
}

// PinSnapshotWithHandle creates and pins a committed point-in-time snapshot of
// the engine at actualSnapLSN >= minSnapLSN, pins the shared WAL at
// actualSnapLSN+1, and returns an opaque pinID bound to that snapshot along
// with the actual snapshot LSN, files, and an idempotent unpin function.
func (s *KVShard) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	if s.rt.Closed() {
		return 0, 0, nil, nil, engine.ErrEngineClosed
	}
	if s.rt.Wiping() {
		return 0, 0, nil, nil, fmt.Errorf("%w: %w", engine.ErrFenced, shard.ErrFenced)
	}
	if minSnapLSN > 0 && s.rt.CommitTracking() && s.rt.CommittedLSN() < minSnapLSN {
		return 0, 0, nil, nil, fmt.Errorf("%w: kv committed lsn %d < snap lsn %d", ErrCatchupAborted, s.rt.CommittedLSN(), minSnapLSN)
	}
	if minSnapLSN > 0 {
		if !s.rt.CommitTracking() && s.rt.CommittedLSN() < minSnapLSN {
			s.rt.AdvanceCommit(minSnapLSN)
		}
		if err := s.rt.PersistCommitAndApply(context.Background(), minSnapLSN); err != nil {
			return 0, 0, nil, nil, mapKVShardErr(err)
		}
	}

	twoPhase, isTwoPhase := s.backend.(TwoPhaseKVSnapshotEngine)

	var (
		pinID     uint64
		pinnedLSN uint64
		files     []SnapshotFile
		unpin     func()
		walUnpin  func()
	)
	pinErr := s.rt.WithEnginePinned(true, func(shard.Engine) error {
		var (
			eng           kvengine.Engine
			actualSnapLSN uint64
			preWalUnpin   func()
		)
		if err := s.rt.WithReclaim(func() error {
			eng = s.engAdapter.rawEngine()
			if eng == nil {
				return engine.ErrEngineClosed
			}
			actualSnapLSN = eng.AppliedLSN()
			if actualSnapLSN < minSnapLSN {
				return fmt.Errorf("%w: kv engine applied lsn %d < min snap lsn %d", ErrCatchupAborted, actualSnapLSN, minSnapLSN)
			}
			if s.rt.CommitTracking() && actualSnapLSN > s.rt.CommittedLSN() {
				return fmt.Errorf("%w: kv engine applied lsn %d exceeds committed lsn %d", ErrCatchupAborted, actualSnapLSN, s.rt.CommittedLSN())
			}

			// Pin the WAL conservatively at actualSnapLSN+1 (even when 0,
			// pinning LSN 1) BEFORE releasing reclaimMu so concurrent WAL
			// reclamation cannot drop tail records while the backend
			// checkpoints and computes SST CRC32C checksums off-lock.
			prePinLSN := actualSnapLSN + 1
			if actualSnapLSN == math.MaxUint64 {
				prePinLSN = math.MaxUint64
			}
			preWalUnpin = s.rt.PinWAL(prePinLSN)
			return nil
		}); err != nil {
			return err
		}

		// Only non-Pebble backends (such as MemKVSnapshotter, which scans
		// MemEngine maps without an engine-internal apply lock) need apply
		// paused during PinSnapshotWithHandle. PebbleKVSnapshotter uses
		// kvpebble.Engine.Checkpoint, which locks applyMu strictly
		// across the brief hard-link step and checksums SSTs off-lock via
		// TwoPhaseKVSnapshotEngine.
		if _, isPebble := eng.(*kvpebble.Engine); !isPebble {
			s.rt.PauseAndDrainApply()
			defer s.rt.ResumeApply()
		}

		var err error
		if isTwoPhase {
			pinID, pinnedLSN, err = twoPhase.BeginPinSnapshot(eng, actualSnapLSN)
		} else {
			pinID, pinnedLSN, files, unpin, err = s.backend.PinSnapshotWithHandle(eng, actualSnapLSN)
		}
		if err != nil {
			preWalUnpin()
			if errors.Is(err, pebblesnap.ErrClosed) {
				return engine.ErrEngineClosed
			}
			s.rt.RecordReadError(err)
			return err
		}
		abortPin := func() {
			if isTwoPhase {
				twoPhase.AbortPendingPin(pinID)
			} else if unpin != nil {
				unpin()
			}
		}
		if pinnedLSN < minSnapLSN {
			abortPin()
			preWalUnpin()
			return fmt.Errorf("%w: kv pinned snapshot lsn %d < min snap lsn %d", ErrCatchupAborted, pinnedLSN, minSnapLSN)
		}
		if s.rt.CommitTracking() && pinnedLSN > s.rt.CommittedLSN() {
			abortPin()
			preWalUnpin()
			return fmt.Errorf("%w: kv pinned snapshot lsn %d exceeds committed lsn %d", ErrCatchupAborted, pinnedLSN, s.rt.CommittedLSN())
		}

		if pinnedLSN > actualSnapLSN {
			pinLSN := pinnedLSN + 1
			if pinnedLSN == math.MaxUint64 {
				pinLSN = math.MaxUint64
			}
			walUnpin = s.rt.PinWAL(pinLSN)
			preWalUnpin()
		} else {
			walUnpin = preWalUnpin
		}
		return nil
	})
	if pinErr != nil {
		return 0, 0, nil, nil, mapKVShardErr(pinErr)
	}

	if isTwoPhase {
		var finishErr error
		files, unpin, finishErr = twoPhase.FinishPinSnapshot(pinID)
		if finishErr != nil {
			twoPhase.AbortPendingPin(pinID)
			if walUnpin != nil {
				walUnpin()
			}
			if errors.Is(finishErr, pebblesnap.ErrClosed) {
				return 0, 0, nil, nil, engine.ErrEngineClosed
			}
			s.rt.RecordReadError(finishErr)
			return 0, 0, nil, nil, mapKVShardErr(finishErr)
		}
	}

	var once sync.Once
	combinedUnpin := func() {
		once.Do(func() {
			if unpin != nil {
				unpin()
			}
			if walUnpin != nil {
				walUnpin()
			}
		})
	}
	s.emitKVTrace("KV.ExportSnapshot", []any{pinnedLSN}, map[string]any{"pinned_lsn": pinnedLSN})
	return pinID, pinnedLSN, files, combinedUnpin, nil
}

// ReadSnapshotChunkForPin reads a chunk from a file belonging to the exact
// snapshot identified by pinID.
func (s *KVShard) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if s.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	n, err := s.backend.ReadSnapshotChunkForPin(pinID, family, name, off, buf)
	if err != nil && !errors.Is(err, io.EOF) {
		s.rt.RecordReadError(err)
	}
	return n, err
}

// WipeForInstall durably writes install.inprogress, marks NeedsCatchup, closes
// the local engine, and wipes local engine files to prepare for chunk transfer.
func (s *KVShard) WipeForInstall() error {
	return mapKVShardErr(s.rt.WipeForInstall())
}

// WriteSnapshotChunk writes one chunk of a snapshot file during install.
func (s *KVShard) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !s.rt.Installing() {
		return errors.New("cluster: kv snapshot install is not active")
	}
	return s.backend.WriteSnapshotChunk(family, name, off, data)
}

// FinalizeSnapshotFile unconditionally verifies the Castagnoli CRC32C against
// expectedChecksum and durably finalizes one snapshot file during install.
func (s *KVShard) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !s.rt.Installing() {
		return errors.New("cluster: kv snapshot install is not active")
	}
	return s.backend.FinalizeSnapshotFile(family, name, expectedChecksum)
}

// SnapshotInstanceID returns the backing engine's opaque snapshot instance ID
// when the backend supports reusable immutable snapshot files, or 0 otherwise.
func (s *KVShard) SnapshotInstanceID() uint64 {
	if s.rt.Closed() {
		return 0
	}
	if rb, ok := s.backend.(ReusableKVSnapshotEngine); ok {
		return rb.SnapshotInstanceID()
	}
	return 0
}

// IsImmutableSnapshotFile reports whether (family, name) is write-once
// immutable within a single SnapshotInstanceID.
func (s *KVShard) IsImmutableSnapshotFile(family SnapshotFileFamily, name string) bool {
	if rb, ok := s.backend.(ReusableKVSnapshotEngine); ok {
		return rb.IsImmutableSnapshotFile(family, name)
	}
	return false
}

// PruneSnapshotInstall removes every file from the active install staging
// directory that is not present in keep.
func (s *KVShard) PruneSnapshotInstall(keep map[string]struct{}) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !s.rt.Installing() {
		return errors.New("cluster: kv snapshot install is not active")
	}
	if rb, ok := s.backend.(ReusableKVSnapshotEngine); ok {
		return rb.PruneSnapshotInstall(keep)
	}
	return nil
}

// ResetFromSnapshot atomically installs the downloaded snapshot, resets the
// shard's WAL anchor to (term, snapLSN, prefixHash), rebuilds the kvengine.Table
// on the newly opened engine, and removes install.inprogress.
func (s *KVShard) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	err := s.rt.ResetFromSnapshot(context.Background(), term, snapLSN, prefixHash)
	if err != nil {
		// Only close a replacement engine opened by THIS failed ResetFromSnapshot
		// attempt (after VerifyInstalledSnapshot installed it while installing
		// remained active). Never close a healthy active engine when
		// ResetFromSnapshot was rejected before opening a replacement.
		if s.rt.Installing() && s.engAdapter.hasPendingInstallEngine() {
			s.rt.PauseAndDrainOps()
			_ = s.rt.WithReclaim(func() error {
				s.engAdapter.closePendingInstallEngine()
				return nil
			})
			s.rt.ResumeOps()
		}
		return mapKVShardErr(err)
	}
	s.engAdapter.clearPendingInstallEngine()
	s.statsMu.Lock()
	s.lastApplyErr = nil
	s.statsMu.Unlock()
	return nil
}

// AbortSnapshotInstall cleans up an aborted snapshot install while keeping
// install.inprogress, NeedsCatchup, and any latched fatal health intact.
func (s *KVShard) AbortSnapshotInstall() {
	if !s.rt.Installing() {
		return
	}
	_ = s.rt.AbortSnapshotInstall()
}

// Close waits for the engine to drain and leaves the shared WAL open for other
// shards.
func (s *KVShard) Close() error {
	return s.rt.Close()
}

// emitKVTrace uses the event names in spec/KVPipeline.tla so the model can
// check the commit and apply order for this shard.
func (s *KVShard) emitKVTrace(action string, params []any, extra map[string]any) {
	if s.traceSink == nil {
		return
	}
	var (
		fenced, needsCatchup, installing     bool
		committedLSN, appliedLSN, walLastLSN uint64
		term                                 uint64
	)
	if s.rt != nil {
		fenced = s.rt.Fenced()
		needsCatchup = s.rt.NeedsCatchup()
		installing = s.rt.Installing()
		committedLSN = s.rt.CommittedLSN()
		appliedLSN = s.rt.AppliedLSN()
		walLastLSN = s.rt.StagedLSN()
		term = s.rt.Term()
	}
	st := map[string]any{
		"node_id":       s.nodeID,
		"shard_id":      s.shardID,
		"kv_shard":      s,
		"fenced":        fenced,
		"needs_catchup": needsCatchup,
		"installing":    installing,
		"committed_lsn": committedLSN,
		"applied_lsn":   appliedLSN,
		"wal_last_lsn":  walLastLSN,
		"term":          term,
	}
	for k, v := range extra {
		st[k] = v
	}
	s.traceSink(TraceEvent{
		Action: action,
		Params: params,
		State:  st,
	})
}

func (s *KVShard) bridgeRuntimeTrace(ev shard.TraceEvent) {
	switch ev.Action {
	case "PrimaryLocalFsync":
		s.emitKVTrace("KV.Stage", []any{ev.RecordID.LSN}, map[string]any{"lsn": ev.RecordID.LSN})
	case "PrimaryFinishStage":
		if s.wal == nil {
			s.emitKVTrace("KV.Stage", []any{ev.RecordID.LSN}, map[string]any{"lsn": ev.RecordID.LSN})
		}
	case "FollowerAppendReplicated":
		s.emitKVTrace("KV.Stage", []any{ev.RecordID.LSN}, map[string]any{"replicated": true})
	case "AppendTermBarrier":
		s.emitKVTrace("KV.Stage", []any{ev.RecordID.LSN}, map[string]any{"lsn": ev.RecordID.LSN, "barrier": true})
	case "PrimaryPublishStoreCommit", "FollowerAdvanceCommit":
		s.emitKVTrace("KV.AdvanceCommit", []any{ev.RecordID.LSN}, map[string]any{"lsn": ev.RecordID.LSN})
	case "PersistCommit":
		s.emitKVTrace("KV.PersistCommit", []any{ev.RecordID.LSN}, map[string]any{"lsn": ev.RecordID.LSN})
	case "ApplyCompleteHead":
		s.emitKVTrace("KV.FinishApply", []any{ev.RecordID.LSN, ev.RecordID.LSN}, map[string]any{
			"target_lsn":      ev.RecordID.LSN,
			"eng_applied_lsn": ev.RecordID.LSN,
		})
	case "CompleteFence":
		s.emitKVTrace("KV.Fence", []any{ev.RecordID.Term, ev.RecordID.LSN}, nil)
	case "UnfencePrimary":
		s.emitKVTrace("KV.Unfence", []any{ev.RecordID.Term}, nil)
	case "CompleteUnfenceFollower":
		s.emitKVTrace("KV.Unfence", []any{ev.RecordID.Term}, map[string]any{"follower": true})
	case "FinishTruncate":
		s.emitKVTrace("KV.TruncateWAL", []any{ev.RecordID.LSN}, map[string]any{"target_lsn": ev.RecordID.LSN})
		s.emitKVTrace("KV.TruncateOverlay", []any{ev.RecordID.LSN}, map[string]any{"target_lsn": ev.RecordID.LSN})
	case "ReclaimCheckpointComplete":
		s.emitKVTrace("KV.StartReclaim", []any{ev.RecordID.LSN}, map[string]any{"flushed_lsn": ev.RecordID.LSN})
	case "ReclaimPublishFloor":
		s.emitKVTrace("KV.FinishReclaim", []any{ev.Watermarks.K, ev.RecordID.LSN}, map[string]any{"flushed_lsn": ev.Watermarks.K, "ckpt": ev.RecordID.LSN})
	case "ReclaimAbortStale":
		s.emitKVTrace("KV.FinishReclaim", []any{ev.Watermarks.K, uint64(0)}, map[string]any{"flushed_lsn": ev.Watermarks.K, "skipped": true})
	case "InstallStart":
		s.emitKVTrace("KV.BeginInstall", nil, nil)
	case "InstallComplete":
		s.emitKVTrace("KV.CompleteCatchupRestore", []any{ev.RecordID.Term, ev.RecordID.LSN}, map[string]any{"snap_lsn": ev.RecordID.LSN})
	}
}

// -----------------------------------------------------------------------------
// Error sentinel mapping (shard.Err* -> cluster/engine sentinels)
// -----------------------------------------------------------------------------

func mapKVShardErr(err error) error {
	if err == nil {
		return nil
	}
	if oe, ok := shard.IsOverload(err); ok {
		if oe.Reason == shard.OverloadOverlayBudget {
			if errors.Is(err, kvstore.ErrOverlayFull) {
				return err
			}
			return fmt.Errorf("%w: %w", kvstore.ErrOverlayFull, err)
		}
		return err
	}
	if errors.Is(err, kvstore.ErrOverlayFull) {
		return &shard.OverloadError{Reason: shard.OverloadOverlayBudget, Err: err}
	}
	if errors.Is(err, shard.ErrMutationOutcomeUnknown) {
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			return err
		}
		if errors.Is(err, shard.ErrClosed) {
			return fmt.Errorf("%w: %w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrEngineClosed, err)
		}
		if errors.Is(err, shard.ErrFenced) || errors.Is(err, shard.ErrNotPrimary) {
			return fmt.Errorf("%w: %w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced, err)
		}
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
	}
	if errors.Is(err, shard.ErrClosed) {
		if errors.Is(err, engine.ErrEngineClosed) {
			return err
		}
		return fmt.Errorf("%w: %w", engine.ErrEngineClosed, err)
	}
	if errors.Is(err, shard.ErrFenced) || errors.Is(err, shard.ErrNotPrimary) {
		if errors.Is(err, engine.ErrFenced) {
			return err
		}
		return fmt.Errorf("%w: %w", engine.ErrFenced, err)
	}
	if errors.Is(err, shard.ErrNeedsCatchup) {
		if errors.Is(err, ErrNeedCatchup) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrNeedCatchup, err)
	}
	return err
}

func mapTruncateErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, shard.ErrFenced) {
		return fmt.Errorf("%w: %w", ErrNotFenced, err)
	}
	if errors.Is(err, wal.ErrTruncateBelowCommitted) {
		return fmt.Errorf("%w: %w", engine.ErrSuffixAlreadyApplied, err)
	}
	return mapKVShardErr(err)
}

// -----------------------------------------------------------------------------
// kvengine.Log adapter delegating to shard.Runtime
// -----------------------------------------------------------------------------

type kvShardLog struct {
	shard   *KVShard
	table   atomic.Pointer[kvengine.Table]
	retired atomic.Bool
}

func (l *kvShardLog) isCurrentTable() bool {
	if l.retired.Load() {
		return false
	}
	tbl := l.table.Load()
	return tbl != nil && l.shard.Table() == tbl
}

func (l *kvShardLog) Stage(payload []byte) (kvengine.Staged, error) {
	return l.stage(payload, false)
}

func (l *kvShardLog) StageBypassAdmission(payload []byte) (kvengine.Staged, error) {
	return l.stage(payload, true)
}

func (l *kvShardLog) stage(payload []byte, bypassAdmission bool) (kvengine.Staged, error) {
	if l.shard.rt.Closed() {
		return kvengine.Staged{}, engine.ErrEngineClosed
	}
	if !l.isCurrentTable() {
		return kvengine.Staged{}, engine.ErrFenced
	}
	if err := l.shard.rt.UnhealthyError(); err != nil {
		return kvengine.Staged{}, err
	}
	var st shard.Staged
	err := l.shard.rt.WithEngine(func(shard.Engine) error {
		if !l.isCurrentTable() {
			return engine.ErrFenced
		}
		var stageErr error
		if bypassAdmission {
			st, stageErr = l.shard.rt.StageBypassAdmission(payload)
		} else {
			st, stageErr = l.shard.rt.Stage(payload)
		}
		return stageErr
	})
	if err != nil {
		return kvengine.Staged{}, mapKVShardErr(err)
	}
	return kvengine.Staged{
		LSN:    st.ID.LSN,
		Gen:    (st.ID.StageGen << 32) | (st.ResetGen & 0xffffffff),
		Append: st.Append,
		Record: st.Record,
	}, nil
}

func (l *kvShardLog) Finish(ctx context.Context, st kvengine.Staged) error {
	if st.LSN == 0 {
		return nil
	}
	if l.shard.rt.Closed() {
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrEngineClosed)
	}
	if !l.isCurrentTable() {
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced)
	}
	shardStaged := shard.Staged{
		ID: shard.RecordID{
			Term:     st.Record.Term,
			LSN:      st.LSN,
			StageGen: st.Gen >> 32,
		},
		ResetGen: st.Gen & 0xffffffff,
		Append:   st.Append,
		Record:   st.Record,
	}
	if err := l.shard.rt.Finish(ctx, shardStaged); err != nil {
		return mapKVShardErr(err)
	}
	if !l.isCurrentTable() {
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced)
	}
	// a local shard without a worker must apply the record before Finish
	// returns.
	if !l.shard.deferEngineApply && !l.shard.rt.CommitTracking() {
		if err := l.shard.PersistAndApplyCommitted(); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
		}
	}
	return nil
}

func (l *kvShardLog) WaitCommitted(ctx context.Context, lsn uint64) error {
	if l.shard.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !l.isCurrentTable() {
		return engine.ErrFenced
	}
	return mapKVShardErr(l.shard.rt.WaitCommitted(ctx, lsn))
}

// -----------------------------------------------------------------------------
// kvShardEngine: implements shard.Engine + optional capabilities
// -----------------------------------------------------------------------------

type kvShardEngine struct {
	shard *KVShard

	mu                sync.Mutex
	rawEng            kvengine.Engine
	rawEngPtr         atomic.Pointer[kvengine.Engine]
	pendingInstallEng kvengine.Engine
	activeLog         *kvShardLog
	tbl               atomic.Pointer[kvengine.Table]
	stagingPtr        atomic.Pointer[shard.Staging]
	flushInFlight     *kvAsyncFlush
	markedStartup     bool
}

var (
	_ shard.Engine                  = (*kvShardEngine)(nil)
	_ shard.InstallMarkerStore      = (*kvShardEngine)(nil)
	_ shard.QuarantineMarkerStore   = (*kvShardEngine)(nil)
	_ shard.BackgroundErrorChecker  = (*kvShardEngine)(nil)
	_ shard.SnapshotInstallVerifier = (*kvShardEngine)(nil)
	_ shard.SnapshotCutVerifier     = (*kvShardEngine)(nil)
	_ shard.SnapshotInstallAborter  = (*kvShardEngine)(nil)
)

func (e *kvShardEngine) rawEngine() kvengine.Engine {
	if p := e.rawEngPtr.Load(); p != nil {
		return *p
	}
	return nil
}

func (e *kvShardEngine) storeRawEngineLocked(rawEng kvengine.Engine) {
	e.rawEng = rawEng
	e.shard.eng = rawEng
	if rawEng != nil {
		eng := rawEng
		e.rawEngPtr.Store(&eng)
	} else {
		e.rawEngPtr.Store(nil)
	}
}

func (e *kvShardEngine) newTable(rawEng kvengine.Engine) (*kvengine.Table, *kvShardLog, shard.Staging, error) {
	log := &kvShardLog{shard: e.shard}
	observedEng := wrapReadObservingEngine(rawEng, e.shard)
	overlayBytes := e.shard.overlayBytesOverride.Load()
	if overlayBytes <= 0 {
		overlayBytes = e.shard.overlayBytes
	}
	tbl, err := kvengine.NewTable(kvengine.TableOptions{
		Engine:          observedEng,
		Log:             log,
		Clock:           e.shard.clock,
		OverlayBytes:    overlayBytes,
		ApplyBatchBytes: e.shard.applyBatchBytes,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	log.table.Store(tbl)

	var maxOverlay int64 = -1
	if e.shard.deferEngineApply {
		maxOverlay = 0 // defaults to tbl.OverlayBudget()
	}
	baseStaging := kvengine.NewShardStaging(tbl, rawEng, maxOverlay)
	return tbl, log, &kvStagingWrapper{inner: baseStaging, shard: e.shard}, nil
}

func (e *kvShardEngine) installEngine(rawEng kvengine.Engine, tbl *kvengine.Table, log *kvShardLog, staging shard.Staging) {
	e.mu.Lock()
	oldEng := e.rawEng
	if e.activeLog != nil && e.activeLog != log {
		e.activeLog.retired.Store(true)
	}
	e.activeLog = log
	e.storeRawEngineLocked(rawEng)
	if staging != nil {
		st := staging
		e.stagingPtr.Store(&st)
	} else {
		e.stagingPtr.Store(nil)
	}
	e.tbl.Store(tbl)
	e.mu.Unlock()
	if oldEng != nil && oldEng != rawEng {
		e.drainInFlightFlushFor(oldEng)
		_ = oldEng.Close()
	}
}

func (e *kvShardEngine) hasPendingInstallEngine() bool {
	e.mu.Lock()
	has := e.pendingInstallEng != nil
	e.mu.Unlock()
	return has
}

func (e *kvShardEngine) clearPendingInstallEngine() {
	e.mu.Lock()
	e.pendingInstallEng = nil
	e.mu.Unlock()
}

func (e *kvShardEngine) closePendingInstallEngine() {
	e.mu.Lock()
	pend := e.pendingInstallEng
	e.pendingInstallEng = nil
	if pend == nil || e.rawEng != pend {
		e.mu.Unlock()
		return
	}
	oldEng := e.rawEng
	if e.activeLog != nil {
		e.activeLog.retired.Store(true)
		e.activeLog = nil
	}
	e.storeRawEngineLocked(nil)
	e.stagingPtr.Store(nil)
	e.mu.Unlock()
	if oldEng != nil {
		e.drainInFlightFlushFor(oldEng)
		_ = oldEng.Close()
	}
}

func (e *kvShardEngine) closeActiveEngine() {
	e.mu.Lock()
	oldEng := e.rawEng
	if e.activeLog != nil {
		e.activeLog.retired.Store(true)
		e.activeLog = nil
	}
	e.pendingInstallEng = nil
	e.storeRawEngineLocked(nil)
	e.stagingPtr.Store(nil)
	e.mu.Unlock()
	if oldEng != nil {
		e.drainInFlightFlushFor(oldEng)
		_ = oldEng.Close()
	}
}

func (e *kvShardEngine) openFreshEmpty() (*kvengine.Table, error) {
	rawEng, err := e.shard.backend.Open()
	if err != nil {
		return nil, err
	}
	tbl, log, staging, err := e.newTable(rawEng)
	if err != nil {
		_ = rawEng.Close()
		return nil, err
	}
	e.installEngine(rawEng, tbl, log, staging)
	return tbl, nil
}

func (e *kvShardEngine) Staging() shard.Staging {
	if st := e.stagingPtr.Load(); st != nil && *st != nil {
		return *st
	}
	return nopKVStaging{}
}

func (e *kvShardEngine) SpillForHeadroom(_ context.Context, _ uint64) error { return nil }

func (e *kvShardEngine) Checkpoint(ctx context.Context, _ uint64, _ func(uint64) (uint64, error)) shard.CheckpointResult {
	eng := e.rawEngine()
	if eng == nil {
		return shard.CheckpointResult{}
	}
	flushedLSN, err := e.flushEngineContext(ctx, eng)
	if err != nil {
		e.recordFlushStats(err)
		return shard.CheckpointResult{Err: err}
	}
	e.shard.flushErrWarn.Succeed()
	return shard.CheckpointResult{CoveredLSN: flushedLSN}
}

func (e *kvShardEngine) recordFlushStats(err error) {
	if err == nil ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, engine.ErrEngineClosed) {
		return
	}
	e.shard.flushErrors.Add(1)
	msg := err.Error()
	e.shard.lastFlushMsg.Store(&msg)
	if shouldLog, consecutive, suppressed := e.shard.flushErrWarn.Fail(e.shard.clock.MonoNow(), e.shard.clock.Now(), err); shouldLog {
		e.shard.log().Warn("cluster: kv flush failed",
			"shard_id", e.shard.shardID,
			"err", err,
			"consecutive", consecutive,
			"suppressed", suppressed,
		)
	}
}

func (e *kvShardEngine) Recover(_ context.Context) (uint64, error) {
	rawEng, err := e.shard.backend.Open()
	if err != nil {
		return 0, err
	}
	tbl, log, staging, err := e.newTable(rawEng)
	if err != nil {
		_ = rawEng.Close()
		return 0, err
	}
	e.installEngine(rawEng, tbl, log, staging)
	return rawEng.AppliedLSN(), nil
}

func (e *kvShardEngine) OpenInstalledSnapshot(_ context.Context, manifest shard.SnapshotCutManifest) (any, error) {
	if e.shard.rt != nil && !e.shard.rt.Installing() {
		return nil, errors.New("cluster: kv snapshot install is not active")
	}
	return e.shard.backend.CommitInstall(manifest.SnapLSN)
}

func (e *kvShardEngine) VerifyCut(_ context.Context, manifest shard.SnapshotCutManifest, opened any) (uint64, error) {
	newEng, ok := opened.(kvengine.Engine)
	if !ok || newEng == nil {
		return 0, fmt.Errorf("cluster: unexpected opened kv snapshot type %T", opened)
	}
	var (
		engLSN uint64
		err    error
	)
	if cv, ok := e.shard.backend.(CutVerifyingKVSnapshotEngine); ok {
		engLSN, err = cv.VerifyCut(manifest.SnapLSN, newEng)
	} else {
		engLSN = newEng.AppliedLSN()
		if engLSN != manifest.SnapLSN {
			err = fmt.Errorf("cluster: installed kv snapshot applied lsn %d does not match snap lsn %d", engLSN, manifest.SnapLSN)
		}
	}
	if err != nil {
		_ = newEng.Close()
		return engLSN, err
	}
	newTbl, newLog, staging, err := e.newTable(newEng)
	if err != nil {
		_ = newEng.Close()
		return 0, err
	}
	e.installEngine(newEng, newTbl, newLog, staging)
	e.mu.Lock()
	e.pendingInstallEng = newEng
	e.mu.Unlock()
	return engLSN, nil
}

func (e *kvShardEngine) VerifyInstalledSnapshot(ctx context.Context, expectedLSN uint64) (uint64, error) {
	manifest := shard.SnapshotCutManifest{SnapLSN: expectedLSN}
	opened, err := e.OpenInstalledSnapshot(ctx, manifest)
	if err != nil {
		return 0, err
	}
	return e.VerifyCut(ctx, manifest, opened)
}

func (e *kvShardEngine) HasInstallMarker() (bool, error) {
	marked, err := e.shard.backend.HasInstallMarker()
	if err == nil && marked {
		e.mu.Lock()
		e.markedStartup = true
		e.mu.Unlock()
	}
	return marked, err
}

func (e *kvShardEngine) WriteInstallMarker() error {
	err := e.shard.backend.WriteInstallMarker()
	if err != nil && errors.Is(err, engine.ErrInstallMarkerIndeterminate) {
		return fmt.Errorf("%w: %w", shard.ErrInstallMarkerIndeterminate, err)
	}
	return err
}

func (e *kvShardEngine) RemoveInstallMarker() error {
	return e.shard.backend.RemoveInstallMarker()
}

func (e *kvShardEngine) HasQuarantineMarker() (bool, error) { return false, nil }
func (e *kvShardEngine) WriteQuarantineMarker() error       { return nil }
func (e *kvShardEngine) RemoveQuarantineMarker() error      { return nil }

func (e *kvShardEngine) QuarantineLocal(markerLSN, walLSN uint64) error {
	e.shard.emitKVTrace("KV.QuarantineStep1", []any{markerLSN, walLSN}, nil)
	e.closeActiveEngine()
	if err := e.quarantineLocal(markerLSN, walLSN, false); err != nil {
		return err
	}
	e.shard.emitKVTrace("KV.QuarantineStep2", []any{markerLSN, walLSN}, nil)
	return nil
}

func (e *kvShardEngine) quarantineLocal(markerLSN, walLSN uint64, bounded bool) error {
	level, cause := slog.LevelError, "wal_lost_or_damaged"
	if bounded {
		cause = "truncate"
	} else if e.shard.wal != nil {
		if rst, ok := e.shard.wal.ShardResetAnchor(e.shard.shardID); ok && rst.LSN == walLSN {
			level, cause = slog.LevelInfo, "reset"
		}
	}
	return e.shard.backend.Quarantine(markerLSN, e.shard.clock.Now(), level,
		"cause", cause, "fork", bounded, "shard_id", e.shard.shardID, "snapshot_lsn", markerLSN, "wal_durable_lsn", walLSN)
}

func (e *kvShardEngine) WipeLocal() error {
	e.closeActiveEngine()
	if e.shard.rt != nil && e.shard.rt.Installing() {
		if err := e.shard.backend.WipeForInstall(); err != nil {
			return err
		}
		return nil
	}

	e.mu.Lock()
	marked := e.markedStartup
	e.markedStartup = false
	e.mu.Unlock()
	if marked {
		// Finish quarantining if a previous crash occurred between
		// WriteInstallMarker and Quarantine.
		hasData, err := e.shard.backend.HasLocalData()
		if err != nil {
			return err
		}
		if hasData && e.shard.wal != nil {
			if err := e.shard.wal.Flush(); err != nil {
				return err
			}
			walSt, _ := e.shard.wal.ShardState(e.shard.shardID)
			if eng, openErr := e.shard.backend.Open(); openErr == nil {
				markerLSN := eng.AppliedLSN()
				_ = eng.Close()
				if markerLSN > walSt.DurableLSN {
					if err := e.quarantineLocal(markerLSN, walSt.DurableLSN, false); err != nil {
						return err
					}
				}
			}
		}
	}

	if err := e.shard.backend.WipeLocal(); err != nil {
		return err
	}
	if _, err := e.openFreshEmpty(); err != nil {
		return err
	}
	e.shard.emitKVTrace("KV.BeginInstall", nil, nil)
	return nil
}

func (e *kvShardEngine) AbortSnapshotInstall() error {
	e.closeActiveEngine()
	e.shard.backend.AbortInstall()
	if wipeErr := e.shard.backend.WipeLocal(); wipeErr != nil {
		e.shard.log().Error("statestore: failed to wipe local kv engine during aborted snapshot install",
			"shard_id", e.shard.shardID, "err", wipeErr)
		return wipeErr
	}
	if !e.shard.rt.Closed() {
		_, _ = e.openFreshEmpty()
	}
	return nil
}

func (e *kvShardEngine) BackgroundError() error {
	if bg, ok := e.rawEngine().(bgErrorEngine); ok {
		return bg.BackgroundError()
	}
	return nil
}

func (e *kvShardEngine) ClassifyError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}
	if c, ok := kvengine.ClassifyError(err); ok {
		return c, true
	}
	if pebble.IsCorruptionError(err) ||
		errors.Is(err, pebble.ErrCorruption) ||
		errors.Is(err, pebble.ErrReadOnly) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, engine.ErrInstallMarkerIndeterminate) ||
		errors.Is(err, ErrIncompatibleFormat) {
		return shard.ClassFatalStorage, true
	}
	if errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, pebble.ErrClosed) ||
		errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, engine.ErrMutationOutcomeUnknown) ||
		errors.Is(err, engine.ErrNeedCatchup) ||
		errors.Is(err, ErrNeedCatchup) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, ErrCatchupAborted) {
		return shard.ClassRuntimeControl, true
	}
	if errors.Is(err, ErrNotFenced) ||
		errors.Is(err, ErrInvalidMessage) ||
		errors.Is(err, engine.ErrSuffixAlreadyApplied) {
		return shard.ClassCallerValidation, true
	}
	return shard.ClassNone, false
}

func (e *kvShardEngine) Close() error {
	e.mu.Lock()
	eng := e.rawEng
	if e.activeLog != nil {
		e.activeLog.retired.Store(true)
		e.activeLog = nil
	}
	e.pendingInstallEng = nil
	e.storeRawEngineLocked(nil)
	e.stagingPtr.Store(nil)
	e.mu.Unlock()

	var firstErr error
	if eng != nil {
		e.drainInFlightFlushFor(eng)
		if err := eng.Close(); err != nil {
			firstErr = err
		}
	}
	if err := e.shard.backend.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (e *kvShardEngine) drainInFlightFlushFor(eng kvengine.Engine) {
	if eng == nil {
		return
	}
	e.mu.Lock()
	var af *kvAsyncFlush
	if e.flushInFlight != nil && e.flushInFlight.eng == eng {
		af = e.flushInFlight
		e.flushInFlight = nil
	}
	e.mu.Unlock()
	if af != nil {
		<-af.done
	}
}

func (e *kvShardEngine) flushEngineContext(ctx context.Context, eng kvengine.Engine) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if fce, ok := eng.(flushContextEngine); ok {
		lsn, err := fce.FlushContext(ctx)
		if errors.Is(err, context.Canceled) {
			if cause := context.Cause(ctx); errors.Is(cause, context.DeadlineExceeded) {
				err = fmt.Errorf("%w: %v", context.DeadlineExceeded, err)
			}
		}
		return lsn, err
	}
	if err := ctx.Err(); err != nil {
		return 0, contextCauseOrErr(ctx)
	}

	e.mu.Lock()
	af := e.flushInFlight
	if af == nil || af.eng != eng {
		af = &kvAsyncFlush{
			eng:  eng,
			done: make(chan struct{}),
		}
		e.flushInFlight = af
		go func(f *kvAsyncFlush) {
			lsn, err := f.eng.Flush()
			f.lsn = lsn
			f.err = err
			e.mu.Lock()
			if e.flushInFlight == f {
				e.flushInFlight = nil
			}
			e.mu.Unlock()
			close(f.done)
		}(af)
	}
	e.mu.Unlock()

	select {
	case <-af.done:
		return af.lsn, af.err
	case <-ctx.Done():
		return 0, contextCauseOrErr(ctx)
	}
}

// -----------------------------------------------------------------------------
// kvStagingWrapper & nopKVStaging
// -----------------------------------------------------------------------------

type kvStagingWrapper struct {
	inner shard.Staging
	shard *KVShard
}

func (w *kvStagingWrapper) Admit(items []shard.AdmitItem) (bool, error) {
	return w.inner.Admit(items)
}

func (w *kvStagingWrapper) Add(lsn uint64, payload []byte) error {
	return w.inner.Add(lsn, payload)
}

func (w *kvStagingWrapper) SetLastLSN(lsn uint64) { w.inner.SetLastLSN(lsn) }

func (w *kvStagingWrapper) SetPersistedCommitLSN(lsn uint64) { w.inner.SetPersistedCommitLSN(lsn) }

func (w *kvStagingWrapper) MinNonTruncatableLSN() uint64 { return w.inner.MinNonTruncatableLSN() }

func (w *kvStagingWrapper) AdvanceCommit(lsn uint64) { w.inner.AdvanceCommit(lsn) }

func (w *kvStagingWrapper) Apply(upTo uint64) shard.ApplyResult {
	emitTrace := w.shard.rt != nil
	if emitTrace {
		w.shard.emitKVTrace("KV.StartApply", []any{upTo}, map[string]any{"target_lsn": upTo})
	}
	res := w.inner.Apply(upTo)
	if res.Err == nil {
		w.shard.statsMu.Lock()
		w.shard.lastApplyErr = nil
		w.shard.statsMu.Unlock()
		w.shard.applyErrWarn.Succeed()
	} else if !errors.Is(res.Err, engine.ErrEngineClosed) &&
		!errors.Is(res.Err, context.Canceled) &&
		!errors.Is(res.Err, context.DeadlineExceeded) {
		w.shard.statsMu.Lock()
		w.shard.lastApplyErr = res.Err
		w.shard.statsMu.Unlock()
		w.shard.applyErrors.Add(1)
		msg := res.Err.Error()
		w.shard.lastApplyMsg.Store(&msg)
		if shouldLog, consecutive, suppressed := w.shard.applyErrWarn.Fail(w.shard.clock.MonoNow(), w.shard.clock.Now(), res.Err); shouldLog {
			w.shard.log().Warn("cluster: kv apply persisted failed",
				"shard_id", w.shard.shardID,
				"target_lsn", upTo,
				"err", res.Err,
				"consecutive", consecutive,
				"suppressed", suppressed,
			)
		}
	}
	return res
}

func (w *kvStagingWrapper) Truncate(lsn uint64) { w.inner.Truncate(lsn) }

func (w *kvStagingWrapper) Bytes() int64 { return w.inner.Bytes() }

type nopKVStaging struct{}

func (nopKVStaging) Admit([]shard.AdmitItem) (bool, error) { return false, engine.ErrEngineClosed }
func (nopKVStaging) Add(uint64, []byte) error              { return engine.ErrEngineClosed }
func (nopKVStaging) SetLastLSN(uint64)                     {}
func (nopKVStaging) SetPersistedCommitLSN(uint64)          {}
func (nopKVStaging) MinNonTruncatableLSN() uint64          { return 0 }
func (nopKVStaging) AdvanceCommit(uint64)                  {}
func (nopKVStaging) Apply(uint64) shard.ApplyResult {
	return shard.ApplyResult{Err: engine.ErrEngineClosed}
}
func (nopKVStaging) Truncate(uint64) {}
func (nopKVStaging) Bytes() int64    { return 0 }

// -----------------------------------------------------------------------------
// kvReadObservingEngine: routes all Table engine read errors to rt.RecordReadError
// -----------------------------------------------------------------------------

type kvReadObservingEngine struct {
	inner kvengine.Engine
	shard *KVShard
}

func wrapReadObservingEngine(inner kvengine.Engine, s *KVShard) kvengine.Engine {
	base := &kvReadObservingEngine{inner: inner, shard: s}
	vg, hasVG := inner.(kvengine.ValueGetterWithMaxBytes)
	ls, hasLS := inner.(kvengine.ListSnapshotter)
	lm, hasLM := inner.(kvengine.ListMetaScanner)
	rs, hasRS := inner.(kvengine.RangeSnapshotter)
	ps, hasPS := inner.(kvengine.PartitionSeqEngine)
	const (
		bitVG = 1 << iota
		bitLS
		bitLM
		bitRS
	)
	var mask int
	if hasVG {
		mask |= bitVG
	}
	if hasLS {
		mask |= bitLS
	}
	if hasLM {
		mask |= bitLM
	}
	if hasRS {
		mask |= bitRS
	}
	oVG := kvReadObservingVG{base, vg}
	oLS := kvReadObservingLS{base, ls}
	oLM := kvReadObservingLM{base, lm}
	oRS := kvReadObservingRS{base, rs}
	if hasPS {
		oPS := kvReadObservingPS{base, ps}
		switch mask {
		case bitVG | bitLS | bitLM | bitRS:
			return struct {
				*kvReadObservingEngine
				kvReadObservingVG
				kvReadObservingLS
				kvReadObservingLM
				kvReadObservingRS
				kvReadObservingPS
			}{base, oVG, oLS, oLM, oRS, oPS}
		case bitVG | bitLS | bitLM:
			return struct {
				*kvReadObservingEngine
				kvReadObservingVG
				kvReadObservingLS
				kvReadObservingLM
				kvReadObservingPS
			}{base, oVG, oLS, oLM, oPS}
		case bitVG | bitLS | bitRS:
			return struct {
				*kvReadObservingEngine
				kvReadObservingVG
				kvReadObservingLS
				kvReadObservingRS
				kvReadObservingPS
			}{base, oVG, oLS, oRS, oPS}
		case bitVG | bitLM | bitRS:
			return struct {
				*kvReadObservingEngine
				kvReadObservingVG
				kvReadObservingLM
				kvReadObservingRS
				kvReadObservingPS
			}{base, oVG, oLM, oRS, oPS}
		case bitLS | bitLM | bitRS:
			return struct {
				*kvReadObservingEngine
				kvReadObservingLS
				kvReadObservingLM
				kvReadObservingRS
				kvReadObservingPS
			}{base, oLS, oLM, oRS, oPS}
		case bitVG | bitLS:
			return struct {
				*kvReadObservingEngine
				kvReadObservingVG
				kvReadObservingLS
				kvReadObservingPS
			}{base, oVG, oLS, oPS}
		case bitVG | bitLM:
			return struct {
				*kvReadObservingEngine
				kvReadObservingVG
				kvReadObservingLM
				kvReadObservingPS
			}{base, oVG, oLM, oPS}
		case bitVG | bitRS:
			return struct {
				*kvReadObservingEngine
				kvReadObservingVG
				kvReadObservingRS
				kvReadObservingPS
			}{base, oVG, oRS, oPS}
		case bitLS | bitLM:
			return struct {
				*kvReadObservingEngine
				kvReadObservingLS
				kvReadObservingLM
				kvReadObservingPS
			}{base, oLS, oLM, oPS}
		case bitLS | bitRS:
			return struct {
				*kvReadObservingEngine
				kvReadObservingLS
				kvReadObservingRS
				kvReadObservingPS
			}{base, oLS, oRS, oPS}
		case bitLM | bitRS:
			return struct {
				*kvReadObservingEngine
				kvReadObservingLM
				kvReadObservingRS
				kvReadObservingPS
			}{base, oLM, oRS, oPS}
		case bitVG:
			return struct {
				*kvReadObservingEngine
				kvReadObservingVG
				kvReadObservingPS
			}{base, oVG, oPS}
		case bitLS:
			return struct {
				*kvReadObservingEngine
				kvReadObservingLS
				kvReadObservingPS
			}{base, oLS, oPS}
		case bitLM:
			return struct {
				*kvReadObservingEngine
				kvReadObservingLM
				kvReadObservingPS
			}{base, oLM, oPS}
		case bitRS:
			return struct {
				*kvReadObservingEngine
				kvReadObservingRS
				kvReadObservingPS
			}{base, oRS, oPS}
		default:
			return struct {
				*kvReadObservingEngine
				kvReadObservingPS
			}{base, oPS}
		}
	}
	switch mask {
	case bitVG | bitLS | bitLM | bitRS:
		return struct {
			*kvReadObservingEngine
			kvReadObservingVG
			kvReadObservingLS
			kvReadObservingLM
			kvReadObservingRS
		}{base, oVG, oLS, oLM, oRS}
	case bitVG | bitLS | bitLM:
		return struct {
			*kvReadObservingEngine
			kvReadObservingVG
			kvReadObservingLS
			kvReadObservingLM
		}{base, oVG, oLS, oLM}
	case bitVG | bitLS | bitRS:
		return struct {
			*kvReadObservingEngine
			kvReadObservingVG
			kvReadObservingLS
			kvReadObservingRS
		}{base, oVG, oLS, oRS}
	case bitVG | bitLM | bitRS:
		return struct {
			*kvReadObservingEngine
			kvReadObservingVG
			kvReadObservingLM
			kvReadObservingRS
		}{base, oVG, oLM, oRS}
	case bitLS | bitLM | bitRS:
		return struct {
			*kvReadObservingEngine
			kvReadObservingLS
			kvReadObservingLM
			kvReadObservingRS
		}{base, oLS, oLM, oRS}
	case bitVG | bitLS:
		return struct {
			*kvReadObservingEngine
			kvReadObservingVG
			kvReadObservingLS
		}{base, oVG, oLS}
	case bitVG | bitLM:
		return struct {
			*kvReadObservingEngine
			kvReadObservingVG
			kvReadObservingLM
		}{base, oVG, oLM}
	case bitVG | bitRS:
		return struct {
			*kvReadObservingEngine
			kvReadObservingVG
			kvReadObservingRS
		}{base, oVG, oRS}
	case bitLS | bitLM:
		return struct {
			*kvReadObservingEngine
			kvReadObservingLS
			kvReadObservingLM
		}{base, oLS, oLM}
	case bitLS | bitRS:
		return struct {
			*kvReadObservingEngine
			kvReadObservingLS
			kvReadObservingRS
		}{base, oLS, oRS}
	case bitLM | bitRS:
		return struct {
			*kvReadObservingEngine
			kvReadObservingLM
			kvReadObservingRS
		}{base, oLM, oRS}
	case bitVG:
		return struct {
			*kvReadObservingEngine
			kvReadObservingVG
		}{base, oVG}
	case bitLS:
		return struct {
			*kvReadObservingEngine
			kvReadObservingLS
		}{base, oLS}
	case bitLM:
		return struct {
			*kvReadObservingEngine
			kvReadObservingLM
		}{base, oLM}
	case bitRS:
		return struct {
			*kvReadObservingEngine
			kvReadObservingRS
		}{base, oRS}
	default:
		return base
	}
}

func (e *kvReadObservingEngine) observeReadErr(err error) {
	if err != nil && e.shard.rt != nil {
		e.shard.rt.RecordReadError(err)
	}
}

func (e *kvReadObservingEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	err := e.inner.Apply(muts, lsn)
	if err != nil && e.shard.rt != nil {
		e.shard.rt.RecordEngineOpError(err)
	}
	return err
}

func (e *kvReadObservingEngine) AppliedLSN() uint64 { return e.inner.AppliedLSN() }

type kvReadObservingPS struct {
	base *kvReadObservingEngine
	ps   kvengine.PartitionSeqEngine
}

func (e kvReadObservingPS) AppliedPartitionSeq() partition.PartitionSeq {
	return e.ps.AppliedPartitionSeq()
}

func (e kvReadObservingPS) ApplyWithPartitionSeq(muts []kvengine.Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error {
	err := e.ps.ApplyWithPartitionSeq(muts, groupLSN, partSeq)
	if err != nil && e.base.shard.rt != nil {
		e.base.shard.rt.RecordEngineOpError(err)
	}
	return err
}

func (e *kvReadObservingEngine) Flush() (uint64, error) {
	lsn, err := e.inner.Flush()
	if err != nil && e.shard.rt != nil {
		e.shard.rt.RecordEngineOpError(err)
	}
	return lsn, err
}

func (e *kvReadObservingEngine) Close() error { return e.inner.Close() }

func (e *kvReadObservingEngine) GetMeta(k kvstore.Key) (kvstore.Meta, bool, error) {
	meta, ok, err := e.inner.GetMeta(k)
	if err != nil {
		e.observeReadErr(err)
	}
	return meta, ok, err
}

func (e *kvReadObservingEngine) Get(k kvstore.Key) (kvstore.Meta, kvengine.Pinned, bool, error) {
	meta, pin, ok, err := e.inner.Get(k)
	if err != nil {
		e.observeReadErr(err)
	}
	return meta, pin, ok, err
}

func (e *kvReadObservingEngine) GetListItemSeq(k kvstore.Key, itemID string) (uint64, uint32, bool, error) {
	seq, valLen, ok, err := e.inner.GetListItemSeq(k, itemID)
	if err != nil {
		e.observeReadErr(err)
	}
	return seq, valLen, ok, err
}

func (e *kvReadObservingEngine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	err := e.inner.ScanListItems(k, minSeq, maxSeq, fn)
	if err != nil {
		e.observeReadErr(err)
	}
	return err
}

func (e *kvReadObservingEngine) ScanMeta(cursor []byte, limit int, fn func(kvstore.Key, kvstore.Meta) bool) ([]byte, error) {
	next, err := e.inner.ScanMeta(cursor, limit, fn)
	if err != nil {
		e.observeReadErr(err)
	}
	return next, err
}

type kvReadObservingVG struct {
	obs *kvReadObservingEngine
	vg  kvengine.ValueGetterWithMaxBytes
}

func (e kvReadObservingVG) GetWithMaxBytes(k kvstore.Key, maxValBytes int) (kvstore.Meta, kvengine.Pinned, bool, error) {
	meta, pin, ok, err := e.vg.GetWithMaxBytes(k, maxValBytes)
	if err != nil && !errors.Is(err, kvstore.ErrTooLarge) {
		e.obs.observeReadErr(err)
	}
	return meta, pin, ok, err
}

type kvReadObservingLS struct {
	obs *kvReadObservingEngine
	ls  kvengine.ListSnapshotter
}

func (e kvReadObservingLS) NewListSnapshot(k kvstore.Key) (kvengine.ListSnapshot, error) {
	snap, err := e.ls.NewListSnapshot(k)
	if err != nil {
		e.obs.observeReadErr(err)
		return nil, err
	}
	return &kvReadObservingListSnapshot{inner: snap, obs: e.obs}, nil
}

type kvReadObservingLM struct {
	obs *kvReadObservingEngine
	lm  kvengine.ListMetaScanner
}

func (e kvReadObservingLM) ScanListWithMeta(
	k kvstore.Key,
	minSeq, maxSeq uint64,
	checkMeta func(kvstore.Meta) bool,
	fn func(seq uint64, itemID string, val []byte) bool,
) (kvstore.Meta, bool, error) {
	meta, ok, err := e.lm.ScanListWithMeta(k, minSeq, maxSeq, checkMeta, fn)
	if err != nil {
		e.obs.observeReadErr(err)
	}
	return meta, ok, err
}

type kvReadObservingListSnapshot struct {
	inner kvengine.ListSnapshot
	obs   *kvReadObservingEngine
}

func (s *kvReadObservingListSnapshot) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	err := s.inner.ScanListItems(k, minSeq, maxSeq, fn)
	if err != nil {
		s.obs.observeReadErr(err)
	}
	return err
}

func (s *kvReadObservingListSnapshot) Close() error {
	err := s.inner.Close()
	if err != nil {
		s.obs.observeReadErr(err)
	}
	return err
}

type kvReadObservingRS struct {
	obs *kvReadObservingEngine
	rs  kvengine.RangeSnapshotter
}

func (e kvReadObservingRS) NewRangeSnapshot() (kvengine.RangeSnapshot, error) {
	snap, err := e.rs.NewRangeSnapshot()
	if err != nil {
		e.obs.observeReadErr(err)
		return nil, err
	}
	return &kvReadObservingRangeSnapshot{inner: snap, obs: e.obs}, nil
}

type kvReadObservingRangeSnapshot struct {
	inner kvengine.RangeSnapshot
	obs   *kvReadObservingEngine
}

func (s *kvReadObservingRangeSnapshot) ScanRange(
	dirKey kvstore.Key,
	lower, upper string,
	lowerExclusive, keysOnly, reverse bool,
	wantValue func(name string, meta kvstore.Meta) bool,
	fn func(name string, meta kvstore.Meta, val []byte) bool,
) error {
	err := s.inner.ScanRange(dirKey, lower, upper, lowerExclusive, keysOnly, reverse, wantValue, fn)
	if err != nil {
		s.obs.observeReadErr(err)
	}
	return err
}

func (s *kvReadObservingRangeSnapshot) Close() error {
	err := s.inner.Close()
	if err != nil {
		s.obs.observeReadErr(err)
	}
	return err
}
