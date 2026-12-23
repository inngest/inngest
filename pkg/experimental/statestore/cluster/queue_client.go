package cluster

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	randv2 "math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
)

const (
	claimWorkLimitMinBackoff   = 50 * time.Millisecond
	claimWorkLimitBaseBackoff  = 100 * time.Millisecond
	claimWorkLimitMaxBackoff   = 1500 * time.Millisecond
	claimWorkAttemptHeadroom   = 750 * time.Millisecond
	minClaimWorkAttemptTimeout = 1 * time.Second
	queueFanoutConcurrency     = 8
)

func claimWorkLimitBackoff(capDur time.Duration) time.Duration {
	if capDur <= 0 {
		return 0
	}
	// Full jitter over [1ms, capDur] with exponential cap progression
	// (100ms -> 200ms -> 400ms -> 800ms -> 1500ms).
	minDur := min(time.Millisecond, capDur)
	span := capDur - minDur
	if span <= 0 {
		return minDur
	}
	return minDur + time.Duration(randv2.Int64N(int64(span)+1))
}

func (c *Client) nextControlVersion() uint64 {
	now := uint64(max(c.clock.NowMS(), 1))
	for {
		prev := c.controlVersion.Load()
		next := max(now, prev+1)
		if c.controlVersion.CompareAndSwap(prev, next) {
			return next
		}
	}
}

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

func queuePrimaryNodeIDsFromTable(tbl *Table) []string {
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tbl.QueueShardIDs))
	var nodes []string
	for _, sid := range tbl.QueueShardIDs {
		sr, ok := tbl.Shard(sid)
		if !ok || sr.Kind != ShardKindQueue || sr.Primary == "" {
			continue
		}
		if _, dup := seen[sr.Primary]; dup {
			continue
		}
		seen[sr.Primary] = struct{}{}
		nodes = append(nodes, sr.Primary)
	}
	slices.Sort(nodes)
	return nodes
}

func tableHasQueuePrimaryOnNode(tbl *Table, nodeID string) bool {
	if tbl == nil || nodeID == "" {
		return false
	}
	for _, sid := range tbl.QueueShardIDs {
		if sr, ok := tbl.Shard(sid); ok && sr.Kind == ShardKindQueue && sr.Primary == nodeID {
			return true
		}
	}
	return false
}

// QueuePrimaryNodeIDs returns a sorted list of unique node IDs that currently
// serve as Primary for at least one Queue shard in the cached routing table,
// refreshing once if no routing table is cached yet.
func (c *Client) QueuePrimaryNodeIDs() []string {
	tbl := c.table.Load()
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		ctx, cancel := withClockTimeout(context.Background(), c.clock, 5*time.Second)
		refreshed, err := c.RefreshTable(ctx)
		cancel()
		if err == nil && refreshed != nil {
			tbl = refreshed
		}
	}
	return queuePrimaryNodeIDsFromTable(tbl)
}

// RefreshQueuePrimaryNodeIDs refreshes the routing table from the coordinator
// or seed nodes and returns the sorted unique Queue primary node IDs. On a
// transient refresh error when a cached table is already available, it returns
// the cached primary node IDs along with the refresh error.
func (c *Client) RefreshQueuePrimaryNodeIDs(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tbl, err := c.RefreshTable(ctx)
	if err != nil {
		if cached := c.table.Load(); cached != nil {
			return queuePrimaryNodeIDsFromTable(cached), err
		}
		return nil, err
	}
	return queuePrimaryNodeIDsFromTable(tbl), nil
}

// callQueue routes a queue shard RPC via routeFn, enforcing the local
// tcp.MaxBulkFrameBytes size check before sending, mapping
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
// Table.RouteQueueGroupPartition (when QueueSlotPartitions is populated) or
// Table.RouteQueueGroup, stamping Header.PartitionID and Header.OwnershipEpoch.
func (c *Client) callQueueRoute(
	ctx context.Context,
	groupScope [16]byte,
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	idempotent bool,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) error {
	var (
		routedPartID partition.PartitionID
		routedEpoch  partition.OwnershipEpoch
	)
	return c.callQueue(
		ctx,
		func(tbl *Table) (ShardRow, bool) {
			if part, sr, ok := tbl.RouteQueueGroupPartition(groupScope); ok {
				routedPartID = part.PartitionID
				routedEpoch = part.OwnershipEpoch
				return sr, true
			}
			routedPartID = 0
			routedEpoch = 0
			return tbl.RouteQueueGroup(groupScope)
		},
		msgID,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			hdr.PartitionID = routedPartID
			hdr.OwnershipEpoch = routedEpoch
			return buildPayload(dst, hdr)
		},
		forceBulk,
		idempotent,
		decodeErr,
	)
}

func hasLogicalLeaseToken(tok stqueue.LogicalLeaseToken) bool {
	return tok.PartitionID != 0 || tok.OwnershipEpoch != 0 || tok.Token != 0
}

func routeQueuePartitionByID(tbl *Table, partID partition.PartitionID) (PartitionRow, ShardRow, bool) {
	if tbl == nil || !partID.Valid() {
		return PartitionRow{}, ShardRow{}, false
	}
	if part, ok := tbl.Partition(partID); ok && part.Kind == ShardKindQueue {
		sr, sok := tbl.Shard(part.OwnerGroupID)
		if !sok || sr.Kind != ShardKindQueue {
			return PartitionRow{}, ShardRow{}, false
		}
		return part, sr, true
	}
	if uint64(partID) > DefaultQueuePartitionIDBase && uint64(partID) <= uint64(stqueue.MaxLogicalLeasePartitionID) {
		shardID := uint32(uint64(partID) & 0x7fffffff)
		if sr, ok := tbl.Shard(shardID); ok && sr.Kind == ShardKindQueue {
			return PartitionRow{
				PartitionID:    partID,
				Kind:           ShardKindQueue,
				OwnerGroupID:   shardID,
				OwnershipEpoch: 1,
			}, sr, true
		}
	}
	return PartitionRow{}, ShardRow{}, false
}

// callQueuePartition routes a queue RPC directly by logical PartitionID,
// stamping Header.PartitionID and Header.OwnershipEpoch on every retry so
// redirects across live partition moves route transparently to the new owner.
func (c *Client) callQueuePartition(
	ctx context.Context,
	partID partition.PartitionID,
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	idempotent bool,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) error {
	if !partID.Valid() {
		return stqueue.ErrInvalidArg
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tbl := c.table.Load()
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		refreshed, err := c.RefreshTable(ctx)
		if err != nil {
			return err
		}
		tbl = refreshed
	}
	if tbl == nil {
		return ErrShardNotFound
	}
	if _, _, ok := routeQueuePartitionByID(tbl, partID); !ok {
		refreshed, err := c.RefreshTable(ctx)
		if err != nil {
			return err
		}
		tbl = refreshed
		if _, _, ok = routeQueuePartitionByID(tbl, partID); !ok {
			return ErrShardNotFound
		}
	}
	var (
		routedPartID partition.PartitionID
		routedEpoch  partition.OwnershipEpoch
	)
	return c.callQueue(
		ctx,
		func(curTbl *Table) (ShardRow, bool) {
			part, sr, ok := routeQueuePartitionByID(curTbl, partID)
			if !ok {
				routedPartID = 0
				routedEpoch = 0
				return ShardRow{}, false
			}
			routedPartID = part.PartitionID
			routedEpoch = part.OwnershipEpoch
			return sr, true
		},
		msgID,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			hdr.PartitionID = routedPartID
			hdr.OwnershipEpoch = routedEpoch
			return buildPayload(dst, hdr)
		},
		forceBulk,
		idempotent,
		decodeErr,
	)
}

