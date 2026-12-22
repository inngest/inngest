package cluster

import (
	"context"
	"errors"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblecompaction"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const (
	shardKindIdxRun   = 0
	shardKindIdxIdem  = 1
	shardKindIdxKV    = 2
	shardKindIdxQueue = 3
	shardKindCount    = 4

	dirRead  = 0
	dirWrite = 1

	resOK      = 0
	resErr     = 1
	resAborted = 2

	catchupKindDelta = 0
	catchupKindFull  = 1

	catchupStageStart    = 0
	catchupStageComplete = 1

	maxWALFsyncFlushRecords = 4096
)

const (
	kvCommitWakeUnchanged = iota
	kvCommitWakePartial
	kvCommitWakeCommitted
	kvCommitWakeCount
)

var (
	kvCommitWakeNames = [kvCommitWakeCount]string{"unchanged", "partial", "committed"}
	shardKindNames    = [shardKindCount]string{"run", "idem", "kv", "queue"}
	dirNames          = [2]string{"read", "write"}
	resultOKNames     = [2]string{"ok", "err"}
	catchupKindNames  = [2]string{"delta", "full"}
	catchupStageNames = [2]string{"start", "complete"}
	catchupResNames   = [3]string{"ok", "err", "aborted"}
)

func shardKindIndex(k ShardKind) int {
	switch k {
	case ShardKindIdem:
		return shardKindIdxIdem
	case ShardKindKV:
		return shardKindIdxKV
	case ShardKindQueue:
		return shardKindIdxQueue
	default:
		return shardKindIdxRun
	}
}

type rpcOp uint8

const (
	opCreateRun rpcOp = iota
	opLoadMetadata
	opLoadEvents
	opLoadSteps
	opLoadStepInputs
	opLoadStepsWithIDs
	opLoadStack
	opLoadPending
	opLoadState
	opLoadExecutionState
	opExists
	opSaveStep
	opSavePending
	opUpdateMetadata
	opUpdateStack
	opDeleteRun
	opMigrateRun
	opDeferOp
	opInboxOp
	opFinalizationClaim
	opIncrementMetadataSize
	opIdemClaim
	opIdemLookup
	opKVGet
	opKVSet
	opKVDelete
	opKVExtend
	opKVListPush
	opKVListPeek
	opKVListRemove
	opKVListClear
	opKVListStat
	opKVRange
	opQueueEnqueue
	opQueueClaimBatch
	opQueueClaimWork
	opQueueConfirmLease
	opQueueExtendLease
	opQueueAckLease
	opQueueRequeue
	opQueueUnclaimAndPark
	opQueueCommitLease
	opQueueCancelItem
	opQueueCancelPointer
	opQueueCancelGroup
	opQueueBulkCancel
	opQueueParkBucket
	opQueueWakeGroup
	opQueueScavenge
	opQueueItemsByGroup
	opQueueStats
	opQueueGroupSketches
	opQueueTelemetrySnapshot
	opQueueClientDeathStats
	opQueueInspectBucket
	opQueueInspectItem
	opQueueSetScopePriority
	opQueuePauseScope
	opQueueUnpauseScope
	opQueueIsScopePaused
	opQueueGetItem
	opQueuePeekPointer
	opQueueScopeStats
	opQueueListPointers
	opQueueReadyPointers
	opQueueMutateItemByID
	opQueueGetSingleton
	opQueueReleaseSingleton
	opQueueInspectRun
	opQueueConfirmLeaseBatch
	opQueueAckLeaseBatch
	opQueueClaimWorkNode
	opQueueEnqueueBatch
	opUnknown
	opCount
)

var opNames = [opCount]string{
	opCreateRun:              "create_run",
	opLoadMetadata:           "load_metadata",
	opLoadEvents:             "load_events",
	opLoadSteps:              "load_steps",
	opLoadStepInputs:         "load_step_inputs",
	opLoadStepsWithIDs:       "load_steps_with_ids",
	opLoadStack:              "load_stack",
	opLoadPending:            "load_pending",
	opLoadState:              "load_state",
	opLoadExecutionState:     "load_execution_state",
	opExists:                 "exists",
	opSaveStep:               "save_step",
	opSavePending:            "save_pending",
	opUpdateMetadata:         "update_metadata",
	opUpdateStack:            "update_stack",
	opDeleteRun:              "delete_run",
	opMigrateRun:             "migrate_run",
	opDeferOp:                "defer_op",
	opInboxOp:                "inbox_op",
	opFinalizationClaim:      "finalization_claim",
	opIncrementMetadataSize:  "increment_metadata_size",
	opIdemClaim:              "idem_claim",
	opIdemLookup:             "idem_lookup",
	opKVGet:                  "kv_get",
	opKVSet:                  "kv_set",
	opKVDelete:               "kv_delete",
	opKVExtend:               "kv_extend",
	opKVListPush:             "kv_list_push",
	opKVListPeek:             "kv_list_peek",
	opKVListRemove:           "kv_list_remove",
	opKVListClear:            "kv_list_clear",
	opKVListStat:             "kv_list_stat",
	opKVRange:                "kv_range",
	opQueueEnqueue:           "queue_enqueue",
	opQueueClaimBatch:        "queue_claim_batch",
	opQueueClaimWork:         "queue_claim_work",
	opQueueConfirmLease:      "queue_confirm_lease",
	opQueueExtendLease:       "queue_extend_lease",
	opQueueAckLease:          "queue_ack_lease",
	opQueueRequeue:           "queue_requeue",
	opQueueUnclaimAndPark:    "queue_unclaim_and_park",
	opQueueCommitLease:       "queue_commit_lease",
	opQueueCancelItem:        "queue_cancel_item",
	opQueueCancelPointer:     "queue_cancel_pointer",
	opQueueCancelGroup:       "queue_cancel_group",
	opQueueBulkCancel:        "queue_bulk_cancel",
	opQueueParkBucket:        "queue_park_bucket",
	opQueueWakeGroup:         "queue_wake_group",
	opQueueScavenge:          "queue_scavenge",
	opQueueItemsByGroup:      "queue_items_by_group",
	opQueueStats:             "queue_stats",
	opQueueGroupSketches:     "queue_group_sketches",
	opQueueTelemetrySnapshot: "queue_telemetry_snapshot",
	opQueueClientDeathStats:  "queue_client_death_stats",
	opQueueInspectBucket:     "queue_inspect_bucket",
	opQueueInspectItem:       "queue_inspect_item",
	opQueueSetScopePriority:  "queue_set_scope_priority",
	opQueuePauseScope:        "queue_pause_scope",
	opQueueUnpauseScope:      "queue_unpause_scope",
	opQueueIsScopePaused:     "queue_is_scope_paused",
	opQueueGetItem:           "queue_get_item",
	opQueuePeekPointer:       "queue_peek_pointer",
	opQueueScopeStats:        "queue_scope_stats",
	opQueueListPointers:      "queue_list_pointers",
	opQueueReadyPointers:     "queue_ready_pointers",
	opQueueMutateItemByID:    "queue_mutate_item_by_id",
	opQueueGetSingleton:      "queue_get_singleton",
	opQueueReleaseSingleton:  "queue_release_singleton",
	opQueueInspectRun:        "queue_inspect_run",
	opQueueConfirmLeaseBatch: "queue_confirm_lease_batch",
	opQueueAckLeaseBatch:     "queue_ack_lease_batch",
	opQueueClaimWorkNode:     "queue_claim_work_node",
	opQueueEnqueueBatch:      "queue_enqueue_batch",
	opUnknown:                "unknown",
}

var opShardKindIdx = [opCount]int{
	opCreateRun:              shardKindIdxRun,
	opLoadMetadata:           shardKindIdxRun,
	opLoadEvents:             shardKindIdxRun,
	opLoadSteps:              shardKindIdxRun,
	opLoadStepInputs:         shardKindIdxRun,
	opLoadStepsWithIDs:       shardKindIdxRun,
	opLoadStack:              shardKindIdxRun,
	opLoadPending:            shardKindIdxRun,
	opLoadState:              shardKindIdxRun,
	opLoadExecutionState:     shardKindIdxRun,
	opExists:                 shardKindIdxRun,
	opSaveStep:               shardKindIdxRun,
	opSavePending:            shardKindIdxRun,
	opUpdateMetadata:         shardKindIdxRun,
	opUpdateStack:            shardKindIdxRun,
	opDeleteRun:              shardKindIdxRun,
	opMigrateRun:             shardKindIdxRun,
	opDeferOp:                shardKindIdxRun,
	opInboxOp:                shardKindIdxRun,
	opFinalizationClaim:      shardKindIdxRun,
	opIncrementMetadataSize:  shardKindIdxRun,
	opIdemClaim:              shardKindIdxIdem,
	opIdemLookup:             shardKindIdxIdem,
	opKVGet:                  shardKindIdxKV,
	opKVSet:                  shardKindIdxKV,
	opKVDelete:               shardKindIdxKV,
	opKVExtend:               shardKindIdxKV,
	opKVListPush:             shardKindIdxKV,
	opKVListPeek:             shardKindIdxKV,
	opKVListRemove:           shardKindIdxKV,
	opKVListClear:            shardKindIdxKV,
	opKVListStat:             shardKindIdxKV,
	opKVRange:                shardKindIdxKV,
	opQueueEnqueue:           shardKindIdxQueue,
	opQueueClaimBatch:        shardKindIdxQueue,
	opQueueClaimWork:         shardKindIdxQueue,
	opQueueConfirmLease:      shardKindIdxQueue,
	opQueueExtendLease:       shardKindIdxQueue,
	opQueueAckLease:          shardKindIdxQueue,
	opQueueRequeue:           shardKindIdxQueue,
	opQueueUnclaimAndPark:    shardKindIdxQueue,
	opQueueCommitLease:       shardKindIdxQueue,
	opQueueCancelItem:        shardKindIdxQueue,
	opQueueCancelPointer:     shardKindIdxQueue,
	opQueueCancelGroup:       shardKindIdxQueue,
	opQueueBulkCancel:        shardKindIdxQueue,
	opQueueParkBucket:        shardKindIdxQueue,
	opQueueWakeGroup:         shardKindIdxQueue,
	opQueueScavenge:          shardKindIdxQueue,
	opQueueItemsByGroup:      shardKindIdxQueue,
	opQueueStats:             shardKindIdxQueue,
	opQueueGroupSketches:     shardKindIdxQueue,
	opQueueTelemetrySnapshot: shardKindIdxQueue,
	opQueueClientDeathStats:  shardKindIdxQueue,
	opQueueInspectBucket:     shardKindIdxQueue,
	opQueueInspectItem:       shardKindIdxQueue,
	opQueueSetScopePriority:  shardKindIdxQueue,
	opQueuePauseScope:        shardKindIdxQueue,
	opQueueUnpauseScope:      shardKindIdxQueue,
	opQueueIsScopePaused:     shardKindIdxQueue,
	opQueueGetItem:           shardKindIdxQueue,
	opQueuePeekPointer:       shardKindIdxQueue,
	opQueueScopeStats:        shardKindIdxQueue,
	opQueueListPointers:      shardKindIdxQueue,
	opQueueReadyPointers:     shardKindIdxQueue,
	opQueueMutateItemByID:    shardKindIdxQueue,
	opQueueGetSingleton:      shardKindIdxQueue,
	opQueueReleaseSingleton:  shardKindIdxQueue,
	opQueueInspectRun:        shardKindIdxQueue,
	opQueueConfirmLeaseBatch: shardKindIdxQueue,
	opQueueAckLeaseBatch:     shardKindIdxQueue,
	opQueueClaimWorkNode:     shardKindIdxQueue,
	opQueueEnqueueBatch:      shardKindIdxQueue,
	opUnknown:                shardKindIdxRun,
}

var opIsWrite = [opCount]bool{
	opCreateRun:              true,
	opSaveStep:               true,
	opSavePending:            true,
	opUpdateMetadata:         true,
	opUpdateStack:            true,
	opDeleteRun:              true,
	opMigrateRun:             true,
	opDeferOp:                true,
	opInboxOp:                true,
	opFinalizationClaim:      true,
	opIncrementMetadataSize:  true,
	opIdemClaim:              true,
	opKVSet:                  true,
	opKVDelete:               true,
	opKVExtend:               true,
	opKVListPush:             true,
	opKVListRemove:           true,
	opKVListClear:            true,
	opQueueEnqueue:           true,
	opQueueClaimBatch:        true,
	opQueueClaimWork:         true,
	opQueueConfirmLease:      true,
	opQueueExtendLease:       true,
	opQueueAckLease:          true,
	opQueueRequeue:           true,
	opQueueUnclaimAndPark:    true,
	opQueueCommitLease:       true,
	opQueueCancelItem:        true,
	opQueueCancelPointer:     true,
	opQueueCancelGroup:       true,
	opQueueBulkCancel:        true,
	opQueueParkBucket:        true,
	opQueueWakeGroup:         true,
	opQueueScavenge:          true,
	opQueueSetScopePriority:  true,
	opQueuePauseScope:        true,
	opQueueUnpauseScope:      true,
	opQueueMutateItemByID:    true,
	opQueueReleaseSingleton:  true,
	opQueueConfirmLeaseBatch: true,
	opQueueAckLeaseBatch:     true,
	opQueueClaimWorkNode:     true,
	opQueueEnqueueBatch:      true,
}

