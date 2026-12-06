package cluster

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/topk"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// NodeStatus is a read-only operational snapshot of a storage Node, including
// shard counts by role and kind, shared WAL stats, KV overlay metrics, and
// TCP transport telemetry when running over tcp.Transport.
type NodeStatus struct {
	NodeID                  string                        `json:"node_id"`
	Addr                    string                        `json:"addr"`
	AZ                      string                        `json:"az,omitempty"`
	BootID                  string                        `json:"boot_id,omitempty"`
	Voter                   bool                          `json:"voter"`
	Closed                  bool                          `json:"closed"`
	TableVersion            uint64                        `json:"table_version"`
	TotalShards             int                           `json:"total_shards"`
	MountedShards           int                           `json:"mounted_shards"`
	OpenPrimaries           int                           `json:"open_primaries"`
	PrimariesByKind         map[string]int                `json:"primaries_by_kind"`
	FollowersByKind         map[string]int                `json:"followers_by_kind"`
	WAL                     wal.Stats                     `json:"wal"`
	KV                      KVNodeMetrics                 `json:"kv"`
	RunIndexBudgetBytes     int64                         `json:"run_index_budget_bytes,omitempty"`
	RunIndexBudgetUsedBytes int64                         `json:"run_index_budget_used_bytes,omitempty"`
	RunIndexSoftPressure    bool                          `json:"run_index_soft_pressure,omitempty"`
	RunIndexSoftRejects     uint64                        `json:"run_index_soft_rejects,omitempty"`
	Transport               *tcp.TransportMetricsSnapshot `json:"transport,omitempty"`
}

// PeerReplDebug reports live replication progress and latency for one peer
// follower tracked by a primary shard's Replicator.
type PeerReplDebug struct {
	NodeID          string `json:"node_id"`
	InSync          bool   `json:"in_sync"`
	Expanding       bool   `json:"expanding"`
	AckedLSN        uint64 `json:"acked_lsn"`
	AppliedLSN      uint64 `json:"applied_lsn"`
	LagLSN          uint64 `json:"lag_lsn"`
	AckP99US        uint64 `json:"ack_p99_us,omitempty"`
	ConsecutiveErrs int    `json:"consecutive_errs,omitempty"`
}

// ShardDebug is a read-only operational snapshot of one mounted shard replica.
type ShardDebug struct {
	ShardID                    uint32             `json:"shard_id"`
	Kind                       string             `json:"kind"`
	Mode                       string             `json:"mode"`
	Role                       string             `json:"role"`
	Open                       bool               `json:"open"`
	Fenced                     bool               `json:"fenced"`
	Term                       uint64             `json:"term"`
	Epoch                      uint64             `json:"epoch"`
	Primary                    string             `json:"primary,omitempty"`
	Replicas                   []string           `json:"replicas,omitempty"`
	InSync                     []string           `json:"in_sync,omitempty"`
	Expanding                  []string           `json:"expanding,omitempty"`
	DurableLSN                 uint64             `json:"durable_lsn"`
	CommittedLSN               uint64             `json:"committed_lsn"`
	AppliedLSN                 uint64             `json:"applied_lsn"`
	ApplyLagLSN                uint64             `json:"apply_lag_lsn"`
	NeedsCatchup               bool               `json:"needs_catchup,omitempty"`
	UnhealthyErr               string             `json:"unhealthy_err,omitempty"`
	TailBytes                  int                `json:"tail_bytes,omitempty"`
	TailRecords                int                `json:"tail_records,omitempty"`
	RunIndexLive               int64              `json:"run_index_live,omitempty"`
	RunIndexTombstones         int64              `json:"run_index_tombstones,omitempty"`
	RunIndexHot                int64              `json:"run_index_hot,omitempty"`
	RunIndexCapacity           int64              `json:"run_index_capacity,omitempty"`
	RunIndexBytes              int64              `json:"run_index_bytes,omitempty"`
	RunIndexMaxSprigFillRatio  float64            `json:"run_index_max_sprig_fill_ratio,omitempty"`
	RunIndexEarlyTombEvictions uint64             `json:"run_index_early_tomb_evictions,omitempty"`
	HotSlabBytes               int64              `json:"hot_slab_bytes,omitempty"`
	HotSlabCapacity            int64              `json:"hot_slab_capacity,omitempty"`
	ColdBlocks                 int64              `json:"cold_blocks,omitempty"`
	KVOverlayBytes             int64              `json:"kv_overlay_bytes,omitempty"`
	KVOverlayBudget            int64              `json:"kv_overlay_budget,omitempty"`
	Peers                      []PeerReplDebug    `json:"peers,omitempty"`
	TopKSummary                *topk.TopKSnapshot `json:"topk_summary,omitempty"`
}

