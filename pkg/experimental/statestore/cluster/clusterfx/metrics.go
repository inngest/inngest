package clusterfx

import (
	"context"
	"net/http"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
)

const (
	metricsPkgName         = "statestore"
	defaultMetricsInterval = time.Second
)

type queueRearmSample struct {
	tbl     *queueengine.Table
	count   uint64
	primary bool
	term    uint64
}

// setupMeter configures the global meter provider for ObservabilityConfig.Metrics. It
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
	interval := s.cfg.Observability.MetricsInterval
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
	s.flushQueueMetrics(ctx, open)
	s.flushQueueV2Metrics(ctx, open)
	if !s.cfg.Tuning.QueueV2 {
		// queue v2 has no run tracker digest, no reconcile pass and no cold gate.
		// a constant 0 here would report checks that never ran as passed.
		s.flushQueueRunTrackerMetrics(ctx, open)
		s.flushQueueColdGateMetrics(ctx, open)
	}
	if rc := s.raftCoordPtr.Load(); rc != nil {
		rc.FlushMetrics(ctx)
	}
}

func (s *Store) flushQueueMetrics(ctx context.Context, open bool) {
	var (
		claimWorkActive            int64
		claimWorkRejectedDelta     int64
		overlayBytes               int64
		overlayBudgetBytes         int64
		maxApplyLagLSN             uint64
		maxPersistLagLSN           uint64
		maxCheckpointLagLSN        uint64
		maxWALReclaimLagLSN        uint64
		unhealthyShards            int64
		finalizeRearmsDelta        int64
		finalizeReservedBytes      int64
		finalizePoolAllocatedBytes int64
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
						qg := node.QueueGroup(sid)
						if qg == nil || !open {
							continue
						}
						overlayBytes += qg.OverlayBytes()
						overlayBudgetBytes += qg.OverlayBudget()
						committed := qg.CommittedLSN()
						applied := qg.AppliedLSN()
						if committed > applied {
							if lag := committed - applied; lag > maxApplyLagLSN {
								maxApplyLagLSN = lag
							}
						}
						persisted := qg.PersistedCommitLSN()
						if committed > persisted {
							if lag := committed - persisted; lag > maxPersistLagLSN {
								maxPersistLagLSN = lag
							}
						}
						durable := qg.DurableLSN()
						ckpt := qg.LastCheckpointLSN()
						if durable > ckpt {
							if lag := durable - ckpt; lag > maxCheckpointLagLSN {
								maxCheckpointLagLSN = lag
							}
						}
						if lag := qg.WALReclaimLag(max(durable, committed, applied)); lag > maxWALReclaimLagLSN {
							maxWALReclaimLagLSN = lag
						}
						if qg.UnhealthyError() != nil {
							unhealthyShards++
						}
						continue
					}
					// every replica applies the same finalize records.  only the
					// primary reports finalize metrics, or a sum across nodes counts
					// each rearm and each reserved byte once per replica.
					var (
						primary bool
						term    uint64
					)
					if rep := node.Replica(sid); rep != nil {
						primary = rep.Mode() == cluster.ModePrimary
						term = rep.CurrentTerm()
					}
					if qt := qs.Table(); qt != nil {
						if shardRearms == nil {
							shardRearms = make(map[uint32]queueRearmSample, len(tbl.QueueShardIDs))
						}
						shardRearms[sid] = queueRearmSample{
							tbl:     qt,
							count:   qt.FinalizeRearmCount(),
							primary: primary,
							term:    term,
						}
					}

					if !open {
						continue
					}
					overlayBytes += qs.OverlayBytes()
					overlayBudgetBytes += qs.OverlayBudget()
					if primary {
						finalizeReservedBytes += qs.ReservedFinalizeBytes()
						finalizePoolAllocatedBytes += qs.FinalizePoolAllocatedBytes()
					}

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
	metrics.RecordGaugeMetric(ctx, int64(maxWALReclaimLagLSN), metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_wal_reclaim_lag_lsn",
		Description: "Maximum WAL reclaim lag in GroupLSNs across mounted Queue v2 groups",
	})
	metrics.RecordGaugeMetric(ctx, unhealthyShards, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_unhealthy_shards",
		Description: "Number of mounted queue shards reporting a fatal unhealthy error",
	})
	if s.cfg.Tuning.QueueV2 {
		// only the legacy table has the finalize values below.
		return
	}
	metrics.RecordCounterMetric(ctx, finalizeRearmsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_finalize_rearms_total",
		Description: "Total number of finalize job re-arms caused by jobs enqueued after F was emitted",
	})
	metrics.RecordGaugeMetric(ctx, finalizeReservedBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_finalize_reserved_bytes",
		Description: "Current total user-data off-heap arena bytes reserved for pending finalize jobs across mounted queue shards",
		Unit:        "By",
	})
	metrics.RecordGaugeMetric(ctx, finalizePoolAllocatedBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_finalize_pool_allocated_bytes",
		Description: "Current total off-heap finalize slab pool bytes allocated for live finalize jobs across mounted queue shards",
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
		// a sample adds rearms only when this replica was primary in the same
		// term on the same Table at both samples.  a new Table, a restore and a
		// replay apply past records again, and a promoted follower already
		// applied rearms that the old primary reported.  any other sample only
		// sets the baseline, so rearms applied between the last sample and a
		// promotion are not reported.
		prev, ok := s.lastQueueFinalizeRearms[sid]
		if ok && cur.primary && prev.primary && prev.tbl == cur.tbl && prev.term == cur.term && cur.count >= prev.count {
			delta += int64(cur.count - prev.count)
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

// queueRunTrackerSample is one shard's run tracker stats at one metrics flush.
type queueRunTrackerSample struct {
	tbl     *queueengine.Table
	primary bool
	term    uint64
	stats   queueengine.RunTrackerStats
}

// queueRunTrackerTotals contains the run tracker values that one flush emits.
type queueRunTrackerTotals struct {
	trackedRuns         int64
	finalizeOnEmpty     int64
	finalizingRuns      int64
	pendingFinalizeJobs int64
	queuedFinalize      int64
	oldestQueuedAgeMS   int64
	repairs             map[uint8]int64
	anomalies           map[uint8]int64
	checkFailures       map[uint8]int64
	digestMismatches    int64
	undercounts         int64
}

// flushQueueRunTrackerMetrics emits the run tracker gauges and counters.
// every replica applies the same records, so gauges and the repair, anomaly
// and check failure counters come only from primaries.  digest mismatches
// come from every replica, because a mismatch shows on the follower.
// undercounts come from the replica that answered the finalize job's run
// inspection, which is not replicated.
func (s *Store) flushQueueRunTrackerMetrics(ctx context.Context, open bool) {
	samples := make(map[uint32]queueRunTrackerSample)
	totals := queueRunTrackerTotals{
		repairs:       make(map[uint8]int64, len(queueengine.ReconcileKinds)),
		anomalies:     make(map[uint8]int64, len(queueengine.RunTrackerAnomalyKinds)),
		checkFailures: make(map[uint8]int64, len(queueengine.ReconcileKinds)),
	}
	if node := s.nodePtr.Load(); node != nil && s.coord != nil {
		if tbl := s.coord.Table(); tbl != nil {
			for _, sid := range tbl.QueueShardIDs {
				qs := node.QueueShard(sid)
				if qs == nil {
					continue
				}
				qt := qs.Table()
				if qt == nil {
					continue
				}
				var (
					primary bool
					term    uint64
				)
				if rep := node.Replica(sid); rep != nil {
					primary = rep.Mode() == cluster.ModePrimary
					term = rep.CurrentTerm()
				}
				st := qt.RunTrackerStats()
				samples[sid] = queueRunTrackerSample{
					tbl:     qt,
					primary: primary,
					term:    term,
					stats:   st,
				}
				if !open || !primary {
					continue
				}
				totals.trackedRuns += int64(st.TrackedRuns)
				totals.finalizeOnEmpty += int64(st.FinalizeOnEmptyRuns)
				totals.finalizingRuns += int64(st.FinalizingRuns)
				totals.pendingFinalizeJobs += int64(st.PendingFinalizeJobs)
				if st.QueuedFinalizeJobs > 0 {
					totals.queuedFinalize += st.QueuedFinalizeJobs
					if st.OldestQueuedFinalizeAtMS > 0 {
						age := qt.EffectiveNowMS(time.Now().UnixMilli()) - st.OldestQueuedFinalizeAtMS
						if age > totals.oldestQueuedAgeMS {
							totals.oldestQueuedAgeMS = age
						}
					}
				}
			}
		}
	}
	s.recordQueueRunTrackerDeltas(samples, &totals)

	metrics.RecordGaugeMetric(ctx, totals.trackedRuns, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_tracked_runs",
		Description: "Current number of runs in the queue run tracker across primary queue shards",
	})
	metrics.RecordGaugeMetric(ctx, totals.finalizeOnEmpty, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_finalize_on_empty_runs",
		Description: "Current number of tracked runs that get a finalize job when they have no jobs, across primary queue shards",
	})
	metrics.RecordGaugeMetric(ctx, totals.finalizingRuns, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_finalizing_runs",
		Description: "Current number of tracked runs with a live finalize job across primary queue shards",
	})
	metrics.RecordGaugeMetric(ctx, totals.pendingFinalizeJobs, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_pending_finalize_jobs",
		Description: "Current number of finalized runs staged in the pending-finalize queue awaiting finalize slab pool slots across primary queue shards",
	})
	metrics.RecordGaugeMetric(ctx, totals.queuedFinalize, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_finalize_jobs_queued",
		Description: "Number of finalize jobs waiting in the hot window or L0 at the last full scan, across primary queue shards",
	})
	metrics.RecordGaugeMetric(ctx, totals.oldestQueuedAgeMS, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_finalize_oldest_queued_age_ms",
		Description: "Time since the earliest due time of a queued finalize job at the last full scan, across primary queue shards",
		Unit:        "ms",
	})
	for _, kind := range queueengine.ReconcileKinds {
		metrics.RecordCounterMetric(ctx, totals.repairs[kind], metrics.CounterOpt{
			PkgName:     metricsPkgName,
			MetricName:  "statestore_queue_run_tracker_repairs_total",
			Description: "Total number of run tracker repairs applied by reconcile records, by repair kind",
			Tags: map[string]any{
				"kind": queueengine.ReconcileKindName(kind),
			},
		})
		metrics.RecordCounterMetric(ctx, totals.checkFailures[kind], metrics.CounterOpt{
			PkgName:     metricsPkgName,
			MetricName:  "statestore_queue_run_tracker_check_failures_total",
			Description: "Total number of run tracker and table disagreements found by the reconcile pass, by repair kind",
			Tags: map[string]any{
				"kind": queueengine.ReconcileKindName(kind),
			},
		})
	}
	for _, kind := range queueengine.RunTrackerAnomalyKinds {
		metrics.RecordCounterMetric(ctx, totals.anomalies[kind], metrics.CounterOpt{
			PkgName:     metricsPkgName,
			MetricName:  "statestore_queue_run_tracker_anomalies_total",
			Description: "Total number of run tracker anomalies found in apply, by anomaly kind",
			Tags: map[string]any{
				"kind": queueengine.RunTrackerAnomalyName(kind),
			},
		})
	}
	metrics.RecordCounterMetric(ctx, totals.digestMismatches, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_run_tracker_digest_mismatches_total",
		Description: "Total number of tracker digest records whose digest differed from this replica's digest at the same LSN",
	})
	metrics.RecordCounterMetric(ctx, totals.undercounts, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_run_tracker_undercounts_total",
		Description: "Total number of finalize run inspections that found live jobs the run tracker does not count",
	})
}

