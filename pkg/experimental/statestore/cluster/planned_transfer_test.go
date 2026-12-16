package cluster_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// transferTestCoord lets a test change what one proposal returns and pin the
// cached table.  every other call goes to the MemCoordinator.
type transferTestCoord struct {
	*cluster.MemCoordinator
	mu        sync.Mutex
	onPropose func(cmd cluster.Command) (handled bool, tbl *cluster.Table, err error)
	stale     atomic.Pointer[cluster.Table]
}

func (c *transferTestCoord) setOnPropose(fn func(cmd cluster.Command) (bool, *cluster.Table, error)) {
	c.mu.Lock()
	c.onPropose = fn
	c.mu.Unlock()
}

func (c *transferTestCoord) Propose(ctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
	c.mu.Lock()
	fn := c.onPropose
	c.mu.Unlock()
	if fn != nil {
		if handled, tbl, err := fn(cmd); handled {
			return tbl, err
		}
	}
	return c.MemCoordinator.Propose(ctx, cmd)
}

func (c *transferTestCoord) Table() *cluster.Table {
	if tbl := c.stale.Load(); tbl != nil {
		return tbl
	}
	return c.MemCoordinator.Table()
}

// newTransferPair starts a primary P and a follower F for shard 1.  P has
// confirmed its term barrier, has a lease and has one committed run.
func newTransferPair(t *testing.T, seed uint64) (*sim.SimClock, *transferTestCoord, *testReplicaNode, *testReplicaNode, cluster.ShardRow) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))
	mem := cluster.NewMemCoordinator(clk)
	t.Cleanup(func() { _ = mem.Close() })
	coord := &transferTestCoord{MemCoordinator: mem}
	mt := cluster.NewMemTransport(clk)
	opts := testNodeOpts{
		ackTimeout: 30 * time.Second,
	}
	n1 := newTestReplicaNode(t, "node-1", seed, clk, coord, mt, opts)
	t.Cleanup(n1.close)
	n2 := newTestReplicaNode(t, "node-2", seed+1, clk, coord, mt, opts)
	t.Cleanup(n2.close)

	tbl, err := mem.Propose(ctx, cluster.Command{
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
	require.NoError(t, f.replica.ApplyTable(ctx, tbl))
	require.NoError(t, p.replica.ApplyTable(ctx, tbl))
	waitUntil(t, 3*time.Second, "P confirms its term barrier and opens", func() bool {
		grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
		cur, _ := mem.Table().Shard(1)
		return cur.MinCommittedTerm == cur.Term && p.replica.IsOpen()
	})
	_, err = extCreate(ctx, p.eng, makeClusterCreateState(makeClusterRunID(seed), "transfer-run"))
	require.NoError(t, err)
	row, _ = mem.Table().Shard(1)
	return clk, coord, p, f, row
}

// advanceClockInBackground moves clk forward in the background until the returned
// function runs.
func advanceClockInBackground(clk *sim.SimClock) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			clk.Advance(time.Millisecond)
			time.Sleep(100 * time.Microsecond)
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// a CmdTransferPrimary that arrives after the old primary restored itself
// must not apply.  the restore increments the shard epoch through a same-term
// CmdConfirmTermBarrier.  a copy that arrives after the transfer committed
// reports the new term.
func TestTableRejectsDelayedTransferCopy(t *testing.T) {
	tbl, err := cluster.NewTable().Apply(cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	shardID := tbl.RunShardIDs[0]
	row, _ := tbl.Shard(shardID)
	boots := map[string]string{
		"n1": "b1",
		"n2": "b2",
	}
	primary := row.Primary
	target := "n1"
	if primary == "n1" {
		target = "n2"
	}
	confirm := func(tb *cluster.Table) *cluster.Table {
		t.Helper()
		sr, _ := tb.Shard(shardID)
		next, err := tb.Apply(cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        shardID,
			ExpectedEpoch:  sr.Epoch,
			ExpectedTerm:   sr.Term,
			Term:           sr.Term,
			NodeID:         primary,
			ProposerNodeID: primary,
			ProposerBootID: boots[primary],
		})
		require.NoError(t, err)
		return next
	}
	setDrain := func(tb *cluster.Table, drain bool) *cluster.Table {
		t.Helper()
		next, err := tb.Apply(cluster.Command{
			Type:   cluster.CmdSetNodeDegraded,
			NodeID: target,
			Drain:  &drain,
		})
		require.NoError(t, err)
		return next
	}

	tbl = confirm(tbl)
	row, _ = tbl.Shard(shardID)
	transfer := cluster.Command{
		Type:            cluster.CmdTransferPrimary,
		ShardID:         shardID,
		ExpectedEpoch:   row.Epoch,
		ExpectedTerm:    row.Term,
		FromNode:        primary,
		ToNode:          target,
		ProposerNodeID:  primary,
		ProposerBootID:  boots[primary],
		CandidateBootID: boots[target],
	}

	// copy B is rejected while the target drains.  a drain does not change
	// the shard epoch.
	drained := setDrain(tbl, true)
	_, err = drained.Apply(transfer)
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// the old primary confirms its term before it restores, and the drain
	// ends.  copy A then arrives late.
	undrained := setDrain(confirm(drained), false)
	_, err = undrained.Apply(transfer)
	require.ErrorIs(t, err, cluster.ErrEpochMismatch, "a delayed transfer copy applied after the restore")
	sr, _ := undrained.Shard(shardID)
	require.Equal(t, primary, sr.Primary)

	// a duplicate copy after the transfer committed reports the new term.
	moved, err := tbl.Apply(transfer)
	require.NoError(t, err)
	_, err = moved.Apply(transfer)
	require.ErrorIs(t, err, cluster.ErrTermStale)
	require.NotErrorIs(t, err, cluster.ErrEpochMismatch)
}

// copy A of CmdTransferPrimary is delayed and copy B is rejected because the
// target drains.  the old primary restores.  copy A then arrives after the
// drain ends and must not make a second primary.
func TestDelayedTransferCopyCannotApplyAfterRestore(t *testing.T) {
	ctx := context.Background()
	_, coord, p, f, row := newTransferPair(t, 9401)
	drain := true
	_, err := coord.MemCoordinator.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: f.id,
		Drain:  &drain,
	})
	require.NoError(t, err)

	var delayed atomic.Pointer[cluster.Command]
	coord.setOnPropose(func(cmd cluster.Command) (bool, *cluster.Table, error) {
		if cmd.Type == cluster.CmdTransferPrimary {
			c := cmd
			delayed.CompareAndSwap(nil, &c)
		}
		return false, nil, nil
	})
	err = p.replica.ExecuteTransferPrimary(ctx, f.id, row.Term)
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	require.Equal(t, cluster.ModePrimary, p.replica.Mode(), "the old primary did not restore after the table confirmed it")
	require.NotNil(t, delayed.Load())

	drain = false
	_, err = coord.MemCoordinator.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: f.id,
		Drain:  &drain,
	})
	require.NoError(t, err)
	_, err = coord.MemCoordinator.Propose(ctx, *delayed.Load())
	require.Error(t, err, "the delayed CmdTransferPrimary applied after the old primary restored")
	require.ErrorIs(t, err, cluster.ErrEpochMismatch)
	cur, _ := coord.Table().Shard(1)
	require.Equal(t, p.id, cur.Primary)
	require.Equal(t, row.Term, cur.Term)
}

