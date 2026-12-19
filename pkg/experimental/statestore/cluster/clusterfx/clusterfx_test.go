package clusterfx

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/service/servicefx"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

func testEngineOpts() []engine.Option {
	return []engine.Option{
		engine.WithArenaBytes(4 << 20),
		engine.WithMaxOverflowBytes(8 << 20),
		engine.WithMaxRuns(256),
	}
}

func fastTestRaft(conf *raft.Config) {
	conf.HeartbeatTimeout = 80 * time.Millisecond
	conf.ElectionTimeout = 80 * time.Millisecond
	conf.LeaderLeaseTimeout = 80 * time.Millisecond
	conf.CommitTimeout = 5 * time.Millisecond
	conf.SnapshotThreshold = 1024
}

func reserveTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func fetchJSONStatus(t *testing.T, url string) (int, HealthStatus) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(url)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var st HealthStatus
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&st))
	return resp.StatusCode, st
}

func generateTestPKI(t *testing.T, dnsName string) (caPEM, certPEM, keyPEM []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-statestore-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	require.NoError(t, err)
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
}

func TestConfigValidate(t *testing.T) {
	validBase := func() Config {
		return Config{
			NodeID:            "node-1",
			BindAddr:          "127.0.0.1:9001",
			RaftAddr:          "127.0.0.1:9002",
			HTTPAddr:          "127.0.0.1:8080",
			DataDir:           t.TempDir(),
			ShardCount:        4,
			IdemShardCount:    2,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
		}
	}

	require.NoError(t, validBase().Validate())

	t.Run("valid non-voter with seeds", func(t *testing.T) {
		cfg := validBase()
		cfg.RaftAddr = ""
		cfg.Seeds = []string{"127.0.0.1:9001"}
		cfg.ShardCount = 0
		cfg.IdemShardCount = 0
		require.NoError(t, cfg.Validate())
	})

	t.Run("missing NodeID", func(t *testing.T) {
		cfg := validBase()
		cfg.NodeID = ""
		require.ErrorContains(t, cfg.Validate(), "NodeID")
	})

	t.Run("missing BindAddr", func(t *testing.T) {
		cfg := validBase()
		cfg.BindAddr = ""
		require.ErrorContains(t, cfg.Validate(), "BindAddr")
	})

	t.Run("missing RaftAddr and Seeds", func(t *testing.T) {
		cfg := validBase()
		cfg.RaftAddr = ""
		cfg.Seeds = nil
		require.ErrorContains(t, cfg.Validate(), "RaftAddr or Seeds")
	})

	t.Run("missing DataDir", func(t *testing.T) {
		cfg := validBase()
		cfg.DataDir = ""
		require.ErrorContains(t, cfg.Validate(), "DataDir")
	})

	t.Run("rejects zero or negative KeyTTL", func(t *testing.T) {
		for _, ttl := range []time.Duration{0, -time.Second, 500 * time.Microsecond} {
			cfg := validBase()
			cfg.KeyTTL = ttl
			err := cfg.Validate()
			require.ErrorIs(t, err, statestore.ErrInvalidArg)
			require.ErrorContains(t, err, "KeyTTL")
		}
	})

	t.Run("validates Run engine sizing and budget fields", func(t *testing.T) {
		cfg := validBase()
		cfg.Tuning.RunMaxRuns = -1
		require.ErrorContains(t, cfg.Validate(), "RunMaxRuns")

		cfg = validBase()
		cfg.Tuning.RunIndexSprigs = -1
		require.ErrorContains(t, cfg.Validate(), "RunIndexSprigs")

		cfg = validBase()
		cfg.Tuning.RunArenaBytes = -1
		require.ErrorContains(t, cfg.Validate(), "RunArenaBytes")

		cfg = validBase()
		cfg.Tuning.RunFlushAge = -time.Second
		require.ErrorContains(t, cfg.Validate(), "RunFlushAge")

		cfg = validBase()
		cfg.Tuning.RunHighWaterMark = 1.1
		require.ErrorContains(t, cfg.Validate(), "RunHighWaterMark")

		cfg = validBase()
		cfg.Tuning.RunMaintInterval = -time.Second // negative explicitly disables maintenance
		require.NoError(t, cfg.Validate())

		cfg = validBase()
		cfg.ShardCount = 4
		cfg.IdemShardCount = 1
		cfg.Tuning.RunMaxRuns = 1024
		cfg.Tuning.RunIndexSprigs = 4
		cfg.Tuning.RunIndexBudgetBytes = 1024 // far too small for 4 run replicas
		err := cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "run index budget")

		cfg = validBase()
		cfg.Tuning.IdemPebbleCacheBytes = -1
		err = cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "IdemPebbleCacheBytes")

		cfg = validBase()
		cfg.Tuning.MaxConcurrentCatchups = -1
		err = cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "MaxConcurrentCatchups")

		cfg = validBase()
		cfg.Tuning.MountConcurrency = -1
		err = cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "MountConcurrency")

		// Auto-derivation of RunIndexBudgetBytes, IdemPebbleCacheBytes, MaxConcurrentCatchups, and CatchupBandwidthBytesPerSec defaults.
		cfg = validBase()
		require.NoError(t, cfg.Validate())
		def := cfg.withDefaults()
		require.Equal(t, cluster.DefaultAutoRunIndexBudgetBytes(), def.Tuning.RunIndexBudgetBytes)
		require.Equal(t, cluster.DefaultIdemPebbleCacheBytes, def.Tuning.IdemPebbleCacheBytes)
		require.Equal(t, cluster.DefaultMaxConcurrentCatchups, def.Tuning.MaxConcurrentCatchups)
		require.Equal(t, DefaultCatchupBandwidthBytesPerSec, def.Tuning.CatchupBandwidthBytesPerSec)

		kvOnly := validBase()
		kvOnly.ShardKinds = cluster.NewShardKindSet(cluster.ShardKindKV)
		kvOnly.ShardCount = 0
		kvOnly.IdemShardCount = 0
		kvOnly.KVShardCount = 1
		kvOnly.Tuning.KVUseMemEngine = true
		require.NoError(t, kvOnly.Validate())
		require.Zero(t, kvOnly.withDefaults().Tuning.RunIndexBudgetBytes)
	})

	t.Run("rejects invalid replication factor", func(t *testing.T) {
		cfg := validBase()
		cfg.ReplicationFactor = 4
		require.ErrorContains(t, cfg.Validate(), "ReplicationFactor")

		cfg = validBase()
		cfg.ReplicationFactor = -1
		require.ErrorContains(t, cfg.Validate(), "ReplicationFactor")
	})

	t.Run("rejects BootstrapExpect smaller than ReplicationFactor", func(t *testing.T) {
		cfg := validBase()
		cfg.ReplicationFactor = 3
		cfg.BootstrapExpect = 2
		require.ErrorContains(t, cfg.Validate(), "BootstrapExpect")

		kvOnly := validBase()
		kvOnly.ShardKinds = cluster.NewShardKindSet(cluster.ShardKindKV)
		kvOnly.ShardCount = 0
		kvOnly.IdemShardCount = 0
		kvOnly.KVShardCount = 6
		kvOnly.Tuning.KVUseMemEngine = true
		kvOnly.ReplicationFactor = 3
		kvOnly.BootstrapExpect = 2
		require.ErrorContains(t, kvOnly.Validate(), "BootstrapExpect")

		kvOnly.BootstrapExpect = 3
		kvOnly.Join = []string{"127.0.0.1:9001"}
		require.NoError(t, kvOnly.Validate())
	})

	t.Run("rejects multi-node BootstrapExpect without Peers or Join", func(t *testing.T) {
		cfg := validBase()
		cfg.BootstrapExpect = 3
		cfg.Peers = nil
		cfg.Join = nil
		cfg.NoBootstrap = false
		require.ErrorContains(t, cfg.Validate(), "requires Peers or Join")

		// Adding Join, Peers, or NoBootstrap satisfies the check.
		withJoin := cfg
		withJoin.Join = []string{"127.0.0.1:9001"}
		require.NoError(t, withJoin.Validate())

		withNoBootstrap := cfg
		withNoBootstrap.NoBootstrap = true
		require.NoError(t, withNoBootstrap.Validate())
	})

	t.Run("validates KVMemTableBytes range", func(t *testing.T) {
		for _, bad := range []int{-1, 1024, 512 << 10, 4 << 30, 8 << 30} {
			cfg := validBase()
			cfg.Tuning.KVMemTableBytes = bad
			err := cfg.Validate()
			require.ErrorIs(t, err, statestore.ErrInvalidArg, "KVMemTableBytes=%d", bad)
			require.ErrorContains(t, err, "KVMemTableBytes")
		}
		for _, good := range []int{0, 1 << 20, 20 << 20, 64 << 20} {
			cfg := validBase()
			cfg.Tuning.KVMemTableBytes = good
			require.NoError(t, cfg.Validate(), "KVMemTableBytes=%d", good)
		}
	})

	t.Run("joining node with seeds is not falsely rejected by single-node KV estimate", func(t *testing.T) {
		cfg := validBase()
		cfg.RaftAddr = ""
		cfg.Seeds = []string{"127.0.0.1:9001"}
		cfg.ShardKinds = cluster.NewShardKindSet(cluster.ShardKindKV)
		cfg.ShardCount = 0
		cfg.IdemShardCount = 0
		cfg.KVShardCount = 24
		cfg.Tuning.KVCacheBytes = 1 << 30
		require.NoError(t, cfg.Validate())

		// Undersized cache below even 1 KV replica + min block cache is still rejected.
		cfg.Tuning.KVCacheBytes = 128 << 20
		require.ErrorContains(t, cfg.Validate(), "kv cache")

		// NoBootstrap voter joining an existing cluster follows the same rule.
		voterJoin := validBase()
		voterJoin.NoBootstrap = true
		voterJoin.ShardKinds = cluster.NewShardKindSet(cluster.ShardKindKV)
		voterJoin.ShardCount = 0
		voterJoin.IdemShardCount = 0
		voterJoin.KVShardCount = 24
		voterJoin.Tuning.KVCacheBytes = 1 << 30
		require.NoError(t, voterJoin.Validate())
	})

	t.Run("rejects negative shard counts", func(t *testing.T) {
		cfg := validBase()
		cfg.ShardCount = -1
		require.ErrorContains(t, cfg.Validate(), "ShardCount")

		cfg = validBase()
		cfg.IdemShardCount = -1
		require.ErrorContains(t, cfg.Validate(), "IdemShardCount")
	})

	t.Run("rejects invalid metrics setting", func(t *testing.T) {
		cfg := validBase()
		cfg.Observability.Metrics = "invalid"
		require.ErrorContains(t, cfg.Validate(), "metrics")
	})

	t.Run("rejects incomplete peer entries", func(t *testing.T) {
		cfg := validBase()
		cfg.Peers = []PeerConfig{{ID: "", RaftAddr: "127.0.0.1:9002", Voter: true}}
		require.ErrorContains(t, cfg.Validate(), "Peers[0].ID")

		cfg = validBase()
		cfg.Peers = []PeerConfig{{ID: "n1", RaftAddr: "", Voter: true}}
		require.ErrorContains(t, cfg.Validate(), "Peers[0].RaftAddr")
	})

	t.Run("rejects unspecified BindAddr without AdvertiseAddr and unspecified AdvertiseAddr", func(t *testing.T) {
		for _, bind := range []string{"0.0.0.0:9001", "[::]:9001", ":9001"} {
			cfg := validBase()
			cfg.BindAddr = bind
			cfg.AdvertiseAddr = ""
			err := cfg.Validate()
			require.ErrorIs(t, err, statestore.ErrInvalidArg, "bind=%q", bind)
			require.ErrorContains(t, err, "AdvertiseAddr", "bind=%q", bind)
		}

		for _, bind := range []string{"0.0.0.0:9001", "[::]:9001", ":9001"} {
			cfg := validBase()
			cfg.BindAddr = bind
			cfg.AdvertiseAddr = "10.0.0.5:9001"
			require.NoError(t, cfg.Validate(), "bind=%q with explicit AdvertiseAddr", bind)
		}

		for _, adv := range []string{"0.0.0.0:9001", "[::]:9001", ":9001"} {
			cfg := validBase()
			cfg.BindAddr = "127.0.0.1:9001"
			cfg.AdvertiseAddr = adv
			err := cfg.Validate()
			require.ErrorIs(t, err, statestore.ErrInvalidArg, "advertise=%q", adv)
			require.ErrorContains(t, err, "AdvertiseAddr", "advertise=%q", adv)
		}
	})

	t.Run("rejects negative VoterReplaceAfter", func(t *testing.T) {
		cfg := validBase()
		cfg.Tuning.VoterReplaceAfter = -time.Second
		err := cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "VoterReplaceAfter")
	})

	t.Run("enforces LoopbackOnly on all bind addresses", func(t *testing.T) {
		cfg := validBase()
		cfg.Security.LoopbackOnly = true
		cfg.RaftAdvertiseAddr = "127.0.0.1:9002"
		require.NoError(t, cfg.Validate())

		badBind := validBase()
		badBind.Security.LoopbackOnly = true
		badBind.BindAddr = "0.0.0.0:9001"
		require.ErrorIs(t, badBind.Validate(), tcp.ErrLoopbackOnly)

		badAdv := validBase()
		badAdv.Security.LoopbackOnly = true
		badAdv.AdvertiseAddr = "10.0.0.1:9001"
		require.ErrorIs(t, badAdv.Validate(), tcp.ErrLoopbackOnly)

		badRaft := validBase()
		badRaft.Security.LoopbackOnly = true
		badRaft.RaftAddr = "0.0.0.0:9002"
		require.ErrorIs(t, badRaft.Validate(), tcp.ErrLoopbackOnly)

		badRaftAdv := validBase()
		badRaftAdv.Security.LoopbackOnly = true
		badRaftAdv.RaftAdvertiseAddr = "10.0.0.1:9002"
		require.ErrorIs(t, badRaftAdv.Validate(), tcp.ErrLoopbackOnly)

		badHTTP := validBase()
		badHTTP.Security.LoopbackOnly = true
		badHTTP.HTTPAddr = ":8080"
		require.ErrorIs(t, badHTTP.Validate(), tcp.ErrLoopbackOnly)
	})

	t.Run("rejects AcceptedAuthTokens without AuthToken", func(t *testing.T) {
		cfg := validBase()
		cfg.Security.AcceptedAuthTokens = []string{"old-token"}
		require.ErrorContains(t, cfg.Validate(), "AcceptedAuthTokens")

		cfg.Security.AuthToken = "new-token"
		require.NoError(t, cfg.Validate())
	})

	t.Run("rejects Join without RaftAddr and negative discovery or metrics intervals", func(t *testing.T) {
		cfg := validBase()
		cfg.RaftAddr = ""
		cfg.Seeds = []string{"127.0.0.1:9001"}
		cfg.Join = []string{"127.0.0.1:9001"}
		require.ErrorContains(t, cfg.Validate(), "Join requires RaftAddr")

		cfg = validBase()
		cfg.Tuning.DiscoveryInterval = -time.Millisecond
		require.ErrorContains(t, cfg.Validate(), "DiscoveryInterval")

		cfg = validBase()
		cfg.Tuning.DiscoveryTimeout = -time.Millisecond
		require.ErrorContains(t, cfg.Validate(), "DiscoveryTimeout")

		cfg = validBase()
		cfg.Observability.MetricsInterval = -time.Millisecond
		require.ErrorContains(t, cfg.Validate(), "MetricsInterval")
	})
}

