package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sort"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

var (
	// ErrColdNotConfigured is returned when a cold-tier operation (FlushRun,
	// DefragStep) is invoked on an Engine constructed without a cold store.
	ErrColdNotConfigured = errors.New("engine: cold store not configured")
)

const (
	coldMetaVersion uint16 = 2

	// Flags inside decodedColdMeta.ColdFlags.
	coldMetaFlagHasStepInputs    uint16 = 1 << 0
	coldMetaFlagInlineStack      uint16 = 1 << 1
	coldMetaFlagHasIdemExpiresAt uint16 = 1 << 2
	coldMetaFlagHasFlushedSeq    uint16 = 1 << 3

	// Maximum encoded StackIDs byte length embedded inside MetaBytes so >99% of
	// runs stay within Page 0 (MetaPages == 1, 1 x 4 KiB Pread for LoadMetadata).
	coldMetaInlineStackMaxBytes = 2048

	// RunIndexEntry.ColdTombState sentinels for cold-run tombstones.
	coldTombPending  uint8 = 1
	coldTombRecorded uint8 = 2
)

const (
	// coldTombFlushInterval is the longest time a queued cold tombstone waits
	// for the flusher after its WAL record is durable.
	coldTombFlushInterval = 100 * time.Millisecond
	// coldTombHardCap bounds the memory of queued cold tombstones.  a Delete or
	// Migrate that queues one at the cap waits for a flusher pass.
	coldTombHardCap = 32 * cold.MaxTombstonesPerPage
)

// --- Cold MetaBytes Codec (Page 0 fast path) ---

type decodedColdMeta struct {
	HdrFlags        uint16
	ColdFlags       uint16
	UserFlags       uint8
	RunID           ulid.ULID
	AuxVersion      int64
	MetadataSize    int64
	StartedAtMS     int64
	CreatedAtMS     int64
	IdemExpiresAtMS int64
	FlushedLSN      uint64
	FlushedSeq      partition.PartitionSeq
	EventSize       uint32
	StateSize       uint32
	StepCount       uint32
	DeferAggBytes   uint32
	LastTouchSec    uint32
	DeferCount      uint16
	PendingCount    uint16
	QueueRoutingKey [16]byte
	MetaAux         []byte
	Pending         []byte
	Inbox           []byte
	InlineStack     []string
}

