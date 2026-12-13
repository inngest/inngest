package cluster_test

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// confirmedPair is a run shard on two replicas with a confirmed term and one
// run that both replicas committed.
type confirmedPair struct {
	ctx   context.Context
	clk   *sim.SimClock
	coord *cluster.MemCoordinator
	mt    *cluster.MemTransport
	prim  *testReplicaNode
	fol   *testReplicaNode
}

func newConfirmedPair(t *testing.T, seed uint64) *confirmedPair {
	t.Helper()
	p := &confirmedPair{
		ctx: context.Background(),
		clk: sim.NewSimClock(time.Unix(1_768_900_000, 0)),
	}
	p.coord = cluster.NewMemCoordinator(p.clk)
	p.mt = cluster.NewMemTransport(p.clk)
	n1 := newTestReplicaNode(t, "node-1", seed, p.clk, p.coord, p.mt, testNodeOpts{bootID: "b1"})
	n2 := newTestReplicaNode(t, "node-2", seed+1, p.clk, p.coord, p.mt, testNodeOpts{bootID: "b2"})
	p.prim, p.fol = n1, n2
	t.Cleanup(func() {
		p.prim.close()
		p.fol.close()
		_ = p.coord.Close()
	})
	tbl, err := p.coord.Propose(p.ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{
				ID:     "node-1",
				Addr:   n1.addr,
				AZ:     "az-a",
				BootID: "b1",
			},
			{
				ID:     "node-2",
				Addr:   n2.addr,
				AZ:     "az-b",
				BootID: "b2",
			},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	if row, _ := tbl.Shard(1); row.Primary == "node-2" {
		p.prim, p.fol = n2, n1
	}
	require.NoError(t, p.fol.replica.ApplyTable(p.ctx, tbl))
	require.NoError(t, p.prim.replica.ApplyTable(p.ctx, tbl))
	ttl := p.leaseTTL()
	waitUntilSim(t, p.clk, 4*ttl, "the primary confirms its term and opens", func() bool {
		p.clk.Advance(ttl / 100)
		grantLease(p.prim.replica, p.clk, ttl)
		row, _ := p.coord.Table().Shard(1)
		return p.prim.replica.Mode() == cluster.ModePrimary && p.prim.replica.IsOpen() && row.MinCommittedTerm == row.Term
	})
	_, err = extCreate(p.ctx, p.prim.eng, makeClusterCreateState(makeClusterRunID(uint64(seed)), ""))
	require.NoError(t, err)
	target := p.prim.eng.CommittedLSN()
	waitUntilSim(t, p.clk, 4*ttl, "the follower commits the run", func() bool {
		p.clk.Advance(ttl / 100)
		grantLease(p.prim.replica, p.clk, ttl)
		return p.fol.eng.CommittedLSN() >= target
	})
	return p
}

func (p *confirmedPair) leaseTTL() time.Duration {
	return p.coord.Table().LeaseTTL()
}

func (p *confirmedPair) row(t *testing.T) cluster.ShardRow {
	t.Helper()
	row, ok := p.coord.Table().Shard(1)
	require.True(t, ok)
	return row
}

// registerBoot makes the table name a new process of nodeID.
func (p *confirmedPair) registerBoot(t *testing.T, nodeID, bootID string) {
	t.Helper()
	node := p.coord.Table().Nodes[nodeID]
	node.BootID = bootID
	_, err := p.coord.Propose(p.ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: node,
	})
	require.NoError(t, err)
}

// restartFollowerOnEmptyDisk stops the follower and starts it again on a new
// empty disk with a new BootID.
func (p *confirmedPair) restartFollowerOnEmptyDisk(t *testing.T, seed uint64, bootID string) {
	t.Helper()
	p.fol.close()
	p.fol = newTestReplicaNode(t, p.fol.id, seed, p.clk, p.coord, p.mt, testNodeOpts{bootID: bootID})
	p.registerBoot(t, p.fol.id, bootID)
}

// transfer runs a planned transfer from the primary to the follower and
// moves the sim clock until it returns.  the transfer flush stops after
// LeaseTTL, so 4*LeaseTTL bounds every outcome.
func (p *confirmedPair) transfer(t *testing.T) error {
	t.Helper()
	term := p.row(t).Term
	done := make(chan error, 1)
	go func() {
		done <- p.prim.replica.ExecuteTransferPrimary(p.ctx, p.fol.id, term)
	}()
	ttl := p.leaseTTL()
	var err error
	waitUntilSim(t, p.clk, 4*ttl, "the transfer returns", func() bool {
		select {
		case err = <-done:
			return true
		default:
		}
		p.clk.Advance(ttl / 100)
		return false
	})
	return err
}

