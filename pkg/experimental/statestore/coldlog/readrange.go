package coldlog

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// RangeLease holds a borrowed byte range read from a coldlog segment, backed by
// a ReadBufferPool credit lease when configured. Callers must call Release
// (typically via defer) once finished inspecting Bytes.
type RangeLease struct {
	bufLease *ReadBufLease
	data     []byte
	released atomic.Bool
}

// Bytes returns the leased byte slice with cap == len so callers cannot append
// past the leased region. Returns nil after Release.
func (l *RangeLease) Bytes() []byte {
	if l == nil || l.released.Load() {
		return nil
	}
	return l.data[:len(l.data):len(l.data)]
}

// Release releases the underlying ReadBufferPool credit lease idempotently.
func (l *RangeLease) Release() {
	if l == nil || l.released.Swap(true) {
		return
	}
	l.data = nil
	if l.bufLease != nil {
		l.bufLease.Release()
		l.bufLease = nil
	}
}

// MaxReadLeaseBytes returns the maximum single aligned read-buffer lease size
// supported by this Store's ReadBufferPool, or 0 when no ReadBufferPool is configured.
func (s *Store) MaxReadLeaseBytes() int64 {
	if s.readPool == nil {
		return 0
	}
	return s.readPool.MaxLeaseBytes()
}

