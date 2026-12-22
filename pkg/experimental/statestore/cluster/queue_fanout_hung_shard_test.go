package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

// TestQueueLookupPassesHungShard looks up a job while the shards around its own
// shard do not answer.
func TestQueueLookupPassesHungShard(t *testing.T) {
	const partsPerShard = 200
	tbl := NewTable()
	tbl.Version = 1
	for sid := uint32(1); sid <= 3; sid++ {
		tbl.Shards[sid] = ShardRow{
			ShardID:  sid,
			Kind:     ShardKindQueue,
			Primary:  "a",
			Replicas: []string{"a"},
			InSync:   []string{"a"},
			Term:     1,
			Epoch:    1,
		}
		tbl.QueueShardIDs = append(tbl.QueueShardIDs, sid)
	}
	tbl.QueueSlots = NewEvenSlotTable(tbl.QueueShardIDs)
	tbl.Partitions = make(map[partition.PartitionID]PartitionRow)
	for i := range 3 * partsPerShard {
		pid := partition.PartitionID(i + 1)
		tbl.Partitions[pid] = PartitionRow{
			PartitionID:    pid,
			Kind:           ShardKindQueue,
			OwnerGroupID:   uint32(i/partsPerShard + 1),
			OwnershipEpoch: 1,
			OwnerActivated: true,
		}
	}
	client, err := NewClient(ClientConfig{
		Transport: NewMemTransport(nil),
		Seeds:     []string{"a"},
	})
	require.NoError(t, err)
	defer client.Close()
	client.table.Store(tbl)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wanted := partition.PartitionID(2 * partsPerShard)
	got, err := scatterGatherQueue(ctx, client, nil, [16]byte{}, nil, func(ctx context.Context, target queueTarget) (string, error) {
		switch {
		case target.shardID != 2:
			<-ctx.Done()
			return "", ctx.Err()
		case target.partID == wanted:
			return fmt.Sprintf("job in %d", target.partID), nil
		default:
			return "", stqueue.ErrNotFound
		}
	})
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("job in %d", wanted), got)
}

// TestQueueFanoutControlOpsPassHungShard verifies B2: fanoutQueueShards uses
// per-shard concurrency limits so hung shards (shards 1 and 3) cannot exhaust
// slots and starve QueueCancelItem, QueueCancelGroup, QueueBulkCancel,
// QueuePauseScope, or QueueUnpauseScope on healthy shard 2.
func TestQueueFanoutControlOpsPassHungShard(t *testing.T) {
	const (
		partsPerShard = 100
		parts         = 3 * partsPerShard
	)
	tbl := NewTable()
	tbl.Version = 1
	tbl.Partitions = make(map[partition.PartitionID]PartitionRow, parts)
	partIDs := make([]uint32, 0, parts)
	for sid := uint32(1); sid <= 3; sid++ {
		addr := fmt.Sprintf("hung-%d", sid)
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

	var (
		mu            sync.Mutex
		seenHealthy   map[partition.PartitionID]int
		healthyInFly  atomic.Int32
		healthyMaxFly atomic.Int32
		hung1InFly    atomic.Int32
		hung1MaxFly   atomic.Int32
		hung3InFly    atomic.Int32
		hung3MaxFly   atomic.Int32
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
	registerHung := func(name string, inFly, maxFly *atomic.Int32) {
		mt.Register(name, func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
			updateMax(inFly.Add(1), maxFly)
			defer inFly.Add(-1)
			<-ctx.Done()
			return 0, nil, ctx.Err()
		})
	}
	registerHung("hung-1", &hung1InFly, &hung1MaxFly)
	registerHung("hung-3", &hung3InFly, &hung3MaxFly)
	mt.Register("healthy", func(_ context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		updateMax(healthyInFly.Add(1), &healthyMaxFly)
		defer healthyInFly.Add(-1)
		var (
			hdr ClientHeader
			b   []byte
			err error
		)
		switch id {
		case MsgQueueCancelItem:
			var req QueueCancelItemReq
			if req, err = DecodeQueueCancelItemReq(payload); err == nil {
				hdr = req.Header
				b, err = EncodeQueueCancelItemResp(QueueCancelItemResp{})
			}
		case MsgQueueCancelGroup:
			var req QueueCancelGroupReq
			if req, err = DecodeQueueCancelGroupReq(payload); err == nil {
				hdr = req.Header
				b, err = EncodeQueueCancelGroupResp(QueueCancelGroupResp{})
			}
		case MsgQueueBulkCancel:
			var req QueueBulkCancelReq
			if req, err = DecodeQueueBulkCancelReq(payload); err == nil {
				hdr = req.Header
				b, err = EncodeQueueBulkCancelResp(QueueBulkCancelResp{})
			}
		case MsgQueuePauseScope:
			var req QueuePauseScopeReq
			if req, err = DecodeQueuePauseScopeReq(payload); err == nil {
				hdr = req.Header
				b, err = EncodeQueuePauseScopeResp(QueuePauseScopeResp{})
			}
		case MsgQueueUnpauseScope:
			var req QueueUnpauseScopeReq
			if req, err = DecodeQueueUnpauseScopeReq(payload); err == nil {
				hdr = req.Header
				b, err = EncodeQueueUnpauseScopeResp(QueueUnpauseScopeResp{})
			}
		default:
			err = errors.New("unexpected rpc")
		}
		if err == nil && hdr.PartitionID != 0 {
			mu.Lock()
			seenHealthy[hdr.PartitionID]++
			mu.Unlock()
		}
		return id, b, err
	})

	client, err := NewClient(ClientConfig{
		Transport: mt,
		Seeds:     []string{"healthy"},
	})
	require.NoError(t, err)
	defer client.Close()

	// Collect one scope per partition for the multi-scope QueueCancelGroup case.
	allScopes := make([][16]byte, 0, parts)
	scopeByPart := make(map[partition.PartitionID][16]byte, parts)
	for i := uint64(1); len(scopeByPart) < parts; i++ {
		sc := makeQueueV2Scope16(0x61, i)
		if part, _, ok := tbl.RouteQueueGroupPartition(sc); ok {
			if _, exists := scopeByPart[part.PartitionID]; !exists {
				scopeByPart[part.PartitionID] = sc
				allScopes = append(allScopes, sc)
			}
		}
	}

	groupID := makeQueueV2Scope16(0x62, 1)
	l1Scope := makeQueueV2Scope16(0x63, 1)

	for _, tc := range []struct {
		name string
		run  func(ctx context.Context) error
	}{
		{"cancel_item_unscoped", func(ctx context.Context) error {
			return client.QueueCancelItem(ctx, stqueue.CancelItemReq{ItemIDHash: stqueue.HashItemID([]byte("item-1"))})
		}},
		{"cancel_group_unscoped", func(ctx context.Context) error {
			return client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{GroupID: groupID})
		}},
		{"cancel_group_multiscope", func(ctx context.Context) error {
			return client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
				GroupID:          groupID,
				GroupScope:       allScopes[0],
				ExtraGroupScopes: allScopes[1:],
			})
		}},
		{"bulk_cancel_unscoped", func(ctx context.Context) error {
			return client.QueueBulkCancel(ctx, stqueue.BulkCancelReq{
				StartMS: 1,
				EndMS:   100,
			})
		}},
		{"pause_scope", func(ctx context.Context) error {
			return client.QueuePauseScope(ctx, stqueue.PauseScopeReq{
				Level:   stqueue.ScopeLevelL1,
				ScopeID: l1Scope,
				Version: 1,
			})
		}},
		{"unpause_scope", func(ctx context.Context) error {
			return client.QueueUnpauseScope(ctx, stqueue.PauseScopeReq{
				Level:   stqueue.ScopeLevelL1,
				ScopeID: l1Scope,
				Version: 2,
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.table.Store(tbl)
			mu.Lock()
			seenHealthy = make(map[partition.PartitionID]int, partsPerShard)
			mu.Unlock()
			healthyMaxFly.Store(0)
			hung1MaxFly.Store(0)
			hung3MaxFly.Store(0)

			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			err := tc.run(ctx)
			require.Error(t, err, "hung shards must report an error")

			mu.Lock()
			gotHealthy := len(seenHealthy)
			mu.Unlock()
			require.Equal(t, partsPerShard, gotHealthy, "all healthy shard partitions must succeed despite hung siblings")
			require.LessOrEqual(t, int(healthyMaxFly.Load()), queueFanoutConcurrency)
			require.LessOrEqual(t, int(hung1MaxFly.Load()), queueFanoutConcurrency)
			require.LessOrEqual(t, int(hung3MaxFly.Load()), queueFanoutConcurrency)
			require.Zero(t, healthyInFly.Load())
			require.Zero(t, hung1InFly.Load())
			require.Zero(t, hung3InFly.Load())
		})
	}
}

