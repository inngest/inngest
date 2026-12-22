package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

// TestQueueBatchesPassHungShard sends each batch to 3 primaries while 2 of them
// do not answer.  every item of the healthy primary must succeed.
func TestQueueBatchesPassHungShard(t *testing.T) {
	const (
		partsPerShard = 100
		parts         = 3 * partsPerShard
	)
	tbl := NewTable()
	tbl.Version = 1
	tbl.Partitions = make(map[partition.PartitionID]PartitionRow)
	partIDs := make([]uint32, 0, parts)
	for sid := uint32(1); sid <= 3; sid++ {
		addr := "hung"
		if sid == 2 {
			addr = "healthy"
		}
		tbl.Shards[sid] = ShardRow{
			ShardID:  sid,
			Kind:     ShardKindQueue,
			Primary:  addr,
			Replicas: []string{addr},
			InSync:   []string{addr},
			Term:     1,
			Epoch:    1,
		}
		tbl.QueueShardIDs = append(tbl.QueueShardIDs, sid)
		for i := range uint32(partsPerShard) {
			pid := (sid-1)*partsPerShard + i + 1
			partIDs = append(partIDs, pid)
			tbl.Partitions[partition.PartitionID(pid)] = PartitionRow{
				PartitionID:    partition.PartitionID(pid),
				Kind:           ShardKindQueue,
				OwnerGroupID:   sid,
				OwnershipEpoch: 1,
				OwnerActivated: true,
			}
		}
	}
	tbl.QueueSlots = NewEvenSlotTable(tbl.QueueShardIDs)
	tbl.QueueSlotPartitions = NewEvenSlotTable(partIDs)
	healthy := func(pid int) bool { return tbl.Partitions[partition.PartitionID(pid)].OwnerGroupID == 2 }

	mt := NewMemTransport(nil)
	mt.Register("hung", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		<-ctx.Done()
		return 0, nil, ctx.Err()
	})
	mt.Register("healthy", func(_ context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		var (
			b   []byte
			err error
		)
		switch id {
		case MsgQueueEnqueueBatch:
			var req QueueEnqueueBatchReq
			if req, err = DecodeQueueEnqueueBatchReq(payload); err == nil {
				b, err = EncodeQueueEnqueueBatchResp(QueueEnqueueBatchResp{Results: make([]QueueEnqueueBatchItemResp, len(req.Items))})
			}
		case MsgQueueConfirmLeaseBatch:
			var req QueueConfirmLeaseBatchReq
			if req, err = DecodeQueueConfirmLeaseBatchReq(payload); err == nil {
				b, err = EncodeQueueConfirmLeaseBatchResp(QueueConfirmLeaseBatchResp{Results: make([]QueueConfirmLeaseBatchItemResp, len(req.Req.Items))})
			}
		case MsgQueueAckLeaseBatch:
			var req QueueAckLeaseBatchReq
			if req, err = DecodeQueueAckLeaseBatchReq(payload); err == nil {
				b, err = EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{Results: make([]QueueAckLeaseBatchItemResp, len(req.Req.Items))})
			}
		default:
			err = errors.New("no table here")
		}
		return id, b, err
	})
	client, err := NewClient(ClientConfig{
		Transport: mt,
		Seeds:     []string{"healthy"},
	})
	require.NoError(t, err)
	defer client.Close()

	// one item for each partition.
	scopes := make(map[partition.PartitionID][16]byte, parts)
	for i := uint64(1); len(scopes) < parts; i++ {
		scope := makeQueueV2Scope16(0x71, i)
		if part, _, ok := tbl.RouteQueueGroupPartition(scope); ok {
			scopes[part.PartitionID] = scope
		}
	}
	token := func(pid int) stqueue.LogicalLeaseToken {
		return stqueue.LogicalLeaseToken{
			PartitionID:    partition.PartitionID(pid),
			OwnershipEpoch: 1,
			Token:          stqueue.LocalLeaseTokenKindReplicated | 1,
		}
	}

	for _, tc := range []struct {
		name string
		send func(ctx context.Context) []error
	}{
		{"enqueue", func(ctx context.Context) []error {
			reqs := make([]stqueue.EnqueueReq, parts)
			for i := range reqs {
				reqs[i] = stqueue.EnqueueReq{
					Pointer: makeQueuePointerForGroup(scopes[partition.PartitionID(i+1)], 1, 1),
					ItemID:  fmt.Appendf(nil, "job-%d", i),
					Payload: []byte("p"),
				}
			}
			res, _ := client.QueueEnqueueBatch(ctx, reqs)
			errs := make([]error, len(res))
			for i := range res {
				errs[i] = res[i].Err
			}
			return errs
		}},
		{"confirm", func(ctx context.Context) []error {
			var req stqueue.ConfirmLeaseBatchReq
			for i := range parts {
				req.Items = append(req.Items, stqueue.ConfirmLeaseReq{
					ItemIDHash:   stqueue.HashItemID(fmt.Appendf(nil, "job-%d", i)),
					LogicalToken: token(i + 1),
				})
			}
			res, _ := client.QueueConfirmLeaseBatch(ctx, req)
			errs := make([]error, len(res.Results))
			for i := range res.Results {
				errs[i] = res.Results[i].Err
			}
			return errs
		}},
		{"ack", func(ctx context.Context) []error {
			var req stqueue.AckLeaseBatchReq
			for i := range parts {
				req.Items = append(req.Items, stqueue.AckLeaseReq{
					ItemIDHash:   stqueue.HashItemID(fmt.Appendf(nil, "job-%d", i)),
					LogicalToken: token(i + 1),
				})
			}
			res, _ := client.QueueAckLeaseBatch(ctx, req)
			errs := make([]error, len(res.Results))
			for i := range res.Results {
				errs[i] = res.Results[i].Err
			}
			return errs
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.table.Store(tbl)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			errs := tc.send(ctx)
			require.Len(t, errs, parts)
			failed := 0
			for i, err := range errs {
				if healthy(i+1) && err != nil {
					failed++
				}
				if !healthy(i + 1) {
					require.Error(t, err)
				}
			}
			require.Zero(t, failed, "items of the healthy primary failed")
		})
	}
}

