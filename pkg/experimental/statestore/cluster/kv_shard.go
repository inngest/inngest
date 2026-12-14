package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// DefaultMinKVBlockCacheBytes is the minimum block cache headroom reserved for
// SST index, Bloom filter, and hot meta blocks after accounting for active and
// recycled memtables across all KV replicas mounted on a node.
const DefaultMinKVBlockCacheBytes int64 = 256 << 20

// ValidateSharedPebbleCacheBudget verifies that a node's shared Pebble cache is
// large enough to hold two memtables (active plus recycled) for every mounted
// KV replica and every mounted Queue PebbleColdIndex replica while retaining at
// least minBlockCacheBytes for index, filter, and hot data blocks.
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
	var kvBudget int64
	if kvReplicas > 0 {
		if kvMemTableBytes <= 0 {
			return fmt.Errorf("cluster: kv memtable size must be > 0 when kvReplicas=%d: %w",
				kvReplicas, statestore.ErrInvalidArg)
		}
		if kvMemTableBytes > math.MaxInt64/2 {
			return fmt.Errorf("cluster: shared pebble cache budget overflow for kvMemTableBytes=%d: %w",
				kvMemTableBytes, statestore.ErrInvalidArg)
		}
		perKV := 2 * kvMemTableBytes
		if int64(kvReplicas) > math.MaxInt64/perKV {
			return fmt.Errorf("cluster: shared pebble cache budget overflow for kvReplicas=%d kvMemTableBytes=%d: %w",
				kvReplicas, kvMemTableBytes, statestore.ErrInvalidArg)
		}
		kvBudget = int64(kvReplicas) * perKV
	}
	var queueBudget int64
	if queueReplicas > 0 {
		if queueMemTableBytes <= 0 {
			return fmt.Errorf("cluster: queue cold index memtable size must be > 0 when queueReplicas=%d: %w",
				queueReplicas, statestore.ErrInvalidArg)
		}
		if queueMemTableBytes > math.MaxInt64/2 {
			return fmt.Errorf("cluster: shared pebble cache budget overflow for queueMemTableBytes=%d: %w",
				queueMemTableBytes, statestore.ErrInvalidArg)
		}
		perQueue := 2 * queueMemTableBytes
		if int64(queueReplicas) > math.MaxInt64/perQueue {
			return fmt.Errorf("cluster: shared pebble cache budget overflow for queueReplicas=%d queueMemTableBytes=%d: %w",
				queueReplicas, queueMemTableBytes, statestore.ErrInvalidArg)
		}
		queueBudget = int64(queueReplicas) * perQueue
	}
	if kvBudget > math.MaxInt64-queueBudget {
		return fmt.Errorf("cluster: shared pebble cache budget overflow combining kv (%d) and queue (%d): %w",
			kvBudget, queueBudget, statestore.ErrInvalidArg)
	}
	memTotal := kvBudget + queueBudget
	if memTotal > math.MaxInt64-minBlockCacheBytes {
		return fmt.Errorf("cluster: shared pebble cache budget overflow combining memtables (%d) and minBlockCache (%d): %w",
			memTotal, minBlockCacheBytes, statestore.ErrInvalidArg)
	}
	required := memTotal + minBlockCacheBytes
	if cacheBytes < required {
		return fmt.Errorf(
			"cluster: shared pebble kv cache %d bytes < required %d bytes (%d kv replicas * 2 * %d + %d queue replicas * 2 * %d + %d min block cache): %w",
			cacheBytes, required, kvReplicas, kvMemTableBytes, queueReplicas, queueMemTableBytes, minBlockCacheBytes, statestore.ErrInvalidArg,
		)
	}
	return nil
}

// ValidateKVCacheBudget verifies that a node's shared Pebble cache is large
// enough to hold two memtables (active plus recycled) per KV replica while
// retaining at least minBlockCacheBytes for index, filter, and hot data blocks.
func ValidateKVCacheBudget(cacheBytes, memTableBytes int64, replicasPerNode int, minBlockCacheBytes int64) error {
	return ValidateSharedPebbleCacheBudget(cacheBytes, minBlockCacheBytes, replicasPerNode, memTableBytes, 0, 0)
}

// KVShardConfig configures a KVShard lifecycle shell backing one KV shard.
type KVShardConfig struct {
	ShardID         uint32
	Clock           sys.Clock
	WALCoord        *wal.NodeWALCoordinator
	WAL             *wal.WAL
	Backend         KVSnapshotEngine
	OverlayBytes    int64
	ApplyBatchBytes int
	CommitTracking  bool
	StartFenced     bool

	// DeferEngineApply keeps SetCommittedLSN and ApplyReplicatedWithCommit
	// zero-I/O on the replication hot path by recording the commit watermark in
	// memory (via WAL.RecordCommittedLSN) without writing wal.ckpt or calling
	// Engine.Apply. A node-wide commit-persist loop later persists wal.ckpt and
	// invokes ApplyPersisted(persistedLSN) to drain committed overlay records
	// into the engine while preserving the invariant that the engine never
	// receives records above wal.PersistedCommittedLSN.
	//
	// When false (standalone mode), SetCommittedLSN, ApplyReplicatedWithCommit,
	// and single-node Finish persist the commit watermark via
	// WAL.PersistCommittedLSN before calling Table.Commit.
	DeferEngineApply bool

	// OnOverlayPressure is invoked when DeferEngineApply is true and the
	// table's overlay byte usage reaches OverlayPressureBytes, waking the
	// node-wide commit-persist loop early.
	OnOverlayPressure func()

	// OverlayPressureBytes is the overlay byte threshold that triggers
	// OnOverlayPressure. Zero defaults to half of OverlayBytes (or half of
	// kvstore.DefaultOverlayBytes when OverlayBytes is zero).
	OverlayPressureBytes int64

	// NodeID identifies the hosting node in KV.* trace events when TraceSink is set.
	NodeID string

	// TraceSink, when non-nil, receives structured KV.* pipeline transition
	// events for trace conformance checking against spec/KVPipeline.tla.
	TraceSink func(TraceEvent)
}

// KVShard connects a kvengine.Table and kvengine.Engine (kvpebble.Engine or
// kvstore.MemEngine) to the shared node WAL, fencing, replication, WAL
// reclamation, quarantine, and FileSnapshotStore catchup lifecycle.
type KVShard struct {
	shardID              uint32
	nodeID               string
	traceSink            func(TraceEvent)
	clock                sys.Clock
	walCoord             *wal.NodeWALCoordinator
	wal                  *wal.WAL
	backend              KVSnapshotEngine
	overlayBytes         int64
	applyBatchBytes      int
	deferEngineApply     bool
	onOverlayPressure    func()
	overlayPressureBytes int64

	// the order of these locks and of the kvengine.Table locks is the rank
	// table in pkg/statestore/internal/lockrank/ranks.go.  a build with the
	// tag lockrank panics when a goroutine locks them out of that order.
	reclaimMu lockrank.Mutex[lockrank.KVReclaim]
	applyMu   lockrank.Mutex[lockrank.KVApply]
	stageMu   lockrank.RWMutex[lockrank.KVStage]
	unfenceMu lockrank.Mutex[lockrank.KVUnfence]

	applyStateMu    lockrank.Mutex[lockrank.KVApplyState]
	applyCond       *sync.Cond
	applyPauseCount int
	applyInFlight   int
	opPauseCount    int
	opActive        int
	lastApplyErr    error
	flushErr        error
	flushPending    *flushPendingWait

	applyWakeCh   chan struct{}
	applyStopCh   chan struct{}
	applyDoneCh   chan struct{}
	applyStopOnce sync.Once

	resetGen        atomic.Uint64
	beforeApplyHook atomic.Pointer[func()]
	afterApplyHook  atomic.Pointer[func()]

	eng   kvengine.Engine
	table atomic.Pointer[kvengine.Table]

	hookMu     lockrank.RWMutex[lockrank.KVHook]
	repHook    engine.ReplicationHook
	waiterMu   lockrank.RWMutex[lockrank.KVWaiter]
	readWaiter engine.ReadCommitWaiter
	tailMu     lockrank.RWMutex[lockrank.KVTail]
	tail       *Tail

	commitWaitMu lockrank.Mutex[lockrank.KVCommitWait]
	commitWaitCh chan struct{}

	// flushInFlightMu deduplicates async eng.Flush() goroutines when an engine
	// does not implement FlushContext and ReclaimWALContext times out repeatedly.
	flushInFlightMu sync.Mutex
	flushInFlight   *kvAsyncFlush

	applyErrors  atomic.Uint64
	flushErrors  atomic.Uint64
	lastApplyMsg atomic.Pointer[string]
	lastFlushMsg atomic.Pointer[string]
	applyErrWarn storemetrics.WarnLimiter
	flushErrWarn storemetrics.WarnLimiter

	term           atomic.Uint64
	stageGen       atomic.Uint64
	fenced         atomic.Bool
	replicaOnly    atomic.Bool
	appliedLSN     atomic.Uint64
	committedLSN   atomic.Uint64
	walLastLSN     atomic.Uint64
	noWALLSN       atomic.Uint64
	commitTracking atomic.Bool
	installing     atomic.Bool
	needsCatchup   atomic.Bool
	walForgotten   atomic.Bool
	closing        atomic.Bool
	closed         atomic.Bool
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

type flushPendingWait struct {
	done chan struct{}
	err  error
}

type flushContextEngine interface {
	FlushContext(ctx context.Context) (uint64, error)
}

type bgErrorEngine interface {
	BackgroundError() error
}

var (
	_ shardStore               = (*KVShard)(nil)
	_ followerStore            = (*KVShard)(nil)
	_ commitTrackedStore       = (*KVShard)(nil)
	_ contextFlushPendingStore = (*KVShard)(nil)
	_ healthCheckStore         = (*KVShard)(nil)
	_ reclaimableStore         = (*KVShard)(nil)
	_ io.Closer                = (*KVShard)(nil)
	_ FileSnapshotStore        = (*KVShard)(nil)
	_ PinnedSnapshotStore      = (*KVShard)(nil)
	_ ReusableSnapshotStore    = (*KVShard)(nil)
	_ kvengine.Log             = (*kvShardLog)(nil)
)

// OpenKVShard opens a KVShard, checks for leftover install markers or an engine
// ahead of the WAL (quarantining when needed), and replays durable WAL records
// above the engine's applied LSN into the table overlay.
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
	w := cfg.WAL
	if w == nil && cfg.WALCoord != nil {
		w = cfg.WALCoord.WAL()
	}
	overlayLimit := cfg.OverlayBytes
	if overlayLimit == 0 {
		overlayLimit = kvengine.DefaultOverlayBytes
	}
	pressureBytes := cfg.OverlayPressureBytes
	if pressureBytes == 0 {
		pressureBytes = overlayLimit / 2
	}

	s := &KVShard{
		shardID:              cfg.ShardID,
		nodeID:               cfg.NodeID,
		traceSink:            cfg.TraceSink,
		clock:                clk,
		walCoord:             cfg.WALCoord,
		wal:                  w,
		backend:              cfg.Backend,
		overlayBytes:         cfg.OverlayBytes,
		applyBatchBytes:      cfg.ApplyBatchBytes,
		deferEngineApply:     cfg.DeferEngineApply,
		onOverlayPressure:    cfg.OnOverlayPressure,
		overlayPressureBytes: pressureBytes,
		commitWaitCh:         make(chan struct{}),
	}
	s.applyCond = sync.NewCond(&s.applyStateMu)
	s.commitTracking.Store(cfg.CommitTracking)
	s.fenced.Store(cfg.StartFenced)

	if s.walCoord != nil {
		s.walCoord.RegisterShard(s.shardID)
	}
	if err := s.openAndRecover(); err != nil {
		if s.eng != nil {
			_ = s.eng.Close()
			s.eng = nil
		}
		if s.walCoord != nil {
			s.walCoord.UnregisterShard(s.shardID)
		}
		return nil, err
	}
	s.emitKVTrace("KV.Open", nil, nil)
	if s.deferEngineApply {
		s.applyWakeCh = make(chan struct{}, 1)
		s.applyStopCh = make(chan struct{})
		s.applyDoneCh = make(chan struct{})
		go s.runApplyWorker()
	}
	return s, nil
}

