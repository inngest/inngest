package cold

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

const (
	// DefaultMaxOpenHandles is the default open FD LRU cache capacity for coldlog.
	DefaultMaxOpenHandles = 64

	// coldBatchWriteMaxBytes caps each coalesced normal-run write chunk to 1 MiB
	// before syncing so callers stay responsive while amortizing Fdatasync.
	coldBatchWriteMaxBytes = 1 << 20

	// maxPackedDeltaChunkBytes caps packed sub-4 MiB Manifest step chunks so
	// individual delta segments stay well within ReadBufferPool caps while
	// keeping SegmentTable counts small (< MaxSegmentsPerManifest).
	maxPackedDeltaChunkBytes = 2 << 20

	// coldlogInstallMarkerName isolates coldlog's internal install marker from
	// shard.Runtime's N13 "install.inprogress" marker in the same directory.
	coldlogInstallMarkerName = "coldlog.install.inprogress"
)

// coldlogMarkerFS wraps a sys.FileStore so coldlog reads/writes/removes
// "coldlog.install.inprogress" whenever it touches installmarker.FileName
// ("install.inprogress"), leaving shard.Runtime exclusive N13 ownership of
// "install.inprogress" across OpenInstalledSnapshot -> VerifyCut -> RecShardReset.
type coldlogMarkerFS struct {
	inner sys.FileStore
}

type coldlogMarkerLockerFS struct {
	coldlogMarkerFS
	locker sys.Locker
}

func wrapColdlogMarkerFS(fs sys.FileStore) sys.FileStore {
	base := coldlogMarkerFS{inner: fs}
	if locker, ok := fs.(sys.Locker); ok {
		return &coldlogMarkerLockerFS{coldlogMarkerFS: base, locker: locker}
	}
	return &base
}

func rewriteMarkerOut(name string) string {
	if name == installmarker.FileName {
		return coldlogInstallMarkerName
	}
	return name
}

func (f *coldlogMarkerFS) Open(name string) (sys.File, error) {
	return f.inner.Open(rewriteMarkerOut(name))
}

func (f *coldlogMarkerFS) Remove(name string) error {
	return f.inner.Remove(rewriteMarkerOut(name))
}

func (f *coldlogMarkerFS) Rename(oldName, newName string) error {
	return f.inner.Rename(rewriteMarkerOut(oldName), rewriteMarkerOut(newName))
}

func (f *coldlogMarkerFS) List() ([]string, error) {
	names, err := f.inner.List()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		switch n {
		case installmarker.FileName:
			// Hide shard.Runtime's N13 install marker from coldlog.
			continue
		case coldlogInstallMarkerName:
			out = append(out, installmarker.FileName)
		default:
			out = append(out, n)
		}
	}
	return out, nil
}

func (f *coldlogMarkerFS) SyncDir() error {
	return f.inner.SyncDir()
}

func (f *coldlogMarkerLockerFS) Lock(name string) (io.Closer, error) {
	return f.locker.Lock(name)
}

// Option configures a cold Store.
type Option func(*storeConfig)

type storeConfig struct {
	clock                sys.Clock
	logger               *slog.Logger
	ioPool               *sys.IOPool
	sharedFDCache        *coldlog.SharedFDCache
	readPool             *coldlog.ReadBufferPool
	partitionID          uint32
	ioWorkers            int
	syncIO               bool
	maxOpenHandles       int
	recoverConcurrency   int
	defragMaxBytesPerSec int64
	segmentTargetBytes   uint64
	maxRecordBytes       uint64
	defragKick           chan<- struct{}
	onTombstonesFlushed  func([]TombstoneEntry)
	durableLSN           func() uint64
}

// WithDefragKick registers a non-blocking notification channel signaled
// whenever a segment seals or drops below 50% live bytes.
func WithDefragKick(ch chan<- struct{}) Option {
	return func(c *storeConfig) { c.defragKick = ch }
}

// OnTombstonesFlushed registers a callback invoked after cold tombstones are
// durably synced to disk (outside writeMu and mu).
func OnTombstonesFlushed(fn func([]TombstoneEntry)) Option {
	return func(c *storeConfig) { c.onTombstonesFlushed = fn }
}

// WithDurableLSN registers a lock-free provider returning the shard's current
// durable WAL LSN fence for cold tombstone persistence.
func WithDurableLSN(fn func() uint64) Option {
	return func(c *storeConfig) { c.durableLSN = fn }
}

// WithClock injects a real or simulated sys.Clock.
func WithClock(c sys.Clock) Option {
	return func(cfg *storeConfig) { cfg.clock = c }
}

// WithLogger injects a *slog.Logger (defaults to slog.Default() when nil).
func WithLogger(l *slog.Logger) Option {
	return func(cfg *storeConfig) { cfg.logger = l }
}

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

// WithIOWorkers configures the owned IOPool worker goroutine count.
func WithIOWorkers(n int) Option {
	return func(cfg *storeConfig) { cfg.ioWorkers = n }
}

// WithSyncIO executes owned IOPool I/O synchronously on the caller's goroutine.
func WithSyncIO(enabled bool) Option {
	return func(cfg *storeConfig) { cfg.syncIO = enabled }
}

// WithIOPool attaches a node-shared *sys.IOPool (not closed by Store.Close).
func WithIOPool(pool *sys.IOPool) Option {
	return func(cfg *storeConfig) { cfg.ioPool = pool }
}

// WithSharedFDCache attaches a node-shared *coldlog.SharedFDCache.
func WithSharedFDCache(cache *coldlog.SharedFDCache) Option {
	return func(cfg *storeConfig) { cfg.sharedFDCache = cache }
}

// WithReadBufferPool attaches a node-shared *coldlog.ReadBufferPool.
func WithReadBufferPool(pool *coldlog.ReadBufferPool) Option {
	return func(cfg *storeConfig) { cfg.readPool = pool }
}

// WithPartitionID stamps partitionID into coldlog segment headers.
func WithPartitionID(id uint32) Option {
	return func(cfg *storeConfig) { cfg.partitionID = id }
}

// WithMaxOpenHandles configures the per-store FD cache cap when no SharedFDCache is set.
func WithMaxOpenHandles(n int) Option {
	return func(cfg *storeConfig) {
		if n > 0 {
			cfg.maxOpenHandles = n
		}
	}
}

// WithRecoverConcurrency configures parallel recovery workers in coldlog.Open.
func WithRecoverConcurrency(n int) Option {
	return func(cfg *storeConfig) {
		if n > 0 {
			cfg.recoverConcurrency = n
		}
	}
}

// WithDefragMaxBytesPerSec caps background defragmentation copy throughput.
// Values <= 0 disable pacing.
func WithDefragMaxBytesPerSec(bps int64) Option {
	return func(cfg *storeConfig) {
		if bps < 0 {
			bps = 0
		}
		cfg.defragMaxBytesPerSec = bps
	}
}

// WithSegmentTargetBytes configures the normal coldlog segment target size.
// Must be page-aligned, >= 4*PageSize, and <= BlockSize (4 MiB) so normal
// segment offsets fit in 10-bit ColdLoc fields.
func WithSegmentTargetBytes(target uint64) Option {
	return func(cfg *storeConfig) { cfg.segmentTargetBytes = target }
}

// WithMaxRecordBytes caps the encoded length of any single appended coldlog
// record (defaults to DefaultMaxRecordBytes = 33 MiB).
func WithMaxRecordBytes(maxBytes uint64) Option {
	return func(cfg *storeConfig) { cfg.maxRecordBytes = maxBytes }
}

// DefragMaxBytesPerSec returns the configured defragmentation pacing limit (0 = unlimited).
func (s *Store) DefragMaxBytesPerSec() int64 {
	return s.defragMaxBytesPerSec
}

// ReadDurationBoundsUS mirrors metrics.StatestoreLatencyBoundaries (us).
var ReadDurationBoundsUS = [15]int64{
	100, 250, 500, 1_000, 2_500, 5_000, 10_000, 25_000,
	50_000, 100_000, 250_000, 500_000, 1_000_000, 2_500_000, 5_000_000,
}

// MaintDurationBoundsMS mirrors metrics.StatestoreMaintenanceDurationBoundaries (ms).
var MaintDurationBoundsMS = [13]int64{
	1, 5, 10, 25, 50, 100, 250, 500, 1_000, 2_500, 5_000, 10_000, 30_000,
}

func readDurationBucket(us int64) int {
	for i, b := range ReadDurationBoundsUS {
		if us <= b {
			return i
		}
	}
	return len(ReadDurationBoundsUS)
}

func maintDurationBucket(ms int64) int {
	for i, b := range MaintDurationBoundsMS {
		if ms <= b {
			return i
		}
	}
	return len(MaintDurationBoundsMS)
}

// OpDurationBuckets holds drained delta counts per histogram bucket.
type OpDurationBuckets struct {
	ReadOK  [16]uint64
	ReadErr [16]uint64
	Flush   [14]uint64
	Defrag  [14]uint64
}

// StoreStats reports cold tier segment conservation and I/O counters.
type StoreStats struct {
	AllocatedColdBlocks    int64
	AllocatedJumboBlocks   int64
	FreeBlocks             int64
	DefraggedBlocks        int64
	BytesRead              int64
	BytesWritten           int64
	PreadCount             int64
	PwriteCount            int64
	OpenHandles            int
	ActiveBlockID          uint64
	ActiveBlockLiveBytes   uint32
	Halted                 bool
	HaltErr                string
	ReadErrors             uint64
	WriteErrors            uint64
	DefragErrors           uint64
	ReadDurationBuckets    [16]uint64
	ReadErrDurationBuckets [16]uint64
	FlushDurationBuckets   [14]uint64
	DefragDurationBuckets  [14]uint64

	LiveBytes                   int64
	NonliveBytes                int64
	DefragEligibleBlocks        int64
	DefragZeroLiveBlocks        int64
	DefragEligibleNonliveBytes  int64
	DefragOldestEligibleSeconds int64
	DefragCopiedBytes           uint64
	DefragAborts                uint64
}

// RecoveredRun describes a live run recovered from coldlog segment files.
type RecoveredRun struct {
	RunID      ulid.ULID
	Loc        ColdLoc
	Generation uint32
	IsManifest bool
	Summary    Summary
}

// RecoveredState is returned by Store.Recover so the caller can rebuild its
// in-memory RunIndex accurately after a restart or crash.
type RecoveredState struct {
	LiveRuns              map[ulid.ULID]RecoveredRun
	Tombstones            map[ulid.ULID]uint32
	TombstoneTargets      map[ulid.ULID][]BlockRef
	OrphanJumboReclaimed  int
	SealedBlocksScanned   int
	UnsealedBlocksScanned int
}

// RecoverStats summarizes recovery scan counts produced by Store.RecoverInto.
type RecoverStats struct {
	LiveRunsCount           int
	TombstonesCount         int
	OrphanJumboReclaimed    int
	SealedBlocksScanned     int
	UnsealedBlocksScanned   int
	UncommittedOrFreeBlocks int
	CorruptJumboBlocks      int
}

type deltaRefKey struct {
	segID  uint64
	offset uint32
}

type deltaSegRef struct {
	SegID        uint64
	Offset       uint32
	Length       uint32
	AlignedBytes uint64
}

type largeRunAccounting struct {
	RunID                ulid.ULID
	ManifestLoc          ColdLoc
	ManifestAlignedBytes uint64
	Generation           uint32
	OversizedSegs        []uint64
	DeltaRefs            []deltaSegRef
	// relocPeer links an in-flight Manifest defrag copy to its peer so
	// concurrent DeleteRun/AppendDelta stay consistent while Relocate runs.
	relocPeer     ColdLoc
	isRelocTarget bool
}

type pendingFreeOversized struct {
	runID  ulid.ULID
	gen    uint32
	walLSN uint64
	segIDs []uint64
}

type pendingTombstone struct {
	TombstoneEntry
	seq uint64
}

type pendingPruneEntry struct {
	runIDs     []ulid.ULID
	tombRunIDs []ulid.ULID
	hasRuns    bool
}

type segMetaEntry struct {
	segID               uint64
	streamKind          coldlog.StreamKind
	oversized           bool
	createdSec          uint32
	liveBytes           uint64
	defragging          bool
	eligibleGC          bool
	tombRetrySec        uint32
	tombRetryRecycleGen uint64
	ownerRunID          ulid.ULID
	ownerGen            uint32
	hasWireCRC          bool
	wireCRC32C          uint32
}

type importSegmentState struct {
	mu     sync.Mutex
	writer *coldlog.ImportSegmentWriter
	crc    uint32
}

// Store is the Run-policy cold storage adapter wrapping *coldlog.Store.
type Store struct {
	fs                   sys.FileStore
	markerFS             sys.FileStore
	clock                sys.Clock
	logger               *slog.Logger
	io                   *sys.IOPool
	ownIO                bool
	clogCfg              coldlog.Config
	clog                 *coldlog.Store
	segmentTargetBytes   uint64
	maxNormalDeltaBytes  int
	defragMaxBytesPerSec int64
	defragKick           chan<- struct{}
	onTombstonesFlushed  func([]TombstoneEntry)
	durableLSN           func() uint64
	flushWaitHook        func()

	// writeMu serializes cold mutations (writes, deltas, tombstone flushes, seals, wipes).
	writeMu lockrank.Mutex[lockrank.RunColdWrite]

	// mu protects segment accounting, off-heap run/tombstone indexes, largeRuns,
	// pendingTombstones, and pendingPruneSegs. Never held across coldlog I/O
	// or DefragCallbacks.
	mu                   lockrank.RWMutex[lockrank.RunColdMeta]
	closed               bool
	segMeta              map[uint64]*segMetaEntry
	largeRuns            map[ColdLoc]*largeRunAccounting
	largeRunsByDelta     map[deltaRefKey]map[ColdLoc]*largeRunAccounting
	runSegIdx            coldRunSegIndex
	tombSegIdx           coldTombSegIndex
	pendingTombstones    []pendingTombstone
	tombInFlight         int
	nextTombSeq          uint64
	pendingFreeOversized []pendingFreeOversized
	recycleQueue         []uint64
	pendingPruneSegs     map[uint64]*pendingPruneEntry
	readPins             map[uint64][]*coldlog.ReadPin
	runSegRecycleGen     uint64
	defraggedBlocks      int64
	activeDataSegID      uint64

	// importMu guards active ImportSegmentWriter sessions during snapshot install.
	importMu      sync.Mutex
	importWriters map[uint64]*importSegmentState

	opMu        sync.Mutex
	closing     bool
	closingCh   chan struct{}
	closingOnce sync.Once
	opWG        sync.WaitGroup

	wiped atomic.Bool

	haltMu     sync.Mutex
	halted     atomic.Bool
	haltErrVal error
	haltErrStr string

	readErrors        atomic.Uint64
	writeErrors       atomic.Uint64
	defragErrors      atomic.Uint64
	defragAborts      atomic.Uint64
	defragCopiedBytes atomic.Uint64

	readOKBucketsCum     [16]atomic.Uint64
	readErrBucketsCum    [16]atomic.Uint64
	flushBucketsCum      [14]atomic.Uint64
	defragBucketsCum     [14]atomic.Uint64
	readOKBucketsDelta   [16]atomic.Uint64
	readErrBucketsDelta  [16]atomic.Uint64
	flushBucketsDelta    [14]atomic.Uint64
	defragBucketsDelta   [14]atomic.Uint64
}

