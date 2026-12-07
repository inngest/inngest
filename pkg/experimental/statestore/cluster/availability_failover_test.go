package cluster_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// failoverPair has two replicas of run shard 1 on a sim clock.  p is the primary
// in tbl and f is the follower.
type failoverPair struct {
	clk   *sim.SimClock
	coord *transferTestCoord
	mt    *cluster.MemTransport
	p     *testReplicaNode
	f     *testReplicaNode
	tbl   *cluster.Table
	row   cluster.ShardRow
}

// newFailoverPair proposes CmdInit and applies the table to no replica.
func newFailoverPair(t *testing.T, seed uint64) *failoverPair {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))
	mem := cluster.NewMemCoordinator(clk)
	t.Cleanup(func() { _ = mem.Close() })
	coord := &transferTestCoord{MemCoordinator: mem}
	mt := cluster.NewMemTransport(clk)
	opts := testNodeOpts{ackTimeout: 30 * time.Second}
	n1 := newTestReplicaNode(t, "node-1", seed, clk, coord, mt, opts)
	t.Cleanup(n1.close)
	n2 := newTestReplicaNode(t, "node-2", seed+1, clk, coord, mt, opts)
	t.Cleanup(n2.close)
	tbl, err := mem.Propose(context.Background(), cluster.Command{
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
	if row.Primary == n2.id {
		p, f = n2, n1
	}
	return &failoverPair{
		clk:   clk,
		coord: coord,
		mt:    mt,
		p:     p,
		f:     f,
		tbl:   tbl,
		row:   row,
	}
}

// openFailoverPair returns a pair whose primary confirmed its term and is open.
func openFailoverPair(t *testing.T, seed uint64) *failoverPair {
	t.Helper()
	ctx := context.Background()
	c := newFailoverPair(t, seed)
	require.NoError(t, c.f.replica.ApplyTable(ctx, c.tbl))
	require.NoError(t, c.p.replica.ApplyTable(ctx, c.tbl))
	waitUntil(t, 3*time.Second, "the primary confirms its term and opens", func() bool {
		grantLease(c.p.replica, c.clk, cluster.DefaultLeaseTTL)
		cur, _ := c.coord.MemCoordinator.Table().Shard(1)
		return cur.MinCommittedTerm == cur.Term && c.p.replica.IsOpen()
	})
	c.tbl = c.coord.MemCoordinator.Table()
	c.row, _ = c.tbl.Shard(1)
	return c
}

// receivedReport is the report of n that the coordinator received at now.
func receivedReport(n *testReplicaNode, now time.Duration) cluster.NodeReportState {
	return cluster.NodeReportState{
		Report: cluster.NodeReport{
			NodeID: n.id,
			BootID: "b" + strings.TrimPrefix(n.id, "node-"),
			Shards: map[uint32]cluster.ShardReport{1: n.replica.BuildReport()},
		},
		ReceivedMono:     now,
		GrantedUntilMono: now + cluster.DefaultLeaseTTL,
	}
}

// one fsync error halts the node WAL, and every later write on the primary
// fails.  the primary must close and report open=false, so the controller
// elects the follower.  the follower must serve within the unhealthy timer
// (2 LeaseTTL) plus the lease wait of the new primary (LeaseTTL + MaxDrift).
func TestHaltedWALPrimaryFailsOver(t *testing.T) {
	ctx := context.Background()
	c := openFailoverPair(t, 15011)
	clk, p, f := c.clk, c.p, c.f

	p.walFS.InjectSyncError(errors.New("injected fdatasync EIO"), 1)
	_, err := extCreate(ctx, p.eng, makeClusterCreateState(makeClusterRunID(15012), "halt-1"))
	require.Error(t, err)
	require.True(t, p.walCoord.WAL().Halted(), "the node WAL halts after one fsync error")
	haltedAt := clk.MonoNow()

	ctrl := cluster.NewController(c.coord, cluster.ControllerConfig{Clock: clk})
	var cmds []cluster.Command
	for len(cmds) == 0 && clk.MonoNow()-haltedAt < 15*time.Second {
		clk.Advance(100 * time.Millisecond)
		// the report loop sends a lease renewal to every replica.
		grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
		grantLease(f.replica, clk, cluster.DefaultLeaseTTL)
		_, err := extCreate(ctx, p.eng, makeClusterCreateState(makeClusterRunID(uint64(15020)+uint64(clk.MonoNow())), "halt-n"))
		require.Error(t, err, "every write fails once the WAL halted")
		now := clk.MonoNow()
		reports := map[string]cluster.NodeReportState{
			p.id: receivedReport(p, now),
			f.id: receivedReport(f, now),
		}
		cmds = ctrl.PlanElect(ctx, c.coord.Table(), reports, now)
	}
	pr := p.replica.BuildReport()
	t.Logf("halted primary report: role=%s open=%v needsCatchup=%v term=%d", pr.Role, pr.Open, pr.NeedsCatchup, pr.Term)
	require.False(t, p.replica.IsOpen(), "the primary with a halted WAL stays open")
	require.NotEmpty(t, cmds, "the controller planned no election in 15s for a primary whose WAL halted")
	require.Equal(t, cluster.CmdElectPrimary, cmds[0].Type)
	require.Equal(t, f.id, cmds[0].NodeID)

	tbl, err := c.coord.Propose(ctx, cmds[0])
	require.NoError(t, err)
	require.NoError(t, p.replica.ApplyTable(ctx, tbl))
	require.NoError(t, f.replica.ApplyTable(ctx, tbl))
	budget := 2*cluster.DefaultLeaseTTL + cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + time.Second
	for !f.replica.IsOpen() && clk.MonoNow()-haltedAt < budget {
		clk.Advance(20 * time.Millisecond)
		grantLease(f.replica, clk, cluster.DefaultLeaseTTL)
		time.Sleep(time.Millisecond)
	}
	t.Logf("the follower serves %v after the WAL halt", clk.MonoNow()-haltedAt)
	require.True(t, f.replica.IsOpen(), "the follower is not the serving primary %v after the WAL halt: mode=%s", budget, f.replica.Mode())
	_, err = extCreate(ctx, f.eng, makeClusterCreateState(makeClusterRunID(15099), "after-failover"))
	require.NoError(t, err)
}

// an idempotency shard writes to the same node WAL.  its primary must close
// when that WAL halts.
func TestHaltedWALClosesIdemPrimary(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
		},
		RF:            1,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	require.NoError(t, err)
	shardID := tbl.IdemShardIDs[0]

	walFS := sim.NewSimFS(sim.NewRand(15101))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = walCoord.Close() }()
	store, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:        shardID,
		Clock:          clk,
		WALCoord:       walCoord,
		CommitTracking: true,
		StartFenced:    true,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	rep, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:     shardID,
		Kind:        cluster.ShardKindIdem,
		NodeID:      "n1",
		BootID:      "b1",
		SelfAddr:    "n1:9000",
		Clock:       clk,
		WALCoord:    walCoord,
		Coordinator: coord,
		IdemStore:   store,
	})
	require.NoError(t, err)
	defer rep.Stop()

	require.NoError(t, rep.ApplyTable(ctx, tbl))
	waitUntil(t, 3*time.Second, "the idem primary opens", func() bool {
		clk.Advance(10 * time.Millisecond)
		grantLease(rep, clk, cluster.DefaultLeaseTTL)
		return rep.IsOpen()
	})
	_, _, err = store.Claim(ctx, "acct", "k1", ulid.MustNew(1_766_200_000_001, nil), time.Hour)
	require.NoError(t, err)

	walFS.InjectSyncError(errors.New("injected fdatasync EIO"), 1)
	_, _, err = store.Claim(ctx, "acct", "k2", ulid.MustNew(1_766_200_000_002, nil), time.Hour)
	require.Error(t, err)
	require.True(t, w.Halted())

	clk.Advance(10 * time.Millisecond)
	grantLease(rep, clk, cluster.DefaultLeaseTTL)
	require.False(t, rep.IsOpen(), "the idem primary stays open after the node WAL halted")
	require.False(t, rep.BuildReport().Open)
}

