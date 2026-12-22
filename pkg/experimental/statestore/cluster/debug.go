package cluster

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// NodeStatus includes the node totals and each WAL stripe in manifest order.
// use the shard report for durability because LSNs are local to each shard.
type NodeStatus struct {
	NodeID                     string                        `json:"node_id"`
	Addr                       string                        `json:"addr"`
	AZ                         string                        `json:"az,omitempty"`
	BootID                     string                        `json:"boot_id,omitempty"`
	FormatVersion              uint32                        `json:"format_version,omitempty"`
	MinFormatVersion           uint32                        `json:"min_format_version,omitempty"`
	Voter                      bool                          `json:"voter"`
	Closed                     bool                          `json:"closed"`
	TableVersion               uint64                        `json:"table_version"`
	ReconciledVersion          uint64                        `json:"reconciled_version,omitempty"`
	ReconcileConsecutiveErrs   int64                         `json:"reconcile_consecutive_errs,omitempty"`
	LastReconcileErr           string                        `json:"last_reconcile_err,omitempty"`
	LastReconcileErrAt         int64                         `json:"last_reconcile_err_at,omitempty"`
	ReportConsecutiveErrs      int64                         `json:"report_consecutive_errs,omitempty"`
	LastReportErr              string                        `json:"last_report_err,omitempty"`
	LastReportErrAt            int64                         `json:"last_report_err_at,omitempty"`
	LastReportOKAt             int64                         `json:"last_report_ok_at,omitempty"`
	MinLeaseRemainingMS        int64                         `json:"min_lease_remaining_ms,omitempty"`
	TotalShards                int                           `json:"total_shards"`
	MountedShards              int                           `json:"mounted_shards"`
	OpenPrimaries              int                           `json:"open_primaries"`
	PrimariesByKind            map[string]int                `json:"primaries_by_kind"`
	FollowersByKind            map[string]int                `json:"followers_by_kind"`
	WAL                        wal.Stats                     `json:"wal"`
	WALStripes                 []wal.Stats                   `json:"wal_stripes,omitempty"`
	WALReclaimErrors           uint64                        `json:"wal_reclaim_errors,omitempty"`
	LastWALReclaimErr          string                        `json:"last_wal_reclaim_err,omitempty"`
	LastWALReclaimErrAt        int64                         `json:"last_wal_reclaim_err_at,omitempty"`
	WALAutoSyncShards          int                           `json:"wal_autosync_shards,omitempty"`
	DiskFreeBytes              uint64                        `json:"disk_free_bytes,omitempty"`
	DiskTotalBytes             uint64                        `json:"disk_total_bytes,omitempty"`
	DiskFull                   bool                          `json:"disk_full,omitempty"`
	WALDiskFreeBytes           uint64                        `json:"wal_disk_free_bytes,omitempty"`
	WALDiskTotalBytes          uint64                        `json:"wal_disk_total_bytes,omitempty"`
	WALDiskFull                bool                          `json:"wal_disk_full,omitempty"`
	DataDiskFreeBytes          uint64                        `json:"data_disk_free_bytes,omitempty"`
	DataDiskTotalBytes         uint64                        `json:"data_disk_total_bytes,omitempty"`
	DataDiskFull               bool                          `json:"data_disk_full,omitempty"`
	PebbleCompactionDebtBytes  uint64                        `json:"pebble_compaction_debt_bytes,omitempty"`
	PebbleL0Files              int64                         `json:"pebble_l0_files,omitempty"`
	CatchupStreamTXBytes       uint64                        `json:"catchup_stream_tx_bytes,omitempty"`
	CatchupStreamRXBytes       uint64                        `json:"catchup_stream_rx_bytes,omitempty"`
	ArenaOverLimitBytes        int64                         `json:"arena_over_limit_bytes,omitempty"`
	KV                         KVNodeMetrics                 `json:"kv"`
	RunIndexBudgetBytes        int64                         `json:"run_index_budget_bytes,omitempty"`
	RunIndexBudgetUsedBytes    int64                         `json:"run_index_budget_used_bytes,omitempty"`
	RunIndexSoftPressure       bool                          `json:"run_index_soft_pressure,omitempty"`
	RunIndexSoftRejects        uint64                        `json:"run_index_soft_rejects,omitempty"`
	RunIndexReplayOverdrafts   uint64                        `json:"run_index_replay_overdrafts,omitempty"`
	RunIndexOverdraftBytes     int64                         `json:"run_index_overdraft_bytes,omitempty"`
	RunIndexPeakOverdraftBytes int64                         `json:"run_index_peak_overdraft_bytes,omitempty"`
	ReplByteBudgetUsedBytes    int64                         `json:"repl_byte_budget_used_bytes,omitempty"`
	ReplByteBudgetLimitBytes   int64                         `json:"repl_byte_budget_limit_bytes,omitempty"`
	TombstoneQueueDepth        int64                         `json:"tombstone_queue_depth,omitempty"`
	TombstoneDroppedTotal      uint64                        `json:"tombstone_dropped_total,omitempty"`
	TombstoneExhaustedTotal    uint64                        `json:"tombstone_exhausted_total,omitempty"`
	LastTombstoneErr           string                        `json:"last_tombstone_err,omitempty"`
	Transport                  *tcp.TransportMetricsSnapshot `json:"transport,omitempty"`
	Controller                 *ControllerDebug              `json:"controller,omitempty"`

	PebbleCompactionLimit         int `json:"pebble_compaction_limit"`
	PebbleCompactionSlotsInUse    int `json:"pebble_compaction_slots_in_use"`
	PebbleCompactionWaitingDBs    int `json:"pebble_compaction_waiting_dbs"`
	PebbleCompactionRegisteredDBs int `json:"pebble_compaction_registered_dbs"`
}

