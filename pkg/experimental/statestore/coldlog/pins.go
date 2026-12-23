package coldlog

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sort"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// ReadPin holds an integer read pin on one segment so it cannot be recycled
// while the caller reads from it.
type ReadPin struct {
	store    *Store
	seg      *segmentEntry
	released atomic.Bool
}

// SegmentID returns the pinned segment ID.
func (p *ReadPin) SegmentID() uint64 {
	if p == nil || p.seg == nil {
		return 0
	}
	return p.seg.segID
}

// Release drops the read pin idempotently without performing synchronous file
// removal or SyncDir on the read path; eligible unpinned segments are reclaimed
// asynchronously by RecycleEligible.
func (p *ReadPin) Release() {
	if p == nil || p.released.Swap(true) {
		return
	}
	p.store.releaseReadPinEntry(p.seg)
}

// AcquireReadPin increments readPins on segID.
func (s *Store) AcquireReadPin(segID uint64) (*ReadPin, error) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	if s.installing {
		return nil, ErrInstallInProgress
	}
	seg, ok := s.segments[segID]
	if !ok || seg.deleting || seg.deleted {
		return nil, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
	}
	seg.readPins++
	return &ReadPin{store: s, seg: seg}, nil
}

func (s *Store) canScheduleDeleteMetaLocked(seg *segmentEntry) bool {
	return !s.closed && !s.installing && s.haltedErr == nil && s.segments[seg.segID] == seg && seg.canRecycle()
}

func (s *Store) releaseReadPinEntry(seg *segmentEntry) {
	if seg == nil {
		return
	}
	s.metaMu.Lock()
	assertInvariant(seg.readPins > 0, "readPins underflow")
	seg.readPins--
	s.metaMu.Unlock()
}

// SnapshotPin holds a snapshot pin across all segments present at snapshot start.
type SnapshotPin struct {
	store    *Store
	segs     []*segmentEntry
	segIDs   []uint64
	released atomic.Bool
}

// SegmentIDs returns a copy of the segment IDs pinned by this snapshot.
func (p *SnapshotPin) SegmentIDs() []uint64 {
	if p == nil {
		return nil
	}
	out := make([]uint64, len(p.segIDs))
	copy(out, p.segIDs)
	return out
}

// Release releases all snapshot pins held by this SnapshotPin.
func (p *SnapshotPin) Release() {
	if p == nil || p.released.Swap(true) {
		return
	}
	p.store.releaseSnapshotPin(p.segs)
}

