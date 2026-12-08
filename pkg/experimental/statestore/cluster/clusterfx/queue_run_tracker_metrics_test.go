package clusterfx

import (
	"testing"

	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/stretchr/testify/require"
)

func runTrackerSample(tbl *queueengine.Table, primary bool, term uint64, repairs, anomalies, mismatches uint64) queueRunTrackerSample {
	var st queueengine.RunTrackerStats
	st.Repairs[queueengine.ReconcileKindDropMissing] = repairs
	st.Found[queueengine.ReconcileKindDropMissing] = repairs
	st.Anomalies[queueengine.RunTrackerAnomalyCrossRunAdd] = anomalies
	st.DigestMismatches = mismatches
	return queueRunTrackerSample{
		tbl:     tbl,
		primary: primary,
		term:    term,
		stats:   st,
	}
}

func newRunTrackerTotals() queueRunTrackerTotals {
	return queueRunTrackerTotals{
		repairs:       make(map[uint8]int64),
		anomalies:     make(map[uint8]int64),
		checkFailures: make(map[uint8]int64),
	}
}

// repair, anomaly and check failure counters come only from a replica that
// was primary in the same term on the same Table at both samples.  digest
// mismatches come from every replica on the same Table.
func TestRecordQueueRunTrackerDeltasPrimaryOnly(t *testing.T) {
	var s Store
	tblA := new(queueengine.Table)
	tblB := new(queueengine.Table)
	fol := new(queueengine.Table)

	totals := newRunTrackerTotals()
	s.recordQueueRunTrackerDeltas(map[uint32]queueRunTrackerSample{
		1: runTrackerSample(tblA, true, 1, 2, 1, 0),
		2: runTrackerSample(fol, false, 1, 2, 1, 0),
	}, &totals)
	require.Zero(t, totals.repairs[queueengine.ReconcileKindDropMissing])
	require.Zero(t, totals.digestMismatches)

	totals = newRunTrackerTotals()
	s.recordQueueRunTrackerDeltas(map[uint32]queueRunTrackerSample{
		1: runTrackerSample(tblA, true, 1, 5, 3, 0),
		2: runTrackerSample(fol, false, 1, 5, 3, 1),
	}, &totals)
	require.Equal(t, int64(3), totals.repairs[queueengine.ReconcileKindDropMissing])
	require.Equal(t, int64(3), totals.checkFailures[queueengine.ReconcileKindDropMissing])
	require.Equal(t, int64(2), totals.anomalies[queueengine.RunTrackerAnomalyCrossRunAdd])
	require.Equal(t, int64(1), totals.digestMismatches)

	// a Table swap only sets the baseline.  a promoted follower does not
	// report what it applied as a follower.
	totals = newRunTrackerTotals()
	s.recordQueueRunTrackerDeltas(map[uint32]queueRunTrackerSample{
		1: runTrackerSample(tblB, true, 1, 9, 9, 4),
		2: runTrackerSample(fol, true, 2, 8, 8, 1),
	}, &totals)
	require.Zero(t, totals.repairs[queueengine.ReconcileKindDropMissing])
	require.Zero(t, totals.anomalies[queueengine.RunTrackerAnomalyCrossRunAdd])
	require.Zero(t, totals.digestMismatches)

	totals = newRunTrackerTotals()
	s.recordQueueRunTrackerDeltas(map[uint32]queueRunTrackerSample{
		1: runTrackerSample(tblB, true, 1, 10, 9, 4),
		2: runTrackerSample(fol, true, 2, 9, 8, 1),
	}, &totals)
	require.Equal(t, int64(2), totals.repairs[queueengine.ReconcileKindDropMissing])

	// an unmounted shard is pruned.
	totals = newRunTrackerTotals()
	s.recordQueueRunTrackerDeltas(map[uint32]queueRunTrackerSample{
		1: runTrackerSample(tblB, true, 1, 10, 9, 4),
	}, &totals)
	require.Len(t, s.lastQueueRunTracker, 1)
}
