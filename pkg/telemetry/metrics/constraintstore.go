package metrics

import "context"

// the metrics of the replicated constraint store in
// pkg/constraintapi/cluster.  every label value is a small fixed set of
// names.  a node name, an address, a shard number or an account never goes
// into a label, because each new value makes a new series.  the pod that the
// metrics come from tells which node they describe.

var (
	// ConstraintStoreLatencyBoundaries are the buckets of the request
	// latency of the store, in microseconds.  Fine steps across 10 µs–10 ms
	// avoid DDSketch/histogram quantization of P50–P99.9 in Datadog.
	ConstraintStoreLatencyBoundaries = []float64{
		10, 25, 50, 75, 100, 150, 200, 300, 400, 500, 750, // < 1ms
		1000, 1250, 1500, 2000, 2500, 3000, 4000, 5000, 7500, 10_000, // 1ms–10ms
		15_000, 25_000, 50_000, 100_000, 250_000, 1_000_000, 5_000_000,
	}

	// ConstraintStoreFrameBoundaries are the buckets of the number of
	// requests in one frame.
	ConstraintStoreFrameBoundaries = []float64{1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024}

	// constraintStoreLagRecordBoundaries are the buckets of the number of
	// log records a follower is behind its primary.
	constraintStoreLagRecordBoundaries = []float64{0, 1, 10, 100, 1000, 4096, 10_000, 100_000, 1_000_000}

	// constraintStoreLagBoundaries are the buckets of the time a follower is
	// behind its primary, in milliseconds.
	constraintStoreLagBoundaries = []float64{0, 1, 5, 10, 50, 100, 250, 500, 1000, 5000, 10_000}

	// constraintStoreRaftBoundaries are the buckets of a Raft apply and of
	// a sweep, in milliseconds.
	constraintStoreRaftBoundaries = []float64{1, 2, 5, 10, 25, 50, 100, 250, 500, 1000, 5000, 10_000}

	// constraintStoreTransferBoundaries are the buckets of a state
	// transfer, in milliseconds.
	constraintStoreTransferBoundaries = []float64{10, 50, 100, 250, 500, 1000, 2500, 5000, 10_000, 30_000, 60_000, 300_000}
)

func constraintStoreCounter(ctx context.Context, n int64, name, desc string, opts CounterOpt) {
	RecordCounterMetric(ctx, n, CounterOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintstore_" + name,
		Description: desc,
		Tags:        opts.Tags,
		Unit:        opts.Unit,
	})
}

func constraintStoreGauge(ctx context.Context, val int64, name, desc string, opts GaugeOpt) {
	RecordGaugeMetric(ctx, val, GaugeOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintstore_" + name,
		Description: desc,
		Tags:        opts.Tags,
		Unit:        opts.Unit,
	})
}

func constraintStoreHistogram(ctx context.Context, name, desc, unit string, bounds []float64, opts HistogramOpt) (*PreparedHistogram, error) {
	return PrepareHistogram(ctx, HistogramOpt{
		PkgName:     opts.PkgName,
		MetricName:  "constraintstore_" + name,
		Description: desc,
		Tags:        opts.Tags,
		Unit:        unit,
		Boundaries:  bounds,
	})
}

// ========================
//
//	Node
//
// ========================

func GaugeConstraintStoreNodeOpen(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "node_open", "1 while the node of this process is open, 0 after it closed", opts)
}

func GaugeConstraintStoreNodeDraining(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "node_draining", "1 from the start of the drain of the node", opts)
}

func GaugeConstraintStoreNodeReplaced(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "node_replaced", "1 after the table gave the seats of the node to another node", opts)
}

func GaugeConstraintStoreNodeStartTime(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "node_start_time", "Unix time in seconds at which the node started", opts)
}

func GaugeConstraintStoreNodeReady(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "node_ready", "1 while /ready answers 200", opts)
}

func GaugeConstraintStoreNodeUnready(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "node_unready", "1 for the reason that /ready fails, tagged by reason", opts)
}

// ========================
//
//	Shards of one node
//
// ========================

func GaugeConstraintStoreShards(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "shards", "Replicas on this node, tagged by role", opts)
}

