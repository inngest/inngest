package cluster_test

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

// waitSimOrWall polls cond until it returns true.  cond advances clk when the
// wait depends on sim time.  the wait fails after simBudget of sim time, or
// after 30 s of wall time when cond does not advance clk.
func waitSimOrWall(t *testing.T, clk *sim.SimClock, simBudget time.Duration, desc string, cond func() bool) {
	t.Helper()
	start := clk.MonoNow()
	wallLimit := time.Now().Add(30 * time.Second)
	for !cond() {
		if clk.MonoNow()-start >= simBudget {
			t.Fatalf("waited %s of sim time for %s", clk.MonoNow()-start, desc)
		}
		if time.Now().After(wallLimit) {
			t.Fatalf("waited 30s of wall time for %s", desc)
		}
		time.Sleep(time.Millisecond)
	}
}

// primaryRunRecords returns the WAL records of a primary that creates run id
// and then saves two steps.  the records are LSN 1, 2 and 3 at term 1.
func primaryRunRecords(t *testing.T, clk *sim.SimClock, id statev2.ID) []wal.Record {
	t.Helper()
	ctx := context.Background()
	var recs []wal.Record
	prim, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(8100)), wal.WithPerShardLSN(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			recs = append(recs, rec)
			return nil
		}),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = prim.Close() }()
	prim.SetTerm(1)
	_, err = extCreate(ctx, prim, makeClusterCreateState(id, "gap-restart"))
	require.NoError(t, err)
	prim.SetCommittedLSN(1)
	_, err = extSvc(prim).SaveStep(ctx, id, "s1", []byte(`"v1"`))
	require.NoError(t, err)
	prim.SetCommittedLSN(2)
	_, err = extSvc(prim).SaveStep(ctx, id, "s2", []byte(`"v2"`))
	require.NoError(t, err)
	prim.SetCommittedLSN(3)
	require.Len(t, recs, 3)
	return recs
}

// openFollowerEngine opens a run shard engine with the options that
// Node.mountShard uses.
func openFollowerEngine(t *testing.T, clk *sim.SimClock, walFS, coldFS *sim.SimFS) *engine.Engine {
	t.Helper()
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	return eng
}

// a follower restarts with records in its WAL that its leader did not commit.
// the engine must start at the persisted commit point, not at the durable
// LSN.  if it started at the durable LSN, the WAL would refuse the truncate
// that removes the uncommitted records, and the follower would need a full
// catchup.
func TestRestartedFollowerKeepsUncommittedSuffixUncommitted(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_000_000, 0))
	recs := primaryRunRecords(t, clk, makeClusterRunID(8101))

	walFS := sim.NewSimFS(sim.NewRand(8102))
	coldFS := sim.NewSimFS(sim.NewRand(8103))
	fol := openFollowerEngine(t, clk, walFS, coldFS)
	require.NoError(t, fol.ApplyReplicatedWithCommit(recs, 1))
	require.Equal(t, uint64(3), fol.DurableLSN())
	require.Equal(t, uint64(1), fol.CommittedLSN())
	require.NoError(t, fol.Close())

	fol2 := openFollowerEngine(t, clk, walFS, coldFS)
	defer func() { _ = fol2.Close() }()
	require.Equal(t, uint64(3), fol2.DurableLSN())
	require.LessOrEqual(t, fol2.CommittedLSN(), uint64(1), "a restart must not commit the uncommitted WAL suffix")
	require.True(t, fol2.IsFenced())

	require.NoError(t, fol2.TruncateWAL(recs[0].Term, recs[0].LSN, recs[0].PrefixHash))
	require.NoError(t, fol2.RebuildFromWAL(recs[0].LSN))
	require.False(t, fol2.NeedsCatchup())
	require.Equal(t, recs[0].LSN, fol2.DurableLSN())
}