// callQueueLease routes a queue lease RPC by LogicalToken.PartitionID when a
// LogicalLeaseToken is present (surviving live partition moves), falling back
// to the legacy 20-bit shard prefix embedded in leaseToken when LogicalToken is
// zero.
func (c *Client) callQueueLease(
	ctx context.Context,
	leaseToken uint64,
	logicalToken stqueue.LogicalLeaseToken,
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	idempotent bool,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) error {
	if hasLogicalLeaseToken(logicalToken) {
		if !logicalToken.IsValid() {
			return stqueue.ErrInvalidLeaseToken
		}
		return c.callQueuePartition(ctx, logicalToken.PartitionID, msgID, buildPayload, forceBulk, idempotent, decodeErr)
	}
	if leaseToken == 0 {
		return stqueue.ErrInvalidArg
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// QueueShardIDs is fixed at cluster init. Validate the embedded
	// 20-bit shard ID against the cached table (performing at most one refresh
	// if the table is not yet cached) so forged or corrupted lease tokens never
	// thrash the coordinator on every call.
	tbl := c.table.Load()
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		refreshed, err := c.RefreshTable(ctx)
		if err != nil {
			return err
		}
		tbl = refreshed
	}
	if tbl == nil {
		return ErrShardNotFound
	}
	if _, ok := tbl.RouteQueueLease(leaseToken); !ok {
		return ErrShardNotFound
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
// item's ExistingGroupID (and ItemIDHash) and stqueue.ErrDuplicateItem.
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

// maxControlLaneEnqueueBatchItems caps the item count that QueueEnqueueBatch
// sends over the 256 KiB control lane. Larger batches always use CallBulk so
// error responses with per-item wire error details never overflow the control
// lane and surface as ErrMutationOutcomeUnknown.
const maxControlLaneEnqueueBatchItems = 16

// QueueEnqueueBatch enqueues a batch of items, grouping items by their target
// queue shard (from Pointer.Scope.L4) and preserving exact input index order
// in the returned slice. Batches exceeding MaxSmallFrameBytes or
// maxControlLaneEnqueueBatchItems route over the bulk transport lane
// automatically. When any item or shard RPC fails, the returned error is
// non-nil while the returned slice preserves per-item outcomes at every input
// index.
func (c *Client) QueueEnqueueBatch(ctx context.Context, reqs []stqueue.EnqueueReq) ([]QueueEnqueueBatchItemResult, error) {
	n := len(reqs)
	if n == 0 {
		return nil, nil
	}
	if n > MaxEnqueueBatchItems {
		return nil, fmt.Errorf("cluster: enqueue batch count %d exceeds max %d: %w", n, MaxEnqueueBatchItems, stqueue.ErrInvalidArg)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for i := range reqs {
		if err := validateEnqueueBatchItemFields(&reqs[i]); err != nil {
			return nil, err
		}
	}

	tbl := c.table.Load()
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		refreshed, err := c.RefreshTable(ctx)
		if err != nil {
			return nil, mapQueueClientErr(err)
		}
		tbl = refreshed
	}
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		return nil, ErrShardNotFound
	}

	type groupKey struct {
		shardID uint32
		partID  partition.PartitionID
	}
	type shardGroup struct {
		shardID   uint32
		partID    partition.PartitionID
		firstSlot uint16
		sameSlot  bool
		estBytes  uint64
		indices   []int
		items     []stqueue.EnqueueReq
	}

	// groupItems groups pendingIndices against a single consistent Table
	// snapshot. If any slot misses in tbl, it refreshes the table once and
	// restarts grouping from index 0 so no mixed-version table grouping occurs.
	groupItems := func(curTbl *Table, pendingIndices []int) ([]shardGroup, *Table, error) {
		refreshedOnce := false
		for {
			var (
				groups   []shardGroup
				groupIdx map[groupKey]int
				missed   bool
			)
			for _, idx := range pendingIndices {
				slot := QueueSlot(reqs[idx].Pointer.Scope.L4)
				var (
					sr     ShardRow
					partID partition.PartitionID
					ok     bool
				)
				if pr, row, pok := curTbl.RouteQueuePartition(slot); pok {
					sr = row
					partID = pr.PartitionID
					ok = true
				} else {
					sr, ok = curTbl.RouteQueue(slot)
				}
				if !ok {
					if !refreshedOnce {
						refreshedOnce = true
						if refreshed, err := c.RefreshTable(ctx); err == nil && refreshed != nil {
							curTbl = refreshed
							missed = true
							break
						}
					}
					return nil, curTbl, ErrShardNotFound
				}
				gk := groupKey{shardID: sr.ShardID, partID: partID}
				gi := -1
				if len(groups) == 1 && groups[0].shardID == gk.shardID && groups[0].partID == gk.partID {
					gi = 0
				} else if groupIdx != nil {
					if existing, found := groupIdx[gk]; found {
						gi = existing
					}
				}
				if gi < 0 {
					gi = len(groups)
					if len(groups) == 1 && groupIdx == nil {
						groupIdx = map[groupKey]int{{shardID: groups[0].shardID, partID: groups[0].partID}: 0}
					}
					if groupIdx != nil {
						groupIdx[gk] = gi
					}
					capHint := 1
					if gi == 0 {
						capHint = len(pendingIndices)
					}
					groups = append(groups, shardGroup{
						shardID:   sr.ShardID,
						partID:    partID,
						firstSlot: slot,
						sameSlot:  true,
						estBytes:  uint64(queueClientHeaderSize) + 4,
						indices:   make([]int, 0, capHint),
						items:     make([]stqueue.EnqueueReq, 0, capHint),
					})
				} else if groups[gi].sameSlot && groups[gi].firstSlot != slot {
					groups[gi].sameSlot = false
				}
				groups[gi].indices = append(groups[gi].indices, idx)
				groups[gi].items = append(groups[gi].items, reqs[idx])
				groups[gi].estBytes += uint64(enqueueReqWireSize(&reqs[idx]))
			}
			if missed {
				continue
			}
			// Validate total encoded frame size per shard before sending any
			// RPC so local validation rejects >MaxBulkFrameBytes upfront
			// without partial commits on sibling shards.
			const maxEnqueueBatchWALBytes uint64 = 512 << 10
			perShardBytes := make(map[uint32]uint64, len(groups))
			for _, g := range groups {
				if perShardBytes[g.shardID] == 0 {
					perShardBytes[g.shardID] = g.estBytes
				} else {
					perShardBytes[g.shardID] += g.estBytes - (uint64(queueClientHeaderSize) + 4)
				}
				if perShardBytes[g.shardID] > uint64(tcp.MaxBulkFrameBytes) {
					return nil, curTbl, fmt.Errorf("cluster: encoded queue enqueue batch for shard %d size %d exceeds max bulk frame size %d: %w: %w",
						g.shardID, perShardBytes[g.shardID], tcp.MaxBulkFrameBytes, tcp.ErrFrameTooLarge, stqueue.ErrInvalidArg)
				}
			}
			// Auto-chunk large per-partition batches so each RPC stays safely
			// below the 1 MiB WAL staging record cap (unless a single item
			// exceeds maxEnqueueBatchWALBytes on its own).
			chunked := make([]shardGroup, 0, len(groups))
			baseHdrBytes := uint64(queueClientHeaderSize) + 4
			for _, g := range groups {
				if g.estBytes <= maxEnqueueBatchWALBytes || len(g.items) <= 1 {
					chunked = append(chunked, g)
					continue
				}
				cur := shardGroup{
					shardID:   g.shardID,
					partID:    g.partID,
					firstSlot: QueueSlot(g.items[0].Pointer.Scope.L4),
					sameSlot:  true,
					estBytes:  baseHdrBytes,
				}
				for j := range g.items {
					itemBytes := uint64(enqueueReqWireSize(&g.items[j]))
					if len(cur.items) > 0 && cur.estBytes+itemBytes > maxEnqueueBatchWALBytes {
						chunked = append(chunked, cur)
						cur = shardGroup{
							shardID:   g.shardID,
							partID:    g.partID,
							firstSlot: QueueSlot(g.items[j].Pointer.Scope.L4),
							sameSlot:  true,
							estBytes:  baseHdrBytes,
						}
					}
					itemSlot := QueueSlot(g.items[j].Pointer.Scope.L4)
					if len(cur.items) > 0 && cur.sameSlot && itemSlot != cur.firstSlot {
						cur.sameSlot = false
					}
					cur.indices = append(cur.indices, g.indices[j])
					cur.items = append(cur.items, g.items[j])
					cur.estBytes += itemBytes
				}
				if len(cur.items) > 0 {
					chunked = append(chunked, cur)
				}
			}
			return chunked, curTbl, nil
		}
	}

	pending := make([]int, n)
	for i := range pending {
		pending[i] = i
	}
	groups, tbl, err := groupItems(tbl, pending)
	if err != nil {
		return nil, err
	}

	results := make([]QueueEnqueueBatchItemResult, n)

	type groupOutcome struct {
		err          error
		needsRegroup bool
	}

	callGroup := func(callCtx context.Context, g shardGroup) groupOutcome {
		var (
			wireResp     QueueEnqueueBatchResp
			splitInRoute bool
			routedPartID partition.PartitionID
			routedEpoch  partition.OwnershipEpoch
		)
		forceBulk := g.estBytes > uint64(MaxSmallFrameBytes) || len(g.items) > maxControlLaneEnqueueBatchItems
		routeFn := func(curTbl *Table) (ShardRow, bool) {
			if curTbl == nil {
				return ShardRow{}, false
			}
			var (
				firstRow  ShardRow
				firstPart partition.PartitionID
				firstEp   partition.OwnershipEpoch
				ok        bool
			)
			if pr, sr, pok := curTbl.RouteQueuePartition(g.firstSlot); pok {
				firstRow = sr
				firstPart = pr.PartitionID
				firstEp = pr.OwnershipEpoch
				ok = true
			} else {
				firstRow, ok = curTbl.RouteQueue(g.firstSlot)
			}
			if !ok {
				return ShardRow{}, false
			}
			if !g.sameSlot {
				for _, it := range g.items[1:] {
					itemSlot := QueueSlot(it.Pointer.Scope.L4)
					var (
						sr  ShardRow
						pid partition.PartitionID
						iok bool
					)
					if pr, row, pok := curTbl.RouteQueuePartition(itemSlot); pok {
						sr = row
						pid = pr.PartitionID
						iok = true
					} else {
						sr, iok = curTbl.RouteQueue(itemSlot)
					}
					if !iok {
						return ShardRow{}, false
					}
					if sr.ShardID != firstRow.ShardID || pid != firstPart {
						// Slots in this group now span multiple shards or partitions;
						// stop inner retries so the outer loop regroups cleanly.
						splitInRoute = true
						return ShardRow{}, false
					}
				}
			}
			routedPartID = firstPart
			routedEpoch = firstEp
			return firstRow, true
		}
		err := c.callQueue(
			callCtx,
			routeFn,
			MsgQueueEnqueueBatch,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				hdr.PartitionID = routedPartID
				hdr.OwnershipEpoch = routedEpoch
				return appendQueueEnqueueBatchReq(dst, QueueEnqueueBatchReq{
					Header: hdr,
					Items:  g.items,
				})
			},
			forceBulk,
			false,
			func(b []byte) (error, error) {
				var decErr error
				wireResp, decErr = DecodeQueueEnqueueBatchResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(wireResp.Err), nil
			},
		)
		if splitInRoute {
			return groupOutcome{err: ErrWrongShard, needsRegroup: true}
		}
		if err == nil {
			if wErr := DecodeWireError(wireResp.Err); wErr != nil {
				err = mapQueueClientErr(wErr)
			}
		}
		if err != nil {
			if errors.Is(err, ErrWrongShard) || errors.Is(err, ErrPartitionMoved) {
				return groupOutcome{err: err, needsRegroup: true}
			}
			for _, idx := range g.indices {
				results[idx].Err = err
			}
			return groupOutcome{err: err}
		}
		if len(wireResp.Results) != len(g.indices) {
			mismatchErr := fmt.Errorf("%w: enqueue batch response length %d != request %d", ErrInvalidMessage, len(wireResp.Results), len(g.indices))
			for _, idx := range g.indices {
				results[idx].Err = mismatchErr
			}
			return groupOutcome{err: mismatchErr}
		}
		var itemErrs []error
		for k, idx := range g.indices {
			r := wireResp.Results[k]
			itemErr := mapQueueClientErr(DecodeWireError(r.Err))
			results[idx] = QueueEnqueueBatchItemResult{
				Resp: stqueue.EnqueueResp{
					LSN:             r.LSN,
					ItemIDHash:      r.ItemIDHash,
					ExistingGroupID: r.ExistingGroupID,
				},
				Err: itemErr,
			}
			if itemErr != nil {
				itemErrs = append(itemErrs, itemErr)
			}
		}
		if len(itemErrs) == 1 {
			return groupOutcome{err: itemErrs[0]}
		}
		if len(itemErrs) > 1 {
			return groupOutcome{err: errors.Join(itemErrs...)}
		}
		return groupOutcome{}
	}

	var finalErrs []error
	maxRegroupAttempts := max(1, c.maxRetries)
	regroupBackoff := c.retryBackoff

	for regroupAttempt := 0; ; regroupAttempt++ {
		outcomes := make([]groupOutcome, len(groups))
		if len(groups) == 1 {
			outcomes[0] = callGroup(ctx, groups[0])
		} else {
			// Dispatch chunks targeting the same (shardID, partID) sequentially
			// so duplicate and singleton ordering across auto-chunk boundaries
			// is deterministic, while dispatching distinct targets concurrently.
			type laneKey struct {
				shardID uint32
				partID  partition.PartitionID
			}
			laneIdx := make(map[laneKey]int, len(groups))
			lanes := make([][]int, 0, len(groups))
			for gi := range groups {
				lk := laneKey{shardID: groups[gi].shardID, partID: groups[gi].partID}
				li, ok := laneIdx[lk]
				if !ok {
					li = len(lanes)
					laneIdx[lk] = li
					lanes = append(lanes, nil)
				}
				lanes[li] = append(lanes[li], gi)
			}
			if len(lanes) == 1 {
				for _, gi := range lanes[0] {
					outcomes[gi] = callGroup(ctx, groups[gi])
				}
			} else {
				callCtx := withQueueShardLimits(ctx, newQueueShardLimits())
				var wg sync.WaitGroup
				for _, lane := range lanes {
					wg.Add(1)
					go func(lane []int) {
						defer wg.Done()
						for _, gi := range lane {
							outcomes[gi] = callGroup(callCtx, groups[gi])
						}
					}(lane)
				}
				wg.Wait()
			}
		}

		var nextPending []int
		var regroupErrs []error
		for gi, out := range outcomes {
			if out.needsRegroup {
				if regroupAttempt < maxRegroupAttempts {
					nextPending = append(nextPending, groups[gi].indices...)
				} else {
					for _, idx := range groups[gi].indices {
						results[idx].Err = out.err
					}
					finalErrs = append(finalErrs, out.err)
				}
				regroupErrs = append(regroupErrs, out.err)
				continue
			}
			if out.err != nil {
				finalErrs = append(finalErrs, out.err)
			}
		}

		if len(nextPending) == 0 {
			break
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			for _, idx := range nextPending {
				results[idx].Err = ctxErr
			}
			finalErrs = append(finalErrs, ctxErr)
			break
		}
		refreshed, refErr := c.RefreshTable(ctx)
		if refErr == nil && refreshed != nil {
			tbl = refreshed
		} else if cached := c.table.Load(); cached != nil {
			tbl = cached
		}
		nextGroups, nextTbl, gErr := groupItems(tbl, nextPending)
		if gErr != nil {
			for _, idx := range nextPending {
				results[idx].Err = gErr
			}
			finalErrs = append(finalErrs, gErr)
			break
		}
		tbl = nextTbl
		// Sleep only when regrouping did not split the group (i.e. stale server
		// or unpropagated routing table); when slots split into new groups,
		// retry immediately against the fresh routes.
		if len(nextGroups) <= len(regroupErrs) {
			if sleepErr := sleepClock(ctx, c.clock, regroupBackoff); sleepErr != nil {
				for _, idx := range nextPending {
					results[idx].Err = sleepErr
				}
				finalErrs = append(finalErrs, sleepErr)
				break
			}
			regroupBackoff = min(regroupBackoff*2, maxClientRetryBackoff)
		}
		groups = nextGroups
	}

	if len(finalErrs) == 1 {
		return results, finalErrs[0]
	}
	if len(finalErrs) > 1 {
		return results, errors.Join(finalErrs...)
	}
	return results, nil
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

// QueueClaimWork long-polls shardID for ready work from the highest-priority
// or earliest-due ready pointer on that shard.
//
// It always routes over the bulk transport lane (CallBulk), forces provisional
// claims with a 2s default TTL, assigns a stable (OwnerID, Seq) nonce preserved
// across all retries so primary replay deduplicates after
// ErrMutationOutcomeUnknown or dropped replies, recomputes MaxWait from the
// remaining budget before each attempt, and backs off on ErrLimitExceeded
// (50-200ms with jitter) and ErrOverlayFull while time remains.
func (c *Client) QueueClaimWork(ctx context.Context, shardID uint32, req stqueue.ClaimWorkReq) (stqueue.ClaimWorkResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stqueue.ClaimWorkResp{}, err
	}

	req.Provisional = true
	if req.LeaseTTLMS <= 0 {
		req.LeaseTTLMS = stqueue.DefaultProvisionalLeaseTTL.Milliseconds()
	}
	var zeroOwner [16]byte
	if req.OwnerID == zeroOwner {
		req.OwnerID = c.defaultOwnerID
	}
	if req.Seq == 0 {
		req.Seq = c.claimWorkSeq.Add(1)
	}
	req.ShardID = shardID

	initialMaxWait := req.MaxWait
	if initialMaxWait < 0 {
		initialMaxWait = 0
	}
	startMono := c.clock.MonoNow()
	waitDeadlineMono := startMono + initialMaxWait
	ctxDL, hasCtxDL := ctx.Deadline()

	remainingBudget := func() time.Duration {
		rem := waitDeadlineMono - c.clock.MonoNow()
		if rem < 0 {
			rem = 0
		}
		if hasCtxDL {
			untilDL := time.Until(ctxDL) - stqueue.DefaultClaimWorkMargin
			if untilDL < 0 {
				untilDL = 0
			}
			if untilDL < rem {
				rem = untilDL
			}
		}
		return rem
	}

	computeMaxWait := func() time.Duration {
		rem := remainingBudget()
		if rem > stqueue.MaxClaimWorkParkSlice {
			rem = stqueue.MaxClaimWorkParkSlice
		}
		return rem
	}

	limitBackoffCap := claimWorkLimitBaseBackoff
	overlayBackoff := c.retryBackoff
	outerRetryBackoff := c.retryBackoff
	nonBlockingRetries := 0

	for {
		if err := ctx.Err(); err != nil {
			return stqueue.ClaimWorkResp{}, err
		}

		var (
			routeMissing   bool
			resp           QueueClaimWorkResp
			attemptMaxWait time.Duration
		)
		route := func(tbl *Table) (ShardRow, bool) {
			if tbl == nil {
				routeMissing = true
				return ShardRow{}, false
			}
			sr, ok := tbl.Shard(shardID)
			if !ok || sr.Kind != ShardKindQueue {
				routeMissing = true
				return ShardRow{}, false
			}
			routeMissing = false
			return sr, true
		}

		buildPayload := func(dst []byte, hdr ClientHeader) ([]byte, error) {
			attemptReq := req
			attemptMaxWait = computeMaxWait()
			attemptReq.MaxWait = attemptMaxWait
			b, err := appendQueueClaimWorkReq(dst, QueueClaimWorkReq{
				Header: hdr,
				Req:    attemptReq,
			})
			if err != nil {
				return nil, err
			}
			if len(b) > tcp.MaxBulkFrameBytes {
				return nil, fmt.Errorf("cluster: encoded queue request size %d exceeds max bulk frame size %d: %w",
					len(b), tcp.MaxBulkFrameBytes, stqueue.ErrInvalidArg)
			}
			return b, nil
		}

		attemptTimeoutFn := func() time.Duration {
			d := attemptMaxWait + claimWorkAttemptHeadroom
			if d < minClaimWorkAttemptTimeout {
				d = minClaimWorkAttemptTimeout
			}
			if hasCtxDL {
				if until := time.Until(ctxDL); until > 0 && until < d {
					d = until
				}
			}
			return d
		}

		decodeErr := func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueClaimWorkResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		}

		_, err := c.routeAndCallWithAttemptTimeout(ctx, route, MsgQueueClaimWork, buildPayload, true, true, attemptTimeoutFn, decodeErr)
		if err != nil {
			if ctx.Err() != nil {
				return stqueue.ClaimWorkResp{}, mapQueueClientErr(err)
			}
			if errors.Is(err, ErrWrongShard) && routeMissing {
				return stqueue.ClaimWorkResp{}, ErrShardNotFound
			}
			if isFatalTransportError(err) || errors.Is(err, ErrInvalidMessage) || errors.Is(err, stqueue.ErrInvalidArg) {
				return stqueue.ClaimWorkResp{}, mapQueueClientErr(err)
			}
			if initialMaxWait <= 0 {
				return stqueue.ClaimWorkResp{}, mapQueueClientErr(err)
			}
			rem := remainingBudget()
			if rem <= 0 {
				return stqueue.ClaimWorkResp{}, mapQueueClientErr(err)
			}
			sleepDur := min(outerRetryBackoff, rem)
			if sleepErr := sleepClock(ctx, c.clock, sleepDur); sleepErr != nil {
				return stqueue.ClaimWorkResp{}, sleepErr
			}
			outerRetryBackoff = min(outerRetryBackoff*2, maxClientRetryBackoff)
			continue
		}

		wErr := DecodeWireError(resp.Err)
		if wErr == nil {
			return resp.Resp, nil
		}

		if errors.Is(wErr, statestore.ErrLimitExceeded) {
			var sleepDur time.Duration
			if initialMaxWait > 0 {
				rem := remainingBudget()
				if rem <= 0 {
					return stqueue.ClaimWorkResp{}, wErr
				}
				sleepDur = min(claimWorkLimitBackoff(limitBackoffCap), rem)
			} else {
				if nonBlockingRetries >= c.maxRetries {
					return stqueue.ClaimWorkResp{}, wErr
				}
				if hasCtxDL && time.Until(ctxDL) <= stqueue.DefaultClaimWorkMargin {
					return stqueue.ClaimWorkResp{}, wErr
				}
				nonBlockingRetries++
				sleepDur = claimWorkLimitBackoff(limitBackoffCap)
				if hasCtxDL {
					if avail := time.Until(ctxDL) - stqueue.DefaultClaimWorkMargin; avail > 0 && sleepDur > avail {
						sleepDur = avail
					}
				}
			}
			limitBackoffCap = min(limitBackoffCap*2, claimWorkLimitMaxBackoff)
			if sleepErr := sleepClock(ctx, c.clock, sleepDur); sleepErr != nil {
				return stqueue.ClaimWorkResp{}, sleepErr
			}
			continue
		}

		if errors.Is(wErr, stqueue.ErrOverlayFull) {
			var sleepDur time.Duration
			if initialMaxWait > 0 {
				rem := remainingBudget()
				if rem <= 0 {
					return stqueue.ClaimWorkResp{}, wErr
				}
				sleepDur = min(overlayBackoff, rem)
			} else {
				if nonBlockingRetries >= c.maxRetries {
					return stqueue.ClaimWorkResp{}, wErr
				}
				if hasCtxDL && time.Until(ctxDL) <= stqueue.DefaultClaimWorkMargin {
					return stqueue.ClaimWorkResp{}, wErr
				}
				nonBlockingRetries++
				sleepDur = overlayBackoff
				if hasCtxDL {
					if avail := time.Until(ctxDL) - stqueue.DefaultClaimWorkMargin; avail > 0 && sleepDur > avail {
						sleepDur = avail
					}
				}
			}
			overlayBackoff = min(overlayBackoff*2, maxClientRetryBackoff)
			if sleepErr := sleepClock(ctx, c.clock, sleepDur); sleepErr != nil {
				return stqueue.ClaimWorkResp{}, sleepErr
			}
			continue
		}

		return stqueue.ClaimWorkResp{}, mapQueueClientErr(wErr)
	}
}

