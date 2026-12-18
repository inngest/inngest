package metrics

import (
	"context"
)

func IncrQueueCapacityLeaseRepairCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName: opts.PkgName, MetricName: "queue_capacity_lease_repair_total",
		Description: "Capacity lease repair attempts and deferred partition scans",
		Tags:        opts.Tags,
	})
}

func IncrQueuePartitionLeasedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_partition_lease_total",
		Description: "The total number of queue partitions leased",
		Tags:        opts.Tags,
	})
}

func IncrQueueProcessNoCapacityCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_process_no_capacity_total",
		Description: "Total number of times the queue no longer has capacity to process items",
		Tags:        opts.Tags,
	})
}

func IncrQueueItemProcessedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_process_item_total",
		Description: "Total number of queue items processed",
		Tags:        opts.Tags,
	})
}

func IncrQueueItemNotFoundCapacityCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_item_not_found_capacity_total",
		Description: "Capacity leases acquired for queue items that were gone at item lease, by outcome",
		Tags:        opts.Tags,
	})
}

func IncrQueueArchivedWorkspaceAppSemaphoreBypassCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_archived_workspace_app_semaphore_bypass_total",
		Description: "Total app semaphore checks bypassed to drain archived workspace queue items",
		Tags:        opts.Tags,
	})
}

func IncrQueueItemEarliestPeekTimeCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_item_earliest_peek_time_total",
		Description: "Total number of queue items considered for earliest peek time stamping",
		Tags:        opts.Tags,
	})
}

func IncrQueuePartitionLeaseContentionCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_partition_lease_contention_total",
		Description: "The total number of times contention occurred for partition leasing",
		Tags:        opts.Tags,
	})
}

func IncrQueuePartitionProcessNoCapacityCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_partition_process_no_capacity_total",
		Description: "The number of times the queue no longer has capacity to process partitions",
		Tags:        opts.Tags,
	})
}

func IncrQueuePartitionConcurrencyLimitCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_partition_concurrency_limit_total",
		Description: "The total number of times the queue partition hits concurrency limits",
		Tags:        opts.Tags,
	})
}

func IncrQueueScanNoCapacityCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_scan_no_capacity_total",
		Description: "The total number of times the queue no longer have workers to scan",
		Tags:        opts.Tags,
	})
}

func IncrQueueScanCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_scan_total",
		Description: "The total number of times we scanned the queue",
		Tags:        opts.Tags,
	})
}

func IncrQueuePartitionScannedCounter(ctx context.Context, parts int64, opts CounterOpt) {
	RecordCounterMetric(ctx, parts, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_partitions_scanned_total",
		Description: "The total number of partitions we peeked in a single scan loop",
		Tags:        opts.Tags,
	})
}

func IncrQueuePartitionProcessedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_partition_processed_total",
		Description: "The total number of queue partitions processed",
		Tags:        opts.Tags,
	})
}

func IncrQueueDeletedAccountPartitionCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_deleted_account_partition_total",
		Description: "The total number of queue partitions found for deleted accounts",
		Tags:        opts.Tags,
	})
}

func IncrPartitionGoneCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "partition_gone_total",
		Description: "The total number of times a worker didn't find a partition",
		Tags:        opts.Tags,
	})
}

func IncrQueueItemStatusCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_item_status_total",
		Description: "Total number of queue items in each status",
		Tags:        opts.Tags,
	})
}

func IncrQueueSequentialLeaseClaimsCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_sequential_lease_claims_total",
		Description: "Total number of sequential lease claimed by worker",
		Tags:        opts.Tags,
	})
}

func WorkerQueueCapacityCounter(ctx context.Context, incr int64, opts CounterOpt) {
	RecordUpDownCounterMetric(ctx, incr, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_worker_capacity_in_use",
		Description: "Capacity of current worker",
		Tags:        opts.Tags,
	})
}

func IncrExecutorScheduleCount(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "executor_scheduled_total",
		Description: "Total number of executor schedule calls",
		Tags:        opts.Tags,
	})
}

func IncrScheduleFreshStateQueueDuplicateCounter(ctx context.Context, opts CounterOpt) {
	// This should not happen for Redis state: run-level idempotency is claimed
	// atomically before state creation, so a duplicate should adopt the
	// existing run ID instead of creating fresh state.
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "schedule_fresh_state_queue_duplicate_total",
		Description: "Fresh run states created before queue idempotency rejected the schedule",
		Tags:        opts.Tags,
	})
}

func IncrBatchScheduledCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "new_batch_scheduled_total",
		Description: "Total number of new batch scheduled",
		Tags:        opts.Tags,
	})
}

func IncrBatchProcessStartCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "batch_processing_started_total",
		Description: "Total number of completed batches for event batching, either through timeout or full batch.",
		Tags:        opts.Tags,
	})
}

func IncrInstrumentationLeaseClaimsCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_instrumentation_lease_claims_total",
		Description: "Total number of instrumentation lease claimed by executors",
		Tags:        opts.Tags,
	})
}

func IncrSpanExportedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "span_exported_total",
		Description: "Total number of run spans exported",
		Tags:        opts.Tags,
	})
}

func IncrSpanExportDataLoss(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "span_export_data_loss_total",
		Description: "Total number of data loss detected",
		Tags:        opts.Tags,
	})
}

func IncrSpanExportMissingRunID(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "span_export_missing_run_id_total",
		Description: "Total number of spans exported without a run_id, keyed by fallback identifier",
		Tags:        opts.Tags,
	})
}

func IncrSpanBatchProcessorEnqueuedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "span_batch_processor_enqueued_total",
		Description: "Total number of spans enqueued for batch processing",
		Tags:        opts.Tags,
	})
}

func IncrSpanBatchProcessorDroppedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "span_batch_processor_dropped_total",
		Description: "Total number of spans dropped for batch processing",
		Tags:        opts.Tags,
	})
}

func IncrSpanBatchProcessorAttemptCounter(ctx context.Context, incr int64, opts CounterOpt) {
	RecordCounterMetric(ctx, incr, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "span_batch_processor_attempt_total",
		Description: "Total number of spans attempted to export",
		Tags:        opts.Tags,
	})
}

func IncrSpanBatchProcessorDeadLetterCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "span_batch_processor_deadletter_total",
		Description: "Total number of spans that got passed into the deadletter stream",
		Tags:        opts.Tags,
	})
}

func IncrSpanBatchProcessorDeadLetterPublishStatusCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "span_batch_processor_deadletter_publish_status_total",
		Description: "Total number of spans that got published to the deadletter stream and their status",
		Tags:        opts.Tags,
	})
}

func IncrLogExportDataLoss(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "log_export_data_loss_total",
		Description: "Total number of data loss detected in logs",
		Tags:        opts.Tags,
	})
}

func IncrLogRecordExportedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "log_records_exported_total",
		Description: "Total number of log records exported",
		Tags:        opts.Tags,
	})
}

func IncrAggregatePausesEvaluatedCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "aggr_pauses_evaluated_total",
		Description: "Total number of pauses evaluated",
		Tags:        opts.Tags,
	})
}

func IncrAggregatePausesFoundCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "aggr_pauses_found_total",
		Description: "Total number of pauses founded via evaluation",
		Tags:        opts.Tags,
	})
}

func IncrAggregatorBookkeeperEvictedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "aggr_evicted_total",
		Description: "Total number of bookkeepers evicted from the aggregator cache",
		Tags:        opts.Tags,
	})
}

func IncrConnectGatewayReceivedRouterGRPCMessageCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.router.received_pubsub_messages",
		Description: "Total number of router PubSub messages received by a connect gateway",
		Tags:        opts.Tags,
	})
}

func IncrConnectGatewayGRPCClientCreateCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.grpc.client_created",
		Description: "The total number of GRPC clients created",
		Tags:        opts.Tags,
	})
}

func IncrConnectGatewayGRPCClientGCCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.grpc.client_garbage_collected",
		Description: "The total number of GRPC client garbage collected",
		Tags:        opts.Tags,
	})
}

func IncrConnectGatewayGRPCForwardCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.grpc.forward_total",
		Description: "Total number of messages forwarded via gRPC to connect gateways",
		Tags:        opts.Tags,
	})
}

func IncrConnectGatewayGRPCReplyCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.grpc.reply_total",
		Description: "Total number of replies coming from connect gateways to executors",
		Tags:        opts.Tags,
	})
}