// a replica that starts on an empty disk for a shard with a confirmed term
// must report NeedsCatchup.  without it the controller sees an InSync
// follower with no error and can make it primary.
func TestEmptyDiskFollowerLatchesNeedsCatchup(t *testing.T) {
	p := newConfirmedPair(t, 9710)
	p.restartFollowerOnEmptyDisk(t, 9720, "b-empty")
	require.NoError(t, p.fol.replica.ApplyTable(p.ctx, p.coord.Table()))

	rep := p.fol.replica.BuildReport()
	require.Zero(t, rep.DurableLSN)
	require.Zero(t, rep.LastTerm)
	require.True(t, p.fol.replica.NeedsCatchup(), "a follower on an empty disk must latch NeedsCatchup")
	require.True(t, rep.NeedsCatchup, "the report of a follower on an empty disk must carry NeedsCatchup")
}

// a new shard has no committed record before its first term is confirmed.
// its empty followers must not latch NeedsCatchup, because they get every
// record from the first primary.
func TestEmptyFollowerOfNewShardDoesNotLatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_900_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	n1 := newTestReplicaNode(t, "node-1", 9730, clk, coord, mt, testNodeOpts{bootID: "b1"})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9731, clk, coord, mt, testNodeOpts{bootID: "b2"})
	defer n2.close()
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{
				ID:     "node-1",
				Addr:   n1.addr,
				AZ:     "az-a",
				BootID: "b1",
			},
			{
				ID:     "node-2",
				Addr:   n2.addr,
				AZ:     "az-b",
				BootID: "b2",
			},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	row, _ := tbl.Shard(1)
	require.Zero(t, row.MinCommittedTerm)
	fol := n1
	if row.Primary == "node-1" {
		fol = n2
	}
	require.NoError(t, fol.replica.ApplyTable(ctx, tbl))
	require.False(t, fol.replica.NeedsCatchup())
}

// a transfer must wait for an ack from the target process that the table
// names.  here the table names a new process of the follower and the old
// process still acks.  without the check the flush passes on the acks of the
// old process and the transfer commits.
func TestTransferWaitsForAckFromCurrentTargetProcess(t *testing.T) {
	p := newConfirmedPair(t, 9740)
	primID := p.prim.id
	p.registerBoot(t, p.fol.id, "b2-new")

	err := p.transfer(t)
	require.Error(t, err, "the transfer must not finish without an ack from the current target process")
	require.Equal(t, primID, p.row(t).Primary)
}

// the transfer command names the target process whose ack the flush
// counted.  the table then refuses the transfer when the target restarts
// after that ack.  without it the command names the new process and the
// transfer commits to a process that acked nothing.
func TestTransferCommandNamesFlushedTargetProcess(t *testing.T) {
	p := newConfirmedPair(t, 9750)
	primID := p.prim.id
	var once sync.Once
	sim.SetPointHook(func(point string) {
		if point != "replica.transfer.before_propose" {
			return
		}
		once.Do(func() {
			p.registerBoot(t, p.fol.id, "b2-new")
		})
	})
	t.Cleanup(func() {
		sim.SetPointHook(nil)
	})

	err := p.transfer(t)
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	require.Equal(t, primID, p.row(t).Primary)
}

// a replica whose WAL has no record of the last confirmed term must refuse
// to become primary.  as primary it starts a log that the other replicas
// take, and the committed records are lost.
func TestPromotionRefusedBelowMinCommittedTerm(t *testing.T) {
	p := newConfirmedPair(t, 9760)
	row := p.row(t)
	p.restartFollowerOnEmptyDisk(t, 9770, "b-empty")
	tbl, err := p.coord.Propose(p.ctx, cluster.Command{
		Type:            cluster.CmdTransferPrimary,
		ShardID:         1,
		ExpectedEpoch:   p.row(t).Epoch,
		ExpectedTerm:    row.Term,
		ProposerNodeID:  p.prim.id,
		ProposerBootID:  row.PrimaryBootID,
		FromNode:        p.prim.id,
		ToNode:          p.fol.id,
		CandidateBootID: "b-empty",
	})
	require.NoError(t, err)

	err = p.fol.replica.ApplyTable(p.ctx, tbl)
	require.ErrorIs(t, err, cluster.ErrNeedCatchup)
	require.Zero(t, p.fol.eng.DurableLSN(), "a refused promotion must not append a term barrier")
	require.NotEqual(t, cluster.ModePrimary, p.fol.replica.Mode())
}