// BeginPinSnapshot increments snapPins on all currently live segments.
func (s *Store) BeginPinSnapshot() (*SnapshotPin, error) {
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
	ids := make([]uint64, 0, len(s.segments))
	for id, seg := range s.segments {
		if seg.deleting || seg.deleted {
			continue
		}
		seg.snapPins++
		segs = append(segs, seg)
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return &SnapshotPin{store: s, segs: segs, segIDs: ids}, nil
}

// FinishPinSnapshot releases pin (equivalent to pin.Release()).
func (s *Store) FinishPinSnapshot(pin *SnapshotPin) {
	if pin != nil {
		pin.Release()
	}
}

func (s *Store) releaseSnapshotPin(segs []*segmentEntry) {
	var toDelete []*segmentEntry
	s.metaMu.Lock()
	for _, seg := range segs {
		assertInvariant(seg.snapPins > 0, "snapPins underflow")
		seg.snapPins--
		if s.canScheduleDeleteMetaLocked(seg) {
			seg.deleting = true
			delete(s.eligibleSegs, seg.segID)
			s.deleteWG.Add(1)
			toDelete = append(toDelete, seg)
		}
	}
	s.metaMu.Unlock()

	_, _ = s.executePhysicalDeleteBatch(toDelete)
}

// MarkEligibleForRecycle marks a sealed segment eligible for physical deletion.
// If all pins are already zero, the segment is deleted immediately and
// deletedNow is true; otherwise deletion is deferred until the last pin drops.
func (s *Store) MarkEligibleForRecycle(segID uint64) (bool, error) {
	var toDelete *segmentEntry
	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return false, err
	}
	seg, ok := s.segments[segID]
	if !ok || seg.deleting || seg.deleted {
		s.metaMu.Unlock()
		return false, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
	}
	if !seg.sealed {
		s.metaMu.Unlock()
		return false, fmt.Errorf("%w: segment %d", ErrSegmentNotSealed, segID)
	}
	seg.liveRefEligible = true
	if seg.canRecycle() {
		seg.deleting = true
		delete(s.eligibleSegs, seg.segID)
		s.deleteWG.Add(1)
		toDelete = seg
	} else {
		s.eligibleSegs[seg.segID] = seg
	}
	s.metaMu.Unlock()

	if toDelete != nil {
		if err := s.executePhysicalDelete(toDelete); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// RecycleSegment physically removes segID if it is sealed, eligible for recycle,
// and has zero pins of every kind. Returns (false, nil) if still pinned, active,
// ineligible, or already deleted.
func (s *Store) RecycleSegment(segID uint64) (bool, error) {
	var toDelete *segmentEntry
	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return false, err
	}
	seg, ok := s.segments[segID]
	if !ok || !seg.canRecycle() {
		s.metaMu.Unlock()
		return false, nil
	}
	seg.deleting = true
	delete(s.eligibleSegs, seg.segID)
	s.deleteWG.Add(1)
	toDelete = seg
	s.metaMu.Unlock()

	if err := s.executePhysicalDelete(toDelete); err != nil {
		return false, err
	}
	return true, nil
}

// RecycleEligibleIDs returns sorted segment IDs currently marked eligible for
// recycle (including pin-deferred deletes awaiting zero pins).
func (s *Store) RecycleEligibleIDs() []uint64 {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if len(s.eligibleSegs) == 0 {
		return nil
	}
	ids := make([]uint64, 0, len(s.eligibleSegs))
	for id, seg := range s.eligibleSegs {
		if s.segments[id] != seg || seg.deleting || seg.deleted || !seg.liveRefEligible {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// RecycleEligible sweeps all sealed, eligible, unpinned segments and physically
// removes them, returning the number of deleted segments.
func (s *Store) RecycleEligible() (int, error) {
	var toDelete []*segmentEntry
	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return 0, err
	}
	for id, seg := range s.eligibleSegs {
		if s.segments[id] != seg || seg.deleting || seg.deleted {
			delete(s.eligibleSegs, id)
			continue
		}
		if seg.canRecycle() {
			seg.deleting = true
			delete(s.eligibleSegs, id)
			s.deleteWG.Add(1)
			toDelete = append(toDelete, seg)
		}
	}
	s.metaMu.Unlock()

	return s.executePhysicalDeleteBatch(toDelete)
}

// executePhysicalDeleteBatch runs executePhysicalDelete for each pre-registered
// entry in toDelete and guarantees deleteWG.Done is called for every tail entry
// even on early error return or panic.
func (s *Store) executePhysicalDeleteBatch(toDelete []*segmentEntry) (int, error) {
	if len(toDelete) == 0 {
		return 0, nil
	}
	nextIdx := 0
	defer func() {
		for i := nextIdx; i < len(toDelete); i++ {
			s.deleteWG.Done()
		}
	}()

	deleted := 0
	for nextIdx < len(toDelete) {
		seg := toDelete[nextIdx]
		nextIdx++
		if err := s.executePhysicalDelete(seg); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

func (s *Store) executePhysicalDelete(seg *segmentEntry) error {
	defer s.deleteWG.Done()

	s.fdCache.evictAndWait(seg.name)

	if err := s.fs.Remove(seg.name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return s.latchHalt(err)
	}
	if err := s.syncDirOrHalt(); err != nil {
		return err
	}

	s.metaMu.Lock()
	seg.deleted = true
	if s.segments[seg.segID] == seg {
		delete(s.segments, seg.segID)
		delete(s.unsealedSegs, seg.segID)
		delete(s.eligibleSegs, seg.segID)
	}
	s.metaMu.Unlock()
	return nil
}

// RelocateHandle pins a sealed segment during two-phase compaction/relocation.
type RelocateHandle struct {
	store           *Store
	seg             *segmentEntry
	segID           uint64
	segName         string
	validEndOff     uint64
	recordCount     uint64
	metaIndexOff    uint64
	metaIndexLen    uint32
	metaIndexCRC32C uint32
	installGen      uint64
	info            SegmentInfo
	done            atomic.Bool
}

// SegmentID returns the segment ID being relocated.
func (h *RelocateHandle) SegmentID() uint64 {
	if h == nil {
		return 0
	}
	return h.segID
}

// Info returns a snapshot of the segment's metadata at relocation start.
func (h *RelocateHandle) Info() SegmentInfo {
	if h == nil {
		return SegmentInfo{}
	}
	info := h.info
	if len(info.UserFooter) > 0 {
		info.UserFooter = make([]byte, len(h.info.UserFooter))
		copy(info.UserFooter, h.info.UserFooter)
	}
	return info
}

// BeginRelocate starts a two-phase relocation on sealed segment segID by
// incrementing relocPins. Only one active relocation per segment is permitted.
func (s *Store) BeginRelocate(segID uint64) (*RelocateHandle, error) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		return nil, err
	}
	seg, ok := s.segments[segID]
	if !ok || seg.deleting || seg.deleted {
		return nil, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
	}
	if !seg.sealed {
		return nil, fmt.Errorf("%w: segment %d", ErrSegmentNotSealed, segID)
	}
	if seg.relocPins > 0 {
		return nil, fmt.Errorf("%w: segment %d", ErrSegmentRelocating, segID)
	}
	seg.relocPins++
	return &RelocateHandle{
		store:           s,
		seg:             seg,
		segID:           segID,
		segName:         seg.name,
		validEndOff:     seg.validEndOff,
		recordCount:     seg.recordCount,
		metaIndexOff:    seg.metaIndexOff,
		metaIndexLen:    seg.metaIndexLen,
		metaIndexCRC32C: seg.metaIndexCRC32C,
		installGen:      s.installGen,
		info:            seg.toInfo(),
	}, nil
}

// ForEachRecord sequentially iterates every record in the relocating segment.
func (h *RelocateHandle) ForEachRecord(fn func(ref PayloadRef, walSeq uint64, meta, payload []byte) error) error {
	return h.ForEachRecordContext(context.Background(), 0, fn)
}

// ForEachRecordContext sequentially iterates every record in the relocating
// segment with context cancellation and ReadBufferPool tenant accounting.
// It never holds ioWG, fdCache handles, or ReadBufferPool leases across fn,
// so fn may safely call Append or other Store operations without deadlocking
// BeginInstall or Close.
func (h *RelocateHandle) ForEachRecordContext(ctx context.Context, tenantID uint64, fn func(ref PayloadRef, walSeq uint64, meta, payload []byte) error) error {
	if h == nil || h.done.Load() {
		return ErrClosed
	}
	return h.store.forEachSealedRecordChunked(
		ctx,
		tenantID,
		h.store.cfg.RelocationReads,
		h.seg,
		h.segID,
		h.segName,
		h.validEndOff,
		h.installGen,
		&h.done,
		func(rec Record) error {
			return fn(rec.Ref, rec.WALSeq, rec.Meta, rec.Payload)
		},
	)
}

// ForEachRecordMeta iterates per-record metadata for the relocating sealed
// segment. On v2 segments with a Meta Index Block, it reads only the Meta Index
// Block via aligned pread without reading record payloads. On v1 segments
// (MetaIndexLen == 0 and RecordCount > 0), it transparently falls back to
// scanning records. Never holds ioWG, fdCache handles, or ReadBufferPool leases
// across fn.
func (h *RelocateHandle) ForEachRecordMeta(ctx context.Context, fn func(RecordMetaEntry) error) error {
	if fn == nil {
		return fmt.Errorf("%w: callback is required", ErrInvalidConfig)
	}
	if h == nil || h.done.Load() {
		return ErrClosed
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	h.store.metaMu.Lock()
	if h.store.closed {
		h.store.metaMu.Unlock()
		return ErrClosed
	}
	if h.store.haltedErr != nil {
		err := h.store.haltedErr
		h.store.metaMu.Unlock()
		return err
	}
	if h.store.installing || h.store.installGen != h.installGen {
		h.store.metaMu.Unlock()
		return ErrInstallInProgress
	}
	if h.done.Load() || h.seg.deleting || h.seg.deleted || h.store.segments[h.segID] != h.seg {
		h.store.metaMu.Unlock()
		return ErrClosed
	}
	h.store.metaMu.Unlock()

	if h.recordCount == 0 {
		return nil
	}
	if h.metaIndexLen > 0 {
		return h.store.forEachRecordMetaFromIndex(
			ctx,
			h.store.cfg.RelocationReads,
			h.seg,
			h.segID,
			h.segName,
			h.recordCount,
			h.validEndOff,
			h.metaIndexOff,
			h.metaIndexLen,
			h.metaIndexCRC32C,
			h.installGen,
			&h.done,
			fn,
		)
	}
	return h.store.forEachSealedRecordChunked(
		ctx,
		0,
		h.store.cfg.RelocationReads,
		h.seg,
		h.segID,
		h.segName,
		h.validEndOff,
		h.installGen,
		&h.done,
		func(rec Record) error {
			return fn(RecordMetaEntry{
				Ref:    rec.Ref,
				WALSeq: rec.WALSeq,
				Flags:  rec.Flags,
				Meta:   rec.Meta,
			})
		},
	)
}

// ForEachRecordMeta iterates per-record metadata for sealed segment segID. On
// v2 segments with a Meta Index Block, it reads only the Meta Index Block via
// aligned pread without reading record payloads. On v1 segments (MetaIndexLen == 0
// and RecordCount > 0), it transparently falls back to scanning records. Never
// holds ioWG, fdCache handles, or ReadBufferPool leases across fn.
func (s *Store) ForEachRecordMeta(ctx context.Context, segID uint64, fn func(RecordMetaEntry) error) error {
	if fn == nil {
		return fmt.Errorf("%w: callback is required", ErrInvalidConfig)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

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
	if s.installing {
		s.metaMu.Unlock()
		return ErrInstallInProgress
	}
	seg, ok := s.segments[segID]
	if !ok || seg.deleting || seg.deleted {
		s.metaMu.Unlock()
		return fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
	}
	if !seg.sealed {
		s.metaMu.Unlock()
		return fmt.Errorf("%w: segment %d", ErrSegmentNotSealed, segID)
	}
	segName := seg.name
	recordCount := seg.recordCount
	validEndOff := seg.validEndOff
	metaOff := seg.metaIndexOff
	metaLen := seg.metaIndexLen
	metaCRC := seg.metaIndexCRC32C
	gen := s.installGen
	s.metaMu.Unlock()

	if recordCount == 0 {
		return nil
	}
	counter := rangeReadCounter(ctx)
	if metaLen > 0 {
		return s.forEachRecordMetaFromIndex(
			ctx,
			counter,
			seg,
			segID,
			segName,
			recordCount,
			validEndOff,
			metaOff,
			metaLen,
			metaCRC,
			gen,
			nil,
			fn,
		)
	}
	return s.forEachSealedRecordChunked(
		ctx,
		0,
		counter,
		seg,
		segID,
		segName,
		validEndOff,
		gen,
		nil,
		func(rec Record) error {
			return fn(RecordMetaEntry{
				Ref:    rec.Ref,
				WALSeq: rec.WALSeq,
				Flags:  rec.Flags,
				Meta:   rec.Meta,
			})
		},
	)
}

func (s *Store) forEachRecordMetaFromIndex(
	ctx context.Context,
	counter *ReadCounter,
	seg *segmentEntry,
	segID uint64,
	segName string,
	recordCount uint64,
	validEndOff uint64,
	metaOff uint64,
	metaLen uint32,
	metaCRC uint32,
	installGen uint64,
	doneFlag *atomic.Bool,
	fn func(RecordMetaEntry) error,
) error {
	alignedLen := alignUpU64(uint64(metaLen), PageSize)
	chunkBytes := alignedLen
	if s.readPool != nil {
		if capBytes := uint64(s.readPool.maxLeaseBytes()); capBytes > 0 && capBytes < chunkBytes {
			chunkBytes = capBytes
		}
	}

	readChunk := func(fileOff, step uint64, use func(buf []byte) error) error {
		var buf []byte
		if s.readPool != nil {
			lease, err := s.readPool.Acquire(ctx, 0, int(step))
			if err != nil {
				return err
			}
			defer lease.Release()
			buf = lease.Bytes()[:step]
		} else {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			buf = make([]byte, step)
		}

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
		if s.installing || s.installGen != installGen {
			s.metaMu.Unlock()
			return ErrInstallInProgress
		}
		if doneFlag != nil && doneFlag.Load() {
			s.metaMu.Unlock()
			return ErrClosed
		}
		if seg.deleting || seg.deleted || s.segments[segID] != seg {
			s.metaMu.Unlock()
			if doneFlag != nil {
				return ErrClosed
			}
			return fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
		}
		seg.readPins++
		s.ioWG.Add(1)
		s.metaMu.Unlock()

		n, rerr := func() (int, error) {
			defer s.ioWG.Done()
			defer s.releaseReadPinEntry(seg)
			fd, err := s.fdCache.acquire(segName)
			if err != nil {
				if !isNonFatalReadErr(err) {
					return 0, s.latchHalt(err)
				}
				return 0, err
			}
			defer s.fdCache.release(fd)

			n, rerr := s.preadCounted(fd.file, buf, int64(fileOff), counter)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				if !isNonFatalReadErr(rerr) {
					return 0, s.latchHalt(rerr)
				}
				return 0, rerr
			}
			if !s.cfg.DisableAdvise {
				if adv, ok := fd.file.(sys.PageCacheAdviser); ok {
					_ = adv.AdviseDontNeed(int64(fileOff), int64(step))
				}
			}
			return n, nil
		}()
		if rerr != nil {
			return rerr
		}
		if uint64(n) < step {
			return s.latchHalt(fmt.Errorf("%w: truncated sealed segment %d meta index at %d (read=%d want=%d)",
				ErrCorruptSegment, segID, fileOff, n, step))
		}
		return use(buf)
	}

	var entries []RecordMetaEntry
	if chunkBytes == alignedLen {
		// Single aligned pread fast path: verify and decode directly from the
		// read buffer before releasing the lease, so zero leases/pins/FDs are
		// held across fn.
		err := readChunk(metaOff, alignedLen, func(buf []byte) error {
			var verr error
			entries, verr = s.verifyAndDecodeMetaIndexBlock(buf, segID, recordCount, validEndOff, metaLen, metaCRC)
			return verr
		})
		if err != nil {
			return err
		}
	} else {
		raw := make([]byte, alignedLen)
		for off := uint64(0); off < alignedLen; {
			if doneFlag != nil && doneFlag.Load() {
				return ErrClosed
			}
			step := chunkBytes
			if alignedLen-off < step {
				step = alignedLen - off
			}
			if err := readChunk(metaOff+off, step, func(buf []byte) error {
				copy(raw[off:off+step], buf)
				return nil
			}); err != nil {
				return err
			}
			off += step
		}
		var err error
		entries, err = s.verifyAndDecodeMetaIndexBlock(raw, segID, recordCount, validEndOff, metaLen, metaCRC)
		if err != nil {
			return err
		}
	}

	for _, entry := range entries {
		if doneFlag != nil && doneFlag.Load() {
			return ErrClosed
		}
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if err := fn(entry); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) verifyAndDecodeMetaIndexBlock(
	raw []byte,
	segID uint64,
	recordCount uint64,
	validEndOff uint64,
	metaLen uint32,
	metaCRC uint32,
) ([]RecordMetaEntry, error) {
	gotCRC := crc32.Checksum(raw[:metaLen], crc32cTable)
	if gotCRC != metaCRC {
		return nil, s.latchHalt(fmt.Errorf("%w: segment %d meta index crc mismatch (want=%#x got=%#x)",
			ErrCorruptSegment, segID, metaCRC, gotCRC))
	}
	if !isAllZero(raw[metaLen:]) {
		return nil, s.latchHalt(fmt.Errorf("%w: segment %d non-zero meta index padding", ErrCorruptSegment, segID))
	}
	entries, err := decodeRecordMetaEntries(raw[:metaLen], segID, recordCount, validEndOff)
	if err != nil {
		return nil, s.latchHalt(err)
	}
	return entries, nil
}

type sealedRecordScanner struct {
	hdrCarry    []byte // partial record header (< RecordHeaderSize bytes)
	hdrCarryOff uint64

	// Active multi-chunk record pre-allocated once to exact rh.RecordLen so
	// scanning oversized records is strictly O(N) rather than O(N^2).
	recBuf []byte
	recOff uint64
	recLen uint32
}

func (s *Store) forEachSealedRecordChunked(
	ctx context.Context,
	tenantID uint64,
	counter *ReadCounter,
	seg *segmentEntry,
	segID uint64,
	segName string,
	validEndOff uint64,
	installGen uint64,
	doneFlag *atomic.Bool,
	fn func(Record) error,
) error {
	if validEndOff <= HeaderSize {
		return nil
	}

	readSpan := alignUpU64(validEndOff-HeaderSize, PageSize)
	chunkBytes := uint64(64 << 10)
	if s.readPool != nil {
		if capBytes := uint64(s.readPool.maxLeaseBytes()); capBytes > 0 && capBytes < chunkBytes {
			chunkBytes = capBytes
		}
	}

	var (
		fileOff   uint64 = HeaderSize
		endTarget        = HeaderSize + readSpan
		sc               = sealedRecordScanner{hdrCarryOff: HeaderSize}
	)

	for fileOff < endTarget {
		if doneFlag != nil && doneFlag.Load() {
			return ErrClosed
		}
		step := chunkBytes
		if endTarget-fileOff < step {
			step = endTarget - fileOff
		}

		chunkRecs, err := s.readAndDecodeSealedChunk(
			ctx, tenantID, counter, seg, segID, segName, validEndOff, installGen, doneFlag, fileOff, step, &sc,
		)
		if err != nil {
			return err
		}

		for _, rec := range chunkRecs {
			if cbErr := fn(rec); cbErr != nil {
				return cbErr
			}
		}
		fileOff += step
	}

	if len(sc.hdrCarry) > 0 || sc.recLen > 0 {
		remLen := len(sc.hdrCarry)
		if sc.recLen > 0 {
			remLen = len(sc.recBuf)
		}
		return s.latchHalt(fmt.Errorf("%w: trailing truncated record (%d bytes)", ErrCorruptRecord, remLen))
	}
	return nil
}

func (s *Store) readAndDecodeSealedChunk(
	ctx context.Context,
	tenantID uint64,
	counter *ReadCounter,
	seg *segmentEntry,
	segID uint64,
	segName string,
	validEndOff uint64,
	installGen uint64,
	doneFlag *atomic.Bool,
	fileOff, step uint64,
	sc *sealedRecordScanner,
) ([]Record, error) {
	var buf []byte
	if s.readPool != nil {
		lease, err := s.readPool.Acquire(ctx, tenantID, int(step))
		if err != nil {
			return nil, err
		}
		defer lease.Release()
		buf = lease.Bytes()
	} else {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		buf = make([]byte, step)
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return nil, ErrClosed
	}
	if s.installing || s.installGen != installGen {
		s.metaMu.Unlock()
		return nil, ErrInstallInProgress
	}
	if doneFlag != nil && doneFlag.Load() {
		s.metaMu.Unlock()
		return nil, ErrClosed
	}
	if seg.deleting || seg.deleted || s.segments[segID] != seg {
		s.metaMu.Unlock()
		if doneFlag != nil {
			return nil, ErrClosed
		}
		return nil, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
	}
	// Pin the segment for the duration of this chunk's disk read so a concurrent
	// CommitRelocate/Abort/Recycle cannot delete the file underneath preadAligned.
	seg.readPins++
	s.ioWG.Add(1)
	s.metaMu.Unlock()

	n, rerr := func() (int, error) {
		defer s.ioWG.Done()
		defer s.releaseReadPinEntry(seg)
		fd, err := s.fdCache.acquire(segName)
		if err != nil {
			return 0, err
		}
		defer s.fdCache.release(fd)

		n, rerr := s.preadCounted(fd.file, buf, int64(fileOff), counter)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return 0, s.latchHalt(rerr)
		}
		if !s.cfg.DisableAdvise {
			if adv, ok := fd.file.(sys.PageCacheAdviser); ok {
				_ = adv.AdviseDontNeed(int64(fileOff), int64(step))
			}
		}
		return n, nil
	}()
	if rerr != nil {
		return nil, rerr
	}

	wantUsable := step
	if fileOff+wantUsable > validEndOff {
		wantUsable = validEndOff - fileOff
	}
	if uint64(n) < wantUsable {
		return nil, s.latchHalt(fmt.Errorf("%w: truncated sealed segment %d at %d (read=%d want=%d)",
			ErrCorruptSegment, segID, fileOff, n, wantUsable))
	}
	usable := buf[:int(wantUsable)]
	curOff := fileOff

	var recs []Record

	decodeOwnedRecord := func(raw []byte, recOff uint32) (Record, error) {
		metaView, payloadView, walSeq, flags, payloadCRC, verr := VerifyRecordView(raw, segID, recOff)
		if verr != nil {
			return Record{}, verr
		}
		var metaCopy, payloadCopy []byte
		if len(metaView) > 0 {
			metaCopy = make([]byte, len(metaView))
			copy(metaCopy, metaView)
		}
		if len(payloadView) > 0 {
			// raw was freshly allocated exclusively for this multi-chunk record;
			// payloadView is a 3-index slice (cap == len), avoiding a second
			// multi-megabyte allocation while metaCopy is decoupled.
			payloadCopy = payloadView
		}
		return Record{
			Ref: PayloadRef{
				SegmentID: segID,
				Offset:    recOff,
				Length:    uint32(len(raw)),
				CRC32C:    payloadCRC,
			},
			WALSeq:  walSeq,
			Flags:   flags,
			Meta:    metaCopy,
			Payload: payloadCopy,
		}, nil
	}

	// 1. Continue an in-progress multi-chunk record directly into its single
	// pre-allocated buffer (zero O(N^2) carry reallocations).
	if sc.recLen > 0 {
		need := int(sc.recLen) - len(sc.recBuf)
		take := min(need, len(usable))
		sc.recBuf = append(sc.recBuf, usable[:take]...)
		usable = usable[take:]
		curOff += uint64(take)
		if len(sc.recBuf) < int(sc.recLen) {
			return recs, nil
		}
		rec, decErr := decodeOwnedRecord(sc.recBuf, uint32(sc.recOff))
		sc.recBuf = nil
		sc.recLen = 0
		if decErr != nil {
			return nil, s.latchHalt(decErr)
		}
		recs = append(recs, rec)
	}

	// 2. Complete a partial record header carried across the previous chunk boundary.
	if len(sc.hdrCarry) > 0 {
		need := RecordHeaderSize - len(sc.hdrCarry)
		if len(usable) < need {
			sc.hdrCarry = append(sc.hdrCarry, usable...)
			return recs, nil
		}
		var hdrBuf [RecordHeaderSize]byte
		copy(hdrBuf[:], sc.hdrCarry)
		copy(hdrBuf[len(sc.hdrCarry):], usable[:need])
		absPos := sc.hdrCarryOff
		sc.hdrCarry = nil
		usable = usable[need:]
		curOff += uint64(need)

		rh := decodeRecordHeader(hdrBuf[:])
		if rh.Magic != RecordMagic || rh.RecordLen < RecordHeaderSize || uint64(RecordHeaderSize)+uint64(rh.MetaLen) > uint64(rh.RecordLen) {
			return nil, s.latchHalt(fmt.Errorf("%w: bad record at offset %d", ErrCorruptRecord, absPos))
		}
		if absPos+uint64(rh.RecordLen) > validEndOff {
			return nil, s.latchHalt(fmt.Errorf("%w: record length %d exceeds validEndOff %d", ErrCorruptRecord, rh.RecordLen, validEndOff))
		}

		recBuf := make([]byte, 0, rh.RecordLen)
		recBuf = append(recBuf, hdrBuf[:]...)
		remBody := int(rh.RecordLen) - RecordHeaderSize
		take := min(remBody, len(usable))
		recBuf = append(recBuf, usable[:take]...)
		usable = usable[take:]
		curOff += uint64(take)
		if len(recBuf) < int(rh.RecordLen) {
			sc.recBuf = recBuf
			sc.recOff = absPos
			sc.recLen = rh.RecordLen
			return recs, nil
		}
		rec, decErr := decodeOwnedRecord(recBuf, uint32(absPos))
		if decErr != nil {
			return nil, s.latchHalt(decErr)
		}
		recs = append(recs, rec)
	}

	// 3. Scan records starting inside this chunk.
	consumed := 0
	for consumed < len(usable) {
		absPos := curOff + uint64(consumed)
		pageRem := int(PageSize - (absPos % PageSize))
		if pageRem < PageSize {
			if pageRem < 4 {
				if consumed+pageRem <= len(usable) && isAllZero(usable[consumed:consumed+pageRem]) {
					consumed += pageRem
					continue
				}
			} else if consumed+4 <= len(usable) && binary.LittleEndian.Uint32(usable[consumed:consumed+4]) == PadMagic {
				if consumed+pageRem > len(usable) || !isAllZero(usable[consumed+4:consumed+pageRem]) {
					return nil, s.latchHalt(fmt.Errorf("%w: corrupt sync pad at offset %d", ErrCorruptRecord, absPos))
				}
				consumed += pageRem
				continue
			}
		}
		if consumed+RecordHeaderSize > len(usable) {
			sc.hdrCarry = append([]byte(nil), usable[consumed:]...)
			sc.hdrCarryOff = absPos
			break
		}
		rh := decodeRecordHeader(usable[consumed : consumed+RecordHeaderSize])
		if rh.Magic != RecordMagic || rh.RecordLen < RecordHeaderSize || uint64(RecordHeaderSize)+uint64(rh.MetaLen) > uint64(rh.RecordLen) {
			return nil, s.latchHalt(fmt.Errorf("%w: bad record at offset %d", ErrCorruptRecord, absPos))
		}
		if absPos+uint64(rh.RecordLen) > validEndOff {
			return nil, s.latchHalt(fmt.Errorf("%w: record length %d exceeds validEndOff %d", ErrCorruptRecord, rh.RecordLen, validEndOff))
		}
		if consumed+int(rh.RecordLen) > len(usable) {
			// Record spans into subsequent chunks: pre-allocate exact buffer once.
			recBuf := make([]byte, 0, rh.RecordLen)
			recBuf = append(recBuf, usable[consumed:]...)
			sc.recBuf = recBuf
			sc.recOff = absPos
			sc.recLen = rh.RecordLen
			break
		}
		recOff := uint32(absPos)
		rec, decErr := decodeAndVerifyRecord(usable[consumed:consumed+int(rh.RecordLen)], segID, recOff)
		if decErr != nil {
			return nil, s.latchHalt(decErr)
		}
		recs = append(recs, rec)
		consumed += int(rh.RecordLen)
	}

	return recs, nil
}

// CommitRelocate marks the relocated segment eligible for recycle, decrements
// relocPins, and deletes the file immediately if all pins are now zero.
func (s *Store) CommitRelocate(h *RelocateHandle) error {
	if h == nil || h.done.Swap(true) {
		return nil
	}
	var toDelete *segmentEntry
	s.metaMu.Lock()
	seg := h.seg
	assertInvariant(seg.relocPins > 0, "relocPins underflow on commit")
	seg.liveRefEligible = true
	seg.relocPins--
	if s.canScheduleDeleteMetaLocked(seg) {
		seg.deleting = true
		delete(s.eligibleSegs, seg.segID)
		s.deleteWG.Add(1)
		toDelete = seg
	} else if s.segments[seg.segID] == seg && !seg.deleting && !seg.deleted {
		s.eligibleSegs[seg.segID] = seg
	}
	s.metaMu.Unlock()

	if toDelete != nil {
		return s.executePhysicalDelete(toDelete)
	}
	return nil
}

// AbortRelocate releases relocPins without marking the segment eligible for recycle.
func (s *Store) AbortRelocate(h *RelocateHandle) error {
	if h == nil || h.done.Swap(true) {
		return nil
	}
	var toDelete *segmentEntry
	s.metaMu.Lock()
	seg := h.seg
	assertInvariant(seg.relocPins > 0, "relocPins underflow on abort")
	seg.relocPins--
	if s.canScheduleDeleteMetaLocked(seg) {
		seg.deleting = true
		delete(s.eligibleSegs, seg.segID)
		s.deleteWG.Add(1)
		toDelete = seg
	}
	s.metaMu.Unlock()

	if toDelete != nil {
		return s.executePhysicalDelete(toDelete)
	}
	return nil
}

// Abort is a convenience method suitable for defer h.Abort(); it is a no-op if
// CommitRelocate was already called.
func (h *RelocateHandle) Abort() {
	if h != nil {
		_ = h.store.AbortRelocate(h)
	}
}