// PeerReplDebug reports live replication progress and latency for one peer
// follower tracked by a primary shard's Replicator.
type PeerReplDebug struct {
	NodeID              string `json:"node_id"`
	InSync              bool   `json:"in_sync"`
	Expanding           bool   `json:"expanding"`
	AckedLSN            uint64 `json:"acked_lsn"`
	AppliedLSN          uint64 `json:"applied_lsn"`
	LagLSN              uint64 `json:"lag_lsn"`
	AckP99US            uint64 `json:"ack_p99_us,omitempty"`
	CommitWaitP99US     uint64 `json:"commit_wait_p99_us,omitempty"`
	CommitWaitSamples   int    `json:"commit_wait_samples,omitempty"`
	CommitWaitLSN       uint64 `json:"commit_wait_lsn,omitempty"`
	CommitWaitPendingUS uint64 `json:"commit_wait_pending_us,omitempty"`
	ConsecutiveErrs     int    `json:"consecutive_errs,omitempty"`
	LastErr             string `json:"last_err,omitempty"`
	LastErrAt           int64  `json:"last_err_at,omitempty"`
	OverlayBackpressure bool   `json:"overlay_backpressure,omitempty"`
	TruncateAttempts    int    `json:"truncate_attempts,omitempty"`
}

// ShardDebug is a read-only operational snapshot of one mounted shard replica.
type ShardDebug struct {
	ShardID                     uint32                 `json:"shard_id"`
	Kind                        string                 `json:"kind"`
	Mode                        string                 `json:"mode"`
	Role                        string                 `json:"role"`
	Open                        bool                   `json:"open"`
	Fenced                      bool                   `json:"fenced"`
	Term                        uint64                 `json:"term"`
	Epoch                       uint64                 `json:"epoch"`
	Primary                     string                 `json:"primary,omitempty"`
	Replicas                    []string               `json:"replicas,omitempty"`
	InSync                      []string               `json:"in_sync,omitempty"`
	Expanding                   []string               `json:"expanding,omitempty"`
	DurableLSN                  uint64                 `json:"durable_lsn"`
	CommittedLSN                uint64                 `json:"committed_lsn"`
	AppliedLSN                  uint64                 `json:"applied_lsn"`
	CheckpointLSN               uint64                 `json:"checkpoint_lsn"`
	MinActivePinLSN             uint64                 `json:"min_active_pin_lsn,omitempty"`
	WALStripe                   int                    `json:"wal_stripe"`
	WALHalted                   bool                   `json:"wal_halted,omitempty"`
	WALCoordSafeLSN             uint64                 `json:"wal_coord_safe_lsn"`
	WALRegistered               bool                   `json:"wal_registered"`
	ApplyLagLSN                 uint64                 `json:"apply_lag_lsn"`
	NeedsCatchup                bool                   `json:"needs_catchup,omitempty"`
	KeptData                    *shard.KeptData        `json:"kept_data,omitempty"`
	ApplyDiverged               bool                   `json:"apply_diverged,omitempty"`
	CatchupAttempts             uint64                 `json:"catchup_attempts,omitempty"`
	CatchupConsecutiveErrs      int64                  `json:"catchup_consecutive_errs,omitempty"`
	LastCatchupErr              string                 `json:"last_catchup_err,omitempty"`
	LastCatchupErrAt            int64                  `json:"last_catchup_err_at,omitempty"`
	ActiveCatchupSessions       int                    `json:"active_catchup_sessions,omitempty"`
	FullSnapshotBlock           *FullSnapshotBlockInfo `json:"full_snapshot_block,omitempty"`
	CatchupPacing               *CatchupPacingStats    `json:"catchup_pacing,omitempty"`
	LastProposalErr             string                 `json:"last_proposal_err,omitempty"`
	LeaseRemainingMS            int64                  `json:"lease_remaining_ms,omitempty"`
	UnhealthyErr                string                 `json:"unhealthy_err,omitempty"`
	ApplyStalled                bool                   `json:"apply_stalled,omitempty"`
	TailBytes                   int                    `json:"tail_bytes,omitempty"`
	TailRecords                 int                    `json:"tail_records,omitempty"`
	TailOverflowedSubscribers   uint64                 `json:"tail_overflowed_subscribers,omitempty"`
	RunIndexLive                int64                  `json:"run_index_live,omitempty"`
	RunIndexTombstones          int64                  `json:"run_index_tombstones,omitempty"`
	RunIndexHot                 int64                  `json:"run_index_hot,omitempty"`
	RunIndexCapacity            int64                  `json:"run_index_capacity,omitempty"`
	RunIndexBytes               int64                  `json:"run_index_bytes,omitempty"`
	RunIndexMaxSprigFillRatio   float64                `json:"run_index_max_sprig_fill_ratio,omitempty"`
	RunIndexEarlyTombEvictions  uint64                 `json:"run_index_early_tomb_evictions,omitempty"`
	HotSlabBytes                int64                  `json:"hot_slab_bytes,omitempty"`
	HotSlabCapacity             int64                  `json:"hot_slab_capacity,omitempty"`
	ColdBlocks                  int64                  `json:"cold_blocks,omitempty"`
	MaintErrors                 uint64                 `json:"maint_errors,omitempty"`
	MaintErrorsByStage          map[string]uint64      `json:"maint_errors_by_stage,omitempty"`
	LastMaintErr                string                 `json:"last_maint_err,omitempty"`
	LastMaintStage              string                 `json:"last_maint_stage,omitempty"`
	LastMaintErrAt              int64                  `json:"last_maint_err_at,omitempty"`
	ColdHalted                  bool                   `json:"cold_halted,omitempty"`
	ColdHaltErr                 string                 `json:"cold_halt_err,omitempty"`
	ColdReadErrors              uint64                 `json:"cold_read_errors,omitempty"`
	ColdWriteErrors             uint64                 `json:"cold_write_errors,omitempty"`
	ColdDefragErrors            uint64                 `json:"cold_defrag_errors,omitempty"`
	KVOverlayBytes              int64                  `json:"kv_overlay_bytes,omitempty"`
	KVOverlayBudget             int64                  `json:"kv_overlay_budget,omitempty"`
	KVApplyErrors               uint64                 `json:"kv_apply_errors,omitempty"`
	KVFlushErrors               uint64                 `json:"kv_flush_errors,omitempty"`
	KVLastApplyErr              string                 `json:"kv_last_apply_err,omitempty"`
	KVLastFlushErr              string                 `json:"kv_last_flush_err,omitempty"`
	KVPebbleCompactionErrors    uint64                 `json:"kv_pebble_compaction_errors,omitempty"`
	KVPebbleFlushErrors         uint64                 `json:"kv_pebble_flush_errors,omitempty"`
	KVPebbleOtherBgErrors       uint64                 `json:"kv_pebble_other_bg_errors,omitempty"`
	KVPebbleWriteStalls         uint64                 `json:"kv_pebble_write_stalls,omitempty"`
	KVPebbleWriteStallsActive   int32                  `json:"kv_pebble_write_stalls_active,omitempty"`
	KVPebbleMemStalledBatches   uint64                 `json:"kv_pebble_memtable_stalled_batches,omitempty"`
	KVPebbleMemStallUS          uint64                 `json:"kv_pebble_memtable_stall_us,omitempty"`
	KVPebbleL0StalledBatches    uint64                 `json:"kv_pebble_l0_stalled_batches,omitempty"`
	KVPebbleL0StallUS           uint64                 `json:"kv_pebble_l0_stall_us,omitempty"`
	KVPebbleLastBgErr           string                 `json:"kv_pebble_last_bg_err,omitempty"`
	IdemOverlayItems            int64                  `json:"idem_overlay_items,omitempty"`
	IdemPersistErrors           uint64                 `json:"idem_persist_errors,omitempty"`
	IdemLastPersistErr          string                 `json:"idem_last_persist_err,omitempty"`
	IdemPebbleCompactionErrors  uint64                 `json:"idem_pebble_compaction_errors,omitempty"`
	IdemPebbleFlushErrors       uint64                 `json:"idem_pebble_flush_errors,omitempty"`
	IdemPebbleOtherBgErrors     uint64                 `json:"idem_pebble_other_bg_errors,omitempty"`
	IdemPebbleWriteStalls       uint64                 `json:"idem_pebble_write_stalls,omitempty"`
	IdemPebbleWriteStallsActive int32                  `json:"idem_pebble_write_stalls_active,omitempty"`
	IdemPebbleLastBgErr         string                 `json:"idem_pebble_last_bg_err,omitempty"`
	Peers                       []PeerReplDebug        `json:"peers,omitempty"`
	TopKSummary                 *topk.TopKSnapshot     `json:"topk_summary,omitempty"`

	ColdLiveBytes                   int64  `json:"cold_live_bytes,omitempty"`
	ColdNonliveBytes                int64  `json:"cold_nonlive_bytes,omitempty"`
	ColdDefragEligibleBlocks        int64  `json:"cold_defrag_eligible_blocks,omitempty"`
	ColdDefragZeroLiveBlocks        int64  `json:"cold_defrag_zero_live_blocks,omitempty"`
	ColdDefragEligibleNonliveBytes  int64  `json:"cold_defrag_eligible_nonlive_bytes,omitempty"`
	ColdDefragOldestEligibleSeconds int64  `json:"cold_defrag_oldest_eligible_seconds,omitempty"`
	ColdDefragCopiedBytes           uint64 `json:"cold_defrag_copied_bytes,omitempty"`
	ColdDefragAborts                uint64 `json:"cold_defrag_aborts,omitempty"`
	ColdDefraggedBlocks             int64  `json:"cold_defragged_blocks,omitempty"`

	QueueOverlayBytes  int64                        `json:"queue_overlay_bytes,omitempty"`
	QueueOverlayBudget int64                        `json:"queue_overlay_budget,omitempty"`
	QueueColdReads     *coldqueue.InspectionStats   `json:"queue_cold_reads,omitempty"`
	QueueDefrag        *queueengine.ColdDefragStats `json:"queue_defrag,omitempty"`
	QueueColdGate      *QueueColdGateDebug          `json:"queue_cold_gate,omitempty"`
	QueueV2            *QueueV2Debug                `json:"queue_v2,omitempty"`
}

