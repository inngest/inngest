// Package cluster places shards on storage nodes, routes requests to their
// primaries, and keeps replicas up to date.  nodes and clients use an immutable
// routing table to agree on where each shard belongs and which primary can
// accept writes.  the coordinator tracks leases and the controller updates
// placement so replicas can take over after a node fails.
package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/oklog/ulid/v2"
)

// ShardKind distinguishes run-state, idempotency-key, KV, and queue shards.
type ShardKind uint8

const (
	ShardKindRun   ShardKind = 1
	ShardKindIdem  ShardKind = 2
	ShardKindKV    ShardKind = 3
	ShardKindQueue ShardKind = 4
)

// String returns a human-readable label for a ShardKind.
func (k ShardKind) String() string {
	switch k {
	case ShardKindRun:
		return "run"
	case ShardKindIdem:
		return "idem"
	case ShardKindKV:
		return "kv"
	case ShardKindQueue:
		return "queue"
	default:
		return fmt.Sprintf("unknown(%d)", k)
	}
}

// ParseShardKind returns the ShardKind that String prints as name.
func ParseShardKind(name string) (ShardKind, error) {
	switch name {
	case "run":
		return ShardKindRun, nil
	case "idem":
		return ShardKindIdem, nil
	case "kv":
		return ShardKindKV, nil
	case "queue":
		return ShardKindQueue, nil
	default:
		return 0, fmt.Errorf("cluster: unknown shard kind %q", name)
	}
}

// ShardKindSet is the set of shard kinds that a node accepts replicas of.
// the zero value accepts every kind.
type ShardKindSet uint32

// knownShardKinds contains every kind that the table can place.
const knownShardKinds = ShardKindSet(1<<ShardKindRun | 1<<ShardKindIdem | 1<<ShardKindKV | 1<<ShardKindQueue)

// NewShardKindSet returns the set that accepts only the given kinds.
func NewShardKindSet(kinds ...ShardKind) ShardKindSet {
	var s ShardKindSet
	for _, k := range kinds {
		if k >= 32 {
			// Keep an out-of-range kind invalid instead of letting the shift
			// collapse to zero (which means "accepts every kind").
			s |= 1 << 31
			continue
		}
		s |= 1 << k
	}
	return s
}

// Accepts reports whether a node with this set takes replicas of kind.
func (s ShardKindSet) Accepts(kind ShardKind) bool {
	if kind >= 32 || knownShardKinds&(1<<kind) == 0 {
		return false
	}
	return s == 0 || s&(1<<kind) != 0
}

// Valid reports whether each kind in the set is one that the table can
// place.  the table refuses a node row with a set that is not valid.
func (s ShardKindSet) Valid() bool {
	return s&^knownShardKinds == 0
}

const (
	// DefaultRF is the default replication factor when CmdInit omits RF.
	DefaultRF = 2
	// DefaultKVPartitionCount is the default number of logical KV partitions
	// created when KV shards are initialized without an explicit KVPartitionCount.
	DefaultKVPartitionCount = 64
	// DefaultNodeWeight is the default relative placement weight for a node.
	DefaultNodeWeight uint32 = 100
	// MaxAllowedClockSkewMS is the maximum allowed future skew between a run
	// ULID timestamp and the Raft leader wall clock (+10s).
	MaxAllowedClockSkewMS int64 = 10_000
	// MinEpochLeadMS is the minimum future lead time required when appending a
	// new placement epoch so in-flight run creations cannot route to a shard
	// before all clients observe the epoch (+60s).
	MinEpochLeadMS int64 = 60_000
)

// ErrPartitionNotFound is returned when a command references an unknown
// logical partition ID.
var ErrPartitionNotFound = errors.New("cluster: partition not found")

// NodeRow describes one storage node registered in the routing table.
type NodeRow struct {
	ID             string   `json:"id"`
	Addr           string   `json:"addr"`
	AZ             string   `json:"az"`
	BootID         string   `json:"boot_id"`
	PrevBootID     string   `json:"prev_boot_id,omitempty"`
	RetiredBootIDs []string `json:"retired_boot_ids,omitempty"`
	Voter          bool     `json:"voter,omitempty"`
	Degraded       bool     `json:"degraded,omitempty"`
	Removed        bool     `json:"removed,omitempty"`
	Drain          bool     `json:"drain,omitempty"`
	DrainBootID    string   `json:"drain_boot_id,omitempty"`
	Weight         uint32   `json:"weight,omitempty"`
	// ShardKinds limits the shards that placement puts on this node.  the
	// node sends it in each CmdRegisterNode, and the zero value accepts
	// every kind.
	ShardKinds ShardKindSet `json:"shard_kinds,omitempty"`
	// FormatVersion advertises the node binary's storage format version.
	FormatVersion uint32 `json:"format_version,omitempty"`
}

// ShardRow records the authoritative ownership and replication membership of
// one shard.
type ShardRow struct {
	ShardID          uint32    `json:"shard_id"`
	Kind             ShardKind `json:"kind"`
	Nonce            uint64    `json:"nonce"`
	Epoch            uint64    `json:"epoch"`
	Term             uint64    `json:"term"`
	MinCommittedTerm uint64    `json:"min_committed_term"`
	Primary          string    `json:"primary,omitempty"`
	PrimaryBootID    string    `json:"primary_boot_id,omitempty"`
	Replicas         []string  `json:"replicas"`
	InSync           []string  `json:"in_sync"`
	// Expanding lists caught-up non-ISR replicas participating in commit quorum
	// before atomically entering InSync via CmdExpandInSync. Members of Expanding
	// are never electable as primary.
	Expanding []string `json:"expanding,omitempty"`
	// PreBarrierInSync records the last confirmed term's ISR while the newly
	// elected primary has not yet durably confirmed its term barrier. It is
	// cleared by CmdConfirmTermBarrier.
	PreBarrierInSync []string `json:"pre_barrier_in_sync,omitempty"`
	// WaitLeaseBeforeOpen instructs a newly elected primary to wait locally for
	// Table.LeaseTTL() + Table.MaxDrift() before confirming its term barrier and
	// opening. It is set on unplanned CmdElectPrimary transitions when a prior
	// primary existed, cleared on voluntary CmdTransferPrimary, and cleared by
	// CmdConfirmTermBarrier.
	WaitLeaseBeforeOpen bool `json:"wait_lease_before_open,omitempty"`
}

// PartitionMigration records durable control-plane state for an in-flight
// 7-step live partition migration (ClusterPartitionMove.tla).
type PartitionMigration struct {
	SrcGroupID    uint32                 `json:"src_group_id"`
	TargetGroupID uint32                 `json:"target_group_id,omitempty"` // empty during aborting unfreeze
	TargetGen     uint64                 `json:"target_gen,omitempty"`      // strictly monotonic via Table.NextTargetGen to fence ABA and cancel-retry zombies
	FreezeSent    bool                   `json:"freeze_sent,omitempty"`     // durable cpFreezeSent (forbids same-epoch CancelPreFreeze)
	Aborting      bool                   `json:"aborting,omitempty"`        // true between AbortMigration and CompleteAbort
	FrozenAtSeq   partition.PartitionSeq `json:"frozen_at_seq,omitempty"`   // durable source frozen cut F recorded atomically in PublishOwner
	SnapSeq       partition.PartitionSeq `json:"snap_seq,omitempty"`        // optional snapshot cut S recorded in PublishOwner
}

// PartitionRow records authoritative group ownership, fencing epoch, and
// migration state for one logical partition.
type PartitionRow struct {
	PartitionID    partition.PartitionID    `json:"partition_id"`
	Kind           ShardKind                `json:"kind"`
	OwnerGroupID   uint32                   `json:"owner_group_id"`
	OwnershipEpoch partition.OwnershipEpoch `json:"ownership_epoch"` // starts at 1, monotonically increases
	OwnerActivated bool                     `json:"owner_activated"` // true at init; false between PublishOwner and AckActivated
	Migration      *PartitionMigration      `json:"migration,omitempty"`
}

func (r PartitionRow) clone() PartitionRow {
	if r.Migration != nil {
		m := *r.Migration
		r.Migration = &m
	}
	return r
}

// WeightedShard pairs a run shard with its relative routing weight in an epoch.
type WeightedShard struct {
	ShardID uint32 `json:"shard_id"`
	Weight  uint32 `json:"weight"`
}

// PlacementEpoch maps run ULIDs created at or after StartMS to a weighted set
// of run shards. Epochs are append-only with strictly increasing StartMS.
type PlacementEpoch struct {
	EpochID uint64          `json:"epoch_id"`
	StartMS int64           `json:"start_ms"`
	Shards  []WeightedShard `json:"shards"`

	// Precomputed cumulative weights populated by normalize for O(log S)
	// zero-allocation routing.
	cumWeights  []uint64
	totalWeight uint64
}

// Table is the immutable, deterministic routing and ownership state machine.
// Every Apply call returns a new Table and leaves the receiver unmodified.
type Table struct {
	Version        uint64              `json:"version"`
	RF             int                 `json:"rf"`
	LeaseTTLMS     int64               `json:"lease_ttl_ms,omitempty"`
	MaxDriftMS     int64               `json:"max_drift_ms,omitempty"`
	NextNonce      uint64              `json:"next_nonce"`
	NextShardID    uint32              `json:"next_shard_id"`
	MaxLeaderNowMS int64               `json:"max_leader_now_ms,omitempty"`
	Nodes          map[string]NodeRow  `json:"nodes"`
	Shards         map[uint32]ShardRow `json:"shards"`
	RunShardIDs    []uint32            `json:"run_shard_ids"`
	IdemShardIDs   []uint32            `json:"idem_shard_ids"`
	// IdemSlots maps each slot to the idem shard that owns its keys.  it is
	// filled by CmdInit and no command changes it, so a key never moves to
	// a different shard.
	IdemSlots  SlotTable `json:"idem_slots"`
	KVShardIDs []uint32  `json:"kv_shard_ids,omitempty"`
	// KVSlots maps each slot to the KV shard that owns its keys.
	KVSlots SlotTable `json:"kv_slots"`
	// KVSlotPartitions maps each KV routing slot to its stable logical
	// PartitionID (1..N). Left omitted on tables without logical KV partitions
	// so legacy tables encode identically.
	KVSlotPartitions SlotTable `json:"kv_slot_partitions,omitzero"`
	// Partitions maps each logical PartitionID to its authoritative ownership,
	// fencing epoch, and durable migration state.
	Partitions map[partition.PartitionID]PartitionRow `json:"partitions,omitempty"`
	// NextTargetGen is a table-wide strictly monotonic generation counter
	// allocated on every CmdPartitionStartMigration and CmdPartitionRetarget so
	// cancelled/restarted or ABA-retargeted migrations never reuse TargetGen.
	NextTargetGen uint64   `json:"next_target_gen,omitempty"`
	QueueShardIDs []uint32 `json:"queue_shard_ids,omitempty"`
	// QueueSlots maps each slot to the queue shard that owns its group scopes.
	// a table with no queue shards leaves the field out, so its bytes are the
	// same as a table written before queue shards existed.
	QueueSlots SlotTable `json:"queue_slots,omitzero"`
	// QueueSlotPartitions maps each Queue routing slot to its stable logical
	// PartitionID whenever queue shards are initialized. Left omitted on tables
	// without queue shards.
	QueueSlotPartitions SlotTable        `json:"queue_slot_partitions,omitzero"`
	Epochs              []PlacementEpoch `json:"epochs"`
	// TargetVoters is the Raft voter count that each Raft leader restores.
	// CmdInit sets it, so every leader uses the same count.
	TargetVoters int `json:"target_voters,omitempty"`
	// MinFormatVersion is the oldest node storage format version permitted to
	// register in this cluster. Zero disables the floor check.
	MinFormatVersion uint32 `json:"min_format_version,omitempty"`
	// RunSlotSalt is the immutable per-cluster 64-bit salt mixed into RunSlot
	// and NewColocatedRunID so external/monotonic ULIDs distribute uniformly
	// across all 4096 routing slots and cannot be aimed at a hot slot without
	// knowing the salt. Zero is valid for backwards compatibility with older
	// serialized tables that predate RunSlotSalt.
	RunSlotSalt uint64 `json:"run_slot_salt,omitempty"`
}

// LeaseTTL returns the cluster-authoritative monotonic lease duration, falling
// back to DefaultLeaseTTL when unset.
func (t *Table) LeaseTTL() time.Duration {
	if t == nil || t.LeaseTTLMS <= 0 {
		return DefaultLeaseTTL
	}
	return time.Duration(t.LeaseTTLMS) * time.Millisecond
}

// MaxDrift returns the cluster-authoritative monotonic clock-drift safety
// margin, falling back to DefaultMaxLeaseDrift when unset.
func (t *Table) MaxDrift() time.Duration {
	if t == nil || t.MaxDriftMS <= 0 {
		return DefaultMaxLeaseDrift
	}
	return time.Duration(t.MaxDriftMS) * time.Millisecond
}

// NewTable returns an initialized empty routing table.
func NewTable() *Table {
	return &Table{
		Nodes:  map[string]NodeRow{},
		Shards: map[uint32]ShardRow{},
	}
}

// CommandType identifies one deterministic state-machine mutation on Table.
type CommandType string

const (
	CmdInit                       CommandType = "init"
	CmdRegisterNode               CommandType = "register_node"
	CmdAddEpoch                   CommandType = "add_epoch"
	CmdAddShards                  CommandType = "add_shards"
	CmdElectPrimary               CommandType = "elect_primary"
	CmdConfirmTermBarrier         CommandType = "confirm_term_barrier"
	CmdTransferPrimary            CommandType = "transfer_primary"
	CmdShrinkInSync               CommandType = "shrink_in_sync"
	CmdBeginExpand                CommandType = "begin_expand"
	CmdAbortExpand                CommandType = "abort_expand"
	CmdExpandInSync               CommandType = "expand_in_sync"
	CmdAddReplica                 CommandType = "add_replica"
	CmdRemoveReplica              CommandType = "remove_replica"
	CmdSetNodeDegraded            CommandType = "set_node_degraded"
	CmdRemoveNode                 CommandType = "remove_node"
	CmdMarkNodesSeen              CommandType = "mark_nodes_seen"
	CmdSetMinFormatVersion        CommandType = "set_min_format_version"
	CmdPartitionStartMigration    CommandType = "partition_start_migration"
	CmdPartitionMarkFreezeSent    CommandType = "partition_mark_freeze_sent"
	CmdPartitionPublishOwner      CommandType = "partition_publish_owner"
	CmdPartitionAckActivated      CommandType = "partition_ack_activated"
	CmdPartitionCompleteMigration CommandType = "partition_complete_migration"
	CmdPartitionCancelPreFreeze   CommandType = "partition_cancel_pre_freeze"
	CmdPartitionAbortMigration    CommandType = "partition_abort_migration"
	CmdPartitionCompleteAbort     CommandType = "partition_complete_abort"
	CmdPartitionRecoverDeadDest   CommandType = "partition_recover_dead_dest"
	CmdPartitionRetarget          CommandType = "partition_retarget"
)

