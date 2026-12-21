package clusterfx

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/inngest/inngest/pkg/logger"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

var (
	metricsSetupOnce sync.Once
	testManualReader *sdkmetric.ManualReader
)

func init() {
	ensureTestMeterProvider()
}

func ensureTestMeterProvider() *sdkmetric.ManualReader {
	metricsSetupOnce.Do(func() {
		testManualReader = sdkmetric.NewManualReader()
		opts := []sdkmetric.Option{
			sdkmetric.WithReader(testManualReader),
		}
		if promExp, err := otelprom.New(); err == nil {
			opts = append(opts, sdkmetric.WithReader(promExp))
		}
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(opts...))
	})
	return testManualReader
}

type collectedMetricPoint struct {
	name      string
	attrs     attribute.Set
	value     int64
	histCount uint64
	isHist    bool
}

func collectMetricPoints(t testing.TB, prefix string) []collectedMetricPoint {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, ensureTestMeterProvider().Collect(context.Background(), &rm))
	var out []collectedMetricPoint
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if !strings.HasPrefix(m.Name, prefix) {
				continue
			}
			switch d := m.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					out = append(out, collectedMetricPoint{name: m.Name, attrs: p.Attributes, value: p.Value})
				}
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					out = append(out, collectedMetricPoint{name: m.Name, attrs: p.Attributes, value: p.Value})
				}
			case metricdata.Histogram[int64]:
				for _, p := range d.DataPoints {
					out = append(out, collectedMetricPoint{name: m.Name, attrs: p.Attributes, histCount: p.Count, isHist: true})
				}
			}
		}
	}
	return out
}

func gaugeValue(t testing.TB, name string, tags map[string]string) (int64, bool) {
	t.Helper()
	for _, p := range collectMetricPoints(t, name) {
		if p.name != name || p.isHist {
			continue
		}
		match := true
		for k, v := range tags {
			got, ok := p.attrs.Value(attribute.Key(k))
			if !ok || got.Emit() != v {
				match = false
				break
			}
		}
		if match {
			return p.value, true
		}
	}
	return 0, false
}

func histCount(t testing.TB, name string, tags map[string]string) (uint64, bool) {
	t.Helper()
	for _, p := range collectMetricPoints(t, name) {
		if p.name != name || !p.isHist {
			continue
		}
		match := true
		for k, v := range tags {
			got, ok := p.attrs.Value(attribute.Key(k))
			if !ok || got.Emit() != v {
				match = false
				break
			}
		}
		if match {
			return p.histCount, true
		}
	}
	return 0, false
}

func scrapeMetrics(t *testing.T, addr string) map[string]*dto.MetricFamily {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/metrics")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var p expfmt.TextParser
	families, err := p.TextToMetricFamilies(resp.Body)
	require.NoError(t, err)
	return families
}

func TestMetricsConfig(t *testing.T) {
	base := func() Config {
		return Config{
			NodeID:         "metrics-cfg",
			BindAddr:       "127.0.0.1:9001",
			RaftAddr:       "127.0.0.1:9002",
			DataDir:        t.TempDir(),
			ShardCount:     1,
			IdemShardCount: 1,
			KeyTTL:         24 * time.Hour,
			Tuning: TuningConfig{
				EngineOpts: testEngineOpts(),
			},
		}
	}

	cfg := base()
	cfg.Observability.Metrics = "statsd"
	require.ErrorContains(t, cfg.Validate(), `got "statsd"`)

	for _, kind := range []string{"", MetricsNone, MetricsPrometheus, MetricsOTLP} {
		cfg = base()
		cfg.Observability.Metrics = kind
		require.NoError(t, cfg.Validate(), kind)
	}

	shutdown, err := setupMeter(MetricsNone)
	require.NoError(t, err)
	require.Nil(t, shutdown)
}

