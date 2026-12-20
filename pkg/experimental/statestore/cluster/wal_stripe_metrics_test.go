package cluster

import (
	"strconv"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestWALStripeMetrics(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_001_000, 0))
	fs := &metricsClockAdvancingFS{FileStore: sim.NewSimFS(sim.NewRand(3411)), clk: clk}
	n, err := NewNode(NodeConfig{
		NodeID: "striped", Addr: "striped:9000", Clock: clk, WALFS: fs, WALStripes: 2, WALDelay: 10 * time.Second,
		ShardFSFactory: makeQueueSimShardFSFactory(3412), KeyTTL: time.Hour, ClaimTTL: time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, n.Close()) })
	const prefix = "inngest_statestore_wal_"
	coords := n.WALCoordinators()
	require.Len(t, coords, 2)
	before := make([]int64, len(coords))
	syncs := make([]int64, len(coords))
	syncTags := func(i int) map[string]string {
		return map[string]string{"stripe": strconv.Itoa(i), "upper_us": []string{"1000", "2500"}[i]}
	}
	base, _ := clusterMetricValue(t, prefix+"bytes_written_total", map[string]string{"kind": "raw"})
	for i, coord := range coords {
		tags := map[string]string{"stripe": strconv.Itoa(i)}
		before[i], _ = clusterMetricValue(t, prefix+"stripe_records_total", tags)
		syncs[i], _ = clusterMetricValue(t, prefix+"stripe_fsync_total", syncTags(i))
		id := uint32(i + 1)
		require.NoError(t, n.walLayout.Bind(id))
		require.Same(t, coord, n.WALCoordinatorForShard(id))
		fs.delayNS.Store(int64(time.Duration(i+1) * time.Millisecond))
		w := coord.WAL()
		record := wal.Record{Type: wal.RecQueueOp, ShardID: id, Term: 1, Payload: []byte("data")}
		for range i + 1 {
			_, err = w.Append(record)
			require.NoError(t, err)
		}
		require.NoError(t, w.Flush())
		_, err = w.Append(record)
		require.NoError(t, err)
	}
	st := n.Status()
	require.Len(t, st.WALStripes, 2)
	require.EqualValues(t, 3, st.WAL.RecordsWritten)
	require.EqualValues(t, 2, st.WAL.BatchesWritten)
	require.EqualValues(t, 2, st.WAL.PendingRecords)
	require.EqualValues(t, coords[0].WALPendingBytes(), st.WAL.PendingBytes)
	require.Equal(t, st.WALStripes[0].RawBytesWritten+st.WALStripes[1].RawBytesWritten, st.WAL.RawBytesWritten)
	require.Equal(t, st.WALStripes[0].CurrentDiskBytes+st.WALStripes[1].CurrentDiskBytes, st.WAL.CurrentDiskBytes)
	n.FlushMetrics(t.Context(), true)
	gauge := func(name string, tags map[string]string, want int64) {
		t.Helper()
		got, ok := clusterGaugeValue(t, prefix+name, tags)
		require.True(t, ok, name)
		require.Equal(t, want, got, name)
	}
	gauge("fsync_max_us", nil, 2000)
	gauge("pending_bytes", nil, int64(st.WAL.PendingBytes))
	for i, s := range st.WALStripes {
		tags := map[string]string{"stripe": strconv.Itoa(i)}
		gauge("stripe_pending_bytes", tags, int64(s.PendingBytes))
		gauge("stripe_fsync_max_us", tags, int64(i+1)*1000)
	}
	n.FlushMetrics(t.Context(), true)
	gauge("fsync_max_us", nil, 0)
	after, ok := clusterMetricValue(t, prefix+"bytes_written_total", map[string]string{"kind": "raw"})
	require.True(t, ok)
	require.Equal(t, st.WAL.RawBytesWritten, after-base)
	for i, s := range st.WALStripes {
		tags := map[string]string{"stripe": strconv.Itoa(i)}
		after, ok := clusterMetricValue(t, prefix+"stripe_records_total", tags)
		require.True(t, ok)
		require.Equal(t, s.RecordsWritten, after-before[i])
		got, ok := clusterMetricValue(t, prefix+"stripe_fsync_total", syncTags(i))
		require.True(t, ok)
		require.EqualValues(t, 1, got-syncs[i])
		gauge("stripe_fsync_max_us", tags, 0)
	}
	n.FlushMetrics(t.Context(), false)
	gauge("stripe_pending_bytes", map[string]string{"stripe": "1"}, 0)
}