func GaugeConstraintStoreShardsPrimaryNotOpen(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "shards_primary_not_open", "Shards whose primary in the table is this node and whose replica does not answer requests", opts)
}

func GaugeConstraintStoreShardsUnderReplicated(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "shards_under_replicated", "Shards this node leads whose in-sync set is smaller than RF", opts)
}

func GaugeConstraintStoreShardsSingleCopy(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "shards_single_copy", "Shards this node leads whose in-sync set has only the primary while RF is above 1", opts)
}

func GaugeConstraintStoreShardsTransferring(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "shards_transferring", "Replicas on this node that receive the whole state of their shard", opts)
}

func GaugeConstraintStoreFollowerLagRecordsMax(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "follower_lag_records_max", "Most log records a follower of a shard this node leads is behind", opts)
}

func GaugeConstraintStoreFollowerLagMax(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "follower_lag_max", "Age in milliseconds of the oldest record a follower of a shard this node leads does not have", GaugeOpt{
		PkgName: opts.PkgName,
		Tags:    opts.Tags,
		Unit:    "ms",
	})
}

func PrepareConstraintStoreFollowerLagRecords(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return constraintStoreHistogram(ctx, "follower_lag_records", "Log records each follower of a shard this node leads is behind, once a second", "", constraintStoreLagRecordBoundaries, opts)
}

func PrepareConstraintStoreFollowerLag(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return constraintStoreHistogram(ctx, "follower_lag", "Age of the oldest record each follower of a shard this node leads does not have, once a second", "ms", constraintStoreLagBoundaries, opts)
}

func PrepareConstraintStoreReplicationDelay(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return constraintStoreHistogram(ctx, "replication_delay", "Time from the append of a group of records to the log of a shard until every follower the primary waits on has them", "us", ConstraintStoreLatencyBoundaries, opts)
}

func GaugeConstraintStoreCommitPending(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "commit_pending", "Drain cycles of the shards this node leads that wait for a follower", opts)
}

func GaugeConstraintStoreCommitPendingOldest(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "commit_pending_oldest", "Age in milliseconds of the oldest drain cycle that waits for a follower", GaugeOpt{
		PkgName: opts.PkgName,
		Tags:    opts.Tags,
		Unit:    "ms",
	})
}

func IncrConstraintStoreSlowCommitsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "slow_commits_total", "Warnings that records wait too long for the acknowledgement of a follower", opts)
}

func IncrConstraintStoreFollowerRemovalsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "follower_removals_total", "Followers a primary on this node took out of an in-sync set, tagged by reason", opts)
}

func IncrConstraintStoreFencesCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "fences_total", "Fences a new primary on this node sent, tagged by result", opts)
}

func IncrConstraintStoreStateTransfersCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "state_transfers_total", "State transfers a primary on this node sent, tagged by stage", opts)
}

func IncrConstraintStoreStateTransferBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "state_transfer_bytes_total", "Encoded bytes of every state a primary on this node exported", opts)
}

func PrepareConstraintStoreStateTransferDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return constraintStoreHistogram(ctx, "state_transfer_duration", "Time from the export of a state to the acknowledgement of the follower", "ms", constraintStoreTransferBoundaries, opts)
}

func GaugeConstraintStoreTailBytes(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "tail_bytes", "Bytes the tails of every replica on this node count against their limit", GaugeOpt{
		PkgName: opts.PkgName,
		Tags:    opts.Tags,
		Unit:    "By",
	})
}

func IncrConstraintStoreTailEvictionsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "tail_evictions_total", "Chunks that left a tail, tagged by the limit that removed them", opts)
}

func IncrConstraintStoreTailTooShortCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "tail_too_short_total", "Times a tail did not have the records a follower or a new primary needed, tagged by reason", opts)
}

func GaugeConstraintStoreLeases(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "leases", "Live leases in the shards this node leads", opts)
}

func GaugeConstraintStoreIdempotencyRecords(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "idempotency_records", "Idempotency records in the shards this node leads, expired ones that are not freed yet included", opts)
}

func PrepareConstraintStoreSweepDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return constraintStoreHistogram(ctx, "sweep_duration", "Time of one sweep of a constraint manager, tagged by stage", "ms", constraintStoreRaftBoundaries, opts)
}