// QueueV2Debug reports live Queue v2 storage, GC, read, and apply health stats
// for one mounted QueueGroup replica.
type QueueV2Debug struct {
	ArenaLiveBytes           int64  `json:"arena_live_bytes"`
	ColdLogDiskBytes         uint64 `json:"coldlog_disk_bytes"`
	ColdLogLiveBytes         uint64 `json:"coldlog_live_bytes"`
	ColdLogGarbageBytes      uint64 `json:"coldlog_garbage_bytes"`
	ColdLogActiveSegments    int64  `json:"coldlog_active_segments"`
	ColdLogSealedSegments    int64  `json:"coldlog_sealed_segments"`
	ColdLogRecycledTotal     uint64 `json:"coldlog_recycled_total"`
	ColdLogRelocatedTotal    uint64 `json:"coldlog_relocated_total"`
	ColdLogHalted            bool   `json:"coldlog_halted,omitempty"`
	ColdLogHaltErr           string `json:"coldlog_halt_err,omitempty"`
	ColdReadsTotal           uint64 `json:"cold_reads_total"`
	ColdReadBytesTotal       uint64 `json:"cold_read_bytes_total"`
	SSTIngestsTotal          uint64 `json:"sst_ingests_total"`
	SSTWriteStallsTotal      uint64 `json:"sst_write_stalls_total"`
	FollowerColdPayloadReads uint64 `json:"follower_cold_payload_reads"`
	FollowerExactIndexProbes uint64 `json:"follower_exact_index_probes"`
	ApplyErrorsTotal         uint64 `json:"apply_errors_total"`

	ColdClaimReadsTotal          uint64 `json:"cold_claim_reads_total"`
	ColdClaimReadBytesTotal      uint64 `json:"cold_claim_read_bytes_total"`
	ColdRelocationReadsTotal     uint64 `json:"cold_relocation_reads_total"`
	ColdRelocationReadBytesTotal uint64 `json:"cold_relocation_read_bytes_total"`
	ColdTransferReadsTotal       uint64 `json:"cold_transfer_reads_total"`
	ColdTransferReadBytesTotal   uint64 `json:"cold_transfer_read_bytes_total"`
}

// QueueColdGateDebug reports the use of coldGateMu in one queue shard and the
// index deletes that wait for a checkpoint.
type QueueColdGateDebug struct {
	Phases                     map[string]QueueColdGatePhaseDebug `json:"phases"`
	PendingIndexDeleteKeys     int64                              `json:"pending_index_delete_keys"`
	PendingIndexDeleteBytes    int64                              `json:"pending_index_delete_bytes"`
	OldestPendingEpoch         uint64                             `json:"oldest_pending_epoch"`
	CommittedSpillEpoch        uint64                             `json:"committed_spill_epoch"`
	IndexKeysRetired           uint64                             `json:"index_keys_retired"`
	IndexKeysDeleted           uint64                             `json:"index_keys_deleted"`
	IndexDeleteBudgetExhausted uint64                             `json:"index_delete_budget_exhausted"`
	SinceTombstoneGCMS         int64                              `json:"since_tombstone_gc_ms"`
}

