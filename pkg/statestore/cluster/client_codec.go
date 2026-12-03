package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/oklog/ulid/v2"
)

// Additional client RPC wire message IDs within the client namespace (32..63).
const (
	MsgConsumePause          uint8 = 54
	MsgIncrementMetadataSize uint8 = 55
)

// ExecutionStateMask selects which run-state components LoadExecutionState
// populates in a single round trip.
type ExecutionStateMask uint32

const (
	MaskMetadata   ExecutionStateMask = 1 << iota
	MaskEvents
	MaskSteps
	MaskStepInputs
	MaskStack
	MaskPending
	MaskDefersMeta
	MaskInboxWaits

	MaskAll ExecutionStateMask = MaskMetadata | MaskEvents | MaskSteps | MaskStepInputs | MaskStack | MaskPending | MaskDefersMeta | MaskInboxWaits
)

// ExecutionState holds the composite subset of run state requested by
// LoadExecutionState alongside the shard WAL LSN observed at read time.
type ExecutionState struct {
	RunLSN     uint64
	Metadata   statev2.Metadata
	Events     []json.RawMessage
	Steps      map[string]json.RawMessage
	StepInputs map[string]json.RawMessage
	Stack      []string
	Pending    []string
	DefersMeta map[string]statev2.DeferMeta
	InboxWaits statev2.InboxWaitSet
}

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

	// State and state/v2 domain sentinels.
	WireErrIdentifierExists
	WireErrIdentifierTombstone
	WireErrRunNotFound
	WireErrMetadataNotFound
	WireErrDuplicateResponse
	WireErrIdempotentResponse
	WireErrEventNotFound
	WireErrFunctionOverflowed
	WireErrStateOverflowed
	WireErrDeferLimitExceeded
	WireErrDeferInputAggregateExceeded
	WireErrDeferInputTooLarge
	WireErrDeferInputInvalid
	WireErrDeferMetaTooLarge
	WireErrDeferMetaInvalid
	WireErrInboxStepsFull
	WireErrInboxStateFull
	WireErrInboxClosed
	WireErrStepInputTooLarge
	WireErrStepOutputTooLarge
	WireErrStepIncomplete
	WireErrPauseNotFound
	WireErrInvokePauseNotFound
	WireErrPauseNotInBuffer
	WireErrPauseLeased
	WireErrPauseAlreadyExists
	WireErrSignalConflict
	WireErrInvalidIdentifier
	WireErrFunctionCancelled
	WireErrFunctionComplete
	WireErrFunctionFailed
	WireErrFunctionPaused
	WireErrTimeoutTooLong
	WireErrConnectWorkerCapacity

	// Storage engine sentinels.
	WireErrEngineClosed
	WireErrFenced
	WireErrMutationOutcomeUnknown
	WireErrIdemFull
	WireErrClaimFull
	WireErrIndexFull
	WireErrIndexClosed
	WireErrOutOfMemory
	WireErrChunkTooLarge
	WireErrInvalidSize
	WireErrInvalidHandle
	WireErrArenaClosed
	WireErrCorruptFreeChunk
	WireErrCorruptFrame
	WireErrAuxSpillClosed
	WireErrCorruptAuxSpill
	WireErrAuxSpillNotConfigured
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

