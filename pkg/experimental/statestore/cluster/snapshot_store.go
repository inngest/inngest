package cluster

import "context"

// SnapshotFileFamily selects the chunk message pair that moves a snapshot
// file.  a store with one set of files uses SnapshotFamilyBlock for all of
// them.
type SnapshotFileFamily uint8

const (
	// SnapshotFamilyBlock files are listed in CatchupStartRespMsg.ColdBlocks
	// and move with MsgCatchupBlockChunkReq.
	SnapshotFamilyBlock SnapshotFileFamily = iota
	// SnapshotFamilyAux files are listed in CatchupStartRespMsg.AuxSegments
	// and move with MsgCatchupAuxChunkReq (used by multi-family stores such as
	// QueueShard's coldqueue blocks + PebbleColdIndex files).
	SnapshotFamilyAux
)

// SnapshotFile is one file of a pinned snapshot.  Name is unique in its
// family.
type SnapshotFile struct {
	Family SnapshotFileFamily
	Name   string
	Size   int64
}

// FileSnapshotStore is a shard store whose full snapshot is a set of files.
// a Replica moves those files from the primary to a follower in chunks
// during a full catchup.
type FileSnapshotStore interface {
	// SnapshotEngineTag names the file format of the snapshot.  a follower
	// refuses a snapshot whose tag is different from its own, because it
	// cannot open those files.
	SnapshotEngineTag() string

	// NeedsCatchup is true when the local files are not a complete snapshot.
	// it stays true after a process restart until ResetFromSnapshot succeeds.
	NeedsCatchup() bool

	// FlushForSnapshot writes every record up to snapLSN into the files.  the
	// replica calls it on the primary after snapLSN is committed.
	FlushForSnapshot(ctx context.Context, snapLSN uint64, maxBytesPerSec int64) error

	// PinSnapshot pins the files that contain a committed point-in-time state
	// at actualSnapLSN >= minSnapLSN (and <= CommittedLSN).  the store keeps
	// each file unchanged on disk until unpin is called.  the replica calls
	// unpin one time.
	PinSnapshot(minSnapLSN uint64) (actualSnapLSN uint64, files []SnapshotFile, unpin func(), err error)

	// ReadSnapshotChunk reads from a pinned file on the primary.
	ReadSnapshotChunk(family SnapshotFileFamily, name string, off int64, buf []byte) (int, error)

	// WipeForInstall deletes the local files on the follower.  from this
	// call NeedsCatchup is true.
	WipeForInstall() error

	// WriteSnapshotChunk writes a part of one file on the follower.  the
	// replica writes different files from different goroutines at the same
	// time.
	WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error

	// FinalizeSnapshotFile makes one fully written file durable.  a file of
	// size 0 gets this call and no WriteSnapshotChunk call.
	FinalizeSnapshotFile(family SnapshotFileFamily, name string) error

	// ResetFromSnapshot loads the installed files and moves the shard's WAL
	// state to term, snapLSN and prefixHash.
	ResetFromSnapshot(term, snapLSN, prefixHash uint64) error

	// AbortSnapshotInstall ends an install that did not reach a successful
	// ResetFromSnapshot.  the replica calls it only after WipeForInstall
	// returned nil.
	AbortSnapshotInstall()
}

// SnapshotEngineTagAcceptor is an optional extension of FileSnapshotStore for
// stores that accept backward-compatible predecessor snapshot formats during
// rolling upgrades while still advertising their current format tag.
type SnapshotEngineTagAcceptor interface {
	// AcceptsSnapshotEngineTag reports whether the local store can safely
	// install and recover a snapshot whose primary advertised remoteTag.
	AcceptsSnapshotEngineTag(remoteTag string) bool
}

// PinnedSnapshotStore is an optional extension of FileSnapshotStore that binds
// each pinned snapshot to a unique pinID so overlapping catchup sessions always
// read chunks from their own pinned snapshot files.
type PinnedSnapshotStore interface {
	// PinSnapshotWithHandle pins a committed snapshot at actualSnapLSN >=
	// minSnapLSN and returns an opaque pinID identifying that exact pin for
	// subsequent ReadSnapshotChunkForPin calls until unpin is invoked.
	PinSnapshotWithHandle(minSnapLSN uint64) (pinID uint64, actualSnapLSN uint64, files []SnapshotFile, unpin func(), err error)

	// ReadSnapshotChunkForPin reads from a file belonging to the exact snapshot
	// identified by pinID.
	ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error)
}

// ReusableSnapshotStore lets a follower keep completed copies of immutable
// snapshot files such as Pebble SSTs between catchup attempts.  during a long
// copy, new writes can fill the buffer of WAL records needed after the
// snapshot.  reusing files from the same database instance shortens the next
// copy so the follower spends less time accumulating new writes in its buffer.
type ReusableSnapshotStore interface {
	// SnapshotInstanceID returns a non-zero opaque identifier unique to the
	// current live database instance on a primary. It rotates whenever the
	// database is reopened, wiped, quarantined, or replaced by CommitInstall so
	// a follower never reuses files across distinct database instances.
	SnapshotInstanceID() uint64

	// IsImmutableSnapshotFile reports whether (family, name) is write-once
	// immutable within a single SnapshotInstanceID and safe to reuse across
	// catchup copy rounds.
	IsImmutableSnapshotFile(family SnapshotFileFamily, name string) bool

	// PruneSnapshotInstall removes every file in the active install staging
	// directory whose filename is not in keep, ensuring ResetFromSnapshot sees
	// the exact file set of the final snapshot manifest.
	PruneSnapshotInstall(keep map[string]struct{}) error
}
