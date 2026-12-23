package clusterfx

import (
	"context"
	"net/http"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
)

const (
	metricsPkgName         = "statestore"
	defaultMetricsInterval = time.Second
)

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
	s.flushQueueStorageMetrics(ctx, open)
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
		maxWALReclaimLagLSN    uint64
		unhealthyShards        int64
	)

	if node := s.nodePtr.Load(); node != nil {
		rejected := node.ClaimWorkLimitRejected()
		s.metricsMu.Lock()
		if rejected >= s.lastQueueClaimWorkRejected {
			claimWorkRejectedDelta = int64(rejected - s.lastQueueClaimWorkRejected)
		}
		s.lastQueueClaimWorkRejected = rejected
		s.metricsMu.Unlock()

		if s.coord != nil {
			if tbl := s.coord.Table(); tbl != nil {
				for _, sid := range tbl.QueueShardIDs {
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
				}
			}
		}

		if open {
			claimWorkActive = node.ClaimWorkActive()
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
		Description: "Maximum WAL reclaim lag in GroupLSNs across mounted Queue groups",
	})
	metrics.RecordGaugeMetric(ctx, unhealthyShards, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_unhealthy_shards",
		Description: "Number of mounted queue shards reporting a fatal unhealthy error",
	})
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

type coldReadSample struct {
	calls, bytes uint64
}

type queuePartKey struct {
	shardID uint32
	partID  partition.PartitionID
}

type queuePartCounterSample struct {
	qg       *cluster.QueueGroup
	counters cluster.QueueGroupPartitionCounters
}

type queueGroupCounterSample struct {
	reads                          [3]coldReadSample
	qg                             *cluster.QueueGroup
	coldReadsTotal                 uint64
	coldReadBytesTotal             uint64
	applyErrorsTotal               uint64
	readyHubRotateProbesTotal      uint64
	parkExpiryBudgetExhaustedTotal uint64
}

type queueMetricsState struct {
	arenaRejectsTotal uint64
	readPoolWaits     int64
	byGroup           map[uint32]queueGroupCounterSample
	byPart            map[queuePartKey]queuePartCounterSample
}