// Open opens a cold Store backed by coldlog on fs. Call Recover or RecoverInto
// to rebuild in-memory run/tombstone indexes from existing segments on disk.
func Open(fs sys.FileStore, opts ...Option) (*Store, error) {
	if fs == nil {
		return nil, fmt.Errorf("cold: FileStore must not be nil")
	}
	cfg := storeConfig{
		clock:              sys.NewRealClock(),
		ioWorkers:          4,
		maxOpenHandles:     DefaultMaxOpenHandles,
		recoverConcurrency: 4,
		segmentTargetBytes: BlockSize,
		maxRecordBytes:     DefaultMaxRecordBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.clock == nil {
		cfg.clock = sys.NewRealClock()
	}
	if cfg.segmentTargetBytes == 0 {
		cfg.segmentTargetBytes = BlockSize
	}
	if cfg.segmentTargetBytes > BlockSize || cfg.segmentTargetBytes < 4*PageSize || cfg.segmentTargetBytes%PageSize != 0 {
		return nil, fmt.Errorf("cold: SegmentTargetBytes (%d) must be a multiple of %d in [%d, %d]",
			cfg.segmentTargetBytes, PageSize, 4*PageSize, BlockSize)
	}
	if cfg.maxRecordBytes == 0 {
		cfg.maxRecordBytes = DefaultMaxRecordBytes
	}

	ioPool := cfg.ioPool
	ownIO := false
	if ioPool == nil {
		ioPool = sys.NewIOPool(cfg.ioWorkers, cfg.syncIO)
		ownIO = true
	}

	markerFS := wrapColdlogMarkerFS(fs)
	clogCfg := coldlog.Config{
		FS:                 markerFS,
		Clock:              cfg.clock,
		IOPool:             ioPool,
		ReadPool:           cfg.readPool,
		SharedFDCache:      cfg.sharedFDCache,
		PartitionID:        cfg.partitionID,
		SegmentTargetBytes: cfg.segmentTargetBytes,
		MaxRecordBytes:     cfg.maxRecordBytes,
		FlushThreshold:     coldBatchWriteMaxBytes + PageSize,
		MaxOpenFDs:         cfg.maxOpenHandles,
		RecoveryWorkers:    cfg.recoverConcurrency,
		BuildUserFooter:    buildRunUserFooter,
	}

	var (
		clog      *coldlog.Store
		hadMarker bool
		err       error
	)
	clog, err = coldlog.Open(clogCfg)
	if errors.Is(err, coldlog.ErrNeedsCatchup) {
		hadMarker = true
		clog, err = coldlog.OpenForInstall(clogCfg)
	}
	if err != nil {
		if ownIO {
			ioPool.Close()
		}
		if errors.Is(err, coldlog.ErrCorruptSegment) || errors.Is(err, coldlog.ErrCorruptRecord) {
			return nil, fmt.Errorf("%w: %w", ErrCorruptData, err)
		}
		return nil, err
	}

	// Reserve 4 pages (header + meta index + footer + alignment safety) so a
	// normal delta chunk written to StreamKindRunDelta never accidentally spills
	// into SegFlagOversizedSingle.
	maxNormalDelta := int(cfg.segmentTargetBytes) - 4*PageSize - RecordHeaderSize
	if maxNormalDelta < PageSize {
		maxNormalDelta = PageSize
	}

	s := &Store{
		fs:                   fs,
		markerFS:             markerFS,
		clock:                cfg.clock,
		logger:               cfg.logger,
		io:                   ioPool,
		ownIO:                ownIO,
		clogCfg:              clogCfg,
		clog:                 clog,
		segmentTargetBytes:   cfg.segmentTargetBytes,
		maxNormalDeltaBytes:  maxNormalDelta,
		defragMaxBytesPerSec: cfg.defragMaxBytesPerSec,
		defragKick:           cfg.defragKick,
		onTombstonesFlushed:  cfg.onTombstonesFlushed,
		durableLSN:           cfg.durableLSN,
		segMeta:              make(map[uint64]*segMetaEntry),
		largeRuns:            make(map[ColdLoc]*largeRunAccounting),
		largeRunsByDelta:     make(map[deltaRefKey]map[ColdLoc]*largeRunAccounting),
		pendingPruneSegs:     make(map[uint64]*pendingPruneEntry),
		readPins:             make(map[uint64][]*coldlog.ReadPin),
		importWriters:        make(map[uint64]*importSegmentState),
		closingCh:            make(chan struct{}),
	}
	if hadMarker {
		s.wiped.Store(true)
	}
	s.seedSegMetaFromColdLogLocked()
	return s, nil
}

func (s *Store) seedSegMetaFromColdLogLocked() {
	for _, info := range s.clog.ListSegments() {
		s.segMeta[info.SegmentID] = s.segMetaFromInfo(info)
	}
}

func (s *Store) segMetaFromInfo(info coldlog.SegmentInfo) *segMetaEntry {
	createdSec := s.nowSec()
	if info.CreatedMS > 0 {
		createdSec = uint32(info.CreatedMS / 1000)
	}
	return &segMetaEntry{
		segID:      info.SegmentID,
		streamKind: info.StreamKind,
		oversized:  info.Flags&coldlog.SegFlagOversizedSingle != 0 || info.StreamKind == StreamKindRunOversized,
		createdSec: createdSec,
		eligibleGC: info.EligibleGC,
	}
}

func (s *Store) beginOp() error {
	s.opMu.Lock()
	if s.closing {
		s.opMu.Unlock()
		return ErrStoreClosed
	}
	s.opWG.Add(1)
	s.opMu.Unlock()
	return nil
}

func (s *Store) endOp() {
	s.opWG.Done()
}

func (s *Store) notifyTombstonesFlushed(flushed []TombstoneEntry) {
	if len(flushed) > 0 && s.onTombstonesFlushed != nil {
		s.onTombstonesFlushed(flushed)
	}
}

func (s *Store) kickDefrag() {
	if s.defragKick != nil {
		select {
		case s.defragKick <- struct{}{}:
		default:
		}
	}
}

// SignalClosing interrupts any paced defrag sleep without closing the store.
func (s *Store) SignalClosing() {
	s.closingOnce.Do(func() {
		close(s.closingCh)
	})
}

// Close closes the cold store, draining in-flight operations, releasing mmap
// indexes, closing coldlog, and shutting down an owned IOPool.
func (s *Store) Close() error {
	s.opMu.Lock()
	if s.closing {
		s.opMu.Unlock()
		s.opWG.Wait()
		return nil
	}
	s.closing = true
	s.opMu.Unlock()
	s.SignalClosing()

	s.opWG.Wait()
	s.abortAllImportWriters()

	s.writeMu.Lock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.writeMu.Unlock()
		return nil
	}
	s.closed = true
	pins := s.drainAllReadPinsLocked()
	var firstErr error
	if err := s.runSegIdx.close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := s.tombSegIdx.close(); err != nil && firstErr == nil {
		firstErr = err
	}
	s.mu.Unlock()
	s.writeMu.Unlock()

	for _, rp := range pins {
		rp.Release()
	}
	if s.clog != nil {
		if err := s.clog.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.ownIO && s.io != nil {
		s.io.Close()
	}
	return firstErr
}

// AbandonAfterCrash tears down in-memory resources without flushing or writing
// any new bytes to disk (simulating abrupt process death).
func (s *Store) AbandonAfterCrash() {
	s.opMu.Lock()
	s.closing = true
	s.opMu.Unlock()
	s.SignalClosing()

	s.opWG.Wait()

	// Close import writer file handles without removing temp files.
	s.importMu.Lock()
	writers := s.importWriters
	s.importWriters = make(map[uint64]*importSegmentState)
	s.importMu.Unlock()
	for _, st := range writers {
		st.mu.Lock()
		if st.writer != nil {
			_ = st.writer.Close()
		}
		st.mu.Unlock()
	}

	s.writeMu.Lock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.writeMu.Unlock()
		return
	}
	s.closed = true
	pins := s.drainAllReadPinsLocked()
	_ = s.runSegIdx.close()
	_ = s.tombSegIdx.close()
	s.mu.Unlock()
	s.writeMu.Unlock()

	for _, rp := range pins {
		rp.Release()
	}
	if s.clog != nil {
		_ = s.clog.Close()
	}
	if s.ownIO && s.io != nil {
		s.io.Close()
	}
}

func (s *Store) drainAllReadPinsLocked() []*coldlog.ReadPin {
	if len(s.readPins) == 0 {
		return nil
	}
	var out []*coldlog.ReadPin
	for id, list := range s.readPins {
		out = append(out, list...)
		delete(s.readPins, id)
	}
	return out
}

func (s *Store) abortAllImportWriters() {
	s.importMu.Lock()
	writers := s.importWriters
	s.importWriters = make(map[uint64]*importSegmentState)
	s.importMu.Unlock()
	for _, st := range writers {
		st.mu.Lock()
		if st.writer != nil {
			_ = st.writer.Abort()
			st.writer = nil
		}
		st.mu.Unlock()
	}
}

// ColdLog returns the underlying *coldlog.Store substrate (for diagnostics,
// move-pin transfer, and raw-storage invariant verification).
func (s *Store) ColdLog() *coldlog.Store {
	return s.clog
}

// InternalCounts returns point-in-time sizes of internal accounting structures
// for leak and post-drain resource-return checks.
func (s *Store) InternalCounts() (largeRuns, runSegEntries, tombSegEntries, pendingPrunes, segMetas int) {
	s.mu.RLock()
	largeRuns = len(s.largeRuns)
	runSegEntries = s.runSegIdx.len()
	tombSegEntries = s.tombSegIdx.len()
	pendingPrunes = len(s.pendingPruneSegs)
	segMetas = len(s.segMeta)
	s.mu.RUnlock()
	return
}

// Halted reports whether a fatal storage/sync/corruption error has latched.
func (s *Store) Halted() bool {
	return s.halted.Load() || (s.clog != nil && s.clog.HaltedErr() != nil)
}

// Wiped reports whether cold files are wiped/installing and unavailable for normal ops.
func (s *Store) Wiped() bool {
	return s.wiped.Load()
}

// HaltErr returns the latched fatal error if halted, or nil.
func (s *Store) HaltErr() error {
	if s.halted.Load() {
		s.haltMu.Lock()
		err := s.haltErrVal
		s.haltMu.Unlock()
		if err != nil {
			return err
		}
		return ErrColdHalted
	}
	if s.clog != nil {
		if cerr := s.clog.HaltedErr(); cerr != nil {
			return s.latchHalt(cerr)
		}
	}
	return nil
}

// ClearHaltOnInstallComplete clears the local cold halt latch strictly after
// a full snapshot install completes (N13).
func (s *Store) ClearHaltOnInstallComplete() {
	s.haltMu.Lock()
	s.haltErrVal = nil
	s.haltErrStr = ""
	s.halted.Store(false)
	s.haltMu.Unlock()
}

func (s *Store) latchHalt(err error) error {
	if err == nil {
		return nil
	}
	s.haltMu.Lock()
	first := false
	if !s.halted.Load() {
		first = true
		wrapped := err
		if !errors.Is(err, ErrColdHalted) {
			wrapped = fmt.Errorf("%w: %w", ErrColdHalted, err)
		}
		s.haltErrVal = wrapped
		s.haltErrStr = err.Error()
		s.halted.Store(true)
	}
	out := s.haltErrVal
	s.haltMu.Unlock()
	if first {
		defaultLogger(s.logger).Error("cold: permanently halted on I/O error", "err", err)
	}
	return out
}

func (s *Store) latchHaltBoth(err error) error {
	if err == nil {
		return nil
	}
	if s.clog != nil {
		_ = s.clog.Halt(err)
	}
	return s.latchHalt(err)
}

func (s *Store) recordReadOp(start time.Duration, err error) {
	durUS := (s.clock.MonoNow() - start).Microseconds()
	if durUS < 0 {
		durUS = 0
	}
	b := readDurationBucket(durUS)
	if err != nil {
		s.readErrors.Add(1)
		s.readErrBucketsCum[b].Add(1)
		s.readErrBucketsDelta[b].Add(1)
		return
	}
	s.readOKBucketsCum[b].Add(1)
	s.readOKBucketsDelta[b].Add(1)
}

func (s *Store) recordFlushOp(start time.Duration, err error) {
	durMS := (s.clock.MonoNow() - start).Milliseconds()
	if durMS < 0 {
		durMS = 0
	}
	b := maintDurationBucket(durMS)
	s.flushBucketsCum[b].Add(1)
	s.flushBucketsDelta[b].Add(1)
	if err != nil {
		s.writeErrors.Add(1)
	}
}

func (s *Store) recordDefragOp(start time.Duration, err error) {
	if errors.Is(err, ErrNoEligibleBlock) {
		return
	}
	durMS := (s.clock.MonoNow() - start).Milliseconds()
	if durMS < 0 {
		durMS = 0
	}
	b := maintDurationBucket(durMS)
	s.defragBucketsCum[b].Add(1)
	s.defragBucketsDelta[b].Add(1)
	if err != nil {
		if errors.Is(err, ErrDefragAborted) {
			s.defragAborts.Add(1)
		} else {
			s.defragErrors.Add(1)
		}
	}
}

// DrainOpDurations atomically drains duration histogram buckets since the last call.
func (s *Store) DrainOpDurations() OpDurationBuckets {
	var out OpDurationBuckets
	for i := range out.ReadOK {
		out.ReadOK[i] = s.readOKBucketsDelta[i].Swap(0)
		out.ReadErr[i] = s.readErrBucketsDelta[i].Swap(0)
	}
	for i := range out.Flush {
		out.Flush[i] = s.flushBucketsDelta[i].Swap(0)
		out.Defrag[i] = s.defragBucketsDelta[i].Swap(0)
	}
	return out
}

func (s *Store) checkWritableLocked() error {
	if s.closed {
		return ErrStoreClosed
	}
	if err := s.HaltErr(); err != nil {
		return err
	}
	return nil
}

func (s *Store) checkWritable() error {
	s.mu.RLock()
	err := s.checkWritableLocked()
	s.mu.RUnlock()
	return err
}

func (s *Store) nowSec() uint32 {
	ms := s.clock.NowMS()
	if ms <= 0 {
		return 0
	}
	return uint32(ms / 1000)
}

func isNoSpaceErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, coldlog.ErrNoSpace) || errors.Is(err, syscall.ENOSPC) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no space") ||
		strings.Contains(msg, "disk full") ||
		strings.Contains(msg, "not enough space")
}

func (s *Store) mapColdLogReadErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, coldlog.ErrClosed) {
		return ErrStoreClosed
	}
	if errors.Is(err, coldlog.ErrSegmentNotFound) ||
		errors.Is(err, coldlog.ErrOffsetOutOfRange) ||
		errors.Is(err, coldlog.ErrInstallInProgress) {
		return ErrInvalidColdLoc
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, coldlog.ErrBufferTooLarge) {
		return err
	}
	if errors.Is(err, coldlog.ErrCorruptSegment) || errors.Is(err, coldlog.ErrCorruptRecord) {
		s.latchHaltBoth(err)
		return fmt.Errorf("%w: %w", ErrCorruptData, err)
	}
	if errors.Is(err, coldlog.ErrColdHalted) {
		return s.latchHalt(err)
	}
	// Disk read I/O error (e.g. EIO): latch halt on both cold and coldlog while
	// keeping the underlying sentinel (e.g. syscall.EIO) matchable via errors.Is.
	return s.latchHaltBoth(err)
}

func (s *Store) mapColdLogWriteErr(err error) error {
	if err == nil {
		return nil
	}
	if isNoSpaceErr(err) {
		// Never halt on recoverable ENOSPC so callers can free space and retry live.
		return err
	}
	if errors.Is(err, coldlog.ErrClosed) {
		return ErrStoreClosed
	}
	if errors.Is(err, coldlog.ErrRecordTooLarge) {
		return ErrRunTooLarge
	}
	if errors.Is(err, coldlog.ErrCorruptSegment) || errors.Is(err, coldlog.ErrCorruptRecord) {
		s.latchHaltBoth(err)
		return fmt.Errorf("%w: %w", ErrCorruptData, err)
	}
	if errors.Is(err, coldlog.ErrColdHalted) {
		return s.latchHalt(err)
	}
	return s.latchHaltBoth(err)
}

// --- Off-Lock Pin-Deferred Recycle Reconciliation ---

// reconcileRecycledSegments sweeps any eligible unpinned segments in coldlog
// off-lock and prunes coldRunSegIndex, coldTombSegIndex, and segMeta STRICTLY
// after coldlog.SegmentInfo(segID) reports (_, false) (i.e. post Remove+SyncDir).
func (s *Store) reconcileRecycledSegments() {
	if s.clog == nil || s.Halted() || s.wiped.Load() {
		return
	}
	_, _ = s.clog.RecycleEligible()

	s.mu.RLock()
	if s.closed || len(s.pendingPruneSegs) == 0 {
		s.mu.RUnlock()
		return
	}
	cands := make([]uint64, 0, len(s.pendingPruneSegs))
	for id := range s.pendingPruneSegs {
		cands = append(cands, id)
	}
	s.mu.RUnlock()

	var gone []uint64
	for _, id := range cands {
		if _, exists := s.clog.SegmentInfo(id); !exists {
			gone = append(gone, id)
		}
	}
	if len(gone) == 0 {
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	for _, id := range gone {
		if pp, ok := s.pendingPruneSegs[id]; ok {
			s.pruneSegRunsLocked(id, pp.runIDs)
			s.pruneSegTombstonesLocked(id, pp.tombRunIDs)
			if pp.hasRuns {
				s.runSegRecycleGen++
			}
			delete(s.pendingPruneSegs, id)
		}
		delete(s.segMeta, id)
	}
	s.mu.Unlock()
}

// --- Pinning & Block Metadata Helpers ---

// PinBlock acquires a coldlog read pin on segID so defrag/recycle cannot unlink it.
func (s *Store) PinBlock(segID uint64) error {
	if err := s.beginOp(); err != nil {
		return err
	}
	defer s.endOp()

	s.mu.RLock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.RUnlock()
		return err
	}
	if m, ok := s.segMeta[segID]; ok && m.defragging {
		s.mu.RUnlock()
		return ErrBlockDefragging
	}
	s.mu.RUnlock()

	rp, err := s.clog.AcquireReadPin(segID)
	if err != nil {
		return s.mapColdLogReadErr(err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		rp.Release()
		return ErrStoreClosed
	}
	if m, ok := s.segMeta[segID]; ok && m.defragging {
		s.mu.Unlock()
		rp.Release()
		return ErrBlockDefragging
	}
	s.readPins[segID] = append(s.readPins[segID], rp)
	s.mu.Unlock()
	return nil
}

// UnpinBlock releases one PinBlock pin on segID.
func (s *Store) UnpinBlock(segID uint64) {
	s.mu.Lock()
	list := s.readPins[segID]
	var rp *coldlog.ReadPin
	if len(list) > 0 {
		rp = list[len(list)-1]
		list[len(list)-1] = nil
		list = list[:len(list)-1]
		if len(list) == 0 {
			delete(s.readPins, segID)
		} else {
			s.readPins[segID] = list
		}
	}
	s.mu.Unlock()
	if rp != nil {
		rp.Release()
	}
}

// PinRunBlocks pins the segment of loc plus every referenced DeltaSegment and
// Oversized segment of a Manifest so concurrent defrag/recycle cannot unlink them.
func (s *Store) PinRunBlocks(loc ColdLoc) ([]uint64, error) {
	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	segID, _, _, isMan, _ := DecodeColdLoc(loc)
	if segID == 0 {
		return nil, ErrInvalidColdLoc
	}

	s.mu.RLock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.RUnlock()
		return nil, err
	}
	if m, ok := s.segMeta[segID]; ok && m.defragging {
		s.mu.RUnlock()
		return nil, ErrBlockDefragging
	}
	ids := make([]uint64, 0, 4)
	seen := make(map[uint64]struct{}, 4)
	addID := func(id uint64) error {
		if id == 0 {
			return ErrInvalidColdLoc
		}
		if _, dup := seen[id]; dup {
			return nil
		}
		if m, ok := s.segMeta[id]; ok && m.defragging {
			return ErrBlockDefragging
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
		return nil
	}
	if err := addID(segID); err != nil {
		s.mu.RUnlock()
		return nil, err
	}
	if isMan {
		acct, ok := s.largeRuns[loc]
		if !ok {
			s.mu.RUnlock()
			return nil, ErrInvalidColdLoc
		}
		for _, osid := range acct.OversizedSegs {
			if err := addID(osid); err != nil {
				s.mu.RUnlock()
				return nil, err
			}
		}
		for _, dr := range acct.DeltaRefs {
			if err := addID(dr.SegID); err != nil {
				s.mu.RUnlock()
				return nil, err
			}
		}
	}
	s.mu.RUnlock()

	acquired := make([]*coldlog.ReadPin, 0, len(ids))
	releaseAcquired := func() {
		for _, rp := range acquired {
			rp.Release()
		}
	}
	for _, id := range ids {
		rp, err := s.clog.AcquireReadPin(id)
		if err != nil {
			releaseAcquired()
			return nil, s.mapColdLogReadErr(err)
		}
		acquired = append(acquired, rp)
	}

	// Re-check defragging after acquiring coldlog pins to close the tiny window
	// where DefragNext entered defragging between RUnlock and AcquireReadPin.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		releaseAcquired()
		return nil, ErrStoreClosed
	}
	for _, id := range ids {
		if m, ok := s.segMeta[id]; ok && m.defragging {
			s.mu.Unlock()
			releaseAcquired()
			return nil, ErrBlockDefragging
		}
	}
	for i, id := range ids {
		s.readPins[id] = append(s.readPins[id], acquired[i])
	}
	s.mu.Unlock()
	return ids, nil
}

// UnpinBlocks releases one pin per segment ID in ids.
func (s *Store) UnpinBlocks(ids []uint64) {
	if len(ids) == 0 {
		return
	}
	var toRelease []*coldlog.ReadPin
	s.mu.Lock()
	for _, id := range ids {
		list := s.readPins[id]
		if len(list) == 0 {
			continue
		}
		rp := list[len(list)-1]
		list[len(list)-1] = nil
		list = list[:len(list)-1]
		if len(list) == 0 {
			delete(s.readPins, id)
		} else {
			s.readPins[id] = list
		}
		toRelease = append(toRelease, rp)
	}
	s.mu.Unlock()
	for _, rp := range toRelease {
		rp.Release()
	}
}

