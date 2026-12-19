package shard

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// syncGateFS wraps a sys.FileStore to deterministically intercept and count
// Fdatasync calls on WAL segment files.
type syncGateFS struct {
	sys.FileStore

	mu          sync.Mutex
	fdatasyncs  atomic.Int64
	gateOnce    bool
	gateArmed   bool
	enteredCh   chan struct{}
	releaseCh   chan struct{}
	failNextErr error
}

func newSyncGateFS(base sys.FileStore) *syncGateFS {
	return &syncGateFS{FileStore: base}
}

func (g *syncGateFS) ArmGateOnce() (entered <-chan struct{}, release func()) {
	g.mu.Lock()
	g.gateOnce = true
	g.gateArmed = true
	g.enteredCh = make(chan struct{})
	g.releaseCh = make(chan struct{})
	entered = g.enteredCh
	rel := g.releaseCh
	g.mu.Unlock()
	var once sync.Once
	return entered, func() { once.Do(func() { close(rel) }) }
}

func (g *syncGateFS) FailNextSync(err error) {
	g.mu.Lock()
	g.failNextErr = err
	g.mu.Unlock()
}

func (g *syncGateFS) Open(name string) (sys.File, error) {
	f, err := g.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &syncGateFile{File: f, g: g}, nil
}

type syncGateFile struct {
	sys.File
	g *syncGateFS
}

func (f *syncGateFile) Fdatasync() error {
	f.g.fdatasyncs.Add(1)
	f.g.mu.Lock()
	var (
		entered chan struct{}
		release chan struct{}
		failErr error
	)
	if f.g.gateArmed {
		entered = f.g.enteredCh
		release = f.g.releaseCh
		if f.g.gateOnce {
			f.g.gateArmed = false
		}
	}
	if f.g.failNextErr != nil {
		failErr = f.g.failNextErr
		f.g.failNextErr = nil
	}
	f.g.mu.Unlock()

	if entered != nil {
		close(entered)
		<-release
	}
	if failErr != nil {
		return failErr
	}
	return f.File.Fdatasync()
}

func makeSignedKVRecords(t *testing.T, shardID uint32, term uint64, startLSN uint64, prevHash uint64, count int) ([]wal.Record, uint64) {
	t.Helper()
	recs := make([]wal.Record, count)
	h := prevHash
	for i := 0; i < count; i++ {
		lsn := startLSN + uint64(i)
		payload := encodeMapOps(mapOp{Key: fmt.Sprintf("k%d", lsn), Val: fmt.Sprintf("v%d", lsn)})
		h = wal.NextPrefixHash(h, term, lsn, wal.RecKVOp, payload)
		recs[i] = wal.Record{
			Type:       wal.RecKVOp,
			ShardID:    shardID,
			Term:       term,
			LSN:        lsn,
			PrefixHash: h,
			Payload:    payload,
		}
	}
	return recs, h
}

