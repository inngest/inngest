package wire

import (
	"errors"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
)

var (
	// ErrNotLeader is returned when a mutating or leader-only coordinator call
	// reaches a non-leader instance.
	ErrNotLeader = errors.New("cluster: not coordinator leader")
	// ErrCircuitBreakerOpen is returned when a latency-triggered ShrinkInSync
	// is blocked by the cluster RF=1 circuit breaker or AZ brownout guard.
	ErrCircuitBreakerOpen = errors.New("cluster: latency shrink blocked by circuit breaker")
)

// ShardReport carries one replica's local WAL progress and health telemetry for
// a single shard.
type ShardReport struct {
	ShardID            uint32 `json:"shard_id"`
	Epoch              uint64 `json:"epoch"`
	Term               uint64 `json:"term"`
	LastTerm           uint64 `json:"last_term"`
	DurableLSN         uint64 `json:"durable_lsn"`
	AppliedLSN         uint64 `json:"applied_lsn"`
	CommittedLSN       uint64 `json:"committed_lsn"`
	PrefixHash         uint64 `json:"prefix_hash"`
	Role               string `json:"role"`
	Open               bool   `json:"open"`
	TermBarrierDurable bool   `json:"term_barrier_durable"`
	NeedsCatchup       bool   `json:"needs_catchup,omitempty"`
	// KeptData reports that this node keeps the replica's local files (and
	// private WAL copy) until a primary begins sending a full snapshot.
	KeptData bool `json:"kept_data,omitempty"`
	Stuck    bool `json:"stuck,omitempty"`
	// HasLocalData explicitly reports whether this replica currently holds
	// local shard data of its own (not freshly empty and not wiped for install).
	// Nil preserves backward compatibility with older nodes, falling back to
	// non-zero LSN/PrefixHash watermarks.
	HasLocalData     *bool             `json:"has_local_data,omitempty"`
	LocalApplyP99US  uint64            `json:"local_apply_p99_us"`
	DiskReadP99US    uint64            `json:"disk_read_p99_us"`
	QueueDepth       uint32            `json:"queue_depth"`
	FollowerAckP99US map[string]uint64 `json:"follower_ack_p99_us,omitempty"`
}

// LocalDataPresent reports whether sr indicates the replica currently holds
// local shard data of its own.
func (sr ShardReport) LocalDataPresent() bool {
	if sr.HasLocalData != nil {
		return *sr.HasLocalData
	}
	return sr.KeptData || sr.DurableLSN > 0 || sr.AppliedLSN > 0 || sr.CommittedLSN > 0 || sr.PrefixHash != 0
}

// NodeReport is sent periodically by each storage node to renew its monotonic
// lease and publish shard replication progress and latency metrics.
type NodeReport struct {
	NodeID            string                 `json:"node_id"`
	BootID            string                 `json:"boot_id"`
	SentMono          time.Duration          `json:"sent_mono"`
	KnownTableVersion uint64                 `json:"known_table_version,omitempty"`
	DiskFreeBytes     uint64                 `json:"disk_free_bytes"`
	DiskTotalBytes    uint64                 `json:"disk_total_bytes"`
	Shards            map[uint32]ShardReport `json:"shards,omitempty"`
}

// EmptyPeerShardInfo describes another replica in a shard's routing table that
// currently reports having no local data of its own. The coordinator attaches
// these summaries to ReportReply so primaries enforce the A2 full-snapshot wipe
// admission limit without direct peer-to-peer gossip.
type EmptyPeerShardInfo struct {
	NodeID       string        `json:"node_id"`
	ReportAge    time.Duration `json:"report_age,omitempty"`
	LastReportMS int64         `json:"last_report_ms,omitempty"`
}

// ReportReply is returned by Coordinator.Report when a heartbeat is accepted.
type ReportReply struct {
	TableVersion    uint64                          `json:"table_version"`
	RaftLeaderNowMS int64                           `json:"raft_leader_now_ms"`
	LeaseTTL        time.Duration                   `json:"lease_ttl"`
	LeaderID        string                          `json:"leader_id"`
	Table           *topology.Table                 `json:"table,omitempty"`
	GrantedShards   map[uint32]uint64               `json:"granted_shards,omitempty"`
	EmptyPeerShards map[uint32][]EmptyPeerShardInfo `json:"empty_peer_shards,omitempty"`
}