func rpcOpForMsgID(msgID uint8) rpcOp {
	switch msgID {
	case MsgCreateRun:
		return opCreateRun
	case MsgLoadMetadata:
		return opLoadMetadata
	case MsgLoadEvents:
		return opLoadEvents
	case MsgLoadSteps:
		return opLoadSteps
	case MsgLoadStepInputs:
		return opLoadStepInputs
	case MsgLoadStepsWithIDs:
		return opLoadStepsWithIDs
	case MsgLoadStack:
		return opLoadStack
	case MsgLoadPending:
		return opLoadPending
	case MsgLoadState:
		return opLoadState
	case MsgLoadExecutionState:
		return opLoadExecutionState
	case MsgExists:
		return opExists
	case MsgSaveStep:
		return opSaveStep
	case MsgSavePending:
		return opSavePending
	case MsgUpdateMetadata:
		return opUpdateMetadata
	case MsgUpdateStack:
		return opUpdateStack
	case MsgDeleteRun:
		return opDeleteRun
	case MsgMigrateRun:
		return opMigrateRun
	case MsgDeferOp:
		return opDeferOp
	case MsgInboxOp:
		return opInboxOp
	case MsgFinalizationClaim:
		return opFinalizationClaim
	case MsgIncrementMetadataSize:
		return opIncrementMetadataSize
	case MsgIdemClaim:
		return opIdemClaim
	case MsgIdemLookup:
		return opIdemLookup
	case MsgKVGet:
		return opKVGet
	case MsgKVSet:
		return opKVSet
	case MsgKVDelete:
		return opKVDelete
	case MsgKVExtend:
		return opKVExtend
	case MsgKVListPush:
		return opKVListPush
	case MsgKVListPeek:
		return opKVListPeek
	case MsgKVListRemove:
		return opKVListRemove
	case MsgKVListClear:
		return opKVListClear
	case MsgKVListStat:
		return opKVListStat
	case MsgKVRange:
		return opKVRange
	case MsgQueueEnqueue:
		return opQueueEnqueue
	case MsgQueueClaimBatch:
		return opQueueClaimBatch
	case MsgQueueClaimWork:
		return opQueueClaimWork
	case MsgQueueConfirmLease:
		return opQueueConfirmLease
	case MsgQueueExtendLease:
		return opQueueExtendLease
	case MsgQueueAckLease:
		return opQueueAckLease
	case MsgQueueRequeue:
		return opQueueRequeue
	case MsgQueueUnclaimAndPark:
		return opQueueUnclaimAndPark
	case MsgQueueCommitLease:
		return opQueueCommitLease
	case MsgQueueCancelItem:
		return opQueueCancelItem
	case MsgQueueCancelPointer:
		return opQueueCancelPointer
	case MsgQueueCancelGroup:
		return opQueueCancelGroup
	case MsgQueueBulkCancel:
		return opQueueBulkCancel
	case MsgQueueParkBucket:
		return opQueueParkBucket
	case MsgQueueWakeGroup:
		return opQueueWakeGroup
	case MsgQueueScavenge:
		return opQueueScavenge
	case MsgQueueItemsByGroup:
		return opQueueItemsByGroup
	case MsgQueueStats:
		return opQueueStats
	case MsgQueueGroupSketches:
		return opQueueGroupSketches
	case MsgQueueTelemetrySnapshot:
		return opQueueTelemetrySnapshot
	case MsgQueueClientDeathStats:
		return opQueueClientDeathStats
	case MsgQueueInspectBucket:
		return opQueueInspectBucket
	case MsgQueueInspectItem:
		return opQueueInspectItem
	case MsgQueueSetScopePriority:
		return opQueueSetScopePriority
	case MsgQueuePauseScope:
		return opQueuePauseScope
	case MsgQueueUnpauseScope:
		return opQueueUnpauseScope
	case MsgQueueIsScopePaused:
		return opQueueIsScopePaused
	case MsgQueueGetItem:
		return opQueueGetItem
	case MsgQueuePeekPointer:
		return opQueuePeekPointer
	case MsgQueueScopeStats:
		return opQueueScopeStats
	case MsgQueueListPointers:
		return opQueueListPointers
	case MsgQueueReadyPointers:
		return opQueueReadyPointers
	case MsgQueueMutateItemByID:
		return opQueueMutateItemByID
	case MsgQueueGetSingleton:
		return opQueueGetSingleton
	case MsgQueueReleaseSingleton:
		return opQueueReleaseSingleton
	case MsgQueueInspectRun:
		return opQueueInspectRun
	case MsgQueueConfirmLeaseBatch:
		return opQueueConfirmLeaseBatch
	case MsgQueueAckLeaseBatch:
		return opQueueAckLeaseBatch
	case MsgQueueClaimWorkNode:
		return opQueueClaimWorkNode
	case MsgQueueEnqueueBatch:
		return opQueueEnqueueBatch
	default:
		return opUnknown
	}
}

type rpcStatus uint8

const (
	statusOK rpcStatus = iota
	statusNotFound
	statusConflict
	statusNotPrimary
	statusWrongShard
	statusOverlayFull
	statusLimitExceeded
	statusFenced
	statusTooLarge
	statusInvalidArg
	statusTimeout
	statusBulkUpgrade
	statusError
	statusCount
)

var statusNames = [statusCount]string{
	statusOK:            "ok",
	statusNotFound:      "not_found",
	statusConflict:      "conflict",
	statusNotPrimary:    "not_primary",
	statusWrongShard:    "wrong_shard",
	statusOverlayFull:   "overlay_full",
	statusLimitExceeded: "limit_exceeded",
	statusFenced:        "fenced",
	statusTooLarge:      "too_large",
	statusInvalidArg:    "invalid_arg",
	statusTimeout:       "timeout",
	statusBulkUpgrade:   "bulk_upgrade",
	statusError:         "error",
}

type rejectionReason uint8

const (
	rejOverlayFull rejectionReason = iota
	rejOverloadStagedRecords
	rejOverloadBackpressure
	rejOverloadArenaMemory
	rejOverloadWALPending
	rejOverloadDiskFull
	rejLimitExceeded
	rejIndexFull
	rejIndexBudgetSoftLimit
	rejSlabOOM
	rejNotPrimary
	rejWrongShard
	rejFenced
	rejOverloaded
	rejInvalidArg
	rejTooLarge
	rejTimeout
	rejectionReasonCount
)

var rejectionReasonNames = [rejectionReasonCount]string{
	rejOverlayFull:           "overlay_full",
	rejOverloadStagedRecords: "staged_records",
	rejOverloadBackpressure:  "backpressure",
	rejOverloadArenaMemory:   "arena_memory",
	rejOverloadWALPending:    "wal_pending",
	rejOverloadDiskFull:      "disk_full",
	rejLimitExceeded:         "limit_exceeded",
	rejIndexFull:             "index_full",
	rejIndexBudgetSoftLimit:  "index_budget_soft_limit",
	rejSlabOOM:               "slab_oom",
	rejNotPrimary:            "not_primary",
	rejWrongShard:            "wrong_shard",
	rejFenced:                "fenced",
	rejOverloaded:            "overloaded",
	rejInvalidArg:            "invalid_arg",
	rejTooLarge:              "too_large",
	rejTimeout:               "timeout",
}

func overloadRejectionReason(reason shard.OverloadReason) rejectionReason {
	switch reason {
	case shard.OverloadOverlayBudget:
		return rejOverlayFull
	case shard.OverloadStagedRecords:
		return rejOverloadStagedRecords
	case shard.OverloadBackpressure:
		return rejOverloadBackpressure
	case shard.OverloadArenaMemory:
		return rejOverloadArenaMemory
	case shard.OverloadWALPending:
		return rejOverloadWALPending
	case shard.OverloadDiskFull:
		return rejOverloadDiskFull
	default:
		return rejOverloaded
	}
}

func overloadReasonLabel(reason shard.OverloadReason) string {
	return rejectionReasonNames[overloadRejectionReason(reason)]
}

func classifyRPCError(err error) (status rpcStatus, rej rejectionReason, isRejection bool) {
	if err == nil {
		return statusOK, 0, false
	}
	if oe, ok := asOverloadError(err); ok {
		return statusOverlayFull, overloadRejectionReason(oe.Reason), true
	}
	switch {
	case errors.Is(err, statestore.ErrNotFound),
		errors.Is(err, statestore.ErrSubRecordNotFound),
		errors.Is(err, stqueue.ErrNotFound),
		errors.Is(err, stqueue.ErrRunNotTracked):
		return statusNotFound, 0, false
	case errors.Is(err, kvstore.ErrConflict),
		errors.Is(err, statestore.ErrAlreadyExists),
		errors.Is(err, statestore.ErrDuplicateItem),
		errors.Is(err, statestore.ErrIdempotentItem),
		errors.Is(err, statestore.ErrTombstoned),
		errors.Is(err, ErrIdemTombstone),
		errors.Is(err, ErrAlreadyExists),
		errors.Is(err, stqueue.ErrDuplicateItem),
		errors.Is(err, stqueue.ErrIdempotentDuplicate),
		errors.Is(err, stqueue.ErrSingletonExists),
		errors.Is(err, stqueue.ErrItemLeased),
		errors.Is(err, stqueue.ErrCanceled):
		return statusConflict, 0, false
	// asOverloadError above already maps stqueue.ErrOverlayFull -> (statusOverlayFull, rejOverlayFull)
	// and stqueue.ErrArenaFull -> (statusOverlayFull, rejOverloadArenaMemory), matching overload_routing_test.go.
	case errors.Is(err, engine.ErrIndexFull):
		return statusLimitExceeded, rejIndexFull, true
	case errors.Is(err, engine.ErrIndexBudgetSoftLimit):
		return statusLimitExceeded, rejIndexBudgetSoftLimit, true
	case errors.Is(err, engine.ErrOutOfMemory):
		return statusLimitExceeded, rejSlabOOM, true
	case errors.Is(err, ErrKVBulkReadLimit),
		errors.Is(err, statestore.ErrLimitExceeded),
		errors.Is(err, statestore.ErrAggregateExceeded),
		errors.Is(err, kvstore.ErrFull):
		return statusLimitExceeded, rejLimitExceeded, true
	case errors.Is(err, ErrNotPrimary),
		errors.Is(err, ErrNotLeader):
		return statusNotPrimary, rejNotPrimary, true
	case errors.Is(err, ErrWrongShard),
		errors.Is(err, ErrShardNotFound):
		return statusWrongShard, rejWrongShard, true
	case errors.Is(err, engine.ErrFenced),
		errors.Is(err, stqueue.ErrFenced),
		errors.Is(err, stqueue.ErrNotFenced):
		return statusFenced, rejFenced, true
	case errors.Is(err, kvstore.ErrTooLarge),
		errors.Is(err, engine.ErrChunkTooLarge):
		return statusTooLarge, rejTooLarge, true
	case errors.Is(err, statestore.ErrInvalidArg),
		errors.Is(err, kvstore.ErrInvalidKey),
		errors.Is(err, ErrInvalidMessage),
		errors.Is(err, ErrInvalidCommand),
		errors.Is(err, engine.ErrInvalidSize),
		errors.Is(err, ErrClockSkewTooHigh),
		errors.Is(err, stqueue.ErrInvalidArg),
		errors.Is(err, stqueue.ErrInvalidLease):
		return statusInvalidArg, rejInvalidArg, true
	case errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, context.Canceled):
		return statusTimeout, rejTimeout, true
	case errors.Is(err, tcp.ErrFrameTooLarge):
		// Control-lane probes for values exceeding MaxSmallFrameBytes short-circuit
		// with tcp.ErrFrameTooLarge so the client upgrades to the bulk lane; this
		// is expected protocol behavior, not an RPC error or rejection.
		return statusBulkUpgrade, 0, false
	default:
		return statusError, 0, false
	}
}

// Rare operational event definitions flushed via storemetrics.Events.
var (
	evSlowFollowerEvents = &storemetrics.Event{
		Add:  metrics.IncrStatestoreSlowFollowerEventsCounter,
		Tag1: "action",
	}
	evISRChanges = &storemetrics.Event{
		Add:  metrics.IncrStatestoreISRChangesCounter,
		Tag1: "action",
		Tag2: "reason",
	}
	evCatchupTransferBytes = &storemetrics.Event{
		Add:  metrics.IncrStatestoreCatchupTransferBytesCounter,
		Tag1: "kind",
	}
	evDeltaChunks    = &storemetrics.Event{Add: metrics.IncrStatestoreCatchupDeltaChunks, Tag1: "source"}
	evDeltaBytes     = &storemetrics.Event{Add: metrics.IncrStatestoreCatchupDeltaBytes, Tag1: "kind"}
	evDeltaPinTime   = &storemetrics.Event{Add: metrics.IncrStatestoreCatchupDeltaPinTime}
	evDeltaFallbacks = &storemetrics.Event{Add: metrics.IncrStatestoreCatchupDeltaFallbacks, Tag1: "reason"}
	evFences         = &storemetrics.Event{
		Add:  metrics.IncrStatestoreFencesCounter,
		Tag1: "shard_kind",
		Tag2: "reason",
	}
	evStuckFencedEscalations = &storemetrics.Event{
		Add: func(ctx context.Context, n int64, opts metrics.CounterOpt) {
			metrics.RecordCounterMetric(ctx, n, metrics.CounterOpt{
				PkgName:     opts.PkgName,
				MetricName:  "statestore_stuck_fenced_escalations_total",
				Description: "Stuck fenced followers escalated to needs-catchup to release pinned shared WAL segments, tagged by shard_kind and trigger",
				Meter:       opts.Meter,
				Tags:        opts.Tags,
			})
		},
		Tag1: "shard_kind",
		Tag2: "trigger",
	}
	evLeaseRenewals = &storemetrics.Event{
		Add:  metrics.IncrStatestoreLeaseRenewalsCounter,
		Tag1: "result",
	}
	evTombstoneOutboxRetries = &storemetrics.Event{
		Add:  metrics.IncrStatestoreTombstoneOutboxRetriesCounter,
		Tag1: "result",
	}
	evTombstoneOutboxDelivered = &storemetrics.Event{
		Add: metrics.IncrStatestoreTombstoneOutboxDeliveredCounter,
	}
)

type transportMetricsProvider interface {
	MetricsSnapshot() tcp.TransportMetricsSnapshot
	DrainMetricDeltas() tcp.TransportMetricDeltas
}

type nodeShardGaugeKey struct {
	shardKind string
	role      string
	mode      string
}

var baseNodeShardGaugeKeys = []nodeShardGaugeKey{
	{shardKind: "run", role: "primary", mode: ModePrimary.String()},
	{shardKind: "run", role: "follower", mode: ModeFollower.String()},
	{shardKind: "idem", role: "primary", mode: ModePrimary.String()},
	{shardKind: "idem", role: "follower", mode: ModeFollower.String()},
	{shardKind: "kv", role: "primary", mode: ModePrimary.String()},
	{shardKind: "kv", role: "follower", mode: ModeFollower.String()},
	{shardKind: "queue", role: "primary", mode: ModePrimary.String()},
	{shardKind: "queue", role: "follower", mode: ModeFollower.String()},
}

