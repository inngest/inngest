package pebblepool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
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

	if err := db.acquireOp(); err != nil {
		return ImportStats{}, err
	}
	defer db.releaseOp()

	dstInc, dstPin, err := db.reserveStagingIncarnation(ctx, partID)
	if err != nil {
		return ImportStats{}, err
	}
	defer dstPin.Add(-1)

	lower, err := DataLowerBound(partID, dstInc)
	if err != nil {
		return ImportStats{}, err
	}
	var prefix [DataPrefixLen]byte
	copy(prefix[:], lower)

	var (
		buffered       []Entry
		prevKey        []byte
		hasPrev        bool
		keyCount       uint64
		totalBytes     int64
		sstPaths       []string
		sstWriter      *sstable.Writer
		sstFileBytes   int64
		sstFileIdx     int
		physKeyBuf     []byte
		writerOpts     sstable.WriterOptions
		writerOptsInit bool
		tmpDirCreated  bool
	)

	// Panic-safe and error-safe cleanup of any open writer and temp SST files.
	defer func() {
		if sstWriter != nil {
			_ = sstWriter.Close()
			sstWriter = nil
		}
		for _, p := range sstPaths {
			if rerr := db.fs.Remove(p); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				db.logger.Warn("pebblepool: failed removing temp ingest sst", "path", p, "err", rerr)
			}
		}
	}()

	openNextSST := func() error {
		if sstWriter != nil {
			w := sstWriter
			sstWriter = nil
			if err := w.Close(); err != nil {
				return fmt.Errorf("statestore/pebblepool: close ingest sst: %w", err)
			}
			sstFileBytes = 0
		}
		if !tmpDirCreated {
			if err := db.fs.MkdirAll(db.ingestTmpDir(), 0o755); err != nil {
				return fmt.Errorf("statestore/pebblepool: mkdir ingest-tmp: %w", err)
			}
			tmpDirCreated = true
		}
		if !writerOptsInit {
			writerOpts = db.opts.MakeWriterOptions(6, db.pebble.FormatMajorVersion().MaxTableFormat())
			writerOptsInit = true
		}
		name := fmt.Sprintf("import-%d-%d-%d.sst", partID, dstInc, sstFileIdx)
		sstFileIdx++
		path := db.fs.PathJoin(db.ingestTmpDir(), name)
		f, err := db.fs.Create(path, vfs.WriteCategoryUnspecified)
		if err != nil {
			return fmt.Errorf("statestore/pebblepool: create temp sst %s: %w", path, err)
		}
		sstPaths = append(sstPaths, path)
		sstWriter = sstable.NewWriter(objstorageprovider.NewFileWritable(f), writerOpts)
		return nil
	}

	writeToSST := func(lk, val []byte) error {
		if sstWriter == nil || sstFileBytes >= maxIngestSSTBytes {
			if err := openNextSST(); err != nil {
				return err
			}
		}
		physKeyBuf = EncodeDataKey(physKeyBuf[:0], prefix, lk)
		if err := sstWriter.Set(physKeyBuf, val); err != nil {
			return fmt.Errorf("statestore/pebblepool: write sst entry: %w", err)
		}
		sstFileBytes += int64(len(physKeyBuf) + len(val))
		return nil
	}

	if iter != nil {
		for iter.Next() {
			if err := ctx.Err(); err != nil {
				return ImportStats{}, err
			}
			k := iter.Key()
			v := iter.Value()
			if hasPrev && bytes.Compare(prevKey, k) >= 0 {
				return ImportStats{}, fmt.Errorf("%w: prev=%x cur=%x", ErrUnsortedKeys, prevKey, k)
			}
			prevKey = append(prevKey[:0], k...)
			hasPrev = true

			entryBytes := int64(len(k) + len(v))
			totalBytes += entryBytes
			keyCount++

			if sstWriter == nil && totalBytes <= db.tinyIngestMaxBytes {
				kCopy := make([]byte, len(k))
				copy(kCopy, k)
				vCopy := make([]byte, len(v))
				copy(vCopy, v)
				buffered = append(buffered, Entry{Key: kCopy, Value: vCopy})
				continue
			}

			// Crossed TinyIngestMaxBytes threshold: spill buffered entries to SST.
			if len(buffered) > 0 {
				for _, e := range buffered {
					if err := writeToSST(e.Key, e.Value); err != nil {
						return ImportStats{}, err
					}
				}
				buffered = nil
			}
			if err := writeToSST(k, v); err != nil {
				return ImportStats{}, err
			}
		}
		if err := iter.Err(); err != nil {
			return ImportStats{}, err
		}
	}

	outMeta := meta
	outMeta.Version = PartitionMetaVersion
	outMeta.Incarnation = dstInc

	// Fast path: tiny partition (<= TinyIngestMaxBytes, including empty 0-key).
	if len(sstPaths) == 0 {
		if err := ctx.Err(); err != nil {
			return ImportStats{}, err
		}
		b := db.pebble.NewBatch()
		defer func() { _ = b.Close() }()

		for _, e := range buffered {
			physKeyBuf = EncodeDataKey(physKeyBuf[:0], prefix, e.Key)
			if err := b.Set(physKeyBuf, e.Value, nil); err != nil {
				return ImportStats{}, err
			}
		}
		retiredOld, err := db.commitActivationBatch(b, groupID, partID, dstInc, outMeta, opts)
		if err != nil {
			return ImportStats{}, err
		}
		if !retiredOld {
			db.pendingReclaims.Add(-1)
		}
		// Activation is already committed in memory (and any replaced oldInc
		// handles are hidden); flush without honoring caller ctx cancellation
		// (still bounded by db.closed).
		if err := db.FlushContext(context.WithoutCancel(ctx)); err != nil {
			return ImportStats{}, err
		}
		return ImportStats{
			Incarnation:       dstInc,
			Keys:              keyCount,
			Bytes:             uint64(totalBytes),
			UsedBatchFastPath: true,
		}, nil
	}

	// SST ingest path: finish & sync final SST file, then ingest into Pebble.
	if sstWriter != nil {
		w := sstWriter
		sstWriter = nil
		if err := w.Close(); err != nil {
			return ImportStats{}, fmt.Errorf("statestore/pebblepool: close ingest sst: %w", err)
		}
	}

	ingestStats, err := db.pebble.IngestWithStats(ctx, sstPaths)
	if err != nil {
		return ImportStats{}, fmt.Errorf("statestore/pebblepool: ingest sst: %w", err)
	}

	if hook := db.onAfterIngestBeforeActivate; hook != nil {
		if err := hook(); err != nil {
			return ImportStats{}, err
		}
	}

	if err := ctx.Err(); err != nil {
		return ImportStats{}, err
	}

	b := db.pebble.NewBatch()
	defer func() { _ = b.Close() }()

	retiredOld, err := db.commitActivationBatch(b, groupID, partID, dstInc, outMeta, opts)
	if err != nil {
		return ImportStats{}, err
	}
	if !retiredOld {
		db.pendingReclaims.Add(-1)
	}
	if err := db.FlushContext(context.WithoutCancel(ctx)); err != nil {
		return ImportStats{}, err
	}

	return ImportStats{
		Incarnation:              dstInc,
		Keys:                     keyCount,
		Bytes:                    uint64(totalBytes),
		UsedBatchFastPath:        false,
		SSTFiles:                 len(sstPaths),
		IngestBytes:              ingestStats.Bytes,
		MemtableOverlappingFiles: ingestStats.MemtableOverlappingFiles,
		ApproxIngestedIntoL0:     ingestStats.ApproxIngestedIntoL0Bytes,
	}, nil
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

	var transitioned []*PartitionHandle
	if retiredOld {
		transitioned = d.hideRegisteredHandlesLocked(partID, oldInc)
	}
	applied := false
	defer func() {
		if !applied {
			restoreHiddenHandlesLocked(transitioned)
		}
	}()

	if _, err := d.applyBatch(b); err != nil {
		return false, err
	}
	applied = true
	return retiredOld, nil
}
