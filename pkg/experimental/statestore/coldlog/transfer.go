package coldlog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// MovePin holds movePins on a set of durable sealed segments during live
// partition move streaming. Release is idempotent and panic-safe.
type MovePin struct {
	store    *Store
	segs     []*segmentEntry
	manifest []MoveSegmentManifest
	released atomic.Bool
}

// Manifest returns a copy of the pinned segments' transfer manifest.
func (p *MovePin) Manifest() []MoveSegmentManifest {
	if p == nil {
		return nil
	}
	out := make([]MoveSegmentManifest, len(p.manifest))
	copy(out, p.manifest)
	return out
}

// Release decrements movePins on all pinned segments and triggers physical
// deletion for any segment that became eligible and now has zero pins.
func (p *MovePin) Release() {
	if p == nil || p.released.Swap(true) {
		return
	}
	var toDelete []*segmentEntry
	p.store.metaMu.Lock()
	for _, seg := range p.segs {
		assertInvariant(seg.movePins > 0, "movePins underflow")
		seg.movePins--
		if p.store.canScheduleDeleteMetaLocked(seg) {
			seg.deleting = true
			delete(p.store.eligibleSegs, seg.segID)
			p.store.deleteWG.Add(1)
			toDelete = append(toDelete, seg)
		}
	}
	p.store.metaMu.Unlock()

	_, _ = p.store.executePhysicalDeleteBatch(toDelete)
}

// BeginMovePin pins the requested durable sealed segments for live transfer.
// If any requested segment is missing or unsealed, no pins are retained.
func (s *Store) BeginMovePin(segIDs []uint64) (*MovePin, error) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	if s.haltedErr != nil {
		return nil, s.haltedErr
	}
	if s.installing {
		return nil, ErrInstallInProgress
	}

	seen := make(map[uint64]struct{}, len(segIDs))
	segs := make([]*segmentEntry, 0, len(segIDs))
	for _, id := range segIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		seg, ok := s.segments[id]
		if !ok || seg.deleting || seg.deleted {
			return nil, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, id)
		}
		if !seg.sealed {
			return nil, fmt.Errorf("%w: segment %d", ErrSegmentNotSealed, id)
		}
		segs = append(segs, seg)
	}

	manifest := make([]MoveSegmentManifest, 0, len(segs))
	for _, seg := range segs {
		seg.movePins++
		manifest = append(manifest, MoveSegmentManifest{
			SegmentID:      seg.segID,
			FileSize:       seg.fileSize,
			FullFileCRC32C: seg.fullFileCRC32C,
			StreamKind:     seg.streamKind,
			MinWALSeq:      seg.minWALSeq,
			MaxWALSeq:      seg.maxWALSeq,
			RecordCount:    seg.recordCount,
		})
	}
	sort.Slice(manifest, func(i, j int) bool { return manifest[i].SegmentID < manifest[j].SegmentID })
	return &MovePin{store: s, segs: segs, manifest: manifest}, nil
}

// PinAllDurableForMove pins all currently sealed durable segments for live move transfer.
func (s *Store) PinAllDurableForMove() (*MovePin, error) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	if s.haltedErr != nil {
		return nil, s.haltedErr
	}
	if s.installing {
		return nil, ErrInstallInProgress
	}
	segs := make([]*segmentEntry, 0, len(s.segments))
	manifest := make([]MoveSegmentManifest, 0, len(s.segments))
	for _, seg := range s.segments {
		if !seg.sealed || seg.deleting || seg.deleted {
			continue
		}
		seg.movePins++
		segs = append(segs, seg)
		manifest = append(manifest, MoveSegmentManifest{
			SegmentID:      seg.segID,
			FileSize:       seg.fileSize,
			FullFileCRC32C: seg.fullFileCRC32C,
			StreamKind:     seg.streamKind,
			MinWALSeq:      seg.minWALSeq,
			MaxWALSeq:      seg.maxWALSeq,
			RecordCount:    seg.recordCount,
		})
	}
	sort.Slice(manifest, func(i, j int) bool { return manifest[i].SegmentID < manifest[j].SegmentID })
	return &MovePin{store: s, segs: segs, manifest: manifest}, nil
}

