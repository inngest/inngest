package coldstore

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// Queue v2 logical key family bytes matching pebblepool.QueueComparer.
	FamilyOrder       byte = pebblepool.QueueV2OrderFamily       // 0x79
	FamilyEligibility byte = pebblepool.QueueV2EligibilityFamily // 0x7A
	FamilyExactItem   byte = pebblepool.QueueV2ItemFamily        // 0x7B
	FamilyMeta        byte = pebblepool.QueueV2MetaFamily        // 0x7C

	// Subtypes under FamilyMeta (0x7C).
	MetaSubtypeSegmentManifest byte = 0x01
	MetaSubtypeGroupCancel     byte = 0x02
	MetaSubtypeBulkCancel      byte = 0x03
	MetaSubtypeStoreMeta       byte = 0x04
	MetaSubtypeAppliedCutSeq   byte = 0x08

	// Fixed encoded lengths.
	OrderKeyLen           = 1 + 8 + 8 + 16 // 33 B
	OrderValLen           = 44
	EligibilityKeyLen     = 1 + 8 + 8 // 17 B
	EligibilityValLen     = 20
	ExactItemKeyLen       = 1 + 8 + 16 + 8 // 33 B
	ExactItemValLen       = 44
	SegmentManifestKeyL   = 1 + 1 + 8                         // 10 B
	SegmentManifestValL   = 2 + 8 + 8 + 4 + 4 + 8 + 8 + 8 + 8 // 58 B
	GroupCancelKeyLen     = 1 + 1 + 8                         // 10 B (partition-wide)
	BulkCancelKeyLen      = 1 + 1 + 8                         // 10 B
	CancelValLen          = 8
	StoreMetaKeyLen       = 1 + 1 // 2 B
	LegacyStoreMetaValLen = 32
	StoreMetaValLen       = 40
	AppliedCutSeqKeyLen   = 1 + 1 // 2 B
	AppliedCutSeqValLen   = 16
	RecordMetaLen         = 8 + 16 + 8 // 32 B
)

// EncodeBiasedAtMS encodes a signed int64 timestamp as an unsigned big-endian
// order-preserving integer by flipping the sign bit.
func EncodeBiasedAtMS(atMS int64) uint64 {
	return uint64(atMS) ^ (uint64(1) << 63)
}

// DecodeBiasedAtMS reverses EncodeBiasedAtMS.
func DecodeBiasedAtMS(biased uint64) int64 {
	return int64(biased ^ (uint64(1) << 63))
}

// OrderValue is the 44-byte value stored under FamilyOrder (0x79).
type OrderValue struct {
	EnqueueSeq  uint64
	Attempt     uint16
	Flags       uint16
	EncodedLen  uint32
	GroupIDHash uint64
	Ref         coldlog.PayloadRef
}

// EligibilityEntry represents a decoded FamilyEligibility (0x7A) record.
type EligibilityEntry struct {
	AtMS          int64
	QueueID       uint64
	Count         uint32
	MinEnqueueSeq uint64
	MaxEnqueueSeq uint64
}

// ExactItemValue is the 44-byte value stored under FamilyExactItem (0x7B).
type ExactItemValue struct {
	AtMS        int64
	Attempt     uint16
	Flags       uint16
	EncodedLen  uint32
	GroupIDHash uint64
	Ref         coldlog.PayloadRef
}

// SegmentManifest is the durable per-segment manifest stored at 0x7C|0x01|SegID.
type SegmentManifest struct {
	SegmentID     uint64
	StreamKind    coldlog.StreamKind
	MinWALSeq     uint64
	MaxWALSeq     uint64
	LiveCount     uint32
	DeadCount     uint32
	LiveBytes     uint64
	MinAtMS       int64
	MaxAtMS       int64
	MinEnqueueSeq uint64
}

// StoreMeta is the durable store metadata stored at 0x7C|0x04.
type StoreMeta struct {
	AppliedWALSeq   uint64
	NextQueueID     uint64
	DurableDeltaSeq uint64
	NextSegID       uint64
	CheckpointSeq   uint64
}