// QueueColdGatePhaseDebug reports one phase since the queue table opened.
// RecentMaxUS covers the last one to two minutes.
type QueueColdGatePhaseDebug struct {
	Count       uint64 `json:"count"`
	TotalUS     int64  `json:"total_us"`
	RecentMaxUS int64  `json:"recent_max_us"`
}

func newQueueColdGateDebug(st queueengine.ColdGateStats) *QueueColdGateDebug {
	out := &QueueColdGateDebug{
		Phases:                     make(map[string]QueueColdGatePhaseDebug, len(queueengine.ColdGatePhases)),
		PendingIndexDeleteKeys:     st.PendingIndexDeleteKeys,
		PendingIndexDeleteBytes:    st.PendingIndexDeleteBytes,
		OldestPendingEpoch:         st.OldestPendingIndexDeleteEpoch,
		CommittedSpillEpoch:        st.CommittedSpillEpoch,
		IndexKeysRetired:           st.IndexKeysRetired,
		IndexKeysDeleted:           st.IndexKeysDeleted,
		IndexDeleteBudgetExhausted: st.IndexDeleteBudgetExhausted,
		SinceTombstoneGCMS:         st.SinceTombstoneGC.Milliseconds(),
	}
	for _, phase := range queueengine.ColdGatePhases {
		p := st.Phases[phase]
		out.Phases[phase.String()] = QueueColdGatePhaseDebug{
			Count:       p.Count,
			TotalUS:     p.Total.Microseconds(),
			RecentMaxUS: p.RecentMax.Microseconds(),
		}
	}
	return out
}