func (s *Store) flushQueueStorageMetrics(ctx context.Context, open bool) {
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

		recycledDelta                   int64
		relocatedDelta                  int64
		coldReadsDelta                  int64
		coldReadBytesDelta              int64
		readCalls, readBytes            [3]int64
		sstIngestsDelta                 int64
		sstWriteStallsDelta             int64
		followerColdReadsDelta          int64
		followerExactProbesDelta        int64
		coldSegmentMissingDelta         int64
		coldCountMismatchDelta          int64
		digestChecksDelta               int64
		digestMismatchesDelta           int64
		applyErrorsDelta                int64
		rotateProbesDelta               int64
		parkedPointers                  int64
		parkOldestOverdueMS             int64
		parkExpiredDelta                int64
		parkExpirySupersededDelta       int64
		parkExpiryBudgetExhaustedDelta  int64
		oldestExpiredProvisionalAgeMS   int64
		oldestExpiredConfirmedAgeMS     int64
		provisionalBudgetExhaustedDelta int64
		confirmedBudgetExhaustedDelta   int64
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
			if rejects >= s.lastQueue.arenaRejectsTotal {
				arenaRejectsDelta = int64(rejects - s.lastQueue.arenaRejectsTotal)
			}
			s.lastQueue.arenaRejectsTotal = rejects
			s.metricsMu.Unlock()
		}
		if rp := node.QueueReadBufferPool(); rp != nil {
			if open {
				readPoolInUseBytes = rp.InUseBytes()
			}
			waits := rp.Waits()
			s.metricsMu.Lock()
			if waits >= s.lastQueue.readPoolWaits {
				readPoolWaitsDelta = waits - s.lastQueue.readPoolWaits
			}
			s.lastQueue.readPoolWaits = waits
			s.metricsMu.Unlock()
		}

		if s.coord != nil {
			if tbl := s.coord.Table(); tbl != nil {
				samples := make(map[uint32]queueGroupCounterSample, len(tbl.QueueShardIDs))
				partSamples := make(map[queuePartKey]queuePartCounterSample, len(tbl.QueueShardIDs))
				for _, sid := range tbl.QueueShardIDs {
					qg := node.QueueGroup(sid)
					if qg == nil {
						continue
					}
					vm := qg.MetricsSnapshot()
					samples[sid] = queueGroupCounterSample{
						qg:                 qg,
						coldReadsTotal:     vm.ColdReadsTotal,
						coldReadBytesTotal: vm.ColdReadBytesTotal,
						reads: [3]coldReadSample{
							{vm.ColdClaimReadsTotal, vm.ColdClaimReadBytesTotal},
							{vm.ColdRelocationReadsTotal, vm.ColdRelocationReadBytesTotal},
							{vm.ColdTransferReadsTotal, vm.ColdTransferReadBytesTotal},
						},
						applyErrorsTotal:               vm.ApplyErrorsTotal,
						readyHubRotateProbesTotal:      vm.ReadyHubRotateProbesTotal,
						parkExpiryBudgetExhaustedTotal: vm.ParkExpiryBudgetExhaustedTotal,
					}
					for pid, pc := range qg.PartitionCountersSnapshot() {
						partSamples[queuePartKey{shardID: sid, partID: pid}] = queuePartCounterSample{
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
					parkedPointers += vm.ParkedPointers
					oldestExpiredProvisionalAgeMS = max(oldestExpiredProvisionalAgeMS, vm.OldestExpiredProvisionalAgeMS)
					oldestExpiredConfirmedAgeMS = max(oldestExpiredConfirmedAgeMS, vm.OldestExpiredConfirmedAgeMS)
					if vm.ParkOldestOverdueMS > parkOldestOverdueMS {
						parkOldestOverdueMS = vm.ParkOldestOverdueMS
					}
				}

				deltaU64 := func(cur, prev uint64) int64 {
					if cur >= prev {
						return int64(cur - prev)
					}
					return int64(cur)
				}
				s.metricsMu.Lock()
				for sid, cur := range samples {
					var base queueGroupCounterSample
					if prev, ok := s.lastQueue.byGroup[sid]; ok && prev.qg == cur.qg {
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
					parkExpiryBudgetExhaustedDelta += deltaU64(cur.parkExpiryBudgetExhaustedTotal, base.parkExpiryBudgetExhaustedTotal)
				}
				// Track partition-owned counters per (shardID, partID) so moving a
				// partition out of a QueueGroup simply drops its baseline entry
				// instead of triggering a false counter reset spike.
				for key, cur := range partSamples {
					var base cluster.QueueGroupPartitionCounters
					if prev, ok := s.lastQueue.byPart[key]; ok && prev.qg == cur.qg {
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
					parkExpiredDelta += deltaU64(cur.counters.ParkExpiredTotal, base.ParkExpiredTotal)
					parkExpirySupersededDelta += deltaU64(cur.counters.ParkExpirySupersededTotal, base.ParkExpirySupersededTotal)
					provisionalBudgetExhaustedDelta += deltaU64(cur.counters.ProvisionalBudgetExhaustedTotal, base.ProvisionalBudgetExhaustedTotal)
					confirmedBudgetExhaustedDelta += deltaU64(cur.counters.ConfirmedBudgetExhaustedTotal, base.ConfirmedBudgetExhaustedTotal)
				}
				s.lastQueue.byGroup = samples
				s.lastQueue.byPart = partSamples
				s.metricsMu.Unlock()
			}
		}
	}

	metrics.RecordGaugeMetric(ctx, arenaLiveBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_arena_live_bytes",
		Description: "Live bytes currently allocated across Queue hot arenas on this node",
	})
	metrics.RecordGaugeMetric(ctx, arenaGrantedBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_arena_granted_bytes",
		Description: "Total general-pool bytes granted to Queue arenas on this node",
	})
	metrics.RecordGaugeMetric(ctx, arenaHeadroomBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_arena_headroom_bytes",
		Description: "Available reserved headroom bytes in the Queue ElasticArenaBudget",
	})
	metrics.RecordCounterMetric(ctx, arenaRejectsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_arena_rejects_total",
		Description: "Total Queue ElasticArenaBudget borrow and headroom rejections on this node",
	})
	metrics.RecordGaugeMetric(ctx, coldDiskBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_disk_bytes",
		Description: "Total on-disk coldlog segment bytes across mounted Queue groups",
	})
	metrics.RecordGaugeMetric(ctx, coldLiveBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_live_bytes",
		Description: "Total live payload bytes across mounted Queue coldlog segments",
	})
	metrics.RecordGaugeMetric(ctx, coldGarbageBytes, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_garbage_bytes",
		Description: "Total dead/reclaimable bytes across mounted Queue coldlog segments",
	})
	metrics.RecordGaugeMetric(ctx, coldActiveSegments, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_segments",
		Description: "Current Queue coldlog segment count by state",
		Tags:        map[string]any{"state": "active"},
	})
	metrics.RecordGaugeMetric(ctx, coldSealedSegments, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_segments",
		Description: "Current Queue coldlog segment count by state",
		Tags:        map[string]any{"state": "sealed"},
	})
	metrics.RecordCounterMetric(ctx, recycledDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_recycled_total",
		Description: "Total Queue coldlog segments physically recycled by online GC",
	})
	metrics.RecordCounterMetric(ctx, relocatedDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_relocated_total",
		Description: "Total Queue coldlog segments relocated by online compaction",
	})
	metrics.RecordGaugeMetric(ctx, coldHaltedGroups, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_coldlog_halted",
		Description: "Number of mounted Queue groups with a halted coldlog store",
	})
	metrics.RecordCounterMetric(ctx, coldReadsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_cold_reads_total",
		Description: "Total coldlog segment read operations across mounted Queue groups",
	})
	metrics.RecordCounterMetric(ctx, coldReadBytesDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_cold_read_bytes_total",
		Description: "Total coldlog segment bytes read across mounted Queue groups",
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
		Description: "Current bytes leased from the node-wide Queue coldlog ReadBufferPool",
	})
	metrics.RecordCounterMetric(ctx, readPoolWaitsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_read_pool_waits_total",
		Description: "Total credit wait events in the node-wide Queue coldlog ReadBufferPool",
	})
	metrics.RecordCounterMetric(ctx, sstIngestsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_sst_ingests_total",
		Description: "Total bulk SST ingests completed by Queue coldstores",
	})
	metrics.RecordCounterMetric(ctx, sstWriteStallsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_sst_write_stalls_total",
		Description: "Total write stalls encountered during Queue coldstore SST flushes",
	})
	metrics.RecordGaugeMetric(ctx, pendingDelta, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_pending_delta_entries",
		Description: "Current pending delta entries buffered ahead of bulk SST ingest across Queue groups",
	})
	metrics.RecordCounterMetric(ctx, followerColdReadsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_follower_cold_payload_reads_total",
		Description: "Total follower cold payload reads across Queue groups (invariant: must remain 0)",
	})
	metrics.RecordCounterMetric(ctx, followerExactProbesDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_follower_exact_index_probes_total",
		Description: "Total follower exact-index probes across Queue groups (invariant: must remain 0)",
	})
	metrics.RecordCounterMetric(ctx, applyErrorsDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_apply_errors_total",
		Description: "Total fatal WAL apply errors across mounted Queue groups",
	})
	metrics.RecordCounterMetric(ctx, coldSegmentMissingDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_cold_segment_missing_total",
		Description: "Total Queue coldlog segment-missing errors across mounted Queue groups",
	})
	metrics.RecordCounterMetric(ctx, coldCountMismatchDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_cold_count_mismatches_total",
		Description: "Total Queue coldlog segments that GC found with a wrong live count",
	})
	metrics.RecordGaugeMetric(ctx, readyHubOverflowedGroups, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_ready_hub_overflowed",
		Description: "Number of mounted Queue groups with an overflowed ReadyHub",
	})
	metrics.RecordCounterMetric(ctx, rotateProbesDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_ready_hub_rotate_probes_total",
		Description: "Total rotating overflow probes executed across mounted Queue groups",
	})
	metrics.RecordCounterMetric(ctx, digestChecksDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_replica_digest_checks_total",
		Description: "Total Queue runtime enumerable replica digest checks executed across mounted Queue groups",
	})
	metrics.RecordCounterMetric(ctx, digestMismatchesDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_replica_digest_mismatches_total",
		Description: "Total Queue runtime enumerable replica digest mismatches detected across mounted Queue groups",
	})
	metrics.RecordGaugeMetric(ctx, oldestExpiredProvisionalAgeMS, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_oldest_expired_provisional_age_ms",
		Description: "Milliseconds since the oldest overdue provisional reservation expired across active primary queue partitions",
	})
	metrics.RecordGaugeMetric(ctx, oldestExpiredConfirmedAgeMS, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_oldest_expired_confirmed_age_ms",
		Description: "Milliseconds since the oldest overdue confirmed lease expired across active primary queue partitions",
	})
	metrics.RecordCounterMetric(ctx, provisionalBudgetExhaustedDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_scavenge_provisional_budget_exhausted_total",
		Description: "Scavenge passes that ran out of budget with expired provisional reservations remaining",
	})
	metrics.RecordCounterMetric(ctx, confirmedBudgetExhaustedDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_scavenge_confirmed_budget_exhausted_total",
		Description: "Scavenge passes that ran out of budget with expired confirmed leases remaining",
	})
	metrics.RecordGaugeMetric(ctx, parkedPointers, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_parked_pointers",
		Description: "Current number of parked pointers across active primary Queue partitions",
	})
	metrics.RecordGaugeMetric(ctx, parkOldestOverdueMS, metrics.GaugeOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_park_oldest_overdue_ms",
		Description: "Age in milliseconds of the oldest overdue parked pointer across active primary Queue partitions",
	})
	metrics.RecordCounterMetric(ctx, parkExpiredDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_park_expired_total",
		Description: "Total deadline-driven conditional park wakes that cleared FlagParked",
	})
	metrics.RecordCounterMetric(ctx, parkExpirySupersededDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_park_expiry_superseded_total",
		Description: "Total deadline-driven conditional park wakes superseded by a fresher park deadline",
	})
	metrics.RecordCounterMetric(ctx, parkExpiryBudgetExhaustedDelta, metrics.CounterOpt{
		PkgName:     metricsPkgName,
		MetricName:  "statestore_queue_park_expiry_budget_exhausted_total",
		Description: "Total leader maintenance passes that hit the per-shard park expiry budget with expired parks remaining",
	})
}
