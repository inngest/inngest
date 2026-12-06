package cluster_test

import (
	"encoding/binary"
	"testing"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/stretchr/testify/require"
)

func TestQueueTableInitAndRouting(t *testing.T) {
	tbl, err := cluster.NewTable().Apply(cluster.Command{
		Type:           cluster.CmdInit,
		Nodes:          threeAZNodes(),
		RF:             2,
		NumRunShards:   2,
		NumIdemShards:  2,
		NumKVShards:    2,
		NumQueueShards: 4,
	})
	require.NoError(t, err)
	require.NoError(t, tbl.ValidateInvariants())
	require.Len(t, tbl.QueueShardIDs, 4)
	require.Len(t, tbl.Shards, 10)

	// Verify even slot distribution across all 4,096 slots.
	slotCounts := map[uint32]int{}
	for slot := range uint16(cluster.SlotCount) {
		row, ok := tbl.RouteQueue(slot)
		require.True(t, ok)
		require.Equal(t, cluster.ShardKindQueue, row.Kind)
		slotCounts[row.ShardID]++
	}
	require.Len(t, slotCounts, 4)
	for _, id := range tbl.QueueShardIDs {
		require.Equal(t, cluster.SlotCount/4, slotCounts[id], "queue shard %d slot count", id)
	}

	// Verify QueueSlot and RouteQueueGroup determinism, spread, and zero allocations.
	groupCounts := map[uint32]int{}
	for i := range uint64(4000) {
		var scope [16]byte
		binary.LittleEndian.PutUint64(scope[:8], i)
		binary.LittleEndian.PutUint64(scope[8:], i*0x9e3779b97f4a7c15)

		slot := cluster.QueueSlot(scope)
		require.Equal(t, cluster.SlotOf(scope[:]), slot)
		require.Less(t, int(slot), cluster.SlotCount)

		row1, ok1 := tbl.RouteQueueGroup(scope)
		row2, ok2 := tbl.RouteQueueGroup(scope)
		require.True(t, ok1)
		require.True(t, ok2)
		require.Equal(t, row1.ShardID, row2.ShardID)
		require.Equal(t, cluster.ShardKindQueue, row1.Kind)
		groupCounts[row1.ShardID]++
	}
	require.Len(t, groupCounts, 4)
	for _, id := range tbl.QueueShardIDs {
		require.Greater(t, groupCounts[id], 500, "queue shard %d should receive groups", id)
	}

	var sampleScope [16]byte
	sampleScope[0] = 0x42
	slotAllocs := testing.AllocsPerRun(100, func() {
		_ = cluster.QueueSlot(sampleScope)
	})
	require.Equal(t, 0.0, slotAllocs)

	routeGroupAllocs := testing.AllocsPerRun(100, func() {
		_, _ = tbl.RouteQueueGroup(sampleScope)
	})
	require.Equal(t, 0.0, routeGroupAllocs)

	// Verify RouteQueueLease extracts the top 20-bit shard ID.
	for _, id := range tbl.QueueShardIDs {
		tok := (uint64(id) << 44) | 0x123456789ab
		require.Equal(t, stqueue.LeaseTokenPrefixForShard(id)|0x123456789ab, tok)
		row, ok := tbl.RouteQueueLease(tok)
		require.True(t, ok)
		require.Equal(t, id, row.ShardID)
		require.Equal(t, cluster.ShardKindQueue, row.Kind)
	}

	// RouteQueueLease rejects non-queue shard IDs, unknown shard IDs, zero, and nil tables.
	for _, nonQueueID := range append(append([]uint32{}, tbl.RunShardIDs...), append(tbl.IdemShardIDs, tbl.KVShardIDs...)...) {
		tok := (uint64(nonQueueID) << 44) | 1
		_, ok := tbl.RouteQueueLease(tok)
		require.False(t, ok, "non-queue shard %d must not route via RouteQueueLease", nonQueueID)
	}
	_, ok := tbl.RouteQueueLease((uint64(99999) << 44) | 1)
	require.False(t, ok)
	_, ok = tbl.RouteQueueLease(0)
	require.False(t, ok)
	var nilTbl *cluster.Table
	_, ok = nilTbl.RouteQueue(0)
	require.False(t, ok)
	_, ok = nilTbl.RouteQueueGroup(sampleScope)
	require.False(t, ok)
	_, ok = nilTbl.RouteQueueLease((uint64(tbl.QueueShardIDs[0]) << 44) | 1)
	require.False(t, ok)

	// Verify JSON round-trip and Clone preserve QueueShardIDs and QueueSlots.
	raw, err := tbl.MarshalBinary()
	require.NoError(t, err)
	decoded, err := cluster.DecodeTable(raw)
	require.NoError(t, err)
	require.NoError(t, decoded.ValidateInvariants())
	require.Equal(t, tbl.QueueShardIDs, decoded.QueueShardIDs)
	for slot := range uint16(cluster.SlotCount) {
		r1, ok1 := tbl.RouteQueue(slot)
		r2, ok2 := decoded.RouteQueue(slot)
		require.True(t, ok1)
		require.True(t, ok2)
		require.Equal(t, r1.ShardID, r2.ShardID)
	}

	cloned := tbl.Clone()
	require.Equal(t, tbl.QueueShardIDs, cloned.QueueShardIDs)
	cloned.QueueShardIDs[0] = 999
	require.NotEqual(t, tbl.QueueShardIDs[0], cloned.QueueShardIDs[0])

	t.Run("queue-only init honors ShardKindQueue and rejects invalid configs", func(t *testing.T) {
		qNodes := threeAZNodes()[:3]
		for i := range qNodes {
			qNodes[i].ShardKinds = cluster.NewShardKindSet(cluster.ShardKindQueue)
		}
		qTbl, err := cluster.NewTable().Apply(cluster.Command{
			Type:           cluster.CmdInit,
			Nodes:          qNodes,
			RF:             2,
			NumQueueShards: 4,
		})
		require.NoError(t, err)
		require.NoError(t, qTbl.ValidateInvariants())
		require.Len(t, qTbl.QueueShardIDs, 4)
		require.Empty(t, qTbl.RunShardIDs)
		require.Empty(t, qTbl.Epochs)

		// Negative NumQueueShards rejected.
		_, err = cluster.NewTable().Apply(cluster.Command{
			Type:           cluster.CmdInit,
			Nodes:          qNodes,
			RF:             2,
			NumQueueShards: -1,
		})
		require.ErrorIs(t, err, cluster.ErrInvalidCommand)

		// Too few queue-accepting nodes rejected.
		runOnlyNodes := threeAZNodes()[:3]
		for i := range runOnlyNodes {
			runOnlyNodes[i].ShardKinds = cluster.NewShardKindSet(cluster.ShardKindRun)
		}
		_, err = cluster.NewTable().Apply(cluster.Command{
			Type:           cluster.CmdInit,
			Nodes:          runOnlyNodes,
			RF:             2,
			NumQueueShards: 4,
		})
		require.ErrorIs(t, err, cluster.ErrInvalidCommand)
		require.ErrorContains(t, err, "accept queue shards")
	})
}

