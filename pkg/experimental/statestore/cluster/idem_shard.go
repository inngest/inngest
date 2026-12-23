package cluster

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblecompaction"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// IdemClaimStatus reports the outcome of a Claim or Lookup against an
// IdemStore.
type IdemClaimStatus uint8

const (
	IdemClaimNotFound  IdemClaimStatus = 0
	IdemClaimCreated   IdemClaimStatus = 1
	IdemClaimExists    IdemClaimStatus = 2
	IdemClaimTombstone IdemClaimStatus = 3
)

const (
	followerExpiryGrace = time.Hour
	idemStripeCount     = 16

	idemWALOpClaim       uint8  = 1
	idemWALOpTombstone   uint8  = 2
	idemSnapMagic        uint32 = 0x4944454D // "IDEM" (wire snapshot)
	idemSnapVersion      uint8  = 1
	idemDiskSnapMagic    uint32 = 0x49444D53 // "IDMS" (on-disk idem.snap)
	idemDiskSnapVersion  uint8  = 1
	idemSnapFilename            = "idem.snap"
	idemSnapTmpFilename         = "idem.snap.tmp"
	idemSnapMinItemBytes        = 4 + 4 + 16 + 8 + 1 // acct len + key len + runID + expiresAtMS + tombstoned
)

var (
	idemSnapCRC32Table = crc32.MakeTable(crc32.Castagnoli)

	// ErrIdemOverlayFull is returned by foreground Claim calls when a
	// Pebble-backed IdemStore's in-memory write overlay reaches its hard item
	// cap (e.g. while Pebble flushing is stalled) so Go heap growth remains
	// strictly bounded.
	ErrIdemOverlayFull = errors.New("cluster: idem overlay full")
)

// IdemStoreConfig configures an IdemStore backing one ShardKindIdem shard.
type IdemStoreConfig struct {
	ShardID  uint32
	Clock    sys.Clock
	WALCoord *wal.NodeWALCoordinator
	WAL      *wal.WAL
	DirtySet *shard.DirtySet
	SnapFS   sys.FileStore
	// KeepFS stores wipe.started, kept.json, and the private WAL copy of a
	// shard that needs a snapshot. Defaults to SnapFS when PebbleDir is empty;
	// Pebble replaces its directory during install, so Pebble shards must use
	// a separate KeepFS directory.
	KeepFS         sys.FileStore
	DefaultTTL     time.Duration
	CommitTracking bool
	StartFenced    bool

	// PebbleDir enables the disk-backed Pebble backend when non-empty. When
	// empty, IdemStore uses the pure in-memory 16-stripe map backend.
	PebbleDir string
	// PebbleCacheBytes configures the bounded Pebble block cache size when
	// PebbleSharedCache is nil (defaults to 64 MiB if <= 0).
	PebbleCacheBytes int64
	// PebbleSharedCache optionally shares a single Pebble block cache across
	// shards on a node. When non-nil, it is preferred over PebbleCacheBytes and
	// remains owned by the caller.
	PebbleSharedCache *pebble.Cache
	PebbleCompactions *pebblecompaction.Scheduler
	// PebbleMemTableBytes configures the Pebble memtable size (defaults to
	// 8 MiB if <= 0).
	PebbleMemTableBytes int64
	// PebbleOverlayMaxItems configures the committed overlay entry count
	// threshold that triggers an automatic Pebble flush (defaults to 16384 if
	// <= 0).
	PebbleOverlayMaxItems int
	// PebbleHardOverlayMaxItems configures the hard cap on in-memory overlay
	// entries enforced on foreground Claim calls to prevent unbounded heap
	// growth if Pebble stalls (defaults to max(131072, 8*PebbleOverlayMaxItems)
	// if <= 0).
	PebbleHardOverlayMaxItems int
	// PebbleFS optionally overrides the Pebble VFS (defaults to vfs.Default).
	PebbleFS vfs.FS

	// StagingMaxBytes caps total uncommitted/unapplied WAL payload bytes held
	// in ListStaging before follower AppendReplicated returns an OverloadError
	// (defaults to 64 MiB if <= 0).
	StagingMaxBytes int64
	// StagingMaxItems caps total uncommitted/unapplied WAL entries held in
	// ListStaging before follower AppendReplicated returns an OverloadError
	// (defaults to max(131072, PebbleHardOverlayMaxItems) if <= 0).
	StagingMaxItems int

	// Logger is an optional *slog.Logger (defaults to slog.Default() when nil).
	Logger *slog.Logger
}

type idemMapKey struct {
	accountID string
	key       string
}

type idemEntry struct {
	runID       ulid.ULID
	expiresAtMS int64
	tombstoned  bool
	walLSN      uint64
	// prevs lists older committed versions of the key, newest first, down to
	// the active snapshot floor pinned by pinSnapFloor. When no snapshot pin is
	// active, prevs is nil.
	prevs []idemEntry
}

type idemSnapItem struct {
	mk  idemMapKey
	ent idemEntry
}

// idemKeyGate serializes primary decisions for a single (accountID, key) while
// a mutation is being decided or staged in ListStaging awaiting commit+apply or
// truncation. Once bound to a WAL LSN, the gate is NEVER released on caller
// context cancellation; it is released only when the record is applied or
// dropped by Truncate/Reset/Close.
//
// Channels (ch, bound) are lazy-allocated only when a second caller contends on
// the gate, and lsn0 contains the single bound LSN inline so uncontended Claims
// perform zero heap allocations for gate tracking.
type idemKeyGate struct {
	ch          chan struct{}
	bound       chan struct{}
	boundClosed bool
	token       uint64
	primary     bool
	lsn0        uint64
	extraLSNs   []uint64
}

var idemKeyGatePool = sync.Pool{
	New: func() any { return &idemKeyGate{} },
}

func (g *idemKeyGate) addLSN(lsn uint64) {
	if g.lsn0 == 0 {
		g.lsn0 = lsn
		return
	}
	g.extraLSNs = append(g.extraLSNs, lsn)
}

func (g *idemKeyGate) maxLSN() uint64 {
	m := g.lsn0
	for _, l := range g.extraLSNs {
		if l > m {
			m = l
		}
	}
	return m
}

func (g *idemKeyGate) hasLSN() bool {
	return g.lsn0 != 0 || len(g.extraLSNs) > 0
}

func (g *idemKeyGate) dropLSNsAtOrBelow(lsn uint64) {
	if g.lsn0 <= lsn {
		g.lsn0 = 0
	}
	if len(g.extraLSNs) > 0 {
		kept := g.extraLSNs[:0]
		for _, cur := range g.extraLSNs {
			if cur > lsn {
				kept = append(kept, cur)
			}
		}
		g.extraLSNs = kept
		if g.lsn0 == 0 && len(g.extraLSNs) > 0 {
			g.lsn0 = g.extraLSNs[0]
			g.extraLSNs = g.extraLSNs[1:]
		}
	}
}

func (g *idemKeyGate) dropLSNsAbove(afterLSN uint64) {
	if afterLSN == 0 {
		g.lsn0 = 0
		g.extraLSNs = g.extraLSNs[:0]
		return
	}
	if g.lsn0 > afterLSN {
		g.lsn0 = 0
	}
	if len(g.extraLSNs) > 0 {
		kept := g.extraLSNs[:0]
		for _, cur := range g.extraLSNs {
			if cur <= afterLSN {
				kept = append(kept, cur)
			}
		}
		g.extraLSNs = kept
		if g.lsn0 == 0 && len(g.extraLSNs) > 0 {
			g.lsn0 = g.extraLSNs[0]
			g.extraLSNs = g.extraLSNs[1:]
		}
	}
}

func recycleKeyGate(g *idemKeyGate) {
	if g.ch != nil {
		close(g.ch)
		g.ch = nil
	}
	if g.bound != nil && !g.boundClosed {
		close(g.bound)
	}
	g.bound = nil
	g.boundClosed = false
	g.token = 0
	g.primary = false
	g.lsn0 = 0
	if cap(g.extraLSNs) > 8 {
		g.extraLSNs = nil
	} else {
		g.extraLSNs = g.extraLSNs[:0]
	}
	idemKeyGatePool.Put(g)
}

type idemStripe struct {
	mu        sync.RWMutex
	entries   map[idemMapKey]idemEntry
	coldReads map[idemMapKey]idemColdRead
	// pebbleDelGen increments whenever TombstoneWithRunID deletes an expired
	// key from Pebble so drainOverlayToPebbleReclaimLocked can apply overlay
	// batches without locking mu and never write a stale pre-delete copy.
	pebbleDelGen atomic.Uint64

	// gateCount mirrors len(gates) so Claim's read-only fast path can verify
	// no gates are active on this stripe with a single atomic load.
	gateCount atomic.Int32
	// gateMu is a strict leaf mutex guarding per-key serialization gates.
	gateMu sync.Mutex
	gates  map[idemMapKey]*idemKeyGate
}

// an overlay entry can reach pebble and leave the stripe while a read
// is in progress.  keep the last change only until the final reader exits.
type idemColdRead struct {
	readers   int
	version   uint64
	persisted *idemEntry
}

func (st *idemStripe) noteColdChangeLocked(mk idemMapKey, persisted *idemEntry) {
	if r, ok := st.coldReads[mk]; ok {
		r.version++
		r.persisted = persisted
		st.coldReads[mk] = r
	}
}

func (st *idemStripe) removeEntryLocked(mk idemMapKey) {
	delete(st.entries, mk)
	st.noteColdChangeLocked(mk, nil)
}

// readColdLocked returns with the stripe locked.  check both the overlay
// and its last eviction so a slow read cannot hide a newer committed value.
func (st *idemStripe) readColdLocked(mk idemMapKey, get func(idemMapKey) (idemEntry, bool, error)) (idemEntry, bool, bool, error) {
	if st.coldReads == nil {
		st.coldReads = make(map[idemMapKey]idemColdRead)
	}
	before := st.coldReads[mk]
	before.readers++
	st.coldReads[mk] = before
	defer func() {
		r := st.coldReads[mk]
		r.readers--
		if r.readers == 0 {
			delete(st.coldReads, mk)
		} else {
			st.coldReads[mk] = r
		}
	}()
	st.mu.Unlock()
	ent, found, err := func() (idemEntry, bool, error) {
		defer st.mu.Lock()
		return get(mk)
	}()
	if err != nil {
		return idemEntry{}, false, false, err
	}
	if cur, ok := st.entries[mk]; ok {
		return cur, true, true, nil
	}
	if current := st.coldReads[mk]; current.version != before.version {
		if current.persisted == nil {
			return idemEntry{}, false, false, nil
		}
		return *current.persisted, true, false, nil
	}
	return ent, found, false, nil
}

func (s *IdemStore) readOverlay(st *idemStripe, mk idemMapKey) (idemEntry, bool, int64) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	ent, ok := st.entries[mk]
	if !ok && s.pebble != nil {
		return ent, false, 0
	}
	return ent, ok, s.clock.NowMS()
}

