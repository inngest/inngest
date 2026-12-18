package kvpebble

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblecompaction"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
)

// DefaultMemTableBytes is the memtable size when Options.MemTableBytes is
// zero.  Pebble copies a batch into the memtable only when the batch is
// smaller than about half the memtable.  it keeps a larger batch in memory
// as its own unit until the next flush, and cannot use its buffer again.
// with 32 MiB that limit is about 16 MiB, so an Apply with one value of
// kvstore.MaxValueBytes and its meta records stays under it.  each Engine
// accounts DefaultMemTableStopWritesThreshold memtables of this size against
// the capacity of the shared cache.
const DefaultMemTableBytes = 32 << 20

// the Pebble settings of every Engine.  a change of a block size or of the
// value separation applies to the sstables that Pebble writes after it.
const (
	// dataBlockBytes and indexBlockBytes are the block sizes of every level.
	// with these sizes the index blocks and the bloom filters take about 1.6
	// bytes of block cache for each key.  with Pebble's 4 KiB default for
	// both they take about 9 bytes, and a Get of a key that is not in the
	// cache reads the disk more than one time.
	dataBlockBytes  = 32 << 10
	indexBlockBytes = 256 << 10

	// bloomBitsPerKey is the size of the bloom filter of each sstable.  10
	// bits give about 1% false positives.
	bloomBitsPerKey = 10

	// valueSeparationMinBytes is the smallest value that goes to a blob
	// file.  a smaller value and every meta record stay in the sstable.
	valueSeparationMinBytes = 16 << 10
	// valueSeparationMaxDepth is how many blob files with the same key range
	// one sstable can refer to before a compaction writes the values again.
	valueSeparationMaxDepth = 10
	// valueSeparationGarbageRatio is the part of the blob bytes that can be
	// dead before Pebble writes blob files again to free disk.
	valueSeparationGarbageRatio = 0.20
	// valueSeparationRewriteMinAge is the age below which Pebble does not
	// write a blob file again to free disk.
	valueSeparationRewriteMinAge = 5 * time.Minute

	// DefaultMemTableStopWritesThreshold sets how many active plus immutable
	// memtables a KV Pebble DB may queue before write stalling, allowing up to
	// two flushing/queued immutable memtables without blocking writes.
	DefaultMemTableStopWritesThreshold = 3

	// memTableStopWritesThreshold and l0StopWritesThreshold match the thresholds
	// configured on Pebble so pre-flush write-stall checks always agree with
	// what Pebble enforces.
	memTableStopWritesThreshold = DefaultMemTableStopWritesThreshold
	l0StopWritesThreshold       = 12
)

// Options configures one Engine.
type Options struct {
	// Dir is the directory of the shard's database.  Open creates it when it
	// does not exist.
	Dir string
	// FS is the file system that contains Dir.  nil means the file system of
	// the operating system.
	FS vfs.FS
	// Cache is the block cache.  a node gives the same cache to every Engine
	// so that all shards share one memory budget.  the caller keeps its
	// reference and releases it after the last Engine is closed.  nil gives
	// this Engine a small cache of its own.  Pebble takes the size of every
	// memtable out of the capacity of this cache, so the cache must be
	// larger than the memtables of all its shards together.
	Cache       *pebble.Cache
	Compactions *pebblecompaction.Scheduler
	// MemTableBytes is the size of the memtable.  zero means
	// DefaultMemTableBytes.  an Apply of half this size or more is not
	// copied into the memtable and its batch buffer is allocated again for
	// the next Apply.
	MemTableBytes uint64
	// DisableValueSeparation keeps every value in the sstables.  without
	// it, a value of 16 KiB or more goes to a blob file and a compaction
	// does not write it again.
	DisableValueSeparation bool
	// Logger is an optional *slog.Logger (defaults to slog.Default() when nil).
	Logger *slog.Logger
}

type inFlightFlush struct {
	done chan struct{}
	lsn  uint64
	err  error
}

type bgError struct {
	err error
	seq uint64
}

// PebbleHealthStats reports Pebble background error and write-stall health
// counters for a kvpebble Engine.
type PebbleHealthStats struct {
	CompactionErrors       uint64
	FlushErrors            uint64
	OtherBgErrors          uint64
	WriteStallCount        uint64
	WriteStallsActive      int32
	MemTableStalledBatches uint64
	MemTableStallUS        uint64
	L0StalledBatches       uint64
	L0StallUS              uint64
	LastBgErr              string
}

// PebbleCompactionStats reports Pebble LSM compaction backlog and L0 table
// pressure metrics for a kvpebble Engine.
type PebbleCompactionStats struct {
	EstimatedDebtBytes uint64
	InProgressBytes    int64
	NumInProgress      int64
	L0Files            int64
	L0Sublevels        int32
	L0Bytes            int64
}

const pebbleEventLogInterval = 5 * time.Second

type eventLogLimiter struct {
	lastNS     atomic.Int64
	suppressed atomic.Uint64
}

func (l *eventLogLimiter) allow(interval time.Duration) (bool, uint64) {
	now := time.Now().UnixNano()
	last := l.lastNS.Load()
	if last != 0 && now-last < int64(interval) {
		l.suppressed.Add(1)
		return false, 0
	}
	if !l.lastNS.CompareAndSwap(last, now) {
		l.suppressed.Add(1)
		return false, 0
	}
	return true, l.suppressed.Swap(0)
}

// Engine is a kvengine.Engine on one Pebble database.  no method can be
// called after Close.
type Engine struct {
	db     *pebble.DB
	logger *slog.Logger

	// applyMu makes Apply and the copy step of Checkpoint exclusive.  it
	// also guards batch and the scratch buffers.
	applyMu  sync.Mutex
	batch    *pebble.Batch
	keyBuf   [maxPhysKeyLen]byte
	keyBuf2  [maxPhysKeyLen]byte
	metaBuf  [metaLen]byte
	lsnBuf   [lsnLen]byte
	idValBuf [listIDValLen]byte

	// applied is the LSN of the last Apply that Pebble committed.
	applied atomic.Uint64

	// flushMu guards activeFlush and isClosed.  Only one flush goroutine runs
	// at a time so timed-out FlushContext calls join the active flush instead
	// of calling AsyncFlush again and rotating extra memtables.  pendingFlush*
	// is touched only by that serialized flush goroutine.  flushed is the
	// highest applied LSN that is known to be on disk.
	flushMu          sync.Mutex
	activeFlush      *inFlightFlush
	isClosed         bool
	closed           chan struct{}
	flushWG          sync.WaitGroup
	snapWG           sync.WaitGroup
	pendingFlushDone <-chan struct{}
	pendingFlushLSN  uint64
	flushed          atomic.Uint64

	// memStopWritesBytes and l0StopWritesThreshold match the thresholds
	// configured on db so runFlush can avoid calling db.AsyncFlush when Pebble
	// would block inside a write stall with its commit mutex locked.
	memStopWritesBytes    uint64
	l0StopWritesThreshold int32

	// writeStallCount tracks active Pebble write stalls reported via
	// WriteStallBegin/WriteStallEnd.  stallWake wakes a flush waiting for a
	// transient write stall to clear.
	writeStallCount atomic.Int32
	writeStallTotal atomic.Uint64
	stallWake       chan struct{}

	memTableStalledBatches atomic.Uint64
	memTableStallNS        atomic.Uint64
	l0StalledBatches       atomic.Uint64
	l0StallNS              atomic.Uint64

	// Lock-free health counters and rate limiters for Pebble EventListener.
	compactionErrors atomic.Uint64
	flushErrors      atomic.Uint64
	otherBgErrors    atomic.Uint64
	lastBgErrMsg     atomic.Pointer[string]
	compactionErrLog eventLogLimiter
	flushErrLog      eventLogLimiter
	otherBgErrLog    eventLogLimiter
	writeStallLog    eventLogLimiter

	// bgErr receives flush and uncategorized background errors reported by
	// Pebble so an active FlushContext returns promptly instead of waiting
	// while Pebble retries a failed flush.  Flush, compaction, and other
	// background errors occupy separate slots so a healthy flush never clears
	// an active compaction error (or vice versa).  bgJobMu serializes updates
	// and tracks the error generation observed when each job began so a later
	// successful job clears only errors that preceded it.
	bgErr                  chan error
	lastFlushErr           atomic.Pointer[bgError]
	lastCompactionErr      atomic.Pointer[bgError]
	lastOtherBgErr         atomic.Pointer[bgError]
	bgJobMu                sync.Mutex
	bgErrSeq               uint64
	compactSeq             map[int]uint64
	flushSeq               map[int]uint64
	pendingCategorizedErrs []error

	// valueReads counts how many times Get/GetWithMaxBytes seeked and read a
	// suffixValue record from Pebble.
	valueReads atomic.Int64
}

