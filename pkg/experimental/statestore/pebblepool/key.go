package pebblepool

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

const (
	// Physical keyspace namespace prefixes (disjoint byte [0]).
	nsGroupMeta byte = 0x00 // 0x00 | groupID(4B BE) -> GroupMeta
	nsPartMeta  byte = 0x01 // 0x01 | groupID(4B BE) | partID(8B BE) -> PartitionMeta
	nsReclaim   byte = 0x02 // 0x02 | partID(8B BE) | incarnation(8B BE) -> ReclaimRecord
	nsData      byte = 0x03 // 0x03 | partID(8B BE) | incarnation(8B BE) | logicalKey...
	nsCounter   byte = 0x04 // 0x04 -> monotonic nextIncarnation (8B BE)

	// GroupMetaKeyLen is the physical key length for nsGroupMeta entries.
	GroupMetaKeyLen = 1 + 4
	// PartMetaKeyLen is the physical key length for nsPartMeta entries.
	PartMetaKeyLen = 1 + 4 + 8
	// ReclaimKeyLen is the physical key length for nsReclaim entries.
	ReclaimKeyLen = 1 + 8 + 8
	// DataPrefixLen is the fixed 17-byte physical prefix for nsData keys:
	// [0x03][partID:8B BE][incarnation:8B BE].
	DataPrefixLen = 1 + 8 + 8

	groupMetaVersion        uint8 = 1
	groupMetaValLen               = 1 + 8
	PartitionMetaVersion    uint8 = 1
	partMetaValLenV1Legacy        = 1 + 1 + 6*8 // 50 bytes
	partMetaValLenV1Reclaim       = 1 + 1 + 7*8 // 58 bytes
	partMetaValLen                = 1 + 1 + 9*8 // 74 bytes (+ StagingTargetGen + SnapDigest)
	reclaimValVersion       uint8 = 1
	reclaimValLen                 = 1 + 1 + 8 // 10 bytes
	counterValLen                 = 8
)

var (
	counterKey        = []byte{nsCounter}
	partMetaLower     = []byte{nsPartMeta}
	partMetaUpper     = []byte{nsPartMeta + 1}
	reclaimLowerBound = []byte{nsReclaim}
	reclaimUpperBound = []byte{nsReclaim + 1}
)

// PartitionState is the lifecycle state stored in PartitionMeta.
type PartitionState uint8

const (
	// StateActive indicates a live partition accepting reads and writes.
	StateActive PartitionState = 1
	// StateFrozen indicates a partition frozen for live migration cutover.
	StateFrozen PartitionState = 2
	// StateDeleted indicates a logically hidden partition pending physical reclamation.
	StateDeleted PartitionState = 3
	// StateStaging indicates a migration destination partition receiving
	// snapshot/tail data prior to activation (not serving client traffic).
	StateStaging PartitionState = 4
)

// Valid reports whether s is a defined PartitionState.
func (s PartitionState) Valid() bool {
	return s == StateActive || s == StateFrozen || s == StateDeleted || s == StateStaging
}

// String returns a human-readable representation of s.
func (s PartitionState) String() string {
	switch s {
	case StateActive:
		return "active"
	case StateFrozen:
		return "frozen"
	case StateDeleted:
		return "deleted"
	case StateStaging:
		return "staging"
	default:
		return fmt.Sprintf("unknown(%d)", uint8(s))
	}
}

// GroupMeta stores per-replication-group metadata persisted at [0x00][groupID].
type GroupMeta struct {
	AppliedGroupLSN uint64
}

// PartitionMeta stores per-(groupID, partID) metadata persisted at
// [0x01][groupID][partID]. Keying by (groupID, partID) ensures that during a
// same-node live migration (G1 -> G2 on the same pool DB), source and
// destination partition metadata never collide.
type PartitionMeta struct {
	Version             uint8
	State               PartitionState
	Incarnation         uint64
	AppliedGroupLSN     uint64
	AppliedPartitionSeq uint64
	OwnershipEpoch      uint64
	FrozenAtSeq         uint64
	FrozenEpoch         uint64
	ReclaimedBelowEpoch uint64
	StagingTargetGen    uint64
	SnapDigest          uint64
}

