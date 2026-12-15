package cluster_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// openRestartableFollower opens a follower on walFS.  a second call on the same
// walFS is a restart of the follower process.
func openRestartableFollower(t *testing.T, clk *sim.SimClock, walFS *sim.SimFS) (*cluster.Follower, *engine.Engine, func()) {
	t.Helper()
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithSharedWAL(wc),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),

		engine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	f := cluster.NewFollower(1, eng, clk)
	f.SetWAL(w)
	return f, eng, func() {
		_ = eng.Close()
		_ = wc.Close()
	}
}

// restampRecords returns recs moved to term and to LSN firstLSN and up, after
// a record with prefix hash prevHash.
func restampRecords(recs []wal.Record, prevHash, term, firstLSN uint64) []wal.Record {
	out := make([]wal.Record, 0, len(recs))
	for i, rec := range recs {
		rec.Term = term
		rec.LSN = firstLSN + uint64(i)
		rec.PrefixHash = wal.NextPrefixHash(prevHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
		prevHash = rec.PrefixHash
		out = append(out, rec)
	}
	return out
}

// a delayed copy of a truncate batch from the current primary arrives after
// the follower wrote newer records of that primary.  the follower must keep
// those records, because the primary counted them for its committed LSN.
func TestFollowerStaleSameTermTruncateKeepsRecords(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	f, eng := newCommitTestFollower(t, clk, 5201)

	a1 := barrierRecords(0, 0, 0, []uint64{1})[0]
	x2 := barrierRecords(a1.Term, a1.LSN, a1.PrefixHash, []uint64{2})[0]
	b2 := barrierRecords(a1.Term, a1.LSN, a1.PrefixHash, []uint64{3})[0]
	data := restampRecords(primaryRunRecords(t, clk, makeClusterRunID(5202))[:2], b2.PrefixHash, 3, 3)

	// the primary of term 2 wrote LSN 2 and lost its lease before LSN 2
	// committed.
	f.UpdateMembership(1, 2)
	ack := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               2,
		LeaderCommittedLSN: 1,
		Records:            []wal.Record{a1, x2},
	})
	require.True(t, ack.OK, ack.ErrMsg)

	// the primary of term 3 verifies LSN 1 and then replaces LSN 2.  the
	// follower already saw term 3, and its last record is from term 2.
	f.UpdateMembership(2, 3)
	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              2,
		Term:               3,
		LeaderCommittedLSN: 1,
		PrevLSN:            a1.LSN,
		PrevPrefixHash:     a1.PrefixHash,
	})
	require.True(t, ack.OK, ack.ErrMsg)
	truncate := cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              2,
		Term:               3,
		LeaderCommittedLSN: 1,
		PrevLSN:            a1.LSN,
		PrevPrefixHash:     a1.PrefixHash,
		TruncateToLSN:      a1.LSN,
		TruncateToTerm:     a1.Term,
		TruncateToHash:     a1.PrefixHash,
		Records:            []wal.Record{b2},
	}
	ack = f.HandleBatch(truncate)
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, b2.LSN, ack.DurableLSN)

	// the ack is lost and the primary sends the same batch again.
	ack = f.HandleBatch(truncate)
	require.True(t, ack.OK, "the follower refused a resent truncate batch: %s", ack.ErrMsg)
	require.Equal(t, b2.LSN, ack.DurableLSN)

	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              2,
		Term:               3,
		LeaderCommittedLSN: 1,
		PrevLSN:            b2.LSN,
		PrevPrefixHash:     b2.PrefixHash,
		Records:            data,
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, data[1].LSN, ack.DurableLSN)

	// the primary commits LSN 4 with this ack.  then a delayed copy of the
	// truncate batch arrives.
	ack = f.HandleBatch(truncate)
	require.True(t, ack.OK, ack.ErrMsg)
	_, durable, _, _ := eng.WALState()
	require.Equal(t, data[1].LSN, durable, "a delayed truncate batch deleted LSN 3..4 of term 3")
	require.Equal(t, data[1].LSN, ack.DurableLSN)
	require.False(t, f.NeedsCatchup(), "a delayed truncate batch made a healthy follower ask for catchup")

	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              2,
		Term:               3,
		LeaderCommittedLSN: data[1].LSN,
		PrevLSN:            data[1].LSN,
		PrevPrefixHash:     data[1].PrefixHash,
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, data[1].LSN, eng.CommittedLSN())
}