// recordQueueRunTrackerDeltas adds the counter deltas since the last flush to
// totals and stores samples as the next baseline.  a repair, anomaly or check
// failure delta counts only when the replica was primary in the same term on
// the same Table at both samples, so a promoted follower, a restore and a
// replay do not report records again.  a digest mismatch or undercount delta
// counts when the Table is the same at both samples.
func (s *Store) recordQueueRunTrackerDeltas(samples map[uint32]queueRunTrackerSample, totals *queueRunTrackerTotals) {
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()
	if s.lastQueueRunTracker == nil {
		s.lastQueueRunTracker = make(map[uint32]queueRunTrackerSample, len(samples))
	}
	for sid, cur := range samples {
		prev, ok := s.lastQueueRunTracker[sid]
		s.lastQueueRunTracker[sid] = cur
		if !ok || prev.tbl != cur.tbl {
			continue
		}
		if d := cur.stats.DigestMismatches; d >= prev.stats.DigestMismatches {
			totals.digestMismatches += int64(d - prev.stats.DigestMismatches)
		}
		if d := cur.stats.Undercounts; d >= prev.stats.Undercounts {
			totals.undercounts += int64(d - prev.stats.Undercounts)
		}
		if !cur.primary || !prev.primary || prev.term != cur.term {
			continue
		}
		for _, kind := range queueengine.ReconcileKinds {
			if c, p := cur.stats.Repairs[kind], prev.stats.Repairs[kind]; c >= p {
				totals.repairs[kind] += int64(c - p)
			}
			if c, p := cur.stats.Found[kind], prev.stats.Found[kind]; c >= p {
				totals.checkFailures[kind] += int64(c - p)
			}
		}
		for _, kind := range queueengine.RunTrackerAnomalyKinds {
			if c, p := cur.stats.Anomalies[kind], prev.stats.Anomalies[kind]; c >= p {
				totals.anomalies[kind] += int64(c - p)
			}
		}
	}
	for sid := range s.lastQueueRunTracker {
		if _, ok := samples[sid]; !ok {
			delete(s.lastQueueRunTracker, sid)
		}
	}
}

