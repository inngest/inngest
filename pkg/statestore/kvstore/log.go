package kvstore

import (
	"context"

	"github.com/inngest/inngest/pkg/statestore/wal"
)

// Log is the shard's replicated WAL as the Table sees it on the primary.
type Log interface {
	// Stage appends one payload and returns the staged record with its LSN.
	// the Table calls it with the lock of the key held, so two writes to one
	// key get LSNs in the order the Table decided them.  it does not wait
	// for the disk.
	Stage(payload []byte) (Staged, error)
	// Finish waits until the staged record is committed.  the Table calls
	// it without a lock.  an error after Stage means the outcome is not
	// known, and the record stays in the overlay until Commit or Truncate
	// settles it.
	Finish(ctx context.Context, s Staged) error
	// WaitCommitted blocks until lsn is committed.  a read that finds an
	// uncommitted record in the overlay waits here before it answers.
	WaitCommitted(ctx context.Context, lsn uint64) error
}

// Staged is one record that Stage wrote and Finish has not completed.
type Staged struct {
	LSN    uint64
	Append wal.StagedAppend
	Record wal.Record
}

// Committer is the part of a Table that the shard lifecycle calls.  it is
// here so the lifecycle and the Table agree on one boundary.
type Committer interface {
	// AddReplicated puts a record from the primary in the overlay of a
	// follower.  it is not visible to the engine until Commit covers its LSN.
	AddReplicated(lsn uint64, payload []byte) error
	// Commit tells the Table that every record up to lsn is committed.  the
	// Table applies those records to the engine in LSN order and drops them
	// from the overlay.
	Commit(lsn uint64) error
	// Truncate drops every overlay record with an LSN above lsn.  the engine
	// is not changed, because it contains committed records only.
	Truncate(lsn uint64)
}
