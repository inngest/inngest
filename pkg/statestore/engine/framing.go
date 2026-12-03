package engine

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"sort"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/oklog/ulid/v2"
)

const (
	hotRunHeaderMagic   uint32 = 0x52554E48 // "RUNH"
	hotRunHeaderVersion uint16 = 2
	hotRunHeaderSize           = 256
	headChunkInlineCap         = (4 << 10) - hotRunHeaderSize // 3840 bytes

	// inlineMaxSteps caps how many framed steps may reside inline inside a
	// run's 4 KB HeadChunk before promoting to external StepHead/StepDir/Stack
	// chunks. Scanning <= 16 framed steps in 3 KB of L1 cache takes ~25 ns with
	// zero extra slab allocations.
	inlineMaxSteps = 16

	// maxAutoStepChunkClass caps automatic progressive chunk-size growth on
	// step and stack chains at Class 3 (256 KB). Overflow classes 4 (1 MB) and
	// 5 (4 MB) are used ONLY when a single step frame itself exceeds 256 KB.
	maxAutoStepChunkClass = 3

	// Header flags stored in hotRunHeader.Flags.
	hdrFlagHasAI             uint16 = 1 << 0
	hdrFlagForceStepPlan     uint16 = 1 << 1
	hdrFlagStartedAtSet      uint16 = 1 << 2
	hdrFlagScheduledAtSet    uint16 = 1 << 3
	hdrFlagMigrated          uint16 = 1 << 4
	hdrFlagColdDelta         uint16 = 1 << 5
	hdrFlagColdHasStepInputs uint16 = 1 << 6
	hdrFlagHasLiveIdem       uint16 = 1 << 7

	// Common 16-byte header for linked slab chunks:
	//   [nextHandle:8][usedBytes:4][meta:4]
	chunkHeaderSize = 16

	// Step chunk meta flags.
	stepChunkNormal       uint32 = 0
	stepChunkSpannedStart uint32 = 1
	stepChunkSpannedCont  uint32 = 2

	// StepDir entry size (32 bytes per slot):
	//   [hash:8][handle:8][offset:4][frameLen:4][stackIndex:4][flags:4]
	stepDirSlotSize           = 32
	stepDirFlagMaybeInbox uint32 = 1 << 0

	// Step binary frame overhead: [stepIDLen:2][dataLen:4][crc32c:4] = 10 bytes.
	stepFrameOverhead = 2 + 4 + 4

	// Maximum chunk-chain hops before treating a chain as corrupt/cyclic.
	maxChainHops = 65536

	// MetaAux optional field bitmask.
	auxBitSpanID          uint16 = 1 << 0
	auxBitBatchID         uint16 = 1 << 1
	auxBitEventIDs        uint16 = 1 << 2
	auxBitReplayID        uint16 = 1 << 3
	auxBitOriginalRunID   uint16 = 1 << 4
	auxBitPriority        uint16 = 1 << 5
	auxBitConcurrency     uint16 = 1 << 6
	auxBitContext         uint16 = 1 << 7
	auxBitSemaphores      uint16 = 1 << 8
	auxBitPrevIdemKeys    uint16 = 1 << 9
	auxBitIdemExpiresAtMS uint16 = 1 << 10
	auxBitLocalKeys       uint16 = 1 << 11
	auxBitPrevLocalKeys   uint16 = 1 << 12
	auxBitGlobalKey       uint16 = 1 << 13
	auxBitPrevGlobalKeys  uint16 = 1 << 14
)

var (
	castagnoliTable = crc32.MakeTable(crc32.Castagnoli)

	// ErrCorruptFrame is returned when an off-heap frame or header fails CRC32C,
	// version, or bounds verification.
	ErrCorruptFrame = errors.New("engine: corrupt step frame CRC32C")
)

// hotRunHeader is the fixed 256-byte binary header stored at offset 0 of every
// run's 4 KB HeadChunk.
//
// Inline HeadChunk layout (4,096 bytes total, 3,840 bytes after header):
//   [0 .. 256)                            hotRunHeader
//   [256 .. 256+InlineMetaAuxLen)         inline MetaAux (immutable, when MetaAuxHandle == 0)
//   [metaEnd .. metaEnd+InlineEventsLen)  inline Events  (immutable, when EventsHandle == 0)
//   [eventsEnd .. +InlineStepsLen)        inline framed steps growing forward (when StepHead/Dir/Stack == 0)
//   [4096-InlinePendingLen .. 4096)       inline Pending set anchored at tail (when PendingHandle == 0)
type hotRunHeader struct {
	Flags            uint16
	RunID            ulid.ULID
	FunctionID       uuid.UUID
	AppID            uuid.UUID
	EnvID            uuid.UUID
	AccountID        uuid.UUID
	FunctionVersion  int64
	RequestVersion   int64
	MetadataSize     int64
	StartedAtMS      int64
	ScheduledAtMS    int64
	EventSize        uint32
	StateSize        uint32
	StepCount        uint32
	DeferAggBytes    uint32
	StepTailOffset   uint32
	StepDirCap       uint32 // derived from StepDirHandle.Size() / stepDirSlotSize on decode
	StepDirCount     uint32
	StackCount       uint32
	DeferCount       uint16
	PendingCount     uint16
	InlineMetaAuxLen uint16
	InlineEventsLen  uint16
	InlineStepsLen   uint16
	InlinePendingLen uint16
	MetaAuxHandle    SlabHandle
	EventsHandle     SlabHandle
	StepInputsHandle SlabHandle
	StepHeadHandle   SlabHandle
	StepTailHandle   SlabHandle
	StepDirHandle    SlabHandle
	StackHeadHandle  SlabHandle
	StackTailHandle  SlabHandle
	PendingHandle    SlabHandle
	DefersHandle     SlabHandle
	InboxHandle      SlabHandle
}

func (h *hotRunHeader) inlineStepsStart() int {
	return hotRunHeaderSize + int(h.InlineMetaAuxLen) + int(h.InlineEventsLen)
}

func (h *hotRunHeader) inlineStepsEnd() int {
	return h.inlineStepsStart() + int(h.InlineStepsLen)
}

func (h *hotRunHeader) inlineFreeBytes(chunkLen int) int {
	return chunkLen - int(h.InlinePendingLen) - h.inlineStepsEnd()
}

func (h *hotRunHeader) isStepsInline() bool {
	return h.StepHeadHandle == InvalidHandle &&
		h.StepDirHandle == InvalidHandle &&
		h.StackHeadHandle == InvalidHandle
}

func (h *hotRunHeader) encode(dst []byte) {
	le := binary.LittleEndian
	le.PutUint32(dst[0:4], hotRunHeaderMagic)
	le.PutUint16(dst[4:6], hotRunHeaderVersion)
	le.PutUint16(dst[6:8], h.Flags)
	copy(dst[8:24], h.RunID[:])
	copy(dst[24:40], h.FunctionID[:])
	copy(dst[40:56], h.AppID[:])
	copy(dst[56:72], h.EnvID[:])
	copy(dst[72:88], h.AccountID[:])
	le.PutUint64(dst[88:96], uint64(h.FunctionVersion))
	le.PutUint64(dst[96:104], uint64(h.RequestVersion))
	le.PutUint64(dst[104:112], uint64(h.MetadataSize))
	le.PutUint64(dst[112:120], uint64(h.StartedAtMS))
	le.PutUint64(dst[120:128], uint64(h.ScheduledAtMS))
	le.PutUint32(dst[128:132], h.EventSize)
	le.PutUint32(dst[132:136], h.StateSize)
	le.PutUint32(dst[136:140], h.StepCount)
	le.PutUint32(dst[140:144], h.DeferAggBytes)
	le.PutUint32(dst[144:148], h.StepTailOffset)
	le.PutUint32(dst[148:152], h.StepDirCount)
	le.PutUint32(dst[152:156], h.StackCount)
	le.PutUint16(dst[156:158], h.DeferCount)
	le.PutUint16(dst[158:160], h.PendingCount)
	le.PutUint16(dst[160:162], h.InlineMetaAuxLen)
	le.PutUint16(dst[162:164], h.InlineEventsLen)
	le.PutUint16(dst[164:166], h.InlineStepsLen)
	le.PutUint16(dst[166:168], h.InlinePendingLen)
	le.PutUint64(dst[168:176], uint64(h.MetaAuxHandle))
	le.PutUint64(dst[176:184], uint64(h.EventsHandle))
	le.PutUint64(dst[184:192], uint64(h.StepInputsHandle))
	le.PutUint64(dst[192:200], uint64(h.StepHeadHandle))
	le.PutUint64(dst[200:208], uint64(h.StepTailHandle))
	le.PutUint64(dst[208:216], uint64(h.StepDirHandle))
	le.PutUint64(dst[216:224], uint64(h.StackHeadHandle))
	le.PutUint64(dst[224:232], uint64(h.StackTailHandle))
	le.PutUint64(dst[232:240], uint64(h.PendingHandle))
	le.PutUint64(dst[240:248], uint64(h.DefersHandle))
	le.PutUint64(dst[248:256], uint64(h.InboxHandle))
}

func decodeHotRunHeader(src []byte) (hotRunHeader, error) {
	if len(src) < hotRunHeaderSize {
		return hotRunHeader{}, ErrInvalidHandle
	}
	le := binary.LittleEndian
	if le.Uint32(src[0:4]) != hotRunHeaderMagic {
		return hotRunHeader{}, ErrInvalidHandle
	}
	if le.Uint16(src[4:6]) != hotRunHeaderVersion {
		return hotRunHeader{}, ErrCorruptFrame
	}
	var h hotRunHeader
	h.Flags = le.Uint16(src[6:8])
	copy(h.RunID[:], src[8:24])
	copy(h.FunctionID[:], src[24:40])
	copy(h.AppID[:], src[40:56])
	copy(h.EnvID[:], src[56:72])
	copy(h.AccountID[:], src[72:88])
	h.FunctionVersion = int64(le.Uint64(src[88:96]))
	h.RequestVersion = int64(le.Uint64(src[96:104]))
	h.MetadataSize = int64(le.Uint64(src[104:112]))
	h.StartedAtMS = int64(le.Uint64(src[112:120]))
	h.ScheduledAtMS = int64(le.Uint64(src[120:128]))
	h.EventSize = le.Uint32(src[128:132])
	h.StateSize = le.Uint32(src[132:136])
	h.StepCount = le.Uint32(src[136:140])
	h.DeferAggBytes = le.Uint32(src[140:144])
	h.StepTailOffset = le.Uint32(src[144:148])
	h.StepDirCount = le.Uint32(src[148:152])
	h.StackCount = le.Uint32(src[152:156])
	h.DeferCount = le.Uint16(src[156:158])
	h.PendingCount = le.Uint16(src[158:160])
	h.InlineMetaAuxLen = le.Uint16(src[160:162])
	h.InlineEventsLen = le.Uint16(src[162:164])
	h.InlineStepsLen = le.Uint16(src[164:166])
	h.InlinePendingLen = le.Uint16(src[166:168])
	h.MetaAuxHandle = SlabHandle(le.Uint64(src[168:176]))
	h.EventsHandle = SlabHandle(le.Uint64(src[176:184]))
	h.StepInputsHandle = SlabHandle(le.Uint64(src[184:192]))
	h.StepHeadHandle = SlabHandle(le.Uint64(src[192:200]))
	h.StepTailHandle = SlabHandle(le.Uint64(src[200:208]))
	h.StepDirHandle = SlabHandle(le.Uint64(src[208:216]))
	h.StackHeadHandle = SlabHandle(le.Uint64(src[216:224]))
	h.StackTailHandle = SlabHandle(le.Uint64(src[224:232]))
	h.PendingHandle = SlabHandle(le.Uint64(src[232:240]))
	h.DefersHandle = SlabHandle(le.Uint64(src[240:248]))
	h.InboxHandle = SlabHandle(le.Uint64(src[248:256]))

	if h.StepDirHandle != InvalidHandle {
		sz := h.StepDirHandle.Size()
		if sz < stepDirSlotSize {
			return hotRunHeader{}, ErrCorruptFrame
		}
		h.StepDirCap = uint32(sz / stepDirSlotSize)
	}

	inlineFront := uint64(hotRunHeaderSize) + uint64(h.InlineMetaAuxLen) + uint64(h.InlineEventsLen) + uint64(h.InlineStepsLen)
	inlineBack := uint64(h.InlinePendingLen)
	if inlineFront+inlineBack > uint64(len(src)) {
		return hotRunHeader{}, ErrCorruptFrame
	}
	if h.InlineStepsLen > 0 && !h.isStepsInline() {
		return hotRunHeader{}, ErrCorruptFrame
	}
	if h.InlinePendingLen > 0 && h.PendingHandle != InvalidHandle {
		return hotRunHeader{}, ErrCorruptFrame
	}
	return h, nil
}