// QueueClaimWorkNode long-polls nodeID across all (or req.ShardIDs subset of)
// local primary Queue shards hosted on that node, returning claimed items from
// whichever shard has due work or wakes first.
//
// It always routes over the bulk transport lane (CallBulk), forces provisional
// claims with a 2s default TTL, assigns a stable (OwnerID, Seq) nonce preserved
// across retries so shard replay caches deduplicate after lost replies, backs
// off on ErrLimitExceeded and ErrOverlayFull while wait budget remains, and
// refreshes routing when the node reports PrimaryShardCount == 0 or becomes
// unavailable.
func (c *Client) QueueClaimWorkNode(ctx context.Context, nodeID string, req stqueue.ClaimWorkNodeReq) (stqueue.ClaimWorkNodeResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stqueue.ClaimWorkNodeResp{}, err
	}
	if nodeID == "" {
		return stqueue.ClaimWorkNodeResp{}, stqueue.ErrInvalidArg
	}

	req.Provisional = true
	if req.LeaseTTLMS <= 0 {
		req.LeaseTTLMS = stqueue.DefaultProvisionalLeaseTTL.Milliseconds()
	}
	var zeroOwner [16]byte
	if req.OwnerID == zeroOwner {
		req.OwnerID = c.defaultOwnerID
	}
	if req.Seq == 0 {
		req.Seq = c.claimWorkSeq.Add(1)
	}

	initialMaxWait := req.MaxWait
	if initialMaxWait < 0 {
		initialMaxWait = 0
	}
	startMono := c.clock.MonoNow()
	waitDeadlineMono := startMono + initialMaxWait
	ctxDL, hasCtxDL := ctx.Deadline()

	remainingBudget := func() time.Duration {
		rem := waitDeadlineMono - c.clock.MonoNow()
		if rem < 0 {
			rem = 0
		}
		if hasCtxDL {
			untilDL := time.Until(ctxDL) - stqueue.DefaultClaimWorkMargin
			if untilDL < 0 {
				untilDL = 0
			}
			if untilDL < rem {
				rem = untilDL
			}
		}
		return rem
	}

	computeMaxWait := func() time.Duration {
		rem := remainingBudget()
		if rem > stqueue.MaxClaimWorkParkSlice {
			rem = stqueue.MaxClaimWorkParkSlice
		}
		return rem
	}

	limitBackoffCap := claimWorkLimitBaseBackoff
	overlayBackoff := c.retryBackoff
	transportBackoff := c.retryBackoff
	nonBlockingRetries := 0
	transportRetries := 0
	const maxNodeTransportRetries = 3

	for {
		if err := ctx.Err(); err != nil {
			return stqueue.ClaimWorkNodeResp{}, err
		}

		tbl, err := c.ensureTable(ctx)
		if err != nil {
			return stqueue.ClaimWorkNodeResp{}, mapQueueClientErr(err)
		}
		targetAddr := tbl.NodeAddr(nodeID)
		if targetAddr == "" {
			refreshed, refErr := c.refreshAfter(ctx, tbl.Version)
			if refErr == nil && refreshed != nil {
				tbl = refreshed
				targetAddr = tbl.NodeAddr(nodeID)
			}
		}
		if targetAddr == "" {
			return stqueue.ClaimWorkNodeResp{}, ErrPeerUnavailable
		}

		attemptReq := req
		attemptMaxWait := computeMaxWait()
		attemptReq.MaxWait = attemptMaxWait

		bp := acquireBinBuf(256)
		payload, err := appendQueueClaimWorkNodeReq((*bp)[:0], QueueClaimWorkNodeReq{
			Header: ClientHeader{
				ShardID:      0,
				TableVersion: tbl.Version,
			},
			Req: attemptReq,
		})
		if err != nil {
			releaseBinBuf(bp)
			return stqueue.ClaimWorkNodeResp{}, err
		}
		if len(payload) > tcp.MaxBulkFrameBytes {
			*bp = payload[:0]
			releaseBinBuf(bp)
			return stqueue.ClaimWorkNodeResp{}, fmt.Errorf("cluster: encoded queue request size %d exceeds max bulk frame size %d: %w",
				len(payload), tcp.MaxBulkFrameBytes, stqueue.ErrInvalidArg)
		}

		perAttemptTimeout := attemptMaxWait + claimWorkAttemptHeadroom
		if perAttemptTimeout < minClaimWorkAttemptTimeout {
			perAttemptTimeout = minClaimWorkAttemptTimeout
		}
		if hasCtxDL {
			if until := time.Until(ctxDL); until > 0 && until < perAttemptTimeout {
				perAttemptTimeout = until
			}
		}
		callCtx, cancelAttempt := context.WithTimeout(ctx, perAttemptTimeout)
		respID, respBytes, rpcErr := c.callNode(callCtx, targetAddr, MsgQueueClaimWorkNode, payload, true, true)
		var attemptCause error
		if callCtx.Err() != nil && ctx.Err() == nil {
			attemptCause = callCtx.Err()
		}
		cancelAttempt()
		*bp = payload[:0]
		releaseBinBuf(bp)

		if rpcErr != nil {
			if ctx.Err() != nil {
				return stqueue.ClaimWorkNodeResp{}, ctx.Err()
			}
			if isFatalTransportError(rpcErr) {
				return stqueue.ClaimWorkNodeResp{}, mapQueueClientErr(rpcErr)
			}
			if attemptCause != nil && errors.Is(attemptCause, context.DeadlineExceeded) {
				rpcErr = attemptCause
			}
			if !errors.Is(rpcErr, tcp.ErrOverloaded) {
				if refreshed, refErr := c.refreshAfter(ctx, tbl.Version); refErr == nil && refreshed != nil {
					tbl = refreshed
					// Stop retrying immediately if failover moved all Queue
					// primaries off this node so callers reconcile right away.
					if !tableHasQueuePrimaryOnNode(tbl, nodeID) {
						return stqueue.ClaimWorkNodeResp{}, mapQueueClientErr(rpcErr)
					}
				}
			}
			transportRetries++
			if transportRetries > min(c.maxRetries, maxNodeTransportRetries) {
				return stqueue.ClaimWorkNodeResp{}, mapQueueClientErr(rpcErr)
			}
			var sleepDur time.Duration
			if initialMaxWait > 0 {
				rem := remainingBudget()
				if rem <= 0 {
					return stqueue.ClaimWorkNodeResp{}, mapQueueClientErr(rpcErr)
				}
				sleepDur = min(transportBackoff, rem)
			} else {
				sleepDur = transportBackoff
			}
			transportBackoff = min(transportBackoff*2, maxClientRetryBackoff)
			if sleepErr := sleepClock(ctx, c.clock, sleepDur); sleepErr != nil {
				return stqueue.ClaimWorkNodeResp{}, sleepErr
			}
			continue
		}

		if respID != MsgQueueClaimWorkNode {
			return stqueue.ClaimWorkNodeResp{}, fmt.Errorf("%w: unexpected client response msgID %d (want %d)", ErrInvalidMessage, respID, MsgQueueClaimWorkNode)
		}
		wireResp, decErr := DecodeQueueClaimWorkNodeResp(respBytes)
		if decErr != nil {
			return stqueue.ClaimWorkNodeResp{}, decErr
		}
		wErr := DecodeWireError(wireResp.Err)
		if wErr == nil {
			if wireResp.Resp.PrimaryShardCount == 0 && len(wireResp.Resp.Resp.Items) == 0 {
				_, _ = c.refreshAfter(ctx, tbl.Version)
			}
			return wireResp.Resp, nil
		}

		if errors.Is(wErr, statestore.ErrLimitExceeded) {
			var sleepDur time.Duration
			if initialMaxWait > 0 {
				rem := remainingBudget()
				if rem <= 0 {
					return stqueue.ClaimWorkNodeResp{}, wErr
				}
				sleepDur = min(claimWorkLimitBackoff(limitBackoffCap), rem)
			} else {
				if nonBlockingRetries >= c.maxRetries {
					return stqueue.ClaimWorkNodeResp{}, wErr
				}
				if hasCtxDL && time.Until(ctxDL) <= stqueue.DefaultClaimWorkMargin {
					return stqueue.ClaimWorkNodeResp{}, wErr
				}
				nonBlockingRetries++
				sleepDur = claimWorkLimitBackoff(limitBackoffCap)
				if hasCtxDL {
					if avail := time.Until(ctxDL) - stqueue.DefaultClaimWorkMargin; avail > 0 && sleepDur > avail {
						sleepDur = avail
					}
				}
			}
			limitBackoffCap = min(limitBackoffCap*2, claimWorkLimitMaxBackoff)
			if sleepErr := sleepClock(ctx, c.clock, sleepDur); sleepErr != nil {
				return stqueue.ClaimWorkNodeResp{}, sleepErr
			}
			continue
		}

		if errors.Is(wErr, stqueue.ErrOverlayFull) {
			var sleepDur time.Duration
			if initialMaxWait > 0 {
				rem := remainingBudget()
				if rem <= 0 {
					return stqueue.ClaimWorkNodeResp{}, wErr
				}
				sleepDur = min(overlayBackoff, rem)
			} else {
				if nonBlockingRetries >= c.maxRetries {
					return stqueue.ClaimWorkNodeResp{}, wErr
				}
				if hasCtxDL && time.Until(ctxDL) <= stqueue.DefaultClaimWorkMargin {
					return stqueue.ClaimWorkNodeResp{}, wErr
				}
				nonBlockingRetries++
				sleepDur = overlayBackoff
				if hasCtxDL {
					if avail := time.Until(ctxDL) - stqueue.DefaultClaimWorkMargin; avail > 0 && sleepDur > avail {
						sleepDur = avail
					}
				}
			}
			overlayBackoff = min(overlayBackoff*2, maxClientRetryBackoff)
			if sleepErr := sleepClock(ctx, c.clock, sleepDur); sleepErr != nil {
				return stqueue.ClaimWorkNodeResp{}, sleepErr
			}
			continue
		}

		if errors.Is(wErr, stqueue.ErrClosed) || errors.Is(wErr, ErrReplicaClosed) {
			_, _ = c.refreshAfter(ctx, tbl.Version)
		}
		return stqueue.ClaimWorkNodeResp{}, mapQueueClientErr(wErr)
	}
}

// QueueConfirmLease confirms a provisional lease on the shard encoded in
// req.LeaseToken >> 44 and returns the server-committed LeaseExpiresAtMS.
// ConfirmLease is strictly idempotent for a fixed LeaseToken, so retries across
// a primary failover safely confirm the same active lease (or return
// ErrInvalidLease if expired/acked) without cancelling in-flight work.
func (c *Client) QueueConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
	var resp QueueConfirmLeaseResp
	err := c.callQueueLease(
		ctx,
		req.LeaseToken,
		req.LogicalToken,
		MsgQueueConfirmLease,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueConfirmLeaseReq(dst, QueueConfirmLeaseReq{
				Header: hdr,
				Req:    req,
			})
		},
		false,
		true,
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

// QueueConfirmLeaseBatch confirms multiple provisional leases, grouping items
// by the top 20-bit shard ID embedded in each LeaseToken so each target shard
// executes 1 RPC and 1 WAL record. Results preserve input order. ConfirmLease
// is strictly idempotent for fixed LeaseTokens, so retries across primary
// failover safely confirm active leases.
func (c *Client) QueueConfirmLeaseBatch(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
	n := len(req.Items)
	hasPark := req.Park != nil && (req.Park.WakeAtMS > 0 || req.Park.TTLMS > 0) && !stqueue.IsFinalizePointer(req.Park.Pointer)
	if n == 0 && !hasPark {
		return stqueue.ConfirmLeaseBatchResp{}, nil
	}
	if n > stqueue.MaxLeaseBatchItems {
		return stqueue.ConfirmLeaseBatchResp{}, stqueue.ErrInvalidArg
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stqueue.ConfirmLeaseBatchResp{}, err
	}
	tbl := c.table.Load()
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		refreshed, err := c.RefreshTable(ctx)
		if err != nil {
			return stqueue.ConfirmLeaseBatchResp{}, err
		}
		tbl = refreshed
	}
	if tbl == nil {
		return stqueue.ConfirmLeaseBatchResp{}, ErrShardNotFound
	}

	type groupKey struct {
		shardID uint32
		partID  partition.PartitionID
	}
	type shardGroup struct {
		shardID uint32
		partID  partition.PartitionID
		indices []int
		items   []stqueue.ConfirmLeaseReq
		park    *stqueue.ConfirmLeasePark
	}

	results := make([]stqueue.ConfirmLeaseItemResult, n)
	seen := make(map[stqueue.ItemKey]struct{}, n)
	refreshedOnce := false
	hasLogicalItems := false
	var (
		groups   []shardGroup
		groupIdx map[groupKey]int
	)
	findOrCreateGroup := func(gk groupKey) int {
		if len(groups) == 1 && groups[0].shardID == gk.shardID && groups[0].partID == gk.partID {
			return 0
		}
		if groupIdx != nil {
			if existing, found := groupIdx[gk]; found {
				return existing
			}
		}
		gi := len(groups)
		if len(groups) == 1 && groupIdx == nil {
			groupIdx = map[groupKey]int{{shardID: groups[0].shardID, partID: groups[0].partID}: 0}
		}
		if groupIdx != nil {
			groupIdx[gk] = gi
		}
		capHint := 1
		if gi == 0 && n > 0 {
			capHint = n
		}
		groups = append(groups, shardGroup{
			shardID: gk.shardID,
			partID:  gk.partID,
			indices: make([]int, 0, capHint),
			items:   make([]stqueue.ConfirmLeaseReq, 0, capHint),
		})
		return gi
	}

	for i, it := range req.Items {
		if _, dup := seen[it.ItemIDHash]; dup {
			results[i].Err = stqueue.ErrInvalidArg
			continue
		}
		seen[it.ItemIDHash] = struct{}{}
		if hasLogicalLeaseToken(it.LogicalToken) {
			if !it.LogicalToken.IsValid() {
				results[i].Err = stqueue.ErrInvalidLeaseToken
				continue
			}
			hasLogicalItems = true
			part, sr, ok := routeQueuePartitionByID(tbl, it.LogicalToken.PartitionID)
			if !ok && !refreshedOnce {
				refreshedOnce = true
				if refreshed, err := c.RefreshTable(ctx); err == nil && refreshed != nil {
					tbl = refreshed
					part, sr, ok = routeQueuePartitionByID(tbl, it.LogicalToken.PartitionID)
				}
			}
			if !ok {
				results[i].Err = ErrShardNotFound
				continue
			}
			gi := findOrCreateGroup(groupKey{shardID: sr.ShardID, partID: part.PartitionID})
			groups[gi].indices = append(groups[gi].indices, i)
			groups[gi].items = append(groups[gi].items, it)
			continue
		}
		if it.LeaseToken == 0 {
			results[i].Err = stqueue.ErrInvalidArg
			continue
		}
		sr, ok := tbl.RouteQueueLease(it.LeaseToken)
		if !ok && !refreshedOnce {
			refreshedOnce = true
			if refreshed, err := c.RefreshTable(ctx); err == nil && refreshed != nil {
				tbl = refreshed
				sr, ok = tbl.RouteQueueLease(it.LeaseToken)
			}
		}
		if !ok {
			results[i].Err = ErrShardNotFound
			continue
		}
		gi := findOrCreateGroup(groupKey{shardID: sr.ShardID})
		groups[gi].indices = append(groups[gi].indices, i)
		groups[gi].items = append(groups[gi].items, it)
	}

	if hasPark {
		var (
			parkSR   ShardRow
			parkPart partition.PartitionID
			ok       bool
		)
		resolvePark := func(curTbl *Table) (ShardRow, partition.PartitionID, bool) {
			if hasLogicalItems || len(req.Items) == 0 {
				if pr, sr, pok := curTbl.RouteQueueGroupPartition(req.Park.Pointer.Scope.L4); pok {
					return sr, pr.PartitionID, true
				}
			}
			sr, rok := curTbl.RouteQueueGroup(req.Park.Pointer.Scope.L4)
			return sr, 0, rok
		}
		parkSR, parkPart, ok = resolvePark(tbl)
		if !ok && !refreshedOnce {
			refreshedOnce = true
			if refreshed, err := c.RefreshTable(ctx); err == nil && refreshed != nil {
				tbl = refreshed
				parkSR, parkPart, ok = resolvePark(tbl)
			}
		}
		if !ok {
			return stqueue.ConfirmLeaseBatchResp{Results: results}, ErrShardNotFound
		}
		gi := findOrCreateGroup(groupKey{shardID: parkSR.ShardID, partID: parkPart})
		parkCopy := *req.Park
		groups[gi].park = &parkCopy
	}

	if len(groups) == 0 {
		return stqueue.ConfirmLeaseBatchResp{Results: results}, nil
	}

	callGroup := func(callCtx context.Context, g shardGroup) error {
		var (
			wireResp     QueueConfirmLeaseBatchResp
			routedPartID partition.PartitionID
			routedEpoch  partition.OwnershipEpoch
		)
		err := c.callQueue(
			callCtx,
			func(curTbl *Table) (ShardRow, bool) {
				if g.partID != 0 {
					part, sr, ok := routeQueuePartitionByID(curTbl, g.partID)
					if !ok {
						routedPartID = 0
						routedEpoch = 0
						return ShardRow{}, false
					}
					routedPartID = part.PartitionID
					routedEpoch = part.OwnershipEpoch
					return sr, true
				}
				sr, ok := curTbl.Shard(g.shardID)
				if !ok || sr.Kind != ShardKindQueue {
					return ShardRow{}, false
				}
				return sr, true
			},
			MsgQueueConfirmLeaseBatch,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				if g.partID != 0 {
					hdr.PartitionID = routedPartID
					hdr.OwnershipEpoch = routedEpoch
				}
				return appendQueueConfirmLeaseBatchReq(dst, QueueConfirmLeaseBatchReq{
					Header: hdr,
					Req:    stqueue.ConfirmLeaseBatchReq{Items: g.items, Park: g.park},
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				wireResp, decErr = DecodeQueueConfirmLeaseBatchResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(wireResp.Err), nil
			},
		)
		if err == nil {
			if wErr := DecodeWireError(wireResp.Err); wErr != nil {
				err = mapQueueClientErr(wErr)
			}
		}
		if err != nil {
			for _, idx := range g.indices {
				results[idx].Err = err
			}
			return err
		}
		if len(wireResp.Results) != len(g.indices) {
			mismatchErr := fmt.Errorf("%w: confirm lease batch response length %d != request %d", ErrInvalidMessage, len(wireResp.Results), len(g.indices))
			for _, idx := range g.indices {
				results[idx].Err = mismatchErr
			}
			return mismatchErr
		}
		for k, idx := range g.indices {
			r := wireResp.Results[k]
			results[idx] = stqueue.ConfirmLeaseItemResult{
				LeaseExpiresAtMS: r.LeaseExpiresAtMS,
				Err:              mapQueueClientErr(DecodeWireError(r.Err)),
			}
		}
		return nil
	}

	if len(groups) == 1 {
		if err := callGroup(ctx, groups[0]); err != nil {
			return stqueue.ConfirmLeaseBatchResp{Results: results}, err
		}
		return stqueue.ConfirmLeaseBatchResp{Results: results}, nil
	}

	errs := make([]error, len(groups))
	callCtx := withQueueShardLimits(ctx, newQueueShardLimits())
	var wg sync.WaitGroup
	for gi := range groups {
		wg.Add(1)
		go func(gi int) {
			defer wg.Done()
			errs[gi] = callGroup(callCtx, groups[gi])
		}(gi)
	}
	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		return stqueue.ConfirmLeaseBatchResp{Results: results}, err
	}
	return stqueue.ConfirmLeaseBatchResp{Results: results}, nil
}

