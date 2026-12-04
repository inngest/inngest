package cluster_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestConcurrentTransferInitiatorsNeverProduceDualServingPrimaries verifies
// that two concurrent primary-transfer callers on the same shard are strictly
// serialized on the replica's control event loop: the second caller is rejected
// immediately with ErrTransferInProgress, no overlapping promotions occur, and
// the old primary never re-opens on stale/cached leases.
func TestConcurrentTransferInitiatorsNeverProduceDualServingPrimaries(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           "n1:9000",
		AZ:             "az-a",
		BootID:         "n1-boot-1",
		WALFS:          sim.NewSimFS(sim.NewRand(9101)),
		ShardFSFactory: makeSimShardFSFactory(9110),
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
		BootID:         "n2-boot-1",
		WALFS:          sim.NewSimFS(sim.NewRand(9102)),
		ShardFSFactory: makeSimShardFSFactory(9120),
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
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot-1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-boot-1"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)
	primNode, folNode := n1, n2
	if sr.Primary == "n2" {
		primNode, folNode = n2, n1
	}
	require.NoError(t, folNode.ReconcileTable(ctx, tbl))
	require.NoError(t, primNode.ReconcileTable(ctx, tbl))
	waitUntilSim(t, clk, 20*time.Second, "initial primary opens", func() bool {
		clk.Advance(20 * time.Millisecond)
		_, _ = primNode.SendReport(ctx)
		_, _ = folNode.SendReport(ctx)
		return primNode.Replica(sid).IsOpen()
	})

	id1 := makeClusterRunID(9101)
	_, err = extCreate(ctx, primNode.Engine(sid), makeClusterCreateState(id1, "conc-transfer-1"))
	require.NoError(t, err)

	// Hold the first transfer briefly inside FlushPeers by partitioning the
	// follower while staging an unacked write, so the second concurrent
	// transfer initiator deterministically hits ErrTransferInProgress.
	mt.Partition(primNode.Addr(), folNode.Addr())
	id2 := makeClusterRunID(9102)
	writeDone := make(chan error, 1)
	go func() {
		_, wErr := extCreate(ctx, primNode.Engine(sid), makeClusterCreateState(id2, "conc-transfer-2"))
		writeDone <- wErr
	}()
	waitUntil(t, 2*time.Second, "id2 staged ahead of follower ack", func() bool {
		_, _, staged, _ := primNode.Engine(sid).WALState()
		return staged > primNode.Engine(sid).CommittedLSN()
	})

	curSR, _ := coord.Table().Shard(sid)
	errCh1 := make(chan error, 1)
	go func() {
		errCh1 <- primNode.SendTransferPrimary(ctx, primNode.ID(), sid, folNode.ID(), curSR.Term)
	}()

	// Wait until the first transfer has claimed plannedTransfer on the event loop.
	waitUntil(t, 2*time.Second, "first transfer sets plannedTransfer", func() bool {
		return primNode.Replica(sid).HasPlannedTransfer(curSR.Term)
	})

	// Second concurrent transfer caller MUST be rejected immediately with ErrTransferInProgress.
	err2 := primNode.SendTransferPrimary(ctx, primNode.ID(), sid, folNode.ID(), curSR.Term)
	require.ErrorIs(t, err2, cluster.ErrTransferInProgress)

	// Heal partition so the first transfer completes FlushPeers and commits CmdTransferPrimary.
	mt.Heal(primNode.Addr(), folNode.Addr())
	var err1 error
	waitUntilSim(t, clk, 30*time.Second, "first transfer completes after heal", func() bool {
		clk.Advance(15 * time.Millisecond)
		select {
		case err1 = <-errCh1:
			return true
		default:
			return false
		}
	})
	require.NoError(t, err1)
	// the transfer flushes every staged record to the target before it fences
	// the old primary.  the write staged during the partition is on the new
	// primary, and its caller sees success or an unknown outcome, never a
	// definite failure.
	if wErr := <-writeDone; wErr != nil {
		require.ErrorIs(t, wErr, engine.ErrMutationOutcomeUnknown)
	}

	// Reconcile Term 2 onto both nodes and verify zero dual serving primaries.
	tbl2 := coord.Table()
	sr2, _ := tbl2.Shard(sid)
	require.Equal(t, folNode.ID(), sr2.Primary)
	require.Equal(t, curSR.Term+1, sr2.Term)

	require.NoError(t, primNode.ReconcileTable(ctx, tbl2))
	require.NoError(t, folNode.ReconcileTable(ctx, tbl2))
	_, err = primNode.SendReport(ctx)
	require.NoError(t, err)
	_, err = folNode.SendReport(ctx)
	require.NoError(t, err)

	require.False(t, primNode.Replica(sid).IsOpen(), "old primary must never reopen after transfer")
	require.Equal(t, cluster.ModeFollower, primNode.Replica(sid).Mode())
	require.True(t, folNode.Replica(sid).IsOpen(), "new primary must open cleanly after transfer")
	require.Equal(t, cluster.ModePrimary, folNode.Replica(sid).Mode())

	exists, err := folNode.Engine(sid).RecordExists(ctx, id1.RunID)
	require.NoError(t, err)
	require.True(t, exists)
	exists, err = folNode.Engine(sid).RecordExists(ctx, id2.RunID)
	require.NoError(t, err)
	require.True(t, exists, "a write acknowledged before the transfer must exist on the new primary")
}

