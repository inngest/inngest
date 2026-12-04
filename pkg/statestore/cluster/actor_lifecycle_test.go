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

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

// waitWallClock polls cond until it returns true or 30 s of wall time pass.
func waitWallClock(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	wallLimit := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(wallLimit) {
			t.Fatalf("waited 30s of wall time for %s", desc)
		}
		time.Sleep(time.Millisecond)
	}
}

// a promotion task runs while the controller elects the same node at a later
// term.  the table with the later term waits in the task slot.  the report
// loop then revokes the lease of the older term with that same table.  the
// queued promotion must still run, or the shard has no primary until the
// next table.
func TestRevokeKeepsQueuedPromotionOfSameTable(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	n1 := newTestReplicaNode(t, "node-1", 9601, clk, coord, mt, testNodeOpts{
		bootID: "b1",
		proposeFunc: func(pctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
			if cmd.Type == cluster.CmdConfirmTermBarrier && cmd.Term == 1 {
				once.Do(func() { close(entered) })
				<-release
				return nil, cluster.ErrTermStale
			}
			return coord.Propose(pctx, cmd)
		},
	})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9602, clk, coord, mt, testNodeOpts{bootID: "b2"})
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
	if row.Primary != "node-1" {
		tbl, err = coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   row.Epoch,
			ExpectedTerm:    row.Term,
			NodeID:          "node-1",
			CandidateBootID: "b1",
			NewInSync:       []string{"node-1", "node-2"},
			Force:           true,
		})
		require.NoError(t, err)
		row, _ = tbl.Shard(1)
	}
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl))

	first := make(chan error, 1)
	go func() { first <- n1.replica.ApplyTable(ctx, tbl) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first promotion did not reach its confirm")
	}

	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   row.Epoch,
		ExpectedTerm:    row.Term,
		NodeID:          "node-1",
		CandidateBootID: "b1",
		CandidateTerm:   row.Term,
		NewInSync:       []string{"node-1", "node-2"},
	})
	require.NoError(t, err)
	row2, _ := tbl2.Shard(1)
	require.Greater(t, row2.Term, row.Term)

	second := make(chan error, 1)
	go func() { second <- n1.replica.ApplyTable(ctx, tbl2) }()
	// the first ApplyTable returns when tbl2 cancels it and waits in the slot.
	select {
	case err := <-first:
		require.ErrorIs(t, err, cluster.ErrTermStale)
	case <-time.After(10 * time.Second):
		t.Fatal("tbl2 did not cancel the first promotion")
	}

	require.True(t, n1.replica.RevokeIfDeposedBy(tbl2))
	close(release)

	select {
	case err := <-second:
		require.NoError(t, err, "the queued promotion for tbl2 was dropped")
	case <-time.After(10 * time.Second):
		t.Fatal("ApplyTable(tbl2) did not return")
	}
	waitWallClock(t, "node-1 is the open primary at the term of tbl2", func() bool {
		clk.Advance(5 * time.Millisecond)
		grantLease(n1.replica, clk, 30*time.Second)
		return n1.replica.Mode() == cluster.ModePrimary && n1.replica.CurrentTerm() == row2.Term && n1.replica.IsOpen()
	})
}

