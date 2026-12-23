package topology

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

func partitionTestNodes() []NodeRow {
	return []NodeRow{
		{ID: "n1", Addr: "10.0.0.1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "10.0.0.2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "10.0.0.3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
}

func newPartitionTestTable(t *testing.T, numKVShards, kvPartitionCount int) *Table {
	t.Helper()
	tbl, err := NewTable().Apply(Command{
		Type:             CmdInit,
		Nodes:            partitionTestNodes(),
		RF:               2,
		NumRunShards:     1,
		NumKVShards:      numKVShards,
		KVPartitionCount: kvPartitionCount,
	})
	require.NoError(t, err)
	require.NoError(t, tbl.ValidateInvariants())
	return tbl
}

func testPartitionKVKey(t *testing.T, tenant byte, ns, k string) kvstore.Key {
	t.Helper()
	var tb [32]byte
	tb[0] = tenant
	key, err := kvstore.NewKey(tb, kvstore.KindValue, ns, k)
	require.NoError(t, err)
	return key
}

func TestPartitionInitAndRouting(t *testing.T) {
	t.Run("default_64_partitions_on_init", func(t *testing.T) {
		tbl := newPartitionTestTable(t, 4, 0)
		require.Len(t, tbl.KVShardIDs, 4)
		require.Len(t, tbl.Partitions, DefaultKVPartitionCount)

		// Each of the 4 KV groups owns exactly 16 contiguous partitions.
		totalOwned := 0
		for _, gid := range tbl.KVShardIDs {
			parts := tbl.PartitionsForGroup(gid)
			require.Len(t, parts, 16)
			totalOwned += len(parts)
			for i, p := range parts {
				require.Equal(t, ShardKindKV, p.Kind)
				require.Equal(t, gid, p.OwnerGroupID)
				require.Equal(t, partition.OwnershipEpoch(1), p.OwnershipEpoch)
				require.True(t, p.OwnerActivated)
				require.Nil(t, p.Migration)
				if i > 0 {
					require.Greater(t, p.PartitionID, parts[i-1].PartitionID)
				}
			}
		}
		require.Equal(t, DefaultKVPartitionCount, totalOwned)

		// Every slot routes identically through RouteKV and RouteKVPartition.
		for slot := range uint16(SlotCount) {
			shardViaSlots, ok := tbl.RouteKV(slot)
			require.True(t, ok)
			part, shardViaPart, ok := tbl.RouteKVPartition(slot)
			require.True(t, ok)
			require.Equal(t, shardViaSlots.ShardID, shardViaPart.ShardID)
			require.Equal(t, part.OwnerGroupID, shardViaPart.ShardID)
			require.Equal(t, ShardKindKV, part.Kind)
			require.Equal(t, partition.OwnershipEpoch(1), part.OwnershipEpoch)
		}

		// RouteKVKeyPartition matches RouteKVKey with zero heap allocations in steady state.
		k := testPartitionKVKey(t, 7, "ns", "alpha")
		sr1, ok := tbl.RouteKVKey(k)
		require.True(t, ok)
		pr, sr2, ok := tbl.RouteKVKeyPartition(k)
		require.True(t, ok)
		require.Equal(t, sr1.ShardID, sr2.ShardID)
		require.Equal(t, sr1.ShardID, pr.OwnerGroupID)
		require.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
			_, _, _ = tbl.RouteKVKeyPartition(k)
		}))
	})

	t.Run("negative_and_excess_kv_partition_count_rejected", func(t *testing.T) {
		_, err := NewTable().Apply(Command{
			Type:             CmdInit,
			Nodes:            partitionTestNodes(),
			RF:               2,
			NumKVShards:      2,
			KVPartitionCount: -5,
		})
		require.ErrorIs(t, err, ErrInvalidCommand)

		_, err = NewTable().Apply(Command{
			Type:             CmdInit,
			Nodes:            partitionTestNodes(),
			RF:               2,
			NumKVShards:      2,
			KVPartitionCount: SlotCount + 1,
		})
		require.ErrorIs(t, err, ErrInvalidCommand)
	})

	t.Run("default_scales_up_when_initial_kv_shards_exceed_64", func(t *testing.T) {
		tbl := newPartitionTestTable(t, 80, 0)
		require.Len(t, tbl.KVShardIDs, 80)
		require.Len(t, tbl.Partitions, 80)
		for _, gid := range tbl.KVShardIDs {
			require.Len(t, tbl.PartitionsForGroup(gid), 1, "every initial KV shard must own at least one partition")
		}
		seenShards := make(map[uint32]int, 80)
		for slot := range uint16(SlotCount) {
			sr, ok := tbl.RouteKV(slot)
			require.True(t, ok)
			seenShards[sr.ShardID]++
		}
		require.Len(t, seenShards, 80)
	})

	t.Run("first_add_shards_initializes_partitions_and_subsequent_add_preserves_them", func(t *testing.T) {
		noKV, err := NewTable().Apply(Command{
			Type:         CmdInit,
			Nodes:        partitionTestNodes(),
			RF:           2,
			NumRunShards: 1,
		})
		require.NoError(t, err)
		require.Empty(t, noKV.Partitions)
		require.True(t, noKV.KVSlotPartitions.IsZero())
		rawNoKV, err := noKV.MarshalBinary()
		require.NoError(t, err)
		require.NotContains(t, string(rawNoKV), `"kv_slot_partitions"`)
		require.NotContains(t, string(rawNoKV), `"partitions"`)

		// Reject negative and excessive KVPartitionCount on CmdAddShards.
		_, err = noKV.Apply(Command{
			Type:             CmdAddShards,
			Count:            2,
			ShardKind:        ShardKindKV,
			KVPartitionCount: -1,
		})
		require.ErrorIs(t, err, ErrInvalidCommand)

		_, err = noKV.Apply(Command{
			Type:             CmdAddShards,
			Count:            2,
			ShardKind:        ShardKindKV,
			KVPartitionCount: SlotCount + 1,
		})
		require.ErrorIs(t, err, ErrInvalidCommand)

		// First KV shard addition creates 16 logical partitions across 2 KV groups.
		withKV, err := noKV.Apply(Command{
			Type:             CmdAddShards,
			Count:            2,
			ShardKind:        ShardKindKV,
			KVPartitionCount: 16,
		})
		require.NoError(t, err)
		require.NoError(t, withKV.ValidateInvariants())
		require.Len(t, withKV.Partitions, 16)
		require.Len(t, withKV.KVShardIDs, 2)
		require.Len(t, withKV.PartitionsForGroup(withKV.KVShardIDs[0]), 8)
		require.Len(t, withKV.PartitionsForGroup(withKV.KVShardIDs[1]), 8)

		// Adding a 3rd KV shard keeps existing partition ownership and slots intact.
		moreKV, err := withKV.Apply(Command{
			Type:      CmdAddShards,
			Count:     1,
			ShardKind: ShardKindKV,
		})
		require.NoError(t, err)
		require.NoError(t, moreKV.ValidateInvariants())
		require.Len(t, moreKV.KVShardIDs, 3)
		require.Equal(t, withKV.KVSlotPartitions, moreKV.KVSlotPartitions)
		require.Equal(t, withKV.KVSlots, moreKV.KVSlots)
		require.Equal(t, withKV.Partitions, moreKV.Partitions)
		require.Empty(t, moreKV.PartitionsForGroup(moreKV.KVShardIDs[2]))
	})

	t.Run("init_kv_partitions_avoids_existing_non_kv_partition_ids", func(t *testing.T) {
		noKV, err := NewTable().Apply(Command{
			Type:           CmdInit,
			Nodes:          partitionTestNodes(),
			RF:             2,
			NumQueueShards: 1,
		})
		require.NoError(t, err)
		seeded := noKV.Clone()
		seeded.Partitions = map[partition.PartitionID]PartitionRow{
			1: {
				PartitionID:    1,
				Kind:           ShardKindQueue,
				OwnerGroupID:   seeded.QueueShardIDs[0],
				OwnershipEpoch: 1,
				OwnerActivated: true,
			},
			10: {
				PartitionID:    10,
				Kind:           ShardKindQueue,
				OwnerGroupID:   seeded.QueueShardIDs[0],
				OwnershipEpoch: 1,
				OwnerActivated: true,
			},
		}
		require.NoError(t, seeded.ValidateInvariants())

		withKV, err := seeded.Apply(Command{
			Type:             CmdAddShards,
			Count:            2,
			ShardKind:        ShardKindKV,
			KVPartitionCount: 4,
		})
		require.NoError(t, err)
		require.NoError(t, withKV.ValidateInvariants())
		require.Len(t, withKV.Partitions, 6)
		// Existing queue partitions preserved; KV partitions allocated cleanly above max existing ID (11..14).
		require.Equal(t, ShardKindQueue, withKV.Partitions[1].Kind)
		require.Equal(t, ShardKindQueue, withKV.Partitions[10].Kind)
		for pid := partition.PartitionID(11); pid <= 14; pid++ {
			p, ok := withKV.Partition(pid)
			require.True(t, ok)
			require.Equal(t, ShardKindKV, p.Kind)
		}
	})
}

