package cluster_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// a new primary that has not confirmed its term barrier must not let a
// follower commit the records that only its WAL tip and the barrier carry.
// it also must not raise its own commit point in the store or the WAL.  until
// the confirm commits, an election can pick a PreBarrierInSync member that
// does not have those records.
func TestFollowerCommitWaitsForConfirmTermBarrier(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mem := cluster.NewMemCoordinator(clk)
	var blockConfirm atomic.Bool
	coord := &commitTestCoord{
		MemCoordinator: mem,
		onPropose: func(cmd cluster.Command) error {
			if blockConfirm.Load() && cmd.Type == cluster.CmdConfirmTermBarrier {
				return cluster.ErrNotLeader
			}
			return nil
		},
	}
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	nodes := map[string]*testReplicaNode{}
	for i, id := range []string{"node-1", "node-2", "node-3"} {
		n := newCommitTestNode(t, id, uint64(7301+i*1000), clk, coord, mt)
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

	id := makeClusterRunID(7301)
	_, err = extCreate(ctx, p.eng, makeClusterCreateState(id, "preconfirm-run"))
	require.NoError(t, err)

	// b misses the next record.  it reaches a only and never commits.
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
	waitUntil(t, 3*time.Second, "a has the unacked record", func() bool {
		_, dur, _, _ := a.eng.WALState()
		return dur > aTipBefore
	})
	_, bTipBefore, _, _ := b.eng.WALState()

	// p fails.  a is elected with NewInSync [a b].  the table keeps p, a and
	// b in PreBarrierInSync until a confirms its barrier, which is refused.
	mt.Isolate(p.addr)
	p.replica.Stop()
	wg.Wait()
	commitBase := a.eng.CommittedLSN()
	blockConfirm.Store(true)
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
	require.NoError(t, b.replica.ApplyTable(ctx, tbl2))
	go func() { _ = a.replica.ApplyTable(ctx, tbl2) }()

	waitUntil(t, 5*time.Second, "b has the record and the term barrier", func() bool {
		_, dur, _, _ := b.eng.WALState()
		return dur >= bTipBefore+2
	})
	_, bTip, _, _ := b.eng.WALState()
	require.Less(t, commitBase, bTip-1, "the record of the old term is above the commit base")
	// the replicator of a has every InSync ack for the barrier.  this is the
	// evidence that lets a propose the confirm.
	waitUntil(t, 5*time.Second, "a's replicator has acks for the barrier", func() bool {
		rep := a.replica.Replicator()
		return rep != nil && rep.CommittedLSN() >= bTip
	})
	// commit heartbeats and idle heartbeats run during this time.
	for range 40 {
		clk.Advance(100 * time.Millisecond)
		time.Sleep(5 * time.Millisecond)
	}

	sr, _ := coord.Table().Shard(1)
	require.Less(t, sr.MinCommittedTerm, sr.Term, "the barrier is still unconfirmed")
	require.NotEmpty(t, sr.PreBarrierInSync)
	aWAL := a.walCoord.WAL()
	bWAL := b.walCoord.WAL()
	require.LessOrEqual(t, b.eng.CommittedLSN(), commitBase, "b committed records above the commit base before CmdConfirmTermBarrier")
	require.LessOrEqual(t, bWAL.CommittedLSN(1), commitBase, "b recorded a WAL commit point above the commit base")
	require.LessOrEqual(t, bWAL.PersistedCommittedLSN(1), commitBase, "b persisted a WAL commit point above the commit base")
	require.LessOrEqual(t, a.eng.CommittedLSN(), commitBase, "a committed records above the commit base before CmdConfirmTermBarrier")
	require.LessOrEqual(t, aWAL.CommittedLSN(1), commitBase, "a recorded a WAL commit point above the commit base")
	require.LessOrEqual(t, a.replica.BuildReport().CommittedLSN, commitBase, "a BuildReport advertised a commit point above the commit base before CmdConfirmTermBarrier")

	// the confirm commits.  a and b then commit the record and the barrier.
	blockConfirm.Store(false)
	deadline := time.Now().Add(10 * time.Second)
	for {
		sr, _ = coord.Table().Shard(1)
		if sr.MinCommittedTerm == sr.Term && a.eng.CommittedLSN() >= bTip && b.eng.CommittedLSN() >= bTip && a.replica.Mode() == cluster.ModePrimary {
			break
		}
		require.True(t, time.Now().Before(deadline),
			"after the confirm: min committed term %d term %d, a committed %d, b committed %d, barrier %d",
			sr.MinCommittedTerm, sr.Term, a.eng.CommittedLSN(), b.eng.CommittedLSN(), bTip)
		clk.Advance(50 * time.Millisecond)
		time.Sleep(2 * time.Millisecond)
	}
	require.GreaterOrEqual(t, a.replica.BuildReport().CommittedLSN, bTip)
}

// a follower that answers heartbeats late on a shard with no writes stays in
// the commit quorum.  the same follower is still shrunk when it answers a
// batch of records late, because then a write waits for it.
func TestIdleHeartbeatFailuresDoNotShrinkFollower(t *testing.T) {
	for _, tc := range []struct {
		name string
		late bool
	}{
		{
			name: "timeout",
			late: true,
		},
		{
			name: "busy_reply",
			late: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			mt := cluster.NewMemTransport(clk)
			const peerAddr = "n2:9000"
			var durable atomic.Uint64
			var busy atomic.Bool
			mt.Register(peerAddr, func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
				batch, err := cluster.DecodeReplBatch(payload)
				if err != nil {
					return 0, nil, err
				}
				ack := cluster.ReplAckMsg{
					ShardID:  batch.ShardID,
					Epoch:    batch.Epoch,
					Term:     batch.Term,
					OK:       true,
					LastTerm: batch.Term,
				}
				if busy.Load() {
					// a follower in a WAL rebuild answers like this.
					ack.OK = false
					ack.ErrMsg = "replica is recovering"
				} else if n := len(batch.Records); n > 0 {
					durable.Store(batch.Records[n-1].LSN)
				}
				ack.DurableLSN = durable.Load()
				ack.AppliedLSN = durable.Load()
				return cluster.MsgReplAck, cluster.EncodeReplAck(ack), nil
			})
			var slowSignalled atomic.Bool
			var idleHeartbeats atomic.Int64
			var countHeartbeats atomic.Bool
			mt.SetDropHook(func(_, to string, msgID uint8, payload []byte, _ bool) error {
				if to != peerAddr || msgID != cluster.MsgReplBatch || !countHeartbeats.Load() {
					return nil
				}
				if batch, err := cluster.DecodeReplBatch(payload); err == nil && len(batch.Records) == 0 {
					idleHeartbeats.Add(1)
				}
				return nil
			})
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
				AckTimeout:  100 * time.Millisecond,
				ResolveAddr: func(id string) string { return id + ":9000" },
				OnSlowFollower: func(peerID string, isHardTimeout bool, _ uint64) {
					if peerID == "n2" && isHardTimeout {
						slowSignalled.Store(true)
					}
				},
			})
			defer rep.Stop()

			recs := barrierRecords(0, 0, 0, []uint64{1, 1})
			require.NoError(t, rep.Replicate(context.Background(), recs[0]))
			require.Equal(t, uint64(1), rep.CommittedLSN())

			// the shard is idle.  the follower now answers late or not at all.
			if tc.late {
				mt.SetLatency("", peerAddr, time.Minute)
			} else {
				busy.Store(true)
			}
			countHeartbeats.Store(true)
			waitUntilSim(t, clk, 60*time.Second, "five idle heartbeats fail", func() bool {
				if idleHeartbeats.Load() >= 5 {
					return true
				}
				clk.Advance(50 * time.Millisecond)
				return false
			})
			require.False(t, slowSignalled.Load(), "failed idle heartbeats shrank the follower")

			// a write now waits for the same follower.  it is shrunk.
			wctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = rep.Replicate(wctx, recs[1])
			}()
			waitUntilSim(t, clk, 30*time.Second, "the late follower of a write is shrunk", func() bool {
				if slowSignalled.Load() {
					return true
				}
				clk.Advance(50 * time.Millisecond)
				return false
			})
			cancel()
			rep.Stop()
			<-done
		})
	}
}