// EncodeWireError converts err into a structured WireError that preserves
// typed cluster routing errors and canonical domain sentinels.
func EncodeWireError(err error) WireError {
	if err == nil {
		return WireError{Code: WireErrNone}
	}

	// Post-stage ambiguous errors take precedence over retryable routing/fencing
	// errors so clients never auto-retry non-idempotent mutations after staging.
	if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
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
	var nle *NotLeaderError
	if errors.As(err, &nle) {
		return WireError{
			Code: WireErrNotLeader,
			Msg:  err.Error(),
			Data: []byte(nle.LeaderAddr),
		}
	}

	switch {
	case errors.Is(err, state.ErrIdentifierExists):
		return WireError{Code: WireErrIdentifierExists, Msg: err.Error()}
	case errors.Is(err, state.ErrIdentifierTombstone):
		return WireError{Code: WireErrIdentifierTombstone, Msg: err.Error()}
	case errors.Is(err, statev2.ErrRunNotFound):
		return WireError{Code: WireErrRunNotFound, Msg: err.Error()}
	case errors.Is(err, statev2.ErrMetadataNotFound):
		return WireError{Code: WireErrMetadataNotFound, Msg: err.Error()}
	case errors.Is(err, statev2.ErrDuplicateResponse):
		return WireError{Code: WireErrDuplicateResponse, Msg: err.Error()}
	case errors.Is(err, statev2.ErrIdempotentResponse):
		return WireError{Code: WireErrIdempotentResponse, Msg: err.Error()}
	case errors.Is(err, state.ErrEventNotFound):
		return WireError{Code: WireErrEventNotFound, Msg: err.Error()}
	case errors.Is(err, state.ErrFunctionOverflowed):
		return WireError{Code: WireErrFunctionOverflowed, Msg: err.Error()}
	case errors.Is(err, state.ErrStateOverflowed):
		return WireError{Code: WireErrStateOverflowed, Msg: err.Error()}
	case errors.Is(err, statev2.ErrDeferLimitExceeded):
		return WireError{Code: WireErrDeferLimitExceeded, Msg: err.Error()}
	case errors.Is(err, statev2.ErrDeferInputAggregateExceeded):
		return WireError{Code: WireErrDeferInputAggregateExceeded, Msg: err.Error()}
	case errors.Is(err, statev2.ErrDeferInputTooLarge):
		return WireError{Code: WireErrDeferInputTooLarge, Msg: err.Error()}
	case errors.Is(err, state.ErrDeferInputInvalid):
		return WireError{Code: WireErrDeferInputInvalid, Msg: err.Error()}
	case errors.Is(err, statev2.ErrDeferMetaTooLarge):
		return WireError{Code: WireErrDeferMetaTooLarge, Msg: err.Error()}
	case errors.Is(err, statev2.ErrDeferMetaInvalid):
		return WireError{Code: WireErrDeferMetaInvalid, Msg: err.Error()}
	case errors.Is(err, statev2.ErrInboxStepsFull):
		return WireError{Code: WireErrInboxStepsFull, Msg: err.Error()}
	case errors.Is(err, statev2.ErrInboxStateFull):
		return WireError{Code: WireErrInboxStateFull, Msg: err.Error()}
	case errors.Is(err, statev2.ErrInboxClosed):
		return WireError{Code: WireErrInboxClosed, Msg: err.Error()}
	case errors.Is(err, state.ErrStepInputTooLarge):
		return WireError{Code: WireErrStepInputTooLarge, Msg: err.Error()}
	case errors.Is(err, state.ErrStepOutputTooLarge):
		return WireError{Code: WireErrStepOutputTooLarge, Msg: err.Error()}
	case errors.Is(err, state.ErrStepIncomplete):
		return WireError{Code: WireErrStepIncomplete, Msg: err.Error()}
	case errors.Is(err, state.ErrPauseNotFound):
		return WireError{Code: WireErrPauseNotFound, Msg: err.Error()}
	case errors.Is(err, state.ErrInvokePauseNotFound):
		return WireError{Code: WireErrInvokePauseNotFound, Msg: err.Error()}
	case errors.Is(err, state.ErrPauseNotInBuffer):
		return WireError{Code: WireErrPauseNotInBuffer, Msg: err.Error()}
	case errors.Is(err, state.ErrPauseLeased):
		return WireError{Code: WireErrPauseLeased, Msg: err.Error()}
	case errors.Is(err, state.ErrPauseAlreadyExists):
		return WireError{Code: WireErrPauseAlreadyExists, Msg: err.Error()}
	case errors.Is(err, state.ErrSignalConflict):
		return WireError{Code: WireErrSignalConflict, Msg: err.Error()}
	case errors.Is(err, state.ErrInvalidIdentifier):
		return WireError{Code: WireErrInvalidIdentifier, Msg: err.Error()}
	case errors.Is(err, state.ErrFunctionCancelled):
		return WireError{Code: WireErrFunctionCancelled, Msg: err.Error()}
	case errors.Is(err, state.ErrFunctionComplete):
		return WireError{Code: WireErrFunctionComplete, Msg: err.Error()}
	case errors.Is(err, state.ErrFunctionFailed):
		return WireError{Code: WireErrFunctionFailed, Msg: err.Error()}
	case errors.Is(err, state.ErrFunctionPaused):
		return WireError{Code: WireErrFunctionPaused, Msg: err.Error()}
	case errors.Is(err, state.ErrTimeoutTooLong):
		return WireError{Code: WireErrTimeoutTooLong, Msg: err.Error()}
	case errors.Is(err, state.ErrConnectWorkerCapacity):
		return WireError{Code: WireErrConnectWorkerCapacity, Msg: err.Error()}

	case errors.Is(err, engine.ErrEngineClosed):
		return WireError{Code: WireErrEngineClosed, Msg: err.Error()}
	case errors.Is(err, engine.ErrFenced):
		return WireError{Code: WireErrFenced, Msg: err.Error()}
	case errors.Is(err, engine.ErrIdemFull):
		return WireError{Code: WireErrIdemFull, Msg: err.Error()}
	case errors.Is(err, engine.ErrClaimFull):
		return WireError{Code: WireErrClaimFull, Msg: err.Error()}
	case errors.Is(err, engine.ErrIndexFull):
		return WireError{Code: WireErrIndexFull, Msg: err.Error()}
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
	case errors.Is(err, engine.ErrAuxSpillClosed):
		return WireError{Code: WireErrAuxSpillClosed, Msg: err.Error()}
	case errors.Is(err, engine.ErrCorruptAuxSpill):
		return WireError{Code: WireErrCorruptAuxSpill, Msg: err.Error()}
	case errors.Is(err, engine.ErrAuxSpillNotConfigured):
		return WireError{Code: WireErrAuxSpillNotConfigured, Msg: err.Error()}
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
	case WireErrNotLeader:
		return &NotLeaderError{
			LeaderAddr: string(we.Data),
			Reason:     we.Msg,
		}

	case WireErrIdentifierExists:
		return wrapSentinel(state.ErrIdentifierExists, we.Msg)
	case WireErrIdentifierTombstone:
		return wrapSentinel(state.ErrIdentifierTombstone, we.Msg)
	case WireErrRunNotFound:
		return wrapSentinel(statev2.ErrRunNotFound, we.Msg)
	case WireErrMetadataNotFound:
		return wrapSentinel(statev2.ErrMetadataNotFound, we.Msg)
	case WireErrDuplicateResponse:
		return wrapSentinel(statev2.ErrDuplicateResponse, we.Msg)
	case WireErrIdempotentResponse:
		return wrapSentinel(statev2.ErrIdempotentResponse, we.Msg)
	case WireErrEventNotFound:
		return wrapSentinel(state.ErrEventNotFound, we.Msg)
	case WireErrFunctionOverflowed:
		return wrapSentinel(state.ErrFunctionOverflowed, we.Msg)
	case WireErrStateOverflowed:
		return wrapSentinel(state.ErrStateOverflowed, we.Msg)
	case WireErrDeferLimitExceeded:
		return wrapSentinel(statev2.ErrDeferLimitExceeded, we.Msg)
	case WireErrDeferInputAggregateExceeded:
		return wrapSentinel(statev2.ErrDeferInputAggregateExceeded, we.Msg)
	case WireErrDeferInputTooLarge:
		return wrapSentinel(statev2.ErrDeferInputTooLarge, we.Msg)
	case WireErrDeferInputInvalid:
		return wrapSentinel(state.ErrDeferInputInvalid, we.Msg)
	case WireErrDeferMetaTooLarge:
		return wrapSentinel(statev2.ErrDeferMetaTooLarge, we.Msg)
	case WireErrDeferMetaInvalid:
		return wrapSentinel(statev2.ErrDeferMetaInvalid, we.Msg)
	case WireErrInboxStepsFull:
		return wrapSentinel(statev2.ErrInboxStepsFull, we.Msg)
	case WireErrInboxStateFull:
		return wrapSentinel(statev2.ErrInboxStateFull, we.Msg)
	case WireErrInboxClosed:
		return wrapSentinel(statev2.ErrInboxClosed, we.Msg)
	case WireErrStepInputTooLarge:
		return wrapSentinel(state.ErrStepInputTooLarge, we.Msg)
	case WireErrStepOutputTooLarge:
		return wrapSentinel(state.ErrStepOutputTooLarge, we.Msg)
	case WireErrStepIncomplete:
		return wrapSentinel(state.ErrStepIncomplete, we.Msg)
	case WireErrPauseNotFound:
		return wrapSentinel(state.ErrPauseNotFound, we.Msg)
	case WireErrInvokePauseNotFound:
		return wrapSentinel(state.ErrInvokePauseNotFound, we.Msg)
	case WireErrPauseNotInBuffer:
		return wrapSentinel(state.ErrPauseNotInBuffer, we.Msg)
	case WireErrPauseLeased:
		return wrapSentinel(state.ErrPauseLeased, we.Msg)
	case WireErrPauseAlreadyExists:
		return wrapSentinel(state.ErrPauseAlreadyExists, we.Msg)
	case WireErrSignalConflict:
		return wrapSentinel(state.ErrSignalConflict, we.Msg)
	case WireErrInvalidIdentifier:
		return wrapSentinel(state.ErrInvalidIdentifier, we.Msg)
	case WireErrFunctionCancelled:
		return wrapSentinel(state.ErrFunctionCancelled, we.Msg)
	case WireErrFunctionComplete:
		return wrapSentinel(state.ErrFunctionComplete, we.Msg)
	case WireErrFunctionFailed:
		return wrapSentinel(state.ErrFunctionFailed, we.Msg)
	case WireErrFunctionPaused:
		return wrapSentinel(state.ErrFunctionPaused, we.Msg)
	case WireErrTimeoutTooLong:
		return wrapSentinel(state.ErrTimeoutTooLong, we.Msg)
	case WireErrConnectWorkerCapacity:
		return wrapSentinel(state.ErrConnectWorkerCapacity, we.Msg)

	case WireErrEngineClosed:
		return wrapSentinel(engine.ErrEngineClosed, we.Msg)
	case WireErrFenced:
		return wrapSentinel(engine.ErrFenced, we.Msg)
	case WireErrMutationOutcomeUnknown:
		return wrapSentinel(engine.ErrMutationOutcomeUnknown, we.Msg)
	case WireErrIdemFull:
		return wrapSentinel(engine.ErrIdemFull, we.Msg)
	case WireErrClaimFull:
		return wrapSentinel(engine.ErrClaimFull, we.Msg)
	case WireErrIndexFull:
		return wrapSentinel(engine.ErrIndexFull, we.Msg)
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
	case WireErrAuxSpillClosed:
		return wrapSentinel(engine.ErrAuxSpillClosed, we.Msg)
	case WireErrCorruptAuxSpill:
		return wrapSentinel(engine.ErrCorruptAuxSpill, we.Msg)
	case WireErrAuxSpillNotConfigured:
		return wrapSentinel(engine.ErrAuxSpillNotConfigured, we.Msg)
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

func (w *binWriter) putUUID(id uuid.UUID) {
	w.buf = append(w.buf, id[:]...)
}

func (r *binReader) getUUID() (uuid.UUID, error) {
	if r.remaining() < 16 {
		return uuid.UUID{}, fmt.Errorf("%w: truncated UUID", ErrInvalidMessage)
	}
	var id uuid.UUID
	copy(id[:], r.b[r.off:r.off+16])
	r.off += 16
	return id, nil
}

func (w *binWriter) putStateID(id statev2.ID) {
	w.putULID(id.RunID)
	w.putUUID(id.FunctionID)
	w.putUUID(id.Tenant.AppID)
	w.putUUID(id.Tenant.EnvID)
	w.putUUID(id.Tenant.AccountID)
}

func (r *binReader) getStateID() (statev2.ID, error) {
	var id statev2.ID
	var err error
	if id.RunID, err = r.getULID(); err != nil {
		return id, err
	}
	if id.FunctionID, err = r.getUUID(); err != nil {
		return id, err
	}
	if id.Tenant.AppID, err = r.getUUID(); err != nil {
		return id, err
	}
	if id.Tenant.EnvID, err = r.getUUID(); err != nil {
		return id, err
	}
	if id.Tenant.AccountID, err = r.getUUID(); err != nil {
		return id, err
	}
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

func (w *binWriter) putRawMessages(msgs []json.RawMessage) {
	if msgs == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putUint32(uint32(len(msgs)))
	for _, m := range msgs {
		w.putBytes(m)
	}
}

func (r *binReader) getRawMessages() ([]json.RawMessage, error) {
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
		return nil, fmt.Errorf("%w: implausible raw message slice len %d", ErrInvalidMessage, n)
	}
	out := make([]json.RawMessage, n)
	for i := range n {
		b, err := r.getBytes()
		if err != nil {
			return nil, err
		}
		if b != nil {
			out[i] = json.RawMessage(b)
		}
	}
	return out, nil
}

func (w *binWriter) putRawMessageMap(m map[string]json.RawMessage) {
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

func (r *binReader) getRawMessageMap() (map[string]json.RawMessage, error) {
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
	out := make(map[string]json.RawMessage, n)
	for range n {
		k, err := r.getString()
		if err != nil {
			return nil, err
		}
		v, err := r.getBytes()
		if err != nil {
			return nil, err
		}
		if v != nil {
			out[k] = json.RawMessage(v)
		} else {
			out[k] = nil
		}
	}
	return out, nil
}

// TODO(statestore): Replace json.Marshal/json.Unmarshal of statev2.Metadata with
// protobuf wire encoding once field parity with pkg/execution/state/v2/state_proto.go
// (MetadataToProto/MetadataFromProto) is audited across every statev2.Config field.
//
// Why JSON is kept here for now:
//   - Hand-rolling a positional binary layout for statev2.Metadata/Config creates
//     a rolling-upgrade compatibility hazard whenever fields are added to Config.
//   - Encoding via JSON adds ~15-20 allocs/op and ~4 KB/op on LoadMetadata and
//     LoadExecutionState (dominating per-RPC Go heap churn).
//   - Long-term path: negotiate a format byte via NodeRow.Protocols and encode
//     exact pb.Metadata wire bytes (either via statev2.MetadataToProto or
//     zero-alloc protowire.Append* directly from hotRunHeader/statev2.Metadata
//     into a pooled buffer) to get both protobuf schema evolution and low GC.
func (w *binWriter) putMetadata(md statev2.Metadata) error {
	raw, err := json.Marshal(md)
	if err != nil {
		return err
	}
	w.putBytes(raw)
	return nil
}

func (r *binReader) getMetadata() (statev2.Metadata, error) {
	raw, err := r.getBytesView()
	if err != nil {
		return statev2.Metadata{}, err
	}
	var md statev2.Metadata
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &md); err != nil {
			return statev2.Metadata{}, fmt.Errorf("%w: unmarshal metadata: %v", ErrInvalidMessage, err)
		}
	}
	statev2.InitConfig(&md.Config)
	return md, nil
}

func (w *binWriter) putState(st statev2.State) error {
	if err := w.putMetadata(st.Metadata); err != nil {
		return err
	}
	w.putRawMessages(st.Events)
	w.putRawMessageMap(st.Steps)
	return nil
}

func (r *binReader) getState() (statev2.State, error) {
	md, err := r.getMetadata()
	if err != nil {
		return statev2.State{}, err
	}
	events, err := r.getRawMessages()
	if err != nil {
		return statev2.State{}, err
	}
	steps, err := r.getRawMessageMap()
	if err != nil {
		return statev2.State{}, err
	}
	return statev2.State{
		Metadata: md,
		Events:   events,
		Steps:    steps,
	}, nil
}

func (w *binWriter) putDefer(d statev2.Defer) {
	w.putString(d.FnSlug)
	w.putString(d.HashedID)
	w.putInt32(int32(d.ScheduleStatus))
	w.putBytes(d.Input)
	w.putBytes(d.Meta)
}

func (r *binReader) getDefer() (statev2.Defer, error) {
	var d statev2.Defer
	var err error
	if d.FnSlug, err = r.getString(); err != nil {
		return d, err
	}
	if d.HashedID, err = r.getString(); err != nil {
		return d, err
	}
	status, err := r.getInt32()
	if err != nil {
		return d, err
	}
	d.ScheduleStatus = enums.DeferStatus(status)
	input, err := r.getBytes()
	if err != nil {
		return d, err
	}
	if input != nil {
		d.Input = json.RawMessage(input)
	}
	meta, err := r.getBytes()
	if err != nil {
		return d, err
	}
	if meta != nil {
		d.Meta = json.RawMessage(meta)
	}
	return d, nil
}

func (w *binWriter) putDeferMetaMap(m map[string]statev2.DeferMeta) {
	if m == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putUint32(uint32(len(m)))
	for k, v := range m {
		w.putString(k)
		w.putString(v.FnSlug)
		w.putString(v.HashedID)
		w.putInt32(int32(v.ScheduleStatus))
		w.putBytes(v.Meta)
	}
}

func (r *binReader) getDeferMetaMap() (map[string]statev2.DeferMeta, error) {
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
	if uint64(n) > uint64(r.remaining()/16+1) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible defer meta map len %d", ErrInvalidMessage, n)
	}
	out := make(map[string]statev2.DeferMeta, n)
	for range n {
		k, err := r.getString()
		if err != nil {
			return nil, err
		}
		var dm statev2.DeferMeta
		if dm.FnSlug, err = r.getString(); err != nil {
			return nil, err
		}
		if dm.HashedID, err = r.getString(); err != nil {
			return nil, err
		}
		st, err := r.getInt32()
		if err != nil {
			return nil, err
		}
		dm.ScheduleStatus = enums.DeferStatus(st)
		meta, err := r.getBytes()
		if err != nil {
			return nil, err
		}
		if meta != nil {
			dm.Meta = json.RawMessage(meta)
		}
		out[k] = dm
	}
	return out, nil
}

