package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

type pacingNode struct {
	id       string
	addr     string
	eng      *engine.Engine
	walCoord *wal.NodeWALCoordinator
	replica  *Replica
}

func (n *pacingNode) close() {
	n.replica.Stop()
	_ = n.eng.Close()
	_ = n.walCoord.Close()
}

func newPacingNode(
	t *testing.T,
	shardID uint32,
	nodeID string,
	seed uint64,
	clk *sim.SimClock,
	coord Coordinator,
	mt *MemTransport,
	tailMaxRecords int,
	liveBufSize int,
	stallTimeout time.Duration,
	onPeerNeedCatchup func(peerID string, ack ReplAckMsg),
) *pacingNode {
	t.Helper()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)),
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(8<<20),
	)
	if err != nil {
		t.Fatalf("open wal %s: %v", nodeID, err)
	}
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	reclaimer := NewDeferredReclaimer()
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(shardID),
		engine.WithArenaBytes(128<<20),
		engine.WithMaxOverflowBytes(32<<20),
		engine.WithMaxRuns(1<<14),
		engine.WithColdStore(sim.NewSimFS(sim.NewRand(seed+100)), cold.WithSyncIO(true)),
		engine.WithSharedWAL(walCoord),
		engine.WithReclaimHookWithLSN(reclaimer.Hook),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		_ = walCoord.Close()
		t.Fatalf("new engine %s: %v", nodeID, err)
	}
	addr := fmt.Sprintf("%s-s%d:9000", nodeID, shardID)
	rep, err := NewReplica(ReplicaConfig{
		ShardID:             shardID,
		Kind:                ShardKindRun,
		NodeID:              nodeID,
		BootID:              "boot-" + nodeID,
		SelfAddr:            addr,
		Clock:               clk,
		WALCoord:            walCoord,
		Coordinator:         coord,
		Transport:           mt.Client(addr),
		Engine:              eng,
		DeferredReclaimer:   reclaimer,
		TailMaxRecords:      tailMaxRecords,
		CatchupLiveBufSize:  liveBufSize,
		CatchupStallTimeout: stallTimeout,
		OnPeerNeedCatchup:   onPeerNeedCatchup,
	})
	if err != nil {
		_ = eng.Close()
		_ = walCoord.Close()
		t.Fatalf("new replica %s: %v", nodeID, err)
	}
	mt.Register(addr, rep.HandleRPC)
	return &pacingNode{
		id:       nodeID,
		addr:     addr,
		eng:      eng,
		walCoord: walCoord,
		replica:  rep,
	}
}

type pacingCluster struct {
	t        *testing.T
	ctx      context.Context
	clk      *sim.SimClock
	coord    *MemCoordinator
	mt       *MemTransport
	primary  *pacingNode
	follower *pacingNode
	shardID  uint32
	nextID   atomic.Uint64
}

func newPacingCluster(t *testing.T, tailMaxRecords, liveBufSize int, stallTimeout time.Duration) *pacingCluster {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	n1 := newPacingNode(t, 1, "node-1", 41001, clk, coord, mt, tailMaxRecords, liveBufSize, stallTimeout, nil)
	n2 := newPacingNode(t, 1, "node-2", 41002, clk, coord, mt, tailMaxRecords, liveBufSize, stallTimeout, nil)
	t.Cleanup(n1.close)
	t.Cleanup(n2.close)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: n1.id, Addr: n1.addr, AZ: "az-a", BootID: "boot-" + n1.id},
			{ID: n2.id, Addr: n2.addr, AZ: "az-b", BootID: "boot-" + n2.id},
		},
		RF:           2,
		NumRunShards: 1,
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	row, _ := tbl.Shard(1)
	primary, follower := n1, n2
	if row.Primary == n2.id {
		primary, follower = n2, n1
	}
	cl := &pacingCluster{
		t:        t,
		ctx:      ctx,
		clk:      clk,
		coord:    coord,
		mt:       mt,
		primary:  primary,
		follower: follower,
		shardID:  1,
	}
	cl.nextID.Store(1 << 24)
	cl.shrinkFollower()
	cl.renewLease()
	return cl
}

func (cl *pacingCluster) shrinkFollower() {
	cl.t.Helper()
	row, _ := cl.coord.Table().Shard(cl.shardID)
	tbl, err := cl.coord.Propose(cl.ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        cl.shardID,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         cl.follower.id,
	})
	if err != nil {
		cl.t.Fatalf("CmdShrinkInSync: %v", err)
	}
	if err := cl.follower.replica.ApplyTable(cl.ctx, tbl); err != nil {
		cl.t.Fatalf("follower ApplyTable: %v", err)
	}
	if err := cl.primary.replica.ApplyTable(cl.ctx, tbl); err != nil {
		cl.t.Fatalf("primary ApplyTable: %v", err)
	}
}

func (cl *pacingCluster) renewLease() {
	sent := cl.primary.replica.OnReportSent()
	cl.primary.replica.OnReportAck(sent, 30*time.Second, cl.clk.NowMS())
}

func (cl *pacingCluster) writeOne(ctx context.Context) error {
	n := cl.nextID.Add(1)
	id := livenessRunID(n)
	ev := []byte(fmt.Sprintf(`{"name":"pace","data":{"n":%d}}`, n))
	_, err := cl.primary.eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id},
		Events: [][]byte{ev},
	})
	return err
}

func (cl *pacingCluster) seedCold(n int) {
	cl.t.Helper()
	for i := range n {
		if err := cl.writeOne(cl.ctx); err != nil {
			cl.t.Fatalf("seed write %d: %v", i, err)
		}
		if err := cl.primary.eng.FlushRun(livenessRunID(cl.nextID.Load())); err != nil {
			cl.t.Fatalf("FlushRun %d: %v", i, err)
		}
	}
}

func (cl *pacingCluster) followerInSync() bool {
	row, _ := cl.coord.Table().Shard(cl.shardID)
	return slices.Contains(row.InSync, cl.follower.id)
}

func (cl *pacingCluster) assertParity() {
	cl.t.Helper()
	_, pLSN, _, pHash := cl.primary.eng.WALState()
	step := 25 * time.Millisecond
	for elapsed := time.Duration(0); elapsed <= 4*time.Second; elapsed += step {
		if _, fLSN, _, _ := cl.follower.eng.WALState(); fLSN >= pLSN {
			break
		}
		cl.renewLease()
		cl.clk.Advance(step)
		time.Sleep(time.Millisecond)
	}
	_, fLSN, _, fHash := cl.follower.eng.WALState()
	if fLSN != pLSN || fHash != pHash {
		cl.t.Fatalf("WAL mismatch: follower=(lsn=%d, hash=0x%x) primary=(lsn=%d, hash=0x%x)", fLSN, fHash, pLSN, pHash)
	}
}