// a deposed primary starts a catchup.  a truncate batch that passed the
// HandleRPC mode check before the catchup began reaches the follower while
// the catchup runs.  the truncate must not start, because the catchup
// replaces the WAL and the memory that the truncate task rebuilds.
func TestTruncateRefusedWhileCatchupRuns(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_100_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	opts := testNodeOpts{
		ackTimeout: 150 * time.Millisecond,
	}
	o1 := opts
	o1.bootID = "b1"
	o2 := opts
	o2.bootID = "b2"
	n1 := newTestReplicaNode(t, "n1", 9611, clk, coord, mt, o1)
	defer n1.close()
	n2 := newTestReplicaNode(t, "n2", 9612, clk, coord, mt, o2)
	defer n2.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	if sr, _ := tbl.Shard(1); sr.Primary != "n1" {
		tbl, err = coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    sr.Term,
			NodeID:          "n1",
			CandidateBootID: "b1",
			NewInSync:       []string{"n1", "n2"},
			Force:           true,
		})
		require.NoError(t, err)
	}
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl))
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
	waitWallClock(t, "n1 opens", func() bool {
		clk.Advance(5 * time.Millisecond)
		grantLease(n1.replica, clk, 30*time.Second)
		return n1.replica.Mode() == cluster.ModePrimary && n1.replica.IsOpen()
	})

	for i := uint64(1); i <= 5; i++ {
		_, err := extCreate(ctx, n1.eng, makeClusterCreateState(makeClusterRunID(96_100+i), fmt.Sprintf("c-%d", i)))
		require.NoError(t, err)
	}
	committed := n1.eng.CommittedLSN()
	waitWallClock(t, "n2 applies the committed writes", func() bool { return n2.eng.AppliedLSN() >= committed })

	// n2 never sees W.  n1 applies W to memory as primary.
	var dropRepl atomic.Bool
	dropRepl.Store(true)
	startEntered := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	releaseStart := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseStart()
	var blockStart atomic.Bool
	mt.SetDropHook(func(from, to string, msgID uint8, _ []byte, _ bool) error {
		if dropRepl.Load() && msgID == cluster.MsgReplBatch {
			return errors.New("dropped")
		}
		if blockStart.Load() && msgID == cluster.MsgCatchupStartReq && from == n1.addr {
			startOnce.Do(func() { close(startEntered) })
			<-release
		}
		return nil
	})
	defer mt.SetDropHook(nil)
	wctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	_, _ = extCreate(wctx, n1.eng, makeClusterCreateState(makeClusterRunID(96_200), "uncommitted"))
	cancel()
	require.Greater(t, n1.eng.AppliedLSN(), committed)

	var anchor wal.Record
	require.NoError(t, n1.walCoord.WAL().ReplayShardRange(1, committed, committed, func(rec wal.Record) error {
		anchor = rec
		return nil
	}))
	require.Equal(t, committed, anchor.LSN)

	// elect n2 at the next term.  n1 steps down to follower and keeps W.
	sr, _ := coord.Table().Shard(1)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          "n2",
		CandidateBootID: "b2",
		CandidateTerm:   sr.Term,
		NewInSync:       []string{"n2"},
	})
	require.NoError(t, err)
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl2))
	require.Equal(t, cluster.ModeFollower, n1.replica.Mode())
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl2))
	waitWallClock(t, "n2 opens at the next term", func() bool {
		clk.Advance(10 * time.Millisecond)
		grantLease(n2.replica, clk, 30*time.Second)
		return n2.replica.Mode() == cluster.ModePrimary && n2.replica.IsOpen()
	})
	sr2, _ := coord.Table().Shard(1)
	walTip := n1.eng.DurableLSN()
	require.Greater(t, walTip, anchor.LSN)

	blockStart.Store(true)
	catchErr := make(chan error, 1)
	go func() {
		catchErr <- n1.replica.RunCatchup(ctx, n2.addr, sim.NewSimFS(sim.NewRand(9613)))
	}()
	select {
	case <-startEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the catchup did not send its start request")
	}

	// the truncate batch passed the HandleRPC mode check before the catchup began.
	ack := n1.replica.Follower().HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              sr2.Epoch,
		Term:               sr2.Term,
		LeaderCommittedLSN: committed,
		TruncateToLSN:      anchor.LSN,
		TruncateToTerm:     anchor.Term,
		TruncateToHash:     anchor.PrefixHash,
	})
	require.False(t, ack.OK)
	require.NotEqual(t, cluster.ModeRecovering, n1.replica.Mode())
	require.Equal(t, walTip, n1.eng.DurableLSN(), "a truncate task ran while the catchup was in progress")

	releaseStart()
	blockStart.Store(false)
	dropRepl.Store(false)
	var cerr error
	waitWallClock(t, "the catchup ends", func() bool {
		clk.Advance(time.Millisecond)
		select {
		case cerr = <-catchErr:
			return true
		default:
			return false
		}
	})
	require.NoError(t, cerr)
	require.Equal(t, cluster.ModeFollower, n1.replica.Mode())
}