// readEntry samples the clock with the validated owner.  a sweep can
// remove the old owner while the stripe is unlocked for a Pebble read.
func (s *IdemStore) readEntry(st *idemStripe, mk idemMapKey) (idemEntry, bool, bool, int64, error) {
	ent, ok, nowMS := s.readOverlay(st, mk)
	if ok || s.pebble == nil {
		return ent, ok, ok, nowMS, nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if ent, ok = st.entries[mk]; ok {
		return ent, true, true, s.clock.NowMS(), nil
	}
	ent, ok, inOverlay, err := st.readColdLocked(mk, s.pebble.get)
	return ent, ok, inOverlay, s.clock.NowMS(), err
}

// IdemStore is a WAL-backed, 16-stripe idempotency store for 24-hour keys and
// tombstones backing ShardKindIdem shards.  Stripes contain committed entries only;
// all WAL staging, commit, apply, fencing, truncation, reclaim, recovery, and
// snapshot-install lifecycle runs on the shared *shard.Runtime.
type IdemStore struct {
	shardID    uint32
	clock      sys.Clock
	logger     *slog.Logger
	wal        *wal.WAL
	snapFS     sys.FileStore
	keepFS     sys.FileStore
	defaultTTL time.Duration

	stripes       [idemStripeCount]idemStripe
	nextGateToken atomic.Uint64

	// stageOrderMu serializes primary Runtime.Stage + ListStaging.AddStaged
	// against ListStaging.Truncate and replicated Add so records enter
	// ListStaging in strict WAL LSN order.
	stageOrderMu lockrank.Mutex[lockrank.IdemOrder]

	// pebble is non-nil when IdemStoreConfig.PebbleDir is configured. stripes
	// then act as a bounded in-memory overlay for committed-but-unflushed writes.
	pebble       *idemPebbleBackend
	overlayCount atomic.Int64

	memSnap idemMemSnapshotState

	rt         *shard.Runtime
	engAdapter *idemShardEngine

	// lastSnapLSN tracks the highest LSN durably written to idem.snap or Pebble
	// SSTs. Protected by Runtime.reclaimMu.
	lastSnapLSN uint64

	// snapFloorMu guards activeSnapFloors; minSnapFloor stores floorLSN+1
	// (0 when no SnapshotUpTo/PinSnapshotWithHandle is active) so concurrent
	// ReclaimWAL and overwrites retain older committed versions needed by
	// active in-memory snapshots.
	snapFloorMu      sync.Mutex
	activeSnapFloors []uint64
	minSnapFloor     atomic.Uint64

	sweepStripe atomic.Uint32
	hasData     atomic.Bool
	dataGen     atomic.Uint64
	hasReplHook atomic.Bool

	// applyHook is an optional test-only per-record fault injection hook
	// invoked by applyRecordMemoryWithOutcome when non-nil.
	applyHook atomic.Pointer[func(wal.Record) error]
}

func (s *IdemStore) log() *slog.Logger {
	return defaultLogger(s.logger)
}

var (
	_ shardStore                  = (*IdemStore)(nil)
	_ followerStore               = (*IdemStore)(nil)
	_ commitTrackedStore          = (*IdemStore)(nil)
	_ contextFlushPendingStore    = (*IdemStore)(nil)
	_ healthCheckStore            = (*IdemStore)(nil)
	_ reclaimableStore            = (*IdemStore)(nil)
	_ contextReclaimableStore     = (*IdemStore)(nil)
	_ stuckFencedEscalatableStore = (*IdemStore)(nil)
	_ io.Closer                   = (*IdemStore)(nil)
)

// IdemHealthStats reports operational overlay depth, persistence error, and
// Pebble background error / write-stall health counters for an IdemStore.
type IdemHealthStats struct {
	OverlayItems      int64
	PersistErrors     uint64
	LastPersistErr    string
	CompactionErrors  uint64
	FlushErrors       uint64
	OtherBgErrors     uint64
	WriteStallCount   uint64
	WriteStallsActive int32
	LastBgErr         string
}

// HealthStats returns a lock-free snapshot of idempotency store overlay,
// persistence, and Pebble background health counters.
func (s *IdemStore) HealthStats() IdemHealthStats {
	out := IdemHealthStats{
		OverlayItems: s.overlayCount.Load(),
	}
	if p := s.pebble; p != nil {
		out.PersistErrors = p.persistErrors.Load()
		if msg := p.lastPersistErrMsg.Load(); msg != nil {
			out.LastPersistErr = *msg
		}
		out.CompactionErrors = p.compactionErrors.Load()
		out.FlushErrors = p.flushErrors.Load()
		out.OtherBgErrors = p.otherBgErrors.Load()
		out.WriteStallCount = p.writeStallTotal.Load()
		out.WriteStallsActive = p.writeStallActive.Load()
		if msg := p.lastBgErrMsg.Load(); msg != nil {
			out.LastBgErr = *msg
		}
	}
	return out
}

// NewIdemStore creates an IdemStore wired onto *shard.Runtime, loads any
// durable on-disk snapshot or Pebble DB, and replays committed/uncommitted WAL
// records for cfg.ShardID.
func NewIdemStore(cfg IdemStoreConfig) (*IdemStore, error) {
	if cfg.DefaultTTL <= 0 || cfg.DefaultTTL.Milliseconds() <= 0 {
		return nil, fmt.Errorf("cluster: IdemStoreConfig.DefaultTTL must be > 0 (got %v): %w", cfg.DefaultTTL, statestore.ErrInvalidArg)
	}
	if cfg.PebbleOverlayMaxItems > 0 && cfg.PebbleHardOverlayMaxItems > 0 &&
		cfg.PebbleOverlayMaxItems > cfg.PebbleHardOverlayMaxItems {
		return nil, fmt.Errorf("cluster: IdemStoreConfig.PebbleOverlayMaxItems (%d) must be <= PebbleHardOverlayMaxItems (%d): %w",
			cfg.PebbleOverlayMaxItems, cfg.PebbleHardOverlayMaxItems, statestore.ErrInvalidArg)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	w := shard.ResolveWAL(cfg.WAL, cfg.WALCoord)

	snapFS := normalizeFileStore(cfg.SnapFS)
	keepFS := normalizeFileStore(cfg.KeepFS)
	s := &IdemStore{
		shardID:    cfg.ShardID,
		clock:      clk,
		logger:     cfg.Logger,
		wal:        w,
		snapFS:     snapFS,
		keepFS:     keepFS,
		defaultTTL: cfg.DefaultTTL,
	}
	if s.keepFS == nil && cfg.PebbleDir == "" {
		s.keepFS = snapFS
	}
	for i := range s.stripes {
		s.stripes[i].entries = make(map[idemMapKey]idemEntry)
		s.stripes[i].gates = make(map[idemMapKey]*idemKeyGate)
	}

	if cfg.PebbleDir != "" {
		pb, err := newIdemPebbleBackend(cfg, clk)
		if err != nil {
			return nil, err
		}
		s.pebble = pb
	}

	s.engAdapter = newIdemShardEngine(s, cfg)
	var rtEngine shard.Engine = s.engAdapter
	if s.pebble != nil || s.snapFS != nil {
		rtEngine = &idemMarkerEngine{idemShardEngine: s.engAdapter}
	}

	applyMode := shard.ApplyModeBackground
	if w == nil && !cfg.CommitTracking {
		applyMode = shard.ApplyModeManual
	}
	rt, err := shard.OpenRuntime(context.Background(), shard.RuntimeConfig{
		ShardID:                   cfg.ShardID,
		RecordType:                wal.RecUpdateMeta,
		VisibilityMode:            shard.VisibilityApplied,
		ApplyNeedsPersistedCommit: false,
		Engine:                    rtEngine,
		WAL:                       w,
		WALCoord:                  cfg.WALCoord,
		Clock:                     clk,
		Logger:                    cfg.Logger,
		DirtySet:                  cfg.DirtySet,
		StartFenced:               cfg.StartFenced,
		CommitTracking:            cfg.CommitTracking,
		ApplyMode:                 applyMode,
	})
	if err != nil {
		_ = s.engAdapter.Close()
		return nil, mapIdemShardErr(err)
	}
	s.rt = rt
	if s.pebble != nil {
		onFatal := func(fatalErr error) {
			rt.RecordEngineOpError(fatalErr)
		}
		s.pebble.onFatalErr.Store(&onFatal)
		if bgErr := s.pebble.backgroundError(); bgErr != nil {
			rt.RecordEngineOpError(bgErr)
		}
	}

	// Preserve zero initial term when neither the WAL nor a recovered snapshot
	// recorded a replication term (matching OpenKVShard).
	s.engAdapter.mu.Lock()
	recTerm := s.engAdapter.recoveredSnapTerm
	s.engAdapter.mu.Unlock()
	if w == nil {
		rt.SetTerm(recTerm)
	} else if st, ok := w.ShardState(cfg.ShardID); !ok || st.LastTerm == 0 {
		if recTerm > 0 {
			rt.SetTerm(recTerm)
		} else if rt.NeedsCatchup() || st.DurableLSN == 0 {
			rt.SetTerm(0)
		}
	}

	if s.pebble != nil {
		s.startPebbleOverlayFlusher()
	}
	return s, nil
}

// Runtime returns the underlying shared *shard.Runtime.
func (s *IdemStore) Runtime() *shard.Runtime { return s.rt }

// Watermarks reports the shard's current LSN watermarks without blocking writes.
func (s *IdemStore) Watermarks() shard.Watermarks { return s.rt.Watermarks() }

// SetMaxStagingBytes dynamically updates the ListStaging payload byte cap
// enforced on follower replication admission. Values <= 0 disable the byte cap.
func (s *IdemStore) SetMaxStagingBytes(maxBytes int64) {
	if s == nil || s.engAdapter == nil || s.engAdapter.staging == nil {
		return
	}
	s.engAdapter.staging.SetMaxBytes(maxBytes)
}

// MaxStagingBytes returns the current ListStaging payload byte cap
// (0 = unbounded).
func (s *IdemStore) MaxStagingBytes() int64 {
	if s == nil || s.engAdapter == nil || s.engAdapter.staging == nil {
		return 0
	}
	return s.engAdapter.staging.MaxBytes()
}

func idemStripeIndex(accountID, key string) int {
	var d xxhash.Digest
	_, _ = d.WriteString(accountID)
	_, _ = d.WriteString("\x00")
	_, _ = d.WriteString(key)
	return int(d.Sum64() % idemStripeCount)
}

// ShardID returns this store's shard identifier.
func (s *IdemStore) ShardID() uint32 {
	return s.shardID
}

// ShardKind returns ShardKindIdem.
func (s *IdemStore) ShardKind() ShardKind { return ShardKindIdem }

type localSyncReplicationHook interface {
	OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error
}

// SetReplicationHook installs or clears the replication hook invoked after
// staging a primary idempotency mutation into the WAL.
func (s *IdemStore) SetReplicationHook(hook engine.ReplicationHook) {
	if hook == nil {
		s.hasReplHook.Store(false)
		s.rt.SetReplicationHook(nil)
		return
	}
	s.hasReplHook.Store(true)
	if lsh, ok := hook.(localSyncReplicationHook); ok {
		s.rt.SetReplicationHook(&kvLocalSyncHookAdapter{base: hook, inner: lsh})
		return
	}
	s.rt.SetReplicationHook(&kvRepHookAdapter{inner: hook})
}

// SetTail wires an optional live replication Tail notified on primary Finish.
func (s *IdemStore) SetTail(tail *Tail) {
	if tail == nil {
		s.rt.SetTail(nil)
		return
	}
	s.rt.SetTail(kvTailAdapter{tail: tail})
}

// EnableCommitTracking explicitly enables or disables committed-only visibility
// tracking.
func (s *IdemStore) EnableCommitTracking(enabled bool) {
	s.rt.SetCommitTracking(enabled)
}

// SetReadCommitWaiter installs or clears the waiter invoked when waiting for a
// WAL record to reach quorum commit.
func (s *IdemStore) SetReadCommitWaiter(fn engine.ReadCommitWaiter) {
	if fn == nil {
		s.rt.SetReadCommitWaiter(nil)
		return
	}
	s.rt.SetReadCommitWaiter(shard.ReadCommitWaiterFunc(func(ctx context.Context, lsn uint64) error {
		err := fn(ctx, lsn)
		if errors.Is(err, ErrNotPrimary) {
			return fmt.Errorf("%w: %w", shard.ErrFenced, err)
		}
		return err
	}))
}

// UnhealthyError returns any latched fatal storage error, halted WAL error, or
// fatal Pebble background error, or nil when healthy.
func (s *IdemStore) UnhealthyError() error {
	return s.rt.UnhealthyError()
}

// HasPendingReclaim reports whether this shard has uncheckpointed writes,
// active snapshot pins, or a fenced/catchup state requiring WAL reclaim.
func (s *IdemStore) HasPendingReclaim() bool {
	return s.rt.HasPendingReclaim()
}

// HasSweepableData reports whether the shard can contain live or expired
// idempotency keys that need periodic expiry sweeping.
func (s *IdemStore) HasSweepableData() bool {
	return s.hasData.Load()
}

func (s *IdemStore) markHasData() {
	s.dataGen.Add(1)
	s.hasData.Store(true)
}

// SetApplyHookForTest installs or clears a per-record apply hook for
// deterministic mid-batch fault injection tests. Pass nil to clear.
func (s *IdemStore) SetApplyHookForTest(fn func(wal.Record) error) {
	if fn == nil {
		s.applyHook.Store(nil)
		return
	}
	s.applyHook.Store(&fn)
}

// -----------------------------------------------------------------------------
// Per-key primary serialization gate
// -----------------------------------------------------------------------------

func (s *IdemStore) acquirePrimaryKeyGate(ctx context.Context, mk idemMapKey) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	st := &s.stripes[idemStripeIndex(mk.accountID, mk.key)]
	for {
		if s.rt.Closed() {
			return 0, engine.ErrEngineClosed
		}
		if err := s.rt.UnhealthyError(); err != nil {
			return 0, err
		}
		if s.rt.Fenced() || s.rt.ReplicaOnly() || s.rt.NeedsCatchup() || s.rt.Installing() || s.rt.Wiping() {
			return 0, engine.ErrFenced
		}
		if err := ctx.Err(); err != nil {
			return 0, contextCauseOrErr(ctx)
		}

		st.gateMu.Lock()
		g := st.gates[mk]
		if g == nil {
			tok := s.nextGateToken.Add(1)
			ng := idemKeyGatePool.Get().(*idemKeyGate)
			ng.ch = nil
			ng.bound = nil
			ng.boundClosed = false
			ng.token = tok
			ng.primary = true
			ng.lsn0 = 0
			ng.extraLSNs = ng.extraLSNs[:0]
			st.gates[mk] = ng
			st.gateCount.Add(1)
			st.gateMu.Unlock()
			return tok, nil
		}
		primary := g.primary
		if g.ch == nil {
			g.ch = make(chan struct{})
		}
		waitCh := g.ch
		var boundCh chan struct{}
		if primary {
			if g.bound == nil && !g.boundClosed {
				g.bound = make(chan struct{})
			}
			boundCh = g.bound
		}
		maxLSN := g.maxLSN()
		st.gateMu.Unlock()

		fenceCh := s.rt.FenceCh()
		healthCh := s.rt.HealthCh()

		// Re-check health/fence/closed after capturing channels to avoid waiting
		// on a closed, unhealthy, wiping, or already-fenced shard.
		if s.rt.Closed() {
			return 0, engine.ErrEngineClosed
		}
		if err := s.rt.UnhealthyError(); err != nil {
			return 0, err
		}
		if s.rt.Fenced() || s.rt.ReplicaOnly() || s.rt.Wiping() {
			return 0, engine.ErrFenced
		}

		if primary {
			select {
			case <-waitCh:
			case <-boundCh:
			case <-healthCh:
				if s.rt.Closed() {
					return 0, engine.ErrEngineClosed
				}
				if err := s.rt.UnhealthyError(); err != nil {
					return 0, err
				}
				if s.rt.Fenced() || s.rt.ReplicaOnly() || s.rt.NeedsCatchup() || s.rt.Installing() || s.rt.Wiping() {
					return 0, engine.ErrFenced
				}
			case <-fenceCh:
				if s.rt.Closed() {
					return 0, engine.ErrEngineClosed
				}
				return 0, engine.ErrFenced
			case <-ctx.Done():
				return 0, contextCauseOrErr(ctx)
			}
			continue
		}

		if maxLSN > 0 {
			if s.rt.CommitTracking() && s.rt.CommittedLSN() < maxLSN {
				if err := s.rt.WaitCommitted(ctx, maxLSN); err != nil {
					return 0, mapIdemShardErr(err)
				}
			} else if !s.rt.CommitTracking() && s.rt.CommittedLSN() < maxLSN && s.rt.DurableLSN() >= maxLSN {
				// Defense-in-depth for standalone shards: if a prior durable
				// record somehow stayed uncommitted, advance commit so it can
				// apply and release the per-key gate instead of parking forever.
				s.rt.AdvanceCommit(maxLSN)
			}
			if s.rt.CommittedLSN() >= maxLSN && s.rt.AppliedLSN() < maxLSN {
				if err := s.drainCommittedToApplied(ctx, maxLSN); err != nil {
					return 0, mapIdemShardErr(err)
				}
			}
		}

		select {
		case <-waitCh:
		case <-healthCh:
			if s.rt.Closed() {
				return 0, engine.ErrEngineClosed
			}
			if err := s.rt.UnhealthyError(); err != nil {
				return 0, err
			}
			if s.rt.Fenced() || s.rt.ReplicaOnly() || s.rt.NeedsCatchup() || s.rt.Installing() || s.rt.Wiping() {
				return 0, engine.ErrFenced
			}
		case <-fenceCh:
			if s.rt.Closed() {
				return 0, engine.ErrEngineClosed
			}
			return 0, engine.ErrFenced
		case <-ctx.Done():
			return 0, contextCauseOrErr(ctx)
		}
	}
}

func closeKeyGateBound(g *idemKeyGate) {
	if !g.boundClosed {
		g.boundClosed = true
		if g.bound != nil {
			close(g.bound)
		}
	}
}

// ownsPrimaryGate checks the token after the engine pin.  a snapshot
// install can clear the gate while the caller waits for apply.
func (st *idemStripe) ownsPrimaryGate(mk idemMapKey, token uint64) bool {
	st.gateMu.Lock()
	defer st.gateMu.Unlock()
	g := st.gates[mk]
	return g != nil && g.primary && g.token == token && !g.hasLSN()
}

func (s *IdemStore) releaseUnboundKeyGate(mk idemMapKey, token uint64) {
	st := &s.stripes[idemStripeIndex(mk.accountID, mk.key)]
	st.gateMu.Lock()
	if g := st.gates[mk]; g != nil && g.primary && g.token == token {
		g.primary = false
		closeKeyGateBound(g)
		if !g.hasLSN() {
			delete(st.gates, mk)
			st.gateCount.Add(-1)
			st.gateMu.Unlock()
			recycleKeyGate(g)
			return
		}
	}
	st.gateMu.Unlock()
}

// stagePrimaryKey checks the gate under the lock used by replay and reset.
// a replicated record for this key must finish before another owner can stage.
func (s *IdemStore) stagePrimaryKey(mk idemMapKey, token, gen uint64, payload []byte, bypassAdmission bool) (shard.Staged, error) {
	s.stageOrderMu.Lock()
	defer s.stageOrderMu.Unlock()
	st := &s.stripes[idemStripeIndex(mk.accountID, mk.key)]
	if gen != s.rt.StageGen() || !st.ownsPrimaryGate(mk, token) {
		return shard.Staged{}, shard.ErrFenced
	}
	hook := func(id shard.RecordID) error {
		s.bindPrimaryKeyGateToLSN(mk, token, id.LSN)
		if err := s.engAdapter.staging.AddStagedOwnedWithWaiter(id, payload); err != nil {
			s.releaseKeyGateLSN(mk, id.LSN)
			return err
		}
		return nil
	}
	if bypassAdmission {
		return s.rt.StageWithHookBypassAdmission(payload, hook)
	}
	return s.rt.StageWithHook(payload, hook)
}

func (s *IdemStore) bindPrimaryKeyGateToLSN(mk idemMapKey, token, lsn uint64) {
	st := &s.stripes[idemStripeIndex(mk.accountID, mk.key)]
	st.gateMu.Lock()
	if g := st.gates[mk]; g != nil && g.token == token {
		g.primary = false
		g.addLSN(lsn)
		closeKeyGateBound(g)
	} else if g != nil {
		g.addLSN(lsn)
		if !g.primary {
			closeKeyGateBound(g)
		}
	} else {
		ng := idemKeyGatePool.Get().(*idemKeyGate)
		ng.ch = nil
		ng.bound = nil
		ng.boundClosed = true
		ng.token = 0
		ng.primary = false
		ng.lsn0 = lsn
		ng.extraLSNs = ng.extraLSNs[:0]
		st.gates[mk] = ng
		st.gateCount.Add(1)
	}
	st.gateMu.Unlock()
}

func (s *IdemStore) registerStagedKeyGateLSN(mk idemMapKey, lsn uint64) {
	st := &s.stripes[idemStripeIndex(mk.accountID, mk.key)]
	st.gateMu.Lock()
	if g := st.gates[mk]; g != nil {
		g.addLSN(lsn)
	} else {
		ng := idemKeyGatePool.Get().(*idemKeyGate)
		ng.ch = nil
		ng.bound = nil
		ng.boundClosed = true
		ng.token = 0
		ng.primary = false
		ng.lsn0 = lsn
		ng.extraLSNs = ng.extraLSNs[:0]
		st.gates[mk] = ng
		st.gateCount.Add(1)
	}
	st.gateMu.Unlock()
}

func (s *IdemStore) releaseKeyGateLSN(mk idemMapKey, lsn uint64) {
	st := &s.stripes[idemStripeIndex(mk.accountID, mk.key)]
	st.gateMu.Lock()
	var recycled *idemKeyGate
	if g := st.gates[mk]; g != nil {
		recycled = removeLSNFromGate(st, mk, g, lsn)
	}
	st.gateMu.Unlock()
	if recycled != nil {
		recycleKeyGate(recycled)
	}
}

func (s *IdemStore) releaseAppliedKeyGates(applied []idemAppliedKey) {
	for _, ak := range applied {
		st := &s.stripes[idemStripeIndex(ak.mk.accountID, ak.mk.key)]
		st.gateMu.Lock()
		var recycled *idemKeyGate
		if g := st.gates[ak.mk]; g != nil {
			recycled = removeLSNFromGate(st, ak.mk, g, ak.lsn)
		}
		st.gateMu.Unlock()
		if recycled != nil {
			recycleKeyGate(recycled)
		}
	}
}

func removeLSNFromGate(st *idemStripe, mk idemMapKey, g *idemKeyGate, lsn uint64) *idemKeyGate {
	g.dropLSNsAtOrBelow(lsn)
	if !g.primary && !g.hasLSN() {
		delete(st.gates, mk)
		st.gateCount.Add(-1)
		return g
	}
	return nil
}

func (s *IdemStore) releaseKeyGatesAbove(afterLSN uint64) {
	for i := range s.stripes {
		st := &s.stripes[i]
		st.gateMu.Lock()
		var recycled []*idemKeyGate
		for mk, g := range st.gates {
			g.dropLSNsAbove(afterLSN)
			if !g.primary && !g.hasLSN() {
				delete(st.gates, mk)
				st.gateCount.Add(-1)
				recycled = append(recycled, g)
			}
		}
		st.gateMu.Unlock()
		for _, g := range recycled {
			recycleKeyGate(g)
		}
	}
}

func (s *IdemStore) clearAllKeyGates() {
	for i := range s.stripes {
		st := &s.stripes[i]
		st.gateMu.Lock()
		var recycled []*idemKeyGate
		for mk, g := range st.gates {
			delete(st.gates, mk)
			st.gateCount.Add(-1)
			recycled = append(recycled, g)
		}
		st.gateMu.Unlock()
		for _, g := range recycled {
			recycleKeyGate(g)
		}
	}
}

// drainCommittedToApplied synchronously drains committed staged entries through
// targetLSN into committed stripe state so callers never observe stale stripes
// while the background applier catches up to CommittedLSN.
func (s *IdemStore) drainCommittedToApplied(ctx context.Context, targetLSN uint64) error {
	if targetLSN == 0 || s.rt.AppliedLSN() >= targetLSN {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for s.rt.AppliedLSN() < targetLSN {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if s.rt.Closed() {
			return shard.ErrClosed
		}
		if s.rt.Wiping() {
			return shard.ErrFenced
		}
		if s.rt.NeedsCatchup() || s.rt.Installing() {
			return shard.ErrNeedsCatchup
		}
		if err := s.rt.UnhealthyError(); err != nil {
			return err
		}
		curC := s.rt.CommittedLSN()
		want := min(targetLSN, curC)
		if want == 0 || s.rt.AppliedLSN() >= want {
			return nil
		}
		progressed, needRetry, err := s.rt.StepApplyUpTo(ctx, want)
		if err != nil {
			return err
		}
		if s.rt.AppliedLSN() >= want {
			return nil
		}
		if !progressed || needRetry {
			if !needRetry {
				s.rt.WakeApplier()
			}
			timer := time.NewTimer(time.Millisecond)
			select {
			case <-timer.C:
			case <-s.rt.HealthCh():
				timer.Stop()
			case <-ctx.Done():
				timer.Stop()
				return contextCauseOrErr(ctx)
			}
		}
	}
	return nil
}

// -----------------------------------------------------------------------------
// Primary Mutations & Reads
// -----------------------------------------------------------------------------

// Claim atomically records a new idempotency claim for (accountID, key) -> runID.
//
// Same-key decisions are serialized on the primary via a per-key gate held
// until the staged WAL record is applied or truncated (even on caller context
// cancellation).  Stripes contain committed entries only.
func (s *IdemStore) Claim(
	ctx context.Context,
	accountID string,
	key string,
	runID ulid.ULID,
	ttl time.Duration,
) (ulid.ULID, IdemClaimStatus, error) {
	if runID == (ulid.ULID{}) {
		return ulid.ULID{}, IdemClaimNotFound, fmt.Errorf("cluster: idem claim requires non-zero runID: %w", statestore.ErrInvalidArg)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.rt.Closed() {
		return ulid.ULID{}, IdemClaimNotFound, engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return ulid.ULID{}, IdemClaimNotFound, err
	}
	if s.rt.Fenced() || s.rt.ReplicaOnly() || s.rt.Wiping() {
		return ulid.ULID{}, IdemClaimNotFound, engine.ErrFenced
	}
	// Fail closed when CommitTracking is active without a ReplicationHook so
	// primary writes never stage and wait indefinitely for a commit that cannot
	// arrive.
	if s.rt.CommitTracking() && !s.hasReplHook.Load() {
		return ulid.ULID{}, IdemClaimNotFound, engine.ErrFenced
	}
	if ttl <= 0 {
		ttl = s.defaultTTL
	}

	mk := idemMapKey{accountID: accountID, key: key}
	st := &s.stripes[idemStripeIndex(accountID, key)]

	// Fast path for already-committed, unexpired overlay hits (single-key
	// contention): when no per-key gates are active on this stripe and applied
	// state is caught up with commit, serve the committed hit under RLock with
	// zero gate, channel, or closure allocations. Only check the in-memory
	// stripe map here (never Pebble) so distinct-key misses do not pay double
	// Pebble lookups. Re-verify runtime atomics after RUnlock and consult
	// WaitReadVisible in CommitTracking mode so WipeForInstall, Fence, fatal
	// health errors, and leadership loss are strictly honored.
	if st.gateCount.Load() == 0 && s.rt.AppliedLSN() >= s.rt.CommittedLSN() &&
		!s.rt.NeedsCatchup() && !s.rt.Installing() && !s.rt.Wiping() {
		cur, hadCur, nowMS := s.readOverlay(st, mk)
		if hadCur && nowMS < cur.expiresAtMS {
			if st.gateCount.Load() == 0 && !s.rt.Closed() && !s.rt.Fenced() && !s.rt.ReplicaOnly() &&
				!s.rt.Wiping() && !s.rt.NeedsCatchup() && !s.rt.Installing() && s.rt.UnhealthyError() == nil {
				if s.rt.CommitTracking() {
					noOpLSN := cur.walLSN
					if noOpLSN == 0 {
						noOpLSN = s.rt.CommittedLSN()
					}
					if err := s.rt.WaitReadVisible(ctx, noOpLSN); err != nil {
						return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)
					}
				}
				if cur.tombstoned {
					return cur.runID, IdemClaimTombstone, nil
				}
				return cur.runID, IdemClaimExists, nil
			}
		}
	}

	gen := s.rt.StageGen()
	token, err := s.acquirePrimaryKeyGate(ctx, mk)
	if err != nil {
		return ulid.ULID{}, IdemClaimNotFound, err
	}
	gateOwned := true
	defer func() {
		if gateOwned {
			s.releaseUnboundKeyGate(mk, token)
		}
	}()

	if target := s.rt.CommittedLSN(); s.rt.AppliedLSN() < target {
		if err := s.drainCommittedToApplied(ctx, target); err != nil {
			return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)
		}
	}

	if err := s.rt.BeginEngineOp(); err != nil {
		return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)
	}
	pinned := true
	endOp := func() {
		if pinned {
			pinned = false
			s.rt.EndEngineOp()
		}
	}
	defer endOp()
	if s.rt.Fenced() || s.rt.ReplicaOnly() || gen != s.rt.StageGen() || !st.ownsPrimaryGate(mk, token) {
		return ulid.ULID{}, IdemClaimNotFound, engine.ErrFenced
	}
	if uErr := s.rt.UnhealthyError(); uErr != nil {
		return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(uErr)
	}

	cur, hadCur, inOverlay, nowMS, readErr := s.readEntry(st, mk)
	expiresAtMS := nowMS + ttl.Milliseconds()
	if readErr != nil {
		s.rt.RecordReadError(readErr)
		return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(readErr)
	}

	if hadCur && nowMS < cur.expiresAtMS {
		noOpRunID := cur.runID
		noOpLSN := cur.walLSN
		if noOpLSN == 0 {
			noOpLSN = s.rt.CommittedLSN()
		}
		noOpStatus := IdemClaimExists
		if cur.tombstoned {
			noOpStatus = IdemClaimTombstone
		}
		endOp()
		if gateOwned {
			s.releaseUnboundKeyGate(mk, token)
			gateOwned = false
		}
		if s.rt.CommitTracking() {
			if err := s.rt.WaitReadVisible(ctx, noOpLSN); err != nil {
				return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)
			}
		}
		return noOpRunID, noOpStatus, nil
	}

	if !inOverlay && s.pebble != nil {
		count := s.overlayCount.Load() + int64(s.engAdapter.staging.Len())
		if count >= int64(s.pebble.hardOverlayMaxItems) {
			s.maybePersistOverlay()
			baseErr := fmt.Errorf("cluster: idem shard %d overlay full (%d >= %d): %w: %w",
				s.shardID, count, s.pebble.hardOverlayMaxItems, ErrIdemOverlayFull, statestore.ErrLimitExceeded)
			ovErr := &shard.OverloadError{
				Reason: shard.OverloadOverlayBudget,
				Detail: fmt.Sprintf("idem shard %d overlay %d >= %d", s.shardID, count, s.pebble.hardOverlayMaxItems),
				Err:    baseErr,
			}
			if shouldLog, consecutive, suppressed := s.pebble.overlayFullWarn.Fail(s.clock.MonoNow(), s.clock.Now(), ovErr); shouldLog {
				s.log().Warn("cluster: idem overlay hard cap reached",
					"shard_id", s.shardID,
					"overlay_items", count,
					"hard_cap", s.pebble.hardOverlayMaxItems,
					"consecutive", consecutive,
					"suppressed", suppressed,
				)
			}
			return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(ovErr)
		}
		s.pebble.overlayFullWarn.Succeed()
	}

	payload := encodeIdemWALPayload(idemWALOpClaim, accountID, key, runID, expiresAtMS)

	staged, stageErr := s.stagePrimaryKey(mk, token, gen, payload, false)
	gateOwned = stageErr != nil
	endOp()
	if stageErr != nil {
		return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(stageErr)
	}

	if err := s.rt.Finish(ctx, staged); err != nil {
		s.engAdapter.staging.ReleaseOutcome(staged.ID)
		return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)
	}

	val, outErr, delivered := s.engAdapter.staging.TakeOutcome(staged.ID)
	if !delivered {
		return ulid.ULID{}, IdemClaimNotFound, fmt.Errorf("%w: idem claim outcome not delivered for %s", engine.ErrMutationOutcomeUnknown, staged.ID)
	}
	if outErr != nil {
		return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(outErr)
	}
	if s.pebble != nil {
		s.maybePersistOverlay()
	}
	if out, ok := val.(idemApplyOutcome); ok {
		return out.runID, out.status, nil
	}
	return runID, IdemClaimCreated, nil
}