// a restarted follower has records in its WAL above its persisted commit
// point.  they stay staged and are not applied.  a batch that verifies a
// prefix of those records raises the commit point to the primary's committed
// LSN, capped at the verified prefix.
func TestRestartedFollowerCommitsOnOverlapBatch(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	recs := primaryRunRecords(t, clk, makeClusterRunID(5212))
	walFS := sim.NewSimFS(sim.NewRand(5211))

	f, eng, closeFollower := openRestartableFollower(t, clk, walFS)
	f.UpdateMembership(1, 1)
	ack := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               1,
		LeaderCommittedLSN: 1,
		Records:            recs,
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, uint64(1), eng.CommittedLSN())
	closeFollower()

	f, eng, closeFollower = openRestartableFollower(t, clk, walFS)
	defer closeFollower()
	require.Equal(t, recs[2].LSN, eng.DurableLSN(), "the restart lost LSN 1..3 from the WAL")
	require.LessOrEqual(t, eng.CommittedLSN(), uint64(1))
	require.Equal(t, eng.CommittedLSN(), eng.AppliedLSN(), "the restart applied records above the persisted commit point")

	// the primary committed LSN 3 and resends LSN 1..2 only.
	f.UpdateMembership(1, 1)
	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               1,
		LeaderCommittedLSN: recs[2].LSN,
		Records:            recs[:2],
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, recs[1].LSN, eng.CommittedLSN(), "a batch that verified LSN 1..2 did not commit them")

	// the primary of term 2 resends LSN 3 and appends LSN 4.  its committed
	// LSN 3 does not cover LSN 4, so the engine has nothing to drain.
	b4 := barrierRecords(recs[2].Term, recs[2].LSN, recs[2].PrefixHash, []uint64{2})[0]
	f.UpdateMembership(2, 2)
	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              2,
		Term:               2,
		LeaderCommittedLSN: recs[2].LSN,
		Records:            []wal.Record{recs[2], b4},
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, b4.LSN, ack.DurableLSN)
	require.Equal(t, recs[2].LSN, eng.CommittedLSN(), "a batch that verified LSN 1..4 did not commit LSN 3")
}

// the primary sends a commit heartbeat for a prefix that this follower does
// not have.  the follower must not acknowledge it.
func TestFollowerHeartbeatAboveDurableNeedsCatchup(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	f, _ := newCommitTestFollower(t, clk, 5221)
	recs := barrierRecords(0, 0, 0, []uint64{1, 2, 3})

	f.UpdateMembership(1, 3)
	ack := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID: 1,
		Epoch:   1,
		Term:    3,
		Records: recs[:1],
	})
	require.True(t, ack.OK, ack.ErrMsg)

	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               3,
		LeaderCommittedLSN: recs[2].LSN,
		PrevLSN:            recs[2].LSN,
		PrevPrefixHash:     recs[2].PrefixHash,
	})
	require.False(t, ack.OK, "the follower acknowledged a heartbeat for LSN 3 with only LSN 1 in its WAL")
	require.True(t, ack.NeedCatchup)
	require.Equal(t, recs[0].LSN, ack.DurableLSN)
}

