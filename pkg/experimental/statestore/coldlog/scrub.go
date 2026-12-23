package coldlog

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// DefaultScrubBudgetBytes is the default per-tick disk read byte budget used
// when ScrubNextSegment is called with a non-positive budget.
const DefaultScrubBudgetBytes int64 = 1 << 20

// ScrubResult reports the progress and verification outcome of a single
// ScrubNextSegment call.
type ScrubResult struct {
	SegmentID        uint64
	BytesRead        int64
	RecordsVerified  uint64
	Offset           uint64
	SegmentCompleted bool
	Corrupt          bool
	Err              error
}

type scrubCursor struct {
	inProgress     bool
	lastSegID      uint64
	activeSegID    uint64
	installGen     uint64
	fileOff        uint64
	fileSize       uint64
	validEndOff    uint64
	footerOff      uint64
	footerVersion  uint32
	metaIndexOff   uint64
	metaIndexLen   uint32
	wantMetaCRC    uint32
	runningMetaCRC uint32
	wantFullCRC    uint32
	wantRecCount   uint64
	runningCRC     uint32
	recordCount    uint64
	carry          []byte // partial record header (< RecordHeaderSize bytes)
	carryOff       uint64

	// Incremental O(1)-memory CRC32C streaming state for multi-chunk records.
	recActive     bool
	recOff        uint64
	recLen        uint32
	recMetaEnd    uint32
	recRead       uint32
	recWantRecCRC uint32
	recWantPayCRC uint32
	recGotRecCRC  uint32
	recGotPayCRC  uint32
}

func (c *scrubCursor) resetActive() {
	c.activeSegID = 0
	c.installGen = 0
	c.fileOff = 0
	c.fileSize = 0
	c.validEndOff = 0
	c.footerOff = 0
	c.footerVersion = 0
	c.metaIndexOff = 0
	c.metaIndexLen = 0
	c.wantMetaCRC = 0
	c.runningMetaCRC = 0
	c.wantFullCRC = 0
	c.wantRecCount = 0
	c.runningCRC = 0
	c.recordCount = 0
	c.carry = nil
	c.carryOff = HeaderSize
	c.recActive = false
	c.recOff = 0
	c.recLen = 0
	c.recMetaEnd = 0
	c.recRead = 0
	c.recWantRecCRC = 0
	c.recWantPayCRC = 0
	c.recGotRecCRC = 0
	c.recGotPayCRC = 0
}

