package wire

import (
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
)

// MaxQueueBulkResponseBytes is the maximum encoded wire payload size (32 MiB)
// for bulk list/peek queue responses (PeekPointer, ListPointers, ReadyPointers,
// ItemsByGroup), kept below tcp.MaxBulkFrameBytes (40 MiB).
// Responses stop before exceeding this ceiling while always returning at least
// one item for forward progress.
const MaxQueueBulkResponseBytes = 32 << 20

// QueueBulkResponseMaxBytesOverride allows tests to lower the bulk truncation
// ceiling deterministically without race conditions. Zero uses
// MaxQueueBulkResponseBytes.
var QueueBulkResponseMaxBytesOverride atomic.Int64

// QueueBulkResponseMaxBytes returns the effective bulk response size limit.
func QueueBulkResponseMaxBytes() int {
	if v := QueueBulkResponseMaxBytesOverride.Load(); v > 0 {
		return int(v)
	}
	return MaxQueueBulkResponseBytes
}

// QueueClaimRespMaxHeaderBytes is the size of a ClaimWorkNode response without
// items.  the other claim responses have smaller headers.
const QueueClaimRespMaxHeaderBytes = 2 + 4 + 8 + 4 + QueuePointerKeyWireSize + 8 + 8 + 2 + 4

// BoundClaimResponse limits a claim to the items that fit in one bulk response.
// without the limit, a pointer with many large jobs builds a response that
// cannot be sent, and no job on that pointer is delivered.
func BoundClaimResponse(req *queueengine.ClaimBatchReq) {
	budget := int64(max(1, QueueBulkResponseMaxBytes()-QueueClaimRespMaxHeaderBytes))
	if req.MaxBytes <= 0 || req.MaxBytes > budget {
		req.MaxBytes = budget
	}
	req.ItemOverheadBytes = int64(QueueClaimedItemMinWireSize + len(req.ClientID))
}

// ClaimResponseTooLarge reports whether a claim response must not be sent.  a
// response with one item may use the full frame, because it cannot be split.
func ClaimResponseTooLarge(encodedBytes, items int) bool {
	return encodedBytes > QueueBulkResponseMaxBytes() && (items > 1 || encodedBytes > tcp.MaxBulkFrameBytes)
}

// wire message payloads for Queue shard client RPCs (128..163).
//
// Binary codecs live in queue_codec.go with the signatures:
//
//	EncodeQueue<Op>Req(Queue<Op>Req) ([]byte, error)
//	DecodeQueue<Op>Req([]byte) (Queue<Op>Req, error)
//	EncodeQueue<Op>Resp(Queue<Op>Resp) ([]byte, error)
//	DecodeQueue<Op>Resp([]byte) (Queue<Op>Resp, error)

type QueueEnqueueReq struct {
	Header ClientHeader
	Req    stqueue.EnqueueReq
}

// QueueEnqueueResp carries the enqueue result. ExistingGroupID (and
// ItemIDHash) are preserved on the wire even when Err.Code ==
// WireErrQueueDuplicateItem.
type QueueEnqueueResp struct {
	Err             WireError
	LSN             uint64
	ItemIDHash      stqueue.ItemKey
	ExistingGroupID [16]byte
}

type QueueClaimBatchReq struct {
	Header ClientHeader
	Req    stqueue.ClaimBatchReq
}

type QueueClaimBatchResp struct {
	Err  WireError
	Resp stqueue.ClaimBatchResp
}

type QueueClaimWorkReq struct {
	Header ClientHeader
	Req    stqueue.ClaimWorkReq
}

type QueueClaimWorkResp struct {
	Err  WireError
	Resp stqueue.ClaimWorkResp
}

type QueueConfirmLeaseReq struct {
	Header ClientHeader
	Req    stqueue.ConfirmLeaseReq
}

type QueueConfirmLeaseResp struct {
	Err              WireError
	LeaseExpiresAtMS int64
}

