package cluster

import (
	"context"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/wire"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
)

// Type aliases preserving backward compatibility for package cluster callers
// after moving wire messages and binary codecs to cluster/wire.
type (
	Attribution                    = wire.Attribution
	ExecutionStateMask             = wire.ExecutionStateMask
	NotLeaderError                 = wire.NotLeaderError
	WireErrorCode                  = wire.WireErrorCode
	WireError                      = wire.WireError
	ClientHeader                   = wire.ClientHeader
	CreateRunReq                   = wire.CreateRunReq
	CreateRunResp                  = wire.CreateRunResp
	RunIDReq                       = wire.RunIDReq
	ErrorResp                      = wire.ErrorResp
	BoolResp                       = wire.BoolResp
	LoadStepsWithIDsReq            = wire.LoadStepsWithIDsReq
	LoadSectionsReq                = wire.LoadSectionsReq
	SaveStepReq                    = wire.SaveStepReq
	SavePendingReq                 = wire.SavePendingReq
	UpdateMetadataReq              = wire.UpdateMetadataReq
	IncrementMetadataSizeReq       = wire.IncrementMetadataSizeReq
	UpdateStackReq                 = wire.UpdateStackReq
	DeleteRunReq                   = wire.DeleteRunReq
	SubRecordSubOp                 = wire.SubRecordSubOp
	SubRecordOpReq                 = wire.SubRecordOpReq
	SubRecordOpResp                = wire.SubRecordOpResp
	MailboxSubOp                   = wire.MailboxSubOp
	MailboxOpReq                   = wire.MailboxOpReq
	MailboxOpResp                  = wire.MailboxOpResp
	FinalizationClaimSubOp         = wire.FinalizationClaimSubOp
	FinalizationClaimReq           = wire.FinalizationClaimReq
	FinalizationClaimResp          = wire.FinalizationClaimResp
	IdemClaimReq                   = wire.IdemClaimReq
	IdemClaimResp                  = wire.IdemClaimResp
	IdemLookupReq                  = wire.IdemLookupReq
	ReportResp                     = wire.ReportResp
	GetTableReq                    = wire.GetTableReq
	GetTableResp                   = wire.GetTableResp
	WatchTableReq                  = wire.WatchTableReq
	AdminAddEpochReq               = wire.AdminAddEpochReq
	KVGetReq                       = wire.KVGetReq
	KVGetResp                      = wire.KVGetResp
	KVSetReq                       = wire.KVSetReq
	KVSetResp                      = wire.KVSetResp
	KVDeleteReq                    = wire.KVDeleteReq
	KVDeleteResp                   = wire.KVDeleteResp
	KVExtendReq                    = wire.KVExtendReq
	KVExtendResp                   = wire.KVExtendResp
	KVListPushReq                  = wire.KVListPushReq
	KVListPushResp                 = wire.KVListPushResp
	KVListPeekReq                  = wire.KVListPeekReq
	KVListPeekResp                 = wire.KVListPeekResp
	KVListRemoveReq                = wire.KVListRemoveReq
	KVListRemoveResp               = wire.KVListRemoveResp
	KVListClearReq                 = wire.KVListClearReq
	KVListClearResp                = wire.KVListClearResp
	KVListStatReq                  = wire.KVListStatReq
	KVListStatResp                 = wire.KVListStatResp
	KVRangeReq                     = wire.KVRangeReq
	KVRangeResp                    = wire.KVRangeResp
	IdemClaimStatus                = wire.IdemClaimStatus
	NotPrimaryError                = wire.NotPrimaryError
	WrongShardError                = wire.WrongShardError
	PartitionMovedError            = wire.PartitionMovedError
	LogAnchor                      = wire.LogAnchor
	ReplBatchMsg                   = wire.ReplBatchMsg
	ReplAckMsg                     = wire.ReplAckMsg
	CatchupBlockInfo               = wire.CatchupBlockInfo
	CatchupAuxInfo                 = wire.CatchupAuxInfo
	CatchupStartReqMsg             = wire.CatchupStartReqMsg
	CatchupStartRespMsg            = wire.CatchupStartRespMsg
	CatchupDeltaChunkReqMsg        = wire.CatchupDeltaChunkReqMsg
	CatchupDeltaChunkRespMsg       = wire.CatchupDeltaChunkRespMsg
	CatchupLiveBatchMsg            = wire.CatchupLiveBatchMsg
	CatchupLiveAckMsg              = wire.CatchupLiveAckMsg
	CatchupChunkReqMsg             = wire.CatchupChunkReqMsg
	CatchupChunkRespMsg            = wire.CatchupChunkRespMsg
	CatchupDoneReqMsg              = wire.CatchupDoneReqMsg
	CatchupDoneRespMsg             = wire.CatchupDoneRespMsg
	TransferPrimaryReqMsg          = wire.TransferPrimaryReqMsg
	TransferPrimaryRespMsg         = wire.TransferPrimaryRespMsg
	PrimaryShrinkReqMsg            = wire.PrimaryShrinkReqMsg
	PrimaryShrinkRespMsg           = wire.PrimaryShrinkRespMsg
	LeaderTimeoutShrinkReqMsg      = wire.LeaderTimeoutShrinkReqMsg
	LeaderTimeoutShrinkRespMsg     = wire.LeaderTimeoutShrinkRespMsg
	IdemTombstoneReqMsg            = wire.IdemTombstoneReqMsg
	IdemTombstoneRespMsg           = wire.IdemTombstoneRespMsg
	ClientRPCEnvelope              = wire.ClientRPCEnvelope
	AdminTransferPrimaryReq        = wire.AdminTransferPrimaryReq
	AdminMoveShardReq              = wire.AdminMoveShardReq
	AdminDrainNodeReq              = wire.AdminDrainNodeReq
	AdminForceRemoveMemberReq      = wire.AdminForceRemoveMemberReq
	AdminForceElectReq             = wire.AdminForceElectReq
	AdminRemoveNodeReq             = wire.AdminRemoveNodeReq
	AdminClearNodeDegradedReq      = wire.AdminClearNodeDegradedReq
	AdminMovePartitionReq          = wire.AdminMovePartitionReq
	AdminMovePartitionResp         = wire.AdminMovePartitionResp
	QueueEnqueueBatchReq           = wire.QueueEnqueueBatchReq
	QueueEnqueueBatchItemResp      = wire.QueueEnqueueBatchItemResp
	QueueEnqueueBatchResp          = wire.QueueEnqueueBatchResp
	QueueEnqueueBatchItemResult    = wire.QueueEnqueueBatchItemResult
	PartErrorCode                  = wire.PartErrorCode
	PartWireError                  = wire.PartWireError
	PartSnapEntry                  = wire.PartSnapEntry
	PartSnapReadReq                = wire.PartSnapReadReq
	PartSnapReadResp               = wire.PartSnapReadResp
	PartSnapInstallReq             = wire.PartSnapInstallReq
	PartSnapInstallResp            = wire.PartSnapInstallResp
	PartTailBatch                  = wire.PartTailBatch
	PartTailFetchReq               = wire.PartTailFetchReq
	PartTailFetchResp              = wire.PartTailFetchResp
	PartTailInstallReq             = wire.PartTailInstallReq
	PartTailInstallResp            = wire.PartTailInstallResp
	PartFreezeReq                  = wire.PartFreezeReq
	PartFreezeResp                 = wire.PartFreezeResp
	PartStatusReq                  = wire.PartStatusReq
	PartStatusResp                 = wire.PartStatusResp
	PartActivateReq                = wire.PartActivateReq
	PartActivateResp               = wire.PartActivateResp
	PartUnfreezeReq                = wire.PartUnfreezeReq
	PartUnfreezeResp               = wire.PartUnfreezeResp
	PartReclaimReq                 = wire.PartReclaimReq
	PartReclaimResp                = wire.PartReclaimResp
	QueueEnqueueReq                = wire.QueueEnqueueReq
	QueueEnqueueResp               = wire.QueueEnqueueResp
	QueueClaimBatchReq             = wire.QueueClaimBatchReq
	QueueClaimBatchResp            = wire.QueueClaimBatchResp
	QueueClaimWorkReq              = wire.QueueClaimWorkReq
	QueueClaimWorkResp             = wire.QueueClaimWorkResp
	QueueConfirmLeaseReq           = wire.QueueConfirmLeaseReq
	QueueConfirmLeaseResp          = wire.QueueConfirmLeaseResp
	QueueExtendLeaseReq            = wire.QueueExtendLeaseReq
	QueueExtendLeaseResp           = wire.QueueExtendLeaseResp
	QueueAckLeaseReq               = wire.QueueAckLeaseReq
	QueueAckLeaseResp              = wire.QueueAckLeaseResp
	QueueRequeueReq                = wire.QueueRequeueReq
	QueueRequeueResp               = wire.QueueRequeueResp
	QueueUnclaimAndParkReq         = wire.QueueUnclaimAndParkReq
	QueueUnclaimAndParkResp        = wire.QueueUnclaimAndParkResp
	QueueCommitLeaseReq            = wire.QueueCommitLeaseReq
	QueueCommitLeaseResp           = wire.QueueCommitLeaseResp
	QueueCancelItemReq             = wire.QueueCancelItemReq
	QueueCancelItemResp            = wire.QueueCancelItemResp
	QueueCancelPointerReq          = wire.QueueCancelPointerReq
	QueueCancelPointerResp         = wire.QueueCancelPointerResp
	QueueCancelGroupReq            = wire.QueueCancelGroupReq
	QueueCancelGroupResp           = wire.QueueCancelGroupResp
	QueueBulkCancelReq             = wire.QueueBulkCancelReq
	QueueBulkCancelResp            = wire.QueueBulkCancelResp
	QueueParkBucketReq             = wire.QueueParkBucketReq
	QueueParkBucketResp            = wire.QueueParkBucketResp
	QueueWakeGroupReq              = wire.QueueWakeGroupReq
	QueueWakeGroupResp             = wire.QueueWakeGroupResp
	QueueScavengeReq               = wire.QueueScavengeReq
	QueueScavengeResp              = wire.QueueScavengeResp
	QueueItemsByGroupReq           = wire.QueueItemsByGroupReq
	QueueItemsByGroupResp          = wire.QueueItemsByGroupResp
	QueueStatsReq                  = wire.QueueStatsReq
	QueueStatsResp                 = wire.QueueStatsResp
	QueueGroupSketchesReq          = wire.QueueGroupSketchesReq
	QueueGroupSketchesResp         = wire.QueueGroupSketchesResp
	QueueTelemetrySnapshotReq      = wire.QueueTelemetrySnapshotReq
	QueueTelemetrySnapshotResp     = wire.QueueTelemetrySnapshotResp
	QueueClientDeathStatsReq       = wire.QueueClientDeathStatsReq
	QueueClientDeathStatsResp      = wire.QueueClientDeathStatsResp
	QueueInspectBucketReq          = wire.QueueInspectBucketReq
	QueueInspectBucketResp         = wire.QueueInspectBucketResp
	QueueInspectItemReq            = wire.QueueInspectItemReq
	QueueInspectItemResp           = wire.QueueInspectItemResp
	QueueSetScopePriorityReq       = wire.QueueSetScopePriorityReq
	QueueSetScopePriorityResp      = wire.QueueSetScopePriorityResp
	QueuePauseScopeReq             = wire.QueuePauseScopeReq
	QueuePauseScopeResp            = wire.QueuePauseScopeResp
	QueueUnpauseScopeReq           = wire.QueueUnpauseScopeReq
	QueueUnpauseScopeResp          = wire.QueueUnpauseScopeResp
	QueueIsScopePausedReq          = wire.QueueIsScopePausedReq
	QueueIsScopePausedResp         = wire.QueueIsScopePausedResp
	QueueGetItemReq                = wire.QueueGetItemReq
	QueueGetItemResp               = wire.QueueGetItemResp
	QueuePeekPointerReq            = wire.QueuePeekPointerReq
	QueuePeekPointerResp           = wire.QueuePeekPointerResp
	QueueScopeStatsReq             = wire.QueueScopeStatsReq
	QueueScopeStatsResp            = wire.QueueScopeStatsResp
	QueueListPointersReq           = wire.QueueListPointersReq
	QueueListPointersResp          = wire.QueueListPointersResp
	QueueReadyPointersReq          = wire.QueueReadyPointersReq
	QueueReadyPointersResp         = wire.QueueReadyPointersResp
	QueueMutateItemByIDReq         = wire.QueueMutateItemByIDReq
	QueueMutateItemByIDResp        = wire.QueueMutateItemByIDResp
	QueueGetSingletonReq           = wire.QueueGetSingletonReq
	QueueGetSingletonResp          = wire.QueueGetSingletonResp
	QueueReleaseSingletonReq       = wire.QueueReleaseSingletonReq
	QueueReleaseSingletonResp      = wire.QueueReleaseSingletonResp
	QueueInspectRunReq             = wire.QueueInspectRunReq
	QueueInspectRunResp            = wire.QueueInspectRunResp
	QueueConfirmLeaseBatchReq      = wire.QueueConfirmLeaseBatchReq
	QueueConfirmLeaseBatchItemResp = wire.QueueConfirmLeaseBatchItemResp
	QueueConfirmLeaseBatchResp     = wire.QueueConfirmLeaseBatchResp
	QueueAckLeaseBatchReq          = wire.QueueAckLeaseBatchReq
	QueueAckLeaseBatchItemResp     = wire.QueueAckLeaseBatchItemResp
	QueueAckLeaseBatchResp         = wire.QueueAckLeaseBatchResp
	QueueClaimWorkNodeReq          = wire.QueueClaimWorkNodeReq
	QueueClaimWorkNodeResp         = wire.QueueClaimWorkNodeResp
	ShardReport                    = wire.ShardReport
	NodeReport                     = wire.NodeReport
	EmptyPeerShardInfo             = wire.EmptyPeerShardInfo
	ReportReply                    = wire.ReportReply
)

