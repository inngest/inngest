package statestore_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/redis_state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore/statestoretest"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/redis/rueidis"
)

func newTestRedisBackend(t *testing.T, clock *sim.SimClock, pd state.PauseDeleter) statev2.RunService {
	t.Helper()
	ctx := context.Background()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	if clock != nil {
		clock.OnAdvance(func(d time.Duration) {
			mr.FastForward(d)
		})
	}

	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	if err != nil {
		t.Fatalf("rueidis.NewClient: %v", err)
	}
	t.Cleanup(rc.Close)

	unsharded := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
	sharded := redis_state.NewShardedClient(redis_state.ShardedClientOpts{
		UnshardedClient:        unsharded,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        redis_state.StateDefaultKey,
		QueueDefaultKey:        redis_state.QueueDefaultKey,
		FnRunIsSharded:         redis_state.AlwaysShardOnRun,
	})
	opts := []redis_state.Opt{redis_state.WithShardedClient(sharded)}
	if pd != nil {
		opts = append(opts, redis_state.WithPauseDeleter(pd))
	}
	mgr, err := redis_state.New(ctx, opts...)
	if err != nil {
		t.Fatalf("redis_state.New: %v", err)
	}
	return redis_state.MustRunServiceV2(mgr, redis_state.WithDisabledRetries())
}

func newTestEngineBackend(t *testing.T, clock *sim.SimClock, pd state.PauseDeleter) *statestore.Service {
	t.Helper()
	emb, err := cluster.NewEmbedded(context.Background(), cluster.EmbeddedConfig{
		KeyTTL: 24 * time.Hour,
		Clock:  clock,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(32 << 20),
			engine.WithMaxRuns(4096),
			engine.WithPoisonOnFree(true),
		},
	})
	if err != nil {
		t.Fatalf("cluster.NewEmbedded: %v", err)
	}
	t.Cleanup(func() {
		if err := emb.Close(); err != nil {
			t.Errorf("embedded.Close: %v", err)
		}
	})
	var svcOpts []statestore.Option
	if pd != nil {
		svcOpts = append(svcOpts, statestore.WithPauseDeleter(pd))
	}
	return statestore.New(emb.Client(), svcOpts...)
}

func newTestStandaloneEngineBackend(t *testing.T, clock *sim.SimClock, pd state.PauseDeleter) *statestore.Service {
	t.Helper()
	engOpts := []engine.Option{
		engine.WithArenaBytes(32 << 20),
		engine.WithMaxRuns(4096),
		engine.WithPoisonOnFree(true),
		engine.WithKeyTTL(24 * time.Hour),
	}
	if clock != nil {
		engOpts = append(engOpts, engine.WithClock(clock))
	}
	eng, err := engine.New(engOpts...)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine.Close: %v", err)
		}
	})
	var svcOpts []statestore.Option
	if pd != nil {
		svcOpts = append(svcOpts, statestore.WithPauseDeleter(pd))
	}
	return statestore.NewEngineService(eng, svcOpts...)
}

func makeCanaryRunID(rng *sim.Rand, clock *sim.SimClock) statev2.ID {
	return statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant: statev2.Tenant{
			AppID:     rng.NewUUID(),
			EnvID:     rng.NewUUID(),
			AccountID: rng.NewUUID(),
		},
	}
}

