package cluster_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestPowerLossSingleSurvivorElection verifies that after simultaneous power
// loss on an RF=2 cluster, when only a single node restarts while the other
// remains down, the controller immediately elects the sole survivor without
// waiting for the dead peer and preserves all committed writes.
func TestPowerLossSingleSurvivorElection(t *testing.T) {
	for _, survivePrimary := range []bool{true, false} {
		name := "FollowerSoleSurvivor"
		if survivePrimary {
			name = "PrimarySoleSurvivor"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			gc := newGateCluster(t, gateClusterOpts{
				nodes: []gateNodeSpec{
					{ID: "n1", AZ: "az-a"},
					{ID: "n2", AZ: "az-b"},
				},
				rf:           2,
				numRunShards: 1,
			})

			sid := gc.coord.Table().RunShardIDs[0]
			before, ok := gc.coord.Table().Shard(sid)
			require.True(t, ok)

			ids := make([]statev2.ID, 5)
			for i := range ids {
				id := gateRunID(uint64(gc.clk.NowMS()), uint64(100+i))
				_, err := extCreate(ctx, gc.client, gateCreateState(id, "", 64))
				require.NoError(t, err)
				ids[i] = id
			}

			survivor := before.Primary
			if !survivePrimary {
				for _, r := range before.Replicas {
					if r != before.Primary {
						survivor = r
						break
					}
				}
			}

			// Simultaneous power loss on both nodes; advance past both the old
			// lease bound and NodeDeadAfter (2s) so the offline peer is dead.
			gc.crashNode("n1", sim.PowerLossDropAll)
			gc.crashNode("n2", sim.PowerLossDropAll)
			gc.clk.Advance(2500 * time.Millisecond)

			// Bring back ONLY the single survivor; the peer stays permanently down.
			n := gc.restartNode(survivor, survivor+"-boot-2")
			require.False(t, n.Replica(sid).IsOpen())
			_, err := n.SendReport(ctx)
			require.NoError(t, err)

			// Controller must elect the sole survivor immediately.
			require.NoError(t, gc.ctrl.Step(ctx))
			after, ok := gc.coord.Table().Shard(sid)
			require.True(t, ok)
			require.Equal(t, survivor, after.Primary)
			require.Greater(t, after.Term, before.Term)
			require.Equal(t, survivor+"-boot-2", after.PrimaryBootID)

			waitUntil(t, 5*time.Second, "sole survivor opens and confirms barrier", func() bool {
				gc.clk.Advance(10 * time.Millisecond)
				_, _ = n.SendReport(ctx)
				sr, _ := gc.coord.Table().Shard(sid)
				return sr.MinCommittedTerm == sr.Term && n.Replica(sid).IsOpen()
			})

			_, err = gc.client.RefreshTable(ctx)
			require.NoError(t, err)
			for i, id := range ids {
				ex, err := gc.client.RecordExists(ctx, id.RunID)
				require.NoError(t, err, "run %d", i)
				require.True(t, ex, "committed run %d lost on sole survivor", i)
			}
		})
	}
}

// TestPreBarrierRebootedPeerWithHigherDurableLSNWinsElection verifies that a
// rebooted InSync member is preserved in PreBarrierInSync across an unconfirmed
// election and wins a subsequent election when it holds a higher durable LSN.
func TestPreBarrierRebootedPeerWithHigherDurableLSNWinsElection(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-b1"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sr0, _ := tbl.Shard(sid)
	p1 := sr0.Primary
	p2 := "n2"
	if p1 == p2 {
		p2 = "n1"
	}

	// Confirm Term 1 barrier so MinCommittedTerm == 1.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        sid,
		ExpectedEpoch:  sr0.Epoch,
		ExpectedTerm:   sr0.Term,
		NodeID:         p1,
		ProposerNodeID: p1,
		ProposerBootID: sr0.PrimaryBootID,
		Term:           1,
	})
	require.NoError(t, err)

	// Reboot p2 with a new BootID before Term 2 election.
	tbl, err = coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: p2, BootID: p2 + "-b2"},
	})
	require.NoError(t, err)

	// Elect p1 to Term 2 with NewInSync=[p1]; p2 MUST remain in
	// PreBarrierInSync even though p2 rebooted.
	sr1, _ := tbl.Shard(sid)
	tbl, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         sid,
		ExpectedEpoch:   sr1.Epoch,
		ExpectedTerm:    sr1.Term,
		NodeID:          p1,
		CandidateBootID: tbl.Nodes[p1].BootID,
		CandidateTerm:   1,
		NewInSync:       []string{p1},
	})
	require.NoError(t, err)
	sr2, _ := tbl.Shard(sid)
	require.Equal(t, uint64(2), sr2.Term)
	require.Equal(t, uint64(1), sr2.MinCommittedTerm)
	require.Equal(t, []string{p1}, sr2.InSync)
	require.Contains(t, sr2.PreBarrierInSync, p2, "rebooted peer must be preserved in PreBarrierInSync")

	// Now p1 also reboots before confirming Term 2 barrier, with a lower
	// DurableLSN than p2; both report on their current BootIDs.
	_, err = coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: p1, BootID: p1 + "-b2"},
	})
	require.NoError(t, err)
	clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)

	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: p1,
		BootID: p1 + "-b2",
		Shards: map[uint32]cluster.ShardReport{
			sid: {ShardID: sid, LastTerm: 1, DurableLSN: 30, AppliedLSN: 30},
		},
	})
	require.NoError(t, err)
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: p2,
		BootID: p2 + "-b2",
		Shards: map[uint32]cluster.ShardReport{
			sid: {ShardID: sid, LastTerm: 1, DurableLSN: 50, AppliedLSN: 50},
		},
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{Clock: clk})
	require.NoError(t, ctrl.Step(ctx))

	sr3, _ := coord.Table().Shard(sid)
	require.Equal(t, p2, sr3.Primary, "pre-barrier rebooted peer with higher DurableLSN must win election")
	require.Equal(t, uint64(3), sr3.Term)
	require.Equal(t, p2+"-b2", sr3.PrimaryBootID)
}

// TestZombieBootIDRollbackRejected verifies that Table.Apply(CmdRegisterNode)
// rejects attempts by an older zombie process to roll BootID back to any
// previously superseded BootID, and that Controller rejects mismatched report
// BootIDs even before any prior restart (PrevBootID == "").
func TestZombieBootIDRollbackRejected(t *testing.T) {
	tbl, err := cluster.NewTable().Apply(cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "boot-1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-boot-1"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	// Verify reportBootMatches rejects mismatched BootID even when PrevBootID == "".
	ctrl := cluster.NewController(nil, cluster.ControllerConfig{})
	sid := tbl.RunShardIDs[0]
	sr0, _ := tbl.Shard(sid)
	follower := "n2"
	if sr0.Primary == follower {
		follower = "n1"
	}
	nowMono := 10 * time.Second
	reports := map[string]cluster.NodeReportState{
		follower: {
			ReceivedMono: nowMono,
			Report: cluster.NodeReport{
				NodeID: follower,
				BootID: "stale-unregistered-boot",
				Shards: map[uint32]cluster.ShardReport{
					sid: {ShardID: sid, LastTerm: 1, DurableLSN: 10, AppliedLSN: 10},
				},
			},
		},
	}
	_, ok := ctrl.SelectElectCandidate(tbl, sr0, reports, nowMono)
	require.False(t, ok, "controller must reject report with mismatched BootID even when PrevBootID is empty")

	// Reboot n1: boot-1 -> boot-2 -> boot-3.
	tbl, err = tbl.Apply(cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "n1", BootID: "boot-2"},
	})
	require.NoError(t, err)
	tbl, err = tbl.Apply(cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "n1", BootID: "boot-3"},
	})
	require.NoError(t, err)

	// Zombie process attempting to re-register boot-2 (PrevBootID) MUST fail.
	_, err = tbl.Apply(cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "n1", BootID: "boot-2"},
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// Older zombie attempting to re-register boot-1 (in RetiredBootIDs) MUST fail.
	_, err = tbl.Apply(cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "n1", BootID: "boot-1"},
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// Idempotent re-register of current boot-3 MUST still succeed.
	tbl2, err := tbl.Apply(cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "n1", Addr: "n1-new:9000", BootID: "boot-3"},
	})
	require.NoError(t, err)
	row, _ := tbl2.Node("n1")
	require.Equal(t, "boot-3", row.BootID)
	require.Equal(t, "n1-new:9000", row.Addr)
}