func (s *KVShard) newTable(eng kvengine.Engine) (*kvengine.Table, error) {
	log := &kvShardLog{shard: s}
	tbl, err := kvengine.NewTable(kvengine.TableOptions{
		Engine:          eng,
		Log:             log,
		Clock:           s.clock,
		OverlayBytes:    s.overlayBytes,
		ApplyBatchBytes: s.applyBatchBytes,
	})
	if err != nil {
		return nil, err
	}
	log.table.Store(tbl)
	return tbl, nil
}

var (
	errMissingWALPrefix = errors.New("cluster: kv engine marker is behind retained wal prefix")
	// ErrNotFenced is returned when a truncate operation is called on a shard
	// whose primary writes are not fenced.
	ErrNotFenced = errors.New("cluster: kv shard must be fenced before truncate")
)

func (s *KVShard) openAndRecover() error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	marked, err := s.backend.HasInstallMarker()
	if err != nil {
		return err
	}
	if marked {
		// An install or quarantine was in progress before a crash. Keep the
		// marker intact until a future ResetFromSnapshot completes, wipe or
		// finish quarantining any leftover engine data, and reset the shard WAL
		// anchor to 0.
		s.needsCatchup.Store(true)
		s.fenced.Store(true)

		if err := s.handleMarkedStartupLocked(); err != nil {
			return err
		}
		return s.resetToEmptyLocked()
	}

	eng, err := s.backend.Open()
	if err != nil {
		return err
	}
	markerLSN := eng.AppliedLSN()

	if s.wal == nil {
		tbl, err := s.newTable(eng)
		if err != nil {
			_ = eng.Close()
			return err
		}
		if markerLSN > 0 {
			if err := tbl.Commit(markerLSN); err != nil {
				_ = eng.Close()
				return err
			}
		}
		s.applyStateMu.Lock()
		s.eng = eng
		s.applyStateMu.Unlock()
		s.table.Store(tbl)
		s.appliedLSN.Store(markerLSN)
		s.committedLSN.Store(markerLSN)
		s.walLastLSN.Store(markerLSN)
		s.noWALLSN.Store(markerLSN)
		return nil
	}

	if err := s.wal.Flush(); err != nil {
		_ = eng.Close()
		return err
	}
	walSt, _ := s.wal.ShardState(s.shardID)
	if markerLSN > walSt.DurableLSN {
		// The engine contains durable records that the WAL no longer has.
		// Persist install.inprogress FIRST before moving the engine directory
		// to quarantine so any crash during quarantine leaves NeedsCatchup set.
		if err := s.backend.WriteInstallMarker(); err != nil {
			_ = eng.Close()
			return err
		}
		s.needsCatchup.Store(true)
		s.fenced.Store(true)
		s.emitKVTrace("KV.QuarantineStep1", []any{markerLSN, walSt.DurableLSN}, nil)
		if err := eng.Close(); err != nil {
			return err
		}
		if err := s.quarantineLocalLocked(markerLSN, walSt.DurableLSN, false); err != nil {
			return err
		}
		if err := s.resetToEmptyLocked(); err != nil {
			return err
		}
		s.emitKVTrace("KV.QuarantineStep2", []any{markerLSN, walSt.DurableLSN}, nil)
		return nil
	}

	ckpt := s.wal.Checkpoint(s.shardID)
	wantFrom := markerLSN + 1
	rstAnchor, hasReset := s.wal.ShardResetAnchor(s.shardID)

	refuseMissingPrefix := func(reason string) error {
		if err := s.backend.WriteInstallMarker(); err != nil {
			_ = eng.Close()
			return err
		}
		s.needsCatchup.Store(true)
		s.fenced.Store(true)
		if err := eng.Close(); err != nil {
			return err
		}
		slog.Error("statestore: kv engine marker is behind retained wal prefix and requires catchup",
			"cause", reason,
			"shard_id", s.shardID,
			"marker_lsn", markerLSN,
			"wal_durable_lsn", walSt.DurableLSN,
			"wal_checkpoint", ckpt)
		if err := s.backend.WipeLocal(); err != nil {
			return err
		}
		return s.resetToEmptyLocked()
	}

	if ckpt > wantFrom {
		return refuseMissingPrefix("wal_checkpoint_ahead_of_engine")
	}
	if hasReset && rstAnchor.LSN > markerLSN {
		return refuseMissingPrefix("wal_reset_ahead_of_engine")
	}

	tbl, err := s.newTable(eng)
	if err != nil {
		_ = eng.Close()
		return err
	}

	if walSt.LastTerm > s.term.Load() {
		s.term.Store(walSt.LastTerm)
	}
	lastSeenLSN := max(markerLSN, walSt.DurableLSN)

	computeInitCommit := func(maxLSN uint64) uint64 {
		if !s.commitTracking.Load() {
			return maxLSN
		}
		c := s.wal.CommittedLSN(s.shardID)
		if ckpt > 0 && ckpt-1 > c {
			c = ckpt - 1
		}
		if markerLSN > c {
			c = markerLSN
		}
		if c > maxLSN {
			c = maxLSN
		}
		return c
	}

	initCommit := computeInitCommit(lastSeenLSN)
	var persistedInitCommit uint64
	ensureCommitPersisted := func(target uint64) error {
		if target == 0 || persistedInitCommit >= target {
			return nil
		}
		if err := s.wal.PersistCommittedLSN(s.shardID, target); err != nil {
			return err
		}
		persistedInitCommit = target
		return nil
	}

	drainThreshold := tbl.OverlayBudget() / 2
	if drainThreshold <= 0 {
		drainThreshold = 1
	}

	if walSt.DurableLSN > markerLSN {
		var sawAny bool
		err := s.wal.ReplayShardRange(s.shardID, wantFrom, 0, func(rec wal.Record) error {
			if !sawAny {
				sawAny = true
				if s.wal.PerShardLSN() && rec.LSN != wantFrom {
					return errMissingWALPrefix
				}
				if !s.wal.PerShardLSN() && ckpt < wantFrom && (!hasReset || rstAnchor.LSN != markerLSN) && s.wal.OldestRetainedLSN() > wantFrom {
					// In global-LSN mode, another shard's writes and segment
					// reclamation can advance OldestRetainedLSN past wantFrom
					// without losing any record of this shard once wal.ckpt
					// durably covers wantFrom (or a reset anchor at markerLSN
					// is still retained). Refuse only when neither proves the
					// prefix is intact.
					return errMissingWALPrefix
				}
			}
			if rec.Term > s.term.Load() {
				s.term.Store(rec.Term)
			}
			if rec.LSN > lastSeenLSN {
				lastSeenLSN = rec.LSN
			}
			if rec.Type == wal.RecTermBarrier {
				tb, decErr := wal.DecodeTermBarrier(rec.Payload)
				if decErr != nil {
					return decErr
				}
				if tb.Term > s.term.Load() {
					s.term.Store(tb.Term)
				}
				return nil
			}
			if rec.Type != wal.RecKVOp {
				return nil
			}
			if err := tbl.AddReplicated(rec.LSN, rec.Payload); err != nil {
				return err
			}
			// Drain committed records incrementally during startup replay so
			// large WALs stay within the overlay memory budget while preserving
			// the invariant that wal.ckpt is durable before any engine apply.
			if rec.LSN <= initCommit && tbl.OverlayBytes() >= drainThreshold {
				if err := ensureCommitPersisted(initCommit); err != nil {
					return err
				}
				if err := tbl.Commit(rec.LSN); err != nil {
					return err
				}
			}
			return nil
		})
		if errors.Is(err, errMissingWALPrefix) || (err == nil && !sawAny) {
			return refuseMissingPrefix("wal_prefix_missing")
		}
		if err != nil {
			_ = eng.Close()
			return err
		}
	}

	tbl.SetLastLSN(lastSeenLSN)

	initCommit = computeInitCommit(lastSeenLSN)
	if initCommit > 0 {
		if err := ensureCommitPersisted(initCommit); err != nil {
			_ = eng.Close()
			return err
		}
		if err := tbl.Commit(initCommit); err != nil {
			_ = eng.Close()
			return err
		}
	}

	s.applyStateMu.Lock()
	s.eng = eng
	s.lastApplyErr = nil
	s.flushErr = nil
	s.applyStateMu.Unlock()
	s.table.Store(tbl)
	s.committedLSN.Store(initCommit)
	s.appliedLSN.Store(max(initCommit, eng.AppliedLSN()))
	s.walLastLSN.Store(lastSeenLSN)
	if s.walCoord != nil && markerLSN > 0 {
		s.walCoord.UpdateCheckpoint(s.shardID, markerLSN+1)
	}
	return nil
}

// handleMarkedStartupLocked finishes quarantining an engine that was ahead of
// the WAL if a previous crash happened between WriteInstallMarker and
// Quarantine; otherwise it wipes any partial snapshot install directory.
func (s *KVShard) handleMarkedStartupLocked() error {
	hasData, err := s.backend.HasLocalData()
	if err != nil {
		return err
	}
	if hasData && s.wal != nil {
		if err := s.wal.Flush(); err != nil {
			return err
		}
		walSt, _ := s.wal.ShardState(s.shardID)
		if eng, openErr := s.backend.Open(); openErr == nil {
			markerLSN := eng.AppliedLSN()
			_ = eng.Close()
			if markerLSN > walSt.DurableLSN {
				if err := s.quarantineLocalLocked(markerLSN, walSt.DurableLSN, false); err != nil {
					return err
				}
				return s.backend.WipeLocal()
			}
		}
	}
	return s.backend.WipeLocal()
}

func (s *KVShard) quarantineLocalLocked(markerLSN, walLSN uint64, bounded bool) error {
	level, cause := slog.LevelError, "wal_lost_or_damaged"
	if bounded {
		cause = "truncate"
	} else if s.wal != nil {
		if rst, ok := s.wal.ShardResetAnchor(s.shardID); ok && rst.LSN == walLSN {
			level, cause = slog.LevelInfo, "reset"
		}
	}
	return s.backend.Quarantine(markerLSN, s.clock.Now(), level,
		"cause", cause, "fork", bounded, "shard_id", s.shardID, "snapshot_lsn", markerLSN, "wal_durable_lsn", walLSN)
}

func (s *KVShard) resetToEmptyLocked() error {
	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, 0, 0, 0); err != nil {
			return err
		}
	}
	if s.walCoord != nil {
		s.walCoord.ResetShardCheckpoint(s.shardID, 0)
	}
	eng, err := s.backend.Open()
	if err != nil {
		return err
	}
	tbl, err := s.newTable(eng)
	if err != nil {
		_ = eng.Close()
		return err
	}
	s.resetGen.Add(1)
	s.stageGen.Add(1)
	s.applyStateMu.Lock()
	oldEng := s.eng
	s.eng = eng
	s.lastApplyErr = nil
	s.flushErr = nil
	s.table.Store(tbl)
	s.applyStateMu.Unlock()
	if oldEng != nil {
		s.drainInFlightFlushFor(oldEng)
		_ = oldEng.Close()
	}
	s.term.Store(0)
	s.appliedLSN.Store(0)
	s.committedLSN.Store(0)
	s.walLastLSN.Store(0)
	s.emitKVTrace("KV.BeginInstall", nil, nil)
	return nil
}

// ShardID returns this shard's identifier.
func (s *KVShard) ShardID() uint32 {
	return s.shardID
}