// a higher-term batch deposes a replica whose promotion task still runs.  the
// task can still append to the WAL and apply records until it posts its
// completion.  the deposition must not return, and the follower must not take
// a batch, before that.
func TestDepositionWaitsForCancelledPromotion(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_400_000, 0))
	mt := cluster.NewMemTransport(clk)
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(9621)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = wc.Close() }()
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(2<<20),
		engine.WithSharedWAL(wc),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseTask := func() { releaseOnce.Do(func() { close(release) }) }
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
				close(entered)
				<-pctx.Done()
				// the task keeps running after its cancel until release.
				<-release
				return nil, pctx.Err()
			}
			return coord.Propose(pctx, cmd)
		},
	})
	require.NoError(t, err)
	defer rep.Stop()
	// a failed test must end the promotion task before Stop waits for it.
	defer releaseTask()

	tbl := &cluster.Table{
		Version: 1,
		RF:      1,
		Nodes: map[string]cluster.NodeRow{
			"n1": {ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
		},
		RunShardIDs: []uint32{1},
		Shards: map[uint32]cluster.ShardRow{
			1: {
				ShardID:  1,
				Kind:     cluster.ShardKindRun,
				Epoch:    1,
				Term:     1,
				Primary:  "n1",
				Replicas: []string{"n1"},
				InSync:   []string{"n1"},
			},
		},
	}
	applyDone := make(chan error, 1)
	go func() { applyDone <- rep.ApplyTable(ctx, tbl) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the promotion did not reach its confirm")
	}

	batch := cluster.EncodeReplBatch(cluster.ReplBatchMsg{
		ShardID: 1,
		Epoch:   2,
		Term:    2,
		Records: []wal.Record{{ShardID: 1, Term: 2, LSN: 2, Type: wal.RecTermBarrier}},
	})
	deposeDone := make(chan struct{})
	go func() {
		defer close(deposeDone)
		_, _, _ = rep.HandleRPC(ctx, cluster.MsgReplBatch, batch)
	}()
	waitWallClock(t, "the higher-term batch deposes the replica", func() bool {
		return rep.Mode() == cluster.ModeFollower
	})
	require.Error(t, <-applyDone)

	// a batch for the new primary arrives while the cancelled task runs.
	nextDone := make(chan struct{})
	go func() {
		defer close(nextDone)
		_, _, _ = rep.HandleRPC(ctx, cluster.MsgReplBatch, batch)
	}()
	select {
	case <-deposeDone:
		t.Fatal("the deposition returned before the cancelled promotion task ended")
	case <-nextDone:
		t.Fatal("the follower handled a batch before the cancelled promotion task ended")
	case <-time.After(200 * time.Millisecond):
	}

	releaseTask()
	for _, ch := range []chan struct{}{deposeDone, nextDone} {
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatal("a batch did not return after the promotion task ended")
		}
	}
	require.False(t, rep.IsOpen())
	require.Equal(t, cluster.ModeFollower, rep.Mode())
}