// queueColdGateSample is one shard's cold gate stats at one metrics flush.
type queueColdGateSample struct {
	tbl   *queueengine.Table
	stats queueengine.ColdGateStats
}

// flushQueueColdGateMetrics emits the coldGateMu phase times and the pending
// index deletes across the mounted queue shards.  every replica runs its own
// checkpoints and index deletes, so primaries and followers both report.
// /debug/shards reports the same values for each shard.
func (s *Store) flushQueueColdGateMetrics(ctx context.Context, open bool) {
	var deltas, gauges queueengine.ColdGateStats
	var epochLag int64
	if node := s.nodePtr.Load(); node != nil && s.coord != nil {
		if tbl := s.coord.Table(); tbl != nil {
			// FlushMetrics can run at the same time as metricsLoop.  the samples
			// are read under metricsMu, or an older sample can replace a newer
			// baseline and the next flush counts the same observations again.
			s.metricsMu.Lock()
			samples := make(map[uint32]queueColdGateSample, len(tbl.QueueShardIDs))
			for _, sid := range tbl.QueueShardIDs {
				qs := node.QueueShard(sid)
				if qs == nil {
					continue
				}
				qt := qs.Table()
				if qt == nil {
					continue
				}
				samples[sid] = queueColdGateSample{
					tbl:   qt,
					stats: qt.ColdGateStats(),
				}
			}
			deltas = s.recordQueueColdGateDeltasLocked(samples)
			s.metricsMu.Unlock()
			if open {
				gauges, epochLag = queueColdGateGauges(samples)
			}
		}
	}

	for _, phase := range queueengine.ColdGatePhases {
		tags := map[string]any{
			"stage": phase.String(),
		}
		metrics.RecordCounterMetric(ctx, int64(deltas.Phases[phase].Count), metrics.CounterOpt{
			PkgName:     metricsPkgName,
			MetricName:  "statestore_queue_cold_gate_phase_total",
			Description: "Total number of observations of each coldGateMu phase across mounted queue shards",
			Tags:        tags,
		})
		metrics.RecordCounterMetric(ctx, deltas.Phases[phase].Total.Microseconds(), metrics.CounterOpt{
			PkgName:     metricsPkgName,
			MetricName:  "statestore_queue_cold_gate_phase_duration_us_total",
			Description: "Total time spent in each coldGateMu phase across mounted queue shards",
			Unit:        "us",
			Tags:        tags,
		})
		metrics.RecordGaugeMetric(ctx, gauges.Phases[phase].RecentMax.Microseconds(), metrics.GaugeOpt{
			PkgName:     metricsPkgName,
			MetricName:  "statestore_queue_cold_gate_phase_recent_max_us",
			Description: "Longest observation of each coldGateMu phase in the last one to two minutes on any mounted queue shard",
			Unit:        "us",
			Tags:        tags,
		})
	}
	metrics.RecordCounterMetric(ctx, int64(deltas.IndexKeysRetired), metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_index_delete_keys_retired_total",
		Description: "Total number of cold index keys queued for deletion across mounted queue shards",
	})
	metrics.RecordCounterMetric(ctx, int64(deltas.IndexKeysDeleted), metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_index_delete_keys_deleted_total",
		Description: "Total number of queued cold index keys deleted across mounted queue shards",
	})
	metrics.RecordCounterMetric(ctx, int64(deltas.IndexDeleteBudgetExhausted), metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_index_delete_budget_exhausted_total",
		Description: "Total number of index delete passes that stopped with deletes left across mounted queue shards",
	})
	metrics.RecordGaugeMetric(ctx, gauges.PendingIndexDeleteKeys, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_index_delete_pending_keys",
		Description: "Current number of cold index keys that wait for deletion across mounted queue shards",
	})
	metrics.RecordGaugeMetric(ctx, gauges.PendingIndexDeleteBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_index_delete_pending_bytes",
		Description: "Current memory used by cold index keys that wait for deletion across mounted queue shards",
		Unit:        "By",
	})
	metrics.RecordGaugeMetric(ctx, epochLag, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_index_delete_epoch_lag",
		Description: "Maximum committed spill epoch minus oldest pending index delete epoch across mounted queue shards",
	})
	metrics.RecordGaugeMetric(ctx, gauges.SinceTombstoneGC.Milliseconds(), metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_index_delete_since_tombstone_gc_ms",
		Description: "Maximum time since tombstone GC last ran to completion across mounted queue shards",
		Unit:        "ms",
	})
}