// emitKVTrace reports one KV pipeline lifecycle transition when TraceSink is set.
func (s *KVShard) emitKVTrace(action string, params []any, extra map[string]any) {
	if s.traceSink == nil {
		return
	}
	st := map[string]any{
		"node_id":       s.nodeID,
		"shard_id":      s.shardID,
		"kv_shard":      s,
		"fenced":        s.fenced.Load(),
		"needs_catchup": s.needsCatchup.Load(),
		"installing":    s.installing.Load(),
		"committed_lsn": s.committedLSN.Load(),
		"applied_lsn":   s.appliedLSN.Load(),
		"wal_last_lsn":  s.walLastLSN.Load(),
		"term":          s.term.Load(),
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

// Table returns the active kvengine.Table backed by this shard's engine and WAL.
func (s *KVShard) Table() *kvengine.Table {
	return s.table.Load()
}

// WithTable runs fn against the shard's active kvengine.Table while pinning the
// underlying engine open so concurrent snapshot installs or Close wait for fn
// to return before closing the engine.
func (s *KVShard) WithTable(fn func(tbl *kvengine.Table) error) error {
	s.applyStateMu.Lock()
	if s.closed.Load() || s.closing.Load() {
		s.applyStateMu.Unlock()
		return engine.ErrEngineClosed
	}
	tbl := s.table.Load()
	if s.installing.Load() || s.opPauseCount > 0 || s.eng == nil || tbl == nil {
		s.applyStateMu.Unlock()
		return engine.ErrFenced
	}
	s.opActive++
	s.applyStateMu.Unlock()

	defer func() {
		s.applyStateMu.Lock()
		s.opActive--
		if s.opActive == 0 {
			s.applyCond.Broadcast()
		}
		s.applyStateMu.Unlock()
	}()

	return fn(tbl)
}

// pauseAndDrainOps blocks new WithTable calls and waits for all in-flight
// WithTable calls to finish. Callers MUST NOT hold reclaimMu or applyMu when
// calling pauseAndDrainOps, because an in-flight Table operation may acquire
// applyMu on its commit path.
func (s *KVShard) pauseAndDrainOps() {
	s.applyStateMu.Lock()
	s.opPauseCount++
	for s.opActive > 0 {
		s.applyCond.Wait()
	}
	s.applyStateMu.Unlock()
}

// resumeOps releases a pause acquired by pauseAndDrainOps.
func (s *KVShard) resumeOps() {
	s.applyStateMu.Lock()
	if s.opPauseCount > 0 {
		s.opPauseCount--
	}
	s.applyStateMu.Unlock()
}

// EngineAppliedLSN returns the underlying kvengine.Engine's AppliedLSN (the
// highest LSN applied to the engine, which is always <= persistedCommitted).
func (s *KVShard) EngineAppliedLSN() uint64 {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	return s.engineAppliedLSNLocked()
}

func (s *KVShard) engineAppliedLSNLocked() uint64 {
	if s.eng == nil {
		return 0
	}
	return s.eng.AppliedLSN()
}

// SetReplicationHook installs or clears the replication hook invoked after
// staging a primary KV mutation into the WAL.
func (s *KVShard) SetReplicationHook(hook engine.ReplicationHook) {
	s.hookMu.Lock()
	s.repHook = hook
	s.hookMu.Unlock()
}

func (s *KVShard) getReplicationHook() engine.ReplicationHook {
	s.hookMu.RLock()
	h := s.repHook
	s.hookMu.RUnlock()
	return h
}

// SetTail wires an optional live replication Tail notified on primary Finish
// when no ReplicationHook is installed.
func (s *KVShard) SetTail(tail *Tail) {
	s.tailMu.Lock()
	s.tail = tail
	s.tailMu.Unlock()
}

func (s *KVShard) getTail() *Tail {
	s.tailMu.RLock()
	t := s.tail
	s.tailMu.RUnlock()
	return t
}

// EnableCommitTracking explicitly enables or disables committed-only visibility
// tracking.
func (s *KVShard) EnableCommitTracking(enabled bool) {
	s.commitTracking.Store(enabled)
}

// SetReadCommitWaiter installs or clears the waiter invoked when a reader or
// writer encounters an uncommitted overlay record.
func (s *KVShard) SetReadCommitWaiter(fn engine.ReadCommitWaiter) {
	s.waiterMu.Lock()
	s.readWaiter = fn
	s.waiterMu.Unlock()
	if fn != nil {
		s.commitTracking.Store(true)
	}
}

func (s *KVShard) getReadCommitWaiter() engine.ReadCommitWaiter {
	s.waiterMu.RLock()
	fn := s.readWaiter
	s.waiterMu.RUnlock()
	return fn
}

func (s *KVShard) broadcastCommitWaiters() {
	s.commitWaitMu.Lock()
	close(s.commitWaitCh)
	s.commitWaitCh = make(chan struct{})
	s.commitWaitMu.Unlock()
}

func (s *KVShard) maybeNotifyOverlayPressure() {
	if !s.deferEngineApply || s.onOverlayPressure == nil {
		return
	}
	tbl := s.table.Load()
	if tbl == nil {
		return
	}
	if tbl.OverlayBytes() >= s.overlayPressureBytes {
		s.onOverlayPressure()
	}
}

// clientWritesBlocked reads fenced before replicaOnly so UnfenceFollower
// (which sets replicaOnly before clearing fenced) never opens a window for
// client writes on a follower.
func (s *KVShard) clientWritesBlocked() bool {
	return s.fenced.Load() || s.replicaOnly.Load()
}

// -----------------------------------------------------------------------------
// kvengine.Log adapter
// -----------------------------------------------------------------------------

type kvShardLog struct {
	shard *KVShard
	table atomic.Pointer[kvengine.Table]
}

func (l *kvShardLog) isCurrentTable() bool {
	tbl := l.table.Load()
	return tbl != nil && l.shard.table.Load() == tbl
}

func (l *kvShardLog) Stage(payload []byte) (kvengine.Staged, error) {
	s := l.shard
	if s.closed.Load() || s.closing.Load() {
		return kvengine.Staged{}, engine.ErrEngineClosed
	}
	s.stageMu.RLock()
	if s.closed.Load() || s.closing.Load() {
		s.stageMu.RUnlock()
		return kvengine.Staged{}, engine.ErrEngineClosed
	}
	if s.clientWritesBlocked() || !l.isCurrentTable() {
		s.stageMu.RUnlock()
		return kvengine.Staged{}, engine.ErrFenced
	}
	gen := s.stageGen.Load()
	if s.wal == nil {
		lsn := s.noWALLSN.Add(1)
		term := s.term.Load()
		s.stageMu.RUnlock()
		s.advanceWALLastLSN(lsn)
		return kvengine.Staged{
			LSN: lsn,
			Gen: gen,
			Record: wal.Record{
				Type:    wal.RecKVOp,
				ShardID: s.shardID,
				Term:    term,
				LSN:     lsn,
				Payload: payload,
			},
		}, nil
	}

	s.ensureWALRegistered()
	forceSync := s.walCoord == nil || s.walCoord.IsAutoSync(s.shardID)
	rec := wal.Record{
		Type:    wal.RecKVOp,
		ShardID: s.shardID,
		Term:    s.term.Load(),
		Payload: payload,
	}
	sa, err := s.wal.AppendStagedSync(rec, forceSync)
	s.stageMu.RUnlock()
	if err != nil {
		return kvengine.Staged{}, err
	}
	rec.LSN = sa.LSN
	rec.Term = sa.Term
	rec.PrefixHash = sa.PrefixHash
	s.advanceWALLastLSN(sa.LSN)
	return kvengine.Staged{
		LSN:    sa.LSN,
		Gen:    gen,
		Append: sa,
		Record: rec,
	}, nil
}

func (l *kvShardLog) Finish(ctx context.Context, st kvengine.Staged) error {
	s := l.shard
	if st.LSN == 0 {
		return nil
	}
	wrapUnknown := func(err error) error {
		if err == nil {
			return nil
		}
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			return err
		}
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
	}
	stale := func() bool {
		return !l.isCurrentTable() || s.stageGen.Load() != st.Gen || s.term.Load() != st.Record.Term
	}
	if s.closed.Load() || s.closing.Load() {
		return wrapUnknown(engine.ErrEngineClosed)
	}
	if s.fenced.Load() || stale() {
		return wrapUnknown(engine.ErrFenced)
	}

	waitLocal := func() error {
		if s.wal == nil {
			s.emitKVTrace("KV.Stage", []any{st.LSN}, map[string]any{"lsn": st.LSN})
			return nil
		}
		if err := s.wal.WaitDurable(st.Append); err != nil {
			return err
		}
		s.emitKVTrace("KV.Stage", []any{st.LSN}, map[string]any{"lsn": st.LSN})
		return nil
	}

	if hook := s.getReplicationHook(); hook != nil {
		// Clone Payload before passing rec to the hook because Table releases
		// its pooled overlay buffer as soon as Finish returns, while Tail or
		// Replicator may retain rec.Payload afterwards.
		rec := st.Record
		rec.Payload = bytes.Clone(rec.Payload)
		if lsh, ok := hook.(localSyncReplicationHook); ok {
			if err := lsh.OnMutationWithLocalSync(ctx, rec, waitLocal); err != nil {
				return wrapUnknown(err)
			}
		} else {
			if err := waitLocal(); err != nil {
				return wrapUnknown(err)
			}
			if err := hook.OnMutation(ctx, rec); err != nil {
				return wrapUnknown(err)
			}
		}
		if stale() {
			return wrapUnknown(engine.ErrFenced)
		}
		if !s.commitTracking.Load() {
			if err := s.commitOnPrimaryFinish(st.LSN); err != nil {
				return wrapUnknown(err)
			}
		} else if fn := s.getReadCommitWaiter(); fn != nil && s.committedLSN.Load() < st.LSN {
			if err := s.waitCommittedFor(ctx, st.LSN, l, true, st.Gen, st.Record.Term); err != nil {
				return wrapUnknown(err)
			}
		}
		if stale() {
			return wrapUnknown(engine.ErrFenced)
		}
		s.maybeNotifyOverlayPressure()
		return nil
	}

	if err := waitLocal(); err != nil {
		return wrapUnknown(err)
	}
	if s.fenced.Load() || stale() {
		return wrapUnknown(engine.ErrFenced)
	}
	if tail := s.getTail(); tail != nil {
		rec := st.Record
		rec.Payload = bytes.Clone(rec.Payload)
		tail.Append(rec)
	}
	if s.fenced.Load() || stale() {
		return wrapUnknown(engine.ErrFenced)
	}
	if !s.commitTracking.Load() {
		if err := s.commitOnPrimaryFinish(st.LSN); err != nil {
			return wrapUnknown(err)
		}
		if stale() {
			return wrapUnknown(engine.ErrFenced)
		}
		s.maybeNotifyOverlayPressure()
		return nil
	}
	if err := s.waitCommittedFor(ctx, st.LSN, l, true, st.Gen, st.Record.Term); err != nil {
		return wrapUnknown(err)
	}
	if stale() {
		return wrapUnknown(engine.ErrFenced)
	}
	s.maybeNotifyOverlayPressure()
	return nil
}

func (l *kvShardLog) WaitCommitted(ctx context.Context, lsn uint64) error {
	return l.shard.waitCommittedFor(ctx, lsn, l, false, 0, 0)
}

func (s *KVShard) commitOnPrimaryFinish(lsn uint64) error {
	if s.deferEngineApply {
		s.advanceCommittedWatermarkOnly(lsn)
		return nil
	}
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	return s.persistAndCommitLocked(lsn)
}

func (s *KVShard) waitCommittedFor(ctx context.Context, lsn uint64, log *kvShardLog, checkGen bool, expectedGen, expectedTerm uint64) error {
	stale := func() bool {
		if log != nil && !log.isCurrentTable() {
			return true
		}
		if checkGen && (s.stageGen.Load() != expectedGen || s.term.Load() != expectedTerm) {
			return true
		}
		return false
	}
	if s.closed.Load() || s.closing.Load() {
		return engine.ErrEngineClosed
	}
	if stale() {
		return engine.ErrFenced
	}
	if lsn == 0 || s.committedLSN.Load() >= lsn {
		if stale() {
			return engine.ErrFenced
		}
		return nil
	}
	if s.fenced.Load() {
		return engine.ErrFenced
	}
	if fn := s.getReadCommitWaiter(); fn != nil {
		if err := fn(ctx, lsn); err != nil {
			if !stale() && s.committedLSN.Load() >= lsn {
				return nil
			}
			if stale() || errors.Is(err, ErrNotPrimary) {
				return engine.ErrFenced
			}
			return err
		}
		if stale() {
			return engine.ErrFenced
		}
		if s.committedLSN.Load() < lsn {
			s.SetCommittedLSN(lsn)
		}
		return nil
	}
	if !s.commitTracking.Load() {
		return nil
	}
	for {
		s.commitWaitMu.Lock()
		if s.closed.Load() || s.closing.Load() {
			s.commitWaitMu.Unlock()
			return engine.ErrEngineClosed
		}
		if stale() {
			s.commitWaitMu.Unlock()
			return engine.ErrFenced
		}
		if s.committedLSN.Load() >= lsn {
			s.commitWaitMu.Unlock()
			return nil
		}
		if s.fenced.Load() {
			s.commitWaitMu.Unlock()
			return engine.ErrFenced
		}
		ch := s.commitWaitCh
		s.commitWaitMu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// -----------------------------------------------------------------------------
// Commit, apply, and overlay drain
// -----------------------------------------------------------------------------

func (s *KVShard) advanceAppliedLSN(lsn uint64) {
	for {
		cur := s.appliedLSN.Load()
		if lsn <= cur {
			return
		}
		if s.appliedLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (s *KVShard) advanceWALLastLSN(lsn uint64) {
	for {
		cur := s.walLastLSN.Load()
		if lsn <= cur {
			return
		}
		if s.walLastLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (s *KVShard) advanceCommittedWatermarkOnly(lsn uint64) bool {
	for {
		cur := s.committedLSN.Load()
		if lsn <= cur {
			return false
		}
		if s.committedLSN.CompareAndSwap(cur, lsn) {
			if tbl := s.table.Load(); tbl != nil {
				tbl.AdvanceCommit(lsn)
			}
			if s.wal != nil && lsn > 0 {
				s.wal.RecordCommittedLSN(s.shardID, lsn)
			}
			s.broadcastCommitWaiters()
			s.emitKVTrace("KV.AdvanceCommit", []any{lsn}, map[string]any{"lsn": lsn})
			return true
		}
	}
}

// persistAndCommitLocked durably persists lsn in wal.ckpt BEFORE applying any
// overlay records up to lsn to the engine, preserving the invariant that the
// engine never receives a record above wal.PersistedCommittedLSN.
func (s *KVShard) persistAndCommitLocked(lsn uint64) error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.installing.Load() || s.needsCatchup.Load() {
		return nil
	}
	if lsn == 0 {
		return nil
	}
	if s.wal != nil {
		if err := s.wal.PersistCommittedLSN(s.shardID, lsn); err != nil {
			return err
		}
		s.emitKVTrace("KV.PersistCommit", []any{lsn}, map[string]any{"lsn": lsn})
	}
	s.advanceCommittedWatermarkOnly(lsn)
	tbl := s.table.Load()
	if tbl != nil {
		s.emitKVTrace("KV.StartApply", []any{lsn}, map[string]any{"target_lsn": lsn})
		if err := tbl.Commit(lsn); err != nil {
			s.applyStateMu.Lock()
			if !s.closed.Load() && !errors.Is(err, engine.ErrEngineClosed) {
				s.lastApplyErr = err
			}
			s.applyStateMu.Unlock()
			return err
		}
		s.applyStateMu.Lock()
		s.lastApplyErr = nil
		s.applyStateMu.Unlock()
	}
	s.advanceAppliedLSN(max(lsn, s.engineAppliedLSNLocked()))
	s.emitKVTrace("KV.FinishApply", []any{lsn}, map[string]any{"target_lsn": lsn})
	return nil
}

// CommittedLSN returns the highest WAL LSN confirmed committed on this shard.
func (s *KVShard) CommittedLSN() uint64 {
	return s.committedLSN.Load()
}

// SetCommittedLSN monotonically advances the shard's committed LSN watermark.
// When DeferEngineApply is true, this performs zero disk I/O, raises the table
// commit point via Table.AdvanceCommit, records the watermark in memory via
// WAL.RecordCommittedLSN, and wakes commit waiters; a node-wide commit-persist
// loop subsequently persists wal.ckpt and invokes NotifyPersistedCommit or
// ApplyPersisted to drain committed overlay records into the engine. When
// DeferEngineApply is false, this persists the commit point before applying
// committed overlay records to the engine.
func (s *KVShard) SetCommittedLSN(lsn uint64) {
	if s.closed.Load() || lsn <= s.committedLSN.Load() {
		return
	}
	if s.deferEngineApply {
		if s.advanceCommittedWatermarkOnly(lsn) {
			s.maybeNotifyOverlayPressure()
		}
		return
	}
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() || lsn <= s.committedLSN.Load() {
		return
	}
	_ = s.persistAndCommitLocked(lsn)
}

// pauseAndDrainApply blocks new ApplyPersisted and background worker
// Table.Apply calls and waits until every in-flight Table.Apply finishes.
func (s *KVShard) pauseAndDrainApply() {
	s.applyStateMu.Lock()
	s.applyPauseCount++
	for s.applyInFlight > 0 {
		s.applyCond.Wait()
	}
	s.applyStateMu.Unlock()
}

// resumeApply releases a pause taken by pauseAndDrainApply and wakes the
// background apply worker when the shard is active.
func (s *KVShard) resumeApply() {
	s.applyStateMu.Lock()
	if s.applyPauseCount > 0 {
		s.applyPauseCount--
	}
	shouldWake := s.applyPauseCount == 0 && !s.closed.Load() && !s.installing.Load() && !s.needsCatchup.Load()
	s.applyStateMu.Unlock()
	if shouldWake {
		s.NotifyPersistedCommit()
	}
}

// LastApplyError returns the most recent error returned by Engine.Apply during
// deferred apply, or nil once a subsequent apply succeeds or the shard resets.
func (s *KVShard) LastApplyError() error {
	s.applyStateMu.Lock()
	err := s.lastApplyErr
	s.applyStateMu.Unlock()
	return err
}

// UnhealthyError returns a non-nil error if the shard has recorded an engine
// apply/flush failure or its backing engine reports an active background error.
func (s *KVShard) UnhealthyError() error {
	s.applyStateMu.Lock()
	defer s.applyStateMu.Unlock()
	if s.lastApplyErr != nil {
		return s.lastApplyErr
	}
	if s.flushErr != nil {
		return s.flushErr
	}
	if bg, ok := s.eng.(bgErrorEngine); ok {
		if err := bg.BackgroundError(); err != nil {
			return err
		}
	}
	return nil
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
	s.applyStateMu.Lock()
	eng := s.eng
	s.applyStateMu.Unlock()
	if pe, ok := eng.(pebbleHealthStatsEngine); ok {
		out.Pebble = pe.HealthStats()
	}
	return out
}

func (s *KVShard) recordFlushErr(gen uint64, err error) {
	if err == nil ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, engine.ErrEngineClosed) {
		return
	}
	recorded := false
	s.applyStateMu.Lock()
	if s.resetGen.Load() == gen && !s.closed.Load() {
		s.flushErr = err
		recorded = true
	}
	s.applyStateMu.Unlock()
	if !recorded {
		return
	}
	s.flushErrors.Add(1)
	msg := err.Error()
	s.lastFlushMsg.Store(&msg)
	if shouldLog, consecutive, suppressed := s.flushErrWarn.Fail(s.clock.MonoNow(), s.clock.Now(), err); shouldLog {
		slog.Warn("cluster: kv flush failed",
			"shard_id", s.shardID,
			"err", err,
			"consecutive", consecutive,
			"suppressed", suppressed,
		)
	}
}

func (s *KVShard) clearFlushErr(gen uint64) {
	s.applyStateMu.Lock()
	if s.resetGen.Load() == gen && !s.closed.Load() {
		s.flushErr = nil
	}
	s.applyStateMu.Unlock()
	s.flushErrWarn.Succeed()
}

// HasPendingApply reports whether this shard has committed and durably
// persisted records not yet applied to its backing engine, or a recorded apply
// error awaiting retry. Node-wide commit-persist loops can check this on each
// tick to notify shards that fell behind or need retry even when their
// persisted commit watermark did not advance.
func (s *KVShard) HasPendingApply() bool {
	if s.closed.Load() || s.installing.Load() || s.needsCatchup.Load() {
		return false
	}
	s.applyStateMu.Lock()
	lastErr := s.lastApplyErr
	eng := s.eng
	s.applyStateMu.Unlock()
	if lastErr != nil {
		return true
	}
	if eng == nil {
		return false
	}
	target := s.committedLSN.Load()
	if s.wal != nil {
		if persisted := s.wal.PersistedCommittedLSN(s.shardID); persisted < target {
			target = persisted
		}
	}
	return eng.AppliedLSN() < target
}

// NotifyPersistedCommit wakes the shard's background apply worker (when
// DeferEngineApply is true) so committed overlay records up to
// min(CommittedLSN(), wal.PersistedCommittedLSN(shardID)) are drained into the
// engine. It is non-blocking and safe to call from any goroutine.
func (s *KVShard) NotifyPersistedCommit() {
	if !s.deferEngineApply || s.closed.Load() || s.applyWakeCh == nil {
		return
	}
	select {
	case s.applyWakeCh <- struct{}{}:
	default:
	}
}

func (s *KVShard) runApplyWorker() {
	defer close(s.applyDoneCh)
	for {
		select {
		case <-s.applyStopCh:
			return
		default:
		}
		select {
		case <-s.applyStopCh:
			return
		case <-s.applyWakeCh:
		}
		select {
		case <-s.applyStopCh:
			return
		default:
		}
		// applyPersistedCurrent records errors, updates HealthStats, and emits
		// rate-limited warnings on failure.
		_ = s.applyPersistedCurrent()
	}
}

func (s *KVShard) applyPersistedCurrent() error {
	if s.closed.Load() {
		return nil
	}
	gen := s.resetGen.Load()
	var persisted uint64
	if s.wal != nil {
		persisted = s.wal.PersistedCommittedLSN(s.shardID)
	} else {
		persisted = s.committedLSN.Load()
	}
	if persisted == 0 {
		return nil
	}
	return s.applyPersistedWithGen(persisted, gen)
}

// ApplyPersisted applies committed overlay records up to
// min(CommittedLSN(), persistedLSN, wal.PersistedCommittedLSN(shardID)) into
// the underlying kvengine.Engine. Intended to be driven by a single node-wide
// commit-persist loop (or directly by tests) after wal.ckpt durability
// advances. Gated by the shard's reset generation and apply pause/drain
// barrier so an apply started before a reset/install or close can never write
// into a replacement or closed engine.
func (s *KVShard) ApplyPersisted(persistedLSN uint64) error {
	gen := s.resetGen.Load()
	return s.applyPersistedWithGen(persistedLSN, gen)
}

func (s *KVShard) applyPersistedWithGen(persistedLSN, gen uint64) error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	var walPersisted uint64
	hasWAL := s.wal != nil
	if hasWAL {
		walPersisted = s.wal.PersistedCommittedLSN(s.shardID)
	}
	if hookPtr := s.beforeApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)()
	}

	s.applyStateMu.Lock()
	if s.closed.Load() {
		s.applyStateMu.Unlock()
		return engine.ErrEngineClosed
	}
	if s.installing.Load() || s.needsCatchup.Load() || s.applyPauseCount > 0 || s.resetGen.Load() != gen {
		s.applyStateMu.Unlock()
		return nil
	}
	target := min(persistedLSN, s.committedLSN.Load())
	if hasWAL && walPersisted < target {
		target = walPersisted
	}
	tbl := s.table.Load()
	eng := s.eng
	if target == 0 || tbl == nil || eng == nil {
		s.applyStateMu.Unlock()
		return nil
	}
	s.applyInFlight++
	s.applyStateMu.Unlock()

	s.emitKVTrace("KV.StartApply", []any{target}, map[string]any{"target_lsn": target})

	err := tbl.Apply(target)
	var engApplied uint64
	if err == nil {
		engApplied = eng.AppliedLSN()
	}

	// Publish the applied LSN under applyStateMu before releasing applyInFlight
	// so pauseAndDrainApply waits for this update and a subsequent reset/wipe
	// cannot be overwritten with a stale pre-reset LSN.
	s.applyStateMu.Lock()
	stillCurrent := s.resetGen.Load() == gen && !s.closed.Load()
	recordApplyErr := false
	if stillCurrent {
		if err == nil {
			s.lastApplyErr = nil
			s.advanceAppliedLSN(max(target, engApplied))
		} else if !errors.Is(err, engine.ErrEngineClosed) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.lastApplyErr = err
			recordApplyErr = true
		}
	}
	s.applyInFlight--
	if s.applyInFlight == 0 {
		s.applyCond.Broadcast()
	}
	s.applyStateMu.Unlock()

	if stillCurrent {
		if err == nil {
			s.applyErrWarn.Succeed()
			s.emitKVTrace("KV.FinishApply", []any{target, engApplied}, map[string]any{
				"target_lsn":      target,
				"eng_applied_lsn": engApplied,
			})
		} else if recordApplyErr {
			s.applyErrors.Add(1)
			msg := err.Error()
			s.lastApplyMsg.Store(&msg)
			if shouldLog, consecutive, suppressed := s.applyErrWarn.Fail(s.clock.MonoNow(), s.clock.Now(), err); shouldLog {
				slog.Warn("cluster: kv apply persisted failed",
					"shard_id", s.shardID,
					"target_lsn", target,
					"err", err,
					"consecutive", consecutive,
					"suppressed", suppressed,
				)
			}
		}
	}

	if hookPtr := s.afterApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)()
	}
	return err
}