func TestStoreMetricsCollectionAndScrape(t *testing.T) {
	ensureTestMeterProvider()

	cfg := Config{
		NodeID:            "node-metrics-single",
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
		Observability: ObservabilityConfig{
			Metrics:         MetricsPrometheus,
			MetricsInterval: 40 * time.Millisecond,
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

	// Wait for the periodic metrics collector to emit live shard/table/raftcoord gauges.
	require.Eventually(t, func() bool {
		runPrimaries, ok1 := gaugeValue(t, "inngest_statestore_shards", map[string]string{
			"shard_kind": "run",
			"role":       "primary",
			"mode":       "primary",
		})
		idemPrimaries, ok2 := gaugeValue(t, "inngest_statestore_shards", map[string]string{
			"shard_kind": "idem",
			"role":       "primary",
			"mode":       "primary",
		})
		tblVer, ok3 := gaugeValue(t, "inngest_statestore_table_version", nil)
		raftLeader, ok4 := gaugeValue(t, "inngest_statestore_raftcoord_raft_leader", nil)
		valid, ok5 := gaugeValue(t, "inngest_statestore_replica_skew_valid", map[string]string{"shard_kind": "run"})
		return ok1 && runPrimaries == 4 && ok2 && idemPrimaries == 2 && ok3 && tblVer >= 1 && ok4 && raftLeader == 1 && ok5 && valid == 1
	}, 5*time.Second, 25*time.Millisecond)

	underRun, ok := gaugeValue(t, "inngest_statestore_shards_under_replicated", map[string]string{"shard_kind": "run"})
	require.True(t, ok)
	require.Equal(t, int64(0), underRun)

	underIdem, ok := gaugeValue(t, "inngest_statestore_shards_under_replicated", map[string]string{"shard_kind": "idem"})
	require.True(t, ok)
	require.Equal(t, int64(0), underIdem)

	// Verify /metrics serves node operational and raftcoord families with low-cardinality tags only.
	wantFamilies := []string{
		"go_goroutines",
		"inngest_statestore_shards",
		"inngest_statestore_replica_skew",
		"inngest_statestore_replica_skew_valid",
		"inngest_statestore_replica_imbalanced_seconds",
		"inngest_statestore_replica_rebalance_last_success_timestamp_seconds",
		"inngest_statestore_replica_rebalance_blocked",
		"inngest_statestore_shards_under_replicated",
		"inngest_statestore_shards_single_copy",
		"inngest_statestore_primaries_not_open",
		"inngest_statestore_node_degraded",
		"inngest_statestore_table_version",
		"inngest_statestore_wal_bytes",
		"inngest_statestore_wal_segments",
		"inngest_statestore_rpc_connections",
		"inngest_statestore_rpc_in_flight",
		"inngest_statestore_live_records",
		"inngest_statestore_raftcoord_raft_leader",
		"inngest_statestore_raftcoord_raft_voters",
		"inngest_statestore_raftcoord_table_version",
	}
	ageFamilies := []string{
		"inngest_statestore_run_live_by_age",
		"inngest_statestore_run_live_bytes_by_age_bytes",
	}
	ageBuckets := []string{"0_5m", "5m_1h", "1h_6h", "6h_24h", "1d_7d", "7d_30d", "30d_90d", "90d_365d", "over_365d"}
	allowedLabels := []string{
		"shard_kind",
		"role",
		"mode",
		"kind",
		"status",
		"result",
		"op",
		"reason",
		"direction",
		"stage",
		"action",
		"state",
		"compression",
		"lane",
		"tier",
		"block_kind",
		"volume",
		"source",
		"le",
		"otel_scope_name",
		"otel_scope_version",
		"otel_scope_schema_url",
	}
	forbiddenValues := []string{"127.0.0.1", s.NodeID()}
	lockClasses := []string{"ready_hub", "prov_store", "queue_stripe", "queue_commit", "queue_cold_gate", "kv_stripe", "wal"}
	syncBounds := []string{"+Inf"}
	for _, bound := range wal.FsyncDurationBoundsUS {
		syncBounds = append(syncBounds, strconv.FormatInt(bound, 10))
	}

	families := scrapeMetrics(t, s.HTTPAddr())
	for _, want := range append(wantFamilies, ageFamilies...) {
		require.Contains(t, families, want, "/metrics missing %s", want)
	}
	for name, fam := range families {
		if !strings.HasPrefix(name, "inngest_statestore_") {
			continue
		}
		for _, m := range fam.GetMetric() {
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case "age":
					require.Contains(t, ageFamilies, name)
					require.Contains(t, ageBuckets, l.GetValue())
				case "lock":
					require.Equal(t, "inngest_statestore_lock_hold_max_nanoseconds", name)
					require.Contains(t, lockClasses, l.GetValue())
				case "stripe":
					require.True(t, strings.HasPrefix(name, "inngest_statestore_wal_stripe_"))
					require.Equal(t, "0", l.GetValue())
				case "upper_us":
					require.Equal(t, "inngest_statestore_wal_stripe_fsync_total", name)
					require.Contains(t, syncBounds, l.GetValue())
				default:
					require.Contains(t, allowedLabels, l.GetName(), "metric %s has unexpected label %s=%s", name, l.GetName(), l.GetValue())
				}
				for _, bad := range forbiddenValues {
					require.NotContains(t, l.GetValue(), bad, "metric %s leaked high-cardinality label %s=%s", name, l.GetName(), l.GetValue())
				}
			}
		}
	}

	// Stopping the store must zero out store and raftcoord leader gauges via shutdown flush.
	require.NoError(t, s.Stop(ctx))

	runPrimaries, ok := gaugeValue(t, "inngest_statestore_shards", map[string]string{
		"shard_kind": "run",
		"role":       "primary",
		"mode":       "primary",
	})
	require.True(t, ok)
	require.Equal(t, int64(0), runPrimaries)

	idemPrimaries, ok := gaugeValue(t, "inngest_statestore_shards", map[string]string{
		"shard_kind": "idem",
		"role":       "primary",
		"mode":       "primary",
	})
	require.True(t, ok)
	require.Equal(t, int64(0), idemPrimaries)

	tblVer, ok := gaugeValue(t, "inngest_statestore_table_version", nil)
	require.True(t, ok)
	require.Equal(t, int64(0), tblVer)

	walBytes, ok := gaugeValue(t, "inngest_statestore_wal_bytes", nil)
	require.True(t, ok)
	require.Equal(t, int64(0), walBytes)

	rpcConns, ok := gaugeValue(t, "inngest_statestore_rpc_connections", nil)
	require.True(t, ok)
	require.Equal(t, int64(0), rpcConns)

	raftLeader, ok := gaugeValue(t, "inngest_statestore_raftcoord_raft_leader", nil)
	require.True(t, ok)
	require.Equal(t, int64(0), raftLeader)

	valid, ok := gaugeValue(t, "inngest_statestore_replica_skew_valid", map[string]string{"shard_kind": "run"})
	require.True(t, ok)
	require.Zero(t, valid)
}

