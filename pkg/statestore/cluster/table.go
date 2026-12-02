// Package cluster implements the State Store control plane: an immutable
// deterministic shard routing table, monotonic lease tracking, coordinator
// abstractions, and an autonomous reconciliation controller.
package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/cespare/xxhash/v2"
	"github.com/oklog/ulid/v2"
)

// ShardKind distinguishes run-state shards from idempotency-key shards.
type ShardKind uint8

const (
	ShardKindRun  ShardKind = 1
	ShardKindIdem ShardKind = 2
)

// String returns a human-readable label for a ShardKind.
func (k ShardKind) String() string {
	switch k {
	case ShardKindRun:
		return "run"
	case ShardKindIdem:
		return "idem"
	default:
		return fmt.Sprintf("unknown(%d)", k)
	}
}

const (
	// DefaultRF is the default replication factor when CmdInit omits RF.
	DefaultRF = 2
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

// NodeRow describes one storage node registered in the routing table.
type NodeRow struct {
	ID         string            `json:"id"`
	Addr       string            `json:"addr"`
	AZ         string            `json:"az"`
	BootID     string            `json:"boot_id"`
	PrevBootID string            `json:"prev_boot_id,omitempty"`
	Voter      bool              `json:"voter,omitempty"`
	Degraded   bool              `json:"degraded,omitempty"`
	Removed    bool              `json:"removed,omitempty"`
	Drain      bool              `json:"drain,omitempty"`
	Weight     uint32            `json:"weight,omitempty"`
	Protocols  map[string]uint32 `json:"protocols,omitempty"`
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
	// InSyncBootIDs records the BootID each InSync member held when it last
	// joined or was confirmed in InSync. Comparing NodeRow.BootID against
	// InSyncBootIDs lets the controller distinguish an un-rebooted live ISR
	// member from a rebooted node without blindly ejecting nodes from InSync on
	// CmdRegisterNode during a dual crash.
	InSyncBootIDs map[string]string `json:"in_sync_boot_ids,omitempty"`
	// PreBarrierInSync records the last confirmed term's ISR while the newly
	// elected primary has not yet durably confirmed its term barrier. It is
	// cleared by CmdConfirmTermBarrier.
	PreBarrierInSync []string `json:"pre_barrier_in_sync,omitempty"`
	// CommittedLSNFloor records the highest committed LSN evidenced to the
	// routing table on barrier confirmation, election, or leadership transfer.
	CommittedLSNFloor uint64 `json:"committed_lsn_floor,omitempty"`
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
	Version         uint64              `json:"version"`
	RF              int                 `json:"rf"`
	WALDelayEnabled bool                `json:"wal_delay_enabled,omitempty"`
	NextNonce       uint64              `json:"next_nonce"`
	NextShardID     uint32              `json:"next_shard_id"`
	MaxLeaderNowMS  int64               `json:"max_leader_now_ms,omitempty"`
	Nodes           map[string]NodeRow  `json:"nodes"`
	Shards          map[uint32]ShardRow `json:"shards"`
	RunShardIDs     []uint32            `json:"run_shard_ids"`
	IdemShardIDs    []uint32            `json:"idem_shard_ids"`
	Epochs          []PlacementEpoch    `json:"epochs"`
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
	CmdInit               CommandType = "init"
	CmdRegisterNode       CommandType = "register_node"
	CmdAddEpoch           CommandType = "add_epoch"
	CmdAddShards          CommandType = "add_shards"
	CmdElectPrimary       CommandType = "elect_primary"
	CmdConfirmTermBarrier CommandType = "confirm_term_barrier"
	CmdTransferPrimary    CommandType = "transfer_primary"
	CmdShrinkInSync       CommandType = "shrink_in_sync"
	CmdExpandInSync       CommandType = "expand_in_sync"
	CmdAddReplica         CommandType = "add_replica"
	CmdRemoveReplica      CommandType = "remove_replica"
	CmdSetNodeDegraded    CommandType = "set_node_degraded"
	CmdRemoveNode         CommandType = "remove_node"
	CmdSetProtocol        CommandType = "set_protocol"
)

// Command is a tagged, JSON-serializable state-machine command applied to Table.
type Command struct {
	Type CommandType `json:"type"`

	// CmdInit fields.
	Nodes               []NodeRow `json:"nodes,omitempty"`
	RF                  int       `json:"rf,omitempty"`
	WALDelayEnabled     bool      `json:"wal_delay_enabled,omitempty"`
	NumRunShards        int       `json:"num_run_shards,omitempty"`
	NumIdemShards       int       `json:"num_idem_shards,omitempty"`
	InitialEpochStartMS int64     `json:"initial_epoch_start_ms,omitempty"`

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
	ProposerNodeID      string `json:"proposer_node_id,omitempty"`
	ProposerBootID      string `json:"proposer_boot_id,omitempty"`
	CandidateBootID     string `json:"candidate_boot_id,omitempty"`
	CandidateDurableLSN uint64 `json:"candidate_durable_lsn,omitempty"`
	CommittedLSNFloor   uint64 `json:"committed_lsn_floor,omitempty"`

	// CmdElectPrimary fields.
	CandidateTerm         uint64 `json:"candidate_term,omitempty"`
	CandidateLSN          uint64 `json:"candidate_lsn,omitempty"`
	AllInSyncReported     bool   `json:"all_in_sync_reported,omitempty"`
	AuthoritativeRestart  bool   `json:"authoritative_restart,omitempty"`
	ShrinkInSyncToPrimary bool   `json:"shrink_in_sync_to_primary,omitempty"`

	// CmdConfirmTermBarrier fields.
	Term uint64 `json:"term,omitempty"`

	// CmdTransferPrimary fields.
	FromNode string `json:"from_node,omitempty"`
	ToNode   string `json:"to_node,omitempty"`

	// CmdSetNodeDegraded fields.
	Degraded *bool `json:"degraded,omitempty"`
	Drain    *bool `json:"drain,omitempty"`

	// CmdRemoveNode fields.
	Force bool `json:"force,omitempty"`

	// CmdSetProtocol fields.
	ProtocolKey     string `json:"protocol_key,omitempty"`
	ProtocolVersion uint32 `json:"protocol_version,omitempty"`
}

// EncodeCommand deterministically encodes cmd as JSON.
func EncodeCommand(cmd Command) ([]byte, error) {
	return json.Marshal(cmd)
}

// DecodeCommand strictly decodes a JSON command produced by EncodeCommand.
func DecodeCommand(b []byte) (Command, error) {
	var cmd Command
	if err := decodeStrict(b, &cmd); err != nil {
		return Command{}, fmt.Errorf("cluster: decode command: %w", err)
	}
	return cmd, nil
}

// DecodeTable strictly decodes a JSON-encoded Table and rebuilds derived
// routing indexes.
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

// UnmarshalBinary strictly decodes the table from bytes produced by
// MarshalBinary and precomputes derived routing lookup tables.
func (t *Table) UnmarshalBinary(b []byte) error {
	var decoded Table
	if err := decodeStrict(b, &decoded); err != nil {
		return fmt.Errorf("cluster: decode table: %w", err)
	}
	if decoded.Nodes == nil {
		decoded.Nodes = map[string]NodeRow{}
	}
	if decoded.Shards == nil {
		decoded.Shards = map[uint32]ShardRow{}
	}
	decoded.normalize()
	*t = decoded
	return nil
}

func decodeStrict(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing data")
	}
	return nil
}