// PersistAndApplyCommitted explicitly persists the current CommittedLSN in
// wal.ckpt and drains all committed overlay records up to that LSN into the
// engine.
func (s *KVShard) PersistAndApplyCommitted() error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	target := s.committedLSN.Load()
	if target == 0 {
		return nil
	}
	return s.persistAndCommitLocked(target)
}

// -----------------------------------------------------------------------------
// followerStore & shardStore implementation
// -----------------------------------------------------------------------------

func (s *KVShard) hasResetOrTruncate(recs []wal.Record) bool {
	for _, rec := range recs {
		if rec.ShardID == s.shardID && (rec.Type == wal.RecShardReset || rec.Type == wal.RecShardTruncate) {
			return true
		}
	}
	return false
}

// ApplyWALRecords adds decoded WAL records into the table overlay and updates
// shard watermarks without writing to the WAL and without applying uncommitted
// records to the engine.
func (s *KVShard) ApplyWALRecords(recs []wal.Record) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.hasResetOrTruncate(recs) {
		s.pauseAndDrainApply()
		defer s.resumeApply()
	}
	return s.applyWALRecordsLocked(recs, false)
}

func (s *KVShard) applyWALRecordsLocked(recs []wal.Record, bounded bool) error {
	tbl := s.table.Load()
	for _, rec := range recs {
		if rec.ShardID != s.shardID {
			continue
		}
		if rec.Term > s.term.Load() {
			s.term.Store(rec.Term)
		}
		switch rec.Type {
		case wal.RecShardReset:
			s.resetGen.Add(1)
			s.stageGen.Add(1)
			s.broadcastCommitWaiters()
			s.applyStateMu.Lock()
			s.lastApplyErr = nil
			s.flushErr = nil
			s.applyStateMu.Unlock()
			s.term.Store(rec.Term)
			if tbl != nil {
				tbl.Truncate(rec.LSN)
				tbl.SetLastLSN(rec.LSN)
				if rec.LSN > 0 {
					tbl.AdvanceCommit(rec.LSN)
				}
			}
			s.appliedLSN.Store(rec.LSN)
			s.committedLSN.Store(rec.LSN)
			s.walLastLSN.Store(rec.LSN)
		case wal.RecShardTruncate:
			s.stageGen.Add(1)
			s.broadcastCommitWaiters()
			if tbl != nil {
				tbl.Truncate(rec.LSN)
			}
			if s.committedLSN.Load() > rec.LSN {
				s.committedLSN.Store(rec.LSN)
			}
			if s.walLastLSN.Load() > rec.LSN {
				s.walLastLSN.Store(rec.LSN)
			}
		case wal.RecTermBarrier:
			if len(rec.Payload) > 0 {
				tb, err := wal.DecodeTermBarrier(rec.Payload)
				if err != nil {
					return err
				}
				if tb.Term > s.term.Load() {
					s.term.Store(tb.Term)
				}
			}
			if tbl != nil {
				tbl.SetLastLSN(rec.LSN)
			}
			s.advanceWALLastLSN(rec.LSN)
		case wal.RecKVOp:
			if tbl == nil {
				return engine.ErrEngineClosed
			}
			var err error
			if bounded {
				err = tbl.AddReplicatedBounded(rec.LSN, rec.Payload)
			} else {
				err = tbl.AddReplicated(rec.LSN, rec.Payload)
			}
			if err != nil {
				return err
			}
			s.advanceWALLastLSN(rec.LSN)
		default:
			if tbl != nil {
				tbl.SetLastLSN(rec.LSN)
			}
			s.advanceWALLastLSN(rec.LSN)
		}
	}
	return nil
}

