package metrics

import (
	"context"
	"time"
)

// Metrics for the replicated state store in pkg/statestore. Every label value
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

// ========================
//
//	Engine Storage & Tiering
//
// ========================

func GaugeStatestoreLiveRecords(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "live_records", "Live records indexed in the state store engine, tagged by tier and shard_kind", "", opts)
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

func GaugeStatestoreColdDiskBytes(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "cold_disk_bytes", "Disk bytes occupied by allocated cold and jumbo blocks, tagged by block_kind", "By", opts)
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
	statestoreCounter(ctx, n, "cold_flushes_total", "Hot-to-cold record flushes completed, tagged by result", "", opts)
}

func IncrStatestoreColdFlushBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	statestoreCounter(ctx, n, "cold_flush_bytes_total", "Bytes written during hot-to-cold flushes", "By", opts)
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

// ========================
//
//	Replication & Cluster Health
//
// ========================

func GaugeStatestoreShards(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "shards", "Shard replicas hosted on this node, tagged by shard_kind, role, and mode", "", opts)
}

func GaugeStatestoreShardsUnderReplicated(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "shards_under_replicated", "Shards led by this node whose in-sync replica set is smaller than target RF, tagged by shard_kind", "", opts)
}

func GaugeStatestoreShardsSingleCopy(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "shards_single_copy", "Shards led by this node whose in-sync replica set has only the primary while target RF is above 1, tagged by shard_kind", "", opts)
}

func GaugeStatestorePrimariesNotOpen(ctx context.Context, val int64, opts GaugeOpt) {
	statestoreGauge(ctx, val, "primaries_not_open", "Shards whose primary in the routing table is this node and whose replica is not open, tagged by shard_kind", "", opts)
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