// EncodeOrderKey encodes [0x79 | QueueID u64 BE | biasedAtMS u64 BE | ItemKey 16B].
func EncodeOrderKey(dst *[OrderKeyLen]byte, queueID uint64, atMS int64, itemKey queue.ItemKey) []byte {
	dst[0] = FamilyOrder
	binary.BigEndian.PutUint64(dst[1:9], queueID)
	binary.BigEndian.PutUint64(dst[9:17], EncodeBiasedAtMS(atMS))
	copy(dst[17:33], itemKey[:])
	return dst[:]
}

// DecodeOrderKey decodes a 33-byte FamilyOrder key.
func DecodeOrderKey(raw []byte) (queueID uint64, atMS int64, itemKey queue.ItemKey, err error) {
	if len(raw) != OrderKeyLen || raw[0] != FamilyOrder {
		return 0, 0, queue.ItemKey{}, fmt.Errorf("%w: invalid order key len=%d", ErrCorruptIndex, len(raw))
	}
	queueID = binary.BigEndian.Uint64(raw[1:9])
	atMS = DecodeBiasedAtMS(binary.BigEndian.Uint64(raw[9:17]))
	copy(itemKey[:], raw[17:33])
	return queueID, atMS, itemKey, nil
}

// EncodeOrderVal encodes the 44-byte FamilyOrder value.
func EncodeOrderVal(dst *[OrderValLen]byte, v OrderValue) []byte {
	binary.BigEndian.PutUint64(dst[0:8], v.EnqueueSeq)
	binary.BigEndian.PutUint16(dst[8:10], v.Attempt)
	binary.BigEndian.PutUint16(dst[10:12], v.Flags)
	binary.BigEndian.PutUint32(dst[12:16], v.EncodedLen)
	binary.BigEndian.PutUint64(dst[16:24], v.GroupIDHash)
	binary.BigEndian.PutUint64(dst[24:32], v.Ref.SegmentID)
	binary.BigEndian.PutUint32(dst[32:36], v.Ref.Offset)
	binary.BigEndian.PutUint32(dst[36:40], v.Ref.Length)
	binary.BigEndian.PutUint32(dst[40:44], v.Ref.CRC32C)
	return dst[:]
}

// DecodeOrderVal decodes a 44-byte FamilyOrder value.
func DecodeOrderVal(raw []byte) (OrderValue, error) {
	if len(raw) != OrderValLen {
		return OrderValue{}, fmt.Errorf("%w: invalid order val len=%d", ErrCorruptIndex, len(raw))
	}
	return OrderValue{
		EnqueueSeq:  binary.BigEndian.Uint64(raw[0:8]),
		Attempt:     binary.BigEndian.Uint16(raw[8:10]),
		Flags:       binary.BigEndian.Uint16(raw[10:12]),
		EncodedLen:  binary.BigEndian.Uint32(raw[12:16]),
		GroupIDHash: binary.BigEndian.Uint64(raw[16:24]),
		Ref: coldlog.PayloadRef{
			SegmentID: binary.BigEndian.Uint64(raw[24:32]),
			Offset:    binary.BigEndian.Uint32(raw[32:36]),
			Length:    binary.BigEndian.Uint32(raw[36:40]),
			CRC32C:    binary.BigEndian.Uint32(raw[40:44]),
		},
	}, nil
}

// EncodeEligibilityKey encodes [0x7A | biasedAtMS u64 BE | QueueID u64 BE].
func EncodeEligibilityKey(dst *[EligibilityKeyLen]byte, atMS int64, queueID uint64) []byte {
	dst[0] = FamilyEligibility
	binary.BigEndian.PutUint64(dst[1:9], EncodeBiasedAtMS(atMS))
	binary.BigEndian.PutUint64(dst[9:17], queueID)
	return dst[:]
}

