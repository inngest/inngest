package shard

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestWave4P0_AppendReplicatedProtectsStagingWindowAcrossFenceUnfenceAndAdvanceCommit
// verifies P0-1: AppendReplicated protects its WAL-append-to-staging.Add window
// with followerStageFloorLSN and followerStageActive (including panic safety) so
// AdvanceCommit cannot publish past un-staged records and Fence/Unfence wait
// until staging.Add completes.
func TestWave4P0_AppendReplicatedProtectsStagingWindowAcrossFenceUnfenceAndAdvanceCommit(t *testing.T) {
	t.Run("BlocksAdvanceCommitFenceAndUnfenceUntilStagingAdd", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(4101))
		engFS := sim.NewSimFS(sim.NewRand(4102))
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
				pauseLSN:  2,
				enteredCh: enteredCh,
				releaseCh: releaseCh,
			},
		}

		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:        4101,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			Engine:         wrapEng,
			WAL:            w,
			WALCoord:       coord,
			Clock:          clk,
			Term:           1,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
		})
		require.NoError(t, err)
		require.NoError(t, rt.UnfenceFollower(1))
		t.Cleanup(func() {
			if !rt.Closed() {
				_ = rt.Close()
			}
			_ = w.Close()
		})

		b1, _ := makeSignedKVRecords(t, 4101, 1, 1, 0, 3)
		appendDone := make(chan error, 1)
		go func() {
			appendDone <- rt.AppendReplicated(b1)
		}()

		<-enteredCh

		// AppendReplicated has already made LSN 1..3 durable in the WAL, while
		// LSN 2..3 have NOT yet entered engine staging.
		require.Equal(t, uint64(3), rt.DurableLSN())
		require.True(t, rt.followerStageActiveAtomic.Load())
		require.Equal(t, uint64(0), rt.followerStageFloorLSN.Load())

		// AdvanceCommit(3) must stay capped at followerStageFloorLSN (0).
		rt.AdvanceCommit(3)
		require.Equal(t, uint64(0), rt.CommittedLSN(), "AdvanceCommit must not pass un-staged AppendReplicated records")

		// Both Fence() and Unfence() must wait until AppendReplicated finishes staging.Add.
		fenceDone := make(chan error, 1)
		go func() {
			_, _, _, fErr := rt.Fence()
			fenceDone <- fErr
		}()
		unfenceDone := make(chan error, 1)
		go func() {
			unfenceDone <- rt.Unfence(2)
		}()
		select {
		case fErr := <-fenceDone:
			t.Fatalf("Fence returned before AppendReplicated finished staging.Add: %v", fErr)
		case uErr := <-unfenceDone:
			t.Fatalf("Unfence returned before AppendReplicated finished staging.Add: %v", uErr)
		case <-time.After(20 * time.Millisecond):
		}

		close(releaseCh)
		require.NoError(t, <-appendDone)
		require.NoError(t, <-fenceDone)
		require.NoError(t, <-unfenceDone)

		require.Equal(t, uint64(math.MaxUint64), rt.followerStageFloorLSN.Load())
		require.False(t, rt.followerStageActiveAtomic.Load())

		rt.AdvanceCommit(3)
		require.Equal(t, uint64(3), rt.CommittedLSN())
		require.NoError(t, rt.DrainApply(context.Background()))
		require.Equal(t, uint64(3), rt.AppliedLSN())
		for lsn := uint64(1); lsn <= 3; lsn++ {
			val, ok := baseEng.Get(fmt.Sprintf("k%d", lsn))
			require.True(t, ok)
			require.Equal(t, fmt.Sprintf("v%d", lsn), val)
		}
	})

	t.Run("PanicInStagingAddKeepsFloorLatchedAndClearsActive", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(4103))
		engFS := sim.NewSimFS(sim.NewRand(4104))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)

		baseEng := newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: engFS})
		wrapEng := &panicAddEngine{
			mapEngine: baseEng,
			staging: &panicAddStaging{
				Staging:  baseEng.Staging(),
				panicLSN: 2,
			},
		}

		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:        4103,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			Engine:         wrapEng,
			WAL:            w,
			WALCoord:       coord,
			Clock:          clk,
			Term:           1,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
		})
		require.NoError(t, err)
		require.NoError(t, rt.UnfenceFollower(1))
		t.Cleanup(func() {
			if !rt.Closed() {
				_ = rt.Close()
			}
			_ = w.Close()
		})

		b1, _ := makeSignedKVRecords(t, 4103, 1, 1, 0, 2)
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_ = rt.AppendReplicated(b1)
		}()
		require.NotNil(t, recovered)

		// followerStageFloorLSN must stay latched at 0 while followerStageActive is cleared.
		require.Equal(t, uint64(0), rt.followerStageFloorLSN.Load())
		require.False(t, rt.followerStageActiveAtomic.Load())
		rt.AdvanceCommit(2)
		require.Equal(t, uint64(0), rt.CommittedLSN())

		// Fence must not deadlock after the recovered panic.
		_, _, _, err = rt.Fence()
		require.NoError(t, err)
	})
}

type panicAddEngine struct {
	*mapEngine
	staging *panicAddStaging
}

func (e *panicAddEngine) Staging() Staging { return e.staging }

type panicAddStaging struct {
	Staging
	panicLSN uint64
}

func (s *panicAddStaging) Add(lsn uint64, payload []byte) error {
	if lsn == s.panicLSN {
		panic("injected staging.Add panic")
	}
	return s.Staging.Add(lsn, payload)
}

type gatingReadCommitWaiter struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *gatingReadCommitWaiter) WaitCommitted(ctx context.Context, _ uint64) error {
	w.once.Do(func() { close(w.entered) })
	select {
	case <-w.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestWave4P0_WaitCommittedWithResetGenRejectsStaleCommitAfterTruncate verifies
// P0-2: waitCommittedWithResetGen uses advanceCommitGuardedFull instead of
// unguarded SetCommittedLSN so a stale waiter after Truncate + replacement write
// at the same LSN can never commit the uncommitted replacement record.
func TestWave4P0_WaitCommittedWithResetGenRejectsStaleCommitAfterTruncate(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 4105, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})
	rt := env.rt

	waiter := &gatingReadCommitWaiter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	rt.SetReadCommitWaiter(waiter)

	// Stage W1 at LSN 1 (durable in WAL, uncommitted).
	st1, err := env.eng.StageOnly(rt, mapOp{Key: "k1", Val: "old"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st1.Append))
	require.Equal(t, uint64(1), st1.ID.LSN)
	require.Equal(t, uint64(0), rt.CommittedLSN())

	// Hook shard.commit.before_publish so even if waitCommittedWithResetGen's
	// pre-check passed right before Truncate, advanceCommitGuardedFull itself
	// catches the stale resetGen/stageGen under stageMu.RLock!
	var injected atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "shard.commit.before_publish" && injected.CompareAndSwap(false, true) {
			_, _, _, fErr := rt.Fence()
			if fErr != nil {
				panic(fErr)
			}
			if tErr := rt.Truncate(st1.ID.Term, 0, 0); tErr != nil {
				panic(tErr)
			}
			if uErr := rt.Unfence(st1.ID.Term); uErr != nil {
				panic(uErr)
			}
			stRepl, sErr := env.eng.StageOnly(rt, mapOp{Key: "k1", Val: "replacement-uncommitted"})
			if sErr != nil {
				panic(sErr)
			}
			if wErr := env.w.WaitDurable(stRepl.Append); wErr != nil {
				panic(wErr)
			}
		}
	})
	defer sim.SetPointHook(nil)

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- rt.waitCommittedWithResetGen(ctx, st1.ID.LSN, true, st1.ID.StageGen, st1.ID.Term, true, st1.ResetGen)
	}()

	<-waiter.entered
	close(waiter.release)

	err = <-waitDone
	require.True(t, injected.Load(), "expected shard.commit.before_publish hook to fire")
	require.ErrorIs(t, err, ErrFenced, "stale waitCommittedWithResetGen must fail with ErrFenced after Truncate")
	require.Equal(t, uint64(0), rt.CommittedLSN(), "stale waiter must NEVER commit replacement record at same LSN")
}

