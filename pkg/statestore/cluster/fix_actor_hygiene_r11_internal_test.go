package cluster

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

// hygieneRaceReplica builds a run shard replica n1 on shard 1 with a small engine.
func hygieneRaceReplica(t *testing.T, clk *sim.SimClock, seed uint64, propose func(context.Context, Command) (*Table, error)) *Replica {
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
		engine.WithArenaBytes(1<<20),
		engine.WithMaxOverflowBytes(2<<20),
		engine.WithMaxRuns(64),
		engine.WithAuxMaxEntries(64),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = eng.Close() })
	rep, err := NewReplica(ReplicaConfig{
		ShardID:     1,
		Kind:        ShardKindRun,
		NodeID:      "n1",
		BootID:      "n1-boot-1",
		SelfAddr:    "n1:9000",
		Clock:       clk,
		WALCoord:    walCoord,
		Engine:      eng,
		ProposeFunc: propose,
	})
	require.NoError(t, err)
	t.Cleanup(rep.Stop)
	return rep
}

func hygieneRaceNodes() map[string]NodeRow {
	return map[string]NodeRow{
		"n1": {
			ID:     "n1",
			Addr:   "n1:9000",
			BootID: "n1-boot-1",
			Voter:  true,
		},
		"n2": {
			ID:     "n2",
			Addr:   "n2:9000",
			BootID: "n2-boot-1",
			Voter:  true,
		},
	}
}

// a deposition that publishes while a MsgReplBatch runs its checks must not
// let the batch reach Follower.HandleBatch while the cancelled promotion task
// still runs and can write to the store.  a hit is an ack that only
// Follower.HandleBatch builds while the promotion task is still blocked.
func TestHygieneBatchSeesDepositionWaitInOneSnapshot(t *testing.T) {
	const iterations = 400
	hits := 0
	for it := 0; it < iterations && hits == 0; it++ {
		hits += hygieneDepositionRaceOnce(t, uint64(13100+it), 2)
	}
	require.Zero(t, hits, "a MsgReplBatch reached Follower.HandleBatch while the cancelled promotion task still ran")
}

// the same race with batches of the new primary's term.  the first
// batch deposes the promoting replica through evHigherTermDepose.  a batch
// whose first load came before that deposition is then accepted (OK=true) and
// raises the follower term while the cancelled promotion task still runs.
func TestHygieneHigherTermBatchWaitsForCancelledPromotion(t *testing.T) {
	const iterations = 2000
	hits := 0
	for it := 0; it < iterations && hits == 0; it++ {
		hits += hygieneDepositionRaceOnce(t, uint64(13600+it), 3)
	}
	require.Zero(t, hits, "the follower accepted a batch while the cancelled promotion task still ran")
}

func hygieneDepositionRaceOnce(t *testing.T, seed uint64, batchTerm uint64) int {
	clk := sim.NewSimClock(time.Unix(1_768_500_000, 0))
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	rep := hygieneRaceReplica(t, clk, seed, func(_ context.Context, cmd Command) (*Table, error) {
		if cmd.Type == CmdConfirmTermBarrier {
			once.Do(func() { close(entered) })
			<-release
			return nil, ErrTermStale
		}
		return nil, errors.New("unexpected")
	})
	defer close(release)

	tbl := hygieneTable(1, 2, "n1", []string{"n1", "n2"}, []string{"n1"})
	sr := tbl.Shards[1]
	sr.MinCommittedTerm = 1
	tbl.Shards[1] = sr
	tbl.Nodes = hygieneRaceNodes()
	go func() { _ = rep.ApplyTable(context.Background(), tbl) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("promotion never reached the confirm proposal")
	}

	payload := EncodeReplBatch(ReplBatchMsg{
		ShardID: 1,
		Epoch:   1,
		Term:    batchTerm,
	})
	var hits atomic.Int64
	var stop atomic.Bool
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Microsecond)
				_, b, err := rep.HandleRPC(ctx, MsgReplBatch, payload)
				cancel()
				if err != nil {
					continue
				}
				ack, err := DecodeReplAck(b)
				if err != nil {
					continue
				}
				switch ack.ErrMsg {
				case "replica promotion in progress", "replica deposition waits for its cancelled task", "stale primary deposed by higher term batch":
				default:
					if hits.Add(1) == 1 {
						t.Logf("ack built by Follower.HandleBatch: ok=%v term=%d err=%q mode=%s", ack.OK, ack.Term, ack.ErrMsg, rep.Mode())
					}
				}
			}
		}()
	}
	time.Sleep(200 * time.Microsecond)
	deposing := hygieneTable(2, 3, "n2", []string{"n1", "n2"}, []string{"n2"})
	deposing.Nodes = hygieneRaceNodes()
	if batchTerm == 2 {
		require.True(t, rep.RevokeIfDeposedBy(deposing))
	}
	time.Sleep(2 * time.Millisecond)
	stop.Store(true)
	wg.Wait()
	if hits.Load() > 0 {
		ps := rep.primarySnap.Load()
		t.Logf("after the hits: mode=%s depose wait open=%v (the promotion task is still blocked in the confirm proposal)", ps.mode, ps.deposeWaitCh != nil)
	}
	return int(hits.Load())
}