// BlockMetaCopy returns a point-in-time snapshot of segment metadata for segID.
func (s *Store) BlockMetaCopy(segID uint64) (BlockMeta, bool) {
	if s.clog == nil {
		return BlockMeta{}, false
	}
	info, ok := s.clog.SegmentInfo(segID)
	if !ok {
		return BlockMeta{}, false
	}
	s.mu.RLock()
	m := s.segMeta[segID]
	var (
		liveBytes  uint64
		createdSec uint32
		defragging bool
		ownerRunID ulid.ULID
		ownerGen   uint32
	)
	if m != nil {
		liveBytes = m.liveBytes
		createdSec = m.createdSec
		defragging = m.defragging
		ownerRunID = m.ownerRunID
		ownerGen = m.ownerGen
	} else if info.CreatedMS > 0 {
		createdSec = uint32(info.CreatedMS / 1000)
	}
	s.mu.RUnlock()

	state := BlockActive
	if info.Flags&coldlog.SegFlagOversizedSingle != 0 || info.StreamKind == StreamKindRunOversized {
		state = BlockJumbo
	} else if defragging {
		state = BlockDefragging
	} else if info.Sealed {
		state = BlockSealed
	}
	lb32 := uint32(min(liveBytes, uint64(math.MaxUint32)))
	return BlockMeta{
		BlockID:     segID,
		State:       state,
		BlockEpoch:  segID,
		LiveBytes:   lb32,
		CreatedSec:  createdSec,
		PinnedCount: uint32(info.ReadPins + info.SnapPins + info.MovePins),
		OwnerRunID:  ownerRunID,
		OwnerGen:    ownerGen,
		DirSynced:   info.Sealed,
	}, true
}

// ActiveBlockID returns the active unsealed StreamKindRunData segment ID (or
// another active non-empty segment ID if RunData has none), or 0 if all
// segments are sealed.
func (s *Store) ActiveBlockID() uint64 {
	if s.clog == nil {
		return 0
	}
	var fallback uint64
	for _, info := range s.clog.ListSegments() {
		if info.Sealed || info.RecordCount == 0 {
			continue
		}
		if info.StreamKind == StreamKindRunData {
			return info.SegmentID
		}
		if fallback == 0 {
			fallback = info.SegmentID
		}
	}
	return fallback
}

// Stats returns a point-in-time snapshot of segment accounting and I/O metrics.
func (s *Store) Stats() StoreStats {
	s.reconcileRecycledSegments()

	var st StoreStats
	if s.clog == nil {
		return st
	}
	now := s.nowSec()
	segs := s.clog.ListSegments()

	s.mu.RLock()
	curRecycleGen := s.runSegRecycleGen
	for _, info := range segs {
		m := s.segMeta[info.SegmentID]
		isOversized := info.Flags&coldlog.SegFlagOversizedSingle != 0 || info.StreamKind == StreamKindRunOversized
		if isOversized {
			st.AllocatedJumboBlocks++
			continue
		}
		var liveBytes uint64
		var createdSec uint32
		if m != nil {
			liveBytes = m.liveBytes
			createdSec = m.createdSec
		} else if info.CreatedMS > 0 {
			createdSec = uint32(info.CreatedMS / 1000)
		}
		if info.Sealed {
			st.AllocatedColdBlocks++
			st.LiveBytes += int64(liveBytes)
			if s.segDefragEligibleLocked(info, m, now, curRecycleGen) {
				st.DefragEligibleBlocks++
				if liveBytes == 0 {
					st.DefragZeroLiveBlocks++
				}
				if segBytes := int64(s.segmentTargetBytes); segBytes > int64(liveBytes) {
					st.DefragEligibleNonliveBytes += segBytes - int64(liveBytes)
				}
				if now >= createdSec {
					st.DefragOldestEligibleSeconds = max(st.DefragOldestEligibleSeconds, int64(now)-int64(createdSec))
				}
			}
		} else {
			if info.RecordCount > 0 || liveBytes > 0 {
				st.AllocatedColdBlocks++
			}
			if info.StreamKind == StreamKindRunData || st.ActiveBlockID == 0 {
				st.ActiveBlockID = info.SegmentID
				st.ActiveBlockLiveBytes = uint32(min(liveBytes, uint64(math.MaxUint32)))
			}
			st.LiveBytes += int64(liveBytes)
		}
	}
	if nonlive := st.AllocatedColdBlocks*int64(s.segmentTargetBytes) - st.LiveBytes; nonlive > 0 {
		st.NonliveBytes = nonlive
	}
	st.DefraggedBlocks = s.defraggedBlocks
	s.mu.RUnlock()

	if s.clogCfg.SharedFDCache != nil {
		st.OpenHandles = s.clogCfg.SharedFDCache.OpenCount()
	}
	if s.io != nil {
		st.BytesRead = s.io.BytesRead()
		st.BytesWritten = s.io.BytesWritten()
		st.PreadCount = s.io.PreadCount()
		st.PwriteCount = s.io.PwriteCount()
	}

	s.haltMu.Lock()
	st.Halted = s.Halted()
	st.HaltErr = s.haltErrStr
	if st.HaltErr == "" && st.Halted && s.clog != nil {
		if ce := s.clog.HaltedErr(); ce != nil {
			st.HaltErr = ce.Error()
		}
	}
	s.haltMu.Unlock()

	st.ReadErrors = s.readErrors.Load()
	st.WriteErrors = s.writeErrors.Load()
	st.DefragErrors = s.defragErrors.Load()
	st.DefragAborts = s.defragAborts.Load()
	st.DefragCopiedBytes = s.defragCopiedBytes.Load()
	for i := range st.ReadDurationBuckets {
		st.ReadDurationBuckets[i] = s.readOKBucketsCum[i].Load()
		st.ReadErrDurationBuckets[i] = s.readErrBucketsCum[i].Load()
	}
	for i := range st.FlushDurationBuckets {
		st.FlushDurationBuckets[i] = s.flushBucketsCum[i].Load()
		st.DefragDurationBuckets[i] = s.defragBucketsCum[i].Load()
	}
	return st
}

// ResourceStats implements sys.ConservationReporter for quiescence checks.
func (s *Store) ResourceStats() sys.ResourceStats {
	st := s.Stats()
	return sys.ResourceStats{
		AllocatedColdBlocks:  st.AllocatedColdBlocks,
		AllocatedJumboBlocks: st.AllocatedJumboBlocks,
	}
}

// --- Internal Accounting Helpers ---

func (s *Store) ensureSegMetaLocked(segID uint64, kind coldlog.StreamKind, oversized bool) *segMetaEntry {
	m, ok := s.segMeta[segID]
	if !ok {
		m = &segMetaEntry{
			segID:      segID,
			streamKind: kind,
			oversized:  oversized,
			createdSec: s.nowSec(),
		}
		s.segMeta[segID] = m
	}
	return m
}

func (s *Store) addLiveBytesLocked(segID uint64, kind coldlog.StreamKind, oversized bool, delta uint64) {
	m := s.ensureSegMetaLocked(segID, kind, oversized)
	m.liveBytes += delta
}

func (s *Store) decLiveBytesLocked(segID uint64, delta uint64) {
	m, ok := s.segMeta[segID]
	if !ok {
		return
	}
	if delta >= m.liveBytes {
		m.liveBytes = 0
	} else {
		m.liveBytes -= delta
	}
	if !m.oversized && m.liveBytes < s.segmentTargetBytes/2 {
		s.kickDefrag()
	}
}

func (s *Store) putLargeRunLocked(loc ColdLoc, acct *largeRunAccounting) {
	if prev, exists := s.largeRuns[loc]; exists {
		s.unindexLargeRunDeltasLocked(loc, prev)
	}
	s.largeRuns[loc] = acct
	s.indexLargeRunDeltasLocked(loc, acct)
}

func (s *Store) deleteLargeRunLocked(loc ColdLoc) {
	if prev, exists := s.largeRuns[loc]; exists {
		s.unindexLargeRunDeltasLocked(loc, prev)
		delete(s.largeRuns, loc)
	}
}

func (s *Store) resetLargeRunsLocked() {
	s.largeRuns = make(map[ColdLoc]*largeRunAccounting)
	s.largeRunsByDelta = make(map[deltaRefKey]map[ColdLoc]*largeRunAccounting)
}

func (s *Store) indexLargeRunDeltasLocked(loc ColdLoc, acct *largeRunAccounting) {
	for _, dr := range acct.DeltaRefs {
		k := deltaRefKey{segID: dr.SegID, offset: dr.Offset}
		bucket := s.largeRunsByDelta[k]
		if bucket == nil {
			bucket = make(map[ColdLoc]*largeRunAccounting, 1)
			s.largeRunsByDelta[k] = bucket
		}
		bucket[loc] = acct
	}
}

func (s *Store) unindexLargeRunDeltasLocked(loc ColdLoc, acct *largeRunAccounting) {
	for _, dr := range acct.DeltaRefs {
		k := deltaRefKey{segID: dr.SegID, offset: dr.Offset}
		if bucket := s.largeRunsByDelta[k]; bucket != nil {
			delete(bucket, loc)
			if len(bucket) == 0 {
				delete(s.largeRunsByDelta, k)
			}
		}
	}
}

func (s *Store) lookupLargeRunByDeltaLocked(runID ulid.ULID, segID uint64, offset uint32) (ColdLoc, uint32, bool) {
	bucket := s.largeRunsByDelta[deltaRefKey{segID: segID, offset: offset}]
	if len(bucket) == 0 {
		return 0, 0, false
	}
	var (
		bestLoc ColdLoc
		bestGen uint32
		found   bool
	)
	for loc, acct := range bucket {
		if acct.RunID != runID {
			continue
		}
		if !found || acct.Generation > bestGen || (acct.Generation == bestGen && loc > bestLoc) {
			bestLoc = loc
			bestGen = acct.Generation
			found = true
		}
	}
	return bestLoc, bestGen, found
}

func (s *Store) recordRunSegLocked(runID ulid.ULID, segID uint64) error {
	return s.runSegIdx.add(runID, segID)
}

func (s *Store) pruneSegRunsLocked(segID uint64, runIDs []ulid.ULID) {
	for _, runID := range runIDs {
		s.runSegIdx.remove(runID, segID)
	}
}

func (s *Store) recordTombstoneBatchLocked(segID uint64, entries []TombstoneEntry) error {
	for _, te := range entries {
		if err := s.tombSegIdx.upsert(te.RunID, segID, te.Generation); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) pruneSegTombstonesLocked(segID uint64, runIDs []ulid.ULID) {
	for _, runID := range runIDs {
		s.tombSegIdx.remove(runID, segID)
	}
}

// HasOnDiskBlocks reports whether any non-recycled segment on disk contains a
// record (RecNormalRun, RecManifest, or RecDeltaSegment) for runID.
func (s *Store) HasOnDiskBlocks(runID ulid.ULID) bool {
	s.mu.RLock()
	has := s.runSegIdx.has(runID)
	s.mu.RUnlock()
	return has
}

// RunBlockRefs returns BlockRefs for all non-recycled segments containing runID.
func (s *Store) RunBlockRefs(runID ulid.ULID) []BlockRef {
	s.mu.RLock()
	ids := s.runSegIdx.segIDs(runID, nil)
	s.mu.RUnlock()
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]BlockRef, 0, len(ids))
	for _, id := range ids {
		out = append(out, BlockRef{BlockID: id, BlockEpoch: id})
	}
	return out
}

// MaxTombstoneGen returns the maximum tombstone generation for runID across
// pending and on-disk non-recycled tombstone segments.
func (s *Store) MaxTombstoneGen(runID ulid.ULID) uint32 {
	s.mu.RLock()
	maxG := s.tombSegIdx.maxGen(runID)
	for _, pt := range s.pendingTombstones {
		if pt.RunID == runID && pt.Generation > maxG {
			maxG = pt.Generation
		}
	}
	s.mu.RUnlock()
	return maxG
}

func (s *Store) deadRecordNeeded(runID ulid.ULID, gen uint32) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, pt := range s.pendingTombstones {
		if pt.RunID == runID {
			return true
		}
	}
	tGen, ok := s.tombSegIdx.maxGenOK(runID)
	return !ok || tGen < gen
}

func (s *Store) hasOtherRunSegsLocked(excludeID uint64) bool {
	for id, m := range s.segMeta {
		if id == excludeID || m.eligibleGC {
			continue
		}
		if m.streamKind == StreamKindRunData || m.streamKind == StreamKindRunDelta {
			return true
		}
	}
	return false
}

func (s *Store) locFromPayloadRef(ref coldlog.PayloadRef, isManifest bool) (ColdLoc, bool, uint64) {
	info, ok := s.clog.SegmentInfo(ref.SegmentID)
	isOversized := ok && (info.Flags&coldlog.SegFlagOversizedSingle != 0)
	alignedBytes := alignUpPage64(uint64(ref.Length))
	if isOversized {
		return EncodeColdLoc(ref.SegmentID, 1, 0, isManifest, true), true, alignedBytes
	}
	pageOff := uint16(ref.Offset / PageSize)
	pageCnt := uint16(alignedBytes / PageSize)
	return EncodeColdLoc(ref.SegmentID, pageOff, pageCnt, isManifest, false), false, alignedBytes
}

func (s *Store) maybeKickRotationLocked(segID uint64, kind coldlog.StreamKind) {
	if kind == StreamKindRunData {
		if s.activeDataSegID != 0 && s.activeDataSegID != segID {
			s.kickDefrag()
		}
		s.activeDataSegID = segID
	}
}

// --- Writes: WriteRun, WriteRunsBatch, WriteBatch, AppendDelta, AppendDeltasBatch ---

// WriteRun persists a ColdRunData (Layout 1 RecNormalRun or Layout 2 RecManifest)
// durably and returns its 64-bit ColdLoc.
func (s *Store) WriteRun(data *ColdRunData) (ColdLoc, error) {
	return s.WriteRunCounted(data, nil)
}

// WriteRunCounted persists data durably and adds synced record bytes to counter.
func (s *Store) WriteRunCounted(data *ColdRunData, counter *atomic.Uint64) (_ ColdLoc, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordFlushOp(start, retErr) }()

	if data == nil {
		return 0, ErrCorruptData
	}
	if err := s.beginOp(); err != nil {
		return 0, err
	}
	defer s.endOp()

	isNormal, err := shouldUseNormalRun(data)
	if err != nil {
		return 0, err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.checkWritable(); err != nil {
		return 0, err
	}

	if isNormal {
		loc, syncedBytes, err := s.writeNormalRunWriteLocked(data)
		if err != nil {
			return 0, err
		}
		if counter != nil {
			counter.Add(syncedBytes)
		}
		return loc, nil
	}

	loc, syncedBytes, err := s.writeManifestRunWriteLocked(data)
	if err != nil {
		return 0, err
	}
	if counter != nil {
		counter.Add(syncedBytes)
	}
	return loc, nil
}

func (s *Store) syncStreamOrRollback(kind coldlog.StreamKind) error {
	if err := s.clog.Sync(kind); err != nil {
		if isNoSpaceErr(err) {
			s.clog.RollbackUnflushed(kind)
		}
		return s.mapColdLogWriteErr(err)
	}
	return nil
}

func (s *Store) writeNormalRunWriteLocked(data *ColdRunData) (ColdLoc, uint64, error) {
	payload, err := encodeNormalRunPayload(data)
	if err != nil {
		return 0, 0, err
	}
	meta36 := encodeRunRecordMeta(data.RunID, data.Generation, data.Summary)
	walSeq := summaryFlushedLSN(data.Summary)
	ref, err := s.clog.AppendPageAligned(StreamKindRunData, walSeq, packRecordFlags(RecNormalRun, 0), meta36[:], payload)
	if err != nil {
		return 0, 0, s.mapColdLogWriteErr(err)
	}
	if err := s.syncStreamOrRollback(StreamKindRunData); err != nil {
		return 0, 0, err
	}
	loc, isOver, alignedBytes := s.locFromPayloadRef(ref, false)
	s.mu.Lock()
	s.addLiveBytesLocked(ref.SegmentID, StreamKindRunData, isOver, alignedBytes)
	if err := s.recordRunSegLocked(data.RunID, ref.SegmentID); err != nil {
		s.mu.Unlock()
		return 0, 0, s.latchHalt(err)
	}
	s.maybeKickRotationLocked(ref.SegmentID, StreamKindRunData)
	s.mu.Unlock()
	return loc, alignedBytes, nil
}