func newStagedFollowerTestEnv(t *testing.T, shardID uint32, maxStagingBytes int64) (*Runtime, *wal.WAL, *syncGateFS, *mapEngine) {
	t.Helper()
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	gateFS := newSyncGateFS(sim.NewSimFS(sim.NewRand(303)))
	engFS := sim.NewSimFS(sim.NewRand(404))
	w, err := wal.Open(gateFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	eng := newMapEngine(mapEngineConfig{
		Mode:        VisibilityApplied,
		FS:          engFS,
		BudgetBytes: maxStagingBytes,
	})
	rt, err := OpenRuntime(context.Background(), RuntimeConfig{
		ShardID:                  shardID,
		RecordType:               wal.RecKVOp,
		VisibilityMode:           VisibilityApplied,
		Engine:                   eng,
		WAL:                      w,
		WALCoord:                 coord,
		Clock:                    clk,
		Term:                     1,
		CommitTracking:           true,
		DisableBackgroundApplier: true,
	})
	require.NoError(t, err)
	rt.UnfenceFollower(1)
	t.Cleanup(func() {
		if !rt.Closed() {
			_ = rt.Close()
		}
		_ = w.Close()
	})
	return rt, w, gateFS, eng
}

func TestRuntimeFollowerStageReplicatedReleasesApplyMuAcrossWaitDurableAndCoalesces(t *testing.T) {
	rt, w, gateFS, eng := newStagedFollowerTestEnv(t, 1, 0)

	b1, h1 := makeSignedKVRecords(t, 1, 1, 1, 0, 3)
	b2, h2 := makeSignedKVRecords(t, 1, 1, 4, h1, 3)
	b3, _ := makeSignedKVRecords(t, 1, 1, 7, h2, 3)

	syncsBefore := gateFS.fdatasyncs.Load()
	entered, release := gateFS.ArmGateOnce()

	// Stage B1 and start WaitReplicatedDurable in a goroutine; it will block in Fdatasync #1.
	st1, err := rt.StageReplicated(b1)
	require.NoError(t, err)
	require.Equal(t, uint64(3), rt.StagedLSN())
	require.Equal(t, uint64(0), rt.DurableLSN(), "DurableLSN must not advance before WaitReplicatedDurable")

	b1Done := make(chan error, 1)
	go func() {
		if err := rt.WaitReplicatedDurable(st1); err != nil {
			b1Done <- err
			return
		}
		b1Done <- rt.CompleteReplicated(st1)
	}()

	<-entered

	// While B1 is blocked inside WAL.WaitDurable (Fdatasync #1), B2 and B3 MUST
	// be able to acquire applyMu and stage into WAL without blocking!
	st2, err := rt.StageReplicated(b2)
	require.NoError(t, err)
	require.Equal(t, uint64(6), rt.StagedLSN())
	require.Equal(t, uint64(0), rt.DurableLSN())

	st3, err := rt.StageReplicated(b3)
	require.NoError(t, err)
	require.Equal(t, uint64(9), rt.StagedLSN())
	require.Equal(t, uint64(0), rt.DurableLSN())

	b2Done := make(chan error, 1)
	b3Done := make(chan error, 1)
	go func() {
		if err := rt.WaitReplicatedDurable(st2); err != nil {
			b2Done <- err
			return
		}
		b2Done <- rt.CompleteReplicated(st2)
	}()
	go func() {
		if err := rt.WaitReplicatedDurable(st3); err != nil {
			b3Done <- err
			return
		}
		b3Done <- rt.CompleteReplicated(st3)
	}()

	// Release Fdatasync #1; B2 and B3 are both already in w.pending and coalesce
	// into a SINGLE Fdatasync #2.
	release()

	require.NoError(t, <-b1Done)
	require.NoError(t, <-b2Done)
	require.NoError(t, <-b3Done)

	require.Equal(t, uint64(9), rt.DurableLSN())
	require.Equal(t, uint64(9), w.ShardDurableLSN(1))
	// 1 fsync for B1 + 1 coalesced fsync for B2+B3 = 2 total (NOT 3).
	require.Equal(t, int64(2), gateFS.fdatasyncs.Load()-syncsBefore, "B2 and B3 must coalesce into a single WAL fsync")

	// AdvanceCommit and DrainApply must apply all 9 records in exact order.
	rt.AdvanceCommit(9)
	require.NoError(t, rt.DrainApply(context.Background()))
	require.Equal(t, uint64(9), rt.AppliedLSN())
	for lsn := uint64(1); lsn <= 9; lsn++ {
		val, ok := eng.Get(fmt.Sprintf("k%d", lsn))
		require.True(t, ok, "missing key for lsn %d", lsn)
		require.Equal(t, fmt.Sprintf("v%d", lsn), val)
	}
}

func TestRuntimeFollowerStageReplicatedReverseCompletionAndBudgetAccounting(t *testing.T) {
	// Budget fits B1 (2 records) but NOT B1+B2 (4 records).
	b1, h1 := makeSignedKVRecords(t, 1, 1, 1, 0, 2)
	b2, _ := makeSignedKVRecords(t, 1, 1, 3, h1, 2)
	b1Bytes := int64(len(b1[0].Payload) + len(b1[1].Payload))

	rt, _, gateFS, _ := newStagedFollowerTestEnv(t, 1, b1Bytes)
	entered, release := gateFS.ArmGateOnce()

	st1, err := rt.StageReplicated(b1)
	require.NoError(t, err)
	b1Wait := make(chan error, 1)
	go func() { b1Wait <- rt.WaitReplicatedDurable(st1) }()
	<-entered

	// B2 must see B1's already-staged bytes in Admit and reject with OverloadOverlayBudget
	// WITHOUT touching the WAL!
	_, err = rt.StageReplicated(b2)
	oe, ok := IsOverload(err)
	require.True(t, ok, "expected OverloadError, got %v", err)
	require.Equal(t, OverloadOverlayBudget, oe.Reason)
	require.Equal(t, uint64(2), rt.StagedLSN(), "rejected batch must not advance WAL StagedLSN")

	release()
	require.NoError(t, <-b1Wait)
	require.NoError(t, rt.CompleteReplicated(st1))
	require.Equal(t, uint64(2), rt.DurableLSN())
}

func TestRuntimeFollowerStageReplicatedOutOfOrderCompleteIsMonotonic(t *testing.T) {
	rt, _, _, _ := newStagedFollowerTestEnv(t, 1, 0)
	b1, h1 := makeSignedKVRecords(t, 1, 1, 1, 0, 2)
	b2, _ := makeSignedKVRecords(t, 1, 2, 3, h1, 2)

	st1, err := rt.StageReplicated(b1)
	require.NoError(t, err)
	st2, err := rt.StageReplicated(b2)
	require.NoError(t, err)

	// WaitDurable(st2) makes both st1 and st2 durable.
	require.NoError(t, rt.WaitReplicatedDurable(st2))
	require.NoError(t, rt.WaitReplicatedDurable(st1))

	// Complete st2 BEFORE st1; watermarks and term must stay monotonic.
	require.NoError(t, rt.CompleteReplicated(st2))
	require.Equal(t, uint64(2), rt.Term())
	require.Equal(t, uint64(4), rt.DurableLSN())

	require.NoError(t, rt.CompleteReplicated(st1))
	require.Equal(t, uint64(2), rt.Term(), "out-of-order CompleteReplicated must not regress term")
	require.Equal(t, uint64(4), rt.DurableLSN())
}

func TestRuntimeFollowerStageReplicatedWaitErrorLatchesHealth(t *testing.T) {
	rt, _, gateFS, _ := newStagedFollowerTestEnv(t, 1, 0)
	b1, _ := makeSignedKVRecords(t, 1, 1, 1, 0, 2)

	st1, err := rt.StageReplicated(b1)
	require.NoError(t, err)

	gateFS.FailNextSync(errors.New("simulated EIO"))
	err = rt.WaitReplicatedDurable(st1)
	require.Error(t, err)
	require.Error(t, rt.UnhealthyError(), "fatal WaitReplicatedDurable error must latch runtime health")
	require.Equal(t, uint64(0), rt.DurableLSN())
}

func TestRuntimeFollowerStageReplicatedConcurrentTruncateInvalidatesResetGen(t *testing.T) {
	rt, _, gateFS, _ := newStagedFollowerTestEnv(t, 1, 0)
	b0, h0 := makeSignedKVRecords(t, 1, 1, 1, 0, 2)
	require.NoError(t, rt.AppendReplicated(b0))
	require.Equal(t, uint64(2), rt.DurableLSN())

	b1, _ := makeSignedKVRecords(t, 1, 1, 3, h0, 2)
	entered, release := gateFS.ArmGateOnce()
	st1, err := rt.StageReplicated(b1)
	require.NoError(t, err)

	waitDone := make(chan error, 1)
	go func() { waitDone <- rt.WaitReplicatedDurable(st1) }()
	<-entered
	release()
	require.NoError(t, <-waitDone)

	// Truncate back to LSN 2 before CompleteReplicated runs.
	require.NoError(t, rt.Truncate(1, 2, h0))
	err = rt.CompleteReplicated(st1)
	require.ErrorIs(t, err, ErrFenced, "CompleteReplicated must reject stale resetGen after Truncate")
	require.Equal(t, uint64(2), rt.DurableLSN())
}

// pauseAddEngine wraps *mapEngine so tests can pause or fail Staging.Add at a
// chosen LSN right between WAL.AppendBatchStaged and staging.Add completing.
type pauseAddEngine struct {
	*mapEngine
	staging *pauseAddStaging
}

type pauseAddStaging struct {
	Staging
	mu        sync.Mutex
	pauseLSN  uint64
	enteredCh chan struct{}
	releaseCh chan struct{}
	failLSN   uint64
	failErr   error
}

func (e *pauseAddEngine) Staging() Staging { return e.staging }

func (s *pauseAddStaging) Add(lsn uint64, payload []byte) error {
	s.mu.Lock()
	var (
		entered chan struct{}
		release chan struct{}
		failErr error
	)
	if s.pauseLSN == lsn && s.enteredCh != nil {
		entered = s.enteredCh
		release = s.releaseCh
		s.pauseLSN = 0
	}
	if s.failLSN == lsn && s.failErr != nil {
		failErr = s.failErr
		s.failLSN = 0
	}
	s.mu.Unlock()
	if entered != nil {
		close(entered)
		<-release
	}
	if failErr != nil {
		return failErr
	}
	return s.Staging.Add(lsn, payload)
}

func TestRuntimeFollowerStageFloorBlocksAdvanceCommitAndFenceUntilStagingAdd(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(505))
	engFS := sim.NewSimFS(sim.NewRand(606))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	baseEng := newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: engFS})
	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})
	wrapEng := &pauseAddEngine{
		mapEngine: baseEng,
		staging: &pauseAddStaging{
			Staging:   baseEng.Staging(),
			pauseLSN:  2, // pause before LSN 2 enters staging
			enteredCh: enteredCh,
			releaseCh: releaseCh,
		},
	}

	rt, err := OpenRuntime(context.Background(), RuntimeConfig{
		ShardID:                  1,
		RecordType:               wal.RecKVOp,
		VisibilityMode:           VisibilityApplied,
		Engine:                   wrapEng,
		WAL:                      w,
		WALCoord:                 coord,
		Clock:                    clk,
		Term:                     1,
		CommitTracking:           true,
		DisableBackgroundApplier: true,
	})
	require.NoError(t, err)
	require.NoError(t, rt.UnfenceFollower(1))
	t.Cleanup(func() {
		if !rt.Closed() {
			_ = rt.Close()
		}
		_ = w.Close()
	})

	b1, _ := makeSignedKVRecords(t, 1, 1, 1, 0, 3)
	stageDone := make(chan ReplicatedStage, 1)
	stageErr := make(chan error, 1)
	go func() {
		st, sErr := rt.StageReplicated(b1)
		stageErr <- sErr
		stageDone <- st
	}()

	<-enteredCh

	// Flush WAL so DurableLSN == 3 while LSN 2..3 have NOT yet entered staging!
	require.NoError(t, w.Flush())
	require.Equal(t, uint64(3), rt.DurableLSN())

	// P0-1(a): AdvanceCommit(3) MUST be capped at followerStageFloorLSN (0)!
	rt.AdvanceCommit(3)
	require.Equal(t, uint64(0), rt.CommittedLSN(), "AdvanceCommit must not pass records not yet inserted into staging")

	// P0-1(b): Fence() MUST wait for staging.Add to finish before returning!
	fenceDone := make(chan error, 1)
	go func() {
		_, _, _, fErr := rt.Fence()
		fenceDone <- fErr
	}()
	select {
	case fErr := <-fenceDone:
		t.Fatalf("Fence() returned before StageReplicated finished staging.Add: %v", fErr)
	case <-time.After(15 * time.Millisecond):
	}

	// Release staging.Add; both StageReplicated and Fence complete cleanly.
	close(releaseCh)
	require.NoError(t, <-stageErr)
	_ = <-stageDone
	require.NoError(t, <-fenceDone)

	// Now AdvanceCommit(3) advances to 3 and DrainApply applies all 3 records.
	rt.AdvanceCommit(3)
	require.Equal(t, uint64(3), rt.CommittedLSN())
	require.NoError(t, rt.DrainApply(context.Background()))
	require.Equal(t, uint64(3), rt.AppliedLSN())
	for lsn := uint64(1); lsn <= 3; lsn++ {
		val, ok := baseEng.Get(fmt.Sprintf("k%d", lsn))
		require.True(t, ok, "missing key for lsn %d", lsn)
		require.Equal(t, fmt.Sprintf("v%d", lsn), val)
	}
}

