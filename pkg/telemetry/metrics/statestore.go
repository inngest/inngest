package metrics

import (
	"context"
	"time"
)

// Metrics for the replicated state store in pkg/experimental/statestore. Every label value
// must come from a small fixed set of low-cardinality names (such as op,
// status, shard_kind, role, mode, tier, kind, stage, action, reason, lane,
// direction, or result). High-cardinality identifiers such as node IDs, shard
// IDs, run IDs, or accounts must never be placed in tags.

var (
	// StatestoreLatencyBoundaries are the histogram buckets for sub-millisecond
	// to multi-second operations (RPCs, cold reads, WAL fsync, quorum commit),
	// in microseconds.
	StatestoreLatencyBoundaries = []float64{
		25, 50, 100, 250, 500, // < 1ms
		1_000, 2_500, 5_000, 10_000, 25_000, 50_000, // < 100ms
		100_000, 250_000, 1_000_000, 5_000_000,
	}

	// StatestoreMaintenanceDurationBoundaries are the histogram buckets for
	// cold flush, defragmentation, and lease renewal operations, in milliseconds.
	StatestoreMaintenanceDurationBoundaries = []float64{
		1, 2, 5, 10, 25, 50, 100, 250, 500, 1_000, 5_000, 10_000, 30_000,
	}

	// StatestoreTransferDurationBoundaries are the histogram buckets for shard
	// catchup transfers, in milliseconds.
	StatestoreTransferDurationBoundaries = []float64{
		10, 50, 100, 250, 500, 1_000, 2_500, 5_000, 10_000, 30_000, 60_000, 300_000,
	}

	// StatestoreLagLSNBoundaries are the histogram buckets for follower
	// replication lag measured in LSN entries.
	StatestoreLagLSNBoundaries = []float64{
		0, 1, 10, 100, 1_000, 4_096, 10_000, 100_000, 1_000_000,
	}

	// StatestoreLagBytesBoundaries are the histogram buckets for follower
	// replication lag measured in bytes.
	StatestoreLagBytesBoundaries = []float64{
		0, 1024, 16 * 1024, 64 * 1024, 256 * 1024,
		1024 * 1024, 4 * 1024 * 1024, 16 * 1024 * 1024, 64 * 1024 * 1024, 256 * 1024 * 1024,
	}

	// StatestorePayloadBytesBoundaries are the histogram buckets for state store
	// operation payload sizes, in bytes.
	StatestorePayloadBytesBoundaries = []float64{
		64, 256, 1024, 4 * 1024, 16 * 1024, 64 * 1024,
		256 * 1024, 1024 * 1024, 4 * 1024 * 1024, 8 * 1024 * 1024,
	}
)

func statestoreCounter(ctx context.Context, n int64, name, desc, unit string, opts CounterOpt) {
	RecordCounterMetric(ctx, n, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "statestore_" + name,
		Description: desc,
		Meter:       opts.Meter,
		Tags:        opts.Tags,
		Unit:        unit,
	})
}

func statestoreGauge(ctx context.Context, val int64, name, desc, unit string, opts GaugeOpt) {
	RecordGaugeMetric(ctx, val, GaugeOpt{
		PkgName:     opts.PkgName,
		MetricName:  "statestore_" + name,
		Description: desc,
		Meter:       opts.Meter,
		Tags:        opts.Tags,
		Unit:        unit,
	})
}

func statestoreHistogramOpt(name, desc, unit string, bounds []float64, opts HistogramOpt) HistogramOpt {
	return HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "statestore_" + name,
		Description: desc,
		Meter:       opts.Meter,
		Tags:        opts.Tags,
		Unit:        unit,
		Boundaries:  bounds,
	}
}

// ========================
//
//	Client & Store RPC
//
// ========================

func IncrStatestoreOpCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "ops_total", "State store operations executed, tagged by op, status, and shard_kind", "", opts)
}

func statestoreOpDurationOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"op_duration",
		"Latency of state store operations in microseconds, tagged by op and shard_kind",
		"us",
		StatestoreLatencyBoundaries,
		opts,
	)
}

func HistogramStatestoreOpDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Microseconds(), statestoreOpDurationOpt(opts))
}

// PrepareStatestoreOpDuration binds the op duration histogram (unit: microseconds)
// to opts.Tags once for hot-path recording via PreparedHistogram.Record.
func PrepareStatestoreOpDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreOpDurationOpt(opts))
}

func IncrStatestoreClientRetriesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "client_retries_total", "State store client requests retried, tagged by op and reason", "", opts)
}

func GaugeStatestoreRPCInFlight(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "rpc_in_flight", "State store RPC requests currently in flight, tagged by shard_kind", "", opts)
}

func GaugeStatestoreRPCConnections(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "rpc_connections", "Open TCP connections of the state store cluster transport", "", opts)
}

func IncrStatestoreRPCSentBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "rpc_sent_bytes_total", "Bytes written by the state store cluster transport", "By", opts)
}

func IncrStatestoreRPCReceivedBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "rpc_received_bytes_total", "Bytes read by the state store cluster transport", "By", opts)
}

func IncrStatestoreRejectionsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "rejections_total", "State store requests rejected before completion, tagged by shard_kind and reason", "", opts)
}

func IncrStatestorePayloadBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "payload_bytes_total", "Payload bytes processed by state store operations, tagged by shard_kind and direction", "By", opts)
}

func statestorePayloadBytesOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"payload_bytes",
		"Distribution of state store operation payload sizes in bytes, tagged by shard_kind and direction",
		"By",
		StatestorePayloadBytesBoundaries,
		opts,
	)
}

func HistogramStatestorePayloadBytes(ctx context.Context, bytes int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, bytes, statestorePayloadBytesOpt(opts))
}

// PrepareStatestorePayloadBytes binds the payload bytes histogram (unit: bytes)
// to opts.Tags once for hot-path recording via PreparedHistogram.Record.
func PrepareStatestorePayloadBytes(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestorePayloadBytesOpt(opts))
}

func IncrStatestoreTransportDialsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "transport_dials_total", "TCP dials initiated by the state store cluster transport, tagged by result", "", opts)
}

func GaugeStatestoreTransportHandlerSlotsInUse(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "transport_handler_slots_in_use", "Active handler concurrency slots in use on the state store transport, tagged by lane", "", opts)
}

func IncrStatestoreTransportCancelFramesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "transport_cancel_frames_total", "Transport request cancellation frames processed, tagged by direction", "", opts)
}

func GaugeStatestoreTransportBulkRecvBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "transport_bulk_recv_bytes", "Bytes currently buffered in transport bulk-lane receive queues", "By", opts)
}

func GaugeStatestoreTransportBulkRecvLimitBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "transport_bulk_recv_limit_bytes", "Configured byte limit for transport bulk-lane receive buffers", "By", opts)
}

func IncrStatestoreTransportOverloadsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "transport_overloads_total", "Transport requests rejected due to overload, tagged by lane and reason", "", opts)
}

func IncrStatestoreTransportAcceptErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "transport_accept_errors_total", "TCP accept errors encountered by the state store transport listener", "", opts)
}

func IncrStatestoreTransportStreamErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "transport_stream_errors_total", "Transport stream read/write errors, tagged by direction and reason", "", opts)
}

// ========================
//
//	Engine Storage & Tiering
//
// ========================

func GaugeStatestoreLiveRecords(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "live_records", "Live records indexed in the state store engine, tagged by tier and shard_kind", "", opts)
}

func GaugeStatestoreRunLiveByAge(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "run_live_by_age", "Live runs on primary shards by age at observation", "", opts)
}

func GaugeStatestoreRunLiveBytesByAge(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "run_live_bytes_by_age", "Estimated storage for live runs on primary shards by age at observation", "By", opts)
}

func GaugeStatestoreHotSlabBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "hot_slab_bytes", "Bytes currently allocated in the hot off-heap slab arena, tagged by shard_kind", "By", opts)
}

func GaugeStatestoreHotSlabCapacityBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "hot_slab_capacity_bytes", "Total capacity of the hot off-heap slab arena in bytes, tagged by shard_kind", "By", opts)
}

func GaugeStatestoreHotSlabFreeSlabs(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "hot_slab_free_slabs", "Free slabs available in the hot slab allocator pool", "", opts)
}

func GaugeStatestoreArenaOverLimitBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "arena_over_limit_bytes", "Off-heap arena bytes currently allocated above the node-derived soft per-shard limit by follower apply, WAL replay, catch-up, or snapshot install, tagged by kind", "By", opts)
}

func GaugeStatestoreRunIndexEntries(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "run_index_entries", "Entries in the off-heap RunIndex, tagged by state", "", opts)
}

func GaugeStatestoreRunIndexCapacity(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "run_index_capacity", "Total entry slot capacity across mounted RunIndex tables", "", opts)
}

func GaugeStatestoreRunIndexBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "run_index_bytes", "Off-heap anonymous mmap bytes allocated for mounted RunIndex tables", "By", opts)
}

func GaugeStatestoreRunIndexMaxSprigFillPermille(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "run_index_max_sprig_fill_permille", "Maximum RunIndex sprig occupancy across mounted Run shards in permille (0..1000)", "", opts)
}

func IncrStatestoreRunIndexEarlyTombEvictionsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "run_index_early_tomb_evictions_total", "Within-TTL RunIndex tombstones evicted early due to sprig pressure", "", opts)
}

func GaugeStatestoreRunIndexBudgetUsedBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "run_index_budget_used_bytes", "Off-heap RunIndex bytes currently reserved against the node-wide budget", "By", opts)
}

func GaugeStatestoreRunIndexBudgetBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "run_index_budget_bytes", "Configured node-wide off-heap byte budget for mounted RunIndex tables", "By", opts)
}