// TestDeposedPromotingReplicaWithLaggingCommitDoesNotTruncateAckedWrite
// verifies that a follower holding an acknowledged write W durably on disk
// whose local committedLSN still lags W never locally rolls back W when
// deposed mid-promotion, so if re-elected it preserves W intact.
func TestDeposedPromotingReplicaWithLaggingCommitDoesNotTruncateAckedWrite(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_100_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	nA := newTestReplicaNode(t, "node-a", 9201, clk, coord, mt, testNodeOpts{shardID: 1, bootID: "boot-a"})
	defer nA.close()
	nB := newTestReplicaNode(t, "node-b", 9202, clk, coord, mt, testNodeOpts{shardID: 1, bootID: "boot-b"})
	defer nB.close()
	nC := newTestReplicaNode(t, "node-c", 9203, clk, coord, mt, testNodeOpts{shardID: 1, bootID: "boot-c"})
	defer nC.close()

	tbl1, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-a", Addr: nA.addr, AZ: "az-a", BootID: "boot-a"},
			{ID: "node-b", Addr: nB.addr, AZ: "az-b", BootID: "boot-b"},
			{ID: "node-c", Addr: nC.addr, AZ: "az-c", BootID: "boot-c"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr1, _ := tbl1.Shard(1)

	// Reassign references so prim is Term 1 primary and folB is an InSync follower.
	nodesByID := map[string]*testReplicaNode{"node-a": nA, "node-b": nB, "node-c": nC}
	prim := nodesByID[sr1.Primary]
	var fols []*testReplicaNode
	for _, id := range sr1.InSync {
		if id != sr1.Primary {
			fols = append(fols, nodesByID[id])
		}
	}
	folB, folC := fols[0], fols[1]

	require.NoError(t, folB.replica.ApplyTable(ctx, tbl1))
	require.NoError(t, folC.replica.ApplyTable(ctx, tbl1))
	require.NoError(t, prim.replica.ApplyTable(ctx, tbl1))
	grantLease(prim.replica, clk, 30*time.Second)

	// commit write W on the primary.  the transport drops every batch to folB
	// that carries the commit of W, so folB acks W durably but its own
	// committed LSN stays one record below W.
	lsnW := prim.eng.CommittedLSN() + 1
	mt.SetDropHook(func(_, to string, msgID uint8, payload []byte, _ bool) error {
		if to != folB.addr || msgID != cluster.MsgReplBatch {
			return nil
		}
		if b, decErr := cluster.DecodeReplBatch(payload); decErr == nil && b.LeaderCommittedLSN >= lsnW {
			return cluster.ErrPeerUnavailable
		}
		return nil
	})
	idW := makeClusterRunID(9210)
	_, err = extCreate(ctx, prim.eng, makeClusterCreateState(idW, "lagging-commit-acked-W"))
	require.NoError(t, err)
	require.Equal(t, lsnW, prim.eng.CommittedLSN())
	require.Equal(t, lsnW, folB.eng.DurableLSN(), "folB must hold W durably on disk")
	require.Equal(t, lsnW-1, folB.eng.CommittedLSN(), "folB must not know that W committed")

	// Partition prim and folC from folB while folB's local CommittedLSN may lag lsnW.
	mt.Partition(prim.addr, folB.addr)
	mt.Partition(folC.addr, folB.addr)

	// Elect folB at Term 2 (WaitLeaseBeforeOpen=true), so ApplyTable enters
	// ModeInit async promotion (waiting on LeaseTTL + MaxDrift).
	curSR, _ := coord.Table().Shard(1)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   curSR.Epoch,
		ExpectedTerm:    curSR.Term,
		NodeID:          folB.id,
		CandidateBootID: coord.Table().Nodes[folB.id].BootID,
		CandidateTerm:   1,
		NewInSync:       []string{folB.id, folC.id},
	})
	require.NoError(t, err)
	require.NoError(t, folB.replica.ApplyTable(ctx, tbl2))
	require.Equal(t, cluster.ModeInit, folB.replica.Mode())

	// Depose folB mid-promotion by electing folC at Term 3 and delivering tbl3
	// to folB.
	curSR2, _ := coord.Table().Shard(1)
	tbl3, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   curSR2.Epoch,
		ExpectedTerm:    curSR2.Term,
		NodeID:          folC.id,
		CandidateBootID: coord.Table().Nodes[folC.id].BootID,
		CandidateTerm:   1,
		NewInSync:       []string{folC.id, folB.id},
	})
	require.NoError(t, err)
	require.NoError(t, folB.replica.ApplyTable(ctx, tbl3))
	require.Equal(t, cluster.ModeFollower, folB.replica.Mode())

	// Critical invariant: folB MUST NOT have locally truncated W from its WAL!
	require.GreaterOrEqual(t, folB.eng.DurableLSN(), lsnW, "deposition must never locally truncate durable WAL to lagging committedLSN")

	// Now re-elect folB at Term 4 as sole InSync primary, complete its promotion,
	// and verify acked write W is 100% preserved and readable!
	curSR3, _ := coord.Table().Shard(1)
	tbl4, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   curSR3.Epoch,
		ExpectedTerm:    curSR3.Term,
		NodeID:          folB.id,
		CandidateBootID: coord.Table().Nodes[folB.id].BootID,
		CandidateTerm:   folB.eng.Term(),
		NewInSync:       []string{folB.id},
	})
	require.NoError(t, err)
	require.NoError(t, folB.replica.ApplyTable(ctx, tbl4))
	clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 50*time.Millisecond)
	waitUntilSim(t, clk, 30*time.Second, "folB opens at Term 4", func() bool {
		clk.Advance(20 * time.Millisecond)
		grantLease(folB.replica, clk, 30*time.Second)
		return folB.replica.Mode() == cluster.ModePrimary && folB.replica.CurrentTerm() == 4 && folB.replica.IsOpen()
	})

	exists, err := folB.eng.RecordExists(ctx, idW.RunID)
	require.NoError(t, err)
	require.True(t, exists, "acked write W must survive mid-promotion deposition and re-election intact")
}

