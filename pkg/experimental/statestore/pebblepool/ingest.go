package pebblepool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"

	"github.com/cockroachdb/pebble/v2/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
)

// DefaultMaxIngestSSTBytes is the default target uncompressed byte threshold
// (64 MiB) for rotating external SST files during PartitionHandle.IngestSortedSST.
const DefaultMaxIngestSSTBytes int64 = maxIngestSSTBytes

// KeyRange represents a half-open logical key range [Start, End).
// A nil End denotes an unbounded upper bound through the end of the partition.
// An empty range (End != nil && bytes.Compare(Start, End) >= 0) matches no keys.
type KeyRange struct {
	Start []byte
	End   []byte
}

// IngestOptions configures PartitionHandle.IngestSortedSST and
// MemPartitionHandle.IngestSortedSST.
//
// All PostBuild* callbacks execute while holding both PartitionHandle.applyMu
// (exclusive) and DB.incMu (read lock). Callbacks must only inspect in-memory
// caller state and must not call PartitionHandle.Apply, ApplyControlMeta,
// Close, HideAndScheduleReclaim, DB.OpenPartition, DB.CreatePartition,
// DB.OpenOrCreatePartition, or ImportPartition.
type IngestOptions struct {
	// MaxSSTBytes sets the target uncompressed key+value byte threshold for
	// rotating to a new external SST file. Zero defaults to
	// DefaultMaxIngestSSTBytes (64 MiB).
	MaxSSTBytes int64

	// PostBuildExcludeKeys, if non-nil, returns logical keys mutated (overwritten,
	// deleted, or deleted and re-inserted) since the SST build snapshot. Matching
	// keys are filtered out of overlapping SST files before Pebble ingestion so
	// the ingested SST's higher sequence number never resurrects a deleted key or
	// overwrites a newer Apply(Set) value. Keys returned here are never deleted
	// from the DB.
	PostBuildExcludeKeys func() [][]byte

	// PostBuildExcludeRanges, if non-nil, returns half-open logical key ranges
	// [Start, End) deleted (for example via Apply(DeleteRange)) since the SST
	// build snapshot. Any SST key falling inside a returned range is filtered out
	// prior to Pebble ingestion so range-deleted keys never resurrect.
	PostBuildExcludeRanges func() []KeyRange

	// PostBuildDeletes, if non-nil, returns logical keys deleted since the SST
	// build snapshot. Returned keys are unioned into the SST exclusion filter and,
	// when ApplyPostBuildDeletesToDB is true, are also point-deleted in the DB.
	// When ApplyPostBuildDeletesToDB is true, callers must not include keys that
	// were subsequently overwritten or re-inserted (pass those via
	// PostBuildExcludeKeys instead).
	PostBuildDeletes func() [][]byte

	// ApplyPostBuildDeletesToDB, when true alongside PostBuildDeletes, also
	// applies a Pebble point-delete batch for the keys returned by
	// PostBuildDeletes (not PostBuildExcludeKeys) after ingesting the filtered
	// SSTs. Leave false (default) when concurrent deletes were already committed
	// via PartitionHandle.Apply. Set true only when deletes were buffered outside
	// Pebble and may need to remove versions in older SSTs.
	ApplyPostBuildDeletesToDB bool
}

// IngestStats summarizes the work, delete-resurrection filtering, and LSM
// pressure observed during an active-partition IngestSortedSST call.
type IngestStats struct {
	// Committed reports that the entries are in the DB.  it is set as soon as
	// they are, so a call that fails later returns it together with the error.
	// with an error and no Committed, the DB contains none of the entries.
	// Pebble exits the process when it cannot tell if a MANIFEST write reached
	// the disk.
	Committed                 bool
	SSTCount                  int
	KeyCount                  uint64
	BytesWritten              uint64
	FilteredDeletes           uint64
	MemtableOverlaps          int
	MemtableFlushes           uint64
	ApproxIngestedIntoL0Bytes uint64
	L0Sublevels               int32
	CompactionDebtBytes       uint64
	WriteStallsDelta          uint64
}