// nodeMetrics contains lock-free atomic counters and bucketed histograms updated on
// the request and replication paths. FlushMetrics drains them periodically into
// package metrics.
type nodeMetrics struct {
	opsTotal         [opCount][statusCount]atomic.Int64
	opDuration       [opCount]storemetrics.Hist
	inFlight         [shardKindCount]atomic.Int64
	rejections       [shardKindCount][rejectionReasonCount]atomic.Int64
	payloadBytes     [shardKindCount][2]atomic.Int64
	payloadBytesHist [shardKindCount][2]storemetrics.Hist

	peerCommitWaitDur      [shardKindCount]storemetrics.Hist
	quorumCommitDur        [shardKindCount][2]storemetrics.Hist
	kvCommitWaits          atomic.Int64
	kvCommitWakes          [kvCommitWakeCount]atomic.Int64
	kvCommitWaitDur        storemetrics.Hist
	kvPersistDur           storemetrics.Hist
	catchupTransfers       [2][2][3]atomic.Int64 // [delta/full][start/complete][ok/err/aborted]
	catchupDur             [2][2]storemetrics.Hist
	leaseRenewalDur        [2]storemetrics.Hist
	stuckFencedEscalations atomic.Uint64
	// catchupPacingWaits and catchupPacingWaitDur count the catchup pacing
	// waits of primary writes and their measured time in milliseconds.
	catchupPacingWaits        [shardKindCount]atomic.Int64
	catchupPacingReservations [shardKindCount]atomic.Int64
	catchupPacingSaturated    [shardKindCount]atomic.Int64
	catchupPacingWaitDur      [shardKindCount]storemetrics.Hist

	// Cumulative real-time catchup stream byte counters updated per chunk/batch.
	catchupStreamTXBytes atomic.Uint64
	catchupStreamRXBytes atomic.Uint64

	events storemetrics.Events

	// Prepared histograms, lazily bound once on first FlushMetrics.
	prepareOnce           sync.Once
	opDurationPrep        [opCount]*metrics.PreparedHistogram
	payloadBytesPrep      [shardKindCount][2]*metrics.PreparedHistogram
	peerCommitWaitPrep    [shardKindCount]*metrics.PreparedHistogram
	quorumCommitPrep      [shardKindCount][2]*metrics.PreparedHistogram
	kvCommitWaitPrep      *metrics.PreparedHistogram
	kvPersistPrep         *metrics.PreparedHistogram
	walFsyncPrep          *metrics.PreparedHistogram
	coldReadDurPrep       [2]*metrics.PreparedHistogram
	coldFlushDurPrep      *metrics.PreparedHistogram
	coldDefragDurPrep     *metrics.PreparedHistogram
	catchupDurPrep        [2][2]*metrics.PreparedHistogram
	leaseRenewalPrep      [2]*metrics.PreparedHistogram
	replLagLSNPrep        [shardKindCount]*metrics.PreparedHistogram
	replLagBytesPrep      [shardKindCount]*metrics.PreparedHistogram
	catchupPacingWaitPrep [shardKindCount]*metrics.PreparedHistogram

	// Delta baselines guarded by flushMu (only touched by FlushMetrics).
	flushMu                      sync.Mutex
	emittedShardKeys             map[nodeShardGaugeKey]struct{}
	prevWALStripes               []wal.Stats
	prevWALRawBytes              int64
	prevWALDiskBytes             int64
	prevWALLZ4Batches            int64
	prevWALRawBatches            int64
	prevWALReclaimedSegs         int64
	prevWALFsyncErrors           uint64
	prevWALWriteErrors           uint64
	prevWALRotateErrors          uint64
	prevWALCheckpointErrors      uint64
	prevWALReclaimErrors         uint64
	prevWALForgetErrors          uint64
	prevKVMetrics                KVNodeMetrics
	prevKVHealth                 map[uint32]KVHealthStats
	prevKVPebbleHealth           map[*pebblepool.DB]kvpebble.PebbleHealthStats
	kvPoolClosed                 bool
	prevIdemHealth               map[uint32]IdemHealthStats
	prevColdReclaim              map[uint32]coldReclaimCounters
	prevColdPreads               map[uint32]int64
	prevColdPwrites              map[uint32]int64
	prevColdWriteBytes           map[uint32]int64
	prevColdDefragged            map[uint32]int64
	prevColdReadErrors           map[uint32]uint64
	prevColdWriteErrors          map[uint32]uint64
	prevColdDefragErrors         map[uint32]uint64
	prevEarlyTombEvictions       map[uint32]uint64
	prevRunIndexSoftRejects      uint64
	prevRunIndexReplayOverdrafts uint64
	prevRunIndexReplicatedOvers  uint64
	prevAdmissionDiskFull        map[uint32]uint64
	prevAdmissionWALPending      map[uint32]uint64
	prevCatchupStreamTXBytes     uint64
	prevCatchupStreamRXBytes     uint64
}

func (m *nodeMetrics) prepare(ctx context.Context) {
	opt := func(tags map[string]any) metrics.HistogramOpt {
		return metrics.HistogramOpt{
			PkgName: storemetrics.PkgName,
			Tags:    tags,
		}
	}
	for op := range opCount {
		m.opDurationPrep[op], _ = metrics.PrepareStatestoreOpDuration(ctx, opt(map[string]any{
			"op":         opNames[op],
			"shard_kind": shardKindNames[opShardKindIdx[op]],
		}))
	}
	for k := range shardKindCount {
		for d := range 2 {
			m.payloadBytesPrep[k][d], _ = metrics.PrepareStatestorePayloadBytes(ctx, opt(map[string]any{
				"shard_kind": shardKindNames[k],
				"direction":  dirNames[d],
			}))
		}
		for res := range 2 {
			m.quorumCommitPrep[k][res], _ = metrics.PrepareStatestoreQuorumCommitDuration(ctx, opt(map[string]any{
				"shard_kind": shardKindNames[k],
				"result":     resultOKNames[res],
			}))
		}
		m.peerCommitWaitPrep[k], _ = metrics.PrepareStatestorePeerCommitWaitDuration(ctx, opt(map[string]any{"shard_kind": shardKindNames[k]}))
		m.replLagLSNPrep[k], _ = metrics.PrepareStatestoreReplicationLagLSN(ctx, opt(map[string]any{
			"shard_kind": shardKindNames[k],
		}))
		m.replLagBytesPrep[k], _ = metrics.PrepareStatestoreReplicationLagBytes(ctx, opt(map[string]any{
			"shard_kind": shardKindNames[k],
		}))
		m.catchupPacingWaitPrep[k], _ = metrics.PrepareStatestoreCatchupPacingWaitDuration(ctx, opt(map[string]any{
			"shard_kind": shardKindNames[k],
		}))
	}
	m.kvCommitWaitPrep, _ = metrics.PrepareStatestoreKVCommitWaitDuration(ctx, opt(nil))
	m.kvPersistPrep, _ = metrics.PrepareStatestoreKVPersistDuration(ctx, opt(nil))
	m.walFsyncPrep, _ = metrics.PrepareStatestoreWALFsyncDuration(ctx, opt(nil))
	for res := range 2 {
		m.coldReadDurPrep[res], _ = metrics.PrepareStatestoreColdReadDuration(ctx, opt(map[string]any{
			"result": resultOKNames[res],
		}))
	}
	m.coldFlushDurPrep, _ = metrics.PrepareStatestoreColdFlushDuration(ctx, opt(nil))
	m.coldDefragDurPrep, _ = metrics.PrepareStatestoreColdDefragDuration(ctx, opt(nil))
	for kind := range 2 {
		for res := range 2 {
			m.catchupDurPrep[kind][res], _ = metrics.PrepareStatestoreCatchupTransferDuration(ctx, opt(map[string]any{
				"kind":   catchupKindNames[kind],
				"result": resultOKNames[res],
			}))
		}
	}
	for res := range 2 {
		m.leaseRenewalPrep[res], _ = metrics.PrepareStatestoreLeaseRenewalDuration(ctx, opt(map[string]any{
			"result": resultOKNames[res],
		}))
	}
}

func (m *nodeMetrics) recordClientRPC(op rpcOp, kindIdx int, err error, durUS, readBytes, writeBytes int64) (rpcStatus, bool) {
	status, rej, isRej := classifyRPCError(err)
	m.opsTotal[op][status].Add(1)
	if durUS < 0 {
		durUS = 0
	}
	m.opDuration[op].Observe(metrics.StatestoreLatencyBoundaries, durUS)
	if isRej {
		m.rejections[kindIdx][rej].Add(1)
	}
	if readBytes > 0 {
		m.payloadBytes[kindIdx][dirRead].Add(readBytes)
		m.payloadBytesHist[kindIdx][dirRead].Observe(metrics.StatestorePayloadBytesBoundaries, readBytes)
	}
	if writeBytes > 0 {
		m.payloadBytes[kindIdx][dirWrite].Add(writeBytes)
		m.payloadBytesHist[kindIdx][dirWrite].Observe(metrics.StatestorePayloadBytesBoundaries, writeBytes)
	}
	return status, isRej
}

func (m *nodeMetrics) observeQuorumCommit(kind ShardKind, durUS int64, ok bool) {
	if m == nil {
		return
	}
	if durUS < 0 {
		durUS = 0
	}
	res := resOK
	if !ok {
		res = resErr
	}
	m.quorumCommitDur[shardKindIndex(kind)][res].Observe(metrics.StatestoreLatencyBoundaries, durUS)
}

// observeCatchupPacingWait records one catchup pacing wait of a primary write
// with its measured time.
func (m *nodeMetrics) observeCatchupPacingWait(kind ShardKind, d time.Duration) {
	if m == nil {
		return
	}
	k := shardKindIndex(kind)
	m.catchupPacingWaits[k].Add(1)
	m.catchupPacingWaitDur[k].Observe(metrics.StatestoreMaintenanceDurationBoundaries, max(d, 0).Milliseconds())
}

func (m *nodeMetrics) observeKVCommitWait(d time.Duration, wakes [kvCommitWakeCount]int64) {
	// Hist.Flush limits the sample count.  keep an exact count for wakes per wait.
	m.kvCommitWaits.Add(1)
	m.kvCommitWaitDur.Observe(metrics.StatestoreLatencyBoundaries, max(d, 0).Microseconds())
	for i, n := range wakes {
		if n != 0 {
			m.kvCommitWakes[i].Add(n)
		}
	}
}

func (m *nodeMetrics) observeKVPersist(durUS int64) {
	if m == nil {
		return
	}
	if durUS < 0 {
		durUS = 0
	}
	m.kvPersistDur.Observe(metrics.StatestoreLatencyBoundaries, durUS)
}

func (m *nodeMetrics) recordSlowFollower(action string) {
	if m == nil {
		return
	}
	m.events.Inc(evSlowFollowerEvents, action, "")
}

func (m *nodeMetrics) recordISRChange(action, reason string) {
	if m == nil {
		return
	}
	m.events.Inc(evISRChanges, action, reason)
}

func (m *nodeMetrics) recordFence(kind ShardKind, reason string) {
	if m == nil {
		return
	}
	m.events.Inc(evFences, shardKindNames[shardKindIndex(kind)], reason)
}

func (m *nodeMetrics) recordStuckFencedEscalation(kind ShardKind, trigger string) {
	if m == nil {
		return
	}
	m.stuckFencedEscalations.Add(1)
	m.events.Inc(evStuckFencedEscalations, shardKindNames[shardKindIndex(kind)], trigger)
}

func (m *nodeMetrics) recordCatchupStart(delta bool) {
	if m == nil {
		return
	}
	kind := catchupKindFull
	if delta {
		kind = catchupKindDelta
	}
	m.catchupTransfers[kind][catchupStageStart][resOK].Add(1)
}

func (m *nodeMetrics) recordCatchupStreamTX(n uint64) {
	if m == nil || n == 0 {
		return
	}
	m.catchupStreamTXBytes.Add(n)
}

func (m *nodeMetrics) recordDeltaFallback(reason string) {
	if m != nil {
		m.events.Inc(evDeltaFallbacks, reason, "")
	}
}

func (m *nodeMetrics) recordDeltaUnpin(scanned uint64, elapsed time.Duration) {
	if m != nil {
		m.events.Add(evDeltaBytes, int64(scanned), "wal_read", "")
		m.events.Add(evDeltaPinTime, elapsed.Microseconds(), "", "")
	}
}

func (m *nodeMetrics) recordDeltaChunk(fromWAL bool, payload uint64) {
	if m == nil {
		return
	}
	source := "tail"
	if fromWAL {
		source = "wal"
	}
	m.events.Inc(evDeltaChunks, source, "")
	m.events.Add(evDeltaBytes, int64(payload), "payload", "")
	m.recordCatchupStreamTX(payload)
}

func (m *nodeMetrics) recordCatchupStreamRX(n uint64) {
	if m == nil || n == 0 {
		return
	}
	m.catchupStreamRXBytes.Add(n)
}

func (m *nodeMetrics) recordCatchupComplete(delta bool, result int, bytesTransferred, durMS int64) {
	if m == nil {
		return
	}
	kind := catchupKindFull
	if delta {
		kind = catchupKindDelta
	}
	if result < 0 || result > resAborted {
		result = resErr
	}
	m.catchupTransfers[kind][catchupStageComplete][result].Add(1)
	if bytesTransferred > 0 {
		m.events.Add(evCatchupTransferBytes, bytesTransferred, catchupKindNames[kind], "")
	}
	if durMS < 0 {
		durMS = 0
	}
	durRes := resOK
	if result != resOK {
		durRes = resErr
	}
	m.catchupDur[kind][durRes].Observe(metrics.StatestoreTransferDurationBoundaries, durMS)
}

func (m *nodeMetrics) recordLeaseRenewal(ok bool, durMS int64) {
	if m == nil {
		return
	}
	res := resOK
	if !ok {
		res = resErr
	}
	if durMS < 0 {
		durMS = 0
	}
	m.events.Inc(evLeaseRenewals, resultOKNames[res], "")
	m.leaseRenewalDur[res].Observe(metrics.StatestoreMaintenanceDurationBoundaries, durMS)
}

func (m *nodeMetrics) recordTombstoneRetry(result string) {
	if m == nil {
		return
	}
	m.events.Inc(evTombstoneOutboxRetries, result, "")
}

func (m *nodeMetrics) recordTombstoneDelivered() {
	if m == nil {
		return
	}
	m.events.Inc(evTombstoneOutboxDelivered, "", "")
}

func recordClientRetry(ctx context.Context, msgID uint8, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	metrics.IncrStatestoreClientRetriesCounter(ctx, 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName,
		Tags: map[string]any{
			"op":     opNames[rpcOpForMsgID(msgID)],
			"reason": reason,
		},
	})
}

func flushDurationBuckets(ctx context.Context, buckets []uint64, bounds []float64, p *metrics.PreparedHistogram) {
	if p == nil {
		return
	}
	var total uint64
	for _, n := range buckets {
		total += n
	}
	if total == 0 {
		return
	}
	scale := total > maxWALFsyncFlushRecords
	for i, count := range buckets {
		if count == 0 {
			continue
		}
		n := count
		if scale {
			n = max(1, uint64(float64(count)*float64(maxWALFsyncFlushRecords)/float64(total)))
		}
		v := storemetrics.BucketValue(bounds, i)
		for range n {
			p.Record(ctx, v)
		}
	}
}

func flushWALFsyncBuckets(ctx context.Context, buckets [16]uint64, p *metrics.PreparedHistogram) {
	flushDurationBuckets(ctx, buckets[:], metrics.StatestoreLatencyBoundaries, p)
}

func clampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

func uint64Delta(cur, prev uint64) int64 {
	if cur >= prev {
		return clampUint64ToInt64(cur - prev)
	}
	return clampUint64ToInt64(cur)
}

func addUint64Sat(a, b uint64) uint64 {
	if math.MaxUint64-a < b {
		return math.MaxUint64
	}
	return a + b
}

type pebbleCompactionStats struct {
	estimatedDebtBytes uint64
	inProgressBytes    int64
	l0Files            int64
	l0Sublevels        int32
	l0Bytes            int64
}

type pebbleCompactionAggregate struct {
	debtBytes       uint64
	inProgressBytes int64
	l0Files         int64
	l0SublevelsMax  int64
	l0Bytes         int64
}

func (a *pebbleCompactionAggregate) add(st pebbleCompactionStats) {
	a.debtBytes = addUint64Sat(a.debtBytes, st.estimatedDebtBytes)
	if st.inProgressBytes > 0 {
		a.inProgressBytes += st.inProgressBytes
	}
	if st.l0Files > 0 {
		a.l0Files += st.l0Files
	}
	if int64(st.l0Sublevels) > a.l0SublevelsMax {
		a.l0SublevelsMax = int64(st.l0Sublevels)
	}
	if st.l0Bytes > 0 {
		a.l0Bytes += st.l0Bytes
	}
}

type pebbleCompactionStatsEngine interface {
	CompactionStats() kvpebble.PebbleCompactionStats
}

type arenaOverLimitProvider interface {
	ArenaOverLimitBytes() int64
}

func mountedShardArenaOverLimitBytes(ms *mountedShard) (runBytes, queueBytes int64) {
	if ms == nil {
		return 0, 0
	}
	if ms.eng != nil {
		if p, ok := any(ms.eng).(arenaOverLimitProvider); ok {
			if over := p.ArenaOverLimitBytes(); over > 0 {
				runBytes = over
			}
		}
	}
	if ms.queue != nil {
		if q := ms.queue.Shard(); q != nil {
			if p, ok := any(q).(arenaOverLimitProvider); ok {
				if over := p.ArenaOverLimitBytes(); over > 0 {
					queueBytes = over
				}
			}
		}
	}
	return runBytes, queueBytes
}