// Status returns a read-only operational snapshot of this node.
func (n *Node) Status() NodeStatus {
	if n == nil {
		return NodeStatus{}
	}

	n.mu.RLock()
	closed := n.closed
	var kvPool *pebblepool.Pool
	var queuePool *pebblepool.Pool
	if !closed {
		kvPool = n.kvPool
		queuePool = n.queuePool
	}
	replicas := make([]*mountedShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		replicas = append(replicas, ms)
	}
	n.mu.RUnlock()

	tbl := n.currentTable()
	voter := n.cfg.Voter
	if tbl != nil {
		if nr, ok := tbl.Node(n.cfg.NodeID); ok {
			voter = nr.Voter
		}
	}
	out := NodeStatus{
		NodeID:                  n.cfg.NodeID,
		Addr:                    n.cfg.Addr,
		AZ:                      n.cfg.AZ,
		BootID:                  n.cfg.BootID,
		FormatVersion:           CurrentFormatVersion,
		Voter:                   voter,
		Closed:                  closed,
		ReconciledVersion:       n.reconciledVersion.Load(),
		LastReportOKAt:          n.lastReportOKAt.Load(),
		MinLeaseRemainingMS:     n.minPrimaryLeaseRemainingMS(),
		MountedShards:           len(replicas),
		PrimariesByKind:         make(map[string]int),
		FollowersByKind:         make(map[string]int),
		WALReclaimErrors:        n.walReclaimErrors.Load(),
		CatchupStreamTXBytes:    n.metrics.catchupStreamTXBytes.Load(),
		CatchupStreamRXBytes:    n.metrics.catchupStreamRXBytes.Load(),
		KV:                      n.KVMetrics(),
		TombstoneQueueDepth:     n.tombstoneQueueDepth(),
		TombstoneDroppedTotal:   n.tombstoneDroppedTotal.Load(),
		TombstoneExhaustedTotal: n.tombstoneExhaustedTotal.Load(),
	}
	if n.reconcileWarn != nil {
		out.ReconcileConsecutiveErrs, out.LastReconcileErr, out.LastReconcileErrAt = n.reconcileWarn.Snapshot()
	}
	if n.reportWarn != nil {
		out.ReportConsecutiveErrs, out.LastReportErr, out.LastReportErrAt = n.reportWarn.Snapshot()
	}
	if n.walReclaimWarn != nil {
		_, out.LastWALReclaimErr, out.LastWALReclaimErrAt = n.walReclaimWarn.Snapshot()
	}
	if msg := n.lastTombstoneErr.Load(); msg != nil {
		out.LastTombstoneErr = *msg
	}
	if tbl != nil {
		out.TableVersion = tbl.Version
		out.MinFormatVersion = tbl.MinFormatVersion
		out.TotalShards = len(tbl.Shards)
	}

	var pebbleCompact pebbleCompactionAggregate
	var seenKVDBs map[*pebblepool.DB]struct{}
	if !closed && kvPool != nil {
		dbs := kvPool.DBs()
		seenKVDBs = make(map[*pebblepool.DB]struct{}, len(dbs))
		for _, db := range dbs {
			if db == nil {
				continue
			}
			if _, ok := seenKVDBs[db]; !ok {
				seenKVDBs[db] = struct{}{}
				pebbleCompact.add(pebblePoolDBCompactionStats(db))
			}
		}
	}
	var seenQueueDBs map[*pebblepool.DB]struct{}
	if !closed && queuePool != nil {
		dbs := queuePool.DBs()
		seenQueueDBs = make(map[*pebblepool.DB]struct{}, len(dbs))
		for _, db := range dbs {
			if db == nil {
				continue
			}
			if _, ok := seenQueueDBs[db]; !ok {
				seenQueueDBs[db] = struct{}{}
				pebbleCompact.add(pebblePoolDBCompactionStats(db))
			}
		}
	}
	for _, ms := range replicas {
		kind := ms.kind.String()
		isPrimary := false
		if tbl != nil {
			if sr, ok := tbl.Shard(ms.shardID); ok {
				isPrimary = sr.Primary == n.cfg.NodeID
			}
		} else if ms.replica != nil {
			isPrimary = ms.replica.Mode() == ModePrimary
		}
		if isPrimary {
			out.PrimariesByKind[kind]++
		} else {
			out.FollowersByKind[kind]++
		}
		if ms.replica != nil && ms.replica.Mode() == ModePrimary && ms.replica.IsOpen() {
			out.OpenPrimaries++
		}
		if !closed {
			if ms.kvGroup != nil {
				if db := ms.kvGroup.PebbleDB(); db != nil {
					if seenKVDBs == nil {
						seenKVDBs = make(map[*pebblepool.DB]struct{})
					}
					if _, ok := seenKVDBs[db]; !ok {
						seenKVDBs[db] = struct{}{}
						pebbleCompact.add(pebblePoolDBCompactionStats(db))
					}
				}
			}
			if ms.idem != nil {
				if cs, ok := idemPebbleCompactionStats(ms.idem); ok {
					pebbleCompact.add(cs)
				}
			}
			if ms.queue != nil {
				if cs, ok := queuePebbleCompactionStats(ms.queue); ok {
					pebbleCompact.add(cs)
				}
			}
			if ms.queueGroup != nil {
				if db := ms.queueGroup.PebbleDB(); db != nil {
					if seenQueueDBs == nil {
						seenQueueDBs = make(map[*pebblepool.DB]struct{})
					}
					if _, ok := seenQueueDBs[db]; !ok {
						seenQueueDBs[db] = struct{}{}
						pebbleCompact.add(pebblePoolDBCompactionStats(db))
					}
				}
			}
			runOver, queueOver := mountedShardArenaOverLimitBytes(ms)
			out.ArenaOverLimitBytes += runOver + queueOver
		}
	}
	if !closed && n.pebbleCompactions != nil {
		scheduler := n.pebbleCompactions.Stats()
		out.PebbleCompactionLimit = scheduler.Limit
		out.PebbleCompactionSlotsInUse = scheduler.InUse
		out.PebbleCompactionWaitingDBs = scheduler.WaitingDBs
		out.PebbleCompactionRegisteredDBs = scheduler.RegisteredDBs
	}
	out.PebbleCompactionDebtBytes = pebbleCompact.debtBytes
	out.PebbleL0Files = pebbleCompact.l0Files

	if n.runIndexBudget != nil {
		out.RunIndexBudgetBytes = n.runIndexBudget.LimitBytes()
		out.RunIndexBudgetUsedBytes = n.runIndexBudget.UsedBytes()
		out.RunIndexSoftPressure = n.runIndexBudget.SoftPressure()
		out.RunIndexSoftRejects = n.runIndexBudget.SoftRejects()
		out.RunIndexReplayOverdrafts = n.runIndexBudget.ReplayOverdrafts()
		out.RunIndexOverdraftBytes = n.runIndexBudget.OverdraftBytes()
		out.RunIndexPeakOverdraftBytes = n.runIndexBudget.PeakOverdraftBytes()
	}
	if n.replByteBudget != nil {
		out.ReplByteBudgetUsedBytes = n.replByteBudget.UsedBytes()
		out.ReplByteBudgetLimitBytes = n.replByteBudget.Limit()
	}
	var walDiskKnown, dataDiskKnown bool
	if n.walCoord != nil {
		out.WAL, out.WALStripes, out.WALAutoSyncShards = n.walStats()
		free, total, diskFull := n.walCoord.DiskSpaceSnapshot()
		out.DiskFull = diskFull
		if total > 0 {
			out.DiskFreeBytes = free
			out.DiskTotalBytes = total
		}
		walVol, dataVol := n.walCoord.DiskSpaceByVolume()
		if walVol.Known {
			walDiskKnown = true
			out.WALDiskFreeBytes = walVol.FreeBytes
			out.WALDiskTotalBytes = walVol.TotalBytes
			out.WALDiskFull = walVol.DiskFull
		}
		if dataVol.Known {
			dataDiskKnown = true
			out.DataDiskFreeBytes = dataVol.FreeBytes
			out.DataDiskTotalBytes = dataVol.TotalBytes
			out.DataDiskFull = dataVol.DiskFull
		}
	}
	if (!dataDiskKnown || out.DiskTotalBytes == 0) && n.cfg.DataDir != "" {
		dataFree, dataTotal := n.probeDiskSpaceForPath(n.cfg.DataDir)
		if out.DiskTotalBytes == 0 {
			out.DiskFreeBytes = dataFree
			out.DiskTotalBytes = dataTotal
		}
		if !dataDiskKnown {
			out.DataDiskFreeBytes = dataFree
			out.DataDiskTotalBytes = dataTotal
		}
	}
	if !walDiskKnown && n.cfg.WALFS == nil {
		out.WALDiskFreeBytes, out.WALDiskTotalBytes = n.walDiskSpaceFallback()
	}
	if tp, ok := n.transport.(transportMetricsProvider); ok {
		snap := tp.MetricsSnapshot()
		out.Transport = &snap
	}
	if n.cfg.Controller != nil {
		ctrlSnap := n.cfg.Controller.DebugSnapshot()
		out.Controller = &ctrlSnap
	}
	return out
}

// ShardDebug returns a read-only debug snapshot for one locally mounted shard.
// It returns (ShardDebug{}, false) if shardID is not mounted on this node.
func (n *Node) ShardDebug(shardID uint32) (ShardDebug, bool) {
	if n == nil {
		return ShardDebug{}, false
	}
	n.mu.RLock()
	ms := n.replicas[shardID]
	n.mu.RUnlock()
	if ms == nil {
		return ShardDebug{}, false
	}
	return n.buildShardDebug(ms, n.currentTable(), true), true
}

// AllShardsDebug returns read-only debug snapshots for every shard mounted on
// this node, sorted in ascending order by ShardID, including Top-5 heavy-hitter
// lists in each shard's TopKSummary.
func (n *Node) AllShardsDebug() []ShardDebug {
	return n.allShardsDebug(true)
}

// AllShardsDebugLite returns read-only debug snapshots for every shard mounted
// on this node, sorted in ascending order by ShardID, with summary-only Top-K
// totals/rates/bins (omitting per-tenant and hot-key lists to keep multi-shard
// admin responses compact).
func (n *Node) AllShardsDebugLite() []ShardDebug {
	return n.allShardsDebug(false)
}