// --- Blob Chain helpers (arbitrary-size off-heap byte buffers) ---

func writeBlobChain(alloc *SlabAllocator, data []byte, hint uint32) (SlabHandle, error) {
	if len(data) == 0 {
		return InvalidHandle, nil
	}
	if uint64(len(data)) > math.MaxUint32 {
		return InvalidHandle, ErrChunkTooLarge
	}
	totalLen := len(data)
	var head SlabHandle
	var prevChunk []byte
	rem := data

	for len(rem) > 0 {
		need := chunkHeaderSize + len(rem)
		if need > SlabSize {
			need = SlabSize
		}
		h, chunk, err := alloc.AllocHint(need, hint)
		if err != nil {
			freeChunkChain(alloc, head, hint)
			return InvalidHandle, err
		}
		avail := len(chunk) - chunkHeaderSize
		n := len(rem)
		if n > avail {
			n = avail
		}
		binary.LittleEndian.PutUint64(chunk[0:8], 0)
		binary.LittleEndian.PutUint32(chunk[8:12], uint32(n))
		if head == InvalidHandle {
			binary.LittleEndian.PutUint32(chunk[12:16], uint32(totalLen))
			head = h
		} else {
			binary.LittleEndian.PutUint32(chunk[12:16], 0)
			binary.LittleEndian.PutUint64(prevChunk[0:8], uint64(h))
		}
		copy(chunk[chunkHeaderSize:chunkHeaderSize+n], rem[:n])
		rem = rem[n:]
		prevChunk = chunk
	}
	return head, nil
}

func readBlobChain(alloc *SlabAllocator, head SlabHandle, hint uint32) ([]byte, error) {
	if head == InvalidHandle {
		return nil, nil
	}
	first, err := alloc.SliceHint(head, hint)
	if err != nil {
		return nil, err
	}
	if len(first) < chunkHeaderSize {
		return nil, ErrCorruptFrame
	}
	totalLen := uint64(binary.LittleEndian.Uint32(first[12:16]))
	firstNext := SlabHandle(binary.LittleEndian.Uint64(first[0:8]))
	firstUsed := uint64(binary.LittleEndian.Uint32(first[8:12]))

	// Fast single-chunk path (most blobs).
	if firstNext == InvalidHandle {
		if firstUsed > uint64(len(first)-chunkHeaderSize) || firstUsed != totalLen {
			return nil, ErrCorruptFrame
		}
		out := make([]byte, int(totalLen))
		copy(out, first[chunkHeaderSize:chunkHeaderSize+int(firstUsed)])
		return out, nil
	}

	// Validate full chain length before allocating output so corrupt totalLen
	// values never cause huge allocations or out-of-bounds copies.
	var sum uint64
	cur := head
	for hops := 0; cur != InvalidHandle; hops++ {
		if hops >= maxChainHops {
			return nil, ErrCorruptFrame
		}
		chunk, err := alloc.SliceHint(cur, hint)
		if err != nil {
			return nil, err
		}
		if len(chunk) < chunkHeaderSize {
			return nil, ErrCorruptFrame
		}
		used := uint64(binary.LittleEndian.Uint32(chunk[8:12]))
		if used > uint64(len(chunk)-chunkHeaderSize) {
			return nil, ErrCorruptFrame
		}
		sum += used
		if sum > totalLen {
			return nil, ErrCorruptFrame
		}
		cur = SlabHandle(binary.LittleEndian.Uint64(chunk[0:8]))
	}
	if sum != totalLen {
		return nil, ErrCorruptFrame
	}

	out := make([]byte, int(totalLen))
	off := 0
	cur = head
	for cur != InvalidHandle {
		chunk, err := alloc.SliceHint(cur, hint)
		if err != nil {
			return nil, err
		}
		next := SlabHandle(binary.LittleEndian.Uint64(chunk[0:8]))
		used := int(binary.LittleEndian.Uint32(chunk[8:12]))
		copy(out[off:off+used], chunk[chunkHeaderSize:chunkHeaderSize+used])
		off += used
		cur = next
	}
	return out, nil
}

func freeChunkChain(alloc *SlabAllocator, head SlabHandle, hint uint32) {
	cur := head
	for hops := 0; cur != InvalidHandle && hops < maxChainHops; hops++ {
		chunk, err := alloc.SliceHint(cur, hint)
		if err != nil {
			return
		}
		var next SlabHandle
		if len(chunk) >= chunkHeaderSize {
			next = SlabHandle(binary.LittleEndian.Uint64(chunk[0:8]))
		}
		_ = alloc.FreeHint(cur, hint)
		cur = next
	}
}

// --- Zero-Serialization Binary Step Framing ---
//
// Frame layout (Section 3.2):
//   [stepIDLen:2 (LE)][stepID][dataLen:4 (LE)][raw step JSON][crc32c:4 (LE)]

func stepFrameSize(stepID string, data []byte) int {
	return stepFrameOverhead + len(stepID) + len(data)
}

func encodeStepFrameInto(dst []byte, stepID string, data []byte) {
	idLen := len(stepID)
	dataLen := len(data)
	binary.LittleEndian.PutUint16(dst[0:2], uint16(idLen))
	copy(dst[2:2+idLen], stepID)
	binary.LittleEndian.PutUint32(dst[2+idLen:6+idLen], uint32(dataLen))
	copy(dst[6+idLen:6+idLen+dataLen], data)
	crc := crc32.Checksum(dst[0:6+idLen+dataLen], castagnoliTable)
	binary.LittleEndian.PutUint32(dst[6+idLen+dataLen:10+idLen+dataLen], crc)
}

func decodeAndVerifyFrame(frame []byte) (stepID []byte, data []byte, err error) {
	if len(frame) < stepFrameOverhead {
		return nil, nil, ErrCorruptFrame
	}
	idLen := int(binary.LittleEndian.Uint16(frame[0:2]))
	if uint64(stepFrameOverhead)+uint64(idLen) > uint64(len(frame)) {
		return nil, nil, ErrCorruptFrame
	}
	dataLen := uint64(binary.LittleEndian.Uint32(frame[2+idLen : 6+idLen]))
	total := uint64(stepFrameOverhead) + uint64(idLen) + dataLen
	if total != uint64(len(frame)) {
		return nil, nil, ErrCorruptFrame
	}
	dataEnd := 6 + idLen + int(dataLen)
	wantCRC := binary.LittleEndian.Uint32(frame[dataEnd : dataEnd+4])
	gotCRC := crc32.Checksum(frame[0:dataEnd], castagnoliTable)
	if gotCRC != wantCRC {
		return nil, nil, ErrCorruptFrame
	}
	return frame[2 : 2+idLen], frame[6+idLen : dataEnd], nil
}

// appendFramedStep appends a step in its final wire/disk binary framing into
// the run's step chunk chain in O(1) memcpy without touching prior steps.
// Automatic chunk-size growth is capped at Class 3 (256 KB); Class 4 (1 MB)
// and Class 5 (4 MB) are used only when a single step frame itself requires them.
// On error, hdr is left completely unmodified and zero chunks are leaked.
func appendFramedStep(alloc *SlabAllocator, hdr *hotRunHeader, stepID string, data []byte, hint uint32) (SlabHandle, uint32, uint32, error) {
	if len(stepID) > math.MaxUint16 {
		return InvalidHandle, 0, 0, fmt.Errorf("engine: stepID length %d exceeds uint16", len(stepID))
	}
	if uint64(len(data)) > uint64(math.MaxUint32-stepFrameOverhead-len(stepID)) {
		return InvalidHandle, 0, 0, fmt.Errorf("engine: step data length %d exceeds uint32 frame limit", len(data))
	}
	fLen := stepFrameSize(stepID, data)
	maxSingleChunkPayload := SlabSize - chunkHeaderSize

	// Fast path: frame fits inside a single slab chunk (<= ~4 MiB).
	if fLen <= maxSingleChunkPayload {
		if hdr.StepTailHandle != InvalidHandle {
			tailChunk, err := alloc.SliceHint(hdr.StepTailHandle, hint)
			if err != nil {
				return InvalidHandle, 0, 0, err
			}
			if len(tailChunk) < chunkHeaderSize {
				return InvalidHandle, 0, 0, ErrCorruptFrame
			}
			tailMeta := binary.LittleEndian.Uint32(tailChunk[12:16])
			tailUsed := int(hdr.StepTailOffset)
			if tailMeta == stepChunkNormal && tailUsed >= chunkHeaderSize && tailUsed+fLen <= len(tailChunk) {
				encodeStepFrameInto(tailChunk[tailUsed:tailUsed+fLen], stepID, data)
				newUsed := uint32(tailUsed + fLen)
				binary.LittleEndian.PutUint32(tailChunk[8:12], newUsed)
				hdr.StepTailOffset = newUsed
				return hdr.StepTailHandle, uint32(tailUsed), uint32(fLen), nil
			}
		}

		// Allocate a new chunk; grow size class progressively up to Class 3 (256 KB)
		// to keep chunk chains short without wasting multi-MB overflow slabs on normal runs.
		needClass := ClassForSize(chunkHeaderSize + fLen)
		if needClass < 0 {
			return InvalidHandle, 0, 0, ErrChunkTooLarge
		}
		if hdr.StepTailHandle != InvalidHandle {
			prevClass := hdr.StepTailHandle.Class()
			if prevClass >= 0 {
				growClass := prevClass + 1
				if growClass > maxAutoStepChunkClass {
					growClass = maxAutoStepChunkClass
				}
				if growClass > needClass {
					needClass = growClass
				}
			}
		}
		newH, newChunk, err := alloc.AllocClassHint(needClass, hint)
		if err != nil {
			return InvalidHandle, 0, 0, err
		}
		binary.LittleEndian.PutUint64(newChunk[0:8], 0)
		binary.LittleEndian.PutUint32(newChunk[8:12], uint32(chunkHeaderSize+fLen))
		binary.LittleEndian.PutUint32(newChunk[12:16], stepChunkNormal)
		encodeStepFrameInto(newChunk[chunkHeaderSize:chunkHeaderSize+fLen], stepID, data)

		if hdr.StepTailHandle != InvalidHandle {
			prevChunk, err := alloc.SliceHint(hdr.StepTailHandle, hint)
			if err != nil {
				_ = alloc.FreeHint(newH, hint)
				return InvalidHandle, 0, 0, err
			}
			binary.LittleEndian.PutUint64(prevChunk[0:8], uint64(newH))
		} else {
			hdr.StepHeadHandle = newH
		}
		hdr.StepTailHandle = newH
		hdr.StepTailOffset = uint32(chunkHeaderSize + fLen)
		return newH, chunkHeaderSize, uint32(fLen), nil
	}

	// Jumbo/spanned step (> ~4 MiB, up to 32 MiB): stream the exact same binary
	// frame across consecutive 4 MB chunks.
	frameBuf := make([]byte, fLen)
	encodeStepFrameInto(frameBuf, stepID, data)

	var spanHead, spanTail SlabHandle
	var prevChunk []byte
	rem := frameBuf
	for len(rem) > 0 {
		h, chunk, err := alloc.AllocClassHint(NumSizeClasses-1, hint)
		if err != nil {
			freeChunkChain(alloc, spanHead, hint)
			return InvalidHandle, 0, 0, err
		}
		avail := len(chunk) - chunkHeaderSize
		n := len(rem)
		if n > avail {
			n = avail
		}
		binary.LittleEndian.PutUint64(chunk[0:8], 0)
		binary.LittleEndian.PutUint32(chunk[8:12], uint32(chunkHeaderSize+n))
		if spanHead == InvalidHandle {
			binary.LittleEndian.PutUint32(chunk[12:16], stepChunkSpannedStart)
			spanHead = h
		} else {
			binary.LittleEndian.PutUint32(chunk[12:16], stepChunkSpannedCont)
			binary.LittleEndian.PutUint64(prevChunk[0:8], uint64(h))
		}
		copy(chunk[chunkHeaderSize:chunkHeaderSize+n], rem[:n])
		rem = rem[n:]
		spanTail = h
		prevChunk = chunk
	}

	if hdr.StepTailHandle != InvalidHandle {
		oldTail, err := alloc.SliceHint(hdr.StepTailHandle, hint)
		if err != nil {
			freeChunkChain(alloc, spanHead, hint)
			return InvalidHandle, 0, 0, err
		}
		binary.LittleEndian.PutUint64(oldTail[0:8], uint64(spanHead))
	} else {
		hdr.StepHeadHandle = spanHead
	}
	hdr.StepTailHandle = spanTail
	hdr.StepTailOffset = SlabSize // force next step onto a fresh chunk
	return spanHead, chunkHeaderSize, uint32(fLen), nil
}