// TestCatchupPacingSlowReplayConvergesWithoutLivelock checks sustained writes
// that arrive faster than the follower can replay them.  the primary detects
// passes where the replay gap stays the same and paces writes to that shard.
// the follower reaches InSync in one session, which releases the pacing.
func TestCatchupPacingSlowReplayConvergesWithoutLivelock(t *testing.T) {
	const (
		tailMax   = 32
		liveBuf   = 256
		stallTime = 5 * time.Second
	)
	cl := newPacingCluster(t, tailMax, liveBuf, stallTime)
	cl.seedCold(4)

	// Independent second shard replicator sharing the same SimClock to assert
	// per-shard pacing isolation (never node-wide).
	otherShardRep := NewReplicator(ReplicatorConfig{
		ShardID:  2,
		NodeID:   cl.primary.id,
		Epoch:    1,
		Term:     1,
		Replicas: []string{cl.primary.id},
		InSync:   []string{cl.primary.id},
		Clock:    cl.clk,
		Tail:     NewTail(1<<20, 64),
	})
	defer otherShardRep.Stop()

	var (
		replaying          atomic.Bool
		observedPacing     atomic.Bool
		observedOtherPaced atomic.Bool
		writerDone         = make(chan struct{})
		stopWriter         = make(chan struct{})
		clockDone          = make(chan struct{})
		stopClock          = make(chan struct{})
		writerErr          atomic.Value
	)

	// Simulate slow follower replay: each replayed record costs 4ms of sim time
	// (250 recs/s), while the sustained primary writer writes every 1ms
	// (1000 writes/s = 4x faster than replay when unpaced).
	sim.SetPointHook(func(point string) {
		switch point {
		case "replica.catchup.before_install":
			// build an initial backlog larger than TailMaxRecords so live replay
			// enters with gap >> CloseAt.
			for range 2 * tailMax {
				if err := cl.writeOne(cl.ctx); err != nil {
					writerErr.CompareAndSwap(nil, err)
					return
				}
			}
		case "replica.catchup.before_replay_live":
			replaying.Store(true)
		case "engine.apply.after_record":
			if replaying.Load() {
				_ = sleepClock(cl.ctx, cl.clk, 4*time.Millisecond)
			}
		}
	})
	defer sim.SetPointHook(nil)

	// Deterministic SimClock driver advancing 1ms per tick and renewing lease.
	go func() {
		defer close(clockDone)
		ticks := 0
		for {
			select {
			case <-stopClock:
				return
			default:
			}
			cl.clk.Advance(time.Millisecond)
			ticks++
			if ticks%100 == 0 {
				cl.renewLease()
			}
			if cl.primary.replica.CatchupPacingStats().Active {
				observedPacing.Store(true)
			}
			if otherShardRep.CatchupPacingStats().Active {
				observedOtherPaced.Store(true)
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()

	// Sustained primary writer targeting 1 write/ms (unpaced) on Shard 1, plus
	// concurrent writes on unrelated Shard 2.
	go func() {
		defer close(writerDone)
		var otherLSN uint64
		for {
			select {
			case <-stopWriter:
				return
			default:
			}
			if !replaying.Load() {
				time.Sleep(200 * time.Microsecond)
				continue
			}
			if err := cl.writeOne(cl.ctx); err != nil {
				if !errors.Is(err, context.Canceled) {
					writerErr.CompareAndSwap(nil, err)
				}
				return
			}
			otherLSN++
			_ = otherShardRep.Replicate(cl.ctx, wal.Record{
				ShardID: 2,
				Term:    1,
				LSN:     otherLSN,
			})
			if err := sleepClock(cl.ctx, cl.clk, time.Millisecond); err != nil {
				return
			}
		}
	}()

	catchupFS := sim.NewSimFS(sim.NewRand(42001))
	err := cl.follower.replica.RunFullCatchup(cl.ctx, cl.primary.addr, catchupFS)
	replaying.Store(false)
	if err != nil {
		close(stopWriter)
		<-writerDone
		close(stopClock)
		<-clockDone
		t.Fatalf("RunFullCatchup under slow replay failed: %v", err)
	}

	// Wait for follower to reach InSync while writer keeps writing.
	deadline := time.Now().Add(15 * time.Second)
	for !cl.followerInSync() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(stopWriter)
	<-writerDone
	close(stopClock)
	<-clockDone

	if v := writerErr.Load(); v != nil {
		t.Fatalf("writer error: %v", v)
	}
	if !cl.followerInSync() {
		t.Fatalf("follower did not reach InSync after paced catchup")
	}
	if !observedPacing.Load() {
		t.Fatalf("expected primary catchup pacing to activate under slow replay (write rate >> replay rate)")
	}
	if waits := cl.primary.replica.CatchupPacingStats().WaitCount; waits == 0 {
		t.Fatalf("expected primary pacing wait count > 0, got 0")
	}
	if observedOtherPaced.Load() || otherShardRep.CatchupPacingStats().WaitCount != 0 {
		t.Fatalf("unrelated shard 2 was falsely paced: active=%v waits=%d",
			observedOtherPaced.Load(), otherShardRep.CatchupPacingStats().WaitCount)
	}
	if cl.primary.replica.CatchupPacingStats().Active {
		t.Fatalf("expected pacing to be OFF once follower reached InSync, stats=%+v",
			cl.primary.replica.CatchupPacingStats())
	}
	cl.assertParity()
}

// TestCatchupPacingFastReplayNeverFalselyPaced checks that writes stay unpaced
// when the follower replays faster than the primary writes and the gap
// between head and applied shrinks on each pass.
func TestCatchupPacingFastReplayNeverFalselyPaced(t *testing.T) {
	const (
		tailMax   = 64
		liveBuf   = 256
		stallTime = 5 * time.Second
	)
	cl := newPacingCluster(t, tailMax, liveBuf, stallTime)
	cl.seedCold(4)

	var (
		replaying      atomic.Bool
		observedPacing atomic.Bool
		stopWriter     = make(chan struct{})
		writerDone     = make(chan struct{})
		stopClock      = make(chan struct{})
		clockDone      = make(chan struct{})
		writerErr      atomic.Value
	)

	// Follower replays at 1 record/ms (1000/s) while primary writes at 1
	// record/8ms (125/s): replay is 8x faster than writes.
	sim.SetPointHook(func(point string) {
		switch point {
		case "replica.catchup.before_install":
			for range 3 * tailMax {
				if err := cl.writeOne(cl.ctx); err != nil {
					writerErr.CompareAndSwap(nil, err)
					return
				}
			}
		case "replica.catchup.before_replay_live":
			replaying.Store(true)
		case "engine.apply.after_record":
			if replaying.Load() {
				_ = sleepClock(cl.ctx, cl.clk, time.Millisecond)
			}
		}
	})
	defer sim.SetPointHook(nil)

	go func() {
		defer close(clockDone)
		ticks := 0
		for {
			select {
			case <-stopClock:
				return
			default:
			}
			cl.clk.Advance(time.Millisecond)
			ticks++
			if ticks%100 == 0 {
				cl.renewLease()
			}
			if cl.primary.replica.CatchupPacingStats().Active {
				observedPacing.Store(true)
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()

	go func() {
		defer close(writerDone)
		for {
			select {
			case <-stopWriter:
				return
			default:
			}
			if !replaying.Load() {
				time.Sleep(200 * time.Microsecond)
				continue
			}
			if err := cl.writeOne(cl.ctx); err != nil {
				if !errors.Is(err, context.Canceled) {
					writerErr.CompareAndSwap(nil, err)
				}
				return
			}
			if err := sleepClock(cl.ctx, cl.clk, 8*time.Millisecond); err != nil {
				return
			}
		}
	}()

	catchupFS := sim.NewSimFS(sim.NewRand(42002))
	err := cl.follower.replica.RunFullCatchup(cl.ctx, cl.primary.addr, catchupFS)
	replaying.Store(false)
	if err != nil {
		close(stopWriter)
		<-writerDone
		close(stopClock)
		<-clockDone
		t.Fatalf("RunFullCatchup under fast replay failed: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for !cl.followerInSync() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(stopWriter)
	<-writerDone
	close(stopClock)
	<-clockDone

	if v := writerErr.Load(); v != nil {
		t.Fatalf("writer error: %v", v)
	}
	if !cl.followerInSync() {
		t.Fatalf("follower did not reach InSync")
	}
	if observedPacing.Load() || cl.primary.replica.CatchupPacingStats().WaitCount != 0 {
		t.Fatalf("fast replay must never falsely trigger pacing: observedActive=%v waits=%d stats=%+v",
			observedPacing.Load(), cl.primary.replica.CatchupPacingStats().WaitCount, cl.primary.replica.CatchupPacingStats())
	}
	cl.assertParity()
}

// TestCatchupPacingStalledFollowerAbortsAndReleasesPacing checks that one
// CatchupStallTimeout window or a failed live stream aborts the session and
// releases waiting primary writers.  context cancellation and Replicator.Stop
// also unblock paced writes.
func TestCatchupPacingStalledFollowerAbortsAndReleasesPacing(t *testing.T) {
	t.Run("stall_timeout_releases_pacing", func(t *testing.T) {
		const stallTimeout = 200 * time.Millisecond
		cl := newPacingCluster(t, 32, 128, stallTimeout)
		cl.seedCold(2)

		// Start a session directly on the primary so we control follower
		// progress reports deterministically.
		startResp := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
			ShardID:           cl.shardID,
			Epoch:             1,
			Term:              cl.primary.replica.CurrentTerm(),
			SessionID:         7701,
			FollowerID:        cl.follower.id,
			FollowerAddr:      "", // no outbound live stream needed for stall watchdog check
			NeedsFullSnapshot: true,
		})
		if !startResp.OK {
			t.Fatalf("HandleCatchupStart failed: %s", startResp.ErrMsg)
		}

		// Write enough records that gap > CloseAt (8).
		for range 20 {
			if err := cl.writeOne(cl.ctx); err != nil {
				t.Fatalf("writeOne: %v", err)
			}
		}

		// baseline + 3 non-shrinking live replay passes with advancing appliedLSN
		// activate pacing on the primary.
		applied := startResp.SnapLSN
		checkProgress := func(lsn uint64) CatchupChunkRespMsg {
			return cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
				ShardID:   cl.shardID,
				SessionID: startResp.SessionID,
				Offset:    int64(lsn),
				Length:    catchupGapCheckLen,
			})
		}
		if resp := checkProgress(applied); !resp.OK || resp.EOF {
			t.Fatalf("baseline check: want OK=true EOF=false, got %+v", resp)
		}
		for pass := range catchupLiveReplayPaceAfterNoShrink {
			cl.clk.Advance(10 * time.Millisecond)
			applied += 2
			// Write 3 more records so gap grows (no shrink!).
			for range 3 {
				if err := cl.writeOne(cl.ctx); err != nil {
					t.Fatalf("pass %d write: %v", pass, err)
				}
			}
			resp := checkProgress(applied)
			if !resp.OK || resp.EOF {
				t.Fatalf("pass %d check: want OK=true EOF=false, got %+v", pass, resp)
			}
		}
		if !cl.primary.replica.CatchupPacingStats().Active {
			t.Fatalf("expected pacing active after %d non-shrinking passes", catchupLiveReplayPaceAfterNoShrink)
		}

		// Prime pacingNextMono with one write, then launch a second write that
		// blocks in waitCatchupPace so we verify it unblocks immediately when
		// the stall watchdog fires.
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatalf("prime write: %v", err)
		}
		blockedWriteDone := make(chan error, 1)
		go func() {
			blockedWriteDone <- cl.writeOne(cl.ctx)
		}()
		deadline := time.Now().Add(2 * time.Second)
		for cl.primary.replica.CatchupPacingStats().WaitCount == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if cl.primary.replica.CatchupPacingStats().WaitCount == 0 {
			t.Fatal("expected second primary write to enter waitCatchupPace")
		}

		// Duplicate non-advancing progress report must NOT extend watchdog!
		cl.clk.Advance(stallTimeout / 2)
		if resp := checkProgress(applied); !resp.OK {
			t.Fatalf("duplicate progress mid-window failed unexpectedly: %+v", resp)
		}

		// Advance past 1x CatchupStallTimeout: watchdog must abort session and
		// release pacing promptly.
		cl.clk.Advance(stallTimeout + 10*time.Millisecond)
		deadline = time.Now().Add(2 * time.Second)
		for (cl.primary.replica.ActiveCatchupSessions() > 0 || cl.primary.replica.CatchupPacingStats().Active) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if cl.primary.replica.ActiveCatchupSessions() != 0 {
			t.Fatalf("expected stalled session aborted at 1x StallTimeout, still have %d active",
				cl.primary.replica.ActiveCatchupSessions())
		}
		if cl.primary.replica.CatchupPacingStats().Active {
			t.Fatalf("expected pacing released immediately after stall abort, stats=%+v",
				cl.primary.replica.CatchupPacingStats())
		}
		select {
		case err := <-blockedWriteDone:
			if err != nil {
				t.Fatalf("paced primary write failed after abort release: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("blocked primary write did not unblock immediately when stalled session aborted")
		}
	})

	t.Run("disconnect_aborts_and_releases_pacing", func(t *testing.T) {
		cl := newPacingCluster(t, 32, 128, 2*time.Second)
		cl.seedCold(2)

		startResp := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
			ShardID:           cl.shardID,
			Epoch:             1,
			Term:              cl.primary.replica.CurrentTerm(),
			SessionID:         7702,
			FollowerID:        cl.follower.id,
			FollowerAddr:      cl.follower.addr,
			NeedsFullSnapshot: true,
		})
		if !startResp.OK {
			t.Fatalf("HandleCatchupStart failed: %s", startResp.ErrMsg)
		}
		cl.primary.replica.Replicator().SetCatchupSessionPacing(startResp.SessionID, "", 10*time.Millisecond)
		if !cl.primary.replica.CatchupPacingStats().Active {
			t.Fatal("expected pacing active")
		}

		// Disconnect follower so the live stream fails on the next write.
		cl.mt.Partition(cl.primary.addr, cl.follower.addr)
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatalf("writeOne to trigger live stream failure: %v", err)
		}

		deadline := time.Now().Add(2 * time.Second)
		for (cl.primary.replica.ActiveCatchupSessions() > 0 || cl.primary.replica.CatchupPacingStats().Active) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if cl.primary.replica.ActiveCatchupSessions() != 0 || cl.primary.replica.CatchupPacingStats().Active {
			t.Fatalf("expected disconnect to abort session and release pacing: sessions=%d active=%v",
				cl.primary.replica.ActiveCatchupSessions(), cl.primary.replica.CatchupPacingStats().Active)
		}
	})

	t.Run("ctx_cancel_and_stop_unblock_paced_write", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		rep := NewReplicator(ReplicatorConfig{
			ShardID:  1,
			NodeID:   "n1",
			Epoch:    1,
			Term:     1,
			Replicas: []string{"n1"},
			InSync:   []string{"n1"},
			Clock:    clk,
			Tail:     NewTail(1<<20, 64),
		})
		defer rep.Stop()

		rep.SetCatchupSessionPacing(99, "", 50*time.Millisecond)
		// First call consumes slot at MonoNow()=0 and sets nextMono=50ms.
		if err := rep.waitCatchupPace(context.Background()); err != nil {
			t.Fatalf("first waitCatchupPace: %v", err)
		}

		// Second call blocks until ctx is canceled.
		cancelCtx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- rep.waitCatchupPace(cancelCtx)
		}()
		deadline := time.Now().Add(time.Second)
		for rep.CatchupPacingStats().WaitCount == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("waitCatchupPace cancel err = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("waitCatchupPace did not unblock on ctx cancel")
		}

		// Third call blocks until Replicator.Stop().
		errCh2 := make(chan error, 1)
		go func() {
			errCh2 <- rep.waitCatchupPace(context.Background())
		}()
		deadline = time.Now().Add(time.Second)
		for rep.CatchupPacingStats().WaitCount < 2 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		rep.Stop()
		select {
		case err := <-errCh2:
			if !errors.Is(err, ErrNotPrimary) {
				t.Fatalf("waitCatchupPace stop err = %v, want ErrNotPrimary", err)
			}
		case <-time.After(time.Second):
			t.Fatal("waitCatchupPace did not unblock on Replicator.Stop()")
		}
		if rep.CatchupPacingStats().Active {
			t.Fatal("expected pacing inactive after Replicator.Stop()")
		}
	})
}

