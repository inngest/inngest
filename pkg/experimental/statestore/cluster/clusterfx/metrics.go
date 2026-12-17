package clusterfx

import (
	"context"
	"net/http"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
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
	s.flushQueueRunTrackerMetrics(ctx, open)
	s.flushQueueColdGateMetrics(ctx, open)
	if rc := s.raftCoordPtr.Load(); rc != nil {
		rc.FlushMetrics(ctx)
	}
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
