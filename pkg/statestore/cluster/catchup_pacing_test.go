package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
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
		engine.WithArenaBytes(32<<20),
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
	_, err := cl.primary.eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     id,
		Meta:   statestore.RecordMeta{ID: id},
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

// TestCatchupPacingSlowReplayConvergesWithoutLivelock verifies Design A3
// (revised) clauses (a), (d), and (e) plus strict per-shard isolation:
// when primary write rate exceeds follower replay rate under sustained writes,
// primary-side gap measurement detects non-shrinking passes while the follower
// keeps replaying, enables per-shard write pacing on that shard only (leaving
// unrelated shards unpaced), drains to InSync in a single session without
// livelock, and releases pacing immediately at InSync.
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
			// Build an initial backlog larger than TailMaxRecords so Phase 3a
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
			if cl.primary.replica.CatchupPacingActive() {
				observedPacing.Store(true)
			}
			if otherShardRep.IsCatchupPacingActive() {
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
	if waits := cl.primary.replica.CatchupPacingWaitCount(); waits == 0 {
		t.Fatalf("expected primary pacing wait count > 0, got 0")
	}
	if observedOtherPaced.Load() || otherShardRep.CatchupPacingWaitCount() != 0 {
		t.Fatalf("unrelated shard 2 was falsely paced: active=%v waits=%d",
			observedOtherPaced.Load(), otherShardRep.CatchupPacingWaitCount())
	}
	if cl.primary.replica.CatchupPacingActive() {
		t.Fatalf("expected pacing to be OFF once follower reached InSync, stats=%+v",
			cl.primary.replica.CatchupPacingStats())
	}
	cl.assertParity()
}

// TestCatchupPacingFastReplayNeverFalselyPaced verifies Design A3 (revised)
// clause (e): when follower replay rate strictly exceeds primary write rate
// and (head - applied) shrinks each pass, primary write pacing must NEVER
// activate.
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
			if cl.primary.replica.CatchupPacingActive() {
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
	if observedPacing.Load() || cl.primary.replica.CatchupPacingWaitCount() != 0 {
		t.Fatalf("fast replay must never falsely trigger pacing: observedActive=%v waits=%d stats=%+v",
			observedPacing.Load(), cl.primary.replica.CatchupPacingWaitCount(), cl.primary.replica.CatchupPacingStats())
	}
	cl.assertParity()
}

