package cold

import (
	"encoding/binary"
	"hash/crc32"
	"math"
	"sort"

	"github.com/cespare/xxhash/v2"
	"github.com/oklog/ulid/v2"
)

const (
	// EventsInlineSegIdx marks ManifestHeader.EventsSegIdx when EventsBytes are
	// stored inline inside the Manifest record rather than in a data segment.
	EventsInlineSegIdx uint8 = 0xFF

	// MaxTombstonesPerPage is the number of 32-byte TombstoneEntries that fit
	// inside a single 4 KiB RecTombstoneBatch record (4096 - 68) / 32 = 125.
	MaxTombstonesPerPage = (PageSize - RecordHeaderSize) / TombstoneEntrySize
)

// ColdStep is a neutral representation of an immutable step stored in the cold
// tier, decoupled from pkg/experimental/statestore/record/engine internals.
type ColdStep struct {
	ID         string
	Data       []byte
	StackIndex uint16
	Flags      uint16
}

// ColdRunData is the neutral cold-run DTO written to and read from Store.
type ColdRunData struct {
	RunID       ulid.ULID
	Generation  uint32
	MetaBytes   []byte
	DeferBytes  []byte
	StepInBytes []byte
	EventsBytes []byte
	StackIDs    []string
	Steps       []ColdStep
	// Summary is stored with the RecNormalRun or RecManifest record, and
	// Recover returns it.
	Summary Summary
}

// ColdMeta is returned by ReadMetadata without reading DeferBytes, StepInputs,
// Events, or Steps.
type ColdMeta struct {
	RunID      ulid.ULID
	Generation uint32
	MetaBytes  []byte
	StepCount  uint32
	IsManifest bool
}

// TombstoneEntry is a 32-byte cold delete marker persisted in RecTombstoneBatch.
// WALlsn is an optional in-memory-only WAL LSN fence (0 = unfenced) used by
// FlushTombstonesUpTo and SealActiveBlockUpTo so cold tombstones never hit disk
// before their corresponding WAL record is durable.
type TombstoneEntry struct {
	RunID      ulid.ULID
	Generation uint32
	WALlsn     uint64
}

// SegmentEntry is a 24-byte Manifest SegmentTable descriptor pointing to either
// a dedicated oversized single-record segment (SegFlagOversized) or a packed
// RecDeltaSegment inside StreamKindRunDelta (SegFlagDelta):
//
//	[SegID:8][Offset:4][Length:4][PayloadCRC32C:4][Flags:1][Reserved:3]
type SegmentEntry struct {
	SegID         uint64
	Offset        uint32 // page-aligned coldlog record offset in segment (>= HeaderSize)
	Length        uint32 // payload byte length (after 68 B RecordHeaderSize)
	PayloadCRC32C uint32 // coldlog payload CRC32C
	Flags         uint8
}

func encodeSegmentEntry(dst []byte, s SegmentEntry) {
	binary.LittleEndian.PutUint64(dst[0:8], s.SegID)
	binary.LittleEndian.PutUint32(dst[8:12], s.Offset)
	binary.LittleEndian.PutUint32(dst[12:16], s.Length)
	binary.LittleEndian.PutUint32(dst[16:20], s.PayloadCRC32C)
	dst[20] = s.Flags
	dst[21] = 0
	dst[22] = 0
	dst[23] = 0
}

func decodeSegmentEntry(src []byte) (SegmentEntry, error) {
	if src[21] != 0 || src[22] != 0 || src[23] != 0 {
		return SegmentEntry{}, ErrCorruptData
	}
	return SegmentEntry{
		SegID:         binary.LittleEndian.Uint64(src[0:8]),
		Offset:        binary.LittleEndian.Uint32(src[8:12]),
		Length:        binary.LittleEndian.Uint32(src[12:16]),
		PayloadCRC32C: binary.LittleEndian.Uint32(src[16:20]),
		Flags:         src[20],
	}, nil
}

// StepDirEntry is a 24-byte sorted index entry locating a single framed step
// within either a NormalRun's Steps section (SegIdx == 0) or a Manifest's
// SegmentTable (at seg[SegIdx], OffsetInSeg).
type StepDirEntry struct {
	StepIDHash  uint64
	SegIdx      uint8
	OffsetInSeg uint32 // 24-bit unsigned integer (0..16,777,215)
	Len         uint32 // full framed step length (up to 16 MiB + framing)
	CRC32C      uint32 // CRC32C of the framed step bytes
	StackIndex  uint16
	Flags       uint16
}