// AcquireReadBuffer reserves a single 4 KiB-aligned buffer of size bytes from
// the Store's ReadBufferPool (or allocates an aligned slice if no pool is
// configured). Callers can use this to reserve credit atomically for a multi-run
// batch up front, preventing hold-and-wait deadlocks on ReadBufferPool.
func (s *Store) AcquireReadBuffer(ctx context.Context, tenantID uint64, size int) (*RangeLease, error) {
	if size <= 0 {
		return nil, fmt.Errorf("%w: size must be positive", ErrInvalidConfig)
	}
	if size > math.MaxInt-(PageSize-1) {
		return nil, fmt.Errorf("%w: requested %d overflows page alignment", ErrBufferTooLarge, size)
	}
	alignedLen := alignUpInt(size, PageSize)
	if s.readPool != nil {
		lease, err := s.readPool.Acquire(ctx, tenantID, alignedLen)
		if err != nil {
			return nil, err
		}
		buf := lease.Bytes()
		return &RangeLease{
			bufLease: lease,
			data:     buf[:alignedLen:alignedLen],
		}, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	buf := make([]byte, alignedLen)
	return &RangeLease{data: buf[:alignedLen:alignedLen]}, nil
}

// VerifyRecordView validates a raw record byte slice (header magic, lengths,
// record CRC32C, and payload CRC32C) without allocating or copying meta or
// payload bytes. The returned slices are 3-index bounded views into raw.
func VerifyRecordView(raw []byte, segID uint64, offset uint32) (meta, payload []byte, walSeq uint64, flags uint32, payloadCRC uint32, err error) {
	if len(raw) < RecordHeaderSize {
		return nil, nil, 0, 0, 0, fmt.Errorf("%w: short record (%d bytes)", ErrCorruptRecord, len(raw))
	}
	hdr := decodeRecordHeader(raw[:RecordHeaderSize])
	if hdr.Magic != RecordMagic {
		return nil, nil, 0, 0, 0, fmt.Errorf("%w: bad record magic %#x", ErrCorruptRecord, hdr.Magic)
	}
	if hdr.RecordLen < RecordHeaderSize || int(hdr.RecordLen) != len(raw) {
		return nil, nil, 0, 0, 0, fmt.Errorf("%w: record length mismatch (hdr=%d raw=%d)", ErrCorruptRecord, hdr.RecordLen, len(raw))
	}
	if uint64(RecordHeaderSize)+uint64(hdr.MetaLen) > uint64(hdr.RecordLen) {
		return nil, nil, 0, 0, 0, fmt.Errorf("%w: meta length %d exceeds record length %d", ErrCorruptRecord, hdr.MetaLen, hdr.RecordLen)
	}

	metaStart := RecordHeaderSize
	metaEnd := metaStart + int(hdr.MetaLen)
	metaView := raw[metaStart:metaEnd:metaEnd]
	payloadView := raw[metaEnd:hdr.RecordLen:hdr.RecordLen]

	loc := recordLocationPrefix(segID, offset)
	gotRecCRC := crc32.Update(0, crc32cTable, loc[:])
	gotRecCRC = crc32.Update(gotRecCRC, crc32cTable, raw[0:28])
	gotRecCRC = crc32.Update(gotRecCRC, crc32cTable, raw[RecordHeaderSize:hdr.RecordLen])
	if gotRecCRC != hdr.RecordCRC32C {
		return nil, nil, 0, 0, 0, fmt.Errorf("%w: record crc mismatch at seg=%d off=%d (want=%#x got=%#x)",
			ErrCorruptRecord, segID, offset, hdr.RecordCRC32C, gotRecCRC)
	}
	gotPayloadCRC := crc32.Checksum(payloadView, crc32cTable)
	if gotPayloadCRC != hdr.PayloadCRC32C {
		return nil, nil, 0, 0, 0, fmt.Errorf("%w: payload crc mismatch at seg=%d off=%d (want=%#x got=%#x)",
			ErrCorruptRecord, segID, offset, hdr.PayloadCRC32C, gotPayloadCRC)
	}

	return metaView, payloadView, hdr.WALSeq, hdr.Flags, hdr.PayloadCRC32C, nil
}

// VerifyRecordInRange verifies a raw record slice read from segID and checks
// payload CRC against expectedCRC. Verification failure latches halt on the
// Store matching ReadRecord regardless of whether the segment was sealed.
func (s *Store) VerifyRecordInRange(raw []byte, segID uint64, offset uint32, expectedCRC uint32, sealed bool) (meta, payload []byte, err error) {
	meta, payload, _, _, gotCRC, verr := VerifyRecordView(raw, segID, offset)
	if verr != nil {
		s.latchHalt(verr)
		return nil, nil, verr
	}
	if gotCRC != expectedCRC {
		crcErr := fmt.Errorf("%w: ref crc mismatch at seg=%d off=%d (ref=%#x rec=%#x)",
			ErrCorruptRecord, segID, offset, expectedCRC, gotCRC)
		s.latchHalt(crcErr)
		return nil, nil, crcErr
	}
	return meta, payload, nil
}

// ReadRangeInto reads [offset, offset+length) from segID directly into the
// caller-supplied 4 KiB-aligned dst buffer without acquiring any ReadBufferPool
// credit. dst must have length >= alignUp(offset+length, PageSize) - alignDown(offset, PageSize).
// Returns a 3-index bounded view of [offset, offset+length) within dst and
// whether the read targeted a sealed segment.
func (s *Store) ReadRangeInto(ctx context.Context, segID uint64, offset uint64, length uint64, dst []byte) (view []byte, sealed bool, err error) {
	if length == 0 {
		return nil, false, fmt.Errorf("%w: zero read length", ErrOffsetOutOfRange)
	}
	if offset < HeaderSize {
		return nil, false, fmt.Errorf("%w: offset %d below header", ErrOffsetOutOfRange, offset)
	}
	if offset > maxSegmentDataEnd || length > maxSegmentDataEnd-offset {
		return nil, false, fmt.Errorf("%w: range [%d, +%d) exceeds maximum segment offset", ErrOffsetOutOfRange, offset, length)
	}
	if ctx != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, false, cerr
		}
	}
	endOff := offset + length
	alignedOff := alignDownInt64(int64(offset), PageSize)
	alignedEnd := alignUpInt64(int64(endOff), PageSize)
	alignedLen := int(alignedEnd - alignedOff)
	if len(dst) < alignedLen || alignedLen%PageSize != 0 {
		return nil, false, fmt.Errorf("%w: dst buffer len %d < alignedLen %d", ErrInvalidConfig, len(dst), alignedLen)
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return nil, false, ErrClosed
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
	if endOff > seg.validEndOff {
		s.metaMu.Unlock()
		return nil, false, fmt.Errorf("%w: range [%d,%d) exceeds validEndOff %d", ErrOffsetOutOfRange, offset, endOff, seg.validEndOff)
	}
	seg.readPins++
	segName := seg.name
	sealed = seg.sealed
	flushedOff := seg.flushedOff
	gen := s.installGen
	s.metaMu.Unlock()

	defer s.releaseReadPinEntry(seg)

	counter := rangeReadCounter(ctx)
	if sealed || endOff <= flushedOff {
		view, rerr := s.readDiskRangeInto(counter, segName, int64(offset), int(length), dst[:alignedLen], sealed, gen)
		if rerr != nil {
			if !isNonFatalReadErr(rerr) {
				s.latchHalt(rerr)
			}
			return nil, sealed, rerr
		}
		return view, sealed, nil
	}

	view, wasSealed, rerr := s.readActiveRangeInto(counter, segID, segName, offset, length, dst[:alignedLen], gen)
	if wasSealed {
		sealed = true
	}
	if rerr != nil {
		if !isNonFatalReadErr(rerr) {
			s.latchHalt(rerr)
		}
		return nil, sealed, rerr
	}
	return view, sealed, nil
}