// --- Inline HeadChunk Step Packing (1-Chunk Small-Run Fast Path) ---

func inlineStepsSlice(headChunk []byte, hdr *hotRunHeader) []byte {
	start := hdr.inlineStepsStart()
	return headChunk[start : start+int(hdr.InlineStepsLen)]
}

// appendInlineStep appends a binary step frame directly into HeadChunk when
// the run is in inline mode, has fewer than inlineMaxSteps steps, and has
// sufficient space before InlinePending. Returns (true, nil) if appended inline,
// (false, nil) if promotion to external chunks is needed.
func appendInlineStep(headChunk []byte, hdr *hotRunHeader, stepID string, data []byte) (bool, error) {
	if len(stepID) > math.MaxUint16 {
		return false, fmt.Errorf("engine: stepID length %d exceeds uint16", len(stepID))
	}
	if uint64(len(data)) > uint64(math.MaxUint32-stepFrameOverhead-len(stepID)) {
		return false, fmt.Errorf("engine: step data length %d exceeds uint32 frame limit", len(data))
	}
	if !hdr.isStepsInline() || hdr.StackCount >= inlineMaxSteps {
		return false, nil
	}
	fLen := stepFrameSize(stepID, data)
	if fLen > hdr.inlineFreeBytes(len(headChunk)) {
		return false, nil
	}
	end := hdr.inlineStepsEnd()
	encodeStepFrameInto(headChunk[end:end+fLen], stepID, data)
	hdr.InlineStepsLen += uint16(fLen)
	hdr.StackCount++
	return true, nil
}

// inlineStepLookup scans inline framed steps inside HeadChunk for stepID and
// CRC32C-verifies the matching frame.
func inlineStepLookup(headChunk []byte, hdr *hotRunHeader, stepID string) ([]byte, bool, error) {
	buf := inlineStepsSlice(headChunk, hdr)
	off := 0
	for off < len(buf) {
		if off+stepFrameOverhead > len(buf) {
			return nil, false, ErrCorruptFrame
		}
		idLen := int(binary.LittleEndian.Uint16(buf[off : off+2]))
		if off+stepFrameOverhead+idLen > len(buf) {
			return nil, false, ErrCorruptFrame
		}
		dataLen := uint64(binary.LittleEndian.Uint32(buf[off+2+idLen : off+6+idLen]))
		fLen := uint64(stepFrameOverhead) + uint64(idLen) + dataLen
		if uint64(off)+fLen > uint64(len(buf)) {
			return nil, false, ErrCorruptFrame
		}
		if idLen == len(stepID) && string(buf[off+2:off+2+idLen]) == stepID {
			_, data, err := decodeAndVerifyFrame(buf[off : off+int(fLen)])
			if err != nil {
				return nil, false, err
			}
			return data, true, nil
		}
		off += int(fLen)
	}
	return nil, false, nil
}

func loadAllInlineSteps(headChunk []byte, hdr *hotRunHeader, dst map[string]json.RawMessage) error {
	buf := inlineStepsSlice(headChunk, hdr)
	off := 0
	for off < len(buf) {
		if off+stepFrameOverhead > len(buf) {
			return ErrCorruptFrame
		}
		idLen := int(binary.LittleEndian.Uint16(buf[off : off+2]))
		if off+stepFrameOverhead+idLen > len(buf) {
			return ErrCorruptFrame
		}
		dataLen := uint64(binary.LittleEndian.Uint32(buf[off+2+idLen : off+6+idLen]))
		fLen := uint64(stepFrameOverhead) + uint64(idLen) + dataLen
		if uint64(off)+fLen > uint64(len(buf)) {
			return ErrCorruptFrame
		}
		sid, data, err := decodeAndVerifyFrame(buf[off : off+int(fLen)])
		if err != nil {
			return err
		}
		cp := make([]byte, len(data))
		copy(cp, data)
		dst[string(sid)] = cp
		off += int(fLen)
	}
	return nil
}

func readInlineStack(headChunk []byte, hdr *hotRunHeader) ([]string, error) {
	buf := inlineStepsSlice(headChunk, hdr)
	if len(buf) == 0 {
		return []string{}, nil
	}
	initCap := int(hdr.StackCount)
	if initCap > inlineMaxSteps {
		initCap = inlineMaxSteps
	}
	out := make([]string, 0, initCap)
	off := 0
	for off < len(buf) {
		if off+stepFrameOverhead > len(buf) {
			return nil, ErrCorruptFrame
		}
		idLen := int(binary.LittleEndian.Uint16(buf[off : off+2]))
		if off+stepFrameOverhead+idLen > len(buf) {
			return nil, ErrCorruptFrame
		}
		dataLen := uint64(binary.LittleEndian.Uint32(buf[off+2+idLen : off+6+idLen]))
		fLen := uint64(stepFrameOverhead) + uint64(idLen) + dataLen
		if uint64(off)+fLen > uint64(len(buf)) {
			return nil, ErrCorruptFrame
		}
		out = append(out, string(buf[off+2:off+2+idLen]))
		off += int(fLen)
	}
	return out, nil
}

// promoteInlineSteps copies any inline framed steps in headChunk into fresh
// external StepHead, StepDir, and Stack chunks without modifying hdr or
// headChunk. On error (including OOM), all newly allocated chunks are freed so
// the caller's inline state stays 100% intact.
func promoteInlineSteps(alloc *SlabAllocator, headChunk []byte, hdr *hotRunHeader, extraSteps int, hint uint32) (hotRunHeader, error) {
	tmp := *hdr
	tmp.InlineStepsLen = 0
	tmp.StepHeadHandle = InvalidHandle
	tmp.StepTailHandle = InvalidHandle
	tmp.StepTailOffset = 0
	tmp.StepDirHandle = InvalidHandle
	tmp.StepDirCap = 0
	tmp.StepDirCount = 0
	tmp.StackHeadHandle = InvalidHandle
	tmp.StackTailHandle = InvalidHandle
	tmp.StackCount = 0

	cleanup := func() {
		freeChunkChain(alloc, tmp.StepHeadHandle, hint)
		if tmp.StepDirHandle != InvalidHandle {
			_ = alloc.FreeHint(tmp.StepDirHandle, hint)
		}
		freeChunkChain(alloc, tmp.StackHeadHandle, hint)
	}

	dirH, dirCap, _, _, err := prepareStepDirCapacity(alloc, &tmp, int(hdr.StackCount)+extraSteps, hint)
	if err != nil {
		return hotRunHeader{}, err
	}
	tmp.StepDirHandle = dirH
	tmp.StepDirCap = dirCap

	if hdr.InlineStepsLen > 0 {
		inlineBytes := inlineStepsSlice(headChunk, hdr)
		// All inline steps fit in <= 3,840 bytes, guaranteed to fit in a single 4 KB chunk (4,080 B payload).
		stepH, stepChunk, err := alloc.AllocClassHint(0, hint)
		if err != nil {
			cleanup()
			return hotRunHeader{}, err
		}
		binary.LittleEndian.PutUint64(stepChunk[0:8], 0)
		binary.LittleEndian.PutUint32(stepChunk[8:12], uint32(chunkHeaderSize+len(inlineBytes)))
		binary.LittleEndian.PutUint32(stepChunk[12:16], stepChunkNormal)
		copy(stepChunk[chunkHeaderSize:chunkHeaderSize+len(inlineBytes)], inlineBytes)
		tmp.StepHeadHandle = stepH
		tmp.StepTailHandle = stepH
		tmp.StepTailOffset = uint32(chunkHeaderSize + len(inlineBytes))

		off := 0
		for off < len(inlineBytes) {
			if off+stepFrameOverhead > len(inlineBytes) {
				cleanup()
				return hotRunHeader{}, ErrCorruptFrame
			}
			idLen := int(binary.LittleEndian.Uint16(inlineBytes[off : off+2]))
			if off+stepFrameOverhead+idLen > len(inlineBytes) {
				cleanup()
				return hotRunHeader{}, ErrCorruptFrame
			}
			dataLen := uint64(binary.LittleEndian.Uint32(inlineBytes[off+2+idLen : off+6+idLen]))
			fLen := uint64(stepFrameOverhead) + uint64(idLen) + dataLen
			if uint64(off)+fLen > uint64(len(inlineBytes)) {
				cleanup()
				return hotRunHeader{}, ErrCorruptFrame
			}
			sid := string(inlineBytes[off+2 : off+2+idLen])
			dataBytes := inlineBytes[off+6+idLen : off+6+idLen+int(dataLen)]

			if err := appendStackID(alloc, &tmp, sid, hint); err != nil {
				cleanup()
				return hotRunHeader{}, err
			}
			var sFlags uint32
			if maybeInboxPayload(dataBytes) {
				sFlags |= stepDirFlagMaybeInbox
			}
			if _, err := stepDirInsertInto(alloc, tmp.StepDirHandle, tmp.StepDirCap, stepDirEntry{
				Hash:       stepIDHash(sid),
				Handle:     stepH,
				Offset:     uint32(chunkHeaderSize + off),
				FrameLen:   uint32(fLen),
				StackIndex: tmp.StackCount - 1,
				Flags:      sFlags,
			}, hint); err != nil {
				cleanup()
				return hotRunHeader{}, err
			}
			tmp.StepDirCount++
			off += int(fLen)
		}
	}
	return tmp, nil
}

