package clusterfx

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func fetchDebugJSON[T any](t *testing.T, baseURL, path string) (int, T) {
	t.Helper()
	resp, err := http.Get(baseURL + path)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, "application/json", resp.Header.Get("Content-Type"), "path %s must return application/json", path)
	var out T
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out), "decode %s", path)
	return resp.StatusCode, out
}

func makeDebugKVKey(t *testing.T, tenantName, ns, name string) (kvstore.Key, string) {
	t.Helper()
	var tb [32]byte
	copy(tb[:], tenantName)
	k, err := kvstore.NewKey(tb, kvstore.KindValue, ns, name)
	require.NoError(t, err)
	return k, topk.FormatTenantBytes(tb)
}

func TestDebugHTTPEndpoints(t *testing.T) {
	cfg := Config{
		NodeID:            "debug-node-1",
		AZ:                "az-a",
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          reserveTCPAddr(t),
		HTTPAddr:          "127.0.0.1:0",
		DataDir:           t.TempDir(),
		ShardCount:        2,
		IdemShardCount:    1,
		KVShardCount:      2,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		Observability: ObservabilityConfig{
			Pprof:          true,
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

	// Before Start, every /debug/* endpoint handles nil node/coord cleanly without panics.
	h := s.Handler()
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/debug/status", http.StatusServiceUnavailable},
		{"/debug/raft", http.StatusServiceUnavailable},
		{"/debug/reports", http.StatusServiceUnavailable},
		{"/debug/shards", http.StatusServiceUnavailable},
		{"/debug/shard?id=1", http.StatusServiceUnavailable},
		{"/debug/shard", http.StatusBadRequest},
		{"/debug/table", http.StatusServiceUnavailable},
		{"/debug/topk", http.StatusServiceUnavailable},
		{"/debug/tenant?tenant=t1", http.StatusServiceUnavailable},
		{"/debug/tenant", http.StatusBadRequest},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		require.Equal(t, tc.want, rec.Code, "unstarted GET %s", tc.path)
		require.Equal(t, "application/json", rec.Header().Get("Content-Type"), "unstarted GET %s", tc.path)
		var errBody debugErrorResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&errBody), "unstarted GET %s", tc.path)
		require.NotEmpty(t, errBody.Error, "unstarted GET %s", tc.path)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, s.Start(ctx))
	t.Cleanup(func() {
		s.CutDrain()
		_ = s.Stop(context.Background())
	})
	require.NoError(t, s.WaitReady(ctx))

	baseURL := "http://" + s.HTTPAddr()

	// Exercise KV and Idem traffic so /debug/topk and /debug/tenant have real data.
	clTr := s.ClientTransport()
	defer func() { _ = clTr.Close() }()
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport: clTr,
		Seeds:     []string{s.AdvertiseAddr()},
	})
	require.NoError(t, err)
	tbl, err := client.RefreshTable(ctx)
	require.NoError(t, err)
	require.Len(t, tbl.Shards, 5)

	keyA, tenantA := makeDebugKVKey(t, "tenant-alpha", "ns-a", "hot-key-1")
	keyB, tenantB := makeDebugKVKey(t, "tenant-beta", "ns-b", "other-key")
	payloadA := make([]byte, 512)
	for i := range 6 {
		payloadA[0] = byte(i)
		_, err = client.KVSet(ctx, kvstore.SetReq{
			Key:   keyA,
			Value: payloadA,
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}
	for range 3 {
		_, gotVal, err := client.KVGet(ctx, keyA)
		require.NoError(t, err)
		require.Len(t, gotVal, len(payloadA))
	}
	_, err = client.KVSet(ctx, kvstore.SetReq{
		Key:   keyB,
		Value: []byte("small"),
		TTL:   time.Hour,
	})
	require.NoError(t, err)

	// 1. GET /debug/status
	code, statusResp := fetchDebugJSON[DebugStatusResponse](t, baseURL, "/debug/status")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "debug-node-1", statusResp.NodeID)
	require.Equal(t, "az-a", statusResp.AZ)
	require.True(t, statusResp.Voter)
	require.False(t, statusResp.Closed)
	require.Equal(t, 5, statusResp.TotalShards)
	require.Equal(t, 5, statusResp.MountedShards)
	require.Equal(t, 5, statusResp.OpenPrimaries)
	require.Equal(t, 2, statusResp.PrimariesByKind["run"])
	require.Equal(t, 1, statusResp.PrimariesByKind["idem"])
	require.Equal(t, 2, statusResp.PrimariesByKind["kv"])
	require.NotNil(t, statusResp.Raft)
	require.True(t, statusResp.Raft.IsLeader)
	require.Equal(t, "debug-node-1", statusResp.Raft.LeaderID)
	require.GreaterOrEqual(t, statusResp.Raft.Term, uint64(1))
	require.Equal(t, 1, statusResp.Raft.Voters)
	require.NotNil(t, statusResp.Controller)
	require.GreaterOrEqual(t, statusResp.Controller.StepsTotal, uint64(1))

	// 2. GET /debug/raft
	code, raftResp := fetchDebugJSON[DebugRaftResponse](t, baseURL, "/debug/raft")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "debug-node-1", raftResp.NodeID)
	require.True(t, raftResp.IsLeader)
	require.Equal(t, "debug-node-1", raftResp.LeaderID)
	require.GreaterOrEqual(t, raftResp.Term, uint64(1))
	require.Equal(t, 1, raftResp.Voters)
	require.Len(t, raftResp.Members, 1)
	require.Equal(t, s.RaftCoordinator().RaftID(), raftResp.Members[0].ID)

	// 3. GET /debug/reports (without and with ?discover=1 / ?discover=true)
	code, reportsResp := fetchDebugJSON[DebugReportsResponse](t, baseURL, "/debug/reports")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "debug-node-1", reportsResp.NodeID)
	require.True(t, reportsResp.IsLeader)
	require.Nil(t, reportsResp.Discovery)
	require.Len(t, reportsResp.Nodes, 1)
	require.Equal(t, "debug-node-1", reportsResp.Nodes[0].NodeID)

	for _, param := range []string{"1", "true"} {
		code, discResp := fetchDebugJSON[DebugReportsResponse](t, baseURL, "/debug/reports?discover="+param)
		require.Equal(t, http.StatusOK, code, "discover=%s", param)
		require.NotNil(t, discResp.Discovery, "discover=%s", param)
		require.False(t, discResp.Discovery.Configured, "discover=%s", param)
	}

	// 4. GET /debug/shards
	wc := s.Node().WALCoordinator()
	require.NoError(t, wc.WAL().SealActiveSegment())
	_, err = wc.Reclaim(0)
	require.NoError(t, err)
	blocker := wc.WAL().ReclaimBlockedBy()
	require.Equal(t, "floor", blocker.Reason)
	code, shardsResp := fetchDebugJSON[DebugShardsResponse](t, baseURL, "/debug/shards")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "debug-node-1", shardsResp.NodeID)
	require.Equal(t, tbl.Version, shardsResp.TableVersion)
	require.Equal(t, blocker, shardsResp.ReclaimBlockedBy)
	for _, sd := range shardsResp.Shards {
		safe, _ := wc.EffectiveSafeLSN(sd.ShardID)
		require.Equal(t, safe, sd.WALCoordSafeLSN)
	}
	require.Len(t, shardsResp.Shards, 5)
	for i := 1; i < len(shardsResp.Shards); i++ {
		require.Less(t, shardsResp.Shards[i-1].ShardID, shardsResp.Shards[i].ShardID)
	}

	// 5. GET /debug/shard?id=<n> (valid, missing, invalid, 404)
	validShardID := shardsResp.Shards[0].ShardID
	code, shardResp := fetchDebugJSON[cluster.ShardDebug](t, baseURL, fmt.Sprintf("/debug/shard?id=%d", validShardID))
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, validShardID, shardResp.ShardID)
	require.True(t, shardResp.Open)
	require.Equal(t, "primary", shardResp.Role)

	for _, badPath := range []string{
		"/debug/shard",
		"/debug/shard?id=",
		"/debug/shard?id=abc",
		"/debug/shard?id=-1",
		"/debug/shard?id=4294967296",
	} {
		code, errResp := fetchDebugJSON[debugErrorResponse](t, baseURL, badPath)
		require.Equal(t, http.StatusBadRequest, code, badPath)
		require.NotEmpty(t, errResp.Error, badPath)
	}

	code, errResp := fetchDebugJSON[debugErrorResponse](t, baseURL, "/debug/shard?id=999999")
	require.Equal(t, http.StatusNotFound, code)
	require.NotEmpty(t, errResp.Error)

	// 6. GET /debug/table
	code, tableResp := fetchDebugJSON[cluster.Table](t, baseURL, "/debug/table")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, tbl.Version, tableResp.Version)
	require.Len(t, tableResp.Shards, 5)
	require.Contains(t, tableResp.Nodes, "debug-node-1")

	// 7. GET /debug/topk (unfiltered, filtered by kind/tenant/shard/top, and error cases)
	code, topkAll := fetchDebugJSON[DebugTopKResponse](t, baseURL, "/debug/topk")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "debug-node-1", topkAll.NodeID)
	require.Equal(t, 5, topkAll.ShardsIncluded)
	require.GreaterOrEqual(t, topkAll.Snapshot.TotalOps, int64(10))

	ids := cluster.Attribution{AccountID: uuid.New(), FunctionID: uuid.New(), AppID: uuid.New()}
	_, err = client.RecordExists(cluster.WithAttribution(ctx, ids), ulid.Make())
	require.NoError(t, err)
	code, runs := fetchDebugJSON[DebugTopKResponse](t, baseURL, "/debug/topk?kind=run&function_id="+ids.FunctionID.String()+"&app_id="+uuid.NewString())
	require.Equal(t, http.StatusOK, code)
	require.Len(t, runs.Snapshot.TopFunctionsByOps, 1)
	require.Equal(t, ids.FunctionID.String(), runs.Snapshot.TopFunctionsByOps[0].FunctionID)
	require.Empty(t, runs.Snapshot.TopAppsByOps)
	code, account := fetchDebugJSON[DebugTenantResponse](t, baseURL, "/debug/tenant?kind=run&tenant="+ids.AccountID.String()+"&function_id="+uuid.NewString())
	require.Equal(t, http.StatusOK, code)
	require.Empty(t, account.Snapshot.TopFunctionsByOps)
	require.Len(t, account.Snapshot.TopAppsByOps, 1)
	require.Equal(t, ids.AppID.String(), account.Snapshot.TopAppsByOps[0].AppID)
	require.Equal(t, int64(1), account.Summary.Ops)

	code, topkKV := fetchDebugJSON[DebugTopKResponse](t, baseURL, "/debug/topk?kind=kv&top=5")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, 2, topkKV.ShardsIncluded)
	require.GreaterOrEqual(t, len(topkKV.Snapshot.TopTenantsByOps), 2)

	code, topkTenantA := fetchDebugJSON[DebugTopKResponse](t, baseURL, "/debug/topk?kind=kv&tenant="+url.QueryEscape(tenantA)+"&top=500")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, topkTenantA.Snapshot.TopTenantsByOps, 1)
	require.Equal(t, tenantA, topkTenantA.Snapshot.TopTenantsByOps[0].Tenant)
	require.Equal(t, int64(9), topkTenantA.Snapshot.TopTenantsByOps[0].EstOps)

	srA, ok := tbl.RouteKVKey(keyA)
	require.True(t, ok)
	code, topkShard := fetchDebugJSON[DebugTopKResponse](t, baseURL, fmt.Sprintf("/debug/topk?shard=%d&tenant=%s", srA.ShardID, url.QueryEscape(tenantA)))
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, 1, topkShard.ShardsIncluded)
	require.Len(t, topkShard.Snapshot.TopTenantsByOps, 1)
	require.Equal(t, tenantA, topkShard.Snapshot.TopTenantsByOps[0].Tenant)

	for _, badTopK := range []string{
		"/debug/topk?top=0",
		"/debug/topk?top=-3",
		"/debug/topk?top=notanint",
		"/debug/topk?shard=-2",
		"/debug/topk?shard=abc",
		"/debug/topk?kind=invalid",
	} {
		code, errResp = fetchDebugJSON[debugErrorResponse](t, baseURL, badTopK)
		require.Equal(t, http.StatusBadRequest, code, badTopK)
		require.NotEmpty(t, errResp.Error, badTopK)
	}

	code, errResp = fetchDebugJSON[debugErrorResponse](t, baseURL, "/debug/topk?shard=999999")
	require.Equal(t, http.StatusNotFound, code)
	require.NotEmpty(t, errResp.Error)

	// 8. GET /debug/tenant (valid, filtered, missing tenant, bad params)
	code, tenantResp := fetchDebugJSON[DebugTenantResponse](t, baseURL, "/debug/tenant?tenant="+url.QueryEscape(tenantA)+"&kind=kv&top=10")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "debug-node-1", tenantResp.NodeID)
	require.Equal(t, tenantA, tenantResp.Tenant)
	require.Equal(t, 2, tenantResp.ShardsIncluded)
	require.Equal(t, int64(9), tenantResp.Summary.Ops)
	require.GreaterOrEqual(t, tenantResp.Summary.WriteBytes, int64(6*len(payloadA)))
	require.GreaterOrEqual(t, tenantResp.Summary.ReadBytes, int64(3*len(payloadA)))
	require.Equal(t, int64(0), tenantResp.Summary.Errors)
	require.NotEmpty(t, tenantResp.Summary.HotKeys)
	require.Equal(t, "hot-key-1", tenantResp.Summary.HotKeys[0].Key)
	require.Equal(t, tenantA, tenantResp.Summary.HotKeys[0].Tenant)
	require.Len(t, tenantResp.Snapshot.TopTenantsByOps, 1)
	require.NotEqual(t, tenantB, tenantResp.Snapshot.TopTenantsByOps[0].Tenant)
	require.Empty(t, tenantResp.Snapshot.Latency)
	code, timed := fetchDebugJSON[DebugTenantResponse](t, baseURL, "/debug/tenant?latency=true&tenant="+url.QueryEscape(tenantA)+"&kind=kv")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, timed.Snapshot.Latency, 2)
	var samples uint64
	for _, e := range timed.Snapshot.Latency {
		require.Equal(t, tenantA, e.Tenant)
		samples += e.Histogram.Count
	}
	require.EqualValues(t, 9, samples)

	for _, badTenant := range []string{
		"/debug/tenant",
		"/debug/tenant?tenant=",
		"/debug/tenant?tenant=%20%20",
		"/debug/tenant?tenant=abc&kind=bogus",
		"/debug/tenant?tenant=abc&top=0",
	} {
		code, errResp = fetchDebugJSON[debugErrorResponse](t, baseURL, badTenant)
		require.Equal(t, http.StatusBadRequest, code, badTenant)
		require.NotEmpty(t, errResp.Error, badTenant)
	}

	// 9. Method enforcement (405 Method Not Allowed with application/json) on every /debug/* endpoint.
	debugPaths := []string{
		"/debug/status",
		"/debug/raft",
		"/debug/reports",
		"/debug/shards",
		fmt.Sprintf("/debug/shard?id=%d", validShardID),
		"/debug/table",
		"/debug/topk",
		"/debug/tenant?tenant=" + url.QueryEscape(tenantA),
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		for _, p := range debugPaths {
			req, reqErr := http.NewRequest(method, baseURL+p, nil)
			require.NoError(t, reqErr)
			resp, doErr := http.DefaultClient.Do(req)
			require.NoError(t, doErr)
			require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode, "%s %s", method, p)
			require.Equal(t, http.MethodGet, resp.Header.Get("Allow"), "%s %s", method, p)
			require.Equal(t, "application/json", resp.Header.Get("Content-Type"), "%s %s", method, p)
			var body debugErrorResponse
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&body), "%s %s", method, p)
			require.NoError(t, resp.Body.Close())
			require.NotEmpty(t, body.Error, "%s %s", method, p)
		}
	}
}