func TestSingleNodeStartupReadinessAndShutdown(t *testing.T) {
	baselineGoroutines := runtime.NumGoroutine()

	cfg := Config{
		NodeID:            "node-single",
		Admission:         AdmissionConfig{DisableDiskAdmission: true},
		AZ:                "az-a",
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          reserveTCPAddr(t),
		HTTPAddr:          "127.0.0.1:0",
		DataDir:           t.TempDir(),
		ShardCount:        4,
		IdemShardCount:    2,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		Tuning: TuningConfig{
			ReportInterval: 50 * time.Millisecond,
			StepInterval:   100 * time.Millisecond,
			EngineOpts:     testEngineOpts(),
			TuneRaft:       fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	}

	s, err := New(cfg)
	require.NoError(t, err)

	// Before Start, handler reports not ready and nil runtime handles.
	require.Nil(t, s.Node())
	require.Nil(t, s.Coordinator())
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	require.NoError(t, s.Start(ctx))
	require.NotEmpty(t, s.BindAddr())
	require.NotEmpty(t, s.AdvertiseAddr())
	require.NotEmpty(t, s.HTTPAddr())
	require.NotNil(t, s.Node())
	require.NotNil(t, s.Coordinator())
	require.NotNil(t, s.RaftCoordinator())
	require.NotNil(t, s.Controller())

	healthCode, healthSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/health")
	require.Equal(t, http.StatusOK, healthCode)
	require.Equal(t, statusOK, healthSt.Status)
	require.Equal(t, "node-single", healthSt.NodeID)

	require.NoError(t, s.WaitReady(ctx))

	readyCode, readySt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
	require.Equal(t, http.StatusOK, readyCode)
	require.Equal(t, statusReady, readySt.Status)
	require.True(t, readySt.IsLeader)
	require.GreaterOrEqual(t, readySt.TableVersion, uint64(1))
	require.Equal(t, 6, readySt.TotalShards)
	require.Equal(t, 6, readySt.AssignedShards)
	require.Equal(t, 6, readySt.MountedShards)
	require.Equal(t, 6, readySt.OpenPrimaries)

	// /metrics responds 200 with Prometheus text exposition format.
	metricsResp, err := http.Get("http://" + s.HTTPAddr() + "/metrics")
	require.NoError(t, err)
	body, err := io.ReadAll(metricsResp.Body)
	require.NoError(t, err)
	require.NoError(t, metricsResp.Body.Close())
	require.Equal(t, http.StatusOK, metricsResp.StatusCode)
	require.Contains(t, string(body), "go_goroutines")

	// Verify a cluster client can fetch the routing table from the live node.
	clTr := cfg.ClientTransport()
	defer func() { _ = clTr.Close() }()
	cl, err := cluster.NewClient(cluster.ClientConfig{
		Transport: clTr,
		Seeds:     []string{s.AdvertiseAddr()},
	})
	require.NoError(t, err)
	tbl, err := cl.RefreshTable(ctx)
	require.NoError(t, err)
	require.Len(t, tbl.Shards, 6)

	// Graceful shutdown completes cleanly.
	require.NoError(t, s.Stop(ctx))

	// After Stop, direct handler calls report closed (503).
	recHealth := httptest.NewRecorder()
	s.Handler().ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusServiceUnavailable, recHealth.Code)

	recReady := httptest.NewRecorder()
	s.Handler().ServeHTTP(recReady, httptest.NewRequest(http.MethodGet, "/ready", nil))
	require.Equal(t, http.StatusServiceUnavailable, recReady.Code)

	// Verify goroutine count settles back near baseline (no leaked loops).
	require.Eventually(t, func() bool {
		return runtime.NumGoroutine() <= baselineGoroutines+6
	}, 3*time.Second, 25*time.Millisecond, "goroutines did not settle after Stop")
}