// a replica that joins a shard runs one catchup, then streams from the
// primary in Expanding until ExpandInSync.  the epoch change of BeginExpand
// must not start a second catchup.  a second catchup refuses batches while
// the primary counts this replica toward commit, so writes stall.
func TestBeginExpandDoesNotRestartCatchup(t *testing.T) {
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:           2,
		numRunShards: 1,
	})
	ctx := context.Background()
	tbl := gc.coord.Table()
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)
	var x string
	for _, id := range []string{"n1", "n2", "n3"} {
		if !slices.Contains(sr.Replicas, id) {
			x = id
		}
	}
	require.NotEmpty(t, x)
	runID := gateRunID(uint64(gc.clk.NowMS()), 1)
	_, err := extCreate(ctx, gc.client, gateCreateState(runID, "hygiene-expand", 0))
	require.NoError(t, err)
	for i := 0; i < 10; i++ {
		_, err := extSvc(gc.client).SaveStep(ctx, runID, fmt.Sprintf("s%d", i), []byte(`"v"`))
		require.NoError(t, err)
	}

	var catchupStarts atomic.Int64
	var begun atomic.Bool
	hold := make(chan struct{})
	var holdOnce sync.Once
	releaseHold := func() { holdOnce.Do(func() { close(hold) }) }
	defer releaseHold()
	gc.coord.SetOnApply(func(cmd cluster.Command, _, _ *cluster.Table) {
		if cmd.Type == cluster.CmdBeginExpand && cmd.NodeID == x {
			begun.Store(true)
		}
	})
	defer gc.coord.SetOnApply(nil)
	xAddr := x + ":9000"
	// after BeginExpand, batches to x wait in wall time.  the sim clock
	// stands still, so no ack times out, and ExpandInSync waits until x has
	// reconciled the BeginExpand table.
	gc.mt.SetDropHook(func(from, to string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgCatchupStartReq && from == xAddr {
			catchupStarts.Add(1)
		}
		if msgID == cluster.MsgReplBatch && to == xAddr && begun.Load() {
			<-hold
		}
		return nil
	})
	defer gc.mt.SetDropHook(nil)

	_, err = gc.coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       sid,
		ExpectedEpoch: sr.Epoch,
		NodeID:        x,
	})
	require.NoError(t, err)
	waitUntilSim(t, gc.clk, 60*time.Second, "the primary proposes BeginExpand", func() bool {
		if begun.Load() {
			return true
		}
		gc.advanceClock(20 * time.Millisecond)
		return false
	}, gc.shardDiag)
	waitWallClock(t, "x reconciles the BeginExpand table", func() bool {
		cur, _ := gc.coord.Table().Shard(sid)
		return gc.nodes[x].Replica(sid).CurrentTerm() == cur.Term && slices.Contains(cur.Expanding, x)
	})
	time.Sleep(300 * time.Millisecond)
	releaseHold()
	waitUntilSim(t, gc.clk, 60*time.Second, "the new replica joins InSync", func() bool {
		gc.advanceClock(20 * time.Millisecond)
		cur, _ := gc.coord.Table().Shard(sid)
		return slices.Contains(cur.InSync, x)
	}, gc.shardDiag)
	require.Equal(t, int64(1), catchupStarts.Load(), "the epoch change of BeginExpand started another catchup")
}

// a replica in Expanding counts toward commit.  when it dies on an idle
// shard, the primary must not add it to InSync from an old ack.  the primary
// probes it, and the failed probe aborts the expand through the table.
func TestIdleShardDoesNotExpandDeadPeer(t *testing.T) {
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:           2,
		numRunShards: 1,
	})
	ctx := context.Background()
	tbl := gc.coord.Table()
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)
	var x string
	for _, id := range []string{"n1", "n2", "n3"} {
		if !slices.Contains(sr.Replicas, id) {
			x = id
		}
	}
	require.NotEmpty(t, x)
	runID := gateRunID(uint64(gc.clk.NowMS()), 2)
	_, err := extCreate(ctx, gc.client, gateCreateState(runID, "hygiene-dead-expand", 0))
	require.NoError(t, err)

	var dead atomic.Bool
	var expanded atomic.Bool
	var aborted atomic.Bool
	gc.coord.SetOnApply(func(cmd cluster.Command, _, _ *cluster.Table) {
		if cmd.NodeID != x {
			return
		}
		switch cmd.Type {
		case cluster.CmdBeginExpand:
			dead.Store(true)
		case cluster.CmdExpandInSync:
			expanded.Store(true)
		case cluster.CmdAbortExpand:
			aborted.Store(true)
		}
	})
	defer gc.coord.SetOnApply(nil)
	xAddr := x + ":9000"
	// x dies when BeginExpand commits.  no write runs after that.
	gc.mt.SetDropHook(func(from, to string, msgID uint8, _ []byte, _ bool) error {
		if dead.Load() && (to == xAddr || from == xAddr) {
			return errors.New("dropped")
		}
		return nil
	})
	defer gc.mt.SetDropHook(nil)

	_, err = gc.coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       sid,
		ExpectedEpoch: sr.Epoch,
		NodeID:        x,
	})
	require.NoError(t, err)
	waitUntilSim(t, gc.clk, 60*time.Second, "the primary aborts the expand of the dead replica", func() bool {
		gc.advanceClock(20 * time.Millisecond)
		return aborted.Load() || expanded.Load()
	}, gc.shardDiag)
	require.False(t, expanded.Load(), "the primary added a dead replica to InSync")
}