// ReclaimReason distinguishes pre-registered staging incarnations from retired
// incarnations in the persistent reclaim_queue ([0x02]).
type ReclaimReason uint8

const (
	// ReclaimReasonStaging marks an incarnation reserved for an in-flight import.
	ReclaimReasonStaging ReclaimReason = 1
	// ReclaimReasonRetired marks an incarnation retired by hide/replace.
	ReclaimReasonRetired ReclaimReason = 2
)

// ReclaimRecord is the decoded value of a persistent reclaim_queue entry.
type ReclaimRecord struct {
	Version       uint8
	Reason        ReclaimReason
	ScheduledAtNS int64
}

// ValidIncarnation reports whether inc is usable as a partition incarnation.
// Zero is reserved as unset/invalid and math.MaxUint64 is rejected so
// DataUpperBound (nextPrefix) never carries into partID.
func ValidIncarnation(inc uint64) bool {
	return inc != 0 && inc != math.MaxUint64
}

// EncodeGroupMetaKey encodes [0x00][groupID:4B BE] into dst.
func EncodeGroupMetaKey(dst *[GroupMetaKeyLen]byte, groupID uint32) []byte {
	dst[0] = nsGroupMeta
	binary.BigEndian.PutUint32(dst[1:5], groupID)
	return dst[:]
}

// EncodeGroupMeta encodes GroupMeta into dst.
func EncodeGroupMeta(dst *[groupMetaValLen]byte, m GroupMeta) []byte {
	dst[0] = groupMetaVersion
	binary.BigEndian.PutUint64(dst[1:9], m.AppliedGroupLSN)
	return dst[:]
}

// DecodeGroupMeta decodes a versioned GroupMeta value.
func DecodeGroupMeta(raw []byte) (GroupMeta, error) {
	if len(raw) != groupMetaValLen {
		return GroupMeta{}, fmt.Errorf("%w: group meta length %d != %d", ErrCorruptMeta, len(raw), groupMetaValLen)
	}
	if raw[0] != groupMetaVersion {
		return GroupMeta{}, fmt.Errorf("%w: unsupported group meta version %d", ErrCorruptMeta, raw[0])
	}
	return GroupMeta{
		AppliedGroupLSN: binary.BigEndian.Uint64(raw[1:9]),
	}, nil
}

// EncodePartMetaKey encodes [0x01][groupID:4B BE][partID:8B BE] into dst.
func EncodePartMetaKey(dst *[PartMetaKeyLen]byte, groupID uint32, partID partition.PartitionID) []byte {
	dst[0] = nsPartMeta
	binary.BigEndian.PutUint32(dst[1:5], groupID)
	binary.BigEndian.PutUint64(dst[5:13], uint64(partID))
	return dst[:]
}

// DecodePartMetaKey decodes [0x01][groupID:4B BE][partID:8B BE].
func DecodePartMetaKey(raw []byte) (groupID uint32, partID partition.PartitionID, err error) {
	if len(raw) != PartMetaKeyLen || raw[0] != nsPartMeta {
		return 0, 0, fmt.Errorf("%w: invalid partition meta key length %d", ErrInvalidKey, len(raw))
	}
	groupID = binary.BigEndian.Uint32(raw[1:5])
	partID = partition.PartitionID(binary.BigEndian.Uint64(raw[5:13]))
	if !partID.Valid() {
		return 0, 0, fmt.Errorf("%w: zero partition ID in meta key", ErrInvalidKey)
	}
	return groupID, partID, nil
}