// readStepFrame reads and CRC32C-verifies a step frame located at (handle, off, frameLen).
// Returns owned slices only when spanned; callers returning data externally must copy.
func readStepFrame(alloc *SlabAllocator, h SlabHandle, off uint32, frameLen uint32, hint uint32) (stepID []byte, data []byte, err error) {
	if frameLen < stepFrameOverhead {
		return nil, nil, ErrCorruptFrame
	}
	chunk, err := alloc.SliceHint(h, hint)
	if err != nil {
		return nil, nil, err
	}
	if len(chunk) < chunkHeaderSize {
		return nil, nil, ErrCorruptFrame
	}
	used := uint64(binary.LittleEndian.Uint32(chunk[8:12]))
	if used < chunkHeaderSize || used > uint64(len(chunk)) {
		return nil, nil, ErrCorruptFrame
	}
	meta := binary.LittleEndian.Uint32(chunk[12:16])
	if meta == stepChunkNormal {
		if uint64(off) < chunkHeaderSize || uint64(off)+uint64(frameLen) > used {
			return nil, nil, ErrCorruptFrame
		}
		return decodeAndVerifyFrame(chunk[off : off+frameLen])
	}
	if meta != stepChunkSpannedStart || uint64(off) < chunkHeaderSize || uint64(off) > used {
		return nil, nil, ErrCorruptFrame
	}

	// Verify spanned chain has enough valid bytes before allocating buf.
	var availTotal uint64
	cur := h
	firstOff := uint64(off)
	for hops := 0; availTotal < uint64(frameLen) && cur != InvalidHandle; hops++ {
		if hops >= maxChainHops {
			return nil, nil, ErrCorruptFrame
		}
		c, err := alloc.SliceHint(cur, hint)
		if err != nil {
			return nil, nil, err
		}
		if len(c) < chunkHeaderSize {
			return nil, nil, ErrCorruptFrame
		}
		cMeta := binary.LittleEndian.Uint32(c[12:16])
		if hops > 0 && cMeta != stepChunkSpannedCont {
			return nil, nil, ErrCorruptFrame
		}
		cUsed := uint64(binary.LittleEndian.Uint32(c[8:12]))
		if cUsed < firstOff || cUsed > uint64(len(c)) {
			return nil, nil, ErrCorruptFrame
		}
		avail := cUsed - firstOff
		if avail == 0 {
			return nil, nil, ErrCorruptFrame
		}
		availTotal += avail
		firstOff = chunkHeaderSize
		cur = SlabHandle(binary.LittleEndian.Uint64(c[0:8]))
	}
	if availTotal < uint64(frameLen) {
		return nil, nil, ErrCorruptFrame
	}

	// Reassemble spanned step across consecutive 4 MB chunks.
	buf := make([]byte, int(frameLen))
	copied := 0
	cur = h
	offInt := int(off)
	for copied < int(frameLen) && cur != InvalidHandle {
		c, err := alloc.SliceHint(cur, hint)
		if err != nil {
			return nil, nil, err
		}
		cUsed := int(binary.LittleEndian.Uint32(c[8:12]))
		avail := cUsed - offInt
		need := int(frameLen) - copied
		if avail > need {
			avail = need
		}
		copy(buf[copied:copied+avail], c[offInt:offInt+avail])
		copied += avail
		offInt = chunkHeaderSize
		cur = SlabHandle(binary.LittleEndian.Uint64(c[0:8]))
	}
	if copied != int(frameLen) {
		return nil, nil, ErrCorruptFrame
	}
	return decodeAndVerifyFrame(buf)
}

// stepFrameIDEquals checks whether the step frame at (h, off, frameLen) has
// stepID == target without allocating on the fast single-chunk path.
func stepFrameIDEquals(alloc *SlabAllocator, h SlabHandle, off uint32, frameLen uint32, target string, hint uint32) (bool, error) {
	if frameLen < stepFrameOverhead {
		return false, ErrCorruptFrame
	}
	chunk, err := alloc.SliceHint(h, hint)
	if err != nil {
		return false, err
	}
	if len(chunk) < chunkHeaderSize {
		return false, ErrCorruptFrame
	}
	used := uint64(binary.LittleEndian.Uint32(chunk[8:12]))
	if used < chunkHeaderSize || used > uint64(len(chunk)) {
		return false, ErrCorruptFrame
	}
	meta := binary.LittleEndian.Uint32(chunk[12:16])
	if meta == stepChunkNormal {
		if uint64(off) < chunkHeaderSize || uint64(off)+uint64(frameLen) > used {
			return false, ErrCorruptFrame
		}
		idLen := int(binary.LittleEndian.Uint16(chunk[off : off+2]))
		if uint64(off)+2+uint64(idLen) > uint64(off)+uint64(frameLen)-8 {
			return false, ErrCorruptFrame
		}
		if idLen != len(target) {
			return false, nil
		}
		return string(chunk[int(off)+2:int(off)+2+idLen]) == target, nil
	}
	// Fallback for spanned frame.
	sid, _, err := readStepFrame(alloc, h, off, frameLen, hint)
	if err != nil {
		return false, err
	}
	return string(sid) == target, nil
}

// --- Off-Heap StepDir (Open-Addressed Hash Table inside a Slab Chunk) ---

type stepDirEntry struct {
	Hash       uint64
	Handle     SlabHandle
	Offset     uint32
	FrameLen   uint32
	StackIndex uint32
	Flags      uint32
}

func stepIDHash(stepID string) uint64 {
	h := xxhash.Sum64String(stepID)
	if h == 0 {
		h = 1 // 0 is reserved for empty slot
	}
	return h
}

func readStepDirSlot(buf []byte, idx uint32) stepDirEntry {
	off := int(idx) * stepDirSlotSize
	le := binary.LittleEndian
	return stepDirEntry{
		Hash:       le.Uint64(buf[off : off+8]),
		Handle:     SlabHandle(le.Uint64(buf[off+8 : off+16])),
		Offset:     le.Uint32(buf[off+16 : off+20]),
		FrameLen:   le.Uint32(buf[off+20 : off+24]),
		StackIndex: le.Uint32(buf[off+24 : off+28]),
		Flags:      le.Uint32(buf[off+28 : off+32]),
	}
}

func writeStepDirSlot(buf []byte, idx uint32, e stepDirEntry) {
	off := int(idx) * stepDirSlotSize
	le := binary.LittleEndian
	le.PutUint64(buf[off:off+8], e.Hash)
	le.PutUint64(buf[off+8:off+16], uint64(e.Handle))
	le.PutUint32(buf[off+16:off+20], e.Offset)
	le.PutUint32(buf[off+20:off+24], e.FrameLen)
	le.PutUint32(buf[off+24:off+28], e.StackIndex)
	le.PutUint32(buf[off+28:off+32], e.Flags)
}

func validateStepDirBounds(dirBuf []byte, capSlots uint32) error {
	if capSlots == 0 || (capSlots&(capSlots-1)) != 0 {
		return ErrCorruptFrame
	}
	if uint64(capSlots)*stepDirSlotSize > uint64(len(dirBuf)) {
		return ErrCorruptFrame
	}
	return nil
}

func stepDirLookup(alloc *SlabAllocator, hdr *hotRunHeader, stepID string, hint uint32) (stepDirEntry, bool, error) {
	if hdr.StepDirHandle == InvalidHandle || hdr.StepDirCap == 0 {
		return stepDirEntry{}, false, nil
	}
	dirBuf, err := alloc.SliceHint(hdr.StepDirHandle, hint)
	if err != nil {
		return stepDirEntry{}, false, err
	}
	if err := validateStepDirBounds(dirBuf, hdr.StepDirCap); err != nil {
		return stepDirEntry{}, false, err
	}
	h := stepIDHash(stepID)
	mask := hdr.StepDirCap - 1
	idx := uint32(h) & mask
	for probes := uint32(0); probes < hdr.StepDirCap; probes++ {
		slot := readStepDirSlot(dirBuf, idx)
		if slot.Hash == 0 {
			return stepDirEntry{}, false, nil
		}
		if slot.Hash == h {
			eq, err := stepFrameIDEquals(alloc, slot.Handle, slot.Offset, slot.FrameLen, stepID, hint)
			if err != nil {
				return stepDirEntry{}, false, err
			}
			if eq {
				return slot, true, nil
			}
		}
		idx = (idx + 1) & mask
	}
	return stepDirEntry{}, false, nil
}

// prepareStepDirCapacity ensures a StepDir chunk has capacity for extra new
// entries WITHOUT mutating hdr or freeing hdr.StepDirHandle. If allocated is
// true, the caller owns dirH and MUST either commit it (and free oldDirH) or
// roll back by freeing dirH.
func prepareStepDirCapacity(alloc *SlabAllocator, hdr *hotRunHeader, extra int, hint uint32) (dirH SlabHandle, dirCap uint32, oldDirH SlabHandle, allocated bool, err error) {
	needCount := uint64(hdr.StepDirCount) + uint64(extra)
	if hdr.StepDirHandle != InvalidHandle && hdr.StepDirCap > 0 && needCount*10 <= uint64(hdr.StepDirCap)*7 {
		return hdr.StepDirHandle, hdr.StepDirCap, InvalidHandle, false, nil
	}
	newCap := uint64(hdr.StepDirCap)
	if newCap == 0 {
		newCap = (4 << 10) / stepDirSlotSize // 128 slots in 4 KB
	}
	for needCount*10 > newCap*7 {
		newCap *= 2
		if newCap > SlabSize/stepDirSlotSize {
			return InvalidHandle, 0, InvalidHandle, false, ErrChunkTooLarge
		}
	}
	needBytes := int(newCap) * stepDirSlotSize
	newClass := ClassForSize(needBytes)
	if newClass < 0 {
		return InvalidHandle, 0, InvalidHandle, false, ErrChunkTooLarge
	}
	// Use the full capacity of the chosen size class (always a power of 2).
	actualCap := uint32(SizeClasses[newClass] / stepDirSlotSize)
	newH, newBuf, err := alloc.AllocClassHint(newClass, hint)
	if err != nil {
		return InvalidHandle, 0, InvalidHandle, false, err
	}
	clear(newBuf[:int(actualCap)*stepDirSlotSize])

	if hdr.StepDirHandle != InvalidHandle {
		oldBuf, err := alloc.SliceHint(hdr.StepDirHandle, hint)
		if err != nil {
			_ = alloc.FreeHint(newH, hint)
			return InvalidHandle, 0, InvalidHandle, false, err
		}
		if err := validateStepDirBounds(oldBuf, hdr.StepDirCap); err != nil {
			_ = alloc.FreeHint(newH, hint)
			return InvalidHandle, 0, InvalidHandle, false, err
		}
		newMask := actualCap - 1
		for i := uint32(0); i < hdr.StepDirCap; i++ {
			slot := readStepDirSlot(oldBuf, i)
			if slot.Hash == 0 {
				continue
			}
			pos := uint32(slot.Hash) & newMask
			placed := false
			for probes := uint32(0); probes < actualCap; probes++ {
				if readStepDirSlot(newBuf, pos).Hash == 0 {
					writeStepDirSlot(newBuf, pos, slot)
					placed = true
					break
				}
				pos = (pos + 1) & newMask
			}
			if !placed {
				_ = alloc.FreeHint(newH, hint)
				return InvalidHandle, 0, InvalidHandle, false, ErrCorruptFrame
			}
		}
	}
	return newH, actualCap, hdr.StepDirHandle, true, nil
}

func stepDirInsertInto(alloc *SlabAllocator, dirH SlabHandle, dirCap uint32, e stepDirEntry, hint uint32) (uint32, error) {
	dirBuf, err := alloc.SliceHint(dirH, hint)
	if err != nil {
		return 0, err
	}
	if err := validateStepDirBounds(dirBuf, dirCap); err != nil {
		return 0, err
	}
	mask := dirCap - 1
	pos := uint32(e.Hash) & mask
	for probes := uint32(0); probes < dirCap; probes++ {
		if readStepDirSlot(dirBuf, pos).Hash == 0 {
			writeStepDirSlot(dirBuf, pos, e)
			return pos, nil
		}
		pos = (pos + 1) & mask
	}
	return 0, ErrCorruptFrame
}

// --- Off-Heap Stack Chain ---

func appendStackID(alloc *SlabAllocator, hdr *hotRunHeader, stepID string, hint uint32) error {
	if len(stepID) > math.MaxUint16 {
		return fmt.Errorf("engine: stepID length %d exceeds uint16", len(stepID))
	}
	need := 2 + len(stepID)
	if hdr.StackTailHandle != InvalidHandle {
		tailChunk, err := alloc.SliceHint(hdr.StackTailHandle, hint)
		if err != nil {
			return err
		}
		if len(tailChunk) < chunkHeaderSize {
			return ErrCorruptFrame
		}
		used := int(binary.LittleEndian.Uint32(tailChunk[8:12]))
		if used < chunkHeaderSize || used > len(tailChunk) {
			return ErrCorruptFrame
		}
		if used+need <= len(tailChunk) {
			binary.LittleEndian.PutUint16(tailChunk[used:used+2], uint16(len(stepID)))
			copy(tailChunk[used+2:used+need], stepID)
			newUsed := uint32(used + need)
			binary.LittleEndian.PutUint32(tailChunk[8:12], newUsed)
			cnt := binary.LittleEndian.Uint32(tailChunk[12:16])
			binary.LittleEndian.PutUint32(tailChunk[12:16], cnt+1)
			hdr.StackCount++
			return nil
		}
	}

	needClass := ClassForSize(chunkHeaderSize + need)
	if needClass < 0 {
		return ErrChunkTooLarge
	}
	if hdr.StackTailHandle != InvalidHandle {
		prevClass := hdr.StackTailHandle.Class()
		if prevClass >= 0 {
			growClass := prevClass + 1
			if growClass > maxAutoStepChunkClass {
				growClass = maxAutoStepChunkClass
			}
			if growClass > needClass {
				needClass = growClass
			}
		}
	}
	newH, newChunk, err := alloc.AllocClassHint(needClass, hint)
	if err != nil {
		return err
	}
	binary.LittleEndian.PutUint64(newChunk[0:8], 0)
	binary.LittleEndian.PutUint32(newChunk[8:12], uint32(chunkHeaderSize+need))
	binary.LittleEndian.PutUint32(newChunk[12:16], 1)
	binary.LittleEndian.PutUint16(newChunk[chunkHeaderSize:chunkHeaderSize+2], uint16(len(stepID)))
	copy(newChunk[chunkHeaderSize+2:chunkHeaderSize+need], stepID)

	if hdr.StackTailHandle != InvalidHandle {
		prevChunk, err := alloc.SliceHint(hdr.StackTailHandle, hint)
		if err != nil {
			_ = alloc.FreeHint(newH, hint)
			return err
		}
		binary.LittleEndian.PutUint64(prevChunk[0:8], uint64(newH))
	} else {
		hdr.StackHeadHandle = newH
	}
	hdr.StackTailHandle = newH
	hdr.StackCount++
	return nil
}