// the first CmdTransferPrimary copy commits but its reply is lost.  the
// resent copy reports an epoch mismatch while the cached table still shows
// the old row.  the old primary must not restore at the old term.
func TestNoRestoreAfterTransferAlreadyApplied(t *testing.T) {
	ctx := context.Background()
	clk, coord, p, f, row := newTransferPair(t, 9411)
	before := coord.MemCoordinator.Table()
	var applied atomic.Bool
	coord.setOnPropose(func(cmd cluster.Command) (bool, *cluster.Table, error) {
		if cmd.Type != cluster.CmdTransferPrimary || !applied.CompareAndSwap(false, true) {
			return false, nil, nil
		}
		if _, err := coord.MemCoordinator.Propose(context.Background(), cmd); err != nil {
			return true, nil, err
		}
		coord.stale.Store(before)
		return true, nil, fmt.Errorf("%w: resent copy", cluster.ErrEpochMismatch)
	})

	stop := advanceClockInBackground(clk)
	err := p.replica.ExecuteTransferPrimary(ctx, f.id, row.Term)
	stop()
	require.Error(t, err)
	require.True(t, applied.Load())
	require.NotEqual(t, cluster.ModePrimary, p.replica.Mode(), "the old primary restored at term %d after the table moved on", row.Term)
	require.Equal(t, row.Term, p.replica.CurrentTerm())

	coord.stale.Store(nil)
	cur := coord.Table()
	sr, _ := cur.Shard(1)
	require.Equal(t, f.id, sr.Primary)
	require.Equal(t, row.Term+1, sr.Term)
	require.NoError(t, p.replica.ApplyTable(ctx, cur))
	require.Equal(t, cluster.ModeFollower, p.replica.Mode())
}

