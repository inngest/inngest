package metrics

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// TestConstraintStoreMetrics records every metric of the constraint store
// once and reads it back with its type and tags.
func TestConstraintStoreMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	prev := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(prev) })
	ctx := context.Background()
	tags := map[string]any{"result": "ok"}

	counters := map[string]func(context.Context, int64, CounterOpt){
		"slow_commits_total":             IncrConstraintStoreSlowCommitsCounter,
		"follower_removals_total":        IncrConstraintStoreFollowerRemovalsCounter,
		"fences_total":                   IncrConstraintStoreFencesCounter,
		"state_transfers_total":          IncrConstraintStoreStateTransfersCounter,
		"state_transfer_bytes_total":     IncrConstraintStoreStateTransferBytesCounter,
		"tail_evictions_total":           IncrConstraintStoreTailEvictionsCounter,
		"tail_too_short_total":           IncrConstraintStoreTailTooShortCounter,
		"server_requests_total":          IncrConstraintStoreServerRequestsCounter,
		"server_commit_waits_total":      IncrConstraintStoreServerCommitWaitsCounter,
		"client_retries_total":           IncrConstraintStoreClientRetriesCounter,
		"client_unavailable_total":       IncrConstraintStoreClientUnavailableCounter,
		"client_table_refreshes_total":   IncrConstraintStoreClientTableRefreshesCounter,
		"transport_dials_total":          IncrConstraintStoreTransportDialsCounter,
		"transport_sent_bytes_total":     IncrConstraintStoreTransportSentBytesCounter,
		"transport_received_bytes_total": IncrConstraintStoreTransportReceivedBytesCounter,
		"raft_leader_changes_total":      IncrConstraintStoreRaftLeaderChangesCounter,
		"raft_applies_total":             IncrConstraintStoreRaftAppliesCounter,
		"raft_forwards_total":            IncrConstraintStoreRaftForwardsCounter,
		"raft_membership_changes_total":  IncrConstraintStoreRaftMembershipChangesCounter,
		"table_proposals_total":          IncrConstraintStoreTableProposalsCounter,
		"table_commands_total":           IncrConstraintStoreTableCommandsCounter,
		"controller_commands_total":      IncrConstraintStoreControllerCommandsCounter,
		"controller_reports_total":       IncrConstraintStoreControllerReportsCounter,
		"discovery_rounds_total":         IncrConstraintStoreDiscoveryRoundsCounter,
		"recoveries_total":               IncrConstraintStoreRecoveriesCounter,
		"retire_requests_total":          IncrConstraintStoreRetireRequestsCounter,
		"fail_stops_total":               IncrConstraintStoreFailStopsCounter,
	}
	gauges := map[string]func(context.Context, int64, GaugeOpt){
		"node_open":                         GaugeConstraintStoreNodeOpen,
		"node_draining":                     GaugeConstraintStoreNodeDraining,
		"node_replaced":                     GaugeConstraintStoreNodeReplaced,
		"node_start_time":                   GaugeConstraintStoreNodeStartTime,
		"node_ready":                        GaugeConstraintStoreNodeReady,
		"node_unready":                      GaugeConstraintStoreNodeUnready,
		"shards":                            GaugeConstraintStoreShards,
		"shards_primary_not_open":           GaugeConstraintStoreShardsPrimaryNotOpen,
		"shards_under_replicated":           GaugeConstraintStoreShardsUnderReplicated,
		"shards_single_copy":                GaugeConstraintStoreShardsSingleCopy,
		"shards_transferring":               GaugeConstraintStoreShardsTransferring,
		"follower_lag_records_max":          GaugeConstraintStoreFollowerLagRecordsMax,
		"follower_lag_max":                  GaugeConstraintStoreFollowerLagMax,
		"commit_pending":                    GaugeConstraintStoreCommitPending,
		"commit_pending_oldest":             GaugeConstraintStoreCommitPendingOldest,
		"tail_bytes":                        GaugeConstraintStoreTailBytes,
		"leases":                            GaugeConstraintStoreLeases,
		"idempotency_records":               GaugeConstraintStoreIdempotencyRecords,
		"server_requests_in_flight":         GaugeConstraintStoreServerRequestsInFlight,
		"server_streams":                    GaugeConstraintStoreServerStreams,
		"transport_connections":             GaugeConstraintStoreTransportConnections,
		"raft_leader":                       GaugeConstraintStoreRaftLeader,
		"raft_leader_known":                 GaugeConstraintStoreRaftLeaderKnown,
		"raft_role":                         GaugeConstraintStoreRaftRole,
		"raft_term":                         GaugeConstraintStoreRaftTerm,
		"raft_commit_lag":                   GaugeConstraintStoreRaftCommitLag,
		"raft_last_contact":                 GaugeConstraintStoreRaftLastContact,
		"raft_voters":                       GaugeConstraintStoreRaftVoters,
		"raft_voters_target":                GaugeConstraintStoreRaftVotersTarget,
		"raft_nonvoters":                    GaugeConstraintStoreRaftNonvoters,
		"table_version":                     GaugeConstraintStoreTableVersion,
		"controller_live_nodes":             GaugeConstraintStoreControllerLiveNodes,
		"controller_dead_seated_nodes":      GaugeConstraintStoreControllerDeadSeatedNodes,
		"controller_spare_nodes":            GaugeConstraintStoreControllerSpareNodes,
		"controller_removed_nodes":          GaugeConstraintStoreControllerRemovedNodes,
		"controller_shards_without_primary": GaugeConstraintStoreControllerShardsWithoutPrimary,
		"controller_report_age_max":         GaugeConstraintStoreControllerReportAgeMax,
		"controller_live_report_age_max":    GaugeConstraintStoreControllerLiveReportAgeMax,
		"protocol_active":                   GaugeConstraintStoreProtocolActive,
		"protocol_max":                      GaugeConstraintStoreProtocolMax,
	}
	histograms := map[string]func(context.Context, HistogramOpt) (*PreparedHistogram, error){
		"follower_lag_records":    PrepareConstraintStoreFollowerLagRecords,
		"follower_lag":            PrepareConstraintStoreFollowerLag,
		"state_transfer_duration": PrepareConstraintStoreStateTransferDuration,
		"sweep_duration":          PrepareConstraintStoreSweepDuration,
		"server_request_duration": PrepareConstraintStoreServerRequestDuration,
		"server_frame_requests":   PrepareConstraintStoreServerFrameRequests,
		"client_request_duration": PrepareConstraintStoreClientRequestDuration,
		"raft_apply_duration":     PrepareConstraintStoreRaftApplyDuration,
	}
	for _, fn := range counters {
		fn(ctx, 2, CounterOpt{
			PkgName: "test",
			Tags:    tags,
		})
	}
	for _, fn := range gauges {
		fn(ctx, 3, GaugeOpt{
			PkgName: "test",
			Tags:    tags,
		})
	}
	for name, fn := range histograms {
		p, err := fn(ctx, HistogramOpt{
			PkgName: "test",
			Tags:    tags,
		})
		require.NoError(t, err, name)
		p.Record(ctx, 4)
	}

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	got := map[string]metricdata.Aggregation{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			got[m.Name] = m.Data
		}
	}
	check := func(name string, attrs func() []metricdata.DataPoint[int64]) {
		t.Helper()
		points := attrs()
		require.Len(t, points, 1, name)
		v, ok := points[0].Attributes.Value("result")
		require.True(t, ok, name)
		require.Equal(t, "ok", v.AsString(), name)
	}
	for name := range counters {
		full := "inngest_constraintstore_" + name
		sum, ok := got[full].(metricdata.Sum[int64])
		require.True(t, ok, "%s is not a counter", full)
		require.True(t, sum.IsMonotonic, full)
		check(full, func() []metricdata.DataPoint[int64] { return sum.DataPoints })
		require.Equal(t, int64(2), sum.DataPoints[0].Value, full)
	}
	for name := range gauges {
		full := "inngest_constraintstore_" + name
		g, ok := got[full].(metricdata.Gauge[int64])
		require.True(t, ok, "%s is not a gauge", full)
		check(full, func() []metricdata.DataPoint[int64] { return g.DataPoints })
		require.Equal(t, int64(3), g.DataPoints[0].Value, full)
	}
	for name := range histograms {
		full := "inngest_constraintstore_" + name
		h, ok := got[full].(metricdata.Histogram[int64])
		require.True(t, ok, "%s is not a histogram", full)
		require.Len(t, h.DataPoints, 1, full)
		require.Equal(t, uint64(1), h.DataPoints[0].Count, full)
	}
	require.Len(t, got, len(counters)+len(gauges)+len(histograms))
}