// recordQueueColdGateDeltasLocked returns the counter increases of all shards
// since the last flush and stores samples as the next baseline.  a new Table
// starts at zero and its counts are not replayed from the log, so its first
// sample counts in full.  only the counter fields of the result are set.
// s.metricsMu must be locked.
func (s *Store) recordQueueColdGateDeltasLocked(samples map[uint32]queueColdGateSample) queueengine.ColdGateStats {
	var out queueengine.ColdGateStats
	for sid, cur := range samples {
		var base queueengine.ColdGateStats
		if prev, ok := s.lastQueueColdGate[sid]; ok && prev.tbl == cur.tbl {
			base = prev.stats
		}
		out.IndexKeysRetired += cur.stats.IndexKeysRetired - base.IndexKeysRetired
		out.IndexKeysDeleted += cur.stats.IndexKeysDeleted - base.IndexKeysDeleted
		out.IndexDeleteBudgetExhausted += cur.stats.IndexDeleteBudgetExhausted - base.IndexDeleteBudgetExhausted
		for _, phase := range queueengine.ColdGatePhases {
			c, b := cur.stats.Phases[phase], base.Phases[phase]
			out.Phases[phase].Count += c.Count - b.Count
			// each total is cut to microseconds before the subtraction, so the
			// cut parts of many short phases still add up in the counter.
			out.Phases[phase].Total += c.Total.Truncate(time.Microsecond) - b.Total.Truncate(time.Microsecond)
		}
	}
	s.lastQueueColdGate = samples
	return out
}

