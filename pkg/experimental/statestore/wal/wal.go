package wal

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

var (
	// ErrWALHalted is latched on the first durability I/O error (Pwrite,
	// Fdatasync, or SyncDir). Because Linux fsyncgate clears dirty page bits on
	// a failed fdatasync, retrying fdatasync would return nil while silently
	// losing data on crash; callers must close and reopen/recover from disk.
	ErrWALHalted = errors.New("statestore/wal: halted after durability I/O error")
	// ErrWALClosed is returned when operating on a closed WAL.
	ErrWALClosed = errors.New("statestore/wal: closed")
	// ErrReplayLimit means the shard range exceeds the scan limits.  no segment is pinned or read.
	ErrReplayLimit = errors.New("statestore/wal: shard replay exceeds scan limits")
	// ErrReplayPaused leaves the next batch unread so the cursor can resume.
	ErrReplayPaused = errors.New("statestore/wal: shard replay paused")
	// ErrNonMonotonicLSN is returned when a caller-assigned LSN is not strictly
	// greater than the WAL's last assigned LSN.
	ErrNonMonotonicLSN = errors.New("statestore/wal: non-monotonic LSN")
	// ErrPrefixHashMismatch is returned when a caller-supplied PrefixHash does
	// not match the expected per-shard hash chain.
	ErrPrefixHashMismatch = errors.New("statestore/wal: prefix hash mismatch")
	// ErrInvalidRecord is returned when a Record has invalid fields (e.g. Type == 0).
	ErrInvalidRecord = errors.New("statestore/wal: invalid record")
	// ErrCorruptSegment is returned when a durable segment header is corrupt.
	ErrCorruptSegment = errors.New("statestore/wal: corrupt segment")
	// ErrCorruptBatch is returned when a batch frame fails CRC32C, LZ4, or
	// framing validation during replay or recovery of a durable segment.
	ErrCorruptBatch = errors.New("statestore/wal: corrupt batch")
	// ErrStaleTerm is returned when a record's Term is below its shard's
	// LastTerm.  Without this check, a deposed primary can write after a
	// newer term has started on the shard.
	ErrStaleTerm = errors.New("statestore/wal: term below shard last term")
	// ErrInvalidTermBarrier is returned when a RecTermBarrier does not start
	// a new term directly after the shard's last record.  See AppendTermBarrier.
	ErrInvalidTermBarrier = errors.New("statestore/wal: invalid term barrier")
	// ErrTruncateBelowCommitted is returned when AppendShardTruncate targets
	// an LSN below the commit point persisted in wal.ckpt or recorded in
	// memory.  cold blocks and aux segments can store state up to that point,
	// so the truncate is not written and the shard needs a full catchup.
	ErrTruncateBelowCommitted = errors.New("statestore/wal: truncate below persisted commit point")
)

// lockName is the sys.Locker lock that Open takes on its FileStore.
const lockName = "wal.lock"

// Option configures a WAL instance.
type Option func(*walConfig)

type walConfig struct {
	clock            sys.Clock
	logger           *slog.Logger
	segmentBytes     int64
	maxBatchBytes    int
	lz4Enabled       bool
	lz4MaxBatchBytes int
	walDelay         time.Duration
	perShardLSN      bool
	disableSync      bool
}

func defaultConfig() walConfig {
	return walConfig{
		clock:            nil, // resolved to sys.NewRealClock() in Open
		segmentBytes:     DefaultSegmentBytes,
		maxBatchBytes:    DefaultMaxBatchBytes,
		lz4Enabled:       true,
		lz4MaxBatchBytes: DefaultLZ4MaxBatchBytes,
		// Keep WALDelay=0 by default (immediate per-batch fsync) so single-writer
		// latency stays low, SimClock tests remain deterministic, and callers opt
		// into group-commit batching explicitly via WithWALDelay.
		walDelay: 0,
	}
}

// WithClock injects a sys.Clock (defaults to sys.NewRealClock()).
func WithClock(c sys.Clock) Option {
	return func(cfg *walConfig) {
		if c != nil {
			cfg.clock = c
		}
	}
}

// WithLogger injects a *slog.Logger (defaults to slog.Default() when nil).
func WithLogger(l *slog.Logger) Option {
	return func(cfg *walConfig) {
		cfg.logger = l
	}
}

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

// Logger returns the WAL's configured logger, falling back to slog.Default().
func (w *WAL) Logger() *slog.Logger {
	if w == nil {
		return slog.Default()
	}
	return defaultLogger(w.logger)
}

// WithSegmentBytes sets the target byte size at which an active WAL segment
// seals and rotates. Defaults to 64 MiB (DefaultSegmentBytes).
func WithSegmentBytes(n int64) Option {
	return func(cfg *walConfig) {
		if n <= 0 {
			cfg.segmentBytes = DefaultSegmentBytes
			return
		}
		if n > maxSegmentBytes {
			n = maxSegmentBytes
		}
		cfg.segmentBytes = n
	}
}

// WithMaxBatchBytes sets the pending buffer threshold (in raw record bytes)
// that triggers an immediate flush when T_wal > 0. Defaults to 512 KiB.
func WithMaxBatchBytes(n int) Option {
	return func(cfg *walConfig) {
		if n <= 0 {
			cfg.maxBatchBytes = DefaultMaxBatchBytes
			return
		}
		if n > maxDecodableBatchRawBytes {
			n = maxDecodableBatchRawBytes
		}
		cfg.maxBatchBytes = n
	}
}

// WithLZ4 enables or disables LZ4 block compression of batch frames (default true).
func WithLZ4(enabled bool) Option {
	return func(cfg *walConfig) {
		cfg.lz4Enabled = enabled
	}
}

// WithLZ4MaxBatchBytes sets the maximum raw batch size (in bytes) eligible for
// LZ4 compression. Larger batches are written uncompressed directly to keep
// single-threaded WAL flush latency bounded (default DefaultLZ4MaxBatchBytes = 1 MiB).
func WithLZ4MaxBatchBytes(n int) Option {
	return func(cfg *walConfig) {
		if n <= 0 {
			cfg.lz4MaxBatchBytes = DefaultLZ4MaxBatchBytes
			return
		}
		if n > maxDecodableBatchRawBytes {
			n = maxDecodableBatchRawBytes
		}
		cfg.lz4MaxBatchBytes = n
	}
}

// WithWALDelay configures the initial T_wal group-commit delay.
// Default 0 performs an immediate Fdatasync on every Append/AppendBatch.
func WithWALDelay(d time.Duration) Option {
	return func(cfg *walConfig) {
		if d < 0 {
			d = 0
		}
		cfg.walDelay = d
	}
}

// WithStripes is retained as a backwards-compatible no-op option. The WAL
// always writes to a single unified segment stream so global LSN prefix
// durability, single-fsync group commit, and atomic reclamation are preserved.
func WithStripes(int) Option {
	return func(*walConfig) {}
}

// WithPerShardLSN enables independent per-shard monotonic LSN streams within a
// shared WAL. When false (default), a single global monotonic LSN sequence is
// enforced across all shards.
func WithPerShardLSN(enabled bool) Option {
	return func(cfg *walConfig) {
		cfg.perShardLSN = enabled
	}
}

// WithDisableSync disables Fdatasync and SyncDir calls on the WAL (default
// false, keeping full fsync durability by default). Only use for purely
// ephemeral temporary WALs (such as catchup staging) where data is discarded
// on failure and does not require crash durability.
func WithDisableSync(disable bool) Option {
	return func(cfg *walConfig) {
		cfg.disableSync = disable
	}
}

// StagedAppend identifies the WAL record and LSN that AppendStaged put in
// memory.  release shard and index locks before calling WaitDurable so a slow
// flush does not block other work that needs those locks.  wait for success
// before reporting the append as durable.
type StagedAppend struct {
	LSN          uint64
	Term         uint64
	PrefixHash   uint64
	seq          uint64
	done         <-chan struct{}
	needWait     bool
	waitForBatch bool
}

// FsyncDurationBoundsUS lists the 15 explicit upper bounds (in microseconds)
// for Stats.FsyncDurationBuckets and WAL.DrainFsyncDurationBuckets, matching
// metrics.StatestoreLatencyBoundaries. Bucket i counts observations with
// duration <= FsyncDurationBoundsUS[i] (and > previous bound); bucket 15
// contains overflow observations (> 5_000_000 us).
var FsyncDurationBoundsUS = [15]int64{
	25, 50, 100, 250, 500,
	1_000, 2_500, 5_000, 10_000, 25_000, 50_000,
	100_000, 250_000, 1_000_000, 5_000_000,
}

func fsyncDurationBucket(us int64) int {
	for i, bound := range FsyncDurationBoundsUS {
		if us <= bound {
			return i
		}
	}
	return len(FsyncDurationBoundsUS)
}

// ReclaimBlocker identifies the first segment that the last reclaim pass
// could not remove.  recovery needs all segments after it.
type ReclaimBlocker struct {
	Reason    string `json:"reason"`
	SegmentID uint64 `json:"segment_id"`
	ShardID   uint32 `json:"shard_id"`
	MaxLSN    uint64 `json:"max_lsn"`
	SafeLSN   uint64 `json:"safe_lsn"`
}

// Stats reports WAL operational and conservation metrics.
type Stats struct {
	Segments             int
	ActiveSegments       int
	SealedSegments       int
	SealedMaxLSN         uint64
	PinnedSegments       int64
	ReclaimBlockedBy     ReclaimBlocker `json:"reclaim_blocked_by,omitzero"`
	DurableLSN           uint64
	StagedLSN            uint64
	OldestRetainedLSN    uint64
	PendingRecords       int
	PendingBytes         int
	BatchesWritten       int64
	LZ4Batches           int64
	RawBatches           int64
	RecordsWritten       int64
	RawBytesWritten      int64
	DiskBytesWritten     int64
	CurrentDiskBytes     int64
	ReclaimedSegments    int64
	FsyncDurationBuckets [16]uint64
	LastFsyncUS          int64
	MaxFsyncUS           int64
	Halted               bool
	HaltErr              string
	FsyncErrors          uint64
	WriteErrors          uint64
	RotateErrors         uint64
	CheckpointErrors     uint64
	ReclaimErrors        uint64
	ForgetErrors         uint64
}

type segmentMeta struct {
	id            uint64
	name          string
	file          sys.File // non-nil only for the active unsealed segment
	sealed        bool
	hasShardReset bool   // true if any batch in this segment contains RecShardReset or RecShardTruncate
	sealNonce     uint64 // per-segment random nonce, salted with SegmentID into FooterCRC32C
	dataOff       int64  // offset of the first batch frame, after the shard states
	writeOff      int64  // active segment next write offset
	dataEndOff    int64  // sealed segment end of batch frames (== footer offset)
	fileSize      int64  // total file size in bytes
	minLSN        uint64
	maxLSN        uint64
	recordCount   uint32

	// shardSpans is populated for active unsealed segments; sortedSpans is
	// sorted ascending by ShardID for sealed segments.
	shardSpans  map[uint32]*ShardSpan
	sortedSpans []ShardSpan

	// shardBytes tracks per-shard on-disk WAL bytes attributed to this segment
	// (exact on live/scanned segments, record-count proportional on sealed
	// footer-loaded segments). Guarded by WAL.mu.
	shardBytes map[uint32]int64

	// committed tracks the highest per-shard commit watermark piggybacked onto
	// batches in this segment (nil when none). Retained on sealed segments so
	// reclaim persists wal.ckpt before deleting any segment that contains a commit
	// watermark above wal.ckpt.
	committed map[uint32]uint64

	// Off-lock replay reference counting guarded by WAL.mu.
	pinCount      int
	deferredClose sys.File
}

// shardResetLoc records the physical position and baseline LSN of a shard's
// most recent durable RecShardReset so replay ignores stale records written
// physically before it, recovery clamps stale pre-reset checkpoints, and
// reclamation can drop segments strictly older than segID.
type shardResetLoc struct {
	segID    uint64
	batchOff int64
	recIdx   int
	baseLSN  uint64
}

// shardTruncateRule records the physical position and target LSN of a durable
// RecShardTruncate so replay skips earlier records for that shard with
// LSN > targetLSN while preserving all earlier records with LSN <= targetLSN.
type shardTruncateRule struct {
	segID     uint64
	batchOff  int64
	recIdx    int
	targetLSN uint64
	target    ShardState
}

// isAfter reports whether r is physically strictly after (segID, batchOff, recIdx).
func (r shardTruncateRule) isAfter(segID uint64, batchOff int64, recIdx int) bool {
	if segID != r.segID {
		return segID < r.segID
	}
	if batchOff != r.batchOff {
		return batchOff < r.batchOff
	}
	return recIdx < r.recIdx
}

func isTruncatedByRules(rules []shardTruncateRule, segID uint64, batchOff int64, recIdx int, lsn uint64) bool {
	for i := range rules {
		if rules[i].isAfter(segID, batchOff, recIdx) && lsn > rules[i].targetLSN {
			return true
		}
	}
	return false
}

// updateShardSpan keeps the last batch offset and size together so replay
// charges the full batch after a truncate.  a reset starts a new span so
// earlier LSNs cannot block reclaim.
func updateShardSpan(spans map[uint32]*ShardSpan, off int64, batchBytes uint32, rec *Record) {
	sp := spans[rec.ShardID]
	if sp == nil || rec.Type == RecShardReset {
		sp = &ShardSpan{
			ShardID:  rec.ShardID,
			FirstOff: uint32(off),
			MinLSN:   rec.LSN,
			MaxLSN:   rec.LSN,
		}
		spans[rec.ShardID] = sp
	} else {
		sp.MinLSN = min(sp.MinLSN, rec.LSN)
		if rec.Type == RecShardTruncate {
			sp.MaxLSN = min(sp.MaxLSN, rec.LSN)
		} else {
			sp.MaxLSN = max(sp.MaxLSN, rec.LSN)
		}
	}
	sp.LastOff = uint32(off)
	sp.LastBatchBytes = batchBytes
	sp.RecordCount++
	sp.LastTerm = rec.Term
	sp.LastPrefixHash = rec.PrefixHash
}

func resetTargetCkpt(newLSN uint64) uint64 {
	if newLSN == 0 {
		return 0
	}
	if newLSN < math.MaxUint64 {
		return newLSN + 1
	}
	return math.MaxUint64
}

func (s *segmentMeta) findSpan(shardID uint32) (ShardSpan, bool) {
	if s.sealed {
		idx := sort.Search(len(s.sortedSpans), func(i int) bool {
			return s.sortedSpans[i].ShardID >= shardID
		})
		if idx < len(s.sortedSpans) && s.sortedSpans[idx].ShardID == shardID {
			return s.sortedSpans[idx], true
		}
		return ShardSpan{}, false
	}
	sp, ok := s.shardSpans[shardID]
	if !ok {
		return ShardSpan{}, false
	}
	return *sp, true
}

const (
	// walScratchMaxCap caps idle heap retained by reusable WAL staging and
	// batch-encoding scratch buffers after flushing; oversized bursts (e.g. a
	// 16 MiB step) are released immediately on flush instead of pinning heap.
	walScratchMaxCap = 2 << 20
	walPendingMaxCap = 4096
	// walInlineArenaThreshold is the maximum payload size copied into the
	// reusable pendingArena under w.mu. Payloads above this threshold are
	// cloned and hashed before acquiring w.mu to keep the time under the lock short and
	// prevent multi-MiB payloads from ballooning pendingArena.
	walInlineArenaThreshold = 4 << 10
)

// WAL writes CRC32C-checked segments with optional LZ4 compression through
// sys.FileStore.  sealed segments keep per-shard index footers so startup can
// find record ranges without scanning their payloads.  the configurable
// group-commit delay lets writes share one flush, but AppendTermBarrier syncs
// immediately so the start of the new term survives a restart.
type WAL struct {
	mu                 lockrank.WALMutex
	leaderCond         *sync.Cond
	flushing           bool
	reclaiming         bool
	inFlightMaxSeq     uint64
	inFlightCommits    []checkpointEntry
	inFlightDone       <-chan struct{}
	inFlightCommitOnly bool
	activeReplays      int
	closing            bool

	fs               sys.FileStore
	lock             io.Closer // lockName on fs, nil when fs is not a sys.Locker
	clock            sys.Clock
	logger           *slog.Logger
	segmentBytes     int64
	maxBatchBytes    int
	lz4Enabled       bool
	lz4MaxBatchBytes int
	perShardLSN      bool
	disableSync      bool
	walDelayNS       atomic.Int64

	segments  []*segmentMeta
	active    *segmentMeta
	nextSegID uint64

	durableLSN         uint64
	durableLSNAtomic   atomic.Uint64
	stagedLSN          uint64
	durableSeq         uint64
	durableSeqAtomic   atomic.Uint64
	stagedSeq          uint64
	oldestRetainedLSN  uint64
	durableShards      map[uint32]ShardState
	stagedShards       map[uint32]ShardState
	shardResetPos      map[uint32]shardResetLoc
	shardResetAnchors  map[uint32]Record
	shardResetGen      map[uint32]uint64
	shardTruncates     map[uint32][]shardTruncateRule
	shardRetainedBytes map[uint32]int64
	forgotten          map[uint32]uint64 // shardID -> durable/staged LSN at forget time

	pending             []Record
	pendingArena        []byte
	pendingPooled       []*[]byte
	stripeCount         int
	detachedBytes       int
	pendingBytes        int
	pendingBytesAtomic  atomic.Int64
	pendingDone         chan struct{}
	pendingAutoCommits  map[uint32]uint64
	pendingLeaderWaiter bool
	firstPendingMono    time.Duration
	recyclePending      []Record
	recycleArena        []byte
	recyclePooled       []*[]byte
	encScratch          batchEncoderScratch

	flushTimer sys.Timer
	timerGen   uint64

	pinnedSegments    int64
	reclaimBlockedBy  ReclaimBlocker
	batchesWritten    int64
	lz4Batches        int64
	rawBatches        int64
	recordsWritten    int64
	rawBytesWritten   int64
	diskBytesWritten  int64
	reclaimedSegments int64

	// Lock-free fsync duration histogram (15 explicit bounds + 1 overflow).
	// fsyncBucketsCum feeds Stats() cumulatively while fsyncBucketsDelta is
	// atomically drained by DrainFsyncDurationBuckets() for periodic OTel export.
	fsyncBucketsCum   [16]atomic.Uint64
	fsyncBucketsDelta [16]atomic.Uint64
	lastFsyncUS       atomic.Int64
	maxFsyncUS        atomic.Int64
	windowMaxFsyncUS  atomic.Int64

	halted       bool
	haltedAtomic atomic.Bool
	haltErr      error
	haltErrStr   string
	closed       bool
	closedAtomic atomic.Bool

	fsyncErrors      atomic.Uint64
	writeErrors      atomic.Uint64
	rotateErrors     atomic.Uint64
	checkpointErrors atomic.Uint64
	reclaimErrors    atomic.Uint64
	forgetErrors     atomic.Uint64

	// ckptMu serializes SetCheckpoint, PersistCommittedLSN,
	// PersistCommittedAll, and Close, and is locked before mu. File I/O for
	// wal.ckpt runs without mu so appends do not wait for that I/O.
	ckptMu sync.Mutex
	ckpts  map[uint32]uint64

	// commitMu is a leaf lock protecting committed, persistedCommitted,
	// ckptCommitted, and dirtyCommitted. Lock order: ckptMu -> mu -> commitMu
	// (commitMu is never held across I/O).
	commitMu               sync.RWMutex
	committed              map[uint32]uint64
	persistedCommitted     map[uint32]uint64
	ckptCommitted          map[uint32]uint64
	dirtyCommitted         map[uint32]struct{}
	dirtyCommitScanEntries atomic.Int64
}

type segFileInfo struct {
	id   uint64
	name string
}

// Open opens or recovers a WAL, using per-shard index footers to load sealed
// segments without scanning their payloads.  it scans the active or partly
// sealed trailing segment, cuts a torn tail, and rewrites recovered pages
// before Fdatasync so bytes left in the Linux page cache after a failed sync
// reach disk before appends resume.  on a sys.Locker filesystem, Open keeps
// wal.lock until Close and a second Open returns an error wrapping
// sys.ErrLocked so two writers cannot overwrite each other's segments.
func Open(fs sys.FileStore, opts ...Option) (_ *WAL, err error) {
	if fs == nil {
		return nil, errors.New("statestore/wal: nil FileStore")
	}
	cfg := defaultConfig()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.clock == nil {
		cfg.clock = sys.NewRealClock()
	}

	var lock io.Closer
	if l, ok := fs.(sys.Locker); ok {
		if lock, err = l.Lock(lockName); err != nil {
			return nil, fmt.Errorf("statestore/wal: another WAL is open on this directory: %w", err)
		}
		defer func() {
			if err != nil {
				_ = lock.Close()
			}
		}()
	}

	names, err := fs.List()
	if err != nil {
		return nil, fmt.Errorf("statestore/wal: list segments: %w", err)
	}

	var segFiles []segFileInfo
	hasCheckpoint := false
	for _, name := range names {
		if name == stripeManifest || name == stripeTmp || strings.HasPrefix(name, "wal-striped-") {
			return nil, fmt.Errorf("%w: striped WAL file %q cannot be opened with 1 stripe; pass matching --wal-stripes", ErrCorruptSegment, name)
		}
		if strings.HasPrefix(name, "wal-s") {
			return nil, fmt.Errorf("%w: legacy striped WAL file %q is unsupported", ErrCorruptSegment, name)
		}
		if id, ok := parseSegmentFilename(name); ok {
			segFiles = append(segFiles, segFileInfo{id: id, name: name})
		}
		hasCheckpoint = hasCheckpoint || name == checkpointFilename
	}
	sort.Slice(segFiles, func(i, j int) bool {
		return segFiles[i].id < segFiles[j].id
	})

	w := &WAL{
		fs:                 fs,
		lock:               lock,
		clock:              cfg.clock,
		logger:             cfg.logger,
		segmentBytes:       cfg.segmentBytes,
		maxBatchBytes:      cfg.maxBatchBytes,
		lz4Enabled:         cfg.lz4Enabled,
		lz4MaxBatchBytes:   cfg.lz4MaxBatchBytes,
		perShardLSN:        cfg.perShardLSN,
		disableSync:        cfg.disableSync,
		nextSegID:          1,
		durableShards:      make(map[uint32]ShardState),
		stagedShards:       make(map[uint32]ShardState),
		shardResetPos:      make(map[uint32]shardResetLoc),
		shardResetAnchors:  make(map[uint32]Record),
		shardResetGen:      make(map[uint32]uint64),
		shardTruncates:     make(map[uint32][]shardTruncateRule),
		shardRetainedBytes: make(map[uint32]int64),
		forgotten:          make(map[uint32]uint64),
		ckpts:              make(map[uint32]uint64),
		committed:          make(map[uint32]uint64),
		persistedCommitted: make(map[uint32]uint64),
		ckptCommitted:      make(map[uint32]uint64),
		dirtyCommitted:     make(map[uint32]struct{}),
	}
	w.leaderCond = sync.NewCond(&w.mu)
	w.walDelayNS.Store(int64(cfg.walDelay))

	// Validate wal.ckpt before recovering segments so a newer/corrupt
	// checkpoint file fails closed without truncating or removing any segment.
	var (
		ckptEntries   []checkpointEntry
		ckptCommits   []checkpointEntry
		ckptForgotten []checkpointEntry
	)
	if hasCheckpoint {
		ckptEntries, ckptCommits, ckptForgotten, err = w.readCheckpointFile()
		if err != nil {
			return nil, err
		}
	}

	hasOriginSegment := len(segFiles) > 0 && segFiles[0].id == 1
	var prevSegID uint64
	syncedDir := false
	for i, sf := range segFiles {
		if prevSegID > 0 && sf.id != prevSegID+1 {
			_ = w.closeActiveHandle()
			return nil, fmt.Errorf("%w: non-contiguous segment %s after %s", ErrCorruptSegment, sf.name, segmentFilename(prevSegID))
		}
		isLast := i == len(segFiles)-1
		if err := w.recoverSegment(sf, isLast, i > 0, hasOriginSegment, &syncedDir); err != nil {
			_ = w.closeActiveHandle()
			return nil, err
		}
		prevSegID = sf.id
	}
	if hasCheckpoint {
		if err := w.applyCheckpoint(ckptEntries, ckptCommits, ckptForgotten, &syncedDir); err != nil {
			_ = w.closeActiveHandle()
			return nil, err
		}
		if !syncedDir {
			if err := w.syncDir(); err != nil {
				_ = w.closeActiveHandle()
				return nil, fmt.Errorf("statestore/wal: sync dir after loading %s: %w", checkpointFilename, err)
			}
			syncedDir = true
		}
	}

	w.durableLSNAtomic.Store(w.durableLSN)
	w.stagedLSN = w.durableLSN
	for shardID, st := range w.durableShards {
		w.stagedShards[shardID] = st
	}
	w.recomputeOldestRetainedLSNLocked()

	return w, nil
}

// PerShardLSN reports whether this WAL enforces independent monotonic LSN
// streams per shard instead of a single global LSN sequence.
func (w *WAL) PerShardLSN() bool { return w.perShardLSN }

// Stripes returns 1; the WAL always writes to a single unified segment stream.
func (w *WAL) Stripes() int { return 1 }

// IsStriped returns false; the WAL always writes to a single unified segment stream.
func (w *WAL) IsStriped() bool { return false }

func (w *WAL) closeActiveHandle() error {
	if w.active != nil && w.active.file != nil {
		err := w.active.file.Close()
		w.active.file = nil
		return err
	}
	return nil
}