func TestStoreMetricsUnderReplicated(t *testing.T) {
	ensureTestMeterProvider()

	nodeIDs := []string{"ur-1", "ur-2", "ur-3"}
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
		s, err := New(Config{
			NodeID:            id,
			Admission:         AdmissionConfig{DisableDiskAdmission: true},
			AZ:                azs[i],
			BindAddr:          rpcAddrs[i],
			AdvertiseAddr:     rpcAddrs[i],
			RaftAddr:          raftAddrs[i],
			DataDir:           t.TempDir(),
			Peers:             peers,
			ShardCount:        3,
			IdemShardCount:    1,
			ReplicationFactor: 3,
			BootstrapExpect:   3,
			KeyTTL:            24 * time.Hour,
			Security: SecurityConfig{
				LoopbackOnly: true,
			},
			Observability: ObservabilityConfig{
				Metrics:         MetricsNone,
				MetricsInterval: time.Hour, // flushed explicitly below for deterministic assertions
			},
			Tuning: TuningConfig{
				LeaseTTL:       400 * time.Millisecond,
				MaxDrift:       50 * time.Millisecond,
				ReportInterval: 60 * time.Millisecond,
				StepInterval:   60 * time.Millisecond,
				EngineOpts:     testEngineOpts(),
				TuneRaft:       fastTestRaft,
			},
			Logger: logger.VoidLogger(),
		})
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
		require.NoError(t, s.WaitReady(ctx))
	}

	// Abruptly stop one non-leader node so surviving primaries shrink ISR below RF=3.
	victim := stores[0]
	for _, s := range stores {
		if !s.Coordinator().IsLeader() {
			victim = s
			break
		}
	}
	victim.CutDrain()
	require.NoError(t, victim.Stop(ctx))

	var primaryOwner *Store
	require.Eventually(t, func() bool {
		for _, s := range stores {
			if s == victim {
				continue
			}
			tbl := s.Coordinator().Table()
			if tbl == nil {
				continue
			}
			for _, sr := range tbl.ShardsForNode(s.NodeID()) {
				if sr.Primary == s.NodeID() && len(sr.InSync) < tbl.RF {
					primaryOwner = s
					return true
				}
			}
		}
		return false
	}, 10*time.Second, 50*time.Millisecond, "expected at least one shard to become under-replicated after stopping a follower")

	primaryOwner.FlushMetrics(ctx)

	underRun, okRun := gaugeValue(t, "inngest_statestore_shards_under_replicated", map[string]string{"shard_kind": "run"})
	underIdem, okIdem := gaugeValue(t, "inngest_statestore_shards_under_replicated", map[string]string{"shard_kind": "idem"})
	require.True(t, okRun)
	require.True(t, okIdem)
	require.Greater(t, underRun+underIdem, int64(0), "expected under-replicated shard gauge > 0 on primary owner")
}

