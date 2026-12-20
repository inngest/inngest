package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// Additional client RPC wire message IDs within the client namespace (32..63).
const (
	MsgIncrementMetadataSize uint8 = 55
)

// ExecutionStateMask is an alias for record.SectionMask selecting which
// record sections a composite LoadSections call populates in a single round trip.
type ExecutionStateMask = record.SectionMask

const (
	MaskMetadata       ExecutionStateMask = record.SectionMeta
	MaskEvents         ExecutionStateMask = record.SectionEvents
	MaskSteps          ExecutionStateMask = record.SectionItems
	MaskStepInputs     ExecutionStateMask = record.SectionItemInputs
	MaskStack          ExecutionStateMask = record.SectionOrder
	MaskPending        ExecutionStateMask = record.SectionPending
	MaskSubRecordsMeta ExecutionStateMask = record.SectionSubRecordsMeta
	MaskMailboxWaits   ExecutionStateMask = record.SectionMailboxWaits
	MaskSubRecords     ExecutionStateMask = record.SectionSubRecords

	MaskAll ExecutionStateMask = MaskMetadata | MaskEvents | MaskSteps | MaskStepInputs | MaskStack | MaskPending | MaskSubRecordsMeta | MaskMailboxWaits
)

// NotLeaderError provides the current coordinator leader address hint when a
// leader-only coordinator or admin RPC reaches a non-leader node.
type NotLeaderError struct {
	LeaderAddr string
	Reason     string
}

func (e *NotLeaderError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("cluster: not coordinator leader (leader=%q): %s", e.LeaderAddr, e.Reason)
	}
	return fmt.Sprintf("cluster: not coordinator leader (leader=%q)", e.LeaderAddr)
}

func (e *NotLeaderError) Unwrap() error {
	return ErrNotLeader
}

// WireErrorCode identifies structured error sentinels preserved across the wire
// so callers retain full errors.Is and typed error parity over RPC transports.
type WireErrorCode uint16

const (
	WireErrNone WireErrorCode = iota
	WireErrGeneric

	// Generic statestore sentinels.
	WireErrNotFound
	WireErrRecordAlreadyExists
	WireErrTombstoned
	WireErrDuplicateItem
	WireErrIdempotentItem
	WireErrLimitExceeded
	WireErrAggregateExceeded
	WireErrSubRecordNotFound
	WireErrMailboxClosed
	WireErrInvalidArg

	// Storage engine sentinels.
	WireErrEngineClosed
	WireErrFenced
	WireErrMutationOutcomeUnknown
	WireErrIdemFull  // deprecated; reserved for wire compatibility
	WireErrClaimFull // deprecated; reserved for wire compatibility
	WireErrIndexFull
	WireErrIndexClosed
	WireErrOutOfMemory
	WireErrChunkTooLarge
	WireErrInvalidSize
	WireErrInvalidHandle
	WireErrArenaClosed
	WireErrCorruptFreeChunk
	WireErrCorruptFrame
	WireErrAuxSpillClosed        // deprecated; reserved for wire compatibility
	WireErrCorruptAuxSpill       // deprecated; reserved for wire compatibility
	WireErrAuxSpillNotConfigured // deprecated; reserved for wire compatibility
	WireErrColdNotConfigured

	// Cluster routing and control-plane sentinels.
	WireErrNotPrimary
	WireErrWrongShard
	WireErrClockSkewTooHigh
	WireErrNotLeader
	WireErrEpochMismatch
	WireErrInvalidCommand
	WireErrShardNotFound
	WireErrNodeNotFound
	WireErrAlreadyExists
	WireErrStaleCandidateTerm
	WireErrCircuitBreakerOpen
	WireErrReplicaClosed
	WireErrIdemTombstone
	WireErrInvalidMessage
	WireErrPeerUnavailable
	WireErrTermStale
	WireErrNeedCatchup
	WireErrCatchupStalled
	WireErrCatchupAborted
	WireErrTransferInProgress

	// KV store sentinels.
	WireErrKVConflict
	WireErrKVFull
	WireErrKVTooLarge
	WireErrKVOverlayFull
	WireErrKVInvalidKey

	// Growable RunIndex budget sentinels (appended for wire compatibility).
	WireErrIndexBudgetSoftLimit

	// KV per-shard concurrent bulk read shedding sentinel (appended for wire compatibility).
	WireErrKVBulkReadLimit

	// Queue store sentinels.
	WireErrQueueNotFound
	WireErrQueueDuplicateItem
	WireErrQueueIdempotentDuplicate
	WireErrQueueInvalidLease
	WireErrQueueItemLeased
	WireErrQueueOverlayFull
	WireErrQueueArenaFull
	WireErrQueueInvalidArg
	WireErrQueueCanceled
	WireErrQueueClosed
	WireErrQueueFenced
	WireErrQueueSingletonExists
	WireErrQueueRunNotTracked

	// WireErrWALHalted tells the client that the node WAL stopped after a
	// durability I/O error.  without it the client sees a generic error and
	// cannot tell a fatal storage fault from a transient one.
	WireErrWALHalted

	// WireErrOverloaded preserves typed *shard.OverloadError rejections across
	// RPC boundaries, carrying the 1-byte shard.OverloadReason in WireError.Data.
	WireErrOverloaded

	// Partition routing & fencing sentinels.
	WireErrPartitionMoved
	WireErrPartitionFrozen
	WireErrStaleOwnershipEpoch
	WireErrFutureOwnershipEpoch
	WireErrPartitionReclaimed
	WireErrPartitionNotFound
)

// WireError carries a structured error code, message, and optional binary
// detail payload (such as NotPrimaryError or WrongShardError routing hints).
type WireError struct {
	Code WireErrorCode
	Msg  string
	Data []byte
}

// wireWrappedError preserves both the exact remote message and errors.Is
// matching against a canonical sentinel error.
type wireWrappedError struct {
	sentinel error
	msg      string
}

func (e *wireWrappedError) Error() string { return e.msg }
func (e *wireWrappedError) Unwrap() error { return e.sentinel }

// wireMultiWrappedError preserves both the exact remote message and errors.Is
// matching against multiple canonical sentinel errors.
type wireMultiWrappedError struct {
	sentinels []error
	msg       string
}

func (e *wireMultiWrappedError) Error() string   { return e.msg }
func (e *wireMultiWrappedError) Unwrap() []error { return e.sentinels }