type builtIngestSST struct {
	path       string
	minLogical []byte
	maxLogical []byte
	keys       uint64
}

// IngestSortedSST builds one or more sorted external SST files off-lock from
// iter and atomically ingests them into this active partition incarnation.
//
// Resurrection and stale-overwrite defense: while holding applyMu right before
// Pebble ingestion, opts.PostBuildExcludeKeys, opts.PostBuildExcludeRanges, and
// opts.PostBuildDeletes (if provided) are queried and any overlapping built SST
// is rewritten to exclude matching keys before calling Pebble's IngestWithStats.
// Concurrent lock-free readers therefore never observe a resurrected key or a
// stale overwrite regression.
//
// All temporary SST files are cleaned up on success, error, or panic.
func (h *PartitionHandle) IngestSortedSST(
	ctx context.Context,
	iter EntryIterator,
	opts IngestOptions,
) (IngestStats, error) {
	if h == nil {
		return IngestStats{}, fmt.Errorf("%w: nil partition handle", ErrInvalidArg)
	}
	if iter == nil {
		return IngestStats{}, fmt.Errorf("%w: nil entry iterator", ErrInvalidArg)
	}
	if opts.MaxSSTBytes < 0 {
		return IngestStats{}, fmt.Errorf("%w: MaxSSTBytes must be >= 0", ErrInvalidArg)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return IngestStats{}, err
	}

	maxSSTBytes := opts.MaxSSTBytes
	if maxSSTBytes == 0 {
		maxSSTBytes = DefaultMaxIngestSSTBytes
	}

	// Step 0: Check handle liveness and pin (partID, inc) + DB op atomically so
	// Close and RunReclaimOnce cannot tear down the DB or incarnation while we
	// build and ingest external SST files.
	h.shared.stateMu.RLock()
	if h.closed {
		h.shared.stateMu.RUnlock()
		return IngestStats{}, ErrPartitionClosed
	}
	if h.shared.hidden || h.shared.meta.State == StateDeleted {
		h.shared.stateMu.RUnlock()
		return IngestStats{}, ErrPartitionDeleted
	}
	if h.shared.meta.State == StateFrozen {
		h.shared.stateMu.RUnlock()
		return IngestStats{}, ErrPartitionFrozen
	}
	if err := h.db.acquireOp(); err != nil {
		h.shared.stateMu.RUnlock()
		return IngestStats{}, err
	}
	pin := h.shared.incPin
	pin.Add(1)
	capturedInc := h.shared.incarnation
	prefix := h.shared.prefix
	createdWriteSeq := h.shared.createdWriteSeq
	h.shared.stateMu.RUnlock()

	defer func() {
		pin.Add(-1)
		h.db.releaseOp()
	}()

	// Track every temp SST file created so error/panic/success paths never leak files.
	// Keep temp file removal and sstWriter.Close in separate defers (LIFO order)
	// so a panic inside Close() still unlinks every temp file.
	var (
		tempFiles []string
		sstWriter *sstable.Writer
	)
	defer func() {
		h.db.removeTempFiles(tempFiles)
	}()
	defer func() {
		if sstWriter != nil {
			_ = sstWriter.Close()
			sstWriter = nil
		}
	}()

	// Step 1: Build sorted external SST file(s) off-lock.
	opSeq := h.db.ingestSeq.Add(1)
	writerOpts := h.db.opts.MakeWriterOptions(6, h.db.pebble.FormatMajorVersion().MaxTableFormat())

	var (
		built       []builtIngestSST
		curSST      builtIngestSST
		sstFileSize int64
		sstFileIdx  int
		tmpCreated  bool
		hasPrev     bool
		lastKey     []byte
		physKeyBuf  []byte
		totalKeys   uint64
		iterSteps   uint64
	)

	openNextSST := func() error {
		if sstWriter != nil {
			w := sstWriter
			sstWriter = nil
			if err := w.Close(); err != nil {
				return fmt.Errorf("statestore/pebblepool: close active ingest sst: %w", err)
			}
			curSST.maxLogical = slices.Clone(lastKey)
			built = append(built, curSST)
			curSST = builtIngestSST{}
			sstFileSize = 0
		}
		if !tmpCreated {
			if err := h.db.fs.MkdirAll(h.db.ingestTmpDir(), 0o755); err != nil {
				return fmt.Errorf("statestore/pebblepool: mkdir ingest-tmp: %w", err)
			}
			tmpCreated = true
		}
		name := fmt.Sprintf("active-ingest-%d-%d-%d-%d.sst", h.partID, capturedInc, opSeq, sstFileIdx)
		sstFileIdx++
		path := h.db.fs.PathJoin(h.db.ingestTmpDir(), name)
		f, err := h.db.fs.Create(path, vfs.WriteCategoryUnspecified)
		if err != nil {
			return fmt.Errorf("statestore/pebblepool: create temp sst %s: %w", path, err)
		}
		tempFiles = append(tempFiles, path)
		sstWriter = sstable.NewWriter(objstorageprovider.NewFileWritable(f), writerOpts)
		curSST = builtIngestSST{path: path}
		return nil
	}

	for iter.Next() {
		if iterSteps&63 == 0 {
			if err := ctx.Err(); err != nil {
				return IngestStats{}, err
			}
		}
		iterSteps++

		lk := iter.Key()
		if len(lk) == 0 {
			return IngestStats{}, fmt.Errorf("%w: empty logical key", ErrInvalidArg)
		}
		if hasPrev && bytes.Compare(lastKey, lk) >= 0 {
			return IngestStats{}, fmt.Errorf("%w (%w): prev=%x cur=%x", ErrOutOfOrderKey, ErrInvalidArg, lastKey, lk)
		}

		val := iter.Value()
		if sstWriter == nil || sstFileSize >= maxSSTBytes {
			if err := openNextSST(); err != nil {
				return IngestStats{}, err
			}
			curSST.minLogical = slices.Clone(lk)
		}

		physKeyBuf = EncodeDataKey(physKeyBuf[:0], prefix, lk)
		if err := sstWriter.Set(physKeyBuf, val); err != nil {
			return IngestStats{}, fmt.Errorf("statestore/pebblepool: write active ingest sst: %w", err)
		}
		sstFileSize += int64(len(physKeyBuf) + len(val))
		curSST.keys++
		totalKeys++
		lastKey = append(lastKey[:0], lk...)
		hasPrev = true
	}
	if err := iter.Err(); err != nil {
		return IngestStats{}, err
	}
	if err := ctx.Err(); err != nil {
		return IngestStats{}, err
	}

	if totalKeys == 0 {
		// Empty iterator is a clean no-op after verifying handle liveness.
		return IngestStats{}, nil
	}

	if sstWriter != nil {
		w := sstWriter
		sstWriter = nil
		if err := w.Close(); err != nil {
			return IngestStats{}, fmt.Errorf("statestore/pebblepool: close active ingest sst: %w", err)
		}
		curSST.maxLogical = slices.Clone(lastKey)
		built = append(built, curSST)
	}

	// Capture baseline health and flush counters before any pre-ingest flush,
	// applyMu acquisition, and Pebble ingestion.
	beforeHealth := h.db.HealthStats()
	beforeFlushes := h.db.pebble.Metrics().Flush.Count

	// Step 1.5 (P0-1 crash safety): Ensure the batch that created this partition
	// ([0x04] = inc + [0x01][groupID][partID]) is 100% durable on disk BEFORE
	// any non-overlapping [0x03][partID][inc] SST links into L6 MANIFEST.
	// Performed off applyMu/incMu/stateMu to preserve the strict lock DAG.
	if createdWriteSeq > 0 && h.db.flushedSeq.Load() < createdWriteSeq {
		if err := h.db.FlushContext(ctx); err != nil {
			return IngestStats{}, err
		}
	}

	// Step 2 & 3: Under applyMu -> incMu.RLock -> stateMu.RLock (matching DB lock DAG),
	// re-verify partition liveness/state/incarnation, filter any post-build exclusions
	// out of overlapping SST files before ingestion, ingest into Pebble, and then
	// optionally apply DB point deletes for PostBuildDeletes.
	var (
		filteredDeletes    uint64
		keptKeys           uint64
		finalPaths         []string
		ingestBytes        uint64
		memOverlaps        int
		approxL0Bytes      uint64
		appliedDeleteBatch bool
		committed          bool
	)

	buildStats := func() IngestStats {
		afterHealth := h.db.HealthStats()
		afterCompaction := h.db.CompactionStats()
		afterFlushes := h.db.pebble.Metrics().Flush.Count

		var flushesDelta uint64
		if afterFlushes > beforeFlushes {
			flushesDelta = uint64(afterFlushes - beforeFlushes)
		}
		var stallsDelta uint64
		if afterHealth.WriteStallCount > beforeHealth.WriteStallCount {
			stallsDelta = afterHealth.WriteStallCount - beforeHealth.WriteStallCount
		}
		return IngestStats{
			Committed:                 committed,
			SSTCount:                  len(finalPaths),
			KeyCount:                  keptKeys,
			BytesWritten:              ingestBytes,
			FilteredDeletes:           filteredDeletes,
			MemtableOverlaps:          memOverlaps,
			MemtableFlushes:           flushesDelta,
			ApproxIngestedIntoL0Bytes: approxL0Bytes,
			L0Sublevels:               afterCompaction.L0Sublevels,
			CompactionDebtBytes:       afterCompaction.EstimatedDebtBytes,
			WriteStallsDelta:          stallsDelta,
		}
	}

	if err := func() error {
		h.shared.applyMu.Lock()
		defer h.shared.applyMu.Unlock()

		h.db.incMu.RLock()
		defer h.db.incMu.RUnlock()

		h.shared.stateMu.RLock()
		if h.closed {
			h.shared.stateMu.RUnlock()
			return ErrPartitionClosed
		}
		if h.shared.hidden || h.shared.meta.State == StateDeleted {
			h.shared.stateMu.RUnlock()
			return ErrPartitionDeleted
		}
		if h.shared.meta.State == StateFrozen {
			h.shared.stateMu.RUnlock()
			return ErrPartitionFrozen
		}
		if h.shared.incarnation != capturedInc {
			gotInc := h.shared.incarnation
			h.shared.stateMu.RUnlock()
			return fmt.Errorf("%w: captured inc=%d current inc=%d", ErrIncarnationMismatch, capturedInc, gotInc)
		}
		h.shared.stateMu.RUnlock()

		if err := ctx.Err(); err != nil {
			return err
		}

		var (
			sortedDBDeletes [][]byte
			sortedExcludes  [][]byte
			mergedRanges    []KeyRange
		)
		if opts.PostBuildDeletes != nil {
			sortedDBDeletes = sortAndDedupKeys(opts.PostBuildDeletes())
		}
		if opts.PostBuildExcludeKeys != nil {
			sortedExcludes = mergeSortedUniqueKeys(sortAndDedupKeys(opts.PostBuildExcludeKeys()), sortedDBDeletes)
		} else {
			sortedExcludes = sortedDBDeletes
		}
		if opts.PostBuildExcludeRanges != nil {
			mergedRanges = normalizeKeyRanges(opts.PostBuildExcludeRanges())
		}

		finalPaths = make([]string, 0, len(built))
		if len(sortedExcludes) == 0 && len(mergedRanges) == 0 {
			for _, sst := range built {
				finalPaths = append(finalPaths, sst.path)
				keptKeys += sst.keys
			}
		} else {
			filtIdx := 0
			for _, sst := range built {
				overlapsPoint := hasKeyInRange(sortedExcludes, sst.minLogical, sst.maxLogical)
				overlapsRange := hasRangeOverlapWithSST(mergedRanges, sst.minLogical, sst.maxLogical)
				if !overlapsPoint && !overlapsRange {
					finalPaths = append(finalPaths, sst.path)
					keptKeys += sst.keys
					continue
				}
				filtName := fmt.Sprintf("active-ingest-%d-%d-%d-filt-%d.sst", h.partID, capturedInc, opSeq, filtIdx)
				filtIdx++
				filtPath := h.db.fs.PathJoin(h.db.ingestTmpDir(), filtName)
				tempFiles = append(tempFiles, filtPath)

				kept, filtered, ferr := h.db.filterSSTFile(ctx, sst.path, filtPath, sortedExcludes, mergedRanges, writerOpts)
				if ferr != nil {
					return ferr
				}
				filteredDeletes += filtered
				keptKeys += kept
				if kept > 0 {
					finalPaths = append(finalPaths, filtPath)
				}
			}
		}

		// Pre-stage any ApplyPostBuildDeletesToDB point-delete batch before
		// mutating Pebble so encoding errors cannot occur after IngestWithStats.
		var hasDeleteBatch bool
		if opts.ApplyPostBuildDeletesToDB && len(sortedDBDeletes) > 0 {
			b := h.batch
			b.Reset()
			defer b.Reset()
			var pkBuf []byte
			for _, lk := range sortedDBDeletes {
				pkBuf = EncodeDataKey(pkBuf[:0], prefix, lk)
				if err := b.Delete(pkBuf, nil); err != nil {
					return err
				}
			}
			hasDeleteBatch = b.Count() > 0
		}

		// Check ctx.Err() before mutating Pebble so canceled calls leave DB state untouched.
		if err := ctx.Err(); err != nil {
			return err
		}

		// Ingest filtered SSTs first; because sortedDBDeletes are already excluded
		// from finalPaths, applying the DB point-delete batch afterwards has zero
		// resurrection window and avoids leaving partial deletes if IngestWithStats fails.
		if len(finalPaths) > 0 {
			opStats, err := h.db.pebble.IngestWithStats(ctx, finalPaths)
			if err != nil {
				return fmt.Errorf("statestore/pebblepool: ingest active sst: %w", err)
			}
			// Advance writeSeq only when Pebble queued a flushable ingest due to
			// memtable overlap (non-overlapping ingests sync the MANIFEST directly).
			if opStats.MemtableOverlappingFiles > 0 {
				h.db.writeSeq.Add(1)
			}

			ingestBytes = opStats.Bytes
			memOverlaps = opStats.MemtableOverlappingFiles
			approxL0Bytes = opStats.ApproxIngestedIntoL0Bytes
			committed = true
		}

		if hasDeleteBatch {
			if _, err := h.db.applyBatch(h.batch); err != nil {
				return err
			}
			appliedDeleteBatch = true
			committed = true
		} else if len(finalPaths) == 0 {
			committed = true
		}

		return nil
	}(); err != nil {
		if committed {
			return buildStats(), err
		}
		return IngestStats{}, err
	}

	// Step 4: If Pebble queued the ingestion as a flushable due to memtable
	// overlap (with DisableWAL enabled), or if ApplyPostBuildDeletesToDB wrote a
	// delete batch to the memtable, flush so the result is durable on disk
	// before returning. Performed outside applyMu and incMu.
	if memOverlaps > 0 || appliedDeleteBatch {
		if err := h.db.FlushContext(context.WithoutCancel(ctx)); err != nil {
			return buildStats(), err
		}
	}

	return buildStats(), nil
}

