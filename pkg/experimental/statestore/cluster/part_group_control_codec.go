package cluster

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
)

var partSnapIDSaltSeq atomic.Uint64

func nextPartSnapIDSalt() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	v := binary.LittleEndian.Uint64(b[:]) ^ partSnapIDSaltSeq.Add(0x9e3779b97f4a7c15)
	if v == 0 {
		v = 1
	}
	return v
}

const (
	partSnapFNVOffset64 uint64 = 14695981039346656037
	partSnapFNVPrime64  uint64 = 1099511628211
)

// partSnapDigestState computes a chunk-boundary-independent 64-bit FNV-1a
// digest incrementally in O(1) RAM by hashing each (len(k), k, len(v), v)
// tuple as entries stream in and mixing total entry count once at finalize.
type partSnapDigestState struct {
	hash  uint64
	count uint64
}

func newPartSnapDigestState() partSnapDigestState {
	return partSnapDigestState{hash: partSnapFNVOffset64}
}

func partSnapFNVWrite(h uint64, b []byte) uint64 {
	for _, c := range b {
		h ^= uint64(c)
		h *= partSnapFNVPrime64
	}
	return h
}

func partSnapFNVWriteUint32(h uint64, v uint32) uint64 {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], v)
	return partSnapFNVWrite(h, buf[:])
}

func partSnapFNVWriteUint64(h uint64, v uint64) uint64 {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	return partSnapFNVWrite(h, buf[:])
}

func (s *partSnapDigestState) add(k, v []byte) {
	h := s.hash
	if h == 0 {
		h = partSnapFNVOffset64
	}
	h = partSnapFNVWriteUint32(h, uint32(len(k)))
	h = partSnapFNVWrite(h, k)
	h = partSnapFNVWriteUint32(h, uint32(len(v)))
	h = partSnapFNVWrite(h, v)
	s.hash = h
	s.count++
}

func (s partSnapDigestState) finalize() uint64 {
	h := s.hash
	if h == 0 {
		h = partSnapFNVOffset64
	}
	h = partSnapFNVWriteUint64(h, s.count)
	if h == 0 {
		h = 1
	}
	return h
}

func computePartSnapDigest(entries []pebblepool.Entry) uint64 {
	st := newPartSnapDigestState()
	for i := range entries {
		st.add(entries[i].Key, entries[i].Value)
	}
	return st.finalize()
}

func computePartSnapChunkDigest(entries []PartSnapEntry) uint64 {
	st := newPartSnapDigestState()
	for i := range entries {
		st.add(entries[i].Key, entries[i].Value)
	}
	return st.finalize()
}

type partSnapChunkMeta struct {
	count    int
	firstKey []byte
	lastKey  []byte
	digest   uint64
}

func makePartSnapChunkMeta(entries []PartSnapEntry) partSnapChunkMeta {
	cm := partSnapChunkMeta{
		count:  len(entries),
		digest: computePartSnapChunkDigest(entries),
	}
	if len(entries) > 0 {
		cm.firstKey = bytes.Clone(entries[0].Key)
		cm.lastKey = bytes.Clone(entries[len(entries)-1].Key)
	}
	return cm
}

func (cm partSnapChunkMeta) matches(entries []PartSnapEntry) bool {
	if cm.count != len(entries) {
		return false
	}
	if cm.count == 0 {
		return true
	}
	return bytes.Equal(cm.firstKey, entries[0].Key) &&
		bytes.Equal(cm.lastKey, entries[len(entries)-1].Key) &&
		cm.digest == computePartSnapChunkDigest(entries)
}