// TestCatchupPacingStalledFollowerAbortsAndReleasesPacing verifies Design A3
// (revised) clause (d) critical guardrails:
//   - A stalled follower while paced trips CatchupStallTimeout promptly (1x
//     window), aborts the session, and releases pacing immediately (unblocking
//     waiting primary writers).
//   - A disconnected follower whose live stream fails aborts immediately and
//     releases pacing.
//   - Paced writes respect context cancellation and Replicator.Stop() promptly.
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

		// Baseline + 3 non-shrinking Phase 3a passes with advancing appliedLSN
		// activate pacing on the primary.
		applied := startResp.SnapLSN
		checkProgress := func(lsn uint64) CatchupChunkRespMsg {
			return cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
				ShardID:   cl.shardID,
				SessionID: startResp.SessionID,
				Offset:    int64(lsn),
				Length:    catchupPhase3aCheckLen,
			})
		}
		if resp := checkProgress(applied); !resp.OK || resp.EOF {
			t.Fatalf("baseline check: want OK=true EOF=false, got %+v", resp)
		}
		for pass := range catchupPhase3aPaceAfterNoShrink {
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
		if !cl.primary.replica.CatchupPacingActive() {
			t.Fatalf("expected pacing active after %d non-shrinking passes", catchupPhase3aPaceAfterNoShrink)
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
		for cl.primary.replica.CatchupPacingWaitCount() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if cl.primary.replica.CatchupPacingWaitCount() == 0 {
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
		for (cl.primary.replica.ActiveCatchupSessions() > 0 || cl.primary.replica.CatchupPacingActive()) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if cl.primary.replica.ActiveCatchupSessions() != 0 {
			t.Fatalf("expected stalled session aborted at 1x StallTimeout, still have %d active",
				cl.primary.replica.ActiveCatchupSessions())
		}
		if cl.primary.replica.CatchupPacingActive() {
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
		cl.primary.replica.Replicator().SetCatchupSessionPacing(startResp.SessionID, 10*time.Millisecond)
		if !cl.primary.replica.CatchupPacingActive() {
			t.Fatal("expected pacing active")
		}

		// Disconnect follower so the live stream fails on the next write.
		cl.mt.Partition(cl.primary.addr, cl.follower.addr)
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatalf("writeOne to trigger live stream failure: %v", err)
		}

		deadline := time.Now().Add(2 * time.Second)
		for (cl.primary.replica.ActiveCatchupSessions() > 0 || cl.primary.replica.CatchupPacingActive()) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if cl.primary.replica.ActiveCatchupSessions() != 0 || cl.primary.replica.CatchupPacingActive() {
			t.Fatalf("expected disconnect to abort session and release pacing: sessions=%d active=%v",
				cl.primary.replica.ActiveCatchupSessions(), cl.primary.replica.CatchupPacingActive())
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

		rep.SetCatchupSessionPacing(99, 50*time.Millisecond)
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
		for rep.CatchupPacingWaitCount() == 0 && time.Now().Before(deadline) {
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
		for rep.CatchupPacingWaitCount() < 2 && time.Now().Before(deadline) {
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
		if rep.IsCatchupPacingActive() {
			t.Fatal("expected pacing inactive after Replicator.Stop()")
		}
	})
}

// TestCatchupPacingNeedCatchupSessionStartsPaced verifies Design A3 (revised)
// clauses (c) and (d): when an expanding follower is evicted from Tail
// (need_catchup), pacing stays off while idle, the retry catchup session starts
// with pacing active immediately at HandleCatchupStart, and pacing releases as
// soon as the follower reaches InSync.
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
				if cl.primary.replica.CatchupPacingActive() {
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
	if cl.primary.replica.CatchupPacingActive() {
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
	if cl.primary.replica.CatchupPacingActive() {
		t.Fatalf("expected pacing OFF after reaching InSync, stats=%+v", cl.primary.replica.CatchupPacingStats())
	}
	if rep.IsPeerNeedCatchupPaced(cl.follower.id) {
		t.Fatal("expected needCatchupPaced latch cleared once follower reached InSync")
	}
	cl.assertParity()
}

// TestCatchupPacingBudgetExpiryStartsPacingInsteadOfClosing verifies Design A3
// (revised) clause (b): when Phase 3a exhausts its pass budget while gap is
// still shrinking (noShrinkPasses == 0) but > CloseAt, the primary keeps
// Stream 0 open (EOF=false) and activates write pacing instead of closing into
// a guaranteed Tail miss.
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

	// Build a gap larger than CloseAt (8) + catchupPhase3aUnpacedPassBudget (16).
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
			Length:    catchupPhase3aCheckLen,
		})
	}

	// Baseline report.
	if resp := check(applied); !resp.OK || resp.EOF {
		t.Fatalf("baseline: want OK=true EOF=false, got %+v", resp)
	}

	// Shrink gap strictly by 1 record per pass (noShrinkPasses stays 0!) until
	// the pass budget expires.
	for pass := 1; pass <= catchupPhase3aUnpacedPassBudget; pass++ {
		cl.clk.Advance(time.Millisecond)
		applied++
		resp := check(applied)
		if !resp.OK {
			t.Fatalf("pass %d failed: %+v", pass, resp)
		}
		if resp.EOF {
			t.Fatalf("pass %d closed early with gap > CloseAt", pass)
		}
		if pass < catchupPhase3aUnpacedPassBudget && cl.primary.replica.CatchupPacingActive() {
			t.Fatalf("pacing activated prematurely at pass %d before budget expiry", pass)
		}
	}

	if !cl.primary.replica.CatchupPacingActive() {
		t.Fatal("expected pacing to activate on Phase 3a pass budget expiry instead of closing")
	}

	// Once follower drains to gap <= CloseAt, primary signals EOF=true (safe to close).
	head := cl.primary.replica.primaryCatchupHeadLSN()
	closeAt := cl.primary.replica.catchupCloseAtRecords()
	resp := check(head - closeAt)
	if !resp.OK || !resp.EOF {
		t.Fatalf("converged check: want OK=true EOF=true, got %+v", resp)
	}
	// Pacing stays active until CatchupDone/InSync or abort (clause d).
	if !cl.primary.replica.CatchupPacingActive() {
		t.Fatal("expected pacing to remain active through Phase 3b until CatchupDone/InSync or abort")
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
	if cl.primary.replica.CatchupPacingActive() {
		t.Fatal("expected pacing released immediately on CatchupDone(Abort)")
	}
}

// TestCatchupPacingAbortVsSetNoStuckPacing is a -race regression test verifying
// that racing activateCatchupSessionPacing, handleCatchupPhase3aCheck, and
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
		// Mark snapshot files served so the session is in Phase 3 (4x watchdog
		// window while unpaced) before advancing past the 1x time budget.
		sess.markAllFilesServed(cl.clk.MonoNow())

		// Prime Phase 3a start and advance past timeBudget so both keepalive
		// and Phase 3a checks will attempt to enable pacing.
		cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: sid,
			Offset:    int64(startResp.SnapLSN),
			Length:    catchupPhase3aCheckLen,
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
				Length:    catchupPhase3aCheckLen,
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

// TestCatchupPacingMonoNowZeroTimeBudget verifies that Phase 3a starting at
// SimClock.MonoNow() == 0 activates time-budget pacing identically to
// MonoNow() > 0 (both via Phase 3a check and via replay keepalive) and computes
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

		// Baseline Phase 3a check at MonoNow() == 0 records hasPhase3aStart=true,
		// phase3aStartMono=0, hasPrevGap=true, prevProgressMono=0.
		resp := cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: startResp.SessionID,
			Offset:    int64(startResp.SnapLSN),
			Length:    catchupPhase3aCheckLen,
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
			t.Fatalf("expected keepalive time-budget pacing active when Phase 3a started at MonoNow()==0, stats=%+v", stats)
		}
		wantInterval := cl.primary.replica.catchupMaxPaceInterval()
		if stats.Interval != wantInterval {
			t.Fatalf("keepalive pacing interval = %v, want %v (dt from prevProgressMono==0)", stats.Interval, wantInterval)
		}
	})

	t.Run("phase3a_check_at_mono_zero", func(t *testing.T) {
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
			Length:    catchupPhase3aCheckLen,
		}); !resp.OK || resp.EOF {
			t.Fatalf("baseline check: %+v", resp)
		}

		// Advance past timeBudget and report a shrinking pass (noShrinkPasses == 0).
		cl.clk.Advance(stallTimeout)
		if resp := cl.primary.replica.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID:   cl.shardID,
			SessionID: startResp.SessionID,
			Offset:    int64(startResp.SnapLSN + 2),
			Length:    catchupPhase3aCheckLen,
		}); !resp.OK || resp.EOF {
			t.Fatalf("second check: %+v", resp)
		}
		if !cl.primary.replica.CatchupPacingActive() {
			t.Fatal("expected Phase 3a time-budget pacing active when started at MonoNow()==0")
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
		primary.replica.Replicator().SetCatchupSessionPacing(startResp.SessionID, 15*time.Millisecond)
		if !primary.replica.CatchupPacingActive() {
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
		rep.SetCatchupSessionPacing(9201, 20*time.Millisecond)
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
		rep.SetCatchupSessionPacing(9301, 20*time.Millisecond)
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
		for (!acked.Load() || rep.IsCatchupPacingActive()) && time.Now().Before(deadline) {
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

// TestCatchupPacingIntervalDecreaseClampsNextMono verifies that when the active
// pacing interval drops (e.g., a slower catchup session ends while a faster one
// remains), recomputePacingLocked clamps pacingNextMono to now+maxInterval so
// woken writers do not spin for the old slower interval or inflate waitCount.
func TestCatchupPacingIntervalDecreaseClampsNextMono(t *testing.T) {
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

	rep.SetCatchupSessionPacing(1, 50*time.Millisecond)
	rep.SetCatchupSessionPacing(2, 5*time.Millisecond)

	// First call succeeds immediately at now=0 and sets pacingNextMono=50ms.
	if err := rep.waitCatchupPace(context.Background()); err != nil {
		t.Fatalf("first waitCatchupPace: %v", err)
	}

	// Second call blocks waiting for pacingNextMono=50ms.
	done := make(chan error, 1)
	go func() {
		done <- rep.waitCatchupPace(context.Background())
	}()
	deadline := time.Now().Add(time.Second)
	for rep.CatchupPacingWaitCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if rep.CatchupPacingWaitCount() < 1 {
		t.Fatal("expected second waitCatchupPace to block")
	}

	// Advance 1ms and remove the slow 50ms session; remaining interval is 5ms,
	// so pacingNextMono must clamp from 50ms down to 1ms + 5ms = 6ms.
	clk.Advance(time.Millisecond)
	rep.ClearCatchupSessionPacing(1)

	rep.pacingMu.Lock()
	gotNext := rep.pacingNextMono
	rep.pacingMu.Unlock()
	if gotNext != 6*time.Millisecond {
		t.Fatalf("pacingNextMono = %v, want 6ms after clamping to now+maxInterval", gotNext)
	}

	// Advancing by 5ms (to now=6ms, well before the old 50ms!) must unblock
	// the writer immediately without spinning.
	clk.Advance(5 * time.Millisecond)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waitCatchupPace returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("writer did not unblock at clamped pacingNextMono (6ms)")
	}
	if waits := rep.CatchupPacingWaitCount(); waits > 2 {
		t.Fatalf("expected <= 2 pacing waits after interval decrease, got %d", waits)
	}
}

// TestCatchupPacingMonotonicIntervalAndRetryLatchSurvivesAbort verifies:
//   - paceInterval stays non-decreasing once paced (no sawtooth oscillation on a
//     single fast shrinking batch).
//   - needCatchupPaced latch stays active across an aborted retry session until
//     the peer actually reaches InSync (aligned with CatchupSession.tla).
func TestCatchupPacingMonotonicIntervalAndRetryLatchSurvivesAbort(t *testing.T) {
	cl := newPacingCluster(t, 32, 128, 5*time.Second)
	cl.seedCold(2)

	// 1. Non-decreasing paceInterval while already paced.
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
			Length:    catchupPhase3aCheckLen,
		})
	}
	if resp := check(applied); !resp.OK || resp.EOF {
		t.Fatalf("baseline: %+v", resp)
	}
	// Trigger pacing with slow non-shrinking passes (dt=20ms, dRecs=1 -> 40ms).
	for range catchupPhase3aPaceAfterNoShrink {
		cl.clk.Advance(20 * time.Millisecond)
		applied++
		if err := cl.writeOne(cl.ctx); err != nil {
			t.Fatalf("writeOne: %v", err)
		}
		if resp := check(applied); !resp.OK || resp.EOF {
			t.Fatalf("slow pass: %+v", resp)
		}
	}
	pacedBefore := cl.primary.replica.CatchupPacingStats().Interval
	if pacedBefore <= minCatchupPaceInterval {
		t.Fatalf("expected paced interval > %v, got %v", minCatchupPaceInterval, pacedBefore)
	}
	// Now report a very fast shrinking batch (dt=1ms, dRecs=10 -> measured=min).
	// paceInterval must NOT decrease below pacedBefore.
	cl.clk.Advance(time.Millisecond)
	applied += 10
	if resp := check(applied); !resp.OK || resp.EOF {
		t.Fatalf("fast shrinking pass: %+v", resp)
	}
	pacedAfter := cl.primary.replica.CatchupPacingStats().Interval
	if pacedAfter < pacedBefore {
		t.Fatalf("paceInterval decreased from %v to %v on fast shrinking batch (sawtooth regression)", pacedBefore, pacedAfter)
	}
	cl.primary.replica.abortCatchupSession(startResp.SessionID, ErrCatchupAborted)

	// 2. needCatchupPaced latch survives an aborted retry session.
	rep := cl.primary.replica.Replicator()
	rep.MarkPeerNeedCatchupPaced(cl.follower.id)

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
	if !cl.primary.replica.CatchupPacingActive() {
		t.Fatal("expected retry1 to start paced")
	}
	// Abort retry1 before CatchupDone.
	cl.primary.replica.abortCatchupSession(retry1.SessionID, ErrCatchupAborted)
	if cl.primary.replica.CatchupPacingActive() {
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
	if !cl.primary.replica.CatchupPacingActive() {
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

// TestCatchupPacingPhase3aChecksGapWhenStream0NotInitialized verifies that full
// catchup always queries the primary's Phase 3a gap check on pass 0 even when
// the first Stream 0 batch has not yet arrived (!recv.initialized), preventing
// premature Stream 0 closure into a Tail miss on an active shard.
func TestCatchupPacingPhase3aChecksGapWhenStream0NotInitialized(t *testing.T) {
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
		holdOnce           sync.Once
	)
	cl.mt.Register(cl.follower.addr, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgCatchupLiveBatch {
			holdOnce.Do(func() {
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
			if req, err := DecodeCatchupChunkReq(payload); err == nil && req.Filename == "" && req.Length == catchupPhase3aCheckLen {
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
			// in flight so !recv.initialized on entry to Phase 3a.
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
		t.Fatal("expected Phase 3a check RPC on pass 0 even while !recv.initialized")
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
