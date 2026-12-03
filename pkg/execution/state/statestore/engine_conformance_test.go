package statestore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/statestore"
	"github.com/inngest/inngest/pkg/execution/state/statestore/statestoretest"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

func newTestEngineServiceFactory(arenaBytes int, poison bool) statestoretest.ServiceFactory {
	return func(t *testing.T, clock *sim.SimClock, _ *sim.Rand, pd statestoretest.PauseDeleteRecorder) statev2.RunService {
		t.Helper()
		eng, err := engine.New(
			engine.WithClock(clock),
			engine.WithArenaBytes(arenaBytes),
			engine.WithMaxRuns(4096),
			engine.WithPoisonOnFree(poison),
			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		t.Cleanup(func() {
			if err := eng.Close(); err != nil {
				t.Errorf("engine.Close: %v", err)
			}
		})
		return statestore.NewEngineService(eng, statestore.WithPauseDeleter(pd))
	}
}

func TestEngineConformance(t *testing.T) {
	statestoretest.RunConformance(t, newTestEngineServiceFactory(32<<20, true))
}

func TestEngineDifferentialFuzzStrict(t *testing.T) {
	seeds := []uint64{1, 42, 1337, 20260401, 987654321, 0xCAFEBABE}
	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			h1 := statestoretest.RunDifferentialFuzz(t, statestoretest.FuzzConfig{
				Seed:            seed,
				Ops:             1000,
				MaxRuns:         24,
				RedisCompatMode: false,
			}, newTestEngineServiceFactory(32<<20, true))
			if seed == 42 {
				// Prove bit-for-bit identical determinism on replay.
				h2 := statestoretest.RunDifferentialFuzz(t, statestoretest.FuzzConfig{
					Seed:            seed,
					Ops:             1000,
					MaxRuns:         24,
					RedisCompatMode: false,
				}, newTestEngineServiceFactory(32<<20, true))
				if h1 != h2 {
					t.Fatalf("non-deterministic fuzz transcript: %s vs %s", h1, h2)
				}
			}
		})
	}
}

func newTieredSimFS(rng *sim.Rand) (walFS, coldFS *sim.SimFS) {
	walFS = sim.NewSimFS(rng.Derive("wal"))
	coldFS = sim.NewSimFS(rng.Derive("cold"))
	coldFS.SetRequireAlignedIO(cold.PageSize)
	return walFS, coldFS
}

type processClock struct {
	parent *sim.SimClock
	mu     sync.Mutex
	killed bool
	timers []sys.Timer
}

func newProcessClock(parent *sim.SimClock) *processClock {
	return &processClock{parent: parent}
}

func (c *processClock) Now() time.Time         { return c.parent.Now() }
func (c *processClock) NowMS() int64           { return c.parent.NowMS() }
func (c *processClock) MonoNow() time.Duration { return c.parent.MonoNow() }

func (c *processClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	c.mu.Lock()
	if c.killed {
		c.mu.Unlock()
		return noopSimTimer{}
	}
	t := c.parent.AfterFunc(d, func() {
		c.mu.Lock()
		dead := c.killed
		c.mu.Unlock()
		if dead {
			return
		}
		fn()
	})
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	return t
}

func (c *processClock) Kill() {
	c.mu.Lock()
	c.killed = true
	timers := c.timers
	c.timers = nil
	c.mu.Unlock()
	for _, t := range timers {
		t.Stop()
	}
}

type noopSimTimer struct{}

func (noopSimTimer) Stop() bool               { return false }
func (noopSimTimer) Reset(time.Duration) bool { return false }

func hardCrash(t *testing.T, eng *engine.Engine, pclk *processClock, walFS, coldFS *sim.SimFS, mode sim.PowerLossMode) {
	t.Helper()
	if pclk != nil {
		pclk.Kill()
	}
	eng.AbandonAfterCrash()
	walFS.Crash(mode)
	if coldFS != nil {
		coldFS.Crash(mode)
	}
}

func makeTieredID(rng *sim.Rand, clock *sim.SimClock, acct, env, app, fn uuid.UUID) statev2.ID {
	return statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: fn,
		Tenant: statev2.Tenant{
			AppID:     app,
			EnvID:     env,
			AccountID: acct,
		},
	}
}

func makeJSONString(size int, fill byte) []byte {
	if size < 2 {
		size = 2
	}
	b := make([]byte, size)
	b[0] = '"'
	b[size-1] = '"'
	for i := 1; i < size-1; i++ {
		b[i] = fill + byte(i%26)
	}
	return b
}

