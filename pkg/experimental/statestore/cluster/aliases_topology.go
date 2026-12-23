package cluster

import (
	"io"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/oklog/ulid/v2"
)

// Type aliases preserving backward compatibility for package cluster callers
// after moving the routing table and slot mapping to cluster/topology.
type (
	ShardKind          = topology.ShardKind
	ShardKindSet       = topology.ShardKindSet
	NodeRow            = topology.NodeRow
	ShardRow           = topology.ShardRow
	PartitionMigration = topology.PartitionMigration
	PartitionRow       = topology.PartitionRow
	WeightedShard      = topology.WeightedShard
	PlacementEpoch     = topology.PlacementEpoch
	Table              = topology.Table
	CommandType        = topology.CommandType
	Command            = topology.Command
	SlotTable          = topology.SlotTable
)

const (
	ShardKindRun   = topology.ShardKindRun
	ShardKindIdem  = topology.ShardKindIdem
	ShardKindKV    = topology.ShardKindKV
	ShardKindQueue = topology.ShardKindQueue

	DefaultRF               = topology.DefaultRF
	DefaultKVPartitionCount = topology.DefaultKVPartitionCount
	DefaultNodeWeight       = topology.DefaultNodeWeight
	MaxAllowedClockSkewMS   = topology.MaxAllowedClockSkewMS
	MinEpochLeadMS          = topology.MinEpochLeadMS

	DefaultLeaseTTL      = topology.DefaultLeaseTTL
	DefaultMaxLeaseDrift = topology.DefaultMaxLeaseDrift

	SlotCount = topology.SlotCount

	CmdInit                       = topology.CmdInit
	CmdRegisterNode               = topology.CmdRegisterNode
	CmdAddEpoch                   = topology.CmdAddEpoch
	CmdAddShards                  = topology.CmdAddShards
	CmdElectPrimary               = topology.CmdElectPrimary
	CmdConfirmTermBarrier         = topology.CmdConfirmTermBarrier
	CmdTransferPrimary            = topology.CmdTransferPrimary
	CmdShrinkInSync               = topology.CmdShrinkInSync
	CmdBeginExpand                = topology.CmdBeginExpand
	CmdAbortExpand                = topology.CmdAbortExpand
	CmdExpandInSync               = topology.CmdExpandInSync
	CmdAddReplica                 = topology.CmdAddReplica
	CmdRemoveReplica              = topology.CmdRemoveReplica
	CmdSetNodeDegraded            = topology.CmdSetNodeDegraded
	CmdRemoveNode                 = topology.CmdRemoveNode
	CmdMarkNodesSeen              = topology.CmdMarkNodesSeen
	CmdSetMinFormatVersion        = topology.CmdSetMinFormatVersion
	CmdPartitionStartMigration    = topology.CmdPartitionStartMigration
	CmdPartitionMarkFreezeSent    = topology.CmdPartitionMarkFreezeSent
	CmdPartitionPublishOwner      = topology.CmdPartitionPublishOwner
	CmdPartitionAckActivated      = topology.CmdPartitionAckActivated
	CmdPartitionCompleteMigration = topology.CmdPartitionCompleteMigration
	CmdPartitionCancelPreFreeze   = topology.CmdPartitionCancelPreFreeze
	CmdPartitionAbortMigration    = topology.CmdPartitionAbortMigration
	CmdPartitionCompleteAbort     = topology.CmdPartitionCompleteAbort
	CmdPartitionRecoverDeadDest   = topology.CmdPartitionRecoverDeadDest
	CmdPartitionRetarget          = topology.CmdPartitionRetarget
)

var (
	ErrAlreadyExists      = topology.ErrAlreadyExists
	ErrClockSkewTooHigh   = topology.ErrClockSkewTooHigh
	ErrEpochMismatch      = topology.ErrEpochMismatch
	ErrIncompatibleFormat = topology.ErrIncompatibleFormat
	ErrInvalidCommand     = topology.ErrInvalidCommand
	ErrNodeNotFound       = topology.ErrNodeNotFound
	ErrNotPrimary         = topology.ErrNotPrimary
	ErrPartitionNotFound  = topology.ErrPartitionNotFound
	ErrShardNotFound      = topology.ErrShardNotFound
	ErrStaleCandidateTerm = topology.ErrStaleCandidateTerm
	ErrTermStale          = topology.ErrTermStale
)

// ParseShardKind returns the ShardKind that String prints as name.
func ParseShardKind(name string) (ShardKind, error) {
	return topology.ParseShardKind(name)
}

// NewShardKindSet returns the set that accepts only the given kinds.
func NewShardKindSet(kinds ...ShardKind) ShardKindSet {
	return topology.NewShardKindSet(kinds...)
}

// NewTable returns an initialized empty routing table.
func NewTable() *Table {
	return topology.NewTable()
}

// EncodeCommand deterministically encodes cmd as JSON.
func EncodeCommand(cmd Command) ([]byte, error) {
	return topology.EncodeCommand(cmd)
}

// DecodeCommand decodes a JSON command produced by EncodeCommand.
func DecodeCommand(b []byte) (Command, error) {
	return topology.DecodeCommand(b)
}

// DecodeTable decodes a JSON-encoded Table and rebuilds derived routing indexes.
func DecodeTable(b []byte) (*Table, error) {
	return topology.DecodeTable(b)
}

// SlotOf returns the slot of a route key.
func SlotOf(routeKey []byte) uint16 {
	return topology.SlotOf(routeKey)
}

// KVSlot returns the routing slot of k.
func KVSlot(k kvstore.Key) uint16 {
	return topology.KVSlot(k)
}

// QueueSlot returns the routing slot for a queue group scope (ScopePath.L4).
func QueueSlot(groupScope [16]byte) uint16 {
	return topology.QueueSlot(groupScope)
}

// IdemSlot returns the slot of an idempotency key.
func IdemSlot(accountID, idemKey string) uint16 {
	return topology.IdemSlot(accountID, idemKey)
}

// RunSlot returns the cluster-salted routing slot in [0, SlotCount) for runID.
func RunSlot(runID ulid.ULID, salt uint64) uint16 {
	return topology.RunSlot(runID, salt)
}

// NewColocatedRunID constructs a ULID with timestamp nowMS whose RunSlot under
// salt equals idemSlot.
func NewColocatedRunID(nowMS uint64, idemSlot uint16, salt uint64, rng io.Reader) (ulid.ULID, error) {
	return topology.NewColocatedRunID(nowMS, idemSlot, salt, rng)
}

// NewRunSlotSalt generates a non-zero random 64-bit cluster salt for Table.RunSlotSalt.
func NewRunSlotSalt(rng io.Reader) (uint64, error) {
	return topology.NewRunSlotSalt(rng)
}

// NewEvenSlotTable gives each shard in shardIDs one contiguous range of slots.
func NewEvenSlotTable(shardIDs []uint32) SlotTable {
	return topology.NewEvenSlotTable(shardIDs)
}