type gatingUnfenceGuardEngine struct {
	*mapEngine
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (e *gatingUnfenceGuardEngine) CanUnfencePrimary(_ uint64) error {
	e.once.Do(func() {
		close(e.entered)
		<-e.release
	})
	return nil
}

// TestWave4P0_UnfenceDoesNotRaceStageReplicatedAndDoesNotStarve verifies P0-3:
// (a) StageReplicated and AppendReplicated cannot sneak into WAL/staging while
// Unfence is between CanUnfencePrimary and clearing replicaOnly/fenced, and
// reject with ErrFenced once promotion completes;
// (b) Fence, AppendTermBarrier, and Unfence do not starve under continuous
// follower replication traffic.
func TestWave4P0_UnfenceDoesNotRaceStageReplicatedAndDoesNotStarve(t *testing.T) {
	t.Run("ZeroTOCTOUBetweenCanUnfencePrimaryAndRoleClear", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(4106))
		engFS := sim.NewSimFS(sim.NewRand(4107))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)

		guardEng := &gatingUnfenceGuardEngine{
			mapEngine: newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: engFS}),
			entered:   make(chan struct{}),
			release:   make(chan struct{}),
		}
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:        4106,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			Engine:         guardEng,
			WAL:            w,
			WALCoord:       coord,
			Clock:          clk,
			Term:           1,
			StartFenced:    true,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
		})
		require.NoError(t, err)
		require.NoError(t, rt.UnfenceFollower(1))
		t.Cleanup(func() {
			if !rt.Closed() {
				_ = rt.Close()
			}
			_ = w.Close()
		})

		unfenceDone := make(chan error, 1)
		go func() { unfenceDone <- rt.Unfence(2) }()
		<-guardEng.entered

		// While Unfence is paused inside CanUnfencePrimary, launch both
		// StageReplicated and AppendReplicated as follower traffic.
		b1, _ := makeSignedKVRecords(t, 4106, 1, 1, 0, 2)
		stageDone := make(chan error, 1)
		go func() {
			_, sErr := rt.StageReplicated(b1)
			stageDone <- sErr
		}()
		appendDone := make(chan error, 1)
		go func() {
			appendDone <- rt.AppendReplicated(b1)
		}()

		select {
		case sErr := <-stageDone:
			t.Fatalf("StageReplicated bypassed Unfence follower barrier: %v", sErr)
		case aErr := <-appendDone:
			t.Fatalf("AppendReplicated bypassed Unfence follower barrier: %v", aErr)
		case <-time.After(20 * time.Millisecond):
		}
		require.Equal(t, uint64(0), rt.StagedLSN())
		require.Equal(t, uint64(0), rt.DurableLSN())

		close(guardEng.release)
		require.NoError(t, <-unfenceDone)
		require.False(t, rt.ReplicaOnly())
		require.False(t, rt.Fenced())

		// Both stale follower entrants wake up after promotion and must fail closed.
		require.ErrorIs(t, <-stageDone, ErrFenced)
		require.ErrorIs(t, <-appendDone, ErrFenced)
		require.Equal(t, uint64(0), rt.StagedLSN(), "stale follower traffic must not touch WAL after promotion")
		require.Equal(t, uint64(0), rt.DurableLSN())
	})

	t.Run("FenceBarrierUnfenceDoNotStarveUnderContinuousFollowerTraffic", func(t *testing.T) {
		rt, _, _, _ := newStagedFollowerTestEnv(t, 4108, 0)

		stop := make(chan struct{})
		var nextLSN uint64 = 1
		var prevHash uint64
		var seqMu sync.Mutex
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					seqMu.Lock()
					recs, h := makeSignedKVRecords(t, 4108, 1, nextLSN, prevHash, 1)
					st, sErr := rt.StageReplicated(recs)
					if sErr == nil {
						nextLSN++
						prevHash = h
					}
					seqMu.Unlock()
					if sErr == nil {
						if wErr := rt.WaitReplicatedDurable(st); wErr == nil {
							_ = rt.CompleteReplicated(st)
						}
					}
				}
			}()
		}

		// Let follower traffic run briefly, then Fence -> AppendTermBarrier -> Unfence.
		time.Sleep(10 * time.Millisecond)

		done := make(chan error, 1)
		go func() {
			if _, _, _, fErr := rt.Fence(); fErr != nil {
				done <- fmt.Errorf("Fence: %w", fErr)
				return
			}
			if _, bErr := rt.AppendTermBarrier(2); bErr != nil {
				done <- fmt.Errorf("AppendTermBarrier: %w", bErr)
				return
			}
			if uErr := rt.Unfence(2); uErr != nil {
				done <- fmt.Errorf("Unfence: %w", uErr)
				return
			}
			done <- nil
		}()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			close(stop)
			t.Fatal("Fence/AppendTermBarrier/Unfence starved under continuous follower traffic")
		}
		close(stop)
		wg.Wait()
	})
}

type pinGateEngine struct {
	*mapEngine
	staging *pinGateStaging
}

func (e *pinGateEngine) Staging() Staging { return e.staging }

func (e *pinGateEngine) Close() error {
	e.staging.engineClosed.Store(true)
	return e.mapEngine.Close()
}

type pinGateStaging struct {
	Staging
	engineClosed atomic.Bool
	usedClosed   atomic.Bool

	mu              sync.Mutex
	gatePersist     bool
	gateLastLSN     bool
	gateOutcome     bool
	entered         chan struct{}
	release         chan struct{}
	lastSetPersLSN  atomic.Uint64
	lastSetLastLSN  atomic.Uint64
	truncateCalls   atomic.Int32
}

