// Package cold implements the 4 MiB O_DIRECT-aligned cold write-block storage
// tier for record storage, supporting NormalRun (<=256 KiB) and Manifest +
// multi-block spanned Jumbo/DeltaSegment layouts (up to 32 MiB runs, 16 MiB
// single-step cap), variable trailing block footers, unsealed-block forward
// scan crash recovery, P99.9-safe defragmentation with DeltaSegment
// back-pointers, and per-block Tombstone GC accounting.
package cold

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"

	"github.com/oklog/ulid/v2"
)

const (
	// PageSize is the 4 KiB O_DIRECT alignment unit for every Pread and Pwrite.
	PageSize = 4096
	// BlockPages is the number of 4 KiB pages in a 4 MiB block.
	BlockPages = 1024
	// BlockSize is the 4 MiB write-block size (1024 * 4 KiB).
	BlockSize = BlockPages * PageSize
	// JumboUsableBytes is the payload capacity of a 4 MiB Jumbo block after Page 0.
	JumboUsableBytes = BlockSize - PageSize // 4,190,208 B

	// NormalRunMaxBytes is the maximum serialized record size for Layout 1
	// (single contiguous RecNormalRun). Runs above this use Layout 2 (Manifest).
	NormalRunMaxBytes = 256 << 10 // 256 KiB
	// MaxStepBytes is the hard single-step payload cap stored inline in cold
	// blocks. Steps larger than 16 MiB must be stored out-of-band (WiscKey).
	MaxStepBytes = 16 << 20 // 16 MiB
	// MaxRunBytes is the maximum aggregate run payload size.
	MaxRunBytes = 32 << 20 // 32 MiB

	// MaxSegmentsPerManifest is the maximum number of SegmentTable entries
	// (indices 0..254; index 255 / 0xFF is reserved for EventsInlineSegIdx).
	MaxSegmentsPerManifest = 255

	// InlineEventsThreshold is the threshold above which a Manifest run stores
	// EventsBytes in a dedicated Jumbo segment rather than inline in Manifest.
	InlineEventsThreshold = 64 << 10

	// SleeperForceDefragAgeSec is the 14-day age threshold after which sealed
	// blocks with <95% live bytes are force-defragged so 366-day sleepers never
	// pin tombstones indefinitely.
	SleeperForceDefragAgeSec = 14 * 86400

	// FormatVersion is the on-disk format version for block headers, trailers,
	// needle headers, and manifest headers.
	FormatVersion uint16 = 2

	// BlockHeaderSize is the serialized header payload at the start of Page 0.
	BlockHeaderSize = 60
	// SummarySize is the fixed 16-byte size of the Summary in every record
	// header and footer entry.
	SummarySize = 16
	// RecordHeaderSize is the fixed 72-byte self-delimiting frame header (8-byte
	// aligned).  56 bytes of fields come before the 16-byte Summary.
	RecordHeaderSize = 56 + SummarySize
	// FooterEntrySize is the fixed 44-byte trailing footer index entry (fitting
	// 93 entries per 4 KiB footer page).  28 bytes of fields come before the
	// 16-byte Summary.
	FooterEntrySize = 28 + SummarySize
	// BlockTrailerSize is the fixed 64-byte trailer at the end of Page 1023.
	BlockTrailerSize = 64
	// NeedleHeaderSize is the fixed 64-byte Layout 1 header after RecordHeader.
	NeedleHeaderSize = 64
	// ManifestHeaderSize is the fixed 64-byte Layout 2 header after RecordHeader.
	ManifestHeaderSize = 64
	// SegmentEntrySize is the fixed 16-byte Manifest SegmentTable entry.
	SegmentEntrySize = 16
	// StepDirEntrySize is the fixed 24-byte sorted StepDir entry.
	StepDirEntrySize = 24
	// TombstoneEntrySize is the fixed 32-byte Tombstone record entry.
	TombstoneEntrySize = 32

	// MaxBlockID is the 20-bit maximum block ID (1,048,575 = 4 TiB).
	MaxBlockID = (1 << 20) - 1
	// MaxBlockGen is the 23-bit block generation mask embedded in ColdLoc.
	MaxBlockGen = (1 << 23) - 1
	// MaxSegmentEpoch is the 56-bit block epoch mask stored in SegmentEntry.
	MaxSegmentEpoch = (uint64(1) << 56) - 1
)

