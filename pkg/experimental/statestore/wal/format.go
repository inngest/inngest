package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"strconv"
	"strings"

	"github.com/pierrec/lz4/v4"
)

const (
	// DefaultSegmentBytes is the target size (64 MiB) at which an active shared
	// WAL segment seals its per-shard index footer and rotates. Balances
	// segment-rotation overhead against timely disk reclamation once shards
	// advance their checkpoints.
	// Higher: fewer file rotations and creates/fsyncs, at the cost of coarser
	// WAL GC granularity (more retained disk space per pinned shard).
	// Lower: faster disk reclamation, at the cost of more frequent segment
	// rotations and directory syncs.
	DefaultSegmentBytes int64 = 64 << 20
	// DefaultMaxBatchBytes is the buffered WAL batch size (512 KiB) that
	// triggers an automatic flush when WALDelay > 0. Chosen at 512 KiB to
	// amortize write/fsync syscalls across concurrent shard writes while staying
	// below DefaultLZ4MaxBatchBytes (1 MiB) so LZ4 compression stays active.
	// Higher: fewer fsyncs and better sequential throughput, at the cost of
	// higher tail flush latency and larger in-flight WAL memory.
	// Lower: faster partial-batch flushes, at the cost of more fsync IOPS.
	DefaultMaxBatchBytes int = 512 << 10

	// SegmentHeaderSize is the fixed 48-byte header at offset 0 of every segment.
	SegmentHeaderSize = 48
	// BatchHeaderSize is the fixed 40-byte header preceding every batch payload.
	BatchHeaderSize = 40
	// SegmentTrailerSize is the fixed 24-byte trailer at EOF of every sealed segment.
	SegmentTrailerSize = 24

	segmentVersion uint16 = 1
	batchVersion   uint8  = 1
	trailerVersion uint16 = 1

	segmentFlagPerShardLSN   uint16 = 1 << 0
	batchFlagLZ4             uint8  = 1 << 0
	batchFlagPerShardLSN     uint8  = 1 << 1
	batchFlagHasCommits      uint8  = 1 << 2
	trailerFlagPerShardLSN   uint16 = 1 << 0
	trailerFlagHasShardReset uint16 = 1 << 1
	trailerFlagHasCommits    uint16 = 1 << 2

	shardStateSize   = 28
	footerHeaderSize = 24
	shardSpanSize    = 48

	// maxDecodableBatchRawBytes caps single-batch allocation during recovery so
	// a corrupted RawLen header cannot trigger an OOM panic.
	maxDecodableBatchRawBytes = 128 << 20
	// DefaultLZ4MaxBatchBytes caps raw batch size (1 MiB) eligible for LZ4
	// compression so single-threaded WAL flush compression stays bounded and
	// does not stall sibling shards sharing the WAL. Kept above
	// DefaultMaxBatchBytes (512 KiB) so normal batches compress.
	// Higher: compresses larger oversized batches (less WAL disk I/O), at the
	// cost of longer single-flush CPU stalls on sibling shards.
	// Lower: tighter flush CPU bound, at the cost of higher raw WAL write bytes.
	DefaultLZ4MaxBatchBytes int = 1 << 20

	// minLZ4BatchBytes skips LZ4 compression attempts on tiny batch frames
	// where compression overhead rarely pays off.
	minLZ4BatchBytes = 512
	// lz4SampleThresholdBytes enables the fast 16 KiB head-sample pre-check
	// above 256 KiB so incompressible large payloads bypass full-batch LZ4.
	lz4SampleThresholdBytes = 256 << 10
	lz4SampleBytes          = 16 << 10
	// maxSegmentBytes caps segment size so uint32 shard offsets in the footer
	// cannot overflow.
	maxSegmentBytes int64 = math.MaxUint32 - (64 << 20)
)

var (
	segmentMagic = [4]byte{'I', 'W', 'A', 'L'}
	batchMagic   = [4]byte{'I', 'B', 'A', 'T'}
	footerMagic  = [4]byte{'I', 'F', 'T', 'R'}
	trailerMagic = [4]byte{'I', 'E', 'N', 'D'}

	crc32cTable = crc32.MakeTable(crc32.Castagnoli)

	errUnsupportedSegmentFormat = errors.New("unsupported segment format")
	errUnsupportedTrailerFormat = errors.New("unsupported trailer format")
	errUnsupportedBatchFormat   = errors.New("unsupported batch format")
	errBatchCRCMismatch         = errors.New("batch crc mismatch")
)

// ShardSpan records the byte range, LSN bounds, and latest shard state for a
// single virtual shard inside a sealed (or active) WAL segment.
type ShardSpan struct {
	ShardID  uint32
	FirstOff uint32
	LastOff  uint32
	// LastBatchBytes includes the header and encoded payload at LastOff.
	// the segment footer omits this size, so a span read from it has zero here.
	LastBatchBytes uint32
	MinLSN         uint64
	MaxLSN         uint64
	RecordCount    uint32
	LastTerm       uint64
	LastPrefixHash uint64
}

// ShardState summarizes the latest durable position and hash chain for a shard.
type ShardState struct {
	ShardID    uint32
	LastTerm   uint64
	DurableLSN uint64
	PrefixHash uint64
}

func segmentFilename(segID uint64) string {
	return fmt.Sprintf("wal-%08d.seg", segID)
}

func parseSegmentFilename(name string) (uint64, bool) {
	if !strings.HasPrefix(name, "wal-") || !strings.HasSuffix(name, ".seg") {
		return 0, false
	}
	numStr := name[len("wal-") : len(name)-len(".seg")]
	if len(numStr) == 0 {
		return 0, false
	}
	for i := 0; i < len(numStr); i++ {
		if numStr[i] < '0' || numStr[i] > '9' {
			return 0, false
		}
	}
	id, err := strconv.ParseUint(numStr, 10, 64)
	if err != nil || id == 0 {
		return 0, false
	}
	return id, true
}