const (
	// partControlTag distinguishes replicated partition control ops from
	// data mutation batches (KV opcodes 1..6, Queue WALOp 0x01, Outbox 0xF1)
	// inside wal.RecPartitionBatch envelopes.
	partControlTag byte = 0xF0

	partOpInit        byte = 1 // [tag:1][op:1][epoch:8] = 10B
	partOpSnapInstall byte = 2 // [tag:1][op:1][snapSeq:8][snapEpoch:8][incarnation:8][opt targetGen:8][opt snapDigest:8][opt coldLogDigest:8] = 26/34/42/50B
	partOpFreeze      byte = 3 // [tag:1][op:1][frozenEpoch:8][frozenAtSeq:8] = 18B
	partOpUnfreeze    byte = 4 // [tag:1][op:1][expectedEpoch:8][newEpoch:8] = 18B
	partOpActivate    byte = 5 // [tag:1][op:1][epoch:8][expectedSeq:8] = 18B
	partOpReclaim     byte = 6 // [tag:1][op:1][reclaimBelowEpoch:8] = 10B
)

type partControlOp struct {
	op                byte
	epoch             partition.OwnershipEpoch
	expectedEpoch     partition.OwnershipEpoch
	newEpoch          partition.OwnershipEpoch
	frozenEpoch       partition.OwnershipEpoch
	frozenAtSeq       partition.PartitionSeq
	snapSeq           partition.PartitionSeq
	snapEpoch         partition.OwnershipEpoch
	incarnation       uint64
	targetGen         uint64
	snapDigest        uint64
	coldLogDigest     uint64
	expectedSeq       partition.PartitionSeq
	reclaimBelowEpoch partition.OwnershipEpoch
}

func isPartControlPayload(payload []byte) bool {
	return len(payload) > 0 && payload[0] == partControlTag
}

// encodePartControlPayload encodes a replicated partition control op while
// preserving byte-for-byte wire compatibility:
//   - includeColdLogDigest == false (KVGroup): 26/34/42B for partOpSnapInstall
//   - includeColdLogDigest == true (QueueGroup/RunGroup): 50B for partOpSnapInstall
func encodePartControlPayload(op partControlOp, includeColdLogDigest bool) ([]byte, error) {
	switch op.op {
	case partOpInit:
		if !op.epoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 10)
		buf[0] = partControlTag
		buf[1] = partOpInit
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.epoch))
		return buf, nil

	case partOpSnapInstall:
		if !op.snapEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		bufLen := 26
		if includeColdLogDigest {
			bufLen = 50
		} else if op.snapDigest > 0 {
			bufLen = 42
		} else if op.targetGen > 0 {
			bufLen = 34
		}
		buf := make([]byte, bufLen)
		buf[0] = partControlTag
		buf[1] = partOpSnapInstall
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.snapSeq))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.snapEpoch))
		binary.BigEndian.PutUint64(buf[18:26], op.incarnation)
		if bufLen >= 34 {
			binary.BigEndian.PutUint64(buf[26:34], op.targetGen)
		}
		if bufLen >= 42 {
			binary.BigEndian.PutUint64(buf[34:42], op.snapDigest)
		}
		if bufLen >= 50 {
			binary.BigEndian.PutUint64(buf[42:50], op.coldLogDigest)
		}
		return buf, nil

	case partOpFreeze:
		if !op.frozenEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = partControlTag
		buf[1] = partOpFreeze
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.frozenEpoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.frozenAtSeq))
		return buf, nil

	case partOpUnfreeze:
		if !op.expectedEpoch.Valid() || !op.newEpoch.Valid() || op.newEpoch <= op.expectedEpoch {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = partControlTag
		buf[1] = partOpUnfreeze
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.expectedEpoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.newEpoch))
		return buf, nil

	case partOpActivate:
		if !op.epoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = partControlTag
		buf[1] = partOpActivate
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.epoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.expectedSeq))
		return buf, nil

	case partOpReclaim:
		if !op.reclaimBelowEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 10)
		buf[0] = partControlTag
		buf[1] = partOpReclaim
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.reclaimBelowEpoch))
		return buf, nil

	default:
		return nil, fmt.Errorf("%w: unknown partition control op %d", ErrInvalidMessage, op.op)
	}
}

