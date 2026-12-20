package cluster

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// steppingMonoClock wraps a sys.Clock and optionally adds a fixed monotonic
// offset on every MonoNow() call once enabled, allowing deterministic tests of
// MonoNow()-based sweep budgets without depending on real wall time.
type steppingMonoClock struct {
	sys.Clock
	mu      sync.Mutex
	enabled bool
	step    time.Duration
	offset  time.Duration
}

func (c *steppingMonoClock) enableStep(step time.Duration) {
	c.mu.Lock()
	c.enabled = true
	c.step = step
	c.offset = 0
	c.mu.Unlock()
}

func (c *steppingMonoClock) disableStep() {
	c.mu.Lock()
	c.enabled = false
	c.step = 0
	c.offset = 0
	c.mu.Unlock()
}

func (c *steppingMonoClock) MonoNow() time.Duration {
	base := c.Clock.MonoNow()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := base + c.offset
	if c.enabled {
		c.offset += c.step
	}
	return out
}

type clockDetHookCoord struct {
	*MemCoordinator
	mu        sync.Mutex
	onPropose func(cmd Command) (bool, *Table, error)
}

func (c *clockDetHookCoord) setOnPropose(fn func(cmd Command) (bool, *Table, error)) {
	c.mu.Lock()
	c.onPropose = fn
	c.mu.Unlock()
}

func (c *clockDetHookCoord) Propose(ctx context.Context, cmd Command) (*Table, error) {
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

func waitSimClockPendingAtLeast(t *testing.T, clk *sim.SimClock, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for clk.Pending() < want && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	require.GreaterOrEqual(t, clk.Pending(), want, "SimClock did not register expected timer")
}

func TestClockDeterminismFollowerReorderWait(t *testing.T) {
	t.Run("normal batch waits strictly for SimClock defaultFollowerReorderWait", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		f := NewFollower(1, nil, clk)
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecSaveStep, []byte("r1"))
		ack1 := f.HandleBatch(ReplBatchMsg{
			ShardID: 1, Epoch: 1, Term: 1,
			Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 1, PrefixHash: h1, Payload: []byte("r1")}},
		})
		require.True(t, ack1.OK, ack1.ErrMsg)

		ackCh := make(chan ReplAckMsg, 1)
		go func() {
			ackCh <- f.HandleBatchWithToken(context.Background(), ReplBatchMsg{
				ShardID: 1, Epoch: 1, Term: 1,
				Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 3, PrefixHash: 0x3, Payload: []byte("r3")}},
			}, f.AbortGen())
		}()

		waitSimClockPendingAtLeast(t, clk, 1)

		// Must NOT fire early on real wall time while SimClock is frozen.
		select {
		case ack := <-ackCh:
			t.Fatalf("follower reorder wait fired early on wall time while SimClock frozen: %+v", ack)
		case <-time.After(30 * time.Millisecond):
		}

		// Advancing just shy of defaultFollowerReorderWait must not fire.
		clk.Advance(defaultFollowerReorderWait - time.Millisecond)
		select {
		case ack := <-ackCh:
			t.Fatalf("follower reorder wait fired before defaultFollowerReorderWait: %+v", ack)
		case <-time.After(10 * time.Millisecond):
		}

		// Crossing defaultFollowerReorderWait fires deterministically.
		clk.Advance(time.Millisecond)
		select {
		case ack := <-ackCh:
			require.False(t, ack.OK)
			require.True(t, ack.NeedCatchup)
		case <-time.After(time.Second):
			t.Fatal("follower reorder wait did not fire after advancing SimClock past defaultFollowerReorderWait")
		}
	})

	t.Run("bulk batch waits strictly for SimClock defaultFollowerBulkReorderWait", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		f := NewFollower(2, nil, clk)
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecSaveStep, []byte("r1"))
		ack1 := f.HandleBatch(ReplBatchMsg{
			ShardID: 2, Epoch: 1, Term: 1,
			Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 2, Term: 1, LSN: 1, PrefixHash: h1, Payload: []byte("r1")}},
		})
		require.True(t, ack1.OK, ack1.ErrMsg)

		bulkPayload := bytes.Repeat([]byte("B"), MaxSmallFrameBytes+1024)
		ackCh := make(chan ReplAckMsg, 1)
		go func() {
			ackCh <- f.HandleBatchWithToken(context.Background(), ReplBatchMsg{
				ShardID: 2, Epoch: 1, Term: 1, Pipelined: true,
				Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 2, Term: 1, LSN: 3, PrefixHash: 0x3, Payload: bulkPayload}},
			}, f.AbortGen())
		}()

		waitSimClockPendingAtLeast(t, clk, 1)

		// Advancing past normal wait (50ms) must NOT expire a bulk reorder waiter (300ms).
		clk.Advance(defaultFollowerReorderWait)
		select {
		case ack := <-ackCh:
			t.Fatalf("bulk reorder wait expired after normal wait: %+v", ack)
		case <-time.After(15 * time.Millisecond):
		}

		// Advancing to defaultFollowerBulkReorderWait expires cleanly.
		clk.Advance(defaultFollowerBulkReorderWait - defaultFollowerReorderWait)
		select {
		case ack := <-ackCh:
			require.False(t, ack.OK)
			require.False(t, ack.NeedCatchup, "pipelined reorder timeout must not latch NeedCatchup")
		case <-time.After(time.Second):
			t.Fatal("bulk reorder wait did not fire after advancing SimClock past defaultFollowerBulkReorderWait")
		}
	})
}