func (s *pinGateStaging) arm(which string) (entered <-chan struct{}, release func()) {
	s.mu.Lock()
	s.gatePersist = which == "persist"
	s.gateLastLSN = which == "last"
	s.gateOutcome = which == "outcome"
	s.entered = make(chan struct{})
	s.release = make(chan struct{})
	ent := s.entered
	rel := s.release
	s.mu.Unlock()
	var once sync.Once
	return ent, func() { once.Do(func() { close(rel) }) }
}

func (s *pinGateStaging) maybeGate(which string) {
	if s.engineClosed.Load() {
		s.usedClosed.Store(true)
	}
	s.mu.Lock()
	var ent, rel chan struct{}
	if (which == "persist" && s.gatePersist) ||
		(which == "last" && s.gateLastLSN) ||
		(which == "outcome" && s.gateOutcome) {
		ent = s.entered
		rel = s.release
		s.gatePersist = false
		s.gateLastLSN = false
		s.gateOutcome = false
	}
	s.mu.Unlock()
	if ent != nil {
		close(ent)
		<-rel
	}
	if s.engineClosed.Load() {
		s.usedClosed.Store(true)
	}
}

func (s *pinGateStaging) SetPersistedCommitLSN(lsn uint64) {
	s.maybeGate("persist")
	s.lastSetPersLSN.Store(lsn)
	s.Staging.SetPersistedCommitLSN(lsn)
}

func (s *pinGateStaging) SetLastLSN(lsn uint64) {
	s.maybeGate("last")
	s.lastSetLastLSN.Store(lsn)
	s.Staging.SetLastLSN(lsn)
}

func (s *pinGateStaging) Truncate(lsn uint64) {
	s.truncateCalls.Add(1)
	s.Staging.Truncate(lsn)
}

func (s *pinGateStaging) OutcomeFor(id RecordID) (bool, error) {
	s.maybeGate("outcome")
	if op, ok := s.Staging.(OutcomeProvider); ok {
		return op.OutcomeFor(id)
	}
	return true, nil
}

// TestWave4P0_OffStageMuStagingCallsPinnedAgainstResetTruncateAndClose verifies
// P0/P1-4: off-stageMu engine staging calls (NotifyPersistedCommit,
// PersistCommit, AppendTermBarrier SetLastLSN, and Finish/finishOutcomeKnown
// OutcomeFor) acquire an engine/staging pin so Close and Truncate wait for them
// and never cause use-after-Close or clobber post-Truncate state.
func TestWave4P0_OffStageMuStagingCallsPinnedAgainstResetTruncateAndClose(t *testing.T) {
	newPinnedEnv := func(t *testing.T, shardID uint32) (*Runtime, *wal.WAL, *pinGateEngine) {
		t.Helper()
		clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(uint64(shardID))), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		base := newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: sim.NewSimFS(sim.NewRand(uint64(shardID + 1)))})
		eng := &pinGateEngine{
			mapEngine: base,
			staging:   &pinGateStaging{Staging: base.Staging()},
		}
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:        shardID,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			Engine:         eng,
			WAL:            w,
			Clock:          clk,
			Term:           1,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
		})
		require.NoError(t, err)
		t.Cleanup(func() {
			if !rt.Closed() {
				_ = rt.Close()
			}
			_ = w.Close()
		})
		return rt, w, eng
	}

	t.Run("PersistCommitPinnedAgainstTruncateAndClose", func(t *testing.T) {
		rt, w, eng := newPinnedEnv(t, 4110)
		st1, err := eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		st2, err := eng.StageOnly(rt, mapOp{Key: "k2", Val: "v2"})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st2.Append))
		rt.AdvanceCommit(1)
		_, _, _, err = rt.Fence()
		require.NoError(t, err)

		entered, release := eng.staging.arm("persist")
		persistDone := make(chan error, 1)
		go func() { persistDone <- rt.PersistCommit(1) }()
		<-entered

		// Truncate(1) must wait for in-flight SetPersistedCommitLSN to finish!
		truncDone := make(chan error, 1)
		go func() { truncDone <- rt.Truncate(1, 1, st1.Record.PrefixHash) }()
		select {
		case err := <-truncDone:
			t.Fatalf("Truncate bypassed staging op pin during SetPersistedCommitLSN: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		require.Equal(t, int32(0), eng.staging.truncateCalls.Load())

		release()
		require.NoError(t, <-persistDone)
		require.NoError(t, <-truncDone)
		require.False(t, eng.staging.usedClosed.Load())
	})

	t.Run("AppendTermBarrierSetLastLSNPinnedAgainstClose", func(t *testing.T) {
		rt, _, eng := newPinnedEnv(t, 4112)
		_, _, _, err := rt.Fence()
		require.NoError(t, err)

		entered, release := eng.staging.arm("last")
		barrierDone := make(chan error, 1)
		go func() {
			_, bErr := rt.AppendTermBarrier(2)
			barrierDone <- bErr
		}()
		<-entered
		// walLastLSN was already updated atomically under stageMu.Lock() before SetLastLSN!
		require.Equal(t, uint64(1), rt.walLastLSN.Load())

		closeDone := make(chan error, 1)
		go func() { closeDone <- rt.Close() }()
		select {
		case err := <-closeDone:
			t.Fatalf("Close bypassed engine pin during AppendTermBarrier SetLastLSN: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		require.False(t, eng.staging.engineClosed.Load())

		release()
		require.NoError(t, <-barrierDone)
		require.NoError(t, <-closeDone)
		require.False(t, eng.staging.usedClosed.Load(), "SetLastLSN must never run after engine.Close()")
	})

	t.Run("OutcomeForPinnedAgainstClose", func(t *testing.T) {
		rt, w, eng := newPinnedEnv(t, 4114)
		st1, err := eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st1.Append))
		rt.AdvanceCommit(1)
		require.NoError(t, rt.DrainApply(context.Background()))

		entered, release := eng.staging.arm("outcome")
		outDone := make(chan bool, 1)
		go func() {
			known, _ := rt.finishOutcomeKnown(st1)
			outDone <- known
		}()
		<-entered

		closeDone := make(chan error, 1)
		go func() { closeDone <- rt.Close() }()
		select {
		case err := <-closeDone:
			t.Fatalf("Close bypassed engine pin during OutcomeFor: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		require.False(t, eng.staging.engineClosed.Load())

		release()
		<-outDone
		require.NoError(t, <-closeDone)
		require.False(t, eng.staging.usedClosed.Load(), "OutcomeFor must never run after engine.Close()")
	})
}

// wave4NoOutcomeEngine wraps mapEngine without implementing OutcomeProvider on Staging.
type wave4NoOutcomeEngine struct {
	*mapEngine
	staging wave4NoOutcomeStaging
}

func (e *wave4NoOutcomeEngine) Staging() Staging { return e.staging }

type wave4NoOutcomeStaging struct{ Staging }

// TestWave4P1_FinishOutcomeKnownRejectsSameTermTruncatedWrite verifies P1-5:
// finishOutcomeKnown re-verifies resetGen and term AFTER reading committedLSN /
// visibleLSN / OutcomeFor so a same-term Truncate + replacement write at the
// same LSN is never reported as a known outcome for the truncated write.
func TestWave4P1_FinishOutcomeKnownRejectsSameTermTruncatedWrite(t *testing.T) {
	t.Run("VisibilityPrimaryPreCommit", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4120, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})
		rt := env.rt

		st1, err := rt.StageWithHook(encodeMapOps(mapOp{Key: "k1", Val: "old"}), func(id RecordID) error {
			rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st1.Append))

		// Same-term Fence -> TruncateWAL(1, 0, 0) -> RebuildFromWAL(0) -> Unfence(1).
		_, _, _, err = rt.Fence()
		require.NoError(t, err)
		require.NoError(t, rt.TruncateWAL(1, 0, 0))
		require.NoError(t, rt.RebuildFromWAL(context.Background(), 0, func(_ []wal.Record, _ uint64) error {
			rt.SetPrimaryAppliedLSN(0)
			return nil
		}))
		require.NoError(t, rt.Unfence(1))

		// Replacement write at the exact same (Term=1, LSN=1), committed!
		st2, err := rt.StageWithHook(encodeMapOps(mapOp{Key: "k1", Val: "new"}), func(id RecordID) error {
			rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, st1.ID.LSN, st2.ID.LSN)
		require.Equal(t, st1.ID.Term, st2.ID.Term)
		require.NotEqual(t, st1.ResetGen, st2.ResetGen)
		require.NoError(t, env.w.WaitDurable(st2.Append))
		rt.AdvanceCommit(st2.ID.LSN)

		knownOld, outErr := rt.finishOutcomeKnown(st1)
		require.False(t, knownOld, "truncated write must not report known outcome")
		require.NoError(t, outErr)

		knownNew, outErr := rt.finishOutcomeKnown(st2)
		require.True(t, knownNew, "replacement write must report known outcome")
		require.NoError(t, outErr)
	})

	t.Run("NoOutcomeProviderConcurrentSameTermTruncate", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(4121)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		base := newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: sim.NewSimFS(sim.NewRand(4122))})
		eng := &wave4NoOutcomeEngine{
			mapEngine: base,
			staging:   wave4NoOutcomeStaging{Staging: base.Staging()},
		}
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:        4121,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			Engine:         eng,
			WAL:            w,
			Clock:          clk,
			Term:           1,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
		})
		require.NoError(t, err)
		t.Cleanup(func() {
			if !rt.Closed() {
				_ = rt.Close()
			}
			_ = w.Close()
		})

		st1, err := base.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st1.Append))

		// Race finishOutcomeKnown(st1) against same-term Fence + Truncate + replacement commit/apply.
		stop := make(chan struct{})
		var falsePositive atomic.Bool
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if known, _ := rt.finishOutcomeKnown(st1); known {
					falsePositive.Store(true)
					return
				}
			}
		}()

		_, _, _, err = rt.Fence()
		require.NoError(t, err)
		require.NoError(t, rt.Truncate(1, 0, 0))
		require.NoError(t, rt.Unfence(1))
		st2, err := base.StageOnly(rt, mapOp{Key: "k1", Val: "v2"})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st2.Append))
		rt.AdvanceCommit(1)
		require.NoError(t, rt.DrainApply(context.Background()))

		time.Sleep(5 * time.Millisecond)
		close(stop)
		wg.Wait()
		require.False(t, falsePositive.Load(), "finishOutcomeKnown must NEVER report true for truncated write")
	})
}

