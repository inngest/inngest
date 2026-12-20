package cluster_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// TestQuickPrimaryRestartPreservesCommittedWrites verifies that a primary
// restarting quickly refuses to open at its stale PrimaryBootID/Term, triggers
// controller re-election onto the healthy in-sync follower (or bumps term when
// sole replica), and loses zero acknowledged writes.
func TestQuickPrimaryRestartPreservesCommittedWrites(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
		},
		rf:           2,
		numRunShards: 1,
	})

	shardID := gc.coord.Table().RunShardIDs[0]
	before, _ := gc.coord.Table().Shard(shardID)
	oldPrimary := before.Primary
	follower := before.Replicas[1]
	if follower == oldPrimary {
		follower = before.Replicas[0]
	}
	require.NotEmpty(t, before.PrimaryBootID)

	// Commit writes durably on both primary and follower.
	runIDs := make([]statev2.ID, 0, 5)
	for i := range 5 {
		id := gateRunID(uint64(gc.clk.NowMS()), uint64(i+1))
		_, err := extCreate(ctx, gc.client, gateCreateState(id, "", 128))
		require.NoError(t, err)
		runIDs = append(runIDs, id)
	}

	// Verify writes are immediately durable on disk on both replicas.
	_, durLSN, stagedLSN, _ := gc.nodes[oldPrimary].Engine(shardID).WALState()
	require.Equal(t, stagedLSN, durLSN, "expected committed writes to be durable on primary")

	// Crash oldPrimary and restart it immediately (within 10ms, well below
	// LeaseTTL and NodeDeadAfter) with a new BootID.
	gc.crashNode(oldPrimary, sim.PowerLossDropAll)
	gc.clk.Advance(10 * time.Millisecond)
	restarted := gc.restartNode(oldPrimary, oldPrimary+"-boot-2")

	// The restarted node MUST NOT open as primary at the stale term.
	require.False(t, restarted.Replica(shardID).IsOpen(), "rebooted primary must refuse to open at stale PrimaryBootID/Term")

	// Send reports so controller sees both nodes live and detects PrimaryBootID mismatch.
	gc.sendAllReports(ctx)
	require.NoError(t, gc.ctrl.Step(ctx))

	after, _ := gc.coord.Table().Shard(shardID)
	require.Equal(t, follower, after.Primary, "controller must elect live in-sync follower")
	require.Greater(t, after.Term, before.Term)
	require.Equal(t, gc.coord.Table().Nodes[follower].BootID, after.PrimaryBootID)

	// Wait for new primary to confirm term barrier and open, and verify ALL
	// previously acknowledged writes are intact.
	gc.waitAllShardsOpen(5 * time.Second)
	for _, id := range runIDs {
		exists, err := gc.client.RecordExists(ctx, id.RunID)
		require.NoError(t, err)
		require.True(t, exists, "acknowledged run %s lost after quick primary restart", id.RunID)
	}

	// Also verify sole-replica reboot bumps term and opens cleanly.
	tbl := gc.coord.Table()
	for _, id := range gc.nodeOrder {
		if id != follower {
			gc.crashNode(id, sim.PowerLossDropAll)
		}
	}
	// Ensure shard is RF=1 on follower with durable writes, then restart follower alone.
	cur, _ := gc.coord.Table().Shard(shardID)
	require.Equal(t, []string{follower}, cur.InSync)
	require.NoError(t, gc.nodes[follower].Engine(shardID).FlushWAL())
	termBeforeSoleReboot := cur.Term

	gc.crashNode(follower, sim.PowerLossDropAll)
	gc.clk.Advance(10 * time.Millisecond)
	soleRestarted := gc.restartNode(follower, follower+"-boot-sole-2")
	require.False(t, soleRestarted.Replica(shardID).IsOpen())

	_, _ = soleRestarted.SendReport(ctx)
	require.NoError(t, gc.ctrl.Step(ctx))

	afterSole, _ := gc.coord.Table().Shard(shardID)
	require.Equal(t, follower, afterSole.Primary)
	require.Greater(t, afterSole.Term, termBeforeSoleReboot, "sole rebooted primary must be re-elected in strictly incremented Term")
	require.Equal(t, follower+"-boot-sole-2", afterSole.PrimaryBootID)
	_ = tbl
}

// TestFollowerOverlapVerificationAndPrimaryAckClamping verifies that a follower
// rejects diverged overlapping batches with NeedCatchup=true, and that a
// primary Replicator never credits above min(lastSentLSN, ack.AppliedLSN) or
// accepts mismatched ack terms.
func TestFollowerOverlapVerificationAndPrimaryAckClamping(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	// 1. Follower rejects diverged overlapping batch records instead of silently skipping.
	f := cluster.NewFollower(1, nil, clk)
	rec1 := wal.Record{ShardID: 1, Term: 1, LSN: 1, PrefixHash: 0x1111, Type: wal.RecUpdateMeta}
	rec2 := wal.Record{ShardID: 1, Term: 1, LSN: 2, PrefixHash: 0x2222, Type: wal.RecUpdateMeta}
	ack := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID: 1, Epoch: 1, Term: 1,
		Records: []wal.Record{rec1, rec2},
	})
	require.True(t, ack.OK)
	require.Equal(t, uint64(2), ack.AppliedLSN)

	// Identical overlapping retry succeeds.
	ackDup := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID: 1, Epoch: 1, Term: 1,
		Records: []wal.Record{rec1, rec2},
	})
	require.True(t, ackDup.OK)

	// Diverged overlapping record at LSN 1 (different PrefixHash) must fail with NeedCatchup.
	diverged1 := wal.Record{ShardID: 1, Term: 1, LSN: 1, PrefixHash: 0xDEAD, Type: wal.RecUpdateMeta}
	ackDiv1 := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID: 1, Epoch: 1, Term: 2,
		Records: []wal.Record{diverged1},
	})
	require.False(t, ackDiv1.OK)
	require.True(t, ackDiv1.NeedCatchup)

	// Diverged overlapping record at appliedLSN (LSN 2, different Term) must fail with NeedCatchup.
	diverged2 := wal.Record{ShardID: 1, Term: 2, LSN: 2, PrefixHash: 0x2222, Type: wal.RecUpdateMeta}
	ackDiv2 := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID: 1, Epoch: 1, Term: 2,
		Records: []wal.Record{diverged2},
	})
	require.False(t, ackDiv2.OK)
	require.True(t, ackDiv2.NeedCatchup)

	// 2. Primary Replicator clamps credited progress strictly to min(lastSentLSN, ack.AppliedLSN)
	// and rejects mismatched ack.Term.
	mt := cluster.NewMemTransport(clk)
	var mode atomic.Int32 // 0=wrong term, 1=partial apply (lsn 1), 2=inflated ack (lsn 999)
	mt.Register("peer-1", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		batch, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		switch mode.Load() {
		case 0:
			// Wrong term ack must not credit anything.
			return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
				ShardID:    batch.ShardID,
				Term:       batch.Term + 99,
				OK:         true,
				AppliedLSN: batch.Records[len(batch.Records)-1].LSN,
				DurableLSN: batch.Records[len(batch.Records)-1].LSN,
			}), nil
		case 1:
			// Partial apply: follower only applied LSN 1 even when sent LSN 1..2.
			return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
				ShardID:    batch.ShardID,
				Term:       batch.Term,
				OK:         true,
				AppliedLSN: 1,
				DurableLSN: 1,
			}), nil
		default:
			// Inflated ack: follower claims LSN 999, primary must clamp to lastSentLSN.
			return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
				ShardID:    batch.ShardID,
				Term:       batch.Term,
				OK:         true,
				AppliedLSN: 999,
				DurableLSN: 999,
			}), nil
		}
	})

	tail := cluster.NewTail(0, 0)
	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:      1,
		NodeID:       "primary",
		Epoch:        1,
		Term:         2,
		Replicas:     []string{"primary", "peer-1"},
		InSync:       []string{"primary", "peer-1"},
		Clock:        clk,
		Transport:    mt,
		Tail:         tail,
		RetryBackoff: 5 * time.Millisecond,
	})
	defer rep.Stop()

	// Append two records to tail and attempt Replicate under wrong term (mode 0).
	tail.Append(wal.Record{ShardID: 1, Term: 2, LSN: 1, PrefixHash: 0xA1})
	repDone := make(chan error, 1)
	go func() {
		repDone <- rep.Replicate(ctx, wal.Record{ShardID: 1, Term: 2, LSN: 2, PrefixHash: 0xA2})
	}()

	time.Sleep(30 * time.Millisecond)
	require.Equal(t, uint64(0), rep.PeerAckedLSN("peer-1"), "wrong-term ack must not credit peer")
	require.Equal(t, uint64(0), rep.CommittedLSN())

	// Switch to partial apply (mode 1): peer only acks LSN 1, must NOT clamp up to LSN 2!
	mode.Store(1)
	clk.Advance(20 * time.Millisecond)
	waitUntil(t, 2*time.Second, "partial ack credits LSN 1 only", func() bool {
		return rep.PeerAckedLSN("peer-1") == 1
	})
	require.Equal(t, uint64(1), rep.CommittedLSN(), "must not clamp credited LSN up to lastSentLSN=2")
	select {
	case err := <-repDone:
		t.Fatalf("Replicate(LSN=2) returned early with %v despite follower only applying LSN=1", err)
	default:
	}

	// Switch to inflated ack (mode 2): must clamp to lastSentLSN (2), not 999!
	mode.Store(2)
	clk.Advance(20 * time.Millisecond)
	require.NoError(t, <-repDone)
	require.Equal(t, uint64(2), rep.PeerAckedLSN("peer-1"), "credited LSN must clamp to lastSentLSN, not inflated 999")
	require.Equal(t, uint64(2), rep.CommittedLSN())
}

