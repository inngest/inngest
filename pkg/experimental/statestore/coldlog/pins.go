package coldlog

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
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
	store       *Store
	seg         *segmentEntry
	segID       uint64
	segName     string
	validEndOff uint64
	installGen  uint64
	info        SegmentInfo
	done        atomic.Bool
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
	return h.info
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
		store:       s,
		seg:         seg,
		segID:       segID,
		segName:     seg.name,
		validEndOff: seg.validEndOff,
		installGen:  s.installGen,
		info:        seg.toInfo(),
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
	if h.validEndOff <= HeaderSize {
		return nil
	}

	readSpan := alignUpU64(h.validEndOff-HeaderSize, PageSize)
	chunkBytes := uint64(64 << 10)
	if h.store.readPool != nil {
		if capBytes := uint64(h.store.readPool.maxLeaseBytes()); capBytes > 0 && capBytes < chunkBytes {
			chunkBytes = capBytes
		}
	}

	var (
		fileOff   uint64 = HeaderSize
		endTarget        = HeaderSize + readSpan
		carry     []byte
		carryOff  uint64 = HeaderSize
	)

	for fileOff < endTarget {
		if h.done.Load() {
			return ErrClosed
		}
		step := chunkBytes
		if endTarget-fileOff < step {
			step = endTarget - fileOff
		}

		chunkRecs, nextCarry, nextCarryOff, err := h.readAndDecodeChunk(ctx, tenantID, fileOff, step, carry, carryOff)
		if err != nil {
			return err
		}
		carry = nextCarry
		carryOff = nextCarryOff

		for _, rec := range chunkRecs {
			if cbErr := fn(rec.Ref, rec.WALSeq, rec.Meta, rec.Payload); cbErr != nil {
				return cbErr
			}
		}
		fileOff += step
	}

	if len(carry) > 0 {
		return h.store.latchHalt(fmt.Errorf("%w: trailing truncated record (%d bytes)", ErrCorruptRecord, len(carry)))
	}
	return nil
}

func (h *RelocateHandle) readAndDecodeChunk(ctx context.Context, tenantID uint64, fileOff, step uint64, carry []byte, carryOff uint64) ([]Record, []byte, uint64, error) {
	var buf []byte
	if h.store.readPool != nil {
		lease, err := h.store.readPool.Acquire(ctx, tenantID, int(step))
		if err != nil {
			return nil, nil, 0, err
		}
		defer lease.Release()
		buf = lease.Bytes()
	} else {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, nil, 0, err
			}
		}
		buf = make([]byte, step)
	}

	h.store.metaMu.Lock()
	if h.store.closed {
		h.store.metaMu.Unlock()
		return nil, nil, 0, ErrClosed
	}
	if h.store.installing || h.store.installGen != h.installGen {
		h.store.metaMu.Unlock()
		return nil, nil, 0, ErrInstallInProgress
	}
	if h.done.Load() || h.seg.deleting || h.seg.deleted || h.store.segments[h.segID] != h.seg {
		h.store.metaMu.Unlock()
		return nil, nil, 0, ErrClosed
	}
	// Pin the segment for the duration of this chunk's disk read so a concurrent
	// CommitRelocate/Abort cannot delete the file underneath preadAligned.
	h.seg.readPins++
	h.store.ioWG.Add(1)
	h.store.metaMu.Unlock()

	n, rerr := func() (int, error) {
		defer h.store.releaseReadPinEntry(h.seg)
		defer h.store.ioWG.Done()
		fd, err := h.store.fdCache.acquire(h.segName)
		if err != nil {
			return 0, err
		}
		defer h.store.fdCache.release(fd)

		n, rerr := h.store.preadCounted(fd.file, buf, int64(fileOff), h.store.cfg.RelocationReads)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return 0, h.store.latchHalt(rerr)
		}
		if !h.store.cfg.DisableAdvise {
			if adv, ok := fd.file.(sys.PageCacheAdviser); ok {
				_ = adv.AdviseDontNeed(int64(fileOff), int64(step))
			}
		}
		return n, nil
	}()
	if rerr != nil {
		return nil, nil, 0, rerr
	}

	wantUsable := step
	if fileOff+wantUsable > h.validEndOff {
		wantUsable = h.validEndOff - fileOff
	}
	if uint64(n) < wantUsable {
		return nil, nil, 0, h.store.latchHalt(fmt.Errorf("%w: truncated sealed segment %d at %d (read=%d want=%d)",
			ErrCorruptSegment, h.segID, fileOff, n, wantUsable))
	}
	usable := int(wantUsable)

	var window []byte
	if len(carry) > 0 {
		window = make([]byte, len(carry)+usable)
		copy(window, carry)
		copy(window[len(carry):], buf[:usable])
	} else {
		window = buf[:usable]
		carryOff = fileOff
	}

	var recs []Record
	consumed := 0
	for consumed < len(window) {
		absPos := carryOff + uint64(consumed)
		pageRem := int(PageSize - (absPos % PageSize))
		if pageRem < PageSize {
			if pageRem < 4 {
				if consumed+pageRem <= len(window) && isAllZero(window[consumed:consumed+pageRem]) {
					consumed += pageRem
					continue
				}
			} else if consumed+4 <= len(window) && binary.LittleEndian.Uint32(window[consumed:consumed+4]) == PadMagic {
				if consumed+pageRem > len(window) || !isAllZero(window[consumed+4:consumed+pageRem]) {
					return nil, nil, 0, h.store.latchHalt(fmt.Errorf("%w: corrupt sync pad at offset %d", ErrCorruptRecord, absPos))
				}
				consumed += pageRem
				continue
			}
		}
		if consumed+RecordHeaderSize > len(window) {
			break
		}
		rh := decodeRecordHeader(window[consumed : consumed+RecordHeaderSize])
		if rh.Magic != RecordMagic || rh.RecordLen < RecordHeaderSize {
			return nil, nil, 0, h.store.latchHalt(fmt.Errorf("%w: bad record at offset %d", ErrCorruptRecord, absPos))
		}
		if absPos+uint64(rh.RecordLen) > h.validEndOff {
			return nil, nil, 0, h.store.latchHalt(fmt.Errorf("%w: record length %d exceeds validEndOff %d", ErrCorruptRecord, rh.RecordLen, h.validEndOff))
		}
		if consumed+int(rh.RecordLen) > len(window) {
			break
		}
		recOff := uint32(absPos)
		rec, decErr := decodeAndVerifyRecord(window[consumed:consumed+int(rh.RecordLen)], h.segID, recOff)
		if decErr != nil {
			return nil, nil, 0, h.store.latchHalt(decErr)
		}
		recs = append(recs, rec)
		consumed += int(rh.RecordLen)
	}

	rem := len(window) - consumed
	var nextCarry []byte
	if rem > 0 {
		nextCarry = make([]byte, rem)
		copy(nextCarry, window[consumed:])
		carryOff += uint64(consumed)
	}
	return recs, nextCarry, carryOff, nil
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