func TestThreeNodeClusterReadinessAndGracefulDrain(t *testing.T) {
	caPEM, certPEM, keyPEM := generateTestPKI(t, "statestore")
	serverTLS, clientTLS, err := tcp.PeerMTLSFromPEM(certPEM, keyPEM, caPEM, "statestore")
	require.NoError(t, err)

	nodeIDs := []string{"n1", "n2", "n3"}
	azs := []string{"az-a", "az-b", "az-c"}
	rpcAddrs := make([]string, len(nodeIDs))
	raftAddrs := make([]string, len(nodeIDs))
	peers := make([]PeerConfig, len(nodeIDs))

	for i, id := range nodeIDs {
		rpcAddrs[i] = reserveTCPAddr(t)
		raftAddrs[i] = reserveTCPAddr(t)
		peers[i] = PeerConfig{
			ID:       id,
			RaftAddr: raftAddrs[i],
			Addr:     rpcAddrs[i],
			AZ:       azs[i],
			Voter:    true,
		}
	}

	stores := make([]*Store, len(nodeIDs))
	for i, id := range nodeIDs {
		cfg := Config{
			NodeID:            id,
			Admission:         AdmissionConfig{DisableDiskAdmission: true},
			AZ:                azs[i],
			BindAddr:          rpcAddrs[i],
			AdvertiseAddr:     rpcAddrs[i],
			RaftAddr:          raftAddrs[i],
			HTTPAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			Peers:             peers,
			ShardCount:        6,
			IdemShardCount:    3,
			ReplicationFactor: 3,
			BootstrapExpect:   3,
			KeyTTL:            24 * time.Hour,
			Security: SecurityConfig{
				AuthToken:          "cluster-test-secret",
				AcceptedAuthTokens: []string{"cluster-old-secret"},
				ServerTLS:          serverTLS,
				ClientTLS:          clientTLS,
				RaftServerTLS:      serverTLS,
				RaftClientTLS:      clientTLS,
				LoopbackOnly:       true,
			},
			Tuning: TuningConfig{
				ReportInterval: 60 * time.Millisecond,
				StepInterval:   100 * time.Millisecond,
				DrainTimeout:   5 * time.Second,
				EngineOpts:     testEngineOpts(),
				TuneRaft:       fastTestRaft,
			},
			Logger: logger.VoidLogger(),
		}
		s, err := New(cfg)
		require.NoError(t, err)
		stores[i] = s
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		for _, s := range stores {
			_ = s.Stop(stopCtx)
		}
	})

	for _, s := range stores {
		require.NoError(t, s.Start(ctx))
	}

	for _, s := range stores {
		require.NoError(t, s.WaitReady(ctx), "node %s did not become ready", s.NodeID())
	}

	leaderCount := 0
	for _, s := range stores {
		hCode, hSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/health")
		require.Equal(t, http.StatusOK, hCode)
		require.Equal(t, statusOK, hSt.Status)

		rCode, rSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
		require.Equal(t, http.StatusOK, rCode)
		require.Equal(t, statusReady, rSt.Status)
		require.Equal(t, 9, rSt.TotalShards)
		require.Equal(t, 9, rSt.AssignedShards)
		require.Equal(t, 9, rSt.MountedShards)
		if rSt.IsLeader {
			leaderCount++
		}
	}
	require.Equal(t, 1, leaderCount, "expected exactly one Raft leader")

	// Pick a non-leader node that owns at least one primary shard (or node 0)
	// and gracefully stop it, verifying primary leadership transfers cleanly.
	victim := stores[0]
	for _, s := range stores {
		if !s.Coordinator().IsLeader() {
			victim = s
			break
		}
	}
	require.NoError(t, victim.Stop(ctx))

	// Surviving nodes should see zero primaries still assigned to victim.
	var survivor *Store
	for _, s := range stores {
		if s != victim {
			survivor = s
			break
		}
	}
	require.Eventually(t, func() bool {
		tbl := survivor.Coordinator().Table()
		if tbl == nil {
			return false
		}
		for _, sr := range tbl.Shards {
			if sr.Primary == victim.NodeID() {
				return false
			}
		}
		return true
	}, 5*time.Second, 25*time.Millisecond, "primaries did not transfer away from stopped node %s", victim.NodeID())

	// Shut down the remaining two nodes cleanly (cut drain since stopping
	// the entire cluster dissolves Raft quorum).
	for _, s := range stores {
		if s != victim {
			s.CutDrain()
			require.NoError(t, s.Stop(ctx))
		}
	}
}

func TestRunSlowStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		signals := make(chan os.Signal, 2)
		var ran, stopped, cut bool
		task := servicefx.Task{
			Start: func(ctx context.Context) error {
				// shard reconciliation checks ctx after the WAL files open.
				time.Sleep(23 * time.Second)
				_, hasDeadline := ctx.Deadline()
				require.False(t, hasDeadline)
				return ctx.Err()
			},
			Run: func(ctx context.Context) error {
				ran = true
				signals <- syscall.SIGTERM
				signals <- syscall.SIGINT
				<-ctx.Done()
				return nil
			},
			Stop: func(ctx context.Context) error {
				stopped = true
				require.True(t, cut)
				return ctx.Err()
			},
		}
		cfg := Config{Logger: logger.VoidLogger()}
		require.NoError(t, runStore(context.Background(), cfg, signals, task, func() { cut = true }))
		require.True(t, ran)
		require.True(t, stopped)
	})
}

func TestRunStartupCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		task := servicefx.Task{
			Start: func(ctx context.Context) error {
				time.Sleep(2 * time.Second)
				return ctx.Err()
			},
		}
		require.ErrorIs(t, runStore(ctx, Config{}, nil, task, nil), context.DeadlineExceeded)
	})
}

func TestRunSignalDuringStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		signals := make(chan os.Signal, 1)
		task := servicefx.Task{
			Start: func(ctx context.Context) error {
				signals <- syscall.SIGTERM
				<-ctx.Done()
				return fmt.Errorf("start storage node: %w", ctx.Err())
			},
		}
		require.NoError(t, runStore(context.Background(), Config{}, signals, task, nil))
	})
}

