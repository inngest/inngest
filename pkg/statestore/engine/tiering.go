package engine

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/oklog/ulid/v2"
)

var (
	// ErrColdNotConfigured is returned when a cold-tier operation (FlushRun,
	// DefragStep) is invoked on an Engine constructed without a cold store.
	ErrColdNotConfigured = errors.New("engine: cold store not configured")
)

const (
	coldMetaVersion uint16 = 1

	// Flags inside decodedColdMeta.ColdFlags.
	coldMetaFlagHasStepInputs    uint16 = 1 << 0
	coldMetaFlagInlineStack      uint16 = 1 << 1
	coldMetaFlagHasIdemExpiresAt uint16 = 1 << 2

	// Maximum encoded StackIDs byte length embedded inside MetaBytes so >99% of
	// runs stay within Page 0 (MetaPages == 1, 1 x 4 KiB Pread for LoadMetadata).
	coldMetaInlineStackMaxBytes = 2048

	// ColdStep.Flags bits.
	coldStepFlagMaybeInbox uint16 = 1 << 0

	// SlotSyncMeta.ColdTargetBlock sentinels for cold-run tombstones.
	coldTombPending  uint64 = 1
	coldTombRecorded uint64 = 2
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
	RunID           ulid.ULID
	FunctionID      uuid.UUID
	AppID           uuid.UUID
	EnvID           uuid.UUID
	AccountID       uuid.UUID
	FunctionVersion int64
	RequestVersion  int64
	MetadataSize    int64
	StartedAtMS     int64
	ScheduledAtMS   int64
	CreatedAtMS     int64
	IdemExpiresAtMS int64
	FlushedLSN      uint64
	EventSize       uint32
	StateSize       uint32
	StepCount       uint32
	DeferAggBytes   uint32
	LastTouchSec    uint32
	DeferCount      uint16
	PendingCount    uint16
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
	coldFlags := m.ColdFlags &^ (coldMetaFlagInlineStack | coldMetaFlagHasIdemExpiresAt)
	if encStack, err := encodeStackSlice(m.InlineStack); err != nil {
		return nil, err
	} else if len(encStack) <= coldMetaInlineStackMaxBytes {
		coldFlags |= coldMetaFlagInlineStack
		inlineStackBytes = encStack
	}
	if m.IdemExpiresAtMS > 0 {
		coldFlags |= coldMetaFlagHasIdemExpiresAt
	}

	buf := make([]byte, 0, 184+len(m.MetaAux)+len(m.Pending)+len(m.Inbox)+len(inlineStackBytes))
	buf = appendUint16(buf, coldMetaVersion)
	buf = appendUint16(buf, m.HdrFlags)
	buf = appendUint16(buf, coldFlags)
	buf = append(buf, m.RunID[:]...)
	buf = append(buf, m.FunctionID[:]...)
	buf = append(buf, m.AppID[:]...)
	buf = append(buf, m.EnvID[:]...)
	buf = append(buf, m.AccountID[:]...)
	buf = appendUint64(buf, uint64(m.FunctionVersion))
	buf = appendUint64(buf, uint64(m.RequestVersion))
	buf = appendUint64(buf, uint64(m.MetadataSize))
	buf = appendUint64(buf, uint64(m.StartedAtMS))
	buf = appendUint64(buf, uint64(m.ScheduledAtMS))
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
	return buf, nil
}

func decodeColdMetaBytes(src []byte) (*decodedColdMeta, error) {
	if len(src) < 166 {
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
	if len(src)-off < 80 {
		return nil, ErrCorruptFrame
	}
	copy(m.RunID[:], src[off:off+16])
	copy(m.FunctionID[:], src[off+16:off+32])
	copy(m.AppID[:], src[off+32:off+48])
	copy(m.EnvID[:], src[off+48:off+64])
	copy(m.AccountID[:], src[off+64:off+80])
	off += 80

	var u uint64
	if u, off, err = readUint64(src, off); err != nil {
		return nil, err
	}
	m.FunctionVersion = int64(u)
	if u, off, err = readUint64(src, off); err != nil {
		return nil, err
	}
	m.RequestVersion = int64(u)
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
	m.ScheduledAtMS = int64(u)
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
		if u, _, err = readUint64(src, off); err != nil {
			return nil, err
		}
		m.IdemExpiresAtMS = int64(u)
	}
	return m, nil
}

func indexFlagsFromColdMeta(cm *decodedColdMeta) uint8 {
	var f uint8
	if cm.HdrFlags&hdrFlagHasAI != 0 {
		f |= FlagHasAI
	}
	if cm.HdrFlags&hdrFlagForceStepPlan != 0 {
		f |= FlagForceStepPlan
	}
	if cm.HdrFlags&hdrFlagStartedAtSet != 0 {
		f |= FlagStartedAtSet
	}
	if cm.DeferCount > 0 {
		f |= FlagHasDefers
	}
	if len(cm.Inbox) > 0 {
		f |= FlagHasInbox
	}
	return f
}

// coldSummary is the decoded cold.Summary of a cold run.  recovery builds the
// RunIndexEntry and the live idempotency key of the run from it, so recovery
// reads the block footers and not the metadata of every run.
//
// the cold.Summary layout is little endian.
//
//	[0..4)   StateSize
//	[4..8)   LastTouchSec
//	[8..12)  MetadataSize
//	[12..14) StepCount
//	[14..16) ReqVersion
//	[16]     RunIndexEntry.Flags
//	[17]     DeferCount
//	[18]     PendingCount
//	[19]     coldSummary* flags
//	[20..24) StartedAtDelta
//	[24..32) FlushedLSN
//	[32..40) idempotency key expiry in unix ms
//	[40..56) idempotency key digest
type coldSummary struct {
	stateSize       uint32
	lastTouchSec    uint32
	metadataSize    uint32
	stepCount       uint16
	reqVersion      uint16
	flags           uint8
	deferCount      uint8
	pendingCount    uint8
	startedAtDelta  uint32
	flushedLSN      uint64
	idemExpiresAtMS int64
	idemKey         idemKey
	hasIdem         bool
	// readMeta marks a run that Migrate wrote.  more keys than the one in
	// the summary can map to it, so recovery reads its metadata.
	readMeta bool
}

// flags in byte 19 of cold.Summary.  a record without coldSummaryValid has no
// summary, and recovery reads its metadata.
const (
	coldSummaryValid    uint8 = 1 << 0
	coldSummaryReadMeta uint8 = 1 << 1
	coldSummaryHasIdem  uint8 = 1 << 2
)

// newColdSummary returns the summary of the run that cm describes.
// keys are the opaque TTL keys decoded from cm.MetaAux.
func newColdSummary(runID ulid.ULID, cm *decodedColdMeta, keys metaAuxKeys, keyTTLMS int64) coldSummary {
	if keyTTLMS <= 0 {
		keyTTLMS = defaultKeyTTL.Milliseconds()
	}
	expMS := cm.IdemExpiresAtMS
	if expMS <= 0 && cm.CreatedAtMS > 0 {
		expMS = cm.CreatedAtMS + keyTTLMS
	}
	sum := coldSummary{
		stateSize:       cm.StateSize,
		lastTouchSec:    cm.LastTouchSec,
		metadataSize:    clampUint32Cache(cm.MetadataSize),
		stepCount:       satUint16(cm.StepCount),
		reqVersion:      clampInt16Cache(cm.RequestVersion),
		flags:           indexFlagsFromColdMeta(cm),
		deferCount:      satUint8(uint32(cm.DeferCount)),
		pendingCount:    satUint8(uint32(cm.PendingCount)),
		startedAtDelta:  startedAtDeltaSec(runID, cm.StartedAtMS, cm.HdrFlags&hdrFlagStartedAtSet != 0),
		flushedLSN:      cm.FlushedLSN,
		idemExpiresAtMS: expMS,
		readMeta:        cm.HdrFlags&hdrFlagMigrated != 0 || len(keys.PrevLocalKeys) > 0 || len(keys.LocalKeys) > 1,
	}
	if !sum.readMeta && len(keys.LocalKeys) == 1 {
		sum.hasIdem = true
		sum.idemKey = idemKey(keys.LocalKeys[0])
	}
	return sum
}

func (sum *coldSummary) encode() cold.Summary {
	var b cold.Summary
	le := binary.LittleEndian
	le.PutUint32(b[0:4], sum.stateSize)
	le.PutUint32(b[4:8], sum.lastTouchSec)
	le.PutUint32(b[8:12], sum.metadataSize)
	le.PutUint16(b[12:14], sum.stepCount)
	le.PutUint16(b[14:16], sum.reqVersion)
	b[16] = sum.flags
	b[17] = sum.deferCount
	b[18] = sum.pendingCount
	f := coldSummaryValid
	if sum.readMeta {
		f |= coldSummaryReadMeta
	}
	if sum.hasIdem {
		f |= coldSummaryHasIdem
	}
	b[19] = f
	le.PutUint32(b[20:24], sum.startedAtDelta)
	le.PutUint64(b[24:32], sum.flushedLSN)
	le.PutUint64(b[32:40], uint64(sum.idemExpiresAtMS))
	copy(b[40:56], sum.idemKey[:])
	return b
}

// decodeColdSummary returns false when the record has no summary.
func decodeColdSummary(b *cold.Summary) (coldSummary, bool) {
	f := b[19]
	if f&coldSummaryValid == 0 {
		return coldSummary{}, false
	}
	le := binary.LittleEndian
	sum := coldSummary{
		stateSize:       le.Uint32(b[0:4]),
		lastTouchSec:    le.Uint32(b[4:8]),
		metadataSize:    le.Uint32(b[8:12]),
		stepCount:       le.Uint16(b[12:14]),
		reqVersion:      le.Uint16(b[14:16]),
		flags:           b[16],
		deferCount:      b[17],
		pendingCount:    b[18],
		startedAtDelta:  le.Uint32(b[20:24]),
		flushedLSN:      le.Uint64(b[24:32]),
		idemExpiresAtMS: int64(le.Uint64(b[32:40])),
		hasIdem:         f&coldSummaryHasIdem != 0,
		readMeta:        f&coldSummaryReadMeta != 0,
	}
	copy(sum.idemKey[:], b[40:56])
	return sum, true
}

func coldMetaToStateV2Metadata(cm *decodedColdMeta, stack []string, omitStackAndMetrics bool) (statev2.Metadata, error) {
	cfg := statev2.Config{
		FunctionVersion: int(cm.FunctionVersion),
		RequestVersion:  int(cm.RequestVersion),
		HasAI:           cm.HdrFlags&hdrFlagHasAI != 0,
		ForceStepPlan:   cm.HdrFlags&hdrFlagForceStepPlan != 0,
	}
	if cm.HdrFlags&hdrFlagStartedAtSet != 0 {
		cfg.StartedAt = time.UnixMilli(cm.StartedAtMS).UTC()
	}
	if cm.HdrFlags&hdrFlagScheduledAtSet != 0 {
		cfg.ScheduledAt = time.UnixMilli(cm.ScheduledAtMS).UTC()
	}
	if len(cm.MetaAux) > 0 {
		if err := decodeMetaAux(cm.MetaAux, &cfg); err != nil {
			return statev2.Metadata{}, err
		}
	}
	statev2.InitConfig(&cfg)

	md := statev2.Metadata{
		ID: statev2.ID{
			RunID:      cm.RunID,
			FunctionID: cm.FunctionID,
			Tenant: statev2.Tenant{
				AppID:     cm.AppID,
				EnvID:     cm.EnvID,
				AccountID: cm.AccountID,
			},
		},
		Config: cfg,
		Metrics: statev2.RunMetrics{
			StateSize:          int(cm.StateSize),
			EventSize:          int(cm.EventSize),
			StepCount:          int(cm.StepCount),
			MetadataSize:       int(cm.MetadataSize),
			MetadataSizeLoaded: int(cm.MetadataSize),
		},
	}
	if omitStackAndMetrics {
		md.Stack = nil
		md.Metrics.StepCount = 0
		md.Metrics.StateSize = 0
	} else {
		if stack == nil {
			stack = []string{}
		}
		md.Stack = stack
	}
	return md, nil
}

// --- Cold DeferBytes Codec (isolated from Page 0) ---

type coldDeferEntry struct {
	FnSlug         string
	HashedID       string
	ScheduleStatus enums.DeferStatus
	HasMeta        bool
	Meta           json.RawMessage
	Input          json.RawMessage
}

