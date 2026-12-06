package cluster

import (
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
)

// Wire message payloads for the core Queue shard client RPCs (MsgQueueEnqueue,
// MsgQueueClaimBatch, MsgQueueClaimWork, MsgQueueConfirmLease,
// MsgQueueExtendLease, MsgQueueAckLease, MsgQueueRequeue,
// MsgQueueUnclaimAndPark).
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

// QueueEnqueueResp carries the enqueue result. Per D7, ExistingGroupID (and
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
