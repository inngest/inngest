// Package topology defines the immutable cluster routing table, slot mapping,
// and deterministic control-plane state machine.
package topology

import (
	"errors"
	"time"
)

const (
	// DefaultLeaseTTL is the monotonic lease duration granted to a node on each
	// acknowledged coordinator heartbeat report.
	DefaultLeaseTTL = 1500 * time.Millisecond
	// DefaultMaxLeaseDrift is the safety margin added to the coordinator's
	// tracked lease expiry to absorb bounded monotonic clock frequency drift.
	DefaultMaxLeaseDrift = 20 * time.Millisecond
)

var (
	// ErrAlreadyExists is returned when initializing an already initialized
	// table or adding an already-present member.
	ErrAlreadyExists = errors.New("cluster: already exists")
	// ErrClockSkewTooHigh is returned when a run ULID timestamp or new epoch
	// start time violates clock-skew bounds relative to the Raft leader clock.
	ErrClockSkewTooHigh = errors.New("cluster: clock skew exceeds maximum allowed")
	// ErrEpochMismatch is returned when a shard command's ExpectedEpoch does
	// not match the shard's current epoch.
	ErrEpochMismatch = errors.New("cluster: shard epoch mismatch")
	// ErrIncompatibleFormat is returned when a data directory or registering node
	// violates the storage format version floor.
	ErrIncompatibleFormat = errors.New("cluster: incompatible storage format version")
	// ErrInvalidCommand is returned when a Table command fails validation.
	ErrInvalidCommand = errors.New("cluster: invalid command")
	// ErrNodeNotFound is returned when a command references an unknown node.
	ErrNodeNotFound = errors.New("cluster: node not found")
	// ErrNotPrimary is returned when an operation requiring an active primary
	// reaches a non-primary, unfenced/closed, or lease-expired replica.
	ErrNotPrimary = errors.New("cluster: not shard primary")
	// ErrPartitionNotFound is returned when a command references an unknown
	// logical partition ID.
	ErrPartitionNotFound = errors.New("cluster: partition not found")
	// ErrShardNotFound is returned when a command references an unknown shard.
	ErrShardNotFound = errors.New("cluster: shard not found")
	// ErrStaleCandidateTerm is returned when CmdElectPrimary attempts to elect
	// a candidate whose highest durable WAL term is below MinCommittedTerm.
	ErrStaleCandidateTerm = errors.New("cluster: candidate term below min committed term")
	// ErrTermStale is returned when a replication message carries a term lower
	// than the replica's known term.
	ErrTermStale = errors.New("cluster: stale term")
)