type recordingAfterFuncClock struct {
	*sim.SimClock
	onAfterFunc func(d time.Duration)
}

func (c *recordingAfterFuncClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	t := c.SimClock.AfterFunc(d, fn)
	if c.onAfterFunc != nil {
		c.onAfterFunc(d)
	}
	return t
}

func TestClockDeterminismExecuteTransferPrimaryGraceWait(t *testing.T) {
	ctx := context.Background()
	baseClk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	graceArmed := make(chan struct{}, 1)
	var watchGrace atomic.Bool
	clk := &recordingAfterFuncClock{
		SimClock: baseClk,
		onAfterFunc: func(d time.Duration) {
			if watchGrace.Load() && d == 10*time.Millisecond {
				select {
				case graceArmed <- struct{}{}:
				default:
				}
			}
		},
	}
	memCoord := NewMemCoordinator(baseClk)
	defer func() { _ = memCoord.Close() }()

	proposeEntered := make(chan struct{})
	releasePropose := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releasePropose) }) }

	coord := &clockDetHookCoord{MemCoordinator: memCoord}

	tbl, err := memCoord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
		},
		RF:            2,
		NumIdemShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.IdemShardIDs[0]
	sr, ok := tbl.Shard(sid)
	require.True(t, ok)
	primID := sr.Primary
	var folID string
	for _, nid := range sr.InSync {
		if nid != primID {
			folID = nid
		}
	}
	require.NotEmpty(t, folID)

	tr := NewMemTransport(clk)
	makeRep := func(nodeID string, seed uint64) (*Replica, func()) {
		wfs := sim.NewSimFS(sim.NewRand(seed))
		w, wErr := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, wErr)
		wc := wal.NewNodeWALCoordinator(w, clk)
		st, sErr := NewIdemStore(IdemStoreConfig{
			ShardID:        sid,
			Clock:          clk,
			WALCoord:       wc,
			WAL:            w,
			DefaultTTL:     time.Hour,
			CommitTracking: true,
			StartFenced:    true,
		})
		require.NoError(t, sErr)
		addr := tbl.Nodes[nodeID].Addr
		rep, rErr := NewReplica(ReplicaConfig{
			NodeID:      nodeID,
			BootID:      tbl.Nodes[nodeID].BootID,
			SelfAddr:    addr,
			ShardID:     sid,
			Kind:        ShardKindIdem,
			Clock:       clk,
			WALCoord:    wc,
			Store:       st,
			Transport:   tr.Client(addr),
			Coordinator: coord,
			AckTimeout:  30 * time.Second,
		})
		require.NoError(t, rErr)
		tr.Register(addr, rep.HandleRPC)
		return rep, func() {
			rep.Stop()
			_ = st.Close()
			_ = w.Close()
		}
	}

	folRep, closeFol := makeRep(folID, 22)
	defer closeFol()
	primRep, closePrim := makeRep(primID, 11)
	defer closePrim()
	defer release()

	require.NoError(t, folRep.ApplyTable(ctx, tbl))
	require.NoError(t, primRep.ApplyTable(ctx, tbl))
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		sent := primRep.OnReportSent()
		primRep.OnReportAck(sent, DefaultLeaseTTL, clk.NowMS())
		cur, _ := memCoord.Table().Shard(sid)
		if cur.MinCommittedTerm == cur.Term && primRep.IsOpen() {
			sr = cur
			break
		}
		time.Sleep(time.Millisecond)
	}
	require.True(t, primRep.IsOpen())
	require.Equal(t, sr.Term, sr.MinCommittedTerm)

	coord.setOnPropose(func(cmd Command) (bool, *Table, error) {
		switch cmd.Type {
		case CmdTransferPrimary:
			enterOnce.Do(func() { close(proposeEntered) })
			<-releasePropose
			return true, nil, context.Canceled
		default:
			return false, nil, nil
		}
	})

	trCtx, cancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		errCh <- primRep.ExecuteTransferPrimary(trCtx, folID, sr.Term)
	}()

	select {
	case <-proposeEntered:
	case <-time.After(2 * time.Second):
		cancel()
		release()
		t.Fatal("timed out waiting for CmdTransferPrimary to enter Propose")
	}

	watchGrace.Store(true)
	cancel()
	select {
	case <-graceArmed:
	case <-time.After(2 * time.Second):
		t.Fatal("ExecuteTransferPrimary did not schedule 10ms grace timer on sys.Clock")
	}

	// Must NOT return on real wall time while SimClock is frozen.
	select {
	case err := <-errCh:
		t.Fatalf("ExecuteTransferPrimary grace wait fired early on wall time while SimClock frozen: %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	// Advancing 9ms (< 10ms grace) must still wait.
	baseClk.Advance(9 * time.Millisecond)
	select {
	case err := <-errCh:
		t.Fatalf("ExecuteTransferPrimary grace wait fired at 9ms: %v", err)
	case <-time.After(10 * time.Millisecond):
	}

	// Advancing the final 1ms (total 10ms) triggers the grace return.
	baseClk.Advance(time.Millisecond)
	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("ExecuteTransferPrimary did not exit after advancing SimClock 10ms")
	}

	release()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if primRep.Mode() == ModePrimary && !primRep.HasPlannedTransfer(0) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	require.Equal(t, ModePrimary, primRep.Mode())
	require.False(t, primRep.HasPlannedTransfer(0))
}

