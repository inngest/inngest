package topology_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func makeULID(ms uint64, seq uint64) ulid.ULID {
	var id ulid.ULID
	_ = id.SetTime(ms)
	binary.BigEndian.PutUint64(id[6:14], seq)
	binary.BigEndian.PutUint16(id[14:16], uint16(seq))
	return id
}

func threeAZNodes() []topology.NodeRow {
	return []topology.NodeRow{
		{ID: "n1", Addr: "10.0.1.1:7000", AZ: "az-a", BootID: "boot-1", Voter: true},
		{ID: "n2", Addr: "10.0.2.1:7000", AZ: "az-b", BootID: "boot-2", Voter: true},
		{ID: "n3", Addr: "10.0.3.1:7000", AZ: "az-c", BootID: "boot-3", Voter: true},
		{ID: "n4", Addr: "10.0.1.2:7000", AZ: "az-a", BootID: "boot-4"},
		{ID: "n5", Addr: "10.0.2.2:7000", AZ: "az-b", BootID: "boot-5"},
		{ID: "n6", Addr: "10.0.3.2:7000", AZ: "az-c", BootID: "boot-6"},
	}
}

func TestCmdInitCrossAZPlacement(t *testing.T) {
	for _, rf := range []int{2, 3} {
		t.Run("RF="+string(rune('0'+rf)), func(t *testing.T) {
			base := topology.NewTable()
			cmd := topology.Command{
				Type:          topology.CmdInit,
				Nodes:         threeAZNodes(),
				RF:            rf,
				NumRunShards:  18,
				NumIdemShards: 6,
			}

			tbl, err := base.Apply(cmd)
			require.NoError(t, err)
			require.Equal(t, uint64(1), tbl.Version)
			require.Equal(t, uint64(0), base.Version, "Apply must not mutate receiver")
			require.Equal(t, rf, tbl.RF)
			require.Len(t, tbl.RunShardIDs, 18)
			require.Len(t, tbl.IdemShardIDs, 6)
			require.Len(t, tbl.Epochs, 1)
			require.Equal(t, int64(0), tbl.Epochs[0].StartMS)

			// Verify determinism by replaying the exact same command.
			tbl2, err := topology.NewTable().Apply(cmd)
			require.NoError(t, err)
			b1, err := tbl.MarshalBinary()
			require.NoError(t, err)
			b2, err := tbl2.MarshalBinary()
			require.NoError(t, err)
			require.True(t, bytes.Equal(b1, b2), "identical commands must produce byte-identical tables")

			// Verify cross-AZ distinctness and balanced primary/replica counts.
			runPrimaryCounts := map[string]int{}
			runReplicaCounts := map[string]int{}
			for _, id := range tbl.RunShardIDs {
				s, ok := tbl.Shard(id)
				require.True(t, ok)
				require.Equal(t, topology.ShardKindRun, s.Kind)
				require.Len(t, s.Replicas, rf)
				require.Len(t, s.InSync, rf)
				require.Equal(t, uint64(1), s.Epoch)
				require.Equal(t, uint64(1), s.Term)
				require.Equal(t, uint64(0), s.MinCommittedTerm)

				seenAZ := map[string]bool{}
				for _, r := range s.Replicas {
					node, ok := tbl.Node(r)
					require.True(t, ok)
					require.False(t, seenAZ[node.AZ], "shard %d placed two replicas in AZ %s", id, node.AZ)
					seenAZ[node.AZ] = true
					runReplicaCounts[r]++
				}
				runPrimaryCounts[s.Primary]++
			}
			for _, n := range threeAZNodes() {
				require.Equal(t, 3, runPrimaryCounts[n.ID], "expected 3 run primaries on %s", n.ID)
				require.Equal(t, 3*rf, runReplicaCounts[n.ID], "expected %d run replicas on %s", 3*rf, n.ID)
			}

			// Verify idem shards also span distinct AZs.
			for _, id := range tbl.IdemShardIDs {
				s, ok := tbl.Shard(id)
				require.True(t, ok)
				require.Equal(t, topology.ShardKindIdem, s.Kind)
				seenAZ := map[string]bool{}
				for _, r := range s.Replicas {
					node, _ := tbl.Node(r)
					require.False(t, seenAZ[node.AZ])
					seenAZ[node.AZ] = true
				}
			}
		})
	}
}

