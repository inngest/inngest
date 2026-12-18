package cold

import (
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

const (
	defaultMaxOpenHandles     = 256
	defaultRecoverConcurrency = 16
	maxRecoverConcurrency     = 32

	// lockName is the sys.Locker lock that Open takes on its FileStore.
	lockName = "cold.lock"

	// coldBatchWriteMaxBytes caps the contiguous 4 KiB-aligned staging buffer
	// used by WriteRunsBatch before triggering an early Pwrite + Fdatasync.
	coldBatchWriteMaxBytes = 1 << 20
)

// Option configures a cold Store.
type Option func(*storeConfig)

type storeConfig struct {
	clock                 sys.Clock
	logger                *slog.Logger
	ioWorkers             int
	syncIO                bool
	syncIOSet             bool
	maxOpenHandles        int
	recoverConcurrency    int
	recoverConcurrencySet bool
	defragMaxBytesPerSec  int64
	durableLSN            func() uint64
	onTombstonesFlushed   func([]TombstoneEntry)
	defragKick            chan<- struct{}
}

// WithDefragKick signals when a sealed block falls below half full.
// keep the channel open until the store closes because writers send hints.
func WithDefragKick(ch chan<- struct{}) Option {
	return func(cfg *storeConfig) { cfg.defragKick = ch }
}

// OnTombstonesFlushed registers a callback invoked outside writeMu after any
// tombstone batch is durably flushed to disk by FlushTombstones,
// FlushTombstonesUpTo, SealActiveBlock, SealActiveBlockUpTo, SnapshotBlocks,
// SnapshotBlocksUpTo, or Close. Multiple registrations compose in order.
func OnTombstonesFlushed(fn func([]TombstoneEntry)) Option {
	return func(cfg *storeConfig) {
		if fn == nil {
			return
		}
		if prev := cfg.onTombstonesFlushed; prev != nil {
			cfg.onTombstonesFlushed = func(flushed []TombstoneEntry) {
				prev(flushed)
				fn(flushed)
			}
			return
		}
		cfg.onTombstonesFlushed = fn
	}
}

// WithDurableLSN sets fn to report the highest WAL LSN that is durable.
// every tombstone flush, including the flushes inside SealActiveBlock and
// Close, writes only tombstones whose WAL LSN is 0 or at or below fn() and
// keeps the rest pending.  without it a crash can keep a tombstone whose WAL
// record was lost, which deletes a run that the WAL never deleted.
func WithDurableLSN(fn func() uint64) Option {
	return func(cfg *storeConfig) {
		cfg.durableLSN = fn
	}
}

// WithClock injects a sys.Clock (defaults to sys.NewRealClock()).
func WithClock(c sys.Clock) Option {
	return func(cfg *storeConfig) {
		if c != nil {
			cfg.clock = c
		}
	}
}

// WithLogger injects a *slog.Logger (defaults to slog.Default() when nil).
func WithLogger(l *slog.Logger) Option {
	return func(cfg *storeConfig) {
		cfg.logger = l
	}
}

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

// WithIOWorkers configures the number of runtime.LockOSThread()-pinned I/O
// worker goroutines. Setting n <= 0 uses deterministic synchronous inline I/O.
func WithIOWorkers(n int) Option {
	return func(cfg *storeConfig) {
		cfg.ioWorkers = n
	}
}

// WithSyncIO forces deterministic inline I/O with zero background worker
// goroutines when enabled.
func WithSyncIO(enabled bool) Option {
	return func(cfg *storeConfig) {
		cfg.syncIO = enabled
		cfg.syncIOSet = true
	}
}

// WithMaxOpenHandles sets the maximum number of cached open block file handles.
func WithMaxOpenHandles(n int) Option {
	return func(cfg *storeConfig) {
		if n > 0 {
			cfg.maxOpenHandles = n
		}
	}
}

// WithRecoverConcurrency sets the maximum number of concurrent block-file
// readers used during Recover, RecoverInto, and Reload. Values <= 1 run
// sequentially; values above 32 are clamped to 32. Defaults to 16.
func WithRecoverConcurrency(n int) Option {
	return func(cfg *storeConfig) {
		cfg.recoverConcurrency = n
		cfg.recoverConcurrencySet = true
	}
}

// WithDefragMaxBytesPerSec caps background defragmentation copy throughput in
// bytes per second by pacing between coalesced chunks. Setting bps <= 0
// disables pacing (default, unlimited).
func WithDefragMaxBytesPerSec(bps int64) Option {
	return func(cfg *storeConfig) {
		if bps > 0 {
			cfg.defragMaxBytesPerSec = bps
		} else {
			cfg.defragMaxBytesPerSec = 0
		}
	}
}

// DefragMaxBytesPerSec returns the configured defragmentation copy throttle in
// bytes per second (0 means un-paced).
func (s *Store) DefragMaxBytesPerSec() int64 {
	return s.defragMaxBytesPerSec
}

// ReadDurationBoundsUS lists the 15 explicit upper bounds (in microseconds)
// for cold read duration buckets, matching metrics.StatestoreLatencyBoundaries.
// bucket 15 contains overflow observations (> 5_000_000 us).
var ReadDurationBoundsUS = [15]int64{
	25, 50, 100, 250, 500,
	1_000, 2_500, 5_000, 10_000, 25_000, 50_000,
	100_000, 250_000, 1_000_000, 5_000_000,
}

// MaintDurationBoundsMS lists the 13 explicit upper bounds (in milliseconds)
// for cold flush and defrag duration buckets, matching
// metrics.StatestoreMaintenanceDurationBoundaries.  Bucket 13 contains overflow
// observations (> 30_000 ms).
var MaintDurationBoundsMS = [13]int64{
	1, 2, 5, 10, 25, 50, 100, 250, 500, 1_000, 5_000, 10_000, 30_000,
}

func readDurationBucket(us int64) int {
	for i, bound := range ReadDurationBoundsUS {
		if us <= bound {
			return i
		}
	}
	return len(ReadDurationBoundsUS)
}

func maintDurationBucket(ms int64) int {
	for i, bound := range MaintDurationBoundsMS {
		if ms <= bound {
			return i
		}
	}
	return len(MaintDurationBoundsMS)
}

// OpDurationBuckets contains drained lock-free duration histogram deltas for
// cold-tier operations:
//   - ReadOK / ReadErr: 16 buckets matching metrics.StatestoreLatencyBoundaries (us)
//   - Flush / Defrag:   14 buckets matching metrics.StatestoreMaintenanceDurationBoundaries (ms)
type OpDurationBuckets struct {
	ReadOK  [16]uint64
	ReadErr [16]uint64
	Flush   [14]uint64
	Defrag  [14]uint64
}

// StoreStats reports cold tier block conservation and I/O counters.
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
	ActiveBlockID          uint32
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

	// only standard blocks contribute to these byte counts.  unused space
	// and required tombstones make NonliveBytes an upper bound on reclaim.
	LiveBytes                   int64
	NonliveBytes                int64
	DefragEligibleBlocks        int64
	DefragZeroLiveBlocks        int64
	DefragEligibleNonliveBytes  int64
	DefragOldestEligibleSeconds int64
	DefragCopiedBytes           uint64
	DefragAborts                uint64
}

// RecoveredRun describes a live run recovered from cold block files.
type RecoveredRun struct {
	RunID      ulid.ULID
	Loc        ColdLoc
	Generation uint32
	IsManifest bool
	// Summary is the Summary written with the record at Loc.
	Summary Summary
}

// RecoveredState is returned by Store.Recover so the caller (e.g. Engine) can
// rebuild its in-memory RunIndex accurately after a restart or crash.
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
	blockID    uint32
	blockEpoch uint64
	pageOff    uint16
}

type cachedHandle struct {
	blockID  uint32
	file     sys.File
	inUse    int
	evicting bool
	inIdle   bool
	idlePrev *cachedHandle
	idleNext *cachedHandle
}

type openingEntry struct {
	done        chan struct{}
	invalidated bool
}

type deltaBlockRef struct {
	BlockID    uint32
	BlockEpoch uint64
	PageOff    uint16
	PageCnt    uint16
}

type largeRunAccounting struct {
	RunID         ulid.ULID
	ManifestLoc   ColdLoc
	Generation    uint32
	JumboBlocks   []BlockRef
	DeltaRefs     []deltaBlockRef
	relocPeer     ColdLoc
	isRelocTarget bool
}

type pendingFreeJumbo struct {
	ref    BlockRef
	walLSN uint64
}

// pendingTombstone is a queued tombstone and the order in which DeleteRun
// queued it.  a flush caller compares seq with the count it saw on entry to
// skip a flush that another caller already made durable.
type pendingTombstone struct {
	TombstoneEntry
	seq uint64
}

type blockSlot struct {
	BlockMeta
	readPins       atomic.Int32
	recycling      bool
	tombRetrySec   uint32
	cachedCRC32C   uint32
	cachedCRCSize  int64
	cachedCRCEpoch uint64
	hasCachedCRC   bool
}

func (b *blockSlot) clearCachedCRC() {
	b.cachedCRC32C = 0
	b.cachedCRCSize = 0
	b.cachedCRCEpoch = 0
	b.hasCachedCRC = false
}

// Store keeps run state on disk so the record engine can free memory used by
// idle runs or make room when memory is tight.  it writes 4 MiB O_DIRECT-aligned
// blocks through a [sys.FileStore] and uses jumbo blocks for larger runs.
// the engine reads metadata and selected step results from these blocks and
// uses them to recover run state after a restart.
type Store struct {
	fs                   sys.FileStore
	lock                 io.Closer // lockName on fs, nil when fs is not a sys.Locker
	clock                sys.Clock
	logger               *slog.Logger
	io                   *sys.IOPool
	defragMaxBytesPerSec int64
	durableLSN           func() uint64
	onTombstonesFlushed  func([]TombstoneEntry)

	// flushWaitHook runs when a tombstone flush caller must wait for writeMu.
	// only tests set it.
	flushWaitHook func()

	halted     atomic.Bool
	haltMu     sync.Mutex
	haltErr    error
	haltErrStr string

	// wiped is set when a wipe starts to remove the block files and is cleared
	// when a recovery loads the block files again.  see Wiped.
	wiped atomic.Bool

	readErrors        atomic.Uint64
	writeErrors       atomic.Uint64
	defragErrors      atomic.Uint64
	defragAborts      atomic.Uint64
	defragCopiedBytes atomic.Uint64
	defragKick        chan<- struct{}

	readOKBucketsCum    [16]atomic.Uint64
	readOKBucketsDelta  [16]atomic.Uint64
	readErrBucketsCum   [16]atomic.Uint64
	readErrBucketsDelta [16]atomic.Uint64
	flushBucketsCum     [14]atomic.Uint64
	flushBucketsDelta   [14]atomic.Uint64
	defragBucketsCum    [14]atomic.Uint64
	defragBucketsDelta  [14]atomic.Uint64

	// take closeMu, opMu, writeMu, mu, and handleMu in that order.  keep mu
	// unlocked during Pread, Pwrite, Fdatasync, Truncate, and SyncDir so reads,
	// pins, and stats can proceed during writes and defragmentation.
	closeMu       sync.Mutex
	opMu          sync.Mutex
	closing       bool
	closingChOnce sync.Once
	closingCh     chan struct{}
	opWG          sync.WaitGroup

	unpinMu      sync.Mutex
	unpinCond    *sync.Cond
	unpinWaiters atomic.Int32

	// writeMu serializes active-block mutations, block allocation/recycling,
	// and tombstone flushes while keeping mu unlocked across disk I/O.
	writeMu       lockrank.Mutex[lockrank.RunColdWrite]
	nextWriteSeq  uint64
	runBytes      uint64
	batchWriteBuf []byte

	mu                lockrank.RWMutex[lockrank.RunColdMeta]
	closed            bool
	blocks            map[uint32]*blockSlot
	largeRuns         map[ColdLoc]*largeRunAccounting
	jumboRefCount     map[BlockRef]int
	deltaRefCount     map[deltaRefKey]int
	freeBlocks        []uint32
	recycledMaxEpoch  map[uint32]uint64
	runBlockIdx       coldRunBlockIndex
	tombBlockIdx      coldTombBlockIndex
	nextBlockID       uint32
	activeBlockID     uint32
	activeCursor      uint16
	activeEntries     []FooterEntry
	activeMaxWriteSeq uint64
	pendingTombstones []pendingTombstone
	pendingFreeJumbos []pendingFreeJumbo
	// tombSeq counts tombstones that DeleteRun has queued.
	tombSeq uint64
	// tombInFlight counts the pending tombstones that the running flush
	// writes.  PendingTombstones leaves them out so callers do not start
	// another flush for them.
	tombInFlight int
	// recycleQueue lists freed Jumbo blocks that are marked recycling but
	// still have their old page 0 on disk.  recycleQueuedBlocks returns them
	// to freeBlocks once their readers finish.
	recycleQueue    []*blockSlot
	defraggedBlocks int64

	handleMu       lockrank.Mutex[lockrank.RunColdIO]
	handlesClosed  bool
	maxOpenHandles int
	handles        map[uint32]*cachedHandle
	opening        map[uint32]*openingEntry
	idleHead       *cachedHandle // LRU idle handle (evicted first)
	idleTail       *cachedHandle // MRU idle handle

	recoverConcurrency int
}

// Open constructs a cold Store backed by fs. Call Recover() after Open if the
// directory may contain existing block files from a previous run.
//
// when fs implements sys.Locker, Open takes the lock "cold.lock" until Close.
// a second Open on the same directory returns an error that wraps
// sys.ErrLocked, because two stores recycle and overwrite each other's blocks.
func Open(fs sys.FileStore, opts ...Option) (*Store, error) {
	if fs == nil {
		return nil, errors.New("cold: nil FileStore")
	}
	var lock io.Closer
	if l, ok := fs.(sys.Locker); ok {
		var err error
		if lock, err = l.Lock(lockName); err != nil {
			return nil, fmt.Errorf("cold: another store is open on this directory: %w", err)
		}
	}
	cfg := storeConfig{
		clock:          sys.NewRealClock(),
		ioWorkers:      0,
		syncIO:         true,
		maxOpenHandles: defaultMaxOpenHandles,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	syncMode := cfg.syncIO
	if !cfg.syncIOSet && cfg.ioWorkers > 0 {
		syncMode = false
	}
	recoverConc := defaultRecoverConcurrency
	if cfg.recoverConcurrencySet {
		switch {
		case cfg.recoverConcurrency <= 1:
			recoverConc = 1
		case cfg.recoverConcurrency > maxRecoverConcurrency:
			recoverConc = maxRecoverConcurrency
		default:
			recoverConc = cfg.recoverConcurrency
		}
	}

	s := &Store{
		fs:                   fs,
		lock:                 lock,
		clock:                cfg.clock,
		logger:               cfg.logger,
		io:                   sys.NewIOPool(cfg.ioWorkers, syncMode),
		defragMaxBytesPerSec: cfg.defragMaxBytesPerSec,
		durableLSN:           cfg.durableLSN,
		onTombstonesFlushed:  cfg.onTombstonesFlushed,
		defragKick:           cfg.defragKick,
		closingCh:            make(chan struct{}),
		blocks:               make(map[uint32]*blockSlot),
		largeRuns:            make(map[ColdLoc]*largeRunAccounting),
		jumboRefCount:        make(map[BlockRef]int),
		deltaRefCount:        make(map[deltaRefKey]int),
		recycledMaxEpoch:     make(map[uint32]uint64),
		nextBlockID:          1,
		maxOpenHandles:       cfg.maxOpenHandles,
		handles:              make(map[uint32]*cachedHandle),
		opening:              make(map[uint32]*openingEntry),
		recoverConcurrency:   recoverConc,
	}
	s.unpinCond = sync.NewCond(&s.unpinMu)
	return s, nil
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
	if len(flushed) == 0 || s.onTombstonesFlushed == nil {
		return
	}
	s.onTombstonesFlushed(flushed)
}

// SignalClosing closes the store's closing signal channel without flushing or
// modifying disk state, unblocking any paced defragmentation wait before the
// caller stops background maintenance or abandons the store. SignalClosing is
// idempotent and safe to call concurrently.
func (s *Store) SignalClosing() {
	s.closingChOnce.Do(func() {
		close(s.closingCh)
	})
}

// Close flushes pending tombstones (when not halted), recycles freed Jumbo
// blocks, waits for all active operations (including DefragOneBlock and I/O
// reads/writes) to finish, closes all cached open file handles, and stops any
// I/O worker goroutines. Close is safe to call concurrently and idempotent.
func (s *Store) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	s.opMu.Lock()
	if s.closing {
		s.opMu.Unlock()
		return nil
	}
	s.closing = true
	s.SignalClosing()
	s.opMu.Unlock()

	// Drain all active top-level operations before flushing final tombstones
	// and closing file handles or the IOPool.
	s.opWG.Wait()

	var (
		firstErr error
		flushed  []TombstoneEntry
	)
	s.writeMu.Lock()
	s.mu.RLock()
	needFlush := !s.closed && !s.halted.Load() && (len(s.pendingTombstones) > 0 || len(s.pendingFreeJumbos) > 0)
	s.mu.RUnlock()
	if needFlush {
		var err error
		flushed, err = s.flushTombstonesWriteLocked()
		if err != nil && !errors.Is(err, ErrStoreClosed) {
			firstErr = err
		}
	}
	if !s.halted.Load() {
		if _, err := s.recycleQueuedBlocks(); err != nil && firstErr == nil && !errors.Is(err, ErrStoreClosed) {
			firstErr = err
		}
	}
	s.mu.Lock()
	s.closed = true
	if err := s.runBlockIdx.close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := s.tombBlockIdx.close(); err != nil && firstErr == nil {
		firstErr = err
	}
	s.mu.Unlock()
	s.writeMu.Unlock()
	s.notifyTombstonesFlushed(flushed)

	if err := s.closeAllHandles(true); err != nil && firstErr == nil {
		firstErr = err
	}

	s.io.Close()
	if s.lock != nil {
		if err := s.lock.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.lock = nil
	}
	return firstErr
}

// AbandonAfterCrash simulates abrupt process death without flushing, syncing,
// or writing anything to disk. It marks the Store closed, unmaps off-heap
// block index regions, closes open file handles, and stops I/O workers so
// crash-recovery tests do not leak virtual memory mappings or file descriptors
// while preserving exact post-crash disk state.
func (s *Store) AbandonAfterCrash() {
	if s == nil {
		return
	}
	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	s.opMu.Lock()
	if s.closing {
		s.opMu.Unlock()
		return
	}
	s.closing = true
	s.SignalClosing()
	s.opMu.Unlock()

	s.opWG.Wait()

	s.writeMu.Lock()
	s.mu.Lock()
	s.closed = true
	_ = s.runBlockIdx.close()
	_ = s.tombBlockIdx.close()
	s.mu.Unlock()
	s.writeMu.Unlock()

	_ = s.closeAllHandles(true)

	s.io.Close()
	if s.lock != nil {
		_ = s.lock.Close()
		s.lock = nil
	}
}

// Halted reports whether the store latched ErrColdHalted after a sync failure.
func (s *Store) Halted() bool {
	return s.halted.Load()
}

// Wiped reports whether a wipe removed the block files and no recovery has
// loaded block files since.  a location that the engine index got before the
// wipe names a file that is gone, so a read of it can never succeed.
func (s *Store) Wiped() bool {
	return s.wiped.Load()
}

// HaltErr returns the latched ErrColdHalted wrapped with its root I/O cause,
// or nil when the store is healthy.
func (s *Store) HaltErr() error {
	if !s.halted.Load() {
		return nil
	}
	s.haltMu.Lock()
	cause := s.haltErr
	s.haltMu.Unlock()
	if cause != nil {
		return fmt.Errorf("%w: %w", ErrColdHalted, cause)
	}
	return ErrColdHalted
}

// ClearHaltOnInstallComplete clears a cold-store halt latch strictly after a
// verified snapshot install has finished replacing local cold files and removed
// the install marker.
func (s *Store) ClearHaltOnInstallComplete() {
	s.haltMu.Lock()
	s.haltErr = nil
	s.haltErrStr = ""
	s.halted.Store(false)
	s.haltMu.Unlock()
}

// latchHalt records a fatal Fdatasync/SyncDir failure (Linux fsyncgate).
// Uses leaf haltMu so it is safe to invoke with or without s.mu held.
func (s *Store) latchHalt(err error) error {
	s.haltMu.Lock()
	firstHalt := s.haltErr == nil
	if firstHalt {
		s.haltErr = err
		if err != nil {
			s.haltErrStr = err.Error()
		}
	}
	s.halted.Store(true)
	s.haltMu.Unlock()
	if firstHalt {
		defaultLogger(s.logger).Error("cold: permanently halted on I/O error", "err", err)
	}
	return fmt.Errorf("%w: %v", ErrColdHalted, err)
}

func (s *Store) recordReadOp(start time.Duration, err error) {
	dur := s.clock.MonoNow() - start
	if dur < 0 {
		dur = 0
	}
	b := readDurationBucket(dur.Microseconds())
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
	dur := s.clock.MonoNow() - start
	if dur < 0 {
		dur = 0
	}
	b := maintDurationBucket(dur.Milliseconds())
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
	dur := s.clock.MonoNow() - start
	if dur < 0 {
		dur = 0
	}
	b := maintDurationBucket(dur.Milliseconds())
	s.defragBucketsCum[b].Add(1)
	s.defragBucketsDelta[b].Add(1)
	if err != nil {
		s.defragErrors.Add(1)
		if errors.Is(err, ErrDefragAborted) {
			s.defragAborts.Add(1)
		}
	}
}

// DrainOpDurations atomically drains and returns the delta duration histogram
// buckets accumulated since the previous call for periodic OTel export.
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
	if s.halted.Load() {
		return ErrColdHalted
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
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no space") ||
		strings.Contains(msg, "disk full") ||
		strings.Contains(msg, "not enough space")
}

// pwriteFull writes all bytes of buf to f at off, latching ErrColdHalted on any
// non-ENOSPC / non-closed error or short write. Safe to call without s.mu.
func (s *Store) pwriteFull(f sys.File, buf []byte, off int64) error {
	n, err := s.io.Pwrite(f, buf, off)
	if err == nil && n != len(buf) {
		err = io.ErrShortWrite
	}
	if err != nil {
		if !isNoSpaceErr(err) && !errors.Is(err, ErrStoreClosed) {
			return s.latchHalt(err)
		}
		return err
	}
	return nil
}

func adviseDontNeed(f sys.File, off, length int64) {
	if f == nil {
		return
	}
	if adv, ok := f.(sys.PageCacheAdviser); ok {
		_ = adv.AdviseDontNeed(off, length)
	}
}

func (s *Store) idlePushTailLocked(h *cachedHandle) {
	if h.inIdle {
		return
	}
	h.inIdle = true
	h.idlePrev = s.idleTail
	h.idleNext = nil
	if s.idleTail != nil {
		s.idleTail.idleNext = h
	} else {
		s.idleHead = h
	}
	s.idleTail = h
}

func (s *Store) idleRemoveLocked(h *cachedHandle) {
	if !h.inIdle {
		return
	}
	if h.idlePrev != nil {
		h.idlePrev.idleNext = h.idleNext
	} else {
		s.idleHead = h.idleNext
	}
	if h.idleNext != nil {
		h.idleNext.idlePrev = h.idlePrev
	} else {
		s.idleTail = h.idlePrev
	}
	h.idlePrev = nil
	h.idleNext = nil
	h.inIdle = false
}

func (s *Store) idlePopHeadLocked() *cachedHandle {
	h := s.idleHead
	if h == nil {
		return nil
	}
	s.idleRemoveLocked(h)
	return h
}

func (s *Store) acquireHandle(blockID uint32) (*cachedHandle, error) {
	s.handleMu.Lock()
	for {
		if s.handlesClosed {
			s.handleMu.Unlock()
			return nil, ErrStoreClosed
		}

		if h, ok := s.handles[blockID]; ok && !h.evicting {
			if h.inUse == 0 {
				s.idleRemoveLocked(h)
			}
			h.inUse++
			s.handleMu.Unlock()
			return h, nil
		}

		if oe, busy := s.opening[blockID]; busy {
			waitCh := oe.done
			s.handleMu.Unlock()
			<-waitCh
			s.handleMu.Lock()
			continue
		}

		// Claim the singleflight slot for blockID so concurrent misses do not
		// open duplicate OS file descriptors.
		if s.opening == nil {
			s.opening = make(map[uint32]*openingEntry)
		}
		oe := &openingEntry{done: make(chan struct{})}
		s.opening[blockID] = oe

		// Evict idle LRU handles in O(1) while above capacity; close evicted
		// FDs off-lock before opening the new block file.
		var closeBuf [4]sys.File
		toClose := closeBuf[:0]
		for len(s.handles)+len(s.opening) > s.maxOpenHandles {
			victim := s.idlePopHeadLocked()
			if victim == nil {
				// All cached handles currently in use; temporarily allow exceeding soft cap.
				break
			}
			delete(s.handles, victim.blockID)
			victim.evicting = true
			toClose = append(toClose, victim.file)
		}
		s.handleMu.Unlock()

		for _, cf := range toClose {
			_ = cf.Close()
		}

		f, err := s.fs.Open(blockFileName(blockID))

		s.handleMu.Lock()
		closed := s.handlesClosed
		invalidated := oe.invalidated
		if err != nil || closed || invalidated {
			delete(s.opening, blockID)
			s.handleMu.Unlock()
			if err == nil && f != nil {
				_ = f.Close()
			}
			close(oe.done)
			if err != nil {
				return nil, err
			}
			if closed {
				return nil, ErrStoreClosed
			}
			s.handleMu.Lock()
			continue
		}

		h := &cachedHandle{
			blockID: blockID,
			file:    f,
			inUse:   1,
		}
		s.handles[blockID] = h
		delete(s.opening, blockID)
		close(oe.done)
		s.handleMu.Unlock()
		return h, nil
	}
}

