package metrics

import (
	"context"
	"testing"
	"time"

	prom "github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func isolateMetricsRegistry(t *testing.T, reader sdkmetric.Reader) {
	t.Helper()
	prevRegistry := registry
	prevProvider := otel.GetMeterProvider()
	registry = newRegistry()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	otel.SetMeterProvider(mp)
	t.Cleanup(func() {
		_ = mp.Shutdown(context.Background())
		otel.SetMeterProvider(prevProvider)
		registry = prevRegistry
	})
}

// TestStatestoreMetrics records every replicated state store metric through
// both direct and prepared helpers, verifies repeated recording produces no
// panics or duplicate-registration errors, and reads back every instrument's
// type, unit, value, and tags.
func TestStatestoreMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	isolateMetricsRegistry(t, reader)

	ctx := context.Background()
	tags := map[string]any{"status": "ok", "shard_kind": "run"}

	type counterCase struct {
		fn   func(context.Context, int64, CounterOpt)
		unit string
	}
	counters := map[string]counterCase{
		"ops_total":                        {fn: IncrStatestoreOpCounter},
		"client_retries_total":             {fn: IncrStatestoreClientRetriesCounter},
		"rpc_sent_bytes_total":             {fn: IncrStatestoreRPCSentBytesCounter, unit: "By"},
		"rpc_received_bytes_total":         {fn: IncrStatestoreRPCReceivedBytesCounter, unit: "By"},
		"rejections_total":                 {fn: IncrStatestoreRejectionsCounter},
		"payload_bytes_total":              {fn: IncrStatestorePayloadBytesCounter, unit: "By"},
		"transport_dials_total":                {fn: IncrStatestoreTransportDialsCounter},
		"transport_cancel_frames_total":        {fn: IncrStatestoreTransportCancelFramesCounter},
		"transport_overloads_total":            {fn: IncrStatestoreTransportOverloadsCounter},
		"transport_accept_errors_total":        {fn: IncrStatestoreTransportAcceptErrorsCounter},
		"transport_stream_errors_total":        {fn: IncrStatestoreTransportStreamErrorsCounter},
		"cold_reads_total":                     {fn: IncrStatestoreColdReadsCounter},
		"cold_flushes_total":                   {fn: IncrStatestoreColdFlushesCounter},
		"cold_flush_bytes_total":               {fn: IncrStatestoreColdFlushBytesCounter, unit: "By"},
		"cold_defrag_recycled_bytes_total":     {fn: IncrStatestoreColdDefragRecycledBytesCounter, unit: "By"},
		"cold_defrag_copied_bytes_total":       {fn: IncrStatestoreColdDefragCopiedBytesCounter, unit: "By"},
		"cold_defrag_aborts_total":             {fn: IncrStatestoreColdDefragAbortsCounter},
		"cold_run_flush_bytes_total":           {fn: IncrStatestoreColdRunFlushBytesCounter, unit: "By"},
		"run_age_at_delete_total":              {fn: IncrStatestoreRunAgeAtDeleteCounter},
		"cold_defrags_total":                   {fn: IncrStatestoreColdDefragsCounter},
		"wal_bytes_written_total":              {fn: IncrStatestoreWALBytesWrittenCounter, unit: "By"},
		"wal_batches_total":                    {fn: IncrStatestoreWALBatchesCounter},
		"wal_errors_total":                     {fn: IncrStatestoreWALErrorsCounter},
		"wal_reclaims_total":                   {fn: IncrStatestoreWALReclaimsCounter},
		"wal_reclaimed_segments_total":         {fn: IncrStatestoreWALReclaimedSegmentsCounter},
		"run_index_early_tomb_evictions_total": {fn: IncrStatestoreRunIndexEarlyTombEvictionsCounter},
		"run_index_soft_rejects_total":         {fn: IncrStatestoreRunIndexSoftRejectsCounter},
		"run_index_replay_overdrafts_total":    {fn: IncrStatestoreRunIndexReplayOverdraftsCounter},
		"run_maintenance_errors_total":         {fn: IncrStatestoreRunMaintenanceErrorsCounter},
		"kv_overlay_pressure_wakes_total":      {fn: IncrStatestoreKVOverlayPressureWakesCounter},
		"kv_commit_waits_total":                {fn: IncrStatestoreKVCommitWaitsCounter},
		"kv_commit_wakeups_total":              {fn: IncrStatestoreKVCommitWakeupsCounter},
		"kv_persist_errors_total":              {fn: IncrStatestoreKVPersistErrorsCounter},
		"kv_sweep_runs_total":                  {fn: IncrStatestoreKVSweepRunsCounter},
		"kv_sweep_keys_deleted_total":          {fn: IncrStatestoreKVSweepKeysDeletedCounter},
		"kv_sweep_errors_total":                {fn: IncrStatestoreKVSweepErrorsCounter},
		"kv_apply_errors_total":                {fn: IncrStatestoreKVApplyErrorsCounter},
		"kv_pebble_bg_errors_total":            {fn: IncrStatestoreKVPebbleBgErrorsCounter},
		"kv_pebble_write_stalls_total":         {fn: IncrStatestoreKVPebbleWriteStallsCounter},
		"kv_pebble_stalled_batches_total":      {fn: IncrStatestoreKVPebbleStalledBatchesCounter},
		"kv_pebble_stall_duration_total":       {fn: IncrStatestoreKVPebbleStallDurationCounter, unit: "us"},
		"kv_flush_errors_total":                {fn: IncrStatestoreKVFlushErrorsCounter},
		"idem_persist_errors_total":            {fn: IncrStatestoreIdemPersistErrorsCounter},
		"idem_pebble_bg_errors_total":          {fn: IncrStatestoreIdemPebbleBgErrorsCounter},
		"idem_pebble_write_stalls_total":       {fn: IncrStatestoreIdemPebbleWriteStallsCounter},
		"fences_total":                         {fn: IncrStatestoreFencesCounter},
		"catchup_transfers_total":              {fn: IncrStatestoreCatchupTransfersCounter},
		"catchup_transfer_bytes_total":         {fn: IncrStatestoreCatchupTransferBytesCounter, unit: "By"},
		"catchup_pacing_reservations_total":    {fn: IncrStatestoreCatchupPacingReservationsCounter},
		"catchup_pacing_saturated_total":       {fn: IncrStatestoreCatchupPacingSaturatedCounter},
		"catchup_pacing_waits_total":           {fn: IncrStatestoreCatchupPacingWaitsCounter},
		"catchup_failures_total":               {fn: IncrStatestoreCatchupFailuresCounter},
		"catchup_retries_total":                {fn: IncrStatestoreCatchupRetriesCounter},
		"tail_subscriber_overflows_total":      {fn: IncrStatestoreTailSubscriberOverflowsCounter},
		"repl_batch_errors_total":              {fn: IncrStatestoreReplBatchErrorsCounter},
		"repl_budget_blocks_total":             {fn: IncrStatestoreReplBudgetBlocksCounter},
		"follower_divergences_total":           {fn: IncrStatestoreFollowerDivergencesCounter},
		"replica_proposals_total":              {fn: IncrStatestoreReplicaProposalsCounter},
		"controller_steps_total":               {fn: IncrStatestoreControllerStepsCounter},
		"controller_actions_total":             {fn: IncrStatestoreControllerActionsCounter},
		"controller_failover_blocked_total":    {fn: IncrStatestoreControllerFailoverBlockedCounter},
		"lease_renewals_total":                 {fn: IncrStatestoreLeaseRenewalsCounter},
		"lease_renewal_errors_total":           {fn: IncrStatestoreLeaseRenewalErrorsCounter},
		"reconcile_total":                      {fn: IncrStatestoreReconcileCounter},
		"shard_mount_errors_total":             {fn: IncrStatestoreShardMountErrorsCounter},
		"node_register_attempts_total":         {fn: IncrStatestoreNodeRegisterAttemptsCounter},
		"remote_coord_watch_errors_total":      {fn: IncrStatestoreRemoteCoordWatchErrorsCounter},
		"slow_follower_events_total":           {fn: IncrStatestoreSlowFollowerEventsCounter},
		"isr_changes_total":                    {fn: IncrStatestoreISRChangesCounter},
		"tombstone_outbox_retries_total":       {fn: IncrStatestoreTombstoneOutboxRetriesCounter},
		"tombstone_outbox_delivered_total":     {fn: IncrStatestoreTombstoneOutboxDeliveredCounter},
		"tombstone_outbox_failures_total":      {fn: IncrStatestoreTombstoneOutboxFailuresCounter},
		"tombstone_reemit_runs_total":          {fn: IncrStatestoreTombstoneReemitRunsCounter},
	}

	type gaugeCase struct {
		fn   func(context.Context, int64, GaugeOpt)
		unit string
	}
	gauges := map[string]gaugeCase{
		"rpc_in_flight":                  {fn: GaugeStatestoreRPCInFlight},
		"rpc_connections":                {fn: GaugeStatestoreRPCConnections},
		"transport_handler_slots_in_use":    {fn: GaugeStatestoreTransportHandlerSlotsInUse},
		"transport_bulk_recv_bytes":         {fn: GaugeStatestoreTransportBulkRecvBytes, unit: "By"},
		"transport_bulk_recv_limit_bytes":   {fn: GaugeStatestoreTransportBulkRecvLimitBytes, unit: "By"},
		"live_records":                      {fn: GaugeStatestoreLiveRecords},
		"run_live_by_age":                   {fn: GaugeStatestoreRunLiveByAge},
		"run_live_bytes_by_age":             {fn: GaugeStatestoreRunLiveBytesByAge, unit: "By"},
		"hot_slab_bytes":                    {fn: GaugeStatestoreHotSlabBytes, unit: "By"},
		"hot_slab_capacity_bytes":           {fn: GaugeStatestoreHotSlabCapacityBytes, unit: "By"},
		"hot_slab_free_slabs":               {fn: GaugeStatestoreHotSlabFreeSlabs},
		"run_index_entries":                 {fn: GaugeStatestoreRunIndexEntries},
		"run_index_capacity":                {fn: GaugeStatestoreRunIndexCapacity},
		"run_index_bytes":                   {fn: GaugeStatestoreRunIndexBytes, unit: "By"},
		"run_index_budget_used_bytes":       {fn: GaugeStatestoreRunIndexBudgetUsedBytes, unit: "By"},
		"run_index_budget_bytes":            {fn: GaugeStatestoreRunIndexBudgetBytes, unit: "By"},
		"run_index_overdraft_bytes":         {fn: GaugeStatestoreRunIndexOverdraftBytes, unit: "By"},
		"run_index_soft_pressure":           {fn: GaugeStatestoreRunIndexSoftPressure},
		"run_index_max_sprig_fill_permille": {fn: GaugeStatestoreRunIndexMaxSprigFillPermille},
		"cold_disk_bytes":                   {fn: GaugeStatestoreColdDiskBytes, unit: "By"},

		"cold_live_bytes":                     {fn: GaugeStatestoreColdLiveBytes, unit: "By"},
		"cold_nonlive_bytes":                  {fn: GaugeStatestoreColdNonliveBytes, unit: "By"},
		"cold_defrag_eligible_blocks":         {fn: GaugeStatestoreColdDefragEligibleBlocks},
		"cold_defrag_zero_live_blocks":        {fn: GaugeStatestoreColdDefragZeroLiveBlocks},
		"cold_defrag_eligible_nonlive_bytes":  {fn: GaugeStatestoreColdDefragEligibleNonliveBytes, unit: "By"},
		"cold_defrag_oldest_eligible_seconds": {fn: GaugeStatestoreColdDefragOldestEligibleSeconds, unit: "s"},

		"cold_blocks":                       {fn: GaugeStatestoreColdBlocks},
		"cold_halted":                       {fn: GaugeStatestoreColdHalted},
		"wal_bytes":                         {fn: GaugeStatestoreWALBytes, unit: "By"},
		"wal_segments":                      {fn: GaugeStatestoreWALSegments},
		"wal_halted":                        {fn: GaugeStatestoreWALHalted},
		"wal_autosync_shards":               {fn: GaugeStatestoreWALAutoSyncShards},
		"disk_free_bytes":                   {fn: GaugeStatestoreDiskFreeBytes, unit: "By"},
		"disk_total_bytes":                  {fn: GaugeStatestoreDiskTotalBytes, unit: "By"},
		"disk_full":                         {fn: GaugeStatestoreDiskFull},
		"kv_overlay_bytes":                  {fn: GaugeStatestoreKVOverlayBytes, unit: "By"},
		"kv_overlay_budget_bytes":           {fn: GaugeStatestoreKVOverlayBudgetBytes, unit: "By"},
		"kv_apply_lag_lsn":                  {fn: GaugeStatestoreKVApplyLagLSN},
		"kv_persist_latency_ms":             {fn: GaugeStatestoreKVPersistLatencyMS, unit: "ms"},
		"kv_persist_latency_us":             {fn: GaugeStatestoreKVPersistLatencyUS, unit: "us"},
		"kv_pebble_write_stalls_active":     {fn: GaugeStatestoreKVPebbleWriteStallsActive},
		"idem_overlay_items":                {fn: GaugeStatestoreIdemOverlayItems},
		"replica_skew":                                       {fn: GaugeStatestoreReplicaSkew},
		"replica_skew_valid":                                 {fn: GaugeStatestoreReplicaSkewValid},
		"replica_imbalanced_seconds":                         {fn: GaugeStatestoreReplicaImbalancedSeconds},
		"replica_rebalance_last_success_timestamp_seconds":   {fn: GaugeStatestoreReplicaRebalanceLastSuccessTimestampSeconds},
		"replica_rebalance_blocked":                          {fn: GaugeStatestoreReplicaRebalanceBlocked},
		"shards":                            {fn: GaugeStatestoreShards},
		"shards_under_replicated":           {fn: GaugeStatestoreShardsUnderReplicated},
		"shards_single_copy":                {fn: GaugeStatestoreShardsSingleCopy},
		"primaries_not_open":                {fn: GaugeStatestorePrimariesNotOpen},
		"shards_apply_stalled":              {fn: GaugeStatestoreShardsApplyStalled},
		"node_degraded":                     {fn: GaugeStatestoreNodeDegraded},
		"table_version":                     {fn: GaugeStatestoreTableVersion},
		"replication_lag_lsn_max":           {fn: GaugeStatestoreReplicationLagLSNMax},
		"replication_lag_bytes_max":         {fn: GaugeStatestoreReplicationLagBytesMax, unit: "By"},
		"repl_byte_budget_used_bytes":       {fn: GaugeStatestoreReplByteBudgetUsedBytes, unit: "By"},
		"repl_byte_budget_limit_bytes":      {fn: GaugeStatestoreReplByteBudgetLimitBytes, unit: "By"},
		"lease_min_remaining_ms":            {fn: GaugeStatestoreLeaseMinRemainingMS, unit: "ms"},
		"tombstone_outbox_depth":            {fn: GaugeStatestoreTombstoneOutboxDepth},
		"catchup_pacing_reservation_horizon": {fn: GaugeStatestoreCatchupPacingReservationHorizon, unit: "us"},
		"catchup_pacing_interval":           {fn: GaugeStatestoreCatchupPacingInterval, unit: "us"},
		"catchup_pacing_min_interval":       {fn: GaugeStatestoreCatchupPacingMinInterval, unit: "us"},
		"catchup_pacing_active_shards":      {fn: GaugeStatestoreCatchupPacingActiveShards},
	}

	type histCase struct {
		record  func(context.Context, HistogramOpt)
		prepare func(context.Context, HistogramOpt) (*PreparedHistogram, error)
		unit    string
	}
	histograms := map[string]histCase{
		"op_duration": {
			record:  func(ctx context.Context, o HistogramOpt) { HistogramStatestoreOpDuration(ctx, 250*time.Microsecond, o) },
			prepare: PrepareStatestoreOpDuration,
			unit:    "us",
		},
		"payload_bytes": {
			record:  func(ctx context.Context, o HistogramOpt) { HistogramStatestorePayloadBytes(ctx, 2048, o) },
			prepare: PrepareStatestorePayloadBytes,
			unit:    "By",
		},
		"cold_read_duration": {
			record: func(ctx context.Context, o HistogramOpt) {
				HistogramStatestoreColdReadDuration(ctx, 500*time.Microsecond, o)
			},
			prepare: PrepareStatestoreColdReadDuration,
			unit:    "us",
		},
		"cold_flush_duration": {
			record: func(ctx context.Context, o HistogramOpt) {
				HistogramStatestoreColdFlushDuration(ctx, 12*time.Millisecond, o)
			},
			prepare: PrepareStatestoreColdFlushDuration,
			unit:    "ms",
		},
		"cold_defrag_duration": {
			record: func(ctx context.Context, o HistogramOpt) {
				HistogramStatestoreColdDefragDuration(ctx, 25*time.Millisecond, o)
			},
			prepare: PrepareStatestoreColdDefragDuration,
			unit:    "ms",
		},
		"wal_fsync_duration": {
			record: func(ctx context.Context, o HistogramOpt) {
				HistogramStatestoreWALFsyncDuration(ctx, 300*time.Microsecond, o)
			},
			prepare: PrepareStatestoreWALFsyncDuration,
			unit:    "us",
		},
		"kv_commit_wait_duration": {
			record: func(ctx context.Context, o HistogramOpt) {
				HistogramStatestoreKVCommitWaitDuration(ctx, 350*time.Microsecond, o)
			},
			prepare: PrepareStatestoreKVCommitWaitDuration,
			unit:    "us",
		},
		"kv_persist_duration": {
			record: func(ctx context.Context, o HistogramOpt) {
				HistogramStatestoreKVPersistDuration(ctx, 350*time.Microsecond, o)
			},
			prepare: PrepareStatestoreKVPersistDuration,
			unit:    "us",
		},
		"replication_lag_lsn": {
			record:  func(ctx context.Context, o HistogramOpt) { HistogramStatestoreReplicationLagLSN(ctx, 42, o) },
			prepare: PrepareStatestoreReplicationLagLSN,
		},
		"replication_lag_bytes": {
			record:  func(ctx context.Context, o HistogramOpt) { HistogramStatestoreReplicationLagBytes(ctx, 4096, o) },
			prepare: PrepareStatestoreReplicationLagBytes,
			unit:    "By",
		},
		"catchup_transfer_duration": {
			record: func(ctx context.Context, o HistogramOpt) {
				HistogramStatestoreCatchupTransferDuration(ctx, 150*time.Millisecond, o)
			},
			prepare: PrepareStatestoreCatchupTransferDuration,
			unit:    "ms",
		},
		"catchup_pacing_wait_duration": {
			record: func(ctx context.Context, o HistogramOpt) {
				HistogramStatestoreCatchupPacingWaitDuration(ctx, 40*time.Millisecond, o)
			},
			prepare: PrepareStatestoreCatchupPacingWaitDuration,
			unit:    "ms",
		},
		"lease_renewal_duration": {
			record: func(ctx context.Context, o HistogramOpt) {
				HistogramStatestoreLeaseRenewalDuration(ctx, 8*time.Millisecond, o)
			},
			prepare: PrepareStatestoreLeaseRenewalDuration,
			unit:    "ms",
		},
		"quorum_commit_duration": {
			record: func(ctx context.Context, o HistogramOpt) {
				HistogramStatestoreQuorumCommitDuration(ctx, 400*time.Microsecond, o)
			},
			prepare: PrepareStatestoreQuorumCommitDuration,
			unit:    "us",
		},
	}

	// Call each counter twice to verify idempotent registration and monotonic accumulation.
	for _, tc := range counters {
		opt := CounterOpt{PkgName: "test", Tags: tags}
		tc.fn(ctx, 2, opt)
		tc.fn(ctx, 3, opt)
	}

	// Call each gauge twice to verify idempotent registration and latest-value overwrite.
	for _, tc := range gauges {
		opt := GaugeOpt{PkgName: "test", Tags: tags}
		tc.fn(ctx, 1, opt)
		tc.fn(ctx, 7, opt)
	}

	// Exercise both direct recording and PreparedHistogram recording on each histogram.
	for name, tc := range histograms {
		opt := HistogramOpt{PkgName: "test", Tags: tags}
		tc.record(ctx, opt)
		p, err := tc.prepare(ctx, opt)
		require.NoError(t, err, name)
		p.Record(ctx, 10)
	}

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))

	got := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			got[m.Name] = m
		}
	}

	checkAttrs := func(name string, points []metricdata.DataPoint[int64]) {
		t.Helper()
		require.Len(t, points, 1, name)
		v, ok := points[0].Attributes.Value("status")
		require.True(t, ok, name)
		require.Equal(t, "ok", v.AsString(), name)
		sk, ok := points[0].Attributes.Value("shard_kind")
		require.True(t, ok, name)
		require.Equal(t, "run", sk.AsString(), name)
	}

	for name, tc := range counters {
		full := "inngest_statestore_" + name
		m, exists := got[full]
		require.True(t, exists, "missing counter %s", full)
		require.Equal(t, tc.unit, m.Unit, full)
		sum, ok := m.Data.(metricdata.Sum[int64])
		require.True(t, ok, "%s is not a counter", full)
		require.True(t, sum.IsMonotonic, full)
		checkAttrs(full, sum.DataPoints)
		require.Equal(t, int64(5), sum.DataPoints[0].Value, full)
	}

	for name, tc := range gauges {
		full := "inngest_statestore_" + name
		m, exists := got[full]
		require.True(t, exists, "missing gauge %s", full)
		require.Equal(t, tc.unit, m.Unit, full)
		g, ok := m.Data.(metricdata.Gauge[int64])
		require.True(t, ok, "%s is not a gauge", full)
		checkAttrs(full, g.DataPoints)
		require.Equal(t, int64(7), g.DataPoints[0].Value, full)
	}

	for name, tc := range histograms {
		full := "inngest_statestore_" + name
		m, exists := got[full]
		require.True(t, exists, "missing histogram %s", full)
		require.Equal(t, tc.unit, m.Unit, full)
		h, ok := m.Data.(metricdata.Histogram[int64])
		require.True(t, ok, "%s is not a histogram", full)
		require.Len(t, h.DataPoints, 1, full)
		require.Equal(t, uint64(2), h.DataPoints[0].Count, full)
		v, ok := h.DataPoints[0].Attributes.Value("status")
		require.True(t, ok, full)
		require.Equal(t, "ok", v.AsString(), full)
	}

	require.Len(t, got, len(counters)+len(gauges)+len(histograms))
	require.Equal(t, "Latency of state store operations in microseconds, tagged by op and shard_kind", got["inngest_statestore_op_duration"].Description)
}