func (w *WAL) recoverSegment(sf segFileInfo, isLast, hasPriorSegment, hasOriginSegment bool, syncedDir *bool) error {
	f, err := w.fs.Open(sf.name)
	if err != nil {
		return fmt.Errorf("statestore/wal: open %s: %w", sf.name, err)
	}

	size, err := f.Size()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("statestore/wal: stat %s: %w", sf.name, err)
	}

	hdr, headerValid, hdrErr := readSegmentHeader(f, sf.id, size)
	if hdrErr != nil {
		// A CRC-valid segment header with an unsupported version or unknown
		// flags was written by a newer format; fail closed and never treat it
		// as an orphan segment to delete.
		_ = f.Close()
		return fmt.Errorf("%w: %s: %v", ErrCorruptSegment, sf.name, hdrErr)
	}
	if !headerValid {
		// A trailing segment after a prior segment with no valid batch is an
		// orphan left by a crash mid-rotation. A post-Reclaim sole remaining
		// active segment always carries at least one shard state (size >=
		// SegmentHeaderSize + shardStateSize), so any sole segment with
		// size <= SegmentHeaderSize is an incomplete initial-creation orphan
		// (e.g. ENOSPC during header write). Any larger sole segment with a
		// corrupt header contains BaseLSN and per-shard LastTerm floors and must
		// fail closed.
		orphan := (hasPriorSegment && isLast && (size <= SegmentHeaderSize || !hasValidBatchAfter(f, sf.id, SegmentHeaderSize, size, w.durableLSN, w.perShardLSN))) ||
			(!hasPriorSegment && isLast && size <= SegmentHeaderSize)
		_ = f.Close()
		if orphan {
			if rmErr := w.fs.Remove(sf.name); rmErr != nil {
				return fmt.Errorf("statestore/wal: remove orphan trailing segment %s: %w", sf.name, rmErr)
			}
			if syncErr := w.syncDir(); syncErr != nil {
				return fmt.Errorf("statestore/wal: sync dir after removing orphan %s: %w", sf.name, syncErr)
			}
			if syncedDir != nil {
				*syncedDir = true
			}
			return nil
		}
		return fmt.Errorf("%w: %s invalid header (size=%d)", ErrCorruptSegment, sf.name, size)
	}

	if sf.id >= w.nextSegID {
		w.nextSegID = sf.id + 1
	}

	isPerShard := w.perShardLSN || (hdr.Flags&segmentFlagPerShardLSN != 0)

	// Preserve monotonic LSN floor across restarts even if all prior segments
	// were reclaimed and the remaining active segment is empty.
	w.durableLSN = max(w.durableLSN, hdr.BaseLSN)
	dataOff := SegmentHeaderSize + int64(len(hdr.States))*shardStateSize
	for _, st := range hdr.States {
		if prev, ok := w.durableShards[st.ShardID]; ok && prev != st {
			_ = f.Close()
			return fmt.Errorf("%w: %s shard %d state %+v does not match earlier segments %+v", ErrCorruptSegment, sf.name, st.ShardID, st, prev)
		}
		w.durableShards[st.ShardID] = st
	}

	// Fast path: check for a valid trailing SegmentTrailer + SegmentFooter.
	footer, footerOff, sealedOK, footerErr := readSealedFooter(f, sf.id, hdr.SealNonce, dataOff, size, isPerShard)
	if footerErr != nil {
		// A (SegmentID, SealNonce)-salted CRC32C-verified trailer with an
		// unsupported version or unknown flags was written by a newer format;
		// fail closed rather than truncating or discarding the footer.
		_ = f.Close()
		return fmt.Errorf("%w: %s: %v", ErrCorruptSegment, sf.name, footerErr)
	}
	if sealedOK {
		if footer.HasShardReset {
			// Segment contains at least one RecShardReset; scan its batch frames
			// to reconstruct exact post-reset per-shard baselines, reset
			// positions, and post-reset shard spans so pre-reset records are
			// never replayed and pre-reset LSNs never pin reclamation.
			rebuiltSpans, segCommitted, segShardBytes, err := w.recoverSealedSegmentWithReset(f, sf, dataOff, footerOff, isPerShard, hasOriginSegment)
			if err != nil {
				_ = f.Close()
				return err
			}
			if isLast {
				if err := redirtyFileSlice(f, footerOff, size); err != nil {
					_ = f.Close()
					return fmt.Errorf("statestore/wal: redirty %s on recovery: %w", sf.name, err)
				}
				if sErr := w.syncFile(f); sErr != nil {
					_ = f.Close()
					return fmt.Errorf("statestore/wal: fdatasync %s on recovery: %w", sf.name, sErr)
				}
				if dErr := w.syncDir(); dErr != nil {
					_ = f.Close()
					return fmt.Errorf("statestore/wal: sync dir %s on recovery: %w", sf.name, dErr)
				}
				if syncedDir != nil {
					*syncedDir = true
				}
			}
			_ = f.Close()
			seg := &segmentMeta{
				id:            sf.id,
				name:          sf.name,
				sealed:        true,
				hasShardReset: true,
				sealNonce:     hdr.SealNonce,
				dataOff:       dataOff,
				dataEndOff:    footerOff,
				fileSize:      size,
				minLSN:        footer.MinLSN,
				maxLSN:        footer.MaxLSN,
				recordCount:   footer.TotalRecords,
				sortedSpans:   rebuiltSpans,
				shardBytes:    segShardBytes,
				committed:     segCommitted,
			}
			w.segments = append(w.segments, seg)
			w.addSegmentShardBytesLocked(seg)
			return nil
		}
		if !isPerShard && footer.MinLSN <= w.durableLSN {
			_ = f.Close()
			return fmt.Errorf("%w: %s non-monotonic LSN %d <= %d", ErrCorruptSegment, sf.name, footer.MinLSN, w.durableLSN)
		}
		for _, sp := range footer.Spans {
			if prev, ok := w.durableShards[sp.ShardID]; ok {
				if sp.LastTerm < prev.LastTerm {
					_ = f.Close()
					return fmt.Errorf("%w: %s shard %d term %d after term %d", ErrCorruptSegment, sf.name, sp.ShardID, sp.LastTerm, prev.LastTerm)
				}
				if isPerShard && sp.MinLSN <= prev.DurableLSN {
					_ = f.Close()
					return fmt.Errorf("%w: %s shard %d non-monotonic LSN %d <= %d", ErrCorruptSegment, sf.name, sp.ShardID, sp.MinLSN, prev.DurableLSN)
				}
			}
		}
		if isLast {
			if err := redirtyFileSlice(f, footerOff, size); err != nil {
				_ = f.Close()
				return fmt.Errorf("statestore/wal: redirty %s on recovery: %w", sf.name, err)
			}
			if sErr := w.syncFile(f); sErr != nil {
				_ = f.Close()
				return fmt.Errorf("statestore/wal: fdatasync %s on recovery: %w", sf.name, sErr)
			}
			if dErr := w.syncDir(); dErr != nil {
				_ = f.Close()
				return fmt.Errorf("statestore/wal: sync dir %s on recovery: %w", sf.name, dErr)
			}
			if syncedDir != nil {
				*syncedDir = true
			}
		}
		_ = f.Close()
		for _, sp := range footer.Spans {
			w.durableShards[sp.ShardID] = ShardState{
				ShardID:    sp.ShardID,
				LastTerm:   sp.LastTerm,
				DurableLSN: sp.MaxLSN,
				PrefixHash: sp.LastPrefixHash,
			}
		}
		w.durableLSN = max(w.durableLSN, footer.MaxLSN)
		var segCommitted map[uint32]uint64
		w.applyRecoveredCommits(&segCommitted, footer.Commits)
		seg := &segmentMeta{
			id:          sf.id,
			name:        sf.name,
			sealed:      true,
			sealNonce:   hdr.SealNonce,
			dataOff:     dataOff,
			dataEndOff:  footerOff,
			fileSize:    size,
			minLSN:      footer.MinLSN,
			maxLSN:      footer.MaxLSN,
			recordCount: footer.TotalRecords,
			sortedSpans: footer.Spans,
			shardBytes:  estimateSealedShardBytes(footer.Spans, footer.TotalRecords, footerOff-dataOff),
			committed:   segCommitted,
		}
		w.segments = append(w.segments, seg)
		w.addSegmentShardBytesLocked(seg)
		return nil
	}

	// Slow path: unsealed active segment or crash mid-seal / bit-rotted footer.
	// Scan batch frames sequentially from dataOff.
	off := dataOff
	lastValidOff := off
	var failedFrameEnd int64
	shardSpans := make(map[uint32]*ShardSpan)
	segShardBytes := make(map[uint32]int64)
	var segCommitted map[uint32]uint64
	var segMinLSN, segMaxLSN uint64
	var segRecCount uint32
	var segHasReset bool

	var hdrRaw [BatchHeaderSize]byte
	var payloadBuf, rawBuf []byte
	for off < size {
		failedFrameEnd = 0
		if size-off < BatchHeaderSize {
			break
		}
		if _, rErr := readFullAt(f, hdrRaw[:], off); rErr != nil {
			break
		}
		bhdr, hErr := decodeBatchHeader(hdrRaw[:])
		if hErr != nil {
			// A batch frame with an unsupported version or unknown flags whose
			// SegmentID-salted CRC32C verifies is an intact frame written by a
			// newer format rather than a torn crash write; fail closed instead
			// of truncating it.
			if errors.Is(hErr, errUnsupportedBatchFormat) && hasValidUnsupportedBatchFrame(f, sf.id, off, size, hdrRaw[:]) {
				_ = f.Close()
				return fmt.Errorf("%w: %s@%d: %v", ErrCorruptBatch, sf.name, off, hErr)
			}
			break
		}
		frameEnd := off + BatchHeaderSize + int64(bhdr.CompressedLen)
		if frameEnd > size || frameEnd < off {
			break
		}
		failedFrameEnd = frameEnd
		compLen := int(bhdr.CompressedLen)
		if cap(payloadBuf) < compLen {
			payloadBuf = make([]byte, compLen)
		} else {
			payloadBuf = payloadBuf[:compLen]
		}
		if _, pErr := readFullAt(f, payloadBuf, off+BatchHeaderSize); pErr != nil {
			break
		}
		var recs []Record
		var batchCommits []checkpointEntry
		var pErr error
		recs, batchCommits, rawBuf, pErr = decodeBatchPayloadWithCommitsInto(sf.id, hdrRaw[:], bhdr, payloadBuf, rawBuf, true, true)
		if pErr != nil {
			if !errors.Is(pErr, errBatchCRCMismatch) {
				// The SegmentID-salted CRC32C passed, so this frame cannot be a
				// torn crash write; fail closed instead of truncating.
				_ = f.Close()
				return fmt.Errorf("%w: %s@%d: %v", ErrCorruptBatch, sf.name, off, pErr)
			}
			break
		}

		// From this point on the batch passed its SegmentID-salted CRC32C, so
		// any semantic violation (LSN ordering or PrefixHash mismatch) is
		// durable corruption or a format incompatibility and must fail closed
		// instead of truncating the segment.
		if len(recs) > 0 {
			if !isPerShard && bhdr.Flags&batchFlagPerShardLSN == 0 && bhdr.FirstLSN <= w.durableLSN {
				_ = f.Close()
				return fmt.Errorf("%w: %s@%d non-monotonic LSN %d <= %d", ErrCorruptBatch, sf.name, off, bhdr.FirstLSN, w.durableLSN)
			}

			if (isPerShard || bhdr.Flags&batchFlagPerShardLSN != 0) && !w.verifyBatchPerShardLSNs(recs) {
				_ = f.Close()
				return fmt.Errorf("%w: %s@%d non-monotonic per-shard LSN", ErrCorruptBatch, sf.name, off)
			}

			// Verify per-shard PrefixHash continuity for all records in this batch
			// before committing the batch to recovered state.
			if !w.verifyBatchPrefixHashes(recs, hasOriginSegment) {
				_ = f.Close()
				return fmt.Errorf("%w: %s@%d prefix hash mismatch", ErrCorruptBatch, sf.name, off)
			}
		}

		// Batch is valid; update recovered state.
		batchHasTruncate := false
		for i := range recs {
			rec := &recs[i]
			switch rec.Type {
			case RecShardReset:
				segHasReset = true
				delete(w.shardTruncates, rec.ShardID)
				w.shardResetPos[rec.ShardID] = shardResetLoc{
					segID:    sf.id,
					batchOff: off,
					recIdx:   i,
					baseLSN:  rec.LSN,
				}
				w.shardResetAnchors[rec.ShardID] = Record{
					Type:       RecShardReset,
					ShardID:    rec.ShardID,
					Term:       rec.Term,
					LSN:        rec.LSN,
					PrefixHash: rec.PrefixHash,
				}
				clampCommitMap(w.committed, rec.ShardID, rec.LSN)
				clampCommitMap(w.persistedCommitted, rec.ShardID, rec.LSN)
				clampCommitMap(segCommitted, rec.ShardID, rec.LSN)
			case RecShardTruncate:
				segHasReset = true
				batchHasTruncate = true
				w.shardTruncates[rec.ShardID] = append(w.shardTruncates[rec.ShardID], shardTruncateRule{
					segID:     sf.id,
					batchOff:  off,
					recIdx:    i,
					targetLSN: rec.LSN,
					target:    shardStateAt(rec),
				})
				clampCommitMap(w.committed, rec.ShardID, rec.LSN)
				clampCommitMap(w.persistedCommitted, rec.ShardID, rec.LSN)
				clampCommitMap(segCommitted, rec.ShardID, rec.LSN)
			default:
				prev := w.durableShards[rec.ShardID]
				if err := checkTerm(prev, rec); err != nil {
					_ = f.Close()
					if errors.Is(err, ErrStaleTerm) {
						return fmt.Errorf("%w: %s shard %d lsn %d term %d after term %d", ErrCorruptSegment, sf.name, rec.ShardID, rec.LSN, rec.Term, prev.LastTerm)
					}
					return fmt.Errorf("%w: %s shard %d lsn %d: %v", ErrCorruptSegment, sf.name, rec.ShardID, rec.LSN, err)
				}
			}
			if segRecCount == 0 {
				segMinLSN = rec.LSN
				segMaxLSN = rec.LSN
			} else {
				if rec.LSN < segMinLSN {
					segMinLSN = rec.LSN
				}
				if rec.LSN > segMaxLSN {
					segMaxLSN = rec.LSN
				}
			}
			segRecCount++

			updateShardSpan(shardSpans, off, uint32(frameEnd-off), rec)
			w.durableShards[rec.ShardID] = ShardState{
				ShardID:    rec.ShardID,
				LastTerm:   rec.Term,
				DurableLSN: rec.LSN,
				PrefixHash: rec.PrefixHash,
			}
		}
		if len(recs) > 0 {
			attributeBatchShardBytes(segShardBytes, nil, recs, frameEnd-off)
			if !isPerShard && batchHasTruncate && len(w.durableShards) <= 1 {
				w.durableLSN = recs[len(recs)-1].LSN
			} else if isPerShard || bhdr.Flags&batchFlagPerShardLSN != 0 {
				w.durableLSN = max(w.durableLSN, bhdr.LastLSN)
			} else {
				w.durableLSN = bhdr.LastLSN
			}
		}
		w.applyRecoveredCommits(&segCommitted, batchCommits)
		if cap(payloadBuf) > walScratchMaxCap {
			payloadBuf = nil
		}
		if cap(rawBuf) > walScratchMaxCap {
			rawBuf = nil
		}
		off = frameEnd
		lastValidOff = off
	}

	if isLast {
		if lastValidOff < size {
			// Because every batch is Fdatasync'd before the next write begins,
			// a torn crash write can only appear at the tail. If any valid
			// CRC32C-verified batch follows lastValidOff, fail closed instead
			// of silently truncating durable history.
			if (failedFrameEnd > lastValidOff && failedFrameEnd < size && isValidBatchAt(f, sf.id, failedFrameEnd, size, w.durableLSN, isPerShard)) ||
				hasValidBatchAfter(f, sf.id, lastValidOff+1, size, w.durableLSN, isPerShard) {
				_ = f.Close()
				return fmt.Errorf("%w: %s mid-segment corruption at offset %d", ErrCorruptSegment, sf.name, lastValidOff)
			}
		}
		// Re-dirty all recovered pages ([0 .. lastValidOff)) in bounded 256 KiB
		// chunks via Pwrite BEFORE Truncate and Fdatasync. On Linux, a prior
		// fsync failure clears the dirty bit on failed page-cache pages even
		// though reads still return cached bytes, so a bare Fdatasync would be
		// a no-op until Pwrite re-dirties them.
		if err := redirtyFileRange(f, lastValidOff); err != nil {
			_ = f.Close()
			return fmt.Errorf("statestore/wal: redirty %s on recovery: %w", sf.name, err)
		}
		if lastValidOff < size {
			if tErr := f.Truncate(lastValidOff); tErr != nil {
				_ = f.Close()
				return fmt.Errorf("statestore/wal: truncate %s to %d: %w", sf.name, lastValidOff, tErr)
			}
		}
		if sErr := w.syncFile(f); sErr != nil {
			_ = f.Close()
			return fmt.Errorf("statestore/wal: fdatasync %s on recovery: %w", sf.name, sErr)
		}
		if dErr := w.syncDir(); dErr != nil {
			_ = f.Close()
			return fmt.Errorf("statestore/wal: sync dir %s on recovery: %w", sf.name, dErr)
		}
		if syncedDir != nil {
			*syncedDir = true
		}
		seg := &segmentMeta{
			id:            sf.id,
			name:          sf.name,
			file:          f,
			sealed:        false,
			hasShardReset: segHasReset,
			sealNonce:     hdr.SealNonce,
			dataOff:       dataOff,
			writeOff:      lastValidOff,
			fileSize:      lastValidOff,
			minLSN:        segMinLSN,
			maxLSN:        segMaxLSN,
			recordCount:   segRecCount,
			shardSpans:    shardSpans,
			shardBytes:    segShardBytes,
			committed:     segCommitted,
		}
		w.segments = append(w.segments, seg)
		w.addSegmentShardBytesLocked(seg)
		w.active = seg
		return nil
	}

	// Non-last segment whose footer/trailer failed validation.
	// If the unread tail begins at a footer (only the footer/trailer suffered
	// bit-rot while all batch frames are intact), reconstruct the in-memory
	// index cleanly; otherwise surface batch corruption.
	footerOnlyCorrupt := false
	if lastValidOff == size {
		footerOnlyCorrupt = true
	} else if size-lastValidOff >= footerHeaderSize+SegmentTrailerSize {
		var tailMagic [4]byte
		if _, rErr := readFullAt(f, tailMagic[:], lastValidOff); rErr == nil {
			if tailMagic == footerMagic {
				footerOnlyCorrupt = true
			}
		}
		if !footerOnlyCorrupt {
			var trBuf [SegmentTrailerSize]byte
			if _, rErr := readFullAt(f, trBuf[:], size-SegmentTrailerSize); rErr == nil {
				if tr, trErr := decodeSegmentTrailer(trBuf[:]); trErr == nil && tr.FooterOff == uint64(lastValidOff) {
					footerOnlyCorrupt = true
				}
			}
		}
	}
	_ = f.Close()
	if !footerOnlyCorrupt {
		return fmt.Errorf("%w: %s corrupt batch at offset %d", ErrCorruptBatch, sf.name, lastValidOff)
	}

	seg := &segmentMeta{
		id:            sf.id,
		name:          sf.name,
		sealed:        true,
		hasShardReset: segHasReset,
		sealNonce:     hdr.SealNonce,
		dataOff:       dataOff,
		dataEndOff:    lastValidOff,
		fileSize:      size,
		minLSN:        segMinLSN,
		maxLSN:        segMaxLSN,
		recordCount:   segRecCount,
		sortedSpans:   sortedSpansFromMap(shardSpans),
		shardBytes:    segShardBytes,
		committed:     segCommitted,
	}
	w.segments = append(w.segments, seg)
	w.addSegmentShardBytesLocked(seg)
	return nil
}

func clampCommitMap(m map[uint32]uint64, shardID uint32, maxLSN uint64) {
	if m == nil {
		return
	}
	if cur, ok := m[shardID]; ok && cur > maxLSN {
		if maxLSN == 0 {
			delete(m, shardID)
		} else {
			m[shardID] = maxLSN
		}
	}
}

func (w *WAL) applyRecoveredCommits(segCommitted *map[uint32]uint64, commits []checkpointEntry) {
	if len(commits) == 0 {
		return
	}
	for _, c := range commits {
		lsn := c.LSN
		if st, hasShard := w.durableShards[c.ShardID]; hasShard {
			if lsn > st.DurableLSN {
				lsn = st.DurableLSN
			}
		} else if !w.perShardLSN && lsn > w.durableLSN {
			lsn = w.durableLSN
		}
		if lsn == 0 {
			continue
		}
		if *segCommitted == nil {
			*segCommitted = make(map[uint32]uint64, len(commits))
		}
		if lsn > (*segCommitted)[c.ShardID] {
			(*segCommitted)[c.ShardID] = lsn
		}
		if lsn > w.committed[c.ShardID] {
			w.committed[c.ShardID] = lsn
		}
		if lsn > w.persistedCommitted[c.ShardID] {
			w.persistedCommitted[c.ShardID] = lsn
		}
	}
}

// recoverSealedSegmentWithReset scans a sealed segment that contains at least
// one RecShardReset to reconstruct exact per-shard ShardState, reset offsets,
// and post-reset ShardSpans (excluding pre-reset LSNs in the same segment).
func (w *WAL) recoverSealedSegmentWithReset(f sys.File, sf segFileInfo, dataOff, footerOff int64, isPerShard, hasOriginSegment bool) ([]ShardSpan, map[uint32]uint64, map[uint32]int64, error) {
	var hdrRaw [BatchHeaderSize]byte
	off := dataOff
	shardSpans := make(map[uint32]*ShardSpan)
	segShardBytes := make(map[uint32]int64)
	var segCommitted map[uint32]uint64
	var payloadBuf, rawBuf []byte
	for off < footerOff {
		if footerOff-off < BatchHeaderSize {
			return nil, nil, nil, fmt.Errorf("%w: %s truncated batch header at offset %d", ErrCorruptBatch, sf.name, off)
		}
		if _, err := readFullAt(f, hdrRaw[:], off); err != nil {
			return nil, nil, nil, fmt.Errorf("statestore/wal: read %s@%d: %w", sf.name, off, err)
		}
		bhdr, err := decodeBatchHeader(hdrRaw[:])
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%w: %s@%d: %v", ErrCorruptBatch, sf.name, off, err)
		}
		nextOff := off + BatchHeaderSize + int64(bhdr.CompressedLen)
		if nextOff > footerOff || nextOff < off {
			return nil, nil, nil, fmt.Errorf("%w: %s@%d batch extends past footer %d", ErrCorruptBatch, sf.name, off, footerOff)
		}
		compLen := int(bhdr.CompressedLen)
		if cap(payloadBuf) < compLen {
			payloadBuf = make([]byte, compLen)
		} else {
			payloadBuf = payloadBuf[:compLen]
		}
		if _, err := readFullAt(f, payloadBuf, off+BatchHeaderSize); err != nil {
			return nil, nil, nil, fmt.Errorf("statestore/wal: read %s@%d payload: %w", sf.name, off, err)
		}
		var recs []Record
		var batchCommits []checkpointEntry
		recs, batchCommits, rawBuf, err = decodeBatchPayloadWithCommitsInto(sf.id, hdrRaw[:], bhdr, payloadBuf, rawBuf, true, true)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%w: %s@%d: %v", ErrCorruptBatch, sf.name, off, err)
		}
		if len(recs) > 0 {
			if !w.verifyBatchPerShardLSNs(recs) {
				return nil, nil, nil, fmt.Errorf("%w: %s@%d non-monotonic per-shard LSN", ErrCorruptBatch, sf.name, off)
			}
			if !w.verifyBatchPrefixHashes(recs, hasOriginSegment) {
				return nil, nil, nil, fmt.Errorf("%w: %s@%d prefix hash mismatch", ErrCorruptBatch, sf.name, off)
			}
		}
		batchHasTruncate := false
		for i := range recs {
			rec := &recs[i]
			switch rec.Type {
			case RecShardReset:
				delete(w.shardTruncates, rec.ShardID)
				w.shardResetPos[rec.ShardID] = shardResetLoc{
					segID:    sf.id,
					batchOff: off,
					recIdx:   i,
					baseLSN:  rec.LSN,
				}
				w.shardResetAnchors[rec.ShardID] = Record{
					Type:       RecShardReset,
					ShardID:    rec.ShardID,
					Term:       rec.Term,
					LSN:        rec.LSN,
					PrefixHash: rec.PrefixHash,
				}
				clampCommitMap(w.committed, rec.ShardID, rec.LSN)
				clampCommitMap(w.persistedCommitted, rec.ShardID, rec.LSN)
				clampCommitMap(segCommitted, rec.ShardID, rec.LSN)
			case RecShardTruncate:
				batchHasTruncate = true
				w.shardTruncates[rec.ShardID] = append(w.shardTruncates[rec.ShardID], shardTruncateRule{
					segID:     sf.id,
					batchOff:  off,
					recIdx:    i,
					targetLSN: rec.LSN,
					target:    shardStateAt(rec),
				})
				clampCommitMap(w.committed, rec.ShardID, rec.LSN)
				clampCommitMap(w.persistedCommitted, rec.ShardID, rec.LSN)
				clampCommitMap(segCommitted, rec.ShardID, rec.LSN)
			default:
				prev := w.durableShards[rec.ShardID]
				if err := checkTerm(prev, rec); err != nil {
					return nil, nil, nil, fmt.Errorf("%w: %s shard %d lsn %d: %v", ErrCorruptSegment, sf.name, rec.ShardID, rec.LSN, err)
				}
			}
			updateShardSpan(shardSpans, off, uint32(nextOff-off), rec)
			w.durableShards[rec.ShardID] = ShardState{
				ShardID:    rec.ShardID,
				LastTerm:   rec.Term,
				DurableLSN: rec.LSN,
				PrefixHash: rec.PrefixHash,
			}
		}
		if len(recs) > 0 {
			attributeBatchShardBytes(segShardBytes, nil, recs, nextOff-off)
			if !isPerShard && batchHasTruncate && len(w.durableShards) <= 1 {
				w.durableLSN = recs[len(recs)-1].LSN
			} else if isPerShard || bhdr.Flags&batchFlagPerShardLSN != 0 {
				w.durableLSN = max(w.durableLSN, bhdr.LastLSN)
			} else {
				w.durableLSN = bhdr.LastLSN
			}
		}
		w.applyRecoveredCommits(&segCommitted, batchCommits)
		if cap(payloadBuf) > walScratchMaxCap {
			payloadBuf = nil
		}
		if cap(rawBuf) > walScratchMaxCap {
			rawBuf = nil
		}
		off = nextOff
	}
	return sortedSpansFromMap(shardSpans), segCommitted, segShardBytes, nil
}

// readSegmentHeader reads the segment header and the shard states after it.
// It returns false when they are torn, corrupt or belong to another segment.
func readSegmentHeader(f sys.File, segID uint64, size int64) (segmentHeader, bool, error) {
	var fixed [SegmentHeaderSize]byte
	if size < SegmentHeaderSize {
		return segmentHeader{}, false, nil
	}
	if _, err := readFullAt(f, fixed[:], 0); err != nil {
		return segmentHeader{}, false, nil
	}
	buf := fixed[:]
	if stateLen := headerStateLen(fixed[:]); stateLen > 0 {
		if stateLen > maxDecodableBatchRawBytes || stateLen > size-SegmentHeaderSize {
			return segmentHeader{}, false, nil
		}
		buf = make([]byte, SegmentHeaderSize+stateLen)
		copy(buf, fixed[:])
		if _, err := readFullAt(f, buf[SegmentHeaderSize:], SegmentHeaderSize); err != nil {
			return segmentHeader{}, false, nil
		}
	}
	hdr, err := decodeSegmentHeader(buf)
	if err != nil {
		if errors.Is(err, errUnsupportedSegmentFormat) {
			return segmentHeader{}, false, err
		}
		return segmentHeader{}, false, nil
	}
	if hdr.SegmentID != segID {
		return segmentHeader{}, false, nil
	}
	return hdr, true, nil
}

