package memory

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMetricShardName(t *testing.T) {
	m, err := NewManager(WithShardName("node-a1b2c3-7"), WithMetricShardName("cluster"))
	require.NoError(t, err)
	defer m.Close()
	require.Equal(t, "node-a1b2c3-7", m.shardName, "log lines keep the shard name")
	require.Equal(t, "cluster", m.stats.shard)

	single, err := NewManager(WithShardName("default"))
	require.NoError(t, err)
	defer single.Close()
	require.Equal(t, "default", single.stats.shard, "the shard name is the tag when no metric shard name is set")
}

func TestAttemptTagIsBounded(t *testing.T) {
	s := newStats("test")
	ctx := context.Background()
	for _, attempt := range []int{0, 3, maxAttemptTag, maxAttemptTag + 1, 5000} {
		s.emit(ctx, metricEvent{
			kind:    histRequestLatency,
			attempt: attempt,
			value:   time.Millisecond,
		})
	}
	keys := []int{}
	for k := range s.latency {
		keys = append(keys, k)
	}
	require.ElementsMatch(t, []int{0, 3, maxAttemptTag}, keys)
}

func TestSweepDurationIsRecorded(t *testing.T) {
	m, err := NewManager(WithShardName("sweep"), WithSweepInterval(time.Millisecond))
	require.NoError(t, err)
	// housekeep runs every housekeepEvery sweeps.  Close drains the last
	// observations, and after it nothing else reads the stats.
	time.Sleep(10 * housekeepEvery * time.Millisecond)
	require.NoError(t, m.Close())
	require.NotNil(t, m.stats.sweep["scavenge"])
	require.NotNil(t, m.stats.sweep["housekeep"])
}
