package topology_test

import (
	"encoding/binary"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

func TestQueueTableInitAndRouting(t *testing.T) {
	tbl, err := topology.NewTable().Apply(topology.Command{
		Type:           topology.CmdInit,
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
	for slot := range uint16(topology.SlotCount) {
		row, ok := tbl.RouteQueue(slot)
		require.True(t, ok)
		require.Equal(t, topology.ShardKindQueue, row.Kind)
		slotCounts[row.ShardID]++
	}
	require.Len(t, slotCounts, 4)
	for _, id := range tbl.QueueShardIDs {
		require.Equal(t, topology.SlotCount/4, slotCounts[id], "queue shard %d slot count", id)
	}

	// Verify QueueSlot and RouteQueueGroup determinism, spread, and zero allocations.
	groupCounts := map[uint32]int{}
	for i := range uint64(4000) {
		var scope [16]byte
		binary.LittleEndian.PutUint64(scope[:8], i)
		binary.LittleEndian.PutUint64(scope[8:], i*0x9e3779b97f4a7c15)

		slot := topology.QueueSlot(scope)
		require.Equal(t, topology.SlotOf(scope[:]), slot)
		require.Less(t, int(slot), topology.SlotCount)

		row1, ok1 := tbl.RouteQueueGroup(scope)
		row2, ok2 := tbl.RouteQueueGroup(scope)
		require.True(t, ok1)
		require.True(t, ok2)
		require.Equal(t, row1.ShardID, row2.ShardID)
		require.Equal(t, topology.ShardKindQueue, row1.Kind)
		groupCounts[row1.ShardID]++
	}
	require.Len(t, groupCounts, 4)
	for _, id := range tbl.QueueShardIDs {
		require.Greater(t, groupCounts[id], 500, "queue shard %d should receive groups", id)
	}

	var sampleScope [16]byte
	sampleScope[0] = 0x42
	slotAllocs := testing.AllocsPerRun(100, func() {
		_ = topology.QueueSlot(sampleScope)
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
		require.Equal(t, topology.ShardKindQueue, row.Kind)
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
	var nilTbl *topology.Table
	_, ok = nilTbl.RouteQueue(0)
	require.False(t, ok)
	_, ok = nilTbl.RouteQueueGroup(sampleScope)
	require.False(t, ok)
	_, ok = nilTbl.RouteQueueLease((uint64(tbl.QueueShardIDs[0]) << 44) | 1)
	require.False(t, ok)

	// Verify JSON round-trip and Clone preserve QueueShardIDs and QueueSlots.
	raw, err := tbl.MarshalBinary()
	require.NoError(t, err)
	decoded, err := topology.DecodeTable(raw)
	require.NoError(t, err)
	require.NoError(t, decoded.ValidateInvariants())
	require.Equal(t, tbl.QueueShardIDs, decoded.QueueShardIDs)
	for slot := range uint16(topology.SlotCount) {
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
			qNodes[i].ShardKinds = topology.NewShardKindSet(topology.ShardKindQueue)
		}
		qTbl, err := topology.NewTable().Apply(topology.Command{
			Type:           topology.CmdInit,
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
		_, err = topology.NewTable().Apply(topology.Command{
			Type:           topology.CmdInit,
			Nodes:          qNodes,
			RF:             2,
			NumQueueShards: -1,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)

		// Too few queue-accepting nodes rejected.
		runOnlyNodes := threeAZNodes()[:3]
		for i := range runOnlyNodes {
			runOnlyNodes[i].ShardKinds = topology.NewShardKindSet(topology.ShardKindRun)
		}
		_, err = topology.NewTable().Apply(topology.Command{
			Type:           topology.CmdInit,
			Nodes:          runOnlyNodes,
			RF:             2,
			NumQueueShards: 4,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)
		require.ErrorContains(t, err, "accept queue shards")
	})
}

func TestQueueTableAddShards(t *testing.T) {
	t.Run("rejected once QueueShardIDs is non-empty from CmdInit", func(t *testing.T) {
		tbl, err := topology.NewTable().Apply(topology.Command{
			Type:           topology.CmdInit,
			Nodes:          threeAZNodes(),
			RF:             2,
			NumQueueShards: 4,
		})
		require.NoError(t, err)

		_, err = tbl.Apply(topology.Command{
			Type:      topology.CmdAddShards,
			Count:     2,
			ShardKind: topology.ShardKindQueue,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)
	})

	t.Run("allowed once when QueueShardIDs is empty and populates QueueSlots", func(t *testing.T) {
		tbl, err := topology.NewTable().Apply(topology.Command{
			Type:         topology.CmdInit,
			Nodes:        threeAZNodes(),
			RF:           2,
			NumRunShards: 2,
		})
		require.NoError(t, err)
		require.Empty(t, tbl.QueueShardIDs)
		_, ok := tbl.RouteQueue(0)
		require.False(t, ok)

		// Initial queue creation via CmdAddShards succeeds and initializes QueueSlots.
		tbl, err = tbl.Apply(topology.Command{
			Type:      topology.CmdAddShards,
			Count:     4,
			ShardKind: topology.ShardKindQueue,
		})
		require.NoError(t, err)
		require.NoError(t, tbl.ValidateInvariants())
		require.Len(t, tbl.QueueShardIDs, 4)

		counts := map[uint32]int{}
		for slot := range uint16(topology.SlotCount) {
			row, found := tbl.RouteQueue(slot)
			require.True(t, found)
			require.Equal(t, topology.ShardKindQueue, row.Kind)
			counts[row.ShardID]++
		}
		require.Len(t, counts, 4)
		for _, id := range tbl.QueueShardIDs {
			require.Equal(t, topology.SlotCount/4, counts[id])
		}

		// Second CmdAddShards(ShardKindQueue) must be rejected.
		_, err = tbl.Apply(topology.Command{
			Type:      topology.CmdAddShards,
			Count:     1,
			ShardKind: topology.ShardKindQueue,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)
	})

	t.Run("rejects queue shard ID at or above 1<<20", func(t *testing.T) {
		tbl, err := topology.NewTable().Apply(topology.Command{
			Type:         topology.CmdInit,
			Nodes:        threeAZNodes(),
			RF:           2,
			NumRunShards: 1,
		})
		require.NoError(t, err)

		tbl.NextShardID = 1 << 20
		_, err = tbl.Apply(topology.Command{
			Type:      topology.CmdAddShards,
			Count:     1,
			ShardKind: topology.ShardKindQueue,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)
	})
}

func TestQueueTableValidateInvariantsShardIDLimit(t *testing.T) {
	base, err := topology.NewTable().Apply(topology.Command{
		Type:         topology.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	makeTableWithQueueID := func(id uint32) *topology.Table {
		tbl := base.Clone()
		tbl.Shards[id] = topology.ShardRow{
			ShardID:       id,
			Kind:          topology.ShardKindQueue,
			Nonce:         100,
			Epoch:         1,
			Term:          1,
			Primary:       "n1",
			PrimaryBootID: "boot-1",
			Replicas:      []string{"n1", "n2"},
			InSync:        []string{"n1", "n2"},
		}
		tbl.QueueShardIDs = []uint32{id}
		tbl.QueueSlots = topology.NewEvenSlotTable(tbl.QueueShardIDs)
		return tbl
	}

	// Maximum legacy 16-bit shard ID (2^16 - 1) is valid (keeps bits [63:60] disjoint from v2 tags).
	validMax := makeTableWithQueueID((1 << 16) - 1)
	require.NoError(t, validMax.ValidateInvariants())

	// 2^16 exceeds the legacy LeaseToken shard ID limit and must be rejected.
	overflow := makeTableWithQueueID(1 << 16)
	require.ErrorContains(t, overflow.ValidateInvariants(), "legacy lease token limit")

	// Empty QueueShardIDs with populated QueueSlots must be rejected.
	danglingSlots := base.Clone()
	danglingSlots.QueueSlots = topology.NewEvenSlotTable([]uint32{base.RunShardIDs[0]})
	require.ErrorContains(t, danglingSlots.ValidateInvariants(), "queue slot table")
}