func encodeStackSlice(ids []string) ([]byte, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	size := 4
	for _, id := range ids {
		if len(id) > math.MaxUint16 {
			return nil, fmt.Errorf("engine: stack stepID length %d exceeds uint16", len(id))
		}
		size += 2 + len(id)
	}
	buf := make([]byte, 0, size)
	buf = appendUint32(buf, uint32(len(ids)))
	var err error
	for _, id := range ids {
		if buf, err = appendString16(buf, id); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

func decodeStackSlice(src []byte) ([]string, error) {
	if len(src) == 0 {
		return []string{}, nil
	}
	n, off, err := readUint32(src, 0)
	if err != nil {
		return nil, err
	}
	if uint64(n)*2 > uint64(len(src)-off) {
		return nil, ErrCorruptFrame
	}
	out := make([]string, 0, n)
	for i := uint32(0); i < n; i++ {
		s, nextOff, err := readStr16(src, off)
		if err != nil {
			return nil, err
		}
		off = nextOff
		out = append(out, s)
	}
	return out, nil
}

func encodeColdMetaBytes(m *decodedColdMeta) ([]byte, error) {
	var inlineStackBytes []byte
	coldFlags := m.ColdFlags &^ (coldMetaFlagInlineStack | coldMetaFlagHasIdemExpiresAt | coldMetaFlagHasFlushedSeq)
	if encStack, err := encodeStackSlice(m.InlineStack); err != nil {
		return nil, err
	} else if len(encStack) <= coldMetaInlineStackMaxBytes {
		coldFlags |= coldMetaFlagInlineStack
		inlineStackBytes = encStack
	}
	if m.IdemExpiresAtMS > 0 {
		coldFlags |= coldMetaFlagHasIdemExpiresAt
	}
	if m.FlushedSeq != 0 {
		coldFlags |= coldMetaFlagHasFlushedSeq
	}
	hdrFlags := m.HdrFlags
	hasQueueRoute := m.QueueRoutingKey != [16]byte{}
	if hasQueueRoute {
		hdrFlags |= hdrFlagHasQueueRoute
	} else {
		hdrFlags &^= hdrFlagHasQueueRoute
	}

	buf := make([]byte, 0, 132+len(m.MetaAux)+len(m.Pending)+len(m.Inbox)+len(inlineStackBytes))
	buf = appendUint16(buf, coldMetaVersion)
	buf = appendUint16(buf, hdrFlags)
	buf = appendUint16(buf, coldFlags)
	buf = append(buf, m.UserFlags)
	buf = append(buf, m.RunID[:]...)
	buf = appendUint64(buf, uint64(m.AuxVersion))
	buf = appendUint64(buf, uint64(m.MetadataSize))
	buf = appendUint64(buf, uint64(m.StartedAtMS))
	buf = appendUint64(buf, uint64(m.CreatedAtMS))
	buf = appendUint64(buf, m.FlushedLSN)
	buf = appendUint32(buf, m.EventSize)
	buf = appendUint32(buf, m.StateSize)
	buf = appendUint32(buf, m.StepCount)
	buf = appendUint32(buf, m.DeferAggBytes)
	buf = appendUint32(buf, m.LastTouchSec)
	buf = appendUint16(buf, m.DeferCount)
	buf = appendUint16(buf, m.PendingCount)

	var err error
	if buf, err = appendBytes32(buf, m.MetaAux); err != nil {
		return nil, err
	}
	if buf, err = appendBytes32(buf, m.Pending); err != nil {
		return nil, err
	}
	if buf, err = appendBytes32(buf, m.Inbox); err != nil {
		return nil, err
	}
	if coldFlags&coldMetaFlagInlineStack != 0 {
		if buf, err = appendBytes32(buf, inlineStackBytes); err != nil {
			return nil, err
		}
	}
	if coldFlags&coldMetaFlagHasIdemExpiresAt != 0 {
		buf = appendUint64(buf, uint64(m.IdemExpiresAtMS))
	}
	if coldFlags&coldMetaFlagHasFlushedSeq != 0 {
		buf = appendUint64(buf, uint64(m.FlushedSeq))
	}
	if hasQueueRoute {
		buf = append(buf, m.QueueRoutingKey[:]...)
	}
	return buf, nil
}

func decodeColdMetaBytes(src []byte) (*decodedColdMeta, error) {
	if len(src) < 99 {
		return nil, ErrCorruptFrame
	}
	ver, off, err := readUint16(src, 0)
	if err != nil || ver != coldMetaVersion {
		return nil, ErrCorruptFrame
	}
	m := &decodedColdMeta{}
	if m.HdrFlags, off, err = readUint16(src, off); err != nil {
		return nil, err
	}
	if m.ColdFlags, off, err = readUint16(src, off); err != nil {
		return nil, err
	}
	if len(src)-off < 17 {
		return nil, ErrCorruptFrame
	}
	m.UserFlags = src[off]
	off++
	copy(m.RunID[:], src[off:off+16])
	off += 16

	var u uint64
	if u, off, err = readUint64(src, off); err != nil {
		return nil, err
	}
	m.AuxVersion = int64(u)
	if u, off, err = readUint64(src, off); err != nil {
		return nil, err
	}
	m.MetadataSize = int64(u)
	if u, off, err = readUint64(src, off); err != nil {
		return nil, err
	}
	m.StartedAtMS = int64(u)
	if u, off, err = readUint64(src, off); err != nil {
		return nil, err
	}
	m.CreatedAtMS = int64(u)
	if m.FlushedLSN, off, err = readUint64(src, off); err != nil {
		return nil, err
	}
	if m.EventSize, off, err = readUint32(src, off); err != nil {
		return nil, err
	}
	if m.StateSize, off, err = readUint32(src, off); err != nil {
		return nil, err
	}
	if m.StepCount, off, err = readUint32(src, off); err != nil {
		return nil, err
	}
	if m.DeferAggBytes, off, err = readUint32(src, off); err != nil {
		return nil, err
	}
	if m.LastTouchSec, off, err = readUint32(src, off); err != nil {
		return nil, err
	}
	if m.DeferCount, off, err = readUint16(src, off); err != nil {
		return nil, err
	}
	if m.PendingCount, off, err = readUint16(src, off); err != nil {
		return nil, err
	}
	if m.MetaAux, off, err = readBytes32(src, off); err != nil {
		return nil, err
	}
	if m.Pending, off, err = readBytes32(src, off); err != nil {
		return nil, err
	}
	if m.Inbox, off, err = readBytes32(src, off); err != nil {
		return nil, err
	}
	if m.ColdFlags&coldMetaFlagInlineStack != 0 {
		var stackBytes []byte
		if stackBytes, off, err = readBytes32(src, off); err != nil {
			return nil, err
		}
		if m.InlineStack, err = decodeStackSlice(stackBytes); err != nil {
			return nil, err
		}
	}
	if m.ColdFlags&coldMetaFlagHasIdemExpiresAt != 0 {
		if u, off, err = readUint64(src, off); err != nil {
			return nil, err
		}
		m.IdemExpiresAtMS = int64(u)
	}
	if m.ColdFlags&coldMetaFlagHasFlushedSeq != 0 {
		if u, off, err = readUint64(src, off); err != nil {
			return nil, err
		}
		m.FlushedSeq = partition.PartitionSeq(u)
	}
	if m.HdrFlags&hdrFlagHasQueueRoute != 0 {
		if len(src)-off < 16 {
			return nil, ErrCorruptFrame
		}
		copy(m.QueueRoutingKey[:], src[off:off+16])
		off += 16
	}
	return m, nil
}

// coldSummary is the decoded 16-byte cold.Summary of a cold run. Recovery
// builds the RunIndexEntry of the run from it so recovery reads block footers
// instead of the metadata of every run.
//
// The cold.Summary layout is little-endian (16 bytes):
//
//	[0..8)   FlushedLSN
//	[8]      coldSummary* flags
//	[9..16)  reserved (zeroed)
type coldSummary struct {
	flushedLSN uint64
	hasInbox   bool
}

// Flags in byte 8 of cold.Summary. A record without coldSummaryValid has no
// summary, and recovery reads its metadata.
const (
	coldSummaryValid    uint8 = 1 << 0
	coldSummaryHasInbox uint8 = 1 << 1
)

// newColdSummary returns the summary of the run that cm describes.
func newColdSummary(cm *decodedColdMeta) coldSummary {
	return coldSummary{
		flushedLSN: cm.FlushedLSN,
		hasInbox:   len(cm.Inbox) > 0,
	}
}

func (sum *coldSummary) encode() cold.Summary {
	var b cold.Summary
	binary.LittleEndian.PutUint64(b[0:8], sum.flushedLSN)
	flags := coldSummaryValid
	if sum.hasInbox {
		flags |= coldSummaryHasInbox
	}
	b[8] = flags
	return b
}

// decodeColdSummary returns false when the record has no summary.
func decodeColdSummary(b *cold.Summary) (coldSummary, bool) {
	f := b[8]
	if f&coldSummaryValid == 0 {
		return coldSummary{}, false
	}
	return coldSummary{
		flushedLSN: binary.LittleEndian.Uint64(b[0:8]),
		hasInbox:   f&coldSummaryHasInbox != 0,
	}, true
}

func coldMetaToRecordMeta(cm *decodedColdMeta) (record.RecordMeta, error) {
	body, err := decodeMetaAuxBody(cm.MetaAux)
	if err != nil {
		return record.RecordMeta{}, err
	}
	return record.RecordMeta{
		ID:              cm.RunID,
		Body:            body,
		MetaSize:        cm.MetadataSize,
		AuxVersion:      cm.AuxVersion,
		UserFlags:       cm.UserFlags,
		StartedAtSet:    cm.HdrFlags&hdrFlagStartedAtSet != 0,
		StartedAtMS:     cm.StartedAtMS,
		EventSize:       int(cm.EventSize),
		StateSize:       int(cm.StateSize),
		StepCount:       int(cm.StepCount),
		QueueRoutingKey: cm.QueueRoutingKey,
	}, nil
}

// --- Cold SubRecords Codec (isolated from Page 0) ---

type coldSubRecordEntry struct {
	Label   string
	Key     string
	Status  uint8
	HasMeta bool
	Meta    []byte
	Payload []byte
}

func encodeColdSubRecords(entries []coldSubRecordEntry) ([]byte, error) {
	if len(entries) == 0 {
		return []byte{}, nil // non-nil empty slice so AppendDelta clears sub-records
	}
	buf := make([]byte, 0, len(entries)*128)
	buf = appendUint16(buf, uint16(len(entries)))
	var err error
	for _, r := range entries {
		if buf, err = appendString16(buf, r.Label); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, r.Key); err != nil {
			return nil, err
		}
		buf = append(buf, r.Status)
		if r.HasMeta && len(r.Meta) > 0 {
			buf = append(buf, 1)
			if buf, err = appendBytes32(buf, r.Meta); err != nil {
				return nil, err
			}
		} else {
			buf = append(buf, 0)
		}
		if buf, err = appendBytes32(buf, r.Payload); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

func decodeColdSubRecords(src []byte) ([]coldSubRecordEntry, error) {
	if len(src) == 0 {
		return nil, nil
	}
	n, off, err := readUint16(src, 0)
	if err != nil {
		return nil, err
	}
	out := make([]coldSubRecordEntry, 0, n)
	for i := uint16(0); i < n; i++ {
		label, nextOff, err := readStr16(src, off)
		if err != nil {
			return nil, err
		}
		key, nextOff, err := readStr16(src, nextOff)
		if err != nil {
			return nil, err
		}
		if len(src)-nextOff < 2 {
			return nil, ErrCorruptFrame
		}
		status := src[nextOff]
		nextOff++
		hasMeta := src[nextOff] != 0
		nextOff++
		var meta []byte
		if hasMeta {
			m, n2, err := readBytes32(src, nextOff)
			if err != nil {
				return nil, err
			}
			meta = m
			nextOff = n2
		}
		payload, nextOff, err := readBytes32(src, nextOff)
		if err != nil {
			return nil, err
		}
		off = nextOff
		out = append(out, coldSubRecordEntry{
			Label:   label,
			Key:     key,
			Status:  status,
			HasMeta: hasMeta,
			Meta:    meta,
			Payload: payload,
		})
	}
	return out, nil
}

func (e *Engine) extractColdSubRecordsFromHotOffLock(hdr *hotRunHeader, hint uint32) ([]byte, error) {
	if hdr.DefersHandle == InvalidHandle {
		return []byte{}, nil
	}
	buf, err := readBlobChainView(e.alloc, hdr.DefersHandle, hint)
	if err != nil {
		return nil, err
	}
	stored, err := decodeStoredSubRecords(buf)
	if err != nil {
		return nil, err
	}
	entries := make([]coldSubRecordEntry, 0, len(stored))
	for _, sr := range stored {
		var payload []byte
		if sr.PayloadHandle != InvalidHandle {
			inBytes, err := readBlobChainView(e.alloc, sr.PayloadHandle, hint)
			if err != nil {
				return nil, err
			}
			if len(inBytes) > 0 {
				payload = inBytes
			}
		}
		entries = append(entries, coldSubRecordEntry{
			Label:   sr.Label,
			Key:     sr.Key,
			Status:  sr.Status,
			HasMeta: sr.HasMeta,
			Meta:    sr.Meta,
			Payload: payload,
		})
	}
	return encodeColdSubRecords(entries)
}

// extractHotStepsOffLock extracts all framed steps from a TierFlushing run's
// immutable headChunk / StepHeadHandle as zero-copy cold.ColdStep views in
// deterministic insertion order. Callers must keep the run in TierFlushing
// under lifecycleMu.RLock until cold serialization completes.
func (e *Engine) extractHotStepsOffLock(headChunk []byte, hdr *hotRunHeader, stackIDs []string, hint uint32) ([]cold.ColdStep, error) {
	var stackIdxByID map[string]uint16
	if len(stackIDs) > 0 {
		stackIdxByID = make(map[string]uint16, len(stackIDs))
		for i, sid := range stackIDs {
			if _, exists := stackIdxByID[sid]; !exists {
				if i <= math.MaxUint16 {
					stackIdxByID[sid] = uint16(i)
				} else {
					stackIdxByID[sid] = math.MaxUint16
				}
			}
		}
	}

	var out []cold.ColdStep
	if hdr.StepCount > 0 {
		out = make([]cold.ColdStep, 0, hdr.StepCount)
	}
	appendStep := func(sid string, data []byte) {
		idx, ok := stackIdxByID[sid]
		if !ok {
			idx = math.MaxUint16
		}
		var view []byte
		if len(data) > 0 {
			view = data[:len(data):len(data)]
		}
		out = append(out, cold.ColdStep{
			ID:         sid,
			Data:       view,
			StackIndex: idx,
		})
	}

	if hdr.InlineStepsLen > 0 {
		buf := inlineStepsSlice(headChunk, hdr)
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
			sid, data, err := decodeAndVerifyFrame(buf[off : off+int(fLen)])
			if err != nil {
				return nil, err
			}
			appendStep(string(sid), data)
			off += int(fLen)
		}
		return out, nil
	}

	if hdr.StepHeadHandle == InvalidHandle {
		return nil, nil
	}
	cur := hdr.StepHeadHandle
	for hops := 0; cur != InvalidHandle; hops++ {
		if hops >= maxChainHops {
			return nil, ErrCorruptFrame
		}
		chunk, err := e.alloc.SliceHint(cur, hint)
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
		meta := binary.LittleEndian.Uint32(chunk[12:16])

		if meta == stepChunkNormal {
			off := chunkHeaderSize
			for off < used {
				if off+stepFrameOverhead > used {
					return nil, ErrCorruptFrame
				}
				idLen := int(binary.LittleEndian.Uint16(chunk[off : off+2]))
				if off+stepFrameOverhead+idLen > used {
					return nil, ErrCorruptFrame
				}
				dataLen := uint64(binary.LittleEndian.Uint32(chunk[off+2+idLen : off+6+idLen]))
				fLen := uint64(stepFrameOverhead) + uint64(idLen) + dataLen
				if uint64(off)+fLen > uint64(used) {
					return nil, ErrCorruptFrame
				}
				sid, data, err := decodeAndVerifyFrame(chunk[off : off+int(fLen)])
				if err != nil {
					return nil, err
				}
				appendStep(string(sid), data)
				off += int(fLen)
			}
			cur = next
		} else if meta == stepChunkSpannedStart {
			if chunkHeaderSize+2 > used {
				return nil, ErrCorruptFrame
			}
			idLen := int(binary.LittleEndian.Uint16(chunk[chunkHeaderSize : chunkHeaderSize+2]))
			if chunkHeaderSize+2+idLen+4 > used {
				return nil, ErrCorruptFrame
			}
			dataLen := uint64(binary.LittleEndian.Uint32(chunk[chunkHeaderSize+2+idLen : chunkHeaderSize+6+idLen]))
			fLen := uint64(stepFrameOverhead) + uint64(idLen) + dataLen
			if fLen > math.MaxUint32 {
				return nil, ErrCorruptFrame
			}
			sid, data, err := readStepFrame(e.alloc, cur, chunkHeaderSize, uint32(fLen), hint)
			if err != nil {
				return nil, err
			}
			appendStep(string(sid), data)
			cur = next
			for contHops := 0; cur != InvalidHandle; contHops++ {
				if contHops >= maxChainHops {
					return nil, ErrCorruptFrame
				}
				c, err := e.alloc.SliceHint(cur, hint)
				if err != nil {
					return nil, err
				}
				if len(c) < chunkHeaderSize {
					return nil, ErrCorruptFrame
				}
				if binary.LittleEndian.Uint32(c[12:16]) != stepChunkSpannedCont {
					break
				}
				cur = SlabHandle(binary.LittleEndian.Uint64(c[0:8]))
			}
		} else {
			return nil, ErrCorruptFrame
		}
	}
	return out, nil
}

func (e *Engine) extractRawMetaAuxPendingInboxOffLock(headChunk []byte, hdr *hotRunHeader, hint uint32) (metaAux, pending, inbox []byte, err error) {
	if hdr.MetaAuxHandle != InvalidHandle {
		metaAux, err = readBlobChainView(e.alloc, hdr.MetaAuxHandle, hint)
		if err != nil {
			return nil, nil, nil, err
		}
	} else if hdr.InlineMetaAuxLen > 0 {
		end := hotRunHeaderSize + int(hdr.InlineMetaAuxLen)
		metaAux = headChunk[hotRunHeaderSize:end:end]
	}

	if hdr.PendingHandle != InvalidHandle {
		pending, err = readBlobChainView(e.alloc, hdr.PendingHandle, hint)
		if err != nil {
			return nil, nil, nil, err
		}
	} else if hdr.InlinePendingLen > 0 {
		start := len(headChunk) - int(hdr.InlinePendingLen)
		pending = headChunk[start:len(headChunk):len(headChunk)]
	}

	if hdr.InboxHandle != InvalidHandle {
		inbox, err = readBlobChainView(e.alloc, hdr.InboxHandle, hint)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	return metaAux, pending, inbox, nil
}

func runCreatedAtMS(runID ulid.ULID, lastTouchSec uint32) int64 {
	if t := runID.Time(); t > 0 && t <= math.MaxInt64 {
		return int64(t)
	}
	return int64(lastTouchSec) * 1000
}

// buildColdRunDataOffLock builds a cold.ColdRunData referencing immutable
// TierFlushing hot chunks directly (zero-copy for inline and single-chunk
// blobs/steps) completely off sp.mu.  Callers must own lifecycleMu.RLock and
// keep the run in TierFlushing until cold.WriteRun / cold.WriteRunsBatch finishes.
func (e *Engine) buildColdRunDataOffLock(
	hotHandle SlabHandle,
	lastTouchSec uint32,
	gen uint32,
	flushedLSN uint64,
	hint uint32,
) (*cold.ColdRunData, error) {
	if hotHandle == InvalidHandle {
		return nil, ErrCorruptFrame
	}
	headChunk, err := e.alloc.SliceHint(hotHandle, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	metaAux, pendingBytes, inboxBytes, err := e.extractRawMetaAuxPendingInboxOffLock(headChunk, &hdr, hint)
	if err != nil {
		return nil, err
	}
	deferBytes, err := e.extractColdSubRecordsFromHotOffLock(&hdr, hint)
	if err != nil {
		return nil, err
	}
	var stepInBytes []byte
	if hdr.StepInputsHandle != InvalidHandle {
		stepInBytes, err = readBlobChainView(e.alloc, hdr.StepInputsHandle, hint)
		if err != nil {
			return nil, err
		}
	}
	var eventsBytes []byte
	if hdr.EventsHandle != InvalidHandle {
		eventsBytes, err = readBlobChainView(e.alloc, hdr.EventsHandle, hint)
		if err != nil {
			return nil, err
		}
	} else if hdr.InlineEventsLen > 0 {
		off := hotRunHeaderSize + int(hdr.InlineMetaAuxLen)
		end := off + int(hdr.InlineEventsLen)
		eventsBytes = headChunk[off:end:end]
	}
	stackIDs, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
	if err != nil {
		return nil, err
	}
	steps, err := e.extractHotStepsOffLock(headChunk, &hdr, stackIDs, hint)
	if err != nil {
		return nil, err
	}

	auxKeys, err := extractMetaAuxKeys(metaAux)
	if err != nil {
		return nil, err
	}

	var coldFlags uint16
	if len(stepInBytes) > 0 {
		coldFlags |= coldMetaFlagHasStepInputs
	}
	cm := &decodedColdMeta{
		HdrFlags:        hdr.Flags &^ (hdrFlagColdDelta | hdrFlagColdHasStepInputs),
		ColdFlags:       coldFlags,
		UserFlags:       hdr.UserFlags,
		RunID:           hdr.RunID,
		AuxVersion:      hdr.AuxVersion,
		MetadataSize:    hdr.MetadataSize,
		StartedAtMS:     hdr.StartedAtMS,
		CreatedAtMS:     runCreatedAtMS(hdr.RunID, lastTouchSec),
		IdemExpiresAtMS: auxKeys.IdemExpiresAtMS,
		FlushedLSN:      flushedLSN,
		FlushedSeq:      partition.PartitionSeq(hdr.LastMutSeq),
		EventSize:       hdr.EventSize,
		StateSize:       hdr.StateSize,
		StepCount:       hdr.StepCount,
		DeferAggBytes:   hdr.DeferAggBytes,
		LastTouchSec:    lastTouchSec,
		DeferCount:      hdr.DeferCount,
		PendingCount:    hdr.PendingCount,
		QueueRoutingKey: hdr.QueueRoutingKey,
		MetaAux:         metaAux,
		Pending:         pendingBytes,
		Inbox:           inboxBytes,
		InlineStack:     stackIDs,
	}
	metaBytes, err := encodeColdMetaBytes(cm)
	if err != nil {
		return nil, err
	}
	sum := newColdSummary(cm)
	return &cold.ColdRunData{
		RunID:       hdr.RunID,
		Generation:  gen,
		MetaBytes:   metaBytes,
		DeferBytes:  deferBytes,
		StepInBytes: stepInBytes,
		EventsBytes: eventsBytes,
		StackIDs:    stackIDs,
		Steps:       steps,
		Summary:     sum.encode(),
	}, nil
}

type hotDeltaSnapshot struct {
	coldMeta   *decodedColdMeta
	summary    cold.Summary
	deferBytes []byte
	deltaStack []string
	deltaSteps []cold.ColdStep
}

func (e *Engine) extractHotDeltaSnapshotOffLock(
	hotHandle SlabHandle,
	lastTouchSec uint32,
	flushedLSN uint64,
	hint uint32,
) (*hotDeltaSnapshot, error) {
	if hotHandle == InvalidHandle {
		return nil, ErrCorruptFrame
	}
	headChunk, err := e.alloc.SliceHint(hotHandle, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	metaAux, pendingBytes, inboxBytes, err := e.extractRawMetaAuxPendingInboxOffLock(headChunk, &hdr, hint)
	if err != nil {
		return nil, err
	}
	deferBytes, err := e.extractColdSubRecordsFromHotOffLock(&hdr, hint)
	if err != nil {
		return nil, err
	}
	deltaStack, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
	if err != nil {
		return nil, err
	}
	deltaSteps, err := e.extractHotStepsOffLock(headChunk, &hdr, deltaStack, hint)
	if err != nil {
		return nil, err
	}

	auxKeys, err := extractMetaAuxKeys(metaAux)
	if err != nil {
		return nil, err
	}

	var coldFlags uint16
	if hdr.Flags&hdrFlagColdHasStepInputs != 0 {
		coldFlags |= coldMetaFlagHasStepInputs
	}
	cm := &decodedColdMeta{
		HdrFlags:        hdr.Flags &^ (hdrFlagColdDelta | hdrFlagColdHasStepInputs),
		ColdFlags:       coldFlags,
		UserFlags:       hdr.UserFlags,
		RunID:           hdr.RunID,
		AuxVersion:      hdr.AuxVersion,
		MetadataSize:    hdr.MetadataSize,
		StartedAtMS:     hdr.StartedAtMS,
		CreatedAtMS:     runCreatedAtMS(hdr.RunID, lastTouchSec),
		IdemExpiresAtMS: auxKeys.IdemExpiresAtMS,
		FlushedLSN:      flushedLSN,
		FlushedSeq:      partition.PartitionSeq(hdr.LastMutSeq),
		EventSize:       hdr.EventSize,
		StateSize:       hdr.StateSize,
		StepCount:       hdr.StepCount,
		DeferAggBytes:   hdr.DeferAggBytes,
		LastTouchSec:    lastTouchSec,
		DeferCount:      hdr.DeferCount,
		PendingCount:    hdr.PendingCount,
		QueueRoutingKey: hdr.QueueRoutingKey,
		MetaAux:         metaAux,
		Pending:         pendingBytes,
		Inbox:           inboxBytes,
	}
	sum := newColdSummary(cm)
	return &hotDeltaSnapshot{
		coldMeta:   cm,
		summary:    sum.encode(),
		deferBytes: deferBytes,
		deltaStack: deltaStack,
		deltaSteps: deltaSteps,
	}, nil
}

func (e *Engine) buildColdDeltaWriteOffLock(
	hotHandle SlabHandle,
	oldColdLoc cold.ColdLoc,
	lastTouchSec uint32,
	coldVer uint32,
	flushedLSN uint64,
	hint uint32,
) (*cold.ColdDeltaWrite, *decodedColdMeta, error) {
	deltaSnap, err := e.extractHotDeltaSnapshotOffLock(hotHandle, lastTouchSec, flushedLSN, hint)
	if err != nil {
		return nil, nil, err
	}
	baseStack, err := e.loadColdBaseOrder(oldColdLoc)
	if err != nil {
		return nil, nil, err
	}
	baseLen := len(baseStack)
	fullStack := make([]string, 0, baseLen+len(deltaSnap.deltaStack))
	fullStack = append(fullStack, baseStack...)
	fullStack = append(fullStack, deltaSnap.deltaStack...)
	deltaSnap.coldMeta.InlineStack = fullStack
	for i := range deltaSnap.deltaSteps {
		si := baseLen + i
		if si > math.MaxUint16 {
			si = math.MaxUint16
		}
		deltaSnap.deltaSteps[i].StackIndex = uint16(si)
	}
	updatedMeta, err := encodeColdMetaBytes(deltaSnap.coldMeta)
	if err != nil {
		return nil, nil, err
	}
	return &cold.ColdDeltaWrite{
		OldLoc:        oldColdLoc,
		NewGen:        coldVer,
		UpdatedMeta:   updatedMeta,
		UpdatedDefers: deltaSnap.deferBytes,
		NewSteps:      deltaSnap.deltaSteps,
		Summary:       deltaSnap.summary,
	}, deltaSnap.coldMeta, nil
}

// --- TierFlushing coordination ---

func (e *Engine) waitFlushEpoch(epoch uint64) {
	e.flushMu.Lock()
	for e.flushEpoch.Load() == epoch {
		e.flushCond.Wait()
	}
	e.flushMu.Unlock()
}

func (e *Engine) waitFlushEpochCtx(ctx context.Context, epoch uint64) error {
	if ctx != nil && ctx.Done() != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		stop := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				e.flushMu.Lock()
				e.flushCond.Broadcast()
				e.flushMu.Unlock()
			case <-stop:
			}
		}()
		defer close(stop)
	}
	e.flushMu.Lock()
	for e.flushEpoch.Load() == epoch && !e.isClosing() && (ctx == nil || ctx.Err() == nil) {
		e.flushCond.Wait()
	}
	e.flushMu.Unlock()
	if e.isClosing() {
		return ErrEngineClosed
	}
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

func (e *Engine) notifyFlushDone() {
	e.flushMu.Lock()
	e.flushEpoch.Add(1)
	e.flushCond.Broadcast()
	e.flushMu.Unlock()
}

// --- Cold Flush, Defrag & Tombstone GC ---

// FlushRun flushes a single live TierHot or TierColdWithHotDelta run to the
// cold store, freeing its hot DRAM slab chunks and clearing FirstUnflushedLSN.
// Calling FlushRun on an already-TierCold run is a no-op returning nil.
func (e *Engine) FlushRun(runID ulid.ULID) error {
	if err := e.UnhealthyError(); err != nil {
		return err
	}
	e.drainCommittedOverlayForRun(runID)
	hint := uint32(e.index.SprigFor(runID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.UnhealthyError(); err != nil {
		return err
	}
	if e.persistencePaused() {
		return nil
	}
	if e.cold == nil {
		return ErrColdNotConfigured
	}
	_, _, err := e.flushRunWithOpts(runID, hint, false, 0, 0, 0, &e.flushBytes.other)
	if err != nil {
		e.recordEngineOpError(err)
	}
	return err
}

func (e *Engine) flushRunWithOpts(
	runID ulid.ULID,
	hint uint32,
	checkAge bool,
	nowSec uint32,
	minAgeSec uint32,
	allowOverlayAbove uint64,
	counter *atomic.Uint64,
) (didFlush bool, dirtyFlush bool, err error) {
	for {
		if e.isClosing() {
			return false, false, ErrEngineClosed
		}
		if e.persistencePaused() || e.isRunInApplyingBatch(runID) {
			return false, false, nil
		}
		sp, bi, ok := e.index.tryLockSprig(runID)
		if !ok {
			return false, false, ErrEngineClosed
		}
		if e.isRunInApplyingBatch(runID) {
			sp.mu.Unlock()
			return false, false, nil
		}
		if allowOverlayAbove == 0 {
			if sp.hasOverlayLocked(runID) {
				sp.mu.Unlock()
				return false, false, nil
			}
		} else if minOv := sp.overlayMinLSNLocked(runID); minOv > 0 && minOv <= allowOverlayAbove {
			sp.mu.Unlock()
			return false, false, nil
		}
		slot, ent, found := sp.findLocked(bi, runID)
		if !found || !ent.IsLive() {
			sp.mu.Unlock()
			return false, false, record.ErrNotFound
		}
		if ent.TierState() == TierCold {
			sp.mu.Unlock()
			return false, false, nil
		}
		if ent.TierState() == TierFlushing {
			epoch := e.flushEpoch.Load()
			sp.mu.Unlock()
			e.waitFlushEpoch(epoch)
			continue
		}
		lastTouchSec := e.slotLastTouchSecLocked(sp, slot, ent, hint)
		if checkAge && (nowSec < lastTouchSec || nowSec-lastTouchSec < minAgeSec) {
			sp.mu.Unlock()
			return false, false, nil
		}

		lastMutLSN := e.slotLastMutLSNLocked(sp, slot, ent, hint)
		var commitPoint uint64
		if e.isCommitTracking() || e.isFenced() {
			commitPoint = e.CommittedLSN()
			if lastMutLSN > commitPoint {
				sp.mu.Unlock()
				return false, false, nil
			}
		}

		prevTier := ent.TierState()
		// A TierColdWithHotDelta run with FirstUnflushedLSN == 0 under WAL has
		// no unflushed mutations (e.g., it was materialized by lockForMutation
		// before an OOM failure). Re-evicting it does not represent net spill
		// progress for OOM escalation tracking.
		hasDirtyData := !e.hasWAL() || prevTier == TierHot || e.slotFirstUnflushedLSNLocked(sp, slot, ent, hint) > 0
		oldColdLoc := e.slotColdLocLocked(ent, hint)

		// Atomically pin oldColdLoc's Manifest/NormalRun block AND every
		// referenced DeltaSegment block BEFORE transitioning to TierFlushing
		// so concurrent DefragStep can never recycle any block mid-flush.
		var pinnedIDs []uint32
		if prevTier == TierColdWithHotDelta && !oldColdLoc.IsZero() {
			var pinErr error
			pinnedIDs, pinErr = e.cold.PinRunBlocks(oldColdLoc)
			if pinErr != nil {
				sp.mu.Unlock()
				if errors.Is(pinErr, cold.ErrInvalidColdLoc) {
					runtime.Gosched()
					continue
				}
				return false, false, pinErr
			}
		}

		gen := ent.Generation
		oldColdVer := e.slotColdBlockVerLocked(sp, slot, ent, hint)
		var minColdVer uint32
		if prevTier == TierColdWithHotDelta {
			if oldColdVer == 0 {
				oldColdVer = gen
			}
			minColdVer = oldColdVer
		}
		coldVer := e.nextColdWriteVer(runID, minColdVer, gen)
		var flushedLSN uint64
		if e.hasWAL() {
			flushedLSN = lastMutLSN
		}

		// Capture hotHandle and transition to TierFlushing BEFORE releasing sp.mu
		// so all hot chunk reads and serialization happen completely off the sprig
		// lock while TierFlushing blocks concurrent mutators (and keeps hot chunks
		// immutable for concurrent readers and this flush).
		hotHandle := SlabHandle(ent.HotHandle())
		if hotHandle == InvalidHandle {
			sp.mu.Unlock()
			e.cold.UnpinBlocks(pinnedIDs)
			return false, false, ErrCorruptFrame
		}

		// Record the local cold record version in the HeadChunk without mutating
		// ent.Generation so local cold flushes never drift logical run generations.
		e.setSlotColdBlockVerLocked(sp, slot, ent, coldVer, hint)
		ent.SetTierState(TierFlushing)
		e.inFlightColdFlushes.Add(1)
		sp.mu.Unlock()

		var (
			runData   *cold.ColdRunData
			deltaSnap *hotDeltaSnapshot
			writeErr  error
		)
		if prevTier == TierHot {
			runData, writeErr = e.buildColdRunDataOffLock(hotHandle, lastTouchSec, coldVer, flushedLSN, hint)
		} else {
			deltaSnap, writeErr = e.extractHotDeltaSnapshotOffLock(hotHandle, lastTouchSec, flushedLSN, hint)
		}

		// Ensure this run's flushedLSN is durable in the WAL and the commit
		// point is durably persisted in wal.ckpt before writing to cold so cold
		// state never overtakes WAL durability or the persisted commit point.
		if writeErr == nil && e.hasWAL() && flushedLSN > e.shardDurableLSN() {
			writeErr = e.rt.FlushWAL()
		}
		if writeErr == nil && e.hasWAL() && commitPoint > 0 {
			writeErr = e.persistCommitPointForExternalWrite(min(commitPoint, e.shardDurableLSN()))
		}

		var newLoc cold.ColdLoc
		if writeErr == nil {
			advanceAtomicMax(&e.coldFlushIntentLSN, flushedLSN)
			if prevTier == TierHot {
				newLoc, writeErr = e.cold.WriteRunCounted(runData, counter)
			} else {
				var baseStack []string
				baseStack, writeErr = e.loadColdBaseOrder(oldColdLoc)
				if writeErr == nil {
					baseLen := len(baseStack)
					fullStack := make([]string, 0, baseLen+len(deltaSnap.deltaStack))
					fullStack = append(fullStack, baseStack...)
					fullStack = append(fullStack, deltaSnap.deltaStack...)
					deltaSnap.coldMeta.InlineStack = fullStack
					for i := range deltaSnap.deltaSteps {
						si := baseLen + i
						if si > math.MaxUint16 {
							si = math.MaxUint16
						}
						deltaSnap.deltaSteps[i].StackIndex = uint16(si)
					}
					var updatedMeta []byte
					updatedMeta, writeErr = encodeColdMetaBytes(deltaSnap.coldMeta)
					if writeErr == nil {
						newLoc, writeErr = e.cold.AppendDeltaCounted(
							oldColdLoc,
							coldVer,
							updatedMeta,
							deltaSnap.deferBytes,
							deltaSnap.deltaSteps,
							deltaSnap.summary,
							counter,
						)
					}
				}
			}
		}

		e.cold.UnpinBlocks(pinnedIDs)
		sim.BuggifyYield("record.flush.after_cold_write")
		if writeErr == nil && flushedLSN > 0 {
			advanceAtomicMax(&e.coldMaxFlushedLSN, flushedLSN)
		}

		// Re-acquire sprig lock to commit TierFlushing -> TierCold (or revert on error).
		sp, bi, ok = e.index.tryLockSprig(runID)
		if !ok {
			e.inFlightColdFlushes.Add(-1)
			e.notifyFlushDone()
			return false, false, ErrEngineClosed
		}
		slot, ent, found = sp.findLocked(bi, runID)
		if writeErr != nil {
			if found && ent.TierState() == TierFlushing && ent.Generation == gen && e.slotColdLocLocked(ent, hint) == oldColdLoc {
				ent.SetTierState(prevTier)
				e.setSlotColdBlockVerLocked(sp, slot, ent, oldColdVer, hint)
			}
			sp.mu.Unlock()
			e.inFlightColdFlushes.Add(-1)
			e.notifyFlushDone()
			if errors.Is(writeErr, cold.ErrInvalidColdLoc) {
				runtime.Gosched()
				continue
			}
			return false, false, writeErr
		}

		var oldHotHandle SlabHandle
		var committed bool
		if found && ent.TierState() == TierFlushing && ent.Generation == gen && e.slotColdLocLocked(ent, hint) == oldColdLoc {
			oldHotHandle = SlabHandle(ent.HotHandle())
			ent.SetColdLoc(uint64(newLoc))
			ent.SetTierState(TierCold)
			sp.unmarkHotLocked(slot)
			sp.setColdVerOverrideLocked(slot, ent, coldVer)
			committed = true
		}
		sp.mu.Unlock()

		if oldHotHandle != InvalidHandle {
			freeRunChunks(e.alloc, oldHotHandle, hint)
			if e.alloc.HasExhaustedClass() {
				e.alloc.DrainLocalCaches()
			}
		}
		if committed && hasDirtyData {
			e.resetApplyOOM()
		}
		e.inFlightColdFlushes.Add(-1)
		e.notifyFlushDone()
		return committed, committed && hasDirtyData, nil
	}
}

const (
	// coldFlushChunkMaxPages caps each staged batch to 256 4 KiB pages (1 MiB),
	// matching cold.Store.WriteRunsBatch's internal 1 MiB coalescing window 1:1.
	// Staging only one 1 MiB chunk at a time ensures every run stays in
	// TierFlushing for at most one cold Fdatasync, keeps peak staging heap to
	// ~1 MiB, and emits zero extra cold Fdatasyncs.
	coldFlushChunkMaxPages = 256

	// coldStepFrameOverhead matches cold's per-step framing:
	// [IDLen:2][DataLen:4][CRC32C:4].
	coldStepFrameOverhead = 2 + 4 + 4
)

// estColdRunPages returns the exact 4 KiB page count occupied by d as a
// Layout 1 normal run in cold.Store, or coldFlushChunkMaxPages for oversized
// runs that use Layout 2 (Manifest + Jumbo blocks) so they flush promptly.
func estColdRunPages(d *cold.ColdRunData) int {
	total := cold.RecordHeaderSize + cold.NeedleHeaderSize +
		len(d.MetaBytes) +
		len(d.DeferBytes) +
		len(d.StepInBytes) +
		len(d.EventsBytes) +
		4 // stack count
	for _, id := range d.StackIDs {
		total += 2 + len(id)
	}
	for _, st := range d.Steps {
		fsize := coldStepFrameOverhead + len(st.ID) + len(st.Data)
		if len(st.Data) > cold.NormalRunMaxBytes || fsize > cold.NormalRunMaxBytes {
			return coldFlushChunkMaxPages
		}
		total += cold.StepDirEntrySize + fsize
	}
	if total > cold.NormalRunMaxBytes {
		return coldFlushChunkMaxPages
	}
	pages := (total + cold.PageSize - 1) / cold.PageSize
	if pages < 1 {
		pages = 1
	}
	return pages
}

// estColdDeltaPages estimates the 4 KiB page count occupied by a merged
// Layout 1 normal-run delta in cold.Store, or returns coldFlushChunkMaxPages
// for existing Manifest runs and deltas that will promote to Manifest so they
// flush promptly without holding prior staged normal runs in TierFlushing.
func estColdDeltaPages(
	oldLoc cold.ColdLoc,
	cm *decodedColdMeta,
	d *cold.ColdDeltaWrite,
) int {
	_, _, oldPageCnt, isManifest, _ := cold.DecodeColdLoc(oldLoc)
	if isManifest {
		return coldFlushChunkMaxPages
	}
	for _, st := range d.NewSteps {
		fsize := coldStepFrameOverhead + len(st.ID) + len(st.Data)
		if len(st.Data) > cold.NormalRunMaxBytes || fsize > cold.NormalRunMaxBytes {
			return coldFlushChunkMaxPages
		}
	}
	// StateSize already includes EventSize plus step inputs and steps; take
	// max(StateSize, EventSize) rather than summing them to avoid double-counting
	// event bytes and splitting 1 MiB coalesced delta batches prematurely.
	dataBytes := max(int(cm.StateSize), int(cm.EventSize))
	total := cold.RecordHeaderSize + cold.NeedleHeaderSize +
		len(d.UpdatedMeta) +
		len(d.UpdatedDefers) +
		dataBytes +
		4 // stack count
	for _, id := range cm.InlineStack {
		total += 2 + len(id) + cold.StepDirEntrySize + coldStepFrameOverhead + len(id)
	}
	if total > cold.NormalRunMaxBytes {
		return coldFlushChunkMaxPages
	}
	pages := (total + cold.PageSize - 1) / cold.PageSize
	if pages < int(oldPageCnt) {
		pages = int(oldPageCnt)
	}
	if pages < 1 {
		pages = 1
	}
	if pages > coldFlushChunkMaxPages {
		return coldFlushChunkMaxPages
	}
	return pages
}

// flushRunsBatch flushes candidate runs in 1 MiB (256-page) page-rounded
// chunks matching cold.Store.WriteBatch's coalescing buffer. Both TierHot and
// TierColdWithHotDelta runs are flushed in exact candidate order, coalescing
// normal runs and normal-run deltas together into 1 MiB writes. Only one chunk
// is staged in TierFlushing at a time, and WAL flushes are amortized across
// all chunks in the pass whenever no concurrent WAL append overtakes
// walDurable. When stopUnderBytes > 0, flushing stops as soon as allocated
// slab DRAM drops to or below stopUnderBytes.
func (e *Engine) flushRunsBatch(
	candidates []ulid.ULID,
	checkAge bool,
	minAgeSec uint32,
	stopUnderBytes int64,
) (int, error) {
	return e.flushRunsBatchWithOverlayLimit(candidates, checkAge, minAgeSec, stopUnderBytes, 0)
}

func (e *Engine) flushRunsBatchWithOverlayLimit(
	candidates []ulid.ULID,
	checkAge bool,
	minAgeSec uint32,
	stopUnderBytes int64,
	allowOverlayAbove uint64,
) (int, error) {
	var stopFn func() bool
	if stopUnderBytes > 0 {
		stopFn = func() bool {
			return e.alloc.AllocatedBytes() <= stopUnderBytes
		}
	}
	counter := &e.flushBytes.other
	if checkAge {
		counter = &e.flushBytes.age
	}
	flushed, _, err := e.flushRunsBatchWithStopAndOverlay(candidates, checkAge, minAgeSec, false, allowOverlayAbove, stopFn, counter)
	return flushed, err
}

func (e *Engine) flushRunsBatchWithStop(
	candidates []ulid.ULID,
	checkAge bool,
	minAgeSec uint32,
	drainLocalCaches bool,
	stopFn func() bool,
	counter *atomic.Uint64,
) (int, int, error) {
	return e.flushRunsBatchWithStopAndOverlay(candidates, checkAge, minAgeSec, drainLocalCaches, 0, stopFn, counter)
}

func (e *Engine) flushRunsBatchWithStopAndOverlay(
	candidates []ulid.ULID,
	checkAge bool,
	minAgeSec uint32,
	drainLocalCaches bool,
	allowOverlayAbove uint64,
	stopFn func() bool,
	counter *atomic.Uint64,
) (int, int, error) {
	if e.isClosing() {
		return 0, 0, ErrEngineClosed
	}
	if e.persistencePaused() {
		return 0, 0, nil
	}
	if err := e.UnhealthyError(); err != nil {
		return 0, 0, err
	}
	type stagedItem struct {
		runID        ulid.ULID
		hint         uint32
		gen          uint32
		prevTier     uint8
		oldColdLoc   cold.ColdLoc
		oldColdVer   uint32
		coldVer      uint32
		flushedLSN   uint64
		hasDirtyData bool
		pinnedIDs    []uint32
	}

	batch := make([]stagedItem, 0, min(len(candidates), coldFlushChunkMaxPages))
	ops := make([]cold.BatchWriteOp, 0, min(len(candidates), coldFlushChunkMaxPages))
	batchPages := 0
	flushed := 0
	dirtyFlushed := 0
	var walDurable uint64
	if e.hasWAL() {
		walDurable = e.shardDurableLSN()
	}
	chunkNeedsWALFlush := false
	var chunkCommitPoint uint64

	unpinBatch := func() {
		for idx := range batch {
			if len(batch[idx].pinnedIDs) > 0 {
				e.cold.UnpinBlocks(batch[idx].pinnedIDs)
				batch[idx].pinnedIDs = nil
			}
		}
	}

	commitRange := func(items []stagedItem, locs []cold.ColdLoc) error {
		for i, item := range items {
			var loc cold.ColdLoc
			if i < len(locs) {
				loc = locs[i]
			}
			sp, bi, ok := e.index.tryLockSprig(item.runID)
			if !ok {
				e.notifyFlushDone()
				return ErrEngineClosed
			}
			slot, ent, found := sp.findLocked(bi, item.runID)
			var oldHotHandle SlabHandle
			if loc != 0 {
				if item.flushedLSN > 0 {
					advanceAtomicMax(&e.coldMaxFlushedLSN, item.flushedLSN)
				}
				if found && ent.TierState() == TierFlushing && ent.Generation == item.gen && e.slotColdLocLocked(ent, item.hint) == item.oldColdLoc {
					oldHotHandle = SlabHandle(ent.HotHandle())
					ent.SetColdLoc(uint64(loc))
					ent.SetTierState(TierCold)
					sp.unmarkHotLocked(slot)
					sp.setColdVerOverrideLocked(slot, ent, item.coldVer)
					flushed++
					if item.hasDirtyData {
						dirtyFlushed++
					}
				}
			} else if found && ent.TierState() == TierFlushing && ent.Generation == item.gen && e.slotColdLocLocked(ent, item.hint) == item.oldColdLoc {
				ent.SetTierState(item.prevTier)
				e.setSlotColdBlockVerLocked(sp, slot, ent, item.oldColdVer, item.hint)
			}
			sp.mu.Unlock()
			if oldHotHandle != InvalidHandle {
				freeRunChunks(e.alloc, oldHotHandle, item.hint)
			}
		}
		e.notifyFlushDone()
		return nil
	}

	flushChunk := func() error {
		if len(batch) == 0 {
			return nil
		}
		var retryIDs []ulid.ULID
		err := func() error {
			batchLen := int32(len(batch))
			dirtyBefore := dirtyFlushed
			defer func() {
				unpinBatch()
				clear(batch)
				clear(ops)
				batch = batch[:0]
				ops = ops[:0]
				batchPages = 0
				chunkNeedsWALFlush = false
				chunkCommitPoint = 0
				if dirtyFlushed > dirtyBefore {
					e.resetApplyOOM()
				}
				e.inFlightColdFlushes.Add(-batchLen)
			}()

			if chunkNeedsWALFlush && e.hasWAL() {
				if err := e.rt.FlushWAL(); err != nil {
					unpinBatch()
					if cErr := commitRange(batch, nil); cErr != nil {
						return cErr
					}
					return err
				}
				walDurable = e.shardDurableLSN()
			}
			if e.hasWAL() && chunkCommitPoint > 0 && e.isCommitTracking() {
				if chunkCommitPoint > walDurable {
					walDurable = e.shardDurableLSN()
				}
				if err := e.persistCommitPointForExternalWrite(min(chunkCommitPoint, walDurable)); err != nil {
					unpinBatch()
					if cErr := commitRange(batch, nil); cErr != nil {
						return cErr
					}
					return err
				}
			}

			for _, item := range batch {
				advanceAtomicMax(&e.coldFlushIntentLSN, item.flushedLSN)
			}
			locs, writeErr := e.cold.WriteBatchCounted(ops, counter)
			isInvalidLoc := errors.Is(writeErr, cold.ErrInvalidColdLoc)
			if writeErr != nil && !isInvalidLoc {
				e.recordEngineOpError(writeErr)
			}
			unpinBatch()
			sim.BuggifyYield("record.flush.after_cold_write")
			if cErr := commitRange(batch, locs); cErr != nil {
				return cErr
			}
			if drainLocalCaches || e.alloc.HasExhaustedClass() {
				e.alloc.DrainLocalCaches()
			}
			if isInvalidLoc {
				for idx, item := range batch {
					if idx >= len(locs) || locs[idx] == 0 {
						retryIDs = append(retryIDs, item.runID)
					}
				}
				if rErr := e.coldLocRetryErr(); rErr != nil {
					retryIDs = nil
					if e.persistencePaused() {
						return nil
					}
					return rErr
				}
				return nil
			}
			return writeErr
		}()
		if err != nil {
			return err
		}
		for _, rid := range retryIDs {
			if e.isClosing() {
				return ErrEngineClosed
			}
			if e.persistencePaused() || e.isRunInApplyingBatch(rid) {
				continue
			}
			if stopFn != nil && stopFn() {
				break
			}
			didFlush, dirtyFlush, rErr := e.flushRunWithOpts(rid, uint32(e.index.SprigFor(rid)), checkAge, e.nowSec(), minAgeSec, allowOverlayAbove, counter)
			if rErr != nil {
				if errors.Is(rErr, record.ErrNotFound) {
					continue
				}
				return rErr
			}
			if didFlush {
				flushed++
				if dirtyFlush {
					dirtyFlushed++
				}
				if drainLocalCaches {
					e.alloc.DrainLocalCaches()
				}
			}
		}
		return nil
	}

	revertBatch := func() {
		if len(batch) == 0 {
			return
		}
		batchLen := int32(len(batch))
		unpinBatch()
		_ = commitRange(batch, nil)
		clear(batch)
		clear(ops)
		batch = batch[:0]
		ops = ops[:0]
		batchPages = 0
		chunkNeedsWALFlush = false
		chunkCommitPoint = 0
		e.inFlightColdFlushes.Add(-batchLen)
	}

	for i := 0; i < len(candidates); i++ {
		if e.isClosing() {
			revertBatch()
			return flushed, dirtyFlushed, ErrEngineClosed
		}
		if e.persistencePaused() {
			revertBatch()
			return flushed, dirtyFlushed, nil
		}
		if stopFn != nil && len(batch) == 0 && stopFn() {
			break
		}

		runID := candidates[i]
		hint := uint32(e.index.SprigFor(runID))
		sp, bi, ok := e.index.tryLockSprig(runID)
		if !ok {
			revertBatch()
			return flushed, dirtyFlushed, ErrEngineClosed
		}
		if e.isRunInApplyingBatch(runID) {
			sp.mu.Unlock()
			continue
		}
		if allowOverlayAbove == 0 {
			if sp.hasOverlayLocked(runID) {
				sp.mu.Unlock()
				continue
			}
		} else if minOv := sp.overlayMinLSNLocked(runID); minOv > 0 && minOv <= allowOverlayAbove {
			sp.mu.Unlock()
			continue
		}
		slot, ent, found := sp.findLocked(bi, runID)
		if !found || !ent.IsLive() || ent.TierState() == TierCold || ent.TierState() == TierFlushing {
			sp.mu.Unlock()
			continue
		}
		nowSec := e.nowSec()
		lastTouchSec := e.slotLastTouchSecLocked(sp, slot, ent, hint)
		if checkAge && (nowSec < lastTouchSec || nowSec-lastTouchSec < minAgeSec) {
			sp.mu.Unlock()
			continue
		}

		lastMutLSN := e.slotLastMutLSNLocked(sp, slot, ent, hint)
		var commitPoint uint64
		if e.isCommitTracking() || e.isFenced() {
			commitPoint = e.CommittedLSN()
			if lastMutLSN > commitPoint {
				sp.mu.Unlock()
				continue
			}
		}

		prevTier := ent.TierState()
		hasDirtyData := !e.hasWAL() || prevTier == TierHot || e.slotFirstUnflushedLSNLocked(sp, slot, ent, hint) > 0
		oldColdLoc := e.slotColdLocLocked(ent, hint)

		// Atomically pin oldColdLoc's NormalRun/Manifest block (and every
		// referenced DeltaSegment block) under sp.mu BEFORE transitioning to
		// TierFlushing so concurrent DefragStep can never recycle them mid-batch.
		var pinnedIDs []uint32
		if prevTier == TierColdWithHotDelta && !oldColdLoc.IsZero() {
			var pinErr error
			pinnedIDs, pinErr = e.cold.PinRunBlocks(oldColdLoc)
			if pinErr != nil {
				sp.mu.Unlock()
				if errors.Is(pinErr, cold.ErrInvalidColdLoc) {
					if rErr := e.coldLocRetryErr(); rErr != nil {
						revertBatch()
						if e.persistencePaused() {
							return flushed, dirtyFlushed, nil
						}
						return flushed, dirtyFlushed, rErr
					}
					// Flush any staged items before yielding so we never hold
					// TierFlushing or pins on other blocks while waiting on defrag.
					if err := flushChunk(); err != nil {
						return flushed, dirtyFlushed, err
					}
					if stopFn != nil && stopFn() {
						break
					}
					runtime.Gosched()
					i--
					continue
				}
				_ = flushChunk()
				return flushed, dirtyFlushed, pinErr
			}
		}

		hotHandle := SlabHandle(ent.HotHandle())
		if hotHandle == InvalidHandle {
			sp.mu.Unlock()
			e.cold.UnpinBlocks(pinnedIDs)
			_ = flushChunk()
			return flushed, dirtyFlushed, ErrCorruptFrame
		}
		gen := ent.Generation
		oldColdVer := e.slotColdBlockVerLocked(sp, slot, ent, hint)
		var minColdVer uint32
		if prevTier == TierColdWithHotDelta {
			if oldColdVer == 0 {
				oldColdVer = gen
			}
			minColdVer = oldColdVer
		}
		coldVer := e.nextColdWriteVer(runID, minColdVer, gen)
		var flushedLSN uint64
		if e.hasWAL() {
			flushedLSN = lastMutLSN
		}
		e.setSlotColdBlockVerLocked(sp, slot, ent, coldVer, hint)
		ent.SetTierState(TierFlushing)
		e.inFlightColdFlushes.Add(1)
		sp.mu.Unlock()

		item := stagedItem{
			runID:        runID,
			hint:         hint,
			gen:          gen,
			prevTier:     prevTier,
			oldColdLoc:   oldColdLoc,
			oldColdVer:   oldColdVer,
			coldVer:      coldVer,
			flushedLSN:   flushedLSN,
			hasDirtyData: hasDirtyData,
			pinnedIDs:    pinnedIDs,
		}
		revertItem := func() {
			if rsp, rbi, rok := e.index.tryLockSprig(item.runID); rok {
				if rslot, rent, rfound := rsp.findLocked(rbi, item.runID); rfound &&
					rent.TierState() == TierFlushing && rent.Generation == item.gen && e.slotColdLocLocked(rent, item.hint) == item.oldColdLoc {
					rent.SetTierState(item.prevTier)
					e.setSlotColdBlockVerLocked(rsp, rslot, rent, item.oldColdVer, item.hint)
				}
				rsp.mu.Unlock()
			}
			if len(item.pinnedIDs) > 0 {
				e.cold.UnpinBlocks(item.pinnedIDs)
				item.pinnedIDs = nil
			}
			e.inFlightColdFlushes.Add(-1)
			e.notifyFlushDone()
		}

		var (
			op       cold.BatchWriteOp
			estPages int
			prepErr  error
		)
		if prevTier == TierHot {
			var runData *cold.ColdRunData
			runData, prepErr = e.buildColdRunDataOffLock(hotHandle, lastTouchSec, coldVer, flushedLSN, hint)
			if prepErr == nil {
				op.Run = runData
				estPages = estColdRunPages(runData)
			}
		} else {
			var (
				deltaWrite *cold.ColdDeltaWrite
				cm         *decodedColdMeta
			)
			deltaWrite, cm, prepErr = e.buildColdDeltaWriteOffLock(hotHandle, oldColdLoc, lastTouchSec, coldVer, flushedLSN, hint)
			if prepErr == nil {
				op.Delta = deltaWrite
				estPages = estColdDeltaPages(oldColdLoc, cm, deltaWrite)
			}
		}
		if prepErr != nil {
			revertItem()
			if errors.Is(prepErr, cold.ErrInvalidColdLoc) {
				if rErr := e.coldLocRetryErr(); rErr != nil {
					revertBatch()
					if e.persistencePaused() {
						return flushed, dirtyFlushed, nil
					}
					return flushed, dirtyFlushed, rErr
				}
				if err := flushChunk(); err != nil {
					return flushed, dirtyFlushed, err
				}
				if stopFn != nil && stopFn() {
					break
				}
				runtime.Gosched()
				i--
				continue
			}
			_ = flushChunk()
			return flushed, dirtyFlushed, prepErr
		}

		if len(batch) > 0 && batchPages+estPages > coldFlushChunkMaxPages {
			if err := flushChunk(); err != nil {
				revertItem()
				return flushed, dirtyFlushed, err
			}
			if stopFn != nil && stopFn() {
				revertItem()
				break
			}
		}
		if e.hasWAL() && flushedLSN > walDurable {
			walDurable = e.shardDurableLSN()
			if flushedLSN > walDurable {
				chunkNeedsWALFlush = true
			}
		}
		if commitPoint > chunkCommitPoint {
			chunkCommitPoint = commitPoint
		}
		batch = append(batch, item)
		ops = append(ops, op)
		batchPages += estPages

		if batchPages >= coldFlushChunkMaxPages {
			if err := flushChunk(); err != nil {
				return flushed, dirtyFlushed, err
			}
			if stopFn != nil && stopFn() {
				break
			}
		}
	}

	if err := flushChunk(); err != nil {
		return flushed, dirtyFlushed, err
	}
	return flushed, dirtyFlushed, nil
}

// FlushAgedRuns sweeps all sprigs and flushes every TierHot or
// TierColdWithHotDelta run whose age (nowSec - LastTouchSec) >= flushAgeSec.
func (e *Engine) FlushAgedRuns() (int, error) {
	e.drainCommittedOverlayBestEffort(e.closeCtx)
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.isClosing() {
		return 0, ErrEngineClosed
	}
	if e.cold == nil || e.persistencePaused() {
		return 0, nil
	}
	nowSec := e.nowSec()
	spPtr := e.index.sprigs.Load()
	if spPtr == nil {
		return 0, nil
	}
	sprigs := *spPtr

	var candidates []ulid.ULID
	for i := range sprigs {
		sp := &sprigs[i]
		sp.mu.RLock()
		for slot := range sp.hotSlots {
			if int(slot) >= len(sp.entries) {
				continue
			}
			ent := &sp.entries[slot]
			tier := ent.TierState()
			if tier != TierHot && tier != TierColdWithHotDelta {
				continue
			}
			lastTouchSec := e.slotLastTouchSecLocked(sp, slot, ent, uint32(i))
			if nowSec >= lastTouchSec && nowSec-lastTouchSec >= e.flushAgeSec {
				candidates = append(candidates, ent.RunID)
			}
		}
		sp.mu.RUnlock()
	}

	return e.flushRunsBatch(candidates, true, e.flushAgeSec, 0)
}

// hotRunClassMaskLocked returns a bitmask of slab size classes [0..5] directly
// referenced by a live hot or cold-with-hot-delta run's head chunk and header
// handles so FlushForPressure can prioritize runs using exhausted classes.
func (e *Engine) hotRunClassMaskLocked(ent *RunIndexEntry, hint uint32) uint32 {
	var mask uint32
	if c := SlabHandle(ent.HotHandle()).Class(); c >= 0 {
		mask |= uint32(1) << uint(c)
	}
	headChunk := e.slotHeadChunkLocked(ent, hint)
	if headChunk == nil {
		return mask
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return mask
	}
	for _, h := range [11]SlabHandle{
		hdr.MetaAuxHandle,
		hdr.EventsHandle,
		hdr.StepInputsHandle,
		hdr.StepHeadHandle,
		hdr.StepTailHandle,
		hdr.StepDirHandle,
		hdr.StackHeadHandle,
		hdr.StackTailHandle,
		hdr.PendingHandle,
		hdr.DefersHandle,
		hdr.InboxHandle,
	} {
		if c := h.Class(); c >= 0 {
			mask |= uint32(1) << uint(c)
		}
	}
	if int(hdr.StateSize) >= SizeClasses[numCachedClasses] || int(hdr.EventSize) >= SizeClasses[numCachedClasses] {
		mask |= uint32(1) << uint(numCachedClasses)
	}
	return mask
}

// FlushForPressure flushes oldest hot/delta runs to cold while allocated slab
// DRAM exceeds highWaterMark * MaxActiveBytes(), active slabs exceed the
// dynamic active-slab cap, or any slab size class is exhausted (even when total
// arena utilization is below highWaterMark).
func (e *Engine) FlushForPressure() (int, error) {
	// Spill already-materialized hot/delta runs FIRST so we free DRAM before
	// draining more committed overlay records into a pressured slab arena.
	flushed, err := e.flushForPressureNoDrain()
	if err != nil || flushed > 0 {
		return flushed, err
	}
	e.drainCommittedOverlayBestEffort(e.closeCtx)
	return e.flushForPressureNoDrain()
}

func (e *Engine) flushForPressureNoDrain() (int, error) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.isClosing() {
		return 0, ErrEngineClosed
	}
	if e.cold == nil || e.persistencePaused() {
		return 0, nil
	}
	threshold := int64(float64(e.alloc.MaxActiveBytes()) * e.highWaterMark)
	overBytes := e.alloc.AllocatedBytes() > threshold
	overSlabs := e.alloc.activeSlabs() > e.alloc.maxActiveSlabs.Load()
	classExhausted := e.alloc.HasExhaustedClass()
	if !overBytes && !overSlabs && !classExhausted {
		if e.applyOOMNeedSpill.CompareAndSwap(true, false) {
			if e.inFlightColdFlushes.Load() > 0 {
				e.resetApplyOOM()
			} else {
				e.applyOOMSpillEmpty.Store(true)
			}
		}
		return 0, nil
	}
	if classExhausted || overSlabs {
		e.alloc.DrainLocalCaches()
		overBytes = e.alloc.AllocatedBytes() > threshold
		overSlabs = e.alloc.activeSlabs() > e.alloc.maxActiveSlabs.Load()
		classExhausted = e.alloc.HasExhaustedClass()
		if !overBytes && !overSlabs && !classExhausted {
			// No runs were flushed to cold (DrainLocalCaches may have only
			// reclaimed chunks rolled back by the failing record itself). If
			// the post-spill retry succeeds, applyDecodedWALRecord resets the
			// OOM streak; if it still OOMs, count this as an empty spill.
			if e.applyOOMNeedSpill.CompareAndSwap(true, false) {
				if e.inFlightColdFlushes.Load() > 0 {
					e.resetApplyOOM()
				} else {
					e.applyOOMSpillEmpty.Store(true)
				}
			}
			return 0, nil
		}
	}

	targetClassMask := e.alloc.ExhaustedClassMask()
	if classExhausted {
		for class := 0; class < NumSizeClasses; class++ {
			if e.alloc.ClassNeedsFlush(class) {
				targetClassMask |= uint32(1) << uint(class)
			}
		}
	}

	spPtr := e.index.sprigs.Load()
	if spPtr == nil {
		if e.applyOOMNeedSpill.CompareAndSwap(true, false) {
			if e.inFlightColdFlushes.Load() > 0 {
				e.resetApplyOOM()
			} else {
				e.applyOOMSpillEmpty.Store(true)
			}
		}
		return 0, nil
	}
	sprigs := *spPtr

	type hotCand struct {
		runID        ulid.ULID
		lastTouchSec uint32
		matchesClass bool
	}
	var cands []hotCand
	for i := range sprigs {
		sp := &sprigs[i]
		sp.mu.RLock()
		for slot := range sp.hotSlots {
			if int(slot) >= len(sp.entries) {
				continue
			}
			ent := &sp.entries[slot]
			tier := ent.TierState()
			if tier == TierHot || tier == TierColdWithHotDelta {
				matches := false
				if targetClassMask != 0 {
					matches = e.hotRunClassMaskLocked(ent, uint32(i))&targetClassMask != 0
				}
				cands = append(cands, hotCand{
					runID:        ent.RunID,
					lastTouchSec: e.slotLastTouchSecLocked(sp, slot, ent, uint32(i)),
					matchesClass: matches,
				})
			}
		}
		sp.mu.RUnlock()
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].matchesClass != cands[j].matchesClass {
			return cands[i].matchesClass
		}
		if cands[i].lastTouchSec != cands[j].lastTouchSec {
			return cands[i].lastTouchSec < cands[j].lastTouchSec
		}
		return cands[i].runID.Compare(cands[j].runID) < 0
	})

	ids := make([]ulid.ULID, len(cands))
	for i, c := range cands {
		ids[i] = c.runID
	}
	stopFn := func() bool {
		return e.alloc.AllocatedBytes() <= threshold &&
			!e.alloc.HasExhaustedClass() &&
			e.alloc.activeSlabs() <= e.alloc.maxActiveSlabs.Load()
	}
	drainAfterFlush := classExhausted || overSlabs
	flushed, dirtyFlushed, err := e.flushRunsBatchWithStop(ids, false, 0, drainAfterFlush, stopFn, &e.flushBytes.pressure)
	if drainAfterFlush && flushed > 0 {
		e.alloc.DrainLocalCaches()
	}
	if err == nil {
		if dirtyFlushed > 0 || e.inFlightColdFlushes.Load() > 0 {
			e.resetApplyOOM()
		} else if e.applyOOMNeedSpill.CompareAndSwap(true, false) {
			e.applyOOMSpillEmpty.Store(true)
		}
	}
	return flushed, err
}

// FlushForWALBudget flushes hot/delta runs with the oldest FirstUnflushedLSN to
// cold when total WAL bytes exceed walCheckpointBudget, allowing subsequent
// ReclaimWAL passes to reclaim old WAL segments even when a run is continuously
// touched (and thus never aged out by FlushAgedRuns).
func (e *Engine) FlushForWALBudget() (int, error) {
	e.drainCommittedOverlayBestEffort(e.closeCtx)
	return e.flushForWALBudget(0, false)
}

func (e *Engine) advanceWALCheckpointAfterFlush() {
	if e.rt == nil || e.isClosing() || e.walFlushFenced() || e.persistencePaused() || e.UnhealthyError() != nil {
		return
	}
	ctx := e.closeCtx
	if ctx == nil {
		ctx = context.Background()
	}
	prevCkpt := e.rt.CheckpointLSN()
	prevFloor := e.rt.ReclaimFloor()
	if err := e.rt.ReclaimWAL(ctx); err != nil {
		e.reportMaintErr(MaintStageReclaimWAL, mapRunShardErr(err))
		return
	}
	if e.onWALCheckpointAdvance != nil && (e.rt.CheckpointLSN() > prevCkpt || e.rt.ReclaimFloor() > prevFloor) {
		e.onWALCheckpointAdvance()
	}
}

func (e *Engine) maintStopSignaled() bool {
	if e.maintStop == nil {
		return false
	}
	select {
	case <-e.maintStop:
		return true
	default:
		return false
	}
}

func (e *Engine) flushForWALBudget(timeBudget time.Duration, incremental bool) (int, error) {
	if e.isClosing() {
		return 0, ErrEngineClosed
	}
	budget := e.walCheckpointBudget.Load()
	if !e.hasWAL() || e.coldFS == nil || budget <= 0 || e.persistencePaused() {
		return 0, nil
	}
	if incremental && (e.walFlushFenced() || e.maintStopSignaled() || e.UnhealthyError() != nil) {
		return 0, nil
	}
	wst := e.rt.WALStats()
	if e.walRetainedBytes(wst) <= budget {
		return 0, nil
	}

	var cutoffLSN uint64
	if wst.SealedSegments > 0 {
		// Only flush runs that actually pin sealed WAL segments pushing the
		// shared/local WAL over budget. Shards whose unflushed runs live only
		// in newer tail segments within budget get cutoffLSN == 0 and exit
		// without scanning RunIndex or flushing early.
		cutoffLSN = e.rt.WALExcessSealedMaxLSN(budget)
		if cutoffLSN == 0 {
			return 0, nil
		}
	} else if e.rt.WALPerShardLSN() && e.rt.WALRetainedBytes() == 0 {
		return 0, nil
	}
	return e.flushWALRuns(context.Background(), cutoffLSN, timeBudget, incremental, &e.flushBytes.walBudget)
}

// FlushForRestart writes dirty runs through a fixed target even when the WAL
// is under budget.  one old dirty run can force replay of the entire WAL.
func (e *Engine) FlushForRestart(ctx context.Context, target uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if target == 0 || !e.hasWAL() || e.coldFS == nil || e.isFenced() {
		return nil
	}
	e.drainCommittedOverlayBestEffort(ctx)
	_, err := e.flushWALRuns(ctx, target, 0, false, &e.flushBytes.restart)
	return err
}

func (e *Engine) flushWALRuns(ctx context.Context, cutoffLSN uint64, timeBudget time.Duration, incremental bool, counter *atomic.Uint64) (int, error) {
	flushAll := cutoffLSN > 0

	// Pin-awareness: while a catchup snapshot holds PinWAL(minPin), neither
	// CheckpointLSN nor NodeWALCoordinator can advance past minPin-1. Clamp
	// cutoffLSN below minPin so we never waste cold I/O flushing runs above an
	// active pin (which would only compete with the catchup transfer).
	minPin := e.rt.MinActivePinLSN()
	if minPin > 0 {
		if minPin <= 1 {
			return 0, nil
		}
		pinCap := minPin - 1
		if cutoffLSN == 0 || cutoffLSN > pinCap {
			cutoffLSN = pinCap
		}
	}

	// Checkpoint-awareness: if this shard's durable CheckpointLSN already covers
	// cutoffLSN, no live hot/delta run can have FirstUnflushedLSN <= cutoffLSN.
	// Skip the full-sprig scan; in incremental mode, republish the WAL floor if
	// it still lags behind CheckpointLSN (e.g. right after a snapshot unpin).
	if cutoffLSN > 0 {
		ckpt := e.rt.CheckpointLSN()
		if ckpt >= cutoffLSN {
			if incremental {
				floor := e.rt.ReclaimFloor()
				if floor <= cutoffLSN && (minPin == 0 || floor < minPin) {
					e.advanceWALCheckpointAfterFlush()
				}
			}
			return 0, nil
		}
	}

	type walCand struct {
		runID    ulid.ULID
		firstLSN uint64
	}
	var cands []walCand

	e.lifecycleMu.RLock(0)
	if e.isClosing() {
		e.lifecycleMu.RUnlock(0)
		return 0, ErrEngineClosed
	}
	if e.cold == nil || e.persistencePaused() || (incremental && e.walFlushFenced()) {
		e.lifecycleMu.RUnlock(0)
		return 0, nil
	}
	spPtr := e.index.sprigs.Load()
	if spPtr != nil {
		sprigs := *spPtr
		for i := range sprigs {
			if err := ctx.Err(); err != nil {
				e.lifecycleMu.RUnlock(0)
				return 0, err
			}
			sp := &sprigs[i]
			sp.mu.RLock()
			for slot := range sp.hotSlots {
				if int(slot) >= len(sp.entries) {
					continue
				}
				ent := &sp.entries[slot]
				tier := ent.TierState()
				if tier != TierHot && tier != TierColdWithHotDelta {
					continue
				}
				if lsn := e.slotFirstUnflushedLSNLocked(sp, slot, ent, uint32(i)); lsn > 0 && (cutoffLSN == 0 || lsn <= cutoffLSN) {
					cands = append(cands, walCand{runID: ent.RunID, firstLSN: lsn})
				}
			}
			sp.mu.RUnlock()
		}
	}
	e.lifecycleMu.RUnlock(0)

	if len(cands) == 0 {
		// All hot/delta runs <= cutoffLSN may already be flushed or deleted
		// (leaving only pending cold tombstones or an unadvanced checkpoint).
		// In incremental mode, run ReclaimWAL so tombstones flush and
		// CheckpointLSN advances instead of looping on empty kicks.
		if incremental {
			e.advanceWALCheckpointAfterFlush()
		}
		return 0, nil
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].firstLSN != cands[j].firstLSN {
			return cands[i].firstLSN < cands[j].firstLSN
		}
		return cands[i].runID.Compare(cands[j].runID) < 0
	})

	var ids []ulid.ULID
	if flushAll {
		ids = make([]ulid.ULID, len(cands))
		for i, c := range cands {
			ids[i] = c.runID
		}
	} else {
		n := len(cands) / 4
		if n < 1 {
			n = 1
		}
		ids = make([]ulid.ULID, n)
		for i := 0; i < n; i++ {
			ids[i] = cands[i].runID
		}
	}

	// Flush in bounded LSN-ordered slices, releasing lifecycleMu.RLock(0)
	// between slices so failover LockAll operations never stall behind large
	// backlogs and incremental maintenance passes advance CheckpointLSN +
	// notify shared WAL reclaim as each oldest slice lands in cold. When
	// timeBudget > 0, enforce the deadline between individual cold-write chunks
	// inside flushRunsBatchWithStop so slow syncs never overrun the budget.
	startMono := e.clock.MonoNow()
	totalFlushed := 0
	timeBudgetExceeded := false
	var chunkStopFn func() bool
	if timeBudget > 0 || ctx.Done() != nil {
		chunkStopFn = func() bool {
			timeBudgetExceeded = timeBudget > 0 && e.clock.MonoNow()-startMono >= timeBudget
			return timeBudgetExceeded || ctx.Err() != nil
		}
	}
	rekickRemaining := func() {
		if totalFlushed > 0 && e.walBudgetKick != nil {
			select {
			case e.walBudgetKick <- struct{}{}:
			default:
			}
			return
		}
		e.KickWALBudgetFlush()
	}

	for off := 0; off < len(ids); off += walBudgetSliceRuns {
		if e.isClosing() {
			return totalFlushed, ErrEngineClosed
		}
		if e.persistencePaused() || (incremental && (e.walFlushFenced() || e.maintStopSignaled() || e.UnhealthyError() != nil)) {
			break
		}
		if timeBudget > 0 && off > 0 && (timeBudgetExceeded || e.clock.MonoNow()-startMono >= timeBudget) {
			rekickRemaining()
			break
		}

		end := min(off+walBudgetSliceRuns, len(ids))
		e.lifecycleMu.RLock(0)
		if e.isClosing() {
			e.lifecycleMu.RUnlock(0)
			return totalFlushed, ErrEngineClosed
		}
		if e.cold == nil || e.persistencePaused() || (incremental && e.walFlushFenced()) {
			e.lifecycleMu.RUnlock(0)
			break
		}
		sliceFlushed, _, err := e.flushRunsBatchWithStop(ids[off:end], false, 0, false, chunkStopFn, counter)
		e.lifecycleMu.RUnlock(0)
		totalFlushed += sliceFlushed
		if err != nil {
			return totalFlushed, err
		}
		if err := ctx.Err(); err != nil {
			return totalFlushed, err
		}

		if incremental && sliceFlushed > 0 {
			e.advanceWALCheckpointAfterFlush()
			// Stop early if concurrent WAL reclamation already brought disk
			// usage back within the current budget.
			if curBudget := e.walCheckpointBudget.Load(); curBudget <= 0 || e.walRetainedBytes(e.rt.WALStats()) <= curBudget {
				break
			}
		}
		if timeBudgetExceeded && (end < len(ids) || sliceFlushed < end-off) {
			rekickRemaining()
			break
		}
	}
	return totalFlushed, nil
}