// frozenLeaderServer accepts requests and never answers, like a frozen Raft
// leader whose TCP streams stay open.
func frozenLeaderServer(t *testing.T) string {
	t.Helper()
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	srv := tcp.New(tcp.Config{})
	t.Cleanup(func() { _ = srv.Close() })
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return 0, nil, ctx.Err()
	})
	require.NoError(t, err)
	return addr
}

// liveLeaderServer answers report, propose and watch requests from mem.
func liveLeaderServer(t *testing.T, mem *cluster.MemCoordinator) string {
	t.Helper()
	srv := tcp.New(tcp.Config{})
	t.Cleanup(func() { _ = srv.Close() })
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		switch msgID {
		case cluster.MsgReportReq:
			rep, err := cluster.DecodeReportReq(payload)
			if err != nil {
				return 0, nil, err
			}
			reply, rerr := mem.Report(ctx, rep)
			b, err := cluster.EncodeReportResp(reply, rerr)
			return cluster.MsgReportResp, b, err
		case cluster.MsgProposeReq:
			cmd, err := cluster.DecodeProposeReq(payload)
			if err != nil {
				return 0, nil, err
			}
			tbl, perr := mem.Propose(ctx, cmd)
			b, err := cluster.EncodeProposeResp(tbl, perr)
			return cluster.MsgProposeResp, b, err
		case cluster.MsgWatchTableReq:
			req, err := cluster.DecodeWatchTableReq(payload)
			if err != nil {
				return 0, nil, err
			}
			wctx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutMS)*time.Millisecond)
			defer cancel()
			tbl, werr := mem.Watch(wctx, req.AfterVersion)
			if werr != nil && wctx.Err() != nil {
				tbl, werr = mem.Table(), nil
			}
			b, err := cluster.EncodeWatchTableResp(tbl, "", werr)
			return cluster.MsgWatchTableResp, b, err
		}
		return 0, nil, errors.New("unexpected message")
	})
	require.NoError(t, err)
	return addr
}