// ApplyReplicated durably appends replicated WAL records for this shard and
// commits them.
func (s *KVShard) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return s.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

func (s *KVShard) appendReplicatedToWALLocked(recs []wal.Record) error {
	if s.wal == nil {
		return nil
	}
	if !s.needsCatchup.Load() {
		s.ensureWALRegistered()
	}

	flushChunk := func(chunk []wal.Record) error {
		if len(chunk) == 0 {
			return nil
		}
		s.stageMu.RLock()
		if s.closed.Load() || s.closing.Load() {
			s.stageMu.RUnlock()
			return engine.ErrEngineClosed
		}
		sa, err := s.wal.AppendBatchStaged(chunk, true)
		// Release stageMu BEFORE WaitDurable so Fence/Close/AppendTermBarrier
		// are not blocked on WAL fsync.
		s.stageMu.RUnlock()
		if err != nil {
			return err
		}
		return s.wal.WaitDurable(sa)
	}

	// Fast path: every record belongs to this shard and none is a reset.
	fast := true
	for i := range recs {
		if recs[i].ShardID != s.shardID || recs[i].Type == wal.RecShardReset {
			fast = false
			break
		}
	}
	if fast {
		return flushChunk(recs)
	}

	var batch []wal.Record
	for _, rec := range recs {
		if rec.ShardID != s.shardID {
			continue
		}
		if rec.Type == wal.RecShardReset {
			if err := flushChunk(batch); err != nil {
				return err
			}
			batch = batch[:0]

			s.stageMu.Lock()
			if s.closed.Load() || s.closing.Load() {
				s.stageMu.Unlock()
				return engine.ErrEngineClosed
			}
			s.stageGen.Add(1)
			err := s.wal.AppendShardReset(rec.ShardID, rec.Term, rec.LSN, rec.PrefixHash)
			if err == nil && s.walCoord != nil {
				var resetCkpt uint64
				if rec.LSN > 0 {
					resetCkpt = rec.LSN + 1
				}
				s.walCoord.ResetShardCheckpoint(s.shardID, resetCkpt)
			}
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			if err != nil {
				return err
			}
			continue
		}
		batch = append(batch, rec)
	}
	return flushChunk(batch)
}

func (s *KVShard) validateAndAdmitReplicatedBatchLocked(recs []wal.Record, hasResetOrTrunc bool) error {
	tbl := s.table.Load()

	if !hasResetOrTrunc {
		var payloadBuf [64][]byte
		payloads := payloadBuf[:0]
		for i := range recs {
			rec := &recs[i]
			if rec.ShardID != s.shardID {
				continue
			}
			switch rec.Type {
			case wal.RecTermBarrier:
				if len(rec.Payload) > 0 {
					if _, err := wal.DecodeTermBarrier(rec.Payload); err != nil {
						return err
					}
				}
			case wal.RecKVOp:
				if tbl == nil {
					return engine.ErrEngineClosed
				}
				payloads = append(payloads, rec.Payload)
			}
		}
		if len(payloads) == 0 {
			return nil
		}
		if s.deferEngineApply {
			ok, err := tbl.CanAdmitReplicatedBatch(payloads)
			if err != nil {
				return err
			}
			if !ok {
				return kvstore.ErrOverlayFull
			}
			return nil
		}
		_, err := tbl.ReplicatedBatchOverlayCost(payloads)
		return err
	}

	type batchOverlayItem struct {
		lsn  uint64
		cost int64
	}
	var (
		baseUsed    int64
		budget      int64
		inBatchBuf  [32]batchOverlayItem
		inBatch     = inBatchBuf[:0]
		inBatchCost int64
		onePayload  [1][]byte
	)
	if tbl != nil {
		baseUsed = tbl.OverlayBytes()
		budget = tbl.OverlayBudget()
	}

	truncateTracked := func(targetLSN uint64) {
		kept := inBatch[:0]
		var keptCost int64
		for _, item := range inBatch {
			if item.lsn <= targetLSN {
				kept = append(kept, item)
				keptCost += item.cost
			}
		}
		inBatch = kept
		inBatchCost = keptCost
		// Truncate(0) is guaranteed to drop every pre-existing overlay record.
		// For targetLSN > 0, keep baseUsed as a conservative upper bound so
		// post-truncate overlay admission can never fail after WAL append.
		if targetLSN == 0 {
			baseUsed = 0
		}
	}

	for i := range recs {
		rec := &recs[i]
		if rec.ShardID != s.shardID {
			continue
		}
		switch rec.Type {
		case wal.RecShardReset, wal.RecShardTruncate:
			truncateTracked(rec.LSN)
		case wal.RecTermBarrier:
			if len(rec.Payload) > 0 {
				if _, err := wal.DecodeTermBarrier(rec.Payload); err != nil {
					return err
				}
			}
		case wal.RecKVOp:
			if tbl == nil {
				return engine.ErrEngineClosed
			}
			onePayload[0] = rec.Payload
			cost, err := tbl.ReplicatedBatchOverlayCost(onePayload[:])
			if err != nil {
				return err
			}
			if s.deferEngineApply {
				if cost > budget || baseUsed > budget-cost || inBatchCost > budget-cost-baseUsed {
					return kvstore.ErrOverlayFull
				}
				inBatch = append(inBatch, batchOverlayItem{lsn: rec.LSN, cost: cost})
				inBatchCost += cost
			}
		}
	}
	return nil
}

// ApplyReplicatedWithCommit durably appends recs into the local WAL, adds
// RecKVOp records to the table overlay (never directly to the engine), and
// advances the commit watermark up to min(leaderCommittedLSN, durableLSN).
func (s *KVShard) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if err := s.UnhealthyError(); err != nil {
		return err
	}

	if len(recs) > 0 {
		hasResetOrTrunc := s.hasResetOrTruncate(recs)
		if hasResetOrTrunc {
			s.pauseAndDrainApply()
			defer s.resumeApply()
		}
		if err := s.validateAndAdmitReplicatedBatchLocked(recs, hasResetOrTrunc); err != nil {
			if errors.Is(err, kvstore.ErrOverlayFull) && s.onOverlayPressure != nil {
				s.onOverlayPressure()
			}
			return err
		}

		if err := s.appendReplicatedToWALLocked(recs); err != nil {
			return err
		}

		if err := s.applyWALRecordsLocked(recs, s.deferEngineApply); err != nil {
			if errors.Is(err, kvstore.ErrOverlayFull) && s.onOverlayPressure != nil {
				s.onOverlayPressure()
			}
			if !s.closed.Load() && !errors.Is(err, engine.ErrEngineClosed) {
				slog.Error("statestore: failed to apply replicated WAL records to kv table after durable WAL append",
					"shard_id", s.shardID, "err", err)
				s.applyStateMu.Lock()
				s.lastApplyErr = err
				s.applyStateMu.Unlock()
			}
			return err
		}
		s.emitKVTrace("KV.Stage", []any{s.walLastLSN.Load()}, map[string]any{"replicated": true})
	}

	maxLSN := s.walLastLSN.Load()
	if s.wal != nil {
		if dur := s.DurableLSN(); dur > maxLSN {
			maxLSN = dur
		}
	}
	commitTarget := min(leaderCommittedLSN, maxLSN)
	if commitTarget > s.committedLSN.Load() {
		if s.deferEngineApply {
			s.advanceCommittedWatermarkOnly(commitTarget)
			s.maybeNotifyOverlayPressure()
			return nil
		}
		if err := s.persistAndCommitLocked(commitTarget); err != nil {
			return err
		}
	} else if !s.deferEngineApply && commitTarget > s.appliedLSN.Load() {
		if err := s.persistAndCommitLocked(commitTarget); err != nil {
			return err
		}
	}
	s.maybeNotifyOverlayPressure()
	return nil
}

// FlushPendingReplicated drains any already-committed overlay records into the
// underlying engine without applying uncommitted records above CommittedLSN.
func (s *KVShard) FlushPendingReplicated() error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	c := s.committedLSN.Load()
	if c == 0 {
		return nil
	}
	return s.persistAndCommitLocked(c)
}

