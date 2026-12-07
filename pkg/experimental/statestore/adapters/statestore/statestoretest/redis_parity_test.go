package statestoretest_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/redis_state"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore/statestoretest"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/redis/rueidis"
)

func newRedisServiceFactory() statestoretest.ServiceFactory {
	return func(t *testing.T, clock *sim.SimClock, _ *sim.Rand, pd statestoretest.PauseDeleteRecorder) statev2.RunService {
		t.Helper()
		ctx := context.Background()

		mr, err := miniredis.Run()
		if err != nil {
			t.Fatalf("miniredis.Run: %v", err)
		}
		t.Cleanup(mr.Close)
		clock.OnAdvance(func(d time.Duration) {
			mr.FastForward(d)
		})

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

		opts := []redis_state.Opt{
			redis_state.WithShardedClient(sharded),
		}
		if pd != nil {
			opts = append(opts, redis_state.WithPauseDeleter(pd))
		}
		mgr, err := redis_state.New(ctx, opts...)
		if err != nil {
			t.Fatalf("redis_state.New: %v", err)
		}
		return redis_state.MustRunServiceV2(mgr)
	}
}

// TestRedisParityConformance validates our deterministic conformance suite
// directly against the production redis_state.MustRunServiceV2 backend so any
// semantic drift between Oracle and production Redis is caught immediately.
func TestRedisParityConformance(t *testing.T) {
	statestoretest.RunConformance(t, newRedisServiceFactory(), statestoretest.WithRedisCompatMode())
}

// TestRedisParityDifferentialFuzz cross-checks Oracle against production
// redis_state.MustRunServiceV2 across seeded fuzz workloads.
func TestRedisParityDifferentialFuzz(t *testing.T) {
	for _, seed := range []uint64{42, 1337, 2026, 987654321} {
		statestoretest.RunDifferentialFuzz(t, statestoretest.FuzzConfig{
			Seed:            seed,
			Ops:             400,
			MaxRuns:         8,
			RedisCompatMode: true,
		}, newRedisServiceFactory())
	}
}