func readStack(alloc *SlabAllocator, hdr *hotRunHeader, hint uint32) ([]string, error) {
	initCap := int(hdr.StackCount)
	if initCap > 1024 {
		initCap = 1024
	}
	out := make([]string, 0, initCap)
	cur := hdr.StackHeadHandle
	for hops := 0; cur != InvalidHandle; hops++ {
		if hops >= maxChainHops {
			return nil, ErrCorruptFrame
		}
		chunk, err := alloc.SliceHint(cur, hint)
		if err != nil {
			return nil, err
		}
		if len(chunk) < chunkHeaderSize {
			return nil, ErrCorruptFrame
		}
		next := SlabHandle(binary.LittleEndian.Uint64(chunk[0:8]))
		used := int(binary.LittleEndian.Uint32(chunk[8:12]))
		if used < chunkHeaderSize || used > len(chunk) {
			return nil, ErrCorruptFrame
		}
		off := chunkHeaderSize
		for off < used {
			if off+2 > used {
				return nil, ErrCorruptFrame
			}
			idLen := int(binary.LittleEndian.Uint16(chunk[off : off+2]))
			off += 2
			if off+idLen > used {
				return nil, ErrCorruptFrame
			}
			out = append(out, string(chunk[off:off+idLen]))
			off += idLen
		}
		cur = next
	}
	return out, nil
}

// loadAllStepsFromChain reads every step frame in the run's step chunk chain
// directly into dst (copying payload bytes so returned slices are independent).
func loadAllStepsFromChain(alloc *SlabAllocator, head SlabHandle, dst map[string]json.RawMessage, hint uint32) error {
	cur := head
	for hops := 0; cur != InvalidHandle; hops++ {
		if hops >= maxChainHops {
			return ErrCorruptFrame
		}
		chunk, err := alloc.SliceHint(cur, hint)
		if err != nil {
			return err
		}
		if len(chunk) < chunkHeaderSize {
			return ErrCorruptFrame
		}
		next := SlabHandle(binary.LittleEndian.Uint64(chunk[0:8]))
		used := int(binary.LittleEndian.Uint32(chunk[8:12]))
		if used < chunkHeaderSize || used > len(chunk) {
			return ErrCorruptFrame
		}
		meta := binary.LittleEndian.Uint32(chunk[12:16])

		if meta == stepChunkNormal {
			off := chunkHeaderSize
			for off < used {
				if off+stepFrameOverhead > used {
					return ErrCorruptFrame
				}
				idLen := int(binary.LittleEndian.Uint16(chunk[off : off+2]))
				if off+stepFrameOverhead+idLen > used {
					return ErrCorruptFrame
				}
				dataLen := uint64(binary.LittleEndian.Uint32(chunk[off+2+idLen : off+6+idLen]))
				fLen := uint64(stepFrameOverhead) + uint64(idLen) + dataLen
				if uint64(off)+fLen > uint64(used) {
					return ErrCorruptFrame
				}
				sid, data, err := decodeAndVerifyFrame(chunk[off : off+int(fLen)])
				if err != nil {
					return err
				}
				cp := make([]byte, len(data))
				copy(cp, data)
				dst[string(sid)] = cp
				off += int(fLen)
			}
			cur = next
		} else if meta == stepChunkSpannedStart {
			if chunkHeaderSize+2 > used {
				return ErrCorruptFrame
			}
			idLen := int(binary.LittleEndian.Uint16(chunk[chunkHeaderSize : chunkHeaderSize+2]))
			if chunkHeaderSize+2+idLen+4 > used {
				return ErrCorruptFrame
			}
			dataLen := uint64(binary.LittleEndian.Uint32(chunk[chunkHeaderSize+2+idLen : chunkHeaderSize+6+idLen]))
			fLen := uint64(stepFrameOverhead) + uint64(idLen) + dataLen
			if fLen > math.MaxUint32 {
				return ErrCorruptFrame
			}
			sid, data, err := readStepFrame(alloc, cur, chunkHeaderSize, uint32(fLen), hint)
			if err != nil {
				return err
			}
			cp := make([]byte, len(data))
			copy(cp, data)
			dst[string(sid)] = cp
			// Advance past all continuation chunks of this spanned frame.
			cur = next
			for contHops := 0; cur != InvalidHandle; contHops++ {
				if contHops >= maxChainHops {
					return ErrCorruptFrame
				}
				c, err := alloc.SliceHint(cur, hint)
				if err != nil {
					return err
				}
				if len(c) < chunkHeaderSize {
					return ErrCorruptFrame
				}
				if binary.LittleEndian.Uint32(c[12:16]) != stepChunkSpannedCont {
					break
				}
				cur = SlabHandle(binary.LittleEndian.Uint64(c[0:8]))
			}
		} else {
			return ErrCorruptFrame
		}
	}
	return nil
}

// --- Binary Encoding for MetaAux, Events, StepInputs, Pending, Defers, Inbox ---

func appendUint16(b []byte, v uint16) []byte {
	return binary.LittleEndian.AppendUint16(b, v)
}

func appendUint32(b []byte, v uint32) []byte {
	return binary.LittleEndian.AppendUint32(b, v)
}

func appendUint64(b []byte, v uint64) []byte {
	return binary.LittleEndian.AppendUint64(b, v)
}

func appendString16(b []byte, s string) ([]byte, error) {
	if len(s) > math.MaxUint16 {
		return nil, fmt.Errorf("engine: string length %d exceeds uint16", len(s))
	}
	b = appendUint16(b, uint16(len(s)))
	return append(b, s...), nil
}

func appendBytes32(b []byte, v []byte) ([]byte, error) {
	if uint64(len(v)) > math.MaxUint32 {
		return nil, fmt.Errorf("engine: byte slice length %d exceeds uint32", len(v))
	}
	b = appendUint32(b, uint32(len(v)))
	return append(b, v...), nil
}

// metaAuxKeys carries opaque local and global TTL keys plus expiry persisted
// in a record's MetaAux blob.
type metaAuxKeys struct {
	LocalKeys       []statestore.Key128
	PrevLocalKeys   []statestore.Key128
	GlobalKey       *statestore.GlobalKeyRef
	PrevGlobalKeys  []statestore.GlobalKeyRef
	IdemExpiresAtMS int64
}

// encodeMetaAux encodes optional Config fields, opaque local/global TTL keys
// (including prior keys preserved across Migrate overwrites), and the record's
// exact TTL expiry timestamp (when > 0) into a compact binary slice.
// IdemExpiresAtMS is placed last so Create can patch it in place on phantom
// claim recovery without changing the encoded byte length.
func encodeMetaAux(cfg *statev2.Config, keys metaAuxKeys) ([]byte, error) {
	return encodeMetaAuxInto(nil, cfg, keys)
}

func encodeMetaAuxInto(dst []byte, cfg *statev2.Config, keys metaAuxKeys) ([]byte, error) {
	var bits uint16
	if cfg.SpanID != "" {
		bits |= auxBitSpanID
	}
	if cfg.BatchID != nil {
		bits |= auxBitBatchID
	}
	if cfg.EventIDs != nil {
		bits |= auxBitEventIDs
	}
	if cfg.ReplayID != nil {
		bits |= auxBitReplayID
	}
	if cfg.OriginalRunID != nil {
		bits |= auxBitOriginalRunID
	}
	if cfg.PriorityFactor != nil {
		bits |= auxBitPriority
	}
	if cfg.CustomConcurrencyKeys != nil {
		bits |= auxBitConcurrency
	}
	if cfg.Context != nil {
		bits |= auxBitContext
	}
	if cfg.Semaphores != nil {
		bits |= auxBitSemaphores
	}
	if len(keys.LocalKeys) > 0 {
		if len(keys.LocalKeys) > math.MaxUint16 {
			return nil, fmt.Errorf("engine: localKeys count %d exceeds uint16", len(keys.LocalKeys))
		}
		bits |= auxBitLocalKeys
	}
	if len(keys.PrevLocalKeys) > 0 {
		if len(keys.PrevLocalKeys) > math.MaxUint16 {
			return nil, fmt.Errorf("engine: prevLocalKeys count %d exceeds uint16", len(keys.PrevLocalKeys))
		}
		bits |= auxBitPrevLocalKeys
	}
	if keys.GlobalKey != nil && keys.GlobalKey.Key != "" {
		bits |= auxBitGlobalKey
	}
	if len(keys.PrevGlobalKeys) > 0 {
		if len(keys.PrevGlobalKeys) > math.MaxUint16 {
			return nil, fmt.Errorf("engine: prevGlobalKeys count %d exceeds uint16", len(keys.PrevGlobalKeys))
		}
		bits |= auxBitPrevGlobalKeys
	}
	if keys.IdemExpiresAtMS > 0 {
		bits |= auxBitIdemExpiresAtMS
	}
	if bits == 0 && cfg.Idempotency == "" {
		return nil, nil
	}

	var err error
	buf := dst[:0]
	if cap(buf) == 0 {
		buf = make([]byte, 0, 128)
	}
	buf = appendUint16(buf, bits)
	if buf, err = appendString16(buf, cfg.Idempotency); err != nil {
		return nil, err
	}

	if bits&auxBitSpanID != 0 {
		if buf, err = appendString16(buf, cfg.SpanID); err != nil {
			return nil, err
		}
	}
	if bits&auxBitBatchID != 0 {
		buf = append(buf, cfg.BatchID[:]...)
	}
	if bits&auxBitEventIDs != 0 {
		if uint64(len(cfg.EventIDs)) > math.MaxUint32 {
			return nil, fmt.Errorf("engine: EventIDs count %d exceeds uint32", len(cfg.EventIDs))
		}
		buf = appendUint32(buf, uint32(len(cfg.EventIDs)))
		for _, eid := range cfg.EventIDs {
			buf = append(buf, eid[:]...)
		}
	}
	if bits&auxBitReplayID != 0 {
		buf = append(buf, cfg.ReplayID[:]...)
	}
	if bits&auxBitOriginalRunID != 0 {
		buf = append(buf, cfg.OriginalRunID[:]...)
	}
	if bits&auxBitPriority != 0 {
		buf = appendUint64(buf, uint64(*cfg.PriorityFactor))
	}
	if bits&auxBitConcurrency != 0 {
		raw, err := json.Marshal(cfg.CustomConcurrencyKeys)
		if err != nil {
			return nil, fmt.Errorf("engine: marshal custom concurrency keys: %w", err)
		}
		if buf, err = appendBytes32(buf, raw); err != nil {
			return nil, err
		}
	}
	if bits&auxBitContext != 0 {
		raw, err := json.Marshal(cfg.Context)
		if err != nil {
			return nil, fmt.Errorf("engine: marshal config context: %w", err)
		}
		if buf, err = appendBytes32(buf, raw); err != nil {
			return nil, err
		}
	}
	if bits&auxBitSemaphores != 0 {
		raw, err := json.Marshal(cfg.Semaphores)
		if err != nil {
			return nil, fmt.Errorf("engine: marshal semaphores: %w", err)
		}
		if buf, err = appendBytes32(buf, raw); err != nil {
			return nil, err
		}
	}
	if bits&auxBitLocalKeys != 0 {
		buf = appendUint16(buf, uint16(len(keys.LocalKeys)))
		for _, k := range keys.LocalKeys {
			buf = append(buf, k[:]...)
		}
	}
	if bits&auxBitPrevLocalKeys != 0 {
		buf = appendUint16(buf, uint16(len(keys.PrevLocalKeys)))
		for _, k := range keys.PrevLocalKeys {
			buf = append(buf, k[:]...)
		}
	}
	if bits&auxBitGlobalKey != 0 {
		if buf, err = appendString16(buf, keys.GlobalKey.Namespace); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, keys.GlobalKey.Key); err != nil {
			return nil, err
		}
	}
	if bits&auxBitPrevGlobalKeys != 0 {
		buf = appendUint16(buf, uint16(len(keys.PrevGlobalKeys)))
		for _, gk := range keys.PrevGlobalKeys {
			if buf, err = appendString16(buf, gk.Namespace); err != nil {
				return nil, err
			}
			if buf, err = appendString16(buf, gk.Key); err != nil {
				return nil, err
			}
		}
	}
	if bits&auxBitIdemExpiresAtMS != 0 {
		buf = appendUint64(buf, uint64(keys.IdemExpiresAtMS))
	}
	return buf, nil
}

