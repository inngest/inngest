package clusterfx

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/stretchr/testify/require"
)

func TestAdminServerWiredOverTCP(t *testing.T) {
	cfg := Config{
		NodeID:            "admin-wire-node-1",
		AZ:                "az-a",
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          reserveTCPAddr(t),
		HTTPAddr:          "127.0.0.1:0",
		DataDir:           t.TempDir(),
		ShardCount:        1,
		IdemShardCount:    1,
		KVShardCount:      1,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		Observability: ObservabilityConfig{
			Metrics:        MetricsNone,
			TopKSampleRate: 1,
		},
		Admission: AdmissionConfig{
			DisableDiskAdmission: true,
		},
		Tuning: TuningConfig{
			KVUseMemEngine: true,
			ReportInterval: 50 * time.Millisecond,
			StepInterval:   100 * time.Millisecond,
			EngineOpts:     testEngineOpts(),
			TuneRaft:       fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	}

	s, err := New(cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, s.Start(ctx))
	t.Cleanup(func() {
		s.CutDrain()
		_ = s.Stop(context.Background())
	})
	require.NoError(t, s.WaitReady(ctx))

	// Generate KV traffic so TopK and InspectTenant return live metrics.
	storeTr := s.ClientTransport()
	defer func() { _ = storeTr.Close() }()
	storeClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport: storeTr,
		Seeds:     []string{s.AdvertiseAddr()},
	})
	require.NoError(t, err)
	_, err = storeClient.RefreshTable(ctx)
	require.NoError(t, err)

	key, tenantID := makeDebugKVKey(t, "wire-tenant", "ns-1", "k1")
	for range 4 {
		_, err = storeClient.KVSet(ctx, kvstore.SetReq{
			Key:   key,
			Value: []byte("hello-admin-wire"),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}

	adminClient := admin.NewTCPClient(tcp.Config{}, s.AdvertiseAddr())
	defer func() { _ = adminClient.Close() }()

	// Status RPC over TCP.
	st, err := adminClient.Status(ctx, s.AdvertiseAddr())
	require.NoError(t, err)
	require.Equal(t, "admin-wire-node-1", st.Status.NodeID)
	require.Equal(t, "az-a", st.Status.AZ)
	require.True(t, st.Status.Voter)
	require.Equal(t, 3, st.Status.MountedShards)
	require.Equal(t, 3, st.Status.OpenPrimaries)
	require.Equal(t, "admin-wire-node-1", st.RaftLeader)
	require.NotZero(t, st.TableVersion)

	// TopK RPC over TCP.
	topkRes, err := adminClient.TopK(ctx, s.AdvertiseAddr(), admin.TopKRequest{
		TopN: 10,
		Kind: "kv",
	})
	require.NoError(t, err)
	require.Equal(t, 1, topkRes.Nodes)
	require.Equal(t, 1, topkRes.ShardsIncluded)
	require.GreaterOrEqual(t, topkRes.Snapshot.TotalOps, int64(4))

	// InspectTenant RPC over TCP.
	tenantRes, err := adminClient.InspectTenant(ctx, s.AdvertiseAddr(), admin.TenantRequest{
		Tenant: tenantID,
		TopN:   10,
	})
	require.NoError(t, err)
	require.Equal(t, tenantID, tenantRes.Tenant)
	require.GreaterOrEqual(t, tenantRes.Summary.TotalOps, int64(4))

	// Ready RPC agrees with HTTP /ready both when ready and while draining.
	httpCode, httpReady := fetchDebugJSON[HealthStatus](t, "http://"+s.HTTPAddr(), "/ready")
	require.Equal(t, http.StatusOK, httpCode)
	require.Equal(t, statusReady, httpReady.Status)

	rpcReady, err := adminClient.Ready(ctx, s.AdvertiseAddr())
	require.NoError(t, err)
	require.True(t, rpcReady.Ready)
	require.Equal(t, "admin-wire-node-1", rpcReady.NodeID)

	s.draining.Store(true)
	t.Cleanup(func() { s.draining.Store(false) })

	httpCode, httpReady = fetchDebugJSON[HealthStatus](t, "http://"+s.HTTPAddr(), "/ready")
	require.Equal(t, http.StatusServiceUnavailable, httpCode)
	require.Equal(t, statusNotReady, httpReady.Status)

	rpcReady, err = adminClient.Ready(ctx, s.AdvertiseAddr())
	require.NoError(t, err)
	require.False(t, rpcReady.Ready)
	require.Equal(t, httpReady.Reason, rpcReady.Reason)
}
