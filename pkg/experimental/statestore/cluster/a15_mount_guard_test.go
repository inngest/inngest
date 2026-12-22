package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

// TestA15MountQueueGroupSkipsDefaultPartitionWhenNeedsCatchup verifies that
// mountQueueGroup with curTbl == nil does NOT recreate the default partition
// when the opened QueueGroup is in NeedsCatchup (e.g., reopening with a
// durable install.inprogress marker).
func TestA15MountQueueGroupSkipsDefaultPartitionWhenNeedsCatchup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_700_000, 0))
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "coord-1",
		LeaderAddr: "coord-1:9000",
		LeaseTTL:   time.Hour,
		MaxDrift:   50 * time.Millisecond,
	})
	mt := NewMemTransport(clk)
	_, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          []NodeRow{{ID: "a15-n1", Addr: "a15-n1:9000", AZ: "az-a", BootID: "b1", Voter: true}},
		RF:             1,
		NumQueueShards: 1,
		LeaseTTLMS:     time.Hour.Milliseconds(),
		MaxDriftMS:     (50 * time.Millisecond).Milliseconds(),
	})
	require.NoError(t, err)

	node, err := NewNode(NodeConfig{
		NodeID:      "a15-n1",
		Addr:        "a15-n1:9000",
		AZ:          "az-a",
		BootID:      "b1",
		Clock:       clk,
		Coordinator: coord,
		Transport:   mt.Client("a15-n1:9000"),
		WALFS:       sim.NewSimFS(sim.NewRand(9701)),
		ShardFSFactory: func(shardID uint32, _ ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
			s := uint64(9701) + uint64(shardID)*19
			return sim.NewSimFS(sim.NewRand(s + 1)), sim.NewSimFS(sim.NewRand(s + 2)), sim.NewSimFS(sim.NewRand(s + 3)), nil
		},
		ReportInterval:              24 * time.Hour,
		KVCommitPersistInterval:     24 * time.Hour,
		KVSweepInterval:             24 * time.Hour,
		QueueLeaderInterval:         24 * time.Hour,
		QueueMaintInterval:          24 * time.Hour,
		RunMaintInterval:            -1,
		KeyTTL:                      24 * time.Hour,
		KVCacheBytes:                32 << 20,
		KVMinBlockCacheBytes:        4 << 20,
		KVMemTableBytes:             2 << 20,
		QueueV2:                     true,
		QueueUseMemCold:             true,
		QueueUseMemColdIndex:        true,
		QueueColdIndexMemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = node.Close() }()

	// Clear the node's cached routing table and coordinator reference so
	// n.currentTable() == nil inside mountQueueGroup.
	node.coord = nil
	node.tablePtr.Store(nil)
	require.Nil(t, node.currentTable())

	// Case 1: coldFS carries install.inprogress -> OpenQueueGroup latches NeedsCatchup.
	// mountQueueGroup MUST NOT recreate the default partition.
	catchupColdFS := sim.NewSimFS(sim.NewRand(9710))
	require.NoError(t, installmarker.Write(catchupColdFS))
	srCatchup := ShardRow{
		ShardID:  701,
		Kind:     ShardKindQueue,
		Primary:  "a15-n1",
		Replicas: []string{"a15-n1"},
		InSync:   []string{"a15-n1"},
		Term:     1,
		Epoch:    1,
	}
	msCatchup := &mountedShard{shardID: srCatchup.ShardID, kind: ShardKindQueue}
	repCfgCatchup := &ReplicaConfig{}
	require.NoError(t, node.mountQueueGroup(srCatchup, catchupColdFS, msCatchup, repCfgCatchup, true))
	t.Cleanup(func() { _ = msCatchup.queueGroup.Close() })

	require.True(t, msCatchup.queueGroup.NeedsCatchup(), "durable install marker must latch NeedsCatchup")
	require.Empty(t, msCatchup.queueGroup.sortedPartitionsSnapshot(),
		"mountQueueGroup must not create default partition while NeedsCatchup is true")

	// Case 2: Clean coldFS (NeedsCatchup == false) with curTbl == nil still creates the default partition.
	cleanColdFS := sim.NewSimFS(sim.NewRand(9720))
	srClean := ShardRow{
		ShardID:  702,
		Kind:     ShardKindQueue,
		Primary:  "a15-n1",
		Replicas: []string{"a15-n1"},
		InSync:   []string{"a15-n1"},
		Term:     1,
		Epoch:    1,
	}
	msClean := &mountedShard{shardID: srClean.ShardID, kind: ShardKindQueue}
	repCfgClean := &ReplicaConfig{}
	require.NoError(t, node.mountQueueGroup(srClean, cleanColdFS, msClean, repCfgClean, true))
	t.Cleanup(func() { _ = msClean.queueGroup.Close() })

	require.False(t, msClean.queueGroup.NeedsCatchup())
	defaultID := defaultQueuePartitionIDForGroup(srClean.ShardID)
	require.NotNil(t, msClean.queueGroup.partition(defaultID),
		"mountQueueGroup should still create default partition when curTbl == nil and NeedsCatchup == false")
}

// TestA15KVGroupGuardsSkipPartitionMutationWhenNeedsCatchup verifies that
// KVGroup.SyncPartitionsFromTable and KVGroup.Table do not lazily create or
// mutate partitions while NeedsCatchup (or Installing) is active.
func TestA15KVGroupGuardsSkipPartitionMutationWhenNeedsCatchup(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_800_000, 0))
	const groupID uint32 = 710

	g, _, _ := openTestKVGroupPair(t, groupID, true, true, clk)

	// Transition into NeedsCatchup == true with Installing == false, Wiping == false
	// via WipeForInstall -> AbortSnapshotInstall.
	require.NoError(t, g.WipeForInstall())
	// While Installing() is true, Table() must return nil and not create a partition.
	require.True(t, g.rt.Installing())
	require.Nil(t, g.Table(), "Table() must return nil while Installing")
	require.Empty(t, g.sortedPartitionsSnapshot(), "Table() must not lazily create default partition while Installing")

	g.AbortSnapshotInstall()
	require.True(t, g.NeedsCatchup())
	require.False(t, g.rt.Installing())
	require.False(t, g.rt.Wiping())
	require.Empty(t, g.sortedPartitionsSnapshot())

	// Table() while NeedsCatchup == true must return nil and not create the default partition.
	require.Nil(t, g.Table(), "Table() must return nil while NeedsCatchup")
	require.Empty(t, g.sortedPartitionsSnapshot(), "Table() must not lazily create default partition while NeedsCatchup")

	// SyncPartitionsFromTable with explicit partitions must be a no-op while NeedsCatchup == true.
	explicitTbl := makeKVGroupTestTable(groupID, partition.PartitionID(1), partition.PartitionID(2))
	require.NoError(t, g.SyncPartitionsFromTable(explicitTbl))
	require.Empty(t, g.sortedPartitionsSnapshot(),
		"SyncPartitionsFromTable(explicit) must not create partitions while NeedsCatchup")

	// SyncPartitionsFromTable with a legacy table (empty Partitions map) must also be a no-op.
	legacyTbl := makeKVGroupTestTable(groupID)
	legacyTbl.Partitions = nil
	require.NoError(t, g.SyncPartitionsFromTable(legacyTbl))
	require.Empty(t, g.sortedPartitionsSnapshot(),
		"SyncPartitionsFromTable(legacy) must not create default partition while NeedsCatchup")
}