func (s *Store) evictHandle(blockID uint32) {
	var toClose sys.File
	var waitCh chan struct{}
	s.handleMu.Lock()
	if oe, ok := s.opening[blockID]; ok {
		oe.invalidated = true
		waitCh = oe.done
	}
	if h, ok := s.handles[blockID]; ok {
		delete(s.handles, blockID)
		if h.inUse == 0 {
			s.idleRemoveLocked(h)
			toClose = h.file
		} else {
			h.evicting = true
		}
	}
	s.handleMu.Unlock()

	if toClose != nil {
		_ = toClose.Close()
	}
	if waitCh != nil {
		<-waitCh
	}
}

func (s *Store) releaseHandle(h *cachedHandle) {
	if h == nil {
		return
	}
	var closeBuf [4]sys.File
	toClose := closeBuf[:0]
	s.handleMu.Lock()
	if h.inUse > 0 {
		h.inUse--
	}
	if h.inUse == 0 {
		if h.evicting || s.handlesClosed {
			if cur, ok := s.handles[h.blockID]; ok && cur == h {
				delete(s.handles, h.blockID)
			}
			s.idleRemoveLocked(h)
			toClose = append(toClose, h.file)
		} else {
			s.idlePushTailLocked(h)
			for len(s.handles)+len(s.opening) > s.maxOpenHandles {
				victim := s.idlePopHeadLocked()
				if victim == nil {
					break
				}
				delete(s.handles, victim.blockID)
				victim.evicting = true
				toClose = append(toClose, victim.file)
			}
		}
	}
	s.handleMu.Unlock()

	for _, cf := range toClose {
		_ = cf.Close()
	}
}

func (s *Store) closeAllHandles(markClosed bool) error {
	var toClose []sys.File
	var waitChs []chan struct{}
	s.handleMu.Lock()
	if markClosed {
		s.handlesClosed = true
	}
	for _, oe := range s.opening {
		oe.invalidated = true
		waitChs = append(waitChs, oe.done)
	}
	for id, h := range s.handles {
		delete(s.handles, id)
		if h.inUse == 0 {
			s.idleRemoveLocked(h)
			toClose = append(toClose, h.file)
		} else {
			h.evicting = true
		}
	}
	s.idleHead = nil
	s.idleTail = nil
	s.handleMu.Unlock()

	var firstErr error
	for _, cf := range toClose {
		if err := cf.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, ch := range waitChs {
		<-ch
	}
	return firstErr
}

// PinBlock prevents blockID from being selected for defragmentation until
// UnpinBlock is called an equal number of times. Rejects BlockFree and
// BlockDefragging blocks.
func (s *Store) PinBlock(blockID uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrStoreClosed
	}
	meta, ok := s.blocks[blockID]
	if !ok || meta.State == BlockFree || meta.recycling {
		return ErrInvalidColdLoc
	}
	if meta.State == BlockDefragging {
		return ErrBlockDefragging
	}
	meta.PinnedCount++
	return nil
}

// UnpinBlock decrements the pin count on blockID.
func (s *Store) UnpinBlock(blockID uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if meta, ok := s.blocks[blockID]; ok && meta.PinnedCount > 0 {
		meta.PinnedCount--
	}
}

// PinRunBlocks atomically validates and pins loc.BlockID() and, if loc is a
// Manifest, every DeltaSegment block referenced by that Manifest. If any block
// is BlockFree, BlockDefragging, or has a stale generation/epoch, no pins are
// acquired and an error wrapping ErrInvalidColdLoc is returned.
func (s *Store) PinRunBlocks(loc ColdLoc) ([]uint32, error) {
	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, _, _, isManifest, blockGen := DecodeColdLoc(loc)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrStoreClosed
	}
	meta, ok := s.blocks[blockID]
	if !ok || meta.State == BlockFree || meta.recycling || epochToBlockGen(meta.BlockEpoch) != blockGen {
		return nil, ErrInvalidColdLoc
	}
	if meta.State == BlockDefragging {
		return nil, ErrBlockDefragging
	}

	ids := []uint32{blockID}
	seen := map[uint32]struct{}{blockID: {}}

	if isManifest {
		acct, aok := s.largeRuns[loc]
		if !aok {
			return nil, ErrInvalidColdLoc
		}
		for _, dr := range acct.DeltaRefs {
			dMeta, dok := s.blocks[dr.BlockID]
			if !dok || dMeta.State == BlockFree || dMeta.recycling || dMeta.BlockEpoch != dr.BlockEpoch {
				return nil, ErrInvalidColdLoc
			}
			if dMeta.State == BlockDefragging {
				return nil, ErrBlockDefragging
			}
			if _, dup := seen[dr.BlockID]; !dup {
				seen[dr.BlockID] = struct{}{}
				ids = append(ids, dr.BlockID)
			}
		}
	}

	for _, id := range ids {
		s.blocks[id].PinnedCount++
	}
	return ids, nil
}

// UnpinBlocks decrements the pin count on every block ID in ids.
func (s *Store) UnpinBlocks(ids []uint32) {
	if len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if meta, ok := s.blocks[id]; ok && meta.PinnedCount > 0 {
			meta.PinnedCount--
		}
	}
}

// BlockMetaCopy returns a snapshot of the BlockMeta for blockID, if present.
func (s *Store) BlockMetaCopy(blockID uint32) (BlockMeta, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.blocks[blockID]
	if !ok {
		return BlockMeta{}, false
	}
	return m.BlockMeta, true
}

// pinBlockForRead validates blockID and blockGen under s.mu.RLock() and
// increments its transient read pin count so callers can safely drop s.mu
// before issuing Preads. Callers MUST call unpinBlockForRead(slot) before
// acquiring s.mu again.
func (s *Store) pinBlockForRead(blockID uint32, wantGen uint32) (*blockSlot, uint64, error) {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, 0, ErrStoreClosed
	}
	slot, ok := s.blocks[blockID]
	if !ok || slot.State == BlockFree || slot.recycling || epochToBlockGen(slot.BlockEpoch) != wantGen {
		s.mu.RUnlock()
		return nil, 0, ErrInvalidColdLoc
	}
	epoch := slot.BlockEpoch
	slot.readPins.Add(1)
	s.mu.RUnlock()
	return slot, epoch, nil
}

func (s *Store) unpinBlockForRead(slot *blockSlot) {
	if slot == nil {
		return
	}
	if slot.readPins.Add(-1) == 0 && s.unpinWaiters.Load() > 0 {
		s.unpinMu.Lock()
		s.unpinCond.Broadcast()
		s.unpinMu.Unlock()
	}
}

func (s *Store) unpinBlocksForRead(slots []*blockSlot) {
	for _, slot := range slots {
		s.unpinBlockForRead(slot)
	}
}

// waitBlockReadUnpinned waits until all concurrent off-lock readers have
// finished Preading slot.
//
// the caller must not own s.mu (to avoid stalling unrelated reads while waiting
// for a slow Pread). Caller MUST have already set slot.recycling = true under
// s.mu.Lock() and unlocked s.mu so no new readers can increment slot.readPins.
func (s *Store) waitBlockReadUnpinned(slot *blockSlot) {
	if slot.readPins.Load() == 0 {
		return
	}
	s.unpinWaiters.Add(1)
	defer s.unpinWaiters.Add(-1)
	s.unpinMu.Lock()
	for slot.readPins.Load() > 0 {
		s.unpinCond.Wait()
	}
	s.unpinMu.Unlock()
}

// ActiveBlockID lets the idle timer track the open file without scanning
// the block table.  zero means the store has no open block for writes.
func (s *Store) ActiveBlockID() uint32 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeBlockID
}

// Stats returns a snapshot of block accounting and I/O metrics.
func (s *Store) Stats() StoreStats {
	now := s.nowSec()
	s.mu.RLock()
	var st StoreStats
	for _, m := range s.blocks {
		switch m.State {
		case BlockFree:
			st.FreeBlocks++
		case BlockJumbo:
			st.AllocatedJumboBlocks++
		case BlockSealed, BlockDefragging:
			st.AllocatedColdBlocks++
			st.LiveBytes += int64(m.LiveBytes)
			if m.defragEligible(now) {
				st.DefragEligibleBlocks++
				if m.LiveBytes == 0 {
					st.DefragZeroLiveBlocks++
				}
				st.DefragEligibleNonliveBytes += BlockSize - int64(m.LiveBytes)
				st.DefragOldestEligibleSeconds = max(st.DefragOldestEligibleSeconds, int64(now)-int64(m.CreatedSec))
			}
		case BlockActive:
			if m.LiveBytes > 0 {
				st.AllocatedColdBlocks++
			}
			st.ActiveBlockID = m.BlockID
			st.ActiveBlockLiveBytes = m.LiveBytes
			st.LiveBytes += int64(m.LiveBytes)
		}
	}
	st.NonliveBytes = st.AllocatedColdBlocks*BlockSize - st.LiveBytes
	st.DefraggedBlocks = s.defraggedBlocks
	s.mu.RUnlock()

	s.handleMu.Lock()
	st.OpenHandles = len(s.handles)
	s.handleMu.Unlock()

	st.BytesRead = s.io.BytesRead()
	st.BytesWritten = s.io.BytesWritten()
	st.PreadCount = s.io.PreadCount()
	st.PwriteCount = s.io.PwriteCount()

	s.haltMu.Lock()
	st.Halted = s.halted.Load()
	st.HaltErr = s.haltErrStr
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

// allocateBlockLocked reserves a blockID using FIFO reuse on freeBlocks so
// block epochs wear evenly across the pool.  the caller locks s.mu.
func (s *Store) allocateBlockLocked(state BlockState) (*blockSlot, error) {
	for len(s.freeBlocks) > 0 {
		id := s.freeBlocks[0]
		copy(s.freeBlocks, s.freeBlocks[1:])
		s.freeBlocks = s.freeBlocks[:len(s.freeBlocks)-1]
		meta, ok := s.blocks[id]
		if !ok || meta.State != BlockFree || meta.BlockEpoch >= MaxBlockGen {
			continue
		}
		meta.State = state
		meta.LiveBytes = 0
		meta.tombRetrySec = 0
		meta.CreatedSec = s.nowSec()
		meta.PinnedCount = 0
		meta.OwnerRunID = ulid.ULID{}
		meta.OwnerGen = 0
		meta.clearCachedCRC()
		return meta, nil
	}
	if s.nextBlockID > MaxBlockID {
		return nil, ErrBlockLimitReached
	}
	id := s.nextBlockID
	s.nextBlockID++
	meta := &blockSlot{
		BlockMeta: BlockMeta{
			BlockID:    id,
			State:      state,
			BlockEpoch: 1,
			CreatedSec: s.nowSec(),
			DirSynced:  false,
		},
	}
	s.blocks[id] = meta
	return meta, nil
}

func (s *Store) retireBlockIO(blockID uint32) error {
	s.evictHandle(blockID)
	if err := s.fs.Remove(blockFileName(blockID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return s.latchHalt(err)
	}
	if err := s.io.SyncDir(s.fs); err != nil {
		return s.latchHalt(err)
	}
	return nil
}

func (s *Store) retireBlockCommitLocked(meta *blockSlot, oldEpoch uint64, pruneRunIDs, pruneTombRunIDs []ulid.ULID) {
	if prev := s.recycledMaxEpoch[meta.BlockID]; oldEpoch > prev {
		s.recycledMaxEpoch[meta.BlockID] = oldEpoch
	}
	s.pruneBlockRunsLocked(meta.BlockID, pruneRunIDs)
	s.pruneBlockTombstonesLocked(meta.BlockID, pruneTombRunIDs)
	delete(s.blocks, meta.BlockID)
}

// retireBlockLocked permanently retires a block whose BlockEpoch reached
// MaxBlockGen so its 23-bit BlockGen tag in ColdLoc can never wrap around.
// used during Recover with writeMu locked + s.mu.Lock() on empty/Jumbo blocks
// that have no entries in runBlockIdx or tombBlockIdx.
func (s *Store) retireBlockLocked(meta *blockSlot, oldEpoch uint64) error {
	if err := s.retireBlockIO(meta.BlockID); err != nil {
		return err
	}
	s.retireBlockCommitLocked(meta, oldEpoch, nil, nil)
	return nil
}

// returnUnusedBlockWriteLocked reverts an uncommitted allocation after a
// Pwrite/Fdatasync error. Preserves meta.DirSynced so a subsequent reuse still
// calls SyncDir if the file was never directory-synced.
// the caller locks writeMu and leaves s.mu unlocked.
func (s *Store) returnUnusedBlockWriteLocked(meta *blockSlot) {
	if meta == nil {
		return
	}
	s.mu.Lock()
	oldEpoch := meta.BlockEpoch
	meta.clearCachedCRC()
	meta.State = BlockFree
	meta.LiveBytes = 0
	meta.OwnerRunID = ulid.ULID{}
	meta.OwnerGen = 0
	meta.BlockEpoch++
	if meta.BlockEpoch >= MaxBlockGen {
		meta.recycling = true
		blockID := meta.BlockID
		s.mu.Unlock()
		if err := s.retireBlockIO(blockID); err == nil {
			s.mu.Lock()
			s.retireBlockCommitLocked(meta, oldEpoch, nil, nil)
			s.mu.Unlock()
		} else {
			s.mu.Lock()
			meta.recycling = false
			s.mu.Unlock()
		}
		return
	}
	s.freeBlocks = append(s.freeBlocks, meta.BlockID)
	s.mu.Unlock()
}

// initStandardBlockWriteLocked allocates and initializes a fresh active
// standard write-block, performing all disk I/O off s.mu.
// the caller locks writeMu and leaves s.mu unlocked.
func (s *Store) initStandardBlockWriteLocked() error {
	s.mu.Lock()
	meta, err := s.allocateBlockLocked(BlockActive)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	blockID := meta.BlockID
	blockEpoch := meta.BlockEpoch
	createdSec := meta.CreatedSec
	dirSynced := meta.DirSynced
	s.mu.Unlock()

	h, err := s.acquireHandle(blockID)
	if err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return err
	}
	defer s.releaseHandle(h)

	// Write Page 0 (BlockHeader) + zeroed Page 1 in a single 8 KiB aligned Pwrite
	// so a recycled block never exposes stale Page 1 bytes before its first record.
	initBuf := make([]byte, 2*PageSize)
	encodeBlockHeader(initBuf[:PageSize], BlockHeader{
		Version:    FormatVersion,
		Flags:      0,
		BlockID:    blockID,
		BlockEpoch: blockEpoch,
		CreatedSec: createdSec,
	})
	if err := s.pwriteFull(h.file, initBuf, 0); err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return s.latchHalt(err)
	}
	if !dirSynced {
		if err := s.io.SyncDir(s.fs); err != nil {
			s.returnUnusedBlockWriteLocked(meta)
			return s.latchHalt(err)
		}
		dirSynced = true
	}

	s.mu.Lock()
	meta.DirSynced = dirSynced
	s.activeBlockID = blockID
	s.activeCursor = 1
	s.activeEntries = s.activeEntries[:0]
	s.activeMaxWriteSeq = 0
	s.mu.Unlock()
	return nil
}

// SealActiveBlock writes the variable-length trailing footer to the current
// active standard write-block, flips Page 0's FlagBlockSealed bit, and syncs.
func (s *Store) SealActiveBlock() error {
	return s.sealActiveBlockWithFence(0, false)
}

// SealActiveBlockUpTo flushes only pending tombstones whose WALlsn == 0 or
// WALlsn <= maxWALlsn (leaving any tombstones backed by unsynced WAL records
// buffered in memory) and then seals the active standard write-block.
func (s *Store) SealActiveBlockUpTo(maxWALlsn uint64) error {
	return s.sealActiveBlockWithFence(maxWALlsn, true)
}

func (s *Store) sealActiveBlockWithFence(maxWALlsn uint64, hasLimit bool) (retErr error) {
	if err := s.beginOp(); err != nil {
		s.writeErrors.Add(1)
		return err
	}
	defer s.endOp()
	defer func() {
		if retErr != nil {
			s.writeErrors.Add(1)
		}
	}()

	var flushed []TombstoneEntry
	defer func() {
		s.notifyTombstonesFlushed(flushed)
	}()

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
		return flushed, err
	}
	return flushed, s.sealActiveBlockWriteLocked()
}

func (s *Store) sealBlockIO(
	blockID uint32,
	blockEpoch uint64,
	createdSec uint32,
	activeCursor uint16,
	entries []FooterEntry,
	maxWriteSeq uint64,
) error {
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return err
	}
	defer s.releaseHandle(h)

	footerBuf, footerPages := encodeFooterPages(entries, blockEpoch, maxWriteSeq)
	footerStartPage := BlockPages - int(footerPages)
	if int(activeCursor) > footerStartPage {
		return ErrCorruptData
	}

	// Step 1: Write trailing footer pages and Fdatasync BEFORE flipping Sealed
	// in Page 0 so PowerLossReorderSubset can never observe Sealed=1 without a
	// durable footer.
	if err := s.pwriteFull(h.file, footerBuf, int64(footerStartPage)*PageSize); err != nil {
		return err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return s.latchHalt(err)
	}

	// Step 2: Update Page 0 with FlagBlockSealed and Fdatasync + SyncDir.
	page0 := make([]byte, PageSize)
	encodeBlockHeader(page0, BlockHeader{
		Version:    FormatVersion,
		Flags:      FlagBlockSealed,
		BlockID:    blockID,
		BlockEpoch: blockEpoch,
		CreatedSec: createdSec,
	})
	if err := s.pwriteFull(h.file, page0, 0); err != nil {
		return err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return s.latchHalt(err)
	}
	if err := s.io.SyncDir(s.fs); err != nil {
		return s.latchHalt(err)
	}
	adviseDontNeed(h.file, 0, 0)
	return nil
}

// sealActiveBlockWriteLocked seals the current active block performing all
// disk I/O off s.mu.  the caller locks writeMu and leaves s.mu unlocked.
func (s *Store) sealActiveBlockWriteLocked() error {
	s.mu.Lock()
	if s.activeBlockID == 0 {
		s.mu.Unlock()
		return nil
	}
	meta := s.blocks[s.activeBlockID]
	if meta == nil || meta.State != BlockActive {
		s.activeBlockID = 0
		s.activeCursor = 0
		s.activeEntries = nil
		s.activeMaxWriteSeq = 0
		s.mu.Unlock()
		return nil
	}
	if len(s.activeEntries) == 0 {
		// Nothing written to active block yet; leave unsealed or recycle if needed.
		s.mu.Unlock()
		return nil
	}
	blockID := meta.BlockID
	blockEpoch := meta.BlockEpoch
	createdSec := meta.CreatedSec
	activeCursor := s.activeCursor
	entries := s.activeEntries
	maxWriteSeq := s.activeMaxWriteSeq
	s.mu.Unlock()

	if err := s.sealBlockIO(blockID, blockEpoch, createdSec, activeCursor, entries, maxWriteSeq); err != nil {
		return err
	}

	s.mu.Lock()
	meta.DirSynced = true
	meta.State = BlockSealed
	if meta.LiveBytes < BlockSize/2 {
		s.kickDefrag()
	}
	s.activeBlockID = 0
	s.activeCursor = 0
	s.activeEntries = nil
	s.activeMaxWriteSeq = 0
	s.mu.Unlock()
	return nil
}

// sealActiveBlockLocked is used exclusively during Recover while using
// writeMu + s.mu.Lock().
func (s *Store) sealActiveBlockLocked() error {
	if s.activeBlockID == 0 {
		return nil
	}
	meta := s.blocks[s.activeBlockID]
	if meta == nil || meta.State != BlockActive {
		s.activeBlockID = 0
		s.activeCursor = 0
		s.activeEntries = nil
		s.activeMaxWriteSeq = 0
		return nil
	}
	if len(s.activeEntries) == 0 {
		return nil
	}
	if err := s.sealBlockIO(meta.BlockID, meta.BlockEpoch, meta.CreatedSec, s.activeCursor, s.activeEntries, s.activeMaxWriteSeq); err != nil {
		return err
	}
	meta.DirSynced = true
	meta.State = BlockSealed
	s.activeBlockID = 0
	s.activeCursor = 0
	s.activeEntries = nil
	s.activeMaxWriteSeq = 0
	return nil
}

type batchRecordSpec struct {
	recType        RecordType
	runID          ulid.ULID
	gen            uint32
	flags          uint8
	summary        Summary
	payload        []byte
	normalData     *ColdRunData // when non-nil, encoded directly into batchWriteBuf
	payloadLen     int          // exact encoded length of normalData
	pageCnt        uint16
	countLiveBytes bool
}

type batchRecordResult struct {
	blockID    uint32
	blockEpoch uint64
	pageOff    uint16
	pageCnt    uint16
}

// appendStandardRecordWriteLocked writes one 4 KiB-aligned record into the
// active standard write-block (sealing & rolling if needed) with all disk I/O
// performed off s.mu.  the caller locks writeMu and leaves s.mu unlocked.
func (s *Store) appendStandardRecordWriteLocked(
	recType RecordType,
	runID ulid.ULID,
	gen uint32,
	flags uint8,
	summary *Summary,
	payload []byte,
	countLiveBytes bool,
) (blockID uint32, blockEpoch uint64, pageOff, pageCnt uint16, err error) {
	pageCnt = pagesForBytes(RecordHeaderSize + len(payload))
	// Worst-case a single record must leave room for Page 0 + at least 1 footer page.
	if int(pageCnt) > BlockPages-2 {
		return 0, 0, 0, 0, ErrRunTooLarge
	}

	s.mu.RLock()
	needSeal := false
	if s.activeBlockID != 0 {
		neededFooterPages := footerPagesForEntries(len(s.activeEntries) + 1)
		footerCursor := BlockPages - int(neededFooterPages)
		if int(s.activeCursor)+int(pageCnt) > footerCursor {
			needSeal = true
		}
	}
	hasActive := s.activeBlockID != 0
	s.mu.RUnlock()

	if needSeal {
		if err := s.sealActiveBlockWriteLocked(); err != nil {
			return 0, 0, 0, 0, err
		}
		hasActive = false
	}
	if !hasActive {
		if err := s.initStandardBlockWriteLocked(); err != nil {
			return 0, 0, 0, 0, err
		}
	}

	s.mu.RLock()
	meta := s.blocks[s.activeBlockID]
	blockID = meta.BlockID
	blockEpoch = meta.BlockEpoch
	pageOff = s.activeCursor
	s.mu.RUnlock()

	s.nextWriteSeq++
	writeSeq := s.nextWriteSeq
	frame := encodeRecordFrame(RecordHeader{
		BlockEpoch: blockEpoch,
		RecordType: recType,
		Flags:      flags,
		RunID:      runID,
		Generation: gen,
		Reserved:   0, // single-record write
		WriteSeq:   writeSeq,
		Summary:    *summary,
	}, payload)

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer s.releaseHandle(h)

	if err := s.pwriteFull(h.file, frame, int64(pageOff)*PageSize); err != nil {
		if !errors.Is(err, ErrStoreClosed) {
			// Best-effort cleanup so partial writes (e.g. ENOSPC) never leave
			// torn bytes sitting past activeCursor.
			_ = s.io.Truncate(h.file, int64(pageOff)*PageSize)
		}
		return 0, 0, 0, 0, err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return 0, 0, 0, 0, s.latchHalt(err)
	}
	if recType != RecTombstoneBatch {
		s.runBytes += uint64(len(frame))
	}

	s.mu.Lock()
	s.activeCursor += pageCnt
	s.activeEntries = append(s.activeEntries, FooterEntry{
		RunID:      runID,
		PageOff:    pageOff,
		PageCnt:    pageCnt,
		RecordType: recType,
		Flags:      flags,
		Generation: gen,
		Summary:    *summary,
	})
	if writeSeq > s.activeMaxWriteSeq {
		s.activeMaxWriteSeq = writeSeq
	}
	if countLiveBytes {
		meta.LiveBytes += uint32(pageCnt) * PageSize
	}
	if recType != RecTombstoneBatch {
		if err := s.recordRunBlockLocked(runID, blockID); err != nil {
			s.mu.Unlock()
			return 0, 0, 0, 0, s.latchHalt(err)
		}
	}
	s.mu.Unlock()
	return blockID, blockEpoch, pageOff, pageCnt, nil
}