func IncrConnectGatewayGRPCExecutorReplyFailureCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.grpc.executor_reply_failure_total",
		Description: "Total number of failures sending replies from connect gateways to executors via gRPC",
		Tags:        opts.Tags,
	})
}

func IncrConnectGatewayResponseBufferWriteCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.response_buffer.write_total",
		Description: "Total number of connect gateway response buffer writes",
		Tags:        opts.Tags,
	})
}

func IncrConnectProxyResponseBufferReadCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_proxy.response_buffer.read_total",
		Description: "Total number of connect proxy response buffer hits and read errors",
		Tags:        opts.Tags,
	})
}

func IncrConnectGatewayGRPCClientFailureCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.grpc.client_failure_total",
		Description: "Total number of gRPC client creation failures for connect gateways",
		Tags:        opts.Tags,
	})
}

func IncrConnectGatewayGRPCClientEvictedCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.grpc.client_evicted_total",
		Description: "Total number of gRPC clients to connect gateways removed after a transport failure",
		Tags:        opts.Tags,
	})
}

func IncrConnectRouterGRPCMessageSentCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.router.sent_pubsub_messages",
		Description: "Total number of router PubSub messages sent by the connect router",
		Tags:        opts.Tags,
	})
}

func IncrConnectGatewayReceivedWorkerMessageCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.worker.received_messages",
		Description: "Total number of worker messages received by a connect gateway",
		Tags:        opts.Tags,
	})
}

func IncrConnectGatewayReceiveConnectionAttemptCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_gateway.connection_attempts",
		Description: "Total number of worker connection attempts received by a connect gateway",
		Tags:        opts.Tags,
	})
}

func IncrConnectRouterNoHealthyConnectionCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_router.no_healthy_connections",
		Description: "Total number of attempts to forward a message without finding healthy connections",
		Tags:        opts.Tags,
	})
}

func IncrConnectRouterAllWorkersAtCapacityCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_router.all_workers_at_capacity",
		Description: "Total number of attempts to forward a message without finding any worker capacity",
		Tags:        opts.Tags,
	})
}

func IncrQueueContinuationAddedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_continuation_added_total",
		Description: "The total number of queue continuations added",
		Tags:        opts.Tags,
	})
}

func IncrQueueContinuationCooldownCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_continuation_cooldown_total",
		Description: "The total number of queue continuations added",
		Tags:        opts.Tags,
	})
}

func IncrQueueContinuationMaxCapcityCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_continuation_max_capacity_total",
		Description: "The total number of queue continuations added",
		Tags:        opts.Tags,
	})
}

func IncrQueueContinuationRemovedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_continuation_added_total",
		Description: "The total number of queue continuations added",
		Tags:        opts.Tags,
	})
}

func IncrQueueDebounceOperationCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_debounce_operation",
		Description: "The total number of debounce operations",
		Tags:        opts.Tags,
	})
}

func IncrBacklogProcessedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "backlog_processed_total",
		Description: "The total number of backlogs processed",
		Tags:        opts.Tags,
	})
}

func IncrBacklogNormalizationScannedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "backlog_normalization_scanned_total",
		Description: "The total number of backlogs that were scanned for normalization",
		Tags:        opts.Tags,
	})
}

func IncrBacklogNormalizedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "backlog_normalized_total",
		Description: "The total number of backlogs normalized",
		Tags:        opts.Tags,
	})
}

func IncrBacklogNormalizedItemCounter(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "backlog_normalized_item_total",
		Description: "The total number of items that were normalized",
		Tags:        opts.Tags,
	})
}

// NOTE: this is a metric that's mainly used for observing migrations to key queues
// it's not needed once the migration completes
func IncrBacklogRequeuedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "backlog_requeued_total",
		Description: "The total number of queue items that were requeued into backlogs from fn partition",
		Tags:        opts.Tags,
	})
}

func IncrRequeueExistingToBacklogCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "backlog_requeue_existing_total",
		Description: "The total number of existing queue items that were requeued into backlogs from fn partition after hitting constraints",
		Tags:        opts.Tags,
	})
}

func ActiveShadowScannerCount(ctx context.Context, incr int64, opts CounterOpt) {
	RecordUpDownCounterMetric(ctx, incr, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "active_shadow_scanner_count",
		Description: "The number of active shadow scaners",
		Tags:        opts.Tags,
	})
}

func IncrQueueShadowContinuationOpCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_shadow_continuation_op",
		Description: "The total number of queue continuation ops",
		Tags:        opts.Tags,
	})
}

func IncrQueueBacklogRefilledCounter(ctx context.Context, incr int64, opts CounterOpt) {
	RecordCounterMetric(ctx, incr, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_backlog_refilled_total",
		Description: "The total number of items refilled from backlog",
		Tags:        opts.Tags,
	})
}

func IncrQueueBacklogRefillConstraintCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_backlog_refill_contrainted_total",
		Description: "The total number of times backlog was constrainted when attempt to refill",
		Tags:        opts.Tags,
	})
}

func IncrQueueShadowPartitionLeaseContentionCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_shadow_partition_lease_contention_total",
		Description: "The total number of times shadow partition lease has contention",
		Tags:        opts.Tags,
	})
}

func IncrQueueShadowPartitionGoneCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_shadow_partition_gone_total",
		Description: "The total number of times shadow worker didn't find a partition",
		Tags:        opts.Tags,
	})
}

func IncrQueueShadowPartitionProcessedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_shadow_partition_processed_total",
		Description: "The total number of shadow partition processed",
		Tags:        opts.Tags,
	})
}

func IncrQueuePeekLeaseContentionCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_peek_lease_contention",
		Description: "Total number of leased queue items peeked for a partition",
		Tags:        opts.Tags,
	})
}

func IncrQueueOutdatedBacklogCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_shadow_outdated_backlog_total",
		Description: "The total number of times outdated backlogs were detected",
		Tags:        opts.Tags,
	})
}

func IncrRunFinalizedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "run_finalized_total",
		Description: "The total number of calls to finalize a run.",
		Tags:        opts.Tags,
	})
}

func IncrStateWrittenCounter(ctx context.Context, size int, opts CounterOpt) {
	RecordCounterMetric(ctx, int64(size), CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "state_store_bytes_written",
		Description: "The total number of bytes written to the state store",
		Tags:        opts.Tags,
	})
}

func IncrHTTPAPIRequestsCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "http_api_requests_total",
		Description: "Total number of HTTP API requests",
		Tags:        opts.Tags,
	})
}

func ActiveBacklogNormalizeCount(ctx context.Context, incr int64, opts CounterOpt) {
	RecordUpDownCounterMetric(ctx, incr, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "active_backlog_normalize_count",
		Description: "The number of active backlog normalizations",
		Tags:        opts.Tags,
	})
}

func IncrAPICacheHit(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "http_api_cache_hit",
		Description: "The number of times a HTTP API request is served from cache",
		Tags:        opts.Tags,
	})
}

func IncrAPICacheMiss(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "http_api_cache_miss",
		Description: "The number of times a HTTP API request is not served from cache",
		Tags:        opts.Tags,
	})
}

func IncrTTLUpsertCounter(ctx context.Context, status string, opts CounterOpt) {
	tags := map[string]any{}
	for k, v := range opts.Tags {
		tags[k] = v
	}
	tags["status"] = status

	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "ttlupsert_total",
		Description: "Total number of ttlupsert calls by outcome status",
		Tags:        tags,
	})
}

func IncrTLSSessionCacheLookup(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "tls_session_cache_lookup_total",
		Description: "The number of TLS session cache lookups",
		Tags:        opts.Tags,
	})
}

func IncrQueueThrottleKeyExpressionMismatchCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_throttle_key_expr_mismatch",
		Description: "The total number of times a throttle key expression mismatch was detected",
		Tags:        opts.Tags,
	})
}

func IncrPausesFlushedToBlocks(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "pauses_flushed_to_blocks_total",
		Description: "Total number of pauses flushed to blocks",
		Tags:        opts.Tags,
	})
}

func IncrPausesBlocksCreated(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "pauses_blocks_created_total",
		Description: "Total number of pause blocks created",
		Tags:        opts.Tags,
	})
}

func IncrPausesDeletedAfterBlockFlush(ctx context.Context, value int64, opts CounterOpt) {
	RecordCounterMetric(ctx, value, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "pauses_deleted_after_flush_total",
		Description: "Total number of pauses deleted after flushing them to blocks",
		Tags:        opts.Tags,
	})
}