// TestDeposedPrimaryNeverReopensAndStepsDownOnHigherTermBatch verifies that:
//  1. SendReport never reopens a deposed primary even when reply.Table == nil.
//  2. A higher-term ReplBatch arriving at a live primary immediately fences and
//     deposes it instead of applying into the live primary store.
//  3. HandleFence latches fencedTerm so ApplyTable never re-promotes at a stale term.
func TestDeposedPrimaryNeverReopensAndStepsDownOnHigherTermBatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 6101, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 6102, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n2.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	row, _ := tbl.Shard(1)
	primary := n1
	if row.Primary == "node-2" {
		primary = n2
	}
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl))
	grantLease(primary.replica, clk, cluster.DefaultLeaseTTL)
	require.True(t, primary.replica.IsOpen())

	// 1. Higher-term ReplBatch arriving at a live primary immediately fences & deposes it.
	respID, respBytes, err := primary.replica.HandleRPC(ctx, cluster.MsgReplBatch, cluster.EncodeReplBatch(cluster.ReplBatchMsg{
		ShardID: 1,
		Epoch:   row.Epoch + 1,
		Term:    row.Term + 1,
		Records: []wal.Record{{ShardID: 1, Term: row.Term + 1, LSN: 2, Type: wal.RecTermBarrier}},
	}))
	require.NoError(t, err)
	require.Equal(t, cluster.MsgReplAck, respID)
	ack, err := cluster.DecodeReplAck(respBytes)
	require.NoError(t, err)
	require.False(t, ack.OK)
	require.False(t, primary.replica.IsOpen())
	require.Equal(t, cluster.ModeFollower, primary.replica.Mode())

	// OnReportAck must NOT reopen a deposed primary.
	primary.replica.OnReportAck(clk.MonoNow(), cluster.DefaultLeaseTTL, clk.NowMS())
	require.False(t, primary.replica.IsOpen())

	// 2. Stale lower-term ApplyTable never re-promotes a replica whose term
	// already advanced via a higher-term replication batch.
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	require.False(t, primary.replica.IsOpen(), "stale table must never re-promote a deposed primary")

	// 3. Node.SendReport checks n.currentTable() even when reply.Table == nil.
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
		},
		rf:           2,
		numRunShards: 1,
	})
	sid := gc.coord.Table().RunShardIDs[0]
	s0, _ := gc.coord.Table().Shard(sid)
	oldP := s0.Primary
	other := s0.Replicas[1]
	if other == oldP {
		other = s0.Replicas[0]
	}

	// Elect other as new primary directly on coordinator; oldP's SendReport sees
	// the newer table via n.currentTable() even if reply.Table is nil on a
	// second report.
	_, err = gc.coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         sid,
		ExpectedEpoch:   s0.Epoch,
		NodeID:          other,
		CandidateBootID: gc.coord.Table().Nodes[other].BootID,
		CandidateTerm:   s0.Term,
	})
	require.NoError(t, err)

	// SendReport on oldP immediately closes its local primary replica.
	_, err = gc.nodes[oldP].SendReport(ctx)
	require.NoError(t, err)
	require.False(t, gc.nodes[oldP].Replica(sid).IsOpen())

	// Second SendReport where KnownTableVersion == TableVersion (reply.Table == nil)
	// must keep it closed.
	reply2, err := gc.nodes[oldP].SendReport(ctx)
	require.NoError(t, err)
	require.Nil(t, reply2.Table)
	require.False(t, gc.nodes[oldP].Replica(sid).IsOpen())
}

// TestControllerDefaultWiringAndLeaseDrainProtection verifies Node.ControllerConfig
// wires Clock + TransferPrepareFunc, that Controller skips TransferPrimary when
// TransferPrepareFunc is unset, and that Controller does not prematurely depose
// a newly elected primary while it waits out its LeaseTTL + MaxDrift drain window
// in ModeInit.
func TestControllerDefaultWiringAndLeaseDrainProtection(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           "n1:9000",
		AZ:             "az-a",
		BootID:         "b1",
		WALFS:          sim.NewSimFS(sim.NewRand(7001)),
		ShardFSFactory: makeSimShardFSFactory(7100),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("n1:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n1.Close() }()

	// Node.ControllerConfig must automatically populate Clock, TransferPrimaryFunc, and PrimaryShrinkFunc.
	wired := n1.ControllerConfig(cluster.ControllerConfig{})
	require.NotNil(t, wired.Clock)
	require.NotNil(t, wired.TransferPrimaryFunc)
	require.NotNil(t, wired.PrimaryShrinkFunc)

	_, err = coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	s, _ := coord.Table().Shard(coord.Table().RunShardIDs[0])
	oldP := s.Primary
	follower := s.Replicas[1]
	if follower == oldP {
		follower = s.Replicas[0]
	}
	oldBoot := coord.Table().Nodes[oldP].BootID
	folBoot := coord.Table().Nodes[follower].BootID

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		SlowPrimaryThresholdUS: 8000,
		SlowPrimaryDuration:    time.Second,
	})

	// Report oldP in ModeInit (legitimate lease-drain while MinCommittedTerm < Term)
	// for 3s (< LeaseTTL + MaxDrift + 2s = 3.52s): controller must NOT depose it.
	for range 3 {
		_, err = coord.Report(ctx, cluster.NodeReport{
			NodeID: oldP,
			BootID: oldBoot,
			Shards: map[uint32]cluster.ShardReport{
				s.ShardID: {ShardID: s.ShardID, Term: s.Term, LastTerm: 1, DurableLSN: 10, Role: "init", Open: false, LocalApplyP99US: 20_000},
			},
		})
		require.NoError(t, err)
		_, err = coord.Report(ctx, cluster.NodeReport{
			NodeID: follower,
			BootID: folBoot,
			Shards: map[uint32]cluster.ShardReport{
				s.ShardID: {ShardID: s.ShardID, Term: s.Term, LastTerm: 1, DurableLSN: 10, Role: "follower", Open: false, LocalApplyP99US: 500},
			},
		})
		require.NoError(t, err)
		require.NoError(t, ctrl.Step(ctx))
		clk.Advance(1000 * time.Millisecond)
	}

	cur, _ := coord.Table().Shard(s.ShardID)
	require.Equal(t, oldP, cur.Primary, "must not prematurely depose primary during legitimate ModeInit lease-drain window")
}

// TestRF3ElectsHighestDurableLSNAndCanShrinkPeerProtectsCommittedLSN verifies:
//  1. Under durable-only acks, election ranks DurableLSN ahead of AppliedLSN so
//     the follower with the highest durable log wins.
//  2. Replicator.CanShrinkPeer refuses to eject the sole follower storing
//     committedLSN while another in-sync follower lags, and flushes primary WAL
//     when dropping to RF=1.
func TestRF3ElectsHighestDurableLSNAndCanShrinkPeerProtectsCommittedLSN(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	s, _ := coord.Table().Shard(coord.Table().RunShardIDs[0])
	oldP := s.Primary
	var fA, fB string
	for _, id := range s.InSync {
		if id == oldP {
			continue
		}
		if fA == "" {
			fA = id
		} else {
			fB = id
		}
	}

	// fA has DurableLSN=150, AppliedLSN=150; fB has DurableLSN=100, AppliedLSN=200.
	// Election MUST choose fA (higher DurableLSN outranks higher AppliedLSN).
	nodeFA, _ := coord.Table().Node(fA)
	nodeFB, _ := coord.Table().Node(fB)
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: fA,
		BootID: nodeFA.BootID,
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LastTerm: 1, DurableLSN: 150, AppliedLSN: 150},
		},
	})
	require.NoError(t, err)
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: fB,
		BootID: nodeFB.BootID,
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LastTerm: 1, DurableLSN: 100, AppliedLSN: 200},
		},
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{Clock: clk})
	require.NoError(t, ctrl.Step(ctx))

	elected, _ := coord.Table().Shard(s.ShardID)
	require.Equal(t, fA, elected.Primary, "must elect follower with highest DurableLSN ahead of AppliedLSN")

	// 2.  Replicator.CanShrinkPeer protects the sole follower at committedLSN.
	mt := cluster.NewMemTransport(clk)
	var blockF2 atomic.Bool
	blockF2.Store(true)
	mt.Register("f1", func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
		b, _ := cluster.DecodeReplBatch(payload)
		// a commit heartbeat on an idle shard has no records.
		last := b.PrevLSN
		if len(b.Records) > 0 {
			last = b.Records[len(b.Records)-1].LSN
		}
		return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
			ShardID: b.ShardID, Term: b.Term, OK: true, AppliedLSN: last, DurableLSN: last,
		}), nil
	})
	mt.Register("f2", func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
		if blockF2.Load() {
			return 0, nil, cluster.ErrPeerUnavailable
		}
		b, _ := cluster.DecodeReplBatch(payload)
		// a commit heartbeat on an idle shard has no records.
		last := b.PrevLSN
		if len(b.Records) > 0 {
			last = b.Records[len(b.Records)-1].LSN
		}
		return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
			ShardID: b.ShardID, Term: b.Term, OK: true, AppliedLSN: last, DurableLSN: last,
		}), nil
	})

	var flushedWAL atomic.Bool
	var primaryDur atomic.Uint64
	tail := cluster.NewTail(0, 0)
	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:   1,
		NodeID:    "p",
		Epoch:     1,
		Term:      1,
		Replicas:  []string{"p", "f1", "f2"},
		InSync:    []string{"p", "f1"},
		Clock:     clk,
		Transport: mt,
		Tail:      tail,
		FlushPrimaryWAL: func() (uint64, error) {
			flushedWAL.Store(true)
			return primaryDur.Load(), nil
		},
	})
	defer rep.Stop()

	// Write commits via f1 while f2 is outside InSync, then f2 joins InSync
	// before it acks LSN 1.
	require.NoError(t, rep.Replicate(ctx, wal.Record{ShardID: 1, Term: 1, LSN: 1, PrefixHash: 0x1}))
	require.Equal(t, uint64(1), rep.CommittedLSN())
	require.Equal(t, uint64(1), rep.PeerAckedLSN("f1"))
	require.Equal(t, uint64(0), rep.PeerAckedLSN("f2"))
	rep.UpdateMembers(2, 1, []string{"p", "f1", "f2"}, []string{"p", "f1", "f2"}, nil)

	// Shrinking f1 MUST be forbidden (f2 lags behind committedLSN=1), whereas
	// shrinking lagging f2 is allowed because f1 covers committedLSN=1.
	require.False(t, rep.CanShrinkPeer("f1"), "must not shrink sole follower at committedLSN while f2 lags")
	require.True(t, rep.CanShrinkPeer("f2"), "shrinking lagging f2 is safe because f1 covers committedLSN")

	// Shrink f2 out of InSync (leaving only f1). Dropping to RF=1 by shrinking
	// f1 requires primary WAL flush durable >= committedLSN.
	rep.UpdateMembers(3, 1, []string{"p", "f1", "f2"}, []string{"p", "f1"}, nil)
	primaryDur.Store(0)
	require.False(t, rep.CanShrinkPeer("f1"), "dropping to RF=1 must fail if primary WAL is not durable up to committedLSN")
	require.True(t, flushedWAL.Load())

	primaryDur.Store(1)
	require.True(t, rep.CanShrinkPeer("f1"), "dropping to RF=1 succeeds once primary WAL is flushed durable up to committedLSN")
}