func (s *Store) writeManifestRunWriteLocked(data *ColdRunData) (ColdLoc, uint64, error) {
	var (
		segments          []SegmentEntry
		oversizedSegs     []uint64
		deltaRefs         []deltaSegRef
		stepDir           = make([]StepDirEntry, 0, len(data.Steps))
		needDeltaSync     bool
		totalSyncedBytes  uint64
		eventsSegIdx      = EventsInlineSegIdx
		inlineEvents      []byte
		eventsLen         uint32
		eventsCRC         uint32
		meta36            = encodeRunRecordMeta(data.RunID, data.Generation, data.Summary)
		walSeq            = summaryFlushedLSN(data.Summary)
		deltaFlags        = packRecordFlags(RecDeltaSegment, 0)
	)

	cleanupOrphanOversized := func() {
		for _, osid := range oversizedSegs {
			_, _ = s.clog.MarkEligibleForRecycle(osid)
		}
	}

	writeSegmentPayload := func(payload []byte) (uint8, error) {
		if len(segments) >= MaxSegmentsPerManifest {
			return 0, ErrRunTooLarge
		}
		if len(payload) > s.maxNormalDeltaBytes {
			ref, err := s.clog.AppendPageAligned(StreamKindRunOversized, walSeq, deltaFlags, meta36[:], payload)
			if err != nil {
				return 0, s.mapColdLogWriteErr(err)
			}
			oversizedSegs = append(oversizedSegs, ref.SegmentID)
			totalSyncedBytes += alignUpPage64(uint64(ref.Length))
			idx := uint8(len(segments))
			segments = append(segments, SegmentEntry{
				SegID:         ref.SegmentID,
				Offset:        ref.Offset,
				Length:        uint32(len(payload)),
				PayloadCRC32C: ref.CRC32C,
				Flags:         SegFlagOversized,
			})
			return idx, nil
		}
		ref, err := s.clog.AppendPageAligned(StreamKindRunDelta, walSeq, deltaFlags, meta36[:], payload)
		if err != nil {
			return 0, s.mapColdLogWriteErr(err)
		}
		needDeltaSync = true
		alignedBytes := alignUpPage64(uint64(ref.Length))
		totalSyncedBytes += alignedBytes
		deltaRefs = append(deltaRefs, deltaSegRef{
			SegID:        ref.SegmentID,
			Offset:       ref.Offset,
			Length:       uint32(len(payload)),
			AlignedBytes: alignedBytes,
		})
		idx := uint8(len(segments))
		segments = append(segments, SegmentEntry{
			SegID:         ref.SegmentID,
			Offset:        ref.Offset,
			Length:        uint32(len(payload)),
			PayloadCRC32C: ref.CRC32C,
			Flags:         SegFlagDelta,
		})
		return idx, nil
	}

	// 1. Events: inline if <= InlineEventsThreshold, else dedicated delta/oversized segment.
	if len(data.EventsBytes) <= InlineEventsThreshold {
		inlineEvents = data.EventsBytes
	} else {
		segIdx, err := writeSegmentPayload(data.EventsBytes)
		if err != nil {
			cleanupOrphanOversized()
			return 0, 0, err
		}
		eventsSegIdx = segIdx
		eventsLen = uint32(len(data.EventsBytes))
		eventsCRC = crc32c(data.EventsBytes)
	}

	// 2. Steps: oversized steps (> maxNormalDeltaBytes) get dedicated
	// StreamKindRunOversized segments; sub-4 MiB steps pack into StreamKindRunDelta chunks.
	packLimit := min(s.maxNormalDeltaBytes, maxPackedDeltaChunkBytes)
	var packBuf []byte
	type pendingStep struct {
		entry StepDirEntry
	}
	var packedSteps []pendingStep

	flushPack := func() error {
		if len(packBuf) == 0 {
			return nil
		}
		segIdx, err := writeSegmentPayload(packBuf)
		if err != nil {
			return err
		}
		for _, ps := range packedSteps {
			ps.entry.SegIdx = segIdx
			stepDir = append(stepDir, ps.entry)
		}
		packBuf = packBuf[:0]
		packedSteps = packedSteps[:0]
		return nil
	}

	for _, st := range data.Steps {
		frame, err := encodeStepFrame(st)
		if err != nil {
			cleanupOrphanOversized()
			return 0, 0, err
		}
		if len(frame) > s.maxNormalDeltaBytes {
			if err := flushPack(); err != nil {
				cleanupOrphanOversized()
				return 0, 0, err
			}
			segIdx, err := writeSegmentPayload(frame)
			if err != nil {
				cleanupOrphanOversized()
				return 0, 0, err
			}
			stepDir = append(stepDir, StepDirEntry{
				StepIDHash:  stepIDHash(st.ID),
				SegIdx:      segIdx,
				OffsetInSeg: 0,
				Len:         uint32(len(frame)),
				CRC32C:      crc32c(frame),
				StackIndex:  st.StackIndex,
				Flags:       st.Flags,
			})
			continue
		}
		if len(packBuf) > 0 && len(packBuf)+len(frame) > packLimit {
			if err := flushPack(); err != nil {
				cleanupOrphanOversized()
				return 0, 0, err
			}
		}
		offInSeg := uint32(len(packBuf))
		packBuf = append(packBuf, frame...)
		packedSteps = append(packedSteps, pendingStep{
			entry: StepDirEntry{
				StepIDHash:  stepIDHash(st.ID),
				OffsetInSeg: offInSeg,
				Len:         uint32(len(frame)),
				CRC32C:      crc32c(frame),
				StackIndex:  st.StackIndex,
				Flags:       st.Flags,
			},
		})
	}
	if err := flushPack(); err != nil {
		cleanupOrphanOversized()
		return 0, 0, err
	}

	// Ensure all delta segments are durable BEFORE the Manifest referencing them.
	if needDeltaSync {
		if err := s.syncStreamOrRollback(StreamKindRunDelta); err != nil {
			cleanupOrphanOversized()
			return 0, 0, err
		}
	}

	pm := &parsedManifest{
		RunID:      data.RunID,
		Generation: data.Generation,
		Summary:    data.Summary,
		Header: ManifestHeader{
			EventsSegIdx: eventsSegIdx,
			EventsOff:    0,
			EventsLen:    eventsLen,
			EventsCRC32C: eventsCRC,
		},
		MetaBytes:    data.MetaBytes,
		DeferBytes:   data.DeferBytes,
		StepInBytes:  data.StepInBytes,
		InlineEvents: inlineEvents,
		StackIDs:     data.StackIDs,
		Segments:     segments,
		StepDir:      stepDir,
	}
	manPayload, err := encodeManifestPayload(pm)
	if err != nil {
		cleanupOrphanOversized()
		return 0, 0, err
	}

	manRef, err := s.clog.AppendPageAligned(StreamKindRunData, walSeq, packRecordFlags(RecManifest, 0), meta36[:], manPayload)
	if err != nil {
		cleanupOrphanOversized()
		return 0, 0, s.mapColdLogWriteErr(err)
	}
	manLoc, manIsOver, manAligned := s.locFromPayloadRef(manRef, true)
	if !manIsOver {
		if err := s.syncStreamOrRollback(StreamKindRunData); err != nil {
			cleanupOrphanOversized()
			return 0, 0, err
		}
	}
	totalSyncedBytes += manAligned

	acct := &largeRunAccounting{
		RunID:                data.RunID,
		ManifestLoc:          manLoc,
		ManifestAlignedBytes: manAligned,
		Generation:           data.Generation,
		OversizedSegs:        oversizedSegs,
		DeltaRefs:            deltaRefs,
	}

	s.mu.Lock()
	s.addLiveBytesLocked(manRef.SegmentID, StreamKindRunData, manIsOver, manAligned)
	if err := s.recordRunSegLocked(data.RunID, manRef.SegmentID); err != nil {
		s.mu.Unlock()
		return 0, 0, s.latchHalt(err)
	}
	for _, dr := range deltaRefs {
		s.addLiveBytesLocked(dr.SegID, StreamKindRunDelta, false, dr.AlignedBytes)
		if err := s.recordRunSegLocked(data.RunID, dr.SegID); err != nil {
			s.mu.Unlock()
			return 0, 0, s.latchHalt(err)
		}
	}
	for _, osid := range oversizedSegs {
		m := s.ensureSegMetaLocked(osid, StreamKindRunOversized, true)
		m.ownerRunID = data.RunID
		m.ownerGen = data.Generation
		if info, ok := s.clog.SegmentInfo(osid); ok {
			m.liveBytes = info.FileSize
		}
	}
	s.putLargeRunLocked(manLoc, acct)
	s.maybeKickRotationLocked(manRef.SegmentID, StreamKindRunData)
	s.mu.Unlock()

	return manLoc, totalSyncedBytes, nil
}

// ColdDeltaWrite describes an incremental delta flush onto an existing cold run
// at OldLoc for batched writes via Store.WriteBatch or Store.AppendDeltasBatch.
type ColdDeltaWrite struct {
	OldLoc        ColdLoc
	NewGen        uint32
	UpdatedMeta   []byte
	UpdatedDefers []byte // nil preserves existing DeferBytes
	NewSteps      []ColdStep
	Summary       Summary
}

// BatchWriteOp describes a single operation in Store.WriteBatch: either a new
// full run write (Run != nil) or an incremental delta onto an existing cold run
// (Delta != nil). Exactly one of Run or Delta must be non-nil.
type BatchWriteOp struct {
	Run   *ColdRunData
	Delta *ColdDeltaWrite
}

// WriteBatch persists a mixed sequence of new runs and incremental deltas in
// exact input order, coalescing Layout 1 RecNormalRun writes into 1 MiB chunks
// with a single coldlog.Sync(StreamKindRunData) per chunk.
func (s *Store) WriteBatch(ops []BatchWriteOp) ([]ColdLoc, error) {
	return s.WriteBatchCounted(ops, nil)
}