// an ambiguous CmdTransferPrimary result goes to the table.  the table
// confirms the old primary at its term, so it restores and opens on the
// next lease grant.
func TestAmbiguousTransferProposeRestoresPrimary(t *testing.T) {
	ctx := context.Background()
	clk, coord, p, f, row := newTransferPair(t, 9421)
	coord.setOnPropose(func(cmd cluster.Command) (bool, *cluster.Table, error) {
		if cmd.Type == cluster.CmdTransferPrimary {
			return true, nil, cluster.ErrNotLeader
		}
		return false, nil, nil
	})

	err := p.replica.ExecuteTransferPrimary(ctx, f.id, row.Term)
	require.ErrorIs(t, err, cluster.ErrNotLeader)
	require.Equal(t, cluster.ModePrimary, p.replica.Mode(), "the old primary stays closed after an ambiguous transfer propose")
	cur, _ := coord.Table().Shard(1)
	require.Equal(t, p.id, cur.Primary)
	require.Equal(t, row.Term, cur.Term)
	require.Greater(t, cur.Epoch, row.Epoch)

	clk.Advance(time.Millisecond)
	grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
	require.True(t, p.replica.IsOpen())
}

// an ISR shrink commits while a transfer waits in FlushPeers.  the shrink
// must reach the replicator, so the shard commits writes without the removed
// replica whether the transfer finishes or aborts.
func TestShrinkDuringTransferReachesReplicator(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	opts := testNodeOpts{
		ackTimeout: 10 * time.Second,
	}
	p := newTestReplicaNode(t, "node-1", 9431, clk, coord, mt, opts)
	defer p.close()
	f := newTestReplicaNode(t, "node-2", 9432, clk, coord, mt, opts)
	defer f.close()
	g := newTestReplicaNode(t, "node-3", 9433, clk, coord, mt, opts)
	defer g.close()
	nodes := map[string]*testReplicaNode{
		p.id: p,
		f.id: f,
		g.id: g,
	}

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: p.id, Addr: p.addr, AZ: "az-1", BootID: "b1"},
			{ID: f.id, Addr: f.addr, AZ: "az-2", BootID: "b2"},
			{ID: g.id, Addr: g.addr, AZ: "az-3", BootID: "b3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr, _ := tbl.Shard(1)
	require.Equal(t, p.id, sr.Primary)
	for _, n := range []*testReplicaNode{f, g, p} {
		grantLease(n.replica, clk, cluster.DefaultLeaseTTL)
		require.NoError(t, n.replica.ApplyTable(ctx, tbl))
	}
	waitUntil(t, 3*time.Second, "P confirms its term barrier and opens", func() bool {
		grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
		cur, _ := coord.Table().Shard(1)
		return cur.MinCommittedTerm == cur.Term && p.replica.IsOpen()
	})
	sr, _ = coord.Table().Shard(1)
	_, err = extCreate(ctx, p.eng, makeClusterCreateState(makeClusterRunID(9441), "k0"))
	require.NoError(t, err)

	// F stops acking.  W1 stays uncommitted, so FlushPeers waits for F.
	mt.Partition(p.addr, f.addr)
	w1 := make(chan error, 1)
	go func() {
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_, err := extCreate(c, p.eng, makeClusterCreateState(makeClusterRunID(9442), "k1"))
		w1 <- err
	}()
	waitUntil(t, 2*time.Second, "W1 staged", func() bool {
		_, _, staged, _ := p.eng.WALState()
		return staged > p.eng.CommittedLSN()
	})

	trCtx, trCancel := context.WithTimeout(ctx, 600*time.Millisecond)
	defer trCancel()
	trErr := make(chan error, 1)
	go func() { trErr <- p.replica.ExecuteTransferPrimary(trCtx, g.id, sr.Term) }()
	waitUntil(t, 2*time.Second, "transfer started", func() bool { return p.replica.HasPlannedTransfer(sr.Term) })

	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        1,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		ProposerNodeID: p.id,
		ProposerBootID: "b1",
		NodeID:         f.id,
	})
	require.NoError(t, err)
	require.NoError(t, p.replica.ApplyTable(ctx, tbl2))
	require.NoError(t, g.replica.ApplyTable(ctx, tbl2))
	t.Logf("transfer err=%v", <-trErr)
	t.Logf("W1 err=%v", <-w1)

	// a node applies a table version only once.  only a committed transfer
	// makes a new version here.
	cur := coord.Table()
	row, _ := cur.Shard(1)
	require.NotContains(t, row.InSync, f.id)
	if cur.Version > tbl2.Version {
		for _, id := range row.InSync {
			require.NoError(t, nodes[id].replica.ApplyTable(ctx, cur))
		}
	}
	prim := nodes[row.Primary]
	waitUntil(t, 3*time.Second, "the shard primary opens", func() bool {
		grantLease(prim.replica, clk, cluster.DefaultLeaseTTL)
		return prim.replica.IsOpen() && prim.replica.Mode() == cluster.ModePrimary
	})
	c2, cancel2 := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel2()
	_, err = extCreate(c2, prim.eng, makeClusterCreateState(makeClusterRunID(9443), "k2"))
	require.NoError(t, err, "a write on %s does not commit with InSync=%v", prim.id, row.InSync)
}