// TombstoneWithRunID marks (accountID, key) as tombstoned while preserving its
// original expiration timestamp and enforcing strict owner matching on runID:
//   - Zero runID returns statestore.ErrInvalidArg.
//   - An unexpired entry owned by a different runID is left untouched.
//   - An unexpired entry owned by runID is tombstoned without extending expiry.
//   - When no unexpired entry exists, a tombstone for runID is written if
//     origExpiresAtMS is still in the future.
func (s *IdemStore) TombstoneWithRunID(
	ctx context.Context,
	accountID string,
	key string,
	runID ulid.ULID,
	origExpiresAtMS int64,
) error {
	if runID == (ulid.ULID{}) {
		return fmt.Errorf("cluster: idem tombstone requires non-zero runID: %w", statestore.ErrInvalidArg)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if s.rt.Fenced() || s.rt.ReplicaOnly() || s.rt.Wiping() {
		return engine.ErrFenced
	}
	if s.rt.CommitTracking() && !s.hasReplHook.Load() {
		return engine.ErrFenced
	}

	mk := idemMapKey{accountID: accountID, key: key}
	st := &s.stripes[idemStripeIndex(accountID, key)]

	gen := s.rt.StageGen()
	token, err := s.acquirePrimaryKeyGate(ctx, mk)
	if err != nil {
		return err
	}
	gateOwned := true
	defer func() {
		if gateOwned {
			s.releaseUnboundKeyGate(mk, token)
		}
	}()

	if target := s.rt.CommittedLSN(); s.rt.AppliedLSN() < target {
		if err := s.drainCommittedToApplied(ctx, target); err != nil {
			return mapIdemShardErr(err)
		}
	}

	var (
		noOp    bool
		noOpLSN uint64
		staged  shard.Staged
	)

	if err := s.rt.BeginEngineOp(); err != nil {
		return mapIdemShardErr(err)
	}
	err = func() error {
		defer s.rt.EndEngineOp()
		if s.rt.Fenced() || s.rt.ReplicaOnly() || gen != s.rt.StageGen() || !st.ownsPrimaryGate(mk, token) {
			return engine.ErrFenced
		}
		if uErr := s.rt.UnhealthyError(); uErr != nil {
			return uErr
		}

		st.mu.Lock()
		locked := true
		unlock := func() {
			if locked {
				locked = false
				st.mu.Unlock()
			}
		}
		defer unlock()
		cur, exists := st.entries[mk]
		inOverlay := exists
		if !exists && s.pebble != nil {
			var readErr error
			cur, exists, inOverlay, readErr = st.readColdLocked(mk, s.pebble.get)
			if readErr != nil {
				unlock()
				s.rt.RecordReadError(readErr)
				return readErr
			}
		}

		nowMS := s.clock.NowMS()
		if exists && nowMS >= cur.expiresAtMS {
			if inOverlay {
				pruneLSN := s.versionPruneCutoff(s.rt.AppliedLSN())
				if cur.walLSN <= pruneLSN {
					if s.pebble != nil {
						st.pebbleDelGen.Add(1)
						if delErr := s.pebble.deleteKeysFromPebbleStripeLocked([]idemMapKey{mk}); delErr != nil {
							unlock()
							s.rt.RecordEngineOpError(delErr)
							return delErr
						}
					}
					st.removeEntryLocked(mk)
					s.overlayCount.Add(-1)
				}
			}
			exists = false
		}

		targetExp := origExpiresAtMS
		if exists {
			if cur.runID != runID {
				unlock()
				noOp = true
				noOpLSN = cur.walLSN
				if noOpLSN == 0 {
					noOpLSN = s.rt.CommittedLSN()
				}
				return nil
			}
			// Never extend an existing entry's expiration timestamp.
			if targetExp <= 0 || cur.expiresAtMS < targetExp {
				targetExp = cur.expiresAtMS
			}
			if cur.tombstoned && cur.expiresAtMS <= targetExp {
				unlock()
				noOp = true
				noOpLSN = cur.walLSN
				if noOpLSN == 0 {
					noOpLSN = s.rt.CommittedLSN()
				}
				return nil
			}
		}
		unlock()

		if targetExp <= nowMS {
			noOp = true
			noOpLSN = s.rt.CommittedLSN()
			return nil
		}

		payload := encodeIdemWALPayload(idemWALOpTombstone, accountID, key, runID, targetExp)

		stRes, stageErr := s.stagePrimaryKey(mk, token, gen, payload, true)
		if stageErr != nil {
			return stageErr
		}
		gateOwned = false
		staged = stRes
		return nil
	}()
	if err != nil {
		return mapIdemShardErr(err)
	}
	if noOp {
		if gateOwned {
			s.releaseUnboundKeyGate(mk, token)
			gateOwned = false
		}
		if s.rt.CommitTracking() {
			if err := s.rt.WaitReadVisible(ctx, noOpLSN); err != nil {
				return mapIdemShardErr(err)
			}
		}
		return nil
	}

	if err := s.rt.Finish(ctx, staged); err != nil {
		s.engAdapter.staging.ReleaseOutcome(staged.ID)
		return mapIdemShardErr(err)
	}

	_, outErr, delivered := s.engAdapter.staging.TakeOutcome(staged.ID)
	if !delivered {
		return fmt.Errorf("%w: idem tombstone outcome not delivered for %s", engine.ErrMutationOutcomeUnknown, staged.ID)
	}
	if outErr != nil {
		return mapIdemShardErr(outErr)
	}
	if s.pebble != nil {
		s.maybePersistOverlay()
	}
	return nil
}

// Lookup performs a read-only lookup for (accountID, key) honoring current
// expiration timestamps.
func (s *IdemStore) Lookup(accountID, key string) (ulid.ULID, IdemClaimStatus) {
	id, st, _ := s.LookupContext(context.Background(), accountID, key)
	return id, st
}

// LookupContext performs a committed-only read lookup for (accountID, key).
// It fast-fails immediately during WipeForInstall or when unhealthy.
func (s *IdemStore) LookupContext(ctx context.Context, accountID, key string) (ulid.ULID, IdemClaimStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.rt.Closed() {
		return ulid.ULID{}, IdemClaimNotFound, engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return ulid.ULID{}, IdemClaimNotFound, err
	}
	// A fenced commit-tracked store can miss committed records; every lookup on
	// it returns ErrFenced, matching Engine.LookupIdempotency.
	if s.rt.CommitTracking() && s.rt.Fenced() {
		return ulid.ULID{}, IdemClaimNotFound, engine.ErrFenced
	}
	if s.rt.Installing() || s.rt.Wiping() {
		return ulid.ULID{}, IdemClaimNotFound, engine.ErrFenced
	}

	mk := idemMapKey{accountID: accountID, key: key}
	st := &s.stripes[idemStripeIndex(accountID, key)]

	// On a commit-tracked primary, if this key has an uncommitted staged write
	// in flight (or recovered from WAL tail), wait for it to commit and apply
	// via ReadCommitWaiter so LookupContext is linearizable.
	if s.rt.CommitTracking() && !s.rt.ReplicaOnly() && !s.rt.Fenced() && !s.rt.NeedsCatchup() && !s.rt.Installing() {
		var stagedLSN uint64
		if st.gateCount.Load() > 0 {
			st.gateMu.Lock()
			if g := st.gates[mk]; g != nil {
				stagedLSN = g.maxLSN()
			}
			st.gateMu.Unlock()
		}
		if stagedLSN > s.rt.CommittedLSN() {
			if err := s.rt.WaitCommitted(ctx, stagedLSN); err != nil {
				return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)
			}
			if err := s.drainCommittedToApplied(ctx, stagedLSN); err != nil {
				return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)
			}
		}
	}

	// Ensure committed records are applied before reading stripes (fast-path is
	// two atomic loads when A == C).
	if !s.rt.Fenced() && !s.rt.NeedsCatchup() {
		if target := s.rt.CommittedLSN(); s.rt.AppliedLSN() < target {
			if err := s.drainCommittedToApplied(ctx, target); err != nil {
				return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)
			}
		}
	}

	gen := s.rt.StageGen()
	err := s.rt.BeginEngineOp()
	if err == nil {
		defer s.rt.EndEngineOp()
	} else if !errors.Is(err, shard.ErrNeedsCatchup) || s.rt.CommitTracking() || s.rt.Installing() || s.rt.Wiping() || s.rt.Closed() {
		return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)
	}
	// a standalone store can retain intact keys after a refused rollback.
	// without an engine pin, check for a concurrent install again after I/O.
	ent, ok, _, nowMS, readErr := s.readEntry(st, mk)
	if err != nil && (gen != s.rt.StageGen() || !s.rt.NeedsCatchup() || s.rt.Installing() || s.rt.Wiping() || s.rt.Closed()) {
		return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)
	}
	if readErr != nil {
		if err == nil {
			s.rt.RecordReadError(readErr)
		} else if recordErr := s.recordStandaloneReadError(gen, readErr); recordErr != nil {
			return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(recordErr)
		}
		return ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(readErr)
	}

	if !ok {
		return ulid.ULID{}, IdemClaimNotFound, nil
	}
	if nowMS >= ent.expiresAtMS {
		return ulid.ULID{}, IdemClaimNotFound, nil
	}
	if ent.tombstoned {
		return ent.runID, IdemClaimTombstone, nil
	}
	return ent.runID, IdemClaimExists, nil
}