type (
	binWriter = wire.BinWriter
	binReader = wire.BinReader
)

const (
	MsgIncrementMetadataSize        = wire.MsgIncrementMetadataSize
	MaskMetadata                    = wire.MaskMetadata
	MaskEvents                      = wire.MaskEvents
	MaskSteps                       = wire.MaskSteps
	MaskStepInputs                  = wire.MaskStepInputs
	MaskStack                       = wire.MaskStack
	MaskPending                     = wire.MaskPending
	MaskSubRecordsMeta              = wire.MaskSubRecordsMeta
	MaskMailboxWaits                = wire.MaskMailboxWaits
	MaskSubRecords                  = wire.MaskSubRecords
	MaskAll                         = wire.MaskAll
	WireErrNone                     = wire.WireErrNone
	WireErrGeneric                  = wire.WireErrGeneric
	WireErrNotFound                 = wire.WireErrNotFound
	WireErrRecordAlreadyExists      = wire.WireErrRecordAlreadyExists
	WireErrTombstoned               = wire.WireErrTombstoned
	WireErrDuplicateItem            = wire.WireErrDuplicateItem
	WireErrIdempotentItem           = wire.WireErrIdempotentItem
	WireErrLimitExceeded            = wire.WireErrLimitExceeded
	WireErrAggregateExceeded        = wire.WireErrAggregateExceeded
	WireErrSubRecordNotFound        = wire.WireErrSubRecordNotFound
	WireErrMailboxClosed            = wire.WireErrMailboxClosed
	WireErrInvalidArg               = wire.WireErrInvalidArg
	WireErrEngineClosed             = wire.WireErrEngineClosed
	WireErrFenced                   = wire.WireErrFenced
	WireErrMutationOutcomeUnknown   = wire.WireErrMutationOutcomeUnknown
	WireErrIdemFull                 = wire.WireErrIdemFull
	WireErrClaimFull                = wire.WireErrClaimFull
	WireErrIndexFull                = wire.WireErrIndexFull
	WireErrIndexClosed              = wire.WireErrIndexClosed
	WireErrOutOfMemory              = wire.WireErrOutOfMemory
	WireErrChunkTooLarge            = wire.WireErrChunkTooLarge
	WireErrInvalidSize              = wire.WireErrInvalidSize
	WireErrInvalidHandle            = wire.WireErrInvalidHandle
	WireErrArenaClosed              = wire.WireErrArenaClosed
	WireErrCorruptFreeChunk         = wire.WireErrCorruptFreeChunk
	WireErrCorruptFrame             = wire.WireErrCorruptFrame
	WireErrAuxSpillClosed           = wire.WireErrAuxSpillClosed
	WireErrCorruptAuxSpill          = wire.WireErrCorruptAuxSpill
	WireErrAuxSpillNotConfigured    = wire.WireErrAuxSpillNotConfigured
	WireErrColdNotConfigured        = wire.WireErrColdNotConfigured
	WireErrNotPrimary               = wire.WireErrNotPrimary
	WireErrWrongShard               = wire.WireErrWrongShard
	WireErrClockSkewTooHigh         = wire.WireErrClockSkewTooHigh
	WireErrNotLeader                = wire.WireErrNotLeader
	WireErrEpochMismatch            = wire.WireErrEpochMismatch
	WireErrInvalidCommand           = wire.WireErrInvalidCommand
	WireErrShardNotFound            = wire.WireErrShardNotFound
	WireErrNodeNotFound             = wire.WireErrNodeNotFound
	WireErrAlreadyExists            = wire.WireErrAlreadyExists
	WireErrStaleCandidateTerm       = wire.WireErrStaleCandidateTerm
	WireErrCircuitBreakerOpen       = wire.WireErrCircuitBreakerOpen
	WireErrReplicaClosed            = wire.WireErrReplicaClosed
	WireErrIdemTombstone            = wire.WireErrIdemTombstone
	WireErrInvalidMessage           = wire.WireErrInvalidMessage
	WireErrPeerUnavailable          = wire.WireErrPeerUnavailable
	WireErrTermStale                = wire.WireErrTermStale
	WireErrNeedCatchup              = wire.WireErrNeedCatchup
	WireErrCatchupStalled           = wire.WireErrCatchupStalled
	WireErrCatchupAborted           = wire.WireErrCatchupAborted
	WireErrTransferInProgress       = wire.WireErrTransferInProgress
	WireErrKVConflict               = wire.WireErrKVConflict
	WireErrKVFull                   = wire.WireErrKVFull
	WireErrKVTooLarge               = wire.WireErrKVTooLarge
	WireErrKVOverlayFull            = wire.WireErrKVOverlayFull
	WireErrKVInvalidKey             = wire.WireErrKVInvalidKey
	WireErrIndexBudgetSoftLimit     = wire.WireErrIndexBudgetSoftLimit
	WireErrKVBulkReadLimit          = wire.WireErrKVBulkReadLimit
	WireErrQueueNotFound            = wire.WireErrQueueNotFound
	WireErrQueueDuplicateItem       = wire.WireErrQueueDuplicateItem
	WireErrQueueIdempotentDuplicate = wire.WireErrQueueIdempotentDuplicate
	WireErrQueueInvalidLease        = wire.WireErrQueueInvalidLease
	WireErrQueueItemLeased          = wire.WireErrQueueItemLeased
	WireErrQueueOverlayFull         = wire.WireErrQueueOverlayFull
	WireErrQueueArenaFull           = wire.WireErrQueueArenaFull
	WireErrQueueInvalidArg          = wire.WireErrQueueInvalidArg
	WireErrQueueCanceled            = wire.WireErrQueueCanceled
	WireErrQueueClosed              = wire.WireErrQueueClosed
	WireErrQueueFenced              = wire.WireErrQueueFenced
	WireErrQueueSingletonExists     = wire.WireErrQueueSingletonExists
	WireErrQueueRunNotTracked       = wire.WireErrQueueRunNotTracked
	WireErrWALHalted                = wire.WireErrWALHalted
	WireErrOverloaded               = wire.WireErrOverloaded
	WireErrPartitionMoved           = wire.WireErrPartitionMoved
	WireErrPartitionFrozen          = wire.WireErrPartitionFrozen
	WireErrStaleOwnershipEpoch      = wire.WireErrStaleOwnershipEpoch
	WireErrFutureOwnershipEpoch     = wire.WireErrFutureOwnershipEpoch
	WireErrPartitionReclaimed       = wire.WireErrPartitionReclaimed
	WireErrPartitionNotFound        = wire.WireErrPartitionNotFound
	SubRecordOpPut                  = wire.SubRecordOpPut
	SubRecordOpSetStatus            = wire.SubRecordOpSetStatus
	MailboxOpSaveItem               = wire.MailboxOpSaveItem
	MailboxOpRecordWait             = wire.MailboxOpRecordWait
	MailboxOpTimeoutWait            = wire.MailboxOpTimeoutWait
	MailboxOpClose                  = wire.MailboxOpClose
	MailboxOpDeleteWait             = wire.MailboxOpDeleteWait
	FinalizationClaimAcquire        = wire.FinalizationClaimAcquire
	FinalizationClaimRelease        = wire.FinalizationClaimRelease
	FinalizationClaimRenew          = wire.FinalizationClaimRenew
	MaxKVListPeekResponseBytes      = wire.MaxKVListPeekResponseBytes
	KVListPeekItemWireOverhead      = wire.KVListPeekItemWireOverhead
	KVListPeekRespHeaderBytes       = wire.KVListPeekRespHeaderBytes
	MsgReplBatch                    = wire.MsgReplBatch
	MsgReplAck                      = wire.MsgReplAck
	MsgCatchupStartReq              = wire.MsgCatchupStartReq
	MsgCatchupStartResp             = wire.MsgCatchupStartResp
	MsgCatchupLiveBatch             = wire.MsgCatchupLiveBatch
	MsgCatchupLiveAck               = wire.MsgCatchupLiveAck
	MsgCatchupBlockChunkReq         = wire.MsgCatchupBlockChunkReq
	MsgCatchupBlockChunkResp        = wire.MsgCatchupBlockChunkResp
	MsgCatchupAuxChunkReq           = wire.MsgCatchupAuxChunkReq
	MsgCatchupAuxChunkResp          = wire.MsgCatchupAuxChunkResp
	MsgCatchupDoneReq               = wire.MsgCatchupDoneReq
	MsgCatchupDoneResp              = wire.MsgCatchupDoneResp
	MsgIdemTombstoneReq             = wire.MsgIdemTombstoneReq
	MsgIdemTombstoneResp            = wire.MsgIdemTombstoneResp
	MsgPrimaryShrinkReq             = wire.MsgPrimaryShrinkReq
	MsgPrimaryShrinkResp            = wire.MsgPrimaryShrinkResp
	MsgTransferPrimaryReq           = wire.MsgTransferPrimaryReq
	MsgTransferPrimaryResp          = wire.MsgTransferPrimaryResp
	MsgCatchupDeltaChunkReq         = wire.MsgCatchupDeltaChunkReq
	MsgCatchupDeltaChunkResp        = wire.MsgCatchupDeltaChunkResp
	MsgPartSnapStageReq             = wire.MsgPartSnapStageReq
	MsgPartSnapStageResp            = wire.MsgPartSnapStageResp
	MsgCreateRun                    = wire.MsgCreateRun
	MsgLoadMetadata                 = wire.MsgLoadMetadata
	MsgLoadEvents                   = wire.MsgLoadEvents
	MsgLoadSteps                    = wire.MsgLoadSteps
	MsgLoadStepInputs               = wire.MsgLoadStepInputs
	MsgLoadStepsWithIDs             = wire.MsgLoadStepsWithIDs
	MsgLoadStack                    = wire.MsgLoadStack
	MsgLoadPending                  = wire.MsgLoadPending
	MsgLoadState                    = wire.MsgLoadState
	MsgLoadExecutionState           = wire.MsgLoadExecutionState
	MsgExists                       = wire.MsgExists
	MsgSaveStep                     = wire.MsgSaveStep
	MsgSavePending                  = wire.MsgSavePending
	MsgUpdateMetadata               = wire.MsgUpdateMetadata
	MsgUpdateStack                  = wire.MsgUpdateStack
	MsgDeleteRun                    = wire.MsgDeleteRun
	MsgMigrateRun                   = wire.MsgMigrateRun
	MsgDeferOp                      = wire.MsgDeferOp
	MsgInboxOp                      = wire.MsgInboxOp
	MsgFinalizationClaim            = wire.MsgFinalizationClaim
	MsgIdemClaim                    = wire.MsgIdemClaim
	MsgIdemLookup                   = wire.MsgIdemLookup
	MsgKVGet                        = wire.MsgKVGet
	MsgKVSet                        = wire.MsgKVSet
	MsgKVDelete                     = wire.MsgKVDelete
	MsgKVExtend                     = wire.MsgKVExtend
	MsgKVListPush                   = wire.MsgKVListPush
	MsgKVListPeek                   = wire.MsgKVListPeek
	MsgKVListRemove                 = wire.MsgKVListRemove
	MsgKVListClear                  = wire.MsgKVListClear
	MsgKVListStat                   = wire.MsgKVListStat
	MsgReportReq                    = wire.MsgReportReq
	MsgReportResp                   = wire.MsgReportResp
	MsgProposeReq                   = wire.MsgProposeReq
	MsgProposeResp                  = wire.MsgProposeResp
	MsgGetTableReq                  = wire.MsgGetTableReq
	MsgGetTableResp                 = wire.MsgGetTableResp
	MsgWatchTableReq                = wire.MsgWatchTableReq
	MsgWatchTableResp               = wire.MsgWatchTableResp
	MsgLeaderTimeoutShrinkReq       = wire.MsgLeaderTimeoutShrinkReq
	MsgLeaderTimeoutShrinkResp      = wire.MsgLeaderTimeoutShrinkResp
	MsgAdminAddEpoch                = wire.MsgAdminAddEpoch
	MsgAdminTransferPrimary         = wire.MsgAdminTransferPrimary
	MsgAdminMoveShard               = wire.MsgAdminMoveShard
	MsgAdminDrainNode               = wire.MsgAdminDrainNode
	MsgAdminForceRemoveMember       = wire.MsgAdminForceRemoveMember
	MsgAdminForceElect              = wire.MsgAdminForceElect
	MsgAdminStatus                  = wire.MsgAdminStatus
	MsgAdminDebugRaft               = wire.MsgAdminDebugRaft
	MsgAdminDebugReports            = wire.MsgAdminDebugReports
	MsgAdminDebugShard              = wire.MsgAdminDebugShard
	MsgAdminDebugShards             = wire.MsgAdminDebugShards
	MsgAdminDebugReady              = wire.MsgAdminDebugReady
	MsgAdminDebugTopK               = wire.MsgAdminDebugTopK
	MsgAdminDebugTenant             = wire.MsgAdminDebugTenant
	MsgAdminRemoveNode              = wire.MsgAdminRemoveNode
	MsgAdminClearNodeDegraded       = wire.MsgAdminClearNodeDegraded
	MsgAdminWatchLatency            = wire.MsgAdminWatchLatency
	MsgAdminPrepareRestart          = wire.MsgAdminPrepareRestart
	MsgAdminMovePartition           = wire.MsgAdminMovePartition
	MsgQueueEnqueue                 = wire.MsgQueueEnqueue
	MsgQueueClaimBatch              = wire.MsgQueueClaimBatch
	MsgQueueClaimWork               = wire.MsgQueueClaimWork
	MsgQueueConfirmLease            = wire.MsgQueueConfirmLease
	MsgQueueExtendLease             = wire.MsgQueueExtendLease
	MsgQueueAckLease                = wire.MsgQueueAckLease
	MsgQueueRequeue                 = wire.MsgQueueRequeue
	MsgQueueUnclaimAndPark          = wire.MsgQueueUnclaimAndPark
	MsgQueueCommitLease             = wire.MsgQueueCommitLease
	MsgQueueCancelItem              = wire.MsgQueueCancelItem
	MsgQueueCancelPointer           = wire.MsgQueueCancelPointer
	MsgQueueCancelGroup             = wire.MsgQueueCancelGroup
	MsgQueueBulkCancel              = wire.MsgQueueBulkCancel
	MsgQueueParkBucket              = wire.MsgQueueParkBucket
	MsgQueueWakeGroup               = wire.MsgQueueWakeGroup
	MsgQueueScavenge                = wire.MsgQueueScavenge
	MsgQueueItemsByGroup            = wire.MsgQueueItemsByGroup
	MsgQueueStats                   = wire.MsgQueueStats
	MsgQueueGroupSketches           = wire.MsgQueueGroupSketches
	MsgQueueTelemetrySnapshot       = wire.MsgQueueTelemetrySnapshot
	MsgQueueClientDeathStats        = wire.MsgQueueClientDeathStats
	MsgQueueInspectBucket           = wire.MsgQueueInspectBucket
	MsgQueueInspectItem             = wire.MsgQueueInspectItem
	MsgQueueSetScopePriority        = wire.MsgQueueSetScopePriority
	MsgQueuePauseScope              = wire.MsgQueuePauseScope
	MsgQueueUnpauseScope            = wire.MsgQueueUnpauseScope
	MsgQueueIsScopePaused           = wire.MsgQueueIsScopePaused
	MsgQueueGetItem                 = wire.MsgQueueGetItem
	MsgQueuePeekPointer             = wire.MsgQueuePeekPointer
	MsgQueueScopeStats              = wire.MsgQueueScopeStats
	MsgQueueListPointers            = wire.MsgQueueListPointers
	MsgQueueReadyPointers           = wire.MsgQueueReadyPointers
	MsgQueueMutateItemByID          = wire.MsgQueueMutateItemByID
	MsgQueueGetSingleton            = wire.MsgQueueGetSingleton
	MsgQueueReleaseSingleton        = wire.MsgQueueReleaseSingleton
	MsgQueueInspectRun              = wire.MsgQueueInspectRun
	MsgQueueConfirmLeaseBatch       = wire.MsgQueueConfirmLeaseBatch
	MsgQueueAckLeaseBatch           = wire.MsgQueueAckLeaseBatch
	MsgQueueClaimWorkNode           = wire.MsgQueueClaimWorkNode
	MsgKVRange                      = wire.MsgKVRange
	MsgQueueEnqueueBatch            = wire.MsgQueueEnqueueBatch
	MinClientMsgID                  = wire.MinClientMsgID
	MaxClientMsgID                  = wire.MaxClientMsgID
	MinExtClientMsgID               = wire.MinExtClientMsgID
	MaxExtClientMsgID               = wire.MaxExtClientMsgID
	MaxSmallFrameBytes              = wire.MaxSmallFrameBytes
	DefaultCatchupChunkBytes        = wire.DefaultCatchupChunkBytes
	MaxEnqueueBatchItems            = wire.MaxEnqueueBatchItems
	IdemClaimNotFound               = wire.IdemClaimNotFound
	IdemClaimCreated                = wire.IdemClaimCreated
	IdemClaimExists                 = wire.IdemClaimExists
	IdemClaimTombstone              = wire.IdemClaimTombstone
	MaxPartSnapEntries              = wire.MaxPartSnapEntries
	MaxPartTailBatches              = wire.MaxPartTailBatches
	MaxPartBytesField               = wire.MaxPartBytesField
	MaxPartCursorBytes              = wire.MaxPartCursorBytes
	MaxPartWireErrMsgBytes          = wire.MaxPartWireErrMsgBytes
	MaxPartWireErrDataBytes         = wire.MaxPartWireErrDataBytes
	MinPartMigMsgID                 = wire.MinPartMigMsgID
	MaxPartMigMsgID                 = wire.MaxPartMigMsgID
	MsgPartSnapReadReq              = wire.MsgPartSnapReadReq
	MsgPartSnapReadResp             = wire.MsgPartSnapReadResp
	MsgPartSnapInstallReq           = wire.MsgPartSnapInstallReq
	MsgPartSnapInstallResp          = wire.MsgPartSnapInstallResp
	MsgPartTailFetchReq             = wire.MsgPartTailFetchReq
	MsgPartTailFetchResp            = wire.MsgPartTailFetchResp
	MsgPartTailInstallReq           = wire.MsgPartTailInstallReq
	MsgPartTailInstallResp          = wire.MsgPartTailInstallResp
	MsgPartFreezeReq                = wire.MsgPartFreezeReq
	MsgPartFreezeResp               = wire.MsgPartFreezeResp
	MsgPartStatusReq                = wire.MsgPartStatusReq
	MsgPartStatusResp               = wire.MsgPartStatusResp
	MsgPartActivateReq              = wire.MsgPartActivateReq
	MsgPartActivateResp             = wire.MsgPartActivateResp
	MsgPartUnfreezeReq              = wire.MsgPartUnfreezeReq
	MsgPartUnfreezeResp             = wire.MsgPartUnfreezeResp
	MsgPartReclaimReq               = wire.MsgPartReclaimReq
	MsgPartReclaimResp              = wire.MsgPartReclaimResp
	PartErrNone                     = wire.PartErrNone
	PartErrGeneric                  = wire.PartErrGeneric
	PartErrFrozen                   = wire.PartErrFrozen
	PartErrStaleEpoch               = wire.PartErrStaleEpoch
	PartErrFutureEpoch              = wire.PartErrFutureEpoch
	PartErrNotFound                 = wire.PartErrNotFound
	PartErrSeqGap                   = wire.PartErrSeqGap
	PartErrReclaimed                = wire.PartErrReclaimed
	PartErrTargetDead               = wire.PartErrTargetDead
	PartErrWire                     = wire.PartErrWire
	MaxQueueBulkResponseBytes       = wire.MaxQueueBulkResponseBytes
)