// TestOracleParityEdgeCases validates Oracle-specific invariants: no idempotency
// poisoning on Create error, duplicate StepInputs/Steps deduplication, Delete
// ownership check on reused expired keys, IncrementMetadataSize signed parity,
// Migrate metric preservation/fallback, and safe wrapping of empty step inputs.
func TestOracleParityEdgeCases(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(777)
	o := statestoretest.NewOracle(clock, rng)

	newID := func() statev2.ID {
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

	t.Run("CreateNoIdemPoisoningOnError", func(t *testing.T) {
		id := newID()
		bad := statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{Idempotency: "poison-k"}),
			},
			Events: []json.RawMessage{json.RawMessage(`{invalid`)},
		}
		if _, err := o.Create(ctx, bad); err == nil {
			t.Fatalf("expected error on invalid event JSON")
		}
		if ent, err := o.LookupIdempotency(ctx, id, "poison-k"); err != nil || ent != nil {
			t.Fatalf("failed Create poisoned idempotency map: (%+v, %v)", ent, err)
		}
		// Retrying with valid JSON must succeed cleanly.
		good := bad
		good.Events = []json.RawMessage{json.RawMessage(`{"ok":true}`)}
		if _, err := o.Create(ctx, good); err != nil {
			t.Fatalf("valid Create after failed Create: %v", err)
		}
	})

	t.Run("CreateDeduplicatesStepsAndInputs", func(t *testing.T) {
		id := newID()
		cs := statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"e":1}`)},
			StepInputs: []state.MemoizedStep{
				{ID: "s1", Data: "short"},
				{ID: "s1", Data: "longer-input"},
				{ID: "in-only", Data: "a"},
				{ID: "in-only", Data: "abcd"},
			},
			Steps: []state.MemoizedStep{
				{ID: "s1", Data: "first"},
				{ID: "s1", Data: "second-val"},
			},
		}
		st, err := o.Create(ctx, cs)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if len(st.Metadata.Stack) != 1 || st.Metadata.Stack[0] != "s1" {
			t.Fatalf("Stack = %v, want [s1]", st.Metadata.Stack)
		}
		if st.Metadata.Metrics.StepCount != 1 {
			t.Fatalf("StepCount = %d, want 1", st.Metadata.Metrics.StepCount)
		}
		// Expected StateSize = len(`[{"e":1}]`) + len(`"abcd"`) + len(`"second-val"`).
		wantSize := len(`[{"e":1}]`) + len(`"abcd"`) + len(`"second-val"`)
		if st.Metadata.Metrics.StateSize != wantSize {
			t.Fatalf("StateSize = %d, want %d", st.Metadata.Metrics.StateSize, wantSize)
		}
	})

	t.Run("DeleteDoesNotTombstoneNewerRunReusingExpiredKey", func(t *testing.T) {
		id1 := newID()
		cs1 := statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id1,
				Config: *statev2.InitConfig(&statev2.Config{Idempotency: "reuse-k"}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"n":1}`)},
		}
		if _, err := o.Create(ctx, cs1); err != nil {
			t.Fatalf("Create run1: %v", err)
		}
		clock.Advance(consts.FunctionIdempotencyPeriod + time.Second)

		id2 := id1
		id2.RunID = rng.NewULID(uint64(clock.NowMS()))
		cs2 := cs1
		cs2.Metadata.ID = id2
		if _, err := o.Create(ctx, cs2); err != nil {
			t.Fatalf("Create run2 after TTL: %v", err)
		}
		if err := o.Delete(ctx, id1); err != nil {
			t.Fatalf("Delete run1: %v", err)
		}
		ent, err := o.LookupIdempotency(ctx, id2, "reuse-k")
		if err != nil || ent == nil || ent.RunID != id2.RunID || ent.IsTombstone {
			t.Fatalf("Delete(run1) clobbered run2 idempotency entry: (%+v, %v)", ent, err)
		}
	})

	t.Run("IncrementMetadataSizeAllowsNegativeTotal", func(t *testing.T) {
		id := newID()
		cs := statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"n":1}`)},
		}
		if _, err := o.Create(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := o.IncrementMetadataSize(ctx, id, 50); err != nil {
			t.Fatalf("IncrementMetadataSize(+50): %v", err)
		}
		if err := o.IncrementMetadataSize(ctx, id, -200); err != nil {
			t.Fatalf("IncrementMetadataSize(-200): %v", err)
		}
		md, err := o.LoadMetadata(ctx, id)
		if err != nil {
			t.Fatalf("LoadMetadata: %v", err)
		}
		if md.Metrics.MetadataSize != -150 {
			t.Fatalf("MetadataSize = %d, want -150", md.Metrics.MetadataSize)
		}
	})

	t.Run("MigrateMetricsPreservationEmptyInputAndDeferKeying", func(t *testing.T) {
		id := newID()
		err := o.Migrate(ctx, statev2.MigrateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{}),
				Metrics: statev2.RunMetrics{
					EventSize: 999,
					StateSize: 1234,
					StepCount: 7,
				},
			},
			Events:     []json.RawMessage{json.RawMessage(`{"e":1}`)},
			StepInputs: map[string]json.RawMessage{"empty-in": {}},
			Defers: map[string]statev2.Defer{
				"k1": {
					FnSlug:         "fn",
					ScheduleStatus: enums.DeferStatusRejected,
					Input:          json.RawMessage(`"payload"`),
					Meta:           json.RawMessage{},
				},
			},
		})
		if err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		md, err := o.LoadMetadata(ctx, id)
		if err != nil {
			t.Fatalf("LoadMetadata: %v", err)
		}
		if md.Metrics.EventSize != 999 || md.Metrics.StateSize != 1234 || md.Metrics.StepCount != 7 {
			t.Fatalf("Migrate did not preserve non-zero metrics: %+v", md.Metrics)
		}
		steps, err := o.LoadSteps(ctx, id)
		if err != nil {
			t.Fatalf("LoadSteps: %v", err)
		}
		if !json.Valid(steps["empty-in"]) || string(steps["empty-in"]) != `{"input":null}` {
			t.Fatalf("mergedSteps empty input = %q, want valid {\"input\":null}", steps["empty-in"])
		}
		defs, err := o.LoadDefers(ctx, id)
		if err != nil {
			t.Fatalf("LoadDefers: %v", err)
		}
		if defs["k1"].HashedID != "k1" || defs["k1"].Meta != nil {
			t.Fatalf("migrated defer mismatch: %+v", defs["k1"])
		}
		// Verify deferAgg counted k1's Input even though status was Rejected:
		// aborting k1 must free its bytes without underflowing.
		if err := o.SetDeferStatus(ctx, id, "k1", enums.DeferStatusAborted); err != nil {
			t.Fatalf("SetDeferStatus Aborted: %v", err)
		}
		// Migrate with zero metrics falls back to computed values.
		id2 := newID()
		if err := o.Migrate(ctx, statev2.MigrateState{
			Metadata: statev2.Metadata{
				ID:     id2,
				Config: *statev2.InitConfig(&statev2.Config{}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"e":1}`)},
			Steps:  map[string]json.RawMessage{"s1": json.RawMessage(`"ok"`)},
			Stack:  []string{"s1"},
		}); err != nil {
			t.Fatalf("Migrate zero metrics: %v", err)
		}
		md2, _ := o.LoadMetadata(ctx, id2)
		if md2.Metrics.EventSize != len(`[{"e":1}]`) || md2.Metrics.StepCount != 1 || md2.Metrics.StateSize != len(`[{"e":1}]`)+len(`"ok"`) {
			t.Fatalf("Migrate zero metrics fallback mismatch: %+v", md2.Metrics)
		}
		if _, err := o.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: id2, Config: *statev2.InitConfig(&statev2.Config{})},
			Events:   []json.RawMessage{json.RawMessage(`{"e":1}`)},
		}); !errors.Is(err, state.ErrIdentifierExists) {
			t.Fatalf("Create over migrated run err = %v, want ErrIdentifierExists", err)
		}
	})
}