// The checkpoint file records where recovery starts to replay each shard and
// each shard's durably persisted committed LSN watermark. SetCheckpoint and
// PersistCommittedLSN write checkpointTmpFilename, sync it, and rename it over
// checkpointFilename, so a crash leaves either the old or the new file and
// never a torn one. Open ignores both names when scanning for segments.
//
// Version 1 layout (checkpoints only):
//
//	[0..4)           Magic    "IWCK"
//	[4..6)           Version  uint16 LE (1)
//	[6..8)           Reserved uint16 LE (0)
//	[8..12)          Count    uint32 LE (N)
//	[12..12+12*N)    Checkpoint entries sorted ascending by ShardID:
//	                   [0..4)  ShardID uint32 LE
//	                   [4..12) LSN     uint64 LE
//	[12+12*N..+4)    CRC32C   uint32 LE (CRC32C over all preceding bytes)
//
// Version 2 layout (checkpoints + per-shard persisted committed LSNs):
//
//	[0..4)                  Magic       "IWCK"
//	[4..6)                  Version     uint16 LE (2)
//	[6..8)                  Reserved    uint16 LE (0)
//	[8..12)                 CkptCount   uint32 LE (N)
//	[12..12+12*N)           Checkpoint entries sorted ascending by ShardID
//	[12+12*N..+4)           CommitCount uint32 LE (M)
//	[16+12*N..16+12*(N+M))  Committed entries sorted ascending by ShardID:
//	                          [0..4)  ShardID uint32 LE
//	                          [4..12) LSN     uint64 LE
//	[16+12*(N+M)..+4)       CRC32C      uint32 LE (CRC32C over all preceding bytes)
//
// Version 3 layout (checkpoints + persisted committed LSNs + forgotten shards):
//
//	[0..4)                       Magic          "IWCK"
//	[4..6)                       Version        uint16 LE (3)
//	[6..8)                       Reserved       uint16 LE (0)
//	[8..12)                      CkptCount      uint32 LE (N)
//	[12..12+12*N)                Checkpoint entries sorted ascending by ShardID
//	[12+12*N..+4)                CommitCount    uint32 LE (M)
//	[16+12*N..16+12*(N+M))       Committed entries sorted ascending by ShardID
//	[16+12*(N+M)..+4)            ForgottenCount uint32 LE (F)
//	[20+12*(N+M)..20+12*(N+M+F)) Forgotten entries sorted ascending by ShardID:
//	                               [0..4)  ShardID uint32 LE
//	                               [4..12) LSN     uint64 LE (shard durable/staged LSN at forget time)
//	[20+12*(N+M+F)..+4)          CRC32C         uint32 LE (CRC32C over all preceding bytes)
const (
	checkpointFilename    = "wal.ckpt"
	checkpointTmpFilename = "wal.ckpt.tmp"
	checkpointHeaderSize  = 12
	checkpointEntrySize   = 12
	checkpointCRCSize     = 4

	checkpointVersion   uint16 = 1
	checkpointVersionV2 uint16 = 2
	checkpointVersionV3 uint16 = 3
)

var checkpointMagic = [4]byte{'I', 'W', 'C', 'K'}

type checkpointEntry struct {
	ShardID uint32
	LSN     uint64
}

func encodeCheckpoint(entries []checkpointEntry) []byte {
	return encodeCheckpointV2(entries, nil)
}

func encodeCheckpointV2(ckpts, committed []checkpointEntry) []byte {
	if len(committed) == 0 {
		crcOff := checkpointHeaderSize + len(ckpts)*checkpointEntrySize
		buf := make([]byte, crcOff+checkpointCRCSize)
		copy(buf[0:4], checkpointMagic[:])
		binary.LittleEndian.PutUint16(buf[4:6], checkpointVersion)
		binary.LittleEndian.PutUint16(buf[6:8], 0)
		binary.LittleEndian.PutUint32(buf[8:12], uint32(len(ckpts)))
		for i, e := range ckpts {
			off := checkpointHeaderSize + i*checkpointEntrySize
			binary.LittleEndian.PutUint32(buf[off:off+4], e.ShardID)
			binary.LittleEndian.PutUint64(buf[off+4:off+12], e.LSN)
		}
		binary.LittleEndian.PutUint32(buf[crcOff:], crc32.Checksum(buf[:crcOff], crc32cTable))
		return buf
	}

	commitCountOff := checkpointHeaderSize + len(ckpts)*checkpointEntrySize
	commitEntriesOff := commitCountOff + 4
	crcOff := commitEntriesOff + len(committed)*checkpointEntrySize
	buf := make([]byte, crcOff+checkpointCRCSize)
	copy(buf[0:4], checkpointMagic[:])
	binary.LittleEndian.PutUint16(buf[4:6], checkpointVersionV2)
	binary.LittleEndian.PutUint16(buf[6:8], 0)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(len(ckpts)))
	for i, e := range ckpts {
		off := checkpointHeaderSize + i*checkpointEntrySize
		binary.LittleEndian.PutUint32(buf[off:off+4], e.ShardID)
		binary.LittleEndian.PutUint64(buf[off+4:off+12], e.LSN)
	}
	binary.LittleEndian.PutUint32(buf[commitCountOff:commitEntriesOff], uint32(len(committed)))
	for i, e := range committed {
		off := commitEntriesOff + i*checkpointEntrySize
		binary.LittleEndian.PutUint32(buf[off:off+4], e.ShardID)
		binary.LittleEndian.PutUint64(buf[off+4:off+12], e.LSN)
	}
	binary.LittleEndian.PutUint32(buf[crcOff:], crc32.Checksum(buf[:crcOff], crc32cTable))
	return buf
}

func encodeCheckpointV3(ckpts, committed, forgotten []checkpointEntry) []byte {
	if len(forgotten) == 0 {
		return encodeCheckpointV2(ckpts, committed)
	}

	commitCountOff := checkpointHeaderSize + len(ckpts)*checkpointEntrySize
	commitEntriesOff := commitCountOff + 4
	forgottenCountOff := commitEntriesOff + len(committed)*checkpointEntrySize
	forgottenEntriesOff := forgottenCountOff + 4
	crcOff := forgottenEntriesOff + len(forgotten)*checkpointEntrySize
	buf := make([]byte, crcOff+checkpointCRCSize)
	copy(buf[0:4], checkpointMagic[:])
	binary.LittleEndian.PutUint16(buf[4:6], checkpointVersionV3)
	binary.LittleEndian.PutUint16(buf[6:8], 0)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(len(ckpts)))
	for i, e := range ckpts {
		off := checkpointHeaderSize + i*checkpointEntrySize
		binary.LittleEndian.PutUint32(buf[off:off+4], e.ShardID)
		binary.LittleEndian.PutUint64(buf[off+4:off+12], e.LSN)
	}
	binary.LittleEndian.PutUint32(buf[commitCountOff:commitEntriesOff], uint32(len(committed)))
	for i, e := range committed {
		off := commitEntriesOff + i*checkpointEntrySize
		binary.LittleEndian.PutUint32(buf[off:off+4], e.ShardID)
		binary.LittleEndian.PutUint64(buf[off+4:off+12], e.LSN)
	}
	binary.LittleEndian.PutUint32(buf[forgottenCountOff:forgottenEntriesOff], uint32(len(forgotten)))
	for i, e := range forgotten {
		off := forgottenEntriesOff + i*checkpointEntrySize
		binary.LittleEndian.PutUint32(buf[off:off+4], e.ShardID)
		binary.LittleEndian.PutUint64(buf[off+4:off+12], e.LSN)
	}
	binary.LittleEndian.PutUint32(buf[crcOff:], crc32.Checksum(buf[:crcOff], crc32cTable))
	return buf
}

func decodeCheckpoint(buf []byte) ([]checkpointEntry, bool) {
	entries, _, _, ok := decodeCheckpointV3(buf)
	return entries, ok
}