// readSealedFooter reads the footer of a sealed segment and returns it with
// its offset. It returns (zero, 0, false) when the segment is not sealed so
// recovery falls through to the unsealed sequential scan. The footer CRC must
// verify with the segment's (SegmentID, SealNonce) salt, the first batch must
// start at dataOff and end at or before the footer, and the last batch header
// must match footer.MaxLSN and end exactly where the footer starts.
//
// Once those checks pass, Open trusts the sealed footer without decoding the
// last batch payload: an acknowledged sealed batch is never truncated or given
// a reused LSN, and obsolete sealed segments below the checkpoint can be
// reclaimed cleanly even if bit-rot occurs, while Replay and ReplayShard still
// verify every batch CRC32C and fail closed with ErrCorruptBatch.
func readSealedFooter(f sys.File, segID, sealNonce uint64, dataOff, size int64, isPerShard bool) (segmentFooter, int64, bool, error) {
	if size < dataOff+BatchHeaderSize+footerHeaderSize+SegmentTrailerSize {
		return segmentFooter{}, 0, false, nil
	}
	var trBuf [SegmentTrailerSize]byte
	if _, err := readFullAt(f, trBuf[:], size-SegmentTrailerSize); err != nil {
		return segmentFooter{}, 0, false, nil
	}
	tr, err := decodeSegmentTrailer(trBuf[:])
	if err != nil {
		if errors.Is(err, errUnsupportedTrailerFormat) {
			if trRaw, rawErr := parseSegmentTrailerRaw(trBuf[:]); rawErr == nil &&
				trRaw.FooterLen >= footerHeaderSize &&
				trRaw.FooterLen <= maxDecodableBatchRawBytes &&
				trRaw.FooterOff >= uint64(dataOff) &&
				trRaw.FooterOff <= uint64(size-SegmentTrailerSize) &&
				uint64(trRaw.FooterLen) == uint64(size-SegmentTrailerSize)-trRaw.FooterOff {
				footerBuf := make([]byte, trRaw.FooterLen)
				if _, rErr := readFullAt(f, footerBuf, int64(trRaw.FooterOff)); rErr == nil &&
					computeFooterCRC32C(segID, sealNonce, footerBuf, trBuf[:]) == trRaw.FooterCRC32C {
					return segmentFooter{}, 0, false, err
				}
			}
		}
		return segmentFooter{}, 0, false, nil
	}
	if tr.FooterLen < footerHeaderSize ||
		tr.FooterLen > maxDecodableBatchRawBytes ||
		tr.FooterOff > uint64(size-SegmentTrailerSize) ||
		uint64(tr.FooterLen) != uint64(size-SegmentTrailerSize)-tr.FooterOff {
		return segmentFooter{}, 0, false, nil
	}
	footerOff := int64(tr.FooterOff)
	footerBuf := make([]byte, tr.FooterLen)
	if _, err := readFullAt(f, footerBuf, footerOff); err != nil {
		return segmentFooter{}, 0, false, nil
	}
	footer, err := decodeSegmentFooter(segID, sealNonce, dataOff, footerBuf, trBuf[:], tr)
	if err != nil || footer.LastBatchOff < dataOff {
		return segmentFooter{}, 0, false, nil
	}
	if footer.HasShardReset {
		// A shard reset advances that shard's FirstOff to the reset batch, so
		// the minimum span FirstOff can be after dataOff when all shards in the
		// segment were reset.
		if footer.FirstBatchOff < dataOff || footer.FirstBatchOff > footer.LastBatchOff {
			return segmentFooter{}, 0, false, nil
		}
	} else if footer.FirstBatchOff != dataOff {
		return segmentFooter{}, 0, false, nil
	}
	var firstHdrRaw [BatchHeaderSize]byte
	if _, err := readFullAt(f, firstHdrRaw[:], dataOff); err != nil {
		return segmentFooter{}, 0, false, nil
	}
	firstHdr, err := decodeBatchHeader(firstHdrRaw[:])
	if err != nil {
		return segmentFooter{}, 0, false, nil
	}
	firstEnd := dataOff + BatchHeaderSize + int64(firstHdr.CompressedLen)
	if firstEnd < dataOff || firstEnd > footerOff {
		return segmentFooter{}, 0, false, nil
	}
	var bhdrRaw [BatchHeaderSize]byte
	if _, err := readFullAt(f, bhdrRaw[:], footer.LastBatchOff); err != nil {
		return segmentFooter{}, 0, false, nil
	}
	bhdr, err := decodeBatchHeader(bhdrRaw[:])
	if err != nil {
		return segmentFooter{}, 0, false, nil
	}
	lastEnd := footer.LastBatchOff + BatchHeaderSize + int64(bhdr.CompressedLen)
	if lastEnd < footer.LastBatchOff || lastEnd > footerOff {
		return segmentFooter{}, 0, false, nil
	}
	if isPerShard || footer.PerShardLSN || footer.HasShardReset {
		if bhdr.LastLSN > footer.MaxLSN {
			return segmentFooter{}, 0, false, nil
		}
	} else if bhdr.LastLSN != footer.MaxLSN {
		return segmentFooter{}, 0, false, nil
	}
	if lastEnd < footerOff {
		// Commit-only batches (RecordCount == 0 && batchFlagHasCommits != 0)
		// may trail the last record-bearing batch before the sealed footer.
		// Verify every trailing header reaches footerOff cleanly with no gaps.
		for pos := lastEnd; pos < footerOff; {
			if footerOff-pos < BatchHeaderSize {
				return segmentFooter{}, 0, false, nil
			}
			var thdrRaw [BatchHeaderSize]byte
			if _, err := readFullAt(f, thdrRaw[:], pos); err != nil {
				return segmentFooter{}, 0, false, nil
			}
			thdr, err := decodeBatchHeader(thdrRaw[:])
			if err != nil || thdr.RecordCount != 0 || thdr.Flags&batchFlagHasCommits == 0 {
				return segmentFooter{}, 0, false, nil
			}
			nextPos := pos + BatchHeaderSize + int64(thdr.CompressedLen)
			if nextPos <= pos || nextPos > footerOff {
				return segmentFooter{}, 0, false, nil
			}
			pos = nextPos
		}
	}
	return footer, footerOff, true, nil
}

// redirtyFileRange reads [0 .. endOff) from f and writes it back in bounded
// 256 KiB chunks via Pwrite so Linux page-cache pages whose dirty bit was
// cleared by an earlier failed fsync are guaranteed to be flushed by the
// subsequent Fdatasync.
func redirtyFileRange(f sys.File, endOff int64) error {
	return redirtyFileSlice(f, 0, endOff)
}

// redirtyFileSlice reads [startOff .. endOff) from f and writes it back in
// bounded 256 KiB chunks via Pwrite to re-dirty Linux page-cache pages after a
// prior failed fsync (fsyncgate).
func redirtyFileSlice(f sys.File, startOff, endOff int64) error {
	if endOff <= startOff {
		return nil
	}
	const chunkSize = 256 << 10
	bufLen := endOff - startOff
	if bufLen > chunkSize {
		bufLen = chunkSize
	}
	buf := make([]byte, bufLen)
	for off := startOff; off < endOff; {
		n := endOff - off
		if n > int64(len(buf)) {
			n = int64(len(buf))
		}
		if _, err := readFullAt(f, buf[:n], off); err != nil {
			return err
		}
		nw, err := f.Pwrite(buf[:n], off)
		if err != nil {
			return err
		}
		if int64(nw) != n {
			return io.ErrShortWrite
		}
		off += n
	}
	return nil
}

func (w *WAL) verifyBatchPerShardLSNs(recs []Record) bool {
	local := make(map[uint32]uint64, len(recs))
	for i := range recs {
		rec := &recs[i]
		if rec.Type == RecShardReset || rec.Type == RecShardTruncate {
			local[rec.ShardID] = rec.LSN
			continue
		}
		prevLSN, ok := local[rec.ShardID]
		if !ok {
			prevLSN = w.durableShards[rec.ShardID].DurableLSN
		}
		if rec.LSN == 0 || rec.LSN <= prevLSN {
			return false
		}
		local[rec.ShardID] = rec.LSN
	}
	return true
}

func (w *WAL) verifyBatchPrefixHashes(recs []Record, isFirstEverSegment bool) bool {
	local := make(map[uint32]uint64, len(recs))
	for i := range recs {
		rec := &recs[i]
		if rec.Type == RecShardReset || rec.Type == RecShardTruncate {
			local[rec.ShardID] = rec.PrefixHash
			continue
		}
		prevHash, known := local[rec.ShardID]
		if !known {
			if st, ok := w.durableShards[rec.ShardID]; ok {
				prevHash = st.PrefixHash
				known = true
			}
		}
		if known || isFirstEverSegment {
			want := NextPrefixHash(prevHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
			if rec.PrefixHash != want {
				return false
			}
		}
		local[rec.ShardID] = rec.PrefixHash
	}
	return true
}

func sortedSpansFromMap(m map[uint32]*ShardSpan) []ShardSpan {
	if len(m) == 0 {
		return nil
	}
	spans := make([]ShardSpan, 0, len(m))
	for _, sp := range m {
		spans = append(spans, *sp)
	}
	sort.Slice(spans, func(i, j int) bool {
		return spans[i].ShardID < spans[j].ShardID
	})
	return spans
}

func readFullAt(f sys.File, buf []byte, off int64) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := f.Pread(buf[total:], off+int64(total))
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) && total == len(buf) {
				return total, nil
			}
			return total, err
		}
		if n == 0 {
			return total, io.ErrUnexpectedEOF
		}
	}
	return total, nil
}

// hasValidUnsupportedBatchFrame reports whether hdrRaw at off is the start of
// a complete batch frame whose SegmentID-salted CRC32C verifies despite an
// unsupported version or unknown flags.
func hasValidUnsupportedBatchFrame(f sys.File, segID uint64, off, fileSize int64, hdrRaw []byte) bool {
	if len(hdrRaw) < BatchHeaderSize || off < SegmentHeaderSize {
		return false
	}
	compLen := binary.LittleEndian.Uint32(hdrRaw[8:12])
	if compLen == 0 || compLen > maxDecodableBatchRawBytes {
		return false
	}
	frameEnd := off + BatchHeaderSize + int64(compLen)
	if frameEnd > fileSize || frameEnd < off {
		return false
	}
	payload := make([]byte, compLen)
	if _, err := readFullAt(f, payload, off+BatchHeaderSize); err != nil {
		return false
	}
	wantCRC := binary.LittleEndian.Uint32(hdrRaw[36:40])
	return computeBatchCRC32C(segID, hdrRaw[4:36], payload) == wantCRC
}

func isValidBatchAt(f sys.File, segID uint64, off, fileSize int64, _ uint64, _ bool) bool {
	if off < SegmentHeaderSize || fileSize-off < BatchHeaderSize {
		return false
	}
	var hdrRaw [BatchHeaderSize]byte
	if _, err := readFullAt(f, hdrRaw[:], off); err != nil {
		return false
	}
	bhdr, err := decodeBatchHeader(hdrRaw[:])
	if err != nil {
		return errors.Is(err, errUnsupportedBatchFormat) && hasValidUnsupportedBatchFrame(f, segID, off, fileSize, hdrRaw[:])
	}
	frameEnd := off + BatchHeaderSize + int64(bhdr.CompressedLen)
	if frameEnd > fileSize || frameEnd < off {
		return false
	}
	payload := make([]byte, bhdr.CompressedLen)
	if _, err := readFullAt(f, payload, off+BatchHeaderSize); err != nil {
		return false
	}
	_, _, _, err = decodeBatchPayloadWithCommitsInto(segID, hdrRaw[:], bhdr, payload, nil, false, true)
	return err == nil
}

// hasValidBatchAfter scans [startOff, fileSize) in f for any complete,
// SegmentID-salted CRC32C-verified batch frame.
func hasValidBatchAfter(f sys.File, segID uint64, startOff, fileSize int64, minLSN uint64, isPerShard bool) bool {
	if startOff < SegmentHeaderSize {
		startOff = SegmentHeaderSize
	}
	if fileSize-startOff < BatchHeaderSize {
		return false
	}

	const chunkSize = 64 << 10
	buf := make([]byte, chunkSize)

	pos := startOff
	for pos+BatchHeaderSize <= fileSize {
		readLen := int64(chunkSize)
		if pos+readLen > fileSize {
			readLen = fileSize - pos
		}
		n, err := readFullAt(f, buf[:readLen], pos)
		if n < 4 {
			return false
		}
		limit := n - 3
		for i := 0; i < limit; i++ {
			if buf[i] != batchMagic[0] || buf[i+1] != batchMagic[1] || buf[i+2] != batchMagic[2] || buf[i+3] != batchMagic[3] {
				continue
			}
			candOff := pos + int64(i)
			if isValidBatchAt(f, segID, candOff, fileSize, minLSN, isPerShard) {
				return true
			}
		}
		if err != nil {
			return false
		}
		if pos+int64(n) >= fileSize {
			break
		}
		// Keep a 3-byte overlap so a 4-byte "IBAT" spanning a chunk boundary
		// is never missed.
		pos += int64(n) - 3
	}
	return false
}

func (w *WAL) stopFlushTimerLocked() {
	w.timerGen++
	if w.flushTimer != nil {
		w.flushTimer.Stop()
		w.flushTimer = nil
	}
}

func (w *WAL) scheduleFlushTimerLocked(d time.Duration) {
	if d <= 0 || w.closed || w.closing || w.halted {
		return
	}
	w.stopFlushTimerLocked()
	gen := w.timerGen
	w.flushTimer = w.clock.AfterFunc(d, func() {
		w.onFlushTimer(gen)
	})
}

func (w *WAL) onFlushTimer(gen uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.closing || w.halted || gen != w.timerGen {
		return
	}
	w.flushTimer = nil
	if len(w.pending) == 0 {
		return
	}
	delay := w.WALDelay()
	if delay > 0 {
		elapsed := w.clock.MonoNow() - w.firstPendingMono
		if elapsed < delay {
			w.scheduleFlushTimerLocked(delay - elapsed)
			return
		}
	}
	_ = w.waitOrLeadFlushLocked(w.stagedSeq)
}