func TestClockDeterminismIdemSweepExpired(t *testing.T) {
	ctx := context.Background()
	baseClk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	clk := &steppingMonoClock{Clock: baseClk}

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:    1,
		Clock:      clk,
		DefaultTTL: time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	// Part A: Frozen SimClock terminates deterministically at defaultIdemSweepBatchLimit.
	const extra = 50
	const totalFrozen = defaultIdemSweepBatchLimit + extra
	for i := range totalFrozen {
		_, st, cErr := s.Claim(ctx, "acct", fmt.Sprintf("frozen-%05d", i), idemTestRun(i+1), time.Minute)
		require.NoError(t, cErr)
		require.Equal(t, IdemClaimCreated, st)
	}
	baseClk.Advance(2 * time.Minute)

	firstRemoved := s.SweepExpired()
	require.Equal(t, defaultIdemSweepBatchLimit, firstRemoved, "frozen SimClock sweep must stop deterministically at batch limit")
	secondRemoved := s.SweepExpired()
	require.Equal(t, extra, secondRemoved, "second sweep must drain exact remainder")

	// Part B: Stepping MonoNow() past defaultIdemSweepTimeBudget stops early at time budget.
	const totalBudget = 512
	for i := range totalBudget {
		_, st, cErr := s.Claim(ctx, "acct", fmt.Sprintf("budget-%05d", i), idemTestRun(100_000+i), time.Minute)
		require.NoError(t, cErr)
		require.Equal(t, IdemClaimCreated, st)
	}
	baseClk.Advance(2 * time.Minute)

	clk.enableStep(defaultIdemSweepTimeBudget)
	budgetRemoved := s.SweepExpired()
	clk.disableStep()

	require.Greater(t, budgetRemoved, 0, "sweep must remove at least the first non-empty stripe")
	require.Less(t, budgetRemoved, totalBudget, "MonoNow() reaching defaultIdemSweepTimeBudget must stop sweep before scanning all stripes")

	// Drain remainder with frozen clock to confirm exact accounting.
	rest := s.SweepExpired()
	require.Equal(t, totalBudget, budgetRemoved+rest)
}