// a non-voter node renews its leases through RemoteCoordinator.  the first
// address is a frozen Raft leader, which accepts the request and never
// answers.  the report must reach the live leader within LeaseTTL.  the
// propose of a confirm and the table watch must also move on to the live
// leader.  the TCP read timeout here is 3s, and it is 30s by default.
func TestRemoteReportReachesLiveLeaderWithinLeaseTTL(t *testing.T) {
	ctx := context.Background()
	mem := cluster.NewMemCoordinator(sys.NewRealClock())
	t.Cleanup(func() { _ = mem.Close() })
	_, err := mem.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-x", Addr: "node-x:9000", AZ: "az-a", BootID: "bx"},
		},
		RF:           1,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	deadAddr := frozenLeaderServer(t)
	liveAddr := liveLeaderServer(t, mem)

	readTimeout := 3 * time.Second
	newRC := func() *cluster.RemoteCoordinator {
		client := tcp.New(tcp.Config{ReadTimeout: readTimeout})
		t.Cleanup(func() { _ = client.Close() })
		rc, err := cluster.NewRemoteCoordinator(cluster.RemoteCoordinatorConfig{
			Transport: client,
			// the old leader comes first, as it does after a leader change.
			Seeds:        []string{deadAddr, liveAddr},
			WatchTimeout: 200 * time.Millisecond,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = rc.Close() })
		return rc
	}

	t.Run("report", func(t *testing.T) {
		rc := newRC()
		start := time.Now()
		_, err := rc.Report(ctx, cluster.NodeReport{NodeID: "node-x", BootID: "bx", SentMono: 1})
		elapsed := time.Since(start)
		t.Logf("Report returned err=%v after %v (LeaseTTL %v)", err, elapsed, cluster.DefaultLeaseTTL)
		require.NoError(t, err)
		require.Less(t, elapsed, cluster.DefaultLeaseTTL,
			"a lease renewal that takes longer than LeaseTTL renews nothing, and every primary on the node closes")
		require.Equal(t, liveAddr, rc.LeaderAddr(), "the renewal did not go through the live leader")
	})
	t.Run("propose", func(t *testing.T) {
		rc := newRC()
		row, _ := mem.Table().Node("node-x")
		start := time.Now()
		_, err := rc.Propose(ctx, cluster.Command{
			Type: cluster.CmdRegisterNode,
			Node: row,
		})
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.Less(t, elapsed, cluster.DefaultLeaseTTL, "the propose waited for the frozen leader")
	})
	t.Run("watch", func(t *testing.T) {
		rc := newRC()
		start := time.Now()
		tbl, err := rc.Watch(ctx, 0)
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.NotNil(t, tbl)
		require.Less(t, elapsed, cluster.DefaultLeaseTTL, "the watch waited for the frozen leader")
	})
}