// ReadSegmentChunk reads up to maxBytes of raw bytes from sealed segment segID
// starting at offset using 4 KiB-aligned I/O and AdviseDontNeed.
func (s *Store) ReadSegmentChunk(segID uint64, offset int64, maxBytes int) ([]byte, bool, error) {
	return s.ReadSegmentChunkContext(context.Background(), segID, offset, maxBytes)
}

// ReadSegmentChunkContext reads up to maxBytes of raw bytes from sealed segment
// segID starting at offset using 4 KiB-aligned I/O, respecting ctx and clamping
// the read span to ReadBufferPool's maximum single-lease size when configured.
func (s *Store) ReadSegmentChunkContext(ctx context.Context, segID uint64, offset int64, maxBytes int) ([]byte, bool, error) {
	if offset < 0 || maxBytes <= 0 {
		return nil, false, ErrOffsetOutOfRange
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return nil, false, ErrClosed
	}
	if s.haltedErr != nil {
		err := s.haltedErr
		s.metaMu.Unlock()
		return nil, false, err
	}
	if s.installing {
		s.metaMu.Unlock()
		return nil, false, ErrInstallInProgress
	}
	seg, ok := s.segments[segID]
	if !ok || seg.deleting || seg.deleted {
		s.metaMu.Unlock()
		return nil, false, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
	}
	if !seg.sealed {
		s.metaMu.Unlock()
		return nil, false, fmt.Errorf("%w: segment %d", ErrSegmentNotSealed, segID)
	}
	fileSize := int64(seg.fileSize)
	segName := seg.name
	gen := s.installGen
	seg.readPins++
	s.metaMu.Unlock()

	defer s.releaseReadPinEntry(seg)

	if offset > fileSize {
		return nil, false, ErrOffsetOutOfRange
	}
	if offset == fileSize {
		return nil, true, nil
	}
	toRead := int64(maxBytes)
	if toRead > fileSize-offset {
		toRead = fileSize - offset
	}
	if s.readPool != nil {
		alignedOff := alignDownInt64(offset, PageSize)
		maxEnd := alignedOff + s.readPool.maxLeaseBytes()
		if maxAllowed := maxEnd - offset; maxAllowed > 0 && toRead > maxAllowed {
			toRead = maxAllowed
		}
	}

	data, err := s.readDiskRange(ctx, s.cfg.TransferReads, 0, segName, offset, int(toRead), true, gen)
	if err != nil {
		if !isNonFatalReadErr(err) {
			s.latchHalt(err)
		}
		return nil, false, err
	}
	eof := offset+int64(len(data)) >= fileSize
	return data, eof, nil
}

// ImportSegmentWriter receives streaming chunks for a sealed segment into a
// temporary file using 4 KiB-aligned writes, verifies header + footer +
// FullFileCRC32C on Finalize, and atomically installs the segment.
type ImportSegmentWriter struct {
	store      *Store
	segID      uint64
	installGen uint64
	forInstall bool
	tempName   string
	finalName  string
	file       sys.File
	bufBaseOff int64
	buf        []byte
	writtenOff int64
	closed     bool
}

// NewImportSegmentWriter starts a fresh streaming segment import for segID.
func (s *Store) NewImportSegmentWriter(segID uint64) (*ImportSegmentWriter, error) {
	return s.openImportSegmentWriter(segID, false)
}

// ResumeImportSegmentWriter resumes a streaming segment import for segID from
// the last 4 KiB-aligned boundary present in seg-%06d.tmp (or 0 if absent).
func (s *Store) ResumeImportSegmentWriter(segID uint64) (*ImportSegmentWriter, error) {
	return s.openImportSegmentWriter(segID, true)
}