func TestClockDeterminismNodeKVSweepTick(t *testing.T) {
	ctx := context.Background()
	baseClk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nodeClk := &steppingMonoClock{Clock: baseClk}

	sweepWALFS := sim.NewSimFS(sim.NewRand(77))
	sweepWAL, err := wal.Open(sweepWALFS, wal.WithClock(baseClk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = sweepWAL.Close() }()
	sweepCoord := wal.NewNodeWALCoordinator(sweepWAL, baseClk)

	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, baseClk)
	require.NoError(t, err)
	defer func() { _ = memPool.Close() }()

	kvShard, err := OpenKVGroup(KVGroupConfig{
		GroupID:        61,
		Clock:          baseClk,
		WALCoord:       sweepCoord,
		WAL:            sweepWAL,
		MemDB:          memPool.DBForGroup(61),
		CommitTracking: true,
		StartFenced:    true,
	})
	require.NoError(t, err)
	defer func() { _ = kvShard.Close() }()

	rep, err := NewReplica(ReplicaConfig{
		NodeID:  "n1",
		ShardID: 61,
		Clock:   baseClk,
		Store:   kvShard,
	})
	require.NoError(t, err)
	defer rep.Stop()

	tbl := NewTable()
	tbl.Version = 1
	tbl.Shards[61] = ShardRow{
		ShardID:  61,
		Kind:     ShardKindKV,
		Primary:  "n1",
		Replicas: []string{"n1"},
		InSync:   []string{"n1"},
		Term:     1,
		Epoch:    1,
	}
	tbl.KVShardIDs = []uint32{61}
	require.NoError(t, rep.ApplyTable(ctx, tbl))
	rep.OnReportAckTagged(1, 1, baseClk.MonoNow(), 10*time.Minute, baseClk.NowMS())
	require.True(t, rep.IsOpen())

	insertExpired := func(prefix string, count int) {
		for i := range count {
			sk := kvstore.Key{Kind: kvstore.KindValue}
			sk.NSLen = uint8(copy(sk.NS[:], "cd"))
			sk.NameLen = uint8(copy(sk.Name[:], fmt.Sprintf("%s-%04d", prefix, i)))
			require.NoError(t, kvShard.WithTable(func(tbl *kvengine.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: sk, Value: []byte("v"), TTL: time.Minute})
				return setErr
			}))
		}
		baseClk.Advance(2 * time.Minute)
		rep.OnReportAckTagged(1, 1, baseClk.MonoNow(), 10*time.Minute, baseClk.NowMS())
		require.True(t, rep.IsOpen())
	}

	const batchLimit = 20
	// Insert > batchLimit * maxAdaptiveSweepPasses keys so all passes have full batches.
	insertExpired("f", batchLimit*(maxAdaptiveSweepPasses+1))

	// Part A: Frozen SimClock runs all maxAdaptiveSweepPasses passes deterministically.
	nodeFrozen := &Node{
		cfg:   NodeConfig{NodeID: "n1", BootID: "b1", KVSweepBatchLimit: batchLimit},
		clock: nodeClk,
		replicas: map[uint32]*mountedShard{
			61: {shardID: 61, kind: ShardKindKV, kvGroup: kvShard, replica: rep},
		},
	}
	cursors := map[uint32][]byte{61: nil}
	initialized := map[uint32]bool{61: true}
	rep.Replicator().SetCatchupSessionPacing(42, "n2", time.Millisecond)
	nodeFrozen.sweepMountedKVShards(ctx, cursors, initialized)
	require.Zero(t, nodeFrozen.KVMetrics().SweepPasses)
	require.Nil(t, cursors[61])
	require.True(t, initialized[61])
	rep.Replicator().ClearCatchupSessionPacing(42)
	nodeFrozen.sweepMountedKVShards(ctx, cursors, initialized)
	mFrozen := nodeFrozen.KVMetrics()
	require.Equal(t, uint64(maxAdaptiveSweepPasses), mFrozen.SweepPasses, "frozen SimClock must execute all adaptive sweep passes")

	// Part B: Stepping MonoNow() past maxAdaptiveSweepTimePerShard stops after pass 0.
	insertExpired("b", batchLimit*(maxAdaptiveSweepPasses+1))
	nodeBudget := &Node{
		cfg:   NodeConfig{NodeID: "n1", BootID: "b1", KVSweepBatchLimit: batchLimit},
		clock: nodeClk,
		replicas: map[uint32]*mountedShard{
			61: {shardID: 61, kind: ShardKindKV, kvGroup: kvShard, replica: rep},
		},
	}
	nodeClk.enableStep(maxAdaptiveSweepTimePerShard)
	nodeBudget.sweepMountedKVShards(ctx, map[uint32][]byte{61: nil}, map[uint32]bool{61: true})
	nodeClk.disableStep()

	mBudget := nodeBudget.KVMetrics()
	require.Equal(t, uint64(1), mBudget.SweepPasses, "MonoNow() reaching maxAdaptiveSweepTimePerShard must stop adaptive sweep after 1 pass")
}