// Command is a tagged, JSON-serializable state-machine command applied to Table.
type Command struct {
	Type CommandType `json:"type"`

	// CmdInit fields.
	Nodes               []NodeRow `json:"nodes,omitempty"`
	RF                  int       `json:"rf,omitempty"`
	NumRunShards        int       `json:"num_run_shards,omitempty"`
	NumIdemShards       int       `json:"num_idem_shards,omitempty"`
	NumKVShards         int       `json:"num_kv_shards,omitempty"`
	KVPartitionCount    int       `json:"kv_partition_count,omitempty"`
	NumQueueShards      int       `json:"num_queue_shards,omitempty"`
	QueuePartitionCount int       `json:"queue_partition_count,omitempty"`
	InitialEpochStartMS int64     `json:"initial_epoch_start_ms,omitempty"`
	LeaseTTLMS          int64     `json:"lease_ttl_ms,omitempty"`
	MaxDriftMS          int64     `json:"max_drift_ms,omitempty"`
	// TargetVoters is the Raft voter count that the Raft leader restores.
	// the Raft coordinator sets it from its own config.
	TargetVoters int `json:"target_voters,omitempty"`
	// MinFormatVersion sets Table.MinFormatVersion on CmdInit.
	MinFormatVersion uint32 `json:"min_format_version,omitempty"`
	// RunSlotSalt sets Table.RunSlotSalt on CmdInit. Callers proposing CmdInit
	// should generate a non-zero random salt (e.g. via NewRunSlotSalt) before
	// proposing so every Raft replica applies the exact same deterministic salt.
	RunSlotSalt uint64 `json:"run_slot_salt,omitempty"`

	// CmdRegisterNode fields.
	Node NodeRow `json:"node,omitempty"`

	// CmdAddEpoch fields.
	StartMS     int64           `json:"start_ms,omitempty"`
	LeaderNowMS int64           `json:"leader_now_ms,omitempty"`
	EpochShards []WeightedShard `json:"epoch_shards,omitempty"`

	// CmdAddShards fields.
	Count          int       `json:"count,omitempty"`
	ShardKind      ShardKind `json:"shard_kind,omitempty"`
	CandidateNodes []string  `json:"candidate_nodes,omitempty"`

	// Shard-scoped command fields.
	ShardID       uint32 `json:"shard_id,omitempty"`
	ExpectedEpoch uint64 `json:"expected_epoch,omitempty"`
	ExpectedTerm  uint64 `json:"expected_term,omitempty"`
	NodeID        string `json:"node_id,omitempty"`

	// Command evidence verified centrally by Table.Apply so every caller
	// (controller passes, replicas, admin transfers) passes identical checks.
	ProposerNodeID  string `json:"proposer_node_id,omitempty"`
	ProposerBootID  string `json:"proposer_boot_id,omitempty"`
	CandidateBootID string `json:"candidate_boot_id,omitempty"`

	// CmdElectPrimary fields.
	CandidateTerm        uint64   `json:"candidate_term,omitempty"`
	AuthoritativeRestart bool     `json:"authoritative_restart,omitempty"`
	NewInSync            []string `json:"new_in_sync,omitempty"`

	// CmdConfirmTermBarrier fields.
	Term uint64 `json:"term,omitempty"`

	// CmdTransferPrimary fields.
	FromNode string `json:"from_node,omitempty"`
	ToNode   string `json:"to_node,omitempty"`

	// CmdMarkNodesSeen fields.  the command also uses LeaderNowMS.  the
	// Raft coordinator applies it outside the table, so it changes no table
	// version.
	SeenNodes []string `json:"seen_nodes,omitempty"`

	// CmdSetNodeDegraded fields.
	Degraded                   *bool  `json:"degraded,omitempty"`
	Drain                      *bool  `json:"drain,omitempty"`
	DrainBootID                string `json:"drain_boot_id,omitempty"`
	RequireReplacementCapacity bool   `json:"require_replacement_capacity,omitempty"`

	// Operator override fields (CmdRemoveNode, CmdShrinkInSync, CmdElectPrimary).
	Force         bool `json:"force,omitempty"`
	AllowDataLoss bool `json:"allow_data_loss,omitempty"`

	// Partition-scoped command fields (CmdPartition*).
	PartitionID            partition.PartitionID    `json:"partition_id,omitempty"`
	ExpectedOwnershipEpoch partition.OwnershipEpoch `json:"expected_ownership_epoch,omitempty"`
	TargetGroupID          uint32                   `json:"target_group_id,omitempty"`
	ExpectedTargetGroupID  uint32                   `json:"expected_target_group_id,omitempty"`
	ExpectedTargetGen      uint64                   `json:"expected_target_gen,omitempty"`
	GroupID                uint32                   `json:"group_id,omitempty"`
	NewTargetGroupID       uint32                   `json:"new_target_group_id,omitempty"`
	FrozenAtSeq            partition.PartitionSeq   `json:"frozen_at_seq,omitempty"`
	SnapSeq                partition.PartitionSeq   `json:"snap_seq,omitempty"`

	// ExpectedRaftTerm, when non-zero, is stamped by RaftCoordinator.ProposeForTerm
	// and verified deterministically in the Raft FSM against log.Term before
	// mutating Table so a decision computed under one leader term can never
	// commit under a newer term after step-down and re-election.
	ExpectedRaftTerm uint64 `json:"expected_raft_term,omitempty"`
}

// EncodeCommand deterministically encodes cmd as JSON.
func EncodeCommand(cmd Command) ([]byte, error) {
	return json.Marshal(cmd)
}

// DecodeCommand decodes a JSON command produced by EncodeCommand, tolerating
// forward-compatible unknown fields so rolling upgrades do not diverge FSMs.
func DecodeCommand(b []byte) (Command, error) {
	var cmd Command
	if err := json.Unmarshal(b, &cmd); err != nil {
		return Command{}, fmt.Errorf("cluster: decode command: %w", err)
	}
	return cmd, nil
}

// DecodeTable decodes a JSON-encoded Table and rebuilds derived routing
// indexes, tolerating forward-compatible unknown fields during rolling upgrades.
func DecodeTable(b []byte) (*Table, error) {
	t := NewTable()
	if err := t.UnmarshalBinary(b); err != nil {
		return nil, err
	}
	return t, nil
}

// MarshalBinary returns the deterministic JSON encoding of the table.
func (t *Table) MarshalBinary() ([]byte, error) {
	if t == nil {
		return json.Marshal(NewTable())
	}
	return json.Marshal(t)
}

// UnmarshalBinary decodes the table from bytes produced by MarshalBinary and
// precomputes derived routing lookup tables, tolerating forward-compatible
// unknown fields during rolling upgrades.
func (t *Table) UnmarshalBinary(b []byte) error {
	var decoded Table
	if err := json.Unmarshal(b, &decoded); err != nil {
		return fmt.Errorf("cluster: decode table: %w", err)
	}
	if decoded.Nodes == nil {
		decoded.Nodes = map[string]NodeRow{}
	}
	if decoded.Shards == nil {
		decoded.Shards = map[uint32]ShardRow{}
	}
	if len(decoded.Partitions) == 0 {
		decoded.Partitions = nil
	}
	decoded.normalize()
	if err := decoded.validatePartitionInvariants(); err != nil {
		return fmt.Errorf("cluster: decode table: %w", err)
	}
	*t = decoded
	return nil
}

// Clone returns a deep copy of t.
func (t *Table) Clone() *Table {
	if t == nil {
		return NewTable()
	}
	c := &Table{
		Version:             t.Version,
		RF:                  t.RF,
		LeaseTTLMS:          t.LeaseTTLMS,
		MaxDriftMS:          t.MaxDriftMS,
		NextNonce:           t.NextNonce,
		NextShardID:         t.NextShardID,
		MaxLeaderNowMS:      t.MaxLeaderNowMS,
		TargetVoters:        t.TargetVoters,
		MinFormatVersion:    t.MinFormatVersion,
		RunSlotSalt:         t.RunSlotSalt,
		Nodes:               make(map[string]NodeRow, len(t.Nodes)),
		Shards:              make(map[uint32]ShardRow, len(t.Shards)),
		RunShardIDs:         slices.Clone(t.RunShardIDs),
		IdemShardIDs:        slices.Clone(t.IdemShardIDs),
		IdemSlots:           t.IdemSlots.Clone(),
		KVShardIDs:          slices.Clone(t.KVShardIDs),
		KVSlots:             t.KVSlots.Clone(),
		KVSlotPartitions:    t.KVSlotPartitions.Clone(),
		NextTargetGen:       t.NextTargetGen,
		QueueShardIDs:       slices.Clone(t.QueueShardIDs),
		QueueSlots:          t.QueueSlots.Clone(),
		QueueSlotPartitions: t.QueueSlotPartitions.Clone(),
		Epochs:              make([]PlacementEpoch, len(t.Epochs)),
	}
	if len(t.Partitions) > 0 {
		c.Partitions = make(map[partition.PartitionID]PartitionRow, len(t.Partitions))
		for id, p := range t.Partitions {
			c.Partitions[id] = p.clone()
		}
	}
	for id, n := range t.Nodes {
		n.RetiredBootIDs = slices.Clone(n.RetiredBootIDs)
		c.Nodes[id] = n
	}
	for id, s := range t.Shards {
		s.Replicas = slices.Clone(s.Replicas)
		s.InSync = slices.Clone(s.InSync)
		s.Expanding = slices.Clone(s.Expanding)
		s.PreBarrierInSync = slices.Clone(s.PreBarrierInSync)
		c.Shards[id] = s
	}
	for i, ep := range t.Epochs {
		ep.Shards = slices.Clone(ep.Shards)
		ep.cumWeights = slices.Clone(ep.cumWeights)
		c.Epochs[i] = ep
	}
	return c
}

// normalize keeps sorted shard ID slices canonical and precomputes cumulative
// weights for zero-allocation RouteRun lookups.
func (t *Table) normalize() {
	slices.Sort(t.RunShardIDs)
	slices.Sort(t.IdemShardIDs)
	slices.Sort(t.KVShardIDs)
	slices.Sort(t.QueueShardIDs)
	for i := range t.Epochs {
		ep := &t.Epochs[i]
		cum := make([]uint64, len(ep.Shards))
		var total uint64
		for j, ws := range ep.Shards {
			w := uint64(ws.Weight)
			if w == 0 {
				w = 1
			}
			total += w
			cum[j] = total
		}
		ep.cumWeights = cum
		ep.totalWeight = total
	}
}

// RouteRun resolves runID to its authoritative run shard and placement epoch.
// It binary-searches t.Epochs for the largest StartMS <= runID.Time() and
// deterministically hashes runID across the epoch's weighted shards with zero
// heap allocations.
func (t *Table) RouteRun(runID ulid.ULID) (ShardRow, PlacementEpoch, bool) {
	if t == nil || len(t.Epochs) == 0 {
		return ShardRow{}, PlacementEpoch{}, false
	}
	ts := int64(runID.Time())

	// Binary search for the rightmost epoch with StartMS <= ts.
	lo, hi := 0, len(t.Epochs)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if t.Epochs[mid].StartMS <= ts {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	idx := lo - 1
	if idx < 0 {
		return ShardRow{}, PlacementEpoch{}, false
	}
	ep := t.Epochs[idx]
	if len(ep.Shards) == 0 {
		return ShardRow{}, PlacementEpoch{}, false
	}

	h := xxhash.Sum64(runID[:])
	var shardID uint32
	if ep.totalWeight > 0 && len(ep.cumWeights) == len(ep.Shards) {
		target := h % ep.totalWeight
		wlo, whi := 0, len(ep.cumWeights)
		for wlo < whi {
			wmid := int(uint(wlo+whi) >> 1)
			if ep.cumWeights[wmid] <= target {
				wlo = wmid + 1
			} else {
				whi = wmid
			}
		}
		shardID = ep.Shards[wlo].ShardID
	} else {
		// Fallback for manually constructed tables that bypassed Apply/Decode.
		var total uint64
		for _, ws := range ep.Shards {
			w := uint64(ws.Weight)
			if w == 0 {
				w = 1
			}
			total += w
		}
		target := h % total
		var acc uint64
		for _, ws := range ep.Shards {
			w := uint64(ws.Weight)
			if w == 0 {
				w = 1
			}
			acc += w
			if target < acc {
				shardID = ws.ShardID
				break
			}
		}
	}

	row, ok := t.Shards[shardID]
	if !ok {
		return ShardRow{}, PlacementEpoch{}, false
	}
	return row, ep, true
}

// RouteIdem resolves an (accountID, idemKey) pair deterministically to its
// idempotency shard with zero heap allocations.
func (t *Table) RouteIdem(accountID, idemKey string) (ShardRow, bool) {
	if t == nil {
		return ShardRow{}, false
	}
	shardID, ok := t.IdemSlots.Route(IdemSlot(accountID, idemKey))
	if !ok {
		return ShardRow{}, false
	}
	row, ok := t.Shards[shardID]
	return row, ok
}

// RouteKV resolves a KV routing slot deterministically to its KV shard with
// zero heap allocations.
func (t *Table) RouteKV(slot uint16) (ShardRow, bool) {
	if t == nil {
		return ShardRow{}, false
	}
	shardID, ok := t.KVSlots.Route(slot)
	if !ok {
		return ShardRow{}, false
	}
	row, ok := t.Shards[shardID]
	return row, ok
}

// RouteKVKey resolves a kvstore.Key deterministically to its KV shard with
// zero heap allocations.
func (t *Table) RouteKVKey(k kvstore.Key) (ShardRow, bool) {
	return t.RouteKV(KVSlot(k))
}

// RouteKVPartition resolves a KV routing slot deterministically to its logical
// PartitionRow and current owning KV ShardRow. Returns a cloned PartitionRow so
// callers cannot alias or mutate an in-flight *PartitionMigration (zero heap
// allocations in steady state when Migration == nil).
func (t *Table) RouteKVPartition(slot uint16) (PartitionRow, ShardRow, bool) {
	if t == nil {
		return PartitionRow{}, ShardRow{}, false
	}
	pidRaw, ok := t.KVSlotPartitions.Route(slot)
	if !ok {
		return PartitionRow{}, ShardRow{}, false
	}
	part, ok := t.Partitions[partition.PartitionID(pidRaw)]
	if !ok || part.Kind != ShardKindKV {
		return PartitionRow{}, ShardRow{}, false
	}
	row, ok := t.Shards[part.OwnerGroupID]
	if !ok || row.Kind != ShardKindKV {
		return PartitionRow{}, ShardRow{}, false
	}
	return part.clone(), row, true
}

// RouteKVKeyPartition resolves a kvstore.Key deterministically to its logical
// PartitionRow and current owning KV ShardRow with zero heap allocations.
func (t *Table) RouteKVKeyPartition(k kvstore.Key) (PartitionRow, ShardRow, bool) {
	return t.RouteKVPartition(KVSlot(k))
}

// Partition returns a defensive copy of the PartitionRow for id if present.
func (t *Table) Partition(id partition.PartitionID) (PartitionRow, bool) {
	if t == nil {
		return PartitionRow{}, false
	}
	p, ok := t.Partitions[id]
	if !ok {
		return PartitionRow{}, false
	}
	return p.clone(), true
}

// PartitionsForGroup returns defensive copies of all partitions currently owned
// by groupID, sorted deterministically by PartitionID.
func (t *Table) PartitionsForGroup(groupID uint32) []PartitionRow {
	if t == nil || len(t.Partitions) == 0 {
		return nil
	}
	var out []PartitionRow
	for _, p := range t.Partitions {
		if p.OwnerGroupID == groupID {
			out = append(out, p.clone())
		}
	}
	slices.SortFunc(out, func(a, b PartitionRow) int {
		if a.PartitionID < b.PartitionID {
			return -1
		}
		if a.PartitionID > b.PartitionID {
			return 1
		}
		return 0
	})
	return out
}

// RouteQueue resolves a queue routing slot deterministically to its queue shard
// with zero heap allocations.
func (t *Table) RouteQueue(slot uint16) (ShardRow, bool) {
	if t == nil {
		return ShardRow{}, false
	}
	shardID, ok := t.QueueSlots.Route(slot)
	if !ok {
		return ShardRow{}, false
	}
	row, ok := t.Shards[shardID]
	if !ok || row.Kind != ShardKindQueue {
		return ShardRow{}, false
	}
	return row, true
}

// RouteQueuePartition resolves a queue routing slot deterministically to its
// logical PartitionRow and current owning Queue ShardRow when
// QueueSlotPartitions is populated.
func (t *Table) RouteQueuePartition(slot uint16) (PartitionRow, ShardRow, bool) {
	if t == nil {
		return PartitionRow{}, ShardRow{}, false
	}
	pidRaw, ok := t.QueueSlotPartitions.Route(slot)
	if !ok {
		return PartitionRow{}, ShardRow{}, false
	}
	part, ok := t.Partitions[partition.PartitionID(pidRaw)]
	if !ok || part.Kind != ShardKindQueue {
		return PartitionRow{}, ShardRow{}, false
	}
	row, ok := t.Shards[part.OwnerGroupID]
	if !ok || row.Kind != ShardKindQueue {
		return PartitionRow{}, ShardRow{}, false
	}
	return part.clone(), row, true
}

// RouteQueueGroupPartition resolves a queue group scope (Scope.L4) to its
// logical PartitionRow and current owning Queue ShardRow when
// QueueSlotPartitions is populated.
func (t *Table) RouteQueueGroupPartition(groupScope [16]byte) (PartitionRow, ShardRow, bool) {
	return t.RouteQueuePartition(QueueSlot(groupScope))
}

// RouteQueueGroup resolves a queue group scope (ScopePath.L4) deterministically
// to its queue shard with zero heap allocations.
func (t *Table) RouteQueueGroup(groupScope [16]byte) (ShardRow, bool) {
	return t.RouteQueue(QueueSlot(groupScope))
}

// RouteQueueLease resolves a queue lease token to its owning queue shard using
// the shard ID encoded in the top 20 bits of leaseToken.
func (t *Table) RouteQueueLease(leaseToken uint64) (ShardRow, bool) {
	if t == nil {
		return ShardRow{}, false
	}
	shardID := stqueue.ShardIDFromLeaseToken(leaseToken)
	row, ok := t.Shards[shardID]
	if !ok || row.Kind != ShardKindQueue {
		return ShardRow{}, false
	}
	return row, true
}

// CheckCreateClockSkew rejects run creations whose ULID timestamp lies further
// in the future than raftLeaderNowMS + maxAllowedSkewMS. When maxAllowedSkewMS
// is non-positive, MaxAllowedClockSkewMS (+10s) is used.
func (t *Table) CheckCreateClockSkew(runID ulid.ULID, raftLeaderNowMS int64, maxAllowedSkewMS int64) error {
	if maxAllowedSkewMS <= 0 {
		maxAllowedSkewMS = MaxAllowedClockSkewMS
	}
	runMS := int64(runID.Time())
	if runMS > raftLeaderNowMS+maxAllowedSkewMS {
		return fmt.Errorf("%w: run timestamp %d exceeds leader clock %d + %dms", ErrClockSkewTooHigh, runMS, raftLeaderNowMS, maxAllowedSkewMS)
	}
	return nil
}

func (t *Table) nodeAddr(id string) string {
	if t == nil {
		return ""
	}
	return t.Nodes[id].Addr
}

// Node returns the NodeRow for id if registered.
func (t *Table) Node(id string) (NodeRow, bool) {
	if t == nil {
		return NodeRow{}, false
	}
	n, ok := t.Nodes[id]
	if !ok {
		return NodeRow{}, false
	}
	n.RetiredBootIDs = slices.Clone(n.RetiredBootIDs)
	return n, true
}

// Shard returns a defensive copy of the ShardRow for id if present.
func (t *Table) Shard(id uint32) (ShardRow, bool) {
	if t == nil {
		return ShardRow{}, false
	}
	s, ok := t.Shards[id]
	if !ok {
		return ShardRow{}, false
	}
	s.Replicas = slices.Clone(s.Replicas)
	s.InSync = slices.Clone(s.InSync)
	s.Expanding = slices.Clone(s.Expanding)
	s.PreBarrierInSync = slices.Clone(s.PreBarrierInSync)
	return s, true
}

// ShardsForNode returns all shards for which nodeID is in Replicas, sorted by
// ShardID.
func (t *Table) ShardsForNode(nodeID string) []ShardRow {
	if t == nil {
		return nil
	}
	var out []ShardRow
	for _, s := range t.Shards {
		if slices.Contains(s.Replicas, nodeID) {
			s.Replicas = slices.Clone(s.Replicas)
			s.InSync = slices.Clone(s.InSync)
			s.Expanding = slices.Clone(s.Expanding)
			s.PreBarrierInSync = slices.Clone(s.PreBarrierInSync)
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b ShardRow) int {
		if a.ShardID < b.ShardID {
			return -1
		}
		if a.ShardID > b.ShardID {
			return 1
		}
		return 0
	})
	return out
}

// LiveNodes returns all non-removed nodes sorted by ID.
func (t *Table) LiveNodes() []NodeRow {
	if t == nil {
		return nil
	}
	out := make([]NodeRow, 0, len(t.Nodes))
	for _, n := range t.Nodes {
		if n.Removed {
			continue
		}
		n.RetiredBootIDs = slices.Clone(n.RetiredBootIDs)
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b NodeRow) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return out
}

// IsInSync reports whether nodeID is currently in the ISR of shardID.
func (t *Table) IsInSync(shardID uint32, nodeID string) bool {
	if t == nil {
		return false
	}
	s, ok := t.Shards[shardID]
	return ok && slices.Contains(s.InSync, nodeID)
}

// IsReplica reports whether nodeID is in the configured replica set of shardID.
func (t *Table) IsReplica(shardID uint32, nodeID string) bool {
	if t == nil {
		return false
	}
	s, ok := t.Shards[shardID]
	return ok && slices.Contains(s.Replicas, nodeID)
}

// Apply validates and applies cmd to a copy of t, returning the new Table.
// The receiver t is never mutated.
func (t *Table) Apply(cmd Command) (*Table, error) {
	next := t.Clone()
	var err error
	switch cmd.Type {
	case CmdInit:
		err = next.applyInit(cmd)
	case CmdRegisterNode:
		err = next.applyRegisterNode(cmd)
	case CmdAddEpoch:
		err = next.applyAddEpoch(cmd)
	case CmdAddShards:
		err = next.applyAddShards(cmd)
	case CmdElectPrimary:
		err = next.applyElectPrimary(cmd)
	case CmdConfirmTermBarrier:
		err = next.applyConfirmTermBarrier(cmd)
	case CmdTransferPrimary:
		err = next.applyTransferPrimary(cmd)
	case CmdShrinkInSync:
		err = next.applyShrinkInSync(cmd)
	case CmdBeginExpand:
		err = next.applyBeginExpand(cmd)
	case CmdAbortExpand:
		err = next.applyAbortExpand(cmd)
	case CmdExpandInSync:
		err = next.applyExpandInSync(cmd)
	case CmdAddReplica:
		err = next.applyAddReplica(cmd)
	case CmdRemoveReplica:
		err = next.applyRemoveReplica(cmd)
	case CmdSetNodeDegraded:
		err = next.applySetNodeDegraded(cmd)
	case CmdRemoveNode:
		err = next.applyRemoveNode(cmd)
	case CmdSetMinFormatVersion:
		err = next.applySetMinFormatVersion(cmd)
	case CmdPartitionStartMigration:
		err = next.applyPartitionStartMigration(cmd)
	case CmdPartitionMarkFreezeSent:
		err = next.applyPartitionMarkFreezeSent(cmd)
	case CmdPartitionPublishOwner:
		err = next.applyPartitionPublishOwner(cmd)
	case CmdPartitionAckActivated:
		err = next.applyPartitionAckActivated(cmd)
	case CmdPartitionCompleteMigration:
		err = next.applyPartitionCompleteMigration(cmd)
	case CmdPartitionCancelPreFreeze:
		err = next.applyPartitionCancelPreFreeze(cmd)
	case CmdPartitionAbortMigration:
		err = next.applyPartitionAbortMigration(cmd)
	case CmdPartitionCompleteAbort:
		err = next.applyPartitionCompleteAbort(cmd)
	case CmdPartitionRecoverDeadDest:
		err = next.applyPartitionRecoverDeadDest(cmd)
	case CmdPartitionRetarget:
		err = next.applyPartitionRetarget(cmd)
	default:
		return nil, fmt.Errorf("%w: unknown command type %q", ErrInvalidCommand, cmd.Type)
	}
	if err != nil {
		return nil, err
	}
	next.Version++
	next.normalize()
	switch cmd.Type {
	case CmdInit, CmdAddShards,
		CmdPartitionStartMigration, CmdPartitionMarkFreezeSent,
		CmdPartitionPublishOwner, CmdPartitionAckActivated,
		CmdPartitionCompleteMigration, CmdPartitionCancelPreFreeze,
		CmdPartitionAbortMigration, CmdPartitionCompleteAbort,
		CmdPartitionRecoverDeadDest, CmdPartitionRetarget:
		if err := next.validatePartitionInvariants(); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidCommand, err)
		}
	}
	return next, nil
}