// SetWALDelay live-updates T_wal atomically. Negative durations are clamped to 0.
// When pending records exist, dropping T_wal to 0 (or below the current batch's
// elapsed age) flushes immediately; otherwise the background flush timer is
// reset to the remaining delay.
func (w *WAL) SetWALDelay(d time.Duration) {
	if d < 0 {
		d = 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	w.walDelayNS.Store(int64(d))
	if w.closed || w.closing || w.halted {
		return
	}
	if d == 0 {
		if len(w.pending) > 0 || w.durableSeq < w.stagedSeq {
			_ = w.waitOrLeadFlushLocked(w.stagedSeq)
		}
		return
	}
	if len(w.pending) == 0 {
		return
	}
	elapsed := w.clock.MonoNow() - w.firstPendingMono
	if elapsed >= d {
		_ = w.waitOrLeadFlushLocked(w.stagedSeq)
		return
	}
	w.scheduleFlushTimerLocked(d - elapsed)
}

// WALDelay returns the currently configured T_wal duration.
func (w *WAL) WALDelay() time.Duration {
	return time.Duration(w.walDelayNS.Load())
}

// AppendStagedSync is an explicit alias for AppendStaged that lets per-shard
// callers request immediate group-commit durability (forceSync = true) without
// changing the node-wide T_wal delay for other shards.
func (w *WAL) AppendStagedSync(rec Record, forceSync bool) (StagedAppend, error) {
	return w.AppendStaged(rec, forceSync)
}

// AppendStaged atomically validates rec, assigns its monotonic LSN and
// per-shard PrefixHash, and stages it into the in-memory pending batch without
// blocking on disk Fdatasync.  callers with shard/sprig locks should release
// them before calling WaitDurable(sa).
func (w *WAL) AppendStaged(rec Record, forceSync bool) (StagedAppend, error) {
	return w.appendStaged(rec, forceSync, false, nil)
}

// AppendStagedAutoCommit stages a standalone record and requests a commit
// watermark in its WAL batch.  WaitDurable waits for the sync even with a WAL
// delay.  call PersistCommittedLSN before applying to cover batches without
// room for the watermark or batches that contain a reset for the shard.
func (w *WAL) AppendStagedAutoCommit(rec Record, forceSync bool) (StagedAppend, error) {
	if rec.Type == RecShardReset || rec.Type == RecShardTruncate {
		return StagedAppend{}, fmt.Errorf("%w: cannot auto-commit a shard reset or truncate", ErrInvalidRecord)
	}
	return w.appendStaged(rec, forceSync, true, nil)
}

// AppendStagedWithLSNHook is AppendStaged, or AppendStagedAutoCommit when
// autoCommit is true, that calls onLSN with the LSN of rec under w.mu.  onLSN
// runs after every check passed, so the append cannot fail after it, and
// before a later record can get an LSN.  onLSN must not block or call w.
func (w *WAL) AppendStagedWithLSNHook(rec Record, forceSync, autoCommit bool, onLSN func(lsn uint64)) (StagedAppend, error) {
	if autoCommit && (rec.Type == RecShardReset || rec.Type == RecShardTruncate) {
		return StagedAppend{}, fmt.Errorf("%w: cannot auto-commit a shard reset or truncate", ErrInvalidRecord)
	}
	return w.appendStaged(rec, forceSync, autoCommit, onLSN)
}

func (w *WAL) appendStaged(rec Record, forceSync, autoCommit bool, onLSN func(lsn uint64)) (StagedAppend, error) {
	if rec.Type == RecShardReset {
		return StagedAppend{}, fmt.Errorf("%w: use AppendShardReset for RecShardReset", ErrInvalidRecord)
	}
	var (
		clonedPayload  []byte
		pooledBuf      *[]byte
		payloadHash    uint64
		hasPrecomputed bool
	)
	if len(rec.Payload) > walInlineArenaThreshold &&
		rec.Type != 0 &&
		len(rec.Payload) <= maxDecodableBatchRawBytes-recordHeaderSize &&
		!w.closedAtomic.Load() && !w.haltedAtomic.Load() {
		clonedPayload, pooledBuf = cloneLargePayload(rec.Payload)
		if rec.Type != RecShardTruncate {
			payloadHash = xxhash.Sum64(clonedPayload)
			hasPrecomputed = true
		}
	}

	checkTruncateCommit := rec.Type == RecShardTruncate
	sa, err := w.appendStagedWithPrecomputed(&rec, forceSync, autoCommit, checkTruncateCommit, false, clonedPayload, pooledBuf, payloadHash, hasPrecomputed, onLSN)
	if err != nil && pooledBuf != nil {
		putWALBuf(pooledBuf)
	}
	return sa, err
}

func (w *WAL) appendStagedWithPrecomputed(rec *Record, forceSync, autoCommit, checkTruncateCommit, allowShardReset bool, clonedPayload []byte, pooledBuf *[]byte, payloadHash uint64, hasPrecomputed bool, onLSN func(lsn uint64)) (StagedAppend, error) {
	if rec.Type == RecShardReset && !allowShardReset {
		return StagedAppend{}, fmt.Errorf("%w: use AppendShardReset for RecShardReset", ErrInvalidRecord)
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.closing {
		return StagedAppend{}, ErrWALClosed
	}
	if w.halted {
		return StagedAppend{}, w.haltedErrLocked()
	}

	sz, err := encodedRecordSize(rec)
	if err != nil {
		return StagedAppend{}, err
	}
	if sz > maxDecodableBatchRawBytes {
		return StagedAppend{}, fmt.Errorf("%w: batch raw size %d exceeds maximum %d", ErrInvalidRecord, sz, maxDecodableBatchRawBytes)
	}

	for {
		if len(w.pending) > 0 && w.pendingBytes+sz > maxDecodableBatchRawBytes {
			if err := w.waitOrLeadFlushLocked(w.stagedSeq); err != nil {
				return StagedAppend{}, err
			}
		} else if checkTruncateCommit && w.flushing {
			// Wait for any in-flight flush so auto-commit watermarks in that
			// batch are published before we check the commit floor and stage
			// RecShardTruncate atomically under w.mu.
			w.leaderCond.Wait()
		} else {
			break
		}
		if w.closed || w.closing {
			return StagedAppend{}, ErrWALClosed
		}
		if w.halted {
			return StagedAppend{}, w.haltedErrLocked()
		}
	}

	if checkTruncateCommit {
		w.commitMu.RLock()
		persisted := w.persistedCommitted[rec.ShardID]
		recorded := w.committed[rec.ShardID]
		w.commitMu.RUnlock()
		pendingAuto := w.pendingAutoCommits[rec.ShardID]
		if rec.LSN < max(persisted, recorded, pendingAuto) {
			return StagedAppend{}, fmt.Errorf("%w: shard %d truncate lsn %d, persisted commit %d, recorded commit %d, pending auto-commit %d",
				ErrTruncateBelowCommitted, rec.ShardID, rec.LSN, persisted, recorded, pendingAuto)
		}
	}

	r := *rec
	prevSt := w.stagedShards[r.ShardID]
	var (
		copiedToArena bool
		arenaStart    int
	)
	if r.Type == RecShardReset || r.Type == RecShardTruncate {
		// Explicit baseline reset or suffix truncation: caller supplies the exact
		// (Term, LSN, PrefixHash) to establish for this shard.
	} else {
		if w.perShardLSN {
			if r.LSN == 0 {
				r.LSN = prevSt.DurableLSN + 1
			} else if r.LSN <= prevSt.DurableLSN {
				return StagedAppend{}, fmt.Errorf("%w: shard %d got %d, last %d", ErrNonMonotonicLSN, r.ShardID, r.LSN, prevSt.DurableLSN)
			}
		} else {
			if r.LSN == 0 {
				r.LSN = w.stagedLSN + 1
			} else if r.LSN <= w.stagedLSN {
				return StagedAppend{}, fmt.Errorf("%w: got %d, last %d", ErrNonMonotonicLSN, r.LSN, w.stagedLSN)
			}
		}
		if err := checkTerm(prevSt, &r); err != nil {
			return StagedAppend{}, err
		}
		var expectedHash uint64
		if hasPrecomputed {
			expectedHash = nextPrefixHashWithPayloadHash(prevSt.PrefixHash, r.Term, r.LSN, r.Type, payloadHash)
		} else {
			if len(r.Payload) > 0 {
				arenaStart = len(w.pendingArena)
				w.pendingArena = append(w.pendingArena, r.Payload...)
				r.Payload = w.pendingArena[arenaStart:len(w.pendingArena):len(w.pendingArena)]
				copiedToArena = true
			} else {
				r.Payload = nil
			}
			expectedHash = NextPrefixHash(prevSt.PrefixHash, r.Term, r.LSN, r.Type, r.Payload)
		}
		if r.PrefixHash == 0 {
			r.PrefixHash = expectedHash
		} else if r.PrefixHash != expectedHash {
			if copiedToArena {
				w.pendingArena = w.pendingArena[:arenaStart]
			}
			return StagedAppend{}, fmt.Errorf("%w: shard %d lsn %d got 0x%x want 0x%x", ErrPrefixHashMismatch, r.ShardID, r.LSN, r.PrefixHash, expectedHash)
		}
	}

	if clonedPayload != nil {
		r.Payload = clonedPayload
	} else if !copiedToArena {
		if len(r.Payload) > 0 {
			start := len(w.pendingArena)
			w.pendingArena = append(w.pendingArena, r.Payload...)
			r.Payload = w.pendingArena[start:len(w.pendingArena):len(w.pendingArena)]
		} else {
			r.Payload = nil
		}
	}

	if len(w.pending) == 0 {
		w.firstPendingMono = w.clock.MonoNow()
	}
	if w.pendingDone == nil {
		w.pendingDone = make(chan struct{})
	}
	doneCh := w.pendingDone

	w.pending = append(w.pending, r)
	if pooledBuf != nil {
		w.pendingPooled = append(w.pendingPooled, pooledBuf)
	}
	w.pendingBytes += sz
	w.pendingBytesAtomic.Store(int64(w.pendingBytes + w.detachedBytes))
	w.stagedSeq++
	mySeq := w.stagedSeq
	if w.perShardLSN || r.Type == RecShardReset {
		if r.LSN > w.stagedLSN {
			w.stagedLSN = r.LSN
		}
	} else if r.Type == RecShardTruncate {
		singleShard := len(w.stagedShards) == 0
		if len(w.stagedShards) == 1 {
			_, singleShard = w.stagedShards[r.ShardID]
		}
		if singleShard {
			w.stagedLSN = r.LSN
		} else if r.LSN > w.stagedLSN {
			w.stagedLSN = r.LSN
		}
	} else {
		w.stagedLSN = r.LSN
	}
	w.stagedShards[r.ShardID] = ShardState{
		ShardID:    r.ShardID,
		LastTerm:   r.Term,
		DurableLSN: r.LSN,
		PrefixHash: r.PrefixHash,
	}

	sa := w.planFlushLocked(r.LSN, r.Term, r.PrefixHash, mySeq, doneCh, forceSync)
	if autoCommit {
		if w.pendingAutoCommits == nil {
			w.pendingAutoCommits = make(map[uint32]uint64)
		}
		w.pendingAutoCommits[r.ShardID] = r.LSN
		sa.waitForBatch = true
	}
	if onLSN != nil {
		onLSN(r.LSN)
	}
	return sa, nil
}

// WaitDurable waits for the staged record's WAL batch to sync.  buffered appends
// can return immediately, but auto-commit appends wait for the flush timer so
// callers cannot acknowledge a commit before the record is durable.
func (w *WAL) WaitDurable(sa StagedAppend) error {
	if !sa.needWait {
		if !sa.waitForBatch {
			return nil
		}
		<-sa.done
	}
	if w.durableSeqAtomic.Load() >= sa.seq {
		return nil
	}

	w.mu.Lock()
	muLocked := true
	defer func() {
		if muLocked {
			w.mu.Unlock()
		}
	}()
	for {
		if w.durableSeq >= sa.seq {
			return nil
		}
		if w.halted {
			return w.haltedErrLocked()
		}
		if w.closed {
			return ErrWALClosed
		}
		if w.closing {
			w.leaderCond.Wait()
			continue
		}
		if !w.flushing {
			if len(w.pending) == 0 {
				return nil
			}
			if err := w.leadFlushLocked(); err != nil {
				return err
			}
			continue
		}

		// A flush is already in flight. If our record is still in w.pending
		// (not covered by the in-flight batch) and no live WaitDurable caller
		// is parked to lead this pending batch yet, park on leaderCond so we
		// immediately take over leadership once w.flushing becomes false.
		if sa.seq > w.inFlightMaxSeq && sa.done != nil && sa.done == w.pendingDone && !w.pendingLeaderWaiter {
			w.pendingLeaderWaiter = true
			myBatch := w.pendingDone
			for w.flushing && w.pendingDone == myBatch && !w.halted && !w.closed && !w.closing {
				w.leaderCond.Wait()
			}
			if w.pendingDone == myBatch {
				w.pendingLeaderWaiter = false
			}
			continue
		}

		if sa.done != nil {
			done := sa.done
			muLocked = false
			w.mu.Unlock()
			<-done
			if w.durableSeqAtomic.Load() >= sa.seq {
				return nil
			}
			w.mu.Lock()
			muLocked = true
			continue
		}

		w.leaderCond.Wait()
	}
}

func (w *WAL) planFlushLocked(myLSN, myTerm, myPrefixHash, mySeq uint64, doneCh <-chan struct{}, forceSync bool) StagedAppend {
	delay := w.WALDelay()
	if forceSync || delay == 0 || w.pendingBytes >= w.maxBatchBytes {
		if delay > 0 && w.flushTimer == nil {
			rem := delay - (w.clock.MonoNow() - w.firstPendingMono)
			if rem <= 0 {
				rem = time.Nanosecond
			}
			w.scheduleFlushTimerLocked(rem)
		}
		return StagedAppend{
			LSN:        myLSN,
			Term:       myTerm,
			PrefixHash: myPrefixHash,
			seq:        mySeq,
			done:       doneCh,
			needWait:   true,
		}
	}
	elapsed := w.clock.MonoNow() - w.firstPendingMono
	if elapsed >= delay {
		if w.flushing {
			// A flush leader is already in flight and pendingBytes < maxBatchBytes:
			// keep coalescing without stalling T_wal > 0 callers behind disk I/O.
			return StagedAppend{LSN: myLSN, Term: myTerm, PrefixHash: myPrefixHash, seq: mySeq, done: doneCh}
		}
		if w.flushTimer == nil {
			w.scheduleFlushTimerLocked(time.Nanosecond)
		}
		return StagedAppend{
			LSN:        myLSN,
			Term:       myTerm,
			PrefixHash: myPrefixHash,
			seq:        mySeq,
			done:       doneCh,
			needWait:   true,
		}
	}
	if w.flushTimer == nil {
		w.scheduleFlushTimerLocked(delay - elapsed)
	}
	return StagedAppend{LSN: myLSN, Term: myTerm, PrefixHash: myPrefixHash, seq: mySeq, done: doneCh}
}

// Append appends a single record to the WAL.
//
// If rec.LSN == 0, the WAL assigns the next monotonic LSN; if rec.LSN > 0, it
// must be strictly greater than StagedLSN. If rec.PrefixHash == 0, the WAL
// computes and stamps the per-shard prefix hash chain; otherwise it validates
// that rec.PrefixHash matches.
//
// When WALDelay() == 0, the record is written and Fdatasync'd immediately
// (coalescing concurrent writers via leader/follower group commit).
// When WALDelay() > 0, the record is staged and flushed automatically once
// clock.MonoNow() - firstPendingMono >= WALDelay() (driven by a Clock timer),
// or pendingBytes >= maxBatchBytes.
func (w *WAL) Append(rec Record) (uint64, error) {
	if rec.Type == RecShardReset {
		return 0, fmt.Errorf("%w: use AppendShardReset for RecShardReset", ErrInvalidRecord)
	}
	if rec.Type == RecShardTruncate && w.IsShardForgotten(rec.ShardID) {
		if err := w.UnforgetShard(rec.ShardID); err != nil {
			return 0, err
		}
	}
	sa, err := w.AppendStaged(rec, false)
	if err != nil {
		return 0, err
	}
	if err := w.WaitDurable(sa); err != nil {
		return 0, err
	}
	return sa.LSN, nil
}

func batchRawSize(recs []Record) (int, error) {
	total := 0
	for i := range recs {
		sz, err := encodedRecordSize(&recs[i])
		if err != nil {
			return 0, err
		}
		total += sz
		if total > maxDecodableBatchRawBytes {
			return 0, fmt.Errorf("%w: batch raw size %d exceeds maximum %d", ErrInvalidRecord, total, maxDecodableBatchRawBytes)
		}
	}
	return total, nil
}

type stagedLargePayload struct {
	payload []byte
	pooled  *[]byte
	hash    uint64
	hasHash bool
}

// AppendBatchStaged atomically validates all recs, assigns their monotonic LSNs
// and per-shard PrefixHashes, and stages them into the in-memory pending batch
// under a single w.mu.Lock() acquisition without blocking on disk Fdatasync
// (unless w.pending must flush first to keep the batch within
// maxDecodableBatchRawBytes).  callers with shard/sprig locks should release
// them before calling WaitDurable(sa).
//
// When recs is empty, AppendBatchStaged returns StagedAppend{LSN: StagedLSN()}
// with needWait == false so WaitDurable is a no-op.
func (w *WAL) AppendBatchStaged(recs []Record, forceSync bool) (StagedAppend, error) {
	if len(recs) == 1 {
		return w.AppendStaged(recs[0], forceSync)
	}

	const stackBatchCap = 16
	var (
		largePayloadsBuf [stackBatchCap]stagedLargePayload
		largePayloads    []stagedLargePayload
	)
	if len(recs) > 1 && !w.closedAtomic.Load() && !w.haltedAtomic.Load() {
		hasLarge := false
		for i := range recs {
			if len(recs[i].Payload) > walInlineArenaThreshold {
				hasLarge = true
				break
			}
		}
		if hasLarge {
			if _, sizeErr := batchRawSize(recs); sizeErr == nil {
				if len(recs) <= len(largePayloadsBuf) {
					largePayloads = largePayloadsBuf[:len(recs)]
				} else {
					largePayloads = make([]stagedLargePayload, len(recs))
				}
				for i := range recs {
					if len(recs[i].Payload) <= walInlineArenaThreshold {
						continue
					}
					cloned, pooled := cloneLargePayload(recs[i].Payload)
					lp := stagedLargePayload{payload: cloned, pooled: pooled}
					if recs[i].Type != RecShardReset && recs[i].Type != RecShardTruncate {
						lp.hash = xxhash.Sum64(cloned)
						lp.hasHash = true
					}
					largePayloads[i] = lp
				}
			}
		}
	}

	sa, err := w.appendBatchStagedWithPrecomputed(recs, forceSync, largePayloads)
	if err != nil {
		for i := range largePayloads {
			if largePayloads[i].pooled != nil {
				putWALBuf(largePayloads[i].pooled)
				largePayloads[i].pooled = nil
			}
		}
	}
	return sa, err
}

func (w *WAL) appendBatchStagedWithPrecomputed(recs []Record, forceSync bool, largePayloads []stagedLargePayload) (StagedAppend, error) {
	hasTruncate := false
	for i := range recs {
		if recs[i].Type == RecShardReset {
			return StagedAppend{}, fmt.Errorf("%w: use AppendShardReset for RecShardReset", ErrInvalidRecord)
		}
		if recs[i].Type == RecShardTruncate {
			hasTruncate = true
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.closing {
		return StagedAppend{}, ErrWALClosed
	}
	if w.halted {
		return StagedAppend{}, w.haltedErrLocked()
	}
	if len(recs) == 0 {
		return StagedAppend{LSN: w.stagedLSN}, nil
	}

	rawBytes, err := batchRawSize(recs)
	if err != nil {
		return StagedAppend{}, err
	}
	for {
		if len(w.pending) > 0 && w.pendingBytes+rawBytes > maxDecodableBatchRawBytes {
			if err := w.waitOrLeadFlushLocked(w.stagedSeq); err != nil {
				return StagedAppend{}, err
			}
		} else if hasTruncate && w.flushing {
			// Wait for any in-flight flush so auto-commit watermarks publish
			// before checking the commit floor for RecShardTruncate.
			w.leaderCond.Wait()
		} else {
			break
		}
		if w.closed || w.closing {
			return StagedAppend{}, ErrWALClosed
		}
		if w.halted {
			return StagedAppend{}, w.haltedErrLocked()
		}
	}

	if hasTruncate {
		w.commitMu.RLock()
		for i := range recs {
			if recs[i].Type != RecShardTruncate {
				continue
			}
			sid := recs[i].ShardID
			persisted := w.persistedCommitted[sid]
			recorded := w.committed[sid]
			pendingAuto := w.pendingAutoCommits[sid]
			if recs[i].LSN < max(persisted, recorded, pendingAuto) {
				w.commitMu.RUnlock()
				return StagedAppend{}, fmt.Errorf("%w: shard %d truncate lsn %d, persisted commit %d, recorded commit %d, pending auto-commit %d",
					ErrTruncateBelowCommitted, sid, recs[i].LSN, persisted, recorded, pendingAuto)
			}
		}
		w.commitMu.RUnlock()
	}

	const stackPreparedCap = 16
	var (
		preparedBuf [stackPreparedCap]Record
		prepared    []Record
	)
	if len(recs) <= len(preparedBuf) {
		prepared = preparedBuf[:len(recs)]
	} else {
		prepared = make([]Record, len(recs))
	}

	addedBytes, lastLSN, err := w.prepareRecordsLocked(recs, largePayloads, prepared)
	if err != nil {
		return StagedAppend{}, err
	}

	lastRec := prepared[len(prepared)-1]
	doneCh, mySeq := w.commitStagedLocked(prepared, addedBytes, lastLSN, largePayloads)
	return w.planFlushLocked(lastRec.LSN, lastRec.Term, lastRec.PrefixHash, mySeq, doneCh, forceSync), nil
}

// AppendBatch appends a slice of records atomically to the WAL, returning the
// LSN of the last record in the batch (or StagedLSN if recs is empty).
func (w *WAL) AppendBatch(recs []Record) (uint64, error) {
	for i := range recs {
		if recs[i].Type == RecShardReset {
			return 0, fmt.Errorf("%w: use AppendShardReset for RecShardReset", ErrInvalidRecord)
		}
		if recs[i].Type == RecShardTruncate && w.IsShardForgotten(recs[i].ShardID) {
			if err := w.UnforgetShard(recs[i].ShardID); err != nil {
				return 0, err
			}
		}
	}
	sa, err := w.AppendBatchStaged(recs, false)
	if err != nil {
		return 0, err
	}
	if err := w.WaitDurable(sa); err != nil {
		return 0, err
	}
	return sa.LSN, nil
}

// AppendSync appends a single record and immediately flushes and Fdatasyncs it
// (along with any previously staged records), bypassing any configured T_wal delay.
func (w *WAL) AppendSync(rec Record) (uint64, error) {
	if rec.Type == RecShardReset {
		return 0, fmt.Errorf("%w: use AppendShardReset for RecShardReset", ErrInvalidRecord)
	}
	if rec.Type == RecShardTruncate && w.IsShardForgotten(rec.ShardID) {
		if err := w.UnforgetShard(rec.ShardID); err != nil {
			return 0, err
		}
	}
	sa, err := w.AppendStaged(rec, true)
	if err != nil {
		return 0, err
	}
	if err := w.WaitDurable(sa); err != nil {
		return 0, err
	}
	return sa.LSN, nil
}

// AppendShardReset durably resets shardID's (LastTerm, DurableLSN, PrefixHash)
// baseline in the WAL (for example when installing a cold snapshot at newLSN or
// wiping state back to 0). Replay, ReplayShard, and ReplayShardRange ignore all
// records for shardID written physically before the latest durable RecShardReset.
func (w *WAL) AppendShardReset(shardID uint32, term, newLSN, prefixHash uint64) error {
	targetCkpt := resetTargetCkpt(newLSN)

	// lock ckptMu across durable RecShardReset append and lowering wal.ckpt so
	// no concurrent WriteCheckpoints can race a stale pre-reset checkpoint onto
	// disk, and so wal.ckpt is never lowered before RecShardReset is durable.
	w.ckptMu.Lock()
	defer w.ckptMu.Unlock()

	w.mu.Lock()
	var stateErr error
	switch {
	case w.closed || w.closing:
		stateErr = ErrWALClosed
	case w.halted:
		stateErr = w.haltedErrLocked()
	}
	oldForgottenLSN, wasForgotten := w.forgotten[shardID]
	if stateErr == nil && wasForgotten {
		delete(w.forgotten, shardID)
		w.shardResetGen[shardID]++
	}
	w.mu.Unlock()
	if stateErr != nil {
		return stateErr
	}

	if wasForgotten {
		// Durably remove the forgotten marker from wal.ckpt BEFORE persisting
		// RecShardReset so a crash after RecShardReset syncs (with newLSN <=
		// oldForgottenLSN) cannot resurrect the forgotten entry on restart and
		// wipe subsequent post-reset commit watermarks.
		if err := w.persistCheckpointsLocked(); err != nil {
			w.mu.Lock()
			w.forgotten[shardID] = oldForgottenLSN
			w.mu.Unlock()
			return err
		}
	}

	w.commitMu.RLock()
	hadCommitAbove := w.committed[shardID] > newLSN || w.persistedCommitted[shardID] > newLSN
	w.commitMu.RUnlock()

	// Durably persist RecShardReset FIRST so a crash or I/O failure before
	// durability leaves the prior wal.ckpt intact. If a crash occurs after
	// RecShardReset syncs but before wal.ckpt is rewritten, loadCheckpoint
	// clamps the stale pre-reset checkpoint to the durable reset baseline.
	resetRec := Record{
		Type:       RecShardReset,
		ShardID:    shardID,
		Term:       term,
		LSN:        newLSN,
		PrefixHash: prefixHash,
	}
	sa, err := w.appendStagedWithPrecomputed(&resetRec, true, false, false, true, nil, nil, 0, false, nil)
	if err != nil {
		return err
	}
	if err := w.WaitDurable(sa); err != nil {
		return err
	}

	// leadFlushLocked already incremented w.shardResetGen[shardID] and clamped
	// w.committed / w.persistedCommitted / w.active.committed atomically when
	// RecShardReset became durable (before releasing w.flushing).
	return w.clampCkptAndCommittedLocked(shardID, targetCkpt, newLSN, hadCommitAbove)
}

// AppendShardTruncate durably appends a RecShardTruncate record that discards
// any earlier WAL records for shardID with LSN > targetLSN while preserving
// all earlier committed records <= targetLSN, resetting the shard's WAL tip to
// (targetTerm, targetLSN, targetHash).
//
// it returns ErrTruncateBelowCommitted and writes nothing when targetLSN is
// below the commit point persisted in wal.ckpt or recorded in memory.
func (w *WAL) AppendShardTruncate(shardID uint32, targetTerm, targetLSN, targetHash uint64) error {
	targetCkpt := resetTargetCkpt(targetLSN)

	w.ckptMu.Lock()
	defer w.ckptMu.Unlock()

	w.mu.RLock()
	var stateErr error
	switch {
	case w.closed || w.closing:
		stateErr = ErrWALClosed
	case w.halted:
		stateErr = w.haltedErrLocked()
	}
	w.mu.RUnlock()
	if stateErr != nil {
		return stateErr
	}

	// Reject truncation below either the persisted or in-memory commit watermark
	// so the commit point never regresses in memory or on disk.
	w.commitMu.RLock()
	persisted := w.persistedCommitted[shardID]
	recorded := w.committed[shardID]
	w.commitMu.RUnlock()
	if targetLSN < max(persisted, recorded) {
		return fmt.Errorf("%w: shard %d truncate lsn %d, persisted commit %d, recorded commit %d", ErrTruncateBelowCommitted, shardID, targetLSN, persisted, recorded)
	}

	w.mu.Lock()
	oldForgottenLSN, wasForgotten := w.forgotten[shardID]
	if wasForgotten {
		delete(w.forgotten, shardID)
		w.shardResetGen[shardID]++
	}
	w.mu.Unlock()
	if wasForgotten {
		// Durably remove the forgotten marker before persisting RecShardTruncate
		// so a crash after sync cannot resurrect the marker on restart.
		if err := w.persistCheckpointsLocked(); err != nil {
			w.mu.Lock()
			w.forgotten[shardID] = oldForgottenLSN
			w.mu.Unlock()
			return err
		}
	}

	// Durably persist RecShardTruncate FIRST so a crash or I/O failure before
	// durability leaves the prior wal.ckpt intact. If a crash occurs after
	// RecShardTruncate syncs but before wal.ckpt is clamped, loadCheckpoint
	// clamps any stale pre-truncate checkpoint to the post-truncate baseline.
	// checkTruncateCommit=true waits out any in-flight flush and atomically
	// verifies targetLSN >= max(persisted, recorded, pendingAutoCommits) under
	// w.mu right before staging RecShardTruncate.
	truncRec := Record{
		Type:       RecShardTruncate,
		ShardID:    shardID,
		Term:       targetTerm,
		LSN:        targetLSN,
		PrefixHash: targetHash,
	}
	sa, err := w.appendStagedWithPrecomputed(&truncRec, true, false, true, false, nil, nil, 0, false, nil)
	if err != nil {
		return err
	}
	if err := w.WaitDurable(sa); err != nil {
		return err
	}

	// leadFlushLocked already incremented w.shardResetGen[shardID] and clamped
	// commit maps atomically when RecShardTruncate became durable.
	return w.clampCkptAndCommittedLocked(shardID, targetCkpt, targetLSN, false)
}

// clampCkptAndCommittedLocked clamps shardID's checkpoint to <= targetCkpt and
// its committed LSN watermark to <= targetLSN, rewriting wal.ckpt if either
// value was lowered.  the caller locks w.ckptMu and leaves w.mu unlocked.
func (w *WAL) clampCkptAndCommittedLocked(shardID uint32, targetCkpt, targetLSN uint64, commitAlreadyClamped bool) error {
	var (
		ckptChanged   bool
		oldCkpt       uint64
		hadCkpt       bool
		commitChanged = commitAlreadyClamped
		oldCommit     uint64
		hadCommit     bool
		oldPersisted  uint64
		hadPersisted  bool
	)
	if cur, ok := w.ckpts[shardID]; ok && cur > targetCkpt {
		oldCkpt, hadCkpt = cur, true
		if targetCkpt == 0 {
			delete(w.ckpts, shardID)
		} else {
			w.ckpts[shardID] = targetCkpt
		}
		ckptChanged = true
	}

	w.commitMu.Lock()
	if cur, ok := w.committed[shardID]; ok && cur > targetLSN {
		oldCommit, hadCommit = cur, true
		if targetLSN == 0 {
			delete(w.committed, shardID)
		} else {
			w.committed[shardID] = targetLSN
		}
		commitChanged = true
	}
	if curP, ok := w.persistedCommitted[shardID]; ok && curP > targetLSN {
		oldPersisted, hadPersisted = curP, true
		if targetLSN == 0 {
			delete(w.persistedCommitted, shardID)
		} else {
			w.persistedCommitted[shardID] = targetLSN
		}
		commitChanged = true
	}
	if curC, ok := w.ckptCommitted[shardID]; ok && curC > targetLSN {
		commitChanged = true
	}
	w.syncDirtyCommitLocked(shardID)
	w.commitMu.Unlock()

	if !ckptChanged && !commitChanged {
		return nil
	}
	if err := w.persistCheckpointsLocked(); err != nil {
		if ckptChanged {
			if hadCkpt {
				w.ckpts[shardID] = oldCkpt
			} else {
				delete(w.ckpts, shardID)
			}
		}
		if hadCommit || hadPersisted {
			w.commitMu.Lock()
			if hadCommit {
				w.committed[shardID] = oldCommit
			}
			if hadPersisted {
				w.persistedCommitted[shardID] = oldPersisted
			}
			w.syncDirtyCommitLocked(shardID)
			w.commitMu.Unlock()
		}
		return err
	}
	return nil
}

// AppendTermBarrier flushes all pending buffered records together with a
// RecTermBarrier and immediately calls Fdatasync, bypassing any T_wal delay.
//
// The barrier starts term on shardID directly after the shard's last record.
// term must be above the shard's LastTerm, prevTerm must equal LastTerm, and
// prevLSN must equal the LSN of the shard's last staged record.  These are
// ShardState(shardID).LastTerm and DurableLSN once Flush returns, or 0 and 0
// for a shard with no records.  Otherwise it returns ErrInvalidTermBarrier
// and writes nothing.  After the barrier, a record of shardID with a lower
// term fails with ErrStaleTerm.
func (w *WAL) AppendTermBarrier(shardID uint32, term, prevTerm, prevLSN uint64) (uint64, error) {
	return w.AppendSync(Record{
		Type:    RecTermBarrier,
		ShardID: shardID,
		Term:    term,
		Payload: EncodeTermBarrier(TermBarrierPayload{
			Term:     term,
			PrevTerm: prevTerm,
			PrevLSN:  prevLSN,
		}),
	})
}

// Flush immediately writes and Fdatasyncs all pending buffered records.
// When no records are pending and no flush is in flight, Flush is an O(1)
// no-op performing no disk I/O.
func (w *WAL) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.closing {
		return ErrWALClosed
	}
	if w.halted {
		return w.haltedErrLocked()
	}
	if len(w.pending) == 0 && !w.flushing {
		return nil
	}
	return w.waitOrLeadFlushLocked(w.stagedSeq)
}

// FlushSync is an alias for Flush that forces an immediate durable Fdatasync
// of all pending records (e.g., on RF=1 transition drain or checkpoint).
func (w *WAL) FlushSync() error {
	return w.Flush()
}

// MaybeFlush flushes pending records if any are buffered and either WALDelay()
// is 0, the T_wal window has elapsed, or pendingBytes >= maxBatchBytes.
func (w *WAL) MaybeFlush() (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.closing {
		return false, ErrWALClosed
	}
	if w.halted {
		return false, w.haltedErrLocked()
	}
	if len(w.pending) == 0 {
		return false, nil
	}
	delay := w.WALDelay()
	if delay == 0 || w.pendingBytes >= w.maxBatchBytes || w.clock.MonoNow()-w.firstPendingMono >= delay {
		if err := w.waitOrLeadFlushLocked(w.stagedSeq); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// checkTerm checks r against prev, the last staged state of r's shard.  A
// record must not have a term below prev.LastTerm, and a RecTermBarrier must
// follow the rules in AppendTermBarrier.
func checkTerm(prev ShardState, r *Record) error {
	if r.Type == RecTermBarrier {
		tb, err := DecodeTermBarrier(r.Payload)
		if err != nil {
			return err
		}
		if tb.Term != r.Term || tb.Term <= prev.LastTerm || tb.PrevTerm != prev.LastTerm || tb.PrevLSN != prev.DurableLSN {
			return fmt.Errorf("%w: shard %d record term %d barrier %+v, shard last term %d last lsn %d",
				ErrInvalidTermBarrier, r.ShardID, r.Term, tb, prev.LastTerm, prev.DurableLSN)
		}
		return nil
	}
	if r.Term < prev.LastTerm {
		return fmt.Errorf("%w: shard %d term %d, last term %d", ErrStaleTerm, r.ShardID, r.Term, prev.LastTerm)
	}
	return nil
}

// prepareRecordsLocked validates and normalizes recs into prepared without
// mutating committed WAL state so validation failures are completely atomic.
// Small payloads are copied into w.pendingArena before hashing (and rolled back
// on error), while large payloads use the slices already cloned and hashed
// off-lock.
func (w *WAL) prepareRecordsLocked(recs []Record, largePayloads []stagedLargePayload, prepared []Record) (int, uint64, error) {
	totalBytes := 0
	nextLSN := w.stagedLSN
	var (
		localShardsArr [8]ShardState
		localShardsLen int
		localShardsMap map[uint32]ShardState
	)
	if len(recs) > len(localShardsArr) {
		localShardsMap = make(map[uint32]ShardState, len(recs))
	}
	arenaStart := len(w.pendingArena)
	rollbackArena := func() {
		if arenaStart == 0 && cap(w.pendingArena) > walScratchMaxCap {
			w.pendingArena = nil
		} else {
			w.pendingArena = w.pendingArena[:arenaStart]
		}
	}

	for i := range recs {
		sz, err := encodedRecordSize(&recs[i])
		if err != nil {
			rollbackArena()
			return 0, 0, err
		}
		totalBytes += sz
		if totalBytes > maxDecodableBatchRawBytes {
			rollbackArena()
			return 0, 0, fmt.Errorf("%w: batch raw size %d exceeds maximum %d", ErrInvalidRecord, totalBytes, maxDecodableBatchRawBytes)
		}

		r := recs[i]
		var (
			precomputedHash uint64
			hasPrecomputed  bool
		)
		if i < len(largePayloads) && largePayloads[i].payload != nil {
			r.Payload = largePayloads[i].payload
			precomputedHash = largePayloads[i].hash
			hasPrecomputed = largePayloads[i].hasHash
		} else if len(r.Payload) > 0 {
			start := len(w.pendingArena)
			w.pendingArena = append(w.pendingArena, r.Payload...)
			r.Payload = w.pendingArena[start:len(w.pendingArena):len(w.pendingArena)]
		} else {
			r.Payload = nil
		}

		var (
			prevSt ShardState
			ok     bool
		)
		localIdx := -1
		if localShardsMap != nil {
			prevSt, ok = localShardsMap[r.ShardID]
		} else {
			for j := 0; j < localShardsLen; j++ {
				if localShardsArr[j].ShardID == r.ShardID {
					prevSt = localShardsArr[j]
					ok = true
					localIdx = j
					break
				}
			}
		}
		if !ok {
			prevSt = w.stagedShards[r.ShardID]
		}
		if r.Type == RecShardReset {
			if r.LSN > nextLSN {
				nextLSN = r.LSN
			}
		} else if r.Type == RecShardTruncate {
			if !w.perShardLSN {
				singleShard := len(w.stagedShards) == 0
				if len(w.stagedShards) == 1 {
					_, singleShard = w.stagedShards[r.ShardID]
				}
				if singleShard {
					for j := range recs {
						if recs[j].ShardID != r.ShardID {
							singleShard = false
							break
						}
					}
				}
				if singleShard {
					nextLSN = r.LSN
				} else if r.LSN > nextLSN {
					nextLSN = r.LSN
				}
			} else if r.LSN > nextLSN {
				nextLSN = r.LSN
			}
		} else {
			if w.perShardLSN {
				if r.LSN == 0 {
					r.LSN = prevSt.DurableLSN + 1
				} else if r.LSN <= prevSt.DurableLSN {
					rollbackArena()
					return 0, 0, fmt.Errorf("%w: shard %d got %d, last %d", ErrNonMonotonicLSN, r.ShardID, r.LSN, prevSt.DurableLSN)
				}
				if r.LSN > nextLSN {
					nextLSN = r.LSN
				}
			} else {
				if r.LSN == 0 {
					nextLSN++
					r.LSN = nextLSN
				} else {
					if r.LSN <= nextLSN {
						rollbackArena()
						return 0, 0, fmt.Errorf("%w: got %d, last %d", ErrNonMonotonicLSN, r.LSN, nextLSN)
					}
					nextLSN = r.LSN
				}
			}
			if err := checkTerm(prevSt, &r); err != nil {
				rollbackArena()
				return 0, 0, err
			}
			var expectedHash uint64
			if hasPrecomputed {
				expectedHash = nextPrefixHashWithPayloadHash(prevSt.PrefixHash, r.Term, r.LSN, r.Type, precomputedHash)
			} else {
				expectedHash = NextPrefixHash(prevSt.PrefixHash, r.Term, r.LSN, r.Type, r.Payload)
			}
			if r.PrefixHash == 0 {
				r.PrefixHash = expectedHash
			} else if r.PrefixHash != expectedHash {
				rollbackArena()
				return 0, 0, fmt.Errorf("%w: shard %d lsn %d got 0x%x want 0x%x", ErrPrefixHashMismatch, r.ShardID, r.LSN, r.PrefixHash, expectedHash)
			}
		}

		updatedSt := ShardState{
			ShardID:    r.ShardID,
			LastTerm:   r.Term,
			DurableLSN: r.LSN,
			PrefixHash: r.PrefixHash,
		}
		if localShardsMap != nil {
			localShardsMap[r.ShardID] = updatedSt
		} else if localIdx >= 0 {
			localShardsArr[localIdx] = updatedSt
		} else {
			localShardsArr[localShardsLen] = updatedSt
			localShardsLen++
		}
		prepared[i] = r
	}

	return totalBytes, nextLSN, nil
}

func (w *WAL) commitStagedLocked(prepared []Record, addedBytes int, lastLSN uint64, largePayloads []stagedLargePayload) (<-chan struct{}, uint64) {
	if len(w.pending) == 0 {
		w.firstPendingMono = w.clock.MonoNow()
	}
	if w.pendingDone == nil {
		w.pendingDone = make(chan struct{})
	}
	doneCh := w.pendingDone

	w.pending = append(w.pending, prepared...)
	for i := range largePayloads {
		if largePayloads[i].pooled != nil {
			w.pendingPooled = append(w.pendingPooled, largePayloads[i].pooled)
		}
	}
	w.pendingBytes += addedBytes
	w.pendingBytesAtomic.Store(int64(w.pendingBytes + w.detachedBytes))
	w.stagedSeq += uint64(len(prepared))
	mySeq := w.stagedSeq
	if w.perShardLSN {
		if lastLSN > w.stagedLSN {
			w.stagedLSN = lastLSN
		}
	} else {
		w.stagedLSN = lastLSN
	}
	for i := range prepared {
		r := &prepared[i]
		w.stagedShards[r.ShardID] = ShardState{
			ShardID:    r.ShardID,
			LastTerm:   r.Term,
			DurableLSN: r.LSN,
			PrefixHash: r.PrefixHash,
		}
	}
	return doneCh, mySeq
}

func (w *WAL) syncFile(f sys.File) error {
	if w.disableSync {
		return nil
	}
	return f.Fdatasync()
}

func (w *WAL) syncDir() error {
	if w.disableSync {
		return nil
	}
	return w.fs.SyncDir()
}

func (w *WAL) recordOpError(op string) {
	switch op {
	case "fsync":
		w.fsyncErrors.Add(1)
	case "write":
		w.writeErrors.Add(1)
	case "rotate":
		w.rotateErrors.Add(1)
	case "checkpoint":
		w.checkpointErrors.Add(1)
	case "reclaim":
		w.reclaimErrors.Add(1)
	case "forget":
		w.forgetErrors.Add(1)
	}
}

func (w *WAL) haltedErrLocked() error {
	return fmt.Errorf("%w: %w", ErrWALHalted, w.haltErr)
}

func (w *WAL) haltLocked(op string, cause error) error {
	w.recordOpError(op)
	if !w.halted {
		w.halted = true
		w.haltErr = cause
		if cause != nil {
			w.haltErrStr = cause.Error()
		}
		w.haltedAtomic.Store(true)
		// the pending batch cannot flush again.  keep its length so Close
		// reports the lost writes without holding their payloads.
		clear(w.pending)
		w.pendingArena = nil
		w.pendingBytes = 0
		w.pendingBytesAtomic.Store(int64(w.detachedBytes))
		w.Logger().Error("wal: permanently halted on I/O error", "op", op, "err", cause)
	}
	w.stopFlushTimerLocked()
	// a failed reset can leave the staged LSN below the last synced
	// record.  after a halt only the durable records remain.
	if w.stagedLSN < w.durableLSN {
		w.stagedLSN = w.durableLSN
	}
	clear(w.stagedShards)
	for sid, st := range w.durableShards {
		w.stagedShards[sid] = st
	}
	if len(w.pendingPooled) > 0 {
		releaseWALBufs(w.pendingPooled)
		w.pendingPooled = nil
	}
	if w.pendingDone != nil {
		close(w.pendingDone)
		w.pendingDone = nil
		w.pendingLeaderWaiter = false
	}
	return w.haltedErrLocked()
}

// shardStatesLocked returns every durable ShardState sorted by ShardID, for
// the header of the next segment.
func (w *WAL) shardStatesLocked() []ShardState {
	if len(w.durableShards) == 0 {
		return nil
	}
	states := make([]ShardState, 0, len(w.durableShards))
	for _, st := range w.durableShards {
		states = append(states, st)
	}
	sort.Slice(states, func(i, j int) bool {
		return states[i].ShardID < states[j].ShardID
	})
	return states
}

func (w *WAL) nextSealNonce(segID uint64, createdSec int64, baseLSN uint64, numStates int) uint64 {
	if _, isReal := w.clock.(*sys.RealClock); isReal {
		var b [8]byte
		if _, err := rand.Read(b[:]); err == nil {
			return binary.LittleEndian.Uint64(b[:])
		}
		return uint64(w.clock.Now().UnixNano())
	}
	// Derive a deterministic salt under simulated clocks so same-seed runs
	// produce byte-identical segment files on disk.
	var buf [32]byte
	binary.LittleEndian.PutUint64(buf[0:8], segID)
	binary.LittleEndian.PutUint64(buf[8:16], uint64(createdSec))
	binary.LittleEndian.PutUint64(buf[16:24], baseLSN)
	binary.LittleEndian.PutUint64(buf[24:32], uint64(numStates))
	return xxhash.Sum64(buf[:])
}

func (w *WAL) createSegmentFile(segID uint64, createdSec int64, baseLSN uint64, states []ShardState) (*segmentMeta, error) {
	name := segmentFilename(segID)
	f, err := w.fs.Open(name)
	if err != nil {
		return nil, err
	}
	if p, ok := f.(sys.Preallocator); ok && w.segmentBytes > 0 {
		_ = p.Preallocate(w.segmentBytes)
	}
	sealNonce := w.nextSealNonce(segID, createdSec, baseLSN, len(states))
	var segFlags uint16
	if w.perShardLSN {
		segFlags |= segmentFlagPerShardLSN
	}
	hdr := encodeSegmentHeader(segmentHeader{
		Version:    segmentVersion,
		Flags:      segFlags,
		SegmentID:  segID,
		CreatedSec: createdSec,
		BaseLSN:    baseLSN,
		SealNonce:  sealNonce,
		States:     states,
	})
	if n, wErr := f.Pwrite(hdr, 0); wErr != nil || n != len(hdr) {
		_ = f.Close()
		if wErr == nil {
			wErr = io.ErrShortWrite
		}
		return nil, wErr
	}
	if sErr := w.syncFile(f); sErr != nil {
		_ = f.Close()
		return nil, sErr
	}
	if dErr := w.syncDir(); dErr != nil {
		_ = f.Close()
		return nil, dErr
	}
	return &segmentMeta{
		id:         segID,
		name:       name,
		file:       f,
		sealed:     false,
		sealNonce:  sealNonce,
		dataOff:    int64(len(hdr)),
		writeOff:   int64(len(hdr)),
		fileSize:   int64(len(hdr)),
		shardSpans: make(map[uint32]*ShardSpan),
		shardBytes: make(map[uint32]int64),
	}, nil
}

// waitOrLeadFlushLocked ensures all records with seq <= targetSeq are durable
// on disk via leader/follower group commit.  the caller locks w.mu; on
// return w.mu.Lock() is still held.
func (w *WAL) waitOrLeadFlushLocked(targetSeq uint64) error {
	for w.durableSeq < targetSeq {
		if w.halted {
			return w.haltedErrLocked()
		}
		if w.closed {
			return ErrWALClosed
		}
		if w.closing || w.flushing {
			w.leaderCond.Wait()
			continue
		}
		if len(w.pending) == 0 {
			break
		}
		if err := w.leadFlushLocked(); err != nil {
			return err
		}
	}
	return nil
}

// leadFlushLocked performs one group-commit batch write+Fdatasync as the sole
// flush leader, releasing w.mu across segment creation, encoding, Pwrite,
// Fdatasync, and post-sync segment rotation so concurrent writers keep staging
// into a recycled pending buffer.
// the caller locks w.mu with !w.flushing && len(w.pending) > 0.
func (w *WAL) leadFlushLocked() error {
	return w.leadFlushLockedWithCommitOnly(false)
}

func (w *WAL) leadFlushLockedWithCommitOnly(allowCommitOnly bool) error {
	if w.halted {
		return w.haltedErrLocked()
	}
	if len(w.pending) == 0 {
		if !allowCommitOnly || w.active == nil || w.active.recordCount == 0 || w.active.writeOff > math.MaxUint32 {
			return nil
		}
	}

	w.flushing = true
	w.inFlightMaxSeq = 0
	var (
		muUnlocked     bool
		batchDone      chan struct{}
		batchDoneClose bool
		flushDone      bool
	)
	defer func() {
		if flushDone {
			return
		}
		if muUnlocked {
			w.mu.Lock()
		}
		w.inFlightCommits = nil
		w.inFlightDone = nil
		w.inFlightCommitOnly = false
		if w.detachedBytes != 0 {
			w.detachedBytes = 0
			w.pendingBytesAtomic.Store(int64(w.pendingBytes))
		}
		if !w.halted {
			_ = w.haltLocked("write", errors.New("statestore/wal: panic during flush"))
		}
		if batchDone != nil && !batchDoneClose {
			close(batchDone)
			batchDoneClose = true
		}
		w.flushing = false
		w.inFlightMaxSeq = 0
		w.leaderCond.Broadcast()
	}()

	// Ensure an active segment exists off-lock.
	if w.active == nil {
		segID := w.nextSegID
		createdSec := w.clock.Now().Unix()
		baseLSN := w.durableLSN
		states := w.shardStatesLocked()
		muUnlocked = true
		w.mu.Unlock()

		newSeg, err := w.createSegmentFile(segID, createdSec, baseLSN, states)

		w.mu.Lock()
		muUnlocked = false
		if err != nil {
			hErr := w.haltLocked("rotate", err)
			w.flushing = false
			w.inFlightMaxSeq = 0
			flushDone = true
			w.leaderCond.Broadcast()
			return hErr
		}
		w.segments = append(w.segments, newSeg)
		w.active = newSeg
		w.nextSegID = segID + 1
		if w.halted {
			w.flushing = false
			w.inFlightMaxSeq = 0
			flushDone = true
			w.leaderCond.Broadcast()
			return w.haltedErrLocked()
		}
		if len(w.pending) == 0 {
			w.flushing = false
			w.inFlightMaxSeq = 0
			flushDone = true
			w.leaderCond.Broadcast()
			return nil
		}
	}

	// Guard uint32 ShardSpan offsets before appending.
	if w.active.writeOff > math.MaxUint32 && w.active.recordCount > 0 {
		if err := w.sealAndRotateOffLockLocked(); err != nil {
			w.flushing = false
			w.inFlightMaxSeq = 0
			flushDone = true
			w.leaderCond.Broadcast()
			return err
		}
		if len(w.pending) == 0 {
			w.flushing = false
			w.inFlightMaxSeq = 0
			flushDone = true
			w.leaderCond.Broadcast()
			return nil
		}
	}

	var (
		batch       []Record
		batchArena  []byte
		batchPooled []*[]byte
		batchMaxSeq uint64
	)
	if len(w.pending) > 0 {
		// Stop the timer for the batch being flushed before releasing w.mu so any
		// follower that stages new records during I/O can arm a fresh timer.
		w.stopFlushTimerLocked()

		batch = w.pending
		batchArena = w.pendingArena
		batchPooled = w.pendingPooled
		batchDone = w.pendingDone
		batchMaxSeq = w.stagedSeq
		w.pending = w.recyclePending[:0]
		w.pendingArena = w.recycleArena[:0]
		w.pendingPooled = w.recyclePooled[:0]
		w.pendingDone = nil
		w.pendingLeaderWaiter = false
		w.inFlightMaxSeq = batchMaxSeq
		w.recyclePending = nil
		w.recycleArena = nil
		w.recyclePooled = nil
		// keep this batch in the shared budget while the stripe writes it.
		// otherwise each stripe can detach a full node budget during a stall.
		if w.stripeCount > 1 {
			w.detachedBytes = w.pendingBytes
		} else {
			w.pendingBytesAtomic.Store(0)
		}
		w.pendingBytes = 0
		w.firstPendingMono = 0
	} else {
		// Commit-only WAL batch: attach a dedicated completion channel so
		// concurrent WaitForCommitBatch callers join this single Fdatasync.
		batchDone = make(chan struct{})
		batchMaxSeq = w.durableSeq
	}

	activeFile := w.active.file
	activeSegID := w.active.id
	batchOff := w.active.writeOff
	lz4Enabled := w.lz4Enabled
	lz4MaxBatchBytes := w.lz4MaxBatchBytes
	perShardLSN := w.perShardLSN

	// store commit watermarks in the same WAL batch as the records so foreground
	// writes can skip rewriting wal.ckpt.  skip shards with a reset or truncate
	// in this batch so recovery cannot restore a watermark from the old prefix.
	var resetShards map[uint32]struct{}
	batchRawBytes := 0
	for i := range batch {
		if batch[i].Type == RecShardReset || batch[i].Type == RecShardTruncate {
			if resetShards == nil {
				resetShards = make(map[uint32]struct{}, 1)
			}
			resetShards[batch[i].ShardID] = struct{}{}
		}
		batchRawBytes += recordHeaderSize + len(batch[i].Payload)
	}
	type dirtyCommit struct {
		entry    checkpointEntry
		resetGen uint64
	}
	var dirtyCommits []dirtyCommit
	addDirtyCommit := func(sid uint32, lsn uint64) {
		if lsn <= w.persistedCommitted[sid] {
			return
		}
		if _, isReset := resetShards[sid]; isReset {
			return
		}
		if _, isForg := w.forgotten[sid]; isForg {
			return
		}
		// Never emit a commit watermark above what this shard will have
		// durably on disk once this batch lands.
		if st, hasShard := w.stagedShards[sid]; hasShard && lsn > st.DurableLSN {
			if st.DurableLSN <= w.persistedCommitted[sid] {
				return
			}
			lsn = st.DurableLSN
		}
		dirtyCommits = append(dirtyCommits, dirtyCommit{
			entry:    checkpointEntry{ShardID: sid, LSN: lsn},
			resetGen: w.shardResetGen[sid],
		})
	}
	w.commitMu.RLock()
	if len(w.dirtyCommitted) > 0 || len(w.pendingAutoCommits) > 0 {
		w.dirtyCommitScanEntries.Add(int64(len(w.dirtyCommitted) + len(w.pendingAutoCommits)))
		dirtyCommits = make([]dirtyCommit, 0, len(w.dirtyCommitted)+len(w.pendingAutoCommits))
		for sid := range w.dirtyCommitted {
			addDirtyCommit(sid, max(w.committed[sid], w.pendingAutoCommits[sid]))
		}
		for sid, lsn := range w.pendingAutoCommits {
			if _, inDirty := w.dirtyCommitted[sid]; !inDirty {
				addDirtyCommit(sid, max(w.committed[sid], lsn))
			}
		}
	}
	w.commitMu.RUnlock()
	clear(w.pendingAutoCommits)

	var batchCommits []checkpointEntry
	if len(dirtyCommits) > 0 {
		commitsBytes := 4 + len(dirtyCommits)*checkpointEntrySize
		if batchRawBytes+commitsBytes > maxDecodableBatchRawBytes {
			dirtyCommits = nil
		} else {
			if len(dirtyCommits) > 1 {
				sort.Slice(dirtyCommits, func(i, j int) bool {
					return dirtyCommits[i].entry.ShardID < dirtyCommits[j].entry.ShardID
				})
			}
			batchCommits = make([]checkpointEntry, len(dirtyCommits))
			for i := range dirtyCommits {
				batchCommits[i] = dirtyCommits[i].entry
			}
		}
	}

	if len(batch) == 0 && len(batchCommits) == 0 {
		close(batchDone)
		batchDoneClose = true
		w.flushing = false
		w.inFlightMaxSeq = 0
		flushDone = true
		w.leaderCond.Broadcast()
		return nil
	}

	w.inFlightCommits = batchCommits
	w.inFlightDone = batchDone
	w.inFlightCommitOnly = len(batch) == 0
	muUnlocked = true
	w.mu.Unlock()

	var ioErr error
	ioOp := "write"
	w.encScratch.lz4MaxBatchBytes = lz4MaxBatchBytes
	frame, rawLen, compressed, encErr := encodeBatchFrameFullWithScratch(activeSegID, batch, batchCommits, lz4Enabled, perShardLSN, &w.encScratch)
	if len(batchPooled) > 0 {
		// Payloads are now copied into encScratch.rawBuf (or encoding failed).
		// Drop payload refs and return pooled buffers off-lock before Pwrite /
		// Fdatasync so concurrent writers can immediately reuse them.
		for i := range batch {
			batch[i].Payload = nil
		}
		releaseWALBufs(batchPooled)
	}
	if encErr != nil {
		ioErr = encErr
		ioOp = "write"
	} else {
		ioStart := w.clock.MonoNow()
		n, wErr := activeFile.Pwrite(frame, batchOff)
		if wErr != nil || n != len(frame) {
			if wErr == nil {
				wErr = io.ErrShortWrite
			}
			ioErr = wErr
			ioOp = "write"
		} else if !w.disableSync {
			if sErr := activeFile.Fdatasync(); sErr != nil {
				// fsyncgate: never retry Fdatasync; immediately latch halted state.
				ioErr = sErr
				ioOp = "fsync"
			} else {
				dur := w.clock.MonoNow() - ioStart
				if dur < 0 {
					dur = 0
				}
				w.recordFsyncDuration(dur.Microseconds())
			}
		}
	}

	w.mu.Lock()
	muUnlocked = false

	w.inFlightCommits = nil
	w.inFlightDone = nil
	w.inFlightCommitOnly = false
	if w.detachedBytes != 0 {
		w.detachedBytes = 0
		w.pendingBytesAtomic.Store(int64(w.pendingBytes))
	}
	if ioErr != nil {
		clear(batch)
		w.encScratch.resetOrShrink(walScratchMaxCap / max(1, w.stripeCount))
		err := w.haltLocked(ioOp, ioErr)
		if batchDone != nil {
			close(batchDone)
			batchDoneClose = true
		}
		w.flushing = false
		w.inFlightMaxSeq = 0
		flushDone = true
		w.leaderCond.Broadcast()
		return err
	}

	// Batch is now durable on disk. Advance active segment & WAL durable state.
	w.active.writeOff = batchOff + int64(len(frame))
	w.active.fileSize = w.active.writeOff

	var batchMaxLSN uint64
	batchHasTruncate := false
	type resetClamp struct {
		shardID uint32
		maxLSN  uint64
	}
	var resetClamps []resetClamp
	for i := range batch {
		r := &batch[i]
		if w.active.recordCount == 0 && i == 0 {
			w.active.minLSN = r.LSN
			w.active.maxLSN = r.LSN
		} else {
			if r.LSN < w.active.minLSN {
				w.active.minLSN = r.LSN
			}
			if r.LSN > w.active.maxLSN {
				w.active.maxLSN = r.LSN
			}
		}
		if r.LSN > batchMaxLSN {
			batchMaxLSN = r.LSN
		}
		switch r.Type {
		case RecShardReset:
			w.active.hasShardReset = true
			delete(w.shardTruncates, r.ShardID)
			w.shardResetPos[r.ShardID] = shardResetLoc{
				segID:    w.active.id,
				batchOff: batchOff,
				recIdx:   i,
				baseLSN:  r.LSN,
			}
			w.shardResetAnchors[r.ShardID] = Record{
				Type:       RecShardReset,
				ShardID:    r.ShardID,
				Term:       r.Term,
				LSN:        r.LSN,
				PrefixHash: r.PrefixHash,
			}
			w.shardResetGen[r.ShardID]++
			resetClamps = append(resetClamps, resetClamp{shardID: r.ShardID, maxLSN: r.LSN})
		case RecShardTruncate:
			w.active.hasShardReset = true
			batchHasTruncate = true
			w.shardTruncates[r.ShardID] = append(w.shardTruncates[r.ShardID], shardTruncateRule{
				segID:     w.active.id,
				batchOff:  batchOff,
				recIdx:    i,
				targetLSN: r.LSN,
				target:    shardStateAt(r),
			})
			w.shardResetGen[r.ShardID]++
			resetClamps = append(resetClamps, resetClamp{shardID: r.ShardID, maxLSN: r.LSN})
		}
		updateShardSpan(w.active.shardSpans, batchOff, uint32(len(frame)), r)
		w.durableShards[r.ShardID] = ShardState{
			ShardID:    r.ShardID,
			LastTerm:   r.Term,
			DurableLSN: r.LSN,
			PrefixHash: r.PrefixHash,
		}
		if _, wasForg := w.forgotten[r.ShardID]; wasForg {
			delete(w.forgotten, r.ShardID)
			w.shardResetGen[r.ShardID]++
		}
	}
	if len(batch) > 0 {
		w.active.recordCount += uint32(len(batch))
		if w.active.shardBytes == nil {
			w.active.shardBytes = make(map[uint32]int64)
		}
		attributeBatchShardBytes(w.active.shardBytes, w.shardRetainedBytes, batch, int64(len(frame)))
	}

	// Atomically clamp commit watermarks for any durable RecShardReset or
	// RecShardTruncate before releasing w.flushing so no subsequent batch
	// flush for another shard can piggyback a stale pre-reset commit point.
	if len(resetClamps) > 0 || len(dirtyCommits) > 0 {
		w.commitMu.Lock()
		for _, rc := range resetClamps {
			clampCommitMap(w.active.committed, rc.shardID, rc.maxLSN)
			clampCommitMap(w.committed, rc.shardID, rc.maxLSN)
			clampCommitMap(w.persistedCommitted, rc.shardID, rc.maxLSN)
			w.syncDirtyCommitLocked(rc.shardID)
		}
		for _, dc := range dirtyCommits {
			sid := dc.entry.ShardID
			if w.shardResetGen[sid] != dc.resetGen {
				continue
			}
			if _, isForg := w.forgotten[sid]; isForg {
				continue
			}
			if dc.entry.LSN > w.committed[sid] {
				w.committed[sid] = dc.entry.LSN
			}
			if dc.entry.LSN > w.persistedCommitted[sid] {
				w.persistedCommitted[sid] = dc.entry.LSN
			}
			w.syncDirtyCommitLocked(sid)
			if w.active.committed == nil {
				w.active.committed = make(map[uint32]uint64, len(dirtyCommits))
			}
			if dc.entry.LSN > w.active.committed[sid] {
				w.active.committed[sid] = dc.entry.LSN
			}
		}
		w.commitMu.Unlock()
	}

	if len(batch) > 0 {
		if !w.perShardLSN && batchHasTruncate && len(w.durableShards) <= 1 {
			w.durableLSN = batch[len(batch)-1].LSN
		} else if w.perShardLSN || w.active.hasShardReset {
			w.durableLSN = max(w.durableLSN, batchMaxLSN)
		} else {
			w.durableLSN = batch[len(batch)-1].LSN
		}
		w.durableLSNAtomic.Store(w.durableLSN)
		w.durableSeq = batchMaxSeq
		w.durableSeqAtomic.Store(batchMaxSeq)
		w.recomputeOldestRetainedLSNLocked()
	}

	w.batchesWritten++
	if compressed {
		w.lz4Batches++
	} else {
		w.rawBatches++
	}
	w.recordsWritten += int64(len(batch))
	w.rawBytesWritten += int64(rawLen)
	w.diskBytesWritten += int64(len(frame))

	if len(batch) > 0 {
		clear(batch)
		if cap(batch) > walPendingMaxCap/max(1, w.stripeCount) {
			w.recyclePending = nil
		} else {
			w.recyclePending = batch[:0]
		}
		if cap(batchArena) > walScratchMaxCap/max(1, w.stripeCount) {
			w.recycleArena = nil
		} else {
			w.recycleArena = batchArena[:0]
		}
		if cap(batchPooled) > walPendingMaxCap/max(1, w.stripeCount) {
			w.recyclePooled = nil
		} else {
			w.recyclePooled = batchPooled[:0]
		}
	}
	w.encScratch.resetOrShrink(walScratchMaxCap / max(1, w.stripeCount))

	// Wake all followers from this durable batch IMMEDIATELY — before any
	// off-lock segment rotation runs! Because durableSeqAtomic >= batchMaxSeq is
	// already visible, followers return nil lock-free with zero rotation stall.
	if batchDone != nil {
		close(batchDone)
		batchDoneClose = true
	}

	if w.active.writeOff >= w.segmentBytes {
		// Batch is already Fdatasync-durable and committed in w.durableLSN.
		// If post-sync rotation fails, sealAndRotateOffLockLocked latches
		// w.halted for all future operations while THIS flush succeeds so
		// callers do not roll back a mutation already committed on disk.
		_ = w.sealAndRotateOffLockLocked()
	}

	w.flushing = false
	w.inFlightMaxSeq = 0
	flushDone = true
	if len(w.pending) > 0 && w.flushTimer == nil && !w.halted && !w.closing {
		if delay := w.WALDelay(); delay > 0 {
			rem := delay - (w.clock.MonoNow() - w.firstPendingMono)
			if rem <= 0 {
				rem = time.Nanosecond
			}
			w.scheduleFlushTimerLocked(rem)
		}
	}
	w.leaderCond.Broadcast()
	return nil
}

func sortedCommitsFromMap(m map[uint32]uint64) []checkpointEntry {
	if len(m) == 0 {
		return nil
	}
	out := make([]checkpointEntry, 0, len(m))
	for sid, lsn := range m {
		if lsn > 0 {
			out = append(out, checkpointEntry{ShardID: sid, LSN: lsn})
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ShardID < out[j].ShardID
	})
	return out
}

// sealAndRotateOffLockLocked seals the active segment's footer and opens the
// next active segment with all disk I/O executed off w.mu.
// the caller locks w.mu with w.flushing == true and w.active != nil.
func (w *WAL) sealAndRotateOffLockLocked() error {
	seg := w.active
	spans := sortedSpansFromMap(seg.shardSpans)
	commits := sortedCommitsFromMap(seg.committed)
	footerOff := seg.writeOff
	var trailerFlags uint16
	if w.perShardLSN || seg.hasShardReset {
		trailerFlags |= trailerFlagPerShardLSN
	}
	if seg.hasShardReset {
		trailerFlags |= trailerFlagHasShardReset
	}
	footerAndTrailer, err := encodeFooterAndTrailer(seg.id, seg.sealNonce, uint64(footerOff), seg.minLSN, seg.maxLSN, spans, commits, trailerFlags)
	if err != nil {
		return w.haltLocked("rotate", err)
	}

	oldFile := seg.file
	nextSegID := w.nextSegID
	createdSec := w.clock.Now().Unix()
	baseLSN := w.durableLSN
	states := w.shardStatesLocked()

	// Release w.mu across footer write/Fdatasync and next-segment creation so
	// concurrent writers keep staging into w.pending without blocking. Keep
	// oldFile open until we re-acquire exclusive w.mu.Lock() so any concurrent
	// replay with w.mu read-locked never reads from a closed handle.
	unlocked := false
	defer func() {
		if unlocked {
			w.mu.Lock()
		}
	}()
	unlocked = true
	w.mu.Unlock()

	sealedSize := footerOff + int64(len(footerAndTrailer))
	var sealErr error
	n, wErr := oldFile.Pwrite(footerAndTrailer, footerOff)
	if wErr != nil || n != len(footerAndTrailer) {
		if wErr == nil {
			wErr = io.ErrShortWrite
		}
		sealErr = wErr
	} else {
		// XFS can keep blocks reserved past the trailer after close.
		// truncate at EOF so pinned segments do not hold those blocks.
		sealErr = oldFile.Truncate(sealedSize)
		if sealErr == nil {
			sealErr = w.syncFile(oldFile)
		}
	}

	var newSeg *segmentMeta
	var openErr error
	if sealErr == nil {
		newSeg, openErr = w.createSegmentFile(nextSegID, createdSec, baseLSN, states)
	}

	w.mu.Lock()
	unlocked = false

	if sealErr != nil {
		return w.haltLocked("rotate", sealErr)
	}

	// Footer is durable; detach oldFile under exclusive w.mu.Lock(). If any
	// off-lock replay pins this segment, defer closing oldFile until
	// the last reader unpins it.
	seg.file = nil
	seg.sealed = true
	seg.dataEndOff = footerOff
	seg.fileSize = sealedSize
	seg.sortedSpans = spans
	seg.shardSpans = nil
	w.active = nil
	if seg.pinCount > 0 {
		seg.deferredClose = oldFile
	} else {
		_ = oldFile.Close()
	}

	if openErr != nil {
		return w.haltLocked("rotate", openErr)
	}

	w.segments = append(w.segments, newSeg)
	w.active = newSeg
	w.nextSegID = nextSegID + 1
	return nil
}

type replaySegPlan struct {
	seg          *segmentMeta
	segID        uint64
	segName      string
	file         sys.File // non-nil only when active segment handle was pinned at snapshot time
	startOff     int64
	endLimit     int64
	dataEnd      int64
	skipBatchOff int64
	skipUpToIdx  int
}

// LastOff identifies the start of a batch.  dataEnd excludes the footer
// and all records appended after the scan began.
func (p *replaySegPlan) hasBatch(off int64) bool {
	return off <= p.endLimit && off < p.dataEnd
}

// a cursor releases each segment as it advances.  WAL.Close still waits
// for the last segment and its file handle.
func (w *WAL) unpinReplayPlans(plans []replaySegPlan, done bool) {
	var toClose []sys.File

	w.mu.Lock()
	for i := range plans {
		seg := plans[i].seg
		seg.pinCount--
		if seg.pinCount == 0 && seg.deferredClose != nil {
			toClose = append(toClose, seg.deferredClose)
			seg.deferredClose = nil
		}
	}
	if len(toClose) > 0 {
		w.mu.Unlock()
		for _, f := range toClose {
			_ = f.Close()
		}
		w.mu.Lock()
	}
	if done {
		w.activeReplays--
		if w.activeReplays == 0 {
			w.leaderCond.Broadcast()
		}
	}
	w.mu.Unlock()
}

// Replay replays all durable records with LSN >= fromLSN across all retained
// segments in segment order without locking w.mu across disk I/O or callbacks.
func (w *WAL) Replay(fromLSN uint64, fn func(Record) error) error {
	w.mu.Lock()
	if w.closed || w.closing {
		w.mu.Unlock()
		return ErrWALClosed
	}

	var plans []replaySegPlan
	for _, seg := range w.segments {
		if seg.recordCount == 0 || seg.maxLSN < fromLSN {
			continue
		}
		dataEnd := seg.endOfBatches()
		seg.pinCount++
		plans = append(plans, replaySegPlan{
			seg:          seg,
			segID:        seg.id,
			segName:      seg.name,
			file:         seg.file,
			startOff:     seg.dataOff,
			endLimit:     dataEnd,
			dataEnd:      dataEnd,
			skipBatchOff: -1,
			skipUpToIdx:  -1,
		})
	}
	if len(plans) == 0 {
		w.mu.Unlock()
		return nil
	}
	var resetPosCopy map[uint32]shardResetLoc
	if len(w.shardResetPos) > 0 {
		resetPosCopy = make(map[uint32]shardResetLoc, len(w.shardResetPos))
		for sid, loc := range w.shardResetPos {
			resetPosCopy[sid] = loc
		}
	}
	var truncatesCopy map[uint32][]shardTruncateRule
	if len(w.shardTruncates) > 0 {
		truncatesCopy = make(map[uint32][]shardTruncateRule, len(w.shardTruncates))
		for sid, rules := range w.shardTruncates {
			cp := make([]shardTruncateRule, len(rules))
			copy(cp, rules)
			truncatesCopy[sid] = cp
		}
	}
	w.activeReplays++
	w.mu.Unlock()

	defer w.unpinReplayPlans(plans, true)

	filter := replayFilter{fromLSN: fromLSN, resetPos: resetPosCopy, truncates: truncatesCopy}
	for i := range plans {
		if err := w.replaySegmentPlan(context.Background(), &plans[i], &filter, fn); err != nil {
			return err
		}
	}
	return nil
}

// ReplayShard replays all durable records for shardID with LSN >= fromLSN that
// occurred after shardID's most recent durable RecShardReset and were not
// discarded by a subsequent RecShardTruncate. Sealed segments (and the active
// segment) are filtered via their per-shard index so unrelated segments perform
// zero disk reads, and matching segments seek directly to ShardSpan.FirstOff
// and stop after ShardSpan.LastOff.
func (w *WAL) ReplayShard(shardID uint32, fromLSN uint64, fn func(Record) error) error {
	return w.ReplayShardRange(shardID, fromLSN, 0, fn)
}

// ReplayShardRange replays durable records for shardID with LSN >= fromLSN and
// (when maxLSN > 0) LSN <= maxLSN, ignoring any records written physically
// before shardID's latest durable RecShardReset or discarded by a subsequent
// RecShardTruncate. Matching segments are pinned under a brief lock and scanned
// completely off-lock so concurrent writers and readers on other shards are
// never blocked by replay disk I/O or callbacks.
func (w *WAL) ReplayShardRange(shardID uint32, fromLSN, maxLSN uint64, fn func(Record) error) error {
	return w.ReplayShardRangeContext(context.Background(), shardID, fromLSN, maxLSN, ReplayLimits{}, fn)
}

// ReplayLimits bounds a shard scan before it reads any batch headers.
// MaxBytes counts through the last batch for the shard or through the end
// of the segment data if the footer is the only index.  zero disables each limit.
type ReplayLimits struct {
	MaxSegments int
	MaxBytes    int64
}

// ReplayShardRangeContext checks the limits before it pins any segment.
// cancellation stops the scan between reads and callbacks so reclaim can resume.
func (w *WAL) ReplayShardRangeContext(ctx context.Context, shardID uint32, fromLSN, maxLSN uint64, limits ReplayLimits, fn func(Record) error) error {
	plans, filter, err := w.pinShardReplay(ctx, shardID, fromLSN, maxLSN, limits)
	if err != nil || len(plans) == 0 {
		return err
	}
	defer w.unpinReplayPlans(plans, true)

	for i := range plans {
		if err := w.replaySegmentPlan(ctx, &plans[i], &filter, fn); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (w *WAL) pinShardReplay(ctx context.Context, shardID uint32, fromLSN, maxLSN uint64, limits ReplayLimits) ([]replaySegPlan, replayFilter, error) {
	if err := ctx.Err(); err != nil {
		return nil, replayFilter{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.closing {
		return nil, replayFilter{}, ErrWALClosed
	}

	resetLoc, hasReset := w.shardResetPos[shardID]
	var shardTruncs []shardTruncateRule
	if rules := w.shardTruncates[shardID]; len(rules) > 0 {
		shardTruncs = make([]shardTruncateRule, len(rules))
		copy(shardTruncs, rules)
	}

	var plans []replaySegPlan
	remaining := limits.MaxBytes
	for _, seg := range w.segments {
		if err := ctx.Err(); err != nil {
			return nil, replayFilter{}, err
		}
		if seg.recordCount == 0 {
			continue
		}
		if hasReset && seg.id < resetLoc.segID {
			continue
		}
		span, ok := seg.findSpan(shardID)
		if !ok || span.MaxLSN < fromLSN {
			continue
		}
		if maxLSN > 0 && span.MinLSN > maxLSN {
			continue
		}
		startOff := int64(span.FirstOff)
		var skipBatchOff int64 = -1
		skipUpToIdx := -1
		if hasReset && seg.id == resetLoc.segID {
			if resetLoc.batchOff > startOff {
				startOff = resetLoc.batchOff
			}
			skipBatchOff = resetLoc.batchOff
			skipUpToIdx = resetLoc.recIdx
		}
		spanEnd := seg.endOfBatches()
		if span.LastBatchBytes > 0 {
			spanEnd = min(spanEnd, int64(span.LastOff)+int64(span.LastBatchBytes))
		}
		scanBytes := spanEnd - startOff
		if (limits.MaxSegments > 0 && len(plans) >= limits.MaxSegments) ||
			(limits.MaxBytes > 0 && scanBytes > remaining) {
			return nil, replayFilter{}, ErrReplayLimit
		}
		remaining -= scanBytes
		plans = append(plans, replaySegPlan{
			seg:          seg,
			segID:        seg.id,
			segName:      seg.name,
			file:         seg.file,
			startOff:     startOff,
			endLimit:     int64(span.LastOff),
			dataEnd:      spanEnd,
			skipBatchOff: skipBatchOff,
			skipUpToIdx:  skipUpToIdx,
		})
	}
	if len(plans) == 0 {
		return nil, replayFilter{}, nil
	}
	for i := range plans {
		plans[i].seg.pinCount++
	}
	w.activeReplays++
	return plans, replayFilter{
		singleShard: true,
		shardID:     shardID,
		fromLSN:     fromLSN,
		maxLSN:      maxLSN,
		shardTruncs: shardTruncs,
	}, nil
}

func (s *segmentMeta) endOfBatches() int64 {
	if s.sealed {
		return s.dataEndOff
	}
	return s.writeOff
}

type replayFilter struct {
	singleShard     bool
	shardID         uint32
	fromLSN, maxLSN uint64
	resetPos        map[uint32]shardResetLoc
	truncates       map[uint32][]shardTruncateRule
	shardTruncs     []shardTruncateRule
}

func (w *WAL) replaySegmentPlan(ctx context.Context, plan *replaySegPlan, filter *replayFilter, fn func(Record) error) error {
	var reader replaySegmentReader
	defer reader.close(plan)
	for {
		rec, err := reader.next(ctx, w, plan, filter, nil)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := fn(rec); err != nil {
			return err
		}
	}
}

type replaySegmentReader struct {
	header           [BatchHeaderSize]byte
	file             sys.File
	bytesScanned     uint64
	nextOff          int64
	compScratch      []byte
	batchOff         int64
	records          []Record
	index            int
	shardPrevTerm    uint64
	hasShardPrevTerm bool
	lastTerms        map[uint32]uint64
}

func (r *replaySegmentReader) close(plan *replaySegPlan) {
	if r.file != nil && plan.file == nil {
		_ = r.file.Close()
	}
	*r = replaySegmentReader{bytesScanned: r.bytesScanned}
}

func (r *replaySegmentReader) next(ctx context.Context, w *WAL, plan *replaySegPlan, filter *replayFilter, stop func() bool) (Record, error) {
	for {
		if r.index == len(r.records) {
			if err := r.readBatch(ctx, w, plan, filter, stop); err != nil {
				return Record{}, err
			}
			if len(r.records) == 0 {
				return Record{}, io.EOF
			}
		}
		off := r.batchOff
		i := r.index
		r.index++
		if plan.skipBatchOff >= 0 && off == plan.skipBatchOff && i <= plan.skipUpToIdx {
			continue
		}
		rec := r.records[i]
		if filter.singleShard {
			if rec.ShardID != filter.shardID {
				continue
			}
			if rec.Type == RecShardReset || rec.Type == RecShardTruncate {
				r.shardPrevTerm = rec.Term
				r.hasShardPrevTerm = true
				continue
			}
			if len(filter.shardTruncs) > 0 && isTruncatedByRules(filter.shardTruncs, plan.segID, off, i, rec.LSN) {
				continue
			}
			if r.hasShardPrevTerm && rec.Term < r.shardPrevTerm {
				return Record{}, fmt.Errorf("%w: %s shard %d lsn %d term %d after term %d", ErrCorruptBatch, plan.segName, rec.ShardID, rec.LSN, rec.Term, r.shardPrevTerm)
			}
			r.shardPrevTerm = rec.Term
			r.hasShardPrevTerm = true
		} else {
			if rp, hasReset := filter.resetPos[rec.ShardID]; hasReset {
				if plan.segID < rp.segID || (plan.segID == rp.segID && (off < rp.batchOff || (off == rp.batchOff && i <= rp.recIdx))) {
					continue
				}
			}
			if rec.Type == RecShardReset || rec.Type == RecShardTruncate {
				r.lastTerms[rec.ShardID] = rec.Term
				continue
			}
			if rules := filter.truncates[rec.ShardID]; len(rules) > 0 && isTruncatedByRules(rules, plan.segID, off, i, rec.LSN) {
				continue
			}
			if prevTerm, ok := r.lastTerms[rec.ShardID]; ok && rec.Term < prevTerm {
				return Record{}, fmt.Errorf("%w: %s shard %d lsn %d term %d after term %d", ErrCorruptBatch, plan.segName, rec.ShardID, rec.LSN, rec.Term, prevTerm)
			}
			r.lastTerms[rec.ShardID] = rec.Term
		}
		if rec.LSN < filter.fromLSN {
			continue
		}
		if filter.maxLSN > 0 && rec.LSN > filter.maxLSN {
			continue
		}
		if err := ctx.Err(); err != nil {
			return Record{}, err
		}
		return rec, nil
	}
}

func (r *replaySegmentReader) readBatch(ctx context.Context, w *WAL, plan *replaySegPlan, filter *replayFilter, stop func() bool) error {
	r.records = nil
	r.index = 0
	if r.file == nil {
		r.nextOff = plan.startOff
	}
	dataEnd := plan.dataEnd
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		off := r.nextOff
		if !plan.hasBatch(off) {
			return nil
		}
		// even skipped batches require a header read.  a sparse shard
		// can span many such batches before its next record.
		if stop != nil && stop() {
			return ErrReplayPaused
		}
		if r.file == nil {
			r.file = plan.file
			if r.file == nil {
				f, err := w.fs.Open(plan.segName)
				if err != nil {
					return fmt.Errorf("statestore/wal: open %s for replay: %w", plan.segName, err)
				}
				r.file = f
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if !filter.singleShard {
				r.lastTerms = make(map[uint32]uint64)
			}
		}
		if dataEnd-off < BatchHeaderSize {
			return fmt.Errorf("%w: %s truncated batch header at offset %d", ErrCorruptBatch, plan.segName, off)
		}
		n, err := readFullAt(r.file, r.header[:], off)
		r.bytesScanned += uint64(n)
		if err != nil {
			return fmt.Errorf("statestore/wal: read batch header %s@%d: %w", plan.segName, off, err)
		}
		bhdr, err := decodeBatchHeader(r.header[:])
		if err != nil {
			return fmt.Errorf("%w: %s@%d: %v", ErrCorruptBatch, plan.segName, off, err)
		}
		nextOff := off + BatchHeaderSize + int64(bhdr.CompressedLen)
		if nextOff > dataEnd || nextOff < off {
			return fmt.Errorf("%w: %s@%d batch extends past segment end %d", ErrCorruptBatch, plan.segName, off, dataEnd)
		}

		if bhdr.RecordCount == 0 || bhdr.LastLSN < filter.fromLSN || (filter.maxLSN > 0 && bhdr.FirstLSN > filter.maxLSN) {
			r.nextOff = nextOff
			continue
		}

		if err := ctx.Err(); err != nil {
			return err
		}
		var payload []byte
		if bhdr.Flags&batchFlagLZ4 != 0 {
			// records point into the decoded batch, so the next read can
			// reuse the compressed bytes without changing a returned payload.
			compLen := int(bhdr.CompressedLen)
			if cap(r.compScratch) < compLen {
				r.compScratch = make([]byte, compLen)
			} else {
				r.compScratch = r.compScratch[:compLen]
			}
			payload = r.compScratch
		} else {
			payload = make([]byte, bhdr.CompressedLen)
		}
		n, err = readFullAt(r.file, payload, off+BatchHeaderSize)
		r.bytesScanned += uint64(n)
		if err != nil {
			return fmt.Errorf("statestore/wal: read batch payload %s@%d: %w", plan.segName, off, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		recs, _, _, err := decodeBatchPayloadWithCommitsInto(plan.segID, r.header[:], bhdr, payload, nil, false, true)
		if err != nil {
			return fmt.Errorf("%w: %s@%d: %v", ErrCorruptBatch, plan.segName, off, err)
		}
		if cap(r.compScratch) > walScratchMaxCap {
			r.compScratch = nil
		}

		r.records = recs
		r.batchOff = off
		r.nextOff = nextOff
		return nil
	}
}

// SealActiveSegment flushes any pending buffered records and seals/rotates the
// active WAL segment off-lock when it contains at least one record. This allows
// quiet shards to seal an aging active segment so Reclaim can delete it instead
// of pinning disk space indefinitely.
func (w *WAL) SealActiveSegment() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.closing {
		return ErrWALClosed
	}
	if w.halted {
		return w.haltedErrLocked()
	}
	if len(w.pending) > 0 {
		if err := w.waitOrLeadFlushLocked(w.stagedSeq); err != nil {
			return err
		}
	}
	for w.flushing {
		w.leaderCond.Wait()
	}
	if w.closed || w.closing {
		return ErrWALClosed
	}
	if w.halted {
		return w.haltedErrLocked()
	}
	if w.active == nil {
		if len(w.segments) == 0 {
			return nil
		}
		// All surviving segments are already sealed (e.g., recovered after a
		// mid-rotation crash before the next active segment was created). Create
		// a fresh empty active segment carrying durableLSN and shard state floors
		// so Reclaim can delete the last sealed segment instead of pinning it.
		w.flushing = true
		w.inFlightMaxSeq = 0
		sealDone := false
		unlocked := false
		defer func() {
			if sealDone {
				return
			}
			if unlocked {
				w.mu.Lock()
			}
			if !w.halted {
				_ = w.haltLocked("rotate", errors.New("statestore/wal: panic during seal"))
			}
			w.flushing = false
			w.inFlightMaxSeq = 0
			w.leaderCond.Broadcast()
		}()

		nextSegID := w.nextSegID
		createdSec := w.clock.Now().Unix()
		baseLSN := w.durableLSN
		states := w.shardStatesLocked()
		unlocked = true
		w.mu.Unlock()

		newSeg, createErr := w.createSegmentFile(nextSegID, createdSec, baseLSN, states)

		w.mu.Lock()
		unlocked = false

		var err error
		if createErr != nil {
			err = w.haltLocked("rotate", createErr)
		} else {
			w.segments = append(w.segments, newSeg)
			w.active = newSeg
			w.nextSegID = nextSegID + 1
		}
		w.flushing = false
		w.inFlightMaxSeq = 0
		sealDone = true
		if len(w.pending) > 0 && w.flushTimer == nil && !w.halted && !w.closing {
			if delay := w.WALDelay(); delay > 0 {
				rem := delay - (w.clock.MonoNow() - w.firstPendingMono)
				if rem <= 0 {
					rem = time.Nanosecond
				}
				w.scheduleFlushTimerLocked(rem)
			}
		}
		w.leaderCond.Broadcast()
		return err
	}
	if w.active.recordCount == 0 {
		return nil
	}

	w.flushing = true
	w.inFlightMaxSeq = 0
	sealDone := false
	defer func() {
		if sealDone {
			return
		}
		if !w.halted {
			_ = w.haltLocked("rotate", errors.New("statestore/wal: panic during seal"))
		}
		w.flushing = false
		w.inFlightMaxSeq = 0
		w.leaderCond.Broadcast()
	}()
	err := w.sealAndRotateOffLockLocked()
	w.flushing = false
	w.inFlightMaxSeq = 0
	sealDone = true
	if len(w.pending) > 0 && w.flushTimer == nil && !w.halted && !w.closing {
		if delay := w.WALDelay(); delay > 0 {
			rem := delay - (w.clock.MonoNow() - w.firstPendingMono)
			if rem <= 0 {
				rem = time.Nanosecond
			}
			w.scheduleFlushTimerLocked(rem)
		}
	}
	w.leaderCond.Broadcast()
	return err
}

// Reclaim deletes the oldest sealed WAL segments whose per-shard index entries
// all satisfy span.MaxLSN < minCheckpointLSN(span.ShardID), while retaining at
// least keepReplayBytes of the newest sealed segments for follower rejoin.
//
// The active segment is never reclaimed. Reclamation stops at the first pinned
// segment (either by checkpoint or by an active off-lock replay) so the
// retained WAL on disk always forms a contiguous segment suffix with no holes.
func (w *WAL) Reclaim(minCheckpointLSN func(shardID uint32) uint64, keepReplayBytes int64) (int, error) {
	return w.reclaim(minCheckpointLSN, keepReplayBytes, false, nil)
}

// ReclaimGuarded behaves like Reclaim, additionally keeping any segment pinned
// if any shard present in that segment has a WAL reset generation that differs
// from expectedResetGen (snapshotted via ShardResetGen/ShardResetGens; missing
// keys and a nil map are treated as generation 0).
func (w *WAL) ReclaimGuarded(minCheckpointLSN func(shardID uint32) uint64, keepReplayBytes int64, expectedResetGen map[uint32]uint64) (int, error) {
	return w.reclaim(minCheckpointLSN, keepReplayBytes, true, expectedResetGen)
}

func (w *WAL) reclaim(minCheckpointLSN func(shardID uint32) uint64, keepReplayBytes int64, guarded bool, expectedResetGen map[uint32]uint64) (int, error) {
	w.mu.Lock()
	muLocked := true
	defer func() {
		if muLocked {
			w.mu.Unlock()
		}
	}()

	var (
		keepFromIdx int
		eligibleCnt int
	)
	for {
		for w.flushing || w.reclaiming {
			w.leaderCond.Wait()
		}

		if w.closed || w.closing {
			return 0, ErrWALClosed
		}
		if w.halted {
			return 0, w.haltedErrLocked()
		}

		// Collect sealed segments (all sealed segments precede the optional active segment).
		sealedCount := 0
		for _, seg := range w.segments {
			if seg.sealed {
				sealedCount++
			}
		}
		if sealedCount == 0 {
			w.pinnedSegments = 0
			w.reclaimBlockedBy = ReclaimBlocker{}
			return 0, nil
		}

		// Never delete the last remaining WAL segment when there is no active
		// segment so Open always retains the monotonic LSN floor across restarts.
		maxReclaimable := sealedCount
		if w.active == nil && maxReclaimable >= len(w.segments) && maxReclaimable > 0 {
			maxReclaimable = len(w.segments) - 1
		}

		// Protect at least keepReplayBytes of the newest sealed segments.
		keepFromIdx = maxReclaimable
		if keepReplayBytes > 0 {
			var retained int64
			for i := sealedCount - 1; i >= 0 && retained < keepReplayBytes; i-- {
				retained += w.segments[i].fileSize
				if i < keepFromIdx {
					keepFromIdx = i
				}
			}
		}

		eligibleCnt = 0
		w.reclaimBlockedBy = ReclaimBlocker{}
		for i := 0; i < keepFromIdx; i++ {
			seg := w.segments[i]
			if ok, blocker := segCanReclaim(seg, minCheckpointLSN, w.shardResetPos, w.shardTruncates, w.shardResetGen, guarded, expectedResetGen, w.forgotten); !ok {
				w.reclaimBlockedBy = blocker
				break
			}
			if seg.pinCount > 0 {
				w.reclaimBlockedBy = ReclaimBlocker{Reason: "replay", SegmentID: seg.id}
				// Stop immediately at the first segment pinned by an active
				// off-lock replay so disk always retains a contiguous suffix
				// [seg_k, seg_{k+1}, ..., active] with zero holes across crashes.
				break
			}
			eligibleCnt++
		}

		// Before deleting any segment that carried piggybacked commit
		// watermarks above what wal.ckpt currently contains, flush wal.ckpt so
		// deleting segments never loses durable PersistedCommittedLSN state.
		needCkptFlush := false
		if eligibleCnt > 0 {
			w.commitMu.RLock()
			for i := 0; i < eligibleCnt && !needCkptFlush; i++ {
				for sid, segLSN := range w.segments[i].committed {
					if min(segLSN, w.persistedCommitted[sid]) > w.ckptCommitted[sid] {
						needCkptFlush = true
						break
					}
				}
			}
			w.commitMu.RUnlock()
		}
		if !needCkptFlush {
			break
		}

		// Release w.mu before acquiring w.ckptMu to preserve lock order
		// ckptMu -> mu -> commitMu, then re-evaluate eligible segments.
		muLocked = false
		w.mu.Unlock()
		var stateErr, persistErr error
		func() {
			w.ckptMu.Lock()
			defer w.ckptMu.Unlock()
			w.mu.RLock()
			switch {
			case w.closed || w.closing:
				stateErr = ErrWALClosed
			case w.halted:
				stateErr = w.haltedErrLocked()
			}
			w.mu.RUnlock()
			if stateErr == nil {
				persistErr = w.persistCheckpointsLocked()
			}
		}()
		if stateErr != nil {
			return 0, stateErr
		}
		if persistErr != nil {
			return 0, persistErr
		}
		w.mu.Lock()
		muLocked = true
	}

	if eligibleCnt == 0 {
		w.pinnedSegments = int64(keepFromIdx)
		return 0, nil
	}

	// Detach eligible sealed segments before releasing w.mu so concurrent
	// readers/replays cannot open segments being unlinked while appends and
	// group commits on active segments proceed without waiting on Remove/SyncDir.
	toRemove := make([]*segmentMeta, eligibleCnt)
	copy(toRemove, w.segments[:eligibleCnt])
	for _, seg := range toRemove {
		w.subSegmentShardBytesLocked(seg)
	}
	rem := copy(w.segments, w.segments[eligibleCnt:])
	clear(w.segments[rem:])
	w.segments = w.segments[:rem]
	w.recomputeOldestRetainedLSNLocked()
	w.pinnedSegments = int64(keepFromIdx - eligibleCnt)
	w.reclaiming = true
	muLocked = false
	w.mu.Unlock()

	reclaimed := 0
	var lastReclaimedSegID uint64
	var removeErr error
	var syncErr error
	reclaimDone := false
	defer func() {
		if reclaimDone {
			return
		}
		w.mu.Lock()
		if reclaimed < len(toRemove) {
			for _, seg := range toRemove[reclaimed:] {
				w.addSegmentShardBytesLocked(seg)
			}
			restored := make([]*segmentMeta, 0, len(toRemove)-reclaimed+len(w.segments))
			restored = append(restored, toRemove[reclaimed:]...)
			restored = append(restored, w.segments...)
			w.segments = restored
			w.recomputeOldestRetainedLSNLocked()
			w.pinnedSegments = int64(keepFromIdx - reclaimed)
		}
		if !w.halted {
			_ = w.haltLocked("reclaim", errors.New("statestore/wal: panic during reclaim"))
		}
		w.reclaiming = false
		w.leaderCond.Broadcast()
		w.mu.Unlock()
	}()
	// SyncDir after EACH unlink so POSIX directory entry reordering on power
	// loss can never persist Remove(seg_{i+1}) while rolling back Remove(seg_i)
	// and leaving a middle-segment gap on disk.
	for _, seg := range toRemove {
		if err := w.fs.Remove(seg.name); err != nil {
			removeErr = err
			break
		}
		lastReclaimedSegID = seg.id
		reclaimed++
		if err := w.syncDir(); err != nil {
			syncErr = err
			break
		}
	}

	w.mu.Lock()
	reclaimDone = true
	defer func() {
		w.reclaiming = false
		w.leaderCond.Broadcast()
		w.mu.Unlock()
	}()

	if reclaimed < len(toRemove) {
		for _, seg := range toRemove[reclaimed:] {
			w.addSegmentShardBytesLocked(seg)
		}
		restored := make([]*segmentMeta, 0, len(toRemove)-reclaimed+len(w.segments))
		restored = append(restored, toRemove[reclaimed:]...)
		restored = append(restored, w.segments...)
		w.segments = restored
		w.recomputeOldestRetainedLSNLocked()
		w.pinnedSegments = int64(keepFromIdx - reclaimed)
	}
	if reclaimed > 0 {
		w.reclaimedSegments += int64(reclaimed)
		for sid, rp := range w.shardResetPos {
			if rp.segID <= lastReclaimedSegID {
				delete(w.shardResetPos, sid)
				delete(w.shardResetAnchors, sid)
			}
		}
		for sid, rules := range w.shardTruncates {
			kept := rules[:0]
			for _, r := range rules {
				if r.segID > lastReclaimedSegID {
					kept = append(kept, r)
				}
			}
			if len(kept) == 0 {
				delete(w.shardTruncates, sid)
			} else {
				w.shardTruncates[sid] = kept
			}
		}
	}

	if removeErr != nil {
		return reclaimed, w.haltLocked("reclaim", removeErr)
	}
	if syncErr != nil {
		return reclaimed, w.haltLocked("reclaim", syncErr)
	}
	return reclaimed, nil
}

// readCheckpointFile reads and validates the multi-shard checkpoint file before
// segment recovery runs so a corrupt or unsupported checkpoint fails closed
// without mutating any segment file.
func (w *WAL) readCheckpointFile() (entries, commitEntries, forgottenEntries []checkpointEntry, err error) {
	f, err := w.fs.Open(checkpointFilename)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("statestore/wal: open %s: %w", checkpointFilename, err)
	}
	size, err := f.Size()
	if err != nil {
		_ = f.Close()
		return nil, nil, nil, fmt.Errorf("statestore/wal: stat %s: %w", checkpointFilename, err)
	}
	if size < checkpointHeaderSize+checkpointCRCSize || size > maxDecodableBatchRawBytes {
		_ = f.Close()
		return nil, nil, nil, fmt.Errorf("%w: %s size %d", ErrCorruptSegment, checkpointFilename, size)
	}
	buf := make([]byte, size)
	_, readErr := readFullAt(f, buf, 0)
	_ = f.Close()
	if readErr != nil {
		return nil, nil, nil, fmt.Errorf("%w: %s read: %v", ErrCorruptSegment, checkpointFilename, readErr)
	}
	entries, commitEntries, forgottenEntries, ok := decodeCheckpointV3(buf)
	if !ok {
		return nil, nil, nil, fmt.Errorf("%w: %s fails its checksum or has an unsupported version", ErrCorruptSegment, checkpointFilename)
	}
	return entries, commitEntries, forgottenEntries, nil
}

// applyCheckpoint applies validated checkpoint entries after segment recovery.
// For each entry with LSN > 0 it raises durableLSN (and the shard's DurableLSN
// in per-shard mode) to at least LSN-1 so the WAL never assigns an LSN that the
// next recovery skips.
func (w *WAL) applyCheckpoint(entries, commitEntries, forgottenEntries []checkpointEntry, syncedDir *bool) error {
	clamped := false
	for _, fe := range forgottenEntries {
		if st, hasDurable := w.durableShards[fe.ShardID]; hasDurable && st.DurableLSN > fe.LSN {
			// New durable records were appended for this shard after it was
			// forgotten (before wal.ckpt was rewritten), so it is active again.
			clamped = true
			continue
		}
		_, hasReset := w.shardResetPos[fe.ShardID]
		if hasReset || len(w.shardTruncates[fe.ShardID]) > 0 {
			// A durable RecShardReset or RecShardTruncate with a different
			// durable LSN than the forgotten snapshot means the shard was
			// modified after being forgotten.
			if st, hasDurable := w.durableShards[fe.ShardID]; !hasDurable || st.DurableLSN != fe.LSN {
				clamped = true
				continue
			}
		}
		// a forgotten shard no longer prevents reclamation of sealed segments.  recovery still
		// needs its checkpoint and commit position from wal.ckpt.
		w.forgotten[fe.ShardID] = fe.LSN
	}
	for _, e := range entries {
		resetLoc, hasReset := w.shardResetPos[e.ShardID]
		truncRules := w.shardTruncates[e.ShardID]
		hasTruncate := len(truncRules) > 0
		if hasReset || hasTruncate {
			// A durable RecShardReset or RecShardTruncate was recovered for this
			// shard, so its post-reset/truncate DurableLSN is authoritative from
			// segment recovery. Never let a stale wal.ckpt raise DurableLSN or
			// skip post-reset/post-truncate records.
			st := w.durableShards[e.ShardID]
			maxValidCkpt := resetTargetCkpt(st.DurableLSN)
			baseLSN := resetLoc.baseLSN
			if hasTruncate {
				baseLSN = truncRules[len(truncRules)-1].targetLSN
			}
			ckptLSN := e.LSN
			if ckptLSN > maxValidCkpt {
				ckptLSN = resetTargetCkpt(baseLSN)
				clamped = true
			}
			if ckptLSN > 0 {
				w.ckpts[e.ShardID] = ckptLSN
			}
			continue
		}
		w.ckpts[e.ShardID] = e.LSN
		if e.LSN > 0 {
			w.durableLSN = max(w.durableLSN, e.LSN-1)
			if w.perShardLSN {
				st := w.durableShards[e.ShardID]
				st.ShardID = e.ShardID
				if e.LSN-1 > st.DurableLSN {
					st.DurableLSN = e.LSN - 1
					w.durableShards[e.ShardID] = st
				}
			}
		}
	}
	for _, e := range commitEntries {
		if e.LSN == 0 {
			continue
		}
		resetLoc, hasReset := w.shardResetPos[e.ShardID]
		truncRules := w.shardTruncates[e.ShardID]
		hasTruncate := len(truncRules) > 0
		if hasReset || hasTruncate {
			st := w.durableShards[e.ShardID]
			baseLSN := resetLoc.baseLSN
			if hasTruncate {
				baseLSN = truncRules[len(truncRules)-1].targetLSN
			}
			commitLSN := e.LSN
			if commitLSN > st.DurableLSN {
				commitLSN = baseLSN
				clamped = true
			}
			if commitLSN > 0 {
				w.ckptCommitted[e.ShardID] = commitLSN
				if commitLSN > w.committed[e.ShardID] {
					w.committed[e.ShardID] = commitLSN
				}
				if commitLSN > w.persistedCommitted[e.ShardID] {
					w.persistedCommitted[e.ShardID] = commitLSN
				}
			}
			continue
		}
		commitLSN := e.LSN
		if forgetAt, isForg := w.forgotten[e.ShardID]; isForg {
			maxValid := forgetAt
			if st, hasShard := w.durableShards[e.ShardID]; hasShard && st.DurableLSN > maxValid {
				maxValid = st.DurableLSN
			}
			if maxValid > 0 && commitLSN > maxValid {
				commitLSN = maxValid
				clamped = true
			}
		} else if st, hasShard := w.durableShards[e.ShardID]; hasShard && commitLSN > st.DurableLSN {
			commitLSN = st.DurableLSN
			clamped = true
		}
		if commitLSN > 0 {
			w.ckptCommitted[e.ShardID] = commitLSN
			if commitLSN > w.committed[e.ShardID] {
				w.committed[e.ShardID] = commitLSN
			}
			if commitLSN > w.persistedCommitted[e.ShardID] {
				w.persistedCommitted[e.ShardID] = commitLSN
			}
		}
	}
	// Persist clamped checkpoints/committed watermarks/un-forgotten shards
	// immediately so reclaiming the segment containing RecShardReset or
	// RecShardTruncate later can never resurrect a stale pre-reset entry from
	// disk on a subsequent Open.
	if clamped {
		w.ckptMu.Lock()
		err := w.persistCheckpointsLocked()
		w.ckptMu.Unlock()
		if err != nil {
			return err
		}
		if syncedDir != nil {
			*syncedDir = true
		}
	}
	return nil
}

// ForgetShard records in wal.ckpt that the shard no longer needs its sealed
// WAL segments.  it preserves the replay position and the saved commit point
// for recovery.  a later mount or write clears the marker.
func (w *WAL) ForgetShard(shardID uint32) error {
	return w.forgetShardGuarded(shardID, nil)
}

func (w *WAL) forgetShardGuarded(shardID uint32, guard func() bool) (retErr error) {
	defer func() {
		if retErr != nil {
			w.forgetErrors.Add(1)
		}
	}()
	if w.closedAtomic.Load() {
		return ErrWALClosed
	}
	if w.haltedAtomic.Load() {
		w.mu.RLock()
		err := w.haltedErrLocked()
		w.mu.RUnlock()
		return err
	}

	w.ckptMu.Lock()
	defer w.ckptMu.Unlock()

	if guard != nil && !guard() {
		return nil
	}

	w.mu.Lock()
	muLocked := true
	unlockMu := func() {
		if muLocked {
			muLocked = false
			w.mu.Unlock()
		}
	}
	defer unlockMu()
	if w.closed || w.closing {
		return ErrWALClosed
	}
	if w.halted {
		return w.haltedErrLocked()
	}
	// Flush any buffered/in-flight records for shardID before snapshotting its
	// durable LSN so wal.ckpt never records an unflushed staged LSN (which could
	// resurrect forgotten if lost on crash and later re-appended) and pre-forget
	// staged records cannot flush later and auto-un-forget the shard on Open.
	if w.durableSeq < w.stagedSeq && w.stagedShards[shardID] != w.durableShards[shardID] {
		if err := w.waitOrLeadFlushLocked(w.stagedSeq); err != nil {
			return err
		}
		if w.closed || w.closing {
			return ErrWALClosed
		}
		if w.halted {
			return w.haltedErrLocked()
		}
		if guard != nil {
			unlockMu()
			if !guard() {
				return nil
			}
			w.mu.Lock()
			muLocked = true
			if w.closed || w.closing {
				return ErrWALClosed
			}
			if w.halted {
				return w.haltedErrLocked()
			}
		}
	}
	forgetAtLSN := w.durableShards[shardID].DurableLSN
	oldForgetLSN, wasForgotten := w.forgotten[shardID]
	w.commitMu.RLock()
	_, hasDirtyCommit := w.dirtyCommitted[shardID]
	unflushedCkptCommit := w.persistedCommitted[shardID] > w.ckptCommitted[shardID]
	w.commitMu.RUnlock()
	if wasForgotten && oldForgetLSN == forgetAtLSN && !hasDirtyCommit && !unflushedCkptCommit {
		return nil
	}
	w.forgotten[shardID] = forgetAtLSN
	w.shardResetGen[shardID]++
	unlockMu()

	if err := w.persistCheckpointsLocked(); err != nil {
		w.mu.Lock()
		if wasForgotten {
			w.forgotten[shardID] = oldForgetLSN
		} else {
			delete(w.forgotten, shardID)
		}
		w.mu.Unlock()
		return err
	}
	return nil
}

// UnforgetShard durably clears the forgotten marker for shardID in wal.ckpt.
// When shardID is not forgotten, UnforgetShard is a zero-I/O no-op.
func (w *WAL) UnforgetShard(shardID uint32) error {
	return w.unforgetShardGuarded(shardID, nil)
}

func (w *WAL) unforgetShardGuarded(shardID uint32, guard func() bool) (retErr error) {
	defer func() {
		if retErr != nil {
			w.forgetErrors.Add(1)
		}
	}()
	if w.closedAtomic.Load() {
		return ErrWALClosed
	}
	if w.haltedAtomic.Load() {
		w.mu.RLock()
		err := w.haltedErrLocked()
		w.mu.RUnlock()
		return err
	}
	if !w.IsShardForgotten(shardID) {
		return nil
	}

	w.ckptMu.Lock()
	defer w.ckptMu.Unlock()

	if guard != nil && !guard() {
		return nil
	}

	w.mu.Lock()
	if w.closed || w.closing {
		w.mu.Unlock()
		return ErrWALClosed
	}
	if w.halted {
		err := w.haltedErrLocked()
		w.mu.Unlock()
		return err
	}
	oldForgetLSN, wasForgotten := w.forgotten[shardID]
	if !wasForgotten {
		w.mu.Unlock()
		return nil
	}
	delete(w.forgotten, shardID)
	w.shardResetGen[shardID]++
	w.mu.Unlock()

	if err := w.persistCheckpointsLocked(); err != nil {
		w.mu.Lock()
		w.forgotten[shardID] = oldForgetLSN
		w.mu.Unlock()
		return err
	}
	return nil
}

// ForgottenShards returns the sorted list of shard IDs currently marked as
// forgotten on this WAL (including those recovered from wal.ckpt on Open).
func (w *WAL) ForgottenShards() []uint32 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if len(w.forgotten) == 0 {
		return nil
	}
	out := make([]uint32, 0, len(w.forgotten))
	for sid := range w.forgotten {
		out = append(out, sid)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i] < out[j]
	})
	return out
}

// IsShardForgotten reports whether shardID is currently marked as forgotten on
// this WAL.
func (w *WAL) IsShardForgotten(shardID uint32) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	_, ok := w.forgotten[shardID]
	return ok
}

// Checkpoint returns the LSN that the last SetCheckpoint for shardID made
// durable, or 0 when there is none. Recovery of shardID starts to replay at
// this LSN.
func (w *WAL) Checkpoint(shardID uint32) uint64 {
	w.ckptMu.Lock()
	defer w.ckptMu.Unlock()
	return w.ckpts[shardID]
}

// CommittedLSN returns the highest known committed LSN for shardID (recovered
// from wal.ckpt on Open and updated via RecordCommittedLSN / PersistCommittedLSN).
func (w *WAL) CommittedLSN(shardID uint32) uint64 {
	w.commitMu.RLock()
	lsn := w.committed[shardID]
	w.commitMu.RUnlock()
	return lsn
}

// PersistedCommittedLSN returns the highest commit watermark for shardID
// stored in a synced WAL batch or wal.ckpt.
func (w *WAL) PersistedCommittedLSN(shardID uint32) uint64 {
	w.commitMu.RLock()
	lsn := w.persistedCommitted[shardID]
	w.commitMu.RUnlock()
	return lsn
}

// syncDirtyCommitLocked keeps dirtyCommitted synchronized with whether
// committed[sid] > persistedCommitted[sid].  the caller locks w.commitMu.
func (w *WAL) syncDirtyCommitLocked(sid uint32) {
	if w.committed[sid] > w.persistedCommitted[sid] {
		w.dirtyCommitted[sid] = struct{}{}
	} else {
		delete(w.dirtyCommitted, sid)
	}
}

// RecordCommittedLSN monotonically raises the in-memory committed LSN watermark
// for shardID without blocking on disk I/O. The updated watermark is
// piggybacked onto subsequent wal.ckpt writes and can be durably forced via
// PersistCommittedLSN.
func (w *WAL) RecordCommittedLSN(shardID uint32, lsn uint64) {
	if lsn == 0 {
		return
	}
	w.mu.RLock()
	durable := w.durableShards[shardID].DurableLSN
	if !w.perShardLSN && durable == 0 && w.stagedShards[shardID].DurableLSN == 0 {
		durable = w.durableLSN
	}
	if lsn > durable {
		lsn = durable
	}
	if lsn > 0 {
		w.commitMu.Lock()
		if lsn > w.committed[shardID] {
			w.committed[shardID] = lsn
			w.syncDirtyCommitLocked(shardID)
		}
		w.commitMu.Unlock()
	}
	w.mu.RUnlock()
}

func (w *WAL) commitBatchWaitBudget() time.Duration {
	const (
		minWait = time.Millisecond
		maxWait = 25 * time.Millisecond
	)
	lastUS := w.lastFsyncUS.Load()
	if lastUS <= 0 {
		return minWait
	}
	d := time.Duration(lastUS) * 3 * time.Microsecond
	if d < minWait {
		return minWait
	}
	if d > maxWait {
		return maxWait
	}
	return d
}

// WaitForCommitBatch waits for an in-flight WAL write that includes this commit
// point, or leads a WAL flush (piggybacking onto pending records or emitting a
// commit-only batch into the active segment) so callers avoid rewriting
// wal.ckpt (open + fdatasync + rename + syncDir).  The wait is bounded (1ms
// minimum, scaled to 3x recent Fdatasync latency up to 25ms) so a stalled write
// never blocks another shard from saving wal.ckpt.  Always call
// PersistCommittedLSN afterward.
func (w *WAL) WaitForCommitBatch(shardID uint32, lsn uint64) {
	if lsn == 0 || w.closedAtomic.Load() || w.haltedAtomic.Load() {
		return
	}
	w.commitMu.RLock()
	if w.persistedCommitted[shardID] >= lsn {
		w.commitMu.RUnlock()
		return
	}
	w.commitMu.RUnlock()

	var (
		hasDeadline bool
		deadline    time.Duration
		waits       int
		muLocked    bool
	)
	defer func() {
		if muLocked {
			w.mu.Unlock()
		}
	}()
	const maxWaits = 2

	for {
		w.mu.Lock()
		muLocked = true
		if w.closed || w.closing || w.halted {
			muLocked = false
			w.mu.Unlock()
			return
		}
		durable := w.durableShards[shardID].DurableLSN
		if !w.perShardLSN && durable == 0 && w.stagedShards[shardID].DurableLSN == 0 {
			durable = w.durableLSN
		}
		_, forgotten := w.forgotten[shardID]
		pendingAuto := w.pendingAutoCommits[shardID]
		w.commitMu.RLock()
		if w.persistedCommitted[shardID] >= lsn {
			w.commitMu.RUnlock()
			muLocked = false
			w.mu.Unlock()
			return
		}
		// Only lead a flush if the requested lsn is already durable (and
		// recorded in committed) or covered by pendingAutoCommits; never force
		// an early flush of w.pending when lsn > durable (which would still
		// leave lsn unpersisted).
		eligibleForNextBatch := !forgotten &&
			((lsn <= durable && w.committed[shardID] >= lsn) || pendingAuto >= lsn)
		w.commitMu.RUnlock()

		if w.flushing {
			inFlightCovers := false
			if entries := w.inFlightCommits; len(entries) > 0 {
				i := sort.Search(len(entries), func(i int) bool { return entries[i].ShardID >= shardID })
				if i < len(entries) && entries[i].ShardID == shardID && entries[i].LSN >= lsn {
					inFlightCovers = true
				}
			}
			done := w.inFlightDone
			shouldWait := done != nil && waits < maxWaits &&
				(inFlightCovers || ((len(w.pending) > 0 || w.inFlightCommitOnly) && eligibleForNextBatch))
			muLocked = false
			w.mu.Unlock()
			if !shouldWait {
				return
			}
			now := w.clock.MonoNow()
			if !hasDeadline {
				deadline = now + w.commitBatchWaitBudget()
				hasDeadline = true
			}
			rem := deadline - now
			if rem <= 0 {
				return
			}
			waits++
			expired := make(chan struct{})
			timer := w.clock.AfterFunc(rem, func() { close(expired) })
			timedOut := false
			select {
			case <-done:
			case <-expired:
				timedOut = true
			}
			timer.Stop()
			if timedOut {
				return
			}
			w.commitMu.RLock()
			covered := w.persistedCommitted[shardID] >= lsn
			w.commitMu.RUnlock()
			if covered {
				return
			}
			continue
		}

		if eligibleForNextBatch {
			if len(w.pending) > 0 {
				_ = w.leadFlushLockedWithCommitOnly(false)
			} else if w.active != nil && w.active.recordCount > 0 && w.active.writeOff <= math.MaxUint32 {
				_ = w.leadFlushLockedWithCommitOnly(true)
			}
			muLocked = false
			w.mu.Unlock()
			return
		}
		muLocked = false
		w.mu.Unlock()
		return
	}
}

// PersistCommittedLSN stores the commit watermark for shardID in wal.ckpt
// unless a synced WAL batch or wal.ckpt already covers lsn.  an I/O failure
// halts the WAL.
func (w *WAL) PersistCommittedLSN(shardID uint32, lsn uint64) error {
	if w.closedAtomic.Load() {
		return ErrWALClosed
	}
	if w.haltedAtomic.Load() {
		w.mu.RLock()
		err := w.haltedErrLocked()
		w.mu.RUnlock()
		return err
	}
	if lsn == 0 {
		return nil
	}
	w.commitMu.RLock()
	alreadyPersisted := w.persistedCommitted[shardID] >= lsn
	w.commitMu.RUnlock()
	if alreadyPersisted {
		return nil
	}

	w.ckptMu.Lock()
	defer w.ckptMu.Unlock()

	w.mu.RLock()
	var stateErr error
	switch {
	case w.closed || w.closing:
		stateErr = ErrWALClosed
	case w.halted:
		stateErr = w.haltedErrLocked()
	}
	w.mu.RUnlock()
	if stateErr != nil {
		return stateErr
	}

	var (
		raised          bool
		oldVal          uint64
		hadEntry        bool
		wasForgotten    bool
		oldForgottenLSN uint64
	)
	w.mu.Lock()
	durable := w.durableShards[shardID].DurableLSN
	if !w.perShardLSN && durable == 0 && w.stagedShards[shardID].DurableLSN == 0 {
		durable = w.durableLSN
	}
	if lsn > durable {
		lsn = durable
	}
	if oldLSN, ok := w.forgotten[shardID]; ok {
		wasForgotten = true
		oldForgottenLSN = oldLSN
		delete(w.forgotten, shardID)
		w.shardResetGen[shardID]++
	}
	w.commitMu.Lock()
	if !wasForgotten && (lsn == 0 || w.persistedCommitted[shardID] >= lsn) {
		w.commitMu.Unlock()
		w.mu.Unlock()
		return nil
	}
	oldVal, hadEntry = w.committed[shardID]
	if lsn > oldVal {
		w.committed[shardID] = lsn
		w.syncDirtyCommitLocked(shardID)
		raised = true
	}
	w.commitMu.Unlock()
	w.mu.Unlock()

	if err := w.persistCheckpointsLocked(); err != nil {
		if raised {
			w.commitMu.Lock()
			if w.committed[shardID] == lsn {
				if hadEntry {
					w.committed[shardID] = oldVal
				} else {
					delete(w.committed, shardID)
				}
				w.syncDirtyCommitLocked(shardID)
			}
			w.commitMu.Unlock()
		}
		if wasForgotten {
			w.mu.Lock()
			w.forgotten[shardID] = oldForgottenLSN
			w.mu.Unlock()
		}
		return err
	}
	return nil
}

// hasUnpersistedCommittedLocked reports whether any shard has a recorded
// committed LSN above its last persisted watermark.  the caller locks
// w.commitMu for reading or writing.
func (w *WAL) hasUnpersistedCommittedLocked() bool {
	return len(w.dirtyCommitted) > 0
}

// PersistCommittedAll durably persists every shard's recorded committed LSN
// that exceeds its last persisted watermark in a single wal.ckpt rewrite.
// When no shard has an unpersisted committed LSN, PersistCommittedAll returns
// nil with zero disk I/O. Any I/O failure halts the WAL.
func (w *WAL) PersistCommittedAll() error {
	return w.PersistCommittedAllTrace(nil)
}

// PersistCommittedAllTrace adds only the commit points advanced by this
// checkpoint to advanced.  a WAL batch can save the same LSN during checkpoint I/O.
func (w *WAL) PersistCommittedAllTrace(advanced map[uint32]uint64) error {
	if w.closedAtomic.Load() {
		return ErrWALClosed
	}
	if w.haltedAtomic.Load() {
		w.mu.RLock()
		err := w.haltedErrLocked()
		w.mu.RUnlock()
		return err
	}

	w.commitMu.RLock()
	dirty := w.hasUnpersistedCommittedLocked()
	w.commitMu.RUnlock()
	if !dirty {
		return nil
	}

	w.ckptMu.Lock()
	defer w.ckptMu.Unlock()

	w.mu.RLock()
	var stateErr error
	switch {
	case w.closed || w.closing:
		stateErr = ErrWALClosed
	case w.halted:
		stateErr = w.haltedErrLocked()
	}
	w.mu.RUnlock()
	if stateErr != nil {
		return stateErr
	}

	w.commitMu.RLock()
	dirty = w.hasUnpersistedCommittedLocked()
	w.commitMu.RUnlock()
	if !dirty {
		return nil
	}

	return w.persistCheckpointsTraceLocked(advanced)
}

// ShardResetAnchor returns the most recent RecShardReset anchor record
// (ShardID, Term, LSN, PrefixHash) recorded for shardID, if any.
func (w *WAL) ShardResetAnchor(shardID uint32) (Record, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	rec, ok := w.shardResetAnchors[shardID]
	return rec, ok
}

// ShardResetGen returns the current reset generation for shardID, incremented
// each time AppendShardReset durably completes for that shard.
func (w *WAL) ShardResetGen(shardID uint32) uint64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.shardResetGen[shardID]
}

// ShardResetGens returns a snapshot of all non-zero per-shard reset generations
// (or nil when no shard has been reset). Pass the snapshot to
// WriteCheckpointsGuarded and ReclaimGuarded to prevent stale pre-reset
// checkpoints from overwriting post-reset checkpoints or reclaiming post-reset
// segments.
func (w *WAL) ShardResetGens() map[uint32]uint64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if len(w.shardResetGen) == 0 {
		return nil
	}
	out := make(map[uint32]uint64, len(w.shardResetGen))
	for sid, gen := range w.shardResetGen {
		out[sid] = gen
	}
	return out
}

// persistCheckpointsLocked atomically writes w.ckpts, w.committed, and
// w.forgotten to wal.ckpt and syncs the directory.  the caller locks
// w.ckptMu and leaves w.mu unlocked.  Any I/O failure halts the WAL to
// preserve fsyncgate halt semantics.
func (w *WAL) persistCheckpointsLocked() error {
	return w.persistCheckpointsTraceLocked(nil)
}

func (w *WAL) persistCheckpointsTraceLocked(advanced map[uint32]uint64) error {
	entries := make([]checkpointEntry, 0, len(w.ckpts))
	for sid, clsn := range w.ckpts {
		if clsn > 0 {
			entries = append(entries, checkpointEntry{ShardID: sid, LSN: clsn})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].ShardID < entries[j].ShardID
	})

	w.mu.RLock()
	var forgottenEntries []checkpointEntry
	if len(w.forgotten) > 0 {
		forgottenEntries = make([]checkpointEntry, 0, len(w.forgotten))
		for sid, flsn := range w.forgotten {
			forgottenEntries = append(forgottenEntries, checkpointEntry{ShardID: sid, LSN: flsn})
		}
	}
	w.commitMu.RLock()
	commitEntries := make([]checkpointEntry, 0, len(w.committed))
	var snapResetGen map[uint32]uint64
	if len(w.committed) > 0 {
		snapResetGen = make(map[uint32]uint64, len(w.committed))
	}
	for sid, clsn := range w.committed {
		if clsn > 0 {
			commitEntries = append(commitEntries, checkpointEntry{ShardID: sid, LSN: clsn})
			snapResetGen[sid] = w.shardResetGen[sid]
		}
	}
	w.commitMu.RUnlock()
	w.mu.RUnlock()
	if len(forgottenEntries) > 1 {
		sort.Slice(forgottenEntries, func(i, j int) bool {
			return forgottenEntries[i].ShardID < forgottenEntries[j].ShardID
		})
	}
	sort.Slice(commitEntries, func(i, j int) bool {
		return commitEntries[i].ShardID < commitEntries[j].ShardID
	})

	halt := func(cause error) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		err := w.haltLocked("checkpoint", cause)
		w.leaderCond.Broadcast()
		return err
	}

	buf := encodeCheckpointV3(entries, commitEntries, forgottenEntries)
	f, err := w.fs.Open(checkpointTmpFilename)
	if err != nil {
		return halt(fmt.Errorf("statestore/wal: open %s: %w", checkpointTmpFilename, err))
	}
	n, err := f.Pwrite(buf, 0)
	if err == nil && n != len(buf) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = f.Truncate(int64(len(buf)))
	}
	if err == nil {
		err = w.syncFile(f)
	}
	if cErr := f.Close(); err == nil {
		err = cErr
	}
	if err != nil {
		return halt(fmt.Errorf("statestore/wal: write %s: %w", checkpointTmpFilename, err))
	}
	if err := w.fs.Rename(checkpointTmpFilename, checkpointFilename); err != nil {
		return halt(fmt.Errorf("statestore/wal: rename %s: %w", checkpointTmpFilename, err))
	}
	if err := w.syncDir(); err != nil {
		return halt(err)
	}

	w.mu.RLock()
	w.commitMu.Lock()
	clear(w.ckptCommitted)
	for _, e := range commitEntries {
		if w.shardResetGen[e.ShardID] != snapResetGen[e.ShardID] {
			w.syncDirtyCommitLocked(e.ShardID)
			continue
		}
		w.ckptCommitted[e.ShardID] = e.LSN
		if e.LSN > w.persistedCommitted[e.ShardID] {
			if advanced != nil {
				advanced[e.ShardID] = e.LSN
			}
			w.persistedCommitted[e.ShardID] = e.LSN
		}
		w.syncDirtyCommitLocked(e.ShardID)
	}
	w.commitMu.Unlock()
	w.mu.RUnlock()
	return nil
}