// maybeSealIdleColdBlock seals the active cold write-block if it has remained
// open for at least flushAgeSec so sparse/idle blocks become eligible for
// defragmentation and reclamation.
func (e *Engine) maybeSealIdleColdBlock() error {
	if e.cold == nil || e.persistencePaused() {
		return nil
	}
	activeID := e.cold.ActiveBlockID()
	if activeID == 0 {
		e.coldActiveMu.Lock()
		e.coldActiveBlockID = 0
		e.coldActiveFirstSeenSec = 0
		e.coldActiveMu.Unlock()
		return nil
	}
	nowSec := e.nowSec()
	shouldSeal := false
	e.coldActiveMu.Lock()
	if e.coldActiveBlockID != activeID {
		e.coldActiveBlockID = activeID
		e.coldActiveFirstSeenSec = nowSec
	} else if nowSec >= e.coldActiveFirstSeenSec && nowSec-e.coldActiveFirstSeenSec >= e.flushAgeSec {
		shouldSeal = true
	}
	e.coldActiveMu.Unlock()
	if !shouldSeal {
		return nil
	}
	if err := e.SealActiveColdBlock(); err != nil {
		return err
	}
	e.coldActiveMu.Lock()
	if e.coldActiveBlockID == activeID {
		e.coldActiveBlockID = 0
		e.coldActiveFirstSeenSec = 0
	}
	e.coldActiveMu.Unlock()
	return nil
}