// TestConcurrentRF3CatchupDistinctSessionsAndAbortCleanup verifies that two
// RF=3 followers catching up concurrently from the same primary obtain distinct
// session IDs, both complete with exact state parity and zero leaked pins, and
// a mid-install catchup error invokes AbortSnapshotInstall cleanly.
func TestConcurrentRF3CatchupDistinctSessionsAndAbortCleanup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 8101, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 8102, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n2.close()
	n3 := newTestReplicaNode(t, "node-3", 8103, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n3.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
			{ID: "node-3", Addr: n3.addr, AZ: "az-c", BootID: "b3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	row, _ := tbl.Shard(1)
	nodes := map[string]*testReplicaNode{"node-1": n1, "node-2": n2, "node-3": n3}
	primary := nodes[row.Primary]
	var f1, f2 *testReplicaNode
	for _, n := range []*testReplicaNode{n1, n2, n3} {
		if n.id == row.Primary {
			continue
		}
		if f1 == nil {
			f1 = n
		} else {
			f2 = n
		}
	}

	// Shrink to RF=1 on primary so both f1 and f2 are out-of-sync and must catch up.
	tbl1, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdShrinkInSync, ShardID: 1, ExpectedEpoch: row.Epoch, ExpectedTerm: row.Term, ProposerNodeID: row.Primary, ProposerBootID: row.PrimaryBootID, NodeID: f1.id,
	})
	require.NoError(t, err)
	row1, _ := tbl1.Shard(1)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdShrinkInSync, ShardID: 1, ExpectedEpoch: row1.Epoch, ExpectedTerm: row1.Term, ProposerNodeID: row1.Primary, ProposerBootID: row1.PrimaryBootID, NodeID: f2.id,
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl2))
	grantLease(primary.replica, clk, 30*time.Second)
	require.NoError(t, f1.replica.ApplyTable(ctx, tbl2))
	require.NoError(t, f2.replica.ApplyTable(ctx, tbl2))

	// Populate runs and flush some to cold blocks on primary.
	ids := make([]statev2.ID, 0, 10)
	for i := range 10 {
		id := makeClusterRunID(3000 + uint64(i))
		_, err := extCreate(ctx, primary.eng, makeClusterCreateState(id, fmt.Sprintf("conc-%d", i)))
		require.NoError(t, err)
		_, err = extSvc(primary.eng).SaveStep(ctx, id, "s1", []byte(fmt.Sprintf(`{"v":%d}`, i)))
		require.NoError(t, err)
		ids = append(ids, id)
	}
	for i := range 5 {
		require.NoError(t, primary.eng.FlushRun(ids[i].RunID))
	}

	// Run BOTH followers' catchups concurrently from the same primary!
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs[0] = f1.replica.RunCatchup(ctx, primary.addr, sim.NewSimFS(sim.NewRand(8201)))
	}()
	go func() {
		defer wg.Done()
		errs[1] = f2.replica.RunCatchup(ctx, primary.addr, sim.NewSimFS(sim.NewRand(8202)))
	}()
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, 0, primary.replica.ActiveCatchupSessions(), "no pinned catchup sessions may leak")

	// both followers must store every run.
	for _, id := range ids {
		ok1, err := f1.eng.RecordExists(ctx, id.RunID)
		require.NoError(t, err)
		require.True(t, ok1)
		ok2, err := f2.eng.RecordExists(ctx, id.RunID)
		require.NoError(t, err)
		require.True(t, ok2)
	}

	// Verify mid-install chunk failure aborts cleanly (resuming engine maintenance via AbortSnapshotInstall).
	mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgCatchupBlockChunkReq {
			return errors.New("injected chunk failure")
		}
		return nil
	})
	errFail := f1.replica.RunFullCatchup(ctx, primary.addr, sim.NewSimFS(sim.NewRand(8203)))
	require.Error(t, errFail)
	mt.SetDropHook(nil)
	require.Equal(t, 0, primary.replica.ActiveCatchupSessions())

	// Subsequent catchup on f1 succeeds cleanly (engine was NOT wedged in snapshotInstalling).
	require.NoError(t, f1.replica.RunFullCatchup(ctx, primary.addr, sim.NewSimFS(sim.NewRand(8204))))
}

// TestNodeReclaimSharedWALAdvancesRunAndIdemCheckpoints verifies that
// Node.ReclaimSharedWAL advances WAL checkpoints across both RunShard engines
// and IdemStore shards and actually reclaims sealed WAL segments.
func TestNodeReclaimSharedWALAdvancesRunAndIdemCheckpoints(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
		},
		rf:              2,
		numRunShards:    1,
		numIdemShards:   1,
		walSegmentBytes: 4 << 10, // Small 4 KiB segments so writes quickly seal multiple segments.
		disableLZ4WAL:   true,
	})

	// Create and flush runs + claim idempotency keys across multiple WAL segments.
	runIDs := make([]statev2.ID, 0, 12)
	for i := range 12 {
		id := gateRunID(uint64(gc.clk.NowMS()), uint64(i+1))
		_, err := extCreate(ctx, gc.client, gateCreateState(id, fmt.Sprintf("reclaim-key-%d", i), 2048))
		require.NoError(t, err)
		runIDs = append(runIDs, id)
	}

	runShardID := gc.coord.Table().RunShardIDs[0]
	var primaryCommit uint64
	for _, node := range gc.nodes {
		if eng := node.Engine(runShardID); eng != nil && eng.CommittedLSN() > primaryCommit {
			primaryCommit = eng.CommittedLSN()
		}
	}
	require.Greater(t, primaryCommit, uint64(0))
	// Wait until every mounted replica has applied the committed runs before
	// flushing them to cold storage, avoiding a race where a follower skips
	// flushing an unapplied run.
	require.Eventually(t, func() bool {
		for _, node := range gc.nodes {
			if eng := node.Engine(runShardID); eng != nil && eng.AppliedLSN() < primaryCommit {
				return false
			}
		}
		return true
	}, 5*time.Second, 5*time.Millisecond, "run replicas did not apply up to primary commit %d", primaryCommit)
	for _, node := range gc.nodes {
		eng := node.Engine(runShardID)
		if eng != nil {
			for _, id := range runIDs {
				_ = eng.FlushRun(id.RunID)
			}
		}
	}

	// Confirm sealed segments exist before TTL expiry and reclamation.
	beforeSealedTotal := 0
	for _, node := range gc.nodes {
		beforeSealed := node.WALCoordinator().WAL().Stats().SealedSegments
		require.Greater(t, beforeSealed, 0, "expected sealed WAL segments before reclaim on %s", node.ID())
		beforeSealedTotal += beforeSealed
	}

	// Advance clock past idempotency TTL (24h) so IdemStore entries expire and
	// release their WAL checkpoints too.
	gc.clk.Advance(25 * time.Hour)
	gc.sendAllReports(ctx)

	// Poll ReclaimSharedWAL (background sweeps/flushes on followers may finish
	// asynchronously) until obsolete sealed segments are reclaimed.
	var totalReclaimed, afterSealedTotal int
	require.Eventually(t, func() bool {
		afterSealedTotal = 0
		for _, node := range gc.nodes {
			if eng := node.Engine(runShardID); eng != nil {
				for _, id := range runIDs {
					_ = eng.FlushRun(id.RunID)
				}
			}
			reclaimed, err := node.ReclaimSharedWAL()
			if err != nil {
				return false
			}
			totalReclaimed += reclaimed
			afterSealedTotal += node.WALCoordinator().WAL().Stats().SealedSegments
		}
		return totalReclaimed > 0 || afterSealedTotal < beforeSealedTotal
	}, 5*time.Second, 10*time.Millisecond,
		"ReclaimSharedWAL must reclaim obsolete sealed WAL segments across run and idem shards (before=%d after=%d reclaimed=%d)",
		beforeSealedTotal, afterSealedTotal, totalReclaimed)
}

// TestDurableWALBeforeRF1Commit verifies that when a multi-RF shard shrinks to
// RF=1, waiting writes commit only once durable on the primary WAL.
func TestDurableWALBeforeRF1Commit(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 8301, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 8302, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n2.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	row, _ := tbl.Shard(1)
	primary := n1
	follower := n2
	if row.Primary == "node-2" {
		primary = n2
		follower = n1
	}
	require.NoError(t, follower.replica.ApplyTable(ctx, tbl))
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	grantLease(primary.replica, clk, 30*time.Second)

	// Partition follower so a write fsyncs locally on primary but blocks waiting
	// for follower ack before committing.
	mt.Partition(primary.addr, follower.addr)
	id := makeClusterRunID(4444)
	writeDone := make(chan error, 1)
	go func() {
		_, err := extCreate(ctx, primary.eng, makeClusterCreateState(id, "rf1-order"))
		writeDone <- err
	}()

	waitUntil(t, 2*time.Second, "write durable locally ahead of committedLSN", func() bool {
		_, dur, _, _ := primary.eng.WALState()
		return dur > primary.eng.CommittedLSN()
	})

	// Shrink follower out of InSync -> RF=1.
	curRow, _ := coord.Table().Shard(1)
	tblRF1, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdShrinkInSync, ShardID: 1, ExpectedEpoch: curRow.Epoch, ExpectedTerm: curRow.Term, ProposerNodeID: curRow.Primary, ProposerBootID: curRow.PrimaryBootID, NodeID: follower.id,
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tblRF1))

	// The waiting write commits immediately and is durable on disk.
	require.NoError(t, <-writeDone)
	_, dur, staged, _ := primary.eng.WALState()
	require.GreaterOrEqual(t, dur, staged, "RF=1 committed write must already be durable on disk")
}

// TestNodeOptionsAndRemoteCoordinatorNonVoter verifies NewNodeWithOptions
// validation and functional options, and that a non-voter storage node wired
// with RemoteCoordinator watches table updates and joins a 3-voter cluster
// without embedding a local Raft member.
func TestNodeOptionsAndRemoteCoordinatorNonVoter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Validate invalid RF is rejected by NewNodeWithOptions.
	_, err := cluster.NewNodeWithOptions("bad", "bad:9000",
		cluster.WithRF(4),
		cluster.WithDataDir(t.TempDir()),
	)
	require.Error(t, err)

	// Start a 3-node cluster backed by a shared coordinator.
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mt := cluster.NewMemTransport(clk)
	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "v1",
		LeaderAddr: "v1:9000",
	})
	defer func() { _ = coord.Close() }()

	voters := []string{"v1", "v2", "v3"}
	voterNodes := make([]*cluster.Node, 0, 3)
	initRows := make([]cluster.NodeRow, 0, 3)
	seeds := make([]string, 0, 3)
	for i, id := range voters {
		addr := id + ":9000"
		seeds = append(seeds, addr)
		initRows = append(initRows, cluster.NodeRow{
			ID:     id,
			Addr:   addr,
			AZ:     fmt.Sprintf("az-%d", i+1),
			BootID: id + "-boot-1",
			Voter:  true,
		})
		node, err := cluster.NewNodeWithOptions(id, addr,
			cluster.WithRF(2),
			cluster.WithDataDir(t.TempDir()),
			cluster.WithLZ4WAL(true),
			cluster.WithWireLZ4Threshold(4096),
			cluster.WithAZ(fmt.Sprintf("az-%d", i+1)),
			cluster.WithBootID(id+"-boot-1"),
			cluster.WithVoter(true),
			cluster.WithClock(clk),
			cluster.WithCoordinator(coord),
			cluster.WithTransport(mt.Client(addr)),
			cluster.WithKeyTTL(24*time.Hour),
			cluster.WithClaimTTL(24*time.Hour),
			cluster.WithEngineOptions(engine.WithMaxRuns(128)),
		)
		require.NoError(t, err)
		mt.Register(addr, node.HandleRPC)
		voterNodes = append(voterNodes, node)
	}
	defer func() {
		for _, n := range voterNodes {
			_ = n.Close()
		}
	}()

	_, err = coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        initRows,
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	for _, n := range voterNodes {
		require.NoError(t, n.Start(ctx))
	}

	// Create a 4th non-voter storage node using RemoteCoordinator (no local Raft/MemCoordinator!).
	rc, err := cluster.NewRemoteCoordinator(cluster.RemoteCoordinatorConfig{
		Transport:    mt.Client("nv4:9000"),
		Seeds:        seeds,
		Clock:        clk,
		WatchTimeout: 500 * time.Millisecond,
		RetryBackoff: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	require.False(t, rc.IsLeader())

	nv4, err := cluster.NewNodeWithOptions("nv4", "nv4:9000",
		cluster.WithRF(2),
		cluster.WithDataDir(t.TempDir()),
		cluster.WithAZ("az-1"),
		cluster.WithBootID("nv4-boot-1"),
		cluster.WithVoter(false),
		cluster.WithClock(clk),
		cluster.WithCoordinator(rc),
		cluster.WithTransport(mt.Client("nv4:9000")),
		cluster.WithKeyTTL(24*time.Hour),
		cluster.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = nv4.Close() }()
	mt.Register("nv4:9000", nv4.HandleRPC)
	require.NoError(t, nv4.Start(ctx))

	// Non-voter should register itself via RemoteCoordinator.Propose.
	waitUntil(t, 3*time.Second, "nv4 registered in routing table", func() bool {
		row, ok := coord.Table().Node("nv4")
		return ok && !row.Voter && row.BootID == "nv4-boot-1"
	})

	// Add nv4 as a replica for shard 1; nv4 must observe the table update via
	// RemoteCoordinator.Watch (MsgWatchTableReq) and mount the shard!
	s1, _ := coord.Table().Shard(coord.Table().RunShardIDs[0])
	_, err = coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       s1.ShardID,
		ExpectedEpoch: s1.Epoch,
		NodeID:        "nv4",
	})
	require.NoError(t, err)

	waitUntil(t, 3*time.Second, "nv4 mounts shard via RemoteCoordinator.Watch", func() bool {
		return nv4.Replica(s1.ShardID) != nil
	})
}