func decodeCheckpointEntries(buf []byte, startOff int, count uint32) ([]checkpointEntry, bool) {
	entries := make([]checkpointEntry, count)
	for i := uint32(0); i < count; i++ {
		off := startOff + int(i)*checkpointEntrySize
		e := checkpointEntry{
			ShardID: binary.LittleEndian.Uint32(buf[off : off+4]),
			LSN:     binary.LittleEndian.Uint64(buf[off+4 : off+12]),
		}
		if i > 0 && e.ShardID <= entries[i-1].ShardID {
			return nil, false
		}
		entries[i] = e
	}
	return entries, true
}

func decodeCheckpointV3(buf []byte) (ckpts, committed, forgotten []checkpointEntry, ok bool) {
	if len(buf) < checkpointHeaderSize+checkpointCRCSize ||
		[4]byte(buf[0:4]) != checkpointMagic ||
		binary.LittleEndian.Uint16(buf[6:8]) != 0 {
		return nil, nil, nil, false
	}
	crcOff := len(buf) - checkpointCRCSize
	if binary.LittleEndian.Uint32(buf[crcOff:]) != crc32.Checksum(buf[:crcOff], crc32cTable) {
		return nil, nil, nil, false
	}
	ver := binary.LittleEndian.Uint16(buf[4:6])
	ckptCount := binary.LittleEndian.Uint32(buf[8:12])
	switch ver {
	case checkpointVersion:
		expectedLen := uint64(checkpointHeaderSize) + uint64(ckptCount)*uint64(checkpointEntrySize) + uint64(checkpointCRCSize)
		if expectedLen != uint64(len(buf)) {
			return nil, nil, nil, false
		}
		ckpts, ok = decodeCheckpointEntries(buf, checkpointHeaderSize, ckptCount)
		if !ok {
			return nil, nil, nil, false
		}
		return ckpts, nil, nil, true
	case checkpointVersionV2:
		commitCountOff := uint64(checkpointHeaderSize) + uint64(ckptCount)*uint64(checkpointEntrySize)
		if commitCountOff+4+uint64(checkpointCRCSize) > uint64(len(buf)) {
			return nil, nil, nil, false
		}
		commitCount := binary.LittleEndian.Uint32(buf[commitCountOff : commitCountOff+4])
		expectedLen := commitCountOff + 4 + uint64(commitCount)*uint64(checkpointEntrySize) + uint64(checkpointCRCSize)
		if expectedLen != uint64(len(buf)) {
			return nil, nil, nil, false
		}
		ckpts, ok = decodeCheckpointEntries(buf, checkpointHeaderSize, ckptCount)
		if !ok {
			return nil, nil, nil, false
		}
		committed, ok = decodeCheckpointEntries(buf, int(commitCountOff+4), commitCount)
		if !ok {
			return nil, nil, nil, false
		}
		return ckpts, committed, nil, true
	case checkpointVersionV3:
		commitCountOff := uint64(checkpointHeaderSize) + uint64(ckptCount)*uint64(checkpointEntrySize)
		if commitCountOff+4+uint64(checkpointCRCSize) > uint64(len(buf)) {
			return nil, nil, nil, false
		}
		commitCount := binary.LittleEndian.Uint32(buf[commitCountOff : commitCountOff+4])
		forgottenCountOff := commitCountOff + 4 + uint64(commitCount)*uint64(checkpointEntrySize)
		if forgottenCountOff+4+uint64(checkpointCRCSize) > uint64(len(buf)) {
			return nil, nil, nil, false
		}
		forgottenCount := binary.LittleEndian.Uint32(buf[forgottenCountOff : forgottenCountOff+4])
		expectedLen := forgottenCountOff + 4 + uint64(forgottenCount)*uint64(checkpointEntrySize) + uint64(checkpointCRCSize)
		if expectedLen != uint64(len(buf)) {
			return nil, nil, nil, false
		}
		ckpts, ok = decodeCheckpointEntries(buf, checkpointHeaderSize, ckptCount)
		if !ok {
			return nil, nil, nil, false
		}
		committed, ok = decodeCheckpointEntries(buf, int(commitCountOff+4), commitCount)
		if !ok {
			return nil, nil, nil, false
		}
		forgotten, ok = decodeCheckpointEntries(buf, int(forgottenCountOff+4), forgottenCount)
		if !ok {
			return nil, nil, nil, false
		}
		return ckpts, committed, forgotten, true
	default:
		return nil, nil, nil, false
	}
}

// Segment header layout, 48 bytes followed by StateLen bytes of shard states.
//
//	[0..4)   Magic        "IWAL"
//	[4..6)   Version      uint16 LE
//	[6..8)   Flags        uint16 LE
//	[8..16)  SegmentID    uint64 LE
//	[16..24) CreatedSec   int64 LE
//	[24..32) BaseLSN      uint64 LE (WAL durableLSN at segment creation)
//	[32..36) HeaderCRC32C uint32 LE (CRC32C over [0..32) || [36..48) || shard states)
//	[36..40) StateLen     uint32 LE (byte length of the shard states)
//	[40..48) SealNonce    uint64 LE (unguessable per-segment random salt)
//
// Shard states (StateLen/28 entries, sorted ascending by ShardID) are the
// durable ShardState of every shard at BaseLSN.  Without them, a shard's term
// floor and hash chain are lost when Reclaim deletes every segment that contains
// its records.
//
//	[0..4)   ShardID    uint32 LE
//	[4..12)  LastTerm   uint64 LE
//	[12..20) DurableLSN uint64 LE
//	[20..28) PrefixHash uint64 LE
type segmentHeader struct {
	Version    uint16
	Flags      uint16
	SegmentID  uint64
	CreatedSec int64
	BaseLSN    uint64
	CRC32C     uint32
	SealNonce  uint64
	States     []ShardState
}

// encodeSegmentHeader returns the encoded header with h.States.
func encodeSegmentHeader(h segmentHeader) []byte {
	buf := make([]byte, SegmentHeaderSize+len(h.States)*shardStateSize)
	copy(buf[0:4], segmentMagic[:])
	binary.LittleEndian.PutUint16(buf[4:6], h.Version)
	binary.LittleEndian.PutUint16(buf[6:8], h.Flags)
	binary.LittleEndian.PutUint64(buf[8:16], h.SegmentID)
	binary.LittleEndian.PutUint64(buf[16:24], uint64(h.CreatedSec))
	binary.LittleEndian.PutUint64(buf[24:32], h.BaseLSN)
	binary.LittleEndian.PutUint32(buf[36:40], uint32(len(buf)-SegmentHeaderSize))
	binary.LittleEndian.PutUint64(buf[40:48], h.SealNonce)
	off := SegmentHeaderSize
	for i := range h.States {
		st := &h.States[i]
		binary.LittleEndian.PutUint32(buf[off:off+4], st.ShardID)
		binary.LittleEndian.PutUint64(buf[off+4:off+12], st.LastTerm)
		binary.LittleEndian.PutUint64(buf[off+12:off+20], st.DurableLSN)
		binary.LittleEndian.PutUint64(buf[off+20:off+28], st.PrefixHash)
		off += shardStateSize
	}
	crc := crc32.Update(0, crc32cTable, buf[0:32])
	crc = crc32.Update(crc, crc32cTable, buf[36:])
	binary.LittleEndian.PutUint32(buf[32:36], crc)
	return buf
}

