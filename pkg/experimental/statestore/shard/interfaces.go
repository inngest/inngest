package shard

import (
	"context"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// VisibilityMode selects the progress a write needs before the caller can read
// its result under the v2 Committed Visibility Contract:
//
//	Staged → Committed → Visible → Materialized → Checkpointed
//
// A successful mutation response guarantees that every subsequent linearizable
// read observes the committed mutation (or a later mutation).  shard.Runtime
// coordinates WAL staging order, commit/truncate release, and Finish visibility
// gating while each engine owns its own overlay/staging and apply path:
//   - VisibilityCommitOverlay: visible in the engine's committed overlay once
//     committed; backing-store materialization runs asynchronously (KV).
//   - VisibilityApplied: visible once the engine applies the committed record
//     into in-memory state; cold/backing-store materialization runs
//     asynchronously (Queue and Idem).
type VisibilityMode uint8

const (
	// VisibilityCommitOverlay lets KV acknowledge writes once reads can see
	// the engine's committed overlay (Committed → Visible via overlay, async
	// Materialized).
	VisibilityCommitOverlay VisibilityMode = iota
	// VisibilityApplied waits for the engine to apply the record so Queue and
	// Idem callers observe the committed mutation (Committed → Visible via
	// apply, async cold/backing-store Materialized).
	VisibilityApplied
	// VisibilityPrimaryPreCommit makes Finish wait for commit on the run primary.
	// the primary already changed the hot slab, so Finish need not wait for the
	// background applier.  followers apply only committed records (A <= C).
	//
	// Deprecated: to be retired in Phase 6 when Run migrates to a committed
	// overlay; retained for record/engine until then.
	VisibilityPrimaryPreCommit
)

// String returns the human-readable name of m.
func (m VisibilityMode) String() string {
	switch m {
	case VisibilityCommitOverlay:
		return "CommitOverlay"
	case VisibilityApplied:
		return "Applied"
	case VisibilityPrimaryPreCommit:
		return "PrimaryPreCommit"
	default:
		return fmt.Sprintf("VisibilityMode(%d)", uint8(m))
	}
}

// AdmitKind classifies one item in a replicated batch passed to Staging.Admit.
type AdmitKind uint8

const (
	// AdmitEngineRecord is an engine-owned WAL mutation payload at LSN.
	AdmitEngineRecord AdmitKind = iota
	// AdmitShardReset is a RecShardReset resetting state to AnchorLSN.
	AdmitShardReset
	// AdmitShardTruncate is a RecShardTruncate discarding uncommitted records above AnchorLSN.
	AdmitShardTruncate
	// AdmitTermBarrier is a RecTermBarrier starting a new replication term at LSN.
	AdmitTermBarrier
)

// String returns the human-readable name of k.
func (k AdmitKind) String() string {
	switch k {
	case AdmitEngineRecord:
		return "EngineRecord"
	case AdmitShardReset:
		return "ShardReset"
	case AdmitShardTruncate:
		return "ShardTruncate"
	case AdmitTermBarrier:
		return "TermBarrier"
	default:
		return fmt.Sprintf("AdmitKind(%d)", uint8(k))
	}
}

// AdmitItem describes a record before it reaches the WAL.  AnchorLSN tells the
// engine which staged records a reset or truncation discards so later records
// can use the space.
type AdmitItem struct {
	Kind      AdmitKind
	LSN       uint64
	AnchorLSN uint64
	Payload   []byte
}

// ApplyResult reports the outcome of one Staging.Apply(upTo) step.
type ApplyResult struct {
	// AppliedThrough stops at the last complete record.  advancing past a
	// partial record would let a checkpoint skip the rest.
	AppliedThrough uint64
	// Partial means the next record needs more work.  the engine keeps its
	// resume position until apply finishes.
	Partial bool
	// NeedPersistedCommit requests a commit sync through this LSN.  the
	// engine needs that limit before it can spill records to free memory.
	NeedPersistedCommit uint64
	// Stalled requests a retry after a delay.  a temporary failure must leave
	// the shard available.
	Stalled bool
	// WaitingOnStage means apply stopped below upTo because a record below
	// upTo has its LSN and is not yet staged in the engine.  the stage wakes
	// the applier when it finishes, so a wake before that only repeats the pass.
	WaitingOnStage bool
	// Err is the underlying error, if any.
	Err error
}

// CheckpointResult reports the outcome of Engine.Checkpoint.
type CheckpointResult struct {
	// CoveredLSN is the highest LSN durably covered outside the WAL.
	CoveredLSN uint64
	// Deferred keeps the WAL floor in place until the engine can save a
	// complete checkpoint.
	Deferred bool
	// Err is the underlying error, if any.
	Err error
}

// Staging retains records in WAL order until apply completes or truncation
// discards them.  publish each waiting caller's result before releasing its
// record.  a partial record must retain its resume position across retries.
type Staging interface {
	// Admit checks the batch before append.  report a full overlay with false
	// and a nil error so the sender can retry.  malformed records require an
	// error.
	Admit(items []AdmitItem) (bool, error)
	// Add stages a record from replication or replay.  the record is already
	// in the WAL, so the budget check belongs in Admit.
	Add(lsn uint64, payload []byte) error
	// SetLastLSN includes control records so the engine cannot reuse their
	// LSNs.
	SetLastLSN(lsn uint64)
	// SetPersistedCommitLSN limits what the engine can write outside the WAL.
	SetPersistedCommitLSN(lsn uint64)
	// MinNonTruncatableLSN includes partial work and durable writes that the
	// engine cannot undo.
	MinNonTruncatableLSN() uint64
	// AdvanceCommit runs under the replicator lock.  it must publish the
	// commit point without applying records or waiting for disk I/O.
	AdvanceCommit(lsn uint64)
	// Apply processes a bounded prefix through the lesser of upTo and the
	// commit point.  the engine chooses the batch size so it can merge writes
	// to the same key.
	Apply(upTo uint64) ApplyResult
	// Truncate drops records above lsn and any resume position that belongs
	// to them.
	Truncate(lsn uint64)
	// Bytes returns the current memory usage of staged records in bytes.
	Bytes() int64
}

// Engine owns a shard's data and the files needed to recover it.
type Engine interface {
	// Staging returns the engine's active Staging handle.
	Staging() Staging
	// SpillForHeadroom frees memory for a retry.  writes to cold storage must
	// stay at or below persistedLSN.
	SpillForHeadroom(ctx context.Context, persistedLSN uint64) error
	// Checkpoint saves engine state through at most upTo.  use persistCommit
	// to confirm the WAL covers the selected records before saving them.
	Checkpoint(ctx context.Context, upTo uint64, persistCommit func(uint64) (uint64, error)) CheckpointResult
	// Recover returns the checkpoint LSN so replay starts with the first
	// missing record.
	Recover(ctx context.Context) (coveredLSN uint64, err error)
	// WipeLocal removes local engine files to prepare for an empty reset or
	// snapshot install.
	WipeLocal() error
	// ClassifyError tells the runtime which engine failures it can retry.
	ClassifyError(err error) (ErrorClass, bool)
	// Close releases all engine resources.
	Close() error
}

// BackgroundErrorChecker reports storage failures that occur after an engine
// call returns.
type BackgroundErrorChecker interface {
	BackgroundError() error
}

// LocalDataChecker detects engine files left behind when the WAL is
// empty.  those files require quarantine before replay.
type LocalDataChecker interface {
	HasLocalData() (bool, error)
}

// MaxPersistedLSNProvider includes cold blocks written after the
// checkpoint.  ignoring those blocks can hide a lost WAL segment.
type MaxPersistedLSNProvider interface {
	MaxPersistedLSN() uint64
}

// InstallMarkerStore keeps a marker on disk so a restart can detect an
// incomplete snapshot.
type InstallMarkerStore interface {
	HasInstallMarker() (bool, error)
	WriteInstallMarker() error
	RemoveInstallMarker() error
}

// LocalDataKeeper lets a shard that needs a snapshot keep its files until a
// primary starts to send one. Without it recovery deletes them, and a failure
// of all replicas at once can then delete the only copies.
type LocalDataKeeper interface {
	// KeepFS returns the directory for wipe.started, kept.json and the
	// private WAL. Nil means that the engine has no such directory.
	KeepFS() sys.FileStore
	// KeepLocal closes the files and clears in-memory state. It deletes nothing.
	KeepLocal() error
	// KeptSummary returns a strictly read-only summary of the engine's durable
	// checkpoint LSN and per-partition checkpoint LSNs (nil if the shard has no
	// partitions) WITHOUT opening partitions or mutating files on disk.
	KeptSummary() (checkpointLSN uint64, partitions map[string]uint64)
}

// InstallCompleteHook is optionally implemented by engines that keep an
// engine-local fatal error latch (such as Pebble background errors) that must
// survive failed or aborted installs and clear only after a verified snapshot
// install completes and removes its install marker.
type InstallCompleteHook interface {
	OnInstallComplete()
}

// StagingResetter is optionally implemented by Staging types that support
// resetting all watermarks (including appliedLSN and persistedLSN) to baseLSN
// on a RecShardReset below the prior applied LSN.
type StagingResetter interface {
	Reset(baseLSN uint64)
}

// StagingPersistedCommitNoDrainer is optionally implemented by Staging types
// that support raising persistedCommitLSN without synchronously draining
// deferred cold/disk maintenance work (safe on latency-critical replication
// ACK paths such as AppendReplicated).
type StagingPersistedCommitNoDrainer interface {
	SetPersistedCommitLSNNoDrain(lsn uint64)
}

// SnapshotCutManifest describes the expected snapshot anchor verified by
// SnapshotCutVerifier.VerifyCut after every installed file family is opened and
// strictly before RecShardReset is appended or the install marker is removed.
type SnapshotCutManifest struct {
	Term       uint64
	SnapLSN    uint64
	PrefixHash uint64
}

// SnapshotCutVerifier splits snapshot opening from cross-family cut
// verification so Runtime.ResetFromSnapshot invokes VerifyCut strictly after
// every installed file family is open and strictly before appending
// RecShardReset or removing the install marker.
type SnapshotCutVerifier interface {
	// OpenInstalledSnapshot opens every installed snapshot file family without
	// publishing WAL reset state or removing the install marker.  The returned
	// opened handle is passed directly to VerifyCut.
	OpenInstalledSnapshot(ctx context.Context, manifest SnapshotCutManifest) (opened any, err error)
	// VerifyCut verifies that opened covers manifest.SnapLSN and that every
	// opened family belongs to one consistent cut (for queue: CutID,
	// ColdIdxCommittedEpoch, and evicted counts and digests).  On failure it
	// must discard opened without mounting it.
	VerifyCut(ctx context.Context, manifest SnapshotCutManifest, opened any) (coveredLSN uint64, err error)
}

// ReplayPreparer lets the engine discard writes beyond the checkpoint after
// recovery verifies WAL coverage.  pruning them earlier can hide a missing
// segment.
type ReplayPreparer interface {
	PrepareForReplay(ctx context.Context) error
}

// Staged identifies one primary WAL record written by Log.Stage and awaiting
// commit completion in Log.Finish.
type Staged struct {
	ID       RecordID
	ResetGen uint64
	Append   wal.StagedAppend
	Record   wal.Record

	// ownsPayload is true when the runtime owns Record.Payload.  Finish then
	// gives that buffer to replication without a copy.
	ownsPayload bool
}

// Log keeps primary writes in WAL order while letting the engine release its
// locks during replication.
type Log interface {
	// Stage assigns an LSN under the caller's ordering lock.  keep the lock
	// until the overlay contains the record.
	Stage(payload []byte) (Staged, error)
	// Finish waits for a visible result.  release the engine locks first so
	// apply can finish.
	Finish(ctx context.Context, s Staged) error
	// WaitCommitted blocks until lsn is committed on the shard.
	WaitCommitted(ctx context.Context, lsn uint64) error
}