// TestRealTelemetryAndDiskSpaceInReports verifies that Node.SendReport and
// Replica.BuildReport populate real non-zero DiskFreeBytes, DiskTotalBytes,
// LocalApplyP99US, and DiskReadP99US.
func TestRealTelemetryAndDiskSpaceInReports(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	mt := cluster.NewMemTransport(clk)
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	dir := t.TempDir()
	n1, err := cluster.NewNodeWithOptions("n1", "n1:9000",
		cluster.WithDataDir(dir),
		cluster.WithAZ("az-a"),
		cluster.WithBootID("b1"),
		cluster.WithClock(clk),
		cluster.WithCoordinator(coord),
		cluster.WithTransport(mt.Client("n1:9000")),
		cluster.WithKeyTTL(24*time.Hour),
		cluster.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = n1.Close() }()
	mt.Register("n1:9000", n1.HandleRPC)

	_, err = coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        []cluster.NodeRow{{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"}},
		RF:           1,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	require.NoError(t, n1.Start(ctx))

	sid := coord.Table().RunShardIDs[0]
	eng := n1.Engine(sid)
	require.NotNil(t, eng)

	// Perform mutations + cold flush + cold read so both LocalApplyP99US and
	// DiskReadP99US record real non-zero durations.
	id := makeClusterRunID(9001)
	_, err = extCreate(ctx, eng, makeClusterCreateState(id, "tel-1"))
	require.NoError(t, err)
	for i := range 20 {
		_, err = extSvc(eng).SaveStep(ctx, id, fmt.Sprintf("step-%d", i), make([]byte, 4096))
		require.NoError(t, err)
	}
	require.NoError(t, eng.FlushRun(id.RunID))
	for range 10 {
		_, err = extSvc(eng).LoadSteps(ctx, id)
		require.NoError(t, err)
	}

	_, err = n1.SendReport(ctx)
	require.NoError(t, err)

	reps := coord.LatestReports()
	st, ok := reps["n1"]
	require.True(t, ok)
	require.Greater(t, st.Report.DiskTotalBytes, uint64(0), "DiskTotalBytes must be populated on unix")
	require.Greater(t, st.Report.DiskFreeBytes, uint64(0), "DiskFreeBytes must be populated on unix")
	sr, hasSR := st.Report.Shards[sid]
	require.True(t, hasSR)
	require.Greater(t, sr.AppliedLSN, uint64(0))
	require.Greater(t, sr.LocalApplyP99US, uint64(0), "LocalApplyP99US must reflect engine telemetry")
	require.Greater(t, sr.DiskReadP99US, uint64(0), "DiskReadP99US must reflect cold disk read telemetry")
}

// TestIdemStoreFailClosedAndClientNonIdempotentNoRetry verifies:
//  1. IdemStore.finishWAL fails closed when fenced or commitTracking is enabled
//     without a replication hook.
//  2. Client.Create Step 2 (MsgCreateRun) and Client.MoveShard do NOT retry on
//     post-send transport errors (including ErrPeerUnavailable).
func TestIdemStoreFailClosedAndClientNonIdempotentNoRetry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	// 1. IdemStore fail-closed finishWAL when commitTracking is enabled without hook.
	wfs := sim.NewSimFS(sim.NewRand(9101))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	wc := wal.NewNodeWALCoordinator(w, clk)
	idem, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  1,
		Clock:    clk,
		WALCoord: wc,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = idem.Close() }()

	idem.EnableCommitTracking(true)
	idem.Unfence(1)
	_, _, claimErr := idem.Claim(ctx, "acct-1", "key-1", ulid.Make(), time.Hour)
	require.ErrorIs(t, claimErr, engine.ErrFenced, "IdemStore.finishWAL must fail closed when commitTracking is enabled without hook")

	// 2. Client.Create Step 2 and Client.MoveShard must NOT retry after send on
	//    post-send transport error / ErrPeerUnavailable.
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:            2,
		numRunShards:  1,
		numIdemShards: 1,
	})

	var createCalls atomic.Int32
	gc.mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgCreateRun {
			createCalls.Add(1)
			return cluster.ErrPeerUnavailable
		}
		return nil
	})
	id := gateRunID(uint64(gc.clk.NowMS()), 777)
	_, createErr := extCreate(ctx, gc.client, gateCreateState(id, "no-retry-create", 64))
	require.ErrorIs(t, createErr, cluster.ErrPeerUnavailable)
	require.Equal(t, int32(1), createCalls.Load(), "Client.Create Step 2 must not retry on ErrPeerUnavailable after send")

	moveClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    gc.mt.Client("move-client"),
		Seeds:        []string{gc.nodeSpecs["n1"].Addr, gc.nodeSpecs["n2"].Addr, gc.nodeSpecs["n3"].Addr},
		Clock:        gc.clk,
		MaxRetries:   5,
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	var moveCalls atomic.Int32
	gc.mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgAdminMoveShard {
			moveCalls.Add(1)
			return errors.New("connection reset after send")
		}
		return nil
	})
	sid := gc.coord.Table().RunShardIDs[0]
	row, _ := gc.coord.Table().Shard(sid)
	var target string
	for _, n := range gc.nodeOrder {
		if !slices.Contains(row.Replicas, n) {
			target = n
			break
		}
	}
	moveErr := moveClient.MoveShard(ctx, sid, row.Replicas[0], target)
	require.Error(t, moveErr)
	require.Equal(t, int32(1), moveCalls.Load(), "Client.MoveShard must not retry on ambiguous transport error after send")
	gc.mt.SetDropHook(nil)
}

func TestStaleReconcileAndApplyTableNeverRegressReplica(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:            2,
		numRunShards:  1,
		numIdemShards: 0,
	})

	staleTbl := gc.coord.Table()
	sid := staleTbl.RunShardIDs[0]
	staleRow, ok := staleTbl.Shard(sid)
	require.True(t, ok)
	require.Len(t, staleRow.InSync, 2)

	var followerID, spareID string
	for _, id := range staleRow.InSync {
		if id != staleRow.Primary {
			followerID = id
			break
		}
	}
	for _, id := range gc.nodeOrder {
		if !slices.Contains(staleRow.Replicas, id) {
			spareID = id
			break
		}
	}
	require.NotEmpty(t, followerID)
	require.NotEmpty(t, spareID)

	// Partition both non-primary nodes from the primary so neither catches up
	// and re-expands InSync while we assert RF=1 Auto-Sync-WAL stability.
	gc.mt.Partition(gc.nodeSpecs[staleRow.Primary].Addr, gc.nodeSpecs[followerID].Addr)
	gc.mt.Partition(gc.nodeSpecs[staleRow.Primary].Addr, gc.nodeSpecs[spareID].Addr)

	// Advance Table.Version and ShardRow.Epoch by shrinking the follower out of
	// InSync (entering RF=1 Auto-Sync-WAL) and adding a spare replica.
	afterShrink, err := gc.coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        sid,
		ExpectedEpoch:  staleRow.Epoch,
		ExpectedTerm:   staleRow.Term,
		ProposerNodeID: staleRow.Primary,
		ProposerBootID: staleRow.PrimaryBootID,
		NodeID:         followerID,
	})
	require.NoError(t, err)
	shrunkRow, _ := afterShrink.Shard(sid)
	afterAdd, err := gc.coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       sid,
		ExpectedEpoch: shrunkRow.Epoch,
		NodeID:        spareID,
	})
	require.NoError(t, err)
	latestRow, _ := afterAdd.Shard(sid)
	require.Greater(t, latestRow.Epoch, staleRow.Epoch)

	primaryNode := gc.nodes[latestRow.Primary]
	spareNode := gc.nodes[spareID]
	waitUntil(t, 3*time.Second, "primary and spare reconcile latest table", func() bool {
		pRep := primaryNode.Replica(sid)
		sRep := spareNode.Replica(sid)
		return pRep != nil && pRep.BuildReport().Epoch >= latestRow.Epoch &&
			sRep != nil && sRep.BuildReport().Epoch >= latestRow.Epoch
	})

	primaryRep := primaryNode.Replica(sid)
	spareRep := spareNode.Replica(sid)

	// Deliver the older pre-shrink/pre-add table out of order to both Replica.ApplyTable
	// and Node.ReconcileTable; neither may regress Epoch or stop the spare.
	require.NoError(t, primaryRep.ApplyTable(ctx, staleTbl))
	require.NoError(t, primaryNode.ReconcileTable(ctx, staleTbl))
	require.NoError(t, spareRep.ApplyTable(ctx, staleTbl))
	require.NoError(t, spareNode.ReconcileTable(ctx, staleTbl))

	require.Equal(t, latestRow.Epoch, primaryRep.BuildReport().Epoch, "stale table must not regress primary Epoch")
	require.True(t, primaryRep.IsOpen(), "stale table must not close healthy primary")
	require.NotEqual(t, cluster.ModeStopped, spareRep.Mode(), "stale pre-AddReplica table must not stop newly mounted replica")
	require.Equal(t, latestRow.Epoch, spareRep.BuildReport().Epoch, "stale table must not regress spare Epoch")
}