func encodeColdDefers(entries []coldDeferEntry) ([]byte, error) {
	if len(entries) == 0 {
		return []byte{}, nil // non-nil empty slice so AppendDelta clears defers
	}
	buf := make([]byte, 0, len(entries)*128)
	buf = appendUint16(buf, uint16(len(entries)))
	var err error
	for _, d := range entries {
		if buf, err = appendString16(buf, d.FnSlug); err != nil {
			return nil, err
		}
		if buf, err = appendString16(buf, d.HashedID); err != nil {
			return nil, err
		}
		buf = appendUint64(buf, uint64(int64(d.ScheduleStatus)))
		if d.HasMeta && len(d.Meta) > 0 {
			buf = append(buf, 1)
			if buf, err = appendBytes32(buf, d.Meta); err != nil {
				return nil, err
			}
		} else {
			buf = append(buf, 0)
		}
		if buf, err = appendBytes32(buf, d.Input); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

func decodeColdDefers(src []byte) ([]coldDeferEntry, error) {
	if len(src) == 0 {
		return nil, nil
	}
	n, off, err := readUint16(src, 0)
	if err != nil {
		return nil, err
	}
	out := make([]coldDeferEntry, 0, n)
	for i := uint16(0); i < n; i++ {
		fnSlug, nextOff, err := readStr16(src, off)
		if err != nil {
			return nil, err
		}
		hashedID, nextOff, err := readStr16(src, nextOff)
		if err != nil {
			return nil, err
		}
		statusU, nextOff, err := readUint64(src, nextOff)
		if err != nil {
			return nil, err
		}
		if len(src)-nextOff < 1 {
			return nil, ErrCorruptFrame
		}
		hasMeta := src[nextOff] != 0
		nextOff++
		var meta json.RawMessage
		if hasMeta {
			m, n2, err := readBytes32(src, nextOff)
			if err != nil {
				return nil, err
			}
			meta = m
			nextOff = n2
		}
		input, nextOff, err := readBytes32(src, nextOff)
		if err != nil {
			return nil, err
		}
		off = nextOff
		out = append(out, coldDeferEntry{
			FnSlug:         fnSlug,
			HashedID:       hashedID,
			ScheduleStatus: enums.DeferStatus(int64(statusU)),
			HasMeta:        hasMeta,
			Meta:           meta,
			Input:          input,
		})
	}
	return out, nil
}

func (e *Engine) extractColdDefersFromHotLocked(hdr *hotRunHeader, hint uint32) ([]byte, error) {
	if hdr.DefersHandle == InvalidHandle {
		return []byte{}, nil
	}
	buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
	if err != nil {
		return nil, err
	}
	stored, err := decodeStoredDefers(buf)
	if err != nil {
		return nil, err
	}
	entries := make([]coldDeferEntry, 0, len(stored))
	for _, sd := range stored {
		var input json.RawMessage
		if sd.InputHandle != InvalidHandle {
			inBytes, err := readBlobChain(e.alloc, sd.InputHandle, hint)
			if err != nil {
				return nil, err
			}
			if len(inBytes) > 0 {
				input = inBytes
			}
		}
		entries = append(entries, coldDeferEntry{
			FnSlug:         sd.FnSlug,
			HashedID:       sd.HashedID,
			ScheduleStatus: sd.ScheduleStatus,
			HasMeta:        sd.HasMeta,
			Meta:           sd.Meta,
			Input:          input,
		})
	}
	return encodeColdDefers(entries)
}

// extractHotStepsLocked extracts all framed steps from headChunk / StepHeadHandle
// as cold.ColdStep slices in deterministic insertion order.
func (e *Engine) extractHotStepsLocked(headChunk []byte, hdr *hotRunHeader, stackIDs []string, hint uint32) ([]cold.ColdStep, error) {
	stackIdxByID := make(map[string]uint16, len(stackIDs))
	for i, sid := range stackIDs {
		if _, exists := stackIdxByID[sid]; !exists {
			if i <= math.MaxUint16 {
				stackIdxByID[sid] = uint16(i)
			} else {
				stackIdxByID[sid] = math.MaxUint16
			}
		}
	}

	var out []cold.ColdStep
	appendStep := func(sid string, data []byte) {
		idx, ok := stackIdxByID[sid]
		if !ok {
			idx = math.MaxUint16
		}
		var flags uint16
		if maybeInboxPayload(data) {
			flags |= coldStepFlagMaybeInbox
		}
		cp := make([]byte, len(data))
		copy(cp, data)
		out = append(out, cold.ColdStep{
			ID:         sid,
			Data:       cp,
			StackIndex: idx,
			Flags:      flags,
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

func (e *Engine) extractRawMetaAuxPendingInboxLocked(headChunk []byte, hdr *hotRunHeader, hint uint32) (metaAux, pending, inbox []byte, err error) {
	if hdr.MetaAuxHandle != InvalidHandle {
		metaAux, err = readBlobChain(e.alloc, hdr.MetaAuxHandle, hint)
		if err != nil {
			return nil, nil, nil, err
		}
	} else if hdr.InlineMetaAuxLen > 0 {
		metaAux = append([]byte(nil), headChunk[hotRunHeaderSize:hotRunHeaderSize+int(hdr.InlineMetaAuxLen)]...)
	}

	if hdr.PendingHandle != InvalidHandle {
		pending, err = readBlobChain(e.alloc, hdr.PendingHandle, hint)
		if err != nil {
			return nil, nil, nil, err
		}
	} else if hdr.InlinePendingLen > 0 {
		pending = append([]byte(nil), headChunk[len(headChunk)-int(hdr.InlinePendingLen):]...)
	}

	if hdr.InboxHandle != InvalidHandle {
		inbox, err = readBlobChain(e.alloc, hdr.InboxHandle, hint)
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

func (e *Engine) buildColdRunDataLocked(
	headChunk []byte,
	hdr *hotRunHeader,
	lastTouchSec uint32,
	gen uint32,
	flushedLSN uint64,
	hint uint32,
) (*cold.ColdRunData, error) {
	metaAux, pendingBytes, inboxBytes, err := e.extractRawMetaAuxPendingInboxLocked(headChunk, hdr, hint)
	if err != nil {
		return nil, err
	}
	deferBytes, err := e.extractColdDefersFromHotLocked(hdr, hint)
	if err != nil {
		return nil, err
	}
	var stepInBytes []byte
	if hdr.StepInputsHandle != InvalidHandle {
		stepInBytes, err = readBlobChain(e.alloc, hdr.StepInputsHandle, hint)
		if err != nil {
			return nil, err
		}
	}
	var eventsBytes []byte
	if hdr.EventsHandle != InvalidHandle {
		eventsBytes, err = readBlobChain(e.alloc, hdr.EventsHandle, hint)
		if err != nil {
			return nil, err
		}
	} else if hdr.InlineEventsLen > 0 {
		off := hotRunHeaderSize + int(hdr.InlineMetaAuxLen)
		eventsBytes = append([]byte(nil), headChunk[off:off+int(hdr.InlineEventsLen)]...)
	}
	stackIDs, err := e.readStackFromHeadLocked(headChunk, hdr, hint)
	if err != nil {
		return nil, err
	}
	steps, err := e.extractHotStepsLocked(headChunk, hdr, stackIDs, hint)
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
		RunID:           hdr.RunID,
		FunctionID:      hdr.FunctionID,
		AppID:           hdr.AppID,
		EnvID:           hdr.EnvID,
		AccountID:       hdr.AccountID,
		FunctionVersion: hdr.FunctionVersion,
		RequestVersion:  hdr.RequestVersion,
		MetadataSize:    hdr.MetadataSize,
		StartedAtMS:     hdr.StartedAtMS,
		ScheduledAtMS:   hdr.ScheduledAtMS,
		CreatedAtMS:     runCreatedAtMS(hdr.RunID, lastTouchSec),
		IdemExpiresAtMS: auxKeys.IdemExpiresAtMS,
		FlushedLSN:      flushedLSN,
		EventSize:       hdr.EventSize,
		StateSize:       hdr.StateSize,
		StepCount:       hdr.StepCount,
		DeferAggBytes:   hdr.DeferAggBytes,
		LastTouchSec:    lastTouchSec,
		DeferCount:      hdr.DeferCount,
		PendingCount:    hdr.PendingCount,
		MetaAux:         metaAux,
		Pending:         pendingBytes,
		Inbox:           inboxBytes,
		InlineStack:     stackIDs,
	}
	metaBytes, err := encodeColdMetaBytes(cm)
	if err != nil {
		return nil, err
	}
	sum := newColdSummary(hdr.RunID, cm, auxKeys, e.keyTTL.Milliseconds())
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

func (e *Engine) extractHotDeltaSnapshotLocked(
	headChunk []byte,
	hdr *hotRunHeader,
	lastTouchSec uint32,
	flushedLSN uint64,
	hint uint32,
) (*hotDeltaSnapshot, error) {
	metaAux, pendingBytes, inboxBytes, err := e.extractRawMetaAuxPendingInboxLocked(headChunk, hdr, hint)
	if err != nil {
		return nil, err
	}
	deferBytes, err := e.extractColdDefersFromHotLocked(hdr, hint)
	if err != nil {
		return nil, err
	}
	deltaStack, err := e.readStackFromHeadLocked(headChunk, hdr, hint)
	if err != nil {
		return nil, err
	}
	deltaSteps, err := e.extractHotStepsLocked(headChunk, hdr, deltaStack, hint)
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
		RunID:           hdr.RunID,
		FunctionID:      hdr.FunctionID,
		AppID:           hdr.AppID,
		EnvID:           hdr.EnvID,
		AccountID:       hdr.AccountID,
		FunctionVersion: hdr.FunctionVersion,
		RequestVersion:  hdr.RequestVersion,
		MetadataSize:    hdr.MetadataSize,
		StartedAtMS:     hdr.StartedAtMS,
		ScheduledAtMS:   hdr.ScheduledAtMS,
		CreatedAtMS:     runCreatedAtMS(hdr.RunID, lastTouchSec),
		IdemExpiresAtMS: auxKeys.IdemExpiresAtMS,
		FlushedLSN:      flushedLSN,
		EventSize:       hdr.EventSize,
		StateSize:       hdr.StateSize,
		StepCount:       hdr.StepCount,
		DeferAggBytes:   hdr.DeferAggBytes,
		LastTouchSec:    lastTouchSec,
		DeferCount:      hdr.DeferCount,
		PendingCount:    hdr.PendingCount,
		MetaAux:         metaAux,
		Pending:         pendingBytes,
		Inbox:           inboxBytes,
	}
	sum := newColdSummary(hdr.RunID, cm, auxKeys, e.keyTTL.Milliseconds())
	return &hotDeltaSnapshot{
		coldMeta:   cm,
		summary:    sum.encode(),
		deferBytes: deferBytes,
		deltaStack: deltaStack,
		deltaSteps: deltaSteps,
	}, nil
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
	for e.flushEpoch.Load() == epoch && !e.closed.Load() && (ctx == nil || ctx.Err() == nil) {
		e.flushCond.Wait()
	}
	e.flushMu.Unlock()
	if e.closed.Load() {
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
	hint := uint32(e.index.SprigFor(runID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.snapshotInstalling.Load() {
		return nil
	}
	if e.cold == nil {
		return ErrColdNotConfigured
	}
	_, err := e.flushRunWithOpts(runID, hint, false, 0, 0)
	return err
}

func (e *Engine) flushRunWithOpts(
	runID ulid.ULID,
	hint uint32,
	checkAge bool,
	nowSec uint32,
	minAgeSec uint32,
) (bool, error) {
	for {
		if e.snapshotInstalling.Load() || e.isRunInApplyingBatch(runID) {
			return false, nil
		}
		sp, bi, ok := e.index.tryLockSprig(runID)
		if !ok {
			return false, ErrEngineClosed
		}
		if e.isRunInApplyingBatch(runID) {
			sp.mu.Unlock()
			return false, nil
		}
		slot, ent, found := sp.findLocked(bi, runID)
		if !found || !ent.IsLive() {
			sp.mu.Unlock()
			return false, statestore.ErrNotFound
		}
		if ent.TierState == TierCold {
			sp.mu.Unlock()
			return false, nil
		}
		if ent.TierState == TierFlushing {
			epoch := e.flushEpoch.Load()
			sp.mu.Unlock()
			e.waitFlushEpoch(epoch)
			continue
		}
		if checkAge && (nowSec < ent.LastTouchSec || nowSec-ent.LastTouchSec < minAgeSec) {
			sp.mu.Unlock()
			return false, nil
		}

		lastMutLSN := sp.syncMeta[slot].LastMutLSN
		var commitPoint uint64
		if e.commitTrackingEnabled.Load() {
			commitPoint = e.committedLSN.Load()
			if lastMutLSN > commitPoint || sp.syncMeta[slot].InFlightLSN > commitPoint {
				sp.mu.Unlock()
				return false, nil
			}
		}

		prevTier := ent.TierState
		oldColdLoc := cold.ColdLoc(ent.ColdLoc)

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
				return false, pinErr
			}
		}

		gen := ent.Generation
		oldColdVer := sp.syncMeta[slot].coldBlockVer()
		var minColdVer uint32
		if prevTier == TierColdWithHotDelta {
			if oldColdVer == 0 {
				oldColdVer = gen
			}
			minColdVer = oldColdVer
		}
		coldVer := e.nextColdWriteVer(runID, minColdVer, gen)
		lastTouchSec := ent.LastTouchSec
		var flushedLSN uint64
		if e.wal != nil {
			flushedLSN = lastMutLSN
		}

		_, headChunk, err := e.hotHeadLocked(ent, hint)
		if err != nil {
			sp.mu.Unlock()
			e.cold.UnpinBlocks(pinnedIDs)
			return false, err
		}
		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			e.cold.UnpinBlocks(pinnedIDs)
			return false, err
		}

		var (
			runData   *cold.ColdRunData
			deltaSnap *hotDeltaSnapshot
		)
		if prevTier == TierHot {
			runData, err = e.buildColdRunDataLocked(headChunk, &hdr, lastTouchSec, coldVer, flushedLSN, hint)
		} else {
			deltaSnap, err = e.extractHotDeltaSnapshotLocked(headChunk, &hdr, lastTouchSec, flushedLSN, hint)
		}
		if err != nil {
			sp.mu.Unlock()
			e.cold.UnpinBlocks(pinnedIDs)
			return false, err
		}

		// Record the local cold record version in SlotSyncMeta without mutating
		// ent.Generation so local cold flushes never drift logical run generations.
		sp.syncMeta[slot].setColdBlockVer(coldVer)
		ent.TierState = TierFlushing
		sp.mu.Unlock()

		// Ensure this run's flushedLSN is durable in the WAL and the commit
		// point is durably persisted in wal.ckpt before writing to cold so cold
		// state never overtakes WAL durability or the persisted commit point.
		var writeErr error
		if e.wal != nil && flushedLSN > e.shardDurableLSN() {
			writeErr = e.wal.Flush()
		}
		if writeErr == nil && e.wal != nil && commitPoint > 0 {
			writeErr = e.persistCommitPointForExternalWrite(min(commitPoint, e.shardDurableLSN()))
		}

		var newLoc cold.ColdLoc
		if writeErr == nil {
			if prevTier == TierHot {
				newLoc, writeErr = e.cold.WriteRun(runData)
			} else {
				var baseStack []string
				baseStack, writeErr = e.loadColdBaseStack(oldColdLoc)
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
						newLoc, writeErr = e.cold.AppendDelta(
							oldColdLoc,
							coldVer,
							updatedMeta,
							deltaSnap.deferBytes,
							deltaSnap.deltaSteps,
							deltaSnap.summary,
						)
					}
				}
			}
		}

		e.cold.UnpinBlocks(pinnedIDs)
		if writeErr == nil && flushedLSN > 0 {
			advanceAtomicMax(&e.coldMaxFlushedLSN, flushedLSN)
		}

		// Re-acquire sprig lock to commit TierFlushing -> TierCold (or revert on error).
		sp, bi, ok = e.index.tryLockSprig(runID)
		if !ok {
			e.notifyFlushDone()
			return false, ErrEngineClosed
		}
		slot, ent, found = sp.findLocked(bi, runID)
		if writeErr != nil {
			if found && ent.TierState == TierFlushing && ent.Generation == gen && ent.ColdLoc == uint64(oldColdLoc) {
				ent.TierState = prevTier
				sp.syncMeta[slot].setColdBlockVer(oldColdVer)
			}
			sp.mu.Unlock()
			e.notifyFlushDone()
			if errors.Is(writeErr, cold.ErrInvalidColdLoc) {
				runtime.Gosched()
				continue
			}
			return false, writeErr
		}

		var oldHotHandle SlabHandle
		var committed bool
		if found && ent.TierState == TierFlushing && ent.Generation == gen && ent.ColdLoc == uint64(oldColdLoc) {
			oldHotHandle = SlabHandle(ent.HotHandle)
			ent.ColdLoc = uint64(newLoc)
			ent.HotHandle = 0
			ent.TierState = TierCold
			sp.syncMeta[slot].FirstUnflushedLSN = 0
			sp.syncMeta[slot].setColdBlockVer(coldVer)
			committed = true
		}
		sp.mu.Unlock()

		if oldHotHandle != InvalidHandle {
			freeRunChunks(e.alloc, oldHotHandle, hint)
		}
		e.notifyFlushDone()
		return committed, nil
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

// flushRunsBatch flushes candidate runs in 1 MiB (256-page) page-rounded
// chunks matching cold.Store.WriteRunsBatch's coalescing buffer. Only one
// chunk is staged in TierFlushing at a time, and WAL flushes are amortized
// across all chunks in the pass whenever no concurrent WAL append overtakes
// walDurable. When stopUnderBytes > 0, flushing stops as soon as allocated
// slab DRAM drops to or below stopUnderBytes.
func (e *Engine) flushRunsBatch(
	candidates []ulid.ULID,
	checkAge bool,
	minAgeSec uint32,
	stopUnderBytes int64,
) (int, error) {
	if e.snapshotInstalling.Load() {
		return 0, nil
	}
	type stagedItem struct {
		runID      ulid.ULID
		hint       uint32
		gen        uint32
		coldVer    uint32
		flushedLSN uint64
	}

	batch := make([]stagedItem, 0, min(len(candidates), coldFlushChunkMaxPages))
	datas := make([]*cold.ColdRunData, 0, min(len(candidates), coldFlushChunkMaxPages))
	batchPages := 0
	flushed := 0
	var walDurable uint64
	if e.wal != nil {
		walDurable = e.shardDurableLSN()
	}
	chunkNeedsWALFlush := false
	var chunkCommitPoint uint64
	// runs with a cold base flush one at a time through AppendDelta, which
	// has no batch form.  they flush after the hot runs, so they do not split
	// the hot batches into more Fdatasyncs.
	var deltaRuns []ulid.ULID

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
				if found && ent.TierState == TierFlushing && ent.Generation == item.gen && ent.ColdLoc == 0 {
					oldHotHandle = SlabHandle(ent.HotHandle)
					ent.ColdLoc = uint64(loc)
					ent.HotHandle = 0
					ent.TierState = TierCold
					sp.syncMeta[slot].FirstUnflushedLSN = 0
					sp.syncMeta[slot].setColdBlockVer(item.coldVer)
					flushed++
				}
			} else if found && ent.TierState == TierFlushing && ent.Generation == item.gen && ent.ColdLoc == 0 {
				ent.TierState = TierHot
				sp.syncMeta[slot].setColdBlockVer(0)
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
		defer func() {
			clear(batch)
			clear(datas)
			batch = batch[:0]
			datas = datas[:0]
			batchPages = 0
			chunkNeedsWALFlush = false
			chunkCommitPoint = 0
		}()

		if chunkNeedsWALFlush && e.wal != nil {
			if err := e.wal.Flush(); err != nil {
				if cErr := commitRange(batch, nil); cErr != nil {
					return cErr
				}
				return err
			}
			walDurable = e.shardDurableLSN()
		}
		if e.wal != nil && chunkCommitPoint > 0 && e.commitTrackingEnabled.Load() {
			if chunkCommitPoint > walDurable {
				walDurable = e.shardDurableLSN()
			}
			if err := e.persistCommitPointForExternalWrite(min(chunkCommitPoint, walDurable)); err != nil {
				if cErr := commitRange(batch, nil); cErr != nil {
					return cErr
				}
				return err
			}
		}

		locs, writeErr := e.cold.WriteRunsBatch(datas)
		if cErr := commitRange(batch, locs); cErr != nil {
			return cErr
		}
		return writeErr
	}

	for i := 0; i < len(candidates); i++ {
		if stopUnderBytes > 0 && len(batch) == 0 && e.alloc.AllocatedBytes() <= stopUnderBytes {
			break
		}

		runID := candidates[i]
		hint := uint32(e.index.SprigFor(runID))
		sp, bi, ok := e.index.tryLockSprig(runID)
		if !ok {
			_ = flushChunk()
			return flushed, ErrEngineClosed
		}
		if e.isRunInApplyingBatch(runID) {
			sp.mu.Unlock()
			continue
		}
		slot, ent, found := sp.findLocked(bi, runID)
		if !found || !ent.IsLive() || ent.TierState == TierCold || ent.TierState == TierFlushing {
			sp.mu.Unlock()
			continue
		}
		nowSec := e.nowSec()
		if checkAge && (nowSec < ent.LastTouchSec || nowSec-ent.LastTouchSec < minAgeSec) {
			sp.mu.Unlock()
			continue
		}

		lastMutLSN := sp.syncMeta[slot].LastMutLSN
		var commitPoint uint64
		if e.commitTrackingEnabled.Load() {
			commitPoint = e.committedLSN.Load()
			if lastMutLSN > commitPoint || sp.syncMeta[slot].InFlightLSN > commitPoint {
				sp.mu.Unlock()
				continue
			}
		}

		if ent.TierState == TierColdWithHotDelta {
			sp.mu.Unlock()
			deltaRuns = append(deltaRuns, runID)
			continue
		}

		// TierHot: snapshot under sprig lock, and flush the current chunk
		// before marking this run TierFlushing if adding it would exceed 1 MiB.
		gen := ent.Generation
		coldVer := e.nextColdWriteVer(runID, 0, gen)
		lastTouchSec := ent.LastTouchSec
		var flushedLSN uint64
		if e.wal != nil {
			flushedLSN = lastMutLSN
		}
		_, headChunk, err := e.hotHeadLocked(ent, hint)
		if err != nil {
			sp.mu.Unlock()
			_ = flushChunk()
			return flushed, err
		}
		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			_ = flushChunk()
			return flushed, err
		}
		runData, err := e.buildColdRunDataLocked(headChunk, &hdr, lastTouchSec, coldVer, flushedLSN, hint)
		if err != nil {
			sp.mu.Unlock()
			_ = flushChunk()
			return flushed, err
		}
		estPages := estColdRunPages(runData)
		if len(batch) > 0 && batchPages+estPages > coldFlushChunkMaxPages {
			sp.mu.Unlock()
			if err := flushChunk(); err != nil {
				return flushed, err
			}
			if stopUnderBytes > 0 && e.alloc.AllocatedBytes() <= stopUnderBytes {
				break
			}
			i--
			continue
		}
		if e.wal != nil && flushedLSN > walDurable {
			walDurable = e.shardDurableLSN()
			if flushedLSN > walDurable {
				chunkNeedsWALFlush = true
			}
		}
		sp.syncMeta[slot].setColdBlockVer(coldVer)
		ent.TierState = TierFlushing
		sp.mu.Unlock()

		if commitPoint > chunkCommitPoint {
			chunkCommitPoint = commitPoint
		}
		batch = append(batch, stagedItem{
			runID:      runID,
			hint:       hint,
			gen:        gen,
			coldVer:    coldVer,
			flushedLSN: flushedLSN,
		})
		datas = append(datas, runData)
		batchPages += estPages

		if batchPages >= coldFlushChunkMaxPages {
			if err := flushChunk(); err != nil {
				return flushed, err
			}
			if stopUnderBytes > 0 && e.alloc.AllocatedBytes() <= stopUnderBytes {
				break
			}
		}
	}

	if err := flushChunk(); err != nil {
		return flushed, err
	}
	for _, runID := range deltaRuns {
		if e.isRunInApplyingBatch(runID) {
			continue
		}
		if stopUnderBytes > 0 && e.alloc.AllocatedBytes() <= stopUnderBytes {
			break
		}
		didFlush, err := e.flushRunWithOpts(runID, uint32(e.index.SprigFor(runID)), checkAge, e.nowSec(), minAgeSec)
		if err != nil {
			if errors.Is(err, statestore.ErrNotFound) {
				continue
			}
			return flushed, err
		}
		if didFlush {
			flushed++
		}
	}
	return flushed, nil
}

// FlushAgedRuns sweeps all sprigs and flushes every TierHot or
// TierColdWithHotDelta run whose age (nowSec - LastTouchSec) >= flushAgeSec.
func (e *Engine) FlushAgedRuns() (int, error) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.cold == nil || e.snapshotInstalling.Load() {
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
		limit := int(sp.bumpSlot)
		if limit > len(sp.entries) {
			limit = len(sp.entries)
		}
		for slot := 0; slot < limit; slot++ {
			ent := &sp.entries[slot]
			if ent.TierState != TierHot && ent.TierState != TierColdWithHotDelta {
				continue
			}
			if nowSec >= ent.LastTouchSec && nowSec-ent.LastTouchSec >= e.flushAgeSec {
				candidates = append(candidates, ent.RunID)
			}
		}
		sp.mu.RUnlock()
	}

	return e.flushRunsBatch(candidates, true, e.flushAgeSec, 0)
}

// FlushForPressure flushes oldest hot/delta runs to cold while allocated slab
// DRAM exceeds highWaterMark * ArenaBytes.
func (e *Engine) FlushForPressure() (int, error) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.cold == nil || e.snapshotInstalling.Load() {
		return 0, nil
	}
	threshold := int64(float64(e.alloc.ArenaBytes()) * e.highWaterMark)
	if e.alloc.AllocatedBytes() <= threshold {
		return 0, nil
	}

	spPtr := e.index.sprigs.Load()
	if spPtr == nil {
		return 0, nil
	}
	sprigs := *spPtr

	type hotCand struct {
		runID        ulid.ULID
		lastTouchSec uint32
	}
	var cands []hotCand
	for i := range sprigs {
		sp := &sprigs[i]
		sp.mu.RLock()
		limit := int(sp.bumpSlot)
		if limit > len(sp.entries) {
			limit = len(sp.entries)
		}
		for slot := 0; slot < limit; slot++ {
			ent := &sp.entries[slot]
			if ent.TierState == TierHot || ent.TierState == TierColdWithHotDelta {
				cands = append(cands, hotCand{runID: ent.RunID, lastTouchSec: ent.LastTouchSec})
			}
		}
		sp.mu.RUnlock()
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].lastTouchSec != cands[j].lastTouchSec {
			return cands[i].lastTouchSec < cands[j].lastTouchSec
		}
		return cands[i].runID.Compare(cands[j].runID) < 0
	})

	ids := make([]ulid.ULID, len(cands))
	for i, c := range cands {
		ids[i] = c.runID
	}
	return e.flushRunsBatch(ids, false, 0, threshold)
}

// FlushForWALBudget flushes hot/delta runs with the oldest FirstUnflushedLSN to
// cold when total WAL bytes exceed walCheckpointBudget, allowing subsequent
// ReclaimWAL passes to reclaim old WAL segments even when a run is continuously
// touched (and thus never aged out by FlushAgedRuns).
func (e *Engine) FlushForWALBudget() (int, error) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.wal == nil || e.cold == nil || e.walCheckpointBudget <= 0 || e.snapshotInstalling.Load() {
		return 0, nil
	}
	wst := e.wal.Stats()
	if e.walRetainedBytes(wst) <= e.walCheckpointBudget {
		return 0, nil
	}

	spPtr := e.index.sprigs.Load()
	if spPtr == nil {
		return 0, nil
	}
	sprigs := *spPtr

	type walCand struct {
		runID    ulid.ULID
		firstLSN uint64
	}
	var cands []walCand
	for i := range sprigs {
		sp := &sprigs[i]
		sp.mu.RLock()
		limit := int(sp.bumpSlot)
		if limit > len(sp.entries) {
			limit = len(sp.entries)
		}
		for slot := 0; slot < limit; slot++ {
			ent := &sp.entries[slot]
			if ent.TierState != TierHot && ent.TierState != TierColdWithHotDelta {
				continue
			}
			if lsn := sp.syncMeta[slot].FirstUnflushedLSN; lsn > 0 {
				cands = append(cands, walCand{runID: ent.RunID, firstLSN: lsn})
			}
		}
		sp.mu.RUnlock()
	}
	if len(cands) == 0 {
		return 0, nil
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].firstLSN != cands[j].firstLSN {
			return cands[i].firstLSN < cands[j].firstLSN
		}
		return cands[i].runID.Compare(cands[j].runID) < 0
	})

	var ids []ulid.ULID
	if wst.SealedSegments > 0 && wst.SealedMaxLSN > 0 {
		for _, c := range cands {
			if c.firstLSN <= wst.SealedMaxLSN {
				ids = append(ids, c.runID)
			} else {
				break
			}
		}
	}
	if len(ids) == 0 {
		n := len(cands) / 4
		if n < 1 {
			n = 1
		}
		ids = make([]ulid.ULID, n)
		for i := 0; i < n; i++ {
			ids[i] = cands[i].runID
		}
	}
	return e.flushRunsBatch(ids, false, 0, 0)
}