func GaugeStatestoreRunIndexSoftPressure(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "run_index_soft_pressure", "1 while the node-wide RunIndex budget is at or above its 85% soft watermark, 0 otherwise", "", opts)
}

func IncrStatestoreRunIndexSoftRejectsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "run_index_soft_rejects_total", "Client CreateRecord calls shed because the node-wide RunIndex budget reached its soft watermark", "", opts)
}

func IncrStatestoreRunIndexReplayOverdraftsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "run_index_replay_overdrafts_total", "Recovery, replay, and replication RunIndex reservations that exceeded the configured node-wide budget", "", opts)
}

func GaugeStatestoreRunIndexOverdraftBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "run_index_overdraft_bytes", "Off-heap RunIndex bytes currently reserved above the configured node-wide budget", "By", opts)
}

func GaugeStatestoreRunIndexReplicatedApplyOverdraftBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "run_index_replicated_apply_overdraft_bytes", "RunIndex bytes above the node-wide budget after a follower replicated apply took bytes above it, 0 when the budget is back within its limit", "By", opts)
}

func IncrStatestoreRunIndexReplicatedApplyOverdraftsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "run_index_replicated_apply_overdrafts_total", "Follower replicated applies that took RunIndex bytes above the node-wide budget", "", opts)
}

func IncrStatestoreRunMaintenanceErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "run_maintenance_errors_total", "Errors encountered during run engine maintenance, tagged by stage", "", opts)
}

func GaugeStatestoreColdDiskBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "cold_disk_bytes", "Capacity in allocated cold and jumbo blocks in bytes, tagged by block_kind", "By", opts)
}

func GaugeStatestoreColdLiveBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "cold_live_bytes", "Live record bytes in allocated standard cold blocks", "By", opts)
}

func GaugeStatestoreColdNonliveBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "cold_nonlive_bytes", "Allocated standard cold block capacity outside live records, including metadata and unused space", "By", opts)
}

func GaugeStatestoreColdDefragEligibleBlocks(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "cold_defrag_eligible_blocks", "Unpinned sealed standard cold blocks eligible for defragmentation", "", opts)
}

func GaugeStatestoreColdDefragZeroLiveBlocks(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "cold_defrag_zero_live_blocks", "Eligible standard cold blocks with zero live record bytes", "", opts)
}

func GaugeStatestoreColdDefragEligibleNonliveBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "cold_defrag_eligible_nonlive_bytes", "Eligible standard cold block capacity outside live records", "By", opts)
}

func GaugeStatestoreColdDefragOldestEligibleSeconds(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "cold_defrag_oldest_eligible_seconds", "Time since creation of the oldest eligible standard cold block in seconds", "s", opts)
}

func IncrStatestoreColdDefragRecycledBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "cold_defrag_recycled_bytes_total", "Gross standard cold block capacity recycled by defragmentation", "By", opts)
}

func IncrStatestoreColdDefragCopiedBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "cold_defrag_copied_bytes_total", "Live record bytes copied during defragmentation", "By", opts)
}

func IncrStatestoreColdDefragAbortsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "cold_defrag_aborts_total", "Cold defragmentation attempts aborted to protect records", "", opts)
}

func IncrStatestoreColdRunFlushBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "cold_run_flush_bytes_total", "Synced run bytes written to cold storage by flush reason", "By", opts)
}

func IncrStatestoreRunAgeAtDeleteCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "run_age_at_delete_total", "Runs deleted by age range at deletion", "", opts)
}

func GaugeStatestoreColdBlocks(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "cold_blocks", "Cold storage blocks on this node, tagged by state", "", opts)
}

func IncrStatestoreColdReadsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "cold_reads_total", "Cold-tier record reads executed, tagged by result", "", opts)
}

func statestoreColdReadDurationOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"cold_read_duration",
		"Latency of cold-tier record reads in microseconds, tagged by result",
		"us",
		StatestoreLatencyBoundaries,
		opts,
	)
}

func HistogramStatestoreColdReadDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Microseconds(), statestoreColdReadDurationOpt(opts))
}

// PrepareStatestoreColdReadDuration binds the cold read duration histogram
// (unit: microseconds) to opts.Tags once for hot-path recording.
func PrepareStatestoreColdReadDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreColdReadDurationOpt(opts))
}

func IncrStatestoreColdFlushesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "cold_flushes_total", "Cold writes including defragmentation and metadata, tagged by result", "", opts)
}

func IncrStatestoreColdFlushBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "cold_flush_bytes_total", "All cold writes including defragmentation and metadata in bytes", "By", opts)
}

func statestoreColdFlushDurationOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"cold_flush_duration",
		"Duration of hot-to-cold flush cycles in milliseconds",
		"ms",
		StatestoreMaintenanceDurationBoundaries,
		opts,
	)
}

func HistogramStatestoreColdFlushDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), statestoreColdFlushDurationOpt(opts))
}