// WriteBatchCounted adds the byte size of synced records to counter.
func (s *Store) WriteBatchCounted(ops []BatchWriteOp, counter *atomic.Uint64) (_ []ColdLoc, retErr error) {
	if len(ops) == 0 {
		return nil, nil
	}
	start := s.clock.MonoNow()
	defer func() { s.recordFlushOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	locs := make([]ColdLoc, len(ops))

	type preparedOp struct {
		idx         int
		normalRun   *ColdRunData
		manifestRun *ColdRunData
		manifestDlt *ColdDeltaWrite
		oldLoc      ColdLoc
		oldSegID    uint64
		oldAligned  uint64
		invalidLoc  bool
	}

	// Phase 1 (off writeMu): prepare normal runs and read bases for normal-run deltas.
	prepared := make([]preparedOp, len(ops))
	seenOldLocs := make(map[ColdLoc]struct{})
	hadInvalidLoc := false

	for i, op := range ops {
		if (op.Run == nil) == (op.Delta == nil) {
			return locs, ErrCorruptData
		}
		if op.Run != nil {
			isNormal, err := shouldUseNormalRun(op.Run)
			if err != nil {
				return locs, err
			}
			if isNormal {
				prepared[i] = preparedOp{idx: i, normalRun: op.Run}
			} else {
				prepared[i] = preparedOp{idx: i, manifestRun: op.Run}
			}
			continue
		}

		d := op.Delta
		if d.OldLoc.IsZero() {
			prepared[i] = preparedOp{idx: i, invalidLoc: true}
			hadInvalidLoc = true
			continue
		}
		if _, dup := seenOldLocs[d.OldLoc]; dup {
			prepared[i] = preparedOp{idx: i, invalidLoc: true}
			hadInvalidLoc = true
			continue
		}
		seenOldLocs[d.OldLoc] = struct{}{}

		if d.OldLoc.IsManifest() {
			prepared[i] = preparedOp{idx: i, manifestDlt: d, oldLoc: d.OldLoc}
			continue
		}

		// Normal-run delta: read existing run off writeMu and merge in memory.
		oldRun, rErr := s.readNormalRun(context.Background(), d.OldLoc)
		if rErr != nil {
			if errors.Is(rErr, ErrInvalidColdLoc) {
				prepared[i] = preparedOp{idx: i, invalidLoc: true}
				hadInvalidLoc = true
				continue
			}
			return locs, rErr
		}
		merged := mergeNormalRunDelta(oldRun, d.NewGen, d.UpdatedMeta, d.UpdatedDefers, d.NewSteps, d.Summary)
		isNormal, err := shouldUseNormalRun(merged)
		if err != nil {
			return locs, err
		}
		oldSegID, _, oldPCnt, _, oldOver := DecodeColdLoc(d.OldLoc)
		var oldAligned uint64
		if !oldOver {
			oldAligned = uint64(oldPCnt) * PageSize
		} else if info, ok := s.clog.SegmentInfo(oldSegID); ok {
			oldAligned = alignUpPage64(info.ValidEndOff - coldlog.HeaderSize)
		}
		if isNormal {
			prepared[i] = preparedOp{
				idx:        i,
				normalRun:  merged,
				oldLoc:     d.OldLoc,
				oldSegID:   oldSegID,
				oldAligned: oldAligned,
			}
		} else {
			prepared[i] = preparedOp{
				idx:         i,
				manifestRun: merged,
				oldLoc:      d.OldLoc,
				oldSegID:    oldSegID,
				oldAligned:  oldAligned,
			}
		}
	}

	// Phase 2 (under writeMu): coalesce normal-run appends into <= 1 MiB chunks
	// with a single Sync(StreamKindRunData) per chunk.
	type stagedNormal struct {
		opIdx        int
		runID        ulid.ULID
		ref          coldlog.PayloadRef
		loc          ColdLoc
		isOver       bool
		alignedBytes uint64
		oldSegID     uint64
		oldAligned   uint64
	}
	var staged []stagedNormal
	var stagedBytes uint64

	flushStaged := func() error {
		if len(staged) == 0 {
			return nil
		}
		if err := s.syncStreamOrRollback(StreamKindRunData); err != nil {
			// If a mid-chunk segment rotation already sealed an earlier segment
			// durably before the new active segment hit ENOSPC, commit those
			// sealed records so memory and disk stay in exact bijection.
			if isNoSpaceErr(err) {
				var sealedSynced uint64
				s.mu.Lock()
				for _, st := range staged {
					if info, ok := s.clog.SegmentInfo(st.ref.SegmentID); ok && info.Sealed {
						s.addLiveBytesLocked(st.ref.SegmentID, StreamKindRunData, st.isOver, st.alignedBytes)
						if rErr := s.recordRunSegLocked(st.runID, st.ref.SegmentID); rErr != nil {
							s.mu.Unlock()
							return s.latchHalt(rErr)
						}
						if st.oldSegID != 0 && st.oldAligned > 0 {
							s.decLiveBytesLocked(st.oldSegID, st.oldAligned)
						}
						s.maybeKickRotationLocked(st.ref.SegmentID, StreamKindRunData)
						locs[st.opIdx] = st.loc
						sealedSynced += st.alignedBytes
					}
				}
				s.mu.Unlock()
				if counter != nil && sealedSynced > 0 {
					counter.Add(sealedSynced)
				}
			}
			staged = staged[:0]
			stagedBytes = 0
			return err
		}
		var synced uint64
		s.mu.Lock()
		for _, st := range staged {
			s.addLiveBytesLocked(st.ref.SegmentID, StreamKindRunData, st.isOver, st.alignedBytes)
			if err := s.recordRunSegLocked(st.runID, st.ref.SegmentID); err != nil {
				s.mu.Unlock()
				return s.latchHalt(err)
			}
			if st.oldSegID != 0 && st.oldAligned > 0 {
				s.decLiveBytesLocked(st.oldSegID, st.oldAligned)
			}
			s.maybeKickRotationLocked(st.ref.SegmentID, StreamKindRunData)
			locs[st.opIdx] = st.loc
			synced += st.alignedBytes
		}
		s.mu.Unlock()
		if counter != nil {
			counter.Add(synced)
		}
		staged = staged[:0]
		stagedBytes = 0
		return nil
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.checkWritable(); err != nil {
		return locs, err
	}

	for _, p := range prepared {
		if p.invalidLoc {
			continue
		}
		if p.normalRun != nil {
			payload, err := encodeNormalRunPayload(p.normalRun)
			if err != nil {
				if fErr := flushStaged(); fErr != nil {
					return locs, fErr
				}
				return locs, err
			}
			recAligned := alignUpPage64(uint64(RecordHeaderSize + len(payload)))
			if len(staged) > 0 && stagedBytes+recAligned > coldBatchWriteMaxBytes {
				if err := flushStaged(); err != nil {
					return locs, err
				}
			}
			meta36 := encodeRunRecordMeta(p.normalRun.RunID, p.normalRun.Generation, p.normalRun.Summary)
			walSeq := summaryFlushedLSN(p.normalRun.Summary)
			ref, err := s.clog.AppendPageAligned(StreamKindRunData, walSeq, packRecordFlags(RecNormalRun, 0), meta36[:], payload)
			if err != nil {
				if isNoSpaceErr(err) {
					s.clog.RollbackUnflushed(StreamKindRunData)
				}
				return locs, s.mapColdLogWriteErr(err)
			}
			loc, isOver, alignedBytes := s.locFromPayloadRef(ref, false)
			staged = append(staged, stagedNormal{
				opIdx:        p.idx,
				runID:        p.normalRun.RunID,
				ref:          ref,
				loc:          loc,
				isOver:       isOver,
				alignedBytes: alignedBytes,
				oldSegID:     p.oldSegID,
				oldAligned:   p.oldAligned,
			})
			stagedBytes += alignedBytes
			continue
		}

		if err := flushStaged(); err != nil {
			return locs, err
		}

		if p.manifestRun != nil {
			loc, syncedBytes, err := s.writeManifestRunWriteLocked(p.manifestRun)
			if err != nil {
				return locs, err
			}
			if p.oldSegID != 0 && p.oldAligned > 0 {
				s.mu.Lock()
				s.decLiveBytesLocked(p.oldSegID, p.oldAligned)
				s.mu.Unlock()
			}
			locs[p.idx] = loc
			if counter != nil {
				counter.Add(syncedBytes)
			}
			continue
		}

		if p.manifestDlt != nil {
			d := p.manifestDlt
			loc, syncedBytes, err := s.appendManifestDeltaWriteLocked(d.OldLoc, d.NewGen, d.UpdatedMeta, d.UpdatedDefers, d.NewSteps, d.Summary)
			if err != nil {
				if errors.Is(err, ErrInvalidColdLoc) {
					hadInvalidLoc = true
					continue
				}
				return locs, err
			}
			locs[p.idx] = loc
			if counter != nil {
				counter.Add(syncedBytes)
			}
		}
	}

	if err := flushStaged(); err != nil {
		return locs, err
	}
	if hadInvalidLoc {
		return locs, ErrInvalidColdLoc
	}
	return locs, nil
}

// WriteRunsBatch persists a slice of ColdRunData in exact input order.
func (s *Store) WriteRunsBatch(runs []*ColdRunData) ([]ColdLoc, error) {
	if len(runs) == 0 {
		return nil, nil
	}
	ops := make([]BatchWriteOp, len(runs))
	for i, r := range runs {
		ops[i] = BatchWriteOp{Run: r}
	}
	return s.WriteBatch(ops)
}

// AppendDeltasBatch persists a slice of ColdDeltaWrite in exact input order.
func (s *Store) AppendDeltasBatch(deltas []ColdDeltaWrite) ([]ColdLoc, error) {
	if len(deltas) == 0 {
		return nil, nil
	}
	ops := make([]BatchWriteOp, len(deltas))
	for i := range deltas {
		ops[i] = BatchWriteOp{Delta: &deltas[i]}
	}
	return s.WriteBatch(ops)
}

// AppendDelta appends updated metadata/defers/steps onto an existing cold run
// at oldLoc, returning the new ColdLoc.
func (s *Store) AppendDelta(oldLoc ColdLoc, newGen uint32, updatedMeta, updatedDefers []byte, newSteps []ColdStep, summary Summary) (ColdLoc, error) {
	return s.AppendDeltaCounted(oldLoc, newGen, updatedMeta, updatedDefers, newSteps, summary, nil)
}

// AppendDeltaCounted appends a delta and adds synced record bytes to counter.
func (s *Store) AppendDeltaCounted(oldLoc ColdLoc, newGen uint32, updatedMeta, updatedDefers []byte, newSteps []ColdStep, summary Summary, counter *atomic.Uint64) (_ ColdLoc, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordFlushOp(start, retErr) }()

	if oldLoc.IsZero() {
		return 0, ErrInvalidColdLoc
	}
	if err := s.beginOp(); err != nil {
		return 0, err
	}
	defer s.endOp()

	if !oldLoc.IsManifest() {
		oldRun, err := s.readNormalRun(context.Background(), oldLoc)
		if err != nil {
			return 0, err
		}
		merged := mergeNormalRunDelta(oldRun, newGen, updatedMeta, updatedDefers, newSteps, summary)
		isNormal, err := shouldUseNormalRun(merged)
		if err != nil {
			return 0, err
		}

		oldSegID, _, oldPCnt, _, oldOver := DecodeColdLoc(oldLoc)
		var oldAligned uint64
		if !oldOver {
			oldAligned = uint64(oldPCnt) * PageSize
		} else if info, ok := s.clog.SegmentInfo(oldSegID); ok {
			oldAligned = alignUpPage64(info.ValidEndOff - coldlog.HeaderSize)
		}

		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		if err := s.checkWritable(); err != nil {
			return 0, err
		}

		var (
			newLoc      ColdLoc
			syncedBytes uint64
		)
		if isNormal {
			newLoc, syncedBytes, err = s.writeNormalRunWriteLocked(merged)
		} else {
			newLoc, syncedBytes, err = s.writeManifestRunWriteLocked(merged)
		}
		if err != nil {
			return 0, err
		}
		if oldSegID != 0 && oldAligned > 0 {
			s.mu.Lock()
			s.decLiveBytesLocked(oldSegID, oldAligned)
			s.mu.Unlock()
		}
		if counter != nil {
			counter.Add(syncedBytes)
		}
		return newLoc, nil
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.checkWritable(); err != nil {
		return 0, err
	}
	newLoc, syncedBytes, err := s.appendManifestDeltaWriteLocked(oldLoc, newGen, updatedMeta, updatedDefers, newSteps, summary)
	if err != nil {
		return 0, err
	}
	if counter != nil {
		counter.Add(syncedBytes)
	}
	return newLoc, nil
}

func mergeNormalRunDelta(oldRun *ColdRunData, newGen uint32, updatedMeta, updatedDefers []byte, newSteps []ColdStep, summary Summary) *ColdRunData {
	merged := &ColdRunData{
		RunID:       oldRun.RunID,
		Generation:  newGen,
		MetaBytes:   oldRun.MetaBytes,
		DeferBytes:  oldRun.DeferBytes,
		StepInBytes: oldRun.StepInBytes,
		EventsBytes: oldRun.EventsBytes,
		StackIDs:    append([]string(nil), oldRun.StackIDs...),
		Steps:       append([]ColdStep(nil), oldRun.Steps...),
		Summary:     summary,
	}
	if updatedMeta != nil {
		merged.MetaBytes = updatedMeta
	}
	if updatedDefers != nil {
		merged.DeferBytes = updatedDefers
	}
	for _, st := range newSteps {
		merged.Steps = append(merged.Steps, st)
		merged.StackIDs = append(merged.StackIDs, st.ID)
	}
	return merged
}

func (s *Store) appendManifestDeltaWriteLocked(oldLoc ColdLoc, newGen uint32, updatedMeta, updatedDefers []byte, newSteps []ColdStep, summary Summary) (ColdLoc, uint64, error) {
	s.mu.RLock()
	oldAcct, ok := s.largeRuns[oldLoc]
	s.mu.RUnlock()
	if !ok {
		return 0, 0, ErrInvalidColdLoc
	}

	curMan, err := s.readManifest(context.Background(), oldLoc)
	if err != nil {
		return 0, 0, err
	}

	// Compact the Manifest cleanly if appending newSteps would exceed MaxSegmentsPerManifest (255).
	neededNewSegs := 0
	hasSmallStep := false
	for _, st := range newSteps {
		if stepFrameSize(st) > s.maxNormalDeltaBytes {
			neededNewSegs++
		} else {
			hasSmallStep = true
		}
	}
	if hasSmallStep {
		neededNewSegs++
	}
	if len(curMan.Segments)+neededNewSegs > MaxSegmentsPerManifest {
		fullRun, aErr := s.assembleManifestRun(context.Background(), curMan)
		if aErr != nil {
			return 0, 0, aErr
		}
		merged := mergeNormalRunDelta(fullRun, newGen, updatedMeta, updatedDefers, newSteps, summary)
		newLoc, syncedBytes, wErr := s.writeManifestRunWriteLocked(merged)
		if wErr != nil {
			return 0, 0, wErr
		}
		var oldOversized []uint64
		s.mu.Lock()
		if curOld, exists := s.largeRuns[oldLoc]; exists {
			if curOld.relocPeer != 0 {
				if peer, ok := s.largeRuns[curOld.relocPeer]; ok {
					peer.relocPeer = 0
					s.deleteLargeRunLocked(curOld.relocPeer)
					s.decLiveBytesLocked(curOld.relocPeer.SegID(), peer.ManifestAlignedBytes)
				}
				curOld.relocPeer = 0
			}
			s.deleteLargeRunLocked(oldLoc)
			s.decLiveBytesLocked(oldLoc.SegID(), curOld.ManifestAlignedBytes)
			for _, dr := range curOld.DeltaRefs {
				s.decLiveBytesLocked(dr.SegID, dr.AlignedBytes)
			}
			oldOversized = append(oldOversized, curOld.OversizedSegs...)
			if oldLoc.IsOversized() {
				oldOversized = append(oldOversized, oldLoc.SegID())
			}
		}
		s.mu.Unlock()
		for _, osid := range oldOversized {
			deletedNow, mErr := s.clog.MarkEligibleForRecycle(osid)
			if mErr == nil {
				s.mu.Lock()
				if deletedNow {
					delete(s.segMeta, osid)
				} else {
					if m, ok := s.segMeta[osid]; ok {
						m.eligibleGC = true
					}
					s.pendingPruneSegs[osid] = &pendingPruneEntry{}
				}
				s.mu.Unlock()
			}
		}
		return newLoc, syncedBytes, nil
	}

	var (
		newOversized     []uint64
		newDeltaRefs     []deltaSegRef
		segments         = append([]SegmentEntry(nil), curMan.Segments...)
		stepDir          = append([]StepDirEntry(nil), curMan.StepDir...)
		stackIDs         = append([]string(nil), curMan.StackIDs...)
		needDeltaSync    bool
		totalSyncedBytes uint64
		meta36           = encodeRunRecordMeta(curMan.RunID, newGen, summary)
		walSeq           = summaryFlushedLSN(summary)
		deltaFlags       = packRecordFlags(RecDeltaSegment, 0)
	)

	cleanupOrphanOversized := func() {
		for _, osid := range newOversized {
			_, _ = s.clog.MarkEligibleForRecycle(osid)
		}
	}

	writeSeg := func(payload []byte) (uint8, error) {
		if len(segments) >= MaxSegmentsPerManifest {
			return 0, ErrRunTooLarge
		}
		if len(payload) > s.maxNormalDeltaBytes {
			ref, err := s.clog.AppendPageAligned(StreamKindRunOversized, walSeq, deltaFlags, meta36[:], payload)
			if err != nil {
				return 0, s.mapColdLogWriteErr(err)
			}
			newOversized = append(newOversized, ref.SegmentID)
			totalSyncedBytes += alignUpPage64(uint64(ref.Length))
			idx := uint8(len(segments))
			segments = append(segments, SegmentEntry{
				SegID:         ref.SegmentID,
				Offset:        ref.Offset,
				Length:        uint32(len(payload)),
				PayloadCRC32C: ref.CRC32C,
				Flags:         SegFlagOversized,
			})
			return idx, nil
		}
		ref, err := s.clog.AppendPageAligned(StreamKindRunDelta, walSeq, deltaFlags, meta36[:], payload)
		if err != nil {
			return 0, s.mapColdLogWriteErr(err)
		}
		needDeltaSync = true
		alignedBytes := alignUpPage64(uint64(ref.Length))
		totalSyncedBytes += alignedBytes
		newDeltaRefs = append(newDeltaRefs, deltaSegRef{
			SegID:        ref.SegmentID,
			Offset:       ref.Offset,
			Length:       uint32(len(payload)),
			AlignedBytes: alignedBytes,
		})
		idx := uint8(len(segments))
		segments = append(segments, SegmentEntry{
			SegID:         ref.SegmentID,
			Offset:        ref.Offset,
			Length:        uint32(len(payload)),
			PayloadCRC32C: ref.CRC32C,
			Flags:         SegFlagDelta,
		})
		return idx, nil
	}

	packLimit := min(s.maxNormalDeltaBytes, maxPackedDeltaChunkBytes)
	var packBuf []byte
	var packedSteps []StepDirEntry

	flushPack := func() error {
		if len(packBuf) == 0 {
			return nil
		}
		segIdx, err := writeSeg(packBuf)
		if err != nil {
			return err
		}
		for _, e := range packedSteps {
			e.SegIdx = segIdx
			stepDir = append(stepDir, e)
		}
		packBuf = packBuf[:0]
		packedSteps = packedSteps[:0]
		return nil
	}

	for _, st := range newSteps {
		frame, err := encodeStepFrame(st)
		if err != nil {
			cleanupOrphanOversized()
			return 0, 0, err
		}
		stackIDs = append(stackIDs, st.ID)
		if len(frame) > s.maxNormalDeltaBytes {
			if err := flushPack(); err != nil {
				cleanupOrphanOversized()
				return 0, 0, err
			}
			segIdx, err := writeSeg(frame)
			if err != nil {
				cleanupOrphanOversized()
				return 0, 0, err
			}
			stepDir = append(stepDir, StepDirEntry{
				StepIDHash:  stepIDHash(st.ID),
				SegIdx:      segIdx,
				OffsetInSeg: 0,
				Len:         uint32(len(frame)),
				CRC32C:      crc32c(frame),
				StackIndex:  st.StackIndex,
				Flags:       st.Flags,
			})
			continue
		}
		if len(packBuf) > 0 && len(packBuf)+len(frame) > packLimit {
			if err := flushPack(); err != nil {
				cleanupOrphanOversized()
				return 0, 0, err
			}
		}
		offInSeg := uint32(len(packBuf))
		packBuf = append(packBuf, frame...)
		packedSteps = append(packedSteps, StepDirEntry{
			StepIDHash:  stepIDHash(st.ID),
			OffsetInSeg: offInSeg,
			Len:         uint32(len(frame)),
			CRC32C:      crc32c(frame),
			StackIndex:  st.StackIndex,
			Flags:       st.Flags,
		})
	}
	if err := flushPack(); err != nil {
		cleanupOrphanOversized()
		return 0, 0, err
	}

	if needDeltaSync {
		if err := s.syncStreamOrRollback(StreamKindRunDelta); err != nil {
			cleanupOrphanOversized()
			return 0, 0, err
		}
	}

	nextMeta := curMan.MetaBytes
	if updatedMeta != nil {
		nextMeta = updatedMeta
	}
	nextDefers := curMan.DeferBytes
	if updatedDefers != nil {
		nextDefers = updatedDefers
	}
	nextMan := &parsedManifest{
		RunID:        curMan.RunID,
		Generation:   newGen,
		Summary:      summary,
		Header:       curMan.Header,
		MetaBytes:    nextMeta,
		DeferBytes:   nextDefers,
		StepInBytes:  curMan.StepInBytes,
		InlineEvents: curMan.InlineEvents,
		StackIDs:     stackIDs,
		Segments:     segments,
		StepDir:      stepDir,
	}
	manPayload, err := encodeManifestPayload(nextMan)
	if err != nil {
		cleanupOrphanOversized()
		return 0, 0, err
	}

	manRef, err := s.clog.AppendPageAligned(StreamKindRunData, walSeq, packRecordFlags(RecManifest, 0), meta36[:], manPayload)
	if err != nil {
		cleanupOrphanOversized()
		return 0, 0, s.mapColdLogWriteErr(err)
	}
	manLoc, manIsOver, manAligned := s.locFromPayloadRef(manRef, true)
	if !manIsOver {
		if err := s.syncStreamOrRollback(StreamKindRunData); err != nil {
			cleanupOrphanOversized()
			return 0, 0, err
		}
	}
	totalSyncedBytes += manAligned

	s.mu.Lock()
	curOld, stillExists := s.largeRuns[oldLoc]
	if !stillExists {
		curOld = oldAcct
	}
	allOversized := make([]uint64, 0, len(curOld.OversizedSegs)+len(newOversized))
	allOversized = append(allOversized, curOld.OversizedSegs...)
	allOversized = append(allOversized, newOversized...)
	allDeltas := make([]deltaSegRef, 0, len(curOld.DeltaRefs)+len(newDeltaRefs))
	allDeltas = append(allDeltas, curOld.DeltaRefs...)
	allDeltas = append(allDeltas, newDeltaRefs...)

	newAcct := &largeRunAccounting{
		RunID:                curMan.RunID,
		ManifestLoc:          manLoc,
		ManifestAlignedBytes: manAligned,
		Generation:           newGen,
		OversizedSegs:        allOversized,
		DeltaRefs:            allDeltas,
	}

	// Clean up old Manifest entry and any linked relocPeer.
	if curOld.relocPeer != 0 {
		if peer, ok := s.largeRuns[curOld.relocPeer]; ok {
			peer.relocPeer = 0
			s.deleteLargeRunLocked(curOld.relocPeer)
			s.decLiveBytesLocked(curOld.relocPeer.SegID(), peer.ManifestAlignedBytes)
		}
		curOld.relocPeer = 0
	}
	s.deleteLargeRunLocked(oldLoc)
	s.decLiveBytesLocked(oldLoc.SegID(), curOld.ManifestAlignedBytes)

	s.addLiveBytesLocked(manRef.SegmentID, StreamKindRunData, manIsOver, manAligned)
	if err := s.recordRunSegLocked(curMan.RunID, manRef.SegmentID); err != nil {
		s.mu.Unlock()
		return 0, 0, s.latchHalt(err)
	}
	for _, dr := range newDeltaRefs {
		s.addLiveBytesLocked(dr.SegID, StreamKindRunDelta, false, dr.AlignedBytes)
		if err := s.recordRunSegLocked(curMan.RunID, dr.SegID); err != nil {
			s.mu.Unlock()
			return 0, 0, s.latchHalt(err)
		}
	}
	for _, osid := range newOversized {
		m := s.ensureSegMetaLocked(osid, StreamKindRunOversized, true)
		m.ownerRunID = curMan.RunID
		m.ownerGen = newGen
		if info, ok := s.clog.SegmentInfo(osid); ok {
			m.liveBytes = info.FileSize
		}
	}
	s.putLargeRunLocked(manLoc, newAcct)
	s.maybeKickRotationLocked(manRef.SegmentID, StreamKindRunData)
	s.mu.Unlock()

	return manLoc, totalSyncedBytes, nil
}

// RunBytes returns the approximate on-disk aligned byte footprint of loc.
func (s *Store) RunBytes(loc ColdLoc) int64 {
	if loc.IsZero() {
		return 0
	}
	segID, _, pageCnt, isMan, isOver := DecodeColdLoc(loc)
	if !isMan {
		if !isOver {
			return int64(pageCnt) * PageSize
		}
		if info, ok := s.clog.SegmentInfo(segID); ok && info.ValidEndOff > coldlog.HeaderSize {
			return int64(alignUpPage64(info.ValidEndOff - coldlog.HeaderSize))
		}
		return 0
	}
	s.mu.RLock()
	acct := s.largeRuns[loc]
	if acct == nil {
		s.mu.RUnlock()
		if !isOver {
			return int64(pageCnt) * PageSize
		}
		return 0
	}
	total := int64(acct.ManifestAlignedBytes)
	for _, dr := range acct.DeltaRefs {
		total += int64(dr.AlignedBytes)
	}
	overIDs := append([]uint64(nil), acct.OversizedSegs...)
	s.mu.RUnlock()
	for _, osid := range overIDs {
		if info, ok := s.clog.SegmentInfo(osid); ok {
			total += int64(info.FileSize)
		}
	}
	return total
}

// --- Lock-Free Cold Readers (Zero RunColdWrite / RunColdMeta Locks) ---

func decodeColdLogHdrPrefix(raw []byte) (magic, recLen, metaLen, flags uint32, walSeq uint64, payloadCRC, recCRC uint32) {
	magic = binary.LittleEndian.Uint32(raw[0:4])
	recLen = binary.LittleEndian.Uint32(raw[4:8])
	metaLen = binary.LittleEndian.Uint32(raw[8:12])
	flags = binary.LittleEndian.Uint32(raw[12:16])
	walSeq = binary.LittleEndian.Uint64(raw[16:24])
	payloadCRC = binary.LittleEndian.Uint32(raw[24:28])
	recCRC = binary.LittleEndian.Uint32(raw[28:32])
	return
}

// ReadMetadata reads ONLY the run metadata via strictly 1 x 4 KiB Pread (for
// metadata fitting in Page 0), acquiring zero RunColdWrite/RunColdMeta locks.
func (s *Store) ReadMetadata(loc ColdLoc) (*ColdMeta, error) {
	return s.ReadMetadataContext(context.Background(), loc)
}

// ReadMetadataContext is like ReadMetadata with context propagation (including
// coldlog.WithRangeReadCounter for exact Pread accounting).
func (s *Store) ReadMetadataContext(ctx context.Context, loc ColdLoc) (_ *ColdMeta, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	segID, pageOff, pageCnt, isMan, isOver := DecodeColdLoc(loc)
	if segID == 0 || pageOff == 0 {
		return nil, ErrInvalidColdLoc
	}
	if !isOver && (pageCnt == 0 || int(pageOff)+int(pageCnt) > BlockPages) {
		return nil, ErrInvalidColdLoc
	}
	if isOver && (pageOff != 1 || pageCnt != 0) {
		return nil, ErrInvalidColdLoc
	}

	recOff := uint64(pageOff) * PageSize
	var pageBuf [PageSize]byte
	view, _, err := s.clog.ReadRangeInto(ctx, segID, recOff, PageSize, pageBuf[:])
	if errors.Is(err, coldlog.ErrOffsetOutOfRange) {
		// Last record in segment can have unpadded validEndOff < recOff + PageSize.
		// Query in-memory SegmentInfo and issue ONE exact-bounded Pread.
		info, ok := s.clog.SegmentInfo(segID)
		if !ok {
			return nil, ErrInvalidColdLoc
		}
		if info.ValidEndOff <= recOff {
			return nil, ErrInvalidColdLoc
		}
		avail := min(uint64(PageSize), info.ValidEndOff-recOff)
		if avail < uint64(RecordHeaderSize) {
			s.latchHaltBoth(ErrCorruptData)
			return nil, ErrCorruptData
		}
		view, _, err = s.clog.ReadRangeInto(ctx, segID, recOff, avail, pageBuf[:])
	}
	if err != nil {
		return nil, s.mapColdLogReadErr(err)
	}
	if len(view) < RecordHeaderSize {
		s.latchHaltBoth(ErrCorruptData)
		return nil, ErrCorruptData
	}

	magic, recLen, metaLen, flags, _, _, _ := decodeColdLogHdrPrefix(view[:coldlog.RecordHeaderSize])
	if magic != coldlog.RecordMagic || metaLen != RunRecordMetaSize || recLen < RecordHeaderSize {
		s.latchHaltBoth(ErrCorruptData)
		return nil, ErrCorruptData
	}
	rt, _ := unpackRecordFlags(flags)
	wantRT := RecNormalRun
	if isMan {
		wantRT = RecManifest
	}
	if rt != wantRT {
		s.latchHaltBoth(ErrCorruptData)
		return nil, ErrCorruptData
	}
	if !isOver && pagesForBytes(int(recLen)) != pageCnt {
		s.latchHaltBoth(ErrCorruptData)
		return nil, ErrCorruptData
	}

	runID, gen, _, err := decodeRunRecordMeta(view[coldlog.RecordHeaderSize:RecordHeaderSize])
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}

	payloadView := view[RecordHeaderSize:]
	var (
		hdrSize   int
		mLen      uint32
		mCRC      uint32
		stepCount uint32
	)
	if !isMan {
		nh, decErr := decodeNeedleHeader(payloadView)
		if decErr != nil {
			s.latchHaltBoth(decErr)
			return nil, decErr
		}
		hdrSize = NeedleHeaderSize
		mLen = nh.MetaLen
		mCRC = nh.MetaCRC32C
		stepCount = nh.StepCount
	} else {
		mh, decErr := decodeManifestHeader(payloadView)
		if decErr != nil {
			s.latchHaltBoth(decErr)
			return nil, decErr
		}
		hdrSize = ManifestHeaderSize
		mLen = mh.MetaLen
		mCRC = mh.MetaCRC32C
		stepCount = mh.StepCount
	}

	needTotal := uint64(RecordHeaderSize+hdrSize) + uint64(mLen)
	if needTotal > uint64(recLen) {
		s.latchHaltBoth(ErrCorruptData)
		return nil, ErrCorruptData
	}

	if needTotal <= uint64(len(view)) {
		hdrBytes := payloadView[:hdrSize]
		metaBytes := payloadView[hdrSize : hdrSize+int(mLen)]
		if !verifyNeedleMetaCRC(hdrBytes, metaBytes, mCRC) {
			s.latchHaltBoth(ErrCorruptData)
			return nil, ErrCorruptData
		}
		return &ColdMeta{
			RunID:      runID,
			Generation: gen,
			MetaBytes:  cloneBytes(metaBytes),
			StepCount:  stepCount,
			IsManifest: isMan,
		}, nil
	}

	// Rare multi-page metadata (> ~3.9 KiB): read exact needed range via bounded chunks.
	full, err := s.readSegmentRangeChunked(ctx, 0, segID, recOff, needTotal)
	if err != nil {
		return nil, err
	}
	hdrBytes := full[RecordHeaderSize : RecordHeaderSize+hdrSize]
	metaBytes := full[RecordHeaderSize+hdrSize : RecordHeaderSize+hdrSize+int(mLen)]
	if !verifyNeedleMetaCRC(hdrBytes, metaBytes, mCRC) {
		s.latchHaltBoth(ErrCorruptData)
		return nil, ErrCorruptData
	}
	return &ColdMeta{
		RunID:      runID,
		Generation: gen,
		MetaBytes:  cloneBytes(metaBytes),
		StepCount:  stepCount,
		IsManifest: isMan,
	}, nil
}

// ReadMetadataBatch reads metadata for every ColdLoc in locs.
func (s *Store) ReadMetadataBatch(locs []ColdLoc) ([]*ColdMeta, error) {
	if len(locs) == 0 {
		return nil, nil
	}
	out := make([]*ColdMeta, len(locs))
	for i, loc := range locs {
		m, err := s.ReadMetadata(loc)
		if err != nil {
			return nil, err
		}
		out[i] = m
	}
	return out, nil
}

func (s *Store) readRecordVerified(ctx context.Context, tenantID uint64, loc ColdLoc) (coldlog.Record, error) {
	segID, pageOff, pageCnt, isMan, isOver := DecodeColdLoc(loc)
	if segID == 0 || pageOff == 0 {
		return coldlog.Record{}, ErrInvalidColdLoc
	}
	recOff := uint32(pageOff) * PageSize

	if isOver {
		if pageOff != 1 || pageCnt != 0 {
			return coldlog.Record{}, ErrInvalidColdLoc
		}
		rec, err := s.clog.ReadRecordAtOffset(ctx, tenantID, segID, coldlog.HeaderSize)
		if err != nil {
			return coldlog.Record{}, s.mapColdLogReadErr(err)
		}
		rt, _ := unpackRecordFlags(rec.Flags)
		wantRT := RecNormalRun
		if isMan {
			wantRT = RecManifest
		}
		if rt != wantRT || len(rec.Meta) != RunRecordMetaSize {
			s.latchHaltBoth(ErrCorruptData)
			return coldlog.Record{}, ErrCorruptData
		}
		return rec, nil
	}

	if pageCnt == 0 || int(pageOff)+int(pageCnt) > BlockPages {
		return coldlog.Record{}, ErrInvalidColdLoc
	}

	// Single-Pread fast path for normal records fitting inside one ReadBufferPool lease.
	if info, ok := s.clog.SegmentInfo(segID); ok && info.ValidEndOff > uint64(recOff) {
		span := min(uint64(pageCnt)*PageSize, info.ValidEndOff-uint64(recOff))
		maxLease := s.clog.MaxReadLeaseBytes()
		if span >= RecordHeaderSize && (maxLease == 0 || int64(alignUpPage64(span)) <= maxLease) {
			rl, err := s.clog.ReadRangeLease(ctx, tenantID, segID, uint64(recOff), span)
			if err != nil {
				return coldlog.Record{}, s.mapColdLogReadErr(err)
			}
			defer rl.Release()
			raw := rl.Bytes()
			if len(raw) < RecordHeaderSize {
				s.latchHaltBoth(ErrCorruptData)
				return coldlog.Record{}, ErrCorruptData
			}
			_, recLen, _, _, _, _, _ := decodeColdLogHdrPrefix(raw[:coldlog.RecordHeaderSize])
			if recLen < RecordHeaderSize || uint64(recLen) > uint64(len(raw)) {
				s.latchHaltBoth(ErrCorruptData)
				return coldlog.Record{}, ErrCorruptData
			}
			metaView, payloadView, walSeq, flags, payloadCRC, verr := coldlog.VerifyRecordView(raw[:recLen], segID, recOff)
			if verr != nil {
				s.latchHaltBoth(verr)
				return coldlog.Record{}, fmt.Errorf("%w: %w", ErrCorruptData, verr)
			}
			rt, _ := unpackRecordFlags(flags)
			wantRT := RecNormalRun
			if isMan {
				wantRT = RecManifest
			}
			if rt != wantRT || len(metaView) != RunRecordMetaSize {
				s.latchHaltBoth(ErrCorruptData)
				return coldlog.Record{}, ErrCorruptData
			}
			return coldlog.Record{
				Ref: coldlog.PayloadRef{
					SegmentID: segID,
					Offset:    recOff,
					Length:    recLen,
					CRC32C:    payloadCRC,
				},
				WALSeq:  walSeq,
				Flags:   flags,
				Meta:    cloneBytes(metaView),
				Payload: cloneBytes(payloadView),
			}, nil
		}
	}

	rec, err := s.clog.ReadRecordAtOffset(ctx, tenantID, segID, recOff)
	if err != nil {
		return coldlog.Record{}, s.mapColdLogReadErr(err)
	}
	rt, _ := unpackRecordFlags(rec.Flags)
	wantRT := RecNormalRun
	if isMan {
		wantRT = RecManifest
	}
	if rt != wantRT || len(rec.Meta) != RunRecordMetaSize {
		s.latchHaltBoth(ErrCorruptData)
		return coldlog.Record{}, ErrCorruptData
	}
	return rec, nil
}

func (s *Store) readNormalRun(ctx context.Context, loc ColdLoc) (*ColdRunData, error) {
	rec, err := s.readRecordVerified(ctx, 0, loc)
	if err != nil {
		return nil, err
	}
	runID, gen, sum, err := decodeRunRecordMeta(rec.Meta)
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}
	run, err := decodeNormalRunPayload(runID, gen, rec.Payload)
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}
	run.Summary = sum
	return run, nil
}