// ========================
//
//	Requests
//
// ========================

func IncrConstraintStoreServerRequestsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "server_requests_total", "Requests this node answered, tagged by operation, commit level and result", opts)
}

func IncrConstraintStoreServerCommitWaitsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "server_commit_waits_total", "Answers that waited for followers, tagged by result", opts)
}

func PrepareConstraintStoreServerRequestDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return constraintStoreHistogram(ctx, "server_request_duration", "Time from the arrival of a frame to its answer, one observation for each group of requests of one operation and commit level that the node answers together", "us", ConstraintStoreLatencyBoundaries, opts)
}

func PrepareConstraintStoreServerFrameRequests(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return constraintStoreHistogram(ctx, "server_frame_requests", "Requests in one frame that this node received", "", ConstraintStoreFrameBoundaries, opts)
}

func GaugeConstraintStoreServerRequestsInFlight(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "server_requests_in_flight", "Requests this node received and did not answer yet", opts)
}

func GaugeConstraintStoreServerStreams(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "server_streams", "Open client streams on this node", opts)
}

func IncrConstraintStoreClientRetriesCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "client_retries_total", "Requests a client sent again, tagged by reason", opts)
}

func IncrConstraintStoreClientUnavailableCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "client_unavailable_total", "Requests a client gave up on with no answer from a primary, tagged by operation", opts)
}

func IncrConstraintStoreClientTableRefreshesCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "client_table_refreshes_total", "Times a client asked the nodes for a newer table, tagged by result", opts)
}

func PrepareConstraintStoreClientRequestDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return constraintStoreHistogram(ctx, "client_request_duration", "Time of one client call with its retries, for one call in 64, tagged by operation", "us", ConstraintStoreLatencyBoundaries, opts)
}

// ========================
//
//	Transport
//
// ========================

func GaugeConstraintStoreTransportConnections(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "transport_connections", "Open TCP connections of the cluster transport in this process", opts)
}

func IncrConstraintStoreTransportDialsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "transport_dials_total", "TCP dials of the cluster transport, tagged by result", opts)
}

func IncrConstraintStoreTransportSentBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "transport_sent_bytes_total", "Bytes the cluster transport wrote", CounterOpt{
		PkgName: opts.PkgName,
		Tags:    opts.Tags,
		Unit:    "By",
	})
}

func IncrConstraintStoreTransportReceivedBytesCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "transport_received_bytes_total", "Bytes the cluster transport read", CounterOpt{
		PkgName: opts.PkgName,
		Tags:    opts.Tags,
		Unit:    "By",
	})
}

// ========================
//
//	Raft
//
// ========================

func GaugeConstraintStoreRaftLeader(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "raft_leader", "1 while this node is the Raft leader", opts)
}

func GaugeConstraintStoreRaftLeaderKnown(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "raft_leader_known", "1 while this node knows a Raft leader", opts)
}

func GaugeConstraintStoreRaftRole(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "raft_role", "1 for the Raft state of this node, tagged by role", opts)
}

func GaugeConstraintStoreRaftTerm(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "raft_term", "Raft term this node knows", opts)
}

func GaugeConstraintStoreRaftCommitLag(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "raft_commit_lag", "Raft entries this node knows as committed and has not applied", opts)
}

func GaugeConstraintStoreRaftLastContact(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "raft_last_contact", "Milliseconds since this node last heard from the Raft leader, 0 on the leader", GaugeOpt{
		PkgName: opts.PkgName,
		Tags:    opts.Tags,
		Unit:    "ms",
	})
}

func GaugeConstraintStoreRaftVoters(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "raft_voters", "Voters in the Raft membership this node has", opts)
}

func GaugeConstraintStoreRaftVotersTarget(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "raft_voters_target", "Voters the Raft leader keeps in the membership", opts)
}

func GaugeConstraintStoreRaftNonvoters(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "raft_nonvoters", "Servers with no vote in the Raft membership this node has", opts)
}

func IncrConstraintStoreRaftLeaderChangesCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "raft_leader_changes_total", "Times this node became or stopped being the Raft leader, tagged by kind", opts)
}

func IncrConstraintStoreRaftAppliesCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "raft_applies_total", "Commands this node appended to the Raft log as the leader, tagged by status", opts)
}

func PrepareConstraintStoreRaftApplyDuration(ctx context.Context, opts HistogramOpt) (*PreparedHistogram, error) {
	return constraintStoreHistogram(ctx, "raft_apply_duration", "Time from the append of a command to the Raft log to its result", "ms", constraintStoreRaftBoundaries, opts)
}

func IncrConstraintStoreRaftForwardsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "raft_forwards_total", "Requests this node sent to the Raft leader, tagged by kind and status", opts)
}

func IncrConstraintStoreRaftMembershipChangesCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "raft_membership_changes_total", "Changes this node made to the Raft membership as the leader, tagged by kind and result", opts)
}

// ========================
//
//	Table and controller
//
// ========================

func GaugeConstraintStoreTableVersion(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "table_version", "Version of the newest table this node applied", opts)
}

func IncrConstraintStoreTableProposalsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "table_proposals_total", "Table commands this node proposed, tagged by kind and status", opts)
}

func IncrConstraintStoreTableCommandsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "table_commands_total", "Table commands this node applied from the Raft log, tagged by kind and result", opts)
}

func IncrConstraintStoreControllerCommandsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "controller_commands_total", "Table commands the controller of the Raft leader proposed, tagged by kind and status", opts)
}

func IncrConstraintStoreControllerReportsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "controller_reports_total", "Node reports the Raft leader accepted", opts)
}

func GaugeConstraintStoreControllerLiveNodes(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "controller_live_nodes", "Registered nodes with a recent report, on the Raft leader", opts)
}

func GaugeConstraintStoreControllerDeadSeatedNodes(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "controller_dead_seated_nodes", "Nodes with a seat and no recent report, on the Raft leader", opts)
}

func GaugeConstraintStoreControllerSpareNodes(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "controller_spare_nodes", "Live registered nodes with no seat, on the Raft leader", opts)
}

func GaugeConstraintStoreControllerRemovedNodes(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "controller_removed_nodes", "Nodes the table replaced since the cluster formed, on the Raft leader", opts)
}

func GaugeConstraintStoreControllerShardsWithoutPrimary(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "controller_shards_without_primary", "Shards with no primary or with a primary that is not live, on the Raft leader", opts)
}

func GaugeConstraintStoreControllerReportAgeMax(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "controller_report_age_max", "Age in milliseconds of the oldest last report of a registered node, on the Raft leader", GaugeOpt{
		PkgName: opts.PkgName,
		Tags:    opts.Tags,
		Unit:    "ms",
	})
}

func GaugeConstraintStoreControllerLiveReportAgeMax(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "controller_live_report_age_max", "Age in milliseconds of the oldest last report of a live node, on the Raft leader", GaugeOpt{
		PkgName: opts.PkgName,
		Tags:    opts.Tags,
		Unit:    "ms",
	})
}

// ========================
//
//	Discovery and recovery
//
// ========================

func IncrConstraintStoreDiscoveryRoundsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "discovery_rounds_total", "Rounds in which a node with no cluster looked for one, tagged by result", opts)
}

func IncrConstraintStoreRecoveriesCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "recoveries_total", "Recover calls on this node, tagged by the stage they reached and the result", opts)
}

func IncrConstraintStoreRetireRequestsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "retire_requests_total", "Retire requests this node received from a node that recovers, tagged by result", opts)
}

// ========================
//
//	Protocol versions
//
// ========================

func GaugeConstraintStoreProtocolActive(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "protocol_active", "Active protocol version in the newest table this node applied", opts)
}

func GaugeConstraintStoreProtocolMax(ctx context.Context, val int64, opts GaugeOpt) {
	constraintStoreGauge(ctx, val, "protocol_max", "Newest protocol version this node speaks", opts)
}

func IncrConstraintStoreFailStopsCounter(ctx context.Context, n int64, opts CounterOpt) {
	constraintStoreCounter(ctx, n, "fail_stops_total", "Times this node stopped because it could not read a table command, a table or the active protocol version, tagged by reason", opts)
}