func TestRuntimeFollowerStageReplicatedImmediateWALLastLSNAndStageGenGuard(t *testing.T) {
	rt, _, _, _ := newStagedFollowerTestEnv(t, 1, 0)
	b1, _ := makeSignedKVRecords(t, 1, 1, 1, 0, 2)

	st1, err := rt.StageReplicated(b1)
	require.NoError(t, err)
	// P1-1: walLastLSN must be updated immediately in StageReplicated.
	require.Equal(t, uint64(2), rt.walLastLSN.Load())
	require.NoError(t, rt.WaitReplicatedDurable(st1))

	// P1-2: Fence + Unfence (promotion) bumps stageGen without bumping resetGen;
	// CompleteReplicated must reject stale st1 with ErrFenced.
	_, _, _, err = rt.Fence()
	require.NoError(t, err)
	require.NoError(t, rt.Unfence(2))

	err = rt.CompleteReplicated(st1)
	require.ErrorIs(t, err, ErrFenced, "CompleteReplicated must reject stale stageGen after Fence/promotion")

	// P2-2: alreadyDurable stage must also reject after Fence bumps stageGen.
	stEmpty, err := rt.StageReplicated(nil)
	require.NoError(t, err)
	_, _, _, err = rt.Fence()
	require.NoError(t, err)
	require.ErrorIs(t, rt.CompleteReplicated(stEmpty), ErrFenced)
}