// On-disk magic signatures.
var (
	blockMagic   = [4]byte{'I', 'C', 'L', 'D'}
	recordMagic  = [4]byte{'I', 'R', 'E', 'C'}
	trailerMagic = [4]byte{'I', 'F', 'T', 'R'}
)

// BlockHeader flags (Page 0).
const (
	FlagBlockSealed uint16 = 1 << 0
	FlagBlockJumbo  uint16 = 1 << 1
)

// RecordType identifies the self-delimiting record kind inside standard blocks.
type RecordType uint8

const (
	RecNormalRun      RecordType = 1
	RecManifest       RecordType = 2
	RecDeltaSegment   RecordType = 3
	RecTombstoneBatch RecordType = 4
)

// SegmentEntry flags stored in the top 8 bits of SegmentEntry.FlagsAndEpoch.
const (
	SegFlagJumbo    uint8 = 1 << 0
	SegFlagDelta    uint8 = 1 << 1
	SegFlagSpanCont uint8 = 1 << 2
)

// Sentinel errors returned by pkg/experimental/statestore/record/engine/cold.
var (
	// ErrColdHalted is latched on any Fdatasync or SyncDir error (Linux fsyncgate
	// semantics: never retry Fdatasync after dirty pages may have been dropped).
	ErrColdHalted = errors.New("cold: store halted after sync failure")
	// ErrStoreClosed is returned when operating on a closed cold store.
	ErrStoreClosed = sys.ErrIOPoolClosed
	// ErrInvalidColdLoc is returned when a ColdLoc is zero or references an
	// out-of-range block/page or stale block generation.
	ErrInvalidColdLoc = errors.New("cold: invalid or stale cold location")
	// ErrBlockDefragging is returned when attempting to pin a block currently
	// undergoing defragmentation; it wraps ErrInvalidColdLoc so retry loops
	// treat it uniformly.
	ErrBlockDefragging = fmt.Errorf("%w: block is defragging", ErrInvalidColdLoc)
	// ErrDefragAborted is returned by DefragOneBlock when a concurrent update
	// or pin prevented safe recycling of the target block (restored to sealed).
	ErrDefragAborted = errors.New("cold: defragmentation aborted due to concurrent update")
	// ErrCorruptData is returned when a magic check, framing bound, or CRC32C
	// verification fails.
	ErrCorruptData = errors.New("cold: corrupt on-disk data")
	// ErrStepTooLarge is returned when a single step exceeds MaxStepBytes (16 MiB).
	ErrStepTooLarge = errors.New("cold: step exceeds 16 MiB hard cap")
	// ErrRunTooLarge is returned when a run exceeds MaxRunBytes or block limits.
	ErrRunTooLarge = errors.New("cold: run exceeds maximum supported size")
	// ErrNoEligibleBlock is returned by DefragOneBlock when no sealed block
	// meets the defragmentation eligibility criteria.
	ErrNoEligibleBlock = errors.New("cold: no block eligible for defragmentation")
	// ErrBlockLimitReached is returned when the 20-bit block ID space is exhausted.
	ErrBlockLimitReached = errors.New("cold: block ID limit reached")
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

func crc32c(b []byte) uint32 {
	return crc32.Checksum(b, crc32cTable)
}

func alignUpPage(n int) int {
	if n <= 0 {
		return PageSize
	}
	return (n + PageSize - 1) &^ (PageSize - 1)
}

func alignUpPage64(n uint64) uint64 {
	if n == 0 {
		return PageSize
	}
	return (n + PageSize - 1) &^ uint64(PageSize-1)
}

func pagesForBytes(n int) uint16 {
	return uint16(alignUpPage(n) / PageSize)
}

// footerPagesForEntries returns the number of trailing 4 KiB pages required to
// store entryCount FooterEntries plus the 64-byte BlockTrailer.
func footerPagesForEntries(entryCount int) uint16 {
	total := entryCount*FooterEntrySize + BlockTrailerSize
	return uint16((total + PageSize - 1) / PageSize)
}

func blockFileName(blockID uint32) string {
	return fmt.Sprintf("blk-%06d.dat", blockID)
}

func parseBlockFileName(name string) (uint32, bool) {
	if !strings.HasPrefix(name, "blk-") || !strings.HasSuffix(name, ".dat") {
		return 0, false
	}
	mid := name[len("blk-") : len(name)-len(".dat")]
	if len(mid) == 0 {
		return 0, false
	}
	v, err := strconv.ParseUint(mid, 10, 32)
	if err != nil || v > MaxBlockID {
		return 0, false
	}
	return uint32(v), true
}

// ColdLoc packs a cold record address into 64 bits:
//
//	[blockID:20][pageOff:10][pageCnt:10][isManifest:1][blockGen:23]
type ColdLoc uint64

// EncodeColdLoc encodes a cold record location into a 64-bit ColdLoc.
func EncodeColdLoc(blockID uint32, pageOff, pageCnt uint16, isManifest bool, blockGen uint32) ColdLoc {
	var manifestBit uint64
	if isManifest {
		manifestBit = 1
	}
	return ColdLoc(
		(uint64(blockID&MaxBlockID) << 44) |
			(uint64(pageOff&0x3FF) << 34) |
			(uint64(pageCnt&0x3FF) << 24) |
			(manifestBit << 23) |
			uint64(blockGen&MaxBlockGen),
	)
}

// DecodeColdLoc unpacks a 64-bit ColdLoc into its constituent fields.
func DecodeColdLoc(loc ColdLoc) (blockID uint32, pageOff, pageCnt uint16, isManifest bool, blockGen uint32) {
	v := uint64(loc)
	blockID = uint32((v >> 44) & MaxBlockID)
	pageOff = uint16((v >> 34) & 0x3FF)
	pageCnt = uint16((v >> 24) & 0x3FF)
	isManifest = ((v >> 23) & 1) == 1
	blockGen = uint32(v & MaxBlockGen)
	return
}

// IsZero reports whether loc is the unset zero value.
func (loc ColdLoc) IsZero() bool { return loc == 0 }

// BlockID extracts the 20-bit block ID.
func (loc ColdLoc) BlockID() uint32 { return uint32((uint64(loc) >> 44) & MaxBlockID) }

// PageOff extracts the 10-bit starting page offset within the block.
func (loc ColdLoc) PageOff() uint16 { return uint16((uint64(loc) >> 34) & 0x3FF) }

// PageCnt extracts the 10-bit record length in 4 KiB pages.
func (loc ColdLoc) PageCnt() uint16 { return uint16((uint64(loc) >> 24) & 0x3FF) }

// IsManifest reports whether this ColdLoc addresses a Layout 2 Manifest record.
func (loc ColdLoc) IsManifest() bool { return ((uint64(loc) >> 23) & 1) == 1 }

// BlockGen extracts the 23-bit block generation tag.
func (loc ColdLoc) BlockGen() uint32 { return uint32(uint64(loc) & MaxBlockGen) }

func epochToBlockGen(epoch uint64) uint32 {
	return uint32(epoch & MaxBlockGen)
}

// BlockHeader is stored at the start of Page 0 of every 4 MiB block file.
type BlockHeader struct {
	Version       uint16
	Flags         uint16
	BlockID       uint32
	BlockEpoch    uint64
	CreatedSec    uint32
	RunID         ulid.ULID // Jumbo blocks only
	Generation    uint32    // Jumbo blocks only
	StepSpanSeq   uint16    // Jumbo blocks only (0-based span index)
	StepSpanCount uint16    // Jumbo blocks only (total blocks in span)
	PayloadLen    uint32    // Jumbo blocks only (payload bytes in Pages 1..1023)
	PayloadCRC32C uint32    // Jumbo blocks only (CRC32C of payload bytes)
}

// encodeBlockHeader writes h into dst[0:PageSize] (zero-filling the remainder).
func encodeBlockHeader(dst []byte, h BlockHeader) {
	clear(dst[:PageSize])
	copy(dst[0:4], blockMagic[:])
	ver := h.Version
	if ver == 0 {
		ver = FormatVersion
	}
	binary.LittleEndian.PutUint16(dst[4:6], ver)
	binary.LittleEndian.PutUint16(dst[6:8], h.Flags)
	binary.LittleEndian.PutUint32(dst[8:12], h.BlockID)
	binary.LittleEndian.PutUint64(dst[12:20], h.BlockEpoch)
	binary.LittleEndian.PutUint32(dst[20:24], h.CreatedSec)
	copy(dst[24:40], h.RunID[:])
	binary.LittleEndian.PutUint32(dst[40:44], h.Generation)
	binary.LittleEndian.PutUint16(dst[44:46], h.StepSpanSeq)
	binary.LittleEndian.PutUint16(dst[46:48], h.StepSpanCount)
	binary.LittleEndian.PutUint32(dst[48:52], h.PayloadLen)
	binary.LittleEndian.PutUint32(dst[52:56], h.PayloadCRC32C)
	binary.LittleEndian.PutUint32(dst[56:60], crc32c(dst[0:56]))
}

func decodeBlockHeader(src []byte) (BlockHeader, error) {
	if len(src) < BlockHeaderSize {
		return BlockHeader{}, ErrCorruptData
	}
	if src[0] != blockMagic[0] || src[1] != blockMagic[1] || src[2] != blockMagic[2] || src[3] != blockMagic[3] {
		return BlockHeader{}, ErrCorruptData
	}
	wantCRC := binary.LittleEndian.Uint32(src[56:60])
	if crc32c(src[0:56]) != wantCRC {
		return BlockHeader{}, ErrCorruptData
	}
	ver := binary.LittleEndian.Uint16(src[4:6])
	if ver != FormatVersion {
		return BlockHeader{}, ErrCorruptData
	}
	var h BlockHeader
	h.Version = ver
	h.Flags = binary.LittleEndian.Uint16(src[6:8])
	h.BlockID = binary.LittleEndian.Uint32(src[8:12])
	h.BlockEpoch = binary.LittleEndian.Uint64(src[12:20])
	h.CreatedSec = binary.LittleEndian.Uint32(src[20:24])
	copy(h.RunID[:], src[24:40])
	h.Generation = binary.LittleEndian.Uint32(src[40:44])
	h.StepSpanSeq = binary.LittleEndian.Uint16(src[44:46])
	h.StepSpanCount = binary.LittleEndian.Uint16(src[46:48])
	h.PayloadLen = binary.LittleEndian.Uint32(src[48:52])
	h.PayloadCRC32C = binary.LittleEndian.Uint32(src[52:56])
	return h, nil
}

// Summary is an opaque, fixed-size description of a run that the writer of a
// RecNormalRun or RecManifest supplies, or zero when it supplies none.  the
// store keeps it in the record header and in the block footer, and Recover
// returns it from Page 0 and the footer only.  without it, a caller that needs
// fields of every run at startup reads the metadata of every run.
type Summary [SummarySize]byte

// RecordHeader is the 72-byte self-delimiting frame header at the start of
// every 4 KiB-aligned record in a standard write-block.
type RecordHeader struct {
	BlockEpoch   uint64
	PageCount    uint16
	RecordType   RecordType
	Flags        uint8
	RunID        ulid.ULID
	Generation   uint32
	PayloadLen   uint32
	RecordCRC32C uint32
	Reserved     uint32
	WriteSeq     uint64
	Summary      Summary
}

// packBatchReserved packs a coalesced multi-record Pwrite's starting page
// offset (upper 16 bits) and record count (lower 16 bits) into
// RecordHeader.Reserved (already covered by RecordCRC32C). Single-record writes
// leave Reserved == 0.
func packBatchReserved(startPage, count uint16) uint32 {
	if count == 0 {
		return 0
	}
	return (uint32(startPage) << 16) | uint32(count)
}

func unpackBatchReserved(reserved uint32) (batchFirstPage, batchCount uint16) {
	return uint16(reserved >> 16), uint16(reserved & 0xffff)
}

// encodeRecordFrame writes a RecordHeader + payload into a 4 KiB-aligned
// buffer and computes RecordCRC32C over header fields + payload.
func encodeRecordFrame(h RecordHeader, payload []byte) []byte {
	return appendRecordFrame(nil, h, payload)
}

// appendRecordFrame appends a 4 KiB-aligned record frame (zero-padded to a page
// boundary) onto dst and returns the extended slice.
func appendRecordFrame(dst []byte, h RecordHeader, payload []byte) []byte {
	totalBytes := alignUpPage(RecordHeaderSize + len(payload))
	start := len(dst)
	if cap(dst)-start < totalBytes {
		grown := make([]byte, start+totalBytes)
		copy(grown, dst)
		dst = grown
	} else {
		dst = dst[:start+totalBytes]
	}
	frame := dst[start : start+totalBytes]
	h.PageCount = uint16(totalBytes / PageSize)
	h.PayloadLen = uint32(len(payload))
	copy(frame[RecordHeaderSize:RecordHeaderSize+len(payload)], payload)
	// Zero-fill trailing page padding so reused buffers never leak stale bytes.
	clear(frame[RecordHeaderSize+len(payload):])
	stampRecordHeader(frame, h)
	return dst
}

// appendNormalRunRecordFrame encodes a Layout 1 RecNormalRun directly into the
// page-aligned frame buffer dst without allocating an intermediate payload slice.
func appendNormalRunRecordFrame(dst []byte, h RecordHeader, data *ColdRunData, payloadLen int) ([]byte, error) {
	totalBytes := alignUpPage(RecordHeaderSize + payloadLen)
	start := len(dst)
	if cap(dst)-start < totalBytes {
		grown := make([]byte, start+totalBytes)
		copy(grown, dst)
		dst = grown
	} else {
		dst = dst[:start+totalBytes]
	}
	frame := dst[start : start+totalBytes]
	h.PageCount = uint16(totalBytes / PageSize)
	h.PayloadLen = uint32(payloadLen)
	if err := encodeNormalRunPayloadInto(frame[RecordHeaderSize:RecordHeaderSize+payloadLen], data); err != nil {
		return dst[:start], err
	}
	clear(frame[RecordHeaderSize+payloadLen:])
	stampRecordHeader(frame, h)
	return dst, nil
}

// stampRecordHeader writes h into the first RecordHeaderSize bytes of buf and
// sets RecordCRC32C over the header bytes after the CRC field, the header
// bytes before it and the payload.
func stampRecordHeader(buf []byte, h RecordHeader) {
	copy(buf[0:4], recordMagic[:])
	binary.LittleEndian.PutUint64(buf[4:12], h.BlockEpoch)
	binary.LittleEndian.PutUint16(buf[12:14], h.PageCount)
	buf[14] = byte(h.RecordType)
	buf[15] = h.Flags
	copy(buf[16:32], h.RunID[:])
	binary.LittleEndian.PutUint32(buf[32:36], h.Generation)
	binary.LittleEndian.PutUint32(buf[36:40], h.PayloadLen)
	binary.LittleEndian.PutUint32(buf[44:48], h.Reserved)
	binary.LittleEndian.PutUint64(buf[48:56], h.WriteSeq)
	copy(buf[56:RecordHeaderSize], h.Summary[:])

	crc := crc32.Update(0, crc32cTable, buf[0:40])
	crc = crc32.Update(crc, crc32cTable, buf[44:RecordHeaderSize])
	crc = crc32.Update(crc, crc32cTable, buf[RecordHeaderSize:RecordHeaderSize+int(h.PayloadLen)])
	binary.LittleEndian.PutUint32(buf[40:44], crc)
}

func decodeRecordHeader(src []byte) (RecordHeader, error) {
	if len(src) < RecordHeaderSize {
		return RecordHeader{}, ErrCorruptData
	}
	if src[0] != recordMagic[0] || src[1] != recordMagic[1] || src[2] != recordMagic[2] || src[3] != recordMagic[3] {
		return RecordHeader{}, ErrCorruptData
	}
	var h RecordHeader
	h.BlockEpoch = binary.LittleEndian.Uint64(src[4:12])
	h.PageCount = binary.LittleEndian.Uint16(src[12:14])
	h.RecordType = RecordType(src[14])
	h.Flags = src[15]
	copy(h.RunID[:], src[16:32])
	h.Generation = binary.LittleEndian.Uint32(src[32:36])
	h.PayloadLen = binary.LittleEndian.Uint32(src[36:40])
	h.RecordCRC32C = binary.LittleEndian.Uint32(src[40:44])
	h.Reserved = binary.LittleEndian.Uint32(src[44:48])
	h.WriteSeq = binary.LittleEndian.Uint64(src[48:56])
	copy(h.Summary[:], src[56:RecordHeaderSize])
	if h.PageCount == 0 || int(h.PageCount) >= BlockPages {
		return RecordHeader{}, ErrCorruptData
	}
	maxPayload := uint64(h.PageCount)*PageSize - RecordHeaderSize
	if uint64(h.PayloadLen) > maxPayload {
		return RecordHeader{}, ErrCorruptData
	}
	if h.RecordType < RecNormalRun || h.RecordType > RecTombstoneBatch {
		return RecordHeader{}, ErrCorruptData
	}
	return h, nil
}

func verifyRecordFrame(frame []byte) (RecordHeader, []byte, error) {
	h, err := decodeRecordHeader(frame)
	if err != nil {
		return RecordHeader{}, nil, err
	}
	need := int(h.PageCount) * PageSize
	if len(frame) < need {
		return RecordHeader{}, nil, ErrCorruptData
	}
	crc := crc32.Update(0, crc32cTable, frame[0:40])
	crc = crc32.Update(crc, crc32cTable, frame[44:RecordHeaderSize])
	crc = crc32.Update(crc, crc32cTable, frame[RecordHeaderSize:RecordHeaderSize+int(h.PayloadLen)])
	if crc != h.RecordCRC32C {
		return RecordHeader{}, nil, ErrCorruptData
	}
	return h, frame[RecordHeaderSize : RecordHeaderSize+int(h.PayloadLen)], nil
}

// FooterEntry is the 44-byte record descriptor packed backward from Page 1023.
type FooterEntry struct {
	RunID      ulid.ULID
	PageOff    uint16
	PageCnt    uint16
	RecordType RecordType
	Flags      uint8
	Generation uint32
	Reserved   uint16
	Summary    Summary
}

func encodeFooterEntry(dst []byte, e FooterEntry) {
	copy(dst[0:16], e.RunID[:])
	binary.LittleEndian.PutUint16(dst[16:18], e.PageOff)
	binary.LittleEndian.PutUint16(dst[18:20], e.PageCnt)
	dst[20] = byte(e.RecordType)
	dst[21] = e.Flags
	binary.LittleEndian.PutUint32(dst[22:26], e.Generation)
	binary.LittleEndian.PutUint16(dst[26:28], e.Reserved)
	copy(dst[28:FooterEntrySize], e.Summary[:])
}

func decodeFooterEntry(src []byte) FooterEntry {
	var e FooterEntry
	copy(e.RunID[:], src[0:16])
	e.PageOff = binary.LittleEndian.Uint16(src[16:18])
	e.PageCnt = binary.LittleEndian.Uint16(src[18:20])
	e.RecordType = RecordType(src[20])
	e.Flags = src[21]
	e.Generation = binary.LittleEndian.Uint32(src[22:26])
	e.Reserved = binary.LittleEndian.Uint16(src[26:28])
	copy(e.Summary[:], src[28:FooterEntrySize])
	return e
}

// BlockTrailer is the fixed 64-byte trailer at offset [4032..4096) of Page 1023.
type BlockTrailer struct {
	Version         uint16
	FooterPageCount uint16
	EntryCount      uint16
	BlockEpoch      uint64
	FooterCRC32C    uint32
	MaxWriteSeq     uint64
}

// encodeFooterPages builds the contiguous FooterPageCount*PageSize buffer
// containing all FooterEntries right before the 64-byte BlockTrailer at the end
// of Page 1023.
func encodeFooterPages(entries []FooterEntry, blockEpoch uint64, maxWriteSeq uint64) ([]byte, uint16) {
	footerPages := footerPagesForEntries(len(entries))
	buf := make([]byte, int(footerPages)*PageSize)
	trailerOff := len(buf) - BlockTrailerSize
	entriesBytes := len(entries) * FooterEntrySize
	entriesOff := trailerOff - entriesBytes

	for i, e := range entries {
		encodeFooterEntry(buf[entriesOff+i*FooterEntrySize:], e)
	}
	footerCRC := crc32c(buf[entriesOff:trailerOff])

	tr := buf[trailerOff:]
	copy(tr[0:4], trailerMagic[:])
	binary.LittleEndian.PutUint16(tr[4:6], FormatVersion)
	binary.LittleEndian.PutUint16(tr[6:8], footerPages)
	binary.LittleEndian.PutUint16(tr[8:10], uint16(len(entries)))
	// tr[10:16] reserved zeros
	binary.LittleEndian.PutUint64(tr[16:24], blockEpoch)
	binary.LittleEndian.PutUint32(tr[24:28], footerCRC)
	binary.LittleEndian.PutUint64(tr[32:40], maxWriteSeq)
	trCRC := crc32.Update(0, crc32cTable, tr[0:28])
	trCRC = crc32.Update(trCRC, crc32cTable, tr[32:BlockTrailerSize])
	binary.LittleEndian.PutUint32(tr[28:32], trCRC)
	return buf, footerPages
}

func decodeBlockTrailer(page1023 []byte) (BlockTrailer, error) {
	if len(page1023) < PageSize {
		return BlockTrailer{}, ErrCorruptData
	}
	tr := page1023[PageSize-BlockTrailerSize:]
	if tr[0] != trailerMagic[0] || tr[1] != trailerMagic[1] || tr[2] != trailerMagic[2] || tr[3] != trailerMagic[3] {
		return BlockTrailer{}, ErrCorruptData
	}
	wantCRC := binary.LittleEndian.Uint32(tr[28:32])
	gotCRC := crc32.Update(0, crc32cTable, tr[0:28])
	gotCRC = crc32.Update(gotCRC, crc32cTable, tr[32:BlockTrailerSize])
	if gotCRC != wantCRC {
		return BlockTrailer{}, ErrCorruptData
	}
	ver := binary.LittleEndian.Uint16(tr[4:6])
	if ver != FormatVersion {
		return BlockTrailer{}, ErrCorruptData
	}
	var bt BlockTrailer
	bt.Version = ver
	bt.FooterPageCount = binary.LittleEndian.Uint16(tr[6:8])
	bt.EntryCount = binary.LittleEndian.Uint16(tr[8:10])
	bt.BlockEpoch = binary.LittleEndian.Uint64(tr[16:24])
	bt.FooterCRC32C = binary.LittleEndian.Uint32(tr[24:28])
	bt.MaxWriteSeq = binary.LittleEndian.Uint64(tr[32:40])
	if bt.FooterPageCount == 0 || int(bt.FooterPageCount) >= BlockPages {
		return BlockTrailer{}, ErrCorruptData
	}
	if int(bt.EntryCount)*FooterEntrySize+BlockTrailerSize > int(bt.FooterPageCount)*PageSize {
		return BlockTrailer{}, ErrCorruptData
	}
	return bt, nil
}

func decodeFooterEntries(footerBuf []byte, bt BlockTrailer) ([]FooterEntry, error) {
	return decodeFooterEntriesInto(nil, footerBuf, bt)
}

func decodeFooterEntriesInto(dst []FooterEntry, footerBuf []byte, bt BlockTrailer) ([]FooterEntry, error) {
	if len(footerBuf) != int(bt.FooterPageCount)*PageSize {
		return nil, ErrCorruptData
	}
	trailerOff := len(footerBuf) - BlockTrailerSize
	entriesBytes := int(bt.EntryCount) * FooterEntrySize
	entriesOff := trailerOff - entriesBytes
	if entriesOff < 0 {
		return nil, ErrCorruptData
	}
	if crc32c(footerBuf[entriesOff:trailerOff]) != bt.FooterCRC32C {
		return nil, ErrCorruptData
	}
	n := int(bt.EntryCount)
	var entries []FooterEntry
	if cap(dst) >= n {
		entries = dst[:n]
	} else {
		entries = make([]FooterEntry, n)
	}
	for i := range entries {
		entries[i] = decodeFooterEntry(footerBuf[entriesOff+i*FooterEntrySize:])
	}
	return entries, nil
}