func (s *Store) openImportSegmentWriter(segID uint64, resume bool) (*ImportSegmentWriter, error) {
	if segID == 0 {
		return nil, fmt.Errorf("%w: segment id must be non-zero", ErrInvalidConfig)
	}

	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(true); err != nil {
		s.metaMu.Unlock()
		return nil, err
	}
	if s.needsInstallWipe {
		s.metaMu.Unlock()
		return nil, ErrNeedsCatchup
	}
	if s.committingInstall {
		s.metaMu.Unlock()
		return nil, ErrInstallInProgress
	}
	if _, dup := s.importingSegs[segID]; dup {
		s.metaMu.Unlock()
		return nil, fmt.Errorf("%w: segment %d import already active", ErrInvalidConfig, segID)
	}
	if existing, exists := s.segments[segID]; exists && !existing.deleted {
		s.metaMu.Unlock()
		return nil, fmt.Errorf("%w: segment %d already exists", ErrInvalidConfig, segID)
	}
	gen := s.installGen
	forInstall := s.installing
	s.importingSegs[segID] = struct{}{}
	s.ioWG.Add(1)
	s.metaMu.Unlock()

	releaseSlot := func() {
		s.metaMu.Lock()
		if s.installGen == gen && s.installing == forInstall {
			delete(s.importingSegs, segID)
		}
		s.metaMu.Unlock()
	}

	tempName := segmentTempName(segID)
	finalName := segmentFileName(segID)

	f, startOff, err := func() (sys.File, int64, error) {
		defer s.ioWG.Done()
		if !resume {
			if rmErr := s.fs.Remove(tempName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return nil, 0, rmErr
			}
		}
		file, err := s.fs.Open(tempName)
		if err != nil {
			return nil, 0, err
		}
		var off int64
		if resume {
			sz, szErr := file.Size()
			if szErr != nil {
				_ = file.Close()
				return nil, 0, szErr
			}
			off = alignDownInt64(sz, PageSize)
			if sz != off {
				if trErr := s.ioPool.Truncate(file, off); trErr != nil {
					_ = file.Close()
					return nil, 0, trErr
				}
			}
		}
		return file, off, nil
	}()
	if err != nil {
		releaseSlot()
		return nil, err
	}

	return &ImportSegmentWriter{
		store:      s,
		segID:      segID,
		installGen: gen,
		forInstall: forInstall,
		tempName:   tempName,
		finalName:  finalName,
		file:       f,
		bufBaseOff: startOff,
		writtenOff: startOff,
	}, nil
}

// Offset returns the exact logical byte offset received so far.
func (w *ImportSegmentWriter) Offset() int64 {
	return w.writtenOff
}

func (w *ImportSegmentWriter) beginIO() error {
	w.store.metaMu.Lock()
	if w.store.closed {
		w.store.metaMu.Unlock()
		return ErrClosed
	}
	if w.store.haltedErr != nil {
		err := w.store.haltedErr
		w.store.metaMu.Unlock()
		return err
	}
	if w.store.installGen != w.installGen || w.store.installing != w.forInstall {
		w.store.metaMu.Unlock()
		return ErrInstallInProgress
	}
	w.store.ioWG.Add(1)
	w.store.metaMu.Unlock()
	return nil
}