// readAfterLeaseExpiry runs stage on the primary of shard sid while the
// primary cannot reach its follower, so the write stages and does not commit.
// it then sends the read msgType with payload.  the read waits for the write
// to commit, and the primary lease expires before the read replies.  it
// returns the reply payload.
func readAfterLeaseExpiry(
	t *testing.T,
	sc *simTestCluster,
	sid uint32,
	setWaiter func(engine.ReadCommitWaiter),
	stage func(),
	staged func() bool,
	msgType uint8,
	payload []byte,
) []byte {
	t.Helper()
	ctx := context.Background()
	row, _ := sc.coord.Table().Shard(sid)
	var folID string
	for _, id := range row.InSync {
		if id != row.Primary {
			folID = id
		}
	}
	require.NotEmpty(t, folID)
	primAddr := row.Primary + ":9000"
	folAddr := folID + ":9000"
	repl := sc.nodes[row.Primary].Replica(sid).Replicator()
	require.NotNil(t, repl)

	sc.mt.Partition(primAddr, folAddr)
	go stage()
	waitUntil(t, 2*time.Second, "the write stages", staged)

	entered := make(chan struct{})
	committed := make(chan struct{})
	resume := make(chan struct{})
	var enterOnce, commitOnce sync.Once
	setWaiter(func(ctx context.Context, lsn uint64) error {
		enterOnce.Do(func() { close(entered) })
		err := repl.WaitCommitted(ctx, lsn)
		if err == nil {
			commitOnce.Do(func() { close(committed) })
			<-resume
		}
		return err
	})

	type readResult struct {
		b   []byte
		err error
	}
	readDone := make(chan readResult, 1)
	go func() {
		respID, b, err := sc.mt.Client("reader").Call(ctx, primAddr, msgType, payload)
		if err == nil && respID != msgType {
			err = fmt.Errorf("unexpected response id %d", respID)
		}
		readDone <- readResult{
			b:   b,
			err: err,
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the read did not wait for the write to commit")
	}

	sc.mt.Heal(primAddr, folAddr)
	waitUntil(t, 5*time.Second, "the write commits", func() bool {
		sc.clk.Advance(5 * time.Millisecond)
		sc.sendAllReports(ctx)
		select {
		case <-committed:
			return true
		default:
			return false
		}
	})

	// no report renews the lease while the read is between its commit wait
	// and its reply.
	sc.coord.SetLeader(false)
	sc.clk.Advance(3 * cluster.DefaultLeaseTTL)
	close(resume)
	res := <-readDone
	sc.coord.SetLeader(true)
	require.NoError(t, res.err)
	return res.b
}

// an exists read that fails its lease check after the read returns no
// value with the error.
func TestExistsReturnsZeroOnLeaseRecheckError(t *testing.T) {
	ctx := context.Background()
	sc := newSimTestCluster(t, 1_767_110_000_000, 1, 0)
	tbl := sc.coord.Table()
	sid := tbl.RunShardIDs[0]
	row, _ := tbl.Shard(sid)
	eng := sc.nodes[row.Primary].Replica(sid).Engine()

	id := makeNowRunID(uint64(sc.clk.NowMS()), 9)
	created := make(chan error, 1)
	go func() {
		_, err := extCreate(ctx, eng, makeClusterCreateState(id, "exists-recheck"))
		created <- err
	}()
	var createErr error
	waitUntil(t, 5*time.Second, "the run commits", func() bool {
		sc.clk.Advance(5 * time.Millisecond)
		sc.sendAllReports(ctx)
		select {
		case createErr = <-created:
			return true
		default:
			return false
		}
	})
	require.NoError(t, createErr)

	b := readAfterLeaseExpiry(t, sc, sid,
		eng.SetReadCommitWaiter,
		func() { _, _ = extSvc(eng).SaveStep(ctx, id, "s2", []byte(`"v2"`)) },
		func() bool {
			_, _, staged, _ := eng.WALState()
			return staged > eng.CommittedLSN()
		},
		cluster.MsgExists,
		cluster.EncodeRunIDReq(cluster.RunIDReq{
			Header: cluster.ClientHeader{
				ShardID:      sid,
				Epoch:        row.Epoch,
				TableVersion: tbl.Version,
			},
			ID: id.RunID,
		}),
	)
	ok, err := cluster.DecodeBoolResp(b)
	require.ErrorIs(t, err, cluster.ErrNotPrimary)
	require.False(t, ok, "the exists reply carried a value with ErrNotPrimary")
}

// an idempotency lookup that fails its lease check after the read returns no
// run ID and no status with the error.
func TestIdemLookupReturnsZeroOnLeaseRecheckError(t *testing.T) {
	ctx := context.Background()
	sc := newSimTestCluster(t, 1_767_120_000_000, 1, 1)
	tbl := sc.coord.Table()
	sid := tbl.IdemShardIDs[0]
	row, _ := tbl.Shard(sid)
	store := sc.nodes[row.Primary].Replica(sid).IdemStore()
	require.NotNil(t, store)

	runID := ulid.MustNew(uint64(sc.clk.NowMS()), nil)
	b := readAfterLeaseExpiry(t, sc, sid,
		store.SetReadCommitWaiter,
		func() { _, _, _ = store.Claim(ctx, "acct", "key", runID, time.Hour) },
		func() bool {
			_, _, staged, _ := store.WALState()
			return staged > store.CommittedLSN()
		},
		cluster.MsgIdemLookup,
		cluster.EncodeIdemLookupReq(cluster.IdemLookupReq{
			Header: cluster.ClientHeader{
				ShardID:      sid,
				Epoch:        row.Epoch,
				TableVersion: tbl.Version,
			},
			Namespace: "acct",
			Key:       "key",
		}),
	)
	resp, err := cluster.DecodeIdemClaimResp(b)
	require.NoError(t, err)
	require.ErrorIs(t, cluster.DecodeWireError(resp.Err), cluster.ErrNotPrimary)
	require.Equal(t, ulid.ULID{}, resp.RunID, "the lookup reply carried a run ID with ErrNotPrimary")
	require.Equal(t, cluster.IdemClaimNotFound, resp.Status, "the lookup reply carried a status with ErrNotPrimary")
}

// Close waits for a ReconcileTable call that is mounting a shard.  if Close
// closed the node WAL first, the mount would open its engine on a closed WAL
// and the mounted shard would stay open after Close.
func TestNodeCloseWaitsForReconcile(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_130_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	inner := makeSimShardFSFactory(5301)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID: "n1",
		Addr:   "n1:9000",
		AZ:     "az-a",
		BootID: "n1-boot-1",
		WALFS:  sim.NewSimFS(sim.NewRand(5302)),
		ShardFSFactory: func(shardID uint32, kind cluster.ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
			once.Do(func() {
				close(entered)
				<-release
			})
			return inner(shardID, kind)
		},
		Clock:       clk,
		Coordinator: coord,
		Transport:   mt.Client("n1:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	mt.Register("n1:9000", n1.HandleRPC)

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

	reconcileDone := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		_ = n1.ReconcileTable(ctx, tbl)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("ReconcileTable did not mount the shard")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- n1.Close() }()
	select {
	case err := <-closeDone:
		close(release)
		<-reconcileDone
		t.Fatalf("Close returned while ReconcileTable was mounting a shard: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	close(release)
	<-reconcileDone
	require.NoError(t, <-closeDone)
	require.Nil(t, n1.Replica(sid), "a shard stayed mounted after Close")
}