// emptyRestartCluster starts three nodes with one run shard and writes runs
// that every replica commits.  it returns the cluster, the run IDs and the
// shard ID.
func emptyRestartCluster(t *testing.T, observe func(nodeID string, msgID uint8, payload []byte, respID uint8, resp []byte, err error)) (*gateCluster, []statev2.ID, uint32) {
	t.Helper()
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{
				ID: "n1",
				AZ: "az-a",
			},
			{
				ID: "n2",
				AZ: "az-b",
			},
			{
				ID: "n3",
				AZ: "az-c",
			},
		},
		rf:           3,
		numRunShards: 1,
		rpcObserver:  observe,
	})
	ctx := context.Background()
	sid := gc.coord.Table().RunShardIDs[0]
	var ids []statev2.ID
	for i := range 8 {
		id := gateRunID(uint64(gc.clk.NowMS()), uint64(100+i))
		_, err := extCreate(ctx, gc.client, gateCreateState(id, "", 0))
		require.NoError(t, err)
		_, err = extSvc(gc.client).SaveStep(ctx, id, "s", []byte(`"v"`))
		require.NoError(t, err)
		ids = append(ids, id)
	}
	row, _ := gc.coord.Table().Shard(sid)
	target := gc.nodes[row.Primary].Engine(sid).CommittedLSN()
	waitUntilSim(t, gc.clk, 4*gc.coord.Table().LeaseTTL(), "every replica commits the runs", func() bool {
		gc.advanceClock(5 * time.Millisecond)
		for _, id := range row.InSync {
			if eng := gc.nodes[id].Engine(sid); eng == nil || eng.CommittedLSN() < target {
				return false
			}
		}
		return true
	}, gc.shardDiag)
	return gc, ids, sid
}

// gateTransfer runs a planned transfer of shard sid to toNode and moves the
// sim clock until it returns.
func gateTransfer(t *testing.T, gc *gateCluster, sid uint32, toNode string) error {
	t.Helper()
	row, _ := gc.coord.Table().Shard(sid)
	done := make(chan error, 1)
	go func() {
		done <- gc.sendTransferPrimary(context.Background(), row.Primary, sid, toNode, row.Term)
	}()
	ttl := gc.coord.Table().LeaseTTL()
	var err error
	waitUntilSim(t, gc.clk, 4*ttl, "the transfer returns", func() bool {
		select {
		case err = <-done:
			return true
		default:
		}
		gc.advanceClock(ttl / 100)
		return false
	}, gc.shardDiag)
	return err
}

// a follower restarts on an empty disk and keeps its place in InSync.  a
// transfer to it may finish only after it caught up from the primary, and no
// committed run is lost.  without the checks the transfer passes on the acks
// of the old process, and the empty replica becomes primary.
func TestEmptyDiskReplicaNeverBecomesPrimary(t *testing.T) {
	gc, ids, sid := emptyRestartCluster(t, nil)
	row, _ := gc.coord.Table().Shard(sid)
	committed := gc.nodes[row.Primary].Engine(sid).CommittedLSN()
	victim := ""
	for _, id := range row.InSync {
		if id != row.Primary {
			victim = id
			break
		}
	}
	require.NotEmpty(t, victim, "the shard has no follower in InSync\n%s", gc.shardDiag())
	gc.crashNode(victim, sim.PowerLossDropAll)
	gc.disks[victim] = gc.newNodeDisk(77_777)
	gc.restartNode(victim, victim+"-boot-2")

	if err := gateTransfer(t, gc, sid, victim); err == nil {
		require.GreaterOrEqual(t, gc.nodes[victim].Engine(sid).DurableLSN(), committed,
			"the transfer made a replica primary before it had the committed records\n%s", gc.shardDiag())
	}

	ctx := context.Background()
	ttl := gc.coord.Table().LeaseTTL()
	waitUntilSim(t, gc.clk, 10*ttl, "the shard primary opens", func() bool {
		gc.advanceClock(ttl / 100)
		gc.sendAllReports(ctx)
		cur, _ := gc.coord.Table().Shard(sid)
		pn := gc.nodes[cur.Primary]
		return pn != nil && pn.Replica(sid) != nil && pn.Replica(sid).IsOpen()
	}, gc.shardDiag)
	_, err := gc.client.RefreshTable(ctx)
	require.NoError(t, err)
	for _, id := range ids {
		exists, err := gc.client.RecordExists(ctx, id.RunID)
		require.NoError(t, err)
		require.True(t, exists, "run %s is lost\n%s", id.RunID, gc.shardDiag())
	}
}