func (t *Table) nextNonce() uint64 {
	if t.NextNonce == 0 {
		t.NextNonce = 1
	}
	n := t.NextNonce
	t.NextNonce++
	return n
}

func (t *Table) nextShardID() uint32 {
	if t.NextShardID == 0 {
		t.NextShardID = 1
	}
	id := t.NextShardID
	t.NextShardID++
	return id
}

func (t *Table) applyInit(cmd Command) error {
	if len(t.Shards) > 0 {
		return fmt.Errorf("%w: table already initialized", ErrAlreadyExists)
	}
	rf := cmd.RF
	if rf == 0 {
		rf = DefaultRF
	}
	if rf < 1 || rf > 3 {
		return fmt.Errorf("%w: RF must be between 1 and 3, got %d", ErrInvalidCommand, rf)
	}
	if cmd.NumRunShards < 0 {
		return fmt.Errorf("%w: NumRunShards must be >= 0, got %d", ErrInvalidCommand, cmd.NumRunShards)
	}
	if cmd.NumIdemShards < 0 {
		return fmt.Errorf("%w: NumIdemShards must be >= 0, got %d", ErrInvalidCommand, cmd.NumIdemShards)
	}
	if cmd.NumKVShards < 0 {
		return fmt.Errorf("%w: NumKVShards must be >= 0, got %d", ErrInvalidCommand, cmd.NumKVShards)
	}
	if cmd.KVPartitionCount < 0 {
		return fmt.Errorf("%w: KVPartitionCount must be >= 0, got %d", ErrInvalidCommand, cmd.KVPartitionCount)
	}
	if cmd.KVPartitionCount > SlotCount {
		return fmt.Errorf("%w: KVPartitionCount %d exceeds maximum %d", ErrInvalidCommand, cmd.KVPartitionCount, SlotCount)
	}
	if cmd.NumQueueShards < 0 {
		return fmt.Errorf("%w: NumQueueShards must be >= 0, got %d", ErrInvalidCommand, cmd.NumQueueShards)
	}
	if cmd.NumRunShards+cmd.NumIdemShards+cmd.NumKVShards+cmd.NumQueueShards < 1 {
		return fmt.Errorf("%w: init must create at least one shard", ErrInvalidCommand)
	}
	if cmd.LeaseTTLMS < 0 {
		return fmt.Errorf("%w: LeaseTTLMS must be >= 0, got %d", ErrInvalidCommand, cmd.LeaseTTLMS)
	}
	if cmd.MaxDriftMS < 0 {
		return fmt.Errorf("%w: MaxDriftMS must be >= 0, got %d", ErrInvalidCommand, cmd.MaxDriftMS)
	}
	if cmd.TargetVoters < 0 {
		return fmt.Errorf("%w: TargetVoters must be >= 0, got %d", ErrInvalidCommand, cmd.TargetVoters)
	}

	if len(cmd.Nodes) > 0 {
		seen := make(map[string]bool, len(cmd.Nodes))
		for _, n := range cmd.Nodes {
			if n.ID == "" {
				return fmt.Errorf("%w: empty node ID in init", ErrInvalidCommand)
			}
			if seen[n.ID] {
				return fmt.Errorf("%w: duplicate node %q in init", ErrInvalidCommand, n.ID)
			}
			seen[n.ID] = true
			if !n.ShardKinds.Valid() {
				return fmt.Errorf("%w: node %q has unknown shard kinds in set %#x", ErrInvalidCommand, n.ID, uint32(n.ShardKinds))
			}
			if n.Weight == 0 {
				n.Weight = DefaultNodeWeight
			}
			n.RetiredBootIDs = slices.Clone(n.RetiredBootIDs)
			t.Nodes[n.ID] = n
		}
	}

	eligible := t.eligibleNodes()
	if cmd.MinFormatVersion > 0 {
		for _, n := range eligible {
			if n.FormatVersion < cmd.MinFormatVersion {
				return fmt.Errorf("%w: node %q format version %d is below cluster minimum %d",
					ErrIncompatibleFormat, n.ID, n.FormatVersion, cmd.MinFormatVersion)
			}
		}
	}
	if len(eligible) < rf {
		return fmt.Errorf("%w: need at least %d eligible nodes for RF=%d, have %d", ErrInvalidCommand, rf, rf, len(eligible))
	}
	runNodes := nodesAccepting(eligible, ShardKindRun)
	if cmd.NumRunShards > 0 && len(runNodes) < rf {
		return fmt.Errorf("%w: need at least %d eligible nodes that accept run shards for RF=%d, have %d", ErrInvalidCommand, rf, rf, len(runNodes))
	}
	idemNodes := nodesAccepting(eligible, ShardKindIdem)
	if cmd.NumIdemShards > 0 && len(idemNodes) < rf {
		return fmt.Errorf("%w: need at least %d eligible nodes that accept idem shards for RF=%d, have %d", ErrInvalidCommand, rf, rf, len(idemNodes))
	}
	kvNodes := nodesAccepting(eligible, ShardKindKV)
	if cmd.NumKVShards > 0 && len(kvNodes) < rf {
		return fmt.Errorf("%w: need at least %d eligible nodes that accept kv shards for RF=%d, have %d", ErrInvalidCommand, rf, rf, len(kvNodes))
	}
	queueNodes := nodesAccepting(eligible, ShardKindQueue)
	if cmd.NumQueueShards > 0 && len(queueNodes) < rf {
		return fmt.Errorf("%w: need at least %d eligible nodes that accept queue shards for RF=%d, have %d", ErrInvalidCommand, rf, rf, len(queueNodes))
	}

	t.RF = rf
	t.TargetVoters = cmd.TargetVoters
	t.MinFormatVersion = cmd.MinFormatVersion
	t.RunSlotSalt = cmd.RunSlotSalt
	if cmd.LeaseTTLMS > 0 {
		t.LeaseTTLMS = cmd.LeaseTTLMS
	} else {
		t.LeaseTTLMS = DefaultLeaseTTL.Milliseconds()
	}
	if cmd.MaxDriftMS > 0 {
		t.MaxDriftMS = cmd.MaxDriftMS
	} else {
		t.MaxDriftMS = DefaultMaxLeaseDrift.Milliseconds()
	}
	primaryCounts := map[string]int{}
	replicaCounts := map[string]int{}
	azCounts := map[string]int{}

	epochShards := make([]WeightedShard, 0, cmd.NumRunShards)
	for range cmd.NumRunShards {
		replicas := placeReplicas(runNodes, rf, primaryCounts, replicaCounts, azCounts)
		id := t.nextShardID()
		t.Shards[id] = ShardRow{
			ShardID:          id,
			Kind:             ShardKindRun,
			Nonce:            t.nextNonce(),
			Epoch:            1,
			Term:             1,
			MinCommittedTerm: 0,
			Primary:          replicas[0],
			PrimaryBootID:    t.Nodes[replicas[0]].BootID,
			Replicas:         replicas,
			InSync:           slices.Clone(replicas),
		}
		t.RunShardIDs = append(t.RunShardIDs, id)
		epochShards = append(epochShards, WeightedShard{
			ShardID: id,
			Weight:  DefaultNodeWeight,
		})
	}

	idemPrimaryCounts := map[string]int{}
	idemReplicaCounts := map[string]int{}
	idemAZCounts := map[string]int{}
	for range cmd.NumIdemShards {
		replicas := placeReplicas(idemNodes, rf, idemPrimaryCounts, idemReplicaCounts, idemAZCounts)
		id := t.nextShardID()
		t.Shards[id] = ShardRow{
			ShardID:          id,
			Kind:             ShardKindIdem,
			Nonce:            t.nextNonce(),
			Epoch:            1,
			Term:             1,
			MinCommittedTerm: 0,
			Primary:          replicas[0],
			PrimaryBootID:    t.Nodes[replicas[0]].BootID,
			Replicas:         replicas,
			InSync:           slices.Clone(replicas),
		}
		t.IdemShardIDs = append(t.IdemShardIDs, id)
	}
	t.IdemSlots = NewEvenSlotTable(t.IdemShardIDs)

	kvPrimaryCounts := map[string]int{}
	kvReplicaCounts := map[string]int{}
	kvAZCounts := map[string]int{}
	for range cmd.NumKVShards {
		replicas := placeReplicas(kvNodes, rf, kvPrimaryCounts, kvReplicaCounts, kvAZCounts)
		id := t.nextShardID()
		t.Shards[id] = ShardRow{
			ShardID:          id,
			Kind:             ShardKindKV,
			Nonce:            t.nextNonce(),
			Epoch:            1,
			Term:             1,
			MinCommittedTerm: 0,
			Primary:          replicas[0],
			PrimaryBootID:    t.Nodes[replicas[0]].BootID,
			Replicas:         replicas,
			InSync:           slices.Clone(replicas),
		}
		t.KVShardIDs = append(t.KVShardIDs, id)
	}
	if err := t.initKVPartitions(cmd.KVPartitionCount); err != nil {
		return err
	}

	queuePrimaryCounts := map[string]int{}
	queueReplicaCounts := map[string]int{}
	queueAZCounts := map[string]int{}
	for range cmd.NumQueueShards {
		replicas := placeReplicas(queueNodes, rf, queuePrimaryCounts, queueReplicaCounts, queueAZCounts)
		id := t.nextShardID()
		if uint64(id) > stqueue.MaxLegacyLeaseShardID {
			return fmt.Errorf("%w: queue shard ID %d exceeds legacy lease token limit (%d)", ErrInvalidCommand, id, stqueue.MaxLegacyLeaseShardID)
		}
		t.Shards[id] = ShardRow{
			ShardID:          id,
			Kind:             ShardKindQueue,
			Nonce:            t.nextNonce(),
			Epoch:            1,
			Term:             1,
			MinCommittedTerm: 0,
			Primary:          replicas[0],
			PrimaryBootID:    t.Nodes[replicas[0]].BootID,
			Replicas:         replicas,
			InSync:           slices.Clone(replicas),
		}
		t.QueueShardIDs = append(t.QueueShardIDs, id)
	}
	if err := t.initQueuePartitions(cmd.QueuePartitionCount); err != nil {
		return err
	}

	if len(epochShards) > 0 {
		t.Epochs = []PlacementEpoch{
			{
				EpochID: 1,
				StartMS: cmd.InitialEpochStartMS,
				Shards:  epochShards,
			},
		}
	}
	return nil
}

// eligibleNodes returns non-removed, non-degraded, non-draining nodes sorted
// deterministically by node ID.
func (t *Table) eligibleNodes() []NodeRow {
	out := make([]NodeRow, 0, len(t.Nodes))
	for _, n := range t.Nodes {
		if n.Removed || n.Degraded || n.Drain {
			continue
		}
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b NodeRow) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return out
}

// nodesAccepting returns the nodes that accept replicas of kind, in the order
// of nodes.
func nodesAccepting(nodes []NodeRow, kind ShardKind) []NodeRow {
	out := make([]NodeRow, 0, len(nodes))
	for _, n := range nodes {
		if n.ShardKinds.Accepts(kind) {
			out = append(out, n)
		}
	}
	return out
}

