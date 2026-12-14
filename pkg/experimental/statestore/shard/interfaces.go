package shard

import (
	"context"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// VisibilityMode defines where reads observe committed writes and what LSN
// gates mutation acknowledgment and primary unfence readiness.
type VisibilityMode uint8

const (
	// VisibilityCommitOverlay means reads observe committed writes directly from
	// the in-memory overlay once C covers the record, while engine apply (A) may
	// lag behind C (used by KV).
	VisibilityCommitOverlay VisibilityMode = iota
	// VisibilityApplied means reads observe committed writes only after engine
	// application (A) completes for the record (used by Queue, Runs, and Idem).
	VisibilityApplied
)

// String returns the human-readable name of m.
func (m VisibilityMode) String() string {
	switch m {
	case VisibilityCommitOverlay:
		return "CommitOverlay"
	case VisibilityApplied:
		return "Applied"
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

// AdmitItem represents one record in a replicated batch for pre-WAL budget
// admission and payload validation.
//
// For AdmitShardReset and AdmitShardTruncate, AnchorLSN is the target anchor
// LSN (records with LSN > AnchorLSN are discarded by the control record;
// AnchorLSN == 0 discards all pre-existing staged records).
type AdmitItem struct {
	Kind      AdmitKind
	LSN       uint64
	AnchorLSN uint64
	Payload   []byte
}

// ApplyResult reports the outcome of one Staging.Apply(upTo) step.
type ApplyResult struct {
	// AppliedThrough is the highest LSN completely applied to engine state.
	// It satisfies old A <= AppliedThrough <= C and stops before any partially
	// applied record.
	AppliedThrough uint64
	// Partial is true when the next record has been partly applied and retains
	// an in-memory resume position (so A stopped before it and Checkpoint must
	// defer until it completes).
	Partial bool
	// NeedPersistedCommit, when non-zero, signals that Apply hit a headroom
	// limit (e.g. queue ErrArenaFull) and needs the runtime to persist commit up
	// to this LSN, call SetPersistedCommitLSN, call Engine.SpillForHeadroom, and
	// retry Apply.
	NeedPersistedCommit uint64
	// Stalled is true when Apply encountered a transient error (e.g. cold index
	// draining/stale); the runtime retries with backoff and tracks ApplyStalled
	// without latching UnhealthyError.
	Stalled bool
	// Err is the underlying error, if any.
	Err error
}

// CheckpointResult reports the outcome of Engine.Checkpoint.
type CheckpointResult struct {
	// CoveredLSN is the highest LSN durably covered outside the WAL.
	CoveredLSN uint64
	// Deferred is a normal control result (not an error) indicating that a
	// record is partly applied or cold work must run again; the reclaim pass
	// finishes cleanly without error and without latching health.
	Deferred bool
	// Err is the underlying error, if any.
	Err error
}

// Staging holds the staged records of one shard and drives commit promotion,
// bounded engine application, and uncommitted suffix truncation.
//
// Implementations must preserve the Staging invariants in shard/doc.go:
//   - No record leaves before it is completely applied.
//   - AdvanceCommit performs zero disk I/O and zero engine Apply work.
//   - Apply processes a bounded prefix of committed records in LSN order (the
//     engine chooses the batch bound, preserving multi-LSN batching and same-key
//     coalescing).
//   - Truncate clears any partial-apply resume position and drops records above lsn.
type Staging interface {
	// Admit validates payloads and checks memory budget BEFORE WAL append.
	// Mixed batches containing AdmitShardReset or AdmitShardTruncate account for
	// earlier in-batch records dropped by the control record.
	// Returns (true, nil) when admitted, (false, nil) when over budget, or
	// (false, err) when a payload is malformed.
	Admit(items []AdmitItem) (bool, error)
	// Add enqueues one replicated or replayed WAL payload at lsn after WAL
	// append without enforcing the admission budget.
	Add(lsn uint64, payload []byte) error
	// SetLastLSN monotonically raises the last-seen LSN floor for non-engine
	// records (e.g. RecTermBarrier, RecShardReset) so version generators never
	// regress.
	SetLastLSN(lsn uint64)
	// SetPersistedCommitLSN monotonically raises the WAL-persisted commit
	// watermark that gates cold spills, flushes, and pending cold ops.
	SetPersistedCommitLSN(lsn uint64)
	// MinNonTruncatableLSN returns the lowest LSN below which engine state
	// cannot be truncated (incorporating applied, persisted commit, checkpoint,
	// partial-apply, and persisted cold watermarks).
	MinNonTruncatableLSN() uint64
	// AdvanceCommit monotonically raises the in-memory commit point to at least
	// lsn without performing disk I/O or engine Apply work.
	AdvanceCommit(lsn uint64)
	// Apply drains a bounded prefix of committed staged records up to min(upTo, C)
	// in LSN order and returns the highest completely applied LSN and status.
	Apply(upTo uint64) ApplyResult
	// Truncate drops every uncommitted staged record with LSN > lsn and clears
	// any partial-apply resume position above lsn.
	Truncate(lsn uint64)
	// Bytes returns the current memory usage of staged records in bytes.
	Bytes() int64
}

// Engine is the storage engine contract driven by shard.Runtime.
type Engine interface {
	// Staging returns the engine's active Staging handle.
	Staging() Staging
	// SpillForHeadroom frees hot memory (e.g. spilling committed queue items up
	// to persistedLSN to cold storage) after the runtime persisted commit in
	// response to ApplyResult.NeedPersistedCommit.
	SpillForHeadroom(ctx context.Context, persistedLSN uint64) error
	// Checkpoint durably flushes/checkpoints engine state outside the WAL up to
	// at most upTo. persistCommit allows the engine to ask the runtime to persist
	// a commit watermark inside its checkpoint cut without calling the WAL
	// directly.
	Checkpoint(ctx context.Context, upTo uint64, persistCommit func(uint64) (uint64, error)) CheckpointResult
	// Recover opens/recovers durable engine state on startup and returns the
	// durable covered checkpoint LSN (K).
	Recover(ctx context.Context) (coveredLSN uint64, err error)
	// WipeLocal removes local engine files to prepare for an empty reset or
	// snapshot install.
	WipeLocal() error
	// ClassifyError maps engine-specific errors to their ErrorClass without
	// requiring package shard to import the engine package.
	ClassifyError(err error) (ErrorClass, bool)
	// Close releases all engine resources.
	Close() error
}

// BackgroundErrorChecker is an optional Engine capability reporting fatal
// asynchronous storage errors (such as Pebble background compaction errors or
// async cold-store write failures).
type BackgroundErrorChecker interface {
	BackgroundError() error
}

// LocalDataChecker is an optional Engine capability reporting whether durable
// engine files exist on disk (used during recovery step 1 to quarantine when
// WAL DurableLSN == 0 while the engine has local data).
type LocalDataChecker interface {
	HasLocalData() (bool, error)
}

// MaxPersistedLSNProvider is an optional Engine capability reporting the
// highest LSN persisted to external engine storage (e.g. spilled cold blocks
// ahead of the last checkpoint K) for recovery step 1 WAL-loss detection.
type MaxPersistedLSNProvider interface {
	MaxPersistedLSN() uint64
}

// InstallMarkerStore is an optional Engine capability managing the durable
// install/quarantine marker file on disk.
type InstallMarkerStore interface {
	HasInstallMarker() (bool, error)
	WriteInstallMarker() error
	RemoveInstallMarker() error
}

// ReplayPreparer is an optional Engine capability invoked during startup
// recovery strictly after WAL-loss quarantine and missing-prefix coverage
// checks succeed and before WAL replay begins (e.g. to prune post-checkpoint
// cold writes to the winning checkpoint cut).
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
}

// Log is the shard's replicated WAL boundary seen by primary engine mutations.
// It unifies kvstore/engine.Log and queue/engine.Log behind RecordID.
type Log interface {
	// Stage appends one encoded mutation payload into the WAL without waiting
	// for disk fsync. The caller holds its ordering lock across Stage so WAL LSN
	// order matches staged overlay order without gaps.
	Stage(payload []byte) (Staged, error)
	// Finish waits until s is committed (and visible according to the engine's
	// VisibilityMode). Callers invoke Finish without holding engine locks.
	Finish(ctx context.Context, s Staged) error
	// WaitCommitted blocks until lsn is committed on the shard.
	WaitCommitted(ctx context.Context, lsn uint64) error
}