// a follower restarts on the same disk.  it keeps its WAL, so it needs no
// full catchup and it does not latch NeedsCatchup.  the primary counts the
// acks of its new process, so a transfer to it succeeds and no run is lost.
func TestSameDiskRestartKeepsDataAndTakesTransfer(t *testing.T) {
	var victim atomic.Value
	victim.Store("")
	var fullCatchups atomic.Int64
	observe := func(_ string, msgID uint8, payload []byte, respID uint8, resp []byte, err error) {
		if msgID != cluster.MsgCatchupStartReq || err != nil || respID != cluster.MsgCatchupStartResp {
			return
		}
		req, decErr := cluster.DecodeCatchupStartReq(payload)
		if decErr != nil || req.FollowerID != victim.Load().(string) {
			return
		}
		if out, decErr := cluster.DecodeCatchupStartResp(resp); decErr == nil && out.OK && !out.DeltaMode {
			fullCatchups.Add(1)
		}
	}
	gc, ids, sid := emptyRestartCluster(t, observe)
	row, _ := gc.coord.Table().Shard(sid)
	for _, id := range row.InSync {
		if id != row.Primary {
			victim.Store(id)
			break
		}
	}
	v := victim.Load().(string)
	durable := gc.nodes[v].Engine(sid).DurableLSN()
	gc.crashNode(v, sim.PowerLossDropAll)
	n := gc.restartNode(v, v+"-boot-2")
	require.False(t, n.Replica(sid).NeedsCatchup(), "a restart on the same disk must not latch NeedsCatchup")
	require.GreaterOrEqual(t, n.Engine(sid).DurableLSN(), durable)

	ttl := gc.coord.Table().LeaseTTL()
	waitUntilSim(t, gc.clk, 10*ttl, "the restarted follower is in InSync and acks from its new process", func() bool {
		gc.advanceClock(ttl / 100)
		cur, _ := gc.coord.Table().Shard(sid)
		pn := gc.nodes[cur.Primary]
		if pn == nil || pn.Replica(sid) == nil || pn.Replica(sid).Replicator() == nil {
			return false
		}
		return slices.Contains(cur.InSync, v) && !gc.nodes[v].Replica(sid).NeedsCatchup() &&
			pn.Replica(sid).Replicator().PeerAckedLSN(v) >= durable
	}, gc.shardDiag)

	require.NoError(t, gateTransfer(t, gc, sid, v), "a transfer to a follower that restarted on its own disk must succeed\n%s", gc.shardDiag())
	cur, _ := gc.coord.Table().Shard(sid)
	require.Equal(t, v, cur.Primary)
	require.Zero(t, fullCatchups.Load(), "a restart on the same disk must not need a full catchup")

	ctx := context.Background()
	waitUntilSim(t, gc.clk, 10*ttl, "the new primary opens", func() bool {
		gc.advanceClock(ttl / 100)
		gc.sendAllReports(ctx)
		r := gc.nodes[v].Replica(sid)
		return r != nil && r.IsOpen()
	}, gc.shardDiag)
	_, err := gc.client.RefreshTable(ctx)
	require.NoError(t, err)
	for _, id := range ids {
		exists, err := gc.client.RecordExists(ctx, id.RunID)
		require.NoError(t, err)
		require.True(t, exists, "run %s is lost", id.RunID)
	}
}