// recordStandaloneReadError holds the same lock as snapshot replacement.
// an error from the old database must leave the restored shard healthy.
func (s *IdemStore) recordStandaloneReadError(gen uint64, readErr error) error {
	return s.rt.WithReclaim(func() error {
		if gen != s.rt.StageGen() || !s.rt.NeedsCatchup() || s.rt.Installing() || s.rt.Wiping() || s.rt.Closed() {
			return shard.ErrNeedsCatchup
		}
		s.rt.RecordReadError(readErr)
		return nil
	})
}

// -----------------------------------------------------------------------------
// Expiry sweeping & in-memory checkpoint
// -----------------------------------------------------------------------------

// sweepCutoffMS returns the expiration cutoff for background sweeping and
// snapshot compaction. Followers subtract followerExpiryGrace because they do
// not observe the primary's wall clock and must not evict entries that are
// still live on a primary behind their local clock.
func (s *IdemStore) sweepCutoffMS() int64 {
	nowMS := s.clock.NowMS()
	if s.rt.ReplicaOnly() || s.rt.Fenced() {
		return nowMS - followerExpiryGrace.Milliseconds()
	}
	return nowMS
}

// SweepExpired removes a bounded batch of expired committed entries across
// stripes (and Pebble's expiry index when enabled) and returns the number of
// reclaimed entries.
func (s *IdemStore) SweepExpired() int {
	removed, _ := s.SweepExpiredContext(context.Background())
	return removed
}

