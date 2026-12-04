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

type shardGaugeKey struct {
	shardKind string
	role      string
	mode      string
}

var (
	allShardKinds = []string{
		cluster.ShardKindRun.String(),
		cluster.ShardKindIdem.String(),
		cluster.ShardKindKV.String(),
	}
	baseShardGaugeKeys = []shardGaugeKey{
		{shardKind: cluster.ShardKindRun.String(), role: "primary", mode: cluster.ModePrimary.String()},
		{shardKind: cluster.ShardKindRun.String(), role: "follower", mode: cluster.ModeFollower.String()},
		{shardKind: cluster.ShardKindIdem.String(), role: "primary", mode: cluster.ModePrimary.String()},
		{shardKind: cluster.ShardKindIdem.String(), role: "follower", mode: cluster.ModeFollower.String()},
		{shardKind: cluster.ShardKindKV.String(), role: "primary", mode: cluster.ModePrimary.String()},
		{shardKind: cluster.ShardKindKV.String(), role: "follower", mode: cluster.ModeFollower.String()},
	}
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

// FlushMetrics emits the store's current shard and routing-table gauges and
// flushes the embedded Raft coordinator's metrics when present.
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
	counts := make(map[shardGaugeKey]int64, len(baseShardGaugeKeys))
	for _, k := range baseShardGaugeKeys {
		counts[k] = 0
	}
	underReplicated := make(map[string]int64, len(allShardKinds))
	for _, kind := range allShardKinds {
		underReplicated[kind] = 0
	}

	var tableVersion int64
	if open && s.coord != nil {
		if tbl := s.coord.Table(); tbl != nil {
			tableVersion = int64(tbl.Version)
			node := s.nodePtr.Load()
			for _, sr := range tbl.ShardsForNode(s.cfg.NodeID) {
				kind := shardKindLabel(sr.Kind)
				role := "follower"
				if sr.Primary == s.cfg.NodeID {
					role = "primary"
					if tbl.RF > 0 && len(sr.InSync) < tbl.RF {
						underReplicated[kind]++
					}
				}
				mode := "unmounted"
				if node != nil {
					if rep := node.Replica(sr.ShardID); rep != nil {
						mode = rep.Mode().String()
					}
				}
				counts[shardGaugeKey{
					shardKind: kind,
					role:      role,
					mode:      mode,
				}]++
			}
		}
	}

	s.metricsMu.Lock()
	if s.emittedShardKeys == nil {
		s.emittedShardKeys = make(map[shardGaugeKey]struct{}, len(counts))
	}
	for k := range s.emittedShardKeys {
		if _, ok := counts[k]; !ok {
			counts[k] = 0
		}
	}
	for k := range counts {
		s.emittedShardKeys[k] = struct{}{}
	}
	s.metricsMu.Unlock()

	for k, v := range counts {
		metrics.GaugeStatestoreShards(ctx, v, metrics.GaugeOpt{
			PkgName: metricsPkgName,
			Tags: map[string]any{
				"shard_kind": k.shardKind,
				"role":       k.role,
				"mode":       k.mode,
			},
		})
	}
	for _, kind := range allShardKinds {
		metrics.GaugeStatestoreShardsUnderReplicated(ctx, underReplicated[kind], metrics.GaugeOpt{
			PkgName: metricsPkgName,
			Tags: map[string]any{
				"shard_kind": kind,
			},
		})
	}
	metrics.GaugeStatestoreTableVersion(ctx, tableVersion, metrics.GaugeOpt{
		PkgName: metricsPkgName,
	})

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