var (
	_ kvengine.Engine                  = (*Engine)(nil)
	_ kvengine.ListMetaScanner         = (*Engine)(nil)
	_ kvengine.ListSnapshotter         = (*Engine)(nil)
	_ kvengine.RangeSnapshotter        = (*Engine)(nil)
	_ kvengine.ValueGetterWithMaxBytes = (*Engine)(nil)
)

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

func (e *Engine) log() *slog.Logger {
	return defaultLogger(e.logger)
}

// Open opens the database in opts.Dir and creates it when it does not exist.
func Open(opts Options) (*Engine, error) {
	return open(opts, false)
}

func open(opts Options, mustExist bool) (*Engine, error) {
	memTableSize := opts.MemTableBytes
	if memTableSize == 0 {
		memTableSize = DefaultMemTableBytes
	}
	e := &Engine{
		logger:                opts.Logger,
		closed:                make(chan struct{}),
		stallWake:             make(chan struct{}, 1),
		bgErr:                 make(chan error, 1),
		compactSeq:            make(map[int]uint64),
		flushSeq:              make(map[int]uint64),
		memStopWritesBytes:    uint64(memTableStopWritesThreshold) * memTableSize,
		l0StopWritesThreshold: l0StopWritesThreshold,
	}
	po := &pebble.Options{
		FS:                          opts.FS,
		Cache:                       opts.Cache,
		DisableWAL:                  true,
		ErrorIfNotExists:            mustExist,
		FormatMajorVersion:          pebble.FormatNewest,
		Logger:                      quietLogger{},
		MemTableSize:                memTableSize,
		MemTableStopWritesThreshold: memTableStopWritesThreshold,
		L0StopWritesThreshold:       l0StopWritesThreshold,
		// replay can fill L0 before one compaction finishes.  let Pebble
		// start a second compaction before it stops writes.
		CompactionConcurrencyRange: func() (int, int) { return 1, 2 },
		EventListener: &pebble.EventListener{
			BackgroundError: func(err error) {
				e.onBackgroundError(err)
			},
			CompactionBegin: func(info pebble.CompactionInfo) {
				e.bgJobMu.Lock()
				e.compactSeq[info.JobID] = e.bgErrSeq
				e.bgJobMu.Unlock()
			},
			CompactionEnd: func(info pebble.CompactionInfo) {
				e.onCompactionEnd(info)
			},
			FlushBegin: func(info pebble.FlushInfo) {
				e.bgJobMu.Lock()
				e.flushSeq[info.JobID] = e.bgErrSeq
				e.bgJobMu.Unlock()
			},
			FlushEnd: func(info pebble.FlushInfo) {
				e.onFlushEnd(info)
			},
			WriteStallBegin: func(info pebble.WriteStallBeginInfo) {
				e.onWriteStallBegin(info)
			},
			WriteStallEnd: func() {
				e.onWriteStallEnd()
			},
		},
	}
	// every level below takes the block sizes and the filter of the level
	// above it.
	po.Levels[0].BlockSize = dataBlockBytes
	po.Levels[0].IndexBlockSize = indexBlockBytes
	po.Levels[0].FilterPolicy = bloom.FilterPolicy(bloomBitsPerKey)
	if !opts.DisableValueSeparation {
		po.Experimental.ValueSeparationPolicy = func() pebble.ValueSeparationPolicy {
			return pebble.ValueSeparationPolicy{
				Enabled:               true,
				MinimumSize:           valueSeparationMinBytes,
				MaxBlobReferenceDepth: valueSeparationMaxDepth,
				RewriteMinimumAge:     valueSeparationRewriteMinAge,
				TargetGarbageRatio:    valueSeparationGarbageRatio,
			}
		}
	}

	db, err := opts.Compactions.Open(opts.Dir, po)
	if err != nil {
		return nil, fmt.Errorf("statestore/kvpebble: open %s: %w", opts.Dir, err)
	}
	lsn, err := readMarker(db)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("statestore/kvpebble: open %s: %w", opts.Dir, err)
	}
	e.db = db
	e.batch = db.NewBatch()
	e.applied.Store(lsn)
	// the WAL of Pebble is off, so every record that Open found is on disk.
	e.flushed.Store(lsn)
	return e, nil
}

// quietLogger drops the lines that Pebble logs at every open.  errors and
// fatal errors go to Pebble's default logger.
type quietLogger struct{}

func (quietLogger) Infof(string, ...any) {}

func (quietLogger) Errorf(format string, args ...any) {
	pebble.DefaultLogger.Errorf(format, args...)
}

func (quietLogger) Fatalf(format string, args ...any) {
	pebble.DefaultLogger.Fatalf(format, args...)
}