// a client write passed CheckPrimaryWrite on P, then a transfer made P a
// follower.  the write reaches the follower engine and must not stage.
func TestStaleWriteDoesNotStageOnFollower(t *testing.T) {
	ctx := context.Background()
	clk, coord, p, f, row := newTransferPair(t, 9451)
	id := makeClusterRunID(9451)
	_, err := extSvc(p.eng).SaveStep(ctx, id, "s1", []byte(`"v1"`))
	require.NoError(t, err)
	require.NoError(t, p.replica.CheckPrimaryWrite())

	require.NoError(t, p.replica.ExecuteTransferPrimary(ctx, f.id, row.Term))
	tbl := coord.Table()
	require.NoError(t, p.replica.ApplyTable(ctx, tbl))
	require.NoError(t, f.replica.ApplyTable(ctx, tbl))
	waitUntil(t, 3*time.Second, "F primary", func() bool { return f.replica.Mode() == cluster.ModePrimary })
	require.Equal(t, cluster.ModeFollower, p.replica.Mode())
	// F replicates its term barrier to P in the background.  the WAL of P
	// must contain it before staged0 is read, or the barrier changes
	// staged1 and the test fails without a stale write.
	waitUntil(t, 3*time.Second, "P has the term barrier of F", func() bool {
		// the idle heartbeat tells P that F has committed the barrier.
		clk.Advance(10 * time.Millisecond)
		_, _, fStaged, _ := f.eng.WALState()
		_, _, pStaged, _ := p.eng.WALState()
		return fStaged > 0 && pStaged == fStaged && p.eng.AppliedLSN() == pStaged
	})

	_, _, staged0, _ := p.eng.WALState()
	applied0 := p.eng.AppliedLSN()
	_, err = extSvc(p.eng).SaveStep(ctx, id, "stale", []byte(`"from-old-primary"`))
	require.ErrorIs(t, err, engine.ErrFenced)
	require.False(t, errors.Is(err, engine.ErrMutationOutcomeUnknown), "the stale write staged before it failed: %v", err)
	_, _, staged1, _ := p.eng.WALState()
	require.Equal(t, staged0, staged1, "the stale write staged into the follower WAL")
	require.Equal(t, applied0, p.eng.AppliedLSN())

	// the follower still applies the new primary's writes.
	grantLease(f.replica, clk, cluster.DefaultLeaseTTL)
	waitUntil(t, 3*time.Second, "F opens", func() bool {
		grantLease(f.replica, clk, cluster.DefaultLeaseTTL)
		return f.replica.IsOpen()
	})
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err = extSvc(f.eng).SaveStep(wctx, id, "s2", []byte(`"v2"`))
	require.NoError(t, err)
	require.False(t, p.replica.NeedsCatchup())
	require.False(t, p.replica.Follower().HasFatalDivergence())
}

