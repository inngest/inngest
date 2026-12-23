package partgroup

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/wire"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
)

var snapIDSaltSeq atomic.Uint64

// NextSnapIDSalt returns a non-zero process-unique salt mixed into allocated
// partition snapshot session IDs so restarted or sibling groups never collide.
func NextSnapIDSalt() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	v := binary.LittleEndian.Uint64(b[:]) ^ snapIDSaltSeq.Add(0x9e3779b97f4a7c15)
	if v == 0 {
		v = 1
	}
	return v
}

const (
	SnapFNVOffset64 uint64 = 14695981039346656037
	SnapFNVPrime64  uint64 = 1099511628211
)

// SnapDigestState computes a chunk-boundary-independent 64-bit FNV-1a digest
// incrementally in O(1) RAM by hashing each (len(k), k, len(v), v) tuple as
// entries stream in and mixing total entry count once at Finalize.
type SnapDigestState struct {
	hash  uint64
	count uint64
}

func NewSnapDigestState() SnapDigestState {
	return SnapDigestState{hash: SnapFNVOffset64}
}

func SnapFNVWrite(h uint64, b []byte) uint64 {
	for _, c := range b {
		h ^= uint64(c)
		h *= SnapFNVPrime64
	}
	return h
}

func SnapFNVWriteUint32(h uint64, v uint32) uint64 {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], v)
	return SnapFNVWrite(h, buf[:])
}

func SnapFNVWriteUint64(h uint64, v uint64) uint64 {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	return SnapFNVWrite(h, buf[:])
}

func (s *SnapDigestState) Add(k, v []byte) {
	h := s.hash
	if h == 0 {
		h = SnapFNVOffset64
	}
	h = SnapFNVWriteUint32(h, uint32(len(k)))
	h = SnapFNVWrite(h, k)
	h = SnapFNVWriteUint32(h, uint32(len(v)))
	h = SnapFNVWrite(h, v)
	s.hash = h
	s.count++
}

func (s SnapDigestState) Finalize() uint64 {
	h := s.hash
	if h == 0 {
		h = SnapFNVOffset64
	}
	h = SnapFNVWriteUint64(h, s.count)
	if h == 0 {
		h = 1
	}
	return h
}

func ComputeSnapDigest(entries []pebblepool.Entry) uint64 {
	st := NewSnapDigestState()
	for i := range entries {
		st.Add(entries[i].Key, entries[i].Value)
	}
	return st.Finalize()
}

func ComputeSnapChunkDigest(entries []wire.PartSnapEntry) uint64 {
	st := NewSnapDigestState()
	for i := range entries {
		st.Add(entries[i].Key, entries[i].Value)
	}
	return st.Finalize()
}

// SnapChunkMeta summarizes one live-migration snapshot chunk in O(1) RAM so
// idempotent retries can be verified without buffering full chunk payloads.
type SnapChunkMeta struct {
	Count    int
	FirstKey []byte
	LastKey  []byte
	Digest   uint64
}

func MakeSnapChunkMeta(entries []wire.PartSnapEntry) SnapChunkMeta {
	cm := SnapChunkMeta{
		Count:  len(entries),
		Digest: ComputeSnapChunkDigest(entries),
	}
	if len(entries) > 0 {
		cm.FirstKey = bytes.Clone(entries[0].Key)
		cm.LastKey = bytes.Clone(entries[len(entries)-1].Key)
	}
	return cm
}

func (cm SnapChunkMeta) Matches(entries []wire.PartSnapEntry) bool {
	if cm.Count != len(entries) {
		return false
	}
	if cm.Count == 0 {
		return true
	}
	return bytes.Equal(cm.FirstKey, entries[0].Key) &&
		bytes.Equal(cm.LastKey, entries[len(entries)-1].Key) &&
		cm.Digest == ComputeSnapChunkDigest(entries)
}