// TestReplicatorCommittedLSNDoesNotAdvanceBeforeWaitLocal verifies that
// Replicator.OnMutationWithLocalSync overlaps follower replication with primary
// waitLocal(), never advances committedLSN before waitLocal() succeeds (both at
// RF=1 and RF=2), credits only ack.DurableLSN (not volatile AppliedLSN), and
// enforces VerifyPrimaryLease before advancing committedLSN even at RF=1.
func TestReplicatorCommittedLSNDoesNotAdvanceBeforeWaitLocal(t *testing.T) {
	t.Run("RF1_WaitLocalBlocksCommit", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		var onCommitted atomic.Uint64
		rep := cluster.NewReplicator(cluster.ReplicatorConfig{
			ShardID:     1,
			NodeID:      "p",
			Epoch:       1,
			Term:        1,
			Replicas:    []string{"p"},
			InSync:      []string{"p"},
			Clock:       clk,
			OnCommitted: func(lsn uint64) { onCommitted.Store(lsn) },
		})
		defer rep.Stop()

		waitEntered := make(chan struct{})
		releaseLocal := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- rep.OnMutationWithLocalSync(context.Background(), wal.Record{
				Type: wal.RecUpdateMeta, ShardID: 1, Term: 1, LSN: 1, Payload: []byte("x"),
			}, func() error {
				close(waitEntered)
				<-releaseLocal
				return nil
			})
		}()

		<-waitEntered
		require.Equal(t, uint64(0), rep.CommittedLSN(), "committedLSN must not advance before waitLocal completes at RF=1")
		require.Equal(t, uint64(0), onCommitted.Load(), "OnCommitted must not fire before waitLocal completes")

		close(releaseLocal)
		require.NoError(t, <-done)
		require.Equal(t, uint64(1), rep.CommittedLSN())
		require.Equal(t, uint64(1), onCommitted.Load())
	})

	t.Run("RF2_FollowerAckFasterThanWaitLocal", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := cluster.NewMemTransport(clk)
		mt.Register("f", func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
			b, err := cluster.DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			last := b.Records[len(b.Records)-1].LSN
			return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
				ShardID:    b.ShardID,
				Epoch:      b.Epoch,
				Term:       b.Term,
				OK:         true,
				DurableLSN: last,
				AppliedLSN: last,
			}), nil
		})

		var onCommitted atomic.Uint64
		rep := cluster.NewReplicator(cluster.ReplicatorConfig{
			ShardID:     1,
			NodeID:      "p",
			Epoch:       1,
			Term:        1,
			Replicas:    []string{"p", "f"},
			InSync:      []string{"p", "f"},
			Clock:       clk,
			Transport:   mt.Client("p"),
			OnCommitted: func(lsn uint64) { onCommitted.Store(lsn) },
		})
		defer rep.Stop()

		releaseLocal := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- rep.OnMutationWithLocalSync(context.Background(), wal.Record{
				Type: wal.RecUpdateMeta, ShardID: 1, Term: 1, LSN: 1, Payload: []byte("x"),
			}, func() error {
				<-releaseLocal
				return nil
			})
		}()

		// Follower must receive and durably ack in parallel while primary waitLocal is still blocked.
		waitUntil(t, 2*time.Second, "follower acked while primary waitLocal blocked", func() bool {
			return rep.PeerAckedLSN("f") == 1
		})
		require.Equal(t, uint64(0), rep.CommittedLSN(), "committedLSN must stay 0 while primary waitLocal is pending")
		require.Equal(t, uint64(0), onCommitted.Load())

		close(releaseLocal)
		require.NoError(t, <-done)
		require.Equal(t, uint64(1), rep.CommittedLSN())
		require.Equal(t, uint64(1), onCommitted.Load())
	})

	t.Run("RF2_VolatileFollowerAckNotCredited", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := cluster.NewMemTransport(clk)
		var durableAllowed atomic.Bool
		mt.Register("f", func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
			b, err := cluster.DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			last := b.Records[len(b.Records)-1].LSN
			dur := uint64(0)
			if durableAllowed.Load() {
				dur = last
			}
			return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
				ShardID:    b.ShardID,
				Epoch:      b.Epoch,
				Term:       b.Term,
				OK:         true,
				DurableLSN: dur,
				AppliedLSN: last,
			}), nil
		})

		rep := cluster.NewReplicator(cluster.ReplicatorConfig{
			ShardID:      1,
			NodeID:       "p",
			Epoch:        1,
			Term:         1,
			Replicas:     []string{"p", "f"},
			InSync:       []string{"p", "f"},
			Clock:        clk,
			Transport:    mt.Client("p"),
			RetryBackoff: time.Millisecond,
		})
		defer rep.Stop()

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		err := rep.OnMutationWithLocalSync(ctx, wal.Record{
			Type: wal.RecUpdateMeta, ShardID: 1, Term: 1, LSN: 1, Payload: []byte("x"),
		}, nil)
		require.Error(t, err)
		require.Equal(t, uint64(0), rep.PeerAckedLSN("f"), "volatile AppliedLSN must not be credited when DurableLSN is 0")
		require.Equal(t, uint64(0), rep.CommittedLSN())
	})

	t.Run("RF1_ExpiredLeaseBlocksCommit", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		var onCommitted atomic.Uint64
		rep := cluster.NewReplicator(cluster.ReplicatorConfig{
			ShardID:     1,
			NodeID:      "p",
			Epoch:       1,
			Term:        1,
			Replicas:    []string{"p"},
			InSync:      []string{"p"},
			Clock:       clk,
			OnCommitted: func(lsn uint64) { onCommitted.Store(lsn) },
			VerifyPrimaryLease: func() error {
				return cluster.ErrNotPrimary
			},
		})
		defer rep.Stop()

		err := rep.OnMutationWithLocalSync(context.Background(), wal.Record{
			Type: wal.RecUpdateMeta, ShardID: 1, Term: 1, LSN: 1, Payload: []byte("x"),
		}, nil)
		require.ErrorIs(t, err, cluster.ErrNotPrimary)
		require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
		require.Equal(t, uint64(0), rep.CommittedLSN(), "expired lease must block committedLSN advancement even at RF=1")
		require.Equal(t, uint64(0), onCommitted.Load(), "OnCommitted must not fire when lease is expired")
	})
}

// TestIdemStoreRebuildFromWALRejectsSnapshotPastRollbackPoint verifies that
// IdemStore.RebuildFromWAL returns ErrNeedCatchup instead of silently skipping
// idem.snap and wiping live keys when snapLSN > maxLSN.
func TestIdemStoreRebuildFromWALRejectsSnapshotPastRollbackPoint(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7701))
	snapFS := sim.NewSimFS(sim.NewRand(7702))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = walCoord.Close() }()

	store, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  10,
		Clock:    clk,
		WALCoord: walCoord,
		SnapFS:   snapFS,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	acct := uuid.MustParse("00000000-0000-0000-0000-000000000010").String()
	r1 := makeClusterRunID(1)
	r2 := makeClusterRunID(2)
	_, st1, err := store.Claim(ctx, acct, "k1", r1.RunID, time.Hour)
	require.NoError(t, err)
	require.Equal(t, cluster.IdemClaimCreated, st1)
	_, st2, err := store.Claim(ctx, acct, "k2", r2.RunID, time.Hour)
	require.NoError(t, err)
	require.Equal(t, cluster.IdemClaimCreated, st2)

	// Persist idem.snap at LSN 2.
	require.NoError(t, store.ReclaimWAL())

	// Requesting rollback to LSN 1 (< snapLSN=2) MUST return ErrNeedCatchup and
	// must NOT silently wipe keys!
	err = store.RebuildFromWAL(1)
	require.ErrorIs(t, err, cluster.ErrNeedCatchup)

	got1, found1 := store.Lookup(acct, "k1")
	require.Equal(t, cluster.IdemClaimExists, found1, "k1 must not be silently wiped when RebuildFromWAL rejects snapLSN > maxLSN")
	require.Equal(t, r1.RunID, got1)
	got2, found2 := store.Lookup(acct, "k2")
	require.Equal(t, cluster.IdemClaimExists, found2, "k2 must not be silently wiped when RebuildFromWAL rejects snapLSN > maxLSN")
	require.Equal(t, r2.RunID, got2)
}