// TestWave4P1_ReclaimWALAbortsFloorPublishOnConcurrentStageGenBump verifies
// P1-6: ReclaimWAL with walCoord != nil re-verifies stageGen under stageMu.RLock
// before updating reclaimFloor and emitting ReclaimPublishFloor.
func TestWave4P1_ReclaimWALAbortsFloorPublishOnConcurrentStageGenBump(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 4130, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.ApplyMode = ApplyModeManual
	})
	rt := env.rt

	// Advance checkpoint and floor to F=3 first.
	for i := 1; i <= 2; i++ {
		st, err := env.eng.StageOnly(rt, mapOp{Key: fmt.Sprintf("k%d", i), Val: "v"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
	}
	rt.AdvanceCommit(2)
	require.NoError(t, rt.DrainApply(ctx))
	require.NoError(t, rt.ReclaimWAL(ctx))
	require.Equal(t, uint64(3), rt.ReclaimFloor())

	// Stage, commit, and apply LSN 3.
	st3, err := env.eng.StageOnly(rt, mapOp{Key: "k3", Val: "v"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st3.Append))
	rt.AdvanceCommit(3)
	require.NoError(t, rt.DrainApply(ctx))

	var (
		traceMu     sync.Mutex
		sawPublish  bool
		sawAbort    bool
		fencedOnce  atomic.Bool
	)
	rt.SetTraceSink(func(ev TraceEvent) {
		traceMu.Lock()
		defer traceMu.Unlock()
		if ev.Action == "ReclaimPublishFloor" {
			sawPublish = true
		}
		if ev.Action == "ReclaimAbortStale" {
			sawAbort = true
		}
	})

	// Inject Fence (bumping stageGen WITHOUT bumping resetGen) right at
	// shard.reclaim.before_publish_floor (after UpdateCheckpointGuarded!).
	sim.SetPointHook(func(point string) {
		if point == "shard.reclaim.before_publish_floor" && fencedOnce.CompareAndSwap(false, true) {
			rt.SetFenced(true)
		}
	})
	defer sim.SetPointHook(nil)

	require.NoError(t, rt.ReclaimWAL(ctx))
	require.True(t, fencedOnce.Load(), "expected shard.reclaim.before_publish_floor hook to fire")
	require.Equal(t, uint64(3), rt.ReclaimFloor(), "ReclaimWAL must not publish floor after concurrent stageGen bump")
	traceMu.Lock()
	require.False(t, sawPublish, "must not emit ReclaimPublishFloor after concurrent stageGen bump")
	require.True(t, sawAbort, "must emit ReclaimAbortStale after concurrent stageGen bump")
	traceMu.Unlock()
}

// TestWave4P1_PostWALAppendStagingFailureLatchesCatchup verifies P1-7:
// post-WAL-append staging failures in BOTH StageWithHook (with WAL) and
// AppendReplicated latch healthErr, needsCatchup, and fenced (and keep
// followerStageFloorLSN latched in AppendReplicated).
func TestWave4P1_PostWALAppendStagingFailureLatchesCatchup(t *testing.T) {
	t.Run("StageWithHookWithWAL", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4140, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.ApplyMode = ApplyModeManual
		})
		rt := env.rt

		_, err := rt.StageWithHook(encodeMapOps(mapOp{Key: "k1", Val: "v1"}), func(RecordID) error {
			return errMapValidation
		})
		require.ErrorIs(t, err, errMapValidation)
		require.ErrorIs(t, rt.UnhealthyError(), errMapValidation)
		require.True(t, rt.NeedsCatchup(), "post-WAL StageWithHook failure must latch needsCatchup")
		require.True(t, rt.Fenced(), "post-WAL StageWithHook failure must latch fenced")
	})

	t.Run("AppendReplicatedWithWAL", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(4141))
		engFS := sim.NewSimFS(sim.NewRand(4142))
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
			ShardID:        4141,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			Engine:         wrapEng,
			WAL:            w,
			WALCoord:       coord,
			Clock:          clk,
			Term:           1,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
		})
		require.NoError(t, err)
		require.NoError(t, rt.UnfenceFollower(1))
		t.Cleanup(func() {
			if !rt.Closed() {
				_ = rt.Close()
			}
			_ = w.Close()
		})

		b1, _ := makeSignedKVRecords(t, 4141, 1, 1, 0, 2)
		err = rt.AppendReplicated(b1)
		require.ErrorIs(t, err, errMapValidation)
		require.ErrorIs(t, rt.UnhealthyError(), errMapValidation)
		require.True(t, rt.NeedsCatchup(), "post-WAL AppendReplicated staging failure must latch needsCatchup")
		require.True(t, rt.Fenced(), "post-WAL AppendReplicated staging failure must latch fenced")
		require.Equal(t, uint64(0), rt.followerStageFloorLSN.Load(), "followerStageFloorLSN must stay latched")
		rt.AdvanceCommit(2)
		require.Equal(t, uint64(0), rt.CommittedLSN())
	})
}