// queueColdGateGauges adds the pending deletes of all shards and returns the
// largest value of each time and of the epoch lag.  spill epochs of different
// shards are not comparable, so the lag is computed for each shard.
func queueColdGateGauges(samples map[uint32]queueColdGateSample) (queueengine.ColdGateStats, int64) {
	var (
		out      queueengine.ColdGateStats
		epochLag int64
	)
	for _, cur := range samples {
		st := cur.stats
		out.PendingIndexDeleteKeys += st.PendingIndexDeleteKeys
		out.PendingIndexDeleteBytes += st.PendingIndexDeleteBytes
		out.SinceTombstoneGC = max(out.SinceTombstoneGC, st.SinceTombstoneGC)
		// 0 means that no delete is pending.  a pending delete can also have an
		// epoch that no checkpoint has committed.
		if oldest := st.OldestPendingIndexDeleteEpoch; oldest != 0 && oldest < st.CommittedSpillEpoch {
			epochLag = max(epochLag, int64(st.CommittedSpillEpoch-oldest))
		}
		for _, phase := range queueengine.ColdGatePhases {
			out.Phases[phase].RecentMax = max(out.Phases[phase].RecentMax, st.Phases[phase].RecentMax)
		}
	}
	return out, epochLag
}

type coldReadSample struct {
	calls, bytes uint64
}

type queueV2PartKey struct {
	shardID uint32
	partID  partition.PartitionID
}

type queueV2PartCounterSample struct {
	qg       *cluster.QueueGroup
	counters cluster.QueueGroupV2PartitionCounters
}

type queueV2GroupCounterSample struct {
	reads                     [3]coldReadSample
	qg                        *cluster.QueueGroup
	coldReadsTotal            uint64
	coldReadBytesTotal        uint64
	applyErrorsTotal          uint64
	readyHubRotateProbesTotal uint64
}

type queueV2MetricsState struct {
	arenaRejectsTotal uint64
	readPoolWaits     int64
	byGroup           map[uint32]queueV2GroupCounterSample
	byPart            map[queueV2PartKey]queueV2PartCounterSample
}