// TestCatchupLiveStreamOverflowAndFailedCatchupDoneSafety verifies that:
//  1. Live-stream channel overflow synchronously marks the catchup session
//     aborted so HandleCatchupDone immediately rejects with OK: false.
//  2. When MsgCatchupDoneReq returns OK: false (or fails), RunFullCatchup does
//     NOT unfence the follower store, does NOT clear NeedsCatchup, and does NOT
//     transition the follower to ModeFollower.
func TestCatchupLiveStreamOverflowAndFailedCatchupDoneSafety(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 9801, clk, coord, mt, testNodeOpts{
		shardID:            1,
		catchupLiveBufSize: 2, // Tiny buffer so a burst overflows liveCh deterministically.
	})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9802, clk, coord, mt, testNodeOpts{
		shardID: 1,
	})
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
	sr0, _ := tbl.Shard(1)
	if sr0.Primary != "node-1" {
		n1, n2 = n2, n1
	}

	// Shrink follower out so primary runs at RF=1 and can accept writes during catchup.
	tblRF1, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        1,
		ExpectedEpoch:  sr0.Epoch,
		ExpectedTerm:   sr0.Term,
		ProposerNodeID: sr0.Primary,
		ProposerBootID: sr0.PrimaryBootID,
		NodeID:         n2.id,
	})
	require.NoError(t, err)
	require.NoError(t, n2.replica.ApplyTable(ctx, tblRF1))
	require.NoError(t, n1.replica.ApplyTable(ctx, tblRF1))
	grantLease(n1.replica, clk, 30*time.Second)

	// Seed an initial run on primary.
	_, err = extCreate(ctx, n1.eng, makeClusterCreateState(makeClusterRunID(1), "seed"))
	require.NoError(t, err)

	// Part A: Block live-batch delivery while starting a catchup session, burst
	// writes to overflow liveCh (buf=2), then call HandleCatchupDone immediately.
	blockLive := make(chan struct{})
	mt.SetDropHook(func(_, to string, msgID uint8, _ []byte, _ bool) error {
		if to == n2.addr && msgID == cluster.MsgCatchupLiveBatch {
			<-blockLive
			return errors.New("blocked live batch")
		}
		return nil
	})
	startResp := n1.replica.HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
		ShardID:           1,
		Epoch:             tblRF1.Shards[1].Epoch,
		Term:              tblRF1.Shards[1].Term,
		SessionID:         4242,
		FollowerID:        n2.id,
		FollowerAddr:      n2.addr,
		NeedsFullSnapshot: true,
	})
	require.True(t, startResp.OK, "HandleCatchupStart failed: %s", startResp.ErrMsg)

	// Overflow the tiny liveCh buffer (capacity 2) while the live-stream sender
	// is blocked on the first batch.
	for i := uint64(2); i <= 12; i++ {
		_, err := extCreate(ctx, n1.eng, makeClusterCreateState(makeClusterRunID(i), fmt.Sprintf("burst-%d", i)))
		require.NoError(t, err)
	}
	close(blockLive)

	// HandleCatchupDone MUST reject with OK: false immediately without any race!
	doneResp := n1.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID:    1,
		SessionID:  startResp.SessionID,
		FollowerID: n2.id,
		AppliedLSN: startResp.SnapLSN,
		Abort:      false,
	})
	require.False(t, doneResp.OK, "HandleCatchupDone must reject overflowed catchup session with OK: false")
	require.Equal(t, 0, n1.replica.ActiveCatchupSessions())

	// Part B: Verify failed MsgCatchupDoneReq during RunFullCatchup does NOT
	// leave the follower unfenced, clear NeedsCatchup, or transition to ModeFollower.
	mt.SetDropHook(func(_, to string, msgID uint8, _ []byte, _ bool) error {
		if to == n1.addr && msgID == cluster.MsgCatchupDoneReq {
			return errors.New("injected catchup done failure")
		}
		return nil
	})
	catchupFS := sim.NewSimFS(sim.NewRand(9899))
	err = n2.replica.RunFullCatchup(ctx, n1.addr, catchupFS)
	require.Error(t, err, "RunFullCatchup must fail when CatchupDone RPC fails")
	require.NotEqual(t, cluster.ModeFollower, n2.replica.Mode(), "failed CatchupDone must not leave follower in ModeFollower")
	require.True(t, n2.replica.NeedsCatchup(), "failed CatchupDone must preserve NeedsCatchup=true")
	require.True(t, n2.eng.IsFenced(), "failed CatchupDone must not unfence follower store")

	// Clear drop hook and verify a subsequent catchup succeeds cleanly and
	// restores ModeFollower + unfenced store + NeedsCatchup=false.
	mt.SetDropHook(nil)
	require.NoError(t, n2.replica.RunFullCatchup(ctx, n1.addr, catchupFS))
	require.Equal(t, cluster.ModeFollower, n2.replica.Mode())
	require.False(t, n2.replica.NeedsCatchup())
	require.False(t, n2.eng.IsFenced())
}

// TestTableGatedLeaseRenewalDeposesOnlyAffectedShard verifies that once
// CmdElectPrimary commits for one shard, Coordinator.Report immediately stops
// granting a lease for (shardID, oldPrimary, oldTerm) while continuing to grant
// leases for other healthy shards hosted on oldPrimary, and Node.SendReport
// closes only the deposed shard while keeping other healthy shards open.
func TestTableGatedLeaseRenewalDeposesOnlyAffectedShard(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
		},
		rf:           2,
		numRunShards: 4,
	})

	tbl := gc.coord.Table()
	var ownedByN1 []uint32
	for _, sid := range tbl.RunShardIDs {
		if sr, ok := tbl.Shard(sid); ok && sr.Primary == "n1" {
			ownedByN1 = append(ownedByN1, sid)
		}
	}
	require.GreaterOrEqual(t, len(ownedByN1), 2)
	deposedSID, keptSID := ownedByN1[0], ownedByN1[1]

	// Elect n2 as primary on deposedSID only; keptSID stays on n1.
	srDep, _ := gc.coord.Table().Shard(deposedSID)
	_, err := gc.coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         deposedSID,
		ExpectedEpoch:   srDep.Epoch,
		ExpectedTerm:    srDep.Term,
		NodeID:          "n2",
		CandidateBootID: gc.coord.Table().Nodes["n2"].BootID,
		CandidateTerm:   srDep.Term,
	})
	require.NoError(t, err)

	// SendReport from n1 must immediately omit deposedSID from GrantedShards
	// while still granting keptSID, and close deposedSID while keeping keptSID open.
	reply, err := gc.nodes["n1"].SendReport(ctx)
	require.NoError(t, err)
	_, hasDeposed := reply.GrantedShards[deposedSID]
	require.False(t, hasDeposed, "deposed shard must not be in GrantedShards")
	require.Equal(t, uint64(1), reply.GrantedShards[keptSID], "healthy shard on n1 must remain in GrantedShards")
	require.False(t, gc.nodes["n1"].Replica(deposedSID).IsOpen(), "deposed shard must close immediately on SendReport")
	require.True(t, gc.nodes["n1"].Replica(keptSID).IsOpen(), "other healthy shard on n1 must stay open")
}