// QueueExtendLease extends (and optionally confirms) an active lease on the
// shard encoded in req.LeaseToken >> 44 and returns the server-committed
// LeaseExpiresAtMS. ExtendLease is strictly idempotent for a fixed
// LeaseToken, so retries across a primary failover safely extend the same
// active lease (or return ErrInvalidLease if expired/acked) without cancelling
// in-flight work.
func (c *Client) QueueExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error) {
	var resp QueueExtendLeaseResp
	err := c.callQueueLease(
		ctx,
		req.LeaseToken,
		req.LogicalToken,
		MsgQueueExtendLease,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueExtendLeaseReq(dst, QueueExtendLeaseReq{
				Header: hdr,
				Req:    req,
			})
		},
		false,
		true,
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
		req.LogicalToken,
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

// QueueAckLeaseBatch permanently acknowledges and removes multiple active
// leases, grouping items by the top 20-bit shard ID embedded in each
// LeaseToken so each target shard executes 1 RPC and 1 WAL record. Results
// preserve input order.
func (c *Client) QueueAckLeaseBatch(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
	n := len(req.Items)
	if n == 0 {
		return stqueue.AckLeaseBatchResp{}, nil
	}
	if n > stqueue.MaxLeaseBatchItems {
		return stqueue.AckLeaseBatchResp{}, stqueue.ErrInvalidArg
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stqueue.AckLeaseBatchResp{}, err
	}
	tbl := c.table.Load()
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		refreshed, err := c.RefreshTable(ctx)
		if err != nil {
			return stqueue.AckLeaseBatchResp{}, err
		}
		tbl = refreshed
	}
	if tbl == nil {
		return stqueue.AckLeaseBatchResp{}, ErrShardNotFound
	}

	type groupKey struct {
		shardID uint32
		partID  partition.PartitionID
	}
	type shardGroup struct {
		shardID uint32
		partID  partition.PartitionID
		indices []int
		items   []stqueue.AckLeaseReq
	}

	results := make([]stqueue.AckLeaseItemResult, n)
	seen := make(map[stqueue.ItemKey]struct{}, n)
	refreshedOnce := false
	var (
		groups   []shardGroup
		groupIdx map[groupKey]int
	)
	findOrCreateGroup := func(gk groupKey) int {
		if len(groups) == 1 && groups[0].shardID == gk.shardID && groups[0].partID == gk.partID {
			return 0
		}
		if groupIdx != nil {
			if existing, found := groupIdx[gk]; found {
				return existing
			}
		}
		gi := len(groups)
		if len(groups) == 1 && groupIdx == nil {
			groupIdx = map[groupKey]int{{shardID: groups[0].shardID, partID: groups[0].partID}: 0}
		}
		if groupIdx != nil {
			groupIdx[gk] = gi
		}
		capHint := 1
		if gi == 0 {
			capHint = n
		}
		groups = append(groups, shardGroup{
			shardID: gk.shardID,
			partID:  gk.partID,
			indices: make([]int, 0, capHint),
			items:   make([]stqueue.AckLeaseReq, 0, capHint),
		})
		return gi
	}
	for i, it := range req.Items {
		if _, dup := seen[it.ItemIDHash]; dup {
			results[i].Err = stqueue.ErrInvalidArg
			continue
		}
		seen[it.ItemIDHash] = struct{}{}
		if it.IdempotencyTTLMS < 0 {
			results[i].Err = stqueue.ErrInvalidArg
			continue
		}
		if hasLogicalLeaseToken(it.LogicalToken) {
			if !it.LogicalToken.IsValid() {
				results[i].Err = stqueue.ErrInvalidLeaseToken
				continue
			}
			part, sr, ok := routeQueuePartitionByID(tbl, it.LogicalToken.PartitionID)
			if !ok && !refreshedOnce {
				refreshedOnce = true
				if refreshed, err := c.RefreshTable(ctx); err == nil && refreshed != nil {
					tbl = refreshed
					part, sr, ok = routeQueuePartitionByID(tbl, it.LogicalToken.PartitionID)
				}
			}
			if !ok {
				results[i].Err = ErrShardNotFound
				continue
			}
			gi := findOrCreateGroup(groupKey{shardID: sr.ShardID, partID: part.PartitionID})
			groups[gi].indices = append(groups[gi].indices, i)
			groups[gi].items = append(groups[gi].items, it)
			continue
		}
		if it.LeaseToken == 0 {
			results[i].Err = stqueue.ErrInvalidArg
			continue
		}
		sr, ok := tbl.RouteQueueLease(it.LeaseToken)
		if !ok && !refreshedOnce {
			refreshedOnce = true
			if refreshed, err := c.RefreshTable(ctx); err == nil && refreshed != nil {
				tbl = refreshed
				sr, ok = tbl.RouteQueueLease(it.LeaseToken)
			}
		}
		if !ok {
			results[i].Err = ErrShardNotFound
			continue
		}
		gi := findOrCreateGroup(groupKey{shardID: sr.ShardID})
		groups[gi].indices = append(groups[gi].indices, i)
		groups[gi].items = append(groups[gi].items, it)
	}

	if len(groups) == 0 {
		return stqueue.AckLeaseBatchResp{Results: results}, nil
	}

	callGroup := func(callCtx context.Context, g shardGroup) error {
		var (
			wireResp     QueueAckLeaseBatchResp
			routedPartID partition.PartitionID
			routedEpoch  partition.OwnershipEpoch
		)
		err := c.callQueue(
			callCtx,
			func(curTbl *Table) (ShardRow, bool) {
				if g.partID != 0 {
					part, sr, ok := routeQueuePartitionByID(curTbl, g.partID)
					if !ok {
						routedPartID = 0
						routedEpoch = 0
						return ShardRow{}, false
					}
					routedPartID = part.PartitionID
					routedEpoch = part.OwnershipEpoch
					return sr, true
				}
				sr, ok := curTbl.Shard(g.shardID)
				if !ok || sr.Kind != ShardKindQueue {
					return ShardRow{}, false
				}
				return sr, true
			},
			MsgQueueAckLeaseBatch,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				if g.partID != 0 {
					hdr.PartitionID = routedPartID
					hdr.OwnershipEpoch = routedEpoch
				}
				return appendQueueAckLeaseBatchReq(dst, QueueAckLeaseBatchReq{
					Header: hdr,
					Req:    stqueue.AckLeaseBatchReq{Items: g.items},
				})
			},
			false,
			false,
			func(b []byte) (error, error) {
				var decErr error
				wireResp, decErr = DecodeQueueAckLeaseBatchResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(wireResp.Err), nil
			},
		)
		if err == nil {
			if wErr := DecodeWireError(wireResp.Err); wErr != nil {
				err = mapQueueClientErr(wErr)
			}
		}
		if err != nil {
			for _, idx := range g.indices {
				results[idx].Err = err
			}
			return err
		}
		if len(wireResp.Results) != len(g.indices) {
			mismatchErr := fmt.Errorf("%w: ack lease batch response length %d != request %d", ErrInvalidMessage, len(wireResp.Results), len(g.indices))
			for _, idx := range g.indices {
				results[idx].Err = mismatchErr
			}
			return mismatchErr
		}
		for k, idx := range g.indices {
			results[idx] = stqueue.AckLeaseItemResult{
				Err: mapQueueClientErr(DecodeWireError(wireResp.Results[k].Err)),
			}
		}
		return nil
	}

	if len(groups) == 1 {
		if err := callGroup(ctx, groups[0]); err != nil {
			return stqueue.AckLeaseBatchResp{Results: results}, err
		}
		return stqueue.AckLeaseBatchResp{Results: results}, nil
	}

	errs := make([]error, len(groups))
	callCtx := withQueueShardLimits(ctx, newQueueShardLimits())
	var wg sync.WaitGroup
	for gi := range groups {
		wg.Add(1)
		go func(gi int) {
			defer wg.Done()
			errs[gi] = callGroup(callCtx, groups[gi])
		}(gi)
	}
	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		return stqueue.AckLeaseBatchResp{Results: results}, err
	}
	return stqueue.AckLeaseBatchResp{Results: results}, nil
}

// QueueRequeue returns a leased item back into the queue on the shard encoded
// in req.LeaseToken >> 44. Moving to a NewPointer on a different shard fails
// with stqueue.ErrInvalidArg.
func (c *Client) QueueRequeue(ctx context.Context, req stqueue.RequeueReq) error {
	var resp QueueRequeueResp
	err := c.callQueueLease(
		ctx,
		req.LeaseToken,
		req.LogicalToken,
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
	var logicalPartID partition.PartitionID
	for i := range req.Items {
		lt := req.Items[i].LogicalToken
		if !hasLogicalLeaseToken(lt) {
			continue
		}
		if !lt.IsValid() {
			return stqueue.ErrInvalidLeaseToken
		}
		if logicalPartID == 0 {
			logicalPartID = lt.PartitionID
		} else if logicalPartID != lt.PartitionID {
			return stqueue.ErrInvalidArg
		}
	}
	var resp QueueUnclaimAndParkResp
	buildPayload := func(dst []byte, hdr ClientHeader) ([]byte, error) {
		return appendQueueUnclaimAndParkReq(dst, QueueUnclaimAndParkReq{
			Header: hdr,
			Req:    req,
		})
	}
	decodeErr := func(b []byte) (error, error) {
		var decErr error
		resp, decErr = DecodeQueueUnclaimAndParkResp(b)
		if decErr != nil {
			return nil, decErr
		}
		return DecodeWireError(resp.Err), nil
	}
	var err error
	if logicalPartID.Valid() {
		if tbl := c.table.Load(); tbl != nil {
			if pidRaw, ok := tbl.QueueSlotPartitions.Route(QueueSlot(req.Pointer.Scope.L4)); ok && partition.PartitionID(pidRaw) != logicalPartID {
				return stqueue.ErrInvalidArg
			}
		}
		err = c.callQueuePartition(ctx, logicalPartID, MsgQueueUnclaimAndPark, buildPayload, false, false, decodeErr)
	} else {
		err = c.callQueueRoute(ctx, req.Pointer.Scope.L4, MsgQueueUnclaimAndPark, buildPayload, false, false, decodeErr)
	}
	if err != nil {
		return err
	}
	return mapQueueClientErr(DecodeWireError(resp.Err))
}

// --- Fan-Out / Scatter-Gather Routing Helpers ---

func (c *Client) queueShardIDs(ctx context.Context) ([]uint32, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tbl := c.table.Load()
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		refreshed, err := c.RefreshTable(ctx)
		if err != nil {
			return nil, err
		}
		tbl = refreshed
	}
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		return nil, ErrShardNotFound
	}
	ids := slices.Clone(tbl.QueueShardIDs)
	slices.Sort(ids)
	return ids, nil
}

// queueTarget is one destination of a fan-out.  partID is zero when the RPC
// covers the whole shard.
type queueTarget struct {
	shardID uint32
	partID  partition.PartitionID
}