func TestRunGracefulShutdownOnSignal(t *testing.T) {
	httpAddr := reserveTCPAddr(t)
	var logs bytes.Buffer
	cfg := Config{
		NodeID:            "node-run",
		Admission:         AdmissionConfig{DisableDiskAdmission: true},
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          reserveTCPAddr(t),
		HTTPAddr:          httpAddr,
		DataDir:           t.TempDir(),
		ShardCount:        2,
		IdemShardCount:    1,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		Tuning: TuningConfig{
			ReportInterval: 50 * time.Millisecond,
			StepInterval:   100 * time.Millisecond,
			EngineOpts:     testEngineOpts(),
			TuneRaft:       fastTestRaft,
		},
		Logger: logger.StdlibLogger(context.Background(), logger.WithLoggerWriter(&logs),
			logger.WithLoggerLevel(0), logger.WithHandler(logger.JSONHandler)),
	}

	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), cfg, signals)
	}()

	require.Eventually(t, func() bool {
		client := &http.Client{Timeout: time.Second}
		resp, err := client.Get("http://" + httpAddr + "/ready")
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode == http.StatusOK
	}, 15*time.Second, 25*time.Millisecond, "node started via Run did not become ready")

	signals <- syscall.SIGTERM
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop cleanly after SIGTERM")
	}
	start := bytes.Index(logs.Bytes(), []byte("checkpointing shards before shutdown"))
	finish := bytes.Index(logs.Bytes(), []byte("checkpoint pass complete"))
	drained := bytes.Index(logs.Bytes(), []byte("state store node drained"))
	require.GreaterOrEqual(t, start, 0, logs.String())
	require.Greater(t, finish, start, logs.String())
	require.Greater(t, drained, finish, logs.String())
}

func TestFxModuleLifecycle(t *testing.T) {
	cfg := Config{
		NodeID:            "node-fx",
		Admission:         AdmissionConfig{DisableDiskAdmission: true},
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          reserveTCPAddr(t),
		HTTPAddr:          "127.0.0.1:0",
		DataDir:           t.TempDir(),
		ShardCount:        2,
		IdemShardCount:    1,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		Tuning: TuningConfig{
			ReportInterval: 50 * time.Millisecond,
			StepInterval:   100 * time.Millisecond,
			EngineOpts:     testEngineOpts(),
			TuneRaft:       fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	}

	var store *Store
	app := fx.New(
		fx.NopLogger,
		Module(cfg),
		servicefx.Module(t.Context()),
		fx.Populate(&store),
	)
	require.NoError(t, app.Err())
	require.NotNil(t, store)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	require.NoError(t, app.Start(ctx))
	require.NoError(t, store.WaitReady(ctx))

	code, st := fetchJSONStatus(t, fmt.Sprintf("http://%s/ready", store.HTTPAddr()))
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, statusReady, st.Status)

	require.NoError(t, app.Stop(ctx))
}