// EncodeWireError converts err into a structured WireError that preserves
// typed cluster routing errors and canonical domain sentinels.
func EncodeWireError(err error) WireError {
	if err == nil {
		return WireError{Code: WireErrNone}
	}

	// Post-stage ambiguous errors take precedence over retryable routing/fencing
	// errors so clients never auto-retry non-idempotent mutations after staging.
	if errors.Is(err, engine.ErrMutationOutcomeUnknown) || errors.Is(err, stqueue.ErrMutationOutcomeUnknown) {
		return WireError{Code: WireErrMutationOutcomeUnknown, Msg: err.Error()}
	}

	var npe *NotPrimaryError
	if errors.As(err, &npe) {
		return WireError{
			Code: WireErrNotPrimary,
			Msg:  err.Error(),
			Data: EncodeNotPrimaryError(*npe),
		}
	}
	var wse *WrongShardError
	if errors.As(err, &wse) {
		return WireError{
			Code: WireErrWrongShard,
			Msg:  err.Error(),
			Data: EncodeWrongShardError(*wse),
		}
	}
	var pme *PartitionMovedError
	if errors.As(err, &pme) {
		return WireError{
			Code: WireErrPartitionMoved,
			Msg:  err.Error(),
			Data: EncodePartitionMovedError(*pme),
		}
	}
	var nle *NotLeaderError
	if errors.As(err, &nle) {
		return WireError{
			Code: WireErrNotLeader,
			Msg:  err.Error(),
			Data: []byte(nle.LeaderAddr),
		}
	}

	if errors.Is(err, wal.ErrWALHalted) {
		return WireError{Code: WireErrWALHalted, Msg: err.Error()}
	}
	if oe, ok := shard.IsOverload(err); ok &&
		!errors.Is(err, kvstore.ErrOverlayFull) &&
		!errors.Is(err, stqueue.ErrOverlayFull) &&
		!errors.Is(err, stqueue.ErrArenaFull) &&
		!errors.Is(err, ErrIdemOverlayFull) {
		detail := oe.Detail
		if oe.Err != nil {
			if detail != "" {
				detail += ": " + oe.Err.Error()
			} else {
				detail = oe.Err.Error()
			}
		}
		return WireError{
			Code: WireErrOverloaded,
			Msg:  detail,
			Data: []byte{byte(oe.Reason)},
		}
	}

	switch {
	case errors.Is(err, statestore.ErrNotFound):
		return WireError{Code: WireErrNotFound, Msg: err.Error()}
	case errors.Is(err, statestore.ErrAlreadyExists):
		return WireError{Code: WireErrRecordAlreadyExists, Msg: err.Error()}
	case errors.Is(err, statestore.ErrTombstoned):
		return WireError{Code: WireErrTombstoned, Msg: err.Error()}
	case errors.Is(err, statestore.ErrDuplicateItem):
		return WireError{Code: WireErrDuplicateItem, Msg: err.Error()}
	case errors.Is(err, statestore.ErrIdempotentItem):
		return WireError{Code: WireErrIdempotentItem, Msg: err.Error()}
	case errors.Is(err, ErrKVBulkReadLimit):
		return WireError{Code: WireErrKVBulkReadLimit, Msg: err.Error()}
	case errors.Is(err, statestore.ErrLimitExceeded):
		return WireError{Code: WireErrLimitExceeded, Msg: err.Error()}
	case errors.Is(err, statestore.ErrAggregateExceeded):
		return WireError{Code: WireErrAggregateExceeded, Msg: err.Error()}
	case errors.Is(err, statestore.ErrSubRecordNotFound):
		return WireError{Code: WireErrSubRecordNotFound, Msg: err.Error()}
	case errors.Is(err, statestore.ErrMailboxClosed):
		return WireError{Code: WireErrMailboxClosed, Msg: err.Error()}
	case errors.Is(err, statestore.ErrInvalidArg):
		return WireError{Code: WireErrInvalidArg, Msg: err.Error()}

	// Check stqueue.ErrClosed / stqueue.ErrFenced before engine.ErrEngineClosed /
	// engine.ErrFenced so QueueShard errors wrapped by mapQueueError preserve
	// their queue sentinel across the wire.
	case errors.Is(err, stqueue.ErrNotFound):
		return WireError{Code: WireErrQueueNotFound, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrDuplicateItem):
		return WireError{Code: WireErrQueueDuplicateItem, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrIdempotentDuplicate):
		return WireError{Code: WireErrQueueIdempotentDuplicate, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrInvalidLease):
		return WireError{Code: WireErrQueueInvalidLease, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrItemLeased):
		return WireError{Code: WireErrQueueItemLeased, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrOverlayFull):
		return WireError{Code: WireErrQueueOverlayFull, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrArenaFull):
		return WireError{Code: WireErrQueueArenaFull, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrInvalidArg):
		return WireError{Code: WireErrQueueInvalidArg, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrCanceled):
		return WireError{Code: WireErrQueueCanceled, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrClosed):
		return WireError{Code: WireErrQueueClosed, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrFenced):
		return WireError{Code: WireErrQueueFenced, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrSingletonExists):
		return WireError{Code: WireErrQueueSingletonExists, Msg: err.Error()}
	case errors.Is(err, stqueue.ErrRunNotTracked):
		return WireError{Code: WireErrQueueRunNotTracked, Msg: err.Error()}

	case errors.Is(err, engine.ErrEngineClosed):
		return WireError{Code: WireErrEngineClosed, Msg: err.Error()}
	case errors.Is(err, engine.ErrFenced):
		return WireError{Code: WireErrFenced, Msg: err.Error()}
	case errors.Is(err, engine.ErrIndexFull):
		return WireError{Code: WireErrIndexFull, Msg: err.Error()}
	case errors.Is(err, engine.ErrIndexBudgetSoftLimit):
		return WireError{Code: WireErrIndexBudgetSoftLimit, Msg: err.Error()}
	case errors.Is(err, engine.ErrIndexClosed):
		return WireError{Code: WireErrIndexClosed, Msg: err.Error()}
	case errors.Is(err, engine.ErrOutOfMemory):
		return WireError{Code: WireErrOutOfMemory, Msg: err.Error()}
	case errors.Is(err, engine.ErrChunkTooLarge):
		return WireError{Code: WireErrChunkTooLarge, Msg: err.Error()}
	case errors.Is(err, engine.ErrInvalidSize):
		return WireError{Code: WireErrInvalidSize, Msg: err.Error()}
	case errors.Is(err, engine.ErrInvalidHandle):
		return WireError{Code: WireErrInvalidHandle, Msg: err.Error()}
	case errors.Is(err, engine.ErrArenaClosed):
		return WireError{Code: WireErrArenaClosed, Msg: err.Error()}
	case errors.Is(err, engine.ErrCorruptFreeChunk):
		return WireError{Code: WireErrCorruptFreeChunk, Msg: err.Error()}
	case errors.Is(err, engine.ErrCorruptFrame):
		return WireError{Code: WireErrCorruptFrame, Msg: err.Error()}
	case errors.Is(err, engine.ErrColdNotConfigured):
		return WireError{Code: WireErrColdNotConfigured, Msg: err.Error()}

	case errors.Is(err, ErrNotPrimary):
		return WireError{Code: WireErrNotPrimary, Msg: err.Error()}
	case errors.Is(err, ErrWrongShard):
		return WireError{Code: WireErrWrongShard, Msg: err.Error()}
	case errors.Is(err, ErrClockSkewTooHigh):
		return WireError{Code: WireErrClockSkewTooHigh, Msg: err.Error()}
	case errors.Is(err, ErrNotLeader):
		return WireError{Code: WireErrNotLeader, Msg: err.Error()}
	case errors.Is(err, ErrEpochMismatch):
		return WireError{Code: WireErrEpochMismatch, Msg: err.Error()}
	case errors.Is(err, ErrInvalidCommand):
		return WireError{Code: WireErrInvalidCommand, Msg: err.Error()}
	case errors.Is(err, ErrShardNotFound):
		return WireError{Code: WireErrShardNotFound, Msg: err.Error()}
	case errors.Is(err, ErrNodeNotFound):
		return WireError{Code: WireErrNodeNotFound, Msg: err.Error()}
	case errors.Is(err, ErrAlreadyExists):
		return WireError{Code: WireErrAlreadyExists, Msg: err.Error()}
	case errors.Is(err, ErrStaleCandidateTerm):
		return WireError{Code: WireErrStaleCandidateTerm, Msg: err.Error()}
	case errors.Is(err, ErrCircuitBreakerOpen):
		return WireError{Code: WireErrCircuitBreakerOpen, Msg: err.Error()}
	case errors.Is(err, ErrReplicaClosed):
		return WireError{Code: WireErrReplicaClosed, Msg: err.Error()}
	case errors.Is(err, ErrIdemTombstone):
		return WireError{Code: WireErrIdemTombstone, Msg: err.Error()}
	case errors.Is(err, ErrInvalidMessage):
		return WireError{Code: WireErrInvalidMessage, Msg: err.Error()}
	case errors.Is(err, ErrPeerUnavailable):
		return WireError{Code: WireErrPeerUnavailable, Msg: err.Error()}
	case errors.Is(err, ErrTermStale):
		return WireError{Code: WireErrTermStale, Msg: err.Error()}
	case errors.Is(err, ErrNeedCatchup):
		return WireError{Code: WireErrNeedCatchup, Msg: err.Error()}
	case errors.Is(err, ErrCatchupStalled):
		return WireError{Code: WireErrCatchupStalled, Msg: err.Error()}
	case errors.Is(err, ErrCatchupAborted):
		return WireError{Code: WireErrCatchupAborted, Msg: err.Error()}
	case errors.Is(err, ErrTransferInProgress):
		return WireError{Code: WireErrTransferInProgress, Msg: err.Error()}
	case errors.Is(err, kvstore.ErrConflict):
		return WireError{Code: WireErrKVConflict, Msg: err.Error()}
	case errors.Is(err, kvstore.ErrFull):
		return WireError{Code: WireErrKVFull, Msg: err.Error()}
	case errors.Is(err, kvstore.ErrTooLarge):
		return WireError{Code: WireErrKVTooLarge, Msg: err.Error()}
	case errors.Is(err, kvstore.ErrOverlayFull):
		return WireError{Code: WireErrKVOverlayFull, Msg: err.Error()}
	case errors.Is(err, ErrPartitionMoved):
		return WireError{Code: WireErrPartitionMoved, Msg: err.Error()}
	case errors.Is(err, ErrPartFrozen):
		return WireError{Code: WireErrPartitionFrozen, Msg: err.Error()}
	case errors.Is(err, ErrPartStaleEpoch) || errors.Is(err, partition.ErrStaleOwnershipEpoch):
		return WireError{Code: WireErrStaleOwnershipEpoch, Msg: err.Error()}
	case errors.Is(err, ErrPartFutureEpoch) || errors.Is(err, partition.ErrFutureOwnershipEpoch):
		return WireError{Code: WireErrFutureOwnershipEpoch, Msg: err.Error()}
	case errors.Is(err, ErrPartReclaimed):
		return WireError{Code: WireErrPartitionReclaimed, Msg: err.Error()}
	case errors.Is(err, ErrPartNotFound):
		return WireError{Code: WireErrPartitionNotFound, Msg: err.Error()}
	case errors.Is(err, kvstore.ErrInvalidKey):
		return WireError{Code: WireErrKVInvalidKey, Msg: err.Error()}
	default:
		return WireError{Code: WireErrGeneric, Msg: err.Error()}
	}
}

// DecodeWireError reconstructs a Go error from a WireError, preserving
// sentinel equality and typed routing hints.
func DecodeWireError(we WireError) error {
	if we.Code == WireErrNone {
		return nil
	}

	switch we.Code {
	case WireErrNotPrimary:
		if len(we.Data) > 0 {
			if npe, err := DecodeNotPrimaryError(we.Data); err == nil {
				return &npe
			}
		}
		return wrapSentinel(ErrNotPrimary, we.Msg)
	case WireErrWrongShard:
		if len(we.Data) > 0 {
			if wse, err := DecodeWrongShardError(we.Data); err == nil {
				return &wse
			}
		}
		return wrapSentinel(ErrWrongShard, we.Msg)
	case WireErrPartitionMoved:
		if len(we.Data) > 0 {
			if pme, err := DecodePartitionMovedError(we.Data); err == nil {
				return &pme
			}
		}
		return wrapSentinel(ErrPartitionMoved, we.Msg)
	case WireErrPartitionFrozen:
		return wrapSentinel(ErrPartFrozen, we.Msg)
	case WireErrStaleOwnershipEpoch:
		return wrapSentinel(ErrPartStaleEpoch, we.Msg)
	case WireErrFutureOwnershipEpoch:
		return wrapSentinel(ErrPartFutureEpoch, we.Msg)
	case WireErrPartitionReclaimed:
		return wrapSentinel(ErrPartReclaimed, we.Msg)
	case WireErrPartitionNotFound:
		return wrapSentinel(ErrPartNotFound, we.Msg)
	case WireErrNotLeader:
		return &NotLeaderError{
			LeaderAddr: string(we.Data),
			Reason:     we.Msg,
		}

	case WireErrWALHalted:
		return wrapSentinel(wal.ErrWALHalted, we.Msg)
	case WireErrOverloaded:
		reason := shard.OverloadUnknown
		if len(we.Data) >= 1 {
			reason = shard.OverloadReason(we.Data[0])
		}
		return &shard.OverloadError{
			Reason: reason,
			Detail: we.Msg,
		}
	case WireErrNotFound:
		return wrapSentinel(statestore.ErrNotFound, we.Msg)
	case WireErrRecordAlreadyExists:
		return wrapSentinel(statestore.ErrAlreadyExists, we.Msg)
	case WireErrTombstoned:
		return wrapSentinel(statestore.ErrTombstoned, we.Msg)
	case WireErrDuplicateItem:
		return wrapSentinel(statestore.ErrDuplicateItem, we.Msg)
	case WireErrIdempotentItem:
		return wrapSentinel(statestore.ErrIdempotentItem, we.Msg)
	case WireErrLimitExceeded:
		return wrapSentinel(statestore.ErrLimitExceeded, we.Msg)
	case WireErrAggregateExceeded:
		return wrapSentinel(statestore.ErrAggregateExceeded, we.Msg)
	case WireErrSubRecordNotFound:
		return wrapSentinel(statestore.ErrSubRecordNotFound, we.Msg)
	case WireErrMailboxClosed:
		return wrapSentinel(statestore.ErrMailboxClosed, we.Msg)
	case WireErrInvalidArg:
		return wrapSentinel(statestore.ErrInvalidArg, we.Msg)

	case WireErrEngineClosed:
		return wrapSentinel(engine.ErrEngineClosed, we.Msg)
	case WireErrFenced:
		return wrapSentinel(engine.ErrFenced, we.Msg)
	case WireErrMutationOutcomeUnknown:
		return wrapSentinel(engine.ErrMutationOutcomeUnknown, we.Msg)
	case WireErrIndexFull:
		return wrapSentinel(engine.ErrIndexFull, we.Msg)
	case WireErrIndexBudgetSoftLimit:
		return wrapSentinel(engine.ErrIndexBudgetSoftLimit, we.Msg)
	case WireErrIndexClosed:
		return wrapSentinel(engine.ErrIndexClosed, we.Msg)
	case WireErrOutOfMemory:
		return wrapSentinel(engine.ErrOutOfMemory, we.Msg)
	case WireErrChunkTooLarge:
		return wrapSentinel(engine.ErrChunkTooLarge, we.Msg)
	case WireErrInvalidSize:
		return wrapSentinel(engine.ErrInvalidSize, we.Msg)
	case WireErrInvalidHandle:
		return wrapSentinel(engine.ErrInvalidHandle, we.Msg)
	case WireErrArenaClosed:
		return wrapSentinel(engine.ErrArenaClosed, we.Msg)
	case WireErrCorruptFreeChunk:
		return wrapSentinel(engine.ErrCorruptFreeChunk, we.Msg)
	case WireErrCorruptFrame:
		return wrapSentinel(engine.ErrCorruptFrame, we.Msg)
	case WireErrColdNotConfigured:
		return wrapSentinel(engine.ErrColdNotConfigured, we.Msg)

	case WireErrClockSkewTooHigh:
		return wrapSentinel(ErrClockSkewTooHigh, we.Msg)
	case WireErrEpochMismatch:
		return wrapSentinel(ErrEpochMismatch, we.Msg)
	case WireErrInvalidCommand:
		return wrapSentinel(ErrInvalidCommand, we.Msg)
	case WireErrShardNotFound:
		return wrapSentinel(ErrShardNotFound, we.Msg)
	case WireErrNodeNotFound:
		return wrapSentinel(ErrNodeNotFound, we.Msg)
	case WireErrAlreadyExists:
		return wrapSentinel(ErrAlreadyExists, we.Msg)
	case WireErrStaleCandidateTerm:
		return wrapSentinel(ErrStaleCandidateTerm, we.Msg)
	case WireErrCircuitBreakerOpen:
		return wrapSentinel(ErrCircuitBreakerOpen, we.Msg)
	case WireErrReplicaClosed:
		return wrapSentinel(ErrReplicaClosed, we.Msg)
	case WireErrIdemTombstone:
		return wrapSentinel(ErrIdemTombstone, we.Msg)
	case WireErrInvalidMessage:
		return wrapSentinel(ErrInvalidMessage, we.Msg)
	case WireErrPeerUnavailable:
		return wrapSentinel(ErrPeerUnavailable, we.Msg)
	case WireErrTermStale:
		return wrapSentinel(ErrTermStale, we.Msg)
	case WireErrNeedCatchup:
		return wrapSentinel(ErrNeedCatchup, we.Msg)
	case WireErrCatchupStalled:
		return wrapSentinel(ErrCatchupStalled, we.Msg)
	case WireErrCatchupAborted:
		return wrapSentinel(ErrCatchupAborted, we.Msg)
	case WireErrTransferInProgress:
		return wrapSentinel(ErrTransferInProgress, we.Msg)
	case WireErrKVConflict:
		return wrapSentinel(kvstore.ErrConflict, we.Msg)
	case WireErrKVFull:
		return wrapSentinel(kvstore.ErrFull, we.Msg)
	case WireErrKVTooLarge:
		return wrapSentinel(kvstore.ErrTooLarge, we.Msg)
	case WireErrKVOverlayFull:
		return wrapSentinel(kvstore.ErrOverlayFull, we.Msg)
	case WireErrKVInvalidKey:
		return wrapSentinel(kvstore.ErrInvalidKey, we.Msg)
	case WireErrKVBulkReadLimit:
		msg := we.Msg
		if msg == "" {
			msg = ErrKVBulkReadLimit.Error()
		}
		return &wireMultiWrappedError{
			sentinels: []error{ErrKVBulkReadLimit, statestore.ErrLimitExceeded},
			msg:       msg,
		}
	case WireErrQueueNotFound:
		return wrapSentinel(stqueue.ErrNotFound, we.Msg)
	case WireErrQueueDuplicateItem:
		return wrapSentinel(stqueue.ErrDuplicateItem, we.Msg)
	case WireErrQueueIdempotentDuplicate:
		return wrapSentinel(stqueue.ErrIdempotentDuplicate, we.Msg)
	case WireErrQueueInvalidLease:
		return wrapSentinel(stqueue.ErrInvalidLease, we.Msg)
	case WireErrQueueItemLeased:
		return wrapSentinel(stqueue.ErrItemLeased, we.Msg)
	case WireErrQueueOverlayFull:
		return wrapSentinel(stqueue.ErrOverlayFull, we.Msg)
	case WireErrQueueArenaFull:
		return wrapSentinel(stqueue.ErrArenaFull, we.Msg)
	case WireErrQueueInvalidArg:
		return wrapSentinel(stqueue.ErrInvalidArg, we.Msg)
	case WireErrQueueCanceled:
		return wrapSentinel(stqueue.ErrCanceled, we.Msg)
	case WireErrQueueClosed:
		return wrapSentinel(stqueue.ErrClosed, we.Msg)
	case WireErrQueueFenced:
		return wrapSentinel(stqueue.ErrFenced, we.Msg)
	case WireErrQueueSingletonExists:
		return wrapSentinel(stqueue.ErrSingletonExists, we.Msg)
	case WireErrQueueRunNotTracked:
		return wrapSentinel(stqueue.ErrRunNotTracked, we.Msg)
	default:
		if we.Msg == "" {
			return errors.New("cluster: remote error")
		}
		return errors.New(we.Msg)
	}
}