// headerStateLen returns the StateLen field of a 48-byte segment header.  The
// value is not checked until decodeSegmentHeader verifies the header CRC.
func headerStateLen(fixed []byte) int64 {
	return int64(binary.LittleEndian.Uint32(fixed[36:40]))
}

// decodeSegmentHeader decodes buf, which must contain the 48-byte header and
// exactly StateLen bytes of shard states.
func decodeSegmentHeader(buf []byte) (segmentHeader, error) {
	if len(buf) < SegmentHeaderSize {
		return segmentHeader{}, errors.New("short segment header")
	}
	if buf[0] != segmentMagic[0] || buf[1] != segmentMagic[1] || buf[2] != segmentMagic[2] || buf[3] != segmentMagic[3] {
		return segmentHeader{}, errors.New("bad segment magic")
	}
	if int64(len(buf)) != SegmentHeaderSize+headerStateLen(buf) {
		return segmentHeader{}, errors.New("segment header length mismatch")
	}
	wantCRC := binary.LittleEndian.Uint32(buf[32:36])
	gotCRC := crc32.Update(0, crc32cTable, buf[0:32])
	gotCRC = crc32.Update(gotCRC, crc32cTable, buf[36:])
	if gotCRC != wantCRC {
		return segmentHeader{}, errors.New("segment header crc mismatch")
	}
	ver := binary.LittleEndian.Uint16(buf[4:6])
	if ver != segmentVersion {
		return segmentHeader{}, fmt.Errorf("%w: unsupported segment version %d", errUnsupportedSegmentFormat, ver)
	}
	flags := binary.LittleEndian.Uint16(buf[6:8])
	if flags & ^segmentFlagPerShardLSN != 0 {
		return segmentHeader{}, fmt.Errorf("%w: unsupported segment flags 0x%x", errUnsupportedSegmentFormat, flags)
	}
	stateBytes := buf[SegmentHeaderSize:]
	if len(stateBytes)%shardStateSize != 0 {
		return segmentHeader{}, errors.New("segment shard states length mismatch")
	}
	var states []ShardState
	if len(stateBytes) > 0 {
		states = make([]ShardState, len(stateBytes)/shardStateSize)
	}
	for i := range states {
		b := stateBytes[i*shardStateSize : (i+1)*shardStateSize]
		states[i] = ShardState{
			ShardID:    binary.LittleEndian.Uint32(b[0:4]),
			LastTerm:   binary.LittleEndian.Uint64(b[4:12]),
			DurableLSN: binary.LittleEndian.Uint64(b[12:20]),
			PrefixHash: binary.LittleEndian.Uint64(b[20:28]),
		}
		if i > 0 && states[i].ShardID <= states[i-1].ShardID {
			return segmentHeader{}, errors.New("unsorted segment shard states")
		}
	}
	return segmentHeader{
		Version:    ver,
		Flags:      binary.LittleEndian.Uint16(buf[6:8]),
		SegmentID:  binary.LittleEndian.Uint64(buf[8:16]),
		CreatedSec: int64(binary.LittleEndian.Uint64(buf[16:24])),
		BaseLSN:    binary.LittleEndian.Uint64(buf[24:32]),
		CRC32C:     wantCRC,
		SealNonce:  binary.LittleEndian.Uint64(buf[40:48]),
		States:     states,
	}, nil
}

// Batch frame header layout (40 bytes):
//
//	[0..4)   BatchMagic    "IBAT"
//	[4..5)   Version       uint8 (1)
//	[5..6)   Flags         uint8 (bit0 = LZ4, bit1 = PerShardLSN, bit2 = HasCommits)
//	[6..8)   Reserved      uint16 LE (0)
//	[8..12)  CompressedLen uint32 LE
//	[12..16) RawLen        uint32 LE
//	[16..20) RecordCount   uint32 LE
//	[20..28) FirstLSN      uint64 LE
//	[28..36) LastLSN       uint64 LE
//	[36..40) BatchCRC32C   uint32 LE (CRC32C over segID_LE8 || hdr[4..36) || on-disk payload)
type batchHeader struct {
	Version       uint8
	Flags         uint8
	Reserved      uint16
	CompressedLen uint32
	RawLen        uint32
	RecordCount   uint32
	FirstLSN      uint64
	LastLSN       uint64
	CRC32C        uint32
}

type batchEncoderScratch struct {
	rawBuf           []byte
	rawBufPool       *[]byte
	frameBuf         []byte
	frameBufPool     *[]byte
	sampleBuf        []byte
	lz4Comp          lz4.Compressor
	lz4MaxBatchBytes int
}

func (s *batchEncoderScratch) ensureSampleBuf(needed int) []byte {
	if cap(s.sampleBuf) >= needed {
		return s.sampleBuf[:needed]
	}
	s.sampleBuf = make([]byte, needed)
	return s.sampleBuf
}

func (s *batchEncoderScratch) ensureRawBuf(needed int) []byte {
	if cap(s.rawBuf) >= needed {
		return s.rawBuf[:0]
	}
	if s.rawBufPool != nil {
		putWALBuf(s.rawBufPool)
		s.rawBufPool = nil
	}
	if needed > walScratchMaxCap {
		if bp := getWALBuf(needed); bp != nil {
			s.rawBufPool = bp
			s.rawBuf = (*bp)[:0]
			return s.rawBuf
		}
	}
	s.rawBuf = make([]byte, 0, needed)
	return s.rawBuf
}

func (s *batchEncoderScratch) ensureFrameBuf(needed int) []byte {
	if cap(s.frameBuf) >= needed {
		return s.frameBuf[:needed]
	}
	if s.frameBufPool != nil {
		putWALBuf(s.frameBufPool)
		s.frameBufPool = nil
	}
	if needed > walScratchMaxCap {
		if bp := getWALBuf(needed); bp != nil {
			s.frameBufPool = bp
			s.frameBuf = *bp
			return s.frameBuf[:needed]
		}
	}
	s.frameBuf = make([]byte, needed)
	return s.frameBuf
}

func (s *batchEncoderScratch) resetOrShrink(maxCap int) {
	if s.rawBufPool != nil {
		putWALBuf(s.rawBufPool)
		s.rawBufPool = nil
		s.rawBuf = nil
	} else if cap(s.rawBuf) > maxCap {
		s.rawBuf = nil
	} else {
		s.rawBuf = s.rawBuf[:0]
	}
	if s.frameBufPool != nil {
		putWALBuf(s.frameBufPool)
		s.frameBufPool = nil
		s.frameBuf = nil
	} else if cap(s.frameBuf) > maxCap {
		s.frameBuf = nil
	} else {
		s.frameBuf = s.frameBuf[:0]
	}
}

func computeBatchCRC32C(segID uint64, hdrFields []byte, payload []byte) uint32 {
	var segIDBytes [8]byte
	binary.LittleEndian.PutUint64(segIDBytes[:], segID)
	crc := crc32.Update(0, crc32cTable, segIDBytes[:])
	crc = crc32.Update(crc, crc32cTable, hdrFields)
	return crc32.Update(crc, crc32cTable, payload)
}

