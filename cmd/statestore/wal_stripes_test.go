package statestore

import (
	"strconv"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

func TestWALStripesFlag(t *testing.T) {
	t.Setenv(envPrefix+"WAL_STRIPES", "")
	cfg, code := nodeConfigWithSecurity(t)
	require.Zero(t, code)
	require.Equal(t, 1, cfg.Tuning.WALStripes)

	t.Setenv(envPrefix+"WAL_STRIPES", "4")
	cfg, code = nodeConfigWithSecurity(t)
	require.Zero(t, code)
	require.Equal(t, 4, cfg.Tuning.WALStripes)
	cfg, code = nodeConfigWithSecurity(t, "--wal-stripes", strconv.Itoa(cluster.MaxWALStripes))
	require.Zero(t, code)
	require.Equal(t, cluster.MaxWALStripes, cfg.Tuning.WALStripes)
	for _, v := range []int{-1, 0, cluster.MaxWALStripes + 1} {
		_, code = nodeConfigWithSecurity(t, "--wal-stripes", strconv.Itoa(v))
		require.Equal(t, 2, code)
	}
}