func TestStoreKVMetricsEmission(t *testing.T) {
	ensureTestMeterProvider()

	cfg := Config{
		NodeID:            "node-kv-metrics",
		AZ:                "az-a",
		ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindKV),
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          reserveTCPAddr(t),
		HTTPAddr:          "127.0.0.1:0",
		DataDir:           t.TempDir(),
		ShardCount:        0,
		IdemShardCount:    0,
		KVShardCount:      2,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		Observability: ObservabilityConfig{
			Metrics:         MetricsPrometheus,
			MetricsInterval: 40 * time.Millisecond,
		},
		Admission: AdmissionConfig{
			DisableDiskAdmission: true,
		},
		Tuning: TuningConfig{
			KVUseMemEngine: true,
			ReportInterval: 50 * time.Millisecond,
			StepInterval:   100 * time.Millisecond,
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

	clTr := s.ClientTransport()
	defer func() { _ = clTr.Close() }()
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport: clTr,
		Seeds:     []string{s.AdvertiseAddr()},
	})
	require.NoError(t, err)
	_, err = client.RefreshTable(ctx)
	require.NoError(t, err)

	var tenant [32]byte
	tenant[0] = 7
	key, err := kvstore.NewKey(tenant, kvstore.KindValue, "metrics", "k1")
	require.NoError(t, err)
	_, err = client.KVSet(ctx, kvstore.SetReq{
		Key:   key,
		Value: []byte("metric-value"),
		TTL:   time.Hour,
	})
	require.NoError(t, err)
	require.NoError(t, s.Node().PersistKVCommitsNow())

	s.FlushMetrics(ctx)

	for _, name := range []string{
		"inngest_statestore_kv_overlay_bytes",
		"inngest_statestore_kv_overlay_budget_bytes",
		"inngest_statestore_kv_apply_lag_lsn",
		"inngest_statestore_kv_persist_latency_ms",
		"inngest_statestore_kv_persist_latency_us",
	} {
		_, ok := gaugeValue(t, name, nil)
		require.True(t, ok, "expected KV gauge %s to be emitted", name)
	}

	kvSetOps, ok := gaugeValue(t, "inngest_statestore_ops_total", map[string]string{
		"op":         "kv_set",
		"status":     "ok",
		"shard_kind": "kv",
	})
	require.True(t, ok, "expected inngest_statestore_ops_total for kv_set")
	require.GreaterOrEqual(t, kvSetOps, int64(1))

	persistHist, ok := histCount(t, "inngest_statestore_kv_persist_duration", nil)
	require.True(t, ok, "expected inngest_statestore_kv_persist_duration histogram")
	require.GreaterOrEqual(t, persistHist, uint64(1))

	families := scrapeMetrics(t, s.HTTPAddr())
	require.NotEmpty(t, families)

	// Stopping the store must zero KV and node operational gauges.
	s.CutDrain()
	require.NoError(t, s.Stop(ctx))
	for _, gaugeName := range []string{
		"inngest_statestore_kv_overlay_bytes",
		"inngest_statestore_kv_overlay_budget_bytes",
		"inngest_statestore_kv_apply_lag_lsn",
		"inngest_statestore_kv_persist_latency_ms",
		"inngest_statestore_kv_persist_latency_us",
		"inngest_statestore_wal_bytes",
		"inngest_statestore_rpc_connections",
	} {
		val, ok := gaugeValue(t, gaugeName, nil)
		require.True(t, ok, "expected zeroed gauge %s after stop", gaugeName)
		require.Equal(t, int64(0), val, "gauge %s should be 0 after stop", gaugeName)
	}
}