// SpillAux spills aged (>= auxSpillAge) or high-occupancy (>70% full stripe)
// hot idempotency and finalization-claim entries to the NVMe auxSpillStore
// using a durable-first protocol (write + Fdatasync + Rename + SyncDir BEFORE
// removing exact-matching entries from hot mmap), then O(1)-prunes expired
// 24h spill segment files.
func (e *Engine) SpillAux() (idemSpilled, claimsSpilled int, err error) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0, 0, ErrEngineClosed
	}
	if e.auxSpill == nil || e.snapshotInstalling.Load() {
		return 0, 0, nil
	}

	e.auxSpillMu.Lock()
	defer e.auxSpillMu.Unlock()

	if err := e.drainPendingClaimReleaseOverridesLocked(); err != nil {
		return 0, 0, err
	}

	nowMS := e.nowMS()
	sweepCutoff := e.sweepCutoffMS()
	idemTTLMS := e.keyTTL.Milliseconds()
	claimTTLMS := e.claimTTL.Milliseconds()
	if claimTTLMS <= 0 {
		claimTTLMS = idemTTLMS
	}
	spillAgeMS := e.auxSpillAge.Milliseconds()
	var spillCutoffExpMS int64
	if spillAgeMS >= idemTTLMS {
		spillCutoffExpMS = nowMS
	} else {
		spillCutoffExpMS = nowMS + (idemTTLMS - spillAgeMS)
	}
	var claimSpillCutoffExpMS int64
	if spillAgeMS >= claimTTLMS {
		claimSpillCutoffExpMS = nowMS
	} else {
		claimSpillCutoffExpMS = nowMS + (claimTTLMS - spillAgeMS)
	}

	// 1. Snapshot candidate idem entries without mutating hot mmap yet.
	commitTracking := e.commitTrackingEnabled.Load()
	var committedLSN uint64
	if commitTracking {
		committedLSN = e.committedLSN.Load()
	}
	var (
		idemCands  []spilledIdemEntry
		maxIdemLSN uint64
	)
	for i := range e.idem.stripes {
		st := &e.idem.stripes[i]
		if st.liveCount.Load() == 0 {
			continue
		}
		st.mu.Lock()
		if len(st.slots) > 0 {
			st.sweepAllExpiredLocked(sweepCutoff)
			live := int(st.liveCount.Load())
			capSlots := len(st.slots)
			drainTarget := 0
			if live*10 > capSlots*7 {
				drainTarget = live - capSlots/2
				if drainTarget < 1 {
					drainTarget = 1
				}
			}
			taken := 0
			cur := st.fifoHead
			for cur != NilSlot {
				ent := &st.slots[cur]
				if ent.occupied && sweepCutoff < ent.expiresAtMS {
					if ent.expiresAtMS <= spillCutoffExpMS || taken < drainTarget {
						if !commitTracking || ent.walLSN <= committedLSN {
							if ent.walLSN > maxIdemLSN {
								maxIdemLSN = ent.walLSN
							}
							idemCands = append(idemCands, spilledIdemEntry{
								Key:         ent.keyDigest,
								RunID:       ent.runID,
								ExpiresAtMS: ent.expiresAtMS,
								IsTombstone: ent.isTombstone,
							})
							taken++
						}
					} else {
						// FIFO is ordered by ascending expiresAtMS; remaining entries are newer.
						break
					}
				}
				if ent.fifoNext == 0 {
					break
				}
				cur = ent.fifoNext - 1
			}
		}
		st.mu.Unlock()
	}

	// 2. Durably persist idem spill segment, then remove exact matches from hot mmap.
	if len(idemCands) > 0 {
		if commitTracking {
			if err := e.persistCommittedBeforeAuxWrite(maxIdemLSN, committedLSN); err != nil {
				return 0, 0, err
			}
		}
		if err := e.auxSpill.SpillIdem(idemCands); err != nil {
			return 0, 0, err
		}
		if maxIdemLSN > 0 {
			advanceAtomicMax(&e.auxSpillMaxLSN, maxIdemLSN)
		}
		for _, cand := range idemCands {
			st := e.idem.stripeForKey(cand.Key)
			st.mu.Lock()
			if len(st.slots) > 0 {
				if slot := st.findSlotLocked(cand.Key); slot != NilSlot {
					cur := &st.slots[slot]
					if cur.occupied &&
						cur.keyDigest == cand.Key &&
						cur.runID == cand.RunID &&
						cur.expiresAtMS == cand.ExpiresAtMS &&
						cur.isTombstone == cand.IsTombstone {
						st.freeSlotLocked(slot)
						idemSpilled++
					}
				}
			}
			st.mu.Unlock()
		}
	}

	// 3. Snapshot candidate claim entries and mark spilling=true so a concurrent
	// Release keeps the slot pinned with released=true until we emit the
	// IsReleased:true override to auxSpillStore.
	commitTracking = e.commitTrackingEnabled.Load()
	if commitTracking {
		committedLSN = e.committedLSN.Load()
	}
	var (
		claimCands  []spilledClaimEntry
		maxClaimLSN uint64
	)
	for i := range e.claims.stripes {
		st := &e.claims.stripes[i]
		if st.liveCount.Load() == 0 {
			continue
		}
		st.mu.Lock()
		if len(st.slots) > 0 {
			st.sweepAllExpiredLocked(sweepCutoff)
			live := int(st.liveCount.Load())
			capSlots := len(st.slots)
			drainTarget := 0
			if live*10 > capSlots*7 {
				drainTarget = live - capSlots/2
				if drainTarget < 1 {
					drainTarget = 1
				}
			}
			taken := 0
			cur := st.fifoHead
			for cur != NilSlot {
				ent := &st.slots[cur]
				if ent.occupied && !ent.released && sweepCutoff < ent.expiresAtMS {
					if ent.expiresAtMS <= claimSpillCutoffExpMS || taken < drainTarget {
						if !commitTracking || ent.walLSN <= committedLSN {
							ent.spilling = true
							if ent.walLSN > maxClaimLSN {
								maxClaimLSN = ent.walLSN
							}
							claimCands = append(claimCands, spilledClaimEntry{
								Key:         ent.keyDigest,
								Token:       ent.token,
								ExpiresAtMS: ent.expiresAtMS,
								IsReleased:  false,
							})
							taken++
						}
					} else {
						break
					}
				}
				if ent.fifoNext == 0 {
					break
				}
				cur = ent.fifoNext - 1
			}
		}
		st.mu.Unlock()
	}

	// 4. Durably persist claim spill segment, emit IsReleased:true overrides for
	// any claims concurrently released/replaced during the write, then free slots.
	if len(claimCands) > 0 {
		if commitTracking {
			if err := e.persistCommittedBeforeAuxWrite(maxClaimLSN, committedLSN); err != nil {
				e.rollbackSpillingClaims(claimCands)
				return idemSpilled, claimsSpilled, err
			}
		}
		removed, _, err := e.commitSpilledClaimsLocked(claimCands, nil)
		claimsSpilled = removed
		if err != nil {
			return idemSpilled, claimsSpilled, err
		}
		if maxClaimLSN > 0 {
			advanceAtomicMax(&e.auxSpillMaxLSN, maxClaimLSN)
		}
	}

	// 5. O(1)-delete expired 24h spill segment files.
	if _, pErr := e.auxSpill.PruneExpired(sweepCutoff); pErr != nil {
		return idemSpilled, claimsSpilled, pErr
	}
	return idemSpilled, claimsSpilled, nil
}