func wrapSentinel(sentinel error, msg string) error {
	if msg == "" || msg == sentinel.Error() {
		return sentinel
	}
	return &wireWrappedError{sentinel: sentinel, msg: msg}
}

// --- Low-level binary helpers for wire error, IDs, strings, maps ---

func (w *binWriter) putUint16(v uint16) {
	w.buf = append(w.buf, byte(v), byte(v>>8))
}

func (r *binReader) getUint16() (uint16, error) {
	if r.remaining() < 2 {
		return 0, fmt.Errorf("%w: truncated uint16", ErrInvalidMessage)
	}
	v := uint16(r.b[r.off]) | uint16(r.b[r.off+1])<<8
	r.off += 2
	return v, nil
}

func (w *binWriter) putWireError(we WireError) {
	w.putUint16(uint16(we.Code))
	if we.Code == WireErrNone {
		return
	}
	w.putString(we.Msg)
	w.putBytes(we.Data)
}

func (r *binReader) getWireError() (WireError, error) {
	code, err := r.getUint16()
	if err != nil {
		return WireError{}, err
	}
	if WireErrorCode(code) == WireErrNone {
		return WireError{Code: WireErrNone}, nil
	}
	msg, err := r.getString()
	if err != nil {
		return WireError{}, err
	}
	data, err := r.getBytes()
	if err != nil {
		return WireError{}, err
	}
	return WireError{
		Code: WireErrorCode(code),
		Msg:  msg,
		Data: data,
	}, nil
}

func (w *binWriter) putULID(id ulid.ULID) {
	w.buf = append(w.buf, id[:]...)
}

func (r *binReader) getULID() (ulid.ULID, error) {
	if r.remaining() < 16 {
		return ulid.ULID{}, fmt.Errorf("%w: truncated ULID", ErrInvalidMessage)
	}
	var id ulid.ULID
	copy(id[:], r.b[r.off:r.off+16])
	r.off += 16
	return id, nil
}

func (w *binWriter) putStringSlice(ss []string) {
	if ss == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putUint32(uint32(len(ss)))
	for _, s := range ss {
		w.putString(s)
	}
}

func (r *binReader) getStringSlice() ([]string, error) {
	present, err := r.getBool()
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.remaining()/4+1) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible string slice len %d", ErrInvalidMessage, n)
	}
	out := make([]string, n)
	for i := range n {
		s, err := r.getString()
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

func (w *binWriter) putByteSlices(slices [][]byte) {
	if slices == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putUint32(uint32(len(slices)))
	for _, m := range slices {
		w.putBytes(m)
	}
}

func (r *binReader) getByteSlices() ([][]byte, error) {
	present, err := r.getBool()
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.remaining()/4+1) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible byte slice count %d", ErrInvalidMessage, n)
	}
	out := make([][]byte, n)
	for i := range n {
		b, err := r.getBytes()
		if err != nil {
			return nil, err
		}
		out[i] = b
	}
	return out, nil
}

func (w *binWriter) putByteMap(m map[string][]byte) {
	if m == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putUint32(uint32(len(m)))
	for k, v := range m {
		w.putString(k)
		w.putBytes(v)
	}
}

func (r *binReader) getByteMap() (map[string][]byte, error) {
	present, err := r.getBool()
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.remaining()/8+1) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible map len %d", ErrInvalidMessage, n)
	}
	out := make(map[string][]byte, n)
	for range n {
		k, err := r.getString()
		if err != nil {
			return nil, err
		}
		v, err := r.getBytes()
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func (w *binWriter) putKeyedBlobs(blobs []record.KeyedBlob) {
	w.putUint32(uint32(len(blobs)))
	for _, b := range blobs {
		w.putString(b.ID)
		w.putBytes(b.Data)
		w.putString(b.Tag)
	}
}

func (r *binReader) getKeyedBlobs() ([]record.KeyedBlob, error) {
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	if uint64(n) > uint64(r.remaining()/12+1) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible keyed blob count %d", ErrInvalidMessage, n)
	}
	out := make([]record.KeyedBlob, n)
	for i := range n {
		id, err := r.getString()
		if err != nil {
			return nil, err
		}
		data, err := r.getBytes()
		if err != nil {
			return nil, err
		}
		tag, err := r.getString()
		if err != nil {
			return nil, err
		}
		out[i] = record.KeyedBlob{ID: id, Data: data, Tag: tag}
	}
	return out, nil
}

func (w *binWriter) putRecordMeta(rm record.RecordMeta) {
	w.putULID(rm.ID)
	w.putBytes(rm.Body)
	w.putInt64(rm.MetaSize)
	w.putInt64(rm.AuxVersion)
	w.putUint8(rm.UserFlags)
	w.putBool(rm.StartedAtSet)
	if rm.StartedAtSet {
		w.putInt64(rm.StartedAtMS)
	}
	w.putInt32(int32(rm.EventSize))
	w.putInt32(int32(rm.StateSize))
	w.putInt32(int32(rm.StepCount))
}

func (r *binReader) getRecordMeta() (record.RecordMeta, error) {
	var rm record.RecordMeta
	var err error
	if rm.ID, err = r.getULID(); err != nil {
		return rm, err
	}
	if rm.Body, err = r.getBytes(); err != nil {
		return rm, err
	}
	if rm.MetaSize, err = r.getInt64(); err != nil {
		return rm, err
	}
	if rm.AuxVersion, err = r.getInt64(); err != nil {
		return rm, err
	}
	if rm.UserFlags, err = r.getUint8(); err != nil {
		return rm, err
	}
	if rm.StartedAtSet, err = r.getBool(); err != nil {
		return rm, err
	}
	if rm.StartedAtSet {
		if rm.StartedAtMS, err = r.getInt64(); err != nil {
			return rm, err
		}
	}
	evSz, err := r.getInt32()
	if err != nil {
		return rm, err
	}
	stSz, err := r.getInt32()
	if err != nil {
		return rm, err
	}
	sc, err := r.getInt32()
	if err != nil {
		return rm, err
	}
	rm.EventSize = int(evSz)
	rm.StateSize = int(stSz)
	rm.StepCount = int(sc)
	return rm, nil
}

func (w *binWriter) putMetaPatch(p record.MetaPatch) {
	var flags uint8
	if p.ReplaceBody {
		flags |= 1 << 0
	}
	if p.AuxVersion != nil {
		flags |= 1 << 1
	}
	if p.StartedAtMS != nil {
		flags |= 1 << 2
	}
	w.putUint8(flags)
	w.putUint8(p.UserFlagsMask)
	w.putUint8(p.UserFlagsVal)
	if p.ReplaceBody {
		w.putBytes(p.Body)
	}
	if p.AuxVersion != nil {
		w.putInt64(*p.AuxVersion)
	}
	if p.StartedAtMS != nil {
		w.putInt64(*p.StartedAtMS)
	}
}

func (r *binReader) getMetaPatch() (record.MetaPatch, error) {
	var p record.MetaPatch
	flags, err := r.getUint8()
	if err != nil {
		return p, err
	}
	if p.UserFlagsMask, err = r.getUint8(); err != nil {
		return p, err
	}
	if p.UserFlagsVal, err = r.getUint8(); err != nil {
		return p, err
	}
	if flags&(1<<0) != 0 {
		p.ReplaceBody = true
		if p.Body, err = r.getBytes(); err != nil {
			return p, err
		}
	}
	if flags&(1<<1) != 0 {
		v, err := r.getInt64()
		if err != nil {
			return p, err
		}
		p.AuxVersion = &v
	}
	if flags&(1<<2) != 0 {
		v, err := r.getInt64()
		if err != nil {
			return p, err
		}
		p.StartedAtMS = &v
	}
	return p, nil
}

