package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

// newHygieneReplica returns a run shard replica for node n1 on shard 1 that
// builds its engine like Node.mountShard.  it has no coordinator, so a
// promotion opens without a lease.
func newHygieneReplica(t *testing.T, clk *sim.SimClock, seed uint64, transport RPCTransport, tune ...func(*ReplicaConfig)) (*Replica, *engine.Engine) {
	t.Helper()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithPerShardLSN(true), wal.WithClock(clk))
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = walCoord.Close() })
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithSharedWAL(walCoord),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = eng.Close() })
	cfg := ReplicaConfig{
		ShardID:   1,
		Kind:      ShardKindRun,
		NodeID:    "n1",
		BootID:    "n1-boot-1",
		SelfAddr:  "n1:9000",
		Clock:     clk,
		WALCoord:  walCoord,
		Transport: transport,
		Engine:    eng,
	}
	for _, fn := range tune {
		fn(&cfg)
	}
	rep, err := NewReplica(cfg)
	require.NoError(t, err)
	t.Cleanup(rep.Stop)
	return rep, eng
}

// hygieneTable returns a table with one run shard whose primary is primary.
func hygieneTable(version, term uint64, primary string, replicas, inSync []string) *Table {
	return &Table{
		Version:     version,
		RF:          len(replicas),
		RunShardIDs: []uint32{1},
		Shards: map[uint32]ShardRow{
			1: {
				ShardID:          1,
				Kind:             ShardKindRun,
				Epoch:            version,
				Term:             term,
				MinCommittedTerm: term,
				Primary:          primary,
				Replicas:         replicas,
				InSync:           inSync,
			},
		},
	}
}

// blockLoop stops the event loop of r inside a handler until the returned
// function runs.  events posted in between wait in the event channel.
func blockLoop(t *testing.T, r *Replica, term uint64) func() {
	t.Helper()
	doneCh := make(chan revokeDeposedReply)
	require.True(t, r.postEvent(evRevokeIfDeposed{
		tbl:    hygieneTable(0, term, r.nodeID, []string{r.nodeID}, []string{r.nodeID}),
		doneCh: doneCh,
	}))
	hygieneWaitWall(t, "the event loop takes the blocking event", func() bool { return len(r.evCh) == 0 })
	return func() { <-doneCh }
}

func hygieneWaitWall(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	wallLimit := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(wallLimit) {
			t.Fatalf("waited 20s of wall time for %s", desc)
		}
		time.Sleep(time.Millisecond)
	}
}

// a caller whose ctx ends before the event loop replies must not lose the
// work that the reply names.  the old replicator of a deposed primary must
// stop, and a replica that the table removes must stop.
func TestHygieneCancelledCallerStillFinishesLoopTransition(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_200_000, 0))
	rep, _ := newHygieneReplica(t, clk, 9701, nil)

	require.NoError(t, rep.ApplyTable(ctx, hygieneTable(1, 1, "n1", []string{"n1"}, []string{"n1"})))
	hygieneWaitWall(t, "n1 is primary", func() bool { return rep.Mode() == ModePrimary })
	oldRep := rep.Replicator()
	require.NotNil(t, oldRep)

	// a table that deposes n1.  the caller gives up before the reply.
	unblock := blockLoop(t, rep, 1)
	applyCtx, cancel := context.WithCancel(ctx)
	applyErr := make(chan error, 1)
	go func() {
		applyErr <- rep.ApplyTable(applyCtx, hygieneTable(2, 2, "n2", []string{"n1", "n2"}, []string{"n2"}))
	}()
	hygieneWaitWall(t, "the deposing table waits in the event channel", func() bool { return len(rep.evCh) > 0 })
	cancel()
	require.ErrorIs(t, <-applyErr, context.Canceled)
	unblock()
	hygieneWaitWall(t, "the deposed primary stops its old replicator", func() bool { return oldRep.stopped.Load() })
	require.Equal(t, ModeFollower, rep.Mode())

	// a table that removes n1.  the caller gives up before the reply.
	unblock = blockLoop(t, rep, 2)
	applyCtx, cancel = context.WithCancel(ctx)
	go func() {
		applyErr <- rep.ApplyTable(applyCtx, hygieneTable(3, 2, "n2", []string{"n2"}, []string{"n2"}))
	}()
	hygieneWaitWall(t, "the removing table waits in the event channel", func() bool { return len(rep.evCh) > 0 })
	cancel()
	require.ErrorIs(t, <-applyErr, context.Canceled)
	unblock()
	hygieneWaitWall(t, "the removed replica stops", func() bool { return rep.Mode() == ModeStopped })
}

