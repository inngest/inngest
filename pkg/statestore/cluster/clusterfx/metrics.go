package clusterfx

import (
	"context"
	"net/http"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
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

type queueRearmSample struct {
	tbl   *stqueue.Table
	count uint64
}

var (
	allShardKinds = []string{
		cluster.ShardKindRun.String(),
		cluster.ShardKindIdem.String(),
		cluster.ShardKindKV.String(),
		cluster.ShardKindQueue.String(),
	}
	baseShardGaugeKeys = []shardGaugeKey{
		{shardKind: cluster.ShardKindRun.String(), role: "primary", mode: cluster.ModePrimary.String()},
		{shardKind: cluster.ShardKindRun.String(), role: "follower", mode: cluster.ModeFollower.String()},
		{shardKind: cluster.ShardKindIdem.String(), role: "primary", mode: cluster.ModePrimary.String()},
		{shardKind: cluster.ShardKindIdem.String(), role: "follower", mode: cluster.ModeFollower.String()},
		{shardKind: cluster.ShardKindKV.String(), role: "primary", mode: cluster.ModePrimary.String()},
		{shardKind: cluster.ShardKindKV.String(), role: "follower", mode: cluster.ModeFollower.String()},
		{shardKind: cluster.ShardKindQueue.String(), role: "primary", mode: cluster.ModePrimary.String()},
		{shardKind: cluster.ShardKindQueue.String(), role: "follower", mode: cluster.ModeFollower.String()},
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

	s.flushKVMetrics(ctx, open)
	s.flushQueueMetrics(ctx, open)

	if rc := s.raftCoordPtr.Load(); rc != nil {
		rc.FlushMetrics(ctx)
	}
}

func (s *Store) flushKVMetrics(ctx context.Context, open bool) {
	var (
		kv                 cluster.KVNodeMetrics
		pressureWakesDelta int64
		persistErrorsDelta int64
		sweepRunsDelta     int64
		sweepDeletedDelta  int64
		sweepErrorsDelta   int64
	)
	if node := s.nodePtr.Load(); node != nil {
		kv = node.KVMetrics()
		s.metricsMu.Lock()
		prev := s.lastKVMetrics
		if kv.OverlayPressureWakes >= prev.OverlayPressureWakes {
			pressureWakesDelta = int64(kv.OverlayPressureWakes - prev.OverlayPressureWakes)
		}
		if kv.PersistErrors >= prev.PersistErrors {
			persistErrorsDelta = int64(kv.PersistErrors - prev.PersistErrors)
		}
		if kv.SweepPasses >= prev.SweepPasses {
			sweepRunsDelta = int64(kv.SweepPasses - prev.SweepPasses)
		}
		if kv.SweepKeysDeleted >= prev.SweepKeysDeleted {
			sweepDeletedDelta = int64(kv.SweepKeysDeleted - prev.SweepKeysDeleted)
		}
		if kv.SweepErrors >= prev.SweepErrors {
			sweepErrorsDelta = int64(kv.SweepErrors - prev.SweepErrors)
		}
		s.lastKVMetrics = kv
		s.metricsMu.Unlock()
	}

	var (
		overlayBytes     int64
		applyLagLSN      int64
		persistLatencyMS int64
	)
	if open {
		overlayBytes = kv.OverlayBytes
		applyLagLSN = int64(kv.MaxApplyLagLSN)
		persistLatencyMS = time.Duration(kv.LastPersistLatencyNS).Milliseconds()
	}

	metrics.RecordCounterMetric(ctx, pressureWakesDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_kv_overlay_pressure_wakes_total",
		Description: "Total number of KV overlay-pressure commit-persist wake signals",
	})
	metrics.RecordGaugeMetric(ctx, overlayBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_kv_overlay_bytes",
		Description: "Current total KV overlay bytes across mounted KV shards",
		Unit:        "By",
	})
	metrics.RecordGaugeMetric(ctx, applyLagLSN, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_kv_apply_lag_lsn",
		Description: "Maximum committed-minus-applied LSN lag across mounted KV shards",
	})
	metrics.RecordGaugeMetric(ctx, persistLatencyMS, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_kv_persist_latency_ms",
		Description: "Duration in milliseconds of the most recent KV commit checkpoint persist",
		Unit:        "ms",
	})
	metrics.RecordCounterMetric(ctx, persistErrorsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_kv_persist_errors_total",
		Description: "Total number of failed KV commit checkpoint persist calls",
	})
	metrics.RecordCounterMetric(ctx, sweepRunsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_kv_sweep_runs_total",
		Description: "Total number of KV TTL sweep passes executed on primary shards",
	})
	metrics.RecordCounterMetric(ctx, sweepDeletedDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_kv_sweep_keys_deleted_total",
		Description: "Total number of expired KV keys deleted by TTL sweep passes",
	})
	metrics.RecordCounterMetric(ctx, sweepErrorsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_kv_sweep_errors_total",
		Description: "Total number of unexpected KV TTL sweep errors",
	})
}

