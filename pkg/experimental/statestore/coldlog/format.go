package coldlog

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"sort"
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
	// FooterPayloadSize is the encoded v1 footer payload size before zero padding.
	FooterPayloadSize = 64
	// FooterV2FixedSize is the fixed header size of a v2 footer before UserFooter bytes.
	FooterV2FixedSize = 80
	// MaxUserFooterBytes is the maximum opaque UserFooter payload stored in a v2 footer page.
	MaxUserFooterBytes = 2048
	// RecordHeaderSize is the fixed size of each record header.
	RecordHeaderSize = 32

	// metaIndexEntryFixedSize is the fixed LE prefix size per Meta Index entry:
	// Offset(4) + Length(4) + CRC32C(4) + WALSeq(8) + Flags(4) + MetaLen(4).
	metaIndexEntryFixedSize = 28

	// FormatVersion is the on-disk segment header (and v1 footer) format version.
	FormatVersion uint32 = 1
	// FooterFormatVersionV2 is the on-disk v2 segment footer format version
	// carrying the per-record Meta Index Block metadata and opaque UserFooter.
	FooterFormatVersionV2 uint32 = 2
	// RecordMagic identifies the start of a coldlog record.
	RecordMagic uint32 = 0x43524543
	// PadMagic marks an explicit sync-padding tail extending to the next 4 KiB page boundary.
	PadMagic uint32 = 0x43504144

	// SegFlagOversizedSingle marks a dedicated auto-sealed segment holding a
	// single record whose projected segment size exceeded Config.SegmentTargetBytes.
	// Stored in the CRC32C-protected 4 KiB header Page 0 Flags field.
	SegFlagOversizedSingle uint16 = 1 << 0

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

const (
	segmentsDigestFNVOffset64 uint64 = 14695981039346656037
	segmentsDigestFNVPrime64  uint64 = 1099511628211
)

func isOversizedSingle(flags uint16) bool {
	return flags&SegFlagOversizedSingle != 0
}

func fnv1aWriteBytes(h uint64, b []byte) uint64 {
	for _, c := range b {
		h ^= uint64(c)
		h *= segmentsDigestFNVPrime64
	}
	return h
}

func fnv1aWriteUint32(h uint64, v uint32) uint64 {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], v)
	return fnv1aWriteBytes(h, buf[:])
}

func fnv1aWriteUint64(h uint64, v uint64) uint64 {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	return fnv1aWriteBytes(h, buf[:])
}

// SegmentsDigest computes a deterministic non-zero 64-bit FNV-1a digest over
// all sealed segments in segs (sorted by SegmentID) so replicas fail closed if
// any sealed segment is missing or corrupt before acknowledging snapshot install.
func SegmentsDigest(segs []SegmentInfo) uint64 {
	sealed := make([]SegmentInfo, 0, len(segs))
	for _, s := range segs {
		if s.Sealed {
			sealed = append(sealed, s)
		}
	}
	sort.Slice(sealed, func(i, j int) bool { return sealed[i].SegmentID < sealed[j].SegmentID })
	h := segmentsDigestFNVOffset64
	h = fnv1aWriteUint64(h, uint64(len(sealed)))
	for _, s := range sealed {
		h = fnv1aWriteUint64(h, s.SegmentID)
		h = fnv1aWriteUint64(h, s.FileSize)
		h = fnv1aWriteUint32(h, s.FullFileCRC32C)
	}
	if h == 0 {
		h = 1
	}
	return h
}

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

// RecordMetaEntry holds one record's metadata stored in a sealed segment's
// per-record Meta Index Block.
type RecordMetaEntry struct {
	Ref    PayloadRef
	WALSeq uint64
	Flags  uint32
	Meta   []byte
}