// Status returns a read-only operational snapshot of this node.
func (n *Node) Status() NodeStatus {
	if n == nil {
		return NodeStatus{}
	}

	n.mu.RLock()
	closed := n.closed
	replicas := make([]*mountedShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		replicas = append(replicas, ms)
	}
	n.mu.RUnlock()

	tbl := n.currentTable()
	out := NodeStatus{
		NodeID:          n.cfg.NodeID,
		Addr:            n.cfg.Addr,
		AZ:              n.cfg.AZ,
		BootID:          n.cfg.BootID,
		Voter:           n.cfg.Voter,
		Closed:          closed,
		MountedShards:   len(replicas),
		PrimariesByKind: make(map[string]int),
		FollowersByKind: make(map[string]int),
		KV:              n.KVMetrics(),
	}
	if tbl != nil {
		out.TableVersion = tbl.Version
		out.TotalShards = len(tbl.Shards)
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
	}

	if n.runIndexBudget != nil {
		out.RunIndexBudgetBytes = n.runIndexBudget.LimitBytes()
		out.RunIndexBudgetUsedBytes = n.runIndexBudget.UsedBytes()
		out.RunIndexSoftPressure = n.runIndexBudget.SoftPressure()
		out.RunIndexSoftRejects = n.runIndexBudget.SoftRejects()
	}
	if n.walCoord != nil && n.walCoord.WAL() != nil {
		out.WAL = n.walCoord.WAL().Stats()
	}
	if tp, ok := n.transport.(transportMetricsProvider); ok {
		snap := tp.MetricsSnapshot()
		out.Transport = &snap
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
		ShardID: ms.shardID,
		Kind:    ms.kind.String(),
		Mode:    ModeInit.String(),
		Role:    "follower",
	}

	if rep := ms.replica; rep != nil {
		sd.Mode = rep.Mode().String()
		sd.Open = rep.IsOpen()
		sd.Fenced = rep.store.IsFenced()
		sd.NeedsCatchup = rep.NeedsCatchup()
		if err := rep.storeUnhealthy(); err != nil {
			sd.UnhealthyErr = err.Error()
		}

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
		}
		if r := rep.Replicator(); r != nil {
			sd.Peers = r.PeerDebugStats()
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

		cs := ms.eng.ColdStats()
		sd.ColdBlocks = cs.AllocatedColdBlocks + cs.AllocatedJumboBlocks
	}

	if ms.kv != nil {
		if kvTbl := ms.kv.Table(); kvTbl != nil {
			sd.KVOverlayBytes = kvTbl.OverlayBytes()
			sd.KVOverlayBudget = kvTbl.OverlayBudget()
		}
		if n.walCoord != nil && n.walCoord.WAL() != nil {
			if wc := n.walCoord.WAL().CommittedLSN(ms.shardID); wc > sd.CommittedLSN {
				sd.CommittedLSN = wc
			}
		}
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
			return topk.TopKSnapshot{}, 1, nil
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
		return topk.TopKSnapshot{}, 0, nil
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
			return topk.TopKSnapshot{}, 0, nil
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
