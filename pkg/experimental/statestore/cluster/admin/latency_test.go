package admin_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestClusterLatencyWatch(t *testing.T) {
	tc := newTestTCPCluster(t, 2, 2, 1, 1, 0, nil)
	addr := tc.nodes["n1"].addr
	a := cluster.Attribution{AccountID: uuid.New(), FunctionID: uuid.New(), AppID: uuid.New()}
	w, err := tc.adminClient.WatchLatency(t.Context(), addr, cluster.LatencyWatch{Tenant: a.AccountID.String(), FunctionID: a.FunctionID.String(), Duration: time.Minute})
	require.NoError(t, err)
	require.Equal(t, 2, w.Nodes)
	require.Empty(t, w.NodeErrors)
	for i := range 6 {
		if i == 5 {
			a.FunctionID = uuid.New()
		}
		_, err = tc.storeClient.RecordExists(cluster.WithAttribution(t.Context(), a), ulid.Make())
		require.NoError(t, err)
	}
	got, err := tc.adminClient.InspectTenant(t.Context(), addr, admin.TenantRequest{Tenant: w.Tenant, WatchID: w.ID})
	require.NoError(t, err)
	require.False(t, got.Snapshot.LatencyPartial)
	require.Len(t, got.Snapshot.Latency, 1)
	row := got.Snapshot.Latency[0]
	require.Equal(t, w.FunctionID, row.FunctionID)
	require.Equal(t, "exists", row.Op)
	require.EqualValues(t, 5, row.Histogram.Count)
	require.Equal(t, w.ID, row.WatchID)
	require.EqualValues(t, 6, got.Summary.TotalOps)
	ranked, err := tc.adminClient.TopK(t.Context(), addr, admin.TopKRequest{Tenant: w.Tenant, LatencyGroup: "function"})
	require.NoError(t, err)
	require.Len(t, ranked.Snapshot.Slowest, 2)
	counts := make(map[string]uint64)
	for _, row := range ranked.Snapshot.Slowest {
		counts[row.FunctionID] = row.Histogram.Count
	}
	require.Equal(t, map[string]uint64{w.FunctionID: 5, a.FunctionID.String(): 1}, counts)
	ranked, err = tc.adminClient.TopK(t.Context(), addr, admin.TopKRequest{Tenant: w.Tenant, LatencyGroup: "app"})
	require.NoError(t, err)
	require.Len(t, ranked.Snapshot.Slowest, 1)
	require.Equal(t, a.AppID.String(), ranked.Snapshot.Slowest[0].AppID)
	require.EqualValues(t, 6, ranked.Snapshot.Slowest[0].Histogram.Count)
}