// TestQueueFanoutMovedPartitionDoesNotStarveOldShard verifies B2+B3 together:
// during a QueuePauseScope fan-out, 20 partitions move from healthy shard 1 to
// hung shard 2. Retrying those moved partitions must release shard 1's slots so
// all 80 remaining healthy partitions on shard 1 still succeed.
func TestQueueFanoutMovedPartitionDoesNotStarveOldShard(t *testing.T) {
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
		mu          sync.Mutex
		seenHealthy = make(map[partition.PartitionID]int, totalParts-movedParts)
	)
	mt := NewMemTransport(nil)
	mt.Register("hung", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		<-ctx.Done()
		return 0, nil, ctx.Err()
	})
	mt.Register("healthy", func(_ context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		if id == MsgGetTableReq {
			b, err := EncodeGetTableResp(tblV2, "healthy", nil)
			return MsgGetTableResp, b, err
		}
		req, err := DecodeQueuePauseScopeReq(payload)
		if err != nil {
			return id, nil, err
		}
		if isMoved(req.Header.PartitionID) {
			b, encErr := EncodeQueuePauseScopeResp(QueuePauseScopeResp{
				Err: EncodeWireError(&PartitionMovedError{
					PartitionID:    req.Header.PartitionID,
					OwnerGroupID:   2,
					OwnershipEpoch: 2,
					PrimaryAddr:    "hung",
				}),
			})
			return id, b, encErr
		}
		mu.Lock()
		seenHealthy[req.Header.PartitionID]++
		mu.Unlock()
		b, encErr := EncodeQueuePauseScopeResp(QueuePauseScopeResp{})
		return id, b, encErr
	})

	client, err := NewClient(ClientConfig{
		Transport: mt,
		Seeds:     []string{"healthy"},
	})
	require.NoError(t, err)
	defer client.Close()
	client.table.Store(tblV1)

	ctx, cancel := context.WithTimeout(t.Context(), 800*time.Millisecond)
	defer cancel()
	err = client.QueuePauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL1,
		ScopeID: makeQueueV2Scope16(0x64, 1),
		Version: 1,
	})
	require.Error(t, err, "moved partitions on hung shard 2 must report an error")

	require.Equal(t, uint64(2), client.Table().Version, "client must have refreshed to post-move table v2")
	mu.Lock()
	gotHealthy := len(seenHealthy)
	mu.Unlock()
	require.Equal(t, totalParts-movedParts, gotHealthy, "all 80 healthy partitions on shard 1 must succeed despite 20 moved partitions stuck on hung shard 2")
}
