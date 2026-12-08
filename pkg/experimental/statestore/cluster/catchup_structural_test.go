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

	"github.com/inngest/inngest/pkg/experimental/statestore/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

type structuralCatchupNode struct {
	id       string
	addr     string
	eng      *engine.Engine
	walCoord *wal.NodeWALCoordinator
	replica  *Replica
}

func (n *structuralCatchupNode) close() {
	if n.replica != nil {
		n.replica.Stop()
	}
	if n.eng != nil {
		_ = n.eng.Close()
	}
	if n.walCoord != nil {
		_ = n.walCoord.Close()
	}
}

type structuralNodeOpts struct {
	shardID             uint32
	tailMaxRecords      int
	catchupLiveBufSize  int
	catchupStallTimeout time.Duration
	catchupSem          chan struct{}
	onPeerNeedCatchup   func(peerID string, ack ReplAckMsg)
}

func newStructuralCatchupNode(
	t *testing.T,
	nodeID string,
	seed uint64,
	clk sys.Clock,
	coord Coordinator,
	mt *MemTransport,
	opts structuralNodeOpts,
) *structuralCatchupNode {
	t.Helper()
	if opts.shardID == 0 {
		opts.shardID = 1
	}
	walFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 100))

	w, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(64<<10),
	)
	if err != nil {
		t.Fatalf("open wal %s: %v", nodeID, err)
	}
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	reclaimer := NewDeferredReclaimer()

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(opts.shardID),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxOverflowBytes(32<<20),
		engine.WithMaxRuns(4096),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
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

	addr := nodeID + ":9000"
	rep, err := NewReplica(ReplicaConfig{
		ShardID:             opts.shardID,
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
		TailMaxRecords:      opts.tailMaxRecords,
		CatchupLiveBufSize:  opts.catchupLiveBufSize,
		CatchupStallTimeout: opts.catchupStallTimeout,
		CatchupSem:          opts.catchupSem,
		OnPeerNeedCatchup:   opts.onPeerNeedCatchup,
	})
	if err != nil {
		_ = eng.Close()
		_ = walCoord.Close()
		t.Fatalf("new replica %s: %v", nodeID, err)
	}
	mt.Register(addr, rep.HandleRPC)
	return &structuralCatchupNode{
		id:       nodeID,
		addr:     addr,
		eng:      eng,
		walCoord: walCoord,
		replica:  rep,
	}
}

func makeStructuralRunID(n uint64) ulid.ULID {
	var id ulid.ULID
	id[0] = byte(n >> 56)
	id[1] = byte(n >> 48)
	id[2] = byte(n >> 40)
	id[3] = byte(n >> 32)
	id[4] = byte(n >> 24)
	id[5] = byte(n >> 16)
	id[6] = byte(n >> 8)
	id[7] = byte(n)
	return id
}

func structuralCreateRun(ctx context.Context, eng *engine.Engine, n uint64, label string) (ulid.ULID, error) {
	id := makeStructuralRunID(n)
	ev := []byte(fmt.Sprintf(`{"name":"ev","data":{"label":%q}}`, label))
	_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id},
		Events: [][]byte{ev},
	})
	return id, err
}

func waitStructuralCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

func setupRF1PrimaryAndCatchupFollower(
	t *testing.T,
	clk *sim.SimClock,
	coord *MemCoordinator,
	mt *MemTransport,
	pOpts, fOpts structuralNodeOpts,
) (*structuralCatchupNode, *structuralCatchupNode) {
	t.Helper()
	ctx := context.Background()
	n1 := newStructuralCatchupNode(t, "node-1", 11001, clk, coord, mt, pOpts)
	n2 := newStructuralCatchupNode(t, "node-2", 11002, clk, coord, mt, fOpts)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "node-1", Addr: n1.addr, AZ: "az-a", BootID: "boot-node-1"},
			{ID: "node-2", Addr: n2.addr, AZ: "az-b", BootID: "boot-node-2"},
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

	tblRF1, err := coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        1,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         follower.id,
	})
	if err != nil {
		t.Fatalf("CmdShrinkInSync: %v", err)
	}
	if err := follower.replica.ApplyTable(ctx, tblRF1); err != nil {
		t.Fatalf("follower ApplyTable: %v", err)
	}
	if err := primary.replica.ApplyTable(ctx, tblRF1); err != nil {
		t.Fatalf("primary ApplyTable: %v", err)
	}
	sent := primary.replica.OnReportSent()
	primary.replica.OnReportAck(sent, 30*time.Second, clk.NowMS())
	return primary, follower
}