func encodeStepDirEntry(dst []byte, e StepDirEntry) {
	binary.LittleEndian.PutUint64(dst[0:8], e.StepIDHash)
	dst[8] = e.SegIdx
	dst[9] = byte(e.OffsetInSeg)
	dst[10] = byte(e.OffsetInSeg >> 8)
	dst[11] = byte(e.OffsetInSeg >> 16)
	binary.LittleEndian.PutUint32(dst[12:16], e.Len)
	binary.LittleEndian.PutUint32(dst[16:20], e.CRC32C)
	binary.LittleEndian.PutUint16(dst[20:22], e.StackIndex)
	binary.LittleEndian.PutUint16(dst[22:24], e.Flags)
}

func decodeStepDirEntry(src []byte) StepDirEntry {
	off := uint32(src[9]) | (uint32(src[10]) << 8) | (uint32(src[11]) << 16)
	return StepDirEntry{
		StepIDHash:  binary.LittleEndian.Uint64(src[0:8]),
		SegIdx:      src[8],
		OffsetInSeg: off,
		Len:         binary.LittleEndian.Uint32(src[12:16]),
		CRC32C:      binary.LittleEndian.Uint32(src[16:20]),
		StackIndex:  binary.LittleEndian.Uint16(src[20:22]),
		Flags:       binary.LittleEndian.Uint16(src[22:24]),
	}
}

func stepIDHash(id string) uint64 {
	return xxhash.Sum64String(id)
}

func sortStepDir(dir []StepDirEntry) {
	sort.Slice(dir, func(i, j int) bool {
		if dir[i].StepIDHash != dir[j].StepIDHash {
			return dir[i].StepIDHash < dir[j].StepIDHash
		}
		return dir[i].StackIndex < dir[j].StackIndex
	})
}

func lookupStepDirByHash(dir []StepDirEntry, hash uint64) []StepDirEntry {
	idx := sort.Search(len(dir), func(i int) bool {
		return dir[i].StepIDHash >= hash
	})
	if idx >= len(dir) || dir[idx].StepIDHash != hash {
		return nil
	}
	end := idx + 1
	for end < len(dir) && dir[end].StepIDHash == hash {
		end++
	}
	return dir[idx:end]
}

// Step frame format: [IDLen:2][ID][DataLen:4][Data][CRC32C:4].
const stepFrameOverhead = 2 + 4 + 4

func stepFrameSize(step ColdStep) int {
	return stepFrameOverhead + len(step.ID) + len(step.Data)
}

func encodeStepFrame(step ColdStep) ([]byte, error) {
	if len(step.Data) > MaxStepBytes {
		return nil, ErrStepTooLarge
	}
	if len(step.ID) > math.MaxUint16 {
		return nil, ErrCorruptData
	}
	buf := make([]byte, stepFrameSize(step))
	encodeStepFrameInto(buf, step)
	return buf, nil
}

func encodeStepFrameInto(buf []byte, step ColdStep) int {
	binary.LittleEndian.PutUint16(buf[0:2], uint16(len(step.ID)))
	copy(buf[2:2+len(step.ID)], step.ID)
	off := 2 + len(step.ID)
	binary.LittleEndian.PutUint32(buf[off:off+4], uint32(len(step.Data)))
	off += 4
	copy(buf[off:off+len(step.Data)], step.Data)
	off += len(step.Data)
	binary.LittleEndian.PutUint32(buf[off:off+4], crc32c(buf[:off]))
	return off + 4
}

func decodeStepFrame(buf []byte) (string, []byte, error) {
	if len(buf) < stepFrameOverhead {
		return "", nil, ErrCorruptData
	}
	idLen := int(binary.LittleEndian.Uint16(buf[0:2]))
	if 2+idLen+4+4 > len(buf) {
		return "", nil, ErrCorruptData
	}
	off := 2 + idLen
	dataLen := uint64(binary.LittleEndian.Uint32(buf[off : off+4]))
	off += 4
	if uint64(off)+dataLen+4 != uint64(len(buf)) {
		return "", nil, ErrCorruptData
	}
	dataEnd := off + int(dataLen)
	wantCRC := binary.LittleEndian.Uint32(buf[dataEnd : dataEnd+4])
	if crc32c(buf[:dataEnd]) != wantCRC {
		return "", nil, ErrCorruptData
	}
	id := string(buf[2 : 2+idLen])
	data := make([]byte, int(dataLen))
	copy(data, buf[off:dataEnd])
	return id, data, nil
}

func stackIDsEncodedSize(ids []string) (int, error) {
	total := 4
	for _, id := range ids {
		if len(id) > math.MaxUint16 {
			return 0, ErrCorruptData
		}
		total += 2 + len(id)
	}
	return total, nil
}