// flushStandardBatchChunkWriteLocked writes a contiguous slice of records (that
// fit in the current active block) in a single coalesced Pwrite + single
// Fdatasync off s.mu, stamping RecordHeader.Reserved with (startPage<<16)|count
// so crash recovery distinguishes torn uncommitted batches from mid-block bit-rot.
// the caller locks writeMu and leaves s.mu unlocked.
func (s *Store) flushStandardBatchChunkWriteLocked(
	specs []batchRecordSpec,
	onCommitLocked func(blockID uint32, blockEpoch uint64, results []batchRecordResult) error,
) ([]batchRecordResult, error) {
	if len(specs) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	meta := s.blocks[s.activeBlockID]
	blockID := meta.BlockID
	blockEpoch := meta.BlockEpoch
	startPage := s.activeCursor
	s.mu.RUnlock()

	var reserved uint32
	if len(specs) > 1 {
		reserved = packBatchReserved(startPage, uint16(len(specs)))
	}
	batchBuf := s.batchWriteBuf[:0]
	var runPages uint64
	results := make([]batchRecordResult, len(specs))
	writeSeqs := make([]uint64, len(specs))
	curPage := startPage
	for i, sp := range specs {
		s.nextWriteSeq++
		ws := s.nextWriteSeq
		writeSeqs[i] = ws
		hdr := RecordHeader{
			BlockEpoch: blockEpoch,
			RecordType: sp.recType,
			Flags:      sp.flags,
			RunID:      sp.runID,
			Generation: sp.gen,
			Reserved:   reserved,
			WriteSeq:   ws,
			Summary:    sp.summary,
		}
		if sp.normalData != nil {
			var encErr error
			batchBuf, encErr = appendNormalRunRecordFrame(batchBuf, hdr, sp.normalData, sp.payloadLen)
			if encErr != nil {
				return nil, encErr
			}
		} else {
			batchBuf = appendRecordFrame(batchBuf, hdr, sp.payload)
		}
		results[i] = batchRecordResult{
			blockID:    blockID,
			blockEpoch: blockEpoch,
			pageOff:    curPage,
			pageCnt:    sp.pageCnt,
		}
		curPage += sp.pageCnt
		if sp.recType != RecTombstoneBatch {
			runPages += uint64(sp.pageCnt)
		}
	}
	if cap(batchBuf) > coldBatchWriteMaxBytes {
		s.batchWriteBuf = nil
	} else {
		s.batchWriteBuf = batchBuf[:0]
	}

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return nil, err
	}
	defer s.releaseHandle(h)

	if err := s.pwriteFull(h.file, batchBuf, int64(startPage)*PageSize); err != nil {
		if !errors.Is(err, ErrStoreClosed) {
			// Best-effort cleanup so partial writes (e.g. ENOSPC) never leave
			// torn bytes sitting past activeCursor.
			_ = s.io.Truncate(h.file, int64(startPage)*PageSize)
		}
		return nil, err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return nil, s.latchHalt(err)
	}
	s.runBytes += runPages * PageSize

	s.mu.Lock()
	for i, sp := range specs {
		res := results[i]
		s.activeEntries = append(s.activeEntries, FooterEntry{
			RunID:      sp.runID,
			PageOff:    res.pageOff,
			PageCnt:    res.pageCnt,
			RecordType: sp.recType,
			Flags:      sp.flags,
			Generation: sp.gen,
			Summary:    sp.summary,
		})
		if writeSeqs[i] > s.activeMaxWriteSeq {
			s.activeMaxWriteSeq = writeSeqs[i]
		}
		if sp.countLiveBytes {
			meta.LiveBytes += uint32(res.pageCnt) * PageSize
		}
		if sp.recType != RecTombstoneBatch {
			if err := s.recordRunBlockLocked(sp.runID, blockID); err != nil {
				s.mu.Unlock()
				return nil, s.latchHalt(err)
			}
		}
	}
	s.activeCursor = curPage
	if onCommitLocked != nil {
		if err := onCommitLocked(blockID, blockEpoch, results); err != nil {
			s.mu.Unlock()
			return nil, s.latchHalt(err)
		}
	}
	s.mu.Unlock()
	return results, nil
}

// writeJumboBlockWriteLocked allocates and persists a single 4 MiB Jumbo block
// containing payload (len <= JumboUsableBytes) starting at offset PageSize,
// performing all disk I/O off s.mu.
// the caller locks writeMu and leaves s.mu unlocked.
func (s *Store) writeJumboBlockWriteLocked(
	runID ulid.ULID,
	gen uint32,
	spanSeq, spanCount uint16,
	payload []byte,
) (SegmentEntry, BlockRef, error) {
	if len(payload) > JumboUsableBytes {
		return SegmentEntry{}, BlockRef{}, ErrRunTooLarge
	}

	s.mu.Lock()
	meta, err := s.allocateBlockLocked(BlockJumbo)
	if err != nil {
		s.mu.Unlock()
		return SegmentEntry{}, BlockRef{}, err
	}
	meta.OwnerRunID = runID
	meta.OwnerGen = gen
	blockID := meta.BlockID
	blockEpoch := meta.BlockEpoch
	createdSec := meta.CreatedSec
	dirSynced := meta.DirSynced
	s.mu.Unlock()

	h, err := s.acquireHandle(blockID)
	if err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return SegmentEntry{}, BlockRef{}, err
	}
	defer s.releaseHandle(h)

	// Build 4 KiB-aligned buffer containing Page 0 + aligned payload.
	alignedPayloadLen := alignUpPage(len(payload))
	if len(payload) == 0 {
		alignedPayloadLen = 0
	}
	fullBuf := make([]byte, PageSize+alignedPayloadLen)
	encodeBlockHeader(fullBuf[:PageSize], BlockHeader{
		Version:       FormatVersion,
		Flags:         FlagBlockJumbo,
		BlockID:       blockID,
		BlockEpoch:    blockEpoch,
		CreatedSec:    createdSec,
		RunID:         runID,
		Generation:    gen,
		StepSpanSeq:   spanSeq,
		StepSpanCount: spanCount,
		PayloadLen:    uint32(len(payload)),
		PayloadCRC32C: crc32c(payload),
	})
	copy(fullBuf[PageSize:], payload)

	if err := s.pwriteFull(h.file, fullBuf, 0); err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return SegmentEntry{}, BlockRef{}, err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return SegmentEntry{}, BlockRef{}, s.latchHalt(err)
	}
	s.runBytes += uint64(len(fullBuf))
	if !dirSynced {
		if err := s.io.SyncDir(s.fs); err != nil {
			s.returnUnusedBlockWriteLocked(meta)
			return SegmentEntry{}, BlockRef{}, s.latchHalt(err)
		}
		dirSynced = true
	}
	adviseDontNeed(h.file, 0, 0)

	s.mu.Lock()
	meta.DirSynced = dirSynced
	meta.LiveBytes = uint32(PageSize + alignedPayloadLen)
	s.mu.Unlock()

	flags := SegFlagJumbo
	if spanSeq > 0 {
		flags |= SegFlagSpanCont
	}
	seg := SegmentEntry{
		BlockID:    blockID,
		PageOff:    1,
		PageCnt:    uint16(alignedPayloadLen / PageSize),
		Flags:      flags,
		BlockEpoch: blockEpoch,
	}
	ref := BlockRef{BlockID: blockID, BlockEpoch: blockEpoch}
	return seg, ref, nil
}

// recycleBlockIO persists the incremented BlockFree Page 0 header BEFORE
// shrinking the file to PageSize, ordering:
//  1. Pwrite(page0, 0)
//  2. Fdatasync()  -- Page 0 (Flags=0, BlockEpoch=newEpoch) durable first
//  3. Truncate(PageSize)
//  4. Fdatasync()  -- shrunk length durable
//
// This prevents PowerLossReorderSubset from persisting Truncate(PageSize)
// while Page 0 still carries FlagBlockSealed or FlagBlockJumbo.
func (s *Store) recycleBlockIO(blockID uint32, newEpoch uint64) error {
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return err
	}
	defer s.releaseHandle(h)

	page0 := make([]byte, PageSize)
	encodeBlockHeader(page0, BlockHeader{
		Version:    FormatVersion,
		Flags:      0,
		BlockID:    blockID,
		BlockEpoch: newEpoch,
		CreatedSec: 0,
	})
	if err := s.pwriteFull(h.file, page0, 0); err != nil {
		return err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return s.latchHalt(err)
	}
	if err := s.io.Truncate(h.file, PageSize); err != nil {
		return s.latchHalt(err)
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return s.latchHalt(err)
	}
	adviseDontNeed(h.file, 0, 0)
	return nil
}

// freeJumboBlockWriteLocked recycles a Jumbo block that a failed write
// allocated and no Manifest references.  a block that a reader still uses
// goes to recycleQueue instead, so this never waits for a reader.
// the caller locks writeMu and does not lock s.mu.
func (s *Store) freeJumboBlockWriteLocked(ref BlockRef) error {
	s.mu.Lock()
	meta, ok := s.blocks[ref.BlockID]
	if !ok || meta.State != BlockJumbo || meta.BlockEpoch != ref.BlockEpoch || meta.recycling {
		s.mu.Unlock()
		return nil
	}
	meta.clearCachedCRC()
	meta.recycling = true
	if meta.readPins.Load() > 0 || meta.PinnedCount > 0 {
		s.recycleQueue = append(s.recycleQueue, meta)
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	if _, err := s.recycleClaimedBlock(meta, nil, nil); err != nil {
		s.mu.Lock()
		s.recycleQueue = append(s.recycleQueue, meta)
		s.mu.Unlock()
		return err
	}
	return nil
}

// queueJumboRecycleLocked marks a freed Jumbo block as recycling, so no new
// reader can pin it, and adds it to recycleQueue.  the block stays BlockJumbo
// until recycleQueuedBlocks rewrites it, so a crash before that leaves an
// orphan Jumbo that Recover reclaims.  the caller locks s.mu.
func (s *Store) queueJumboRecycleLocked(ref BlockRef) {
	meta, ok := s.blocks[ref.BlockID]
	if !ok || meta.State != BlockJumbo || meta.BlockEpoch != ref.BlockEpoch || meta.recycling {
		return
	}
	meta.clearCachedCRC()
	meta.recycling = true
	s.recycleQueue = append(s.recycleQueue, meta)
}

// RecycleFreedBlocks recycles the Jumbo blocks that flushed tombstones and
// AppendDelta compaction freed, and returns how many it recycled.  it skips a
// block that a reader still uses and does not take writeMu, so writes,
// deletes and tombstone flushes never wait for it.  a freed block stays
// allocated until a call recycles it, and DefragOneBlock and Close also call
// it.
func (s *Store) RecycleFreedBlocks() (int, error) {
	if err := s.beginOp(); err != nil {
		return 0, err
	}
	defer s.endOp()
	return s.recycleQueuedBlocks()
}

// recycleQueuedBlocks recycles every queued block with no read pins and keeps
// the others queued.  it takes each block out of recycleQueue under s.mu, so
// two callers never recycle the same block.
func (s *Store) recycleQueuedBlocks() (int, error) {
	s.mu.Lock()
	if len(s.recycleQueue) == 0 {
		s.mu.Unlock()
		return 0, nil
	}
	if err := s.checkWritableLocked(); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	var ready []*blockSlot
	kept := s.recycleQueue[:0]
	for _, meta := range s.recycleQueue {
		if meta.readPins.Load() == 0 && meta.PinnedCount == 0 {
			ready = append(ready, meta)
		} else {
			kept = append(kept, meta)
		}
	}
	clear(s.recycleQueue[len(kept):])
	s.recycleQueue = kept
	s.mu.Unlock()

	for i, meta := range ready {
		if _, err := s.recycleClaimedBlock(meta, nil, nil); err != nil {
			s.mu.Lock()
			s.recycleQueue = append(s.recycleQueue, ready[i:]...)
			s.mu.Unlock()
			return i, err
		}
	}
	return len(ready), nil
}

// recycleClaimedBlock writes a free page 0 with the next epoch to a block
// that is marked recycling and has no read pins, truncates it, prunes any
// indexed run/tombstone ownership entries for the block, and returns it to
// freeBlocks (or retires it on MaxBlockGen). On error the block stays marked
// recycling and is not reused. The caller does not lock s.mu.
func (s *Store) recycleClaimedBlock(meta *blockSlot, pruneRunIDs, pruneTombRunIDs []ulid.ULID) (uint64, error) {
	// Clear cached CRC before recycleBlockIO touches disk so a failed recycle
	// that restores BlockSealed with the old BlockEpoch never reuses stale CRC.
	s.mu.Lock()
	meta.clearCachedCRC()
	blockID := meta.BlockID
	oldEpoch := meta.BlockEpoch
	s.mu.Unlock()
	newEpoch := oldEpoch + 1

	if err := s.recycleBlockIO(blockID, newEpoch); err != nil {
		return 0, err
	}

	if newEpoch >= MaxBlockGen {
		if err := s.retireBlockIO(blockID); err != nil {
			return 0, err
		}
		s.mu.Lock()
		meta.recycling = false
		s.retireBlockCommitLocked(meta, oldEpoch, pruneRunIDs, pruneTombRunIDs)
		s.mu.Unlock()
		return newEpoch, nil
	}

	s.mu.Lock()
	if prev := s.recycledMaxEpoch[blockID]; oldEpoch > prev {
		s.recycledMaxEpoch[blockID] = oldEpoch
	}
	s.pruneBlockRunsLocked(blockID, pruneRunIDs)
	s.pruneBlockTombstonesLocked(blockID, pruneTombRunIDs)
	meta.BlockEpoch = newEpoch
	meta.State = BlockFree
	meta.LiveBytes = 0
	meta.CreatedSec = 0
	meta.PinnedCount = 0
	meta.OwnerRunID = ulid.ULID{}
	meta.OwnerGen = 0
	meta.clearCachedCRC()
	meta.recycling = false
	s.freeBlocks = append(s.freeBlocks, blockID)
	s.mu.Unlock()
	return newEpoch, nil
}

// recycleBlockLocked is used exclusively during Recover while using
// writeMu + s.mu.Lock() on empty unsealed blocks or orphan Jumbo blocks
// (neither of which have entries in runBlockIdx or tombBlockIdx).
func (s *Store) recycleBlockLocked(meta *blockSlot) (uint64, error) {
	meta.clearCachedCRC()
	oldEpoch := meta.BlockEpoch
	newEpoch := oldEpoch + 1

	if err := s.recycleBlockIO(meta.BlockID, newEpoch); err != nil {
		return 0, err
	}

	if prev := s.recycledMaxEpoch[meta.BlockID]; oldEpoch > prev {
		s.recycledMaxEpoch[meta.BlockID] = oldEpoch
	}

	if newEpoch >= MaxBlockGen {
		if err := s.retireBlockLocked(meta, oldEpoch); err != nil {
			return 0, err
		}
		return newEpoch, nil
	}

	meta.BlockEpoch = newEpoch
	meta.State = BlockFree
	meta.LiveBytes = 0
	meta.CreatedSec = 0
	meta.PinnedCount = 0
	meta.OwnerRunID = ulid.ULID{}
	meta.OwnerGen = 0
	s.freeBlocks = append(s.freeBlocks, meta.BlockID)
	return newEpoch, nil
}

func (s *Store) hasOtherRunBlocksLocked(excludeID uint32) bool {
	for id, m := range s.blocks {
		if id == excludeID {
			continue
		}
		switch m.State {
		case BlockSealed, BlockDefragging:
			return true
		case BlockActive:
			for _, e := range s.activeEntries {
				if e.RecordType != RecTombstoneBatch {
					return true
				}
			}
		}
	}
	return false
}

func (s *Store) lookupLargeRunByDeltaLocked(runID ulid.ULID, blockID uint32, blockEpoch uint64, pageOff uint16) (ColdLoc, uint32, bool) {
	var bestLoc ColdLoc
	var bestGen uint32
	var found bool
	for loc, acct := range s.largeRuns {
		if acct.RunID != runID {
			continue
		}
		for _, dr := range acct.DeltaRefs {
			if dr.BlockID == blockID && dr.BlockEpoch == blockEpoch && dr.PageOff == pageOff {
				if !found || acct.Generation > bestGen {
					bestLoc = loc
					bestGen = acct.Generation
					found = true
				}
				break
			}
		}
	}
	return bestLoc, bestGen, found
}

func (s *Store) resetLargeRunsLocked() {
	s.largeRuns = make(map[ColdLoc]*largeRunAccounting)
	s.jumboRefCount = make(map[BlockRef]int)
	s.deltaRefCount = make(map[deltaRefKey]int)
}

func (s *Store) incLargeRunRefsLocked(acct *largeRunAccounting) {
	if acct == nil {
		return
	}
	for _, jb := range acct.JumboBlocks {
		s.jumboRefCount[jb]++
	}
	for _, dr := range acct.DeltaRefs {
		k := deltaRefKey{blockID: dr.BlockID, blockEpoch: dr.BlockEpoch, pageOff: dr.PageOff}
		s.deltaRefCount[k]++
	}
}

func (s *Store) decLargeRunRefsLocked(acct *largeRunAccounting) {
	if acct == nil {
		return
	}
	for _, jb := range acct.JumboBlocks {
		if n := s.jumboRefCount[jb] - 1; n <= 0 {
			delete(s.jumboRefCount, jb)
		} else {
			s.jumboRefCount[jb] = n
		}
	}
	for _, dr := range acct.DeltaRefs {
		k := deltaRefKey{blockID: dr.BlockID, blockEpoch: dr.BlockEpoch, pageOff: dr.PageOff}
		if n := s.deltaRefCount[k] - 1; n <= 0 {
			delete(s.deltaRefCount, k)
		} else {
			s.deltaRefCount[k] = n
		}
	}
}

func (s *Store) putLargeRunLocked(loc ColdLoc, acct *largeRunAccounting) {
	if prev, ok := s.largeRuns[loc]; ok {
		s.decLargeRunRefsLocked(prev)
	}
	s.largeRuns[loc] = acct
	s.incLargeRunRefsLocked(acct)
}

func (s *Store) deleteLargeRunLocked(loc ColdLoc) (*largeRunAccounting, bool) {
	acct, ok := s.largeRuns[loc]
	if !ok {
		return nil, false
	}
	delete(s.largeRuns, loc)
	s.decLargeRunRefsLocked(acct)
	return acct, true
}

func (s *Store) isJumboReferencedElsewhereLocked(ref BlockRef, excludeLoc ColdLoc) bool {
	total := s.jumboRefCount[ref]
	if total == 0 {
		return false
	}
	selfRefs := 0
	if acct, ok := s.largeRuns[excludeLoc]; ok {
		for _, jb := range acct.JumboBlocks {
			if jb == ref {
				selfRefs++
			}
		}
		if peer := acct.relocPeer; peer != 0 && peer != excludeLoc {
			if peerAcct, pok := s.largeRuns[peer]; pok {
				for _, jb := range peerAcct.JumboBlocks {
					if jb == ref {
						selfRefs++
					}
				}
			}
		}
	}
	return total > selfRefs
}

func (s *Store) isJumboReferencedAnyLocked(ref BlockRef) bool {
	return s.jumboRefCount[ref] > 0
}

func (s *Store) isDeltaReferencedAnyLocked(dr deltaBlockRef) bool {
	return s.deltaRefCount[deltaRefKey{blockID: dr.BlockID, blockEpoch: dr.BlockEpoch, pageOff: dr.PageOff}] > 0
}

func (s *Store) isDeltaReferencedElsewhereLocked(dr deltaBlockRef, excludeLoc ColdLoc) bool {
	k := deltaRefKey{blockID: dr.BlockID, blockEpoch: dr.BlockEpoch, pageOff: dr.PageOff}
	total := s.deltaRefCount[k]
	if total == 0 {
		return false
	}
	selfRefs := 0
	if acct, ok := s.largeRuns[excludeLoc]; ok {
		for _, other := range acct.DeltaRefs {
			if other.BlockID == dr.BlockID && other.BlockEpoch == dr.BlockEpoch && other.PageOff == dr.PageOff {
				selfRefs++
			}
		}
		if peer := acct.relocPeer; peer != 0 && peer != excludeLoc {
			if peerAcct, pok := s.largeRuns[peer]; pok {
				for _, other := range peerAcct.DeltaRefs {
					if other.BlockID == dr.BlockID && other.BlockEpoch == dr.BlockEpoch && other.PageOff == dr.PageOff {
						selfRefs++
					}
				}
			}
		}
	}
	return total > selfRefs
}

func (s *Store) kickDefrag() {
	select {
	case s.defragKick <- struct{}{}:
	default:
	}
}

func (s *Store) decreaseLiveBytesLocked(meta *blockSlot, pageCnt uint16) {
	before := meta.LiveBytes
	delta := uint32(pageCnt) * PageSize
	if delta >= meta.LiveBytes {
		meta.LiveBytes = 0
	} else {
		meta.LiveBytes -= delta
	}
	// a hint for every deleted record would make the worker scan
	// the block table again while the same block waits for defrag.
	if meta.State == BlockSealed && before >= BlockSize/2 && meta.LiveBytes < BlockSize/2 {
		s.kickDefrag()
	}
}

func (s *Store) decLiveBytesLocked(blockID uint32, blockGen uint32, pageCnt uint16) {
	meta, ok := s.blocks[blockID]
	if !ok || epochToBlockGen(meta.BlockEpoch) != blockGen {
		return
	}
	s.decreaseLiveBytesLocked(meta, pageCnt)
}

func (s *Store) decLiveBytesByEpochLocked(blockID uint32, blockEpoch uint64, pageCnt uint16) {
	meta, ok := s.blocks[blockID]
	if !ok || meta.BlockEpoch != blockEpoch {
		return
	}
	s.decreaseLiveBytesLocked(meta, pageCnt)
}

// WriteRun persists data into the cold tier using Layout 1 (RecNormalRun) when
// total size <= 256 KiB and no single step exceeds 256 KiB, or Layout 2
// (RecManifest + Jumbo blocks, supporting multi-block spanned steps up to
// MaxStepBytes = 16 MiB) otherwise.
func (s *Store) WriteRun(data *ColdRunData) (ColdLoc, error) {
	return s.WriteRunCounted(data, nil)
}

// finishRunWrite samples runBytes under writeMu so another flush or defrag
// cannot add bytes to this write.  a failed batch can have durable pages.
func (s *Store) finishRunWrite(before uint64, counter *atomic.Uint64) {
	written := s.runBytes - before
	s.writeMu.Unlock()
	if counter != nil && written != 0 {
		counter.Add(written)
	}
}

// WriteRunCounted adds the byte size of each run page synced by WriteRun to counter.
func (s *Store) WriteRunCounted(data *ColdRunData, counter *atomic.Uint64) (_ ColdLoc, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordFlushOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return 0, err
	}
	defer s.endOp()

	if data == nil {
		return 0, ErrCorruptData
	}
	useNormal, err := shouldUseNormalRun(data)
	if err != nil {
		return 0, err
	}

	var payloadLen int
	if useNormal {
		payloadLen, err = normalRunPayloadSize(data)
		if err != nil {
			return 0, err
		}
	}

	s.writeMu.Lock()
	defer s.finishRunWrite(s.runBytes, counter)
	if err := s.checkWritable(); err != nil {
		return 0, err
	}

	if useNormal {
		pageCnt := pagesForBytes(RecordHeaderSize + payloadLen)
		if int(pageCnt) > BlockPages-2 {
			return 0, ErrRunTooLarge
		}
		s.mu.RLock()
		needSeal := false
		if s.activeBlockID != 0 {
			neededFooterPages := footerPagesForEntries(len(s.activeEntries) + 1)
			footerCursor := BlockPages - int(neededFooterPages)
			if int(s.activeCursor)+int(pageCnt) > footerCursor {
				needSeal = true
			}
		}
		hasActive := s.activeBlockID != 0
		s.mu.RUnlock()
		if needSeal {
			if err := s.sealActiveBlockWriteLocked(); err != nil {
				return 0, err
			}
			hasActive = false
		}
		if !hasActive {
			if err := s.initStandardBlockWriteLocked(); err != nil {
				return 0, err
			}
		}
		var spec [1]batchRecordSpec
		spec[0] = batchRecordSpec{
			recType:        RecNormalRun,
			runID:          data.RunID,
			gen:            data.Generation,
			summary:        data.Summary,
			normalData:     data,
			payloadLen:     payloadLen,
			pageCnt:        pageCnt,
			countLiveBytes: true,
		}
		results, err := s.flushStandardBatchChunkWriteLocked(spec[:], nil)
		if err != nil {
			return 0, err
		}
		res := results[0]
		return EncodeColdLoc(res.blockID, res.pageOff, res.pageCnt, false, epochToBlockGen(res.blockEpoch)), nil
	}

	return s.writeManifestRunWriteLocked(data)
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

type stagedOldBlock struct {
	blockID  uint32
	blockGen uint32
	pageCnt  uint16
}

// WriteBatch persists a mixed sequence of new runs and incremental deltas in
// exact input order, coalescing Layout 1 RecNormalRun writes (both new runs and
// normal-run deltas that remain within NormalRunMaxBytes) into contiguous 4 KiB-
// aligned Pwrites with a single Fdatasync per chunk (up to 1 MiB or active block
// capacity).
//
// For each staged normal-run delta, the superseded old block's LiveBytes is
// decremented atomically under s.mu ONLY after the chunk's Pwrite + Fdatasync
// succeeds. Large runs (Manifest + Jumbo), normal-run promotions to Manifest,
// and Manifest deltas flush any pending staged normal-run chunk first and write
// their Manifest/Jumbo records cleanly.
//
// Each Delta in ops must reference a distinct live OldLoc. If a Delta's OldLoc
// is stale or invalid (ErrInvalidColdLoc), that item is skipped (leaving its
// returned ColdLoc == 0 without decrementing any LiveBytes) so valid items in
// the same batch are still persisted; WriteBatch returns ErrInvalidColdLoc if no
// more severe error occurred. On any other mid-batch error, every non-zero entry
// in the returned locs slice is guaranteed Fdatasync-durable on disk while zero
// entries were not committed.
func (s *Store) WriteBatch(ops []BatchWriteOp) ([]ColdLoc, error) {
	return s.WriteBatchCounted(ops, nil)
}

// WriteBatchCounted adds the byte size of each run page synced by WriteBatch to counter.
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

	// Manifest compaction queues old Jumbo blocks; recycle them after writeMu
	// is released so other writers do not wait for that I/O.
	var queuedFrees bool
	defer func() {
		if queuedFrees {
			_, _ = s.recycleQueuedBlocks()
		}
	}()

	s.writeMu.Lock()
	defer s.finishRunWrite(s.runBytes, counter)
	if err := s.checkWritable(); err != nil {
		return locs, err
	}

	var (
		stagedSpecs   []batchRecordSpec
		stagedIdxs    []int
		stagedOldDecs []stagedOldBlock
		seenOldLocs   map[ColdLoc]struct{}
		batchBytes    int
		batchPages    uint16
		firstInvalid  error
	)

	flushStaged := func() error {
		if len(stagedSpecs) == 0 {
			return nil
		}
		var onCommit func(uint32, uint64, []batchRecordResult) error
		if len(stagedOldDecs) > 0 {
			oldDecs := stagedOldDecs
			onCommit = func(_ uint32, _ uint64, _ []batchRecordResult) error {
				for _, od := range oldDecs {
					s.decLiveBytesLocked(od.blockID, od.blockGen, od.pageCnt)
				}
				return nil
			}
		}
		results, err := s.flushStandardBatchChunkWriteLocked(stagedSpecs, onCommit)
		if err != nil {
			return err
		}
		for i, res := range results {
			locs[stagedIdxs[i]] = EncodeColdLoc(res.blockID, res.pageOff, res.pageCnt, false, epochToBlockGen(res.blockEpoch))
		}
		stagedSpecs = stagedSpecs[:0]
		stagedIdxs = stagedIdxs[:0]
		stagedOldDecs = stagedOldDecs[:0]
		batchBytes = 0
		batchPages = 0
		return nil
	}

	stageNormalRun := func(idx int, data *ColdRunData, payloadLen int, pageCnt uint16, oldDec *stagedOldBlock) error {
		frameBytes := int(pageCnt) * PageSize
		if len(stagedSpecs) > 0 && batchBytes+frameBytes > coldBatchWriteMaxBytes {
			if err := flushStaged(); err != nil {
				return err
			}
		}

		s.mu.RLock()
		activeID := s.activeBlockID
		activeCursor := s.activeCursor
		activeEntryCnt := len(s.activeEntries)
		s.mu.RUnlock()

		if activeID != 0 {
			neededFooterPages := footerPagesForEntries(activeEntryCnt + len(stagedSpecs) + 1)
			footerCursor := BlockPages - int(neededFooterPages)
			if int(activeCursor)+int(batchPages)+int(pageCnt) > footerCursor {
				if err := flushStaged(); err != nil {
					return err
				}
				if err := s.sealActiveBlockWriteLocked(); err != nil {
					return err
				}
				activeID = 0
			}
		}
		if activeID == 0 {
			if err := s.initStandardBlockWriteLocked(); err != nil {
				return err
			}
		}

		stagedSpecs = append(stagedSpecs, batchRecordSpec{
			recType:        RecNormalRun,
			runID:          data.RunID,
			gen:            data.Generation,
			summary:        data.Summary,
			normalData:     data,
			payloadLen:     payloadLen,
			pageCnt:        pageCnt,
			countLiveBytes: true,
		})
		stagedIdxs = append(stagedIdxs, idx)
		if oldDec != nil {
			stagedOldDecs = append(stagedOldDecs, *oldDec)
		}
		batchBytes += frameBytes
		batchPages += pageCnt
		return nil
	}

	for i := range ops {
		op := ops[i]
		if (op.Run == nil) == (op.Delta == nil) {
			if fErr := flushStaged(); fErr != nil {
				return locs, fErr
			}
			return locs, ErrCorruptData
		}

		if op.Run != nil {
			data := op.Run
			useNormal, err := shouldUseNormalRun(data)
			if err != nil {
				if fErr := flushStaged(); fErr != nil {
					return locs, fErr
				}
				return locs, err
			}
			if !useNormal {
				if err := flushStaged(); err != nil {
					return locs, err
				}
				loc, err := s.writeManifestRunWriteLocked(data)
				if err != nil {
					return locs, err
				}
				locs[i] = loc
				continue
			}

			payloadLen, err := normalRunPayloadSize(data)
			if err != nil {
				if fErr := flushStaged(); fErr != nil {
					return locs, fErr
				}
				return locs, err
			}
			pageCnt := pagesForBytes(RecordHeaderSize + payloadLen)
			if int(pageCnt) > BlockPages-2 {
				if fErr := flushStaged(); fErr != nil {
					return locs, fErr
				}
				return locs, ErrRunTooLarge
			}
			if err := stageNormalRun(i, data, payloadLen, pageCnt, nil); err != nil {
				return locs, err
			}
			continue
		}

		d := op.Delta
		if d.OldLoc.IsZero() {
			if firstInvalid == nil {
				firstInvalid = ErrInvalidColdLoc
			}
			continue
		}
		if seenOldLocs == nil {
			seenOldLocs = make(map[ColdLoc]struct{}, len(ops))
		}
		if _, dup := seenOldLocs[d.OldLoc]; dup {
			if firstInvalid == nil {
				firstInvalid = ErrInvalidColdLoc
			}
			continue
		}
		seenOldLocs[d.OldLoc] = struct{}{}
		for _, st := range d.NewSteps {
			if len(st.Data) > MaxStepBytes {
				if fErr := flushStaged(); fErr != nil {
					return locs, fErr
				}
				return locs, ErrStepTooLarge
			}
		}

		oldBlockID, oldPageOff, oldPageCnt, isManifest, oldBlockGen := DecodeColdLoc(d.OldLoc)
		s.mu.RLock()
		if err := s.checkWritableLocked(); err != nil {
			s.mu.RUnlock()
			return locs, err
		}
		oldMeta, ok := s.blocks[oldBlockID]
		if !ok || oldMeta.State == BlockFree || oldMeta.recycling || epochToBlockGen(oldMeta.BlockEpoch) != oldBlockGen {
			s.mu.RUnlock()
			if firstInvalid == nil {
				firstInvalid = ErrInvalidColdLoc
			}
			continue
		}
		oldBlockEpoch := oldMeta.BlockEpoch
		// Defrag recycles blocks without writeMu, so pin oldMeta while reading
		// the old record off s.mu.
		oldMeta.readPins.Add(1)
		s.mu.RUnlock()

		if !isManifest {
			runData, err := s.readNormalRun(oldBlockID, oldBlockEpoch, oldPageOff, oldPageCnt)
			s.unpinBlockForRead(oldMeta)
			if err != nil {
				if errors.Is(err, ErrInvalidColdLoc) {
					if firstInvalid == nil {
						firstInvalid = err
					}
					continue
				}
				if fErr := flushStaged(); fErr != nil {
					return locs, fErr
				}
				return locs, err
			}
			runData.Generation = d.NewGen
			runData.Summary = d.Summary
			runData.MetaBytes = d.UpdatedMeta
			if d.UpdatedDefers != nil {
				runData.DeferBytes = d.UpdatedDefers
			}
			for _, st := range d.NewSteps {
				runData.Steps = append(runData.Steps, st)
				runData.StackIDs = append(runData.StackIDs, st.ID)
			}
			useNormal, err := shouldUseNormalRun(runData)
			if err != nil {
				if fErr := flushStaged(); fErr != nil {
					return locs, fErr
				}
				return locs, err
			}
			if useNormal {
				payloadLen, err := normalRunPayloadSize(runData)
				if err != nil {
					if fErr := flushStaged(); fErr != nil {
						return locs, fErr
					}
					return locs, err
				}
				pageCnt := pagesForBytes(RecordHeaderSize + payloadLen)
				if int(pageCnt) > BlockPages-2 {
					if fErr := flushStaged(); fErr != nil {
						return locs, fErr
					}
					return locs, ErrRunTooLarge
				}
				oldDec := stagedOldBlock{
					blockID:  oldBlockID,
					blockGen: oldBlockGen,
					pageCnt:  oldPageCnt,
				}
				if err := stageNormalRun(i, runData, payloadLen, pageCnt, &oldDec); err != nil {
					return locs, err
				}
			} else {
				if err := flushStaged(); err != nil {
					return locs, err
				}
				newLoc, err := s.writeManifestRunWriteLocked(runData)
				if err != nil {
					return locs, err
				}
				s.mu.Lock()
				s.decLiveBytesLocked(oldBlockID, oldBlockGen, oldPageCnt)
				s.mu.Unlock()
				locs[i] = newLoc
			}
			continue
		}

		// Manifest incremental delta path.
		oldMan, err := s.readManifest(oldBlockID, oldBlockEpoch, oldPageOff, oldPageCnt)
		s.unpinBlockForRead(oldMeta)
		if err != nil {
			if errors.Is(err, ErrInvalidColdLoc) {
				if firstInvalid == nil {
					firstInvalid = err
				}
				continue
			}
			if fErr := flushStaged(); fErr != nil {
				return locs, fErr
			}
			return locs, err
		}
		if err := flushStaged(); err != nil {
			return locs, err
		}
		newLoc, didQueueFrees, err := s.appendManifestDeltaWriteLocked(
			d.OldLoc, oldBlockID, oldBlockGen, oldPageCnt, oldMan,
			d.NewGen, d.UpdatedMeta, d.UpdatedDefers, d.NewSteps, d.Summary,
		)
		if didQueueFrees {
			queuedFrees = true
		}
		if err != nil {
			if errors.Is(err, ErrInvalidColdLoc) {
				if firstInvalid == nil {
					firstInvalid = err
				}
				continue
			}
			return locs, err
		}
		locs[i] = newLoc
	}

	if err := flushStaged(); err != nil {
		return locs, err
	}
	return locs, firstInvalid
}

