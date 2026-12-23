package wire

import (
	"errors"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// Partition migration internal cluster RPC wire message IDs (192..209).
// All IDs in this namespace lie outside IsClientMessageID (32..63 and 128..191).
const (
	MinPartMigMsgID uint8 = 192
	MaxPartMigMsgID uint8 = 209

	MsgPartSnapReadReq     uint8 = 192
	MsgPartSnapReadResp    uint8 = 193
	MsgPartSnapInstallReq  uint8 = 194
	MsgPartSnapInstallResp uint8 = 195
	MsgPartTailFetchReq    uint8 = 196
	MsgPartTailFetchResp   uint8 = 197
	MsgPartTailInstallReq  uint8 = 198
	MsgPartTailInstallResp uint8 = 199
	MsgPartFreezeReq       uint8 = 200
	MsgPartFreezeResp      uint8 = 201
	MsgPartStatusReq       uint8 = 202
	MsgPartStatusResp      uint8 = 203
	MsgPartActivateReq     uint8 = 204
	MsgPartActivateResp    uint8 = 205
	MsgPartUnfreezeReq     uint8 = 206
	MsgPartUnfreezeResp    uint8 = 207
	MsgPartReclaimReq      uint8 = 208
	MsgPartReclaimResp     uint8 = 209
)

// IsPartitionMigrationMessageID reports whether msgID belongs to the internal
// partition migration RPC namespace (192..209).
func IsPartitionMigrationMessageID(msgID uint8) bool {
	return msgID >= MinPartMigMsgID && msgID <= MaxPartMigMsgID
}

var (
	// ErrPartFrozen is returned when a mutation or read reaches a partition
	// that has been durably frozen for migration.
	ErrPartFrozen = errors.New("cluster: partition frozen")

	// ErrPartStaleEpoch is returned when a partition RPC carries an
	// OwnershipEpoch strictly older than the group's authoritative epoch.
	// Wraps partition.ErrStaleOwnershipEpoch (and partition.ErrOwnershipEpochMismatch).
	ErrPartStaleEpoch error = &wireWrappedError{
		msg:      "cluster: partition stale ownership epoch",
		sentinel: partition.ErrStaleOwnershipEpoch,
	}

	// ErrPartFutureEpoch is returned when a partition RPC carries an
	// OwnershipEpoch strictly newer than the group's local epoch (lagging group).
	// Wraps partition.ErrFutureOwnershipEpoch (and partition.ErrOwnershipEpochMismatch).
	ErrPartFutureEpoch error = &wireWrappedError{
		msg:      "cluster: partition future ownership epoch",
		sentinel: partition.ErrFutureOwnershipEpoch,
	}

	// ErrPartNotFound is returned when a group does not host the requested
	// logical partition. Wraps topology.ErrPartitionNotFound.
	ErrPartNotFound error = &wireWrappedError{
		msg:      "cluster: partition not found on group",
		sentinel: topology.ErrPartitionNotFound,
	}

	// ErrPartSeqGap is returned when streamed tail batches are non-contiguous,
	// out of order, or exceed the source's committed/frozen sequence watermark.
	// Wraps partition.ErrNonContiguousSeq.
	ErrPartSeqGap error = &wireWrappedError{
		msg:      "cluster: partition sequence gap",
		sentinel: partition.ErrNonContiguousSeq,
	}

	// ErrPartReclaimed is returned when a request targets a partition whose
	// local state on the group has already been reclaimed after cutover.
	ErrPartReclaimed = errors.New("cluster: partition reclaimed")

	// ErrPartTargetDead is returned when the target replication group of a
	// partition migration is unavailable or dead.
	ErrPartTargetDead = errors.New("cluster: partition migration target group unavailable")
)

// PartErrorCode identifies structured partition-migration errors preserved
// across the wire alongside standard cluster WireError codes.
type PartErrorCode uint16

const (
	PartErrNone PartErrorCode = iota
	PartErrGeneric
	PartErrFrozen
	PartErrStaleEpoch
	PartErrFutureEpoch
	PartErrNotFound
	PartErrSeqGap
	PartErrReclaimed
	PartErrTargetDead
	// PartErrWire delegates to WireError so standard cluster/storage errors
	// (NotPrimaryError, WrongShardError, wal.ErrWALHalted, etc.) round-trip
	// without losing typed hints or sentinels.
	PartErrWire
)

// PartWireError carries a structured partition-migration RPC error.
type PartWireError struct {
	Code PartErrorCode
	Msg  string
	Wire WireError
}

// OK reports whether pe represents no error.
func (pe PartWireError) OK() bool {
	return pe.Code == PartErrNone
}

// Err converts pe back into a Go error preserving sentinel equality.
func (pe PartWireError) Err() error {
	return DecodePartError(pe)
}

// EncodePartError converts err into a structured PartWireError.
func EncodePartError(err error) PartWireError {
	if err == nil {
		return PartWireError{Code: PartErrNone}
	}
	switch {
	case errors.Is(err, ErrPartFrozen):
		return PartWireError{Code: PartErrFrozen, Msg: err.Error()}
	case errors.Is(err, ErrPartStaleEpoch) || errors.Is(err, partition.ErrStaleOwnershipEpoch):
		return PartWireError{Code: PartErrStaleEpoch, Msg: err.Error()}
	case errors.Is(err, ErrPartFutureEpoch) || errors.Is(err, partition.ErrFutureOwnershipEpoch):
		return PartWireError{Code: PartErrFutureEpoch, Msg: err.Error()}
	case errors.Is(err, ErrPartNotFound) || errors.Is(err, topology.ErrPartitionNotFound):
		return PartWireError{Code: PartErrNotFound, Msg: err.Error()}
	case errors.Is(err, ErrPartSeqGap) || errors.Is(err, partition.ErrNonContiguousSeq):
		return PartWireError{Code: PartErrSeqGap, Msg: err.Error()}
	case errors.Is(err, ErrPartReclaimed):
		return PartWireError{Code: PartErrReclaimed, Msg: err.Error()}
	case errors.Is(err, ErrPartTargetDead):
		return PartWireError{Code: PartErrTargetDead, Msg: err.Error()}
	default:
		we := EncodeWireError(err)
		if we.Code != WireErrGeneric {
			return PartWireError{Code: PartErrWire, Wire: we}
		}
		return PartWireError{Code: PartErrGeneric, Msg: err.Error()}
	}
}

// DecodePartError reconstructs a Go error from pe, preserving errors.Is
// matching against partition migration sentinels and cluster WireError types.
func DecodePartError(pe PartWireError) error {
	switch pe.Code {
	case PartErrNone:
		return nil
	case PartErrFrozen:
		return wrapSentinel(ErrPartFrozen, pe.Msg)
	case PartErrStaleEpoch:
		return wrapSentinel(ErrPartStaleEpoch, pe.Msg)
	case PartErrFutureEpoch:
		return wrapSentinel(ErrPartFutureEpoch, pe.Msg)
	case PartErrNotFound:
		return wrapSentinel(ErrPartNotFound, pe.Msg)
	case PartErrSeqGap:
		return wrapSentinel(ErrPartSeqGap, pe.Msg)
	case PartErrReclaimed:
		return wrapSentinel(ErrPartReclaimed, pe.Msg)
	case PartErrTargetDead:
		return wrapSentinel(ErrPartTargetDead, pe.Msg)
	case PartErrWire:
		if pe.Wire.Code == WireErrNone {
			return errors.New("cluster: malformed remote partition wire error")
		}
		return DecodeWireError(pe.Wire)
	default:
		if pe.Msg == "" {
			return errors.New("cluster: remote partition error")
		}
		return errors.New(pe.Msg)
	}
}

// PartSnapEntry carries one logical (key, value) record in a partition
// migration snapshot chunk.
type PartSnapEntry struct {
	Key   []byte
	Value []byte
}

// PartSnapReadReq pulls a logical snapshot chunk at a consistent committed
// SnapSeq from the source group primary (Step 1b / Retarget snapshot).
// When CloseOnly is true, the source closes the matching snapshot read session
// (or all sessions for PartitionID/OwnershipEpoch if SnapID == 0) without
// returning chunk entries, releasing pinned snapshots and coldlog movePins.
type PartSnapReadReq struct {
	GroupID        uint32
	PartitionID    partition.PartitionID
	OwnershipEpoch partition.OwnershipEpoch
	SnapID         uint64
	Cursor         []byte
	MaxBytes       uint32
	CloseOnly      bool
}

// PartSnapReadResp returns one logical snapshot chunk from the source group.
type PartSnapReadResp struct {
	SnapID         uint64
	SnapSeq        partition.PartitionSeq
	OwnershipEpoch partition.OwnershipEpoch
	Entries        []PartSnapEntry
	NextCursor     []byte
	Done           bool
	Err            PartWireError
}

// PartSnapInstallReq pushes a logical snapshot chunk onto the destination group
// primary. When Final is true, the destination atomically commits the snapshot
// at SnapSeq and marks SnapInstalled = true. TargetGen carries the monotonic
// control-plane migration generation to fence stale chunks from canceled or
// retargeted attempts at the same OwnershipEpoch. ChunkIndex carries the
// zero-based contiguous chunk sequence number so a destination whose staging
// buffer was evicted fails closed instead of committing a truncated snapshot.
type PartSnapInstallReq struct {
	GroupID       uint32
	PartitionID   partition.PartitionID
	ExpectedEpoch partition.OwnershipEpoch
	SnapID        uint64
	SnapSeq       partition.PartitionSeq
	Entries       []PartSnapEntry
	Final         bool
	TargetGen     uint64
	ChunkIndex    uint64
}

// PartSnapInstallResp acknowledges a PartSnapInstallReq.
type PartSnapInstallResp struct {
	DurableSeq    partition.PartitionSeq
	SnapInstalled bool
	Err           PartWireError
}

// PartTailBatch carries one contiguous committed mutation batch from the source
// partition log covering [FirstSeq, FirstSeq+BatchCount-1].
type PartTailBatch struct {
	FirstSeq   partition.PartitionSeq
	BatchCount uint32
	Payload    []byte
}

// LastSeq returns the inclusive final PartitionSeq of b without uint64 overflow.
func (b PartTailBatch) LastSeq() (partition.PartitionSeq, error) {
	if !b.FirstSeq.Valid() {
		return 0, partition.ErrInvalidPartitionSeq
	}
	if b.BatchCount == 0 {
		return 0, partition.ErrInvalidBatchCount
	}
	delta := uint64(b.BatchCount - 1)
	if delta > math.MaxUint64-uint64(b.FirstSeq) {
		return 0, partition.ErrPartitionSeqOverflow
	}
	return b.FirstSeq + partition.PartitionSeq(delta), nil
}

// PartTailFetchReq requests strictly committed tail batches after AfterSeq from
// the source group primary (Step 2 live tail and Step 4 frozen tail).
type PartTailFetchReq struct {
	GroupID        uint32
	PartitionID    partition.PartitionID
	OwnershipEpoch partition.OwnershipEpoch
	AfterSeq       partition.PartitionSeq
	MaxBytes       uint32
}

// PartTailFetchResp returns strictly committed tail batches along with the
// source's committed and freeze watermarks.
type PartTailFetchResp struct {
	Batches      []PartTailBatch
	CommittedSeq partition.PartitionSeq
	Frozen       bool
	FrozenAtSeq  partition.PartitionSeq
	Err          PartWireError
}

// PartTailInstallReq installs contiguous committed tail batches onto the
// destination group primary. TargetGen carries the monotonic control-plane
// migration generation to fence stale tail installs across retries/retargets.
type PartTailInstallReq struct {
	GroupID       uint32
	PartitionID   partition.PartitionID
	ExpectedEpoch partition.OwnershipEpoch
	Batches       []PartTailBatch
	TargetGen     uint64
}

// PartTailInstallResp acknowledges durable installation of tail batches on the
// destination group.
type PartTailInstallResp struct {
	DurableSeq partition.PartitionSeq
	Err        PartWireError
}

// PartFreezeReq delivers a durable Step 3 freeze command to the source group
// primary, fenced by ExpectedEpoch.
type PartFreezeReq struct {
	GroupID       uint32
	PartitionID   partition.PartitionID
	ExpectedEpoch partition.OwnershipEpoch
}

// PartFreezeResp reports whether the freeze record has quorum-committed on the
// source group and its exact FrozenAtSeq cut F.
//
// Quorum-commit invariant: Committed MUST only be true after the freeze WAL
// record is quorum-committed across the replication group (never merely
// appended/uncommitted, which could be truncated on primary failover).
type PartFreezeResp struct {
	FrozenAtSeq partition.PartitionSeq
	Committed   bool
	Err         PartWireError
}

// PartStatusReq queries a group's local durable migration and ownership status
// for PartitionID (used for idempotent orchestration and CoordinatorRecover).
type PartStatusReq struct {
	GroupID     uint32
	PartitionID partition.PartitionID
}

// PartStatusResp reports a group's local durable partition state.
//
// Quorum-commit invariant: Frozen == true, FrozenAtSeq, and DurableSeq MUST
// strictly reflect quorum-committed state (never merely appended/uncommitted
// local WAL records that could be lost on primary failover).
type PartStatusResp struct {
	LocalEpoch    partition.OwnershipEpoch
	Active        bool
	Frozen        bool
	FrozenAtSeq   partition.PartitionSeq
	Reclaimed     bool
	SnapInstalled bool
	SnapEpoch     partition.OwnershipEpoch
	DurableSeq    partition.PartitionSeq
	Err           PartWireError
}

// PartActivateReq delivers Step 6 activation to the newly published owner group,
// fenced by Epoch, ExpectedSeq, and TargetGen.
//
// Hard-fencing contract (ClusterPartitionMove.tla ActivateDest):
// The destination group MUST validate (Epoch == cpEpoch && OwnerGroupID == GroupID)
// against the control plane and MUST NOT serve client writes or linearizable
// reads until CP has durably committed OwnerActivated == true for this Epoch.
// Serving writes while OwnerActivated == false would allow a concurrent
// RecoverDeadDest rollback to lose committed writes and violate
// SingleAuthoritativeOwner / MonotonicPartitionSeq.
type PartActivateReq struct {
	GroupID     uint32
	PartitionID partition.PartitionID
	Epoch       partition.OwnershipEpoch
	ExpectedSeq partition.PartitionSeq
	TargetGen   uint64
}

// PartActivateResp acknowledges Step 6 activation on the destination group.
type PartActivateResp struct {
	Activated bool
	Err       PartWireError
}

// PartUnfreezeReq delivers an abort/rollback unfreeze command to a frozen
// source group, CAS-checking ExpectedEpoch and advancing local epoch to NewEpoch.
type PartUnfreezeReq struct {
	GroupID       uint32
	PartitionID   partition.PartitionID
	ExpectedEpoch partition.OwnershipEpoch
	NewEpoch      partition.OwnershipEpoch
}

// PartUnfreezeResp acknowledges unfreeze on the source group.
type PartUnfreezeResp struct {
	Unfrozen bool
	Err      PartWireError
}

// PartReclaimReq delivers Step 7 safe reclamation (or stale non-owner target
// cleanup) strictly after the authoritative owner is active at
// ReclaimBelowEpoch. ExpectedLocalEpoch and ExpectedSnapEpoch (when non-zero)
// fence delayed reclaims against wiping a freshly staged copy at the same epoch.
type PartReclaimReq struct {
	GroupID            uint32
	PartitionID        partition.PartitionID
	ReclaimBelowEpoch  partition.OwnershipEpoch
	TargetGen          uint64
	ExpectedLocalEpoch partition.OwnershipEpoch
	ExpectedSnapEpoch  partition.OwnershipEpoch
}

// PartReclaimResp acknowledges Step 7 reclamation on the former source group.
type PartReclaimResp struct {
	Reclaimed bool
	Err       PartWireError
}