func encodeBatchFrameWithScratch(segID uint64, recs []Record, useLZ4 bool, sc *batchEncoderScratch) (frame []byte, rawLen int, compressed bool, err error) {
	return encodeBatchFrameFullWithScratch(segID, recs, nil, useLZ4, false, sc)
}

func encodeBatchFrameFullWithScratch(segID uint64, recs []Record, commits []checkpointEntry, useLZ4 bool, perShardMode bool, sc *batchEncoderScratch) (frame []byte, rawLen int, compressed bool, err error) {
	if len(recs) == 0 && len(commits) == 0 {
		return nil, 0, false, errors.New("empty batch")
	}
	totalRaw := 0
	hasReset := false
	for i := range recs {
		if recs[i].Type == RecShardReset || recs[i].Type == RecShardTruncate {
			hasReset = true
		}
		sz, err := encodedRecordSize(&recs[i])
		if err != nil {
			return nil, 0, false, err
		}
		totalRaw += sz
	}
	if len(commits) > 0 {
		totalRaw += 4 + len(commits)*checkpointEntrySize
	}
	if uint64(totalRaw) > maxDecodableBatchRawBytes {
		return nil, 0, false, fmt.Errorf("%w: batch raw size %d exceeds maximum %d", ErrInvalidRecord, totalRaw, maxDecodableBatchRawBytes)
	}

	raw := sc.ensureRawBuf(totalRaw)
	for i := range recs {
		raw = appendEncodedRecord(raw, &recs[i])
	}
	if len(commits) > 0 {
		var cntBuf [4]byte
		binary.LittleEndian.PutUint32(cntBuf[:], uint32(len(commits)))
		raw = append(raw, cntBuf[:]...)
		var entryBuf [checkpointEntrySize]byte
		for _, c := range commits {
			binary.LittleEndian.PutUint32(entryBuf[0:4], c.ShardID)
			binary.LittleEndian.PutUint64(entryBuf[4:12], c.LSN)
			raw = append(raw, entryBuf[:]...)
		}
	}
	sc.rawBuf = raw

	maxLZ4 := sc.lz4MaxBatchBytes
	if maxLZ4 <= 0 {
		maxLZ4 = DefaultLZ4MaxBatchBytes
	}
	tryLZ4 := useLZ4 && len(raw) >= minLZ4BatchBytes && len(raw) <= maxLZ4
	if tryLZ4 && len(raw) > lz4SampleThresholdBytes {
		sample := raw[:lz4SampleBytes]
		sampleBound := lz4.CompressBlockBound(len(sample))
		sampleDst := sc.ensureSampleBuf(sampleBound)
		sn, serr := sc.lz4Comp.CompressBlock(sample, sampleDst)
		// Skip full-batch LZ4 if the 16 KiB head sample fails to shrink below
		// 90% of its input size (compressed ratio > 0.90).
		if serr != nil || sn == 0 || sn*10 > len(sample)*9 {
			tryLZ4 = false
		}
	}
	bound := 0
	if tryLZ4 {
		bound = lz4.CompressBlockBound(len(raw))
	}
	neededPayloadCap := len(raw)
	if bound > neededPayloadCap {
		neededPayloadCap = bound
	}
	neededFrameCap := BatchHeaderSize + neededPayloadCap
	frameBuf := sc.ensureFrameBuf(neededFrameCap)

	var payloadLen int
	var flags uint8
	if perShardMode || hasReset {
		flags |= batchFlagPerShardLSN
	}
	if len(commits) > 0 {
		flags |= batchFlagHasCommits
	}
	if tryLZ4 && bound > 0 {
		n, compErr := sc.lz4Comp.CompressBlock(raw, frameBuf[BatchHeaderSize:BatchHeaderSize+bound])
		if compErr == nil && n > 0 && n < len(raw) {
			payloadLen = n
			flags |= batchFlagLZ4
			compressed = true
		}
	}
	if !compressed {
		copy(frameBuf[BatchHeaderSize:BatchHeaderSize+len(raw)], raw)
		payloadLen = len(raw)
	}

	var firstLSN, lastLSN uint64
	if len(recs) > 0 {
		firstLSN = recs[0].LSN
		lastLSN = recs[len(recs)-1].LSN
		if flags&batchFlagPerShardLSN != 0 {
			minL, maxL := recs[0].LSN, recs[0].LSN
			for i := 1; i < len(recs); i++ {
				if recs[i].LSN < minL {
					minL = recs[i].LSN
				}
				if recs[i].LSN > maxL {
					maxL = recs[i].LSN
				}
			}
			firstLSN = minL
			lastLSN = maxL
		}
	}

	frame = frameBuf[:BatchHeaderSize+payloadLen]
	copy(frame[0:4], batchMagic[:])
	frame[4] = batchVersion
	frame[5] = flags
	frame[6] = 0
	frame[7] = 0
	binary.LittleEndian.PutUint32(frame[8:12], uint32(payloadLen))
	binary.LittleEndian.PutUint32(frame[12:16], uint32(len(raw)))
	binary.LittleEndian.PutUint32(frame[16:20], uint32(len(recs)))
	binary.LittleEndian.PutUint64(frame[20:28], firstLSN)
	binary.LittleEndian.PutUint64(frame[28:36], lastLSN)

	crc := computeBatchCRC32C(segID, frame[4:36], frame[BatchHeaderSize:])
	binary.LittleEndian.PutUint32(frame[36:40], crc)
	return frame, len(raw), compressed, nil
}

