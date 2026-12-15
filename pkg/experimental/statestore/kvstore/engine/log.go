package engine

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// Log is the shard's replicated WAL as the Table sees it on the primary.
type Log interface {
	// Stage appends one payload and returns the staged record with its LSN.
	// the Table calls it with the lock of the key held, so two writes to one
	// key get LSNs in the order the Table decided them.  it does not wait
	// for the disk.  the Table keeps the buffer behind payload immutable only
	// until the matching Finish returns, so Stage must copy payload into the
	// WAL and Finish must copy it before passing it to anything that outlives
	// Finish.
	Stage(payload []byte) (Staged, error)
	// Finish waits until the staged record is committed.  the Table calls
	// it without a lock.  an error after Stage means the outcome is not
	// known, and the record stays in the overlay until AdvanceCommit/Apply
	// (or Commit) or Truncate settles it.
	Finish(ctx context.Context, s Staged) error
	// WaitCommitted blocks until lsn is committed.  a read that finds an
	// uncommitted record in the overlay waits here before it answers.
	WaitCommitted(ctx context.Context, lsn uint64) error
}

// BypassAdmissionLog is an optional extension to Log implemented by logs whose
// backing shard.Runtime supports bypassing write-admission overload checks
// (disk-full / WAL-pending) for delete and expiry-sweep writes.
type BypassAdmissionLog interface {
	StageBypassAdmission(payload []byte) (Staged, error)
}

// Staged is one record that Stage wrote and Finish has not completed.
type Staged struct {
	LSN    uint64
	Gen    uint64
	Append wal.StagedAppend
	Record wal.Record
}

// Committer is the part of a Table that the shard lifecycle calls.  it is
// here so the lifecycle and the Table agree on one boundary.  AddReplicated
// and Truncate run from one goroutine at a time, with AddReplicated in
// increasing LSN order.  AdvanceCommit runs after every record up to lsn is
// staged on the primary or added on a follower.  Apply can run alongside
// reads, writes, AddReplicated and AdvanceCommit, and never applies past the
// commit point.  Truncate runs once no Stage or AddReplicated above lsn is in
// flight, with lsn at or above the applied LSN.
type Committer interface {
	// AddReplicated puts a record from the primary in the overlay of a
	// follower.  it is not visible to the engine until AdvanceCommit and
	// Apply (or Commit) cover its LSN.
	AddReplicated(lsn uint64, payload []byte) error
	// AdvanceCommit monotonically raises the in-memory commit point to at
	// least lsn without performing any engine or disk I/O.
	AdvanceCommit(lsn uint64)
	// Apply drains committed overlay records up to min(lsn, committed) into
	// the engine in LSN order, advances the engine marker, and drops applied
	// records from the overlay.
	Apply(lsn uint64) error
	// Commit raises the commit point to at least lsn and applies every
	// overlay record up to lsn to the engine, dropping applied records from
	// the overlay.
	Commit(lsn uint64) error
	// Truncate drops every overlay record with an LSN above lsn.  the engine
	// is not changed, because it contains committed records only.
	Truncate(lsn uint64)
}
