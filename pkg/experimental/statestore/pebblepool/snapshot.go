package pebblepool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

const maxIngestSSTBytes int64 = 64 << 20

// Entry represents a single logical key/value pair during export or import.
type Entry struct {
	Key   []byte
	Value []byte
}

// EntryIterator streams logical key/value pairs in strictly ascending key order
// into ImportPartition.
type EntryIterator interface {
	Next() bool
	Key() []byte
	Value() []byte
	Err() error
}

// SliceEntryIterator adapts a slice of Entries to EntryIterator.
type SliceEntryIterator struct {
	entries []Entry
	idx     int
}

// NewSliceEntryIterator constructs an EntryIterator over entries.
func NewSliceEntryIterator(entries []Entry) *SliceEntryIterator {
	return &SliceEntryIterator{entries: entries, idx: -1}
}

func (s *SliceEntryIterator) Next() bool {
	s.idx++
	return s.idx < len(s.entries)
}

func (s *SliceEntryIterator) Key() []byte {
	return s.entries[s.idx].Key
}

func (s *SliceEntryIterator) Value() []byte {
	return s.entries[s.idx].Value
}

func (s *SliceEntryIterator) Err() error { return nil }

// ImportStats summarizes the work performed by ImportPartition.
type ImportStats struct {
	// Committed reports that activation committed the new incarnation into the
	// live DB (and hid any replaced incarnation handles). If the trailing
	// FlushContext fails, Committed is true alongside the returned error so
	// callers know live state already switched and must not retry with
	// ExpectedOldIncarnation.
	Committed                bool
	Incarnation              uint64
	Keys                     uint64
	Bytes                    uint64
	UsedBatchFastPath        bool
	SSTFiles                 int
	IngestBytes              uint64
	MemtableOverlappingFiles int
	ApproxIngestedIntoL0     uint64
}

// ImportOptions configures optional CAS preconditions for
// ImportPartitionWithOptions and ImportMemPartitionWithOptions.
type ImportOptions struct {
	// ExpectedOldIncarnation, when non-zero, requires the currently active or
	// frozen partition at (groupID, partID) to have this exact Incarnation
	// before replacement; otherwise ErrIncarnationMismatch is returned.
	ExpectedOldIncarnation uint64
	// RequireAbsent, when true, rejects overwriting any existing non-deleted
	// partition at (groupID, partID) with ErrPartitionExists.
	RequireAbsent bool
}