// an operator can force-elect, with AllowDataLoss, a replica whose WAL ends
// below the last confirmed term.  the table drops the confirmed term, so the
// replica opens as primary, takes writes and confirms its own term.  without
// the reset the replica refuses to open and the shard has no primary.  a
// forced election without AllowDataLoss keeps the confirmed term.
func TestForceElectAllowDataLossOpensStaleReplica(t *testing.T) {
	p := newConfirmedPair(t, 9790)
	ttl := p.leaseTTL()
	p.mt.Isolate(p.fol.addr)

	row := p.row(t)
	tbl, err := p.coord.Propose(p.ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   row.Epoch,
		ExpectedTerm:    row.Term,
		NodeID:          p.prim.id,
		CandidateBootID: row.PrimaryBootID,
		CandidateTerm:   row.Term,
		NewInSync:       []string{p.prim.id},
		Force:           true,
	})
	require.NoError(t, err)
	forced, _ := tbl.Shard(1)
	require.Equal(t, row.Term+1, forced.Term)
	require.Equal(t, row.MinCommittedTerm, forced.MinCommittedTerm, "a forced election without AllowDataLoss must keep the confirmed term")

	require.NoError(t, p.prim.replica.ApplyTable(p.ctx, tbl))
	waitUntilSim(t, p.clk, 4*ttl, "the primary confirms the forced term", func() bool {
		p.clk.Advance(ttl / 100)
		grantLease(p.prim.replica, p.clk, ttl)
		return p.row(t).MinCommittedTerm == forced.Term && p.prim.replica.IsOpen()
	})
	staleTerm := p.fol.replica.BuildReport().LastTerm
	require.Less(t, staleTerm, forced.Term, "the isolated replica must not have the forced term")

	row = p.row(t)
	tbl, err = p.coord.Propose(p.ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   row.Epoch,
		ExpectedTerm:    row.Term,
		NodeID:          p.fol.id,
		CandidateBootID: p.coord.Table().Nodes[p.fol.id].BootID,
		CandidateTerm:   staleTerm,
		NewInSync:       []string{p.fol.id},
		Force:           true,
		AllowDataLoss:   true,
	})
	require.NoError(t, err)
	lossy, _ := tbl.Shard(1)
	require.Zero(t, lossy.MinCommittedTerm)

	require.NoError(t, p.prim.replica.ApplyTable(p.ctx, tbl))
	require.NoError(t, p.fol.replica.ApplyTable(p.ctx, tbl), "the stale replica must accept the forced election")
	waitUntilSim(t, p.clk, 4*ttl, "the stale replica opens as primary and confirms its term", func() bool {
		p.clk.Advance(ttl / 100)
		grantLease(p.fol.replica, p.clk, ttl)
		return p.fol.replica.Mode() == cluster.ModePrimary && p.fol.replica.IsOpen() && p.row(t).MinCommittedTerm == lossy.Term
	})
	_, err = extCreate(p.ctx, p.fol.eng, makeClusterCreateState(makeClusterRunID(9791), ""))
	require.NoError(t, err, "the new primary must take a write")
}