func decodePartControlPayload(payload []byte) (partControlOp, error) {
	if len(payload) < 2 || payload[0] != partControlTag {
		return partControlOp{}, fmt.Errorf("%w: invalid partition control tag", ErrInvalidMessage)
	}
	var out partControlOp
	out.op = payload[1]
	switch out.op {
	case partOpInit:
		if len(payload) != 10 {
			return partControlOp{}, fmt.Errorf("%w: PartOpInit length %d != 10", ErrInvalidMessage, len(payload))
		}
		out.epoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		if !out.epoch.Valid() {
			return partControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case partOpSnapInstall:
		if len(payload) != 26 && len(payload) != 34 && len(payload) != 42 && len(payload) != 50 {
			return partControlOp{}, fmt.Errorf("%w: PartOpSnapInstall length %d not in {26,34,42,50}", ErrInvalidMessage, len(payload))
		}
		out.snapSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[2:10]))
		out.snapEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[10:18]))
		out.incarnation = binary.BigEndian.Uint64(payload[18:26])
		if len(payload) >= 34 {
			out.targetGen = binary.BigEndian.Uint64(payload[26:34])
		}
		if len(payload) >= 42 {
			out.snapDigest = binary.BigEndian.Uint64(payload[34:42])
		}
		if len(payload) >= 50 {
			out.coldLogDigest = binary.BigEndian.Uint64(payload[42:50])
		}
		if !out.snapEpoch.Valid() {
			return partControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case partOpFreeze:
		if len(payload) != 18 {
			return partControlOp{}, fmt.Errorf("%w: PartOpFreeze length %d != 18", ErrInvalidMessage, len(payload))
		}
		out.frozenEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.frozenAtSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[10:18]))
		if !out.frozenEpoch.Valid() {
			return partControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case partOpUnfreeze:
		if len(payload) != 18 {
			return partControlOp{}, fmt.Errorf("%w: PartOpUnfreeze length %d != 18", ErrInvalidMessage, len(payload))
		}
		out.expectedEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.newEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[10:18]))
		if !out.expectedEpoch.Valid() || !out.newEpoch.Valid() || out.newEpoch <= out.expectedEpoch {
			return partControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case partOpActivate:
		if len(payload) != 18 {
			return partControlOp{}, fmt.Errorf("%w: PartOpActivate length %d != 18", ErrInvalidMessage, len(payload))
		}
		out.epoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.expectedSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[10:18]))
		if !out.epoch.Valid() {
			return partControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case partOpReclaim:
		if len(payload) != 10 {
			return partControlOp{}, fmt.Errorf("%w: PartOpReclaim length %d != 10", ErrInvalidMessage, len(payload))
		}
		out.reclaimBelowEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		if !out.reclaimBelowEpoch.Valid() {
			return partControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	default:
		return partControlOp{}, fmt.Errorf("%w: unknown partition control op %d", ErrInvalidMessage, out.op)
	}
}

// encodePartControlEnvelope wraps a partition control op in a 29-byte
// partition.MutationEnvelope.
//
// Invariant: PartitionSeq advances ONLY on data mutations. Control ops stamp
// FirstSeq = max(curPartSeq, 1) and BatchCount = 1 so the envelope satisfies
// MutationEnvelope.Validate() without introducing gaps into contiguous data
// PartitionSeq streams.
func encodePartControlEnvelope(
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	curPartSeq partition.PartitionSeq,
	op partControlOp,
	includeColdLogDigest bool,
) ([]byte, error) {
	inner, err := encodePartControlPayload(op, includeColdLogDigest)
	if err != nil {
		return nil, err
	}
	firstSeq := curPartSeq
	if firstSeq == 0 {
		firstSeq = 1
	}
	env := partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: epoch,
		FirstSeq:       firstSeq,
		BatchCount:     1,
		Payload:        inner,
	}
	return partition.EncodeEnvelope(env)
}