const (
	// ControlTag distinguishes replicated partition control ops from data
	// mutation batches (KV opcodes 1..6, Queue WALOp 0x01, Outbox 0xF1)
	// inside wal.RecPartitionBatch envelopes.
	ControlTag byte = 0xF0

	OpInit        byte = 1 // [tag:1][op:1][epoch:8] = 10B
	OpSnapInstall byte = 2 // [tag:1][op:1][snapSeq:8][snapEpoch:8][incarnation:8][opt targetGen:8][opt snapDigest:8][opt coldLogDigest:8] = 26/34/42/50B
	OpFreeze      byte = 3 // [tag:1][op:1][frozenEpoch:8][frozenAtSeq:8] = 18B
	OpUnfreeze    byte = 4 // [tag:1][op:1][expectedEpoch:8][newEpoch:8] = 18B
	OpActivate    byte = 5 // [tag:1][op:1][epoch:8][expectedSeq:8] = 18B
	OpReclaim     byte = 6 // [tag:1][op:1][reclaimBelowEpoch:8] = 10B
)

// ControlOp represents one replicated partition lifecycle control operation
// carried inside a wal.RecPartitionBatch MutationEnvelope.
type ControlOp struct {
	Op                byte
	Epoch             partition.OwnershipEpoch
	ExpectedEpoch     partition.OwnershipEpoch
	NewEpoch          partition.OwnershipEpoch
	FrozenEpoch       partition.OwnershipEpoch
	FrozenAtSeq       partition.PartitionSeq
	SnapSeq           partition.PartitionSeq
	SnapEpoch         partition.OwnershipEpoch
	Incarnation       uint64
	TargetGen         uint64
	SnapDigest        uint64
	ColdLogDigest     uint64
	ExpectedSeq       partition.PartitionSeq
	ReclaimBelowEpoch partition.OwnershipEpoch
}

func IsControlPayload(payload []byte) bool {
	return len(payload) > 0 && payload[0] == ControlTag
}

// EncodeControlPayload encodes a replicated partition control op while
// preserving byte-for-byte wire compatibility:
//   - includeColdLogDigest == false (KVGroup): 26/34/42B for OpSnapInstall
//   - includeColdLogDigest == true (QueueGroup/RunGroup): 50B for OpSnapInstall
func EncodeControlPayload(op ControlOp, includeColdLogDigest bool) ([]byte, error) {
	switch op.Op {
	case OpInit:
		if !op.Epoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 10)
		buf[0] = ControlTag
		buf[1] = OpInit
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.Epoch))
		return buf, nil

	case OpSnapInstall:
		if !op.SnapEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		bufLen := 26
		if includeColdLogDigest {
			bufLen = 50
		} else if op.SnapDigest > 0 {
			bufLen = 42
		} else if op.TargetGen > 0 {
			bufLen = 34
		}
		buf := make([]byte, bufLen)
		buf[0] = ControlTag
		buf[1] = OpSnapInstall
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.SnapSeq))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.SnapEpoch))
		binary.BigEndian.PutUint64(buf[18:26], op.Incarnation)
		if bufLen >= 34 {
			binary.BigEndian.PutUint64(buf[26:34], op.TargetGen)
		}
		if bufLen >= 42 {
			binary.BigEndian.PutUint64(buf[34:42], op.SnapDigest)
		}
		if bufLen >= 50 {
			binary.BigEndian.PutUint64(buf[42:50], op.ColdLogDigest)
		}
		return buf, nil

	case OpFreeze:
		if !op.FrozenEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = ControlTag
		buf[1] = OpFreeze
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.FrozenEpoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.FrozenAtSeq))
		return buf, nil

	case OpUnfreeze:
		if !op.ExpectedEpoch.Valid() || !op.NewEpoch.Valid() || op.NewEpoch <= op.ExpectedEpoch {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = ControlTag
		buf[1] = OpUnfreeze
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.ExpectedEpoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.NewEpoch))
		return buf, nil

	case OpActivate:
		if !op.Epoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = ControlTag
		buf[1] = OpActivate
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.Epoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.ExpectedSeq))
		return buf, nil

	case OpReclaim:
		if !op.ReclaimBelowEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 10)
		buf[0] = ControlTag
		buf[1] = OpReclaim
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.ReclaimBelowEpoch))
		return buf, nil

	default:
		return nil, fmt.Errorf("%w: unknown partition control op %d", wire.ErrInvalidMessage, op.Op)
	}
}