// a table that removes this node must close and fence the replica on the
// event loop.  the caller of ApplyTable calls Stop only after the reply, and
// until then the removed primary must not serve.
func TestHygieneRemovalClosesAndFencesOnLoop(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_300_000, 0))
	rep, eng := newHygieneReplica(t, clk, 9761, nil)
	require.NoError(t, rep.ApplyTable(ctx, hygieneTable(1, 1, "n1", []string{"n1"}, []string{"n1"})))
	hygieneWaitWall(t, "n1 is the open primary", func() bool {
		return rep.Mode() == ModePrimary && rep.IsOpen()
	})
	require.False(t, eng.IsFenced())

	// the reply is never read, as when the caller is slow to call Stop.
	replyCh := make(chan applyTableReply, 1)
	require.True(t, rep.postEvent(evApplyTable{
		ctx:     ctx,
		tbl:     hygieneTable(2, 2, "n2", []string{"n2"}, []string{"n2"}),
		replyCh: replyCh,
	}))
	var reply applyTableReply
	select {
	case reply = <-replyCh:
	case <-time.After(10 * time.Second):
		t.Fatal("the loop did not handle the removal")
	}
	require.True(t, reply.needStop)
	require.False(t, rep.IsOpen(), "the removed primary is still open")
	require.True(t, eng.IsFenced(), "the removed primary is not fenced")
}

// a revoke with a newer table that still elects this node must keep the
// queued promotion and run it with the newer table.  dropping it leaves the
// shard without a primary until the next table.
func TestHygieneRevokeWithNewerSelfTableKeepsQueuedPromotion(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_500_000, 0))
	entered := make(chan struct{})
	release := make(chan struct{})
	rep, _ := newHygieneReplica(t, clk, 9771, nil, func(cfg *ReplicaConfig) {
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

	require.True(t, rep.RevokeIfDeposedBy(hygieneTable(4, 4, "n1", []string{"n1"}, []string{"n1"})))
	close(release)
	select {
	case err := <-third:
		require.NoError(t, err, "the revoke with a newer table that elects this node dropped the queued promotion")
	case <-time.After(10 * time.Second):
		t.Fatal("the queued table did not run")
	}
	hygieneWaitWall(t, "n1 is primary at term 4", func() bool {
		return rep.Mode() == ModePrimary && rep.CurrentTerm() == 4
	})
}

// a caller whose ctx ends before the reply leaves a goroutine that stops the
// replicator named in the reply.  Stop must wait for that goroutine, or the
// node closes the store while the old replicator still runs.
func TestHygieneStopWaitsForLateReplyGoroutine(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_600_000, 0))
	mt := NewMemTransport(clk)
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	releaseBatch := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseBatch)
	mt.Register("n2", func(context.Context, uint8, []byte) (uint8, []byte, error) {
		enterOnce.Do(func() { close(entered) })
		<-release
		return 0, nil, ErrPeerUnavailable
	})
	rep, _ := newHygieneReplica(t, clk, 9781, mt.Client("n1:9000"))
	require.NoError(t, rep.ApplyTable(ctx, hygieneTable(1, 1, "n1", []string{"n1", "n2"}, []string{"n1"})))
	hygieneWaitWall(t, "n1 is primary", func() bool { return rep.Mode() == ModePrimary })
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the replicator did not send to n2")
	}

	unblock := blockLoop(t, rep, 1)
	applyCtx, cancel := context.WithCancel(ctx)
	applyErr := make(chan error, 1)
	go func() {
		applyErr <- rep.ApplyTable(applyCtx, hygieneTable(2, 2, "n2", []string{"n1", "n2"}, []string{"n2"}))
	}()
	hygieneWaitWall(t, "the deposing table waits in the event channel", func() bool { return len(rep.evCh) > 0 })
	cancel()
	require.ErrorIs(t, <-applyErr, context.Canceled)
	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		rep.Stop()
	}()
	unblock()
	select {
	case <-stopDone:
		t.Fatal("Stop returned while the old replicator still ran")
	case <-time.After(200 * time.Millisecond):
	}
	releaseBatch()
	select {
	case <-stopDone:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return")
	}
}

