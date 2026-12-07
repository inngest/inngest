package statestoretest

import (
	"context"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestOracleConformance(t *testing.T) {
	RunConformance(t, func(_ *testing.T, clock *sim.SimClock, rng *sim.Rand, pd PauseDeleteRecorder) statev2.RunService {
		return NewOracle(clock, rng, WithPauseDeleter(pd))
	})
}

func TestDifferentialFuzzDeterministic(t *testing.T) {
	// Verify Oracle against an independent Oracle across multiple seeds, and
	// prove that running the same seed twice yields bit-for-bit identical traces.
	for _, seed := range []uint64{1, 42, 1337, 987654321} {
		h1 := RunDifferentialFuzz(t, FuzzConfig{
			Seed:    seed,
			Ops:     400,
			MaxRuns: 12,
		}, func(_ *testing.T, clock *sim.SimClock, rng *sim.Rand, pd PauseDeleteRecorder) statev2.RunService {
			return NewOracle(clock, rng, WithPauseDeleter(pd))
		})
		h2 := RunDifferentialFuzz(t, FuzzConfig{
			Seed:    seed,
			Ops:     400,
			MaxRuns: 12,
		}, func(_ *testing.T, clock *sim.SimClock, rng *sim.Rand, pd PauseDeleteRecorder) statev2.RunService {
			return NewOracle(clock, rng, WithPauseDeleter(pd))
		})
		if h1 != h2 {
			t.Fatalf("seed=%d non-deterministic transcript hash: %s vs %s", seed, h1, h2)
		}
	}
}

func TestOracleVerifyConservation(t *testing.T) {
	o := NewOracle(sim.NewSimClock(time.Time{}), sim.NewRand(7))
	ctx := context.Background()
	id := makeRunID(sim.NewRand(7), sim.NewSimClock(time.Time{}))
	if _, err := o.Create(ctx, basicCreateState(id, sim.NewSimClock(time.Time{}))); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if o.ResourceStats().LiveRuns != 1 {
		t.Fatalf("LiveRuns = %d, want 1", o.ResourceStats().LiveRuns)
	}
	_ = o.Delete(ctx, id)
	if err := sim.VerifyConservation(o); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}