// TestCatchupPhase3DoesNotSelfAbortOnLiveWrites verifies the P0-1 structural
// invariant: once the follower closes Stream 0 for Phase 3 replay/done and
// returns catchupClosingReason, the primary detaches the tail subscriber
// immediately so a burst of 500+ primary writes (>> CatchupLiveBufSize=8)
// produces 0 tail overflows, 0 aborts, and cleanly expands the follower to InSync.
func TestCatchupPhase3DoesNotSelfAbortOnLiveWrites(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := NewMemTransport(clk)

	// Tiny live buffer (8 records) amplifies the P0-1 unread-channel overflow bug.
	primary, follower := setupRF1PrimaryAndCatchupFollower(
		t, clk, coord, mt,
		structuralNodeOpts{shardID: 1, catchupLiveBufSize: 8, tailMaxRecords: 4096},
		structuralNodeOpts{shardID: 1},
	)
	defer primary.close()
	defer follower.close()

	// Seed cold blocks so full 3-phase catchup runs.
	for i := uint64(1); i <= 6; i++ {
		id, err := structuralCreateRun(ctx, primary.eng, 100+i, fmt.Sprintf("seed-%d", i))
		if err != nil {
			t.Fatalf("seed create %d: %v", i, err)
		}
		if err := primary.eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun %d: %v", i, err)
		}
	}

	var (
		burstOnce sync.Once
		burstErr  atomic.Value
		nextID    atomic.Uint64
	)
	nextID.Store(1000)

	// Hook after recv.closing=true (before CatchupDone): trigger one live write
	// so primary receives catchupClosingReason, then immediately burst 550+
	// primary writes (>> buffer size 8). Without P0-1's detach-on-closing fix,
	// primary leaves sub.ch attached with no reader and overflows on write #10,
	// guaranteeing HandleCatchupDone aborts with ErrCatchupStalled.
	sim.SetPointHook(func(point string) {
		if point != "replica.catchup.before_done_rpc" {
			return
		}
		burstOnce.Do(func() {
			// First write triggers Stream 0 delivery -> follower replies catchupClosingReason.
			if _, err := structuralCreateRun(ctx, primary.eng, nextID.Add(1), "trigger-close"); err != nil {
				burstErr.Store(err)
				return
			}
			// Give runCatchupLiveStream a brief moment to receive catchupClosingReason and detach.
			deadline := time.Now().Add(50 * time.Millisecond)
			for time.Now().Before(deadline) {
				if primary.replica.Tail().Stats().Subscribers == 0 {
					break
				}
				time.Sleep(time.Millisecond)
			}
			// Now burst 550 writes >> CatchupLiveBufSize(8) while follower has not sent CatchupDone yet!
			for i := range 550 {
				if _, err := structuralCreateRun(ctx, primary.eng, nextID.Add(1), fmt.Sprintf("phase3-burst-%d", i)); err != nil {
					burstErr.Store(err)
					return
				}
			}
		})
	})
	defer sim.SetPointHook(nil)

	catchupFS := sim.NewSimFS(sim.NewRand(12001))
	if err := follower.replica.RunFullCatchup(ctx, primary.addr, catchupFS); err != nil {
		t.Fatalf("RunFullCatchup failed (P0-1 regression): %v", err)
	}
	if v := burstErr.Load(); v != nil {
		t.Fatalf("primary burst write failed: %v", v)
	}

	if got := primary.replica.Tail().OverflowedSubscribers(); got != 0 {
		t.Fatalf("primary tail OverflowedSubscribers = %d, want 0", got)
	}
	if got := primary.replica.ActiveCatchupSessions(); got != 0 {
		t.Fatalf("primary ActiveCatchupSessions = %d, want 0", got)
	}

	waitStructuralCondition(t, 5*time.Second, "follower expanded into InSync", func() bool {
		r, _ := coord.Table().Shard(1)
		return slices.Contains(r.InSync, follower.id)
	})

	_, pLSN, _, pHash := primary.eng.WALState()
	waitStructuralCondition(t, 5*time.Second, "follower WAL parity after 550+ Phase 3 writes", func() bool {
		_, fLSN, _, _ := follower.eng.WALState()
		return fLSN >= pLSN
	})
	_, fLSN, _, fHash := follower.eng.WALState()
	if fLSN != pLSN || fHash != pHash {
		t.Fatalf("WAL mismatch: follower=(%d, 0x%x) primary=(%d, 0x%x)", fLSN, fHash, pLSN, pHash)
	}
}