// spillIdemStripeIfConfigured durably drains the oldest 50% of unexpired
// entries from hot idemStore stripe stripeIdx (plus piggybacks any other stripe
// currently >70% full into the same coalesced NVMe segment to avoid per-stripe
// small-file proliferation). Caller must hold lifecycleMu.RLock and MUST NOT
// hold any idemStripe.mu, sp.mu, or walCkptMu.
func (e *Engine) spillIdemStripeIfConfigured(stripeIdx int) (int, error) {
	return e.spillIdemStripeAt(stripeIdx, e.sweepCutoffMS())
}

// spillIdemStripeAt drains stripeIdx without reading the local clock when
// sweepNowMS == 0 (used by apply/replay paths).
func (e *Engine) spillIdemStripeAt(stripeIdx int, sweepNowMS int64) (int, error) {
	if e.auxSpill == nil || stripeIdx < 0 || stripeIdx >= len(e.idem.stripes) {
		return 0, nil
	}
	e.auxSpillMu.Lock()
	defer e.auxSpillMu.Unlock()

	commitTracking := e.commitTrackingEnabled.Load()
	var committedLSN uint64
	if commitTracking {
		committedLSN = e.committedLSN.Load()
	}
	st := &e.idem.stripes[stripeIdx]
	st.mu.Lock()
	if len(st.slots) == 0 {
		st.mu.Unlock()
		return 0, ErrEngineClosed
	}
	if sweepNowMS > 0 {
		st.sweepAllExpiredLocked(sweepNowMS)
	}
	live := int(st.liveCount.Load())
	if live*2 <= len(st.slots) {
		// Another goroutine already spilled or expired entries freed space.
		avail := len(st.slots) - live
		st.mu.Unlock()
		return avail, nil
	}
	target := live / 2
	if target < 1 {
		target = 1
	}
	cands := make([]spilledIdemEntry, 0, target)
	var maxLSN uint64
	cur := st.fifoHead
	for cur != NilSlot && len(cands) < target {
		ent := &st.slots[cur]
		if ent.occupied && (sweepNowMS == 0 || sweepNowMS < ent.expiresAtMS) && (!commitTracking || ent.walLSN <= committedLSN) {
			if ent.walLSN > maxLSN {
				maxLSN = ent.walLSN
			}
			cands = append(cands, spilledIdemEntry{
				Key:         ent.keyDigest,
				RunID:       ent.runID,
				ExpiresAtMS: ent.expiresAtMS,
				IsTombstone: ent.isTombstone,
			})
		}
		if ent.fifoNext == 0 {
			break
		}
		cur = ent.fifoNext - 1
	}
	st.mu.Unlock()

	// Coalesce any other stripes exceeding 70% occupancy into this same segment
	// so uniform burst churn writes one large sorted segment instead of 1024 tiny ones.
	for i := range e.idem.stripes {
		if i == stripeIdx {
			continue
		}
		ost := &e.idem.stripes[i]
		if int(ost.liveCount.Load())*10 <= len(ost.slots)*7 {
			continue
		}
		ost.mu.Lock()
		if len(ost.slots) > 0 {
			if sweepNowMS > 0 {
				ost.sweepAllExpiredLocked(sweepNowMS)
			}
			oLive := int(ost.liveCount.Load())
			if oLive*10 > len(ost.slots)*7 {
				drain := oLive - len(ost.slots)/2
				if drain < 1 {
					drain = 1
				}
				taken := 0
				ocur := ost.fifoHead
				for ocur != NilSlot && taken < drain {
					ent := &ost.slots[ocur]
					if ent.occupied && (sweepNowMS == 0 || sweepNowMS < ent.expiresAtMS) && (!commitTracking || ent.walLSN <= committedLSN) {
						if ent.walLSN > maxLSN {
							maxLSN = ent.walLSN
						}
						cands = append(cands, spilledIdemEntry{
							Key:         ent.keyDigest,
							RunID:       ent.runID,
							ExpiresAtMS: ent.expiresAtMS,
							IsTombstone: ent.isTombstone,
						})
						taken++
					}
					if ent.fifoNext == 0 {
						break
					}
					ocur = ent.fifoNext - 1
				}
			}
		}
		ost.mu.Unlock()
	}

	if len(cands) == 0 {
		return 0, nil
	}
	if commitTracking {
		if err := e.persistCommittedBeforeAuxWrite(maxLSN, committedLSN); err != nil {
			return 0, err
		}
	}
	if err := e.auxSpill.SpillIdem(cands); err != nil {
		return 0, err
	}
	if maxLSN > 0 {
		advanceAtomicMax(&e.auxSpillMaxLSN, maxLSN)
	}

	removedTarget := 0
	for _, cand := range cands {
		cst := e.idem.stripeForKey(cand.Key)
		cst.mu.Lock()
		if len(cst.slots) > 0 {
			if slot := cst.findSlotLocked(cand.Key); slot != NilSlot {
				cur := &cst.slots[slot]
				if cur.occupied &&
					cur.keyDigest == cand.Key &&
					cur.runID == cand.RunID &&
					cur.expiresAtMS == cand.ExpiresAtMS &&
					cur.isTombstone == cand.IsTombstone {
					cst.freeSlotLocked(slot)
					if cst == st {
						removedTarget++
					}
				}
			}
		}
		cst.mu.Unlock()
	}
	if removedTarget == 0 {
		st.mu.Lock()
		if len(st.slots) > 0 {
			removedTarget = len(st.slots) - int(st.liveCount.Load())
		}
		st.mu.Unlock()
	}
	return removedTarget, nil
}