// AppendDeltasBatch persists multiple incremental cold deltas using the same
// 1 MiB coalesced batching as WriteBatch (1 Fdatasync per 1 MiB for normal-run
// deltas). See WriteBatch for exact ordering, LiveBytes, and partial-failure
// semantics.
func (s *Store) AppendDeltasBatch(deltas []ColdDeltaWrite) ([]ColdLoc, error) {
	if len(deltas) == 0 {
		return nil, nil
	}
	ops := make([]BatchWriteOp, len(deltas))
	for i := range deltas {
		ops[i].Delta = &deltas[i]
	}
	return s.WriteBatch(ops)
}

// WriteRunsBatch persists multiple cold runs using coalesced 4 KiB-aligned
// writes and a single Fdatasync per contiguous batch (up to 1 MiB or active
// block capacity, flushing early when either limit is reached).
//
// Large runs (Manifest + Jumbo blocks) flush any pending normal-run batch first
// and write their Jumbo/Manifest records cleanly. On a mid-batch error, every
// non-zero entry in the returned locs slice is guaranteed Fdatasync-durable on
// disk while zero entries were not committed.
func (s *Store) WriteRunsBatch(runs []*ColdRunData) (_ []ColdLoc, retErr error) {
	if len(runs) == 0 {
		return nil, nil
	}
	start := s.clock.MonoNow()
	defer func() { s.recordFlushOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	locs := make([]ColdLoc, len(runs))

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.checkWritable(); err != nil {
		return locs, err
	}

	var (
		stagedSpecs []batchRecordSpec
		stagedIdxs  []int
		batchBytes  int
		batchPages  uint16
	)

	flushStaged := func() error {
		if len(stagedSpecs) == 0 {
			return nil
		}
		results, err := s.flushStandardBatchChunkWriteLocked(stagedSpecs, nil)
		if err != nil {
			return err
		}
		for i, res := range results {
			locs[stagedIdxs[i]] = EncodeColdLoc(res.blockID, res.pageOff, res.pageCnt, false, epochToBlockGen(res.blockEpoch))
		}
		stagedSpecs = stagedSpecs[:0]
		stagedIdxs = stagedIdxs[:0]
		batchBytes = 0
		batchPages = 0
		return nil
	}

	for i, data := range runs {
		if data == nil {
			if err := flushStaged(); err != nil {
				return locs, err
			}
			return locs, ErrCorruptData
		}
		useNormal, err := shouldUseNormalRun(data)
		if err != nil {
			_ = flushStaged()
			return locs, err
		}
		if !useNormal {
			if err := flushStaged(); err != nil {
				return locs, err
			}
			loc, err := s.writeManifestRunWriteLocked(data)
			if err != nil {
				return locs, err
			}
			locs[i] = loc
			continue
		}

		payloadLen, err := normalRunPayloadSize(data)
		if err != nil {
			_ = flushStaged()
			return locs, err
		}
		pageCnt := pagesForBytes(RecordHeaderSize + payloadLen)
		if int(pageCnt) > BlockPages-2 {
			_ = flushStaged()
			return locs, ErrRunTooLarge
		}
		frameBytes := int(pageCnt) * PageSize

		// Early-flush staged batch if appending this run exceeds our bounded
		// 1 MiB write buffer cap.
		if len(stagedSpecs) > 0 && batchBytes+frameBytes > coldBatchWriteMaxBytes {
			if err := flushStaged(); err != nil {
				return locs, err
			}
		}

		// Seal and roll active block if this run + footer growth won't fit.
		s.mu.RLock()
		activeID := s.activeBlockID
		activeCursor := s.activeCursor
		activeEntryCnt := len(s.activeEntries)
		s.mu.RUnlock()

		if activeID != 0 {
			neededFooterPages := footerPagesForEntries(activeEntryCnt + len(stagedSpecs) + 1)
			footerCursor := BlockPages - int(neededFooterPages)
			if int(activeCursor)+int(batchPages)+int(pageCnt) > footerCursor {
				if err := flushStaged(); err != nil {
					return locs, err
				}
				if err := s.sealActiveBlockWriteLocked(); err != nil {
					return locs, err
				}
				activeID = 0
			}
		}
		if activeID == 0 {
			if err := s.initStandardBlockWriteLocked(); err != nil {
				return locs, err
			}
		}

		stagedSpecs = append(stagedSpecs, batchRecordSpec{
			recType:        RecNormalRun,
			runID:          data.RunID,
			gen:            data.Generation,
			summary:        data.Summary,
			normalData:     data,
			payloadLen:     payloadLen,
			pageCnt:        pageCnt,
			countLiveBytes: true,
		})
		stagedIdxs = append(stagedIdxs, i)
		batchBytes += frameBytes
		batchPages += pageCnt
	}

	err := flushStaged()
	return locs, err
}

func (s *Store) writeManifestRunWriteLocked(data *ColdRunData) (ColdLoc, error) {
	var (
		segments     []SegmentEntry
		jumboRefs    []BlockRef
		stepDir      = make([]StepDirEntry, 0, len(data.Steps))
		eventsSegIdx = EventsInlineSegIdx
		eventsOff    uint32
		eventsLen    = uint32(len(data.EventsBytes))
		eventsCRC    = crc32c(data.EventsBytes)
		inlineEvents []byte
	)

	// Cleanup helper if a Pwrite fails (e.g. ENOSPC) before Manifest commits.
	rollbackJumbos := func() {
		if s.halted.Load() {
			return
		}
		for _, ref := range jumboRefs {
			_ = s.freeJumboBlockWriteLocked(ref)
		}
	}

	// Write large Events into dedicated Jumbo segment(s) if > InlineEventsThreshold.
	if len(data.EventsBytes) > InlineEventsThreshold {
		firstIdx := len(segments)
		spanCount := (len(data.EventsBytes) + JumboUsableBytes - 1) / JumboUsableBytes
		if firstIdx+spanCount > MaxSegmentsPerManifest {
			return 0, ErrRunTooLarge
		}
		for k := 0; k < spanCount; k++ {
			start := k * JumboUsableBytes
			end := start + JumboUsableBytes
			if end > len(data.EventsBytes) {
				end = len(data.EventsBytes)
			}
			seg, ref, err := s.writeJumboBlockWriteLocked(data.RunID, data.Generation, uint16(k), uint16(spanCount), data.EventsBytes[start:end])
			if err != nil {
				rollbackJumbos()
				return 0, err
			}
			segments = append(segments, seg)
			jumboRefs = append(jumboRefs, ref)
		}
		eventsSegIdx = uint8(firstIdx)
		eventsOff = 0
	} else {
		inlineEvents = data.EventsBytes
	}

	// Pack steps into Jumbo blocks (spanned across consecutive Jumbo blocks if > JumboUsableBytes).
	var curBuf []byte
	flushCurBuf := func() error {
		if len(curBuf) == 0 {
			return nil
		}
		if len(segments) >= MaxSegmentsPerManifest {
			return ErrRunTooLarge
		}
		seg, ref, err := s.writeJumboBlockWriteLocked(data.RunID, data.Generation, 0, 1, curBuf)
		if err != nil {
			return err
		}
		segments = append(segments, seg)
		jumboRefs = append(jumboRefs, ref)
		curBuf = curBuf[:0]
		return nil
	}

	for _, st := range data.Steps {
		frame, err := encodeStepFrame(st)
		if err != nil {
			rollbackJumbos()
			return 0, err
		}
		if len(frame) > JumboUsableBytes {
			// Spanned step across consecutive 4 MiB Jumbo blocks (up to 5 for 16 MiB).
			if err := flushCurBuf(); err != nil {
				rollbackJumbos()
				return 0, err
			}
			firstSegIdx := len(segments)
			spanCount := (len(frame) + JumboUsableBytes - 1) / JumboUsableBytes
			if firstSegIdx+spanCount > MaxSegmentsPerManifest {
				rollbackJumbos()
				return 0, ErrRunTooLarge
			}
			for k := 0; k < spanCount; k++ {
				start := k * JumboUsableBytes
				end := start + JumboUsableBytes
				if end > len(frame) {
					end = len(frame)
				}
				seg, ref, err := s.writeJumboBlockWriteLocked(data.RunID, data.Generation, uint16(k), uint16(spanCount), frame[start:end])
				if err != nil {
					rollbackJumbos()
					return 0, err
				}
				segments = append(segments, seg)
				jumboRefs = append(jumboRefs, ref)
			}
			stepDir = append(stepDir, StepDirEntry{
				StepIDHash:  xxhash.Sum64String(st.ID),
				SegIdx:      uint8(firstSegIdx),
				OffsetInSeg: 0,
				Len:         uint32(len(frame)),
				CRC32C:      crc32c(frame),
				StackIndex:  st.StackIndex,
				Flags:       st.Flags,
			})
			continue
		}

		// Regular step fitting inside a single Jumbo block.
		if len(curBuf)+len(frame) > JumboUsableBytes {
			if err := flushCurBuf(); err != nil {
				rollbackJumbos()
				return 0, err
			}
		}
		segIdx := len(segments)
		if segIdx >= MaxSegmentsPerManifest {
			rollbackJumbos()
			return 0, ErrRunTooLarge
		}
		stepDir = append(stepDir, StepDirEntry{
			StepIDHash:  xxhash.Sum64String(st.ID),
			SegIdx:      uint8(segIdx),
			OffsetInSeg: uint32(len(curBuf)),
			Len:         uint32(len(frame)),
			CRC32C:      crc32c(frame),
			StackIndex:  st.StackIndex,
			Flags:       st.Flags,
		})
		curBuf = append(curBuf, frame...)
	}
	if err := flushCurBuf(); err != nil {
		rollbackJumbos()
		return 0, err
	}

	m := &parsedManifest{
		RunID:      data.RunID,
		Generation: data.Generation,
		Summary:    data.Summary,
		Header: ManifestHeader{
			EventsOff:    eventsOff,
			EventsLen:    eventsLen,
			EventsSegIdx: eventsSegIdx,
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
	manPayload, err := encodeManifestPayload(m)
	if err != nil {
		rollbackJumbos()
		return 0, err
	}

	blockID, blockEpoch, pageOff, pageCnt, err := s.appendStandardRecordWriteLocked(
		RecManifest, data.RunID, data.Generation, 0, &data.Summary, manPayload, true,
	)
	if err != nil {
		rollbackJumbos()
		return 0, err
	}
	loc := EncodeColdLoc(blockID, pageOff, pageCnt, true, epochToBlockGen(blockEpoch))
	s.mu.Lock()
	s.putLargeRunLocked(loc, &largeRunAccounting{
		RunID:       data.RunID,
		ManifestLoc: loc,
		Generation:  data.Generation,
		JumboBlocks: jumboRefs,
	})
	s.mu.Unlock()
	return loc, nil
}

// AppendDelta incrementally flushes updated metadata, optional updated defers
// (nil preserves existing DeferBytes), and newly appended steps onto an
// existing cold run without rewriting unchanged Jumbo blocks.
//
// For Manifest runs, only a compact RecDeltaSegment (plus new Jumbo blocks if
// any new step or compact batch exceeds 256 KiB) and a new RecManifest are
// written, and the old Manifest block's LiveBytes is decremented.
//
// summary replaces the Summary of the run.
func (s *Store) AppendDelta(oldLoc ColdLoc, newGen uint32, updatedMeta, updatedDefers []byte, newSteps []ColdStep, summary Summary) (ColdLoc, error) {
	return s.AppendDeltaCounted(oldLoc, newGen, updatedMeta, updatedDefers, newSteps, summary, nil)
}

// AppendDeltaCounted adds the byte size of each run page synced by AppendDelta to counter.
// an unchanged jumbo block uses no write bandwidth.
func (s *Store) AppendDeltaCounted(oldLoc ColdLoc, newGen uint32, updatedMeta, updatedDefers []byte, newSteps []ColdStep, summary Summary, counter *atomic.Uint64) (_ ColdLoc, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordFlushOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return 0, err
	}
	defer s.endOp()

	if oldLoc.IsZero() {
		return 0, ErrInvalidColdLoc
	}
	for _, st := range newSteps {
		if len(st.Data) > MaxStepBytes {
			return 0, ErrStepTooLarge
		}
	}

	// compaction queues the old Jumbo blocks.  they are recycled after writeMu
	// is released, so other writers do not wait for that I/O.
	var queuedFrees bool
	defer func() {
		if queuedFrees {
			_, _ = s.recycleQueuedBlocks()
		}
	}()
	s.writeMu.Lock()
	defer s.finishRunWrite(s.runBytes, counter)

	oldBlockID, oldPageOff, oldPageCnt, isManifest, oldBlockGen := DecodeColdLoc(oldLoc)
	s.mu.RLock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.RUnlock()
		return 0, err
	}
	oldMeta, ok := s.blocks[oldBlockID]
	if !ok || oldMeta.State == BlockFree || oldMeta.recycling || epochToBlockGen(oldMeta.BlockEpoch) != oldBlockGen {
		s.mu.RUnlock()
		return 0, ErrInvalidColdLoc
	}
	oldBlockEpoch := oldMeta.BlockEpoch
	// defrag recycles blocks without writeMu, so the read of the old record
	// pins its block.
	oldMeta.readPins.Add(1)
	s.mu.RUnlock()

	if !isManifest {
		// Read existing NormalRun off s.mu, merge updates, and write as NormalRun or promote to Manifest.
		runData, err := s.readNormalRun(oldBlockID, oldBlockEpoch, oldPageOff, oldPageCnt)
		s.unpinBlockForRead(oldMeta)
		if err != nil {
			return 0, err
		}
		runData.Generation = newGen
		runData.Summary = summary
		runData.MetaBytes = cloneBytes(updatedMeta)
		if updatedDefers != nil {
			runData.DeferBytes = cloneBytes(updatedDefers)
		}
		for _, st := range newSteps {
			runData.Steps = append(runData.Steps, st)
			runData.StackIDs = append(runData.StackIDs, st.ID)
		}
		useNormal, err := shouldUseNormalRun(runData)
		if err != nil {
			return 0, err
		}
		var newLoc ColdLoc
		if useNormal {
			payload, err := encodeNormalRunPayload(runData)
			if err != nil {
				return 0, err
			}
			bID, bEpoch, pOff, pCnt, err := s.appendStandardRecordWriteLocked(
				RecNormalRun, runData.RunID, newGen, 0, &summary, payload, true,
			)
			if err != nil {
				return 0, err
			}
			newLoc = EncodeColdLoc(bID, pOff, pCnt, false, epochToBlockGen(bEpoch))
		} else {
			newLoc, err = s.writeManifestRunWriteLocked(runData)
			if err != nil {
				return 0, err
			}
		}
		s.mu.Lock()
		s.decLiveBytesLocked(oldBlockID, oldBlockGen, oldPageCnt)
		s.mu.Unlock()
		return newLoc, nil
	}

	// Manifest incremental delta path: read ONLY the compact Manifest record
	// off s.mu (never touching existing Jumbo blocks!).
	oldMan, err := s.readManifest(oldBlockID, oldBlockEpoch, oldPageOff, oldPageCnt)
	s.unpinBlockForRead(oldMeta)
	if err != nil {
		return 0, err
	}
	newLoc, didQueueFrees, err := s.appendManifestDeltaWriteLocked(
		oldLoc, oldBlockID, oldBlockGen, oldPageCnt, oldMan,
		newGen, updatedMeta, updatedDefers, newSteps, summary,
	)
	if didQueueFrees {
		queuedFrees = true
	}
	return newLoc, err
}

func (s *Store) appendManifestDeltaWriteLocked(
	oldLoc ColdLoc,
	oldBlockID uint32,
	oldBlockGen uint32,
	oldPageCnt uint16,
	oldMan *parsedManifest,
	newGen uint32,
	updatedMeta, updatedDefers []byte,
	newSteps []ColdStep,
	summary Summary,
) (ColdLoc, bool, error) {
	var queuedFrees bool

	defers := oldMan.DeferBytes
	if updatedDefers != nil {
		defers = updatedDefers
	}

	// Enforce MaxRunBytes (32 MiB + 1 MiB framing allowance) before allocating
	// any Jumbo or DeltaSegment blocks.
	totalBytes := int64(RecordHeaderSize+ManifestHeaderSize) +
		int64(len(updatedMeta)) +
		int64(len(defers)) +
		int64(len(oldMan.StepInBytes)) +
		int64(oldMan.Header.EventsLen) +
		4
	for _, id := range oldMan.StackIDs {
		totalBytes += 2 + int64(len(id))
	}
	for _, e := range oldMan.StepDir {
		totalBytes += StepDirEntrySize + int64(e.Len)
	}
	for _, st := range newSteps {
		totalBytes += 2 + int64(len(st.ID)) + StepDirEntrySize + int64(stepFrameSize(st))
	}
	if totalBytes > MaxRunBytes+(1<<20) {
		return 0, false, ErrRunTooLarge
	}

	// Count how many new segments newSteps would require; if adding them would
	// exceed MaxSegmentsPerManifest (255), compact the entire run into tightly
	// packed Jumbo blocks + a fresh Manifest instead of failing with ErrRunTooLarge.
	neededNewSegs := 0
	compactChunkBytes := 0
	for _, st := range newSteps {
		fsize := stepFrameSize(st)
		if len(st.Data) > NormalRunMaxBytes || fsize > NormalRunMaxBytes {
			neededNewSegs += (fsize + JumboUsableBytes - 1) / JumboUsableBytes
		} else {
			if compactChunkBytes > 0 && compactChunkBytes+fsize > JumboUsableBytes {
				neededNewSegs++
				compactChunkBytes = 0
			}
			compactChunkBytes += fsize
		}
	}
	if compactChunkBytes > 0 {
		neededNewSegs++
	}
	if len(oldMan.Segments)+neededNewSegs > MaxSegmentsPerManifest {
		compacted, err := s.readManifestRunWriteLocked(oldMan)
		if err != nil {
			return 0, false, err
		}
		compacted.Generation = newGen
		compacted.Summary = summary
		compacted.MetaBytes = cloneBytes(updatedMeta)
		if updatedDefers != nil {
			compacted.DeferBytes = cloneBytes(updatedDefers)
		}
		for _, st := range newSteps {
			compacted.Steps = append(compacted.Steps, st)
			compacted.StackIDs = append(compacted.StackIDs, st.ID)
		}
		newLoc, err := s.writeManifestRunWriteLocked(compacted)
		if err != nil {
			return 0, false, err
		}

		// The new compacted Manifest is already Fdatasync-durable; release old
		// Manifest/DeltaSegment LiveBytes and collect old unreferenced Jumbos.
		s.mu.Lock()
		s.decLiveBytesLocked(oldBlockID, oldBlockGen, oldPageCnt)
		oldAcct, hasOldAcct := s.deleteLargeRunLocked(oldLoc)
		if hasOldAcct {
			peer := oldAcct.relocPeer
			if peer != 0 {
				if peerAcct, pok := s.largeRuns[peer]; pok && peerAcct.relocPeer == oldLoc {
					peerAcct.relocPeer = 0
					s.deleteLargeRunLocked(peer)
				}
			}
		} else {
			oldAcct = buildLargeRunAccounting(oldMan.RunID, oldLoc, oldMan.Generation, oldMan.Segments)
		}
		if hasOldAcct {
			for _, dr := range oldAcct.DeltaRefs {
				if !s.isDeltaReferencedAnyLocked(dr) {
					s.decLiveBytesByEpochLocked(dr.BlockID, dr.BlockEpoch, dr.PageCnt)
				}
			}
		}
		for _, jb := range oldAcct.JumboBlocks {
			if !s.isJumboReferencedAnyLocked(jb) {
				s.queueJumboRecycleLocked(jb)
				queuedFrees = true
			}
		}
		s.mu.Unlock()
		return newLoc, queuedFrees, nil
	}

	segments := append([]SegmentEntry(nil), oldMan.Segments...)
	stepDir := append([]StepDirEntry(nil), oldMan.StepDir...)
	stackIDs := append([]string(nil), oldMan.StackIDs...)

	var newJumboRefs []BlockRef
	var newDeltaRefs []deltaBlockRef
	rollbackNew := func() {
		if s.halted.Load() {
			return
		}
		for _, jr := range newJumboRefs {
			_ = s.freeJumboBlockWriteLocked(jr)
		}
		if len(newDeltaRefs) > 0 {
			s.mu.Lock()
			for _, dr := range newDeltaRefs {
				s.decLiveBytesByEpochLocked(dr.BlockID, dr.BlockEpoch, dr.PageCnt)
			}
			s.mu.Unlock()
		}
	}

	// Partition newSteps into large steps (> 256 KiB -> Jumbo) and compact steps (-> chunked DeltaSegment/Jumbo).
	var compactFrames [][]byte
	var compactSteps []ColdStep

	for _, st := range newSteps {
		frame, err := encodeStepFrame(st)
		if err != nil {
			rollbackNew()
			return 0, false, err
		}
		stackIDs = append(stackIDs, st.ID)
		if len(st.Data) > NormalRunMaxBytes || len(frame) > NormalRunMaxBytes {
			firstSegIdx := len(segments)
			spanCount := (len(frame) + JumboUsableBytes - 1) / JumboUsableBytes
			if firstSegIdx+spanCount > MaxSegmentsPerManifest {
				rollbackNew()
				return 0, false, ErrRunTooLarge
			}
			for k := 0; k < spanCount; k++ {
				start := k * JumboUsableBytes
				end := start + JumboUsableBytes
				if end > len(frame) {
					end = len(frame)
				}
				seg, ref, err := s.writeJumboBlockWriteLocked(oldMan.RunID, newGen, uint16(k), uint16(spanCount), frame[start:end])
				if err != nil {
					rollbackNew()
					return 0, false, err
				}
				segments = append(segments, seg)
				newJumboRefs = append(newJumboRefs, ref)
			}
			stepDir = append(stepDir, StepDirEntry{
				StepIDHash:  xxhash.Sum64String(st.ID),
				SegIdx:      uint8(firstSegIdx),
				OffsetInSeg: 0,
				Len:         uint32(len(frame)),
				CRC32C:      crc32c(frame),
				StackIndex:  st.StackIndex,
				Flags:       st.Flags,
			})
		} else {
			compactFrames = append(compactFrames, frame)
			compactSteps = append(compactSteps, st)
		}
	}

	if len(compactFrames) > 0 {
		type stagedStep struct {
			step ColdStep
			off  uint32
			len  uint32
			crc  uint32
		}
		var (
			chunkBuf   []byte
			chunkSteps []stagedStep
		)
		flushChunk := func() error {
			if len(chunkBuf) == 0 {
				return nil
			}
			if len(segments) >= MaxSegmentsPerManifest {
				return ErrRunTooLarge
			}
			segIdx := uint8(len(segments))
			if len(chunkBuf)+RecordHeaderSize > NormalRunMaxBytes {
				seg, ref, err := s.writeJumboBlockWriteLocked(oldMan.RunID, newGen, 0, 1, chunkBuf)
				if err != nil {
					return err
				}
				segments = append(segments, seg)
				newJumboRefs = append(newJumboRefs, ref)
			} else {
				dBlockID, dEpoch, dPageOff, dPageCnt, err := s.appendStandardRecordWriteLocked(
					RecDeltaSegment, oldMan.RunID, newGen, 0, &Summary{}, chunkBuf, true,
				)
				if err != nil {
					return err
				}
				segments = append(segments, SegmentEntry{
					BlockID:    dBlockID,
					PageOff:    dPageOff,
					PageCnt:    dPageCnt,
					Flags:      SegFlagDelta,
					BlockEpoch: dEpoch,
				})
				newDeltaRefs = append(newDeltaRefs, deltaBlockRef{
					BlockID:    dBlockID,
					BlockEpoch: dEpoch,
					PageOff:    dPageOff,
					PageCnt:    dPageCnt,
				})
			}
			for _, ss := range chunkSteps {
				stepDir = append(stepDir, StepDirEntry{
					StepIDHash:  xxhash.Sum64String(ss.step.ID),
					SegIdx:      segIdx,
					OffsetInSeg: ss.off,
					Len:         ss.len,
					CRC32C:      ss.crc,
					StackIndex:  ss.step.StackIndex,
					Flags:       ss.step.Flags,
				})
			}
			chunkBuf = chunkBuf[:0]
			chunkSteps = chunkSteps[:0]
			return nil
		}

		for i, frame := range compactFrames {
			if len(chunkBuf) > 0 && len(chunkBuf)+len(frame) > JumboUsableBytes {
				if err := flushChunk(); err != nil {
					rollbackNew()
					return 0, false, err
				}
			}
			chunkSteps = append(chunkSteps, stagedStep{
				step: compactSteps[i],
				off:  uint32(len(chunkBuf)),
				len:  uint32(len(frame)),
				crc:  crc32c(frame),
			})
			chunkBuf = append(chunkBuf, frame...)
		}
		if err := flushChunk(); err != nil {
			rollbackNew()
			return 0, false, err
		}
	}

	newMan := &parsedManifest{
		RunID:        oldMan.RunID,
		Generation:   newGen,
		Summary:      summary,
		Header:       oldMan.Header,
		MetaBytes:    updatedMeta,
		DeferBytes:   defers,
		StepInBytes:  oldMan.StepInBytes,
		InlineEvents: oldMan.InlineEvents,
		StackIDs:     stackIDs,
		Segments:     segments,
		StepDir:      stepDir,
	}
	manPayload, err := encodeManifestPayload(newMan)
	if err != nil {
		rollbackNew()
		return 0, false, err
	}

	mBlockID, mEpoch, mPageOff, mPageCnt, err := s.appendStandardRecordWriteLocked(
		RecManifest, oldMan.RunID, newGen, 0, &summary, manPayload, true,
	)
	if err != nil {
		rollbackNew()
		return 0, false, err
	}
	newLoc := EncodeColdLoc(mBlockID, mPageOff, mPageCnt, true, epochToBlockGen(mEpoch))

	// Old Manifest record is superseded; Jumbo blocks stay untouched!
	s.mu.Lock()
	s.decLiveBytesLocked(oldBlockID, oldBlockGen, oldPageCnt)

	if oldAcct, ok := s.deleteLargeRunLocked(oldLoc); ok {
		peer := oldAcct.relocPeer
		if peer != 0 {
			if peerAcct, pok := s.largeRuns[peer]; pok && peerAcct.relocPeer == oldLoc {
				peerAcct.relocPeer = 0
				s.deleteLargeRunLocked(peer)
			}
		}
		jumbos := append(append([]BlockRef(nil), oldAcct.JumboBlocks...), newJumboRefs...)
		deltas := append(append([]deltaBlockRef(nil), oldAcct.DeltaRefs...), newDeltaRefs...)
		s.putLargeRunLocked(newLoc, &largeRunAccounting{
			RunID:       oldMan.RunID,
			ManifestLoc: newLoc,
			Generation:  newGen,
			JumboBlocks: jumbos,
			DeltaRefs:   deltas,
		})
	} else {
		s.putLargeRunLocked(newLoc, buildLargeRunAccounting(oldMan.RunID, newLoc, newGen, segments))
	}
	s.mu.Unlock()
	return newLoc, queuedFrees, nil
}

// RunBytes includes the blocks and delta pages that a manifest references.
// the manifest alone omits most of the storage for a large run.
func (s *Store) RunBytes(loc ColdLoc) int64 {
	n := int64(loc.PageCnt()) * PageSize
	if !loc.IsManifest() {
		return n
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if acct := s.largeRuns[loc]; acct != nil {
		n += int64(len(acct.JumboBlocks)) * BlockSize
		for _, ref := range acct.DeltaRefs {
			n += int64(ref.PageCnt) * PageSize
		}
	}
	return n
}

func buildLargeRunAccounting(runID ulid.ULID, manLoc ColdLoc, gen uint32, segments []SegmentEntry) *largeRunAccounting {
	acct := &largeRunAccounting{
		RunID:       runID,
		ManifestLoc: manLoc,
		Generation:  gen,
	}
	for _, seg := range segments {
		if seg.Flags&SegFlagJumbo != 0 {
			acct.JumboBlocks = append(acct.JumboBlocks, BlockRef{
				BlockID:    seg.BlockID,
				BlockEpoch: seg.BlockEpoch,
			})
		} else if seg.Flags&SegFlagDelta != 0 {
			acct.DeltaRefs = append(acct.DeltaRefs, deltaBlockRef{
				BlockID:    seg.BlockID,
				BlockEpoch: seg.BlockEpoch,
				PageOff:    seg.PageOff,
				PageCnt:    seg.PageCnt,
			})
		}
	}
	return acct
}

const (
	// metaBatchMaxGapPages is the maximum page gap (64 KiB) coalesced into a
	// single sequential Pread by ReadMetadataBatch.
	metaBatchMaxGapPages = 16
	// metaBatchMaxChunkPages caps a single ReadMetadataBatch Pread at 1 MiB.
	metaBatchMaxChunkPages = 256
)

type coldMetaHeaderInfo struct {
	runID      ulid.ULID
	generation uint32
	metaPages  uint16
	metaLen    uint32
	metaCRC    uint32
	stepCount  uint32
	hdrSize    int
	isManifest bool
}

func parseColdMetaPage0(page0 []byte, blockEpoch uint64, pageCnt uint16, isManifest bool) (coldMetaHeaderInfo, error) {
	rh, err := decodeRecordHeader(page0)
	if err != nil {
		return coldMetaHeaderInfo{}, err
	}
	if rh.BlockEpoch != blockEpoch || rh.PageCount != pageCnt {
		return coldMetaHeaderInfo{}, ErrCorruptData
	}

	info := coldMetaHeaderInfo{
		runID:      rh.RunID,
		generation: rh.Generation,
		isManifest: isManifest,
	}
	if isManifest {
		if rh.RecordType != RecManifest {
			return coldMetaHeaderInfo{}, ErrCorruptData
		}
		mh, err := decodeManifestHeader(page0[RecordHeaderSize:])
		if err != nil {
			return coldMetaHeaderInfo{}, err
		}
		info.metaPages = mh.MetaPages
		info.metaLen = mh.MetaLen
		info.metaCRC = mh.MetaCRC32C
		info.stepCount = mh.StepCount
		info.hdrSize = ManifestHeaderSize
	} else {
		if rh.RecordType != RecNormalRun {
			return coldMetaHeaderInfo{}, ErrCorruptData
		}
		nh, err := decodeNeedleHeader(page0[RecordHeaderSize:])
		if err != nil {
			return coldMetaHeaderInfo{}, err
		}
		info.metaPages = nh.MetaPages
		info.metaLen = nh.MetaLen
		info.metaCRC = nh.MetaCRC32C
		info.stepCount = nh.StepCount
		info.hdrSize = NeedleHeaderSize
	}

	if info.metaPages == 0 || info.metaPages > pageCnt {
		return coldMetaHeaderInfo{}, ErrCorruptData
	}
	metaStart := uint64(RecordHeaderSize + info.hdrSize)
	metaEnd := metaStart + uint64(info.metaLen)
	if metaEnd > uint64(info.metaPages)*PageSize || uint64(info.hdrSize)+uint64(info.metaLen) > uint64(rh.PayloadLen) {
		return coldMetaHeaderInfo{}, ErrCorruptData
	}
	return info, nil
}

func finishColdMeta(full []byte, info coldMetaHeaderInfo) (*ColdMeta, error) {
	metaStart := RecordHeaderSize + info.hdrSize
	metaEnd := metaStart + int(info.metaLen)
	if metaEnd > len(full) {
		return nil, ErrCorruptData
	}
	metaSlice := full[metaStart:metaEnd]
	if !verifyNeedleMetaCRC(full[RecordHeaderSize:RecordHeaderSize+info.hdrSize], metaSlice, info.metaCRC) {
		return nil, ErrCorruptData
	}
	return &ColdMeta{
		RunID:      info.runID,
		Generation: info.generation,
		MetaBytes:  cloneBytes(metaSlice),
		StepCount:  info.stepCount,
		IsManifest: info.isManifest,
	}, nil
}

// ReadMetadata performs the fast-path cold metadata read: 1 x 4 KiB Pread when
// MetaPages == 1 (<= ~3976 B), or 2 Preads (Page 0 + 1 contiguous overflow
// Pread) when MetaPages > 1. Never touches DeferBytes, Events, or Steps, and
// drops s.mu before issuing disk I/O.
func (s *Store) ReadMetadata(loc ColdLoc) (_ *ColdMeta, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}
	defer s.unpinBlockForRead(slot)

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return nil, err
	}
	defer s.releaseHandle(h)

	page0 := make([]byte, PageSize)
	n, err := s.io.Pread(h.file, page0, int64(pageOff)*PageSize)
	if err != nil || n != PageSize {
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		return nil, ErrCorruptData
	}

	info, err := parseColdMetaPage0(page0, blockEpoch, pageCnt, isManifest)
	if err != nil {
		return nil, err
	}

	full := page0
	if info.metaPages > 1 {
		extraBytes := int(info.metaPages-1) * PageSize
		full = make([]byte, int(info.metaPages)*PageSize)
		copy(full[:PageSize], page0)
		n2, err := s.io.Pread(h.file, full[PageSize:], int64(pageOff+1)*PageSize)
		if err != nil || n2 != extraBytes {
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			return nil, ErrCorruptData
		}
	}

	return finishColdMeta(full, info)
}