// TestCatchupLargeReplayDoesNotEvictTailBeforeRegisterExpanding verifies the
// P0-2 structural invariant: with a tiny primary TailMaxRecords=64, heavy live
// writes arriving during Phase 2 and Phase 3 replay are iteratively drained
// while Stream 0 remains open, keeping appliedLSN+1 inside primary's Tail when
// RegisterExpanding runs so the follower expands to InSync on the first try
// with zero NeedCatchup retries.
func TestCatchupLargeReplayDoesNotEvictTailBeforeRegisterExpanding(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := NewMemTransport(clk)

	var needCatchupCount atomic.Int32
	primary, follower := setupRF1PrimaryAndCatchupFollower(
		t, clk, coord, mt,
		structuralNodeOpts{
			shardID:            1,
			tailMaxRecords:     64,
			catchupLiveBufSize: 512,
			onPeerNeedCatchup: func(_ string, _ ReplAckMsg) {
				needCatchupCount.Add(1)
			},
		},
		structuralNodeOpts{shardID: 1},
	)
	defer primary.close()
	defer follower.close()

	for i := uint64(1); i <= 5; i++ {
		id, err := structuralCreateRun(ctx, primary.eng, 200+i, fmt.Sprintf("p02-seed-%d", i))
		if err != nil {
			t.Fatalf("seed create %d: %v", i, err)
		}
		if err := primary.eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun %d: %v", i, err)
		}
	}

	var (
		phase2BurstOnce sync.Once
		inPhase3Replay  atomic.Bool
		phase3Writes    atomic.Int32
		writeErr        atomic.Value
		nextID          atomic.Uint64
	)
	nextID.Store(2000)

	// 1) During Phase 2 (before_install), burst 120 live writes (> TailMaxRecords=64)
	//    so catchupWAL holds a large backlog.
	// 2) Once Phase 3 replay begins, each replayed record triggers a concurrent
	//    primary write (up to 90 writes > TailMaxRecords=64). Without P0-2's
	//    iterative pre-close replay while Stream 0 stays open, those 90 writes
	//    would evict appliedLSN+1 from the 64-record Tail before CatchupDone!
	sim.SetPointHook(func(point string) {
		switch point {
		case "replica.catchup.before_install":
			phase2BurstOnce.Do(func() {
				for i := range 120 {
					if _, err := structuralCreateRun(ctx, primary.eng, nextID.Add(1), fmt.Sprintf("p2-live-%d", i)); err != nil {
						writeErr.Store(err)
						return
					}
				}
				// Wait for Stream 0 to deliver the Phase 2 backlog into catchupWAL.
				_, pLSN, _, _ := primary.eng.WALState()
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					follower.replica.catchupRecvMu.Lock()
					recv := follower.replica.catchupRecv
					follower.replica.catchupRecvMu.Unlock()
					if recv != nil {
						recv.mu.Lock()
						got := recv.lastLSN
						recv.mu.Unlock()
						if got >= pLSN {
							break
						}
					}
					time.Sleep(time.Millisecond)
				}
			})
		case "replica.catchup.before_replay_live":
			inPhase3Replay.Store(true)
		case "engine.apply.after_record":
			if !inPhase3Replay.Load() {
				return
			}
			n := phase3Writes.Add(1)
			if n <= 90 {
				if _, err := structuralCreateRun(ctx, primary.eng, nextID.Add(1), fmt.Sprintf("p3-live-%d", n)); err != nil {
					writeErr.Store(err)
				}
			}
		case "replica.catchup.before_done_rpc":
			inPhase3Replay.Store(false)
		}
	})
	defer sim.SetPointHook(nil)

	catchupFS := sim.NewSimFS(sim.NewRand(12002))
	if err := follower.replica.RunFullCatchup(ctx, primary.addr, catchupFS); err != nil {
		t.Fatalf("RunFullCatchup failed: %v", err)
	}
	if v := writeErr.Load(); v != nil {
		t.Fatalf("concurrent write failed: %v", v)
	}
	if got := phase3Writes.Load(); got < 90 {
		t.Fatalf("expected >= 90 primary writes during Phase 3 replay, got %d", got)
	}

	waitStructuralCondition(t, 5*time.Second, "follower expanded into InSync on first try", func() bool {
		r, _ := coord.Table().Shard(1)
		return slices.Contains(r.InSync, follower.id)
	})

	if got := needCatchupCount.Load(); got != 0 {
		t.Fatalf("primary saw %d NeedCatchup retries after CatchupDone (Tail evicted appliedLSN+1; P0-2 regression)", got)
	}

	_, pLSN, _, pHash := primary.eng.WALState()
	waitStructuralCondition(t, 5*time.Second, "follower WAL parity", func() bool {
		_, fLSN, _, _ := follower.eng.WALState()
		return fLSN >= pLSN
	})
	_, fLSN, _, fHash := follower.eng.WALState()
	if fLSN != pLSN || fHash != pHash {
		t.Fatalf("WAL mismatch: follower=(%d, 0x%x) primary=(%d, 0x%x)", fLSN, fHash, pLSN, pHash)
	}
}