// queueTargets returns one target for each queue partition, and one for each
// queue shard that contains no partition.
//
// a shard-wide RPC covers only the partitions that the shard can serve at that
// moment.  a partition that is moving is missing from the answer of both its old
// and its new shard.  an RPC that names the partition gets a retryable error
// until the move is complete.  callers that treat an empty answer as final must
// use these targets.
func (c *Client) queueTargets(ctx context.Context) ([]queueTarget, error) {
	shardIDs, err := c.queueShardIDs(ctx)
	if err != nil {
		return nil, err
	}
	tbl := c.table.Load()
	targets := make([]queueTarget, 0, max(len(shardIDs), len(tbl.Partitions)))
	owners := make(map[uint32]struct{}, len(shardIDs))
	for _, row := range tbl.Partitions {
		if row.Kind == ShardKindQueue {
			targets = append(targets, queueTarget{shardID: row.OwnerGroupID, partID: row.PartitionID})
			owners[row.OwnerGroupID] = struct{}{}
		}
	}
	for _, sid := range shardIDs {
		if _, ok := owners[sid]; !ok {
			targets = append(targets, queueTarget{shardID: sid})
		}
	}
	slices.SortFunc(targets, func(a, b queueTarget) int {
		return cmp.Or(cmp.Compare(a.shardID, b.shardID), cmp.Compare(a.partID, b.partID))
	})
	return targets, nil
}

func (c *Client) callQueueTarget(
	ctx context.Context,
	target queueTarget,
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	idempotent bool,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) error {
	if target.partID != 0 {
		return c.callQueuePartition(ctx, target.partID, msgID, buildPayload, forceBulk, idempotent, decodeErr)
	}
	return c.callQueueShardID(ctx, target.shardID, msgID, buildPayload, forceBulk, idempotent, decodeErr)
}

func (c *Client) callQueueShardID(
	ctx context.Context,
	shardID uint32,
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	idempotent bool,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) error {
	return c.callQueue(
		ctx,
		func(tbl *Table) (ShardRow, bool) {
			if tbl == nil {
				return ShardRow{}, false
			}
			sr, ok := tbl.Shard(shardID)
			if !ok || sr.Kind != ShardKindQueue {
				return ShardRow{}, false
			}
			return sr, true
		},
		msgID,
		buildPayload,
		forceBulk,
		idempotent,
		decodeErr,
	)
}

type queueShardLimitsCtxKey struct{}

// queueShardLimits enforces queueFanoutConcurrency concurrent RPC attempts per
// current target shard. With one shared limit, calls to a hung primary exhaust
// every slot and starve healthy shards; keying by the initial pre-move shard
// leaks slots on the old shard when a partition moves to a hung shard.
// Acquiring per attempt inside routeAndCallWithAttemptTimeout isolates both.
type queueShardLimits struct {
	shards sync.Map // map[uint32]chan struct{}
}

func newQueueShardLimits() *queueShardLimits {
	return &queueShardLimits{}
}

func (l *queueShardLimits) sem(shardID uint32) chan struct{} {
	if v, ok := l.shards.Load(shardID); ok {
		return v.(chan struct{})
	}
	ch := make(chan struct{}, queueFanoutConcurrency)
	actual, _ := l.shards.LoadOrStore(shardID, ch)
	return actual.(chan struct{})
}

func (l *queueShardLimits) acquire(ctx context.Context, shardID uint32) (func(), error) {
	sem := l.sem(shardID)
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func withQueueShardLimits(ctx context.Context, lim *queueShardLimits) context.Context {
	if lim == nil {
		return ctx
	}
	return context.WithValue(ctx, queueShardLimitsCtxKey{}, lim)
}

func queueShardLimitsFromContext(ctx context.Context) *queueShardLimits {
	if ctx == nil {
		return nil
	}
	lim, _ := ctx.Value(queueShardLimitsCtxKey{}).(*queueShardLimits)
	return lim
}

// fanoutQueueShards executes fn across targets with per-shard bounded
// concurrency (queueFanoutConcurrency per current target shard, enforced on
// every RPC attempt). When cancelOnErr is true (reads), the first shard error
// cancels sibling RPCs. When cancelOnErr is false (idempotent writes), all
// targets are attempted so healthy shards converge immediately and any failed
// shard errors are returned via errors.Join for retry convergence.
func fanoutQueueShards[K, T any](
	ctx context.Context,
	targets []K,
	cancelOnErr bool,
	fn func(ctx context.Context, target K) (T, error),
) ([]T, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(targets) == 0 {
		return nil, ErrShardNotFound
	}
	if len(targets) == 1 {
		v, err := fn(ctx, targets[0])
		if err != nil {
			return nil, err
		}
		return []T{v}, nil
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if cancelOnErr {
		runCtx, cancel = context.WithCancel(ctx)
		defer cancel()
	}
	runCtx = withQueueShardLimits(runCtx, newQueueShardLimits())

	results := make([]T, len(targets))
	errs := make([]error, len(targets))
	var wg sync.WaitGroup

	for i, target := range targets {
		wg.Add(1)
		go func(idx int, target K) {
			defer wg.Done()
			if err := runCtx.Err(); err != nil {
				errs[idx] = err
				return
			}
			v, err := fn(runCtx, target)
			if err != nil {
				errs[idx] = err
				if cancel != nil {
					cancel()
				}
				return
			}
			results[idx] = v
		}(i, target)
	}
	wg.Wait()

	var nonNilErrs []error
	for _, err := range errs {
		if err != nil {
			nonNilErrs = append(nonNilErrs, err)
		}
	}
	if len(nonNilErrs) == 1 {
		return nil, nonNilErrs[0]
	}
	if len(nonNilErrs) > 1 {
		return nil, errors.Join(nonNilErrs...)
	}
	return results, nil
}

func hintGroupScope(ptr *stqueue.PointerKey, groupScope [16]byte) ([16]byte, bool) {
	var zero [16]byte
	if ptr != nil && ptr.Scope.L4 != zero {
		return ptr.Scope.L4, true
	}
	if groupScope != zero {
		return groupScope, true
	}
	return zero, false
}

// scatterGatherQueue executes a point lookup/mutation by optional L4 hint
// first; on stqueue.ErrNotFound (or when no hint is provided) it falls back to
// bounded-concurrency scatter-gather across all remaining queue partitions.
//
// scatterGatherQueue executes a lookup or mutation across queue shards with
// error precedence: if no shard finds the item, any transport error,
// ErrMutationOutcomeUnknown, or other non-ErrNotFound error wins over
// stqueue.ErrNotFound from sibling shards.
func scatterGatherQueue[T any](
	ctx context.Context,
	c *Client,
	hintPtr *stqueue.PointerKey,
	hintScope [16]byte,
	hintFn func(ctx context.Context, groupScope [16]byte) (T, uint32, error),
	fn func(ctx context.Context, target queueTarget) (T, error),
) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	targets, err := c.queueTargets(ctx)
	if err != nil {
		return zero, err
	}

	remaining := targets
	if l4, hasHint := hintGroupScope(hintPtr, hintScope); hasHint {
		if hintFn != nil {
			val, triedShard, hErr := hintFn(ctx, l4)
			if hErr == nil {
				return val, nil
			}
			if !errors.Is(hErr, stqueue.ErrNotFound) {
				return zero, hErr
			}
			tried := queueTarget{shardID: triedShard}
			if tbl := c.table.Load(); tbl != nil {
				if part, _, ok := tbl.RouteQueueGroupPartition(l4); ok {
					tried = queueTarget{partID: part.PartitionID}
				}
			}
			remaining = slices.DeleteFunc(targets, func(t queueTarget) bool {
				if tried.partID != 0 {
					return t.partID == tried.partID
				}
				return t.partID == 0 && t.shardID == tried.shardID
			})
		}
	}

	if len(remaining) == 0 {
		return zero, stqueue.ErrNotFound
	}
	if len(remaining) == 1 {
		return fn(ctx, remaining[0])
	}

	sgCtx, sgCancel := context.WithCancel(ctx)
	defer sgCancel()
	sgCtx = withQueueShardLimits(sgCtx, newQueueShardLimits())

	vals := make([]T, len(remaining))
	errs := make([]error, len(remaining))
	found := make([]bool, len(remaining))
	var wg sync.WaitGroup

	for i, target := range remaining {
		wg.Add(1)
		go func(idx int, target queueTarget) {
			defer wg.Done()
			if err := sgCtx.Err(); err != nil {
				errs[idx] = err
				return
			}
			v, callErr := fn(sgCtx, target)
			if callErr != nil {
				errs[idx] = callErr
				return
			}
			vals[idx] = v
			found[idx] = true
			// Short-circuit immediately on any healthy shard hit: cancel
			// sibling shard RPCs so a failing-over or unavailable unrelated
			// shard never stalls or fails the lookup.
			sgCancel()
		}(i, target)
	}
	wg.Wait()

	for i := range remaining {
		if found[i] {
			return vals[i], nil
		}
	}

	var nonNotFound []error
	for _, callErr := range errs {
		if callErr != nil && !errors.Is(callErr, stqueue.ErrNotFound) {
			nonNotFound = append(nonNotFound, callErr)
		}
	}
	if len(nonNotFound) == 1 {
		return zero, nonNotFound[0]
	}
	if len(nonNotFound) > 1 {
		return zero, errors.Join(nonNotFound...)
	}
	return zero, stqueue.ErrNotFound
}

// --- Extended Queue Client RPCs ---

// QueueCommitLease atomically acknowledges req.Ack and enqueues all same-shard
// follow-up items in req.Next on the shard encoded in req.Ack.LeaseToken >> 44.
func (c *Client) QueueCommitLease(ctx context.Context, req stqueue.CommitLeaseReq) ([]stqueue.EnqueueResp, error) {
	var resp QueueCommitLeaseResp
	err := c.callQueueLease(
		ctx,
		req.Ack.LeaseToken,
		req.Ack.LogicalToken,
		MsgQueueCommitLease,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueCommitLeaseReq(dst, QueueCommitLeaseReq{
				Header: hdr,
				Req:    req,
			})
		},
		true,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueCommitLeaseResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return nil, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return nil, mapQueueClientErr(wErr)
	}
	return resp.Results, nil
}