func DecodeControlPayload(payload []byte) (ControlOp, error) {
	if len(payload) < 2 || payload[0] != ControlTag {
		return ControlOp{}, fmt.Errorf("%w: invalid partition control tag", wire.ErrInvalidMessage)
	}
	var out ControlOp
	out.Op = payload[1]
	switch out.Op {
	case OpInit:
		if len(payload) != 10 {
			return ControlOp{}, fmt.Errorf("%w: PartOpInit length %d != 10", wire.ErrInvalidMessage, len(payload))
		}
		out.Epoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		if !out.Epoch.Valid() {
			return ControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case OpSnapInstall:
		if len(payload) != 26 && len(payload) != 34 && len(payload) != 42 && len(payload) != 50 {
			return ControlOp{}, fmt.Errorf("%w: PartOpSnapInstall length %d not in {26,34,42,50}", wire.ErrInvalidMessage, len(payload))
		}
		out.SnapSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[2:10]))
		out.SnapEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[10:18]))
		out.Incarnation = binary.BigEndian.Uint64(payload[18:26])
		if len(payload) >= 34 {
			out.TargetGen = binary.BigEndian.Uint64(payload[26:34])
		}
		if len(payload) >= 42 {
			out.SnapDigest = binary.BigEndian.Uint64(payload[34:42])
		}
		if len(payload) >= 50 {
			out.ColdLogDigest = binary.BigEndian.Uint64(payload[42:50])
		}
		if !out.SnapEpoch.Valid() {
			return ControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case OpFreeze:
		if len(payload) != 18 {
			return ControlOp{}, fmt.Errorf("%w: PartOpFreeze length %d != 18", wire.ErrInvalidMessage, len(payload))
		}
		out.FrozenEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.FrozenAtSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[10:18]))
		if !out.FrozenEpoch.Valid() {
			return ControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case OpUnfreeze:
		if len(payload) != 18 {
			return ControlOp{}, fmt.Errorf("%w: PartOpUnfreeze length %d != 18", wire.ErrInvalidMessage, len(payload))
		}
		out.ExpectedEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.NewEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[10:18]))
		if !out.ExpectedEpoch.Valid() || !out.NewEpoch.Valid() || out.NewEpoch <= out.ExpectedEpoch {
			return ControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case OpActivate:
		if len(payload) != 18 {
			return ControlOp{}, fmt.Errorf("%w: PartOpActivate length %d != 18", wire.ErrInvalidMessage, len(payload))
		}
		out.Epoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.ExpectedSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[10:18]))
		if !out.Epoch.Valid() {
			return ControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case OpReclaim:
		if len(payload) != 10 {
			return ControlOp{}, fmt.Errorf("%w: PartOpReclaim length %d != 10", wire.ErrInvalidMessage, len(payload))
		}
		out.ReclaimBelowEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		if !out.ReclaimBelowEpoch.Valid() {
			return ControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	default:
		return ControlOp{}, fmt.Errorf("%w: unknown partition control op %d", wire.ErrInvalidMessage, out.Op)
	}
}

// EncodeControlEnvelope wraps a partition control op in a 29-byte
// partition.MutationEnvelope.
//
// Invariant: PartitionSeq advances ONLY on data mutations. Control ops stamp
// FirstSeq = max(curPartSeq, 1) and BatchCount = 1 so the envelope satisfies
// MutationEnvelope.Validate() without introducing gaps into contiguous data
// PartitionSeq streams.
func EncodeControlEnvelope(
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	curPartSeq partition.PartitionSeq,
	op ControlOp,
	includeColdLogDigest bool,
) ([]byte, error) {
	inner, err := EncodeControlPayload(op, includeColdLogDigest)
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