// TestCatchupPacingNeedCatchupSessionStartsPaced checks a follower that falls
// behind Tail during expansion.  writes stay unpaced while idle, then
// HandleCatchupStart paces the retry until the follower reaches InSync.
func TestCatchupPacingNeedCatchupSessionStartsPaced(t *testing.T) {
	const (
		tailMax   = 32
		liveBuf   = 128
		stallTime = 5 * time.Second
	)
	cl := newPacingCluster(t, tailMax, liveBuf, stallTime)
	cl.seedCold(4)

	// Partition follower right after CatchupDone succeeds (while peer is
	// Expanding) so writes evict follower's nextLSN from Tail -> need_catchup.
	var (
		partitionOnDone   atomic.Bool
		observeStartPaced atomic.Bool
		startSawPaced     atomic.Bool
	)
	partitionOnDone.Store(true)
	cl.mt.Register(cl.primary.addr, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		respID, resp, err := cl.primary.replica.HandleRPC(ctx, msgID, payload)
		if err == nil && msgID == MsgCatchupDoneReq && partitionOnDone.CompareAndSwap(true, false) {
			cl.mt.Partition(cl.primary.addr, cl.follower.addr)
		}
		if err == nil && msgID == MsgCatchupStartReq && observeStartPaced.Load() {
			if sr, decErr := DecodeCatchupStartResp(resp); decErr == nil && sr.OK {
				if cl.primary.replica.CatchupPacingStats().Active {
					startSawPaced.Store(true)
				}
			}
		}
		return respID, resp, err
	})

	// Initial catchup succeeds into Expanding, then follower is partitioned.
	if err := cl.follower.replica.RunFullCatchup(cl.ctx, cl.primary.addr, sim.NewSimFS(sim.NewRand(43001))); err != nil {
		t.Fatalf("initial RunFullCatchup: %v", err)
	}

	// Evict follower's nextLSN from Tail so primary replicator triggers need_catchup
	// on the expanding peer.
	for i := range 2 * tailMax {
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatalf("eviction write %d: %v", i, err)
		}
	}
	rep := cl.primary.replica.Replicator()
	deadline := time.Now().Add(3 * time.Second)
	for !rep.IsPeerNeedCatchupPaced(cl.follower.id) && time.Now().Before(deadline) {
		cl.clk.Advance(20 * time.Millisecond)
		cl.renewLease()
		time.Sleep(time.Millisecond)
	}
	if !rep.IsPeerNeedCatchupPaced(cl.follower.id) {
		t.Fatal("expected primary replicator to latch need_catchup pacing for evicted expanding peer")
	}
	if cl.primary.replica.CatchupPacingStats().Active {
		t.Fatal("pacing must be OFF while idle before retry session starts")
	}

	// Heal partition and start the retry catchup session under sustained writes.
	cl.mt.Heal(cl.primary.addr, cl.follower.addr)
	observeStartPaced.Store(true)

	stopClock := make(chan struct{})
	clockDone := make(chan struct{})
	go func() {
		defer close(clockDone)
		ticks := 0
		for {
			select {
			case <-stopClock:
				return
			default:
			}
			cl.clk.Advance(time.Millisecond)
			ticks++
			if ticks%100 == 0 {
				cl.renewLease()
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()

	err := cl.follower.replica.RunCatchup(cl.ctx, cl.primary.addr, sim.NewSimFS(sim.NewRand(43002)))
	if err != nil {
		close(stopClock)
		<-clockDone
		t.Fatalf("retry RunCatchup after need_catchup failed: %v", err)
	}

	deadline = time.Now().Add(10 * time.Second)
	for !cl.followerInSync() && time.Now().Before(deadline) {
		_ = cl.writeOne(cl.ctx)
		time.Sleep(time.Millisecond)
	}
	close(stopClock)
	<-clockDone

	if !startSawPaced.Load() {
		t.Fatal("expected retry session following need_catchup to start with pacing immediately active at HandleCatchupStart")
	}
	if !cl.followerInSync() {
		t.Fatal("follower did not reach InSync after need_catchup retry")
	}
	if cl.primary.replica.CatchupPacingStats().Active {
		t.Fatalf("expected pacing OFF after reaching InSync, stats=%+v", cl.primary.replica.CatchupPacingStats())
	}
	if rep.IsPeerNeedCatchupPaced(cl.follower.id) {
		t.Fatal("expected needCatchupPaced latch cleared once follower reached InSync")
	}
	cl.assertParity()
}

// TestCatchupPacingBudgetExpiryStartsPacingInsteadOfClosing checks a replay
// budget that expires while the gap is shrinking (noShrinkPasses == 0)
// and still exceeds CloseAt.  the primary keeps Stream 0 open with EOF=false
// and paces writes so the follower can catch up before Tail evicts its records.
func TestCatchupPacingBudgetExpiryStartsPacingInsteadOfClosing(t *testing.T) {
	cl := newPacingCluster(t, 32, 128, 5*time.Second)
	cl.seedCold(2)

	startResp := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             1,
		Term:              cl.primary.replica.CurrentTerm(),
		SessionID:         7703,
		FollowerID:        cl.follower.id,
		FollowerAddr:      "",
		NeedsFullSnapshot: true,
	})
	if !startResp.OK {
		t.Fatalf("HandleCatchupStart failed: %s", startResp.ErrMsg)
	}

	// build a gap larger than CloseAt (8) + catchupLiveReplayUnpacedPassBudget (16).
	const initialGap = 40
	for range initialGap {
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatalf("writeOne: %v", err)
		}
	}

	applied := startResp.SnapLSN
	check := func(lsn uint64) CatchupChunkRespMsg {
		return cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: startResp.SessionID,
			Offset:    int64(lsn),
			Length:    catchupGapCheckLen,
		})
	}

	// Baseline report.
	if resp := check(applied); !resp.OK || resp.EOF {
		t.Fatalf("baseline: want OK=true EOF=false, got %+v", resp)
	}

	// Shrink gap strictly by 1 record per pass (noShrinkPasses stays 0!) until
	// the pass budget expires.
	for pass := 1; pass <= catchupLiveReplayUnpacedPassBudget; pass++ {
		cl.clk.Advance(time.Millisecond)
		applied++
		resp := check(applied)
		if !resp.OK {
			t.Fatalf("pass %d failed: %+v", pass, resp)
		}
		if resp.EOF {
			t.Fatalf("pass %d closed early with gap > CloseAt", pass)
		}
		if pass < catchupLiveReplayUnpacedPassBudget && cl.primary.replica.CatchupPacingStats().Active {
			t.Fatalf("pacing activated prematurely at pass %d before budget expiry", pass)
		}
	}

	if !cl.primary.replica.CatchupPacingStats().Active {
		t.Fatal("expected pacing to activate on live replay pass budget expiry instead of closing")
	}

	// Once follower drains to gap <= CloseAt, primary signals EOF=true (safe to close).
	head := cl.primary.replica.primaryCatchupHeadLSN()
	closeAt := cl.primary.replica.catchupCloseAtRecords()
	resp := check(head - closeAt)
	if !resp.OK || !resp.EOF {
		t.Fatalf("converged check: want OK=true EOF=true, got %+v", resp)
	}
	// Pacing stays active until CatchupDone/InSync or abort (clause d).
	if !cl.primary.replica.CatchupPacingStats().Active {
		t.Fatal("expected pacing to remain active through final replay until CatchupDone/InSync or abort")
	}

	// Aborting the session via CatchupDone(Abort=true) releases pacing immediately.
	doneResp := cl.primary.replica.HandleCatchupDone(CatchupDoneReqMsg{
		ShardID:    cl.shardID,
		SessionID:  startResp.SessionID,
		FollowerID: cl.follower.id,
		Abort:      true,
	})
	if !doneResp.OK {
		t.Fatalf("HandleCatchupDone(Abort) failed: %+v", doneResp)
	}
	if cl.primary.replica.CatchupPacingStats().Active {
		t.Fatal("expected pacing released immediately on CatchupDone(Abort)")
	}
}