// QueueCancelItem cancels one item. When req.Pointer.Scope.L4 is non-zero, it
// routes to the owning queue shard; otherwise it fans out idempotently to all
// queue shards.
func (c *Client) QueueCancelItem(ctx context.Context, req stqueue.CancelItemReq) error {
	var zeroScope [16]byte
	if req.Pointer.Scope.L4 != zeroScope {
		var resp QueueCancelItemResp
		err := c.callQueueRoute(
			ctx,
			req.Pointer.Scope.L4,
			MsgQueueCancelItem,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueCancelItemReq(dst, QueueCancelItemReq{
					Header: hdr,
					Req:    req,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueCancelItemResp(b)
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

	targets, err := c.queueTargets(ctx)
	if err != nil {
		return err
	}
	_, err = fanoutQueueShards(ctx, targets, false, func(sctx context.Context, target queueTarget) (struct{}, error) {
		var resp QueueCancelItemResp
		callErr := c.callQueueTarget(
			sctx,
			target,
			MsgQueueCancelItem,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueCancelItemReq(dst, QueueCancelItemReq{
					Header: hdr,
					Req:    req,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueCancelItemResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return struct{}{}, callErr
		}
		return struct{}{}, mapQueueClientErr(DecodeWireError(resp.Err))
	})
	return err
}

// QueueCancelPointer cancels ptr on the queue shard owning ptr.Scope.L4.
func (c *Client) QueueCancelPointer(ctx context.Context, ptr stqueue.PointerKey) error {
	var resp QueueCancelPointerResp
	err := c.callQueueRoute(
		ctx,
		ptr.Scope.L4,
		MsgQueueCancelPointer,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueCancelPointerReq(dst, QueueCancelPointerReq{
				Header:  hdr,
				Pointer: ptr,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueCancelPointerResp(b)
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

// QueueCancelGroup cancels all items belonging to req.GroupID.
//
// When req.GroupScope and/or req.ExtraGroupScopes provide one or more non-zero
// authoritative L4 scopes, each scope is resolved via the routing table, target
// partitions are deduplicated, and MsgQueueCancelGroup is sent once for each
// distinct partition (O(1) RPCs). When all provided scopes are zero (or omitted),
// it fans out across all queue partitions.
func (c *Client) QueueCancelGroup(ctx context.Context, req stqueue.CancelGroupReq) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	scopes := collectNonZeroCancelScopes(req)
	if len(scopes) == 1 {
		_, _, err := c.callQueueCancelGroupRoute(ctx, req.GroupID, scopes[0])
		return err
	}
	if len(scopes) > 1 {
		return c.queueCancelGroupMultiScope(ctx, req.GroupID, scopes)
	}

	targets, err := c.queueTargets(ctx)
	if err != nil {
		return err
	}
	wireReq := stqueue.CancelGroupReq{GroupID: req.GroupID}
	_, err = fanoutQueueShards(ctx, targets, false, func(sctx context.Context, target queueTarget) (struct{}, error) {
		var resp QueueCancelGroupResp
		callErr := c.callQueueTarget(
			sctx,
			target,
			MsgQueueCancelGroup,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueCancelGroupReq(dst, QueueCancelGroupReq{
					Header: hdr,
					Req:    wireReq,
				})
			},
			false,
			false,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueCancelGroupResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return struct{}{}, callErr
		}
		return struct{}{}, mapQueueClientErr(DecodeWireError(resp.Err))
	})
	return err
}

type cancelGroupTarget struct {
	shardID uint32
	// partID is zero when the table has no partition for the scope.
	partID partition.PartitionID
	scope  [16]byte
}

// key identifies the state that one MsgQueueCancelGroup RPC covers.  a shard
// can contain more than one partition, and a scoped RPC cancels only the
// partition of its scope.  a partition keeps its ID when it moves, so the shard
// is not part of the key.
func (t cancelGroupTarget) key() cancelGroupTarget {
	if t.partID != 0 {
		return cancelGroupTarget{partID: t.partID}
	}
	return cancelGroupTarget{shardID: t.shardID}
}

// queueCancelGroupMultiScope resolves all provided non-zero scopes to unique
// queue partitions (or shard IDs for a table without partitions) and issues
// O(1) MsgQueueCancelGroup RPCs.
//
// Invariant: QueueShardIDs / QueueSlots are fixed at cluster init (matching
// callQueueLease), so deduplication is stable across primary failovers.
// As a defensive safeguard against any future dynamic resharding, if any shard
// RPC observes a WrongShardError we re-resolve all original scopes against a
// refreshed routing table and issue CancelGroup to any newly mapped shards so
// no deduplicated scope is ever dropped.
func (c *Client) queueCancelGroupMultiScope(ctx context.Context, groupID [16]byte, scopes [][16]byte) error {
	canceled := make(map[cancelGroupTarget]struct{}, len(scopes))
	markCanceled := func(t cancelGroupTarget, handledShardID uint32) {
		if handledShardID != 0 {
			t.shardID = handledShardID
		}
		canceled[t.key()] = struct{}{}
	}

	for reroute := 0; reroute <= c.maxRetries; reroute++ {
		targets, err := c.resolveCancelGroupTargets(ctx, scopes, reroute > 0)
		if err != nil {
			return err
		}

		pending := make([]cancelGroupTarget, 0, len(targets))
		for _, t := range targets {
			if _, done := canceled[t.key()]; !done {
				pending = append(pending, t)
			}
		}
		if len(pending) == 0 {
			return nil
		}

		if len(pending) == 1 {
			handledShardID, sawWrongShard, callErr := c.callQueueCancelGroupRoute(ctx, groupID, pending[0].scope)
			if callErr != nil {
				if isWrongShardErr(callErr) && reroute < c.maxRetries {
					continue
				}
				return callErr
			}
			if sawWrongShard {
				// Record the exact target that handled pending[0].scope after
				// table refresh, then re-resolve all original scopes so any
				// previously colliding sibling scope is never missed.
				markCanceled(pending[0], handledShardID)
				if reroute < c.maxRetries {
					continue
				}
				return ErrWrongShard
			}
			return nil
		}

		var (
			sawWrongShard atomic.Bool
			doneMu        sync.Mutex
		)
		_, err = fanoutQueueShards(ctx, pending, false, func(sctx context.Context, target cancelGroupTarget) (struct{}, error) {
			handledShardID, ws, callErr := c.callQueueCancelGroupRoute(sctx, groupID, target.scope)
			if ws {
				sawWrongShard.Store(true)
			}
			if callErr == nil {
				doneMu.Lock()
				markCanceled(target, handledShardID)
				doneMu.Unlock()
			}
			return struct{}{}, callErr
		})
		if err != nil {
			if (sawWrongShard.Load() || isWrongShardErr(err)) && reroute < c.maxRetries {
				continue
			}
			return err
		}
		if sawWrongShard.Load() {
			if reroute < c.maxRetries {
				continue
			}
			return ErrWrongShard
		}
		return nil
	}
	return ErrWrongShard
}

// resolveCancelGroupTargets resolves scopes to deduplicated targets,
// retrying transient RefreshTable blips with exponential backoff up to
// c.maxRetries and refreshing stale cached tables when a scope route is missing.
func (c *Client) resolveCancelGroupTargets(ctx context.Context, scopes [][16]byte, forceRefresh bool) ([]cancelGroupTarget, error) {
	backoff := c.retryBackoff
	var lastErr error

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		tbl := c.table.Load()
		if forceRefresh || tbl == nil || len(tbl.QueueShardIDs) == 0 {
			var (
				refreshed *Table
				err       error
			)
			if forceRefresh && tbl != nil {
				refreshed, err = c.refreshAfter(ctx, tbl.Version)
			} else {
				refreshed, err = c.RefreshTable(ctx)
			}
			if err != nil {
				lastErr = err
				if attempt < c.maxRetries {
					recordClientRetry(ctx, MsgQueueCancelGroup, "transport")
					if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
						return nil, sleepErr
					}
					backoff = min(backoff*2, maxClientRetryBackoff)
				}
				continue
			}
			tbl = refreshed
			forceRefresh = false
		}
		if tbl == nil || len(tbl.QueueShardIDs) == 0 {
			lastErr = ErrShardNotFound
			forceRefresh = true
			if attempt < c.maxRetries {
				if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
					return nil, sleepErr
				}
				backoff = min(backoff*2, maxClientRetryBackoff)
			}
			continue
		}

		targets, ok := dedupeCancelGroupTargets(tbl, scopes)
		if ok {
			return targets, nil
		}

		// Stale cached table or missing queue slot: refresh past tbl.Version
		// once before failing with ErrShardNotFound.
		refreshed, err := c.refreshAfter(ctx, tbl.Version)
		if err != nil {
			lastErr = err
			if attempt < c.maxRetries {
				recordClientRetry(ctx, MsgQueueCancelGroup, "transport")
				if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
					return nil, sleepErr
				}
				backoff = min(backoff*2, maxClientRetryBackoff)
			}
			continue
		}
		if refreshed != nil {
			if targets, ok := dedupeCancelGroupTargets(refreshed, scopes); ok {
				return targets, nil
			}
		}
		return nil, ErrShardNotFound
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrShardNotFound
}

func dedupeCancelGroupTargets(tbl *Table, scopes [][16]byte) ([]cancelGroupTarget, bool) {
	if tbl == nil || len(tbl.QueueShardIDs) == 0 {
		return nil, false
	}
	targets := make([]cancelGroupTarget, 0, len(scopes))
	for _, sc := range scopes {
		part, sr, ok := tbl.RouteQueueGroupPartition(sc)
		if !ok {
			// use the zero partition ID of the failed lookup.
			sr, ok = tbl.RouteQueueGroup(sc)
		}
		if !ok {
			return nil, false
		}
		target := cancelGroupTarget{shardID: sr.ShardID, partID: part.PartitionID, scope: sc}
		dup := false
		for _, t := range targets {
			if t.key() == target.key() {
				dup = true
				break
			}
		}
		if !dup {
			targets = append(targets, target)
		}
	}
	return targets, true
}

func isWrongShardErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrWrongShard) {
		return true
	}
	var wse *WrongShardError
	return errors.As(err, &wse)
}

func collectNonZeroCancelScopes(req stqueue.CancelGroupReq) [][16]byte {
	var zeroScope [16]byte
	if req.GroupScope == zeroScope && len(req.ExtraGroupScopes) == 0 {
		return nil
	}
	scopes := make([][16]byte, 0, 1+len(req.ExtraGroupScopes))
	appendUnique := func(sc [16]byte) {
		if sc == zeroScope {
			return
		}
		for _, existing := range scopes {
			if existing == sc {
				return
			}
		}
		scopes = append(scopes, sc)
	}
	appendUnique(req.GroupScope)
	for _, sc := range req.ExtraGroupScopes {
		appendUnique(sc)
	}
	return scopes
}

func (c *Client) callQueueCancelGroupRoute(ctx context.Context, groupID, groupScope [16]byte) (handledShardID uint32, sawWrongShard bool, err error) {
	var resp QueueCancelGroupResp
	wireReq := stqueue.CancelGroupReq{
		GroupID:    groupID,
		GroupScope: groupScope,
	}
	err = c.callQueueRoute(
		ctx,
		groupScope,
		MsgQueueCancelGroup,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			handledShardID = hdr.ShardID
			return appendQueueCancelGroupReq(dst, QueueCancelGroupReq{
				Header: hdr,
				Req:    wireReq,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueCancelGroupResp(b)
			if decErr != nil {
				return nil, decErr
			}
			wErr := DecodeWireError(resp.Err)
			if isWrongShardErr(wErr) || errors.Is(wErr, ErrPartitionMoved) {
				sawWrongShard = true
			}
			return wErr, nil
		},
	)
	if err != nil {
		return handledShardID, sawWrongShard, err
	}
	return handledShardID, sawWrongShard, mapQueueClientErr(DecodeWireError(resp.Err))
}

// QueueBulkCancel installs a BulkCancelRule for [req.StartMS, req.EndMS]. When
// req.GroupScope is non-zero, it routes to that L4 shard; when zero, it fans
// out to all queue shards.
func (c *Client) QueueBulkCancel(ctx context.Context, req stqueue.BulkCancelReq) error {
	if req.EndMS < req.StartMS {
		return stqueue.ErrInvalidArg
	}
	var zeroScope [16]byte
	if req.GroupScope != zeroScope {
		var resp QueueBulkCancelResp
		err := c.callQueueRoute(
			ctx,
			req.GroupScope,
			MsgQueueBulkCancel,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueBulkCancelReq(dst, QueueBulkCancelReq{
					Header: hdr,
					Req:    req,
				})
			},
			false,
			false,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueBulkCancelResp(b)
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

	targets, err := c.queueTargets(ctx)
	if err != nil {
		return err
	}
	_, err = fanoutQueueShards(ctx, targets, false, func(sctx context.Context, target queueTarget) (struct{}, error) {
		var resp QueueBulkCancelResp
		callErr := c.callQueueTarget(
			sctx,
			target,
			MsgQueueBulkCancel,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueBulkCancelReq(dst, QueueBulkCancelReq{
					Header: hdr,
					Req:    req,
				})
			},
			false,
			false,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueBulkCancelResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return struct{}{}, callErr
		}
		return struct{}{}, mapQueueClientErr(DecodeWireError(resp.Err))
	})
	return err
}

// QueueParkBucket parks req.Pointer on the queue shard owning req.Pointer.Scope.L4.
func (c *Client) QueueParkBucket(ctx context.Context, req stqueue.ParkBucketReq) error {
	var resp QueueParkBucketResp
	err := c.callQueueRoute(
		ctx,
		req.Pointer.Scope.L4,
		MsgQueueParkBucket,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueParkBucketReq(dst, QueueParkBucketReq{
				Header: hdr,
				Req:    req,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueParkBucketResp(b)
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

// QueueWakeGroup unparks req.Pointer or all parked pointers under req.GroupScope
// on the single queue shard owning that L4 group scope.
func (c *Client) QueueWakeGroup(ctx context.Context, req stqueue.WakeGroupReq) error {
	var zeroScope [16]byte
	if req.Pointer == nil && req.GroupScope == zeroScope {
		return stqueue.ErrInvalidArg
	}
	var resp QueueWakeGroupResp
	err := c.callQueueRoute(
		ctx,
		wakeGroupScope(req),
		MsgQueueWakeGroup,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueWakeGroupReq(dst, QueueWakeGroupReq{
				Header: hdr,
				Req:    req,
			})
		},
		false,
		true,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueWakeGroupResp(b)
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

// QueueScavenge runs one Scavenge pass across every queue shard and sums the
// resulting counts.
func (c *Client) QueueScavenge(ctx context.Context, req stqueue.ScavengeReq) (stqueue.ScavengeResp, error) {
	shardIDs, err := c.queueShardIDs(ctx)
	if err != nil {
		return stqueue.ScavengeResp{}, err
	}
	perShard, err := fanoutQueueShards(ctx, shardIDs, false, func(sctx context.Context, shardID uint32) (stqueue.ScavengeResp, error) {
		var resp QueueScavengeResp
		callErr := c.callQueueShardID(
			sctx,
			shardID,
			MsgQueueScavenge,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueScavengeReq(dst, QueueScavengeReq{
					Header: hdr,
					Req:    req,
				})
			},
			false,
			false,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueScavengeResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return stqueue.ScavengeResp{}, callErr
		}
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return stqueue.ScavengeResp{}, mapQueueClientErr(wErr)
		}
		return resp.Resp, nil
	})
	if err != nil {
		return stqueue.ScavengeResp{}, err
	}
	var merged stqueue.ScavengeResp
	for _, r := range perShard {
		merged.Requeued += r.Requeued
		merged.ProvisionalRequeued += r.ProvisionalRequeued
		merged.ConfirmedRequeued += r.ConfirmedRequeued
		merged.DroppedCanceled += r.DroppedCanceled
		merged.ScavengeDropped += r.ScavengeDropped
	}
	return merged, nil
}

// QueueItemsByGroup returns tracked live items for req.GroupID, transparently
// auto-paginating per shard when a shard response hits MaxQueueBulkResponseBytes.
// When req.GroupScope is non-zero (authoritative L4 hint), it routes to 1 shard;
// when zero, it fans out across all queue shards and concatenates items.
func (c *Client) QueueItemsByGroup(ctx context.Context, req stqueue.ItemsByGroupReq) (stqueue.ItemsByGroupResp, error) {
	fetchPages := func(
		callPage func(ctx context.Context, wireReq QueueItemsByGroupReq, resp *QueueItemsByGroupResp) error,
	) (stqueue.ItemsByGroupResp, error) {
		var (
			merged         = stqueue.ItemsByGroupResp{GroupID: req.GroupID}
			hasAfterCursor bool
			afterKey       stqueue.ItemKey
		)
		for {
			var resp QueueItemsByGroupResp
			if err := callPage(ctx, QueueItemsByGroupReq{
				Req:             req,
				HasAfterCursor:  hasAfterCursor,
				AfterItemIDHash: afterKey,
			}, &resp); err != nil {
				return stqueue.ItemsByGroupResp{}, err
			}
			if wErr := DecodeWireError(resp.Err); wErr != nil {
				return stqueue.ItemsByGroupResp{}, mapQueueClientErr(wErr)
			}
			if resp.GroupID != ([16]byte{}) {
				merged.GroupID = resp.GroupID
			}
			merged.Items = append(merged.Items, resp.Items...)
			if !resp.Truncated || len(resp.Items) == 0 {
				return merged, nil
			}
			lastKey := resp.Items[len(resp.Items)-1].ItemIDHash
			if hasAfterCursor && bytes.Compare(lastKey[:], afterKey[:]) <= 0 {
				merged.Truncated = true
				return merged, nil
			}
			hasAfterCursor = true
			afterKey = lastKey
		}
	}

	var zeroScope [16]byte
	if req.GroupScope != zeroScope {
		return fetchPages(func(pctx context.Context, wireReq QueueItemsByGroupReq, resp *QueueItemsByGroupResp) error {
			return c.callQueueRoute(
				pctx,
				req.GroupScope,
				MsgQueueItemsByGroup,
				func(dst []byte, hdr ClientHeader) ([]byte, error) {
					wireReq.Header = hdr
					return appendQueueItemsByGroupReq(dst, wireReq)
				},
				true,
				true,
				func(b []byte) (error, error) {
					var decErr error
					*resp, decErr = DecodeQueueItemsByGroupResp(b)
					if decErr != nil {
						return nil, decErr
					}
					return DecodeWireError(resp.Err), nil
				},
			)
		})
	}

	targets, err := c.queueTargets(ctx)
	if err != nil {
		return stqueue.ItemsByGroupResp{}, err
	}
	perShard, err := fanoutQueueShards(ctx, targets, true, func(sctx context.Context, target queueTarget) (stqueue.ItemsByGroupResp, error) {
		return fetchPages(func(_ context.Context, wireReq QueueItemsByGroupReq, resp *QueueItemsByGroupResp) error {
			return c.callQueueTarget(
				sctx,
				target,
				MsgQueueItemsByGroup,
				func(dst []byte, hdr ClientHeader) ([]byte, error) {
					wireReq.Header = hdr
					return appendQueueItemsByGroupReq(dst, wireReq)
				},
				true,
				true,
				func(b []byte) (error, error) {
					var decErr error
					*resp, decErr = DecodeQueueItemsByGroupResp(b)
					if decErr != nil {
						return nil, decErr
					}
					return DecodeWireError(resp.Err), nil
				},
			)
		})
	})
	if err != nil {
		return stqueue.ItemsByGroupResp{}, err
	}
	merged := stqueue.ItemsByGroupResp{GroupID: req.GroupID}
	type itemRef struct {
		id  stqueue.ItemKey
		ptr stqueue.PointerKey
	}
	seen := make(map[itemRef]struct{})
	for _, r := range perShard {
		// the legacy engine answers for the whole shard, so two partitions on
		// one shard return the same items.
		for _, it := range r.Items {
			ref := itemRef{id: it.ItemIDHash, ptr: it.Pointer}
			if _, dup := seen[ref]; !dup {
				seen[ref] = struct{}{}
				merged.Items = append(merged.Items, it)
			}
		}
		if r.Truncated {
			merged.Truncated = true
		}
	}
	return merged, nil
}

// QueueStats fans out across every queue shard and sums count/byte fields ONLY,
// leaving per-shard LSNs and AdaptiveKHot zero.
func (c *Client) QueueStats(ctx context.Context) (stqueue.QueueStats, error) {
	shardIDs, err := c.queueShardIDs(ctx)
	if err != nil {
		return stqueue.QueueStats{}, err
	}
	perShard, err := fanoutQueueShards(ctx, shardIDs, true, func(sctx context.Context, shardID uint32) (stqueue.QueueStats, error) {
		var resp QueueStatsResp
		callErr := c.callQueueShardID(
			sctx,
			shardID,
			MsgQueueStats,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueStatsReq(dst, QueueStatsReq{Header: hdr})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueStatsResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return stqueue.QueueStats{}, callErr
		}
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return stqueue.QueueStats{}, mapQueueClientErr(wErr)
		}
		return resp.Stats, nil
	})
	if err != nil {
		return stqueue.QueueStats{}, err
	}
	var merged stqueue.QueueStats
	for _, s := range perShard {
		merged.BacklogSize += s.BacklogSize
		merged.InProgCount += s.InProgCount
		merged.ReadyPointerCount += s.ReadyPointerCount
		merged.ParkedPointerCount += s.ParkedPointerCount
		merged.HotItemCount += s.HotItemCount
		merged.L0ItemCount += s.L0ItemCount
		merged.ColdItemCount += s.ColdItemCount
		merged.PendingFinalizeCount += s.PendingFinalizeCount
		merged.AllocatedHotChunks += s.AllocatedHotChunks
		merged.AllocatedHotBytes += s.AllocatedHotBytes
		merged.OverlayBytes += s.OverlayBytes
		merged.CanceledGroups += s.CanceledGroups
		merged.CanceledItems += s.CanceledItems
		merged.CanceledPointers += s.CanceledPointers
		merged.BulkCancelRules += s.BulkCancelRules
		merged.ScavengeDropped += s.ScavengeDropped
	}
	return merged, nil
}

// QueueGroupSketches fetches DRAM observability sketches for groupScope (L4)
// from its single owning queue shard.
func (c *Client) QueueGroupSketches(ctx context.Context, groupScope [16]byte) (stqueue.GroupSketchesSnapshot, bool, error) {
	var resp QueueGroupSketchesResp
	err := c.callQueueRoute(
		ctx,
		groupScope,
		MsgQueueGroupSketches,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueGroupSketchesReq(dst, QueueGroupSketchesReq{
				Header:     hdr,
				GroupScope: groupScope,
			})
		},
		false,
		true,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueGroupSketchesResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return stqueue.GroupSketchesSnapshot{}, false, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return stqueue.GroupSketchesSnapshot{}, false, mapQueueClientErr(wErr)
	}
	return resp.Snapshot, resp.Found, nil
}

// QueueTelemetrySnapshot fans out across all queue shards and merges snapshots
// via stqueue.MergeTopKSnapshots.
func (c *Client) QueueTelemetrySnapshot(ctx context.Context, nowMS int64, opts stqueue.TopKOptions) (stqueue.TopKSnapshot, error) {
	shardIDs, err := c.queueShardIDs(ctx)
	if err != nil {
		return stqueue.TopKSnapshot{}, err
	}
	perShard, err := fanoutQueueShards(ctx, shardIDs, true, func(sctx context.Context, shardID uint32) (stqueue.TopKSnapshot, error) {
		var resp QueueTelemetrySnapshotResp
		callErr := c.callQueueShardID(
			sctx,
			shardID,
			MsgQueueTelemetrySnapshot,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueTelemetrySnapshotReq(dst, QueueTelemetrySnapshotReq{
					Header: hdr,
					NowMS:  nowMS,
					Opts:   opts,
				})
			},
			true,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = decodeQueueTelemetrySnapshotResp(b, opts.IncludeLatency)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return stqueue.TopKSnapshot{}, callErr
		}
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return stqueue.TopKSnapshot{}, mapQueueClientErr(wErr)
		}
		return resp.Snapshot, nil
	})
	if err != nil {
		return stqueue.TopKSnapshot{}, err
	}
	return queueengine.MergeTopKSnapshots(perShard...), nil
}

// QueueClientDeathStats fans out across all queue shards and merges snapshots
// via stqueue.MergeClientDeathSnapshots.
func (c *Client) QueueClientDeathStats(ctx context.Context) (stqueue.ClientDeathSnapshot, error) {
	shardIDs, err := c.queueShardIDs(ctx)
	if err != nil {
		return stqueue.ClientDeathSnapshot{}, err
	}
	perShard, err := fanoutQueueShards(ctx, shardIDs, true, func(sctx context.Context, shardID uint32) (stqueue.ClientDeathSnapshot, error) {
		var resp QueueClientDeathStatsResp
		callErr := c.callQueueShardID(
			sctx,
			shardID,
			MsgQueueClientDeathStats,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueClientDeathStatsReq(dst, QueueClientDeathStatsReq{Header: hdr})
			},
			true,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueClientDeathStatsResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return stqueue.ClientDeathSnapshot{}, callErr
		}
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return stqueue.ClientDeathSnapshot{}, mapQueueClientErr(wErr)
		}
		return resp.Snapshot, nil
	})
	if err != nil {
		return stqueue.ClientDeathSnapshot{}, err
	}
	return queueengine.MergeClientDeathSnapshots(perShard...), nil
}

// QueueInspectBucket inspects ptr on the queue shard owning ptr.Scope.L4.
func (c *Client) QueueInspectBucket(ctx context.Context, ptr stqueue.PointerKey) (stqueue.BucketInspection, bool, error) {
	var resp QueueInspectBucketResp
	err := c.callQueueRoute(
		ctx,
		ptr.Scope.L4,
		MsgQueueInspectBucket,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueInspectBucketReq(dst, QueueInspectBucketReq{
				Header:  hdr,
				Pointer: ptr,
			})
		},
		true,
		true,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueInspectBucketResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return stqueue.BucketInspection{}, false, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return stqueue.BucketInspection{}, false, mapQueueClientErr(wErr)
	}
	return resp.Inspection, resp.Found, nil
}