// TestCatchupRPCTimeoutUnblocksStalledPrimary verifies P2-2 and MEDIUM #6:
// hung CatchupStart (4*CatchupStallTimeout), CatchupBlockChunk (1x), and
// CatchupDone (1x) RPCs each time out cleanly at their bound with
// context.DeadlineExceeded, release CatchupSem, and emit the matching follower
// catchup_failures_total reason.
func TestCatchupRPCTimeoutUnblocksStalledPrimary(t *testing.T) {
	cases := []struct {
		name         string
		hangMsgID    uint8
		timeoutMult  int
		expectReason string
	}{
		{name: "catchup_start_hangs", hangMsgID: MsgCatchupStartReq, timeoutMult: 4, expectReason: catchupFailStartRPC},
		{name: "catchup_chunk_hangs", hangMsgID: MsgCatchupBlockChunkReq, timeoutMult: 1, expectReason: catchupFailChunkCopy},
		{name: "catchup_done_hangs", hangMsgID: MsgCatchupDoneReq, timeoutMult: 1, expectReason: catchupFailDoneRPC},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			coord := NewMemCoordinator(clk)
			defer func() { _ = coord.Close() }()
			mt := NewMemTransport(clk)

			sem := make(chan struct{}, 1)
			primary, follower := setupRF1PrimaryAndCatchupFollower(
				t, clk, coord, mt,
				structuralNodeOpts{shardID: 1, catchupStallTimeout: 100 * time.Millisecond},
				structuralNodeOpts{shardID: 1, catchupStallTimeout: 100 * time.Millisecond, catchupSem: sem},
			)
			defer primary.close()
			defer follower.close()

			// Seed a cold block so chunk copy runs.
			id, err := structuralCreateRun(ctx, primary.eng, 3001, "rpc-timeout-seed")
			if err != nil {
				t.Fatalf("seed create: %v", err)
			}
			if err := primary.eng.FlushRun(id); err != nil {
				t.Fatalf("FlushRun: %v", err)
			}

			hungEntered := make(chan struct{}, 1)
			var hungOnce sync.Once
			mt.Register(primary.addr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
				if msgID == tc.hangMsgID {
					if msgID == MsgCatchupDoneReq {
						// Do not hang the deferred Abort=true cleanup call.
						if req, derr := DecodeCatchupDoneReq(payload); derr == nil && req.Abort {
							return primary.replica.HandleRPC(rpcCtx, msgID, payload)
						}
					}
					var shouldHang bool
					hungOnce.Do(func() { shouldHang = true })
					if shouldHang {
						hungEntered <- struct{}{}
						<-rpcCtx.Done()
						return 0, nil, rpcCtx.Err()
					}
				}
				return primary.replica.HandleRPC(rpcCtx, msgID, payload)
			})

			tags := map[string]string{
				"shard_kind": "run",
				"kind":       "full",
				"role":       catchupRoleFollower,
				"reason":     tc.expectReason,
			}
			beforeFail, _ := clusterMetricValue(t, "inngest_statestore_catchup_failures_total", tags)

			errCh := make(chan error, 1)
			go func() {
				catchupFS := sim.NewSimFS(sim.NewRand(13001))
				errCh <- follower.replica.RunFullCatchup(ctx, primary.addr, catchupFS)
			}()

			select {
			case <-hungEntered:
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for hung RPC msgID=%d", tc.hangMsgID)
			}

			if tc.timeoutMult > 1 {
				// Advance past 1x CatchupStallTimeout (100ms) and verify
				// MsgCatchupStartReq does NOT prematurely time out before 4x.
				clk.Advance(150 * time.Millisecond)
				select {
				case gotErr := <-errCh:
					t.Fatalf("MsgCatchupStartReq timed out prematurely before 4*CatchupStallTimeout: %v", gotErr)
				case <-time.After(30 * time.Millisecond):
				}
				// Advance past 4*CatchupStallTimeout (400ms total).
				clk.Advance(300 * time.Millisecond)
			} else {
				// Advance simulated clock past CatchupStallTimeout (100ms).
				clk.Advance(150 * time.Millisecond)
			}

			select {
			case gotErr := <-errCh:
				if !errors.Is(gotErr, context.DeadlineExceeded) {
					t.Fatalf("expected context.DeadlineExceeded, got %v", gotErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("RunFullCatchup remained blocked past CatchupStallTimeout on msgID=%d", tc.hangMsgID)
			}

			if got := len(sem); got != 0 {
				t.Fatalf("CatchupSem leaked %d slot(s) after RPC timeout", got)
			}

			afterFail, _ := clusterMetricValue(t, "inngest_statestore_catchup_failures_total", tags)
			if afterFail <= beforeFail {
				t.Fatalf("catchup_failures_total(%v) did not increment: before=%d after=%d", tags, beforeFail, afterFail)
			}
		})
	}
}