// placeReplicas deterministically selects rf distinct nodes from sorted
// eligible nodes, spreading replicas across distinct AZs whenever possible and
// balancing primary and total replica counts evenly.
func placeReplicas(
	eligible []NodeRow,
	rf int,
	primaryCounts map[string]int,
	replicaCounts map[string]int,
	azCounts map[string]int,
) []string {
	chosen := make([]string, 0, rf)
	usedNode := make(map[string]bool, rf)
	usedAZ := make(map[string]bool, rf)

	for slot := range rf {
		// Prefer nodes in AZs not yet used by this shard.
		bestIdx := -1
		hasUnusedAZ := false
		for _, n := range eligible {
			if usedNode[n.ID] {
				continue
			}
			if n.AZ != "" && !usedAZ[n.AZ] {
				hasUnusedAZ = true
				break
			}
		}

		for i, n := range eligible {
			if usedNode[n.ID] {
				continue
			}
			if hasUnusedAZ && (n.AZ == "" || usedAZ[n.AZ]) {
				continue
			}
			if bestIdx < 0 || betterCandidate(n, eligible[bestIdx], slot == 0, primaryCounts, replicaCounts, azCounts) {
				bestIdx = i
			}
		}

		pick := eligible[bestIdx]
		chosen = append(chosen, pick.ID)
		usedNode[pick.ID] = true
		if pick.AZ != "" {
			usedAZ[pick.AZ] = true
			azCounts[pick.AZ]++
		}
		if slot == 0 {
			primaryCounts[pick.ID]++
		}
		replicaCounts[pick.ID]++
	}
	return chosen
}

func betterCandidate(
	a, b NodeRow,
	isPrimary bool,
	primaryCounts map[string]int,
	replicaCounts map[string]int,
	azCounts map[string]int,
) bool {
	if isPrimary && primaryCounts[a.ID] != primaryCounts[b.ID] {
		return primaryCounts[a.ID] < primaryCounts[b.ID]
	}
	if replicaCounts[a.ID] != replicaCounts[b.ID] {
		return replicaCounts[a.ID] < replicaCounts[b.ID]
	}
	// For follower slots with tied replica counts, prefer nodes that already
	// host more primaries so nodes still owed a primary slot stay unburdened.
	if !isPrimary && primaryCounts[a.ID] != primaryCounts[b.ID] {
		return primaryCounts[a.ID] > primaryCounts[b.ID]
	}
	if a.AZ != "" && b.AZ != "" && azCounts[a.AZ] != azCounts[b.AZ] {
		return azCounts[a.AZ] < azCounts[b.AZ]
	}
	return a.ID < b.ID
}

func (t *Table) applyRegisterNode(cmd Command) error {
	if cmd.Node.ID == "" {
		return fmt.Errorf("%w: node ID is required", ErrInvalidCommand)
	}
	if cmd.Node.BootID == "" {
		return fmt.Errorf("%w: boot ID is required", ErrInvalidCommand)
	}
	if !cmd.Node.ShardKinds.Valid() {
		return fmt.Errorf("%w: node %q has unknown shard kinds in set %#x", ErrInvalidCommand, cmd.Node.ID, uint32(cmd.Node.ShardKinds))
	}
	if t.MinFormatVersion > 0 && cmd.Node.FormatVersion < t.MinFormatVersion {
		return fmt.Errorf("%w: node %q format version %d is below cluster minimum %d",
			ErrIncompatibleFormat, cmd.Node.ID, cmd.Node.FormatVersion, t.MinFormatVersion)
	}
	old, exists := t.Nodes[cmd.Node.ID]
	if exists && old.Removed && !cmd.Force {
		return fmt.Errorf("%w: removed node %q cannot re-register without Force", ErrInvalidCommand, cmd.Node.ID)
	}

	weight := cmd.Node.Weight
	if weight == 0 {
		if exists && old.Weight > 0 {
			weight = old.Weight
		} else {
			weight = DefaultNodeWeight
		}
	}

	addr := cmd.Node.Addr
	if addr == "" && exists {
		addr = old.Addr
	}
	az := cmd.Node.AZ
	if az == "" && exists {
		az = old.AZ
	}
	voter := cmd.Node.Voter
	if exists && old.Voter && !voter {
		voter = true
	}

	rebooted := exists && old.BootID != "" && cmd.Node.BootID != "" && old.BootID != cmd.Node.BootID
	if rebooted {
		if (old.PrevBootID != "" && cmd.Node.BootID == old.PrevBootID) || slices.Contains(old.RetiredBootIDs, cmd.Node.BootID) {
			return fmt.Errorf("%w: node %q stale boot ID %q was previously superseded by %q",
				ErrInvalidCommand, cmd.Node.ID, cmd.Node.BootID, old.BootID)
		}
	}

	// Re-registering a node updates its metadata and clears Removed. Persistent
	// shard membership (Replicas, InSync), PrimaryBootID, Term, and
	// MinCommittedTerm are preserved here: under durable follower acks, a
	// rebooted replica retains its durable WAL on disk, while keeping
	// PrimaryBootID prevents a rebooted primary from reopening at a stale term.
	prevBootID := old.PrevBootID
	retiredBootIDs := slices.Clone(old.RetiredBootIDs)
	if rebooted {
		prevBootID = old.BootID
		if !slices.Contains(retiredBootIDs, old.BootID) {
			retiredBootIDs = append(retiredBootIDs, old.BootID)
			const maxRetiredBootIDs = 64
			if len(retiredBootIDs) > maxRetiredBootIDs {
				retiredBootIDs = retiredBootIDs[len(retiredBootIDs)-maxRetiredBootIDs:]
			}
		}
	}
	formatVersion := cmd.Node.FormatVersion
	if formatVersion == 0 && exists {
		formatVersion = old.FormatVersion
	}
	drain := old.Drain
	drainBootID := old.DrainBootID
	if exists && old.Drain && old.DrainBootID != "" && cmd.Node.BootID != "" && old.DrainBootID != cmd.Node.BootID {
		// Graceful-shutdown drain is scoped to the shutting-down boot
		// incarnation; clear it once a different boot incarnation registers,
		// including when old.BootID was initially empty.
		drain = false
		drainBootID = ""
	}
	t.Nodes[cmd.Node.ID] = NodeRow{
		ID:             cmd.Node.ID,
		Addr:           addr,
		AZ:             az,
		BootID:         cmd.Node.BootID,
		PrevBootID:     prevBootID,
		RetiredBootIDs: retiredBootIDs,
		Voter:          voter,
		Degraded:       old.Degraded,
		Drain:          drain,
		DrainBootID:    drainBootID,
		Removed:        false,
		Weight:         weight,
		// the set comes from the flags of the process that registers, so a
		// restart without the flag makes the node accept every kind again.
		// the replicas that are on the node at that time stay there.
		ShardKinds:    cmd.Node.ShardKinds,
		FormatVersion: formatVersion,
	}

	if rebooted {
		return nil
	}

	// Backfill PrimaryBootID only when previously empty (for example when nodes
	// register after an init command that omitted BootID). Never overwrite a
	// non-empty PrimaryBootID so primary restarts are detected cleanly.
	for shardID, shard := range t.Shards {
		if shard.Primary == cmd.Node.ID && shard.PrimaryBootID == "" {
			shard.PrimaryBootID = cmd.Node.BootID
			t.Shards[shardID] = shard
		}
	}
	return nil
}

func (t *Table) applyAddEpoch(cmd Command) error {
	if len(cmd.EpochShards) == 0 {
		return fmt.Errorf("%w: epoch must include at least one run shard", ErrInvalidCommand)
	}
	if cmd.LeaderNowMS <= 0 {
		return fmt.Errorf("%w: leader clock timestamp LeaderNowMS must be > 0", ErrInvalidCommand)
	}
	refNowMS := max(cmd.LeaderNowMS, t.MaxLeaderNowMS)
	if cmd.StartMS < refNowMS+MinEpochLeadMS {
		return fmt.Errorf("%w: epoch StartMS %d must be >= leader clock %d + %dms", ErrClockSkewTooHigh, cmd.StartMS, refNowMS, MinEpochLeadMS)
	}
	if len(t.Epochs) > 0 {
		last := t.Epochs[len(t.Epochs)-1]
		if cmd.StartMS <= last.StartMS {
			return fmt.Errorf("%w: epoch StartMS %d must be strictly greater than previous StartMS %d", ErrInvalidCommand, cmd.StartMS, last.StartMS)
		}
	}

	seen := make(map[uint32]bool, len(cmd.EpochShards))
	for _, ws := range cmd.EpochShards {
		if ws.Weight == 0 {
			return fmt.Errorf("%w: shard %d weight must be > 0", ErrInvalidCommand, ws.ShardID)
		}
		if seen[ws.ShardID] {
			return fmt.Errorf("%w: duplicate shard %d in epoch", ErrInvalidCommand, ws.ShardID)
		}
		seen[ws.ShardID] = true

		shard, ok := t.Shards[ws.ShardID]
		if !ok {
			return fmt.Errorf("%w: shard %d", ErrShardNotFound, ws.ShardID)
		}
		if shard.Kind != ShardKindRun {
			return fmt.Errorf("%w: shard %d is %s, expected run shard", ErrInvalidCommand, ws.ShardID, shard.Kind)
		}
		for _, r := range shard.Replicas {
			if node, exists := t.Nodes[r]; exists && (node.Removed || node.Degraded || node.Drain) {
				return fmt.Errorf("%w: shard %d replica %q is removed, degraded, or draining", ErrInvalidCommand, ws.ShardID, r)
			}
		}
	}

	if cmd.LeaderNowMS > t.MaxLeaderNowMS {
		t.MaxLeaderNowMS = cmd.LeaderNowMS
	}

	var nextID uint64 = 1
	if len(t.Epochs) > 0 {
		nextID = t.Epochs[len(t.Epochs)-1].EpochID + 1
	}
	t.Epochs = append(t.Epochs, PlacementEpoch{
		EpochID: nextID,
		StartMS: cmd.StartMS,
		Shards:  slices.Clone(cmd.EpochShards),
	})
	return nil
}

func (t *Table) applyAddShards(cmd Command) error {
	if cmd.Count < 1 {
		return fmt.Errorf("%w: shard count must be >= 1", ErrInvalidCommand)
	}
	rf := t.RF
	if rf < 1 {
		rf = DefaultRF
	}
	kind := cmd.ShardKind
	if kind == 0 {
		kind = ShardKindRun
	}
	switch kind {
	case ShardKindRun, ShardKindIdem:
	case ShardKindKV:
		if cmd.KVPartitionCount < 0 {
			return fmt.Errorf("%w: KVPartitionCount must be >= 0, got %d", ErrInvalidCommand, cmd.KVPartitionCount)
		}
		if cmd.KVPartitionCount > SlotCount {
			return fmt.Errorf("%w: KVPartitionCount %d exceeds maximum %d", ErrInvalidCommand, cmd.KVPartitionCount, SlotCount)
		}
	case ShardKindQueue:
		// Queue topology is fixed once initialized; slots never move.
		if len(t.QueueShardIDs) > 0 {
			return fmt.Errorf("%w: cannot add queue shards once queue topology is initialized", ErrInvalidCommand)
		}
	default:
		return fmt.Errorf("%w: invalid shard kind %d", ErrInvalidCommand, kind)
	}

	var eligible []NodeRow
	if len(cmd.CandidateNodes) > 0 {
		seen := make(map[string]bool, len(cmd.CandidateNodes))
		for _, id := range cmd.CandidateNodes {
			if seen[id] {
				continue
			}
			seen[id] = true
			n, ok := t.Nodes[id]
			if !ok {
				return fmt.Errorf("%w: node %q", ErrNodeNotFound, id)
			}
			if n.Removed || n.Degraded || n.Drain {
				return fmt.Errorf("%w: node %q is not eligible for new shards", ErrInvalidCommand, id)
			}
			if !n.ShardKinds.Accepts(kind) {
				return fmt.Errorf("%w: node %q does not accept %s shards", ErrInvalidCommand, id, kind)
			}
			eligible = append(eligible, n)
		}
		slices.SortFunc(eligible, func(a, b NodeRow) int {
			if a.ID < b.ID {
				return -1
			}
			if a.ID > b.ID {
				return 1
			}
			return 0
		})
	} else {
		eligible = nodesAccepting(t.eligibleNodes(), kind)
	}

	if len(eligible) < rf {
		return fmt.Errorf("%w: need at least %d eligible nodes that accept %s shards for RF=%d, have %d", ErrInvalidCommand, rf, kind, rf, len(eligible))
	}

	primaryCounts := map[string]int{}
	replicaCounts := map[string]int{}
	azCounts := map[string]int{}
	for _, s := range t.Shards {
		if s.Kind != kind {
			continue
		}
		if s.Primary != "" {
			primaryCounts[s.Primary]++
		}
		for _, r := range s.Replicas {
			replicaCounts[r]++
			if n, ok := t.Nodes[r]; ok && n.AZ != "" {
				azCounts[n.AZ]++
			}
		}
	}

	for range cmd.Count {
		replicas := placeReplicas(eligible, rf, primaryCounts, replicaCounts, azCounts)
		id := t.nextShardID()
		if kind == ShardKindQueue && uint64(id) > stqueue.MaxLegacyLeaseShardID {
			return fmt.Errorf("%w: queue shard ID %d exceeds legacy lease token limit (%d)", ErrInvalidCommand, id, stqueue.MaxLegacyLeaseShardID)
		}
		t.Shards[id] = ShardRow{
			ShardID:          id,
			Kind:             kind,
			Nonce:            t.nextNonce(),
			Epoch:            1,
			Term:             1,
			MinCommittedTerm: 0,
			Primary:          replicas[0],
			PrimaryBootID:    t.Nodes[replicas[0]].BootID,
			Replicas:         replicas,
			InSync:           slices.Clone(replicas),
		}
		switch kind {
		case ShardKindRun:
			t.RunShardIDs = append(t.RunShardIDs, id)
		case ShardKindIdem:
			t.IdemShardIDs = append(t.IdemShardIDs, id)
		case ShardKindKV:
			t.KVShardIDs = append(t.KVShardIDs, id)
		case ShardKindQueue:
			t.QueueShardIDs = append(t.QueueShardIDs, id)
		default:
			return fmt.Errorf("%w: invalid shard kind %d", ErrInvalidCommand, kind)
		}
	}
	// Populate the slot table when adding the first slot-routed shards to a
	// cluster that initialized without them; once populated, existing slots
	// remain immutable so keys never move to a different shard.
	if kind == ShardKindIdem && len(t.IdemSlots.shards) == 0 {
		t.IdemSlots = NewEvenSlotTable(t.IdemShardIDs)
	}
	if kind == ShardKindKV && len(t.KVSlots.shards) == 0 && len(t.KVSlotPartitions.shards) == 0 {
		if err := t.initKVPartitions(cmd.KVPartitionCount); err != nil {
			return err
		}
	}
	if kind == ShardKindQueue && len(t.QueueSlots.shards) == 0 && len(t.QueueSlotPartitions.shards) == 0 {
		if err := t.initQueuePartitions(cmd.QueuePartitionCount); err != nil {
			return err
		}
	}
	return nil
}

// IsPrimaryBootCurrent reports whether the shard's current primary has not
// rebooted since taking ownership of the current term.
func (t *Table) IsPrimaryBootCurrent(shardID uint32) bool {
	if t == nil {
		return false
	}
	shard, ok := t.Shards[shardID]
	if !ok {
		return false
	}
	return t.isPrimaryBootCurrentRow(shard)
}

func (t *Table) isPrimaryBootCurrentRow(shard ShardRow) bool {
	if shard.Primary == "" {
		return true
	}
	node, ok := t.Nodes[shard.Primary]
	if !ok {
		return false
	}
	if shard.PrimaryBootID == "" && node.BootID == "" {
		return true
	}
	return node.BootID == shard.PrimaryBootID
}