// TestCatchupPacingAbortVsSetNoStuckPacing is a -race regression test verifying
// that racing activateCatchupSessionPacing, handleCatchupGapCheck, and
// keepalive pacing activation against abortCatchupSession can never leave a
// permanently stuck session entry in Replicator.pacingSessions.
func TestCatchupPacingAbortVsSetNoStuckPacing(t *testing.T) {
	cl := newPacingCluster(t, 32, 128, 200*time.Millisecond)
	cl.seedCold(2)

	// Write enough records that gap > CloseAt (8).
	for range 20 {
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatalf("writeOne: %v", err)
		}
	}

	for iter := range 40 {
		cl.renewLease()
		sid := uint64(8800 + iter)
		startResp := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
			ShardID:           cl.shardID,
			Epoch:             1,
			Term:              cl.primary.replica.CurrentTerm(),
			SessionID:         sid,
			FollowerID:        cl.follower.id,
			FollowerAddr:      "",
			NeedsFullSnapshot: true,
		})
		if !startResp.OK {
			t.Fatalf("iter %d HandleCatchupStart: %s", iter, startResp.ErrMsg)
		}

		cl.primary.replica.catchupMu.Lock()
		sess := cl.primary.replica.catchupSessions[sid]
		cl.primary.replica.catchupMu.Unlock()
		if sess == nil {
			t.Fatalf("iter %d missing session", iter)
		}
		// mark snapshot files served so the session is in replay (4x watchdog
		// window while unpaced) before advancing past the 1x time budget.
		sess.markAllFilesServed(cl.clk.MonoNow())

		// prime live replay start and advance past timeBudget so both keepalive
		// and live replay checks will attempt to enable pacing.
		cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: sid,
			Offset:    int64(startResp.SnapLSN),
			Length:    catchupGapCheckLen,
		})
		cl.clk.Advance(250 * time.Millisecond)

		startGate := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(4)
		go func() {
			defer wg.Done()
			<-startGate
			cl.primary.replica.activateCatchupSessionPacing(sess, 10*time.Millisecond)
		}()
		go func() {
			defer wg.Done()
			<-startGate
			cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
				ShardID:   cl.shardID,
				SessionID: sid,
				Offset:    int64(startResp.SnapLSN + 1),
				Length:    0, // keepalive
			})
		}()
		go func() {
			defer wg.Done()
			<-startGate
			cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
				ShardID:   cl.shardID,
				SessionID: sid,
				Offset:    int64(startResp.SnapLSN + 2),
				Length:    catchupGapCheckLen,
			})
		}()
		go func() {
			defer wg.Done()
			<-startGate
			cl.primary.replica.abortCatchupSession(sid, ErrCatchupAborted)
		}()
		close(startGate)
		wg.Wait()

		stats := cl.primary.replica.CatchupPacingStats()
		if stats.Active || stats.ActiveSessions != 0 {
			t.Fatalf("iter %d stuck pacing after concurrent abort: stats=%+v", iter, stats)
		}
	}
}

// TestCatchupPacingMonoNowZeroTimeBudget verifies that live replay starting at
// SimClock.MonoNow() == 0 activates time-budget pacing identically to
// MonoNow() > 0 (both via live replay check and via replay keepalive) and computes
// dt from prevProgressMono == 0 instead of falling back to default interval.
func TestCatchupPacingMonoNowZeroTimeBudget(t *testing.T) {
	t.Run("keepalive_at_mono_zero", func(t *testing.T) {
		const stallTimeout = 200 * time.Millisecond
		cl := newPacingCluster(t, 32, 128, stallTimeout)
		cl.seedCold(2)

		if got := cl.clk.MonoNow(); got != 0 {
			t.Fatalf("expected initial SimClock.MonoNow() == 0, got %v", got)
		}

		startResp := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
			ShardID:           cl.shardID,
			Epoch:             1,
			Term:              cl.primary.replica.CurrentTerm(),
			SessionID:         8901,
			FollowerID:        cl.follower.id,
			FollowerAddr:      "",
			NeedsFullSnapshot: true,
		})
		if !startResp.OK {
			t.Fatalf("HandleCatchupStart: %s", startResp.ErrMsg)
		}
		defer cl.primary.replica.abortCatchupSession(startResp.SessionID, ErrCatchupAborted)
		cl.primary.replica.catchupMu.Lock()
		cl.primary.replica.catchupSessions[startResp.SessionID].markAllFilesServed(cl.clk.MonoNow())
		cl.primary.replica.catchupMu.Unlock()

		for range 20 {
			if err := cl.writeOne(cl.ctx); err != nil {
				t.Fatalf("writeOne: %v", err)
			}
		}

		// baseline live replay check at MonoNow() == 0 records hasLiveReplayStart=true,
		// liveReplayStartMono=0, hasPrevGap=true, prevProgressMono=0.
		resp := cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: startResp.SessionID,
			Offset:    int64(startResp.SnapLSN),
			Length:    catchupGapCheckLen,
		})
		if !resp.OK || resp.EOF {
			t.Fatalf("baseline check: want OK=true EOF=false, got %+v", resp)
		}

		// Advance exactly stallTimeout and send a keepalive with +2 records:
		// dt = 200ms, dRecs = 2 -> 2 * (200ms / 2) = 200ms, clamped to
		// catchupMaxPaceInterval() = stallTimeout/10 = 20ms (distinct from
		// defaultCatchupPaceInterval = 5ms!).
		cl.clk.Advance(stallTimeout)
		kaResp := cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: startResp.SessionID,
			Offset:    int64(startResp.SnapLSN + 2),
			Length:    0,
		})
		if !kaResp.OK {
			t.Fatalf("keepalive failed: %+v", kaResp)
		}
		stats := cl.primary.replica.CatchupPacingStats()
		if !stats.Active {
			t.Fatalf("expected keepalive time-budget pacing active when live replay started at MonoNow()==0, stats=%+v", stats)
		}
		wantInterval := cl.primary.replica.catchupMaxPaceInterval()
		if stats.Interval != wantInterval {
			t.Fatalf("keepalive pacing interval = %v, want %v (dt from prevProgressMono==0)", stats.Interval, wantInterval)
		}
	})

	t.Run("gap_check_at_mono_zero", func(t *testing.T) {
		const stallTimeout = 200 * time.Millisecond
		cl := newPacingCluster(t, 32, 128, stallTimeout)
		cl.seedCold(2)

		if got := cl.clk.MonoNow(); got != 0 {
			t.Fatalf("expected initial SimClock.MonoNow() == 0, got %v", got)
		}

		startResp := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
			ShardID:           cl.shardID,
			Epoch:             1,
			Term:              cl.primary.replica.CurrentTerm(),
			SessionID:         8902,
			FollowerID:        cl.follower.id,
			FollowerAddr:      "",
			NeedsFullSnapshot: true,
		})
		if !startResp.OK {
			t.Fatalf("HandleCatchupStart: %s", startResp.ErrMsg)
		}
		defer cl.primary.replica.abortCatchupSession(startResp.SessionID, ErrCatchupAborted)
		cl.primary.replica.catchupMu.Lock()
		cl.primary.replica.catchupSessions[startResp.SessionID].markAllFilesServed(cl.clk.MonoNow())
		cl.primary.replica.catchupMu.Unlock()

		for range 20 {
			if err := cl.writeOne(cl.ctx); err != nil {
				t.Fatalf("writeOne: %v", err)
			}
		}

		if resp := cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: startResp.SessionID,
			Offset:    int64(startResp.SnapLSN),
			Length:    catchupGapCheckLen,
		}); !resp.OK || resp.EOF {
			t.Fatalf("baseline check: %+v", resp)
		}

		// Advance past timeBudget and report a shrinking pass (noShrinkPasses == 0).
		cl.clk.Advance(stallTimeout)
		if resp := cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: startResp.SessionID,
			Offset:    int64(startResp.SnapLSN + 2),
			Length:    catchupGapCheckLen,
		}); !resp.OK || resp.EOF {
			t.Fatalf("second check: %+v", resp)
		}
		if !cl.primary.replica.CatchupPacingStats().Active {
			t.Fatal("expected live replay time-budget pacing active when started at MonoNow()==0")
		}
	})
}