// SealMeta exposes segment summary and per-record metadata to Config.BuildUserFooter
// immediately before a segment is sealed.
type SealMeta struct {
	SegmentID   uint64
	PartitionID uint32
	StreamKind  StreamKind
	Flags       uint16
	Epoch       uint64
	RecordCount uint64
	ValidEndOff uint64
	MinWALSeq   uint64
	MaxWALSeq   uint64
	Entries     []RecordMetaEntry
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
	MetaIndexOff   uint64
	MetaIndexLen   uint32
	UserFooter     []byte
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
	Version         uint32
	SegmentID       uint64
	RecordCount     uint64
	ValidEndOff     uint64
	MinWALSeq       uint64
	MaxWALSeq       uint64
	FullFileCRC32C  uint32
	MetaIndexOff    uint64
	MetaIndexLen    uint32
	MetaIndexCRC32C uint32
	UserFooter      []byte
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
	ver := f.Version
	if ver == 0 {
		ver = FooterFormatVersionV2
	}
	copy(page[0:4], footerMagic[:])
	binary.LittleEndian.PutUint32(page[4:8], ver)
	binary.LittleEndian.PutUint64(page[8:16], f.SegmentID)
	binary.LittleEndian.PutUint64(page[16:24], f.RecordCount)
	binary.LittleEndian.PutUint64(page[24:32], f.ValidEndOff)
	binary.LittleEndian.PutUint64(page[32:40], f.MinWALSeq)
	binary.LittleEndian.PutUint64(page[40:48], f.MaxWALSeq)
	binary.LittleEndian.PutUint32(page[48:52], f.FullFileCRC32C)
	if ver == FormatVersion {
		crc := crc32.Checksum(page[0:60], crc32cTable)
		binary.LittleEndian.PutUint32(page[60:64], crc)
		return page
	}
	assertInvariant(ver == FooterFormatVersionV2, "unsupported encode footer version")
	assertInvariant(len(f.UserFooter) <= MaxUserFooterBytes, "user footer exceeds MaxUserFooterBytes")
	binary.LittleEndian.PutUint64(page[52:60], f.MetaIndexOff)
	binary.LittleEndian.PutUint32(page[60:64], f.MetaIndexLen)
	binary.LittleEndian.PutUint32(page[64:68], f.MetaIndexCRC32C)
	binary.LittleEndian.PutUint32(page[68:72], uint32(len(f.UserFooter)))
	binary.LittleEndian.PutUint32(page[72:76], 0) // Reserved
	if len(f.UserFooter) > 0 {
		copy(page[FooterV2FixedSize:FooterV2FixedSize+len(f.UserFooter)], f.UserFooter)
	}
	crc := crc32.Update(0, crc32cTable, page[0:76])
	crc = crc32.Update(crc, crc32cTable, page[FooterV2FixedSize:FooterV2FixedSize+len(f.UserFooter)])
	binary.LittleEndian.PutUint32(page[76:80], crc)
	return page
}

func hasFooterMagic(page []byte) bool {
	return len(page) >= FooterSize &&
		page[0] == footerMagic[0] &&
		page[1] == footerMagic[1] &&
		page[2] == footerMagic[2] &&
		page[3] == footerMagic[3]
}

func v2FooterLayoutMatches(validEnd, metaOff uint64, metaLen uint32, footerOff uint64) bool {
	if validEnd < HeaderSize || validEnd > footerOff {
		return false
	}
	if metaLen == 0 {
		return metaOff == 0 && alignUpU64(validEnd, PageSize) == footerOff
	}
	wantMetaOff := alignUpU64(validEnd, PageSize)
	if metaOff != wantMetaOff {
		return false
	}
	metaEnd := metaOff + uint64(metaLen)
	return metaEnd >= metaOff && metaEnd <= footerOff && alignUpU64(metaEnd, PageSize) == footerOff
}