func (w *binWriter) putRecordSections(mask record.SectionMask, sec record.RecordSections) {
	w.putUint32(uint32(mask))
	w.putUint64(sec.RunLSN)
	hasTomb := sec.TombstoneID != (ulid.ULID{})
	w.putBool(hasTomb)
	if hasTomb {
		w.putULID(sec.TombstoneID)
	}
	if mask&record.SectionMeta != 0 {
		w.putRecordMeta(sec.Meta)
	}
	if mask&record.SectionEvents != 0 {
		w.putByteSlices(sec.Events)
	}
	if mask&record.SectionItems != 0 {
		w.putByteMap(sec.Items)
	}
	if mask&record.SectionItemInputs != 0 {
		w.putByteMap(sec.ItemInputs)
	}
	if mask&record.SectionOrder != 0 {
		w.putStringSlice(sec.Order)
	}
	if mask&record.SectionPending != 0 {
		w.putStringSlice(sec.Pending)
	}
	if mask&record.SectionSubRecords != 0 {
		w.putSubRecordSlice(sec.SubRecords)
	}
	if mask&record.SectionSubRecordsMeta != 0 {
		w.putSubRecordMetaSlice(sec.SubRecordsMeta)
	}
	if mask&record.SectionMailboxWaits != 0 {
		w.putMailboxWaitSet(sec.MailboxWaits)
	}
}

func (r *binReader) getRecordSections() (record.RecordSections, error) {
	var sec record.RecordSections
	m, err := r.getUint32()
	if err != nil {
		return sec, err
	}
	mask := record.SectionMask(m)
	if sec.RunLSN, err = r.getUint64(); err != nil {
		return sec, err
	}
	hasTomb, err := r.getBool()
	if err != nil {
		return sec, err
	}
	if hasTomb {
		if sec.TombstoneID, err = r.getULID(); err != nil {
			return sec, err
		}
	}
	if mask&record.SectionMeta != 0 {
		if sec.Meta, err = r.getRecordMeta(); err != nil {
			return sec, err
		}
	}
	if mask&record.SectionEvents != 0 {
		if sec.Events, err = r.getByteSlices(); err != nil {
			return sec, err
		}
	}
	if mask&record.SectionItems != 0 {
		if sec.Items, err = r.getByteMap(); err != nil {
			return sec, err
		}
	}
	if mask&record.SectionItemInputs != 0 {
		if sec.ItemInputs, err = r.getByteMap(); err != nil {
			return sec, err
		}
	}
	if mask&record.SectionOrder != 0 {
		if sec.Order, err = r.getStringSlice(); err != nil {
			return sec, err
		}
	}
	if mask&record.SectionPending != 0 {
		if sec.Pending, err = r.getStringSlice(); err != nil {
			return sec, err
		}
	}
	if mask&record.SectionSubRecords != 0 {
		if sec.SubRecords, err = r.getSubRecordSlice(); err != nil {
			return sec, err
		}
	}
	if mask&record.SectionSubRecordsMeta != 0 {
		if sec.SubRecordsMeta, err = r.getSubRecordMetaSlice(); err != nil {
			return sec, err
		}
	}
	if mask&record.SectionMailboxWaits != 0 {
		if sec.MailboxWaits, err = r.getMailboxWaitSet(); err != nil {
			return sec, err
		}
	}
	return sec, nil
}

func (w *binWriter) putSubRecord(sr record.SubRecord) {
	w.putString(sr.Key)
	w.putString(sr.Label)
	w.putUint8(sr.Status)
	w.putBytes(sr.Meta)
	w.putBytes(sr.Payload)
}

func (r *binReader) getSubRecord() (record.SubRecord, error) {
	var sr record.SubRecord
	var err error
	if sr.Key, err = r.getString(); err != nil {
		return sr, err
	}
	if sr.Label, err = r.getString(); err != nil {
		return sr, err
	}
	if sr.Status, err = r.getUint8(); err != nil {
		return sr, err
	}
	if sr.Meta, err = r.getBytes(); err != nil {
		return sr, err
	}
	if sr.Payload, err = r.getBytes(); err != nil {
		return sr, err
	}
	return sr, nil
}

func (w *binWriter) putSubRecordSlice(recs []record.SubRecord) {
	w.putUint32(uint32(len(recs)))
	for _, sr := range recs {
		w.putSubRecord(sr)
	}
}

func (r *binReader) getSubRecordSlice() ([]record.SubRecord, error) {
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	if uint64(n) > uint64(r.remaining()/17+1) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible sub-record slice len %d", ErrInvalidMessage, n)
	}
	out := make([]record.SubRecord, n)
	for i := range n {
		sr, err := r.getSubRecord()
		if err != nil {
			return nil, err
		}
		out[i] = sr
	}
	return out, nil
}

func (w *binWriter) putSubRecordMetaSlice(recs []record.SubRecordMeta) {
	w.putUint32(uint32(len(recs)))
	for _, v := range recs {
		w.putString(v.Key)
		w.putString(v.Label)
		w.putUint8(v.Status)
		w.putBool(v.HasMeta)
		w.putBytes(v.Meta)
	}
}

func (r *binReader) getSubRecordMetaSlice() ([]record.SubRecordMeta, error) {
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	if uint64(n) > uint64(r.remaining()/14+1) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible sub-record meta slice len %d", ErrInvalidMessage, n)
	}
	out := make([]record.SubRecordMeta, n)
	for i := range n {
		var sm record.SubRecordMeta
		if sm.Key, err = r.getString(); err != nil {
			return nil, err
		}
		if sm.Label, err = r.getString(); err != nil {
			return nil, err
		}
		if sm.Status, err = r.getUint8(); err != nil {
			return nil, err
		}
		if sm.HasMeta, err = r.getBool(); err != nil {
			return nil, err
		}
		if sm.Meta, err = r.getBytes(); err != nil {
			return nil, err
		}
		out[i] = sm
	}
	return out, nil
}

func (w *binWriter) putMailboxWait(mw record.MailboxWait) {
	w.putString(mw.Mailbox)
	w.putString(mw.WaitID)
	w.putString(mw.SeenItemID)
	var flags uint8
	if mw.RequirePending {
		flags |= 1 << 0
	}
	if mw.Batch != nil {
		flags |= 1 << 1
		if mw.Batch.Drain {
			flags |= 1 << 2
		}
		if mw.Batch.Unread {
			flags |= 1 << 3
		}
		if mw.Batch.Max != nil {
			flags |= 1 << 4
		}
	}
	w.putUint8(flags)
	if mw.Batch != nil && mw.Batch.Max != nil {
		w.putInt64(int64(*mw.Batch.Max))
	}
	w.putBytes(mw.Meta)
}

func (r *binReader) getMailboxWait() (record.MailboxWait, error) {
	var mw record.MailboxWait
	var err error
	if mw.Mailbox, err = r.getString(); err != nil {
		return mw, err
	}
	if mw.WaitID, err = r.getString(); err != nil {
		return mw, err
	}
	if mw.SeenItemID, err = r.getString(); err != nil {
		return mw, err
	}
	flags, err := r.getUint8()
	if err != nil {
		return mw, err
	}
	mw.RequirePending = flags&(1<<0) != 0
	if flags&(1<<1) != 0 {
		b := &record.MailboxBatch{
			Drain:  flags&(1<<2) != 0,
			Unread: flags&(1<<3) != 0,
		}
		if flags&(1<<4) != 0 {
			v, err := r.getInt64()
			if err != nil {
				return mw, err
			}
			mv := int(v)
			b.Max = &mv
		}
		mw.Batch = b
	}
	if mw.Meta, err = r.getBytes(); err != nil {
		return mw, err
	}
	return mw, nil
}

func (w *binWriter) putMailboxWake(wake *record.MailboxWake) {
	if wake == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putMailboxWait(wake.Wait)
	w.putString(wake.ItemID)
	var flags uint8
	if wake.TimedOut {
		flags |= 1 << 0
	}
	if wake.Closed {
		flags |= 1 << 1
	}
	if wake.HasPending {
		flags |= 1 << 2
	}
	if wake.Ended {
		flags |= 1 << 3
	}
	w.putUint8(flags)
}

func (r *binReader) getMailboxWake() (*record.MailboxWake, error) {
	has, err := r.getBool()
	if err != nil || !has {
		return nil, err
	}
	var wake record.MailboxWake
	if wake.Wait, err = r.getMailboxWait(); err != nil {
		return nil, err
	}
	if wake.ItemID, err = r.getString(); err != nil {
		return nil, err
	}
	flags, err := r.getUint8()
	if err != nil {
		return nil, err
	}
	wake.TimedOut = flags&(1<<0) != 0
	wake.Closed = flags&(1<<1) != 0
	wake.HasPending = flags&(1<<2) != 0
	wake.Ended = flags&(1<<3) != 0
	return &wake, nil
}

func (w *binWriter) putMailboxWaitSet(ws record.MailboxWaitSet) {
	w.putUint32(uint32(len(ws.Waits)))
	for _, mw := range ws.Waits {
		w.putMailboxWait(mw)
	}
	w.putStringSlice(ws.Closed)
	w.putUint32(uint32(len(ws.Answered)))
	for _, a := range ws.Answered {
		w.putString(a.Mailbox)
		w.putString(a.WaitID)
		w.putString(a.ItemID)
	}
}

func (r *binReader) getMailboxWaitSet() (record.MailboxWaitSet, error) {
	var ws record.MailboxWaitSet
	nWaits, err := r.getUint32()
	if err != nil {
		return ws, err
	}
	if uint64(nWaits) > uint64(r.remaining()/16+1) || nWaits > math.MaxInt32 {
		return ws, fmt.Errorf("%w: implausible mailbox waits len %d", ErrInvalidMessage, nWaits)
	}
	if nWaits > 0 {
		ws.Waits = make([]record.MailboxWait, nWaits)
		for i := range nWaits {
			mw, err := r.getMailboxWait()
			if err != nil {
				return ws, err
			}
			ws.Waits[i] = mw
		}
	}
	if ws.Closed, err = r.getStringSlice(); err != nil {
		return ws, err
	}
	nAns, err := r.getUint32()
	if err != nil {
		return ws, err
	}
	if uint64(nAns) > uint64(r.remaining()/12+1) || nAns > math.MaxInt32 {
		return ws, fmt.Errorf("%w: implausible mailbox answers len %d", ErrInvalidMessage, nAns)
	}
	if nAns > 0 {
		ws.Answered = make([]record.MailboxAnswer, nAns)
		for i := range nAns {
			var a record.MailboxAnswer
			if a.Mailbox, err = r.getString(); err != nil {
				return ws, err
			}
			if a.WaitID, err = r.getString(); err != nil {
				return ws, err
			}
			if a.ItemID, err = r.getString(); err != nil {
				return ws, err
			}
			ws.Answered[i] = a
		}
	}
	return ws, nil
}

// --- Client Request & Response Wire Types ---

// ClientHeader carries routing fields at the start of each request.
// record RPCs carry Attribution at the end so older nodes can read the body.
type ClientHeader struct {
	Attribution    Attribution
	ShardID        uint32
	Epoch          uint64
	TableVersion   uint64
	PartitionID    partition.PartitionID
	OwnershipEpoch partition.OwnershipEpoch
}

func (w *binWriter) putClientHeader(h ClientHeader) {
	w.putUint32(h.ShardID)
	w.putUint64(h.Epoch)
	w.putUint64(h.TableVersion)
}

func (r *binReader) getClientHeader() (ClientHeader, error) {
	var h ClientHeader
	var err error
	if h.ShardID, err = r.getUint32(); err != nil {
		return h, err
	}
	if h.Epoch, err = r.getUint64(); err != nil {
		return h, err
	}
	if h.TableVersion, err = r.getUint64(); err != nil {
		return h, err
	}
	return h, nil
}

func (w *binWriter) putKey128(k record.Key128) {
	w.buf = append(w.buf, k[:]...)
}

func (r *binReader) getKey128() (record.Key128, error) {
	var k record.Key128
	if len(r.b)-r.off < 16 {
		return k, fmt.Errorf("%w: truncated key128", ErrInvalidMessage)
	}
	copy(k[:], r.b[r.off:r.off+16])
	r.off += 16
	return k, nil
}