// forwardingVoterCoord is a Raft voter that is not the leader.  it forwards every
// report and propose to leader, which never answers.
type forwardingVoterCoord struct {
	*cluster.MemCoordinator
	leader string
}

func (c *forwardingVoterCoord) Report(context.Context, cluster.NodeReport) (cluster.ReportReply, error) {
	return cluster.ReportReply{}, cluster.ErrNotLeader
}

func (c *forwardingVoterCoord) Propose(context.Context, cluster.Command) (*cluster.Table, error) {
	return nil, cluster.ErrNotLeader
}

func (c *forwardingVoterCoord) LeaderAddr() string { return c.leader }

// a voter forwards its report and its proposes to the Raft leader that it
// knows.  when that leader is frozen, SendReport must end so that the next
// report can reach the leader that Raft elects next.  the node is not yet
// registered, so SendReport also forwards CmdRegisterNode.
func TestVoterForwardToFrozenLeaderEnds(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_300_000, 0))
	mem := cluster.NewMemCoordinator(clk)
	t.Cleanup(func() { _ = mem.Close() })
	mt := cluster.NewMemTransport(clk)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	mt.Register("frozen:9000", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return 0, nil, context.Canceled
	})
	coord := &forwardingVoterCoord{
		MemCoordinator: mem,
		leader:         "frozen:9000",
	}
	n, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "n1",
		Addr:           "n1:9000",
		AZ:             "az-a",
		BootID:         "n1-b1",
		WALFS:          sim.NewSimFS(sim.NewRand(15301)),
		ShardFSFactory: makeSimShardFSFactory(15310),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("n1:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		_ = n.Close()
	})

	type result struct {
		err     error
		simTime time.Duration
	}
	done := make(chan result, 1)
	start := clk.MonoNow()
	stopClock := advanceClockInBackground(clk)
	defer stopClock()
	go func() {
		_, err := n.SendReport(context.Background())
		done <- result{
			err:     err,
			simTime: clk.MonoNow() - start,
		}
	}()
	select {
	case res := <-done:
		t.Logf("SendReport returned %v after %v of sim time", res.err, res.simTime)
		require.Error(t, res.err)
		require.Less(t, res.simTime, 2*cluster.DefaultLeaseTTL)
	case <-time.After(10 * time.Second):
		t.Fatalf("SendReport still waits for the frozen leader after %v of sim time", clk.MonoNow()-start)
	}
}

// the Raft leader loses leadership before the transfer commits, and the
// same-term confirm fails for longer than LeaseTTL.  the old primary must keep
// proposing the confirm until it commits, and then serve again.
func TestConfirmAbortRetriesPastLeaseTTL(t *testing.T) {
	ctx := context.Background()
	c := openFailoverPair(t, 15001)
	clk, coord, p, f, row := c.clk, c.coord, c.p, c.f, c.row

	var raftDown atomic.Bool
	raftDown.Store(true)
	var confirmAttempts atomic.Int32
	coord.setOnPropose(func(cmd cluster.Command) (bool, *cluster.Table, error) {
		if cmd.Type == cluster.CmdTransferPrimary {
			return true, nil, cluster.ErrNotLeader
		}
		if cmd.Type == cluster.CmdConfirmTermBarrier {
			confirmAttempts.Add(1)
			if raftDown.Load() {
				return true, nil, cluster.ErrNotLeader
			}
		}
		return false, nil, nil
	})

	err := p.replica.ExecuteTransferPrimary(ctx, f.id, row.Term)
	require.ErrorIs(t, err, cluster.ErrNotLeader)

	// the Raft outage lasts longer than LeaseTTL.
	outageEnd := clk.MonoNow() + 2*cluster.DefaultLeaseTTL
	for clk.MonoNow() < outageEnd {
		clk.Advance(20 * time.Millisecond)
		time.Sleep(time.Millisecond)
	}
	attemptsDuringOutage := confirmAttempts.Load()
	raftDown.Store(false)

	for i := 0; i < 250 && p.replica.Mode() != cluster.ModePrimary; i++ {
		clk.Advance(20 * time.Millisecond)
		time.Sleep(time.Millisecond)
	}

	cur, _ := coord.Table().Shard(1)
	t.Logf("attempts during outage=%d, after=%d mode=%v planned=%v table primary=%s term=%d epoch=%d (start epoch %d)",
		attemptsDuringOutage, confirmAttempts.Load(), p.replica.Mode(), p.replica.HasPlannedTransfer(0), cur.Primary, cur.Term, cur.Epoch, row.Epoch)
	require.Equal(t, p.id, cur.Primary, "the table still names the old primary")
	require.Equal(t, row.Term, cur.Term)
	require.Greater(t, confirmAttempts.Load(), attemptsDuringOutage,
		"no confirm after the coordinator recovered.  the old primary stays fenced and the shard has no serving primary")
	require.Equal(t, cluster.ModePrimary, p.replica.Mode())
	require.False(t, p.replica.HasPlannedTransfer(0))
	waitUntil(t, 2*time.Second, "the restored primary opens", func() bool {
		clk.Advance(10 * time.Millisecond)
		grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
		return p.replica.IsOpen()
	})
}