type syncCountingFS struct {
	inner          sys.FileStore
	fdatasyncCalls atomic.Int64
	syncDirCalls   atomic.Int64
}

type syncCountingFile struct {
	sys.File
	fs *syncCountingFS
}

func (f *syncCountingFile) Fdatasync() error {
	f.fs.fdatasyncCalls.Add(1)
	return f.File.Fdatasync()
}

func (s *syncCountingFS) Open(name string) (sys.File, error) {
	f, err := s.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &syncCountingFile{File: f, fs: s}, nil
}

func (s *syncCountingFS) Remove(name string) error { return s.inner.Remove(name) }
func (s *syncCountingFS) Rename(oldName, newName string) error {
	return s.inner.Rename(oldName, newName)
}
func (s *syncCountingFS) List() ([]string, error) { return s.inner.List() }
func (s *syncCountingFS) SyncDir() error {
	s.syncDirCalls.Add(1)
	return s.inner.SyncDir()
}

// TestCatchupDisableSyncAndFailureMetrics verifies:
//   - ephemeral catchupWAL runs with WithDisableSync(true) (0 Fdatasync calls
//     across live Stream 0 batches);
//   - HandleCatchupStart rejections record catchup_failures_total for both
//     primary and follower even though transferStarted is false;
//   - Tail subscriber overflow increments Tail.OverflowedSubscribers(),
//     tail_subscriber_overflows_total, and primary catchup_failures_total with
//     reason="tail_overflow".
func TestCatchupDisableSyncAndFailureMetrics(t *testing.T) {
	t.Run("catchup_wal_disables_fsync", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		primary, follower := setupRF1PrimaryAndCatchupFollower(
			t, clk, coord, mt,
			structuralNodeOpts{shardID: 1},
			structuralNodeOpts{shardID: 1},
		)
		defer primary.close()
		defer follower.close()

		id, err := structuralCreateRun(ctx, primary.eng, 4001, "nosync-seed")
		if err != nil {
			t.Fatalf("seed create: %v", err)
		}
		if err := primary.eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}

		var (
			liveOnce sync.Once
			liveErr  atomic.Value
		)
		sim.SetPointHook(func(point string) {
			if point != "replica.catchup.before_install" {
				return
			}
			liveOnce.Do(func() {
				for i := uint64(1); i <= 25; i++ {
					if _, err := structuralCreateRun(ctx, primary.eng, 4100+i, fmt.Sprintf("nosync-live-%d", i)); err != nil {
						liveErr.Store(err)
						return
					}
				}
				_, pLSN, _, _ := primary.eng.WALState()
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					follower.replica.catchupRecvMu.Lock()
					recv := follower.replica.catchupRecv
					follower.replica.catchupRecvMu.Unlock()
					if recv != nil {
						recv.mu.Lock()
						got := recv.lastLSN
						recv.mu.Unlock()
						if got >= pLSN {
							break
						}
					}
					time.Sleep(time.Millisecond)
				}
			})
		})
		defer sim.SetPointHook(nil)

		countingFS := &syncCountingFS{inner: sim.NewSimFS(sim.NewRand(14001))}
		if err := follower.replica.RunFullCatchup(ctx, primary.addr, countingFS); err != nil {
			t.Fatalf("RunFullCatchup: %v", err)
		}
		if v := liveErr.Load(); v != nil {
			t.Fatalf("live write error: %v", v)
		}
		if got := countingFS.fdatasyncCalls.Load(); got != 0 {
			t.Fatalf("catchupWAL performed %d Fdatasync calls, want 0 (WithDisableSync(true))", got)
		}

		waitStructuralCondition(t, 3*time.Second, "follower expanded into InSync", func() bool {
			r, _ := coord.Table().Shard(1)
			return slices.Contains(r.InSync, follower.id)
		})
	})

	t.Run("start_rejection_and_tail_overflow_metrics", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		primary, follower := setupRF1PrimaryAndCatchupFollower(
			t, clk, coord, mt,
			structuralNodeOpts{shardID: 1, catchupLiveBufSize: 2},
			structuralNodeOpts{shardID: 1},
		)
		defer primary.close()
		defer follower.close()

		// 1. HandleCatchupStart rejection: send RunFullCatchup to the follower itself
		//    (not primary!) so primary-side HandleCatchupStart rejects with ErrNotPrimary
		//    and follower sees !startResp.OK while transferStarted == false.
		primaryStartRejTags := map[string]string{
			"shard_kind": "run",
			"kind":       "full",
			"role":       catchupRolePrimary,
			"reason":     catchupFailStartRejected,
		}
		followerStartRejTags := map[string]string{
			"shard_kind": "run",
			"kind":       "full",
			"role":       catchupRoleFollower,
			"reason":     catchupFailStartRejected,
		}
		beforePrimStartRej, _ := clusterMetricValue(t, "inngest_statestore_catchup_failures_total", primaryStartRejTags)
		beforeFollStartRej, _ := clusterMetricValue(t, "inngest_statestore_catchup_failures_total", followerStartRejTags)

		// Register a separate non-primary node to reject HandleCatchupStart cleanly.
		nonPrimary := newStructuralCatchupNode(t, "node-3", 14003, clk, coord, mt, structuralNodeOpts{shardID: 1})
		defer nonPrimary.close()

		if err := follower.replica.RunFullCatchup(ctx, nonPrimary.addr, sim.NewSimFS(sim.NewRand(14004))); err == nil {
			t.Fatal("expected RunFullCatchup against non-primary to fail")
		}
		afterPrimStartRej, _ := clusterMetricValue(t, "inngest_statestore_catchup_failures_total", primaryStartRejTags)
		afterFollStartRej, _ := clusterMetricValue(t, "inngest_statestore_catchup_failures_total", followerStartRejTags)
		if afterPrimStartRej <= beforePrimStartRej {
			t.Fatalf("primary start_rejected counter did not increment: before=%d after=%d", beforePrimStartRej, afterPrimStartRej)
		}
		if afterFollStartRej <= beforeFollStartRej {
			t.Fatalf("follower start_rejected counter did not increment: before=%d after=%d", beforeFollStartRej, afterFollStartRej)
		}

		// 2. Real Tail subscriber overflow: start a primary catchup session with
		//    CatchupLiveBufSize=2, block MsgCatchupLiveBatch on follower so primary's
		//    live stream stalls, and write 20 records on primary to overflow sub.ch.
		id, err := structuralCreateRun(ctx, primary.eng, 5001, "overflow-seed")
		if err != nil {
			t.Fatalf("seed create: %v", err)
		}
		if err := primary.eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}

		tailOverflowTags := map[string]string{"shard_kind": "run"}
		primaryOverflowTags := map[string]string{
			"shard_kind": "run",
			"kind":       "full",
			"role":       catchupRolePrimary,
			"reason":     catchupFailTailOverflow,
		}
		beforeTailMetric, _ := clusterMetricValue(t, "inngest_statestore_tail_subscriber_overflows_total", tailOverflowTags)
		beforePrimOverflow, _ := clusterMetricValue(t, "inngest_statestore_catchup_failures_total", primaryOverflowTags)
		beforeTailCount := primary.replica.Tail().OverflowedSubscribers()

		unblockLive := make(chan struct{})
		liveBlocked := make(chan struct{}, 1)
		var blockOnce sync.Once
		mt.Register(follower.addr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == MsgCatchupLiveBatch {
				var shouldBlock bool
				blockOnce.Do(func() { shouldBlock = true })
				if shouldBlock {
					liveBlocked <- struct{}{}
					select {
					case <-unblockLive:
					case <-rpcCtx.Done():
						return 0, nil, rpcCtx.Err()
					}
				}
				return MsgCatchupLiveAck, EncodeCatchupLiveAck(CatchupLiveAckMsg{
					ShardID:   1,
					SessionID: 9090,
					OK:        true,
				}), nil
			}
			return follower.replica.HandleRPC(rpcCtx, msgID, payload)
		})

		row, _ := coord.Table().Shard(1)
		startResp := primary.replica.HandleCatchupStart(ctx, CatchupStartReqMsg{
			ShardID:           1,
			Epoch:             row.Epoch,
			Term:              row.Term,
			SessionID:         9090,
			FollowerID:        follower.id,
			FollowerAddr:      follower.addr,
			NeedsFullSnapshot: true,
		})
		if !startResp.OK {
			t.Fatalf("HandleCatchupStart failed: %+v", startResp)
		}

		// Write 1 record to put runCatchupLiveStream into the blocked RPC.
		if _, err := structuralCreateRun(ctx, primary.eng, 5010, "block-trigger"); err != nil {
			t.Fatalf("trigger write: %v", err)
		}
		select {
		case <-liveBlocked:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for live stream RPC to block")
		}

		// Burst 10 writes while live stream RPC is blocked -> overflows CatchupLiveBufSize=2!
		for i := uint64(1); i <= 10; i++ {
			if _, err := structuralCreateRun(ctx, primary.eng, 5020+i, fmt.Sprintf("overflow-%d", i)); err != nil {
				t.Fatalf("overflow write %d: %v", i, err)
			}
		}

		if got := primary.replica.Tail().OverflowedSubscribers(); got <= beforeTailCount {
			t.Fatalf("Tail.OverflowedSubscribers() did not increment: before=%d after=%d", beforeTailCount, got)
		}

		// Unblock the in-flight RPC so runCatchupLiveStream observes channel close + overflow and aborts.
		close(unblockLive)
		waitStructuralCondition(t, 3*time.Second, "overflowed session aborted on primary", func() bool {
			return primary.replica.ActiveCatchupSessions() == 0
		})

		afterTailMetric, _ := clusterMetricValue(t, "inngest_statestore_tail_subscriber_overflows_total", tailOverflowTags)
		if afterTailMetric <= beforeTailMetric {
			t.Fatalf("tail_subscriber_overflows_total did not increment: before=%d after=%d", beforeTailMetric, afterTailMetric)
		}

		afterPrimOverflow, _ := clusterMetricValue(t, "inngest_statestore_catchup_failures_total", primaryOverflowTags)
		if afterPrimOverflow <= beforePrimOverflow {
			t.Fatalf("primary tail_overflow catchup_failures_total did not increment: before=%d after=%d", beforePrimOverflow, afterPrimOverflow)
		}
	})
}