type stalledSpillEngine struct {
	*mapEngine
	staging *stalledSpillStaging
}

func (e *stalledSpillEngine) Staging() Staging { return e.staging }

func (e *stalledSpillEngine) SpillForHeadroom(_ context.Context, _ uint64) error {
	return nil
}

type stalledSpillStaging struct {
	Staging
	calls int
}

func (s *stalledSpillStaging) Apply(upTo uint64) ApplyResult {
	s.calls++
	return ApplyResult{
		NeedPersistedCommit: upTo,
		Err:                 nil,
	}
}

// TestWave4P1_ReplayStalledHeadroomSpillReturnsErrorNotNil verifies P1-8:
// applyReplayCommittedLocked returns a non-nil descriptive error (never nil)
// when NeedPersistedCommit stalls without progress and res.Err == nil.
func TestWave4P1_ReplayStalledHeadroomSpillReturnsErrorNotNil(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(4150))
	engFS := sim.NewSimFS(sim.NewRand(4151))

	// Populate WAL with committed LSN 1..2 and close cleanly.
	w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	eng1 := newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: engFS})
	rt1, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:           4150,
		RecordType:        wal.RecKVOp,
		VisibilityMode:    VisibilityApplied,
		Engine:            eng1,
		WAL:               w1,
		Clock:             clk,
		LocalCommitPolicy: LocalCommitPersist,
		ApplyMode:         ApplyModeManual,
	})
	require.NoError(t, err)
	_, err = eng1.Put(ctx, rt1, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	_, err = eng1.Put(ctx, rt1, mapOp{Key: "k2", Val: "v2"})
	require.NoError(t, err)
	require.NoError(t, rt1.Close())
	require.NoError(t, w1.Close())

	// Reopen with stalledSpillEngine that returns NeedPersistedCommit > 0 with Err == nil repeatedly.
	w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w2.Close() }()
	base2 := newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: engFS})
	stalledEng := &stalledSpillEngine{
		mapEngine: base2,
		staging:   &stalledSpillStaging{Staging: base2.Staging()},
	}
	_, err = OpenRuntime(ctx, RuntimeConfig{
		ShardID:        4150,
		RecordType:     wal.RecKVOp,
		VisibilityMode: VisibilityApplied,
		Engine:         stalledEng,
		WAL:            w2,
		Clock:          clk,
		ApplyMode:      ApplyModeManual,
	})
	require.Error(t, err, "stalled NeedPersistedCommit with res.Err==nil must fail replay with non-nil error")
	require.Contains(t, err.Error(), "replay headroom spill stalled")
	require.GreaterOrEqual(t, stalledEng.staging.calls, 2)
}

// TestWave4P2_SetReplicationHookNilFlushErrorPreservesLSNOrder verifies P2-9:
// if SetReplicationHook(nil) fails to flush the WAL while C > D on a buffered
// primary, hasHook stays true (with hookDetaching=true) so CheckLSNOrder never
// violates C <= D.
func TestWave4P2_SetReplicationHookNilFlushErrorPreservesLSNOrder(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	gateFS := newSyncGateFS(sim.NewSimFS(sim.NewRand(4160)))
	engFS := sim.NewSimFS(sim.NewRand(4161))
	w, err := wal.Open(gateFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(time.Hour))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	coord.SetShardAutoSync(4160, false)

	eng := newMapEngine(mapEngineConfig{Mode: VisibilityCommitOverlay, FS: engFS})
	rt, err := OpenRuntime(context.Background(), RuntimeConfig{
		ShardID:        4160,
		RecordType:     wal.RecKVOp,
		VisibilityMode: VisibilityCommitOverlay,
		Engine:         eng,
		WAL:            w,
		WALCoord:       coord,
		Clock:          clk,
		Term:           1,
		CommitTracking: true,
		ApplyMode:      ApplyModeManual,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		if !rt.Closed() {
			_ = rt.Close()
		}
		_ = w.Close()
	})

	rt.SetReplicationHook(noopReplicationHook{})

	// Stage LSN 1 buffered (S=1, D=0) and advance quorum commit (C=1 > D=0).
	st1, err := eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	require.Equal(t, uint64(1), st1.ID.LSN)
	require.Equal(t, uint64(0), rt.DurableLSN())
	rt.AdvanceCommit(1)
	require.Equal(t, uint64(1), rt.CommittedLSN())
	require.Equal(t, uint64(0), rt.DurableLSN())

	// Fail WAL flush during SetReplicationHook(nil).
	gateFS.FailNextSync(errors.New("simulated EIO"))
	rt.SetReplicationHook(nil)

	require.True(t, rt.hasHook.Load(), "hasHook must stay true when flush failed with C > D")
	require.True(t, rt.hookDetaching.Load(), "hookDetaching must stay true when flush failed with C > D")
	wm := rt.Watermarks()
	require.True(t, wm.BufferedPrimaryWAL)
	require.NoError(t, wm.CheckLSNOrder(), "Watermarks must still satisfy CheckLSNOrder after failed flush")
	require.Error(t, rt.UnhealthyError())
}