// the confirm of an aborted transfer retries while Raft is down.  Stop and a
// table that elects another primary must each end the retries.
func TestConfirmAbortRetryEndsOnStopAndDeposition(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, seed uint64) (*failoverPair, *atomic.Int32) {
		c := openFailoverPair(t, seed)
		var attempts atomic.Int32
		c.coord.setOnPropose(func(cmd cluster.Command) (bool, *cluster.Table, error) {
			switch cmd.Type {
			case cluster.CmdTransferPrimary:
				return true, nil, cluster.ErrNotLeader
			case cluster.CmdConfirmTermBarrier:
				attempts.Add(1)
				return true, nil, cluster.ErrNotLeader
			}
			return false, nil, nil
		})
		err := c.p.replica.ExecuteTransferPrimary(ctx, c.f.id, c.row.Term)
		require.ErrorIs(t, err, cluster.ErrNotLeader)
		for i := 0; i < 50; i++ {
			c.clk.Advance(20 * time.Millisecond)
			time.Sleep(time.Millisecond)
		}
		require.Greater(t, attempts.Load(), int32(1), "the confirm does not retry")
		return c, &attempts
	}

	t.Run("stop", func(t *testing.T) {
		c, _ := setup(t, 15201)
		stopped := make(chan struct{})
		go func() {
			c.p.replica.Stop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Fatal("Stop waits for the confirm retry")
		}
	})
	t.Run("deposition", func(t *testing.T) {
		c, attempts := setup(t, 15211)
		cur, _ := c.coord.MemCoordinator.Table().Shard(1)
		tbl, err := c.coord.MemCoordinator.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   cur.Epoch,
			ExpectedTerm:    cur.Term,
			NodeID:          c.f.id,
			CandidateBootID: "b" + strings.TrimPrefix(c.f.id, "node-"),
			NewInSync:       []string{c.f.id},
			Force:           true,
		})
		require.NoError(t, err)
		require.NoError(t, c.p.replica.ApplyTable(ctx, tbl))
		require.Equal(t, cluster.ModeFollower, c.p.replica.Mode())
		require.False(t, c.p.replica.HasPlannedTransfer(0))
		// one attempt can still be in flight when the table arrives.
		for i := 0; i < 10; i++ {
			c.clk.Advance(20 * time.Millisecond)
			time.Sleep(time.Millisecond)
		}
		after := attempts.Load()
		for i := 0; i < 100; i++ {
			c.clk.Advance(20 * time.Millisecond)
			time.Sleep(time.Millisecond)
		}
		require.Equal(t, after, attempts.Load(), "the deposed node keeps proposing the confirm")
	})
}