func readMarker(db *pebble.DB) (uint64, error) {
	v, closer, err := db.Get(markerKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	if len(v) != lsnLen {
		return 0, errBadLSN
	}
	return binary.LittleEndian.Uint64(v), nil
}

// Apply writes the mutations and the marker record with lsn in one Pebble
// batch.  the batch is not synced.  it is in the memtable only, and a crash
// before the next Flush loses it together with its marker.
func (e *Engine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()

	if applied := e.applied.Load(); lsn <= applied {
		return fmt.Errorf("statestore/kvpebble: apply of LSN %d at applied LSN %d", lsn, applied)
	}

	b := e.batch
	b.Reset()
	for i := range muts {
		m := &muts[i]
		switch m.Op {
		case kvengine.OpPut:
			n := encodeKeyPrefix(e.keyBuf[:], m.Key)
			key := e.keyBuf[:n+1]
			key[n] = suffixMeta
			encodeMeta(&e.metaBuf, m.Meta)
			if err := b.Set(key, e.metaBuf[:], nil); err != nil {
				return err
			}
			key[n] = suffixValue
			if err := b.Set(key, m.Value, nil); err != nil {
				return err
			}
		case kvengine.OpSetMeta:
			n := encodeKeyPrefix(e.keyBuf[:], m.Key)
			key := e.keyBuf[:n+1]
			key[n] = suffixMeta
			encodeMeta(&e.metaBuf, m.Meta)
			if err := b.Set(key, e.metaBuf[:], nil); err != nil {
				return err
			}
		case kvengine.OpDelete:
			n := encodeKeyPrefix(e.keyBuf[:], m.Key)
			key := e.keyBuf[:n+1]
			key[n] = suffixMeta
			if err := b.Delete(key, nil); err != nil {
				return err
			}
			key[n] = suffixValue
			if err := b.Delete(key, nil); err != nil {
				return err
			}
		case kvengine.OpPutListItem:
			if m.Key.Kind != kvstore.KindList || m.ItemSeq == 0 {
				return fmt.Errorf("statestore/kvpebble: invalid list item put")
			}
			itemKey := encodeListItemKey(&e.keyBuf, m.Key, m.ItemSeq, m.ItemIDBytes())
			if err := b.Set(itemKey, m.Value, nil); err != nil {
				return err
			}
			if m.ItemIDLen > 0 {
				idKey := encodeListIDKey(&e.keyBuf, m.Key, m.ItemIDBytes())
				encodeListIDValue(&e.idValBuf, m.ItemSeq, uint32(len(m.Value)))
				if err := b.Set(idKey, e.idValBuf[:], nil); err != nil {
					return err
				}
			}
		case kvengine.OpDeleteListItem:
			if m.Key.Kind != kvstore.KindList || m.ItemSeq == 0 {
				return fmt.Errorf("statestore/kvpebble: invalid list item delete")
			}
			itemKey := encodeListItemKey(&e.keyBuf, m.Key, m.ItemSeq, m.ItemIDBytes())
			if err := b.Delete(itemKey, nil); err != nil {
				return err
			}
			if m.ItemIDLen > 0 {
				idKey := encodeListIDKey(&e.keyBuf, m.Key, m.ItemIDBytes())
				if err := b.Delete(idKey, nil); err != nil {
					return err
				}
			}
		case kvengine.OpDeleteListItems:
			if m.Key.Kind != kvstore.KindList {
				return fmt.Errorf("statestore/kvpebble: invalid list items delete")
			}
			start, end := encodeListItemsRange(&e.keyBuf, &e.keyBuf2, m.Key)
			if err := b.DeleteRange(start, end, nil); err != nil {
				return err
			}
		default:
			return fmt.Errorf("statestore/kvpebble: unknown op %d", m.Op)
		}
	}
	binary.LittleEndian.PutUint64(e.lsnBuf[:], lsn)
	if err := b.Set(markerKey, e.lsnBuf[:], nil); err != nil {
		return err
	}
	err := e.db.Apply(b, pebble.NoSync)
	e.recordBatchStalls(b.CommitStats())
	if err != nil {
		return err
	}
	e.applied.Store(lsn)
	return nil
}

// one batch can wait for both limits.  WriteStallBegin reports only
// the first reason, and the next batch reset clears both durations.
func (e *Engine) recordBatchStalls(stats pebble.BatchCommitStats) {
	if d := stats.MemTableWriteStallDuration; d > 0 {
		e.memTableStalledBatches.Add(1)
		e.memTableStallNS.Add(uint64(d))
	}
	if d := stats.L0ReadAmpWriteStallDuration; d > 0 {
		e.l0StalledBatches.Add(1)
		e.l0StallNS.Add(uint64(d))
	}
}

// AppliedLSN returns the LSN of the last Apply that completed.
func (e *Engine) AppliedLSN() uint64 {
	return e.applied.Load()
}

func isIgnoredFlushErr(err error) bool {
	// Pebble reports an unexported empty-table sentinel in FlushEnd when a
	// successful flush produces zero output sstables.
	return err == nil || err.Error() == "pebble: empty table"
}

func isIgnoredCompactionErr(err error) bool {
	return err == nil || errors.Is(err, pebble.ErrCancelledCompaction)
}

func (e *Engine) appendCategorizedErrLocked(err error) {
	const maxPendingCategorizedErrs = 16
	if len(e.pendingCategorizedErrs) >= maxPendingCategorizedErrs {
		copy(e.pendingCategorizedErrs, e.pendingCategorizedErrs[1:])
		e.pendingCategorizedErrs[len(e.pendingCategorizedErrs)-1] = err
		return
	}
	e.pendingCategorizedErrs = append(e.pendingCategorizedErrs, err)
}

func (e *Engine) consumeCategorizedBgError(err error) bool {
	e.bgJobMu.Lock()
	defer e.bgJobMu.Unlock()
	for i, pending := range e.pendingCategorizedErrs {
		if errors.Is(err, pending) || err.Error() == pending.Error() {
			e.pendingCategorizedErrs = append(e.pendingCategorizedErrs[:i], e.pendingCategorizedErrs[i+1:]...)
			return true
		}
	}
	return false
}

func (e *Engine) setLastBgErrMsg(err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	e.lastBgErrMsg.Store(&msg)
}

func (e *Engine) onBackgroundError(err error) {
	if err == nil {
		return
	}
	if e.consumeCategorizedBgError(err) {
		return
	}
	e.recordOtherBgError(err)
	e.otherBgErrors.Add(1)
	e.setLastBgErrMsg(err)
	if ok, suppressed := e.otherBgErrLog.allow(pebbleEventLogInterval); ok {
		e.log().Error("kvpebble: background error", "err", err, "suppressed", suppressed)
	}
	select {
	case e.bgErr <- err:
	default:
	}
	e.signalStallWake()
}

func (e *Engine) onCompactionEnd(info pebble.CompactionInfo) {
	e.bgJobMu.Lock()
	startSeq, ok := e.compactSeq[info.JobID]
	delete(e.compactSeq, info.JobID)
	failed := !isIgnoredCompactionErr(info.Err)
	if failed {
		e.bgErrSeq++
		e.lastCompactionErr.Store(&bgError{err: info.Err, seq: e.bgErrSeq})
		e.appendCategorizedErrLocked(info.Err)
	} else if ok && info.Err == nil {
		if cur := e.lastCompactionErr.Load(); cur != nil && cur.seq <= startSeq {
			e.lastCompactionErr.Store(nil)
		}
		if cur := e.lastOtherBgErr.Load(); cur != nil && cur.seq <= startSeq {
			e.lastOtherBgErr.Store(nil)
		}
	}
	e.bgJobMu.Unlock()
	if failed {
		e.compactionErrors.Add(1)
		e.setLastBgErrMsg(info.Err)
		if allow, suppressed := e.compactionErrLog.allow(pebbleEventLogInterval); allow {
			e.log().Error("kvpebble: compaction error", "job_id", info.JobID, "err", info.Err, "suppressed", suppressed)
		}
	}
	e.signalStallWake()
}

func (e *Engine) onFlushEnd(info pebble.FlushInfo) {
	e.bgJobMu.Lock()
	startSeq, ok := e.flushSeq[info.JobID]
	delete(e.flushSeq, info.JobID)
	failed := !isIgnoredFlushErr(info.Err)
	if failed {
		e.bgErrSeq++
		e.lastFlushErr.Store(&bgError{err: info.Err, seq: e.bgErrSeq})
		e.appendCategorizedErrLocked(info.Err)
	} else if ok {
		if cur := e.lastFlushErr.Load(); cur != nil && cur.seq <= startSeq {
			e.lastFlushErr.Store(nil)
		}
		if cur := e.lastOtherBgErr.Load(); cur != nil && cur.seq <= startSeq {
			e.lastOtherBgErr.Store(nil)
		}
	}
	e.bgJobMu.Unlock()
	if failed {
		e.flushErrors.Add(1)
		e.setLastBgErrMsg(info.Err)
		if allow, suppressed := e.flushErrLog.allow(pebbleEventLogInterval); allow {
			e.log().Error("kvpebble: flush error", "job_id", info.JobID, "err", info.Err, "suppressed", suppressed)
		}
		select {
		case e.bgErr <- info.Err:
		default:
		}
	}
	e.signalStallWake()
}

func (e *Engine) onWriteStallBegin(info pebble.WriteStallBeginInfo) {
	active := e.writeStallCount.Add(1)
	e.writeStallTotal.Add(1)
	if allow, suppressed := e.writeStallLog.allow(pebbleEventLogInterval); allow {
		e.log().Warn("kvpebble: write stall begin", "reason", info.Reason, "active_stalls", active, "suppressed", suppressed)
	}
}

func (e *Engine) onWriteStallEnd() {
	for {
		cur := e.writeStallCount.Load()
		if cur <= 0 || e.writeStallCount.CompareAndSwap(cur, cur-1) {
			break
		}
	}
	e.signalStallWake()
}

// HealthStats returns a lock-free snapshot of Pebble background error and
// write-stall health counters.
func (e *Engine) HealthStats() PebbleHealthStats {
	var lastErr string
	if p := e.lastBgErrMsg.Load(); p != nil {
		lastErr = *p
	}
	return PebbleHealthStats{
		CompactionErrors:       e.compactionErrors.Load(),
		FlushErrors:            e.flushErrors.Load(),
		OtherBgErrors:          e.otherBgErrors.Load(),
		WriteStallCount:        e.writeStallTotal.Load(),
		WriteStallsActive:      e.writeStallCount.Load(),
		MemTableStalledBatches: e.memTableStalledBatches.Load(),
		MemTableStallUS:        e.memTableStallNS.Load() / uint64(time.Microsecond),
		L0StalledBatches:       e.l0StalledBatches.Load(),
		L0StallUS:              e.l0StallNS.Load() / uint64(time.Microsecond),
		LastBgErr:              lastErr,
	}
}

// CompactionStats returns a snapshot of Pebble LSM compaction backlog and L0
// table metrics, synchronizing with Close via flushMu and snapWG so
// db.Metrics cannot race with db.Close. Returns the zero value once closed.
func (e *Engine) CompactionStats() PebbleCompactionStats {
	if e == nil {
		return PebbleCompactionStats{}
	}
	e.flushMu.Lock()
	if e.isClosed || e.db == nil {
		e.flushMu.Unlock()
		return PebbleCompactionStats{}
	}
	e.snapWG.Add(1)
	e.flushMu.Unlock()
	defer e.snapWG.Done()

	m := e.db.Metrics()
	return PebbleCompactionStats{
		EstimatedDebtBytes: m.Compact.EstimatedDebt,
		InProgressBytes:    m.Compact.InProgressBytes,
		NumInProgress:      m.Compact.NumInProgress,
		L0Files:            m.Levels[0].TablesCount,
		L0Sublevels:        m.Levels[0].Sublevels,
		L0Bytes:            m.Levels[0].TablesSize,
	}
}

func (e *Engine) recordFlushError(err error) {
	e.bgJobMu.Lock()
	e.bgErrSeq++
	e.lastFlushErr.Store(&bgError{err: err, seq: e.bgErrSeq})
	e.bgJobMu.Unlock()
}

func (e *Engine) clearFlushErrorBefore(maxSeq uint64) {
	e.bgJobMu.Lock()
	if cur := e.lastFlushErr.Load(); cur != nil && cur.seq <= maxSeq {
		e.lastFlushErr.Store(nil)
	}
	e.bgJobMu.Unlock()
}

func (e *Engine) recordCompactionError(err error) {
	e.bgJobMu.Lock()
	e.bgErrSeq++
	e.lastCompactionErr.Store(&bgError{err: err, seq: e.bgErrSeq})
	e.bgJobMu.Unlock()
}

func (e *Engine) clearCompactionErrorBefore(maxSeq uint64) {
	e.bgJobMu.Lock()
	if cur := e.lastCompactionErr.Load(); cur != nil && cur.seq <= maxSeq {
		e.lastCompactionErr.Store(nil)
	}
	e.bgJobMu.Unlock()
}

func (e *Engine) recordOtherBgError(err error) {
	e.bgJobMu.Lock()
	e.bgErrSeq++
	e.lastOtherBgErr.Store(&bgError{err: err, seq: e.bgErrSeq})
	e.bgJobMu.Unlock()
}

func (e *Engine) clearOtherBgErrorBefore(maxSeq uint64) {
	e.bgJobMu.Lock()
	if cur := e.lastOtherBgErr.Load(); cur != nil && cur.seq <= maxSeq {
		e.lastOtherBgErr.Store(nil)
	}
	e.bgJobMu.Unlock()
}

func (e *Engine) signalStallWake() {
	select {
	case e.stallWake <- struct{}{}:
	default:
	}
}

func (e *Engine) closedErr() error {
	select {
	case <-e.closed:
		return pebble.ErrClosed
	default:
		return nil
	}
}

func (e *Engine) wouldWriteStall() (stalled bool, reasonErr error) {
	if e.writeStallCount.Load() > 0 {
		return true, e.BackgroundError()
	}
	m := e.db.Metrics()
	if m.MemTable.Size >= e.memStopWritesBytes {
		if p := e.lastFlushErr.Load(); p != nil {
			return true, p.err
		}
		if p := e.lastOtherBgErr.Load(); p != nil {
			return true, p.err
		}
		return true, nil
	}
	if m.Levels[0].Sublevels >= e.l0StopWritesThreshold {
		if p := e.lastCompactionErr.Load(); p != nil {
			return true, p.err
		}
		if p := e.lastOtherBgErr.Load(); p != nil {
			return true, p.err
		}
		return true, nil
	}
	return false, nil
}

func (e *Engine) waitUntilFlushCanStart() error {
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		if err := e.closedErr(); err != nil {
			return err
		}
		stalled, stallErr := e.wouldWriteStall()
		if !stalled {
			return nil
		}
		if stallErr != nil {
			return fmt.Errorf("statestore/kvpebble: flush: %w", stallErr)
		}
		if ticker == nil {
			ticker = time.NewTicker(10 * time.Millisecond)
		}
		select {
		case <-e.closed:
			return pebble.ErrClosed
		case err := <-e.bgErr:
			return fmt.Errorf("statestore/kvpebble: flush: %w", err)
		case <-e.stallWake:
		case <-ticker.C:
		}
	}
}