func contextCauseOrErr(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

// FlushPendingReplicatedContext drains committed overlay records into the
// underlying engine while respecting ctx cancellation so primary promotion
// cannot hang indefinitely on a slow storage engine. A timeout leaves the
// shard healthy and lets the in-flight drain keep making progress so retries
// join it without spawning duplicate drain goroutines.
func (s *KVShard) FlushPendingReplicatedContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.closed.Load() || s.closing.Load() {
		return engine.ErrEngineClosed
	}
	if err := s.UnhealthyError(); err != nil {
		return err
	}

	target := s.committedLSN.Load()
	for {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if s.closed.Load() || s.closing.Load() {
			return engine.ErrEngineClosed
		}
		if err := s.UnhealthyError(); err != nil {
			return err
		}

		s.applyStateMu.Lock()
		wait := s.flushPending
		joined := wait != nil
		if !joined {
			gen := s.resetGen.Load()
			wait = &flushPendingWait{done: make(chan struct{})}
			s.flushPending = wait
			go func(w *flushPendingWait, gen uint64) {
				err := s.FlushPendingReplicated()
				if err != nil {
					s.recordFlushErr(gen, err)
				} else {
					s.clearFlushErr(gen)
				}
				s.applyStateMu.Lock()
				w.err = err
				if s.flushPending == w {
					s.flushPending = nil
				}
				s.applyStateMu.Unlock()
				close(w.done)
			}(wait, gen)
		}
		s.applyStateMu.Unlock()

		select {
		case <-wait.done:
			if wait.err != nil {
				return wait.err
			}
			curCommitted := s.committedLSN.Load()
			needTarget := min(target, curCommitted)
			if !joined || needTarget == 0 || s.appliedLSN.Load() >= needTarget || s.installing.Load() || s.needsCatchup.Load() {
				return nil
			}
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

func clampCheckpointLSN(targetLSN uint64) uint64 {
	if targetLSN == 0 {
		return 0
	}
	if targetLSN == math.MaxUint64 {
		return math.MaxUint64
	}
	return targetLSN + 1
}

// TruncateUnappliedSuffix clamps the WAL checkpoint, appends a durable
// RecShardTruncate at anchorLSN, and drops overlay records above anchorLSN.
// Primary writes must be blocked (fenced or follower-only) before truncating;
// it returns ErrNotFenced on an unfenced primary and
// engine.ErrSuffixAlreadyApplied when anchorLSN is below the engine's applied
// LSN.
func (s *KVShard) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	s.stageMu.Lock()
	if s.closed.Load() {
		s.stageMu.Unlock()
		return engine.ErrEngineClosed
	}
	if !s.clientWritesBlocked() {
		s.stageMu.Unlock()
		return ErrNotFenced
	}
	if anchorLSN < s.appliedLSN.Load() || anchorLSN < s.engineAppliedLSNLocked() {
		s.stageMu.Unlock()
		return engine.ErrSuffixAlreadyApplied
	}
	// Bump stageGen before mutating the WAL so no writer staged prior to
	// truncation can pass Finish even if AppendShardTruncate fails.
	s.stageGen.Add(1)
	if s.wal != nil {
		if s.walCoord != nil {
			s.walCoord.ClampShardCheckpoint(s.shardID, clampCheckpointLSN(anchorLSN))
		}
		if err := s.wal.AppendShardTruncate(s.shardID, anchorTerm, anchorLSN, anchorHash); err != nil {
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			return err
		}
	}
	s.term.Store(anchorTerm)
	s.stageMu.Unlock()
	s.broadcastCommitWaiters()
	s.emitKVTrace("KV.TruncateWAL", []any{anchorLSN}, map[string]any{"target_lsn": anchorLSN, "unapplied": true})

	if tbl := s.table.Load(); tbl != nil {
		tbl.Truncate(anchorLSN)
	}
	if s.committedLSN.Load() > anchorLSN {
		s.committedLSN.Store(anchorLSN)
	}
	if s.walLastLSN.Load() > anchorLSN {
		s.walLastLSN.Store(anchorLSN)
	}
	s.emitKVTrace("KV.TruncateOverlay", []any{anchorLSN}, map[string]any{"target_lsn": anchorLSN, "unapplied": true})
	return nil
}

// TruncateWAL durably appends a RecShardTruncate record discarding WAL records
// above targetLSN and drops overlay records above targetLSN without touching
// the engine. The shard must be fenced before calling TruncateWAL.
func (s *KVShard) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	s.stageMu.Lock()
	if s.closed.Load() {
		s.stageMu.Unlock()
		return engine.ErrEngineClosed
	}
	if !s.fenced.Load() {
		s.stageMu.Unlock()
		return ErrNotFenced
	}
	// Bump stageGen before mutating the WAL so no writer staged prior to
	// truncation can pass Finish even if AppendShardTruncate fails.
	s.stageGen.Add(1)
	if s.wal != nil {
		if s.walCoord != nil {
			s.walCoord.ClampShardCheckpoint(s.shardID, clampCheckpointLSN(targetLSN))
		}
		if err := s.wal.AppendShardTruncate(s.shardID, targetTerm, targetLSN, targetHash); err != nil {
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			return err
		}
	}
	s.term.Store(targetTerm)
	s.stageMu.Unlock()
	s.broadcastCommitWaiters()
	s.emitKVTrace("KV.TruncateWAL", []any{targetLSN}, map[string]any{"target_lsn": targetLSN})

	if tbl := s.table.Load(); tbl != nil {
		tbl.Truncate(targetLSN)
	}
	if s.committedLSN.Load() > targetLSN {
		s.committedLSN.Store(targetLSN)
	}
	if s.walLastLSN.Load() > targetLSN {
		s.walLastLSN.Store(targetLSN)
	}
	s.emitKVTrace("KV.TruncateOverlay", []any{targetLSN}, map[string]any{"target_lsn": targetLSN})
	return nil
}

// AppendShardTruncate is an explicit alias for TruncateWAL.
func (s *KVShard) AppendShardTruncate(targetTerm, targetLSN, targetHash uint64) error {
	return s.TruncateWAL(targetTerm, targetLSN, targetHash)
}

// AppendShardReset durably appends a RecShardReset anchor for this shard and
// updates the WAL coordinator checkpoint.
func (s *KVShard) AppendShardReset(term, lsn, prefixHash uint64) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()
	s.applyStateMu.Lock()
	s.lastApplyErr = nil
	s.flushErr = nil
	s.applyStateMu.Unlock()

	s.stageMu.Lock()
	if s.closed.Load() {
		s.stageMu.Unlock()
		return engine.ErrEngineClosed
	}
	s.resetGen.Add(1)
	s.stageGen.Add(1)
	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, term, lsn, prefixHash); err != nil {
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			return err
		}
	}
	if s.walCoord != nil {
		var resetCkpt uint64
		if lsn > 0 {
			resetCkpt = lsn + 1
		}
		s.walCoord.ResetShardCheckpoint(s.shardID, resetCkpt)
	}
	s.term.Store(term)
	s.stageMu.Unlock()
	s.broadcastCommitWaiters()

	if tbl := s.table.Load(); tbl != nil {
		tbl.Truncate(lsn)
		tbl.SetLastLSN(lsn)
		if lsn > 0 {
			tbl.AdvanceCommit(lsn)
		}
	}
	s.appliedLSN.Store(lsn)
	s.committedLSN.Store(lsn)
	s.walLastLSN.Store(lsn)
	return nil
}

// RebuildFromWAL drops uncommitted overlay records above maxLSN without
// touching the engine. If the engine has already applied records above maxLSN,
// it cannot roll back: RebuildFromWAL persists install.inprogress, latches
// NeedsCatchup, and returns ErrNeedCatchup.
func (s *KVShard) RebuildFromWAL(maxLSN uint64) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	engApplied := s.engineAppliedLSNLocked()
	if engApplied > maxLSN {
		s.fenced.Store(true)
		s.stageGen.Add(1)
		s.broadcastCommitWaiters()
		slog.Error("statestore: local data ahead of the WAL cannot roll back and requires catchup",
			"cause", "truncate", "fork", true, "shard_id", s.shardID, "snapshot_lsn", engApplied, "wal_durable_lsn", maxLSN)
		mErr := s.backend.WriteInstallMarker()
		s.needsCatchup.Store(true)
		if mErr != nil {
			return errors.Join(fmt.Errorf("%w: kv engine applied lsn %d exceeds rollback lsn %d", ErrNeedCatchup, engApplied, maxLSN), mErr)
		}
		return fmt.Errorf("%w: kv engine applied lsn %d exceeds rollback lsn %d", ErrNeedCatchup, engApplied, maxLSN)
	}

	if tbl := s.table.Load(); tbl != nil {
		tbl.Truncate(maxLSN)
	}
	s.stageGen.Add(1)
	s.broadcastCommitWaiters()
	if c := s.committedLSN.Load(); c > maxLSN {
		s.committedLSN.Store(maxLSN)
	}
	if a := s.appliedLSN.Load(); a > maxLSN {
		s.appliedLSN.Store(max(engApplied, maxLSN))
	}
	if l := s.walLastLSN.Load(); l > maxLSN {
		s.walLastLSN.Store(maxLSN)
	}
	s.emitKVTrace("KV.TruncateOverlay", []any{maxLSN}, map[string]any{"target_lsn": maxLSN})
	return nil
}

// Fence blocks new primary writes, wakes commit waiters, drains in-flight WAL
// staging calls, flushes the WAL, and returns the durable (term, lastLSN,
// prefixHash).
func (s *KVShard) Fence() (term, lastLSN, prefixHash uint64, err error) {
	if s.closed.Load() {
		return 0, 0, 0, engine.ErrEngineClosed
	}
	s.fenced.Store(true)
	s.stageGen.Add(1)
	s.broadcastCommitWaiters()
	s.stageMu.Lock()
	s.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging
	if s.wal != nil {
		if err := s.wal.Flush(); err != nil {
			t, d, _, ph := s.WALState()
			return t, d, ph, err
		}
	}
	t, d, _, ph := s.WALState()
	s.emitKVTrace("KV.Fence", []any{t, d}, nil)
	return t, d, ph, nil
}

// SetFenced explicitly sets or clears the fenced flag. Clearing the fence is
// ignored while needsCatchup is latched.
func (s *KVShard) SetFenced(fenced bool) {
	if fenced {
		s.fenced.Store(true)
		s.broadcastCommitWaiters()
		s.emitKVTrace("KV.Fence", nil, nil)
		return
	}
	s.unfenceMu.Lock()
	if s.needsCatchup.Load() {
		s.unfenceMu.Unlock()
		return
	}
	s.ensureWALRegistered()
	s.replicaOnly.Store(false)
	s.fenced.Store(false)
	s.unfenceMu.Unlock()
	s.emitKVTrace("KV.Unfence", nil, nil)
}

// Unfence sets the replication term and re-enables primary writes. It refuses
// to unfence while needsCatchup is latched so a shard whose shared WAL floor
// was released can never serve as primary before full snapshot catchup.
func (s *KVShard) Unfence(newTerm uint64) {
	s.unfenceMu.Lock()
	if s.needsCatchup.Load() || s.installing.Load() {
		s.unfenceMu.Unlock()
		return
	}
	s.ensureWALRegistered()
	s.replicaOnly.Store(false)
	s.term.Store(newTerm)
	s.fenced.Store(false)
	s.unfenceMu.Unlock()
	s.emitKVTrace("KV.Unfence", []any{newTerm}, nil)
}

// UnfenceFollower clears the fenced flag for a follower while keeping client
// primary writes blocked until the next Unfence.
func (s *KVShard) UnfenceFollower(newTerm uint64) {
	s.unfenceMu.Lock()
	if !s.fenced.Load() || s.needsCatchup.Load() || s.installing.Load() {
		s.unfenceMu.Unlock()
		return
	}
	s.ensureWALRegistered()
	s.replicaOnly.Store(true)
	s.term.Store(newTerm)
	s.fenced.Store(false)
	s.unfenceMu.Unlock()
	s.emitKVTrace("KV.Unfence", []any{newTerm}, map[string]any{"follower": true})
}

// IsFenced reports whether writes are currently fenced.
func (s *KVShard) IsFenced() bool {
	return s.fenced.Load()
}

// FlushWAL forces an immediate Fdatasync of any buffered WAL records.
func (s *KVShard) FlushWAL() error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.wal == nil {
		return nil
	}
	return s.wal.Flush()
}

// AppendTermBarrier durably appends a RecTermBarrier starting term on this
// shard's WAL stream.
func (s *KVShard) AppendTermBarrier(term uint64) (uint64, error) {
	s.stageMu.Lock()
	if s.closed.Load() {
		s.stageMu.Unlock()
		return 0, engine.ErrEngineClosed
	}
	if s.wal == nil {
		s.term.Store(term)
		s.stageGen.Add(1)
		s.stageMu.Unlock()
		s.broadcastCommitWaiters()
		return 0, nil
	}
	if err := s.wal.Flush(); err != nil {
		s.stageMu.Unlock()
		return 0, err
	}
	if !s.needsCatchup.Load() {
		s.ensureWALRegistered()
	}
	prev, _ := s.wal.ShardState(s.shardID)
	lsn, err := s.wal.AppendTermBarrier(s.shardID, term, prev.LastTerm, prev.DurableLSN)
	if err != nil {
		s.stageMu.Unlock()
		return 0, err
	}
	s.term.Store(term)
	s.stageGen.Add(1)
	s.stageMu.Unlock()
	s.broadcastCommitWaiters()

	// Update Table and watermark strictly after releasing stageMu so no
	// stageMu critical section ever calls into Table.
	if tbl := s.table.Load(); tbl != nil {
		tbl.SetLastLSN(lsn)
	}
	s.advanceWALLastLSN(lsn)
	s.emitKVTrace("KV.Stage", []any{lsn}, map[string]any{"lsn": lsn, "barrier": true})
	return lsn, nil
}