func makeCanaryCreateState(id statev2.ID, clock *sim.SimClock, idem string) statev2.CreateState {
	return statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id,
			Config: *statev2.InitConfig(&statev2.Config{
				FunctionVersion: 1,
				RequestVersion:  consts.RequestVersionUnknown,
				ScheduledAt:     clock.Now(),
				Idempotency:     idem,
			}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"canary/test","data":{"n":1}}`)},
		Steps: []state.MemoizedStep{
			{ID: "pre-step", Data: map[string]any{"data": "seed"}},
		},
		StepInputs: []state.MemoizedStep{
			{ID: "pre-input", Data: map[string]any{"x": 7}},
		},
	}
}

type routeEvent struct {
	op       string
	backend  string
	fallback bool
	err      error
}

type routeRecorder struct {
	mu     sync.Mutex
	events []routeEvent
}

func (r *routeRecorder) onRoute(op, backend string, fallback bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, routeEvent{op: op, backend: backend, fallback: fallback, err: err})
}

func (r *routeRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = nil
}

func (r *routeRecorder) snapshot() []routeEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]routeEvent, len(r.events))
	copy(out, r.events)
	return out
}

func TestCanaryConfigValidation(t *testing.T) {
	clock := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	eng := newTestEngineBackend(t, clock, nil)

	if _, err := statestore.NewCanaryRouter(statestore.CanaryConfig{Canary: eng}); err == nil {
		t.Fatalf("expected error when Legacy is nil")
	}
	if _, err := statestore.NewCanaryRouter(statestore.CanaryConfig{Legacy: eng}); err == nil {
		t.Fatalf("expected error when Canary is nil")
	}
}

func TestCanaryPercentRoutingAndDeterminism(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(20260901)

	legacy := newTestRedisBackend(t, clock, nil)
	canary := newTestEngineBackend(t, clock, nil)

	t.Run("ZeroPercentRoutesAllToLegacy", func(t *testing.T) {
		router, err := statestore.NewCanaryRouter(statestore.CanaryConfig{
			Legacy:        legacy,
			Canary:        canary,
			StaticPercent: 0,
		})
		if err != nil {
			t.Fatalf("NewCanaryRouter: %v", err)
		}
		for i := 0; i < 20; i++ {
			id := makeCanaryRunID(rng, clock)
			if _, err := router.Create(ctx, makeCanaryCreateState(id, clock, "")); err != nil {
				t.Fatalf("Create %d: %v", i, err)
			}
			inLegacy, err := legacy.Exists(ctx, id)
			if err != nil || !inLegacy {
				t.Fatalf("run %d not in legacy: (%v, %v)", i, inLegacy, err)
			}
			inCanary, err := canary.Exists(ctx, id)
			if err != nil || inCanary {
				t.Fatalf("run %d unexpectedly in canary: (%v, %v)", i, inCanary, err)
			}
		}
	})

	t.Run("HundredPercentRoutesAllToCanary", func(t *testing.T) {
		router, err := statestore.NewCanaryRouter(statestore.CanaryConfig{
			Legacy:        legacy,
			Canary:        canary,
			StaticPercent: 100,
		})
		if err != nil {
			t.Fatalf("NewCanaryRouter: %v", err)
		}
		for i := 0; i < 20; i++ {
			id := makeCanaryRunID(rng, clock)
			if _, err := router.Create(ctx, makeCanaryCreateState(id, clock, "")); err != nil {
				t.Fatalf("Create %d: %v", i, err)
			}
			inCanary, err := canary.Exists(ctx, id)
			if err != nil || !inCanary {
				t.Fatalf("run %d not in canary: (%v, %v)", i, inCanary, err)
			}
			inLegacy, err := legacy.Exists(ctx, id)
			if err != nil || inLegacy {
				t.Fatalf("run %d unexpectedly in legacy: (%v, %v)", i, inLegacy, err)
			}
		}
	})

	t.Run("DeterministicAndMonotonicRamp", func(t *testing.T) {
		var pct atomic.Int32
		router, err := statestore.NewCanaryRouter(statestore.CanaryConfig{
			Legacy: legacy,
			Canary: canary,
			Percent: func(context.Context, statev2.ID) int {
				return int(pct.Load())
			},
		})
		if err != nil {
			t.Fatalf("NewCanaryRouter: %v", err)
		}

		const total = 500
		ids := make([]statev2.ID, total)
		for i := range ids {
			ids[i] = makeCanaryRunID(rng, clock)
		}

		// Monotonicity: any run routed to canary at 25% must remain routed to
		// canary at 50% and 75%.
		pct.Store(25)
		at25 := make([]bool, total)
		count25 := 0
		for i, id := range ids {
			b1 := router.PreferredBackend(ctx, id)
			b2 := router.PreferredBackend(ctx, id)
			if b1 != b2 {
				t.Fatalf("non-deterministic routing for run %d: %s vs %s", i, b1, b2)
			}
			if b1 == statestore.BackendCanary {
				at25[i] = true
				count25++
			}
		}

		pct.Store(50)
		count50 := 0
		for i, id := range ids {
			isCanary := router.PreferredBackend(ctx, id) == statestore.BackendCanary
			if at25[i] && !isCanary {
				t.Fatalf("run %d moved from canary to legacy when percent increased 25->50", i)
			}
			if isCanary {
				count50++
			}
		}

		if count25 < 75 || count25 > 175 {
			t.Fatalf("unexpected 25%% split: %d/%d", count25, total)
		}
		if count50 < 190 || count50 > 310 {
			t.Fatalf("unexpected 50%% split: %d/%d", count50, total)
		}
	})
}

func TestCanaryAccountPrecedence(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(20260902)

	legacy := newTestRedisBackend(t, clock, nil)
	canary := newTestEngineBackend(t, clock, nil)

	denyAcct := rng.NewUUID()
	allowAcct := rng.NewUUID()
	bothAcct := rng.NewUUID()
	otherAcct := rng.NewUUID()

	allowMap := map[uuid.UUID]struct{}{
		allowAcct: {},
		bothAcct:  {},
	}
	denyMap := map[uuid.UUID]struct{}{
		denyAcct: {},
		bothAcct: {},
	}

	overrideVal := false
	router, err := statestore.NewCanaryRouter(statestore.CanaryConfig{
		Legacy:        legacy,
		Canary:        canary,
		StaticPercent: 100,
		AllowAccounts: allowMap,
		DenyAccounts:  denyMap,
		ShouldRouteCanary: func(_ context.Context, _ statev2.ID) bool {
			return overrideVal
		},
	})
	if err != nil {
		t.Fatalf("NewCanaryRouter: %v", err)
	}

	// Mutating caller maps after construction must not affect router.
	delete(denyMap, denyAcct)
	delete(allowMap, allowAcct)

	idFor := func(acct uuid.UUID) statev2.ID {
		id := makeCanaryRunID(rng, clock)
		id.Tenant.AccountID = acct
		return id
	}

	// DenyAccounts wins over StaticPercent=100.
	if got := router.PreferredBackend(ctx, idFor(denyAcct)); got != statestore.BackendLegacy {
		t.Fatalf("denyAcct routed to %s, want %s", got, statestore.BackendLegacy)
	}
	// DenyAccounts wins over AllowAccounts when account is in both.
	if got := router.PreferredBackend(ctx, idFor(bothAcct)); got != statestore.BackendLegacy {
		t.Fatalf("bothAcct routed to %s, want %s", got, statestore.BackendLegacy)
	}
	// AllowAccounts wins over ShouldRouteCanary=false.
	if got := router.PreferredBackend(ctx, idFor(allowAcct)); got != statestore.BackendCanary {
		t.Fatalf("allowAcct routed to %s, want %s", got, statestore.BackendCanary)
	}
	// ShouldRouteCanary overrides StaticPercent=100 for unlisted accounts.
	if got := router.PreferredBackend(ctx, idFor(otherAcct)); got != statestore.BackendLegacy {
		t.Fatalf("otherAcct with ShouldRouteCanary=false routed to %s, want %s", got, statestore.BackendLegacy)
	}
	overrideVal = true
	if got := router.PreferredBackend(ctx, idFor(otherAcct)); got != statestore.BackendCanary {
		t.Fatalf("otherAcct with ShouldRouteCanary=true routed to %s, want %s", got, statestore.BackendCanary)
	}
}

func TestCanaryRampUpAndRollbackInFlightRuns(t *testing.T) {
	runTransitionScenario := func(
		t *testing.T,
		initialPct int32,
		flippedPct int32,
		originBackendName string,
	) {
		t.Helper()
		ctx := context.Background()
		clock := sim.NewSimClock(time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC))
		rng := sim.NewRand(uint64(initialPct)*1000 + uint64(flippedPct) + 7)

		legacyPD := &recordingPauseDeleter{}
		canaryPD := &recordingPauseDeleter{}
		legacy := newTestRedisBackend(t, clock, legacyPD)
		canary := newTestEngineBackend(t, clock, canaryPD)

		var pct atomic.Int32
		pct.Store(initialPct)
		rec := &routeRecorder{}

		router, err := statestore.NewCanaryRouter(statestore.CanaryConfig{
			Legacy: legacy,
			Canary: canary,
			Percent: func(context.Context, statev2.ID) int {
				return int(pct.Load())
			},
			OnRoute: rec.onRoute,
		})
		if err != nil {
			t.Fatalf("NewCanaryRouter: %v", err)
		}

		originStore := legacy
		var otherStore statev2.RunService = canary
		originPD := legacyPD
		otherPD := canaryPD
		if originBackendName == statestore.BackendCanary {
			originStore = canary
			otherStore = legacy
			originPD = canaryPD
			otherPD = legacyPD
		}

		// 1. Create run at initialPct so it lands on originStore.
		id := makeCanaryRunID(rng, clock)
		idemKey := "inflight-idem-key"
		cs := makeCanaryCreateState(id, clock, idemKey)
		if _, err := router.Create(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if ok, err := originStore.Exists(ctx, id); err != nil || !ok {
			t.Fatalf("originStore.Exists = (%v, %v), want (true, nil)", ok, err)
		}
		if ok, err := otherStore.Exists(ctx, id); err != nil || ok {
			t.Fatalf("otherStore.Exists = (%v, %v), want (false, nil)", ok, err)
		}

		// 2. Flip percentage to opposite store and clear recorder so every
		// subsequent operation must fall back to originBackendName.
		pct.Store(flippedPct)
		rec.reset()

		// Exists
		if ok, err := router.Exists(ctx, id); err != nil || !ok {
			t.Fatalf("Exists after flip = (%v, %v), want (true, nil)", ok, err)
		}

		// LookupIdempotency
		ent, err := router.LookupIdempotency(ctx, id, idemKey)
		if err != nil || ent == nil || ent.RunID != id.RunID || ent.IsTombstone {
			t.Fatalf("LookupIdempotency = (%+v, %v), want live entry for %v", ent, err, id.RunID)
		}

		// LoadMetadata + LoadEvents + LoadState
		md, err := router.LoadMetadata(ctx, id)
		if err != nil || md.ID != id {
			t.Fatalf("LoadMetadata = (%+v, %v)", md.ID, err)
		}
		evts, err := router.LoadEvents(ctx, id)
		if err != nil || len(evts) != 1 {
			t.Fatalf("LoadEvents = (%d, %v), want 1 event", len(evts), err)
		}
		fullState, err := router.LoadState(ctx, id)
		if err != nil || fullState.Metadata.ID != id || len(fullState.Events) != 1 {
			t.Fatalf("LoadState = (%+v, %v)", fullState.Metadata.ID, err)
		}

		// LoadSteps, LoadStepInputs, LoadStepsWithIDs, LoadStack
		steps, err := router.LoadSteps(ctx, id)
		if err != nil || len(steps) != 2 {
			t.Fatalf("LoadSteps = (%v, %v), want 2 entries", steps, err)
		}
		inputs, err := router.LoadStepInputs(ctx, id)
		if err != nil || len(inputs) != 1 {
			t.Fatalf("LoadStepInputs = (%v, %v), want 1 entry", inputs, err)
		}
		byID, err := router.LoadStepsWithIDs(ctx, id, []string{"pre-step"})
		if err != nil || len(byID) != 1 {
			t.Fatalf("LoadStepsWithIDs = (%v, %v), want 1 entry", byID, err)
		}
		stack, err := router.LoadStack(ctx, id)
		if err != nil || len(stack) != 1 || stack[0] != "pre-step" {
			t.Fatalf("LoadStack = (%v, %v), want [pre-step]", stack, err)
		}

		// SavePending + LoadPending
		if err := router.SavePending(ctx, id, []string{"step-a", "step-b"}); err != nil {
			t.Fatalf("SavePending: %v", err)
		}
		pending, err := router.LoadPending(ctx, id)
		if err != nil || len(pending) != 2 {
			t.Fatalf("LoadPending = (%v, %v), want 2 items", pending, err)
		}

		// SaveStep (with metadata size delta) + idempotent re-save + duplicate
		hasPending, err := router.SaveStep(state.WithMetadataSizeDelta(ctx, 100), id, "step-a", []byte(`{"data":"a"}`))
		if err != nil || !hasPending {
			t.Fatalf("SaveStep(step-a) = (%v, %v), want (true, nil)", hasPending, err)
		}
		if _, err := router.SaveStep(ctx, id, "step-a", []byte(`{"data":"a"}`)); !errors.Is(err, statev2.ErrIdempotentResponse) {
			t.Fatalf("SaveStep idempotent err = %v, want ErrIdempotentResponse", err)
		}
		if _, err := router.SaveStep(ctx, id, "step-a", []byte(`{"data":"different"}`)); !errors.Is(err, statev2.ErrDuplicateResponse) {
			t.Fatalf("SaveStep duplicate err = %v, want ErrDuplicateResponse", err)
		}

		// UpdateMetadata + IncrementMetadataSize
		startedAt := clock.Now().Truncate(time.Millisecond)
		if err := router.UpdateMetadata(ctx, id, statev2.MutableConfig{
			StartedAt:      startedAt,
			RequestVersion: 2,
			ForceStepPlan:  true,
			HasAI:          true,
		}); err != nil {
			t.Fatalf("UpdateMetadata: %v", err)
		}
		if err := router.IncrementMetadataSize(ctx, id, 64); err != nil {
			t.Fatalf("IncrementMetadataSize: %v", err)
		}
		mdAfter, err := router.LoadMetadata(ctx, id)
		if err != nil {
			t.Fatalf("LoadMetadata after update: %v", err)
		}
		if !mdAfter.Config.HasAI || !mdAfter.Config.ForceStepPlan || mdAfter.Config.RequestVersion != 2 {
			t.Fatalf("UpdateMetadata not applied: %+v", mdAfter.Config)
		}
		if mdAfter.Metrics.MetadataSize < 164 {
			t.Fatalf("MetadataSize = %d, want >= 164", mdAfter.Metrics.MetadataSize)
		}

		// ConsumePause
		pause := state.Pause{
			ID:      rng.NewUUID(),
			DataKey: "pause-step",
			Identifier: state.PauseIdentifier{
				RunID:      id.RunID,
				FunctionID: id.FunctionID,
				AccountID:  id.Tenant.AccountID,
			},
		}
		cpr, err := router.ConsumePause(ctx, pause, state.ConsumePauseOpts{Data: map[string]any{"ok": true}})
		if err != nil || !cpr.DidConsume {
			t.Fatalf("ConsumePause = (%+v, %v), want DidConsume=true", cpr, err)
		}

		// Defers: SaveDefer, LoadDefers, LoadDefersMeta, SetDeferStatus, SaveRejectedDefer
		if err := router.SaveDefer(ctx, id, statev2.Defer{
			FnSlug:         "app-fn",
			HashedID:       "def-1",
			ScheduleStatus: enums.DeferStatusAfterRun,
			Input:          json.RawMessage(`{"k":"v"}`),
		}); err != nil {
			t.Fatalf("SaveDefer: %v", err)
		}
		defers, err := router.LoadDefers(ctx, id)
		if err != nil || len(defers) != 1 || defers["def-1"].FnSlug != "app-fn" {
			t.Fatalf("LoadDefers = (%+v, %v)", defers, err)
		}
		defersMeta, err := router.LoadDefersMeta(ctx, id)
		if err != nil || len(defersMeta) != 1 || defersMeta["def-1"].ScheduleStatus != enums.DeferStatusAfterRun {
			t.Fatalf("LoadDefersMeta = (%+v, %v)", defersMeta, err)
		}
		if err := router.SetDeferStatus(ctx, id, "def-1", enums.DeferStatusScheduled); err != nil {
			t.Fatalf("SetDeferStatus: %v", err)
		}
		if err := router.SaveRejectedDefer(ctx, id, "app-fn", "def-rej"); err != nil {
			t.Fatalf("SaveRejectedDefer: %v", err)
		}

		// Inbox: RecordInboxWait, LoadInboxWaits, SaveInboxMessage, DeleteInboxWait, TimeoutInboxWait, CloseInbox
		wait1 := statev2.InboxWait{ID: "w1", Inbox: "ibx-1"}
		if wake, err := router.RecordInboxWait(ctx, id, wait1); err != nil || wake != nil {
			t.Fatalf("RecordInboxWait w1 = (%+v, %v), want (nil, nil)", wake, err)
		}
		waits, err := router.LoadInboxWaits(ctx, id)
		if err != nil || len(waits.Waits) != 1 || waits.Waits[0].ID != "w1" {
			t.Fatalf("LoadInboxWaits = (%+v, %v)", waits, err)
		}
		wake, err := router.SaveInboxMessage(ctx, id, statev2.InboxMessage{
			Inbox:  "ibx-1",
			StepID: "m1",
			Value:  []byte(`{"inngest/inbox":"ibx-1","data":"hello"}`),
		})
		if err != nil || wake == nil || wake.Wait.ID != "w1" {
			t.Fatalf("SaveInboxMessage = (%+v, %v), want wake for w1", wake, err)
		}
		if err := router.DeleteInboxWait(ctx, id, "ibx-1", "w1"); err != nil {
			t.Fatalf("DeleteInboxWait: %v", err)
		}
		if wake, err := router.RecordInboxWait(ctx, id, statev2.InboxWait{ID: "w2", Inbox: "ibx-1", Seen: "m1"}); err != nil || wake != nil {
			t.Fatalf("RecordInboxWait w2 = (%+v, %v), want (nil, nil)", wake, err)
		}
		tw, err := router.TimeoutInboxWait(ctx, id, "ibx-1", "w2", []byte(`null`))
		if err != nil || tw == nil || !tw.TimedOut {
			t.Fatalf("TimeoutInboxWait = (%+v, %v), want TimedOut=true", tw, err)
		}
		if err := router.DeleteInboxWait(ctx, id, "ibx-1", "w2"); err != nil {
			t.Fatalf("DeleteInboxWait w2: %v", err)
		}
		if wake, err := router.RecordInboxWait(ctx, id, statev2.InboxWait{ID: "w3", Inbox: "ibx-1", Seen: "m1"}); err != nil || wake != nil {
			t.Fatalf("RecordInboxWait w3 = (%+v, %v), want (nil, nil)", wake, err)
		}
		cw, _, err := router.CloseInbox(ctx, id, statev2.InboxClose{StepID: "c1", Inbox: "ibx-1"})
		if err != nil || cw == nil || !cw.Closed {
			t.Fatalf("CloseInbox = (%+v, %v), want Closed=true", cw, err)
		}

		// ClaimFinalization routes to originStore: Legacy (Redis) enforces mutual
		// exclusion, while Canary (statestore.Service) is an at-least-once no-op.
		c1, supported, err := statev2.TryClaimFinalization(ctx, router, mdAfter)
		if err != nil || !supported || !c1.Claimed() {
			t.Fatalf("ClaimFinalization 1 = (%v, %v, %v), want (true, true, nil)", c1.Claimed(), supported, err)
		}
		c2, _, err := statev2.TryClaimFinalization(ctx, router, mdAfter)
		wantDupClaimed := originBackendName == statestore.BackendCanary
		if err != nil || c2.Claimed() != wantDupClaimed {
			t.Fatalf("ClaimFinalization 2 = (%v, %v), want (%v, nil)", c2.Claimed(), err, wantDupClaimed)
		}
		if err := c1.Release(ctx); err != nil {
			t.Fatalf("c1.Release: %v", err)
		}
		c3, _, err := statev2.TryClaimFinalization(ctx, router, mdAfter)
		if err != nil || !c3.Claimed() {
			t.Fatalf("ClaimFinalization 3 after release = (%v, %v), want (true, nil)", c3.Claimed(), err)
		}

		// Verify otherStore was NEVER polluted with ghost keys.
		if ok, err := otherStore.Exists(ctx, id); err != nil || ok {
			t.Fatalf("otherStore polluted with ghost run: (%v, %v)", ok, err)
		}

		// Delete must clean up originStore and invoke originPD exactly once.
		if err := router.Delete(ctx, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if ok, err := originStore.Exists(ctx, id); err != nil || ok {
			t.Fatalf("originStore still has run after Delete: (%v, %v)", ok, err)
		}
		if ok, err := router.Exists(ctx, id); err != nil || ok {
			t.Fatalf("router.Exists after Delete = (%v, %v), want (false, nil)", ok, err)
		}
		originPD.mu.Lock()
		originPDCount := len(originPD.calls)
		originPD.mu.Unlock()
		otherPD.mu.Lock()
		otherPDCount := len(otherPD.calls)
		otherPD.mu.Unlock()
		if originPDCount != 1 || otherPDCount != 0 {
			t.Fatalf("pauseDeleter counts: origin=%d other=%d, want (1, 0)", originPDCount, otherPDCount)
		}

		// Post-delete tombstone is still discoverable via LookupIdempotency fallback.
		// On Canary (embedded Run+Idem), wait briefly for async tombstone propagation.
		if originBackendName == statestore.BackendCanary {
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if ent, _ := canary.LookupIdempotency(ctx, id, idemKey); ent != nil && ent.IsTombstone {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		tomb, err := router.LookupIdempotency(ctx, id, idemKey)
		if err != nil || tomb == nil || tomb.RunID != id.RunID || !tomb.IsTombstone {
			t.Fatalf("LookupIdempotency after Delete = (%+v, %v), want tombstone for %v", tomb, err, id.RunID)
		}

		// Confirm observability callback recorded fallback to originBackendName.
		events := rec.snapshot()
		if len(events) == 0 {
			t.Fatalf("expected OnRoute events to be recorded")
		}
		for _, ev := range events {
			if ev.op == "Exists" && !ev.fallback && ev.backend != originBackendName {
				// Expected on the post-Delete Exists(false) check.
				continue
			}
			if ev.backend != originBackendName || !ev.fallback {
				t.Fatalf("unexpected route event during fallback scenario: %+v (want backend=%s fallback=true)", ev, originBackendName)
			}
		}
	}

	t.Run("RampUp_0_To_100_CompletesInFlightLegacyRun", func(t *testing.T) {
		runTransitionScenario(t, 0, 100, statestore.BackendLegacy)
	})

	t.Run("Rollback_100_To_0_CompletesInFlightCanaryRun", func(t *testing.T) {
		runTransitionScenario(t, 100, 0, statestore.BackendCanary)
	})
}

func TestCanaryCheckBothOnIdempotency(t *testing.T) {
	testDirection := func(t *testing.T, firstPct, secondPct int32) {
		t.Helper()
		ctx := context.Background()
		clock := sim.NewSimClock(time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(uint64(firstPct)*100 + uint64(secondPct) + 99)

		legacy := newTestRedisBackend(t, clock, nil)
		canary := newTestEngineBackend(t, clock, nil)

		var pct atomic.Int32
		pct.Store(firstPct)

		router, err := statestore.NewCanaryRouter(statestore.CanaryConfig{
			Legacy:                 legacy,
			Canary:                 canary,
			CheckBothOnIdempotency: true,
			Percent: func(context.Context, statev2.ID) int {
				return int(pct.Load())
			},
		})
		if err != nil {
			t.Fatalf("NewCanaryRouter: %v", err)
		}

		id1 := makeCanaryRunID(rng, clock)
		cs1 := makeCanaryCreateState(id1, clock, "cross-store-idem")
		if _, err := router.Create(ctx, cs1); err != nil {
			t.Fatalf("Create id1: %v", err)
		}

		// Flip routing to the other backend.
		pct.Store(secondPct)

		// Creating a second run with the same AccountID + Idempotency key must
		// detect the live run on the other store and return ErrIdentifierExists
		// with id1.RunID without creating a duplicate.
		id2 := id1
		id2.RunID = rng.NewULID(uint64(clock.NowMS()) + 1)
		cs2 := makeCanaryCreateState(id2, clock, "cross-store-idem")
		dupSt, err := router.Create(ctx, cs2)
		if !errors.Is(err, state.ErrIdentifierExists) || dupSt.Metadata.ID.RunID != id1.RunID {
			t.Fatalf("Create dup across flip = (RunID=%v, err=%v), want (RunID=%v, ErrIdentifierExists)",
				dupSt.Metadata.ID.RunID, err, id1.RunID)
		}
		if ok, err := router.Exists(ctx, id2); err != nil || ok {
			t.Fatalf("duplicate run id2 should not have been created: (%v, %v)", ok, err)
		}

		// Delete id1 (via fallback), then retry Create(id2): must see tombstone
		// on the other store and return ErrIdentifierTombstone with id1.RunID.
		if err := router.Delete(ctx, id1); err != nil {
			t.Fatalf("Delete id1: %v", err)
		}
		if firstPct == 100 {
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if ent, _ := canary.LookupIdempotency(ctx, id1, "cross-store-idem"); ent != nil && ent.IsTombstone {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		tombSt, err := router.Create(ctx, cs2)
		if !errors.Is(err, state.ErrIdentifierTombstone) || tombSt.Metadata.ID.RunID != id1.RunID {
			t.Fatalf("Create after Delete across flip = (RunID=%v, err=%v), want (RunID=%v, ErrIdentifierTombstone)",
				tombSt.Metadata.ID.RunID, err, id1.RunID)
		}
		// Config must be initialized so callers invoking EventID() never panic.
		_ = tombSt.Metadata.Config.EventID()

		// Advance past 24h idempotency TTL: Create(id2) now succeeds on the new store.
		clock.Advance(consts.FunctionIdempotencyPeriod + time.Second)
		created, err := router.Create(ctx, cs2)
		if err != nil || created.Metadata.ID.RunID != id2.RunID {
			t.Fatalf("Create after TTL expiry = (RunID=%v, err=%v), want (RunID=%v, nil)",
				created.Metadata.ID.RunID, err, id2.RunID)
		}
	}

	t.Run("LegacyToCanary", func(t *testing.T) {
		testDirection(t, 0, 100)
	})
	t.Run("CanaryToLegacy", func(t *testing.T) {
		testDirection(t, 100, 0)
	})
}

func TestCanaryConcurrentRolloutFlips(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC))

	legacy := newTestRedisBackend(t, clock, nil)
	canary := newTestEngineBackend(t, clock, nil)

	var pct atomic.Int32
	router, err := statestore.NewCanaryRouter(statestore.CanaryConfig{
		Legacy:                 legacy,
		Canary:                 canary,
		CheckBothOnIdempotency: true,
		Percent: func(context.Context, statev2.ID) int {
			return int(pct.Load())
		},
	})
	if err != nil {
		t.Fatalf("NewCanaryRouter: %v", err)
	}

	// Background goroutine rapidly oscillates rollout percentage 0 -> 50 -> 100 -> 0.
	stopFlip := make(chan struct{})
	var flipWG sync.WaitGroup
	flipWG.Add(1)
	go func() {
		defer flipWG.Done()
		seq := []int32{0, 25, 50, 75, 100, 50, 0}
		for i := 0; ; i++ {
			select {
			case <-stopFlip:
				return
			default:
				pct.Store(seq[i%len(seq)])
				time.Sleep(time.Millisecond)
			}
		}
	}()

	const workers = 8
	const runsPerWorker = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers*runsPerWorker)

	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := sim.NewRand(uint64(w + 1))
			for j := 0; j < runsPerWorker; j++ {
				id := statev2.ID{
					RunID:      rng.NewULID(uint64(clock.NowMS())),
					FunctionID: rng.NewUUID(),
					Tenant: statev2.Tenant{
						AppID:     rng.NewUUID(),
						EnvID:     rng.NewUUID(),
						AccountID: rng.NewUUID(),
					},
				}
				cs := makeCanaryCreateState(id, clock, "")
				if _, err := router.Create(ctx, cs); err != nil {
					errCh <- err
					return
				}
				if _, err := router.SaveStep(ctx, id, "s1", []byte(`{"data":1}`)); err != nil {
					errCh <- err
					return
				}
				if err := router.IncrementMetadataSize(ctx, id, 16); err != nil {
					errCh <- err
					return
				}
				st, err := router.LoadState(ctx, id)
				if err != nil {
					errCh <- err
					return
				}
				if _, ok := st.Steps["s1"]; !ok {
					errCh <- errors.New("missing step s1 after SaveStep")
					return
				}
				claim, _, err := statev2.TryClaimFinalization(ctx, router, st.Metadata)
				if err != nil {
					errCh <- err
					return
				}
				if !claim.Claimed() {
					errCh <- errors.New("expected finalization claim to succeed")
					return
				}
				if err := router.Delete(ctx, id); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	wg.Wait()
	close(stopFlip)
	flipWG.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent rollout error: %v", err)
	}
}

func TestCanaryConformanceRedisAndEngineAt50Percent(t *testing.T) {
	factory := func(t *testing.T, clock *sim.SimClock, _ *sim.Rand, pd statestoretest.PauseDeleteRecorder) statev2.RunService {
		t.Helper()
		legacy := newTestRedisBackend(t, clock, pd)
		canary := newTestStandaloneEngineBackend(t, clock, pd)
		router, err := statestore.NewCanaryRouter(statestore.CanaryConfig{
			Legacy:                 legacy,
			Canary:                 canary,
			StaticPercent:          50,
			CheckBothOnIdempotency: true,
		})
		if err != nil {
			t.Fatalf("NewCanaryRouter: %v", err)
		}
		return router
	}

	statestoretest.RunConformance(t, factory,
		statestoretest.WithRedisCompatMode(),
		statestoretest.WithNoopFinalizationClaim(),
		statestoretest.WithRunOnlyEngine(),
	)
}

func TestCanaryConformanceDualEngineAt50Percent(t *testing.T) {
	factory := func(t *testing.T, clock *sim.SimClock, _ *sim.Rand, pd statestoretest.PauseDeleteRecorder) statev2.RunService {
		t.Helper()
		legacy := newTestStandaloneEngineBackend(t, clock, pd)
		canary := newTestStandaloneEngineBackend(t, clock, pd)
		router, err := statestore.NewCanaryRouter(statestore.CanaryConfig{
			Legacy:                 legacy,
			Canary:                 canary,
			StaticPercent:          50,
			CheckBothOnIdempotency: true,
		})
		if err != nil {
			t.Fatalf("NewCanaryRouter: %v", err)
		}
		return router
	}

	statestoretest.RunConformance(t, factory,
		statestoretest.WithNoopFinalizationClaim(),
		statestoretest.WithRunOnlyEngine(),
	)
}
