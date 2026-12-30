package metrics

import (
	"context"
	"time"
)

var (
	// in milliseconds
	DefaultBoundaries          = []float64{10, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 30000, 60000}
	QueueItemLatencyBoundaries = []float64{
		5, 10, 50, 100, 200, 500, // < 1s
		1000, 2000, 5000, 30_000, // < 1m
		60_000, 300_000, // < 10m
		600_000, 1_800_000, // < 1h
	}

	fastPathExecutionLatencyBoundaries = []float64{
		1, 2, 5, 10, 20, 50, 100, 200, 500,
		1000, 2000, 5000, 10_000, 15_000, 20_000, 30_000,
		60_000, 300_000, 600_000,
	}

	queueItemStartLatencyBoundaries = []float64{
		1, 2, 5, 10, 20, 50, 100, 200, 500,
		1000, 2000, 5000, 10_000, 30_000,
		60_000, 300_000, 600_000, 1_800_000, // < 1h
		3_600_000, 10_800_000, // < 3h
	}

	cancellationReadDurationBoundaries = []float64{
		5, 10, 50, 100, 200, 500, // < 1s
		1000, 2000, 5000, 30_000, // < 1m
		60_000, 120_000, 300_000, // < 10m
		600_000, 1_800_000, // < 1h
	}

	processPartitionBoundaries = []float64{
		5, 10, 25, 50, 100, 200, // < 1s
		400, 600, 800, 1_000,
		1_500, 2_000, 4_000,
		8_000, 15_000,
	}

	peekSizeBoundaries = []float64{10, 30, 50, 100, 250, 500, 1000, 3000, 5000}

	// insightsQueryRowCountBoundaries spans 0 up through
	// pkg/duckdb/insights' hard row-count ceiling (defaultInsightsLimit,
	// 1000) rather than the generic DefaultBoundaries set, since a value
	// past that ceiling can never actually occur.
	insightsQueryRowCountBoundaries = []float64{1, 5, 10, 25, 50, 100, 250, 500, 1000}

	cancellationReadSizeBoundaries = []float64{10, 50, 100, 250, 500, 1000, 2500, 5000, 10_000, 25_000, 50_000, 75_000, 100_000}

	PausesBoundaries = []float64{
		5, 10, 50, 100, 200, 500, // < 1s
		1000, 2000, 5000, 30_000, // < 1m
		60_000, 300_000, // < 10m
		600_000, 1_800_000, // < 1h
		3_600_000, // 1h
	}

	constraintAPIRequestStateSizeBoundaries = []float64{
		512,             // 512 bytes
		1024,            // 1 KiB
		4 * 1024,        // 4 KiB
		8 * 1024,        // 8 KiB
		16 * 1024,       // 16 KiB
		32 * 1024,       // 32 KiB
		64 * 1024,       // 64 KiB
		128 * 1024,      // 128 KiB
		256 * 1024,      // 256 KiB
		512 * 1024,      // 512 KiB
		1024 * 1024,     // 1 MiB
		2 * 1024 * 1024, // 2 MiB
		4 * 1024 * 1024, // 4 MiB
	}

	stateStoreBytesWrittenBoundaries = []float64{
		32,              // 32 bytes
		128,             // 128 bytes
		512,             // 512 bytes
		1024,            // 1 KiB
		4 * 1024,        // 4 KiB
		16 * 1024,       // 16 KiB
		64 * 1024,       // 64 KiB
		256 * 1024,      // 256 KiB
		512 * 1024,      // 512 KiB
		1024 * 1024,     // 1 MiB
		2 * 1024 * 1024, // 2 MiB
		3 * 1024 * 1024, // 3 MiB
		4 * 1024 * 1024, // 4 MiB
	}

	ConstraintAPIDurationBoundaries = []float64{
		5,
		10,
		15,
		25,
		50,
		100,
		200,
		500,
		1000,
		2000,
		5000,
		10000,
		30000,
		60000,
	}

	runStateResidenceDurationBoundaries = []float64{
		1_000,          // 1s
		10_000,         // 10s
		60_000,         // 1m
		300_000,        // 5m
		1_800_000,      // 30m
		3_600_000,      // 1h
		21_600_000,     // 6h
		86_400_000,     // 1d
		604_800_000,    // 7d
		2_592_000_000,  // 30d
		7_776_000_000,  // 90d
		31_536_000_000, // 365d
	}

	runStateStepCountBoundaries = []float64{1, 2, 5, 10, 15, 20, 50, 100, 250, 500, 1000}
)