func TestRecordQueueFinalizeRearmsSwapAndUnconditionalPrune(t *testing.T) {
	var s Store
	tblA := new(queueengine.Table)
	tblB := new(queueengine.Table)
	tbl2 := new(queueengine.Table)
	tbl3 := new(queueengine.Table)

	// the first sample of a mount only sets the baseline.  shard 3 is a
	// follower.
	delta := s.recordQueueFinalizeRearms(map[uint32]queueRearmSample{
		1: {tbl: tblA, count: 3, primary: true, term: 1},
		2: {tbl: tbl2, count: 4, primary: true, term: 1},
		3: {tbl: tbl3, count: 9, term: 1},
	})
	require.Zero(t, delta)
	require.Len(t, s.lastQueueFinalizeRearms, 3)

	// primary increments on the same Table count.  follower increments never
	// count.
	delta = s.recordQueueFinalizeRearms(map[uint32]queueRearmSample{
		1: {tbl: tblA, count: 5, primary: true, term: 1},
		2: {tbl: tbl2, count: 4, primary: true, term: 1},
		3: {tbl: tbl3, count: 12, term: 1},
	})
	require.Equal(t, int64(2), delta)

	// a Table swap on shard 1 replays past rearms and only sets the baseline.
	// shard 3 is promoted, and the rearms it applied as a follower do not count.
	delta = s.recordQueueFinalizeRearms(map[uint32]queueRearmSample{
		1: {tbl: tblB, count: 7, primary: true, term: 1},
		2: {tbl: tbl2, count: 6, primary: true, term: 1},
		3: {tbl: tbl3, count: 15, primary: true, term: 2},
	})
	require.Equal(t, int64(2), delta)

	// shard 1 counts again on the new Table.  shard 3 counts after its first
	// primary sample.  shard 2 loses and regains primary in a new term while
	// the count moves, and that interval does not count.
	delta = s.recordQueueFinalizeRearms(map[uint32]queueRearmSample{
		1: {tbl: tblB, count: 8, primary: true, term: 1},
		2: {tbl: tbl2, count: 9, primary: true, term: 3},
		3: {tbl: tbl3, count: 16, primary: true, term: 2},
	})
	require.Equal(t, int64(2), delta)

	// a count that goes down on the same Table (restore in place) does not
	// count, and shard 2 unmounts.
	delta = s.recordQueueFinalizeRearms(map[uint32]queueRearmSample{
		1: {tbl: tblB, count: 2, primary: true, term: 1},
		3: {tbl: tbl3, count: 16, primary: true, term: 2},
	})
	require.Zero(t, delta)
	require.Len(t, s.lastQueueFinalizeRearms, 2)
	_, hasShard2 := s.lastQueueFinalizeRearms[2]
	require.False(t, hasShard2, "unmounted shard 2 must be pruned")

	// when all queue shards unmount, every entry and Table pointer is pruned.
	delta = s.recordQueueFinalizeRearms(nil)
	require.Zero(t, delta)
	require.Empty(t, s.lastQueueFinalizeRearms)
}