// PrepareStatestoreColdFlushDuration binds the cold flush duration histogram
// (unit: milliseconds) to opts.Tags once.
func PrepareStatestoreColdFlushDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreColdFlushDurationOpt(opts))
}

func IncrStatestoreColdDefragsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "cold_defrags_total", "Cold-tier block defragmentation runs completed, tagged by result", "", opts)
}

func statestoreColdDefragDurationOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"cold_defrag_duration",
		"Duration of cold-tier block defragmentation runs in milliseconds",
		"ms",
		StatestoreMaintenanceDurationBoundaries,
		opts,
	)
}

func HistogramStatestoreColdDefragDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), statestoreColdDefragDurationOpt(opts))
}

// PrepareStatestoreColdDefragDuration binds the cold defrag duration histogram
// (unit: milliseconds) to opts.Tags once.
func PrepareStatestoreColdDefragDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreColdDefragDurationOpt(opts))
}

func GaugeStatestoreColdHalted(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "cold_halted", "1 while cold storage is halted due to a fatal I/O error, 0 otherwise", "", opts)
}

func GaugeStatestoreWALBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "wal_bytes", "Current disk bytes retained across active and sealed WAL segments", "By", opts)
}

func GaugeStatestoreWALSegments(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "wal_segments", "Current WAL segments on this node, tagged by state", "", opts)
}

func IncrStatestoreWALBytesWrittenCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "wal_bytes_written_total", "Bytes written to the WAL, tagged by kind", "By", opts)
}

func IncrStatestoreWALBatchesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "wal_batches_total", "WAL group-commit batches written, tagged by compression", "", opts)
}

func statestoreWALFsyncDurationOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"wal_fsync_duration",
		"Latency of WAL fsync and group-commit flushes in microseconds",
		"us",
		StatestoreLatencyBoundaries,
		opts,
	)
}

func HistogramStatestoreWALFsyncDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Microseconds(), statestoreWALFsyncDurationOpt(opts))
}

// PrepareStatestoreWALFsyncDuration binds the WAL fsync duration histogram
// (unit: microseconds) to opts.Tags once for hot-path recording.
func PrepareStatestoreWALFsyncDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreWALFsyncDurationOpt(opts))
}

func GaugeStatestoreWALHalted(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "wal_halted", "1 while the WAL is halted due to a fatal I/O error, 0 otherwise", "", opts)
}

func IncrStatestoreWALErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "wal_errors_total", "WAL I/O and persistence errors encountered, tagged by op", "", opts)
}

func IncrStatestoreWALReclaimsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "wal_reclaims_total", "WAL segment reclamation passes executed, tagged by result", "", opts)
}

func IncrStatestoreWALReclaimedSegmentsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "wal_reclaimed_segments_total", "Sealed WAL segments reclaimed and deleted", "", opts)
}

func GaugeStatestoreWALAutoSyncShards(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "wal_autosync_shards", "Shards currently participating in WAL auto-sync", "", opts)
}

func GaugeStatestoreDiskFreeBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "disk_free_bytes", "Available free disk bytes on a state store volume, tagged by volume", "By", opts)
}

func GaugeStatestoreDiskTotalBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "disk_total_bytes", "Total disk bytes on a state store volume, tagged by volume", "By", opts)
}

// ========================
//
//	KV Storage & Overlay
//
// ========================

func GaugeStatestoreKVOverlayBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "kv_overlay_bytes", "Bytes currently buffered in the KV in-memory write overlay", "By", opts)
}

func GaugeStatestoreKVOverlayBudgetBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "kv_overlay_budget_bytes", "Configured byte budget for the KV in-memory write overlay", "By", opts)
}

func IncrStatestoreKVOverlayPressureWakesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_overlay_pressure_wakes_total", "Background persist wakes triggered by KV overlay memory pressure", "", opts)
}

func GaugeStatestoreKVApplyLagLSN(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "kv_apply_lag_lsn", "LSN lag between the newest applied KV mutation and the persisted checkpoint", "", opts)
}

func GaugeStatestoreKVPersistLatencyMS(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "kv_persist_latency_ms", "Latency of the most recent KV overlay persist flush in milliseconds", "ms", opts)
}

func GaugeStatestoreKVPersistLatencyUS(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "kv_persist_latency_us", "Latency of the most recent KV overlay persist flush in microseconds", "us", opts)
}

func IncrStatestoreKVCommitWaitsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_commit_waits_total", "KV replication waits that started below the requested LSN and have returned", "", opts)
}

func IncrStatestoreKVCommitWakeupsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_commit_wakeups_total", "KV commit channel wakeups by observed progress toward the requested LSN", "", opts)
}

func statestoreKVCommitWaitDurationOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"kv_commit_wait_duration",
		"Time in KV replication waits that started below the requested LSN, in microseconds",
		"us",
		StatestoreLatencyBoundaries,
		opts,
	)
}

func HistogramStatestoreKVCommitWaitDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Microseconds(), statestoreKVCommitWaitDurationOpt(opts))
}

func PrepareStatestoreKVCommitWaitDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreKVCommitWaitDurationOpt(opts))
}

func statestoreKVPersistDurationOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"kv_persist_duration",
		"Duration of KV overlay persist flushes in microseconds",
		"us",
		StatestoreLatencyBoundaries,
		opts,
	)
}

func HistogramStatestoreKVPersistDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Microseconds(), statestoreKVPersistDurationOpt(opts))
}

// PrepareStatestoreKVPersistDuration binds the KV persist duration histogram
// (unit: microseconds) to opts.Tags once for hot-path recording.
func PrepareStatestoreKVPersistDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreKVPersistDurationOpt(opts))
}

func IncrStatestoreKVPersistErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_persist_errors_total", "Errors encountered while persisting KV overlay batches to disk", "", opts)
}

func IncrStatestoreKVSweepRunsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_sweep_runs_total", "Expired-key sweep passes executed on KV shards", "", opts)
}

func IncrStatestoreKVSweepKeysDeletedCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_sweep_keys_deleted_total", "Expired keys deleted by KV sweep passes", "", opts)
}

func IncrStatestoreKVSweepErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_sweep_errors_total", "Errors encountered during KV expired-key sweep passes", "", opts)
}

func IncrStatestoreKVApplyErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_apply_errors_total", "Errors encountered while applying replicated KV mutations", "", opts)
}

func IncrStatestoreKVPebbleBgErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_pebble_bg_errors_total", "Background Pebble errors reported on KV shards, tagged by kind", "", opts)
}

func IncrStatestoreKVPebbleWriteStallsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_pebble_write_stalls_total", "Pebble write stall events observed on KV shards", "", opts)
}

func IncrStatestoreKVPebbleStalledBatchesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_pebble_stalled_batches_total", "KV Pebble apply batches that stalled, counted once per reason", "", opts)
}

func IncrStatestoreKVPebbleStallDurationCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_pebble_stall_duration_total", "Time KV Pebble apply batches spent stalled, by reason", "us", opts)
}

func GaugeStatestoreKVPebbleWriteStallsActive(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "kv_pebble_write_stalls_active", "Number of KV shards currently experiencing an active Pebble write stall", "", opts)
}

func IncrStatestoreKVFlushErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "kv_flush_errors_total", "Errors encountered while flushing KV Pebble memtables", "", opts)
}

func GaugeStatestoreIdemOverlayItems(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "idem_overlay_items", "Entries currently buffered in the idempotency in-memory write overlay", "", opts)
}

func IncrStatestoreIdemPersistErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "idem_persist_errors_total", "Errors encountered while persisting idempotency overlay batches to disk", "", opts)
}

func IncrStatestoreIdemPebbleBgErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "idem_pebble_bg_errors_total", "Background Pebble errors reported on idempotency stores, tagged by kind", "", opts)
}

func IncrStatestoreIdemPebbleWriteStallsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "idem_pebble_write_stalls_total", "Pebble write stall events observed on idempotency stores", "", opts)
}

// ========================
//
//	Replication & Cluster Health
//
// ========================

func GaugeStatestoreReplicaSkew(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "replica_skew", "Largest minus smallest replica count across eligible nodes by shard kind, excluding temporary RF+1 targets", "", opts)
}

func GaugeStatestoreReplicaSkewValid(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "replica_skew_valid", "1 when the current leader has a placement sample with eligible nodes for this shard kind", "", opts)
}

func GaugeStatestoreReplicaImbalancedSeconds(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "replica_imbalanced_seconds", "Continuous seconds with replica skew of at least two during this leadership", "", opts)
}

func GaugeStatestoreReplicaRebalanceLastSuccessTimestampSeconds(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "replica_rebalance_last_success_timestamp_seconds", "Unix time of the last completed voluntary replica move during this leadership, or zero", "", opts)
}

func GaugeStatestoreReplicaRebalanceBlocked(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "replica_rebalance_blocked", "1 for the current reason an imbalanced shard kind cannot start another voluntary move", "", opts)
}

func GaugeStatestoreShards(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "shards", "Shard replicas hosted on this node, tagged by shard_kind, role, and mode", "", opts)
}

func GaugeStatestoreShardsUnderReplicated(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "shards_under_replicated", "Shards led by this node whose in-sync replica set is smaller than target RF, tagged by shard_kind", "", opts)
}

func GaugeStatestoreShardsSingleCopy(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "shards_single_copy", "Shards led by this node whose in-sync replica set has only the primary while target RF is above 1, tagged by shard_kind", "", opts)
}

func GaugeStatestoreShardsKeptData(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "shards_kept_data", "Mounted shard replicas that need a snapshot and keep their local data until one arrives, tagged by shard_kind", "", opts)
}

func GaugeStatestorePrimariesNotOpen(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "primaries_not_open", "Shards whose primary in the routing table is this node and whose replica is not open, tagged by shard_kind", "", opts)
}