// TestCatchupPacingStaleExpandingCleared verifies the three stale expanding
// pacing edge cases:
//   - HandleCatchupDone for a follower already in InSync clears pacing immediately.
//   - HandleCatchupStart clears any stale expanding pacing for that follower.
//   - handleDataBatchResult clears expanding pacing on BootID change even when
//     p.expanding && !p.tableExpanding.
func TestCatchupPacingStaleExpandingCleared(t *testing.T) {
	t.Run("already_insync_catchup_done_clears_pacing", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		n1 := newPacingNode(t, 1, "node-1", 44001, clk, coord, mt, 32, 128, 30*time.Second, nil)
		n2 := newPacingNode(t, 1, "node-2", 44002, clk, coord, mt, 32, 128, 30*time.Second, nil)
		defer n1.close()
		defer n2.close()

		tbl, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: n1.id, Addr: n1.addr, AZ: "az-a", BootID: "boot-" + n1.id},
				{ID: n2.id, Addr: n2.addr, AZ: "az-b", BootID: "boot-" + n2.id},
			},
			RF:           2,
			NumRunShards: 1,
		})
		if err != nil {
			t.Fatalf("CmdInit: %v", err)
		}
		row, _ := tbl.Shard(1)
		primary, follower := n1, n2
		if row.Primary == n2.id {
			primary, follower = n2, n1
		}
		if err := follower.replica.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("follower ApplyTable: %v", err)
		}
		if err := primary.replica.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("primary ApplyTable: %v", err)
		}
		sent := primary.replica.OnReportSent()
		primary.replica.OnReportAck(sent, 30*time.Second, clk.NowMS())

		// Both nodes are already in row.InSync. Start a catchup session, enable
		// pacing, and complete CatchupDone(Abort=false).
		startResp := primary.replica.HandleCatchupStart(ctx, CatchupStartReqMsg{
			ShardID:           1,
			Epoch:             row.Epoch,
			Term:              primary.replica.CurrentTerm(),
			SessionID:         9101,
			FollowerID:        follower.id,
			FollowerAddr:      "",
			NeedsFullSnapshot: true,
		})
		if !startResp.OK {
			t.Fatalf("HandleCatchupStart: %s", startResp.ErrMsg)
		}
		primary.replica.Replicator().SetCatchupSessionPacing(startResp.SessionID, "", 15*time.Millisecond)
		if !primary.replica.CatchupPacingStats().Active {
			t.Fatal("expected pacing active before CatchupDone")
		}

		doneResp := primary.replica.HandleCatchupDone(CatchupDoneReqMsg{
			ShardID:        1,
			SessionID:      startResp.SessionID,
			FollowerID:     follower.id,
			FollowerBootID: "boot-" + follower.id,
			AppliedLSN:     startResp.SnapLSN,
			Abort:          false,
		})
		if !doneResp.OK {
			t.Fatalf("HandleCatchupDone: %+v", doneResp)
		}
		stats := primary.replica.CatchupPacingStats()
		if stats.Active || stats.ActiveSessions != 0 || stats.ExpandingPeers != 0 {
			t.Fatalf("expected pacing cleared immediately for already-InSync follower, got stats=%+v", stats)
		}
	})

	t.Run("catchup_start_clears_stale_expanding_pacing", func(t *testing.T) {
		cl := newPacingCluster(t, 32, 128, 30*time.Second)
		cl.seedCold(2)

		rep := cl.primary.replica.Replicator()
		rep.SetCatchupSessionPacing(9201, "", 20*time.Millisecond)
		rep.TransferSessionPacingToExpanding(9201, cl.follower.id, 30*time.Second)
		if stats := rep.CatchupPacingStats(); !stats.Active || stats.ExpandingPeers != 1 {
			t.Fatalf("expected 1 expanding pacing entry before HandleCatchupStart, got %+v", stats)
		}

		startResp := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
			ShardID:           cl.shardID,
			Epoch:             1,
			Term:              cl.primary.replica.CurrentTerm(),
			SessionID:         9202,
			FollowerID:        cl.follower.id,
			FollowerAddr:      "",
			NeedsFullSnapshot: true,
		})
		if !startResp.OK {
			t.Fatalf("HandleCatchupStart: %s", startResp.ErrMsg)
		}
		defer cl.primary.replica.abortCatchupSession(startResp.SessionID, ErrCatchupAborted)

		if stats := rep.CatchupPacingStats(); stats.Active || stats.ExpandingPeers != 0 {
			t.Fatalf("expected HandleCatchupStart to clear stale expanding pacing, got %+v", stats)
		}
	})

	t.Run("boot_id_change_clears_expanding_pacing_non_table_expanding", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := NewMemTransport(clk)
		var acked atomic.Bool
		mt.Register("f1:9000", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID != MsgReplBatch {
				return 0, nil, fmt.Errorf("unexpected msg %d", msgID)
			}
			req, err := DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			var lastLSN uint64
			if n := len(req.Records); n > 0 {
				lastLSN = req.Records[n-1].LSN
			}
			acked.Store(true)
			return MsgReplAck, EncodeReplAck(ReplAckMsg{
				ShardID:    req.ShardID,
				Epoch:      req.Epoch,
				Term:       req.Term,
				OK:         true,
				DurableLSN: lastLSN,
				AppliedLSN: lastLSN,
				BootID:     "boot-new",
			}), nil
		})

		tail := NewTail(1<<20, 64)
		rep := NewReplicator(ReplicatorConfig{
			ShardID:     1,
			NodeID:      "p1",
			Epoch:       1,
			Term:        1,
			Replicas:    []string{"p1", "f1"},
			InSync:      []string{"p1"},
			Clock:       clk,
			Transport:   mt.Client("p1:9000"),
			Tail:        tail,
			ResolveAddr: func(id string) string { return id + ":9000" },
		})
		defer rep.Stop()

		// Transfer pacing into expanding for f1, then RegisterExpanding with
		// boot-old (p.expanding == true, p.tableExpanding == false).
		rep.SetCatchupSessionPacing(9301, "", 20*time.Millisecond)
		rep.TransferSessionPacingToExpanding(9301, "f1", 30*time.Second)
		if !rep.RegisterExpanding("f1", "boot-old", 1) {
			t.Fatal("RegisterExpanding failed")
		}
		if stats := rep.CatchupPacingStats(); !stats.Active || stats.ExpandingPeers != 1 {
			t.Fatalf("expected active expanding pacing before boot ID change, got %+v", stats)
		}

		// Replicate 1 record so p1 sends a batch to f1 and receives BootID="boot-new".
		if err := rep.Replicate(context.Background(), wal.Record{
			ShardID: 1,
			Term:    1,
			LSN:     1,
		}); err != nil {
			t.Fatalf("Replicate: %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for (!acked.Load() || rep.CatchupPacingStats().Active) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if !acked.Load() {
			t.Fatal("expected f1 to receive batch and reply with new BootID")
		}
		if stats := rep.CatchupPacingStats(); stats.Active || stats.ExpandingPeers != 0 {
			t.Fatalf("expected boot ID change to clear expanding pacing even when !tableExpanding, got %+v", stats)
		}
	})
}

// TestCatchupPacingSlotsGoInArrivalOrder checks that paced writes get their
// slots in arrival order, one pace interval apart.  each write waits about one
// interval for each write before it, and only the write of a slot wakes when
// the slot comes.
func TestCatchupPacingSlotsGoInArrivalOrder(t *testing.T) {
	const (
		interval = 10 * time.Millisecond
		writers  = 5
	)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	rep := NewReplicator(ReplicatorConfig{
		ShardID:  1,
		NodeID:   "n1",
		Epoch:    1,
		Term:     1,
		Replicas: []string{"n1"},
		InSync:   []string{"n1"},
		Clock:    clk,
		Tail:     NewTail(1<<20, 64),
	})
	defer rep.Stop()
	rep.SetCatchupSessionPacing(1, "f1", interval)

	// the first write gets the slot at the current time and does not wait.
	if err := rep.waitCatchupPace(context.Background()); err != nil {
		t.Fatalf("first waitCatchupPace: %v", err)
	}
	done := make(chan int, writers)
	for i := range writers {
		go func() {
			if err := rep.waitCatchupPace(context.Background()); err != nil {
				t.Errorf("writer %d: %v", i, err)
			}
			done <- i
		}()
		// writer i waits before writer i+1 arrives.
		deadline := time.Now().Add(5 * time.Second)
		for rep.CatchupPacingStats().WaitCount < uint64(i+1) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Microsecond)
		}
		if got := rep.CatchupPacingStats().WaitCount; got != uint64(i+1) {
			t.Fatalf("writer %d did not start to wait (waits=%d)", i, got)
		}
	}
	for want := range writers {
		clk.Advance(interval)
		select {
		case got := <-done:
			if got != want {
				t.Fatalf("slot %d went to writer %d, want writer %d", want+1, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no writer finished at slot %d", want+1)
		}
		select {
		case got := <-done:
			t.Fatalf("writer %d finished before its slot", got)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got := rep.CatchupPacingStats().WaitCount; got != writers {
		t.Fatalf("pacing waits = %d, want %d (one wait for each write)", got, writers)
	}
}

// TestCatchupPacingEndsAtBudget checks that a follower that replays slower
// than the paced writes does not keep the shard paced for ever.  the primary
// aborts the session when it has been paced for catchupPacingBudgetStalls
// times CatchupStallTimeout, and the shard writes are no longer paced.
func TestCatchupPacingEndsAtBudget(t *testing.T) {
	const stallTimeout = 200 * time.Millisecond
	cl := newPacingCluster(t, 32, 128, stallTimeout)
	cl.seedCold(2)
	startResp := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             1,
		Term:              cl.primary.replica.CurrentTerm(),
		SessionID:         9901,
		FollowerID:        cl.follower.id,
		NeedsFullSnapshot: true,
	})
	if !startResp.OK {
		t.Fatalf("HandleCatchupStart: %s", startResp.ErrMsg)
	}
	for range 20 {
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatal(err)
		}
	}
	applied := startResp.SnapLSN
	check := func() CatchupChunkRespMsg {
		return cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: startResp.SessionID,
			Offset:    int64(applied),
			Length:    catchupGapCheckLen,
		})
	}
	if resp := check(); !resp.OK || resp.EOF {
		t.Fatalf("baseline check: %+v", resp)
	}
	step := stallTimeout / 4
	budget := catchupPacingBudgetStalls * stallTimeout
	var pacedAt time.Duration
	for pass := 0; ; pass++ {
		cl.renewLease()
		cl.clk.Advance(step)
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatalf("pass %d write: %v", pass, err)
		}
		if pass%2 == 0 {
			applied++
		}
		resp := check()
		now := cl.clk.MonoNow()
		if pacedAt == 0 && cl.primary.replica.CatchupPacingStats().Active {
			pacedAt = now
		}
		if !resp.OK {
			if pacedAt == 0 {
				t.Fatalf("pass %d: session aborted before pacing started: %s", pass, resp.ErrMsg)
			}
			if paced := now - pacedAt; paced < budget || paced > budget+step {
				t.Fatalf("session aborted after %v of pacing, want %v", paced, budget)
			}
			break
		}
		if resp.EOF {
			t.Fatalf("pass %d: the gap closed, the test needs a follower that falls behind", pass)
		}
		if pacedAt != 0 && now-pacedAt > budget+step {
			t.Fatalf("shard still paced %v after pacing started, budget is %v (stats=%+v)",
				now-pacedAt, budget, cl.primary.replica.CatchupPacingStats())
		}
	}
	if st := cl.primary.replica.CatchupPacingStats(); st.Active || st.ActiveSessions != 0 {
		t.Fatalf("shard is still paced after the abort: %+v", st)
	}
	deadline := time.Now().Add(5 * time.Second)
	for cl.primary.replica.ActiveCatchupSessions() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := cl.primary.replica.ActiveCatchupSessions(); n != 0 {
		t.Fatalf("aborted session still pinned: %d sessions", n)
	}
}

// TestCatchupPacingEndsWhenFollowerLeavesReplicas checks that UpdateMembers
// ends the session pacing of a follower that left Replicas.  the follower
// sends no more catchup requests, so without it the shard stays paced until
// the session watchdog fires.
func TestCatchupPacingEndsWhenFollowerLeavesReplicas(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	rep := NewReplicator(ReplicatorConfig{
		ShardID:   1,
		NodeID:    "n1",
		Epoch:     1,
		Term:      1,
		Replicas:  []string{"n1", "f1", "f2"},
		InSync:    []string{"n1"},
		Clock:     clk,
		Transport: NewMemTransport(clk).Client("n1"),
		Tail:      NewTail(1<<20, 64),
	})
	defer rep.Stop()
	rep.SetCatchupSessionPacing(1, "f1", 10*time.Millisecond)
	rep.SetCatchupSessionPacing(2, "f2", 5*time.Millisecond)

	rep.UpdateMembers(2, 1, []string{"n1", "f2"}, []string{"n1"}, nil)
	st := rep.CatchupPacingStats()
	if !st.Active || st.ActiveSessions != 1 || st.Interval != 5*time.Millisecond {
		t.Fatalf("after f1 left: %+v, want only the session of f2", st)
	}
	rep.UpdateMembers(3, 1, []string{"n1"}, []string{"n1"}, nil)
	if st := rep.CatchupPacingStats(); st.Active || st.ActiveSessions != 0 {
		t.Fatalf("after f2 left: %+v, want no pacing", st)
	}
}