// DecodeEligibilityKey decodes a 17-byte FamilyEligibility key.
func DecodeEligibilityKey(raw []byte) (atMS int64, queueID uint64, err error) {
	if len(raw) != EligibilityKeyLen || raw[0] != FamilyEligibility {
		return 0, 0, fmt.Errorf("%w: invalid eligibility key len=%d", ErrCorruptIndex, len(raw))
	}
	atMS = DecodeBiasedAtMS(binary.BigEndian.Uint64(raw[1:9]))
	queueID = binary.BigEndian.Uint64(raw[9:17])
	return atMS, queueID, nil
}

// EncodeEligibilityVal encodes [Count u32 BE | MinEnqueueSeq u64 BE | MaxEnqueueSeq u64 BE].
func EncodeEligibilityVal(dst *[EligibilityValLen]byte, count uint32, minEnqueueSeq, maxEnqueueSeq uint64) []byte {
	binary.BigEndian.PutUint32(dst[0:4], count)
	binary.BigEndian.PutUint64(dst[4:12], minEnqueueSeq)
	binary.BigEndian.PutUint64(dst[12:20], maxEnqueueSeq)
	return dst[:]
}

// DecodeEligibilityVal decodes a 20-byte FamilyEligibility value.
func DecodeEligibilityVal(raw []byte) (count uint32, minEnqueueSeq, maxEnqueueSeq uint64, err error) {
	if len(raw) != EligibilityValLen {
		return 0, 0, 0, fmt.Errorf("%w: invalid eligibility val len=%d", ErrCorruptIndex, len(raw))
	}
	return binary.BigEndian.Uint32(raw[0:4]), binary.BigEndian.Uint64(raw[4:12]), binary.BigEndian.Uint64(raw[12:20]), nil
}

// EncodeExactItemKey encodes [0x7B | QueueID u64 BE | ItemKey 16B | EnqueueSeq u64 BE].
func EncodeExactItemKey(dst *[ExactItemKeyLen]byte, queueID uint64, itemKey queue.ItemKey, enqueueSeq uint64) []byte {
	dst[0] = FamilyExactItem
	binary.BigEndian.PutUint64(dst[1:9], queueID)
	copy(dst[9:25], itemKey[:])
	binary.BigEndian.PutUint64(dst[25:33], enqueueSeq)
	return dst[:]
}

// DecodeExactItemKey decodes a 33-byte FamilyExactItem key.
func DecodeExactItemKey(raw []byte) (queueID uint64, itemKey queue.ItemKey, enqueueSeq uint64, err error) {
	if len(raw) != ExactItemKeyLen || raw[0] != FamilyExactItem {
		return 0, queue.ItemKey{}, 0, fmt.Errorf("%w: invalid exact item key len=%d", ErrCorruptIndex, len(raw))
	}
	queueID = binary.BigEndian.Uint64(raw[1:9])
	copy(itemKey[:], raw[9:25])
	enqueueSeq = binary.BigEndian.Uint64(raw[25:33])
	return queueID, itemKey, enqueueSeq, nil
}

// EncodeExactItemVal encodes the 44-byte FamilyExactItem value.
func EncodeExactItemVal(dst *[ExactItemValLen]byte, v ExactItemValue) []byte {
	binary.BigEndian.PutUint64(dst[0:8], EncodeBiasedAtMS(v.AtMS))
	binary.BigEndian.PutUint16(dst[8:10], v.Attempt)
	binary.BigEndian.PutUint16(dst[10:12], v.Flags)
	binary.BigEndian.PutUint32(dst[12:16], v.EncodedLen)
	binary.BigEndian.PutUint64(dst[16:24], v.GroupIDHash)
	binary.BigEndian.PutUint64(dst[24:32], v.Ref.SegmentID)
	binary.BigEndian.PutUint32(dst[32:36], v.Ref.Offset)
	binary.BigEndian.PutUint32(dst[36:40], v.Ref.Length)
	binary.BigEndian.PutUint32(dst[40:44], v.Ref.CRC32C)
	return dst[:]
}