type QueueExtendLeaseReq struct {
	Header ClientHeader
	Req    stqueue.ExtendLeaseReq
}

type QueueExtendLeaseResp struct {
	Err              WireError
	LeaseExpiresAtMS int64
}

type QueueAckLeaseReq struct {
	Header ClientHeader
	Req    stqueue.AckLeaseReq
}

type QueueAckLeaseResp struct {
	Err WireError
}

type QueueRequeueReq struct {
	Header ClientHeader
	Req    stqueue.RequeueReq
}

type QueueRequeueResp struct {
	Err WireError
}

type QueueUnclaimAndParkReq struct {
	Header ClientHeader
	Req    stqueue.UnclaimAndParkReq
}

type QueueUnclaimAndParkResp struct {
	Err WireError
}

type QueueCommitLeaseReq struct {
	Header ClientHeader
	Req    stqueue.CommitLeaseReq
}

type QueueCommitLeaseResp struct {
	Err     WireError
	Results []stqueue.EnqueueResp
}

type QueueCancelItemReq struct {
	Header ClientHeader
	Req    stqueue.CancelItemReq
}

type QueueCancelItemResp struct {
	Err WireError
}

type QueueCancelPointerReq struct {
	Header  ClientHeader
	Pointer stqueue.PointerKey
}

type QueueCancelPointerResp struct {
	Err WireError
}

type QueueCancelGroupReq struct {
	Header ClientHeader
	Req    stqueue.CancelGroupReq
}

type QueueCancelGroupResp struct {
	Err WireError
}

type QueueBulkCancelReq struct {
	Header ClientHeader
	Req    stqueue.BulkCancelReq
}

type QueueBulkCancelResp struct {
	Err WireError
}

type QueueParkBucketReq struct {
	Header ClientHeader
	Req    stqueue.ParkBucketReq
}

type QueueParkBucketResp struct {
	Err WireError
}

type QueueWakeGroupReq struct {
	Header ClientHeader
	Req    stqueue.WakeGroupReq
}

type QueueWakeGroupResp struct {
	Err WireError
}

type QueueScavengeReq struct {
	Header ClientHeader
	Req    stqueue.ScavengeReq
}

type QueueScavengeResp struct {
	Err  WireError
	Resp stqueue.ScavengeResp
}

type QueueItemsByGroupReq struct {
	Header          ClientHeader
	Req             stqueue.ItemsByGroupReq
	HasAfterCursor  bool
	AfterItemIDHash stqueue.ItemKey
}

type QueueItemsByGroupResp struct {
	Err       WireError
	GroupID   [16]byte
	Items     []stqueue.GroupJobSummary
	Truncated bool
}

type QueueStatsReq struct {
	Header ClientHeader
}

type QueueStatsResp struct {
	Err   WireError
	Stats stqueue.QueueStats
}

type QueueGroupSketchesReq struct {
	Header     ClientHeader
	GroupScope [16]byte
}

type QueueGroupSketchesResp struct {
	Err      WireError
	Found    bool
	Snapshot stqueue.GroupSketchesSnapshot
}

type QueueTelemetrySnapshotReq struct {
	Header ClientHeader
	NowMS  int64
	Opts   stqueue.TopKOptions
}

type QueueTelemetrySnapshotResp struct {
	Err      WireError
	Snapshot stqueue.TopKSnapshot
}

type QueueClientDeathStatsReq struct {
	Header ClientHeader
}

type QueueClientDeathStatsResp struct {
	Err      WireError
	Snapshot stqueue.ClientDeathSnapshot
}

type QueueInspectBucketReq struct {
	Header  ClientHeader
	Pointer stqueue.PointerKey
}

type QueueInspectBucketResp struct {
	Err        WireError
	Found      bool
	Inspection stqueue.BucketInspection
}

type QueueInspectItemReq struct {
	Header ClientHeader
	Req    stqueue.InspectItemReq
}

type QueueInspectItemResp struct {
	Err        WireError
	Inspection stqueue.ItemInspection
}