// spillClaimStripeIfConfigured durably drains the oldest 50% of unexpired
// claims from hot claimStore stripe stripeIdx (plus piggybacks any other stripe
// currently >70% full into the same coalesced NVMe segment). Caller must hold
// lifecycleMu.RLock and MUST NOT hold any claimStripe.mu, sp.mu, or walCkptMu.
func (e *Engine) spillClaimStripeIfConfigured(stripeIdx int) (int, error) {
	return e.spillClaimStripeAt(stripeIdx, e.sweepCutoffMS())
}

// spillClaimStripeAt drains stripeIdx without reading the local clock when
// sweepNowMS == 0 (used by apply/replay paths).
func (e *Engine) spillClaimStripeAt(stripeIdx int, sweepNowMS int64) (int, error) {
	if e.auxSpill == nil || stripeIdx < 0 || stripeIdx >= len(e.claims.stripes) {
		return 0, nil
	}
	e.auxSpillMu.Lock()
	defer e.auxSpillMu.Unlock()

	if err := e.drainPendingClaimReleaseOverridesLocked(); err != nil {
		return 0, err
	}

	commitTracking := e.commitTrackingEnabled.Load()
	var committedLSN uint64
	if commitTracking {
		committedLSN = e.committedLSN.Load()
	}
	st := &e.claims.stripes[stripeIdx]
	st.mu.Lock()
	if len(st.slots) == 0 {
		st.mu.Unlock()
		return 0, ErrEngineClosed
	}
	if sweepNowMS > 0 {
		st.sweepAllExpiredLocked(sweepNowMS)
	}
	live := int(st.liveCount.Load())
	if live*2 <= len(st.slots) {
		avail := len(st.slots) - live
		st.mu.Unlock()
		return avail, nil
	}
	target := live / 2
	if target < 1 {
		target = 1
	}
	cands := make([]spilledClaimEntry, 0, target)
	var maxLSN uint64
	cur := st.fifoHead
	for cur != NilSlot && len(cands) < target {
		ent := &st.slots[cur]
		if ent.occupied && !ent.released && (sweepNowMS == 0 || sweepNowMS < ent.expiresAtMS) && (!commitTracking || ent.walLSN <= committedLSN) {
			ent.spilling = true
			if ent.walLSN > maxLSN {
				maxLSN = ent.walLSN
			}
			cands = append(cands, spilledClaimEntry{
				Key:         ent.keyDigest,
				Token:       ent.token,
				ExpiresAtMS: ent.expiresAtMS,
				IsReleased:  false,
			})
		}
		if ent.fifoNext == 0 {
			break
		}
		cur = ent.fifoNext - 1
	}
	st.mu.Unlock()

	for i := range e.claims.stripes {
		if i == stripeIdx {
			continue
		}
		ost := &e.claims.stripes[i]
		if int(ost.liveCount.Load())*10 <= len(ost.slots)*7 {
			continue
		}
		ost.mu.Lock()
		if len(ost.slots) > 0 {
			if sweepNowMS > 0 {
				ost.sweepAllExpiredLocked(sweepNowMS)
			}
			oLive := int(ost.liveCount.Load())
			if oLive*10 > len(ost.slots)*7 {
				drain := oLive - len(ost.slots)/2
				if drain < 1 {
					drain = 1
				}
				taken := 0
				ocur := ost.fifoHead
				for ocur != NilSlot && taken < drain {
					ent := &ost.slots[ocur]
					if ent.occupied && !ent.released && (sweepNowMS == 0 || sweepNowMS < ent.expiresAtMS) && (!commitTracking || ent.walLSN <= committedLSN) {
						ent.spilling = true
						if ent.walLSN > maxLSN {
							maxLSN = ent.walLSN
						}
						cands = append(cands, spilledClaimEntry{
							Key:         ent.keyDigest,
							Token:       ent.token,
							ExpiresAtMS: ent.expiresAtMS,
							IsReleased:  false,
						})
						taken++
					}
					if ent.fifoNext == 0 {
						break
					}
					ocur = ent.fifoNext - 1
				}
			}
		}
		ost.mu.Unlock()
	}

	if len(cands) == 0 {
		return 0, nil
	}
	if commitTracking {
		if err := e.persistCommittedBeforeAuxWrite(maxLSN, committedLSN); err != nil {
			e.rollbackSpillingClaims(cands)
			return 0, err
		}
	}
	_, removedTarget, err := e.commitSpilledClaimsLocked(cands, st)
	if err != nil {
		return 0, err
	}
	if maxLSN > 0 {
		advanceAtomicMax(&e.auxSpillMaxLSN, maxLSN)
	}
	if removedTarget == 0 {
		st.mu.Lock()
		if len(st.slots) > 0 {
			removedTarget = len(st.slots) - int(st.liveCount.Load())
		}
		st.mu.Unlock()
	}
	return removedTarget, nil
}

// commitSpilledClaimsLocked persists cands (whose hot slots were previously
// marked spilling=true) to e.auxSpill and reconciles any concurrent Release or
// re-claim that occurred while SpillClaims was in flight.
//
// Any slot that was released during SpillClaims stays pinned in hot claimStore
// (with released=true, so ClaimFinalization immediately overwrites it in RAM
// without consulting auxSpill) until the IsReleased:true override segment is
// durably persisted, eliminating the window where a released claim could be
// observed as held on disk. Caller must hold e.auxSpillMu.Lock().
func (e *Engine) rollbackSpillingClaims(cands []spilledClaimEntry) {
	var failedOverrides []spilledClaimEntry
	for _, cand := range cands {
		cst := e.claims.stripeFor(cand.Key)
		cst.mu.Lock()
		retainOverride := false
		clearSpillingRelease := false
		if !e.claims.closed.Load() && len(cst.slots) > 0 {
			if slot := cst.findSlotLocked(cand.Key); slot != NilSlot {
				cur := &cst.slots[slot]
				if cur.occupied && cur.keyDigest == cand.Key {
					if cur.token == cand.Token {
						cur.spilling = false
						if cur.released && !cur.spilling && cur.overridePending == 0 {
							if cur.everSpilled && e.auxSpill != nil {
								// An earlier spill already persisted this token to
								// auxSpill; keep the slot pinned and retain an
								// IsReleased:true override until drained.
								retainOverride = true
							} else {
								cst.freeSlotLocked(slot)
								clearSpillingRelease = true
							}
						}
					} else {
						if cur.overridePending > 0 {
							cur.overridePending--
						}
						if cur.released && !cur.spilling && cur.overridePending == 0 && !cur.everSpilled {
							cst.freeSlotLocked(slot)
						}
						if e.auxSpill != nil && e.auxSpill.MayContainClaim(cand.Key, 0) {
							retainOverride = true
						} else {
							clearSpillingRelease = true
						}
					}
				}
			} else if e.auxSpill != nil && e.auxSpill.MayContainClaim(cand.Key, 0) {
				retainOverride = true
			} else {
				clearSpillingRelease = true
			}
		} else {
			clearSpillingRelease = true
		}
		cst.mu.Unlock()
		if retainOverride {
			failedOverrides = append(failedOverrides, spilledClaimEntry{
				Key:         cand.Key,
				Token:       cand.Token,
				ExpiresAtMS: cand.ExpiresAtMS,
				IsReleased:  true,
			})
		} else if clearSpillingRelease {
			e.clearSpillingClaimRelease(cand.Key, cand.Token)
		}
	}
	if len(failedOverrides) > 0 {
		e.retainFailedClaimReleaseOverrides(failedOverrides)
	}
}