// a follower of an idempotency shard refuses client claims.  only replicated
// records may change its entries and its WAL.
func TestIdemFollowerRefusesClaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_300_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
		},
		RF:            2,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	require.NoError(t, err)
	shardID := tbl.IdemShardIDs[0]
	row, _ := tbl.Shard(shardID)
	self, boot := "n1", "b1"
	if row.Primary == "n1" {
		self, boot = "n2", "b2"
	}

	w, err := wal.Open(sim.NewSimFS(sim.NewRand(9461)), wal.WithClock(clk), wal.WithPerShardLSN(true))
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
		NodeID:      self,
		BootID:      boot,
		SelfAddr:    self + ":9000",
		Clock:       clk,
		WALCoord:    walCoord,
		Coordinator: coord,
		IdemStore:   store,
	})
	require.NoError(t, err)
	defer rep.Stop()

	require.NoError(t, rep.ApplyTable(ctx, tbl))
	require.Equal(t, cluster.ModeFollower, rep.Mode())
	require.False(t, store.IsFenced(), "the follower store stays fenced, so this test checks nothing")

	_, _, staged0, _ := store.WALState()
	_, _, err = store.Claim(ctx, "acct", "key", ulid.MustNew(1_766_300_000_001, nil), time.Hour)
	require.ErrorIs(t, err, engine.ErrFenced)
	require.False(t, errors.Is(err, engine.ErrMutationOutcomeUnknown), "the claim staged before it failed: %v", err)
	_, _, staged1, _ := store.WALState()
	require.Equal(t, staged0, staged1, "a client claim staged into the follower WAL")
}