func (s *Store) flushQueueV2Metrics(ctx context.Context, open bool) {
	var (
		arenaLiveBytes     int64
		arenaGrantedBytes  int64
		arenaHeadroomBytes int64
		arenaRejectsDelta  int64

		coldDiskBytes            int64
		coldLiveBytes            int64
		coldGarbageBytes         int64
		coldActiveSegments       int64
		coldSealedSegments       int64
		coldHaltedGroups         int64
		pendingDelta             int64
		readyHubOverflowedGroups int64

		readPoolInUseBytes int64
		readPoolWaitsDelta int64

		recycledDelta            int64
		relocatedDelta           int64
		coldReadsDelta           int64
		coldReadBytesDelta       int64
		readCalls, readBytes     [3]int64
		sstIngestsDelta          int64
		sstWriteStallsDelta      int64
		followerColdReadsDelta   int64
		followerExactProbesDelta int64
		coldSegmentMissingDelta  int64
		coldCountMismatchDelta   int64
		digestChecksDelta        int64
		digestMismatchesDelta    int64
		applyErrorsDelta         int64
		rotateProbesDelta        int64
	)

	if node := s.nodePtr.Load(); node != nil {
		if ab := node.QueueArenaBudget(); ab != nil {
			st := ab.Stats()
			if open {
				arenaLiveBytes = st.UsedGeneralBytes + st.UsedHeadroomBytes
				arenaGrantedBytes = st.GrantedGeneralBytes
				arenaHeadroomBytes = st.FreeHeadroomBytes
			}
			rejects := st.BorrowMisses + st.HeadroomMisses
			s.metricsMu.Lock()
			if rejects >= s.lastQueueV2.arenaRejectsTotal {
				arenaRejectsDelta = int64(rejects - s.lastQueueV2.arenaRejectsTotal)
			}
			s.lastQueueV2.arenaRejectsTotal = rejects
			s.metricsMu.Unlock()
		}
		if rp := node.QueueReadBufferPool(); rp != nil {
			if open {
				readPoolInUseBytes = rp.InUseBytes()
			}
			waits := rp.Waits()
			s.metricsMu.Lock()
			if waits >= s.lastQueueV2.readPoolWaits {
				readPoolWaitsDelta = waits - s.lastQueueV2.readPoolWaits
			}
			s.lastQueueV2.readPoolWaits = waits
			s.metricsMu.Unlock()
		}

		if s.coord != nil {
			if tbl := s.coord.Table(); tbl != nil {
				samples := make(map[uint32]queueV2GroupCounterSample, len(tbl.QueueShardIDs))
				partSamples := make(map[queueV2PartKey]queueV2PartCounterSample, len(tbl.QueueShardIDs))
				for _, sid := range tbl.QueueShardIDs {
					qg := node.QueueGroup(sid)
					if qg == nil {
						continue
					}
					vm := qg.V2MetricsSnapshot()
					samples[sid] = queueV2GroupCounterSample{
						qg:                 qg,
						coldReadsTotal:     vm.ColdReadsTotal,
						coldReadBytesTotal: vm.ColdReadBytesTotal,
						reads: [3]coldReadSample{
							{vm.ColdClaimReadsTotal, vm.ColdClaimReadBytesTotal},
							{vm.ColdRelocationReadsTotal, vm.ColdRelocationReadBytesTotal},
							{vm.ColdTransferReadsTotal, vm.ColdTransferReadBytesTotal},
						},
						applyErrorsTotal:          vm.ApplyErrorsTotal,
						readyHubRotateProbesTotal: vm.ReadyHubRotateProbesTotal,
					}
					for pid, pc := range qg.V2PartitionCountersSnapshot() {
						partSamples[queueV2PartKey{shardID: sid, partID: pid}] = queueV2PartCounterSample{
							qg:       qg,
							counters: pc,
						}
					}
					if !open {
						continue
					}
					coldDiskBytes += int64(vm.ColdLogDiskBytes)
					coldLiveBytes += int64(vm.ColdLogLiveBytes)
					coldGarbageBytes += int64(vm.ColdLogGarbageBytes)
					coldActiveSegments += vm.ColdLogActiveSegments
					coldSealedSegments += vm.ColdLogSealedSegments
					if vm.ColdLogHalted {
						coldHaltedGroups++
					}
					if vm.ReadyHubOverflowed {
						readyHubOverflowedGroups++
					}
					pendingDelta += vm.PendingDeltaEntries
				}

				deltaU64 := func(cur, prev uint64) int64 {
					if cur >= prev {
						return int64(cur - prev)
					}
					return int64(cur)
				}
				s.metricsMu.Lock()
				for sid, cur := range samples {
					var base queueV2GroupCounterSample
					if prev, ok := s.lastQueueV2.byGroup[sid]; ok && prev.qg == cur.qg {
						base = prev
					}
					coldReadsDelta += deltaU64(cur.coldReadsTotal, base.coldReadsTotal)
					coldReadBytesDelta += deltaU64(cur.coldReadBytesTotal, base.coldReadBytesTotal)
					for i, r := range cur.reads {
						readCalls[i] += deltaU64(r.calls, base.reads[i].calls)
						readBytes[i] += deltaU64(r.bytes, base.reads[i].bytes)
					}
					applyErrorsDelta += deltaU64(cur.applyErrorsTotal, base.applyErrorsTotal)
					rotateProbesDelta += deltaU64(cur.readyHubRotateProbesTotal, base.readyHubRotateProbesTotal)
				}
				// Track partition-owned counters per (shardID, partID) so moving a
				// partition out of a QueueGroup simply drops its baseline entry
				// instead of triggering a false counter reset spike.
				for key, cur := range partSamples {
					var base cluster.QueueGroupV2PartitionCounters
					if prev, ok := s.lastQueueV2.byPart[key]; ok && prev.qg == cur.qg {
						base = prev.counters
					}
					recycledDelta += deltaU64(cur.counters.ColdLogRecycledTotal, base.ColdLogRecycledTotal)
					relocatedDelta += deltaU64(cur.counters.ColdLogRelocatedTotal, base.ColdLogRelocatedTotal)
					sstIngestsDelta += deltaU64(cur.counters.SSTIngestsTotal, base.SSTIngestsTotal)
					sstWriteStallsDelta += deltaU64(cur.counters.SSTWriteStallsTotal, base.SSTWriteStallsTotal)
					followerColdReadsDelta += deltaU64(cur.counters.FollowerColdPayloadReads, base.FollowerColdPayloadReads)
					followerExactProbesDelta += deltaU64(cur.counters.FollowerExactIndexProbes, base.FollowerExactIndexProbes)
					coldSegmentMissingDelta += deltaU64(cur.counters.ColdSegmentMissingTotal, base.ColdSegmentMissingTotal)
					coldCountMismatchDelta += deltaU64(cur.counters.ColdCountMismatchesTotal, base.ColdCountMismatchesTotal)
					digestChecksDelta += deltaU64(cur.counters.ReplicaDigestChecksTotal, base.ReplicaDigestChecksTotal)
					digestMismatchesDelta += deltaU64(cur.counters.ReplicaDigestMismatchesTotal, base.ReplicaDigestMismatchesTotal)
				}
				s.lastQueueV2.byGroup = samples
				s.lastQueueV2.byPart = partSamples
				s.metricsMu.Unlock()
			}
		}
	}

	metrics.RecordGaugeMetric(ctx, arenaLiveBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_v2_arena_live_bytes",
		Description: "Live bytes currently allocated across Queue v2 hot arenas on this node",
	})
	metrics.RecordGaugeMetric(ctx, arenaGrantedBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_v2_arena_granted_bytes",
		Description: "Total general-pool bytes granted to Queue v2 arenas on this node",
	})
	metrics.RecordGaugeMetric(ctx, arenaHeadroomBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_v2_arena_headroom_bytes",
		Description: "Available reserved headroom bytes in the Queue v2 ElasticArenaBudget",
	})
	metrics.RecordCounterMetric(ctx, arenaRejectsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_v2_arena_rejects_total",
		Description: "Total Queue v2 ElasticArenaBudget borrow and headroom rejections on this node",
	})
	metrics.RecordGaugeMetric(ctx, coldDiskBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_disk_bytes",
		Description: "Total on-disk coldlog segment bytes across mounted Queue v2 groups",
	})
	metrics.RecordGaugeMetric(ctx, coldLiveBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_live_bytes",
		Description: "Total live payload bytes across mounted Queue v2 coldlog segments",
	})
	metrics.RecordGaugeMetric(ctx, coldGarbageBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_garbage_bytes",
		Description: "Total dead/reclaimable bytes across mounted Queue v2 coldlog segments",
	})
	metrics.RecordGaugeMetric(ctx, coldActiveSegments, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_segments",
		Description: "Current Queue v2 coldlog segment count by state",
		Tags:        map[string]any{"state": "active"},
	})
	metrics.RecordGaugeMetric(ctx, coldSealedSegments, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_segments",
		Description: "Current Queue v2 coldlog segment count by state",
		Tags:        map[string]any{"state": "sealed"},
	})
	metrics.RecordCounterMetric(ctx, recycledDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_recycled_total",
		Description: "Total Queue v2 coldlog segments physically recycled by online GC",
	})
	metrics.RecordCounterMetric(ctx, relocatedDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_relocated_total",
		Description: "Total Queue v2 coldlog segments relocated by online compaction",
	})
	metrics.RecordGaugeMetric(ctx, coldHaltedGroups, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_halted",
		Description: "Number of mounted Queue v2 groups with a halted coldlog store",
	})
	metrics.RecordCounterMetric(ctx, coldReadsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_cold_reads_total",
		Description: "Total coldlog segment read operations across mounted Queue v2 groups",
	})
	metrics.RecordCounterMetric(ctx, coldReadBytesDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_cold_read_bytes_total",
		Description: "Total coldlog segment bytes read across mounted Queue v2 groups",
	})
	for i, source := range [...]string{"claim", "relocation", "transfer"} {
		tags := map[string]any{"source": source}
		metrics.RecordCounterMetric(ctx, readCalls[i], metrics.CounterOpt{
			PkgName:     metricsPkgName,
			MetricName:  "statestore_queue_cold_preads_total",
			Description: "Coldlog preads that returned data by source, including page cache hits",
			Tags:        tags,
		})
		metrics.RecordCounterMetric(ctx, readBytes[i], metrics.CounterOpt{
			PkgName:     metricsPkgName,
			MetricName:  "statestore_queue_cold_pread_bytes_total",
			Description: "Coldlog bytes returned by preads by source, including alignment bytes",
			Tags:        tags,
		})
	}
	metrics.RecordGaugeMetric(ctx, readPoolInUseBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_read_pool_in_use_bytes",
		Description: "Current bytes leased from the node-wide Queue v2 coldlog ReadBufferPool",
	})
	metrics.RecordCounterMetric(ctx, readPoolWaitsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_read_pool_waits_total",
		Description: "Total credit wait events in the node-wide Queue v2 coldlog ReadBufferPool",
	})
	metrics.RecordCounterMetric(ctx, sstIngestsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_sst_ingests_total",
		Description: "Total bulk SST ingests completed by Queue v2 coldstores",
	})
	metrics.RecordCounterMetric(ctx, sstWriteStallsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_sst_write_stalls_total",
		Description: "Total write stalls encountered during Queue v2 coldstore SST flushes",
	})
	metrics.RecordGaugeMetric(ctx, pendingDelta, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_pending_delta_entries",
		Description: "Current pending delta entries buffered ahead of bulk SST ingest across Queue v2 groups",
	})
	metrics.RecordCounterMetric(ctx, followerColdReadsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_follower_cold_payload_reads_total",
		Description: "Total follower cold payload reads across Queue v2 groups (invariant: must remain 0)",
	})
	metrics.RecordCounterMetric(ctx, followerExactProbesDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_follower_exact_index_probes_total",
		Description: "Total follower exact-index probes across Queue v2 groups (invariant: must remain 0)",
	})
	metrics.RecordCounterMetric(ctx, applyErrorsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_apply_errors_total",
		Description: "Total fatal WAL apply errors across mounted Queue v2 groups",
	})
	metrics.RecordCounterMetric(ctx, coldSegmentMissingDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_cold_segment_missing_total",
		Description: "Total Queue v2 coldlog segment-missing errors across mounted Queue v2 groups",
	})
	metrics.RecordCounterMetric(ctx, coldCountMismatchDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_cold_count_mismatches_total",
		Description: "Total Queue v2 coldlog segments that GC found with a wrong live count",
	})
	metrics.RecordGaugeMetric(ctx, readyHubOverflowedGroups, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_ready_hub_overflowed",
		Description: "Number of mounted Queue v2 groups with an overflowed ReadyHub",
	})
	metrics.RecordCounterMetric(ctx, rotateProbesDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_ready_hub_rotate_probes_total",
		Description: "Total rotating overflow probes executed across mounted Queue v2 groups",
	})
	metrics.RecordCounterMetric(ctx, digestChecksDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_v2_replica_digest_checks_total",
		Description: "Total Queue v2 runtime enumerable replica digest checks executed across mounted Queue v2 groups",
	})
	metrics.RecordCounterMetric(ctx, digestMismatchesDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_v2_replica_digest_mismatches_total",
		Description: "Total Queue v2 runtime enumerable replica digest mismatches detected across mounted Queue v2 groups",
	})
	if digestMismatchesDelta > 0 {
		metrics.RecordCounterMetric(ctx, digestMismatchesDelta, metrics.CounterOpt{
			PkgName:     metricsPkgName,
			MetricName:  "statestore_queue_run_tracker_digest_mismatches_total",
			Description: "Total number of tracker digest records whose digest differed from this replica's digest at the same LSN",
		})
	}
}