func (e *Engine) commitSpilledClaimsLocked(cands []spilledClaimEntry, trackStripe *claimStripe) (removed int, removedInTrack int, err error) {
	if len(cands) == 0 {
		return 0, 0, nil
	}
	if err := e.auxSpill.SpillClaims(cands); err != nil {
		e.rollbackSpillingClaims(cands)
		return 0, 0, err
	}

	var releasedOverrides []spilledClaimEntry
	for _, cand := range cands {
		cst := e.claims.stripeFor(cand.Key)
		cst.mu.Lock()
		needOverride := true
		if len(cst.slots) > 0 {
			if slot := cst.findSlotLocked(cand.Key); slot != NilSlot {
				cur := &cst.slots[slot]
				if cur.occupied && cur.keyDigest == cand.Key {
					if cur.token == cand.Token && !cur.released {
						// a claim with releasePending stays hot, so its release
						// writes IsReleased to the aux spill store after commit.
						if cur.expiresAtMS == cand.ExpiresAtMS && !cur.releasePending {
							cst.freeSlotLocked(slot)
							removed++
							if cst == trackStripe {
								removedInTrack++
							}
						} else {
							// Claim was renewed to a later expiry while spilling:
							// keep the renewed entry hot in RAM and mark it
							// everSpilled so a future Release emits an
							// IsReleased override without invalidating the
							// active claim token in auxSpill.
							cur.spilling = false
							cur.everSpilled = true
						}
						needOverride = false
					} else if cur.token == cand.Token {
						cur.spilling = false
						cur.overridePending++
					}
					// If cur.token != cand.Token, ClaimFinalization already
					// transferred spilling into overridePending++ when it
					// replaced cand.Token.
				}
			}
		}
		cst.mu.Unlock()
		if !needOverride {
			continue
		}
		// Slot was released while spilling, replaced by a newer claim token,
		// or already freed: emit an IsReleased:true override for cand.Token
		// before freeing any pinned released=true slot.
		releasedOverrides = append(releasedOverrides, spilledClaimEntry{
			Key:         cand.Key,
			Token:       cand.Token,
			ExpiresAtMS: cand.ExpiresAtMS,
			IsReleased:  true,
		})
	}

	if len(releasedOverrides) > 0 {
		maxRelLSN := e.maxSpillingClaimReleaseLSN(releasedOverrides)
		var ovErr error
		if e.commitTrackingEnabled.Load() && maxRelLSN > 0 {
			ovErr = e.persistCommittedBeforeAuxWrite(maxRelLSN, e.committedLSN.Load())
		}
		if ovErr == nil {
			ovErr = e.auxSpill.SpillClaims(releasedOverrides)
		}
		if ovErr != nil {
			e.retainFailedClaimReleaseOverrides(releasedOverrides)
			for _, ov := range releasedOverrides {
				cst := e.claims.stripeFor(ov.Key)
				cst.mu.Lock()
				if len(cst.slots) > 0 {
					if slot := cst.findSlotLocked(ov.Key); slot != NilSlot {
						cur := &cst.slots[slot]
						if cur.occupied && cur.keyDigest == ov.Key {
							if cur.overridePending > 0 {
								cur.overridePending--
							}
							if cur.token == ov.Token {
								cur.spilling = false
								cur.everSpilled = true
							} else if cur.released && !cur.spilling && cur.overridePending == 0 && !cur.everSpilled {
								cst.freeSlotLocked(slot)
								removed++
								if cst == trackStripe {
									removedInTrack++
								}
							}
						}
					}
				}
				cst.mu.Unlock()
			}
			return removed, removedInTrack, ovErr
		}
		if maxRelLSN > 0 {
			advanceAtomicMax(&e.auxSpillMaxLSN, maxRelLSN)
		}
		e.clearSpillingClaimReleases(releasedOverrides)
		for _, ov := range releasedOverrides {
			cst := e.claims.stripeFor(ov.Key)
			cst.mu.Lock()
			if len(cst.slots) > 0 {
				if slot := cst.findSlotLocked(ov.Key); slot != NilSlot {
					cur := &cst.slots[slot]
					if cur.occupied && cur.keyDigest == ov.Key {
						if cur.overridePending > 0 {
							cur.overridePending--
						}
						if cur.released && !cur.spilling && cur.overridePending == 0 && (cur.token == ov.Token || !cur.everSpilled) {
							cst.freeSlotLocked(slot)
							removed++
							if cst == trackStripe {
								removedInTrack++
							}
						}
					}
				}
			}
			cst.mu.Unlock()
		}
	}
	return removed, removedInTrack, nil
}

// restoreIdemWithSpill restores an idempotency entry into e.idem during
// recovery, spilling the target stripe to e.auxSpill on demand if full.
func (e *Engine) restoreIdemWithSpill(ik idemKey, runID ulid.ULID, isTombstone bool, expiresAtMS int64, walLSN uint64, recordNowMS int64) error {
	for {
		err := e.idem.restoreKeyWithLSN(ik, runID, isTombstone, expiresAtMS, walLSN, recordNowMS)
		if !errors.Is(err, ErrIdemFull) || e.auxSpill == nil {
			return err
		}
		spilled, sErr := e.spillIdemStripeAt(auxStripeIndex(ik), 0)
		if sErr != nil {
			return sErr
		}
		if spilled == 0 {
			return err
		}
	}
}

// restoreDeleteTombstoneWithSpill writes a tombstone recorded in RecDeleteRun.
// the live Delete wrote it only where the key was free or already pointed at
// runID, so an entry of another run found here is replaced.  without that the
// key points at a different run after recovery than before the crash.
func (e *Engine) restoreDeleteTombstoneWithSpill(ik idemKey, runID ulid.ULID, expiresAtMS int64, walLSN uint64, recordNowMS int64) error {
	st := e.idem.stripeForKey(ik)
	st.mu.Lock()
	if len(st.slots) > 0 {
		if slot := st.findSlotLocked(ik); slot != NilSlot && st.slots[slot].runID != runID {
			st.freeSlotLocked(slot)
		}
	}
	st.mu.Unlock()
	return e.restoreIdemWithSpill(ik, runID, true, expiresAtMS, walLSN, recordNowMS)
}

// replayClaimWithSpill restores a finalization claim into e.claims during WAL
// recovery, spilling the target stripe to e.auxSpill on demand if full.
func (e *Engine) replayClaimWithSpill(ck claimKey, token uint64, expiresAtMS int64, walLSN uint64) error {
	_, err := e.replayClaimWithSpillChecked(ck, token, expiresAtMS, walLSN)
	return err
}

func (e *Engine) replayClaimWithSpillChecked(ck claimKey, token uint64, expiresAtMS int64, walLSN uint64) (deferred bool, err error) {
	// follower apply applies only committed records.  a restart and a rebuild
	// also replay records above the commit point.
	commitLSN := uint64(math.MaxUint64)
	if e.inWALRecovery.Load() && e.commitTrackingEnabled.Load() {
		commitLSN = e.committedLSN.Load()
		// An uncommitted re-claim with a new token (for example after an
		// uncommitted release of an older committed claim) must not overwrite
		// the committed hot claim or its walLSN before it commits. Defer it in
		// WAL order behind the pending release so snapshots and WAL reclaim
		// continue to see the committed claim until this record commits.
		if walLSN > commitLSN && (e.claims.hasDifferentLiveToken(ck, token) || e.hasAwaitingClaimOpBefore(ck, walLSN)) {
			e.awaitClaimReplayCommit(ck, token, expiresAtMS, walLSN)
			return true, nil
		}
	} else if e.hasAwaitingClaimOpBefore(ck, walLSN) {
		e.awaitClaimReplayCommit(ck, token, expiresAtMS, walLSN)
		return true, nil
	}
	for {
		err := e.claims.replayClaim(ck, token, expiresAtMS, walLSN, commitLSN)
		if err == nil && e.auxSpill != nil && e.auxSpill.MayContainClaim(ck, 0) {
			// a snapshot flush can have written this claim to the aux spill
			// store.  without everSpilled, a release frees only the hot claim.
			st := e.claims.stripeFor(ck)
			st.mu.Lock()
			if slot := st.findSlotLocked(ck); slot != NilSlot && st.slots[slot].token == token {
				st.slots[slot].everSpilled = true
			}
			st.mu.Unlock()
		}
		if !errors.Is(err, ErrClaimFull) || e.auxSpill == nil {
			return false, err
		}
		spilled, sErr := e.spillClaimStripeAt(auxStripeIndex(ck), 0)
		if sErr != nil {
			return false, sErr
		}
		if spilled == 0 {
			return false, err
		}
	}
}