// ExportPartition exports a consistent snapshot cut of handle using a
// range-scoped Pebble EventuallyFileOnlySnapshot covering only
// [0x01][groupID][partID] and [P, nextPrefix(P)). Reading metadata and data
// from the exact same snapshot guarantees cut consistency without blocking
// compaction for sibling partitions. The physical 17-byte prefix is stripped
// before invoking fn. Both the iterator and snapshot are closed on error or
// panic.
func ExportPartition(
	ctx context.Context,
	handle *PartitionHandle,
	fn func(logicalKey, val []byte) error,
) (PartitionMeta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if handle == nil {
		return PartitionMeta{}, fmt.Errorf("%w: nil partition handle", ErrInvalidConfig)
	}
	if fn == nil {
		return PartitionMeta{}, fmt.Errorf("%w: nil export callback", ErrInvalidConfig)
	}
	if err := ctx.Err(); err != nil {
		return PartitionMeta{}, err
	}

	prefix, upperBound, _, _, inc, pin, err := handle.acquirePinnedRead()
	if err != nil {
		return PartitionMeta{}, err
	}
	// Outer defer ensures pin & op refcount are ALWAYS released even if
	// efos.Close() or it.Close() panics.
	defer func() {
		pin.Add(-1)
		handle.db.releaseOp()
	}()

	var mkBuf [PartMetaKeyLen]byte
	metaKey := make([]byte, PartMetaKeyLen)
	copy(metaKey, EncodePartMetaKey(&mkBuf, handle.groupID, handle.partID))
	metaEnd := make([]byte, PartMetaKeyLen+1)
	copy(metaEnd, metaKey)
	metaEnd[PartMetaKeyLen] = 0x00

	lower := make([]byte, DataPrefixLen)
	copy(lower, prefix[:])
	upper := make([]byte, DataPrefixLen)
	copy(upper, upperBound[:])

	// Strictly ordered, non-overlapping ranges: nsPartMeta (0x01) < nsData (0x03).
	efos := handle.db.pebble.NewEventuallyFileOnlySnapshot([]pebble.KeyRange{
		{Start: metaKey, End: metaEnd},
		{Start: lower, End: upper},
	})
	efosClosed := false
	closeEFOS := func() error {
		if efosClosed {
			return nil
		}
		efosClosed = true
		return efos.Close()
	}
	defer func() { _ = closeEFOS() }()

	mv, closer, err := efos.Get(metaKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return PartitionMeta{}, ErrPartitionNotFound
	}
	if err != nil {
		return PartitionMeta{}, err
	}
	meta, derr := DecodePartMeta(mv)
	cerr := closer.Close()
	if derr != nil {
		return PartitionMeta{}, derr
	}
	if cerr != nil {
		return PartitionMeta{}, cerr
	}
	if meta.State == StateDeleted {
		return PartitionMeta{}, ErrPartitionDeleted
	}
	if meta.Incarnation != inc {
		return PartitionMeta{}, fmt.Errorf("%w: snapshot inc=%d meta inc=%d", ErrIncarnationMismatch, inc, meta.Incarnation)
	}

	it, err := efos.NewIterWithContext(ctx, &pebble.IterOptions{
		LowerBound:   lower,
		UpperBound:   upper,
		UseL6Filters: true,
	})
	if err != nil {
		return PartitionMeta{}, err
	}
	itClosed := false
	closeIter := func() error {
		if itClosed {
			return nil
		}
		itClosed = true
		return it.Close()
	}
	defer func() { _ = closeIter() }()

	for ok := it.First(); ok; ok = it.Next() {
		if err := ctx.Err(); err != nil {
			return PartitionMeta{}, err
		}
		k := it.Key()
		if len(k) < DataPrefixLen {
			return PartitionMeta{}, fmt.Errorf("%w: short physical data key length %d", ErrInvalidKey, len(k))
		}
		lk := k[DataPrefixLen:len(k):len(k)]
		val, verr := it.ValueAndErr()
		if verr != nil {
			return PartitionMeta{}, verr
		}
		if err := fn(lk, val[:len(val):len(val)]); err != nil {
			return PartitionMeta{}, err
		}
	}
	if err := it.Error(); err != nil {
		return PartitionMeta{}, err
	}
	if err := closeIter(); err != nil {
		return PartitionMeta{}, err
	}
	if err := closeEFOS(); err != nil {
		return PartitionMeta{}, err
	}
	return meta, nil
}

// ImportPartition imports a sorted stream of logical key/value pairs into
// (db, groupID, partID) under a brand-new monotonic incarnation.
//
// Crash-safety protocol:
//  1. Allocate dstInc, pin it in memory, persist [0x04] (nextIncarnation) +
//     [0x02][partID][dstInc] (reclaim_queue), and flush DB BEFORE any SST is
//     written or ingested.
//  2. Buffer entries up to db.tinyIngestMaxBytes (default 64 KiB):
//     - <= TinyIngestMaxBytes (including empty 0-key partitions): apply all
//     keys, delete [0x02][partID][dstInc], and activate [0x01][groupID][partID]
//     in ONE Pebble batch + flush.
//     - > TinyIngestMaxBytes: write sorted external SST file(s) with synced
//     file handles, call db.IngestWithStats (zero memtable overlap -> L6),
//     then atomically delete [0x02][partID][dstInc] and activate
//     [0x01][groupID][partID] in one batch + flush.
//  3. Reject unsorted or duplicate keys; clean up temp SST files on error/panic.
func ImportPartition(
	ctx context.Context,
	db *DB,
	groupID uint32,
	partID partition.PartitionID,
	meta PartitionMeta,
	iter EntryIterator,
) (ImportStats, error) {
	return ImportPartitionWithOptions(ctx, db, groupID, partID, meta, iter, ImportOptions{})
}