func (n *Node) allShardsDebug(includeTopKLists bool) []ShardDebug {
	if n == nil {
		return nil
	}
	n.mu.RLock()
	replicas := make([]*mountedShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		replicas = append(replicas, ms)
	}
	n.mu.RUnlock()

	tbl := n.currentTable()
	out := make([]ShardDebug, 0, len(replicas))
	for _, ms := range replicas {
		out = append(out, n.buildShardDebug(ms, tbl, includeTopKLists))
	}
	slices.SortFunc(out, func(a, b ShardDebug) int {
		return cmp.Compare(a.ShardID, b.ShardID)
	})
	return out
}

func (n *Node) buildShardDebug(ms *mountedShard, tbl *Table, includeTopKLists bool) ShardDebug {
	sd := ShardDebug{
		ShardID:         ms.shardID,
		Kind:            ms.kind.String(),
		Mode:            ModeInit.String(),
		Role:            "follower",
		CatchupAttempts: ms.catchupAttempts.Load(),
	}
	if store, ok := ms.mountedStore().(interface{ Runtime() *shard.Runtime }); ok {
		if rt := store.Runtime(); rt != nil {
			sd.CheckpointLSN = rt.CheckpointLSN()
			sd.MinActivePinLSN = rt.MinActivePinLSN()
			sd.WALRegistered = rt.WALRegistered()
			sd.KeptData = rt.KeptData()
		}
	}
	if coord := n.WALCoordinatorForShard(ms.shardID); coord != nil {
		sd.WALCoordSafeLSN, _ = coord.EffectiveSafeLSN(ms.shardID)
		if n.walLayout != nil {
			sd.WALStripe = n.walLayout.Stripe(ms.shardID)
		}
		if w := coord.WAL(); w != nil {
			sd.WALHalted = w.Halted()
		}
	}
	if ms.catchupWarn != nil {
		sd.CatchupConsecutiveErrs, sd.LastCatchupErr, sd.LastCatchupErrAt = ms.catchupWarn.Snapshot()
	}

	if rep := ms.replica; rep != nil {
		sd.Mode = rep.Mode().String()
		sd.Open = rep.IsOpen()
		sd.Fenced = rep.store.IsFenced()
		sd.NeedsCatchup = rep.NeedsCatchup()
		sd.ActiveCatchupSessions = rep.ActiveCatchupSessions()
		sd.FullSnapshotBlock = rep.FullSnapshotBlockInfo()
		sd.LastProposalErr = rep.LastProposalErr()
		if fol := rep.Follower(); fol != nil {
			sd.ApplyDiverged = fol.ApplyDiverged()
		}
		if rep.Mode() == ModePrimary && rep.IsOpen() {
			if l := rep.Lease(); l != nil {
				nowMono, _ := n.clockTimes()
				if rem := l.Remaining(nowMono); rem > 0 {
					sd.LeaseRemainingMS = rem.Milliseconds()
				}
			}
		}
		if err := rep.storeUnhealthy(); err != nil {
			sd.UnhealthyErr = err.Error()
		}
		sd.ApplyStalled = rep.ApplyStalled()

		report := rep.BuildReport()
		sd.Term = report.Term
		sd.Epoch = report.Epoch
		sd.DurableLSN = report.DurableLSN
		sd.CommittedLSN = report.CommittedLSN
		sd.AppliedLSN = report.AppliedLSN

		if ps := rep.primarySnap.Load(); ps != nil {
			sd.Primary = ps.primaryNode
			sd.Replicas = slices.Clone(ps.replicas)
			sd.InSync = slices.Clone(ps.inSync)
			if ps.mode == ModePrimary {
				sd.Role = "primary"
			}
		}

		if tail := rep.Tail(); tail != nil {
			ts := tail.Stats()
			sd.TailBytes = ts.Bytes
			sd.TailRecords = ts.Records
			sd.TailOverflowedSubscribers = tail.OverflowedSubscribers()
		}
		if r := rep.Replicator(); r != nil {
			if ps := r.CatchupPacingStats(); ps.Active || ps.WaitCount > 0 || ps.ActiveSessions > 0 || ps.ExpandingPeers > 0 {
				sd.CatchupPacing = &ps
			}
			statuses := r.PeerStatuses()
			if len(statuses) > 0 {
				sd.Peers = make([]PeerReplDebug, 0, len(statuses))
				for _, st := range statuses {
					sd.Peers = append(sd.Peers, PeerReplDebug(st))
				}
			}
		}
	}

	if tbl != nil {
		if sr, ok := tbl.Shard(ms.shardID); ok {
			sd.Primary = sr.Primary
			sd.Replicas = slices.Clone(sr.Replicas)
			sd.InSync = slices.Clone(sr.InSync)
			sd.Expanding = slices.Clone(sr.Expanding)
			if sr.Primary == n.cfg.NodeID {
				sd.Role = "primary"
			} else {
				sd.Role = "follower"
			}
			if sd.Term == 0 {
				sd.Term = sr.Term
			}
			if sd.Epoch == 0 {
				sd.Epoch = sr.Epoch
			}
		}
	}

	if ms.eng != nil {
		ist := ms.eng.IndexStats()
		sd.RunIndexLive = ist.LiveRuns
		sd.RunIndexTombstones = ist.Tombstones
		sd.RunIndexHot = ist.HotRuns
		sd.RunIndexCapacity = ist.Capacity
		sd.RunIndexBytes = ist.AllocatedBytes
		sd.RunIndexMaxSprigFillRatio = ist.MaxSprigFillRatio
		sd.RunIndexEarlyTombEvictions = ist.EarlyTombEvictions

		ss := ms.eng.SlabStats()
		sd.HotSlabBytes = ss.AllocatedBytes
		sd.HotSlabCapacity = int64(ss.TotalSlabs) * engine.SlabSize

		es, cs := ms.eng.StatsWithCold()
		sd.ColdBlocks = cs.AllocatedColdBlocks + cs.AllocatedJumboBlocks

		sd.ColdLiveBytes = cs.LiveBytes
		sd.ColdNonliveBytes = cs.NonliveBytes
		sd.ColdDefragEligibleBlocks = cs.DefragEligibleBlocks
		sd.ColdDefragZeroLiveBlocks = cs.DefragZeroLiveBlocks
		sd.ColdDefragEligibleNonliveBytes = cs.DefragEligibleNonliveBytes
		sd.ColdDefragOldestEligibleSeconds = cs.DefragOldestEligibleSeconds
		sd.ColdDefragCopiedBytes = cs.DefragCopiedBytes
		sd.ColdDefragAborts = cs.DefragAborts
		sd.ColdDefraggedBlocks = cs.DefraggedBlocks

		sd.MaintErrors = es.MaintErrors
		sd.MaintErrorsByStage = es.MaintErrorsByStage
		sd.LastMaintErr = es.LastMaintErr
		sd.LastMaintStage = es.LastMaintStage
		sd.LastMaintErrAt = es.LastMaintErrAt
		sd.ColdHalted = es.ColdHalted
		sd.ColdHaltErr = es.ColdHaltErr
		sd.ColdReadErrors = es.ColdReadErrors
		sd.ColdWriteErrors = es.ColdWriteErrors
		sd.ColdDefragErrors = es.ColdDefragErrors
	}

	if ms.queue != nil {
		if tbl := ms.queue.Table(); tbl != nil {
			sd.QueueOverlayBytes = tbl.OverlayBytes()
			sd.QueueOverlayBudget = tbl.OverlayBudget()
			reads, defrag := tbl.ColdReadStats()
			sd.QueueColdReads = &reads
			sd.QueueDefrag = &defrag
			sd.QueueColdGate = newQueueColdGateDebug(tbl.ColdGateStats())
		}
	}
	if ms.queueGroup != nil {
		sd.QueueOverlayBytes = ms.queueGroup.OverlayBytes()
		sd.QueueOverlayBudget = ms.queueGroup.OverlayBudget()
		vm := ms.queueGroup.V2MetricsSnapshot()
		sd.HotSlabBytes = vm.ArenaLiveBytes
		sd.ColdBlocks = vm.ColdLogActiveSegments + vm.ColdLogSealedSegments
		sd.ColdLiveBytes = int64(vm.ColdLogLiveBytes)
		sd.ColdNonliveBytes = int64(vm.ColdLogGarbageBytes)
		sd.ColdHalted = vm.ColdLogHalted
		sd.ColdHaltErr = vm.ColdLogHaltErr
		sd.QueueV2 = &QueueV2Debug{
			ArenaLiveBytes:           vm.ArenaLiveBytes,
			ColdLogDiskBytes:         vm.ColdLogDiskBytes,
			ColdLogLiveBytes:         vm.ColdLogLiveBytes,
			ColdLogGarbageBytes:      vm.ColdLogGarbageBytes,
			ColdLogActiveSegments:    vm.ColdLogActiveSegments,
			ColdLogSealedSegments:    vm.ColdLogSealedSegments,
			ColdLogRecycledTotal:     vm.ColdLogRecycledTotal,
			ColdLogRelocatedTotal:    vm.ColdLogRelocatedTotal,
			ColdLogHalted:            vm.ColdLogHalted,
			ColdLogHaltErr:           vm.ColdLogHaltErr,
			ColdReadsTotal:           vm.ColdReadsTotal,
			ColdReadBytesTotal:       vm.ColdReadBytesTotal,
			SSTIngestsTotal:          vm.SSTIngestsTotal,
			SSTWriteStallsTotal:      vm.SSTWriteStallsTotal,
			FollowerColdPayloadReads: vm.FollowerColdPayloadReads,
			FollowerExactIndexProbes: vm.FollowerExactIndexProbes,
			ApplyErrorsTotal:         vm.ApplyErrorsTotal,

			ColdClaimReadsTotal:          vm.ColdClaimReadsTotal,
			ColdClaimReadBytesTotal:      vm.ColdClaimReadBytesTotal,
			ColdRelocationReadsTotal:     vm.ColdRelocationReadsTotal,
			ColdRelocationReadBytesTotal: vm.ColdRelocationReadBytesTotal,
			ColdTransferReadsTotal:       vm.ColdTransferReadsTotal,
			ColdTransferReadBytesTotal:   vm.ColdTransferReadBytesTotal,
		}
		if w := n.shardWAL(ms.shardID); w != nil {
			sd.CommittedLSN = max(sd.CommittedLSN, w.CommittedLSN(ms.shardID))
		}
	}

	if ms.kvGroup != nil {
		sd.KVOverlayBytes = ms.kvGroup.OverlayBytes()
		sd.KVOverlayBudget = ms.kvGroup.OverlayBudget()
		hs := ms.kvGroup.HealthStats()
		sd.KVApplyErrors = hs.ApplyErrors
		sd.KVFlushErrors = hs.FlushErrors
		sd.KVLastApplyErr = hs.LastApplyErr
		sd.KVLastFlushErr = hs.LastFlushErr
		sd.KVPebbleCompactionErrors = hs.Pebble.CompactionErrors
		sd.KVPebbleFlushErrors = hs.Pebble.FlushErrors
		sd.KVPebbleOtherBgErrors = hs.Pebble.OtherBgErrors
		sd.KVPebbleWriteStalls = hs.Pebble.WriteStallCount
		sd.KVPebbleWriteStallsActive = hs.Pebble.WriteStallsActive
		sd.KVPebbleMemStalledBatches = hs.Pebble.MemTableStalledBatches
		sd.KVPebbleMemStallUS = hs.Pebble.MemTableStallUS
		sd.KVPebbleL0StalledBatches = hs.Pebble.L0StalledBatches
		sd.KVPebbleL0StallUS = hs.Pebble.L0StallUS
		sd.KVPebbleLastBgErr = hs.Pebble.LastBgErr
		if w := n.shardWAL(ms.shardID); w != nil {
			sd.CommittedLSN = max(sd.CommittedLSN, w.CommittedLSN(ms.shardID))
		}
	}
	if ms.idem != nil {
		hs := ms.idem.HealthStats()
		sd.IdemOverlayItems = hs.OverlayItems
		sd.IdemPersistErrors = hs.PersistErrors
		sd.IdemLastPersistErr = hs.LastPersistErr
		sd.IdemPebbleCompactionErrors = hs.CompactionErrors
		sd.IdemPebbleFlushErrors = hs.FlushErrors
		sd.IdemPebbleOtherBgErrors = hs.OtherBgErrors
		sd.IdemPebbleWriteStalls = hs.WriteStallCount
		sd.IdemPebbleWriteStallsActive = hs.WriteStallsActive
		sd.IdemPebbleLastBgErr = hs.LastBgErr
	}
	if sd.CommittedLSN > sd.AppliedLSN {
		sd.ApplyLagLSN = sd.CommittedLSN - sd.AppliedLSN
	}

	if ms.topk != nil {
		opts := topk.TopKOptions{TopN: 5}
		if !includeTopKLists {
			opts = topk.TopKOptions{SummaryOnly: true}
		}
		snap := ms.topk.Snapshot(n.clock.Now(), opts)
		if snap.TotalOps > 0 {
			sd.TopKSummary = &snap
		}
	}

	return sd
}

