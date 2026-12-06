package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/statestore/engine"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
)

func mapQueueClientErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, engine.ErrMutationOutcomeUnknown) && !errors.Is(err, stqueue.ErrMutationOutcomeUnknown) {
		return fmt.Errorf("%w: %w", stqueue.ErrMutationOutcomeUnknown, err)
	}
	return err
}

// QueueShardIDs returns a sorted copy of the cluster's queue shard IDs from
// the cached routing table, refreshing the table once if not yet cached.
func (c *Client) QueueShardIDs() []uint32 {
	tbl := c.table.Load()
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		ctx, cancel := withClockTimeout(context.Background(), c.clock, 5*time.Second)
		refreshed, err := c.RefreshTable(ctx)
		cancel()
		if err == nil && refreshed != nil {
			tbl = refreshed
		}
	}
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		return nil
	}
	ids := slices.Clone(tbl.QueueShardIDs)
	slices.Sort(ids)
	return ids
}

// callQueue routes a queue shard RPC via routeFn, enforcing the local
// tcp.MaxBulkFrameBytes size check before sending (D12), mapping
// ErrWrongShard && routeMissing to ErrShardNotFound, and retrying transient
// stqueue.ErrOverlayFull responses with backoff because overlay rejection
// happens before WAL staging and leaves no side effects.
func (c *Client) callQueue(
	ctx context.Context,
	routeFn func(tbl *Table) (ShardRow, bool),
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	idempotent bool,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) error {
	backoff := c.retryBackoff
	wrappedBuild := func(dst []byte, hdr ClientHeader) ([]byte, error) {
		b, err := buildPayload(dst, hdr)
		if err != nil {
			return nil, err
		}
		if len(b) > tcp.MaxBulkFrameBytes {
			return nil, fmt.Errorf("cluster: encoded queue request size %d exceeds max bulk frame size %d: %w",
				len(b), tcp.MaxBulkFrameBytes, stqueue.ErrInvalidArg)
		}
		return b, nil
	}
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var (
			routeMissing bool
			overlayFull  bool
		)
		route := func(tbl *Table) (ShardRow, bool) {
			sr, ok := routeFn(tbl)
			routeMissing = !ok
			return sr, ok
		}
		wrappedDecodeErr := func(respBytes []byte) (error, error) {
			wErr, decErr := decodeErr(respBytes)
			overlayFull = decErr == nil && errors.Is(wErr, stqueue.ErrOverlayFull)
			return wErr, decErr
		}
		_, err := c.routeAndCallWithPolicy(ctx, route, msgID, wrappedBuild, forceBulk, idempotent, wrappedDecodeErr)
		if err != nil {
			if errors.Is(err, ErrWrongShard) && routeMissing {
				return ErrShardNotFound
			}
			return mapQueueClientErr(err)
		}
		if !overlayFull || attempt == c.maxRetries {
			return nil
		}
		if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
			return sleepErr
		}
		backoff = min(backoff*2, maxClientRetryBackoff)
	}
	return nil
}

// callQueueRoute routes a queue shard RPC by groupScope (ScopePath.L4) via
// Table.RouteQueueGroup.
func (c *Client) callQueueRoute(
	ctx context.Context,
	groupScope [16]byte,
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	idempotent bool,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) error {
	return c.callQueue(
		ctx,
		func(tbl *Table) (ShardRow, bool) {
			return tbl.RouteQueueGroup(groupScope)
		},
		msgID,
		buildPayload,
		forceBulk,
		idempotent,
		decodeErr,
	)
}

// callQueueLease routes a queue shard RPC by the top 20-bit shard ID embedded
// in leaseToken via Table.RouteQueueLease.
func (c *Client) callQueueLease(
	ctx context.Context,
	leaseToken uint64,
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	idempotent bool,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) error {
	if leaseToken == 0 {
		return stqueue.ErrInvalidArg
	}
	return c.callQueue(
		ctx,
		func(tbl *Table) (ShardRow, bool) {
			return tbl.RouteQueueLease(leaseToken)
		},
		msgID,
		buildPayload,
		forceBulk,
		idempotent,
		decodeErr,
	)
}