// ScrubNextSegment incrementally reads and CRC-verifies sealed segments
// round-robin up to budgetBytes per call. All disk reads and checksum
// verification run off writeMu and metaMu. If corruption is detected, ErrColdHalted
// is latched and reported in both ScrubResult and the returned error. When no
// sealed segments exist, ScrubNextSegment performs O(1) work and returns a zero
// ScrubResult with nil error.
func (s *Store) ScrubNextSegment(ctx context.Context, budgetBytes int64) (ScrubResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return ScrubResult{}, err
		}
	}
	if budgetBytes <= 0 {
		budgetBytes = DefaultScrubBudgetBytes
	}
	const maxAlignedBudget int64 = math.MaxInt64 &^ (PageSize - 1)
	budgetAligned := maxAlignedBudget
	if budgetBytes < maxAlignedBudget {
		budgetAligned = alignUpInt64(budgetBytes, PageSize)
	}

	var (
		cur     scrubCursor
		seg     *segmentEntry
		segName string
	)

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ScrubResult{}, ErrClosed
	}
	if s.haltedErr != nil {
		err := s.haltedErr
		s.metaMu.Unlock()
		return ScrubResult{Err: err}, err
	}
	if s.installing {
		s.metaMu.Unlock()
		return ScrubResult{}, ErrInstallInProgress
	}
	if s.scrub.inProgress {
		s.metaMu.Unlock()
		return ScrubResult{}, nil
	}
	if len(s.segments) == 0 {
		s.scrub.resetActive()
		s.scrub.lastSegID = 0
		s.metaMu.Unlock()
		return ScrubResult{}, nil
	}

	if s.scrub.activeSegID != 0 {
		cand := s.segments[s.scrub.activeSegID]
		if cand == nil || !cand.sealed || cand.deleting || cand.deleted || s.scrub.installGen != s.installGen {
			s.scrub.resetActive()
		} else {
			seg = cand
		}
	}
	if seg == nil {
		seg = s.pickNextSealedSegmentMetaLocked(s.scrub.lastSegID)
		if seg == nil {
			s.scrub.resetActive()
			s.scrub.lastSegID = 0
			s.metaMu.Unlock()
			return ScrubResult{}, nil
		}
		s.scrub.resetActive()
		s.scrub.activeSegID = seg.segID
		s.scrub.installGen = s.installGen
		s.scrub.fileOff = 0
		s.scrub.fileSize = seg.fileSize
		s.scrub.validEndOff = seg.validEndOff
		if seg.fileSize >= FooterSize {
			s.scrub.footerOff = seg.fileSize - FooterSize
		}
		s.scrub.footerVersion = seg.footerVersion
		s.scrub.metaIndexOff = seg.metaIndexOff
		s.scrub.metaIndexLen = seg.metaIndexLen
		s.scrub.wantMetaCRC = seg.metaIndexCRC32C
		s.scrub.runningMetaCRC = 0
		s.scrub.wantFullCRC = seg.fullFileCRC32C
		s.scrub.wantRecCount = seg.recordCount
		s.scrub.carryOff = HeaderSize
	}

	s.scrub.inProgress = true
	cur = s.scrub
	// Detach carry slice so off-lock work never mutates shared cursor memory directly.
	if len(s.scrub.carry) > 0 {
		cur.carry = append([]byte(nil), s.scrub.carry...)
	}
	segName = seg.name
	s.metaMu.Unlock()

	committed := false
	defer func() {
		if !committed {
			s.metaMu.Lock()
			s.scrub.inProgress = false
			s.metaMu.Unlock()
		}
	}()

	res := ScrubResult{
		SegmentID: cur.activeSegID,
		Offset:    cur.fileOff,
	}

	if cur.fileSize < HeaderSize+FooterSize || cur.fileSize%PageSize != 0 {
		corruptErr := fmt.Errorf("%w: segment %d invalid sealed size %d", ErrCorruptSegment, cur.activeSegID, cur.fileSize)
		halted := s.latchHalt(corruptErr)
		s.finishScrubState(cur, true, false)
		committed = true
		res.Corrupt = true
		res.Offset = 0
		res.Err = halted
		return res, halted
	}

	chunkBytes := uint64(64 << 10)
	if s.readPool != nil {
		if capBytes := uint64(s.readPool.maxLeaseBytes()); capBytes > 0 && capBytes < chunkBytes {
			chunkBytes = capBytes
		}
	}

	for res.BytesRead < budgetAligned && cur.fileOff < cur.fileSize {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				s.finishScrubState(cur, false, false)
				committed = true
				res.Offset = cur.fileOff
				return res, err
			}
		}

		remBudget := uint64(budgetAligned - res.BytesRead)
		remFile := cur.fileSize - cur.fileOff
		step := chunkBytes
		if remBudget < step {
			step = remBudget
		}
		if remFile < step {
			step = remFile
		}

		n, buf, releaseBuf, checkSize, rerr := s.readScrubChunk(ctx, seg, segName, cur.activeSegID, cur.installGen, cur.fileOff, step, cur.fileOff == 0)
		if rerr != nil {
			if isNonFatalReadErr(rerr) || errors.Is(rerr, ErrSegmentNotFound) {
				reset := errors.Is(rerr, ErrSegmentNotFound) || errors.Is(rerr, ErrInstallInProgress)
				s.finishScrubState(cur, reset, false)
				committed = true
				res.Offset = cur.fileOff
				if errors.Is(rerr, ErrSegmentNotFound) {
					return res, nil
				}
				return res, rerr
			}
			halted := s.latchHalt(rerr)
			s.finishScrubState(cur, true, false)
			committed = true
			res.Offset = cur.fileOff
			res.Err = halted
			return res, halted
		}

		recsVerified, corruptOff, verr := func() (uint64, uint64, error) {
			defer releaseBuf()
			if cur.fileOff == 0 && checkSize != int64(cur.fileSize) {
				return 0, 0, fmt.Errorf("%w: segment %d size mismatch (disk=%d meta=%d)", ErrCorruptSegment, cur.activeSegID, checkSize, cur.fileSize)
			}
			if uint64(n) < step {
				return 0, cur.fileOff, fmt.Errorf("%w: truncated sealed segment %d at %d (read=%d want=%d)", ErrCorruptSegment, cur.activeSegID, cur.fileOff, n, step)
			}
			return verifyScrubChunk(&cur, cur.fileOff, cur.fileOff+step, buf[:step])
		}()
		if verr != nil {
			halted := s.latchHalt(verr)
			s.finishScrubState(cur, true, false)
			committed = true
			res.Corrupt = true
			res.Offset = corruptOff
			res.Err = halted
			return res, halted
		}

		res.BytesRead += int64(step)
		res.RecordsVerified += recsVerified
		cur.fileOff += step
		res.Offset = cur.fileOff
	}

	completed := cur.fileOff >= cur.fileSize
	res.SegmentCompleted = completed
	s.finishScrubState(cur, completed, completed)
	committed = true
	return res, nil
}