func HistogramQueueItemLatency(ctx context.Context, value int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, value, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_item_latency_duration",
		Description: "Distribution of queue item latency",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  QueueItemLatencyBoundaries,
	})
}

func HistogramFastPathExecutionLatency(ctx context.Context, value int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, value, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "fast_path_execution_latency",
		Description: "Time from queue enqueue to hinted work starting, including scheduled and capacity delays",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  fastPathExecutionLatencyBoundaries,
	})
}

// HistogramQueueItemStartLatency records due-to-start time for every queue item,
// including time spent waiting for concurrency, throttle or backlog capacity.
// It is measured the same way for every queue backend.
func HistogramQueueItemStartLatency(ctx context.Context, value int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, value, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_item_start_latency",
		Description: "Time from a queue item being due to it starting, including capacity and backlog waits",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  queueItemStartLatencyBoundaries,
	})
}

func HistogramProcessPartitionDuration(ctx context.Context, value int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, value, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_process_partition_duration",
		Description: "Distribution of how long it takes to process a partition",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  processPartitionBoundaries,
	})
}

func HistogramQueueOperationDuration(ctx context.Context, value int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, value, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_operation_duration",
		Description: "Distribution of atomic queueing operation durations",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  processPartitionBoundaries,
	})
}

func HistogramQueuePeekSize(ctx context.Context, value int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, value, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_peek_size",
		Description: "Distribution of the number of items being peeked on each call",
		Tags:        opts.Tags,
		Boundaries:  peekSizeBoundaries,
	})
}

func HistogramQueuePeekEWMA(ctx context.Context, value int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, value, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_peek_ewma",
		Description: "Distribution of the EWMA values for peeks",
		Tags:        opts.Tags,
		Boundaries:  peekSizeBoundaries,
	})
}

func HistogramQueueOperationDelay(ctx context.Context, delay time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, delay.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_operation_delay",
		Description: "Distribution of queue item operation delays",
		Tags:        opts.Tags,
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramRedisCommandDuration(ctx context.Context, value int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, value, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "redis_command_duration",
		Description: "Redis command duration",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramTTLUpsertDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "ttlupsert_duration",
		Description: "Duration of ttlupsert database upserts",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramAggregatePausesLoadDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "aggr_pauses_load_duration",
		Description: "Duration for loading aggregate pauses processing",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  PausesBoundaries,
	})
}

func HistogramAggregatePausesEvalDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "aggr_pauses_eval_duration",
		Description: "Duration for evaluating aggregate pauses processing",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  PausesBoundaries,
	})
}

func HistogramConnectProxyAckTime(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_proxy.ack_time",
		Description: "Duration for a request to be acknowledged",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  PausesBoundaries,
	})
}

func HistogramConnectGatewayDrainDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.drain_duration",
		Description: "Duration from sending GATEWAY_CLOSING to the worker until the WebSocket is closed.",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramConnectExecutorEndToEndDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_proxy.end_to_end_duration",
		Description: "Duration for a request to be proxied and for the response to be received by the executor.",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries: []float64{
			5, 10, 25, 50, 100, 250, 500, 1000, // < 1s
			5000, 10000, 30_000, 60_000, 120_000,
			300_000, 900_000, 1_800_000, // 5m, 15m, 30m
			3_600_000, 7_200_000, // 1h, 2h
		},
	})
}

func HistogramConnectSetupDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.connection.setup_duration",
		Description: "Duration from starting to set up the connection to being fully ready.",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  PausesBoundaries,
	})
}

func HistogramConnectSyncDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.connection.sync_duration",
		Description: "End to end duration for the out-of-band sync request initiated by the connect gateway.",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  PausesBoundaries,
	})
}

func HistogramConnectAppLoaderDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.connection.app_loader_duration",
		Description: "Duration for loading the app during connection setup in the connect gateway.",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  PausesBoundaries,
	})
}

func HistogramHTTPDNSLookupDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "httpdriver_dns_lookup_duration",
		Description: "Distribution of DNS lookup durations",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries: []float64{
			5, 10, 25, 50, 100, 250, 500, 1000, // < 1s
			2500, 5000, 10000,
		},
	})
}

func HistogramHTTPTCPConnDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "httpdriver_tcp_conn_duration",
		Description: "Distribution of TCP Handshake durations",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries: []float64{
			5, 10, 25, 50, 100, 250, 500, 1000, // < 1s
			2500, 5000, 10000, 30_000,
		},
	})
}

func HistogramHTTPTLSHandshakeDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "httpdriver_tls_handshake_duration",
		Description: "Distribution of TLS Handshake durations",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries: []float64{
			5, 10, 25, 50, 100, 250, 500, 1000, // < 1s
			2500, 5000, 10000, 30_000, 60_000, 120_000,
			300_000,
		},
	})
}

func HistogramHTTPServerProcessingDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "httpdriver_request_sent_duration",
		Description: "Distribution of the outbound request durations",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries: []float64{
			5, 10, 25, 50, 100, 250, 500, 1000, // < 1s
			5000, 10000, 30_000, 60_000, 120_000,
			300_000, 900_000, 1_800_000, // 5m, 15m, 30m
		},
	})
}

func HistogramHTTPAPIDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "http_api_duration",
		Description: "API request duration in ms",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramHTTPAPIBytesWritten(ctx context.Context, bytes int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, bytes, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "http_api_bytes_written",
		Description: "API response size in bytes",
		Tags:        opts.Tags,
		Unit:        "bytes",
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramPauseBlockFlushLatency(ctx context.Context, delay time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, delay.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "pauses_block_flush_duration",
		Description: "Distribution of pauses block flush latency",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramPauseBlockFetchLatency(ctx context.Context, delay time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, delay.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "pauses_block_fetch_duration",
		Description: "Distribution of pauses block fetching latency",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramPauseDeleteLatencyAfterBlockFlush(ctx context.Context, delay time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, delay.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "pauses_delete_after_flush_duration",
		Description: "Distribution of pauses deletion duration after flushing a block",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  PausesBoundaries,
	})
}

func HistogramSpanFlush(ctx context.Context, delay time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, delay.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "span_flush_duration",
		Description: "Distribution of span flushes from tracing",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  QueueItemLatencyBoundaries,
	})
}

func HistogramPauseBlockCompactionDuration(ctx context.Context, delay time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, delay.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "pauses_block_compaction_duration",
		Description: "Distribution of pause block compaction duration per block",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  PausesBoundaries,
	})
}

func HistogramConstraintAPIScavengerShardProcessDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_scavenger_shard_process_duration",
		Description: "Distribution of scavenger shard processing time duration",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

func histogramConstraintAPIScavengerLeaseAgeOpts(opts HistogramOpt) HistogramOpt {
	return HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_scavenger_shard_lease_age",
		Description: "Distribution of scavenger expired lease age",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	}
}

func HistogramConstraintAPIScavengerLeaseAge(ctx context.Context, age time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, age.Milliseconds(), histogramConstraintAPIScavengerLeaseAgeOpts(opts))
}

// PrepareConstraintAPIScavengerLeaseAge binds the histogram to opts.Tags once.  see
// PreparedHistogram.
func PrepareConstraintAPIScavengerLeaseAge(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, histogramConstraintAPIScavengerLeaseAgeOpts(opts))
}

func HistogramCheckpointStartLatency(ctx context.Context, age time.Duration, typ string, opts HistogramOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}
	opts.Tags["type"] = typ

	RecordIntHistogramMetric(ctx, age.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "checkpoint_start_latency",
		Description: "Distribution of time it took to receive the API request and start processing",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramCheckpointAsyncDispatchValidationDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "checkpoint_async_dispatch_validation_duration",
		Description: "Distribution of time spent validating async checkpoint dispatch staleness, tagged by result",
		Tags:        opts.Tags,
		Unit:        "ms",
		// Fast-path skips are sub-ms; the slow path is dominated by a single
		// Redis HGET (~1–10ms typical). DefaultBoundaries (10ms+) collapses
		// both into one bucket. Top bucket of 1s catches anomalies.
		Boundaries: []float64{1, 2, 5, 10, 25, 50, 100, 250, 500, 1000},
	})
}

func HistogramQueueScavengerPartitionScavengeDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_partition_scavenge_duration",
		Description: "Distribution of queue scavenger duration",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramCancellationReadSize(ctx context.Context, value int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, value, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "cancellation_read_size",
		Description: "Distribution of the number of items being read in single operations by the cancellation read writer",
		Tags:        opts.Tags,
		Boundaries:  cancellationReadSizeBoundaries,
	})
}

func HistogramCancellationReadDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "cancellation_read_duration",
		Description: "Distribution of cancellation read duration",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  cancellationReadDurationBoundaries,
	})
}

func HistogramExecutorLatency(ctx context.Context, dur time.Duration, typ string, opts HistogramOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}
	opts.Tags["type"] = typ

	RecordIntHistogramMetric(ctx, dur.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "execution_latency",
		Description: "Distribution of latency within the executor",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  PausesBoundaries,
	})
}

func HistogramCancellationCheckDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "cancellation_check_duration",
		Description: "Distribution of cancellation check duration",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  cancellationReadDurationBoundaries,
	})
}

func HistogramScheduleDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "schedule_duration",
		Description: "Distribution of schedule duration with constraint API tracking",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramConstraintAPIRequestStateSize(ctx context.Context, size int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, size, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_request_state_size",
		Description: "Distribution of request state size",
		Tags:        opts.Tags,
		Unit:        "bytes",
		Boundaries:  constraintAPIRequestStateSizeBoundaries,
	})
}

func HistogramConstraintAPILuaScriptDuration(ctx context.Context, duration time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, duration.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_lua_duration",
		Description: "Distribution of Lua script duration",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  ConstraintAPIDurationBoundaries,
	})
}

func histogramConstraintAPIRequestLatencyOpts(opts HistogramOpt) HistogramOpt {
	return HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_request_latency",
		Description: "Distribution of request latency",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  ConstraintAPIDurationBoundaries,
	}
}

func HistogramConstraintAPIRequestLatency(ctx context.Context, latency time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, latency.Milliseconds(), histogramConstraintAPIRequestLatencyOpts(opts))
}

// PrepareConstraintAPIRequestLatency binds the histogram to opts.Tags once.  see
// PreparedHistogram.
func PrepareConstraintAPIRequestLatency(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, histogramConstraintAPIRequestLatencyOpts(opts))
}

func histogramConstraintAPIRetryAfterDurationOpts(opts HistogramOpt) HistogramOpt {
	return HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_retry_after_duration",
		Description: "Distribution of retry after values",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  ConstraintAPIDurationBoundaries,
	}
}

func HistogramConstraintAPIRetryAfterDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), histogramConstraintAPIRetryAfterDurationOpts(opts))
}

// PrepareConstraintAPIRetryAfterDuration binds the histogram to opts.Tags once.  see
// PreparedHistogram.
func PrepareConstraintAPIRetryAfterDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, histogramConstraintAPIRetryAfterDurationOpts(opts))
}

func HistogramConstraintAPILimitingConstraintCacheTTL(ctx context.Context, ttl time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, ttl.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_limiting_constraint_cache_ttl",
		Description: "Distribution of cache TTL values",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  ConstraintAPIDurationBoundaries,
	})
}

func HistogramConstraintAPICacheEvictedRemainingTTL(ctx context.Context, ttl time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, ttl.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_cache_evicted_remaining_ttl",
		Description: "Distribution of remaining TTL for items evicted due to cache size pressure",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  ConstraintAPIDurationBoundaries,
	})
}

func HistogramConstraintAPIQueueItemLeaseTTL(ctx context.Context, ttl time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, ttl.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_queue_item_lease_ttl",
		Description: "Distribution of item lease age",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  ConstraintAPIDurationBoundaries,
	})
}

func HistogramQueueSuccessivePeekedItems(ctx context.Context, count int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, count, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_successive_peeked_items",
		Description: "Distribution of number of peeked items with same backlog",
		Tags:        opts.Tags,
		Boundaries: []float64{
			1, 2, 5, 10, 15, 20, 25, 30, 50, 100, 200, 500, 1000,
		},
	})
}