func TestCmdRegisterNodePreservesShardsOnRestart(t *testing.T) {
	tbl, err := topology.NewTable().Apply(topology.Command{
		Type:         topology.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           2,
		NumRunShards: 4,
	})
	require.NoError(t, err)

	// Advance MinCommittedTerm on shard 1 via CmdConfirmTermBarrier.
	s1, ok := tbl.Shard(tbl.RunShardIDs[0])
	require.True(t, ok)
	tbl, err = tbl.Apply(topology.Command{
		Type:           topology.CmdConfirmTermBarrier,
		ShardID:        s1.ShardID,
		ExpectedEpoch:  s1.Epoch,
		ExpectedTerm:   s1.Term,
		NodeID:         s1.Primary,
		ProposerNodeID: s1.Primary,
		ProposerBootID: s1.PrimaryBootID,
		Term:           s1.Term,
	})
	require.NoError(t, err)

	before, _ := tbl.Shard(s1.ShardID)
	require.Equal(t, uint64(1), before.MinCommittedTerm)

	// Re-register the primary node with a brand-new BootID (simulating restart).
	// CmdRegisterNode preserves Replicas, InSync, Term, MinCommittedTerm, and
	// PrimaryBootID so a rebooted primary cannot reopen at a stale term.
	tbl, err = tbl.Apply(topology.Command{
		Type: topology.CmdRegisterNode,
		Node: topology.NodeRow{
			ID:     s1.Primary,
			Addr:   "10.0.1.99:7000",
			AZ:     "az-a",
			BootID: "boot-restarted-99",
			Voter:  true,
		},
	})
	require.NoError(t, err)

	node, ok := tbl.Node(s1.Primary)
	require.True(t, ok)
	require.Equal(t, "boot-restarted-99", node.BootID)
	require.Equal(t, before.PrimaryBootID, node.PrevBootID)
	require.Equal(t, "10.0.1.99:7000", node.Addr)
	require.False(t, node.Removed)

	after, _ := tbl.Shard(s1.ShardID)
	require.Equal(t, before.Replicas, after.Replicas)
	require.Equal(t, before.InSync, after.InSync)
	require.Equal(t, before.MinCommittedTerm, after.MinCommittedTerm)
	require.Equal(t, before.Primary, after.Primary)
	require.Equal(t, before.PrimaryBootID, after.PrimaryBootID)
	require.Equal(t, before.Term, after.Term)
	require.Equal(t, before.Epoch, after.Epoch)

	// Re-registering the second InSync member as well (simulating dual crash)
	// preserves both nodes in InSync with their durable WAL state.
	otherNode := after.InSync[1]
	if otherNode == s1.Primary {
		otherNode = after.InSync[0]
	}
	tbl, err = tbl.Apply(topology.Command{
		Type: topology.CmdRegisterNode,
		Node: topology.NodeRow{
			ID:     otherNode,
			BootID: "boot-other-restarted",
		},
	})
	require.NoError(t, err)
	afterBoth, _ := tbl.Shard(s1.ShardID)
	require.Equal(t, after.Replicas, afterBoth.Replicas)
	require.Equal(t, after.InSync, afterBoth.InSync)
	require.Equal(t, after.Term, afterBoth.Term)
	require.Equal(t, after.MinCommittedTerm, afterBoth.MinCommittedTerm)
}

func TestRouteRunEpochsClockSkewAndAddShards(t *testing.T) {
	tbl, err := topology.NewTable().Apply(topology.Command{
		Type:          topology.CmdInit,
		Nodes:         threeAZNodes()[:3],
		RF:            2,
		NumRunShards:  4,
		NumIdemShards: 4,
	})
	require.NoError(t, err)

	// Register a 4th node and allocate 2 new run shards for zero-migration scale-out.
	tbl, err = tbl.Apply(topology.Command{
		Type: topology.CmdRegisterNode,
		Node: topology.NodeRow{ID: "n4", Addr: "10.0.1.2:7000", AZ: "az-a", BootID: "boot-4"},
	})
	require.NoError(t, err)
	tbl, err = tbl.Apply(topology.Command{
		Type:  topology.CmdAddShards,
		Count: 2,
	})
	require.NoError(t, err)
	require.Len(t, tbl.RunShardIDs, 6)

	leaderNowMS := int64(1_700_000_000_000)

	// Clock-skew guard on CmdAddEpoch: StartMS < leaderNowMS + 60s must fail.
	_, err = tbl.Apply(topology.Command{
		Type:        topology.CmdAddEpoch,
		StartMS:     leaderNowMS + 30_000,
		LeaderNowMS: leaderNowMS,
		EpochShards: []topology.WeightedShard{
			{ShardID: tbl.RunShardIDs[4], Weight: 100},
			{ShardID: tbl.RunShardIDs[5], Weight: 300},
		},
	})
	require.ErrorIs(t, err, topology.ErrClockSkewTooHigh)

	// Adding epoch at leaderNowMS + 60s succeeds.
	epoch2Start := leaderNowMS + topology.MinEpochLeadMS
	tbl, err = tbl.Apply(topology.Command{
		Type:        topology.CmdAddEpoch,
		StartMS:     epoch2Start,
		LeaderNowMS: leaderNowMS,
		EpochShards: []topology.WeightedShard{
			{ShardID: tbl.RunShardIDs[4], Weight: 100},
			{ShardID: tbl.RunShardIDs[5], Weight: 300},
		},
	})
	require.NoError(t, err)
	require.Len(t, tbl.Epochs, 2)

	// Legacy ULID before epoch 2 routes to epoch 1 (StartMS = 0).
	legacyID := makeULID(uint64(epoch2Start-1), 42)
	shard, ep, ok := tbl.RouteRun(legacyID)
	require.True(t, ok)
	require.Equal(t, uint64(1), ep.EpochID)
	require.Contains(t, tbl.RunShardIDs[:4], shard.ShardID)

	// Exact boundary ULID at epoch2Start routes to epoch 2.
	boundaryID := makeULID(uint64(epoch2Start), 42)
	shard, ep, ok = tbl.RouteRun(boundaryID)
	require.True(t, ok)
	require.Equal(t, uint64(2), ep.EpochID)
	require.Contains(t, tbl.RunShardIDs[4:], shard.ShardID)

	// Check weighted distribution in epoch 2 (100 vs 300 => ~25% / ~75%).
	counts := map[uint32]int{}
	const samples = 4000
	for i := range samples {
		id := makeULID(uint64(epoch2Start+1000), uint64(i+1))
		s, e, found := tbl.RouteRun(id)
		require.True(t, found)
		require.Equal(t, uint64(2), e.EpochID)
		counts[s.ShardID]++
	}
	ratioHigh := float64(counts[tbl.RunShardIDs[5]]) / float64(samples)
	require.InDelta(t, 0.75, ratioHigh, 0.05)

	// Verify RouteRun and RouteIdem perform zero allocations on the hot path.
	allocsRun := testing.AllocsPerRun(100, func() {
		_, _, _ = tbl.RouteRun(boundaryID)
	})
	require.Equal(t, 0.0, allocsRun, "RouteRun must be zero-allocation")

	allocsIdem := testing.AllocsPerRun(100, func() {
		_, _ = tbl.RouteIdem("acct-123", "idem-key-456")
	})
	require.Equal(t, 0.0, allocsIdem, "RouteIdem must be zero-allocation")

	// Verify RouteIdem matches the slot of xxhash(accountID + "\x00" + idemKey).
	gotIdem, ok := tbl.RouteIdem("acct-123", "idem-key-456")
	require.True(t, ok)
	expectedSlot := uint16(xxhash.Sum64String("acct-123\x00idem-key-456") & (topology.SlotCount - 1))
	require.Equal(t, expectedSlot, topology.IdemSlot("acct-123", "idem-key-456"))
	expectedShard, ok := tbl.IdemSlots.Route(expectedSlot)
	require.True(t, ok)
	require.Equal(t, expectedShard, gotIdem.ShardID)

	// Verify CheckCreateClockSkew (+15s rejected, +5s accepted, +10s accepted).
	require.ErrorIs(t,
		tbl.CheckCreateClockSkew(makeULID(uint64(leaderNowMS+15_000), 1), leaderNowMS, 0),
		topology.ErrClockSkewTooHigh,
	)
	require.NoError(t,
		tbl.CheckCreateClockSkew(makeULID(uint64(leaderNowMS+5_000), 1), leaderNowMS, 0),
	)
	require.NoError(t,
		tbl.CheckCreateClockSkew(makeULID(uint64(leaderNowMS+10_000), 1), leaderNowMS, 0),
	)
}