// SetTerm updates the shard's current replication term.
func (s *KVShard) SetTerm(term uint64) {
	s.term.Store(term)
}

// Term returns the shard's current replication term.
func (s *KVShard) Term() uint64 {
	return s.term.Load()
}

// AppliedLSN returns the highest WAL LSN applied on this shard.
func (s *KVShard) AppliedLSN() uint64 {
	return s.appliedLSN.Load()
}

// DurableLSN returns the highest WAL LSN durably persisted for this shard.
func (s *KVShard) DurableLSN() uint64 {
	if s.wal == nil {
		return s.walLastLSN.Load()
	}
	if s.wal.PerShardLSN() {
		return s.wal.ShardDurableLSN(s.shardID)
	}
	return s.wal.DurableLSN()
}

// WALState returns the shard's current (term, durableLSN, stagedLSN,
// prefixHash).
func (s *KVShard) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	term = s.term.Load()
	if s.wal == nil {
		last := s.walLastLSN.Load()
		return term, last, last, 0
	}
	st, ok := s.wal.ShardState(s.shardID)
	if ok && st.LastTerm > term {
		term = st.LastTerm
	}
	stagedLSN = s.wal.ShardStagedLSN(s.shardID)
	return term, st.DurableLSN, stagedLSN, st.PrefixHash
}

func (s *KVShard) ensureWALRegistered() {
	if s.walCoord != nil && s.walForgotten.Swap(false) {
		s.walCoord.RegisterShard(s.shardID)
	}
}

// EscalateStuckFenced moves a fenced KVShard that pins the shared WAL into
// NeedsCatchup, so the WAL segments that healthy shards no longer need can be
// deleted.  it syncs install.inprogress before it sets needsCatchup or calls
// ForgetShard, so a crash always reopens in NeedsCatchup.  it returns true only
// when this call sets needsCatchup.
func (s *KVShard) EscalateStuckFenced() (bool, error) {
	if s.closed.Load() || s.closing.Load() {
		return false, engine.ErrEngineClosed
	}
	if !s.fenced.Load() || s.installing.Load() || s.needsCatchup.Load() {
		return false, nil
	}
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.unfenceMu.Lock()
	if s.closed.Load() || s.closing.Load() {
		s.unfenceMu.Unlock()
		return false, engine.ErrEngineClosed
	}
	if !s.fenced.Load() || s.installing.Load() || s.needsCatchup.Load() {
		s.unfenceMu.Unlock()
		return false, nil
	}
	if s.backend == nil {
		s.unfenceMu.Unlock()
		return false, nil
	}
	if err := s.backend.WriteInstallMarker(); err != nil {
		if errors.Is(err, engine.ErrInstallMarkerIndeterminate) && !s.closed.Load() && !s.closing.Load() {
			// a failed stat or cleanup leaves it unknown whether
			// install.inprogress is on disk.  needsCatchup makes Unfence and
			// UnfenceFollower refuse to serve, because the next open wipes
			// local state when the marker is on disk.  ForgetShard is not
			// called, so the shared WAL keeps the records of this shard.
			s.needsCatchup.Store(true)
		}
		s.unfenceMu.Unlock()
		return false, err
	}
	s.needsCatchup.Store(true)
	s.unfenceMu.Unlock()
	if s.walCoord != nil && s.walForgotten.CompareAndSwap(false, true) {
		s.walCoord.ForgetShard(s.shardID)
	}
	return true, nil
}

// releaseWALForNeedsCatchup releases this shard's shared WAL retention floor
// once when needsCatchup is latched. Because local engine state is already
// invalid and must be wiped and replaced by a full snapshot before serving or
// promoting, keeping older sealed WAL segments pinned would starve healthy
// shards sharing the same node WAL.
func (s *KVShard) releaseWALForNeedsCatchup() {
	if s.walCoord == nil || s.walForgotten.Load() {
		return
	}
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.releaseWALForNeedsCatchupLocked()
}

// releaseWALForNeedsCatchupLocked calls ForgetShard only after
// WriteInstallMarker returns nil in this call.  a power loss can delete a
// marker file that is not synced, and the shard then reopens without
// NeedsCatchup and without the released WAL records.  the caller must lock
// reclaimMu and applyMu.
func (s *KVShard) releaseWALForNeedsCatchupLocked() {
	if s.walCoord == nil || s.closed.Load() || !s.needsCatchup.Load() || s.walForgotten.Load() {
		return
	}
	if err := s.backend.WriteInstallMarker(); err != nil {
		slog.Warn("cluster: keeping shared WAL pinned for kv shard because install marker could not be persisted",
			"shard_id", s.shardID, "write_err", err)
		return
	}
	if s.walForgotten.CompareAndSwap(false, true) {
		s.walCoord.ForgetShard(s.shardID)
	}
}

// drainInFlightFlushFor detaches and waits for any async fallback Flush()
// goroutine running against eng to exit before eng.Close() is invoked.
func (s *KVShard) drainInFlightFlushFor(eng kvengine.Engine) {
	if eng == nil {
		return
	}
	s.flushInFlightMu.Lock()
	var af *kvAsyncFlush
	if s.flushInFlight != nil && s.flushInFlight.eng == eng {
		af = s.flushInFlight
		s.flushInFlight = nil
	}
	s.flushInFlightMu.Unlock()
	if af != nil {
		<-af.done
	}
}

func (s *KVShard) flushEngineContext(ctx context.Context, eng kvengine.Engine) (uint64, error) {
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

	s.flushInFlightMu.Lock()
	af := s.flushInFlight
	if af == nil || af.eng != eng {
		af = &kvAsyncFlush{
			eng:  eng,
			done: make(chan struct{}),
		}
		s.flushInFlight = af
		go func(f *kvAsyncFlush) {
			lsn, err := f.eng.Flush()
			f.lsn = lsn
			f.err = err
			s.flushInFlightMu.Lock()
			if s.flushInFlight == f {
				s.flushInFlight = nil
			}
			s.flushInFlightMu.Unlock()
			close(f.done)
		}(af)
	}
	s.flushInFlightMu.Unlock()

	select {
	case <-af.done:
		return af.lsn, af.err
	case <-ctx.Done():
		return 0, contextCauseOrErr(ctx)
	}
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
// respecting ctx cancellation, persists the committed LSN watermark, and
// advances the shard's WAL coordinator checkpoint to at most flushedLSN+1. It
// enforces fenced, NeedsCatchup, and WAL/coordinator reset-generation guards
// before and after flushing so a stale reclaim pass can never advance past a
// reset, truncation, or unflushed memtable state.
func (s *KVShard) ReclaimWALContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.wal == nil || s.walCoord == nil {
		return nil
	}
	if s.needsCatchup.Load() {
		s.releaseWALForNeedsCatchup()
		return nil
	}
	if s.fenced.Load() {
		return nil
	}

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	s.applyMu.Lock()
	if s.closed.Load() {
		s.applyMu.Unlock()
		return engine.ErrEngineClosed
	}
	if s.needsCatchup.Load() {
		s.releaseWALForNeedsCatchupLocked()
		s.applyMu.Unlock()
		return nil
	}
	if s.fenced.Load() || s.installing.Load() || s.eng == nil {
		s.applyMu.Unlock()
		return nil
	}
	s.ensureWALRegistered()
	walResetGen := s.wal.ShardResetGen(s.shardID)
	coordResetGen := s.walCoord.ShardResetGen(s.shardID)
	gen := s.resetGen.Load()
	eng := s.eng
	s.applyMu.Unlock()

	// Flush outside applyMu so concurrent follower applies do not wait on disk I/O.
	flushedLSN, err := s.flushEngineContext(ctx, eng)
	if err != nil {
		// Timeouts and cancellations leave the shard healthy so WAL reclamation
		// simply retains segments until the next pass; real engine errors are
		// latched until a subsequent flush succeeds.
		s.recordFlushErr(gen, err)
		return err
	}
	s.clearFlushErr(gen)
	s.emitKVTrace("KV.StartReclaim", []any{flushedLSN}, map[string]any{"flushed_lsn": flushedLSN})

	s.applyMu.Lock()
	if s.closed.Load() {
		s.applyMu.Unlock()
		return engine.ErrEngineClosed
	}
	if s.fenced.Load() || s.needsCatchup.Load() || s.installing.Load() ||
		s.wal.ShardResetGen(s.shardID) != walResetGen ||
		s.walCoord.ShardResetGen(s.shardID) != coordResetGen {
		s.applyMu.Unlock()
		s.emitKVTrace("KV.FinishReclaim", []any{flushedLSN, uint64(0)}, map[string]any{"flushed_lsn": flushedLSN, "skipped": true})
		return nil
	}

	_, durableLSN, _, _ := s.WALState()
	commitToPersist := min(durableLSN, s.committedLSN.Load())
	if commitToPersist > 0 {
		if err := s.wal.PersistCommittedLSN(s.shardID, commitToPersist); err != nil {
			s.applyMu.Unlock()
			return err
		}
	}
	var ckpt uint64
	if flushedLSN > 0 {
		if flushedLSN > durableLSN {
			flushedLSN = durableLSN
		}
		if flushedLSN > 0 {
			ckpt = clampCheckpointLSN(flushedLSN)
			s.walCoord.UpdateCheckpointGuarded(s.shardID, ckpt, coordResetGen)
		}
	}
	s.applyMu.Unlock()
	s.emitKVTrace("KV.FinishReclaim", []any{flushedLSN, ckpt}, map[string]any{"flushed_lsn": flushedLSN, "ckpt": ckpt})
	return nil
}

// -----------------------------------------------------------------------------
// FileSnapshotStore implementation
// -----------------------------------------------------------------------------

// SnapshotEngineTag returns the snapshot file format tag of the backing engine.
func (s *KVShard) SnapshotEngineTag() string {
	return s.backend.EngineTag()
}

// NeedsCatchup reports whether the local engine requires a full snapshot
// catchup before serving or participating in primary elections.
func (s *KVShard) NeedsCatchup() bool {
	return s.needsCatchup.Load()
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
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	var eng kvengine.Engine
	if err := func() error {
		s.applyMu.Lock()
		defer s.applyMu.Unlock()
		if s.closed.Load() {
			return engine.ErrEngineClosed
		}
		s.pauseAndDrainApply()
		defer s.resumeApply()
		if s.eng == nil {
			return engine.ErrEngineClosed
		}
		if snapLSN > 0 {
			if s.commitTracking.Load() && s.committedLSN.Load() < snapLSN {
				return fmt.Errorf("%w: kv committed lsn %d < snap lsn %d", ErrCatchupAborted, s.committedLSN.Load(), snapLSN)
			}
			if s.wal != nil && snapLSN > s.DurableLSN() {
				return fmt.Errorf("%w: kv snap lsn %d exceeds durable wal lsn %d", ErrCatchupAborted, snapLSN, s.DurableLSN())
			}
			if err := s.persistAndCommitLocked(snapLSN); err != nil {
				return err
			}
		}
		eng = s.eng
		return nil
	}(); err != nil {
		return err
	}
	flushedLSN, err := s.flushEngineContext(ctx, eng)
	if err != nil {
		return err
	}
	if snapLSN > 0 && flushedLSN < snapLSN {
		// An already-in-flight async flush that started before
		// persistAndCommitLocked completed at an earlier LSN; run one more
		// flush pass so snapLSN is guaranteed flushed to disk.
		flushedLSN, err = s.flushEngineContext(ctx, eng)
		if err != nil {
			return err
		}
		if flushedLSN < snapLSN {
			return fmt.Errorf("%w: kv flushed lsn %d < snap lsn %d", ErrCatchupAborted, flushedLSN, snapLSN)
		}
	}
	s.emitKVTrace("KV.FlushEngine", []any{flushedLSN}, map[string]any{"flushed_lsn": flushedLSN})
	return ctx.Err()
}