// WriteChunk appends data at offset. Overlapping prefixes already received are
// handled idempotently; gaps beyond the current offset return ErrOffsetOutOfRange.
func (w *ImportSegmentWriter) WriteChunk(offset int64, data []byte) error {
	if w.closed {
		return ErrClosed
	}
	if offset < 0 {
		return ErrOffsetOutOfRange
	}
	if err := w.beginIO(); err != nil {
		return err
	}
	defer w.store.ioWG.Done()

	if len(data) == 0 {
		return nil
	}
	if offset > w.writtenOff {
		return fmt.Errorf("%w: chunk offset %d exceeds current offset %d", ErrOffsetOutOfRange, offset, w.writtenOff)
	}
	if int64(len(data)) <= w.writtenOff-offset {
		// Duplicate chunk already received.
		return nil
	}
	if offset < w.writtenOff {
		skip := w.writtenOff - offset
		data = data[skip:]
	}

	oldLen := len(w.buf)
	w.buf = append(w.buf, data...)

	fullBytes := len(w.buf) &^ (PageSize - 1)
	if fullBytes > 0 {
		if err := w.store.pwriteAligned(w.file, w.buf[:fullBytes], w.bufBaseOff); err != nil {
			// Roll back uncommitted buffer bytes and truncate away any partial
			// pages written to the temp file so live retry or resume sees a
			// clean aligned prefix at w.bufBaseOff.
			w.buf = w.buf[:oldLen]
			if trErr := w.store.ioPool.Truncate(w.file, w.bufBaseOff); trErr != nil {
				return w.store.latchHalt(trErr)
			}
			if isNoSpaceErr(err) {
				return wrapNoSpace(err)
			}
			return w.store.latchHalt(err)
		}
		rem := len(w.buf) - fullBytes
		copy(w.buf[:rem], w.buf[fullBytes:])
		w.buf = w.buf[:rem]
		w.bufBaseOff += int64(fullBytes)
	}
	w.writtenOff += int64(len(data))
	return nil
}

// Sync flushes full 4 KiB pages already written to the temp file with Fdatasync
// so a later ResumeImportSegmentWriter can resume from the durable aligned offset.
func (w *ImportSegmentWriter) Sync() error {
	if w.closed {
		return ErrClosed
	}
	if err := w.beginIO(); err != nil {
		return err
	}
	defer w.store.ioWG.Done()
	if err := w.store.ioPool.Fdatasync(w.file); err != nil {
		return w.store.latchHalt(err)
	}
	return nil
}

