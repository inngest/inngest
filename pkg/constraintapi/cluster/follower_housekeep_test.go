package cluster

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/memory"
	"github.com/stretchr/testify/require"
)

func TestFollowerStopWaitsForAsyncCellHousekeep(t *testing.T) {
	mgr, err := memory.NewManager(
		memory.WithShardName("fol-hk-stop"),
		memory.WithFollower(),
		memory.WithSweepInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = mgr.Close() }()

	f := newFollower(&replica{}, "primary", 1)
	// Hold hkMu via Freeze so FollowerHousekeepCells blocks until we release it.
	entered := make(chan struct{})
	release := make(chan struct{})
	freezeDone := make(chan struct{})
	go func() {
		defer close(freezeDone)
		mgr.Freeze(func() {
			close(entered)
			<-release
		})
	}()
	<-entered

	// First schedule starts the async worker; second must coalesce while running.
	f.scheduleCellHousekeep(mgr)
	require.True(t, f.hkRunning.Load())
	f.scheduleCellHousekeep(mgr)

	// Simulate f.run() exiting while cell housekeeping is still in flight.
	go func() {
		defer close(f.done)
		defer f.hkWg.Wait()
		<-f.ctx.Done()
	}()

	stopped := make(chan struct{})
	go func() {
		f.stop()
		close(stopped)
	}()

	// stop() must not return until the blocked FollowerHousekeepCells finishes.
	select {
	case <-stopped:
		t.Fatal("follower.stop returned while async cell housekeeping was still running")
	case <-time.After(30 * time.Millisecond):
	}

	close(release)
	<-freezeDone

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("follower.stop did not return after async cell housekeeping unblocked")
	}
	require.False(t, f.hkRunning.Load())
}