// TestPromotingModeInitReplicaDeposedByReportNeverOpens verifies that a replica
// in ModeInit waiting out its local LeaseTTL + MaxDrift window that gets
// deposed by a newer routing table delivered via SendReport never receives a
// lease renewal and never opens.
func TestPromotingModeInitReplicaDeposedByReportNeverOpens(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           "n1:9000",
		AZ:             "az-a",
		BootID:         "n1-b1",
		WALFS:          sim.NewSimFS(sim.NewRand(7101)),
		ShardFSFactory: makeSimShardFSFactory(7110),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("n1:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n1.Close() }()
	mt.Register("n1:9000", n1.HandleRPC)

	n2, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n2",
		Addr:           "n2:9000",
		AZ:             "az-b",
		BootID:         "n2-b1",
		WALFS:          sim.NewSimFS(sim.NewRand(7102)),
		ShardFSFactory: makeSimShardFSFactory(7120),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("n2:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n2.Close() }()
	mt.Register("n2:9000", n2.HandleRPC)

	tbl1, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-b1"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl1.RunShardIDs[0]
	sr1, _ := tbl1.Shard(sid)
	firstPrim, candNode := n1, n2
	if sr1.Primary == "n2" {
		firstPrim, candNode = n2, n1
	}

	require.NoError(t, candNode.ReconcileTable(ctx, tbl1))
	require.NoError(t, firstPrim.ReconcileTable(ctx, tbl1))
	_, err = firstPrim.SendReport(ctx)
	require.NoError(t, err)
	require.True(t, firstPrim.Replica(sid).IsOpen())

	// Unplanned election moves shard to candNode at Term 2 (WaitLeaseBeforeOpen=true).
	sr1, _ = coord.Table().Shard(sid)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         sid,
		ExpectedEpoch:   sr1.Epoch,
		NodeID:          candNode.ID(),
		CandidateBootID: coord.Table().Nodes[candNode.ID()].BootID,
		CandidateTerm:   sr1.Term,
	})
	require.NoError(t, err)
	require.True(t, tbl2.Shards[sid].WaitLeaseBeforeOpen)

	// Reconcile tbl2 on candNode -> enters ModeInit asynchronously waiting out LeaseTTL + MaxDrift.
	require.NoError(t, candNode.ReconcileTable(ctx, tbl2))
	candRep := candNode.Replica(sid)
	require.Equal(t, cluster.ModeInit, candRep.Mode())
	require.False(t, candRep.IsOpen())

	// Before the lease wait finishes, depose candNode back to firstPrim at Term 3.
	sr2, _ := coord.Table().Shard(sid)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:                 cluster.CmdElectPrimary,
		ShardID:              sid,
		ExpectedEpoch:        sr2.Epoch,
		ExpectedTerm:         sr2.Term,
		NodeID:               firstPrim.ID(),
		CandidateBootID:      coord.Table().Nodes[firstPrim.ID()].BootID,
		CandidateTerm:        sr2.MinCommittedTerm,
		AuthoritativeRestart: true,
		NewInSync:            []string{firstPrim.ID()},
	})
	require.NoError(t, err)

	// SendReport on candNode sees Term 3 owned by firstPrim -> must revoke lease,
	// cancel in-flight ModeInit promotion, and never open even after clock advances.
	reply, err := candNode.SendReport(ctx)
	require.NoError(t, err)
	_, granted := reply.GrantedShards[sid]
	require.False(t, granted, "deposed ModeInit replica must not be granted a shard lease")
	require.False(t, candRep.Lease().Valid(clk.MonoNow()), "deposed ModeInit replica must have lease revoked")
	require.False(t, candRep.IsOpen())

	clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
	time.Sleep(25 * time.Millisecond)
	require.False(t, candRep.IsOpen(), "deposed ModeInit replica must never open after lease wait elapses")
}

// TestZombieBootIDReportRejectedWithoutOverwritingTelemetry verifies that a
// zombie process reporting an old superseded BootID is rejected without
// overwriting LatestReports or granting any lease.
func TestZombieBootIDReportRejectedWithoutOverwritingTelemetry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "boot-1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-boot-1"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]

	// Reboot n1 to boot-2 and report from the live boot-2 process.
	_, err = coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{ID: "n1", BootID: "boot-2"},
	})
	require.NoError(t, err)

	liveReply, err := coord.Report(ctx, cluster.NodeReport{
		NodeID:   "n1",
		BootID:   "boot-2",
		SentMono: 10 * time.Second,
		Shards:   map[uint32]cluster.ShardReport{sid: {ShardID: sid, DurableLSN: 500}},
	})
	require.NoError(t, err)
	require.Equal(t, cluster.DefaultLeaseTTL, liveReply.LeaseTTL)
	require.Equal(t, uint64(500), coord.LatestReports()["n1"].Report.Shards[sid].DurableLSN)

	// Zombie boot-1 process sends a report with a newer SentMono and forged LSN.
	zombieReply, err := coord.Report(ctx, cluster.NodeReport{
		NodeID:   "n1",
		BootID:   "boot-1",
		SentMono: 99 * time.Second,
		Shards:   map[uint32]cluster.ShardReport{sid: {ShardID: sid, DurableLSN: 9999}},
	})
	require.NoError(t, err)
	require.Zero(t, zombieReply.LeaseTTL, "zombie BootID must receive LeaseTTL == 0")
	require.Empty(t, zombieReply.GrantedShards, "zombie BootID must receive no GrantedShards")
	got := coord.LatestReports()["n1"]
	require.Equal(t, "boot-2", got.Report.BootID, "zombie BootID must not overwrite LatestReports")
	require.Equal(t, uint64(500), got.Report.Shards[sid].DurableLSN, "zombie telemetry must not overwrite live telemetry")
}