// TestWave4P2_PanicSafeStageMuAndTransientStateCleanup verifies P2-10 and P2-11:
// panic-safe stageMu unlock across external callbacks, applyWaitingOnStage reset,
// wipedForInstall reset on AbortSnapshotInstall(markerOK==false), and
// applyWaiters backing-array shrink.
func TestWave4P2_PanicSafeStageMuAndTransientStateCleanup(t *testing.T) {
	t.Run("StageWithHookPanicUnlocksStageMu", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4170, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.ApplyMode = ApplyModeManual
		})
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_, _ = env.rt.StageWithHook(encodeMapOps(mapOp{Key: "k", Val: "v"}), func(RecordID) error {
				panic("boom in onStaged")
			})
		}()
		require.NotNil(t, recovered)

		// Must be able to acquire stageMu.Lock() immediately without deadlock.
		env.rt.stageMu.Lock()
		env.rt.stageMu.Unlock()
	})

	t.Run("ClearApplyWaitingOnStageAndShrinkApplyWaiters", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4171, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.ApplyMode = ApplyModeManual
			c.CommitTracking = true
		})
		rt := env.rt

		// P2-11a: clearApplyTransientStateLocked clears applyWaitingOnStage.
		rt.applyStateMu.Lock()
		rt.applyWaitingOnStage = true
		rt.clearApplyTransientStateLocked()
		require.False(t, rt.applyWaitingOnStage)
		rt.applyStateMu.Unlock()

		// P2-11c: applyWaiters backing array shrinks when empty and cap > 64.
		waiters := make([]*applyWaiter, 100)
		for i := range waiters {
			waiters[i] = rt.registerApplyWaiter(uint64(i + 1))
		}
		rt.applyWaitMu.Lock()
		require.Greater(t, cap(rt.applyWaiters), 64)
		rt.applyWaitMu.Unlock()

		rt.broadcastApplyWaiters()
		for _, w := range waiters {
			rt.unregisterApplyWaiter(w, true)
		}
		rt.applyWaitMu.Lock()
		require.Empty(t, rt.applyWaiters)
		require.LessOrEqual(t, cap(rt.applyWaiters), 64, "applyWaiters backing array must shrink when empty")
		rt.applyWaitMu.Unlock()
	})

	t.Run("AbortSnapshotInstallMarkerFailurePreservesWipedForInstallState", func(t *testing.T) {
		ctx := context.Background()
		env := newTestRuntimeEnv(t, 4172, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.LocalCommitPolicy = LocalCommitPersist
			c.CommitTracking = false
			c.ApplyMode = ApplyModeManual
		})
		rt := env.rt

		// Advance WAL P/R above 0 before wiping.
		_, err := env.eng.Put(ctx, rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, rt.ReclaimWAL(ctx))
		require.Equal(t, uint64(1), rt.PersistedCommittedLSN())

		require.NoError(t, rt.WipeForInstall())
		require.True(t, rt.wipedForInstall.Load())

		// Case 1: WipeForInstall -> AbortSnapshotInstall with failing WriteInstallMarker
		// must KEEP wipedForInstall=true so zeroed watermarks never expose stale WAL P/R!
		env.eng.mu.Lock()
		env.eng.writeMarkerErr = sim.ErrInjectedIO
		env.eng.mu.Unlock()

		err = rt.AbortSnapshotInstall()
		require.ErrorIs(t, err, sim.ErrInjectedIO)
		require.True(t, rt.wipedForInstall.Load(), "wipedForInstall must stay true when engine is still wiped with zeroed watermarks")
		require.NoError(t, rt.Watermarks().CheckLSNOrder())
		require.Equal(t, uint64(0), rt.PersistedCommittedLSN())
		require.Equal(t, uint64(0), rt.ReplayStartLSN())

		// Case 2: ResetFromSnapshot preserving verified snapshot on RemoveInstallMarker +
		// re-write failure clears wipedForInstall=false and keeps it false across AbortSnapshotInstall(!markerOK).
		env.eng.mu.Lock()
		env.eng.writeMarkerErr = nil
		env.eng.mu.Unlock()
		require.NoError(t, rt.WipeForInstall())
		require.NoError(t, env.eng.StageSnapshotFiles(5, map[string]string{"snap": "v"}, true))
		env.eng.mu.Lock()
		env.eng.removeMarkerErr = sim.ErrInjectedIO
		env.eng.writeMarkerErr = sim.ErrInjectedIO
		env.eng.mu.Unlock()

		err = rt.ResetFromSnapshot(ctx, 2, 5, 0xCAFE)
		require.ErrorIs(t, err, sim.ErrInjectedIO)
		require.False(t, rt.wipedForInstall.Load(), "ResetFromSnapshot preserving verified snapshot must clear wipedForInstall")
		require.NoError(t, rt.Watermarks().CheckLSNOrder())

		// mapEngine.writeMarkerErr is one-shot; re-arm it for AbortSnapshotInstall.
		env.eng.mu.Lock()
		env.eng.writeMarkerErr = sim.ErrInjectedIO
		env.eng.mu.Unlock()
		err = rt.AbortSnapshotInstall()
		require.ErrorIs(t, err, sim.ErrInjectedIO)
		require.False(t, rt.wipedForInstall.Load(), "AbortSnapshotInstall(!markerOK) must preserve wipedForInstall=false for preserved snapshot")
		require.NoError(t, rt.Watermarks().CheckLSNOrder())
	})
}