func (s *Store) readManifest(ctx context.Context, loc ColdLoc) (*parsedManifest, error) {
	rec, err := s.readRecordVerified(ctx, 0, loc)
	if err != nil {
		return nil, err
	}
	runID, gen, sum, err := decodeRunRecordMeta(rec.Meta)
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}
	m, err := decodeManifestPayload(runID, gen, rec.Payload)
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}
	m.Summary = sum
	return m, nil
}

// readSegmentRangeChunked reads [offset, offset+length) from segID using
// bounded page-aligned ReadRangeLease chunks so requests larger than the
// ReadBufferPool single-lease cap (e.g. 6–16 MiB steps under a 4 MiB tenant cap)
// never fail with ErrBufferTooLarge and hold at most one lease at a time.
func (s *Store) readSegmentRangeChunked(ctx context.Context, tenantID uint64, segID, offset, length uint64) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	maxLease := s.clog.MaxReadLeaseBytes()
	alignedOff := alignDownPage64(offset)
	alignedEnd := alignUpPage64(offset + length)
	alignedLen := alignedEnd - alignedOff

	if maxLease == 0 || int64(alignedLen) <= maxLease {
		rl, err := s.clog.ReadRangeLease(ctx, tenantID, segID, offset, length)
		if err != nil {
			return nil, s.mapColdLogReadErr(err)
		}
		out := cloneBytes(rl.Bytes())
		rl.Release()
		return out, nil
	}

	// Stream in chunks of at most maxLease bytes aligned to PageSize.
	chunkStep := uint64(maxLease) &^ uint64(PageSize-1)
	if chunkStep < PageSize {
		chunkStep = PageSize
	}
	out := make([]byte, length)
	var written uint64
	for cur := offset; written < length; {
		pageStart := alignDownPage64(cur)
		maxEnd := pageStart + chunkStep
		wantEnd := min(offset+length, maxEnd)
		wantLen := wantEnd - cur
		rl, err := s.clog.ReadRangeLease(ctx, tenantID, segID, cur, wantLen)
		if err != nil {
			return nil, s.mapColdLogReadErr(err)
		}
		copy(out[written:written+wantLen], rl.Bytes())
		rl.Release()
		written += wantLen
		cur = wantEnd
	}
	return out, nil
}

func (s *Store) readManifestSegSlice(ctx context.Context, tenantID uint64, seg SegmentEntry, offInSeg, length uint32) ([]byte, error) {
	if seg.SegID == 0 || uint64(seg.Offset) < coldlog.HeaderSize || uint64(offInSeg)+uint64(length) > uint64(seg.Length) {
		s.latchHaltBoth(ErrCorruptData)
		return nil, ErrCorruptData
	}
	fileOff := uint64(seg.Offset) + uint64(RecordHeaderSize) + uint64(offInSeg)
	return s.readSegmentRangeChunked(ctx, tenantID, seg.SegID, fileOff, uint64(length))
}

// ReadRun loads and CRC-verifies a full ColdRunData (NormalRun or Manifest + segments).
func (s *Store) ReadRun(loc ColdLoc) (_ *ColdRunData, retErr error) {
	return s.ReadRunContext(context.Background(), loc)
}

// ReadRunContext is like ReadRun with context propagation.
func (s *Store) ReadRunContext(ctx context.Context, loc ColdLoc) (_ *ColdRunData, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if !loc.IsManifest() {
		return s.readNormalRun(ctx, loc)
	}

	m, err := s.readManifest(ctx, loc)
	if err != nil {
		return nil, err
	}
	return s.assembleManifestRun(ctx, m)
}

func (s *Store) assembleManifestRun(ctx context.Context, m *parsedManifest) (*ColdRunData, error) {
	var events []byte
	if m.Header.EventsSegIdx == EventsInlineSegIdx {
		events = m.InlineEvents
	} else if m.Header.EventsLen > 0 {
		if int(m.Header.EventsSegIdx) >= len(m.Segments) {
			s.latchHaltBoth(ErrCorruptData)
			return nil, ErrCorruptData
		}
		seg := m.Segments[m.Header.EventsSegIdx]
		raw, err := s.readManifestSegSlice(ctx, 0, seg, m.Header.EventsOff, m.Header.EventsLen)
		if err != nil {
			return nil, err
		}
		if crc32c(raw) != m.Header.EventsCRC32C {
			s.latchHaltBoth(ErrCorruptData)
			return nil, ErrCorruptData
		}
		events = raw
	}

	// Read each referenced segment payload once for step extraction (bounded streaming for oversized).
	segPayloads := make(map[uint8][]byte)
	for _, e := range m.StepDir {
		if _, loaded := segPayloads[e.SegIdx]; loaded {
			continue
		}
		if int(e.SegIdx) >= len(m.Segments) {
			s.latchHaltBoth(ErrCorruptData)
			return nil, ErrCorruptData
		}
		seg := m.Segments[e.SegIdx]
		var (
			payload []byte
			err     error
		)
		if seg.Flags&SegFlagOversized != 0 {
			rec, rErr := s.clog.ReadRecordAtOffset(ctx, 0, seg.SegID, seg.Offset)
			if rErr != nil {
				return nil, s.mapColdLogReadErr(rErr)
			}
			if rec.Ref.CRC32C != seg.PayloadCRC32C || uint32(len(rec.Payload)) != seg.Length {
				s.latchHaltBoth(ErrCorruptData)
				return nil, ErrCorruptData
			}
			payload = rec.Payload
		} else {
			ref := coldlog.PayloadRef{
				SegmentID: seg.SegID,
				Offset:    seg.Offset,
				Length:    uint32(RecordHeaderSize) + seg.Length,
				CRC32C:    seg.PayloadCRC32C,
			}
			payload, err = s.clog.ReadPayload(ctx, 0, ref)
			if err != nil {
				return nil, s.mapColdLogReadErr(err)
			}
		}
		segPayloads[e.SegIdx] = payload
	}

	steps := make([]ColdStep, 0, len(m.StepDir))
	for _, e := range m.StepDir {
		payload := segPayloads[e.SegIdx]
		startOff, endOff, err := checkSliceRange(len(payload), e.OffsetInSeg, e.Len)
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		frame := payload[startOff:endOff]
		if crc32c(frame) != e.CRC32C {
			s.latchHaltBoth(ErrCorruptData)
			return nil, ErrCorruptData
		}
		id, data, err := decodeStepFrame(frame)
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		steps = append(steps, ColdStep{
			ID:         id,
			Data:       data,
			StackIndex: e.StackIndex,
			Flags:      e.Flags,
		})
	}
	sort.Slice(steps, func(i, j int) bool {
		if steps[i].StackIndex != steps[j].StackIndex {
			return steps[i].StackIndex < steps[j].StackIndex
		}
		return steps[i].ID < steps[j].ID
	})

	return &ColdRunData{
		RunID:       m.RunID,
		Generation:  m.Generation,
		MetaBytes:   m.MetaBytes,
		DeferBytes:  m.DeferBytes,
		StepInBytes: m.StepInBytes,
		EventsBytes: events,
		StackIDs:    m.StackIDs,
		Steps:       steps,
		Summary:     m.Summary,
	}, nil
}

// ReadStepsWithIDs selectively reads only the requested stepIDs using targeted
// ReadRangeInto / ReadRangeLease (or bounded chunked streaming for oversized
// steps exceeding ReadBufferPool's lease cap), acquiring zero RunCold* locks.
func (s *Store) ReadStepsWithIDs(loc ColdLoc, stepIDs []string) ([]ColdStep, error) {
	return s.ReadStepsWithIDsContext(context.Background(), loc, stepIDs)
}

// ReadStepsWithIDsContext is like ReadStepsWithIDs with context propagation.
func (s *Store) ReadStepsWithIDsContext(ctx context.Context, loc ColdLoc, stepIDs []string) (_ []ColdStep, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if len(stepIDs) == 0 {
		return nil, nil
	}
	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	wantSet := make(map[string]struct{}, len(stepIDs))
	uniqueHashes := make([]uint64, 0, len(stepIDs))
	seenHash := make(map[uint64]struct{}, len(stepIDs))
	for _, id := range stepIDs {
		if _, dup := wantSet[id]; dup {
			continue
		}
		wantSet[id] = struct{}{}
		h := stepIDHash(id)
		if _, hdup := seenHash[h]; !hdup {
			seenHash[h] = struct{}{}
			uniqueHashes = append(uniqueHashes, h)
		}
	}

	if !loc.IsManifest() {
		rec, err := s.readRecordVerified(ctx, 0, loc)
		if err != nil {
			return nil, err
		}
		payload := rec.Payload
		nh, err := decodeNeedleHeader(payload)
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		dirS, dirE, err := checkSliceRange(len(payload), nh.StepDirOff, nh.StepDirLen)
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		spS, spE, err := checkSliceRange(len(payload), nh.StepsOff, nh.StepsLen)
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		if uint64(nh.StepCount)*StepDirEntrySize != uint64(dirE-dirS) {
			s.latchHaltBoth(ErrCorruptData)
			return nil, ErrCorruptData
		}
		stepDir := make([]StepDirEntry, int(nh.StepCount))
		for i := range stepDir {
			stepDir[i] = decodeStepDirEntry(payload[dirS+i*StepDirEntrySize:])
		}
		stepsRegion := payload[spS:spE]
		var out []ColdStep
		for _, h := range uniqueHashes {
			for _, e := range lookupStepDirByHash(stepDir, h) {
				sStart, sEnd, err := checkSliceRange(len(stepsRegion), e.OffsetInSeg, e.Len)
				if err != nil {
					s.latchHaltBoth(err)
					return nil, err
				}
				frame := stepsRegion[sStart:sEnd]
				if crc32c(frame) != e.CRC32C {
					s.latchHaltBoth(ErrCorruptData)
					return nil, ErrCorruptData
				}
				id, data, err := decodeStepFrame(frame)
				if err != nil {
					s.latchHaltBoth(err)
					return nil, err
				}
				if _, match := wantSet[id]; match {
					out = append(out, ColdStep{
						ID:         id,
						Data:       data,
						StackIndex: e.StackIndex,
						Flags:      e.Flags,
					})
				}
			}
		}
		return out, nil
	}

	m, err := s.readManifest(ctx, loc)
	if err != nil {
		return nil, err
	}

	var matched []StepDirEntry
	for _, h := range uniqueHashes {
		matched = append(matched, lookupStepDirByHash(m.StepDir, h)...)
	}
	if len(matched) == 0 {
		return nil, nil
	}

	// Group matched entries by SegIdx and sort by OffsetInSeg so nearby steps in
	// the same delta segment coalesce into a single ReadRangeLease.
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].SegIdx != matched[j].SegIdx {
			return matched[i].SegIdx < matched[j].SegIdx
		}
		return matched[i].OffsetInSeg < matched[j].OffsetInSeg
	})

	const coalesceMaxGap uint64 = 16 << 10
	maxCoalesceSpan := uint64(1 << 20)
	if ml := s.clog.MaxReadLeaseBytes(); ml > 0 && uint64(ml) < maxCoalesceSpan {
		maxCoalesceSpan = uint64(ml)
	}

	var out []ColdStep
	for i := 0; i < len(matched); {
		segIdx := matched[i].SegIdx
		if int(segIdx) >= len(m.Segments) {
			s.latchHaltBoth(ErrCorruptData)
			return nil, ErrCorruptData
		}
		seg := m.Segments[segIdx]

		// Oversized or > maxCoalesceSpan single step: stream via bounded readManifestSegSlice.
		firstLen := uint64(matched[i].Len)
		if seg.Flags&SegFlagOversized != 0 || firstLen > maxCoalesceSpan {
			e := matched[i]
			frame, err := s.readManifestSegSlice(ctx, 0, seg, e.OffsetInSeg, e.Len)
			if err != nil {
				return nil, err
			}
			if crc32c(frame) != e.CRC32C {
				s.latchHaltBoth(ErrCorruptData)
				return nil, ErrCorruptData
			}
			id, data, err := decodeStepFrame(frame)
			if err != nil {
				s.latchHaltBoth(err)
				return nil, err
			}
			if _, match := wantSet[id]; match {
				out = append(out, ColdStep{
					ID:         id,
					Data:       data,
					StackIndex: e.StackIndex,
					Flags:      e.Flags,
				})
			}
			i++
			continue
		}

		// Coalesce adjacent steps in the same delta segment into one ReadRangeLease.
		spanStart := uint64(matched[i].OffsetInSeg)
		spanEnd := spanStart + firstLen
		j := i + 1
		for j < len(matched) && matched[j].SegIdx == segIdx {
			nextStart := uint64(matched[j].OffsetInSeg)
			nextEnd := nextStart + uint64(matched[j].Len)
			if nextStart > spanEnd+coalesceMaxGap {
				break
			}
			candEnd := max(spanEnd, nextEnd)
			fileStart := uint64(seg.Offset) + uint64(RecordHeaderSize) + spanStart
			fileEnd := uint64(seg.Offset) + uint64(RecordHeaderSize) + candEnd
			if alignUpPage64(fileEnd)-alignDownPage64(fileStart) > maxCoalesceSpan {
				break
			}
			spanEnd = candEnd
			j++
		}

		if spanEnd > uint64(seg.Length) {
			s.latchHaltBoth(ErrCorruptData)
			return nil, ErrCorruptData
		}
		fileOff := uint64(seg.Offset) + uint64(RecordHeaderSize) + spanStart
		rl, err := s.clog.ReadRangeLease(ctx, 0, seg.SegID, fileOff, spanEnd-spanStart)
		if err != nil {
			return nil, s.mapColdLogReadErr(err)
		}
		raw := rl.Bytes()
		for k := i; k < j; k++ {
			e := matched[k]
			relS := uint64(e.OffsetInSeg) - spanStart
			relE := relS + uint64(e.Len)
			if relE > uint64(len(raw)) {
				rl.Release()
				s.latchHaltBoth(ErrCorruptData)
				return nil, ErrCorruptData
			}
			frame := raw[relS:relE]
			if crc32c(frame) != e.CRC32C {
				rl.Release()
				s.latchHaltBoth(ErrCorruptData)
				return nil, ErrCorruptData
			}
			id, data, err := decodeStepFrame(frame)
			if err != nil {
				rl.Release()
				s.latchHaltBoth(err)
				return nil, err
			}
			if _, match := wantSet[id]; match {
				out = append(out, ColdStep{
					ID:         id,
					Data:       data,
					StackIndex: e.StackIndex,
					Flags:      e.Flags,
				})
			}
		}
		rl.Release()
		i = j
	}
	return out, nil
}