func decodeBatchHeader(buf []byte) (batchHeader, error) {
	if len(buf) < BatchHeaderSize {
		return batchHeader{}, errors.New("short batch header")
	}
	if buf[0] != batchMagic[0] || buf[1] != batchMagic[1] || buf[2] != batchMagic[2] || buf[3] != batchMagic[3] {
		return batchHeader{}, errors.New("bad batch magic")
	}
	h := batchHeader{
		Version:       buf[4],
		Flags:         buf[5],
		Reserved:      binary.LittleEndian.Uint16(buf[6:8]),
		CompressedLen: binary.LittleEndian.Uint32(buf[8:12]),
		RawLen:        binary.LittleEndian.Uint32(buf[12:16]),
		RecordCount:   binary.LittleEndian.Uint32(buf[16:20]),
		FirstLSN:      binary.LittleEndian.Uint64(buf[20:28]),
		LastLSN:       binary.LittleEndian.Uint64(buf[28:36]),
		CRC32C:        binary.LittleEndian.Uint32(buf[36:40]),
	}
	if h.Version != batchVersion {
		return batchHeader{}, fmt.Errorf("%w: unsupported batch version %d", errUnsupportedBatchFormat, h.Version)
	}
	if h.Flags & ^(batchFlagLZ4|batchFlagPerShardLSN|batchFlagHasCommits) != 0 {
		return batchHeader{}, fmt.Errorf("%w: unknown batch flags 0x%x", errUnsupportedBatchFormat, h.Flags)
	}
	if h.Reserved != 0 {
		return batchHeader{}, fmt.Errorf("%w: non-zero batch reserved bytes", errUnsupportedBatchFormat)
	}
	isCommitOnly := h.RecordCount == 0 && h.Flags&batchFlagHasCommits != 0
	if (!isCommitOnly && h.RecordCount == 0) || h.RawLen == 0 || h.CompressedLen == 0 {
		return batchHeader{}, errors.New("empty batch dimensions")
	}
	if h.RawLen > maxDecodableBatchRawBytes {
		return batchHeader{}, fmt.Errorf("batch raw size %d exceeds limit", h.RawLen)
	}
	if uint64(h.RecordCount)*recordHeaderSize > uint64(h.RawLen) {
		return batchHeader{}, fmt.Errorf("%w: batch record count %d exceeds raw size %d", ErrCorruptBatch, h.RecordCount, h.RawLen)
	}
	if h.Flags&batchFlagLZ4 == 0 {
		if h.CompressedLen != h.RawLen {
			return batchHeader{}, errors.New("uncompressed batch length mismatch")
		}
	} else if h.CompressedLen > maxDecodableBatchRawBytes {
		return batchHeader{}, fmt.Errorf("batch compressed size %d exceeds limit", h.CompressedLen)
	}
	if isCommitOnly {
		if h.FirstLSN != 0 || h.LastLSN != 0 {
			return batchHeader{}, errors.New("invalid batch LSN range")
		}
	} else if h.Flags&batchFlagPerShardLSN != 0 {
		if h.FirstLSN > h.LastLSN {
			return batchHeader{}, errors.New("invalid batch LSN range")
		}
	} else if h.FirstLSN == 0 || h.FirstLSN > h.LastLSN {
		return batchHeader{}, errors.New("invalid batch LSN range")
	}
	return h, nil
}

func decodeBatchPayloadWithCommits(segID uint64, hdrBytes []byte, hdr batchHeader, payload []byte) ([]Record, []checkpointEntry, error) {
	recs, commits, _, err := decodeBatchPayloadWithCommitsInto(segID, hdrBytes, hdr, payload, nil, false, false)
	return recs, commits, err
}

// decodeBatchPayloadWithCommitsInto verifies the batch CRC32C, optionally
// decompresses LZ4 into rawScratch (when reuseRawScratch is true), and decodes
// records. When zeroCopy is true, each Record.Payload is a bounded 3-index
// subslice of the batch buffer instead of an individually allocated copy.
func decodeBatchPayloadWithCommitsInto(
	segID uint64,
	hdrBytes []byte,
	hdr batchHeader,
	payload []byte,
	rawScratch []byte,
	reuseRawScratch bool,
	zeroCopy bool,
) ([]Record, []checkpointEntry, []byte, error) {
	if uint32(len(payload)) != hdr.CompressedLen {
		return nil, nil, rawScratch, errors.New("batch payload length mismatch")
	}
	gotCRC := computeBatchCRC32C(segID, hdrBytes[4:36], payload)
	if gotCRC != hdr.CRC32C {
		return nil, nil, rawScratch, errBatchCRCMismatch
	}

	var raw []byte
	if hdr.Flags&batchFlagLZ4 != 0 {
		rawLen := int(hdr.RawLen)
		if reuseRawScratch {
			if cap(rawScratch) < rawLen {
				rawScratch = make([]byte, rawLen)
			} else {
				rawScratch = rawScratch[:rawLen]
			}
			raw = rawScratch
		} else {
			raw = make([]byte, rawLen)
		}
		n, err := lz4.UncompressBlock(payload, raw)
		if err != nil {
			return nil, nil, rawScratch, fmt.Errorf("lz4 decompress: %w", err)
		}
		if uint32(n) != hdr.RawLen {
			return nil, nil, rawScratch, fmt.Errorf("lz4 decompress size %d, want %d", n, hdr.RawLen)
		}
	} else {
		raw = payload
	}

	recs := make([]Record, 0, hdr.RecordCount)
	off := 0
	perShard := hdr.Flags&batchFlagPerShardLSN != 0
	var prevLSN uint64
	var prevByShard map[uint32]uint64
	var minLSN, maxLSN uint64
	if perShard {
		prevByShard = make(map[uint32]uint64)
	}
	for i := uint32(0); i < hdr.RecordCount; i++ {
		rec, nextOff, err := decodeRecordAt(raw, off, zeroCopy)
		if err != nil {
			return nil, nil, rawScratch, fmt.Errorf("record %d: %w", i, err)
		}
		if perShard {
			if rec.Type == RecShardReset || rec.Type == RecShardTruncate {
				prevByShard[rec.ShardID] = rec.LSN
			} else {
				if rec.LSN == 0 {
					return nil, nil, rawScratch, fmt.Errorf("record %d zero LSN", i)
				}
				if prev, ok := prevByShard[rec.ShardID]; ok && rec.LSN <= prev {
					return nil, nil, rawScratch, fmt.Errorf("record %d shard %d non-monotonic LSN %d after %d", i, rec.ShardID, rec.LSN, prev)
				}
				prevByShard[rec.ShardID] = rec.LSN
			}
			if i == 0 || rec.LSN < minLSN {
				minLSN = rec.LSN
			}
			if i == 0 || rec.LSN > maxLSN {
				maxLSN = rec.LSN
			}
		} else {
			if rec.LSN == 0 || (i > 0 && rec.LSN <= prevLSN) {
				return nil, nil, rawScratch, fmt.Errorf("record %d non-monotonic LSN %d after %d", i, rec.LSN, prevLSN)
			}
			prevLSN = rec.LSN
		}
		off = nextOff
		recs = append(recs, rec)
	}

	var commits []checkpointEntry
	if hdr.Flags&batchFlagHasCommits != 0 {
		if len(raw)-off < 4 {
			return nil, nil, rawScratch, errors.New("truncated batch commit watermark count")
		}
		commitCount := binary.LittleEndian.Uint32(raw[off : off+4])
		off += 4
		if commitCount == 0 {
			return nil, nil, rawScratch, errors.New("empty batch commit watermark section")
		}
		need := uint64(commitCount) * uint64(checkpointEntrySize)
		if need != uint64(len(raw)-off) {
			return nil, nil, rawScratch, fmt.Errorf("batch commit watermark length mismatch: have %d, want %d", len(raw)-off, need)
		}
		var ok bool
		commits, ok = decodeCheckpointEntries(raw, off, commitCount)
		if !ok {
			return nil, nil, rawScratch, errors.New("unsorted batch commit watermarks")
		}
		for _, c := range commits {
			if c.LSN == 0 {
				return nil, nil, rawScratch, errors.New("zero LSN in batch commit watermarks")
			}
		}
	} else if off != len(raw) {
		return nil, nil, rawScratch, fmt.Errorf("trailing %d bytes after %d records", len(raw)-off, hdr.RecordCount)
	}
	if hdr.RecordCount == 0 {
		if hdr.FirstLSN != 0 || hdr.LastLSN != 0 || len(commits) == 0 {
			return nil, nil, rawScratch, errors.New("invalid commit-only batch")
		}
	} else if perShard {
		if minLSN != hdr.FirstLSN || maxLSN != hdr.LastLSN {
			return nil, nil, rawScratch, errors.New("batch header LSN bounds mismatch")
		}
	} else if recs[0].LSN != hdr.FirstLSN || recs[len(recs)-1].LSN != hdr.LastLSN {
		return nil, nil, rawScratch, errors.New("batch header LSN bounds mismatch")
	}
	return recs, commits, rawScratch, nil
}

