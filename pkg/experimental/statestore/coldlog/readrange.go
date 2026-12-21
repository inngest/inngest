package coldlog

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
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

	gotRecCRC := crc32.Update(0, crc32cTable, raw[0:28])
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

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return nil, ErrClosed
	}
	if s.installing {
		s.metaMu.Unlock()
		return nil, ErrInstallInProgress
	}
	seg, ok := s.segments[segID]
	if !ok || seg.deleting || seg.deleted {
		s.metaMu.Unlock()
		return nil, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
	}
	if endOff > seg.validEndOff {
		s.metaMu.Unlock()
		return nil, fmt.Errorf("%w: range [%d,%d) exceeds validEndOff %d", ErrOffsetOutOfRange, offset, endOff, seg.validEndOff)
	}
	seg.readPins++
	segName := seg.name
	sealed := seg.sealed
	flushedOff := seg.flushedOff
	gen := s.installGen
	s.metaMu.Unlock()

	defer s.releaseReadPinEntry(seg)

	if sealed || endOff <= flushedOff {
		rl, err := s.readDiskRangeLease(ctx, tenantID, segName, int64(offset), int(length), sealed, gen)
		if err != nil {
			if sealed && !isNonFatalReadErr(err) {
				s.latchHalt(err)
			}
			return nil, err
		}
		return rl, nil
	}

	raw, wasSealed, err := s.readActiveRange(ctx, tenantID, segID, segName, offset, length, gen)
	if err != nil {
		if wasSealed && !isNonFatalReadErr(err) {
			s.latchHalt(err)
		}
		return nil, err
	}
	if s.readPool == nil {
		return &RangeLease{data: raw[:len(raw):len(raw)]}, nil
	}
	alignedLen := alignUpInt(len(raw), PageSize)
	lease, err := s.readPool.Acquire(ctx, tenantID, alignedLen)
	if err != nil {
		return nil, err
	}
	buf := lease.Bytes()
	copy(buf[:len(raw)], raw)
	return &RangeLease{
		bufLease: lease,
		data:     buf[:len(raw):len(raw)],
	}, nil
}

func (s *Store) readDiskRangeLease(ctx context.Context, tenantID uint64, segName string, off int64, length int, adviseDontNeed bool, expectedGen uint64) (*RangeLease, error) {
	alignedOff := alignDownInt64(off, PageSize)
	alignedEnd := alignUpInt64(off+int64(length), PageSize)
	alignedLen := int(alignedEnd - alignedOff)

	var (
		lease *ReadBufLease
		buf   []byte
	)
	if s.readPool != nil {
		var err error
		lease, err = s.readPool.Acquire(ctx, tenantID, alignedLen)
		if err != nil {
			return nil, err
		}
		buf = lease.Bytes()
	} else {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		buf = make([]byte, alignedLen)
	}

	ok := false
	defer func() {
		if !ok && lease != nil {
			lease.Release()
		}
	}()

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

	n, err := s.preadAlignedFull(fd.file, buf, alignedOff)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	relStart := int(off - alignedOff)
	if n < relStart+length {
		return nil, fmt.Errorf("%w: short read (%d < %d)", ErrCorruptSegment, n, relStart+length)
	}
	if adviseDontNeed && !s.cfg.DisableAdvise {
		if adv, ok := fd.file.(sys.PageCacheAdviser); ok {
			_ = adv.AdviseDontNeed(alignedOff, int64(alignedLen))
		}
	}

	ok = true
	return &RangeLease{
		bufLease: lease,
		data:     buf[relStart : relStart+length : relStart+length],
	}, nil
}