// a node restarts while the table still lists it as the primary with its old
// boot.  the replica stays closed until a new term, so its engine and its
// idempotency store must stay fenced and refuse a direct write.
func TestRestartedPrimaryStoresStayFencedUntilNewTerm(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		baseMS: 1_767_100_000_000,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:            3,
		numRunShards:  1,
		numIdemShards: 1,
	})
	gc.waitAllShardsOpen(30 * time.Second)

	tbl := gc.coord.Table()
	runSID := tbl.RunShardIDs[0]
	idemSID := tbl.IdemShardIDs[0]
	runSR, ok := tbl.Shard(runSID)
	require.True(t, ok)
	idemSR, ok := tbl.Shard(idemSID)
	require.True(t, ok)

	restarted := map[string]bool{
		runSR.Primary:  true,
		idemSR.Primary: true,
	}
	for nid := range restarted {
		gc.crashNode(nid, sim.PowerLossDropAll)
		gc.restartNode(nid, nid+"-gap-boot-2")
	}

	runNode := gc.nodes[runSR.Primary]
	idemNode := gc.nodes[idemSR.Primary]
	waitSimOrWall(t, gc.clk, 10*time.Second, "the restarted primaries mount their shards and apply the table", func() bool {
		gc.advanceClock(20 * time.Millisecond)
		runRep := runNode.Replica(runSID)
		idemRep := idemNode.Replica(idemSID)
		return runRep != nil && runNode.Engine(runSID) != nil && runRep.BuildReport().Epoch >= runSR.Epoch &&
			idemRep != nil && idemNode.IdemStore(idemSID) != nil && idemRep.BuildReport().Epoch >= idemSR.Epoch
	})
	cur := gc.coord.Table()
	curRun, _ := cur.Shard(runSID)
	curIdem, _ := cur.Shard(idemSID)
	require.Equal(t, runSR.Term, curRun.Term, "no election may run in this test")
	require.Equal(t, idemSR.Term, curIdem.Term, "no election may run in this test")

	eng := runNode.Engine(runSID)
	require.False(t, runNode.Replica(runSID).IsOpen())
	require.True(t, eng.IsFenced(), "the engine of a restarted primary must start fenced")
	durable := eng.DurableLSN()
	_, err := extCreate(ctx, eng, gateCreateState(gateRunID(uint64(gc.clk.NowMS()), 8201), "gap-fenced-run", 32))
	require.ErrorIs(t, err, engine.ErrFenced)
	require.Equal(t, durable, eng.DurableLSN(), "a refused write must not reach the WAL")

	idem := idemNode.IdemStore(idemSID)
	require.False(t, idemNode.Replica(idemSID).IsOpen())
	require.True(t, idem.IsFenced(), "the idempotency store of a restarted primary must start fenced")
	_, _, err = idem.Claim(ctx, "gap-acct", "gap-key", makeClusterRunID(8202).RunID, time.Hour)
	require.ErrorIs(t, err, engine.ErrFenced)
}