// QueueInspectItem inspects one item by ItemIDHash, trying the optional
// Pointer/GroupScope hint shard first and falling back to scatter-gather on
// stqueue.ErrNotFound.
func (c *Client) QueueInspectItem(ctx context.Context, req stqueue.InspectItemReq) (stqueue.ItemInspection, error) {
	return scatterGatherQueue(ctx, c, req.Pointer, req.GroupScope,
		func(hctx context.Context, l4 [16]byte) (stqueue.ItemInspection, uint32, error) {
			var (
				resp       QueueInspectItemResp
				triedShard uint32
			)
			callErr := c.callQueueRoute(
				hctx,
				l4,
				MsgQueueInspectItem,
				func(dst []byte, hdr ClientHeader) ([]byte, error) {
					triedShard = hdr.ShardID
					return appendQueueInspectItemReq(dst, QueueInspectItemReq{
						Header: hdr,
						Req:    req,
					})
				},
				true,
				true,
				func(b []byte) (error, error) {
					var decErr error
					resp, decErr = DecodeQueueInspectItemResp(b)
					if decErr != nil {
						return nil, decErr
					}
					return DecodeWireError(resp.Err), nil
				},
			)
			if callErr != nil {
				return stqueue.ItemInspection{}, triedShard, callErr
			}
			if wErr := DecodeWireError(resp.Err); wErr != nil {
				return stqueue.ItemInspection{}, triedShard, mapQueueClientErr(wErr)
			}
			return resp.Inspection, triedShard, nil
		},
		func(sctx context.Context, target queueTarget) (stqueue.ItemInspection, error) {
			var resp QueueInspectItemResp
			callErr := c.callQueueTarget(
				sctx,
				target,
				MsgQueueInspectItem,
				func(dst []byte, hdr ClientHeader) ([]byte, error) {
					return appendQueueInspectItemReq(dst, QueueInspectItemReq{
						Header: hdr,
						Req:    req,
					})
				},
				true,
				true,
				func(b []byte) (error, error) {
					var decErr error
					resp, decErr = DecodeQueueInspectItemResp(b)
					if decErr != nil {
						return nil, decErr
					}
					return DecodeWireError(resp.Err), nil
				},
			)
			if callErr != nil {
				return stqueue.ItemInspection{}, callErr
			}
			if wErr := DecodeWireError(resp.Err); wErr != nil {
				return stqueue.ItemInspection{}, mapQueueClientErr(wErr)
			}
			return resp.Inspection, nil
		})
}

