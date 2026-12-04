package cluster_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

// newCommitTestNode builds a test node whose engine uses the options that
// Node.mountShard uses.
func newCommitTestNode(
	t *testing.T,
	nodeID string,
	seed uint64,
	clk *sim.SimClock,
	coord cluster.Coordinator,
	mt *cluster.MemTransport,
) *testReplicaNode {
	t.Helper()
	walFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 100))
	auxFS := sim.NewSimFS(sim.NewRand(seed + 200))
	w, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(64<<10),
	)
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	reclaimer := cluster.NewDeferredReclaimer()
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxOverflowBytes(32<<20),
		engine.WithMaxRuns(1024),
		engine.WithAuxMaxEntries(2048),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithAuxSpillStore(auxFS),
		engine.WithSharedWAL(walCoord),
		engine.WithReclaimHookWithLSN(reclaimer.Hook),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	addr := nodeID + ":9000"
	rep, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:           1,
		Kind:              cluster.ShardKindRun,
		NodeID:            nodeID,
		BootID:            "b" + strings.TrimPrefix(nodeID, "node-"),
		SelfAddr:          addr,
		Clock:             clk,
		WALCoord:          walCoord,
		Coordinator:       coord,
		Transport:         mt.Client(addr),
		Engine:            eng,
		DeferredReclaimer: reclaimer,
		AckTimeout:        30 * time.Second,
	})
	require.NoError(t, err)
	mt.Register(addr, rep.HandleRPC)
	return &testReplicaNode{
		id:        nodeID,
		addr:      addr,
		walFS:     walFS,
		coldFS:    coldFS,
		auxFS:     auxFS,
		walCoord:  walCoord,
		eng:       eng,
		reclaimer: reclaimer,
		replica:   rep,
	}
}

type commitTestCoord struct {
	*cluster.MemCoordinator
	onPropose func(cmd cluster.Command) error
}

func (c *commitTestCoord) Propose(ctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
	if c.onPropose != nil {
		if err := c.onPropose(cmd); err != nil {
			return nil, err
		}
	}
	return c.MemCoordinator.Propose(ctx, cmd)
}

func barrierRecords(prevTerm, prevLSN, prevHash uint64, terms []uint64) []wal.Record {
	out := make([]wal.Record, 0, len(terms))
	for _, term := range terms {
		lsn := prevLSN + 1
		payload := wal.EncodeTermBarrier(wal.TermBarrierPayload{
			Term:     term,
			PrevTerm: prevTerm,
			PrevLSN:  prevLSN,
		})
		h := wal.NextPrefixHash(prevHash, term, lsn, wal.RecTermBarrier, payload)
		out = append(out, wal.Record{
			Type:       wal.RecTermBarrier,
			ShardID:    1,
			Term:       term,
			LSN:        lsn,
			PrefixHash: h,
			Payload:    payload,
		})
		prevTerm, prevLSN, prevHash = term, lsn, h
	}
	return out
}

func newCommitTestFollower(t *testing.T, clk *sim.SimClock, seed uint64) (*cluster.Follower, *engine.Engine) {
	t.Helper()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(2<<20),
		engine.WithMaxRuns(1024),
		engine.WithSharedWAL(wc),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = eng.Close() })
	f := cluster.NewFollower(1, eng, clk)
	f.SetWAL(w)
	return f, eng
}

// a newer primary's committed LSN does not commit pending records that an
// older primary left on the follower, when the batch only verified a lower
// prefix.
func TestFollowerCommitCappedAtVerifiedPrefix(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	f, eng := newCommitTestFollower(t, clk, 5101)

	prefix := barrierRecords(0, 0, 0, []uint64{1, 2, 3, 4, 5})
	last := prefix[len(prefix)-1]
	oldTail := barrierRecords(last.Term, last.LSN, last.PrefixHash, []uint64{6, 7, 8})
	newTail := barrierRecords(last.Term, last.LSN, last.PrefixHash, []uint64{10, 11, 12})

	// the primary of term 8 sends LSN 1..8 and has committed LSN 5.
	f.UpdateMembership(1, 8)
	ack := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               8,
		LeaderCommittedLSN: 5,
		Records:            append(append([]wal.Record{}, prefix...), oldTail...),
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, uint64(5), eng.CommittedLSN())

	// the primary of term 12 has a different LSN 6..8 and has committed LSN 8.
	// its batch repeats LSN 3..4 only.
	f.UpdateMembership(2, 12)
	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              2,
		Term:               12,
		PrevLSN:            2,
		PrevPrefixHash:     prefix[1].PrefixHash,
		LeaderCommittedLSN: newTail[2].LSN,
		Records:            []wal.Record{prefix[2], prefix[3]},
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.LessOrEqual(t, eng.CommittedLSN(), uint64(5), "LSN 6..8 of term 8 were marked committed by term 12")

	// a heartbeat without a matching anchor verifies nothing.
	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              2,
		Term:               12,
		LeaderCommittedLSN: newTail[2].LSN,
		PrevLSN:            newTail[2].LSN,
		PrevPrefixHash:     newTail[2].PrefixHash,
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.LessOrEqual(t, eng.CommittedLSN(), uint64(5), "a heartbeat with a foreign anchor committed LSN 6..8 of term 8")
}