// Segment footer layout (variable length, immediately preceding SegmentTrailer):
//
//	Header (24 bytes):
//	  [0..4)   FooterMagic  "IFTR"
//	  [4..8)   EntryCount   uint32 LE
//	  [8..16)  MinLSN       uint64 LE
//	  [16..24) MaxLSN       uint64 LE
//	Entries (EntryCount * 48 bytes, sorted ascending by ShardID):
//	  [0..4)   ShardID        uint32 LE
//	  [4..8)   FirstOff       uint32 LE
//	  [8..12)  LastOff        uint32 LE
//	  [12..20) MinLSN         uint64 LE
//	  [20..28) MaxLSN         uint64 LE
//	  [28..32) RecordCount    uint32 LE
//	  [32..40) LastTerm       uint64 LE
//	  [40..48) LastPrefixHash uint64 LE
//	Optional Commit Watermarks (present iff trailerFlagHasCommits is set):
//	  [0..4)   CommitCount    uint32 LE (M > 0)
//	  [4..4+12*M) Committed entries sorted ascending by ShardID:
//	    [0..4)  ShardID uint32 LE
//	    [4..12) LSN     uint64 LE
//
// Segment trailer layout (24 bytes at EOF):
//
//	[0..8)   FooterOff    uint64 LE
//	[8..12)  FooterLen    uint32 LE
//	[12..16) FooterCRC32C uint32 LE (CRC32C over SegmentID_LE8 || SealNonce_LE8 || footerBytes || trailer[0..12) || trailer[16..24))
//	[16..20) TrailerMagic "IEND"
//	[20..22) Version      uint16 LE (1)
//	[22..24) Flags        uint16 LE (bit0 = PerShardLSN, bit1 = HasShardReset, bit2 = HasCommits)
//
// The (SegmentID, SealNonce) salt ties the footer to its own segment header.
// Record payloads are user input, so without the unguessable per-segment
// nonce salt a payload that ends with a footer and trailer could make Open
// treat the active segment as sealed.
type segmentTrailer struct {
	FooterOff    uint64
	FooterLen    uint32
	FooterCRC32C uint32
	Version      uint16
	Flags        uint16
}

type segmentFooter struct {
	MinLSN       uint64
	MaxLSN       uint64
	TotalRecords uint32
	Spans        []ShardSpan
	Commits      []checkpointEntry
	// FirstBatchOff is the smallest span FirstOff, which must equal the
	// segment's dataOff (offset of the first batch frame).
	FirstBatchOff int64
	// LastBatchOff is the largest span LastOff, which is the offset of the
	// last batch frame before the footer.
	LastBatchOff  int64
	PerShardLSN   bool
	HasShardReset bool
}

func computeFooterCRC32C(segID, sealNonce uint64, footerBytes []byte, trBytes []byte) uint32 {
	var saltBytes [16]byte
	binary.LittleEndian.PutUint64(saltBytes[0:8], segID)
	binary.LittleEndian.PutUint64(saltBytes[8:16], sealNonce)
	crc := crc32.Update(0, crc32cTable, saltBytes[:])
	crc = crc32.Update(crc, crc32cTable, footerBytes)
	crc = crc32.Update(crc, crc32cTable, trBytes[0:12])
	return crc32.Update(crc, crc32cTable, trBytes[16:24])
}

// encodeFooterAndTrailer encodes the footer and trailer of a segment salted
// with its (SegmentID, SealNonce).
func encodeFooterAndTrailer(segID, sealNonce uint64, footerOff uint64, minLSN, maxLSN uint64, spans []ShardSpan, commits []checkpointEntry, trailerFlags uint16) ([]byte, error) {
	footerLen64 := uint64(footerHeaderSize) + uint64(len(spans))*uint64(shardSpanSize)
	if len(commits) > 0 {
		trailerFlags |= trailerFlagHasCommits
		footerLen64 += 4 + uint64(len(commits))*uint64(checkpointEntrySize)
	}
	if uint64(len(spans)) > math.MaxUint32 || uint64(len(commits)) > math.MaxUint32 || footerLen64 > math.MaxUint32 {
		return nil, fmt.Errorf("footer length %d exceeds uint32", footerLen64)
	}
	footerLen := int(footerLen64)
	buf := make([]byte, footerLen+SegmentTrailerSize)

	copy(buf[0:4], footerMagic[:])
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(spans)))
	binary.LittleEndian.PutUint64(buf[8:16], minLSN)
	binary.LittleEndian.PutUint64(buf[16:24], maxLSN)

	off := footerHeaderSize
	for i := range spans {
		sp := &spans[i]
		binary.LittleEndian.PutUint32(buf[off:off+4], sp.ShardID)
		binary.LittleEndian.PutUint32(buf[off+4:off+8], sp.FirstOff)
		binary.LittleEndian.PutUint32(buf[off+8:off+12], sp.LastOff)
		binary.LittleEndian.PutUint64(buf[off+12:off+20], sp.MinLSN)
		binary.LittleEndian.PutUint64(buf[off+20:off+28], sp.MaxLSN)
		binary.LittleEndian.PutUint32(buf[off+28:off+32], sp.RecordCount)
		binary.LittleEndian.PutUint64(buf[off+32:off+40], sp.LastTerm)
		binary.LittleEndian.PutUint64(buf[off+40:off+48], sp.LastPrefixHash)
		off += shardSpanSize
	}

	if len(commits) > 0 {
		binary.LittleEndian.PutUint32(buf[off:off+4], uint32(len(commits)))
		off += 4
		for _, c := range commits {
			binary.LittleEndian.PutUint32(buf[off:off+4], c.ShardID)
			binary.LittleEndian.PutUint64(buf[off+4:off+12], c.LSN)
			off += checkpointEntrySize
		}
	}

	tr := buf[footerLen:]
	binary.LittleEndian.PutUint64(tr[0:8], footerOff)
	binary.LittleEndian.PutUint32(tr[8:12], uint32(footerLen))
	copy(tr[16:20], trailerMagic[:])
	binary.LittleEndian.PutUint16(tr[20:22], trailerVersion)
	binary.LittleEndian.PutUint16(tr[22:24], trailerFlags)
	binary.LittleEndian.PutUint32(tr[12:16], computeFooterCRC32C(segID, sealNonce, buf[:footerLen], tr))

	return buf, nil
}