// BackgroundError returns the most recent background error reported by Pebble
// (such as a failing compaction or flush), or nil if none is active.
func (e *Engine) BackgroundError() error {
	if p := e.lastCompactionErr.Load(); p != nil {
		return p.err
	}
	if p := e.lastFlushErr.Load(); p != nil {
		return p.err
	}
	if p := e.lastOtherBgErr.Load(); p != nil {
		return p.err
	}
	return nil
}

// Flush writes the memtable to sstables and returns an applied LSN that is
// on disk.  an Apply that runs at the same time can be in the flush or not,
// so the LSN is the one that was applied when Flush started.  when Pebble
// reports a background error before the flush completes, Flush returns that
// error with the last LSN that is known to be on disk.
func (e *Engine) Flush() (uint64, error) {
	return e.FlushContext(context.Background())
}

// FlushContext behaves like Flush while respecting ctx cancellation both when
// joining an in-flight flush and while waiting for Pebble's AsyncFlush or
// background flush to complete.
func (e *Engine) FlushContext(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return e.flushed.Load(), err
	}

	wantLSN := e.applied.Load()
	for {
		e.flushMu.Lock()
		if e.isClosed {
			e.flushMu.Unlock()
			return e.flushed.Load(), pebble.ErrClosed
		}
		if af := e.activeFlush; af != nil {
			e.flushMu.Unlock()
			select {
			case <-af.done:
			case <-ctx.Done():
				select {
				case <-af.done:
				default:
					return e.flushed.Load(), ctx.Err()
				}
			}
			if af.err != nil {
				return e.flushed.Load(), af.err
			}
			if af.lsn >= wantLSN {
				return af.lsn, nil
			}
			if err := ctx.Err(); err != nil {
				return e.flushed.Load(), err
			}
			continue
		}

		lsn := e.applied.Load()
		flushed := e.flushed.Load()
		if lsn == flushed {
			// No Apply completed after the last flush.  Never call AsyncFlush
			// as an idle probe because rotating memtables on a broken disk can
			// trigger an uncancellable Pebble write stall.
			e.flushMu.Unlock()
			if bgErr := e.BackgroundError(); bgErr != nil {
				return lsn, fmt.Errorf("statestore/kvpebble: flush: %w", bgErr)
			}
			return lsn, nil
		}

		af := &inFlightFlush{done: make(chan struct{})}
		e.activeFlush = af
		e.flushWG.Add(1)
		go e.runFlush(af, lsn)
		e.flushMu.Unlock()

		select {
		case <-af.done:
		case <-ctx.Done():
			select {
			case <-af.done:
			default:
				return e.flushed.Load(), ctx.Err()
			}
		}
		if af.err != nil {
			return e.flushed.Load(), af.err
		}
		if af.lsn >= wantLSN {
			return af.lsn, nil
		}
		if err := ctx.Err(); err != nil {
			return e.flushed.Load(), err
		}
	}
}