func (w *binWriter) putRecordKeys(keys record.RecordKeys) {
	w.putUint16(uint16(len(keys.LocalKeys)))
	for _, k := range keys.LocalKeys {
		w.putKey128(k)
	}
	if keys.GlobalKey != nil && keys.GlobalKey.Key != "" {
		w.putBool(true)
		w.putString(keys.GlobalKey.Namespace)
		w.putString(keys.GlobalKey.Key)
	} else {
		w.putBool(false)
	}
}

func (r *binReader) getRecordKeys() (record.RecordKeys, error) {
	var keys record.RecordKeys
	n, err := r.getUint16()
	if err != nil {
		return keys, err
	}
	if int(n)*16 > r.remaining() {
		return keys, fmt.Errorf("%w: implausible local key count %d", ErrInvalidMessage, n)
	}
	if n > 0 {
		keys.LocalKeys = make([]record.Key128, n)
		for i := range keys.LocalKeys {
			if keys.LocalKeys[i], err = r.getKey128(); err != nil {
				return keys, err
			}
		}
	}
	hasGlobal, err := r.getBool()
	if err != nil {
		return keys, err
	}
	if hasGlobal {
		ns, err := r.getString()
		if err != nil {
			return keys, err
		}
		k, err := r.getString()
		if err != nil {
			return keys, err
		}
		keys.GlobalKey = &record.GlobalKeyRef{Namespace: ns, Key: k}
	}
	return keys, nil
}

// CreateRunReq carries a record creation or atomic replacement request to the
// owning record shard.
type CreateRunReq struct {
	Header ClientHeader
	Req    record.CreateRecordReq
}

// CreateRunResp carries the resulting RecordSections and structured error for
// CreateRecord. Sections may be populated even when Err is ErrAlreadyExists or
// ErrTombstoned.
type CreateRunResp struct {
	Err         WireError
	HasSections bool
	Mask        record.SectionMask
	Sections    record.RecordSections
}

// EncodeCreateRunReq encodes CreateRunReq to compact binary form.
func EncodeCreateRunReq(req CreateRunReq) ([]byte, error) {
	return appendCreateRunReq(nil, req), nil
}