func encodeStackIDsInto(buf []byte, ids []string) int {
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(ids)))
	off := 4
	for _, id := range ids {
		binary.LittleEndian.PutUint16(buf[off:off+2], uint16(len(id)))
		off += 2
		copy(buf[off:off+len(id)], id)
		off += len(id)
	}
	return off
}

func encodeStackIDs(ids []string) ([]byte, error) {
	total, err := stackIDsEncodedSize(ids)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, total)
	encodeStackIDsInto(buf, ids)
	return buf, nil
}

func decodeStackIDs(buf []byte) ([]string, error) {
	if len(buf) == 0 {
		return nil, nil
	}
	if len(buf) < 4 {
		return nil, ErrCorruptData
	}
	cnt := binary.LittleEndian.Uint32(buf[0:4])
	if cnt == 0 {
		if len(buf) != 4 {
			return nil, ErrCorruptData
		}
		return nil, nil
	}
	// Each stack ID occupies at least 2 bytes (uint16 length prefix).
	if uint64(cnt)*2 > uint64(len(buf)-4) {
		return nil, ErrCorruptData
	}
	out := make([]string, 0, int(cnt))
	off := 4
	for i := uint32(0); i < cnt; i++ {
		if off+2 > len(buf) {
			return nil, ErrCorruptData
		}
		l := int(binary.LittleEndian.Uint16(buf[off : off+2]))
		off += 2
		if off+l > len(buf) {
			return nil, ErrCorruptData
		}
		out = append(out, string(buf[off:off+l]))
		off += l
	}
	if off != len(buf) {
		return nil, ErrCorruptData
	}
	return out, nil
}

// NeedleHeader is the 64-byte Layout 1 header placed immediately after the
// 72-byte RecordHeader in RecNormalRun records. All section offsets are
// relative to the start of the RecNormalRun payload (byte 72 of the record).
type NeedleHeader struct {
	Version    uint16
	MetaPages  uint16
	MetaLen    uint32
	MetaCRC32C uint32
	DeferOff   uint32
	DeferLen   uint32
	StepInOff  uint32
	StepInLen  uint32
	EventsOff  uint32
	EventsLen  uint32
	StackOff   uint32
	StackLen   uint32
	StepDirOff uint32
	StepDirLen uint32
	StepsOff   uint32
	StepsLen   uint32
	StepCount  uint32
}

func encodeNeedleHeader(dst []byte, h NeedleHeader, metaBytes []byte) {
	binary.LittleEndian.PutUint16(dst[0:2], FormatVersion)
	binary.LittleEndian.PutUint16(dst[2:4], h.MetaPages)
	binary.LittleEndian.PutUint32(dst[4:8], h.MetaLen)
	binary.LittleEndian.PutUint32(dst[12:16], h.DeferOff)
	binary.LittleEndian.PutUint32(dst[16:20], h.DeferLen)
	binary.LittleEndian.PutUint32(dst[20:24], h.StepInOff)
	binary.LittleEndian.PutUint32(dst[24:28], h.StepInLen)
	binary.LittleEndian.PutUint32(dst[28:32], h.EventsOff)
	binary.LittleEndian.PutUint32(dst[32:36], h.EventsLen)
	binary.LittleEndian.PutUint32(dst[36:40], h.StackOff)
	binary.LittleEndian.PutUint32(dst[40:44], h.StackLen)
	binary.LittleEndian.PutUint32(dst[44:48], h.StepDirOff)
	binary.LittleEndian.PutUint32(dst[48:52], h.StepDirLen)
	binary.LittleEndian.PutUint32(dst[52:56], h.StepsOff)
	binary.LittleEndian.PutUint32(dst[56:60], h.StepsLen)
	binary.LittleEndian.PutUint32(dst[60:64], h.StepCount)

	crc := crc32.Update(0, crc32cTable, dst[0:8])
	crc = crc32.Update(crc, crc32cTable, dst[12:64])
	crc = crc32.Update(crc, crc32cTable, metaBytes)
	binary.LittleEndian.PutUint32(dst[8:12], crc)
}

