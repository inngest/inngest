package coldlog

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"strconv"
	"strings"
)

const (
	// PageSize is the 4 KiB sector alignment required for all coldlog I/O.
	PageSize = 4096
	// DefaultSegmentTargetBytes is the default 4 MiB target size per sealed segment.
	DefaultSegmentTargetBytes = 4 << 20
	// DefaultFlushThreshold is the default active write buffer flush threshold.
	DefaultFlushThreshold = 64 << 10
	// DefaultMaxOpenFDs is the default open file descriptor LRU cache capacity.
	DefaultMaxOpenFDs = 64
	// DefaultRecoveryWorkers is the default parallelism for Open segment validation.
	DefaultRecoveryWorkers = 4

	// HeaderSize is the on-disk size of the 4 KiB-aligned segment header sector.
	HeaderSize = PageSize
	// HeaderPayloadSize is the encoded header payload size before zero padding.
	HeaderPayloadSize = 64
	// FooterSize is the on-disk size of the 4 KiB-aligned segment footer sector.
	FooterSize = PageSize
	// FooterPayloadSize is the encoded footer payload size before zero padding.
	FooterPayloadSize = 64
	// RecordHeaderSize is the fixed size of each record header.
	RecordHeaderSize = 32

	// FormatVersion is the on-disk segment format version.
	FormatVersion uint32 = 1
	// RecordMagic identifies the start of a coldlog record.
	RecordMagic uint32 = 0x43524543
	// PadMagic marks an explicit sync-padding tail extending to the next 4 KiB page boundary.
	PadMagic uint32 = 0x43504144

	// LockFileName is the directory lock name acquired by Open when supported.
	LockFileName = "coldlog.lock"

	segFilePrefix = "seg-"
	segFileSuffix = ".dat"
	segTempSuffix = ".tmp"

	// maxSegmentDataEnd leaves room for the footer sector while keeping Offset in uint32
	// and staying 4 KiB-aligned so page-padded Sync never exceeds maxSegmentDataEnd.
	maxSegmentDataEnd = (uint64(math.MaxUint32) - 2*PageSize) &^ (PageSize - 1)
)

var (
	headerMagic = [4]byte{'C', 'L', 'O', 'G'}
	footerMagic = [4]byte{'C', 'F', 'T', 'R'}
	crc32cTable = crc32.MakeTable(crc32.Castagnoli)
)

// StreamKind distinguishes independent logical streams sharing a single Store.
type StreamKind uint16

// PayloadRef is a replica-local address pointing to one record in a segment.
type PayloadRef struct {
	SegmentID uint64
	Offset    uint32
	Length    uint32
	CRC32C    uint32
}

// Record holds a decoded coldlog record.
type Record struct {
	Ref     PayloadRef
	WALSeq  uint64
	Flags   uint32
	Meta    []byte
	Payload []byte
}

// SegmentInfo describes a segment's persisted metadata and current pin counts.
type SegmentInfo struct {
	SegmentID      uint64
	PartitionID    uint32
	StreamKind     StreamKind
	Flags          uint16
	CreatedMS      int64
	Epoch          uint64
	RecordCount    uint64
	ValidEndOff    uint64
	FileSize       uint64
	MinWALSeq      uint64
	MaxWALSeq      uint64
	FullFileCRC32C uint32
	Sealed         bool
	EligibleGC     bool
	ReadPins       int32
	SnapPins       int32
	MovePins       int32
	RelocPins      int32
}

// MoveSegmentManifest describes a sealed durable segment pinned for live move transfer.
type MoveSegmentManifest struct {
	SegmentID      uint64
	FileSize       uint64
	FullFileCRC32C uint32
	StreamKind     StreamKind
	MinWALSeq      uint64
	MaxWALSeq      uint64
	RecordCount    uint64
}

type segmentHeader struct {
	Version     uint32
	SegmentID   uint64
	PartitionID uint32
	StreamKind  StreamKind
	Flags       uint16
	CreatedMS   int64
	Epoch       uint64
}