func (s *Store) pickNextSealedSegmentMetaLocked(afterID uint64) *segmentEntry {
	var nextAbove *segmentEntry
	var smallest *segmentEntry
	for _, seg := range s.segments {
		if !seg.sealed || seg.deleting || seg.deleted {
			continue
		}
		if smallest == nil || seg.segID < smallest.segID {
			smallest = seg
		}
		if seg.segID > afterID && (nextAbove == nil || seg.segID < nextAbove.segID) {
			nextAbove = seg
		}
	}
	if nextAbove != nil {
		return nextAbove
	}
	return smallest
}

func (s *Store) finishScrubState(cur scrubCursor, resetActive, completed bool) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	s.scrub.inProgress = false
	if s.installGen != cur.installGen {
		s.scrub.resetActive()
		return
	}
	if completed {
		s.scrub.lastSegID = cur.activeSegID
		s.scrub.resetActive()
		return
	}
	if resetActive {
		s.scrub.resetActive()
		return
	}
	cur.inProgress = false
	s.scrub = cur
}

func (s *Store) readScrubChunk(
	ctx context.Context,
	seg *segmentEntry,
	segName string,
	segID uint64,
	expectedGen uint64,
	fileOff uint64,
	step uint64,
	statSize bool,
) (int, []byte, func(), int64, error) {
	var buf []byte
	releaseBuf := func() {}
	if s.readPool != nil {
		lease, err := s.readPool.Acquire(ctx, 0, int(step))
		if err != nil {
			return 0, nil, nil, 0, err
		}
		buf = lease.Bytes()
		releaseBuf = lease.Release
	} else {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return 0, nil, nil, 0, err
			}
		}
		buf = make([]byte, step)
	}
	transferred := false
	defer func() {
		if !transferred {
			releaseBuf()
		}
	}()

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return 0, nil, nil, 0, ErrClosed
	}
	if s.installing || s.installGen != expectedGen {
		s.metaMu.Unlock()
		return 0, nil, nil, 0, ErrInstallInProgress
	}
	if seg.deleting || seg.deleted || s.segments[segID] != seg {
		s.metaMu.Unlock()
		return 0, nil, nil, 0, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
	}
	seg.readPins++
	s.ioWG.Add(1)
	s.metaMu.Unlock()

	defer s.ioWG.Done()
	defer s.releaseReadPinEntry(seg)

	fd, err := s.fdCache.acquire(segName)
	if err != nil {
		return 0, nil, nil, 0, err
	}
	defer s.fdCache.release(fd)

	var fileSize int64
	if statSize {
		sz, szErr := fd.file.Size()
		if szErr != nil {
			return 0, nil, nil, 0, szErr
		}
		fileSize = sz
	}

	n, rerr := s.preadAlignedFull(fd.file, buf, int64(fileOff))
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return 0, nil, nil, 0, rerr
	}
	if !s.cfg.DisableAdvise {
		if adv, ok := fd.file.(sys.PageCacheAdviser); ok {
			_ = adv.AdviseDontNeed(int64(fileOff), int64(step))
		}
	}
	transferred = true
	return n, buf, releaseBuf, fileSize, nil
}