// TestQueueBatchMovedPartitionDoesNotStarveOldShard verifies B3: when 20
// partitions move from healthy shard 1 to hung shard 2 (more than
// queueFanoutConcurrency = 8), retrying those moved partitions must release
// shard 1's semaphore slots and acquire shard 2's slots so all 80 remaining
// healthy partitions on shard 1 still succeed.
func TestQueueBatchMovedPartitionDoesNotStarveOldShard(t *testing.T) {
	const (
		totalParts = 100
		movedParts = 20
	)
	buildTable := func(version uint64, moved bool) *Table {
		tbl := NewTable()
		tbl.Version = version
		tbl.Partitions = make(map[partition.PartitionID]PartitionRow, totalParts)
		tbl.Shards[1] = ShardRow{
			ShardID:  1,
			Kind:     ShardKindQueue,
			Primary:  "healthy",
			Replicas: []string{"healthy"},
			InSync:   []string{"healthy"},
			Term:     1,
			Epoch:    1,
		}
		tbl.Shards[2] = ShardRow{
			ShardID:  2,
			Kind:     ShardKindQueue,
			Primary:  "hung",
			Replicas: []string{"hung"},
			InSync:   []string{"hung"},
			Term:     1,
			Epoch:    1,
		}
		tbl.QueueShardIDs = []uint32{1, 2}
		partIDs := make([]uint32, 0, totalParts)
		for i := uint32(1); i <= totalParts; i++ {
			partIDs = append(partIDs, i)
			owner := uint32(1)
			epoch := partition.OwnershipEpoch(1)
			if moved && i <= movedParts {
				owner = 2
				epoch = 2
			}
			tbl.Partitions[partition.PartitionID(i)] = PartitionRow{
				PartitionID:    partition.PartitionID(i),
				Kind:           ShardKindQueue,
				OwnerGroupID:   owner,
				OwnershipEpoch: epoch,
				OwnerActivated: true,
			}
		}
		tbl.QueueSlotPartitions = NewEvenSlotTable(partIDs)
		slotShards := make([]uint32, SlotCount)
		for slot, pidRaw := range tbl.QueueSlotPartitions.shards {
			slotShards[slot] = tbl.Partitions[partition.PartitionID(pidRaw)].OwnerGroupID
		}
		tbl.QueueSlots = SlotTable{shards: slotShards}
		require.NoError(t, tbl.validatePartitionInvariants())
		return tbl
	}

	tblV1 := buildTable(1, false)
	tblV2 := buildTable(2, true)
	isMoved := func(pid partition.PartitionID) bool { return pid >= 1 && pid <= movedParts }

	var (
		healthyInFly  atomic.Int32
		healthyMaxFly atomic.Int32
		hungInFly     atomic.Int32
		hungMaxFly    atomic.Int32
	)
	updateMax := func(cur int32, dst *atomic.Int32) {
		for {
			prev := dst.Load()
			if cur <= prev || dst.CompareAndSwap(prev, cur) {
				return
			}
		}
	}

	mt := NewMemTransport(nil)
	mt.Register("hung", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		updateMax(hungInFly.Add(1), &hungMaxFly)
		defer hungInFly.Add(-1)
		<-ctx.Done()
		return 0, nil, ctx.Err()
	})
	mt.Register("healthy", func(_ context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		if id == MsgGetTableReq {
			b, err := EncodeGetTableResp(tblV2, "healthy", nil)
			return MsgGetTableResp, b, err
		}
		updateMax(healthyInFly.Add(1), &healthyMaxFly)
		defer healthyInFly.Add(-1)
		var (
			b   []byte
			err error
		)
		switch id {
		case MsgQueueConfirmLeaseBatch:
			var req QueueConfirmLeaseBatchReq
			if req, err = DecodeQueueConfirmLeaseBatchReq(payload); err == nil {
				if isMoved(req.Header.PartitionID) {
					b, err = EncodeQueueConfirmLeaseBatchResp(QueueConfirmLeaseBatchResp{
						Err: EncodeWireError(&PartitionMovedError{PartitionID: req.Header.PartitionID, OwnerGroupID: 2, OwnershipEpoch: 2, PrimaryAddr: "hung"}),
					})
				} else {
					b, err = EncodeQueueConfirmLeaseBatchResp(QueueConfirmLeaseBatchResp{
						Results: make([]QueueConfirmLeaseBatchItemResp, len(req.Req.Items)),
					})
				}
			}
		case MsgQueueAckLeaseBatch:
			var req QueueAckLeaseBatchReq
			if req, err = DecodeQueueAckLeaseBatchReq(payload); err == nil {
				if isMoved(req.Header.PartitionID) {
					b, err = EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{
						Err: EncodeWireError(&PartitionMovedError{PartitionID: req.Header.PartitionID, OwnerGroupID: 2, OwnershipEpoch: 2, PrimaryAddr: "hung"}),
					})
				} else {
					b, err = EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{
						Results: make([]QueueAckLeaseBatchItemResp, len(req.Req.Items)),
					})
				}
			}
		case MsgQueueEnqueueBatch:
			var req QueueEnqueueBatchReq
			if req, err = DecodeQueueEnqueueBatchReq(payload); err == nil {
				if isMoved(req.Header.PartitionID) {
					b, err = EncodeQueueEnqueueBatchResp(QueueEnqueueBatchResp{
						Err: EncodeWireError(&PartitionMovedError{PartitionID: req.Header.PartitionID, OwnerGroupID: 2, OwnershipEpoch: 2, PrimaryAddr: "hung"}),
					})
				} else {
					b, err = EncodeQueueEnqueueBatchResp(QueueEnqueueBatchResp{
						Results: make([]QueueEnqueueBatchItemResp, len(req.Items)),
					})
				}
			}
		default:
			err = errors.New("unexpected rpc")
		}
		return id, b, err
	})

	client, err := NewClient(ClientConfig{
		Transport: mt,
		Seeds:     []string{"healthy"},
	})
	require.NoError(t, err)
	defer client.Close()

	scopes := make(map[partition.PartitionID][16]byte, totalParts)
	for i := uint64(1); len(scopes) < totalParts; i++ {
		sc := makeQueueV2Scope16(0x72, i)
		if part, _, ok := tblV1.RouteQueueGroupPartition(sc); ok {
			scopes[part.PartitionID] = sc
		}
	}
	token := func(pid int) stqueue.LogicalLeaseToken {
		return stqueue.LogicalLeaseToken{
			PartitionID:    partition.PartitionID(pid),
			OwnershipEpoch: 1,
			Token:          stqueue.LocalLeaseTokenKindReplicated | 1,
		}
	}

	for _, tc := range []struct {
		name string
		send func(ctx context.Context) []error
	}{
		{"confirm", func(ctx context.Context) []error {
			var req stqueue.ConfirmLeaseBatchReq
			for i := range totalParts {
				req.Items = append(req.Items, stqueue.ConfirmLeaseReq{
					ItemIDHash:   stqueue.HashItemID(fmt.Appendf(nil, "job-%d", i)),
					LogicalToken: token(i + 1),
				})
			}
			res, _ := client.QueueConfirmLeaseBatch(ctx, req)
			errs := make([]error, len(res.Results))
			for i := range res.Results {
				errs[i] = res.Results[i].Err
			}
			return errs
		}},
		{"ack", func(ctx context.Context) []error {
			var req stqueue.AckLeaseBatchReq
			for i := range totalParts {
				req.Items = append(req.Items, stqueue.AckLeaseReq{
					ItemIDHash:   stqueue.HashItemID(fmt.Appendf(nil, "job-%d", i)),
					LogicalToken: token(i + 1),
				})
			}
			res, _ := client.QueueAckLeaseBatch(ctx, req)
			errs := make([]error, len(res.Results))
			for i := range res.Results {
				errs[i] = res.Results[i].Err
			}
			return errs
		}},
		{"enqueue", func(ctx context.Context) []error {
			reqs := make([]stqueue.EnqueueReq, totalParts)
			for i := range reqs {
				reqs[i] = stqueue.EnqueueReq{
					Pointer: makeQueuePointerForGroup(scopes[partition.PartitionID(i+1)], 1, 1),
					ItemID:  fmt.Appendf(nil, "job-%d", i),
					Payload: []byte("p"),
				}
			}
			res, _ := client.QueueEnqueueBatch(ctx, reqs)
			errs := make([]error, len(res))
			for i := range res {
				errs[i] = res[i].Err
			}
			return errs
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.table.Store(tblV1)
			healthyMaxFly.Store(0)
			hungMaxFly.Store(0)

			ctx, cancel := context.WithTimeout(t.Context(), 800*time.Millisecond)
			defer cancel()
			errs := tc.send(ctx)
			require.Len(t, errs, totalParts)

			healthyFailed := 0
			movedSucceeded := 0
			for i, itemErr := range errs {
				pid := partition.PartitionID(i + 1)
				if isMoved(pid) {
					if itemErr == nil {
						movedSucceeded++
					}
				} else if itemErr != nil {
					healthyFailed++
				}
			}
			require.Equal(t, uint64(2), client.Table().Version, "client must have refreshed to post-move table v2")
			require.Zero(t, healthyFailed, "moved partitions must not starve remaining healthy partitions on shard 1")
			require.Zero(t, movedSucceeded, "moved partitions on hung shard 2 must not report false success")
			require.LessOrEqual(t, int(healthyMaxFly.Load()), queueFanoutConcurrency)
			require.LessOrEqual(t, int(hungMaxFly.Load()), queueFanoutConcurrency)
			require.Zero(t, healthyInFly.Load())
			require.Zero(t, hungInFly.Load())
		})
	}
}