// FlushTombstones persists all buffered cold-delete tombstones to the cold
// store with Fdatasync and releases their WAL checkpoint pins.
func (e *Engine) FlushTombstones() error {
	return e.flushTombstonesContext(e.closeCtx)
}

func (e *Engine) flushTombstonesContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if e.isClosing() {
		return ErrEngineClosed
	}
	e.drainCommittedOverlayBestEffort(ctx)
	if err := e.UnhealthyError(); err != nil {
		return err
	}
	if e.rt != nil && !e.persistencePaused() && e.replayActive.Load() == 0 && e.rt.AppliedLSN() < e.rt.CommittedLSN() {
		if err := e.rt.DrainApply(ctx); err != nil && !errors.Is(err, shard.ErrFenced) {
			if e.isClosing() {
				return ErrEngineClosed
			}
			return mapRunShardErr(err)
		}
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.isClosing() {
		return ErrEngineClosed
	}
	if err := e.UnhealthyError(); err != nil {
		return err
	}
	if e.persistencePaused() {
		return nil
	}
	err := e.flushColdTombstonesUnlocked(true)
	if err != nil {
		e.recordEngineOpError(err)
	}
	return err
}

// flushColdTombstonesUnlocked writes the queued cold tombstones whose WAL
// record is durable.  with flushWAL it first makes every staged WAL record
// durable, so it writes every queued tombstone.
func (e *Engine) flushColdTombstonesUnlocked(flushWAL bool) error {
	if e.cold == nil {
		return nil
	}
	if err := e.queueUnqueuedColdDeletesLocked(); err != nil {
		return err
	}
	var (
		durableLSN uint64
		hasWAL     bool
	)
	if e.hasWAL() {
		if flushWAL {
			if err := e.rt.FlushWAL(); err != nil {
				return err
			}
		}
		durableLSN = e.coldTombstoneEligibleLSN()
		hasWAL = true
	}
	// Snapshot cold-delete pins whose tombstones have ALREADY been queued into
	// e.cold via DeleteRunWithLSN AND whose WAL record is durable (<= durableLSN)
	// before calling FlushTombstonesUpTo(durableLSN). Concurrent Delete/Migrate
	// operations with T_wal > 0 that stage LSN > durableLSN remain buffered in
	// e.cold and keep their WAL pins intact.
	var queuedSnap []cold.TombstoneEntry
	e.tombMu.Lock()
	for runID, dels := range e.unpersistedColdDeletes {
		for _, del := range dels {
			if del.queued && (!hasWAL || del.lsn <= durableLSN) {
				queuedSnap = append(queuedSnap, cold.TombstoneEntry{
					RunID:      runID,
					Generation: del.gen,
					WALlsn:     del.lsn,
				})
			}
		}
	}
	e.tombMu.Unlock()

	if hasWAL && e.isCommitTracking() && durableLSN > 0 && (len(queuedSnap) > 0 || e.cold.PendingTombstones() > 0) {
		if err := e.persistCommitPointForExternalWrite(durableLSN); err != nil {
			return err
		}
	}

	var (
		flushed []cold.TombstoneEntry
		err     error
	)
	if hasWAL {
		flushed, err = e.cold.FlushTombstonesUpTo(durableLSN)
	} else {
		flushed, err = e.cold.FlushTombstones()
	}
	var maxTombLSN uint64
	if len(flushed) > 0 {
		maxTombLSN = max(maxTombLSN, e.clearFlushedColdDeletes(flushed))
	}
	if err == nil && len(queuedSnap) > 0 {
		maxTombLSN = max(maxTombLSN, e.clearFlushedColdDeletes(queuedSnap))
	}
	if maxTombLSN > 0 {
		advanceAtomicMax(&e.coldMaxFlushedLSN, maxTombLSN)
	}
	return err
}