type batchMetaItem struct {
	origIdx    int
	loc        ColdLoc
	pageOff    uint16
	pageCnt    uint16
	isManifest bool
	blockGen   uint32
}

// ReadMetadataBatch reads ColdMeta for every location in locs by grouping locs
// by BlockID, sorting by PageOff, pinning each block, and coalescing nearby
// pages (gaps up to 64 KiB, max 1 MiB per 4 KiB-aligned Pread) into sequential
// reads. Results are returned in the exact input order of locs.
func (s *Store) ReadMetadataBatch(locs []ColdLoc) (_ []*ColdMeta, retErr error) {
	if len(locs) == 0 {
		return nil, nil
	}
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	byBlock := make(map[uint32][]batchMetaItem)
	blockIDs := make([]uint32, 0, 8)
	for i, loc := range locs {
		if loc.IsZero() {
			return nil, ErrInvalidColdLoc
		}
		blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)
		if _, exists := byBlock[blockID]; !exists {
			blockIDs = append(blockIDs, blockID)
		}
		byBlock[blockID] = append(byBlock[blockID], batchMetaItem{
			origIdx:    i,
			loc:        loc,
			pageOff:    pageOff,
			pageCnt:    pageCnt,
			isManifest: isManifest,
			blockGen:   blockGen,
		})
	}
	sort.Slice(blockIDs, func(i, j int) bool { return blockIDs[i] < blockIDs[j] })

	results := make([]*ColdMeta, len(locs))
	for _, blockID := range blockIDs {
		items := byBlock[blockID]
		if err := s.readMetadataBatchBlock(blockID, items, results); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (s *Store) readMetadataBatchBlock(blockID uint32, items []batchMetaItem, results []*ColdMeta) error {
	sort.Slice(items, func(i, j int) bool {
		if items[i].pageOff != items[j].pageOff {
			return items[i].pageOff < items[j].pageOff
		}
		return items[i].origIdx < items[j].origIdx
	})

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return ErrStoreClosed
	}
	slot, ok := s.blocks[blockID]
	if !ok || slot.State == BlockFree || slot.recycling {
		s.mu.RUnlock()
		return ErrInvalidColdLoc
	}
	blockEpoch := slot.BlockEpoch
	wantGen := epochToBlockGen(blockEpoch)
	for _, it := range items {
		if it.blockGen != wantGen {
			s.mu.RUnlock()
			return ErrInvalidColdLoc
		}
	}
	slot.readPins.Add(1)
	s.mu.RUnlock()
	defer s.unpinBlockForRead(slot)

	for _, it := range items {
		if int(it.pageOff) >= BlockPages {
			return ErrCorruptData
		}
	}

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return err
	}
	defer s.releaseHandle(h)

	var chunkBuf []byte
	for i := 0; i < len(items); {
		chunkStart := int(items[i].pageOff)
		chunkEnd := chunkStart + 1
		j := i + 1
		for j < len(items) {
			nextStart := int(items[j].pageOff)
			nextEnd := nextStart + 1
			if nextStart-chunkEnd > metaBatchMaxGapPages {
				break
			}
			newEnd := chunkEnd
			if nextEnd > newEnd {
				newEnd = nextEnd
			}
			if newEnd-chunkStart > metaBatchMaxChunkPages {
				break
			}
			chunkEnd = newEnd
			j++
		}

		needBytes := (chunkEnd - chunkStart) * PageSize
		if cap(chunkBuf) < needBytes {
			chunkBuf = make([]byte, needBytes)
		} else {
			chunkBuf = chunkBuf[:needBytes]
		}
		n, err := s.io.Pread(h.file, chunkBuf, int64(chunkStart)*PageSize)
		if err != nil || n != needBytes {
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			return ErrCorruptData
		}

		for k := i; k < j; k++ {
			it := items[k]
			relOff := (int(it.pageOff) - chunkStart) * PageSize
			page0 := chunkBuf[relOff : relOff+PageSize]
			info, err := parseColdMetaPage0(page0, blockEpoch, it.pageCnt, it.isManifest)
			if err != nil {
				return err
			}
			var cm *ColdMeta
			if info.metaPages == 1 {
				cm, err = finishColdMeta(page0, info)
			} else if relOff+int(info.metaPages)*PageSize <= needBytes {
				cm, err = finishColdMeta(chunkBuf[relOff:relOff+int(info.metaPages)*PageSize], info)
			} else {
				extraBytes := int(info.metaPages-1) * PageSize
				full := make([]byte, int(info.metaPages)*PageSize)
				copy(full[:PageSize], page0)
				n2, err2 := s.io.Pread(h.file, full[PageSize:], int64(it.pageOff+1)*PageSize)
				if err2 != nil || n2 != extraBytes {
					if err2 != nil && !errors.Is(err2, io.EOF) {
						return err2
					}
					return ErrCorruptData
				}
				cm, err = finishColdMeta(full, info)
			}
			if err != nil {
				return err
			}
			results[it.origIdx] = cm
		}
		i = j
	}
	return nil
}

// ReadStepsWithIDs reads only the requested step IDs by probing StepDir and
// issuing targeted 4 KiB-aligned Preads for only those step byte ranges
// without locking s.mu across disk I/O.
func (s *Store) ReadStepsWithIDs(loc ColdLoc, stepIDs []string) (_ []ColdStep, retErr error) {
	if len(stepIDs) == 0 && !loc.IsZero() {
		if err := s.beginOp(); err != nil {
			return nil, err
		}
		s.endOp()
		return nil, nil
	}
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	if len(stepIDs) == 0 {
		return nil, nil
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}

	if isManifest {
		m, err := s.readManifest(blockID, blockEpoch, pageOff, pageCnt)
		s.unpinBlockForRead(slot)
		if err != nil {
			return nil, err
		}

		// Collect candidate entries and the exact segment ranges they span
		// before pinning segment blocks under s.mu.RLock().
		type stepQuery struct {
			wantID string
			cands  []StepDirEntry
		}
		queries := make([]stepQuery, 0, len(stepIDs))
		var ranges []segRange
		for _, wantID := range stepIDs {
			cands := lookupStepDirByHash(m.StepDir, xxhash.Sum64String(wantID))
			if len(cands) == 0 {
				continue
			}
			queries = append(queries, stepQuery{wantID: wantID, cands: cands})
			for _, e := range cands {
				ranges = append(ranges, segRange{
					startSegIdx: e.SegIdx,
					offInSeg:    e.OffsetInSeg,
					length:      e.Len,
				})
			}
		}
		if len(queries) == 0 {
			return nil, nil
		}

		segPins, err := s.validateAndPinSegments(m.Segments, ranges)
		if err != nil {
			return nil, err
		}
		defer s.unpinBlocksForRead(segPins)

		out := make([]ColdStep, 0, len(queries))
		for _, q := range queries {
			for _, e := range q.cands {
				raw, err := s.readSegmentRangeUnpinned(m.Segments, e.SegIdx, e.OffsetInSeg, e.Len)
				if err != nil {
					return nil, err
				}
				if crc32c(raw) != e.CRC32C {
					return nil, ErrCorruptData
				}
				gotID, stepData, err := decodeStepFrame(raw)
				if err != nil {
					return nil, err
				}
				if gotID == q.wantID {
					out = append(out, ColdStep{
						ID:         gotID,
						Data:       stepData,
						StackIndex: e.StackIndex,
						Flags:      e.Flags,
					})
					break
				}
			}
		}
		return out, nil
	}
	defer s.unpinBlockForRead(slot)

	// NormalRun targeted step read: read Page 0 -> StepDir pages -> only requested step pages.
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return nil, err
	}
	defer s.releaseHandle(h)

	page0 := make([]byte, PageSize)
	n, err := s.io.Pread(h.file, page0, int64(pageOff)*PageSize)
	if err != nil || n != PageSize {
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		return nil, ErrCorruptData
	}
	rh, err := decodeRecordHeader(page0)
	if err != nil || rh.BlockEpoch != blockEpoch || rh.PageCount != pageCnt || rh.RecordType != RecNormalRun {
		return nil, ErrCorruptData
	}
	if uint64(rh.PayloadLen) > uint64(rh.PageCount)*PageSize-RecordHeaderSize {
		return nil, ErrCorruptData
	}
	nh, err := decodeNeedleHeader(page0[RecordHeaderSize:])
	if err != nil {
		return nil, err
	}
	if nh.StepDirOff < NeedleHeaderSize {
		return nil, ErrCorruptData
	}
	if uint64(nh.StepCount)*StepDirEntrySize != uint64(nh.StepDirLen) {
		return nil, ErrCorruptData
	}
	if uint64(nh.StepDirOff)+uint64(nh.StepDirLen) > uint64(rh.PayloadLen) {
		return nil, ErrCorruptData
	}
	if nh.StepsLen > 0 && (nh.StepsOff < NeedleHeaderSize || uint64(nh.StepsOff)+uint64(nh.StepsLen) > uint64(rh.PayloadLen)) {
		return nil, ErrCorruptData
	}
	if nh.StepCount == 0 {
		return nil, nil
	}

	readRecSlice := func(payloadOff, length uint32) ([]byte, error) {
		endOff := uint64(payloadOff) + uint64(length)
		if endOff > uint64(rh.PayloadLen) {
			return nil, ErrCorruptData
		}
		recStart := uint64(RecordHeaderSize) + uint64(payloadOff)
		recEnd := recStart + uint64(length)
		if recEnd > uint64(rh.PageCount)*PageSize {
			return nil, ErrCorruptData
		}
		if recEnd <= PageSize {
			return page0[int(recStart):int(recEnd)], nil
		}
		fileStart := uint64(pageOff)*PageSize + recStart
		fileEnd := uint64(pageOff)*PageSize + recEnd
		alignedStart := fileStart &^ uint64(PageSize-1)
		alignedEnd := alignUpPage64(fileEnd)
		buf := make([]byte, int(alignedEnd-alignedStart))
		nr, err := s.io.Pread(h.file, buf, int64(alignedStart))
		if err != nil || nr != len(buf) {
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			return nil, ErrCorruptData
		}
		sliceOff := int(fileStart - alignedStart)
		return buf[sliceOff : sliceOff+int(length)], nil
	}

	dirRaw, err := readRecSlice(nh.StepDirOff, nh.StepDirLen)
	if err != nil {
		return nil, err
	}
	stepDir := make([]StepDirEntry, int(nh.StepCount))
	for i := range stepDir {
		stepDir[i] = decodeStepDirEntry(dirRaw[i*StepDirEntrySize:])
	}

	out := make([]ColdStep, 0, len(stepIDs))
	for _, wantID := range stepIDs {
		cands := lookupStepDirByHash(stepDir, xxhash.Sum64String(wantID))
		for _, e := range cands {
			if uint64(e.OffsetInSeg)+uint64(e.Len) > uint64(nh.StepsLen) {
				return nil, ErrCorruptData
			}
			stepPayloadOff := uint64(nh.StepsOff) + uint64(e.OffsetInSeg)
			if stepPayloadOff+uint64(e.Len) > uint64(rh.PayloadLen) {
				return nil, ErrCorruptData
			}
			frame, err := readRecSlice(uint32(stepPayloadOff), e.Len)
			if err != nil {
				return nil, err
			}
			if crc32c(frame) != e.CRC32C {
				return nil, ErrCorruptData
			}
			gotID, stepData, err := decodeStepFrame(frame)
			if err != nil {
				return nil, err
			}
			if gotID == wantID {
				out = append(out, ColdStep{
					ID:         gotID,
					Data:       stepData,
					StackIndex: e.StackIndex,
					Flags:      e.Flags,
				})
				break
			}
		}
	}
	return out, nil
}