// WriteCheckpoints atomically persists checkpoint LSNs for multiple shards in a
// single wal.ckpt write. Each entry is clamped to the shard's durable LSN + 1
// (or global DurableLSN + 1 in global-LSN mode) and only advances existing
// checkpoints.
func (w *WAL) WriteCheckpoints(ckpts map[uint32]uint64) error {
	return w.writeCheckpoints(ckpts, false, nil, nil)
}

// WriteCheckpointsGuarded atomically persists checkpoint LSNs like
// WriteCheckpoints, but skips any shard whose WAL reset generation has changed
// since expectedResetGen was snapshotted (via ShardResetGens) or whose optional
// guard callback (invoked with ckptMu locked) rejects or lowers the candidate
// checkpoint.
func (w *WAL) WriteCheckpointsGuarded(
	ckpts map[uint32]uint64,
	expectedResetGen map[uint32]uint64,
	guard func(shardID uint32, lsn uint64) (uint64, bool),
) error {
	return w.writeCheckpoints(ckpts, true, expectedResetGen, guard)
}

func (w *WAL) writeCheckpoints(
	ckpts map[uint32]uint64,
	checkResetGen bool,
	expectedResetGen map[uint32]uint64,
	guard func(shardID uint32, lsn uint64) (uint64, bool),
) error {
	if len(ckpts) == 0 {
		return nil
	}
	w.ckptMu.Lock()
	defer w.ckptMu.Unlock()

	w.mu.RLock()
	var stateErr error
	switch {
	case w.closed || w.closing:
		stateErr = ErrWALClosed
	case w.halted:
		stateErr = w.haltedErrLocked()
	}
	perShard := w.perShardLSN
	globalDurable := w.durableLSN
	var shardDurable map[uint32]uint64
	var curResetGen map[uint32]uint64
	if stateErr == nil {
		if perShard {
			shardDurable = make(map[uint32]uint64, len(ckpts))
			for sid := range ckpts {
				shardDurable[sid] = w.durableShards[sid].DurableLSN
			}
		}
		if checkResetGen && len(w.shardResetGen) > 0 {
			curResetGen = make(map[uint32]uint64, len(ckpts))
			for sid := range ckpts {
				if g, ok := w.shardResetGen[sid]; ok {
					curResetGen[sid] = g
				}
			}
		}
	}
	w.mu.RUnlock()
	if stateErr != nil {
		return stateErr
	}

	changed := false
	prevVals := make(map[uint32]uint64)
	existed := make(map[uint32]bool)
	var unforgotten map[uint32]uint64
	for sid, lsn := range ckpts {
		if checkResetGen && curResetGen[sid] != expectedResetGen[sid] {
			continue
		}
		if guard != nil {
			var ok bool
			lsn, ok = guard(sid, lsn)
			if !ok {
				continue
			}
		}
		durable := globalDurable
		if perShard {
			durable = shardDurable[sid]
		}
		if durable < math.MaxUint64 {
			lsn = min(lsn, durable+1)
		}
		if lsn == 0 {
			continue
		}
		w.mu.Lock()
		if oldFLSN, isForg := w.forgotten[sid]; isForg {
			if unforgotten == nil {
				unforgotten = make(map[uint32]uint64, 1)
			}
			unforgotten[sid] = oldFLSN
			delete(w.forgotten, sid)
			w.shardResetGen[sid]++
			changed = true
		}
		w.mu.Unlock()
		if lsn <= w.ckpts[sid] {
			continue
		}
		oldVal, had := w.ckpts[sid]
		prevVals[sid] = oldVal
		existed[sid] = had
		w.ckpts[sid] = lsn
		changed = true
	}
	if !changed {
		return nil
	}
	if err := w.persistCheckpointsLocked(); err != nil {
		for sid, had := range existed {
			if had {
				w.ckpts[sid] = prevVals[sid]
			} else {
				delete(w.ckpts, sid)
			}
		}
		if len(unforgotten) > 0 {
			w.mu.Lock()
			for sid, oldFLSN := range unforgotten {
				w.forgotten[sid] = oldFLSN
			}
			w.mu.Unlock()
		}
		return err
	}
	return nil
}