func TestRaftRejectsPlaintextAndNonMTLS(t *testing.T) {
	caPEM, certPEM, keyPEM := generateTestPKI(t, "statestore")
	serverTLS, clientTLS, err := tcp.PeerMTLSFromPEM(certPEM, keyPEM, caPEM, "statestore")
	require.NoError(t, err)
	oneWayServerTLS, oneWayClientTLS, err := tcp.PeerTLSFromPEM(certPEM, keyPEM, caPEM, "statestore")
	require.NoError(t, err)

	// Non-mTLS TLS config on a voter node must fail Validate().
	badCfg := Config{
		NodeID:     "node-bad-tls",
		BindAddr:   "127.0.0.1:0",
		RaftAddr:   "127.0.0.1:0",
		DataDir:    t.TempDir(),
		ShardCount: 1,
		KeyTTL:     24 * time.Hour,
		Security: SecurityConfig{
			ServerTLS: oneWayServerTLS,
			ClientTLS: oneWayClientTLS,
		},
		Tuning: TuningConfig{
			EngineOpts: testEngineOpts(),
		},
	}
	require.Error(t, badCfg.Validate(), "one-way TLS without Raft mTLS must be rejected")

	raftAddr := reserveTCPAddr(t)
	cfg := Config{
		NodeID:            "node-mtls",
		Admission:         AdmissionConfig{DisableDiskAdmission: true},
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          raftAddr,
		HTTPAddr:          "127.0.0.1:0",
		DataDir:           t.TempDir(),
		ShardCount:        2,
		IdemShardCount:    1,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		Security: SecurityConfig{
			AuthToken:     "cluster-secret",
			ServerTLS:     oneWayServerTLS,
			ClientTLS:     oneWayClientTLS,
			RaftServerTLS: serverTLS,
			RaftClientTLS: clientTLS,
		},
		Tuning: TuningConfig{
			ReportInterval: 50 * time.Millisecond,
			StepInterval:   100 * time.Millisecond,
			EngineOpts:     testEngineOpts(),
			TuneRaft:       fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	}

	s, err := New(cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, s.Start(ctx))
	t.Cleanup(func() {
		s.CutDrain()
		_ = s.Stop(context.Background())
	})
	require.NoError(t, s.WaitReady(ctx))

	// Plaintext Raft RequestVote client must be rejected by Raft mTLS listener.
	plainTrans, err := raft.NewTCPTransport("127.0.0.1:0", nil, 1, 2*time.Second, io.Discard)
	require.NoError(t, err)
	defer func() { _ = plainTrans.Close() }()

	var resp raft.RequestVoteResponse
	voteErr := plainTrans.RequestVote("node-mtls", raft.ServerAddress(raftAddr), &raft.RequestVoteRequest{
		RPCHeader: raft.RPCHeader{ProtocolVersion: raft.ProtocolVersionMax},
		Term:      999,
		Candidate: []byte("rogue"),
	}, &resp)
	require.Error(t, voteErr, "plaintext RequestVote must be rejected when Raft mTLS is configured")
	require.True(t, s.RaftCoordinator().IsLeader(), "rejected plaintext RequestVote must not depose leader")

	// TLS client without a client certificate must also be rejected.
	conn, err := tls.Dial("tcp", raftAddr, oneWayClientTLS)
	if err == nil {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, writeErr := conn.Write([]byte("ping"))
		buf := make([]byte, 16)
		_, readErr := conn.Read(buf)
		_ = conn.Close()
		require.Error(t, errors.Join(writeErr, readErr), "TLS client without client cert must be rejected by Raft mTLS")
	}
}

type mockDNSResolver struct {
	mu    sync.Mutex
	hosts map[string][]string
	srvs  map[string][]*net.SRV
}

func (m *mockDNSResolver) LookupHost(_ context.Context, host string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ips, ok := m.hosts[host]
	if !ok {
		return nil, fmt.Errorf("no host record for %q", host)
	}
	return slices.Clone(ips), nil
}

func (m *mockDNSResolver) LookupSRV(_ context.Context, service, proto, addr string) (string, []*net.SRV, error) {
	key := addr
	if service != "" && proto != "" {
		key = fmt.Sprintf("_%s._%s.%s", service, proto, addr)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	recs, ok := m.srvs[key]
	if !ok {
		return "", nil, fmt.Errorf("no SRV record for %q", key)
	}
	return key, slices.Clone(recs), nil
}

func TestThreeNodeDynamicDiscoveryAndJoin(t *testing.T) {
	const srvSeed = "_statestore._tcp.cluster.local"

	nodeIDs := []string{"disc-1", "disc-2", "disc-3"}
	azs := []string{"az-a", "az-b", "az-c"}
	rpcAddrs := make([]string, len(nodeIDs))
	raftAddrs := make([]string, len(nodeIDs))
	srvRecs := make([]*net.SRV, 0, len(nodeIDs))

	for i := range nodeIDs {
		rpcAddrs[i] = reserveTCPAddr(t)
		raftAddrs[i] = reserveTCPAddr(t)
		host, portStr, err := net.SplitHostPort(rpcAddrs[i])
		require.NoError(t, err)
		port, err := strconv.Atoi(portStr)
		require.NoError(t, err)
		srvRecs = append(srvRecs, &net.SRV{
			Target:   host,
			Port:     uint16(port),
			Priority: 10,
			Weight:   10,
		})
	}

	resolver := &mockDNSResolver{
		hosts: map[string][]string{},
		srvs: map[string][]*net.SRV{
			srvSeed: srvRecs,
		},
	}

	stores := make([]*Store, len(nodeIDs))
	for i, id := range nodeIDs {
		cfg := Config{
			NodeID:            id,
			Admission:         AdmissionConfig{DisableDiskAdmission: true},
			AZ:                azs[i],
			BindAddr:          rpcAddrs[i],
			AdvertiseAddr:     rpcAddrs[i],
			RaftAddr:          raftAddrs[i],
			HTTPAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			Join:              []string{srvSeed},
			ShardCount:        6,
			IdemShardCount:    3,
			ReplicationFactor: 3,
			BootstrapExpect:   3,
			KeyTTL:            24 * time.Hour,
			Security: SecurityConfig{
				LoopbackOnly: true,
			},
			Tuning: TuningConfig{
				DNSResolver:       resolver,
				DiscoveryInterval: 40 * time.Millisecond,
				DiscoveryTimeout:  time.Second,
				ReportInterval:    60 * time.Millisecond,
				StepInterval:      100 * time.Millisecond,
				DrainTimeout:      5 * time.Second,
				EngineOpts:        testEngineOpts(),
				TuneRaft:          fastTestRaft,
			},
			Logger: logger.VoidLogger(),
		}
		s, err := New(cfg)
		require.NoError(t, err)
		stores[i] = s
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var allStores []*Store
	allStores = append(allStores, stores...)
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		for _, s := range allStores {
			s.CutDrain()
			_ = s.Stop(stopCtx)
		}
	})

	for _, s := range stores {
		require.NoError(t, s.Start(ctx))
	}

	for _, s := range stores {
		require.NoError(t, s.WaitReady(ctx), "discovered node %s did not become ready", s.NodeID())
	}

	leaderCount := 0
	for _, s := range stores {
		rCode, rSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
		require.Equal(t, http.StatusOK, rCode)
		require.Equal(t, statusReady, rSt.Status)
		require.Equal(t, 9, rSt.TotalShards)
		require.Equal(t, 9, rSt.AssignedShards)
		require.Equal(t, 9, rSt.MountedShards)
		if rSt.IsLeader {
			leaderCount++
		}
	}
	require.Equal(t, 1, leaderCount, "expected exactly one Raft leader after dynamic discovery")

	// Start a 4th node using Join-only mode (BootstrapExpect: 0) and verify it
	// discovers the existing cluster via DNS SRV, joins Raft via MsgJoinReq,
	// registers in the routing table, and reaches /ready 200.
	joinerRPC := reserveTCPAddr(t)
	joinerRaft := reserveTCPAddr(t)
	joiner, err := New(Config{
		NodeID:        "disc-4",
		Admission:     AdmissionConfig{DisableDiskAdmission: true},
		AZ:            "az-a",
		BindAddr:      joinerRPC,
		AdvertiseAddr: joinerRPC,
		RaftAddr:      joinerRaft,
		HTTPAddr:      "127.0.0.1:0",
		DataDir:       t.TempDir(),
		Join:          []string{srvSeed},
		KeyTTL:        24 * time.Hour,
		Security: SecurityConfig{
			LoopbackOnly: true,
		},
		Tuning: TuningConfig{
			DNSResolver:       resolver,
			DiscoveryInterval: 40 * time.Millisecond,
			DiscoveryTimeout:  time.Second,
			ReportInterval:    60 * time.Millisecond,
			StepInterval:      100 * time.Millisecond,
			DrainTimeout:      5 * time.Second,
			EngineOpts:        testEngineOpts(),
			TuneRaft:          fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	})
	require.NoError(t, err)
	allStores = append(allStores, joiner)

	require.NoError(t, joiner.Start(ctx))
	require.NoError(t, joiner.WaitReady(ctx), "dynamically joined node did not become ready")
	require.True(t, joiner.RaftCoordinator().InCluster())

	rCode, rSt := fetchJSONStatus(t, "http://"+joiner.HTTPAddr()+"/ready")
	require.Equal(t, http.StatusOK, rCode)
	require.Equal(t, statusReady, rSt.Status)
	require.Equal(t, 9, rSt.TotalShards)

	joinerRow, ok := joiner.Coordinator().Table().Node("disc-4")
	require.True(t, ok)
	require.False(t, joinerRow.Voter, "join-only node without static Peers must not register Voter=true")
}

func TestInitHasNodesForCounts(t *testing.T) {
	runOnly := cluster.NewShardKindSet(cluster.ShardKindRun)
	idemOnly := cluster.NewShardKindSet(cluster.ShardKindIdem)
	kvOnly := cluster.NewShardKindSet(cluster.ShardKindKV)
	queueOnly := cluster.NewShardKindSet(cluster.ShardKindQueue)
	table := func(kinds ...cluster.ShardKindSet) *cluster.Table {
		tbl := cluster.NewTable()
		for i, k := range kinds {
			id := string(rune('a' + i))
			tbl.Nodes[id] = cluster.NodeRow{
				ID:         id,
				BootID:     "boot-" + id,
				ShardKinds: k,
			}
		}
		return tbl
	}

	require.True(t, initHasNodesForCounts(table(kvOnly, kvOnly, kvOnly), 3, 0, 0, 6, 0))
	require.False(t, initHasNodesForCounts(table(kvOnly, kvOnly), 3, 0, 0, 6, 0))
	require.False(t, initHasNodesForCounts(table(runOnly, runOnly, runOnly), 3, 0, 0, 6, 0))
	require.True(t, initHasNodesForCounts(table(idemOnly, idemOnly), 2, 0, 4, 0, 0))
	require.False(t, initHasNodesForCounts(table(kvOnly, kvOnly, kvOnly), 3, 0, 0, 0, 0))
	require.False(t, initHasNodesForCounts(table(kvOnly, kvOnly, kvOnly), 3, 1, 0, 6, 0))

	require.True(t, initHasNodesForCounts(table(queueOnly, queueOnly, queueOnly), 3, 0, 0, 0, 2))
	require.False(t, initHasNodesForCounts(table(queueOnly, queueOnly), 3, 0, 0, 0, 2))
	require.False(t, initHasNodesForCounts(table(kvOnly, kvOnly, kvOnly), 3, 0, 0, 1, 2))
	require.True(t, initHasNodesForCounts(table(0, 0, 0), 3, 0, 0, 1, 2))

	draining := table(kvOnly, kvOnly, kvOnly)
	row := draining.Nodes["c"]
	row.Drain = true
	draining.Nodes["c"] = row
	require.False(t, initHasNodesForCounts(draining, 3, 0, 0, 6, 0))
	require.True(t, initHasNodesForCounts(draining, 2, 0, 0, 6, 0))

	drainingQueue := table(queueOnly, queueOnly, queueOnly)
	qRow := drainingQueue.Nodes["c"]
	qRow.Drain = true
	drainingQueue.Nodes["c"] = qRow
	require.False(t, initHasNodesForCounts(drainingQueue, 3, 0, 0, 0, 2))
	require.True(t, initHasNodesForCounts(drainingQueue, 2, 0, 0, 0, 2))
}

func TestThreeNodeKVOnlyClusterAutoBootstrap(t *testing.T) {
	kvOnly := cluster.NewShardKindSet(cluster.ShardKindKV)
	nodeIDs := []string{"kv-1", "kv-2", "kv-3"}
	azs := []string{"az-a", "az-b", "az-c"}
	rpcAddrs := make([]string, len(nodeIDs))
	raftAddrs := make([]string, len(nodeIDs))
	peers := make([]PeerConfig, len(nodeIDs))

	for i, id := range nodeIDs {
		rpcAddrs[i] = reserveTCPAddr(t)
		raftAddrs[i] = reserveTCPAddr(t)
		peers[i] = PeerConfig{
			ID:       id,
			RaftAddr: raftAddrs[i],
			Addr:     rpcAddrs[i],
			AZ:       azs[i],
			Voter:    true,
		}
	}

	stores := make([]*Store, len(nodeIDs))
	for i, id := range nodeIDs {
		cfg := Config{
			NodeID:            id,
			AZ:                azs[i],
			ShardKinds:        kvOnly,
			BindAddr:          rpcAddrs[i],
			AdvertiseAddr:     rpcAddrs[i],
			RaftAddr:          raftAddrs[i],
			HTTPAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			Peers:             peers,
			ShardCount:        0,
			IdemShardCount:    0,
			KVShardCount:      6,
			ReplicationFactor: 3,
			BootstrapExpect:   3,
			KeyTTL:            24 * time.Hour,
			Security: SecurityConfig{
				LoopbackOnly: true,
			},
			Observability: ObservabilityConfig{
				Metrics: MetricsNone,
			},
			Admission: AdmissionConfig{
				DisableDiskAdmission: true,
			},
			Tuning: TuningConfig{
				KVUseMemEngine: true,
				ReportInterval: 50 * time.Millisecond,
				StepInterval:   100 * time.Millisecond,
				DrainTimeout:   5 * time.Second,
				TuneRaft:       fastTestRaft,
			},
			Logger: logger.VoidLogger(),
		}
		s, err := New(cfg)
		require.NoError(t, err)
		stores[i] = s
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		for _, s := range stores {
			s.CutDrain()
			_ = s.Stop(stopCtx)
		}
	})

	for _, s := range stores {
		require.NoError(t, s.Start(ctx))
	}
	for _, s := range stores {
		require.NoError(t, s.WaitReady(ctx), "kv-only node %s did not become ready", s.NodeID())
	}

	leaderCount := 0
	for _, s := range stores {
		rCode, rSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
		require.Equal(t, http.StatusOK, rCode)
		require.Equal(t, statusReady, rSt.Status)
		require.Equal(t, 6, rSt.TotalShards)
		require.Equal(t, 6, rSt.AssignedShards)
		require.Equal(t, 6, rSt.MountedShards)
		if rSt.IsLeader {
			leaderCount++
		}
	}
	require.Equal(t, 1, leaderCount, "expected exactly one Raft leader")

	tbl := stores[0].Coordinator().Table()
	require.NotNil(t, tbl)
	require.NoError(t, tbl.ValidateInvariants())
	require.Empty(t, tbl.RunShardIDs)
	require.Empty(t, tbl.IdemShardIDs)
	require.Empty(t, tbl.Epochs)
	require.Len(t, tbl.KVShardIDs, 6)
	for _, id := range nodeIDs {
		row, ok := tbl.Node(id)
		require.True(t, ok)
		require.Equal(t, kvOnly, row.ShardKinds)
	}

	clTr := stores[0].ClientTransport()
	defer func() { _ = clTr.Close() }()
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport: clTr,
		Seeds:     rpcAddrs,
	})
	require.NoError(t, err)
	_, err = client.RefreshTable(ctx)
	require.NoError(t, err)

	// Exercise KVSet and KVGet across keys routing to all 6 KV shards.
	keysByShard := make(map[uint32]kvstore.Key, len(tbl.KVShardIDs))
	for i := range 5000 {
		if len(keysByShard) == len(tbl.KVShardIDs) {
			break
		}
		var tenant [32]byte
		tenant[0] = byte(i)
		k, keyErr := kvstore.NewKey(tenant, kvstore.KindValue, "ns", fmt.Sprintf("k_%d", i))
		require.NoError(t, keyErr)
		sr, ok := tbl.RouteKVKey(k)
		require.True(t, ok)
		if _, exists := keysByShard[sr.ShardID]; !exists {
			keysByShard[sr.ShardID] = k
		}
	}
	require.Len(t, keysByShard, 6)

	for shardID, key := range keysByShard {
		want := fmt.Appendf(nil, "payload-shard-%d", shardID)
		meta, setErr := client.KVSet(ctx, kvstore.SetReq{
			Key:   key,
			Value: want,
			TTL:   time.Hour,
		})
		require.NoError(t, setErr)
		require.Positive(t, meta.Version)

		gotMeta, gotVal, getErr := client.KVGet(ctx, key)
		require.NoError(t, getErr)
		require.Equal(t, meta.Version, gotMeta.Version)
		require.Equal(t, want, gotVal)
	}
}