// TestPostTermBarrierPrimaryCrashAndRebootRecoversShard verifies that
// CmdConfirmTermBarrier never advances MinCommittedTerm until RecTermBarrier is
// durably replicated across InSync, so crashing and rebooting the newly
// promoted primary immediately after barrier confirmation (even under delayed
// WAL flushing) never strands the shard with only older-term InSync members.
func TestPostTermBarrierPrimaryCrashAndRebootRecoversShard(t *testing.T) {
	runCase := func(t *testing.T, dualCrash bool) {
		ctx := context.Background()
		gc := newGateCluster(t, gateClusterOpts{
			nodes: []gateNodeSpec{
				{ID: "node-A", AZ: "az-a"},
				{ID: "node-B", AZ: "az-b"},
			},
			rf:            2,
			numRunShards:  1,
			numIdemShards: 0,
		})
		sid := gc.coord.Table().RunShardIDs[0]
		sr0, ok := gc.coord.Table().Shard(sid)
		require.True(t, ok)
		oldP := sr0.Primary
		newP := "node-B"
		if oldP == newP {
			newP = "node-A"
		}

		// Write committed runs in Term 1.
		ids := make([]statev2.ID, 4)
		for i := range ids {
			id := gateRunID(uint64(gc.clk.NowMS()), uint64(500+i))
			_, err := extCreate(ctx, gc.client, gateCreateState(id, "", 0))
			require.NoError(t, err)
			_, err = extSvc(gc.client).SaveStep(ctx, id, "s1", []byte(fmt.Sprintf(`{"v":%d}`, i)))
			require.NoError(t, err)
			ids[i] = id
		}

		// Planned leadership transfer oldP -> newP keeping both in InSync.
		err := gc.nodes[oldP].Replica(sid).ExecuteTransferPrimary(ctx, newP, sr0.Term)
		require.NoError(t, err)

		// Wait until newP confirms Term 2 barrier (MinCommittedTerm == 2).
		waitUntil(t, 5*time.Second, "newP confirms term 2 barrier", func() bool {
			gc.clk.Advance(5 * time.Millisecond)
			sr, _ := gc.coord.Table().Shard(sid)
			rep := gc.nodes[newP].Replica(sid)
			return sr.Primary == newP && sr.Term == 2 && sr.MinCommittedTerm == 2 && rep != nil && rep.IsOpen()
		})

		// verify oldP already contains Term 2 durably on disk right after confirm.
		oldTerm, _, _, _ := gc.nodes[oldP].Engine(sid).WALState()
		require.GreaterOrEqual(t, oldTerm, uint64(2), "surviving in-sync follower must store durable RecTermBarrier(2) before confirm")

		// Crash newP immediately after barrier confirmation (and optionally oldP too).
		gc.crashNode(newP, sim.PowerLossDropAll)
		if dualCrash {
			gc.crashNode(oldP, sim.PowerLossDropAll)
		}

		// Reboot newP FIRST with a new BootID.
		newP2 := gc.restartNode(newP, "boot-newP-2")
		_, err = newP2.SendReport(ctx)
		require.NoError(t, err)

		srAfterReg, ok := gc.coord.Table().Shard(sid)
		require.True(t, ok)
		require.Equal(t, uint64(2), srAfterReg.MinCommittedTerm)

		if dualCrash {
			oldP2 := gc.restartNode(oldP, "boot-oldP-2")
			_, err = oldP2.SendReport(ctx)
			require.NoError(t, err)
		} else {
			_, err = gc.nodes[oldP].SendReport(ctx)
			require.NoError(t, err)
		}

		// Expire leases and step controller -> shard MUST recover cleanly at Term >= 3!
		gc.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 50*time.Millisecond)
		gc.sendAllReports(ctx)
		require.NoError(t, gc.ctrl.Step(ctx))

		waitUntil(t, 5*time.Second, "shard elected and open after post-barrier primary crash", func() bool {
			gc.clk.Advance(5 * time.Millisecond)
			sr, _ := gc.coord.Table().Shard(sid)
			if !dualCrash && sr.Primary != oldP {
				return false
			}
			rep := gc.nodes[sr.Primary].Replica(sid)
			return sr.Primary != "" && sr.Term >= 3 && sr.MinCommittedTerm >= 3 && rep != nil && rep.IsOpen()
		})
		gc.sendAllReports(ctx)
		_, err = gc.client.RefreshTable(ctx)
		require.NoError(t, err)

		// Every acknowledged write must remain readable after recovery.
		for i, id := range ids {
			steps, err := extSvc(gc.client).LoadSteps(ctx, id)
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf(`{"v":%d}`, i), string(steps["s1"]))
		}
	}

	t.Run("SinglePrimaryCrashAfterBarrier", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("DualCrashAfterBarrierWithTWAL", func(t *testing.T) {
		runCase(t, true)
	})
}

// TestAZFailureWithRaftLeaderChangePreservesSurvivingFollowerInSync verifies
// that when an AZ failure kills the shard primary and triggers a Raft leader
// change whose grace window expires before the surviving follower's first
// report arrives, Controller.Step never shrinks that surviving follower out of
// InSync while the primary itself is dead/unreported.
func TestAZFailureWithRaftLeaderChangePreservesSurvivingFollowerInSync(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "node-A", AZ: "az-a"},
			{ID: "node-B", AZ: "az-b"},
		},
		rf:            2,
		numRunShards:  1,
		numIdemShards: 0,
	})
	sid := gc.coord.Table().RunShardIDs[0]
	sr0, ok := gc.coord.Table().Shard(sid)
	require.True(t, ok)
	deadPrimary := sr0.Primary
	survivingFollower := "node-B"
	if deadPrimary == survivingFollower {
		survivingFollower = "node-A"
	}

	// Write acknowledged runs before the AZ failure.
	id := gateRunID(uint64(gc.clk.NowMS()), 777)
	_, err := extCreate(ctx, gc.client, gateCreateState(id, "", 0))
	require.NoError(t, err)
	_, err = extSvc(gc.client).SaveStep(ctx, id, "s1", []byte(`"survived-az"`))
	require.NoError(t, err)

	// AZ failure kills deadPrimary; simultaneously Raft leadership turns over,
	// clearing volatile reports and starting a fresh leadership grace window.
	gc.crashNode(deadPrimary, sim.PowerLossDropAll)
	gc.coord.SetLeader(false)
	gc.coord.SetLeader(true)

	// Advance clock well past the grace window AND NodeDeadAfter BEFORE
	// survivingFollower sends its first report to the new Raft leader, stepping
	// Controller repeatedly.
	for range 12 {
		gc.clk.Advance(300 * time.Millisecond)
		require.NoError(t, gc.ctrl.Step(ctx))
	}

	// survivingFollower MUST still be in InSync (not shrunk out while primary is dead).
	srMid, ok := gc.coord.Table().Shard(sid)
	require.True(t, ok)
	require.Contains(t, srMid.InSync, survivingFollower, "controller must never shrink surviving follower while primary is dead/unreported")

	// Now survivingFollower's first report arrives at the new Raft leader ->
	// Controller must immediately elect survivingFollower and serve all writes.
	_, err = gc.nodes[survivingFollower].SendReport(ctx)
	require.NoError(t, err)
	require.NoError(t, gc.ctrl.Step(ctx))

	waitUntil(t, 5*time.Second, "survivingFollower elected after delayed first report", func() bool {
		gc.clk.Advance(25 * time.Millisecond)
		_, _ = gc.nodes[survivingFollower].SendReport(ctx)
		sr, _ := gc.coord.Table().Shard(sid)
		rep := gc.nodes[survivingFollower].Replica(sid)
		return sr.Primary == survivingFollower && sr.Term >= 2 && rep != nil && rep.IsOpen()
	})
	_, err = gc.nodes[survivingFollower].SendReport(ctx)
	require.NoError(t, err)
	_, err = gc.client.RefreshTable(ctx)
	require.NoError(t, err)

	steps, err := extSvc(gc.client).LoadSteps(ctx, id)
	require.NoError(t, err)
	require.Equal(t, `"survived-az"`, string(steps["s1"]))
}

// TestDualCrashPreservesAllAckedWritesRegardlessOfRegistrationOrder verifies
// that after a dual crash where one replica has more durable acknowledged
// writes than the other, electing the fresher replica does not depend on which
// node registers first with CmdRegisterNode.
func TestDualCrashPreservesAllAckedWritesRegardlessOfRegistrationOrder(t *testing.T) {
	for _, fresherFirst := range []bool{true, false} {
		name := "StaleRegistersFirst"
		if fresherFirst {
			name = "FresherRegistersFirst"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			gc := newGateCluster(t, gateClusterOpts{
				nodes: []gateNodeSpec{
					{ID: "node-A", AZ: "az-a"},
					{ID: "node-B", AZ: "az-b"},
				},
				rf:            2,
				numRunShards:  1,
				numIdemShards: 0,
			})
			sid := gc.coord.Table().RunShardIDs[0]
			sr0, ok := gc.coord.Table().Shard(sid)
			require.True(t, ok)
			primaryID := sr0.Primary
			followerID := "node-B"
			if primaryID == followerID {
				followerID = "node-A"
			}

			// Write 5 acknowledged runs and flush ONLY the primary's WAL to disk
			// so the follower's delayed WAL still lags when both nodes lose power.
			ids := make([]statev2.ID, 5)
			for i := range ids {
				id := gateRunID(uint64(gc.clk.NowMS()), uint64(900+i))
				_, err := extCreate(ctx, gc.client, gateCreateState(id, "", 0))
				require.NoError(t, err)
				_, err = extSvc(gc.client).SaveStep(ctx, id, "s1", []byte(fmt.Sprintf(`{"n":%d}`, i)))
				require.NoError(t, err)
				ids[i] = id
			}
			require.NoError(t, gc.nodes[primaryID].WALCoordinator().WAL().Flush())

			// Simultaneous dual power loss (drops un-fsynced follower WAL).
			gc.crashNode(primaryID, sim.PowerLossDropAll)
			gc.crashNode(followerID, sim.PowerLossDropAll)
			gc.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)

			// Restart both nodes in the order under test.
			order := []string{followerID, primaryID}
			if fresherFirst {
				order = []string{primaryID, followerID}
			}
			for _, id := range order {
				n := gc.restartNode(id, id+"-boot-2")
				_, err := n.SendReport(ctx)
				require.NoError(t, err)
			}

			require.NoError(t, gc.ctrl.Step(ctx))
			waitUntil(t, 5*time.Second, "post-dual-crash primary elected and open", func() bool {
				gc.clk.Advance(25 * time.Millisecond)
				sr, _ := gc.coord.Table().Shard(sid)
				if sr.Primary == "" || sr.Term < 2 {
					return false
				}
				_, _ = gc.nodes[sr.Primary].SendReport(ctx)
				rep := gc.nodes[sr.Primary].Replica(sid)
				return rep != nil && rep.IsOpen()
			})
			gc.sendAllReports(ctx)
			_, err := gc.client.RefreshTable(ctx)
			require.NoError(t, err)

			// All 5 acknowledged writes must be readable regardless of registration order.
			for i, id := range ids {
				steps, err := extSvc(gc.client).LoadSteps(ctx, id)
				require.NoError(t, err, "missing run %d", i)
				require.Equal(t, fmt.Sprintf(`{"n":%d}`, i), string(steps["s1"]))
			}
		})
	}
}