// TestCatchupPacedWriteDoesNotBlockEngineClose checks that a paced primary
// write waits for its slot after it releases the engine lifecycle lock.
// Close, AppendTermBarrier and ResetFromColdSnapshot lock all of it, and
// without this they wait behind every queued paced write.
func TestCatchupPacedWriteDoesNotBlockEngineClose(t *testing.T) {
	cl := newPacingCluster(t, 32, 128, 5*time.Second)
	rep := cl.primary.replica.Replicator()
	rep.SetCatchupSessionPacing(1, cl.follower.id, maxCatchupPaceInterval)
	if err := cl.writeOne(cl.ctx); err != nil {
		t.Fatalf("first write: %v", err)
	}
	writeErr := make(chan error, 1)
	go func() { writeErr <- cl.writeOne(cl.ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for rep.CatchupPacingStats().WaitCount == 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Microsecond)
	}
	if rep.CatchupPacingStats().WaitCount == 0 {
		t.Fatal("second write did not start to wait for its pacing slot")
	}
	closed := make(chan error, 1)
	go func() { closed <- cl.primary.eng.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("engine Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		cl.clk.Advance(maxCatchupPaceInterval)
		<-closed
		t.Fatal("engine Close waited for a paced write")
	}
	cl.clk.Advance(maxCatchupPaceInterval)
	select {
	case err := <-writeErr:
		if err != nil {
			t.Fatalf("paced write: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("paced write did not finish at its slot")
	}
}

// TestCatchupPacingIntervalFollowsReplayRateAndRetryLatchSurvivesAbort checks
// that the pace interval is two times the measured replay time of one record,
// so paced writes run at half the replay rate.  the interval gets shorter when
// the replay gets faster.  it also checks that the paced start of the next
// session stays after an aborted session until the peer is in InSync.
func TestCatchupPacingIntervalFollowsReplayRateAndRetryLatchSurvivesAbort(t *testing.T) {
	cl := newPacingCluster(t, 32, 128, 5*time.Second)
	cl.seedCold(2)

	// 1. the pace interval follows the measured replay rate.
	startResp := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             1,
		Term:              cl.primary.replica.CurrentTerm(),
		SessionID:         9401,
		FollowerID:        cl.follower.id,
		FollowerAddr:      "",
		NeedsFullSnapshot: true,
	})
	if !startResp.OK {
		t.Fatalf("HandleCatchupStart: %s", startResp.ErrMsg)
	}
	for range 30 {
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatalf("writeOne: %v", err)
		}
	}
	applied := startResp.SnapLSN
	check := func(lsn uint64) CatchupChunkRespMsg {
		return cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: startResp.SessionID,
			Offset:    int64(lsn),
			Length:    catchupGapCheckLen,
		})
	}
	if resp := check(applied); !resp.OK || resp.EOF {
		t.Fatalf("baseline: %+v", resp)
	}
	// Trigger pacing with slow non-shrinking passes (dt=20ms, dRecs=1 -> 40ms).
	for range catchupLiveReplayPaceAfterNoShrink {
		cl.clk.Advance(20 * time.Millisecond)
		applied++
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatalf("writeOne: %v", err)
		}
		if resp := check(applied); !resp.OK || resp.EOF {
			t.Fatalf("slow pass: %+v", resp)
		}
	}
	// one record in 20ms is a replay rate of 50 records per second.
	if got, want := cl.primary.replica.CatchupPacingStats().Interval, 40*time.Millisecond; got != want {
		t.Fatalf("pace interval after slow passes = %v, want %v (half of the replay rate)", got, want)
	}
	// 10 records in 1ms is a replay rate of 10000 records per second.
	cl.clk.Advance(time.Millisecond)
	applied += 10
	if resp := check(applied); !resp.OK || resp.EOF {
		t.Fatalf("fast shrinking pass: %+v", resp)
	}
	if got, want := cl.primary.replica.CatchupPacingStats().Interval, 200*time.Microsecond; got != want {
		t.Fatalf("pace interval after a fast pass = %v, want %v (half of the replay rate)", got, want)
	}
	cl.primary.replica.abortCatchupSession(startResp.SessionID, ErrCatchupAborted)

	// 2. the paced start of the next session stays after an aborted session.
	rep := cl.primary.replica.Replicator()
	rep.recordExpandingNeedCatchup(cl.follower.id)

	retry1 := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             1,
		Term:              cl.primary.replica.CurrentTerm(),
		SessionID:         9402,
		FollowerID:        cl.follower.id,
		FollowerAddr:      "",
		NeedsFullSnapshot: true,
	})
	if !retry1.OK {
		t.Fatalf("retry1 HandleCatchupStart: %s", retry1.ErrMsg)
	}
	if !cl.primary.replica.CatchupPacingStats().Active {
		t.Fatal("expected retry1 to start paced")
	}
	// Abort retry1 before CatchupDone.
	cl.primary.replica.abortCatchupSession(retry1.SessionID, ErrCatchupAborted)
	if cl.primary.replica.CatchupPacingStats().Active {
		t.Fatal("expected pacing OFF while idle after retry1 abort")
	}
	if !rep.IsPeerNeedCatchupPaced(cl.follower.id) {
		t.Fatal("expected needCatchupPaced latch to survive aborted retry1")
	}

	// Second retry must ALSO start paced immediately.
	retry2 := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             1,
		Term:              cl.primary.replica.CurrentTerm(),
		SessionID:         9403,
		FollowerID:        cl.follower.id,
		FollowerAddr:      "",
		NeedsFullSnapshot: true,
	})
	if !retry2.OK {
		t.Fatalf("retry2 HandleCatchupStart: %s", retry2.ErrMsg)
	}
	if !cl.primary.replica.CatchupPacingStats().Active {
		t.Fatal("expected retry2 to also start paced after retry1 aborted")
	}
	cl.primary.replica.abortCatchupSession(retry2.SessionID, ErrCatchupAborted)

	// Latch clears once UpdateMembers promotes follower into InSync.
	row, _ := cl.coord.Table().Shard(cl.shardID)
	rep.UpdateMembers(row.Epoch+1, row.Term, row.Replicas, []string{cl.primary.id, cl.follower.id}, nil)
	if rep.IsPeerNeedCatchupPaced(cl.follower.id) {
		t.Fatal("expected needCatchupPaced latch cleared once follower entered InSync")
	}
}

// TestCatchupPacingGapChecksGapWhenStream0NotInitialized verifies that full
// catchup always queries the primary's replay gap check on pass 0 even when
// the first Stream 0 batch has not yet arrived (!recv.initialized), preventing
// premature Stream 0 closure into a Tail miss on an active shard.
func TestCatchupPacingGapChecksGapWhenStream0NotInitialized(t *testing.T) {
	const (
		tailMax   = 16
		liveBuf   = 128
		stallTime = 5 * time.Second
	)
	cl := newPacingCluster(t, tailMax, liveBuf, stallTime)
	cl.seedCold(2)

	var (
		sawCheckBeforeInit atomic.Bool
		releaseOnce        sync.Once
		releaseLive        = make(chan struct{})
		pauseLiveOnce      sync.Once
	)
	cl.mt.Register(cl.follower.addr, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgCatchupLiveBatch {
			pauseLiveOnce.Do(func() {
				select {
				case <-releaseLive:
				case <-ctx.Done():
				}
			})
		}
		return cl.follower.replica.HandleRPC(ctx, msgID, payload)
	})
	cl.mt.Register(cl.primary.addr, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgCatchupBlockChunkReq {
			if req, err := DecodeCatchupChunkReq(payload); err == nil && req.Filename == "" && req.Length == catchupGapCheckLen {
				cl.follower.replica.catchupRecvMu.Lock()
				recv := cl.follower.replica.catchupRecv
				cl.follower.replica.catchupRecvMu.Unlock()
				if recv != nil {
					recv.mu.Lock()
					init := recv.initialized
					recv.mu.Unlock()
					if !init {
						sawCheckBeforeInit.Store(true)
					}
				}
				releaseOnce.Do(func() { close(releaseLive) })
			}
		}
		return cl.primary.replica.HandleRPC(ctx, msgID, payload)
	})

	sim.SetPointHook(func(point string) {
		if point == "replica.catchup.before_install" {
			// Write > CloseAt (4) records while the first Stream 0 batch is held
			// in flight so !recv.initialized on entry to live replay.
			for range 12 {
				_ = cl.writeOne(cl.ctx)
			}
		}
	})
	defer sim.SetPointHook(nil)
	defer releaseOnce.Do(func() { close(releaseLive) })

	if err := cl.follower.replica.RunFullCatchup(cl.ctx, cl.primary.addr, sim.NewSimFS(sim.NewRand(45001))); err != nil {
		t.Fatalf("RunFullCatchup: %v", err)
	}
	if !sawCheckBeforeInit.Load() {
		t.Fatal("expected live replay check RPC on pass 0 even while !recv.initialized")
	}
	deadline := time.Now().Add(5 * time.Second)
	for !cl.followerInSync() && time.Now().Before(deadline) {
		cl.renewLease()
		cl.clk.Advance(25 * time.Millisecond)
		time.Sleep(time.Millisecond)
	}
	if !cl.followerInSync() {
		t.Fatal("follower did not reach InSync")
	}
	cl.assertParity()
}

// TestCatchupChunkRejectsNegativeLength checks that a catchup chunk request
// with a negative Length other than the gap check is refused.  without the
// check, the primary takes it as a keepalive and the session stays open.
func TestCatchupChunkRejectsNegativeLength(t *testing.T) {
	cl := newPacingCluster(t, 32, 128, 5*time.Second)
	cl.seedCold(2)
	startResp := cl.primary.replica.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             1,
		Term:              cl.primary.replica.CurrentTerm(),
		SessionID:         9951,
		FollowerID:        cl.follower.id,
		NeedsFullSnapshot: true,
	})
	if !startResp.OK {
		t.Fatalf("HandleCatchupStart: %s", startResp.ErrMsg)
	}
	req := func(name string, length int32) CatchupChunkRespMsg {
		return cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: startResp.SessionID,
			Filename:  name,
			Offset:    int64(startResp.SnapLSN),
			Length:    length,
		})
	}
	if resp := req("", 0); !resp.OK {
		t.Fatalf("keepalive refused: %s", resp.ErrMsg)
	}
	if resp := req("", catchupGapCheckLen); !resp.OK {
		t.Fatalf("gap check refused: %s", resp.ErrMsg)
	}
	for _, length := range []int32{-2, -1 << 31} {
		if resp := req("", length); resp.OK {
			t.Fatalf("Length %d with no Filename was accepted: %+v", length, resp)
		}
	}
	if resp := req("block-0", catchupGapCheckLen); resp.OK {
		t.Fatalf("Length %d with a Filename was accepted: %+v", catchupGapCheckLen, resp)
	}
}

