package engine

import (
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
)

func init() {
	shard.RegisterErrorClassifier(ClassifyError)
}

// ClassifyError maps queue and queue/engine errors to their shard.ErrorClass.
func ClassifyError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}
	if errors.Is(err, ErrCorruptOp) ||
		errors.Is(err, ErrCorruptCheckpoint) ||
		errors.Is(err, ErrColdSegmentMissing) ||
		errors.Is(err, ErrApplyIncomplete) ||
		errors.Is(err, ErrReplayIncomplete) {
		return shard.ClassFatalStorage, true
	}
	if errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, ErrWaitAborted) ||
		errors.Is(err, ErrPreStageAbort) ||
		errors.Is(err, ErrCheckpointCutDiverged) ||
		errors.Is(err, ErrMissingColdRow) ||
		errors.Is(err, queue.ErrClosed) ||
		errors.Is(err, queue.ErrFenced) ||
		errors.Is(err, queue.ErrMutationOutcomeUnknown) ||
		errors.Is(err, queue.ErrNeedCatchup) ||
		errors.Is(err, queue.ErrSuffixAlreadyApplied) {
		return shard.ClassRuntimeControl, true
	}
	if errors.Is(err, ErrWaitTimeout) ||
		errors.Is(err, queue.ErrOverlayFull) ||
		errors.Is(err, queue.ErrArenaFull) {
		return shard.ClassTransient, true
	}
	if errors.Is(err, ErrEpochStale) ||
		errors.Is(err, queue.ErrNotFound) ||
		errors.Is(err, queue.ErrDuplicateItem) ||
		errors.Is(err, queue.ErrIdempotentDuplicate) ||
		errors.Is(err, queue.ErrInvalidLease) ||
		errors.Is(err, queue.ErrInvalidLeaseToken) ||
		errors.Is(err, queue.ErrItemLeased) ||
		errors.Is(err, queue.ErrInvalidArg) ||
		errors.Is(err, queue.ErrCanceled) ||
		errors.Is(err, queue.ErrNotFenced) ||
		errors.Is(err, queue.ErrTruncateBelowCommitted) ||
		errors.Is(err, queue.ErrSingletonExists) ||
		errors.Is(err, queue.ErrRunNotTracked) {
		return shard.ClassCallerValidation, true
	}
	return shard.ClassNone, false
}

var (
	// ErrEpochStale aliases partition.ErrStaleOwnershipEpoch for fencing callers.
	ErrEpochStale = partition.ErrStaleOwnershipEpoch

	// ErrNotPrimary is returned when a primary-only command is invoked on a follower.
	ErrNotPrimary = errors.New("queue/engine: replica is not primary")

	// ErrCorruptOp is returned when decoding a malformed WAL batch or operation.
	ErrCorruptOp = errors.New("queue/engine: corrupt wal operation")

	// ErrCorruptCheckpoint is returned when decoding or verifying a corrupt checkpoint.
	ErrCorruptCheckpoint = errors.New("queue/engine: corrupt checkpoint")

	// ErrColdSegmentMissing is returned when a live cold item references a missing coldlog segment.
	ErrColdSegmentMissing = errors.New("queue/engine: cold segment missing")

	// ErrCheckpointCutDiverged is returned when queue_v2_checkpoint.bin is ahead
	// of durable coldstore metadata (e.g., split-disk crash or skewed snapshot).
	// Wraps shard.ErrNeedsCatchup so shard recovery fails closed to catchup.
	ErrCheckpointCutDiverged = fmt.Errorf("queue/engine: checkpoint ahead of coldstore cut: %w", shard.ErrNeedsCatchup)

	// ErrMissingColdRow is returned by Scavenge when an expired, live,
	// non-canceled cold lease has no backing 0x7B index row on disk.
	// Wraps shard.ErrNeedsCatchup so callers escalate to catchup instead of
	// stranding inProg forever.
	ErrMissingColdRow = fmt.Errorf("queue/engine: leased cold row missing from index: %w", shard.ErrNeedsCatchup)
)