// ValidateInvariants checks every structural routing-table invariant and
// returns a descriptive error if any invariant is violated.
func (t *Table) ValidateInvariants() error {
	if t == nil {
		return errors.New("table is nil")
	}
	for id, n := range t.Nodes {
		if n.ID != id {
			return fmt.Errorf("node map key %q != NodeRow.ID %q", id, n.ID)
		}
	}
	seenRun := make(map[uint32]bool, len(t.RunShardIDs))
	for _, id := range t.RunShardIDs {
		if seenRun[id] {
			return fmt.Errorf("duplicate run shard ID %d", id)
		}
		seenRun[id] = true
		s, ok := t.Shards[id]
		if !ok || s.Kind != ShardKindRun {
			return fmt.Errorf("run shard ID %d missing or wrong kind", id)
		}
	}
	seenIdem := make(map[uint32]bool, len(t.IdemShardIDs))
	for _, id := range t.IdemShardIDs {
		if seenIdem[id] {
			return fmt.Errorf("duplicate idem shard ID %d", id)
		}
		seenIdem[id] = true
		s, ok := t.Shards[id]
		if !ok || s.Kind != ShardKindIdem {
			return fmt.Errorf("idem shard ID %d missing or wrong kind", id)
		}
	}
	if err := t.IdemSlots.validate(ShardKindIdem, seenIdem); err != nil {
		return err
	}
	seenKV := make(map[uint32]bool, len(t.KVShardIDs))
	for _, id := range t.KVShardIDs {
		if seenKV[id] {
			return fmt.Errorf("duplicate kv shard ID %d", id)
		}
		seenKV[id] = true
		s, ok := t.Shards[id]
		if !ok || s.Kind != ShardKindKV {
			return fmt.Errorf("kv shard ID %d missing or wrong kind", id)
		}
	}
	if err := t.KVSlots.validate(ShardKindKV, seenKV); err != nil {
		return err
	}
	if err := t.validatePartitionInvariants(); err != nil {
		return err
	}
	seenQueue := make(map[uint32]bool, len(t.QueueShardIDs))
	for _, id := range t.QueueShardIDs {
		if seenQueue[id] {
			return fmt.Errorf("duplicate queue shard ID %d", id)
		}
		seenQueue[id] = true
		if uint64(id) > stqueue.MaxLegacyLeaseShardID {
			return fmt.Errorf("queue shard ID %d exceeds legacy lease token limit (%d)", id, stqueue.MaxLegacyLeaseShardID)
		}
		s, ok := t.Shards[id]
		if !ok || s.Kind != ShardKindQueue {
			return fmt.Errorf("queue shard ID %d missing or wrong kind", id)
		}
	}
	if err := t.QueueSlots.validate(ShardKindQueue, seenQueue); err != nil {
		return err
	}
	if len(seenRun)+len(seenIdem)+len(seenKV)+len(seenQueue) != len(t.Shards) {
		return fmt.Errorf("shard index mismatch: run=%d idem=%d kv=%d queue=%d total=%d", len(seenRun), len(seenIdem), len(seenKV), len(seenQueue), len(t.Shards))
	}
	for id, s := range t.Shards {
		if s.ShardID != id {
			return fmt.Errorf("shard map key %d != ShardRow.ShardID %d", id, s.ShardID)
		}
		if s.Epoch < 1 || s.Term < 1 {
			return fmt.Errorf("shard %d invalid epoch=%d term=%d", id, s.Epoch, s.Term)
		}
		if s.MinCommittedTerm > s.Term {
			return fmt.Errorf("shard %d MinCommittedTerm %d > Term %d", id, s.MinCommittedTerm, s.Term)
		}
		if len(s.Replicas) == 0 {
			return fmt.Errorf("shard %d has empty Replicas", id)
		}
		seenRep := make(map[string]bool, len(s.Replicas))
		for _, r := range s.Replicas {
			if seenRep[r] {
				return fmt.Errorf("shard %d duplicate replica %q", id, r)
			}
			seenRep[r] = true
			if _, ok := t.Nodes[r]; !ok {
				return fmt.Errorf("shard %d replica %q missing from Nodes", id, r)
			}
		}
		if len(s.InSync) == 0 {
			return fmt.Errorf("shard %d has empty InSync", id)
		}
		seenISR := make(map[string]bool, len(s.InSync))
		for _, r := range s.InSync {
			if seenISR[r] {
				return fmt.Errorf("shard %d duplicate InSync member %q", id, r)
			}
			seenISR[r] = true
			if !seenRep[r] {
				return fmt.Errorf("shard %d InSync member %q not in Replicas", id, r)
			}
		}
		seenExp := make(map[string]bool, len(s.Expanding))
		for _, r := range s.Expanding {
			if seenExp[r] {
				return fmt.Errorf("shard %d duplicate Expanding member %q", id, r)
			}
			seenExp[r] = true
			if !seenRep[r] {
				return fmt.Errorf("shard %d Expanding member %q not in Replicas", id, r)
			}
			if seenISR[r] {
				return fmt.Errorf("shard %d Expanding member %q already in InSync", id, r)
			}
		}
		if s.Primary != "" {
			if !seenISR[s.Primary] {
				return fmt.Errorf("shard %d primary %q not in InSync", id, s.Primary)
			}
		}
		if s.MinCommittedTerm == s.Term && len(s.PreBarrierInSync) > 0 {
			return fmt.Errorf("shard %d has non-empty PreBarrierInSync after term barrier confirmed", id)
		}
	}
	for i, ep := range t.Epochs {
		if i > 0 {
			prev := t.Epochs[i-1]
			if ep.EpochID <= prev.EpochID || ep.StartMS <= prev.StartMS {
				return fmt.Errorf("non-monotonic epoch %d after %d", ep.EpochID, prev.EpochID)
			}
		}
		seenEp := make(map[uint32]bool, len(ep.Shards))
		for _, ws := range ep.Shards {
			if ws.Weight == 0 || seenEp[ws.ShardID] || !seenRun[ws.ShardID] {
				return fmt.Errorf("epoch %d invalid weighted shard %+v", ep.EpochID, ws)
			}
			seenEp[ws.ShardID] = true
		}
	}
	return nil
}