// a replica in Expanding counts toward commit.  when the controller marks its
// node degraded, the controller never lets it into InSync.  the primary must
// abort the expand, or the replica stays in the commit quorum without end.
func TestDegradedExpandingPeerIsAborted(t *testing.T) {
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:           2,
		numRunShards: 1,
	})
	ctx := context.Background()
	tbl := gc.coord.Table()
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)
	var x string
	for _, id := range []string{"n1", "n2", "n3"} {
		if !slices.Contains(sr.Replicas, id) {
			x = id
		}
	}
	require.NotEmpty(t, x)

	var begun atomic.Bool
	var expanded atomic.Bool
	var aborted atomic.Bool
	hold := make(chan struct{})
	var holdOnce sync.Once
	releaseHold := func() { holdOnce.Do(func() { close(hold) }) }
	defer releaseHold()
	gc.coord.SetOnApply(func(cmd cluster.Command, _, _ *cluster.Table) {
		if cmd.NodeID != x {
			return
		}
		switch cmd.Type {
		case cluster.CmdBeginExpand:
			begun.Store(true)
		case cluster.CmdExpandInSync:
			expanded.Store(true)
		case cluster.CmdAbortExpand:
			aborted.Store(true)
		}
	})
	defer gc.coord.SetOnApply(nil)
	xAddr := x + ":9000"
	gc.mt.SetDropHook(func(_, to string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgReplBatch && to == xAddr && begun.Load() {
			<-hold
		}
		return nil
	})
	defer gc.mt.SetDropHook(nil)

	_, err := gc.coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       sid,
		ExpectedEpoch: sr.Epoch,
		NodeID:        x,
	})
	require.NoError(t, err)
	waitUntilSim(t, gc.clk, 60*time.Second, "the primary proposes BeginExpand", func() bool {
		if begun.Load() {
			return true
		}
		gc.advanceClock(20 * time.Millisecond)
		return false
	}, gc.shardDiag)
	degraded := true
	_, err = gc.coord.Propose(ctx, cluster.Command{
		Type:     cluster.CmdSetNodeDegraded,
		NodeID:   x,
		Degraded: &degraded,
	})
	require.NoError(t, err)
	releaseHold()
	waitUntilSim(t, gc.clk, 30*time.Second, "the primary aborts the expand of the degraded replica", func() bool {
		gc.advanceClock(20 * time.Millisecond)
		return aborted.Load() || expanded.Load()
	}, gc.shardDiag)
	require.False(t, expanded.Load(), "a degraded replica joined InSync")
}

