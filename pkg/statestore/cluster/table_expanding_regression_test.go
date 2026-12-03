package cluster_test

import (
	"context"
	"encoding/binary"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestTableProtocolVersionRollingUpgradeGating(t *testing.T) {
	// Legacy JSON snapshot without protocol_version decodes as v1.
	legacyTbl, err := cluster.DecodeTable([]byte(`{"version":1,"rf":2,"nodes":{},"shards":{}}`))
	require.NoError(t, err)
	require.Equal(t, uint32(1), legacyTbl.ProtocolVersion)

	// Fresh CmdInit defaults to CurrentTableProtocolVersion (v2).
	defaultTbl, err := cluster.NewTable().Apply(cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	require.Equal(t, cluster.CurrentTableProtocolVersion, defaultTbl.ProtocolVersion)

	// Unsupported future protocol version in CmdInit is rejected.
	_, err = cluster.NewTable().Apply(cluster.Command{
		Type:            cluster.CmdInit,
		ProtocolVersion: cluster.CurrentTableProtocolVersion + 1,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		},
		RF:           1,
		NumRunShards: 1,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// Start a v1 cluster with mixed voter capabilities to test rolling upgrade.
	tbl, err := cluster.NewTable().Apply(cluster.Command{
		Type:            cluster.CmdInit,
		ProtocolVersion: 1,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true, Protocols: map[string]uint32{"table": 2}},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true, Protocols: map[string]uint32{"table": 1}},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: false},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	require.Equal(t, uint32(1), tbl.ProtocolVersion)

	sr, _ := tbl.Shard(1)
	tbl, err = tbl.Apply(cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        1,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		NodeID:         sr.Primary,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		Term:           sr.Term,
	})
	require.NoError(t, err)
	sr, _ = tbl.Shard(1)

	var nonReplica string
	for _, nid := range []string{"n1", "n2", "n3"} {
		if !slices.Contains(sr.Replicas, nid) {
			nonReplica = nid
			break
		}
	}
	require.NotEmpty(t, nonReplica)

	tbl, err = tbl.Apply(cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       1,
		ExpectedEpoch: sr.Epoch,
		NodeID:        nonReplica,
	})
	require.NoError(t, err)
	sr, _ = tbl.Shard(1)

	// Under v1, legacy ForceElect without AllowDataLoss on a non-ISR replica is allowed.
	v1Force, err := tbl.Apply(cluster.Command{
		Type:          cluster.CmdElectPrimary,
		ShardID:       1,
		ExpectedEpoch: sr.Epoch,
		NodeID:        nonReplica,
		Force:         true,
		AllowDataLoss: false,
	})
	require.NoError(t, err)
	v1ForceSR, _ := v1Force.Shard(1)
	require.Equal(t, nonReplica, v1ForceSR.Primary)

	// Under v1, legacy CmdExpandInSync without CmdBeginExpand is allowed.
	v1Expanded, err := tbl.Apply(cluster.Command{
		Type:            cluster.CmdExpandInSync,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		ProposerNodeID:  sr.Primary,
		ProposerBootID:  sr.PrimaryBootID,
		CandidateBootID: tbl.Nodes[nonReplica].BootID,
		NodeID:          nonReplica,
	})
	require.NoError(t, err)
	v1ExpSR, _ := v1Expanded.Shard(1)
	require.Contains(t, v1ExpSR.InSync, nonReplica)

	// Upgrading table protocol to v2 MUST be rejected while voter n2 still advertises v1.
	_, err = tbl.Apply(cluster.Command{
		Type:            cluster.CmdSetProtocol,
		ProtocolKey:     "table",
		ProtocolVersion: 2,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// Voter n2 upgrades and advertises Protocols["table"]=2.
	tbl, err = tbl.Apply(cluster.Command{
		Type:            cluster.CmdSetProtocol,
		NodeID:          "n2",
		ProtocolKey:     "table",
		ProtocolVersion: 2,
	})
	require.NoError(t, err)

	// Upgrading beyond CurrentTableProtocolVersion is rejected.
	_, err = tbl.Apply(cluster.Command{
		Type:            cluster.CmdSetProtocol,
		ProtocolKey:     "table",
		ProtocolVersion: cluster.CurrentTableProtocolVersion + 1,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// Now cluster-wide bump to v2 succeeds!
	tbl, err = tbl.Apply(cluster.Command{
		Type:            cluster.CmdSetProtocol,
		ProtocolKey:     "table",
		ProtocolVersion: 2,
	})
	require.NoError(t, err)
	require.Equal(t, uint32(2), tbl.ProtocolVersion)

	// Downgrade from v2 to v1 is rejected.
	_, err = tbl.Apply(cluster.Command{
		Type:            cluster.CmdSetProtocol,
		ProtocolKey:     "table",
		ProtocolVersion: 1,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	sr, _ = tbl.Shard(1)
	// Under v2, ForceElect without AllowDataLoss on non-ISR replica is REJECTED.
	_, err = tbl.Apply(cluster.Command{
		Type:          cluster.CmdElectPrimary,
		ShardID:       1,
		ExpectedEpoch: sr.Epoch,
		NodeID:        nonReplica,
		Force:         true,
		AllowDataLoss: false,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// Under v2, CmdExpandInSync without CmdBeginExpand is REJECTED.
	_, err = tbl.Apply(cluster.Command{
		Type:            cluster.CmdExpandInSync,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		ProposerNodeID:  sr.Primary,
		ProposerBootID:  sr.PrimaryBootID,
		CandidateBootID: tbl.Nodes[nonReplica].BootID,
		NodeID:          nonReplica,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// CmdBeginExpand adds nonReplica to Expanding.
	tblBegin, err := tbl.Apply(cluster.Command{
		Type:            cluster.CmdBeginExpand,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		ProposerNodeID:  sr.Primary,
		ProposerBootID:  sr.PrimaryBootID,
		CandidateBootID: tbl.Nodes[nonReplica].BootID,
		NodeID:          nonReplica,
	})
	require.NoError(t, err)
	require.NoError(t, tblBegin.ValidateInvariants())
	srBegin, _ := tblBegin.Shard(1)
	require.Equal(t, []string{nonReplica}, srBegin.Expanding)

	// Members of Expanding are NEVER electable (non-force or force without AllowDataLoss).
	_, err = tblBegin.Apply(cluster.Command{
		Type:          cluster.CmdElectPrimary,
		ShardID:       1,
		ExpectedEpoch: srBegin.Epoch,
		NodeID:        nonReplica,
		CandidateTerm: srBegin.Term,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// Electing an InSync primary clears ShardRow.Expanding.
	var otherISR string
	for _, m := range srBegin.InSync {
		if m != srBegin.Primary {
			otherISR = m
			break
		}
	}
	tblElected, err := tblBegin.Apply(cluster.Command{
		Type:          cluster.CmdElectPrimary,
		ShardID:       1,
		ExpectedEpoch: srBegin.Epoch,
		NodeID:        otherISR,
		CandidateTerm: srBegin.Term,
	})
	require.NoError(t, err)
	srElected, _ := tblElected.Shard(1)
	require.Empty(t, srElected.Expanding)

	// CmdAbortExpand removes nonReplica from Expanding cleanly.
	tblAborted, err := tblBegin.Apply(cluster.Command{
		Type:           cluster.CmdAbortExpand,
		ShardID:        1,
		ExpectedEpoch:  srBegin.Epoch,
		ExpectedTerm:   srBegin.Term,
		ProposerNodeID: srBegin.Primary,
		ProposerBootID: srBegin.PrimaryBootID,
		NodeID:         nonReplica,
	})
	require.NoError(t, err)
	require.NoError(t, tblAborted.ValidateInvariants())
	srAborted, _ := tblAborted.Shard(1)
	require.Empty(t, srAborted.Expanding)

	// CmdExpandInSync from Expanding atomically moves nonReplica into InSync.
	tblDone, err := tblBegin.Apply(cluster.Command{
		Type:            cluster.CmdExpandInSync,
		ShardID:         1,
		ExpectedEpoch:   srBegin.Epoch,
		ExpectedTerm:    srBegin.Term,
		ProposerNodeID:  srBegin.Primary,
		ProposerBootID:  srBegin.PrimaryBootID,
		CandidateBootID: tblBegin.Nodes[nonReplica].BootID,
		NodeID:          nonReplica,
	})
	require.NoError(t, err)
	require.NoError(t, tblDone.ValidateInvariants())
	srDone, _ := tblDone.Shard(1)
	require.Empty(t, srDone.Expanding)
	require.Contains(t, srDone.InSync, nonReplica)
}

func TestTableDrivenExpandingHoldsCommitsAcrossAmbiguousErrorAndEpochBumpAndAbortsDeadPeer(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	var (
		blockExpand atomic.Bool
		expandCalls atomic.Int32
		abortCalls  atomic.Int32
	)
	blockExpand.Store(true)

	n1Disk := newGateNodeDisk(9401)
	n1WAL, err := wal.Open(n1Disk.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	n1WC := wal.NewNodeWALCoordinator(n1WAL, clk)
	n1Rec := cluster.NewDeferredReclaimer()
	n1Eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(2<<20),
		engine.WithMaxRuns(512),
		engine.WithSharedWAL(n1WC),
		engine.WithReclaimHookWithLSN(n1Rec.Hook),
	)
	require.NoError(t, err)
	n1Rep, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:           1,
		Kind:              cluster.ShardKindRun,
		NodeID:            "n1",
		BootID:            "b1",
		SelfAddr:          "n1:9000",
		Clock:             clk,
		WALCoord:          n1WC,
		Coordinator:       coord,
		Transport:         mt.Client("n1:9000"),
		Engine:            n1Eng,
		DeferredReclaimer: n1Rec,
		CommitLevel:       cluster.CommitLevelAll,
		AckTimeout:        100 * time.Millisecond,
		ProposeFunc: func(pctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
			if cmd.Type == cluster.CmdExpandInSync && blockExpand.Load() {
				expandCalls.Add(1)
				return nil, cluster.ErrNotLeader
			}
			if cmd.Type == cluster.CmdAbortExpand {
				abortCalls.Add(1)
			}
			return coord.Propose(pctx, cmd)
		},
	})
	require.NoError(t, err)
	defer func() {
		n1Rep.Stop()
		_ = n1Eng.Close()
		_ = n1WC.Close()
	}()
	mt.Register("n1:9000", n1Rep.HandleRPC)

	n2 := newTestReplicaNode(t, "n2", 9402, clk, coord, mt, testNodeOpts{bootID: "b2", commitLevel: cluster.CommitLevelAll})
	defer n2.close()
	n3 := newTestReplicaNode(t, "n3", 9403, clk, coord, mt, testNodeOpts{bootID: "b3", commitLevel: cluster.CommitLevelAll})
	defer n3.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
			{ID: "n3", Addr: n3.addr, AZ: "az-c", BootID: "b3"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr0, _ := tbl.Shard(1)
	require.Equal(t, "n1", sr0.Primary)
	// Ensure n2 is the initial follower (if placement picked n3, swap targets).
	joining := n2
	spare := n3
	if !slices.Contains(sr0.Replicas, "n2") {
		joining = n3
		spare = n2
	}

	grantLease(joining.replica, clk, 30*time.Second)
	require.NoError(t, joining.replica.ApplyTable(ctx, tbl))
	grantLease(n1Rep, clk, 30*time.Second)
	require.NoError(t, n1Rep.ApplyTable(ctx, tbl))
	grantLease(n1Rep, clk, 30*time.Second)

	// Shrink joining out of InSync so primary runs at RF=1.
	sr, _ := coord.Table().Shard(1)
	tbl, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        1,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		ProposerNodeID: "n1",
		ProposerBootID: "b1",
		NodeID:         joining.id,
	})
	require.NoError(t, err)
	require.NoError(t, n1Rep.ApplyTable(ctx, tbl))

	// Register joining as expanding: Step 1 (CmdBeginExpand) commits into
	// ShardRow.Expanding, then Step 2 (CmdExpandInSync) hits ambiguous ErrNotLeader.
	_, curLSN, _, _ := n1Eng.WALState()
	require.True(t, n1Rep.Replicator().RegisterExpanding(joining.id, coord.Table().Nodes[joining.id].BootID, curLSN+1))

	waitUntil(t, 3*time.Second, "CmdBeginExpand commits and CmdExpandInSync attempts fail ambiguously", func() bool {
		clk.Advance(20 * time.Millisecond)
		s, _ := coord.Table().Shard(1)
		return slices.Contains(s.Expanding, joining.id) && expandCalls.Load() >= 1
	})

	// Deliver an UNRELATED Epoch bump (CmdAddReplica adding spare) via ApplyTable.
	// ShardRow.Expanding stays durable in Raft across the unrelated Epoch bump so
	// commits STILL hold on joining.
	sr, _ = coord.Table().Shard(1)
	tblBumped, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       1,
		ExpectedEpoch: sr.Epoch,
		NodeID:        spare.id,
	})
	require.NoError(t, err)
	require.NoError(t, n1Rep.ApplyTable(ctx, tblBumped))
	srBumped, _ := coord.Table().Shard(1)
	require.Contains(t, srBumped.Expanding, joining.id)

	// Partition joining so it cannot ack; a primary write MUST remain held
	// (cannot commit without joining while joining is in ShardRow.Expanding).
	mt.Partition("n1:9000", joining.addr)
	writeErrCh := make(chan error, 1)
	go func() {
		_, wErr := n1Eng.Create(ctx, makeClusterCreateState(makeClusterRunID(9410), "hold-across-epoch-bump"))
		writeErrCh <- wErr
	}()

	// Wait briefly without advancing SimClock past AckTimeout: write must stay blocked.
	select {
	case err := <-writeErrCh:
		t.Fatalf("write committed prematurely without Expanding peer: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	// Now advance SimClock past AckTimeout so the dead/partitioned Expanding
	// peer triggers CmdAbortExpand via handleSlowFollower and unblocks the write!
	waitUntil(t, 3*time.Second, "dead Expanding peer aborted via CmdAbortExpand", func() bool {
		clk.Advance(50 * time.Millisecond)
		s, _ := coord.Table().Shard(1)
		return !slices.Contains(s.Expanding, joining.id) && abortCalls.Load() >= 1
	})
	require.NoError(t, n1Rep.ApplyTable(ctx, coord.Table()))

	select {
	case wErr := <-writeErrCh:
		require.NoError(t, wErr, "primary write must unblock and commit once dead Expanding peer is aborted")
	case <-time.After(2 * time.Second):
		t.Fatal("primary write did not unblock after CmdAbortExpand")
	}
}

func TestIdemStorePendingMinLSNClampsBarrierReclaimAndPreservesCommitTracking(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_100_000, 0))

	// Produce 3 durable WAL records on a primary IdemStore.
	pFS := sim.NewSimFS(sim.NewRand(9501))
	pWAL, err := wal.Open(pFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = pWAL.Close() }()
	pStore, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  51,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(pWAL, clk),
	})
	require.NoError(t, err)
	defer func() { _ = pStore.Close() }()
	pStore.Unfence(1)

	for i := 1; i <= 3; i++ {
		_, _, err = pStore.Claim(ctx, "acct", "k"+string(rune('0'+i)), makeClusterRunID(uint64(9500+i)).RunID, time.Hour)
		require.NoError(t, err)
	}
	var recs []wal.Record
	require.NoError(t, pWAL.ReplayShard(51, 1, func(rec wal.Record) error {
		recs = append(recs, rec)
		return nil
	}))
	require.Len(t, recs, 3)

	// Follower IdemStore with SnapFS and commitTracking enabled (like Replica).
	fWALFS := sim.NewSimFS(sim.NewRand(9502))
	fSnapFS := sim.NewSimFS(sim.NewRand(9503))
	fWAL, err := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = fWAL.Close() }()
	fCoord := wal.NewNodeWALCoordinator(fWAL, clk)
	fStore, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  51,
		Clock:    clk,
		WALCoord: fCoord,
		SnapFS:   fSnapFS,
	})
	require.NoError(t, err)
	defer func() { _ = fStore.Close() }()
	fStore.EnableCommitTracking(true)

	// Replicate LSN 1..3 with leaderCommittedLSN=1 so LSN 2..3 stay in
	// pendingReplicated (pendingMinLSN == 2).
	require.NoError(t, fStore.ApplyReplicatedWithCommit(recs, 1))
	require.Equal(t, uint64(3), fStore.DurableLSN())
	require.Equal(t, uint64(1), fStore.AppliedLSN())
	require.Equal(t, uint64(1), fStore.CommittedLSN())

	// AppendTermBarrier writes LSN 4, but AppliedLSN MUST remain clamped <= pendingMinLSN-1 (1).
	barrierLSN, err := fStore.AppendTermBarrier(2)
	require.NoError(t, err)
	require.Equal(t, uint64(4), barrierLSN)
	require.Equal(t, uint64(1), fStore.AppliedLSN(), "AppendTermBarrier must not advance AppliedLSN past pendingMinLSN-1")

	// ReclaimWAL MUST keep checkpoint <= pendingMinLSN (2) so pending records are never reclaimed.
	require.NoError(t, fStore.ReclaimWAL())
	require.LessOrEqual(t, fWAL.Checkpoint(51), uint64(2), "ReclaimWAL must not advance checkpoint past pendingMinLSN")

	// FlushPendingReplicated drains pendingReplicated and advances AppliedLSN through the barrier.
	require.NoError(t, fStore.FlushPendingReplicated())
	require.Equal(t, uint64(4), fStore.AppliedLSN())

	// RebuildFromWAL MUST preserve commitTracking=true on a follower (no repHook/readWaiter):
	// attempting an unhooked primary Claim must still fail with ErrFenced.
	require.NoError(t, fStore.RebuildFromWAL(1))
	fStore.Unfence(2)
	_, _, claimErr := fStore.Claim(ctx, "acct", "after-rebuild", ulid.Make(), time.Hour)
	require.ErrorIs(t, claimErr, engine.ErrFenced, "RebuildFromWAL must preserve commitTracking=true on followers")
}

type gatedRPCTransport struct {
	mu       sync.Mutex
	calls    int
	onCall   func(callNum int, ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error)
}

func (g *gatedRPCTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	g.mu.Lock()
	g.calls++
	n := g.calls
	fn := g.onCall
	g.mu.Unlock()
	return fn(n, ctx, addr, msgID, payload)
}

func (g *gatedRPCTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return g.Call(ctx, addr, msgID, payload)
}

func TestReplicatorResetGenDiscardsStalePreCatchupAck(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_765_200_000, 0))
	tail := cluster.NewTail(0, 0)
	tail.Append(wal.Record{ShardID: 1, Term: 1, LSN: 1, PrefixHash: 0x11})
	tail.Append(wal.Record{ShardID: 1, Term: 1, LSN: 2, PrefixHash: 0x22})
	tail.Append(wal.Record{ShardID: 1, Term: 1, LSN: 3, PrefixHash: 0x33})

	firstCallEntered := make(chan struct{})
	releaseFirstCall := make(chan struct{})
	var (
		beginMu     sync.Mutex
		beginEvents []string
	)

	tr := &gatedRPCTransport{
		onCall: func(callNum int, _ context.Context, _ string, _ uint8, _ []byte) (uint8, []byte, error) {
			if callNum == 1 {
				close(firstCallEntered)
				<-releaseFirstCall
				// Return a stale pre-catchup ack carrying an old BootID and
				// NeedCatchup/low DurableLSN that must be discarded!
				return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
					ShardID:    1,
					Epoch:      1,
					Term:       1,
					OK:         true,
					DurableLSN: 3,
					AppliedLSN: 3,
					BootID:     "stale-pre-catchup-boot",
				}), nil
			}
			return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
				ShardID:    1,
				Epoch:      1,
				Term:       1,
				OK:         true,
				DurableLSN: 3,
				AppliedLSN: 3,
				BootID:     "fresh-post-catchup-boot",
			}), nil
		},
	}

	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:     1,
		NodeID:      "p",
		Epoch:       1,
		Term:        1,
		BaseLSN:     3,
		Replicas:    []string{"p", "f1"},
		InSync:      []string{"p"},
		Clock:       clk,
		Transport:   tr,
		Tail:        tail,
		CommitLevel: cluster.CommitLevelAll,
		AckTimeout:  5 * time.Second,
		OnBeginExpand: func(peerID, peerBootID string) {
			beginMu.Lock()
			beginEvents = append(beginEvents, peerID+":"+peerBootID)
			beginMu.Unlock()
		},
	})
	defer rep.Stop()

	// Wait until the pre-catchup RPC is in flight.
	select {
	case <-firstCallEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pre-catchup RPC")
	}

	// RegisterExpanding increments p.resetGen while call #1 is still in flight.
	require.True(t, rep.RegisterExpanding("f1", "fresh-post-catchup-boot", 4))

	// Release the stale pre-catchup ack: resetGen MUST discard it and only fire
	// OnBeginExpand once the fresh post-catchup RPC completes!
	close(releaseFirstCall)

	waitUntil(t, 2*time.Second, "OnBeginExpand fired with fresh post-catchup boot", func() bool {
		beginMu.Lock()
		defer beginMu.Unlock()
		return len(beginEvents) > 0
	})

	beginMu.Lock()
	got := slices.Clone(beginEvents)
	beginMu.Unlock()
	require.Equal(t, []string{"f1:fresh-post-catchup-boot"}, got, "stale pre-catchup ack must be discarded by resetGen")
}