func verifyScrubChunk(cur *scrubCursor, chunkStart, chunkEnd uint64, chunkData []byte) (uint64, uint64, error) {
	// 1. Validate segment header page when reading from offset 0.
	if chunkStart == 0 {
		hdr, err := decodeHeaderPage(chunkData[:HeaderSize])
		if err != nil {
			return 0, 0, err
		}
		if hdr.SegmentID != cur.activeSegID {
			return 0, 0, fmt.Errorf("%w: header segment id mismatch (want=%d got=%d)", ErrCorruptSegment, cur.activeSegID, hdr.SegmentID)
		}
		cur.runningCRC = crc32.Update(cur.runningCRC, crc32cTable, chunkData[:HeaderSize])
	}

	// 2. Update full-file CRC over data region [HeaderSize, footerOff).
	dataStart := max(chunkStart, uint64(HeaderSize))
	dataEnd := min(chunkEnd, cur.footerOff)
	var recordsVerified uint64
	if dataEnd > dataStart {
		dataSlice := chunkData[dataStart-chunkStart : dataEnd-chunkStart]
		cur.runningCRC = crc32.Update(cur.runningCRC, crc32cTable, dataSlice)

		// Verify record headers and CRCs within [HeaderSize, validEndOff).
		validEnd := min(dataEnd, cur.validEndOff)
		if validEnd > dataStart {
			usable := chunkData[dataStart-chunkStart : validEnd-chunkStart]
			nRecs, corruptOff, verr := verifyScrubRecords(cur, dataStart, usable)
			if verr != nil {
				return recordsVerified, corruptOff, verr
			}
			recordsVerified += nRecs
		}

		// Verify zero padding in [validEndOff, dataPadEnd), where dataPadEnd is
		// alignUp(validEndOff, PageSize) (equal to metaIndexOff in v2 with meta
		// index, or footerOff in v1 / empty meta index).
		dataPadEnd := alignUpU64(cur.validEndOff, PageSize)
		padStart := max(dataStart, cur.validEndOff)
		padEnd := min(dataEnd, dataPadEnd)
		if padEnd > padStart {
			padSlice := chunkData[padStart-chunkStart : padEnd-chunkStart]
			if !isAllZero(padSlice) {
				return recordsVerified, padStart, fmt.Errorf("%w: non-zero sealed tail padding at offset %d", ErrCorruptSegment, padStart)
			}
		}

		if cur.metaIndexLen > 0 {
			metaEnd := cur.metaIndexOff + uint64(cur.metaIndexLen)
			// Update Meta Index CRC over [metaIndexOff, metaEnd).
			mStart := max(dataStart, cur.metaIndexOff)
			mEnd := min(dataEnd, metaEnd)
			if mEnd > mStart {
				metaSlice := chunkData[mStart-chunkStart : mEnd-chunkStart]
				cur.runningMetaCRC = crc32.Update(cur.runningMetaCRC, crc32cTable, metaSlice)
			}
			// Verify zero padding in [metaEnd, footerOff).
			mpStart := max(dataStart, metaEnd)
			if dataEnd > mpStart {
				mpSlice := chunkData[mpStart-chunkStart : dataEnd-chunkStart]
				if !isAllZero(mpSlice) {
					return recordsVerified, mpStart, fmt.Errorf("%w: non-zero meta index tail padding at offset %d", ErrCorruptSegment, mpStart)
				}
			}
		}
	}

	// 3. Validate footer page and full-file checksum when reaching end of segment.
	if chunkEnd == cur.fileSize {
		if cur.recActive {
			return recordsVerified, cur.recOff, fmt.Errorf("%w: trailing truncated record (%d/%d bytes) at offset %d", ErrCorruptRecord, cur.recRead, cur.recLen, cur.recOff)
		}
		if len(cur.carry) > 0 {
			return recordsVerified, cur.carryOff, fmt.Errorf("%w: trailing truncated record (%d bytes) at offset %d", ErrCorruptRecord, len(cur.carry), cur.carryOff)
		}
		ftrSlice := chunkData[cur.footerOff-chunkStart : cur.fileSize-chunkStart]
		ftr, err := decodeFooterPage(ftrSlice)
		if err != nil {
			return recordsVerified, cur.footerOff, err
		}
		if ftr.SegmentID != cur.activeSegID {
			return recordsVerified, cur.footerOff, fmt.Errorf("%w: footer segment id mismatch (want=%d got=%d)", ErrCorruptSegment, cur.activeSegID, ftr.SegmentID)
		}
		if cur.footerVersion != 0 && ftr.Version != cur.footerVersion {
			return recordsVerified, cur.footerOff, fmt.Errorf("%w: footer version mismatch (want=%d got=%d)", ErrCorruptSegment, cur.footerVersion, ftr.Version)
		}
		if ftr.ValidEndOff != cur.validEndOff {
			return recordsVerified, cur.footerOff, fmt.Errorf("%w: footer validEndOff mismatch (want=%d got=%d)", ErrCorruptSegment, cur.validEndOff, ftr.ValidEndOff)
		}
		if ftr.RecordCount != cur.recordCount || ftr.RecordCount != cur.wantRecCount {
			return recordsVerified, cur.footerOff, fmt.Errorf("%w: footer record count mismatch (footer=%d scanned=%d meta=%d)", ErrCorruptSegment, ftr.RecordCount, cur.recordCount, cur.wantRecCount)
		}
		if ftr.MetaIndexOff != cur.metaIndexOff || ftr.MetaIndexLen != cur.metaIndexLen || ftr.MetaIndexCRC32C != cur.wantMetaCRC {
			return recordsVerified, cur.footerOff, fmt.Errorf("%w: footer meta index metadata mismatch", ErrCorruptSegment)
		}
		if cur.metaIndexLen > 0 && ftr.MetaIndexCRC32C != cur.runningMetaCRC {
			return recordsVerified, cur.footerOff, fmt.Errorf("%w: meta index crc mismatch (footer=%#x computed=%#x)", ErrCorruptSegment, ftr.MetaIndexCRC32C, cur.runningMetaCRC)
		}
		if ftr.FullFileCRC32C != cur.runningCRC || ftr.FullFileCRC32C != cur.wantFullCRC {
			return recordsVerified, cur.footerOff, fmt.Errorf("%w: full-file crc mismatch (footer=%#x computed=%#x meta=%#x)", ErrCorruptSegment, ftr.FullFileCRC32C, cur.runningCRC, cur.wantFullCRC)
		}
	}

	return recordsVerified, 0, nil
}