// DecodeExactItemVal decodes a 44-byte FamilyExactItem value.
func DecodeExactItemVal(raw []byte) (ExactItemValue, error) {
	if len(raw) != ExactItemValLen {
		return ExactItemValue{}, fmt.Errorf("%w: invalid exact item val len=%d", ErrCorruptIndex, len(raw))
	}
	return ExactItemValue{
		AtMS:        DecodeBiasedAtMS(binary.BigEndian.Uint64(raw[0:8])),
		Attempt:     binary.BigEndian.Uint16(raw[8:10]),
		Flags:       binary.BigEndian.Uint16(raw[10:12]),
		EncodedLen:  binary.BigEndian.Uint32(raw[12:16]),
		GroupIDHash: binary.BigEndian.Uint64(raw[16:24]),
		Ref: coldlog.PayloadRef{
			SegmentID: binary.BigEndian.Uint64(raw[24:32]),
			Offset:    binary.BigEndian.Uint32(raw[32:36]),
			Length:    binary.BigEndian.Uint32(raw[36:40]),
			CRC32C:    binary.BigEndian.Uint32(raw[40:44]),
		},
	}, nil
}

// EncodeSegmentManifestKey encodes [0x7C | 0x01 | SegID u64 BE].
func EncodeSegmentManifestKey(dst *[SegmentManifestKeyL]byte, segID uint64) []byte {
	dst[0] = FamilyMeta
	dst[1] = MetaSubtypeSegmentManifest
	binary.BigEndian.PutUint64(dst[2:10], segID)
	return dst[:]
}

// DecodeSegmentManifestKey decodes a 10-byte segment manifest key.
func DecodeSegmentManifestKey(raw []byte) (uint64, error) {
	if len(raw) != SegmentManifestKeyL || raw[0] != FamilyMeta || raw[1] != MetaSubtypeSegmentManifest {
		return 0, fmt.Errorf("%w: invalid segment manifest key len=%d", ErrCorruptIndex, len(raw))
	}
	return binary.BigEndian.Uint64(raw[2:10]), nil
}

// EncodeSegmentManifestVal encodes a 58-byte SegmentManifest value.
func EncodeSegmentManifestVal(dst *[SegmentManifestValL]byte, m SegmentManifest) []byte {
	binary.BigEndian.PutUint16(dst[0:2], uint16(m.StreamKind))
	binary.BigEndian.PutUint64(dst[2:10], m.MinWALSeq)
	binary.BigEndian.PutUint64(dst[10:18], m.MaxWALSeq)
	binary.BigEndian.PutUint32(dst[18:22], m.LiveCount)
	binary.BigEndian.PutUint32(dst[22:26], m.DeadCount)
	binary.BigEndian.PutUint64(dst[26:34], m.LiveBytes)
	binary.BigEndian.PutUint64(dst[34:42], uint64(m.MinAtMS))
	binary.BigEndian.PutUint64(dst[42:50], uint64(m.MaxAtMS))
	binary.BigEndian.PutUint64(dst[50:58], m.MinEnqueueSeq)
	return dst[:]
}

// DecodeSegmentManifestVal decodes a 58-byte SegmentManifest value.
func DecodeSegmentManifestVal(segID uint64, raw []byte) (SegmentManifest, error) {
	if len(raw) != SegmentManifestValL {
		return SegmentManifest{}, fmt.Errorf("%w: invalid segment manifest val len=%d", ErrCorruptIndex, len(raw))
	}
	return SegmentManifest{
		SegmentID:     segID,
		StreamKind:    coldlog.StreamKind(binary.BigEndian.Uint16(raw[0:2])),
		MinWALSeq:     binary.BigEndian.Uint64(raw[2:10]),
		MaxWALSeq:     binary.BigEndian.Uint64(raw[10:18]),
		LiveCount:     binary.BigEndian.Uint32(raw[18:22]),
		DeadCount:     binary.BigEndian.Uint32(raw[22:26]),
		LiveBytes:     binary.BigEndian.Uint64(raw[26:34]),
		MinAtMS:       int64(binary.BigEndian.Uint64(raw[34:42])),
		MaxAtMS:       int64(binary.BigEndian.Uint64(raw[42:50])),
		MinEnqueueSeq: binary.BigEndian.Uint64(raw[50:58]),
	}, nil
}