// Decision 1 regression: after Force && AllowDataLoss, PreBarrierInSync must
// contain only the force-elected candidate (never the old ISR). If that new
// primary dies before confirming its barrier and an old member restarts on an
// empty disk, failover must not be able to pick that old empty member even
// though MinCommittedTerm was reset to 0.
func TestForceElectAllowDataLossScopesPreBarrierInSync(t *testing.T) {
	p := newConfirmedPair(t, 9800)
	row := p.row(t)
	oldPrimID := p.prim.id
	candID := p.fol.id

	tbl, err := p.coord.Propose(p.ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   row.Epoch,
		ExpectedTerm:    row.Term,
		NodeID:          candID,
		CandidateBootID: p.coord.Table().Nodes[candID].BootID,
		NewInSync:       []string{candID},
		Force:           true,
		AllowDataLoss:   true,
	})
	require.NoError(t, err)
	lossy, _ := tbl.Shard(1)
	require.Zero(t, lossy.MinCommittedTerm)
	require.Equal(t, []string{candID}, lossy.InSync)
	require.Equal(t, []string{candID}, lossy.PreBarrierInSync, "Force+AllowDataLoss must scope PreBarrierInSync to candidate only")

	// Simulate candID dying before barrier confirm while oldPrimID restarts on
	// an empty disk and reports live with LastTerm=0, DurableLSN=0.
	p.registerBoot(t, oldPrimID, "b-old-empty")
	ctrl := cluster.NewController(p.coord, cluster.ControllerConfig{Clock: p.clk})
	p.clk.Advance(5 * time.Second)
	_, err = p.coord.Report(p.ctx, cluster.NodeReport{
		NodeID: oldPrimID,
		BootID: "b-old-empty",
		Shards: map[uint32]cluster.ShardReport{
			1: {
				ShardID:    1,
				Epoch:      lossy.Epoch,
				Term:       lossy.Term,
				LastTerm:   0,
				DurableLSN: 0,
				Role:       "follower",
			},
		},
	})
	require.NoError(t, err)

	curTbl := p.coord.Table()
	curShard, _ := curTbl.Shard(1)
	_, found := ctrl.SelectElectCandidate(curTbl, curShard, p.coord.LatestReports(), p.clk.MonoNow())
	require.False(t, found, "old empty member must not be selectable via PreBarrierInSync after Force+AllowDataLoss")

	require.NoError(t, ctrl.Step(p.ctx))
	after, _ := p.coord.Table().Shard(1)
	require.Equal(t, candID, after.Primary, "failover must not elect old empty member")

	// Table.Apply must also reject non-force AuthoritativeRestart for oldPrimID.
	_, err = p.coord.Propose(p.ctx, cluster.Command{
		Type:                 cluster.CmdElectPrimary,
		ShardID:              1,
		ExpectedEpoch:        after.Epoch,
		ExpectedTerm:         after.Term,
		NodeID:               oldPrimID,
		CandidateBootID:      "b-old-empty",
		CandidateTerm:        0,
		NewInSync:            []string{oldPrimID},
		AuthoritativeRestart: true,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
}

// Decision 6 regression: ForceElectAllowDataLoss on an already-booted
// empty-disk replica must clear its empty-disk latch and promote to primary
// without requiring a node restart.
func TestForceElectAllowDataLossOpensAlreadyBootedEmptyDiskReplica(t *testing.T) {
	p := newConfirmedPair(t, 9810)
	ttl := p.leaseTTL()

	// Reboot follower on an empty disk and apply the confirmed table so it
	// boots as a follower and latches NeedsCatchup + applyDiverged.
	p.restartFollowerOnEmptyDisk(t, 9820, "b-empty-booted")
	require.NoError(t, p.fol.replica.ApplyTable(p.ctx, p.coord.Table()))
	require.True(t, p.fol.replica.NeedsCatchup(), "empty-disk follower must latch NeedsCatchup on boot")
	require.True(t, p.fol.replica.Follower().HasFatalDivergence(), "empty-disk boot sets NeedsCatchup via SetNeedsCatchup(true)")

	// Isolate old primary and ForceElectAllowDataLoss the already-booted empty follower.
	p.mt.Isolate(p.prim.addr)
	row := p.row(t)
	tbl, err := p.coord.Propose(p.ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   row.Epoch,
		ExpectedTerm:    row.Term,
		NodeID:          p.fol.id,
		CandidateBootID: "b-empty-booted",
		NewInSync:       []string{p.fol.id},
		Force:           true,
		AllowDataLoss:   true,
	})
	require.NoError(t, err)
	lossy, _ := tbl.Shard(1)
	require.Zero(t, lossy.MinCommittedTerm)

	// Apply directly to the already-booted empty-disk replica without restarting it.
	require.NoError(t, p.fol.replica.ApplyTable(p.ctx, tbl), "already-booted empty-disk replica must accept ForceElectAllowDataLoss")
	waitUntilSim(t, p.clk, 4*ttl, "empty-disk replica promotes, confirms barrier, and opens", func() bool {
		p.clk.Advance(ttl / 100)
		grantLease(p.fol.replica, p.clk, ttl)
		return p.fol.replica.Mode() == cluster.ModePrimary &&
			p.fol.replica.IsOpen() &&
			!p.fol.replica.NeedsCatchup() &&
			p.row(t).MinCommittedTerm == lossy.Term
	})
	_, err = extCreate(p.ctx, p.fol.eng, makeClusterCreateState(makeClusterRunID(9821), ""))
	require.NoError(t, err, "force-elected empty-disk primary must accept writes")
}

// Item 6 regression: executeTruncationLocked must refuse to truncate past local
// CommittedLSN for both TruncateToLSN == 0 and TruncateToLSN > 0 paths.
func TestFollowerRefusesTruncatePastLocalCommittedLSN(t *testing.T) {
	p := newConfirmedPair(t, 9830)
	committed := p.fol.eng.CommittedLSN()
	require.GreaterOrEqual(t, committed, uint64(2), "confirmed pair must have committed LSN >= 2 on follower")

	// Append one uncommitted record (LSN = committed+1) so TruncateToLSN < durableLSN
	// triggers executeTruncationLocked with anchorLSN < committed.
	row := p.row(t)
	var anchorHash uint64
	require.NoError(t, p.fol.walCoord.WAL().ReplayShardRange(1, 1, 1, func(r wal.Record) error {
		if r.LSN == 1 {
			anchorHash = r.PrefixHash
		}
		return nil
	}))
	require.NotZero(t, anchorHash, "expected non-zero prefix hash at LSN 1")
	ack := p.fol.replica.Follower().HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              row.Epoch,
		Term:               row.Term + 1,
		TruncateToLSN:      1,
		TruncateToTerm:     row.Term,
		TruncateToHash:     anchorHash,
		LeaderCommittedLSN: 1,
		Records: []wal.Record{{
			Type:       wal.RecSaveStep,
			ShardID:    1,
			Term:       row.Term + 1,
			LSN:        2,
			PrefixHash: wal.NextPrefixHash(anchorHash, row.Term+1, 2, wal.RecSaveStep, nil),
		}},
	})
	require.False(t, ack.OK)
	require.True(t, ack.NeedCatchup, "truncation below local CommittedLSN must be refused with NeedCatchup")
	require.GreaterOrEqual(t, p.fol.eng.DurableLSN(), committed, "refused truncation must not drop committed WAL records")
}