func TestRuntimeFollowerStageReplicatedPartialAddFailureLatchesCatchup(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(707))
	engFS := sim.NewSimFS(sim.NewRand(808))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	baseEng := newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: engFS})
	wrapEng := &pauseAddEngine{
		mapEngine: baseEng,
		staging: &pauseAddStaging{
			Staging: baseEng.Staging(),
			failLSN: 2,
			failErr: errMapValidation, // non-fatal ClassCallerValidation error after WAL append
		},
	}

	rt, err := OpenRuntime(context.Background(), RuntimeConfig{
		ShardID:                  1,
		RecordType:               wal.RecKVOp,
		VisibilityMode:           VisibilityApplied,
		Engine:                   wrapEng,
		WAL:                      w,
		WALCoord:                 coord,
		Clock:                    clk,
		Term:                     1,
		CommitTracking:           true,
		DisableBackgroundApplier: true,
	})
	require.NoError(t, err)
	require.NoError(t, rt.UnfenceFollower(1))
	t.Cleanup(func() {
		if !rt.Closed() {
			_ = rt.Close()
		}
		_ = w.Close()
	})

	b1, _ := makeSignedKVRecords(t, 1, 1, 1, 0, 2)
	_, err = rt.StageReplicated(b1)
	require.ErrorIs(t, err, errMapValidation)
	// P1-3: Any non-ErrClosed staging.Add error after AppendBatchStaged must
	// latch fatal health + needsCatchup + fenced.
	require.Error(t, rt.UnhealthyError())
	require.True(t, rt.NeedsCatchup())
	require.True(t, rt.Fenced())
}