func (w *binWriter) putDeferMap(m map[string]statev2.Defer) {
	if m == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putUint32(uint32(len(m)))
	for k, v := range m {
		w.putString(k)
		w.putDefer(v)
	}
}

func (r *binReader) getDeferMap() (map[string]statev2.Defer, error) {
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
	if uint64(n) > uint64(r.remaining()/20+1) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible defer map len %d", ErrInvalidMessage, n)
	}
	out := make(map[string]statev2.Defer, n)
	for range n {
		k, err := r.getString()
		if err != nil {
			return nil, err
		}
		d, err := r.getDefer()
		if err != nil {
			return nil, err
		}
		out[k] = d
	}
	return out, nil
}

// --- Client Request & Response Wire Types ---

// ClientHeader is the leading routing header shared by all client RPCs.
type ClientHeader struct {
	ShardID      uint32
	Epoch        uint64
	TableVersion uint64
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

// CreateRunReq carries a run-creation request to the owning run shard.
type CreateRunReq struct {
	Header      ClientHeader
	IfNotExists bool
	State       statev2.CreateState
}

// CreateRunResp carries the resulting State and structured error for CreateRun.
// State may be populated even when Err is ErrIdentifierExists or ErrIdentifierTombstone.
type CreateRunResp struct {
	Err      WireError
	HasState bool
	State    statev2.State
}

// EncodeCreateRunReq encodes CreateRunReq to compact binary form.
func EncodeCreateRunReq(req CreateRunReq) ([]byte, error) {
	return appendCreateRunReq(nil, req)
}

func appendCreateRunReq(dst []byte, req CreateRunReq) ([]byte, error) {
	evts := req.State.Events
	if len(evts) == 0 && req.State.SerializedEvents.Len() > 0 {
		evts = req.State.SerializedEvents.RawMessages()
	}
	hint := 1024
	for _, ev := range evts {
		hint += 4 + len(ev)
	}
	w := newBinWriterInto(dst, hint)
	w.putClientHeader(req.Header)
	w.putBool(req.IfNotExists)
	if err := w.putMetadata(req.State.Metadata); err != nil {
		return nil, err
	}
	w.putRawMessages(evts)

	w.putUint32(uint32(len(req.State.Steps)))
	for _, st := range req.State.Steps {
		w.putString(st.ID)
		raw, err := json.Marshal(st.Data)
		if err != nil {
			return nil, fmt.Errorf("cluster: marshal create step %q: %w", st.ID, err)
		}
		w.putBytes(raw)
	}

	w.putUint32(uint32(len(req.State.StepInputs)))
	for _, st := range req.State.StepInputs {
		w.putString(st.ID)
		raw, err := json.Marshal(st.Data)
		if err != nil {
			return nil, fmt.Errorf("cluster: marshal create step input %q: %w", st.ID, err)
		}
		w.putBytes(raw)
	}
	return w.buf, nil
}

// DecodeCreateRunReq decodes CreateRunReq from binary bytes.
func DecodeCreateRunReq(b []byte) (CreateRunReq, error) {
	r := newBinReader(b)
	var req CreateRunReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.IfNotExists, err = r.getBool(); err != nil {
		return req, err
	}
	if req.State.Metadata, err = r.getMetadata(); err != nil {
		return req, err
	}
	if req.State.Events, err = r.getRawMessages(); err != nil {
		return req, err
	}

	numSteps, err := r.getUint32()
	if err != nil {
		return req, err
	}
	if uint64(numSteps) > uint64(r.remaining()/8+1) || numSteps > math.MaxInt32 {
		return req, fmt.Errorf("%w: implausible create step count %d", ErrInvalidMessage, numSteps)
	}
	if numSteps > 0 {
		req.State.Steps = make([]state.MemoizedStep, numSteps)
		for i := range numSteps {
			id, err := r.getString()
			if err != nil {
				return req, err
			}
			raw, err := r.getBytes()
			if err != nil {
				return req, err
			}
			req.State.Steps[i] = state.MemoizedStep{ID: id, Data: json.RawMessage(raw)}
		}
	}

	numInputs, err := r.getUint32()
	if err != nil {
		return req, err
	}
	if uint64(numInputs) > uint64(r.remaining()/8+1) || numInputs > math.MaxInt32 {
		return req, fmt.Errorf("%w: implausible create step input count %d", ErrInvalidMessage, numInputs)
	}
	if numInputs > 0 {
		req.State.StepInputs = make([]state.MemoizedStep, numInputs)
		for i := range numInputs {
			id, err := r.getString()
			if err != nil {
				return req, err
			}
			raw, err := r.getBytes()
			if err != nil {
				return req, err
			}
			req.State.StepInputs[i] = state.MemoizedStep{ID: id, Data: json.RawMessage(raw)}
		}
	}

	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeCreateRunResp encodes CreateRunResp.
func EncodeCreateRunResp(resp CreateRunResp) ([]byte, error) {
	hint := 64
	if resp.HasState {
		hint = 1024
		for _, ev := range resp.State.Events {
			hint += 4 + len(ev)
		}
		for k, v := range resp.State.Steps {
			hint += 8 + len(k) + len(v)
		}
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	w.putBool(resp.HasState)
	if resp.HasState {
		if err := w.putState(resp.State); err != nil {
			return nil, err
		}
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
	if resp.HasState, err = r.getBool(); err != nil {
		return resp, err
	}
	if resp.HasState {
		if resp.State, err = r.getState(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// RunIDReq is shared by single-run operations taking only a statev2.ID.
type RunIDReq struct {
	Header ClientHeader
	ID     statev2.ID
}

// EncodeRunIDReq encodes RunIDReq.
func EncodeRunIDReq(req RunIDReq) []byte {
	return appendRunIDReq(nil, req)
}

func appendRunIDReq(dst []byte, req RunIDReq) []byte {
	w := newBinWriterInto(dst, 100)
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	return w.buf
}

// DecodeRunIDReq decodes RunIDReq.
func DecodeRunIDReq(b []byte) (RunIDReq, error) {
	r := newBinReader(b)
	var req RunIDReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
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

// BoolResp carries a boolean result and structured error (e.g., Exists, SaveStep).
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

// LoadMetadataReq carries a LoadMetadata RPC with optional flags.
type LoadMetadataReq struct {
	Header                  ClientHeader
	ID                      statev2.ID
	OmitStackAndStepMetrics bool
}

// EncodeLoadMetadataReq encodes LoadMetadataReq.
func EncodeLoadMetadataReq(req LoadMetadataReq) []byte {
	return appendLoadMetadataReq(nil, req)
}

func appendLoadMetadataReq(dst []byte, req LoadMetadataReq) []byte {
	w := newBinWriterInto(dst, 104)
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	w.putBool(req.OmitStackAndStepMetrics)
	return w.buf
}

// DecodeLoadMetadataReq decodes LoadMetadataReq.
func DecodeLoadMetadataReq(b []byte) (LoadMetadataReq, error) {
	r := newBinReader(b)
	var req LoadMetadataReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	if req.OmitStackAndStepMetrics, err = r.getBool(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeMetadataResp encodes a LoadMetadata response.
func EncodeMetadataResp(md statev2.Metadata, err error) ([]byte, error) {
	we := EncodeWireError(err)
	hint := 64
	if we.Code == WireErrNone {
		hint = 1024
	}
	w := newBinWriter(hint)
	w.putWireError(we)
	if we.Code == WireErrNone {
		if err := w.putMetadata(md); err != nil {
			return nil, err
		}
	}
	return w.buf, nil
}

// DecodeMetadataResp decodes a LoadMetadata response.
func DecodeMetadataResp(b []byte) (statev2.Metadata, error) {
	r := newBinReader(b)
	we, err := r.getWireError()
	if err != nil {
		return statev2.Metadata{}, err
	}
	if we.Code != WireErrNone {
		if err := r.checkDone(); err != nil {
			return statev2.Metadata{}, err
		}
		return statev2.Metadata{}, DecodeWireError(we)
	}
	md, err := r.getMetadata()
	if err != nil {
		return statev2.Metadata{}, err
	}
	if err := r.checkDone(); err != nil {
		return statev2.Metadata{}, err
	}
	return md, nil
}

// EncodeRawMessagesResp encodes a slice of JSON raw messages (e.g., LoadEvents).
func EncodeRawMessagesResp(msgs []json.RawMessage, err error) []byte {
	w := newBinWriter(128)
	we := EncodeWireError(err)
	w.putWireError(we)
	if we.Code == WireErrNone {
		w.putRawMessages(msgs)
	}
	return w.buf
}

// DecodeRawMessagesResp decodes a slice of JSON raw messages.
func DecodeRawMessagesResp(b []byte) ([]json.RawMessage, error) {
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
	msgs, err := r.getRawMessages()
	if err != nil {
		return nil, err
	}
	if err := r.checkDone(); err != nil {
		return nil, err
	}
	return msgs, nil
}

// EncodeRawMessageMapResp encodes a map[string]json.RawMessage response.
func EncodeRawMessageMapResp(m map[string]json.RawMessage, err error) []byte {
	w := newBinWriter(128)
	we := EncodeWireError(err)
	w.putWireError(we)
	if we.Code == WireErrNone {
		w.putRawMessageMap(m)
	}
	return w.buf
}

// DecodeRawMessageMapResp decodes a map[string]json.RawMessage response.
func DecodeRawMessageMapResp(b []byte) (map[string]json.RawMessage, error) {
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
	m, err := r.getRawMessageMap()
	if err != nil {
		return nil, err
	}
	if err := r.checkDone(); err != nil {
		return nil, err
	}
	return m, nil
}

// EncodeStringSliceResp encodes a []string response (LoadStack, LoadPending).
func EncodeStringSliceResp(ss []string, err error) []byte {
	w := newBinWriter(64)
	we := EncodeWireError(err)
	w.putWireError(we)
	if we.Code == WireErrNone {
		w.putStringSlice(ss)
	}
	return w.buf
}

// DecodeStringSliceResp decodes a []string response.
func DecodeStringSliceResp(b []byte) ([]string, error) {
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
	ss, err := r.getStringSlice()
	if err != nil {
		return nil, err
	}
	if err := r.checkDone(); err != nil {
		return nil, err
	}
	return ss, nil
}

// LoadStepsWithIDsReq requests a specific subset of step IDs.
type LoadStepsWithIDsReq struct {
	Header  ClientHeader
	ID      statev2.ID
	StepIDs []string
}

// EncodeLoadStepsWithIDsReq encodes LoadStepsWithIDsReq.
func EncodeLoadStepsWithIDsReq(req LoadStepsWithIDsReq) []byte {
	w := newBinWriter(128)
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	w.putStringSlice(req.StepIDs)
	return w.buf
}

// DecodeLoadStepsWithIDsReq decodes LoadStepsWithIDsReq.
func DecodeLoadStepsWithIDsReq(b []byte) (LoadStepsWithIDsReq, error) {
	r := newBinReader(b)
	var req LoadStepsWithIDsReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	if req.StepIDs, err = r.getStringSlice(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeLoadStateResp encodes a LoadState response.
func EncodeLoadStateResp(st statev2.State, err error) ([]byte, error) {
	we := EncodeWireError(err)
	hint := 64
	if we.Code == WireErrNone {
		hint = 1024
		for _, ev := range st.Events {
			hint += 4 + len(ev)
		}
		for k, v := range st.Steps {
			hint += 8 + len(k) + len(v)
		}
	}
	w := newBinWriter(hint)
	w.putWireError(we)
	if we.Code == WireErrNone {
		if err := w.putState(st); err != nil {
			return nil, err
		}
	}
	return w.buf, nil
}

// DecodeLoadStateResp decodes a LoadState response.
func DecodeLoadStateResp(b []byte) (statev2.State, error) {
	r := newBinReader(b)
	we, err := r.getWireError()
	if err != nil {
		return statev2.State{}, err
	}
	if we.Code != WireErrNone {
		if err := r.checkDone(); err != nil {
			return statev2.State{}, err
		}
		return statev2.State{}, DecodeWireError(we)
	}
	st, err := r.getState()
	if err != nil {
		return statev2.State{}, err
	}
	if err := r.checkDone(); err != nil {
		return statev2.State{}, err
	}
	return st, nil
}

// LoadExecutionStateReq requests a masked composite snapshot of run state.
type LoadExecutionStateReq struct {
	Header ClientHeader
	ID     statev2.ID
	Mask   ExecutionStateMask
}

// EncodeLoadExecutionStateReq encodes LoadExecutionStateReq.
func EncodeLoadExecutionStateReq(req LoadExecutionStateReq) []byte {
	return appendLoadExecutionStateReq(nil, req)
}

func appendLoadExecutionStateReq(dst []byte, req LoadExecutionStateReq) []byte {
	w := newBinWriterInto(dst, 108)
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	w.putUint32(uint32(req.Mask))
	return w.buf
}

// DecodeLoadExecutionStateReq decodes LoadExecutionStateReq.
func DecodeLoadExecutionStateReq(b []byte) (LoadExecutionStateReq, error) {
	r := newBinReader(b)
	var req LoadExecutionStateReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	m, err := r.getUint32()
	if err != nil {
		return req, err
	}
	req.Mask = ExecutionStateMask(m)
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeLoadExecutionStateResp encodes a LoadExecutionState response.
func EncodeLoadExecutionStateResp(mask ExecutionStateMask, es ExecutionState, err error) ([]byte, error) {
	we := EncodeWireError(err)
	hint := 64
	if we.Code == WireErrNone {
		hint = 128
		if mask&MaskMetadata != 0 {
			hint += 1024
		}
		if mask&MaskEvents != 0 {
			for _, ev := range es.Events {
				hint += 4 + len(ev)
			}
		}
		if mask&MaskSteps != 0 {
			for k, v := range es.Steps {
				hint += 8 + len(k) + len(v)
			}
		}
		if mask&MaskStepInputs != 0 {
			for k, v := range es.StepInputs {
				hint += 8 + len(k) + len(v)
			}
		}
	}
	w := newBinWriter(hint)
	w.putWireError(we)
	if we.Code != WireErrNone {
		return w.buf, nil
	}
	w.putUint32(uint32(mask))
	w.putUint64(es.RunLSN)
	if mask&MaskMetadata != 0 {
		if err := w.putMetadata(es.Metadata); err != nil {
			return nil, err
		}
	}
	if mask&MaskEvents != 0 {
		w.putRawMessages(es.Events)
	}
	if mask&MaskSteps != 0 {
		w.putRawMessageMap(es.Steps)
	}
	if mask&MaskStepInputs != 0 {
		w.putRawMessageMap(es.StepInputs)
	}
	if mask&MaskStack != 0 {
		w.putStringSlice(es.Stack)
	}
	if mask&MaskPending != 0 {
		w.putStringSlice(es.Pending)
	}
	if mask&MaskDefersMeta != 0 {
		w.putDeferMetaMap(es.DefersMeta)
	}
	if mask&MaskInboxWaits != 0 {
		raw, err := json.Marshal(es.InboxWaits)
		if err != nil {
			return nil, err
		}
		w.putBytes(raw)
	}
	return w.buf, nil
}

// DecodeLoadExecutionStateResp decodes a LoadExecutionState response.
func DecodeLoadExecutionStateResp(b []byte) (ExecutionState, error) {
	r := newBinReader(b)
	we, err := r.getWireError()
	if err != nil {
		return ExecutionState{}, err
	}
	if we.Code != WireErrNone {
		if err := r.checkDone(); err != nil {
			return ExecutionState{}, err
		}
		return ExecutionState{}, DecodeWireError(we)
	}
	m, err := r.getUint32()
	if err != nil {
		return ExecutionState{}, err
	}
	mask := ExecutionStateMask(m)
	var es ExecutionState
	if es.RunLSN, err = r.getUint64(); err != nil {
		return es, err
	}
	if mask&MaskMetadata != 0 {
		if es.Metadata, err = r.getMetadata(); err != nil {
			return es, err
		}
	}
	if mask&MaskEvents != 0 {
		if es.Events, err = r.getRawMessages(); err != nil {
			return es, err
		}
	}
	if mask&MaskSteps != 0 {
		if es.Steps, err = r.getRawMessageMap(); err != nil {
			return es, err
		}
	}
	if mask&MaskStepInputs != 0 {
		if es.StepInputs, err = r.getRawMessageMap(); err != nil {
			return es, err
		}
	}
	if mask&MaskStack != 0 {
		if es.Stack, err = r.getStringSlice(); err != nil {
			return es, err
		}
	}
	if mask&MaskPending != 0 {
		if es.Pending, err = r.getStringSlice(); err != nil {
			return es, err
		}
	}
	if mask&MaskDefersMeta != 0 {
		if es.DefersMeta, err = r.getDeferMetaMap(); err != nil {
			return es, err
		}
	}
	if mask&MaskInboxWaits != 0 {
		raw, err := r.getBytesView()
		if err != nil {
			return es, err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &es.InboxWaits); err != nil {
				return es, fmt.Errorf("%w: unmarshal inbox waits: %v", ErrInvalidMessage, err)
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return es, err
	}
	return es, nil
}

// SaveStepReq carries a step output write to the run shard primary.
type SaveStepReq struct {
	Header            ClientHeader
	ID                statev2.ID
	StepID            string
	Data              []byte
	MetadataSizeDelta int64
}

// EncodeSaveStepReq encodes SaveStepReq using pure binary framing so large
// (>256 KiB) step payloads incur zero base64 or JSON re-encoding overhead.
func EncodeSaveStepReq(req SaveStepReq) []byte {
	return appendSaveStepReq(nil, req)
}

func appendSaveStepReq(dst []byte, req SaveStepReq) []byte {
	w := newBinWriterInto(dst, 120+len(req.StepID)+len(req.Data))
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	w.putString(req.StepID)
	w.putBytes(req.Data)
	w.putInt64(req.MetadataSizeDelta)
	return w.buf
}

// DecodeSaveStepReq decodes SaveStepReq.
func DecodeSaveStepReq(b []byte) (SaveStepReq, error) {
	r := newBinReader(b)
	var req SaveStepReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	if req.StepID, err = r.getString(); err != nil {
		return req, err
	}
	if req.Data, err = r.getBytes(); err != nil {
		return req, err
	}
	if r.remaining() > 0 {
		if req.MetadataSizeDelta, err = r.getInt64(); err != nil {
			return req, err
		}
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// SavePendingReq carries pending step IDs to persist on the run shard.
type SavePendingReq struct {
	Header  ClientHeader
	ID      statev2.ID
	Pending []string
}

// EncodeSavePendingReq encodes SavePendingReq.
func EncodeSavePendingReq(req SavePendingReq) []byte {
	w := newBinWriter(128)
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	w.putStringSlice(req.Pending)
	return w.buf
}

// DecodeSavePendingReq decodes SavePendingReq.
func DecodeSavePendingReq(b []byte) (SavePendingReq, error) {
	r := newBinReader(b)
	var req SavePendingReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	if req.Pending, err = r.getStringSlice(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// UpdateMetadataReq carries a MutableConfig update for a run.
type UpdateMetadataReq struct {
	Header ClientHeader
	ID     statev2.ID
	Config statev2.MutableConfig
}

// EncodeUpdateMetadataReq encodes UpdateMetadataReq.
func EncodeUpdateMetadataReq(req UpdateMetadataReq) []byte {
	w := newBinWriter(128)
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	w.putBool(!req.Config.StartedAt.IsZero())
	if !req.Config.StartedAt.IsZero() {
		w.putInt64(req.Config.StartedAt.UTC().UnixNano())
	}
	w.putInt64(int64(req.Config.RequestVersion))
	w.putBool(req.Config.ForceStepPlan)
	w.putBool(req.Config.HasAI)
	return w.buf
}

// DecodeUpdateMetadataReq decodes UpdateMetadataReq.
func DecodeUpdateMetadataReq(b []byte) (UpdateMetadataReq, error) {
	r := newBinReader(b)
	var req UpdateMetadataReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	hasStart, err := r.getBool()
	if err != nil {
		return req, err
	}
	if hasStart {
		ns, err := r.getInt64()
		if err != nil {
			return req, err
		}
		req.Config.StartedAt = time.Unix(0, ns).UTC()
	}
	rv, err := r.getInt64()
	if err != nil {
		return req, err
	}
	req.Config.RequestVersion = int(rv)
	if req.Config.ForceStepPlan, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Config.HasAI, err = r.getBool(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// IncrementMetadataSizeReq increments a run's cumulative metadata size counter.
type IncrementMetadataSizeReq struct {
	Header ClientHeader
	ID     statev2.ID
	Delta  int
}

// EncodeIncrementMetadataSizeReq encodes IncrementMetadataSizeReq.
func EncodeIncrementMetadataSizeReq(req IncrementMetadataSizeReq) []byte {
	w := newBinWriter(112)
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	w.putInt64(int64(req.Delta))
	return w.buf
}

// DecodeIncrementMetadataSizeReq decodes IncrementMetadataSizeReq.
func DecodeIncrementMetadataSizeReq(b []byte) (IncrementMetadataSizeReq, error) {
	r := newBinReader(b)
	var req IncrementMetadataSizeReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	d, err := r.getInt64()
	if err != nil {
		return req, err
	}
	req.Delta = int(d)
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// UpdateStackReq carries a step stack replacement for MsgUpdateStack.
type UpdateStackReq struct {
	Header ClientHeader
	ID     statev2.ID
	Stack  []string
}

// EncodeUpdateStackReq encodes UpdateStackReq.
func EncodeUpdateStackReq(req UpdateStackReq) []byte {
	w := newBinWriter(128)
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	w.putStringSlice(req.Stack)
	return w.buf
}

// DecodeUpdateStackReq decodes UpdateStackReq.
func DecodeUpdateStackReq(b []byte) (UpdateStackReq, error) {
	r := newBinReader(b)
	var req UpdateStackReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	if req.Stack, err = r.getStringSlice(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// DeleteRunReq deletes a run from the owning run shard with optional DeleteOpts.
type DeleteRunReq struct {
	Header      ClientHeader
	ID          statev2.ID
	IsMigration bool
}

// EncodeDeleteRunReq encodes DeleteRunReq.
func EncodeDeleteRunReq(req DeleteRunReq) []byte {
	return appendDeleteRunReq(nil, req)
}

func appendDeleteRunReq(dst []byte, req DeleteRunReq) []byte {
	w := newBinWriterInto(dst, 104)
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	w.putBool(req.IsMigration)
	return w.buf
}

// DecodeDeleteRunReq decodes DeleteRunReq.
func DecodeDeleteRunReq(b []byte) (DeleteRunReq, error) {
	r := newBinReader(b)
	var req DeleteRunReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	if req.IsMigration, err = r.getBool(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// MigrateRunReq transfers a complete MigrateState snapshot onto a run shard.
type MigrateRunReq struct {
	Header ClientHeader
	State  statev2.MigrateState
}

// EncodeMigrateRunReq encodes MigrateRunReq.
func EncodeMigrateRunReq(req MigrateRunReq) ([]byte, error) {
	w := newBinWriter(256)
	w.putClientHeader(req.Header)
	if err := w.putMetadata(req.State.Metadata); err != nil {
		return nil, err
	}
	w.putRawMessages(req.State.Events)
	w.putRawMessageMap(req.State.Steps)
	w.putRawMessageMap(req.State.StepInputs)
	w.putStringSlice(req.State.Stack)
	w.putStringSlice(req.State.PendingSteps)
	w.putDeferMap(req.State.Defers)
	inboxRaw, err := json.Marshal(req.State.InboxWaits)
	if err != nil {
		return nil, err
	}
	w.putBytes(inboxRaw)
	return w.buf, nil
}

// DecodeMigrateRunReq decodes MigrateRunReq.
func DecodeMigrateRunReq(b []byte) (MigrateRunReq, error) {
	r := newBinReader(b)
	var req MigrateRunReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.State.Metadata, err = r.getMetadata(); err != nil {
		return req, err
	}
	if req.State.Events, err = r.getRawMessages(); err != nil {
		return req, err
	}
	if req.State.Steps, err = r.getRawMessageMap(); err != nil {
		return req, err
	}
	if req.State.StepInputs, err = r.getRawMessageMap(); err != nil {
		return req, err
	}
	if req.State.Stack, err = r.getStringSlice(); err != nil {
		return req, err
	}
	if req.State.PendingSteps, err = r.getStringSlice(); err != nil {
		return req, err
	}
	if req.State.Defers, err = r.getDeferMap(); err != nil {
		return req, err
	}
	inboxRaw, err := r.getBytes()
	if err != nil {
		return req, err
	}
	if len(inboxRaw) > 0 {
		if err := json.Unmarshal(inboxRaw, &req.State.InboxWaits); err != nil {
			return req, fmt.Errorf("%w: unmarshal migrate inbox waits: %v", ErrInvalidMessage, err)
		}
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// ConsumePauseReq carries a ConsumePause RPC to the owning run shard.
type ConsumePauseReq struct {
	Header  ClientHeader
	ID      statev2.ID
	DataKey string
	Data    []byte
}

// EncodeConsumePauseReq encodes ConsumePauseReq.
func EncodeConsumePauseReq(req ConsumePauseReq) []byte {
	w := newBinWriter(112 + len(req.DataKey) + len(req.Data))
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	w.putString(req.DataKey)
	w.putBytes(req.Data)
	return w.buf
}

// DecodeConsumePauseReq decodes ConsumePauseReq.
func DecodeConsumePauseReq(b []byte) (ConsumePauseReq, error) {
	r := newBinReader(b)
	var req ConsumePauseReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	if req.DataKey, err = r.getString(); err != nil {
		return req, err
	}
	if req.Data, err = r.getBytes(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeConsumePauseResp encodes a ConsumePauseResult response.
func EncodeConsumePauseResp(res state.ConsumePauseResult, err error) []byte {
	w := newBinWriter(36)
	w.putWireError(EncodeWireError(err))
	w.putBool(res.DidConsume)
	w.putBool(res.HasPendingSteps)
	return w.buf
}

// DecodeConsumePauseResp decodes a ConsumePauseResult response.
func DecodeConsumePauseResp(b []byte) (state.ConsumePauseResult, error) {
	r := newBinReader(b)
	we, err := r.getWireError()
	if err != nil {
		return state.ConsumePauseResult{}, err
	}
	var res state.ConsumePauseResult
	if res.DidConsume, err = r.getBool(); err != nil {
		return res, err
	}
	if res.HasPendingSteps, err = r.getBool(); err != nil {
		return res, err
	}
	if err := r.checkDone(); err != nil {
		return res, err
	}
	return res, DecodeWireError(we)
}

// DeferSubOp identifies the specific defer operation multiplexed on MsgDeferOp.
type DeferSubOp uint8

const (
	DeferOpSave         DeferSubOp = 1
	DeferOpSetStatus    DeferSubOp = 2
	DeferOpSaveRejected DeferSubOp = 3
	DeferOpLoad         DeferSubOp = 4
	DeferOpLoadMeta     DeferSubOp = 5
)

// DeferOpReq carries any statev2.RunService defer operation.
type DeferOpReq struct {
	Header   ClientHeader
	SubOp    DeferSubOp
	ID       statev2.ID
	Defer    statev2.Defer
	FnSlug   string
	HashedID string
	Status   enums.DeferStatus
}

// DeferOpResp carries the response for any DeferSubOp.
type DeferOpResp struct {
	Err        WireError
	SubOp      DeferSubOp
	Defers     map[string]statev2.Defer
	DefersMeta map[string]statev2.DeferMeta
}

// EncodeDeferOpReq encodes DeferOpReq.
func EncodeDeferOpReq(req DeferOpReq) []byte {
	w := newBinWriter(128)
	w.putClientHeader(req.Header)
	w.putUint8(uint8(req.SubOp))
	w.putStateID(req.ID)
	switch req.SubOp {
	case DeferOpSave:
		w.putDefer(req.Defer)
	case DeferOpSetStatus:
		w.putString(req.HashedID)
		w.putInt32(int32(req.Status))
	case DeferOpSaveRejected:
		w.putString(req.FnSlug)
		w.putString(req.HashedID)
	}
	return w.buf
}

// DecodeDeferOpReq decodes DeferOpReq.
func DecodeDeferOpReq(b []byte) (DeferOpReq, error) {
	r := newBinReader(b)
	var req DeferOpReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	op, err := r.getUint8()
	if err != nil {
		return req, err
	}
	req.SubOp = DeferSubOp(op)
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	switch req.SubOp {
	case DeferOpSave:
		if req.Defer, err = r.getDefer(); err != nil {
			return req, err
		}
	case DeferOpSetStatus:
		if req.HashedID, err = r.getString(); err != nil {
			return req, err
		}
		st, err := r.getInt32()
		if err != nil {
			return req, err
		}
		req.Status = enums.DeferStatus(st)
	case DeferOpSaveRejected:
		if req.FnSlug, err = r.getString(); err != nil {
			return req, err
		}
		if req.HashedID, err = r.getString(); err != nil {
			return req, err
		}
	case DeferOpLoad, DeferOpLoadMeta:
	default:
		return req, fmt.Errorf("%w: unknown defer sub-op %d", ErrInvalidMessage, op)
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeDeferOpResp encodes DeferOpResp.
func EncodeDeferOpResp(resp DeferOpResp) []byte {
	w := newBinWriter(128)
	w.putWireError(resp.Err)
	w.putUint8(uint8(resp.SubOp))
	if resp.Err.Code == WireErrNone {
		switch resp.SubOp {
		case DeferOpLoad:
			w.putDeferMap(resp.Defers)
		case DeferOpLoadMeta:
			w.putDeferMetaMap(resp.DefersMeta)
		}
	}
	return w.buf
}

// DecodeDeferOpResp decodes DeferOpResp.
func DecodeDeferOpResp(b []byte) (DeferOpResp, error) {
	r := newBinReader(b)
	var resp DeferOpResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	op, err := r.getUint8()
	if err != nil {
		return resp, err
	}
	resp.SubOp = DeferSubOp(op)
	if resp.Err.Code == WireErrNone {
		switch resp.SubOp {
		case DeferOpLoad:
			if resp.Defers, err = r.getDeferMap(); err != nil {
				return resp, err
			}
		case DeferOpLoadMeta:
			if resp.DefersMeta, err = r.getDeferMetaMap(); err != nil {
				return resp, err
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// InboxSubOp identifies the specific inbox operation multiplexed on MsgInboxOp.
type InboxSubOp uint8

const (
	InboxOpSaveMessage InboxSubOp = 1
	InboxOpRecordWait  InboxSubOp = 2
	InboxOpTimeoutWait InboxSubOp = 3
	InboxOpClose       InboxSubOp = 4
	InboxOpDeleteWait  InboxSubOp = 5
	InboxOpLoadWaits   InboxSubOp = 6
)

// InboxOpReq carries any statev2.RunService inbox operation.
type InboxOpReq struct {
	Header  ClientHeader
	SubOp   InboxSubOp
	ID      statev2.ID
	Message statev2.InboxMessage
	Wait    statev2.InboxWait
	Closing statev2.InboxClose
	Inbox   string
	WaitID  string
	Data    []byte
}

// InboxOpResp carries the response for any InboxSubOp.
type InboxOpResp struct {
	Err        WireError
	SubOp      InboxSubOp
	Wake       *statev2.InboxWake
	HasPending bool
	WaitSet    statev2.InboxWaitSet
}

// EncodeInboxOpReq encodes InboxOpReq.
func EncodeInboxOpReq(req InboxOpReq) ([]byte, error) {
	w := newBinWriter(128)
	w.putClientHeader(req.Header)
	w.putUint8(uint8(req.SubOp))
	w.putStateID(req.ID)
	switch req.SubOp {
	case InboxOpSaveMessage:
		w.putString(req.Message.StepID)
		w.putString(req.Message.Inbox)
		w.putBytes(req.Message.Value)
		w.putInt64(int64(req.Message.MaxSteps))
		w.putInt64(int64(req.Message.MaxStateSize))
	case InboxOpRecordWait:
		raw, err := json.Marshal(req.Wait)
		if err != nil {
			return nil, err
		}
		w.putBytes(raw)
	case InboxOpTimeoutWait:
		w.putString(req.Inbox)
		w.putString(req.WaitID)
		w.putBytes(req.Data)
	case InboxOpClose:
		w.putString(req.Closing.StepID)
		w.putString(req.Closing.Inbox)
	case InboxOpDeleteWait:
		w.putString(req.Inbox)
		w.putString(req.WaitID)
	case InboxOpLoadWaits:
	default:
		return nil, fmt.Errorf("%w: unknown inbox sub-op %d", ErrInvalidMessage, req.SubOp)
	}
	return w.buf, nil
}

// DecodeInboxOpReq decodes InboxOpReq.
func DecodeInboxOpReq(b []byte) (InboxOpReq, error) {
	r := newBinReader(b)
	var req InboxOpReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	op, err := r.getUint8()
	if err != nil {
		return req, err
	}
	req.SubOp = InboxSubOp(op)
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	switch req.SubOp {
	case InboxOpSaveMessage:
		if req.Message.StepID, err = r.getString(); err != nil {
			return req, err
		}
		if req.Message.Inbox, err = r.getString(); err != nil {
			return req, err
		}
		if req.Message.Value, err = r.getBytes(); err != nil {
			return req, err
		}
		ms, err := r.getInt64()
		if err != nil {
			return req, err
		}
		req.Message.MaxSteps = int(ms)
		mss, err := r.getInt64()
		if err != nil {
			return req, err
		}
		req.Message.MaxStateSize = int(mss)
	case InboxOpRecordWait:
		raw, err := r.getBytes()
		if err != nil {
			return req, err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &req.Wait); err != nil {
				return req, fmt.Errorf("%w: unmarshal inbox wait: %v", ErrInvalidMessage, err)
			}
		}
	case InboxOpTimeoutWait:
		if req.Inbox, err = r.getString(); err != nil {
			return req, err
		}
		if req.WaitID, err = r.getString(); err != nil {
			return req, err
		}
		if req.Data, err = r.getBytes(); err != nil {
			return req, err
		}
	case InboxOpClose:
		if req.Closing.StepID, err = r.getString(); err != nil {
			return req, err
		}
		if req.Closing.Inbox, err = r.getString(); err != nil {
			return req, err
		}
	case InboxOpDeleteWait:
		if req.Inbox, err = r.getString(); err != nil {
			return req, err
		}
		if req.WaitID, err = r.getString(); err != nil {
			return req, err
		}
	case InboxOpLoadWaits:
	default:
		return req, fmt.Errorf("%w: unknown inbox sub-op %d", ErrInvalidMessage, op)
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeInboxOpResp encodes InboxOpResp.
func EncodeInboxOpResp(resp InboxOpResp) ([]byte, error) {
	w := newBinWriter(128)
	w.putWireError(resp.Err)
	w.putUint8(uint8(resp.SubOp))
	if resp.Err.Code == WireErrNone {
		switch resp.SubOp {
		case InboxOpSaveMessage, InboxOpRecordWait, InboxOpTimeoutWait:
			w.putBool(resp.Wake != nil)
			if resp.Wake != nil {
				raw, err := json.Marshal(resp.Wake)
				if err != nil {
					return nil, err
				}
				w.putBytes(raw)
			}
		case InboxOpClose:
			w.putBool(resp.Wake != nil)
			if resp.Wake != nil {
				raw, err := json.Marshal(resp.Wake)
				if err != nil {
					return nil, err
				}
				w.putBytes(raw)
			}
			w.putBool(resp.HasPending)
		case InboxOpLoadWaits:
			raw, err := json.Marshal(resp.WaitSet)
			if err != nil {
				return nil, err
			}
			w.putBytes(raw)
		}
	}
	return w.buf, nil
}

// DecodeInboxOpResp decodes InboxOpResp.
func DecodeInboxOpResp(b []byte) (InboxOpResp, error) {
	r := newBinReader(b)
	var resp InboxOpResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	op, err := r.getUint8()
	if err != nil {
		return resp, err
	}
	resp.SubOp = InboxSubOp(op)
	if resp.Err.Code == WireErrNone {
		switch resp.SubOp {
		case InboxOpSaveMessage, InboxOpRecordWait, InboxOpTimeoutWait, InboxOpClose:
			hasWake, err := r.getBool()
			if err != nil {
				return resp, err
			}
			if hasWake {
				raw, err := r.getBytes()
				if err != nil {
					return resp, err
				}
				var wake statev2.InboxWake
				if err := json.Unmarshal(raw, &wake); err != nil {
					return resp, fmt.Errorf("%w: unmarshal inbox wake: %v", ErrInvalidMessage, err)
				}
				resp.Wake = &wake
			}
			if resp.SubOp == InboxOpClose {
				if resp.HasPending, err = r.getBool(); err != nil {
					return resp, err
				}
			}
		case InboxOpLoadWaits:
			raw, err := r.getBytes()
			if err != nil {
				return resp, err
			}
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &resp.WaitSet); err != nil {
					return resp, fmt.Errorf("%w: unmarshal inbox wait set: %v", ErrInvalidMessage, err)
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

// FinalizationClaimReq requests acquiring or releasing a run's finalization
// claim. HandleID carries the durable WAL-replicated fencing token returned by
// FinalizationClaimAcquire.
type FinalizationClaimReq struct {
	Header   ClientHeader
	SubOp    FinalizationClaimSubOp
	Metadata statev2.Metadata
	HandleID uint64
	// TTLMS stays in the encoding so that requests from older clients decode.
	TTLMS int64
}

// FinalizationClaimResp returns whether the claim was acquired (with the
// durable fencing token in HandleID) and any structured error.
type FinalizationClaimResp struct {
	Err      WireError
	Claimed  bool
	HandleID uint64
}

// EncodeFinalizationClaimReq encodes FinalizationClaimReq.
func EncodeFinalizationClaimReq(req FinalizationClaimReq) ([]byte, error) {
	w := newBinWriter(136)
	w.putClientHeader(req.Header)
	w.putUint8(uint8(req.SubOp))
	if err := w.putMetadata(req.Metadata); err != nil {
		return nil, err
	}
	w.putUint64(req.HandleID)
	w.putInt64(req.TTLMS)
	return w.buf, nil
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
	if req.Metadata, err = r.getMetadata(); err != nil {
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
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeFinalizationClaimResp encodes FinalizationClaimResp.
func EncodeFinalizationClaimResp(resp FinalizationClaimResp) []byte {
	w := newBinWriter(40)
	w.putWireError(resp.Err)
	w.putBool(resp.Claimed)
	w.putUint64(resp.HandleID)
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
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// IdemClaimReq claims an idempotency key on an authoritative IdemShard.
type IdemClaimReq struct {
	Header    ClientHeader
	AccountID string
	IdemKey   string
	RunID     ulid.ULID
	TTLMS     int64
}

// IdemClaimResp returns the claim outcome and associated RunID.
type IdemClaimResp struct {
	Err    WireError
	RunID  ulid.ULID
	Status IdemClaimStatus
}

// EncodeIdemClaimReq encodes IdemClaimReq.
func EncodeIdemClaimReq(req IdemClaimReq) []byte {
	w := newBinWriter(64 + len(req.AccountID) + len(req.IdemKey))
	w.putClientHeader(req.Header)
	w.putString(req.AccountID)
	w.putString(req.IdemKey)
	w.putULID(req.RunID)
	w.putInt64(req.TTLMS)
	return w.buf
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
	if req.TTLMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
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

// IdemLookupReq looks up an idempotency key on an IdemShard (or fallback RunShard).
type IdemLookupReq struct {
	Header    ClientHeader
	ID        statev2.ID
	AccountID string
	IdemKey   string
}

// EncodeIdemLookupReq encodes IdemLookupReq.
func EncodeIdemLookupReq(req IdemLookupReq) []byte {
	w := newBinWriter(128 + len(req.AccountID) + len(req.IdemKey))
	w.putClientHeader(req.Header)
	w.putStateID(req.ID)
	w.putString(req.AccountID)
	w.putString(req.IdemKey)
	return w.buf
}

// DecodeIdemLookupReq decodes IdemLookupReq.
func DecodeIdemLookupReq(b []byte) (IdemLookupReq, error) {
	r := newBinReader(b)
	var req IdemLookupReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.ID, err = r.getStateID(); err != nil {
		return req, err
	}
	if req.AccountID, err = r.getString(); err != nil {
		return req, err
	}
	if req.IdemKey, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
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
type GetTableReq struct {
	KnownVersion uint64
}

// GetTableResp carries the routing table and current coordinator leader address.
type GetTableResp struct {
	Err        WireError
	Table      *Table
	LeaderAddr string
}

// EncodeGetTableReq encodes GetTableReq.
func EncodeGetTableReq(req GetTableReq) []byte {
	w := newBinWriter(8)
	w.putUint64(req.KnownVersion)
	return w.buf
}

// DecodeGetTableReq decodes GetTableReq.
func DecodeGetTableReq(b []byte) (GetTableReq, error) {
	r := newBinReader(b)
	var req GetTableReq
	var err error
	if req.KnownVersion, err = r.getUint64(); err != nil {
		return req, err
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