func TestQueueTableAddShards(t *testing.T) {
	t.Run("rejected once QueueShardIDs is non-empty from CmdInit", func(t *testing.T) {
		tbl, err := cluster.NewTable().Apply(cluster.Command{
			Type:           cluster.CmdInit,
			Nodes:          threeAZNodes(),
			RF:             2,
			NumQueueShards: 4,
		})
		require.NoError(t, err)

		_, err = tbl.Apply(cluster.Command{
			Type:      cluster.CmdAddShards,
			Count:     2,
			ShardKind: cluster.ShardKindQueue,
		})
		require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	})

	t.Run("allowed once when QueueShardIDs is empty and populates QueueSlots", func(t *testing.T) {
		tbl, err := cluster.NewTable().Apply(cluster.Command{
			Type:         cluster.CmdInit,
			Nodes:        threeAZNodes(),
			RF:           2,
			NumRunShards: 2,
		})
		require.NoError(t, err)
		require.Empty(t, tbl.QueueShardIDs)
		_, ok := tbl.RouteQueue(0)
		require.False(t, ok)

		// Initial queue creation via CmdAddShards succeeds and initializes QueueSlots.
		tbl, err = tbl.Apply(cluster.Command{
			Type:      cluster.CmdAddShards,
			Count:     4,
			ShardKind: cluster.ShardKindQueue,
		})
		require.NoError(t, err)
		require.NoError(t, tbl.ValidateInvariants())
		require.Len(t, tbl.QueueShardIDs, 4)

		counts := map[uint32]int{}
		for slot := range uint16(cluster.SlotCount) {
			row, found := tbl.RouteQueue(slot)
			require.True(t, found)
			require.Equal(t, cluster.ShardKindQueue, row.Kind)
			counts[row.ShardID]++
		}
		require.Len(t, counts, 4)
		for _, id := range tbl.QueueShardIDs {
			require.Equal(t, cluster.SlotCount/4, counts[id])
		}

		// Second CmdAddShards(ShardKindQueue) must be rejected.
		_, err = tbl.Apply(cluster.Command{
			Type:      cluster.CmdAddShards,
			Count:     1,
			ShardKind: cluster.ShardKindQueue,
		})
		require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	})

	t.Run("rejects queue shard ID at or above 1<<20", func(t *testing.T) {
		tbl, err := cluster.NewTable().Apply(cluster.Command{
			Type:         cluster.CmdInit,
			Nodes:        threeAZNodes(),
			RF:           2,
			NumRunShards: 1,
		})
		require.NoError(t, err)

		tbl.NextShardID = 1 << 20
		_, err = tbl.Apply(cluster.Command{
			Type:      cluster.CmdAddShards,
			Count:     1,
			ShardKind: cluster.ShardKindQueue,
		})
		require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	})
}

