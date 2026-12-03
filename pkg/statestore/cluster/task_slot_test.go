package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type barrierShardStore struct {
	shardStore

	rebuildEntered  chan struct{}
	releaseRebuild  chan struct{}
	rebuildFinished atomic.Bool
	barrierCalled   atomic.Bool
	barrierOverlap  atomic.Bool
}

func (b *barrierShardStore) RebuildFromWAL(maxLSN uint64) error {
	select {
	case b.rebuildEntered <- struct{}{}:
	default:
	}
	<-b.releaseRebuild
	err := b.shardStore.RebuildFromWAL(maxLSN)
	b.rebuildFinished.Store(true)
	return err
}

func (b *barrierShardStore) AppendTermBarrier(term uint64) (uint64, error) {
	if !b.rebuildFinished.Load() {
		b.barrierOverlap.Store(true)
	}
	b.barrierCalled.Store(true)
	return b.shardStore.AppendTermBarrier(term)
}

// taskSlotNoCommitHook accepts each local write and never commits it.  the
// records then stay above the commit point, like records that a follower
// applied before the primary committed them.
type taskSlotNoCommitHook struct{}

func (taskSlotNoCommitHook) OnMutation(context.Context, wal.Record) error {
	return nil
}

// TestSingleTaskSlotSerializesTruncateAndPromotion pauses inside
// RebuildFromWAL during an applied suffix truncation, applies a ForceElect
// promotion table while the truncate task is active, and verifies that
// promotion does not begin setupPromotionReplicator/AppendTermBarrier until
// the truncate goroutine finishes and posts its completion event.
func TestSingleTaskSlotSerializesTruncateAndPromotion(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	w, err := wal.Open(sim.NewSimFS(sim.NewRand(7701)), wal.WithPerShardLSN(true), wal.WithClock(clk))
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = walCoord.Close() }()

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithSharedWAL(walCoord),
		engine.WithCommitTracking(true),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	rep, err := NewReplica(ReplicaConfig{
		ShardID:     1,
		Kind:        ShardKindRun,
		NodeID:      "n1",
		BootID:      "n1-boot-1",
		SelfAddr:    "n1:9000",
		Clock:       clk,
		WALCoord:    walCoord,
		Coordinator: coord,
		Engine:      eng,
	})
	require.NoError(t, err)
	defer rep.Stop()

	tbl1, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot-1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-boot-1"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	// Start n1 as a follower with 2 applied records so truncating to LSN 1
	// takes the applied-suffix RebuildFromWAL path.
	sr1, ok := tbl1.Shard(1)
	require.True(t, ok)
	if sr1.Primary == "n1" {
		tbl1, err = coord.Propose(ctx, Command{
			Type:            CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   sr1.Epoch,
			ExpectedTerm:    sr1.Term,
			NodeID:          "n2",
			CandidateBootID: "n2-boot-1",
			NewInSync:       []string{"n2", "n1"},
			Force:           true,
		})
		require.NoError(t, err)
		sr1, _ = tbl1.Shard(1)
	}
	require.NoError(t, rep.ApplyTable(ctx, tbl1))

	// Write two records locally into n1's engine/WAL while unfenced so LSN 1
	// and LSN 2 are both applied in memory.
	eng.SetReplicationHook(taskSlotNoCommitHook{})
	eng.Unfence(sr1.Term)
	for i := range 2 {
		var ent [16]byte
		binary.LittleEndian.PutUint64(ent[:8], uint64(7710+i))
		runID := ulid.MustNew(uint64(clk.NowMS())+uint64(i), bytes.NewReader(ent[:]))
		_, cErr := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: statev2.ID{
					RunID:      runID,
					FunctionID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("task-slot-fn")),
					Tenant: statev2.Tenant{
						AccountID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("task-slot-acct")),
						EnvID:     uuid.NewSHA1(uuid.NameSpaceOID, []byte("task-slot-env")),
					},
				},
			},
		}, statestore.RecordKeys{}, nil)
		require.NoError(t, cErr)
	}
	require.NoError(t, eng.FlushWAL())
	eng.SetReplicationHook(nil)
	eng.EnableCommitTracking(true)
	rep.Follower().SyncFromStore()

	var anchorTerm, anchorHash uint64
	require.NoError(t, w.ReplayShardRange(1, 1, 1, func(rec wal.Record) error {
		anchorTerm = rec.Term
		anchorHash = rec.PrefixHash
		return nil
	}))
	require.NotZero(t, anchorHash)

	// Wrap rep.store with a barrier that pauses inside RebuildFromWAL.
	barrier := &barrierShardStore{
		shardStore:     rep.store,
		rebuildEntered: make(chan struct{}, 1),
		releaseRebuild: make(chan struct{}),
	}
	rep.store = barrier

	// Launch applied-suffix truncation to LSN 1; it pauses inside RebuildFromWAL.
	truncDone := make(chan error, 1)
	go func() {
		truncDone <- rep.truncateAppliedSuffix(1, anchorTerm, anchorHash)
	}()

	select {
	case <-barrier.rebuildEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for truncate task to enter RebuildFromWAL")
	}
	require.Equal(t, ModeRecovering, rep.Mode())

	// Propose a ForceElect promotion table (WaitLeaseBeforeOpen=false) for n1
	// while RebuildFromWAL is paused.
	tblForce, err := coord.Propose(ctx, Command{
		Type:            CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr1.Epoch,
		ExpectedTerm:    sr1.Term,
		NodeID:          "n1",
		CandidateBootID: "n1-boot-1",
		NewInSync:       []string{"n1"},
		Force:           true,
	})
	require.NoError(t, err)

	applyDone := make(chan error, 1)
	go func() {
		applyDone <- rep.ApplyTable(ctx, tblForce)
	}()

	// Give the event loop plenty of time to process evApplyTable; promotion MUST
	// remain queued and MUST NOT call AppendTermBarrier while RebuildFromWAL is
	// still executing.
	time.Sleep(50 * time.Millisecond)
	require.False(t, barrier.barrierCalled.Load(), "promotion must not invoke AppendTermBarrier while RebuildFromWAL is active")
	select {
	case err := <-applyDone:
		t.Fatalf("ApplyTable returned early while truncate task was still running: %v", err)
	default:
	}

	// Release RebuildFromWAL: truncate completes, emits evTruncateDone, and
	// the single task slot immediately drains the queued ForceElect promotion.
	close(barrier.releaseRebuild)

	select {
	case tErr := <-truncDone:
		require.ErrorIs(t, tErr, ErrTermStale)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cancelled truncate task to return")
	}

	select {
	case aErr := <-applyDone:
		require.NoError(t, aErr)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for queued ForceElect promotion to start")
	}

	// Promotion starts asynchronously (WaitLeaseBeforeOpen=true) after
	// evTruncateDone drains the queued table; wait for AppendTermBarrier and
	// advance the simulated clock so promotion completes to ModePrimary.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if barrier.barrierCalled.Load() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	require.True(t, barrier.rebuildFinished.Load())
	require.True(t, barrier.barrierCalled.Load(), "promotion must invoke AppendTermBarrier after truncate completes")
	require.False(t, barrier.barrierOverlap.Load(), "AppendTermBarrier must never overlap RebuildFromWAL")

	clk.Advance(DefaultLeaseTTL + DefaultMaxLeaseDrift + 50*time.Millisecond)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rep.OnReportAckTagged(sr1.Term+1, 0, clk.MonoNow(), 30*time.Second, clk.NowMS())
		if rep.Mode() == ModePrimary && rep.CurrentTerm() == sr1.Term+1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	require.Equal(t, ModePrimary, rep.Mode())
	require.Equal(t, sr1.Term+1, rep.CurrentTerm())
}