// SetCheckpoint durably records lsn as the LSN where recovery of shardID
// starts to replay. The caller must first make the effect of every record of
// shardID below lsn durable outside the WAL, because recovery skips those
// records. An lsn above DurableLSN()+1 is lowered to DurableLSN()+1. An lsn of
// 0 or at or below the recorded checkpoint for shardID writes nothing.
//
// Checkpoints are stored independently per shard in a sorted table inside
// wal.ckpt. Any I/O failure while persisting wal.ckpt halts the WAL.
func (w *WAL) SetCheckpoint(shardID uint32, lsn uint64) error {
	return w.WriteCheckpoints(map[uint32]uint64{shardID: lsn})
}

// reclaimSpanMax excludes records that a later reset or truncate removed.
// a zero LSN still needs a floor unless a later truncate removed the span.
func reclaimSpanMax(segID uint64, sp *ShardSpan, resets map[uint32]shardResetLoc, truncates map[uint32][]shardTruncateRule) (uint64, bool) {
	if reset, ok := resets[sp.ShardID]; ok && segID < reset.segID {
		return 0, false
	}
	limit := sp.MaxLSN
	for _, rule := range truncates[sp.ShardID] {
		if rule.segID > segID {
			if rule.targetLSN == 0 {
				return 0, false
			}
			limit = min(limit, rule.targetLSN)
		}
	}
	return limit, true
}

