package engine

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// newWipedAbortedEngine returns an engine with one cold run whose block files
// a wipe deleted, after the snapshot install was aborted.  the index still
// names the cold run.
func newWipedAbortedEngine(t *testing.T) (*Engine, ulid.ULID) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_600_000, 0))
	eng, err := New(
		WithShardID(58),
		WithClock(clk),
		WithWALStore(sim.NewSimFS(sim.NewRand(5801))),
		WithColdStore(sim.NewSimFS(sim.NewRand(5802))),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	coldID := makeFenceTestRunID(5802)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(coldID, "c"))
	require.NoError(t, err)
	_, err = eng.AppendItem(ctx, record.AppendItemReq{
		ID:     coldID,
		ItemID: "s",
		Data:   []byte("x"),
	})
	require.NoError(t, err)
	require.NoError(t, eng.FlushRun(coldID))
	ent, ok := eng.IndexLookup(coldID)
	require.True(t, ok)
	require.Equal(t, TierCold, ent.TierState())

	_, _, _, err = eng.Fence()
	require.NoError(t, err)
	require.NoError(t, eng.WipeColdAndAuxForInstall())
	eng.AbortSnapshotInstall()
	require.True(t, eng.NeedsCatchup())
	return eng, coldID
}

// returnsWithin runs fn and reports whether it returned before d.  a call that
// does not return keeps lifecycleMu, so the caller must not close the engine.
func returnsWithin(d time.Duration, fn func()) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// TestReadsFailFastAfterWipeAndAbortedInstall checks that client reads on a
// shard whose cold block files a wipe deleted return ErrFenced.  without the
// check a cold read loops forever under lifecycleMu, and the next install
// waits forever in LockAll.
func TestReadsFailFastAfterWipeAndAbortedInstall(t *testing.T) {
	eng, coldID := newWipedAbortedEngine(t)
	ctx := context.Background()
	var (
		existsErr error
		itemsErr  error
		secErr    error
	)
	ok := returnsWithin(10*time.Second, func() {
		_, existsErr = eng.RecordExists(ctx, coldID)
		_, itemsErr = eng.LoadItemsByID(ctx, coldID, []string{"s"})
		_, secErr = eng.LoadSections(ctx, coldID, record.SectionItems)
	})
	if !ok {
		t.Fatal("a read of a wiped cold run did not return")
	}
	require.ErrorIs(t, existsErr, ErrFenced)
	require.ErrorIs(t, itemsErr, ErrFenced)
	require.ErrorIs(t, secErr, ErrFenced)
	require.NoError(t, eng.Close())
}

// TestColdLocRetryStopsAfterWipe checks the retry loops that run after the
// read gate.  an operation that started before the wipe gets
// cold.ErrInvalidColdLoc for every new lookup, so it must return ErrFenced and
// release lifecycleMu.
func TestColdLocRetryStopsAfterWipe(t *testing.T) {
	eng, coldID := newWipedAbortedEngine(t)
	ctx := context.Background()
	hint := uint32(eng.index.SprigFor(coldID))
	var (
		stateErr error
		mutErr   error
	)
	ok := returnsWithin(10*time.Second, func() {
		eng.lifecycleMu.RLock(hint)
		defer eng.lifecycleMu.RUnlock(hint)
		_, stateErr = eng.loadStateSectionsUnlocked(ctx, nil, coldID, hint)
		sp, _, _, _, _, _, foundLive, err := eng.lockForMutation(ctx, nil, coldID, hint)
		if err == nil && foundLive {
			sp.mu.Unlock()
		}
		mutErr = err
	})
	if !ok {
		t.Fatal("a cold read retry loop did not return after the wipe")
	}
	require.ErrorIs(t, stateErr, ErrFenced)
	require.ErrorIs(t, mutErr, ErrFenced)
	require.NoError(t, eng.Close())
}