// TestCatchupStartSlowFlushSucceedsWithinWidenedTimeout verifies MEDIUM #6:
// MsgCatchupStartReq uses 4 * CatchupStallTimeout so a legitimate slow
// FlushForSnapshot or large WAL delta scan (> 1x stall timeout, < 4x) completes
// cleanly instead of spuriously timing out.
func TestCatchupStartSlowFlushSucceedsWithinWidenedTimeout(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := NewMemTransport(clk)

	const stallTimeout = 100 * time.Millisecond
	primary, follower := setupRF1PrimaryAndCatchupFollower(
		t, clk, coord, mt,
		structuralNodeOpts{shardID: 1, catchupStallTimeout: stallTimeout},
		structuralNodeOpts{shardID: 1, catchupStallTimeout: stallTimeout},
	)
	defer primary.close()
	defer follower.close()

	id, err := structuralCreateRun(ctx, primary.eng, 6001, "slow-start-seed")
	if err != nil {
		t.Fatalf("seed create: %v", err)
	}
	if err := primary.eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	startEntered := make(chan struct{}, 1)
	releaseStart := make(chan struct{})
	var delayOnce sync.Once
	mt.Register(primary.addr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgCatchupStartReq {
			var shouldDelay bool
			delayOnce.Do(func() { shouldDelay = true })
			if shouldDelay {
				startEntered <- struct{}{}
				select {
				case <-releaseStart:
				case <-rpcCtx.Done():
					return 0, nil, rpcCtx.Err()
				}
			}
		}
		return primary.replica.HandleRPC(rpcCtx, msgID, payload)
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- follower.replica.RunFullCatchup(ctx, primary.addr, sim.NewSimFS(sim.NewRand(16001)))
	}()

	select {
	case <-startEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for MsgCatchupStartReq")
	}

	// Simulate a 2.5 * CatchupStallTimeout (250ms) dirty-run flush before
	// releasing the response; under the old 1x timeout this failed with
	// context.DeadlineExceeded.
	clk.Advance(250 * time.Millisecond)
	close(releaseStart)

	select {
	case gotErr := <-errCh:
		if gotErr != nil {
			t.Fatalf("RunFullCatchup failed during slow start (< 4*CatchupStallTimeout): %v", gotErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RunFullCatchup to finish")
	}

	waitStructuralCondition(t, 5*time.Second, "follower expanded into InSync", func() bool {
		r, _ := coord.Table().Shard(1)
		return slices.Contains(r.InSync, follower.id)
	})
}

// TestCatchupDoneDetachesSubscriptionBeforeOverflowCheck verifies LOW #9:
// HandleCatchupDone calls sess.stopLiveSubscription(r.tail) BEFORE checking
// r.tail.IsOverflowed(sess.subID), both eliminating post-arrival overflow races
// during shutdown and preserving genuine prior overflow marks.
func TestCatchupDoneDetachesSubscriptionBeforeOverflowCheck(t *testing.T) {
	t.Run("preserves_prior_overflow", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		primary, follower := setupRF1PrimaryAndCatchupFollower(
			t, clk, coord, mt,
			structuralNodeOpts{shardID: 1, catchupLiveBufSize: 2},
			structuralNodeOpts{shardID: 1},
		)
		defer primary.close()
		defer follower.close()

		liveBlocked := make(chan struct{}, 1)
		var blockOnce sync.Once
		mt.Register(follower.addr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == MsgCatchupLiveBatch {
				var shouldBlock bool
				blockOnce.Do(func() { shouldBlock = true })
				if shouldBlock {
					liveBlocked <- struct{}{}
					<-rpcCtx.Done()
					return 0, nil, rpcCtx.Err()
				}
			}
			return follower.replica.HandleRPC(rpcCtx, msgID, payload)
		})

		row, _ := coord.Table().Shard(1)
		startResp := primary.replica.HandleCatchupStart(ctx, CatchupStartReqMsg{
			ShardID:           1,
			Epoch:             row.Epoch,
			Term:              row.Term,
			SessionID:         7701,
			FollowerID:        follower.id,
			FollowerAddr:      follower.addr,
			NeedsFullSnapshot: true,
		})
		if !startResp.OK {
			t.Fatalf("HandleCatchupStart failed: %+v", startResp)
		}

		// Trigger and block live stream RPC, then overflow CatchupLiveBufSize=2.
		if _, err := structuralCreateRun(ctx, primary.eng, 7001, "block-trigger"); err != nil {
			t.Fatalf("trigger write: %v", err)
		}
		select {
		case <-liveBlocked:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for live stream RPC to block")
		}
		for i := uint64(1); i <= 10; i++ {
			if _, err := structuralCreateRun(ctx, primary.eng, 7010+i, fmt.Sprintf("pre-overflow-%d", i)); err != nil {
				t.Fatalf("overflow write %d: %v", i, err)
			}
		}

		// HandleCatchupDone must detach first yet STILL detect the prior overflow
		// and reject the session with ErrCatchupStalled.
		doneResp := primary.replica.HandleCatchupDone(CatchupDoneReqMsg{
			ShardID:        1,
			SessionID:      7701,
			FollowerID:     follower.id,
			FollowerBootID: "boot-" + follower.id,
			AppliedLSN:     startResp.SnapLSN,
			Abort:          false,
		})
		if doneResp.OK {
			t.Fatalf("HandleCatchupDone must reject already-overflowed session, got OK=true")
		}
		if primary.replica.Tail().OverflowedSubscribers() == 0 {
			t.Fatal("expected Tail.OverflowedSubscribers() > 0")
		}
	})

	t.Run("detaches_before_check_under_concurrent_writes", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		primary, follower := setupRF1PrimaryAndCatchupFollower(
			t, clk, coord, mt,
			structuralNodeOpts{shardID: 1, catchupLiveBufSize: 2},
			structuralNodeOpts{shardID: 1},
		)
		defer primary.close()
		defer follower.close()

		liveBlocked := make(chan struct{}, 1)
		rpcCanceled := make(chan struct{}, 1)
		var blockOnce sync.Once
		var burstErr atomic.Value
		mt.Register(follower.addr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == MsgCatchupLiveBatch {
				var shouldBlock bool
				blockOnce.Do(func() { shouldBlock = true })
				if shouldBlock {
					liveBlocked <- struct{}{}
					<-rpcCtx.Done()
					// Burst 10 writes right as closeAndUnpin cancels the live
					// stream RPC: because HandleCatchupDone already detached the
					// subscriber before IsOverflowed and closeAndUnpin, zero tail
					// overflows can occur!
					for i := uint64(1); i <= 10; i++ {
						if _, wErr := structuralCreateRun(ctx, primary.eng, 8100+i, fmt.Sprintf("post-detach-%d", i)); wErr != nil {
							burstErr.Store(wErr)
							break
						}
					}
					rpcCanceled <- struct{}{}
					return 0, nil, rpcCtx.Err()
				}
			}
			return follower.replica.HandleRPC(rpcCtx, msgID, payload)
		})

		row, _ := coord.Table().Shard(1)
		startResp := primary.replica.HandleCatchupStart(ctx, CatchupStartReqMsg{
			ShardID:           1,
			Epoch:             row.Epoch,
			Term:              row.Term,
			SessionID:         7702,
			FollowerID:        follower.id,
			FollowerAddr:      follower.addr,
			NeedsFullSnapshot: true,
		})
		if !startResp.OK {
			t.Fatalf("HandleCatchupStart failed: %+v", startResp)
		}

		// Write 1 record to park runCatchupLiveStream inside the blocked RPC
		// (0 queued records in sub.ch, so NOT overflowed).
		if _, err := structuralCreateRun(ctx, primary.eng, 8001, "park-live"); err != nil {
			t.Fatalf("park write: %v", err)
		}
		select {
		case <-liveBlocked:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for live stream RPC to block")
		}

		doneResp := primary.replica.HandleCatchupDone(CatchupDoneReqMsg{
			ShardID:        1,
			SessionID:      7702,
			FollowerID:     follower.id,
			FollowerBootID: "boot-" + follower.id,
			AppliedLSN:     startResp.SnapLSN,
			Abort:          false,
		})
		<-rpcCanceled
		if v := burstErr.Load(); v != nil {
			t.Fatalf("burst write failed: %v", v)
		}
		if !doneResp.OK {
			t.Fatalf("HandleCatchupDone failed unexpectedly: %+v", doneResp)
		}
		if got := primary.replica.Tail().OverflowedSubscribers(); got != 0 {
			t.Fatalf("expected 0 OverflowedSubscribers after early detach, got %d", got)
		}
	})
}