// ReadDefers reads only DeferBytes from loc.
func (s *Store) ReadDefers(loc ColdLoc) (_ []byte, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	rec, err := s.readRecordVerified(context.Background(), 0, loc)
	if err != nil {
		return nil, err
	}
	if !loc.IsManifest() {
		nh, err := decodeNeedleHeader(rec.Payload)
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		sOff, eOff, err := checkSliceRange(len(rec.Payload), nh.DeferOff, nh.DeferLen)
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		return cloneBytes(rec.Payload[sOff:eOff]), nil
	}
	mh, err := decodeManifestHeader(rec.Payload)
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}
	sOff, eOff, err := checkSliceRange(len(rec.Payload), mh.DeferOff, mh.DeferLen)
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}
	return cloneBytes(rec.Payload[sOff:eOff]), nil
}

// ReadStack reads only StackIDs from loc.
func (s *Store) ReadStack(loc ColdLoc) (_ []string, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	rec, err := s.readRecordVerified(context.Background(), 0, loc)
	if err != nil {
		return nil, err
	}
	if !loc.IsManifest() {
		nh, err := decodeNeedleHeader(rec.Payload)
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		sOff, eOff, err := checkSliceRange(len(rec.Payload), nh.StackOff, nh.StackLen)
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		ids, err := decodeStackIDs(rec.Payload[sOff:eOff])
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		return ids, nil
	}
	mh, err := decodeManifestHeader(rec.Payload)
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}
	sOff, eOff, err := checkSliceRange(len(rec.Payload), mh.StackOff, mh.StackLen)
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}
	ids, err := decodeStackIDs(rec.Payload[sOff:eOff])
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}
	return ids, nil
}

// ReadStepInputs reads only StepInBytes from loc.
func (s *Store) ReadStepInputs(loc ColdLoc) (_ []byte, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	rec, err := s.readRecordVerified(context.Background(), 0, loc)
	if err != nil {
		return nil, err
	}
	if !loc.IsManifest() {
		nh, err := decodeNeedleHeader(rec.Payload)
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		sOff, eOff, err := checkSliceRange(len(rec.Payload), nh.StepInOff, nh.StepInLen)
		if err != nil {
			s.latchHaltBoth(err)
			return nil, err
		}
		return cloneBytes(rec.Payload[sOff:eOff]), nil
	}
	mh, err := decodeManifestHeader(rec.Payload)
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}
	sOff, eOff, err := checkSliceRange(len(rec.Payload), mh.StepInOff, mh.StepInLen)
	if err != nil {
		s.latchHaltBoth(err)
		return nil, err
	}
	return cloneBytes(rec.Payload[sOff:eOff]), nil
}

// --- Delete, Tombstone Persistence, Seal, and Oversized Recycle ---

// DeleteRun queues a cold tombstone for (runID, gen) at loc without a WAL LSN fence.
func (s *Store) DeleteRun(runID ulid.ULID, gen uint32, loc ColdLoc) ([]BlockRef, []TombstoneEntry, error) {
	return s.DeleteRunWithLSN(runID, gen, loc, 0)
}

// DeleteRunWithLSN decrements LiveBytes on loc's segment(s), queues any owned
// oversized segments for post-tombstone zero-copy recycling, and buffers a
// TombstoneEntry gated on walLSN.
func (s *Store) DeleteRunWithLSN(runID ulid.ULID, gen uint32, loc ColdLoc, walLSN uint64) ([]BlockRef, []TombstoneEntry, error) {
	if err := s.beginOp(); err != nil {
		return nil, nil, err
	}
	defer s.endOp()

	s.mu.Lock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.Unlock()
		return nil, nil, err
	}

	var refs []BlockRef
	seenRef := make(map[uint64]struct{}, 4)
	addRef := func(segID uint64) {
		if segID == 0 {
			return
		}
		if _, dup := seenRef[segID]; dup {
			return
		}
		seenRef[segID] = struct{}{}
		refs = append(refs, BlockRef{BlockID: segID, BlockEpoch: segID})
	}

	var toFreeOversized []uint64
	if !loc.IsZero() {
		segID, _, pageCnt, isMan, isOver := DecodeColdLoc(loc)
		addRef(segID)
		if !isMan {
			if !isOver {
				s.decLiveBytesLocked(segID, uint64(pageCnt)*PageSize)
			} else {
				toFreeOversized = append(toFreeOversized, segID)
			}
		} else {
			acct := s.largeRuns[loc]
			if acct != nil {
				if acct.relocPeer != 0 {
					if peer, ok := s.largeRuns[acct.relocPeer]; ok {
						peer.relocPeer = 0
						s.deleteLargeRunLocked(acct.relocPeer)
						s.decLiveBytesLocked(acct.relocPeer.SegID(), peer.ManifestAlignedBytes)
						addRef(acct.relocPeer.SegID())
					}
					acct.relocPeer = 0
				}
				s.deleteLargeRunLocked(loc)
				s.decLiveBytesLocked(segID, acct.ManifestAlignedBytes)
				if isOver {
					toFreeOversized = append(toFreeOversized, segID)
				}
				for _, dr := range acct.DeltaRefs {
					s.decLiveBytesLocked(dr.SegID, dr.AlignedBytes)
					addRef(dr.SegID)
				}
				toFreeOversized = append(toFreeOversized, acct.OversizedSegs...)
			} else if !isOver {
				s.decLiveBytesLocked(segID, uint64(pageCnt)*PageSize)
			} else {
				toFreeOversized = append(toFreeOversized, segID)
			}
		}
	}

	if len(toFreeOversized) > 0 {
		s.pendingFreeOversized = append(s.pendingFreeOversized, pendingFreeOversized{
			runID:  runID,
			gen:    gen,
			walLSN: walLSN,
			segIDs: toFreeOversized,
		})
	}

	s.nextTombSeq++
	s.pendingTombstones = append(s.pendingTombstones, pendingTombstone{
		TombstoneEntry: TombstoneEntry{
			RunID:      runID,
			Generation: gen,
			WALlsn:     walLSN,
		},
		seq: s.nextTombSeq,
	})
	s.mu.Unlock()

	return refs, nil, nil
}

// PendingTombstones returns the count of buffered unflushed tombstones.
func (s *Store) PendingTombstones() int {
	s.mu.RLock()
	n := len(s.pendingTombstones)
	s.mu.RUnlock()
	return n
}

func (s *Store) tombFence(maxWALlsn uint64, hasLimit bool) (uint64, bool) {
	fence := maxWALlsn
	limited := hasLimit
	if s.durableLSN != nil {
		d := s.durableLSN()
		if !limited || d < fence {
			fence = d
		}
		limited = true
	}
	return fence, limited
}

func tombEligible(walLSN, fence uint64, limited bool) bool {
	return walLSN == 0 || !limited || walLSN <= fence
}

// FlushTombstones durably persists all eligible pending tombstones to StreamKindRunTomb.
func (s *Store) FlushTombstones() ([]TombstoneEntry, error) {
	return s.flushTombstonesWithFence(0, false)
}

// FlushTombstonesUpTo durably persists pending tombstones with WALlsn <= maxWALlsn.
func (s *Store) FlushTombstonesUpTo(maxWALlsn uint64) ([]TombstoneEntry, error) {
	return s.flushTombstonesWithFence(maxWALlsn, true)
}

func (s *Store) flushTombstonesWithFence(maxWALlsn uint64, hasLimit bool) (_ []TombstoneEntry, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordFlushOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	s.reconcileRecycledSegments()

	if s.flushWaitHook != nil {
		if !s.writeMu.TryLock() {
			s.flushWaitHook()
			s.writeMu.Lock()
		}
	} else {
		s.writeMu.Lock()
	}

	var (
		flushed []TombstoneEntry
		err     error
	)
	func() {
		defer s.writeMu.Unlock()
		if err = s.checkWritable(); err != nil {
			return
		}
		flushed, err = s.flushTombstonesUpToWriteLocked(maxWALlsn, hasLimit)
	}()

	s.notifyTombstonesFlushed(flushed)
	return flushed, err
}

func (s *Store) flushTombstonesUpToWriteLocked(maxWALlsn uint64, hasLimit bool) ([]TombstoneEntry, error) {
	fence, limited := s.tombFence(maxWALlsn, hasLimit)

	s.mu.RLock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.RUnlock()
		return nil, err
	}
	var eligible []pendingTombstone
	for _, pt := range s.pendingTombstones {
		if tombEligible(pt.WALlsn, fence, limited) {
			eligible = append(eligible, pt)
		}
	}
	s.mu.RUnlock()

	if len(eligible) == 0 {
		// Still promote any pending oversized frees whose tombstones are already durable.
		s.mu.Lock()
		s.promoteEligibleOversizedFreesLocked(fence, limited, nil)
		s.mu.Unlock()
		return nil, nil
	}

	// Write in pages of MaxTombstonesPerPage (125 entries / 4 KiB page) to StreamKindRunTomb.
	type writtenBatch struct {
		segID   uint64
		entries []TombstoneEntry
	}
	var batches []writtenBatch
	committed := make([]TombstoneEntry, 0, len(eligible))
	committedSeqs := make(map[uint64]struct{}, len(eligible))

	for off := 0; off < len(eligible); off += MaxTombstonesPerPage {
		end := min(off+MaxTombstonesPerPage, len(eligible))
		chunk := make([]TombstoneEntry, end-off)
		for i := off; i < end; i++ {
			chunk[i-off] = eligible[i].TombstoneEntry
		}
		payload := encodeTombstoneBatch(chunk)
		meta36, maxLSN := encodeTombBatchMeta(chunk)
		ref, err := s.clog.AppendPageAligned(StreamKindRunTomb, maxLSN, packRecordFlags(RecTombstoneBatch, 0), meta36[:], payload)
		if err != nil {
			if isNoSpaceErr(err) {
				s.clog.RollbackUnflushed(StreamKindRunTomb)
			}
			return nil, s.mapColdLogWriteErr(err)
		}
		batches = append(batches, writtenBatch{segID: ref.SegmentID, entries: chunk})
		committed = append(committed, chunk...)
		for i := off; i < end; i++ {
			committedSeqs[eligible[i].seq] = struct{}{}
		}
	}

	if err := s.syncStreamOrRollback(StreamKindRunTomb); err != nil {
		return nil, err
	}

	s.mu.Lock()
	for _, b := range batches {
		s.ensureSegMetaLocked(b.segID, StreamKindRunTomb, false)
		if err := s.recordTombstoneBatchLocked(b.segID, b.entries); err != nil {
			s.mu.Unlock()
			return nil, s.latchHalt(err)
		}
	}
	kept := s.pendingTombstones[:0]
	for _, pt := range s.pendingTombstones {
		if _, done := committedSeqs[pt.seq]; !done {
			kept = append(kept, pt)
		}
	}
	s.pendingTombstones = kept
	s.promoteEligibleOversizedFreesLocked(fence, limited, committed)
	s.mu.Unlock()

	return committed, nil
}

func (s *Store) promoteEligibleOversizedFreesLocked(fence uint64, limited bool, justCommitted []TombstoneEntry) {
	if len(s.pendingFreeOversized) == 0 {
		return
	}
	committedMax := make(map[ulid.ULID]uint32, len(justCommitted))
	for _, te := range justCommitted {
		if te.Generation > committedMax[te.RunID] {
			committedMax[te.RunID] = te.Generation
		}
	}
	kept := s.pendingFreeOversized[:0]
	for _, pf := range s.pendingFreeOversized {
		// Only free oversized segments once a durable tombstone >= pf.gen exists.
		durGen := s.tombSegIdx.maxGen(pf.runID)
		if cg := committedMax[pf.runID]; cg > durGen {
			durGen = cg
		}
		if tombEligible(pf.walLSN, fence, limited) && durGen >= pf.gen {
			s.recycleQueue = append(s.recycleQueue, pf.segIDs...)
			continue
		}
		kept = append(kept, pf)
	}
	s.pendingFreeOversized = kept
}

// RecycleFreedBlocks physically marks queued oversized segments eligible for
// zero-copy recycle in coldlog and sweeps any newly unpinned eligible segments.
func (s *Store) RecycleFreedBlocks() (int, error) {
	if err := s.beginOp(); err != nil {
		return 0, err
	}
	defer s.endOp()

	if err := s.checkWritable(); err != nil {
		return 0, err
	}

	s.reconcileRecycledSegments()

	s.mu.Lock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	queued := s.recycleQueue
	s.recycleQueue = nil
	s.mu.Unlock()

	recycled := 0
	for i, segID := range queued {
		deletedNow, err := s.clog.MarkEligibleForRecycle(segID)
		if err != nil {
			if errors.Is(err, coldlog.ErrSegmentNotFound) {
				s.mu.Lock()
				delete(s.segMeta, segID)
				delete(s.pendingPruneSegs, segID)
				s.mu.Unlock()
				continue
			}
			// Re-queue remaining IDs on error.
			s.mu.Lock()
			s.recycleQueue = append(s.recycleQueue, queued[i:]...)
			s.mu.Unlock()
			return recycled, s.mapColdLogWriteErr(err)
		}
		if deletedNow {
			s.mu.Lock()
			delete(s.segMeta, segID)
			delete(s.pendingPruneSegs, segID)
			s.mu.Unlock()
			recycled++
		} else {
			// Pin-deferred: reconcileRecycledSegments will clean up once pins drop.
			s.mu.Lock()
			if m, ok := s.segMeta[segID]; ok {
				m.eligibleGC = true
			}
			if _, exists := s.pendingPruneSegs[segID]; !exists {
				s.pendingPruneSegs[segID] = &pendingPruneEntry{}
			}
			s.mu.Unlock()
		}
	}

	n, err := s.clog.RecycleEligible()
	if err != nil {
		return recycled, s.mapColdLogWriteErr(err)
	}
	recycled += n
	s.reconcileRecycledSegments()
	return recycled, nil
}

// SealActiveBlock flushes pending tombstones and seals all non-empty active segments.
func (s *Store) SealActiveBlock() error {
	return s.sealActiveBlockWithFence(0, false)
}

// SealActiveBlockUpTo flushes pending tombstones up to maxWALlsn and seals all
// non-empty active segments.
func (s *Store) SealActiveBlockUpTo(maxWALlsn uint64) error {
	return s.sealActiveBlockWithFence(maxWALlsn, true)
}

func (s *Store) sealActiveBlockWithFence(maxWALlsn uint64, hasLimit bool) (retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordFlushOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return err
	}
	defer s.endOp()

	var flushed []TombstoneEntry
	defer func() { s.notifyTombstonesFlushed(flushed) }()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.checkWritable(); err != nil {
		return err
	}
	var err error
	flushed, err = s.sealActiveBlockUpToWriteLocked(maxWALlsn, hasLimit)
	return err
}

func (s *Store) sealActiveBlockUpToWriteLocked(maxWALlsn uint64, hasLimit bool) ([]TombstoneEntry, error) {
	flushed, err := s.flushTombstonesUpToWriteLocked(maxWALlsn, hasLimit)
	if err != nil {
		return nil, err
	}
	sealed, err := s.clog.SealAll()
	if err != nil {
		return flushed, s.mapColdLogWriteErr(err)
	}
	if len(sealed) > 0 {
		s.mu.Lock()
		for _, info := range sealed {
			s.ensureSegMetaLocked(info.SegmentID, info.StreamKind, info.Flags&coldlog.SegFlagOversizedSingle != 0)
			if info.StreamKind == StreamKindRunData && s.activeDataSegID == info.SegmentID {
				s.activeDataSegID = 0
			}
		}
		s.mu.Unlock()
		s.kickDefrag()
	}
	return flushed, nil
}