// a report that the node sent at the same clock reading as a lease revoke
// can be older than the revoke.  after a rejected transfer the primary
// restores itself at the same term with a revoked lease.  that report must
// not renew the lease, because the transfer target can already serve.
func TestReportAtRevokeInstantDoesNotRenew(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_700_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	n1 := newTestReplicaNode(t, "node-1", 9631, clk, coord, mt, testNodeOpts{bootID: "b1"})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9632, clk, coord, mt, testNodeOpts{bootID: "b2"})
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
	prim, fol := n1, n2
	if row.Primary == "node-2" {
		prim, fol = n2, n1
	}
	require.NoError(t, fol.replica.ApplyTable(ctx, tbl))
	require.NoError(t, prim.replica.ApplyTable(ctx, tbl))
	waitWallClock(t, "the primary opens", func() bool {
		clk.Advance(5 * time.Millisecond)
		grantLease(prim.replica, clk, 30*time.Second)
		return prim.replica.Mode() == cluster.ModePrimary && prim.replica.IsOpen()
	})

	// a draining target makes the table reject CmdTransferPrimary.
	drain := true
	_, err = coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: fol.id,
		Drain:  &drain,
	})
	require.NoError(t, err)
	row, _ = coord.Table().Shard(1)
	// the report goes out at the clock reading of the revoke.
	sent := prim.replica.OnReportSent()
	require.ErrorIs(t, prim.replica.ExecuteTransferPrimary(ctx, fol.id, row.Term), cluster.ErrInvalidCommand)
	require.Equal(t, cluster.ModePrimary, prim.replica.Mode())
	require.False(t, prim.replica.IsOpen())

	row, _ = coord.Table().Shard(1)
	prim.replica.OnReportAckTagged(row.Term, row.Epoch, sent, 30*time.Second, clk.NowMS())
	require.False(t, prim.replica.IsOpen(), "a report from the revoke instant opened the restored primary")
	require.False(t, prim.replica.Lease().Valid(clk.MonoNow()))

	clk.Advance(time.Millisecond)
	grantLease(prim.replica, clk, 30*time.Second)
	require.True(t, prim.replica.IsOpen(), "a report after the revoke opens the restored primary")
}

// a follower restarts with WAL records that it applied but did not persist
// as committed.  its commit point starts at the persisted commit.  on an idle
// shard no new record arrives, so the primary must still tell the follower
// the commit point.  without it the uncommitted tail never flushes to cold
// storage, and the shared WAL of the follower node never reclaims it.
func TestRestartedIdleFollowerCatchesUpCommit(t *testing.T) {
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
		},
		rf:           2,
		numRunShards: 1,
	})
	ctx := context.Background()
	tbl := gc.coord.Table()
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)
	fol := "n1"
	if sr.Primary == "n1" {
		fol = "n2"
	}
	runID := gateRunID(uint64(gc.clk.NowMS()), 3)
	_, err := extCreate(ctx, gc.client, gateCreateState(runID, "hygiene-idle-commit", 0))
	require.NoError(t, err)
	for i := 0; i < 8; i++ {
		_, err := extSvc(gc.client).SaveStep(ctx, runID, fmt.Sprintf("s%d", i), []byte(`"v"`))
		require.NoError(t, err)
	}
	prim := gc.nodes[sr.Primary].Engine(sid)
	target := prim.CommittedLSN()
	waitUntilSim(t, gc.clk, 10*time.Second, "the follower learns the commit point", func() bool {
		gc.advanceClock(5 * time.Millisecond)
		return gc.nodes[fol].Engine(sid).CommittedLSN() >= target
	}, gc.shardDiag)

	gc.crashNode(fol, sim.PowerLossDropAll)
	n := gc.restartNode(fol, fol+"-boot-2")
	eng := n.Engine(sid)
	require.NotNil(t, eng)
	t.Logf("after restart: durable=%d applied=%d committed=%d target=%d", eng.DurableLSN(), eng.AppliedLSN(), eng.CommittedLSN(), target)
	require.Less(t, eng.CommittedLSN(), target, "the restart must start below the commit point for this test")

	waitUntilSim(t, gc.clk, 30*time.Second, "the restarted follower learns the commit point without a new write", func() bool {
		gc.advanceClock(20 * time.Millisecond)
		cur := gc.nodes[fol].Engine(sid)
		return cur != nil && cur.CommittedLSN() >= target
	}, gc.shardDiag)
}

