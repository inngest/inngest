package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// a follower engine refuses client writes before they stage.  a late
// UnfenceFollower call, such as one from the off-loop replication handler,
// must not stop client writes on a primary that Unfence opened first.
func TestWritePermitFollowerRefusesClientWrites(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_600_000, 0))
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithAuxMaxEntries(512),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(9481)), wal.WithPerShardLSN(true)),
		engine.WithStartFenced(true),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	eng.UnfenceFollower(1)
	if eng.IsFenced() {
		t.Fatalf("UnfenceFollower left the engine fenced")
	}
	_, _, staged0, _ := eng.WALState()
	_, err = extCreate(ctx, eng, makeRepCreateState(makeRepRunID(9481), "follower-permit"))
	if !errors.Is(err, engine.ErrFenced) || errors.Is(err, engine.ErrMutationOutcomeUnknown) {
		t.Fatalf("follower Create err = %v, want a pre-stage ErrFenced", err)
	}
	if _, _, staged1, _ := eng.WALState(); staged1 != staged0 {
		t.Fatalf("follower Create staged LSN %d", staged1)
	}

	if _, _, _, err := eng.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	eng.Unfence(1)
	eng.UnfenceFollower(1)
	if _, err := extCreate(ctx, eng, makeRepCreateState(makeRepRunID(9482), "primary-permit")); err != nil {
		t.Fatalf("primary Create after a late UnfenceFollower: %v", err)
	}
}