// TestUnplannedElectWaitsAsyncWhileVoluntaryTransferOpensImmediately verifies:
//  1. Unplanned CmdElectPrimary sets WaitLeaseBeforeOpen=true and runs the
//     local LeaseTTL + MaxDrift wait asynchronously so ReconcileTable returns
//     immediately and does not block other shards hosted on the same node.
//  2. The newly elected primary stays closed before LeaseTTL + MaxDrift elapses
//     and does not confirm MinCommittedTerm early, then confirms and opens once
//     LeaseTTL + MaxDrift elapses.
//  3. CmdTransferPrimary is rejected while MinCommittedTerm < Term, and once
//     confirmed opens immediately with WaitLeaseBeforeOpen=false (0 wait).
//  4. HandleCatchupStart rejects catchup on a primary with an expired lease.
func TestUnplannedElectWaitsAsyncWhileVoluntaryTransferOpensImmediately(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           "n1:9000",
		AZ:             "az-a",
		BootID:         "n1-b1",
		WALFS:          sim.NewSimFS(sim.NewRand(7201)),
		ShardFSFactory: makeSimShardFSFactory(7210),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("n1:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n1.Close() }()
	mt.Register("n1:9000", n1.HandleRPC)

	n2, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n2",
		Addr:           "n2:9000",
		AZ:             "az-b",
		BootID:         "n2-b1",
		WALFS:          sim.NewSimFS(sim.NewRand(7202)),
		ShardFSFactory: makeSimShardFSFactory(7220),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("n2:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n2.Close() }()
	mt.Register("n2:9000", n2.HandleRPC)

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-b1"},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)
	s1 := tbl.RunShardIDs[0]
	s2 := tbl.RunShardIDs[1]
	sr1, _ := tbl.Shard(s1)
	oldP, newP := n1, n2
	if sr1.Primary == "n2" {
		oldP, newP = n2, n1
	}

	require.NoError(t, newP.ReconcileTable(ctx, tbl))
	require.NoError(t, oldP.ReconcileTable(ctx, tbl))
	_, err = oldP.SendReport(ctx)
	require.NoError(t, err)
	_, err = newP.SendReport(ctx)
	require.NoError(t, err)
	waitUntil(t, 2*time.Second, "initial shards open", func() bool {
		clk.Advance(10 * time.Millisecond)
		_, _ = oldP.SendReport(ctx)
		_, _ = newP.SendReport(ctx)
		return oldP.Replica(s1).IsOpen()
	})

	// Unplanned CmdElectPrimary on s1 sets WaitLeaseBeforeOpen=true.
	curS1, _ := coord.Table().Shard(s1)
	tblElect, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         s1,
		ExpectedEpoch:   curS1.Epoch,
		ExpectedTerm:    curS1.Term,
		NodeID:          newP.ID(),
		CandidateBootID: coord.Table().Nodes[newP.ID()].BootID,
		CandidateTerm:   curS1.Term,
		NewInSync:       []string{newP.ID()},
	})
	require.NoError(t, err)
	require.True(t, tblElect.Shards[s1].WaitLeaseBeforeOpen)

	// CmdTransferPrimary MUST be rejected while MinCommittedTerm < Term.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdTransferPrimary,
		ShardID:         s1,
		ExpectedEpoch:   tblElect.Shards[s1].Epoch,
		ExpectedTerm:    tblElect.Shards[s1].Term,
		ProposerNodeID:  newP.ID(),
		ProposerBootID:  tblElect.Shards[s1].PrimaryBootID,
		FromNode:        newP.ID(),
		ToNode:          oldP.ID(),
		CandidateBootID: tblElect.Nodes[oldP.ID()].BootID,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// ReconcileTable on newP MUST return immediately (async lease wait) and
	// still reconcile s2 without blocking on s1's 1.52s wait!
	startWall := time.Now()
	require.NoError(t, newP.ReconcileTable(ctx, tblElect))
	require.Less(t, time.Since(startWall), 500*time.Millisecond, "ReconcileTable must not block on unplanned lease wait")
	require.NotNil(t, newP.Replica(s2))
	require.Equal(t, cluster.ModeInit, newP.Replica(s1).Mode())
	require.False(t, newP.Replica(s1).IsOpen())

	// Even halfway through the lease wait (1000ms < 1520ms) with fresh reports,
	// s1 MUST stay closed and MinCommittedTerm MUST NOT advance!
	clk.Advance(1000 * time.Millisecond)
	_, err = newP.SendReport(ctx)
	require.NoError(t, err)
	time.Sleep(15 * time.Millisecond)
	require.False(t, newP.Replica(s1).IsOpen(), "must remain closed before LeaseTTL + MaxDrift elapses")
	require.Less(t, coord.Table().Shards[s1].MinCommittedTerm, tblElect.Shards[s1].Term)

	// Advance past LeaseTTL + MaxDrift -> confirms term barrier (clearing WaitLeaseBeforeOpen) and opens!
	clk.Advance(600 * time.Millisecond)
	waitUntil(t, 3*time.Second, "s1 confirms barrier and opens after LeaseTTL + MaxDrift", func() bool {
		_, _ = newP.SendReport(ctx)
		sr, _ := coord.Table().Shard(s1)
		return sr.MinCommittedTerm == sr.Term && !sr.WaitLeaseBeforeOpen && newP.Replica(s1).IsOpen()
	})

	// Verify HandleCatchupStart rejects catchup when primary lease has expired.
	clk.Advance(cluster.DefaultLeaseTTL + 100*time.Millisecond)
	catchupResp := newP.Replica(s1).HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
		ShardID:      s1,
		Epoch:        coord.Table().Shards[s1].Epoch,
		Term:         coord.Table().Shards[s1].Term,
		SessionID:    555,
		FollowerID:   oldP.ID(),
		FollowerAddr: oldP.Addr(),
	})
	require.False(t, catchupResp.OK, "expired-lease primary must reject HandleCatchupStart")

	// Renew lease on newP, recover/expand oldP back into InSync, then execute
	// voluntary CmdTransferPrimary -> WaitLeaseBeforeOpen == false and opens with 0 clock advance!
	_, err = newP.SendReport(ctx)
	require.NoError(t, err)
	require.True(t, newP.Replica(s1).IsOpen())
	require.NoError(t, oldP.ReconcileTable(ctx, coord.Table()))
	waitUntil(t, 3*time.Second, "oldP recovered and expanded back into InSync", func() bool {
		clk.Advance(10 * time.Millisecond)
		sr, _ := coord.Table().Shard(s1)
		return len(sr.InSync) == 2
	})
	require.NoError(t, newP.ReconcileTable(ctx, coord.Table()))
	require.NoError(t, oldP.ReconcileTable(ctx, coord.Table()))

	curS1, _ = coord.Table().Shard(s1)
	require.NoError(t, newP.Replica(s1).ExecuteTransferPrimary(ctx, oldP.ID(), curS1.Term))
	tblTransfer := coord.Table()
	require.False(t, tblTransfer.Shards[s1].WaitLeaseBeforeOpen, "voluntary CmdTransferPrimary must set WaitLeaseBeforeOpen=false")

	// Without advancing SimClock at all, oldP promotes and opens immediately!
	require.NoError(t, newP.ReconcileTable(ctx, tblTransfer))
	require.NoError(t, oldP.ReconcileTable(ctx, tblTransfer))
	_, err = oldP.SendReport(ctx)
	require.NoError(t, err)
	require.True(t, oldP.Replica(s1).IsOpen(), "voluntary CmdTransferPrimary must open with zero lease wait")
	require.Equal(t, tblTransfer.Shards[s1].Term, coord.Table().Shards[s1].MinCommittedTerm)
}

// TestPrepareTransferFlushFailureUnwindsWithoutBrickingPrimary verifies that if
// FlushPeers fails during PrepareTransfer (e.g. follower transiently partitioned),
// the primary cleanly unwinds plannedTransfer, unfences, and continues serving
// reads and writes instead of stranding itself closed.
func TestPrepareTransferFlushFailureUnwindsWithoutBrickingPrimary(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 7301, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 7302, clk, coord, mt, testNodeOpts{shardID: 1})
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
	sr, _ := tbl.Shard(1)
	prim, fol := n1, n2
	if sr.Primary == "node-2" {
		prim, fol = n2, n1
	}
	require.NoError(t, fol.replica.ApplyTable(ctx, tbl))
	require.NoError(t, prim.replica.ApplyTable(ctx, tbl))
	grantLease(prim.replica, clk, 30*time.Second)

	id1 := makeClusterRunID(7310)
	_, err = extCreate(ctx, prim.eng, makeClusterCreateState(id1, "prep-1"))
	require.NoError(t, err)

	// Partition follower and stage an unacked write so FlushPeers blocks and fails on ctx cancel.
	mt.Partition(prim.addr, fol.addr)
	id2 := makeClusterRunID(7311)
	writeDone := make(chan error, 1)
	go func() {
		_, err := extCreate(ctx, prim.eng, makeClusterCreateState(id2, "prep-2"))
		writeDone <- err
	}()
	waitUntil(t, 2*time.Second, "id2 staged ahead of follower ack", func() bool {
		_, _, staged, _ := prim.eng.WALState()
		return staged > prim.eng.CommittedLSN()
	})

	prepCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	prepErr := prim.replica.ExecuteTransferPrimary(prepCtx, fol.id, sr.Term)
	cancel()
	require.Error(t, prepErr, "ExecuteTransferPrimary must fail when FlushPeers cannot reach partitioned follower")

	// Primary MUST have cleanly unwound: still ModePrimary, unfenced, lease still valid, open!
	require.Equal(t, cluster.ModePrimary, prim.replica.Mode())
	require.False(t, prim.eng.IsFenced())
	require.True(t, prim.replica.IsOpen())
	require.NoError(t, prim.replica.CheckPrimaryWrite())

	// Heal partition and advance SimClock so peerLoop retry fires -> in-flight
	// write (if still waiting) and new writes succeed seamlessly!
	mt.Heal(prim.addr, fol.addr)
	var writeDoneErr error
	waitUntil(t, 3*time.Second, "in-flight write finishes after heal", func() bool {
		clk.Advance(20 * time.Millisecond)
		select {
		case writeDoneErr = <-writeDone:
			return true
		default:
			return false
		}
	})
	// Note: writeDone may either succeed once healed or fail with ErrNotPrimary
	// if it observed the temporary self-fence during PrepareTransfer; either way
	// the primary must be fully healthy and serve subsequent writes!
	if writeDoneErr != nil {
		require.ErrorIs(t, writeDoneErr, cluster.ErrNotPrimary)
	}
	id3 := makeClusterRunID(7312)
	_, err = extCreate(ctx, prim.eng, makeClusterCreateState(id3, "prep-3"))
	require.NoError(t, err)
	waitUntil(t, 2*time.Second, "follower applies id3", func() bool {
		return fol.eng.AppliedLSN() >= prim.eng.CommittedLSN()
	})
	exists, err := fol.eng.RecordExists(ctx, id3.RunID)
	require.NoError(t, err)
	require.True(t, exists)
}