const (
	attributionFieldSize              = wire.AttributionFieldSize
	kvClientHeaderSize                = wire.KVClientHeaderSize
	kvMetaWireSize                    = wire.KVMetaWireSize
	maxCatchupDeltaChunkBytes         = wire.MaxCatchupDeltaChunkBytes
	replRecordHeaderBytes             = wire.ReplRecordHeaderBytes
	queueClientHeaderSize             = wire.QueueClientHeaderSize
	queuePointerKeyWireSize           = wire.QueuePointerKeyWireSize
	queueItemKeyWireSize              = wire.QueueItemKeyWireSize
	queueClaimedItemMinWireSize       = wire.QueueClaimedItemMinWireSize
	queueEnqueueReqMinWireSize        = wire.QueueEnqueueReqMinWireSize
	queueGroupJobSummaryWireSize      = wire.QueueGroupJobSummaryWireSize
	queueTopKeyEntryMinWireSize       = wire.QueueTopKeyEntryMinWireSize
	queuePointerSummaryWireSize       = wire.QueuePointerSummaryWireSize
	queueReadyEventWireSize           = wire.QueueReadyEventWireSize
	queueBucketRankingMinWireSize     = wire.QueueBucketRankingMinWireSize
	queueAccountTrafficWireSize       = wire.QueueAccountTrafficWireSize
	queueEnvTrafficWireSize           = wire.QueueEnvTrafficWireSize
	queueFunctionTrafficWireSize      = wire.QueueFunctionTrafficWireSize
	queueHotKeyTrafficWireSize        = wire.QueueHotKeyTrafficWireSize
	queueClientTrafficMinWireSize     = wire.QueueClientTrafficMinWireSize
	queueLittlesLawWireSize           = wire.QueueLittlesLawWireSize
	queueLatencyHeaderWireSize        = wire.QueueLatencyHeaderWireSize
	queueScopeLatencyWireSize         = wire.QueueScopeLatencyWireSize
	queueClientDeathEntryMinWireSize  = wire.QueueClientDeathEntryMinWireSize
	queuePeekPointerRespHeaderBytes   = wire.QueuePeekPointerRespHeaderBytes
	queueListPointersRespHeaderBytes  = wire.QueueListPointersRespHeaderBytes
	queueReadyPointersRespHeaderBytes = wire.QueueReadyPointersRespHeaderBytes
	queueItemsByGroupRespHeaderBytes  = wire.QueueItemsByGroupRespHeaderBytes
	queueEnqueueFlagTrackSingleton    = wire.QueueEnqueueFlagTrackSingleton
	queueEnqueueFlagFinalizeOnEmpty   = wire.QueueEnqueueFlagFinalizeOnEmpty
	queueClaimRespMaxHeaderBytes      = wire.QueueClaimRespMaxHeaderBytes
)

var (
	ErrKVBulkReadLimit                = wire.ErrKVBulkReadLimit
	ErrNotFenced                      = wire.ErrNotFenced
	ErrWrongShard                     = wire.ErrWrongShard
	ErrCatchupStalled                 = wire.ErrCatchupStalled
	ErrCatchupAborted                 = wire.ErrCatchupAborted
	ErrSnapshotUnsupported            = wire.ErrSnapshotUnsupported
	ErrSnapshotEngineMismatch         = wire.ErrSnapshotEngineMismatch
	ErrPeerUnavailable                = wire.ErrPeerUnavailable
	ErrReplicaClosed                  = wire.ErrReplicaClosed
	ErrNeedCatchup                    = wire.ErrNeedCatchup
	ErrInvalidMessage                 = wire.ErrInvalidMessage
	ErrIdemTombstone                  = wire.ErrIdemTombstone
	ErrIdemOverlayFull                = wire.ErrIdemOverlayFull
	ErrTransferInProgress             = wire.ErrTransferInProgress
	ErrPartitionMoved                 = wire.ErrPartitionMoved
	ErrPartFrozen                     = wire.ErrPartFrozen
	ErrPartStaleEpoch                 = wire.ErrPartStaleEpoch
	ErrPartFutureEpoch                = wire.ErrPartFutureEpoch
	ErrPartNotFound                   = wire.ErrPartNotFound
	ErrPartSeqGap                     = wire.ErrPartSeqGap
	ErrPartReclaimed                  = wire.ErrPartReclaimed
	ErrPartTargetDead                 = wire.ErrPartTargetDead
	ErrNotLeader                      = wire.ErrNotLeader
	ErrCircuitBreakerOpen             = wire.ErrCircuitBreakerOpen
	queueBulkResponseMaxBytesOverride = &wire.QueueBulkResponseMaxBytesOverride
)