func pebblePoolDBCompactionStats(db *pebblepool.DB) pebbleCompactionStats {
	st := db.CompactionStats()
	return pebbleCompactionStats{
		estimatedDebtBytes: st.EstimatedDebtBytes,
		inProgressBytes:    st.InProgressBytes,
		l0Files:            st.L0Files,
		l0Sublevels:        st.L0Sublevels,
		l0Bytes:            st.L0Bytes,
	}
}

func kvPebbleCompactionStats(s *KVGroup) (pebbleCompactionStats, bool) {
	if s == nil {
		return pebbleCompactionStats{}, false
	}
	st, ok := s.CompactionStats()
	if !ok {
		return pebbleCompactionStats{}, false
	}
	return pebbleCompactionStats{
		estimatedDebtBytes: st.EstimatedDebtBytes,
		inProgressBytes:    st.InProgressBytes,
		l0Files:            st.L0Files,
		l0Sublevels:        st.L0Sublevels,
		l0Bytes:            st.L0Bytes,
	}, true
}

func idemPebbleCompactionStats(s *IdemStore) (pebbleCompactionStats, bool) {
	if s == nil || s.pebble == nil {
		return pebbleCompactionStats{}, false
	}
	p := s.pebble
	p.dbMu.RLock()
	defer p.dbMu.RUnlock()
	if p.db == nil {
		return pebbleCompactionStats{}, false
	}
	pm := p.db.Metrics()
	return pebbleCompactionStats{
		estimatedDebtBytes: pm.Compact.EstimatedDebt,
		inProgressBytes:    pm.Compact.InProgressBytes,
		l0Files:            pm.Levels[0].TablesCount,
		l0Sublevels:        pm.Levels[0].Sublevels,
		l0Bytes:            pm.Levels[0].TablesSize,
	}, true
}

func queuePebbleCompactionStats(s *QueueShard) (pebbleCompactionStats, bool) {
	if s == nil || s.shard == nil {
		return pebbleCompactionStats{}, false
	}
	st, ok := s.shard.ColdIndexCompactionStats()
	if !ok {
		return pebbleCompactionStats{}, false
	}
	return pebbleCompactionStats{
		estimatedDebtBytes: st.EstimatedDebtBytes,
		inProgressBytes:    st.InProgressBytes,
		l0Files:            st.L0Files,
		l0Sublevels:        st.L0Sublevels,
		l0Bytes:            st.L0Bytes,
	}, true
}

func mountedShardRuntime(ms *mountedShard) *shard.Runtime {
	if ms == nil {
		return nil
	}
	if ms.eng != nil {
		return ms.eng.Runtime()
	}
	if ms.idem != nil {
		return ms.idem.Runtime()
	}
	if ms.kvGroup != nil {
		return ms.kvGroup.Runtime()
	}
	if ms.queue != nil && ms.queue.shard != nil {
		return ms.queue.shard.Runtime()
	}
	if ms.queueGroup != nil {
		return ms.queueGroup.Runtime()
	}
	if ms.replica != nil {
		return ms.replica.storeRuntime()
	}
	return nil
}

var lastFlushedCodecTrailingBytes atomic.Uint64

func drainCodecTrailingBytesIgnoredDelta() int64 {
	for {
		prev := lastFlushedCodecTrailingBytes.Load()
		cur := CodecTrailingBytesIgnored()
		if cur <= prev {
			return 0
		}
		if lastFlushedCodecTrailingBytes.CompareAndSwap(prev, cur) {
			return clampUint64ToInt64(cur - prev)
		}
	}
}

// FlushMetrics exports all accumulated lock-free counters, histograms, WAL,
// transport, storage engine, replication health, and KV metrics to package
// metrics. When open is false (during node shutdown), live gauges are emitted
// as zero so a host process that continues running does not retain stale values.
func (n *Node) FlushMetrics(ctx context.Context, open bool) {
	if n == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m := &n.metrics
	m.prepareOnce.Do(func() {
		m.prepare(ctx)
	})

	gauge := func(fn func(context.Context, int64, metrics.GaugeOpt), v int64, tags map[string]any) {
		fn(ctx, v, metrics.GaugeOpt{
			PkgName: storemetrics.PkgName,
			Tags:    tags,
		})
	}
	lockrank.FlushHoldMax(func(name string, d time.Duration) {
		if !open {
			d = 0
		}
		gauge(metrics.GaugeStatestoreLockHoldMax, d.Nanoseconds(), map[string]any{"lock": name})
	})
	counter := func(fn func(context.Context, int64, metrics.CounterOpt), v int64, tags map[string]any) {
		if v != 0 {
			fn(ctx, v, metrics.CounterOpt{
				PkgName: storemetrics.PkgName,
				Tags:    tags,
			})
		}
	}

	if n.cfg.Controller != nil {
		n.cfg.Controller.flushReplicaBalance(ctx, open)
	}

	// 1. RPC counters, latency histograms, in-flight gauges, rejections, and payload bytes.
	for op := range opCount {
		kindName := shardKindNames[opShardKindIdx[op]]
		for st := range statusCount {
			counter(metrics.IncrStatestoreOpCounter, m.opsTotal[op][st].Swap(0), map[string]any{
				"op":         opNames[op],
				"status":     statusNames[st],
				"shard_kind": kindName,
			})
		}
		m.opDuration[op].Flush(ctx, metrics.StatestoreLatencyBoundaries, m.opDurationPrep[op])
	}
	for k := range shardKindCount {
		kindName := shardKindNames[k]
		var inflight int64
		if open {
			inflight = m.inFlight[k].Load()
		}
		gauge(metrics.GaugeStatestoreRPCInFlight, inflight, map[string]any{"shard_kind": kindName})

		for r := range rejectionReasonCount {
			counter(metrics.IncrStatestoreRejectionsCounter, m.rejections[k][r].Swap(0), map[string]any{
				"shard_kind": kindName,
				"reason":     rejectionReasonNames[r],
			})
		}
		for d := range 2 {
			counter(metrics.IncrStatestorePayloadBytesCounter, m.payloadBytes[k][d].Swap(0), map[string]any{
				"shard_kind": kindName,
				"direction":  dirNames[d],
			})
			m.payloadBytesHist[k][d].Flush(ctx, metrics.StatestorePayloadBytesBoundaries, m.payloadBytesPrep[k][d])
		}
		for res := range 2 {
			m.quorumCommitDur[k][res].Flush(ctx, metrics.StatestoreLatencyBoundaries, m.quorumCommitPrep[k][res])
		}
		m.peerCommitWaitDur[k].Flush(ctx, metrics.StatestoreLatencyBoundaries, m.peerCommitWaitPrep[k])
		m.catchupPacingWaitDur[k].Flush(ctx, metrics.StatestoreMaintenanceDurationBoundaries, m.catchupPacingWaitPrep[k])
	}

	// 2. KV persist, catchup, lease renewal histograms, catchup counters, and rare events.
	counter(metrics.IncrStatestoreKVCommitWaitsCounter, m.kvCommitWaits.Swap(0), nil)
	for i, result := range kvCommitWakeNames {
		counter(metrics.IncrStatestoreKVCommitWakeupsCounter, m.kvCommitWakes[i].Swap(0), map[string]any{"result": result})
	}
	m.kvCommitWaitDur.Flush(ctx, metrics.StatestoreLatencyBoundaries, m.kvCommitWaitPrep)
	m.kvPersistDur.Flush(ctx, metrics.StatestoreLatencyBoundaries, m.kvPersistPrep)
	for kind := range 2 {
		for stage := range 2 {
			for res := range 3 {
				counter(metrics.IncrStatestoreCatchupTransfersCounter, m.catchupTransfers[kind][stage][res].Swap(0), map[string]any{
					"kind":   catchupKindNames[kind],
					"stage":  catchupStageNames[stage],
					"result": catchupResNames[res],
				})
			}
		}
		for res := range 2 {
			m.catchupDur[kind][res].Flush(ctx, metrics.StatestoreTransferDurationBoundaries, m.catchupDurPrep[kind][res])
		}
	}
	for res := range 2 {
		m.leaseRenewalDur[res].Flush(ctx, metrics.StatestoreMaintenanceDurationBoundaries, m.leaseRenewalPrep[res])
	}
	m.events.Flush(ctx)

	// 2b. Real-time catchup stream bandwidth bytes and configured limit.
	curCatchupTX := m.catchupStreamTXBytes.Load()
	curCatchupRX := m.catchupStreamRXBytes.Load()
	m.flushMu.Lock()
	catchupTXDelta := uint64Delta(curCatchupTX, m.prevCatchupStreamTXBytes)
	catchupRXDelta := uint64Delta(curCatchupRX, m.prevCatchupStreamRXBytes)
	m.prevCatchupStreamTXBytes = curCatchupTX
	m.prevCatchupStreamRXBytes = curCatchupRX
	m.flushMu.Unlock()
	counter(metrics.IncrStatestoreCatchupStreamBytes, catchupTXDelta, map[string]any{"direction": "tx"})
	counter(metrics.IncrStatestoreCatchupStreamBytes, catchupRXDelta, map[string]any{"direction": "rx"})
	var catchupBWLimit int64
	if open {
		if n.catchupLimiter != nil {
			if rate := n.catchupLimiter.Rate(); rate > 0 {
				catchupBWLimit = rate
			}
		} else if n.cfg.CatchupBandwidthBytesPerSec > 0 {
			catchupBWLimit = n.cfg.CatchupBandwidthBytesPerSec
		}
	}
	gauge(metrics.GaugeStatestoreCatchupBandwidthLimitBytesPerSec, catchupBWLimit, nil)

	// 2c. Process-wide forward-compat codec trailing bytes ignored counter.
	counter(metrics.IncrStatestoreCodecTrailingBytesIgnoredCounter, drainCodecTrailingBytesIgnoredDelta(), nil)

	// 3. WAL metrics.
	n.flushWALMetrics(ctx, open, gauge, counter)

	// 4. TCP transport metrics.
	n.flushTransportMetrics(ctx, open, gauge, counter)

	// 5. Mounted shard storage, replication lag, and cluster health metrics.
	n.flushShardAndStorageMetrics(ctx, open, gauge, counter)

	// 6. KV operational metrics.
	n.flushKVNodeMetrics(ctx, open, gauge, counter)

	// 7. KV and Idem shard Pebble/apply/persist health metrics.
	n.flushShardHealthMetrics(ctx, open, gauge, counter)
}