// TestPrepareTransferNotRePromotedByUnrelatedTableVersionBump verifies that an
// unrelated Table.Version bump (e.g. a metadata/other-shard update) while a
// primary is mid-PrepareTransfer at Term T never re-promotes or re-opens the
// voluntarily relinquished primary, and never replays a cached monotonic lease
// onto it, until either a higher Term arrives or AbortTransfer is invoked.
func TestPrepareTransferNotRePromotedByUnrelatedTableVersionBump(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           "n1:9000",
		AZ:             "az-a",
		BootID:         "n1-b1",
		WALFS:          sim.NewSimFS(sim.NewRand(7401)),
		ShardFSFactory: makeSimShardFSFactory(7410),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("n1:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n1.Close() }()
	mt.Register("n1:9000", n1.HandleRPC)

	n2, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n2",
		Addr:           "n2:9000",
		AZ:             "az-b",
		BootID:         "n2-b1",
		WALFS:          sim.NewSimFS(sim.NewRand(7402)),
		ShardFSFactory: makeSimShardFSFactory(7420),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("n2:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n2.Close() }()
	mt.Register("n2:9000", n2.HandleRPC)

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-b1"},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sr, _ := coord.Table().Shard(sid)
	primNode, folNode := n1, n2
	if sr.Primary == "n2" {
		primNode, folNode = n2, n1
	}
	require.NoError(t, folNode.ReconcileTable(ctx, tbl))
	require.NoError(t, primNode.ReconcileTable(ctx, tbl))
	waitUntil(t, 2*time.Second, "primary opens after barrier confirm and report", func() bool {
		clk.Advance(25 * time.Millisecond)
		_, _ = primNode.SendReport(ctx)
		_, _ = folNode.SendReport(ctx)
		return primNode.Replica(sid).IsOpen()
	})
	sr, _ = coord.Table().Shard(sid)

	// Trigger an ambiguous ErrNotLeader during primary-owned SendTransferPrimary
	// so primNode self-fences, evicts cached leases, and stays in
	// ModeFollower(plannedTransfer=true) across unrelated same-term Table bumps.
	coord.SetLeader(false)
	err = folNode.SendTransferPrimary(ctx, sr.Primary, sid, folNode.ID(), sr.Term)
	coord.SetLeader(true)
	require.Error(t, err)
	require.Equal(t, cluster.ModeFollower, primNode.Replica(sid).Mode())
	require.False(t, primNode.Replica(sid).IsOpen())
	require.True(t, primNode.Replica(sid).HasPlannedTransfer(sr.Term))

	// Bump Table.Version with an unrelated node registration (same Term for sid).
	primRow, ok := coord.Table().Node(sr.Primary)
	require.True(t, ok)
	bumped, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: primRow,
	})
	require.NoError(t, err)
	require.Greater(t, bumped.Version, tbl.Version)

	// Reconcile the bumped table AND deliver a fresh report on primNode:
	// primNode MUST stay fenced in ModeFollower and MUST NOT re-open!
	require.NoError(t, primNode.ReconcileTable(ctx, bumped))
	_, err = primNode.SendReport(ctx)
	require.NoError(t, err)
	require.NoError(t, primNode.ReconcileTable(ctx, bumped))
	require.Equal(t, cluster.ModeFollower, primNode.Replica(sid).Mode())
	require.False(t, primNode.Replica(sid).IsOpen())
	require.Error(t, primNode.Replica(sid).CheckPrimaryWrite())

	// Also verify definitive rejection on the second shard restores closed
	// ModePrimary with revoked lease and ONLY re-opens on fresh SendReport.
	sid2 := tbl.RunShardIDs[1]
	sr2, _ := coord.Table().Shard(sid2)
	prim2, fol2 := n1, n2
	if sr2.Primary == "n2" {
		prim2, fol2 = n2, n1
	}
	waitUntil(t, 2*time.Second, "shard 2 primary opens", func() bool {
		clk.Advance(25 * time.Millisecond)
		_, _ = prim2.SendReport(ctx)
		_, _ = fol2.SendReport(ctx)
		return prim2.Replica(sid2).IsOpen()
	})
	// Mark fol2 draining so CmdTransferPrimary returns definitive ErrInvalidCommand.
	drainTrue := true
	_, err = coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: fol2.ID(),
		Drain:  &drainTrue,
	})
	require.NoError(t, err)
	err = fol2.SendTransferPrimary(ctx, sr2.Primary, sid2, fol2.ID(), sr2.Term)
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	require.Equal(t, cluster.ModePrimary, prim2.Replica(sid2).Mode())
	require.False(t, prim2.Replica(sid2).IsOpen(), "definitive rejection must keep lease revoked until fresh SendReport")
	require.False(t, prim2.Replica(sid2).HasPlannedTransfer(sr2.Term))

	// a report sent at the clock reading of the revoke can be older than the
	// revoke, so the fresh report goes out after the clock moves.
	clk.Advance(time.Millisecond)
	_, err = prim2.SendReport(ctx)
	require.NoError(t, err)
	require.Equal(t, cluster.ModePrimary, prim2.Replica(sid2).Mode())
	require.True(t, prim2.Replica(sid2).IsOpen())
	require.NoError(t, prim2.Replica(sid2).CheckPrimaryWrite())
}

// TestCoordinatorLeaseBookSetBoundsExtendsGraceWindow verifies that applying an
// authoritative Table with larger LeaseTTL/MaxDrift after becoming Raft leader
// extends leaderGraceUntil rather than truncating the grace window.
func TestCoordinatorLeaseBookSetBoundsExtendsGraceWindow(t *testing.T) {
	lb := cluster.NewCoordinatorLeaseBook(1*time.Second, 10*time.Millisecond)
	lb.OnBecomeLeader(10 * time.Second)
	require.Equal(t, 11*time.Second+10*time.Millisecond, lb.LeaderGraceUntil())

	// Larger bounds from committed Table must extend the active grace window.
	lb.SetBounds(5*time.Second, 50*time.Millisecond)
	require.Equal(t, 15*time.Second+50*time.Millisecond, lb.LeaderGraceUntil())

	// Smaller bounds must never shorten an active grace window.
	lb.SetBounds(500*time.Millisecond, 5*time.Millisecond)
	require.Equal(t, 15*time.Second+50*time.Millisecond, lb.LeaderGraceUntil())

	// After losing leadership, SetBounds must not create a spurious grace window.
	lb.OnLoseLeadership()
	require.Equal(t, time.Duration(0), lb.LeaderGraceUntil())
	lb.SetBounds(10*time.Second, 100*time.Millisecond)
	require.Equal(t, time.Duration(0), lb.LeaderGraceUntil())
}

