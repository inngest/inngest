package main

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWALSweep(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	data := corpus()
	require.Equal(t, data[17], corpus()[17])
	var raw int64
	for _, k := range []int{1, 4, 16} {
		c, err := run(k, 4800, 100*time.Millisecond, data)
		require.NoError(t, err)
		require.EqualValues(t, shards*chunk, c.records)
		require.Positive(t, c.disk)
		require.Positive(t, c.batches)
		require.Positive(t, c.lz4)
		require.Positive(t, c.samples)
		require.NotEmpty(t, c.syncs)
		if raw == 0 {
			raw = c.raw
		}
		require.Equal(t, raw, c.raw)
		entries, err := os.ReadDir(root)
		require.NoError(t, err)
		require.Empty(t, entries)
	}
}

func TestPercentile(t *testing.T) {
	times := []time.Duration{9 * time.Microsecond, 17 * time.Microsecond}
	require.Equal(t, 9.0, percentileUS(times, 50))
	require.Equal(t, 17.0, percentileUS(times, 99))
	require.Zero(t, percentileUS(nil, 99))
}