// an InSync follower that loses records and then acks a heartbeat below its
// earlier ack must not count toward commit with that earlier ack.  a record
// that it no longer has does not commit when the other follower acks it, and
// the follower goes to a catchup.
func TestHeartbeatDurableRegressionDropsOldAck(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mt := cluster.NewMemTransport(clk)
	ackFor := func(batch cluster.ReplBatchMsg, durable uint64) cluster.ReplAckMsg {
		return cluster.ReplAckMsg{
			ShardID:    batch.ShardID,
			Epoch:      batch.Epoch,
			Term:       batch.Term,
			OK:         true,
			LastTerm:   batch.Term,
			DurableLSN: durable,
			AppliedLSN: durable,
		}
	}

	// n2 loses its WAL when wiped is set.  it then acks heartbeats with
	// durable 0 and answers batches with NeedCatchup.
	var n2Durable atomic.Uint64
	var n2Wiped atomic.Bool
	var n2HeartbeatsAfterWipe atomic.Int64
	mt.Register("n2:9000", func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
		batch, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		if n2Wiped.Load() {
			ack := ackFor(batch, 0)
			if len(batch.Records) == 0 {
				n2HeartbeatsAfterWipe.Add(1)
			} else {
				ack.OK = false
				ack.NeedCatchup = true
			}
			return cluster.MsgReplAck, cluster.EncodeReplAck(ack), nil
		}
		if n := len(batch.Records); n > 0 {
			n2Durable.Store(batch.Records[n-1].LSN)
		}
		return cluster.MsgReplAck, cluster.EncodeReplAck(ackFor(batch, n2Durable.Load())), nil
	})

	// n3 answers the batch with LSN 3 only after release closes.
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var n3Durable atomic.Uint64
	mt.Register("n3:9000", func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
		batch, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		if n := len(batch.Records); n > 0 {
			if batch.Records[n-1].LSN >= 3 {
				<-release
			}
			n3Durable.Store(batch.Records[n-1].LSN)
		}
		return cluster.MsgReplAck, cluster.EncodeReplAck(ackFor(batch, n3Durable.Load())), nil
	})

	var n2NeedCatchup atomic.Bool
	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:     1,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		Replicas:    []string{"n1", "n2", "n3"},
		InSync:      []string{"n1", "n2", "n3"},
		Clock:       clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        cluster.NewTail(0, 0),
		AckTimeout:  100 * time.Millisecond,
		ResolveAddr: func(id string) string { return id + ":9000" },
		OnPeerNeedCatchup: func(peerID string, _ cluster.ReplAckMsg) {
			if peerID == "n2" {
				n2NeedCatchup.Store(true)
			}
		},
	})
	defer rep.Stop()

	recs := barrierRecords(0, 0, 0, []uint64{1, 1, 1})
	require.NoError(t, rep.Replicate(context.Background(), recs[0]))
	require.NoError(t, rep.Replicate(context.Background(), recs[1]))
	require.Equal(t, uint64(2), rep.CommittedLSN())

	wctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = rep.Replicate(wctx, recs[2])
	}()
	waitUntilSim(t, clk, 10*time.Second, "n2 acks LSN 3", func() bool {
		return rep.PeerAckedLSN("n2") >= 3
	})

	// n2 loses its WAL.  its next idle heartbeat ack shows durable 0.
	n2Wiped.Store(true)
	n2Durable.Store(0)
	waitUntilSim(t, clk, 30*time.Second, "the primary reads a heartbeat ack from the wiped n2", func() bool {
		if n2HeartbeatsAfterWipe.Load() >= 2 || (n2HeartbeatsAfterWipe.Load() >= 1 && rep.PeerAckedLSN("n2") < 3) {
			return true
		}
		clk.Advance(50 * time.Millisecond)
		return false
	})

	// n3 acks LSN 3.  n2 does not have it, so it must not commit.
	releaseOnce.Do(func() { close(release) })
	waitUntilSim(t, clk, 10*time.Second, "n3 acks LSN 3", func() bool {
		return n3Durable.Load() >= 3 && rep.PeerAckedLSN("n3") >= 3
	})
	for range 20 {
		clk.Advance(10 * time.Millisecond)
		time.Sleep(2 * time.Millisecond)
	}
	require.Equal(t, uint64(2), rep.CommittedLSN(), "LSN 3 committed on the old ack of a follower that lost it")
	require.Less(t, rep.PeerAckedLSN("n2"), uint64(3), "the primary still counts the old ack of n2")
	waitUntilSim(t, clk, 10*time.Second, "the wiped n2 goes to a catchup", func() bool {
		if n2NeedCatchup.Load() {
			return true
		}
		clk.Advance(10 * time.Millisecond)
		return false
	})
	cancel()
	rep.Stop()
	<-done
}