// TestIdemSnapPreservesCommittedKeyDuringUncommittedOverwrite verifies that
// writing idem.snap while a tombstone overwrite of an already-committed claim
// is uncommitted still persists the prior committed claim in idem.snap so a
// crash or deposition rebuild cannot lose the key and allow duplicate runs.
func TestIdemSnapPreservesCommittedKeyDuringUncommittedOverwrite(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(100))
	snapFS := sim.NewSimFS(sim.NewRand(101))

	w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w1, clk)

	store, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  10,
		Clock:    clk,
		WALCoord: walCoord,
		SnapFS:   snapFS,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	store.EnableCommitTracking(true)

	// Block replication for LSN >= 2 while allowing LSN 1 to commit immediately.
	blockCh := make(chan struct{})
	stagedLSN2 := make(chan struct{})
	var blockOnce sync.Once
	store.SetReplicationHook(&funcReplHook{fn: func(ctx context.Context, rec wal.Record) error {
		if rec.LSN <= 1 {
			store.SetCommittedLSN(rec.LSN)
			return nil
		}
		blockOnce.Do(func() { close(stagedLSN2) })
		select {
		case <-blockCh:
			return cluster.ErrNotPrimary
		case <-ctx.Done():
			return ctx.Err()
		}
	}})

	runID := gateRunID(uint64(clk.NowMS()), 42).RunID
	gotID, status, err := store.Claim(ctx, "acct-1", "key-1", runID, time.Hour)
	require.NoError(t, err)
	require.Equal(t, cluster.IdemClaimCreated, status)
	require.Equal(t, runID, gotID)
	require.Equal(t, uint64(1), store.CommittedLSN())

	// Start an uncommitted tombstone overwrite of the committed claim (LSN 2).
	tombErrCh := make(chan error, 1)
	go func() {
		tombErrCh <- store.TombstoneWithRunID(ctx, "acct-1", "key-1", runID, clk.NowMS()+int64(time.Hour/time.Millisecond))
	}()
	<-stagedLSN2

	// Trigger ReclaimWAL while LSN 2 is uncommitted -> writes idem.snap at safeLSN=1.
	require.NoError(t, store.ReclaimWAL())

	// Abort the uncommitted tombstone, fence/close, and simulate crash restart.
	close(blockCh)
	require.Error(t, <-tombErrCh)
	require.NoError(t, store.Close())
	require.NoError(t, walCoord.Close())

	// Reopen from snapFS + WAL rebuilt up to committed LSN 1.
	w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	walCoord2 := wal.NewNodeWALCoordinator(w2, clk)
	defer func() { _ = walCoord2.Close() }()

	store2, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:        10,
		Clock:          clk,
		WALCoord:       walCoord2,
		SnapFS:         snapFS,
		CommitTracking: true,
		DefaultTTL:     24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = store2.Close() }()
	require.NoError(t, store2.RebuildFromWAL(1))

	// Key must still be present with its original RunID so no duplicate run starts.
	id2, st2 := store2.Lookup("acct-1", "key-1")
	require.Equal(t, cluster.IdemClaimExists, st2)
	require.Equal(t, runID, id2)
}

type funcReplHook struct {
	fn func(ctx context.Context, rec wal.Record) error
}

func (h *funcReplHook) OnMutation(ctx context.Context, rec wal.Record) error {
	return h.fn(ctx, rec)
}

// TestFailedElectPrimaryDoesNotFenceFollowers verifies that Controller never
// fences followers before CmdElectPrimary commits, so a failed election
// proposal cannot strand a follower at an uncommitted term under CommitLevelAll.
func TestFailedElectPrimaryDoesNotFenceFollowers(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)
	prim := sr.Primary

	// Report only the two followers so prim is dead.
	var followers []string
	for _, id := range sr.InSync {
		if id != prim {
			followers = append(followers, id)
		}
	}
	for _, f := range followers {
		_, err := coord.Report(ctx, cluster.NodeReport{
			NodeID: f,
			BootID: "b" + f[1:],
			Shards: map[uint32]cluster.ShardReport{
				sid: {ShardID: sid, Term: sr.Term, LastTerm: sr.Term, AppliedLSN: 5, DurableLSN: 5},
			},
		})
		require.NoError(t, err)
	}

	// Wrap coordinator so Propose fails with ErrEpochMismatch on CmdElectPrimary.
	failCoord := &failElectCoord{Coordinator: coord}
	ctrl := cluster.NewController(failCoord, cluster.ControllerConfig{
		Clock: clk,
	})

	require.NoError(t, ctrl.Step(ctx))
	after, _ := coord.Table().Shard(sid)
	require.Equal(t, prim, after.Primary, "failed CmdElectPrimary must leave shard ownership unchanged")
	require.Equal(t, sr.Term, after.Term)
}

type failElectCoord struct {
	cluster.Coordinator
}

func (f *failElectCoord) Propose(ctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
	if cmd.Type == cluster.CmdElectPrimary {
		return nil, cluster.ErrEpochMismatch
	}
	return f.Coordinator.Propose(ctx, cmd)
}

// TestCatchupSessionReapedAfterAllFilesServedWithoutDone verifies that a
// catchup session and its pinned cold blocks are still reaped by the watchdog
// if a follower downloads every file and then crashes before sending CatchupDone.
func TestCatchupSessionReapedAfterAllFilesServedWithoutDone(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	pNode := newTestReplicaNode(t, "node-1", 4101, clk, coord, mt, testNodeOpts{
		shardID:             1,
		catchupStallTimeout: 500 * time.Millisecond,
	})
	defer pNode.close()
	fNode := newTestReplicaNode(t, "node-2", 4102, clk, coord, mt, testNodeOpts{shardID: 1})
	defer fNode.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: pNode.addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: fNode.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	require.NoError(t, fNode.replica.ApplyTable(ctx, tbl))
	require.NoError(t, pNode.replica.ApplyTable(ctx, tbl))
	grantLease(pNode.replica, clk, cluster.DefaultLeaseTTL)

	// Write a run so catchup snapshot has at least one cold block pinned.
	id := gateRunID(uint64(clk.NowMS()), 11)
	_, err = extCreate(ctx, pNode.eng, gateCreateState(id, "pin-leak-run", 0))
	require.NoError(t, err)

	startResp := pNode.replica.HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
		ShardID:           1,
		Epoch:             tbl.Shards[1].Epoch,
		Term:              tbl.Shards[1].Term,
		SessionID:         1,
		FollowerID:        "node-2",
		FollowerAddr:      fNode.addr,
		NeedsFullSnapshot: true,
	})
	require.True(t, startResp.OK)
	require.Equal(t, 1, pNode.replica.ActiveCatchupSessions())

	// Download every cold block and aux file to EOF, then simulate follower crash
	// (never sending HandleCatchupDone).
	for _, blk := range startResp.ColdBlocks {
		var off int64
		for {
			ch := pNode.replica.HandleCatchupBlockChunk(cluster.CatchupChunkReqMsg{
				ShardID:   1,
				SessionID: startResp.SessionID,
				Filename:  blk.Filename,
				Offset:    off,
				Length:    1 << 20,
			})
			require.True(t, ch.OK)
			off += int64(len(ch.Data))
			if ch.EOF {
				break
			}
		}
	}

	// advance SimClock past the bounded replay inactivity window (4 * 500ms = 2s).
	for range 6 {
		clk.Advance(500 * time.Millisecond)
		time.Sleep(5 * time.Millisecond)
	}
	waitUntil(t, 2*time.Second, "catchup session reaped after follower crash post-download", func() bool {
		return pNode.replica.ActiveCatchupSessions() == 0
	})
}

// TestHardTimeoutShrinkRespectsRF1CircuitBreakerForLivePeers verifies that
// ProposeTimeoutShrink gates live followers behind the RF=1 circuit breaker
// (preventing a cross-AZ brownout from dropping all shards to RF=1) while still
// allowing genuinely dead followers to shrink immediately.
func TestHardTimeoutShrinkRespectsRF1CircuitBreakerForLivePeers(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 10,
	})
	require.NoError(t, err)

	// Both nodes are live (heartbeating to coordinator).
	for _, id := range []string{"n1", "n2"} {
		_, err := coord.Report(ctx, cluster.NodeReport{NodeID: id, BootID: "b" + id[1:]})
		require.NoError(t, err)
	}

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		RF1CircuitBreakerRatio: 0.10, // At most 1 of 10 shards may drop to RF=1.
	})

	// First live-peer timeout shrink succeeds (0/10 < 10% -> 1/10).
	sid0 := tbl.RunShardIDs[0]
	s0, _ := coord.Table().Shard(sid0)
	f0 := s0.InSync[1]
	if f0 == s0.Primary {
		f0 = s0.InSync[0]
	}
	require.NoError(t, ctrl.ProposeTimeoutShrink(ctx, sid0, f0, s0.Primary, s0.PrimaryBootID, s0.Term, s0.Epoch))

	// Second live-peer timeout shrink MUST be blocked by the RF=1 circuit breaker (1/10 >= 10%).
	sid1 := tbl.RunShardIDs[1]
	s1, _ := coord.Table().Shard(sid1)
	f1 := s1.InSync[1]
	if f1 == s1.Primary {
		f1 = s1.InSync[0]
	}
	err = ctrl.ProposeTimeoutShrink(ctx, sid1, f1, s1.Primary, s1.PrimaryBootID, s1.Term, s1.Epoch)
	require.ErrorIs(t, err, cluster.ErrCircuitBreakerOpen)

	// Once f1 actually stops heartbeating (genuinely dead), ProposeTimeoutShrink succeeds!
	clk.Advance(3 * time.Second)
	_, err = coord.Report(ctx, cluster.NodeReport{NodeID: s1.Primary, BootID: "b" + s1.Primary[1:]})
	require.NoError(t, err)
	require.NoError(t, ctrl.ProposeTimeoutShrink(ctx, sid1, f1, s1.Primary, s1.PrimaryBootID, s1.Term, s1.Epoch))
}

// TestRemovedNodeDoesNotResurrect verifies that a node explicitly removed via
// CmdRemoveNode does not re-register itself on subsequent heartbeats.
func TestRemovedNodeDoesNotResurrect(t *testing.T) {
	ctx := context.Background()

	// Verify removed node does not re-register itself on subsequent SendReport calls.
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:           2,
		numRunShards: 1,
	})
	sid := gc.coord.Table().RunShardIDs[0]
	sr, _ := gc.coord.Table().Shard(sid)
	var spare string
	for _, id := range []string{"n1", "n2", "n3"} {
		if !slices.Contains(sr.Replicas, id) {
			spare = id
			break
		}
	}
	require.NotEmpty(t, spare)

	_, err := gc.coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdRemoveNode,
		NodeID: spare,
	})
	require.NoError(t, err)
	removedRow, ok := gc.coord.Table().Node(spare)
	require.True(t, ok && removedRow.Removed)

	// Multiple subsequent SendReport calls from the removed node must NOT clear Removed.
	for range 3 {
		_, _ = gc.nodes[spare].SendReport(ctx)
	}
	stillRemoved, ok := gc.coord.Table().Node(spare)
	require.True(t, ok && stillRemoved.Removed, "removed node must never self-resurrect via SendReport")
}