// SealActiveColdBlock seals the active standard cold write-block so it becomes
// eligible for defragmentation when sparse.
func (e *Engine) SealActiveColdBlock() error {
	if err := e.UnhealthyError(); err != nil {
		return err
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.UnhealthyError(); err != nil {
		return err
	}
	if e.cold == nil {
		return ErrColdNotConfigured
	}
	if e.persistencePaused() {
		return nil
	}
	if err := e.flushColdTombstonesUnlocked(true); err != nil {
		e.recordEngineOpError(err)
		return err
	}
	var err error
	if e.hasWAL() {
		err = e.cold.SealActiveBlockUpTo(e.coldTombstoneDurableLSN())
	} else {
		err = e.cold.SealActiveBlock()
	}
	if err != nil {
		e.recordEngineOpError(err)
	}
	return err
}

// tombFlushLoop writes queued cold tombstones in the background, so Delete and
// Migrate never wait for a cold Fdatasync.  it runs a pass when one of them
// fills a tombstone page, and at least every coldTombFlushInterval.
func (e *Engine) tombFlushLoop() {
	defer e.maintWG.Done()
	kick := e.kickTombFlusher
	for {
		timer := e.clock.AfterFunc(coldTombFlushInterval, kick)
		select {
		case <-e.maintStop:
			timer.Stop()
			return
		case <-e.tombKick:
		}
		timer.Stop()
		e.tombFlushPass()
	}
}

// tombFlushPass writes the queued tombstones whose WAL record is durable and
// recycles the Jumbo blocks they free.  at coldTombHardCap it first flushes
// the WAL, because a Delete that waits at the cap waits for this pass.
func (e *Engine) tombFlushPass() {
	e.tombPassMu.Lock()
	done := e.tombPassDone
	e.tombPassDone = make(chan struct{})
	e.tombPassMu.Unlock()

	doneClosed := false
	releaseWaiters := func() {
		if !doneClosed {
			doneClosed = true
			close(done)
		}
	}
	defer releaseWaiters()

	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.isClosing() || e.persistencePaused() || e.isFenced() || e.cold == nil || e.cold.Halted() || e.UnhealthyError() != nil {
		return
	}
	err := e.flushColdTombstonesUnlocked(e.cold.PendingTombstones() >= coldTombHardCap)
	// Release foreground DeleteRecord / Migrate waiters as soon as tombstones
	// are flushed and PendingTombstones drops below coldTombHardCap, BEFORE
	// RecycleFreedBlocks performs potentially slow per-Jumbo-block Pwrite +
	// Fdatasync + Truncate I/O.
	releaseWaiters()
	if err == nil {
		if e.cold.PendingTombstones() >= coldTombHardCap {
			// Another foreground delete burst already re-filled the cap; re-kick
			// immediately so tombstones flush before slow Jumbo block recycling.
			e.kickTombFlusher()
		} else {
			_, err = e.cold.RecycleFreedBlocks()
		}
	}
	e.reportMaintErr(MaintStageFlushTombstones, err)
}

func (e *Engine) recycleFreedColdBlocks() error {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.persistencePaused() || e.isFenced() || e.cold == nil || e.cold.Halted() || e.UnhealthyError() != nil {
		return nil
	}
	_, err := e.cold.RecycleFreedBlocks()
	if err != nil {
		e.recordEngineOpError(err)
	}
	return err
}

func (e *Engine) kickTombFlusher() {
	select {
	case e.tombKick <- struct{}{}:
	default:
	}
}

// queuedColdTombstone runs after Delete or Migrate queues a cold tombstone.  it
// wakes the flusher when the tombstone fills a page.  it reports whether the
// caller must call waitTombFlushPass after it unlocks lifecycleMu.
func (e *Engine) queuedColdTombstone(rc *replayCtx) (bool, error) {
	n := e.cold.PendingTombstones()
	if n < cold.MaxTombstonesPerPage {
		return false, nil
	}
	if rc != nil && rc.skipTombFlush {
		if e.isCommitTracking() && rc.lsn > e.CommittedLSN() {
			return false, nil
		}
		// the flusher starts after WAL replay.  replay locks the WAL, and the
		// records it replays are durable, so the WAL is not flushed here.
		return false, e.flushColdTombstonesUnlocked(false)
	}
	// a kick for every Delete runs a pass for every Delete while the WAL
	// records are not durable.  the timer runs a pass for a missed page.
	if n%cold.MaxTombstonesPerPage == 0 {
		e.kickTombFlusher()
	}
	return n >= coldTombHardCap, nil
}

// waitTombFlushPass waits for a flusher pass that starts after the call, or for
// Close.  the caller does not lock lifecycleMu, because the pass locks it.
func (e *Engine) waitTombFlushPass() {
	e.tombPassMu.Lock()
	done := e.tombPassDone
	e.tombPassMu.Unlock()
	e.kickTombFlusher()
	select {
	case <-done:
	case <-e.maintStop:
	}
}

// DefragStep defragments the sparsest eligible sealed cold block, atomically
// CAS-updating relocated runs' ColdLoc in RunIndex without locking cold.Store
// locks across sprig locks.
func (e *Engine) DefragStep() (cold.DefragResult, error) {
	return e.defragStep(nil)
}

func (e *Engine) defragStep(batch *cold.DefragBatch) (cold.DefragResult, error) {
	if err := e.UnhealthyError(); err != nil {
		return cold.DefragResult{}, err
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return cold.DefragResult{}, ErrEngineClosed
	}
	if err := e.UnhealthyError(); err != nil {
		return cold.DefragResult{}, err
	}
	if e.cold == nil {
		return cold.DefragResult{}, ErrColdNotConfigured
	}
	if e.persistencePaused() || (batch != nil && (e.isFenced() || e.isClosing() || e.isWipingOrInstalling())) {
		return cold.DefragResult{}, nil
	}
	cb := cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, gen uint32, oldLoc cold.ColdLoc) bool {
			hint := uint32(e.index.SprigFor(runID))
			sp, bi, ok := e.index.tryRLockSprig(runID)
			if !ok {
				return false
			}
			slot, ent, found := sp.findLocked(bi, runID)
			// Match on exact ColdLoc (which embeds BlockID, PageOff, PageCnt,
			// IsManifest, and BlockGen) rather than Generation, because a woken
			// TierColdWithHotDelta run bumps Generation on DRAM mutations while
			// still relying on oldLoc as its immutable cold base. Also treat an
			// in-flight TierFlushing entry with matching Generation as live so
			// DefragStep cannot drop and recycle a newly written cold block in
			// the window between WriteRun/WriteRunsBatch returning and RunIndex
			// committing ColdLoc.
			var live bool
			var delLSN uint64
			if found {
				curLoc := e.slotColdLocLocked(ent, hint)
				curVer := e.slotColdBlockVerLocked(sp, slot, ent, hint)
				live = ent.IsLive() && (curLoc == oldLoc || (ent.TierState() == TierFlushing && (curVer == gen || ent.Generation == gen)))
				if !live && ent.TierState() == TierTombstone && ent.ColdTombState() == coldTombPending {
					delLSN = sp.tombMetaLocked(slot).DeleteLSN
				}
			}
			sp.mu.RUnlock()
			if live {
				return true
			}
			// a crash rolls back a Delete or Migrate whose WAL record is not
			// durable, and the run then needs its cold records again.
			delLSN = max(delLSN, e.maxUnpersistedColdDeleteLSN(runID))
			return e.hasWAL() && delLSN > e.coldTombstoneDurableLSN()
		},
		LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
			hint := uint32(e.index.SprigFor(runID))
			sp, bi, ok := e.index.tryRLockSprig(runID)
			if !ok {
				return 0, 0, false
			}
			slot, ent, found := sp.findLocked(bi, runID)
			if !found || !ent.IsLive() {
				sp.mu.RUnlock()
				return 0, 0, false
			}
			loc := e.slotColdLocLocked(ent, hint)
			if loc == 0 {
				sp.mu.RUnlock()
				return 0, 0, false
			}
			ver := e.slotColdBlockVerLocked(sp, slot, ent, hint)
			if ver == 0 {
				ver = ent.Generation
			}
			sp.mu.RUnlock()
			return loc, ver, true
		},
		Relocate: func(runID ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
			hint := uint32(e.index.SprigFor(runID))
			sp, bi, ok := e.index.tryLockSprig(runID)
			if !ok {
				return false
			}
			_, ent, found := sp.findLocked(bi, runID)
			// Never mutate ColdLoc while FlushRun is in-flight (TierFlushing).
			if !found || !ent.IsLive() || ent.TierState() == TierFlushing || e.slotColdLocLocked(ent, hint) != oldLoc {
				sp.mu.Unlock()
				return false
			}
			e.setSlotColdLocLocked(ent, newLoc, hint)
			sp.mu.Unlock()
			return true
		},
		IsTombstoneNeeded: func(runID ulid.ULID, gen uint32) bool {
			// Authoritative check: never drop a tombstone while ANY non-recycled
			// block on disk still contains ANY generation of runID (covers normal
			// deletes, Defrag-vs-Delete races, partial defrag aborts, and
			// superseded generations surviving restarts).
			if e.cold.HasOnDiskBlocks(runID) {
				return true
			}

			sp, bi, ok := e.index.tryRLockSprig(runID)
			if !ok {
				return true
			}
			slot, ent, found := sp.findLocked(bi, runID)
			needed := found && ent.TierState() == TierTombstone &&
				max(ent.Generation, sp.tombMetaLocked(slot).ColdBlockVer) >= gen &&
				ent.ColdTombState() == coldTombPending
			sp.mu.RUnlock()
			return needed
		},
	}
	res, err := e.cold.DefragNext(cb, batch)
	if err != nil {
		e.recordEngineOpError(err)
	}
	return res, err
}

