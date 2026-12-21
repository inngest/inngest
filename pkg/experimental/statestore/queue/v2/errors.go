package queuev2

import (
	"errors"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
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
)