func TestCatchupLiveBatchCodecBackwardCompatibleAndPromotionHoldsCommittedLSN(t *testing.T) {
	// 1. CatchupLiveBatchMsg round-trips LeaderCommittedLSN and decodes legacy frames.
	orig := cluster.CatchupLiveBatchMsg{
		ShardID:            7,
		SessionID:          42,
		Term:               3,
		BaseTerm:           2,
		BaseLSN:            10,
		BasePrefixHash:     0xabcdef,
		LeaderCommittedLSN: 12,
		Records: []wal.Record{
			{Type: wal.RecUpdateMeta, ShardID: 7, Term: 3, LSN: 11, PrefixHash: 0x111, Payload: []byte("p1")},
		},
	}
	encoded := cluster.EncodeCatchupLiveBatch(orig)
	decoded, err := cluster.DecodeCatchupLiveBatch(encoded)
	require.NoError(t, err)
	require.Equal(t, orig, decoded)

	// Strip trailing 8-byte LeaderCommittedLSN to simulate a legacy v1 frame.
	legacyEncoded := encoded[:len(encoded)-8]
	// Sanity-check the trailing 8 bytes were indeed LeaderCommittedLSN.
	require.Equal(t, uint64(12), binary.LittleEndian.Uint64(encoded[len(encoded)-8:]))
	legacyDecoded, err := cluster.DecodeCatchupLiveBatch(legacyEncoded)
	require.NoError(t, err)
	require.Equal(t, uint64(0), legacyDecoded.LeaderCommittedLSN)
	require.Equal(t, orig.Records, legacyDecoded.Records)

	// 2. Promotion holds store.SetCommittedLSN during ModeInit until
	// CmdConfirmTermBarrier succeeds and FlushPendingReplicated runs, and
	// seedTailFromWAL seeds retained WAL records even when checkpoint > walPrevLSN.
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_300_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9002", AZ: "az-a", BootID: "b1"},
		},
		RF:            1,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	require.NoError(t, err)

	disk2 := newGateNodeDisk(9602)
	w2, err := wal.Open(disk2.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc2 := wal.NewNodeWALCoordinator(w2, clk)
	idem2, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  2,
		Clock:    clk,
		WALCoord: wc2,
		SnapFS:   sim.NewSimFS(sim.NewRand(9603)),
	})
	require.NoError(t, err)

	confirmEntered2 := make(chan struct{})
	releaseConfirm2 := make(chan struct{})
	var confirmOnce2 sync.Once
	var failConfirm atomic.Bool
	failConfirm.Store(true)

	rep2, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:     2,
		Kind:        cluster.ShardKindIdem,
		NodeID:      "n1",
		BootID:      "b1",
		SelfAddr:    "n1:9002",
		Clock:       clk,
		WALCoord:    wc2,
		Coordinator: coord,
		Transport:   mt.Client("n1:9002"),
		IdemStore:   idem2,
		CommitLevel: cluster.CommitLevelAll,
		ProposeFunc: func(pctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
			if cmd.Type == cluster.CmdConfirmTermBarrier {
				confirmOnce2.Do(func() { close(confirmEntered2) })
				<-releaseConfirm2
				if failConfirm.Load() {
					return nil, cluster.ErrTermStale
				}
			}
			return coord.Propose(pctx, cmd)
		},
	})
	require.NoError(t, err)
	defer func() {
		rep2.Stop()
		_ = idem2.Close()
		_ = wc2.Close()
	}()
	mt.Register("n1:9002", rep2.HandleRPC)

	applyDone := make(chan error, 1)
	go func() {
		applyDone <- rep2.ApplyTable(ctx, tbl)
	}()

	select {
	case <-confirmEntered2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CmdConfirmTermBarrier")
	}

	// RecTermBarrier (LSN 1) is durable in WAL and committed in the promotion
	// Replicator, yet idem2.CommittedLSN() MUST still be 0 while ModeInit
	// promotion has not confirmed CmdConfirmTermBarrier!
	require.Equal(t, uint64(1), idem2.DurableLSN())
	require.Equal(t, uint64(0), idem2.CommittedLSN(), "store.CommittedLSN must stay held during ModeInit promotion before CmdConfirmTermBarrier")

	close(releaseConfirm2)
	require.ErrorIs(t, <-applyDone, cluster.ErrTermStale)
	require.Equal(t, uint64(0), idem2.CommittedLSN(), "aborted promotion must never advance store.CommittedLSN")

	// Advance WAL checkpoint past LSN 1 (simulating checkpoint ahead of retained
	// barrier) and retry promotion: seedTailFromWAL must still seed LSN 1 and
	// promotion must succeed and advance idem2.CommittedLSN() to 1!
	wc2.UpdateCheckpoint(2, 2)
	failConfirm.Store(false)
	require.NoError(t, rep2.ApplyTable(ctx, tbl))
	require.Equal(t, cluster.ModePrimary, rep2.Mode())
	require.Equal(t, uint64(1), idem2.CommittedLSN())
	require.Equal(t, uint64(1), rep2.Tail().MaxLSN())
}
