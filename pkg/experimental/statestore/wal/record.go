// Package wal implements the LZ4-compressed segmented NVMe write-ahead log
// for pkg/statestore, with per-shard segment index footers, configurable T_wal
// group-commit delay, mandatory RecTermBarrier durability, checkpointLSN
// reclamation guards, and fsyncgate-hardened crash recovery.
package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/cespare/xxhash/v2"
)

// RecordType identifies the logical state-store mutation stored in a WAL record.
type RecordType uint8

const (
	RecCreateRun           RecordType = 1
	RecSaveStep            RecordType = 2
	RecUpdateMeta          RecordType = 3
	RecSavePending         RecordType = 4
	RecDeleteRun           RecordType = 5
	RecDeferOp             RecordType = 6
	RecInboxOp             RecordType = 7
	RecMigrateRun          RecordType = 8
	RecTermBarrier         RecordType = 9
	RecCheckpoint          RecordType = 10
	RecIncrementMetaSize   RecordType = 11
	RecConsumePause        RecordType = 12
	RecClaimFinalization   RecordType = 13
	RecReleaseFinalization RecordType = 14
	RecShardReset          RecordType = 15
	RecShardTruncate       RecordType = 16
	RecKVOp                RecordType = 17
	RecQueueOp             RecordType = 18
)

// String returns a human-readable name for the RecordType.
func (t RecordType) String() string {
	switch t {
	case RecCreateRun:
		return "CreateRun"
	case RecSaveStep:
		return "SaveStep"
	case RecUpdateMeta:
		return "UpdateMeta"
	case RecSavePending:
		return "SavePending"
	case RecDeleteRun:
		return "DeleteRun"
	case RecDeferOp:
		return "DeferOp"
	case RecInboxOp:
		return "InboxOp"
	case RecMigrateRun:
		return "MigrateRun"
	case RecTermBarrier:
		return "TermBarrier"
	case RecCheckpoint:
		return "Checkpoint"
	case RecIncrementMetaSize:
		return "IncrementMetaSize"
	case RecConsumePause:
		return "ConsumePause"
	case RecClaimFinalization:
		return "ClaimFinalization"
	case RecReleaseFinalization:
		return "ReleaseFinalization"
	case RecShardReset:
		return "ShardReset"
	case RecShardTruncate:
		return "ShardTruncate"
	case RecKVOp:
		return "KVOp"
	case RecQueueOp:
		return "QueueOp"
	default:
		return fmt.Sprintf("RecordType(%d)", uint8(t))
	}
}

// Record is a single logical WAL entry stamped with shard, term, monotonic LSN,
// and per-shard rolling PrefixHash for divergence detection.
type Record struct {
	Type       RecordType
	ShardID    uint32
	Term       uint64
	LSN        uint64
	PrefixHash uint64
	Payload    []byte
}

// TermBarrierPayload is the binary payload for RecTermBarrier records written
// durably before a newly promoted primary opens for writes in Term.
type TermBarrierPayload struct {
	Term     uint64
	PrevTerm uint64
	PrevLSN  uint64
}

const termBarrierPayloadSize = 24

// EncodeTermBarrier encodes p into a fixed 24-byte little-endian slice.
func EncodeTermBarrier(p TermBarrierPayload) []byte {
	buf := make([]byte, termBarrierPayloadSize)
	binary.LittleEndian.PutUint64(buf[0:8], p.Term)
	binary.LittleEndian.PutUint64(buf[8:16], p.PrevTerm)
	binary.LittleEndian.PutUint64(buf[16:24], p.PrevLSN)
	return buf
}

// DecodeTermBarrier decodes a 24-byte RecTermBarrier payload.
func DecodeTermBarrier(b []byte) (TermBarrierPayload, error) {
	if len(b) != termBarrierPayloadSize {
		return TermBarrierPayload{}, fmt.Errorf("%w: term barrier payload length %d, want %d", ErrInvalidRecord, len(b), termBarrierPayloadSize)
	}
	return TermBarrierPayload{
		Term:     binary.LittleEndian.Uint64(b[0:8]),
		PrevTerm: binary.LittleEndian.Uint64(b[8:16]),
		PrevLSN:  binary.LittleEndian.Uint64(b[16:24]),
	}, nil
}