func decodeNeedleHeader(src []byte) (NeedleHeader, error) {
	if len(src) < NeedleHeaderSize {
		return NeedleHeader{}, ErrCorruptData
	}
	ver := binary.LittleEndian.Uint16(src[0:2])
	if ver != FormatVersion {
		return NeedleHeader{}, ErrCorruptData
	}
	h := NeedleHeader{
		Version:    ver,
		MetaPages:  binary.LittleEndian.Uint16(src[2:4]),
		MetaLen:    binary.LittleEndian.Uint32(src[4:8]),
		MetaCRC32C: binary.LittleEndian.Uint32(src[8:12]),
		DeferOff:   binary.LittleEndian.Uint32(src[12:16]),
		DeferLen:   binary.LittleEndian.Uint32(src[16:20]),
		StepInOff:  binary.LittleEndian.Uint32(src[20:24]),
		StepInLen:  binary.LittleEndian.Uint32(src[24:28]),
		EventsOff:  binary.LittleEndian.Uint32(src[28:32]),
		EventsLen:  binary.LittleEndian.Uint32(src[32:36]),
		StackOff:   binary.LittleEndian.Uint32(src[36:40]),
		StackLen:   binary.LittleEndian.Uint32(src[40:44]),
		StepDirOff: binary.LittleEndian.Uint32(src[44:48]),
		StepDirLen: binary.LittleEndian.Uint32(src[48:52]),
		StepsOff:   binary.LittleEndian.Uint32(src[52:56]),
		StepsLen:   binary.LittleEndian.Uint32(src[56:60]),
		StepCount:  binary.LittleEndian.Uint32(src[60:64]),
	}
	if h.MetaPages == 0 || int(h.MetaPages) >= BlockPages {
		return NeedleHeader{}, ErrCorruptData
	}
	return h, nil
}

func verifyNeedleMetaCRC(hdrBytes []byte, metaBytes []byte, want uint32) bool {
	crc := crc32.Update(0, crc32cTable, hdrBytes[0:8])
	crc = crc32.Update(crc, crc32cTable, hdrBytes[12:64])
	crc = crc32.Update(crc, crc32cTable, metaBytes)
	return crc == want
}

func shouldUseNormalRun(data *ColdRunData) (bool, error) {
	total := int64(RecordHeaderSize+NeedleHeaderSize) +
		int64(len(data.MetaBytes)) +
		int64(len(data.DeferBytes)) +
		int64(len(data.StepInBytes)) +
		int64(len(data.EventsBytes)) +
		4 // stack count

	for _, id := range data.StackIDs {
		total += 2 + int64(len(id))
	}
	singleLargeStep := false
	for _, st := range data.Steps {
		if len(st.Data) > MaxStepBytes {
			return false, ErrStepTooLarge
		}
		fsize := int64(stepFrameSize(st))
		if len(st.Data) > NormalRunMaxBytes || fsize > NormalRunMaxBytes {
			singleLargeStep = true
		}
		total += StepDirEntrySize + fsize
	}
	if total > MaxRunBytes+1<<20 { // allow framing overhead above 32 MiB raw payload
		return false, ErrRunTooLarge
	}
	if singleLargeStep || total > NormalRunMaxBytes {
		return false, nil
	}
	return true, nil
}

// normalRunPayloadSize validates data and returns the exact encoded byte length
// of a Layout 1 RecNormalRun payload (without the 72-byte RecordHeader).
func normalRunPayloadSize(data *ColdRunData) (int, error) {
	stackLen, err := stackIDsEncodedSize(data.StackIDs)
	if err != nil {
		return 0, err
	}
	stepsLen := 0
	for _, st := range data.Steps {
		if len(st.Data) > MaxStepBytes {
			return 0, ErrStepTooLarge
		}
		if len(st.ID) > math.MaxUint16 {
			return 0, ErrCorruptData
		}
		stepsLen += stepFrameSize(st)
	}
	return NeedleHeaderSize +
		len(data.MetaBytes) +
		len(data.DeferBytes) +
		len(data.StepInBytes) +
		len(data.EventsBytes) +
		stackLen +
		len(data.Steps)*StepDirEntrySize +
		stepsLen, nil
}