// after an out-of-band WAL change the follower commits only up to a
// heartbeat anchor that matches its WAL.
func TestFollowerHeartbeatAnchorVerifiesPrefix(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	f, eng := newCommitTestFollower(t, clk, 5111)

	recs := barrierRecords(0, 0, 0, []uint64{1, 2, 3})
	f.UpdateMembership(1, 3)
	ack := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               3,
		LeaderCommittedLSN: 1,
		Records:            recs,
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, uint64(1), eng.CommittedLSN())

	// a catchup or rebuild resyncs the follower from its store.
	f.SyncFromStore()
	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               3,
		LeaderCommittedLSN: 3,
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, uint64(1), eng.CommittedLSN(), "a heartbeat committed records that the follower did not verify")

	ack = f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               3,
		LeaderCommittedLSN: 3,
		PrevLSN:            recs[1].LSN,
		PrevPrefixHash:     recs[1].PrefixHash,
	})
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, uint64(2), eng.CommittedLSN(), "the heartbeat anchor at LSN 2 verifies LSN 1..2")
}

// Replicate returns only after OnCommitted raised the store's committed LSN.
func TestEngineCommitRaisedBeforeWaitersWake(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mt := cluster.NewMemTransport(clk)
	mt.Register("n2:9000", func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
		b, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		var last uint64
		if n := len(b.Records); n > 0 {
			last = b.Records[n-1].LSN
		}
		return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
			ShardID:    b.ShardID,
			Epoch:      b.Epoch,
			Term:       b.Term,
			OK:         true,
			LastTerm:   b.Term,
			DurableLSN: last,
			AppliedLSN: last,
		}), nil
	})
	var storeCommitted atomic.Uint64
	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:     1,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        cluster.NewTail(0, 0),
		ResolveAddr: func(id string) string { return id + ":9000" },
		OnCommitted: func(lsn uint64) {
			// the peer goroutine is slow to raise the store's commit point.
			time.Sleep(20 * time.Millisecond)
			storeCommitted.Store(lsn)
		},
	})
	defer rep.Stop()

	rec := barrierRecords(0, 0, 0, []uint64{1})[0]
	require.NoError(t, rep.Replicate(context.Background(), rec))
	require.Equal(t, uint64(1), storeCommitted.Load(), "Replicate returned before OnCommitted raised the store's committed LSN")
}

// a new primary starts committed at the commit point it knows.  its
// pre-barrier WAL tip commits only after every InSync member acks the barrier.
func TestNewPrimaryKeepsPreBarrierTailUncommitted(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	nodes := map[string]*testReplicaNode{}
	for i, id := range []string{"node-1", "node-2", "node-3"} {
		n := newCommitTestNode(t, id, uint64(5201+i*1000), clk, coord, mt)
		defer n.close()
		nodes[id] = n
	}
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: nodes["node-1"].addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: nodes["node-2"].addr, AZ: "az-b", BootID: "b2"},
			{ID: "node-3", Addr: nodes["node-3"].addr, AZ: "az-c", BootID: "b3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	row, _ := tbl.Shard(1)
	p := nodes[row.Primary]
	var others []*testReplicaNode
	for _, id := range []string{"node-1", "node-2", "node-3"} {
		if id != row.Primary {
			others = append(others, nodes[id])
		}
	}
	a, b := others[0], others[1]
	require.NoError(t, a.replica.ApplyTable(ctx, tbl))
	require.NoError(t, b.replica.ApplyTable(ctx, tbl))
	require.NoError(t, p.replica.ApplyTable(ctx, tbl))
	grantLease(p.replica, clk, cluster.DefaultLeaseTTL)

	id := makeClusterRunID(5201)
	_, err = extCreate(ctx, p.eng, makeClusterCreateState(id, "commit-rule-2"))
	require.NoError(t, err)

	// b stops getting batches, so the next record reaches a but never commits.
	_, aTipBefore, _, _ := a.eng.WALState()
	mt.PartitionOneWay(p.addr, b.addr)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = extSvc(p.eng).SaveStep(wctx, id, "s1", []byte(`"unacked"`))
	}()
	waitUntil(t, 3*time.Second, "a holds the unacked record", func() bool {
		_, dur, _, _ := a.eng.WALState()
		return dur > aTipBefore
	})
	_, aTip, _, _ := a.eng.WALState()
	aCommitted := a.eng.CommittedLSN()
	require.Less(t, aCommitted, aTip)

	// p fails.  a is elected and b still gets no batches.
	mt.Isolate(p.addr)
	p.replica.Stop()
	wg.Wait()
	mt.PartitionOneWay(a.addr, b.addr)
	cur, _ := coord.Table().Shard(1)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   cur.Epoch,
		ExpectedTerm:    cur.Term,
		NodeID:          a.id,
		CandidateBootID: "b" + strings.TrimPrefix(a.id, "node-"),
		CandidateTerm:   cur.Term,
		NewInSync:       []string{a.id, b.id},
	})
	require.NoError(t, err)
	go func() { _ = a.replica.ApplyTable(ctx, tbl2) }()
	waitUntil(t, 3*time.Second, "a starts its replicator", func() bool {
		return a.replica.Replicator() != nil
	})
	rep := a.replica.Replicator()
	// let the replicator send to b and fail.
	time.Sleep(50 * time.Millisecond)
	require.LessOrEqual(t, rep.CommittedLSN(), aCommitted, "the new primary declared its pre-barrier WAL tip committed")
	require.Less(t, a.eng.CommittedLSN(), aTip)
}