// TestWave4SecondPassP1Regressions covers the 3 second-pass review P1 fixes:
// P1-2 (fenced/barrier-active StageReplicated & AppendReplicated racing Unfence)
// and P1-3 (LocalCommitInWAL + needsCatchup + SetCommitTracking(true) keeps P <= C).
func TestWave4SecondPassP1Regressions(t *testing.T) {
	t.Run("FencedBarrierEntrantsRacingUnfenceRejectedWithErrFenced", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(4190))
		engFS := sim.NewSimFS(sim.NewRand(4191))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)

		guardEng := &gatingUnfenceGuardEngine{
			mapEngine: newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: engFS}),
			entered:   make(chan struct{}),
			release:   make(chan struct{}),
		}
		// StartFenced=true with replicaOnly=false (fenced former primary promoting via Unfence).
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:        4190,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			Engine:         guardEng,
			WAL:            w,
			WALCoord:       coord,
			Clock:          clk,
			Term:           1,
			StartFenced:    true,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
		})
		require.NoError(t, err)
		require.False(t, rt.ReplicaOnly())
		require.True(t, rt.Fenced())
		t.Cleanup(func() {
			if !rt.Closed() {
				_ = rt.Close()
			}
			_ = w.Close()
		})

		unfenceDone := make(chan error, 1)
		go func() { unfenceDone <- rt.Unfence(2) }()
		<-guardEng.entered

		// Both fenced/barrier-active StageReplicated and AppendReplicated enter while
		// replicaOnly==false, fenced==true, followerStageBarrierActive>0.
		b1, _ := makeSignedKVRecords(t, 4190, 1, 1, 0, 2)
		stageDone := make(chan error, 1)
		go func() {
			_, sErr := rt.StageReplicated(b1)
			stageDone <- sErr
		}()
		appendDone := make(chan error, 1)
		go func() {
			appendDone <- rt.AppendReplicated(b1)
		}()

		select {
		case sErr := <-stageDone:
			t.Fatalf("StageReplicated bypassed Unfence barrier: %v", sErr)
		case aErr := <-appendDone:
			t.Fatalf("AppendReplicated bypassed Unfence barrier: %v", aErr)
		case <-time.After(20 * time.Millisecond):
		}

		close(guardEng.release)
		require.NoError(t, <-unfenceDone)
		require.False(t, rt.ReplicaOnly())
		require.False(t, rt.Fenced())

		require.ErrorIs(t, <-stageDone, ErrFenced, "fenced/barrier StageReplicated racing Unfence must reject with ErrFenced")
		require.ErrorIs(t, <-appendDone, ErrFenced, "fenced/barrier AppendReplicated racing Unfence must reject with ErrFenced")
		require.Equal(t, uint64(0), rt.StagedLSN())
		require.Equal(t, uint64(0), rt.DurableLSN())
	})

	t.Run("LocalCommitInWALNeedsCatchupSetCommitTrackingPreservesPBound", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4192, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.LocalCommitPolicy = LocalCommitInWAL
			c.CommitTracking = false
			c.ApplyMode = ApplyModeManual
		})
		rt := env.rt

		// Stage LSN 1 without Finish (autoCommit in WAL), then trigger post-WAL hook failure
		// so needsCatchup=true while walP=1 > C=0.
		_, err := env.eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		_, _, _, err = rt.Fence()
		require.NoError(t, err)
		require.Equal(t, uint64(0), rt.CommittedLSN())
		require.Equal(t, uint64(1), env.w.PersistedCommittedLSN(4192))

		rt.unfenceMu.Lock()
		rt.latchNeedsCatchupAndFenceLocked()
		rt.unfenceMu.Unlock()

		// SetCommitTracking(true) while needsCatchup=true must NOT advance C and
		// PersistedCommittedLSN() must remain <= C (zero P > C panic).
		rt.SetCommitTracking(true)
		require.Equal(t, uint64(0), rt.CommittedLSN())
		require.Equal(t, uint64(0), rt.PersistedCommittedLSN())
		require.NoError(t, rt.Watermarks().CheckLSNOrder())
	})
}

// TestWave4FuzzerRegressions promotes the 4 P0/P1 bugs caught by
// TestShardCrashAndFaultFuzzer into permanent focused regression tests.
func TestWave4FuzzerRegressions(t *testing.T) {
	t.Run("LocalCommitInWALSetCommitTrackingPreservesLSNOrder", func(t *testing.T) {
		ctx := context.Background()
		env := newTestRuntimeEnv(t, 4180, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.LocalCommitPolicy = LocalCommitInWAL
			c.CommitTracking = false
			c.ApplyMode = ApplyModeManual
		})
		rt := env.rt

		// Stage without Finish, then Fence flushes WAL (walP=1 > C=0).
		_, err := env.eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		_, _, _, err = rt.Fence()
		require.NoError(t, err)
		require.Equal(t, uint64(0), rt.CommittedLSN())
		require.Equal(t, uint64(1), env.w.PersistedCommittedLSN(4180))

		// Enabling commit tracking must advance C to walP before exposing walP so P <= C holds.
		rt.SetCommitTracking(true)
		require.NoError(t, rt.Watermarks().CheckLSNOrder())
		require.Equal(t, uint64(1), rt.CommittedLSN())
		require.Equal(t, uint64(1), rt.PersistedCommittedLSN())
		require.NoError(t, rt.DrainApply(ctx))
		val, ok := env.eng.Get("k1")
		require.True(t, ok)
		require.Equal(t, "v1", val)
	})

	t.Run("LocalCommitInWALSetReadCommitWaiterPreservesLSNOrder", func(t *testing.T) {
		ctx := context.Background()
		env := newTestRuntimeEnv(t, 4184, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.LocalCommitPolicy = LocalCommitInWAL
			c.CommitTracking = false
			c.ApplyMode = ApplyModeManual
		})
		rt := env.rt

		st, err := env.eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		require.Equal(t, uint64(0), rt.CommittedLSN())
		require.Equal(t, uint64(1), env.w.PersistedCommittedLSN(4184))

		// SetReadCommitWaiter enables commit tracking via SetCommitTracking(true)
		// so P <= C holds without panicking AssertLSNOrder.
		waiter := &gatingReadCommitWaiter{entered: make(chan struct{}), release: make(chan struct{})}
		rt.SetReadCommitWaiter(waiter)
		require.NoError(t, rt.Watermarks().CheckLSNOrder())
		require.Equal(t, uint64(1), rt.CommittedLSN())
		require.Equal(t, uint64(1), rt.PersistedCommittedLSN())
		require.NoError(t, rt.DrainApply(ctx))
	})

	t.Run("AbortSnapshotInstallAfterForgetSetsWipedForInstall", func(t *testing.T) {
		ctx := context.Background()
		env := newTestRuntimeEnv(t, 4181, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.LocalCommitPolicy = LocalCommitPersist
			c.CommitTracking = false
			c.ApplyMode = ApplyModeManual
		})
		rt := env.rt

		_, err := env.eng.Put(ctx, rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		_, err = env.eng.Put(ctx, rt, mapOp{Key: "k2", Val: "v2"})
		require.NoError(t, err)
		require.NoError(t, rt.ReclaimWAL(ctx))
		require.Greater(t, rt.ReclaimFloor(), uint64(1))

		// Simulate WipeForInstall where WipeLocal failed (installing=false, wipedForInstall=false,
		// walRegistered=true, reclaimFloor>1), followed by AbortSnapshotInstall().
		err = rt.AbortSnapshotInstall()
		require.NoError(t, err)
		require.True(t, rt.wipedForInstall.Load())
		require.NoError(t, rt.Watermarks().CheckLSNOrder())
		require.Equal(t, uint64(0), rt.PersistedCommittedLSN())
		require.Equal(t, uint64(0), rt.ReplayStartLSN())
	})

	t.Run("RebuildFromWALRefusesBelowCommittedBeforeMutatingDRAM", func(t *testing.T) {
		ctx := context.Background()
		env := newTestRuntimeEnv(t, 4182, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})
		rt := env.rt

		st1, err := rt.StageWithHook(encodeMapOps(mapOp{Key: "k1", Val: "v1"}), func(id RecordID) error {
			rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st1.Append))
		rt.AdvanceCommit(1) // C=1, P=0, K=0
		_, _, _, err = rt.Fence()
		require.NoError(t, err)

		replayCalled := false
		err = rt.RebuildFromWAL(ctx, 0, func(_ []wal.Record, _ uint64) error {
			replayCalled = true
			return nil
		})
		require.ErrorIs(t, err, ErrNeedsCatchup)
		require.False(t, replayCalled, "RebuildFromWAL must reject maxLSN < committedLSN BEFORE invoking replayFn")
	})

	t.Run("ResetClampsReclaimFloorToActivePinWAL", func(t *testing.T) {
		ctx := context.Background()
		env := newTestRuntimeEnv(t, 4183, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.LocalCommitPolicy = LocalCommitPersist
			c.CommitTracking = false
			c.ApplyMode = ApplyModeManual
		})
		rt := env.rt

		for i := 1; i <= 3; i++ {
			_, err := env.eng.Put(ctx, rt, mapOp{Key: fmt.Sprintf("k%d", i), Val: "v"})
			require.NoError(t, err)
		}
		require.NoError(t, rt.ReclaimWAL(ctx))
		require.Equal(t, uint64(3), rt.CheckpointLSN())

		unpin := rt.PinWAL(1)
		defer unpin()
		require.Equal(t, uint64(1), rt.ReclaimFloor())

		// AppendShardReset at LSN 5 (K=3 -> nextFloorLSN(K)=4 > pin 1) must clamp F <= 1.
		require.NoError(t, rt.AppendShardReset(2, 5, 0xCAFE))
		require.LessOrEqual(t, rt.ReclaimFloor(), uint64(1), "AppendShardReset must not raise reclaimFloor above active PinWAL")
		require.NoError(t, rt.Watermarks().CheckLSNOrder())

		// Replicated RecShardReset at LSN 6 must also preserve F <= 1.
		require.NoError(t, rt.UnfenceFollower(2))
		require.NoError(t, rt.AppendReplicated([]wal.Record{{
			Type:       wal.RecShardReset,
			ShardID:    4183,
			Term:       2,
			LSN:        6,
			PrefixHash: 0xBEEF,
		}}))
		require.LessOrEqual(t, rt.ReclaimFloor(), uint64(1), "replicated RecShardReset must not raise reclaimFloor above active PinWAL")
		require.NoError(t, rt.Watermarks().CheckLSNOrder())
	})
}