// hasPlausibleFooterStructure reports whether a page starting with "CFTR"
// looks like a genuine sealed-segment footer (v1 or v2: matching Version/SegmentID,
// a single-bit flip in Version or SegmentID, a bitflip in trailing padding, or
// a valid footer swapped from another segment) rather than arbitrary torn user
// payload bytes that happened to begin with "CFTR" at a 4 KiB page boundary.
func hasPlausibleFooterStructure(page []byte, segID uint64, footerOff uint64) bool {
	if len(page) < FooterSize || !hasFooterMagic(page) {
		return false
	}
	ver := binary.LittleEndian.Uint32(page[4:8])
	pageSegID := binary.LittleEndian.Uint64(page[8:16])
	validEnd := binary.LittleEndian.Uint64(page[24:32])

	// v1 footer structure check.
	crcV1 := binary.LittleEndian.Uint32(page[60:64])
	crcValidV1 := crc32.Checksum(page[0:60], crc32cTable) == crcV1
	padZeroV1 := isAllZero(page[FooterPayloadSize:FooterSize])
	if ver == FormatVersion && pageSegID == segID && (padZeroV1 || crcValidV1) {
		return true
	}
	if padZeroV1 && crcValidV1 {
		return true
	}
	if padZeroV1 && crcV1 != 0 &&
		validEnd >= HeaderSize &&
		validEnd <= footerOff &&
		alignUpU64(validEnd, PageSize) == footerOff &&
		(ver == FormatVersion || pageSegID == segID) {
		return true
	}

	// v2 footer structure check.
	metaOff := binary.LittleEndian.Uint64(page[52:60])
	metaLen := binary.LittleEndian.Uint32(page[60:64])
	userLen := binary.LittleEndian.Uint32(page[68:72])
	crcV2 := binary.LittleEndian.Uint32(page[76:80])
	// Bytes [FooterV2FixedSize+MaxUserFooterBytes : FooterSize) are always zero
	// in every valid v2 footer regardless of UserFooterLen (and even if
	// UserFooterLen itself suffered a bitflip).
	tailZeroV2 := isAllZero(page[FooterV2FixedSize+MaxUserFooterBytes : FooterSize])
	var padZeroV2, crcValidV2 bool
	if userLen <= MaxUserFooterBytes {
		padStart := FooterV2FixedSize + int(userLen)
		padZeroV2 = isAllZero(page[padStart:FooterSize])
		c := crc32.Update(0, crc32cTable, page[0:76])
		c = crc32.Update(c, crc32cTable, page[FooterV2FixedSize:padStart])
		crcValidV2 = c == crcV2
	}
	// (a) Exact v2 Version + SegmentID with zeroed v2 tail (catches bitflips in
	// any fixed field, UserFooterLen, or UserFooter) or intact v2 CRC (catches
	// bitflips in trailing zero padding).
	if ver == FooterFormatVersionV2 && pageSegID == segID && (tailZeroV2 || crcValidV2) {
		return true
	}
	// (c) Any valid swapped v2 footer from another segment (regardless of size).
	if padZeroV2 && crcValidV2 {
		return true
	}
	// (b) Single-bit flip in Version (bytes 4..7) or SegmentID (bytes 8..15), or
	// same-size swapped v2 footer with a bitflip.
	if padZeroV2 && crcV2 != 0 &&
		v2FooterLayoutMatches(validEnd, metaOff, metaLen, footerOff) &&
		(ver == FooterFormatVersionV2 || pageSegID == segID) {
		return true
	}
	return false
}

// looksLikeCorruptFooter detects a bitflip in the footer magic itself on a
// sealed segment (v1 or v2) where the remaining footer payload fields match the segment.
func looksLikeCorruptFooter(page []byte, segID uint64, footerOff uint64) bool {
	if len(page) < FooterSize {
		return false
	}
	ver := binary.LittleEndian.Uint32(page[4:8])
	if binary.LittleEndian.Uint64(page[8:16]) != segID {
		return false
	}
	validEnd := binary.LittleEndian.Uint64(page[24:32])
	switch ver {
	case FormatVersion:
		if validEnd < HeaderSize || validEnd > footerOff || alignUpU64(validEnd, PageSize) != footerOff {
			return false
		}
		if binary.LittleEndian.Uint32(page[60:64]) == 0 {
			return false
		}
		return isAllZero(page[FooterPayloadSize:FooterSize])
	case FooterFormatVersionV2:
		metaOff := binary.LittleEndian.Uint64(page[52:60])
		metaLen := binary.LittleEndian.Uint32(page[60:64])
		userLen := binary.LittleEndian.Uint32(page[68:72])
		if userLen > MaxUserFooterBytes {
			return false
		}
		if !v2FooterLayoutMatches(validEnd, metaOff, metaLen, footerOff) {
			return false
		}
		if binary.LittleEndian.Uint32(page[76:80]) == 0 {
			return false
		}
		return isAllZero(page[FooterV2FixedSize+int(userLen) : FooterSize])
	default:
		return false
	}
}