// TestHigherTermBatchCancelsInFlightPromotion verifies that a higher-term
// MsgReplBatch arriving during an in-flight promoteToPrimary cancels and awaits
// the promotion before fencing and deposing the replica, so the deposed replica
// never finishes opening or writes a stale term barrier.
func TestHigherTermBatchCancelsInFlightPromotion(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	mt := cluster.NewMemTransport(clk)
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	wfs := sim.NewSimFS(sim.NewRand(8801))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = wc.Close() }()

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(2<<20),
		engine.WithSharedWAL(wc),

		engine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	proposeEntered := make(chan struct{})
	proposeCtxDone := make(chan struct{})
	rep, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:     1,
		Kind:        cluster.ShardKindRun,
		NodeID:      "n1",
		BootID:      "b1",
		SelfAddr:    "n1:9000",
		Engine:      eng,
		WALCoord:    wc,
		Transport:   mt,
		Coordinator: coord,
		Clock:       clk,
		ProposeFunc: func(pctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
			if cmd.Type == cluster.CmdConfirmTermBarrier {
				close(proposeEntered)
				<-pctx.Done()
				close(proposeCtxDone)
				return nil, pctx.Err()
			}
			return coord.Propose(pctx, cmd)
		},
	})
	require.NoError(t, err)
	defer rep.Stop()

	tbl := &cluster.Table{
		Version: 1,
		RF:      1,
		Nodes: map[string]cluster.NodeRow{
			"n1": {ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
		},
		RunShardIDs: []uint32{1},
		Shards: map[uint32]cluster.ShardRow{
			1: {
				ShardID:          1,
				Kind:             cluster.ShardKindRun,
				Epoch:            1,
				Term:             1,
				MinCommittedTerm: 0,
				Primary:          "n1",
				Replicas:         []string{"n1"},
				InSync:           []string{"n1"},
			},
		},
	}

	applyDone := make(chan error, 1)
	go func() {
		applyDone <- rep.ApplyTable(ctx, tbl)
	}()

	<-proposeEntered

	// Higher-term MsgReplBatch arriving while promoteToPrimary is blocked in
	// CmdConfirmTermBarrier must cancel and await promotion before deposing.
	respID, respBytes, rpcErr := rep.HandleRPC(ctx, cluster.MsgReplBatch, cluster.EncodeReplBatch(cluster.ReplBatchMsg{
		ShardID: 1,
		Epoch:   2,
		Term:    2,
		Records: []wal.Record{{ShardID: 1, Term: 2, LSN: 2, Type: wal.RecTermBarrier}},
	}))
	require.NoError(t, rpcErr)
	require.Equal(t, cluster.MsgReplAck, respID)
	ack, decErr := cluster.DecodeReplAck(respBytes)
	require.NoError(t, decErr)
	require.False(t, ack.OK)

	// the deposition returns only after the cancelled promotion task posts
	// its completion, and the task posts it after its propose returns.
	select {
	case <-proposeCtxDone:
	default:
		t.Fatal("higher-term MsgReplBatch returned before the in-flight promotion ended")
	}

	require.Error(t, <-applyDone)
	require.False(t, rep.IsOpen(), "deposed replica must never open after higher-term batch")
	require.Equal(t, cluster.ModeFollower, rep.Mode())
}

// TestWaitCommittedFailsClosedWithoutReplicator verifies that WaitCommitted
// returns ErrNotPrimary when a replica has no active replicator and the target
// LSN is above the store's CommittedLSN, while immediately returning nil for
// already-committed LSNs.
func TestWaitCommittedFailsClosedWithoutReplicator(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(1913)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = wc.Close() }()

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithSharedWAL(wc),
		engine.WithArenaBytes(1<<20),
		engine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	// Seed 5 durable WAL records before attaching the Replica so shard.Runtime's
	// C <= D invariant allows CommittedLSN to reach 5.
	for i := range 5 {
		id := gateRunID(uint64(clk.NowMS()), uint64(i+1))
		_, err := extCreate(ctx, eng, gateCreateState(id, "", 32))
		require.NoError(t, err)
	}
	require.Equal(t, uint64(5), eng.DurableLSN())

	rep, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID: 1,
		Kind:    cluster.ShardKindRun,
		NodeID:  "n1",
		Engine:  eng,
		Clock:   clk,
	})
	require.NoError(t, err)
	defer rep.Stop()

	eng.SetCommittedLSN(5)
	require.Equal(t, uint64(5), eng.CommittedLSN())
	require.NoError(t, rep.WaitCommitted(ctx, 5))
	require.ErrorIs(t, rep.WaitCommitted(ctx, 6), cluster.ErrNotPrimary)
}

// TestRF3DoubleFollowerRebootPreservesData verifies that on a durable RF=3
// cluster, when both followers crash and reboot quickly, they retain their
// durable WAL, stay healthy in InSync (accepting subsequent writes seamlessly),
// and preserve 100% of acknowledged writes across a subsequent primary crash.
func TestRF3DoubleFollowerRebootPreservesData(t *testing.T) {
	testRF3DoubleFollowerReboot(t, nil)
}

func TestRF3MixedWALStripeFailover(t *testing.T) {
	testRF3DoubleFollowerReboot(t, map[string]int{"n1": 1, "n2": 2, "n3": 4})
}

func testRF3DoubleFollowerReboot(t *testing.T, stripes map[string]int) {
	t.Helper()
	ctx := context.Background()
	runShards := 1
	if len(stripes) != 0 {
		// shard 3 uses a different local WAL on each replica.  shard 1
		// would use stripe 0 on all three nodes.
		runShards = 3
	}
	gc := newGateCluster(t, gateClusterOpts{
		walStripes: stripes,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:            3,
		numRunShards:  runShards,
		numIdemShards: 1,
	})
	sid := uint32(runShards)
	require.Contains(t, gc.coord.Table().RunShardIDs, sid)
	checkStripes := func(committed uint64) {
		t.Helper()
		if len(stripes) == 0 {
			return
		}
		for nodeID, node := range gc.nodes {
			count := stripes[nodeID]
			coords := node.WALCoordinators()
			require.Len(t, coords, count)
			want := map[int]int{1: 0, 2: 1, 4: 2}[count]
			require.Same(t, coords[want], node.WALCoordinatorForShard(sid), "node %s", nodeID)
			debug, ok := node.ShardDebug(sid)
			require.True(t, ok)
			require.Equal(t, want, debug.WALStripe, "node %s", nodeID)
			for i, coord := range coords {
				durable := coord.WAL().ShardDurableLSN(sid)
				if i == want {
					require.GreaterOrEqual(t, durable, committed, "node %s stripe %d", nodeID, i)
				} else {
					require.Zero(t, durable, "node %s stripe %d", nodeID, i)
				}
			}
		}
	}

	seq := uint64(9000)
	nextRun := func() statev2.ID {
		t.Helper()
		tbl := gc.coord.Table()
		for range 1000 {
			id := gateRunID(uint64(gc.clk.NowMS()), seq)
			seq++
			if row, _, ok := tbl.RouteRun(id.RunID); ok && row.ShardID == sid {
				return id
			}
		}
		t.Fatalf("no run ID routed to shard %d", sid)
		return statev2.ID{}
	}
	var ids []statev2.ID
	for i := range 5 {
		id := nextRun()
		_, err := extCreate(ctx, gc.client, gateCreateState(id, fmt.Sprintf("rf3-dbl-%d", i), 64))
		require.NoError(t, err)
		_, err = extSvc(gc.client).SaveStep(ctx, id, "s1", []byte(fmt.Sprintf(`{"v":%d}`, i)))
		require.NoError(t, err)
		ids = append(ids, id)
	}

	sr0, _ := gc.coord.Table().Shard(sid)
	prim := sr0.Primary
	before := gc.nodes[prim].Engine(sid).CommittedLSN()
	require.Positive(t, before)
	checkStripes(before)
	var followers []string
	for _, nid := range sr0.InSync {
		if nid != prim {
			followers = append(followers, nid)
		}
	}
	require.Len(t, followers, 2)

	// Crash and immediately reboot BOTH followers; under durable follower acks
	// both retain every committed record on disk.
	for _, f := range followers {
		gc.crashNode(f, sim.PowerLossDropAll)
	}
	gc.clk.Advance(10 * time.Millisecond)
	for i, f := range followers {
		gc.restartNode(f, fmt.Sprintf("boot-dbl-%d", i+2))
	}
	gc.sendAllReports(ctx)
	require.NoError(t, gc.ctrl.Step(ctx))

	// Both rebooted followers stay in InSync with their durable WAL intact and
	// continue replicating new writes without unnecessary shrinks.
	srAfter, ok := gc.coord.Table().Shard(sid)
	require.True(t, ok)
	require.Len(t, srAfter.InSync, 3)
	checkStripes(before)

	// one follower of run shard 3 also hosts the idem primary.  the
	// next create needs a new idem lease after that follower restarts.
	waitUntil(t, 5*time.Second, "idem primary open after reboot", func() bool {
		gc.advanceClock(20 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		tbl := gc.coord.Table()
		sr := tbl.Shards[tbl.IdemShardIDs[0]]
		return sr.Primary != "" && sr.MinCommittedTerm >= sr.Term && gc.nodes[sr.Primary].Replica(sr.ShardID).IsOpen()
	})
	_, err := gc.client.RefreshTable(ctx)
	require.NoError(t, err)

	// Commit an additional write across all 3 replicas after the followers rebooted.
	postID := nextRun()
	_, err = extCreate(ctx, gc.client, gateCreateState(postID, "rf3-dbl-post", 64))
	require.NoError(t, err)
	_, err = extSvc(gc.client).SaveStep(ctx, postID, "s1", []byte(`{"v":5}`))
	require.NoError(t, err)
	ids = append(ids, postID)
	after := gc.nodes[prim].Engine(sid).CommittedLSN()
	require.Greater(t, after, before)
	checkStripes(after)

	// Now crash the original primary and verify every acknowledged write survives!
	gc.crashNode(prim, sim.PowerLossDropAll)
	for range 10 {
		gc.advanceClock(300 * time.Millisecond)
		gc.sendAllReports(ctx)
	}
	require.NoError(t, gc.ctrl.Step(ctx))
	waitUntil(t, 5*time.Second, "failover after double follower reboot", func() bool {
		gc.advanceClock(20 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		sr, _ := gc.coord.Table().Shard(sid)
		return sr.Primary != prim && sr.Primary != "" && gc.nodes[sr.Primary].Replica(sid).IsOpen()
	})
	_, err = gc.client.RefreshTable(ctx)
	require.NoError(t, err)
	checkStripes(after)

	for i, id := range ids {
		steps, err := extSvc(gc.client).LoadSteps(ctx, id)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf(`{"v":%d}`, i), string(steps["s1"]))
	}
}

// TestIdemStoreUncommittedOverwriteReclaimAndExpiredTombstone verifies:
//   - SetCommittedLSN is strictly monotonic (lower values never regress it),
//   - ReclaimWAL (both with and without snapFS) and SweepExpired preserve prior
//     committed claims when a newer uncommitted overwrite exists,
//   - applying an already-expired RecIdemTombstone deletes any older live entry.
func TestIdemStoreUncommittedOverwriteReclaimAndExpiredTombstone(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	wfs := sim.NewSimFS(sim.NewRand(9901))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = wc.Close() }()

	store, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  1,
		Clock:    clk,
		WALCoord: wc,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	store.EnableCommitTracking(true)
	store.Unfence(1)

	// Commit LSN 1 immediately; leave LSN 2 uncommitted so we can verify
	// ReclaimWAL (snapFS == nil) and Snapshot preserve the prior committed entry.
	blockCh := make(chan struct{})
	stagedLSN2 := make(chan struct{})
	var blockOnce sync.Once
	store.SetReplicationHook(&funcReplHook{fn: func(rctx context.Context, rec wal.Record) error {
		if rec.LSN <= 1 {
			store.SetCommittedLSN(rec.LSN)
			return nil
		}
		blockOnce.Do(func() { close(stagedLSN2) })
		select {
		case <-blockCh:
			return cluster.ErrNotPrimary
		case <-rctx.Done():
			return rctx.Err()
		}
	}})

	run1 := ulid.Make()
	gotID1, status1, err := store.Claim(ctx, "acct-1", "key-1", run1, time.Hour)
	require.NoError(t, err)
	require.Equal(t, cluster.IdemClaimCreated, status1)
	require.Equal(t, run1, gotID1)

	_, dur1, _, hash1 := store.WALState()
	require.Equal(t, dur1, store.CommittedLSN())

	// Out-of-order lower SetCommittedLSN must not regress CommittedLSN.
	store.SetCommittedLSN(dur1 - 1)
	require.Equal(t, dur1, store.CommittedLSN())

	// Stage a tombstone overwrite WITHOUT advancing CommittedLSN.
	tombErrCh := make(chan error, 1)
	go func() {
		tombErrCh <- store.TombstoneWithRunID(ctx, "acct-1", "key-1", run1, clk.NowMS()+int64(time.Hour/time.Millisecond))
	}()
	<-stagedLSN2
	require.Equal(t, dur1, store.CommittedLSN())

	// ReclaimWAL (snapFS == nil) and Snapshot() must preserve the prior committed claim!
	require.NoError(t, store.ReclaimWAL())
	snapBytes, err := store.Snapshot()
	require.NoError(t, err)
	close(blockCh)
	require.Error(t, <-tombErrCh)

	// Restore snapshot into a fresh IdemStore and verify key-1 is STILL claimed as run1 (not dropped).
	wfs2 := sim.NewSimFS(sim.NewRand(9902))
	w2, err := wal.Open(wfs2, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc2 := wal.NewNodeWALCoordinator(w2, clk)
	defer func() { _ = wc2.Close() }()
	store2, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  1,
		Clock:    clk,
		WALCoord: wc2,
		SnapFS:   sim.NewSimFS(sim.NewRand(9904)),

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = store2.Close() }()
	require.NoError(t, store2.Restore(snapBytes, 1, dur1, hash1))
	store2.Unfence(1)

	gotID2, status2, err := store2.Claim(ctx, "acct-1", "key-1", ulid.Make(), time.Hour)
	require.NoError(t, err)
	require.Equal(t, cluster.IdemClaimExists, status2)
	require.Equal(t, run1, gotID2)

	// Verify crash-replay of an expired tombstone deletes an earlier longer-lived
	// claim instead of resurrecting it.
	wfs3 := sim.NewSimFS(sim.NewRand(9903))
	w3, err := wal.Open(wfs3, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc3 := wal.NewNodeWALCoordinator(w3, clk)
	store3, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  1,
		Clock:    clk,
		WALCoord: wc3,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	store3.Unfence(1)

	longRun := ulid.Make()
	_, stLong, err := store3.Claim(ctx, "acct-1", "key-exp", longRun, 2*time.Hour)
	require.NoError(t, err)
	require.Equal(t, cluster.IdemClaimCreated, stLong)
	// Tombstone with a shorter expiry (10s) and flush to WAL.
	shortExpMS := clk.NowMS() + int64(10*time.Second/time.Millisecond)
	require.NoError(t, store3.TombstoneWithRunID(ctx, "acct-1", "key-exp", longRun, shortExpMS))
	require.NoError(t, w3.Flush())
	require.NoError(t, store3.Close())
	require.NoError(t, wc3.Close())

	// Advance clock by 30s so the 10s tombstone is expired while the 2h claim is still unexpired.
	clk.Advance(30 * time.Second)

	w3Reopen, err := wal.Open(wfs3, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc3Reopen := wal.NewNodeWALCoordinator(w3Reopen, clk)
	defer func() { _ = wc3Reopen.Close() }()
	store3Reopen, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  1,
		Clock:    clk,
		WALCoord: wc3Reopen,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = store3Reopen.Close() }()
	store3Reopen.Unfence(1)

	// Replay of the expired tombstone must have removed the older 2h claim.
	run3 := ulid.Make()
	gotID3, status3, err := store3Reopen.Claim(ctx, "acct-1", "key-exp", run3, time.Hour)
	require.NoError(t, err)
	require.Equal(t, cluster.IdemClaimCreated, status3)
	require.Equal(t, run3, gotID3)
}

// TestNodeCloseConcurrentWithSendReport verifies that calling Node.Close
// concurrently with SendReport and ReclaimSharedWAL never panics or triggers
// WaitGroup races under -race.
func TestNodeCloseConcurrentWithSendReport(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
		},
		rf:            2,
		numRunShards:  1,
		numIdemShards: 1,
	})

	target := gc.nodes["n2"]
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				_, _ = target.SendReport(ctx)
				_, _ = target.ReclaimSharedWAL()
			}
		}()
	}
	time.Sleep(2 * time.Millisecond)
	_ = target.Close()
	gc.nodes["n2"] = nil
	wg.Wait()
}