// maybeSealIdleColdBlock seals the active cold write-block if it has remained
// open for at least flushAgeSec so sparse/idle blocks become eligible for
// defragmentation and reclamation.
func (e *Engine) maybeSealIdleColdBlock() error {
	if e.cold == nil || e.snapshotInstalling.Load() {
		return nil
	}
	cst := e.cold.Stats()
	if cst.ActiveBlockID == 0 {
		e.coldActiveMu.Lock()
		e.coldActiveBlockID = 0
		e.coldActiveFirstSeenSec = 0
		e.coldActiveMu.Unlock()
		return nil
	}
	nowSec := e.nowSec()
	shouldSeal := false
	e.coldActiveMu.Lock()
	if e.coldActiveBlockID != cst.ActiveBlockID {
		e.coldActiveBlockID = cst.ActiveBlockID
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
	if e.coldActiveBlockID == cst.ActiveBlockID {
		e.coldActiveBlockID = 0
		e.coldActiveFirstSeenSec = 0
	}
	e.coldActiveMu.Unlock()
	return nil
}

// FlushTombstones persists all buffered cold-delete tombstones to the cold
// store with Fdatasync and releases their WAL checkpoint pins.
func (e *Engine) FlushTombstones() error {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.snapshotInstalling.Load() {
		return nil
	}
	return e.flushColdTombstonesUnlocked(true)
}

// flushColdTombstonesUnlocked writes the queued cold tombstones whose WAL
// record is durable.  with flushWAL it first makes every staged WAL record
// durable, so it writes every queued tombstone.
func (e *Engine) flushColdTombstonesUnlocked(flushWAL bool) error {
	if e.cold == nil {
		return nil
	}
	if err := e.queueCommittedColdDeletesLocked(); err != nil {
		return err
	}
	var (
		durableLSN uint64
		hasWAL     bool
	)
	if e.wal != nil {
		if flushWAL {
			if err := e.wal.Flush(); err != nil {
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

	if hasWAL && e.commitTrackingEnabled.Load() && durableLSN > 0 && (len(queuedSnap) > 0 || e.cold.PendingTombstones() > 0) {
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
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.cold == nil {
		return ErrColdNotConfigured
	}
	if err := e.flushColdTombstonesUnlocked(true); err != nil {
		return err
	}
	if e.wal != nil {
		return e.cold.SealActiveBlockUpTo(e.coldTombstoneDurableLSN())
	}
	return e.cold.SealActiveBlock()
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
	defer close(done)

	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.snapshotInstalling.Load() || e.fenced.Load() || e.cold == nil || e.cold.Halted() {
		return
	}
	err := e.flushColdTombstonesUnlocked(e.cold.PendingTombstones() >= coldTombHardCap)
	if err == nil {
		_, err = e.cold.RecycleFreedBlocks()
	}
	e.reportMaintErr(err)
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
		if e.commitTrackingEnabled.Load() && rc.lsn > e.committedLSN.Load() {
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
// CAS-updating relocated runs' ColdLoc in RunIndex without holding cold.Store
// locks across sprig locks.
func (e *Engine) DefragStep() (cold.DefragResult, error) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return cold.DefragResult{}, ErrEngineClosed
	}
	if e.cold == nil {
		return cold.DefragResult{}, ErrColdNotConfigured
	}
	if e.snapshotInstalling.Load() {
		return cold.DefragResult{}, nil
	}
	cb := cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, gen uint32, oldLoc cold.ColdLoc) bool {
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
			// committing ent.ColdLoc.
			live := found && ent.IsLive() && (ent.ColdLoc == uint64(oldLoc) || (ent.TierState == TierFlushing && (sp.syncMeta[slot].coldBlockVer() == gen || ent.Generation == gen)))
			var delLSN uint64
			if !live && found && ent.TierState == TierTombstone && sp.syncMeta[slot].coldTombState() == coldTombPending {
				delLSN = sp.syncMeta[slot].DeleteLSN
			}
			sp.mu.RUnlock()
			if live {
				return true
			}
			// a Delete or Migrate above the commit point replaced this cold
			// record.  the committed state reads the record until that WAL
			// record commits, and a snapshot or a truncate then needs it.
			if e.coldDeleteAwaitingCommitFor(runID, oldLoc) {
				return true
			}
			// a crash rolls back a Delete or Migrate whose WAL record is not
			// durable, and the run then needs its cold records again.
			delLSN = max(delLSN, e.maxUnpersistedColdDeleteLSN(runID))
			return e.wal != nil && delLSN > e.coldTombstoneDurableLSN()
		},
		LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
			sp, bi, ok := e.index.tryRLockSprig(runID)
			if !ok {
				return 0, 0, false
			}
			slot, ent, found := sp.findLocked(bi, runID)
			if !found || !ent.IsLive() || ent.ColdLoc == 0 {
				sp.mu.RUnlock()
				return 0, 0, false
			}
			loc := cold.ColdLoc(ent.ColdLoc)
			ver := sp.syncMeta[slot].coldBlockVer()
			if ver == 0 {
				ver = ent.Generation
			}
			sp.mu.RUnlock()
			return loc, ver, true
		},
		Relocate: func(runID ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
			sp, bi, ok := e.index.tryLockSprig(runID)
			if !ok {
				return false
			}
			_, ent, found := sp.findLocked(bi, runID)
			// Never mutate ent.ColdLoc while FlushRun is in-flight (TierFlushing).
			if !found || !ent.IsLive() || ent.TierState == TierFlushing || ent.ColdLoc != uint64(oldLoc) {
				sp.mu.Unlock()
				return false
			}
			ent.ColdLoc = uint64(newLoc)
			sp.mu.Unlock()
			return true
		},
		IsTombstoneNeeded: func(runID ulid.ULID, gen uint32) bool {
			// Authoritative check: never drop a tombstone while ANY non-recycled
			// block on disk still holds ANY generation of runID (covers normal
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
			needed := found && ent.TierState == TierTombstone &&
				max(ent.Generation, sp.syncMeta[slot].coldBlockVer()) >= gen &&
				sp.syncMeta[slot].coldTombState() == coldTombPending
			sp.mu.RUnlock()
			return needed
		},
	}
	return e.cold.DefragOneBlock(cb)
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

// --- Per-Block Safe Tombstone GC ---

type unpersistedColdDelete struct {
	lsn    uint64
	gen    uint32
	queued bool
}

// coldDeleteAwaitingCommit is the cold delete of the cold record at loc.  the
// cold store stays unchanged until the WAL record at lsn commits.
type coldDeleteAwaitingCommit struct {
	gen uint32
	loc cold.ColdLoc
	lsn uint64
}

// deferColdDeleteUntilCommit records a cold delete for
// queueCommittedColdDeletesLocked.  a run can have more than one waiting cold
// delete, one for each cold record that a Delete or Migrate replaced.
func (e *Engine) deferColdDeleteUntilCommit(runID ulid.ULID, gen uint32, loc cold.ColdLoc, lsn uint64) {
	e.tombMu.Lock()
	defer e.tombMu.Unlock()
	if e.coldDeletesAwaitingCommit == nil {
		e.coldDeletesAwaitingCommit = make(map[ulid.ULID][]coldDeleteAwaitingCommit)
	}
	e.coldDeletesAwaitingCommit[runID] = append(e.coldDeletesAwaitingCommit[runID], coldDeleteAwaitingCommit{
		gen: gen,
		loc: loc,
		lsn: lsn,
	})
}

// coldDeleteAwaitingCommitFor reports whether a cold delete of the record at
// loc waits for its WAL record to commit.
func (e *Engine) coldDeleteAwaitingCommitFor(runID ulid.ULID, loc cold.ColdLoc) bool {
	e.tombMu.Lock()
	defer e.tombMu.Unlock()
	for _, del := range e.coldDeletesAwaitingCommit[runID] {
		if del.loc == loc {
			return true
		}
	}
	return false
}

// queueCommittedColdDeletesLocked queues in the cold store each waiting cold
// delete whose WAL record committed.  the caller holds lifecycleMu.  while it
// runs, inFlightColdDeletes keeps FlushDirtyForSnapshot from sealing a
// snapshot without these tombstones.
func (e *Engine) queueCommittedColdDeletesLocked() error {
	commitTracking := e.commitTrackingEnabled.Load()
	committed := e.committedLSN.Load()
	type readyDelete struct {
		runID ulid.ULID
		del   coldDeleteAwaitingCommit
	}
	var ready []readyDelete
	e.tombMu.Lock()
	for runID, dels := range e.coldDeletesAwaitingCommit {
		waiting := dels[:0]
		for _, del := range dels {
			if commitTracking && del.lsn > committed {
				waiting = append(waiting, del)
				continue
			}
			ready = append(ready, readyDelete{
				runID: runID,
				del:   del,
			})
		}
		if len(waiting) == 0 {
			delete(e.coldDeletesAwaitingCommit, runID)
		} else {
			e.coldDeletesAwaitingCommit[runID] = waiting
		}
	}
	if len(ready) > 0 {
		e.inFlightColdDeletes.Add(1)
	}
	e.tombMu.Unlock()
	if len(ready) == 0 {
		return nil
	}
	defer func() {
		e.inFlightColdDeletes.Add(-1)
		e.notifyColdDeleteDone()
	}()

	for i, r := range ready {
		_, flushed, err := e.cold.DeleteRunWithLSN(r.runID, r.del.gen, r.del.loc, r.del.lsn)
		if len(flushed) > 0 {
			if maxTombLSN := e.clearFlushedColdDeletes(flushed); maxTombLSN > 0 {
				advanceAtomicMax(&e.coldMaxFlushedLSN, maxTombLSN)
			}
		}
		if err != nil {
			// the next pass tries the remaining deletes again.  their WAL pins
			// in unpersistedColdDeletes stay until then.
			e.tombMu.Lock()
			if e.coldDeletesAwaitingCommit == nil {
				e.coldDeletesAwaitingCommit = make(map[ulid.ULID][]coldDeleteAwaitingCommit)
			}
			for _, rest := range ready[i:] {
				e.coldDeletesAwaitingCommit[rest.runID] = append(e.coldDeletesAwaitingCommit[rest.runID], rest.del)
			}
			e.tombMu.Unlock()
			return err
		}
		e.markQueuedColdDelete(r.runID, r.del.gen)
		if sp, bi, ok := e.index.tryLockSprig(r.runID); ok {
			if slot, ent, found := sp.findLocked(bi, r.runID); found && ent.TierState == TierTombstone &&
				(sp.syncMeta[slot].DeleteLSN == r.del.lsn || max(ent.Generation, sp.syncMeta[slot].coldBlockVer()) == r.del.gen) {
				sp.syncMeta[slot].setColdTombState(coldTombRecorded)
			}
			sp.mu.Unlock()
		}
	}
	return nil
}

type runIdemInfo struct {
	localKeys       []statestore.Key128
	prevLocalKeys   []statestore.Key128
	globalKey       *statestore.GlobalKeyRef
	prevGlobalKeys  []statestore.GlobalKeyRef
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
// tombstone for (runID, >=gen) is durably flushed. Safe to call while holding
// sp.mu (canonical lock order sp.mu -> tombMu).
func (e *Engine) recordUnpersistedColdDelete(runID ulid.ULID, lsn uint64, gen uint32) {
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
			e.tombMu.Unlock()
			return
		}
	}
	e.unpersistedColdDeletes[runID] = append(dels, unpersistedColdDelete{lsn: lsn, gen: gen})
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
// and idemStore + auxSpillStore own 24h idempotency tombstones, so RunIndex
// tombstone slots never need to stay pinned by WAL retention or cold blocks;
// only an explicit user hook or an in-flight Delete (coldTombPending) pins a
// RunIndex tombstone slot.
//
// Called while sp.mu.Lock() is held.
func (e *Engine) canReclaimTombstone(slotIdx uint32, ent *RunIndexEntry) bool {
	if e.userCanReclaimTomb != nil && !e.userCanReclaimTomb(slotIdx, ent) {
		return false
	}

	var sm SlotSyncMeta
	if spPtr := e.index.sprigs.Load(); spPtr != nil {
		sprigs := *spPtr
		si := e.index.SprigFor(ent.RunID)
		if int(slotIdx) < len(sprigs[si].syncMeta) {
			sm = sprigs[si].syncMeta[slotIdx]
		}
	}

	if sm.coldTombState() == coldTombPending {
		return false
	}
	// until the Delete commits, this tombstone keeps the WAL from the run's
	// FirstUnflushedLSN in checkpointLSNUnlocked.
	if sm.FirstUnflushedLSN > 0 && sm.DeleteLSN > e.committedLSN.Load() {
		return false
	}

	return true
}

// --- Cold Wakeup (TierCold -> TierColdWithHotDelta) ---

func (e *Engine) materializeColdDeltaHeadLocked(cm *decodedColdMeta, deferBytes []byte, hint uint32) (SlabHandle, []byte, error) {
	headH, headChunk, err := e.alloc.AllocClassHint(0, hint)
	if err != nil {
		return InvalidHandle, nil, err
	}

	hdr := hotRunHeader{
		Flags:           (cm.HdrFlags &^ (hdrFlagColdDelta | hdrFlagColdHasStepInputs)) | hdrFlagColdDelta,
		RunID:           cm.RunID,
		FunctionID:      cm.FunctionID,
		AppID:           cm.AppID,
		EnvID:           cm.EnvID,
		AccountID:       cm.AccountID,
		FunctionVersion: cm.FunctionVersion,
		RequestVersion:  cm.RequestVersion,
		MetadataSize:    cm.MetadataSize,
		StartedAtMS:     cm.StartedAtMS,
		ScheduledAtMS:   cm.ScheduledAtMS,
		EventSize:       cm.EventSize,
		StateSize:       cm.StateSize,
		StepCount:       cm.StepCount,
		DeferAggBytes:   cm.DeferAggBytes,
		DeferCount:      cm.DeferCount,
		PendingCount:    cm.PendingCount,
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
			mh, err := writeBlobChain(e.alloc, cm.MetaAux, hint)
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
			ph, err := writeBlobChain(e.alloc, cm.Pending, hint)
			if err != nil {
				return abort(err)
			}
			hdr.PendingHandle = ph
		}
	}

	if len(cm.Inbox) > 0 {
		ih, err := writeBlobChain(e.alloc, cm.Inbox, hint)
		if err != nil {
			return abort(err)
		}
		hdr.InboxHandle = ih
	}

	if len(deferBytes) > 0 {
		coldDefs, err := decodeColdDefers(deferBytes)
		if err != nil {
			return abort(err)
		}
		if len(coldDefs) > 0 {
			stored := make([]storedDefer, 0, len(coldDefs))
			var agg uint64
			for _, cd := range coldDefs {
				var inH SlabHandle
				if len(cd.Input) > 0 {
					inH, err = writeBlobChain(e.alloc, cd.Input, hint)
					if err != nil {
						for _, prev := range stored {
							freeChunkChain(e.alloc, prev.InputHandle, hint)
						}
						return abort(err)
					}
					agg += uint64(len(cd.Input))
				}
				stored = append(stored, storedDefer{
					FnSlug:         cd.FnSlug,
					HashedID:       cd.HashedID,
					ScheduleStatus: cd.ScheduleStatus,
					InputLen:       uint32(len(cd.Input)),
					InputHandle:    inH,
					HasMeta:        cd.HasMeta,
					Meta:           cd.Meta,
				})
			}
			encDef, err := encodeStoredDefers(stored)
			if err != nil {
				for _, prev := range stored {
					freeChunkChain(e.alloc, prev.InputHandle, hint)
				}
				return abort(err)
			}
			dh, err := writeBlobChain(e.alloc, encDef, hint)
			if err != nil {
				for _, prev := range stored {
					freeChunkChain(e.alloc, prev.InputHandle, hint)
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
		if err = e.waitSnapshotWritePause(ctx, rc, hint); err != nil {
			return nil, NilSlot, nil, InvalidHandle, nil, 0, false, err
		}
		var bi uint32
		var ok bool
		sp, bi, ok = e.index.tryLockSprig(runID)
		if !ok {
			return nil, NilSlot, nil, InvalidHandle, nil, 0, false, ErrEngineClosed
		}
		var found bool
		slot, ent, found = sp.findLocked(bi, runID)
		if !found || !ent.IsLive() {
			sp.mu.Unlock()
			return nil, NilSlot, nil, InvalidHandle, nil, 0, false, nil
		}

		switch ent.TierState {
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
			return sp, slot, ent, headH, headChunk, cold.ColdLoc(ent.ColdLoc), true, nil

		case TierFlushing:
			epoch := e.flushEpoch.Load()
			sp.mu.Unlock()
			e.waitFlushEpoch(epoch)
			continue

		case TierCold:
			loc := cold.ColdLoc(ent.ColdLoc)
			gen := ent.Generation
			hasDefers := ent.DeferCount > 0
			sp.mu.Unlock()

			if e.cold == nil {
				return nil, NilSlot, nil, InvalidHandle, nil, 0, false, ErrColdNotConfigured
			}
			rawMeta, rErr := e.coldReadMetadata(loc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					continue
				}
				return nil, NilSlot, nil, InvalidHandle, nil, 0, false, rErr
			}
			cm, dErr := decodeColdMetaBytes(rawMeta.MetaBytes)
			if dErr != nil {
				return nil, NilSlot, nil, InvalidHandle, nil, 0, false, dErr
			}
			var deferBytes []byte
			if hasDefers || cm.DeferCount > 0 {
				deferBytes, rErr = e.coldReadDefers(loc)
				if rErr != nil {
					if errors.Is(rErr, cold.ErrInvalidColdLoc) {
						continue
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
				sp.mu.Unlock()
				return nil, NilSlot, nil, InvalidHandle, nil, 0, false, nil
			}
			if ent.TierState == TierCold && ent.ColdLoc == uint64(loc) && ent.Generation == gen {
				headH, headChunk, err = e.materializeColdDeltaHeadLocked(cm, deferBytes, hint)
				if err != nil {
					sp.mu.Unlock()
					return nil, NilSlot, nil, InvalidHandle, nil, 0, false, err
				}
				ent.HotHandle = uint64(headH)
				ent.TierState = TierColdWithHotDelta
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

func (e *Engine) loadColdMetadata(loc cold.ColdLoc, omitStackAndMetrics bool) (statev2.Metadata, error) {
	if e.cold == nil {
		return statev2.Metadata{}, ErrColdNotConfigured
	}
	rawMeta, err := e.coldReadMetadata(loc)
	if err != nil {
		return statev2.Metadata{}, err
	}
	cm, err := decodeColdMetaBytes(rawMeta.MetaBytes)
	if err != nil {
		return statev2.Metadata{}, err
	}
	if omitStackAndMetrics {
		return coldMetaToStateV2Metadata(cm, nil, true)
	}
	if cm.ColdFlags&coldMetaFlagInlineStack != 0 {
		return coldMetaToStateV2Metadata(cm, cm.InlineStack, false)
	}
	stack, err := e.coldReadStack(loc)
	if err != nil {
		return statev2.Metadata{}, err
	}
	return coldMetaToStateV2Metadata(cm, stack, false)
}

func (e *Engine) loadColdBaseStack(loc cold.ColdLoc) ([]string, error) {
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
	if cm.ColdFlags&coldMetaFlagInlineStack != 0 {
		if cm.InlineStack == nil {
			return []string{}, nil
		}
		return cm.InlineStack, nil
	}
	stack, err := e.coldReadStack(loc)
	if err != nil {
		return nil, err
	}
	if stack == nil {
		return []string{}, nil
	}
	return stack, nil
}

func (e *Engine) loadColdEvents(loc cold.ColdLoc) ([]json.RawMessage, error) {
	if e.cold == nil {
		return nil, ErrColdNotConfigured
	}
	run, err := e.coldReadRun(loc)
	if err != nil {
		return nil, err
	}
	return decodeEvents(run.EventsBytes)
}

func (e *Engine) loadColdStepInputs(loc cold.ColdLoc) (map[string]json.RawMessage, error) {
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
		return map[string]json.RawMessage{}, nil
	}
	rawStepIn, err := e.coldReadStepInputs(loc)
	if err != nil {
		return nil, err
	}
	if len(rawStepIn) == 0 {
		return map[string]json.RawMessage{}, nil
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

func mergeColdRunStepsInto(run *cold.ColdRunData, dst map[string]json.RawMessage) error {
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

func (e *Engine) loadColdSteps(loc cold.ColdLoc) (map[string]json.RawMessage, error) {
	if e.cold == nil {
		return nil, ErrColdNotConfigured
	}
	run, err := e.coldReadRun(loc)
	if err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(run.Steps))
	if err := mergeColdRunStepsInto(run, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (e *Engine) loadColdStepsWithIDs(loc cold.ColdLoc, stepIDs []string) (map[string]json.RawMessage, error) {
	if e.cold == nil {
		return nil, ErrColdNotConfigured
	}
	out := make(map[string]json.RawMessage)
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

func (e *Engine) loadColdPending(loc cold.ColdLoc) ([]string, error) {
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
	if len(cm.Pending) == 0 {
		return []string{}, nil
	}
	return decodePendingSet(cm.Pending)
}

func (e *Engine) loadColdDefers(loc cold.ColdLoc) (map[string]statev2.Defer, error) {
	if e.cold == nil {
		return nil, ErrColdNotConfigured
	}
	buf, err := e.coldReadDefers(loc)
	if err != nil {
		return nil, err
	}
	out := make(map[string]statev2.Defer)
	if len(buf) == 0 {
		return out, nil
	}
	entries, err := decodeColdDefers(buf)
	if err != nil {
		return nil, err
	}
	for _, cd := range entries {
		var input json.RawMessage
		if len(cd.Input) > 0 {
			input = append([]byte(nil), cd.Input...)
		}
		var meta json.RawMessage
		if cd.HasMeta && len(cd.Meta) > 0 {
			meta = append([]byte(nil), cd.Meta...)
		}
		out[cd.HashedID] = statev2.Defer{
			FnSlug:         cd.FnSlug,
			HashedID:       cd.HashedID,
			ScheduleStatus: cd.ScheduleStatus,
			Input:          input,
			Meta:           meta,
		}
	}
	return out, nil
}

func (e *Engine) loadColdDefersMeta(loc cold.ColdLoc) (map[string]statev2.DeferMeta, error) {
	if e.cold == nil {
		return nil, ErrColdNotConfigured
	}
	buf, err := e.coldReadDefers(loc)
	if err != nil {
		return nil, err
	}
	out := make(map[string]statev2.DeferMeta)
	if len(buf) == 0 {
		return out, nil
	}
	entries, err := decodeColdDefers(buf)
	if err != nil {
		return nil, err
	}
	for _, cd := range entries {
		var meta json.RawMessage
		if cd.HasMeta && len(cd.Meta) > 0 {
			meta = append([]byte(nil), cd.Meta...)
		}
		out[cd.HashedID] = statev2.DeferMeta{
			FnSlug:         cd.FnSlug,
			HashedID:       cd.HashedID,
			ScheduleStatus: cd.ScheduleStatus,
			Meta:           meta,
		}
	}
	return out, nil
}

func storedInboxToWaitSet(ist *storedInboxState) statev2.InboxWaitSet {
	var waits []statev2.InboxWait
	if len(ist.Waits) > 0 {
		waits = make([]statev2.InboxWait, 0, len(ist.Waits))
		for _, w := range ist.Waits {
			waits = append(waits, cloneInboxWait(w))
		}
		sort.Slice(waits, func(i, j int) bool { return waits[i].Inbox < waits[j].Inbox })
	}

	var closed []string
	if len(ist.Closed) > 0 {
		closed = make([]string, 0, len(ist.Closed))
		for inbox := range ist.Closed {
			closed = append(closed, inbox)
		}
		sort.Strings(closed)
	}

	var answered []statev2.InboxAnswer
	if len(ist.Answered) > 0 {
		answered = make([]statev2.InboxAnswer, 0, len(ist.Answered))
		for _, a := range ist.Answered {
			answered = append(answered, a)
		}
		sort.Slice(answered, func(i, j int) bool {
			if answered[i].Inbox != answered[j].Inbox {
				return answered[i].Inbox < answered[j].Inbox
			}
			return answered[i].WaitID < answered[j].WaitID
		})
	}

	return statev2.InboxWaitSet{
		Waits:    waits,
		Closed:   closed,
		Answered: answered,
	}
}

func (e *Engine) loadColdInboxWaits(loc cold.ColdLoc) (statev2.InboxWaitSet, error) {
	if e.cold == nil {
		return statev2.InboxWaitSet{}, ErrColdNotConfigured
	}
	rawMeta, err := e.coldReadMetadata(loc)
	if err != nil {
		return statev2.InboxWaitSet{}, err
	}
	cm, err := decodeColdMetaBytes(rawMeta.MetaBytes)
	if err != nil {
		return statev2.InboxWaitSet{}, err
	}
	if len(cm.Inbox) == 0 {
		return statev2.InboxWaitSet{}, nil
	}
	ist, err := decodeInboxState(cm.Inbox)
	if err != nil {
		return statev2.InboxWaitSet{}, err
	}
	return storedInboxToWaitSet(ist), nil
}

func (e *Engine) loadColdState(loc cold.ColdLoc) (statev2.State, error) {
	if e.cold == nil {
		return statev2.State{}, ErrColdNotConfigured
	}
	run, err := e.coldReadRun(loc)
	if err != nil {
		return statev2.State{}, err
	}
	cm, err := decodeColdMetaBytes(run.MetaBytes)
	if err != nil {
		return statev2.State{}, err
	}
	md, err := coldMetaToStateV2Metadata(cm, run.StackIDs, false)
	if err != nil {
		return statev2.State{}, err
	}
	evts, err := decodeEvents(run.EventsBytes)
	if err != nil {
		return statev2.State{}, err
	}
	steps := make(map[string]json.RawMessage, len(run.Steps))
	if err := mergeColdRunStepsInto(run, steps); err != nil {
		return statev2.State{}, err
	}
	return statev2.State{
		Metadata: md,
		Events:   evts,
		Steps:    steps,
	}, nil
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
		prevLocalKeys:   auxKeys.PrevLocalKeys,
		globalKey:       auxKeys.GlobalKey,
		prevGlobalKeys:  auxKeys.PrevGlobalKeys,
		idemExpiresAtMS: idemExpMS,
		isMigrated:      cm.HdrFlags&hdrFlagMigrated != 0,
	}, nil
}

// inboxCutWithColdBase evaluates inboxCut across both the immutable cold base
// steps (when coldBase != nil) and the DRAM hot delta steps in exact stack order.
func (e *Engine) inboxCutWithColdBase(
	headChunk []byte,
	hdr *hotRunHeader,
	coldBase *cold.ColdRunData,
	inbox, seen string,
	maxCount *int,
	hint uint32,
) (string, error) {
	if coldBase == nil {
		return e.inboxCutLocked(headChunk, hdr, inbox, seen, maxCount, hint)
	}

	hotStack, err := e.readStackFromHeadLocked(headChunk, hdr, hint)
	if err != nil {
		return "", err
	}
	fullStack := make([]string, 0, len(coldBase.StackIDs)+len(hotStack))
	fullStack = append(fullStack, coldBase.StackIDs...)
	fullStack = append(fullStack, hotStack...)
	if len(fullStack) == 0 {
		return "", nil
	}

	coldStepsByID := make(map[string]cold.ColdStep, len(coldBase.Steps))
	for _, cs := range coldBase.Steps {
		coldStepsByID[cs.ID] = cs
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

	checkInbox := func(sid string) (bool, error) {
		if data, exists, err := e.lookupStepDataLocked(headChunk, hdr, sid, hint); err != nil {
			return false, err
		} else if exists {
			return isInboxMessageStep(data, inbox), nil
		}
		if cs, ok := coldStepsByID[sid]; ok {
			if cs.Flags&coldStepFlagMaybeInbox == 0 && !maybeInboxPayload(cs.Data) {
				return false, nil
			}
			return isInboxMessageStep(cs.Data, inbox), nil
		}
		return false, nil
	}

	if maxCount == nil {
		for i := len(fullStack) - 1; i >= startIdx; i-- {
			ok, err := checkInbox(fullStack[i])
			if err != nil {
				return "", err
			}
			if ok {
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
		ok, err := checkInbox(fullStack[i])
		if err != nil {
			return "", err
		}
		if ok {
			last = fullStack[i]
			count++
			if count >= *maxCount {
				return last, nil
			}
		}
	}
	return last, nil
}