// SweepExpiredContext removes a bounded batch of expired committed entries
// (at most defaultIdemSweepBatchLimit keys or defaultIdemSweepTimeBudget wall
// time per pass) while respecting ctx cancellation.
func (s *IdemStore) SweepExpiredContext(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, contextCauseOrErr(ctx)
	}
	if s.rt.Closed() || s.rt.Fenced() || s.rt.Installing() || s.rt.NeedsCatchup() || s.rt.UnhealthyError() != nil {
		return 0, nil
	}
	if !s.hasData.Load() {
		return 0, nil
	}
	if s.pebble != nil {
		var removed int
		err := s.rt.WithReclaim(func() error {
			var sweepErr error
			removed, sweepErr = s.sweepExpiredReclaimLocked(ctx)
			return sweepErr
		})
		return removed, err
	}
	return s.sweepExpiredReclaimLocked(ctx)
}

func (s *IdemStore) sweepExpiredReclaimLocked(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, contextCauseOrErr(ctx)
	}
	if s.rt.Closed() || s.rt.Fenced() || s.rt.Installing() || s.rt.NeedsCatchup() {
		return 0, nil
	}

	cutoffMS := s.sweepCutoffMS()
	safeLSN := s.rt.AppliedLSN()
	startMono := s.clock.MonoNow()
	budget := defaultIdemSweepBatchLimit
	removed := 0

	genBefore := s.dataGen.Load()
	startStripe := int(s.sweepStripe.Load() % idemStripeCount)
	completedAllStripes := true
	overlayNonEmpty := false
	for offset := range idemStripeCount {
		idx := (startStripe + offset) % idemStripeCount
		if err := ctx.Err(); err != nil {
			s.sweepStripe.Store(uint32(idx))
			return removed, contextCauseOrErr(ctx)
		}
		if budget <= 0 || (removed > 0 && s.clock.MonoNow()-startMono >= defaultIdemSweepTimeBudget) {
			s.sweepStripe.Store(uint32(idx))
			completedAllStripes = false
			break
		}
		st := &s.stripes[idx]
		st.mu.Lock()
		hasSnapPin := s.minSnapFloor.Load() > 0
		pruneLSN := s.versionPruneCutoff(safeLSN)
		hitBudgetInStripe := false
		if s.pebble != nil {
			var expiredKeys []idemMapKey
			for k, ent := range st.entries {
				if hasSnapPin && ent.walLSN > pruneLSN {
					continue
				}
				if cutoffMS >= ent.expiresAtMS {
					expiredKeys = append(expiredKeys, k)
					if len(expiredKeys) >= budget {
						hitBudgetInStripe = true
						break
					}
				}
			}
			if len(expiredKeys) > 0 {
				if err := s.pebble.deleteKeysFromPebbleStripeLocked(expiredKeys); err == nil {
					for _, k := range expiredKeys {
						st.removeEntryLocked(k)
						s.overlayCount.Add(-1)
						removed++
						budget--
					}
				}
			}
		} else {
			for k, ent := range st.entries {
				if hasSnapPin && ent.walLSN > pruneLSN {
					continue
				}
				if cutoffMS >= ent.expiresAtMS {
					st.removeEntryLocked(k)
					removed++
					budget--
					if budget <= 0 {
						hitBudgetInStripe = true
						break
					}
				}
			}
		}
		if len(st.entries) > 0 {
			overlayNonEmpty = true
		}
		st.mu.Unlock()
		if hitBudgetInStripe {
			s.sweepStripe.Store(uint32(idx))
			completedAllStripes = false
			break
		}
	}
	if completedAllStripes {
		s.sweepStripe.Store(0)
	}

	pebbleRemoved := 0
	pebbleHasRemaining := false
	if s.pebble != nil && budget > 0 {
		elapsed := s.clock.MonoNow() - startMono
		remaining := defaultIdemSweepTimeBudget - elapsed
		if remaining > 0 {
			var err error
			pebbleRemoved, pebbleHasRemaining, err = s.sweepPebbleExpiredWithRemaining(ctx, cutoffMS, budget, remaining)
			removed += pebbleRemoved
			if err != nil {
				return removed, err
			}
		} else {
			pebbleHasRemaining = true
		}
	} else if s.pebble != nil {
		pebbleHasRemaining = true
	}
	if completedAllStripes && !overlayNonEmpty && s.dataGen.Load() == genBefore {
		canClear := true
		if s.pebble != nil {
			// Skip the secondary primary-key iterator probe when sweepPebbleExpired
			// already observed remaining live keys (unexpired expiry entry or
			// budget/time stop), or when no keys were removed and Pebble is already
			// known to contain primary keys.
			if pebbleHasRemaining {
				s.pebble.hasPrimaryKeys.Store(true)
				canClear = false
			} else if pebbleRemoved == 0 && s.pebble.hasPrimaryKeys.Load() {
				canClear = false
			} else {
				hasKey, keyErr := s.pebble.hasAnyPrimaryKeyLocked()
				if keyErr != nil || hasKey {
					if keyErr == nil && hasKey {
						s.pebble.hasPrimaryKeys.Store(true)
					}
					canClear = false
				} else {
					s.pebble.hasPrimaryKeys.Store(false)
				}
			}
		}
		if canClear {
			s.hasData.Store(false)
			if s.dataGen.Load() != genBefore {
				s.hasData.Store(true)
			}
		}
	}
	return removed, nil
}

// checkpointMemoryReclaimLocked implements Engine.Checkpoint for in-memory
// IdemStore (with or without SnapFS).  the caller owns Runtime.reclaimMu.
func (s *IdemStore) checkpointMemoryReclaimLocked(ctx context.Context, upTo uint64) shard.CheckpointResult {
	if err := ctx.Err(); err != nil {
		return shard.CheckpointResult{Err: contextCauseOrErr(ctx)}
	}
	if s.rt.Closed() {
		return shard.CheckpointResult{Err: engine.ErrEngineClosed}
	}
	if s.rt.NeedsCatchup() || s.rt.Installing() {
		return shard.CheckpointResult{Deferred: true}
	}

	// a fence or Close during the snapshot write changes stageGen.  a fence
	// that was in place before the write does not, so a fenced follower in
	// catchup still moves its WAL floor.
	snapStageGen := s.rt.StageGen()
	snapResetGen := s.rt.ResetGen()
	var walResetGen uint64
	if s.wal != nil {
		walResetGen = s.wal.ShardResetGen(s.shardID)
	}
	tipTerm, durableLSN, _, tipHash := s.WALState()
	safeLSN := min(upTo, s.rt.AppliedLSN(), s.rt.CommittedLSN())
	if s.wal != nil {
		safeLSN = min(safeLSN, durableLSN, s.rt.PersistedCommittedLSN())
	}
	cutoffMS := s.sweepCutoffMS()

	if s.snapFS != nil {
		var items []idemSnapItem
		hasAnyRemaining := false
		for i := range s.stripes {
			st := &s.stripes[i]
			st.mu.Lock()
			pruneLSN := s.versionPruneCutoff(safeLSN)
			for k, ent := range st.entries {
				eff, ok := effectiveCommittedIdemEntry(ent, safeLSN, true)
				if !ok {
					continue
				}
				if ent.walLSN <= safeLSN {
					if cutoffMS >= eff.expiresAtMS {
						if ent.walLSN <= pruneLSN {
							st.removeEntryLocked(k)
						}
						continue
					}
					if ent.prevs != nil && ent.walLSN <= pruneLSN {
						ent.prevs = nil
						st.entries[k] = ent
					}
					items = append(items, idemSnapItem{mk: k, ent: eff})
				} else if cutoffMS < eff.expiresAtMS {
					items = append(items, idemSnapItem{mk: k, ent: eff})
				}
			}
			if len(st.entries) > 0 {
				hasAnyRemaining = true
			}
			st.mu.Unlock()
		}
		s.hasData.Store(hasAnyRemaining)

		if safeLSN > s.lastSnapLSN {
			metaTerm, metaHash, err := s.resolveWALMetaAtLSN(safeLSN, durableLSN, tipTerm, tipHash)
			if err != nil {
				return shard.CheckpointResult{Err: err}
			}
			if err := s.stageDiskSnapshotLocked(metaTerm, safeLSN, metaHash, items); err != nil {
				return shard.CheckpointResult{Err: err}
			}
			if s.rt.Closed() || s.rt.NeedsCatchup() || s.rt.Installing() ||
				s.rt.StageGen() != snapStageGen || s.rt.ResetGen() != snapResetGen ||
				(s.wal != nil && s.wal.ShardResetGen(s.shardID) != walResetGen) {
				_ = s.snapFS.Remove(idemSnapTmpFilename)
				if s.rt.Closed() {
					return shard.CheckpointResult{Err: engine.ErrEngineClosed}
				}
				return shard.CheckpointResult{Deferred: true}
			}
			if err := s.commitDiskSnapshotLocked(); err != nil {
				return shard.CheckpointResult{Err: err}
			}
			s.lastSnapLSN = safeLSN
		}
		return shard.CheckpointResult{CoveredLSN: s.lastSnapLSN}
	}

	// Pure in-memory (no SnapFS): sweep expired entries and report minLiveLSN-1
	// so the WAL retains records for any surviving live entry.
	var (
		minLiveLSN      uint64
		hasAnyRemaining bool
	)
	for i := range s.stripes {
		st := &s.stripes[i]
		st.mu.Lock()
		pruneLSN := s.versionPruneCutoff(safeLSN)
		for k, ent := range st.entries {
			eff, ok := effectiveCommittedIdemEntry(ent, safeLSN, true)
			if !ok {
				continue
			}
			if ent.walLSN <= safeLSN {
				if cutoffMS >= eff.expiresAtMS {
					if ent.walLSN <= pruneLSN {
						st.removeEntryLocked(k)
					}
					continue
				}
				if ent.prevs != nil && ent.walLSN <= pruneLSN {
					ent.prevs = nil
					st.entries[k] = ent
				}
			}
			if eff.walLSN > 0 && (minLiveLSN == 0 || eff.walLSN < minLiveLSN) {
				minLiveLSN = eff.walLSN
			}
		}
		if len(st.entries) > 0 {
			hasAnyRemaining = true
		}
		st.mu.Unlock()
	}
	s.hasData.Store(hasAnyRemaining)

	var covered uint64
	if minLiveLSN > 0 {
		covered = min(minLiveLSN-1, safeLSN)
	} else {
		covered = safeLSN
	}
	return shard.CheckpointResult{CoveredLSN: covered}
}