// EncodeGroupCancelKey encodes partition-wide [0x7C | 0x02 | GroupIDHash u64 BE].
func EncodeGroupCancelKey(dst *[GroupCancelKeyLen]byte, groupIDHash uint64) []byte {
	dst[0] = FamilyMeta
	dst[1] = MetaSubtypeGroupCancel
	binary.BigEndian.PutUint64(dst[2:10], groupIDHash)
	return dst[:]
}

// DecodeGroupCancelKey decodes a 10-byte partition-wide group cancel tombstone key.
func DecodeGroupCancelKey(raw []byte) (groupIDHash uint64, err error) {
	if len(raw) != GroupCancelKeyLen || raw[0] != FamilyMeta || raw[1] != MetaSubtypeGroupCancel {
		return 0, fmt.Errorf("%w: invalid group cancel key len=%d", ErrCorruptIndex, len(raw))
	}
	return binary.BigEndian.Uint64(raw[2:10]), nil
}

// EncodeBulkCancelKey encodes [0x7C | 0x03 | QueueID u64 BE].
func EncodeBulkCancelKey(dst *[BulkCancelKeyLen]byte, queueID uint64) []byte {
	dst[0] = FamilyMeta
	dst[1] = MetaSubtypeBulkCancel
	binary.BigEndian.PutUint64(dst[2:10], queueID)
	return dst[:]
}

// DecodeBulkCancelKey decodes a 10-byte bulk cancel tombstone key.
func DecodeBulkCancelKey(raw []byte) (uint64, error) {
	if len(raw) != BulkCancelKeyLen || raw[0] != FamilyMeta || raw[1] != MetaSubtypeBulkCancel {
		return 0, fmt.Errorf("%w: invalid bulk cancel key len=%d", ErrCorruptIndex, len(raw))
	}
	return binary.BigEndian.Uint64(raw[2:10]), nil
}

// EncodeCancelVal encodes [MaxCancelSeq u64 BE].
func EncodeCancelVal(dst *[CancelValLen]byte, maxCancelSeq uint64) []byte {
	binary.BigEndian.PutUint64(dst[0:8], maxCancelSeq)
	return dst[:]
}

// DecodeCancelVal decodes an 8-byte cancel sequence value.
func DecodeCancelVal(raw []byte) (uint64, error) {
	if len(raw) != CancelValLen {
		return 0, fmt.Errorf("%w: invalid cancel val len=%d", ErrCorruptIndex, len(raw))
	}
	return binary.BigEndian.Uint64(raw[0:8]), nil
}

// EncodeStoreMetaKey encodes [0x7C | 0x04].
func EncodeStoreMetaKey(dst *[StoreMetaKeyLen]byte) []byte {
	dst[0] = FamilyMeta
	dst[1] = MetaSubtypeStoreMeta
	return dst[:]
}

// EncodeStoreMetaVal encodes [AppliedWALSeq u64 | NextQueueID u64 | DurableDeltaSeq u64 | NextSegID u64 | CheckpointSeq u64].
func EncodeStoreMetaVal(dst *[StoreMetaValLen]byte, m StoreMeta) []byte {
	binary.BigEndian.PutUint64(dst[0:8], m.AppliedWALSeq)
	binary.BigEndian.PutUint64(dst[8:16], m.NextQueueID)
	binary.BigEndian.PutUint64(dst[16:24], m.DurableDeltaSeq)
	binary.BigEndian.PutUint64(dst[24:32], m.NextSegID)
	binary.BigEndian.PutUint64(dst[32:40], m.CheckpointSeq)
	return dst[:]
}

// DecodeStoreMetaVal decodes a 40-byte StoreMeta value (also accepting legacy
// 32-byte StoreMeta values without CheckpointSeq).
func DecodeStoreMetaVal(raw []byte) (StoreMeta, error) {
	if len(raw) != StoreMetaValLen && len(raw) != LegacyStoreMetaValLen {
		return StoreMeta{}, fmt.Errorf("%w: invalid store meta val len=%d", ErrCorruptIndex, len(raw))
	}
	m := StoreMeta{
		AppliedWALSeq:   binary.BigEndian.Uint64(raw[0:8]),
		NextQueueID:     binary.BigEndian.Uint64(raw[8:16]),
		DurableDeltaSeq: binary.BigEndian.Uint64(raw[16:24]),
		NextSegID:       binary.BigEndian.Uint64(raw[24:32]),
	}
	if len(raw) == StoreMetaValLen {
		m.CheckpointSeq = binary.BigEndian.Uint64(raw[32:40])
	}
	return m, nil
}