type QueueSetScopePriorityReq struct {
	Header ClientHeader
	Req    stqueue.SetScopePriorityReq
}

type QueueSetScopePriorityResp struct {
	Err WireError
}

type QueuePauseScopeReq struct {
	Header ClientHeader
	Req    stqueue.PauseScopeReq
}

type QueuePauseScopeResp struct {
	Err WireError
}

type QueueUnpauseScopeReq struct {
	Header ClientHeader
	Req    stqueue.PauseScopeReq
}

type QueueUnpauseScopeResp struct {
	Err WireError
}

type QueueIsScopePausedReq struct {
	Header  ClientHeader
	Level   uint8
	ScopeID [16]byte
}

type QueueIsScopePausedResp struct {
	Err    WireError
	Paused bool
}

type QueueGetItemReq struct {
	Header ClientHeader
	Req    stqueue.GetItemReq
}

type QueueGetItemResp struct {
	Err  WireError
	Item stqueue.StoredItem
}

type QueuePeekPointerReq struct {
	Header ClientHeader
	Req    stqueue.PeekPointerReq
}

type QueuePeekPointerResp struct {
	Err       WireError
	Items     []stqueue.StoredItem
	Truncated bool
}

type QueueScopeStatsReq struct {
	Header ClientHeader
	Scope  stqueue.ScopePath
	Level  uint8
}

type QueueScopeStatsResp struct {
	Err   WireError
	Stats stqueue.ScopeStatsResp
}

type QueueListPointersReq struct {
	Header           ClientHeader
	Scope            stqueue.ScopePath
	Level            uint8
	HasAfterCursor   bool
	AfterPointerHash [16]byte
}

type QueueListPointersResp struct {
	Err       WireError
	Pointers  []stqueue.PointerSummary
	Truncated bool
}

type QueueReadyPointersReq struct {
	Header           ClientHeader
	HasAfterCursor   bool
	AfterPointerHash [16]byte
}

type QueueReadyPointersResp struct {
	Err       WireError
	Events    []stqueue.ReadyEvent
	Truncated bool
}

type QueueMutateItemByIDReq struct {
	Header ClientHeader
	Req    stqueue.MutateItemByIDReq
}

type QueueMutateItemByIDResp struct {
	Err WireError
}

type QueueGetSingletonReq struct {
	Header  ClientHeader
	ScopeL4 [16]byte
	KeyHash [16]byte
}

type QueueGetSingletonResp struct {
	Err     WireError
	Found   bool
	GroupID [16]byte
}

type QueueReleaseSingletonReq struct {
	Header ClientHeader
	Req    stqueue.ReleaseSingletonReq
}

type QueueReleaseSingletonResp struct {
	Err         WireError
	Released    bool
	PrevGroupID [16]byte
}

type QueueInspectRunReq struct {
	Header  ClientHeader
	ScopeL4 [16]byte
	GroupID [16]byte
}

type QueueInspectRunResp struct {
	Err  WireError
	Resp stqueue.InspectRunResp
}

type QueueConfirmLeaseBatchReq struct {
	Header ClientHeader
	Req    stqueue.ConfirmLeaseBatchReq
}

type QueueConfirmLeaseBatchItemResp struct {
	Err              WireError
	LeaseExpiresAtMS int64
}

type QueueConfirmLeaseBatchResp struct {
	Err     WireError
	Results []QueueConfirmLeaseBatchItemResp
}

type QueueAckLeaseBatchReq struct {
	Header ClientHeader
	Req    stqueue.AckLeaseBatchReq
}

type QueueAckLeaseBatchItemResp struct {
	Err WireError
}

type QueueAckLeaseBatchResp struct {
	Err     WireError
	Results []QueueAckLeaseBatchItemResp
}

type QueueClaimWorkNodeReq struct {
	Header ClientHeader
	Req    stqueue.ClaimWorkNodeReq
}

type QueueClaimWorkNodeResp struct {
	Err  WireError
	Resp stqueue.ClaimWorkNodeResp
}