// TestCatchupPacingWaitMetricIsMeasured checks that the pacing wait histogram
// records the measured wait.  a wait that ends early when pacing stops counts
// its real time, not the slot that it waited for.
func TestCatchupPacingWaitMetricIsMeasured(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	m := &nodeMetrics{}
	rep := NewReplicator(ReplicatorConfig{
		ShardID:   1,
		NodeID:    "n1",
		Epoch:     1,
		Term:      1,
		Replicas:  []string{"n1"},
		InSync:    []string{"n1"},
		Clock:     clk,
		Tail:      NewTail(1<<20, 64),
		shardKind: ShardKindRun,
		metrics:   m,
	})
	defer rep.Stop()
	rep.SetCatchupSessionPacing(1, "f1", 50*time.Millisecond)
	if err := rep.waitCatchupPace(context.Background()); err != nil {
		t.Fatalf("first waitCatchupPace: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- rep.waitCatchupPace(context.Background()) }()
	deadline := time.Now().Add(5 * time.Second)
	for rep.CatchupPacingStats().WaitCount == 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Microsecond)
	}
	if rep.CatchupPacingStats().WaitCount == 0 {
		t.Fatal("second write did not start to wait")
	}
	clk.Advance(3 * time.Millisecond)
	rep.ClearCatchupSessionPacing(1)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("paced wait: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("paced wait did not end when pacing stopped")
	}
	k := shardKindIndex(ShardKindRun)
	if got := m.catchupPacingWaits[k].Load(); got != 1 {
		t.Fatalf("pacing wait count = %d, want 1", got)
	}
	// the boundaries are 1, 2, 5, 10, 25 and 50 ms.  3 ms is in the bucket
	// up to 5 ms, and the 50 ms slot is in the bucket up to 50 ms.
	buckets := m.catchupPacingWaitDur[k].Snapshot(metrics.StatestoreMaintenanceDurationBoundaries)
	if buckets[2] != 1 {
		t.Fatalf("pacing wait buckets = %v, want one wait of 3ms in the bucket up to 5ms", buckets)
	}
}

func TestCatchupPacingBoundedReservations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const writers = 384
		clk := sim.NewSimClock(time.Now())
		m := &nodeMetrics{}
		rep := NewReplicator(ReplicatorConfig{
			ShardID: 1, NodeID: "n1", Epoch: 1, Term: 1,
			Replicas: []string{"n1"}, InSync: []string{"n1"},
			Clock: clk, Tail: NewTail(1<<20, 1024), shardKind: ShardKindKV, metrics: m,
		})
		defer rep.Stop()
		rep.SetCatchupSessionPacing(1, "f1", maxCatchupPaceInterval)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, writers)
		for i := range writers {
			go func() {
				done <- rep.Replicate(ctx, wal.Record{ShardID: 1, Term: 1, LSN: uint64(i + 1)})
			}()
		}
		synctest.Wait()
		if got := rep.CommittedLSN(); got != writers {
			t.Fatalf("committed LSN = %d, want %d", got, writers)
		}
		if stats := rep.CatchupPacingStats(); stats.WaitCount != writers-1 || stats.ReservationHorizon != 250*time.Millisecond {
			t.Fatalf("unexpected pacing after burst %+v", stats)
		}
		k := shardKindIndex(ShardKindKV)
		if got := m.catchupPacingReservations[k].Load(); got != writers {
			t.Fatalf("reservations = %d, want %d", got, writers)
		}
		if got := m.catchupPacingSaturated[k].Load(); got != writers-2 {
			t.Fatalf("saturated reservations = %d, want %d", got, writers-2)
		}
		cancel()
		synctest.Wait()
		for range writers {
			if err := <-done; err != nil {
				t.Fatalf("committed write returned %v after cancellation", err)
			}
		}
		for range writers {
			slot, _, ok := rep.takeCatchupPaceSlot()
			if !ok || slot-clk.MonoNow() != maxCatchupPaceWait {
				t.Fatalf("replacement slot = %v, waiting = %t", slot, ok)
			}
		}
		rep.SetCatchupSessionPacing(1, "f1", 2*time.Millisecond)
		if got := rep.CatchupPacingStats().ReservationHorizon; got != 5*time.Millisecond {
			t.Fatalf("remaining wait after interval change = %v, want 5ms", got)
		}
		clk.Advance(5 * time.Millisecond)
		if _, _, wait := rep.takeCatchupPaceSlot(); wait {
			t.Fatal("expired reservations delayed a new write")
		}
		rep.ClearCatchupSessionPacing(1)
		rep.SetCatchupSessionPacing(2, "f1", maxCatchupPaceInterval)
		if _, _, wait := rep.takeCatchupPaceSlot(); wait {
			t.Fatal("new session inherited a reservation")
		}

		short, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer stop()
		go func() { done <- rep.waitCatchupPace(short) }()
		synctest.Wait()
		clk.Advance(9 * time.Millisecond)
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("short deadline skipped pacing")
		}
		clk.Advance(time.Millisecond)
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("pacing used the time reserved for the reply")
		}
		if slot, _, ok := rep.takeCatchupPaceSlot(); !ok || slot-clk.MonoNow() != 190*time.Millisecond {
			t.Fatalf("short deadline changed the shared schedule, slot = %v", slot)
		}

		expired, stopExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Millisecond))
		defer stopExpired()
		if err := rep.waitCatchupPace(expired); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired context returned %v, want context.DeadlineExceeded", err)
		}

		// Advancing SimClock ahead of wall time must not disable pacing for a
		// context whose real deadline is still in the future.
		clk.Advance(time.Hour)
		if _, _, wait := rep.takeCatchupPaceSlot(); wait {
			t.Fatal("expected immediate slot after advancing clock")
		}
		longCtx, stopLong := context.WithTimeout(context.Background(), 30*time.Second)
		defer stopLong()
		go func() { done <- rep.waitCatchupPace(longCtx) }()
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("SimClock ahead of wall clock bypassed pacing")
		}
		clk.Advance(maxCatchupPaceInterval)
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("paced write did not wake at its slot")
		}
	})
}

func TestCatchupPacingFloorRecovery(t *testing.T) {
	cl := newPacingCluster(t, 32, 128, 5*time.Second)
	r := cl.primary.replica
	for range 24 {
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatal(err)
		}
	}
	id, ch, head, unsubscribe := r.tail.Subscribe(0, 2)
	defer unsubscribe()
	sess := &primaryCatchupSession{sessionID: 42, followerID: cl.follower.id, subID: id}
	cl.clk.Advance(time.Second)
	r.activateCatchupSessionPacing(sess, 100*time.Millisecond)
	start := sess.pacingStartMono
	check := func(offset int64, want time.Duration) {
		t.Helper()
		cl.clk.Advance(time.Millisecond)
		resp := r.handleCatchupGapCheck(sess, CatchupChunkReqMsg{SessionID: sess.sessionID, Offset: offset})
		if !resp.OK || resp.EOF {
			t.Fatalf("gap check at %d returned %+v", offset, resp)
		}
		if stats := r.CatchupPacingStats(); stats.Interval != want || stats.MinInterval != want {
			t.Fatalf("offset %d got %+v, want interval and floor %v", offset, stats, want)
		}
		if sess.pacingStartMono != start {
			t.Fatal("floor change restarted the pacing budget")
		}
	}
	base := int64(head) - 24
	check(base, 100*time.Millisecond)
	check(base+1, 100*time.Millisecond)
	if err := cl.writeOne(cl.ctx); err != nil {
		t.Fatal(err)
	}
	// the subscriber is half full.  the gap still shrinks by one record.
	check(base+3, 100*time.Millisecond)
	r.tail.AckSubscriberRecord(id, <-ch)
	check(base+4, 100*time.Millisecond)
	sess.setLastLiveInterval(100 * time.Millisecond)
	check(base+5, 100*time.Millisecond)
	sess.setLastLiveInterval(30 * time.Millisecond)
	check(base+6, 100*time.Millisecond)
	check(base+7, 50*time.Millisecond)
	// An in-flight slow live send blocks decay even when the queue is empty
	// and lastLiveInterval is fast.
	sess.beginLiveSend(cl.clk.MonoNow()-40*time.Millisecond, 1)
	check(base+8, 50*time.Millisecond)
	check(base+9, 50*time.Millisecond)
	sess.endLiveSend()
	check(base+10, 50*time.Millisecond)
	// An idle same-LSN poll while live pressure is low preserves
	// healthyPacePasses so the next shrinking pass completes floor decay.
	check(base+10, 50*time.Millisecond)
	check(base+11, 30*time.Millisecond)

	sess.setLastLiveInterval(10 * time.Millisecond)
	check(base+12, 30*time.Millisecond)
	// Advance past any queued pacing slot so the write is immediate and fills
	// half of the 2-record subscriber buffer (queued*2 >= cap).
	cl.clk.Advance(100 * time.Millisecond)
	if err := cl.writeOne(cl.ctx); err != nil {
		t.Fatal(err)
	}
	// An idle same-LSN poll under high live pressure resets healthyPacePasses.
	check(base+12, 30*time.Millisecond)
	r.tail.AckSubscriberRecord(id, <-ch)
	check(base+14, 30*time.Millisecond)
	check(base+15, 15*time.Millisecond)
}

func TestCatchupPacingBudgetForcesOneUnpacedSnapshot(t *testing.T) {
	cl := newPacingCluster(t, 32, 128, defaultCatchupStallTimeout)
	cl.seedCold(2)
	r := cl.primary.replica
	rep := r.Replicator()
	if budget := r.catchupPacingBudget(); budget != time.Minute {
		t.Fatalf("default pacing budget = %v", budget)
	}
	term, lsn, hash := r.tail.HeadState()
	req := CatchupStartReqMsg{ShardID: cl.shardID, FollowerID: cl.follower.id,
		Term: r.CurrentTerm(), Epoch: 1, LocalTerm: term, LocalLSN: lsn, LocalPrefixHash: hash}
	start := func(delta bool) *primaryCatchupSession {
		t.Helper()
		resp := r.HandleCatchupStart(cl.ctx, req)
		if !resp.OK || resp.DeltaMode != delta {
			t.Fatalf("expected delta = %t, got %+v", delta, resp)
		}
		r.catchupMu.Lock()
		defer r.catchupMu.Unlock()
		return r.catchupSessions[resp.SessionID]
	}
	rep.recordCatchupOverflow(cl.follower.id, time.Millisecond)
	sess := start(true)
	if !r.CatchupPacingStats().Active {
		t.Fatal("overflow did not start pacing")
	}
	sess.mu.Lock()
	r.expireCatchupPacingLocked(sess)
	sess.mu.Unlock()
	if rep.IsPeerNeedCatchupPaced(cl.follower.id) || r.CatchupPacingStats().Active {
		t.Fatal("budget abort retained pacing")
	}
	retry := start(false)
	r.activateCatchupSessionPacing(retry, time.Millisecond)
	if r.CatchupPacingStats().Active {
		t.Fatal("live pressure paced the fallback snapshot")
	}
	r.abortCatchupSession(retry.sessionID, ErrCatchupAborted)
	last := start(true)
	r.abortCatchupSession(last.sessionID, ErrCatchupAborted)
}