// filterSSTFile streams physical key/value entries from srcPath into a new SST
// at dstPath, omitting every entry whose logical key appears in sortedExcludes
// (sorted strictly ascending) or falls within any disjoint range in mergedRanges.
// If all keys are filtered out, dstPath is not created and keptKeys == 0 is returned.
func (d *DB) filterSSTFile(
	ctx context.Context,
	srcPath string,
	dstPath string,
	sortedExcludes [][]byte,
	mergedRanges []KeyRange,
	writerOpts sstable.WriterOptions,
) (keptKeys uint64, filtered uint64, err error) {
	f, err := d.fs.Open(srcPath)
	if err != nil {
		return 0, 0, fmt.Errorf("statestore/pebblepool: open sst for filter %s: %w", srcPath, err)
	}
	readable, err := objstorageprovider.NewFileReadable(f, d.fs, &objstorageprovider.ReadaheadConfig{}, srcPath)
	if err != nil {
		_ = f.Close()
		return 0, 0, fmt.Errorf("statestore/pebblepool: open readable %s: %w", srcPath, err)
	}
	reader, err := sstable.NewReader(ctx, readable, d.opts.MakeReaderOptions())
	if err != nil {
		_ = readable.Close()
		return 0, 0, fmt.Errorf("statestore/pebblepool: open sst reader %s: %w", srcPath, err)
	}
	readerClosed := false
	closeReader := func() error {
		if readerClosed {
			return nil
		}
		readerClosed = true
		return reader.Close()
	}
	defer func() { _ = closeReader() }()

	it, err := reader.NewIter(sstable.NoTransforms, nil, nil, sstable.AssertNoBlobHandles)
	if err != nil {
		return 0, 0, fmt.Errorf("statestore/pebblepool: open sst iter %s: %w", srcPath, err)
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

	var (
		w      *sstable.Writer
		valBuf []byte
		delIdx int
		rngIdx int
		steps  uint64
	)
	defer func() {
		if w != nil {
			_ = w.Close()
		}
	}()

	for kv := it.First(); kv != nil; kv = it.Next() {
		if steps&63 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, 0, err
			}
		}
		steps++

		pk := kv.K.UserKey
		if len(pk) < DataPrefixLen {
			return 0, 0, fmt.Errorf("%w: short sst physical key length %d", ErrInvalidKey, len(pk))
		}
		lk := pk[DataPrefixLen:]
		for delIdx < len(sortedExcludes) && bytes.Compare(sortedExcludes[delIdx], lk) < 0 {
			delIdx++
		}
		for rngIdx < len(mergedRanges) && mergedRanges[rngIdx].End != nil && bytes.Compare(mergedRanges[rngIdx].End, lk) <= 0 {
			rngIdx++
		}
		excludedByPoint := delIdx < len(sortedExcludes) && bytes.Equal(sortedExcludes[delIdx], lk)
		excludedByRange := rngIdx < len(mergedRanges) && bytes.Compare(mergedRanges[rngIdx].Start, lk) <= 0
		if excludedByPoint || excludedByRange {
			filtered++
			continue
		}

		val, callerOwned, verr := kv.Value(valBuf[:0])
		if verr != nil {
			return 0, 0, fmt.Errorf("statestore/pebblepool: read sst value: %w", verr)
		}
		if callerOwned {
			valBuf = val
		}
		if w == nil {
			outFile, cerr := d.fs.Create(dstPath, vfs.WriteCategoryUnspecified)
			if cerr != nil {
				return 0, 0, fmt.Errorf("statestore/pebblepool: create filtered sst %s: %w", dstPath, cerr)
			}
			w = sstable.NewWriter(objstorageprovider.NewFileWritable(outFile), writerOpts)
		}
		if err := w.Set(pk, val); err != nil {
			return 0, 0, fmt.Errorf("statestore/pebblepool: write filtered sst: %w", err)
		}
		keptKeys++
	}
	if err := it.Error(); err != nil {
		return 0, 0, fmt.Errorf("statestore/pebblepool: iterate sst %s: %w", srcPath, err)
	}
	if err := closeIter(); err != nil {
		return 0, 0, fmt.Errorf("statestore/pebblepool: close sst iter %s: %w", srcPath, err)
	}
	if err := closeReader(); err != nil {
		return 0, 0, fmt.Errorf("statestore/pebblepool: close sst reader %s: %w", srcPath, err)
	}
	if w != nil {
		cw := w
		w = nil
		if err := cw.Close(); err != nil {
			return 0, 0, fmt.Errorf("statestore/pebblepool: close filtered sst %s: %w", dstPath, err)
		}
	}
	return keptKeys, filtered, nil
}