// Finalize verifies the complete imported segment's header, footer, and
// FullFileCRC32C, fsyncs the temp file, renames it to seg-%06d.dat, calls
// SyncDir, and registers the segment as sealed and durable.
func (w *ImportSegmentWriter) Finalize() (SegmentInfo, error) {
	if w.closed {
		return SegmentInfo{}, ErrClosed
	}

	w.store.writeMu.Lock()
	defer w.store.writeMu.Unlock()

	failAndClean := func(err error) (SegmentInfo, error) {
		_ = w.Abort()
		return SegmentInfo{}, err
	}

	w.store.metaMu.Lock()
	if w.store.closed {
		w.store.metaMu.Unlock()
		return failAndClean(ErrClosed)
	}
	if w.store.haltedErr != nil {
		err := w.store.haltedErr
		w.store.metaMu.Unlock()
		return failAndClean(err)
	}
	if w.store.installGen != w.installGen || w.store.installing != w.forInstall {
		w.store.metaMu.Unlock()
		return failAndClean(ErrInstallInProgress)
	}
	if existing, exists := w.store.segments[w.segID]; exists && !existing.deleted {
		w.store.metaMu.Unlock()
		return failAndClean(fmt.Errorf("%w: segment %d already exists", ErrInvalidConfig, w.segID))
	}
	w.store.metaMu.Unlock()

	if len(w.buf) != 0 || w.writtenOff < HeaderSize+FooterSize || w.writtenOff%PageSize != 0 {
		return failAndClean(fmt.Errorf("%w: invalid imported segment size %d", ErrCorruptSegment, w.writtenOff))
	}

	// Verify the temp file's actual size matches w.writtenOff strictly before
	// verifying or renaming so an oversized temp file can never be installed.
	sz, err := w.file.Size()
	if err != nil {
		if !isNonFatalReadErr(err) {
			err = w.store.latchHalt(err)
		}
		return failAndClean(err)
	}
	if sz != w.writtenOff {
		return failAndClean(fmt.Errorf("%w: imported temp file size %d != writtenOff %d", ErrCorruptSegment, sz, w.writtenOff))
	}

	// Read and verify header, footer, and FullFileCRC32C on the temp file.
	var hdrPage [HeaderSize]byte
	if n, err := w.store.preadAlignedFull(w.file, hdrPage[:], 0); err != nil && !errors.Is(err, io.EOF) {
		if !isNonFatalReadErr(err) {
			err = w.store.latchHalt(err)
		}
		return failAndClean(err)
	} else if n != HeaderSize {
		return failAndClean(fmt.Errorf("%w: short imported header", ErrCorruptSegment))
	}
	hdr, err := decodeHeaderPage(hdrPage[:])
	if err != nil {
		return failAndClean(err)
	}
	if hdr.SegmentID != w.segID {
		return failAndClean(fmt.Errorf("%w: imported header segment id %d != %d", ErrCorruptSegment, hdr.SegmentID, w.segID))
	}

	var ftrPage [FooterSize]byte
	footerOff := w.writtenOff - FooterSize
	if n, err := w.store.preadAlignedFull(w.file, ftrPage[:], footerOff); err != nil && !errors.Is(err, io.EOF) {
		if !isNonFatalReadErr(err) {
			err = w.store.latchHalt(err)
		}
		return failAndClean(err)
	} else if n != FooterSize {
		return failAndClean(fmt.Errorf("%w: short imported footer", ErrCorruptSegment))
	}
	ftr, err := w.store.verifySealedFile(w.file, w.segID, w.writtenOff, hdr, ftrPage[:])
	if err != nil {
		if !errors.Is(err, ErrCorruptSegment) && !isNonFatalReadErr(err) {
			err = w.store.latchHalt(err)
		}
		return failAndClean(err)
	}

	// For non-install live imports of normal segments, seal (or retire if empty)
	// any older active unsealed segment on the same StreamKind before installing
	// a higher segID. That guarantees a local normal segment on stream K never
	// seals after a higher-ID imported normal segment on stream K, keeping
	// recovery's O(numStreams) lastSealed footer sync exact. Oversized segments
	// track lastSealed independently via (StreamKind, oversized) and need not
	// disturb the active segment.
	if !w.forInstall && !isOversizedSingle(hdr.Flags) {
		if as := w.store.active[hdr.StreamKind]; as != nil && as.segID < w.segID {
			if as.recordCount > 0 {
				if _, err := w.store.sealActiveWriteLocked(as); err != nil {
					return failAndClean(err)
				}
			} else {
				delete(w.store.active, hdr.StreamKind)
				var emptySeg *segmentEntry
				w.store.metaMu.Lock()
				if seg := w.store.segments[as.segID]; seg != nil && !seg.deleting && !seg.deleted && seg.totalPins() == 0 {
					seg.deleting = true
					delete(w.store.unsealedSegs, seg.segID)
					w.store.deleteWG.Add(1)
					emptySeg = seg
				}
				w.store.metaMu.Unlock()
				if emptySeg != nil {
					if err := w.store.executePhysicalDelete(emptySeg); err != nil {
						return failAndClean(err)
					}
				}
			}
		}
	}

	if err := w.store.ioPool.Fdatasync(w.file); err != nil {
		return failAndClean(w.store.latchHalt(err))
	}
	if !w.store.cfg.DisableAdvise {
		if adv, ok := w.file.(sys.PageCacheAdviser); ok {
			_ = adv.AdviseDontNeed(0, w.writtenOff)
		}
	}
	if err := w.file.Close(); err != nil {
		w.file = nil
		w.closed = true
		_ = w.store.fs.Remove(w.tempName)
		w.releaseImportSlot()
		return SegmentInfo{}, w.store.latchHalt(err)
	}
	w.file = nil
	w.closed = true

	// Evict any stale cached handle for finalName before replacing it.
	w.store.fdCache.evictAndWait(w.finalName)

	if err := w.store.fs.Rename(w.tempName, w.finalName); err != nil {
		_ = w.store.fs.Remove(w.tempName)
		w.releaseImportSlot()
		return SegmentInfo{}, w.store.latchHalt(err)
	}
	if err := w.store.syncDirOrHalt(); err != nil {
		w.releaseImportSlot()
		return SegmentInfo{}, err
	}

	entry := &segmentEntry{
		segID:           w.segID,
		name:            w.finalName,
		partitionID:     hdr.PartitionID,
		streamKind:      hdr.StreamKind,
		flags:           hdr.Flags,
		createdMS:       hdr.CreatedMS,
		epoch:           hdr.Epoch,
		recordCount:     ftr.RecordCount,
		validEndOff:     ftr.ValidEndOff,
		flushedOff:      ftr.ValidEndOff,
		syncedOff:       ftr.ValidEndOff,
		dirSynced:       true,
		fileSize:        uint64(w.writtenOff),
		minWALSeq:       ftr.MinWALSeq,
		maxWALSeq:       ftr.MaxWALSeq,
		fullFileCRC32C:  ftr.FullFileCRC32C,
		footerVersion:   ftr.Version,
		metaIndexOff:    ftr.MetaIndexOff,
		metaIndexLen:    ftr.MetaIndexLen,
		metaIndexCRC32C: ftr.MetaIndexCRC32C,
		userFooter:      ftr.UserFooter,
		sealed:          true,
	}

	w.store.metaMu.Lock()
	if w.store.installGen == w.installGen && w.store.installing == w.forInstall {
		delete(w.store.importingSegs, w.segID)
	}
	if w.store.closed {
		w.store.metaMu.Unlock()
		return SegmentInfo{}, ErrClosed
	}
	w.store.segments[w.segID] = entry
	if w.segID >= w.store.nextSegID {
		w.store.nextSegID = w.segID + 1
	}
	info := entry.toInfo()
	w.store.metaMu.Unlock()
	return info, nil
}