func (t *Table) applyElectPrimary(cmd Command) error {
	shard, err := t.shardAtEpoch(cmd.ShardID, cmd.ExpectedEpoch)
	if err != nil {
		return err
	}
	if cmd.ExpectedTerm != 0 && shard.Term != cmd.ExpectedTerm {
		return fmt.Errorf("%w: shard %d is at term %d, expected %d", ErrTermStale, cmd.ShardID, shard.Term, cmd.ExpectedTerm)
	}
	if cmd.NodeID == "" {
		return fmt.Errorf("%w: candidate node ID is required", ErrInvalidCommand)
	}
	node, ok := t.Nodes[cmd.NodeID]
	if !ok {
		return fmt.Errorf("%w: node %q", ErrNodeNotFound, cmd.NodeID)
	}
	if node.Removed {
		return fmt.Errorf("%w: node %q is removed", ErrInvalidCommand, cmd.NodeID)
	}
	if cmd.CandidateBootID != "" && node.BootID != "" && cmd.CandidateBootID != node.BootID {
		return fmt.Errorf("%w: candidate %q stale boot ID %q != current %q", ErrInvalidCommand, cmd.NodeID, cmd.CandidateBootID, node.BootID)
	}
	if !slices.Contains(shard.Replicas, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is not a replica of shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	if !cmd.Force {
		if cmd.CandidateTerm < shard.MinCommittedTerm {
			return fmt.Errorf("%w: candidate %q term %d < shard %d min committed term %d",
				ErrStaleCandidateTerm, cmd.NodeID, cmd.CandidateTerm, cmd.ShardID, shard.MinCommittedTerm)
		}
		// CandidateTerm comes from the candidate's report.  no replica writes a
		// WAL record above the term in this shard row.
		if cmd.CandidateTerm > shard.Term {
			return fmt.Errorf("%w: candidate %q term %d > shard %d term %d",
				ErrInvalidCommand, cmd.NodeID, cmd.CandidateTerm, cmd.ShardID, shard.Term)
		}
		// the boot ID ties the election to the process that sent the report.
		// without it, a node that restarted after its report is elected on the
		// report of its old process.
		if cmd.CandidateBootID == "" || cmd.CandidateBootID != node.BootID {
			return fmt.Errorf("%w: candidate %q boot ID %q != current %q", ErrInvalidCommand, cmd.NodeID, cmd.CandidateBootID, node.BootID)
		}

		preBarrierEligible := shard.MinCommittedTerm < shard.Term && slices.Contains(shard.PreBarrierInSync, cmd.NodeID)
		if !slices.Contains(shard.InSync, cmd.NodeID) {
			if !cmd.AuthoritativeRestart || (len(shard.InSync) > 0 && !preBarrierEligible) {
				return fmt.Errorf("%w: node %q is not in sync on shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
			}
		}
	} else if !cmd.AllowDataLoss {
		if !slices.Contains(shard.InSync, cmd.NodeID) && !slices.Contains(shard.PreBarrierInSync, cmd.NodeID) {
			return fmt.Errorf("%w: force elect candidate %q is not in InSync or PreBarrierInSync on shard %d (set AllowDataLoss to override)",
				ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
		}
	}

	var nextInSync []string
	if len(cmd.NewInSync) > 0 {
		if cmd.Force && cmd.AllowDataLoss && (len(cmd.NewInSync) != 1 || cmd.NewInSync[0] != cmd.NodeID) {
			return fmt.Errorf("%w: force elect with AllowDataLoss requires new_in_sync to be empty or [%q] on shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
		}
		if !slices.Contains(cmd.NewInSync, cmd.NodeID) {
			return fmt.Errorf("%w: new_in_sync must include elected primary %q on shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
		}
		seen := make(map[string]bool, len(cmd.NewInSync))
		for _, member := range cmd.NewInSync {
			if member == "" || seen[member] {
				return fmt.Errorf("%w: invalid or duplicate new_in_sync member %q on shard %d", ErrInvalidCommand, member, cmd.ShardID)
			}
			seen[member] = true
			if !slices.Contains(shard.Replicas, member) {
				return fmt.Errorf("%w: new_in_sync member %q is not a replica of shard %d", ErrInvalidCommand, member, cmd.ShardID)
			}
			mNode, exists := t.Nodes[member]
			if !exists {
				return fmt.Errorf("%w: node %q", ErrNodeNotFound, member)
			}
			if mNode.Removed {
				return fmt.Errorf("%w: new_in_sync member %q is removed on shard %d", ErrInvalidCommand, member, cmd.ShardID)
			}
			if !cmd.Force {
				inPriorISR := slices.Contains(shard.InSync, member)
				authSelf := cmd.AuthoritativeRestart && member == cmd.NodeID
				if !inPriorISR && !authSelf {
					return fmt.Errorf("%w: new_in_sync member %q is not in current in_sync on shard %d", ErrInvalidCommand, member, cmd.ShardID)
				}
			} else if !cmd.AllowDataLoss {
				if !slices.Contains(shard.InSync, member) && !slices.Contains(shard.PreBarrierInSync, member) {
					return fmt.Errorf("%w: force elect new_in_sync member %q is not in InSync or PreBarrierInSync on shard %d", ErrInvalidCommand, member, cmd.ShardID)
				}
			}
		}
		nextInSync = slices.Clone(cmd.NewInSync)
	} else {
		nextInSync = []string{cmd.NodeID}
	}

	if cmd.Force && cmd.AllowDataLoss {
		// the operator accepts the loss of the records that the new primary
		// does not have.  without the reset, a primary whose WAL ends below
		// the last confirmed term refuses to open, and a failover before the
		// term barrier can pick an old member that restarted on an empty disk.
		shard.MinCommittedTerm = 0
		shard.PreBarrierInSync = []string{cmd.NodeID}
	} else if shard.MinCommittedTerm == shard.Term || len(shard.PreBarrierInSync) == 0 {
		shard.PreBarrierInSync = slices.Clone(shard.InSync)
	}
	shard.WaitLeaseBeforeOpen = cmd.Force || shard.Primary != ""
	shard.Primary = cmd.NodeID
	shard.PrimaryBootID = node.BootID
	shard.Term++
	shard.Epoch++
	shard.InSync = nextInSync
	shard.Expanding = nil
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applyConfirmTermBarrier(cmd Command) error {
	shard, err := t.shardAtEpoch(cmd.ShardID, cmd.ExpectedEpoch)
	if err != nil {
		return err
	}
	if cmd.Term == 0 {
		return fmt.Errorf("%w: barrier term must be > 0", ErrInvalidCommand)
	}
	if cmd.ExpectedTerm != shard.Term {
		return fmt.Errorf("%w: shard %d is at term %d, expected %d", ErrTermStale, cmd.ShardID, shard.Term, cmd.ExpectedTerm)
	}
	if shard.Term != cmd.Term {
		return fmt.Errorf("%w: shard %d term is %d, not %d", ErrInvalidCommand, cmd.ShardID, shard.Term, cmd.Term)
	}
	if cmd.ProposerNodeID == "" || cmd.ProposerNodeID != shard.Primary {
		return fmt.Errorf("%w: barrier proposer %q is not primary %q of shard %d", ErrNotPrimary, cmd.ProposerNodeID, shard.Primary, cmd.ShardID)
	}
	if cmd.NodeID != "" && cmd.NodeID != shard.Primary {
		return fmt.Errorf("%w: node %q is not primary %q of shard %d", ErrInvalidCommand, cmd.NodeID, shard.Primary, cmd.ShardID)
	}
	pNode, ok := t.Nodes[shard.Primary]
	if !ok || pNode.Removed {
		return fmt.Errorf("%w: primary %q is removed on shard %d", ErrInvalidCommand, shard.Primary, cmd.ShardID)
	}
	if cmd.ProposerBootID == "" || shard.PrimaryBootID == "" || cmd.ProposerBootID != shard.PrimaryBootID {
		return fmt.Errorf("%w: primary %q boot ID %q != current primary boot %q", ErrNotPrimary, shard.Primary, cmd.ProposerBootID, shard.PrimaryBootID)
	}
	if !t.isPrimaryBootCurrentRow(shard) {
		return fmt.Errorf("%w: primary %q rebooted on shard %d and cannot confirm term %d barrier", ErrInvalidCommand, shard.Primary, cmd.ShardID, cmd.Term)
	}
	if shard.MinCommittedTerm < cmd.Term {
		shard.MinCommittedTerm = cmd.Term
	}
	shard.PreBarrierInSync = nil
	shard.WaitLeaseBeforeOpen = false
	shard.Epoch++
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applyTransferPrimary(cmd Command) error {
	// the term and primary checks come before the epoch check.  a copy of this
	// command that arrives after this transfer or after an election then
	// returns ErrTermStale, which tells the old primary that the shard row
	// already has a new term.
	shard, ok := t.Shards[cmd.ShardID]
	if !ok {
		return fmt.Errorf("%w: shard %d", ErrShardNotFound, cmd.ShardID)
	}
	if cmd.ExpectedTerm != shard.Term {
		return fmt.Errorf("%w: shard %d is at term %d, expected %d", ErrTermStale, cmd.ShardID, shard.Term, cmd.ExpectedTerm)
	}
	if cmd.FromNode == "" || cmd.ToNode == "" || cmd.FromNode == cmd.ToNode {
		return fmt.Errorf("%w: invalid transfer %q -> %q", ErrInvalidCommand, cmd.FromNode, cmd.ToNode)
	}
	if shard.Primary != cmd.FromNode {
		return fmt.Errorf("%w: shard %d primary is %q, not %q", ErrInvalidCommand, cmd.ShardID, shard.Primary, cmd.FromNode)
	}
	if _, err := t.shardAtEpoch(cmd.ShardID, cmd.ExpectedEpoch); err != nil {
		return err
	}
	if cmd.ProposerNodeID == "" || cmd.ProposerNodeID != shard.Primary {
		return fmt.Errorf("%w: transfer proposer %q is not primary %q", ErrNotPrimary, cmd.ProposerNodeID, shard.Primary)
	}
	if cmd.ProposerBootID == "" || shard.PrimaryBootID == "" || cmd.ProposerBootID != shard.PrimaryBootID {
		return fmt.Errorf("%w: transfer proposer boot %q != primary boot %q", ErrNotPrimary, cmd.ProposerBootID, shard.PrimaryBootID)
	}
	if !t.isPrimaryBootCurrentRow(shard) {
		return fmt.Errorf("%w: primary %q rebooted on shard %d", ErrNotPrimary, cmd.FromNode, cmd.ShardID)
	}
	if pNode, exists := t.Nodes[shard.Primary]; !exists || pNode.Removed {
		return fmt.Errorf("%w: primary %q is removed on shard %d", ErrNotPrimary, shard.Primary, cmd.ShardID)
	}
	if shard.MinCommittedTerm != shard.Term {
		return fmt.Errorf("%w: shard %d term %d barrier not yet confirmed (min_committed_term=%d)",
			ErrInvalidCommand, cmd.ShardID, shard.Term, shard.MinCommittedTerm)
	}
	toNode, ok := t.Nodes[cmd.ToNode]
	if !ok {
		return fmt.Errorf("%w: node %q", ErrNodeNotFound, cmd.ToNode)
	}
	if toNode.Removed || toNode.Degraded || toNode.Drain {
		return fmt.Errorf("%w: target %q is removed, degraded, or draining", ErrInvalidCommand, cmd.ToNode)
	}
	if !toNode.ShardKinds.Accepts(shard.Kind) {
		return fmt.Errorf("%w: target %q does not accept %s shards", ErrInvalidCommand, cmd.ToNode, shard.Kind)
	}
	if !slices.Contains(shard.InSync, cmd.ToNode) {
		return fmt.Errorf("%w: target %q is not in sync on shard %d", ErrInvalidCommand, cmd.ToNode, cmd.ShardID)
	}
	if cmd.CandidateBootID == "" || toNode.BootID == "" || cmd.CandidateBootID != toNode.BootID {
		return fmt.Errorf("%w: target %q boot ID %q != current %q", ErrInvalidCommand, cmd.ToNode, cmd.CandidateBootID, toNode.BootID)
	}
	// Transferring leadership keeps FromNode in InSync so replication factor
	// does not dip during planned handoffs.
	if shard.MinCommittedTerm == shard.Term || len(shard.PreBarrierInSync) == 0 {
		shard.PreBarrierInSync = slices.Clone(shard.InSync)
	}
	shard.Primary = cmd.ToNode
	shard.PrimaryBootID = toNode.BootID
	shard.WaitLeaseBeforeOpen = false
	shard.Expanding = nil
	shard.Term++
	shard.Epoch++
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applyShrinkInSync(cmd Command) error {
	shard, err := t.shardAtEpoch(cmd.ShardID, cmd.ExpectedEpoch)
	if err != nil {
		return err
	}
	if !cmd.Force {
		if cmd.ExpectedTerm != shard.Term {
			return fmt.Errorf("%w: shard %d is at term %d, expected %d", ErrTermStale, cmd.ShardID, shard.Term, cmd.ExpectedTerm)
		}
		if cmd.ProposerNodeID == "" || cmd.ProposerNodeID != shard.Primary {
			return fmt.Errorf("%w: shrink proposer %q is not primary %q on shard %d", ErrNotPrimary, cmd.ProposerNodeID, shard.Primary, cmd.ShardID)
		}
		if !t.isPrimaryBootCurrentRow(shard) {
			return fmt.Errorf("%w: shrink proposer %q rebooted on shard %d", ErrNotPrimary, cmd.ProposerNodeID, cmd.ShardID)
		}
		if cmd.ProposerBootID == "" || shard.PrimaryBootID == "" || cmd.ProposerBootID != shard.PrimaryBootID {
			return fmt.Errorf("%w: shrink proposer boot %q != primary boot %q", ErrNotPrimary, cmd.ProposerBootID, shard.PrimaryBootID)
		}
		if pNode, exists := t.Nodes[shard.Primary]; !exists || pNode.Removed {
			return fmt.Errorf("%w: shrink proposer %q is removed on shard %d", ErrNotPrimary, shard.Primary, cmd.ShardID)
		}
	} else if cmd.ExpectedTerm != 0 && shard.Term != cmd.ExpectedTerm {
		return fmt.Errorf("%w: shard %d is at term %d, expected %d", ErrTermStale, cmd.ShardID, shard.Term, cmd.ExpectedTerm)
	}
	if cmd.NodeID == shard.Primary {
		return fmt.Errorf("%w: cannot shrink primary %q from shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	if !slices.Contains(shard.InSync, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is not in sync on shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	if len(shard.InSync) <= 1 {
		return fmt.Errorf("%w: cannot remove last in-sync replica %q from shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	shard.InSync = withoutString(shard.InSync, cmd.NodeID)
	shard.Expanding = withoutString(shard.Expanding, cmd.NodeID)
	shard.Epoch++
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applyBeginExpand(cmd Command) error {
	shard, err := t.shardAtEpoch(cmd.ShardID, cmd.ExpectedEpoch)
	if err != nil {
		return err
	}
	if cmd.ExpectedTerm != shard.Term {
		return fmt.Errorf("%w: shard %d is at term %d, expected %d", ErrTermStale, cmd.ShardID, shard.Term, cmd.ExpectedTerm)
	}
	if cmd.ProposerNodeID == "" || cmd.ProposerNodeID != shard.Primary {
		return fmt.Errorf("%w: begin_expand proposer %q is not primary %q on shard %d", ErrNotPrimary, cmd.ProposerNodeID, shard.Primary, cmd.ShardID)
	}
	if !t.isPrimaryBootCurrentRow(shard) {
		return fmt.Errorf("%w: begin_expand proposer %q rebooted on shard %d", ErrNotPrimary, cmd.ProposerNodeID, cmd.ShardID)
	}
	if cmd.ProposerBootID == "" || shard.PrimaryBootID == "" || cmd.ProposerBootID != shard.PrimaryBootID {
		return fmt.Errorf("%w: begin_expand proposer boot %q != primary boot %q", ErrNotPrimary, cmd.ProposerBootID, shard.PrimaryBootID)
	}
	if pNode, exists := t.Nodes[shard.Primary]; !exists || pNode.Removed {
		return fmt.Errorf("%w: begin_expand proposer %q is removed on shard %d", ErrNotPrimary, shard.Primary, cmd.ShardID)
	}
	if shard.MinCommittedTerm != shard.Term {
		return fmt.Errorf("%w: shard %d term %d barrier not yet confirmed (min_committed_term=%d)",
			ErrInvalidCommand, cmd.ShardID, shard.Term, shard.MinCommittedTerm)
	}
	node, ok := t.Nodes[cmd.NodeID]
	if !ok {
		return fmt.Errorf("%w: node %q", ErrNodeNotFound, cmd.NodeID)
	}
	if node.Removed || node.Degraded || node.Drain {
		return fmt.Errorf("%w: node %q is removed, degraded, or draining", ErrInvalidCommand, cmd.NodeID)
	}
	if cmd.CandidateBootID == "" || node.BootID == "" || cmd.CandidateBootID != node.BootID {
		return fmt.Errorf("%w: begin_expand target %q boot ID %q != current %q", ErrInvalidCommand, cmd.NodeID, cmd.CandidateBootID, node.BootID)
	}
	if !slices.Contains(shard.Replicas, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is not a replica of shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	if slices.Contains(shard.InSync, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is already in sync on shard %d", ErrAlreadyExists, cmd.NodeID, cmd.ShardID)
	}
	if slices.Contains(shard.Expanding, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is already expanding on shard %d", ErrAlreadyExists, cmd.NodeID, cmd.ShardID)
	}
	shard.Expanding = append(shard.Expanding, cmd.NodeID)
	shard.Epoch++
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applyAbortExpand(cmd Command) error {
	shard, err := t.shardAtEpoch(cmd.ShardID, cmd.ExpectedEpoch)
	if err != nil {
		return err
	}
	if cmd.ExpectedTerm != shard.Term {
		return fmt.Errorf("%w: shard %d is at term %d, expected %d", ErrTermStale, cmd.ShardID, shard.Term, cmd.ExpectedTerm)
	}
	if cmd.ProposerNodeID == "" || cmd.ProposerNodeID != shard.Primary {
		return fmt.Errorf("%w: abort_expand proposer %q is not primary %q on shard %d", ErrNotPrimary, cmd.ProposerNodeID, shard.Primary, cmd.ShardID)
	}
	if !t.isPrimaryBootCurrentRow(shard) {
		return fmt.Errorf("%w: abort_expand proposer %q rebooted on shard %d", ErrNotPrimary, cmd.ProposerNodeID, cmd.ShardID)
	}
	if cmd.ProposerBootID == "" || shard.PrimaryBootID == "" || cmd.ProposerBootID != shard.PrimaryBootID {
		return fmt.Errorf("%w: abort_expand proposer boot %q != primary boot %q", ErrNotPrimary, cmd.ProposerBootID, shard.PrimaryBootID)
	}
	if pNode, exists := t.Nodes[shard.Primary]; !exists || pNode.Removed {
		return fmt.Errorf("%w: abort_expand proposer %q is removed on shard %d", ErrNotPrimary, shard.Primary, cmd.ShardID)
	}
	if !slices.Contains(shard.Expanding, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is not expanding on shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	shard.Expanding = withoutString(shard.Expanding, cmd.NodeID)
	shard.Epoch++
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applyExpandInSync(cmd Command) error {
	shard, err := t.shardAtEpoch(cmd.ShardID, cmd.ExpectedEpoch)
	if err != nil {
		return err
	}
	if cmd.ExpectedTerm != shard.Term {
		return fmt.Errorf("%w: shard %d is at term %d, expected %d", ErrTermStale, cmd.ShardID, shard.Term, cmd.ExpectedTerm)
	}
	if cmd.ProposerNodeID == "" || cmd.ProposerNodeID != shard.Primary {
		return fmt.Errorf("%w: expand proposer %q is not primary %q on shard %d", ErrNotPrimary, cmd.ProposerNodeID, shard.Primary, cmd.ShardID)
	}
	if !t.isPrimaryBootCurrentRow(shard) {
		return fmt.Errorf("%w: expand proposer %q rebooted on shard %d", ErrNotPrimary, cmd.ProposerNodeID, cmd.ShardID)
	}
	if cmd.ProposerBootID == "" || shard.PrimaryBootID == "" || cmd.ProposerBootID != shard.PrimaryBootID {
		return fmt.Errorf("%w: expand proposer boot %q != primary boot %q", ErrNotPrimary, cmd.ProposerBootID, shard.PrimaryBootID)
	}
	if pNode, exists := t.Nodes[shard.Primary]; !exists || pNode.Removed {
		return fmt.Errorf("%w: expand proposer %q is removed on shard %d", ErrNotPrimary, shard.Primary, cmd.ShardID)
	}
	if shard.MinCommittedTerm != shard.Term {
		return fmt.Errorf("%w: shard %d term %d barrier not yet confirmed (min_committed_term=%d)",
			ErrInvalidCommand, cmd.ShardID, shard.Term, shard.MinCommittedTerm)
	}
	node, ok := t.Nodes[cmd.NodeID]
	if !ok {
		return fmt.Errorf("%w: node %q", ErrNodeNotFound, cmd.NodeID)
	}
	if node.Removed || node.Degraded || node.Drain {
		return fmt.Errorf("%w: node %q is removed, degraded, or draining", ErrInvalidCommand, cmd.NodeID)
	}
	if cmd.CandidateBootID == "" || node.BootID == "" || cmd.CandidateBootID != node.BootID {
		return fmt.Errorf("%w: expand target %q boot ID %q != current %q", ErrInvalidCommand, cmd.NodeID, cmd.CandidateBootID, node.BootID)
	}
	if !slices.Contains(shard.Replicas, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is not a replica of shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	if slices.Contains(shard.InSync, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is already in sync on shard %d", ErrAlreadyExists, cmd.NodeID, cmd.ShardID)
	}
	if !slices.Contains(shard.Expanding, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is not in expanding set of shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	shard.Expanding = withoutString(shard.Expanding, cmd.NodeID)
	shard.InSync = append(shard.InSync, cmd.NodeID)
	shard.Epoch++
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applyAddReplica(cmd Command) error {
	shard, err := t.shardAtEpoch(cmd.ShardID, cmd.ExpectedEpoch)
	if err != nil {
		return err
	}
	node, ok := t.Nodes[cmd.NodeID]
	if !ok {
		return fmt.Errorf("%w: node %q", ErrNodeNotFound, cmd.NodeID)
	}
	if node.Removed || node.Degraded || node.Drain {
		return fmt.Errorf("%w: node %q is removed, degraded, or draining", ErrInvalidCommand, cmd.NodeID)
	}
	if !node.ShardKinds.Accepts(shard.Kind) {
		return fmt.Errorf("%w: node %q does not accept %s shards", ErrInvalidCommand, cmd.NodeID, shard.Kind)
	}
	if slices.Contains(shard.Replicas, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is already a replica of shard %d", ErrAlreadyExists, cmd.NodeID, cmd.ShardID)
	}
	if t.RF > 0 && len(shard.Replicas) >= t.RF+1 {
		return fmt.Errorf("%w: shard %d already at temporary RF+1 replica limit (%d)", ErrInvalidCommand, cmd.ShardID, t.RF+1)
	}
	shard.Replicas = append(shard.Replicas, cmd.NodeID)
	shard.Epoch++
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applyRemoveReplica(cmd Command) error {
	shard, err := t.shardAtEpoch(cmd.ShardID, cmd.ExpectedEpoch)
	if err != nil {
		return err
	}
	if !slices.Contains(shard.Replicas, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is not a replica of shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	if cmd.NodeID == shard.Primary {
		return fmt.Errorf("%w: cannot remove primary %q from shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	if slices.Contains(shard.InSync, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is still in sync on shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	if len(shard.Replicas) <= 1 {
		return fmt.Errorf("%w: cannot remove last replica %q from shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	shard.Replicas = withoutString(shard.Replicas, cmd.NodeID)
	shard.Expanding = withoutString(shard.Expanding, cmd.NodeID)
	shard.Epoch++
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applySetNodeDegraded(cmd Command) error {
	node, ok := t.Nodes[cmd.NodeID]
	if !ok {
		return fmt.Errorf("%w: node %q", ErrNodeNotFound, cmd.NodeID)
	}
	if cmd.Degraded == nil && cmd.Drain == nil {
		return fmt.Errorf("%w: at least one of Degraded or Drain must be specified", ErrInvalidCommand)
	}
	if cmd.Drain != nil && *cmd.Drain && cmd.DrainBootID != "" && node.BootID != "" && cmd.DrainBootID != node.BootID {
		return fmt.Errorf("%w: node %q drain boot ID %q != current boot ID %q",
			ErrInvalidCommand, cmd.NodeID, cmd.DrainBootID, node.BootID)
	}
	if cmd.Degraded != nil && *cmd.Degraded && cmd.RequireReplacementCapacity && !node.Degraded {
		if !t.canAutoQuarantineNode(cmd.NodeID, nil) {
			return fmt.Errorf("%w: marking node %q degraded violates pool replacement capacity", ErrInvalidCommand, cmd.NodeID)
		}
	}
	if cmd.Degraded != nil {
		node.Degraded = *cmd.Degraded
	}
	if cmd.Drain != nil {
		if *cmd.Drain {
			// Preserve an existing operator permanent drain (Drain=true,
			// DrainBootID="") against a racing boot-scoped shutdown drain;
			// an operator drain (DrainBootID=="") upgrades a boot-scoped
			// drain to permanent.
			if !(node.Drain && node.DrainBootID == "" && cmd.DrainBootID != "") {
				node.DrainBootID = cmd.DrainBootID
			}
			node.Drain = true
		} else {
			node.Drain = false
			node.DrainBootID = ""
		}
	}
	t.Nodes[cmd.NodeID] = node
	return nil
}

func (t *Table) applyRemoveNode(cmd Command) error {
	node, ok := t.Nodes[cmd.NodeID]
	if !ok {
		return fmt.Errorf("%w: node %q", ErrNodeNotFound, cmd.NodeID)
	}
	if !cmd.Force {
		for _, s := range t.Shards {
			if slices.Contains(s.Replicas, cmd.NodeID) {
				return fmt.Errorf("%w: node %q still owns shard %d", ErrInvalidCommand, cmd.NodeID, s.ShardID)
			}
		}
	}
	node.Removed = true
	t.Nodes[cmd.NodeID] = node
	return nil
}

func (t *Table) applySetMinFormatVersion(cmd Command) error {
	if cmd.MinFormatVersion == 0 {
		return fmt.Errorf("%w: MinFormatVersion must be > 0", ErrInvalidCommand)
	}
	if cmd.MinFormatVersion < t.MinFormatVersion {
		return fmt.Errorf("%w: cannot lower MinFormatVersion from %d to %d",
			ErrInvalidCommand, t.MinFormatVersion, cmd.MinFormatVersion)
	}
	ids := make([]string, 0, len(t.Nodes))
	for id, n := range t.Nodes {
		if n.Removed {
			continue
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		n := t.Nodes[id]
		if n.FormatVersion < cmd.MinFormatVersion {
			return fmt.Errorf("%w: active node %q format version %d is below requested minimum %d",
				ErrIncompatibleFormat, n.ID, n.FormatVersion, cmd.MinFormatVersion)
		}
	}
	t.MinFormatVersion = cmd.MinFormatVersion
	return nil
}

func (t *Table) shardAtEpoch(shardID uint32, expectedEpoch uint64) (ShardRow, error) {
	shard, ok := t.Shards[shardID]
	if !ok {
		return ShardRow{}, fmt.Errorf("%w: shard %d", ErrShardNotFound, shardID)
	}
	if shard.Epoch != expectedEpoch {
		return ShardRow{}, fmt.Errorf("%w: shard %d is at epoch %d, expected %d", ErrEpochMismatch, shardID, shard.Epoch, expectedEpoch)
	}
	return shard, nil
}

func (t *Table) validatePartitionInvariants() error {
	hasKVSlotPartitions := len(t.KVSlotPartitions.shards) > 0
	if hasKVSlotPartitions {
		if len(t.KVShardIDs) == 0 {
			return fmt.Errorf("kv slot partitions table has %d slots but there are no kv shards", len(t.KVSlotPartitions.shards))
		}
		if len(t.KVSlotPartitions.shards) != SlotCount {
			return fmt.Errorf("kv slot partitions table has %d slots, expected %d", len(t.KVSlotPartitions.shards), SlotCount)
		}
	}
	hasQueueSlotPartitions := len(t.QueueSlotPartitions.shards) > 0
	if hasQueueSlotPartitions {
		if len(t.QueueShardIDs) == 0 {
			return fmt.Errorf("queue slot partitions table has %d slots but there are no queue shards", len(t.QueueSlotPartitions.shards))
		}
		if len(t.QueueSlotPartitions.shards) != SlotCount {
			return fmt.Errorf("queue slot partitions table has %d slots, expected %d", len(t.QueueSlotPartitions.shards), SlotCount)
		}
	}
	hasKVPartitions := false
	for id, p := range t.Partitions {
		if id != p.PartitionID {
			return fmt.Errorf("partition map key %d != PartitionRow.PartitionID %d", id, p.PartitionID)
		}
		if !p.PartitionID.Valid() {
			return fmt.Errorf("partition has invalid PartitionID 0")
		}
		if (p.Kind == ShardKindKV || p.Kind == ShardKindQueue) && uint64(p.PartitionID) > math.MaxUint32 {
			return fmt.Errorf("partition %d (%s) exceeds uint32 wire bound", id, p.Kind)
		}
		if !p.OwnershipEpoch.Valid() {
			return fmt.Errorf("partition %d has invalid OwnershipEpoch 0", id)
		}
		owner, ok := t.Shards[p.OwnerGroupID]
		if !ok || owner.Kind != p.Kind {
			return fmt.Errorf("partition %d owner group %d missing or wrong kind %s", id, p.OwnerGroupID, p.Kind)
		}
		if p.Kind == ShardKindKV {
			hasKVPartitions = true
		}
		if p.Migration == nil {
			if !p.OwnerActivated {
				return fmt.Errorf("partition %d is unactivated without an active migration", id)
			}
			continue
		}
		m := p.Migration
		if m.TargetGen < 1 {
			return fmt.Errorf("partition %d migration has invalid TargetGen %d", id, m.TargetGen)
		}
		if m.TargetGen > t.NextTargetGen {
			return fmt.Errorf("partition %d migration TargetGen %d exceeds table NextTargetGen %d", id, m.TargetGen, t.NextTargetGen)
		}
		if m.SnapSeq > m.FrozenAtSeq {
			return fmt.Errorf("partition %d migration snap_seq %d exceeds frozen_at_seq %d", id, m.SnapSeq, m.FrozenAtSeq)
		}
		src, ok := t.Shards[m.SrcGroupID]
		if !ok || src.Kind != p.Kind {
			return fmt.Errorf("partition %d migration src group %d missing or wrong kind %s", id, m.SrcGroupID, p.Kind)
		}
		if m.TargetGroupID != 0 {
			tgt, ok := t.Shards[m.TargetGroupID]
			if !ok || tgt.Kind != p.Kind {
				return fmt.Errorf("partition %d migration target group %d missing or wrong kind %s", id, m.TargetGroupID, p.Kind)
			}
			if m.TargetGroupID == m.SrcGroupID {
				return fmt.Errorf("partition %d migration target group %d equals src group", id, m.TargetGroupID)
			}
		}
		if m.Aborting {
			if m.TargetGroupID != 0 {
				return fmt.Errorf("partition %d aborting migration has non-zero target group %d", id, m.TargetGroupID)
			}
			if !m.FreezeSent {
				return fmt.Errorf("partition %d aborting migration must have FreezeSent=true", id)
			}
			if p.OwnerGroupID != m.SrcGroupID {
				return fmt.Errorf("partition %d aborting migration owner %d != src %d", id, p.OwnerGroupID, m.SrcGroupID)
			}
			if !p.OwnerActivated {
				return fmt.Errorf("partition %d aborting migration must have OwnerActivated=true", id)
			}
		} else {
			if m.TargetGroupID == 0 {
				return fmt.Errorf("partition %d non-aborting migration has zero target group", id)
			}
			if p.OwnerGroupID != m.SrcGroupID && p.OwnerGroupID != m.TargetGroupID {
				return fmt.Errorf("partition %d migration owner %d is neither src %d nor target %d", id, p.OwnerGroupID, m.SrcGroupID, m.TargetGroupID)
			}
			if !p.OwnerActivated && p.OwnerGroupID != m.TargetGroupID {
				return fmt.Errorf("partition %d unactivated owner %d != migration target %d", id, p.OwnerGroupID, m.TargetGroupID)
			}
			if p.OwnerGroupID == m.TargetGroupID && !m.FreezeSent {
				return fmt.Errorf("partition %d published to target %d without FreezeSent", id, m.TargetGroupID)
			}
		}
	}
	if hasKVPartitions && !hasKVSlotPartitions {
		return fmt.Errorf("table has kv partitions but kv_slot_partitions is empty")
	}
	if hasKVSlotPartitions {
		if len(t.KVSlots.shards) != SlotCount {
			return fmt.Errorf("kv slot table has %d slots, expected %d", len(t.KVSlots.shards), SlotCount)
		}
		for slot, pidRaw := range t.KVSlotPartitions.shards {
			pid := partition.PartitionID(pidRaw)
			p, ok := t.Partitions[pid]
			if !ok || p.Kind != ShardKindKV {
				return fmt.Errorf("kv slot %d points at partition %d, which is missing or not a kv partition", slot, pid)
			}
			if t.KVSlots.shards[slot] != p.OwnerGroupID {
				return fmt.Errorf("kv slot %d points at shard %d, expected partition %d owner %d", slot, t.KVSlots.shards[slot], pid, p.OwnerGroupID)
			}
		}
	}
	if hasQueueSlotPartitions {
		if len(t.QueueSlots.shards) != SlotCount {
			return fmt.Errorf("queue slot table has %d slots, expected %d", len(t.QueueSlots.shards), SlotCount)
		}
		for slot, pidRaw := range t.QueueSlotPartitions.shards {
			pid := partition.PartitionID(pidRaw)
			p, ok := t.Partitions[pid]
			if !ok || p.Kind != ShardKindQueue {
				return fmt.Errorf("queue slot %d points at partition %d, which is missing or not a queue partition", slot, pid)
			}
			if t.QueueSlots.shards[slot] != p.OwnerGroupID {
				return fmt.Errorf("queue slot %d points at shard %d, expected partition %d owner %d", slot, t.QueueSlots.shards[slot], pid, p.OwnerGroupID)
			}
		}
	}
	return nil
}

func (t *Table) initKVPartitions(requestedCount int) error {
	if len(t.KVShardIDs) == 0 {
		t.KVSlots = SlotTable{}
		t.KVSlotPartitions = SlotTable{}
		return nil
	}
	if requestedCount < 0 {
		return fmt.Errorf("%w: KVPartitionCount must be >= 0, got %d", ErrInvalidCommand, requestedCount)
	}
	count := requestedCount
	if count == 0 {
		count = min(max(DefaultKVPartitionCount, len(t.KVShardIDs)), SlotCount)
	}
	if count > SlotCount {
		return fmt.Errorf("%w: KVPartitionCount %d exceeds maximum %d", ErrInvalidCommand, count, SlotCount)
	}
	groups := slices.Clone(t.KVShardIDs)
	slices.Sort(groups)

	var maxExisting partition.PartitionID
	for id := range t.Partitions {
		if id > maxExisting {
			maxExisting = id
		}
	}
	if uint64(maxExisting) > math.MaxUint32-uint64(count) {
		return fmt.Errorf("%w: kv partition ID range (%d+%d) exceeds uint32 bound", ErrInvalidCommand, maxExisting, count)
	}

	partIDs := make([]uint32, count)
	if t.Partitions == nil {
		t.Partitions = make(map[partition.PartitionID]PartitionRow, count)
	}
	for i := range count {
		pid := partition.PartitionID(uint64(maxExisting) + uint64(i) + 1)
		if _, exists := t.Partitions[pid]; exists {
			return fmt.Errorf("%w: partition ID %d already exists", ErrAlreadyExists, pid)
		}
		partIDs[i] = uint32(pid)
		ownerGroup := groups[i*len(groups)/count]
		t.Partitions[pid] = PartitionRow{
			PartitionID:    pid,
			Kind:           ShardKindKV,
			OwnerGroupID:   ownerGroup,
			OwnershipEpoch: 1,
			OwnerActivated: true,
		}
	}
	t.KVSlotPartitions = NewEvenSlotTable(partIDs)
	t.KVSlots = t.KVSlotPartitions.mapSlots(func(pid uint32) uint32 {
		return t.Partitions[partition.PartitionID(pid)].OwnerGroupID
	})
	return nil
}

func (t *Table) initQueuePartitions(requestedCount int) error {
	if len(t.QueueShardIDs) == 0 {
		t.QueueSlots = SlotTable{}
		t.QueueSlotPartitions = SlotTable{}
		return nil
	}
	if requestedCount < 0 {
		return fmt.Errorf("%w: QueuePartitionCount must be >= 0, got %d", ErrInvalidCommand, requestedCount)
	}
	count := requestedCount
	if count == 0 {
		// Default to one movable logical partition per queue shard so every
		// initialized queue shard is movable without exploding per-shard
		// partition count on single-shard clusters.
		count = len(t.QueueShardIDs)
	}
	if count > SlotCount {
		return fmt.Errorf("%w: QueuePartitionCount %d exceeds maximum %d", ErrInvalidCommand, count, SlotCount)
	}
	if count < len(t.QueueShardIDs) {
		return fmt.Errorf("%w: QueuePartitionCount (%d) must be >= NumQueueShards (%d)", ErrInvalidCommand, count, len(t.QueueShardIDs))
	}
	groups := slices.Clone(t.QueueShardIDs)
	slices.Sort(groups)

	var maxExisting partition.PartitionID
	for id := range t.Partitions {
		if id > maxExisting {
			maxExisting = id
		}
	}
	if uint64(maxExisting) > math.MaxUint32-uint64(count) {
		return fmt.Errorf("%w: queue partition ID range (%d+%d) exceeds uint32 bound", ErrInvalidCommand, maxExisting, count)
	}
	if t.Partitions == nil {
		t.Partitions = make(map[partition.PartitionID]PartitionRow, count)
	}
	partIDs := make([]uint32, count)
	for i := range count {
		pid := partition.PartitionID(uint64(maxExisting) + uint64(i) + 1)
		if _, exists := t.Partitions[pid]; exists {
			return fmt.Errorf("%w: partition ID %d already exists", ErrAlreadyExists, pid)
		}
		partIDs[i] = uint32(pid)
		ownerGroup := groups[i*len(groups)/count]
		t.Partitions[pid] = PartitionRow{
			PartitionID:    pid,
			Kind:           ShardKindQueue,
			OwnerGroupID:   ownerGroup,
			OwnershipEpoch: 1,
			OwnerActivated: true,
		}
	}
	t.QueueSlotPartitions = NewEvenSlotTable(partIDs)
	t.QueueSlots = t.QueueSlotPartitions.mapSlots(func(pid uint32) uint32 {
		return t.Partitions[partition.PartitionID(pid)].OwnerGroupID
	})
	return nil
}

func (t *Table) syncKVSlotsForPartition(pid partition.PartitionID, ownerGroupID uint32) {
	if uint64(pid) > math.MaxUint32 {
		return
	}
	t.KVSlots.setSlotsMatching(t.KVSlotPartitions, uint32(pid), ownerGroupID)
}

func (t *Table) syncQueueSlotsForPartition(pid partition.PartitionID, ownerGroupID uint32) {
	if uint64(pid) > math.MaxUint32 || len(t.QueueSlotPartitions.shards) == 0 {
		return
	}
	t.QueueSlots.setSlotsMatching(t.QueueSlotPartitions, uint32(pid), ownerGroupID)
}

func (t *Table) partitionAtEpoch(pid partition.PartitionID, expectedEpoch partition.OwnershipEpoch) (PartitionRow, error) {
	if !pid.Valid() {
		return PartitionRow{}, fmt.Errorf("%w: partition ID must be > 0", ErrInvalidCommand)
	}
	if !expectedEpoch.Valid() {
		return PartitionRow{}, fmt.Errorf("%w (%w): expected ownership epoch must be > 0",
			ErrEpochMismatch, partition.ErrInvalidOwnershipEpoch)
	}
	row, ok := t.Partitions[pid]
	if !ok {
		return PartitionRow{}, fmt.Errorf("%w: partition %d", ErrPartitionNotFound, pid)
	}
	if row.OwnershipEpoch != expectedEpoch {
		return PartitionRow{}, fmt.Errorf("%w (%w): partition %d is at ownership epoch %d, expected %d",
			ErrEpochMismatch, partition.ValidateOwner(expectedEpoch, row.OwnershipEpoch), pid, row.OwnershipEpoch, expectedEpoch)
	}
	return row, nil
}

func (t *Table) nextTargetGen() (uint64, error) {
	if t.NextTargetGen == math.MaxUint64 {
		return 0, fmt.Errorf("%w: target gen overflow", ErrInvalidCommand)
	}
	t.NextTargetGen++
	return t.NextTargetGen, nil
}

// applyPartitionStartMigration implements Step 1a (StartMigration in ClusterPartitionMove.tla).
func (t *Table) applyPartitionStartMigration(cmd Command) error {
	row, err := t.partitionAtEpoch(cmd.PartitionID, cmd.ExpectedOwnershipEpoch)
	if err != nil {
		return err
	}
	if row.Migration != nil {
		return fmt.Errorf("%w: partition %d already has an active migration", ErrInvalidCommand, cmd.PartitionID)
	}
	if !row.OwnerActivated {
		return fmt.Errorf("%w: partition %d owner %d is not yet activated", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID)
	}
	// Guarantee epoch headroom for both PublishOwner (+1) and RecoverDeadDest (+1)
	// so a started migration can never wedge on uint64 overflow.
	if row.OwnershipEpoch > math.MaxUint64-2 {
		return fmt.Errorf("%w: partition %d ownership epoch %d lacks headroom for migration", ErrInvalidCommand, cmd.PartitionID, row.OwnershipEpoch)
	}
	if cmd.TargetGroupID == 0 {
		return fmt.Errorf("%w: target group ID is required", ErrInvalidCommand)
	}
	if cmd.TargetGroupID == row.OwnerGroupID {
		return fmt.Errorf("%w: partition %d target group %d equals current owner", ErrInvalidCommand, cmd.PartitionID, cmd.TargetGroupID)
	}
	target, ok := t.Shards[cmd.TargetGroupID]
	if !ok {
		return fmt.Errorf("%w: target group %d", ErrShardNotFound, cmd.TargetGroupID)
	}
	if target.Kind != row.Kind {
		return fmt.Errorf("%w: target group %d is %s, expected %s", ErrInvalidCommand, cmd.TargetGroupID, target.Kind, row.Kind)
	}
	nextGen, err := t.nextTargetGen()
	if err != nil {
		return err
	}
	row.Migration = &PartitionMigration{
		SrcGroupID:    row.OwnerGroupID,
		TargetGroupID: cmd.TargetGroupID,
		TargetGen:     nextGen,
		FreezeSent:    false,
		Aborting:      false,
	}
	t.Partitions[cmd.PartitionID] = row
	return nil
}

// applyPartitionMarkFreezeSent implements Step 3a durable cpFreezeSent marking
// (SendFreezeCmd in ClusterPartitionMove.tla). Persisted BEFORE sending
// MsgPartFreezeReq so same-epoch CancelPreFreeze is forbidden thereafter.
// Requires ExpectedTargetGroupID and ExpectedTargetGen to fence stale commands
// from a prior pre-freeze-canceled attempt at the same OwnershipEpoch.
func (t *Table) applyPartitionMarkFreezeSent(cmd Command) error {
	row, err := t.partitionAtEpoch(cmd.PartitionID, cmd.ExpectedOwnershipEpoch)
	if err != nil {
		return err
	}
	if row.Migration == nil {
		return fmt.Errorf("%w: partition %d has no active migration", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.Migration.Aborting {
		return fmt.Errorf("%w: partition %d migration is aborting", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.OwnerGroupID != row.Migration.SrcGroupID {
		return fmt.Errorf("%w: partition %d ownership already transferred to %d", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID)
	}
	if row.Migration.TargetGroupID == 0 {
		return fmt.Errorf("%w: partition %d migration has no target group", ErrInvalidCommand, cmd.PartitionID)
	}
	if cmd.ExpectedTargetGroupID == 0 || row.Migration.TargetGroupID != cmd.ExpectedTargetGroupID {
		return fmt.Errorf("%w: partition %d target group is %d, expected %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.TargetGroupID, cmd.ExpectedTargetGroupID)
	}
	if cmd.ExpectedTargetGen == 0 || row.Migration.TargetGen != cmd.ExpectedTargetGen {
		return fmt.Errorf("%w: partition %d target gen is %d, expected %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.TargetGen, cmd.ExpectedTargetGen)
	}
	row.Migration.FreezeSent = true
	t.Partitions[cmd.PartitionID] = row
	return nil
}

// applyPartitionPublishOwner implements Step 5 (PublishEpoch in ClusterPartitionMove.tla).
// Performs no live destination-health peeking; stale/zombie publishes (including
// double-retarget ABA G2 -> G3 -> G2) are fenced purely by ExpectedOwnershipEpoch,
// ExpectedTargetGroupID, and ExpectedTargetGen CAS. Atomically persists
// FrozenAtSeq (and optional SnapSeq) so Step 6 never falls back to target DurableSeq.
func (t *Table) applyPartitionPublishOwner(cmd Command) error {
	row, err := t.partitionAtEpoch(cmd.PartitionID, cmd.ExpectedOwnershipEpoch)
	if err != nil {
		return err
	}
	if row.Migration == nil {
		return fmt.Errorf("%w: partition %d has no active migration", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.Migration.Aborting {
		return fmt.Errorf("%w: partition %d migration is aborting", ErrInvalidCommand, cmd.PartitionID)
	}
	if !row.Migration.FreezeSent {
		return fmt.Errorf("%w: partition %d cannot publish owner before FreezeSent is durable", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.OwnerGroupID != row.Migration.SrcGroupID {
		return fmt.Errorf("%w: partition %d ownership already transferred to %d", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID)
	}
	if cmd.ExpectedTargetGroupID == 0 || row.Migration.TargetGroupID != cmd.ExpectedTargetGroupID {
		return fmt.Errorf("%w: partition %d target group is %d, expected %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.TargetGroupID, cmd.ExpectedTargetGroupID)
	}
	if cmd.ExpectedTargetGen == 0 || row.Migration.TargetGen != cmd.ExpectedTargetGen {
		return fmt.Errorf("%w: partition %d target gen is %d, expected %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.TargetGen, cmd.ExpectedTargetGen)
	}
	if cmd.SnapSeq > cmd.FrozenAtSeq {
		return fmt.Errorf("%w: partition %d snap_seq %d exceeds frozen_at_seq %d", ErrInvalidCommand, cmd.PartitionID, cmd.SnapSeq, cmd.FrozenAtSeq)
	}
	target, ok := t.Shards[cmd.ExpectedTargetGroupID]
	if !ok {
		return fmt.Errorf("%w: target group %d", ErrShardNotFound, cmd.ExpectedTargetGroupID)
	}
	if target.Kind != row.Kind {
		return fmt.Errorf("%w: target group %d is %s, expected %s", ErrInvalidCommand, cmd.ExpectedTargetGroupID, target.Kind, row.Kind)
	}
	if row.OwnershipEpoch == math.MaxUint64 {
		return fmt.Errorf("%w: partition %d ownership epoch overflow", ErrInvalidCommand, cmd.PartitionID)
	}
	row.OwnerGroupID = cmd.ExpectedTargetGroupID
	row.OwnershipEpoch++
	row.OwnerActivated = false
	row.Migration.FrozenAtSeq = cmd.FrozenAtSeq
	row.Migration.SnapSeq = cmd.SnapSeq
	t.Partitions[cmd.PartitionID] = row
	if row.Kind == ShardKindKV {
		t.syncKVSlotsForPartition(cmd.PartitionID, row.OwnerGroupID)
	} else if row.Kind == ShardKindQueue {
		t.syncQueueSlotsForPartition(cmd.PartitionID, row.OwnerGroupID)
	}
	return nil
}

// applyPartitionAckActivated implements Step 6 activation acknowledgement
// (ActivateDest in ClusterPartitionMove.tla), unlocking Step 7 ReclaimSource.
func (t *Table) applyPartitionAckActivated(cmd Command) error {
	row, err := t.partitionAtEpoch(cmd.PartitionID, cmd.ExpectedOwnershipEpoch)
	if err != nil {
		return err
	}
	if cmd.GroupID == 0 {
		return fmt.Errorf("%w: group ID is required", ErrInvalidCommand)
	}
	if row.Migration == nil {
		return fmt.Errorf("%w: partition %d has no active migration", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.Migration.Aborting {
		return fmt.Errorf("%w: partition %d migration is aborting", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.OwnerActivated {
		return fmt.Errorf("%w: partition %d owner %d is already activated", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID)
	}
	if row.OwnerGroupID != cmd.GroupID || row.Migration.TargetGroupID != cmd.GroupID {
		return fmt.Errorf("%w: partition %d owner=%d target=%d does not match group %d", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID, row.Migration.TargetGroupID, cmd.GroupID)
	}
	row.OwnerActivated = true
	t.Partitions[cmd.PartitionID] = row
	return nil
}

// applyPartitionCompleteMigration implements Step 7 completion
// (ReclaimSource in ClusterPartitionMove.tla). SafeReclaim forbids completion
// until OwnerActivated is true and ownership has moved off SrcGroupID.
func (t *Table) applyPartitionCompleteMigration(cmd Command) error {
	row, err := t.partitionAtEpoch(cmd.PartitionID, cmd.ExpectedOwnershipEpoch)
	if err != nil {
		return err
	}
	if row.Migration == nil {
		return fmt.Errorf("%w: partition %d has no active migration", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.Migration.Aborting {
		return fmt.Errorf("%w: partition %d migration is aborting; use complete_abort", ErrInvalidCommand, cmd.PartitionID)
	}
	if !row.OwnerActivated {
		return fmt.Errorf("%w: partition %d new owner %d is not yet activated", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID)
	}
	if row.OwnerGroupID == row.Migration.SrcGroupID {
		return fmt.Errorf("%w: partition %d ownership has not moved off source group %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.SrcGroupID)
	}
	row.Migration = nil
	t.Partitions[cmd.PartitionID] = row
	return nil
}

// applyPartitionCancelPreFreeze implements CancelPreFreezeMigration in
// ClusterPartitionMove.tla. Forbidden once FreezeSent is durably true.
// Requires ExpectedTargetGroupID to fence stale cancellations from an earlier
// attempt at the same OwnershipEpoch.
func (t *Table) applyPartitionCancelPreFreeze(cmd Command) error {
	row, err := t.partitionAtEpoch(cmd.PartitionID, cmd.ExpectedOwnershipEpoch)
	if err != nil {
		return err
	}
	if row.Migration == nil {
		return fmt.Errorf("%w: partition %d has no active migration", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.Migration.Aborting {
		return fmt.Errorf("%w: partition %d migration is aborting", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.Migration.FreezeSent {
		return fmt.Errorf("%w: partition %d freeze already sent; cannot cancel at same epoch", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.OwnerGroupID != row.Migration.SrcGroupID {
		return fmt.Errorf("%w: partition %d ownership already transferred to %d", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID)
	}
	if cmd.ExpectedTargetGroupID == 0 || row.Migration.TargetGroupID != cmd.ExpectedTargetGroupID {
		return fmt.Errorf("%w: partition %d target group is %d, expected %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.TargetGroupID, cmd.ExpectedTargetGroupID)
	}
	if cmd.ExpectedTargetGen == 0 || row.Migration.TargetGen != cmd.ExpectedTargetGen {
		return fmt.Errorf("%w: partition %d target gen is %d, expected %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.TargetGen, cmd.ExpectedTargetGen)
	}
	row.Migration = nil
	t.Partitions[cmd.PartitionID] = row
	return nil
}

// applyPartitionAbortMigration implements AbortPublishEpoch in
// ClusterPartitionMove.tla. Bumps OwnershipEpoch to fence zombie publishes and
// transitions into the aborting phase so SrcGroupID can be unfrozen.
func (t *Table) applyPartitionAbortMigration(cmd Command) error {
	row, err := t.partitionAtEpoch(cmd.PartitionID, cmd.ExpectedOwnershipEpoch)
	if err != nil {
		return err
	}
	if row.Migration == nil {
		return fmt.Errorf("%w: partition %d has no active migration", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.Migration.Aborting {
		return fmt.Errorf("%w: partition %d migration is already aborting", ErrInvalidCommand, cmd.PartitionID)
	}
	if !row.Migration.FreezeSent {
		return fmt.Errorf("%w: partition %d freeze not sent; use cancel_pre_freeze", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.OwnerGroupID != row.Migration.SrcGroupID {
		return fmt.Errorf("%w: partition %d ownership already transferred to %d", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID)
	}
	if cmd.ExpectedTargetGen == 0 || row.Migration.TargetGen != cmd.ExpectedTargetGen {
		return fmt.Errorf("%w: partition %d target gen is %d, expected %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.TargetGen, cmd.ExpectedTargetGen)
	}
	if cmd.ExpectedTargetGroupID != 0 && row.Migration.TargetGroupID != cmd.ExpectedTargetGroupID {
		return fmt.Errorf("%w: partition %d target group is %d, expected %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.TargetGroupID, cmd.ExpectedTargetGroupID)
	}
	if row.OwnershipEpoch == math.MaxUint64 {
		return fmt.Errorf("%w: partition %d ownership epoch overflow", ErrInvalidCommand, cmd.PartitionID)
	}
	row.OwnershipEpoch++
	row.Migration.TargetGroupID = 0
	row.Migration.Aborting = true
	row.Migration.FrozenAtSeq = 0
	row.Migration.SnapSeq = 0
	t.Partitions[cmd.PartitionID] = row
	return nil
}

// applyPartitionCompleteAbort implements CompleteAbort in
// ClusterPartitionMove.tla, clearing the aborting migration once SrcGroupID
// has unfrozen at the bumped OwnershipEpoch.
func (t *Table) applyPartitionCompleteAbort(cmd Command) error {
	row, err := t.partitionAtEpoch(cmd.PartitionID, cmd.ExpectedOwnershipEpoch)
	if err != nil {
		return err
	}
	if row.Migration == nil {
		return fmt.Errorf("%w: partition %d has no active migration", ErrInvalidCommand, cmd.PartitionID)
	}
	if !row.Migration.Aborting {
		return fmt.Errorf("%w: partition %d migration is not aborting", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.OwnerGroupID != row.Migration.SrcGroupID {
		return fmt.Errorf("%w: partition %d owner %d != src %d", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID, row.Migration.SrcGroupID)
	}
	if row.Migration.TargetGroupID != 0 {
		return fmt.Errorf("%w: partition %d aborting migration has non-zero target %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.TargetGroupID)
	}
	row.Migration = nil
	t.Partitions[cmd.PartitionID] = row
	return nil
}

// applyPartitionRecoverDeadDest implements RecoverDeadPublishedDest in
// ClusterPartitionMove.tla. Atomically rolls ownership back to the retained
// unreclaimed frozen SrcGroupID at OwnershipEpoch+1 in the aborting phase.
func (t *Table) applyPartitionRecoverDeadDest(cmd Command) error {
	row, err := t.partitionAtEpoch(cmd.PartitionID, cmd.ExpectedOwnershipEpoch)
	if err != nil {
		return err
	}
	if row.Migration == nil {
		return fmt.Errorf("%w: partition %d has no active migration", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.Migration.Aborting {
		return fmt.Errorf("%w: partition %d migration is already aborting", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.OwnerActivated {
		return fmt.Errorf("%w: partition %d destination %d is already activated", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID)
	}
	if row.Migration.TargetGroupID == 0 || row.OwnerGroupID != row.Migration.TargetGroupID {
		return fmt.Errorf("%w: partition %d owner %d is not migration target %d", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID, row.Migration.TargetGroupID)
	}
	src, ok := t.Shards[row.Migration.SrcGroupID]
	if !ok {
		return fmt.Errorf("%w: source group %d", ErrShardNotFound, row.Migration.SrcGroupID)
	}
	if src.Kind != row.Kind {
		return fmt.Errorf("%w: source group %d is %s, expected %s", ErrInvalidCommand, row.Migration.SrcGroupID, src.Kind, row.Kind)
	}
	if row.OwnershipEpoch == math.MaxUint64 {
		return fmt.Errorf("%w: partition %d ownership epoch overflow", ErrInvalidCommand, cmd.PartitionID)
	}
	row.OwnerGroupID = row.Migration.SrcGroupID
	row.OwnershipEpoch++
	row.OwnerActivated = true
	row.Migration.TargetGroupID = 0
	row.Migration.Aborting = true
	row.Migration.FrozenAtSeq = 0
	row.Migration.SnapSeq = 0
	t.Partitions[cmd.PartitionID] = row
	if row.Kind == ShardKindKV {
		t.syncKVSlotsForPartition(cmd.PartitionID, row.OwnerGroupID)
	} else if row.Kind == ShardKindQueue {
		t.syncQueueSlotsForPartition(cmd.PartitionID, row.OwnerGroupID)
	}
	return nil
}

// applyPartitionRetarget implements RetargetMigration in
// ClusterPartitionMove.tla. Only permitted post-freeze (FreezeSent == true);
// pre-freeze retargeting uses CancelPreFreeze + StartMigration. CAS-checks
// ExpectedTargetGroupID and ExpectedTargetGen and increments TargetGen so
// double-retarget ABA zombies (G2 -> G3 -> G2) cannot publish.
func (t *Table) applyPartitionRetarget(cmd Command) error {
	row, err := t.partitionAtEpoch(cmd.PartitionID, cmd.ExpectedOwnershipEpoch)
	if err != nil {
		return err
	}
	if row.Migration == nil {
		return fmt.Errorf("%w: partition %d has no active migration", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.Migration.Aborting {
		return fmt.Errorf("%w: partition %d migration is aborting", ErrInvalidCommand, cmd.PartitionID)
	}
	if !row.Migration.FreezeSent {
		return fmt.Errorf("%w: partition %d cannot retarget before FreezeSent is durable; use cancel_pre_freeze", ErrInvalidCommand, cmd.PartitionID)
	}
	if row.OwnerGroupID != row.Migration.SrcGroupID {
		return fmt.Errorf("%w: partition %d ownership already transferred to %d", ErrInvalidCommand, cmd.PartitionID, row.OwnerGroupID)
	}
	if cmd.ExpectedTargetGroupID == 0 || row.Migration.TargetGroupID != cmd.ExpectedTargetGroupID {
		return fmt.Errorf("%w: partition %d target group is %d, expected %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.TargetGroupID, cmd.ExpectedTargetGroupID)
	}
	if cmd.ExpectedTargetGen == 0 || row.Migration.TargetGen != cmd.ExpectedTargetGen {
		return fmt.Errorf("%w: partition %d target gen is %d, expected %d", ErrInvalidCommand, cmd.PartitionID, row.Migration.TargetGen, cmd.ExpectedTargetGen)
	}
	if cmd.NewTargetGroupID == 0 {
		return fmt.Errorf("%w: new target group ID is required", ErrInvalidCommand)
	}
	if cmd.NewTargetGroupID == row.Migration.SrcGroupID {
		return fmt.Errorf("%w: partition %d new target group %d equals source group", ErrInvalidCommand, cmd.PartitionID, cmd.NewTargetGroupID)
	}
	if cmd.NewTargetGroupID == row.Migration.TargetGroupID {
		return fmt.Errorf("%w: partition %d new target group %d equals current target group", ErrInvalidCommand, cmd.PartitionID, cmd.NewTargetGroupID)
	}
	target, ok := t.Shards[cmd.NewTargetGroupID]
	if !ok {
		return fmt.Errorf("%w: new target group %d", ErrShardNotFound, cmd.NewTargetGroupID)
	}
	if target.Kind != row.Kind {
		return fmt.Errorf("%w: new target group %d is %s, expected %s", ErrInvalidCommand, cmd.NewTargetGroupID, target.Kind, row.Kind)
	}
	nextGen, err := t.nextTargetGen()
	if err != nil {
		return err
	}
	row.Migration.TargetGroupID = cmd.NewTargetGroupID
	row.Migration.TargetGen = nextGen
	t.Partitions[cmd.PartitionID] = row
	return nil
}

// canAutoQuarantineNode reports whether marking nodeID degraded leaves a strict
// majority of active (non-removed, non-draining) nodes healthy globally AND
// leaves at least max(poolActive/2+1, RF) healthy nodes in every shard-kind
// pool served by nodeID so shards can actually be evacuated without losing RF.
// When isHealthy is nil, every non-removed, non-draining, non-degraded peer in
// the table is counted as healthy (deterministic FSM evaluation).
func (t *Table) canAutoQuarantineNode(nodeID string, isHealthy func(NodeRow) bool) bool {
	if t == nil {
		return false
	}
	target, ok := t.Nodes[nodeID]
	if !ok || target.Removed || target.Drain || target.Degraded {
		return false
	}
	checkHealthy := func(n NodeRow) bool {
		if n.ID == nodeID || n.Removed || n.Drain || n.Degraded {
			return false
		}
		if isHealthy != nil {
			return isHealthy(n)
		}
		return true
	}

	totalActive := 0
	remainingHealthy := 0
	for _, n := range t.Nodes {
		if n.Removed || n.Drain {
			continue
		}
		totalActive++
		if checkHealthy(n) {
			remainingHealthy++
		}
	}
	if totalActive <= 1 || remainingHealthy < totalActive/2+1 {
		return false
	}

	allKinds := [4]ShardKind{ShardKindRun, ShardKindIdem, ShardKindKV, ShardKindQueue}
	var kindsToCheck [4]ShardKind
	nKinds := 0
	addKind := func(kind ShardKind) {
		for _, existing := range kindsToCheck[:nKinds] {
			if existing == kind {
				return
			}
		}
		kindsToCheck[nKinds] = kind
		nKinds++
	}
	for _, kind := range allKinds {
		if target.ShardKinds.Accepts(kind) && tableHasShardKind(t, kind) {
			addKind(kind)
		}
	}
	// Also include shard kinds still hosted on nodeID even if its ShardKinds
	// mask was narrowed on restart before evacuation completed.
	for _, s := range t.Shards {
		if slices.Contains(s.Replicas, nodeID) {
			addKind(s.Kind)
		}
	}
	if nKinds == 0 {
		for _, kind := range allKinds {
			if target.ShardKinds.Accepts(kind) {
				addKind(kind)
			}
		}
	}
	if nKinds == 0 {
		return false
	}

	for _, kind := range kindsToCheck[:nKinds] {
		poolActive := 0
		poolRemainingHealthy := 0
		for _, n := range t.Nodes {
			if n.Removed || n.Drain || !n.ShardKinds.Accepts(kind) {
				continue
			}
			poolActive++
			if checkHealthy(n) {
				poolRemainingHealthy++
			}
		}
		minHealthy := max(poolActive/2+1, t.RF)
		if poolActive <= 1 || poolRemainingHealthy < minHealthy {
			return false
		}
	}
	return true
}

func tableHasShardKind(t *Table, kind ShardKind) bool {
	switch kind {
	case ShardKindRun:
		if len(t.RunShardIDs) > 0 {
			return true
		}
	case ShardKindIdem:
		if len(t.IdemShardIDs) > 0 {
			return true
		}
	case ShardKindKV:
		if len(t.KVShardIDs) > 0 {
			return true
		}
	case ShardKindQueue:
		if len(t.QueueShardIDs) > 0 {
			return true
		}
	}
	for _, s := range t.Shards {
		if s.Kind == kind {
			return true
		}
	}
	return false
}

func withoutString(in []string, target string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != target {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