func parseSegmentTrailerRaw(tr []byte) (segmentTrailer, error) {
	if len(tr) < SegmentTrailerSize {
		return segmentTrailer{}, errors.New("short segment trailer")
	}
	if tr[16] != trailerMagic[0] || tr[17] != trailerMagic[1] || tr[18] != trailerMagic[2] || tr[19] != trailerMagic[3] {
		return segmentTrailer{}, errors.New("bad trailer magic")
	}
	return segmentTrailer{
		FooterOff:    binary.LittleEndian.Uint64(tr[0:8]),
		FooterLen:    binary.LittleEndian.Uint32(tr[8:12]),
		FooterCRC32C: binary.LittleEndian.Uint32(tr[12:16]),
		Version:      binary.LittleEndian.Uint16(tr[20:22]),
		Flags:        binary.LittleEndian.Uint16(tr[22:24]),
	}, nil
}

func decodeSegmentTrailer(tr []byte) (segmentTrailer, error) {
	parsed, err := parseSegmentTrailerRaw(tr)
	if err != nil {
		return segmentTrailer{}, err
	}
	if parsed.Version != trailerVersion {
		return segmentTrailer{}, fmt.Errorf("%w: unsupported trailer version %d", errUnsupportedTrailerFormat, parsed.Version)
	}
	if parsed.Flags & ^(trailerFlagPerShardLSN|trailerFlagHasShardReset|trailerFlagHasCommits) != 0 {
		return segmentTrailer{}, fmt.Errorf("%w: unsupported trailer flags 0x%x", errUnsupportedTrailerFormat, parsed.Flags)
	}
	return parsed, nil
}

// decodeSegmentFooter decodes the footer of a segment salted with
// (segID, sealNonce) whose batch frames begin at dataOff.  A sealed segment
// always contains at least one record, so a footer with no spans is rejected.
func decodeSegmentFooter(segID, sealNonce uint64, dataOff int64, footerBytes []byte, trBytes []byte, tr segmentTrailer) (segmentFooter, error) {
	if len(footerBytes) < footerHeaderSize {
		return segmentFooter{}, errors.New("short footer")
	}
	if computeFooterCRC32C(segID, sealNonce, footerBytes, trBytes) != tr.FooterCRC32C {
		return segmentFooter{}, errors.New("footer crc mismatch")
	}
	if footerBytes[0] != footerMagic[0] || footerBytes[1] != footerMagic[1] || footerBytes[2] != footerMagic[2] || footerBytes[3] != footerMagic[3] {
		return segmentFooter{}, errors.New("bad footer magic")
	}
	entryCount := binary.LittleEndian.Uint32(footerBytes[4:8])
	if entryCount == 0 {
		return segmentFooter{}, errors.New("footer has no shard spans")
	}
	spansEnd := uint64(footerHeaderSize) + uint64(entryCount)*uint64(shardSpanSize)
	var commits []checkpointEntry
	if tr.Flags&trailerFlagHasCommits != 0 {
		if spansEnd+4 > uint64(len(footerBytes)) {
			return segmentFooter{}, errors.New("footer commit section truncated")
		}
		commitCount := binary.LittleEndian.Uint32(footerBytes[spansEnd : spansEnd+4])
		if commitCount == 0 {
			return segmentFooter{}, errors.New("footer commit section empty")
		}
		expectedLen := spansEnd + 4 + uint64(commitCount)*uint64(checkpointEntrySize)
		if expectedLen != uint64(len(footerBytes)) {
			return segmentFooter{}, errors.New("footer length mismatch")
		}
		var ok bool
		commits, ok = decodeCheckpointEntries(footerBytes, int(spansEnd+4), commitCount)
		if !ok {
			return segmentFooter{}, errors.New("unsorted commit watermarks in footer")
		}
		for _, c := range commits {
			if c.LSN == 0 {
				return segmentFooter{}, errors.New("zero LSN commit watermark in footer")
			}
		}
	} else if spansEnd != uint64(len(footerBytes)) {
		return segmentFooter{}, errors.New("footer length mismatch")
	}
	allowZeroLSN := tr.Flags&(trailerFlagPerShardLSN|trailerFlagHasShardReset) != 0
	minLSN := binary.LittleEndian.Uint64(footerBytes[8:16])
	maxLSN := binary.LittleEndian.Uint64(footerBytes[16:24])
	if (!allowZeroLSN && minLSN == 0) || minLSN > maxLSN {
		return segmentFooter{}, errors.New("invalid footer LSN range")
	}

	spans := make([]ShardSpan, entryCount)
	var totalRecords uint32
	var firstBatchOff int64
	var lastBatchOff int64
	off := footerHeaderSize
	for i := uint32(0); i < entryCount; i++ {
		sp := ShardSpan{
			ShardID:        binary.LittleEndian.Uint32(footerBytes[off : off+4]),
			FirstOff:       binary.LittleEndian.Uint32(footerBytes[off+4 : off+8]),
			LastOff:        binary.LittleEndian.Uint32(footerBytes[off+8 : off+12]),
			MinLSN:         binary.LittleEndian.Uint64(footerBytes[off+12 : off+20]),
			MaxLSN:         binary.LittleEndian.Uint64(footerBytes[off+20 : off+28]),
			RecordCount:    binary.LittleEndian.Uint32(footerBytes[off+28 : off+32]),
			LastTerm:       binary.LittleEndian.Uint64(footerBytes[off+32 : off+40]),
			LastPrefixHash: binary.LittleEndian.Uint64(footerBytes[off+40 : off+48]),
		}
		if i > 0 && sp.ShardID <= spans[i-1].ShardID {
			return segmentFooter{}, errors.New("unsorted shard spans in footer")
		}
		if sp.RecordCount == 0 {
			return segmentFooter{}, errors.New("shard span has zero records")
		}
		if uint64(sp.FirstOff) < uint64(dataOff) || sp.LastOff < sp.FirstOff || uint64(sp.LastOff) >= tr.FooterOff {
			return segmentFooter{}, errors.New("shard span offset out of bounds")
		}
		if (!allowZeroLSN && sp.MinLSN == 0) || sp.MinLSN > sp.MaxLSN || sp.MinLSN < minLSN || sp.MaxLSN > maxLSN {
			return segmentFooter{}, errors.New("invalid shard span LSN range")
		}
		totalRecords += sp.RecordCount
		if i == 0 || int64(sp.FirstOff) < firstBatchOff {
			firstBatchOff = int64(sp.FirstOff)
		}
		lastBatchOff = max(lastBatchOff, int64(sp.LastOff))
		spans[i] = sp
		off += shardSpanSize
	}

	return segmentFooter{
		MinLSN:        minLSN,
		MaxLSN:        maxLSN,
		TotalRecords:  totalRecords,
		Spans:         spans,
		Commits:       commits,
		FirstBatchOff: firstBatchOff,
		LastBatchOff:  lastBatchOff,
		PerShardLSN:   tr.Flags&trailerFlagPerShardLSN != 0,
		HasShardReset: tr.Flags&trailerFlagHasShardReset != 0,
	}, nil
}
