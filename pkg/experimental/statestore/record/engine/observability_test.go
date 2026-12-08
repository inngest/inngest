package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestMaintenanceErrorAndEngineStats(t *testing.T) {
	ctx := context.Background()
	rng := sim.NewRand(9101)
	clk := sim.NewSimClock(time.UnixMilli(1700000000000))
	coldFS := sim.NewSimFS(rng)

	var (
		mu       sync.Mutex
		captured []error
	)

	eng, err := New(
		WithClock(clk),
		WithArenaBytes(4<<20),
		WithMaxRuns(64),
		WithNumSprigs(4),
		WithFlushAge(time.Second),
		WithKeyTTL(24*time.Hour),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithMaintenanceErrorHandler(func(err error) {
			mu.Lock()
			captured = append(captured, err)
			mu.Unlock()
		}),
	)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Create a run, advance clock past FlushAge, then inject permanent sync fault on coldFS.
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	id := makeTieredID(rng, clk, acct, env, app, fn)
	if _, err := tieredCreate(ctx, eng, id, 1, "obs-run", []byte(`{"name":"obs"}`)); err != nil {
		t.Fatalf("tieredCreate: %v", err)
	}

	clk.Advance(5 * time.Second)
	coldFS.InjectPermanentSyncError(sim.ErrInjectedIO)

	eng.runMaintenanceOnce()

	mu.Lock()
	got := append([]error(nil), captured...)
	mu.Unlock()

	if len(got) == 0 {
		t.Fatalf("expected at least one maintenance error callback")
	}
	var mErr *MaintenanceError
	if !errors.As(got[0], &mErr) {
		t.Fatalf("expected *MaintenanceError, got %T (%v)", got[0], got[0])
	}
	if mErr.Stage != MaintStageFlushAged {
		t.Fatalf("MaintenanceError.Stage = %q, want %q", mErr.Stage, MaintStageFlushAged)
	}
	if !errors.Is(got[0], cold.ErrColdHalted) {
		t.Fatalf("errors.Is(err, cold.ErrColdHalted) = false for %v", got[0])
	}

	st := eng.Stats()
	if st.MaintErrors == 0 {
		t.Fatalf("Stats.MaintErrors = 0, want > 0")
	}
	if st.MaintErrorsByStage[MaintStageFlushAged] == 0 {
		t.Fatalf("Stats.MaintErrorsByStage[%q] = 0, want > 0", MaintStageFlushAged)
	}
	if st.LastMaintErr == "" || st.LastMaintStage == "" || st.LastMaintErrAt != clk.NowMS() {
		t.Fatalf("unexpected last maint error fields: err=%q stage=%q at=%d (want %d)", st.LastMaintErr, st.LastMaintStage, st.LastMaintErrAt, clk.NowMS())
	}
	if !st.ColdHalted {
		t.Fatalf("Stats.ColdHalted = false, want true")
	}
	if st.ColdHaltErr == "" {
		t.Fatalf("Stats.ColdHaltErr = empty, want non-empty")
	}
	if st.ColdWriteErrors == 0 {
		t.Fatalf("Stats.ColdWriteErrors = 0, want > 0")
	}

	// Verify DrainColdOpDurations surfaces cold flush buckets and resets deltas.
	d1 := eng.DrainColdOpDurations()
	var flushTotal uint64
	for _, n := range d1.Flush {
		flushTotal += n
	}
	if flushTotal == 0 {
		t.Fatalf("DrainColdOpDurations().Flush sum = 0, want > 0")
	}
	d2 := eng.DrainColdOpDurations()
	var flushTotal2 uint64
	for _, n := range d2.Flush {
		flushTotal2 += n
	}
	if flushTotal2 != 0 {
		t.Fatalf("second DrainColdOpDurations().Flush sum = %d, want 0", flushTotal2)
	}
}