// Clone returns a deep copy of t.
func (t *Table) Clone() *Table {
	if t == nil {
		return NewTable()
	}
	c := &Table{
		Version:         t.Version,
		RF:              t.RF,
		WALDelayEnabled: t.WALDelayEnabled,
		NextNonce:       t.NextNonce,
		NextShardID:     t.NextShardID,
		MaxLeaderNowMS:  t.MaxLeaderNowMS,
		Nodes:           make(map[string]NodeRow, len(t.Nodes)),
		Shards:          make(map[uint32]ShardRow, len(t.Shards)),
		RunShardIDs:     slices.Clone(t.RunShardIDs),
		IdemShardIDs:    slices.Clone(t.IdemShardIDs),
		Epochs:          make([]PlacementEpoch, len(t.Epochs)),
	}
	for id, n := range t.Nodes {
		n.Protocols = maps.Clone(n.Protocols)
		c.Nodes[id] = n
	}
	for id, s := range t.Shards {
		s.Replicas = slices.Clone(s.Replicas)
		s.InSync = slices.Clone(s.InSync)
		s.InSyncBootIDs = maps.Clone(s.InSyncBootIDs)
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
	if t == nil || len(t.IdemShardIDs) == 0 {
		return ShardRow{}, false
	}
	var d xxhash.Digest
	_, _ = d.WriteString(accountID)
	_, _ = d.WriteString("\x00")
	_, _ = d.WriteString(idemKey)
	h := d.Sum64()
	shardID := t.IdemShardIDs[h%uint64(len(t.IdemShardIDs))]
	row, ok := t.Shards[shardID]
	return row, ok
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

// Node returns the NodeRow for id if registered.
func (t *Table) Node(id string) (NodeRow, bool) {
	if t == nil {
		return NodeRow{}, false
	}
	n, ok := t.Nodes[id]
	if !ok {
		return NodeRow{}, false
	}
	n.Protocols = maps.Clone(n.Protocols)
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
	s.InSyncBootIDs = maps.Clone(s.InSyncBootIDs)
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
			s.InSyncBootIDs = maps.Clone(s.InSyncBootIDs)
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
		n.Protocols = maps.Clone(n.Protocols)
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
	case CmdSetProtocol:
		err = next.applySetProtocol(cmd)
	default:
		return nil, fmt.Errorf("%w: unknown command type %q", ErrInvalidCommand, cmd.Type)
	}
	if err != nil {
		return nil, err
	}
	next.Version++
	next.normalize()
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
	if cmd.NumRunShards < 1 {
		return fmt.Errorf("%w: NumRunShards must be >= 1, got %d", ErrInvalidCommand, cmd.NumRunShards)
	}
	if cmd.NumIdemShards < 0 {
		return fmt.Errorf("%w: NumIdemShards must be >= 0, got %d", ErrInvalidCommand, cmd.NumIdemShards)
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
			if n.Weight == 0 {
				n.Weight = DefaultNodeWeight
			}
			n.Protocols = maps.Clone(n.Protocols)
			t.Nodes[n.ID] = n
		}
	}

	eligible := t.eligibleNodes()
	if len(eligible) < rf {
		return fmt.Errorf("%w: need at least %d eligible nodes for RF=%d, have %d", ErrInvalidCommand, rf, rf, len(eligible))
	}

	t.RF = rf
	t.WALDelayEnabled = cmd.WALDelayEnabled
	primaryCounts := map[string]int{}
	replicaCounts := map[string]int{}
	azCounts := map[string]int{}

	epochShards := make([]WeightedShard, 0, cmd.NumRunShards)
	for range cmd.NumRunShards {
		replicas := placeReplicas(eligible, rf, primaryCounts, replicaCounts, azCounts)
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
			InSyncBootIDs:    buildInSyncBootIDs(t.Nodes, replicas),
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
		replicas := placeReplicas(eligible, rf, idemPrimaryCounts, idemReplicaCounts, idemAZCounts)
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
			InSyncBootIDs:    buildInSyncBootIDs(t.Nodes, replicas),
		}
		t.IdemShardIDs = append(t.IdemShardIDs, id)
	}

	t.Epochs = []PlacementEpoch{
		{
			EpochID: 1,
			StartMS: cmd.InitialEpochStartMS,
			Shards:  epochShards,
		},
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
	// hold more primaries so nodes still owed a primary slot stay unburdened.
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

	protocols := maps.Clone(cmd.Node.Protocols)
	if protocols == nil && exists {
		protocols = maps.Clone(old.Protocols)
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

	// Re-registering a node updates its metadata and clears Removed. Persistent
	// shard membership (Replicas, InSync), PrimaryBootID, InSyncBootIDs, Term,
	// and MinCommittedTerm are never wiped or blindly shrunk here: during a dual
	// crash the state machine cannot know whether other InSync replicas also
	// crashed, so ejecting whichever node registers first would depend on
	// registration order and could strand or lose acknowledged writes. Instead,
	// preserving InSyncBootIDs/PrimaryBootID lets the controller compare live
	// un-rebooted peers against rebooted peers safely.
	prevBootID := old.PrevBootID
	if rebooted {
		prevBootID = old.BootID
	}
	t.Nodes[cmd.Node.ID] = NodeRow{
		ID:         cmd.Node.ID,
		Addr:       addr,
		AZ:         az,
		BootID:     cmd.Node.BootID,
		PrevBootID: prevBootID,
		Voter:      voter,
		Degraded:   old.Degraded,
		Drain:      old.Drain,
		Removed:    false,
		Weight:     weight,
		Protocols:  protocols,
	}

	if rebooted {
		return nil
	}

	// Backfill PrimaryBootID and InSyncBootIDs only when previously empty (for
	// example when nodes register after an init command that omitted BootID).
	// Never overwrite a non-empty BootID so restarts are detected cleanly.
	for shardID, shard := range t.Shards {
		changed := false
		if shard.Primary == cmd.Node.ID && shard.PrimaryBootID == "" {
			shard.PrimaryBootID = cmd.Node.BootID
			changed = true
		}
		if slices.Contains(shard.InSync, cmd.Node.ID) && shard.InSyncBootIDs[cmd.Node.ID] == "" {
			if shard.InSyncBootIDs == nil {
				shard.InSyncBootIDs = make(map[string]string, len(shard.InSync))
			}
			shard.InSyncBootIDs[cmd.Node.ID] = cmd.Node.BootID
			changed = true
		}
		if changed {
			t.Shards[shardID] = shard
		}
	}
	return nil
}

func buildInSyncBootIDs(nodes map[string]NodeRow, inSync []string) map[string]string {
	out := make(map[string]string, len(inSync))
	for _, id := range inSync {
		if b := nodes[id].BootID; b != "" {
			out[id] = b
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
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
			if node, exists := t.Nodes[r]; exists && (node.Removed || node.Degraded) {
				return fmt.Errorf("%w: shard %d replica %q is removed or degraded", ErrInvalidCommand, ws.ShardID, r)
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
	if kind != ShardKindRun && kind != ShardKindIdem {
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
		eligible = t.eligibleNodes()
	}

	if len(eligible) < rf {
		return fmt.Errorf("%w: need at least %d eligible nodes for RF=%d, have %d", ErrInvalidCommand, rf, rf, len(eligible))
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
			InSyncBootIDs:    buildInSyncBootIDs(t.Nodes, replicas),
		}
		if kind == ShardKindRun {
			t.RunShardIDs = append(t.RunShardIDs, id)
		} else {
			t.IdemShardIDs = append(t.IdemShardIDs, id)
		}
	}
	return nil
}

// IsInSyncBootCurrent reports whether nodeID is an InSync member of shardID
// whose current NodeRow.BootID matches the BootID recorded when it joined or
// confirmed InSync on this shard. Under WALDelay > 0, a member whose BootID
// changed after a crash has lost its live in-sync membership unless its durable
// LSN covers the shard's commit point (or every InSync member rebooted).
func (t *Table) IsInSyncBootCurrent(shardID uint32, nodeID string) bool {
	if t == nil {
		return false
	}
	shard, ok := t.Shards[shardID]
	if !ok {
		return false
	}
	return t.isInSyncBootCurrentRow(shard, nodeID)
}

func (t *Table) isInSyncBootCurrentRow(shard ShardRow, nodeID string) bool {
	if !slices.Contains(shard.InSync, nodeID) {
		return false
	}
	expected := shard.InSyncBootIDs[nodeID]
	if expected == "" && nodeID == shard.Primary {
		expected = shard.PrimaryBootID
	}
	if expected == "" {
		return true
	}
	node, ok := t.Nodes[nodeID]
	if !ok || node.BootID == "" {
		return true
	}
	return node.BootID == expected
}

func (t *Table) allInSyncRebooted(shard ShardRow) bool {
	if len(shard.InSync) == 0 {
		return true
	}
	for _, id := range shard.InSync {
		if t.isInSyncBootCurrentRow(shard, id) {
			return false
		}
	}
	return true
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
	if len(seenRun)+len(seenIdem) != len(t.Shards) {
		return fmt.Errorf("shard index mismatch: run=%d idem=%d total=%d", len(seenRun), len(seenIdem), len(t.Shards))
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
		if s.Primary != "" {
			if !seenISR[s.Primary] {
				return fmt.Errorf("shard %d primary %q not in InSync", id, s.Primary)
			}
			if b, ok := s.InSyncBootIDs[s.Primary]; ok && s.PrimaryBootID != "" && b != "" && b != s.PrimaryBootID {
				return fmt.Errorf("shard %d PrimaryBootID %q != InSyncBootIDs[%q] %q", id, s.PrimaryBootID, s.Primary, b)
			}
		}
		for nid := range s.InSyncBootIDs {
			if !seenISR[nid] {
				return fmt.Errorf("shard %d InSyncBootIDs contains non-InSync node %q", id, nid)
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
	if cmd.CandidateTerm < shard.MinCommittedTerm {
		return fmt.Errorf("%w: candidate %q term %d < shard %d min committed term %d",
			ErrStaleCandidateTerm, cmd.NodeID, cmd.CandidateTerm, cmd.ShardID, shard.MinCommittedTerm)
	}

	dualCrashSafe := !t.WALDelayEnabled || cmd.AllInSyncReported
	preBarrierEligible := shard.MinCommittedTerm < shard.Term && slices.Contains(shard.PreBarrierInSync, cmd.NodeID)
	if slices.Contains(shard.InSync, cmd.NodeID) {
		// Single reboot rule: a member that rebooted has lost its live in-sync
		// membership while any un-rebooted InSync peer remains; under WALDelay > 0,
		// total-crash recovery additionally requires every InSync peer to have
		// reported on its current BootID before electing.
		if !t.isInSyncBootCurrentRow(shard, cmd.NodeID) && (!t.allInSyncRebooted(shard) || !dualCrashSafe) {
			return fmt.Errorf("%w: rebooted node %q cannot be elected on shard %d without all in-sync peers rebooted and reporting",
				ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
		}
	} else {
		if !cmd.AuthoritativeRestart || (len(shard.InSync) > 0 && !preBarrierEligible) {
			return fmt.Errorf("%w: node %q is not in sync on shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
		}
		if len(shard.InSync) > 0 && t.WALDelayEnabled && (!t.allInSyncRebooted(shard) || !dualCrashSafe) {
			return fmt.Errorf("%w: pre-barrier recovery of %q on shard %d requires all in-sync peers rebooted and reporting under WALDelay",
				ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
		}
	}

	if shard.MinCommittedTerm == shard.Term || len(shard.PreBarrierInSync) == 0 {
		if t.allInSyncRebooted(shard) {
			shard.PreBarrierInSync = slices.Clone(shard.InSync)
		} else {
			pre := make([]string, 0, len(shard.InSync))
			for _, id := range shard.InSync {
				if t.isInSyncBootCurrentRow(shard, id) {
					pre = append(pre, id)
				}
			}
			shard.PreBarrierInSync = pre
		}
	}
	shard.Primary = cmd.NodeID
	shard.PrimaryBootID = node.BootID
	shard.Term++
	shard.Epoch++
	if floor := max(cmd.CandidateDurableLSN, cmd.CommittedLSNFloor); floor > shard.CommittedLSNFloor {
		shard.CommittedLSNFloor = floor
	}
	if cmd.ShrinkInSyncToPrimary {
		shard.InSync = []string{cmd.NodeID}
		if node.BootID != "" {
			shard.InSyncBootIDs = map[string]string{cmd.NodeID: node.BootID}
		} else {
			shard.InSyncBootIDs = nil
		}
	} else {
		if !slices.Contains(shard.InSync, cmd.NodeID) {
			shard.InSync = append(shard.InSync, cmd.NodeID)
		}
		if node.BootID != "" {
			if shard.InSyncBootIDs == nil {
				shard.InSyncBootIDs = make(map[string]string, len(shard.InSync))
			}
			shard.InSyncBootIDs[cmd.NodeID] = node.BootID
		}
	}
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applyConfirmTermBarrier(cmd Command) error {
	shard, ok := t.Shards[cmd.ShardID]
	if !ok {
		return fmt.Errorf("%w: shard %d", ErrShardNotFound, cmd.ShardID)
	}
	if cmd.ExpectedEpoch != 0 && shard.Epoch != cmd.ExpectedEpoch {
		return fmt.Errorf("%w: shard %d is at epoch %d, expected %d", ErrEpochMismatch, cmd.ShardID, shard.Epoch, cmd.ExpectedEpoch)
	}
	if cmd.Term == 0 {
		return fmt.Errorf("%w: barrier term must be > 0", ErrInvalidCommand)
	}
	if shard.Primary != cmd.NodeID {
		return fmt.Errorf("%w: node %q is not primary %q of shard %d", ErrInvalidCommand, cmd.NodeID, shard.Primary, cmd.ShardID)
	}
	if shard.Term != cmd.Term {
		return fmt.Errorf("%w: shard %d term is %d, not %d", ErrInvalidCommand, cmd.ShardID, shard.Term, cmd.Term)
	}
	if cmd.ProposerBootID != "" && shard.PrimaryBootID != "" && cmd.ProposerBootID != shard.PrimaryBootID {
		return fmt.Errorf("%w: primary %q boot ID %q != current primary boot %q", ErrInvalidCommand, cmd.NodeID, cmd.ProposerBootID, shard.PrimaryBootID)
	}
	if !t.isInSyncBootCurrentRow(shard, shard.Primary) {
		return fmt.Errorf("%w: primary %q rebooted on shard %d and cannot confirm term %d barrier", ErrInvalidCommand, shard.Primary, cmd.ShardID, cmd.Term)
	}
	if shard.MinCommittedTerm < cmd.Term {
		shard.MinCommittedTerm = cmd.Term
	}
	if floor := max(cmd.CandidateDurableLSN, cmd.CommittedLSNFloor); floor > shard.CommittedLSNFloor {
		shard.CommittedLSNFloor = floor
	}
	shard.PreBarrierInSync = nil
	shard.Epoch++
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applyTransferPrimary(cmd Command) error {
	shard, err := t.shardAtEpoch(cmd.ShardID, cmd.ExpectedEpoch)
	if err != nil {
		return err
	}
	if cmd.ExpectedTerm != 0 && shard.Term != cmd.ExpectedTerm {
		return fmt.Errorf("%w: shard %d is at term %d, expected %d", ErrTermStale, cmd.ShardID, shard.Term, cmd.ExpectedTerm)
	}
	if cmd.FromNode == "" || cmd.ToNode == "" || cmd.FromNode == cmd.ToNode {
		return fmt.Errorf("%w: invalid transfer %q -> %q", ErrInvalidCommand, cmd.FromNode, cmd.ToNode)
	}
	if shard.Primary != cmd.FromNode {
		return fmt.Errorf("%w: shard %d primary is %q, not %q", ErrInvalidCommand, cmd.ShardID, shard.Primary, cmd.FromNode)
	}
	if cmd.ProposerNodeID != "" && cmd.ProposerNodeID != shard.Primary {
		return fmt.Errorf("%w: transfer proposer %q is not primary %q", ErrInvalidCommand, cmd.ProposerNodeID, shard.Primary)
	}
	if cmd.ProposerBootID != "" && shard.PrimaryBootID != "" && cmd.ProposerBootID != shard.PrimaryBootID {
		return fmt.Errorf("%w: transfer proposer boot %q != primary boot %q", ErrInvalidCommand, cmd.ProposerBootID, shard.PrimaryBootID)
	}
	toNode, ok := t.Nodes[cmd.ToNode]
	if !ok {
		return fmt.Errorf("%w: node %q", ErrNodeNotFound, cmd.ToNode)
	}
	if toNode.Removed {
		return fmt.Errorf("%w: target %q is removed", ErrInvalidCommand, cmd.ToNode)
	}
	if !slices.Contains(shard.InSync, cmd.ToNode) {
		return fmt.Errorf("%w: target %q is not in sync on shard %d", ErrInvalidCommand, cmd.ToNode, cmd.ShardID)
	}
	if !t.isInSyncBootCurrentRow(shard, cmd.FromNode) {
		return fmt.Errorf("%w: primary %q rebooted on shard %d", ErrInvalidCommand, cmd.FromNode, cmd.ShardID)
	}
	if !t.isInSyncBootCurrentRow(shard, cmd.ToNode) {
		return fmt.Errorf("%w: transfer target %q rebooted and lost in-sync membership on shard %d", ErrInvalidCommand, cmd.ToNode, cmd.ShardID)
	}
	if cmd.CandidateBootID != "" && toNode.BootID != "" && cmd.CandidateBootID != toNode.BootID {
		return fmt.Errorf("%w: target %q boot ID %q != current %q", ErrInvalidCommand, cmd.ToNode, cmd.CandidateBootID, toNode.BootID)
	}
	// Transferring leadership keeps FromNode in InSync so replication factor
	// does not dip during planned handoffs.
	if shard.MinCommittedTerm == shard.Term || len(shard.PreBarrierInSync) == 0 {
		if t.allInSyncRebooted(shard) {
			shard.PreBarrierInSync = slices.Clone(shard.InSync)
		} else {
			pre := make([]string, 0, len(shard.InSync))
			for _, id := range shard.InSync {
				if t.isInSyncBootCurrentRow(shard, id) {
					pre = append(pre, id)
				}
			}
			shard.PreBarrierInSync = pre
		}
	}
	shard.Primary = cmd.ToNode
	shard.PrimaryBootID = toNode.BootID
	if toNode.BootID != "" {
		if shard.InSyncBootIDs == nil {
			shard.InSyncBootIDs = make(map[string]string, len(shard.InSync))
		}
		shard.InSyncBootIDs[cmd.ToNode] = toNode.BootID
	}
	if cmd.CommittedLSNFloor > shard.CommittedLSNFloor {
		shard.CommittedLSNFloor = cmd.CommittedLSNFloor
	}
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
	if cmd.ExpectedTerm != 0 && shard.Term != cmd.ExpectedTerm {
		return fmt.Errorf("%w: shard %d is at term %d, expected %d", ErrTermStale, cmd.ShardID, shard.Term, cmd.ExpectedTerm)
	}
	if cmd.ProposerNodeID != "" {
		if cmd.ProposerNodeID != shard.Primary {
			return fmt.Errorf("%w: shrink proposer %q is not primary %q on shard %d", ErrNotPrimary, cmd.ProposerNodeID, shard.Primary, cmd.ShardID)
		}
		if !t.isInSyncBootCurrentRow(shard, cmd.ProposerNodeID) {
			return fmt.Errorf("%w: shrink proposer %q rebooted on shard %d", ErrNotPrimary, cmd.ProposerNodeID, cmd.ShardID)
		}
		if cmd.ProposerBootID != "" && shard.PrimaryBootID != "" && cmd.ProposerBootID != shard.PrimaryBootID {
			return fmt.Errorf("%w: shrink proposer boot %q != primary boot %q", ErrNotPrimary, cmd.ProposerBootID, shard.PrimaryBootID)
		}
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
	delete(shard.InSyncBootIDs, cmd.NodeID)
	shard.Epoch++
	t.Shards[cmd.ShardID] = shard
	return nil
}

func (t *Table) applyExpandInSync(cmd Command) error {
	shard, err := t.shardAtEpoch(cmd.ShardID, cmd.ExpectedEpoch)
	if err != nil {
		return err
	}
	if cmd.ExpectedTerm != 0 && shard.Term != cmd.ExpectedTerm {
		return fmt.Errorf("%w: shard %d is at term %d, expected %d", ErrTermStale, cmd.ShardID, shard.Term, cmd.ExpectedTerm)
	}
	if cmd.ProposerNodeID != "" {
		if cmd.ProposerNodeID != shard.Primary {
			return fmt.Errorf("%w: expand proposer %q is not primary %q on shard %d", ErrNotPrimary, cmd.ProposerNodeID, shard.Primary, cmd.ShardID)
		}
		if !t.isInSyncBootCurrentRow(shard, cmd.ProposerNodeID) {
			return fmt.Errorf("%w: expand proposer %q rebooted on shard %d", ErrNotPrimary, cmd.ProposerNodeID, cmd.ShardID)
		}
		if cmd.ProposerBootID != "" && shard.PrimaryBootID != "" && cmd.ProposerBootID != shard.PrimaryBootID {
			return fmt.Errorf("%w: expand proposer boot %q != primary boot %q", ErrNotPrimary, cmd.ProposerBootID, shard.PrimaryBootID)
		}
	}
	node, ok := t.Nodes[cmd.NodeID]
	if !ok {
		return fmt.Errorf("%w: node %q", ErrNodeNotFound, cmd.NodeID)
	}
	if node.Removed {
		return fmt.Errorf("%w: node %q is removed", ErrInvalidCommand, cmd.NodeID)
	}
	if cmd.CandidateBootID != "" && node.BootID != "" && cmd.CandidateBootID != node.BootID {
		return fmt.Errorf("%w: expand target %q boot ID %q != current %q", ErrInvalidCommand, cmd.NodeID, cmd.CandidateBootID, node.BootID)
	}
	if !slices.Contains(shard.Replicas, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is not a replica of shard %d", ErrInvalidCommand, cmd.NodeID, cmd.ShardID)
	}
	if slices.Contains(shard.InSync, cmd.NodeID) {
		return fmt.Errorf("%w: node %q is already in sync on shard %d", ErrAlreadyExists, cmd.NodeID, cmd.ShardID)
	}
	shard.InSync = append(shard.InSync, cmd.NodeID)
	if node.BootID != "" {
		if shard.InSyncBootIDs == nil {
			shard.InSyncBootIDs = make(map[string]string, len(shard.InSync))
		}
		shard.InSyncBootIDs[cmd.NodeID] = node.BootID
	}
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
	if node.Removed || node.Degraded {
		return fmt.Errorf("%w: node %q is removed or degraded", ErrInvalidCommand, cmd.NodeID)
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
	if cmd.Degraded != nil {
		node.Degraded = *cmd.Degraded
	}
	if cmd.Drain != nil {
		node.Drain = *cmd.Drain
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

func (t *Table) applySetProtocol(cmd Command) error {
	node, ok := t.Nodes[cmd.NodeID]
	if !ok {
		return fmt.Errorf("%w: node %q", ErrNodeNotFound, cmd.NodeID)
	}
	if cmd.ProtocolKey == "" {
		return fmt.Errorf("%w: protocol key is required", ErrInvalidCommand)
	}
	protocols := maps.Clone(node.Protocols)
	if protocols == nil {
		protocols = map[string]uint32{}
	}
	protocols[cmd.ProtocolKey] = cmd.ProtocolVersion
	node.Protocols = protocols
	t.Nodes[cmd.NodeID] = node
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

func withoutString(in []string, target string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != target {
			out = append(out, s)
		}
	}
	return out
}