// ColdStats returns a point-in-time snapshot of cold store block conservation
// and I/O counters (zero value if no cold store is configured).
func (e *Engine) ColdStats() cold.StoreStats {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.cold == nil {
		return cold.StoreStats{}
	}
	return e.cold.Stats()
}

// DrainColdOpDurations atomically drains cold-tier duration histogram buckets
// accumulated since the previous call (zero value if no cold store is configured).
func (e *Engine) DrainColdOpDurations() cold.OpDurationBuckets {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.cold == nil {
		return cold.OpDurationBuckets{}
	}
	return e.cold.DrainOpDurations()
}

// --- Per-Block Safe Tombstone GC ---

type unpersistedColdDelete struct {
	lsn      uint64
	gen      uint32
	loc      cold.ColdLoc
	queued   bool
	queueing bool
}

// queueUnqueuedColdDeletesLocked registers any committed unpersisted cold
// deletes whose cold.DeleteRunWithLSN call was skipped during replay or failed
// transiently. Caller holds lifecycleMu.
func (e *Engine) queueUnqueuedColdDeletesLocked() error {
	if e.cold == nil {
		return nil
	}
	type readyDelete struct {
		runID ulid.ULID
		del   unpersistedColdDelete
	}
	var ready []readyDelete
	e.tombMu.Lock()
	for runID, dels := range e.unpersistedColdDeletes {
		for i := range dels {
			if !dels[i].queued && !dels[i].queueing && !dels[i].loc.IsZero() {
				dels[i].queueing = true
				ready = append(ready, readyDelete{runID: runID, del: dels[i]})
			}
		}
	}
	if len(ready) > 0 {
		e.inFlightColdDeletes.Add(1)
	}
	e.tombMu.Unlock()
	if len(ready) == 0 {
		return nil
	}
	completed := 0
	defer func() {
		if completed < len(ready) {
			e.tombMu.Lock()
			for _, r := range ready[completed:] {
				dels := e.unpersistedColdDeletes[r.runID]
				for i := range dels {
					if dels[i].gen == r.del.gen && dels[i].lsn == r.del.lsn {
						dels[i].queueing = false
					}
				}
			}
			e.tombMu.Unlock()
		}
		e.inFlightColdDeletes.Add(-1)
		e.notifyColdDeleteDone()
	}()

	for _, r := range ready {
		_, flushed, err := e.cold.DeleteRunWithLSN(r.runID, r.del.gen, r.del.loc, r.del.lsn)
		if len(flushed) > 0 {
			if maxTombLSN := e.clearFlushedColdDeletes(flushed); maxTombLSN > 0 {
				advanceAtomicMax(&e.coldMaxFlushedLSN, maxTombLSN)
			}
		}
		if err != nil {
			return err
		}
		e.markQueuedColdDelete(r.runID, r.del.gen)
		completed++
		if sp, bi, ok := e.index.tryLockSprig(r.runID); ok {
			if slot, ent, found := sp.findLocked(bi, r.runID); found && ent.TierState() == TierTombstone {
				tm := sp.tombMetaLocked(slot)
				if tm.DeleteLSN == r.del.lsn || max(ent.Generation, tm.ColdBlockVer) == r.del.gen {
					ent.SetColdTombState(coldTombRecorded)
				}
			}
			sp.mu.Unlock()
		}
	}
	return nil
}