// a definitive transfer rejection restores the primary in the same term.  a
// record staged after FlushPeers is only on the primary, so the restored
// primary keeps it uncommitted until the follower acks it.
func TestTransferRestoreStartsAtFencedCommit(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	inner := cluster.NewMemCoordinator(clk)
	defer func() { _ = inner.Close() }()
	coord := &commitTestCoord{MemCoordinator: inner}
	mt := cluster.NewMemTransport(clk)

	n1 := newCommitTestNode(t, "node-1", 5301, clk, coord, mt)
	defer n1.close()
	n2 := newCommitTestNode(t, "node-2", 5401, clk, coord, mt)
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
	p, f := n1, n2
	if row.Primary == "node-2" {
		p, f = n2, n1
	}
	require.NoError(t, f.replica.ApplyTable(ctx, tbl))
	require.NoError(t, p.replica.ApplyTable(ctx, tbl))
	grantLease(p.replica, clk, cluster.DefaultLeaseTTL)

	id := makeClusterRunID(5301)
	_, err = extCreate(ctx, p.eng, makeClusterCreateState(id, "commit-rule-1"))
	require.NoError(t, err)
	_, err = extSvc(p.eng).SaveStep(ctx, id, "s1", []byte(`"v1"`))
	require.NoError(t, err)

	// CmdTransferPrimary is proposed after the fence.  the hook stages one
	// more record in the primary WAL that the follower never gets, then
	// rejects the transfer.
	var stagedLSN atomic.Uint64
	var once sync.Once
	coord.onPropose = func(cmd cluster.Command) error {
		if cmd.Type != cluster.CmdTransferPrimary {
			return nil
		}
		once.Do(func() {
			mt.PartitionOneWay(p.addr, f.addr)
			w := p.walCoord.WAL()
			st, _ := w.ShardState(1)
			var last wal.Record
			_ = w.ReplayShardRange(1, st.DurableLSN, st.DurableLSN, func(r wal.Record) error {
				last = r
				return nil
			})
			lsn, err := w.AppendSync(wal.Record{
				Type:    last.Type,
				ShardID: 1,
				Term:    last.Term,
				Payload: last.Payload,
			})
			if err == nil {
				stagedLSN.Store(lsn)
			}
		})
		return cluster.ErrInvalidCommand
	}
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	terr := p.replica.ExecuteTransferPrimary(tctx, f.id, row.Term)
	cancel()
	coord.onPropose = nil
	require.Error(t, terr)
	staged := stagedLSN.Load()
	require.NotZero(t, staged)

	waitUntil(t, 3*time.Second, "restored primary", func() bool {
		return p.replica.Mode() == cluster.ModePrimary && p.replica.Replicator() != nil
	})
	require.Less(t, p.eng.CommittedLSN(), staged, "the restored primary marked the unreplicated record committed")
	require.Less(t, p.replica.Replicator().CommittedLSN(), staged)

	// the record commits once the follower acks it.
	mt.Heal(p.addr, f.addr)
	grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
	waitUntil(t, 3*time.Second, "staged record commits after the follower acks it", func() bool {
		// the peer sender waits out its retry backoff on the simulated clock.
		clk.Advance(10 * time.Millisecond)
		grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
		_, fDur, _, _ := f.eng.WALState()
		return fDur >= staged && p.eng.CommittedLSN() >= staged
	})
}