// ReadRun reads and CRC32C-verifies the complete ColdRunData at loc without
// owning s.mu across disk I/O.
func (s *Store) ReadRun(loc ColdLoc) (_ *ColdRunData, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}

	if !isManifest {
		defer s.unpinBlockForRead(slot)
		return s.readNormalRun(blockID, blockEpoch, pageOff, pageCnt)
	}

	m, err := s.readManifest(blockID, blockEpoch, pageOff, pageCnt)
	s.unpinBlockForRead(slot)
	if err != nil {
		return nil, err
	}

	ranges := make([]segRange, 0, len(m.StepDir)+1)
	if m.Header.EventsSegIdx != EventsInlineSegIdx && m.Header.EventsLen > 0 {
		ranges = append(ranges, segRange{
			startSegIdx: m.Header.EventsSegIdx,
			offInSeg:    m.Header.EventsOff,
			length:      m.Header.EventsLen,
		})
	}
	for _, e := range m.StepDir {
		ranges = append(ranges, segRange{
			startSegIdx: e.SegIdx,
			offInSeg:    e.OffsetInSeg,
			length:      e.Len,
		})
	}

	segPins, err := s.validateAndPinSegments(m.Segments, ranges)
	if err != nil {
		return nil, err
	}
	defer s.unpinBlocksForRead(segPins)

	return s.assembleManifestRunUnpinned(m)
}

// ReadDefers reads only the DeferBytes section for the run at loc without
// touching any Jumbo blocks or owning s.mu across disk I/O.
func (s *Store) ReadDefers(loc ColdLoc) (_ []byte, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}
	defer s.unpinBlockForRead(slot)

	if isManifest {
		m, err := s.readManifest(blockID, blockEpoch, pageOff, pageCnt)
		if err != nil {
			return nil, err
		}
		return m.DeferBytes, nil
	}
	rh, payload, err := s.readRecordFrame(blockID, blockEpoch, pageOff, pageCnt)
	if err != nil {
		return nil, err
	}
	if rh.RecordType != RecNormalRun {
		return nil, ErrCorruptData
	}
	nh, err := decodeNeedleHeader(payload)
	if err != nil {
		return nil, err
	}
	defS, defE, err := checkSliceRange(len(payload), nh.DeferOff, nh.DeferLen)
	if err != nil {
		return nil, err
	}
	return cloneBytes(payload[defS:defE]), nil
}

// ReadStack reads only the StackIDs slice for the run at loc without touching
// any Jumbo blocks, decoding step payloads, or owning s.mu across disk I/O.
func (s *Store) ReadStack(loc ColdLoc) (_ []string, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}
	defer s.unpinBlockForRead(slot)

	if isManifest {
		m, err := s.readManifest(blockID, blockEpoch, pageOff, pageCnt)
		if err != nil {
			return nil, err
		}
		return m.StackIDs, nil
	}
	rh, payload, err := s.readRecordFrame(blockID, blockEpoch, pageOff, pageCnt)
	if err != nil {
		return nil, err
	}
	if rh.RecordType != RecNormalRun {
		return nil, ErrCorruptData
	}
	nh, err := decodeNeedleHeader(payload)
	if err != nil {
		return nil, err
	}
	stS, stE, err := checkSliceRange(len(payload), nh.StackOff, nh.StackLen)
	if err != nil {
		return nil, err
	}
	return decodeStackIDs(payload[stS:stE])
}

// ReadStepInputs reads only the StepInBytes section for the run at loc without
// touching any Jumbo blocks, decoding step payloads, or owning s.mu across I/O.
func (s *Store) ReadStepInputs(loc ColdLoc) (_ []byte, retErr error) {
	start := s.clock.MonoNow()
	defer func() { s.recordReadOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}
	defer s.unpinBlockForRead(slot)

	if isManifest {
		m, err := s.readManifest(blockID, blockEpoch, pageOff, pageCnt)
		if err != nil {
			return nil, err
		}
		return m.StepInBytes, nil
	}
	rh, payload, err := s.readRecordFrame(blockID, blockEpoch, pageOff, pageCnt)
	if err != nil {
		return nil, err
	}
	if rh.RecordType != RecNormalRun {
		return nil, ErrCorruptData
	}
	nh, err := decodeNeedleHeader(payload)
	if err != nil {
		return nil, err
	}
	siS, siE, err := checkSliceRange(len(payload), nh.StepInOff, nh.StepInLen)
	if err != nil {
		return nil, err
	}
	return cloneBytes(payload[siS:siE]), nil
}

func (s *Store) readRecordFrameFromFile(f sys.File, wantEpoch uint64, pageOff, pageCnt uint16) (RecordHeader, []byte, error) {
	buf := make([]byte, int(pageCnt)*PageSize)
	n, err := s.io.Pread(f, buf, int64(pageOff)*PageSize)
	if err != nil || n != len(buf) {
		if err != nil && !errors.Is(err, io.EOF) {
			return RecordHeader{}, nil, err
		}
		return RecordHeader{}, nil, ErrCorruptData
	}
	rh, payload, err := verifyRecordFrame(buf)
	if err != nil {
		return RecordHeader{}, nil, err
	}
	if rh.BlockEpoch != wantEpoch || rh.PageCount != pageCnt {
		return RecordHeader{}, nil, ErrCorruptData
	}
	return rh, payload, nil
}

func (s *Store) readRecordFrame(blockID uint32, wantEpoch uint64, pageOff, pageCnt uint16) (RecordHeader, []byte, error) {
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return RecordHeader{}, nil, err
	}
	defer s.releaseHandle(h)

	return s.readRecordFrameFromFile(h.file, wantEpoch, pageOff, pageCnt)
}

func (s *Store) readNormalRun(blockID uint32, wantEpoch uint64, pageOff, pageCnt uint16) (*ColdRunData, error) {
	rh, payload, err := s.readRecordFrame(blockID, wantEpoch, pageOff, pageCnt)
	if err != nil {
		return nil, err
	}
	if rh.RecordType != RecNormalRun {
		return nil, ErrCorruptData
	}
	return decodeNormalRunPayload(rh.RunID, rh.Generation, payload)
}

func (s *Store) readManifest(blockID uint32, wantEpoch uint64, pageOff, pageCnt uint16) (*parsedManifest, error) {
	rh, payload, err := s.readRecordFrame(blockID, wantEpoch, pageOff, pageCnt)
	if err != nil {
		return nil, err
	}
	if rh.RecordType != RecManifest {
		return nil, ErrCorruptData
	}
	m, err := decodeManifestPayload(rh.RunID, rh.Generation, payload)
	if err != nil {
		return nil, err
	}
	m.Summary = rh.Summary
	return m, nil
}

func (s *Store) readManifestLocked(blockID uint32, wantEpoch uint64, pageOff, pageCnt uint16) (*parsedManifest, error) {
	return s.readManifest(blockID, wantEpoch, pageOff, pageCnt)
}

type segRange struct {
	startSegIdx uint8
	offInSeg    uint32
	length      uint32
}

// validateSegmentRangeLocked checks segment bounds, BlockState matching
// SegFlagJumbo vs SegFlagDelta, BlockEpoch, span continuity, and capacity,
// appending any newly seen *blockSlot to *pins (when pins != nil).
// the caller locks s.mu for reading or writing.
func (s *Store) validateSegmentRangeLocked(
	segments []SegmentEntry,
	r segRange,
	seen map[uint32]struct{},
	pins *[]*blockSlot,
) error {
	if r.length == 0 {
		return nil
	}
	if uint64(r.length) > MaxRunBytes+(1<<20) {
		return ErrCorruptData
	}
	rem := uint64(r.length)
	curSeg := int(r.startSegIdx)
	curOff := uint64(r.offInSeg)
	for rem > 0 {
		if curSeg >= len(segments) {
			return ErrCorruptData
		}
		seg := segments[curSeg]
		meta, ok := s.blocks[seg.BlockID]
		if !ok || meta.State == BlockFree || meta.recycling || (meta.BlockEpoch&MaxSegmentEpoch) != seg.BlockEpoch {
			return ErrInvalidColdLoc
		}
		var segCap uint64
		switch {
		case seg.Flags&SegFlagJumbo != 0:
			if seg.Flags&SegFlagDelta != 0 || meta.State != BlockJumbo {
				return ErrCorruptData
			}
			if curSeg > int(r.startSegIdx) && seg.Flags&SegFlagSpanCont == 0 {
				return ErrCorruptData
			}
			segCap = JumboUsableBytes
		case seg.Flags&SegFlagDelta != 0:
			if meta.State == BlockJumbo {
				return ErrCorruptData
			}
			if seg.PageOff == 0 || seg.PageCnt == 0 || int(seg.PageOff)+int(seg.PageCnt) > BlockPages {
				return ErrCorruptData
			}
			segCap = uint64(seg.PageCnt)*PageSize - RecordHeaderSize
			if curOff >= segCap || rem > segCap-curOff {
				return ErrCorruptData
			}
		default:
			return ErrCorruptData
		}
		if curOff >= segCap {
			return ErrCorruptData
		}
		if pins != nil {
			if _, dup := seen[seg.BlockID]; !dup {
				seen[seg.BlockID] = struct{}{}
				*pins = append(*pins, meta)
			}
		}
		avail := segCap - curOff
		take := rem
		if take > avail {
			take = avail
		}
		rem -= take
		curSeg++
		curOff = 0
	}
	return nil
}

func (s *Store) validateAndPinSegments(segments []SegmentEntry, ranges []segRange) ([]*blockSlot, error) {
	if len(ranges) == 0 {
		return nil, nil
	}
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, ErrStoreClosed
	}
	seen := make(map[uint32]struct{}, len(segments))
	pins := make([]*blockSlot, 0, len(segments))
	for _, r := range ranges {
		if err := s.validateSegmentRangeLocked(segments, r, seen, &pins); err != nil {
			s.mu.RUnlock()
			return nil, err
		}
	}
	for _, slot := range pins {
		slot.readPins.Add(1)
	}
	s.mu.RUnlock()
	return pins, nil
}

func (s *Store) readSegmentRangeUnpinned(segments []SegmentEntry, startSegIdx uint8, offInSeg, length uint32) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	out := make([]byte, int(length))
	written := 0
	rem := int(length)
	curSeg := int(startSegIdx)
	curOff := int(offInSeg)

	for rem > 0 {
		seg := segments[curSeg]
		var baseOff, segCap int
		if seg.Flags&SegFlagJumbo != 0 {
			baseOff = PageSize
			segCap = JumboUsableBytes
		} else {
			baseOff = int(seg.PageOff)*PageSize + RecordHeaderSize
			segCap = int(seg.PageCnt)*PageSize - RecordHeaderSize
		}
		avail := segCap - curOff
		take := rem
		if take > avail {
			take = avail
		}

		fileStart := baseOff + curOff
		fileEnd := fileStart + take
		alignedStart := fileStart &^ (PageSize - 1)
		alignedEnd := alignUpPage(fileEnd)

		h, err := s.acquireHandle(seg.BlockID)
		if err != nil {
			return nil, err
		}
		buf := make([]byte, alignedEnd-alignedStart)
		n, err := s.io.Pread(h.file, buf, int64(alignedStart))
		s.releaseHandle(h)
		if err != nil || n != len(buf) {
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			return nil, ErrCorruptData
		}

		copy(out[written:written+take], buf[fileStart-alignedStart:fileStart-alignedStart+take])
		written += take
		rem -= take
		curSeg++
		curOff = 0
	}
	return out, nil
}

func (s *Store) assembleManifestRunUnpinned(m *parsedManifest) (*ColdRunData, error) {
	eventsBytes := m.InlineEvents
	if m.Header.EventsSegIdx != EventsInlineSegIdx && m.Header.EventsLen > 0 {
		ev, err := s.readSegmentRangeUnpinned(m.Segments, m.Header.EventsSegIdx, m.Header.EventsOff, m.Header.EventsLen)
		if err != nil {
			return nil, err
		}
		if crc32c(ev) != m.Header.EventsCRC32C {
			return nil, ErrCorruptData
		}
		eventsBytes = ev
	}

	steps := make([]ColdStep, 0, len(m.StepDir))
	for _, e := range m.StepDir {
		raw, err := s.readSegmentRangeUnpinned(m.Segments, e.SegIdx, e.OffsetInSeg, e.Len)
		if err != nil {
			return nil, err
		}
		if crc32c(raw) != e.CRC32C {
			return nil, ErrCorruptData
		}
		id, stepData, err := decodeStepFrame(raw)
		if err != nil {
			return nil, err
		}
		steps = append(steps, ColdStep{
			ID:         id,
			Data:       stepData,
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
		EventsBytes: eventsBytes,
		StackIDs:    m.StackIDs,
		Steps:       steps,
	}, nil
}

// readManifestRunWriteLocked validates, pins and reads the complete
// ColdRunData of a parsed Manifest for AppendDelta segment compaction.  the
// caller locks writeMu and does not lock s.mu.  the pins stop defrag, which
// runs without writeMu, from recycling a segment block during the read.
func (s *Store) readManifestRunWriteLocked(m *parsedManifest) (*ColdRunData, error) {
	ranges := make([]segRange, 0, len(m.StepDir)+1)
	if m.Header.EventsSegIdx != EventsInlineSegIdx && m.Header.EventsLen > 0 {
		ranges = append(ranges, segRange{
			startSegIdx: m.Header.EventsSegIdx,
			offInSeg:    m.Header.EventsOff,
			length:      m.Header.EventsLen,
		})
	}
	for _, e := range m.StepDir {
		ranges = append(ranges, segRange{
			startSegIdx: e.SegIdx,
			offInSeg:    e.OffsetInSeg,
			length:      e.Len,
		})
	}
	pins, err := s.validateAndPinSegments(m.Segments, ranges)
	if err != nil {
		return nil, err
	}
	defer s.unpinBlocksForRead(pins)
	return s.assembleManifestRunUnpinned(m)
}

// DeleteRun accounts for deleting a cold run at loc:
//   - NormalRun: decrements BlockTable[blockID].LiveBytes, enqueues TOMBSTONE,
//     returns deduplicated BlockRefs covering loc plus all on-disk blocks
//     containing any version of runID.
//   - Manifest run: queues owned unreferenced Jumbo blocks onto
//     pendingFreeJumbos (freed only after FlushTombstones makes the tombstone
//     Fdatasync-durable), decrements LiveBytes on the Manifest and unshared
//     DeltaSegment blocks, removes LargeRunBlocks[loc], enqueues TOMBSTONE,
//     and returns deduplicated standard BlockRefs (including all runBlocks for
//     runID).
//
// DeleteRun NEVER performs disk writes or auto-flushes tombstones (and does not
// acquire writeMu so deletes never stall behind concurrent cold Fdatasyncs).
// Callers must flush the WAL first and then invoke FlushTombstones explicitly;
// the returned []TombstoneEntry slice is always nil.
func (s *Store) DeleteRun(runID ulid.ULID, gen uint32, loc ColdLoc) ([]BlockRef, []TombstoneEntry, error) {
	return s.DeleteRunWithLSN(runID, gen, loc, 0)
}

// DeleteRunWithLSN queues a cold tombstone fenced by walLSN (0 = unfenced) so
// FlushTombstonesUpTo and SealActiveBlockUpTo never persist this tombstone or
// free its Jumbo blocks before walLSN is durable in the WAL.
func (s *Store) DeleteRunWithLSN(runID ulid.ULID, gen uint32, loc ColdLoc, walLSN uint64) ([]BlockRef, []TombstoneEntry, error) {
	if err := s.beginOp(); err != nil {
		return nil, nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, nil, ErrInvalidColdLoc
	}

	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	// If loc is a Manifest not currently tracked in largeRuns (e.g., stale or
	// already-superseded Manifest loc), pin the block for read and read it off
	// s.mu before acquiring s.mu.Lock().
	var fallbackAcct *largeRunAccounting
	if isManifest {
		s.mu.RLock()
		if err := s.checkWritableLocked(); err != nil {
			s.mu.RUnlock()
			return nil, nil, err
		}
		_, inMap := s.largeRuns[loc]
		var (
			fallbackSlot  *blockSlot
			fallbackEpoch uint64
		)
		if !inMap {
			if meta, mok := s.blocks[blockID]; mok && meta.State != BlockFree && !meta.recycling && epochToBlockGen(meta.BlockEpoch) == blockGen {
				meta.readPins.Add(1)
				fallbackSlot = meta
				fallbackEpoch = meta.BlockEpoch
			}
		}
		s.mu.RUnlock()
		if fallbackSlot != nil {
			if m, err := s.readManifest(blockID, fallbackEpoch, pageOff, pageCnt); err == nil {
				fallbackAcct = buildLargeRunAccounting(m.RunID, loc, m.Generation, m.Segments)
			}
			s.unpinBlockForRead(fallbackSlot)
		}
	}

	s.mu.Lock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.Unlock()
		return nil, nil, err
	}

	var targets []BlockRef
	seen := make(map[BlockRef]struct{})
	addTarget := func(ref BlockRef) {
		if _, ok := seen[ref]; !ok {
			seen[ref] = struct{}{}
			targets = append(targets, ref)
		}
	}

	if !isManifest {
		if meta, ok := s.blocks[blockID]; ok && meta.State != BlockFree && epochToBlockGen(meta.BlockEpoch) == blockGen {
			s.decLiveBytesLocked(blockID, blockGen, pageCnt)
			addTarget(BlockRef{BlockID: blockID, BlockEpoch: meta.BlockEpoch})
		}
	} else {
		acct, inMap := s.largeRuns[loc]
		if !inMap {
			acct = fallbackAcct
		}

		// Step 1: Defer Jumbo freeing until FlushTombstones persists the
		// tombstone with Fdatasync so crashing before FlushTombstones leaves
		// the live Manifest + Jumbo run 100% recoverable. Keep acct.JumboBlocks
		// intact until deleteLargeRunLocked decrements jumboRefCount below.
		if acct != nil {
			for _, jb := range acct.JumboBlocks {
				if !s.isJumboReferencedElsewhereLocked(jb, loc) {
					s.pendingFreeJumbos = append(s.pendingFreeJumbos, pendingFreeJumbo{ref: jb, walLSN: walLSN})
				}
			}
		}

		// Step 2: Atomically decrement LiveBytes and collect target blocks.
		if meta, mok := s.blocks[blockID]; mok && meta.State != BlockFree && epochToBlockGen(meta.BlockEpoch) == blockGen {
			if inMap {
				s.decLiveBytesLocked(blockID, blockGen, pageCnt)
			}
			addTarget(BlockRef{BlockID: blockID, BlockEpoch: meta.BlockEpoch})
		}

		if acct != nil {
			for _, dr := range acct.DeltaRefs {
				if dMeta, dok := s.blocks[dr.BlockID]; dok && dMeta.State != BlockFree && dMeta.BlockEpoch == dr.BlockEpoch {
					if inMap && !s.isDeltaReferencedElsewhereLocked(dr, loc) {
						s.decLiveBytesByEpochLocked(dr.BlockID, dr.BlockEpoch, dr.PageCnt)
					}
					addTarget(BlockRef{BlockID: dr.BlockID, BlockEpoch: dr.BlockEpoch})
				}
			}
			if inMap {
				peer := acct.relocPeer
				s.deleteLargeRunLocked(loc)
				if peer != 0 {
					if peerAcct, pok := s.largeRuns[peer]; pok && peerAcct.relocPeer == loc {
						if acct.isRelocTarget {
							peerBID, _, _, _, peerBGen := DecodeColdLoc(peer)
							if pMeta, pmok := s.blocks[peerBID]; pmok && pMeta.State != BlockFree && epochToBlockGen(pMeta.BlockEpoch) == peerBGen {
								addTarget(BlockRef{BlockID: peerBID, BlockEpoch: pMeta.BlockEpoch})
							}
							for _, pdr := range peerAcct.DeltaRefs {
								if pdMeta, pdok := s.blocks[pdr.BlockID]; pdok && pdMeta.State != BlockFree && pdMeta.BlockEpoch == pdr.BlockEpoch {
									addTarget(BlockRef{BlockID: pdr.BlockID, BlockEpoch: pdr.BlockEpoch})
								}
							}
						}
						peerAcct.relocPeer = 0
						s.deleteLargeRunLocked(peer)
					}
				}
			}
			acct.JumboBlocks = nil
		}
	}

	// include every non-recycled standard block containing ANY version of runID
	// (including superseded generations and concurrent defrag copies).
	var bidStack [8]uint32
	if bids := s.runBlockIdx.blockIDs(runID, bidStack[:0]); len(bids) > 0 {
		if len(bids) == 1 {
			if bs, ok := s.blocks[bids[0]]; ok && bs.State != BlockFree {
				addTarget(BlockRef{BlockID: bids[0], BlockEpoch: bs.BlockEpoch})
			}
		} else {
			sort.Slice(bids, func(i, j int) bool { return bids[i] < bids[j] })
			for _, bid := range bids {
				if bs, ok := s.blocks[bid]; ok && bs.State != BlockFree {
					addTarget(BlockRef{BlockID: bid, BlockEpoch: bs.BlockEpoch})
				}
			}
		}
	}

	s.tombSeq++
	s.pendingTombstones = append(s.pendingTombstones, pendingTombstone{
		TombstoneEntry: TombstoneEntry{
			RunID:      runID,
			Generation: gen,
			WALlsn:     walLSN,
		},
		seq: s.tombSeq,
	})
	s.mu.Unlock()
	return targets, nil, nil
}

// PendingTombstones returns the number of queued tombstone entries that no
// flush has started to write.  it leaves out the entries that a running
// flush writes, so a caller that flushes at a threshold does not start a
// second flush for them.
func (s *Store) PendingTombstones() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.pendingTombstones) - s.tombInFlight
}

// hasPendingTombstone reports whether any unflushed tombstone is queued for runID.
func (s *Store) hasPendingTombstone(runID ulid.ULID) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.pendingTombstones {
		if s.pendingTombstones[i].RunID == runID {
			return true
		}
	}
	return false
}

// FlushTombstones persists all queued TombstoneEntries as RecTombstoneBatch
// records in the active write-block with Fdatasync, queues the deferred Jumbo
// blocks of those runs for RecycleFreedBlocks, and returns the entries this
// call flushed.  with WithDurableLSN it writes only the entries whose WAL LSN
// is durable.  a call returns without an Fdatasync when another flush already
// made every entry queued before the call durable.
func (s *Store) FlushTombstones() ([]TombstoneEntry, error) {
	return s.flushTombstonesWithFence(0, false)
}

// FlushTombstonesUpTo persists only queued TombstoneEntries whose WALlsn == 0
// or WALlsn <= maxWALlsn, queues only their deferred Jumbo blocks for
// RecycleFreedBlocks, and leaves any tombstones with WALlsn > maxWALlsn queued
// in memory.
func (s *Store) FlushTombstonesUpTo(maxWALlsn uint64) ([]TombstoneEntry, error) {
	return s.flushTombstonesWithFence(maxWALlsn, true)
}

// tombFence returns the WAL LSN limit for a tombstone flush.  the durable LSN
// from WithDurableLSN lowers any limit the caller gives.
func (s *Store) tombFence(maxWALlsn uint64, hasLimit bool) (uint64, bool) {
	if s.durableLSN == nil {
		return maxWALlsn, hasLimit
	}
	durable := s.durableLSN()
	if hasLimit && maxWALlsn < durable {
		return maxWALlsn, true
	}
	return durable, true
}

func tombEligible(walLSN, fence uint64, limited bool) bool {
	return !limited || walLSN == 0 || walLSN <= fence
}

// hasUnflushedTombstonesLocked reports whether a pending tombstone queued at
// or before seq, or a deferred Jumbo free, is eligible under fence.  the caller
// locks s.mu.
func (s *Store) hasUnflushedTombstonesLocked(seq, fence uint64, limited bool) bool {
	for i := range s.pendingTombstones {
		pt := &s.pendingTombstones[i]
		if pt.seq <= seq && tombEligible(pt.WALlsn, fence, limited) {
			return true
		}
	}
	for _, pj := range s.pendingFreeJumbos {
		if tombEligible(pj.walLSN, fence, limited) {
			return true
		}
	}
	return false
}

// flushTombstonesWithFence is a group commit.  a caller needs only the
// tombstones queued before it started, and returns without an Fdatasync when
// an earlier flush wrote them.  a flush writes every eligible pending
// tombstone, so it also covers the callers that wait for writeMu behind it.
func (s *Store) flushTombstonesWithFence(maxWALlsn uint64, hasLimit bool) (_ []TombstoneEntry, retErr error) {
	if err := s.beginOp(); err != nil {
		s.writeErrors.Add(1)
		return nil, err
	}
	defer s.endOp()
	defer func() {
		if retErr != nil {
			s.writeErrors.Add(1)
		}
	}()

	fence, limited := s.tombFence(maxWALlsn, hasLimit)
	s.mu.RLock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.RUnlock()
		return nil, err
	}
	want := s.tombSeq
	need := s.hasUnflushedTombstonesLocked(want, fence, limited)
	s.mu.RUnlock()
	if !need {
		return nil, nil
	}

	if s.flushWaitHook != nil {
		s.flushWaitHook()
	}
	var flushed []TombstoneEntry
	defer func() {
		s.notifyTombstonesFlushed(flushed)
	}()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.RLock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.RUnlock()
		return nil, err
	}
	need = s.hasUnflushedTombstonesLocked(want, fence, limited)
	s.mu.RUnlock()
	if !need {
		return nil, nil
	}
	var err error
	flushed, err = s.flushTombstonesUpToWriteLocked(maxWALlsn, hasLimit)
	return flushed, err
}