// TestEmptyBootIDRejectedAndSameMSDefaultBootIDsDistinct verifies that empty
// BootIDs fail closed against non-empty registered BootIDs and that two nodes
// started in the same millisecond without explicit BootIDs get distinct BootIDs.
func TestEmptyBootIDRejectedAndSameMSDefaultBootIDsDistinct(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	// Start two nodes with identical NodeID and identical SimClock.NowMS() and no BootID.
	nA, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "same-node",
		Addr:           "same:9001",
		AZ:             "az-a",
		WALFS:          sim.NewSimFS(sim.NewRand(7431)),
		ShardFSFactory: makeSimShardFSFactory(7432),
		Clock:          clk,
		Coordinator:    coord,

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = nA.Close() }()

	nB, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "same-node",
		Addr:           "same:9001",
		AZ:             "az-a",
		WALFS:          sim.NewSimFS(sim.NewRand(7433)),
		ShardFSFactory: makeSimShardFSFactory(7434),
		Clock:          clk,
		Coordinator:    coord,

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = nB.Close() }()

	require.NoError(t, nA.Start(ctx))
	rowA, ok := coord.Table().Node("same-node")
	require.True(t, ok)
	require.NotEmpty(t, rowA.BootID)

	require.NoError(t, nB.Start(ctx))
	rowB, ok := coord.Table().Node("same-node")
	require.True(t, ok)
	require.NotEmpty(t, rowB.BootID)
	require.NotEqual(t, rowA.BootID, rowB.BootID, "same-ms restarts must generate distinct default BootIDs")

	// Verify empty BootID fails closed in CoordinatorLeaseBook, Controller, and Table.
	tbl, err := cluster.NewTable().Apply(cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "boot-1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "boot-2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)

	lb := cluster.NewCoordinatorLeaseBook(cluster.DefaultLeaseTTL, cluster.DefaultMaxLeaseDrift)
	_, accepted, granted := lb.RecordReport(tbl, cluster.NodeReport{
		NodeID: sr.Primary,
		BootID: "",
	}, clk.MonoNow())
	require.False(t, accepted, "empty BootID report must be rejected when node has non-empty BootID")
	require.Empty(t, granted)

	ctrl := cluster.NewController(nil, cluster.ControllerConfig{Clock: clk})
	follower := sr.Replicas[1]
	if follower == sr.Primary {
		follower = sr.Replicas[0]
	}
	reports := map[string]cluster.NodeReportState{
		follower: {
			ReceivedMono: clk.MonoNow(),
			Report: cluster.NodeReport{
				NodeID: follower,
				BootID: "",
				Shards: map[uint32]cluster.ShardReport{
					sid: {ShardID: sid, LastTerm: 1, DurableLSN: 10, AppliedLSN: 10},
				},
			},
		},
	}
	_, candOK := ctrl.SelectElectCandidate(tbl, sr, reports, clk.MonoNow())
	require.False(t, candOK, "controller must reject candidate with empty BootID when registered node has BootID")

	// Table.IsPrimaryBootCurrent must fail closed when one side has empty BootID.
	tblMismatch := tbl.Clone()
	pNode := tblMismatch.Nodes[sr.Primary]
	pNode.BootID = ""
	tblMismatch.Nodes[sr.Primary] = pNode
	require.False(t, tblMismatch.IsPrimaryBootCurrent(sid))
}

// TestForceElectSucceedsWithBenignLSNGapNeedsCatchup verifies that ForceElect
// promotes a surviving sole-InSync replica that only latched a benign LSN-gap
// Follower.NeedsCatchup(), while still refusing promotion when fatal local
// divergence (HasFatalDivergence) is latched.
func TestForceElectSucceedsWithBenignLSNGapNeedsCatchup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 7451, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 7452, clk, coord, mt, testNodeOpts{shardID: 1})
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
	sr, _ := tbl.Shard(1)
	prim, fol := n1, n2
	if sr.Primary == "node-2" {
		prim, fol = n2, n1
	}
	require.NoError(t, fol.replica.ApplyTable(ctx, tbl))
	require.NoError(t, prim.replica.ApplyTable(ctx, tbl))
	grantLease(prim.replica, clk, 30*time.Second)

	id1 := makeClusterRunID(7455)
	_, err = extCreate(ctx, prim.eng, makeClusterCreateState(id1, "gap-1"))
	require.NoError(t, err)
	waitUntil(t, 2*time.Second, "follower applies id1", func() bool {
		return fol.eng.AppliedLSN() >= prim.eng.CommittedLSN()
	})

	// Deliver a synthetic ReplBatch with an LSN gap beyond the reorder window
	// to latch benign needsCatchup without fatal applyDiverged.
	_, durLSN, _, _ := fol.eng.WALState()
	ack := fol.replica.Follower().HandleBatch(cluster.ReplBatchMsg{
		ShardID: 1,
		Epoch:   sr.Epoch,
		Term:    sr.Term,
		Records: []wal.Record{{
			Type:       wal.RecSaveStep,
			ShardID:    1,
			Term:       sr.Term,
			LSN:        durLSN + 5000,
			PrefixHash: wal.NextPrefixHash(0, sr.Term, durLSN+5000, wal.RecSaveStep, nil),
		}},
	})
	require.False(t, ack.OK)
	require.True(t, ack.NeedCatchup)
	require.True(t, fol.replica.NeedsCatchup())
	require.False(t, fol.replica.Follower().HasFatalDivergence())

	// ForceElect the follower as sole InSync primary -> must succeed!
	curSR, _ := coord.Table().Shard(1)
	forcedTbl, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   curSR.Epoch,
		ExpectedTerm:    curSR.Term,
		NodeID:          fol.id,
		CandidateBootID: coord.Table().Nodes[fol.id].BootID,
		NewInSync:       []string{fol.id},
		Force:           true,
	})
	require.NoError(t, err)
	require.NoError(t, fol.replica.ApplyTable(ctx, forcedTbl))
	// Advance past WaitLeaseBeforeOpen window so async promotion completes.
	waitUntil(t, 3*time.Second, "force-elected follower promotes to primary", func() bool {
		clk.Advance(100 * time.Millisecond)
		return fol.replica.Mode() == cluster.ModePrimary
	})
	grantLease(fol.replica, clk, 30*time.Second)
	require.True(t, fol.replica.IsOpen())
	require.False(t, fol.replica.NeedsCatchup())

	// Contrast: fatal divergence (SetNeedsCatchup(true)) MUST still block ForceElect.
	prim.replica.Follower().SetNeedsCatchup(true)
	require.True(t, prim.replica.Follower().HasFatalDivergence())
	curSR, _ = coord.Table().Shard(1)
	forcedTbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   curSR.Epoch,
		ExpectedTerm:    curSR.Term,
		NodeID:          prim.id,
		CandidateBootID: coord.Table().Nodes[prim.id].BootID,
		NewInSync:       []string{prim.id},
		Force:           true,
		AllowDataLoss:   true,
	})
	require.NoError(t, err)
	err = prim.replica.ApplyTable(ctx, forcedTbl2)
	require.ErrorIs(t, err, cluster.ErrCatchupAborted)
}