// a read waits for a commit, and the primary lease expires before the read
// returns.  a new primary can commit writes after that expiry, so the read
// must return ErrNotPrimary and not its data.
func TestReadRechecksLeaseAfterRead(t *testing.T) {
	ctx := context.Background()
	sc := newSimTestCluster(t, 1_766_500_000_000, 1, 0)
	tbl := sc.coord.Table()
	sid := tbl.RunShardIDs[0]
	row, _ := tbl.Shard(sid)
	var folID string
	for _, id := range row.InSync {
		if id != row.Primary {
			folID = id
		}
	}
	require.NotEmpty(t, folID)
	primAddr := row.Primary + ":9000"
	folAddr := folID + ":9000"
	rep := sc.nodes[row.Primary].Replica(sid)
	eng := rep.Engine()

	id := makeNowRunID(uint64(sc.clk.NowMS()), 7)
	created := make(chan error, 1)
	go func() {
		_, err := extCreate(ctx, eng, makeClusterCreateState(id, "read-run"))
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

	// s2 stages on the primary but does not commit while the follower is cut off.
	sc.mt.Partition(primAddr, folAddr)
	go func() { _, _ = extSvc(eng).SaveStep(ctx, id, "s2", []byte(`"v2"`)) }()
	waitUntil(t, 2*time.Second, "s2 staged", func() bool {
		_, _, staged, _ := eng.WALState()
		return staged > eng.CommittedLSN()
	})

	repl := rep.Replicator()
	require.NotNil(t, repl)
	entered := make(chan struct{})
	committed := make(chan struct{})
	resume := make(chan struct{})
	var enterOnce, commitOnce sync.Once
	eng.SetReadCommitWaiter(func(ctx context.Context, lsn uint64) error {
		enterOnce.Do(func() { close(entered) })
		err := repl.WaitCommitted(ctx, lsn)
		if err == nil {
			commitOnce.Do(func() { close(committed) })
			<-resume
		}
		return err
	})

	type readResult struct {
		steps map[string][]byte
		err   error
	}
	readDone := make(chan readResult, 1)
	go func() {
		respID, b, err := sc.mt.Client("reader").Call(ctx, primAddr, cluster.MsgLoadSteps, cluster.EncodeRunIDReq(cluster.RunIDReq{
			Header: cluster.ClientHeader{
				ShardID:      sid,
				Epoch:        row.Epoch,
				TableVersion: tbl.Version,
			},
			ID: id.RunID,
		}))
		if err != nil {
			readDone <- readResult{err: err}
			return
		}
		if respID != cluster.MsgLoadSteps {
			readDone <- readResult{err: fmt.Errorf("unexpected response id %d", respID)}
			return
		}
		steps, derr := cluster.DecodeByteMapResp(b)
		readDone <- readResult{
			steps: steps,
			err:   derr,
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the read did not wait for s2 to commit")
	}

	sc.mt.Heal(primAddr, folAddr)
	waitUntil(t, 5*time.Second, "s2 commits", func() bool {
		sc.clk.Advance(5 * time.Millisecond)
		sc.sendAllReports(ctx)
		select {
		case <-committed:
			return true
		default:
			return false
		}
	})

	// the lease expires while the read is between its commit wait and its
	// reply.  no report renews it.
	sc.coord.SetLeader(false)
	sc.clk.Advance(3 * cluster.DefaultLeaseTTL)
	close(resume)
	res := <-readDone
	sc.coord.SetLeader(true)
	require.ErrorIs(t, res.err, cluster.ErrNotPrimary, "the read returned data after the lease expired: %v", res.steps)
}

// a transient Raft leader change during confirmTransferAbort retries with
// clock backoff and restores the primary promptly instead of stalling until
// lease expiry failover.
func TestConfirmAbortRetriesTransientFailureAndRestores(t *testing.T) {
	ctx := context.Background()
	clk, coord, p, f, row := newTransferPair(t, 9471)
	startMono := clk.MonoNow()

	var confirmAttempts atomic.Int32
	coord.setOnPropose(func(cmd cluster.Command) (bool, *cluster.Table, error) {
		if cmd.Type == cluster.CmdTransferPrimary {
			return true, nil, cluster.ErrNotLeader
		}
		if cmd.Type == cluster.CmdConfirmTermBarrier {
			if confirmAttempts.Add(1) <= 2 {
				return true, nil, cluster.ErrNotLeader
			}
		}
		return false, nil, nil
	})

	stopClock := advanceClockInBackground(clk)
	err := p.replica.ExecuteTransferPrimary(ctx, f.id, row.Term)
	require.ErrorIs(t, err, cluster.ErrNotLeader)
	waitUntil(t, 5*time.Second, "primary restores after confirmTransferAbort retry", func() bool {
		return p.replica.Mode() == cluster.ModePrimary && !p.replica.HasPlannedTransfer(0)
	})
	stopClock()

	require.Equal(t, int32(3), confirmAttempts.Load(), "confirmTransferAbort should retry transient ErrNotLeader until it succeeds")
	require.Equal(t, cluster.ModePrimary, p.replica.Mode(), "primary must restore after confirmTransferAbort retry succeeds")
	require.False(t, p.replica.HasPlannedTransfer(0))
	require.Less(t, clk.MonoNow()-startMono, cluster.DefaultLeaseTTL, "restore must complete well before lease expiry")

	cur, _ := coord.Table().Shard(1)
	require.Equal(t, p.id, cur.Primary)
	require.Equal(t, row.Term, cur.Term)
	require.Greater(t, cur.Epoch, row.Epoch)

	clk.Advance(time.Millisecond)
	grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
	require.True(t, p.replica.IsOpen())
}

// an ambiguous lost reply on confirmTransferAbort whose CmdConfirmTermBarrier
// actually committed in the routing table is recognized on table refresh and
// restores the primary immediately without waiting for another proposal.
func TestConfirmAbortLostReplyRecognizesCommittedEpoch(t *testing.T) {
	ctx := context.Background()
	clk, coord, p, f, row := newTransferPair(t, 9475)

	var confirmAttempts atomic.Int32
	coord.setOnPropose(func(cmd cluster.Command) (bool, *cluster.Table, error) {
		if cmd.Type == cluster.CmdTransferPrimary {
			return true, nil, cluster.ErrNotLeader
		}
		if cmd.Type == cluster.CmdConfirmTermBarrier {
			if confirmAttempts.Add(1) == 1 {
				// Commit the barrier in the coordinator but simulate a lost reply.
				if _, err := coord.MemCoordinator.Propose(context.Background(), cmd); err != nil {
					return true, nil, err
				}
				return true, nil, cluster.ErrNotLeader
			}
		}
		return false, nil, nil
	})

	err := p.replica.ExecuteTransferPrimary(ctx, f.id, row.Term)
	require.ErrorIs(t, err, cluster.ErrNotLeader)
	require.Equal(t, int32(1), confirmAttempts.Load(), "confirmTransferAbort should recognize the already-committed epoch on refresh")
	require.Equal(t, cluster.ModePrimary, p.replica.Mode())
	require.False(t, p.replica.HasPlannedTransfer(0))

	cur, _ := coord.Table().Shard(1)
	require.Equal(t, p.id, cur.Primary)
	require.Equal(t, row.Term, cur.Term)
	require.Greater(t, cur.Epoch, row.Epoch)

	clk.Advance(time.Millisecond)
	grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
	require.True(t, p.replica.IsOpen())
}

// if the routing table deposes the relinquishing primary while
// confirmTransferAbort is retrying a transient error, it must stop retrying
// immediately and never restore the old primary.
func TestConfirmAbortStopsImmediatelyWhenDeposed(t *testing.T) {
	ctx := context.Background()
	clk, coord, p, f, row := newTransferPair(t, 9479)

	var confirmAttempts atomic.Int32
	coord.setOnPropose(func(cmd cluster.Command) (bool, *cluster.Table, error) {
		if cmd.Type == cluster.CmdTransferPrimary {
			return true, nil, cluster.ErrNotLeader
		}
		if cmd.Type == cluster.CmdConfirmTermBarrier {
			confirmAttempts.Add(1)
			return true, nil, cluster.ErrNotLeader
		}
		return false, nil, nil
	})

	// ExecuteTransferPrimary returns immediately once confirmTransferAbort
	// enters its background retry wait after the first transient failure.
	err := p.replica.ExecuteTransferPrimary(ctx, f.id, row.Term)
	require.ErrorIs(t, err, cluster.ErrNotLeader)
	require.Equal(t, int32(1), confirmAttempts.Load())

	// Elect f at Term+1 while confirmTransferAbort is waiting to retry.
	fNode, ok := coord.Table().Node(f.id)
	require.True(t, ok)
	curRow, _ := coord.Table().Shard(1)
	electedTbl, err := coord.MemCoordinator.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   curRow.Epoch,
		ExpectedTerm:    curRow.Term,
		NodeID:          f.id,
		CandidateBootID: fNode.BootID,
		CandidateTerm:   curRow.Term,
		NewInSync:       []string{f.id},
	})
	require.NoError(t, err)

	// Advance past several backoff intervals before delivering electedTbl:
	// the background confirmTransferAbort loop must detect deposition via the
	// coordinator table and stop without issuing another proposal.
	for range 5 {
		clk.Advance(100 * time.Millisecond)
		time.Sleep(5 * time.Millisecond)
	}
	require.Equal(t, int32(1), confirmAttempts.Load(), "confirmTransferAbort must stop immediately once deposed without further retries")
	require.NotEqual(t, cluster.ModePrimary, p.replica.Mode())
	require.False(t, p.replica.IsOpen())

	require.NoError(t, p.replica.ApplyTable(ctx, electedTbl))
	require.Equal(t, cluster.ModeFollower, p.replica.Mode())
	require.Equal(t, row.Term+1, p.replica.CurrentTerm())
}

