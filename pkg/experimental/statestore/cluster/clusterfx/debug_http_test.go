package clusterfx

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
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
		Pprof:             true,
		DataDir:           t.TempDir(),
		ShardCount:        2,
		IdemShardCount:    1,
		KVShardCount:      2,
		KVUseMemEngine:    true,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		ClaimTTL:          24 * time.Hour,
		ReportInterval:    50 * time.Millisecond,
		StepInterval:      100 * time.Millisecond,
		Metrics:              MetricsNone,
		DisableDiskAdmission: true,
		TopKSampleRate:       1,
		EngineOpts:           testEngineOpts(),
		TuneRaft:             fastTestRaft,
		Logger:               logger.VoidLogger(),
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
	code, shardsResp := fetchDebugJSON[DebugShardsResponse](t, baseURL, "/debug/shards")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "debug-node-1", shardsResp.NodeID)
	require.Equal(t, tbl.Version, shardsResp.TableVersion)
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
		ClaimTTL:          24 * time.Hour,
		ReportInterval:    50 * time.Millisecond,
		StepInterval:      100 * time.Millisecond,
		Metrics:           MetricsNone,
		TopKSampleRate:    1,
		EngineOpts:        testEngineOpts(),
		TuneRaft:          fastTestRaft,
		Logger:            logger.VoidLogger(),
	})
	require.NoError(t, err)

	nonVoter, err := New(Config{
		NodeID:         "debug-nonvoter",
		AZ:             "az-b",
		BindAddr:       "127.0.0.1:0",
		HTTPAddr:       "127.0.0.1:0",
		Seeds:          []string{voterRPC},
		DataDir:        t.TempDir(),
		KeyTTL:         24 * time.Hour,
		ClaimTTL:       24 * time.Hour,
		ReportInterval: 50 * time.Millisecond,
		Metrics:        MetricsNone,
		EngineOpts:     testEngineOpts(),
		Logger:         logger.VoidLogger(),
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
	)

	cfg := Config{
		NodeID:             "debug-auth-node",
		AZ:                 "az-a",
		BindAddr:           "127.0.0.1:0",
		RaftAddr:           reserveTCPAddr(t),
		HTTPAddr:           "127.0.0.1:0",
		Pprof:              true,
		DataDir:            t.TempDir(),
		ShardCount:         1,
		IdemShardCount:     1,
		KVShardCount:       1,
		KVUseMemEngine:     true,
		ReplicationFactor:  1,
		KeyTTL:             24 * time.Hour,
		ClaimTTL:           24 * time.Hour,
		ReportInterval:     50 * time.Millisecond,
		StepInterval:       100 * time.Millisecond,
		Metrics:            MetricsPrometheus,
		AuthToken:          primaryToken,
		AcceptedAuthTokens: []string{rotatedToken},
		TopKSampleRate:     1,
		EngineOpts:         testEngineOpts(),
		TuneRaft:           fastTestRaft,
		Logger:             logger.VoidLogger(),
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

	baseURL := "http://" + s.HTTPAddr()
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

	// Probes and Prometheus scrapes remain reachable without auth.
	for _, probePath := range []string{"/health", "/ready", "/metrics"} {
		resp := doReq(probePath, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, "GET %s without auth", probePath)
		require.NoError(t, resp.Body.Close())
	}

	// Negative security tests: all 8 /debug/* endpoints and all /debug/pprof/*
	// subpaths return 401 Unauthorized JSON with WWW-Authenticate: Bearer on
	// missing or invalid tokens.
	invalidHeaders := []struct {
		name    string
		headers map[string]string
	}{
		{name: "no-header", headers: nil},
		{name: "wrong-bearer", headers: map[string]string{"Authorization": "Bearer wrong-secret"}},
		{name: "empty-bearer", headers: map[string]string{"Authorization": "Bearer   "}},
		{name: "non-bearer-scheme", headers: map[string]string{"Authorization": "Basic dGVzdDp0ZXN0"}},
		{name: "wrong-custom-header", headers: map[string]string{"X-Statestore-Auth-Token": "wrong-secret"}},
	}
	pprofPositivePaths := []string{
		"/debug/pprof/",
		"/debug/pprof/cmdline",
		"/debug/pprof/symbol",
		"/debug/pprof/heap",
		"/debug/pprof/goroutine",
	}
	pprofNegativePaths := append(
		append([]string(nil), pprofPositivePaths...),
		"/debug/pprof/profile",
		"/debug/pprof/trace",
	)
	protectedPaths := append(append([]string(nil), debugPaths...), pprofNegativePaths...)
	for _, tc := range invalidHeaders {
		for _, p := range protectedPaths {
			resp := doReq(p, tc.headers)
			require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s GET %s", tc.name, p)
			require.Equal(t, "Bearer", resp.Header.Get("WWW-Authenticate"), "%s GET %s", tc.name, p)
			require.Equal(t, "application/json", resp.Header.Get("Content-Type"), "%s GET %s", tc.name, p)
			var body debugErrorResponse
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&body), "%s GET %s", tc.name, p)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, "unauthorized", body.Error, "%s GET %s", tc.name, p)
		}
	}

	// Positive auth tests: primary and rotated AcceptedAuthTokens work via both
	// Authorization: Bearer and X-Statestore-Auth-Token on all 8 /debug/* endpoints
	// and all fast /debug/pprof/* subpaths.
	validHeaders := []struct {
		name    string
		headers map[string]string
	}{
		{name: "bearer-primary", headers: map[string]string{"Authorization": "Bearer " + primaryToken}},
		{name: "bearer-rotated", headers: map[string]string{"Authorization": "Bearer " + rotatedToken}},
		{name: "custom-primary", headers: map[string]string{"X-Statestore-Auth-Token": primaryToken}},
		{name: "custom-rotated", headers: map[string]string{"X-Statestore-Auth-Token": rotatedToken}},
	}
	for _, tc := range validHeaders {
		for _, p := range debugPaths {
			resp := doReq(p, tc.headers)
			require.Equal(t, http.StatusOK, resp.StatusCode, "%s GET %s", tc.name, p)
			require.Equal(t, "application/json", resp.Header.Get("Content-Type"), "%s GET %s", tc.name, p)
			require.NoError(t, resp.Body.Close())
		}
		for _, p := range pprofPositivePaths {
			resp := doReq(p, tc.headers)
			require.Equal(t, http.StatusOK, resp.StatusCode, "%s GET %s", tc.name, p)
			require.NoError(t, resp.Body.Close())
		}
	}

	// DisableDebugHTTP suppresses all /debug/* handlers while keeping /health and /ready.
	disabledStore, err := New(Config{
		NodeID:           "debug-disabled-node",
		BindAddr:         "127.0.0.1:0",
		RaftAddr:         reserveTCPAddr(t),
		HTTPAddr:         "127.0.0.1:0",
		DisableDebugHTTP: true,
		DataDir:          t.TempDir(),
		ShardCount:       1,
		IdemShardCount:   1,
		KeyTTL:           24 * time.Hour,
		ClaimTTL:         24 * time.Hour,
		Metrics:          MetricsNone,
		Logger:           logger.VoidLogger(),
	})
	require.NoError(t, err)
	disabledHandler := disabledStore.Handler()
	for _, p := range debugPaths {
		rec := httptest.NewRecorder()
		disabledHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		require.Equal(t, http.StatusNotFound, rec.Code, "DisableDebugHTTP GET %s", p)
	}
	healthRec := httptest.NewRecorder()
	disabledHandler.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusOK, healthRec.Code)
}