// TopK returns a rolling heavy-hitter traffic snapshot and the number of shards
// sampled. When shardID >= 0, only that mounted shard is queried (returning
// ErrShardNotFound if not mounted). When shardID < 0, open primary shards are
// queried and merged (falling back to all mounted shards when none are open
// primaries).
func (n *Node) TopK(opts topk.TopKOptions, shardID int) (topk.TopKSnapshot, int, error) {
	return n.TopKWithMode(opts, shardID, false)
}

// TopKWithMode returns a rolling heavy-hitter traffic snapshot and the number
// of shards sampled. When shardID < 0 and primariesOnly is true, only open
// primary shards are included (returning an empty snapshot and 0 shards on
// nodes that host no open primaries, preventing follower double-counting and
// shard-count inflation during cluster-wide fan-out).
func (n *Node) TopKWithMode(opts topk.TopKOptions, shardID int, primariesOnly bool) (topk.TopKSnapshot, int, error) {
	if n == nil {
		return topk.TopKSnapshot{}, 0, ErrReplicaClosed
	}
	now := n.clock.Now()

	if shardID >= 0 {
		n.mu.RLock()
		ms := n.replicas[uint32(shardID)]
		n.mu.RUnlock()
		if ms == nil {
			return topk.TopKSnapshot{}, 0, fmt.Errorf("%w: shard %d not mounted on node %s", ErrShardNotFound, shardID, n.cfg.NodeID)
		}
		if ms.topk == nil {
			return topk.TopKSnapshot{LatencySupported: opts.IncludeLatency, LatencyPartial: opts.IncludeLatency}, 1, nil
		}
		return ms.topk.Snapshot(now, opts), 1, nil
	}

	n.mu.RLock()
	replicas := make([]*mountedShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		if opts.ShardKind != "" && ms.kind.String() != opts.ShardKind {
			continue
		}
		replicas = append(replicas, ms)
	}
	n.mu.RUnlock()

	if len(replicas) == 0 {
		return topk.TopKSnapshot{LatencySupported: opts.IncludeLatency}, 0, nil
	}

	var openPrimaries []*mountedShard
	for _, ms := range replicas {
		if ms.replica != nil && ms.replica.Mode() == ModePrimary && ms.replica.IsOpen() {
			openPrimaries = append(openPrimaries, ms)
		}
	}
	selected := openPrimaries
	if len(selected) == 0 {
		if primariesOnly {
			return topk.TopKSnapshot{LatencySupported: opts.IncludeLatency}, 0, nil
		}
		selected = replicas
	}

	snaps := make([]topk.TopKSnapshot, 0, len(selected))
	for _, ms := range selected {
		if ms.topk == nil {
			continue
		}
		snaps = append(snaps, ms.topk.Snapshot(now, opts))
	}
	return topk.MergeTopK(snaps, opts), len(snaps), nil
}