func GaugeStatestoreShardsApplyStalled(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "shards_apply_stalled", "Mounted shard replicas whose runtime apply loop is currently stalled, tagged by shard_kind", "", opts)
}

func GaugeStatestoreNodeDegraded(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "node_degraded", "1 while this node is operating in a degraded state, 0 when healthy", "", opts)
}

func IncrStatestoreFencesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "fences_total", "Fencing operations executed by primaries on this node, tagged by shard_kind and reason", "", opts)
}

func GaugeStatestoreTableVersion(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "table_version", "Version of the newest cluster routing table applied on this node", "", opts)
}

func GaugeStatestoreReplicationLagLSNMax(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "replication_lag_lsn_max", "Maximum LSN gap between primary head and a follower across shards led by this node, tagged by shard_kind", "", opts)
}

func GaugeStatestoreReplicationLagBytesMax(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "replication_lag_bytes_max", "Maximum byte lag between primary head and a follower across shards led by this node, tagged by shard_kind", "By", opts)
}

func statestoreReplicationLagLSNOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"replication_lag_lsn",
		"Distribution of follower replication lag in LSN entries, tagged by shard_kind",
		"",
		StatestoreLagLSNBoundaries,
		opts,
	)
}

func HistogramStatestoreReplicationLagLSN(ctx context.Context, lag int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, lag, statestoreReplicationLagLSNOpt(opts))
}

func PrepareStatestoreReplicationLagLSN(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreReplicationLagLSNOpt(opts))
}

func statestoreReplicationLagBytesOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"replication_lag_bytes",
		"Distribution of follower replication lag in bytes, tagged by shard_kind",
		"By",
		StatestoreLagBytesBoundaries,
		opts,
	)
}

func HistogramStatestoreReplicationLagBytes(ctx context.Context, lagBytes int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, lagBytes, statestoreReplicationLagBytesOpt(opts))
}

func PrepareStatestoreReplicationLagBytes(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreReplicationLagBytesOpt(opts))
}

func IncrStatestoreCatchupTransfersCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "catchup_transfers_total", "Shard catchup transfers executed, tagged by kind, stage, and result", "", opts)
}

func IncrStatestoreCatchupTransferBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "catchup_transfer_bytes_total", "Bytes transferred during shard catchup, tagged by kind", "By", opts)
}

func statestoreCatchupTransferDurationOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"catchup_transfer_duration",
		"Duration of shard catchup transfers in milliseconds, tagged by kind and result",
		"ms",
		StatestoreTransferDurationBoundaries,
		opts,
	)
}

func HistogramStatestoreCatchupTransferDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), statestoreCatchupTransferDurationOpt(opts))
}

func PrepareStatestoreCatchupTransferDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreCatchupTransferDurationOpt(opts))
}

func GaugeStatestoreCatchupPacingReservationHorizon(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "catchup_pacing_reservation_horizon", "Maximum time to the next reserved write slot across paced shards in microseconds", "us", opts)
}

func GaugeStatestoreCatchupPacingInterval(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "catchup_pacing_interval", "Maximum effective write pacing interval across shards in microseconds", "us", opts)
}

func GaugeStatestoreCatchupPacingMinInterval(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "catchup_pacing_min_interval", "Maximum pacing floor across active catchup sessions in microseconds", "us", opts)
}

func GaugeStatestoreCatchupPacingActiveShards(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "catchup_pacing_active_shards", "Shards currently executing paced catchup transfers on this node", "", opts)
}

func IncrStatestoreCatchupPacingReservationsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "catchup_pacing_reservations_total", "Primary write reservations during catchup including immediate slots", "", opts)
}

func IncrStatestoreCatchupPacingSaturatedCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "catchup_pacing_saturated_total", "Reservations that would extend the next slot past the catchup wait limit", "", opts)
}

func IncrStatestoreCatchupPacingWaitsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "catchup_pacing_waits_total", "Primary writes that waited after commit during catchup", "", opts)
}

func statestoreCatchupPacingWaitDurationOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"catchup_pacing_wait_duration",
		"Measured post-commit pacing waits in milliseconds",
		"ms",
		StatestoreMaintenanceDurationBoundaries,
		opts,
	)
}

func HistogramStatestoreCatchupPacingWaitDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), statestoreCatchupPacingWaitDurationOpt(opts))
}

func PrepareStatestoreCatchupPacingWaitDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreCatchupPacingWaitDurationOpt(opts))
}

func IncrStatestoreLeaseRenewalsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "lease_renewals_total", "Primary lease renewal attempts, tagged by result", "", opts)
}

func statestoreLeaseRenewalDurationOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"lease_renewal_duration",
		"Duration of primary lease renewal RPCs in milliseconds, tagged by result",
		"ms",
		StatestoreMaintenanceDurationBoundaries,
		opts,
	)
}

func HistogramStatestoreLeaseRenewalDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), statestoreLeaseRenewalDurationOpt(opts))
}

func PrepareStatestoreLeaseRenewalDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreLeaseRenewalDurationOpt(opts))
}

func statestoreQuorumCommitDurationOpt(opts HistogramOpt) HistogramOpt {
	return statestoreHistogramOpt(
		"quorum_commit_duration",
		"Time from primary append to quorum commit acknowledgement in microseconds, tagged by shard_kind and result",
		"us",
		StatestoreLatencyBoundaries,
		opts,
	)
}

func HistogramStatestoreQuorumCommitDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Microseconds(), statestoreQuorumCommitDurationOpt(opts))
}

// PrepareStatestoreQuorumCommitDuration binds the quorum commit duration
// histogram (unit: microseconds) to opts.Tags once for hot-path recording.
func PrepareStatestoreQuorumCommitDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreQuorumCommitDurationOpt(opts))
}

func IncrStatestoreSlowFollowerEventsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "slow_follower_events_total", "Slow-follower events observed by a primary, tagged by action", "", opts)
}

func IncrStatestoreISRChangesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "isr_changes_total", "In-sync replica set membership changes, tagged by action and reason", "", opts)
}

func GaugeStatestoreTombstoneOutboxDepth(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "tombstone_outbox_depth", "Pending cross-shard tombstone entries queued in the outbox", "", opts)
}

func IncrStatestoreTombstoneOutboxRetriesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "tombstone_outbox_retries_total", "Cross-shard tombstone outbox delivery retries, tagged by result", "", opts)
}

func IncrStatestoreTombstoneOutboxDeliveredCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "tombstone_outbox_delivered_total", "Cross-shard tombstone outbox entries acknowledged and retired", "", opts)
}

func IncrStatestoreTombstoneOutboxFailuresCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "tombstone_outbox_failures_total", "Cross-shard tombstone outbox delivery failures, tagged by reason", "", opts)
}

func IncrStatestoreTombstoneReemitRunsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "tombstone_reemit_runs_total", "Cross-shard tombstone re-emission passes executed, tagged by result", "", opts)
}

func IncrStatestoreCatchupFailuresCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "catchup_failures_total", "Shard catchup failures encountered, tagged by shard_kind, kind, role, and reason", "", opts)
}

func IncrStatestoreCatchupRetriesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "catchup_retries_total", "Shard catchup attempts retried, tagged by shard_kind", "", opts)
}

func IncrStatestoreTailSubscriberOverflowsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "tail_subscriber_overflows_total", "Replication tail subscriber queue overflows, tagged by shard_kind", "", opts)
}

func IncrStatestoreReplBatchErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "repl_batch_errors_total", "Replication batch processing errors, tagged by shard_kind and reason", "", opts)
}

func IncrStatestoreReplBudgetBlocksCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "repl_budget_blocks_total", "Replication sends blocked by the byte budget, tagged by shard_kind", "", opts)
}

func GaugeStatestoreReplByteBudgetUsedBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "repl_byte_budget_used_bytes", "Bytes currently reserved against the replication byte budget", "By", opts)
}

func GaugeStatestoreReplByteBudgetLimitBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "repl_byte_budget_limit_bytes", "Configured byte limit for the replication byte budget", "By", opts)
}

func IncrStatestoreFollowerDivergencesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "follower_divergences_total", "Follower log divergences detected against the primary, tagged by shard_kind and reason", "", opts)
}

func IncrStatestoreReplicaProposalsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "replica_proposals_total", "Replica membership proposals processed, tagged by shard_kind, action, and result", "", opts)
}

func IncrStatestoreControllerStepsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "controller_steps_total", "Cluster controller reconciliation steps executed, tagged by result", "", opts)
}

func IncrStatestoreControllerActionsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "controller_actions_total", "Cluster controller actions executed, tagged by action and result", "", opts)
}

func IncrStatestoreControllerFailoverBlockedCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "controller_failover_blocked_total", "Cluster controller failover attempts blocked, tagged by reason", "", opts)
}

func IncrStatestoreReconcileCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "reconcile_total", "Node shard reconciliation passes executed, tagged by result", "", opts)
}

func IncrStatestoreShardMountErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "shard_mount_errors_total", "Errors encountered while mounting shard replicas, tagged by shard_kind", "", opts)
}

func IncrStatestoreQueueGroupReopensCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "queue_group_reopens_total", "Queue groups stopped by full disk, tagged by state (waiting, reopening, failed, reopened, wal_enospc, manifest_enospc)", "", opts)
}

func IncrStatestoreLeaseRenewalErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "lease_renewal_errors_total", "Primary lease renewal errors encountered, tagged by reason", "", opts)
}

func GaugeStatestoreLeaseMinRemainingMS(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "lease_min_remaining_ms", "Minimum remaining primary lease duration across shards led by this node in milliseconds", "ms", opts)
}

func IncrStatestoreNodeRegisterAttemptsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "node_register_attempts_total", "Cluster node registration attempts executed, tagged by result", "", opts)
}

func IncrStatestoreRemoteCoordWatchErrorsCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "remote_coord_watch_errors_total", "Errors encountered while watching the remote cluster coordinator", "", opts)
}

// ========================
//
//	Admission, Compaction Debt & Catchup Bandwidth
//
// ========================

func GaugeStatestoreWALPendingBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "wal_pending_bytes", "Unflushed WAL bytes currently queued awaiting group-commit sync", "By", opts)
}

func GaugeStatestoreWALFsyncLastUS(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "wal_fsync_last_us", "Duration of the most recent WAL fsync in microseconds", "us", opts)
}

func GaugeStatestoreWALFsyncMaxUS(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "wal_fsync_max_us", "Maximum observed WAL fsync duration in the reporting window in microseconds", "us", opts)
}

func GaugeStatestoreDiskFull(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "disk_full", "1 while a state store volume is above the disk-full admission threshold, 0 otherwise, tagged by volume", "", opts)
}

func IncrStatestoreWriteAdmissionRejected(ctx context.Context, delta int64, opts CounterOpt) {
	statestoreCounter(ctx, delta, "write_admission_rejected_total", "Foreground write requests rejected by node write admission control, tagged by reason", "", opts)
}

func GaugeStatestorePebbleCompactionLimit(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "pebble_compaction_limit", "Maximum concurrent compactions the node scheduler permits", "", opts)
}

func GaugeStatestorePebbleCompactionSlotsInUse(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "pebble_compaction_slots_in_use", "Node compaction slots reserved or in use", "", opts)
}

func GaugeStatestorePebbleCompactionWaitingDBs(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "pebble_compaction_waiting_dbs", "Pebble DBs waiting for a node slot with room under their own compaction limit", "", opts)
}

func GaugeStatestorePebbleCompactionRegisteredDBs(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "pebble_compaction_registered_dbs", "Pebble DBs registered with the node compaction scheduler", "", opts)
}

func GaugeStatestorePebbleCompactionDebtBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "pebble_compaction_debt_bytes", "Estimated Pebble compaction debt in bytes across mounted shards, tagged by shard_kind", "By", opts)
}

func GaugeStatestorePebbleCompactionInProgressBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "pebble_compaction_in_progress_bytes", "Estimated Pebble compaction bytes currently in progress across mounted shards, tagged by shard_kind", "By", opts)
}

func GaugeStatestorePebbleL0Files(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "pebble_l0_files", "Total Pebble L0 SSTable files across mounted shards, tagged by shard_kind", "", opts)
}

func GaugeStatestorePebbleL0SublevelsMax(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "pebble_l0_sublevels_max", "Maximum Pebble L0 sublevel count observed across mounted shards, tagged by shard_kind", "", opts)
}

func GaugeStatestorePebbleL0Bytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "pebble_l0_bytes", "Total Pebble L0 bytes across mounted shards, tagged by shard_kind", "By", opts)
}

func IncrStatestoreCatchupStreamBytes(ctx context.Context, delta int64, opts CounterOpt) {
	statestoreCounter(ctx, delta, "catchup_stream_bytes_total", "Real-time catchup stream bytes transferred, tagged by direction", "By", opts)
}

func IncrStatestoreCatchupDeltaChunks(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "catchup_delta_chunks_total", "Distinct delta chunks served by source", "", opts)
}

func IncrStatestoreCatchupDeltaBytes(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "catchup_delta_bytes_total", "WAL bytes read and record payload bytes served during streamed delta catchup", "By", opts)
}

func IncrStatestoreCatchupDeltaPinTime(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "catchup_delta_pin_microseconds_total", "Time that streamed delta sessions held WAL pins", "us", opts)
}

func IncrStatestoreCatchupDeltaFallbacks(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "catchup_delta_fallbacks_total", "Streamed delta attempts that require a snapshot by reason", "", opts)
}

func GaugeStatestoreCatchupBandwidthLimitBytesPerSec(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "catchup_bandwidth_limit_bytes_per_sec", "Configured catchup streaming bandwidth limit in bytes per second", "By/s", opts)
}

const CounterStatestoreCodecTrailingBytesIgnored = "inngest_statestore_codec_trailing_bytes_ignored_total"

func IncrStatestoreCodecTrailingBytesIgnoredCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "codec_trailing_bytes_ignored_total", "Unknown trailing wire bytes ignored by state store RPC decoders during mixed-version rolling upgrades", "", opts)
}

func GaugeStatestoreLockHoldMax(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "lock_hold_max", "Longest completed exclusive lock hold since the last process flush, tagged by lock", "ns", opts)
}

func PrepareStatestorePeerCommitWaitDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, statestoreHistogramOpt("peer_commit_wait_duration", "Time waiting for a required peer to acknowledge a pending commit target, tagged by shard_kind", "us", StatestoreLatencyBoundaries, opts))
}