// EncodeAppliedCutSeqKey encodes [0x7C | 0x08].
func EncodeAppliedCutSeqKey(dst *[2]byte) []byte {
	dst[0] = FamilyMeta
	dst[1] = MetaSubtypeAppliedCutSeq
	return dst[:]
}

// EncodeAppliedCutSeqVal encodes an 8-byte legacy [AppliedCutSeq u64 BE] value.
func EncodeAppliedCutSeqVal(dst *[8]byte, seq uint64) []byte {
	binary.BigEndian.PutUint64(dst[0:8], seq)
	return dst[:]
}

// DecodeAppliedCutSeqVal decodes the AppliedCutSeq from an 8-byte or 16-byte 0x7C|0x08 value.
func DecodeAppliedCutSeqVal(raw []byte) (uint64, error) {
	if len(raw) != 8 && len(raw) != AppliedCutSeqValLen {
		return 0, fmt.Errorf("%w: invalid applied cut seq val len=%d", ErrCorruptIndex, len(raw))
	}
	return binary.BigEndian.Uint64(raw[0:8]), nil
}

// EncodeAppliedCutMetaVal encodes [AppliedCutSeq u64 BE | AppliedCutGen u64 BE].
func EncodeAppliedCutMetaVal(dst *[AppliedCutSeqValLen]byte, cutSeq, cutGen uint64) []byte {
	binary.BigEndian.PutUint64(dst[0:8], cutSeq)
	binary.BigEndian.PutUint64(dst[8:16], cutGen)
	return dst[:]
}

// DecodeAppliedCutMetaVal decodes [AppliedCutSeq u64 BE | AppliedCutGen u64 BE]
// (also accepting legacy 8-byte values with cutGen == 0).
func DecodeAppliedCutMetaVal(raw []byte) (cutSeq, cutGen uint64, err error) {
	if len(raw) == 8 {
		return binary.BigEndian.Uint64(raw[0:8]), 0, nil
	}
	if len(raw) != AppliedCutSeqValLen {
		return 0, 0, fmt.Errorf("%w: invalid applied cut meta val len=%d", ErrCorruptIndex, len(raw))
	}
	return binary.BigEndian.Uint64(raw[0:8]), binary.BigEndian.Uint64(raw[8:16]), nil
}

// EncodeRecordMeta encodes the 32-byte coldlog record meta header
// [QueueID u64 BE | ItemKey 16B | EnqueueSeq u64 BE].
func EncodeRecordMeta(dst *[RecordMetaLen]byte, queueID uint64, itemKey queue.ItemKey, enqueueSeq uint64) []byte {
	binary.BigEndian.PutUint64(dst[0:8], queueID)
	copy(dst[8:24], itemKey[:])
	binary.BigEndian.PutUint64(dst[24:32], enqueueSeq)
	return dst[:]
}

// DecodeRecordMeta decodes a 32-byte coldlog record meta header.
func DecodeRecordMeta(raw []byte) (queueID uint64, itemKey queue.ItemKey, enqueueSeq uint64, err error) {
	if len(raw) != RecordMetaLen {
		return 0, queue.ItemKey{}, 0, fmt.Errorf("%w: invalid record meta len=%d", ErrCorruptIndex, len(raw))
	}
	queueID = binary.BigEndian.Uint64(raw[0:8])
	copy(itemKey[:], raw[8:24])
	enqueueSeq = binary.BigEndian.Uint64(raw[24:32])
	return queueID, itemKey, enqueueSeq, nil
}

// Range bound helpers for Pebble scans.