// TestEventLoopSerializesApplyTableAndTransferWithBuggify hammers a replica
// concurrently with ApplyTable bumps, ExecuteTransferPrimary, OnReportAckTagged,
// and BuildReport under deterministic sim.EnableBuggify interleaving and
// verifies zero races, zero overlapping promotions, zero fenced-yet-open states,
// and structured TraceSink emission.
func TestEventLoopSerializesApplyTableAndTransferWithBuggify(t *testing.T) {
	defer sim.EnableBuggify(20260401)()

	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_200_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	var (
		traceMu sync.Mutex
		traces  []cluster.TraceEvent
	)
	recordTrace := func(ev cluster.TraceEvent) {
		traceMu.Lock()
		traces = append(traces, ev)
		traceMu.Unlock()
	}

	makeNode := func(id, bootID string, seed uint64) *testReplicaNode {
		addr := id + ":9000"
		walFS := sim.NewSimFS(sim.NewRand(seed))
		coldFS := sim.NewSimFS(sim.NewRand(seed + 1))
		auxFS := sim.NewSimFS(sim.NewRand(seed + 2))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		reclaimer := cluster.NewDeferredReclaimer()
		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(2<<20),
			engine.WithMaxRuns(1024),
			engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
			engine.WithAuxSpillStore(auxFS),
			engine.WithSharedWAL(wc),
			engine.WithReclaimHookWithLSN(reclaimer.Hook),
			engine.WithCommitTracking(true),
			engine.WithStartFenced(true),

			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		require.NoError(t, err)
		rep, err := cluster.NewReplica(cluster.ReplicaConfig{
			ShardID:           1,
			Kind:              cluster.ShardKindRun,
			NodeID:            id,
			BootID:            bootID,
			SelfAddr:          addr,
			Clock:             clk,
			WALCoord:          wc,
			Coordinator:       coord,
			Transport:         mt.Client(addr),
			Engine:            eng,
			DeferredReclaimer: reclaimer,
			TraceSink:         recordTrace,
		})
		require.NoError(t, err)
		mt.Register(addr, rep.HandleRPC)
		return &testReplicaNode{
			id:        id,
			addr:      addr,
			walFS:     walFS,
			coldFS:    coldFS,
			auxFS:     auxFS,
			walCoord:  wc,
			eng:       eng,
			reclaimer: reclaimer,
			replica:   rep,
		}
	}

	n1 := makeNode("n1", "b1", 9301)
	defer n1.close()
	n2 := makeNode("n2", "b2", 9311)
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
	sr, _ := tbl.Shard(1)
	prim, fol := n1, n2
	if sr.Primary == "n2" {
		prim, fol = n2, n1
	}
	require.NoError(t, fol.replica.ApplyTable(ctx, tbl))
	require.NoError(t, prim.replica.ApplyTable(ctx, tbl))
	grantLease(prim.replica, clk, 30*time.Second)

	var (
		wg             sync.WaitGroup
		fencedYetOpen  atomic.Bool
		transferWon    atomic.Int32
		transferInProg atomic.Int32
		transferLate   atomic.Int32
		transferOther  atomic.Value
	)

	// Goroutine 1: rapid same-term Table.Version bumps + ApplyTable.
	primRow, ok := tbl.Node(prim.id)
	require.True(t, ok)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 12 {
			tNext, pErr := coord.Propose(ctx, cluster.Command{
				Type: cluster.CmdRegisterNode,
				Node: primRow,
			})
			if pErr == nil && tNext != nil {
				_ = prim.replica.ApplyTable(ctx, tNext)
				_ = fol.replica.ApplyTable(ctx, tNext)
			}
		}
	}()

	// Goroutines 2 & 3: concurrent ExecuteTransferPrimary attempts.
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tErr := prim.replica.ExecuteTransferPrimary(ctx, fol.id, sr.Term)
			switch {
			case tErr == nil:
				transferWon.Add(1)
			case errors.Is(tErr, cluster.ErrTransferInProgress):
				transferInProg.Add(1)
			case errors.Is(tErr, cluster.ErrNotPrimary), errors.Is(tErr, cluster.ErrTermStale):
				// the second caller reached the event loop after the first
				// transfer finished.
				transferLate.Add(1)
			default:
				transferOther.Store(tErr)
			}
		}()
	}

	// Goroutine 4: concurrent tagged lease reports + BuildReport invariant checker.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 40 {
			for _, node := range []*testReplicaNode{n1, n2} {
				rep := node.replica.BuildReport()
				if rep.Open && node.eng.IsFenced() {
					fencedYetOpen.Store(true)
				}
				curTbl := coord.Table()
				if curTbl != nil {
					if row, ok := curTbl.Shard(1); ok && row.Primary == node.id {
						node.replica.OnReportAckTagged(row.Term, row.Epoch, clk.MonoNow(), 30*time.Second, clk.NowMS())
					} else {
						node.replica.OnReportAckTagged(0, 0, clk.MonoNow(), 0, clk.NowMS())
					}
				}
			}
		}
	}()

	wg.Wait()
	require.False(t, fencedYetOpen.Load(), "replica must never be open while backing store is fenced")
	require.Equal(t, int32(1), transferWon.Load(), "exactly one concurrent transfer must succeed")
	require.Nil(t, transferOther.Load(), "the losing transfer caller got an unexpected error")
	require.Equal(t, int32(1), transferInProg.Load()+transferLate.Load(), "the losing transfer caller must be rejected")

	// Settle final table on both replicas and confirm clean primary serving.
	finalTbl := coord.Table()
	require.NoError(t, prim.replica.ApplyTable(ctx, finalTbl))
	require.NoError(t, fol.replica.ApplyTable(ctx, finalTbl))
	grantLease(fol.replica, clk, 30*time.Second)

	require.Equal(t, cluster.ModeFollower, prim.replica.Mode())
	require.False(t, prim.replica.IsOpen())
	require.Equal(t, cluster.ModePrimary, fol.replica.Mode())
	require.False(t, fol.eng.IsFenced())
	require.True(t, fol.replica.IsOpen())

	idCheck := makeClusterRunID(9399)
	_, err = extCreate(ctx, fol.eng, makeClusterCreateState(idCheck, "post-stress"))
	require.NoError(t, err)
	waitUntil(t, 2*time.Second, "old primary replicates post-stress write as follower", func() bool {
		return prim.eng.AppliedLSN() >= fol.eng.CommittedLSN()
	})

	traceMu.Lock()
	actions := make(map[string]int, len(traces))
	for _, ev := range traces {
		actions[ev.Action]++
	}
	traceMu.Unlock()
	require.Greater(t, actions["DeliverTable"], 0)
	// one promotion at term 1 and one at term 2, and exactly one transfer.
	require.Equal(t, 2, actions["PromoteAppendBarrier"])
	require.Equal(t, 2, actions["ConfirmTermBarrier"])
	require.Equal(t, 1, actions["PrepareTransfer"])
	require.Equal(t, 1, actions["CommitTransferPrimary"])
}