func TestPartitionHappyPathSevenStepMove(t *testing.T) {
	tbl := newPartitionTestTable(t, 3, 12)
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	g1Parts := tbl.PartitionsForGroup(g1)
	require.NotEmpty(t, g1Parts)
	pid := g1Parts[0].PartitionID

	// Find a slot belonging to pid and a slot belonging to another partition.
	var movedSlot, untouchedSlot uint16
	var untouchedOwner uint32
	for s := range uint16(SlotCount) {
		p, _, ok := tbl.RouteKVPartition(s)
		require.True(t, ok)
		if p.PartitionID == pid {
			movedSlot = s
		} else {
			untouchedSlot = s
			untouchedOwner = p.OwnerGroupID
		}
	}

	// Step 1a: StartMigration G1 -> G2 at epoch 1.
	t1, err := tbl.Apply(Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)
	require.NoError(t, t1.ValidateInvariants())
	// Original table must be untouched.
	origRow, ok := tbl.Partition(pid)
	require.True(t, ok)
	require.Nil(t, origRow.Migration)

	row1, ok := t1.Partition(pid)
	require.True(t, ok)
	require.Equal(t, g1, row1.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(1), row1.OwnershipEpoch)
	require.True(t, row1.OwnerActivated)
	require.Equal(t, &PartitionMigration{
		SrcGroupID:    g1,
		TargetGroupID: g2,
		TargetGen:     1,
		FreezeSent:    false,
		Aborting:      false,
	}, row1.Migration)

	// Cannot publish before MarkFreezeSent.
	_, err = t1.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// Step 3a: MarkFreezeSent (durable cpFreezeSent) — must be idempotent and
	// requires non-zero ExpectedTargetGen.
	_, err = t1.Apply(Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	t2, err := t1.Apply(Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)
	require.NoError(t, t2.ValidateInvariants())
	row2, _ := t2.Partition(pid)
	require.True(t, row2.Migration.FreezeSent)

	t2Again, err := t2.Apply(Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)
	require.NoError(t, t2Again.ValidateInvariants())
	row2Again, _ := t2Again.Partition(pid)
	require.True(t, row2Again.Migration.FreezeSent)

	// PublishOwner rejects SnapSeq > FrozenAtSeq.
	_, err = t2Again.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		FrozenAtSeq:            10,
		SnapSeq:                11,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// Step 5: PublishOwner G1 -> G2 (epoch 1 -> 2, OwnerActivated = false, KVSlots updated,
	// FrozenAtSeq and SnapSeq persisted durably in CP).
	t3, err := t2Again.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		FrozenAtSeq:            42,
		SnapSeq:                30,
	})
	require.NoError(t, err)
	require.NoError(t, t3.ValidateInvariants())

	row3, _ := t3.Partition(pid)
	require.Equal(t, g2, row3.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row3.OwnershipEpoch)
	require.False(t, row3.OwnerActivated)
	require.Equal(t, &PartitionMigration{
		SrcGroupID:    g1,
		TargetGroupID: g2,
		TargetGen:     1,
		FreezeSent:    true,
		Aborting:      false,
		FrozenAtSeq:   42,
		SnapSeq:       30,
	}, row3.Migration)

	// Verify KVSlots and RouteKVPartition both switched to G2 for pid's slots,
	// while untouched slots did not move.
	srMoved, ok := t3.RouteKV(movedSlot)
	require.True(t, ok)
	require.Equal(t, g2, srMoved.ShardID)
	prMoved, srMoved2, ok := t3.RouteKVPartition(movedSlot)
	require.True(t, ok)
	require.Equal(t, pid, prMoved.PartitionID)
	require.Equal(t, g2, srMoved2.ShardID)
	require.Equal(t, partition.OwnershipEpoch(2), prMoved.OwnershipEpoch)
	require.False(t, prMoved.OwnerActivated)

	srUntouched, ok := t3.RouteKV(untouchedSlot)
	require.True(t, ok)
	require.Equal(t, untouchedOwner, srUntouched.ShardID)

	// SafeReclaim guard: CompleteMigration MUST be rejected while !OwnerActivated.
	_, err = t3.Apply(Command{
		Type:                   CmdPartitionCompleteMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 2,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// AckActivated rejects wrong group ID and stale epoch.
	_, err = t3.Apply(Command{
		Type:                   CmdPartitionAckActivated,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 2,
		GroupID:                g1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)
	_, err = t3.Apply(Command{
		Type:                   CmdPartitionAckActivated,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		GroupID:                g2,
	})
	require.ErrorIs(t, err, ErrEpochMismatch)
	require.ErrorIs(t, err, partition.ErrStaleOwnershipEpoch)

	// Step 6: AckActivated on G2 at epoch 2.
	t4, err := t3.Apply(Command{
		Type:                   CmdPartitionAckActivated,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 2,
		GroupID:                g2,
	})
	require.NoError(t, err)
	require.NoError(t, t4.ValidateInvariants())
	row4, _ := t4.Partition(pid)
	require.True(t, row4.OwnerActivated)
	require.NotNil(t, row4.Migration)

	// Duplicate AckActivated rejected.
	_, err = t4.Apply(Command{
		Type:                   CmdPartitionAckActivated,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 2,
		GroupID:                g2,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// Step 7: CompleteMigration clears Migration -> idle.
	t5, err := t4.Apply(Command{
		Type:                   CmdPartitionCompleteMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 2,
	})
	require.NoError(t, err)
	require.NoError(t, t5.ValidateInvariants())
	row5, _ := t5.Partition(pid)
	require.Equal(t, g2, row5.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row5.OwnershipEpoch)
	require.True(t, row5.OwnerActivated)
	require.Nil(t, row5.Migration)
}

func completeMove(t *testing.T, tbl *Table, pid partition.PartitionID, targetGroup uint32) *Table {
	t.Helper()
	row, ok := tbl.Partition(pid)
	require.True(t, ok)
	ep := row.OwnershipEpoch

	var err error
	tbl, err = tbl.Apply(Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: ep,
		TargetGroupID:          targetGroup,
	})
	require.NoError(t, err)
	gen := tbl.Partitions[pid].Migration.TargetGen

	tbl, err = tbl.Apply(Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: ep,
		ExpectedTargetGroupID:  targetGroup,
		ExpectedTargetGen:      gen,
	})
	require.NoError(t, err)

	tbl, err = tbl.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: ep,
		ExpectedTargetGroupID:  targetGroup,
		ExpectedTargetGen:      gen,
	})
	require.NoError(t, err)

	tbl, err = tbl.Apply(Command{
		Type:                   CmdPartitionAckActivated,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: ep + 1,
		GroupID:                targetGroup,
	})
	require.NoError(t, err)

	tbl, err = tbl.Apply(Command{
		Type:                   CmdPartitionCompleteMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: ep + 1,
	})
	require.NoError(t, err)
	require.NoError(t, tbl.ValidateInvariants())
	return tbl
}