// PartitionImporter streams sorted logical key/value pairs directly into
// bounded-RAM on-disk SST files (or a single Pebble batch when total bytes stay
// within TinyIngestMaxBytes) under a freshly reserved monotonic incarnation.
//
// Callers MUST terminate every PartitionImporter with either Finish or Abort
// (e.g. `defer func() { _ = imp.Abort() }()` right after NewPartitionImporter)
// so the staging incarnation pin, DB op refcount, and temp SST files are always
// released.
type PartitionImporter struct {
	mu      lockrank.Mutex[lockrank.PebblePoolImport]
	db      *DB
	groupID uint32
	partID  partition.PartitionID

	dstInc uint64
	dstPin *atomic.Int64
	prefix [DataPrefixLen]byte

	tinyMaxBytes    int64
	maxSSTFileBytes int64

	closed      bool
	spilled     bool
	writeErr    error
	hasPrev     bool
	lastKey     []byte
	entryCount  uint64
	totalBytes  int64
	tinyEntries []Entry

	sstPaths       []string
	sstWriter      *sstable.Writer
	sstFileBytes   int64
	sstFileIdx     int
	physKeyBuf     []byte
	writerOpts     sstable.WriterOptions
	writerOptsInit bool
	tmpDirCreated  bool
}

// NewPartitionImporter reserves a fresh monotonic staging incarnation (persisting
// [0x04] + [0x02][partID][dstInc] and flushing once) and returns a streaming
// PartitionImporter for (groupID, partID).
func (d *DB) NewPartitionImporter(
	ctx context.Context,
	groupID uint32,
	partID partition.PartitionID,
) (*PartitionImporter, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil {
		return nil, fmt.Errorf("%w: nil DB", ErrInvalidConfig)
	}
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := d.acquireOp(); err != nil {
		return nil, err
	}
	ok := false
	var dstPin *atomic.Int64
	defer func() {
		if !ok {
			if dstPin != nil {
				dstPin.Add(-1)
			}
			d.releaseOp()
		}
	}()

	dstInc, pin, err := d.reserveStagingIncarnation(ctx, partID)
	if err != nil {
		return nil, err
	}
	dstPin = pin

	lower, err := DataLowerBound(partID, dstInc)
	if err != nil {
		return nil, err
	}
	var prefix [DataPrefixLen]byte
	copy(prefix[:], lower)

	ok = true
	return &PartitionImporter{
		db:              d,
		groupID:         groupID,
		partID:          partID,
		dstInc:          dstInc,
		dstPin:          dstPin,
		prefix:          prefix,
		tinyMaxBytes:    d.tinyIngestMaxBytes,
		maxSSTFileBytes: maxIngestSSTBytes,
	}, nil
}