// concurrent CheckPrimaryRead/Write calls racing with promotion and lease
// renewal must never clear r.open on a freshly opened primary, while an
// expired lease still rejects checks and reports IsOpen()==false.
func TestCheckPrimaryDoesNotCloseNewlyOpenedPrimary(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_800_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newCommitTestNode(t, "node-1", 7601, clk, coord, mt)
	defer n1.close()
	n2 := newCommitTestNode(t, "node-2", 7602, clk, coord, mt)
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

	// Hammer CheckPrimaryRead/Write across the ModeInit -> ModePrimary open
	// transition so any stale-snapshot clear of r.open would be exposed.
	stopReaders := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					_ = p.replica.CheckPrimaryRead()
					_ = p.replica.CheckPrimaryWrite()
				}
			}
		}()
	}

	require.NoError(t, p.replica.ApplyTable(ctx, tbl))
	grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
	close(stopReaders)
	wg.Wait()

	require.Equal(t, cluster.ModePrimary, p.replica.Mode())
	require.True(t, p.replica.IsOpen(), "stale CheckPrimary snapshot must not close a newly opened primary")
	require.NoError(t, p.replica.CheckPrimaryRead())
	require.NoError(t, p.replica.CheckPrimaryWrite())

	// Expire lease -> CheckPrimary rejects and IsOpen reports false without
	// mutating r.open from stale snapshots; renewing the lease re-opens cleanly.
	clk.Advance(cluster.DefaultLeaseTTL + time.Millisecond)
	require.Error(t, p.replica.CheckPrimaryRead())
	require.False(t, p.replica.IsOpen())
	require.False(t, p.replica.BuildReport().Open)

	grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
	require.True(t, p.replica.IsOpen())
	require.True(t, p.replica.BuildReport().Open)
	require.NoError(t, p.replica.CheckPrimaryRead())
}