// a catchup whose ctx ends after the event loop accepted its begin event
// must still end the catchup on the loop.  otherwise catchupStarting stays
// set, and the replica refuses every batch and every later catchup.
func TestHygieneCancelledCatchupBeginDoesNotWedge(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_300_000, 0))
	mt := NewMemTransport(clk)
	rep, _ := newHygieneReplica(t, clk, 9711, mt.Client("n1:9000"))

	unblock := blockLoop(t, rep, 0)
	catchupCtx, cancel := context.WithCancel(ctx)
	catchupErr := make(chan error, 1)
	go func() {
		catchupErr <- rep.RunCatchup(catchupCtx, "n2:9000", sim.NewSimFS(sim.NewRand(9712)))
	}()
	hygieneWaitWall(t, "the catchup begin event waits in the event channel", func() bool { return len(rep.evCh) > 0 })
	cancel()
	// the begin event can reach the loop after the cancel.
	time.Sleep(20 * time.Millisecond)
	unblock()
	select {
	case err := <-catchupErr:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(20 * time.Second):
		t.Fatal("the cancelled catchup did not return")
	}
	hygieneWaitWall(t, "the loop ends the cancelled catchup", func() bool {
		ps := rep.primarySnap.Load()
		return ps != nil && !ps.catchupStarting
	})
	// a later catchup can begin.
	beginCh := make(chan catchupBeginReply, 1)
	doneCh := make(chan struct{})
	require.True(t, rep.postEvent(evCatchupBegin{
		cancel:  func() {},
		doneCh:  doneCh,
		replyCh: beginCh,
	}))
	require.NoError(t, (<-beginCh).err)
	finCh := make(chan error, 1)
	require.True(t, rep.postEvent(evCatchupFinish{
		doneCh:  doneCh,
		replyCh: finCh,
	}))
	require.NoError(t, <-finCh)
}

// a deposition cancels a promotion task that already confirmed its term
// barrier.  the task must not leave its replicator in the store hooks, or the
// follower routes slab reclaim and commit waits through a stopped replicator.
func TestHygieneDeposedPromotionLeavesNoHooks(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_500_000, 0))
	entered := make(chan struct{})
	release := make(chan struct{})
	reclaimer := NewDeferredReclaimer()
	rep, _ := newHygieneReplica(t, clk, 9721, nil, func(cfg *ReplicaConfig) {
		cfg.DeferredReclaimer = reclaimer
		cfg.ProposeFunc = func(_ context.Context, cmd Command) (*Table, error) {
			if cmd.Type == CmdConfirmTermBarrier && cmd.Term == 1 {
				close(entered)
				<-release
				return nil, nil
			}
			return nil, ErrNotLeader
		}
	})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	tbl := hygieneTable(1, 1, "n1", []string{"n1"}, []string{"n1"})
	row := tbl.Shards[1]
	row.MinCommittedTerm = 0
	tbl.Shards[1] = row
	applyErr := make(chan error, 1)
	go func() { applyErr <- rep.ApplyTable(ctx, tbl) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the promotion did not reach its confirm")
	}

	require.NoError(t, rep.ApplyTable(ctx, hygieneTable(2, 2, "n2", []string{"n1", "n2"}, []string{"n2"})))
	require.Error(t, <-applyErr)
	require.Equal(t, ModeFollower, rep.Mode())
	close(release)
	require.True(t, rep.waitDeposedTask(ctx))

	reclaimer.mu.RLock()
	hooked := reclaimer.rep
	reclaimer.mu.RUnlock()
	require.Nil(t, hooked, "the deposed promotion installed its replicator")
}

// a deposition cancels a promotion task that still runs.  the store stays
// fenced until the task posts its completion, whatever event asks the loop to
// unfence the follower.  the batch path asks through unfenceFollowerOnLoop.
func TestHygieneFollowerStaysFencedWhileCancelledTaskRuns(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_600_000, 0))
	entered := make(chan struct{})
	release := make(chan struct{})
	rep, eng := newHygieneReplica(t, clk, 9731, nil, func(cfg *ReplicaConfig) {
		cfg.ProposeFunc = func(pctx context.Context, cmd Command) (*Table, error) {
			if cmd.Type == CmdConfirmTermBarrier && cmd.Term == 1 {
				close(entered)
				<-release
				return nil, pctx.Err()
			}
			return nil, ErrNotLeader
		}
	})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	tbl := hygieneTable(1, 1, "n1", []string{"n1"}, []string{"n1"})
	row := tbl.Shards[1]
	row.MinCommittedTerm = 0
	tbl.Shards[1] = row
	applyErr := make(chan error, 1)
	go func() { applyErr <- rep.ApplyTable(ctx, tbl) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the promotion did not reach its confirm")
	}
	require.NoError(t, rep.ApplyTable(ctx, hygieneTable(2, 2, "n2", []string{"n1", "n2"}, []string{"n2"})))
	require.Error(t, <-applyErr)
	require.True(t, eng.IsFenced())

	rep.unfenceFollowerOnLoop(ctx)
	require.NoError(t, rep.RecoverFromDeposition(ctx, "", nil))
	require.True(t, eng.IsFenced(), "the follower was unfenced while the cancelled promotion task ran")

	close(release)
	require.True(t, rep.waitDeposedTask(ctx))
	rep.unfenceFollowerOnLoop(ctx)
	require.False(t, eng.IsFenced(), "the follower stays fenced after the task ended")
}

