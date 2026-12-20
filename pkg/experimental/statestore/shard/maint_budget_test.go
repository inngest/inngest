package shard

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestMaintBudgetItemAndDurationCaps(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	t.Run("ItemCapOnly", func(t *testing.T) {
		b := StartMaintBudget(3, 0, clk)
		require.False(t, b.Exceeded(0))
		require.False(t, b.Exceeded(2))
		require.True(t, b.Exceeded(3))
		require.True(t, b.Exceeded(4))
		require.Zero(t, b.Elapsed())
	})

	t.Run("DurationCapOnly", func(t *testing.T) {
		b := StartMaintBudget(0, 400*time.Microsecond, clk)
		require.False(t, b.Exceeded(100))
		clk.Advance(399 * time.Microsecond)
		require.Equal(t, 399*time.Microsecond, b.Elapsed())
		require.False(t, b.Exceeded(1000))
		clk.Advance(1 * time.Microsecond)
		require.Equal(t, 400*time.Microsecond, b.Elapsed())
		require.True(t, b.Exceeded(0))
	})

	t.Run("CombinedCapsStopsAtWhicheverHitsFirst", func(t *testing.T) {
		b := StartMaintBudget(10, 5*time.Millisecond, clk)
		require.False(t, b.Exceeded(5))
		clk.Advance(2 * time.Millisecond)
		require.False(t, b.Exceeded(9))
		require.True(t, b.Exceeded(10))

		b2 := StartMaintBudget(10, 5*time.Millisecond, clk)
		clk.Advance(5 * time.Millisecond)
		require.True(t, b2.Exceeded(1))
	})

	t.Run("LazyStartOnFirstExceeded", func(t *testing.T) {
		b := MaintBudget{
			MaxItems:    5,
			MaxDuration: 2 * time.Millisecond,
			Clock:       clk,
		}
		require.Zero(t, b.Elapsed())
		// First call initializes start and does not expire immediately on duration.
		require.False(t, b.Exceeded(1))
		clk.Advance(2 * time.Millisecond)
		require.True(t, b.Exceeded(1))
	})

	t.Run("UnboundedNeverExceeds", func(t *testing.T) {
		b := MaintBudget{}
		require.False(t, b.Exceeded(0))
		require.False(t, b.Exceeded(1_000_000))
		require.Zero(t, b.Elapsed())
	})

	t.Run("NilClockRealClockZeroAllocs", func(t *testing.T) {
		allocs := testing.AllocsPerRun(100, func() {
			b := StartMaintBudget(16, time.Second, nil)
			if b.Exceeded(1) {
				t.Fatal("unexpected exceed")
			}
		})
		require.Zero(t, allocs, "StartMaintBudget with nil Clock must allocate 0 times")
	})
}