func TestClockDeterminismIdemPebbleSweepExpired(t *testing.T) {
	ctx := context.Background()
	baseClk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	clk := &steppingMonoClock{Clock: baseClk}

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               idemTestShard,
		Clock:                 clk,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             filepath.Join(t.TempDir(), "pebble-sweep-det"),
		PebbleCacheBytes:      16 << 20,
		PebbleMemTableBytes:   4 << 20,
		PebbleOverlayMaxItems: 8192,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	// Persist 3 chunks of short-TTL keys into Pebble.
	const totalKeys = idemPebbleSweepChunkSize * 3
	for i := range totalKeys {
		_, st, cErr := s.Claim(ctx, "acct", fmt.Sprintf("p-%05d", i), idemTestRun(i+1), time.Minute)
		require.NoError(t, cErr)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.NoError(t, s.PersistCommitted())
	require.Zero(t, s.overlayCount.Load())
	baseClk.Advance(2 * time.Minute)

	cutoffMS := s.sweepCutoffMS()

	// Part A: Frozen SimClock removes exactly maxKeys (2 chunks).
	const frozenCap = idemPebbleSweepChunkSize * 2
	removedFrozen, err := s.sweepPebbleExpired(ctx, cutoffMS, frozenCap, defaultIdemSweepTimeBudget)
	require.NoError(t, err)
	require.Equal(t, frozenCap, removedFrozen, "frozen SimClock pebble sweep must stop deterministically at maxKeys")

	// Repopulate 3 fresh expired chunks into Pebble for Part B.
	for i := range totalKeys {
		_, st, cErr := s.Claim(ctx, "acct", fmt.Sprintf("q-%05d", i), idemTestRun(50_000+i), time.Minute)
		require.NoError(t, cErr)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.NoError(t, s.PersistCommitted())
	require.Zero(t, s.overlayCount.Load())
	baseClk.Advance(2 * time.Minute)
	cutoffMS = s.sweepCutoffMS()

	// Part B: Stepping MonoNow() past maxDur stops after scanning exactly 1 chunk.
	clk.enableStep(defaultIdemSweepTimeBudget)
	removedBudget, err := s.sweepPebbleExpired(ctx, cutoffMS, totalKeys, defaultIdemSweepTimeBudget)
	clk.disableStep()
	require.NoError(t, err)
	require.Equal(t, idemPebbleSweepChunkSize, removedBudget, "MonoNow() reaching maxDur must stop pebble sweep after 1 chunk")
}