// walStats reads each stripe once so the node totals match the stripe reports.
// the node gauge shows the slowest of the last syncs on each stripe.
func (n *Node) walStats() (total wal.Stats, stripes []wal.Stats, autoSync int) {
	coords := n.walCoordinators()
	if len(coords) > 1 {
		stripes = make([]wal.Stats, len(coords))
	}
	for i, coord := range coords {
		autoSync += coord.AutoSyncCount()
		w := coord.WAL()
		if w == nil {
			continue
		}
		st := w.Stats()
		if len(coords) == 1 {
			return st, nil, autoSync
		}
		stripes[i] = st
		total.Segments += st.Segments
		total.ActiveSegments += st.ActiveSegments
		total.SealedSegments += st.SealedSegments
		total.PinnedSegments += st.PinnedSegments
		if total.ReclaimBlockedBy.Reason == "" {
			total.ReclaimBlockedBy = st.ReclaimBlockedBy
		}
		total.SealedMaxLSN = max(total.SealedMaxLSN, st.SealedMaxLSN)
		total.DurableLSN = max(total.DurableLSN, st.DurableLSN)
		total.StagedLSN = max(total.StagedLSN, st.StagedLSN)
		if st.OldestRetainedLSN > 0 && (total.OldestRetainedLSN == 0 || st.OldestRetainedLSN < total.OldestRetainedLSN) {
			total.OldestRetainedLSN = st.OldestRetainedLSN
		}
		total.PendingRecords += st.PendingRecords
		total.PendingBytes += st.PendingBytes
		total.BatchesWritten += st.BatchesWritten
		total.LZ4Batches += st.LZ4Batches
		total.RawBatches += st.RawBatches
		total.RecordsWritten += st.RecordsWritten
		total.RawBytesWritten += st.RawBytesWritten
		total.DiskBytesWritten += st.DiskBytesWritten
		total.CurrentDiskBytes += st.CurrentDiskBytes
		total.ReclaimedSegments += st.ReclaimedSegments
		for j, v := range st.FsyncDurationBuckets {
			total.FsyncDurationBuckets[j] += v
		}
		total.LastFsyncUS = max(total.LastFsyncUS, st.LastFsyncUS)
		total.MaxFsyncUS = max(total.MaxFsyncUS, st.MaxFsyncUS)
		if st.Halted && !total.Halted {
			total.Halted = true
			total.HaltErr = fmt.Sprintf("stripe %d: %s", i, st.HaltErr)
		}
		total.FsyncErrors += st.FsyncErrors
		total.WriteErrors += st.WriteErrors
		total.RotateErrors += st.RotateErrors
		total.CheckpointErrors += st.CheckpointErrors
		total.ReclaimErrors += st.ReclaimErrors
		total.ForgetErrors += st.ForgetErrors
	}
	return total, stripes, autoSync
}