func (n *Node) flushWALMetrics(
	ctx context.Context,
	open bool,
	gauge func(func(context.Context, int64, metrics.GaugeOpt), int64, map[string]any),
	counter func(func(context.Context, int64, metrics.CounterOpt), int64, map[string]any),
) {
	m := &n.metrics
	var (
		walBytes           int64
		walPendingBytes    int64
		walFsyncLastUS     int64
		walFsyncMaxUS      int64
		activeSegs         int64
		sealedSegs         int64
		walHalted          int64
		walAutoSync        int64
		walDiskFreeBytes   int64
		walDiskTotalBytes  int64
		walDiskFull        int64
		dataDiskFreeBytes  int64
		dataDiskTotalBytes int64
		dataDiskFull       int64
		rawDelta           int64
		diskDelta          int64
		lz4Delta           int64
		rawBatDelta        int64
		reclaimedDelta     int64
		fsyncErrDelta      int64
		writeErrDelta      int64
		rotateErrDelta     int64
		ckptErrDelta       int64
		reclaimErrDelta    int64
		forgetErrDelta     int64
	)
	var walDiskKnown, dataDiskKnown bool
	if n.walCoord != nil {
		if open {
			walVol, dataVol := n.walCoord.DiskSpaceByVolume()
			if walVol.Known {
				walDiskKnown = true
				walDiskFreeBytes = clampUint64ToInt64(walVol.FreeBytes)
				walDiskTotalBytes = clampUint64ToInt64(walVol.TotalBytes)
				if walVol.DiskFull {
					walDiskFull = 1
				}
			}
			if dataVol.Known {
				dataDiskKnown = true
				dataDiskFreeBytes = clampUint64ToInt64(dataVol.FreeBytes)
				dataDiskTotalBytes = clampUint64ToInt64(dataVol.TotalBytes)
				if dataVol.DiskFull {
					dataDiskFull = 1
				}
			}
		}
		st, stripes, autoSync := n.walStats()
		if len(stripes) == 0 {
			stripes = []wal.Stats{st}
		}
		if open {
			walAutoSync = int64(autoSync)
			walBytes = st.CurrentDiskBytes
			walPendingBytes = int64(st.PendingBytes)
			walFsyncLastUS = st.LastFsyncUS
			activeSegs = int64(st.ActiveSegments)
			sealedSegs = int64(st.SealedSegments)
			if st.Halted {
				walHalted = 1
			}
		}
		m.flushMu.Lock()
		if st.RawBytesWritten >= m.prevWALRawBytes {
			rawDelta = st.RawBytesWritten - m.prevWALRawBytes
		}
		if st.DiskBytesWritten >= m.prevWALDiskBytes {
			diskDelta = st.DiskBytesWritten - m.prevWALDiskBytes
		}
		if st.LZ4Batches >= m.prevWALLZ4Batches {
			lz4Delta = st.LZ4Batches - m.prevWALLZ4Batches
		}
		if st.RawBatches >= m.prevWALRawBatches {
			rawBatDelta = st.RawBatches - m.prevWALRawBatches
		}
		if st.ReclaimedSegments >= m.prevWALReclaimedSegs {
			reclaimedDelta = st.ReclaimedSegments - m.prevWALReclaimedSegs
		}
		fsyncErrDelta = uint64Delta(st.FsyncErrors, m.prevWALFsyncErrors)
		writeErrDelta = uint64Delta(st.WriteErrors, m.prevWALWriteErrors)
		rotateErrDelta = uint64Delta(st.RotateErrors, m.prevWALRotateErrors)
		ckptErrDelta = uint64Delta(st.CheckpointErrors, m.prevWALCheckpointErrors)
		reclaimErrDelta = uint64Delta(st.ReclaimErrors, m.prevWALReclaimErrors)
		forgetErrDelta = uint64Delta(st.ForgetErrors, m.prevWALForgetErrors)

		m.prevWALRawBytes = st.RawBytesWritten
		m.prevWALDiskBytes = st.DiskBytesWritten
		m.prevWALLZ4Batches = st.LZ4Batches
		m.prevWALRawBatches = st.RawBatches
		m.prevWALReclaimedSegs = st.ReclaimedSegments
		m.prevWALFsyncErrors = st.FsyncErrors
		m.prevWALWriteErrors = st.WriteErrors
		m.prevWALRotateErrors = st.RotateErrors
		m.prevWALCheckpointErrors = st.CheckpointErrors
		m.prevWALReclaimErrors = st.ReclaimErrors
		m.prevWALForgetErrors = st.ForgetErrors
		previous := m.prevWALStripes
		m.prevWALStripes = stripes
		m.flushMu.Unlock()

		var buckets [16]uint64
		for i, coord := range n.walCoordinators() {
			w := coord.WAL()
			if w == nil {
				continue
			}
			var peak int64
			if open {
				peak = w.SwapWindowMaxFsyncUS()
				walFsyncMaxUS = max(walFsyncMaxUS, peak)
			}
			durations := w.DrainFsyncDurationBuckets()
			for j, count := range durations {
				buckets[j] += count
			}
			// count every sync once per stripe.  the node histogram samples
			// large batches and cannot recover the distribution on a busy stripe.
			for j, count := range durations {
				if count == 0 {
					continue
				}
				upper := "+Inf"
				if j < len(wal.FsyncDurationBoundsUS) {
					upper = strconv.FormatInt(wal.FsyncDurationBoundsUS[j], 10)
				}
				metrics.RecordCounterMetric(ctx, clampUint64ToInt64(count), metrics.CounterOpt{
					PkgName: storemetrics.PkgName, MetricName: "statestore_wal_stripe_fsync_total",
					Description: "WAL syncs by stripe and noncumulative duration bucket",
					Tags:        map[string]any{"stripe": strconv.Itoa(i), "upper_us": upper},
				})
			}
			var prev wal.Stats
			if i < len(previous) {
				prev = previous[i]
			}
			flushStripeMetrics(ctx, i, open, stripes[i], prev, peak)
		}
		flushWALFsyncBuckets(ctx, buckets, m.walFsyncPrep)
	}
	if open {
		if !dataDiskKnown && n.cfg.DataDir != "" {
			dataFree, dataTotal := n.probeDiskSpaceForPath(n.cfg.DataDir)
			dataDiskFreeBytes = clampUint64ToInt64(dataFree)
			dataDiskTotalBytes = clampUint64ToInt64(dataTotal)
		}
		if !walDiskKnown && n.cfg.WALFS == nil {
			free, total := n.walDiskSpaceFallback()
			walDiskFreeBytes = clampUint64ToInt64(free)
			walDiskTotalBytes = clampUint64ToInt64(total)
		}
	}
	gauge(metrics.GaugeStatestoreWALBytes, walBytes, nil)
	gauge(metrics.GaugeStatestoreWALPendingBytes, walPendingBytes, nil)
	gauge(metrics.GaugeStatestoreWALFsyncLastUS, walFsyncLastUS, nil)
	gauge(metrics.GaugeStatestoreWALFsyncMaxUS, walFsyncMaxUS, nil)
	gauge(metrics.GaugeStatestoreWALSegments, activeSegs, map[string]any{"state": "active"})
	gauge(metrics.GaugeStatestoreWALSegments, sealedSegs, map[string]any{"state": "sealed"})
	gauge(metrics.GaugeStatestoreWALHalted, walHalted, nil)
	gauge(metrics.GaugeStatestoreWALAutoSyncShards, walAutoSync, nil)
	walTags := map[string]any{"volume": "wal"}
	dataTags := map[string]any{"volume": "data"}
	gauge(metrics.GaugeStatestoreDiskFreeBytes, walDiskFreeBytes, walTags)
	gauge(metrics.GaugeStatestoreDiskTotalBytes, walDiskTotalBytes, walTags)
	gauge(metrics.GaugeStatestoreDiskFull, walDiskFull, walTags)
	gauge(metrics.GaugeStatestoreDiskFreeBytes, dataDiskFreeBytes, dataTags)
	gauge(metrics.GaugeStatestoreDiskTotalBytes, dataDiskTotalBytes, dataTags)
	gauge(metrics.GaugeStatestoreDiskFull, dataDiskFull, dataTags)
	counter(metrics.IncrStatestoreWALBytesWrittenCounter, rawDelta, map[string]any{"kind": "raw"})
	counter(metrics.IncrStatestoreWALBytesWrittenCounter, diskDelta, map[string]any{"kind": "disk"})
	counter(metrics.IncrStatestoreWALBatchesCounter, lz4Delta, map[string]any{"compression": "lz4"})
	counter(metrics.IncrStatestoreWALBatchesCounter, rawBatDelta, map[string]any{"compression": "raw"})
	counter(metrics.IncrStatestoreWALReclaimedSegmentsCounter, reclaimedDelta, nil)
	counter(metrics.IncrStatestoreWALErrorsCounter, fsyncErrDelta, map[string]any{"op": "fsync"})
	counter(metrics.IncrStatestoreWALErrorsCounter, writeErrDelta, map[string]any{"op": "write"})
	counter(metrics.IncrStatestoreWALErrorsCounter, rotateErrDelta, map[string]any{"op": "rotate"})
	counter(metrics.IncrStatestoreWALErrorsCounter, ckptErrDelta, map[string]any{"op": "checkpoint"})
	counter(metrics.IncrStatestoreWALErrorsCounter, reclaimErrDelta, map[string]any{"op": "reclaim"})
	counter(metrics.IncrStatestoreWALErrorsCounter, forgetErrDelta, map[string]any{"op": "forget"})
}

// flushStripeMetrics uses separate names so queries that sum node metrics
// do not count each record twice.
func flushStripeMetrics(ctx context.Context, index int, open bool, st, prev wal.Stats, peak int64) {
	tags := map[string]any{"stripe": strconv.Itoa(index)}
	gauge := func(name, description string, value int64) {
		if !open {
			value = 0
		}
		metrics.RecordGaugeMetric(ctx, value, metrics.GaugeOpt{
			PkgName: storemetrics.PkgName, MetricName: "statestore_wal_stripe_" + name, Description: description, Tags: tags,
		})
	}
	counter := func(name, description string, delta int64) {
		if delta <= 0 {
			return
		}
		metrics.RecordCounterMetric(ctx, delta, metrics.CounterOpt{
			PkgName: storemetrics.PkgName, MetricName: "statestore_wal_stripe_" + name, Description: description, Tags: tags,
		})
	}
	var halted int64
	if st.Halted {
		halted = 1
	}
	gauge("halted", "WAL stripe halted due to an I/O failure", halted)
	gauge("pending_bytes", "Bytes pending on the WAL stripe", int64(st.PendingBytes))
	gauge("fsync_max_us", "Maximum WAL stripe sync duration in the last interval in microseconds", peak)
	counter("records_total", "Records written to the WAL stripe", st.RecordsWritten-prev.RecordsWritten)
	counter("batches_total", "Batches written to the WAL stripe", st.BatchesWritten-prev.BatchesWritten)
	counter("raw_bytes_total", "Raw bytes written to the WAL stripe", st.RawBytesWritten-prev.RawBytesWritten)
	counter("disk_bytes_total", "Frame bytes written to the WAL stripe", st.DiskBytesWritten-prev.DiskBytesWritten)
}

func (n *Node) flushTransportMetrics(
	ctx context.Context,
	open bool,
	gauge func(func(context.Context, int64, metrics.GaugeOpt), int64, map[string]any),
	counter func(func(context.Context, int64, metrics.CounterOpt), int64, map[string]any),
) {
	tp, ok := n.transport.(transportMetricsProvider)
	if !ok {
		return
	}
	var (
		conns         int64
		ctrlSlots     int64
		replSlots     int64
		coordSlots    int64
		bulkSlots     int64
		rbSlots       int64
		bulkRecvBytes int64
		bulkRecvLimit int64
	)
	if open {
		snap := tp.MetricsSnapshot()
		conns = snap.Connections
		ctrlSlots = int64(snap.ControlSlotsInUse)
		replSlots = int64(snap.ReplSlotsInUse)
		coordSlots = int64(snap.CoordSlotsInUse)
		bulkSlots = int64(snap.BulkSlotsInUse)
		rbSlots = int64(snap.ReplBulkSlotsInUse)
		bulkRecvBytes = snap.BulkRecvBytesUsed
		bulkRecvLimit = snap.BulkRecvBytesLimit
	}
	deltas := tp.DrainMetricDeltas()

	gauge(metrics.GaugeStatestoreRPCConnections, conns, nil)
	gauge(metrics.GaugeStatestoreTransportHandlerSlotsInUse, ctrlSlots, map[string]any{"lane": "control"})
	gauge(metrics.GaugeStatestoreTransportHandlerSlotsInUse, replSlots, map[string]any{"lane": "repl"})
	gauge(metrics.GaugeStatestoreTransportHandlerSlotsInUse, coordSlots, map[string]any{"lane": "coord"})
	gauge(metrics.GaugeStatestoreTransportHandlerSlotsInUse, bulkSlots, map[string]any{"lane": "bulk"})
	gauge(metrics.GaugeStatestoreTransportHandlerSlotsInUse, rbSlots, map[string]any{"lane": "repl_bulk"})
	gauge(metrics.GaugeStatestoreTransportBulkRecvBytes, bulkRecvBytes, nil)
	gauge(metrics.GaugeStatestoreTransportBulkRecvLimitBytes, bulkRecvLimit, nil)

	counter(metrics.IncrStatestoreRPCSentBytesCounter, deltas.SentBytes, nil)
	counter(metrics.IncrStatestoreRPCReceivedBytesCounter, deltas.ReceivedBytes, nil)
	counter(metrics.IncrStatestoreTransportDialsCounter, deltas.DialsOK, map[string]any{"result": "ok"})
	counter(metrics.IncrStatestoreTransportDialsCounter, deltas.DialsFailed, map[string]any{"result": "failed"})
	counter(metrics.IncrStatestoreTransportDialsCounter, deltas.DialsCanceled, map[string]any{"result": "canceled"})
	counter(metrics.IncrStatestoreTransportDialsCounter, deltas.DialsAuthFailed, map[string]any{"result": "auth_failed"})
	counter(metrics.IncrStatestoreTransportCancelFramesCounter, deltas.CancelFramesSent, map[string]any{"direction": "sent"})
	counter(metrics.IncrStatestoreTransportCancelFramesCounter, deltas.CancelFramesRecv, map[string]any{"direction": "received"})
	counter(metrics.IncrStatestoreTransportAcceptErrorsCounter, deltas.AcceptErrors, nil)
	counter(metrics.IncrStatestoreTransportStreamErrorsCounter, deltas.StreamErrors, nil)
	for lane := range tcp.OverloadLaneCount {
		for reason := range tcp.OverloadReasonCount {
			counter(metrics.IncrStatestoreTransportOverloadsCounter, deltas.OverloadedByLaneReason[lane][reason], map[string]any{
				"lane":   tcp.OverloadLaneNames[lane],
				"reason": tcp.OverloadReasonNames[reason],
			})
		}
	}
	if deltas.Overloaded > 0 {
		counter(metrics.IncrStatestoreRejectionsCounter, deltas.Overloaded, map[string]any{
			"shard_kind": "transport",
			"reason":     rejectionReasonNames[rejOverloaded],
		})
	}
}

var coldFlushReasons = [...]string{"age", "pressure", "wal_budget", "restart", "other"}
var liveRunAges = [...]string{"0_5m", "5m_1h", "1h_6h", "6h_24h", "1d_7d", "7d_30d", "30d_90d", "90d_365d", "over_365d"}
var runDeleteAges = [...]string{"0_1s", "1_10s", "10_60s", "1_5m", "5_15m", "15_60m", "1_24h", "over_24h"}

type coldReclaimCounters struct {
	copiedBytes uint64
	aborts      uint64
	flushBytes  [len(coldFlushReasons)]uint64
	deleteAges  [len(runDeleteAges)]uint64
}