// a WAL flush failure inside Fence during ExecuteTransferPrimary leaves the
// backing store fenced; the transfer must route through the fenced abort path
// rather than leaving the replica wedged in ModePrimary with a fenced store.
func TestTransferFenceFlushFailureDoesNotWedgePrimary(t *testing.T) {
	ctx := context.Background()
	_, _, p, f, row := newTransferPair(t, 9483)

	injectedErr := errors.New("injected wal sync failure during fence")
	p.walFS.InjectSyncError(injectedErr, 1)
	// Queue a pending WAL record on an unrelated shard so shard 1's FlushPeers
	// succeeds without flushing, forcing Fence() itself to hit the sync error.
	_, err := p.walCoord.WAL().AppendStaged(wal.Record{
		Type:    wal.RecTermBarrier,
		ShardID: 99,
		Term:    1,
		Payload: wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: 1}),
	}, false)
	require.NoError(t, err)

	err = p.replica.ExecuteTransferPrimary(ctx, f.id, row.Term)
	require.ErrorIs(t, err, injectedErr)
	require.True(t, p.eng.IsFenced())
	require.NotEqual(t, cluster.ModePrimary, p.replica.Mode(), "failed WAL flush inside Fence must not leave primary wedged in ModePrimary while fenced")
	require.False(t, p.replica.IsOpen())
}