// Exported function forwarding wrappers (1-line functions for inlining).
func WithAttribution(ctx context.Context, a Attribution) context.Context {
	return wire.WithAttribution(ctx, a)
}
func EncodeWireError(err error) WireError                     { return wire.EncodeWireError(err) }
func DecodeWireError(we WireError) error                      { return wire.DecodeWireError(we) }
func EncodeCreateRunReq(req CreateRunReq) ([]byte, error)     { return wire.EncodeCreateRunReq(req) }
func DecodeCreateRunReq(b []byte) (CreateRunReq, error)       { return wire.DecodeCreateRunReq(b) }
func EncodeCreateRunResp(resp CreateRunResp) ([]byte, error)  { return wire.EncodeCreateRunResp(resp) }
func DecodeCreateRunResp(b []byte) (CreateRunResp, error)     { return wire.DecodeCreateRunResp(b) }
func EncodeRunIDReq(req RunIDReq) []byte                      { return wire.EncodeRunIDReq(req) }
func DecodeRunIDReq(b []byte) (RunIDReq, error)               { return wire.DecodeRunIDReq(b) }
func EncodeErrorResp(err error) []byte                        { return wire.EncodeErrorResp(err) }
func DecodeErrorResp(b []byte) error                          { return wire.DecodeErrorResp(b) }
func EncodeBoolResp(val bool, err error) []byte               { return wire.EncodeBoolResp(val, err) }
func DecodeBoolResp(b []byte) (bool, error)                   { return wire.DecodeBoolResp(b) }
func EncodeByteMapResp(m map[string][]byte, err error) []byte { return wire.EncodeByteMapResp(m, err) }
func DecodeByteMapResp(b []byte) (map[string][]byte, error)   { return wire.DecodeByteMapResp(b) }
func EncodeLoadStepsWithIDsReq(req LoadStepsWithIDsReq) []byte {
	return wire.EncodeLoadStepsWithIDsReq(req)
}
func DecodeLoadStepsWithIDsReq(b []byte) (LoadStepsWithIDsReq, error) {
	return wire.DecodeLoadStepsWithIDsReq(b)
}
func EncodeLoadSectionsReq(req LoadSectionsReq) []byte        { return wire.EncodeLoadSectionsReq(req) }
func DecodeLoadSectionsReq(b []byte) (LoadSectionsReq, error) { return wire.DecodeLoadSectionsReq(b) }
func EncodeLoadSectionsResp(mask record.SectionMask, sec record.RecordSections, err error) []byte {
	return wire.EncodeLoadSectionsResp(mask, sec, err)
}
func DecodeLoadSectionsResp(b []byte) (record.RecordSections, error) {
	return wire.DecodeLoadSectionsResp(b)
}
func EncodeSaveStepReq(req SaveStepReq) []byte              { return wire.EncodeSaveStepReq(req) }
func DecodeSaveStepReq(b []byte) (SaveStepReq, error)       { return wire.DecodeSaveStepReq(b) }
func EncodeSavePendingReq(req SavePendingReq) []byte        { return wire.EncodeSavePendingReq(req) }
func DecodeSavePendingReq(b []byte) (SavePendingReq, error) { return wire.DecodeSavePendingReq(b) }
func EncodeUpdateMetadataReq(req UpdateMetadataReq) []byte  { return wire.EncodeUpdateMetadataReq(req) }
func DecodeUpdateMetadataReq(b []byte) (UpdateMetadataReq, error) {
	return wire.DecodeUpdateMetadataReq(b)
}
func EncodeIncrementMetadataSizeReq(req IncrementMetadataSizeReq) []byte {
	return wire.EncodeIncrementMetadataSizeReq(req)
}
func DecodeIncrementMetadataSizeReq(b []byte) (IncrementMetadataSizeReq, error) {
	return wire.DecodeIncrementMetadataSizeReq(b)
}
func EncodeUpdateStackReq(req UpdateStackReq) []byte          { return wire.EncodeUpdateStackReq(req) }
func DecodeUpdateStackReq(b []byte) (UpdateStackReq, error)   { return wire.DecodeUpdateStackReq(b) }
func EncodeDeleteRunReq(req DeleteRunReq) []byte              { return wire.EncodeDeleteRunReq(req) }
func DecodeDeleteRunReq(b []byte) (DeleteRunReq, error)       { return wire.DecodeDeleteRunReq(b) }
func EncodeSubRecordOpReq(req SubRecordOpReq) []byte          { return wire.EncodeSubRecordOpReq(req) }
func DecodeSubRecordOpReq(b []byte) (SubRecordOpReq, error)   { return wire.DecodeSubRecordOpReq(b) }
func EncodeSubRecordOpResp(resp SubRecordOpResp) []byte       { return wire.EncodeSubRecordOpResp(resp) }
func DecodeSubRecordOpResp(b []byte) (SubRecordOpResp, error) { return wire.DecodeSubRecordOpResp(b) }
func EncodeMailboxOpReq(req MailboxOpReq) ([]byte, error)     { return wire.EncodeMailboxOpReq(req) }
func DecodeMailboxOpReq(b []byte) (MailboxOpReq, error)       { return wire.DecodeMailboxOpReq(b) }
func EncodeMailboxOpResp(resp MailboxOpResp) ([]byte, error)  { return wire.EncodeMailboxOpResp(resp) }
func DecodeMailboxOpResp(b []byte) (MailboxOpResp, error)     { return wire.DecodeMailboxOpResp(b) }
func EncodeFinalizationClaimReq(req FinalizationClaimReq) ([]byte, error) {
	return wire.EncodeFinalizationClaimReq(req)
}
func DecodeFinalizationClaimReq(b []byte) (FinalizationClaimReq, error) {
	return wire.DecodeFinalizationClaimReq(b)
}
func EncodeFinalizationClaimResp(resp FinalizationClaimResp) []byte {
	return wire.EncodeFinalizationClaimResp(resp)
}
func DecodeFinalizationClaimResp(b []byte) (FinalizationClaimResp, error) {
	return wire.DecodeFinalizationClaimResp(b)
}
func EncodeIdemClaimReq(req IdemClaimReq) []byte          { return wire.EncodeIdemClaimReq(req) }
func DecodeIdemClaimReq(b []byte) (IdemClaimReq, error)   { return wire.DecodeIdemClaimReq(b) }
func EncodeIdemClaimResp(resp IdemClaimResp) []byte       { return wire.EncodeIdemClaimResp(resp) }
func DecodeIdemClaimResp(b []byte) (IdemClaimResp, error) { return wire.DecodeIdemClaimResp(b) }
func EncodeIdemLookupReq(req IdemLookupReq) []byte        { return wire.EncodeIdemLookupReq(req) }
func DecodeIdemLookupReq(b []byte) (IdemLookupReq, error) { return wire.DecodeIdemLookupReq(b) }
func EncodeReportReq(rep NodeReport) ([]byte, error)      { return wire.EncodeReportReq(rep) }
func DecodeReportReq(b []byte) (NodeReport, error)        { return wire.DecodeReportReq(b) }
func EncodeReportResp(reply ReportReply, err error) ([]byte, error) {
	return wire.EncodeReportResp(reply, err)
}
func DecodeReportResp(b []byte) (ReportReply, error)        { return wire.DecodeReportResp(b) }
func EncodeProposeReq(cmd topology.Command) ([]byte, error) { return wire.EncodeProposeReq(cmd) }
func DecodeProposeReq(b []byte) (topology.Command, error)   { return wire.DecodeProposeReq(b) }
func EncodeProposeResp(tbl *topology.Table, err error) ([]byte, error) {
	return wire.EncodeProposeResp(tbl, err)
}
func DecodeProposeResp(b []byte) (*topology.Table, error) { return wire.DecodeProposeResp(b) }
func EncodeGetTableReq(req GetTableReq) []byte            { return wire.EncodeGetTableReq(req) }
func DecodeGetTableReq(b []byte) (GetTableReq, error)     { return wire.DecodeGetTableReq(b) }
func EncodeGetTableResp(tbl *topology.Table, leaderAddr string, err error) ([]byte, error) {
	return wire.EncodeGetTableResp(tbl, leaderAddr, err)
}
func DecodeGetTableResp(b []byte) (*topology.Table, string, error) { return wire.DecodeGetTableResp(b) }
func EncodeWatchTableReq(req WatchTableReq) []byte                 { return wire.EncodeWatchTableReq(req) }
func DecodeWatchTableReq(b []byte) (WatchTableReq, error)          { return wire.DecodeWatchTableReq(b) }
func EncodeWatchTableResp(tbl *topology.Table, leaderAddr string, err error) ([]byte, error) {
	return wire.EncodeWatchTableResp(tbl, leaderAddr, err)
}
func DecodeWatchTableResp(b []byte) (*topology.Table, string, error) {
	return wire.DecodeWatchTableResp(b)
}
func EncodeAdminAddEpochReq(req AdminAddEpochReq) []byte { return wire.EncodeAdminAddEpochReq(req) }
func DecodeAdminAddEpochReq(b []byte) (AdminAddEpochReq, error) {
	return wire.DecodeAdminAddEpochReq(b)
}
func EncodeAdminTransferPrimaryReq(req AdminTransferPrimaryReq) []byte {
	return wire.EncodeAdminTransferPrimaryReq(req)
}
func DecodeAdminTransferPrimaryReq(b []byte) (AdminTransferPrimaryReq, error) {
	return wire.DecodeAdminTransferPrimaryReq(b)
}
func EncodeAdminMoveShardReq(req AdminMoveShardReq) []byte { return wire.EncodeAdminMoveShardReq(req) }
func DecodeAdminMoveShardReq(b []byte) (AdminMoveShardReq, error) {
	return wire.DecodeAdminMoveShardReq(b)
}
func EncodeAdminDrainNodeReq(req AdminDrainNodeReq) []byte { return wire.EncodeAdminDrainNodeReq(req) }
func DecodeAdminDrainNodeReq(b []byte) (AdminDrainNodeReq, error) {
	return wire.DecodeAdminDrainNodeReq(b)
}
func EncodeAdminForceRemoveMemberReq(req AdminForceRemoveMemberReq) []byte {
	return wire.EncodeAdminForceRemoveMemberReq(req)
}
func DecodeAdminForceRemoveMemberReq(b []byte) (AdminForceRemoveMemberReq, error) {
	return wire.DecodeAdminForceRemoveMemberReq(b)
}
func EncodeAdminForceElectReq(req AdminForceElectReq) []byte {
	return wire.EncodeAdminForceElectReq(req)
}
func DecodeAdminForceElectReq(b []byte) (AdminForceElectReq, error) {
	return wire.DecodeAdminForceElectReq(b)
}
func EncodeAdminRemoveNodeReq(req AdminRemoveNodeReq) []byte {
	return wire.EncodeAdminRemoveNodeReq(req)
}
func DecodeAdminRemoveNodeReq(b []byte) (AdminRemoveNodeReq, error) {
	return wire.DecodeAdminRemoveNodeReq(b)
}
func EncodeAdminClearNodeDegradedReq(req AdminClearNodeDegradedReq) []byte {
	return wire.EncodeAdminClearNodeDegradedReq(req)
}
func DecodeAdminClearNodeDegradedReq(b []byte) (AdminClearNodeDegradedReq, error) {
	return wire.DecodeAdminClearNodeDegradedReq(b)
}
func CodecTrailingBytesIgnored() uint64                 { return wire.CodecTrailingBytesIgnored() }
func EncodeReplBatch(m ReplBatchMsg) []byte             { return wire.EncodeReplBatch(m) }
func DecodeReplBatch(b []byte) (ReplBatchMsg, error)    { return wire.DecodeReplBatch(b) }
func EncodeReplAck(m ReplAckMsg) []byte                 { return wire.EncodeReplAck(m) }
func DecodeReplAck(b []byte) (ReplAckMsg, error)        { return wire.DecodeReplAck(b) }
func EncodeCatchupStartReq(m CatchupStartReqMsg) []byte { return wire.EncodeCatchupStartReq(m) }
func DecodeCatchupStartReq(b []byte) (CatchupStartReqMsg, error) {
	return wire.DecodeCatchupStartReq(b)
}
func EncodeCatchupStartResp(m CatchupStartRespMsg) []byte { return wire.EncodeCatchupStartResp(m) }
func DecodeCatchupStartResp(b []byte) (CatchupStartRespMsg, error) {
	return wire.DecodeCatchupStartResp(b)
}
func EncodeCatchupDeltaChunkReq(m CatchupDeltaChunkReqMsg) []byte {
	return wire.EncodeCatchupDeltaChunkReq(m)
}
func DecodeCatchupDeltaChunkReq(b []byte) (CatchupDeltaChunkReqMsg, error) {
	return wire.DecodeCatchupDeltaChunkReq(b)
}
func EncodeCatchupDeltaChunkResp(m CatchupDeltaChunkRespMsg) []byte {
	return wire.EncodeCatchupDeltaChunkResp(m)
}
func DecodeCatchupDeltaChunkResp(b []byte) (CatchupDeltaChunkRespMsg, error) {
	return wire.DecodeCatchupDeltaChunkResp(b)
}
func EncodeCatchupLiveBatch(m CatchupLiveBatchMsg) []byte { return wire.EncodeCatchupLiveBatch(m) }
func DecodeCatchupLiveBatch(b []byte) (CatchupLiveBatchMsg, error) {
	return wire.DecodeCatchupLiveBatch(b)
}
func EncodeCatchupLiveAck(m CatchupLiveAckMsg) []byte          { return wire.EncodeCatchupLiveAck(m) }
func DecodeCatchupLiveAck(b []byte) (CatchupLiveAckMsg, error) { return wire.DecodeCatchupLiveAck(b) }
func EncodeCatchupChunkReq(m CatchupChunkReqMsg) []byte        { return wire.EncodeCatchupChunkReq(m) }
func DecodeCatchupChunkReq(b []byte) (CatchupChunkReqMsg, error) {
	return wire.DecodeCatchupChunkReq(b)
}
func EncodeCatchupChunkResp(m CatchupChunkRespMsg) []byte { return wire.EncodeCatchupChunkResp(m) }
func DecodeCatchupChunkResp(b []byte) (CatchupChunkRespMsg, error) {
	return wire.DecodeCatchupChunkResp(b)
}
func EncodeCatchupDoneReq(m CatchupDoneReqMsg) []byte          { return wire.EncodeCatchupDoneReq(m) }
func DecodeCatchupDoneReq(b []byte) (CatchupDoneReqMsg, error) { return wire.DecodeCatchupDoneReq(b) }
func EncodeCatchupDoneResp(m CatchupDoneRespMsg) []byte        { return wire.EncodeCatchupDoneResp(m) }
func DecodeCatchupDoneResp(b []byte) (CatchupDoneRespMsg, error) {
	return wire.DecodeCatchupDoneResp(b)
}
func EncodeTransferPrimaryReq(m TransferPrimaryReqMsg) []byte {
	return wire.EncodeTransferPrimaryReq(m)
}
func DecodeTransferPrimaryReq(b []byte) (TransferPrimaryReqMsg, error) {
	return wire.DecodeTransferPrimaryReq(b)
}
func EncodeTransferPrimaryResp(m TransferPrimaryRespMsg) []byte {
	return wire.EncodeTransferPrimaryResp(m)
}
func DecodeTransferPrimaryResp(b []byte) (TransferPrimaryRespMsg, error) {
	return wire.DecodeTransferPrimaryResp(b)
}
func EncodePrimaryShrinkReq(m PrimaryShrinkReqMsg) []byte { return wire.EncodePrimaryShrinkReq(m) }
func DecodePrimaryShrinkReq(b []byte) (PrimaryShrinkReqMsg, error) {
	return wire.DecodePrimaryShrinkReq(b)
}
func EncodePrimaryShrinkResp(m PrimaryShrinkRespMsg) []byte { return wire.EncodePrimaryShrinkResp(m) }
func DecodePrimaryShrinkResp(b []byte) (PrimaryShrinkRespMsg, error) {
	return wire.DecodePrimaryShrinkResp(b)
}
func EncodeLeaderTimeoutShrinkReq(m LeaderTimeoutShrinkReqMsg) []byte {
	return wire.EncodeLeaderTimeoutShrinkReq(m)
}
func DecodeLeaderTimeoutShrinkReq(b []byte) (LeaderTimeoutShrinkReqMsg, error) {
	return wire.DecodeLeaderTimeoutShrinkReq(b)
}
func EncodeLeaderTimeoutShrinkResp(m LeaderTimeoutShrinkRespMsg) []byte {
	return wire.EncodeLeaderTimeoutShrinkResp(m)
}
func DecodeLeaderTimeoutShrinkResp(b []byte) (LeaderTimeoutShrinkRespMsg, error) {
	return wire.DecodeLeaderTimeoutShrinkResp(b)
}
func EncodeIdemTombstoneReq(m IdemTombstoneReqMsg) []byte { return wire.EncodeIdemTombstoneReq(m) }
func DecodeIdemTombstoneReq(b []byte) (IdemTombstoneReqMsg, error) {
	return wire.DecodeIdemTombstoneReq(b)
}
func EncodeIdemTombstoneResp(m IdemTombstoneRespMsg) []byte { return wire.EncodeIdemTombstoneResp(m) }
func DecodeIdemTombstoneResp(b []byte) (IdemTombstoneRespMsg, error) {
	return wire.DecodeIdemTombstoneResp(b)
}
func EncodeNotPrimaryError(e NotPrimaryError) []byte          { return wire.EncodeNotPrimaryError(e) }
func DecodeNotPrimaryError(b []byte) (NotPrimaryError, error) { return wire.DecodeNotPrimaryError(b) }
func EncodeWrongShardError(e WrongShardError) []byte          { return wire.EncodeWrongShardError(e) }
func DecodeWrongShardError(b []byte) (WrongShardError, error) { return wire.DecodeWrongShardError(b) }
func EncodePartitionMovedError(e PartitionMovedError) []byte {
	return wire.EncodePartitionMovedError(e)
}
func DecodePartitionMovedError(b []byte) (PartitionMovedError, error) {
	return wire.DecodePartitionMovedError(b)
}
func EncodeKVGetReq(req KVGetReq) ([]byte, error)           { return wire.EncodeKVGetReq(req) }
func DecodeKVGetReq(b []byte) (KVGetReq, error)             { return wire.DecodeKVGetReq(b) }
func EncodeKVGetResp(resp KVGetResp) ([]byte, error)        { return wire.EncodeKVGetResp(resp) }
func DecodeKVGetResp(b []byte) (KVGetResp, error)           { return wire.DecodeKVGetResp(b) }
func EncodeKVSetReq(req KVSetReq) ([]byte, error)           { return wire.EncodeKVSetReq(req) }
func DecodeKVSetReq(b []byte) (KVSetReq, error)             { return wire.DecodeKVSetReq(b) }
func EncodeKVSetResp(resp KVSetResp) ([]byte, error)        { return wire.EncodeKVSetResp(resp) }
func DecodeKVSetResp(b []byte) (KVSetResp, error)           { return wire.DecodeKVSetResp(b) }
func EncodeKVDeleteReq(req KVDeleteReq) ([]byte, error)     { return wire.EncodeKVDeleteReq(req) }
func DecodeKVDeleteReq(b []byte) (KVDeleteReq, error)       { return wire.DecodeKVDeleteReq(b) }
func EncodeKVDeleteResp(resp KVDeleteResp) ([]byte, error)  { return wire.EncodeKVDeleteResp(resp) }
func DecodeKVDeleteResp(b []byte) (KVDeleteResp, error)     { return wire.DecodeKVDeleteResp(b) }
func EncodeKVExtendReq(req KVExtendReq) ([]byte, error)     { return wire.EncodeKVExtendReq(req) }
func DecodeKVExtendReq(b []byte) (KVExtendReq, error)       { return wire.DecodeKVExtendReq(b) }
func EncodeKVExtendResp(resp KVExtendResp) ([]byte, error)  { return wire.EncodeKVExtendResp(resp) }
func DecodeKVExtendResp(b []byte) (KVExtendResp, error)     { return wire.DecodeKVExtendResp(b) }
func EncodeKVListPushReq(req KVListPushReq) ([]byte, error) { return wire.EncodeKVListPushReq(req) }
func DecodeKVListPushReq(b []byte) (KVListPushReq, error)   { return wire.DecodeKVListPushReq(b) }
func EncodeKVListPushResp(resp KVListPushResp) ([]byte, error) {
	return wire.EncodeKVListPushResp(resp)
}
func DecodeKVListPushResp(b []byte) (KVListPushResp, error) { return wire.DecodeKVListPushResp(b) }
func EncodeKVListPeekReq(req KVListPeekReq) ([]byte, error) { return wire.EncodeKVListPeekReq(req) }
func DecodeKVListPeekReq(b []byte) (KVListPeekReq, error)   { return wire.DecodeKVListPeekReq(b) }
func EncodeKVListPeekResp(resp KVListPeekResp) ([]byte, error) {
	return wire.EncodeKVListPeekResp(resp)
}
func DecodeKVListPeekResp(b []byte) (KVListPeekResp, error) { return wire.DecodeKVListPeekResp(b) }
func EncodeKVListRemoveReq(req KVListRemoveReq) ([]byte, error) {
	return wire.EncodeKVListRemoveReq(req)
}
func DecodeKVListRemoveReq(b []byte) (KVListRemoveReq, error) { return wire.DecodeKVListRemoveReq(b) }
func EncodeKVListRemoveResp(resp KVListRemoveResp) ([]byte, error) {
	return wire.EncodeKVListRemoveResp(resp)
}
func DecodeKVListRemoveResp(b []byte) (KVListRemoveResp, error) {
	return wire.DecodeKVListRemoveResp(b)
}
func EncodeKVListClearReq(req KVListClearReq) ([]byte, error) { return wire.EncodeKVListClearReq(req) }
func DecodeKVListClearReq(b []byte) (KVListClearReq, error)   { return wire.DecodeKVListClearReq(b) }
func EncodeKVListClearResp(resp KVListClearResp) ([]byte, error) {
	return wire.EncodeKVListClearResp(resp)
}
func DecodeKVListClearResp(b []byte) (KVListClearResp, error) { return wire.DecodeKVListClearResp(b) }
func EncodeKVListStatReq(req KVListStatReq) ([]byte, error)   { return wire.EncodeKVListStatReq(req) }
func DecodeKVListStatReq(b []byte) (KVListStatReq, error)     { return wire.DecodeKVListStatReq(b) }
func EncodeKVListStatResp(resp KVListStatResp) ([]byte, error) {
	return wire.EncodeKVListStatResp(resp)
}
func DecodeKVListStatResp(b []byte) (KVListStatResp, error) { return wire.DecodeKVListStatResp(b) }
func EncodeKVRangeReq(req KVRangeReq) ([]byte, error)       { return wire.EncodeKVRangeReq(req) }
func DecodeKVRangeReq(b []byte) (KVRangeReq, error)         { return wire.DecodeKVRangeReq(b) }
func EncodeKVRangeResp(resp KVRangeResp) ([]byte, error)    { return wire.EncodeKVRangeResp(resp) }
func DecodeKVRangeResp(b []byte) (KVRangeResp, error)       { return wire.DecodeKVRangeResp(b) }
func IsClientMessageID(msgID uint8) bool                    { return wire.IsClientMessageID(msgID) }
func EncodeAdminMovePartitionReq(req AdminMovePartitionReq) []byte {
	return wire.EncodeAdminMovePartitionReq(req)
}
func DecodeAdminMovePartitionReq(b []byte) (AdminMovePartitionReq, error) {
	return wire.DecodeAdminMovePartitionReq(b)
}
func EncodeAdminMovePartitionResp(resp AdminMovePartitionResp) []byte {
	return wire.EncodeAdminMovePartitionResp(resp)
}
func DecodeAdminMovePartitionResp(b []byte) (AdminMovePartitionResp, error) {
	return wire.DecodeAdminMovePartitionResp(b)
}
func EncodePartSnapReadReq(m PartSnapReadReq) []byte          { return wire.EncodePartSnapReadReq(m) }
func DecodePartSnapReadReq(b []byte) (PartSnapReadReq, error) { return wire.DecodePartSnapReadReq(b) }
func EncodePartSnapReadResp(m PartSnapReadResp) []byte        { return wire.EncodePartSnapReadResp(m) }
func DecodePartSnapReadResp(b []byte) (PartSnapReadResp, error) {
	return wire.DecodePartSnapReadResp(b)
}
func EncodePartSnapInstallReq(m PartSnapInstallReq) []byte { return wire.EncodePartSnapInstallReq(m) }
func DecodePartSnapInstallReq(b []byte) (PartSnapInstallReq, error) {
	return wire.DecodePartSnapInstallReq(b)
}
func EncodePartSnapInstallResp(m PartSnapInstallResp) []byte {
	return wire.EncodePartSnapInstallResp(m)
}
func DecodePartSnapInstallResp(b []byte) (PartSnapInstallResp, error) {
	return wire.DecodePartSnapInstallResp(b)
}
func EncodePartTailFetchReq(m PartTailFetchReq) []byte { return wire.EncodePartTailFetchReq(m) }
func DecodePartTailFetchReq(b []byte) (PartTailFetchReq, error) {
	return wire.DecodePartTailFetchReq(b)
}
func EncodePartTailFetchResp(m PartTailFetchResp) []byte { return wire.EncodePartTailFetchResp(m) }
func DecodePartTailFetchResp(b []byte) (PartTailFetchResp, error) {
	return wire.DecodePartTailFetchResp(b)
}
func EncodePartTailInstallReq(m PartTailInstallReq) []byte { return wire.EncodePartTailInstallReq(m) }
func DecodePartTailInstallReq(b []byte) (PartTailInstallReq, error) {
	return wire.DecodePartTailInstallReq(b)
}
func EncodePartTailInstallResp(m PartTailInstallResp) []byte {
	return wire.EncodePartTailInstallResp(m)
}
func DecodePartTailInstallResp(b []byte) (PartTailInstallResp, error) {
	return wire.DecodePartTailInstallResp(b)
}
func EncodePartFreezeReq(m PartFreezeReq) []byte              { return wire.EncodePartFreezeReq(m) }
func DecodePartFreezeReq(b []byte) (PartFreezeReq, error)     { return wire.DecodePartFreezeReq(b) }
func EncodePartFreezeResp(m PartFreezeResp) []byte            { return wire.EncodePartFreezeResp(m) }
func DecodePartFreezeResp(b []byte) (PartFreezeResp, error)   { return wire.DecodePartFreezeResp(b) }
func EncodePartStatusReq(m PartStatusReq) []byte              { return wire.EncodePartStatusReq(m) }
func DecodePartStatusReq(b []byte) (PartStatusReq, error)     { return wire.DecodePartStatusReq(b) }
func EncodePartStatusResp(m PartStatusResp) []byte            { return wire.EncodePartStatusResp(m) }
func DecodePartStatusResp(b []byte) (PartStatusResp, error)   { return wire.DecodePartStatusResp(b) }
func EncodePartActivateReq(m PartActivateReq) []byte          { return wire.EncodePartActivateReq(m) }
func DecodePartActivateReq(b []byte) (PartActivateReq, error) { return wire.DecodePartActivateReq(b) }
func EncodePartActivateResp(m PartActivateResp) []byte        { return wire.EncodePartActivateResp(m) }
func DecodePartActivateResp(b []byte) (PartActivateResp, error) {
	return wire.DecodePartActivateResp(b)
}
func EncodePartUnfreezeReq(m PartUnfreezeReq) []byte          { return wire.EncodePartUnfreezeReq(m) }
func DecodePartUnfreezeReq(b []byte) (PartUnfreezeReq, error) { return wire.DecodePartUnfreezeReq(b) }
func EncodePartUnfreezeResp(m PartUnfreezeResp) []byte        { return wire.EncodePartUnfreezeResp(m) }
func DecodePartUnfreezeResp(b []byte) (PartUnfreezeResp, error) {
	return wire.DecodePartUnfreezeResp(b)
}
func EncodePartReclaimReq(m PartReclaimReq) []byte            { return wire.EncodePartReclaimReq(m) }
func DecodePartReclaimReq(b []byte) (PartReclaimReq, error)   { return wire.DecodePartReclaimReq(b) }
func EncodePartReclaimResp(m PartReclaimResp) []byte          { return wire.EncodePartReclaimResp(m) }
func DecodePartReclaimResp(b []byte) (PartReclaimResp, error) { return wire.DecodePartReclaimResp(b) }
func IsPartitionMigrationMessageID(msgID uint8) bool {
	return wire.IsPartitionMigrationMessageID(msgID)
}
func EncodePartError(err error) PartWireError { return wire.EncodePartError(err) }
func DecodePartError(pe PartWireError) error  { return wire.DecodePartError(pe) }
func EncodeQueueEnqueueReq(req QueueEnqueueReq) ([]byte, error) {
	return wire.EncodeQueueEnqueueReq(req)
}
func DecodeQueueEnqueueReq(b []byte) (QueueEnqueueReq, error) { return wire.DecodeQueueEnqueueReq(b) }
func EncodeQueueEnqueueResp(resp QueueEnqueueResp) ([]byte, error) {
	return wire.EncodeQueueEnqueueResp(resp)
}
func DecodeQueueEnqueueResp(b []byte) (QueueEnqueueResp, error) {
	return wire.DecodeQueueEnqueueResp(b)
}
func EncodeQueueClaimBatchReq(req QueueClaimBatchReq) ([]byte, error) {
	return wire.EncodeQueueClaimBatchReq(req)
}
func DecodeQueueClaimBatchReq(b []byte) (QueueClaimBatchReq, error) {
	return wire.DecodeQueueClaimBatchReq(b)
}
func EncodeQueueClaimBatchResp(resp QueueClaimBatchResp) ([]byte, error) {
	return wire.EncodeQueueClaimBatchResp(resp)
}
func DecodeQueueClaimBatchResp(b []byte) (QueueClaimBatchResp, error) {
	return wire.DecodeQueueClaimBatchResp(b)
}
func EncodeQueueClaimWorkReq(req QueueClaimWorkReq) ([]byte, error) {
	return wire.EncodeQueueClaimWorkReq(req)
}
func DecodeQueueClaimWorkReq(b []byte) (QueueClaimWorkReq, error) {
	return wire.DecodeQueueClaimWorkReq(b)
}
func EncodeQueueClaimWorkResp(resp QueueClaimWorkResp) ([]byte, error) {
	return wire.EncodeQueueClaimWorkResp(resp)
}
func DecodeQueueClaimWorkResp(b []byte) (QueueClaimWorkResp, error) {
	return wire.DecodeQueueClaimWorkResp(b)
}
func EncodeQueueConfirmLeaseReq(req QueueConfirmLeaseReq) ([]byte, error) {
	return wire.EncodeQueueConfirmLeaseReq(req)
}
func DecodeQueueConfirmLeaseReq(b []byte) (QueueConfirmLeaseReq, error) {
	return wire.DecodeQueueConfirmLeaseReq(b)
}
func EncodeQueueConfirmLeaseResp(resp QueueConfirmLeaseResp) ([]byte, error) {
	return wire.EncodeQueueConfirmLeaseResp(resp)
}
func DecodeQueueConfirmLeaseResp(b []byte) (QueueConfirmLeaseResp, error) {
	return wire.DecodeQueueConfirmLeaseResp(b)
}
func EncodeQueueExtendLeaseReq(req QueueExtendLeaseReq) ([]byte, error) {
	return wire.EncodeQueueExtendLeaseReq(req)
}
func DecodeQueueExtendLeaseReq(b []byte) (QueueExtendLeaseReq, error) {
	return wire.DecodeQueueExtendLeaseReq(b)
}
func EncodeQueueExtendLeaseResp(resp QueueExtendLeaseResp) ([]byte, error) {
	return wire.EncodeQueueExtendLeaseResp(resp)
}
func DecodeQueueExtendLeaseResp(b []byte) (QueueExtendLeaseResp, error) {
	return wire.DecodeQueueExtendLeaseResp(b)
}
func EncodeQueueAckLeaseReq(req QueueAckLeaseReq) ([]byte, error) {
	return wire.EncodeQueueAckLeaseReq(req)
}
func DecodeQueueAckLeaseReq(b []byte) (QueueAckLeaseReq, error) {
	return wire.DecodeQueueAckLeaseReq(b)
}
func EncodeQueueAckLeaseResp(resp QueueAckLeaseResp) ([]byte, error) {
	return wire.EncodeQueueAckLeaseResp(resp)
}
func DecodeQueueAckLeaseResp(b []byte) (QueueAckLeaseResp, error) {
	return wire.DecodeQueueAckLeaseResp(b)
}
func EncodeQueueRequeueReq(req QueueRequeueReq) ([]byte, error) {
	return wire.EncodeQueueRequeueReq(req)
}
func DecodeQueueRequeueReq(b []byte) (QueueRequeueReq, error) { return wire.DecodeQueueRequeueReq(b) }
func EncodeQueueRequeueResp(resp QueueRequeueResp) ([]byte, error) {
	return wire.EncodeQueueRequeueResp(resp)
}
func DecodeQueueRequeueResp(b []byte) (QueueRequeueResp, error) {
	return wire.DecodeQueueRequeueResp(b)
}
func EncodeQueueUnclaimAndParkReq(req QueueUnclaimAndParkReq) ([]byte, error) {
	return wire.EncodeQueueUnclaimAndParkReq(req)
}
func DecodeQueueUnclaimAndParkReq(b []byte) (QueueUnclaimAndParkReq, error) {
	return wire.DecodeQueueUnclaimAndParkReq(b)
}
func EncodeQueueUnclaimAndParkResp(resp QueueUnclaimAndParkResp) ([]byte, error) {
	return wire.EncodeQueueUnclaimAndParkResp(resp)
}
func DecodeQueueUnclaimAndParkResp(b []byte) (QueueUnclaimAndParkResp, error) {
	return wire.DecodeQueueUnclaimAndParkResp(b)
}
func EncodeQueueCommitLeaseReq(req QueueCommitLeaseReq) ([]byte, error) {
	return wire.EncodeQueueCommitLeaseReq(req)
}
func DecodeQueueCommitLeaseReq(b []byte) (QueueCommitLeaseReq, error) {
	return wire.DecodeQueueCommitLeaseReq(b)
}
func EncodeQueueCommitLeaseResp(resp QueueCommitLeaseResp) ([]byte, error) {
	return wire.EncodeQueueCommitLeaseResp(resp)
}
func DecodeQueueCommitLeaseResp(b []byte) (QueueCommitLeaseResp, error) {
	return wire.DecodeQueueCommitLeaseResp(b)
}
func EncodeQueueCancelItemReq(req QueueCancelItemReq) ([]byte, error) {
	return wire.EncodeQueueCancelItemReq(req)
}
func DecodeQueueCancelItemReq(b []byte) (QueueCancelItemReq, error) {
	return wire.DecodeQueueCancelItemReq(b)
}
func EncodeQueueCancelItemResp(resp QueueCancelItemResp) ([]byte, error) {
	return wire.EncodeQueueCancelItemResp(resp)
}
func DecodeQueueCancelItemResp(b []byte) (QueueCancelItemResp, error) {
	return wire.DecodeQueueCancelItemResp(b)
}
func EncodeQueueCancelPointerReq(req QueueCancelPointerReq) ([]byte, error) {
	return wire.EncodeQueueCancelPointerReq(req)
}
func DecodeQueueCancelPointerReq(b []byte) (QueueCancelPointerReq, error) {
	return wire.DecodeQueueCancelPointerReq(b)
}
func EncodeQueueCancelPointerResp(resp QueueCancelPointerResp) ([]byte, error) {
	return wire.EncodeQueueCancelPointerResp(resp)
}
func DecodeQueueCancelPointerResp(b []byte) (QueueCancelPointerResp, error) {
	return wire.DecodeQueueCancelPointerResp(b)
}
func EncodeQueueCancelGroupReq(req QueueCancelGroupReq) ([]byte, error) {
	return wire.EncodeQueueCancelGroupReq(req)
}
func DecodeQueueCancelGroupReq(b []byte) (QueueCancelGroupReq, error) {
	return wire.DecodeQueueCancelGroupReq(b)
}
func EncodeQueueCancelGroupResp(resp QueueCancelGroupResp) ([]byte, error) {
	return wire.EncodeQueueCancelGroupResp(resp)
}
func DecodeQueueCancelGroupResp(b []byte) (QueueCancelGroupResp, error) {
	return wire.DecodeQueueCancelGroupResp(b)
}
func EncodeQueueBulkCancelReq(req QueueBulkCancelReq) ([]byte, error) {
	return wire.EncodeQueueBulkCancelReq(req)
}
func DecodeQueueBulkCancelReq(b []byte) (QueueBulkCancelReq, error) {
	return wire.DecodeQueueBulkCancelReq(b)
}
func EncodeQueueBulkCancelResp(resp QueueBulkCancelResp) ([]byte, error) {
	return wire.EncodeQueueBulkCancelResp(resp)
}
func DecodeQueueBulkCancelResp(b []byte) (QueueBulkCancelResp, error) {
	return wire.DecodeQueueBulkCancelResp(b)
}
func EncodeQueueParkBucketReq(req QueueParkBucketReq) ([]byte, error) {
	return wire.EncodeQueueParkBucketReq(req)
}
func DecodeQueueParkBucketReq(b []byte) (QueueParkBucketReq, error) {
	return wire.DecodeQueueParkBucketReq(b)
}
func EncodeQueueParkBucketResp(resp QueueParkBucketResp) ([]byte, error) {
	return wire.EncodeQueueParkBucketResp(resp)
}
func DecodeQueueParkBucketResp(b []byte) (QueueParkBucketResp, error) {
	return wire.DecodeQueueParkBucketResp(b)
}
func EncodeQueueWakeGroupReq(req QueueWakeGroupReq) ([]byte, error) {
	return wire.EncodeQueueWakeGroupReq(req)
}
func DecodeQueueWakeGroupReq(b []byte) (QueueWakeGroupReq, error) {
	return wire.DecodeQueueWakeGroupReq(b)
}
func EncodeQueueWakeGroupResp(resp QueueWakeGroupResp) ([]byte, error) {
	return wire.EncodeQueueWakeGroupResp(resp)
}
func DecodeQueueWakeGroupResp(b []byte) (QueueWakeGroupResp, error) {
	return wire.DecodeQueueWakeGroupResp(b)
}
func EncodeQueueScavengeReq(req QueueScavengeReq) ([]byte, error) {
	return wire.EncodeQueueScavengeReq(req)
}
func DecodeQueueScavengeReq(b []byte) (QueueScavengeReq, error) {
	return wire.DecodeQueueScavengeReq(b)
}
func EncodeQueueScavengeResp(resp QueueScavengeResp) ([]byte, error) {
	return wire.EncodeQueueScavengeResp(resp)
}
func DecodeQueueScavengeResp(b []byte) (QueueScavengeResp, error) {
	return wire.DecodeQueueScavengeResp(b)
}
func EncodeQueueItemsByGroupReq(req QueueItemsByGroupReq) ([]byte, error) {
	return wire.EncodeQueueItemsByGroupReq(req)
}
func DecodeQueueItemsByGroupReq(b []byte) (QueueItemsByGroupReq, error) {
	return wire.DecodeQueueItemsByGroupReq(b)
}
func EncodeQueueItemsByGroupResp(resp QueueItemsByGroupResp) ([]byte, error) {
	return wire.EncodeQueueItemsByGroupResp(resp)
}
func DecodeQueueItemsByGroupResp(b []byte) (QueueItemsByGroupResp, error) {
	return wire.DecodeQueueItemsByGroupResp(b)
}
func EncodeQueueStatsReq(req QueueStatsReq) ([]byte, error) { return wire.EncodeQueueStatsReq(req) }
func DecodeQueueStatsReq(b []byte) (QueueStatsReq, error)   { return wire.DecodeQueueStatsReq(b) }
func EncodeQueueStatsResp(resp QueueStatsResp) ([]byte, error) {
	return wire.EncodeQueueStatsResp(resp)
}
func DecodeQueueStatsResp(b []byte) (QueueStatsResp, error) { return wire.DecodeQueueStatsResp(b) }
func EncodeQueueGroupSketchesReq(req QueueGroupSketchesReq) ([]byte, error) {
	return wire.EncodeQueueGroupSketchesReq(req)
}
func DecodeQueueGroupSketchesReq(b []byte) (QueueGroupSketchesReq, error) {
	return wire.DecodeQueueGroupSketchesReq(b)
}
func EncodeQueueGroupSketchesResp(resp QueueGroupSketchesResp) ([]byte, error) {
	return wire.EncodeQueueGroupSketchesResp(resp)
}
func DecodeQueueGroupSketchesResp(b []byte) (QueueGroupSketchesResp, error) {
	return wire.DecodeQueueGroupSketchesResp(b)
}
func EncodeQueueTelemetrySnapshotReq(req QueueTelemetrySnapshotReq) ([]byte, error) {
	return wire.EncodeQueueTelemetrySnapshotReq(req)
}
func DecodeQueueTelemetrySnapshotReq(b []byte) (QueueTelemetrySnapshotReq, error) {
	return wire.DecodeQueueTelemetrySnapshotReq(b)
}
func EncodeQueueTelemetrySnapshotResp(resp QueueTelemetrySnapshotResp) ([]byte, error) {
	return wire.EncodeQueueTelemetrySnapshotResp(resp)
}
func DecodeQueueTelemetrySnapshotResp(b []byte) (QueueTelemetrySnapshotResp, error) {
	return wire.DecodeQueueTelemetrySnapshotResp(b)
}
func EncodeQueueClientDeathStatsReq(req QueueClientDeathStatsReq) ([]byte, error) {
	return wire.EncodeQueueClientDeathStatsReq(req)
}
func DecodeQueueClientDeathStatsReq(b []byte) (QueueClientDeathStatsReq, error) {
	return wire.DecodeQueueClientDeathStatsReq(b)
}
func EncodeQueueClientDeathStatsResp(resp QueueClientDeathStatsResp) ([]byte, error) {
	return wire.EncodeQueueClientDeathStatsResp(resp)
}
func DecodeQueueClientDeathStatsResp(b []byte) (QueueClientDeathStatsResp, error) {
	return wire.DecodeQueueClientDeathStatsResp(b)
}
func EncodeQueueInspectBucketReq(req QueueInspectBucketReq) ([]byte, error) {
	return wire.EncodeQueueInspectBucketReq(req)
}
func DecodeQueueInspectBucketReq(b []byte) (QueueInspectBucketReq, error) {
	return wire.DecodeQueueInspectBucketReq(b)
}
func EncodeQueueInspectBucketResp(resp QueueInspectBucketResp) ([]byte, error) {
	return wire.EncodeQueueInspectBucketResp(resp)
}
func DecodeQueueInspectBucketResp(b []byte) (QueueInspectBucketResp, error) {
	return wire.DecodeQueueInspectBucketResp(b)
}
func EncodeQueueInspectItemReq(req QueueInspectItemReq) ([]byte, error) {
	return wire.EncodeQueueInspectItemReq(req)
}
func DecodeQueueInspectItemReq(b []byte) (QueueInspectItemReq, error) {
	return wire.DecodeQueueInspectItemReq(b)
}
func EncodeQueueInspectItemResp(resp QueueInspectItemResp) ([]byte, error) {
	return wire.EncodeQueueInspectItemResp(resp)
}
func DecodeQueueInspectItemResp(b []byte) (QueueInspectItemResp, error) {
	return wire.DecodeQueueInspectItemResp(b)
}
func EncodeQueueSetScopePriorityReq(req QueueSetScopePriorityReq) ([]byte, error) {
	return wire.EncodeQueueSetScopePriorityReq(req)
}
func DecodeQueueSetScopePriorityReq(b []byte) (QueueSetScopePriorityReq, error) {
	return wire.DecodeQueueSetScopePriorityReq(b)
}
func EncodeQueueSetScopePriorityResp(resp QueueSetScopePriorityResp) ([]byte, error) {
	return wire.EncodeQueueSetScopePriorityResp(resp)
}
func DecodeQueueSetScopePriorityResp(b []byte) (QueueSetScopePriorityResp, error) {
	return wire.DecodeQueueSetScopePriorityResp(b)
}
func EncodeQueuePauseScopeReq(req QueuePauseScopeReq) ([]byte, error) {
	return wire.EncodeQueuePauseScopeReq(req)
}
func DecodeQueuePauseScopeReq(b []byte) (QueuePauseScopeReq, error) {
	return wire.DecodeQueuePauseScopeReq(b)
}
func EncodeQueuePauseScopeResp(resp QueuePauseScopeResp) ([]byte, error) {
	return wire.EncodeQueuePauseScopeResp(resp)
}
func DecodeQueuePauseScopeResp(b []byte) (QueuePauseScopeResp, error) {
	return wire.DecodeQueuePauseScopeResp(b)
}
func EncodeQueueUnpauseScopeReq(req QueueUnpauseScopeReq) ([]byte, error) {
	return wire.EncodeQueueUnpauseScopeReq(req)
}
func DecodeQueueUnpauseScopeReq(b []byte) (QueueUnpauseScopeReq, error) {
	return wire.DecodeQueueUnpauseScopeReq(b)
}
func EncodeQueueUnpauseScopeResp(resp QueueUnpauseScopeResp) ([]byte, error) {
	return wire.EncodeQueueUnpauseScopeResp(resp)
}
func DecodeQueueUnpauseScopeResp(b []byte) (QueueUnpauseScopeResp, error) {
	return wire.DecodeQueueUnpauseScopeResp(b)
}
func EncodeQueueIsScopePausedReq(req QueueIsScopePausedReq) ([]byte, error) {
	return wire.EncodeQueueIsScopePausedReq(req)
}
func DecodeQueueIsScopePausedReq(b []byte) (QueueIsScopePausedReq, error) {
	return wire.DecodeQueueIsScopePausedReq(b)
}
func EncodeQueueIsScopePausedResp(resp QueueIsScopePausedResp) ([]byte, error) {
	return wire.EncodeQueueIsScopePausedResp(resp)
}
func DecodeQueueIsScopePausedResp(b []byte) (QueueIsScopePausedResp, error) {
	return wire.DecodeQueueIsScopePausedResp(b)
}
func EncodeQueueGetItemReq(req QueueGetItemReq) ([]byte, error) {
	return wire.EncodeQueueGetItemReq(req)
}
func DecodeQueueGetItemReq(b []byte) (QueueGetItemReq, error) { return wire.DecodeQueueGetItemReq(b) }
func EncodeQueueGetItemResp(resp QueueGetItemResp) ([]byte, error) {
	return wire.EncodeQueueGetItemResp(resp)
}
func DecodeQueueGetItemResp(b []byte) (QueueGetItemResp, error) {
	return wire.DecodeQueueGetItemResp(b)
}
func EncodeQueuePeekPointerReq(req QueuePeekPointerReq) ([]byte, error) {
	return wire.EncodeQueuePeekPointerReq(req)
}
func DecodeQueuePeekPointerReq(b []byte) (QueuePeekPointerReq, error) {
	return wire.DecodeQueuePeekPointerReq(b)
}
func EncodeQueuePeekPointerResp(resp QueuePeekPointerResp) ([]byte, error) {
	return wire.EncodeQueuePeekPointerResp(resp)
}
func DecodeQueuePeekPointerResp(b []byte) (QueuePeekPointerResp, error) {
	return wire.DecodeQueuePeekPointerResp(b)
}
func EncodeQueueScopeStatsReq(req QueueScopeStatsReq) ([]byte, error) {
	return wire.EncodeQueueScopeStatsReq(req)
}
func DecodeQueueScopeStatsReq(b []byte) (QueueScopeStatsReq, error) {
	return wire.DecodeQueueScopeStatsReq(b)
}
func EncodeQueueScopeStatsResp(resp QueueScopeStatsResp) ([]byte, error) {
	return wire.EncodeQueueScopeStatsResp(resp)
}
func DecodeQueueScopeStatsResp(b []byte) (QueueScopeStatsResp, error) {
	return wire.DecodeQueueScopeStatsResp(b)
}
func EncodeQueueListPointersReq(req QueueListPointersReq) ([]byte, error) {
	return wire.EncodeQueueListPointersReq(req)
}
func DecodeQueueListPointersReq(b []byte) (QueueListPointersReq, error) {
	return wire.DecodeQueueListPointersReq(b)
}
func EncodeQueueListPointersResp(resp QueueListPointersResp) ([]byte, error) {
	return wire.EncodeQueueListPointersResp(resp)
}
func DecodeQueueListPointersResp(b []byte) (QueueListPointersResp, error) {
	return wire.DecodeQueueListPointersResp(b)
}
func EncodeQueueReadyPointersReq(req QueueReadyPointersReq) ([]byte, error) {
	return wire.EncodeQueueReadyPointersReq(req)
}
func DecodeQueueReadyPointersReq(b []byte) (QueueReadyPointersReq, error) {
	return wire.DecodeQueueReadyPointersReq(b)
}
func EncodeQueueReadyPointersResp(resp QueueReadyPointersResp) ([]byte, error) {
	return wire.EncodeQueueReadyPointersResp(resp)
}
func DecodeQueueReadyPointersResp(b []byte) (QueueReadyPointersResp, error) {
	return wire.DecodeQueueReadyPointersResp(b)
}
func EncodeQueueMutateItemByIDReq(req QueueMutateItemByIDReq) ([]byte, error) {
	return wire.EncodeQueueMutateItemByIDReq(req)
}
func DecodeQueueMutateItemByIDReq(b []byte) (QueueMutateItemByIDReq, error) {
	return wire.DecodeQueueMutateItemByIDReq(b)
}
func EncodeQueueMutateItemByIDResp(resp QueueMutateItemByIDResp) ([]byte, error) {
	return wire.EncodeQueueMutateItemByIDResp(resp)
}
func DecodeQueueMutateItemByIDResp(b []byte) (QueueMutateItemByIDResp, error) {
	return wire.DecodeQueueMutateItemByIDResp(b)
}
func EncodeQueueGetSingletonReq(req QueueGetSingletonReq) ([]byte, error) {
	return wire.EncodeQueueGetSingletonReq(req)
}
func DecodeQueueGetSingletonReq(b []byte) (QueueGetSingletonReq, error) {
	return wire.DecodeQueueGetSingletonReq(b)
}
func EncodeQueueGetSingletonResp(resp QueueGetSingletonResp) ([]byte, error) {
	return wire.EncodeQueueGetSingletonResp(resp)
}
func DecodeQueueGetSingletonResp(b []byte) (QueueGetSingletonResp, error) {
	return wire.DecodeQueueGetSingletonResp(b)
}
func EncodeQueueReleaseSingletonReq(req QueueReleaseSingletonReq) ([]byte, error) {
	return wire.EncodeQueueReleaseSingletonReq(req)
}
func DecodeQueueReleaseSingletonReq(b []byte) (QueueReleaseSingletonReq, error) {
	return wire.DecodeQueueReleaseSingletonReq(b)
}
func EncodeQueueReleaseSingletonResp(resp QueueReleaseSingletonResp) ([]byte, error) {
	return wire.EncodeQueueReleaseSingletonResp(resp)
}
func DecodeQueueReleaseSingletonResp(b []byte) (QueueReleaseSingletonResp, error) {
	return wire.DecodeQueueReleaseSingletonResp(b)
}
func EncodeQueueInspectRunReq(req QueueInspectRunReq) ([]byte, error) {
	return wire.EncodeQueueInspectRunReq(req)
}
func DecodeQueueInspectRunReq(b []byte) (QueueInspectRunReq, error) {
	return wire.DecodeQueueInspectRunReq(b)
}
func EncodeQueueInspectRunResp(resp QueueInspectRunResp) ([]byte, error) {
	return wire.EncodeQueueInspectRunResp(resp)
}
func DecodeQueueInspectRunResp(b []byte) (QueueInspectRunResp, error) {
	return wire.DecodeQueueInspectRunResp(b)
}
func EncodeQueueConfirmLeaseBatchReq(req QueueConfirmLeaseBatchReq) ([]byte, error) {
	return wire.EncodeQueueConfirmLeaseBatchReq(req)
}
func DecodeQueueConfirmLeaseBatchReq(b []byte) (QueueConfirmLeaseBatchReq, error) {
	return wire.DecodeQueueConfirmLeaseBatchReq(b)
}
func EncodeQueueConfirmLeaseBatchResp(resp QueueConfirmLeaseBatchResp) ([]byte, error) {
	return wire.EncodeQueueConfirmLeaseBatchResp(resp)
}
func DecodeQueueConfirmLeaseBatchResp(b []byte) (QueueConfirmLeaseBatchResp, error) {
	return wire.DecodeQueueConfirmLeaseBatchResp(b)
}
func EncodeQueueAckLeaseBatchReq(req QueueAckLeaseBatchReq) ([]byte, error) {
	return wire.EncodeQueueAckLeaseBatchReq(req)
}
func DecodeQueueAckLeaseBatchReq(b []byte) (QueueAckLeaseBatchReq, error) {
	return wire.DecodeQueueAckLeaseBatchReq(b)
}
func EncodeQueueAckLeaseBatchResp(resp QueueAckLeaseBatchResp) ([]byte, error) {
	return wire.EncodeQueueAckLeaseBatchResp(resp)
}
func DecodeQueueAckLeaseBatchResp(b []byte) (QueueAckLeaseBatchResp, error) {
	return wire.DecodeQueueAckLeaseBatchResp(b)
}
func EncodeQueueClaimWorkNodeReq(req QueueClaimWorkNodeReq) ([]byte, error) {
	return wire.EncodeQueueClaimWorkNodeReq(req)
}
func DecodeQueueClaimWorkNodeReq(b []byte) (QueueClaimWorkNodeReq, error) {
	return wire.DecodeQueueClaimWorkNodeReq(b)
}
func EncodeQueueClaimWorkNodeResp(resp QueueClaimWorkNodeResp) ([]byte, error) {
	return wire.EncodeQueueClaimWorkNodeResp(resp)
}
func DecodeQueueClaimWorkNodeResp(b []byte) (QueueClaimWorkNodeResp, error) {
	return wire.DecodeQueueClaimWorkNodeResp(b)
}
func EncodeQueueEnqueueBatchReq(req QueueEnqueueBatchReq) ([]byte, error) {
	return wire.EncodeQueueEnqueueBatchReq(req)
}
func DecodeQueueEnqueueBatchReq(b []byte) (QueueEnqueueBatchReq, error) {
	return wire.DecodeQueueEnqueueBatchReq(b)
}
func EncodeQueueEnqueueBatchResp(resp QueueEnqueueBatchResp) ([]byte, error) {
	return wire.EncodeQueueEnqueueBatchResp(resp)
}
func DecodeQueueEnqueueBatchResp(b []byte) (QueueEnqueueBatchResp, error) {
	return wire.DecodeQueueEnqueueBatchResp(b)
}