// encodeNormalRunPayloadInto serializes data directly into dst (whose length
// must equal normalRunPayloadSize(data)) with zero intermediate payload copies.
func encodeNormalRunPayloadInto(dst []byte, data *ColdRunData) error {
	stackLen, err := stackIDsEncodedSize(data.StackIDs)
	if err != nil {
		return err
	}
	stepDirLen := len(data.Steps) * StepDirEntrySize

	metaPages := pagesForBytes(RecordHeaderSize + NeedleHeaderSize + len(data.MetaBytes))
	off := NeedleHeaderSize + len(data.MetaBytes)
	nh := NeedleHeader{
		Version:   FormatVersion,
		MetaPages: metaPages,
		MetaLen:   uint32(len(data.MetaBytes)),
	}

	nh.DeferOff = uint32(off)
	nh.DeferLen = uint32(len(data.DeferBytes))
	off += len(data.DeferBytes)

	nh.StepInOff = uint32(off)
	nh.StepInLen = uint32(len(data.StepInBytes))
	off += len(data.StepInBytes)

	nh.EventsOff = uint32(off)
	nh.EventsLen = uint32(len(data.EventsBytes))
	off += len(data.EventsBytes)

	nh.StackOff = uint32(off)
	nh.StackLen = uint32(stackLen)
	off += stackLen

	nh.StepDirOff = uint32(off)
	nh.StepDirLen = uint32(stepDirLen)
	off += stepDirLen

	nh.StepsOff = uint32(off)
	nh.StepCount = uint32(len(data.Steps))

	var stepDirStack [32]StepDirEntry
	var stepDir []StepDirEntry
	if len(data.Steps) <= len(stepDirStack) {
		stepDir = stepDirStack[:0]
	} else {
		stepDir = make([]StepDirEntry, 0, len(data.Steps))
	}

	stepRelOff := 0
	for _, st := range data.Steps {
		if len(st.Data) > MaxStepBytes {
			return ErrStepTooLarge
		}
		if len(st.ID) > math.MaxUint16 {
			return ErrCorruptData
		}
		fsize := stepFrameSize(st)
		frame := dst[off+stepRelOff : off+stepRelOff+fsize]
		encodeStepFrameInto(frame, st)
		stepDir = append(stepDir, StepDirEntry{
			StepIDHash:  xxhash.Sum64String(st.ID),
			SegIdx:      0,
			OffsetInSeg: uint32(stepRelOff),
			Len:         uint32(fsize),
			CRC32C:      crc32c(frame),
			StackIndex:  st.StackIndex,
			Flags:       st.Flags,
		})
		stepRelOff += fsize
	}
	nh.StepsLen = uint32(stepRelOff)

	sortStepDir(stepDir)
	for i, e := range stepDir {
		encodeStepDirEntry(dst[int(nh.StepDirOff)+i*StepDirEntrySize:], e)
	}

	copy(dst[NeedleHeaderSize:NeedleHeaderSize+len(data.MetaBytes)], data.MetaBytes)
	copy(dst[nh.DeferOff:nh.DeferOff+nh.DeferLen], data.DeferBytes)
	copy(dst[nh.StepInOff:nh.StepInOff+nh.StepInLen], data.StepInBytes)
	copy(dst[nh.EventsOff:nh.EventsOff+nh.EventsLen], data.EventsBytes)
	encodeStackIDsInto(dst[nh.StackOff:nh.StackOff+nh.StackLen], data.StackIDs)
	encodeNeedleHeader(dst[0:NeedleHeaderSize], nh, data.MetaBytes)
	return nil
}

// encodeNormalRunPayload serializes a ColdRunData into Layout 1 RecNormalRun
// payload bytes (without the 72-byte RecordHeader).
func encodeNormalRunPayload(data *ColdRunData) ([]byte, error) {
	total, err := normalRunPayloadSize(data)
	if err != nil {
		return nil, err
	}
	payload := make([]byte, total)
	if err := encodeNormalRunPayloadInto(payload, data); err != nil {
		return nil, err
	}
	return payload, nil
}

func checkSliceRange(total int, off, length uint32) (int, int, error) {
	return checkSliceRange64(total, uint64(off), uint64(length))
}

func checkSliceRange64(total int, off, length uint64) (int, int, error) {
	if total < 0 {
		return 0, 0, ErrCorruptData
	}
	t := uint64(total)
	if off > t || length > t-off {
		return 0, 0, ErrCorruptData
	}
	return int(off), int(off + length), nil
}

func cloneBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func decodeNormalRunPayload(runID ulid.ULID, gen uint32, payload []byte) (*ColdRunData, error) {
	nh, err := decodeNeedleHeader(payload)
	if err != nil {
		return nil, err
	}
	metaStart, metaEnd, err := checkSliceRange(len(payload), NeedleHeaderSize, nh.MetaLen)
	if err != nil {
		return nil, err
	}
	metaBytes := payload[metaStart:metaEnd]
	if !verifyNeedleMetaCRC(payload[0:NeedleHeaderSize], metaBytes, nh.MetaCRC32C) {
		return nil, ErrCorruptData
	}
	defS, defE, err := checkSliceRange(len(payload), nh.DeferOff, nh.DeferLen)
	if err != nil {
		return nil, err
	}
	siS, siE, err := checkSliceRange(len(payload), nh.StepInOff, nh.StepInLen)
	if err != nil {
		return nil, err
	}
	evS, evE, err := checkSliceRange(len(payload), nh.EventsOff, nh.EventsLen)
	if err != nil {
		return nil, err
	}
	stS, stE, err := checkSliceRange(len(payload), nh.StackOff, nh.StackLen)
	if err != nil {
		return nil, err
	}
	dirS, dirE, err := checkSliceRange(len(payload), nh.StepDirOff, nh.StepDirLen)
	if err != nil {
		return nil, err
	}
	spS, spE, err := checkSliceRange(len(payload), nh.StepsOff, nh.StepsLen)
	if err != nil {
		return nil, err
	}
	if uint64(nh.StepCount)*StepDirEntrySize != uint64(dirE-dirS) {
		return nil, ErrCorruptData
	}

	stackIDs, err := decodeStackIDs(payload[stS:stE])
	if err != nil {
		return nil, err
	}

	stepsRegion := payload[spS:spE]
	steps := make([]ColdStep, 0, int(nh.StepCount))
	for i := uint32(0); i < nh.StepCount; i++ {
		e := decodeStepDirEntry(payload[dirS+int(i)*StepDirEntrySize:])
		sStart, sEnd, err := checkSliceRange(len(stepsRegion), e.OffsetInSeg, e.Len)
		if err != nil {
			return nil, err
		}
		frame := stepsRegion[sStart:sEnd]
		if crc32c(frame) != e.CRC32C {
			return nil, ErrCorruptData
		}
		id, stepData, err := decodeStepFrame(frame)
		if err != nil {
			return nil, err
		}
		steps = append(steps, ColdStep{
			ID:         id,
			Data:       stepData,
			StackIndex: e.StackIndex,
			Flags:      e.Flags,
		})
	}
	// Restore stack order for deterministic ColdRunData output.
	sort.Slice(steps, func(i, j int) bool {
		if steps[i].StackIndex != steps[j].StackIndex {
			return steps[i].StackIndex < steps[j].StackIndex
		}
		return steps[i].ID < steps[j].ID
	})

	return &ColdRunData{
		RunID:       runID,
		Generation:  gen,
		MetaBytes:   cloneBytes(metaBytes),
		DeferBytes:  cloneBytes(payload[defS:defE]),
		StepInBytes: cloneBytes(payload[siS:siE]),
		EventsBytes: cloneBytes(payload[evS:evE]),
		StackIDs:    stackIDs,
		Steps:       steps,
	}, nil
}

// ManifestHeader is the 64-byte Layout 2 header placed immediately after the
// 72-byte RecordHeader in RecManifest records.
type ManifestHeader struct {
	Version      uint16
	MetaPages    uint16
	MetaLen      uint32
	MetaCRC32C   uint32
	DeferOff     uint32
	DeferLen     uint32
	StepInOff    uint32
	StepInLen    uint32
	EventsOff    uint32
	EventsLen    uint32
	StackOff     uint32
	StackLen     uint32
	SegTableOff  uint32
	StepDirOff   uint32
	StepCount    uint32
	SegCount     uint16
	EventsSegIdx uint8
	Flags        uint8
	EventsCRC32C uint32
}

func encodeManifestHeader(dst []byte, h ManifestHeader, metaBytes []byte) {
	binary.LittleEndian.PutUint16(dst[0:2], FormatVersion)
	binary.LittleEndian.PutUint16(dst[2:4], h.MetaPages)
	binary.LittleEndian.PutUint32(dst[4:8], h.MetaLen)
	binary.LittleEndian.PutUint32(dst[12:16], h.DeferOff)
	binary.LittleEndian.PutUint32(dst[16:20], h.DeferLen)
	binary.LittleEndian.PutUint32(dst[20:24], h.StepInOff)
	binary.LittleEndian.PutUint32(dst[24:28], h.StepInLen)
	binary.LittleEndian.PutUint32(dst[28:32], h.EventsOff)
	binary.LittleEndian.PutUint32(dst[32:36], h.EventsLen)
	binary.LittleEndian.PutUint32(dst[36:40], h.StackOff)
	binary.LittleEndian.PutUint32(dst[40:44], h.StackLen)
	binary.LittleEndian.PutUint32(dst[44:48], h.SegTableOff)
	binary.LittleEndian.PutUint32(dst[48:52], h.StepDirOff)
	binary.LittleEndian.PutUint32(dst[52:56], h.StepCount)
	binary.LittleEndian.PutUint16(dst[56:58], h.SegCount)
	dst[58] = h.EventsSegIdx
	dst[59] = h.Flags
	binary.LittleEndian.PutUint32(dst[60:64], h.EventsCRC32C)

	crc := crc32.Update(0, crc32cTable, dst[0:8])
	crc = crc32.Update(crc, crc32cTable, dst[12:64])
	crc = crc32.Update(crc, crc32cTable, metaBytes)
	binary.LittleEndian.PutUint32(dst[8:12], crc)
}