func TestCatchupPacingFallbackSurvivesTransientStartFailure(t *testing.T) {
	cl := newPacingCluster(t, 32, 128, defaultCatchupStallTimeout)
	cl.seedCold(2)
	r := cl.primary.replica
	rep := r.Replicator()
	term, lsn, hash := r.tail.HeadState()
	req := CatchupStartReqMsg{
		ShardID:         cl.shardID,
		FollowerID:      cl.follower.id,
		Term:            r.CurrentTerm(),
		Epoch:           1,
		LocalTerm:       term,
		LocalLSN:        lsn,
		LocalPrefixHash: hash,
	}

	rep.recordCatchupOverflow(cl.follower.id, time.Millisecond)
	first := r.HandleCatchupStart(cl.ctx, req)
	if !first.OK || !first.DeltaMode {
		t.Fatalf("expected initial paced delta session, got %+v", first)
	}
	r.catchupMu.Lock()
	sess := r.catchupSessions[first.SessionID]
	r.catchupMu.Unlock()
	sess.mu.Lock()
	r.expireCatchupPacingLocked(sess)
	sess.mu.Unlock()
	if !rep.isUnpacedSnapshot(cl.follower.id) {
		t.Fatal("expected unpacedSnapshot flag latched after pacing budget abort")
	}

	// A transient HandleCatchupStart failure (canceled ctx during
	// FlushForSnapshot) must leave the one-shot unpacedSnapshot flag intact.
	canceledCtx, cancel := context.WithCancel(cl.ctx)
	cancel()
	failed := r.HandleCatchupStart(canceledCtx, req)
	if failed.OK {
		t.Fatalf("expected canceled HandleCatchupStart to fail, got %+v", failed)
	}
	if !rep.isUnpacedSnapshot(cl.follower.id) {
		t.Fatal("transient HandleCatchupStart failure consumed unpacedSnapshot flag")
	}

	// The follower's retry must still force an unpaced full snapshot and
	// consume the one-shot flag only once start succeeds.
	retry := r.HandleCatchupStart(cl.ctx, req)
	if !retry.OK || retry.DeltaMode {
		t.Fatalf("expected unpaced full snapshot on retry after transient failure, got %+v", retry)
	}
	if rep.isUnpacedSnapshot(cl.follower.id) {
		t.Fatal("successful unpaced snapshot start did not consume unpacedSnapshot flag")
	}
	r.catchupMu.Lock()
	retrySess := r.catchupSessions[retry.SessionID]
	r.catchupMu.Unlock()
	r.activateCatchupSessionPacing(retrySess, time.Millisecond)
	if r.CatchupPacingStats().Active {
		t.Fatal("fallback retry snapshot unexpectedly activated pacing")
	}
	r.abortCatchupSession(retry.SessionID, ErrCatchupAborted)

	// Subsequent start is no longer forced to a full snapshot.
	next := r.HandleCatchupStart(cl.ctx, req)
	if !next.OK || !next.DeltaMode {
		t.Fatalf("expected delta mode after one-shot unpaced fallback was consumed, got %+v", next)
	}
	r.abortCatchupSession(next.SessionID, ErrCatchupAborted)
}

func TestCatchupPacingFallbackReleasesPinWhenGapStopsShrinking(t *testing.T) {
	const stall = 200 * time.Millisecond
	cl := newPacingCluster(t, 32, 128, stall)
	cl.seedCold(2)
	r := cl.primary.replica
	rep := r.Replicator()
	rep.SetCatchupSessionPacing(55, cl.follower.id, time.Millisecond)
	rep.expireCatchupPacing(55, cl.follower.id, true)
	start := r.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
		ShardID: cl.shardID, FollowerID: cl.follower.id, Term: r.CurrentTerm(), Epoch: 1,
	})
	if !start.OK || start.DeltaMode {
		t.Fatalf("fallback start failed %+v", start)
	}
	write := func() {
		t.Helper()
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatal(err)
		}
	}
	for range 20 {
		write()
	}
	applied := start.SnapLSN
	check := func() CatchupChunkRespMsg {
		return r.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID: cl.shardID, SessionID: start.SessionID, Offset: int64(applied), Length: catchupGapCheckLen,
		})
	}
	for pass := 0; pass <= 8; pass++ {
		if resp := check(); !resp.OK || resp.EOF {
			t.Fatalf("pass %d ended early %+v", pass, resp)
		}
		cl.renewLease()
		cl.clk.Advance(stall / 2)
		applied++
		if pass > 0 {
			write()
		}
	}
	if resp := check(); resp.OK || r.CatchupPacingStats().Active {
		t.Fatalf("fallback kept a constant gap for four stall timeouts %+v", resp)
	}
}

func TestCatchupPacingExcludesStarvedPolls(t *testing.T) {
	cl := newPacingCluster(t, 32, 128, 5*time.Second)
	r := cl.primary.replica
	for range 30 {
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatal(err)
		}
	}
	sess := &primaryCatchupSession{sessionID: 42, followerID: cl.follower.id}
	r.activateCatchupSessionPacing(sess, time.Millisecond)
	offset := int64(r.primaryCatchupHeadLSN()) - 30
	check := func() {
		t.Helper()
		if resp := r.handleCatchupGapCheck(sess, CatchupChunkReqMsg{SessionID: sess.sessionID, Offset: offset}); !resp.OK || resp.EOF {
			t.Fatalf("gap check failed %+v", resp)
		}
	}
	check()
	last := sess.lastActivityMono
	for range 10 {
		cl.clk.Advance(50 * time.Millisecond)
		check()
	}
	if sess.lastActivityMono != last || sess.liveReplayPasses != 0 {
		t.Fatal("idle polls counted as progress")
	}
	cl.clk.Advance(4 * time.Millisecond)
	offset += 4
	check()
	if got := r.CatchupPacingStats().Interval; got != 2*time.Millisecond {
		t.Fatalf("replay of 4 records in 4 ms set interval %v", got)
	}
}

type pacingFlushSnapshot struct {
	FileSnapshotStore
	beforeFlush func()
}

func (s pacingFlushSnapshot) FlushForSnapshot(ctx context.Context, lsn uint64, rate int64) error {
	s.beforeFlush()
	return s.FileSnapshotStore.FlushForSnapshot(ctx, lsn, rate)
}

func TestCatchupPacingExpiresDuringSnapshotFlush(t *testing.T) {
	cl := newPacingCluster(t, 32, 128, defaultCatchupStallTimeout)
	cl.seedCold(2)
	r := cl.primary.replica
	rep := r.Replicator()
	rep.recordCatchupOverflow(cl.follower.id, time.Millisecond)
	flushed := false
	r.snap = pacingFlushSnapshot{r.snap, func() {
		flushed = true
		if !r.CatchupPacingStats().Active {
			t.Error("snapshot flush started without pacing")
		}
		for range 6 {
			cl.clk.Advance(10 * time.Second)
			cl.renewLease()
		}
		if r.CatchupPacingStats().Active || r.ActiveCatchupSessions() != 1 {
			t.Error("pacing must end while the snapshot is still active")
		}
	}}
	err := cl.follower.replica.RunFullCatchup(cl.ctx, cl.primary.addr, sim.NewSimFS(sim.NewRand(42012)))
	if err != nil {
		t.Fatal(err)
	}
	if !flushed || r.ActiveCatchupSessions() != 0 || rep.IsPeerNeedCatchupPaced(cl.follower.id) || rep.isUnpacedSnapshot(cl.follower.id) {
		t.Fatal("full catchup did not finish cleanly after the slow flush")
	}
	cl.assertParity()
}

func TestCatchupPacingExpiresDuringSnapshotCopy(t *testing.T) {
	for _, trigger := range []string{"timer", "watchdog"} {
		t.Run(trigger, func(t *testing.T) {
			const stall = 200 * time.Millisecond
			cl := newPacingCluster(t, 32, 128, stall)
			cl.seedCold(2)
			r := cl.primary.replica
			rep := r.Replicator()
			rep.recordCatchupOverflow(cl.follower.id, time.Millisecond)
			term, lsn, hash := r.tail.HeadState()
			start := r.HandleCatchupStart(cl.ctx, CatchupStartReqMsg{
				ShardID: cl.shardID, FollowerID: cl.follower.id, Term: r.CurrentTerm(), Epoch: 1,
				LocalTerm: term, LocalLSN: lsn, LocalPrefixHash: hash ^ 1,
			})
			if !start.OK || start.DeltaMode || len(start.ColdBlocks) == 0 || !r.CatchupPacingStats().Active {
				t.Fatalf("expected a paced full snapshot after the delta failed, got %+v", start)
			}
			r.catchupMu.Lock()
			sess := r.catchupSessions[start.SessionID]
			r.catchupMu.Unlock()
			if trigger == "watchdog" {
				// the watchdog can run before the pacing timer at the same deadline.
				sess.mu.Lock()
				sess.pacingTimer.Stop()
				sess.mu.Unlock()
			}

			req := CatchupChunkReqMsg{
				ShardID: cl.shardID, SessionID: start.SessionID,
				Filename: start.ColdBlocks[0].Filename, Length: 1,
			}
			for range 2*catchupPacingBudgetStalls + 2 {
				cl.clk.Advance(stall / 2)
				chunk := r.HandleCatchupBlockChunk(req)
				if !chunk.OK || len(chunk.Data) != 1 {
					t.Fatalf("copy stopped at offset %d with response %+v", req.Offset, chunk)
				}
				req.Offset++
			}

			r.activateCatchupSessionPacing(sess, time.Millisecond)
			if r.CatchupPacingStats().Active || rep.IsPeerNeedCatchupPaced(cl.follower.id) || rep.isUnpacedSnapshot(cl.follower.id) {
				t.Fatal("expired snapshot pacing restarted or affected the next session")
			}
			if sess.failureRecorded.Load() {
				t.Fatal("pacing expiry recorded a snapshot failure")
			}
			cl.clk.Advance(2 * stall)
			if aborted, err := sess.isAborted(); !aborted || !errors.Is(err, ErrCatchupStalled) {
				t.Fatalf("watchdog did not abort the stalled copy, got %v", err)
			}
		})
	}
}