// extractMetaAuxKeys extracts opaque local/global TTL keys and expiry from
// MetaAux without unmarshaling JSON fields (Context, Semaphores,
// CustomConcurrencyKeys).
func extractMetaAuxKeys(buf []byte) (metaAuxKeys, error) {
	if len(buf) == 0 {
		return metaAuxKeys{}, nil
	}
	if len(buf) < 4 {
		return metaAuxKeys{}, ErrCorruptFrame
	}
	le := binary.LittleEndian
	off := 0
	bits := le.Uint16(buf[off : off+2])
	off += 2

	idemLen := int(le.Uint16(buf[off : off+2]))
	off += 2
	if idemLen > len(buf)-off {
		return metaAuxKeys{}, ErrCorruptFrame
	}
	off += idemLen

	const keyBitsMask = auxBitPrevIdemKeys | auxBitIdemExpiresAtMS | auxBitLocalKeys | auxBitPrevLocalKeys | auxBitGlobalKey | auxBitPrevGlobalKeys
	if bits&keyBitsMask == 0 {
		return metaAuxKeys{}, nil
	}

	// Skip intervening optional fields by length without decoding JSON.
	if bits&auxBitSpanID != 0 {
		if len(buf)-off < 2 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		n := int(le.Uint16(buf[off : off+2]))
		off += 2
		if n > len(buf)-off {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		off += n
	}
	if bits&auxBitBatchID != 0 {
		if len(buf)-off < 16 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		off += 16
	}
	if bits&auxBitEventIDs != 0 {
		if len(buf)-off < 4 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		n := uint64(le.Uint32(buf[off : off+4]))
		off += 4
		if n*16 > uint64(len(buf)-off) {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		off += int(n * 16)
	}
	if bits&auxBitReplayID != 0 {
		if len(buf)-off < 16 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		off += 16
	}
	if bits&auxBitOriginalRunID != 0 {
		if len(buf)-off < 16 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		off += 16
	}
	if bits&auxBitPriority != 0 {
		if len(buf)-off < 8 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		off += 8
	}
	for _, bit := range [3]uint16{auxBitConcurrency, auxBitContext, auxBitSemaphores} {
		if bits&bit != 0 {
			if len(buf)-off < 4 {
				return metaAuxKeys{}, ErrCorruptFrame
			}
			n := uint64(le.Uint32(buf[off : off+4]))
			off += 4
			if n > uint64(len(buf)-off) {
				return metaAuxKeys{}, ErrCorruptFrame
			}
			off += int(n)
		}
	}

	if bits&auxBitPrevIdemKeys != 0 {
		if len(buf)-off < 2 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		cnt := int(le.Uint16(buf[off : off+2]))
		off += 2
		if uint64(cnt)*2 > uint64(len(buf)-off) {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		for i := 0; i < cnt; i++ {
			if len(buf)-off < 2 {
				return metaAuxKeys{}, ErrCorruptFrame
			}
			kl := int(le.Uint16(buf[off : off+2]))
			off += 2
			if kl > len(buf)-off {
				return metaAuxKeys{}, ErrCorruptFrame
			}
			off += kl
		}
	}

	var out metaAuxKeys
	if bits&auxBitLocalKeys != 0 {
		if len(buf)-off < 2 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		cnt := int(le.Uint16(buf[off : off+2]))
		off += 2
		if uint64(cnt)*16 > uint64(len(buf)-off) {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		out.LocalKeys = make([]statestore.Key128, cnt)
		for i := 0; i < cnt; i++ {
			copy(out.LocalKeys[i][:], buf[off:off+16])
			off += 16
		}
	}
	if bits&auxBitPrevLocalKeys != 0 {
		if len(buf)-off < 2 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		cnt := int(le.Uint16(buf[off : off+2]))
		off += 2
		if uint64(cnt)*16 > uint64(len(buf)-off) {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		out.PrevLocalKeys = make([]statestore.Key128, cnt)
		for i := 0; i < cnt; i++ {
			copy(out.PrevLocalKeys[i][:], buf[off:off+16])
			off += 16
		}
	}
	if bits&auxBitGlobalKey != 0 {
		if len(buf)-off < 2 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		nsLen := int(le.Uint16(buf[off : off+2]))
		off += 2
		if nsLen > len(buf)-off {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		ns := string(buf[off : off+nsLen])
		off += nsLen
		if len(buf)-off < 2 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		kLen := int(le.Uint16(buf[off : off+2]))
		off += 2
		if kLen > len(buf)-off {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		k := string(buf[off : off+kLen])
		off += kLen
		out.GlobalKey = &statestore.GlobalKeyRef{Namespace: ns, Key: k}
	}
	if bits&auxBitPrevGlobalKeys != 0 {
		if len(buf)-off < 2 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		cnt := int(le.Uint16(buf[off : off+2]))
		off += 2
		if uint64(cnt)*4 > uint64(len(buf)-off) {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		out.PrevGlobalKeys = make([]statestore.GlobalKeyRef, cnt)
		for i := 0; i < cnt; i++ {
			if len(buf)-off < 2 {
				return metaAuxKeys{}, ErrCorruptFrame
			}
			nsLen := int(le.Uint16(buf[off : off+2]))
			off += 2
			if nsLen > len(buf)-off {
				return metaAuxKeys{}, ErrCorruptFrame
			}
			ns := string(buf[off : off+nsLen])
			off += nsLen
			if len(buf)-off < 2 {
				return metaAuxKeys{}, ErrCorruptFrame
			}
			kLen := int(le.Uint16(buf[off : off+2]))
			off += 2
			if kLen > len(buf)-off {
				return metaAuxKeys{}, ErrCorruptFrame
			}
			k := string(buf[off : off+kLen])
			off += kLen
			out.PrevGlobalKeys[i] = statestore.GlobalKeyRef{Namespace: ns, Key: k}
		}
	}
	if bits&auxBitIdemExpiresAtMS != 0 {
		if len(buf)-off < 8 {
			return metaAuxKeys{}, ErrCorruptFrame
		}
		out.IdemExpiresAtMS = int64(le.Uint64(buf[off : off+8]))
	}
	return out, nil
}

func decodeMetaAux(buf []byte, cfg *statev2.Config) error {
	if len(buf) == 0 {
		return nil
	}
	if len(buf) < 4 {
		return ErrCorruptFrame
	}
	le := binary.LittleEndian
	off := 0
	bits := le.Uint16(buf[off : off+2])
	off += 2

	idemLen := int(le.Uint16(buf[off : off+2]))
	off += 2
	if idemLen > len(buf)-off {
		return ErrCorruptFrame
	}
	cfg.Idempotency = string(buf[off : off+idemLen])
	off += idemLen

	if bits&auxBitSpanID != 0 {
		if len(buf)-off < 2 {
			return ErrCorruptFrame
		}
		n := int(le.Uint16(buf[off : off+2]))
		off += 2
		if n > len(buf)-off {
			return ErrCorruptFrame
		}
		cfg.SpanID = string(buf[off : off+n])
		off += n
	}
	if bits&auxBitBatchID != 0 {
		if len(buf)-off < 16 {
			return ErrCorruptFrame
		}
		var u ulid.ULID
		copy(u[:], buf[off:off+16])
		off += 16
		cfg.BatchID = &u
	}
	if bits&auxBitEventIDs != 0 {
		if len(buf)-off < 4 {
			return ErrCorruptFrame
		}
		n := uint64(le.Uint32(buf[off : off+4]))
		off += 4
		if n*16 > uint64(len(buf)-off) {
			return ErrCorruptFrame
		}
		ids := make([]ulid.ULID, int(n))
		for i := range ids {
			copy(ids[i][:], buf[off:off+16])
			off += 16
		}
		cfg.EventIDs = ids
	}
	if bits&auxBitReplayID != 0 {
		if len(buf)-off < 16 {
			return ErrCorruptFrame
		}
		var u uuid.UUID
		copy(u[:], buf[off:off+16])
		off += 16
		cfg.ReplayID = &u
	}
	if bits&auxBitOriginalRunID != 0 {
		if len(buf)-off < 16 {
			return ErrCorruptFrame
		}
		var u ulid.ULID
		copy(u[:], buf[off:off+16])
		off += 16
		cfg.OriginalRunID = &u
	}
	if bits&auxBitPriority != 0 {
		if len(buf)-off < 8 {
			return ErrCorruptFrame
		}
		v := int64(le.Uint64(buf[off : off+8]))
		off += 8
		cfg.PriorityFactor = &v
	}
	if bits&auxBitConcurrency != 0 {
		if len(buf)-off < 4 {
			return ErrCorruptFrame
		}
		n := uint64(le.Uint32(buf[off : off+4]))
		off += 4
		if n > uint64(len(buf)-off) {
			return ErrCorruptFrame
		}
		var cck []statev2.CustomConcurrency
		if err := json.Unmarshal(buf[off:off+int(n)], &cck); err != nil {
			return err
		}
		cfg.CustomConcurrencyKeys = cck
		off += int(n)
	}
	if bits&auxBitContext != 0 {
		if len(buf)-off < 4 {
			return ErrCorruptFrame
		}
		n := uint64(le.Uint32(buf[off : off+4]))
		off += 4
		if n > uint64(len(buf)-off) {
			return ErrCorruptFrame
		}
		var m map[string]any
		if err := json.Unmarshal(buf[off:off+int(n)], &m); err != nil {
			return err
		}
		cfg.Context = m
		off += int(n)
	}
	if bits&auxBitSemaphores != 0 {
		if len(buf)-off < 4 {
			return ErrCorruptFrame
		}
		n := uint64(le.Uint32(buf[off : off+4]))
		off += 4
		if n > uint64(len(buf)-off) {
			return ErrCorruptFrame
		}
		var sems []constraintapi.Semaphore
		if err := json.Unmarshal(buf[off:off+int(n)], &sems); err != nil {
			return err
		}
		cfg.Semaphores = sems
		off += int(n)
	}
	if bits&auxBitPrevIdemKeys != 0 {
		if len(buf)-off < 2 {
			return ErrCorruptFrame
		}
		cnt := int(le.Uint16(buf[off : off+2]))
		off += 2
		if uint64(cnt)*2 > uint64(len(buf)-off) {
			return ErrCorruptFrame
		}
		for i := 0; i < cnt; i++ {
			if len(buf)-off < 2 {
				return ErrCorruptFrame
			}
			kl := int(le.Uint16(buf[off : off+2]))
			off += 2
			if kl > len(buf)-off {
				return ErrCorruptFrame
			}
			off += kl
		}
	}
	if bits&auxBitLocalKeys != 0 {
		if len(buf)-off < 2 {
			return ErrCorruptFrame
		}
		cnt := int(le.Uint16(buf[off : off+2]))
		off += 2
		if uint64(cnt)*16 > uint64(len(buf)-off) {
			return ErrCorruptFrame
		}
		off += cnt * 16
	}
	if bits&auxBitPrevLocalKeys != 0 {
		if len(buf)-off < 2 {
			return ErrCorruptFrame
		}
		cnt := int(le.Uint16(buf[off : off+2]))
		off += 2
		if uint64(cnt)*16 > uint64(len(buf)-off) {
			return ErrCorruptFrame
		}
		off += cnt * 16
	}
	if bits&auxBitGlobalKey != 0 {
		for range 2 {
			if len(buf)-off < 2 {
				return ErrCorruptFrame
			}
			n := int(le.Uint16(buf[off : off+2]))
			off += 2
			if n > len(buf)-off {
				return ErrCorruptFrame
			}
			off += n
		}
	}
	if bits&auxBitPrevGlobalKeys != 0 {
		if len(buf)-off < 2 {
			return ErrCorruptFrame
		}
		cnt := int(le.Uint16(buf[off : off+2]))
		off += 2
		if uint64(cnt)*4 > uint64(len(buf)-off) {
			return ErrCorruptFrame
		}
		for i := 0; i < cnt; i++ {
			for range 2 {
				if len(buf)-off < 2 {
					return ErrCorruptFrame
				}
				n := int(le.Uint16(buf[off : off+2]))
				off += 2
				if n > len(buf)-off {
					return ErrCorruptFrame
				}
				off += n
			}
		}
	}
	if bits&auxBitIdemExpiresAtMS != 0 {
		if len(buf)-off < 8 {
			return ErrCorruptFrame
		}
	}
	return nil
}

// encodedEventsSize returns the exact encoded byte size for evts (0 when empty)
// without allocating.
func encodedEventsSize(evts []json.RawMessage) (int, error) {
	if len(evts) == 0 {
		return 0, nil
	}
	if uint64(len(evts)) > math.MaxUint32 {
		return 0, fmt.Errorf("engine: events count %d exceeds uint32", len(evts))
	}
	size := 4
	for _, e := range evts {
		if uint64(len(e)) > math.MaxUint32 {
			return 0, fmt.Errorf("engine: event size %d exceeds uint32", len(e))
		}
		size += 4 + len(e)
	}
	return size, nil
}

// encodeEventsInto writes raw event JSON slices directly into dst (which must
// have length >= encodedEventsSize(evts)) with zero heap allocations.
func encodeEventsInto(dst []byte, evts []json.RawMessage) {
	le := binary.LittleEndian
	le.PutUint32(dst[0:4], uint32(len(evts)))
	off := 4
	for _, e := range evts {
		le.PutUint32(dst[off:off+4], uint32(len(e)))
		off += 4
		copy(dst[off:off+len(e)], e)
		off += len(e)
	}
}

// encodeEvents stores raw event JSON slices without re-parsing on load.
func encodeEvents(evts []json.RawMessage) ([]byte, error) {
	size, err := encodedEventsSize(evts)
	if err != nil || size == 0 {
		return nil, err
	}
	buf := make([]byte, size)
	encodeEventsInto(buf, evts)
	return buf, nil
}

func decodeEvents(buf []byte) ([]json.RawMessage, error) {
	if len(buf) == 0 {
		return []json.RawMessage{}, nil
	}
	if len(buf) < 4 {
		return nil, ErrCorruptFrame
	}
	le := binary.LittleEndian
	n := uint64(le.Uint32(buf[0:4]))
	off := 4
	if n*4 > uint64(len(buf)-off) {
		return nil, ErrCorruptFrame
	}
	out := make([]json.RawMessage, int(n))
	for i := range out {
		if len(buf)-off < 4 {
			return nil, ErrCorruptFrame
		}
		l := uint64(le.Uint32(buf[off : off+4]))
		off += 4
		if l > uint64(len(buf)-off) {
			return nil, ErrCorruptFrame
		}
		cp := make([]byte, int(l))
		copy(cp, buf[off:off+int(l)])
		out[i] = cp
		off += int(l)
	}
	return out, nil
}

// encodeStepInputs encodes a stepID -> raw JSON map into a compact blob.
func encodeStepInputs(inputs map[string]json.RawMessage) ([]byte, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	if uint64(len(inputs)) > math.MaxUint32 {
		return nil, fmt.Errorf("engine: step inputs count %d exceeds uint32", len(inputs))
	}
	keys := make([]string, 0, len(inputs))
	size := 4
	for k, v := range inputs {
		if len(k) > math.MaxUint16 {
			return nil, fmt.Errorf("engine: step input key length %d exceeds uint16", len(k))
		}
		if uint64(len(v)) > math.MaxUint32 {
			return nil, fmt.Errorf("engine: step input value length %d exceeds uint32", len(v))
		}
		keys = append(keys, k)
		size += 2 + len(k) + 4 + len(v)
	}
	sort.Strings(keys)
	buf := make([]byte, 0, size)
	buf = appendUint32(buf, uint32(len(keys)))
	var err error
	for _, k := range keys {
		if buf, err = appendString16(buf, k); err != nil {
			return nil, err
		}
		if buf, err = appendBytes32(buf, inputs[k]); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

func decodeStepInputs(buf []byte) (map[string]json.RawMessage, error) {
	if len(buf) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	if len(buf) < 4 {
		return nil, ErrCorruptFrame
	}
	le := binary.LittleEndian
	n := uint64(le.Uint32(buf[0:4]))
	off := 4
	if n*6 > uint64(len(buf)-off) {
		return nil, ErrCorruptFrame
	}
	out := make(map[string]json.RawMessage, int(n))
	for i := uint64(0); i < n; i++ {
		if len(buf)-off < 2 {
			return nil, ErrCorruptFrame
		}
		kl := int(le.Uint16(buf[off : off+2]))
		off += 2
		if kl > len(buf)-off {
			return nil, ErrCorruptFrame
		}
		k := string(buf[off : off+kl])
		off += kl
		if len(buf)-off < 4 {
			return nil, ErrCorruptFrame
		}
		vl := uint64(le.Uint32(buf[off : off+4]))
		off += 4
		if vl > uint64(len(buf)-off) {
			return nil, ErrCorruptFrame
		}
		cp := make([]byte, int(vl))
		copy(cp, buf[off:off+int(vl)])
		off += int(vl)
		out[k] = cp
	}
	return out, nil
}

func lookupStepInputLen(alloc *SlabAllocator, handle SlabHandle, stepID string, hint uint32) (int, bool, error) {
	if handle == InvalidHandle {
		return 0, false, nil
	}
	buf, err := readBlobChain(alloc, handle, hint)
	if err != nil {
		return 0, false, err
	}
	if len(buf) == 0 {
		return 0, false, nil
	}
	if len(buf) < 4 {
		return 0, false, ErrCorruptFrame
	}
	le := binary.LittleEndian
	n := uint64(le.Uint32(buf[0:4]))
	off := 4
	if n*6 > uint64(len(buf)-off) {
		return 0, false, ErrCorruptFrame
	}
	for i := uint64(0); i < n; i++ {
		if len(buf)-off < 2 {
			return 0, false, ErrCorruptFrame
		}
		kl := int(le.Uint16(buf[off : off+2]))
		off += 2
		if kl > len(buf)-off {
			return 0, false, ErrCorruptFrame
		}
		k := buf[off : off+kl]
		off += kl
		if len(buf)-off < 4 {
			return 0, false, ErrCorruptFrame
		}
		vl := uint64(le.Uint32(buf[off : off+4]))
		off += 4
		if vl > uint64(len(buf)-off) {
			return 0, false, ErrCorruptFrame
		}
		if len(k) == len(stepID) && string(k) == stepID {
			return int(vl), true, nil
		}
		off += int(vl)
	}
	return 0, false, nil
}

// --- Pending set encoding ---

func encodePendingSet(ids []string) ([]byte, int, error) {
	if len(ids) == 0 {
		return nil, 0, nil
	}
	// Deduplicate and sort for deterministic storage & LoadPending parity.
	cp := make([]string, len(ids))
	copy(cp, ids)
	sort.Strings(cp)
	uniq := cp[:0]
	for _, s := range cp {
		if len(uniq) == 0 || uniq[len(uniq)-1] != s {
			uniq = append(uniq, s)
		}
	}
	if len(uniq) > math.MaxUint16 {
		return nil, 0, fmt.Errorf("engine: pending count %d exceeds uint16", len(uniq))
	}
	size := 4
	for _, s := range uniq {
		if len(s) > math.MaxUint16 {
			return nil, 0, fmt.Errorf("engine: pending stepID length %d exceeds uint16", len(s))
		}
		size += 2 + len(s)
	}
	buf := make([]byte, 0, size)
	buf = appendUint32(buf, uint32(len(uniq)))
	var err error
	for _, s := range uniq {
		if buf, err = appendString16(buf, s); err != nil {
			return nil, 0, err
		}
	}
	return buf, len(uniq), nil
}

func decodePendingSet(buf []byte) ([]string, error) {
	if len(buf) == 0 {
		return []string{}, nil
	}
	if len(buf) < 4 {
		return nil, ErrCorruptFrame
	}
	le := binary.LittleEndian
	n := uint64(le.Uint32(buf[0:4]))
	off := 4
	if n*2 > uint64(len(buf)-off) {
		return nil, ErrCorruptFrame
	}
	out := make([]string, 0, int(n))
	for i := uint64(0); i < n; i++ {
		if len(buf)-off < 2 {
			return nil, ErrCorruptFrame
		}
		l := int(le.Uint16(buf[off : off+2]))
		off += 2
		if l > len(buf)-off {
			return nil, ErrCorruptFrame
		}
		out = append(out, string(buf[off:off+l]))
		off += l
	}
	return out, nil
}

// --- Defers off-heap directory encoding ---
// Each defer stores its Input in an independent blob chain (InputHandle) so
// LoadDefersMeta never reads large inputs and Aborting frees the Input chunk
// immediately while preserving Meta.

type storedDefer struct {
	FnSlug         string
	HashedID       string
	ScheduleStatus enums.DeferStatus
	InputLen       uint32
	InputHandle    SlabHandle
	HasMeta        bool
	Meta           json.RawMessage
}

func encodeStoredDefers(defers []storedDefer) ([]byte, error) {
	if len(defers) == 0 {
		return nil, nil
	}
	if len(defers) > math.MaxUint16 {
		return nil, fmt.Errorf("engine: defer count %d exceeds uint16", len(defers))
	}
	buf := make([]byte, 0, 128*len(defers))
	buf = appendUint16(buf, uint16(len(defers)))
	var err error
	for _, d := range defers {
		if buf, err = appendString16(buf, d.FnSlug); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, d.HashedID); err != nil {
			return nil, err
		}
		buf = appendUint64(buf, uint64(int64(d.ScheduleStatus)))
		buf = appendUint32(buf, d.InputLen)
		buf = appendUint64(buf, uint64(d.InputHandle))
		if d.HasMeta && len(d.Meta) > 0 {
			buf = append(buf, 1)
			if buf, err = appendBytes32(buf, d.Meta); err != nil {
				return nil, err
			}
		} else {
			buf = append(buf, 0)
		}
	}
	return buf, nil
}

func decodeStoredDefers(buf []byte) ([]storedDefer, error) {
	if len(buf) == 0 {
		return nil, nil
	}
	if len(buf) < 2 {
		return nil, ErrCorruptFrame
	}
	le := binary.LittleEndian
	n := uint64(le.Uint16(buf[0:2]))
	off := 2
	// Minimum encoded size per defer: 2 (fnSlugLen) + 2 (hashedIDLen) + 8 (status) + 4 (inLen) + 8 (inHandle) + 1 (hasMeta) = 25.
	if n*25 > uint64(len(buf)-off) {
		return nil, ErrCorruptFrame
	}
	out := make([]storedDefer, int(n))
	for i := range out {
		if len(buf)-off < 2 {
			return nil, ErrCorruptFrame
		}
		fl := int(le.Uint16(buf[off : off+2]))
		off += 2
		if fl > len(buf)-off {
			return nil, ErrCorruptFrame
		}
		fnSlug := string(buf[off : off+fl])
		off += fl

		if len(buf)-off < 2 {
			return nil, ErrCorruptFrame
		}
		hl := int(le.Uint16(buf[off : off+2]))
		off += 2
		if hl > len(buf)-off {
			return nil, ErrCorruptFrame
		}
		hashedID := string(buf[off : off+hl])
		off += hl

		if len(buf)-off < 21 { // 8 + 4 + 8 + 1
			return nil, ErrCorruptFrame
		}
		status := enums.DeferStatus(int64(le.Uint64(buf[off : off+8])))
		off += 8
		inLen := le.Uint32(buf[off : off+4])
		off += 4
		inHandle := SlabHandle(le.Uint64(buf[off : off+8]))
		off += 8
		hasMeta := buf[off] != 0
		off++
		var meta json.RawMessage
		if hasMeta {
			if len(buf)-off < 4 {
				return nil, ErrCorruptFrame
			}
			ml := uint64(le.Uint32(buf[off : off+4]))
			off += 4
			if ml > uint64(len(buf)-off) {
				return nil, ErrCorruptFrame
			}
			if ml > 0 {
				meta = make([]byte, int(ml))
				copy(meta, buf[off:off+int(ml)])
			} else {
				hasMeta = false
			}
			off += int(ml)
		}
		out[i] = storedDefer{
			FnSlug:         fnSlug,
			HashedID:       hashedID,
			ScheduleStatus: status,
			InputLen:       inLen,
			InputHandle:    inHandle,
			HasMeta:        hasMeta,
			Meta:           meta,
		}
	}
	return out, nil
}

// --- Inbox state off-heap encoding ---

type storedInboxState struct {
	Waits    map[string]statev2.InboxWait
	Closed   map[string]string
	Answered map[string]statev2.InboxAnswer // key = inbox + "\x00" + waitID
}

func newStoredInboxState() *storedInboxState {
	return &storedInboxState{
		Waits:    make(map[string]statev2.InboxWait),
		Closed:   make(map[string]string),
		Answered: make(map[string]statev2.InboxAnswer),
	}
}

func inboxAnswerKey(inbox, waitID string) string {
	return inbox + "\x00" + waitID
}

func encodeInboxState(st *storedInboxState) ([]byte, error) {
	if st == nil || (len(st.Waits) == 0 && len(st.Closed) == 0 && len(st.Answered) == 0) {
		return nil, nil
	}
	var err error
	buf := make([]byte, 0, 256)

	// Waits sorted by Inbox
	wKeys := make([]string, 0, len(st.Waits))
	for k := range st.Waits {
		wKeys = append(wKeys, k)
	}
	sort.Strings(wKeys)
	buf = appendUint32(buf, uint32(len(wKeys)))
	for _, k := range wKeys {
		w := st.Waits[k]
		if buf, err = appendString16(buf, w.ID); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, w.Inbox); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, w.Seen); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, w.Incoming); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, w.GroupID); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, w.ParallelCoalesceKey); err != nil {
			return nil, err
		}
		buf = appendUint64(buf, uint64(int64(w.ParallelMode)))
		var flags byte
		if w.Timer {
			flags |= 1 << 0
		}
		if w.Batch != nil {
			flags |= 1 << 1
			if w.Batch.Drain {
				flags |= 1 << 2
			}
			if w.Batch.Unread {
				flags |= 1 << 3
			}
			if w.Batch.Max != nil {
				flags |= 1 << 4
			}
		}
		if w.MaxAttempts != nil {
			flags |= 1 << 5
		}
		buf = append(buf, flags)
		if w.Batch != nil && w.Batch.Max != nil {
			buf = appendUint64(buf, uint64(int64(*w.Batch.Max)))
		}
		if w.MaxAttempts != nil {
			buf = appendUint64(buf, uint64(int64(*w.MaxAttempts)))
		}
	}

	// Closed sorted by Inbox
	cKeys := make([]string, 0, len(st.Closed))
	for k := range st.Closed {
		cKeys = append(cKeys, k)
	}
	sort.Strings(cKeys)
	buf = appendUint32(buf, uint32(len(cKeys)))
	for _, k := range cKeys {
		if buf, err = appendString16(buf, k); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, st.Closed[k]); err != nil {
			return nil, err
		}
	}

	// Answered sorted by (Inbox, WaitID)
	ans := make([]statev2.InboxAnswer, 0, len(st.Answered))
	for _, a := range st.Answered {
		ans = append(ans, a)
	}
	sort.Slice(ans, func(i, j int) bool {
		if ans[i].Inbox != ans[j].Inbox {
			return ans[i].Inbox < ans[j].Inbox
		}
		return ans[i].WaitID < ans[j].WaitID
	})
	buf = appendUint32(buf, uint32(len(ans)))
	for _, a := range ans {
		if buf, err = appendString16(buf, a.Inbox); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, a.WaitID); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, a.MessageStep); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

func decodeInboxState(buf []byte) (*storedInboxState, error) {
	st := newStoredInboxState()
	if len(buf) == 0 {
		return st, nil
	}
	le := binary.LittleEndian
	off := 0
	readStr := func() (string, error) {
		if len(buf)-off < 2 {
			return "", ErrCorruptFrame
		}
		l := int(le.Uint16(buf[off : off+2]))
		off += 2
		if l > len(buf)-off {
			return "", ErrCorruptFrame
		}
		s := string(buf[off : off+l])
		off += l
		return s, nil
	}

	if len(buf)-off < 4 {
		return nil, ErrCorruptFrame
	}
	nWaits := uint64(le.Uint32(buf[off : off+4]))
	off += 4
	// Minimum wait size: 6*2 + 8 (ParallelMode) + 1 (flags) = 21 bytes.
	if nWaits*21 > uint64(len(buf)-off) {
		return nil, ErrCorruptFrame
	}
	for i := uint64(0); i < nWaits; i++ {
		var (
			w   statev2.InboxWait
			err error
		)
		if w.ID, err = readStr(); err != nil {
			return nil, err
		}
		if w.Inbox, err = readStr(); err != nil {
			return nil, err
		}
		if w.Seen, err = readStr(); err != nil {
			return nil, err
		}
		if w.Incoming, err = readStr(); err != nil {
			return nil, err
		}
		if w.GroupID, err = readStr(); err != nil {
			return nil, err
		}
		if w.ParallelCoalesceKey, err = readStr(); err != nil {
			return nil, err
		}
		if len(buf)-off < 9 { // 8 (ParallelMode) + 1 (flags)
			return nil, ErrCorruptFrame
		}
		w.ParallelMode = enums.ParallelMode(int64(le.Uint64(buf[off : off+8])))
		off += 8
		flags := buf[off]
		off++
		w.Timer = flags&(1<<0) != 0
		if flags&(1<<1) != 0 {
			b := &statev2.InboxBatch{
				Drain:  flags&(1<<2) != 0,
				Unread: flags&(1<<3) != 0,
			}
			if flags&(1<<4) != 0 {
				if len(buf)-off < 8 {
					return nil, ErrCorruptFrame
				}
				v := int(int64(le.Uint64(buf[off : off+8])))
				off += 8
				b.Max = &v
			}
			w.Batch = b
		}
		if flags&(1<<5) != 0 {
			if len(buf)-off < 8 {
				return nil, ErrCorruptFrame
			}
			v := int(int64(le.Uint64(buf[off : off+8])))
			off += 8
			w.MaxAttempts = &v
		}
		st.Waits[w.Inbox] = w
	}

	if len(buf)-off < 4 {
		return nil, ErrCorruptFrame
	}
	nClosed := uint64(le.Uint32(buf[off : off+4]))
	off += 4
	if nClosed*4 > uint64(len(buf)-off) {
		return nil, ErrCorruptFrame
	}
	for i := uint64(0); i < nClosed; i++ {
		inbox, err := readStr()
		if err != nil {
			return nil, err
		}
		stepID, err := readStr()
		if err != nil {
			return nil, err
		}
		st.Closed[inbox] = stepID
	}

	if len(buf)-off < 4 {
		return nil, ErrCorruptFrame
	}
	nAns := uint64(le.Uint32(buf[off : off+4]))
	off += 4
	if nAns*6 > uint64(len(buf)-off) {
		return nil, ErrCorruptFrame
	}
	for i := uint64(0); i < nAns; i++ {
		var (
			a   statev2.InboxAnswer
			err error
		)
		if a.Inbox, err = readStr(); err != nil {
			return nil, err
		}
		if a.WaitID, err = readStr(); err != nil {
			return nil, err
		}
		if a.MessageStep, err = readStr(); err != nil {
			return nil, err
		}
		st.Answered[inboxAnswerKey(a.Inbox, a.WaitID)] = a
	}
	return st, nil
}

// maybeInboxPayload performs a fast byte scan to avoid JSON parsing for
// non-inbox steps during inboxCut scans while never skipping JSON-escaped keys
// such as "inngest\/inbox" or "\u002f".
var (
	inboxWordMarker     = []byte("inbox")
	unicodeEscapeMarker = []byte(`\u`)
)

func maybeInboxPayload(raw []byte) bool {
	return bytes.Contains(raw, inboxWordMarker) || bytes.Contains(raw, unicodeEscapeMarker)
}

func isInboxMessageStep(raw []byte, inbox string) bool {
	if len(raw) == 0 || !maybeInboxPayload(raw) {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false
	}
	v, ok := obj["inngest/inbox"]
	if !ok {
		return false
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return false
	}
	return s == inbox
}

// normalizeEvents validates raw event JSON payloads on the zero-copy hot path:
// nil slices normalize to non-nil empty []json.RawMessage{} ("[]", EventSize == 2),
// empty/nil or invalid-JSON elements return an error, and valid raw payloads are
// preserved verbatim without re-marshaling so Create incurs zero JSON-encoding
// heap allocations. EventSize is computed in a single pass.
func normalizeEvents(in []json.RawMessage) ([]json.RawMessage, int, error) {
	if len(in) == 0 {
		return []json.RawMessage{}, 2, nil // "[]"
	}
	eventSize := 2 + len(in) - 1 // '[' + ']' + commas
	for i, raw := range in {
		if len(raw) == 0 {
			return nil, 0, errors.New("statestore/engine: empty or nil event")
		}
		if !json.Valid(raw) {
			return nil, 0, fmt.Errorf("statestore/engine: invalid event[%d] JSON", i)
		}
		eventSize += len(raw)
	}
	return in, eventSize, nil
}

// freeRunChunks releases 100% of slab chunks owned by a run (including all
// defer Input chains, step chunks, step dir, stack, pending, inbox, etc.).
func freeRunChunks(alloc *SlabAllocator, headHandle SlabHandle, hint uint32) {
	if headHandle == InvalidHandle {
		return
	}
	headChunk, err := alloc.SliceHint(headHandle, hint)
	if err != nil {
		return
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		_ = alloc.FreeHint(headHandle, hint)
		return
	}

	freeChunkChain(alloc, hdr.MetaAuxHandle, hint)
	freeChunkChain(alloc, hdr.EventsHandle, hint)
	freeChunkChain(alloc, hdr.StepInputsHandle, hint)
	freeChunkChain(alloc, hdr.StepHeadHandle, hint)
	if hdr.StepDirHandle != InvalidHandle {
		_ = alloc.FreeHint(hdr.StepDirHandle, hint)
	}
	freeChunkChain(alloc, hdr.StackHeadHandle, hint)
	freeChunkChain(alloc, hdr.PendingHandle, hint)

	if hdr.DefersHandle != InvalidHandle {
		if defBuf, err := readBlobChain(alloc, hdr.DefersHandle, hint); err == nil {
			if defs, err := decodeStoredDefers(defBuf); err == nil {
				for _, d := range defs {
					freeChunkChain(alloc, d.InputHandle, hint)
				}
			}
		}
		freeChunkChain(alloc, hdr.DefersHandle, hint)
	}

	freeChunkChain(alloc, hdr.InboxHandle, hint)
	_ = alloc.FreeHint(headHandle, hint)
}