type runIdemInfo struct {
	localKeys       []record.Key128
	globalKey       *record.GlobalKeyRef
	prevKeys        []prevKeyPair
	idemExpiresAtMS int64
	isMigrated      bool
}

func (e *Engine) hasUnpersistedColdDeletes() bool {
	e.tombMu.Lock()
	n := len(e.unpersistedColdDeletes)
	e.tombMu.Unlock()
	return n > 0
}

// unpersistedColdDeleteLSN returns the earliest WAL LSN of a Delete or Migrate
// whose cold tombstone for runID is not durable yet, or 0 if there is none.
func (e *Engine) unpersistedColdDeleteLSN(runID ulid.ULID) uint64 {
	e.tombMu.Lock()
	var minLSN uint64
	for _, del := range e.unpersistedColdDeletes[runID] {
		if del.lsn > 0 && (minLSN == 0 || del.lsn < minLSN) {
			minLSN = del.lsn
		}
	}
	e.tombMu.Unlock()
	return minLSN
}

// maxUnpersistedColdDeleteLSN returns the highest WAL LSN among unpersisted
// cold deletes for runID, or 0 if there is none.
func (e *Engine) maxUnpersistedColdDeleteLSN(runID ulid.ULID) uint64 {
	e.tombMu.Lock()
	var maxLSN uint64
	for _, del := range e.unpersistedColdDeletes[runID] {
		if del.lsn > maxLSN {
			maxLSN = del.lsn
		}
	}
	e.tombMu.Unlock()
	return maxLSN
}

// maxUnpersistedColdDeleteVer returns the highest cold tombstone version among
// unpersisted (including awaiting-commit) cold deletes for runID.
func (e *Engine) maxUnpersistedColdDeleteVer(runID ulid.ULID) uint32 {
	e.tombMu.Lock()
	var maxVer uint32
	for _, del := range e.unpersistedColdDeletes[runID] {
		if del.gen > maxVer {
			maxVer = del.gen
		}
	}
	e.tombMu.Unlock()
	return maxVer
}

// nextColdWriteVer returns a node-local cold record version strictly greater
// than minVer, any on-disk/pending cold tombstone for runID, and any
// unpersisted cold delete for runID, while preserving logicalVer whenever it
// already dominates that floor. Safe to call under sp.mu (canonical order
// sp.mu -> cold.mu and sp.mu -> tombMu).
func (e *Engine) nextColdWriteVer(runID ulid.ULID, minVer uint32, logicalVer uint32) uint32 {
	floor := minVer
	if e.cold != nil {
		if tv := e.cold.MaxTombstoneGen(runID); tv > floor {
			floor = tv
		}
	}
	if uv := e.maxUnpersistedColdDeleteVer(runID); uv > floor {
		floor = uv
	}
	if logicalVer > floor && logicalVer > 0 {
		return logicalVer
	}
	ver := floor + 1
	if ver == 0 {
		ver = 1
	}
	return ver
}

// recordUnpersistedColdDelete pins WAL reclamation back to lsn until a cold
// tombstone for (runID, >=gen) is durably flushed.  Safe to call while using
// sp.mu (canonical lock order sp.mu -> tombMu).
func (e *Engine) recordUnpersistedColdDelete(runID ulid.ULID, lsn uint64, gen uint32) {
	e.recordUnpersistedColdDeleteLoc(runID, lsn, gen, 0)
}

func (e *Engine) recordUnpersistedColdDeleteLoc(runID ulid.ULID, lsn uint64, gen uint32, loc cold.ColdLoc) {
	e.recordUnpersistedColdDeleteLocQueueing(runID, lsn, gen, loc, false)
}

func (e *Engine) recordUnpersistedColdDeleteLocQueueing(runID ulid.ULID, lsn uint64, gen uint32, loc cold.ColdLoc, queueing bool) {
	if lsn == 0 {
		return
	}
	e.tombMu.Lock()
	if e.unpersistedColdDeletes == nil {
		e.unpersistedColdDeletes = make(map[ulid.ULID][]unpersistedColdDelete)
	}
	dels := e.unpersistedColdDeletes[runID]
	for i := range dels {
		if dels[i].gen == gen && dels[i].lsn == lsn {
			if !loc.IsZero() && dels[i].loc.IsZero() {
				dels[i].loc = loc
			}
			if queueing && !dels[i].queued {
				dels[i].queueing = true
			}
			e.tombMu.Unlock()
			return
		}
	}
	e.unpersistedColdDeletes[runID] = append(dels, unpersistedColdDelete{lsn: lsn, gen: gen, loc: loc, queueing: queueing})
	e.tombMu.Unlock()
}

// clearQueueingColdDelete releases an exclusive queueing claim on (runID, gen)
// when an in-flight DeleteRunWithLSN call fails or is bypassed, allowing
// queueUnqueuedColdDeletesLocked to retry it later.
func (e *Engine) clearQueueingColdDelete(runID ulid.ULID, gen uint32) {
	e.tombMu.Lock()
	dels := e.unpersistedColdDeletes[runID]
	for i := range dels {
		if dels[i].gen == gen {
			dels[i].queueing = false
		}
	}
	e.tombMu.Unlock()
}

// markQueuedColdDelete records that (runID, gen) has been accepted by
// e.cold.DeleteRun so any subsequent successful FlushTombstones guarantees
// durability even if SealActiveBlock flushed pendingTombstones directly.
func (e *Engine) markQueuedColdDelete(runID ulid.ULID, gen uint32) {
	e.tombMu.Lock()
	dels := e.unpersistedColdDeletes[runID]
	for i := range dels {
		if dels[i].gen == gen {
			dels[i].queued = true
			dels[i].queueing = false
		}
	}
	e.tombMu.Unlock()
}

// clearFlushedColdDeletes removes only the exact unpersisted cold-delete pins
// whose generation has been durably persisted in flushed and returns the
// highest backing WAL LSN among the flushed entries.
func (e *Engine) clearFlushedColdDeletes(flushed []cold.TombstoneEntry) uint64 {
	if len(flushed) == 0 {
		return 0
	}
	var maxLSN uint64
	e.tombMu.Lock()
	for _, te := range flushed {
		if te.WALlsn > maxLSN {
			maxLSN = te.WALlsn
		}
		dels := e.unpersistedColdDeletes[te.RunID]
		if len(dels) == 0 {
			continue
		}
		kept := dels[:0]
		for _, del := range dels {
			if del.gen <= te.Generation {
				if del.lsn > maxLSN {
					maxLSN = del.lsn
				}
				continue
			}
			kept = append(kept, del)
		}
		if len(kept) == 0 {
			delete(e.unpersistedColdDeletes, te.RunID)
		} else {
			e.unpersistedColdDeletes[te.RunID] = kept
		}
	}
	e.tombMu.Unlock()
	return maxLSN
}

// clearUnpersistedColdDelete removes an unpersisted cold-delete pin when
// cold.DeleteRun fails without queueing a tombstone, preventing a leaked pin
// from permanently blocking WAL reclamation.  a pin below lsn belongs to an
// earlier Delete or Migrate of the run, and it stays.
func (e *Engine) clearUnpersistedColdDelete(runID ulid.ULID, gen uint32, lsn uint64) {
	e.tombMu.Lock()
	dels := e.unpersistedColdDeletes[runID]
	if len(dels) > 0 {
		kept := dels[:0]
		for _, del := range dels {
			if !del.queued && del.gen == gen && del.lsn == lsn {
				continue
			}
			kept = append(kept, del)
		}
		if len(kept) == 0 {
			delete(e.unpersistedColdDeletes, runID)
		} else {
			e.unpersistedColdDeletes[runID] = kept
		}
	}
	e.tombMu.Unlock()
}

// canReclaimTombstone reports whether a tombstoned RunIndex slot may be
// reclaimed. cold.Store owns HasOnDiskBlocks(runID) and MaxTombstoneGen(runID),
// so RunIndex slots are safe to recycle once their tombstone TTL expires and
// any cold-delete tombstone is persisted.
// tombstone slots never need to stay pinned by WAL retention or cold blocks;
// only an explicit user hook or an in-flight Delete (coldTombPending) pins a
// RunIndex tombstone slot.
//
// Called while sp.mu.Lock() is held.
func (e *Engine) canReclaimTombstone(slotIdx uint32, ent *RunIndexEntry) bool {
	if e.userCanReclaimTomb != nil && !e.userCanReclaimTomb(slotIdx, ent) {
		return false
	}

	if ent.ColdTombState() == coldTombPending {
		return false
	}

	var tm tombSlotMeta
	if spPtr := e.index.sprigs.Load(); spPtr != nil {
		sprigs := *spPtr
		si := e.index.SprigFor(ent.RunID)
		tm = sprigs[si].tombMetaLocked(slotIdx)
	}

	// until the Delete commits, this tombstone keeps the WAL from the run's
	// FirstUnflushedLSN in checkpointLSNUnlocked.
	if tm.FirstUnflushedLSN > 0 && tm.DeleteLSN > e.CommittedLSN() {
		return false
	}

	return true
}

// --- Cold Wakeup (TierCold -> TierColdWithHotDelta) ---

