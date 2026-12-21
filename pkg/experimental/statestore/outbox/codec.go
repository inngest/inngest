package outbox

import (
	"encoding/binary"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// Logical key prefix table inside pebblepool nsData (byte [0]):
//
//	0x00..0x0F  KV store (kvpool routing slot u16 BE; SlotCount = 4096, exclusive upper 0x10)
//	0x30..0x3F  Reserved for Run store
//	0x40..0x41  Idempotency store
//	0x50..0x55  Outbox (this package):
//
//	  Source partition prefixes:
//	    0x50 | [destPartID:8B BE] | [opID:8B BE]    -> encoded Intent (sorted by destPartID, then SourceOpID)
//	    0x51 | [anchorKey]                          -> [destPartID:8B BE] | [opID:8B BE] (pending-anchor guard)
//	    0x52 | [destPartID:8B BE]                   -> [ackedThroughOpID:8B BE] (durable contiguous resolution watermark)
//	    0x53 | [destPartID:8B BE] | [opID:8B BE]    -> []byte{1} (sparse resolved opIDs > ackedThroughOpID)
//
//	  Destination partition prefixes:
//	    0x54 | [srcPartID:8B BE]                    -> [retiredThroughOpID:8B BE] (durable monotonic RetiredThroughOpID)
//	    0x55 | [srcPartID:8B BE] | [opID:8B BE]     -> encoded Outcome (sparse outcomes strictly > retiredThroughOpID)
//
// All PartitionID and PartitionSeq key components are big-endian uint64 so
// Pebble lexicographical prefix and range scans iterate in strict ascending
// numeric order.
const (
	prefixSrcPending        byte = 0x50
	prefixSrcAnchor         byte = 0x51
	prefixSrcAckedThrough   byte = 0x52
	prefixSrcResolvedSparse byte = 0x53
	prefixDstRetiredThrough byte = 0x54
	prefixDstOutcome        byte = 0x55

	intentCodecVersion  uint8 = 1
	outcomeCodecVersion uint8 = 1

	// Intent header: version(1) + srcPart(8) + srcOp(8) + destPart(8) + kind(2) + anchorLen(4) + payloadLen(4) = 35 bytes.
	intentHeaderLen = 1 + 8 + 8 + 8 + 2 + 4 + 4
	// Outcome header: version(1) + code(1) + reason(2) + metaLen(4) = 8 bytes.
	outcomeHeaderLen = 1 + 1 + 2 + 4

	pendingPrefixLen        = 1 + 8
	pendingIntentKeyLen     = 1 + 8 + 8
	ackedThroughKeyLen      = 1 + 8
	srcResolvedPrefixLen    = 1 + 8
	srcResolvedSparseKeyLen = 1 + 8 + 8
	dstRetiredThroughKeyLen = 1 + 8
	dstOutcomePrefixLen     = 1 + 8
	dstOutcomeKeyLen        = 1 + 8 + 8
	seqValueLen             = 8
	anchorGuardValueLen     = 16
)

var (
	sparseResolvedMarker = []byte{1}
	srcPendingPrefixAll  = []byte{prefixSrcPending}
)

func encodePendingPrefix(dst *[pendingPrefixLen]byte, destPartID partition.PartitionID) []byte {
	dst[0] = prefixSrcPending
	binary.BigEndian.PutUint64(dst[1:9], uint64(destPartID))
	return dst[:]
}

func encodePendingKey(dst *[pendingIntentKeyLen]byte, destPartID partition.PartitionID, opID partition.PartitionSeq) []byte {
	dst[0] = prefixSrcPending
	binary.BigEndian.PutUint64(dst[1:9], uint64(destPartID))
	binary.BigEndian.PutUint64(dst[9:17], uint64(opID))
	return dst[:]
}

func decodePendingKey(k []byte) (partition.PartitionID, partition.PartitionSeq, error) {
	if len(k) != pendingIntentKeyLen || k[0] != prefixSrcPending {
		return 0, 0, fmt.Errorf("%w: invalid pending intent key (len=%d)", ErrCorruptRecord, len(k))
	}
	destPartID := partition.PartitionID(binary.BigEndian.Uint64(k[1:9]))
	opID := partition.PartitionSeq(binary.BigEndian.Uint64(k[9:17]))
	if !destPartID.Valid() || !opID.Valid() {
		return 0, 0, fmt.Errorf("%w: zero ID in pending intent key", ErrCorruptRecord)
	}
	return destPartID, opID, nil
}

func encodeAnchorKey(dst *[1 + MaxAnchorKeyBytes]byte, anchorKey []byte) []byte {
	dst[0] = prefixSrcAnchor
	n := copy(dst[1:], anchorKey)
	return dst[:1+n]
}

func encodeAckedThroughKey(dst *[ackedThroughKeyLen]byte, destPartID partition.PartitionID) []byte {
	dst[0] = prefixSrcAckedThrough
	binary.BigEndian.PutUint64(dst[1:9], uint64(destPartID))
	return dst[:]
}

func decodeAckedThroughKey(k []byte) (partition.PartitionID, error) {
	if len(k) != ackedThroughKeyLen || k[0] != prefixSrcAckedThrough {
		return 0, fmt.Errorf("%w: invalid acked-through key (len=%d)", ErrCorruptRecord, len(k))
	}
	destPartID := partition.PartitionID(binary.BigEndian.Uint64(k[1:9]))
	if !destPartID.Valid() {
		return 0, fmt.Errorf("%w: zero destPartID in acked-through key", ErrCorruptRecord)
	}
	return destPartID, nil
}

func encodeSrcResolvedSparsePrefix(dst *[srcResolvedPrefixLen]byte, destPartID partition.PartitionID) []byte {
	dst[0] = prefixSrcResolvedSparse
	binary.BigEndian.PutUint64(dst[1:9], uint64(destPartID))
	return dst[:]
}

func encodeSrcResolvedSparseKey(dst *[srcResolvedSparseKeyLen]byte, destPartID partition.PartitionID, opID partition.PartitionSeq) []byte {
	dst[0] = prefixSrcResolvedSparse
	binary.BigEndian.PutUint64(dst[1:9], uint64(destPartID))
	binary.BigEndian.PutUint64(dst[9:17], uint64(opID))
	return dst[:]
}

func decodeSrcResolvedSparseKey(k []byte) (partition.PartitionID, partition.PartitionSeq, error) {
	if len(k) != srcResolvedSparseKeyLen || k[0] != prefixSrcResolvedSparse {
		return 0, 0, fmt.Errorf("%w: invalid source sparse resolved key (len=%d)", ErrCorruptRecord, len(k))
	}
	destPartID := partition.PartitionID(binary.BigEndian.Uint64(k[1:9]))
	opID := partition.PartitionSeq(binary.BigEndian.Uint64(k[9:17]))
	if !destPartID.Valid() || !opID.Valid() {
		return 0, 0, fmt.Errorf("%w: zero ID in source sparse resolved key", ErrCorruptRecord)
	}
	return destPartID, opID, nil
}

func encodeDstRetiredThroughKey(dst *[dstRetiredThroughKeyLen]byte, srcPartID partition.PartitionID) []byte {
	dst[0] = prefixDstRetiredThrough
	binary.BigEndian.PutUint64(dst[1:9], uint64(srcPartID))
	return dst[:]
}

func decodeDstRetiredThroughKey(k []byte) (partition.PartitionID, error) {
	if len(k) != dstRetiredThroughKeyLen || k[0] != prefixDstRetiredThrough {
		return 0, fmt.Errorf("%w: invalid retired-through key (len=%d)", ErrCorruptRecord, len(k))
	}
	srcPartID := partition.PartitionID(binary.BigEndian.Uint64(k[1:9]))
	if !srcPartID.Valid() {
		return 0, fmt.Errorf("%w: zero srcPartID in retired-through key", ErrCorruptRecord)
	}
	return srcPartID, nil
}

func encodeDstOutcomePrefix(dst *[dstOutcomePrefixLen]byte, srcPartID partition.PartitionID) []byte {
	dst[0] = prefixDstOutcome
	binary.BigEndian.PutUint64(dst[1:9], uint64(srcPartID))
	return dst[:]
}

func encodeDstOutcomeKey(dst *[dstOutcomeKeyLen]byte, srcPartID partition.PartitionID, opID partition.PartitionSeq) []byte {
	dst[0] = prefixDstOutcome
	binary.BigEndian.PutUint64(dst[1:9], uint64(srcPartID))
	binary.BigEndian.PutUint64(dst[9:17], uint64(opID))
	return dst[:]
}

func decodeDstOutcomeKey(k []byte) (partition.PartitionID, partition.PartitionSeq, error) {
	if len(k) != dstOutcomeKeyLen || k[0] != prefixDstOutcome {
		return 0, 0, fmt.Errorf("%w: invalid destination outcome key (len=%d)", ErrCorruptRecord, len(k))
	}
	srcPartID := partition.PartitionID(binary.BigEndian.Uint64(k[1:9]))
	opID := partition.PartitionSeq(binary.BigEndian.Uint64(k[9:17]))
	if !srcPartID.Valid() || !opID.Valid() {
		return 0, 0, fmt.Errorf("%w: zero ID in destination outcome key", ErrCorruptRecord)
	}
	return srcPartID, opID, nil
}

func encodeSeqValue(dst *[seqValueLen]byte, seq partition.PartitionSeq) []byte {
	binary.BigEndian.PutUint64(dst[:], uint64(seq))
	return dst[:]
}

func decodeSeqValue(raw []byte) (partition.PartitionSeq, error) {
	if len(raw) != seqValueLen {
		return 0, fmt.Errorf("%w: invalid seq value length %d (want %d)", ErrCorruptRecord, len(raw), seqValueLen)
	}
	return partition.PartitionSeq(binary.BigEndian.Uint64(raw)), nil
}

func encodeAnchorGuardValue(dst *[anchorGuardValueLen]byte, destPartID partition.PartitionID, opID partition.PartitionSeq) []byte {
	binary.BigEndian.PutUint64(dst[0:8], uint64(destPartID))
	binary.BigEndian.PutUint64(dst[8:16], uint64(opID))
	return dst[:]
}

func decodeAnchorGuardValue(raw []byte) (partition.PartitionID, partition.PartitionSeq, error) {
	if len(raw) != anchorGuardValueLen {
		return 0, 0, fmt.Errorf("%w: invalid anchor guard value length %d (want %d)", ErrCorruptRecord, len(raw), anchorGuardValueLen)
	}
	destPartID := partition.PartitionID(binary.BigEndian.Uint64(raw[0:8]))
	opID := partition.PartitionSeq(binary.BigEndian.Uint64(raw[8:16]))
	if !destPartID.Valid() || !opID.Valid() {
		return 0, 0, fmt.Errorf("%w: zero ID in pending anchor guard (dest=%d op=%d)", ErrCorruptRecord, destPartID, opID)
	}
	return destPartID, opID, nil
}

// EncodeIntent validates and serializes intent into a strict versioned binary record.
func EncodeIntent(intent Intent) ([]byte, error) {
	if err := intent.Validate(); err != nil {
		return nil, err
	}
	anchorLen := len(intent.AnchorKey)
	payloadLen := len(intent.Payload)
	buf := make([]byte, intentHeaderLen+anchorLen+payloadLen)
	buf[0] = intentCodecVersion
	binary.BigEndian.PutUint64(buf[1:9], uint64(intent.Key.SourcePartID))
	binary.BigEndian.PutUint64(buf[9:17], uint64(intent.Key.SourceOpID))
	binary.BigEndian.PutUint64(buf[17:25], uint64(intent.DestPartID))
	binary.BigEndian.PutUint16(buf[25:27], uint16(intent.Kind))
	binary.BigEndian.PutUint32(buf[27:31], uint32(anchorLen))
	binary.BigEndian.PutUint32(buf[31:35], uint32(payloadLen))
	copy(buf[intentHeaderLen:intentHeaderLen+anchorLen], intent.AnchorKey)
	copy(buf[intentHeaderLen+anchorLen:], intent.Payload)
	return buf, nil
}

// DecodeIntent strictly decodes a binary Intent record, rejecting truncated,
// trailing, unknown-version, oversized-anchor, or invalid-field payloads.
// Returned byte slices are owned copies independent of raw.
func DecodeIntent(raw []byte) (Intent, error) {
	if len(raw) < intentHeaderLen {
		return Intent{}, fmt.Errorf("%w: intent record too short (%d < %d)", ErrCorruptRecord, len(raw), intentHeaderLen)
	}
	if raw[0] != intentCodecVersion {
		return Intent{}, fmt.Errorf("%w: unsupported intent version %d", ErrCorruptRecord, raw[0])
	}
	srcPartID := partition.PartitionID(binary.BigEndian.Uint64(raw[1:9]))
	srcOpID := partition.PartitionSeq(binary.BigEndian.Uint64(raw[9:17]))
	destPartID := partition.PartitionID(binary.BigEndian.Uint64(raw[17:25]))
	kind := OpKind(binary.BigEndian.Uint16(raw[25:27]))
	anchorLen := uint64(binary.BigEndian.Uint32(raw[27:31]))
	payloadLen := uint64(binary.BigEndian.Uint32(raw[31:35]))

	if anchorLen > MaxAnchorKeyBytes {
		return Intent{}, fmt.Errorf("%w: intent anchor length %d exceeds max %d", ErrCorruptRecord, anchorLen, MaxAnchorKeyBytes)
	}
	expectedLen := uint64(intentHeaderLen) + anchorLen + payloadLen
	if uint64(len(raw)) != expectedLen {
		return Intent{}, fmt.Errorf("%w: intent length mismatch (got %d, want %d)", ErrCorruptRecord, len(raw), expectedLen)
	}
	if !srcPartID.Valid() || !srcOpID.Valid() || !destPartID.Valid() || !kind.Valid() {
		return Intent{}, fmt.Errorf("%w: invalid intent fields (src=%d op=%d dst=%d kind=%d)", ErrCorruptRecord, srcPartID, srcOpID, destPartID, kind)
	}

	var anchorKey []byte
	if anchorLen > 0 {
		anchorKey = make([]byte, anchorLen)
		copy(anchorKey, raw[intentHeaderLen:intentHeaderLen+int(anchorLen)])
	}
	var payload []byte
	if payloadLen > 0 {
		payload = make([]byte, payloadLen)
		copy(payload, raw[intentHeaderLen+int(anchorLen):])
	}
	return Intent{
		Key: OpKey{
			SourcePartID: srcPartID,
			SourceOpID:   srcOpID,
		},
		DestPartID: destPartID,
		Kind:       kind,
		AnchorKey:  anchorKey,
		Payload:    payload,
	}, nil
}

// EncodeOutcome validates and serializes outcome into a strict versioned binary record.
func EncodeOutcome(outcome Outcome) ([]byte, error) {
	if err := outcome.Validate(); err != nil {
		return nil, err
	}
	metaLen := len(outcome.Meta)
	buf := make([]byte, outcomeHeaderLen+metaLen)
	buf[0] = outcomeCodecVersion
	buf[1] = byte(outcome.Code)
	binary.BigEndian.PutUint16(buf[2:4], outcome.Reason)
	binary.BigEndian.PutUint32(buf[4:8], uint32(metaLen))
	copy(buf[outcomeHeaderLen:], outcome.Meta)
	return buf, nil
}

// DecodeOutcome strictly decodes a binary Outcome record, rejecting truncated,
// trailing, unknown-version, or invalid-code payloads. Returned Meta is an
// owned copy independent of raw.
func DecodeOutcome(raw []byte) (Outcome, error) {
	if len(raw) < outcomeHeaderLen {
		return Outcome{}, fmt.Errorf("%w: outcome record too short (%d < %d)", ErrCorruptRecord, len(raw), outcomeHeaderLen)
	}
	if raw[0] != outcomeCodecVersion {
		return Outcome{}, fmt.Errorf("%w: unsupported outcome version %d", ErrCorruptRecord, raw[0])
	}
	code := OutcomeCode(raw[1])
	if !code.Valid() {
		return Outcome{}, fmt.Errorf("%w: invalid outcome code %d", ErrCorruptRecord, code)
	}
	reason := binary.BigEndian.Uint16(raw[2:4])
	metaLen := uint64(binary.BigEndian.Uint32(raw[4:8]))
	expectedLen := uint64(outcomeHeaderLen) + metaLen
	if uint64(len(raw)) != expectedLen {
		return Outcome{}, fmt.Errorf("%w: outcome length mismatch (got %d, want %d)", ErrCorruptRecord, len(raw), expectedLen)
	}

	var meta []byte
	if metaLen > 0 {
		meta = make([]byte, metaLen)
		copy(meta, raw[outcomeHeaderLen:])
	}
	return Outcome{
		Code:   code,
		Reason: reason,
		Meta:   meta,
	}, nil
}