// gatingFileStore wraps a sys.FileStore to pause WAL writes when armed so tests
// can deterministically observe a follower inside ModeRecovering during
// truncateAppliedSuffix.
type gatingFileStore struct {
	inner     sys.FileStore
	armed     atomic.Bool
	enteredCh chan struct{}
	releaseCh chan struct{}
	enterOnce sync.Once
}

func (g *gatingFileStore) Open(name string) (sys.File, error) {
	f, err := g.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &gatingFile{File: f, gate: g}, nil
}

func (g *gatingFileStore) Remove(name string) error { return g.inner.Remove(name) }
func (g *gatingFileStore) Rename(oldName, newName string) error {
	return g.inner.Rename(oldName, newName)
}
func (g *gatingFileStore) List() ([]string, error) { return g.inner.List() }
func (g *gatingFileStore) SyncDir() error          { return g.inner.SyncDir() }

type gatingFile struct {
	sys.File
	gate *gatingFileStore
}

func (f *gatingFile) Fdatasync() error {
	if f.gate.armed.Load() {
		f.gate.enterOnce.Do(func() { close(f.gate.enteredCh) })
		<-f.gate.releaseCh
	}
	return f.File.Fdatasync()
}

// TestBuildReportLockFreeDuringFollowerTruncation verifies that BuildReport()
// returns immediately without blocking while an in-band follower suffix
// truncation is actively running inside ModeRecovering, and that the controller
// excludes a recovering replica from primary elections.
func TestBuildReportLockFreeDuringFollowerTruncation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_300_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	// Build primary pNode and follower fNode (fNode backed by gatingFileStore).
	pNode := newTestReplicaNode(t, "node-p", 9401, clk, coord, mt, testNodeOpts{shardID: 1, bootID: "boot-p"})
	defer pNode.close()

	baseWALFS := sim.NewSimFS(sim.NewRand(9402))
	gate := &gatingFileStore{
		inner:     baseWALFS,
		enteredCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	coldFS := sim.NewSimFS(sim.NewRand(9403))
	auxFS := sim.NewSimFS(sim.NewRand(9404))
	wF, err := wal.Open(gate, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wcF := wal.NewNodeWALCoordinator(wF, clk)
	recF := cluster.NewDeferredReclaimer()
	engF, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(2<<20),
		engine.WithMaxRuns(1024),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithAuxSpillStore(auxFS),
		engine.WithSharedWAL(wcF),
		engine.WithReclaimHookWithLSN(recF.Hook),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	repF, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:           1,
		Kind:              cluster.ShardKindRun,
		NodeID:            "node-f",
		BootID:            "boot-f",
		SelfAddr:          "node-f:9000",
		Clock:             clk,
		WALCoord:          wcF,
		Coordinator:       coord,
		Transport:         mt.Client("node-f:9000"),
		Engine:            engF,
		DeferredReclaimer: recF,
	})
	require.NoError(t, err)
	fNode := &testReplicaNode{
		id:        "node-f",
		addr:      "node-f:9000",
		walFS:     baseWALFS,
		coldFS:    coldFS,
		auxFS:     auxFS,
		walCoord:  wcF,
		eng:       engF,
		reclaimer: recF,
		replica:   repF,
	}
	defer func() {
		gate.armed.Store(false)
		select {
		case <-gate.releaseCh:
		default:
			close(gate.releaseCh)
		}
		fNode.close()
	}()
	mt.Register(fNode.addr, fNode.replica.HandleRPC)

	tbl1, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-p", Addr: pNode.addr, AZ: "az-a", BootID: "boot-p"},
			{ID: "node-f", Addr: fNode.addr, AZ: "az-b", BootID: "boot-f"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr1, _ := tbl1.Shard(1)
	if sr1.Primary != "node-f" {
		// Elect node-f first so node-f can stage an already-applied uncommitted write.
		tbl1, err = coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   sr1.Epoch,
			ExpectedTerm:    sr1.Term,
			NodeID:          "node-f",
			CandidateBootID: "boot-f",
			CandidateTerm:   0,
			NewInSync:       []string{"node-f", "node-p"},
		})
		require.NoError(t, err)
		sr1, _ = tbl1.Shard(1)
	}
	require.NoError(t, pNode.replica.ApplyTable(ctx, tbl1))
	require.NoError(t, fNode.replica.ApplyTable(ctx, tbl1))
	if sr1.WaitLeaseBeforeOpen {
		clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 50*time.Millisecond)
	}
	waitUntil(t, 3*time.Second, "node-f opens as primary", func() bool {
		grantLease(fNode.replica, clk, 30*time.Second)
		return fNode.replica.IsOpen()
	})

	// Commit one run across both nodes.
	idComm := makeClusterRunID(9410)
	_, err = extCreate(ctx, fNode.eng, makeClusterCreateState(idComm, "trunc-comm"))
	require.NoError(t, err)
	waitUntil(t, 2*time.Second, "node-p applies committed run", func() bool {
		return pNode.eng.AppliedLSN() >= fNode.eng.CommittedLSN()
	})

	// Partition node-f from node-p and stage an already-applied uncommitted run on node-f.
	mt.Partition(fNode.addr, pNode.addr)
	idUncomm := makeClusterRunID(9411)
	uncommDone := make(chan error, 1)
	go func() {
		_, wErr := extCreate(ctx, fNode.eng, makeClusterCreateState(idUncomm, "trunc-uncomm"))
		uncommDone <- wErr
	}()
	waitUntil(t, 2*time.Second, "node-f stages and applies uncommitted run", func() bool {
		return fNode.eng.AppliedLSN() > fNode.eng.CommittedLSN()
	})

	// Elect node-p at next term and depose node-f directly to ModeFollower
	// (keeping node-f's uncommitted suffix intact so node-p truncates it in-band).
	curSR, _ := coord.Table().Shard(1)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   curSR.Epoch,
		ExpectedTerm:    curSR.Term,
		NodeID:          "node-p",
		CandidateBootID: "boot-p",
		CandidateTerm:   pNode.eng.Term(),
		NewInSync:       []string{"node-p", "node-f"},
	})
	require.NoError(t, err)
	require.NoError(t, fNode.replica.ApplyTable(ctx, tbl2))
	require.Error(t, <-uncommDone)
	require.Equal(t, cluster.ModeFollower, fNode.replica.Mode())

	// Arm WAL gate so node-f pauses inside ModeRecovering during TruncateWAL!
	gate.armed.Store(true)
	mt.Heal(fNode.addr, pNode.addr)

	// Start node-p promoting; it appends RecTermBarrier and replicates to node-f,
	// triggering NeedTruncate -> TruncateToLSN -> ModeRecovering on node-f!
	require.NoError(t, pNode.replica.ApplyTable(ctx, tbl2))

	select {
	case <-gate.enteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for follower truncation to enter ModeRecovering")
	}

	// BuildReport must return without blocking while ModeRecovering runs the
	// truncation, and must report Role "recovering".  the truncation stays
	// parked in the WAL fsync until the gate opens, so a BuildReport that waits
	// on it never returns.
	reportCh := make(chan cluster.ShardReport, 1)
	go func() {
		reportCh <- fNode.replica.BuildReport()
	}()
	var rep cluster.ShardReport
	select {
	case rep = <-reportCh:
	case <-time.After(10 * time.Second):
		t.Fatal("BuildReport blocked while follower suffix truncation was running")
	}
	require.Equal(t, "recovering", rep.Role, fmt.Sprintf("expected recovering role, got %+v", rep))

	// Verify Controller.SelectElectCandidate excludes Role=="recovering" (Pass 1 & Pass 2).
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{Clock: clk})
	nowMono := clk.MonoNow()
	curTbl := coord.Table()
	row, _ := curTbl.Shard(1)
	reports := map[string]cluster.NodeReportState{
		"node-f": {
			Report: cluster.NodeReport{
				NodeID: "node-f",
				BootID: "boot-f",
				Shards: map[uint32]cluster.ShardReport{1: rep},
			},
			ReceivedMono:     nowMono,
			GrantedUntilMono: nowMono + time.Second,
		},
	}
	_, ok := ctrl.SelectElectCandidate(curTbl, row, reports, nowMono)
	require.False(t, ok, "recovering replica must never be selected as election candidate")

	// Release gate and verify truncation completes cleanly and node-f returns to ModeFollower.
	gate.armed.Store(false)
	close(gate.releaseCh)

	clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 50*time.Millisecond)
	waitUntil(t, 5*time.Second, "node-p opens and node-f returns to follower after truncation", func() bool {
		grantLease(pNode.replica, clk, 30*time.Second)
		return pNode.replica.IsOpen() && fNode.replica.Mode() == cluster.ModeFollower
	})

	idAfter := makeClusterRunID(9412)
	_, err = extCreate(ctx, pNode.eng, makeClusterCreateState(idAfter, "after-trunc"))
	require.NoError(t, err)
	waitUntil(t, 2*time.Second, "node-f replicates write after recovery", func() bool {
		return fNode.eng.AppliedLSN() >= pNode.eng.CommittedLSN()
	})
	existsUncomm, err := fNode.eng.RecordExists(ctx, idUncomm.RunID)
	require.NoError(t, err)
	require.False(t, existsUncomm)
	existsAfter, err := fNode.eng.RecordExists(ctx, idAfter.RunID)
	require.NoError(t, err)
	require.True(t, existsAfter)
}