func HistogramQueueRatioBacklogsToPeekedItems(ctx context.Context, count int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, count, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_ratio_backlogs_to_peeked_items",
		Description: "Distribution of ratio of backlogs to peeked items",
		Tags:        opts.Tags,
		Boundaries: []float64{
			1, 5, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100,
		},
	})
}

func HistogramQueueBacklogGroupingDuration(ctx context.Context, dur int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_backlog_grouping_duration",
		Description: "Distribution of time required to group all peeked items by backlog",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  ConstraintAPIDurationBoundaries,
	})
}

func HistogramStateWrittenCounter(ctx context.Context, bytes int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, bytes, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "state_store_bytes_written_hist",
		Description: "Distribution of bytes written to the state store",
		Tags:        opts.Tags,
		Unit:        "bytes",
		Boundaries:  stateStoreBytesWrittenBoundaries,
	})
}

func histogramConstraintAPISemaphoreDurationOpts(opts HistogramOpt) HistogramOpt {
	return HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_semaphore_duration",
		Description: "Distribution of semaphore manager operation duration",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  ConstraintAPIDurationBoundaries,
	}
}

func HistogramConstraintAPISemaphoreDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), histogramConstraintAPISemaphoreDurationOpts(opts))
}

// PrepareConstraintAPISemaphoreDuration binds the histogram to opts.Tags once.  see
// PreparedHistogram.
func PrepareConstraintAPISemaphoreDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, histogramConstraintAPISemaphoreDurationOpts(opts))
}

func HistogramDefersLoadDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "defers_load_duration",
		Description: "Distribution of LoadDefers latency in run finalize, including retries",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

func HistogramDefersPerRun(ctx context.Context, count int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, count, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "defers_per_run",
		Description: "Distribution of the number of defers loaded per finalized run",
		Tags:        opts.Tags,
		Boundaries:  []float64{1, 2, 5, 10, 15, 20},
	})
}

func HistogramRunStateResidenceDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	if dur < 0 {
		dur = 0
	}

	RecordIntHistogramMetric(ctx, dur.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "run_state_residence_duration",
		Description: "Distribution of time between run creation and finalization state delete outcome",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  runStateResidenceDurationBoundaries,
	})
}

func HistogramRunStateStepCount(ctx context.Context, count int64, opts HistogramOpt) {
	if count < 0 {
		count = 0
	}

	RecordIntHistogramMetric(ctx, count, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "run_state_step_count",
		Description: "Distribution of completed step count per finalized run",
		Tags:        opts.Tags,
		Boundaries:  runStateStepCountBoundaries,
	})
}

func HistogramMetadataGetParentSpanDuration(
	ctx context.Context,
	dur time.Duration,
	attempts int,
	opts HistogramOpt,
) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}

	// Always be true, but we'll add this check to protect cardinality just in
	// case
	if attempts < 10 {
		opts.Tags["attempts"] = attempts
	}

	RecordIntHistogramMetric(ctx, dur.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "metadata_get_parent_span_duration",
		Description: "Distribution of latency when getting parent span in metadata endpoint",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  []float64{10, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 30000, 60000, 120_000},
	})
}

// HistogramInsightsQueryDuration records one duckdbInsightsQuery GQL call's
// end-to-end duration (Transpile through Execute), tagged by outcome status
// -- see IncrInsightsQueryCounter's doc comment for why this exists.
func HistogramInsightsQueryDuration(ctx context.Context, dur time.Duration, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, dur.Milliseconds(), HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "insights_query_duration",
		Description: "Duration of an insights query, from transpile through execution, in ms",
		Tags:        opts.Tags,
		Unit:        "ms",
		Boundaries:  DefaultBoundaries,
	})
}

// HistogramInsightsQueryRowCount records how many rows a successful
// duckdbInsightsQuery call returned.
func HistogramInsightsQueryRowCount(ctx context.Context, count int64, opts HistogramOpt) {
	RecordIntHistogramMetric(ctx, count, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "insights_query_row_count",
		Description: "Number of rows returned by a successful insights query",
		Tags:        opts.Tags,
		Unit:        "rows",
		Boundaries:  insightsQueryRowCountBoundaries,
	})
}