// TestExpandingFollowerStuckInCatchupNotExpandedUntilPostCatchupReplAck
// verifies that if CatchupDoneResp is dropped on an idle shard so the follower
// remains in ModeCatchup, the primary never proposes CmdExpandInSync until the
// follower transitions to ModeFollower and acknowledges a MsgReplBatch probe.
func TestExpandingFollowerStuckInCatchupNotExpandedUntilPostCatchupReplAck(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 7461, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 7462, clk, coord, mt, testNodeOpts{shardID: 1})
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
	sr, _ := tbl.Shard(1)
	prim, fol := n1, n2
	if sr.Primary == "node-2" {
		prim, fol = n2, n1
	}
	require.NoError(t, fol.replica.ApplyTable(ctx, tbl))
	require.NoError(t, prim.replica.ApplyTable(ctx, tbl))
	grantLease(prim.replica, clk, 30*time.Second)

	// Write one run, then shrink follower out of InSync.
	id1 := makeClusterRunID(7465)
	_, err = extCreate(ctx, prim.eng, makeClusterCreateState(id1, "exp-1"))
	require.NoError(t, err)
	waitUntil(t, 2*time.Second, "follower applies id1", func() bool {
		return fol.eng.AppliedLSN() >= prim.eng.CommittedLSN()
	})

	curSR, _ := coord.Table().Shard(1)
	shrunkTbl, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        1,
		ExpectedEpoch:  curSR.Epoch,
		ExpectedTerm:   curSR.Term,
		ProposerNodeID: prim.id,
		ProposerBootID: curSR.PrimaryBootID,
		NodeID:         fol.id,
	})
	require.NoError(t, err)
	require.NoError(t, prim.replica.ApplyTable(ctx, shrunkTbl))
	require.NoError(t, fol.replica.ApplyTable(ctx, shrunkTbl))

	// Intercept CatchupDoneReq: invoke primary's handler (which calls RegisterExpanding)
	// but return a transport error to the follower so the follower never receives
	// CatchupDoneResp and stays in ModeCatchup / fenced!
	var dropDoneResp atomic.Bool
	dropDoneResp.Store(true)
	var doneIntercepted atomic.Bool
	mt.Register(prim.addr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == cluster.MsgCatchupDoneReq && dropDoneResp.Load() {
			_, _, _ = prim.replica.HandleRPC(rpcCtx, msgID, payload)
			doneIntercepted.Store(true)
			return 0, nil, errors.New("simulated dropped CatchupDoneResp")
		}
		return prim.replica.HandleRPC(rpcCtx, msgID, payload)
	})

	catchupFS := sim.NewSimFS(sim.NewRand(7469))
	err = fol.replica.RunCatchup(ctx, prim.addr, catchupFS)
	require.Error(t, err)
	require.True(t, doneIntercepted.Load())
	require.Equal(t, cluster.ModeCatchup, fol.replica.Mode(), "follower must remain in ModeCatchup after dropped CatchupDoneResp")

	// Advance clock across multiple probe intervals on this idle shard: primary
	// MUST NOT propose CmdExpandInSync while follower is still in ModeCatchup!
	for range 10 {
		clk.Advance(100 * time.Millisecond)
		time.Sleep(5 * time.Millisecond)
	}
	midSR, _ := coord.Table().Shard(1)
	require.NotContains(t, midSR.InSync, fol.id, "follower stuck in ModeCatchup must never be expanded into InSync")

	// Stop dropping CatchupDoneResp and let catchup complete -> follower enters
	// ModeFollower, acks the empty MsgReplBatch probe, and joins InSync in 1 RTT!
	dropDoneResp.Store(false)
	require.NoError(t, fol.replica.RunCatchup(ctx, prim.addr, catchupFS))
	require.Equal(t, cluster.ModeFollower, fol.replica.Mode())
	waitUntil(t, 3*time.Second, "follower expands into InSync after post-catchup MsgReplAck", func() bool {
		clk.Advance(25 * time.Millisecond)
		s, _ := coord.Table().Shard(1)
		return len(s.InSync) == 2
	})
}

// TestControllerStopUnblocksSlowInFlightRPC verifies that Controller.Stop()
// cancels the context passed into Step so Stop() returns promptly even when
// Step is blocked in a slow RPC callback.
func TestControllerStopUnblocksSlowInFlightRPC(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        sid,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		NodeID:         sr.Primary,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		Term:           sr.Term,
	})
	require.NoError(t, err)

	fol := sr.Replicas[1]
	if fol == sr.Primary {
		fol = sr.Replicas[0]
	}

	enteredRPC := make(chan struct{})
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		StepInterval:           100 * time.Millisecond,
		SlowPrimaryThresholdUS: 1000,
		SlowPrimaryDuration:    200 * time.Millisecond,
		TransferPrimaryFunc: func(rpcCtx context.Context, _ string, _ uint32, _ string, _ uint64) error {
			select {
			case <-enteredRPC:
			default:
				close(enteredRPC)
			}
			<-rpcCtx.Done()
			return rpcCtx.Err()
		},
	})

	reportSlow := func() {
		_, rErr := coord.Report(ctx, cluster.NodeReport{
			NodeID: sr.Primary,
			BootID: tbl.Nodes[sr.Primary].BootID,
			Shards: map[uint32]cluster.ShardReport{
				sid: {ShardID: sid, Term: sr.Term, Role: "primary", Open: true, LocalApplyP99US: 20_000, DiskReadP99US: 100},
			},
		})
		require.NoError(t, rErr)
		_, rErr = coord.Report(ctx, cluster.NodeReport{
			NodeID: fol,
			BootID: tbl.Nodes[fol].BootID,
			Shards: map[uint32]cluster.ShardReport{
				sid: {ShardID: sid, Term: sr.Term, LastTerm: sr.Term, DurableLSN: 1, Role: "follower", Open: false, LocalApplyP99US: 100, DiskReadP99US: 100},
			},
		})
		require.NoError(t, rErr)
	}

	// Prime slowPrimarySince via one synchronous Step, then advance past
	// SlowPrimaryDuration so the very first background tick enters TransferPrepareFunc.
	reportSlow()
	require.NoError(t, ctrl.Step(ctx))
	clk.Advance(300 * time.Millisecond)
	reportSlow()

	ctrl.Start(ctx)
	waitUntil(t, 2*time.Second, "Controller.Step enters TransferPrepareFunc", func() bool {
		clk.Advance(100 * time.Millisecond)
		reportSlow()
		select {
		case <-enteredRPC:
			return true
		default:
			return false
		}
	})

	stopDone := make(chan struct{})
	go func() {
		ctrl.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Controller.Stop hung waiting on slow in-flight TransferPrepareFunc RPC")
	}
}

// TestExecuteMoveShardRejectsNonMemberFromNode verifies that MsgAdminMoveShard
// explicitly rejects a move whose fromNodeID is not in shard.Replicas instead
// of adding toNodeID as an unintended replica.
func TestExecuteMoveShardRejectsNonMemberFromNode(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           "n1:9000",
		AZ:             "az-a",
		BootID:         "b1",
		WALFS:          sim.NewSimFS(sim.NewRand(7471)),
		ShardFSFactory: makeSimShardFSFactory(7472),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("n1:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = n1.Close() }()
	mt.Register("n1:9000", n1.HandleRPC)

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3"},
			{ID: "n4", Addr: "n4:9000", AZ: "az-a", BootID: "b4"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	before, _ := coord.Table().Shard(sid)

	// Pick two nodes that are NOT currently replicas of sid.
	var nonMembers []string
	for _, id := range []string{"n1", "n2", "n3", "n4"} {
		if !tbl.IsReplica(sid, id) {
			nonMembers = append(nonMembers, id)
		}
	}
	require.Len(t, nonMembers, 2)

	payload := cluster.EncodeAdminMoveShardReq(cluster.AdminMoveShardReq{
		ShardID:    sid,
		FromNodeID: nonMembers[0],
		ToNodeID:   nonMembers[1],
	})
	respID, respBytes, err := n1.HandleRPC(ctx, cluster.MsgAdminMoveShard, payload)
	require.NoError(t, err)
	require.Equal(t, cluster.MsgAdminMoveShard, respID)
	moveErr := cluster.DecodeErrorResp(respBytes)
	require.ErrorIs(t, moveErr, cluster.ErrInvalidCommand)

	after, _ := coord.Table().Shard(sid)
	require.Equal(t, before.Replicas, after.Replicas, "rejected move must not add toNodeID to shard replicas")
}

// TestRollingUpgradeUnknownJSONFieldsTolerated verifies that DecodeCommand and
// DecodeTable ignore unknown forward-compatible JSON fields so mixed-version
// rolling upgrades never diverge Raft FSMs.
func TestRollingUpgradeUnknownJSONFieldsTolerated(t *testing.T) {
	cmd, err := cluster.DecodeCommand([]byte(`{"type":"remove_node","node_id":"n1","future_field":"v2"}`))
	require.NoError(t, err)
	require.Equal(t, cluster.CmdRemoveNode, cmd.Type)
	require.Equal(t, "n1", cmd.NodeID)

	tbl, err := cluster.DecodeTable([]byte(`{"version":1,"rf":2,"nodes":{},"shards":{},"future_table_field":123}`))
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl.Version)
	require.Equal(t, 2, tbl.RF)
}