func normalizeInboxWaitSet(ws statev2.InboxWaitSet) statev2.InboxWaitSet {
	if len(ws.Waits) == 0 {
		ws.Waits = nil
	}
	if len(ws.Closed) == 0 {
		ws.Closed = nil
	}
	if len(ws.Answered) == 0 {
		ws.Answered = nil
	}
	return ws
}

func drainColdDefrag(t *testing.T, eng *engine.Engine) (int, int) {
	t.Helper()
	blocks := 0
	deltas := 0
	for i := 0; i < 128; i++ {
		res, err := eng.DefragStep()
		if errors.Is(err, cold.ErrNoEligibleBlock) {
			return blocks, deltas
		}
		if err != nil {
			t.Fatalf("DefragStep(%d): %v", i, err)
		}
		blocks++
		deltas += res.DeltasRelocated
	}
	t.Fatalf("drainColdDefrag did not converge after 128 steps")
	return blocks, deltas
}

func quiesceAndVerifyConservation(t *testing.T, svc *statestore.Service) {
	t.Helper()
	eng := svc.Engine()
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}
	drainColdDefrag(t, eng)
	if _, err := eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	if err := sim.VerifyConservation(svc); err != nil {
		t.Fatalf("VerifyConservation: %v (cpLSN=%d cold=%+v wal=%+v)", err, eng.CheckpointLSN(), eng.ColdStats(), eng.WALStats())
	}
}