func TestElectPrimaryTermBarrierAndTransfer(t *testing.T) {
	tbl, err := topology.NewTable().Apply(topology.Command{
		Type:         topology.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	s, _ := tbl.Shard(tbl.RunShardIDs[0])
	primary := s.Primary
	follower := s.Replicas[1]

	// Confirm term 1 barrier on primary -> MinCommittedTerm advances to 1.
	tbl, err = tbl.Apply(topology.Command{
		Type:           topology.CmdConfirmTermBarrier,
		ShardID:        s.ShardID,
		ExpectedEpoch:  s.Epoch,
		ExpectedTerm:   s.Term,
		NodeID:         primary,
		ProposerNodeID: primary,
		ProposerBootID: s.PrimaryBootID,
		Term:           1,
	})
	require.NoError(t, err)
	s, _ = tbl.Shard(s.ShardID)
	require.Equal(t, uint64(1), s.MinCommittedTerm)

	// Reject stale candidate with CandidateTerm < MinCommittedTerm.
	_, err = tbl.Apply(topology.Command{
		Type:          topology.CmdElectPrimary,
		ShardID:       s.ShardID,
		ExpectedEpoch: s.Epoch,
		ExpectedTerm:  s.Term,
		NodeID:        follower,
		CandidateTerm: 0,
	})
	require.ErrorIs(t, err, topology.ErrStaleCandidateTerm)

	// Reject epoch mismatch.
	_, err = tbl.Apply(topology.Command{
		Type:          topology.CmdElectPrimary,
		ShardID:       s.ShardID,
		ExpectedEpoch: s.Epoch + 99,
		ExpectedTerm:  s.Term,
		NodeID:        follower,
		CandidateTerm: 1,
	})
	require.ErrorIs(t, err, topology.ErrEpochMismatch)

	// Valid election bumps Term and Epoch, does NOT advance MinCommittedTerm yet.
	tbl, err = tbl.Apply(topology.Command{
		Type:            topology.CmdElectPrimary,
		ShardID:         s.ShardID,
		ExpectedEpoch:   s.Epoch,
		ExpectedTerm:    s.Term,
		NodeID:          follower,
		CandidateBootID: tbl.Nodes[follower].BootID,
		CandidateTerm:   1,
		NewInSync:       []string{follower, primary},
	})
	require.NoError(t, err)
	s, _ = tbl.Shard(s.ShardID)
	require.Equal(t, follower, s.Primary)
	require.Equal(t, uint64(2), s.Term)
	require.Equal(t, uint64(1), s.MinCommittedTerm)

	// Confirm term 2 barrier advances MinCommittedTerm to 2.
	tbl, err = tbl.Apply(topology.Command{
		Type:           topology.CmdConfirmTermBarrier,
		ShardID:        s.ShardID,
		ExpectedEpoch:  s.Epoch,
		ExpectedTerm:   s.Term,
		NodeID:         follower,
		ProposerNodeID: follower,
		ProposerBootID: s.PrimaryBootID,
		Term:           2,
	})
	require.NoError(t, err)
	s, _ = tbl.Shard(s.ShardID)
	require.Equal(t, uint64(2), s.MinCommittedTerm)

	// Planned TransferPrimary keeps the old primary in InSync (zero RF dip).
	tbl, err = tbl.Apply(topology.Command{
		Type:            topology.CmdTransferPrimary,
		ShardID:         s.ShardID,
		ExpectedEpoch:   s.Epoch,
		ExpectedTerm:    s.Term,
		ProposerNodeID:  follower,
		ProposerBootID:  s.PrimaryBootID,
		FromNode:        follower,
		ToNode:          primary,
		CandidateBootID: tbl.Nodes[primary].BootID,
	})
	require.NoError(t, err)
	s, _ = tbl.Shard(s.ShardID)
	require.Equal(t, primary, s.Primary)
	require.Equal(t, uint64(3), s.Term)
	require.ElementsMatch(t, []string{primary, follower}, s.InSync)
}

func TestRFPlusOneReplicaLifecycleAndRoundTrip(t *testing.T) {
	tbl, err := topology.NewTable().Apply(topology.Command{
		Type:         topology.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	s, _ := tbl.Shard(tbl.RunShardIDs[0])
	// Find the 3rd node that is not currently a replica.
	var third string
	for _, n := range tbl.LiveNodes() {
		if !tbl.IsReplica(s.ShardID, n.ID) {
			third = n.ID
			break
		}
	}
	require.NotEmpty(t, third)
	oldFollower := s.Replicas[1]

	// Confirm Term 1 barrier before expanding ISR.
	tbl, err = tbl.Apply(topology.Command{
		Type:           topology.CmdConfirmTermBarrier,
		ShardID:        s.ShardID,
		ExpectedEpoch:  s.Epoch,
		ExpectedTerm:   s.Term,
		NodeID:         s.Primary,
		ProposerNodeID: s.Primary,
		ProposerBootID: s.PrimaryBootID,
		Term:           s.Term,
	})
	require.NoError(t, err)
	s, _ = tbl.Shard(s.ShardID)

	// Add third node -> temporary RF+1 replicas.
	tbl, err = tbl.Apply(topology.Command{
		Type:          topology.CmdAddReplica,
		ShardID:       s.ShardID,
		ExpectedEpoch: s.Epoch,
		NodeID:        third,
	})
	require.NoError(t, err)
	s, _ = tbl.Shard(s.ShardID)
	require.Len(t, s.Replicas, 3)
	require.Len(t, s.InSync, 2)

	// BeginExpand -> ExpandInSync once caught up.
	tbl, err = tbl.Apply(topology.Command{
		Type:            topology.CmdBeginExpand,
		ShardID:         s.ShardID,
		ExpectedEpoch:   s.Epoch,
		ExpectedTerm:    s.Term,
		ProposerNodeID:  s.Primary,
		ProposerBootID:  s.PrimaryBootID,
		CandidateBootID: tbl.Nodes[third].BootID,
		NodeID:          third,
	})
	require.NoError(t, err)
	s, _ = tbl.Shard(s.ShardID)
	require.Equal(t, []string{third}, s.Expanding)

	tbl, err = tbl.Apply(topology.Command{
		Type:            topology.CmdExpandInSync,
		ShardID:         s.ShardID,
		ExpectedEpoch:   s.Epoch,
		ExpectedTerm:    s.Term,
		ProposerNodeID:  s.Primary,
		ProposerBootID:  s.PrimaryBootID,
		CandidateBootID: tbl.Nodes[third].BootID,
		NodeID:          third,
	})
	require.NoError(t, err)
	s, _ = tbl.Shard(s.ShardID)
	require.Empty(t, s.Expanding)
	require.Len(t, s.InSync, 3)

	// Removing a replica that is still in InSync must fail.
	_, err = tbl.Apply(topology.Command{
		Type:          topology.CmdRemoveReplica,
		ShardID:       s.ShardID,
		ExpectedEpoch: s.Epoch,
		NodeID:        oldFollower,
	})
	require.ErrorIs(t, err, topology.ErrInvalidCommand)

	// ShrinkInSync -> RemoveReplica returns cleanly to RF=2 without dipping below RF.
	tbl, err = tbl.Apply(topology.Command{
		Type:           topology.CmdShrinkInSync,
		ShardID:        s.ShardID,
		ExpectedEpoch:  s.Epoch,
		ExpectedTerm:   s.Term,
		ProposerNodeID: s.Primary,
		ProposerBootID: s.PrimaryBootID,
		NodeID:         oldFollower,
	})
	require.NoError(t, err)
	s, _ = tbl.Shard(s.ShardID)
	require.Len(t, s.InSync, 2)

	tbl, err = tbl.Apply(topology.Command{
		Type:          topology.CmdRemoveReplica,
		ShardID:       s.ShardID,
		ExpectedEpoch: s.Epoch,
		NodeID:        oldFollower,
	})
	require.NoError(t, err)
	s, _ = tbl.Shard(s.ShardID)
	require.Len(t, s.Replicas, 2)
	require.ElementsMatch(t, []string{s.Primary, third}, s.Replicas)
	require.ElementsMatch(t, []string{s.Primary, third}, s.InSync)

	// SetNodeDegraded and RemoveNode on the drained node.
	tbl, err = tbl.Apply(topology.Command{
		Type:     topology.CmdSetNodeDegraded,
		NodeID:   oldFollower,
		Degraded: new(true),
		Drain:    new(true),
	})
	require.NoError(t, err)
	tbl, err = tbl.Apply(topology.Command{
		Type:   topology.CmdRemoveNode,
		NodeID: oldFollower,
	})
	require.NoError(t, err)

	// Deterministic MarshalBinary / DecodeTable round-trip.
	raw1, err := tbl.MarshalBinary()
	require.NoError(t, err)
	decoded, err := topology.DecodeTable(raw1)
	require.NoError(t, err)
	raw2, err := decoded.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, raw1, raw2)

	// Verify RouteRun works identically after decode.
	id := makeULID(uint64(math.MaxUint32), 77)
	r1, e1, ok1 := tbl.RouteRun(id)
	r2, e2, ok2 := decoded.RouteRun(id)
	require.True(t, ok1 && ok2)
	require.Equal(t, r1, r2)
	require.Equal(t, e1.EpochID, e2.EpochID)
}

func TestAddEpochMaxLeaderNowMSAndDegradedExclusion(t *testing.T) {
	tbl, err := topology.NewTable().Apply(topology.Command{
		Type:         topology.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	baseMS := int64(1_750_000_000_000)
	tbl, err = tbl.Apply(topology.Command{
		Type:        topology.CmdAddEpoch,
		StartMS:     baseMS + topology.MinEpochLeadMS,
		LeaderNowMS: baseMS,
		EpochShards: []topology.WeightedShard{{ShardID: tbl.RunShardIDs[0], Weight: 100}},
	})
	require.NoError(t, err)
	require.Equal(t, baseMS, tbl.MaxLeaderNowMS)

	// Even if a new Raft leader reports a rolled-back wall clock, StartMS must
	// still satisfy MaxLeaderNowMS + MinEpochLeadMS.
	_, err = tbl.Apply(topology.Command{
		Type:        topology.CmdAddEpoch,
		StartMS:     baseMS + topology.MinEpochLeadMS - 10_000,
		LeaderNowMS: baseMS - 30_000,
		EpochShards: []topology.WeightedShard{{ShardID: tbl.RunShardIDs[0], Weight: 100}},
	})
	require.ErrorIs(t, err, topology.ErrClockSkewTooHigh)

	// Mark a replica of shard 0 as Degraded: CmdAddEpoch must reject placing
	// new traffic on shards backed by degraded nodes.
	s0, _ := tbl.Shard(tbl.RunShardIDs[0])
	tbl, err = tbl.Apply(topology.Command{
		Type:     topology.CmdSetNodeDegraded,
		NodeID:   s0.Primary,
		Degraded: new(true),
	})
	require.NoError(t, err)

	_, err = tbl.Apply(topology.Command{
		Type:        topology.CmdAddEpoch,
		StartMS:     baseMS + 2*topology.MinEpochLeadMS,
		LeaderNowMS: baseMS + 10_000,
		EpochShards: []topology.WeightedShard{{ShardID: tbl.RunShardIDs[0], Weight: 100}},
	})
	require.ErrorIs(t, err, topology.ErrInvalidCommand)
}

func TestCmdInitKVOnlyAndZeroRunShards(t *testing.T) {
	kvNodes := threeAZNodes()[:3]
	for i := range kvNodes {
		kvNodes[i].ShardKinds = topology.NewShardKindSet(topology.ShardKindKV)
	}

	for _, rf := range []int{2, 3} {
		t.Run("RF="+string(rune('0'+rf)), func(t *testing.T) {
			tbl, err := topology.NewTable().Apply(topology.Command{
				Type:          topology.CmdInit,
				Nodes:         kvNodes,
				RF:            rf,
				NumRunShards:  0,
				NumIdemShards: 0,
				NumKVShards:   6,
			})
			require.NoError(t, err)
			require.NoError(t, tbl.ValidateInvariants())
			require.Empty(t, tbl.RunShardIDs)
			require.Empty(t, tbl.IdemShardIDs)
			require.Empty(t, tbl.Epochs)
			require.Len(t, tbl.KVShardIDs, 6)
			require.Len(t, tbl.Shards, 6)

			primaryCounts := map[string]int{}
			replicaCounts := map[string]int{}
			for _, id := range tbl.KVShardIDs {
				s, ok := tbl.Shard(id)
				require.True(t, ok)
				require.Equal(t, topology.ShardKindKV, s.Kind)
				require.Len(t, s.Replicas, rf)
				require.Len(t, s.InSync, rf)
				seenAZ := map[string]bool{}
				for _, r := range s.Replicas {
					n, ok := tbl.Node(r)
					require.True(t, ok)
					require.True(t, n.ShardKinds.Accepts(topology.ShardKindKV))
					require.False(t, seenAZ[n.AZ])
					seenAZ[n.AZ] = true
					replicaCounts[r]++
				}
				primaryCounts[s.Primary]++
			}
			for _, n := range kvNodes {
				require.Equal(t, 2, primaryCounts[n.ID])
				require.Equal(t, 2*rf, replicaCounts[n.ID])
			}

			_, _, ok := tbl.RouteRun(makeULID(1_700_000_000_000, 1))
			require.False(t, ok)

			for slot := range uint16(topology.SlotCount) {
				sr, found := tbl.RouteKV(slot)
				require.True(t, found)
				require.Equal(t, topology.ShardKindKV, sr.Kind)
			}

			raw, err := tbl.MarshalBinary()
			require.NoError(t, err)
			decoded, err := topology.DecodeTable(raw)
			require.NoError(t, err)
			require.NoError(t, decoded.ValidateInvariants())
			require.Equal(t, tbl.KVShardIDs, decoded.KVShardIDs)
			require.Empty(t, decoded.Epochs)
		})
	}

	t.Run("mixed pool places kv shards only on kv nodes when NumRunShards is zero", func(t *testing.T) {
		mixed := threeAZNodes()
		for i := range 3 {
			mixed[i].ShardKinds = topology.NewShardKindSet(topology.ShardKindRun)
		}
		for i := 3; i < 6; i++ {
			mixed[i].ShardKinds = topology.NewShardKindSet(topology.ShardKindKV)
		}
		tbl, err := topology.NewTable().Apply(topology.Command{
			Type:        topology.CmdInit,
			Nodes:       mixed,
			RF:          3,
			NumKVShards: 6,
		})
		require.NoError(t, err)
		require.NoError(t, tbl.ValidateInvariants())
		require.Len(t, tbl.KVShardIDs, 6)
		for _, id := range tbl.KVShardIDs {
			s, ok := tbl.Shard(id)
			require.True(t, ok)
			for _, r := range s.Replicas {
				require.Contains(t, []string{"n4", "n5", "n6"}, r)
			}
		}
	})

	t.Run("idem-only init succeeds on idem-only nodes", func(t *testing.T) {
		idemNodes := threeAZNodes()[:3]
		for i := range idemNodes {
			idemNodes[i].ShardKinds = topology.NewShardKindSet(topology.ShardKindIdem)
		}
		tbl, err := topology.NewTable().Apply(topology.Command{
			Type:          topology.CmdInit,
			Nodes:         idemNodes,
			RF:            2,
			NumIdemShards: 4,
		})
		require.NoError(t, err)
		require.NoError(t, tbl.ValidateInvariants())
		require.Empty(t, tbl.RunShardIDs)
		require.Empty(t, tbl.Epochs)
		require.Len(t, tbl.IdemShardIDs, 4)
	})

	t.Run("rejects zero total shards and negative run shards", func(t *testing.T) {
		_, err := topology.NewTable().Apply(topology.Command{
			Type:  topology.CmdInit,
			Nodes: kvNodes,
			RF:    2,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)

		_, err = topology.NewTable().Apply(topology.Command{
			Type:         topology.CmdInit,
			Nodes:        kvNodes,
			RF:           2,
			NumRunShards: -1,
			NumKVShards:  6,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)
	})

	t.Run("rejects kv-only init when no nodes accept kv shards", func(t *testing.T) {
		runNodes := threeAZNodes()[:3]
		for i := range runNodes {
			runNodes[i].ShardKinds = topology.NewShardKindSet(topology.ShardKindRun)
		}
		_, err := topology.NewTable().Apply(topology.Command{
			Type:        topology.CmdInit,
			Nodes:       runNodes,
			RF:          2,
			NumKVShards: 6,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)
		require.ErrorContains(t, err, "accept kv shards")
	})
}

func TestApplyTransferPrimaryRejectsIncompatibleShardKind(t *testing.T) {
	nodes := threeAZNodes()[:3]
	tbl, err := topology.NewTable().Apply(topology.Command{
		Type:        topology.CmdInit,
		Nodes:       nodes,
		RF:          3,
		NumKVShards: 2,
	})
	require.NoError(t, err)

	sid := tbl.KVShardIDs[0]
	sh, ok := tbl.Shard(sid)
	require.True(t, ok)

	// Confirm term barrier so planned transfer is otherwise eligible.
	tbl, err = tbl.Apply(topology.Command{
		Type:           topology.CmdConfirmTermBarrier,
		ShardID:        sid,
		ExpectedEpoch:  sh.Epoch,
		ExpectedTerm:   sh.Term,
		NodeID:         sh.Primary,
		ProposerNodeID: sh.Primary,
		ProposerBootID: sh.PrimaryBootID,
		Term:           sh.Term,
	})
	require.NoError(t, err)
	sh, _ = tbl.Shard(sid)

	var follower string
	for _, peer := range sh.InSync {
		if peer != sh.Primary {
			follower = peer
			break
		}
	}
	require.NotEmpty(t, follower)
	fNode, ok := tbl.Node(follower)
	require.True(t, ok)

	// re-register the InSync follower as run-only while it still hosts a KV replica.
	fNode.ShardKinds = topology.NewShardKindSet(topology.ShardKindRun)
	tbl, err = tbl.Apply(topology.Command{
		Type: topology.CmdRegisterNode,
		Node: fNode,
	})
	require.NoError(t, err)

	// Transferring KV primary ownership to the run-only follower must be rejected.
	_, err = tbl.Apply(topology.Command{
		Type:            topology.CmdTransferPrimary,
		ShardID:         sid,
		ExpectedEpoch:   sh.Epoch,
		ExpectedTerm:    sh.Term,
		ProposerNodeID:  sh.Primary,
		ProposerBootID:  sh.PrimaryBootID,
		FromNode:        sh.Primary,
		ToNode:          follower,
		CandidateBootID: fNode.BootID,
	})
	require.ErrorIs(t, err, topology.ErrInvalidCommand)
	require.ErrorContains(t, err, "does not accept")
}

func TestSetNodeDegradedClearIdempotentPreservesDrain(t *testing.T) {
	tbl, err := topology.NewTable().Apply(topology.Command{
		Type:         topology.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           3,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	// n1: operator drain (Drain=true, DrainBootID="") + Degraded=true.
	tbl, err = tbl.Apply(topology.Command{
		Type:     topology.CmdSetNodeDegraded,
		NodeID:   "n1",
		Degraded: new(true),
		Drain:    new(true),
	})
	require.NoError(t, err)

	// n2: boot-scoped drain (Drain=true, DrainBootID="boot-2") + Degraded=true.
	n2Boot := tbl.Nodes["n2"].BootID
	tbl, err = tbl.Apply(topology.Command{
		Type:        topology.CmdSetNodeDegraded,
		NodeID:      "n2",
		Degraded:    new(true),
		Drain:       new(true),
		DrainBootID: n2Boot,
	})
	require.NoError(t, err)

	// Clearing Degraded on n1 must preserve operator Drain=true and DrainBootID=""
	// and be idempotent on repeated application.
	for range 2 {
		tbl, err = tbl.Apply(topology.Command{
			Type:     topology.CmdSetNodeDegraded,
			NodeID:   "n1",
			Degraded: new(false),
		})
		require.NoError(t, err)
		n1, ok := tbl.Node("n1")
		require.True(t, ok)
		require.False(t, n1.Degraded)
		require.True(t, n1.Drain)
		require.Empty(t, n1.DrainBootID)
	}

	// Clearing Degraded on n2 must preserve boot-scoped Drain=true and DrainBootID
	// and be idempotent on repeated application.
	for range 2 {
		tbl, err = tbl.Apply(topology.Command{
			Type:     topology.CmdSetNodeDegraded,
			NodeID:   "n2",
			Degraded: new(false),
		})
		require.NoError(t, err)
		n2, ok := tbl.Node("n2")
		require.True(t, ok)
		require.False(t, n2.Degraded)
		require.True(t, n2.Drain)
		require.Equal(t, n2Boot, n2.DrainBootID)
	}

	// Clearing Degraded on an already-healthy node n3 is a clean no-op.
	tbl, err = tbl.Apply(topology.Command{
		Type:     topology.CmdSetNodeDegraded,
		NodeID:   "n3",
		Degraded: new(false),
	})
	require.NoError(t, err)
	n3, ok := tbl.Node("n3")
	require.True(t, ok)
	require.False(t, n3.Degraded)
	require.False(t, n3.Drain)
	require.Empty(t, n3.DrainBootID)
}

func TestSetNodeDegradedRequireReplacementCapacity(t *testing.T) {
	t.Run("3-node RF=3 rejects auto-quarantine but allows manual operator degrade", func(t *testing.T) {
		tbl, err := topology.NewTable().Apply(topology.Command{
			Type:         topology.CmdInit,
			Nodes:        threeAZNodes()[:3],
			RF:           3,
			NumRunShards: 2,
		})
		require.NoError(t, err)

		_, err = tbl.Apply(topology.Command{
			Type:                       topology.CmdSetNodeDegraded,
			NodeID:                     "n1",
			Degraded:                   new(true),
			RequireReplacementCapacity: true,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)
		require.False(t, tbl.Nodes["n1"].Degraded)

		// Manual operator degrade (RequireReplacementCapacity: false) remains allowed.
		tbl, err = tbl.Apply(topology.Command{
			Type:     topology.CmdSetNodeDegraded,
			NodeID:   "n1",
			Degraded: new(true),
		})
		require.NoError(t, err)
		require.True(t, tbl.Nodes["n1"].Degraded)
	})

	t.Run("4-node RF=3 accepts first auto-quarantine and rejects second deterministically", func(t *testing.T) {
		tbl, err := topology.NewTable().Apply(topology.Command{
			Type:         topology.CmdInit,
			Nodes:        threeAZNodes()[:4],
			RF:           3,
			NumRunShards: 4,
		})
		require.NoError(t, err)

		tbl, err = tbl.Apply(topology.Command{
			Type:                       topology.CmdSetNodeDegraded,
			NodeID:                     "n1",
			Degraded:                   new(true),
			RequireReplacementCapacity: true,
		})
		require.NoError(t, err)
		require.True(t, tbl.Nodes["n1"].Degraded)

		// Re-applying to an already-degraded node is idempotent.
		tbl, err = tbl.Apply(topology.Command{
			Type:                       topology.CmdSetNodeDegraded,
			NodeID:                     "n1",
			Degraded:                   new(true),
			RequireReplacementCapacity: true,
		})
		require.NoError(t, err)
		require.True(t, tbl.Nodes["n1"].Degraded)

		// Second node in 4-node RF=3 cluster would leave 2 < max(3, 3) healthy nodes.
		_, err = tbl.Apply(topology.Command{
			Type:                       topology.CmdSetNodeDegraded,
			NodeID:                     "n2",
			Degraded:                   new(true),
			RequireReplacementCapacity: true,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)
		require.False(t, tbl.Nodes["n2"].Degraded)
	})

	t.Run("mixed pool 5 run-only and 3 KV-only at RF=3 enforces per-pool RF capacity", func(t *testing.T) {
		runOnly := topology.NewShardKindSet(topology.ShardKindRun)
		kvOnly := topology.NewShardKindSet(topology.ShardKindKV)
		nodes := []topology.NodeRow{
			{ID: "r1", Addr: "r1:9001", AZ: "az-a", BootID: "br1", Voter: true, ShardKinds: runOnly},
			{ID: "r2", Addr: "r2:9001", AZ: "az-b", BootID: "br2", Voter: true, ShardKinds: runOnly},
			{ID: "r3", Addr: "r3:9001", AZ: "az-c", BootID: "br3", Voter: true, ShardKinds: runOnly},
			{ID: "r4", Addr: "r4:9001", AZ: "az-a", BootID: "br4", Voter: true, ShardKinds: runOnly},
			{ID: "r5", Addr: "r5:9001", AZ: "az-b", BootID: "br5", Voter: true, ShardKinds: runOnly},
			{ID: "k1", Addr: "k1:9001", AZ: "az-a", BootID: "bk1", Voter: true, ShardKinds: kvOnly},
			{ID: "k2", Addr: "k2:9001", AZ: "az-b", BootID: "bk2", Voter: true, ShardKinds: kvOnly},
			{ID: "k3", Addr: "k3:9001", AZ: "az-c", BootID: "bk3", Voter: true, ShardKinds: kvOnly},
		}
		tbl, err := topology.NewTable().Apply(topology.Command{
			Type:         topology.CmdInit,
			Nodes:        nodes,
			RF:           3,
			NumRunShards: 4,
			NumKVShards:  3,
		})
		require.NoError(t, err)

		_, err = tbl.Apply(topology.Command{
			Type:                       topology.CmdSetNodeDegraded,
			NodeID:                     "k1",
			Degraded:                   new(true),
			RequireReplacementCapacity: true,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)

		// Run pool (5 nodes, RF=3) allows 2 auto-quarantines (leaving 3/5) and rejects the 3rd.
		tbl, err = tbl.Apply(topology.Command{
			Type:                       topology.CmdSetNodeDegraded,
			NodeID:                     "r1",
			Degraded:                   new(true),
			RequireReplacementCapacity: true,
		})
		require.NoError(t, err)
		tbl, err = tbl.Apply(topology.Command{
			Type:                       topology.CmdSetNodeDegraded,
			NodeID:                     "r2",
			Degraded:                   new(true),
			RequireReplacementCapacity: true,
		})
		require.NoError(t, err)
		_, err = tbl.Apply(topology.Command{
			Type:                       topology.CmdSetNodeDegraded,
			NodeID:                     "r3",
			Degraded:                   new(true),
			RequireReplacementCapacity: true,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)
	})

	t.Run("draining peer reduces eligible pool capacity below RF", func(t *testing.T) {
		tbl, err := topology.NewTable().Apply(topology.Command{
			Type:         topology.CmdInit,
			Nodes:        threeAZNodes()[:4],
			RF:           3,
			NumRunShards: 2,
		})
		require.NoError(t, err)

		tbl, err = tbl.Apply(topology.Command{
			Type:   topology.CmdSetNodeDegraded,
			NodeID: "n4",
			Drain:  new(true),
		})
		require.NoError(t, err)

		_, err = tbl.Apply(topology.Command{
			Type:                       topology.CmdSetNodeDegraded,
			NodeID:                     "n1",
			Degraded:                   new(true),
			RequireReplacementCapacity: true,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)
	})

	t.Run("3-node RF=2 allows 1 auto-quarantine and rejects 2nd", func(t *testing.T) {
		tbl, err := topology.NewTable().Apply(topology.Command{
			Type:         topology.CmdInit,
			Nodes:        threeAZNodes()[:3],
			RF:           2,
			NumRunShards: 2,
		})
		require.NoError(t, err)

		tbl, err = tbl.Apply(topology.Command{
			Type:                       topology.CmdSetNodeDegraded,
			NodeID:                     "n1",
			Degraded:                   new(true),
			RequireReplacementCapacity: true,
		})
		require.NoError(t, err)

		_, err = tbl.Apply(topology.Command{
			Type:                       topology.CmdSetNodeDegraded,
			NodeID:                     "n2",
			Degraded:                   new(true),
			RequireReplacementCapacity: true,
		})
		require.ErrorIs(t, err, topology.ErrInvalidCommand)
	})
}