// -----------------------------------------------------------------------------
// Snapshot version pinning (retained for concurrent in-memory snapshots)
// -----------------------------------------------------------------------------

func effectiveCommittedIdemEntry(ent idemEntry, safeLSN uint64, trackCommit bool) (idemEntry, bool) {
	if !trackCommit || ent.walLSN <= safeLSN {
		return ent, true
	}
	for _, p := range ent.prevs {
		if p.walLSN <= safeLSN {
			return p, true
		}
	}
	return idemEntry{}, false
}

// idemPrevVersions returns the prevs list for an entry that replaces cur,
// keeping versions down to the newest one at or below pruneCutoffLSN so
// concurrent in-memory snapshots pinned at an earlier floor can read them.
func idemPrevVersions(cur idemEntry, pruneCutoffLSN uint64) []idemEntry {
	flat := cur
	flat.prevs = nil
	out := []idemEntry{flat}
	if cur.walLSN <= pruneCutoffLSN {
		return out
	}
	for _, p := range cur.prevs {
		out = append(out, p)
		if p.walLSN <= pruneCutoffLSN {
			break
		}
	}
	return out
}

func (s *IdemStore) recomputeMinSnapFloorLocked() {
	var minEncoded uint64
	for _, encoded := range s.activeSnapFloors {
		if minEncoded == 0 || encoded < minEncoded {
			minEncoded = encoded
		}
	}
	s.minSnapFloor.Store(minEncoded)
}

func encodeSnapFloor(lsn uint64) uint64 {
	if lsn == math.MaxUint64 {
		return math.MaxUint64
	}
	return lsn + 1
}

// pinSnapFloor pins a snapshot version floor before reading AppliedLSN so
// concurrent ReclaimWAL and overwrites retain older committed versions needed
// by an in-flight in-memory snapshot export.
func (s *IdemStore) pinSnapFloor() (uint64, func()) {
	const provisionalEncoded uint64 = 1 // encodes LSN 0
	s.snapFloorMu.Lock()
	s.activeSnapFloors = append(s.activeSnapFloors, provisionalEncoded)
	s.recomputeMinSnapFloorLocked()
	s.snapFloorMu.Unlock()

	safeLSN := s.rt.AppliedLSN()
	encoded := encodeSnapFloor(safeLSN)

	s.snapFloorMu.Lock()
	for i := len(s.activeSnapFloors) - 1; i >= 0; i-- {
		if s.activeSnapFloors[i] == provisionalEncoded {
			s.activeSnapFloors[i] = encoded
			break
		}
	}
	s.recomputeMinSnapFloorLocked()
	s.snapFloorMu.Unlock()

	return safeLSN, func() {
		s.snapFloorMu.Lock()
		for i, v := range s.activeSnapFloors {
			if v == encoded {
				s.activeSnapFloors[i] = s.activeSnapFloors[len(s.activeSnapFloors)-1]
				s.activeSnapFloors = s.activeSnapFloors[:len(s.activeSnapFloors)-1]
				break
			}
		}
		s.recomputeMinSnapFloorLocked()
		s.snapFloorMu.Unlock()
	}
}

func (s *IdemStore) versionPruneCutoff(safeLSN uint64) uint64 {
	if encoded := s.minSnapFloor.Load(); encoded > 0 {
		if floor := encoded - 1; floor < safeLSN {
			return floor
		}
	}
	return safeLSN
}

// -----------------------------------------------------------------------------
// Deterministic Apply (called exclusively on committed records by ListStaging)
// -----------------------------------------------------------------------------

func validateIdemWALPayload(payload []byte) error {
	op, _, _, _, _, err := decodeIdemWALPayload(payload)
	if err != nil {
		return err
	}
	if op != idemWALOpClaim && op != idemWALOpTombstone {
		return fmt.Errorf("%w: unknown idem WAL op %d", ErrInvalidMessage, op)
	}
	return nil
}

func (s *IdemStore) applyRecordMemory(rec wal.Record) error {
	_, _, err := s.applyRecordMemoryWithOutcome(rec)
	return err
}

func (s *IdemStore) applyRecordMemoryWithOutcome(rec wal.Record) (idemMapKey, idemApplyOutcome, error) {
	if rec.Type != wal.RecUpdateMeta {
		return idemMapKey{}, idemApplyOutcome{}, nil
	}
	if hook := s.applyHook.Load(); hook != nil && *hook != nil {
		if err := (*hook)(rec); err != nil {
			return idemMapKey{}, idemApplyOutcome{}, err
		}
	}
	op, accountID, key, runID, expiresAtMS, err := decodeIdemWALPayload(rec.Payload)
	if err != nil {
		return idemMapKey{}, idemApplyOutcome{}, err
	}
	mk := idemMapKey{accountID: accountID, key: key}
	st := &s.stripes[idemStripeIndex(accountID, key)]
	st.mu.Lock()
	defer st.mu.Unlock()

	cur, exists := st.entries[mk]
	inOverlay := exists
	snapPinned := s.minSnapFloor.Load() > 0
	if !exists && s.pebble != nil && snapPinned {
		cur, exists, inOverlay, err = st.readColdLocked(mk, s.pebble.get)
		if err != nil {
			return idemMapKey{}, idemApplyOutcome{}, err
		}
		snapPinned = s.minSnapFloor.Load() > 0
	}

	var (
		next idemEntry
		out  idemApplyOutcome
	)
	switch op {
	case idemWALOpClaim:
		next = idemEntry{
			runID:       runID,
			expiresAtMS: expiresAtMS,
			tombstoned:  false,
			walLSN:      rec.LSN,
		}
		out = idemApplyOutcome{
			runID:       runID,
			status:      IdemClaimCreated,
			expiresAtMS: expiresAtMS,
		}
	case idemWALOpTombstone:
		next = idemEntry{
			runID:       runID,
			expiresAtMS: expiresAtMS,
			tombstoned:  true,
			walLSN:      rec.LSN,
		}
		out = idemApplyOutcome{
			runID:       runID,
			status:      IdemClaimTombstone,
			expiresAtMS: expiresAtMS,
		}
	default:
		return idemMapKey{}, idemApplyOutcome{}, fmt.Errorf("%w: unknown idem WAL op %d", ErrInvalidMessage, op)
	}

	if exists && snapPinned {
		pruneLSN := s.versionPruneCutoff(s.rt.AppliedLSN())
		next.prevs = idemPrevVersions(cur, pruneLSN)
	}
	st.entries[mk] = next
	if !inOverlay {
		s.overlayCount.Add(1)
	}
	s.markHasData()
	return mk, out, nil
}

// -----------------------------------------------------------------------------
// Lifecycle methods delegating to *shard.Runtime
// -----------------------------------------------------------------------------

// FlushWAL forces an immediate Fdatasync of any buffered WAL records.
func (s *IdemStore) FlushWAL() error {
	return mapIdemShardErr(s.rt.FlushWAL())
}

// EscalateStuckFenced moves a fenced IdemStore that pins the shared WAL into
// NeedsCatchup and releases its WAL floor via shard.Runtime.
func (s *IdemStore) EscalateStuckFenced() (bool, error) {
	escalated, err := s.rt.EscalateStuckFenced()
	return escalated, mapIdemShardErr(err)
}

// ReclaimWAL sweeps expired committed entries, checkpoints idem.snap or Pebble
// SSTs, and advances the shared WAL reclaim floor via shard.Runtime.
func (s *IdemStore) ReclaimWAL() error {
	return s.ReclaimWALContext(context.Background())
}

// ReclaimWALContext performs WAL reclamation while honoring ctx cancellation
// and timeouts.
func (s *IdemStore) ReclaimWALContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if s.wal == nil {
		return nil
	}
	// a fenced follower drains too.  its WAL floor stops at the applied LSN.
	if !s.rt.NeedsCatchup() && !s.rt.Installing() && s.rt.UnhealthyError() == nil {
		if target := s.rt.CommittedLSN(); s.rt.AppliedLSN() < target {
			if err := s.drainCommittedToApplied(ctx, target); err != nil {
				return mapIdemShardErr(err)
			}
		}
	}
	return mapIdemShardErr(s.rt.ReclaimWAL(ctx))
}

// ApplyReplicated durably appends replicated WAL records for this shard and
// commits them.
func (s *IdemStore) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return s.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

// ApplyReplicatedWithCommit durably appends recs into the local WAL via
// shard.Runtime.AppendReplicated, advances the commit watermark up to
// min(leaderCommittedLSN, DurableLSN), and drains committed entries into
// stripes.
func (s *IdemStore) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if len(recs) > 0 {
		if err := s.rt.AppendReplicated(recs); err != nil {
			return mapIdemShardErr(err)
		}
	}
	if leaderCommittedLSN > 0 {
		s.rt.AdvanceCommit(leaderCommittedLSN)
		if target := s.rt.CommittedLSN(); target > 0 && !s.rt.NeedsCatchup() && !s.rt.Installing() {
			if err := s.applyCommittedUpTo(context.Background(), target); err != nil {
				return mapIdemShardErr(err)
			}
			if s.pebble != nil {
				s.maybePersistOverlay()
			}
		}
	}
	return nil
}

// StageReplicated validates recs against staging budget, appends them to the
// WAL without waiting for fsync, and stages them into ListStaging.
func (s *IdemStore) StageReplicated(recs []wal.Record) (shard.ReplicatedStage, error) {
	if s.rt.Closed() {
		return shard.ReplicatedStage{}, engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return shard.ReplicatedStage{}, err
	}
	st, err := s.rt.StageReplicated(recs)
	if err != nil {
		return shard.ReplicatedStage{}, mapIdemShardErr(err)
	}
	return st, nil
}

// WaitReplicatedDurable awaits WAL fsync durability for stage without holding
// Runtime.applyMu.
func (s *IdemStore) WaitReplicatedDurable(stage shard.ReplicatedStage) error {
	return mapIdemShardErr(s.rt.WaitReplicatedDurable(stage))
}

// CompleteReplicatedWithCommit finalizes runtime watermarks after
// WaitReplicatedDurable succeeds, advances the commit watermark under stage's
// generation/role guard, and drains committed entries into stripes.
func (s *IdemStore) CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if err := s.rt.CompleteReplicatedWithCommit(stage, leaderCommittedLSN); err != nil {
		return mapIdemShardErr(err)
	}
	if leaderCommittedLSN > 0 {
		if target := s.rt.CommittedLSN(); target > 0 && !s.rt.NeedsCatchup() && !s.rt.Installing() {
			if err := s.applyCommittedUpTo(context.Background(), target); err != nil {
				return mapIdemShardErr(err)
			}
			if s.pebble != nil {
				s.maybePersistOverlay()
			}
		}
	}
	return nil
}

// applyCommittedUpTo drains committed staged records into in-memory stripes up
// to target without writing wal.ckpt; IdemStore persists wal.ckpt before
// flushing Pebble/idem.snap in ReclaimWAL / persistCommitted.
func (s *IdemStore) applyCommittedUpTo(ctx context.Context, target uint64) error {
	if target == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for s.rt.AppliedLSN() < target {
		progressed, needRetry, err := s.rt.StepApplyUpTo(ctx, target)
		if err != nil {
			return err
		}
		if needRetry || !progressed {
			return nil
		}
	}
	return nil
}