func TestRuntimeFollowerBeginStagedDrainWaitsForWaitReplicatedDurable(t *testing.T) {
	rt, _, gateFS, _ := newStagedFollowerTestEnv(t, 1, 0)
	b1, h1 := makeSignedKVRecords(t, 1, 1, 1, 0, 2)
	b2, _ := makeSignedKVRecords(t, 1, 1, 3, h1, 2)

	entered, release := gateFS.ArmGateOnce()
	st1, err := rt.StageReplicated(b1)
	require.NoError(t, err)

	waitDone := make(chan error, 1)
	go func() { waitDone <- rt.WaitReplicatedDurable(st1) }()
	<-entered

	// Truncate must wait for in-flight WaitReplicatedDurable to exit AND block
	// new StageReplicated calls until Truncate finishes.
	truncDone := make(chan error, 1)
	go func() { truncDone <- rt.Truncate(1, 0, 0) }()
	select {
	case tErr := <-truncDone:
		t.Fatalf("Truncate returned while WaitReplicatedDurable was active: %v", tErr)
	case <-time.After(15 * time.Millisecond):
	}

	b2Done := make(chan error, 1)
	go func() {
		_, sErr := rt.StageReplicated(b2)
		b2Done <- sErr
	}()
	select {
	case sErr := <-b2Done:
		t.Fatalf("StageReplicated bypassed stagedDrainWaiters: %v", sErr)
	case <-time.After(15 * time.Millisecond):
	}

	release()
	require.NoError(t, <-waitDone)
	require.NoError(t, <-truncDone)
	// After truncation back to 0, b2 (LSN 3) fails WAL non-monotonic/prefix check
	// cleanly rather than racing with Truncate.
	_ = <-b2Done
	require.Equal(t, uint64(0), rt.DurableLSN())
}