// TestStatestoreMetricsPrometheusGather verifies that every statestore metric
// exports cleanly through the Prometheus exporter with no registration or
// naming collisions.
func TestStatestoreMetricsPrometheusGather(t *testing.T) {
	promReg := prom.NewRegistry()
	exp, err := otelprom.New(otelprom.WithRegisterer(promReg))
	require.NoError(t, err)
	isolateMetricsRegistry(t, exp)

	ctx := context.Background()
	cOpt := CounterOpt{PkgName: "test", Tags: map[string]any{"op": "create", "status": "ok", "shard_kind": "run"}}
	gOpt := GaugeOpt{PkgName: "test", Tags: map[string]any{"shard_kind": "run"}}
	hOpt := HistogramOpt{PkgName: "test", Tags: map[string]any{"op": "create", "status": "ok", "shard_kind": "run"}}

	IncrStatestoreOpCounter(ctx, 1, cOpt)
	HistogramStatestoreOpDuration(ctx, time.Millisecond, hOpt)
	IncrStatestoreClientRetriesCounter(ctx, 1, cOpt)
	GaugeStatestoreRPCInFlight(ctx, 2, gOpt)
	GaugeStatestoreRPCConnections(ctx, 3, gOpt)
	IncrStatestoreRPCSentBytesCounter(ctx, 128, cOpt)
	IncrStatestoreRPCReceivedBytesCounter(ctx, 256, cOpt)
	IncrStatestoreRejectionsCounter(ctx, 1, cOpt)
	IncrStatestorePayloadBytesCounter(ctx, 4096, cOpt)
	HistogramStatestorePayloadBytes(ctx, 2048, hOpt)
	IncrStatestoreTransportDialsCounter(ctx, 1, cOpt)
	GaugeStatestoreTransportHandlerSlotsInUse(ctx, 4, gOpt)
	IncrStatestoreTransportCancelFramesCounter(ctx, 1, cOpt)
	GaugeStatestoreTransportBulkRecvBytes(ctx, 1024, gOpt)
	GaugeStatestoreTransportBulkRecvLimitBytes(ctx, 65536, gOpt)
	IncrStatestoreTransportOverloadsCounter(ctx, 1, cOpt)
	IncrStatestoreTransportAcceptErrorsCounter(ctx, 1, cOpt)
	IncrStatestoreTransportStreamErrorsCounter(ctx, 1, cOpt)

	GaugeStatestoreLiveRecords(ctx, 10, gOpt)
	GaugeStatestoreRunLiveByAge(ctx, 10, gOpt)
	GaugeStatestoreRunLiveBytesByAge(ctx, 4096, gOpt)
	GaugeStatestoreHotSlabBytes(ctx, 4096, gOpt)
	GaugeStatestoreHotSlabCapacityBytes(ctx, 16384, gOpt)
	GaugeStatestoreHotSlabFreeSlabs(ctx, 4, gOpt)
	GaugeStatestoreRunIndexEntries(ctx, 10, gOpt)
	GaugeStatestoreRunIndexCapacity(ctx, 1024, gOpt)
	GaugeStatestoreRunIndexBytes(ctx, 65536, gOpt)
	GaugeStatestoreRunIndexBudgetUsedBytes(ctx, 65536, gOpt)
	GaugeStatestoreRunIndexBudgetBytes(ctx, 131072, gOpt)
	GaugeStatestoreRunIndexOverdraftBytes(ctx, 4096, gOpt)
	GaugeStatestoreRunIndexSoftPressure(ctx, 0, gOpt)
	GaugeStatestoreRunIndexMaxSprigFillPermille(ctx, 250, gOpt)
	IncrStatestoreRunIndexEarlyTombEvictionsCounter(ctx, 1, cOpt)
	IncrStatestoreRunIndexSoftRejectsCounter(ctx, 1, cOpt)
	IncrStatestoreRunIndexReplayOverdraftsCounter(ctx, 1, cOpt)
	IncrStatestoreRunMaintenanceErrorsCounter(ctx, 1, cOpt)
	GaugeStatestoreColdDiskBytes(ctx, 8192, gOpt)
	GaugeStatestoreColdLiveBytes(ctx, 1, gOpt)
	GaugeStatestoreColdNonliveBytes(ctx, 1, gOpt)
	GaugeStatestoreColdDefragEligibleBlocks(ctx, 1, gOpt)
	GaugeStatestoreColdDefragZeroLiveBlocks(ctx, 1, gOpt)
	GaugeStatestoreColdDefragEligibleNonliveBytes(ctx, 1, gOpt)
	GaugeStatestoreColdDefragOldestEligibleSeconds(ctx, 1, gOpt)
	GaugeStatestoreColdBlocks(ctx, 2, gOpt)
	GaugeStatestoreColdHalted(ctx, 0, gOpt)
	IncrStatestoreColdReadsCounter(ctx, 1, cOpt)
	HistogramStatestoreColdReadDuration(ctx, 500*time.Microsecond, hOpt)
	IncrStatestoreColdFlushesCounter(ctx, 1, cOpt)
	IncrStatestoreColdFlushBytesCounter(ctx, 1024, cOpt)
	HistogramStatestoreColdFlushDuration(ctx, 5*time.Millisecond, hOpt)
	IncrStatestoreColdDefragRecycledBytesCounter(ctx, 1, cOpt)
	IncrStatestoreColdDefragCopiedBytesCounter(ctx, 1, cOpt)
	IncrStatestoreColdDefragAbortsCounter(ctx, 1, cOpt)
	IncrStatestoreColdRunFlushBytesCounter(ctx, 1, cOpt)
	IncrStatestoreRunAgeAtDeleteCounter(ctx, 1, cOpt)
	IncrStatestoreColdDefragsCounter(ctx, 1, cOpt)
	HistogramStatestoreColdDefragDuration(ctx, 20*time.Millisecond, hOpt)
	GaugeStatestoreWALBytes(ctx, 16384, gOpt)
	GaugeStatestoreWALSegments(ctx, 2, gOpt)
	IncrStatestoreWALBytesWrittenCounter(ctx, 512, cOpt)
	IncrStatestoreWALBatchesCounter(ctx, 1, cOpt)
	HistogramStatestoreWALFsyncDuration(ctx, 200*time.Microsecond, hOpt)
	GaugeStatestoreWALHalted(ctx, 0, gOpt)
	IncrStatestoreWALErrorsCounter(ctx, 1, cOpt)
	IncrStatestoreWALReclaimsCounter(ctx, 1, cOpt)
	IncrStatestoreWALReclaimedSegmentsCounter(ctx, 1, cOpt)
	GaugeStatestoreWALAutoSyncShards(ctx, 4, gOpt)
	GaugeStatestoreDiskFreeBytes(ctx, 1024*1024, gOpt)
	GaugeStatestoreDiskTotalBytes(ctx, 2048*1024, gOpt)
	GaugeStatestoreDiskFull(ctx, 0, gOpt)

	GaugeStatestoreKVOverlayBytes(ctx, 4096, gOpt)
	GaugeStatestoreKVOverlayBudgetBytes(ctx, 65536, gOpt)
	IncrStatestoreKVOverlayPressureWakesCounter(ctx, 1, cOpt)
	GaugeStatestoreKVApplyLagLSN(ctx, 3, gOpt)
	GaugeStatestoreKVPersistLatencyMS(ctx, 2, gOpt)
	GaugeStatestoreKVPersistLatencyUS(ctx, 2100, gOpt)
	HistogramStatestoreKVPersistDuration(ctx, 2100*time.Microsecond, hOpt)
	IncrStatestoreKVPersistErrorsCounter(ctx, 1, cOpt)
	IncrStatestoreKVSweepRunsCounter(ctx, 1, cOpt)
	IncrStatestoreKVSweepKeysDeletedCounter(ctx, 12, cOpt)
	IncrStatestoreKVSweepErrorsCounter(ctx, 1, cOpt)
	IncrStatestoreKVApplyErrorsCounter(ctx, 1, cOpt)
	IncrStatestoreKVPebbleBgErrorsCounter(ctx, 1, cOpt)
	IncrStatestoreKVPebbleWriteStallsCounter(ctx, 1, cOpt)
	IncrStatestoreKVPebbleStalledBatchesCounter(ctx, 2, cOpt)
	IncrStatestoreKVPebbleStallDurationCounter(ctx, 300, cOpt)
	IncrStatestoreKVCommitWaitsCounter(ctx, 1, cOpt)
	IncrStatestoreKVCommitWakeupsCounter(ctx, 3, cOpt)
	HistogramStatestoreKVCommitWaitDuration(ctx, 350*time.Microsecond, hOpt)
	GaugeStatestoreKVPebbleWriteStallsActive(ctx, 0, gOpt)
	IncrStatestoreKVFlushErrorsCounter(ctx, 1, cOpt)
	GaugeStatestoreIdemOverlayItems(ctx, 5, gOpt)
	IncrStatestoreIdemPersistErrorsCounter(ctx, 1, cOpt)
	IncrStatestoreIdemPebbleBgErrorsCounter(ctx, 1, cOpt)
	IncrStatestoreIdemPebbleWriteStallsCounter(ctx, 1, cOpt)

	GaugeStatestoreShards(ctx, 4, gOpt)
	GaugeStatestoreShardsUnderReplicated(ctx, 0, gOpt)
	GaugeStatestoreShardsSingleCopy(ctx, 0, gOpt)
	GaugeStatestorePrimariesNotOpen(ctx, 0, gOpt)
	GaugeStatestoreShardsApplyStalled(ctx, 0, gOpt)
	GaugeStatestoreNodeDegraded(ctx, 0, gOpt)
	IncrStatestoreFencesCounter(ctx, 1, cOpt)
	GaugeStatestoreTableVersion(ctx, 12, gOpt)
	GaugeStatestoreReplicationLagLSNMax(ctx, 5, gOpt)
	GaugeStatestoreReplicationLagBytesMax(ctx, 1024, gOpt)
	HistogramStatestoreReplicationLagLSN(ctx, 5, hOpt)
	HistogramStatestoreReplicationLagBytes(ctx, 1024, hOpt)
	IncrStatestoreCatchupTransfersCounter(ctx, 1, cOpt)
	IncrStatestoreCatchupTransferBytesCounter(ctx, 65536, cOpt)
	HistogramStatestoreCatchupTransferDuration(ctx, 100*time.Millisecond, hOpt)
	GaugeStatestoreCatchupPacingActiveShards(ctx, 2, gOpt)
	GaugeStatestoreCatchupPacingReservationHorizon(ctx, 250000, gOpt)
	GaugeStatestoreCatchupPacingInterval(ctx, 2000, gOpt)
	GaugeStatestoreCatchupPacingMinInterval(ctx, 1000, gOpt)
	IncrStatestoreCatchupPacingReservationsCounter(ctx, 4, cOpt)
	IncrStatestoreCatchupPacingSaturatedCounter(ctx, 2, cOpt)
	IncrStatestoreCatchupPacingWaitsCounter(ctx, 1, cOpt)
	HistogramStatestoreCatchupPacingWaitDuration(ctx, 25*time.Millisecond, hOpt)
	IncrStatestoreLeaseRenewalsCounter(ctx, 1, cOpt)
	HistogramStatestoreLeaseRenewalDuration(ctx, 3*time.Millisecond, hOpt)
	HistogramStatestoreQuorumCommitDuration(ctx, 350*time.Microsecond, hOpt)
	IncrStatestoreSlowFollowerEventsCounter(ctx, 1, cOpt)
	IncrStatestoreISRChangesCounter(ctx, 1, cOpt)
	GaugeStatestoreTombstoneOutboxDepth(ctx, 3, gOpt)
	IncrStatestoreTombstoneOutboxRetriesCounter(ctx, 1, cOpt)
	IncrStatestoreTombstoneOutboxDeliveredCounter(ctx, 2, cOpt)
	IncrStatestoreTombstoneOutboxFailuresCounter(ctx, 1, cOpt)
	IncrStatestoreTombstoneReemitRunsCounter(ctx, 1, cOpt)
	IncrStatestoreCatchupFailuresCounter(ctx, 1, cOpt)
	IncrStatestoreCatchupRetriesCounter(ctx, 1, cOpt)
	IncrStatestoreTailSubscriberOverflowsCounter(ctx, 1, cOpt)
	IncrStatestoreReplBatchErrorsCounter(ctx, 1, cOpt)
	IncrStatestoreReplBudgetBlocksCounter(ctx, 1, cOpt)
	GaugeStatestoreReplByteBudgetUsedBytes(ctx, 1024, gOpt)
	GaugeStatestoreReplByteBudgetLimitBytes(ctx, 65536, gOpt)
	IncrStatestoreFollowerDivergencesCounter(ctx, 1, cOpt)
	IncrStatestoreReplicaProposalsCounter(ctx, 1, cOpt)
	IncrStatestoreControllerStepsCounter(ctx, 1, cOpt)
	IncrStatestoreControllerActionsCounter(ctx, 1, cOpt)
	IncrStatestoreControllerFailoverBlockedCounter(ctx, 1, cOpt)
	IncrStatestoreReconcileCounter(ctx, 1, cOpt)
	IncrStatestoreShardMountErrorsCounter(ctx, 1, cOpt)
	IncrStatestoreLeaseRenewalErrorsCounter(ctx, 1, cOpt)
	GaugeStatestoreLeaseMinRemainingMS(ctx, 5000, gOpt)
	IncrStatestoreNodeRegisterAttemptsCounter(ctx, 1, cOpt)
	IncrStatestoreRemoteCoordWatchErrorsCounter(ctx, 1, cOpt)

	families, err := promReg.Gather()
	require.NoError(t, err)
	require.NotEmpty(t, families)

	expected := map[string]float64{
		"inngest_statestore_run_live_by_age":                                 10,
		"inngest_statestore_run_live_bytes_by_age_bytes":                     4096,
		"inngest_statestore_cold_live_bytes":                                 1,
		"inngest_statestore_cold_nonlive_bytes":                              1,
		"inngest_statestore_cold_defrag_eligible_blocks":                     1,
		"inngest_statestore_cold_defrag_zero_live_blocks":                    1,
		"inngest_statestore_cold_defrag_eligible_nonlive_bytes":              1,
		"inngest_statestore_cold_defrag_oldest_eligible_seconds":             1,
		"inngest_statestore_cold_defrag_recycled_bytes_total":                1,
		"inngest_statestore_cold_defrag_copied_bytes_total":                  1,
		"inngest_statestore_cold_defrag_aborts_total":                        1,
		"inngest_statestore_cold_run_flush_bytes_total":                      1,
		"inngest_statestore_run_age_at_delete_total":                         1,
		"inngest_statestore_kv_pebble_stall_duration_microseconds_total":     300,
		"inngest_statestore_kv_pebble_stalled_batches_total":                 2,
		"inngest_statestore_kv_commit_waits_total":                           1,
		"inngest_statestore_kv_commit_wakeups_total":                         3,
		"inngest_statestore_catchup_pacing_reservation_horizon_microseconds": 250000,
		"inngest_statestore_catchup_pacing_interval_microseconds":            2000,
		"inngest_statestore_catchup_pacing_min_interval_microseconds":        1000,
		"inngest_statestore_catchup_pacing_reservations_total":               4,
		"inngest_statestore_catchup_pacing_saturated_total":                  2,
	}
	var statestoreCount int
	for _, fam := range families {
		if len(fam.GetName()) >= len("inngest_statestore_") && fam.GetName()[:len("inngest_statestore_")] == "inngest_statestore_" {
			statestoreCount++
		}
		if want, ok := expected[fam.GetName()]; ok {
			require.Len(t, fam.Metric, 1)
			m := fam.Metric[0]
			if m.Gauge != nil {
				require.Equal(t, want, m.Gauge.GetValue(), fam.GetName())
			} else {
				require.Equal(t, want, m.Counter.GetValue(), fam.GetName())
			}
			delete(expected, fam.GetName())
		}
	}
	require.Empty(t, expected)
	require.Equal(t, 146, statestoreCount)
}
