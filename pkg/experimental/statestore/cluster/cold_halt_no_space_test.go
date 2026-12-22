package cluster

import (
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestHaltedColdlogIsNotRecoverableSpacePressure(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
	node := openTestQGroupNode(t, 933, "n1", clk, newTestQGroupBacking(9331), testQGroupOpts{})
	defer node.close()
	halted := fmt.Errorf("%w: %w", coldlog.ErrColdHalted, syscall.ENOSPC)
	require.False(t, isRecoverableSpacePressureErr(halted))
	_ = node.group.observeColdErr(halted)
	require.True(t, node.group.ColdHalted())
	require.ErrorIs(t, node.group.UnhealthyError(), coldlog.ErrColdHalted)
	require.False(t, node.group.HasMaintenanceWork())
}