func appendCreateRunReq(dst []byte, req CreateRunReq) []byte {
	cr := req.Req
	hint := 256 + len(cr.Meta.Body)
	for _, ev := range cr.Events {
		hint += 4 + len(ev)
	}
	for _, it := range cr.Items {
		hint += 12 + len(it.ID) + len(it.Data) + len(it.Tag)
	}
	w := newBinWriterInto(dst, hint+req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putULID(cr.ID)
	w.putBool(cr.ReplaceIfExists)
	w.putRecordMeta(cr.Meta)
	w.putByteSlices(cr.Events)
	w.putInt32(int32(cr.EventSize))
	w.putKeyedBlobs(cr.Items)
	w.putKeyedBlobs(cr.ItemInputs)
	w.putStringSlice(cr.Order)
	w.putStringSlice(cr.Pending)
	w.putSubRecordSlice(cr.SubRecords)
	w.putMailboxWaitSet(cr.MailboxWaits)
	w.putRecordKeys(cr.Keys)
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeCreateRunReq decodes CreateRunReq from binary bytes.
func DecodeCreateRunReq(b []byte) (CreateRunReq, error) {
	r := newBinReader(b)
	var req CreateRunReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	if req.Req.ReplaceIfExists, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Req.Meta, err = r.getRecordMeta(); err != nil {
		return req, err
	}
	if req.Req.Events, err = r.getByteSlices(); err != nil {
		return req, err
	}
	evSz, err := r.getInt32()
	if err != nil {
		return req, err
	}
	req.Req.EventSize = int(evSz)
	if req.Req.Items, err = r.getKeyedBlobs(); err != nil {
		return req, err
	}
	if req.Req.ItemInputs, err = r.getKeyedBlobs(); err != nil {
		return req, err
	}
	if req.Req.Order, err = r.getStringSlice(); err != nil {
		return req, err
	}
	if req.Req.Pending, err = r.getStringSlice(); err != nil {
		return req, err
	}
	if req.Req.SubRecords, err = r.getSubRecordSlice(); err != nil {
		return req, err
	}
	if req.Req.MailboxWaits, err = r.getMailboxWaitSet(); err != nil {
		return req, err
	}
	if req.Req.Keys, err = r.getRecordKeys(); err != nil {
		return req, err
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeCreateRunResp encodes CreateRunResp.
func EncodeCreateRunResp(resp CreateRunResp) ([]byte, error) {
	hint := 64
	if resp.HasSections {
		hint = 128 + len(resp.Sections.Meta.Body)
		for _, ev := range resp.Sections.Events {
			hint += 4 + len(ev)
		}
		for k, v := range resp.Sections.Items {
			hint += 8 + len(k) + len(v)
		}
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	w.putBool(resp.HasSections)
	if resp.HasSections {
		w.putRecordSections(resp.Mask, resp.Sections)
	}
	return w.buf, nil
}

// DecodeCreateRunResp decodes CreateRunResp.
func DecodeCreateRunResp(b []byte) (CreateRunResp, error) {
	r := newBinReader(b)
	var resp CreateRunResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.HasSections, err = r.getBool(); err != nil {
		return resp, err
	}
	if resp.HasSections {
		if resp.Sections, err = r.getRecordSections(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// RunIDReq is shared by single-record operations taking only a ulid.ULID.
type RunIDReq struct {
	Header ClientHeader
	ID     ulid.ULID
}

// EncodeRunIDReq encodes RunIDReq.
func EncodeRunIDReq(req RunIDReq) []byte {
	return appendRunIDReq(nil, req)
}

func appendRunIDReq(dst []byte, req RunIDReq) []byte {
	w := newBinWriterInto(dst, 40+req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putULID(req.ID)
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeRunIDReq decodes RunIDReq.
func DecodeRunIDReq(b []byte) (RunIDReq, error) {
	r := newBinReader(b)
	var req RunIDReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// ErrorResp carries only a structured WireError (used for void RPCs).
type ErrorResp struct {
	Err WireError
}

// EncodeErrorResp encodes ErrorResp.
func EncodeErrorResp(err error) []byte {
	w := newBinWriter(32)
	w.putWireError(EncodeWireError(err))
	return w.buf
}

// DecodeErrorResp decodes ErrorResp into a Go error.
func DecodeErrorResp(b []byte) error {
	r := newBinReader(b)
	we, err := r.getWireError()
	if err != nil {
		return err
	}
	if err := r.checkDone(); err != nil {
		return err
	}
	return DecodeWireError(we)
}

// BoolResp carries a boolean result and structured error (e.g., RecordExists, AppendItem).
type BoolResp struct {
	Err   WireError
	Value bool
}

// EncodeBoolResp encodes BoolResp.
func EncodeBoolResp(val bool, err error) []byte {
	w := newBinWriter(36)
	w.putWireError(EncodeWireError(err))
	w.putBool(val)
	return w.buf
}

// DecodeBoolResp decodes BoolResp.
func DecodeBoolResp(b []byte) (bool, error) {
	r := newBinReader(b)
	we, err := r.getWireError()
	if err != nil {
		return false, err
	}
	val, err := r.getBool()
	if err != nil {
		return false, err
	}
	if err := r.checkDone(); err != nil {
		return false, err
	}
	return val, DecodeWireError(we)
}

// EncodeByteMapResp encodes a map[string][]byte response.
func EncodeByteMapResp(m map[string][]byte, err error) []byte {
	w := newBinWriter(128)
	we := EncodeWireError(err)
	w.putWireError(we)
	if we.Code == WireErrNone {
		w.putByteMap(m)
	}
	return w.buf
}

// DecodeByteMapResp decodes a map[string][]byte response.
func DecodeByteMapResp(b []byte) (map[string][]byte, error) {
	r := newBinReader(b)
	we, err := r.getWireError()
	if err != nil {
		return nil, err
	}
	if we.Code != WireErrNone {
		if err := r.checkDone(); err != nil {
			return nil, err
		}
		return nil, DecodeWireError(we)
	}
	m, err := r.getByteMap()
	if err != nil {
		return nil, err
	}
	if err := r.checkDone(); err != nil {
		return nil, err
	}
	return m, nil
}

// LoadStepsWithIDsReq requests a specific subset of item IDs.
type LoadStepsWithIDsReq struct {
	Header  ClientHeader
	ID      ulid.ULID
	ItemIDs []string
}

// EncodeLoadStepsWithIDsReq encodes LoadStepsWithIDsReq.
func EncodeLoadStepsWithIDsReq(req LoadStepsWithIDsReq) []byte {
	w := newBinWriter(64 + req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putULID(req.ID)
	w.putStringSlice(req.ItemIDs)
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeLoadStepsWithIDsReq decodes LoadStepsWithIDsReq.
func DecodeLoadStepsWithIDsReq(b []byte) (LoadStepsWithIDsReq, error) {
	r := newBinReader(b)
	var req LoadStepsWithIDsReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	if req.ItemIDs, err = r.getStringSlice(); err != nil {
		return req, err
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// LoadSectionsReq requests a masked composite snapshot of record sections.
type LoadSectionsReq struct {
	Header ClientHeader
	ID     ulid.ULID
	Mask   record.SectionMask
}

// EncodeLoadSectionsReq encodes LoadSectionsReq.
func EncodeLoadSectionsReq(req LoadSectionsReq) []byte {
	return appendLoadSectionsReq(nil, req)
}

func appendLoadSectionsReq(dst []byte, req LoadSectionsReq) []byte {
	w := newBinWriterInto(dst, 44+req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putULID(req.ID)
	w.putUint32(uint32(req.Mask))
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeLoadSectionsReq decodes LoadSectionsReq.
func DecodeLoadSectionsReq(b []byte) (LoadSectionsReq, error) {
	r := newBinReader(b)
	var req LoadSectionsReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	m, err := r.getUint32()
	if err != nil {
		return req, err
	}
	req.Mask = record.SectionMask(m)
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeLoadSectionsResp encodes a LoadSections response using pure binary framing.
func EncodeLoadSectionsResp(mask record.SectionMask, sec record.RecordSections, err error) []byte {
	we := EncodeWireError(err)
	hint := 64
	if we.Code == WireErrNone {
		hint = 128
		if mask&record.SectionMeta != 0 {
			hint += 64 + len(sec.Meta.Body)
		}
		if mask&record.SectionEvents != 0 {
			for _, ev := range sec.Events {
				hint += 4 + len(ev)
			}
		}
		if mask&record.SectionItems != 0 {
			for k, v := range sec.Items {
				hint += 8 + len(k) + len(v)
			}
		}
		if mask&record.SectionItemInputs != 0 {
			for k, v := range sec.ItemInputs {
				hint += 8 + len(k) + len(v)
			}
		}
	}
	w := newBinWriter(hint)
	w.putWireError(we)
	if we.Code != WireErrNone {
		return w.buf
	}
	w.putRecordSections(mask, sec)
	return w.buf
}

// DecodeLoadSectionsResp decodes a LoadSections response.
func DecodeLoadSectionsResp(b []byte) (record.RecordSections, error) {
	r := newBinReader(b)
	we, err := r.getWireError()
	if err != nil {
		return record.RecordSections{}, err
	}
	if we.Code != WireErrNone {
		if err := r.checkDone(); err != nil {
			return record.RecordSections{}, err
		}
		return record.RecordSections{}, DecodeWireError(we)
	}
	sec, err := r.getRecordSections()
	if err != nil {
		return record.RecordSections{}, err
	}
	if err := r.checkDone(); err != nil {
		return record.RecordSections{}, err
	}
	return sec, nil
}

// SaveStepReq carries an item append request to the record shard primary.
type SaveStepReq struct {
	Header ClientHeader
	Req    record.AppendItemReq
}

// EncodeSaveStepReq encodes SaveStepReq using pure binary framing so large
// (>256 KiB) item payloads incur zero base64 or JSON re-encoding overhead.
func EncodeSaveStepReq(req SaveStepReq) []byte {
	return appendSaveStepReq(nil, req)
}

func appendSaveStepReq(dst []byte, req SaveStepReq) []byte {
	w := newBinWriterInto(dst, 64+len(req.Req.ItemID)+len(req.Req.Data)+len(req.Req.Tag)+req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putULID(req.Req.ID)
	w.putString(req.Req.ItemID)
	w.putBytes(req.Req.Data)
	w.putInt64(req.Req.MetaSizeDelta)
	w.putString(req.Req.Tag)
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeSaveStepReq decodes SaveStepReq.
func DecodeSaveStepReq(b []byte) (SaveStepReq, error) {
	r := newBinReader(b)
	var req SaveStepReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	if req.Req.ItemID, err = r.getString(); err != nil {
		return req, err
	}
	if req.Req.Data, err = r.getBytes(); err != nil {
		return req, err
	}
	if req.Req.MetaSizeDelta, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.Tag, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// SavePendingReq carries pending item IDs to persist on the record shard.
type SavePendingReq struct {
	Header  ClientHeader
	ID      ulid.ULID
	Pending []string
}

// EncodeSavePendingReq encodes SavePendingReq.
func EncodeSavePendingReq(req SavePendingReq) []byte {
	w := newBinWriter(64 + req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putULID(req.ID)
	w.putStringSlice(req.Pending)
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeSavePendingReq decodes SavePendingReq.
func DecodeSavePendingReq(b []byte) (SavePendingReq, error) {
	r := newBinReader(b)
	var req SavePendingReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	if req.Pending, err = r.getStringSlice(); err != nil {
		return req, err
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// UpdateMetadataReq carries a MetaPatch update for a record.
type UpdateMetadataReq struct {
	Header ClientHeader
	ID     ulid.ULID
	Patch  record.MetaPatch
}

// EncodeUpdateMetadataReq encodes UpdateMetadataReq.
func EncodeUpdateMetadataReq(req UpdateMetadataReq) []byte {
	w := newBinWriter(64 + len(req.Patch.Body) + req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putULID(req.ID)
	w.putMetaPatch(req.Patch)
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeUpdateMetadataReq decodes UpdateMetadataReq.
func DecodeUpdateMetadataReq(b []byte) (UpdateMetadataReq, error) {
	r := newBinReader(b)
	var req UpdateMetadataReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	if req.Patch, err = r.getMetaPatch(); err != nil {
		return req, err
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// IncrementMetadataSizeReq increments a record's cumulative metadata size counter.
type IncrementMetadataSizeReq struct {
	Header ClientHeader
	ID     ulid.ULID
	Delta  int64
}

// EncodeIncrementMetadataSizeReq encodes IncrementMetadataSizeReq.
func EncodeIncrementMetadataSizeReq(req IncrementMetadataSizeReq) []byte {
	w := newBinWriter(48 + req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putULID(req.ID)
	w.putInt64(req.Delta)
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeIncrementMetadataSizeReq decodes IncrementMetadataSizeReq.
func DecodeIncrementMetadataSizeReq(b []byte) (IncrementMetadataSizeReq, error) {
	r := newBinReader(b)
	var req IncrementMetadataSizeReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	if req.Delta, err = r.getInt64(); err != nil {
		return req, err
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// UpdateStackReq carries an order replacement for MsgUpdateStack.
type UpdateStackReq struct {
	Header ClientHeader
	ID     ulid.ULID
	Stack  []string
}

// EncodeUpdateStackReq encodes UpdateStackReq.
func EncodeUpdateStackReq(req UpdateStackReq) []byte {
	w := newBinWriter(64 + req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putULID(req.ID)
	w.putStringSlice(req.Stack)
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeUpdateStackReq decodes UpdateStackReq.
func DecodeUpdateStackReq(b []byte) (UpdateStackReq, error) {
	r := newBinReader(b)
	var req UpdateStackReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	if req.Stack, err = r.getStringSlice(); err != nil {
		return req, err
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// DeleteRunReq deletes a record from the owning record shard.
type DeleteRunReq struct {
	Header ClientHeader
	Req    record.DeleteRecordReq
}

// EncodeDeleteRunReq encodes DeleteRunReq.
func EncodeDeleteRunReq(req DeleteRunReq) []byte {
	return appendDeleteRunReq(nil, req)
}

func appendDeleteRunReq(dst []byte, req DeleteRunReq) []byte {
	w := newBinWriterInto(dst, 44+req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putULID(req.Req.ID)
	w.putBool(req.Req.SkipOutbox)
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeDeleteRunReq decodes DeleteRunReq.
func DecodeDeleteRunReq(b []byte) (DeleteRunReq, error) {
	r := newBinReader(b)
	var req DeleteRunReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	if req.Req.SkipOutbox, err = r.getBool(); err != nil {
		return req, err
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// SubRecordSubOp identifies the specific sub-record operation multiplexed on MsgDeferOp.
type SubRecordSubOp uint8

const (
	SubRecordOpPut       SubRecordSubOp = 1
	SubRecordOpSetStatus SubRecordSubOp = 2
)

// SubRecordOpReq carries a sub-record mutation.
type SubRecordOpReq struct {
	Header      ClientHeader
	SubOp       SubRecordSubOp
	ID          ulid.ULID
	Put         record.PutSubRecordReq
	Key         string
	Status      uint8
	DropPayload bool
}

// SubRecordOpResp carries the response for a SubRecordSubOp.
type SubRecordOpResp struct {
	Err   WireError
	SubOp SubRecordSubOp
}

// EncodeSubRecordOpReq encodes SubRecordOpReq.
func EncodeSubRecordOpReq(req SubRecordOpReq) []byte {
	w := newBinWriter(64 + req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putUint8(uint8(req.SubOp))
	w.putULID(req.ID)
	switch req.SubOp {
	case SubRecordOpPut:
		w.putSubRecord(req.Put.Record)
		w.putInt32(int32(req.Put.MaxCount))
		w.putInt64(req.Put.MaxAggPayload)
		w.putUint8(req.Put.OverflowStatus)
		w.putBool(req.Put.RejectOnOverflow)
	case SubRecordOpSetStatus:
		w.putString(req.Key)
		w.putUint8(req.Status)
		w.putBool(req.DropPayload)
	}
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeSubRecordOpReq decodes SubRecordOpReq.
func DecodeSubRecordOpReq(b []byte) (SubRecordOpReq, error) {
	r := newBinReader(b)
	var req SubRecordOpReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	op, err := r.getUint8()
	if err != nil {
		return req, err
	}
	req.SubOp = SubRecordSubOp(op)
	if req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	switch req.SubOp {
	case SubRecordOpPut:
		if req.Put.Record, err = r.getSubRecord(); err != nil {
			return req, err
		}
		maxCount, err := r.getInt32()
		if err != nil {
			return req, err
		}
		req.Put.MaxCount = int(maxCount)
		if req.Put.MaxAggPayload, err = r.getInt64(); err != nil {
			return req, err
		}
		if req.Put.OverflowStatus, err = r.getUint8(); err != nil {
			return req, err
		}
		if req.Put.RejectOnOverflow, err = r.getBool(); err != nil {
			return req, err
		}
	case SubRecordOpSetStatus:
		if req.Key, err = r.getString(); err != nil {
			return req, err
		}
		if req.Status, err = r.getUint8(); err != nil {
			return req, err
		}
		if req.DropPayload, err = r.getBool(); err != nil {
			return req, err
		}
	default:
		return req, fmt.Errorf("%w: unknown sub-record sub-op %d", ErrInvalidMessage, op)
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeSubRecordOpResp encodes SubRecordOpResp.
func EncodeSubRecordOpResp(resp SubRecordOpResp) []byte {
	w := newBinWriter(40)
	w.putWireError(resp.Err)
	w.putUint8(uint8(resp.SubOp))
	return w.buf
}

// DecodeSubRecordOpResp decodes SubRecordOpResp.
func DecodeSubRecordOpResp(b []byte) (SubRecordOpResp, error) {
	r := newBinReader(b)
	var resp SubRecordOpResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	op, err := r.getUint8()
	if err != nil {
		return resp, err
	}
	resp.SubOp = SubRecordSubOp(op)
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// MailboxSubOp identifies the specific mailbox operation multiplexed on MsgInboxOp.
type MailboxSubOp uint8

const (
	MailboxOpSaveItem    MailboxSubOp = 1
	MailboxOpRecordWait  MailboxSubOp = 2
	MailboxOpTimeoutWait MailboxSubOp = 3
	MailboxOpClose       MailboxSubOp = 4
	MailboxOpDeleteWait  MailboxSubOp = 5
)

// MailboxOpReq carries a mailbox mutation.
type MailboxOpReq struct {
	Header  ClientHeader
	SubOp   MailboxSubOp
	ID      ulid.ULID
	Append  record.MailboxAppendReq
	Wait    record.MailboxWait
	Closing record.MailboxClose
	Mailbox string
	WaitID  string
	Data    []byte
}

// MailboxOpResp carries the response for any MailboxSubOp.
type MailboxOpResp struct {
	Err        WireError
	SubOp      MailboxSubOp
	Wake       *record.MailboxWake
	HasPending bool
}

// EncodeMailboxOpReq encodes MailboxOpReq using compact binary framing.
func EncodeMailboxOpReq(req MailboxOpReq) ([]byte, error) {
	w := newBinWriter(64 + req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putUint8(uint8(req.SubOp))
	w.putULID(req.ID)
	switch req.SubOp {
	case MailboxOpSaveItem:
		w.putString(req.Append.ItemID)
		w.putString(req.Append.Mailbox)
		w.putBytes(req.Append.Value)
		w.putString(req.Append.ItemTag)
		w.putInt64(int64(req.Append.MaxItems))
		w.putInt64(int64(req.Append.MaxStateSize))
	case MailboxOpRecordWait:
		w.putMailboxWait(req.Wait)
	case MailboxOpTimeoutWait:
		w.putString(req.Mailbox)
		w.putString(req.WaitID)
		w.putBytes(req.Data)
	case MailboxOpClose:
		w.putString(req.Closing.ItemID)
		w.putString(req.Closing.Mailbox)
	case MailboxOpDeleteWait:
		w.putString(req.Mailbox)
		w.putString(req.WaitID)
	default:
		return nil, fmt.Errorf("%w: unknown mailbox sub-op %d", ErrInvalidMessage, req.SubOp)
	}
	return w.finishRecordRequest(req.Header.Attribution), nil
}

// DecodeMailboxOpReq decodes MailboxOpReq.
func DecodeMailboxOpReq(b []byte) (MailboxOpReq, error) {
	r := newBinReader(b)
	var req MailboxOpReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	op, err := r.getUint8()
	if err != nil {
		return req, err
	}
	req.SubOp = MailboxSubOp(op)
	if req.ID, err = r.getULID(); err != nil {
		return req, err
	}
	switch req.SubOp {
	case MailboxOpSaveItem:
		if req.Append.ItemID, err = r.getString(); err != nil {
			return req, err
		}
		if req.Append.Mailbox, err = r.getString(); err != nil {
			return req, err
		}
		if req.Append.Value, err = r.getBytes(); err != nil {
			return req, err
		}
		if req.Append.ItemTag, err = r.getString(); err != nil {
			return req, err
		}
		mi, err := r.getInt64()
		if err != nil {
			return req, err
		}
		req.Append.MaxItems = int(mi)
		mss, err := r.getInt64()
		if err != nil {
			return req, err
		}
		req.Append.MaxStateSize = int(mss)
	case MailboxOpRecordWait:
		if req.Wait, err = r.getMailboxWait(); err != nil {
			return req, err
		}
	case MailboxOpTimeoutWait:
		if req.Mailbox, err = r.getString(); err != nil {
			return req, err
		}
		if req.WaitID, err = r.getString(); err != nil {
			return req, err
		}
		if req.Data, err = r.getBytes(); err != nil {
			return req, err
		}
	case MailboxOpClose:
		if req.Closing.ItemID, err = r.getString(); err != nil {
			return req, err
		}
		if req.Closing.Mailbox, err = r.getString(); err != nil {
			return req, err
		}
	case MailboxOpDeleteWait:
		if req.Mailbox, err = r.getString(); err != nil {
			return req, err
		}
		if req.WaitID, err = r.getString(); err != nil {
			return req, err
		}
	default:
		return req, fmt.Errorf("%w: unknown mailbox sub-op %d", ErrInvalidMessage, op)
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeMailboxOpResp encodes MailboxOpResp using compact binary framing.
func EncodeMailboxOpResp(resp MailboxOpResp) ([]byte, error) {
	w := newBinWriter(64)
	w.putWireError(resp.Err)
	w.putUint8(uint8(resp.SubOp))
	if resp.Err.Code == WireErrNone {
		switch resp.SubOp {
		case MailboxOpSaveItem, MailboxOpRecordWait, MailboxOpTimeoutWait:
			w.putMailboxWake(resp.Wake)
		case MailboxOpClose:
			w.putMailboxWake(resp.Wake)
			w.putBool(resp.HasPending)
		}
	}
	return w.buf, nil
}

// DecodeMailboxOpResp decodes MailboxOpResp.
func DecodeMailboxOpResp(b []byte) (MailboxOpResp, error) {
	r := newBinReader(b)
	var resp MailboxOpResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	op, err := r.getUint8()
	if err != nil {
		return resp, err
	}
	resp.SubOp = MailboxSubOp(op)
	if resp.Err.Code == WireErrNone {
		switch resp.SubOp {
		case MailboxOpSaveItem, MailboxOpRecordWait, MailboxOpTimeoutWait, MailboxOpClose:
			if resp.Wake, err = r.getMailboxWake(); err != nil {
				return resp, err
			}
			if resp.SubOp == MailboxOpClose {
				if resp.HasPending, err = r.getBool(); err != nil {
					return resp, err
				}
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// FinalizationClaimSubOp identifies the sub-operation on MsgFinalizationClaim.
type FinalizationClaimSubOp uint8

const (
	FinalizationClaimAcquire FinalizationClaimSubOp = 1
	FinalizationClaimRelease FinalizationClaimSubOp = 2
	// FinalizationClaimRenew is reserved.  nodes answer it with an error, and
	// no other sub-op can use the value 3.
	FinalizationClaimRenew FinalizationClaimSubOp = 3
)

// FinalizationClaimReq requests acquiring or releasing a fencing lease on a
// shard. HandleID carries the durable WAL-replicated fencing token returned by
// FinalizationClaimAcquire.
type FinalizationClaimReq struct {
	Header   ClientHeader
	SubOp    FinalizationClaimSubOp
	RouteID  ulid.ULID
	Key      record.Key128
	HandleID uint64
	// TTLMS stays in the encoding so that requests from older clients decode.
	TTLMS int64
}

// FinalizationClaimResp returns whether the lease was acquired (with the
// durable fencing token in HandleID and expiry in ExpiresAtMS) and any error.
type FinalizationClaimResp struct {
	Err         WireError
	Claimed     bool
	HandleID    uint64
	ExpiresAtMS int64
}

// EncodeFinalizationClaimReq encodes FinalizationClaimReq.
func EncodeFinalizationClaimReq(req FinalizationClaimReq) ([]byte, error) {
	w := newBinWriter(96 + req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putUint8(uint8(req.SubOp))
	w.putULID(req.RouteID)
	w.putKey128(req.Key)
	w.putUint64(req.HandleID)
	w.putInt64(req.TTLMS)
	return w.finishRecordRequest(req.Header.Attribution), nil
}

// DecodeFinalizationClaimReq decodes FinalizationClaimReq.
func DecodeFinalizationClaimReq(b []byte) (FinalizationClaimReq, error) {
	r := newBinReader(b)
	var req FinalizationClaimReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	op, err := r.getUint8()
	if err != nil {
		return req, err
	}
	req.SubOp = FinalizationClaimSubOp(op)
	if req.RouteID, err = r.getULID(); err != nil {
		return req, err
	}
	if req.Key, err = r.getKey128(); err != nil {
		return req, err
	}
	if req.HandleID, err = r.getUint64(); err != nil {
		return req, err
	}
	if r.remaining() > 0 {
		if req.TTLMS, err = r.getInt64(); err != nil {
			return req, err
		}
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeFinalizationClaimResp encodes FinalizationClaimResp.
func EncodeFinalizationClaimResp(resp FinalizationClaimResp) []byte {
	w := newBinWriter(48)
	w.putWireError(resp.Err)
	w.putBool(resp.Claimed)
	w.putUint64(resp.HandleID)
	w.putInt64(resp.ExpiresAtMS)
	return w.buf
}

// DecodeFinalizationClaimResp decodes FinalizationClaimResp.
func DecodeFinalizationClaimResp(b []byte) (FinalizationClaimResp, error) {
	r := newBinReader(b)
	var resp FinalizationClaimResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Claimed, err = r.getBool(); err != nil {
		return resp, err
	}
	if resp.HandleID, err = r.getUint64(); err != nil {
		return resp, err
	}
	if r.remaining() > 0 {
		if resp.ExpiresAtMS, err = r.getInt64(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// IdemClaimReq claims a global TTL key on an authoritative IdemShard.
type IdemClaimReq struct {
	Header    ClientHeader
	AccountID string
	IdemKey   string
	RunID     ulid.ULID
}

// IdemClaimResp returns the claim outcome and associated RunID.
type IdemClaimResp struct {
	Err    WireError
	RunID  ulid.ULID
	Status IdemClaimStatus
}

// EncodeIdemClaimReq encodes IdemClaimReq.
func EncodeIdemClaimReq(req IdemClaimReq) []byte {
	w := newBinWriter(56 + len(req.AccountID) + len(req.IdemKey) + req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putString(req.AccountID)
	w.putString(req.IdemKey)
	w.putULID(req.RunID)
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeIdemClaimReq decodes IdemClaimReq.
func DecodeIdemClaimReq(b []byte) (IdemClaimReq, error) {
	r := newBinReader(b)
	var req IdemClaimReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.AccountID, err = r.getString(); err != nil {
		return req, err
	}
	if req.IdemKey, err = r.getString(); err != nil {
		return req, err
	}
	if req.RunID, err = r.getULID(); err != nil {
		return req, err
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeIdemClaimResp encodes IdemClaimResp.
func EncodeIdemClaimResp(resp IdemClaimResp) []byte {
	w := newBinWriter(40)
	w.putWireError(resp.Err)
	w.putULID(resp.RunID)
	w.putUint8(uint8(resp.Status))
	return w.buf
}

// DecodeIdemClaimResp decodes IdemClaimResp.
func DecodeIdemClaimResp(b []byte) (IdemClaimResp, error) {
	r := newBinReader(b)
	var resp IdemClaimResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.RunID, err = r.getULID(); err != nil {
		return resp, err
	}
	st, err := r.getUint8()
	if err != nil {
		return resp, err
	}
	resp.Status = IdemClaimStatus(st)
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// IdemLookupReq looks up a global key on an IdemShard or a local key on a RunShard.
type IdemLookupReq struct {
	Header    ClientHeader
	RouteID   ulid.ULID
	LocalKey  record.Key128
	Namespace string
	Key       string
}

// EncodeIdemLookupReq encodes IdemLookupReq.
func EncodeIdemLookupReq(req IdemLookupReq) []byte {
	w := newBinWriter(80 + len(req.Namespace) + len(req.Key) + req.Header.Attribution.wireSize())
	w.putClientHeader(req.Header)
	w.putULID(req.RouteID)
	w.putKey128(req.LocalKey)
	w.putString(req.Namespace)
	w.putString(req.Key)
	return w.finishRecordRequest(req.Header.Attribution)
}

// DecodeIdemLookupReq decodes IdemLookupReq.
func DecodeIdemLookupReq(b []byte) (IdemLookupReq, error) {
	r := newBinReader(b)
	var req IdemLookupReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.RouteID, err = r.getULID(); err != nil {
		return req, err
	}
	if req.LocalKey, err = r.getKey128(); err != nil {
		return req, err
	}
	if req.Namespace, err = r.getString(); err != nil {
		return req, err
	}
	if req.Key, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.finishRecordRequest(&req.Header); err != nil {
		return req, err
	}
	return req, nil
}

// --- Coordinator RPC Wire Codecs (64..95) ---

// EncodeReportReq encodes a NodeReport for MsgReportReq.
func EncodeReportReq(rep NodeReport) ([]byte, error) {
	return json.Marshal(rep)
}

// DecodeReportReq decodes a NodeReport from MsgReportReq.
func DecodeReportReq(b []byte) (NodeReport, error) {
	var rep NodeReport
	if err := json.Unmarshal(b, &rep); err != nil {
		return rep, fmt.Errorf("%w: decode report req: %v", ErrInvalidMessage, err)
	}
	return rep, nil
}

// ReportResp wraps ReportReply with a structured WireError for MsgReportResp.
type ReportResp struct {
	Err   WireError
	Reply ReportReply
}

// EncodeReportResp encodes ReportResp.
func EncodeReportResp(reply ReportReply, err error) ([]byte, error) {
	w := newBinWriter(128)
	we := EncodeWireError(err)
	w.putWireError(we)
	if we.Code == WireErrNone {
		raw, err := json.Marshal(reply)
		if err != nil {
			return nil, err
		}
		w.putBytes(raw)
	}
	return w.buf, nil
}

// DecodeReportResp decodes ReportResp.
func DecodeReportResp(b []byte) (ReportReply, error) {
	r := newBinReader(b)
	we, err := r.getWireError()
	if err != nil {
		return ReportReply{}, err
	}
	if we.Code != WireErrNone {
		if err := r.checkDone(); err != nil {
			return ReportReply{}, err
		}
		return ReportReply{}, DecodeWireError(we)
	}
	raw, err := r.getBytes()
	if err != nil {
		return ReportReply{}, err
	}
	var reply ReportReply
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &reply); err != nil {
			return ReportReply{}, fmt.Errorf("%w: decode report resp: %v", ErrInvalidMessage, err)
		}
		if reply.Table != nil {
			reply.Table.normalize()
		}
	}
	if err := r.checkDone(); err != nil {
		return ReportReply{}, err
	}
	return reply, nil
}

// EncodeProposeReq encodes a Table Command for MsgProposeReq.
func EncodeProposeReq(cmd Command) ([]byte, error) {
	return EncodeCommand(cmd)
}

// DecodeProposeReq decodes a Table Command from MsgProposeReq.
func DecodeProposeReq(b []byte) (Command, error) {
	return DecodeCommand(b)
}

// EncodeProposeResp encodes a proposed Table result or error for MsgProposeResp.
func EncodeProposeResp(tbl *Table, err error) ([]byte, error) {
	w := newBinWriter(128)
	we := EncodeWireError(err)
	w.putWireError(we)
	if we.Code == WireErrNone {
		var raw []byte
		if tbl != nil {
			var mErr error
			raw, mErr = tbl.MarshalBinary()
			if mErr != nil {
				return nil, mErr
			}
		}
		w.putBytes(raw)
	}
	return w.buf, nil
}

// DecodeProposeResp decodes MsgProposeResp.
func DecodeProposeResp(b []byte) (*Table, error) {
	r := newBinReader(b)
	we, err := r.getWireError()
	if err != nil {
		return nil, err
	}
	if we.Code != WireErrNone {
		if err := r.checkDone(); err != nil {
			return nil, err
		}
		return nil, DecodeWireError(we)
	}
	raw, err := r.getBytes()
	if err != nil {
		return nil, err
	}
	if err := r.checkDone(); err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	return DecodeTable(raw)
}

// GetTableReq requests the latest routing table known to a node or coordinator.
// When Linearizable is true, the receiver MUST execute a linearizable Raft
// leader barrier (GetAuthoritativeTable) and return *NotLeaderError on
// non-leaders instead of serving a cached/follower table.
type GetTableReq struct {
	KnownVersion uint64
	Linearizable bool
}

// GetTableResp carries the routing table and current coordinator leader address.
type GetTableResp struct {
	Err        WireError
	Table      *Table
	LeaderAddr string
}

// EncodeGetTableReq encodes GetTableReq. Non-linearizable requests keep the
// legacy 8-byte encoding; linearizable requests append a 1-byte flag (1).
func EncodeGetTableReq(req GetTableReq) []byte {
	if req.Linearizable {
		w := newBinWriter(9)
		w.putUint64(req.KnownVersion)
		w.putUint8(1)
		return w.buf
	}
	w := newBinWriter(8)
	w.putUint64(req.KnownVersion)
	return w.buf
}

// DecodeGetTableReq decodes GetTableReq, supporting legacy empty/8-byte cached
// requests, a 1-byte linearizable flag ({1}), and 9-byte [KnownVersion][flag].
func DecodeGetTableReq(b []byte) (GetTableReq, error) {
	if len(b) == 0 {
		return GetTableReq{}, nil
	}
	if len(b) == 1 {
		if b[0] > 1 {
			return GetTableReq{}, fmt.Errorf("%w: invalid GetTableReq linearizable flag %d", ErrInvalidMessage, b[0])
		}
		return GetTableReq{Linearizable: b[0] == 1}, nil
	}
	r := newBinReader(b)
	var req GetTableReq
	var err error
	if req.KnownVersion, err = r.getUint64(); err != nil {
		return req, err
	}
	if r.remaining() == 1 {
		flag, err := r.getUint8()
		if err != nil {
			return req, err
		}
		if flag > 1 {
			return req, fmt.Errorf("%w: invalid GetTableReq linearizable flag %d", ErrInvalidMessage, flag)
		}
		req.Linearizable = flag == 1
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeGetTableResp encodes GetTableResp.
func EncodeGetTableResp(tbl *Table, leaderAddr string, err error) ([]byte, error) {
	w := newBinWriter(128)
	we := EncodeWireError(err)
	w.putWireError(we)
	w.putString(leaderAddr)
	if we.Code == WireErrNone {
		var raw []byte
		if tbl != nil {
			var mErr error
			raw, mErr = tbl.MarshalBinary()
			if mErr != nil {
				return nil, mErr
			}
		}
		w.putBytes(raw)
	}
	return w.buf, nil
}

// DecodeGetTableResp decodes GetTableResp.
func DecodeGetTableResp(b []byte) (*Table, string, error) {
	r := newBinReader(b)
	we, err := r.getWireError()
	if err != nil {
		return nil, "", err
	}
	leaderAddr, err := r.getString()
	if err != nil {
		return nil, "", err
	}
	if we.Code != WireErrNone {
		if err := r.checkDone(); err != nil {
			return nil, leaderAddr, err
		}
		return nil, leaderAddr, DecodeWireError(we)
	}
	raw, err := r.getBytes()
	if err != nil {
		return nil, leaderAddr, err
	}
	if err := r.checkDone(); err != nil {
		return nil, leaderAddr, err
	}
	if len(raw) == 0 {
		return nil, leaderAddr, nil
	}
	tbl, err := DecodeTable(raw)
	if err != nil {
		return nil, leaderAddr, err
	}
	return tbl, leaderAddr, nil
}

// WatchTableReq requests a long-poll wait until the routing table version
// exceeds AfterVersion or TimeoutMS elapses.
type WatchTableReq struct {
	AfterVersion uint64
	TimeoutMS    int64
}

// EncodeWatchTableReq encodes WatchTableReq.
func EncodeWatchTableReq(req WatchTableReq) []byte {
	w := newBinWriter(16)
	w.putUint64(req.AfterVersion)
	w.putInt64(req.TimeoutMS)
	return w.buf
}

// DecodeWatchTableReq decodes WatchTableReq.
func DecodeWatchTableReq(b []byte) (WatchTableReq, error) {
	r := newBinReader(b)
	var req WatchTableReq
	var err error
	if req.AfterVersion, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.TimeoutMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeWatchTableResp encodes a table watch response.
func EncodeWatchTableResp(tbl *Table, leaderAddr string, err error) ([]byte, error) {
	return EncodeGetTableResp(tbl, leaderAddr, err)
}

// DecodeWatchTableResp decodes a table watch response.
func DecodeWatchTableResp(b []byte) (*Table, string, error) {
	return DecodeGetTableResp(b)
}

// --- Admin RPC Wire Codecs (96..127) ---

// AdminAddEpochReq schedules a new placement epoch starting at StartMS.
type AdminAddEpochReq struct {
	StartMS int64
	Shards  []WeightedShard
}

// EncodeAdminAddEpochReq encodes AdminAddEpochReq.
func EncodeAdminAddEpochReq(req AdminAddEpochReq) []byte {
	w := newBinWriter(16 + len(req.Shards)*8)
	w.putInt64(req.StartMS)
	w.putUint32(uint32(len(req.Shards)))
	for _, ws := range req.Shards {
		w.putUint32(ws.ShardID)
		w.putUint32(ws.Weight)
	}
	return w.buf
}

// DecodeAdminAddEpochReq decodes AdminAddEpochReq.
func DecodeAdminAddEpochReq(b []byte) (AdminAddEpochReq, error) {
	r := newBinReader(b)
	var req AdminAddEpochReq
	var err error
	if req.StartMS, err = r.getInt64(); err != nil {
		return req, err
	}
	n, err := r.getUint32()
	if err != nil {
		return req, err
	}
	if uint64(n) > uint64(r.remaining()/8+1) || n > math.MaxInt32 {
		return req, fmt.Errorf("%w: implausible epoch shard count %d", ErrInvalidMessage, n)
	}
	if n > 0 {
		req.Shards = make([]WeightedShard, n)
		for i := range n {
			sid, err := r.getUint32()
			if err != nil {
				return req, err
			}
			wt, err := r.getUint32()
			if err != nil {
				return req, err
			}
			req.Shards[i] = WeightedShard{ShardID: sid, Weight: wt}
		}
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeAdminTransferPrimaryReq encodes AdminTransferPrimaryReq.
func EncodeAdminTransferPrimaryReq(req AdminTransferPrimaryReq) []byte {
	w := newBinWriter(12 + len(req.ToNodeID))
	w.putUint32(req.ShardID)
	w.putString(req.ToNodeID)
	return w.buf
}

// DecodeAdminTransferPrimaryReq decodes AdminTransferPrimaryReq.
func DecodeAdminTransferPrimaryReq(b []byte) (AdminTransferPrimaryReq, error) {
	r := newBinReader(b)
	var req AdminTransferPrimaryReq
	var err error
	if req.ShardID, err = r.getUint32(); err != nil {
		return req, err
	}
	if req.ToNodeID, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeAdminMoveShardReq encodes AdminMoveShardReq.
func EncodeAdminMoveShardReq(req AdminMoveShardReq) []byte {
	w := newBinWriter(16 + len(req.FromNodeID) + len(req.ToNodeID))
	w.putUint32(req.ShardID)
	w.putString(req.FromNodeID)
	w.putString(req.ToNodeID)
	return w.buf
}

// DecodeAdminMoveShardReq decodes AdminMoveShardReq.
func DecodeAdminMoveShardReq(b []byte) (AdminMoveShardReq, error) {
	r := newBinReader(b)
	var req AdminMoveShardReq
	var err error
	if req.ShardID, err = r.getUint32(); err != nil {
		return req, err
	}
	if req.FromNodeID, err = r.getString(); err != nil {
		return req, err
	}
	if req.ToNodeID, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeAdminDrainNodeReq encodes AdminDrainNodeReq.
func EncodeAdminDrainNodeReq(req AdminDrainNodeReq) []byte {
	w := newBinWriter(12 + len(req.NodeID))
	w.putString(req.NodeID)
	w.putBool(req.Drain)
	return w.buf
}

// DecodeAdminDrainNodeReq decodes AdminDrainNodeReq.
func DecodeAdminDrainNodeReq(b []byte) (AdminDrainNodeReq, error) {
	r := newBinReader(b)
	var req AdminDrainNodeReq
	var err error
	if req.NodeID, err = r.getString(); err != nil {
		return req, err
	}
	if req.Drain, err = r.getBool(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeAdminForceRemoveMemberReq encodes AdminForceRemoveMemberReq.
func EncodeAdminForceRemoveMemberReq(req AdminForceRemoveMemberReq) []byte {
	w := newBinWriter(12 + len(req.NodeID))
	w.putUint32(req.ShardID)
	w.putString(req.NodeID)
	return w.buf
}

// DecodeAdminForceRemoveMemberReq decodes AdminForceRemoveMemberReq.
func DecodeAdminForceRemoveMemberReq(b []byte) (AdminForceRemoveMemberReq, error) {
	r := newBinReader(b)
	var req AdminForceRemoveMemberReq
	var err error
	if req.ShardID, err = r.getUint32(); err != nil {
		return req, err
	}
	if req.NodeID, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeAdminForceElectReq encodes AdminForceElectReq.
func EncodeAdminForceElectReq(req AdminForceElectReq) []byte {
	w := newBinWriter(13 + len(req.CandidateNodeID))
	w.putUint32(req.ShardID)
	w.putString(req.CandidateNodeID)
	w.putBool(req.AllowDataLoss)
	return w.buf
}

// DecodeAdminForceElectReq decodes AdminForceElectReq.
func DecodeAdminForceElectReq(b []byte) (AdminForceElectReq, error) {
	r := newBinReader(b)
	var req AdminForceElectReq
	var err error
	if req.ShardID, err = r.getUint32(); err != nil {
		return req, err
	}
	if req.CandidateNodeID, err = r.getString(); err != nil {
		return req, err
	}
	if r.remaining() > 0 {
		if req.AllowDataLoss, err = r.getBool(); err != nil {
			return req, err
		}
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeAdminRemoveNodeReq encodes AdminRemoveNodeReq.
func EncodeAdminRemoveNodeReq(req AdminRemoveNodeReq) []byte {
	w := newBinWriter(8 + len(req.NodeID))
	w.putString(req.NodeID)
	return w.buf
}

// DecodeAdminRemoveNodeReq decodes AdminRemoveNodeReq.
func DecodeAdminRemoveNodeReq(b []byte) (AdminRemoveNodeReq, error) {
	r := newBinReader(b)
	var req AdminRemoveNodeReq
	var err error
	if req.NodeID, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeAdminClearNodeDegradedReq encodes AdminClearNodeDegradedReq.
func EncodeAdminClearNodeDegradedReq(req AdminClearNodeDegradedReq) []byte {
	w := newBinWriter(8 + len(req.NodeID))
	w.putString(req.NodeID)
	return w.buf
}

// DecodeAdminClearNodeDegradedReq decodes AdminClearNodeDegradedReq.
func DecodeAdminClearNodeDegradedReq(b []byte) (AdminClearNodeDegradedReq, error) {
	r := newBinReader(b)
	var req AdminClearNodeDegradedReq
	var err error
	if req.NodeID, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}