func (e *Engine) runFlush(af *inFlightFlush, lsn uint64) {
	var (
		flushedLSN uint64
		flushErr   error
	)
	defer func() {
		af.lsn = flushedLSN
		af.err = flushErr
		e.flushMu.Lock()
		if e.activeFlush == af {
			e.activeFlush = nil
		}
		e.flushMu.Unlock()
		close(af.done)
		e.flushWG.Done()
	}()

	if err := e.closedErr(); err != nil {
		flushErr = err
		return
	}

	// Drop any error queued before this flush wait started.
	select {
	case <-e.bgErr: //nolint:errcheck
	default:
	}

	done := e.pendingFlushDone
	targetLSN := e.pendingFlushLSN

	// If an earlier failed flush already completed in the background, reap its
	// completion before deciding whether a fresh AsyncFlush is still needed.
	if done != nil {
		select {
		case <-done:
			e.pendingFlushDone = nil
			if targetLSN > e.flushed.Load() {
				e.flushed.Store(targetLSN)
			}
			e.pendingFlushLSN = 0
			done = nil
		default:
		}
	}

	if done == nil {
		curFlushed := e.flushed.Load()
		if lsn <= curFlushed {
			flushedLSN = curFlushed
			if bgErr := e.BackgroundError(); bgErr != nil {
				flushErr = fmt.Errorf("statestore/kvpebble: flush: %w", bgErr)
			}
			return
		}
		if err := e.waitUntilFlushCanStart(); err != nil {
			flushErr = err
			return
		}
		var err error
		done, err = e.db.AsyncFlush()
		if err != nil {
			flushErr = err
			return
		}
		targetLSN = lsn
		e.pendingFlushDone = done
		e.pendingFlushLSN = targetLSN
	}

	select {
	case <-done:
	default:
		select {
		case <-done:
		case err := <-e.bgErr:
			select {
			case <-done:
				// The flush completed and the error came from an unrelated job.
			default:
				flushErr = fmt.Errorf("statestore/kvpebble: flush: %w", err)
				return
			}
		case <-e.closed:
			flushErr = pebble.ErrClosed
			return
		}
	}

	e.pendingFlushDone = nil
	e.pendingFlushLSN = 0
	if targetLSN > e.flushed.Load() {
		e.flushed.Store(targetLSN)
	}
	flushedLSN = e.flushed.Load()
}

// reader contains the key buffers and the iterator of one read.  it comes
// from readerPool so that a read does not allocate.
type reader struct {
	iter     *pebble.Iterator
	metaKey  [maxPhysKeyLen]byte
	valueKey [maxPhysKeyLen]byte
}

var readerPool = sync.Pool{
	New: func() any { return new(reader) },
}

// Close closes the iterator, which ends the use of the value bytes, and
// gives the reader back to the pool.
func (r *reader) Close() error {
	err := r.iter.Close()
	r.iter = nil
	readerPool.Put(r)
	return err
}

// getIterOptions makes a point read check the bloom filters of the last
// level too.  Pebble copies the struct and does not change it.
var getIterOptions = pebble.IterOptions{
	UseL6Filters: true,
}

// GetMeta reads the meta record of k.
func (e *Engine) GetMeta(k kvstore.Key) (kvstore.Meta, bool, error) {
	r := readerPool.Get().(*reader)
	defer readerPool.Put(r)
	n := encodeKeyPrefix(r.metaKey[:], k)
	r.metaKey[n] = suffixMeta

	v, closer, err := e.db.Get(r.metaKey[:n+1])
	if errors.Is(err, pebble.ErrNotFound) {
		return kvstore.Meta{}, false, nil
	}
	if err != nil {
		return kvstore.Meta{}, false, err
	}
	m, err := decodeMeta(v)
	if cerr := closer.Close(); err == nil {
		err = cerr
	}
	return m, err == nil, err
}