// EncodePartMeta validates and encodes PartitionMeta into dst.
func EncodePartMeta(dst *[partMetaValLen]byte, m PartitionMeta) ([]byte, error) {
	if m.Version == 0 {
		m.Version = PartitionMetaVersion
	}
	if m.Version != PartitionMetaVersion {
		return nil, fmt.Errorf("%w: unsupported partition meta version %d", ErrInvalidMeta, m.Version)
	}
	if !m.State.Valid() {
		return nil, fmt.Errorf("%w: invalid partition state %d", ErrInvalidMeta, m.State)
	}
	if !ValidIncarnation(m.Incarnation) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidIncarnation, m.Incarnation)
	}
	dst[0] = m.Version
	dst[1] = byte(m.State)
	binary.BigEndian.PutUint64(dst[2:10], m.Incarnation)
	binary.BigEndian.PutUint64(dst[10:18], m.AppliedGroupLSN)
	binary.BigEndian.PutUint64(dst[18:26], m.AppliedPartitionSeq)
	binary.BigEndian.PutUint64(dst[26:34], m.OwnershipEpoch)
	binary.BigEndian.PutUint64(dst[34:42], m.FrozenAtSeq)
	binary.BigEndian.PutUint64(dst[42:50], m.FrozenEpoch)
	binary.BigEndian.PutUint64(dst[50:58], m.ReclaimedBelowEpoch)
	binary.BigEndian.PutUint64(dst[58:66], m.StagingTargetGen)
	binary.BigEndian.PutUint64(dst[66:74], m.SnapDigest)
	return dst[:], nil
}

// DecodePartMeta decodes a versioned binary PartitionMeta value.
func DecodePartMeta(raw []byte) (PartitionMeta, error) {
	if len(raw) != partMetaValLen && len(raw) != partMetaValLenV1Reclaim && len(raw) != partMetaValLenV1Legacy {
		return PartitionMeta{}, fmt.Errorf("%w: partition meta length %d != %d", ErrCorruptMeta, len(raw), partMetaValLen)
	}
	ver := raw[0]
	if ver != PartitionMetaVersion {
		return PartitionMeta{}, fmt.Errorf("%w: unsupported partition meta version %d", ErrCorruptMeta, ver)
	}
	state := PartitionState(raw[1])
	if !state.Valid() {
		return PartitionMeta{}, fmt.Errorf("%w: invalid partition state %d", ErrCorruptMeta, state)
	}
	inc := binary.BigEndian.Uint64(raw[2:10])
	if !ValidIncarnation(inc) {
		return PartitionMeta{}, fmt.Errorf("%w: invalid incarnation %d", ErrCorruptMeta, inc)
	}
	var (
		reclaimedBelow   uint64
		stagingTargetGen uint64
		snapDigest       uint64
	)
	if len(raw) >= partMetaValLenV1Reclaim {
		reclaimedBelow = binary.BigEndian.Uint64(raw[50:58])
	}
	if len(raw) == partMetaValLen {
		stagingTargetGen = binary.BigEndian.Uint64(raw[58:66])
		snapDigest = binary.BigEndian.Uint64(raw[66:74])
	}
	return PartitionMeta{
		Version:             ver,
		State:               state,
		Incarnation:         inc,
		AppliedGroupLSN:     binary.BigEndian.Uint64(raw[10:18]),
		AppliedPartitionSeq: binary.BigEndian.Uint64(raw[18:26]),
		OwnershipEpoch:      binary.BigEndian.Uint64(raw[26:34]),
		FrozenAtSeq:         binary.BigEndian.Uint64(raw[34:42]),
		FrozenEpoch:         binary.BigEndian.Uint64(raw[42:50]),
		ReclaimedBelowEpoch: reclaimedBelow,
		StagingTargetGen:    stagingTargetGen,
		SnapDigest:          snapDigest,
	}, nil
}

// EncodeReclaimKey encodes [0x02][partID:8B BE][incarnation:8B BE] into dst.
func EncodeReclaimKey(dst *[ReclaimKeyLen]byte, partID partition.PartitionID, inc uint64) ([]byte, error) {
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	if !ValidIncarnation(inc) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidIncarnation, inc)
	}
	dst[0] = nsReclaim
	binary.BigEndian.PutUint64(dst[1:9], uint64(partID))
	binary.BigEndian.PutUint64(dst[9:17], inc)
	return dst[:], nil
}