func decodeFooterPage(page []byte) (segmentFooter, error) {
	if len(page) < FooterSize {
		return segmentFooter{}, fmt.Errorf("%w: short footer (%d bytes)", ErrCorruptSegment, len(page))
	}
	if !hasFooterMagic(page) {
		return segmentFooter{}, fmt.Errorf("%w: bad footer magic", ErrCorruptSegment)
	}
	ver := binary.LittleEndian.Uint32(page[4:8])
	switch ver {
	case FormatVersion:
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
	case FooterFormatVersionV2:
		metaOff := binary.LittleEndian.Uint64(page[52:60])
		metaLen := binary.LittleEndian.Uint32(page[60:64])
		metaCRC := binary.LittleEndian.Uint32(page[64:68])
		userLen := binary.LittleEndian.Uint32(page[68:72])
		if userLen > MaxUserFooterBytes {
			return segmentFooter{}, fmt.Errorf("%w: user footer length %d exceeds max %d", ErrCorruptSegment, userLen, MaxUserFooterBytes)
		}
		reserved := binary.LittleEndian.Uint32(page[72:76])
		if reserved != 0 {
			return segmentFooter{}, fmt.Errorf("%w: non-zero v2 footer reserved field %#x", ErrCorruptSegment, reserved)
		}
		wantCRC := binary.LittleEndian.Uint32(page[76:80])
		padStart := FooterV2FixedSize + int(userLen)
		gotCRC := crc32.Update(0, crc32cTable, page[0:76])
		gotCRC = crc32.Update(gotCRC, crc32cTable, page[FooterV2FixedSize:padStart])
		if wantCRC != gotCRC {
			return segmentFooter{}, fmt.Errorf("%w: v2 footer crc mismatch (want=%#x got=%#x)", ErrCorruptSegment, wantCRC, gotCRC)
		}
		if !isAllZero(page[padStart:FooterSize]) {
			return segmentFooter{}, fmt.Errorf("%w: non-zero v2 footer padding", ErrCorruptSegment)
		}
		if metaLen == 0 && (metaOff != 0 || metaCRC != 0) {
			return segmentFooter{}, fmt.Errorf("%w: zero metaIndexLen with non-zero off=%d crc=%#x", ErrCorruptSegment, metaOff, metaCRC)
		}
		var userFooter []byte
		if userLen > 0 {
			userFooter = make([]byte, userLen)
			copy(userFooter, page[FooterV2FixedSize:padStart])
		}
		return segmentFooter{
			Version:         ver,
			SegmentID:       binary.LittleEndian.Uint64(page[8:16]),
			RecordCount:     binary.LittleEndian.Uint64(page[16:24]),
			ValidEndOff:     binary.LittleEndian.Uint64(page[24:32]),
			MinWALSeq:       binary.LittleEndian.Uint64(page[32:40]),
			MaxWALSeq:       binary.LittleEndian.Uint64(page[40:48]),
			FullFileCRC32C:  binary.LittleEndian.Uint32(page[48:52]),
			MetaIndexOff:    metaOff,
			MetaIndexLen:    metaLen,
			MetaIndexCRC32C: metaCRC,
			UserFooter:      userFooter,
		}, nil
	default:
		return segmentFooter{}, fmt.Errorf("%w: unsupported footer version %d", ErrCorruptSegment, ver)
	}
}