func (w *ImportSegmentWriter) releaseImportSlot() {
	w.store.metaMu.Lock()
	if w.store.installGen == w.installGen && w.store.installing == w.forInstall {
		delete(w.store.importingSegs, w.segID)
	}
	w.store.metaMu.Unlock()
}

// Close closes the writer's file handle and releases its active-import slot
// while preserving the temporary file on disk so ResumeImportSegmentWriter can
// resume from the last aligned offset. It is idempotent.
func (w *ImportSegmentWriter) Close() error {
	if w == nil || w.closed {
		return nil
	}
	w.closed = true
	var closeErr error
	if w.file != nil {
		closeErr = w.file.Close()
		w.file = nil
	}
	w.releaseImportSlot()
	return closeErr
}

// Abort closes the writer and removes its temporary file if this writer still
// owns the active install generation. It is idempotent.
func (w *ImportSegmentWriter) Abort() error {
	if w == nil || w.closed {
		return nil
	}
	w.closed = true
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}

	w.store.metaMu.Lock()
	sameGen := !w.store.closed && w.store.installGen == w.installGen && w.store.installing == w.forInstall
	if sameGen {
		// Keep importingSegs entry and ioWG held across fs.Remove so neither a
		// same-generation duplicate import nor a concurrent BeginInstall/Close can
		// race with the unlink of w.tempName.
		w.store.ioWG.Add(1)
	}
	w.store.metaMu.Unlock()

	if !sameGen {
		return nil
	}
	defer func() {
		w.releaseImportSlot()
		w.store.ioWG.Done()
	}()
	if err := w.store.fs.Remove(w.tempName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// BeginInstall durably writes the install.inprogress marker before wiping all
// existing segment files so a crash before CommitInstall forces ErrNeedsCatchup
// on reopen. BeginInstall is re-entrant while already in installing mode so a
// failed live install can be retried cleanly.
func (s *Store) BeginInstall() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(true); err != nil {
		s.metaMu.Unlock()
		return err
	}
	s.metaMu.Unlock()

	// Write durable install marker before mutating or deleting any segment.
	if err := s.fsyncOrHalt(&s.dirSyncMu, func() error { return installmarker.Write(s.fs) }); err != nil {
		return err
	}

	// Fence new reads, pins, imports, and deletes, then drain all in-flight I/O
	// and deletes before wiping files so stale operations cannot race with new segments.
	s.metaMu.Lock()
	s.installing = true
	s.installGen++
	newGen := s.installGen
	oldNames := make([]string, 0, len(s.segments))
	for _, seg := range s.segments {
		seg.deleting = true
		oldNames = append(oldNames, seg.name)
	}
	s.segments = make(map[uint64]*segmentEntry)
	s.unsealedSegs = make(map[uint64]*segmentEntry)
	s.eligibleSegs = make(map[uint64]*segmentEntry)
	s.importingSegs = make(map[uint64]struct{})
	s.metaMu.Unlock()
	s.writeInstallGen = newGen
	s.active = make(map[StreamKind]*activeSegment)

	s.deleteWG.Wait()
	s.ioWG.Wait()

	for _, name := range oldNames {
		s.fdCache.evictAndWait(name)
	}

	names, err := s.fs.List()
	if err != nil {
		return s.latchHalt(err)
	}
	for _, name := range names {
		if _, isSeg := parseSegmentFileName(name); isSeg || isTempFileName(name) {
			s.fdCache.evictAndWait(name)
			if rmErr := s.fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return s.latchHalt(rmErr)
			}
		}
	}
	if err := s.syncDirOrHalt(); err != nil {
		return err
	}
	s.metaMu.Lock()
	s.needsInstallWipe = false
	s.metaMu.Unlock()
	return nil
}