// Add appends one logical key/value pair in strictly ascending logical key order.
// While total logical bytes remain <= TinyIngestMaxBytes, entries are buffered in
// memory for the single-batch fast path. Once the threshold is exceeded, buffered
// entries are spilled to an on-disk SST file, RAM is released, and all subsequent
// entries stream directly to rotated L6 SST files.
func (imp *PartitionImporter) Add(logicalKey, val []byte) error {
	if imp == nil {
		return fmt.Errorf("%w: nil PartitionImporter", ErrInvalidConfig)
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()

	if imp.closed {
		return ErrClosed
	}
	if imp.writeErr != nil {
		return imp.writeErr
	}
	if imp.hasPrev && bytes.Compare(imp.lastKey, logicalKey) >= 0 {
		return fmt.Errorf("%w: prev=%x cur=%x", ErrUnsortedKeys, imp.lastKey, logicalKey)
	}

	newTotalBytes := imp.totalBytes + int64(len(logicalKey)+len(val))
	if !imp.spilled && newTotalBytes <= imp.tinyMaxBytes {
		kCopy := make([]byte, len(logicalKey))
		copy(kCopy, logicalKey)
		vCopy := make([]byte, len(val))
		copy(vCopy, val)
		imp.tinyEntries = append(imp.tinyEntries, Entry{Key: kCopy, Value: vCopy})
		imp.lastKey = append(imp.lastKey[:0], logicalKey...)
		imp.hasPrev = true
		imp.entryCount++
		imp.totalBytes = newTotalBytes
		return nil
	}

	if !imp.spilled {
		for _, e := range imp.tinyEntries {
			if err := imp.writeToSSTLocked(e.Key, e.Value); err != nil {
				imp.writeErr = err
				return err
			}
		}
		imp.tinyEntries = nil
		imp.spilled = true
	}
	if err := imp.writeToSSTLocked(logicalKey, val); err != nil {
		imp.writeErr = err
		return err
	}

	imp.lastKey = append(imp.lastKey[:0], logicalKey...)
	imp.hasPrev = true
	imp.entryCount++
	imp.totalBytes = newTotalBytes
	return nil
}

// LastKey returns a copy of the last accepted logical key, or nil if no keys
// have been added yet.
func (imp *PartitionImporter) LastKey() []byte {
	if imp == nil {
		return nil
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()
	if !imp.hasPrev {
		return nil
	}
	out := make([]byte, len(imp.lastKey))
	copy(out, imp.lastKey)
	return out
}

// EntryCount returns the number of entries accepted so far.
func (imp *PartitionImporter) EntryCount() uint64 {
	if imp == nil {
		return 0
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()
	return imp.entryCount
}

// TotalBytes returns the total logical key+value bytes accepted so far.
func (imp *PartitionImporter) TotalBytes() int64 {
	if imp == nil {
		return 0
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()
	return imp.totalBytes
}

// Incarnation returns the reserved destination incarnation for this import.
func (imp *PartitionImporter) Incarnation() uint64 {
	if imp == nil {
		return 0
	}
	return imp.dstInc
}

// Finish completes the import (applying the tiny batch or ingesting spilled
// SSTs), atomically activates [0x01][groupID][partID] subject to opts CAS
// preconditions, flushes durability, and releases all importer resources.
//
// Finish is one-shot: whether it succeeds, fails, or panics, the importer is
// closed and its staging pin, DB op refcount, and temp SST files are released.
func (imp *PartitionImporter) Finish(
	ctx context.Context,
	meta PartitionMeta,
	opts ImportOptions,
) (ImportStats, error) {
	if imp == nil {
		return ImportStats{}, fmt.Errorf("%w: nil PartitionImporter", ErrInvalidConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	imp.mu.Lock()
	defer imp.mu.Unlock()

	if imp.closed {
		return ImportStats{}, ErrClosed
	}
	defer func() { _ = imp.releaseLocked() }()

	if imp.writeErr != nil {
		return ImportStats{}, imp.writeErr
	}
	if err := ctx.Err(); err != nil {
		return ImportStats{}, err
	}

	if meta.Version == 0 {
		meta.Version = PartitionMetaVersion
	}
	if meta.State == 0 {
		meta.State = StateActive
	}
	if meta.State == StateDeleted || !meta.State.Valid() {
		return ImportStats{}, fmt.Errorf("%w: invalid import state %d", ErrInvalidMeta, meta.State)
	}

	outMeta := meta
	outMeta.Version = PartitionMetaVersion
	outMeta.Incarnation = imp.dstInc

	// Fast path: tiny partition (<= TinyIngestMaxBytes, including empty 0-key).
	if !imp.spilled {
		b := imp.db.pebble.NewBatch()
		defer func() { _ = b.Close() }()

		for _, e := range imp.tinyEntries {
			imp.physKeyBuf = EncodeDataKey(imp.physKeyBuf[:0], imp.prefix, e.Key)
			if err := b.Set(imp.physKeyBuf, e.Value, nil); err != nil {
				return ImportStats{}, err
			}
		}
		retiredOld, err := imp.db.commitActivationBatch(b, imp.groupID, imp.partID, imp.dstInc, outMeta, opts)
		if err != nil {
			return ImportStats{}, err
		}
		if !retiredOld {
			imp.db.pendingReclaims.Add(-1)
		}
		st := ImportStats{
			Committed:         true,
			Incarnation:       imp.dstInc,
			Keys:              imp.entryCount,
			Bytes:             uint64(imp.totalBytes),
			UsedBatchFastPath: true,
		}
		// Activation is already committed in memory (and any replaced oldInc
		// handles are hidden); flush without honoring caller ctx cancellation
		// (still bounded by db.closed).
		if err := imp.db.FlushContext(context.WithoutCancel(ctx)); err != nil {
			return st, err
		}
		return st, nil
	}

	// SST ingest path: finish & sync final SST file, then ingest into Pebble.
	if imp.sstWriter != nil {
		w := imp.sstWriter
		imp.sstWriter = nil
		if err := w.Close(); err != nil {
			return ImportStats{}, fmt.Errorf("statestore/pebblepool: close ingest sst: %w", err)
		}
	}

	ingestStats, err := imp.db.pebble.IngestWithStats(ctx, imp.sstPaths)
	if err != nil {
		return ImportStats{}, fmt.Errorf("statestore/pebblepool: ingest sst: %w", err)
	}

	if hook := imp.db.onAfterIngestBeforeActivate; hook != nil {
		if err := hook(); err != nil {
			return ImportStats{}, err
		}
	}

	if err := ctx.Err(); err != nil {
		return ImportStats{}, err
	}

	b := imp.db.pebble.NewBatch()
	defer func() { _ = b.Close() }()

	retiredOld, err := imp.db.commitActivationBatch(b, imp.groupID, imp.partID, imp.dstInc, outMeta, opts)
	if err != nil {
		return ImportStats{}, err
	}
	if !retiredOld {
		imp.db.pendingReclaims.Add(-1)
	}
	st := ImportStats{
		Committed:                true,
		Incarnation:              imp.dstInc,
		Keys:                     imp.entryCount,
		Bytes:                    uint64(imp.totalBytes),
		UsedBatchFastPath:        false,
		SSTFiles:                 len(imp.sstPaths),
		IngestBytes:              ingestStats.Bytes,
		MemtableOverlappingFiles: ingestStats.MemtableOverlappingFiles,
		ApproxIngestedIntoL0:     ingestStats.ApproxIngestedIntoL0Bytes,
	}
	if err := imp.db.FlushContext(context.WithoutCancel(ctx)); err != nil {
		return st, err
	}

	return st, nil
}

// Abort cancels an in-progress import, closing any open SST writer, deleting
// all temporary SST files, and releasing the staging incarnation pin and DB op
// refcount. Safe to call multiple times or after Finish (idempotent no-op).
// Any reserved [0x02][partID][dstInc] entry remains in reclaim_queue for safe
// background reclamation.
func (imp *PartitionImporter) Abort() error {
	if imp == nil {
		return nil
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()
	return imp.releaseLocked()
}

func (imp *PartitionImporter) openNextSSTLocked() error {
	if imp.sstWriter != nil {
		w := imp.sstWriter
		imp.sstWriter = nil
		if err := w.Close(); err != nil {
			return fmt.Errorf("statestore/pebblepool: close ingest sst: %w", err)
		}
		imp.sstFileBytes = 0
	}
	if !imp.tmpDirCreated {
		if err := imp.db.fs.MkdirAll(imp.db.ingestTmpDir(), 0o755); err != nil {
			return fmt.Errorf("statestore/pebblepool: mkdir ingest-tmp: %w", err)
		}
		imp.tmpDirCreated = true
	}
	if !imp.writerOptsInit {
		imp.writerOpts = imp.db.opts.MakeWriterOptions(6, imp.db.pebble.FormatMajorVersion().MaxTableFormat())
		imp.writerOptsInit = true
	}
	name := fmt.Sprintf("import-%d-%d-%d.sst", imp.partID, imp.dstInc, imp.sstFileIdx)
	imp.sstFileIdx++
	path := imp.db.fs.PathJoin(imp.db.ingestTmpDir(), name)
	f, err := imp.db.fs.Create(path, vfs.WriteCategoryUnspecified)
	if err != nil {
		return fmt.Errorf("statestore/pebblepool: create temp sst %s: %w", path, err)
	}
	imp.sstPaths = append(imp.sstPaths, path)
	imp.sstWriter = sstable.NewWriter(objstorageprovider.NewFileWritable(f), imp.writerOpts)
	return nil
}

func (imp *PartitionImporter) writeToSSTLocked(lk, val []byte) error {
	if imp.sstWriter == nil || imp.sstFileBytes >= imp.maxSSTFileBytes {
		if err := imp.openNextSSTLocked(); err != nil {
			return err
		}
	}
	imp.physKeyBuf = EncodeDataKey(imp.physKeyBuf[:0], imp.prefix, lk)
	if err := imp.sstWriter.Set(imp.physKeyBuf, val); err != nil {
		return fmt.Errorf("statestore/pebblepool: write sst entry: %w", err)
	}
	imp.sstFileBytes += int64(len(imp.physKeyBuf) + len(val))
	return nil
}

func (imp *PartitionImporter) removeTempSSTsLocked() {
	for _, p := range imp.sstPaths {
		if rerr := imp.db.fs.Remove(p); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			imp.db.logger.Warn("pebblepool: failed removing temp ingest sst", "path", p, "err", rerr)
		}
	}
	imp.sstPaths = nil
}

func (imp *PartitionImporter) releaseLocked() error {
	if imp.closed {
		return nil
	}
	imp.closed = true
	imp.tinyEntries = nil

	// Outer defer ensures dstPin and opState are ALWAYS released even if
	// sstWriter.Close() or fs.Remove() panics.
	defer func() {
		if imp.dstPin != nil {
			imp.dstPin.Add(-1)
			imp.dstPin = nil
		}
		if imp.db != nil {
			imp.db.releaseOp()
		}
	}()
	defer imp.removeTempSSTsLocked()

	if imp.sstWriter != nil {
		w := imp.sstWriter
		imp.sstWriter = nil
		if err := w.Close(); err != nil {
			return err
		}
	}
	return nil
}

// ImportPartitionWithOptions behaves like ImportPartition while additionally
// enforcing optional CAS preconditions in opts atomically during activation.
func ImportPartitionWithOptions(
	ctx context.Context,
	db *DB,
	groupID uint32,
	partID partition.PartitionID,
	meta PartitionMeta,
	iter EntryIterator,
	opts ImportOptions,
) (ImportStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if db == nil {
		return ImportStats{}, fmt.Errorf("%w: nil DB", ErrInvalidConfig)
	}
	if !partID.Valid() {
		return ImportStats{}, partition.ErrInvalidPartitionID
	}
	if err := ctx.Err(); err != nil {
		return ImportStats{}, err
	}

	if meta.Version == 0 {
		meta.Version = PartitionMetaVersion
	}
	if meta.State == 0 {
		meta.State = StateActive
	}
	if meta.State == StateDeleted || !meta.State.Valid() {
		return ImportStats{}, fmt.Errorf("%w: invalid import state %d", ErrInvalidMeta, meta.State)
	}

	imp, err := db.NewPartitionImporter(ctx, groupID, partID)
	if err != nil {
		return ImportStats{}, err
	}
	defer func() { _ = imp.Abort() }()

	if iter != nil {
		for iter.Next() {
			if err := ctx.Err(); err != nil {
				return ImportStats{}, err
			}
			if err := imp.Add(iter.Key(), iter.Value()); err != nil {
				return ImportStats{}, err
			}
		}
		if err := iter.Err(); err != nil {
			return ImportStats{}, err
		}
	}

	return imp.Finish(ctx, meta, opts)
}

// commitActivationBatch atomically under d.incMu.Lock():
//   - validates CAS preconditions (RequireAbsent, ExpectedOldIncarnation, and
//     rejects overwriting a non-deleted partition with existing.OwnershipEpoch > outMeta.OwnershipEpoch)
//   - retires any pre-existing live incarnation at [0x01][groupID][partID] into [0x02]
//   - marks all registered handles for that replaced incarnation hidden BEFORE applyBatch
//   - deletes [0x02][partID][dstInc]
//   - writes [0x01][groupID][partID] = outMeta
//   - commits b via d.applyBatch (rolling back handle hidden bits on error/panic)
func (d *DB) commitActivationBatch(
	b *pebble.Batch,
	groupID uint32,
	partID partition.PartitionID,
	dstInc uint64,
	outMeta PartitionMeta,
	opts ImportOptions,
) (retiredOld bool, err error) {
	d.incMu.Lock()
	defer d.incMu.Unlock()

	existing, found, err := d.readPartitionMetaUnchecked(groupID, partID)
	if err != nil {
		return false, err
	}
	hasLive := found && existing.State != StateDeleted
	if opts.RequireAbsent && hasLive {
		return false, fmt.Errorf("%w: group=%d part=%d inc=%d", ErrPartitionExists, groupID, partID, existing.Incarnation)
	}
	if opts.ExpectedOldIncarnation != 0 {
		if !hasLive || existing.Incarnation != opts.ExpectedOldIncarnation {
			return false, fmt.Errorf("%w: expected old inc=%d found=%v state=%s inc=%d",
				ErrIncarnationMismatch, opts.ExpectedOldIncarnation, found, existing.State, existing.Incarnation)
		}
	}
	if hasLive && existing.OwnershipEpoch > outMeta.OwnershipEpoch {
		return false, fmt.Errorf("%w: existing epoch=%d > incoming epoch=%d for group=%d part=%d",
			ErrStaleEpoch, existing.OwnershipEpoch, outMeta.OwnershipEpoch, groupID, partID)
	}
	if found && existing.ReclaimedBelowEpoch > outMeta.ReclaimedBelowEpoch {
		outMeta.ReclaimedBelowEpoch = existing.ReclaimedBelowEpoch
	}
	var oldInc uint64
	if hasLive && existing.Incarnation != dstInc {
		oldInc = existing.Incarnation
		var oldRKBuf [ReclaimKeyLen]byte
		var oldRVBuf [reclaimValLen]byte
		oldRK, err := EncodeReclaimKey(&oldRKBuf, partID, oldInc)
		if err != nil {
			return false, err
		}
		if err := b.Set(oldRK, encodeReclaimVal(&oldRVBuf, ReclaimReasonRetired, d.clock.Now().UnixNano()), nil); err != nil {
			return false, err
		}
		retiredOld = true
	}

	var dstRKBuf [ReclaimKeyLen]byte
	dstRK, err := EncodeReclaimKey(&dstRKBuf, partID, dstInc)
	if err != nil {
		return false, err
	}
	if err := b.Delete(dstRK, nil); err != nil {
		return false, err
	}

	var mkBuf [PartMetaKeyLen]byte
	var mvBuf [partMetaValLen]byte
	mv, err := EncodePartMeta(&mvBuf, outMeta)
	if err != nil {
		return false, err
	}
	if err := b.Set(EncodePartMetaKey(&mkBuf, groupID, partID), mv, nil); err != nil {
		return false, err
	}

	var transitioned *partitionIncState
	if retiredOld {
		transitioned = d.hideIncStateLocked(partID, oldInc)
	}
	applied := false
	defer func() {
		if !applied {
			restoreHiddenIncStateLocked(transitioned)
		}
	}()

	actSeq, err := d.applyBatch(b)
	if err != nil {
		return false, err
	}
	d.createdWriteSeq[incKey{partID: partID, inc: dstInc}] = actSeq
	applied = true
	return retiredOld, nil
}