// FlushPendingReplicated drains all committed staged records into stripes via
// shard.Runtime.
func (s *IdemStore) FlushPendingReplicated() error {
	return s.flushPendingOnce(context.Background())
}

func (s *IdemStore) flushPendingOnce(ctx context.Context) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if s.rt.NeedsCatchup() || s.rt.Installing() {
		return ErrNeedCatchup
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	target := s.rt.CommittedLSN()
	if target == 0 {
		return nil
	}
	if err := s.applyCommittedUpTo(ctx, target); err != nil {
		return mapIdemShardErr(err)
	}
	if s.pebble != nil {
		s.maybePersistOverlay()
	}
	return nil
}

// FlushPendingReplicatedContext waits for all committed staged records present
// on entry to apply while respecting ctx cancellation without aborting the
// shared flush for other waiters.
func (s *IdemStore) FlushPendingReplicatedContext(ctx context.Context) error {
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
	if s.rt.NeedsCatchup() || s.rt.Installing() {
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
		if s.rt.NeedsCatchup() || s.rt.Installing() {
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
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

// TruncateUnappliedSuffix discards uncommitted WAL and staged entries above
// anchorLSN via shard.Runtime.Truncate.
func (s *IdemStore) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	return mapIdemShardErr(s.rt.Truncate(anchorTerm, anchorLSN, anchorHash))
}

// TruncateWAL discards uncommitted WAL and staged entries above targetLSN via
// shard.Runtime.Truncate.
func (s *IdemStore) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	return mapIdemShardErr(s.rt.Truncate(targetTerm, targetLSN, targetHash))
}

// RebuildFromWAL drops uncommitted staged entries above maxLSN via
// shard.Runtime.RollbackOverlayOrCatchup. If committed/applied/persisted state
// already exceeds maxLSN, it writes install.inprogress, latches NeedsCatchup,
// and returns ErrNeedCatchup. When local snapshot/Pebble state is ahead of the
// WAL durable tip after a bounded truncate/reset (fork), it quarantines the
// ahead-of-WAL local state with cause="truncate", fork=true and clears local
// stripes while preserving install.inprogress, NeedsCatchup, and Fenced.
func (s *IdemStore) RebuildFromWAL(maxLSN uint64) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	err := s.rt.RollbackOverlayOrCatchup(maxLSN)
	if err == nil || !errors.Is(err, shard.ErrNeedsCatchup) || s.wal == nil {
		return mapIdemShardErr(err)
	}
	if qErr := s.quarantineForkIfAheadOfWAL(); qErr != nil {
		return mapIdemShardErr(errors.Join(err, qErr))
	}
	return mapIdemShardErr(err)
}

func (s *IdemStore) quarantineForkIfAheadOfWAL() error {
	if s.wal == nil {
		return nil
	}
	if err := s.wal.Flush(); err != nil {
		return err
	}
	walSt, _ := s.wal.ShardState(s.shardID)

	var quarantined bool
	reclaimErr := s.rt.WithReclaim(func() error {
		s.rt.PauseAndDrainApply()
		defer s.rt.ResumeApply()

		if s.pebble != nil {
			p := s.pebble
			memLSN := max(p.appliedMemLSN.Load(), p.persistedLSN.Load())
			if memLSN <= walSt.DurableLSN {
				return nil
			}
			p.writeMu.Lock()
			closeErr := p.closeDBLocked()
			p.writeMu.Unlock()
			if closeErr != nil {
				return closeErr
			}
			if err := s.quarantinePebbleLocked(memLSN, walSt.DurableLSN, true); err != nil {
				return err
			}
			if err := p.wipeLocal(); err != nil {
				return err
			}
			p.writeMu.Lock()
			db, t, l, h, openErr := p.openDB(false)
			if openErr != nil {
				p.writeMu.Unlock()
				return openErr
			}
			p.dbMu.Lock()
			p.db = db
			p.dbMu.Unlock()
			p.setMetaState(t, l, h)
			p.sweepCursor = nil
			p.hasPrimaryKeys.Store(false)
			p.writeMu.Unlock()

			s.clearAllStripes()
			s.clearAllKeyGates()
			s.lastSnapLSN = 0
			s.hasData.Store(false)
			quarantined = true
			return nil
		}

		if s.snapFS == nil {
			return nil
		}
		names, listErr := s.snapFS.List()
		if listErr != nil {
			return listErr
		}
		if !slices.Contains(names, idemSnapFilename) {
			return nil
		}
		_, snapLSN, _, _, readErr := s.readDiskSnapshotFileLocked(idemSnapFilename)
		if readErr != nil || snapLSN <= walSt.DurableLSN {
			return nil
		}
		if err := s.quarantineSnapLocked(snapLSN, walSt.DurableLSN, true); err != nil {
			return err
		}
		_ = s.snapFS.Remove(idemSnapTmpFilename)
		s.clearAllStripes()
		s.clearAllKeyGates()
		s.lastSnapLSN = 0
		s.hasData.Store(false)
		quarantined = true
		return nil
	})
	if reclaimErr != nil {
		return reclaimErr
	}
	if quarantined {
		if resetErr := s.rt.AppendShardReset(0, 0, 0); resetErr != nil {
			return resetErr
		}
	}
	return nil
}

// RebuildFromWALAll reconciles an existing open store with any on-disk install
// marker without advancing WAL checkpoints past persisted state.
func (s *IdemStore) RebuildFromWALAll() error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	var (
		marked bool
		err    error
	)
	if s.pebble != nil {
		marked, err = s.pebble.hasInstallMarker()
	} else if s.snapFS != nil {
		marked, err = (&idemMarkerEngine{idemShardEngine: s.engAdapter}).HasInstallMarker()
	}
	if err != nil {
		return err
	}
	if marked {
		if err := s.rt.WipeForInstall(); err != nil {
			return mapIdemShardErr(err)
		}
		return mapIdemShardErr(s.rt.AbortSnapshotInstall())
	}
	return s.rt.UnhealthyError()
}

// Fence immediately blocks new primary mutations, drains in-flight WAL staging
// calls, flushes the WAL, and returns (term, lastLSN, prefixHash).
func (s *IdemStore) Fence() (term, lastLSN, prefixHash uint64, err error) {
	term, lastLSN, prefixHash, err = s.rt.Fence()
	return term, lastLSN, prefixHash, mapIdemShardErr(err)
}

// Unfence sets the replication term and re-enables primary mutations unless
// NeedsCatchup or Installing is latched.
func (s *IdemStore) Unfence(term uint64) {
	_ = s.rt.Unfence(term)
}

// UnfenceFollower clears the fenced flag for a follower while keeping primary
// mutations blocked until the next Unfence.
func (s *IdemStore) UnfenceFollower(term uint64) {
	_ = s.rt.UnfenceFollower(term)
}

// IsFenced reports whether primary writes are currently fenced.
func (s *IdemStore) IsFenced() bool {
	if s.rt == nil {
		return true
	}
	return s.rt.Fenced()
}

// NeedsCatchup reports whether local state requires a full snapshot catchup.
func (s *IdemStore) NeedsCatchup() bool {
	if s.rt == nil {
		return false
	}
	return s.rt.NeedsCatchup()
}

// AppendTermBarrier durably appends a RecTermBarrier starting term on this
// shard's WAL stream via shard.Runtime.
func (s *IdemStore) AppendTermBarrier(term uint64) (uint64, error) {
	lsn, err := s.rt.AppendTermBarrier(term)
	return lsn, mapIdemShardErr(err)
}

// SetTerm updates the shard's current replication term.
func (s *IdemStore) SetTerm(term uint64) { s.rt.SetTerm(term) }

// Term returns the shard's current replication term.
func (s *IdemStore) Term() uint64 { return s.rt.Term() }

// AppliedLSN returns the highest WAL LSN applied to committed stripe state.
func (s *IdemStore) AppliedLSN() uint64 { return s.rt.AppliedLSN() }

// DurableLSN returns the highest WAL LSN durably persisted for this shard.
func (s *IdemStore) DurableLSN() uint64 {
	if s.wal == nil {
		return s.rt.DurableLSN()
	}
	if s.wal.PerShardLSN() {
		return s.wal.ShardDurableLSN(s.shardID)
	}
	return s.wal.DurableLSN()
}

// CommittedLSN returns the highest WAL LSN confirmed committed on this shard.
func (s *IdemStore) CommittedLSN() uint64 { return s.rt.CommittedLSN() }

// SetCommittedLSN monotonically advances the shard's committed LSN watermark
// without applying records or blocking on disk I/O.
func (s *IdemStore) SetCommittedLSN(lsn uint64) { s.rt.SetCommittedLSN(lsn) }

// WALState returns the shard's current (term, durableLSN, stagedLSN,
// prefixHash).
func (s *IdemStore) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	return s.rt.WALState()
}

// -----------------------------------------------------------------------------
// Legacy wire Snapshot / Restore helpers (routed through shard.Runtime)
// -----------------------------------------------------------------------------

// Snapshot serializes all unexpired committed idempotency claims and tombstones
// into a compact binary slice.
func (s *IdemStore) Snapshot() ([]byte, error) {
	return s.SnapshotUpTo(0)
}

// SnapshotUpTo verifies that committedLSN has reached at least minCommittedLSN
// and serializes all unexpired committed idempotency claims and tombstones.
func (s *IdemStore) SnapshotUpTo(minCommittedLSN uint64) ([]byte, error) {
	data, _, err := s.SnapshotUpToWithLSN(minCommittedLSN)
	return data, err
}

// SnapshotUpToWithLSN pins an active snapshot version floor before capturing
// safeLSN, verifies that committed/applied state has reached minCommittedLSN,
// and serializes all unexpired committed claims and tombstones as of actualSnapLSN.
func (s *IdemStore) SnapshotUpToWithLSN(minCommittedLSN uint64) ([]byte, uint64, error) {
	if s.rt.Closed() {
		return nil, 0, engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return nil, 0, err
	}
	trackCommit := s.rt.CommitTracking()
	if minCommittedLSN > 0 && trackCommit && s.rt.CommittedLSN() < minCommittedLSN {
		return nil, 0, fmt.Errorf("%w: idem committed lsn %d < snap lsn %d", ErrCatchupAborted, s.rt.CommittedLSN(), minCommittedLSN)
	}
	if target := s.rt.CommittedLSN(); target > s.rt.AppliedLSN() && !s.rt.NeedsCatchup() && !s.rt.Installing() {
		if err := s.drainCommittedToApplied(context.Background(), target); err != nil {
			return nil, 0, mapIdemShardErr(err)
		}
	}

	safeLSN, unpin := s.pinSnapFloor()
	defer unpin()
	if minCommittedLSN > 0 && trackCommit && safeLSN < minCommittedLSN {
		return nil, 0, fmt.Errorf("%w: idem committed lsn %d < snap lsn %d", ErrCatchupAborted, safeLSN, minCommittedLSN)
	}

	cutoffMS := s.sweepCutoffMS()
	w := newBinWriter(256)
	w.putUint32(idemSnapMagic)
	w.putUint8(idemSnapVersion)

	var (
		items       []idemSnapItem
		overlaySeen map[idemMapKey]struct{}
	)
	if s.pebble != nil {
		overlaySeen = make(map[idemMapKey]struct{})
	}
	for i := range s.stripes {
		st := &s.stripes[i]
		st.mu.RLock()
		for k, ent := range st.entries {
			if overlaySeen != nil {
				overlaySeen[k] = struct{}{}
			}
			eff, ok := effectiveCommittedIdemEntry(ent, safeLSN, true)
			if !ok || cutoffMS >= eff.expiresAtMS {
				continue
			}
			items = append(items, idemSnapItem{mk: k, ent: eff})
		}
		st.mu.RUnlock()
	}
	if s.pebble != nil {
		var err error
		items, err = s.appendPebbleSnapshotItems(items, overlaySeen, cutoffMS)
		if err != nil {
			return nil, 0, err
		}
	}

	sortIdemSnapItems(items)
	w.putUint32(uint32(len(items)))
	for _, it := range items {
		w.putString(it.mk.accountID)
		w.putString(it.mk.key)
		w.buf = append(w.buf, it.ent.runID[:]...)
		w.putInt64(it.ent.expiresAtMS)
		w.putBool(it.ent.tombstoned)
	}
	return w.buf, safeLSN, nil
}