func (n *Node) flushShardAndStorageMetrics(
	ctx context.Context,
	open bool,
	gauge func(func(context.Context, int64, metrics.GaugeOpt), int64, map[string]any),
	counter func(func(context.Context, int64, metrics.CounterOpt), int64, map[string]any),
) {
	m := &n.metrics

	// Snapshot mounted shards without locking n.mu during engine/replica calls.
	n.mu.RLock()
	closed := n.closed
	replicas := make([]*mountedShard, 0, len(n.replicas))
	byID := make(map[uint32]*mountedShard, len(n.replicas))
	for id, ms := range n.replicas {
		replicas = append(replicas, ms)
		byID[id] = ms
	}
	n.mu.RUnlock()

	var (
		liveRunRecords                int64
		liveByAge                     engine.LiveRunCensus
		runIndexLive                  int64
		runIndexTombstones            int64
		runIndexCapacity              int64
		runIndexBytes                 int64
		runIndexBudgetBytes           int64
		runIndexBudgetUsedBytes       int64
		runIndexOverdraftBytes        int64
		runIndexSoftPressure          int64
		runIndexSoftRejectsDelta      int64
		runIndexReplayOverdraftsDelta int64
		runIndexReplOverdraftBytes    int64
		runIndexReplOverdraftsDelta   int64
		runIndexMaxSprigFillPermille  int64
		earlyTombEvictionsDelta       int64
		hotSlabBytes                  int64
		hotSlabCapacityBytes          int64
		hotSlabFreeSlabs              int64
		runArenaOverLimitBytes        int64
		queueArenaOverLimitBytes      int64
		coldDiskBytes                 int64
		coldLiveBytes                 int64
		coldNonliveBytes              int64
		coldDefragEligibleBlocks      int64
		coldDefragZeroLiveBlocks      int64
		coldEligibleNonliveBytes      int64
		coldOldestEligibleSeconds     int64
		coldCopiedBytesDelta          int64
		coldAbortsDelta               int64
		coldFlushBytesByReason        [len(coldFlushReasons)]int64
		runDeleteAgeDelta             [len(runDeleteAges)]int64
		jumboDiskBytes                int64
		coldBlocksAlloc               int64
		coldBlocksJumbo               int64
		coldBlocksFree                int64
		coldReadsDelta                int64
		coldReadErrsDelta             int64
		coldFlushesDelta              int64
		coldWriteErrsDelta            int64
		coldFlushBytes                int64
		coldDefragsDelta              int64
		coldDefragErrsDelta           int64
		coldHalted                    bool
		coldReadOKBuckets             [16]uint64
		coldReadErrBuckets            [16]uint64
		coldFlushBuckets              [14]uint64
		coldDefragBuckets             [14]uint64

		tableVersion             int64
		degraded                 bool
		underReplicated          [shardKindCount]int64
		singleCopy               [shardKindCount]int64
		keptData                 [shardKindCount]int64
		primariesNotOpen         [shardKindCount]int64
		applyStalled             [shardKindCount]int64
		lagLSNMax                [shardKindCount]int64
		lagBytesMax              [shardKindCount]int64
		catchupPacingActive      [shardKindCount]int64
		pacingHorizon            [shardKindCount]time.Duration
		pacingInterval           [shardKindCount]time.Duration
		pacingMinInterval        [shardKindCount]time.Duration
		tombstoneDepth           int64
		replBudgetUsed           int64
		replBudgetLimit          int64
		minLeaseRemainingMS      int64
		admissionDiskFullDelta   int64
		admissionWALPendingDelta int64
	)

	shardCounts := make(map[nodeShardGaugeKey]int64, len(baseNodeShardGaugeKeys))
	for _, k := range baseNodeShardGaugeKeys {
		shardCounts[k] = 0
	}

	if open && !closed {
		tombstoneDepth = n.tombstoneQueueDepth()
		minLeaseRemainingMS = n.minPrimaryLeaseRemainingMS()
		if n.replByteBudget != nil {
			replBudgetUsed = n.replByteBudget.UsedBytes()
			replBudgetLimit = n.replByteBudget.Limit()
		}
		if n.WALHalted() {
			degraded = true
		}

		tbl := n.currentTable()
		if tbl != nil {
			tableVersion = int64(tbl.Version)
			if nr, ok := tbl.Node(n.cfg.NodeID); ok && nr.Degraded {
				degraded = true
			}
			for _, sr := range tbl.ShardsForNode(n.cfg.NodeID) {
				kIdx := shardKindIndex(sr.Kind)
				kindName := shardKindNames[kIdx]
				ms := byID[sr.ShardID]
				role := "follower"
				mode := "unmounted"
				if ms != nil && ms.replica != nil {
					mode = ms.replica.Mode().String()
				}
				if sr.Primary == n.cfg.NodeID {
					role = "primary"
					if tbl.RF > 0 && len(sr.InSync) < tbl.RF {
						underReplicated[kIdx]++
					}
					if tbl.RF > 1 && len(sr.InSync) == 1 {
						singleCopy[kIdx]++
					}
					if ms == nil || ms.replica == nil || !ms.replica.IsOpen() {
						primariesNotOpen[kIdx]++
					}
				}
				shardCounts[nodeShardGaugeKey{
					shardKind: kindName,
					role:      role,
					mode:      mode,
				}]++
			}
		} else {
			for _, ms := range replicas {
				kIdx := shardKindIndex(ms.kind)
				kindName := shardKindNames[kIdx]
				mode := ModeInit.String()
				role := "follower"
				if ms.replica != nil {
					mode = ms.replica.Mode().String()
					if ms.replica.Mode() == ModePrimary {
						role = "primary"
						if !ms.replica.IsOpen() {
							primariesNotOpen[kIdx]++
						}
					}
				}
				shardCounts[nodeShardGaugeKey{
					shardKind: kindName,
					role:      role,
					mode:      mode,
				}]++
			}
		}
	}

	if !closed {
		type runShardSnap struct {
			shardID            uint32
			coldStats          cold.StoreStats
			reclaim            coldReclaimCounters
			earlyTombEvictions uint64
		}
		type admissionSnap struct {
			shardID    uint32
			diskFull   uint64
			walPending uint64
		}
		runSnaps := make([]runShardSnap, 0, len(replicas))
		admissionSnaps := make([]admissionSnap, 0, len(replicas))

		for _, ms := range replicas {
			if rt := mountedShardRuntime(ms); rt != nil {
				df, wp := rt.AdmissionRejectCounts()
				admissionSnaps = append(admissionSnaps, admissionSnap{
					shardID:    ms.shardID,
					diskFull:   df,
					walPending: wp,
				})
				if open && rt.KeptData() != nil {
					keptData[shardKindIndex(ms.kind)]++
				}
			}
			if open && ms.replica != nil {
				if stats := ms.replica.CatchupPacingStats(); stats.Active {
					k := shardKindIndex(ms.kind)
					catchupPacingActive[k]++
					pacingHorizon[k] = max(pacingHorizon[k], stats.ReservationHorizon)
					pacingInterval[k] = max(pacingInterval[k], stats.Interval)
					pacingMinInterval[k] = max(pacingMinInterval[k], stats.MinInterval)
				}
			}
			if open {
				runOver, queueOver := mountedShardArenaOverLimitBytes(ms)
				runArenaOverLimitBytes += runOver
				queueArenaOverLimitBytes += queueOver
			}
			if ms.eng != nil {
				cs := ms.eng.ColdStats()
				flush := ms.eng.ColdFlushBytes()
				ist := ms.eng.IndexStats()
				runSnaps = append(runSnaps, runShardSnap{
					shardID:   ms.shardID,
					coldStats: cs,
					reclaim: coldReclaimCounters{
						copiedBytes: cs.DefragCopiedBytes,
						aborts:      cs.DefragAborts,
						flushBytes:  [...]uint64{flush.Age, flush.Pressure, flush.WALBudget, flush.Restart, flush.Other},
						deleteAges:  ms.eng.RunAgeAtDeleteHistogram(),
					},
					earlyTombEvictions: ist.EarlyTombEvictions,
				})
				durBuckets := ms.eng.DrainColdOpDurations()
				for i := range coldReadOKBuckets {
					coldReadOKBuckets[i] += durBuckets.ReadOK[i]
					coldReadErrBuckets[i] += durBuckets.ReadErr[i]
				}
				for i := range coldFlushBuckets {
					coldFlushBuckets[i] += durBuckets.Flush[i]
					coldDefragBuckets[i] += durBuckets.Defrag[i]
				}

				if open {
					if cs.Halted {
						coldHalted = true
						degraded = true
					}
					liveRunRecords += ist.LiveRuns
					if ms.replica != nil && ms.replica.Mode() == ModePrimary && ms.replica.IsOpen() {
						c := ms.eng.LiveRunCensus()
						for i := range c.Runs {
							liveByAge.Runs[i] += c.Runs[i]
							liveByAge.Bytes[i] += c.Bytes[i]
						}
					}
					runIndexLive += ist.LiveRuns
					runIndexTombstones += ist.Tombstones
					runIndexCapacity += ist.Capacity
					runIndexBytes += ist.AllocatedBytes
					permille := int64(math.Round(ist.MaxSprigFillRatio * 1000))
					if permille < 0 {
						permille = 0
					} else if permille > 1000 {
						permille = 1000
					}
					if permille > runIndexMaxSprigFillPermille {
						runIndexMaxSprigFillPermille = permille
					}

					ss := ms.eng.SlabStats()
					hotSlabBytes += ss.AllocatedBytes
					hotSlabCapacityBytes += int64(ss.TotalSlabs) * engine.SlabSize
					hotSlabFreeSlabs += int64(ss.FreeSlabs)

					coldDiskBytes += cs.AllocatedColdBlocks * cold.BlockSize
					coldLiveBytes += cs.LiveBytes
					coldNonliveBytes += cs.NonliveBytes
					coldDefragEligibleBlocks += cs.DefragEligibleBlocks
					coldDefragZeroLiveBlocks += cs.DefragZeroLiveBlocks
					coldEligibleNonliveBytes += cs.DefragEligibleNonliveBytes
					coldOldestEligibleSeconds = max(coldOldestEligibleSeconds, cs.DefragOldestEligibleSeconds)
					jumboDiskBytes += cs.AllocatedJumboBlocks * cold.BlockSize
					coldBlocksAlloc += cs.AllocatedColdBlocks
					coldBlocksJumbo += cs.AllocatedJumboBlocks
					coldBlocksFree += cs.FreeBlocks
				}
			}
			if !open {
				continue
			}

			if ms.replica != nil && ms.replica.storeUnhealthy() != nil {
				degraded = true
			}
			if ms.replica != nil && ms.replica.ApplyStalled() {
				applyStalled[shardKindIndex(ms.kind)]++
			}

			// Collect follower replication lag across shards led by this node.
			if ms.replica != nil && ms.replica.Mode() == ModePrimary {
				if rep := ms.replica.Replicator(); rep != nil {
					kIdx := shardKindIndex(ms.kind)
					var tailStats TailStats
					if tail := ms.replica.Tail(); tail != nil {
						tailStats = tail.Stats()
					}
					peers := rep.PeerDebugStats()
					for _, p := range peers {
						if !p.InSync && !p.Expanding {
							continue
						}
						var lagLSN int64
						if p.LagLSN >= math.MaxInt64 {
							lagLSN = math.MaxInt64
						} else {
							lagLSN = int64(p.LagLSN)
						}
						lagBytes := estimateLagBytes(p.AckedLSN, p.LagLSN, tailStats)
						if lagLSN > lagLSNMax[kIdx] {
							lagLSNMax[kIdx] = lagLSN
						}
						if lagBytes > lagBytesMax[kIdx] {
							lagBytesMax[kIdx] = lagBytes
						}
						if m.replLagLSNPrep[kIdx] != nil {
							m.replLagLSNPrep[kIdx].Record(ctx, lagLSN)
						}
						if m.replLagBytesPrep[kIdx] != nil {
							m.replLagBytesPrep[kIdx].Record(ctx, lagBytes)
						}
					}
				}
			}
		}

		// lock flushMu only while computing and updating per-shard counter delta
		// baselines (never across engine stats, peer stats, or OTel recording).
		// Runs even when open is false so final deltas flush on shutdown.
		m.flushMu.Lock()
		if m.prevColdPreads == nil {
			m.prevColdPreads = make(map[uint32]int64, len(runSnaps))
			m.prevColdPwrites = make(map[uint32]int64, len(runSnaps))
			m.prevColdWriteBytes = make(map[uint32]int64, len(runSnaps))
			m.prevColdDefragged = make(map[uint32]int64, len(runSnaps))
			m.prevColdReadErrors = make(map[uint32]uint64, len(runSnaps))
			m.prevColdWriteErrors = make(map[uint32]uint64, len(runSnaps))
			m.prevColdDefragErrors = make(map[uint32]uint64, len(runSnaps))
			m.prevEarlyTombEvictions = make(map[uint32]uint64, len(runSnaps))
		}
		if m.prevColdReclaim == nil {
			m.prevColdReclaim = make(map[uint32]coldReclaimCounters, len(runSnaps))
		}
		mountedRunIDs := make(map[uint32]struct{}, len(runSnaps))
		for _, snap := range runSnaps {
			mountedRunIDs[snap.shardID] = struct{}{}
			cs := snap.coldStats
			prev := m.prevColdReclaim[snap.shardID]
			coldCopiedBytesDelta += uint64Delta(snap.reclaim.copiedBytes, prev.copiedBytes)
			coldAbortsDelta += uint64Delta(snap.reclaim.aborts, prev.aborts)
			for i, count := range snap.reclaim.flushBytes {
				coldFlushBytesByReason[i] += uint64Delta(count, prev.flushBytes[i])
			}
			for i, count := range snap.reclaim.deleteAges {
				runDeleteAgeDelta[i] += uint64Delta(count, prev.deleteAges[i])
			}
			m.prevColdReclaim[snap.shardID] = snap.reclaim
			if prev, ok := m.prevColdPreads[snap.shardID]; ok && cs.PreadCount >= prev {
				coldReadsDelta += cs.PreadCount - prev
			} else {
				coldReadsDelta += cs.PreadCount
			}
			if prev, ok := m.prevColdPwrites[snap.shardID]; ok && cs.PwriteCount >= prev {
				coldFlushesDelta += cs.PwriteCount - prev
			} else {
				coldFlushesDelta += cs.PwriteCount
			}
			if prev, ok := m.prevColdWriteBytes[snap.shardID]; ok && cs.BytesWritten >= prev {
				coldFlushBytes += cs.BytesWritten - prev
			} else {
				coldFlushBytes += cs.BytesWritten
			}
			if prev, ok := m.prevColdDefragged[snap.shardID]; ok && cs.DefraggedBlocks >= prev {
				coldDefragsDelta += cs.DefraggedBlocks - prev
			} else {
				coldDefragsDelta += cs.DefraggedBlocks
			}
			if prev, ok := m.prevColdReadErrors[snap.shardID]; ok {
				coldReadErrsDelta += uint64Delta(cs.ReadErrors, prev)
			} else {
				coldReadErrsDelta += clampUint64ToInt64(cs.ReadErrors)
			}
			if prev, ok := m.prevColdWriteErrors[snap.shardID]; ok {
				coldWriteErrsDelta += uint64Delta(cs.WriteErrors, prev)
			} else {
				coldWriteErrsDelta += clampUint64ToInt64(cs.WriteErrors)
			}
			if prev, ok := m.prevColdDefragErrors[snap.shardID]; ok {
				coldDefragErrsDelta += uint64Delta(cs.DefragErrors, prev)
			} else {
				coldDefragErrsDelta += clampUint64ToInt64(cs.DefragErrors)
			}
			if prev, ok := m.prevEarlyTombEvictions[snap.shardID]; ok && snap.earlyTombEvictions >= prev {
				earlyTombEvictionsDelta += int64(snap.earlyTombEvictions - prev)
			} else {
				earlyTombEvictionsDelta += int64(snap.earlyTombEvictions)
			}
			m.prevColdPreads[snap.shardID] = cs.PreadCount
			m.prevColdPwrites[snap.shardID] = cs.PwriteCount
			m.prevColdWriteBytes[snap.shardID] = cs.BytesWritten
			m.prevColdDefragged[snap.shardID] = cs.DefraggedBlocks
			m.prevColdReadErrors[snap.shardID] = cs.ReadErrors
			m.prevColdWriteErrors[snap.shardID] = cs.WriteErrors
			m.prevColdDefragErrors[snap.shardID] = cs.DefragErrors
			m.prevEarlyTombEvictions[snap.shardID] = snap.earlyTombEvictions
		}
		for sid := range m.prevColdPreads {
			if _, ok := mountedRunIDs[sid]; !ok {
				delete(m.prevColdReclaim, sid)
				delete(m.prevColdPreads, sid)
				delete(m.prevColdPwrites, sid)
				delete(m.prevColdWriteBytes, sid)
				delete(m.prevColdDefragged, sid)
				delete(m.prevColdReadErrors, sid)
				delete(m.prevColdWriteErrors, sid)
				delete(m.prevColdDefragErrors, sid)
				delete(m.prevEarlyTombEvictions, sid)
			}
		}
		if m.prevAdmissionDiskFull == nil {
			m.prevAdmissionDiskFull = make(map[uint32]uint64, len(admissionSnaps))
			m.prevAdmissionWALPending = make(map[uint32]uint64, len(admissionSnaps))
		}
		mountedAdmissionIDs := make(map[uint32]struct{}, len(admissionSnaps))
		for _, snap := range admissionSnaps {
			mountedAdmissionIDs[snap.shardID] = struct{}{}
			if prev, ok := m.prevAdmissionDiskFull[snap.shardID]; ok {
				admissionDiskFullDelta += uint64Delta(snap.diskFull, prev)
			} else {
				admissionDiskFullDelta += clampUint64ToInt64(snap.diskFull)
			}
			if prev, ok := m.prevAdmissionWALPending[snap.shardID]; ok {
				admissionWALPendingDelta += uint64Delta(snap.walPending, prev)
			} else {
				admissionWALPendingDelta += clampUint64ToInt64(snap.walPending)
			}
			m.prevAdmissionDiskFull[snap.shardID] = snap.diskFull
			m.prevAdmissionWALPending[snap.shardID] = snap.walPending
		}
		for sid := range m.prevAdmissionDiskFull {
			if _, ok := mountedAdmissionIDs[sid]; !ok {
				delete(m.prevAdmissionDiskFull, sid)
				delete(m.prevAdmissionWALPending, sid)
			}
		}
		m.flushMu.Unlock()
	}

	// Track emitted shard gauge label combinations so removed roles/modes zero cleanly.
	m.flushMu.Lock()
	if m.emittedShardKeys == nil {
		m.emittedShardKeys = make(map[nodeShardGaugeKey]struct{}, len(shardCounts))
	}
	for k := range m.emittedShardKeys {
		if _, ok := shardCounts[k]; !ok {
			shardCounts[k] = 0
		}
	}
	for k := range shardCounts {
		m.emittedShardKeys[k] = struct{}{}
	}
	m.flushMu.Unlock()

	for k, v := range shardCounts {
		gauge(metrics.GaugeStatestoreShards, v, map[string]any{
			"shard_kind": k.shardKind,
			"role":       k.role,
			"mode":       k.mode,
		})
	}
	for k := range shardKindCount {
		tags := map[string]any{"shard_kind": shardKindNames[k]}
		gauge(metrics.GaugeStatestoreShardsUnderReplicated, underReplicated[k], tags)
		gauge(metrics.GaugeStatestoreShardsSingleCopy, singleCopy[k], tags)
		gauge(metrics.GaugeStatestoreShardsKeptData, keptData[k], tags)
		gauge(metrics.GaugeStatestorePrimariesNotOpen, primariesNotOpen[k], tags)
		gauge(metrics.GaugeStatestoreShardsApplyStalled, applyStalled[k], tags)
		gauge(metrics.GaugeStatestoreReplicationLagLSNMax, lagLSNMax[k], tags)
		gauge(metrics.GaugeStatestoreReplicationLagBytesMax, lagBytesMax[k], tags)
		gauge(metrics.GaugeStatestoreCatchupPacingReservationHorizon, pacingHorizon[k].Microseconds(), tags)
		gauge(metrics.GaugeStatestoreCatchupPacingInterval, pacingInterval[k].Microseconds(), tags)
		gauge(metrics.GaugeStatestoreCatchupPacingMinInterval, pacingMinInterval[k].Microseconds(), tags)
		gauge(metrics.GaugeStatestoreCatchupPacingActiveShards, catchupPacingActive[k], tags)
		counter(metrics.IncrStatestoreCatchupPacingReservationsCounter, m.catchupPacingReservations[k].Swap(0), tags)
		counter(metrics.IncrStatestoreCatchupPacingSaturatedCounter, m.catchupPacingSaturated[k].Swap(0), tags)
		counter(metrics.IncrStatestoreCatchupPacingWaitsCounter, m.catchupPacingWaits[k].Swap(0), tags)
	}
	var degradedVal int64
	if degraded {
		degradedVal = 1
	}
	gauge(metrics.GaugeStatestoreNodeDegraded, degradedVal, nil)
	gauge(metrics.GaugeStatestoreTableVersion, tableVersion, nil)
	gauge(metrics.GaugeStatestoreTombstoneOutboxDepth, tombstoneDepth, nil)
	gauge(metrics.GaugeStatestoreReplByteBudgetUsedBytes, replBudgetUsed, nil)
	gauge(metrics.GaugeStatestoreReplByteBudgetLimitBytes, replBudgetLimit, nil)
	gauge(metrics.GaugeStatestoreLeaseMinRemainingMS, minLeaseRemainingMS, nil)
	counter(metrics.IncrStatestoreWriteAdmissionRejected, admissionDiskFullDelta, map[string]any{"reason": "disk_full"})
	counter(metrics.IncrStatestoreWriteAdmissionRejected, admissionWALPendingDelta, map[string]any{"reason": "wal_pending"})

	if n.runIndexBudget != nil {
		if open && !closed {
			runIndexBudgetBytes = n.runIndexBudget.LimitBytes()
			runIndexBudgetUsedBytes = n.runIndexBudget.UsedBytes()
			runIndexOverdraftBytes = n.runIndexBudget.OverdraftBytes()
			runIndexReplOverdraftBytes = n.runIndexBudget.ReplicatedApplyOverdraftBytes()
			if n.runIndexBudget.SoftPressure() {
				runIndexSoftPressure = 1
			}
		}
		curSoftRejects := n.runIndexBudget.SoftRejects()
		curReplayOverdrafts := n.runIndexBudget.ReplayOverdrafts()
		curReplOverdrafts := n.runIndexBudget.ReplicatedApplyOverdrafts()
		m.flushMu.Lock()
		if curSoftRejects >= m.prevRunIndexSoftRejects {
			runIndexSoftRejectsDelta = int64(curSoftRejects - m.prevRunIndexSoftRejects)
		} else {
			runIndexSoftRejectsDelta = int64(curSoftRejects)
		}
		m.prevRunIndexSoftRejects = curSoftRejects
		runIndexReplayOverdraftsDelta = uint64Delta(curReplayOverdrafts, m.prevRunIndexReplayOverdrafts)
		m.prevRunIndexReplayOverdrafts = curReplayOverdrafts
		runIndexReplOverdraftsDelta = uint64Delta(curReplOverdrafts, m.prevRunIndexReplicatedOvers)
		m.prevRunIndexReplicatedOvers = curReplOverdrafts
		m.flushMu.Unlock()
	}

	// Storage engine, RunIndex, hot slab, and cold tier gauges/counters.
	gauge(metrics.GaugeStatestoreLiveRecords, liveRunRecords, map[string]any{"tier": "all", "shard_kind": "run"})
	for i, age := range liveRunAges {
		tags := map[string]any{"age": age}
		gauge(metrics.GaugeStatestoreRunLiveByAge, liveByAge.Runs[i], tags)
		gauge(metrics.GaugeStatestoreRunLiveBytesByAge, liveByAge.Bytes[i], tags)
	}
	gauge(metrics.GaugeStatestoreRunIndexEntries, runIndexLive, map[string]any{"state": "live"})
	gauge(metrics.GaugeStatestoreRunIndexEntries, runIndexTombstones, map[string]any{"state": "tombstone"})
	gauge(metrics.GaugeStatestoreRunIndexCapacity, runIndexCapacity, nil)
	gauge(metrics.GaugeStatestoreRunIndexBytes, runIndexBytes, nil)
	gauge(metrics.GaugeStatestoreRunIndexBudgetUsedBytes, runIndexBudgetUsedBytes, nil)
	gauge(metrics.GaugeStatestoreRunIndexBudgetBytes, runIndexBudgetBytes, nil)
	gauge(metrics.GaugeStatestoreRunIndexOverdraftBytes, runIndexOverdraftBytes, nil)
	gauge(metrics.GaugeStatestoreRunIndexSoftPressure, runIndexSoftPressure, nil)
	gauge(metrics.GaugeStatestoreRunIndexMaxSprigFillPermille, runIndexMaxSprigFillPermille, nil)
	counter(metrics.IncrStatestoreRunIndexEarlyTombEvictionsCounter, earlyTombEvictionsDelta, nil)
	counter(metrics.IncrStatestoreRunIndexSoftRejectsCounter, runIndexSoftRejectsDelta, nil)
	counter(metrics.IncrStatestoreRunIndexReplayOverdraftsCounter, runIndexReplayOverdraftsDelta, nil)
	gauge(metrics.GaugeStatestoreRunIndexReplicatedApplyOverdraftBytes, runIndexReplOverdraftBytes, nil)
	counter(metrics.IncrStatestoreRunIndexReplicatedApplyOverdraftsCounter, runIndexReplOverdraftsDelta, nil)
	gauge(metrics.GaugeStatestoreHotSlabBytes, hotSlabBytes, map[string]any{"shard_kind": "run"})
	gauge(metrics.GaugeStatestoreHotSlabCapacityBytes, hotSlabCapacityBytes, map[string]any{"shard_kind": "run"})
	gauge(metrics.GaugeStatestoreHotSlabFreeSlabs, hotSlabFreeSlabs, nil)
	gauge(metrics.GaugeStatestoreArenaOverLimitBytes, runArenaOverLimitBytes, map[string]any{"kind": "run"})
	gauge(metrics.GaugeStatestoreArenaOverLimitBytes, queueArenaOverLimitBytes, map[string]any{"kind": "queue"})
	gauge(metrics.GaugeStatestoreColdLiveBytes, coldLiveBytes, nil)
	gauge(metrics.GaugeStatestoreColdNonliveBytes, coldNonliveBytes, nil)
	gauge(metrics.GaugeStatestoreColdDefragEligibleBlocks, coldDefragEligibleBlocks, nil)
	gauge(metrics.GaugeStatestoreColdDefragZeroLiveBlocks, coldDefragZeroLiveBlocks, nil)
	gauge(metrics.GaugeStatestoreColdDefragEligibleNonliveBytes, coldEligibleNonliveBytes, nil)
	gauge(metrics.GaugeStatestoreColdDefragOldestEligibleSeconds, coldOldestEligibleSeconds, nil)
	gauge(metrics.GaugeStatestoreColdDiskBytes, coldDiskBytes, map[string]any{"block_kind": "cold"})
	gauge(metrics.GaugeStatestoreColdDiskBytes, jumboDiskBytes, map[string]any{"block_kind": "jumbo"})
	gauge(metrics.GaugeStatestoreColdBlocks, coldBlocksAlloc, map[string]any{"state": "allocated"})
	gauge(metrics.GaugeStatestoreColdBlocks, coldBlocksJumbo, map[string]any{"state": "jumbo"})
	gauge(metrics.GaugeStatestoreColdBlocks, coldBlocksFree, map[string]any{"state": "free"})
	var coldHaltedVal int64
	if open && !closed && coldHalted {
		coldHaltedVal = 1
	}
	gauge(metrics.GaugeStatestoreColdHalted, coldHaltedVal, nil)
	counter(metrics.IncrStatestoreColdReadsCounter, coldReadsDelta, map[string]any{"result": "ok"})
	counter(metrics.IncrStatestoreColdReadsCounter, coldReadErrsDelta, map[string]any{"result": "err"})
	counter(metrics.IncrStatestoreColdFlushesCounter, coldFlushesDelta, map[string]any{"result": "ok"})
	counter(metrics.IncrStatestoreColdFlushesCounter, coldWriteErrsDelta, map[string]any{"result": "err"})
	counter(metrics.IncrStatestoreColdFlushBytesCounter, coldFlushBytes, nil)
	for i, count := range coldFlushBytesByReason {
		if count > 0 {
			counter(metrics.IncrStatestoreColdRunFlushBytesCounter, count, map[string]any{"reason": coldFlushReasons[i]})
		}
	}
	for i, count := range runDeleteAgeDelta {
		if count > 0 {
			counter(metrics.IncrStatestoreRunAgeAtDeleteCounter, count, map[string]any{"age": runDeleteAges[i]})
		}
	}
	counter(metrics.IncrStatestoreColdDefragRecycledBytesCounter, coldDefragsDelta*cold.BlockSize, nil)
	counter(metrics.IncrStatestoreColdDefragCopiedBytesCounter, coldCopiedBytesDelta, nil)
	counter(metrics.IncrStatestoreColdDefragAbortsCounter, coldAbortsDelta, nil)
	counter(metrics.IncrStatestoreColdDefragsCounter, coldDefragsDelta, map[string]any{"result": "ok"})
	counter(metrics.IncrStatestoreColdDefragsCounter, coldDefragErrsDelta, map[string]any{"result": "err"})
	flushDurationBuckets(ctx, coldReadOKBuckets[:], metrics.StatestoreLatencyBoundaries, m.coldReadDurPrep[resOK])
	flushDurationBuckets(ctx, coldReadErrBuckets[:], metrics.StatestoreLatencyBoundaries, m.coldReadDurPrep[resErr])
	flushDurationBuckets(ctx, coldFlushBuckets[:], metrics.StatestoreMaintenanceDurationBoundaries, m.coldFlushDurPrep)
	flushDurationBuckets(ctx, coldDefragBuckets[:], metrics.StatestoreMaintenanceDurationBoundaries, m.coldDefragDurPrep)
}