func (s *Store) readDiskRangeInto(counter *ReadCounter, segName string, off int64, length int, alignedDst []byte, adviseDontNeed bool, expectedGen uint64) ([]byte, error) {
	alignedOff := alignDownInt64(off, PageSize)

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return nil, ErrClosed
	}
	if s.installing || s.installGen != expectedGen {
		s.metaMu.Unlock()
		return nil, ErrInstallInProgress
	}
	s.ioWG.Add(1)
	s.metaMu.Unlock()
	defer s.ioWG.Done()

	fd, err := s.fdCache.acquire(segName)
	if err != nil {
		return nil, err
	}
	defer s.fdCache.release(fd)

	n, err := s.preadCounted(fd.file, alignedDst, alignedOff, counter)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	relStart := int(off - alignedOff)
	if n < relStart+length {
		return nil, fmt.Errorf("%w: short read (%d < %d)", ErrCorruptSegment, n, relStart+length)
	}
	// adjacent records can share the first and last pages.  evict
	// only pages covered in full by the requested range.
	first := alignUpInt64(off, PageSize)
	end := alignDownInt64(off+int64(length), PageSize)
	if adviseDontNeed && !s.cfg.DisableAdvise && end > first {
		if adv, ok := fd.file.(sys.PageCacheAdviser); ok {
			_ = adv.AdviseDontNeed(first, end-first)
		}
	}
	return alignedDst[relStart : relStart+length : relStart+length], nil
}

func (s *Store) readActiveRangeInto(counter *ReadCounter, segID uint64, segName string, startOff, length uint64, alignedDst []byte, expectedGen uint64) ([]byte, bool, error) {
	endOff := startOff + length

	s.writeMu.Lock()
	if s.writeInstallGen != expectedGen {
		s.writeMu.Unlock()
		return nil, false, ErrInstallInProgress
	}
	var as *activeSegment
	for _, cand := range s.active {
		if cand.segID == segID {
			as = cand
			break
		}
	}
	if as == nil {
		s.metaMu.Lock()
		closed := s.closed
		installing := s.installing || s.installGen != expectedGen
		seg := s.segments[segID]
		isSealed := seg != nil && !seg.deleting && !seg.deleted && seg.sealed
		s.metaMu.Unlock()
		s.writeMu.Unlock()

		if closed {
			return nil, false, ErrClosed
		}
		if installing {
			return nil, false, ErrInstallInProgress
		}
		if !isSealed {
			return nil, false, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
		}
		view, err := s.readDiskRangeInto(counter, segName, int64(startOff), int(length), alignedDst, true, expectedGen)
		return view, true, err
	}
	if endOff > as.writeOff {
		s.writeMu.Unlock()
		return nil, false, ErrOffsetOutOfRange
	}
	if startOff >= as.bufBaseOff {
		copy(alignedDst[:length], as.buf[startOff-as.bufBaseOff:endOff-as.bufBaseOff])
		s.writeMu.Unlock()
		return alignedDst[:length:length], false, nil
	}
	if endOff <= as.bufBaseOff {
		s.writeMu.Unlock()
		view, err := s.readDiskRangeInto(counter, segName, int64(startOff), int(length), alignedDst, false, expectedGen)
		return view, false, err
	}
	// Straddles disk [startOff, bufBaseOff) and active buffer [bufBaseOff, endOff).
	splitOff := as.bufBaseOff
	suffixLen := endOff - splitOff
	suffix := make([]byte, suffixLen)
	copy(suffix, as.buf[:suffixLen])
	s.writeMu.Unlock()

	prefixLen := int(splitOff - startOff)
	alignedOff := alignDownInt64(int64(startOff), PageSize)
	prefixAlignedLen := int(alignUpInt64(int64(splitOff), PageSize) - alignedOff)
	prefixView, err := s.readDiskRangeInto(counter, segName, int64(startOff), prefixLen, alignedDst[:prefixAlignedLen], false, expectedGen)
	if err != nil {
		return nil, false, err
	}
	relStart := int(int64(startOff) - alignedOff)
	copy(alignedDst[relStart:relStart+prefixLen], prefixView)
	copy(alignedDst[relStart+prefixLen:relStart+int(length)], suffix)
	return alignedDst[relStart : relStart+int(length) : relStart+int(length)], false, nil
}