// a failed truncate latches needs catchup on the follower.  when a deposition
// waited for that task, the end of the wait syncs the follower from the store.
// the sync must keep the latch, or the follower takes batches over a
// truncated WAL and memory that still holds the discarded suffix.
func TestHygieneDepositionWaitKeepsNeedsCatchupLatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_700_000, 0))
	entered := make(chan struct{})
	release := make(chan struct{})
	rep, _ := newHygieneReplica(t, clk, 9791, nil, func(cfg *ReplicaConfig) {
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

	// the task that the deposition waits for fails and latches needs catchup.
	rep.follower.SetNeedsCatchup(true)
	close(release)
	require.True(t, rep.waitDeposedTask(ctx))
	require.True(t, rep.NeedsCatchup(), "the end of the deposition wait cleared the needs catchup latch")
}

// laggingCoordinator returns a stale table from Table until Watch runs, like
// the cache of a RemoteCoordinator that a failed propose does not refresh.
type laggingCoordinator struct {
	*MemCoordinator
	mu     sync.Mutex
	stale  *Table
	bumped bool
	nodeID string
}

func (c *laggingCoordinator) Table() *Table {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stale != nil {
		return c.stale
	}
	return c.MemCoordinator.Table()
}

func (c *laggingCoordinator) Watch(ctx context.Context, afterVersion uint64) (*Table, error) {
	c.mu.Lock()
	c.stale = nil
	c.mu.Unlock()
	return c.MemCoordinator.Watch(ctx, afterVersion)
}

// Propose commits a same-term epoch bump right before the first confirm, so
// the confirm fails with ErrEpochMismatch while Table still shows the old
// epoch.
func (c *laggingCoordinator) Propose(ctx context.Context, cmd Command) (*Table, error) {
	c.mu.Lock()
	first := cmd.Type == CmdConfirmTermBarrier && !c.bumped
	if first {
		c.bumped = true
		c.stale = c.MemCoordinator.Table()
	}
	c.mu.Unlock()
	if first {
		sr, _ := c.MemCoordinator.Table().Shard(1)
		if _, err := c.MemCoordinator.Propose(ctx, Command{
			Type:          CmdAddReplica,
			ShardID:       1,
			ExpectedEpoch: sr.Epoch,
			NodeID:        c.nodeID,
		}); err != nil {
			return nil, err
		}
	}
	return c.MemCoordinator.Propose(ctx, cmd)
}

// a confirm that fails with ErrEpochMismatch while the coordinator cache
// still shows the old epoch must read a newer table and retry.  otherwise the
// promotion fails and the node stays in ModeInit until a new election.
func TestHygieneConfirmEpochMismatchReadsNewerTable(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_800_000, 0))
	mem := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = mem.Close() })
	tbl, err := mem.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot-1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-boot-1"},
		},
		RF:           1,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	if sr, _ := tbl.Shard(1); sr.Primary != "n1" {
		tbl, err = mem.Propose(ctx, Command{
			Type:            CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    sr.Term,
			NodeID:          "n1",
			CandidateBootID: "n1-boot-1",
			NewInSync:       []string{"n1"},
			Force:           true,
		})
		require.NoError(t, err)
	}
	sr, _ := tbl.Shard(1)
	require.Less(t, sr.MinCommittedTerm, sr.Term, "the promotion must confirm its barrier")
	coord := &laggingCoordinator{
		MemCoordinator: mem,
		nodeID:         "n2",
	}
	rep, _ := newHygieneReplica(t, clk, 9801, nil, func(cfg *ReplicaConfig) {
		cfg.Coordinator = coord
	})
	applyErr := make(chan error, 1)
	go func() { applyErr <- rep.ApplyTable(ctx, tbl) }()
	select {
	case err := <-applyErr:
		require.NoError(t, err, "the confirm epoch mismatch failed the promotion")
	case <-time.After(20 * time.Second):
		t.Fatal("ApplyTable did not return")
	}
	require.Equal(t, ModePrimary, rep.Mode())
}