// PinSnapshot creates and pins a committed point-in-time snapshot of the
// engine at actualSnapLSN >= minSnapLSN and returns the actual snapshot LSN,
// its files, and an idempotent unpin function.
func (s *KVShard) PinSnapshot(minSnapLSN uint64) (uint64, []SnapshotFile, func(), error) {
	_, pinnedLSN, files, unpin, err := s.pinSnapshot(minSnapLSN, false)
	return pinnedLSN, files, unpin, err
}

// PinSnapshotWithHandle creates and pins a committed point-in-time snapshot of
// the engine at actualSnapLSN >= minSnapLSN and returns an opaque pinID bound
// to that snapshot along with the actual snapshot LSN, files, and an idempotent
// unpin function.
func (s *KVShard) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	return s.pinSnapshot(minSnapLSN, true)
}

func (s *KVShard) pinSnapshot(minSnapLSN uint64, withHandle bool) (uint64, uint64, []SnapshotFile, func(), error) {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if s.closed.Load() {
		return 0, 0, nil, nil, engine.ErrEngineClosed
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()
	if s.eng == nil {
		return 0, 0, nil, nil, engine.ErrEngineClosed
	}
	if minSnapLSN > 0 && s.commitTracking.Load() && s.committedLSN.Load() < minSnapLSN {
		return 0, 0, nil, nil, fmt.Errorf("%w: kv committed lsn %d < snap lsn %d", ErrCatchupAborted, s.committedLSN.Load(), minSnapLSN)
	}
	if minSnapLSN > 0 {
		if err := s.persistAndCommitLocked(minSnapLSN); err != nil {
			return 0, 0, nil, nil, err
		}
	}
	actualSnapLSN := s.eng.AppliedLSN()
	if actualSnapLSN < minSnapLSN {
		return 0, 0, nil, nil, fmt.Errorf("%w: kv engine applied lsn %d < min snap lsn %d", ErrCatchupAborted, actualSnapLSN, minSnapLSN)
	}
	if s.commitTracking.Load() && actualSnapLSN > s.committedLSN.Load() {
		return 0, 0, nil, nil, fmt.Errorf("%w: kv engine applied lsn %d exceeds committed lsn %d", ErrCatchupAborted, actualSnapLSN, s.committedLSN.Load())
	}

	var (
		pinID     uint64
		pinnedLSN uint64
		files     []SnapshotFile
		unpin     func()
		err       error
	)
	if withHandle {
		if pb, ok := s.backend.(PinnedKVSnapshotEngine); ok {
			pinID, pinnedLSN, files, unpin, err = pb.PinSnapshotWithHandle(s.eng, actualSnapLSN)
		} else {
			pinnedLSN, files, unpin, err = s.backend.PinSnapshot(s.eng, actualSnapLSN)
		}
	} else {
		pinnedLSN, files, unpin, err = s.backend.PinSnapshot(s.eng, actualSnapLSN)
	}
	if err != nil {
		return 0, 0, nil, nil, err
	}
	if pinnedLSN < minSnapLSN {
		unpin()
		return 0, 0, nil, nil, fmt.Errorf("%w: kv pinned snapshot lsn %d < min snap lsn %d", ErrCatchupAborted, pinnedLSN, minSnapLSN)
	}
	if s.commitTracking.Load() && pinnedLSN > s.committedLSN.Load() {
		unpin()
		return 0, 0, nil, nil, fmt.Errorf("%w: kv pinned snapshot lsn %d exceeds committed lsn %d", ErrCatchupAborted, pinnedLSN, s.committedLSN.Load())
	}
	s.emitKVTrace("KV.ExportSnapshot", []any{pinnedLSN}, map[string]any{"pinned_lsn": pinnedLSN})
	return pinID, pinnedLSN, files, unpin, nil
}

// ReadSnapshotChunk reads a chunk from a pinned snapshot file.
func (s *KVShard) ReadSnapshotChunk(family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if s.closed.Load() {
		return 0, engine.ErrEngineClosed
	}
	return s.backend.ReadSnapshotChunk(family, name, off, buf)
}

// ReadSnapshotChunkForPin reads a chunk from a file belonging to the exact
// snapshot identified by pinID.
func (s *KVShard) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if s.closed.Load() {
		return 0, engine.ErrEngineClosed
	}
	if pb, ok := s.backend.(PinnedKVSnapshotEngine); ok {
		return pb.ReadSnapshotChunkForPin(pinID, family, name, off, buf)
	}
	return s.backend.ReadSnapshotChunk(family, name, off, buf)
}

// WipeForInstall durably writes install.inprogress, marks NeedsCatchup, closes
// the local engine, and wipes local engine files to prepare for chunk transfer.
func (s *KVShard) WipeForInstall() error {
	if s.closed.Load() || s.closing.Load() {
		return engine.ErrEngineClosed
	}
	s.fenced.Store(true)
	s.stageGen.Add(1)
	s.broadcastCommitWaiters()

	// Drain in-flight WithTable operations BEFORE acquiring reclaimMu/applyMu
	// so Table operations finishing their commit path cannot deadlock on applyMu.
	s.pauseAndDrainOps()
	defer s.resumeOps()

	s.stageMu.Lock()
	s.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	if err := s.backend.WriteInstallMarker(); err != nil {
		if errors.Is(err, engine.ErrInstallMarkerIndeterminate) {
			s.unfenceMu.Lock()
			s.needsCatchup.Store(true)
			s.fenced.Store(true)
			s.unfenceMu.Unlock()
		}
		return err
	}
	s.unfenceMu.Lock()
	s.needsCatchup.Store(true)
	s.fenced.Store(true)
	s.installing.Store(true)
	s.unfenceMu.Unlock()
	s.resetGen.Add(1)

	s.applyStateMu.Lock()
	oldEng := s.eng
	s.eng = nil
	s.lastApplyErr = nil
	s.flushErr = nil
	s.applyStateMu.Unlock()
	if oldEng != nil {
		s.drainInFlightFlushFor(oldEng)
		if err := oldEng.Close(); err != nil {
			s.installing.Store(false)
			return err
		}
	}
	if err := s.backend.WipeForInstall(); err != nil {
		s.installing.Store(false)
		return err
	}
	s.appliedLSN.Store(0)
	s.committedLSN.Store(0)
	s.walLastLSN.Store(0)
	s.emitKVTrace("KV.BeginInstall", nil, nil)
	return nil
}

// WriteSnapshotChunk writes one chunk of a snapshot file during install. Safe
// for concurrent calls on different files.
func (s *KVShard) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if !s.installing.Load() {
		return errors.New("cluster: kv snapshot install is not active")
	}
	return s.backend.WriteSnapshotChunk(family, name, off, data)
}

// FinalizeSnapshotFile durably finalizes one snapshot file during install
// (including zero-byte marker and log files).
func (s *KVShard) FinalizeSnapshotFile(family SnapshotFileFamily, name string) error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if !s.installing.Load() {
		return errors.New("cluster: kv snapshot install is not active")
	}
	return s.backend.FinalizeSnapshotFile(family, name)
}

// SnapshotInstanceID returns the backing engine's opaque snapshot instance ID
// when the backend supports reusable immutable snapshot files, or 0 otherwise.
func (s *KVShard) SnapshotInstanceID() uint64 {
	if s.closed.Load() {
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
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if !s.installing.Load() {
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
	s.stageGen.Add(1)
	s.broadcastCommitWaiters()

	s.pauseAndDrainOps()
	defer s.resumeOps()

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if !s.installing.Load() {
		return errors.New("cluster: kv reset from snapshot without active install")
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	newEng, err := s.backend.CommitInstall(snapLSN)
	if err != nil {
		return err
	}
	if engLSN := newEng.AppliedLSN(); engLSN != snapLSN {
		_ = newEng.Close()
		return fmt.Errorf("cluster: installed kv snapshot applied lsn %d does not match snap lsn %d", engLSN, snapLSN)
	}

	s.stageMu.Lock()
	s.stageGen.Add(1)
	s.ensureWALRegistered()
	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, term, snapLSN, prefixHash); err != nil {
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			_ = newEng.Close()
			return err
		}
		if snapLSN > 0 {
			if err := s.wal.PersistCommittedLSN(s.shardID, snapLSN); err != nil {
				s.stageMu.Unlock()
				s.broadcastCommitWaiters()
				_ = newEng.Close()
				return err
			}
		}
	}
	if s.walCoord != nil {
		var resetCkpt uint64
		if snapLSN > 0 {
			resetCkpt = clampCheckpointLSN(snapLSN)
		}
		s.walCoord.ResetShardCheckpoint(s.shardID, resetCkpt)
	}
	s.stageMu.Unlock()

	newTbl, err := s.newTable(newEng)
	if err != nil {
		_ = newEng.Close()
		return err
	}
	newTbl.SetLastLSN(snapLSN)
	if snapLSN > 0 {
		if err := newTbl.Commit(snapLSN); err != nil {
			_ = newEng.Close()
			return err
		}
	}

	if err := s.backend.RemoveInstallMarker(); err != nil {
		_ = newEng.Close()
		return err
	}

	s.resetGen.Add(1)
	s.stageGen.Add(1)
	s.applyStateMu.Lock()
	oldEng := s.eng
	s.eng = newEng
	s.lastApplyErr = nil
	s.flushErr = nil
	s.table.Store(newTbl)
	s.applyStateMu.Unlock()
	if oldEng != nil {
		s.drainInFlightFlushFor(oldEng)
		_ = oldEng.Close()
	}
	s.term.Store(term)
	s.appliedLSN.Store(snapLSN)
	s.committedLSN.Store(snapLSN)
	s.walLastLSN.Store(snapLSN)
	s.installing.Store(false)
	s.needsCatchup.Store(false)
	s.broadcastCommitWaiters()
	s.emitKVTrace("KV.CompleteCatchupRestore", []any{term, snapLSN}, map[string]any{"snap_lsn": snapLSN})
	return nil
}

// AbortSnapshotInstall cleans up an aborted snapshot install while keeping
// install.inprogress and NeedsCatchup latched.
func (s *KVShard) AbortSnapshotInstall() {
	s.stageGen.Add(1)
	s.broadcastCommitWaiters()

	s.pauseAndDrainOps()
	defer s.resumeOps()

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if !s.installing.Load() {
		return
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	s.resetGen.Add(1)
	s.stageGen.Add(1)
	s.applyStateMu.Lock()
	s.lastApplyErr = nil
	s.flushErr = nil
	s.applyStateMu.Unlock()
	s.backend.AbortInstall()
	s.needsCatchup.Store(true)
	// WipeLocal also removes any unverified snapshot DB that CommitInstall may
	// have swapped into the live directory before a later step in
	// ResetFromSnapshot failed, while preserving install.inprogress.
	wipeErr := s.backend.WipeLocal()
	if wipeErr != nil {
		slog.Error("statestore: failed to wipe local kv engine during aborted snapshot install",
			"shard_id", s.shardID, "err", wipeErr)
	}

	if wipeErr == nil && !s.closed.Load() && s.eng == nil {
		if eng, err := s.backend.Open(); err == nil {
			if tbl, tErr := s.newTable(eng); tErr == nil {
				s.applyStateMu.Lock()
				s.eng = eng
				s.table.Store(tbl)
				s.applyStateMu.Unlock()
			} else {
				_ = eng.Close()
			}
		}
	}
	s.installing.Store(false)
}

// Close fences the shard, drains in-flight operations, staging, apply, and
// reclaim passes, stops the background apply worker, closes the backing engine
// and snapshotter, and unregisters the shard from the WAL coordinator without
// closing the shared WAL.
func (s *KVShard) Close() error {
	s.closing.Store(true)
	s.fenced.Store(true)
	s.stageGen.Add(1)
	s.broadcastCommitWaiters()

	// Drain in-flight WithTable operations BEFORE acquiring reclaimMu/applyMu
	// so Table operations finishing their commit path cannot deadlock on applyMu.
	s.pauseAndDrainOps()
	defer s.resumeOps()

	s.stageMu.Lock()
	s.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}

	s.pauseAndDrainApply()
	defer s.resumeApply()

	if s.deferEngineApply && s.applyStopCh != nil {
		s.applyStopOnce.Do(func() {
			close(s.applyStopCh)
		})
		<-s.applyDoneCh
	}

	s.applyStateMu.Lock()
	eng := s.eng
	s.eng = nil
	s.applyStateMu.Unlock()

	var firstErr error
	if eng != nil {
		s.drainInFlightFlushFor(eng)
		if err := eng.Close(); err != nil {
			firstErr = err
		}
	}
	if err := s.backend.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if s.walCoord != nil {
		s.walCoord.UnregisterShard(s.shardID)
	}
	return firstErr
}