func TestRuntimeFollowerStageFloorStaysLatchedOnPostWALAddError(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(909))
	engFS := sim.NewSimFS(sim.NewRand(910))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	baseEng := newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: engFS})
	wrapEng := &pauseAddEngine{
		mapEngine: baseEng,
		staging: &pauseAddStaging{
			Staging: baseEng.Staging(),
			failLSN: 2,
			failErr: errMapValidation,
		},
	}

	rt, err := OpenRuntime(context.Background(), RuntimeConfig{
		ShardID:                  1,
		RecordType:               wal.RecKVOp,
		VisibilityMode:           VisibilityApplied,
		Engine:                   wrapEng,
		WAL:                      w,
		WALCoord:                 coord,
		Clock:                    clk,
		Term:                     1,
		CommitTracking:           true,
		DisableBackgroundApplier: true,
	})
	require.NoError(t, err)
	require.NoError(t, rt.UnfenceFollower(1))
	t.Cleanup(func() {
		if !rt.Closed() {
			_ = rt.Close()
		}
		_ = w.Close()
	})

	b1, _ := makeSignedKVRecords(t, 1, 1, 1, 0, 2)
	_, err = rt.StageReplicated(b1)
	require.ErrorIs(t, err, errMapValidation)

	// P0-1: followerStageFloorLSN MUST stay latched at 0 (not reset to MaxUint64)
	// after a post-WAL-append staging.Add failure!
	require.Equal(t, uint64(0), rt.followerStageFloorLSN.Load())
	require.NoError(t, w.Flush())
	rt.AdvanceCommit(2)
	require.Equal(t, uint64(0), rt.CommittedLSN())

	// WipeForInstall resets followerStageFloorLSN back to MaxUint64.
	require.NoError(t, rt.WipeForInstall())
	require.Equal(t, uint64(^uint64(0)), rt.followerStageFloorLSN.Load())
}