func (s *Store) flushQueueMetrics(ctx context.Context, open bool) {
	var (
		claimWorkActive        int64
		claimWorkRejectedDelta int64
		overlayBytes           int64
		overlayBudgetBytes     int64
		maxApplyLagLSN         uint64
		maxPersistLagLSN       uint64
		maxCheckpointLagLSN    uint64
		unhealthyShards        int64
		finalizeRearmsDelta    int64
		finalizeReservedBytes  int64
	)

	if node := s.nodePtr.Load(); node != nil {
		rejected := node.ClaimWorkLimitRejected()
		s.metricsMu.Lock()
		if rejected >= s.lastQueueClaimWorkRejected {
			claimWorkRejectedDelta = int64(rejected - s.lastQueueClaimWorkRejected)
		}
		s.lastQueueClaimWorkRejected = rejected
		s.metricsMu.Unlock()

		var (
			shardRearms map[uint32]queueRearmSample
			hasTable    bool
		)
		if s.coord != nil {
			if tbl := s.coord.Table(); tbl != nil {
				hasTable = true
				for _, sid := range tbl.QueueShardIDs {
					qs := node.QueueShard(sid)
					if qs == nil {
						continue
					}
					if qt := qs.Table(); qt != nil {
						if shardRearms == nil {
							shardRearms = make(map[uint32]queueRearmSample, len(tbl.QueueShardIDs))
						}
						shardRearms[sid] = queueRearmSample{
							tbl:   qt,
							count: qt.FinalizeRearmCount(),
						}
					}

					if !open {
						continue
					}
					overlayBytes += qs.OverlayBytes()
					overlayBudgetBytes += qs.OverlayBudget()
					finalizeReservedBytes += qs.ReservedFinalizeBytes()

					committed := qs.CommittedLSN()
					applied := qs.AppliedLSN()
					if committed > applied {
						if lag := committed - applied; lag > maxApplyLagLSN {
							maxApplyLagLSN = lag
						}
					}
					persisted := qs.PersistedCommitLSN()
					if committed > persisted {
						if lag := committed - persisted; lag > maxPersistLagLSN {
							maxPersistLagLSN = lag
						}
					}
					durable := qs.DurableLSN()
					ckpt := qs.LastCheckpointLSN()
					if durable > ckpt {
						if lag := durable - ckpt; lag > maxCheckpointLagLSN {
							maxCheckpointLagLSN = lag
						}
					}
					if qs.UnhealthyError() != nil {
						unhealthyShards++
					}
				}
			}
		}

		if open {
			claimWorkActive = node.ClaimWorkActive()
		}

		if hasTable {
			finalizeRearmsDelta = s.recordQueueFinalizeRearms(shardRearms)
		}
	}

	metrics.RecordGaugeMetric(ctx, claimWorkActive, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_claim_work_active",
		Description: "Current number of active ClaimWork long-poll RPCs on this node",
	})
	metrics.RecordCounterMetric(ctx, claimWorkRejectedDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_claim_work_limit_rejected_total",
		Description: "Total number of ClaimWork RPCs rejected due to the node-wide ClaimWorkLimit",
	})
	metrics.RecordGaugeMetric(ctx, overlayBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_overlay_bytes",
		Description: "Current total queue overlay bytes across mounted queue shards",
		Unit:        "By",
	})
	metrics.RecordGaugeMetric(ctx, overlayBudgetBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_overlay_budget_bytes",
		Description: "Total configured queue overlay budget bytes across mounted queue shards",
		Unit:        "By",
	})
	metrics.RecordGaugeMetric(ctx, int64(maxApplyLagLSN), metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_apply_lag_lsn",
		Description: "Maximum committed-minus-applied LSN lag across mounted queue shards",
	})
	metrics.RecordGaugeMetric(ctx, int64(maxPersistLagLSN), metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_persist_lag_lsn",
		Description: "Maximum committed-minus-persisted LSN lag across mounted queue shards",
	})
	metrics.RecordGaugeMetric(ctx, int64(maxCheckpointLagLSN), metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_checkpoint_lag_lsn",
		Description: "Maximum durable-minus-checkpoint LSN lag across mounted queue shards",
	})
	metrics.RecordGaugeMetric(ctx, unhealthyShards, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_unhealthy_shards",
		Description: "Number of mounted queue shards reporting a fatal unhealthy error",
	})
	metrics.RecordCounterMetric(ctx, finalizeRearmsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_finalize_rearms_total",
		Description: "Total number of finalize job re-arms caused by jobs enqueued after F was emitted",
	})
	metrics.RecordGaugeMetric(ctx, finalizeReservedBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_finalize_reserved_bytes",
		Description: "Current total off-heap arena bytes reserved for pending finalize jobs across mounted queue shards",
		Unit:        "By",
	})
}

func (s *Store) recordQueueFinalizeRearms(shardRearms map[uint32]queueRearmSample) int64 {
	var delta int64
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()

	if len(shardRearms) == 0 {
		clear(s.lastQueueFinalizeRearms)
		return 0
	}
	if s.lastQueueFinalizeRearms == nil {
		s.lastQueueFinalizeRearms = make(map[uint32]queueRearmSample, len(shardRearms))
	}
	for sid, cur := range shardRearms {
		prev, ok := s.lastQueueFinalizeRearms[sid]
		if ok && prev.tbl == cur.tbl {
			if cur.count >= prev.count {
				delta += int64(cur.count - prev.count)
			}
		} else {
			// New shard mount or underlying *stqueue.Table was replaced (e.g. snapshot install);
			// count all rearms observed on this Table instance.
			delta += int64(cur.count)
		}
		s.lastQueueFinalizeRearms[sid] = cur
	}
	for sid := range s.lastQueueFinalizeRearms {
		if _, ok := shardRearms[sid]; !ok {
			delete(s.lastQueueFinalizeRearms, sid)
		}
	}
	return delta
}

func shardKindLabel(k cluster.ShardKind) string {
	switch k {
	case cluster.ShardKindRun:
		return cluster.ShardKindRun.String()
	case cluster.ShardKindIdem:
		return cluster.ShardKindIdem.String()
	case cluster.ShardKindKV:
		return cluster.ShardKindKV.String()
	case cluster.ShardKindQueue:
		return cluster.ShardKindQueue.String()
	default:
		return "unknown"
	}
}