// BuildReport must not advertise a commit point from an unconfirmed promoting
// replicator before CmdConfirmTermBarrier commits.
func TestBuildReportCapsCommittedLSNBeforeConfirm(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	mem := cluster.NewMemCoordinator(clk)
	var blockConfirm atomic.Bool
	coord := &commitTestCoord{
		MemCoordinator: mem,
		onPropose: func(cmd cluster.Command) error {
			if blockConfirm.Load() && cmd.Type == cluster.CmdConfirmTermBarrier {
				return cluster.ErrNotLeader
			}
			return nil
		},
	}
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newCommitTestNode(t, "node-1", 7701, clk, coord, mt)
	defer n1.close()
	n2 := newCommitTestNode(t, "node-2", 7702, clk, coord, mt)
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

	blockConfirm.Store(true)
	require.NoError(t, f.replica.ApplyTable(ctx, tbl))
	go func() { _ = p.replica.ApplyTable(ctx, tbl) }()

	waitUntil(t, 5*time.Second, "promoting replicator receives follower ack for term barrier", func() bool {
		rep := p.replica.Replicator()
		return rep != nil && rep.CommittedLSN() >= 1
	})

	sr, _ := coord.Table().Shard(1)
	require.Zero(t, sr.MinCommittedTerm, "term barrier must still be unconfirmed")
	report := p.replica.BuildReport()
	require.False(t, report.TermBarrierDurable)
	require.Zero(t, report.CommittedLSN, "BuildReport must cap CommittedLSN at commitBase before CmdConfirmTermBarrier commits")

	blockConfirm.Store(false)
	waitUntil(t, 5*time.Second, "term barrier confirms and BuildReport exposes committed LSN", func() bool {
		clk.Advance(50 * time.Millisecond)
		cur, _ := coord.Table().Shard(1)
		rep := p.replica.BuildReport()
		return cur.MinCommittedTerm == cur.Term && rep.TermBarrierDurable && rep.CommittedLSN >= 1
	})
}