func (s *Store) recordRunBlockLocked(runID ulid.ULID, blockID uint32) error {
	return s.runBlockIdx.add(runID, blockID)
}

func (s *Store) pruneBlockRunsLocked(blockID uint32, runIDs []ulid.ULID) {
	for _, runID := range runIDs {
		s.runBlockIdx.remove(runID, blockID)
	}
}

// HasOnDiskBlocks reports whether any non-recycled standard block currently
// contains any version (RecNormalRun, RecManifest, or RecDeltaSegment) of runID.
func (s *Store) HasOnDiskBlocks(runID ulid.ULID) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.runBlockIdx.has(runID)
}

// RunBlockRefs returns a sorted copy of all non-recycled standard BlockRefs
// currently containing any version of runID.
func (s *Store) RunBlockRefs(runID ulid.ULID) []BlockRef {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var bidStack [8]uint32
	bids := s.runBlockIdx.blockIDs(runID, bidStack[:0])
	if len(bids) == 0 {
		return nil
	}
	out := make([]BlockRef, 0, len(bids))
	for _, bid := range bids {
		if bs, ok := s.blocks[bid]; ok && bs.State != BlockFree {
			out = append(out, BlockRef{BlockID: bid, BlockEpoch: bs.BlockEpoch})
		}
	}
	if len(out) == 0 {
		return nil
	}
	if len(out) > 1 {
		sort.Slice(out, func(i, j int) bool {
			if out[i].BlockID != out[j].BlockID {
				return out[i].BlockID < out[j].BlockID
			}
			return out[i].BlockEpoch < out[j].BlockEpoch
		})
	}
	return out
}

func (s *Store) recordTombstoneBatchLocked(blockID uint32, entries []TombstoneEntry) error {
	for _, te := range entries {
		if err := s.tombBlockIdx.upsert(te.RunID, blockID, te.Generation); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) pruneBlockTombstonesLocked(blockID uint32, runIDs []ulid.ULID) {
	for _, runID := range runIDs {
		s.tombBlockIdx.remove(runID, blockID)
	}
}

// MaxTombstoneGen returns the highest generation among all pending (unflushed)
// and live on-disk cold tombstones for runID, or 0 if no active cold tombstone
// exists for runID.
func (s *Store) MaxTombstoneGen(runID ulid.ULID) uint32 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var maxGen uint32
	for _, te := range s.pendingTombstones {
		if te.RunID == runID && te.Generation > maxGen {
			maxGen = te.Generation
		}
	}
	if g := s.tombBlockIdx.maxGen(runID); g > maxGen {
		maxGen = g
	}
	return maxGen
}

// queuePendingFreeJumbosLocked moves the eligible deferred Jumbo frees, whose
// tombstones are durable, to recycleQueue.  eligible keeps the order of
// s.pendingFreeJumbos, and the caller locks s.mu.
func (s *Store) queuePendingFreeJumbosLocked(eligible []pendingFreeJumbo) {
	j := 0
	kept := s.pendingFreeJumbos[:0]
	for _, cur := range s.pendingFreeJumbos {
		if j < len(eligible) && cur == eligible[j] {
			j++
			if !s.isJumboReferencedAnyLocked(cur.ref) {
				s.queueJumboRecycleLocked(cur.ref)
			}
			continue
		}
		kept = append(kept, cur)
	}
	clear(s.pendingFreeJumbos[len(kept):])
	s.pendingFreeJumbos = kept
}

// removePendingTombstonesLocked removes committed from s.pendingTombstones.
// committed keeps the order of s.pendingTombstones, and the caller locks s.mu.
func (s *Store) removePendingTombstonesLocked(committed []TombstoneEntry) {
	j := 0
	kept := s.pendingTombstones[:0]
	for _, cur := range s.pendingTombstones {
		if j < len(committed) && cur.TombstoneEntry == committed[j] {
			j++
			continue
		}
		kept = append(kept, cur)
	}
	clear(s.pendingTombstones[len(kept):])
	s.pendingTombstones = kept
}

// writeTombstonePagesWriteLocked writes entries as coalesced 1-page
// RecTombstoneBatch records into the active block off s.mu, calling
// onCommittedLocked atomically under s.mu.Lock() for each durable chunk.
// the caller locks writeMu and leaves s.mu unlocked.
func (s *Store) writeTombstonePagesWriteLocked(
	entries []TombstoneEntry,
	onCommittedLocked func(blockID uint32, blockEpoch uint64, committed []TombstoneEntry),
) error {
	for off := 0; off < len(entries); {
		s.mu.RLock()
		activeID := s.activeBlockID
		activeCursor := s.activeCursor
		activeEntryCnt := len(s.activeEntries)
		s.mu.RUnlock()

		// Ensure active block has space for at least 1 tombstone page.
		if activeID != 0 {
			neededFooter := footerPagesForEntries(activeEntryCnt + 1)
			if int(activeCursor)+1 > BlockPages-int(neededFooter) {
				if err := s.sealActiveBlockWriteLocked(); err != nil {
					return err
				}
				activeID = 0
			}
		}
		if activeID == 0 {
			if err := s.initStandardBlockWriteLocked(); err != nil {
				return err
			}
			s.mu.RLock()
			activeCursor = s.activeCursor
			activeEntryCnt = len(s.activeEntries)
			s.mu.RUnlock()
		}

		var specs []batchRecordSpec
		chunkStart := off
		chunkEnd := off
		for chunkEnd < len(entries) && len(specs)*PageSize+PageSize <= coldBatchWriteMaxBytes {
			nextPages := len(specs) + 1
			neededFooter := footerPagesForEntries(activeEntryCnt + nextPages)
			if int(activeCursor)+nextPages > BlockPages-int(neededFooter) {
				break
			}
			pageEnd := chunkEnd + MaxTombstonesPerPage
			if pageEnd > len(entries) {
				pageEnd = len(entries)
			}
			payload := encodeTombstoneBatch(entries[chunkEnd:pageEnd])
			specs = append(specs, batchRecordSpec{
				recType:        RecTombstoneBatch,
				payload:        payload,
				pageCnt:        1,
				countLiveBytes: false,
			})
			chunkEnd = pageEnd
		}

		chunkEntries := entries[chunkStart:chunkEnd]
		_, err := s.flushStandardBatchChunkWriteLocked(specs, func(blockID uint32, blockEpoch uint64, _ []batchRecordResult) error {
			if err := s.recordTombstoneBatchLocked(blockID, chunkEntries); err != nil {
				return err
			}
			if onCommittedLocked != nil {
				onCommittedLocked(blockID, blockEpoch, chunkEntries)
			}
			return nil
		})
		if err != nil {
			return err
		}
		off = chunkEnd
	}
	return nil
}

func (s *Store) flushTombstonesWriteLocked() ([]TombstoneEntry, error) {
	return s.flushTombstonesUpToWriteLocked(0, false)
}

// flushTombstonesUpToWriteLocked writes every pending tombstone that is
// eligible under the fence and then queues the deferred Jumbo frees of the
// same runs.  it does no Jumbo recycle I/O, so the flush costs one coalesced
// write and one Fdatasync per chunk.  the caller locks writeMu and does not
// lock s.mu.
func (s *Store) flushTombstonesUpToWriteLocked(maxWALlsn uint64, hasLimit bool) ([]TombstoneEntry, error) {
	fence, limited := s.tombFence(maxWALlsn, hasLimit)
	s.mu.Lock()
	// take the tombstones and the Jumbo frees under one lock, so a Jumbo is
	// queued only after its own tombstone is durable.
	var toFlush []TombstoneEntry
	for i := range s.pendingTombstones {
		if pt := &s.pendingTombstones[i]; tombEligible(pt.WALlsn, fence, limited) {
			toFlush = append(toFlush, pt.TombstoneEntry)
		}
	}
	var eligibleJumbos []pendingFreeJumbo
	for _, pj := range s.pendingFreeJumbos {
		if tombEligible(pj.walLSN, fence, limited) {
			eligibleJumbos = append(eligibleJumbos, pj)
		}
	}
	s.tombInFlight = len(toFlush)
	s.mu.Unlock()

	if len(toFlush) == 0 && len(eligibleJumbos) == 0 {
		return nil, nil
	}

	var flushed []TombstoneEntry
	if len(toFlush) > 0 {
		flushed = make([]TombstoneEntry, 0, len(toFlush))
		err := s.writeTombstonePagesWriteLocked(toFlush, func(_ uint32, _ uint64, committed []TombstoneEntry) {
			s.removePendingTombstonesLocked(committed)
			s.tombInFlight -= len(committed)
			flushed = append(flushed, committed...)
		})
		if err != nil {
			s.mu.Lock()
			s.tombInFlight = 0
			s.mu.Unlock()
			return flushed, err
		}
	}
	s.mu.Lock()
	s.tombInFlight = 0
	s.queuePendingFreeJumbosLocked(eligibleJumbos)
	s.mu.Unlock()
	return flushed, nil
}

// hasValidRecordAfterLocked probes pages (failedPageOff+1)..(BlockPages-1)
// (within size) for any valid, CRC32C-verified record belonging to blockEpoch
// that was written in a strictly later write than failedPageOff.
//
// Records stamped with batchCount > 1 and batchFirst <= failedPageOff belong to
// the SAME uncommitted coalesced batch Pwrite (WriteRunsBatch or batched defrag)
// that tore at failedPageOff under PowerLossReorderSubset, so they are skipped
// rather than mistaken for mid-block bit-rot.
func (s *Store) hasValidRecordAfterLocked(f sys.File, size int64, blockEpoch uint64, failedPageOff int) (bool, error) {
	pBuf := make([]byte, PageSize)
	for p := failedPageOff + 1; p < BlockPages && int64(p+1)*PageSize <= size; p++ {
		nr, err := s.io.Pread(f, pBuf, int64(p)*PageSize)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return false, err
		}
		if nr != PageSize {
			break
		}
		rh, err := decodeRecordHeader(pBuf)
		if err != nil || rh.BlockEpoch != blockEpoch || rh.PageCount == 0 {
			continue
		}
		if p+int(rh.PageCount) > BlockPages || int64(p+int(rh.PageCount))*PageSize > size {
			continue
		}
		full := pBuf
		if rh.PageCount > 1 {
			full = make([]byte, int(rh.PageCount)*PageSize)
			copy(full[:PageSize], pBuf)
			extra := int(rh.PageCount-1) * PageSize
			nr2, err := s.io.Pread(f, full[PageSize:], int64(p+1)*PageSize)
			if err != nil {
				if errors.Is(err, io.EOF) {
					continue
				}
				return false, err
			}
			if nr2 != extra {
				continue
			}
		}
		if vrh, _, err := verifyRecordFrame(full); err == nil {
			batchFirst, batchCount := unpackBatchReserved(vrh.Reserved)
			if batchCount > 1 && batchFirst >= 1 && int(batchFirst) <= failedPageOff {
				// Surviving record from the same uncommitted torn batch; skip past it.
				p += int(vrh.PageCount) - 1
				continue
			}
			return true, nil
		}
	}
	return false, nil
}

type blockScanKind uint8

const (
	scanUncommittedOrFree blockScanKind = iota
	scanCorruptJumbo
	scanJumbo
	scanSealed
	scanEmptyFree
	scanUnsealed
)

type blockScanResult struct {
	blockID uint32
	kind    blockScanKind
	err     error

	hdr            BlockHeader
	size           int64
	corruptEpoch   uint64
	alignedPayload int64

	entries     []FooterEntry
	entrySeqs   []uint64 // parallel to entries for scanUnsealed
	tombstones  []TombstoneEntry
	maxWriteSeq uint64
	pageOff     uint16
}

type recoverScanScratch struct {
	page0    []byte
	page1    []byte
	page1023 []byte
	vBuf     []byte
}

func (sc *recoverScanScratch) init() {
	if sc.page0 == nil {
		sc.page0 = make([]byte, PageSize)
		sc.page1 = make([]byte, PageSize)
		sc.page1023 = make([]byte, PageSize)
	}
}

// scanBlockFileForRecover performs the read-only scan of a single cold
// block file without touching Store locks or the shared LRU handle cache. It
// opens the file directly, advises POSIX_FADV_DONTNEED before closing, and
// returns a compact parsed result consumed in deterministic blockID order.
func (s *Store) scanBlockFileForRecover(blockID uint32, name string, sc *recoverScanScratch) blockScanResult {
	sc.init()

	f, err := s.fs.Open(name)
	if err != nil {
		return blockScanResult{blockID: blockID, err: err}
	}
	defer func() {
		adviseDontNeed(f, 0, 0)
		_ = f.Close()
	}()

	size, err := f.Size()
	if err != nil {
		return blockScanResult{blockID: blockID, err: err}
	}
	if size < PageSize {
		// Uncommitted brand-new block file (0-byte or partial header before
		// page 0 was durable); reset cleanly in recovery unless referenced.
		return blockScanResult{blockID: blockID, kind: scanUncommittedOrFree}
	}

	n, err := s.io.Pread(f, sc.page0, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return blockScanResult{blockID: blockID, err: err}
	}
	var hdr BlockHeader
	headerOK := n == PageSize
	if headerOK {
		hdr, err = decodeBlockHeader(sc.page0)
		if err != nil || hdr.BlockID != blockID || hdr.BlockEpoch == 0 {
			headerOK = false
		}
	}
	if !headerOK {
		if size < 2*PageSize {
			// Uncommitted brand-new or recycling block whose Page 0 tore
			// before Page 1 was written.
			return blockScanResult{blockID: blockID, kind: scanUncommittedOrFree}
		}
		// size >= 2*PageSize with corrupt/torn Page 0: inspect Page 1.
		n1, err1 := s.io.Pread(f, sc.page1, PageSize)
		if err1 != nil && !errors.Is(err1, io.EOF) {
			return blockScanResult{blockID: blockID, err: err1}
		}
		if n1 == PageSize {
			if sc.page1[0] == recordMagic[0] && sc.page1[1] == recordMagic[1] &&
				sc.page1[2] == recordMagic[2] && sc.page1[3] == recordMagic[3] {
				// Committed standard block whose Page 0 suffered bit-rot.
				return blockScanResult{blockID: blockID, err: ErrCorruptData}
			}
			if size == 2*PageSize {
				allZero := true
				for _, b := range sc.page1 {
					if b != 0 {
						allZero = false
						break
					}
				}
				if allZero {
					// Uncommitted initStandardBlockWriteLocked (8 KiB Page 0 + zeroed Page 1).
					return blockScanResult{blockID: blockID, kind: scanUncommittedOrFree}
				}
			}
		}
		// non-recordMagic data pages with torn/corrupt Page 0: park for manifest cross-check.
		return blockScanResult{blockID: blockID, kind: scanCorruptJumbo, corruptEpoch: 0}
	}

	// Case 1: Jumbo block.
	if hdr.Flags&FlagBlockJumbo != 0 {
		if hdr.Flags != FlagBlockJumbo || hdr.PayloadLen > JumboUsableBytes ||
			hdr.StepSpanCount == 0 || hdr.StepSpanSeq >= hdr.StepSpanCount {
			return blockScanResult{blockID: blockID, kind: scanCorruptJumbo, corruptEpoch: hdr.BlockEpoch}
		}
		alignedPayload := int64(0)
		if hdr.PayloadLen > 0 {
			alignedPayload = int64(alignUpPage(int(hdr.PayloadLen)))
		}
		if size < int64(PageSize)+alignedPayload {
			return blockScanResult{blockID: blockID, kind: scanCorruptJumbo, corruptEpoch: hdr.BlockEpoch}
		}
		// Verify PayloadCRC32C in bounded 256 KiB 4 KiB-aligned chunks.
		crcOK := true
		if hdr.PayloadLen > 0 {
			const verifyChunkBytes = 256 << 10
			bufSize := alignedPayload
			if bufSize > verifyChunkBytes {
				bufSize = verifyChunkBytes
			}
			if int64(cap(sc.vBuf)) < bufSize {
				sc.vBuf = make([]byte, bufSize)
			}
			vBuf := sc.vBuf[:bufSize]
			var gotCRC uint32
			remainingPayload := int64(hdr.PayloadLen)
			for off := int64(0); off < alignedPayload; {
				chunk := alignedPayload - off
				if chunk > int64(len(vBuf)) {
					chunk = int64(len(vBuf))
				}
				nr, rErr := s.io.Pread(f, vBuf[:chunk], int64(PageSize)+off)
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					return blockScanResult{blockID: blockID, err: rErr}
				}
				if int64(nr) != chunk {
					crcOK = false
					break
				}
				hashLen := chunk
				if hashLen > remainingPayload {
					hashLen = remainingPayload
				}
				if hashLen > 0 {
					gotCRC = crc32.Update(gotCRC, crc32cTable, vBuf[:hashLen])
					remainingPayload -= hashLen
				}
				off += chunk
			}
			if crcOK && gotCRC != hdr.PayloadCRC32C {
				crcOK = false
			}
		} else if hdr.PayloadCRC32C != crc32c(nil) {
			crcOK = false
		}
		if !crcOK {
			return blockScanResult{blockID: blockID, kind: scanCorruptJumbo, corruptEpoch: hdr.BlockEpoch}
		}
		return blockScanResult{
			blockID:        blockID,
			kind:           scanJumbo,
			hdr:            hdr,
			alignedPayload: alignedPayload,
		}
	}

	// Case 2: Sealed standard block — read ONLY Page 1023 (+ remaining footer pages + any tombstone batches).
	if hdr.Flags&FlagBlockSealed != 0 {
		if hdr.Flags != FlagBlockSealed {
			return blockScanResult{blockID: blockID, err: ErrCorruptData}
		}
		if size < BlockSize {
			return blockScanResult{blockID: blockID, err: ErrCorruptData}
		}
		n, err := s.io.Pread(f, sc.page1023, int64(BlockPages-1)*PageSize)
		if err != nil || n != PageSize {
			if err != nil && !errors.Is(err, io.EOF) {
				return blockScanResult{blockID: blockID, err: err}
			}
			return blockScanResult{blockID: blockID, err: ErrCorruptData}
		}
		bt, err := decodeBlockTrailer(sc.page1023)
		if err != nil || bt.BlockEpoch != hdr.BlockEpoch {
			return blockScanResult{blockID: blockID, err: ErrCorruptData}
		}
		footerBuf := sc.page1023
		if bt.FooterPageCount > 1 {
			extra := int(bt.FooterPageCount-1) * PageSize
			footerBuf = make([]byte, int(bt.FooterPageCount)*PageSize)
			startPage := BlockPages - int(bt.FooterPageCount)
			n2, err := s.io.Pread(f, footerBuf[:extra], int64(startPage)*PageSize)
			if err != nil || n2 != extra {
				if err != nil && !errors.Is(err, io.EOF) {
					return blockScanResult{blockID: blockID, err: err}
				}
				return blockScanResult{blockID: blockID, err: ErrCorruptData}
			}
			copy(footerBuf[extra:], sc.page1023)
		}
		entries, err := decodeFooterEntries(footerBuf, bt)
		if err != nil {
			return blockScanResult{blockID: blockID, err: ErrCorruptData}
		}
		var tombstones []TombstoneEntry
		for i := range entries {
			e := &entries[i]
			if e.RecordType == RecTombstoneBatch {
				_, payload, err := s.readRecordFrameFromFile(f, hdr.BlockEpoch, e.PageOff, e.PageCnt)
				if err != nil {
					return blockScanResult{blockID: blockID, err: err}
				}
				ts, err := decodeTombstoneBatch(payload)
				if err != nil {
					return blockScanResult{blockID: blockID, err: err}
				}
				tombstones = append(tombstones, ts...)
			}
		}
		return blockScanResult{
			blockID:     blockID,
			kind:        scanSealed,
			hdr:         hdr,
			entries:     entries,
			tombstones:  tombstones,
			maxWriteSeq: bt.MaxWriteSeq,
		}
	}

	// Case 3: Unsealed standard block — recycled empty block or active block
	// requiring forward scan from Page 1.
	if hdr.Flags != 0 {
		return blockScanResult{blockID: blockID, err: ErrCorruptData}
	}
	if size == PageSize {
		return blockScanResult{blockID: blockID, kind: scanEmptyFree, hdr: hdr}
	}

	var (
		pageOff     uint16 = 1
		entries     []FooterEntry
		entrySeqs   []uint64
		tombstones  []TombstoneEntry
		blockMaxSeq uint64
		stoppedBad  bool
	)
	for int64(pageOff+1)*PageSize <= size && int(pageOff) < BlockPages {
		nr, err := s.io.Pread(f, sc.page1023, int64(pageOff)*PageSize)
		if err != nil || nr != PageSize {
			if err != nil && !errors.Is(err, io.EOF) {
				return blockScanResult{blockID: blockID, err: err}
			}
			stoppedBad = true
			break
		}
		rh, err := decodeRecordHeader(sc.page1023)
		if err != nil || rh.BlockEpoch != hdr.BlockEpoch {
			stoppedBad = true
			break
		}
		if int(pageOff)+int(rh.PageCount) > BlockPages || int64(pageOff+rh.PageCount)*PageSize > size {
			stoppedBad = true
			break
		}
		full := sc.page1023
		if rh.PageCount > 1 {
			full = make([]byte, int(rh.PageCount)*PageSize)
			copy(full[:PageSize], sc.page1023)
			extra := int(rh.PageCount-1) * PageSize
			nr2, err := s.io.Pread(f, full[PageSize:], int64(pageOff+1)*PageSize)
			if err != nil || nr2 != extra {
				if err != nil && !errors.Is(err, io.EOF) {
					return blockScanResult{blockID: blockID, err: err}
				}
				stoppedBad = true
				break
			}
		}
		vrh, payload, err := verifyRecordFrame(full)
		if err != nil {
			stoppedBad = true
			break
		}
		if vrh.RecordType == RecTombstoneBatch {
			ts, err := decodeTombstoneBatch(payload)
			if err != nil {
				stoppedBad = true
				break
			}
			tombstones = append(tombstones, ts...)
		}
		entries = append(entries, FooterEntry{
			RunID:      vrh.RunID,
			PageOff:    pageOff,
			PageCnt:    vrh.PageCount,
			RecordType: vrh.RecordType,
			Flags:      vrh.Flags,
			Generation: vrh.Generation,
			Summary:    vrh.Summary,
		})
		entrySeqs = append(entrySeqs, vrh.WriteSeq)
		if vrh.WriteSeq > blockMaxSeq {
			blockMaxSeq = vrh.WriteSeq
		}
		pageOff += vrh.PageCount
	}
	if stoppedBad {
		hasLater, probeErr := s.hasValidRecordAfterLocked(f, size, hdr.BlockEpoch, int(pageOff))
		if probeErr != nil {
			return blockScanResult{blockID: blockID, err: probeErr}
		}
		if hasLater {
			return blockScanResult{blockID: blockID, err: ErrCorruptData}
		}
	}
	return blockScanResult{
		blockID:     blockID,
		kind:        scanUnsealed,
		hdr:         hdr,
		size:        size,
		pageOff:     pageOff,
		entries:     entries,
		entrySeqs:   entrySeqs,
		tombstones:  tombstones,
		maxWriteSeq: blockMaxSeq,
	}
}