// two callers stop the same replica.  the second caller must return only
// after the first caller has stopped the old replicator.  unmountShard closes
// and wipes the store right after Stop returns.
func TestSecondStopWaitsForFirst(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_900_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	n1 := newTestReplicaNode(t, "node-1", 9641, clk, coord, mt, testNodeOpts{bootID: "b1"})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9642, clk, coord, mt, testNodeOpts{bootID: "b2"})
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
	prim, fol := n1, n2
	if row.Primary == "node-2" {
		prim, fol = n2, n1
	}
	require.NoError(t, fol.replica.ApplyTable(ctx, tbl))
	require.NoError(t, prim.replica.ApplyTable(ctx, tbl))
	waitWallClock(t, "the primary opens", func() bool {
		clk.Advance(5 * time.Millisecond)
		grantLease(prim.replica, clk, 30*time.Second)
		return prim.replica.Mode() == cluster.ModePrimary && prim.replica.IsOpen()
	})

	// a batch to the follower waits in the transport, so stopping the
	// replicator waits for it.
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	releaseBatch := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseBatch()
	mt.SetDropHook(func(_, to string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgReplBatch && to == fol.addr {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
		return nil
	})
	defer mt.SetDropHook(nil)
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = extCreate(wctx, prim.eng, makeClusterCreateState(makeClusterRunID(96_400), "stop-gate"))
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no batch reached the follower")
	}

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		prim.replica.Stop()
	}()
	waitWallClock(t, "the first Stop ends the event loop", func() bool {
		return prim.replica.Mode() == cluster.ModeStopped
	})
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		prim.replica.Stop()
	}()
	select {
	case <-secondDone:
		t.Fatal("the second Stop returned before the first Stop stopped the replicator")
	case <-time.After(200 * time.Millisecond):
	}
	releaseBatch()
	for _, ch := range []chan struct{}{firstDone, secondDone} {
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatal("a Stop did not return")
		}
	}
}

// a running catchup owns the task slot.  a table that promotes the node
// cancels the catchup and waits in the slot until the catchup ends.  if the
// promotion started at once, a cancel of that promotion would free the slot
// while the catchup still writes, and a truncate could run in parallel.
func TestPromotionWaitsForCatchupInSlot(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	n1 := newTestReplicaNode(t, "n1", 9651, clk, coord, mt, testNodeOpts{bootID: "b1"})
	defer n1.close()
	n2 := newTestReplicaNode(t, "n2", 9652, clk, coord, mt, testNodeOpts{bootID: "b2"})
	defer n2.close()
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	if sr, _ := tbl.Shard(1); sr.Primary != "n2" {
		tbl, err = coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    sr.Term,
			NodeID:          "n2",
			CandidateBootID: "b2",
			NewInSync:       []string{"n2", "n1"},
			Force:           true,
		})
		require.NoError(t, err)
	}
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl))
	waitWallClock(t, "n2 opens", func() bool {
		clk.Advance(5 * time.Millisecond)
		grantLease(n2.replica, clk, 30*time.Second)
		return n2.replica.Mode() == cluster.ModePrimary && n2.replica.IsOpen()
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	releaseStart := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseStart()
	mt.SetDropHook(func(from, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgCatchupStartReq && from == n1.addr {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
		return nil
	})
	defer mt.SetDropHook(nil)
	catchErr := make(chan error, 1)
	go func() { catchErr <- n1.replica.RunCatchup(ctx, n2.addr, sim.NewSimFS(sim.NewRand(9653))) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the catchup did not send its start request")
	}

	sr, _ := coord.Table().Shard(1)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          "n1",
		CandidateBootID: "b1",
		NewInSync:       []string{"n1"},
		Force:           true,
	})
	require.NoError(t, err)
	applyErr := make(chan error, 1)
	go func() { applyErr <- n1.replica.ApplyTable(ctx, tbl2) }()
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, cluster.ModeFollower, n1.replica.Mode(), "the promotion started while the catchup still ran")

	releaseStart()
	select {
	case err := <-catchErr:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled catchup did not return")
	}
	waitWallClock(t, "n1 promotes after the catchup ends", func() bool {
		clk.Advance(5 * time.Millisecond)
		grantLease(n1.replica, clk, 30*time.Second)
		return n1.replica.Mode() == cluster.ModePrimary && n1.replica.IsOpen()
	})
	require.NoError(t, <-applyErr)
}