func decodeManifestHeader(src []byte) (ManifestHeader, error) {
	if len(src) < ManifestHeaderSize {
		return ManifestHeader{}, ErrCorruptData
	}
	ver := binary.LittleEndian.Uint16(src[0:2])
	if ver != FormatVersion {
		return ManifestHeader{}, ErrCorruptData
	}
	h := ManifestHeader{
		Version:      ver,
		MetaPages:    binary.LittleEndian.Uint16(src[2:4]),
		MetaLen:      binary.LittleEndian.Uint32(src[4:8]),
		MetaCRC32C:   binary.LittleEndian.Uint32(src[8:12]),
		DeferOff:     binary.LittleEndian.Uint32(src[12:16]),
		DeferLen:     binary.LittleEndian.Uint32(src[16:20]),
		StepInOff:    binary.LittleEndian.Uint32(src[20:24]),
		StepInLen:    binary.LittleEndian.Uint32(src[24:28]),
		EventsOff:    binary.LittleEndian.Uint32(src[28:32]),
		EventsLen:    binary.LittleEndian.Uint32(src[32:36]),
		StackOff:     binary.LittleEndian.Uint32(src[36:40]),
		StackLen:     binary.LittleEndian.Uint32(src[40:44]),
		SegTableOff:  binary.LittleEndian.Uint32(src[44:48]),
		StepDirOff:   binary.LittleEndian.Uint32(src[48:52]),
		StepCount:    binary.LittleEndian.Uint32(src[52:56]),
		SegCount:     binary.LittleEndian.Uint16(src[56:58]),
		EventsSegIdx: src[58],
		Flags:        src[59],
		EventsCRC32C: binary.LittleEndian.Uint32(src[60:64]),
	}
	if h.MetaPages == 0 || int(h.MetaPages) >= BlockPages || h.SegCount > MaxSegmentsPerManifest {
		return ManifestHeader{}, ErrCorruptData
	}
	return h, nil
}

// parsedManifest contains the decoded contents of a RecManifest payload.
type parsedManifest struct {
	RunID        ulid.ULID
	Generation   uint32
	Summary      Summary
	Header       ManifestHeader
	MetaBytes    []byte
	DeferBytes   []byte
	StepInBytes  []byte
	InlineEvents []byte
	StackIDs     []string
	Segments     []SegmentEntry
	StepDir      []StepDirEntry
}

func encodeManifestPayload(m *parsedManifest) ([]byte, error) {
	if len(m.Segments) > MaxSegmentsPerManifest {
		return nil, ErrRunTooLarge
	}
	stackBytes, err := encodeStackIDs(m.StackIDs)
	if err != nil {
		return nil, err
	}
	sortStepDir(m.StepDir)

	segTableBytes := make([]byte, len(m.Segments)*SegmentEntrySize)
	for i, seg := range m.Segments {
		encodeSegmentEntry(segTableBytes[i*SegmentEntrySize:], seg)
	}
	stepDirBytes := make([]byte, len(m.StepDir)*StepDirEntrySize)
	for i, e := range m.StepDir {
		encodeStepDirEntry(stepDirBytes[i*StepDirEntrySize:], e)
	}

	metaPages := pagesForBytes(RecordHeaderSize + ManifestHeaderSize + len(m.MetaBytes))
	off := ManifestHeaderSize + len(m.MetaBytes)

	mh := m.Header
	mh.Version = FormatVersion
	mh.MetaPages = metaPages
	mh.MetaLen = uint32(len(m.MetaBytes))

	mh.DeferOff = uint32(off)
	mh.DeferLen = uint32(len(m.DeferBytes))
	off += len(m.DeferBytes)

	mh.StepInOff = uint32(off)
	mh.StepInLen = uint32(len(m.StepInBytes))
	off += len(m.StepInBytes)

	if mh.EventsSegIdx == EventsInlineSegIdx {
		mh.EventsOff = uint32(off)
		mh.EventsLen = uint32(len(m.InlineEvents))
		mh.EventsCRC32C = crc32c(m.InlineEvents)
		off += len(m.InlineEvents)
	}

	mh.StackOff = uint32(off)
	mh.StackLen = uint32(len(stackBytes))
	off += len(stackBytes)

	mh.SegTableOff = uint32(off)
	mh.SegCount = uint16(len(m.Segments))
	off += len(segTableBytes)

	mh.StepDirOff = uint32(off)
	mh.StepCount = uint32(len(m.StepDir))
	off += len(stepDirBytes)

	payload := make([]byte, off)
	copy(payload[ManifestHeaderSize:ManifestHeaderSize+len(m.MetaBytes)], m.MetaBytes)
	copy(payload[mh.DeferOff:mh.DeferOff+mh.DeferLen], m.DeferBytes)
	copy(payload[mh.StepInOff:mh.StepInOff+mh.StepInLen], m.StepInBytes)
	if mh.EventsSegIdx == EventsInlineSegIdx {
		copy(payload[mh.EventsOff:mh.EventsOff+mh.EventsLen], m.InlineEvents)
	}
	copy(payload[mh.StackOff:mh.StackOff+mh.StackLen], stackBytes)
	copy(payload[mh.SegTableOff:mh.SegTableOff+uint32(len(segTableBytes))], segTableBytes)
	copy(payload[mh.StepDirOff:mh.StepDirOff+uint32(len(stepDirBytes))], stepDirBytes)
	encodeManifestHeader(payload[0:ManifestHeaderSize], mh, m.MetaBytes)
	return payload, nil
}