// Recover scans all blk-*.dat files in FileStore, rebuilds BlockTable and
// LargeRunBlocks, verifies sealed footers, forward-scans unsealed active blocks
// (failing closed with ErrCorruptData on mid-block corruption and cleanly
// truncating any genuine torn tail), reconciles tombstones, records complete
// per-run block ownership (runBlocks) and TombstoneTargets, and reclaims any
// orphan Jumbo blocks whose Manifest never committed before a crash.
func (s *Store) Recover() (*RecoveredState, error) {
	var liveRuns map[ulid.ULID]RecoveredRun
	stats, tombTargets, allTombs, err := s.recoverInternal(
		true,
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
	if liveRuns == nil {
		liveRuns = make(map[ulid.ULID]RecoveredRun)
	}
	return &RecoveredState{
		LiveRuns:              liveRuns,
		Tombstones:            allTombs,
		TombstoneTargets:      tombTargets,
		OrphanJumboReclaimed:  stats.OrphanJumboReclaimed,
		SealedBlocksScanned:   stats.SealedBlocksScanned,
		UnsealedBlocksScanned: stats.UnsealedBlocksScanned,
	}, nil
}

// RecoverInto scans all blk-*.dat files in FileStore, rebuilds Store metadata,
// and streams each winning live run to onLive and each non-live tombstoned run
// to onTomb without allocating an intermediate map[ulid.ULID]RecoveredRun.
//
// Callbacks are invoked AFTER s.mu and s.writeMu are released so callers may
// safely acquire engine sprig locks or call ReadMetadataBatch without lock
// ordering inversions.
func (s *Store) RecoverInto(
	onLive func(RecoveredRun) error,
	onTomb func(ulid.ULID, uint32) error,
) (RecoverStats, error) {
	stats, _, _, err := s.recoverInternalWithOpts(false, false, nil, onLive, onTomb)
	return stats, err
}

// RecoverInstalledSnapshotInto recovers freshly installed snapshot block files
// even if the prior cold store latched ErrColdHalted. It does NOT clear the
// halt latch; callers must call ClearHaltOnInstallComplete only after snapshot
// cut verification and install marker removal succeed.
func (s *Store) RecoverInstalledSnapshotInto(
	onLive func(RecoveredRun) error,
	onTomb func(ulid.ULID, uint32) error,
) (RecoverStats, error) {
	stats, _, _, err := s.recoverInternalWithOpts(false, true, nil, onLive, onTomb)
	return stats, err
}

func (s *Store) recoverInternal(
	collectTombTargets bool,
	onLiveCount func(int),
	onLive func(RecoveredRun) error,
	onDeadTomb func(ulid.ULID, uint32) error,
) (RecoverStats, map[ulid.ULID][]BlockRef, map[ulid.ULID]uint32, error) {
	return s.recoverInternalWithOpts(collectTombTargets, false, onLiveCount, onLive, onDeadTomb)
}

func (s *Store) recoverInternalWithOpts(
	collectTombTargets bool,
	allowHalted bool,
	onLiveCount func(int),
	onLive func(RecoveredRun) error,
	onDeadTomb func(ulid.ULID, uint32) error,
) (RecoverStats, map[ulid.ULID][]BlockRef, map[ulid.ULID]uint32, error) {
	if err := s.beginOp(); err != nil {
		return RecoverStats{}, nil, nil, err
	}
	defer s.endOp()

	type unsealedCand struct {
		blockID     uint32
		cursor      uint16
		entries     []FooterEntry
		maxWriteSeq uint64
	}
	type corruptJumboInfo struct {
		epoch uint64
	}
	type blockFile struct {
		id   uint32
		name string
	}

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
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return ErrStoreClosed
		}
		if !allowHalted && s.halted.Load() {
			return ErrColdHalted
		}

		// Close any stale open handles from before recovery.
		_ = s.closeAllHandles(false)

		names, err := s.fs.List()
		if err != nil {
			return err
		}

		blockFiles := make([]blockFile, 0, len(names))
		for _, name := range names {
			if bid, ok := parseBlockFileName(name); ok {
				blockFiles = append(blockFiles, blockFile{id: bid, name: name})
			}
		}
		sort.Slice(blockFiles, func(i, j int) bool { return blockFiles[i].id < blockFiles[j].id })

		s.blocks = make(map[uint32]*blockSlot, len(blockFiles))
		s.resetLargeRunsLocked()
		s.freeBlocks = nil
		s.recycledMaxEpoch = make(map[uint32]uint64)
		if err := s.runBlockIdx.reset(0); err != nil {
			_ = s.tombBlockIdx.reset(0)
			return err
		}
		if err := s.tombBlockIdx.reset(0); err != nil {
			return err
		}
		s.nextBlockID = 1
		s.activeBlockID = 0
		s.activeCursor = 0
		s.activeEntries = nil
		s.activeMaxWriteSeq = 0
		s.pendingTombstones = nil
		s.pendingFreeJumbos = nil
		s.tombInFlight = 0
		s.recycleQueue = nil

		var (
			jumboBlocks       []BlockHeader
			jumboHeaders      = make(map[uint32]BlockHeader)
			jumboSizeOK       = make(map[uint32]bool)
			corruptJumbos     = make(map[uint32]corruptJumboInfo)
			uncommittedOrFree = make(map[uint32]struct{})
			tieByRun          map[ulid.ULID][]recCand
			unsealed          []unsealedCand
			maxWriteSeq       uint64
			mapsPresized      bool
			page0             = make([]byte, PageSize)
		)
		const maxPresizeColdIndexCap = 1 << 20 // 1M slots (~29 MiB); grow() expands further on demand.
		presizeRunMaps := func(entryHint, remainingBlocks int) error {
			if mapsPresized || entryHint <= 0 {
				return nil
			}
			mapsPresized = true
			if s.runBlockIdx.len() > 0 || bestByRun.liveLen() > 0 {
				return nil
			}
			blocks := int64(max(remainingBlocks, 1))
			hint := int64(entryHint)
			capLimit := int64(min(maxPresizeColdIndexCap, maxColdIndexCap))
			var est int64
			if hint > capLimit/blocks {
				est = capLimit
			} else {
				est = hint * blocks
			}
			if est < hint {
				est = min(hint, capLimit)
			}
			if err := s.runBlockIdx.reset(int(est)); err != nil {
				return err
			}
			if err := bestByRun.reset(int(est)); err != nil {
				return err
			}
			return nil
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
				if _, hasTie := tieByRun[runID]; !hasTie {
					tieByRun[runID] = []recCand{cur, rc}
				} else {
					tieByRun[runID] = append(tieByRun[runID], rc)
				}
			}
			return nil
		}

		// scan all block files (with bounded-QD parallelism when
		// recoverConcurrency > 1), consuming results in deterministic blockID
		// order while deferring torn/corrupt Jumbo candidates and <PageSize
		// uncommitted files to recovery so we only fail closed if a committed
		// RecManifest actually references them.
		consumeBlockScan := func(fileIdx int, res blockScanResult) error {
			blockID := res.blockID
			if blockID >= s.nextBlockID {
				s.nextBlockID = blockID + 1
			}
			if res.err != nil {
				return res.err
			}

			switch res.kind {
			case scanUncommittedOrFree:
				stats.UncommittedOrFreeBlocks++
				uncommittedOrFree[blockID] = struct{}{}
				return nil

			case scanCorruptJumbo:
				stats.CorruptJumboBlocks++
				corruptJumbos[blockID] = corruptJumboInfo{epoch: res.corruptEpoch}
				return nil

			case scanJumbo:
				hdr := res.hdr
				jumboBlocks = append(jumboBlocks, hdr)
				jumboHeaders[blockID] = hdr
				jumboSizeOK[blockID] = true
				s.blocks[blockID] = &blockSlot{
					BlockMeta: BlockMeta{
						BlockID:    blockID,
						State:      BlockJumbo,
						BlockEpoch: hdr.BlockEpoch,
						CreatedSec: hdr.CreatedSec,
						OwnerRunID: hdr.RunID,
						OwnerGen:   hdr.Generation,
						LiveBytes:  uint32(PageSize + int(res.alignedPayload)),
					},
				}
				return nil

			case scanSealed:
				hdr := res.hdr
				stats.SealedBlocksScanned++
				if res.maxWriteSeq > maxWriteSeq {
					maxWriteSeq = res.maxWriteSeq
				}
				s.blocks[blockID] = &blockSlot{
					BlockMeta: BlockMeta{
						BlockID:    blockID,
						State:      BlockSealed,
						BlockEpoch: hdr.BlockEpoch,
						CreatedSec: hdr.CreatedSec,
					},
				}
				if err := presizeRunMaps(len(res.entries), len(blockFiles)-fileIdx); err != nil {
					return err
				}
				if len(res.tombstones) > 0 {
					if err := s.recordTombstoneBatchLocked(blockID, res.tombstones); err != nil {
						return err
					}
				}
				for i := range res.entries {
					e := &res.entries[i]
					if e.RecordType == RecTombstoneBatch {
						continue
					}
					if e.RecordType == RecNormalRun || e.RecordType == RecManifest || e.RecordType == RecDeltaSegment {
						if err := s.runBlockIdx.add(e.RunID, blockID); err != nil {
							return err
						}
					}
					if e.RecordType == RecNormalRun || e.RecordType == RecManifest {
						if err := recordCandidate(e.RunID, recCand{
							blockID:    blockID,
							blockEpoch: hdr.BlockEpoch,
							pageOff:    e.PageOff,
							pageCnt:    e.PageCnt,
							recordType: e.RecordType,
							generation: e.Generation,
							summary:    e.Summary,
						}); err != nil {
							return err
						}
					}
				}
				return nil

			case scanEmptyFree:
				hdr := res.hdr
				meta := &blockSlot{
					BlockMeta: BlockMeta{
						BlockID:    blockID,
						State:      BlockFree,
						BlockEpoch: hdr.BlockEpoch,
					},
				}
				s.blocks[blockID] = meta
				if hdr.BlockEpoch >= MaxBlockGen {
					if err := s.retireBlockLocked(meta, hdr.BlockEpoch); err != nil {
						return err
					}
				} else {
					s.freeBlocks = append(s.freeBlocks, blockID)
				}
				return nil

			case scanUnsealed:
				hdr := res.hdr
				stats.UnsealedBlocksScanned++
				if len(res.tombstones) > 0 {
					if err := s.recordTombstoneBatchLocked(blockID, res.tombstones); err != nil {
						return err
					}
				}
				if res.maxWriteSeq > maxWriteSeq {
					maxWriteSeq = res.maxWriteSeq
				}
				for i := range res.entries {
					e := &res.entries[i]
					if e.RecordType == RecNormalRun || e.RecordType == RecManifest || e.RecordType == RecDeltaSegment {
						if err := s.runBlockIdx.add(e.RunID, blockID); err != nil {
							return err
						}
					}
					if e.RecordType == RecNormalRun || e.RecordType == RecManifest {
						if err := recordCandidate(e.RunID, recCand{
							blockID:    blockID,
							blockEpoch: hdr.BlockEpoch,
							pageOff:    e.PageOff,
							pageCnt:    e.PageCnt,
							recordType: e.RecordType,
							generation: e.Generation,
							writeSeq:   res.entrySeqs[i],
							hasSeq:     true,
							summary:    e.Summary,
						}); err != nil {
							return err
						}
					}
				}

				if len(res.entries) == 0 {
					// Recycle & truncate unsealed size > PageSize block with 0 valid records.
					meta := &blockSlot{
						BlockMeta: BlockMeta{
							BlockID:    blockID,
							State:      BlockActive,
							BlockEpoch: hdr.BlockEpoch,
							CreatedSec: hdr.CreatedSec,
						},
					}
					s.blocks[blockID] = meta
					if _, err := s.recycleBlockLocked(meta); err != nil {
						return err
					}
					return nil
				}

				// Truncate any torn tail and re-dirty all valid pages [0 .. validBytes)
				// via Pwrite + Fdatasync before Recover returns. Adopting an unsealed
				// block from OS page cache after a kill or failed Fdatasync (Linux
				// fsyncgate) without re-dirtying and syncing would lose those runs on
				// a subsequent power loss once WAL segments are reclaimed.
				h, err := s.acquireHandle(blockID)
				if err != nil {
					return err
				}
				validBytes := int64(res.pageOff) * PageSize
				if validBytes < res.size {
					if err := s.io.Truncate(h.file, validBytes); err != nil {
						s.releaseHandle(h)
						return s.latchHalt(err)
					}
				}
				const redirtyChunkBytes = 256 << 10
				bufSize := validBytes
				if bufSize > redirtyChunkBytes {
					bufSize = redirtyChunkBytes
				}
				redirtyBuf := make([]byte, bufSize)
				for off := int64(0); off < validBytes; {
					chunk := validBytes - off
					if chunk > int64(len(redirtyBuf)) {
						chunk = int64(len(redirtyBuf))
					}
					nr, rErr := s.io.Pread(h.file, redirtyBuf[:chunk], off)
					if rErr != nil || int64(nr) != chunk {
						s.releaseHandle(h)
						if rErr != nil && !errors.Is(rErr, io.EOF) {
							return rErr
						}
						return ErrCorruptData
					}
					if err := s.pwriteFull(h.file, redirtyBuf[:chunk], off); err != nil {
						s.releaseHandle(h)
						return err
					}
					off += chunk
				}
				if err := s.io.Fdatasync(h.file); err != nil {
					s.releaseHandle(h)
					return s.latchHalt(err)
				}
				s.releaseHandle(h)

				s.blocks[blockID] = &blockSlot{
					BlockMeta: BlockMeta{
						BlockID:    blockID,
						State:      BlockActive,
						BlockEpoch: hdr.BlockEpoch,
						CreatedSec: hdr.CreatedSec,
					},
				}
				unsealed = append(unsealed, unsealedCand{
					blockID:     blockID,
					cursor:      res.pageOff,
					entries:     res.entries,
					maxWriteSeq: res.maxWriteSeq,
				})
				return nil
			}
			return nil
		}

		workers := s.recoverConcurrency
		if workers > len(blockFiles) {
			workers = len(blockFiles)
		}
		if workers <= 1 {
			var scratch recoverScanScratch
			for fileIdx, bf := range blockFiles {
				res := s.scanBlockFileForRecover(bf.id, bf.name, &scratch)
				if err := consumeBlockScan(fileIdx, res); err != nil {
					return err
				}
			}
		} else {
			if err := func() error {
				window := 2 * workers
				if window > len(blockFiles) {
					window = len(blockFiles)
				}
				slotCh := make([]chan blockScanResult, window)
				for i := range slotCh {
					slotCh[i] = make(chan blockScanResult, 1)
				}
				tokens := make(chan struct{}, window)
				for i := 0; i < window; i++ {
					tokens <- struct{}{}
				}
				jobs := make(chan int)
				cancelCh := make(chan struct{})
				var cancelOnce sync.Once
				cancel := func() {
					cancelOnce.Do(func() { close(cancelCh) })
				}

				var wg sync.WaitGroup
				wg.Add(workers + 1)
				go func() {
					defer wg.Done()
					defer close(jobs)
					for idx := 0; idx < len(blockFiles); idx++ {
						select {
						case <-tokens:
						case <-cancelCh:
							return
						}
						select {
						case jobs <- idx:
						case <-cancelCh:
							return
						}
					}
				}()
				for w := 0; w < workers; w++ {
					go func() {
						defer wg.Done()
						var scratch recoverScanScratch
						for idx := range jobs {
							select {
							case <-cancelCh:
								return
							default:
							}
							bf := blockFiles[idx]
							res := s.scanBlockFileForRecover(bf.id, bf.name, &scratch)
							select {
							case slotCh[idx%window] <- res:
							case <-cancelCh:
								return
							}
						}
					}()
				}
				defer func() {
					cancel()
					wg.Wait()
				}()

				for fileIdx := 0; fileIdx < len(blockFiles); fileIdx++ {
					res := <-slotCh[fileIdx%window]
					tokens <- struct{}{}
					if err := consumeBlockScan(fileIdx, res); err != nil {
						return err
					}
				}
				return nil
			}(); err != nil {
				return err
			}
		}

		// Keep highest-ID unsealed block as activeBlock; seal any older unsealed blocks.
		if len(unsealed) > 0 {
			sort.Slice(unsealed, func(i, j int) bool { return unsealed[i].blockID < unsealed[j].blockID })
			for i := 0; i < len(unsealed)-1; i++ {
				u := unsealed[i]
				s.activeBlockID = u.blockID
				s.activeCursor = u.cursor
				s.activeEntries = u.entries
				s.activeMaxWriteSeq = u.maxWriteSeq
				if err := s.sealActiveBlockLocked(); err != nil {
					return err
				}
			}
			last := unsealed[len(unsealed)-1]
			s.activeBlockID = last.blockID
			s.activeCursor = last.cursor
			s.activeEntries = last.entries
			s.activeMaxWriteSeq = last.maxWriteSeq
		}

		resolveWriteSeq := func(rc *recCand) (uint64, error) {
			if rc.hasSeq {
				return rc.writeSeq, nil
			}
			h, err := s.acquireHandle(rc.blockID)
			if err != nil {
				return 0, err
			}
			defer s.releaseHandle(h)
			n, err := s.io.Pread(h.file, page0, int64(rc.pageOff)*PageSize)
			if err != nil || n != PageSize {
				if err != nil && !errors.Is(err, io.EOF) {
					return 0, err
				}
				return 0, ErrCorruptData
			}
			rh, err := decodeRecordHeader(page0)
			if err != nil {
				return 0, err
			}
			if rh.BlockEpoch != rc.blockEpoch {
				return 0, ErrCorruptData
			}
			rc.writeSeq = rh.WriteSeq
			rc.hasSeq = true
			if rh.WriteSeq > maxWriteSeq {
				maxWriteSeq = rh.WriteSeq
			}
			return rc.writeSeq, nil
		}

		// reconcile tombstones, resolve rare same-generation ties
		// (e.g. concurrent defrag copies), reconstruct LiveBytes, largeRuns,
		// and referenced Jumbo blocks.
		referencedJumbos := make(map[uint32]bool, len(jumboBlocks))
		suspectJumbos := make(map[uint32]bool)

		validateAndCommit := func(runID ulid.ULID, rc recCand) (bool, uint32, error) {
			isMan := rc.recordType == RecManifest
			loc := EncodeColdLoc(
				rc.blockID,
				rc.pageOff,
				rc.pageCnt,
				isMan,
				epochToBlockGen(rc.blockEpoch),
			)
			if isMan {
				m, err := s.readManifestLocked(rc.blockID, rc.blockEpoch, rc.pageOff, rc.pageCnt)
				if err != nil {
					return false, 0, err
				}
				valid := true
				var badBlock uint32
				for segIdx, seg := range m.Segments {
					if seg.Flags&SegFlagJumbo != 0 {
						_, isCorrupt := corruptJumbos[seg.BlockID]
						_, isUncommitted := uncommittedOrFree[seg.BlockID]
						if isCorrupt || isUncommitted {
							valid = false
							badBlock = seg.BlockID
							break
						}
					}
					bm, ok := s.blocks[seg.BlockID]
					if !ok || bm.State == BlockFree || (bm.BlockEpoch&MaxSegmentEpoch) != seg.BlockEpoch {
						valid = false
						badBlock = seg.BlockID
						break
					}
					switch {
					case seg.Flags&SegFlagJumbo != 0:
						if seg.Flags&SegFlagDelta != 0 || bm.State != BlockJumbo {
							return false, 0, ErrCorruptData
						}
						jh, jOk := jumboHeaders[seg.BlockID]
						if !jOk || !jumboSizeOK[seg.BlockID] || jh.RunID != runID {
							return false, 0, ErrCorruptData
						}
						if seg.Flags&SegFlagSpanCont != 0 {
							if segIdx == 0 || jh.StepSpanSeq == 0 {
								return false, 0, ErrCorruptData
							}
							prevSeg := m.Segments[segIdx-1]
							prevJH, prevOK := jumboHeaders[prevSeg.BlockID]
							if prevSeg.Flags&SegFlagJumbo == 0 || !prevOK ||
								prevJH.StepSpanCount != jh.StepSpanCount ||
								prevJH.StepSpanSeq+1 != jh.StepSpanSeq {
								return false, 0, ErrCorruptData
							}
						} else if jh.StepSpanSeq != 0 {
							return false, 0, ErrCorruptData
						}
					case seg.Flags&SegFlagDelta != 0:
						if bm.State == BlockJumbo || seg.PageOff == 0 || seg.PageCnt == 0 ||
							int(seg.PageOff)+int(seg.PageCnt) > BlockPages {
							return false, 0, ErrCorruptData
						}
					default:
						return false, 0, ErrCorruptData
					}
				}
				if !valid {
					for _, seg := range m.Segments {
						if seg.Flags&SegFlagJumbo != 0 {
							suspectJumbos[seg.BlockID] = true
						}
					}
					return false, badBlock, nil
				}
				acct := buildLargeRunAccounting(runID, loc, rc.generation, m.Segments)
				s.putLargeRunLocked(loc, acct)
				for _, jb := range acct.JumboBlocks {
					referencedJumbos[jb.BlockID] = true
				}
				for _, dr := range acct.DeltaRefs {
					if bm, ok := s.blocks[dr.BlockID]; ok {
						bm.LiveBytes += uint32(dr.PageCnt) * PageSize
					}
				}
			}
			if bm, ok := s.blocks[rc.blockID]; ok {
				bm.LiveBytes += uint32(rc.pageCnt) * PageSize
			}
			return true, 0, nil
		}

		if err := bestByRun.forEachLive(func(slot uint32, runID ulid.ULID, best recCand) error {
			if tGen, deleted := s.tombBlockIdx.maxGenOK(runID); deleted && best.generation <= tGen {
				bestByRun.markDeletedAt(slot)
				return nil
			}

			if ties, hasTies := tieByRun[runID]; hasTies {
				multiBlock := false
				for k := 1; k < len(ties); k++ {
					if ties[k].blockID != ties[0].blockID {
						multiBlock = true
						break
					}
				}
				if multiBlock {
					for k := range ties {
						if _, err := resolveWriteSeq(&ties[k]); err != nil {
							return err
						}
					}
					sort.Slice(ties, func(i, j int) bool {
						if ties[i].writeSeq != ties[j].writeSeq {
							return ties[i].writeSeq > ties[j].writeSeq
						}
						if ties[i].blockID != ties[j].blockID {
							return ties[i].blockID > ties[j].blockID
						}
						return ties[i].pageOff > ties[j].pageOff
					})
				} else {
					sort.Slice(ties, func(i, j int) bool {
						if ties[i].blockID != ties[j].blockID {
							return ties[i].blockID > ties[j].blockID
						}
						return ties[i].pageOff > ties[j].pageOff
					})
				}
				var badErr error
				recovered := false
				for _, rc := range ties {
					ok, badBlock, err := validateAndCommit(runID, rc)
					if err != nil {
						return err
					}
					if !ok {
						if badErr == nil {
							badErr = fmt.Errorf(
								"%w: run %s generation %d has no valid copy: manifest in block %d page %d references missing or invalid block %d",
								ErrCorruptData, runID, rc.generation, rc.blockID, rc.pageOff, badBlock,
							)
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

			ok, badBlock, err := validateAndCommit(runID, best)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf(
					"%w: run %s generation %d has no valid copy: manifest in block %d page %d references missing or invalid block %d",
					ErrCorruptData, runID, best.generation, best.blockID, best.pageOff, badBlock,
				)
			}
			return nil
		}); err != nil {
			return err
		}
		s.nextWriteSeq = maxWriteSeq

		// Reclaim orphan Jumbo blocks whose Manifest never committed or was deleted.
		for _, jb := range jumboBlocks {
			if referencedJumbos[jb.BlockID] || suspectJumbos[jb.BlockID] {
				continue
			}
			meta := s.blocks[jb.BlockID]
			if meta == nil || meta.State != BlockJumbo {
				continue
			}
			if _, err := s.recycleBlockLocked(meta); err != nil {
				return err
			}
			stats.OrphanJumboReclaimed++
		}

		// Recycle uncommitted torn Jumbo blocks (not referenced by any winning
		// committed RecManifest) cleanly back to BlockFree.
		if len(corruptJumbos) > 0 {
			corruptIDs := make([]uint32, 0, len(corruptJumbos))
			for id := range corruptJumbos {
				if !suspectJumbos[id] {
					corruptIDs = append(corruptIDs, id)
				}
			}
			sort.Slice(corruptIDs, func(i, j int) bool { return corruptIDs[i] < corruptIDs[j] })
			for _, id := range corruptIDs {
				info := corruptJumbos[id]
				if info.epoch == 0 {
					if err := s.retireBlockIO(id); err != nil {
						return err
					}
					stats.OrphanJumboReclaimed++
					continue
				}
				newEpoch := info.epoch + 1
				if err := s.recycleBlockIO(id, newEpoch); err != nil {
					return err
				}
				if info.epoch > s.recycledMaxEpoch[id] {
					s.recycledMaxEpoch[id] = info.epoch
				}
				if newEpoch >= MaxBlockGen {
					if err := s.retireBlockIO(id); err != nil {
						return err
					}
				} else {
					s.blocks[id] = &blockSlot{
						BlockMeta: BlockMeta{
							BlockID:    id,
							State:      BlockFree,
							BlockEpoch: newEpoch,
						},
					}
					s.freeBlocks = append(s.freeBlocks, id)
				}
				stats.OrphanJumboReclaimed++
			}
		}

		// Retire uncommitted or torn-Page-0 block files whose prior BlockEpoch
		// could not be parsed instead of resetting their BlockEpoch back to 1.
		if len(uncommittedOrFree) > 0 {
			freeIDs := make([]uint32, 0, len(uncommittedOrFree))
			for id := range uncommittedOrFree {
				if !suspectJumbos[id] {
					freeIDs = append(freeIDs, id)
				}
			}
			sort.Slice(freeIDs, func(i, j int) bool { return freeIDs[i] < freeIDs[j] })
			for _, id := range freeIDs {
				if err := s.retireBlockIO(id); err != nil {
					return err
				}
			}
		}

		// Sync directory entries for all recovered files and mark them DirSynced.
		if err := s.io.SyncDir(s.fs); err != nil {
			return s.latchHalt(err)
		}
		for _, m := range s.blocks {
			m.DirSynced = true
		}

		if collectTombTargets {
			tombstones = make(map[ulid.ULID]uint32)
			tombTargets = make(map[ulid.ULID][]BlockRef)
			var bidScratch []uint32
			_ = s.tombBlockIdx.forEachUnique(func(runID ulid.ULID, gen uint32) error {
				tombstones[runID] = gen
				if bestByRun.hasLive(runID) {
					return nil
				}
				bidScratch = s.runBlockIdx.blockIDs(runID, bidScratch[:0])
				if len(bidScratch) > 0 {
					refs := make([]BlockRef, 0, len(bidScratch))
					for _, bid := range bidScratch {
						if bs, ok := s.blocks[bid]; ok && bs.State != BlockFree {
							refs = append(refs, BlockRef{BlockID: bid, BlockEpoch: bs.BlockEpoch})
						}
					}
					if len(refs) > 0 {
						tombTargets[runID] = refs
					}
				}
				return nil
			})
			stats.TombstonesCount = len(tombstones)
		} else {
			uniqueTombs := 0
			_ = s.tombBlockIdx.forEachUnique(func(ulid.ULID, uint32) error {
				uniqueTombs++
				return nil
			})
			stats.TombstonesCount = uniqueTombs
		}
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
		// Stream unique dead tombstones from s.tombBlockIdx in small stack-buffered
		// chunks so s.mu is never held across user callbacks and no Go map is allocated.
		var batchArr [256]TombstoneEntry
		var nextBucket uint32
		for {
			batch := batchArr[:0]
			s.mu.RLock()
			numBuckets := s.tombBlockIdx.numBuckets
			if s.tombBlockIdx.count == 0 {
				nextBucket = numBuckets
			}
			for nextBucket < numBuckets && len(batch) < len(batchArr) {
				if s.tombBlockIdx.buckets[nextBucket] != coldIndexNilSlot {
					_ = s.tombBlockIdx.forEachUniqueInBucket(nextBucket, func(runID ulid.ULID, gen uint32) error {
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