// a primary that fenced itself for a planned transfer is a follower with a
// planned transfer.  a batch of a later term deposes it.  if the batch went
// to the follower instead, the transfer task could still restore this node
// as primary of the older term.
func TestHigherTermBatchDeposesPlannedTransfer(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_200_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	entered := make(chan struct{})
	var enterOnce sync.Once
	propose := func(pctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
		if cmd.Type == cluster.CmdTransferPrimary {
			enterOnce.Do(func() { close(entered) })
			<-pctx.Done()
			return nil, pctx.Err()
		}
		return coord.Propose(pctx, cmd)
	}
	n1 := newTestReplicaNode(t, "node-1", 9661, clk, coord, mt, testNodeOpts{bootID: "b1", proposeFunc: propose})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9662, clk, coord, mt, testNodeOpts{bootID: "b2", proposeFunc: propose})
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
	prim, fol := n1, n2
	if row.Primary == "node-2" {
		prim, fol = n2, n1
	}
	require.NoError(t, fol.replica.ApplyTable(ctx, tbl))
	require.NoError(t, prim.replica.ApplyTable(ctx, tbl))
	waitWallClock(t, "the primary opens", func() bool {
		clk.Advance(5 * time.Millisecond)
		grantLease(prim.replica, clk, 30*time.Second)
		return prim.replica.Mode() == cluster.ModePrimary && prim.replica.IsOpen()
	})
	row, _ = coord.Table().Shard(1)

	transferDone := make(chan struct{})
	go func() {
		defer close(transferDone)
		_ = prim.replica.ExecuteTransferPrimary(ctx, fol.id, row.Term)
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the transfer did not propose")
	}
	require.Equal(t, cluster.ModeFollower, prim.replica.Mode())
	require.True(t, prim.replica.HasPlannedTransfer(row.Term))

	_, payload, err := prim.replica.HandleRPC(ctx, cluster.MsgReplBatch, cluster.EncodeReplBatch(cluster.ReplBatchMsg{
		ShardID: 1,
		Epoch:   row.Epoch + 1,
		Term:    row.Term + 1,
	}))
	require.NoError(t, err)
	ack, err := cluster.DecodeReplAck(payload)
	require.NoError(t, err)
	require.False(t, ack.OK)
	require.False(t, prim.replica.HasPlannedTransfer(0), "a later-term batch did not depose the planned transfer")
	require.Equal(t, row.Term+1, prim.replica.CurrentTerm())
	select {
	case <-transferDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled transfer did not return")
	}
}

// a lease floor set at monotonic time 0 is a floor.  a SimClock starts at 0,
// and a real process can revoke right after it starts.  a report from that
// instant must not renew the lease of a primary that a rejected transfer
// restored.
func TestLeaseFloorAtMonoZero(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_400_000, 0))
	require.Equal(t, time.Duration(0), clk.MonoNow())
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	n1 := newTestReplicaNode(t, "node-1", 9671, clk, coord, mt, testNodeOpts{bootID: "b1"})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9672, clk, coord, mt, testNodeOpts{bootID: "b2"})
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
	prim, fol := n1, n2
	if row.Primary == "node-2" {
		prim, fol = n2, n1
	}
	require.NoError(t, fol.replica.ApplyTable(ctx, tbl))
	require.NoError(t, prim.replica.ApplyTable(ctx, tbl))
	waitWallClock(t, "the primary opens at mono 0", func() bool {
		grantLease(prim.replica, clk, 30*time.Second)
		return prim.replica.Mode() == cluster.ModePrimary && prim.replica.IsOpen()
	})
	require.Equal(t, time.Duration(0), clk.MonoNow())

	drain := true
	_, err = coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: fol.id,
		Drain:  &drain,
	})
	require.NoError(t, err)
	row, _ = coord.Table().Shard(1)
	require.ErrorIs(t, prim.replica.ExecuteTransferPrimary(ctx, fol.id, row.Term), cluster.ErrInvalidCommand)
	require.False(t, prim.replica.IsOpen())

	row, _ = coord.Table().Shard(1)
	prim.replica.OnReportAckTagged(row.Term, row.Epoch, 0, 30*time.Second, clk.NowMS())
	require.False(t, prim.replica.IsOpen(), "a report from mono 0 renewed the lease after a revoke at mono 0")
}