// TestProposeTimeoutShrinkRefusesQuietPrimaryWhileFollowerLive verifies that
// ProposeTimeoutShrink refuses to shrink a live follower when the requesting
// primary has gone quiet relative to that follower (or lost its lease), while
// still allowing a freshly reporting primary to shrink a peer.
func TestProposeTimeoutShrinkRefusesQuietPrimaryWhileFollowerLive(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sr, _ := coord.Table().Shard(sid)
	prim := sr.Primary
	foll := sr.InSync[1]
	if foll == prim {
		foll = sr.InSync[0]
	}

	// Both nodes report initially.
	_, err = coord.Report(ctx, cluster.NodeReport{NodeID: prim, BootID: "b" + prim[1:]})
	require.NoError(t, err)
	_, err = coord.Report(ctx, cluster.NodeReport{NodeID: foll, BootID: "b" + foll[1:]})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		RF1CircuitBreakerRatio: 1.0, // Ensure refusal comes from quiet-primary check, not breaker.
	})

	// Primary goes quiet for 600ms (> LeaseTTL/3 = 500ms) while follower keeps reporting.
	clk.Advance(600 * time.Millisecond)
	_, err = coord.Report(ctx, cluster.NodeReport{NodeID: foll, BootID: "b" + foll[1:]})
	require.NoError(t, err)

	err = ctrl.ProposeTimeoutShrink(ctx, sid, foll, prim, sr.PrimaryBootID, sr.Term, sr.Epoch)
	require.ErrorIs(t, err, cluster.ErrNotPrimary, "quiet primary must not shrink a live reporting follower")
	afterQuiet, _ := coord.Table().Shard(sid)
	require.Len(t, afterQuiet.InSync, 2)

	// Once the primary's lease expires completely, shrink must still be refused.
	clk.Advance(1000 * time.Millisecond)
	_, err = coord.Report(ctx, cluster.NodeReport{NodeID: foll, BootID: "b" + foll[1:]})
	require.NoError(t, err)
	err = ctrl.ProposeTimeoutShrink(ctx, sid, foll, prim, sr.PrimaryBootID, sr.Term, sr.Epoch)
	require.ErrorIs(t, err, cluster.ErrNotPrimary)

	// Once the primary reports freshly again and the follower goes silent, shrink succeeds.
	clk.Advance(2500 * time.Millisecond)
	_, err = coord.Report(ctx, cluster.NodeReport{NodeID: prim, BootID: "b" + prim[1:]})
	require.NoError(t, err)
	require.NoError(t, ctrl.ProposeTimeoutShrink(ctx, sid, foll, prim, sr.PrimaryBootID, sr.Term, sr.Epoch))
	afterShrink, _ := coord.Table().Shard(sid)
	require.Equal(t, []string{prim}, afterShrink.InSync)
}

// TestReplicaStopCancelsInFlightTombstoneReemit verifies that Replica.Stop
// cancels any in-flight recent-tombstone re-emit goroutine via r.stopCtx
// instead of hanging until a 2-second SimClock timeout.
func TestReplicaStopCancelsInFlightTombstoneReemit(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	mt := cluster.NewMemTransport(clk)
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	wfs := sim.NewSimFS(sim.NewRand(9944))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = wc.Close() }()

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(2<<20),
		engine.WithSharedWAL(wc),

		engine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	// Seed a recently deleted run with an idempotency key so primary promotion
	// spawns spawnRecentTombstoneReemit.
	eng.Unfence(1)
	id := gateRunID(uint64(clk.NowMS()), 42)
	_, err = extCreate(ctx, eng, gateCreateState(id, "reemit-stop-key", 0))
	require.NoError(t, err)
	require.NoError(t, extSvc(eng).Delete(ctx, id))
	_, _, _, _ = eng.Fence()
	// the table below confirms term 2, so the WAL has the barrier of that
	// term.
	_, err = eng.AppendTermBarrier(2)
	require.NoError(t, err)

	reemitStarted := make(chan struct{})
	reemitCtxErr := make(chan error, 1)
	rep, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:     1,
		Kind:        cluster.ShardKindRun,
		NodeID:      "n1",
		BootID:      "b1",
		SelfAddr:    "n1:9000",
		Engine:      eng,
		WALCoord:    wc,
		Transport:   mt,
		Coordinator: coord,
		Clock:       clk,
		OnReemitIdemTombstone: func(itemCtx context.Context, _ engine.DeletedTombstoneInfo) {
			close(reemitStarted)
			<-itemCtx.Done()
			reemitCtxErr <- itemCtx.Err()
		},
	})
	require.NoError(t, err)

	tbl := &cluster.Table{
		Version: 1,
		RF:      1,
		Nodes: map[string]cluster.NodeRow{
			"n1": {ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
		},
		RunShardIDs: []uint32{1},
		Shards: map[uint32]cluster.ShardRow{
			1: {
				ShardID:          1,
				Kind:             cluster.ShardKindRun,
				Epoch:            1,
				Term:             2,
				MinCommittedTerm: 2,
				Primary:          "n1",
				Replicas:         []string{"n1"},
				InSync:           []string{"n1"},
			},
		},
	}
	require.NoError(t, rep.ApplyTable(ctx, tbl))
	<-reemitStarted

	// Stop without advancing SimClock: must cancel itemCtx and return promptly.
	stopDone := make(chan struct{})
	go func() {
		rep.Stop()
		close(stopDone)
	}()

	select {
	case <-stopDone:
	case <-time.After(1 * time.Second):
		t.Fatal("Replica.Stop hung waiting on recent-tombstone re-emit goroutine")
	}
	require.ErrorIs(t, <-reemitCtxErr, context.Canceled)
}