func orderQueueBounds(queueID uint64, maxAtMS int64) (lower, upper []byte) {
	low := make([]byte, 1+8)
	low[0] = FamilyOrder
	binary.BigEndian.PutUint64(low[1:9], queueID)

	if maxAtMS == math.MaxInt64 {
		if queueID == math.MaxUint64 {
			return low, []byte{FamilyOrder + 1}
		}
		up := make([]byte, 1+8)
		up[0] = FamilyOrder
		binary.BigEndian.PutUint64(up[1:9], queueID+1)
		return low, up
	}
	up := make([]byte, 1+8+8)
	up[0] = FamilyOrder
	binary.BigEndian.PutUint64(up[1:9], queueID)
	binary.BigEndian.PutUint64(up[9:17], EncodeBiasedAtMS(maxAtMS)+1)
	return low, up
}

func orderQueueBoundsInto(lowBuf *[OrderKeyLen]byte, upBuf *[17]byte, queueID uint64, maxAtMS int64, floor *scanOrderFloor) (lower, upper []byte) {
	if floor != nil {
		lower = EncodeOrderKey(lowBuf, queueID, floor.atMS, floor.itemKey)
	} else {
		lowBuf[0] = FamilyOrder
		binary.BigEndian.PutUint64(lowBuf[1:9], queueID)
		lower = lowBuf[:9]
	}

	if maxAtMS == math.MaxInt64 {
		if queueID == math.MaxUint64 {
			upBuf[0] = FamilyOrder + 1
			return lower, upBuf[:1]
		}
		upBuf[0] = FamilyOrder
		binary.BigEndian.PutUint64(upBuf[1:9], queueID+1)
		return lower, upBuf[:9]
	}
	upBuf[0] = FamilyOrder
	binary.BigEndian.PutUint64(upBuf[1:9], queueID)
	binary.BigEndian.PutUint64(upBuf[9:17], EncodeBiasedAtMS(maxAtMS)+1)
	return lower, upBuf[:17]
}

func orderQueueAtMSBounds(queueID uint64, atMS int64) (lower, upper []byte) {
	low := make([]byte, 1+8+8)
	low[0] = FamilyOrder
	binary.BigEndian.PutUint64(low[1:9], queueID)
	binary.BigEndian.PutUint64(low[9:17], EncodeBiasedAtMS(atMS))

	if atMS == math.MaxInt64 {
		if queueID == math.MaxUint64 {
			return low, []byte{FamilyOrder + 1}
		}
		up := make([]byte, 1+8)
		up[0] = FamilyOrder
		binary.BigEndian.PutUint64(up[1:9], queueID+1)
		return low, up
	}
	up := make([]byte, 1+8+8)
	up[0] = FamilyOrder
	binary.BigEndian.PutUint64(up[1:9], queueID)
	binary.BigEndian.PutUint64(up[9:17], EncodeBiasedAtMS(atMS)+1)
	return low, up
}

func eligibilityBounds(maxAtMS int64) (lower, upper []byte) {
	low := []byte{FamilyEligibility}
	if maxAtMS == math.MaxInt64 {
		return low, []byte{FamilyEligibility + 1}
	}
	up := make([]byte, 1+8)
	up[0] = FamilyEligibility
	binary.BigEndian.PutUint64(up[1:9], EncodeBiasedAtMS(maxAtMS)+1)
	return low, up
}

func exactItemPrefixBounds(queueID uint64, itemKey queue.ItemKey) (lower, upper []byte) {
	low := make([]byte, 1+8+16)
	low[0] = FamilyExactItem
	binary.BigEndian.PutUint64(low[1:9], queueID)
	copy(low[9:25], itemKey[:])

	up := make([]byte, 1+8+16)
	copy(up, low)
	for i := len(up) - 1; i >= 1; i-- {
		up[i]++
		if up[i] != 0 {
			return low, up
		}
	}
	return low, []byte{FamilyExactItem + 1}
}

func familyBounds(family byte) (lower, upper []byte) {
	return []byte{family}, []byte{family + 1}
}

func metaSubtypeBounds(subtype byte) (lower, upper []byte) {
	return []byte{FamilyMeta, subtype}, []byte{FamilyMeta, subtype + 1}
}