// Restore replaces all idempotency state from a wire Snapshot blob using the
// unified shard.Runtime WipeForInstall -> stage -> ResetFromSnapshot lifecycle.
func (s *IdemStore) Restore(data []byte, term, snapLSN, prefixHash uint64) error {
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}

	items, err := decodeIdemWireSnapshot(data)
	if err != nil {
		return err
	}
	if s.pebble == nil && s.snapFS == nil && (len(items) > 0 || snapLSN > 0) {
		return fmt.Errorf("cluster: cannot restore idem shard %d snapshot (lsn=%d entries=%d) without SnapFS", s.shardID, snapLSN, len(items))
	}

	wasFenced := s.rt.Fenced()
	wasReplicaOnly := s.rt.ReplicaOnly()

	if err := s.rt.WipeForInstall(); err != nil {
		return mapIdemShardErr(err)
	}

	if s.pebble != nil {
		if err := s.stagePebbleRestoreLocked(items, term, snapLSN, prefixHash); err != nil {
			return mapIdemShardErr(err)
		}
	} else {
		if err := s.stageMemSnapshotRestoreLocked(term, snapLSN, prefixHash, items); err != nil {
			return mapIdemShardErr(err)
		}
	}

	if err := s.rt.ResetFromSnapshot(context.Background(), term, snapLSN, prefixHash); err != nil {
		return mapIdemShardErr(err)
	}

	// Preserve caller's original unfenced state on successful standalone Restore.
	if !wasFenced {
		if wasReplicaOnly {
			_ = s.rt.UnfenceFollower(term)
		} else {
			_ = s.rt.Unfence(term)
		}
	}
	return nil
}

func decodeIdemWireSnapshot(data []byte) ([]idemSnapItem, error) {
	if len(data) == 0 {
		return nil, nil
	}
	r := newBinReader(data)
	magic, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if magic != idemSnapMagic {
		return nil, fmt.Errorf("%w: bad idem snapshot magic 0x%x", ErrInvalidMessage, magic)
	}
	ver, err := r.getUint8()
	if err != nil {
		return nil, err
	}
	if ver != idemSnapVersion {
		return nil, fmt.Errorf("%w: unsupported idem snapshot version %d", ErrInvalidMessage, ver)
	}
	count, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if uint64(count) > uint64(r.remaining()/idemSnapMinItemBytes) || count > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible idem snapshot entry count %d (remaining=%d)", ErrInvalidMessage, count, r.remaining())
	}
	items := make([]idemSnapItem, 0, count)
	for range count {
		acct, err := r.getString()
		if err != nil {
			return nil, err
		}
		key, err := r.getString()
		if err != nil {
			return nil, err
		}
		if r.remaining() < 16 {
			return nil, fmt.Errorf("%w: truncated runID in idem snapshot", ErrInvalidMessage)
		}
		var runID ulid.ULID
		copy(runID[:], r.b[r.off:r.off+16])
		r.off += 16
		expMS, err := r.getInt64()
		if err != nil {
			return nil, err
		}
		tomb, err := r.getBool()
		if err != nil {
			return nil, err
		}
		items = append(items, idemSnapItem{
			mk: idemMapKey{accountID: acct, key: key},
			ent: idemEntry{
				runID:       runID,
				expiresAtMS: expMS,
				tombstoned:  tomb,
			},
		})
	}
	if err := r.checkExact(); err != nil {
		return nil, err
	}
	return items, nil
}

// -----------------------------------------------------------------------------
// On-disk idem.snap helpers & quarantine
// -----------------------------------------------------------------------------

// sortIdemSnapItems puts items in (accountID, key) order so two replicas with
// the same entries write identical idem.snap and Snapshot bytes.
func sortIdemSnapItems(items []idemSnapItem) {
	slices.SortFunc(items, func(a, b idemSnapItem) int {
		if c := cmp.Compare(a.mk.accountID, b.mk.accountID); c != 0 {
			return c
		}
		return cmp.Compare(a.mk.key, b.mk.key)
	})
}

func (s *IdemStore) stageDiskSnapshotLocked(term, snapLSN, prefixHash uint64, items []idemSnapItem) error {
	if s.snapFS == nil {
		return nil
	}
	buf := encodeIdemDiskSnapshot(term, snapLSN, prefixHash, items)

	f, err := s.snapFS.Open(idemSnapTmpFilename)
	if err != nil {
		return fmt.Errorf("cluster: open %s: %w", idemSnapTmpFilename, err)
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: truncate %s: %w", idemSnapTmpFilename, err)
	}
	if err := pwriteAllFile(f, buf, 0); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: write %s: %w", idemSnapTmpFilename, err)
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: sync %s: %w", idemSnapTmpFilename, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("cluster: close %s: %w", idemSnapTmpFilename, err)
	}
	if err := s.snapFS.SyncDir(); err != nil {
		return fmt.Errorf("cluster: sync dir for %s: %w", idemSnapTmpFilename, err)
	}
	return nil
}

func (s *IdemStore) commitDiskSnapshotLocked() error {
	if s.snapFS == nil {
		return nil
	}
	if err := s.snapFS.Rename(idemSnapTmpFilename, idemSnapFilename); err != nil {
		return fmt.Errorf("cluster: rename %s: %w", idemSnapFilename, err)
	}
	if err := s.snapFS.SyncDir(); err != nil {
		return fmt.Errorf("cluster: sync dir for %s: %w", idemSnapFilename, err)
	}
	return nil
}

func (s *IdemStore) snapMatchesWALResetLocked(term, snapLSN, prefixHash uint64) bool {
	if s.wal == nil || snapLSN == 0 {
		return false
	}
	if rst, ok := s.wal.ShardResetAnchor(s.shardID); ok && rst.LSN > 0 {
		return rst.Term == term && rst.LSN == snapLSN && rst.PrefixHash == prefixHash
	}
	return false
}

func (s *IdemStore) loadDiskSnapshotLocked() (term, snapLSN, prefixHash uint64, items []idemSnapItem, found bool, promotedTmp bool, err error) {
	if s.snapFS == nil {
		return 0, 0, 0, nil, false, false, nil
	}
	names, err := s.snapFS.List()
	if err != nil {
		return 0, 0, 0, nil, false, false, fmt.Errorf("cluster: list idem snap dir: %w", err)
	}
	if slices.Contains(names, idemSnapTmpFilename) {
		if s.wal != nil {
			tmpTerm, tmpLSN, tmpHash, tmpItems, tmpErr := s.readDiskSnapshotFileLocked(idemSnapTmpFilename)
			if tmpErr == nil {
				matchesWAL := false
				if walSt, ok := s.wal.ShardState(s.shardID); ok && walSt.LastTerm == tmpTerm && walSt.DurableLSN == tmpLSN && walSt.PrefixHash == tmpHash {
					matchesWAL = true
				} else if s.snapMatchesWALResetLocked(tmpTerm, tmpLSN, tmpHash) {
					matchesWAL = true
				}
				if matchesWAL {
					if err := s.commitDiskSnapshotLocked(); err != nil {
						return 0, 0, 0, nil, false, false, err
					}
					return tmpTerm, tmpLSN, tmpHash, tmpItems, true, true, nil
				}
			} else if !errors.Is(tmpErr, ErrInvalidMessage) {
				return 0, 0, 0, nil, false, false, tmpErr
			}
		}
		if err := s.snapFS.Remove(idemSnapTmpFilename); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, 0, 0, nil, false, false, fmt.Errorf("cluster: remove stale %s: %w", idemSnapTmpFilename, err)
		}
		if err := s.snapFS.SyncDir(); err != nil {
			return 0, 0, 0, nil, false, false, fmt.Errorf("cluster: sync dir after removing %s: %w", idemSnapTmpFilename, err)
		}
	}
	if !slices.Contains(names, idemSnapFilename) {
		return 0, 0, 0, nil, false, false, nil
	}
	term, snapLSN, prefixHash, items, err = s.readDiskSnapshotFileLocked(idemSnapFilename)
	if err != nil {
		return 0, 0, 0, nil, false, false, err
	}
	return term, snapLSN, prefixHash, items, true, false, nil
}

func (s *IdemStore) readDiskSnapshotFileLocked(filename string) (term, snapLSN, prefixHash uint64, items []idemSnapItem, err error) {
	f, err := s.snapFS.Open(filename)
	if err != nil {
		return 0, 0, 0, nil, fmt.Errorf("cluster: open %s: %w", filename, err)
	}
	defer func() { _ = f.Close() }()

	sz, err := f.Size()
	if err != nil {
		return 0, 0, 0, nil, fmt.Errorf("cluster: stat %s: %w", filename, err)
	}
	const minSnapBytes = 4 + 1 + 8 + 8 + 8 + 4 + 4
	if sz < minSnapBytes {
		return 0, 0, 0, nil, fmt.Errorf("%w: truncated %s (%d bytes)", ErrInvalidMessage, filename, sz)
	}
	buf := make([]byte, sz)
	n, err := f.Pread(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, 0, nil, fmt.Errorf("cluster: read %s: %w", filename, err)
	}
	if int64(n) != sz {
		return 0, 0, 0, nil, fmt.Errorf("%w: short read %s (%d < %d)", ErrInvalidMessage, filename, n, sz)
	}
	return decodeIdemDiskSnapshot(buf, filename)
}

func (s *IdemStore) quarantineSnapLocked(snapLSN, walLSN uint64, bounded bool) error {
	if s.snapFS == nil {
		return nil
	}
	names, err := s.snapFS.List()
	if err != nil {
		return err
	}
	if !slices.Contains(names, idemSnapFilename) {
		return nil
	}
	level, cause := slog.LevelError, "wal_lost_or_damaged"
	if bounded {
		cause = "truncate"
	} else if s.wal != nil {
		if rst, ok := s.wal.ShardResetAnchor(s.shardID); ok && rst.LSN == walLSN {
			level, cause = slog.LevelInfo, "reset"
		}
	}
	return sys.QuarantineFileWithLogger(s.snapFS, idemSnapFilename, snapLSN, s.clock.Now(), s.log(), level,
		"cause", cause, "fork", bounded, "shard_id", s.shardID, "snapshot_lsn", snapLSN, "wal_durable_lsn", walLSN)
}

func (s *IdemStore) clearAllStripes() {
	for i := range s.stripes {
		st := &s.stripes[i]
		st.mu.Lock()
		clear(st.entries)
		for k := range st.coldReads {
			st.noteColdChangeLocked(k, nil)
		}
		st.mu.Unlock()
	}
	s.overlayCount.Store(0)
}

// WipeDiskSnapshot removes persisted on-disk idempotency snapshot files
// (idem.snap and idem.snap.tmp or Pebble DB files) so a decommissioned shard
// cannot reload stale state if re-assigned to this node later.
func (s *IdemStore) WipeDiskSnapshot() error {
	return s.Restore(nil, 0, 0, 0)
}

func (s *IdemStore) wipeDiskSnapshot(reopen bool) error {
	return s.rt.WithReclaim(func() error {
		if s.pebble != nil {
			return s.wipeDiskSnapshotPebbleLocked(reopen)
		}
		if s.snapFS == nil {
			return nil
		}
		err := s.removeDiskSnapshotsLocked()
		s.lastSnapLSN = 0
		return err
	})
}

// Close stops the Pebble overlay flusher (if active) and closes the underlying
// *shard.Runtime, draining all in-flight operations and unregistering from the
// shared WAL coordinator without closing the shared WAL.
func (s *IdemStore) Close() error {
	if s.pebble != nil {
		s.pebble.stopFlusher()
	}
	return s.rt.Close()
}

func encodeIdemWALPayload(op uint8, accountID, key string, runID ulid.ULID, expiresAtMS int64) []byte {
	w := newBinWriter(33 + len(accountID) + len(key))
	w.putUint8(op)
	w.putString(accountID)
	w.putString(key)
	w.buf = append(w.buf, runID[:]...)
	w.putInt64(expiresAtMS)
	return w.buf
}

func decodeIdemWALPayload(b []byte) (op uint8, accountID, key string, runID ulid.ULID, expiresAtMS int64, err error) {
	if len(b) < 25 {
		return 0, "", "", ulid.ULID{}, 0, fmt.Errorf("%w: truncated idem WAL payload", ErrInvalidMessage)
	}
	r := newBinReader(b)
	if op, err = r.getUint8(); err != nil {
		return 0, "", "", ulid.ULID{}, 0, err
	}
	if accountID, err = r.getString(); err != nil {
		return 0, "", "", ulid.ULID{}, 0, err
	}
	if key, err = r.getString(); err != nil {
		return 0, "", "", ulid.ULID{}, 0, err
	}
	if r.remaining() < 24 {
		return 0, "", "", ulid.ULID{}, 0, fmt.Errorf("%w: truncated idem WAL entry", ErrInvalidMessage)
	}
	copy(runID[:], r.b[r.off:r.off+16])
	r.off += 16
	expiresAtMS = int64(binary.LittleEndian.Uint64(r.b[r.off : r.off+8]))
	r.off += 8
	if err := r.checkExact(); err != nil {
		return 0, "", "", ulid.ULID{}, 0, err
	}
	return op, accountID, key, runID, expiresAtMS, nil
}