func TestSlowFollowerCallbacksRateLimitedAndDeduplicated(t *testing.T) {
	t.Run("replicator rate-limits soft SLA and escalates immediately on hard timeout", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_000_000, 0))
		mt := cluster.NewMemTransport(clk)
		const peerAddr = "n2:9000"

		var (
			durable  atomic.Uint64
			failRPC  atomic.Bool
			ackDelay atomic.Int64
		)
		ackDelay.Store(int64(5 * time.Millisecond))

		mt.Register(peerAddr, func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
			if failRPC.Load() {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			batch, err := cluster.DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			if d := time.Duration(ackDelay.Load()); d > 0 {
				clk.Advance(d)
			}
			if n := len(batch.Records); n > 0 {
				durable.Store(batch.Records[n-1].LSN)
			}
			return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
				ShardID:    batch.ShardID,
				Epoch:      batch.Epoch,
				Term:       batch.Term,
				OK:         true,
				LastTerm:   batch.Term,
				DurableLSN: durable.Load(),
				AppliedLSN: durable.Load(),
			}), nil
		})

		var softCalls atomic.Int32
		var hardCalls atomic.Int32
		rep := cluster.NewReplicator(cluster.ReplicatorConfig{
			ShardID:                 1,
			NodeID:                  "n1",
			Epoch:                   1,
			Term:                    1,
			Replicas:                []string{"n1", "n2"},
			InSync:                  []string{"n1", "n2"},
			Clock:                   clk,
			Transport:               mt.Client("n1:9000"),
			Tail:                    cluster.NewTail(0, 0),
			AckTimeout:              100 * time.Millisecond,
			SlowFollowerThresholdUS: 1000, // 1 ms
			SlowFollowerDuration:    10 * time.Millisecond,
			ResolveAddr:             func(id string) string { return id + ":9000" },
			OnSlowFollower: func(peerID string, isHardTimeout bool, _ uint64) {
				if peerID != "n2" {
					return
				}
				if isHardTimeout {
					hardCalls.Add(1)
				} else {
					softCalls.Add(1)
				}
			},
		})
		defer rep.Stop()

		// Issue 10 slow data writes (5ms each = 50ms total, past 10ms SlowFollowerDuration
		// but strictly within the 100ms notification cooldown).
		recs := make([]wal.Record, 0, 12)
		var prevHash uint64
		for i := range uint64(12) {
			lsn := i + 1
			payload := []byte("slow-write")
			prevHash = wal.NextPrefixHash(prevHash, 1, lsn, wal.RecSaveStep, payload)
			recs = append(recs, wal.Record{
				Type:       wal.RecSaveStep,
				ShardID:    1,
				Term:       1,
				LSN:        lsn,
				PrefixHash: prevHash,
				Payload:    payload,
			})
		}
		for i := range 10 {
			require.NoError(t, rep.Replicate(context.Background(), recs[i]))
		}
		require.Equal(t, int32(1), softCalls.Load(), "repeated soft SLA notifications within 100ms must be rate-limited to 1")
		require.Equal(t, int32(0), hardCalls.Load())

		// Immediately escalate to hard timeout without waiting for the 100ms
		// cooldown; repeated failures within the same 100ms window must also be
		// rate-limited.
		failRPC.Store(true)
		wctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = rep.Replicate(wctx, recs[10])
		}()
		waitUntil(t, 3*time.Second, "hard timeout escalates immediately despite recent soft notification", func() bool {
			clk.Advance(5 * time.Millisecond)
			return hardCalls.Load() >= 1
		})
		// Advance only 30ms more (still < 100ms cooldown) while retries continue.
		for range 6 {
			clk.Advance(5 * time.Millisecond)
			time.Sleep(2 * time.Millisecond)
		}
		require.Equal(t, int32(1), hardCalls.Load(), "repeated hard timeout notifications within 100ms must be rate-limited")

		cancel()
		rep.Stop()
		<-done
	})

	t.Run("replica deduplicates concurrent in-flight shrink RPCs for same peer", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := cluster.NewMemTransport(clk)

		n1 := newCommitTestNode(t, "node-1", 7801, clk, coord, mt)
		defer n1.close()
		n2 := newCommitTestNode(t, "node-2", 7802, clk, coord, mt)
		defer n2.close()

		var (
			shrinkStarted   = make(chan struct{}, 8)
			releaseShrink   = make(chan struct{})
			shrinkCalls     atomic.Int32
			maxInFlight     atomic.Int32
			currentInFlight atomic.Int32
			onSlowCount     atomic.Int32
		)

		// Rebuild n1's replica with a blocking LeaderShrinkFunc so we can observe
		// whether repeated slow-follower callbacks stack concurrent shrink RPCs.
		n1.replica.Stop()
		var repErr error
		n1.replica, repErr = cluster.NewReplica(cluster.ReplicaConfig{
			ShardID:     1,
			NodeID:      "node-1",
			BootID:      "b1",
			Engine:      n1.eng,
			Clock:       clk,
			Transport:   mt.Client(n1.addr),
			Coordinator: coord,
			ResolveAddr: func(id string) string { return id + ":9000" },
			OnSlowFollower: func(peerID string, isHardTimeout bool, _ uint64) {
				if peerID == "node-2" && isHardTimeout {
					onSlowCount.Add(1)
				}
			},
			LeaderShrinkFunc: func(rctx context.Context, _ uint32, _ string, _, _ string, _, _ uint64) error {
				shrinkCalls.Add(1)
				cur := currentInFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				select {
				case shrinkStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseShrink:
				case <-rctx.Done():
				}
				currentInFlight.Add(-1)
				return nil
			},
		})
		require.NoError(t, repErr)
		mt.Register(n1.addr, n1.replica.HandleRPC)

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
				CandidateTerm:   row.Term,
				NewInSync:       []string{"node-1", "node-2"},
			})
			require.NoError(t, err)
		}
		require.NoError(t, n2.replica.ApplyTable(ctx, tbl))
		require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
		grantLease(n1.replica, clk, cluster.DefaultLeaseTTL)

		// Partition node-2 and issue a write so hard-timeout slow notifications
		// fire repeatedly across multiple 100ms cooldown windows while the first
		// LeaderShrinkFunc RPC remains blocked.
		mt.PartitionOneWay(n1.addr, n2.addr)
		wctx, wcancel := context.WithCancel(ctx)
		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			_, _ = extCreate(wctx, n1.eng, makeClusterCreateState(makeClusterRunID(7899), "shrink-dedup"))
		}()

		waitUntil(t, 5*time.Second, "first LeaderShrinkFunc call", func() bool {
			clk.Advance(50 * time.Millisecond)
			grantLease(n1.replica, clk, cluster.DefaultLeaseTTL)
			select {
			case <-shrinkStarted:
				return true
			default:
				return false
			}
		})

		// Advance clock past multiple 100ms slow-follower cooldown intervals so
		// Replicator fires handleSlowFollower multiple times while shrink #1 is
		// still in-flight.
		waitUntil(t, 5*time.Second, "multiple OnSlowFollower callbacks observed while shrink is blocked", func() bool {
			clk.Advance(120 * time.Millisecond)
			grantLease(n1.replica, clk, cluster.DefaultLeaseTTL)
			return onSlowCount.Load() >= 3
		})

		require.Equal(t, int32(1), shrinkCalls.Load(), "in-flight shrink RPC must not stack duplicate RPCs for the same peer")
		require.Equal(t, int32(1), maxInFlight.Load(), "at most one shrink RPC per peer may be in flight")

		close(releaseShrink)
		wcancel()
		n1.replica.Stop()
		<-writeDone
	})
}