func TestPartitionMultiHopBounceBackAndThreeGroupMove(t *testing.T) {
	t.Run("bounce_back_G1_to_G2_to_G1", func(t *testing.T) {
		tbl := newPartitionTestTable(t, 3, 12)
		g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
		pid := tbl.PartitionsForGroup(g1)[0].PartitionID

		tbl = completeMove(t, tbl, pid, g2)
		row, _ := tbl.Partition(pid)
		require.Equal(t, g2, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)

		tbl = completeMove(t, tbl, pid, g1)
		row, _ = tbl.Partition(pid)
		require.Equal(t, g1, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
		require.True(t, row.OwnerActivated)
		require.Nil(t, row.Migration)
	})

	t.Run("three_group_move_G1_to_G2_to_G3", func(t *testing.T) {
		tbl := newPartitionTestTable(t, 3, 12)
		g1, g2, g3 := tbl.KVShardIDs[0], tbl.KVShardIDs[1], tbl.KVShardIDs[2]
		pid := tbl.PartitionsForGroup(g1)[0].PartitionID

		tbl = completeMove(t, tbl, pid, g2)
		row, _ := tbl.Partition(pid)
		require.Equal(t, g2, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)

		tbl = completeMove(t, tbl, pid, g3)
		row, _ = tbl.Partition(pid)
		require.Equal(t, g3, row.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)

		// Verify all slots belonging to pid now route to g3.
		for s := range uint16(SlotCount) {
			p, sr, ok := tbl.RouteKVPartition(s)
			require.True(t, ok)
			if p.PartitionID == pid {
				require.Equal(t, g3, sr.ShardID)
				srLegacy, ok := tbl.RouteKV(s)
				require.True(t, ok)
				require.Equal(t, g3, srLegacy.ShardID)
			}
		}
	})
}

func TestPartitionCancelPreFreezeAndFreezeSentGuard(t *testing.T) {
	tbl := newPartitionTestTable(t, 3, 12)
	g1, g2, g3 := tbl.KVShardIDs[0], tbl.KVShardIDs[1], tbl.KVShardIDs[2]
	pid := tbl.PartitionsForGroup(g1)[0].PartitionID

	// Start migration G1 -> G2 at epoch 1.
	t1, err := tbl.Apply(Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)

	// AbortMigration before FreezeSent must fail (use CancelPreFreeze instead).
	_, err = t1.Apply(Command{
		Type:                   CmdPartitionAbortMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// CancelPreFreeze requires matching ExpectedTargetGroupID and non-zero ExpectedTargetGen.
	_, err = t1.Apply(Command{
		Type:                   CmdPartitionCancelPreFreeze,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g3,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	_, err = t1.Apply(Command{
		Type:                   CmdPartitionCancelPreFreeze,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// CancelPreFreeze succeeds at the same OwnershipEpoch.
	tCanceled, err := t1.Apply(Command{
		Type:                   CmdPartitionCancelPreFreeze,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)
	require.NoError(t, tCanceled.ValidateInvariants())
	require.Equal(t, uint64(1), tCanceled.NextTargetGen)
	row, _ := tCanceled.Partition(pid)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(1), row.OwnershipEpoch)
	require.Nil(t, row.Migration)

	// ZombiePublish after CancelPreFreeze is rejected.
	_, err = tCanceled.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// P2-6 same-target cancel-and-retry fencing: restarting G1 -> G2 at the SAME
	// epoch allocates strictly larger TargetGen=2 via Table.NextTargetGen so
	// stale gen=1 MarkFreezeSent, CancelPreFreeze, and PublishOwner all fail closed!
	tRetryG2, err := tCanceled.Apply(Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), tRetryG2.NextTargetGen)
	require.Equal(t, uint64(2), tRetryG2.Partitions[pid].Migration.TargetGen)

	_, err = tRetryG2.Apply(Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1, // stale gen=1!
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	_, err = tRetryG2.Apply(Command{
		Type:                   CmdPartitionCancelPreFreeze,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1, // stale gen=1!
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	tRetryG2Frozen, err := tRetryG2.Apply(Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      2,
	})
	require.NoError(t, err)

	_, err = tRetryG2Frozen.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1, // stale gen=1!
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	_, err = tRetryG2Frozen.Apply(Command{
		Type:                   CmdPartitionAbortMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1, // stale gen=1!
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// Same-epoch attempt fencing across different targets: start G1 -> G3 from tCanceled (gen=2).
	tG3, err := tCanceled.Apply(Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g3,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), tG3.Partitions[pid].Migration.TargetGen)

	_, err = tG3.Apply(Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	_, err = tG3.Apply(Command{
		Type:                   CmdPartitionCancelPreFreeze,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// MarkFreezeSent with matching target G3 and gen=2 succeeds.
	tFrozen, err := tG3.Apply(Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g3,
		ExpectedTargetGen:      2,
	})
	require.NoError(t, err)

	// Once FreezeSent is durable (cpFreezeSent = true), CancelPreFreeze at the
	// same epoch MUST be rejected (ClusterPartitionMove.tla).
	_, err = tFrozen.Apply(Command{
		Type:                   CmdPartitionCancelPreFreeze,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g3,
		ExpectedTargetGen:      2,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)
}

func TestPartitionAbortMigrationAndZombiePublishRejection(t *testing.T) {
	tbl := newPartitionTestTable(t, 3, 12)
	g1, g2, g3 := tbl.KVShardIDs[0], tbl.KVShardIDs[1], tbl.KVShardIDs[2]
	pid := tbl.PartitionsForGroup(g1)[0].PartitionID

	t1, err := tbl.Apply(Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)
	t2, err := t1.Apply(Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)

	// AbortMigration requires non-zero matching ExpectedTargetGen and rejects
	// mismatched ExpectedTargetGroupID when specified.
	_, err = t2.Apply(Command{
		Type:                   CmdPartitionAbortMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	_, err = t2.Apply(Command{
		Type:                   CmdPartitionAbortMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g3,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// AbortMigration bumps OwnershipEpoch (1 -> 2), clears TargetGroupID, sets Aborting = true.
	tAborted, err := t2.Apply(Command{
		Type:                   CmdPartitionAbortMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)
	require.NoError(t, tAborted.ValidateInvariants())

	row, _ := tAborted.Partition(pid)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
	require.True(t, row.OwnerActivated)
	require.Equal(t, &PartitionMigration{
		SrcGroupID:    g1,
		TargetGroupID: 0,
		TargetGen:     1,
		FreezeSent:    true,
		Aborting:      true,
	}, row.Migration)

	// Delayed ZombiePublish at old epoch 1 is fenced by OwnershipEpoch CAS!
	_, err = tAborted.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrEpochMismatch)
	require.ErrorIs(t, err, partition.ErrStaleOwnershipEpoch)

	// Even a publish at epoch 2 is rejected while aborting.
	_, err = tAborted.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 2,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// Other non-CompleteAbort commands are rejected while aborting.
	for _, bad := range []Command{
		{Type: CmdPartitionStartMigration, PartitionID: pid, ExpectedOwnershipEpoch: 2, TargetGroupID: g3},
		{Type: CmdPartitionMarkFreezeSent, PartitionID: pid, ExpectedOwnershipEpoch: 2, ExpectedTargetGroupID: g2},
		{Type: CmdPartitionCancelPreFreeze, PartitionID: pid, ExpectedOwnershipEpoch: 2, ExpectedTargetGroupID: g2},
		{Type: CmdPartitionAbortMigration, PartitionID: pid, ExpectedOwnershipEpoch: 2},
		{Type: CmdPartitionCompleteMigration, PartitionID: pid, ExpectedOwnershipEpoch: 2},
		{Type: CmdPartitionRecoverDeadDest, PartitionID: pid, ExpectedOwnershipEpoch: 2},
		{Type: CmdPartitionRetarget, PartitionID: pid, ExpectedOwnershipEpoch: 2, ExpectedTargetGroupID: g2, ExpectedTargetGen: 1, NewTargetGroupID: g3},
	} {
		_, err = tAborted.Apply(bad)
		require.ErrorIs(t, err, ErrInvalidCommand, "command %s must be rejected while aborting", bad.Type)
	}

	// CompleteAbort clears Migration at epoch 2.
	tIdle, err := tAborted.Apply(Command{
		Type:                   CmdPartitionCompleteAbort,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 2,
	})
	require.NoError(t, err)
	require.NoError(t, tIdle.ValidateInvariants())
	row, _ = tIdle.Partition(pid)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
	require.Nil(t, row.Migration)

	// Delayed ZombiePublish from epoch 1 is still fenced after returning to idle.
	_, err = tIdle.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrEpochMismatch)
	require.ErrorIs(t, err, partition.ErrStaleOwnershipEpoch)

	// Fresh migration G1 -> G3 succeeds cleanly from epoch 2 -> epoch 3.
	tMoved := completeMove(t, tIdle, pid, g3)
	row, _ = tMoved.Partition(pid)
	require.Equal(t, g3, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
}

func TestPartitionRetargetPostFreezeAndDoubleRetargetABAFencing(t *testing.T) {
	tbl := newPartitionTestTable(t, 3, 12)
	g1, g2, g3 := tbl.KVShardIDs[0], tbl.KVShardIDs[1], tbl.KVShardIDs[2]
	pid := tbl.PartitionsForGroup(g1)[0].PartitionID

	t1, err := tbl.Apply(Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)

	// P2-1: Pre-freeze Retarget MUST be rejected (pre-freeze uses CancelPreFreeze + StartMigration).
	_, err = t1.Apply(Command{
		Type:                   CmdPartitionRetarget,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		NewTargetGroupID:       g3,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	t2, err := t1.Apply(Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)

	// Invalid retargets are rejected (wrong ExpectedTargetGroupID, wrong ExpectedTargetGen,
	// same as source, same as current target, wrong kind, missing shard).
	_, err = t2.Apply(Command{
		Type:                   CmdPartitionRetarget,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g3, // mismatch
		ExpectedTargetGen:      1,
		NewTargetGroupID:       g3,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	_, err = t2.Apply(Command{
		Type:                   CmdPartitionRetarget,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      2, // wrong TargetGen
		NewTargetGroupID:       g3,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	_, err = t2.Apply(Command{
		Type:                   CmdPartitionRetarget,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		NewTargetGroupID:       g1, // same as source
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	_, err = t2.Apply(Command{
		Type:                   CmdPartitionRetarget,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		NewTargetGroupID:       g2, // same as current target
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	_, err = t2.Apply(Command{
		Type:                   CmdPartitionRetarget,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		NewTargetGroupID:       tbl.RunShardIDs[0], // wrong kind
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	_, err = t2.Apply(Command{
		Type:                   CmdPartitionRetarget,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		NewTargetGroupID:       9999, // missing shard
	})
	require.ErrorIs(t, err, ErrShardNotFound)

	// Retarget #1: G2 (gen=1) -> G3 (gen=2).
	t3, err := t2.Apply(Command{
		Type:                   CmdPartitionRetarget,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
		NewTargetGroupID:       g3,
	})
	require.NoError(t, err)
	require.NoError(t, t3.ValidateInvariants())

	row, _ := t3.Partition(pid)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(1), row.OwnershipEpoch)
	require.Equal(t, &PartitionMigration{
		SrcGroupID:    g1,
		TargetGroupID: g3,
		TargetGen:     2,
		FreezeSent:    true,
		Aborting:      false,
	}, row.Migration)

	// ZombiePublish prepared for old target G2 (gen=1) is rejected while target is G3.
	_, err = t3.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// P1-2 Double-retarget ABA regression: Retarget #2 switches G3 (gen=2) -> G2 (gen=3).
	t4, err := t3.Apply(Command{
		Type:                   CmdPartitionRetarget,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g3,
		ExpectedTargetGen:      2,
		NewTargetGroupID:       g2,
	})
	require.NoError(t, err)
	require.NoError(t, t4.ValidateInvariants())
	row, _ = t4.Partition(pid)
	require.Equal(t, g2, row.Migration.TargetGroupID)
	require.Equal(t, uint64(3), row.Migration.TargetGen)

	// Delayed ZombiePublish from gen=1 (for G2, same epoch=1, same TargetGroupID=G2!)
	// MUST fail closed because ExpectedTargetGen (1) != TargetGen (3)!
	_, err = t4.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// Omitting ExpectedTargetGen (= 0) also fails closed.
	_, err = t4.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// PublishOwner with current gen=3 succeeds.
	t5, err := t4.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      3,
	})
	require.NoError(t, err)
	require.NoError(t, t5.ValidateInvariants())
	row, _ = t5.Partition(pid)
	require.Equal(t, g2, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
	require.False(t, row.OwnerActivated)
}

func TestPartitionRecoverDeadDest(t *testing.T) {
	tbl := newPartitionTestTable(t, 3, 12)
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	pid := tbl.PartitionsForGroup(g1)[0].PartitionID

	var pidSlot uint16
	for s := range uint16(SlotCount) {
		p, _, ok := tbl.RouteKVPartition(s)
		require.True(t, ok)
		if p.PartitionID == pid {
			pidSlot = s
			break
		}
	}

	t1, err := tbl.Apply(Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)
	t2, err := t1.Apply(Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)

	// Mark G2's nodes degraded to verify PublishOwner performs NO live-health
	// peeking (ClusterPartitionMove.tla P1-2).
	g2Row, ok := t2.Shard(g2)
	require.True(t, ok)
	degradedTrue := true
	tDegraded := t2
	for _, nid := range g2Row.Replicas {
		tDegraded, err = tDegraded.Apply(Command{
			Type:     CmdSetNodeDegraded,
			NodeID:   nid,
			Degraded: &degradedTrue,
		})
		require.NoError(t, err)
	}

	// PublishOwner succeeds despite degraded destination replicas.
	tPub, err := tDegraded.Apply(Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 1,
		ExpectedTargetGroupID:  g2,
		ExpectedTargetGen:      1,
	})
	require.NoError(t, err)
	require.NoError(t, tPub.ValidateInvariants())
	sr, ok := tPub.RouteKV(pidSlot)
	require.True(t, ok)
	require.Equal(t, g2, sr.ShardID)

	// RecoverDeadDest before activation atomically rolls back to G1 at epoch 3
	// in Aborting phase and restores KVSlots back to G1.
	tRec, err := tPub.Apply(Command{
		Type:                   CmdPartitionRecoverDeadDest,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 2,
	})
	require.NoError(t, err)
	require.NoError(t, tRec.ValidateInvariants())

	row, _ := tRec.Partition(pid)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
	require.True(t, row.OwnerActivated)
	require.Equal(t, &PartitionMigration{
		SrcGroupID:    g1,
		TargetGroupID: 0,
		TargetGen:     1,
		FreezeSent:    true,
		Aborting:      true,
	}, row.Migration)

	sr, ok = tRec.RouteKV(pidSlot)
	require.True(t, ok)
	require.Equal(t, g1, sr.ShardID)
	pr, sr2, ok := tRec.RouteKVPartition(pidSlot)
	require.True(t, ok)
	require.Equal(t, g1, sr2.ShardID)
	require.Equal(t, partition.OwnershipEpoch(3), pr.OwnershipEpoch)

	// Stale late AckActivated from dead/reconnected G2 at epoch 2 is fenced!
	_, err = tRec.Apply(Command{
		Type:                   CmdPartitionAckActivated,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 2,
		GroupID:                g2,
	})
	require.ErrorIs(t, err, ErrEpochMismatch)
	require.ErrorIs(t, err, partition.ErrStaleOwnershipEpoch)

	// CompleteAbort finishes rollback after G1 unfreezes at epoch 3.
	tDone, err := tRec.Apply(Command{
		Type:                   CmdPartitionCompleteAbort,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 3,
	})
	require.NoError(t, err)
	require.NoError(t, tDone.ValidateInvariants())
	row, _ = tDone.Partition(pid)
	require.Equal(t, g1, row.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
	require.Nil(t, row.Migration)

	// Once OwnerActivated == true, RecoverDeadDest MUST be rejected!
	tAct, err := tPub.Apply(Command{
		Type:                   CmdPartitionAckActivated,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 2,
		GroupID:                g2,
	})
	require.NoError(t, err)
	_, err = tAct.Apply(Command{
		Type:                   CmdPartitionRecoverDeadDest,
		PartitionID:            pid,
		ExpectedOwnershipEpoch: 2,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)
}

func TestPartitionCloneAndRouteIsolationAndJSONFrameSize(t *testing.T) {
	const controlFrameBytes = 256 << 10

	t.Run("clone_and_route_deep_copy_isolation", func(t *testing.T) {
		tbl := newPartitionTestTable(t, 3, 16)
		g1, g2, g3 := tbl.KVShardIDs[0], tbl.KVShardIDs[1], tbl.KVShardIDs[2]
		pid := tbl.PartitionsForGroup(g1)[0].PartitionID

		// Find a key whose slot belongs to pid so we can test RouteKVKeyPartition aliasing too.
		var migKey kvstore.Key
		var migSlot uint16
		foundKey := false
		for i := range 10_000 {
			k := testPartitionKVKey(t, byte(i%251), "ns", fmt.Sprintf("k-%d", i))
			p, _, ok := tbl.RouteKVKeyPartition(k)
			require.True(t, ok)
			if p.PartitionID == pid {
				migKey = k
				migSlot = KVSlot(k)
				foundKey = true
				break
			}
		}
		require.True(t, foundKey)

		migrating, err := tbl.Apply(Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: 1,
			TargetGroupID:          g2,
		})
		require.NoError(t, err)

		// P1-1 regression: mutating Migration returned by RouteKVPartition / RouteKVKeyPartition
		// must NEVER mutate the immutable Table's PartitionMigration.
		routedPart, _, ok := migrating.RouteKVPartition(migSlot)
		require.True(t, ok)
		require.NotNil(t, routedPart.Migration)
		routedPart.Migration.TargetGroupID = g3
		routedPart.Migration.FreezeSent = true
		routedPart.Migration.Aborting = true
		require.Equal(t, g2, migrating.Partitions[pid].Migration.TargetGroupID)
		require.False(t, migrating.Partitions[pid].Migration.FreezeSent)
		require.False(t, migrating.Partitions[pid].Migration.Aborting)

		routedByKey, _, ok := migrating.RouteKVKeyPartition(migKey)
		require.True(t, ok)
		require.NotNil(t, routedByKey.Migration)
		routedByKey.Migration.TargetGroupID = g3
		routedByKey.Migration.TargetGen = 99
		require.Equal(t, g2, migrating.Partitions[pid].Migration.TargetGroupID)
		require.Equal(t, uint64(1), migrating.Partitions[pid].Migration.TargetGen)

		clone := migrating.Clone()
		require.Equal(t, migrating, clone)

		// Mutate clone's Migration pointer, map entries, and KVSlotPartitions.
		cloneRow := clone.Partitions[pid]
		cloneRow.Migration.TargetGroupID = g3
		cloneRow.Migration.FreezeSent = true
		cloneRow.Migration.Aborting = true
		clone.Partitions[pid] = cloneRow
		clone.Partitions[9999] = PartitionRow{PartitionID: 9999}
		clone.KVSlotPartitions.shards[0] = 9999

		// Original must be completely unaffected.
		origRow := migrating.Partitions[pid]
		require.Equal(t, g2, origRow.Migration.TargetGroupID)
		require.False(t, origRow.Migration.FreezeSent)
		require.False(t, origRow.Migration.Aborting)
		_, exists := migrating.Partitions[9999]
		require.False(t, exists)
		require.NotEqual(t, uint32(9999), migrating.KVSlotPartitions.shards[0])
		require.NoError(t, migrating.ValidateInvariants())

		// Partition() and PartitionsForGroup() also return defensive copies.
		got, ok := migrating.Partition(pid)
		require.True(t, ok)
		got.Migration.TargetGroupID = g3
		require.Equal(t, g2, migrating.Partitions[pid].Migration.TargetGroupID)

		for _, p := range migrating.PartitionsForGroup(g1) {
			if p.Migration != nil {
				p.Migration.FreezeSent = true
			}
		}
		require.False(t, migrating.Partitions[pid].Migration.FreezeSent)
	})

	t.Run("json_roundtrip_and_frame_size_64_and_256_partitions", func(t *testing.T) {
		for _, numParts := range []int{64, 256} {
			t.Run(fmt.Sprintf("partitions=%d", numParts), func(t *testing.T) {
				tbl := newPartitionTestTable(t, 4, numParts)
				g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
				pid := tbl.PartitionsForGroup(g1)[0].PartitionID

				// Put one partition into an active post-freeze migration so Migration JSON is exercised.
				tbl, err := tbl.Apply(Command{
					Type:                   CmdPartitionStartMigration,
					PartitionID:            pid,
					ExpectedOwnershipEpoch: 1,
					TargetGroupID:          g2,
				})
				require.NoError(t, err)
				tbl, err = tbl.Apply(Command{
					Type:                   CmdPartitionMarkFreezeSent,
					PartitionID:            pid,
					ExpectedOwnershipEpoch: 1,
					ExpectedTargetGroupID:  g2,
					ExpectedTargetGen:      1,
				})
				require.NoError(t, err)

				raw, err := tbl.MarshalBinary()
				require.NoError(t, err)
				slotPartBytes, err := json.Marshal(tbl.KVSlotPartitions)
				require.NoError(t, err)
				t.Logf("partitions=%d: table=%d bytes (kv_slot_partitions=%d bytes)", numParts, len(raw), len(slotPartBytes))
				require.Less(t, len(raw), controlFrameBytes)

				decoded, err := DecodeTable(raw)
				require.NoError(t, err)
				require.NoError(t, decoded.ValidateInvariants())
				require.Equal(t, tbl, decoded)
			})
		}
	})

	t.Run("worst_case_scattered_partitions_frame_size", func(t *testing.T) {
		for _, numParts := range []int{64, 256} {
			t.Run(fmt.Sprintf("scattered=%d", numParts), func(t *testing.T) {
				tbl := newPartitionTestTable(t, 4, numParts)
				groups := tbl.KVShardIDs

				// Scatter every partition round-robin across groups (maximizing KVSlots RLE
				// run fragmentation to numParts runs) and mark all partitions migrating.
				scattered := tbl.Clone()
				scattered.NextTargetGen = 2
				for i := range numParts {
					pid := partition.PartitionID(i + 1)
					owner := groups[i%len(groups)]
					target := groups[(i+1)%len(groups)]
					r := scattered.Partitions[pid]
					r.OwnerGroupID = owner
					r.OwnershipEpoch = 10
					r.Migration = &PartitionMigration{
						SrcGroupID:    owner,
						TargetGroupID: target,
						TargetGen:     2,
						FreezeSent:    true,
					}
					scattered.Partitions[pid] = r
					scattered.syncKVSlotsForPartition(pid, owner)
				}
				require.NoError(t, scattered.ValidateInvariants())

				raw, err := scattered.MarshalBinary()
				require.NoError(t, err)
				kvSlotsBytes, err := json.Marshal(scattered.KVSlots)
				require.NoError(t, err)
				t.Logf("scattered partitions=%d (all migrating): table=%d bytes (kv_slots=%d bytes)", numParts, len(raw), len(kvSlotsBytes))
				require.Less(t, len(raw), controlFrameBytes)

				decoded, err := DecodeTable(raw)
				require.NoError(t, err)
				require.Equal(t, scattered, decoded)
			})
		}
	})
}

func TestPartitionCommandErrorsDecodeValidationAndInvariants(t *testing.T) {
	base := newPartitionTestTable(t, 3, 12)
	g1, g2 := base.KVShardIDs[0], base.KVShardIDs[1]
	pid := base.PartitionsForGroup(g1)[0].PartitionID

	t.Run("command_error_cases_and_epoch_headroom", func(t *testing.T) {
		// Invalid partition ID 0.
		_, err := base.Apply(Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            0,
			ExpectedOwnershipEpoch: 1,
			TargetGroupID:          g2,
		})
		require.ErrorIs(t, err, ErrInvalidCommand)

		// Zero ExpectedOwnershipEpoch rejected unconditionally even for unknown partition (P3).
		_, err = base.Apply(Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            999,
			ExpectedOwnershipEpoch: 0,
			TargetGroupID:          g2,
		})
		require.ErrorIs(t, err, ErrEpochMismatch)
		require.ErrorIs(t, err, partition.ErrInvalidOwnershipEpoch)

		// Unknown partition ID with valid epoch.
		_, err = base.Apply(Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            999,
			ExpectedOwnershipEpoch: 1,
			TargetGroupID:          g2,
		})
		require.ErrorIs(t, err, ErrPartitionNotFound)

		// Wrong ExpectedOwnershipEpoch (future & zero).
		_, err = base.Apply(Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: 2,
			TargetGroupID:          g2,
		})
		require.ErrorIs(t, err, ErrEpochMismatch)
		require.ErrorIs(t, err, partition.ErrFutureOwnershipEpoch)

		_, err = base.Apply(Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: 0,
			TargetGroupID:          g2,
		})
		require.ErrorIs(t, err, ErrEpochMismatch)
		require.ErrorIs(t, err, partition.ErrInvalidOwnershipEpoch)

		// Target equals current owner.
		_, err = base.Apply(Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: 1,
			TargetGroupID:          g1,
		})
		require.ErrorIs(t, err, ErrInvalidCommand)

		// Target is wrong shard kind (run shard).
		_, err = base.Apply(Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: 1,
			TargetGroupID:          base.RunShardIDs[0],
		})
		require.ErrorIs(t, err, ErrInvalidCommand)

		// Target does not exist.
		_, err = base.Apply(Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: 1,
			TargetGroupID:          9999,
		})
		require.ErrorIs(t, err, ErrShardNotFound)

		// P2-2: StartMigration rejects OwnershipEpoch > math.MaxUint64-2 (must keep
		// headroom for both PublishOwner +1 and RecoverDeadDest +1), while math.MaxUint64-2
		// succeeds through full PublishOwner + RecoverDeadDest!
		for _, ep := range []partition.OwnershipEpoch{math.MaxUint64 - 1, math.MaxUint64} {
			nearMax := base.Clone()
			r := nearMax.Partitions[pid]
			r.OwnershipEpoch = ep
			nearMax.Partitions[pid] = r
			_, err = nearMax.Apply(Command{
				Type:                   CmdPartitionStartMigration,
				PartitionID:            pid,
				ExpectedOwnershipEpoch: ep,
				TargetGroupID:          g2,
			})
			require.ErrorIs(t, err, ErrInvalidCommand)
		}

		headroom := base.Clone()
		r := headroom.Partitions[pid]
		r.OwnershipEpoch = math.MaxUint64 - 2
		headroom.Partitions[pid] = r
		h1, err := headroom.Apply(Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: math.MaxUint64 - 2,
			TargetGroupID:          g2,
		})
		require.NoError(t, err)
		h2, err := h1.Apply(Command{
			Type:                   CmdPartitionMarkFreezeSent,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: math.MaxUint64 - 2,
			ExpectedTargetGroupID:  g2,
			ExpectedTargetGen:      1,
		})
		require.NoError(t, err)
		h3, err := h2.Apply(Command{
			Type:                   CmdPartitionPublishOwner,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: math.MaxUint64 - 2,
			ExpectedTargetGroupID:  g2,
			ExpectedTargetGen:      1,
		})
		require.NoError(t, err)
		h4, err := h3.Apply(Command{
			Type:                   CmdPartitionRecoverDeadDest,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: math.MaxUint64 - 1,
		})
		require.NoError(t, err)
		require.Equal(t, partition.OwnershipEpoch(math.MaxUint64), h4.Partitions[pid].OwnershipEpoch)

		// Defense-in-depth overflow guards on PublishOwner, AbortMigration, RecoverDeadDest, Retarget.
		maxEp := base.Clone()
		maxEp.NextTargetGen = math.MaxUint64
		r = maxEp.Partitions[pid]
		r.OwnershipEpoch = math.MaxUint64
		r.Migration = &PartitionMigration{SrcGroupID: g1, TargetGroupID: g2, TargetGen: math.MaxUint64, FreezeSent: true}
		maxEp.Partitions[pid] = r

		_, err = maxEp.Apply(Command{
			Type:                   CmdPartitionRetarget,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: math.MaxUint64,
			ExpectedTargetGroupID:  g2,
			ExpectedTargetGen:      math.MaxUint64,
			NewTargetGroupID:       base.KVShardIDs[2],
		})
		require.ErrorIs(t, err, ErrInvalidCommand)

		_, err = maxEp.Apply(Command{
			Type:                   CmdPartitionPublishOwner,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: math.MaxUint64,
			ExpectedTargetGroupID:  g2,
			ExpectedTargetGen:      math.MaxUint64,
		})
		require.ErrorIs(t, err, ErrInvalidCommand)

		_, err = maxEp.Apply(Command{
			Type:                   CmdPartitionAbortMigration,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: math.MaxUint64,
			ExpectedTargetGroupID:  g2,
			ExpectedTargetGen:      math.MaxUint64,
		})
		require.ErrorIs(t, err, ErrInvalidCommand)

		r.OwnerGroupID = g2
		r.OwnerActivated = false
		maxEp.Partitions[pid] = r
		_, err = maxEp.Apply(Command{
			Type:                   CmdPartitionRecoverDeadDest,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: math.MaxUint64,
		})
		require.ErrorIs(t, err, ErrInvalidCommand)
	})

	t.Run("validate_invariants_and_decode_table_reject_corrupted_partitions", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(*Table)
			errSub string
		}{
			{
				name: "map_key_mismatch",
				mutate: func(tbl *Table) {
					r := tbl.Partitions[pid]
					r.PartitionID = pid + 100
					tbl.Partitions[pid] = r
				},
				errSub: "partition map key",
			},
			{
				name: "zero_partition_id",
				mutate: func(tbl *Table) {
					tbl.Partitions[0] = PartitionRow{PartitionID: 0, Kind: ShardKindKV, OwnerGroupID: g1, OwnershipEpoch: 1, OwnerActivated: true}
				},
				errSub: "invalid PartitionID 0",
			},
			{
				name: "kv_partition_id_exceeds_uint32",
				mutate: func(tbl *Table) {
					big := partition.PartitionID(math.MaxUint32) + 1
					tbl.Partitions[big] = PartitionRow{PartitionID: big, Kind: ShardKindKV, OwnerGroupID: g1, OwnershipEpoch: 1, OwnerActivated: true}
				},
				errSub: "exceeds uint32 wire bound",
			},
			{
				name: "zero_ownership_epoch",
				mutate: func(tbl *Table) {
					r := tbl.Partitions[pid]
					r.OwnershipEpoch = 0
					tbl.Partitions[pid] = r
				},
				errSub: "invalid OwnershipEpoch 0",
			},
			{
				name: "owner_group_missing_or_wrong_kind",
				mutate: func(tbl *Table) {
					r := tbl.Partitions[pid]
					r.OwnerGroupID = tbl.RunShardIDs[0]
					tbl.Partitions[pid] = r
				},
				errSub: "owner group",
			},
			{
				name: "unactivated_without_migration",
				mutate: func(tbl *Table) {
					r := tbl.Partitions[pid]
					r.OwnerActivated = false
					tbl.Partitions[pid] = r
				},
				errSub: "unactivated without an active migration",
			},
			{
				name: "migration_zero_target_gen",
				mutate: func(tbl *Table) {
					tbl.NextTargetGen = 1
					r := tbl.Partitions[pid]
					r.Migration = &PartitionMigration{SrcGroupID: g1, TargetGroupID: g2, TargetGen: 0}
					tbl.Partitions[pid] = r
				},
				errSub: "invalid TargetGen 0",
			},
			{
				name: "migration_target_gen_exceeds_table_next_target_gen",
				mutate: func(tbl *Table) {
					tbl.NextTargetGen = 1
					r := tbl.Partitions[pid]
					r.Migration = &PartitionMigration{SrcGroupID: g1, TargetGroupID: g2, TargetGen: 2}
					tbl.Partitions[pid] = r
				},
				errSub: "exceeds table NextTargetGen",
			},
			{
				name: "migration_snap_seq_exceeds_frozen_at_seq",
				mutate: func(tbl *Table) {
					tbl.NextTargetGen = 1
					r := tbl.Partitions[pid]
					r.Migration = &PartitionMigration{SrcGroupID: g1, TargetGroupID: g2, TargetGen: 1, FreezeSent: true, FrozenAtSeq: 5, SnapSeq: 6}
					tbl.Partitions[pid] = r
				},
				errSub: "exceeds frozen_at_seq",
			},
			{
				name: "migration_target_equals_src",
				mutate: func(tbl *Table) {
					tbl.NextTargetGen = 1
					r := tbl.Partitions[pid]
					r.Migration = &PartitionMigration{SrcGroupID: g1, TargetGroupID: g1, TargetGen: 1}
					tbl.Partitions[pid] = r
				},
				errSub: "equals src group",
			},
			{
				name: "aborting_with_target",
				mutate: func(tbl *Table) {
					tbl.NextTargetGen = 1
					r := tbl.Partitions[pid]
					r.Migration = &PartitionMigration{SrcGroupID: g1, TargetGroupID: g2, TargetGen: 1, FreezeSent: true, Aborting: true}
					tbl.Partitions[pid] = r
				},
				errSub: "aborting migration has non-zero target",
			},
			{
				name: "aborting_without_freeze_sent",
				mutate: func(tbl *Table) {
					tbl.NextTargetGen = 1
					r := tbl.Partitions[pid]
					r.Migration = &PartitionMigration{SrcGroupID: g1, TargetGen: 1, FreezeSent: false, Aborting: true}
					tbl.Partitions[pid] = r
				},
				errSub: "FreezeSent=true",
			},
			{
				name: "aborting_unactivated",
				mutate: func(tbl *Table) {
					tbl.NextTargetGen = 1
					r := tbl.Partitions[pid]
					r.OwnerActivated = false
					r.Migration = &PartitionMigration{SrcGroupID: g1, TargetGen: 1, FreezeSent: true, Aborting: true}
					tbl.Partitions[pid] = r
				},
				errSub: "OwnerActivated=true",
			},
			{
				name: "published_without_freeze_sent",
				mutate: func(tbl *Table) {
					tbl.NextTargetGen = 1
					r := tbl.Partitions[pid]
					r.OwnerGroupID = g2
					r.OwnerActivated = false
					r.Migration = &PartitionMigration{SrcGroupID: g1, TargetGroupID: g2, TargetGen: 1, FreezeSent: false}
					tbl.Partitions[pid] = r
					tbl.syncKVSlotsForPartition(pid, g2)
				},
				errSub: "without FreezeSent",
			},
			{
				name: "kv_slots_inconsistent_with_partition_owner",
				mutate: func(tbl *Table) {
					for s, p := range tbl.KVSlotPartitions.shards {
						if partition.PartitionID(p) == pid {
							tbl.KVSlots.shards[s] = g2
							break
						}
					}
				},
				errSub: "expected partition",
			},
			{
				name: "kv_slot_partitions_missing_partition",
				mutate: func(tbl *Table) {
					tbl.KVSlotPartitions.shards[0] = 9999
				},
				errSub: "points at partition 9999",
			},
			{
				name: "kv_partitions_without_kv_slot_partitions",
				mutate: func(tbl *Table) {
					tbl.KVSlotPartitions = SlotTable{}
				},
				errSub: "kv_slot_partitions is empty",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tbl := base.Clone()
				tc.mutate(tbl)
				require.ErrorContains(t, tbl.ValidateInvariants(), tc.errSub)

				// P1-3: DecodeTable / Table.UnmarshalBinary must also reject every malformed
				// partition/slot payload fail-closed.
				raw, err := tbl.MarshalBinary()
				require.NoError(t, err)
				_, err = DecodeTable(raw)
				require.ErrorContains(t, err, tc.errSub)
			})
		}

		// Also verify raw JSON with omitted kv_slots when kv_slot_partitions is present fails DecodeTable.
		raw, err := base.MarshalBinary()
		require.NoError(t, err)
		noKVSlots := strings.Replace(string(raw), `"kv_slots":`, `"kv_slots_removed":`, 1)
		require.NotEqual(t, string(raw), noKVSlots)
		_, err = DecodeTable([]byte(noKVSlots))
		require.ErrorContains(t, err, "kv slot table has 0 slots")
	})

	t.Run("queue_shard_id_capped_at_legacy_lease_limit", func(t *testing.T) {
		tbl, err := NewTable().Apply(Command{
			Type:         CmdInit,
			Nodes:        partitionTestNodes(),
			RF:           2,
			NumRunShards: 1,
		})
		require.NoError(t, err)

		// MaxLegacyLeaseShardID (0xFFFF) succeeds.
		atMax := tbl.Clone()
		atMax.NextShardID = uint32(stqueue.MaxLegacyLeaseShardID)
		okTbl, err := atMax.Apply(Command{
			Type:      CmdAddShards,
			Count:     1,
			ShardKind: ShardKindQueue,
		})
		require.NoError(t, err)
		require.NoError(t, okTbl.ValidateInvariants())

		// MaxLegacyLeaseShardID + 1 is rejected fail-closed with ErrInvalidCommand.
		overMax := tbl.Clone()
		overMax.NextShardID = uint32(stqueue.MaxLegacyLeaseShardID) + 1
		_, err = overMax.Apply(Command{
			Type:      CmdAddShards,
			Count:     1,
			ShardKind: ShardKindQueue,
		})
		require.ErrorIs(t, err, ErrInvalidCommand)
	})
}

func TestTablePartitionQueueDefaultInit(t *testing.T) {
	t.Run("default_queue_partition_count_zero_creates_movable_partitions", func(t *testing.T) {
		tbl, err := NewTable().Apply(Command{
			Type:                CmdInit,
			Nodes:               partitionTestNodes(),
			RF:                  2,
			NumQueueShards:      4,
			QueuePartitionCount: 0,
		})
		require.NoError(t, err)
		require.NoError(t, tbl.ValidateInvariants())
		require.Len(t, tbl.QueueShardIDs, 4)
		require.Len(t, tbl.Partitions, 4)
		require.False(t, tbl.QueueSlotPartitions.IsZero())

		// Every queue shard owns exactly 1 movable logical partition.
		for _, gid := range tbl.QueueShardIDs {
			parts := tbl.PartitionsForGroup(gid)
			require.Len(t, parts, 1)
			require.Equal(t, ShardKindQueue, parts[0].Kind)
			require.Equal(t, gid, parts[0].OwnerGroupID)
			require.Equal(t, partition.OwnershipEpoch(1), parts[0].OwnershipEpoch)
			require.True(t, parts[0].OwnerActivated)
		}

		// Every slot routes identically through RouteQueue and RouteQueuePartition.
		for slot := range uint16(SlotCount) {
			sr, ok := tbl.RouteQueue(slot)
			require.True(t, ok)
			pr, sr2, ok := tbl.RouteQueuePartition(slot)
			require.True(t, ok)
			require.Equal(t, sr.ShardID, sr2.ShardID)
			require.Equal(t, pr.OwnerGroupID, sr.ShardID)
			require.Equal(t, ShardKindQueue, pr.Kind)
		}

		// Verify a default-initialized queue partition can start a live migration.
		g1, g2 := tbl.QueueShardIDs[0], tbl.QueueShardIDs[1]
		pid := tbl.PartitionsForGroup(g1)[0].PartitionID
		migrating, err := tbl.Apply(Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            pid,
			ExpectedOwnershipEpoch: 1,
			TargetGroupID:          g2,
		})
		require.NoError(t, err)
		require.NoError(t, migrating.ValidateInvariants())
		row, ok := migrating.Partition(pid)
		require.True(t, ok)
		require.NotNil(t, row.Migration)
		require.Equal(t, g1, row.Migration.SrcGroupID)
		require.Equal(t, g2, row.Migration.TargetGroupID)
	})

	t.Run("coexists_with_kv_partitions_with_disjoint_ids", func(t *testing.T) {
		tbl, err := NewTable().Apply(Command{
			Type:                CmdInit,
			Nodes:               partitionTestNodes(),
			RF:                  2,
			NumKVShards:         2,
			KVPartitionCount:    8,
			NumQueueShards:      3,
			QueuePartitionCount: 0,
		})
		require.NoError(t, err)
		require.NoError(t, tbl.ValidateInvariants())
		require.Len(t, tbl.Partitions, 11)

		var kvCount, qCount int
		for _, p := range tbl.Partitions {
			switch p.Kind {
			case ShardKindKV:
				kvCount++
			case ShardKindQueue:
				qCount++
			}
		}
		require.Equal(t, 8, kvCount)
		require.Equal(t, 3, qCount)
	})

	t.Run("add_shards_queue_with_zero_partition_count_initializes_partitions", func(t *testing.T) {
		base, err := NewTable().Apply(Command{
			Type:         CmdInit,
			Nodes:        partitionTestNodes(),
			RF:           2,
			NumRunShards: 1,
		})
		require.NoError(t, err)
		require.Empty(t, base.Partitions)
		require.True(t, base.QueueSlotPartitions.IsZero())

		withQueue, err := base.Apply(Command{
			Type:                CmdAddShards,
			Count:               2,
			ShardKind:           ShardKindQueue,
			QueuePartitionCount: 0,
		})
		require.NoError(t, err)
		require.NoError(t, withQueue.ValidateInvariants())
		require.Len(t, withQueue.QueueShardIDs, 2)
		require.Len(t, withQueue.Partitions, 2)
		require.False(t, withQueue.QueueSlotPartitions.IsZero())
	})

	t.Run("invalid_queue_partition_counts_rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			req  int
		}{
			{name: "negative", req: -1},
			{name: "below_shard_count", req: 2},
			{name: "above_slot_count", req: SlotCount + 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := NewTable().Apply(Command{
					Type:                CmdInit,
					Nodes:               partitionTestNodes(),
					RF:                  2,
					NumQueueShards:      4,
					QueuePartitionCount: tc.req,
				})
				require.ErrorIs(t, err, ErrInvalidCommand)
			})
		}
	})
}