// ValueReads returns the number of suffixValue reads performed on Pebble.
func (e *Engine) ValueReads() int64 {
	return e.valueReads.Load()
}

// Get reads the meta record and the value record of k through one iterator,
// so both are from the same Apply.  the returned bytes are Pebble's own and
// stay valid until Release, which closes the iterator.
func (e *Engine) Get(k kvstore.Key) (kvstore.Meta, kvengine.Pinned, bool, error) {
	return e.GetWithMaxBytes(k, -1)
}

// GetWithMaxBytes reads the meta record of k and, when maxValBytes >= 0 and
// meta.ValueLen exceeds maxValBytes, returns (meta, Pinned{}, true,
// kvstore.ErrTooLarge) without seeking or loading the value record from Pebble.
func (e *Engine) GetWithMaxBytes(k kvstore.Key, maxValBytes int) (kvstore.Meta, kvengine.Pinned, bool, error) {
	r := readerPool.Get().(*reader)
	n := encodeKeyPrefix(r.metaKey[:], k)
	r.metaKey[n] = suffixMeta
	copy(r.valueKey[:n], r.metaKey[:n])
	r.valueKey[n] = suffixValue

	it, err := e.db.NewIter(&getIterOptions)
	if err != nil {
		readerPool.Put(r)
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	r.iter = it

	if !it.SeekPrefixGE(r.metaKey[:n+1]) {
		err := it.Error()
		if cerr := r.Close(); err == nil {
			err = cerr
		}
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	mv, err := it.ValueAndErr()
	if err != nil {
		_ = r.Close()
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	m, err := decodeMeta(mv)
	if err != nil {
		_ = r.Close()
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	if maxValBytes >= 0 && uint64(m.ValueLen) > uint64(maxValBytes) {
		if cerr := r.Close(); cerr != nil {
			return kvstore.Meta{}, kvengine.Pinned{}, false, cerr
		}
		return m, kvengine.Pinned{}, true, kvstore.ErrTooLarge
	}

	e.valueReads.Add(1)
	if !it.SeekPrefixGE(r.valueKey[:n+1]) {
		err := it.Error()
		if err == nil {
			err = errNoValue
		}
		_ = r.Close()
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	v, err := it.ValueAndErr()
	if err != nil {
		_ = r.Close()
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	return m, kvengine.NewPinned(v, r), true, nil
}

// GetListItemSeq looks up the arrival number and value byte length of itemID
// in list k using the ID index.
func (e *Engine) GetListItemSeq(k kvstore.Key, itemID string) (uint64, uint32, bool, error) {
	r := readerPool.Get().(*reader)
	defer readerPool.Put(r)
	idKey := encodeListIDKeyString(&r.metaKey, k, itemID)

	v, closer, err := e.db.Get(idKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	seq, valLen, err := decodeListIDValue(v)
	if err != nil {
		_ = closer.Close()
		return 0, 0, false, err
	}
	if err := closer.Close(); err != nil {
		return 0, 0, false, err
	}
	return seq, valLen, true, nil
}

type pebbleListSnapshot struct {
	snap    *pebble.Snapshot
	onClose func()
}

func (s *pebbleListSnapshot) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	return scanPebbleListItems(s.snap, k, minSeq, maxSeq, fn)
}

func (s *pebbleListSnapshot) Close() error {
	if s.snap == nil {
		return nil
	}
	snap := s.snap
	s.snap = nil
	err := snap.Close()
	if s.onClose != nil {
		s.onClose()
		s.onClose = nil
	}
	return err
}

// NewListSnapshot captures an immutable Pebble snapshot for scanning list items
// off-lock without retrying on concurrent writes. It synchronizes with Close
// via flushMu + snapWG so db.Close never races an open snapshot.
func (e *Engine) NewListSnapshot(_ kvstore.Key) (kvengine.ListSnapshot, error) {
	e.flushMu.Lock()
	if e.isClosed {
		e.flushMu.Unlock()
		return nil, pebble.ErrClosed
	}
	e.snapWG.Add(1)
	snap := e.db.NewSnapshot()
	e.flushMu.Unlock()
	return &pebbleListSnapshot{snap: snap, onClose: e.snapWG.Done}, nil
}

type pebbleRangeSnapshot struct {
	snap       *pebble.Snapshot
	valueReads *atomic.Int64
	onClose    func()
}

func (s *pebbleRangeSnapshot) ScanRange(
	dirKey kvstore.Key,
	lower, upper string,
	lowerExclusive, keysOnly, reverse bool,
	wantValue func(name string, meta kvstore.Meta) bool,
	fn func(name string, meta kvstore.Meta, val []byte) bool,
) error {
	return scanPebbleRange(s.snap, s.valueReads, dirKey, lower, upper, lowerExclusive, keysOnly, reverse, wantValue, fn)
}

func (s *pebbleRangeSnapshot) Close() error {
	if s.snap == nil {
		return nil
	}
	snap := s.snap
	s.snap = nil
	err := snap.Close()
	if s.onClose != nil {
		s.onClose()
		s.onClose = nil
	}
	return err
}

// NewRangeSnapshot captures an immutable Pebble snapshot for scanning directory
// entries off-lock. It synchronizes with Close via flushMu + snapWG so db.Close
// never races an open snapshot.
func (e *Engine) NewRangeSnapshot() (kvengine.RangeSnapshot, error) {
	e.flushMu.Lock()
	if e.isClosed {
		e.flushMu.Unlock()
		return nil, pebble.ErrClosed
	}
	e.snapWG.Add(1)
	snap := e.db.NewSnapshot()
	e.flushMu.Unlock()
	return &pebbleRangeSnapshot{snap: snap, valueReads: &e.valueReads, onClose: e.snapWG.Done}, nil
}

func scanPebbleRange(
	src pebbleIterFactory,
	valueReads *atomic.Int64,
	dirKey kvstore.Key,
	lower, upper string,
	lowerExclusive, keysOnly, reverse bool,
	wantValue func(name string, meta kvstore.Meta) bool,
	fn func(name string, meta kvstore.Meta, val []byte) bool,
) (err error) {
	if lower != "" && upper != "" && lower >= upper {
		return nil
	}
	if len(lower) > kvstore.MaxNameLen || len(upper) > kvstore.MaxNameLen {
		return kvstore.ErrInvalidArg
	}
	r := readerPool.Get().(*reader)
	defer readerPool.Put(r)

	dirPrefixLen := encodeDirPrefix(r.metaKey[:], dirKey)
	lowerLen := dirPrefixLen + copy(r.metaKey[dirPrefixLen:], lower)
	if lower != "" && lowerExclusive {
		// Seek strictly past both suffixMeta (0) and suffixValue (1) of lower
		// without touching its value blob; any longer name sharing lower as a
		// prefix has its next byte >= 0x2d > 0x00 and sorts strictly above this.
		r.metaKey[lowerLen] = 0
		r.metaKey[lowerLen+1] = suffixValue + 1
		lowerLen += 2
	}
	lowerBound := r.metaKey[:lowerLen]

	copy(r.valueKey[:dirPrefixLen], r.metaKey[:dirPrefixLen])
	var upperBound []byte
	if upper == "" {
		// dirPrefix ends with 0x00 terminating dir; incrementing that byte to
		// 0x01 bounds the scan tightly above every key in this directory and
		// below any other directory (all valid directory bytes are >= 0x2d).
		r.valueKey[dirPrefixLen-1] = 1
		upperBound = r.valueKey[:dirPrefixLen]
	} else {
		upperLen := dirPrefixLen + copy(r.valueKey[dirPrefixLen:], upper)
		upperBound = r.valueKey[:upperLen]
	}
	if bytes.Compare(lowerBound, upperBound) >= 0 {
		return nil
	}

	it, err := src.NewIter(&pebble.IterOptions{
		LowerBound: lowerBound,
		UpperBound: upperBound,
	})
	if err != nil {
		return err
	}
	defer func() {
		if cerr := it.Close(); err == nil {
			err = cerr
		}
	}()

	if !reverse {
		for ok := it.First(); ok; ok = it.Next() {
			pk := it.Key()
			if len(pk) < dirPrefixLen+3 || pk[len(pk)-2] != 0 {
				return errBadKey
			}
			suffix := pk[len(pk)-1]
			nameBytes := pk[dirPrefixLen : len(pk)-2]
			if len(nameBytes) > kvstore.MaxNameLen || indexZero(nameBytes) >= 0 {
				return errBadKey
			}
			switch suffix {
			case suffixMeta:
				mv, err := it.ValueAndErr()
				if err != nil {
					return err
				}
				m, err := decodeMeta(mv)
				if err != nil {
					return err
				}
				name := string(nameBytes)
				if keysOnly {
					if !fn(name, m, nil) {
						return it.Error()
					}
					continue
				}
				if wantValue != nil && !wantValue(name, m) {
					if !fn(name, m, nil) {
						return it.Error()
					}
					// Skip the paired suffixValue without calling ValueAndErr
					// so Pebble never reads its blob file.
					expectedLen := dirPrefixLen + len(name) + 2
					if !it.Next() {
						if err := it.Error(); err != nil {
							return err
						}
						return errNoValue
					}
					vpk := it.Key()
					if len(vpk) != expectedLen || vpk[len(vpk)-1] != suffixValue || vpk[len(vpk)-2] != 0 ||
						string(vpk[dirPrefixLen:len(vpk)-2]) != name {
						return errNoValue
					}
					continue
				}
				expectedLen := dirPrefixLen + len(name) + 2
				if !it.Next() {
					if err := it.Error(); err != nil {
						return err
					}
					return errNoValue
				}
				vpk := it.Key()
				if len(vpk) != expectedLen || vpk[len(vpk)-1] != suffixValue || vpk[len(vpk)-2] != 0 ||
					string(vpk[dirPrefixLen:len(vpk)-2]) != name {
					return errNoValue
				}
				if valueReads != nil {
					valueReads.Add(1)
				}
				val, err := it.ValueAndErr()
				if err != nil {
					return err
				}
				if !fn(name, m, val) {
					return it.Error()
				}
			case suffixValue:
				if !keysOnly {
					return errBadKey
				}
			default:
				return errBadKey
			}
		}
		return it.Error()
	}

	for ok := it.Last(); ok; ok = it.Prev() {
		pk := it.Key()
		if len(pk) < dirPrefixLen+3 || pk[len(pk)-2] != 0 {
			return errBadKey
		}
		suffix := pk[len(pk)-1]
		nameBytes := pk[dirPrefixLen : len(pk)-2]
		if len(nameBytes) > kvstore.MaxNameLen || indexZero(nameBytes) >= 0 {
			return errBadKey
		}
		if keysOnly {
			if suffix == suffixValue {
				continue
			}
			if suffix != suffixMeta {
				return errBadKey
			}
			mv, err := it.ValueAndErr()
			if err != nil {
				return err
			}
			m, err := decodeMeta(mv)
			if err != nil {
				return err
			}
			if !fn(string(nameBytes), m, nil) {
				return it.Error()
			}
			continue
		}
		switch suffix {
		case suffixValue:
			name := string(nameBytes)
			expectedLen := dirPrefixLen + len(name) + 2
			// Step to suffixMeta first so wantValue can reject skipped/oversized
			// keys before calling ValueAndErr on the value blob.
			if !it.Prev() {
				if err := it.Error(); err != nil {
					return err
				}
				return errBadKey
			}
			mpk := it.Key()
			if len(mpk) != expectedLen || mpk[len(mpk)-1] != suffixMeta || mpk[len(mpk)-2] != 0 ||
				string(mpk[dirPrefixLen:len(mpk)-2]) != name {
				return errBadKey
			}
			mv, err := it.ValueAndErr()
			if err != nil {
				return err
			}
			m, err := decodeMeta(mv)
			if err != nil {
				return err
			}
			if wantValue != nil && !wantValue(name, m) {
				if !fn(name, m, nil) {
					return it.Error()
				}
				continue
			}
			if !it.Next() {
				if err := it.Error(); err != nil {
					return err
				}
				return errNoValue
			}
			vpk := it.Key()
			if len(vpk) != expectedLen || vpk[len(vpk)-1] != suffixValue || vpk[len(vpk)-2] != 0 ||
				string(vpk[dirPrefixLen:len(vpk)-2]) != name {
				return errNoValue
			}
			if valueReads != nil {
				valueReads.Add(1)
			}
			v, err := it.ValueAndErr()
			if err != nil {
				return err
			}
			if !fn(name, m, v) {
				return it.Error()
			}
			// Step back to suffixMeta so the loop's it.Prev() moves directly to
			// the previous key's suffixValue.
			if !it.Prev() {
				return it.Error()
			}
		case suffixMeta:
			return errNoValue
		default:
			return errBadKey
		}
	}
	return it.Error()
}

type pebbleIterFactory interface {
	NewIter(o *pebble.IterOptions) (*pebble.Iterator, error)
}

// ScanListItems scans list k's items with minSeq <= seq <= maxSeq in
// ascending arrival order, stopping early when fn returns false.
func (e *Engine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	return scanPebbleListItems(e.db, k, minSeq, maxSeq, fn)
}

func scanPebbleListItems(src pebbleIterFactory, k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) (err error) {
	if maxSeq == 0 || minSeq > maxSeq {
		return nil
	}
	r := readerPool.Get().(*reader)
	defer readerPool.Put(r)

	prefixLen := encodeKeyPrefix(r.metaKey[:], k)
	r.metaKey[prefixLen] = suffixListItem
	binary.BigEndian.PutUint64(r.metaKey[prefixLen+1:prefixLen+1+seqLen], minSeq)
	lower := r.metaKey[:prefixLen+1+seqLen]

	copy(r.valueKey[:prefixLen], r.metaKey[:prefixLen])
	var upper []byte
	if maxSeq == math.MaxUint64 {
		r.valueKey[prefixLen] = suffixListID
		upper = r.valueKey[:prefixLen+1]
	} else {
		r.valueKey[prefixLen] = suffixListItem
		binary.BigEndian.PutUint64(r.valueKey[prefixLen+1:prefixLen+1+seqLen], maxSeq+1)
		upper = r.valueKey[:prefixLen+1+seqLen]
	}

	it, err := src.NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: upper,
	})
	if err != nil {
		return err
	}
	defer func() {
		if cerr := it.Close(); err == nil {
			err = cerr
		}
	}()

	minItemKeyLen := prefixLen + 1 + seqLen
	for ok := it.First(); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) < minItemKeyLen || len(pk) > minItemKeyLen+kvstore.MaxItemIDLen || pk[prefixLen] != suffixListItem {
			return errBadKey
		}
		seq := binary.BigEndian.Uint64(pk[prefixLen+1 : minItemKeyLen])
		itemID := string(pk[minItemKeyLen:])
		v, err := it.ValueAndErr()
		if err != nil {
			return err
		}
		if !fn(seq, itemID, v) {
			break
		}
	}
	return it.Error()
}

// ScanListWithMeta reads k's meta record and scans its items in [minSeq, maxSeq]
// through one Pebble iterator so header validation and item reads observe the
// same committed Apply.
func (e *Engine) ScanListWithMeta(
	k kvstore.Key,
	minSeq, maxSeq uint64,
	checkMeta func(kvstore.Meta) bool,
	fn func(seq uint64, itemID string, val []byte) bool,
) (meta kvstore.Meta, found bool, err error) {
	r := readerPool.Get().(*reader)
	defer readerPool.Put(r)

	prefixLen := encodeKeyPrefix(r.metaKey[:], k)
	r.metaKey[prefixLen] = suffixMeta
	lower := r.metaKey[:prefixLen+1]

	copy(r.valueKey[:prefixLen], r.metaKey[:prefixLen])
	var upper []byte
	if maxSeq == math.MaxUint64 {
		r.valueKey[prefixLen] = suffixListID
		upper = r.valueKey[:prefixLen+1]
	} else {
		r.valueKey[prefixLen] = suffixListItem
		binary.BigEndian.PutUint64(r.valueKey[prefixLen+1:prefixLen+1+seqLen], maxSeq+1)
		upper = r.valueKey[:prefixLen+1+seqLen]
	}

	it, err := e.db.NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: upper,
	})
	if err != nil {
		return kvstore.Meta{}, false, err
	}
	defer func() {
		if cerr := it.Close(); err == nil && cerr != nil {
			err = cerr
			found = false
		}
	}()

	if !it.First() {
		return kvstore.Meta{}, false, it.Error()
	}
	pk := it.Key()
	if len(pk) != prefixLen+1 || pk[prefixLen] != suffixMeta {
		return kvstore.Meta{}, false, it.Error()
	}
	mv, err := it.ValueAndErr()
	if err != nil {
		return kvstore.Meta{}, false, err
	}
	m, err := decodeMeta(mv)
	if err != nil {
		return kvstore.Meta{}, false, err
	}
	if checkMeta != nil && !checkMeta(m) {
		return m, true, nil
	}
	if maxSeq == 0 || minSeq > maxSeq {
		return m, true, nil
	}

	var seekBuf [maxKeyLen + seqLen]byte
	copy(seekBuf[:prefixLen], r.metaKey[:prefixLen])
	seekBuf[prefixLen] = suffixListItem
	binary.BigEndian.PutUint64(seekBuf[prefixLen+1:prefixLen+1+seqLen], minSeq)
	minItemKeyLen := prefixLen + 1 + seqLen
	for ok := it.SeekGE(seekBuf[:minItemKeyLen]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) < minItemKeyLen || len(pk) > minItemKeyLen+kvstore.MaxItemIDLen || pk[prefixLen] != suffixListItem {
			return kvstore.Meta{}, false, errBadKey
		}
		seq := binary.BigEndian.Uint64(pk[prefixLen+1 : minItemKeyLen])
		itemID := string(pk[minItemKeyLen:])
		v, err := it.ValueAndErr()
		if err != nil {
			return kvstore.Meta{}, false, err
		}
		if !fn(seq, itemID, v) {
			break
		}
	}
	if err := it.Error(); err != nil {
		return kvstore.Meta{}, false, err
	}
	return m, true, nil
}