// QueueSetScopePriority sets or clears dispatch priority. Pointer and L4 forms
// route to 1 shard; L1..L3 forms fan out idempotently across all shards.
func (c *Client) QueueSetScopePriority(ctx context.Context, req stqueue.SetScopePriorityReq) error {
	var zeroScope [16]byte
	if req.Level < stqueue.ScopeLevelL1 || req.Level > stqueue.ScopeLevelPointer ||
		(req.Level != stqueue.ScopeLevelPointer && req.ScopeID == zeroScope) {
		return stqueue.ErrInvalidArg
	}
	if req.Version == 0 {
		req.Version = c.nextControlVersion()
	}
	if req.Level == stqueue.ScopeLevelPointer || req.Level == stqueue.ScopeLevelL4 {
		l4 := req.ScopeID
		if req.Level == stqueue.ScopeLevelPointer {
			l4 = req.Pointer.Scope.L4
		}
		var resp QueueSetScopePriorityResp
		err := c.callQueueRoute(
			ctx,
			l4,
			MsgQueueSetScopePriority,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueSetScopePriorityReq(dst, QueueSetScopePriorityReq{
					Header: hdr,
					Req:    req,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueSetScopePriorityResp(b)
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

	targets, err := c.queueTargets(ctx)
	if err != nil {
		return err
	}
	_, err = fanoutQueueShards(ctx, targets, false, func(sctx context.Context, target queueTarget) (struct{}, error) {
		var resp QueueSetScopePriorityResp
		callErr := c.callQueueTarget(
			sctx,
			target,
			MsgQueueSetScopePriority,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueSetScopePriorityReq(dst, QueueSetScopePriorityReq{
					Header: hdr,
					Req:    req,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueSetScopePriorityResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return struct{}{}, callErr
		}
		return struct{}{}, mapQueueClientErr(DecodeWireError(resp.Err))
	})
	return err
}

// QueuePauseScope pauses readiness dispatch for (req.Level, req.ScopeID).
// ScopeLevelL4 routes to 1 shard; L1..L3 fan out idempotently across all shards.
func (c *Client) QueuePauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	var zeroScope [16]byte
	if req.Level < stqueue.ScopeLevelL1 || req.Level > stqueue.ScopeLevelL4 || req.ScopeID == zeroScope {
		return stqueue.ErrInvalidArg
	}
	if req.Version == 0 {
		req.Version = c.nextControlVersion()
	}
	if req.Level == stqueue.ScopeLevelL4 {
		var resp QueuePauseScopeResp
		err := c.callQueueRoute(
			ctx,
			req.ScopeID,
			MsgQueuePauseScope,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueuePauseScopeReq(dst, QueuePauseScopeReq{
					Header: hdr,
					Req:    req,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueuePauseScopeResp(b)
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

	targets, err := c.queueTargets(ctx)
	if err != nil {
		return err
	}
	_, err = fanoutQueueShards(ctx, targets, false, func(sctx context.Context, target queueTarget) (struct{}, error) {
		var resp QueuePauseScopeResp
		callErr := c.callQueueTarget(
			sctx,
			target,
			MsgQueuePauseScope,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueuePauseScopeReq(dst, QueuePauseScopeReq{
					Header: hdr,
					Req:    req,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueuePauseScopeResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return struct{}{}, callErr
		}
		return struct{}{}, mapQueueClientErr(DecodeWireError(resp.Err))
	})
	return err
}

// QueueUnpauseScope unpauses readiness dispatch for (req.Level, req.ScopeID).
// ScopeLevelL4 routes to 1 shard; L1..L3 fan out idempotently across all shards.
func (c *Client) QueueUnpauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	var zeroScope [16]byte
	if req.Level < stqueue.ScopeLevelL1 || req.Level > stqueue.ScopeLevelL4 || req.ScopeID == zeroScope {
		return stqueue.ErrInvalidArg
	}
	if req.Version == 0 {
		req.Version = c.nextControlVersion()
	}
	if req.Level == stqueue.ScopeLevelL4 {
		var resp QueueUnpauseScopeResp
		err := c.callQueueRoute(
			ctx,
			req.ScopeID,
			MsgQueueUnpauseScope,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueUnpauseScopeReq(dst, QueueUnpauseScopeReq{
					Header: hdr,
					Req:    req,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueUnpauseScopeResp(b)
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

	targets, err := c.queueTargets(ctx)
	if err != nil {
		return err
	}
	_, err = fanoutQueueShards(ctx, targets, false, func(sctx context.Context, target queueTarget) (struct{}, error) {
		var resp QueueUnpauseScopeResp
		callErr := c.callQueueTarget(
			sctx,
			target,
			MsgQueueUnpauseScope,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueUnpauseScopeReq(dst, QueueUnpauseScopeReq{
					Header: hdr,
					Req:    req,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueUnpauseScopeResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return struct{}{}, callErr
		}
		return struct{}{}, mapQueueClientErr(DecodeWireError(resp.Err))
	})
	return err
}

// QueueIsScopePaused reports whether (level, scopeID) is paused. ScopeLevelL4
// queries 1 shard; L1..L3 fan out across all shards and return true if ANY
// shard reports paused.
func (c *Client) QueueIsScopePaused(ctx context.Context, level uint8, scopeID [16]byte) (bool, error) {
	var zeroScope [16]byte
	if level < stqueue.ScopeLevelL1 || level > stqueue.ScopeLevelL4 || scopeID == zeroScope {
		return false, nil
	}
	if level == stqueue.ScopeLevelL4 {
		var resp QueueIsScopePausedResp
		err := c.callQueueRoute(
			ctx,
			scopeID,
			MsgQueueIsScopePaused,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueIsScopePausedReq(dst, QueueIsScopePausedReq{
					Header:  hdr,
					Level:   level,
					ScopeID: scopeID,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueIsScopePausedResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if err != nil {
			return false, err
		}
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return false, mapQueueClientErr(wErr)
		}
		return resp.Paused, nil
	}

	targets, err := c.queueTargets(ctx)
	if err != nil {
		return false, err
	}
	perShard, err := fanoutQueueShards(ctx, targets, true, func(sctx context.Context, target queueTarget) (bool, error) {
		var resp QueueIsScopePausedResp
		callErr := c.callQueueTarget(
			sctx,
			target,
			MsgQueueIsScopePaused,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueIsScopePausedReq(dst, QueueIsScopePausedReq{
					Header:  hdr,
					Level:   level,
					ScopeID: scopeID,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueIsScopePausedResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return false, callErr
		}
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return false, mapQueueClientErr(wErr)
		}
		return resp.Paused, nil
	})
	if err != nil {
		return false, err
	}
	for _, paused := range perShard {
		if paused {
			return true, nil
		}
	}
	return false, nil
}

// QueueGetItem fetches one live item by ItemIDHash, trying the optional
// Pointer/GroupScope hint shard first and falling back to scatter-gather on
// stqueue.ErrNotFound.
func (c *Client) QueueGetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
	return scatterGatherQueue(ctx, c, req.Pointer, req.GroupScope,
		func(hctx context.Context, l4 [16]byte) (stqueue.StoredItem, uint32, error) {
			var (
				resp       QueueGetItemResp
				triedShard uint32
			)
			callErr := c.callQueueRoute(
				hctx,
				l4,
				MsgQueueGetItem,
				func(dst []byte, hdr ClientHeader) ([]byte, error) {
					triedShard = hdr.ShardID
					return appendQueueGetItemReq(dst, QueueGetItemReq{
						Header: hdr,
						Req:    req,
					})
				},
				true,
				true,
				func(b []byte) (error, error) {
					var decErr error
					resp, decErr = DecodeQueueGetItemResp(b)
					if decErr != nil {
						return nil, decErr
					}
					return DecodeWireError(resp.Err), nil
				},
			)
			if callErr != nil {
				return stqueue.StoredItem{}, triedShard, callErr
			}
			if wErr := DecodeWireError(resp.Err); wErr != nil {
				return stqueue.StoredItem{}, triedShard, mapQueueClientErr(wErr)
			}
			return resp.Item, triedShard, nil
		},
		func(sctx context.Context, target queueTarget) (stqueue.StoredItem, error) {
			var resp QueueGetItemResp
			callErr := c.callQueueTarget(
				sctx,
				target,
				MsgQueueGetItem,
				func(dst []byte, hdr ClientHeader) ([]byte, error) {
					return appendQueueGetItemReq(dst, QueueGetItemReq{
						Header: hdr,
						Req:    req,
					})
				},
				true,
				true,
				func(b []byte) (error, error) {
					var decErr error
					resp, decErr = DecodeQueueGetItemResp(b)
					if decErr != nil {
						return nil, decErr
					}
					return DecodeWireError(resp.Err), nil
				},
			)
			if callErr != nil {
				return stqueue.StoredItem{}, callErr
			}
			if wErr := DecodeWireError(resp.Err); wErr != nil {
				return stqueue.StoredItem{}, mapQueueClientErr(wErr)
			}
			return resp.Item, nil
		})
}

// QueuePeekPointer non-destructively reads a bounded sorted slice of items for
// req.Pointer from its single owning queue shard, returning Truncated when the
// response hit the < 32 MiB wire ceiling.
func (c *Client) QueuePeekPointer(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error) {
	var resp QueuePeekPointerResp
	err := c.callQueueRoute(
		ctx,
		req.Pointer.Scope.L4,
		MsgQueuePeekPointer,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueuePeekPointerReq(dst, QueuePeekPointerReq{
				Header: hdr,
				Req:    req,
			})
		},
		true,
		true,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueuePeekPointerResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return stqueue.PeekPointerResp{}, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return stqueue.PeekPointerResp{}, mapQueueClientErr(wErr)
	}
	return stqueue.PeekPointerResp{
		Items:     resp.Items,
		Truncated: resp.Truncated,
	}, nil
}

// QueueScopeStats aggregates per-scope queue counts. ScopeLevelL4 with non-zero
// scope.L4 routes to 1 shard; L1..L3 fan out across all shards and sum counts.
func (c *Client) QueueScopeStats(ctx context.Context, scope stqueue.ScopePath, level uint8) (stqueue.ScopeStatsResp, error) {
	if level < stqueue.ScopeLevelL1 || level > stqueue.ScopeLevelL4 {
		return stqueue.ScopeStatsResp{}, nil
	}
	var zeroScope [16]byte
	if level == stqueue.ScopeLevelL4 && scope.L4 != zeroScope {
		var resp QueueScopeStatsResp
		err := c.callQueueRoute(
			ctx,
			scope.L4,
			MsgQueueScopeStats,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueScopeStatsReq(dst, QueueScopeStatsReq{
					Header: hdr,
					Scope:  scope,
					Level:  level,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueScopeStatsResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if err != nil {
			return stqueue.ScopeStatsResp{}, err
		}
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return stqueue.ScopeStatsResp{}, mapQueueClientErr(wErr)
		}
		return resp.Stats, nil
	}

	shardIDs, err := c.queueShardIDs(ctx)
	if err != nil {
		return stqueue.ScopeStatsResp{}, err
	}
	perShard, err := fanoutQueueShards(ctx, shardIDs, true, func(sctx context.Context, shardID uint32) (stqueue.ScopeStatsResp, error) {
		var resp QueueScopeStatsResp
		callErr := c.callQueueShardID(
			sctx,
			shardID,
			MsgQueueScopeStats,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueScopeStatsReq(dst, QueueScopeStatsReq{
					Header: hdr,
					Scope:  scope,
					Level:  level,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueScopeStatsResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return stqueue.ScopeStatsResp{}, callErr
		}
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return stqueue.ScopeStatsResp{}, mapQueueClientErr(wErr)
		}
		return resp.Stats, nil
	})
	if err != nil {
		return stqueue.ScopeStatsResp{}, err
	}
	var merged stqueue.ScopeStatsResp
	for _, s := range perShard {
		merged.ReadyCount += s.ReadyCount
		merged.FutureCount += s.FutureCount
		merged.InProgCount += s.InProgCount
		merged.ParkedCount += s.ParkedCount
		merged.ColdCount += s.ColdCount
		merged.PointerCount += s.PointerCount
	}
	return merged, nil
}

// QueueListPointers lists active pointer summaries matching (scope, level),
// transparently auto-paginating per shard when a response hits
// MaxQueueBulkResponseBytes. ScopeLevelL4 with non-zero scope.L4 routes to 1
// shard; level 0 and L1..L3 fan out across all shards and concatenate summaries.
func (c *Client) QueueListPointers(ctx context.Context, scope stqueue.ScopePath, level uint8) ([]stqueue.PointerSummary, error) {
	if level != 0 && (level < stqueue.ScopeLevelL1 || level > stqueue.ScopeLevelL4) {
		return nil, nil
	}
	fetchPages := func(
		callPage func(wireReq QueueListPointersReq, resp *QueueListPointersResp) error,
	) ([]stqueue.PointerSummary, error) {
		var (
			all              []stqueue.PointerSummary
			hasAfterCursor   bool
			afterPointerHash [16]byte
		)
		for {
			var resp QueueListPointersResp
			if err := callPage(QueueListPointersReq{
				Scope:            scope,
				Level:            level,
				HasAfterCursor:   hasAfterCursor,
				AfterPointerHash: afterPointerHash,
			}, &resp); err != nil {
				return nil, err
			}
			if wErr := DecodeWireError(resp.Err); wErr != nil {
				return nil, mapQueueClientErr(wErr)
			}
			all = append(all, resp.Pointers...)
			if !resp.Truncated || len(resp.Pointers) == 0 {
				return all, nil
			}
			lastHash := [16]byte(resp.Pointers[len(resp.Pointers)-1].Pointer.PointerHash())
			if hasAfterCursor && bytes.Compare(lastHash[:], afterPointerHash[:]) <= 0 {
				return all, nil
			}
			hasAfterCursor = true
			afterPointerHash = lastHash
		}
	}

	var zeroScope [16]byte
	if level == stqueue.ScopeLevelL4 && scope.L4 != zeroScope {
		return fetchPages(func(wireReq QueueListPointersReq, resp *QueueListPointersResp) error {
			return c.callQueueRoute(
				ctx,
				scope.L4,
				MsgQueueListPointers,
				func(dst []byte, hdr ClientHeader) ([]byte, error) {
					wireReq.Header = hdr
					return appendQueueListPointersReq(dst, wireReq)
				},
				true,
				true,
				func(b []byte) (error, error) {
					var decErr error
					*resp, decErr = DecodeQueueListPointersResp(b)
					if decErr != nil {
						return nil, decErr
					}
					return DecodeWireError(resp.Err), nil
				},
			)
		})
	}

	targets, err := c.queueTargets(ctx)
	if err != nil {
		return nil, err
	}
	perShard, err := fanoutQueueShards(ctx, targets, true, func(sctx context.Context, target queueTarget) ([]stqueue.PointerSummary, error) {
		return fetchPages(func(wireReq QueueListPointersReq, resp *QueueListPointersResp) error {
			return c.callQueueTarget(
				sctx,
				target,
				MsgQueueListPointers,
				func(dst []byte, hdr ClientHeader) ([]byte, error) {
					wireReq.Header = hdr
					return appendQueueListPointersReq(dst, wireReq)
				},
				true,
				true,
				func(b []byte) (error, error) {
					var decErr error
					*resp, decErr = DecodeQueueListPointersResp(b)
					if decErr != nil {
						return nil, decErr
					}
					return DecodeWireError(resp.Err), nil
				},
			)
		})
	})
	if err != nil {
		return nil, err
	}
	var merged []stqueue.PointerSummary
	seen := make(map[stqueue.PointerKey]struct{})
	for _, list := range perShard {
		// the legacy engine answers for the whole shard, so two partitions on
		// one shard return the same pointers.
		for _, sum := range list {
			if _, dup := seen[sum.Pointer]; !dup {
				seen[sum.Pointer] = struct{}{}
				merged = append(merged, sum)
			}
		}
	}
	return merged, nil
}

// QueueReadyPointers fans out across all queue shards, transparently
// auto-paginating per shard when a response hits MaxQueueBulkResponseBytes,
// and concatenates ready pointer snapshots.
func (c *Client) QueueReadyPointers(ctx context.Context) ([]stqueue.ReadyEvent, error) {
	shardIDs, err := c.queueShardIDs(ctx)
	if err != nil {
		return nil, err
	}
	perShard, err := fanoutQueueShards(ctx, shardIDs, true, func(sctx context.Context, shardID uint32) ([]stqueue.ReadyEvent, error) {
		var (
			all              []stqueue.ReadyEvent
			hasAfterCursor   bool
			afterPointerHash [16]byte
		)
		for {
			var resp QueueReadyPointersResp
			callErr := c.callQueueShardID(
				sctx,
				shardID,
				MsgQueueReadyPointers,
				func(dst []byte, hdr ClientHeader) ([]byte, error) {
					return appendQueueReadyPointersReq(dst, QueueReadyPointersReq{
						Header:           hdr,
						HasAfterCursor:   hasAfterCursor,
						AfterPointerHash: afterPointerHash,
					})
				},
				true,
				true,
				func(b []byte) (error, error) {
					var decErr error
					resp, decErr = DecodeQueueReadyPointersResp(b)
					if decErr != nil {
						return nil, decErr
					}
					return DecodeWireError(resp.Err), nil
				},
			)
			if callErr != nil {
				return nil, callErr
			}
			if wErr := DecodeWireError(resp.Err); wErr != nil {
				return nil, mapQueueClientErr(wErr)
			}
			all = append(all, resp.Events...)
			if !resp.Truncated || len(resp.Events) == 0 {
				return all, nil
			}
			lastHash := [16]byte(resp.Events[len(resp.Events)-1].Pointer.PointerHash())
			if hasAfterCursor && bytes.Compare(lastHash[:], afterPointerHash[:]) <= 0 {
				return all, nil
			}
			hasAfterCursor = true
			afterPointerHash = lastHash
		}
	})
	if err != nil {
		return nil, err
	}
	var merged []stqueue.ReadyEvent
	for _, list := range perShard {
		merged = append(merged, list...)
	}
	return merged, nil
}

// QueueMutateItemByID mutates or deletes an item by ItemIDHash, trying the
// optional Pointer/GroupScope hint shard first and falling back to
// scatter-gather on stqueue.ErrNotFound.
func (c *Client) QueueMutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error {
	_, err := scatterGatherQueue(ctx, c, req.Pointer, req.GroupScope,
		func(hctx context.Context, l4 [16]byte) (struct{}, uint32, error) {
			var (
				resp       QueueMutateItemByIDResp
				triedShard uint32
			)
			callErr := c.callQueueRoute(
				hctx,
				l4,
				MsgQueueMutateItemByID,
				func(dst []byte, hdr ClientHeader) ([]byte, error) {
					triedShard = hdr.ShardID
					return appendQueueMutateItemByIDReq(dst, QueueMutateItemByIDReq{
						Header: hdr,
						Req:    req,
					})
				},
				false,
				false,
				func(b []byte) (error, error) {
					var decErr error
					resp, decErr = DecodeQueueMutateItemByIDResp(b)
					if decErr != nil {
						return nil, decErr
					}
					return DecodeWireError(resp.Err), nil
				},
			)
			if callErr != nil {
				return struct{}{}, triedShard, callErr
			}
			return struct{}{}, triedShard, mapQueueClientErr(DecodeWireError(resp.Err))
		},
		func(sctx context.Context, target queueTarget) (struct{}, error) {
			var resp QueueMutateItemByIDResp
			callErr := c.callQueueTarget(
				sctx,
				target,
				MsgQueueMutateItemByID,
				func(dst []byte, hdr ClientHeader) ([]byte, error) {
					return appendQueueMutateItemByIDReq(dst, QueueMutateItemByIDReq{
						Header: hdr,
						Req:    req,
					})
				},
				false,
				false,
				func(b []byte) (error, error) {
					var decErr error
					resp, decErr = DecodeQueueMutateItemByIDResp(b)
					if decErr != nil {
						return nil, decErr
					}
					return DecodeWireError(resp.Err), nil
				},
			)
			if callErr != nil {
				return struct{}{}, callErr
			}
			return struct{}{}, mapQueueClientErr(DecodeWireError(resp.Err))
		})
	return err
}

// QueueGetSingleton reads the current owner GroupID of the singleton lock
// (scopeL4, keyHash) from the queue shard owning QueueSlot(scopeL4).
func (c *Client) QueueGetSingleton(ctx context.Context, scopeL4, keyHash [16]byte) ([16]byte, bool, error) {
	var resp QueueGetSingletonResp
	err := c.callQueueRoute(
		ctx,
		scopeL4,
		MsgQueueGetSingleton,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueGetSingletonReq(dst, QueueGetSingletonReq{
				Header:  hdr,
				ScopeL4: scopeL4,
				KeyHash: keyHash,
			})
		},
		false,
		true,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueGetSingletonResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return [16]byte{}, false, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return [16]byte{}, false, mapQueueClientErr(wErr)
	}
	return resp.GroupID, resp.Found, nil
}

// QueueReleaseSingleton atomically releases the singleton lock (req.ScopeL4,
// req.KeyHash) on the queue shard owning QueueSlot(req.ScopeL4). When
// req.ExpectedGroupID is non-zero, release performs a CAS check and is retried
// idempotently on ambiguous errors.
func (c *Client) QueueReleaseSingleton(ctx context.Context, req stqueue.ReleaseSingletonReq) ([16]byte, bool, error) {
	var resp QueueReleaseSingletonResp
	var zero [16]byte
	idempotent := req.ExpectedGroupID != zero
	err := c.callQueueRoute(
		ctx,
		req.ScopeL4,
		MsgQueueReleaseSingleton,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendQueueReleaseSingletonReq(dst, QueueReleaseSingletonReq{
				Header: hdr,
				Req:    req,
			})
		},
		false,
		idempotent,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeQueueReleaseSingletonResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return [16]byte{}, false, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return [16]byte{}, false, mapQueueClientErr(wErr)
	}
	return resp.PrevGroupID, resp.Released, nil
}

// QueueInspectRun reads the WAL-tracked run state for groupID.  when scopeL4 is
// non-zero, it executes a single-shard O(1) read via QueueSlot(scopeL4); when
// scopeL4 is zero, it fans out across all queue shards, short-circuiting on the
// first shard where Tracked is true.  it returns stqueue.ErrRunNotTracked when
// no shard tracks the run, and any other shard error when no shard tracks it.
func (c *Client) QueueInspectRun(ctx context.Context, scopeL4, groupID [16]byte) (stqueue.InspectRunResp, error) {
	var zeroScope [16]byte
	if scopeL4 != zeroScope {
		var resp QueueInspectRunResp
		err := c.callQueueRoute(
			ctx,
			scopeL4,
			MsgQueueInspectRun,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueInspectRunReq(dst, QueueInspectRunReq{
					Header:  hdr,
					ScopeL4: scopeL4,
					GroupID: groupID,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueInspectRunResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if err != nil {
			return stqueue.InspectRunResp{}, err
		}
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return stqueue.InspectRunResp{}, mapQueueClientErr(wErr)
		}
		// a server that answers Tracked false with no error must not read as
		// "no jobs".
		if !resp.Resp.Tracked {
			return stqueue.InspectRunResp{}, stqueue.ErrRunNotTracked
		}
		return resp.Resp, nil
	}

	res, err := scatterGatherQueue(ctx, c, nil, zeroScope, nil, func(sctx context.Context, target queueTarget) (stqueue.InspectRunResp, error) {
		var resp QueueInspectRunResp
		callErr := c.callQueueTarget(
			sctx,
			target,
			MsgQueueInspectRun,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendQueueInspectRunReq(dst, QueueInspectRunReq{
					Header:  hdr,
					ScopeL4: zeroScope,
					GroupID: groupID,
				})
			},
			false,
			true,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeQueueInspectRunResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if callErr != nil {
			return stqueue.InspectRunResp{}, callErr
		}
		// scatterGatherQueue skips shards that answer ErrNotFound and returns
		// any other shard error, so a shard that cannot answer is never read as
		// "not tracked".
		wErr := DecodeWireError(resp.Err)
		if errors.Is(wErr, stqueue.ErrRunNotTracked) || (wErr == nil && !resp.Resp.Tracked) {
			return stqueue.InspectRunResp{}, stqueue.ErrNotFound
		}
		if wErr != nil {
			return stqueue.InspectRunResp{}, mapQueueClientErr(wErr)
		}
		return resp.Resp, nil
	})
	if err != nil {
		if errors.Is(err, stqueue.ErrNotFound) {
			return stqueue.InspectRunResp{}, stqueue.ErrRunNotTracked
		}
		return stqueue.InspectRunResp{}, err
	}
	return res, nil
}