func segCanReclaim(
	seg *segmentMeta,
	minCheckpointLSN func(shardID uint32) uint64,
	resetPos map[uint32]shardResetLoc,
	truncates map[uint32][]shardTruncateRule,
	curResetGen map[uint32]uint64,
	guarded bool,
	expectedResetGen map[uint32]uint64,
	forgotten map[uint32]uint64,
) (bool, ReclaimBlocker) {
	if minCheckpointLSN == nil {
		return false, ReclaimBlocker{Reason: "no_checkpoint", SegmentID: seg.id}
	}
	for i := range seg.sortedSpans {
		sp := &seg.sortedSpans[i]
		if guarded && curResetGen[sp.ShardID] != expectedResetGen[sp.ShardID] {
			return false, ReclaimBlocker{Reason: "reset", SegmentID: seg.id, ShardID: sp.ShardID}
		}
		if !guarded {
			if _, isForg := forgotten[sp.ShardID]; isForg {
				// Direct WAL.Reclaim ignores shards durably marked as forgotten.
				// Guarded coordinator passes evaluate forgotten status via
				// minCheckpointLSN so concurrent RegisterShard races stay pinned.
				continue
			}
		}
		effMax, visible := reclaimSpanMax(seg.id, sp, resetPos, truncates)
		if !visible {
			continue
		}
		if safe := minCheckpointLSN(sp.ShardID); effMax >= safe {
			return false, ReclaimBlocker{Reason: "floor", SegmentID: seg.id, ShardID: sp.ShardID, MaxLSN: effMax, SafeLSN: safe}
		}
	}
	return true, ReclaimBlocker{}
}