type segmentFooter struct {
	Version        uint32
	SegmentID      uint64
	RecordCount    uint64
	ValidEndOff    uint64
	MinWALSeq      uint64
	MaxWALSeq      uint64
	FullFileCRC32C uint32
}

type recordHeader struct {
	Magic         uint32
	RecordLen     uint32
	MetaLen       uint32
	Flags         uint32
	WALSeq        uint64
	PayloadCRC32C uint32
	RecordCRC32C  uint32
}

func segmentFileName(segID uint64) string {
	return fmt.Sprintf("%s%06d%s", segFilePrefix, segID, segFileSuffix)
}

func segmentTempName(segID uint64) string {
	return fmt.Sprintf("%s%06d%s", segFilePrefix, segID, segTempSuffix)
}

func parseSegmentFileName(name string) (uint64, bool) {
	if !strings.HasPrefix(name, segFilePrefix) || !strings.HasSuffix(name, segFileSuffix) {
		return 0, false
	}
	mid := name[len(segFilePrefix) : len(name)-len(segFileSuffix)]
	if len(mid) == 0 {
		return 0, false
	}
	id, err := strconv.ParseUint(mid, 10, 64)
	if err != nil || id == 0 || name != segmentFileName(id) {
		return 0, false
	}
	return id, true
}

func isTempFileName(name string) bool {
	return strings.HasSuffix(name, segTempSuffix)
}

func alignUpU64(n, align uint64) uint64 {
	if align == 0 {
		return n
	}
	rem := n % align
	if rem == 0 {
		return n
	}
	return n + (align - rem)
}

func alignDownU64(n, align uint64) uint64 {
	if align == 0 {
		return n
	}
	return n - (n % align)
}

func alignUpInt64(n, align int64) int64 {
	if align == 0 {
		return n
	}
	rem := n % align
	if rem == 0 {
		return n
	}
	return n + (align - rem)
}

func alignDownInt64(n, align int64) int64 {
	if align == 0 {
		return n
	}
	return n - (n % align)
}