// ReadRangeLease reads [offset, offset+length) from segID using a single 4 KiB
// aligned Pread when disk-backed and returns a zero-copy RangeLease backed by
// the Store's ReadBufferPool (if configured).
func (s *Store) ReadRangeLease(ctx context.Context, tenantID uint64, segID uint64, offset uint64, length uint64) (*RangeLease, error) {
	if length == 0 {
		return nil, fmt.Errorf("%w: zero read length", ErrOffsetOutOfRange)
	}
	if offset < HeaderSize {
		return nil, fmt.Errorf("%w: offset %d below header", ErrOffsetOutOfRange, offset)
	}
	if offset > maxSegmentDataEnd || length > maxSegmentDataEnd-offset {
		return nil, fmt.Errorf("%w: range [%d, +%d) exceeds maximum segment offset", ErrOffsetOutOfRange, offset, length)
	}
	endOff := offset + length
	alignedOff := alignDownInt64(int64(offset), PageSize)
	alignedEnd := alignUpInt64(int64(endOff), PageSize)
	alignedLen := int(alignedEnd - alignedOff)

	rl, err := s.AcquireReadBuffer(ctx, tenantID, alignedLen)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			rl.Release()
		}
	}()

	view, _, err := s.ReadRangeInto(ctx, segID, offset, length, rl.Bytes())
	if err != nil {
		return nil, err
	}
	rl.data = view
	ok = true
	return rl, nil
}