// Item 5 regression: uniform Layer 2a target checks reject stale-boot,
// stale-term, and lagging targets across PlanMoveShard and admin TransferPrimary.
func TestTransferTargetReportIneligibleUniformChecks(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_950_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)
	tbl, err = coord.Propose(ctx, cluster.Command{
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
	sr, _ = tbl.Shard(sid)

	var third string
	for _, id := range []string{"n1", "n2", "n3"} {
		if !slices.Contains(sr.Replicas, id) {
			third = id
			break
		}
	}
	require.NotEmpty(t, third)
	tbl, err = coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       sid,
		ExpectedEpoch: sr.Epoch,
		NodeID:        third,
	})
	require.NoError(t, err)
	for _, ct := range []cluster.CommandType{cluster.CmdBeginExpand, cluster.CmdExpandInSync} {
		sr, _ = tbl.Shard(sid)
		tbl, err = coord.Propose(ctx, cluster.Command{
			Type:            ct,
			ShardID:         sid,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    sr.Term,
			ProposerNodeID:  sr.Primary,
			ProposerBootID:  sr.PrimaryBootID,
			CandidateBootID: tbl.Nodes[third].BootID,
			NodeID:          third,
		})
		require.NoError(t, err)
	}
	sr, _ = tbl.Shard(sid)
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{Clock: clk})

	mt := cluster.NewMemTransport(clk)
	var transferReqs atomic.Int32
	mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgTransferPrimaryReq {
			transferReqs.Add(1)
		}
		return nil
	})
	disk := newGateNodeDisk(9840)
	adminNode, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "admin",
		Addr:           "admin:9000",
		AZ:             "az-a",
		BootID:         "admin-b1",
		WALFS:          disk.walFS,
		ShardFSFactory: disk.shardFactory(),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("admin:9000"),
		KeyTTL:         24 * time.Hour,
		ClaimTTL:       24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = adminNode.Close() }()

	// Primary reports committed LSN 20 at current term.
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: sr.Primary,
		BootID: tbl.Nodes[sr.Primary].BootID,
		Shards: map[uint32]cluster.ShardReport{
			sid: {
				ShardID:      sid,
				Epoch:        sr.Epoch,
				Term:         sr.Term,
				LastTerm:     sr.Term,
				DurableLSN:   20,
				CommittedLSN: 20,
				Role:         "primary",
				Open:         true,
			},
		},
	})
	require.NoError(t, err)

	checkRejected := func(desc string, rep cluster.NodeReport) {
		t.Helper()
		clk.Advance(10 * time.Millisecond)
		_, rErr := coord.Report(ctx, rep)
		require.NoError(t, rErr)
		_, ok := ctrl.PlanMoveShard(coord.Table(), sid, sr.Primary, third)
		require.False(t, ok, "PlanMoveShard must reject %s", desc)

		respID, respBytes, callErr := adminNode.HandleRPC(ctx, cluster.MsgAdminTransferPrimary, cluster.EncodeAdminTransferPrimaryReq(cluster.AdminTransferPrimaryReq{
			ShardID:  sid,
			ToNodeID: third,
		}))
		require.NoError(t, callErr)
		require.Equal(t, cluster.MsgAdminTransferPrimary, respID)
		require.ErrorIs(t, cluster.DecodeErrorResp(respBytes), cluster.ErrInvalidCommand, "admin TransferPrimary must reject %s", desc)
		require.Zero(t, transferReqs.Load(), "no transfer RPC may be sent to primary for %s", desc)
	}

	// 1. Stale LastTerm (< MinCommittedTerm) at current epoch.
	checkRejected("stale LastTerm", cluster.NodeReport{
		NodeID: third,
		BootID: tbl.Nodes[third].BootID,
		Shards: map[uint32]cluster.ShardReport{
			sid: {ShardID: sid, Epoch: sr.Epoch, Term: sr.Term, LastTerm: 0, DurableLSN: 20, Role: "follower"},
		},
	})

	// 2. Lagging DurableLSN (< primary CommittedLSN) at current epoch.
	checkRejected("lagging DurableLSN", cluster.NodeReport{
		NodeID: third,
		BootID: tbl.Nodes[third].BootID,
		Shards: map[uint32]cluster.ShardReport{
			sid: {ShardID: sid, Epoch: sr.Epoch, Term: sr.Term, LastTerm: sr.Term, DurableLSN: 5, Role: "follower"},
		},
	})

	// 3. Stale BootID report after node re-registers new boot.
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: third,
		BootID: tbl.Nodes[third].BootID,
		Shards: map[uint32]cluster.ShardReport{
			sid: {ShardID: sid, Epoch: sr.Epoch, Term: sr.Term, LastTerm: sr.Term, DurableLSN: 20, Role: "follower"},
		},
	})
	require.NoError(t, err)
	cmd, ok := ctrl.PlanMoveShard(coord.Table(), sid, sr.Primary, third)
	require.True(t, ok, "healthy target must be accepted by PlanMoveShard")
	require.Equal(t, cluster.CmdTransferPrimary, cmd.Type)

	// Re-register third with a new boot while LatestReports still holds the old BootID.
	newNode := coord.Table().Nodes[third]
	newNode.BootID = third + "-boot-2"
	_, err = coord.Propose(ctx, cluster.Command{Type: cluster.CmdRegisterNode, Node: newNode})
	require.NoError(t, err)
	_, ok = ctrl.PlanMoveShard(coord.Table(), sid, sr.Primary, third)
	require.False(t, ok, "PlanMoveShard must reject target with stale BootID report")
	respID, respBytes, callErr := adminNode.HandleRPC(ctx, cluster.MsgAdminTransferPrimary, cluster.EncodeAdminTransferPrimaryReq(cluster.AdminTransferPrimaryReq{
		ShardID:  sid,
		ToNodeID: third,
	}))
	require.NoError(t, callErr)
	require.Equal(t, cluster.MsgAdminTransferPrimary, respID)
	require.ErrorIs(t, cluster.DecodeErrorResp(respBytes), cluster.ErrInvalidCommand)
	require.Zero(t, transferReqs.Load())
}