// QueueEnqueue enqueues one item on the queue shard owning req.Pointer.Scope.L4.
// When the item is a live duplicate, QueueEnqueue returns both the existing
// item's ExistingGroupID (and ItemIDHash) and stqueue.ErrDuplicateItem (D7).
func (c *Client) QueueEnqueue(ctx context.Context, req stqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
	var resp QueueEnqueueResp
	err := c.callQueueRoute(
		ctx,
		req.Pointer.Scope.L4,
		MsgQueueEnqueue,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueEnqueueReq(dst, QueueEnqueueReq{
				Header: hdr,
				Req:    req,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueEnqueueResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return stqueue.EnqueueResp{}, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		if errors.Is(wErr, stqueue.ErrDuplicateItem) {
			return stqueue.EnqueueResp{
				ItemIDHash:      resp.ItemIDHash,
				ExistingGroupID: resp.ExistingGroupID,
			}, wErr
		}
		if errors.Is(wErr, stqueue.ErrIdempotentDuplicate) {
			return stqueue.EnqueueResp{
				ItemIDHash: resp.ItemIDHash,
			}, wErr
		}
		return stqueue.EnqueueResp{}, mapQueueClientErr(wErr)
	}
	return stqueue.EnqueueResp{
		LSN:        resp.LSN,
		ItemIDHash: resp.ItemIDHash,
	}, nil
}

// QueueClaimBatch leases up to req.MaxItems due items from req.Pointer on the
// queue shard owning req.Pointer.Scope.L4. It uses the bulk transport lane
// because claimed batches may exceed MaxSmallFrameBytes.
func (c *Client) QueueClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error) {
	var resp QueueClaimBatchResp
	err := c.callQueueRoute(
		ctx,
		req.Pointer.Scope.L4,
		MsgQueueClaimBatch,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueClaimBatchReq(dst, QueueClaimBatchReq{
				Header: hdr,
				Req:    req,
			})
		},
		true,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueClaimBatchResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return stqueue.ClaimBatchResp{}, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return stqueue.ClaimBatchResp{}, mapQueueClientErr(wErr)
	}
	return resp.Resp, nil
}

// QueueConfirmLease confirms a provisional lease on the shard encoded in
// req.LeaseToken >> 44 and returns the server-committed LeaseExpiresAtMS (D11).
func (c *Client) QueueConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
	var resp QueueConfirmLeaseResp
	err := c.callQueueLease(
		ctx,
		req.LeaseToken,
		MsgQueueConfirmLease,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueConfirmLeaseReq(dst, QueueConfirmLeaseReq{
				Header: hdr,
				Req:    req,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueConfirmLeaseResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return 0, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return 0, mapQueueClientErr(wErr)
	}
	return resp.LeaseExpiresAtMS, nil
}

// QueueExtendLease extends (and optionally confirms) an active lease on the
// shard encoded in req.LeaseToken >> 44 and returns the server-committed
// LeaseExpiresAtMS (D11).
func (c *Client) QueueExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error) {
	var resp QueueExtendLeaseResp
	err := c.callQueueLease(
		ctx,
		req.LeaseToken,
		MsgQueueExtendLease,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueExtendLeaseReq(dst, QueueExtendLeaseReq{
				Header: hdr,
				Req:    req,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueExtendLeaseResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return 0, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return 0, mapQueueClientErr(wErr)
	}
	return resp.LeaseExpiresAtMS, nil
}

// QueueAckLease permanently acknowledges and removes an active lease on the
// shard encoded in req.LeaseToken >> 44.
func (c *Client) QueueAckLease(ctx context.Context, req stqueue.AckLeaseReq) error {
	var resp QueueAckLeaseResp
	err := c.callQueueLease(
		ctx,
		req.LeaseToken,
		MsgQueueAckLease,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueAckLeaseReq(dst, QueueAckLeaseReq{
				Header: hdr,
				Req:    req,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueAckLeaseResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return err
	}
	return mapQueueClientErr(DecodeWireError(resp.Err))
}

// QueueRequeue returns a leased item back into the queue on the shard encoded
// in req.LeaseToken >> 44. Moving to a NewPointer on a different shard fails
// with stqueue.ErrInvalidArg (D7).
func (c *Client) QueueRequeue(ctx context.Context, req stqueue.RequeueReq) error {
	var resp QueueRequeueResp
	err := c.callQueueLease(
		ctx,
		req.LeaseToken,
		MsgQueueRequeue,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueRequeueReq(dst, QueueRequeueReq{
				Header: hdr,
				Req:    req,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueRequeueResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return err
	}
	return mapQueueClientErr(DecodeWireError(resp.Err))
}

// QueueUnclaimAndPark returns leased items back to the queue and optionally
// parks req.Pointer on the queue shard owning req.Pointer.Scope.L4.
func (c *Client) QueueUnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
	var resp QueueUnclaimAndParkResp
	err := c.callQueueRoute(
		ctx,
		req.Pointer.Scope.L4,
		MsgQueueUnclaimAndPark,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueUnclaimAndParkReq(dst, QueueUnclaimAndParkReq{
				Header: hdr,
				Req:    req,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueUnclaimAndParkResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return err
	}
	return mapQueueClientErr(DecodeWireError(resp.Err))
}