// CommitInstall fsyncs all installed segments and the directory before removing
// the durable install.inprogress marker.
func (s *Store) CommitInstall() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	if s.haltedErr != nil {
		err := s.haltedErr
		s.metaMu.Unlock()
		return err
	}
	if s.needsInstallWipe {
		s.metaMu.Unlock()
		return ErrNeedsCatchup
	}
	if !s.installing {
		s.metaMu.Unlock()
		return nil
	}
	if len(s.importingSegs) > 0 {
		active := len(s.importingSegs)
		s.metaMu.Unlock()
		return fmt.Errorf("%w: %d segment import(s) still active", ErrInstallInProgress, active)
	}
	s.committingInstall = true
	names := make([]string, 0, len(s.segments))
	for _, seg := range s.segments {
		names = append(names, seg.name)
	}
	s.metaMu.Unlock()

	committing := true
	defer func() {
		if committing {
			s.metaMu.Lock()
			s.committingInstall = false
			s.metaMu.Unlock()
		}
	}()

	// Sweep any orphan temp files (e.g. from closed resumable imports) before
	// fsyncing the directory and removing install.inprogress.
	dirEntries, err := s.fs.List()
	if err != nil {
		return s.latchHalt(err)
	}
	for _, name := range dirEntries {
		if isTempFileName(name) {
			if rmErr := s.fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return s.latchHalt(rmErr)
			}
		}
	}

	for _, name := range names {
		fd, err := s.fdCache.acquire(name)
		if err != nil {
			return s.latchHalt(err)
		}
		syncErr := s.ioPool.Fdatasync(fd.file)
		s.fdCache.release(fd)
		if syncErr != nil {
			return s.latchHalt(syncErr)
		}
	}
	if err := s.syncDirOrHalt(); err != nil {
		return err
	}
	if err := s.fsyncOrHalt(&s.dirSyncMu, func() error { return installmarker.Remove(s.fs) }); err != nil {
		return err
	}

	s.metaMu.Lock()
	s.committingInstall = false
	committing = false
	s.installing = false
	s.installGen++
	newGen := s.installGen
	s.importingSegs = make(map[uint64]struct{})
	s.metaMu.Unlock()
	s.writeInstallGen = newGen
	return nil
}