// a primary that prepares a planned transfer is closed.  a report ack for the
// current term that arrives while FlushPeers waits must not open it again.
func TestReportAckDoesNotOpenPrimaryDuringTransferPrepare(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_200_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	nA := newTestReplicaNode(t, "node-a", 8301, clk, coord, mt, testNodeOpts{
		shardID: 1,
		bootID:  "boot-a",
	})
	defer nA.close()
	nB := newTestReplicaNode(t, "node-b", 8302, clk, coord, mt, testNodeOpts{
		shardID: 1,
		bootID:  "boot-b",
	})
	defer nB.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-a", Addr: nA.addr, AZ: "az-a", BootID: "boot-a"},
			{ID: "node-b", Addr: nB.addr, AZ: "az-b", BootID: "boot-b"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr, _ := tbl.Shard(1)
	prim, fol := nA, nB
	if sr.Primary == nB.id {
		prim, fol = nB, nA
	}
	require.NoError(t, fol.replica.ApplyTable(ctx, tbl))
	require.NoError(t, prim.replica.ApplyTable(ctx, tbl))
	grantLease(prim.replica, clk, 30*time.Second)
	waitSimOrWall(t, clk, 10*time.Second, "the primary opens", func() bool {
		clk.Advance(5 * time.Millisecond)
		grantLease(prim.replica, clk, 30*time.Second)
		return prim.replica.Mode() == cluster.ModePrimary && prim.replica.IsOpen()
	})

	// a write that the follower cannot ack keeps FlushPeers waiting.
	mt.Partition(prim.addr, fol.addr)
	writeCtx, cancelWrite := context.WithCancel(ctx)
	defer cancelWrite()
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		_, _ = extCreate(writeCtx, prim.eng, makeClusterCreateState(makeClusterRunID(8303), "gap-prepare-write"))
	}()
	waitSimOrWall(t, clk, 5*time.Second, "the write is durable on the primary", func() bool {
		clk.Advance(time.Millisecond)
		return prim.eng.DurableLSN() > fol.eng.DurableLSN()
	})

	transferCtx, cancelTransfer := context.WithCancel(ctx)
	defer cancelTransfer()
	transferDone := make(chan struct{})
	go func() {
		defer close(transferDone)
		_ = prim.replica.ExecuteTransferPrimary(transferCtx, fol.id, sr.Term)
	}()
	waitSimOrWall(t, clk, time.Second, "the primary prepares the transfer", func() bool {
		return prim.replica.HasPlannedTransfer(sr.Term)
	})
	require.Equal(t, cluster.ModePrimary, prim.replica.Mode())
	require.False(t, prim.replica.IsOpen())

	prim.replica.OnReportAckTagged(sr.Term, sr.Epoch, clk.MonoNow(), 30*time.Second, clk.NowMS())
	require.True(t, prim.replica.HasPlannedTransfer(sr.Term), "the transfer must still be in its prepare phase")
	require.False(t, prim.replica.IsOpen(), "a report ack must not open a primary that prepares a transfer")
	require.Error(t, prim.replica.CheckPrimaryWrite())

	cancelTransfer()
	select {
	case <-transferDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled transfer did not return")
	}
	cancelWrite()
	select {
	case <-writeDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled write did not return")
	}
	mt.Heal(prim.addr, fol.addr)
}

// a reclaim that runs while a replay reads the WAL must keep every segment
// that the replay planned.  a catchup that serves the WAL tail reads it this
// way, and a removed segment ends the catchup with an error.
func TestReclaimKeepsSegmentsOfActiveReplay(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(8401)),
		wal.WithClock(clk),
		wal.WithSegmentBytes(512),
		wal.WithLZ4(false),
	)
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	const n = 24
	for i := range n {
		_, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: bytes.Repeat([]byte{byte('a' + i%26)}, 64),
		})
		require.NoError(t, err)
	}
	require.NoError(t, w.SealActiveSegment())
	require.GreaterOrEqual(t, w.Stats().SealedSegments, 3)
	allDone := func(uint32) uint64 {
		return 1 << 40
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseReplay := func() {
		releaseOnce.Do(func() {
			close(release)
		})
	}
	// WAL.Close waits for the replay, so a failed assert must release it.
	defer releaseReplay()
	replayErr := make(chan error, 1)
	var lsns []uint64
	go func() {
		first := true
		replayErr <- w.ReplayShardRange(1, 1, 0, func(rec wal.Record) error {
			if first {
				first = false
				close(entered)
				<-release
			}
			lsns = append(lsns, rec.LSN)
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the replay did not start")
	}

	reclaimed, err := w.Reclaim(allDone, 0)
	require.NoError(t, err)
	require.Zero(t, reclaimed, "a reclaim must stop at the first segment of an active replay")

	releaseReplay()
	require.NoError(t, <-replayErr)
	require.Len(t, lsns, n)
	for i, lsn := range lsns {
		require.Equal(t, uint64(i+1), lsn)
	}

	reclaimed, err = w.Reclaim(allDone, 0)
	require.NoError(t, err)
	require.Positive(t, reclaimed, "the segments go after the replay ends")
}
