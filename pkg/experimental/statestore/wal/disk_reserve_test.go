package wal

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestDiskNearlyExhausted(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
	w, err := Open(sim.NewSimFS(sim.NewRand(1)), WithClock(clk))
	require.NoError(t, err)
	defer w.Close()
	c := NewNodeWALCoordinator(w, clk)
	defer c.Close()

	require.False(t, c.DiskNearlyExhausted(), "no disk sample")
	c.SetDiskSpaceLimits(0, 80, 75)
	c.UpdateDiskSpace(20, 1000)
	require.True(t, c.DiskFull())
	require.False(t, c.DiskNearlyExhausted(), "a tenth of the 20% reserve is left")
	c.UpdateDiskSpace(19, 1000)
	require.True(t, c.DiskNearlyExhausted())

	// the volume with the least free space decides.
	c.UpdateDiskSpace(500, 1000)
	require.False(t, c.DiskNearlyExhausted())
	c.UpdateDataDiskSpace(19, 1000)
	require.True(t, c.DiskNearlyExhausted())
}