// LegacyNextPrefixHash computes the v1 per-shard prefix hash chain used by
// legacy batch frames written before the v2 payload-hash prefix chain:
// xxhash64(prevHash || term || lsn || type || payload).
func LegacyNextPrefixHash(prevHash, term, lsn uint64, recType RecordType, payload []byte) uint64 {
	const (
		hdrSize         = 25
		maxStackPayload = 4096
	)
	if len(payload) <= maxStackPayload {
		var buf [hdrSize + maxStackPayload]byte
		binary.LittleEndian.PutUint64(buf[0:8], prevHash)
		binary.LittleEndian.PutUint64(buf[8:16], term)
		binary.LittleEndian.PutUint64(buf[16:24], lsn)
		buf[24] = byte(recType)
		copy(buf[hdrSize:], payload)
		return xxhash.Sum64(buf[:hdrSize+len(payload)])
	}

	var hdr [hdrSize]byte
	binary.LittleEndian.PutUint64(hdr[0:8], prevHash)
	binary.LittleEndian.PutUint64(hdr[8:16], term)
	binary.LittleEndian.PutUint64(hdr[16:24], lsn)
	hdr[24] = byte(recType)

	d := xxhash.New()
	_, _ = d.Write(hdr[:])
	_, _ = d.Write(payload)
	return d.Sum64()
}

func nextPrefixHashWithPayloadHash(prevHash, term, lsn uint64, recType RecordType, payloadHash uint64) uint64 {
	var buf [33]byte
	binary.LittleEndian.PutUint64(buf[0:8], prevHash)
	binary.LittleEndian.PutUint64(buf[8:16], term)
	binary.LittleEndian.PutUint64(buf[16:24], lsn)
	buf[24] = byte(recType)
	binary.LittleEndian.PutUint64(buf[25:33], payloadHash)
	return xxhash.Sum64(buf[:])
}

// NextPrefixHash computes the deterministic v2 per-shard prefix hash chain:
// xxhash64(prevHash || term || lsn || type || xxhash64(payload)).
func NextPrefixHash(prevHash, term, lsn uint64, recType RecordType, payload []byte) uint64 {
	return nextPrefixHashWithPayloadHash(prevHash, term, lsn, recType, xxhash.Sum64(payload))
}

// Per-record binary layout inside an uncompressed batch body:
//
//	[0..1)   Type       uint8
//	[1..4)   Reserved   [3]byte (zero)
//	[4..8)   ShardID    uint32 LE
//	[8..16)  Term       uint64 LE
//	[16..24) LSN        uint64 LE
//	[24..32) PrefixHash uint64 LE
//	[32..36) PayloadLen uint32 LE
//	[36..36+PayloadLen) Payload
const recordHeaderSize = 36

func encodedRecordSize(rec *Record) (int, error) {
	if rec.Type == 0 {
		return 0, fmt.Errorf("%w: zero record type", ErrInvalidRecord)
	}
	if uint64(len(rec.Payload)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: payload length %d exceeds uint32", ErrInvalidRecord, len(rec.Payload))
	}
	return recordHeaderSize + len(rec.Payload), nil
}

func appendEncodedRecord(dst []byte, rec *Record) []byte {
	var hdr [recordHeaderSize]byte
	hdr[0] = byte(rec.Type)
	binary.LittleEndian.PutUint32(hdr[4:8], rec.ShardID)
	binary.LittleEndian.PutUint64(hdr[8:16], rec.Term)
	binary.LittleEndian.PutUint64(hdr[16:24], rec.LSN)
	binary.LittleEndian.PutUint64(hdr[24:32], rec.PrefixHash)
	binary.LittleEndian.PutUint32(hdr[32:36], uint32(len(rec.Payload)))
	dst = append(dst, hdr[:]...)
	dst = append(dst, rec.Payload...)
	return dst
}

func decodeRecordAt(raw []byte, off int, zeroCopy bool) (Record, int, error) {
	if off < 0 || len(raw)-off < recordHeaderSize {
		return Record{}, 0, errors.New("truncated record header")
	}
	hdr := raw[off : off+recordHeaderSize]
	recType := RecordType(hdr[0])
	if recType == 0 {
		return Record{}, 0, errors.New("zero record type")
	}
	if hdr[1] != 0 || hdr[2] != 0 || hdr[3] != 0 {
		return Record{}, 0, errors.New("non-zero reserved bytes in record header")
	}
	payloadLen := int(binary.LittleEndian.Uint32(hdr[32:36]))
	bodyOff := off + recordHeaderSize
	if payloadLen < 0 || payloadLen > len(raw)-bodyOff {
		return Record{}, 0, errors.New("truncated record payload")
	}
	var payload []byte
	if payloadLen > 0 {
		if zeroCopy {
			// Full 3-index slice caps capacity to payloadLen so callers cannot
			// accidentally overwrite adjacent records via append.
			payload = raw[bodyOff : bodyOff+payloadLen : bodyOff+payloadLen]
		} else {
			payload = make([]byte, payloadLen)
			copy(payload, raw[bodyOff:bodyOff+payloadLen])
		}
	}
	rec := Record{
		Type:       recType,
		ShardID:    binary.LittleEndian.Uint32(hdr[4:8]),
		Term:       binary.LittleEndian.Uint64(hdr[8:16]),
		LSN:        binary.LittleEndian.Uint64(hdr[16:24]),
		PrefixHash: binary.LittleEndian.Uint64(hdr[24:32]),
		Payload:    payload,
	}
	return rec, bodyOff + payloadLen, nil
}