func TestDebugHTTPNonVoterNodeWithoutRaftCoord(t *testing.T) {
	voterRPC := reserveTCPAddr(t)
	voterRaft := reserveTCPAddr(t)

	voter, err := New(Config{
		NodeID:            "debug-voter",
		Admission:         AdmissionConfig{DisableDiskAdmission: true},
		AZ:                "az-a",
		BindAddr:          voterRPC,
		AdvertiseAddr:     voterRPC,
		RaftAddr:          voterRaft,
		HTTPAddr:          "127.0.0.1:0",
		DataDir:           t.TempDir(),
		ShardCount:        2,
		IdemShardCount:    1,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		Observability: ObservabilityConfig{
			Metrics:        MetricsNone,
			TopKSampleRate: 1,
		},
		Tuning: TuningConfig{
			ReportInterval: 50 * time.Millisecond,
			StepInterval:   100 * time.Millisecond,
			EngineOpts:     testEngineOpts(),
			TuneRaft:       fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	})
	require.NoError(t, err)

	nonVoter, err := New(Config{
		NodeID:    "debug-nonvoter",
		Admission: AdmissionConfig{DisableDiskAdmission: true},
		AZ:        "az-b",
		BindAddr:  "127.0.0.1:0",
		HTTPAddr:  "127.0.0.1:0",
		Seeds:     []string{voterRPC},
		DataDir:   t.TempDir(),
		KeyTTL:    24 * time.Hour,
		Observability: ObservabilityConfig{
			Metrics: MetricsNone,
		},
		Tuning: TuningConfig{
			ReportInterval: 50 * time.Millisecond,
			EngineOpts:     testEngineOpts(),
		},
		Logger: logger.VoidLogger(),
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	t.Cleanup(func() {
		nonVoter.CutDrain()
		voter.CutDrain()
		_ = nonVoter.Stop(context.Background())
		_ = voter.Stop(context.Background())
	})

	require.NoError(t, voter.Start(ctx))
	require.NoError(t, voter.WaitReady(ctx))
	require.NoError(t, nonVoter.Start(ctx))
	require.NoError(t, nonVoter.WaitReady(ctx))

	nvURL := "http://" + nonVoter.HTTPAddr()

	// /debug/status succeeds without Raft summary on a non-voter node.
	code, st := fetchDebugJSON[DebugStatusResponse](t, nvURL, "/debug/status")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "debug-nonvoter", st.NodeID)
	require.False(t, st.Voter)
	require.Nil(t, st.Raft)

	// /debug/raft and /debug/reports return 503 cleanly when RaftCoordinator is nil.
	code, errResp := fetchDebugJSON[debugErrorResponse](t, nvURL, "/debug/raft")
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.NotEmpty(t, errResp.Error)

	code, errResp = fetchDebugJSON[debugErrorResponse](t, nvURL, "/debug/reports")
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.NotEmpty(t, errResp.Error)

	// /debug/table and /debug/shards still work via RemoteCoordinator.
	code, tbl := fetchDebugJSON[cluster.Table](t, nvURL, "/debug/table")
	require.Equal(t, http.StatusOK, code)
	require.GreaterOrEqual(t, tbl.Version, uint64(1))
	require.Contains(t, tbl.Nodes, "debug-nonvoter")

	code, shards := fetchDebugJSON[DebugShardsResponse](t, nvURL, "/debug/shards")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "debug-nonvoter", shards.NodeID)
	require.NotNil(t, shards.Shards)
}

func TestDebugHTTPAuthAndDisable(t *testing.T) {
	const (
		primaryToken = "debug-primary-token-secret"
		rotatedToken = "debug-rotated-token-secret"
		debugToken   = "debug-dedicated-token-secret"
	)

	pprofPositivePaths := []string{
		"/debug/pprof/",
		"/debug/pprof/cmdline",
		"/debug/pprof/symbol",
		"/debug/pprof/heap",
		"/debug/pprof/goroutine",
		"/debug/pprof/mutex",
		"/debug/pprof/block",
	}
	pprofNegativePaths := append(
		append([]string(nil), pprofPositivePaths...),
		"/debug/pprof/profile",
		"/debug/pprof/trace",
	)

	t.Run("plain_http_with_cluster_auth_fails_closed_without_debug_token", func(t *testing.T) {
		s, err := New(Config{
			NodeID:            "debug-auth-plain",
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
			Security: SecurityConfig{
				AuthToken:          primaryToken,
				AcceptedAuthTokens: []string{rotatedToken},
			},
			Observability: ObservabilityConfig{
				Pprof:          true,
				Metrics:        MetricsPrometheus,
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
		})
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		require.NoError(t, s.Start(ctx))
		t.Cleanup(func() {
			s.CutDrain()
			_ = s.Stop(context.Background())
		})
		require.NoError(t, s.WaitReady(ctx))

		tbl := s.Coordinator().Table()
		require.NotNil(t, tbl)
		require.NotEmpty(t, tbl.KVShardIDs)
		validShardID := tbl.KVShardIDs[0]

		debugPaths := []string{
			"/debug/status",
			"/debug/raft",
			"/debug/reports",
			"/debug/shards",
			fmt.Sprintf("/debug/shard?id=%d", validShardID),
			"/debug/table",
			"/debug/topk",
			"/debug/tenant?tenant=t1",
		}
		protectedPaths := append(append([]string(nil), debugPaths...), pprofNegativePaths...)

		// Non-loopback plain HTTP fails closed with 403 Forbidden, even with the valid cluster AuthToken.
		h := s.Handler()
		for _, p := range protectedPaths {
			req := httptest.NewRequest(http.MethodGet, p, nil)
			req.RemoteAddr = "10.0.0.5:41234"
			req.Header.Set("Authorization", "Bearer "+primaryToken)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			require.Equal(t, http.StatusForbidden, rec.Code, "non-loopback GET %s", p)
			require.Equal(t, "application/json", rec.Header().Get("Content-Type"), "non-loopback GET %s", p)
			var body debugErrorResponse
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&body), "non-loopback GET %s", p)
			require.Contains(t, body.Error, "--debug-auth-token-file", "non-loopback GET %s", p)
		}

		// Probes and Prometheus scrapes remain reachable without auth even from non-loopback.
		for _, probePath := range []string{"/health", "/ready", "/metrics"} {
			req := httptest.NewRequest(http.MethodGet, probePath, nil)
			req.RemoteAddr = "10.0.0.5:41234"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, "non-loopback GET %s", probePath)
		}

		baseURL := "http://" + s.HTTPAddr()
		doReq := func(path string, headers map[string]string) *http.Response {
			t.Helper()
			req, reqErr := http.NewRequest(http.MethodGet, baseURL+path, nil)
			require.NoError(t, reqErr)
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			resp, doErr := http.DefaultClient.Do(req)
			require.NoError(t, doErr)
			return resp
		}

		// Loopback plain HTTP also fails closed uniformly (no unauthenticated bypass,
		// no wrong-token bypass, and no cluster-token oracle) when DebugAuthToken is unset.
		for _, tc := range []struct {
			name    string
			headers map[string]string
		}{
			{name: "no-header", headers: nil},
			{name: "wrong-bearer", headers: map[string]string{"Authorization": "Bearer wrong-token"}},
			{name: "non-bearer-scheme", headers: map[string]string{"Authorization": "Basic dGVzdDp0ZXN0"}},
			{name: "bearer-primary", headers: map[string]string{"Authorization": "Bearer " + primaryToken}},
			{name: "bearer-rotated", headers: map[string]string{"Authorization": "Bearer " + rotatedToken}},
			{name: "custom-primary", headers: map[string]string{"X-Statestore-Auth-Token": primaryToken}},
			{name: "custom-rotated", headers: map[string]string{"X-Statestore-Auth-Token": rotatedToken}},
		} {
			for _, p := range protectedPaths {
				resp := doReq(p, tc.headers)
				require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s plain-HTTP loopback GET %s", tc.name, p)
				require.Equal(t, "application/json", resp.Header.Get("Content-Type"), "%s plain-HTTP loopback GET %s", tc.name, p)
				var body debugErrorResponse
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&body), "%s plain-HTTP loopback GET %s", tc.name, p)
				require.NoError(t, resp.Body.Close())
				require.Contains(t, body.Error, "--debug-auth-token-file", "%s plain-HTTP loopback GET %s", tc.name, p)
			}
		}
	})

	t.Run("plain_http_with_debug_auth_token_requires_loopback_and_debug_token", func(t *testing.T) {
		s, err := New(Config{
			NodeID:            "debug-token-plain",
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
			Security: SecurityConfig{
				AuthToken:      primaryToken,
				DebugAuthToken: debugToken,
			},
			Observability: ObservabilityConfig{
				Pprof:          true,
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
		})
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		require.NoError(t, s.Start(ctx))
		t.Cleanup(func() {
			s.CutDrain()
			_ = s.Stop(context.Background())
		})
		require.NoError(t, s.WaitReady(ctx))

		// Non-loopback with DebugAuthToken over plain HTTP is still 403.
		h := s.Handler()
		req := httptest.NewRequest(http.MethodGet, "/debug/status", nil)
		req.RemoteAddr = "10.0.0.9:50000"
		req.Header.Set("Authorization", "Bearer "+debugToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code)
		var forbiddenBody debugErrorResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&forbiddenBody))
		require.Contains(t, forbiddenBody.Error, "loopback-only")
		require.Contains(t, forbiddenBody.Error, "--debug-auth-token-file")

		baseURL := "http://" + s.HTTPAddr()
		doReq := func(path string, headers map[string]string) *http.Response {
			t.Helper()
			r, reqErr := http.NewRequest(http.MethodGet, baseURL+path, nil)
			require.NoError(t, reqErr)
			for k, v := range headers {
				r.Header.Set(k, v)
			}
			resp, doErr := http.DefaultClient.Do(r)
			require.NoError(t, doErr)
			return resp
		}

		// Missing token, wrong token, or cluster AuthToken on loopback -> 401.
		for _, tc := range []struct {
			name    string
			headers map[string]string
		}{
			{name: "no-header", headers: nil},
			{name: "cluster-token-bearer", headers: map[string]string{"Authorization": "Bearer " + primaryToken}},
			{name: "cluster-token-custom", headers: map[string]string{"X-Statestore-Auth-Token": primaryToken}},
			{name: "wrong-bearer", headers: map[string]string{"Authorization": "Bearer wrong"}},
			{name: "non-bearer-scheme", headers: map[string]string{"Authorization": "Basic dGVzdDp0ZXN0"}},
		} {
			resp := doReq("/debug/status", tc.headers)
			require.Equal(t, http.StatusUnauthorized, resp.StatusCode, tc.name)
			require.Equal(t, "Bearer", resp.Header.Get("WWW-Authenticate"), tc.name)
			require.NoError(t, resp.Body.Close())
		}

		// Valid DebugAuthToken on loopback succeeds via Bearer and custom header.
		for _, headers := range []map[string]string{
			{"Authorization": "Bearer " + debugToken},
			{"X-Statestore-Auth-Token": debugToken},
		} {
			resp := doReq("/debug/status", headers)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NoError(t, resp.Body.Close())

			resp = doReq("/debug/pprof/", headers)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
		}
	})

	t.Run("https_server_tls_accepts_auth_tokens", func(t *testing.T) {
		caPEM, certPEM, keyPEM := generateTestPKI(t, "statestore-http")
		serverTLS, clientTLS, err := tcp.PeerTLSFromPEM(certPEM, keyPEM, caPEM, "statestore-http")
		require.NoError(t, err)

		s, err := New(Config{
			NodeID:            "debug-auth-https",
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
			Security: SecurityConfig{
				AuthToken:          primaryToken,
				AcceptedAuthTokens: []string{rotatedToken},
				HTTPServerTLS:      serverTLS,
			},
			Observability: ObservabilityConfig{
				Pprof:          true,
				Metrics:        MetricsPrometheus,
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
		})
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		require.NoError(t, s.Start(ctx))
		t.Cleanup(func() {
			s.CutDrain()
			_ = s.Stop(context.Background())
		})
		require.NoError(t, s.WaitReady(ctx))

		httpsClient := &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: clientTLS,
			},
		}
		baseURL := "https://" + s.HTTPAddr()
		tbl := s.Coordinator().Table()
		require.NotNil(t, tbl)
		validShardID := tbl.KVShardIDs[0]

		debugPaths := []string{
			"/debug/status",
			"/debug/raft",
			"/debug/reports",
			"/debug/shards",
			fmt.Sprintf("/debug/shard?id=%d", validShardID),
			"/debug/table",
			"/debug/topk",
			"/debug/tenant?tenant=t1",
		}
		protectedPaths := append(append([]string(nil), debugPaths...), pprofNegativePaths...)

		doHTTPS := func(path string, headers map[string]string) *http.Response {
			t.Helper()
			req, reqErr := http.NewRequest(http.MethodGet, baseURL+path, nil)
			require.NoError(t, reqErr)
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			resp, doErr := httpsClient.Do(req)
			require.NoError(t, doErr)
			return resp
		}

		// Probes remain open without auth over HTTPS.
		for _, probePath := range []string{"/health", "/ready", "/metrics"} {
			resp := doHTTPS(probePath, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, "HTTPS GET %s", probePath)
			require.NoError(t, resp.Body.Close())
		}

		// Missing/wrong token returns 401 Unauthorized over HTTPS.
		for _, tc := range []struct {
			name    string
			headers map[string]string
		}{
			{name: "no-header", headers: nil},
			{name: "wrong-bearer", headers: map[string]string{"Authorization": "Bearer wrong-secret"}},
			{name: "empty-bearer", headers: map[string]string{"Authorization": "Bearer   "}},
			{name: "non-bearer-scheme", headers: map[string]string{"Authorization": "Basic dGVzdDp0ZXN0"}},
			{name: "wrong-custom-header", headers: map[string]string{"X-Statestore-Auth-Token": "wrong-secret"}},
		} {
			for _, p := range protectedPaths {
				resp := doHTTPS(p, tc.headers)
				require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s HTTPS GET %s", tc.name, p)
				require.Equal(t, "Bearer", resp.Header.Get("WWW-Authenticate"), "%s HTTPS GET %s", tc.name, p)
				require.Equal(t, "application/json", resp.Header.Get("Content-Type"), "%s HTTPS GET %s", tc.name, p)
				var body debugErrorResponse
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&body), "%s HTTPS GET %s", tc.name, p)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, "unauthorized", body.Error, "%s HTTPS GET %s", tc.name, p)
			}
		}

		// Valid primary and rotated tokens succeed over HTTPS.
		for _, tc := range []struct {
			name    string
			headers map[string]string
		}{
			{name: "bearer-primary", headers: map[string]string{"Authorization": "Bearer " + primaryToken}},
			{name: "bearer-rotated", headers: map[string]string{"Authorization": "Bearer " + rotatedToken}},
			{name: "custom-primary", headers: map[string]string{"X-Statestore-Auth-Token": primaryToken}},
			{name: "custom-rotated", headers: map[string]string{"X-Statestore-Auth-Token": rotatedToken}},
		} {
			for _, p := range debugPaths {
				resp := doHTTPS(p, tc.headers)
				require.Equal(t, http.StatusOK, resp.StatusCode, "%s HTTPS GET %s", tc.name, p)
				require.Equal(t, "application/json", resp.Header.Get("Content-Type"), "%s HTTPS GET %s", tc.name, p)
				require.NoError(t, resp.Body.Close())
			}
			for _, p := range pprofPositivePaths {
				resp := doHTTPS(p, tc.headers)
				require.Equal(t, http.StatusOK, resp.StatusCode, "%s HTTPS GET %s", tc.name, p)
				require.NoError(t, resp.Body.Close())
			}
		}
	})

	t.Run("config_validate_rejects_debug_token_matching_cluster_tokens", func(t *testing.T) {
		baseCfg := func() Config {
			return Config{
				NodeID:         "debug-validate-node",
				BindAddr:       "127.0.0.1:0",
				RaftAddr:       "127.0.0.1:0",
				DataDir:        t.TempDir(),
				ShardCount:     1,
				IdemShardCount: 1,
				KeyTTL:         24 * time.Hour,
				Security: SecurityConfig{
					AuthToken:          primaryToken,
					AcceptedAuthTokens: []string{rotatedToken},
				},
			}
		}

		// DebugAuthToken equal to primary AuthToken must be rejected.
		cfg := baseCfg()
		cfg.Security.DebugAuthToken = primaryToken
		require.ErrorContains(t, cfg.Validate(), "DebugAuthToken")

		// DebugAuthToken equal to an AcceptedAuthTokens entry must be rejected.
		cfg = baseCfg()
		cfg.Security.DebugAuthToken = rotatedToken
		require.ErrorContains(t, cfg.Validate(), "DebugAuthToken")

		// Distinct DebugAuthToken succeeds.
		cfg = baseCfg()
		cfg.Security.DebugAuthToken = debugToken
		require.NoError(t, cfg.Validate())

		// DebugAuthToken alone (without AuthToken) succeeds.
		cfg = baseCfg()
		cfg.Security.AuthToken = ""
		cfg.Security.AcceptedAuthTokens = nil
		cfg.Security.DebugAuthToken = debugToken
		require.NoError(t, cfg.Validate())

		// Defense-in-depth: requireDebugAccess itself refuses overlapping cluster
		// and debug digests over plain HTTP loopback.
		clusterDigests := clusternet.PasswordDigests(primaryToken, []string{rotatedToken})
		overlappingDebugDigests := clusternet.PasswordDigests(primaryToken, nil)
		called := false
		guarded := requireDebugAccess(clusterDigests, overlappingDebugDigests, func(w http.ResponseWriter, _ *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		})
		req := httptest.NewRequest(http.MethodGet, "/debug/status", nil)
		req.RemoteAddr = "127.0.0.1:50000"
		req.Header.Set("Authorization", "Bearer "+primaryToken)
		rec := httptest.NewRecorder()
		guarded(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.False(t, called)
	})

	// DisableDebugHTTP suppresses all /debug/* handlers while keeping /health and /ready.
	disabledStore, err := New(Config{
		NodeID:         "debug-disabled-node",
		BindAddr:       "127.0.0.1:0",
		RaftAddr:       reserveTCPAddr(t),
		HTTPAddr:       "127.0.0.1:0",
		DataDir:        t.TempDir(),
		ShardCount:     1,
		IdemShardCount: 1,
		KeyTTL:         24 * time.Hour,
		Observability: ObservabilityConfig{
			DisableDebugHTTP: true,
			Metrics:          MetricsNone,
		},
		Logger: logger.VoidLogger(),
	})
	require.NoError(t, err)
	disabledHandler := disabledStore.Handler()
	for _, p := range []string{"/debug/status", "/debug/raft", "/debug/reports", "/debug/shards", "/debug/shard?id=1", "/debug/table", "/debug/topk", "/debug/tenant?tenant=t1"} {
		rec := httptest.NewRecorder()
		disabledHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		require.Equal(t, http.StatusNotFound, rec.Code, "DisableDebugHTTP GET %s", p)
	}
	healthRec := httptest.NewRecorder()
	disabledHandler.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusOK, healthRec.Code)
}

func TestEnablePprofContentionProfiles(t *testing.T) {
	prev := runtime.SetMutexProfileFraction(-1)
	defer func() {
		runtime.SetMutexProfileFraction(prev)
		runtime.SetBlockProfileRate(0)
	}()

	runtime.SetMutexProfileFraction(0)
	restore := enablePprofContentionProfiles()
	require.Equal(t, DefaultPprofMutexProfileFraction, runtime.SetMutexProfileFraction(-1))
	restore()
	require.Equal(t, 0, runtime.SetMutexProfileFraction(-1))
}