func TestQueueTableValidateInvariantsShardIDLimit(t *testing.T) {
	base, err := cluster.NewTable().Apply(cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	makeTableWithQueueID := func(id uint32) *cluster.Table {
		tbl := base.Clone()
		tbl.Shards[id] = cluster.ShardRow{
			ShardID:       id,
			Kind:          cluster.ShardKindQueue,
			Nonce:         100,
			Epoch:         1,
			Term:          1,
			Primary:       "n1",
			PrimaryBootID: "boot-1",
			Replicas:      []string{"n1", "n2"},
			InSync:        []string{"n1", "n2"},
		}
		tbl.QueueShardIDs = []uint32{id}
		tbl.QueueSlots = cluster.NewEvenSlotTable(tbl.QueueShardIDs)
		return tbl
	}

	// Maximum 20-bit shard ID (2^20 - 1) is valid.
	validMax := makeTableWithQueueID((1 << 20) - 1)
	require.NoError(t, validMax.ValidateInvariants())

	// 2^20 overflows the 20-bit LeaseToken prefix and must be rejected.
	overflow := makeTableWithQueueID(1 << 20)
	require.ErrorContains(t, overflow.ValidateInvariants(), "20-bit lease token limit")

	// Empty QueueShardIDs with populated QueueSlots must be rejected.
	danglingSlots := base.Clone()
	danglingSlots.QueueSlots = cluster.NewEvenSlotTable([]uint32{base.RunShardIDs[0]})
	require.ErrorContains(t, danglingSlots.ValidateInvariants(), "queue slot table")
}

func TestAllowLatencyShrinkIsolatesKVAndQueueShards(t *testing.T) {
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := cluster.NewTable().Apply(cluster.Command{
		Type:           cluster.CmdInit,
		Nodes:          threeAZNodes(),
		RF:             2,
		NumRunShards:   4,
		NumIdemShards:  4,
		NumKVShards:    4,
		NumQueueShards: 4,
	})
	require.NoError(t, err)

	// Circuit breaker trips at 25% of shards of the same kind (1 out of 4).
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		RF1CircuitBreakerRatio: 0.25,
	})
	now := clk.MonoNow()

	// Helper that puts the first shard in ids into RF=1 (only Primary in InSync).
	shrinkFirstToRF1 := func(t *cluster.Table, ids []uint32) *cluster.Table {
		next := t.Clone()
		sh := next.Shards[ids[0]]
		sh.InSync = []string{sh.Primary}
		next.Shards[ids[0]] = sh
		return next
	}
	followerOf := func(t *cluster.Table, id uint32) string {
		sh := t.Shards[id]
		for _, r := range sh.InSync {
			if r != sh.Primary {
				return r
			}
		}
		return ""
	}

	// Initially all kinds allow a latency shrink.
	require.True(t, ctrl.AllowLatencyShrink(tbl, tbl.RunShardIDs[1], followerOf(tbl, tbl.RunShardIDs[1]), now))
	require.True(t, ctrl.AllowLatencyShrink(tbl, tbl.IdemShardIDs[1], followerOf(tbl, tbl.IdemShardIDs[1]), now))
	require.True(t, ctrl.AllowLatencyShrink(tbl, tbl.KVShardIDs[1], followerOf(tbl, tbl.KVShardIDs[1]), now))
	require.True(t, ctrl.AllowLatencyShrink(tbl, tbl.QueueShardIDs[1], followerOf(tbl, tbl.QueueShardIDs[1]), now))

	// Put 1/4 Queue shards at RF=1: Queue shrinks are tripped, while KV/Run/Idem remain allowed.
	queueTripped := shrinkFirstToRF1(tbl, tbl.QueueShardIDs)
	require.False(t, ctrl.AllowLatencyShrink(queueTripped, queueTripped.QueueShardIDs[1], followerOf(queueTripped, queueTripped.QueueShardIDs[1]), now))
	require.True(t, ctrl.AllowLatencyShrink(queueTripped, queueTripped.KVShardIDs[1], followerOf(queueTripped, queueTripped.KVShardIDs[1]), now))
	require.True(t, ctrl.AllowLatencyShrink(queueTripped, queueTripped.RunShardIDs[1], followerOf(queueTripped, queueTripped.RunShardIDs[1]), now))
	require.True(t, ctrl.AllowLatencyShrink(queueTripped, queueTripped.IdemShardIDs[1], followerOf(queueTripped, queueTripped.IdemShardIDs[1]), now))

	// Put 1/4 KV shards at RF=1: KV shrinks are tripped, while Queue/Run/Idem remain allowed.
	kvTripped := shrinkFirstToRF1(tbl, tbl.KVShardIDs)
	require.False(t, ctrl.AllowLatencyShrink(kvTripped, kvTripped.KVShardIDs[1], followerOf(kvTripped, kvTripped.KVShardIDs[1]), now))
	require.True(t, ctrl.AllowLatencyShrink(kvTripped, kvTripped.QueueShardIDs[1], followerOf(kvTripped, kvTripped.QueueShardIDs[1]), now))
	require.True(t, ctrl.AllowLatencyShrink(kvTripped, kvTripped.RunShardIDs[1], followerOf(kvTripped, kvTripped.RunShardIDs[1]), now))
	require.True(t, ctrl.AllowLatencyShrink(kvTripped, kvTripped.IdemShardIDs[1], followerOf(kvTripped, kvTripped.IdemShardIDs[1]), now))

	// Put 1/4 Run shards at RF=1: Run shrinks are tripped, while KV and Queue remain allowed.
	runTripped := shrinkFirstToRF1(tbl, tbl.RunShardIDs)
	require.False(t, ctrl.AllowLatencyShrink(runTripped, runTripped.RunShardIDs[1], followerOf(runTripped, runTripped.RunShardIDs[1]), now))
	require.True(t, ctrl.AllowLatencyShrink(runTripped, runTripped.KVShardIDs[1], followerOf(runTripped, runTripped.KVShardIDs[1]), now))
	require.True(t, ctrl.AllowLatencyShrink(runTripped, runTripped.QueueShardIDs[1], followerOf(runTripped, runTripped.QueueShardIDs[1]), now))
}