func (w *WAL) recomputeOldestRetainedLSNLocked() {
	for _, seg := range w.segments {
		if seg.minLSN > 0 {
			w.oldestRetainedLSN = seg.minLSN
			return
		}
	}
	if w.durableLSN > 0 {
		w.oldestRetainedLSN = w.durableLSN + 1
	} else {
		w.oldestRetainedLSN = 0
	}
}

// Close flushes any pending buffered records (unless the WAL is halted after a
// durability error) and closes open file handles.
func (w *WAL) Close() error {
	// Phase 1: set w.closing, drain active flushes/replays/reclaims, and flush
	// pending records under w.mu WITHOUT holding w.ckptMu. Holding w.ckptMu
	// across leaderCond.Wait() would AB-BA deadlock with an active replay
	// cursor calling Checkpoint/SetCheckpoint/PersistCommittedLSN, or with a
	// ckptMu holder parked in WaitDurable/waitOrLeadFlushLocked.
	var (
		alreadyClosed bool
		flushErr      error
		haltedErr     error
	)
	func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.closed {
			alreadyClosed = true
			return
		}
		if w.closing {
			for w.closing && !w.closed {
				w.leaderCond.Wait()
			}
			alreadyClosed = true
			return
		}
		w.closing = true
		w.leaderCond.Broadcast()
		// Drain in-flight flushes/reclaims and flush pending records BEFORE
		// waiting on activeReplays so a caller holding a replay cursor that
		// staged a write and entered WaitDurable is unblocked immediately.
		for w.flushing || w.reclaiming {
			w.leaderCond.Wait()
		}
		w.stopFlushTimerLocked()
		if !w.halted && len(w.pending) > 0 {
			flushErr = w.leadFlushLocked()
		}
		if w.halted && (len(w.pending) > 0 || w.durableSeq < w.stagedSeq) {
			haltedErr = w.haltedErrLocked()
		}
		if w.pendingDone != nil {
			close(w.pendingDone)
			w.pendingDone = nil
			w.pendingLeaderWaiter = false
		}
		// Wake any caller (including replay-cursor or ckptMu holders) parked in
		// WaitDurable / waitOrLeadFlushLocked now that pending records are
		// durable or halted.
		w.leaderCond.Broadcast()
		for w.flushing || w.activeReplays > 0 || w.reclaiming {
			w.leaderCond.Wait()
		}
	}()
	if alreadyClosed {
		return nil
	}

	// Phase 2: acquire ckptMu -> mu in canonical lock order to drain any
	// in-flight wal.ckpt I/O before closing handles and releasing wal.lock.
	w.ckptMu.Lock()
	defer w.ckptMu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()

	if haltedErr == nil && w.halted && (len(w.pending) > 0 || w.durableSeq < w.stagedSeq) {
		haltedErr = w.haltedErrLocked()
	}
	closeErr := w.closeActiveHandle()
	if w.lock != nil {
		closeErr = errors.Join(closeErr, w.lock.Close())
		w.lock = nil
	}
	w.closed = true
	w.closedAtomic.Store(true)
	w.closing = false
	clear(w.pending)
	clear(w.recyclePending)
	releaseWALBufs(w.pendingPooled)
	w.pending = nil
	w.pendingArena = nil
	w.pendingPooled = nil
	w.pendingBytes = 0
	w.pendingBytesAtomic.Store(0)
	w.recyclePending = nil
	w.recycleArena = nil
	w.recyclePooled = nil
	w.encScratch.resetOrShrink(walScratchMaxCap / max(1, w.stripeCount))
	w.encScratch = batchEncoderScratch{}
	w.leaderCond.Broadcast()
	if flushErr != nil {
		return flushErr
	}
	if haltedErr != nil {
		return haltedErr
	}
	return closeErr
}

// DurableLSN returns the highest LSN guaranteed Fdatasync'd to disk.
func (w *WAL) DurableLSN() uint64 {
	return w.durableLSNAtomic.Load()
}

// PendingBytes returns the buffered WAL bytes without locking.  striped
// WALs include the batch in flight until its file sync returns.
func (w *WAL) PendingBytes() int64 {
	if w == nil {
		return 0
	}
	return w.pendingBytesAtomic.Load()
}

// FileStore returns the backing sys.FileStore for this WAL.
func (w *WAL) FileStore() sys.FileStore {
	if w == nil {
		return nil
	}
	return w.fs
}

// SegmentBytes returns the rotation target so catchup can limit how
// many segment files it pins for a given byte budget.
func (w *WAL) SegmentBytes() int64 {
	return w.segmentBytes
}

// DiskSpace reports available and total disk space from the WAL's backing
// FileStore if it implements sys.DiskSpaceProvider.
func (w *WAL) DiskSpace() (freeBytes, totalBytes uint64, ok bool) {
	if w == nil || w.fs == nil {
		return 0, 0, false
	}
	p, ok := w.fs.(sys.DiskSpaceProvider)
	if !ok {
		return 0, 0, false
	}
	return p.DiskSpace()
}

// StagedLSN returns the highest LSN accepted into the WAL (including buffered
// records not yet flushed under T_wal > 0).
func (w *WAL) StagedLSN() uint64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.stagedLSN
}

// LastLSN returns the highest LSN assigned by the WAL (equal to DurableLSN
// after recovery or when no buffered records are pending).
func (w *WAL) LastLSN() uint64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.stagedLSN
}

// OldestRetainedLSN returns the lowest LSN still present in any retained WAL
// segment (or DurableLSN+1 if all prior segments were reclaimed).
func (w *WAL) OldestRetainedLSN() uint64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.oldestRetainedLSN
}

// PinnedSegments returns the number of sealed segments eligible for reclamation
// (older than keepReplayBytes) that remained pinned at the last Reclaim call.
func (w *WAL) PinnedSegments() int64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.pinnedSegments
}

// ShardState returns the latest durable state for shardID.
func (w *WAL) ShardState(shardID uint32) (ShardState, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	st, ok := w.durableShards[shardID]
	return st, ok
}

// ShardStateByID returns the latest durable state for shardID.
func (w *WAL) ShardStateByID(shardID uint32) (ShardState, bool) {
	return w.ShardState(shardID)
}

// ShardDurableLSN returns the latest Fdatasync-durable LSN for shardID.
func (w *WAL) ShardDurableLSN(shardID uint32) uint64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.durableShards[shardID].DurableLSN
}

// ShardStagedLSN returns the latest staged (possibly buffered) LSN for shardID.
func (w *WAL) ShardStagedLSN(shardID uint32) uint64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.stagedShards[shardID].DurableLSN
}

// ShardMinRetainedLSN returns the lowest WAL record LSN currently retained on
// disk for shardID across all sealed and active segments, or 0 if no records
// for shardID exist in any retained segment.
func (w *WAL) ShardMinRetainedLSN(shardID uint32) uint64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return 0
	}
	var minL uint64
	resetLoc, hasReset := w.shardResetPos[shardID]
	for _, seg := range w.segments {
		if seg.recordCount == 0 {
			continue
		}
		if hasReset && seg.id < resetLoc.segID {
			continue
		}
		sp, ok := seg.findSpan(shardID)
		if !ok || sp.RecordCount == 0 || sp.MaxLSN == 0 {
			continue
		}
		// Normal WAL records always have LSN >= 1; only RecShardReset and
		// RecShardTruncate can carry LSN == 0 (and are skipped during replay).
		// If a segment begins with a reset/truncate at LSN 0 followed by
		// positive-LSN records, sp.MinLSN is 0 while sp.MaxLSN >= 1; clamp to
		// 1 so callers never mistake an active span for "no retained records".
		spanMin := sp.MinLSN
		if spanMin == 0 {
			spanMin = 1
		}
		if minL == 0 || spanMin < minL {
			minL = spanMin
		}
	}
	return minL
}

func shardStateAt(rec *Record) ShardState {
	return ShardState{
		ShardID:    rec.ShardID,
		LastTerm:   rec.Term,
		DurableLSN: rec.LSN,
		PrefixHash: rec.PrefixHash,
	}
}

type baseStateCandidate struct {
	segID    uint64
	batchOff int64
	recIdx   int
	state    ShardState
	valid    bool
}

func (c baseStateCandidate) after(other baseStateCandidate) bool {
	if !other.valid {
		return true
	}
	if c.segID != other.segID {
		return c.segID > other.segID
	}
	if c.batchOff != other.batchOff {
		return c.batchOff > other.batchOff
	}
	return c.recIdx > other.recIdx
}

// ShardBaseState returns the durable ShardState immediately before record
// firstLSN for shardID. A private WAL copy of retained records needs this base
// state so the prefix hash chain starting at firstLSN matches the shared WAL
// even after earlier segments were reclaimed, reset, or truncated.
func (w *WAL) ShardBaseState(shardID uint32, firstLSN uint64) (ShardState, error) {
	if firstLSN <= 1 {
		return ShardState{ShardID: shardID}, nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return ShardState{}, ErrWALClosed
	}

	prevLSN := firstLSN - 1
	resetLoc, hasReset := w.shardResetPos[shardID]
	truncRules := w.shardTruncates[shardID]

	var best baseStateCandidate
	if hasReset {
		if anchor, ok := w.shardResetAnchors[shardID]; ok && anchor.LSN == prevLSN {
			superseded := false
			for _, rule := range truncRules {
				if rule.targetLSN < anchor.LSN {
					superseded = true
					break
				}
			}
			if !superseded {
				cand := baseStateCandidate{
					segID:    resetLoc.segID,
					batchOff: resetLoc.batchOff,
					recIdx:   resetLoc.recIdx,
					state:    shardStateAt(&anchor),
					valid:    true,
				}
				if cand.after(best) {
					best = cand
				}
			}
		}
	}

	for i, rule := range truncRules {
		if rule.targetLSN != prevLSN {
			continue
		}
		superseded := false
		for j := i + 1; j < len(truncRules); j++ {
			if truncRules[j].targetLSN < rule.targetLSN {
				superseded = true
				break
			}
		}
		if superseded {
			continue
		}
		cand := baseStateCandidate{
			segID:    rule.segID,
			batchOff: rule.batchOff,
			recIdx:   rule.recIdx,
			state:    rule.target,
			valid:    true,
		}
		if cand.after(best) {
			best = cand
		}
	}

	for _, seg := range slices.Backward(w.segments) {
		// Segment headers capture shard states BEFORE any records inside that
		// segment, so headers on or before resetLoc.segID predate RecShardReset.
		if hasReset && seg.id <= resetLoc.segID {
			break
		}
		// Any valid candidate at or after seg.id physically follows seg's header.
		if best.valid && best.segID >= seg.id {
			continue
		}
		if _, ok := seg.findSpan(shardID); !ok {
			continue
		}
		truncated := false
		for _, rule := range truncRules {
			if rule.segID >= seg.id && rule.targetLSN < prevLSN {
				truncated = true
				break
			}
		}
		if truncated {
			continue
		}
		f, err := w.fs.Open(seg.name)
		if err != nil {
			return ShardState{}, err
		}
		// A segment without records can be shorter than its state list, so the
		// size limit comes from dataOff.
		hdr, valid, err := readSegmentHeader(f, seg.id, seg.dataOff)
		if err = errors.Join(err, f.Close()); err != nil {
			return ShardState{}, err
		}
		if valid {
			for _, st := range hdr.States {
				if st.ShardID == shardID && st.DurableLSN == prevLSN {
					cand := baseStateCandidate{
						segID:    seg.id,
						batchOff: 0,
						recIdx:   -1,
						state:    st,
						valid:    true,
					}
					if cand.after(best) {
						best = cand
					}
					break
				}
			}
		}
	}

	if best.valid {
		return best.state, nil
	}
	return ShardState{}, fmt.Errorf("%w: no state for shard %d before lsn %d", ErrCorruptSegment, shardID, firstLSN)
}

// ShardSealedMaxLSN returns the highest LSN of shardID present in any sealed
// segment, or 0 if no sealed segment contains records for shardID.
func (w *WAL) ShardSealedMaxLSN(shardID uint32) uint64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	var maxL uint64
	resetLoc, hasReset := w.shardResetPos[shardID]
	truncRules := w.shardTruncates[shardID]
	for _, seg := range w.segments {
		if !seg.sealed {
			continue
		}
		if hasReset && seg.id < resetLoc.segID {
			continue
		}
		if sp, ok := seg.findSpan(shardID); ok {
			effMax := sp.MaxLSN
			for _, r := range truncRules {
				if r.segID > seg.id && r.targetLSN < effMax {
					effMax = r.targetLSN
				}
			}
			if effMax > maxL {
				maxL = effMax
			}
		}
	}
	return maxL
}

// ShardExcessSealedMaxLSN returns the highest non-superseded LSN for shardID
// present in the oldest sealed segments that push total on-disk WAL bytes above
// budget. It returns 0 when total WAL bytes <= budget, when no sealed segments
// are excess, or when shardID has no non-superseded records in those excess
// segments.
//
// in a shared multi-shard WAL, a quiet shard containing even one old record pins
// the oldest sealed segment and blocks reclamation of all newer segments.
// Targeting excess sealed segments ensures any pinning shard flushes the runs
// blocking reclaim while non-pinning shards with hot runs only in recent tail
// segments skip flushing entirely.
func (w *WAL) ShardExcessSealedMaxLSN(shardID uint32, budget int64) uint64 {
	if budget <= 0 {
		return 0
	}
	w.mu.RLock()
	defer w.mu.RUnlock()

	var tailBytes int64
	excessIdx := -1
	for i := len(w.segments) - 1; i >= 0; i-- {
		tailBytes += w.segments[i].fileSize
		if tailBytes > budget && w.segments[i].sealed {
			excessIdx = i
			break
		}
	}
	if excessIdx < 0 {
		return 0
	}

	var maxL uint64
	if !w.perShardLSN {
		for j := 0; j <= excessIdx; j++ {
			seg := w.segments[j]
			if seg.sealed && seg.maxLSN > maxL {
				maxL = seg.maxLSN
			}
		}
		return maxL
	}

	resetLoc, hasReset := w.shardResetPos[shardID]
	truncRules := w.shardTruncates[shardID]
	for j := 0; j <= excessIdx; j++ {
		seg := w.segments[j]
		if !seg.sealed {
			continue
		}
		if hasReset && seg.id < resetLoc.segID {
			continue
		}
		if sp, ok := seg.findSpan(shardID); ok {
			effMax := sp.MaxLSN
			for _, r := range truncRules {
				if r.segID > seg.id && r.targetLSN < effMax {
					effMax = r.targetLSN
				}
			}
			if effMax > maxL {
				maxL = effMax
			}
		}
	}
	return maxL
}

// AllShardStates returns a copy of all known durable per-shard states.
func (w *WAL) AllShardStates() map[uint32]ShardState {
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := make(map[uint32]ShardState, len(w.durableShards))
	for k, v := range w.durableShards {
		out[k] = v
	}
	return out
}

// Halted reports whether the WAL has latched a durability error.
func (w *WAL) Halted() bool {
	return w.haltedAtomic.Load()
}

// HaltErr returns the underlying error that caused the WAL to halt, or nil.
func (w *WAL) HaltErr() error {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.haltErr
}

// ReclaimLimits returns the last LSN per shard that still holds a sealed
// segment.  use these limits only to schedule checkpoints.  reclaim checks
// the records and pins again before removing the file.
func (w *WAL) ReclaimLimits(segID uint64) map[uint32]uint64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	for _, seg := range w.segments {
		if seg.id != segID || !seg.sealed {
			continue
		}
		limits := make(map[uint32]uint64, len(seg.sortedSpans))
		for i := range seg.sortedSpans {
			sp := &seg.sortedSpans[i]
			if limit, ok := reclaimSpanMax(segID, sp, w.shardResetPos, w.shardTruncates); ok {
				limits[sp.ShardID] = limit
			}
		}
		return limits
	}
	return nil
}

// SegmentSpans returns a copy of the ShardSpan index for segment segID.
func (w *WAL) SegmentSpans(segID uint64) ([]ShardSpan, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	for _, seg := range w.segments {
		if seg.id != segID {
			continue
		}
		if seg.sealed {
			cp := make([]ShardSpan, len(seg.sortedSpans))
			copy(cp, seg.sortedSpans)
			return cp, true
		}
		return sortedSpansFromMap(seg.shardSpans), true
	}
	return nil, false
}

func (w *WAL) recordFsyncDuration(us int64) {
	b := fsyncDurationBucket(us)
	w.fsyncBucketsCum[b].Add(1)
	w.fsyncBucketsDelta[b].Add(1)
	w.lastFsyncUS.Store(us)
	for {
		cur := w.maxFsyncUS.Load()
		if us <= cur || w.maxFsyncUS.CompareAndSwap(cur, us) {
			break
		}
	}
	for {
		cur := w.windowMaxFsyncUS.Load()
		if us <= cur || w.windowMaxFsyncUS.CompareAndSwap(cur, us) {
			break
		}
	}
}

// SwapWindowMaxFsyncUS atomically returns the maximum fsync duration in
// microseconds observed since the previous swap and resets the window peak to
// zero. Stats().MaxFsyncUS remains unaffected as the lifetime peak.
func (w *WAL) SwapWindowMaxFsyncUS() int64 {
	return w.windowMaxFsyncUS.Swap(0)
}

// DrainFsyncDurationBuckets atomically swaps each fsync duration delta bucket
// to zero and returns the counts observed since the previous drain. Bucket i
// corresponds to FsyncDurationBoundsUS[i] (<= bound), with bucket 15 containing
// overflow observations (> 5_000_000 us). Cumulative totals in Stats() are
// unaffected.
func (w *WAL) DrainFsyncDurationBuckets() [16]uint64 {
	var out [16]uint64
	for i := range out {
		out[i] = w.fsyncBucketsDelta[i].Swap(0)
	}
	return out
}

// ShardRetainedBytes returns the total on-disk WAL bytes currently attributed
// to shardID across all retained (sealed and active) WAL segments.
func (w *WAL) ShardRetainedBytes(shardID uint32) int64 {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.shardRetainedBytes[shardID]
}

func (w *WAL) addSegmentShardBytesLocked(seg *segmentMeta) {
	for sid, n := range seg.shardBytes {
		if n > 0 {
			w.shardRetainedBytes[sid] += n
		}
	}
}

func (w *WAL) subSegmentShardBytesLocked(seg *segmentMeta) {
	for sid, n := range seg.shardBytes {
		if n <= 0 {
			continue
		}
		rem := w.shardRetainedBytes[sid] - n
		if rem <= 0 {
			delete(w.shardRetainedBytes, sid)
		} else {
			w.shardRetainedBytes[sid] = rem
		}
	}
}

// attributeBatchShardBytes distributes frameBytes across the shards present in
// recs proportionally to each shard's uncompressed record byte size and adds
// each share into segBytes (and optionally totalBytes when non-nil).
func attributeBatchShardBytes(segBytes, totalBytes map[uint32]int64, recs []Record, frameBytes int64) {
	if len(recs) == 0 || frameBytes <= 0 {
		return
	}
	firstSID := recs[0].ShardID
	singleShard := true
	for i := 1; i < len(recs); i++ {
		if recs[i].ShardID != firstSID {
			singleShard = false
			break
		}
	}
	if singleShard {
		segBytes[firstSID] += frameBytes
		if totalBytes != nil {
			totalBytes[firstSID] += frameBytes
		}
		return
	}
	var totalRaw int64
	rawByShard := make(map[uint32]int64, 4)
	for i := range recs {
		sz := int64(recordHeaderSize + len(recs[i].Payload))
		rawByShard[recs[i].ShardID] += sz
		totalRaw += sz
	}
	if totalRaw <= 0 {
		return
	}
	var assigned int64
	var maxSID uint32
	var maxRaw int64
	for sid, raw := range rawByShard {
		share := (frameBytes * raw) / totalRaw
		if share > 0 {
			segBytes[sid] += share
			if totalBytes != nil {
				totalBytes[sid] += share
			}
			assigned += share
		}
		if raw > maxRaw || (raw == maxRaw && sid < maxSID) {
			maxRaw = raw
			maxSID = sid
		}
	}
	if rem := frameBytes - assigned; rem > 0 {
		segBytes[maxSID] += rem
		if totalBytes != nil {
			totalBytes[maxSID] += rem
		}
	}
}

func estimateSealedShardBytes(spans []ShardSpan, totalRecords uint32, dataBytes int64) map[uint32]int64 {
	if len(spans) == 0 || dataBytes <= 0 {
		return nil
	}
	out := make(map[uint32]int64, len(spans))
	if len(spans) == 1 {
		out[spans[0].ShardID] = dataBytes
		return out
	}
	var total int64
	for _, sp := range spans {
		total += int64(sp.RecordCount)
	}
	if total <= 0 {
		total = int64(totalRecords)
	}
	if total <= 0 {
		return out
	}
	var assigned int64
	var maxSID uint32
	var maxCnt int64
	for _, sp := range spans {
		cnt := int64(sp.RecordCount)
		share := (dataBytes * cnt) / total
		if share > 0 {
			out[sp.ShardID] = share
			assigned += share
		}
		if cnt > maxCnt {
			maxCnt = cnt
			maxSID = sp.ShardID
		}
	}
	if rem := dataBytes - assigned; rem > 0 {
		out[maxSID] += rem
	}
	return out
}

// ReclaimBlockedBy returns the last blocker without scanning the segment list.
func (w *WAL) ReclaimBlockedBy() ReclaimBlocker {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.reclaimBlockedBy
}

// Stats returns a point-in-time snapshot of WAL metrics.
func (w *WAL) Stats() Stats {
	w.mu.RLock()
	defer w.mu.RUnlock()
	active := 0
	sealed := 0
	var sealedMaxLSN uint64
	var currentDiskBytes int64
	for _, seg := range w.segments {
		currentDiskBytes += seg.fileSize
		if seg.sealed {
			sealed++
			if seg.maxLSN > sealedMaxLSN {
				sealedMaxLSN = seg.maxLSN
			}
		} else {
			active++
		}
	}
	var fsyncBuckets [16]uint64
	for i := range fsyncBuckets {
		fsyncBuckets[i] = w.fsyncBucketsCum[i].Load()
	}
	return Stats{
		Segments:             len(w.segments),
		ActiveSegments:       active,
		SealedSegments:       sealed,
		SealedMaxLSN:         sealedMaxLSN,
		PinnedSegments:       w.pinnedSegments,
		ReclaimBlockedBy:     w.reclaimBlockedBy,
		DurableLSN:           w.durableLSN,
		StagedLSN:            w.stagedLSN,
		OldestRetainedLSN:    w.oldestRetainedLSN,
		PendingRecords:       len(w.pending),
		PendingBytes:         w.pendingBytes + w.detachedBytes,
		BatchesWritten:       w.batchesWritten,
		LZ4Batches:           w.lz4Batches,
		RawBatches:           w.rawBatches,
		RecordsWritten:       w.recordsWritten,
		RawBytesWritten:      w.rawBytesWritten,
		DiskBytesWritten:     w.diskBytesWritten,
		CurrentDiskBytes:     currentDiskBytes,
		ReclaimedSegments:    w.reclaimedSegments,
		FsyncDurationBuckets: fsyncBuckets,
		LastFsyncUS:          w.lastFsyncUS.Load(),
		MaxFsyncUS:           w.maxFsyncUS.Load(),
		Halted:               w.halted,
		HaltErr:              w.haltErrStr,
		FsyncErrors:          w.fsyncErrors.Load(),
		WriteErrors:          w.writeErrors.Load(),
		RotateErrors:         w.rotateErrors.Load(),
		CheckpointErrors:     w.checkpointErrors.Load(),
		ReclaimErrors:        w.reclaimErrors.Load(),
		ForgetErrors:         w.forgetErrors.Load(),
	}
}