func startScrubRecord(cur *scrubCursor, absPos uint64, hdrBytes []byte) error {
	rh := decodeRecordHeader(hdrBytes)
	if rh.Magic != RecordMagic || rh.RecordLen < RecordHeaderSize || uint64(RecordHeaderSize)+uint64(rh.MetaLen) > uint64(rh.RecordLen) {
		return fmt.Errorf("%w: bad record header at offset %d", ErrCorruptRecord, absPos)
	}
	if absPos+uint64(rh.RecordLen) > cur.validEndOff {
		return fmt.Errorf("%w: record length %d exceeds validEndOff %d at offset %d", ErrCorruptRecord, rh.RecordLen, cur.validEndOff, absPos)
	}
	loc := recordLocationPrefix(cur.activeSegID, uint32(absPos))
	recCRC := crc32.Update(0, crc32cTable, loc[:])
	recCRC = crc32.Update(recCRC, crc32cTable, hdrBytes[0:28])
	cur.recActive = true
	cur.recOff = absPos
	cur.recLen = rh.RecordLen
	cur.recMetaEnd = RecordHeaderSize + rh.MetaLen
	cur.recRead = RecordHeaderSize
	cur.recWantRecCRC = rh.RecordCRC32C
	cur.recWantPayCRC = rh.PayloadCRC32C
	cur.recGotRecCRC = recCRC
	cur.recGotPayCRC = 0
	return nil
}

func feedScrubActiveRecord(cur *scrubCursor, data []byte) (consumed int, completed bool, corruptOff uint64, err error) {
	rem := int(cur.recLen - cur.recRead)
	take := min(rem, len(data))
	if take > 0 {
		chunk := data[:take]
		cur.recGotRecCRC = crc32.Update(cur.recGotRecCRC, crc32cTable, chunk)
		payStart := 0
		if cur.recRead < cur.recMetaEnd {
			payStart = int(cur.recMetaEnd - cur.recRead)
		}
		if payStart < take {
			cur.recGotPayCRC = crc32.Update(cur.recGotPayCRC, crc32cTable, chunk[payStart:take])
		}
		cur.recRead += uint32(take)
	}
	if cur.recRead < cur.recLen {
		return take, false, 0, nil
	}
	off := cur.recOff
	wantRec := cur.recWantRecCRC
	gotRec := cur.recGotRecCRC
	wantPay := cur.recWantPayCRC
	gotPay := cur.recGotPayCRC
	cur.recActive = false
	if gotRec != wantRec {
		return take, false, off, fmt.Errorf("%w: record crc mismatch at seg=%d off=%d (want=%#x got=%#x)",
			ErrCorruptRecord, cur.activeSegID, off, wantRec, gotRec)
	}
	if gotPay != wantPay {
		return take, false, off, fmt.Errorf("%w: payload crc mismatch at seg=%d off=%d (want=%#x got=%#x)",
			ErrCorruptRecord, cur.activeSegID, off, wantPay, gotPay)
	}
	return take, true, 0, nil
}