// Force+AllowDataLoss resets MinCommittedTerm to 0, so it must not admit extra
// unverified replicas into NewInSync: only nil/empty or [candidate] is valid.
func TestForceElectAllowDataLossRejectsMultiMemberNewInSync(t *testing.T) {
	tbl := cluster.NewTable()
	tbl, err := tbl.Apply(cluster.Command{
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
	sr, ok := tbl.Shard(sid)
	require.True(t, ok)

	tbl, err = tbl.Apply(cluster.Command{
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
	sr, _ = tbl.Shard(sid)

	cand := sr.Primary
	extra := "n2"
	if cand == "n2" {
		extra = "n1"
	}

	// Reject multi-member NewInSync = [P, E] and non-candidate single-member [E].
	for _, invalid := range [][]string{{cand, extra}, {extra}, {cand, cand}} {
		_, err = tbl.Apply(cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         sid,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    sr.Term,
			NodeID:          cand,
			CandidateBootID: tbl.Nodes[cand].BootID,
			NewInSync:       invalid,
			Force:           true,
			AllowDataLoss:   true,
		})
		require.ErrorIs(t, err, cluster.ErrInvalidCommand, "AllowDataLoss must reject NewInSync=%v", invalid)
	}

	// Accept NewInSync = nil and NewInSync = [P].
	for _, valid := range [][]string{nil, {cand}} {
		nextTbl, err := tbl.Apply(cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         sid,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    sr.Term,
			NodeID:          cand,
			CandidateBootID: tbl.Nodes[cand].BootID,
			NewInSync:       valid,
			Force:           true,
			AllowDataLoss:   true,
		})
		require.NoError(t, err, "AllowDataLoss must accept NewInSync=%v", valid)
		nextS, _ := nextTbl.Shard(sid)
		require.Equal(t, cand, nextS.Primary)
		require.Equal(t, []string{cand}, nextS.InSync)
		require.Equal(t, []string{cand}, nextS.PreBarrierInSync)
		require.Zero(t, nextS.MinCommittedTerm)
	}
}