func TestClusterFX_WiresAutoVoterReplaceTuningToRaftCoord(t *testing.T) {
	newSingleCfg := func(t *testing.T, nodeID string) Config {
		return Config{
			NodeID:            nodeID,
			BindAddr:          "127.0.0.1:0",
			RaftAddr:          reserveTCPAddr(t),
			DataDir:           t.TempDir(),
			ShardCount:        1,
			IdemShardCount:    1,
			ReplicationFactor: 1,
			KeyTTL:            time.Hour,
			Observability: ObservabilityConfig{
				Metrics: MetricsNone,
			},
			Admission: AdmissionConfig{
				DisableDiskAdmission: true,
			},
			Tuning: TuningConfig{
				ReportInterval: 50 * time.Millisecond,
				StepInterval:   100 * time.Millisecond,
				EngineOpts:     testEngineOpts(),
				TuneRaft:       fastTestRaft,
			},
			Logger: logger.VoidLogger(),
		}
	}

	t.Run("custom_VoterReplaceAfter_forwarded", func(t *testing.T) {
		cfg := newSingleCfg(t, "voter-replace-custom")
		cfg.Tuning.VoterReplaceAfter = 90 * time.Second
		s, err := New(cfg)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		require.NoError(t, s.Start(ctx))
		t.Cleanup(func() {
			s.CutDrain()
			_ = s.Stop(context.Background())
		})

		dbg := s.RaftCoordinator().AutoVoterReplaceDebug()
		require.True(t, dbg.Enabled)
		require.Equal(t, int64((90*time.Second).Milliseconds()), dbg.VoterReplaceAfterMS)
	})

	t.Run("DisableAutoVoterReplace_forwarded", func(t *testing.T) {
		cfg := newSingleCfg(t, "voter-replace-disabled")
		cfg.Tuning.DisableAutoVoterReplace = true
		cfg.Tuning.VoterReplaceAfter = 90 * time.Second
		s, err := New(cfg)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		require.NoError(t, s.Start(ctx))
		t.Cleanup(func() {
			s.CutDrain()
			_ = s.Stop(context.Background())
		})

		dbg := s.RaftCoordinator().AutoVoterReplaceDebug()
		require.False(t, dbg.Enabled)
	})
}