// DecodeReclaimKey decodes [0x02][partID:8B BE][incarnation:8B BE].
func DecodeReclaimKey(raw []byte) (partID partition.PartitionID, inc uint64, err error) {
	if len(raw) != ReclaimKeyLen || raw[0] != nsReclaim {
		return 0, 0, fmt.Errorf("%w: invalid reclaim key length %d", ErrInvalidKey, len(raw))
	}
	partID = partition.PartitionID(binary.BigEndian.Uint64(raw[1:9]))
	inc = binary.BigEndian.Uint64(raw[9:17])
	if !partID.Valid() {
		return 0, 0, fmt.Errorf("%w: zero partition ID in reclaim key", ErrInvalidKey)
	}
	if !ValidIncarnation(inc) {
		return 0, 0, fmt.Errorf("%w: invalid incarnation %d in reclaim key", ErrInvalidIncarnation, inc)
	}
	return partID, inc, nil
}

func encodeReclaimVal(dst *[reclaimValLen]byte, reason ReclaimReason, scheduledAtNS int64) []byte {
	dst[0] = reclaimValVersion
	dst[1] = byte(reason)
	binary.BigEndian.PutUint64(dst[2:10], uint64(scheduledAtNS))
	return dst[:]
}

func decodeReclaimVal(raw []byte) (ReclaimRecord, error) {
	if len(raw) != reclaimValLen {
		return ReclaimRecord{}, fmt.Errorf("%w: reclaim record length %d != %d", ErrCorruptMeta, len(raw), reclaimValLen)
	}
	if raw[0] != reclaimValVersion {
		return ReclaimRecord{}, fmt.Errorf("%w: unsupported reclaim record version %d", ErrCorruptMeta, raw[0])
	}
	return ReclaimRecord{
		Version:       raw[0],
		Reason:        ReclaimReason(raw[1]),
		ScheduledAtNS: int64(binary.BigEndian.Uint64(raw[2:10])),
	}, nil
}

// DataLowerBound returns the inclusive 17-byte physical lower bound prefix P =
// [0x03][partID:8B BE][inc:8B BE] for a partition incarnation's data keys.
func DataLowerBound(partID partition.PartitionID, inc uint64) ([]byte, error) {
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	if !ValidIncarnation(inc) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidIncarnation, inc)
	}
	var out [DataPrefixLen]byte
	out[0] = nsData
	binary.BigEndian.PutUint64(out[1:9], uint64(partID))
	binary.BigEndian.PutUint64(out[9:17], inc)
	return out[:], nil
}

// DataUpperBound returns the exclusive 17-byte physical upper bound
// nextPrefix(P) = [0x03][partID:8B BE][inc+1:8B BE] for a partition
// incarnation's data keys. Rejects inc == 0 or inc == math.MaxUint64 so
// incrementing inc never carries into partID.
func DataUpperBound(partID partition.PartitionID, inc uint64) ([]byte, error) {
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	if !ValidIncarnation(inc) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidIncarnation, inc)
	}
	var out [DataPrefixLen]byte
	out[0] = nsData
	binary.BigEndian.PutUint64(out[1:9], uint64(partID))
	binary.BigEndian.PutUint64(out[9:17], inc+1)
	return out[:], nil
}

// EncodeDataKey appends [0x03][partID:8B BE][inc:8B BE][logicalKey] to dst[:0].
func EncodeDataKey(dst []byte, prefix [DataPrefixLen]byte, logicalKey []byte) []byte {
	need := DataPrefixLen + len(logicalKey)
	if cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}
	copy(dst[:DataPrefixLen], prefix[:])
	copy(dst[DataPrefixLen:], logicalKey)
	return dst
}

func encodeCounterVal(dst *[counterValLen]byte, nextInc uint64) []byte {
	binary.BigEndian.PutUint64(dst[:], nextInc)
	return dst[:]
}

func decodeCounterVal(raw []byte) (uint64, error) {
	if len(raw) != counterValLen {
		return 0, fmt.Errorf("%w: counter length %d != %d", ErrCorruptMeta, len(raw), counterValLen)
	}
	return binary.BigEndian.Uint64(raw), nil
}
