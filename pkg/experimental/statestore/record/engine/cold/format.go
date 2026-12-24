// Package cold implements the Run-policy cold storage adapter over coldlog,
// supporting NormalRun (<=256 KiB), Manifest + packed DeltaSegment + dedicated
// oversized single-record segments (up to 32 MiB runs, 16 MiB single-step cap),
// O(1) 1-Pread ReadMetadata, zero-payload-read startup recovery via coldlog v2
// Meta Index + UserFooter, off-lock defragmentation with DeltaSegment
// back-pointers, and per-segment Tombstone GC accounting.
package cold

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

const (
	// PageSize is the 4 KiB O_DIRECT alignment unit for every Pread and Pwrite.
	PageSize = coldlog.PageSize
	// BlockPages is the number of 4 KiB pages in a default 4 MiB segment.
	BlockPages = 1024
	// BlockSize is the default 4 MiB target segment size (1024 * 4 KiB).
	BlockSize = BlockPages * PageSize

	// NormalRunMaxBytes is the maximum serialized record size for Layout 1
	// (single contiguous RecNormalRun). Runs above this use Layout 2 (Manifest).
	NormalRunMaxBytes = 256 << 10 // 256 KiB
	// MaxStepBytes is the hard single-step payload cap stored inline in cold
	// segments. Steps larger than 16 MiB must be stored out-of-band (WiscKey).
	MaxStepBytes = 16 << 20 // 16 MiB
	// MaxRunBytes is the maximum aggregate run payload size.
	MaxRunBytes = 32 << 20 // 32 MiB
	// DefaultMaxRecordBytes is the default coldlog MaxRecordBytes cap (33 MiB)
	// accommodating 32 MiB runs/events + framing overhead in oversized segments.
	DefaultMaxRecordBytes uint64 = 33 << 20

	// MaxSegmentsPerManifest is the maximum number of SegmentTable entries
	// (indices 0..254; index 255 / 0xFF is reserved for EventsInlineSegIdx).
	MaxSegmentsPerManifest = 255

	// InlineEventsThreshold is the threshold above which a Manifest run stores
	// EventsBytes in a dedicated data/oversized segment rather than inline.
	InlineEventsThreshold = 64 << 10

	// SleeperForceDefragAgeSec is the 14-day age threshold after which sealed
	// segments with <95% live bytes are force-defragged so 366-day sleepers
	// never pin tombstones indefinitely.
	SleeperForceDefragAgeSec = 14 * 86400

	// FormatVersion is the on-disk format version for NeedleHeader and ManifestHeader.
	FormatVersion uint16 = 2

	// SummarySize is the fixed 16-byte size of the Summary in every run meta.
	SummarySize = 16
	// RunRecordMetaSize is the fixed 36-byte per-record metadata stored in
	// coldlog's record Meta field and sealed segment Meta Index Block.
	RunRecordMetaSize = 36
	// RecordHeaderSize is the combined coldlog 32 B record header + 36 B Run
	// record metadata prefix preceding every record payload (68 B total).
	RecordHeaderSize = coldlog.RecordHeaderSize + RunRecordMetaSize

	// RunUserFooterSize is the fixed 88-byte opaque UserFooter written into
	// coldlog v2 segment footers for fast segment inspection.
	RunUserFooterSize = 88
	// runUserFooterVersion is the encoded version of RunUserFooter.
	runUserFooterVersion uint16 = 1

	// NeedleHeaderSize is the fixed 64-byte Layout 1 header at payload byte 0.
	NeedleHeaderSize = 64
	// ManifestHeaderSize is the fixed 64-byte Layout 2 header at payload byte 0.
	ManifestHeaderSize = 64
	// SegmentEntrySize is the fixed 24-byte Manifest SegmentTable entry:
	// [SegID:8][Offset:4][Length:4][PayloadCRC32C:4][Flags:1][Reserved:3].
	SegmentEntrySize = 24
	// StepDirEntrySize is the fixed 24-byte sorted StepDir entry.
	StepDirEntrySize = 24
	// TombstoneEntrySize is the fixed 32-byte Tombstone record entry.
	TombstoneEntrySize = 32

	// MaxSegID is the 42-bit maximum monotonic coldlog SegmentID packed in ColdLoc.
	MaxSegID uint64 = (uint64(1) << 42) - 1
	// MaxNormalPageOff is the 10-bit maximum page offset within a <= 4 MiB segment.
	MaxNormalPageOff uint16 = 0x3FF
	// MaxNormalPageCnt is the maximum normal record page count in a 4 MiB segment
	// (1024 total pages - 1 header page - 1 meta index page - 1 footer page = 1021).
	MaxNormalPageCnt uint16 = 1021
)