func IncrPausesBlockFlushExpectedFail(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "pauses_blocks_flush_expected_fail_total",
		Description: "Total number of pauses block flush failures",
		Tags:        opts.Tags,
	})
}

func IncrQueueDatabaseContextTimeoutCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_database_context_timeout_total",
		Description: "Total number of database context timeouts in queue operations",
		Tags:        opts.Tags,
	})
}

func IncrRateLimitUsage(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "rate_limit_usage",
		Description: "Total number of calls to the rate limiter",
		Tags:        opts.Tags,
	})
}

func IncrPausesLegacyDeletionCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "pauses_legacy_deletion_total",
		Description: "Total number of legacy pause deletions without timestamps",
		Tags:        opts.Tags,
	})
}

func IncrMetadataSpansTotal(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "metadata_spans_total",
		Description: "Total number of metadata spans",
		Tags:        opts.Tags,
	})
}

// IncrMetadataNonSetOpsTotal records a metadata write that came in w/ an op
// other than set. Every metadata span is written as a set regardless.
func IncrMetadataNonSetOpsTotal(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "metadata_non_set_ops_total",
		Description: "Total number of metadata writes received w/ an op other than set",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPIScavengerTotalAccountsCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_scavenger_total_accounts_total",
		Description: "Total number of accounts found by Constraint API scavenger",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPIScavengerExpiredAccountsCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_scavenger_expired_accounts_total",
		Description: "Total number of accounts with expired leases found by Constraint API scavenger",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPIScavengerScannedAccountsCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_scavenger_accounts_peeked_total",
		Description: "Total number of accounts peeked by Constraint API scavenger",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPIScavengerTotalExpiredLeasesCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_scavenger_expired_leases_total",
		Description: "Total number of expired leases found by Constraint API scavenger",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPIScavengerReclaimedLeasesCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_scavenger_reclaimed_total",
		Description: "Total number of expired leases reclaimed by Constraint API scavenger",
		Tags:        opts.Tags,
	})
}

func IncrQueueScavengerRequeuedItemsCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_scavenger_requeued_total",
		Description: "Total number of requeud items reclaimed by queue scavenger",
		Tags:        opts.Tags,
	})
}

func IncrQueueThrottleStatus(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "queue_fn_throttle_status",
		Description: "Total number of throttled items",
		Tags:        opts.Tags,
	})
}

func IncrAsyncCancellationCheckCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "async_cancellation_check",
		Description: "Total number of async cancellation checks",
		Tags:        opts.Tags,
	})
}

func IncrScheduleConstraintsCheckCounter(ctx context.Context, reason string, opts CounterOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}
	opts.Tags["reason"] = reason

	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "schedule_constraints_check_total",
		Description: "Total number of schedule constraint check attempts with reason",
		Tags:        opts.Tags,
	})
}

func IncrScheduleConstraintsHitCounter(ctx context.Context, reason string, opts CounterOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}
	opts.Tags["reason"] = reason

	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "schedule_constraints_hit_total",
		Description: "Total number of schedule constraint checks resulted in limiting run scheduling",
		Tags:        opts.Tags,
	})
}

func IncrQueueItemConstraintCheckCounter(ctx context.Context, reason string, opts CounterOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}
	opts.Tags["reason"] = reason

	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "check_constraints_in_lease_reason_total",
		Description: "Total number of constraint checks performed during item lease with reason",
		Tags:        opts.Tags,
	})
}

func IncrPausesExpiredDeletedCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "pauses_expired_deleted_total",
		Description: "Total number of expired pauses deleted during load",
		Tags:        opts.Tags,
	})
}

func IncrBacklogRefillConstraintCheckCounter(ctx context.Context, reason string, opts CounterOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}
	opts.Tags["reason"] = reason

	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "backlog_refill_constraint_check_total",
		Description: "Total number of backlog refill constraint checks with reason",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPILeasesRequestedCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_leases_requested_total",
		Description: "Total number of leases requested via Constraint API",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPILeasesGrantedCounter(ctx context.Context, count int64, opts CounterOpt) {
	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_leases_granted_total",
		Description: "Total number of leases granted via Constraint API",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPILimitingConstraintsCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_limiting_constraints_total",
		Description: "Total number of times constraints limited capacity acquisition",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPIExhaustedConstraintsCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_exhausted_constraints_total",
		Description: "Total number of times constraints exhausted capacity acquisition",
		Tags:        opts.Tags,
	})
}

func IncrShardLeaseContentionCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "shard_lease_contention_total",
		Description: "The total number of times contention occurred for shard leasing",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPIIssuedLeaseCounter(ctx context.Context, count int64, opts CounterOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}

	RecordCounterMetric(ctx, count, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_issued_lease_counter",
		Description: "Total number of leases issued for the given location",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPICacheEvictedCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_cache_evicted_total",
		Description: "Total number of constraint cache items evicted, tagged by whether the item was expired",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPIAcquireCacheCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_acquire_cache_total",
		Description: "Total number of centralized Redis acquire cache hits and misses",
		Tags:        opts.Tags,
	})
}

func IncrExecutorHandleGeneratorCount(ctx context.Context, op string, opts CounterOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}

	opts.Tags["op"] = op

	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "executor_handle_generator_total",
		Description: "Total number of executor handle generator calls",
		Tags:        opts.Tags,
	})
}

func IncrDiscoveryCoalesceDedupCount(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "executor_discovery_coalesce_dedup_total",
		Description: "Total number of duplicate discovery steps deduplicated via parallel coalesce key",
		Tags:        opts.Tags,
	})
}

func IncrCheckpointSDKOpcodeCounter(ctx context.Context, op string, mode string, opts CounterOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}

	opts.Tags["op"] = op
	opts.Tags["mode"] = mode

	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "checkpoint_sdk_opcodes_total",
		Description: "Total number of SDK opcodes processed via checkpointing",
		Tags:        opts.Tags,
	})
}

func IncrConnectProxyLeaseExpiredCount(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_proxy.lease_expired_total",
		Description: "Total number of expired leases",
		Tags:        opts.Tags,
	})
}

func IncrConnectProxyForwardFailedAfterResponseCount(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "connect_proxy.forward_failed_after_response_total",
		Description: "Total number of failed forwards whose response had already arrived, so the request was not re-routed",
		Tags:        opts.Tags,
	})
}

func IncrConstraintAPISemaphoreCounter(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintapi_semaphore_total",
		Description: "Total semaphore manager operations",
		Tags:        opts.Tags,
	})
}

func IncrDefersFinalizedCounter(ctx context.Context, status string, opts CounterOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}
	opts.Tags["status"] = status

	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "defers_finalized_total",
		Description: "Total number of defers seen at run finalize, tagged by outcome status",
		Tags:        opts.Tags,
	})
}

// IncrDefersRejectedCounter records a soft-rejected defer. Reason is one
// of "per_defer_size", "aggregate_size", "per_run_count", "invalid_opts".
func IncrDefersRejectedCounter(ctx context.Context, reason string, opts CounterOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}
	opts.Tags["reason"] = reason

	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "defers_rejected_total",
		Description: "Total number of defers soft-rejected at write time, tagged by reason",
		Tags:        opts.Tags,
	})
}

// IncrMetadataLegacySplitsTotal records a legacy multi key inngest.score or
// inngest.warnings write that got split into one span per score/warning.
func IncrMetadataLegacySplitsTotal(ctx context.Context, opts CounterOpt) {
	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "metadata_legacy_splits_total",
		Description: "Total number of legacy multi key score/warning metadata writes split into per name kinds",
		Tags:        opts.Tags,
	})
}

// IncrInsightsQueryCounter records one duckdbInsightsQuery GQL call, tagged
// by status ("ok", "parse_error", "validation_error", "execution_error") --
// the only per-query observability this resolver has today, so this and the
// two insights histograms (HistogramInsightsQueryDuration/RowCount) are
// meant to answer "is this new query surface being abused/regressing" from
// one place rather than requiring a log dive.
func IncrInsightsQueryCounter(ctx context.Context, status string, opts CounterOpt) {
	if opts.Tags == nil {
		opts.Tags = map[string]any{}
	}
	opts.Tags["status"] = status

	RecordCounterMetric(ctx, 1, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "insights_query_total",
		Description: "Total number of insights queries executed, tagged by outcome status",
		Tags:        opts.Tags,
	})
}