func (d *DB) removeTempFiles(paths []string) {
	for _, p := range paths {
		if rerr := d.fs.Remove(p); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			d.logger.Warn("pebblepool: failed removing temp active-ingest sst", "path", p, "err", rerr)
		}
	}
}

func sortAndDedupKeys(keys [][]byte) [][]byte {
	if len(keys) == 0 {
		return nil
	}
	out := make([][]byte, 0, len(keys))
	for _, k := range keys {
		if len(k) > 0 {
			out = append(out, k)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, bytes.Compare)
	dst := 1
	for i := 1; i < len(out); i++ {
		if !bytes.Equal(out[i], out[dst-1]) {
			out[dst] = out[i]
			dst++
		}
	}
	return out[:dst]
}

// mergeSortedUniqueKeys merges two strictly ascending deduplicated key slices
// into one strictly ascending deduplicated slice.
func mergeSortedUniqueKeys(a, b [][]byte) [][]byte {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := make([][]byte, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		cmp := bytes.Compare(a[i], b[j])
		switch {
		case cmp < 0:
			out = append(out, a[i])
			i++
		case cmp > 0:
			out = append(out, b[j])
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	out = append(out, a[i:]...)
	out = append(out, b[j:]...)
	return out
}

// normalizeKeyRanges drops empty ranges, sorts by Start ascending, and coalesces
// overlapping or adjacent half-open ranges [Start, End) into disjoint intervals.
func normalizeKeyRanges(ranges []KeyRange) []KeyRange {
	if len(ranges) == 0 {
		return nil
	}
	valid := make([]KeyRange, 0, len(ranges))
	for _, r := range ranges {
		if r.End != nil && bytes.Compare(r.Start, r.End) >= 0 {
			continue
		}
		valid = append(valid, r)
	}
	if len(valid) == 0 {
		return nil
	}
	slices.SortFunc(valid, func(a, b KeyRange) int {
		return bytes.Compare(a.Start, b.Start)
	})
	merged := valid[:1]
	for _, r := range valid[1:] {
		last := &merged[len(merged)-1]
		if last.End == nil {
			// Unbounded upper range already covers all subsequent starts.
			continue
		}
		if bytes.Compare(r.Start, last.End) <= 0 {
			if r.End == nil || bytes.Compare(r.End, last.End) > 0 {
				last.End = r.End
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

// hasKeyInRange reports whether sortedKeys contains at least one key k with
// minKey <= k <= maxKey.
func hasKeyInRange(sortedKeys [][]byte, minKey, maxKey []byte) bool {
	if len(sortedKeys) == 0 {
		return false
	}
	idx := sort.Search(len(sortedKeys), func(i int) bool {
		return bytes.Compare(sortedKeys[i], minKey) >= 0
	})
	return idx < len(sortedKeys) && bytes.Compare(sortedKeys[idx], maxKey) <= 0
}

// hasRangeOverlapWithSST reports whether any disjoint half-open range [Start, End)
// in mergedRanges intersects the closed key range [minKey, maxKey].
func hasRangeOverlapWithSST(mergedRanges []KeyRange, minKey, maxKey []byte) bool {
	if len(mergedRanges) == 0 {
		return false
	}
	idx := sort.Search(len(mergedRanges), func(i int) bool {
		return mergedRanges[i].End == nil || bytes.Compare(mergedRanges[i].End, minKey) > 0
	})
	return idx < len(mergedRanges) && bytes.Compare(mergedRanges[idx].Start, maxKey) <= 0
}
