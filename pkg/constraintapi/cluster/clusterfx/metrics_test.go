package clusterfx

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/inngest/inngest/pkg/logger"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/require"
)

// TestMetricsScrape forms a cluster of three nodes in this process, sends
// some requests, and reads /metrics of the node with MetricsPrometheus.  the
// page has the metrics of the store and of the Go runtime.  every tag of a
// store metric is one of a short list of keys and carries no node name and
// no address.
func TestMetricsScrape(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	cfgs := testConfigs(t, 3, 3, 4, 3)
	cfgs[0].Metrics = MetricsPrometheus
	var nodes []*testNode
	for _, cfg := range cfgs {
		nodes = append(nodes, startNode(t, cfg))
	}
	waitReady(t, "formation", nodes)
	require.Equal(t, "404 404 page not found", nodes[1].probe("/metrics"))

	cl, err := cluster.NewClient(cluster.ClientConfig{
		Transport: tcp.New(),
		Seeds:     seedsOf(nodes),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cl.Close() })
	for _, a := range accounts(tableOf(ctx, t, nodes), 2) {
		_, err := a.acquire(ctx, cl)
		require.NoError(t, err)
	}

	want := []string{
		"go_goroutines",
		"inngest_constraintstore_node_open",
		"inngest_constraintstore_node_ready",
		"inngest_constraintstore_node_unready",
		"inngest_constraintstore_shards",
		"inngest_constraintstore_raft_leader",
		"inngest_constraintstore_raft_voters",
		"inngest_constraintstore_table_version",
		"inngest_constraintstore_controller_live_nodes",
		"inngest_constraintstore_transport_connections",
		"inngest_constraintstore_server_requests_total",
		"inngest_constraintstore_discovery_rounds_total",
	}
	allowed := []string{
		"operation",
		"commit_level",
		"result",
		"status",
		"role",
		"reason",
		"kind",
		"stage",
		"shard",
		"attempt",
		"location",
		"service",
		"run_processing_mode",
		"limiting_constraint",
		"constraint",
		// the Prometheus exporter adds these to every series.
		"otel_scope_name",
		"otel_scope_version",
		"otel_scope_schema_url",
	}
	forbidden := []string{"127.0.0.1"}
	for _, n := range nodes {
		forbidden = append(forbidden, n.name)
	}

	var missing []string
	deadline := time.Now().Add(testWait)
	for {
		families := scrape(t, cfgs[0].HealthAddr)
		missing = missing[:0]
		for _, name := range want {
			if _, ok := families[name]; !ok {
				missing = append(missing, name)
			}
		}
		if len(missing) == 0 {
			for name, f := range families {
				if !strings.HasPrefix(name, "inngest_constraint") {
					continue
				}
				for _, m := range f.GetMetric() {
					for _, l := range m.GetLabel() {
						require.Contains(t, allowed, l.GetName(), "metric %s has tag %s=%s", name, l.GetName(), l.GetValue())
						for _, f := range forbidden {
							require.NotContains(t, l.GetValue(), f, "metric %s has tag %s=%s", name, l.GetName(), l.GetValue())
						}
					}
				}
			}
			return
		}
		require.False(t, time.Now().After(deadline), "/metrics has no %s", strings.Join(missing, ", "))
		time.Sleep(100 * time.Millisecond)
	}
}

// scrape reads /metrics on addr.
func scrape(t *testing.T, addr string) map[string]*dto.MetricFamily {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/metrics")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var p expfmt.TextParser
	families, err := p.TextToMetricFamilies(resp.Body)
	require.NoError(t, err)
	return families
}

func TestMetricsConfig(t *testing.T) {
	cfg := testConfigs(t, 1, 1, 1, 1)[0]
	cfg.Metrics = "statsd"
	require.ErrorContains(t, cfg.defaults(), `not "statsd"`)
	for _, kind := range []string{"", MetricsNone, MetricsPrometheus, MetricsOTLP} {
		cfg.Metrics = kind
		require.NoError(t, cfg.defaults(), kind)
	}
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestReadyAndBootstrapLogs(t *testing.T) {
	cfgs := testConfigs(t, 3, 3, 4, 3)
	var logs syncLogBuffer
	logr := logger.FromSlog(slog.New(slog.NewTextHandler(&logs, nil)), slog.LevelInfo)
	for i := range cfgs {
		cfgs[i].Logger = logr
	}
	var nodes []*testNode
	for _, cfg := range cfgs {
		nodes = append(nodes, startNode(t, cfg))
	}
	waitReady(t, "formation", nodes)

	require.Eventually(t, func() bool {
		out := logs.String()
		return strings.Contains(out, "raft: bootstrapped cluster") &&
			strings.Count(out, "constraint store node ready") == 3
	}, testWait, 50*time.Millisecond, logs.String())
}
