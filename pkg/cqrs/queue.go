package cqrs

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/oklog/ulid/v2"
)

// QueueSnapshot is the content of the Redis servers that hold the queue and the
// state of runs.
type QueueSnapshot struct {
	// Servers are the keys of each Redis server, by the name of the server.
	Servers map[string][]SnapshotKey `json:"servers"`
}

// SnapshotKey is one key of a Redis server.  names and values are bytes because
// they are not always valid UTF-8, which JSON strings need.
type SnapshotKey struct {
	Key  []byte `json:"key"`
	Type string `json:"type"`
	// Values holds the value of a string, the elements of a list or set, the
	// fields and values of a hash, or the members and scores of a sorted set.
	Values [][]byte `json:"values"`
	// ExpiresAt is zero for a key that does not expire.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

type SnapshotID = ulid.ULID

// QueueSnapshotManager is a manager for queue snapshots.
type QueueSnapshotManager interface {
	QueueSnapshotReader
	QueueSnapshotWriter
}

type QueueSnapshotReader interface {
	GetQueueSnapshot(ctx context.Context, snapshotID SnapshotID) (*QueueSnapshot, error)
	GetLatestQueueSnapshot(ctx context.Context) (*QueueSnapshot, error)
}

type QueueSnapshotWriter interface {
	InsertQueueSnapshot(ctx context.Context, params InsertQueueSnapshotParams) (SnapshotID, error)
	InsertQueueSnapshotChunk(ctx context.Context, params InsertQueueSnapshotChunkParams) error
}

type InsertQueueSnapshotParams struct {
	Snapshot QueueSnapshot
}

type InsertQueueSnapshotChunkParams struct {
	SnapshotID SnapshotID
	ChunkID    int
	Chunk      []byte
}

// Queue operations

type QueuePartition struct {
	ID string `json:"id"`

	// Identifiers
	AccountID  uuid.UUID  `json:"acct_id"`
	EnvID      *uuid.UUID `json:"env_id,omitempty"`
	FunctionID *uuid.UUID `json:"fn_id,omitempty"`

	// Config represents the configuration related to the partition
	Config *inngest.Function `json:"config.omitempty"`

	// Paused shows if the partition is paused or not
	Paused bool `json:"paused"`

	// AccountActive shows the active count value for the account, this is used in key queues
	AccountActive int `json:"acct_active"`
	// AccountInProgress shows the count for the items currently being leased and running,
	// this is part of the original indices
	AccountInProgress int `json:"acct_in_progress"`

	// Ready shows the count of items in the queue ready for processing
	// which is also the function partition size when key queues are not enabled
	Ready int `json:"ready"`
	// InProgress shows the count of items currently leased and is being processed
	InProgress int `json:"in_progress"`
	// Active shows the count of items either marked as ready or in-progress
	// NOTE: this is used for key queues
	Active int `json:"active"`
	// Future shows the count of items scheduled to be run in the future in the fn partition
	Future int `json:"future"`

	// Backlogs shows the number of backlogs this partition has
	Backlogs int `json:"backlogs"`
}