// TestTieredConformanceWithWALAndCold runs the full deterministic v2.RunService
// conformance suite against a WAL+Cold-backed Engine (with strict 4 KiB
// O_DIRECT alignment enforced on coldFS) and verifies exact resource
// conservation at quiescence.
func TestTieredConformanceWithWALAndCold(t *testing.T) {
	factory := func(t *testing.T, clock *sim.SimClock, rng *sim.Rand, pd statestoretest.PauseDeleteRecorder) statev2.RunService {
		t.Helper()
		walFS, coldFS := newTieredSimFS(rng)
		eng, err := engine.New(
			engine.WithClock(clock),
			engine.WithArenaBytes(32<<20),
			engine.WithMaxRuns(4096),
			engine.WithPoisonOnFree(true),
			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
			engine.WithWALStore(walFS, wal.WithSegmentBytes(256<<10)),
			engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		t.Cleanup(func() {
			if err := eng.Close(); err != nil {
				t.Errorf("engine.Close: %v", err)
			}
		})
		return statestore.NewEngineService(eng, statestore.WithPauseDeleter(pd))
	}
	statestoretest.RunConformance(t, factory)

	t.Run("WithAuxSpillStore", func(t *testing.T) {
		auxFactory := func(t *testing.T, clock *sim.SimClock, rng *sim.Rand, pd statestoretest.PauseDeleteRecorder) statev2.RunService {
			t.Helper()
			walFS, coldFS := newTieredSimFS(rng)
			auxFS := sim.NewSimFS(rng.Derive("aux"))
			eng, err := engine.New(
				engine.WithClock(clock),
				engine.WithArenaBytes(32<<20),
				engine.WithMaxRuns(4096),
				engine.WithPoisonOnFree(true),
				engine.WithKeyTTL(24*time.Hour),
				engine.WithClaimTTL(24*time.Hour),
				engine.WithWALStore(walFS, wal.WithSegmentBytes(256<<10)),
				engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
				engine.WithAuxSpillStore(auxFS),
			)
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}
			t.Cleanup(func() {
				if err := eng.Close(); err != nil {
					t.Errorf("engine.Close: %v", err)
				}
			})
			return statestore.NewEngineService(eng, statestore.WithPauseDeleter(pd))
		}
		statestoretest.RunConformance(t, auxFactory)
	})

	t.Run("QuiescenceConservationAfterColdLifecycle", func(t *testing.T) {
		ctx := context.Background()
		clock := sim.NewSimClock(time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(7701)
		walFS, coldFS := newTieredSimFS(rng)
		eng, err := engine.New(
			engine.WithClock(clock),
			engine.WithArenaBytes(32<<20),
			engine.WithPoisonOnFree(true),
			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
			engine.WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()
		svc := statestore.NewEngineService(eng)

		acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
		var ids []statev2.ID
		for i := 0; i < 12; i++ {
			id := makeTieredID(rng, clock, acct, env, app, fn)
			if _, err := svc.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     id,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("conf-%d", i)}),
				},
				Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"e","i":%d}`, i))},
			}); err != nil {
				t.Fatalf("Create %d: %v", i, err)
			}
			if _, err := svc.SaveStep(ctx, id, "s1", makeJSONString(8<<10, 'a')); err != nil {
				t.Fatalf("SaveStep %d: %v", i, err)
			}
			if i%2 == 0 {
				if err := eng.FlushRun(id.RunID); err != nil {
					t.Fatalf("FlushRun %d: %v", i, err)
				}
			}
			if i%4 == 0 {
				// Wakeup cold run into TierColdWithHotDelta.
				if _, err := svc.SaveStep(ctx, id, "s2", makeJSONString(4<<10, 'b')); err != nil {
					t.Fatalf("SaveStep wakeup %d: %v", i, err)
				}
			}
			ids = append(ids, id)
		}
		for _, id := range ids {
			if err := svc.Delete(ctx, id); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		}
		quiesceAndVerifyConservation(t, svc)
	})
}

// TestTieredWALCrashRecoveryFuzz runs 5 deterministic seeds x 260 ops
// interleaving ALL v2.RunService mutations, FlushAgedRuns, DefragStep,
// ReclaimWAL, and repeated SimFS.Crash across PowerLossDropAll,
// PowerLossReorderSubset, and PowerLossTornPage + full Engine reopen/recovery,
// asserting 100% exact parity against statestoretest.Oracle on every
// acknowledged operation and 0 resource leaks at quiescence.
func TestTieredWALCrashRecoveryFuzz(t *testing.T) {
	seeds := []uint64{101, 2026, 4242, 9001, 0xBEEF5}
	crashModes := []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}

	sameErr := func(a, b error) bool {
		if a == nil && b == nil {
			return true
		}
		if a == nil || b == nil {
			return false
		}
		for _, target := range []error{
			statev2.ErrRunNotFound,
			state.ErrEventNotFound,
			state.ErrIdentifierExists,
			state.ErrIdentifierTombstone,
			statev2.ErrDuplicateResponse,
			statev2.ErrIdempotentResponse,
			statev2.ErrDeferLimitExceeded,
			statev2.ErrDeferInputAggregateExceeded,
			statev2.ErrInboxClosed,
			statev2.ErrInboxStepsFull,
			statev2.ErrInboxStateFull,
		} {
			if errors.Is(a, target) || errors.Is(b, target) {
				return errors.Is(a, target) && errors.Is(b, target)
			}
		}
		return a.Error() == b.Error()
	}

	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			ctx := context.Background()
			rng := sim.NewRand(seed)
			clock := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
			walFS, coldFS := newTieredSimFS(rng)
			oracle := statestoretest.NewOracle(clock, nil)

			var curPClk *processClock
			openService := func() (*statestore.Service, *engine.Engine) {
				curPClk = newProcessClock(clock)
				eng, err := engine.New(
					engine.WithClock(curPClk),
					engine.WithArenaBytes(32<<20),
					engine.WithMaxRuns(2048),
					engine.WithPoisonOnFree(true),
					engine.WithKeyTTL(24*time.Hour),
					engine.WithClaimTTL(24*time.Hour),
					engine.WithFlushAge(20*time.Second),
					engine.WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
					engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
				)
				if err != nil {
					t.Fatalf("seed=%d New/Recover: %v", seed, err)
				}
				return statestore.NewEngineService(eng), eng
			}

			svc, eng := openService()
			defer func() {
				if eng != nil {
					_ = eng.Close()
				}
			}()

			acct := rng.NewUUID()
			env := rng.NewUUID()
			app := rng.NewUUID()
			fn1 := rng.NewUUID()
			fn2 := rng.NewUUID()

			type trackedRun struct {
				id       statev2.ID
				idemKey  string
				live     bool
				stepIDs  []string
				deferIDs []string
				waitIDs  []string
			}
			var runs []*trackedRun
			type activeClaim struct {
				o statev2.FinalizationClaim
				e statev2.FinalizationClaim
			}
			var claims []activeClaim

			assertRunParity := func(step int, label string, id statev2.ID, idemKey string, stepIDs []string) {
				t.Helper()
				oEx, oErr := oracle.Exists(ctx, id)
				eEx, eErr := svc.Exists(ctx, id)
				if !sameErr(oErr, eErr) || oEx != eEx {
					t.Fatalf("seed=%d op=%d [%s] Exists(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oEx, oErr, eEx, eErr)
				}

				oMD, oErr := oracle.LoadMetadata(ctx, id)
				eMD, eErr := svc.LoadMetadata(ctx, id)
				if !sameErr(oErr, eErr) || (oErr == nil && !reflect.DeepEqual(oMD, eMD)) {
					t.Fatalf("seed=%d op=%d [%s] LoadMetadata(%s):\noracle=(%+v,%v)\nengine=(%+v,%v)",
						seed, step, label, id.RunID, oMD, oErr, eMD, eErr)
				}

				oSt, oErr := oracle.LoadState(ctx, id)
				eSt, eErr := svc.LoadState(ctx, id)
				if !sameErr(oErr, eErr) || (oErr == nil && !reflect.DeepEqual(oSt, eSt)) {
					t.Fatalf("seed=%d op=%d [%s] LoadState(%s):\noracle=(%+v,%v)\nengine=(%+v,%v)",
						seed, step, label, id.RunID, oSt, oErr, eSt, eErr)
				}

				oEv, oErr := oracle.LoadEvents(ctx, id)
				eEv, eErr := svc.LoadEvents(ctx, id)
				if !sameErr(oErr, eErr) || (oErr == nil && !reflect.DeepEqual(oEv, eEv)) {
					t.Fatalf("seed=%d op=%d [%s] LoadEvents(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oEv, oErr, eEv, eErr)
				}

				oSteps, oErr := oracle.LoadSteps(ctx, id)
				eSteps, eErr := svc.LoadSteps(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oSteps, eSteps) {
					t.Fatalf("seed=%d op=%d [%s] LoadSteps(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oSteps, oErr, eSteps, eErr)
				}

				if len(stepIDs) > 0 {
					q := append([]string(nil), stepIDs...)
					q = append(q, "nonexistent")
					oSub, oErr := oracle.LoadStepsWithIDs(ctx, id, q)
					eSub, eErr := svc.LoadStepsWithIDs(ctx, id, q)
					if !sameErr(oErr, eErr) || !reflect.DeepEqual(oSub, eSub) {
						t.Fatalf("seed=%d op=%d [%s] LoadStepsWithIDs(%s): oracle=(%v,%v) engine=(%v,%v)",
							seed, step, label, id.RunID, oSub, oErr, eSub, eErr)
					}
				}

				oIn, oErr := oracle.LoadStepInputs(ctx, id)
				eIn, eErr := svc.LoadStepInputs(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oIn, eIn) {
					t.Fatalf("seed=%d op=%d [%s] LoadStepInputs(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oIn, oErr, eIn, eErr)
				}

				oStack, oErr := oracle.LoadStack(ctx, id)
				eStack, eErr := svc.LoadStack(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oStack, eStack) {
					t.Fatalf("seed=%d op=%d [%s] LoadStack(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oStack, oErr, eStack, eErr)
				}

				oPend, oErr := oracle.LoadPending(ctx, id)
				ePend, eErr := svc.LoadPending(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oPend, ePend) {
					t.Fatalf("seed=%d op=%d [%s] LoadPending(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oPend, oErr, ePend, eErr)
				}

				oDef, oErr := oracle.LoadDefers(ctx, id)
				eDef, eErr := svc.LoadDefers(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oDef, eDef) {
					t.Fatalf("seed=%d op=%d [%s] LoadDefers(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oDef, oErr, eDef, eErr)
				}

				oDM, oErr := oracle.LoadDefersMeta(ctx, id)
				eDM, eErr := svc.LoadDefersMeta(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oDM, eDM) {
					t.Fatalf("seed=%d op=%d [%s] LoadDefersMeta(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oDM, oErr, eDM, eErr)
				}

				oIW, oErr := oracle.LoadInboxWaits(ctx, id)
				eIW, eErr := svc.LoadInboxWaits(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(normalizeInboxWaitSet(oIW), normalizeInboxWaitSet(eIW)) {
					t.Fatalf("seed=%d op=%d [%s] LoadInboxWaits(%s): oracle=(%+v,%v) engine=(%+v,%v)",
						seed, step, label, id.RunID, oIW, oErr, eIW, eErr)
				}

				if idemKey != "" {
					oI, oErr := oracle.LookupIdempotency(ctx, id, idemKey)
					eI, eErr := svc.LookupIdempotency(ctx, id, idemKey)
					if !sameErr(oErr, eErr) || !reflect.DeepEqual(oI, eI) {
						t.Fatalf("seed=%d op=%d [%s] LookupIdempotency(%s,%q): oracle=(%+v,%v) engine=(%+v,%v)",
							seed, step, label, id.RunID, idemKey, oI, oErr, eI, eErr)
					}
				}
			}

			crashAndRecover := func(op int, mode sim.PowerLossMode) {
				// Simulate true abrupt power loss without calling Close() (so
				// unflushed buffers are dropped/reordered/torn, never flushed).
				hardCrash(t, eng, curPClk, walFS, coldFS, mode)
				svc, eng = openService()
				// Drop in-memory claim handles pointing at the crashed Engine;
				// underlying claims themselves survive WAL replay!
				claims = nil

				for _, r := range runs {
					assertRunParity(op, fmt.Sprintf("post-crash(mode=%d)", mode), r.id, r.idemKey, r.stepIDs)
				}
			}

			seq := 0
			const totalOps = 260
			for op := 0; op < totalOps; op++ {
				if op%7 == 0 {
					clock.Advance(time.Duration(1+rng.IntN(10)) * time.Second)
				}

				// Trigger periodic crashes across all 3 PowerLossModes.
				if op > 0 && op%43 == 0 {
					mode := crashModes[(op/43+int(seed))%len(crashModes)]
					crashAndRecover(op, mode)
					continue
				}

				// Periodic cold tiering / defrag / WAL reclaim housekeeping.
				if op > 0 && op%19 == 0 {
					switch (op / 19) % 4 {
					case 0:
						if _, err := eng.FlushAgedRuns(); err != nil {
							t.Fatalf("seed=%d op=%d FlushAgedRuns: %v", seed, op, err)
						}
					case 1:
						for _, r := range runs {
							if r.live && rng.Chance(0.5) {
								if err := eng.FlushRun(r.id.RunID); err != nil {
									t.Fatalf("seed=%d op=%d FlushRun: %v", seed, op, err)
								}
							}
						}
					case 2:
						if err := eng.SealActiveColdBlock(); err != nil {
							t.Fatalf("seed=%d op=%d SealActiveColdBlock: %v", seed, op, err)
						}
						if _, err := eng.DefragStep(); err != nil && !errors.Is(err, cold.ErrNoEligibleBlock) {
							t.Fatalf("seed=%d op=%d DefragStep: %v", seed, op, err)
						}
					case 3:
						if _, err := eng.ReclaimWAL(0); err != nil {
							t.Fatalf("seed=%d op=%d ReclaimWAL: %v", seed, op, err)
						}
					}
				}

				// Ensure we have live runs to operate on.
				liveCount := 0
				for _, r := range runs {
					if r.live {
						liveCount++
					}
				}
				roll := rng.IntN(100)
				if liveCount < 3 || (roll < 12 && len(runs) < 28) {
					// Create
					seq++
					fn := fn1
					if rng.Chance(0.3) {
						fn = fn2
					}
					id := makeTieredID(rng, clock, acct, env, app, fn)
					idemKey := fmt.Sprintf("k-%d-%d", seed, seq)
					if rng.Chance(0.25) {
						idemKey = ""
					}
					var initSteps []state.MemoizedStep
					var stepIDs []string
					if rng.Chance(0.4) {
						sid := fmt.Sprintf("init-%d", seq)
						initSteps = []state.MemoizedStep{{ID: sid, Data: json.RawMessage(fmt.Sprintf(`{"init":%d}`, seq))}}
						stepIDs = append(stepIDs, sid)
					}
					var stepInputs []state.MemoizedStep
					if rng.Chance(0.35) {
						stepInputs = []state.MemoizedStep{{ID: fmt.Sprintf("in-%d", seq), Data: json.RawMessage(`{"in":1}`)}}
					}
					cs := statev2.CreateState{
						Metadata: statev2.Metadata{
							ID: id,
							Config: *statev2.InitConfig(&statev2.Config{
								FunctionVersion: 1 + rng.IntN(4),
								RequestVersion:  rng.IntN(3),
								Idempotency:     idemKey,
								HasAI:           rng.Chance(0.3),
								ForceStepPlan:   rng.Chance(0.2),
								ScheduledAt:     clock.Now(),
							}),
						},
						Events:     []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"ev","seq":%d}`, seq))},
						Steps:      initSteps,
						StepInputs: stepInputs,
					}
					_, oErr := oracle.Create(ctx, cs)
					_, eErr := svc.Create(ctx, cs)
					if !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d Create: oracle=%v engine=%v", seed, op, oErr, eErr)
					}
					if oErr == nil {
						runs = append(runs, &trackedRun{id: id, idemKey: idemKey, live: true, stepIDs: stepIDs})
					}
					continue
				}

				r := runs[rng.IntN(len(runs))]
				switch {
				case roll < 28:
					// SaveStep (including occasional duplicate/idempotent & larger payload)
					seq++
					sid := fmt.Sprintf("st-%d", seq)
					payload := []byte(fmt.Sprintf(`{"op":%d,"seq":%d}`, op, seq))
					if rng.Chance(0.15) {
						payload = makeJSONString(8<<10, 's')
					}
					if len(r.stepIDs) > 0 && rng.Chance(0.25) {
						sid = r.stepIDs[rng.IntN(len(r.stepIDs))]
					}
					sctx := ctx
					if rng.Chance(0.3) {
						sctx = state.WithMetadataSizeDelta(ctx, 17)
					}
					oHP, oErr := oracle.SaveStep(sctx, r.id, sid, payload)
					eHP, eErr := svc.SaveStep(sctx, r.id, sid, payload)
					if !sameErr(oErr, eErr) || oHP != eHP {
						t.Fatalf("seed=%d op=%d SaveStep(%s): oracle=(%v,%v) engine=(%v,%v)",
							seed, op, sid, oHP, oErr, eHP, eErr)
					}
					if oErr == nil {
						r.stepIDs = append(r.stepIDs, sid)
					}

				case roll < 35:
					// SavePending
					pend := []string{fmt.Sprintf("p-%d-a", op), fmt.Sprintf("p-%d-b", op)}
					if rng.Chance(0.25) {
						pend = nil
					}
					if oErr, eErr := oracle.SavePending(ctx, r.id, pend), svc.SavePending(ctx, r.id, pend); !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d SavePending: oracle=%v engine=%v", seed, op, oErr, eErr)
					}

				case roll < 42:
					// UpdateMetadata
					mc := statev2.MutableConfig{
						RequestVersion: 1 + rng.IntN(5),
						ForceStepPlan:  rng.Chance(0.5),
						HasAI:          rng.Chance(0.5),
					}
					if rng.Chance(0.5) {
						mc.StartedAt = clock.Now()
					}
					if oErr, eErr := oracle.UpdateMetadata(ctx, r.id, mc), svc.UpdateMetadata(ctx, r.id, mc); !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d UpdateMetadata: oracle=%v engine=%v", seed, op, oErr, eErr)
					}

				case roll < 47:
					// IncrementMetadataSize
					delta := 1 + rng.IntN(256)
					if oErr, eErr := oracle.IncrementMetadataSize(ctx, r.id, delta), svc.IncrementMetadataSize(ctx, r.id, delta); !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d IncrementMetadataSize: oracle=%v engine=%v", seed, op, oErr, eErr)
					}

				case roll < 54:
					// ConsumePause
					seq++
					p := state.Pause{
						Identifier: state.PauseIdentifier{
							RunID:      r.id.RunID,
							FunctionID: r.id.FunctionID,
							AccountID:  r.id.Tenant.AccountID,
						},
						WorkspaceID: r.id.Tenant.EnvID,
						DataKey:     fmt.Sprintf("pause-%d", seq),
					}
					if len(r.stepIDs) > 0 && rng.Chance(0.2) {
						p.DataKey = r.stepIDs[rng.IntN(len(r.stepIDs))]
					}
					opts := state.ConsumePauseOpts{Data: map[string]any{"resumed": seq}}
					oRes, oErr := oracle.ConsumePause(ctx, p, opts)
					eRes, eErr := svc.ConsumePause(ctx, p, opts)
					if !sameErr(oErr, eErr) || oRes != eRes {
						t.Fatalf("seed=%d op=%d ConsumePause: oracle=(%+v,%v) engine=(%+v,%v)",
							seed, op, oRes, oErr, eRes, eErr)
					}
					if oErr == nil && oRes.DidConsume {
						r.stepIDs = append(r.stepIDs, p.DataKey)
					}

				case roll < 68:
					// Defers: SaveDefer / SetDeferStatus / SaveRejectedDefer
					switch rng.IntN(3) {
					case 0:
						hid := fmt.Sprintf("def-%d", rng.IntN(6))
						d := statev2.Defer{
							FnSlug:         "app-def",
							HashedID:       hid,
							ScheduleStatus: enums.DeferStatusAfterRun,
							Input:          json.RawMessage(fmt.Sprintf(`{"op":%d}`, op)),
							Meta:           json.RawMessage(`{"m":true}`),
						}
						oErr := oracle.SaveDefer(ctx, r.id, d)
						eErr := svc.SaveDefer(ctx, r.id, d)
						if !sameErr(oErr, eErr) {
							t.Fatalf("seed=%d op=%d SaveDefer: oracle=%v engine=%v", seed, op, oErr, eErr)
						}
						if oErr == nil {
							r.deferIDs = append(r.deferIDs, hid)
						}
					case 1:
						hid := fmt.Sprintf("def-%d", rng.IntN(6))
						if len(r.deferIDs) > 0 {
							hid = r.deferIDs[rng.IntN(len(r.deferIDs))]
						}
						st := enums.DeferStatusScheduled
						if rng.Chance(0.5) {
							st = enums.DeferStatusAborted
						}
						if oErr, eErr := oracle.SetDeferStatus(ctx, r.id, hid, st), svc.SetDeferStatus(ctx, r.id, hid, st); !sameErr(oErr, eErr) {
							t.Fatalf("seed=%d op=%d SetDeferStatus: oracle=%v engine=%v", seed, op, oErr, eErr)
						}
					default:
						hid := fmt.Sprintf("rej-%d", rng.IntN(4))
						if oErr, eErr := oracle.SaveRejectedDefer(ctx, r.id, "app-rej", hid), svc.SaveRejectedDefer(ctx, r.id, "app-rej", hid); !sameErr(oErr, eErr) {
							t.Fatalf("seed=%d op=%d SaveRejectedDefer: oracle=%v engine=%v", seed, op, oErr, eErr)
						}
					}

				case roll < 86:
					// Inbox ops: SaveInboxMessage, RecordInboxWait, TimeoutInboxWait, CloseInbox, DeleteInboxWait
					inbox := fmt.Sprintf("ibx-%d", rng.IntN(2))
					switch rng.IntN(5) {
					case 0:
						seq++
						sid := fmt.Sprintf("im-%d", seq)
						msg := statev2.InboxMessage{
							Inbox:  inbox,
							StepID: sid,
							Value:  []byte(fmt.Sprintf(`{"inngest/inbox":%q,"seq":%d}`, inbox, seq)),
						}
						oW, oErr := oracle.SaveInboxMessage(ctx, r.id, msg)
						eW, eErr := svc.SaveInboxMessage(ctx, r.id, msg)
						if !sameErr(oErr, eErr) || !reflect.DeepEqual(oW, eW) {
							t.Fatalf("seed=%d op=%d SaveInboxMessage: oracle=(%+v,%v) engine=(%+v,%v)",
								seed, op, oW, oErr, eW, eErr)
						}
						if oErr == nil {
							r.stepIDs = append(r.stepIDs, sid)
						}
					case 1:
						seq++
						wid := fmt.Sprintf("iw-%d", seq)
						w := statev2.InboxWait{ID: wid, Inbox: inbox}
						if rng.Chance(0.4) {
							m := 1 + rng.IntN(2)
							w.Batch = &statev2.InboxBatch{Max: &m, Drain: rng.Chance(0.3), Unread: rng.Chance(0.3)}
						}
						oW, oErr := oracle.RecordInboxWait(ctx, r.id, w)
						eW, eErr := svc.RecordInboxWait(ctx, r.id, w)
						if !sameErr(oErr, eErr) || !reflect.DeepEqual(oW, eW) {
							t.Fatalf("seed=%d op=%d RecordInboxWait: oracle=(%+v,%v) engine=(%+v,%v)",
								seed, op, oW, oErr, eW, eErr)
						}
						if oErr == nil {
							r.waitIDs = append(r.waitIDs, wid)
						}
					case 2:
						wid := fmt.Sprintf("iw-to-%d", op)
						if len(r.waitIDs) > 0 {
							wid = r.waitIDs[rng.IntN(len(r.waitIDs))]
						}
						data := []byte(`{"timeout":true}`)
						oW, oErr := oracle.TimeoutInboxWait(ctx, r.id, inbox, wid, data)
						eW, eErr := svc.TimeoutInboxWait(ctx, r.id, inbox, wid, data)
						if !sameErr(oErr, eErr) || !reflect.DeepEqual(oW, eW) {
							t.Fatalf("seed=%d op=%d TimeoutInboxWait: oracle=(%+v,%v) engine=(%+v,%v)",
								seed, op, oW, oErr, eW, eErr)
						}
					case 3:
						seq++
						csid := fmt.Sprintf("ic-%d", seq)
						oW, oHP, oErr := oracle.CloseInbox(ctx, r.id, statev2.InboxClose{Inbox: inbox, StepID: csid})
						eW, eHP, eErr := svc.CloseInbox(ctx, r.id, statev2.InboxClose{Inbox: inbox, StepID: csid})
						if !sameErr(oErr, eErr) || oHP != eHP || !reflect.DeepEqual(oW, eW) {
							t.Fatalf("seed=%d op=%d CloseInbox: oracle=(%+v,%v,%v) engine=(%+v,%v,%v)",
								seed, op, oW, oHP, oErr, eW, eHP, eErr)
						}
					default:
						wid := "iw-none"
						if len(r.waitIDs) > 0 {
							wid = r.waitIDs[rng.IntN(len(r.waitIDs))]
						}
						if oErr, eErr := oracle.DeleteInboxWait(ctx, r.id, inbox, wid), svc.DeleteInboxWait(ctx, r.id, inbox, wid); !sameErr(oErr, eErr) {
							t.Fatalf("seed=%d op=%d DeleteInboxWait: oracle=%v engine=%v", seed, op, oErr, eErr)
						}
					}

				case roll < 91:
					// ClaimFinalization / Release
					if len(claims) > 0 && rng.Chance(0.45) {
						idx := rng.IntN(len(claims))
						c := claims[idx]
						if oErr, eErr := c.o.Release(ctx), c.e.Release(ctx); !sameErr(oErr, eErr) {
							t.Fatalf("seed=%d op=%d ReleaseClaim: oracle=%v engine=%v", seed, op, oErr, eErr)
						}
						claims = append(claims[:idx], claims[idx+1:]...)
					} else {
						md := statev2.Metadata{ID: r.id, Config: statev2.Config{Idempotency: r.idemKey}}
						oC, _, oErr := statev2.TryClaimFinalization(ctx, oracle, md)
						eC, _, eErr := statev2.TryClaimFinalization(ctx, svc, md)
						if !sameErr(oErr, eErr) || oC.Claimed() != eC.Claimed() {
							t.Fatalf("seed=%d op=%d ClaimFinalization: oracle=(%v,%v) engine=(%v,%v)",
								seed, op, oC.Claimed(), oErr, eC.Claimed(), eErr)
						}
						if oErr == nil && oC.Claimed() {
							claims = append(claims, activeClaim{o: oC, e: eC})
						}
					}

				case roll < 95:
					// Migrate (either fresh RunID or overwriting existing run)
					if !r.live {
						continue
					}
					srcSt, err := oracle.LoadState(ctx, r.id)
					if err != nil {
						t.Fatalf("oracle.LoadState for Migrate: %v", err)
					}
					srcStack, _ := oracle.LoadStack(ctx, r.id)
					srcPend, _ := oracle.LoadPending(ctx, r.id)
					srcDefs, _ := oracle.LoadDefers(ctx, r.id)
					srcIW, _ := oracle.LoadInboxWaits(ctx, r.id)

					var dstID statev2.ID
					overwrite := rng.Chance(0.35)
					if overwrite {
						dstID = r.id
					} else {
						dstID = makeTieredID(rng, clock, acct, env, app, r.id.FunctionID)
					}
					dstMD := srcSt.Metadata
					dstMD.ID = dstID
					if !overwrite {
						dstMD.Config.Idempotency = ""
					}
					mig := statev2.MigrateState{
						Metadata:     dstMD,
						Events:       srcSt.Events,
						Steps:        srcSt.Steps,
						Stack:        srcStack,
						PendingSteps: srcPend,
						Defers:       srcDefs,
						InboxWaits:   srcIW,
					}
					if oErr, eErr := oracle.Migrate(ctx, mig), svc.Migrate(ctx, mig); !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d Migrate(overwrite=%v): oracle=%v engine=%v",
							seed, op, overwrite, oErr, eErr)
					}
					if !overwrite {
						runs = append(runs, &trackedRun{id: dstID, live: true, stepIDs: append([]string(nil), r.stepIDs...)})
					}

				default:
					// Delete
					var opts []statev2.DeleteOption
					if rng.Chance(0.2) {
						opts = append(opts, statev2.WithIsMigration())
					}
					if oErr, eErr := oracle.Delete(ctx, r.id, opts...), svc.Delete(ctx, r.id, opts...); !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d Delete: oracle=%v engine=%v", seed, op, oErr, eErr)
					}
					r.live = false
				}

				if op%20 == 0 {
					assertRunParity(op, "periodic", r.id, r.idemKey, r.stepIDs)
				}
			}

			// Final crash + recovery + full parity check across every run.
			crashAndRecover(totalOps, sim.PowerLossTornPage)

			// Quiesce: delete all runs and assert 0 leaks across hot/cold/jumbo/WAL.
			for _, r := range runs {
				if err := svc.Delete(ctx, r.id); err != nil {
					t.Fatalf("seed=%d cleanup Delete: %v", seed, err)
				}
			}
			quiesceAndVerifyConservation(t, svc)
		})
	}
}