func verifyScrubRecords(cur *scrubCursor, sliceStart uint64, usable []byte) (uint64, uint64, error) {
	var verified uint64
	curOff := sliceStart

	// 1. Continue an in-progress multi-chunk record with O(1) memory.
	if cur.recActive {
		take, done, corruptOff, err := feedScrubActiveRecord(cur, usable)
		if err != nil {
			return verified, corruptOff, err
		}
		usable = usable[take:]
		curOff += uint64(take)
		if !done {
			return verified, 0, nil
		}
		verified++
		cur.recordCount++
		cur.carryOff = curOff
	}

	// 2. Complete a partial record header carried across the previous chunk boundary.
	if len(cur.carry) > 0 {
		need := RecordHeaderSize - len(cur.carry)
		if len(usable) < need {
			cur.carry = append(cur.carry, usable...)
			return verified, 0, nil
		}
		var hdrBuf [RecordHeaderSize]byte
		copy(hdrBuf[:], cur.carry)
		copy(hdrBuf[len(cur.carry):], usable[:need])
		absPos := cur.carryOff
		cur.carry = nil
		usable = usable[need:]
		curOff += uint64(need)

		if err := startScrubRecord(cur, absPos, hdrBuf[:]); err != nil {
			return verified, absPos, err
		}
		take, done, corruptOff, err := feedScrubActiveRecord(cur, usable)
		if err != nil {
			return verified, corruptOff, err
		}
		usable = usable[take:]
		curOff += uint64(take)
		if !done {
			return verified, 0, nil
		}
		verified++
		cur.recordCount++
		cur.carryOff = curOff
	}

	// 3. Verify records starting inside this chunk.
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
				if consumed+pageRem > len(usable) {
					cur.carry = append([]byte(nil), usable[consumed:]...)
					cur.carryOff = absPos
					return verified, 0, nil
				}
				if !isAllZero(usable[consumed+4 : consumed+pageRem]) {
					return verified, absPos, fmt.Errorf("%w: corrupt sync pad at offset %d", ErrCorruptRecord, absPos)
				}
				consumed += pageRem
				continue
			}
		}
		if consumed+RecordHeaderSize > len(usable) {
			cur.carry = append([]byte(nil), usable[consumed:]...)
			cur.carryOff = absPos
			return verified, 0, nil
		}
		rh := decodeRecordHeader(usable[consumed : consumed+RecordHeaderSize])
		if rh.Magic != RecordMagic || rh.RecordLen < RecordHeaderSize || uint64(RecordHeaderSize)+uint64(rh.MetaLen) > uint64(rh.RecordLen) {
			return verified, absPos, fmt.Errorf("%w: bad record header at offset %d", ErrCorruptRecord, absPos)
		}
		if absPos+uint64(rh.RecordLen) > cur.validEndOff {
			return verified, absPos, fmt.Errorf("%w: record length %d exceeds validEndOff %d at offset %d", ErrCorruptRecord, rh.RecordLen, cur.validEndOff, absPos)
		}
		if consumed+int(rh.RecordLen) > len(usable) {
			// Record spans into subsequent chunks: stream-verify CRCs incrementally
			// with zero heap allocations.
			if err := startScrubRecord(cur, absPos, usable[consumed:consumed+RecordHeaderSize]); err != nil {
				return verified, absPos, err
			}
			consumed += RecordHeaderSize
			_, done, corruptOff, err := feedScrubActiveRecord(cur, usable[consumed:])
			if err != nil {
				return verified, corruptOff, err
			}
			assertInvariant(!done, "partial chunk record unexpectedly completed")
			return verified, 0, nil
		}
		if _, _, _, _, _, err := VerifyRecordView(usable[consumed:consumed+int(rh.RecordLen)], cur.activeSegID, uint32(absPos)); err != nil {
			return verified, absPos, err
		}
		verified++
		cur.recordCount++
		consumed += int(rh.RecordLen)
	}

	cur.carry = nil
	cur.carryOff = curOff + uint64(consumed)
	return verified, 0, nil
}