// countingRebuildStore pauses every RebuildFromWAL call until release closes
// and records how many calls run at the same time.
type countingRebuildStore struct {
	shardStore

	entered   chan struct{}
	release   chan struct{}
	calls     atomic.Int32
	active    atomic.Int32
	maxActive atomic.Int32
}

func (c *countingRebuildStore) RebuildFromWAL(maxLSN uint64) error {
	c.calls.Add(1)
	n := c.active.Add(1)
	for {
		cur := c.maxActive.Load()
		if n <= cur || c.maxActive.CompareAndSwap(cur, n) {
			break
		}
	}
	select {
	case c.entered <- struct{}{}:
	default:
	}
	<-c.release
	err := c.shardStore.RebuildFromWAL(maxLSN)
	c.active.Add(-1)
	return err
}

// goroutineCount returns the number of goroutines whose stack has frame.
func goroutineCount(frame string) int {
	buf := make([]byte, 4<<20)
	n := runtime.Stack(buf, true)
	count := 0
	for _, g := range strings.Split(string(buf[:n]), "\n\n") {
		if strings.Contains(g, frame) {
			count++
		}
	}
	return count
}

// waitIdleEventLoop waits until the replica event loop is parked waiting for
// its next event.
func waitIdleEventLoop(t *testing.T) {
	t.Helper()
	buf := make([]byte, 4<<20)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		n := runtime.Stack(buf, true)
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			lines := strings.SplitN(g, "\n", 3)
			parked := strings.Contains(lines[0], "[select") || strings.Contains(lines[0], "[chan receive")
			if len(lines) >= 2 && parked && strings.Contains(lines[1], "(*Replica).eventLoop(") {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the replica event loop did not go idle")
}

// TestSingleTaskSlotQueuesSecondTruncate pauses an applied-suffix truncation
// inside RebuildFromWAL and delivers a second truncation.  the second one must
// wait in the task slot, so only one truncate task runs and RebuildFromWAL
// never runs twice at the same time.
func TestSingleTaskSlotQueuesSecondTruncate(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	w, err := wal.Open(sim.NewSimFS(sim.NewRand(7801)), wal.WithPerShardLSN(true), wal.WithClock(clk))
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = walCoord.Close() }()
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithSharedWAL(walCoord),
		engine.WithCommitTracking(true),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()
	rep, err := NewReplica(ReplicaConfig{
		ShardID:     1,
		Kind:        ShardKindRun,
		NodeID:      "n1",
		BootID:      "n1-boot-1",
		SelfAddr:    "n1:9000",
		Clock:       clk,
		WALCoord:    walCoord,
		Coordinator: coord,
		Engine:      eng,
	})
	require.NoError(t, err)
	defer rep.Stop()

	tbl1, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot-1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-boot-1"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr1, _ := tbl1.Shard(1)
	if sr1.Primary == "n1" {
		tbl1, err = coord.Propose(ctx, Command{
			Type:            CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   sr1.Epoch,
			ExpectedTerm:    sr1.Term,
			NodeID:          "n2",
			CandidateBootID: "n2-boot-1",
			NewInSync:       []string{"n2", "n1"},
			Force:           true,
		})
		require.NoError(t, err)
		sr1, _ = tbl1.Shard(1)
	}
	require.NoError(t, rep.ApplyTable(ctx, tbl1))

	// two applied records, so a truncation to LSN 1 rebuilds from the WAL.
	eng.SetReplicationHook(taskSlotNoCommitHook{})
	eng.Unfence(sr1.Term)
	for i := range 2 {
		var ent [16]byte
		binary.LittleEndian.PutUint64(ent[:8], uint64(7810+i))
		runID := ulid.MustNew(uint64(clk.NowMS())+uint64(i), bytes.NewReader(ent[:]))
		_, cErr := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: statev2.ID{
					RunID:      runID,
					FunctionID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("task-slot-fn")),
					Tenant: statev2.Tenant{
						AccountID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("task-slot-acct")),
						EnvID:     uuid.NewSHA1(uuid.NameSpaceOID, []byte("task-slot-env")),
					},
				},
			},
		}, statestore.RecordKeys{}, nil)
		require.NoError(t, cErr)
	}
	require.NoError(t, eng.FlushWAL())
	eng.SetReplicationHook(nil)
	eng.EnableCommitTracking(true)
	rep.Follower().SyncFromStore()
	var anchorTerm, anchorHash uint64
	require.NoError(t, w.ReplayShardRange(1, 1, 1, func(rec wal.Record) error {
		anchorTerm = rec.Term
		anchorHash = rec.PrefixHash
		return nil
	}))
	require.NotZero(t, anchorHash)

	store := &countingRebuildStore{
		shardStore: rep.store,
		entered:    make(chan struct{}, 1),
		release:    make(chan struct{}),
	}
	rep.store = store
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(store.release) })
	}
	defer release()

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_ = rep.truncateAppliedSuffix(1, anchorTerm, anchorHash)
	}()
	select {
	case <-store.entered:
	case <-time.After(20 * time.Second):
		t.Fatal("the first truncation did not enter RebuildFromWAL")
	}

	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		_ = rep.truncateAppliedSuffix(1, anchorTerm, anchorHash)
	}()
	// the second call has reached the event loop when two callers wait on
	// their reply and the loop is idle again.
	deadline := time.Now().Add(20 * time.Second)
	for goroutineCount("(*Replica).truncateAppliedSuffix(") < 2 || goroutineCount("(*Replica).sendEvent(") > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the second truncation did not reach the event loop")
		}
		time.Sleep(time.Millisecond)
	}
	waitIdleEventLoop(t)
	require.Equal(t, 1, goroutineCount("(*Replica).runTruncateTask("), "a second truncate task started while the first one runs")
	require.Equal(t, int32(1), store.calls.Load())

	release()
	for _, ch := range []chan struct{}{firstDone, secondDone} {
		select {
		case <-ch:
		case <-time.After(20 * time.Second):
			t.Fatal("a truncation did not finish after RebuildFromWAL was released")
		}
	}
	require.Equal(t, int32(1), store.maxActive.Load(), "RebuildFromWAL ran twice at the same time")
}
