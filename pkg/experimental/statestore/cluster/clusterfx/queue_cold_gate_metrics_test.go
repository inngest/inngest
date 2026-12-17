package clusterfx

import (
	"testing"
	"time"

	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/stretchr/testify/require"
)

func coldGateSample(tbl *queueengine.Table, count uint64, total time.Duration, keys uint64) queueColdGateSample {
	var st queueengine.ColdGateStats
	st.Phases[queueengine.ColdGateCheckpoint] = queueengine.ColdGatePhaseStats{
		Count:     count,
		Total:     total,
		RecentMax: total,
	}
	st.PendingIndexDeleteKeys = int64(keys)
	st.PendingIndexDeleteBytes = int64(64 * keys)
	st.IndexKeysRetired = 2 * keys
	st.IndexKeysDeleted = keys
	st.IndexDeleteBudgetExhausted = count
	return queueColdGateSample{
		tbl:   tbl,
		stats: st,
	}
}

func TestRecordQueueColdGateDeltas(t *testing.T) {
	var s Store
	record := func(samples map[uint32]queueColdGateSample) queueengine.ColdGateStats {
		s.metricsMu.Lock()
		defer s.metricsMu.Unlock()
		return s.recordQueueColdGateDeltasLocked(samples)
	}
	tblA := new(queueengine.Table)
	tblB := new(queueengine.Table)
	tbl2 := new(queueengine.Table)

	// the first sample of each Table counts in full.
	delta := record(map[uint32]queueColdGateSample{
		1: coldGateSample(tblA, 3, 1500*time.Nanosecond, 10),
		2: coldGateSample(tbl2, 1, time.Millisecond, 1),
	})
	require.Equal(t, uint64(4), delta.Phases[queueengine.ColdGateCheckpoint].Count)
	require.Equal(t, int64(1001), delta.Phases[queueengine.ColdGateCheckpoint].Total.Microseconds())
	require.Equal(t, uint64(22), delta.IndexKeysRetired)
	require.Equal(t, uint64(11), delta.IndexKeysDeleted)
	require.Equal(t, uint64(4), delta.IndexDeleteBudgetExhausted)

	// the same Table counts only the increase.  the first flush reported 1 us of
	// 1.5 us, so this flush must report 2 us to reach the total of 3 us.
	delta = record(map[uint32]queueColdGateSample{
		1: coldGateSample(tblA, 5, 3*time.Microsecond, 14),
		2: coldGateSample(tbl2, 1, time.Millisecond, 1),
	})
	require.Equal(t, uint64(2), delta.Phases[queueengine.ColdGateCheckpoint].Count)
	require.Equal(t, int64(2), delta.Phases[queueengine.ColdGateCheckpoint].Total.Microseconds())
	require.Equal(t, uint64(8), delta.IndexKeysRetired)
	require.Equal(t, uint64(4), delta.IndexKeysDeleted)
	require.Equal(t, uint64(2), delta.IndexDeleteBudgetExhausted)

	// a new Table on shard 1 starts at zero, so its counts are not compared to
	// the old Table.  shard 2 unmounts and adds nothing.
	delta = record(map[uint32]queueColdGateSample{
		1: coldGateSample(tblB, 4, 7*time.Microsecond, 6),
	})
	require.Equal(t, uint64(4), delta.Phases[queueengine.ColdGateCheckpoint].Count)
	require.Equal(t, int64(7), delta.Phases[queueengine.ColdGateCheckpoint].Total.Microseconds())
	require.Equal(t, uint64(6), delta.IndexKeysDeleted)
	require.Len(t, s.lastQueueColdGate, 1)

	// no Table pointer stays in the map after the last shard unmounts.
	require.Zero(t, record(nil))
	require.Empty(t, s.lastQueueColdGate)
}

func TestQueueColdGateGauges(t *testing.T) {
	a := coldGateSample(nil, 1, 9*time.Millisecond, 5)
	a.stats.OldestPendingIndexDeleteEpoch = 3
	a.stats.CommittedSpillEpoch = 10
	a.stats.SinceTombstoneGC = 2 * time.Second
	b := coldGateSample(nil, 1, 4*time.Millisecond, 2)
	b.stats.SinceTombstoneGC = 5 * time.Second
	// nothing is pending on shard 2, so its committed epoch is not a lag.
	b.stats.CommittedSpillEpoch = 900
	// no checkpoint has committed the pending epoch of shard 3.
	var c queueColdGateSample
	c.stats.OldestPendingIndexDeleteEpoch = 10
	c.stats.CommittedSpillEpoch = 9

	gauges, lag := queueColdGateGauges(map[uint32]queueColdGateSample{
		1: a,
		2: b,
		3: c,
	})
	require.Equal(t, int64(7), lag)
	require.Equal(t, int64(7), gauges.PendingIndexDeleteKeys)
	require.Equal(t, int64(448), gauges.PendingIndexDeleteBytes)
	require.Equal(t, 5*time.Second, gauges.SinceTombstoneGC)
	require.Equal(t, 9*time.Millisecond, gauges.Phases[queueengine.ColdGateCheckpoint].RecentMax)

	// an unmounted shard is not in the next samples, so its values go away.
	gauges, lag = queueColdGateGauges(nil)
	require.Zero(t, gauges)
	require.Zero(t, lag)
}
