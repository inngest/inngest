package queuev2

import (
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
)

var (
	// ErrEpochStale aliases partition.ErrStaleOwnershipEpoch for fencing callers.
	ErrEpochStale = partition.ErrStaleOwnershipEpoch

	// ErrNotPrimary is returned when a primary-only command is invoked on a follower.
	ErrNotPrimary = errors.New("queue/v2: replica is not primary")

	// ErrCorruptOp is returned when decoding a malformed WAL batch or operation.
	ErrCorruptOp = errors.New("queue/v2: corrupt wal operation")

	// ErrCorruptCheckpoint is returned when decoding or verifying a corrupt checkpoint.
	ErrCorruptCheckpoint = errors.New("queue/v2: corrupt checkpoint")

	// ErrColdSegmentMissing is returned when a live cold item references a missing coldlog segment.
	ErrColdSegmentMissing = errors.New("queue/v2: cold segment missing")

	// ErrCheckpointCutDiverged is returned when queue_v2_checkpoint.bin is ahead
	// of durable coldstore metadata (e.g., split-disk crash or skewed snapshot).
	// Wraps shard.ErrNeedsCatchup so shard recovery fails closed to catchup.
	ErrCheckpointCutDiverged = fmt.Errorf("queue/v2: checkpoint ahead of coldstore cut: %w", shard.ErrNeedsCatchup)

	// ErrMissingColdRow is returned by Scavenge when an expired, live,
	// non-canceled cold lease has no backing 0x7B index row on disk.
	// Wraps shard.ErrNeedsCatchup so callers escalate to catchup instead of
	// stranding inProg forever.
	ErrMissingColdRow = fmt.Errorf("queue/v2: leased cold row missing from index: %w", shard.ErrNeedsCatchup)
)