// Internal cluster/wire helper forwarding wrappers for package cluster.
func attributionFromContext(ctx context.Context) Attribution { return wire.AttributionFromContext(ctx) }
func attributionID(id uuid.UUID) string                      { return wire.AttributionID(id) }
func appendCreateRunReq(dst []byte, req CreateRunReq) []byte {
	return wire.AppendCreateRunReq(dst, req)
}
func appendRunIDReq(dst []byte, req RunIDReq) []byte { return wire.AppendRunIDReq(dst, req) }
func appendLoadSectionsReq(dst []byte, req LoadSectionsReq) []byte {
	return wire.AppendLoadSectionsReq(dst, req)
}
func appendSaveStepReq(dst []byte, req SaveStepReq) []byte { return wire.AppendSaveStepReq(dst, req) }
func appendDeleteRunReq(dst []byte, req DeleteRunReq) []byte {
	return wire.AppendDeleteRunReq(dst, req)
}
func acquireBinBuf(capHint int) *[]byte                     { return wire.AcquireBinBuf(capHint) }
func releaseBinBuf(bp *[]byte)                              { wire.ReleaseBinBuf(bp) }
func newBinWriter(capHint int) binWriter                    { return wire.NewBinWriter(capHint) }
func newBinReader(b []byte) binReader                       { return wire.NewBinReader(b) }
func encodeReplBatchInto(dst []byte, m ReplBatchMsg) []byte { return wire.EncodeReplBatchInto(dst, m) }
func encodeReplAckMaybePooled(poolResp bool, m ReplAckMsg) ([]byte, *[]byte) {
	return wire.EncodeReplAckMaybePooled(poolResp, m)
}
func validateKVKeyBounds(k kvstore.Key) error                 { return wire.ValidateKVKeyBounds(k) }
func kvKeyWireSize(k kvstore.Key) int                         { return wire.KVKeyWireSize(k) }
func wireErrHint(we WireError) int                            { return wire.WireErrHint(we) }
func appendKVGetReq(dst []byte, req KVGetReq) ([]byte, error) { return wire.AppendKVGetReq(dst, req) }
func kvGetRespEncodedLen(valLen int) int                      { return wire.KVGetRespEncodedLen(valLen) }
func appendKVSetReq(dst []byte, req KVSetReq) ([]byte, error) { return wire.AppendKVSetReq(dst, req) }
func decodeKVSetReqBorrowed(b []byte) (KVSetReq, error)       { return wire.DecodeKVSetReqBorrowed(b) }
func appendKVDeleteReq(dst []byte, req KVDeleteReq) ([]byte, error) {
	return wire.AppendKVDeleteReq(dst, req)
}
func appendKVExtendReq(dst []byte, req KVExtendReq) ([]byte, error) {
	return wire.AppendKVExtendReq(dst, req)
}
func appendKVListPushReq(dst []byte, req KVListPushReq) ([]byte, error) {
	return wire.AppendKVListPushReq(dst, req)
}
func decodeKVListPushReqBorrowed(b []byte) (KVListPushReq, error) {
	return wire.DecodeKVListPushReqBorrowed(b)
}
func appendKVListPeekReq(dst []byte, req KVListPeekReq) ([]byte, error) {
	return wire.AppendKVListPeekReq(dst, req)
}
func appendKVListRemoveReq(dst []byte, req KVListRemoveReq) ([]byte, error) {
	return wire.AppendKVListRemoveReq(dst, req)
}
func appendKVListClearReq(dst []byte, req KVListClearReq) ([]byte, error) {
	return wire.AppendKVListClearReq(dst, req)
}
func appendKVListStatReq(dst []byte, req KVListStatReq) ([]byte, error) {
	return wire.AppendKVListStatReq(dst, req)
}
func appendKVRangeReq(dst []byte, req KVRangeReq) ([]byte, error) {
	return wire.AppendKVRangeReq(dst, req)
}
func appendQueueEnqueueReq(dst []byte, req QueueEnqueueReq) ([]byte, error) {
	return wire.AppendQueueEnqueueReq(dst, req)
}
func decodeQueueEnqueueReqBorrowed(b []byte) (QueueEnqueueReq, error) {
	return wire.DecodeQueueEnqueueReqBorrowed(b)
}
func encodeQueueEnqueueRespMaybePooled(poolResp bool, resp QueueEnqueueResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueEnqueueRespMaybePooled(poolResp, resp)
}
func appendQueueClaimBatchReq(dst []byte, req QueueClaimBatchReq) ([]byte, error) {
	return wire.AppendQueueClaimBatchReq(dst, req)
}
func encodeQueueClaimBatchRespMaybePooled(poolResp bool, resp QueueClaimBatchResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueClaimBatchRespMaybePooled(poolResp, resp)
}
func appendQueueClaimWorkReq(dst []byte, req QueueClaimWorkReq) ([]byte, error) {
	return wire.AppendQueueClaimWorkReq(dst, req)
}
func encodeQueueClaimWorkRespMaybePooled(poolResp bool, resp QueueClaimWorkResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueClaimWorkRespMaybePooled(poolResp, resp)
}
func appendQueueConfirmLeaseReq(dst []byte, req QueueConfirmLeaseReq) ([]byte, error) {
	return wire.AppendQueueConfirmLeaseReq(dst, req)
}
func encodeQueueConfirmLeaseRespMaybePooled(poolResp bool, resp QueueConfirmLeaseResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueConfirmLeaseRespMaybePooled(poolResp, resp)
}
func appendQueueExtendLeaseReq(dst []byte, req QueueExtendLeaseReq) ([]byte, error) {
	return wire.AppendQueueExtendLeaseReq(dst, req)
}
func encodeQueueExtendLeaseRespMaybePooled(poolResp bool, resp QueueExtendLeaseResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueExtendLeaseRespMaybePooled(poolResp, resp)
}
func appendQueueAckLeaseReq(dst []byte, req QueueAckLeaseReq) ([]byte, error) {
	return wire.AppendQueueAckLeaseReq(dst, req)
}
func encodeQueueAckLeaseRespMaybePooled(poolResp bool, resp QueueAckLeaseResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueAckLeaseRespMaybePooled(poolResp, resp)
}
func appendQueueRequeueReq(dst []byte, req QueueRequeueReq) ([]byte, error) {
	return wire.AppendQueueRequeueReq(dst, req)
}
func decodeQueueRequeueReqBorrowed(b []byte) (QueueRequeueReq, error) {
	return wire.DecodeQueueRequeueReqBorrowed(b)
}
func encodeQueueRequeueRespMaybePooled(poolResp bool, resp QueueRequeueResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueRequeueRespMaybePooled(poolResp, resp)
}
func appendQueueUnclaimAndParkReq(dst []byte, req QueueUnclaimAndParkReq) ([]byte, error) {
	return wire.AppendQueueUnclaimAndParkReq(dst, req)
}
func enqueueReqWireSize(r *stqueue.EnqueueReq) int       { return wire.EnqueueReqWireSize(r) }
func queueStoredItemWireSize(it *stqueue.StoredItem) int { return wire.QueueStoredItemWireSize(it) }
func bucketRankingEntryWireSize(e *stqueue.BucketRankingEntry) (int, error) {
	return wire.BucketRankingEntryWireSize(e)
}
func appendQueueCommitLeaseReq(dst []byte, req QueueCommitLeaseReq) ([]byte, error) {
	return wire.AppendQueueCommitLeaseReq(dst, req)
}
func decodeQueueCommitLeaseReqBorrowed(b []byte) (QueueCommitLeaseReq, error) {
	return wire.DecodeQueueCommitLeaseReqBorrowed(b)
}
func encodeQueueCommitLeaseRespMaybePooled(poolResp bool, resp QueueCommitLeaseResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueCommitLeaseRespMaybePooled(poolResp, resp)
}
func appendQueueCancelItemReq(dst []byte, req QueueCancelItemReq) ([]byte, error) {
	return wire.AppendQueueCancelItemReq(dst, req)
}
func appendQueueCancelPointerReq(dst []byte, req QueueCancelPointerReq) ([]byte, error) {
	return wire.AppendQueueCancelPointerReq(dst, req)
}
func appendQueueCancelGroupReq(dst []byte, req QueueCancelGroupReq) ([]byte, error) {
	return wire.AppendQueueCancelGroupReq(dst, req)
}
func appendQueueBulkCancelReq(dst []byte, req QueueBulkCancelReq) ([]byte, error) {
	return wire.AppendQueueBulkCancelReq(dst, req)
}
func appendQueueParkBucketReq(dst []byte, req QueueParkBucketReq) ([]byte, error) {
	return wire.AppendQueueParkBucketReq(dst, req)
}
func appendQueueWakeGroupReq(dst []byte, req QueueWakeGroupReq) ([]byte, error) {
	return wire.AppendQueueWakeGroupReq(dst, req)
}
func appendQueueScavengeReq(dst []byte, req QueueScavengeReq) ([]byte, error) {
	return wire.AppendQueueScavengeReq(dst, req)
}
func appendQueueItemsByGroupReq(dst []byte, req QueueItemsByGroupReq) ([]byte, error) {
	return wire.AppendQueueItemsByGroupReq(dst, req)
}
func appendQueueStatsReq(dst []byte, req QueueStatsReq) ([]byte, error) {
	return wire.AppendQueueStatsReq(dst, req)
}
func appendQueueGroupSketchesReq(dst []byte, req QueueGroupSketchesReq) ([]byte, error) {
	return wire.AppendQueueGroupSketchesReq(dst, req)
}
func appendQueueTelemetrySnapshotReq(dst []byte, req QueueTelemetrySnapshotReq) ([]byte, error) {
	return wire.AppendQueueTelemetrySnapshotReq(dst, req)
}
func encodeQueueTelemetrySnapshotResp(resp QueueTelemetrySnapshotResp, includeLatency bool) ([]byte, error) {
	return wire.EncodeQueueTelemetrySnapshotRespWithLatency(resp, includeLatency)
}
func decodeQueueTelemetrySnapshotResp(b []byte, expectLatency bool) (QueueTelemetrySnapshotResp, error) {
	return wire.DecodeQueueTelemetrySnapshotRespWithLatency(b, expectLatency)
}
func appendQueueClientDeathStatsReq(dst []byte, req QueueClientDeathStatsReq) ([]byte, error) {
	return wire.AppendQueueClientDeathStatsReq(dst, req)
}
func appendQueueInspectBucketReq(dst []byte, req QueueInspectBucketReq) ([]byte, error) {
	return wire.AppendQueueInspectBucketReq(dst, req)
}
func appendQueueInspectItemReq(dst []byte, req QueueInspectItemReq) ([]byte, error) {
	return wire.AppendQueueInspectItemReq(dst, req)
}
func appendQueueSetScopePriorityReq(dst []byte, req QueueSetScopePriorityReq) ([]byte, error) {
	return wire.AppendQueueSetScopePriorityReq(dst, req)
}
func appendQueuePauseScopeReq(dst []byte, req QueuePauseScopeReq) ([]byte, error) {
	return wire.AppendQueuePauseScopeReq(dst, req)
}
func appendQueueUnpauseScopeReq(dst []byte, req QueueUnpauseScopeReq) ([]byte, error) {
	return wire.AppendQueueUnpauseScopeReq(dst, req)
}
func appendQueueIsScopePausedReq(dst []byte, req QueueIsScopePausedReq) ([]byte, error) {
	return wire.AppendQueueIsScopePausedReq(dst, req)
}
func appendQueueGetItemReq(dst []byte, req QueueGetItemReq) ([]byte, error) {
	return wire.AppendQueueGetItemReq(dst, req)
}
func appendQueuePeekPointerReq(dst []byte, req QueuePeekPointerReq) ([]byte, error) {
	return wire.AppendQueuePeekPointerReq(dst, req)
}
func appendQueueScopeStatsReq(dst []byte, req QueueScopeStatsReq) ([]byte, error) {
	return wire.AppendQueueScopeStatsReq(dst, req)
}
func appendQueueListPointersReq(dst []byte, req QueueListPointersReq) ([]byte, error) {
	return wire.AppendQueueListPointersReq(dst, req)
}
func appendQueueReadyPointersReq(dst []byte, req QueueReadyPointersReq) ([]byte, error) {
	return wire.AppendQueueReadyPointersReq(dst, req)
}
func appendQueueMutateItemByIDReq(dst []byte, req QueueMutateItemByIDReq) ([]byte, error) {
	return wire.AppendQueueMutateItemByIDReq(dst, req)
}
func appendQueueGetSingletonReq(dst []byte, req QueueGetSingletonReq) ([]byte, error) {
	return wire.AppendQueueGetSingletonReq(dst, req)
}
func appendQueueReleaseSingletonReq(dst []byte, req QueueReleaseSingletonReq) ([]byte, error) {
	return wire.AppendQueueReleaseSingletonReq(dst, req)
}
func appendQueueInspectRunReq(dst []byte, req QueueInspectRunReq) ([]byte, error) {
	return wire.AppendQueueInspectRunReq(dst, req)
}
func appendQueueConfirmLeaseBatchReq(dst []byte, req QueueConfirmLeaseBatchReq) ([]byte, error) {
	return wire.AppendQueueConfirmLeaseBatchReq(dst, req)
}
func encodeQueueConfirmLeaseBatchRespMaybePooled(poolResp bool, resp QueueConfirmLeaseBatchResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueConfirmLeaseBatchRespMaybePooled(poolResp, resp)
}
func appendQueueAckLeaseBatchReq(dst []byte, req QueueAckLeaseBatchReq) ([]byte, error) {
	return wire.AppendQueueAckLeaseBatchReq(dst, req)
}
func encodeQueueAckLeaseBatchRespMaybePooled(poolResp bool, resp QueueAckLeaseBatchResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueAckLeaseBatchRespMaybePooled(poolResp, resp)
}
func appendQueueClaimWorkNodeReq(dst []byte, req QueueClaimWorkNodeReq) ([]byte, error) {
	return wire.AppendQueueClaimWorkNodeReq(dst, req)
}
func encodeQueueClaimWorkNodeRespMaybePooled(poolResp bool, resp QueueClaimWorkNodeResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueClaimWorkNodeRespMaybePooled(poolResp, resp)
}
func validateEnqueueBatchItemFields(r *stqueue.EnqueueReq) error {
	return wire.ValidateEnqueueBatchItemFields(r)
}
func appendQueueEnqueueBatchReq(dst []byte, req QueueEnqueueBatchReq) ([]byte, error) {
	return wire.AppendQueueEnqueueBatchReq(dst, req)
}
func decodeQueueEnqueueBatchReqBorrowed(b []byte) (QueueEnqueueBatchReq, error) {
	return wire.DecodeQueueEnqueueBatchReqBorrowed(b)
}
func encodeQueueEnqueueBatchRespMaybePooled(poolResp bool, resp QueueEnqueueBatchResp) ([]byte, *[]byte, error) {
	return wire.EncodeQueueEnqueueBatchRespMaybePooled(poolResp, resp)
}
func queueBulkResponseMaxBytes() int                    { return wire.QueueBulkResponseMaxBytes() }
func boundClaimResponse(req *queueengine.ClaimBatchReq) { wire.BoundClaimResponse(req) }
func claimResponseTooLarge(encodedBytes, items int) bool {
	return wire.ClaimResponseTooLarge(encodedBytes, items)
}