// --- Zero-Payload-Read Recovery ---

// Recover scans all coldlog segments via UserFooter + ForEachRecordMeta (zero
// payload reads for normal run segments) and returns the full RecoveredState.
func (s *Store) Recover() (*RecoveredState, error) {
	liveRuns := make(map[ulid.ULID]RecoveredRun)
	stats, tombTargets, tombstones, err := s.recoverInternalWithOpts(
		true,
		false,
		false,
		func(liveCount int) {
			liveRuns = make(map[ulid.ULID]RecoveredRun, liveCount)
		},
		func(rr RecoveredRun) error {
			liveRuns[rr.RunID] = rr
			return nil
		},
		nil,
	)
	if err != nil {
		return nil, err
	}
	return &RecoveredState{
		LiveRuns:              liveRuns,
		Tombstones:            tombstones,
		TombstoneTargets:      tombTargets,
		OrphanJumboReclaimed:  stats.OrphanJumboReclaimed,
		SealedBlocksScanned:   stats.SealedBlocksScanned,
		UnsealedBlocksScanned: stats.UnsealedBlocksScanned,
	}, nil
}

// RecoverInto streams recovered live runs and dead tombstones directly into
// caller callbacks without allocating intermediate run maps.
func (s *Store) RecoverInto(
	onLive func(RecoveredRun) error,
	onDeadTomb func(ulid.ULID, uint32) error,
) (RecoverStats, error) {
	stats, _, _, err := s.recoverInternalWithOpts(false, false, false, nil, onLive, onDeadTomb)
	return stats, err
}

// RecoverInstalledSnapshotInto commits the coldlog install, audits raw
// directory files against coldlog's tracked segments, and recovers installed
// segments strictly before VerifyCut.
func (s *Store) RecoverInstalledSnapshotInto(
	onLive func(RecoveredRun) error,
	onDeadTomb func(ulid.ULID, uint32) error,
) (RecoverStats, error) {
	stats, _, _, err := s.recoverInternalWithOpts(false, true, true, nil, onLive, onDeadTomb)
	return stats, err
}

func (s *Store) recoverInternalWithOpts(
	collectTombTargets bool,
	allowHalted bool,
	forInstall bool,
	onLiveCount func(int),
	onLive func(RecoveredRun) error,
	onDeadTomb func(ulid.ULID, uint32) error,
) (RecoverStats, map[ulid.ULID][]BlockRef, map[ulid.ULID]uint32, error) {
	if err := s.beginOp(); err != nil {
		return RecoverStats{}, nil, nil, err
	}
	defer s.endOp()

	var (
		stats       RecoverStats
		bestByRun   coldRecCandIndex
		tombstones  map[ulid.ULID]uint32
		tombTargets map[ulid.ULID][]BlockRef
	)
	defer func() { _ = bestByRun.close() }()

	err := func() error {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()

		s.mu.RLock()
		closed := s.closed
		s.mu.RUnlock()
		if closed {
			return ErrStoreClosed
		}
		if !allowHalted && s.Halted() {
			return s.HaltErr()
		}

		if forInstall {
			// Ensure no half-open import writers remain before CommitInstall.
			s.abortAllImportWriters()
			if err := s.clog.CommitInstall(); err != nil {
				return s.mapColdLogWriteErr(err)
			}
		}

		segs := s.clog.ListSegments()

		// Audit raw filesystem directory entries against coldlog's tracked
		// segments so untracked/corrupt seg-*.dat files dropped into the cold
		// directory are caught fail-closed during snapshot verification.
		if forInstall {
			tracked := make(map[uint64]struct{}, len(segs))
			for _, seg := range segs {
				tracked[seg.SegmentID] = struct{}{}
			}
			names, err := s.fs.List()
			if err != nil {
				return err
			}
			for _, name := range names {
				if id, ok := parseSegmentFileName(name); ok {
					if _, known := tracked[id]; !known {
						stats.UncommittedOrFreeBlocks++
					}
				}
			}
		}

		// During normal startup recovery, seal any recovered unsealed segments
		// so they have a v2 Meta Index + UserFooter and can be scanned via
		// zero-payload-read ForEachRecordMeta. During snapshot install, NEVER
		// silently seal unsealed segments — let verifyColdSnapshotCutLocked reject them.
		var needRescan bool
		for _, seg := range segs {
			if !seg.Sealed {
				stats.UnsealedBlocksScanned++
				if !forInstall {
					if _, _, err := s.clog.Seal(seg.StreamKind); err != nil {
						return s.mapColdLogWriteErr(err)
					}
					needRescan = true
				}
			}
		}
		if needRescan {
			segs = s.clog.ListSegments()
		}

		s.mu.Lock()
		s.segMeta = make(map[uint64]*segMetaEntry, len(segs))
		s.resetLargeRunsLocked()
		s.pendingTombstones = nil
		s.pendingFreeOversized = nil
		s.recycleQueue = nil
		s.pendingPruneSegs = make(map[uint64]*pendingPruneEntry)
		s.activeDataSegID = 0
		if err := s.runSegIdx.reset(0); err != nil {
			_ = s.tombSegIdx.reset(0)
			s.mu.Unlock()
			return err
		}
		if err := s.tombSegIdx.reset(0); err != nil {
			s.mu.Unlock()
			return err
		}
		s.mu.Unlock()

		var (
			oversizedSegs = make(map[uint64]coldlog.SegmentInfo)
			tieByRun      map[ulid.ULID][]recCand
			estRuns       int
		)

		for _, seg := range segs {
			if !seg.Sealed {
				continue
			}
			if len(seg.UserFooter) > 0 {
				uf, ufErr := DecodeRunUserFooter(seg.UserFooter)
				if ufErr != nil {
					return s.latchHaltBoth(ufErr)
				}
				estRuns += int(uf.NormalRunCount + uf.ManifestCount)
			}
		}
		if estRuns > 0 {
			capHint := min(estRuns, 1<<20)
			s.mu.Lock()
			_ = s.runSegIdx.reset(capHint)
			s.mu.Unlock()
			_ = bestByRun.reset(capHint)
		}

		recordCandidate := func(runID ulid.ULID, rc recCand) error {
			slot, cur, exists := bestByRun.get(runID)
			if !exists {
				return bestByRun.insert(runID, rc)
			}
			if rc.generation > cur.generation {
				bestByRun.updateAt(slot, rc)
				if tieByRun != nil {
					delete(tieByRun, runID)
				}
				return nil
			}
			if rc.generation == cur.generation {
				if tieByRun == nil {
					tieByRun = make(map[ulid.ULID][]recCand)
				}
				if _, has := tieByRun[runID]; !has {
					tieByRun[runID] = []recCand{cur, rc}
				} else {
					tieByRun[runID] = append(tieByRun[runID], rc)
				}
				if rc.newerThan(cur) {
					bestByRun.updateAt(slot, rc)
				}
			}
			return nil
		}

		ctx := context.Background()
		for _, seg := range segs {
			if !seg.Sealed {
				continue
			}
			isOversized := seg.Flags&coldlog.SegFlagOversizedSingle != 0 || seg.StreamKind == StreamKindRunOversized
			m := s.segMetaFromInfo(seg)
			s.mu.Lock()
			s.segMeta[seg.SegmentID] = m
			s.mu.Unlock()

			if isOversized {
				oversizedSegs[seg.SegmentID] = seg
			} else {
				stats.SealedBlocksScanned++
			}

			if seg.StreamKind == StreamKindRunTomb {
				// Tombstone segments carry packed 32 B TombstoneEntry batches.
				if err := s.clog.ForEachRecordMeta(ctx, seg.SegmentID, func(e coldlog.RecordMetaEntry) error {
					rt, _ := unpackRecordFlags(e.Flags)
					if rt != RecTombstoneBatch {
						return ErrCorruptData
					}
					payload, err := s.clog.ReadPayload(ctx, 0, e.Ref)
					if err != nil {
						return s.mapColdLogReadErr(err)
					}
					tsEntries, err := decodeTombstoneBatch(payload)
					if err != nil {
						return s.latchHaltBoth(err)
					}
					s.mu.Lock()
					err = s.recordTombstoneBatchLocked(seg.SegmentID, tsEntries)
					s.mu.Unlock()
					return err
				}); err != nil {
					return err
				}
				continue
			}

			// Data, Delta, and Oversized segments: ZERO payload reads via Meta Index Block!
			if err := s.clog.ForEachRecordMeta(ctx, seg.SegmentID, func(e coldlog.RecordMetaEntry) error {
				rt, _ := unpackRecordFlags(e.Flags)
				if rt == RecTombstoneBatch {
					// Defensive handling if a tombstone record ever appeared outside StreamKindRunTomb.
					payload, err := s.clog.ReadPayload(ctx, 0, e.Ref)
					if err != nil {
						return s.mapColdLogReadErr(err)
					}
					tsEntries, err := decodeTombstoneBatch(payload)
					if err != nil {
						return s.latchHaltBoth(err)
					}
					s.mu.Lock()
					err = s.recordTombstoneBatchLocked(seg.SegmentID, tsEntries)
					s.mu.Unlock()
					return err
				}
				runID, gen, sum, err := decodeRunRecordMeta(e.Meta)
				if err != nil {
					return s.latchHaltBoth(err)
				}
				if isOversized && rt == RecDeltaSegment {
					s.mu.Lock()
					m.ownerRunID = runID
					m.ownerGen = gen
					m.liveBytes = seg.FileSize
					s.mu.Unlock()
					return nil
				}
				s.mu.Lock()
				if err := s.recordRunSegLocked(runID, seg.SegmentID); err != nil {
					s.mu.Unlock()
					return err
				}
				s.mu.Unlock()

				if rt == RecNormalRun || rt == RecManifest {
					alignedBytes := alignUpPage64(uint64(e.Ref.Length))
					var pageOff, pageCnt uint16
					if isOversized {
						pageOff = 1
						pageCnt = 0
					} else {
						pageOff = uint16(e.Ref.Offset / PageSize)
						pageCnt = uint16(alignedBytes / PageSize)
					}
					return recordCandidate(runID, recCand{
						segID:        seg.SegmentID,
						pageOff:      pageOff,
						pageCnt:      pageCnt,
						recordType:   rt,
						isOversized:  isOversized,
						alignedBytes: alignedBytes,
						generation:   gen,
						summary:      sum,
					})
				}
				return nil
			}); err != nil {
				return err
			}
		}

		// Reconcile tombstones, validate live Manifest segment references, and
		// rebuild LiveBytes and largeRuns.
		referencedOversized := make(map[uint64]bool, len(oversizedSegs))

		validateAndCommit := func(runID ulid.ULID, rc recCand) (bool, uint64, error) {
			isMan := rc.recordType == RecManifest
			loc := EncodeColdLoc(rc.segID, rc.pageOff, rc.pageCnt, isMan, rc.isOversized)
			if isMan {
				pm, err := s.readManifest(ctx, loc)
				if err != nil {
					return false, 0, err
				}
				var (
					oversizedIDs []uint64
					deltaRefs    []deltaSegRef
				)
				for _, seg := range pm.Segments {
					info, ok := s.clog.SegmentInfo(seg.SegID)
					if !ok || !info.Sealed {
						return false, seg.SegID, nil
					}
					switch {
					case seg.Flags&SegFlagOversized != 0:
						if seg.Flags&SegFlagDelta != 0 || info.Flags&coldlog.SegFlagOversizedSingle == 0 {
							return false, 0, s.latchHaltBoth(ErrCorruptData)
						}
						oversizedIDs = append(oversizedIDs, seg.SegID)
					case seg.Flags&SegFlagDelta != 0:
						if uint64(seg.Offset) < coldlog.HeaderSize || uint64(seg.Offset)+uint64(RecordHeaderSize)+uint64(seg.Length) > info.ValidEndOff {
							return false, 0, s.latchHaltBoth(ErrCorruptData)
						}
						deltaRefs = append(deltaRefs, deltaSegRef{
							SegID:        seg.SegID,
							Offset:       seg.Offset,
							Length:       seg.Length,
							AlignedBytes: alignUpPage64(uint64(RecordHeaderSize) + uint64(seg.Length)),
						})
					default:
						return false, 0, s.latchHaltBoth(ErrCorruptData)
					}
				}
				acct := &largeRunAccounting{
					RunID:                runID,
					ManifestLoc:          loc,
					ManifestAlignedBytes: rc.alignedBytes,
					Generation:           rc.generation,
					OversizedSegs:        oversizedIDs,
					DeltaRefs:            deltaRefs,
				}
				s.mu.Lock()
				s.putLargeRunLocked(loc, acct)
				for _, dr := range deltaRefs {
					s.addLiveBytesLocked(dr.SegID, StreamKindRunDelta, false, dr.AlignedBytes)
				}
				s.addLiveBytesLocked(rc.segID, StreamKindRunData, rc.isOversized, rc.alignedBytes)
				s.mu.Unlock()
				for _, osid := range oversizedIDs {
					referencedOversized[osid] = true
				}
				if rc.isOversized {
					referencedOversized[rc.segID] = true
				}
				return true, 0, nil
			}

			s.mu.Lock()
			s.addLiveBytesLocked(rc.segID, StreamKindRunData, rc.isOversized, rc.alignedBytes)
			s.mu.Unlock()
			if rc.isOversized {
				referencedOversized[rc.segID] = true
			}
			return true, 0, nil
		}

		if err := bestByRun.forEachLive(func(slot uint32, runID ulid.ULID, best recCand) error {
			s.mu.RLock()
			tGen, deleted := s.tombSegIdx.maxGenOK(runID)
			s.mu.RUnlock()
			if deleted && best.generation <= tGen {
				bestByRun.markDeletedAt(slot)
				return nil
			}

			if ties, hasTies := tieByRun[runID]; hasTies {
				sort.Slice(ties, func(i, j int) bool {
					return ties[i].newerThan(ties[j])
				})
				var badErr error
				recovered := false
				for _, rc := range ties {
					ok, badSeg, err := validateAndCommit(runID, rc)
					if err != nil {
						return err
					}
					if !ok {
						if badErr == nil {
							badErr = fmt.Errorf("%w: run %s generation %d manifest in seg %d page %d references missing segment %d",
								ErrCorruptData, runID, rc.generation, rc.segID, rc.pageOff, badSeg)
						}
						continue
					}
					bestByRun.updateAt(slot, rc)
					recovered = true
					break
				}
				if !recovered {
					return badErr
				}
				return nil
			}

			ok, badSeg, err := validateAndCommit(runID, best)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: run %s generation %d manifest in seg %d page %d references missing segment %d",
					ErrCorruptData, runID, best.generation, best.segID, best.pageOff, badSeg)
			}
			return nil
		}); err != nil {
			return err
		}

		// Reclaim orphan oversized segments whose Manifest never committed or was deleted.
		if len(oversizedSegs) > 0 {
			orphanIDs := make([]uint64, 0)
			for osid := range oversizedSegs {
				if !referencedOversized[osid] {
					orphanIDs = append(orphanIDs, osid)
				}
			}
			sort.Slice(orphanIDs, func(i, j int) bool { return orphanIDs[i] < orphanIDs[j] })
			for _, osid := range orphanIDs {
				if !forInstall {
					deletedNow, err := s.clog.MarkEligibleForRecycle(osid)
					if err != nil && !errors.Is(err, coldlog.ErrSegmentNotFound) {
						return s.mapColdLogWriteErr(err)
					}
					s.mu.Lock()
					if deletedNow {
						delete(s.segMeta, osid)
					} else {
						if m, ok := s.segMeta[osid]; ok {
							m.eligibleGC = true
						}
						s.pendingPruneSegs[osid] = &pendingPruneEntry{}
					}
					s.mu.Unlock()
				}
				stats.OrphanJumboReclaimed++
			}
		}

		s.mu.RLock()
		if collectTombTargets {
			tombstones = make(map[ulid.ULID]uint32)
			tombTargets = make(map[ulid.ULID][]BlockRef)
			var segScratch []uint64
			_ = s.tombSegIdx.forEachUnique(func(runID ulid.ULID, gen uint32) error {
				tombstones[runID] = gen
				if bestByRun.hasLive(runID) {
					return nil
				}
				segScratch = s.runSegIdx.segIDs(runID, segScratch[:0])
				if len(segScratch) > 0 {
					refs := make([]BlockRef, 0, len(segScratch))
					for _, sid := range segScratch {
						refs = append(refs, BlockRef{BlockID: sid, BlockEpoch: sid})
					}
					tombTargets[runID] = refs
				}
				return nil
			})
			stats.TombstonesCount = len(tombstones)
		} else {
			uniqueTombs := 0
			_ = s.tombSegIdx.forEachUnique(func(ulid.ULID, uint32) error {
				uniqueTombs++
				return nil
			})
			stats.TombstonesCount = uniqueTombs
		}
		s.mu.RUnlock()
		return nil
	}()
	if err != nil {
		return RecoverStats{}, nil, nil, err
	}

	stats.LiveRunsCount = bestByRun.liveLen()
	if onLiveCount != nil {
		onLiveCount(stats.LiveRunsCount)
	}
	if onLive != nil {
		if err := bestByRun.forEachLive(func(slot uint32, runID ulid.ULID, rc recCand) error {
			e := bestByRun.entryAt(slot)
			return onLive(RecoveredRun{
				RunID:      runID,
				Loc:        e.loc,
				Generation: rc.generation,
				IsManifest: e.loc.IsManifest(),
				Summary:    rc.summary,
			})
		}); err != nil {
			return stats, nil, nil, err
		}
	}
	if onDeadTomb != nil {
		var batchArr [256]TombstoneEntry
		var nextBucket uint32
		for {
			batch := batchArr[:0]
			s.mu.RLock()
			numBuckets := s.tombSegIdx.numBuckets
			if s.tombSegIdx.count == 0 {
				nextBucket = numBuckets
			}
			for nextBucket < numBuckets && len(batch) < len(batchArr) {
				if s.tombSegIdx.buckets[nextBucket] != coldIndexNilSlot {
					_ = s.tombSegIdx.forEachUniqueInBucket(nextBucket, func(runID ulid.ULID, gen uint32) error {
						if bestByRun.hasLive(runID) {
							return nil
						}
						batch = append(batch, TombstoneEntry{RunID: runID, Generation: gen})
						return nil
					})
				}
				nextBucket++
			}
			done := nextBucket >= numBuckets
			s.mu.RUnlock()

			for _, te := range batch {
				if err := onDeadTomb(te.RunID, te.Generation); err != nil {
					return stats, nil, nil, err
				}
			}
			if done {
				break
			}
		}
	}

	s.wiped.Store(false)
	return stats, tombTargets, tombstones, nil
}