// Coldlog logical stream kinds owned by record/engine/cold.
const (
	// StreamKindRunData carries RecNormalRun (<= 256 KiB) and RecManifest
	// records (AppendPageAligned, sparse defrag).
	StreamKindRunData coldlog.StreamKind = 1
	// StreamKindRunDelta carries RecDeltaSegment and packed sub-4 MiB Manifest
	// step/event chunks (AppendPageAligned, back-pointer Manifest rewrite defrag).
	StreamKindRunDelta coldlog.StreamKind = 2
	// StreamKindRunTomb carries RecTombstoneBatch records (AppendPageAligned,
	// Tombstone-GC defrag gated on HasOnDiskBlocks + runSegRecycleGen).
	StreamKindRunTomb coldlog.StreamKind = 3
	// StreamKindRunOversized carries dedicated SegFlagOversizedSingle records
	// (> ~4.18 MiB up to MaxRecordBytes), reclaimed via zero-copy MarkEligibleForRecycle.
	StreamKindRunOversized coldlog.StreamKind = 4
)

// RecordType identifies the self-delimiting record kind stored in coldlog record Flags[0..7].
type RecordType uint8

const (
	RecNormalRun      RecordType = 1
	RecManifest       RecordType = 2
	RecDeltaSegment   RecordType = 3
	RecTombstoneBatch RecordType = 4
)

// SegmentEntry flags stored in SegmentEntry.Flags.
const (
	SegFlagOversized uint8 = 1 << 0
	SegFlagDelta     uint8 = 1 << 1
)

// RunUserFooter flags.
const (
	RunFooterFlagOversized      uint32 = 1 << 0
	RunFooterFlagNonZeroSummary uint32 = 1 << 1
)

var runUserFooterMagic = [4]byte{'R', 'U', 'N', 'F'}