func estimateLagBytes(ackedLSN, lagLSN uint64, ts TailStats) int64 {
	if lagLSN == 0 || ts.Records <= 0 || ts.Bytes <= 0 {
		return 0
	}
	estF := float64(lagLSN) * float64(ts.Bytes) / float64(ts.Records)
	var est int64
	switch {
	case math.IsNaN(estF) || estF <= 0:
		est = 1
	case estF >= float64(math.MaxInt64):
		est = math.MaxInt64
	default:
		est = int64(estF)
		if est <= 0 {
			est = 1
		}
	}
	if ts.MinLSN > 0 && ackedLSN < ts.MinLSN && int64(ts.Bytes) > est {
		return int64(ts.Bytes)
	}
	return est
}

func (n *Node) flushKVNodeMetrics(
	ctx context.Context,
	open bool,
	gauge func(func(context.Context, int64, metrics.GaugeOpt), int64, map[string]any),
	counter func(func(context.Context, int64, metrics.CounterOpt), int64, map[string]any),
) {
	m := &n.metrics
	kv := n.KVMetrics()

	m.flushMu.Lock()
	prev := m.prevKVMetrics
	var (
		pressureWakesDelta int64
		persistErrorsDelta int64
		sweepRunsDelta     int64
		sweepDeletedDelta  int64
		sweepErrorsDelta   int64
	)
	if kv.OverlayPressureWakes >= prev.OverlayPressureWakes {
		pressureWakesDelta = int64(kv.OverlayPressureWakes - prev.OverlayPressureWakes)
	}
	if kv.PersistErrors >= prev.PersistErrors {
		persistErrorsDelta = int64(kv.PersistErrors - prev.PersistErrors)
	}
	if kv.SweepPasses >= prev.SweepPasses {
		sweepRunsDelta = int64(kv.SweepPasses - prev.SweepPasses)
	}
	if kv.SweepKeysDeleted >= prev.SweepKeysDeleted {
		sweepDeletedDelta = int64(kv.SweepKeysDeleted - prev.SweepKeysDeleted)
	}
	if kv.SweepErrors >= prev.SweepErrors {
		sweepErrorsDelta = int64(kv.SweepErrors - prev.SweepErrors)
	}
	m.prevKVMetrics = kv
	m.flushMu.Unlock()

	var (
		overlayBytes       int64
		overlayBudgetBytes int64
		applyLagLSN        int64
		persistLatencyMS   int64
		persistLatencyUS   int64
	)
	if open {
		overlayBytes = kv.OverlayBytes
		overlayBudgetBytes = kv.OverlayBudgetBytes
		applyLagLSN = int64(kv.MaxApplyLagLSN)
		persistLatencyMS = time.Duration(kv.LastPersistLatencyNS).Milliseconds()
		persistLatencyUS = time.Duration(kv.LastPersistLatencyNS).Microseconds()
	}

	gauge(metrics.GaugeStatestoreKVOverlayBytes, overlayBytes, nil)
	gauge(metrics.GaugeStatestoreKVOverlayBudgetBytes, overlayBudgetBytes, nil)
	gauge(metrics.GaugeStatestoreKVApplyLagLSN, applyLagLSN, nil)
	gauge(metrics.GaugeStatestoreKVPersistLatencyMS, persistLatencyMS, nil)
	gauge(metrics.GaugeStatestoreKVPersistLatencyUS, persistLatencyUS, nil)

	counter(metrics.IncrStatestoreKVOverlayPressureWakesCounter, pressureWakesDelta, nil)
	counter(metrics.IncrStatestoreKVPersistErrorsCounter, persistErrorsDelta, nil)
	counter(metrics.IncrStatestoreKVSweepRunsCounter, sweepRunsDelta, nil)
	counter(metrics.IncrStatestoreKVSweepKeysDeletedCounter, sweepDeletedDelta, nil)
	counter(metrics.IncrStatestoreKVSweepErrorsCounter, sweepErrorsDelta, nil)
}

