package clusterfx

import (
	"context"
	"net/http"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
)

const (
	metricsPkgName         = "statestore"
	defaultMetricsInterval = time.Second
)

// setupMeter configures the global meter provider for Config.Metrics. It
// returns nil when metrics are disabled. For MetricsPrometheus, the Prometheus
// exporter registers with the default registry and should only be initialized
// once per process.
func setupMeter(kind string) (func(), error) {
	switch kind {
	case MetricsPrometheus:
		return metrics.MeterSetup(metricsPkgName, metrics.MeterTypePrometheus)
	case MetricsOTLP:
		return metrics.MeterSetup(metricsPkgName, metrics.MeterTypeOTLP)
	default:
		return nil, nil
	}
}

// metricsHandler serves every metric family from g in the Prometheus
// exposition format negotiated with the scraper.
func metricsHandler(g prometheus.Gatherer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		families, err := g.Gather()
		if err != nil && len(families) == 0 {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		format := expfmt.Negotiate(r.Header)
		w.Header().Set("Content-Type", string(format))
		enc := expfmt.NewEncoder(w, format)
		for _, f := range families {
			if err := enc.Encode(f); err != nil {
				return
			}
		}
	})
}

// FlushMetrics exports the storage node's operational metrics and flushes the
// embedded Raft coordinator's metrics when present.
func (s *Store) FlushMetrics(ctx context.Context) {
	open := s.startedFlag.Load() && !s.closed.Load()
	s.flushMetrics(ctx, open)
}

func (s *Store) metricsLoop(ctx context.Context) {
	interval := s.cfg.MetricsInterval
	if interval <= 0 {
		interval = defaultMetricsInterval
	}
	s.flushMetrics(ctx, true)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			// Emit zeroed gauges on shutdown and flush coordinator deltas so a
			// host process that continues running does not retain stale values.
			s.flushMetrics(context.Background(), false)
			return
		case <-tick.C:
			s.flushMetrics(ctx, true)
		}
	}
}

func (s *Store) flushMetrics(ctx context.Context, open bool) {
	if node := s.nodePtr.Load(); node != nil {
		node.FlushMetrics(ctx, open)
	}
	if rc := s.raftCoordPtr.Load(); rc != nil {
		rc.FlushMetrics(ctx)
	}
}

func shardKindLabel(k cluster.ShardKind) string {
	switch k {
	case cluster.ShardKindRun:
		return cluster.ShardKindRun.String()
	case cluster.ShardKindIdem:
		return cluster.ShardKindIdem.String()
	case cluster.ShardKindKV:
		return cluster.ShardKindKV.String()
	default:
		return "unknown"
	}
}