// a transfer RPC from another node has no deadline.  a follower that never
// acks must not keep the primary closed.  the flush must stop after LeaseTTL,
// the transfer must abort, and the primary must open on its next lease.
func TestTransferFlushToSilentFollowerAborts(t *testing.T) {
	ctx := context.Background()
	c := openFailoverPair(t, 15401)
	clk, p, f, row := c.clk, c.p, c.f, c.row

	// the follower keeps its connection and never answers.
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	c.mt.Register(f.addr, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return 0, nil, context.Canceled
	})
	writeCtx, cancelWrite := context.WithCancel(ctx)
	t.Cleanup(cancelWrite)
	go func() {
		_, _ = extCreate(writeCtx, p.eng, makeClusterCreateState(makeClusterRunID(15402), "silent-follower"))
	}()
	waitUntil(t, 2*time.Second, "a write stages and does not commit", func() bool {
		_, _, staged, _ := p.eng.WALState()
		return staged > p.eng.CommittedLSN()
	})

	done := make(chan error, 1)
	go func() {
		done <- p.replica.ExecuteTransferPrimary(context.Background(), f.id, row.Term)
	}()
	start := clk.MonoNow()
	var transferErr error
	returned := false
	for !returned && clk.MonoNow()-start < 4*time.Second {
		select {
		case transferErr = <-done:
			returned = true
		default:
			clk.Advance(20 * time.Millisecond)
			time.Sleep(time.Millisecond)
		}
	}
	require.True(t, returned, "the transfer still waits for a follower that never acks after %v", clk.MonoNow()-start)
	t.Logf("the transfer returned %v after %v", transferErr, clk.MonoNow()-start)
	require.Error(t, transferErr)
	require.False(t, p.replica.HasPlannedTransfer(0))
	require.Equal(t, cluster.ModePrimary, p.replica.Mode())
	waitUntil(t, 2*time.Second, "the primary opens on its next lease", func() bool {
		clk.Advance(10 * time.Millisecond)
		grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
		return p.replica.IsOpen()
	})
}

// a sync promotion gets a transient confirm error and retries the confirm.  a
// table change on another row must not restart the promotion or revoke its
// lease.
func TestConfirmRetryPromotionSurvivesUnrelatedTableChange(t *testing.T) {
	ctx := context.Background()
	c := newFailoverPair(t, 15501)
	clk, coord, p, f := c.clk, c.coord, c.p, c.f

	var raftDown atomic.Bool
	raftDown.Store(true)
	coord.setOnPropose(func(cmd cluster.Command) (bool, *cluster.Table, error) {
		if cmd.Type == cluster.CmdConfirmTermBarrier && raftDown.Load() {
			return true, nil, cluster.ErrNotLeader
		}
		return false, nil, nil
	})
	require.NoError(t, f.replica.ApplyTable(ctx, c.tbl))
	require.Error(t, p.replica.ApplyTable(ctx, c.tbl), "the first confirm fails")
	require.Equal(t, cluster.ModeInit, p.replica.Mode())
	grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
	require.True(t, p.replica.Lease().Valid(clk.MonoNow()))
	rep := p.replica.Replicator()
	require.NotNil(t, rep)

	// a node registers again.  the table version goes up and shard 1 stays.
	nodeRow, ok := c.tbl.Node(f.id)
	require.True(t, ok)
	bumped, err := coord.MemCoordinator.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: nodeRow,
	})
	require.NoError(t, err)
	require.Greater(t, bumped.Version, c.tbl.Version)
	brow, _ := bumped.Shard(1)
	require.Equal(t, c.row.Epoch, brow.Epoch)
	require.Equal(t, c.row.Term, brow.Term)

	applied := make(chan error, 1)
	go func() { applied <- p.replica.ApplyTable(ctx, bumped) }()
	var applyErr error
	select {
	case applyErr = <-applied:
	case <-time.After(10 * time.Second):
		t.Fatal("ApplyTable of an unrelated table change waits for a new promotion")
	}
	require.True(t, p.replica.Lease().Valid(clk.MonoNow()), "the table change revoked the lease of the promotion (apply err %v)", applyErr)
	require.Same(t, rep, p.replica.Replicator(), "the table change restarted the promotion")
	require.NoError(t, applyErr)

	raftDown.Store(false)
	waitUntil(t, 3*time.Second, "the promotion confirms and opens", func() bool {
		clk.Advance(10 * time.Millisecond)
		grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
		return p.replica.IsOpen()
	})
	require.Equal(t, cluster.ModePrimary, p.replica.Mode())
}