func TestRuntimeUnfenceRejectsPreDurableWALLastLSNOnPrimaryGuard(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	gateFS := newSyncGateFS(sim.NewSimFS(sim.NewRand(911)))
	engFS := sim.NewSimFS(sim.NewRand(912))
	w, err := wal.Open(gateFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	errColdAhead := errors.New("cold ahead of durable WAL")
	guardEng := &unfenceGuardEngine{
		mapEngine: newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: engFS}),
		guardErr:  errColdAhead,
	}
	guardEng.minWALLSN.Store(2)

	rt, err := OpenRuntime(context.Background(), RuntimeConfig{
		ShardID:                  1,
		RecordType:               wal.RecKVOp,
		VisibilityMode:           VisibilityApplied,
		Engine:                   guardEng,
		WAL:                      w,
		WALCoord:                 coord,
		Clock:                    clk,
		Term:                     1,
		StartFenced:              true,
		CommitTracking:           true,
		DisableBackgroundApplier: true,
	})
	require.NoError(t, err)
	require.NoError(t, rt.UnfenceFollower(1))
	t.Cleanup(func() {
		if !rt.Closed() {
			_ = rt.Close()
		}
		_ = w.Close()
	})

	// Stage LSN 1..2 (walLastLSN == 2, DurableLSN == 0).
	b1, _ := makeSignedKVRecords(t, 1, 1, 1, 0, 2)
	st1, err := rt.StageReplicated(b1)
	require.NoError(t, err)
	require.Equal(t, uint64(2), rt.walLastLSN.Load())
	require.Equal(t, uint64(0), rt.DurableLSN())

	// P0-2: Unfence MUST pass DurableLSN (0 < 2) to CanUnfencePrimary and reject!
	err = rt.Unfence(2)
	require.ErrorIs(t, err, errColdAhead, "Unfence must reject when DurableLSN < coldMax even if staged walLastLSN >= coldMax")
	require.True(t, rt.ReplicaOnly())

	// Once WaitReplicatedDurable makes DurableLSN == 2, Unfence succeeds!
	require.NoError(t, rt.WaitReplicatedDurable(st1))
	require.Equal(t, uint64(2), rt.DurableLSN())
	require.NoError(t, rt.Unfence(2))
	require.False(t, rt.ReplicaOnly())
}

func TestRuntimeStageReplicatedAdvancesTermImmediatelyAndWaitRejectsStaleGen(t *testing.T) {
	rt, _, _, _ := newStagedFollowerTestEnv(t, 1, 0)
	b1, _ := makeSignedKVRecords(t, 1, 3, 1, 0, 2)

	// P1-3: StageReplicated advances r.term immediately upon AppendBatchStaged.
	st1, err := rt.StageReplicated(b1)
	require.NoError(t, err)
	require.Equal(t, uint64(3), rt.Term(), "StageReplicated must advance r.term immediately")

	// P1-1: Truncate bumps resetGen/stageGen; WaitReplicatedDurable must reject
	// stale st1 with ErrFenced before incrementing inFlightWaitDurable!
	require.NoError(t, rt.Truncate(3, 0, 0))
	require.ErrorIs(t, rt.WaitReplicatedDurable(st1), ErrFenced)
}

func TestRuntimeCompleteReplicatedWithCommitRejectsAfterPromotion(t *testing.T) {
	rt, _, _, _ := newStagedFollowerTestEnv(t, 1, 0)
	b1, _ := makeSignedKVRecords(t, 1, 1, 1, 0, 2)

	st1, err := rt.StageReplicated(b1)
	require.NoError(t, err)
	require.NoError(t, rt.WaitReplicatedDurable(st1))

	// Promote to open primary before CompleteReplicatedWithCommit runs.
	_, _, _, err = rt.Fence()
	require.NoError(t, err)
	require.NoError(t, rt.Unfence(2))

	// P1-2: Atomic CompleteReplicatedWithCommit must reject with ErrFenced and
	// leave CommittedLSN untouched!
	err = rt.CompleteReplicatedWithCommit(st1, 2)
	require.ErrorIs(t, err, ErrFenced)
	require.Equal(t, uint64(0), rt.CommittedLSN())
}