func alignUpInt(n, align int) int {
	if align == 0 {
		return n
	}
	rem := n % align
	if rem == 0 {
		return n
	}
	return n + (align - rem)
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func encodeHeaderPage(h segmentHeader) [HeaderSize]byte {
	var page [HeaderSize]byte
	copy(page[0:4], headerMagic[:])
	binary.LittleEndian.PutUint32(page[4:8], FormatVersion)
	binary.LittleEndian.PutUint64(page[8:16], h.SegmentID)
	binary.LittleEndian.PutUint32(page[16:20], h.PartitionID)
	binary.LittleEndian.PutUint16(page[20:22], uint16(h.StreamKind))
	binary.LittleEndian.PutUint16(page[22:24], h.Flags)
	binary.LittleEndian.PutUint64(page[24:32], uint64(h.CreatedMS))
	binary.LittleEndian.PutUint64(page[32:40], h.Epoch)
	crc := crc32.Checksum(page[0:60], crc32cTable)
	binary.LittleEndian.PutUint32(page[60:64], crc)
	return page
}

func decodeHeaderPage(page []byte) (segmentHeader, error) {
	if len(page) < HeaderSize {
		return segmentHeader{}, fmt.Errorf("%w: short header (%d bytes)", ErrCorruptSegment, len(page))
	}
	if page[0] != headerMagic[0] || page[1] != headerMagic[1] || page[2] != headerMagic[2] || page[3] != headerMagic[3] {
		return segmentHeader{}, fmt.Errorf("%w: bad header magic", ErrCorruptSegment)
	}
	ver := binary.LittleEndian.Uint32(page[4:8])
	if ver != FormatVersion {
		return segmentHeader{}, fmt.Errorf("%w: unsupported header version %d", ErrCorruptSegment, ver)
	}
	wantCRC := binary.LittleEndian.Uint32(page[60:64])
	gotCRC := crc32.Checksum(page[0:60], crc32cTable)
	if wantCRC != gotCRC {
		return segmentHeader{}, fmt.Errorf("%w: header crc mismatch (want=%#x got=%#x)", ErrCorruptSegment, wantCRC, gotCRC)
	}
	if !isAllZero(page[HeaderPayloadSize:HeaderSize]) {
		return segmentHeader{}, fmt.Errorf("%w: non-zero header padding", ErrCorruptSegment)
	}
	return segmentHeader{
		Version:     ver,
		SegmentID:   binary.LittleEndian.Uint64(page[8:16]),
		PartitionID: binary.LittleEndian.Uint32(page[16:20]),
		StreamKind:  StreamKind(binary.LittleEndian.Uint16(page[20:22])),
		Flags:       binary.LittleEndian.Uint16(page[22:24]),
		CreatedMS:   int64(binary.LittleEndian.Uint64(page[24:32])),
		Epoch:       binary.LittleEndian.Uint64(page[32:40]),
	}, nil
}

func encodeFooterPage(f segmentFooter) [FooterSize]byte {
	var page [FooterSize]byte
	copy(page[0:4], footerMagic[:])
	binary.LittleEndian.PutUint32(page[4:8], FormatVersion)
	binary.LittleEndian.PutUint64(page[8:16], f.SegmentID)
	binary.LittleEndian.PutUint64(page[16:24], f.RecordCount)
	binary.LittleEndian.PutUint64(page[24:32], f.ValidEndOff)
	binary.LittleEndian.PutUint64(page[32:40], f.MinWALSeq)
	binary.LittleEndian.PutUint64(page[40:48], f.MaxWALSeq)
	binary.LittleEndian.PutUint32(page[48:52], f.FullFileCRC32C)
	crc := crc32.Checksum(page[0:60], crc32cTable)
	binary.LittleEndian.PutUint32(page[60:64], crc)
	return page
}

func hasFooterMagic(page []byte) bool {
	return len(page) >= FooterSize &&
		page[0] == footerMagic[0] &&
		page[1] == footerMagic[1] &&
		page[2] == footerMagic[2] &&
		page[3] == footerMagic[3]
}

// hasPlausibleFooterStructure reports whether a page starting with "CFTR"
// looks like a genuine sealed-segment footer (matching FormatVersion/SegmentID,
// a single-bit flip in FormatVersion or SegmentID, a bitflip in trailing
// padding, or a valid footer swapped from another segment) rather than
// arbitrary torn user payload bytes that happened to begin with "CFTR" at a
// 4 KiB page boundary.
func hasPlausibleFooterStructure(page []byte, segID uint64, footerOff uint64) bool {
	if len(page) < FooterSize || !hasFooterMagic(page) {
		return false
	}
	ver := binary.LittleEndian.Uint32(page[4:8])
	pageSegID := binary.LittleEndian.Uint64(page[8:16])
	pageCRC := binary.LittleEndian.Uint32(page[60:64])
	crcValid := crc32.Checksum(page[0:60], crc32cTable) == pageCRC
	padZero := isAllZero(page[FooterPayloadSize:FooterSize])

	// (a) Exact FormatVersion + SegmentID with zeroed padding (bitflip in
	// fields 16..63) or intact 60-byte CRC (bitflip in trailing padding).
	if ver == FormatVersion && pageSegID == segID && (padZero || crcValid) {
		return true
	}
	if !padZero {
		return false
	}
	// (c) Any valid swapped footer from another segment (regardless of size).
	if crcValid {
		return true
	}
	// (b) Single-bit flip in FormatVersion (bytes 4..7) or SegmentID
	// (bytes 8..15), or same-size swapped footer with a bitflip.
	validEnd := binary.LittleEndian.Uint64(page[24:32])
	return pageCRC != 0 &&
		validEnd >= HeaderSize &&
		validEnd <= footerOff &&
		alignUpU64(validEnd, PageSize) == footerOff &&
		(ver == FormatVersion || pageSegID == segID)
}

// looksLikeCorruptFooter detects a bitflip in the footer magic itself on a
// sealed segment where the remaining footer payload fields match the segment.
func looksLikeCorruptFooter(page []byte, segID uint64, footerOff uint64) bool {
	if len(page) < FooterSize {
		return false
	}
	if binary.LittleEndian.Uint32(page[4:8]) != FormatVersion {
		return false
	}
	if binary.LittleEndian.Uint64(page[8:16]) != segID {
		return false
	}
	validEnd := binary.LittleEndian.Uint64(page[24:32])
	if validEnd < HeaderSize || validEnd > footerOff || alignUpU64(validEnd, PageSize) != footerOff {
		return false
	}
	if binary.LittleEndian.Uint32(page[60:64]) == 0 {
		return false
	}
	return isAllZero(page[FooterPayloadSize:FooterSize])
}

func decodeFooterPage(page []byte) (segmentFooter, error) {
	if len(page) < FooterSize {
		return segmentFooter{}, fmt.Errorf("%w: short footer (%d bytes)", ErrCorruptSegment, len(page))
	}
	if !hasFooterMagic(page) {
		return segmentFooter{}, fmt.Errorf("%w: bad footer magic", ErrCorruptSegment)
	}
	ver := binary.LittleEndian.Uint32(page[4:8])
	if ver != FormatVersion {
		return segmentFooter{}, fmt.Errorf("%w: unsupported footer version %d", ErrCorruptSegment, ver)
	}
	wantCRC := binary.LittleEndian.Uint32(page[60:64])
	gotCRC := crc32.Checksum(page[0:60], crc32cTable)
	if wantCRC != gotCRC {
		return segmentFooter{}, fmt.Errorf("%w: footer crc mismatch (want=%#x got=%#x)", ErrCorruptSegment, wantCRC, gotCRC)
	}
	if !isAllZero(page[FooterPayloadSize:FooterSize]) {
		return segmentFooter{}, fmt.Errorf("%w: non-zero footer padding", ErrCorruptSegment)
	}
	return segmentFooter{
		Version:        ver,
		SegmentID:      binary.LittleEndian.Uint64(page[8:16]),
		RecordCount:    binary.LittleEndian.Uint64(page[16:24]),
		ValidEndOff:    binary.LittleEndian.Uint64(page[24:32]),
		MinWALSeq:      binary.LittleEndian.Uint64(page[32:40]),
		MaxWALSeq:      binary.LittleEndian.Uint64(page[40:48]),
		FullFileCRC32C: binary.LittleEndian.Uint32(page[48:52]),
	}, nil
}

func recordLocationPrefix(segID uint64, offset uint32) [12]byte {
	var loc [12]byte
	binary.BigEndian.PutUint64(loc[0:8], segID)
	binary.BigEndian.PutUint32(loc[8:12], offset)
	return loc
}

func encodeRecordInto(dst []byte, segID uint64, offset uint32, walSeq uint64, flags uint32, meta, payload []byte) (payloadCRC uint32) {
	recLen := uint32(RecordHeaderSize + len(meta) + len(payload))
	payloadCRC = crc32.Checksum(payload, crc32cTable)

	binary.LittleEndian.PutUint32(dst[0:4], RecordMagic)
	binary.LittleEndian.PutUint32(dst[4:8], recLen)
	binary.LittleEndian.PutUint32(dst[8:12], uint32(len(meta)))
	binary.LittleEndian.PutUint32(dst[12:16], flags)
	binary.LittleEndian.PutUint64(dst[16:24], walSeq)
	binary.LittleEndian.PutUint32(dst[24:28], payloadCRC)

	copy(dst[RecordHeaderSize:RecordHeaderSize+len(meta)], meta)
	copy(dst[RecordHeaderSize+len(meta):recLen], payload)

	loc := recordLocationPrefix(segID, offset)
	recCRC := crc32.Update(0, crc32cTable, loc[:])
	recCRC = crc32.Update(recCRC, crc32cTable, dst[0:28])
	recCRC = crc32.Update(recCRC, crc32cTable, dst[RecordHeaderSize:recLen])
	binary.LittleEndian.PutUint32(dst[28:32], recCRC)
	return payloadCRC
}

func decodeRecordHeader(b []byte) recordHeader {
	return recordHeader{
		Magic:         binary.LittleEndian.Uint32(b[0:4]),
		RecordLen:     binary.LittleEndian.Uint32(b[4:8]),
		MetaLen:       binary.LittleEndian.Uint32(b[8:12]),
		Flags:         binary.LittleEndian.Uint32(b[12:16]),
		WALSeq:        binary.LittleEndian.Uint64(b[16:24]),
		PayloadCRC32C: binary.LittleEndian.Uint32(b[24:28]),
		RecordCRC32C:  binary.LittleEndian.Uint32(b[28:32]),
	}
}

func decodeAndVerifyRecord(raw []byte, segID uint64, offset uint32) (Record, error) {
	if len(raw) < RecordHeaderSize {
		return Record{}, fmt.Errorf("%w: short record (%d bytes)", ErrCorruptRecord, len(raw))
	}
	hdr := decodeRecordHeader(raw[:RecordHeaderSize])
	if hdr.Magic != RecordMagic {
		return Record{}, fmt.Errorf("%w: bad record magic %#x", ErrCorruptRecord, hdr.Magic)
	}
	if hdr.RecordLen < RecordHeaderSize || int(hdr.RecordLen) != len(raw) {
		return Record{}, fmt.Errorf("%w: record length mismatch (hdr=%d raw=%d)", ErrCorruptRecord, hdr.RecordLen, len(raw))
	}
	if uint64(RecordHeaderSize)+uint64(hdr.MetaLen) > uint64(hdr.RecordLen) {
		return Record{}, fmt.Errorf("%w: meta length %d exceeds record length %d", ErrCorruptRecord, hdr.MetaLen, hdr.RecordLen)
	}
	metaStart := RecordHeaderSize
	metaEnd := metaStart + int(hdr.MetaLen)
	metaBytes := raw[metaStart:metaEnd]
	payloadBytes := raw[metaEnd:hdr.RecordLen]

	loc := recordLocationPrefix(segID, offset)
	gotRecCRC := crc32.Update(0, crc32cTable, loc[:])
	gotRecCRC = crc32.Update(gotRecCRC, crc32cTable, raw[0:28])
	gotRecCRC = crc32.Update(gotRecCRC, crc32cTable, raw[RecordHeaderSize:hdr.RecordLen])
	if gotRecCRC != hdr.RecordCRC32C {
		return Record{}, fmt.Errorf("%w: record crc mismatch (want=%#x got=%#x)", ErrCorruptRecord, hdr.RecordCRC32C, gotRecCRC)
	}
	gotPayloadCRC := crc32.Checksum(payloadBytes, crc32cTable)
	if gotPayloadCRC != hdr.PayloadCRC32C {
		return Record{}, fmt.Errorf("%w: payload crc mismatch (want=%#x got=%#x)", ErrCorruptRecord, hdr.PayloadCRC32C, gotPayloadCRC)
	}

	var metaCopy, payloadCopy []byte
	if len(metaBytes) > 0 {
		metaCopy = make([]byte, len(metaBytes))
		copy(metaCopy, metaBytes)
	}
	if len(payloadBytes) > 0 {
		payloadCopy = make([]byte, len(payloadBytes))
		copy(payloadCopy, payloadBytes)
	}
	return Record{
		Ref: PayloadRef{
			SegmentID: segID,
			Offset:    offset,
			Length:    hdr.RecordLen,
			CRC32C:    hdr.PayloadCRC32C,
		},
		WALSeq:  hdr.WALSeq,
		Flags:   hdr.Flags,
		Meta:    metaCopy,
		Payload: payloadCopy,
	}, nil
}