// Sentinel errors returned by pkg/experimental/statestore/record/engine/cold.
var (
	// ErrColdHalted is latched on any fatal I/O, Fdatasync/SyncDir, or corruption error.
	ErrColdHalted = errors.New("cold: store halted after sync failure")
	// ErrStoreClosed is returned when operating on a closed cold store.
	ErrStoreClosed = sys.ErrIOPoolClosed
	// ErrInvalidColdLoc is returned when a ColdLoc is zero or references an
	// out-of-range or recycled segment.
	ErrInvalidColdLoc = errors.New("cold: invalid or stale cold location")
	// ErrBlockDefragging is returned when attempting to pin a segment currently
	// undergoing defragmentation; it wraps ErrInvalidColdLoc so retry loops
	// treat it uniformly.
	ErrBlockDefragging = fmt.Errorf("%w: block is defragging", ErrInvalidColdLoc)
	// ErrDefragAborted is returned by DefragNext when a concurrent update or pin
	// prevented safe recycling of the target segment.
	ErrDefragAborted = errors.New("cold: defragmentation aborted due to concurrent update")
	// ErrCorruptData is returned when a magic check, framing bound, or CRC32C
	// verification fails.
	ErrCorruptData = errors.New("cold: corrupt on-disk data")
	// ErrStepTooLarge is returned when a single step exceeds MaxStepBytes (16 MiB).
	ErrStepTooLarge = errors.New("cold: step exceeds 16 MiB hard cap")
	// ErrRunTooLarge is returned when a run exceeds MaxRunBytes or segment limits.
	ErrRunTooLarge = errors.New("cold: run exceeds maximum supported size")
	// ErrNoEligibleBlock is returned by DefragNext when no sealed segment meets
	// the defragmentation eligibility criteria.
	ErrNoEligibleBlock = errors.New("cold: no block eligible for defragmentation")
	// ErrBlockLimitReached is returned when the 42-bit segment ID space is exhausted.
	ErrBlockLimitReached = errors.New("cold: segment ID limit reached")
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

func alignDownPage64(n uint64) uint64 {
	return n &^ uint64(PageSize-1)
}

func pagesForBytes(n int) uint16 {
	return uint16(alignUpPage(n) / PageSize)
}

func segmentFileName(segID uint64) string {
	return fmt.Sprintf("seg-%06d.dat", segID)
}

func parseSegmentFileName(name string) (uint64, bool) {
	if !strings.HasPrefix(name, "seg-") || !strings.HasSuffix(name, ".dat") {
		return 0, false
	}
	mid := name[len("seg-") : len(name)-len(".dat")]
	if len(mid) == 0 {
		return 0, false
	}
	v, err := strconv.ParseUint(mid, 10, 64)
	if err != nil || v == 0 || v > MaxSegID || name != segmentFileName(v) {
		return 0, false
	}
	return v, true
}

// ColdLoc packs a coldlog record address into 64 bits (fitting in 32 B RunIndexEntry.Loc):
//
//	[segID:42 (bits 63..22)][pageOff:10 (bits 21..12)][pageCnt:10 (bits 11..2)][isManifest:1 (bit 1)][isOversized:1 (bit 0)]
type ColdLoc uint64

// EncodeColdLoc encodes a cold record location into a 64-bit ColdLoc.
// For oversized single-record segments (isOversized == true), pageOff is forced
// to 1 (HeaderSize / PageSize) and pageCnt to 0.
func EncodeColdLoc(segID uint64, pageOff, pageCnt uint16, isManifest, isOversized bool) ColdLoc {
	if segID == 0 || segID > MaxSegID {
		return 0
	}
	if isOversized {
		pageOff = 1
		pageCnt = 0
	}
	var bits uint64
	if isManifest {
		bits |= 1 << 1
	}
	if isOversized {
		bits |= 1 << 0
	}
	return ColdLoc(
		((segID & MaxSegID) << 22) |
			(uint64(pageOff&MaxNormalPageOff) << 12) |
			(uint64(pageCnt&MaxNormalPageOff) << 2) |
			bits,
	)
}

// DecodeColdLoc unpacks a 64-bit ColdLoc into its constituent fields.
func DecodeColdLoc(loc ColdLoc) (segID uint64, pageOff, pageCnt uint16, isManifest, isOversized bool) {
	v := uint64(loc)
	segID = (v >> 22) & MaxSegID
	pageOff = uint16((v >> 12) & 0x3FF)
	pageCnt = uint16((v >> 2) & 0x3FF)
	isManifest = (v & (1 << 1)) != 0
	isOversized = (v & 1) != 0
	return
}

// IsZero reports whether loc is the unset zero sentinel.
func (loc ColdLoc) IsZero() bool { return loc == 0 }

// SegID extracts the 42-bit monotonic coldlog SegmentID.
func (loc ColdLoc) SegID() uint64 { return (uint64(loc) >> 22) & MaxSegID }

// BlockID is an alias for SegID for caller ergonomics.
func (loc ColdLoc) BlockID() uint64 { return loc.SegID() }

// PageOff extracts the 10-bit starting page offset within the segment.
func (loc ColdLoc) PageOff() uint16 { return uint16((uint64(loc) >> 12) & 0x3FF) }

// PageCnt extracts the 10-bit record length in 4 KiB pages (0 when oversized).
func (loc ColdLoc) PageCnt() uint16 { return uint16((uint64(loc) >> 2) & 0x3FF) }

// IsManifest reports whether this ColdLoc addresses a Layout 2 Manifest record.
func (loc ColdLoc) IsManifest() bool { return (uint64(loc) & (1 << 1)) != 0 }

// IsOversized reports whether this ColdLoc addresses a dedicated SegFlagOversizedSingle segment.
func (loc ColdLoc) IsOversized() bool { return (uint64(loc) & 1) != 0 }

// ByteOffset returns the 4 KiB-aligned starting byte offset of the record in its segment.
func (loc ColdLoc) ByteOffset() uint64 { return uint64(loc.PageOff()) * PageSize }

// Summary is an opaque, fixed-size description of a run that the writer of a
// RecNormalRun or RecManifest supplies, or zero when it supplies none.
type Summary [SummarySize]byte

func summaryFlushedLSN(sum Summary) uint64 {
	if sum[8]&1 == 0 {
		return 0
	}
	return binary.LittleEndian.Uint64(sum[0:8])
}

func isZeroSummary(sum Summary) bool {
	return sum == (Summary{})
}

func packRecordFlags(rt RecordType, recFlags uint8) uint32 {
	return uint32(rt) | (uint32(recFlags) << 8)
}

func unpackRecordFlags(flags uint32) (RecordType, uint8) {
	return RecordType(flags & 0xFF), uint8((flags >> 8) & 0xFF)
}

// encodeRunRecordMeta encodes the 36 B per-record metadata for RecNormalRun,
// RecManifest, and RecDeltaSegment:
//
//	[0..16)  RunID
//	[16..20) Generation (LE)
//	[20..36) Summary
func encodeRunRecordMeta(runID ulid.ULID, gen uint32, sum Summary) [RunRecordMetaSize]byte {
	var b [RunRecordMetaSize]byte
	copy(b[0:16], runID[:])
	binary.LittleEndian.PutUint32(b[16:20], gen)
	copy(b[20:36], sum[:])
	return b
}

func decodeRunRecordMeta(src []byte) (runID ulid.ULID, gen uint32, sum Summary, err error) {
	if len(src) != RunRecordMetaSize {
		return ulid.ULID{}, 0, Summary{}, fmt.Errorf("%w: run record meta len %d != %d", ErrCorruptData, len(src), RunRecordMetaSize)
	}
	copy(runID[:], src[0:16])
	gen = binary.LittleEndian.Uint32(src[16:20])
	copy(sum[:], src[20:36])
	return runID, gen, sum, nil
}

// encodeTombBatchMeta encodes the 36 B per-record metadata for RecTombstoneBatch:
//
//	[0..4)   TombstoneCount (LE)
//	[4..8)   MinGen (LE)
//	[8..12)  MaxGen (LE)
//	[12..20) MaxWALlsn (LE)
//	[20..36) FirstRunID
func encodeTombBatchMeta(entries []TombstoneEntry) ([RunRecordMetaSize]byte, uint64) {
	var b [RunRecordMetaSize]byte
	if len(entries) == 0 {
		return b, 0
	}
	minGen := entries[0].Generation
	maxGen := entries[0].Generation
	var maxLSN uint64
	for _, e := range entries {
		if e.Generation < minGen {
			minGen = e.Generation
		}
		if e.Generation > maxGen {
			maxGen = e.Generation
		}
		if e.WALlsn > maxLSN {
			maxLSN = e.WALlsn
		}
	}
	binary.LittleEndian.PutUint32(b[0:4], uint32(len(entries)))
	binary.LittleEndian.PutUint32(b[4:8], minGen)
	binary.LittleEndian.PutUint32(b[8:12], maxGen)
	binary.LittleEndian.PutUint64(b[12:20], maxLSN)
	copy(b[20:36], entries[0].RunID[:])
	return b, maxLSN
}

func decodeTombBatchMeta(src []byte) (count, minGen, maxGen uint32, maxWALlsn uint64, firstRunID ulid.ULID, err error) {
	if len(src) != RunRecordMetaSize {
		return 0, 0, 0, 0, ulid.ULID{}, fmt.Errorf("%w: tomb batch meta len %d != %d", ErrCorruptData, len(src), RunRecordMetaSize)
	}
	count = binary.LittleEndian.Uint32(src[0:4])
	minGen = binary.LittleEndian.Uint32(src[4:8])
	maxGen = binary.LittleEndian.Uint32(src[8:12])
	maxWALlsn = binary.LittleEndian.Uint64(src[12:20])
	copy(firstRunID[:], src[20:36])
	return count, minGen, maxGen, maxWALlsn, firstRunID, nil
}

// RunUserFooter is the decoded 88-byte opaque UserFooter embedded in coldlog v2
// segment footers.
type RunUserFooter struct {
	Version             uint16
	StreamKind          coldlog.StreamKind
	NormalRunCount      uint32
	ManifestCount       uint32
	DeltaCount          uint32
	TombstoneBatchCount uint32
	TombstoneEntryCount uint32
	Flags               uint32
	LiveRecordBytes     uint64
	MaxFlushedLSN       uint64
	MinRunID            ulid.ULID
	MaxRunID            ulid.ULID
}

// buildRunUserFooter is a pure, zero-lock Config.BuildUserFooter callback that
// summarizes SealMeta into the canonical 88 B RunUserFooter.
func buildRunUserFooter(sm coldlog.SealMeta) ([]byte, error) {
	var (
		uf     RunUserFooter
		hasRun bool
	)
	uf.Version = runUserFooterVersion
	uf.StreamKind = sm.StreamKind
	if sm.Flags&coldlog.SegFlagOversizedSingle != 0 {
		uf.Flags |= RunFooterFlagOversized
	}
	uf.MaxFlushedLSN = sm.MaxWALSeq

	for _, e := range sm.Entries {
		rt, _ := unpackRecordFlags(e.Flags)
		if e.WALSeq > uf.MaxFlushedLSN {
			uf.MaxFlushedLSN = e.WALSeq
		}
		switch rt {
		case RecNormalRun, RecManifest, RecDeltaSegment:
			switch rt {
			case RecNormalRun:
				uf.NormalRunCount++
			case RecManifest:
				uf.ManifestCount++
			case RecDeltaSegment:
				uf.DeltaCount++
			}
			uf.LiveRecordBytes += alignUpPage64(uint64(e.Ref.Length))
			if len(e.Meta) == RunRecordMetaSize {
				runID, _, sum, err := decodeRunRecordMeta(e.Meta)
				if err == nil {
					if !isZeroSummary(sum) {
						uf.Flags |= RunFooterFlagNonZeroSummary
					}
					if !hasRun {
						uf.MinRunID = runID
						uf.MaxRunID = runID
						hasRun = true
					} else {
						if runID.Compare(uf.MinRunID) < 0 {
							uf.MinRunID = runID
						}
						if runID.Compare(uf.MaxRunID) > 0 {
							uf.MaxRunID = runID
						}
					}
				}
			}
		case RecTombstoneBatch:
			uf.TombstoneBatchCount++
			if len(e.Meta) == RunRecordMetaSize {
				cnt, _, _, maxLSN, _, err := decodeTombBatchMeta(e.Meta)
				if err == nil {
					uf.TombstoneEntryCount += cnt
					if maxLSN > uf.MaxFlushedLSN {
						uf.MaxFlushedLSN = maxLSN
					}
				}
			}
		}
	}

	buf := make([]byte, RunUserFooterSize)
	copy(buf[0:4], runUserFooterMagic[:])
	binary.LittleEndian.PutUint16(buf[4:6], uf.Version)
	binary.LittleEndian.PutUint16(buf[6:8], uint16(uf.StreamKind))
	binary.LittleEndian.PutUint32(buf[8:12], uf.NormalRunCount)
	binary.LittleEndian.PutUint32(buf[12:16], uf.ManifestCount)
	binary.LittleEndian.PutUint32(buf[16:20], uf.DeltaCount)
	binary.LittleEndian.PutUint32(buf[20:24], uf.TombstoneBatchCount)
	binary.LittleEndian.PutUint32(buf[24:28], uf.TombstoneEntryCount)
	binary.LittleEndian.PutUint32(buf[28:32], uf.Flags)
	binary.LittleEndian.PutUint64(buf[32:40], uf.LiveRecordBytes)
	binary.LittleEndian.PutUint64(buf[40:48], uf.MaxFlushedLSN)
	copy(buf[48:64], uf.MinRunID[:])
	copy(buf[64:80], uf.MaxRunID[:])
	binary.LittleEndian.PutUint32(buf[80:84], 0)
	binary.LittleEndian.PutUint32(buf[84:88], crc32c(buf[0:84]))
	return buf, nil
}

// DecodeRunUserFooter validates and decodes the 88 B RunUserFooter from a
// coldlog segment's UserFooter bytes.
func DecodeRunUserFooter(raw []byte) (RunUserFooter, error) {
	if len(raw) != RunUserFooterSize {
		return RunUserFooter{}, fmt.Errorf("%w: run user footer len %d != %d", ErrCorruptData, len(raw), RunUserFooterSize)
	}
	if [4]byte(raw[0:4]) != runUserFooterMagic {
		return RunUserFooter{}, fmt.Errorf("%w: bad run user footer magic", ErrCorruptData)
	}
	ver := binary.LittleEndian.Uint16(raw[4:6])
	if ver != runUserFooterVersion {
		return RunUserFooter{}, fmt.Errorf("%w: unsupported run user footer version %d", ErrCorruptData, ver)
	}
	if reserved := binary.LittleEndian.Uint32(raw[80:84]); reserved != 0 {
		return RunUserFooter{}, fmt.Errorf("%w: non-zero run user footer reserved %#x", ErrCorruptData, reserved)
	}
	wantCRC := binary.LittleEndian.Uint32(raw[84:88])
	if got := crc32c(raw[0:84]); got != wantCRC {
		return RunUserFooter{}, fmt.Errorf("%w: run user footer crc %#x != %#x", ErrCorruptData, got, wantCRC)
	}
	var uf RunUserFooter
	uf.Version = ver
	uf.StreamKind = coldlog.StreamKind(binary.LittleEndian.Uint16(raw[6:8]))
	uf.NormalRunCount = binary.LittleEndian.Uint32(raw[8:12])
	uf.ManifestCount = binary.LittleEndian.Uint32(raw[12:16])
	uf.DeltaCount = binary.LittleEndian.Uint32(raw[16:20])
	uf.TombstoneBatchCount = binary.LittleEndian.Uint32(raw[20:24])
	uf.TombstoneEntryCount = binary.LittleEndian.Uint32(raw[24:28])
	uf.Flags = binary.LittleEndian.Uint32(raw[28:32])
	uf.LiveRecordBytes = binary.LittleEndian.Uint64(raw[32:40])
	uf.MaxFlushedLSN = binary.LittleEndian.Uint64(raw[40:48])
	copy(uf.MinRunID[:], raw[48:64])
	copy(uf.MaxRunID[:], raw[64:80])
	return uf, nil
}