func decodeManifestPayload(runID ulid.ULID, gen uint32, payload []byte) (*parsedManifest, error) {
	mh, err := decodeManifestHeader(payload)
	if err != nil {
		return nil, err
	}
	metaS, metaE, err := checkSliceRange(len(payload), ManifestHeaderSize, mh.MetaLen)
	if err != nil {
		return nil, err
	}
	metaBytes := payload[metaS:metaE]
	if !verifyNeedleMetaCRC(payload[0:ManifestHeaderSize], metaBytes, mh.MetaCRC32C) {
		return nil, ErrCorruptData
	}
	defS, defE, err := checkSliceRange(len(payload), mh.DeferOff, mh.DeferLen)
	if err != nil {
		return nil, err
	}
	siS, siE, err := checkSliceRange(len(payload), mh.StepInOff, mh.StepInLen)
	if err != nil {
		return nil, err
	}
	var inlineEvents []byte
	if mh.EventsSegIdx == EventsInlineSegIdx {
		evS, evE, err := checkSliceRange(len(payload), mh.EventsOff, mh.EventsLen)
		if err != nil {
			return nil, err
		}
		inlineEvents = cloneBytes(payload[evS:evE])
	}
	stS, stE, err := checkSliceRange(len(payload), mh.StackOff, mh.StackLen)
	if err != nil {
		return nil, err
	}
	stackIDs, err := decodeStackIDs(payload[stS:stE])
	if err != nil {
		return nil, err
	}
	segLen := uint64(mh.SegCount) * SegmentEntrySize
	segS, segE, err := checkSliceRange64(len(payload), uint64(mh.SegTableOff), segLen)
	if err != nil {
		return nil, err
	}
	if mh.EventsSegIdx != EventsInlineSegIdx && mh.EventsLen > 0 && uint16(mh.EventsSegIdx) >= mh.SegCount {
		return nil, ErrCorruptData
	}
	segments := make([]SegmentEntry, mh.SegCount)
	for i := range segments {
		se, err := decodeSegmentEntry(payload[segS+i*SegmentEntrySize : segE])
		if err != nil {
			return nil, err
		}
		segments[i] = se
	}
	dirLen := uint64(mh.StepCount) * StepDirEntrySize
	dirS, dirE, err := checkSliceRange64(len(payload), uint64(mh.StepDirOff), dirLen)
	if err != nil {
		return nil, err
	}
	if uint64(mh.StepCount)*StepDirEntrySize != uint64(dirE-dirS) {
		return nil, ErrCorruptData
	}
	stepDir := make([]StepDirEntry, int(mh.StepCount))
	for i := range stepDir {
		stepDir[i] = decodeStepDirEntry(payload[dirS+i*StepDirEntrySize : dirE])
	}

	return &parsedManifest{
		RunID:        runID,
		Generation:   gen,
		Header:       mh,
		MetaBytes:    cloneBytes(metaBytes),
		DeferBytes:   cloneBytes(payload[defS:defE]),
		StepInBytes:  cloneBytes(payload[siS:siE]),
		InlineEvents: inlineEvents,
		StackIDs:     stackIDs,
		Segments:     segments,
		StepDir:      stepDir,
	}, nil
}

func encodeTombstoneBatch(entries []TombstoneEntry) []byte {
	buf := make([]byte, len(entries)*TombstoneEntrySize)
	for i, e := range entries {
		off := i * TombstoneEntrySize
		copy(buf[off:off+16], e.RunID[:])
		binary.LittleEndian.PutUint32(buf[off+16:off+20], e.Generation)
	}
	return buf
}

func decodeTombstoneBatch(payload []byte) ([]TombstoneEntry, error) {
	if len(payload)%TombstoneEntrySize != 0 {
		return nil, ErrCorruptData
	}
	cnt := len(payload) / TombstoneEntrySize
	out := make([]TombstoneEntry, cnt)
	for i := 0; i < cnt; i++ {
		off := i * TombstoneEntrySize
		copy(out[i].RunID[:], payload[off:off+16])
		out[i].Generation = binary.LittleEndian.Uint32(payload[off+16 : off+20])
	}
	return out, nil
}