// ReadRecordAtOffset reads and CRC-verifies a single 4 KiB page-aligned record
// addressed solely by (segID, offset), without requiring external record length
// or CRC metadata. It reads the initial 4 KiB page to decode RecordHeader and,
// if the record spans multiple pages (including oversized records exceeding the
// ReadBufferPool lease cap), streams the remaining pages via bounded chunks.
func (s *Store) ReadRecordAtOffset(ctx context.Context, tenantID uint64, segID uint64, offset uint32) (Record, error) {
	if uint64(offset) < HeaderSize || offset%PageSize != 0 {
		return Record{}, fmt.Errorf("%w: offset %d must be >= %d and %d-aligned", ErrOffsetOutOfRange, offset, HeaderSize, PageSize)
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return Record{}, ErrClosed
	}
	if s.installing {
		s.metaMu.Unlock()
		return Record{}, ErrInstallInProgress
	}
	seg, ok := s.segments[segID]
	if !ok || seg.deleting || seg.deleted {
		s.metaMu.Unlock()
		return Record{}, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
	}
	validEndOff := seg.validEndOff
	if uint64(offset)+RecordHeaderSize > validEndOff {
		s.metaMu.Unlock()
		return Record{}, fmt.Errorf("%w: offset %d exceeds validEndOff %d", ErrOffsetOutOfRange, offset, validEndOff)
	}
	seg.readPins++
	segName := seg.name
	sealed := seg.sealed
	flushedOff := seg.flushedOff
	gen := s.installGen
	s.metaMu.Unlock()

	defer s.releaseReadPinEntry(seg)

	counter := rangeReadCounter(ctx)
	firstLen := min(uint64(PageSize), validEndOff-uint64(offset))
	var firstPage []byte
	var err error
	if sealed || uint64(offset)+firstLen <= flushedOff {
		firstPage, err = s.readDiskRange(ctx, counter, tenantID, segName, int64(offset), int(firstLen), sealed, gen)
	} else {
		var wasSealed bool
		firstPage, wasSealed, err = s.readActiveRange(ctx, counter, tenantID, segID, segName, uint64(offset), firstLen, gen)
		if wasSealed {
			sealed = true
		}
	}
	if err != nil {
		if !isNonFatalReadErr(err) {
			s.latchHalt(err)
		}
		return Record{}, err
	}

	rh := decodeRecordHeader(firstPage[:RecordHeaderSize])
	if rh.Magic != RecordMagic {
		corruptErr := fmt.Errorf("%w: bad record magic %#x at seg=%d off=%d", ErrCorruptRecord, rh.Magic, segID, offset)
		s.latchHalt(corruptErr)
		return Record{}, corruptErr
	}
	if rh.RecordLen < RecordHeaderSize || uint64(RecordHeaderSize)+uint64(rh.MetaLen) > uint64(rh.RecordLen) {
		corruptErr := fmt.Errorf("%w: invalid record header lengths (recLen=%d metaLen=%d) at seg=%d off=%d",
			ErrCorruptRecord, rh.RecordLen, rh.MetaLen, segID, offset)
		s.latchHalt(corruptErr)
		return Record{}, corruptErr
	}
	recEnd := uint64(offset) + uint64(rh.RecordLen)
	if recEnd > validEndOff {
		corruptErr := fmt.Errorf("%w: record [%d,%d) exceeds validEndOff %d", ErrCorruptRecord, offset, recEnd, validEndOff)
		s.latchHalt(corruptErr)
		return Record{}, corruptErr
	}

	var raw []byte
	dedicatedMultiPage := false
	if uint64(rh.RecordLen) <= firstLen {
		raw = firstPage[:rh.RecordLen]
	} else {
		if ctx != nil {
			if cerr := ctx.Err(); cerr != nil {
				return Record{}, cerr
			}
		}
		remOff := uint64(offset) + firstLen
		remLen := uint64(rh.RecordLen) - firstLen
		raw = make([]byte, rh.RecordLen)
		copy(raw, firstPage)
		dedicatedMultiPage = true

		if sealed || recEnd <= flushedOff {
			err = s.readDiskRangeIntoSlice(ctx, counter, tenantID, segName, int64(remOff), raw[firstLen:], sealed, gen)
		} else {
			var rest []byte
			rest, _, err = s.readActiveRange(ctx, counter, tenantID, segID, segName, remOff, remLen, gen)
			if err == nil {
				copy(raw[firstLen:], rest)
			}
		}
		if err != nil {
			if !isNonFatalReadErr(err) {
				s.latchHalt(err)
			}
			return Record{}, err
		}
	}

	metaView, payloadView, walSeq, flags, payloadCRC, verr := VerifyRecordView(raw, segID, offset)
	if verr != nil {
		s.latchHalt(verr)
		return Record{}, verr
	}

	var metaCopy, payloadCopy []byte
	if len(metaView) > 0 {
		metaCopy = make([]byte, len(metaView))
		copy(metaCopy, metaView)
	}
	if len(payloadView) > 0 {
		if dedicatedMultiPage {
			// raw was freshly allocated exclusively for this multi-page record;
			// payloadView is a 3-index bounded slice (cap == len), avoiding a
			// second multi-megabyte allocation while metaCopy is decoupled.
			payloadCopy = payloadView
		} else {
			payloadCopy = make([]byte, len(payloadView))
			copy(payloadCopy, payloadView)
		}
	}
	return Record{
		Ref: PayloadRef{
			SegmentID: segID,
			Offset:    offset,
			Length:    rh.RecordLen,
			CRC32C:    payloadCRC,
		},
		WALSeq:  walSeq,
		Flags:   flags,
		Meta:    metaCopy,
		Payload: payloadCopy,
	}, nil
}