var errNoValue = errors.New("statestore/kvpebble: meta record without a value record")

// ScanMeta calls fn for meta records in physical key order.  the cursor is
// a copy of the physical key of the last record that fn got, and the next
// call starts after all records of that key.  the scan skips over value
// records, list item records and list ID index records without reading their
// values.
func (e *Engine) ScanMeta(cursor []byte, limit int, fn func(kvstore.Key, kvstore.Meta) bool) (next []byte, err error) {
	if limit <= 0 {
		return nil, fmt.Errorf("statestore/kvpebble: scan limit %d", limit)
	}
	var lower []byte
	if cursor != nil {
		ck, suffix, err := decodeKey(cursor)
		if err != nil || suffix != suffixMeta {
			return nil, fmt.Errorf("statestore/kvpebble: scan cursor: %w", errBadKey)
		}
		lower = append([]byte(nil), cursor...)
		if ck.Kind == kvstore.KindList {
			lower[len(lower)-1] = suffixListEnd
		} else {
			lower[len(lower)-1] = suffixValue + 1
		}
	}

	it, err := e.db.NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: keysEnd,
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := it.Close(); err == nil {
			err = cerr
		}
	}()

	var skipBuf [maxPhysKeyLen]byte
	n := 0
	for ok := it.First(); ok; {
		pk := it.Key()
		k, prefixLen, suffix, err := decodeKeyPrefix(pk)
		if err != nil {
			return nil, err
		}
		switch suffix {
		case suffixMeta:
			if len(pk) != prefixLen+1 {
				return nil, errBadKey
			}
			mv, err := it.ValueAndErr()
			if err != nil {
				return nil, err
			}
			m, err := decodeMeta(mv)
			if err != nil {
				return nil, err
			}
			n++
			if !fn(k, m) || n == limit {
				return append([]byte(nil), pk...), nil
			}
			if k.Kind == kvstore.KindList {
				copy(skipBuf[:prefixLen], pk[:prefixLen])
				skipBuf[prefixLen] = suffixListEnd
				ok = it.SeekGE(skipBuf[:prefixLen+1])
			} else {
				ok = it.Next()
			}
		case suffixValue:
			if len(pk) != prefixLen+1 {
				return nil, errBadKey
			}
			ok = it.Next()
		case suffixListItem, suffixListID:
			copy(skipBuf[:prefixLen], pk[:prefixLen])
			skipBuf[prefixLen] = suffixListEnd
			ok = it.SeekGE(skipBuf[:prefixLen+1])
		default:
			return nil, errBadKey
		}
	}
	return nil, it.Error()
}

// Close closes the database.  it does not flush, so every Apply after the
// last Flush is lost and the caller replays it from the replicated WAL.
// every value from Get must be released first.
func (e *Engine) Close() error {
	e.flushMu.Lock()
	if !e.isClosed {
		e.isClosed = true
		close(e.closed)
	}
	e.flushMu.Unlock()
	e.flushWG.Wait()
	e.snapWG.Wait()

	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	err := e.batch.Close()
	if cerr := e.db.Close(); err == nil {
		err = cerr
	}
	return err
}
