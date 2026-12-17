package engine

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func newColdGateStatsTable(t *testing.T) (*Table, *sim.SimClock) {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard: 1,
		Log:    log,
		Clock:  clk,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	t.Cleanup(func() { _ = tbl.Close() })
	return tbl, clk
}

// observeColdGateFor records one observation of length d.
func observeColdGateFor(tbl *Table, clk *sim.SimClock, phase ColdGatePhase, d time.Duration) {
	start := clk.MonoNow()
	clk.Advance(d)
	tbl.observeColdGate(phase, start)
}

func TestColdGateStatsRecentMaxWindow(t *testing.T) {
	tbl, clk := newColdGateStatsTable(t)
	recentMax := func() time.Duration {
		return tbl.ColdGateStats().Phases[ColdGateCheckpoint].RecentMax
	}
	// start a new window at a known time.
	clk.Advance(2 * coldGateMaxWindow)
	require.Zero(t, recentMax())

	observeColdGateFor(tbl, clk, ColdGateCheckpoint, 3*time.Second)
	observeColdGateFor(tbl, clk, ColdGateCheckpoint, time.Second)
	require.Equal(t, 3*time.Second, recentMax())

	// the window is 4 s old.  one more window keeps the 3 s value as the
	// previous maximum, and a smaller value does not replace it.
	clk.Advance(coldGateMaxWindow - 4*time.Second)
	require.Equal(t, 3*time.Second, recentMax())
	observeColdGateFor(tbl, clk, ColdGateCheckpoint, 2*time.Second)
	require.Equal(t, 3*time.Second, recentMax())

	// the second rotation drops the 3 s value and keeps the 2 s value.
	clk.Advance(coldGateMaxWindow - 2*time.Second)
	require.Equal(t, 2*time.Second, recentMax())

	// a read after two idle windows reports no recent maximum.
	clk.Advance(2 * coldGateMaxWindow)
	require.Zero(t, recentMax())

	// the count and the total are not windowed.
	st := tbl.ColdGateStats().Phases[ColdGateCheckpoint]
	require.Equal(t, uint64(3), st.Count)
	require.Equal(t, 6*time.Second, st.Total)
}

// an observation after two idle windows must not bring back the old maximum.
func TestColdGateStatsObserveAfterIdleWindows(t *testing.T) {
	tbl, clk := newColdGateStatsTable(t)
	observeColdGateFor(tbl, clk, ColdGateMaintain, 5*time.Second)
	clk.Advance(2 * coldGateMaxWindow)
	observeColdGateFor(tbl, clk, ColdGateMaintain, time.Millisecond)
	require.Equal(t, time.Millisecond, tbl.ColdGateStats().Phases[ColdGateMaintain].RecentMax)
}

func TestColdGateStatsPhasesAreSeparate(t *testing.T) {
	tbl, clk := newColdGateStatsTable(t)
	start := clk.MonoNow()
	clk.Advance(time.Millisecond)
	next := tbl.observeColdGate(ColdGateCapture, start)
	require.Equal(t, clk.MonoNow(), next)
	clk.Advance(2 * time.Millisecond)
	tbl.observeColdGate(ColdGateEncode, next)

	st := tbl.ColdGateStats()
	require.Equal(t, time.Millisecond, st.Phases[ColdGateCapture].Total)
	require.Equal(t, 2*time.Millisecond, st.Phases[ColdGateEncode].Total)
	require.Zero(t, st.Phases[ColdGateWrite])

	labels := make(map[string]bool, len(ColdGatePhases))
	for _, phase := range ColdGatePhases {
		labels[phase.String()] = true
	}
	require.Len(t, labels, int(numColdGatePhases))
	require.NotContains(t, labels, "unknown")
}