func (e *Engine) materializeColdDeltaHeadLocked(cm *decodedColdMeta, deferBytes []byte, coldLoc cold.ColdLoc, coldBlockVer uint32, hint uint32, force bool) (SlabHandle, []byte, error) {
	headH, headChunk, err := allocClassHint(e.alloc, 0, hint, force)
	if err != nil {
		return InvalidHandle, nil, err
	}

	hdr := hotRunHeader{
		Flags:         (cm.HdrFlags &^ (hdrFlagColdDelta | hdrFlagColdHasStepInputs)) | hdrFlagColdDelta,
		UserFlags:     cm.UserFlags,
		RunID:         cm.RunID,
		AuxVersion:    cm.AuxVersion,
		MetadataSize:  cm.MetadataSize,
		StartedAtMS:   cm.StartedAtMS,
		EventSize:     cm.EventSize,
		StateSize:     cm.StateSize,
		StepCount:     cm.StepCount,
		DeferAggBytes: cm.DeferAggBytes,
		DeferCount:    cm.DeferCount,
		PendingCount:  cm.PendingCount,
		ColdLoc:         uint64(coldLoc),
		LastMutLSN:      cm.FlushedLSN,
		LastMutSeq:      uint64(cm.FlushedSeq),
		LastTouchSec:    cm.LastTouchSec,
		ColdBlockVer:    coldBlockVer,
		QueueRoutingKey: cm.QueueRoutingKey,
	}
	if cm.QueueRoutingKey != [16]byte{} {
		hdr.Flags |= hdrFlagHasQueueRoute
	}
	if cm.ColdFlags&coldMetaFlagHasStepInputs != 0 {
		hdr.Flags |= hdrFlagColdHasStepInputs
	}

	abort := func(err error) (SlabHandle, []byte, error) {
		hdr.encode(headChunk)
		freeRunChunks(e.alloc, headH, hint)
		return InvalidHandle, nil, err
	}

	inlineOff := hotRunHeaderSize
	if len(cm.MetaAux) > 0 {
		if len(cm.MetaAux) <= headChunkInlineCap {
			copy(headChunk[inlineOff:inlineOff+len(cm.MetaAux)], cm.MetaAux)
			hdr.InlineMetaAuxLen = uint16(len(cm.MetaAux))
		} else {
			mh, err := writeBlobChain(e.alloc, cm.MetaAux, hint, force)
			if err != nil {
				return abort(err)
			}
			hdr.MetaAuxHandle = mh
		}
	}

	if len(cm.Pending) > 0 {
		if avail := len(headChunk) - hdr.inlineStepsEnd(); len(cm.Pending) <= avail {
			copy(headChunk[len(headChunk)-len(cm.Pending):], cm.Pending)
			hdr.InlinePendingLen = uint16(len(cm.Pending))
		} else {
			ph, err := writeBlobChain(e.alloc, cm.Pending, hint, force)
			if err != nil {
				return abort(err)
			}
			hdr.PendingHandle = ph
		}
	}

	if len(cm.Inbox) > 0 {
		ih, err := writeBlobChain(e.alloc, cm.Inbox, hint, force)
		if err != nil {
			return abort(err)
		}
		hdr.InboxHandle = ih
	}

	if len(deferBytes) > 0 {
		coldSubs, err := decodeColdSubRecords(deferBytes)
		if err != nil {
			return abort(err)
		}
		if len(coldSubs) > 0 {
			stored := make([]storedSubRecord, 0, len(coldSubs))
			var agg uint64
			for _, cs := range coldSubs {
				var pH SlabHandle
				if len(cs.Payload) > 0 {
					pH, err = writeBlobChain(e.alloc, cs.Payload, hint, force)
					if err != nil {
						for _, prev := range stored {
							freeChunkChain(e.alloc, prev.PayloadHandle, hint)
						}
						return abort(err)
					}
					agg += uint64(len(cs.Payload))
				}
				stored = append(stored, storedSubRecord{
					Label:         cs.Label,
					Key:           cs.Key,
					Status:        cs.Status,
					PayloadLen:    uint32(len(cs.Payload)),
					PayloadHandle: pH,
					HasMeta:       cs.HasMeta,
					Meta:          cs.Meta,
				})
			}
			encSubs, err := encodeStoredSubRecords(stored)
			if err != nil {
				for _, prev := range stored {
					freeChunkChain(e.alloc, prev.PayloadHandle, hint)
				}
				return abort(err)
			}
			dh, err := writeBlobChain(e.alloc, encSubs, hint, force)
			if err != nil {
				for _, prev := range stored {
					freeChunkChain(e.alloc, prev.PayloadHandle, hint)
				}
				return abort(err)
			}
			hdr.DefersHandle = dh
			hdr.DeferCount = uint16(len(stored))
			hdr.DeferAggBytes = uint32(agg)
		}
	}

	hdr.encode(headChunk)
	return headH, headChunk, nil
}

// lockForMutation acquires sp.mu.Lock() for runID and guarantees that any live
// run is resident in DRAM (TierHot or TierColdWithHotDelta):
//   - TierHot: immediate zero-overhead fast path.
//   - TierFlushing: releases sp.mu, waits on flushCond, retries.
//   - TierCold: releases sp.mu, reads MetaBytes (+ DeferBytes if DeferCount > 0)
//     from cold without copying Events/StepInputs/Steps, re-locks sp.mu, and
//     attaches a compact DRAM delta HeadChunk (TierCold -> TierColdWithHotDelta).
//
// If the run is missing or tombstoned, returns foundLive=false with sp.mu UNLOCKED.
func (e *Engine) lockForMutation(ctx context.Context, rc *replayCtx, runID ulid.ULID, hint uint32) (
	sp *indexSprig,
	slot uint32,
	ent *RunIndexEntry,
	headH SlabHandle,
	headChunk []byte,
	coldLoc cold.ColdLoc,
	foundLive bool,
	err error,
) {
	for {
		var bi uint32
		var ok bool
		sp, bi, ok = e.index.tryLockSprig(runID)
		if !ok {
			return nil, NilSlot, nil, InvalidHandle, nil, 0, false, ErrEngineClosed
		}
		var found bool
		slot, ent, found = sp.findLocked(bi, runID)
		if !found || !ent.IsLive() {
			if rc != nil {
				sp.unlinkOverlayLocked(rc.unlinkOverlay)
			}
			sp.mu.Unlock()
			return nil, NilSlot, nil, InvalidHandle, nil, 0, false, nil
		}

		switch ent.TierState() {
		case TierHot:
			headH, headChunk, err = e.hotHeadLocked(ent, hint)
			if err != nil {
				sp.mu.Unlock()
				return nil, NilSlot, nil, InvalidHandle, nil, 0, false, err
			}
			return sp, slot, ent, headH, headChunk, 0, true, nil

		case TierColdWithHotDelta:
			headH, headChunk, err = e.hotHeadLocked(ent, hint)
			if err != nil {
				sp.mu.Unlock()
				return nil, NilSlot, nil, InvalidHandle, nil, 0, false, err
			}
			return sp, slot, ent, headH, headChunk, e.slotColdLocLocked(ent, hint), true, nil

		case TierFlushing:
			epoch := e.flushEpoch.Load()
			sp.mu.Unlock()
			e.waitFlushEpoch(epoch)
			continue

		case TierCold:
			loc := cold.ColdLoc(ent.ColdLoc())
			gen := ent.Generation
			sp.mu.Unlock()

			if e.cold == nil {
				return nil, NilSlot, nil, InvalidHandle, nil, 0, false, ErrColdNotConfigured
			}
			rawMeta, rErr := e.coldReadMetadata(loc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return nil, NilSlot, nil, InvalidHandle, nil, 0, false, rErr
			}
			cm, dErr := decodeColdMetaBytes(rawMeta.MetaBytes)
			if dErr != nil {
				return nil, NilSlot, nil, InvalidHandle, nil, 0, false, dErr
			}
			var deferBytes []byte
			if cm.DeferCount > 0 {
				deferBytes, rErr = e.coldReadDefers(loc)
				if rErr != nil {
					if errors.Is(rErr, cold.ErrInvalidColdLoc) {
						if rErr = e.coldLocRetryErr(); rErr == nil {
							continue
						}
					}
					return nil, NilSlot, nil, InvalidHandle, nil, 0, false, rErr
				}
			}

			// Re-lock and install DRAM delta HeadChunk if still unchanged in TierCold.
			sp, bi, ok = e.index.tryLockSprig(runID)
			if !ok {
				return nil, NilSlot, nil, InvalidHandle, nil, 0, false, ErrEngineClosed
			}
			slot, ent, found = sp.findLocked(bi, runID)
			if !found || !ent.IsLive() {
				// a Delete can write its tombstone during the cold read.  the
				// check at the top of the loop waits until that Delete commits.
				sp.mu.Unlock()
				continue
			}
			if ent.TierState() == TierCold && ent.ColdLoc() == uint64(loc) && ent.Generation == gen {
				oldColdVer := sp.coldVerOverrideLocked(slot, ent)
				if oldColdVer == 0 {
					oldColdVer = gen
				}
				headH, headChunk, err = e.materializeColdDeltaHeadLocked(cm, deferBytes, loc, oldColdVer, hint, rc != nil)
				if err != nil {
					sp.mu.Unlock()
					return nil, NilSlot, nil, InvalidHandle, nil, 0, false, err
				}
				sp.clearColdVerOverrideLocked(slot, ent)
				ent.SetHotHandle(uint64(headH))
				ent.SetTierState(TierColdWithHotDelta)
				sp.markHotLocked(slot)
				return sp, slot, ent, headH, headChunk, loc, true, nil
			}
			sp.mu.Unlock()
			continue

		default:
			sp.mu.Unlock()
			return nil, NilSlot, nil, InvalidHandle, nil, 0, false, ErrInvalidHandle
		}
	}
}

// --- Cold & Merged Read Helpers ---

func (e *Engine) loadColdStepInputs(loc cold.ColdLoc) (map[string][]byte, error) {
	if e.cold == nil {
		return nil, ErrColdNotConfigured
	}
	rawMeta, err := e.coldReadMetadata(loc)
	if err != nil {
		return nil, err
	}
	cm, err := decodeColdMetaBytes(rawMeta.MetaBytes)
	if err != nil {
		return nil, err
	}
	if cm.ColdFlags&coldMetaFlagHasStepInputs == 0 {
		return map[string][]byte{}, nil
	}
	rawStepIn, err := e.coldReadStepInputs(loc)
	if err != nil {
		return nil, err
	}
	if len(rawStepIn) == 0 {
		return map[string][]byte{}, nil
	}
	return decodeStepInputs(rawStepIn)
}

func (e *Engine) loadColdStepInputLen(loc cold.ColdLoc, stepID string) (int, bool, error) {
	inputs, err := e.loadColdStepInputs(loc)
	if err != nil {
		return 0, false, err
	}
	raw, ok := inputs[stepID]
	if !ok {
		return 0, false, nil
	}
	return len(raw), true, nil
}

func mergeColdRunStepsInto(run *cold.ColdRunData, dst map[string][]byte) error {
	if len(run.StepInBytes) > 0 {
		inputs, err := decodeStepInputs(run.StepInBytes)
		if err != nil {
			return err
		}
		for k, rawIn := range inputs {
			inBytes := rawIn
			if len(inBytes) == 0 {
				inBytes = []byte("null")
			}
			wrapped := make([]byte, 0, len(inBytes)+10)
			wrapped = append(wrapped, `{"input":`...)
			wrapped = append(wrapped, inBytes...)
			wrapped = append(wrapped, '}')
			dst[k] = wrapped
		}
	}
	for _, st := range run.Steps {
		cp := make([]byte, len(st.Data))
		copy(cp, st.Data)
		dst[st.ID] = cp
	}
	return nil
}

func (e *Engine) loadColdStepsWithIDs(loc cold.ColdLoc, stepIDs []string) (map[string][]byte, error) {
	if e.cold == nil {
		return nil, ErrColdNotConfigured
	}
	out := make(map[string][]byte)
	if len(stepIDs) == 0 {
		return out, nil
	}
	steps, err := e.coldReadStepsWithIDs(loc, stepIDs)
	if err != nil {
		return nil, err
	}
	for _, st := range steps {
		cp := make([]byte, len(st.Data))
		copy(cp, st.Data)
		out[st.ID] = cp
	}
	return out, nil
}

func storedMailboxToWaitSet(ist *storedMailboxState) record.MailboxWaitSet {
	var waits []record.MailboxWait
	if len(ist.Waits) > 0 {
		waits = make([]record.MailboxWait, 0, len(ist.Waits))
		for _, w := range ist.Waits {
			waits = append(waits, cloneMailboxWait(w))
		}
		sort.Slice(waits, func(i, j int) bool { return waits[i].Mailbox < waits[j].Mailbox })
	}

	var closed []string
	if len(ist.Closed) > 0 {
		closed = make([]string, 0, len(ist.Closed))
		for mb := range ist.Closed {
			closed = append(closed, mb)
		}
		sort.Strings(closed)
	}

	var answered []record.MailboxAnswer
	if len(ist.Answered) > 0 {
		answered = make([]record.MailboxAnswer, 0, len(ist.Answered))
		for _, a := range ist.Answered {
			answered = append(answered, a)
		}
		sort.Slice(answered, func(i, j int) bool {
			if answered[i].Mailbox != answered[j].Mailbox {
				return answered[i].Mailbox < answered[j].Mailbox
			}
			return answered[i].WaitID < answered[j].WaitID
		})
	}

	return record.MailboxWaitSet{
		Waits:    waits,
		Closed:   closed,
		Answered: answered,
	}
}

func (e *Engine) extractIdemInfoFromCold(loc cold.ColdLoc) (runIdemInfo, error) {
	if e.cold == nil {
		return runIdemInfo{}, ErrColdNotConfigured
	}
	rawMeta, err := e.coldReadMetadata(loc)
	if err != nil {
		return runIdemInfo{}, err
	}
	cm, err := decodeColdMetaBytes(rawMeta.MetaBytes)
	if err != nil {
		return runIdemInfo{}, err
	}
	auxKeys, err := extractMetaAuxKeys(cm.MetaAux)
	if err != nil {
		return runIdemInfo{}, err
	}
	idemExpMS := cm.IdemExpiresAtMS
	if idemExpMS <= 0 {
		idemExpMS = auxKeys.IdemExpiresAtMS
	}
	return runIdemInfo{
		localKeys:       auxKeys.LocalKeys,
		globalKey:       auxKeys.GlobalKey,
		prevKeys:        auxKeys.PrevKeys,
		idemExpiresAtMS: idemExpMS,
		isMigrated:      cm.HdrFlags&hdrFlagMigrated != 0,
	}, nil
}

// mailboxCutWithColdBase evaluates the mailbox cutoff across both the immutable
// cold base stack (when coldBase != nil) and the DRAM hot delta stack in exact
// stack order using the O(1) ItemTags map persisted in storedMailboxState.
func (e *Engine) mailboxCutWithColdBase(
	headChunk []byte,
	hdr *hotRunHeader,
	coldBase *cold.ColdRunData,
	ist *storedMailboxState,
	mailbox, seen string,
	maxCount *int,
	hint uint32,
) (string, error) {
	if mailbox == "" || len(ist.ItemTags) == 0 {
		return "", nil
	}
	hotStack, err := e.readStackFromHeadLocked(headChunk, hdr, hint)
	if err != nil {
		return "", err
	}
	var fullStack []string
	if coldBase != nil && len(coldBase.StackIDs) > 0 {
		fullStack = make([]string, 0, len(coldBase.StackIDs)+len(hotStack))
		fullStack = append(fullStack, coldBase.StackIDs...)
		fullStack = append(fullStack, hotStack...)
	} else {
		fullStack = hotStack
	}
	if len(fullStack) == 0 {
		return "", nil
	}

	startIdx := 0
	if seen != "" {
		for i := len(fullStack) - 1; i >= 0; i-- {
			if fullStack[i] == seen {
				startIdx = i + 1
				break
			}
		}
	}

	if maxCount == nil {
		for i := len(fullStack) - 1; i >= startIdx; i-- {
			if tag, ok := ist.ItemTags[fullStack[i]]; ok && tag == mailbox {
				return fullStack[i], nil
			}
		}
		return "", nil
	}
	if *maxCount <= 0 {
		return "", nil
	}
	last := ""
	count := 0
	for i := startIdx; i < len(fullStack); i++ {
		if tag, ok := ist.ItemTags[fullStack[i]]; ok && tag == mailbox {
			last = fullStack[i]
			count++
			if count >= *maxCount {
				return last, nil
			}
		}
	}
	return last, nil
}