// a table that waits in the task slot must not be dropped by an older table
// that arrives later.  the older table would depose the node or leave it
// without the promotion that the newer table asks for.
func TestHygieneOlderTableDoesNotDropQueuedTable(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_800_000, 0))
	entered := make(chan struct{})
	release := make(chan struct{})
	rep, _ := newHygieneReplica(t, clk, 9741, nil, func(cfg *ReplicaConfig) {
		cfg.ProposeFunc = func(_ context.Context, cmd Command) (*Table, error) {
			if cmd.Type == CmdConfirmTermBarrier && cmd.Term == 1 {
				close(entered)
				<-release
				return nil, ErrTermStale
			}
			return nil, ErrNotLeader
		}
	})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	tbl1 := hygieneTable(1, 1, "n1", []string{"n1"}, []string{"n1"})
	row := tbl1.Shards[1]
	row.MinCommittedTerm = 0
	tbl1.Shards[1] = row
	first := make(chan error, 1)
	go func() { first <- rep.ApplyTable(ctx, tbl1) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the promotion did not reach its confirm")
	}

	// version 3 elects n1 again and waits in the task slot.
	third := make(chan error, 1)
	go func() { third <- rep.ApplyTable(ctx, hygieneTable(3, 3, "n1", []string{"n1"}, []string{"n1"})) }()
	require.ErrorIs(t, <-first, ErrTermStale)
	// version 2 arrives late.
	require.NoError(t, rep.ApplyTable(ctx, hygieneTable(2, 2, "n2", []string{"n1", "n2"}, []string{"n2"})))
	close(release)
	select {
	case err := <-third:
		require.NoError(t, err, "the late table dropped the queued table")
	case <-time.After(10 * time.Second):
		t.Fatal("the queued table did not run")
	}
	hygieneWaitWall(t, "n1 is primary at term 3", func() bool {
		return rep.Mode() == ModePrimary && rep.CurrentTerm() == 3
	})
}

// a report reply can carry a table that lags the table that waits in the
// task slot.  a revoke with that older table must not drop the newer table
// or depose the node that the newer table elects.
func TestHygieneRevokeWithOlderTableKeepsQueuedTable(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_100_000, 0))
	entered := make(chan struct{})
	release := make(chan struct{})
	rep, _ := newHygieneReplica(t, clk, 9751, nil, func(cfg *ReplicaConfig) {
		cfg.ProposeFunc = func(_ context.Context, cmd Command) (*Table, error) {
			if cmd.Type == CmdConfirmTermBarrier && cmd.Term == 1 {
				close(entered)
				<-release
				return nil, ErrTermStale
			}
			return nil, ErrNotLeader
		}
	})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	tbl1 := hygieneTable(1, 1, "n1", []string{"n1"}, []string{"n1"})
	row := tbl1.Shards[1]
	row.MinCommittedTerm = 0
	tbl1.Shards[1] = row
	first := make(chan error, 1)
	go func() { first <- rep.ApplyTable(ctx, tbl1) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the promotion did not reach its confirm")
	}
	third := make(chan error, 1)
	go func() { third <- rep.ApplyTable(ctx, hygieneTable(3, 3, "n1", []string{"n1"}, []string{"n1"})) }()
	require.ErrorIs(t, <-first, ErrTermStale)

	require.False(t, rep.RevokeIfDeposedBy(hygieneTable(2, 2, "n2", []string{"n1", "n2"}, []string{"n2"})))
	close(release)
	select {
	case err := <-third:
		require.NoError(t, err, "the revoke with an older table dropped the queued table")
	case <-time.After(10 * time.Second):
		t.Fatal("the queued table did not run")
	}
	hygieneWaitWall(t, "n1 is primary at term 3", func() bool {
		return rep.Mode() == ModePrimary && rep.CurrentTerm() == 3
	})
}