func (n *Node) flushShardHealthMetrics(
	ctx context.Context,
	open bool,
	gauge func(func(context.Context, int64, metrics.GaugeOpt), int64, map[string]any),
	counter func(func(context.Context, int64, metrics.CounterOpt), int64, map[string]any),
) {
	m := &n.metrics

	n.mu.RLock()
	closed := n.closed
	var (
		kvPool      *pebblepool.Pool
		queuePool   *pebblepool.Pool
		kvShards    []*KVGroup
		idemShards  []*IdemStore
		queueShards []*QueueShard
		queueGroups []*QueueGroup
	)
	if !closed {
		kvPool = n.kvPool
		queuePool = n.queuePool
		for _, ms := range n.replicas {
			if ms.kvGroup != nil {
				kvShards = append(kvShards, ms.kvGroup)
			}
			if ms.idem != nil {
				idemShards = append(idemShards, ms.idem)
			}
			if ms.queue != nil {
				queueShards = append(queueShards, ms.queue)
			}
			if ms.queueGroup != nil {
				queueGroups = append(queueGroups, ms.queueGroup)
			}
		}
	}
	n.mu.RUnlock()

	type kvHealthSnap struct {
		shardID           uint32
		hs                KVHealthStats
		useSharedDBPebble bool
	}
	type kvPebbleHealthSnap struct {
		db *pebblepool.DB
		ps kvpebble.PebbleHealthStats
	}
	type idemHealthSnap struct {
		shardID uint32
		hs      IdemHealthStats
	}

	var (
		kvCompact    pebbleCompactionAggregate
		idemCompact  pebbleCompactionAggregate
		queueCompact pebbleCompactionAggregate
	)

	seenKVDBs := make(map[*pebblepool.DB]struct{})
	var kvPebbleDBs []*pebblepool.DB
	if !closed && kvPool != nil {
		for _, db := range kvPool.DBs() {
			if db == nil {
				continue
			}
			if _, ok := seenKVDBs[db]; !ok {
				seenKVDBs[db] = struct{}{}
				kvPebbleDBs = append(kvPebbleDBs, db)
			}
		}
	}

	kvSnaps := make([]kvHealthSnap, 0, len(kvShards))
	var kvWriteStallsActive int64
	for _, kv := range kvShards {
		db := kv.PebbleDB()
		useSharedDBPebble := db != nil && !kv.hasHealthStatsHook()
		hs := kv.HealthStats()
		if useSharedDBPebble {
			if _, ok := seenKVDBs[db]; !ok {
				seenKVDBs[db] = struct{}{}
				kvPebbleDBs = append(kvPebbleDBs, db)
			}
			// Pebble stats for DB-backed groups without a test healthStatsFn
			// hook are deduplicated per unique *pebblepool.DB below so N groups
			// sharing one DB are reported 1x.
			hs.Pebble = kvpebble.PebbleHealthStats{}
		} else if open && !closed && hs.Pebble.WriteStallsActive > 0 {
			kvWriteStallsActive += int64(hs.Pebble.WriteStallsActive)
		}
		kvSnaps = append(kvSnaps, kvHealthSnap{
			shardID:           kv.ShardID(),
			hs:                hs,
			useSharedDBPebble: useSharedDBPebble,
		})
	}

	kvPebbleSnaps := make([]kvPebbleHealthSnap, 0, len(kvPebbleDBs))
	for _, db := range kvPebbleDBs {
		ps := pebblePoolHealthStats(db.HealthStats())
		kvPebbleSnaps = append(kvPebbleSnaps, kvPebbleHealthSnap{db: db, ps: ps})
		if open && !closed {
			if ps.WriteStallsActive > 0 {
				kvWriteStallsActive += int64(ps.WriteStallsActive)
			}
			kvCompact.add(pebblePoolDBCompactionStats(db))
		}
	}

	idemSnaps := make([]idemHealthSnap, 0, len(idemShards))
	var idemOverlayItems int64
	for _, idem := range idemShards {
		hs := idem.HealthStats()
		idemSnaps = append(idemSnaps, idemHealthSnap{shardID: idem.ShardID(), hs: hs})
		if open && !closed {
			if hs.OverlayItems > 0 {
				idemOverlayItems += hs.OverlayItems
			}
			if cs, ok := idemPebbleCompactionStats(idem); ok {
				idemCompact.add(cs)
			}
		}
	}

	if open && !closed {
		if queuePool != nil {
			seenQueueDBs := make(map[*pebblepool.DB]struct{})
			for _, db := range queuePool.DBs() {
				if db == nil {
					continue
				}
				if _, ok := seenQueueDBs[db]; !ok {
					seenQueueDBs[db] = struct{}{}
					queueCompact.add(pebblePoolDBCompactionStats(db))
				}
			}
			for _, qg := range queueGroups {
				if db := qg.PebbleDB(); db != nil {
					if _, ok := seenQueueDBs[db]; !ok {
						seenQueueDBs[db] = struct{}{}
						queueCompact.add(pebblePoolDBCompactionStats(db))
					}
				}
			}
		} else {
			for _, qs := range queueShards {
				if cs, ok := queuePebbleCompactionStats(qs); ok {
					queueCompact.add(cs)
				}
			}
		}
	}

	var (
		kvApplyErrDelta      int64
		kvFlushErrDelta      int64
		kvCompactionErrDelta int64
		kvPebbleFlushDelta   int64
		kvOtherBgDelta       int64
		kvWriteStallsDelta   int64
		kvMemTableBatches    int64
		kvMemTableStallUS    int64
		kvL0Batches          int64
		kvL0StallUS          int64

		idemPersistErrDelta    int64
		idemCompactionErrDelta int64
		idemPebbleFlushDelta   int64
		idemOtherBgDelta       int64
		idemWriteStallsDelta   int64
	)

	if closed {
		m.flushMu.Lock()
		m.kvPoolClosed = true
		clear(m.prevKVPebbleHealth)
		m.prevKVPebbleHealth = nil
		m.flushMu.Unlock()
	} else {
		m.flushMu.Lock()
		if m.prevKVHealth == nil {
			m.prevKVHealth = make(map[uint32]KVHealthStats, len(kvSnaps))
		}
		mountedKV := make(map[uint32]struct{}, len(kvSnaps))
		for _, snap := range kvSnaps {
			mountedKV[snap.shardID] = struct{}{}
			prev, hasPrev := m.prevKVHealth[snap.shardID]
			if hasPrev {
				kvApplyErrDelta += uint64Delta(snap.hs.ApplyErrors, prev.ApplyErrors)
				kvFlushErrDelta += uint64Delta(snap.hs.FlushErrors, prev.FlushErrors)
			} else {
				kvApplyErrDelta += clampUint64ToInt64(snap.hs.ApplyErrors)
				kvFlushErrDelta += clampUint64ToInt64(snap.hs.FlushErrors)
			}
			if !snap.useSharedDBPebble {
				p := snap.hs.Pebble
				kvMemTableBatches += uint64Delta(p.MemTableStalledBatches, prev.Pebble.MemTableStalledBatches)
				kvMemTableStallUS += uint64Delta(p.MemTableStallUS, prev.Pebble.MemTableStallUS)
				kvL0Batches += uint64Delta(p.L0StalledBatches, prev.Pebble.L0StalledBatches)
				kvL0StallUS += uint64Delta(p.L0StallUS, prev.Pebble.L0StallUS)
				if hasPrev {
					kvCompactionErrDelta += uint64Delta(p.CompactionErrors, prev.Pebble.CompactionErrors)
					kvPebbleFlushDelta += uint64Delta(p.FlushErrors, prev.Pebble.FlushErrors)
					kvOtherBgDelta += uint64Delta(p.OtherBgErrors, prev.Pebble.OtherBgErrors)
					kvWriteStallsDelta += uint64Delta(p.WriteStallCount, prev.Pebble.WriteStallCount)
				} else {
					kvCompactionErrDelta += clampUint64ToInt64(p.CompactionErrors)
					kvPebbleFlushDelta += clampUint64ToInt64(p.FlushErrors)
					kvOtherBgDelta += clampUint64ToInt64(p.OtherBgErrors)
					kvWriteStallsDelta += clampUint64ToInt64(p.WriteStallCount)
				}
			}
			m.prevKVHealth[snap.shardID] = snap.hs
		}
		for sid := range m.prevKVHealth {
			if _, ok := mountedKV[sid]; !ok {
				delete(m.prevKVHealth, sid)
			}
		}

		if !m.kvPoolClosed {
			if len(kvPebbleSnaps) > 0 && m.prevKVPebbleHealth == nil {
				m.prevKVPebbleHealth = make(map[*pebblepool.DB]kvpebble.PebbleHealthStats, len(kvPebbleSnaps))
			}
			for _, snap := range kvPebbleSnaps {
				prev, hasPrev := m.prevKVPebbleHealth[snap.db]
				p := snap.ps
				kvMemTableBatches += uint64Delta(p.MemTableStalledBatches, prev.MemTableStalledBatches)
				kvMemTableStallUS += uint64Delta(p.MemTableStallUS, prev.MemTableStallUS)
				kvL0Batches += uint64Delta(p.L0StalledBatches, prev.L0StalledBatches)
				kvL0StallUS += uint64Delta(p.L0StallUS, prev.L0StallUS)
				if hasPrev {
					kvCompactionErrDelta += uint64Delta(p.CompactionErrors, prev.CompactionErrors)
					kvPebbleFlushDelta += uint64Delta(p.FlushErrors, prev.FlushErrors)
					kvOtherBgDelta += uint64Delta(p.OtherBgErrors, prev.OtherBgErrors)
					kvWriteStallsDelta += uint64Delta(p.WriteStallCount, prev.WriteStallCount)
				} else {
					kvCompactionErrDelta += clampUint64ToInt64(p.CompactionErrors)
					kvPebbleFlushDelta += clampUint64ToInt64(p.FlushErrors)
					kvOtherBgDelta += clampUint64ToInt64(p.OtherBgErrors)
					kvWriteStallsDelta += clampUint64ToInt64(p.WriteStallCount)
				}
				m.prevKVPebbleHealth[snap.db] = p
			}
			for db := range m.prevKVPebbleHealth {
				if _, ok := seenKVDBs[db]; !ok {
					delete(m.prevKVPebbleHealth, db)
				}
			}
		}

		if m.prevIdemHealth == nil {
			m.prevIdemHealth = make(map[uint32]IdemHealthStats, len(idemSnaps))
		}
		mountedIdem := make(map[uint32]struct{}, len(idemSnaps))
		for _, snap := range idemSnaps {
			mountedIdem[snap.shardID] = struct{}{}
			prev, hasPrev := m.prevIdemHealth[snap.shardID]
			if hasPrev {
				idemPersistErrDelta += uint64Delta(snap.hs.PersistErrors, prev.PersistErrors)
				idemCompactionErrDelta += uint64Delta(snap.hs.CompactionErrors, prev.CompactionErrors)
				idemPebbleFlushDelta += uint64Delta(snap.hs.FlushErrors, prev.FlushErrors)
				idemOtherBgDelta += uint64Delta(snap.hs.OtherBgErrors, prev.OtherBgErrors)
				idemWriteStallsDelta += uint64Delta(snap.hs.WriteStallCount, prev.WriteStallCount)
			} else {
				idemPersistErrDelta += clampUint64ToInt64(snap.hs.PersistErrors)
				idemCompactionErrDelta += clampUint64ToInt64(snap.hs.CompactionErrors)
				idemPebbleFlushDelta += clampUint64ToInt64(snap.hs.FlushErrors)
				idemOtherBgDelta += clampUint64ToInt64(snap.hs.OtherBgErrors)
				idemWriteStallsDelta += clampUint64ToInt64(snap.hs.WriteStallCount)
			}
			m.prevIdemHealth[snap.shardID] = snap.hs
		}
		for sid := range m.prevIdemHealth {
			if _, ok := mountedIdem[sid]; !ok {
				delete(m.prevIdemHealth, sid)
			}
		}
		m.flushMu.Unlock()
	}

	gauge(metrics.GaugeStatestoreKVPebbleWriteStallsActive, kvWriteStallsActive, nil)
	counter(metrics.IncrStatestoreKVApplyErrorsCounter, kvApplyErrDelta, nil)
	counter(metrics.IncrStatestoreKVFlushErrorsCounter, kvFlushErrDelta, nil)
	counter(metrics.IncrStatestoreKVPebbleBgErrorsCounter, kvCompactionErrDelta, map[string]any{"kind": "compaction"})
	counter(metrics.IncrStatestoreKVPebbleBgErrorsCounter, kvPebbleFlushDelta, map[string]any{"kind": "flush"})
	counter(metrics.IncrStatestoreKVPebbleBgErrorsCounter, kvOtherBgDelta, map[string]any{"kind": "other"})
	counter(metrics.IncrStatestoreKVPebbleWriteStallsCounter, kvWriteStallsDelta, nil)
	counter(metrics.IncrStatestoreKVPebbleStalledBatchesCounter, kvMemTableBatches, map[string]any{"reason": "memtable"})
	counter(metrics.IncrStatestoreKVPebbleStalledBatchesCounter, kvL0Batches, map[string]any{"reason": "l0"})
	counter(metrics.IncrStatestoreKVPebbleStallDurationCounter, kvMemTableStallUS, map[string]any{"reason": "memtable"})
	counter(metrics.IncrStatestoreKVPebbleStallDurationCounter, kvL0StallUS, map[string]any{"reason": "l0"})

	gauge(metrics.GaugeStatestoreIdemOverlayItems, idemOverlayItems, nil)
	counter(metrics.IncrStatestoreIdemPersistErrorsCounter, idemPersistErrDelta, nil)
	counter(metrics.IncrStatestoreIdemPebbleBgErrorsCounter, idemCompactionErrDelta, map[string]any{"kind": "compaction"})
	counter(metrics.IncrStatestoreIdemPebbleBgErrorsCounter, idemPebbleFlushDelta, map[string]any{"kind": "flush"})
	counter(metrics.IncrStatestoreIdemPebbleBgErrorsCounter, idemOtherBgDelta, map[string]any{"kind": "other"})
	counter(metrics.IncrStatestoreIdemPebbleWriteStallsCounter, idemWriteStallsDelta, nil)

	var scheduler pebblecompaction.Stats
	if open && !closed && n.pebbleCompactions != nil {
		scheduler = n.pebbleCompactions.Stats()
	}
	gauge(metrics.GaugeStatestorePebbleCompactionLimit, int64(scheduler.Limit), nil)
	gauge(metrics.GaugeStatestorePebbleCompactionSlotsInUse, int64(scheduler.InUse), nil)
	gauge(metrics.GaugeStatestorePebbleCompactionWaitingDBs, int64(scheduler.WaitingDBs), nil)
	gauge(metrics.GaugeStatestorePebbleCompactionRegisteredDBs, int64(scheduler.RegisteredDBs), nil)

	emitPebbleCompaction := func(kind string, agg pebbleCompactionAggregate) {
		tags := map[string]any{"shard_kind": kind}
		gauge(metrics.GaugeStatestorePebbleCompactionDebtBytes, clampUint64ToInt64(agg.debtBytes), tags)
		gauge(metrics.GaugeStatestorePebbleCompactionInProgressBytes, agg.inProgressBytes, tags)
		gauge(metrics.GaugeStatestorePebbleL0Files, agg.l0Files, tags)
		gauge(metrics.GaugeStatestorePebbleL0SublevelsMax, agg.l0SublevelsMax, tags)
		gauge(metrics.GaugeStatestorePebbleL0Bytes, agg.l0Bytes, tags)
	}
	emitPebbleCompaction("kv", kvCompact)
	emitPebbleCompaction("idem", idemCompact)
	emitPebbleCompaction("queue", queueCompact)
}