type typedNilKeepFSEngine struct {
	*mapEngine
}

func (e *typedNilKeepFSEngine) KeepFS() sys.FileStore {
	var fs *sim.SimFS
	return fs
}

func (e *typedNilKeepFSEngine) KeepLocal() error { return nil }

func (e *typedNilKeepFSEngine) KeptSummary() (uint64, map[string]uint64) { return 0, nil }

// TestWave4_TypedNilKeepFSDoesNotPanic verifies that a LocalDataKeeper returning
// a typed-nil *sim.SimFS inside sys.FileStore is normalized to nil by keepFS()
// and never panics in WipeForInstall, beginWipe, or endWipe.
func TestWave4_TypedNilKeepFSDoesNotPanic(t *testing.T) {
	var nilSimFS *sim.SimFS
	require.True(t, isNilFileStore(nil))
	require.True(t, isNilFileStore(nilSimFS))
	require.False(t, isNilFileStore(sim.NewSimFS(sim.NewRand(4198))))

	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(4199))
	engFS := sim.NewSimFS(sim.NewRand(4200))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	baseEng := newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: engFS})
	eng := &typedNilKeepFSEngine{mapEngine: baseEng}

	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:        4199,
		RecordType:     wal.RecKVOp,
		VisibilityMode: VisibilityApplied,
		Engine:         eng,
		WAL:            w,
		WALCoord:       coord,
		Clock:          clk,
		Term:           1,
		CommitTracking: true,
		ApplyMode:      ApplyModeManual,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		if !rt.Closed() {
			_ = rt.Close()
		}
		_ = w.Close()
	})

	require.Nil(t, rt.keepFS())
	keep, err := rt.keepsLocalData()
	require.NoError(t, err)
	require.False(t, keep)
	require.NoError(t, rt.beginWipe(false))
	require.NoError(t, rt.endWipe())

	require.NoError(t, rt.WipeForInstall())
	require.NoError(t, rt.endWipe())
	require.NoError(t, rt.AbortSnapshotInstall())
}

// TestWave4_UnfencedPrimaryTruncateDoesNotDisruptConcurrentWrites verifies that
// Truncate and TruncateWAL reject an unfenced primary BEFORE calling
// beginStagedDrain / PauseAndDrainApply so concurrent healthy primary writes
// never observe transient stagedDrainActive and never fail with ErrFenced /
// ErrMutationOutcomeUnknown.
func TestWave4_UnfencedPrimaryTruncateDoesNotDisruptConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 4201, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.LocalCommitPolicy = LocalCommitPersist
		c.CommitTracking = false
		c.ApplyMode = ApplyModeBackground
	})
	rt := env.rt

	const (
		numWriters   = 4
		writesPerGor = 60
	)
	stopTrunc := make(chan struct{})
	var truncWg sync.WaitGroup
	var truncErrCh = make(chan error, 1)
	truncWg.Add(2)
	go func() {
		defer truncWg.Done()
		for {
			select {
			case <-stopTrunc:
				return
			default:
			}
			err := rt.Truncate(1, 0, 0)
			if !errors.Is(err, ErrFenced) {
				select {
				case truncErrCh <- fmt.Errorf("Truncate on unfenced primary = %v, want ErrFenced", err):
				default:
				}
				return
			}
		}
	}()
	go func() {
		defer truncWg.Done()
		for {
			select {
			case <-stopTrunc:
				return
			default:
			}
			err := rt.TruncateWAL(1, 0, 0)
			if !errors.Is(err, ErrFenced) {
				select {
				case truncErrCh <- fmt.Errorf("TruncateWAL on unfenced primary = %v, want ErrFenced", err):
				default:
				}
				return
			}
		}
	}()

	var writeWg sync.WaitGroup
	writeErrCh := make(chan error, numWriters)
	for w := range numWriters {
		writeWg.Add(1)
		go func(worker int) {
			defer writeWg.Done()
			for i := range writesPerGor {
				k := fmt.Sprintf("w%d-k%d", worker, i)
				v := fmt.Sprintf("v-%d-%d", worker, i)
				if _, err := env.eng.Put(ctx, rt, mapOp{Key: k, Val: v}); err != nil {
					writeErrCh <- fmt.Errorf("writer %d iter %d: %w", worker, i, err)
					return
				}
			}
		}(w)
	}

	writeWg.Wait()
	close(stopTrunc)
	truncWg.Wait()

	select {
	case err := <-truncErrCh:
		t.Fatal(err)
	default:
	}
	select {
	case err := <-writeErrCh:
		t.Fatal(err)
	default:
	}

	for w := range numWriters {
		for i := range writesPerGor {
			k := fmt.Sprintf("w%d-k%d", w, i)
			v, ok := env.eng.Get(k)
			require.True(t, ok, "missing acked key %s", k)
			require.Equal(t, fmt.Sprintf("v-%d-%d", w, i), v)
		}
	}
}