func appendRecordMetaEntry(dst []byte, offset, length, payloadCRC uint32, walSeq uint64, flags uint32, meta []byte) []byte {
	var hdr [metaIndexEntryFixedSize]byte
	binary.LittleEndian.PutUint32(hdr[0:4], offset)
	binary.LittleEndian.PutUint32(hdr[4:8], length)
	binary.LittleEndian.PutUint32(hdr[8:12], payloadCRC)
	binary.LittleEndian.PutUint64(hdr[12:20], walSeq)
	binary.LittleEndian.PutUint32(hdr[20:24], flags)
	binary.LittleEndian.PutUint32(hdr[24:28], uint32(len(meta)))
	dst = append(dst, hdr[:]...)
	if len(meta) > 0 {
		dst = append(dst, meta...)
	}
	return dst
}

func decodeRecordMetaEntries(raw []byte, segID uint64, expectedCount uint64, validEndOff uint64) ([]RecordMetaEntry, error) {
	if expectedCount == 0 {
		if len(raw) != 0 {
			return nil, fmt.Errorf("%w: segment %d meta index non-empty (%d bytes) for 0 records", ErrCorruptSegment, segID, len(raw))
		}
		return nil, nil
	}
	if uint64(len(raw))/metaIndexEntryFixedSize < expectedCount {
		return nil, fmt.Errorf("%w: segment %d meta index too short (%d bytes for %d records)", ErrCorruptSegment, segID, len(raw), expectedCount)
	}
	entries := make([]RecordMetaEntry, 0, expectedCount)
	pos := 0
	for pos < len(raw) {
		if len(raw)-pos < metaIndexEntryFixedSize {
			return nil, fmt.Errorf("%w: segment %d truncated meta index entry at %d", ErrCorruptSegment, segID, pos)
		}
		offset := binary.LittleEndian.Uint32(raw[pos : pos+4])
		length := binary.LittleEndian.Uint32(raw[pos+4 : pos+8])
		crc := binary.LittleEndian.Uint32(raw[pos+8 : pos+12])
		walSeq := binary.LittleEndian.Uint64(raw[pos+12 : pos+20])
		flags := binary.LittleEndian.Uint32(raw[pos+20 : pos+24])
		metaLen := binary.LittleEndian.Uint32(raw[pos+24 : pos+28])
		pos += metaIndexEntryFixedSize

		if uint64(metaLen) > uint64(len(raw)-pos) {
			return nil, fmt.Errorf("%w: segment %d meta index entry metaLen %d exceeds remaining %d", ErrCorruptSegment, segID, metaLen, len(raw)-pos)
		}
		if uint64(offset) < HeaderSize || length < RecordHeaderSize || uint64(RecordHeaderSize)+uint64(metaLen) > uint64(length) || uint64(offset)+uint64(length) > validEndOff {
			return nil, fmt.Errorf("%w: segment %d meta index entry ref [%d,+%d) out of bounds (metaLen=%d validEndOff=%d)", ErrCorruptSegment, segID, offset, length, metaLen, validEndOff)
		}
		if uint64(len(entries)) >= expectedCount {
			return nil, fmt.Errorf("%w: segment %d meta index has more entries than recordCount %d", ErrCorruptSegment, segID, expectedCount)
		}

		var metaCopy []byte
		if metaLen > 0 {
			metaCopy = make([]byte, metaLen)
			copy(metaCopy, raw[pos:pos+int(metaLen)])
		}
		pos += int(metaLen)

		entries = append(entries, RecordMetaEntry{
			Ref: PayloadRef{
				SegmentID: segID,
				Offset:    offset,
				Length:    length,
				CRC32C:    crc,
			},
			WALSeq: walSeq,
			Flags:  flags,
			Meta:   metaCopy,
		})
	}
	if uint64(len(entries)) != expectedCount {
		return nil, fmt.Errorf("%w: segment %d meta index entry count mismatch (got=%d want=%d)", ErrCorruptSegment, segID, len(entries), expectedCount)
	}
	return entries, nil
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
