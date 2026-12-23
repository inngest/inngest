package queue

import (
	"errors"
	"fmt"

	"github.com/oklog/ulid/v2"
)

var ErrQueueItemThrottled = fmt.Errorf("queue item throttled")

// ErrDebounceNotFound is returned by DebounceOperations when the requested
// debounce item or pointer is missing on the shard.
var ErrDebounceNotFound = fmt.Errorf("debounce not found")

func NewKeyError(err error, key string) error {
	return KeyError{
		cause: err,
		key:   key,
	}
}

// KeyError is an error string which represents the custom key used when returning a
// concurrency or throttled error.  The ErrQueueItemThrottled error must wrap this KeyError
// to embed the key directly in the top-level error class.
type KeyError struct {
	key   string
	cause error
}

func (k KeyError) Cause() error {
	return k.cause
}

func (k KeyError) Error() string {
	return k.cause.Error()
}

func (k KeyError) Unwrap() error {
	return k.cause
}

// QueueItemExistsError is a wrapper for ErrQueueItemExists.
// RunID is the owning run of the existing item, or nil
// when the duplicate is a post-dequeue tombstone.
type QueueItemExistsError struct {
	JobID string
	RunID *ulid.ULID
}

func (e QueueItemExistsError) Error() string { return ErrQueueItemExists.Error() }
func (e QueueItemExistsError) Unwrap() error { return ErrQueueItemExists }

// QueueItemExists returns a QueueItemExistsError. Pass nil runID when the
// duplicate is a tombstone with no live runID.
func QueueItemExists(jobID string, runID *ulid.ULID) error {
	return QueueItemExistsError{JobID: jobID, RunID: runID}
}

var (
	ErrQueueItemExists               = fmt.Errorf("queue item already exists")
	ErrQueueItemNotFound             = fmt.Errorf("queue item not found")
	ErrQueueItemAlreadyLeased        = fmt.Errorf("queue item already leased")
	ErrQueueItemLeaseMismatch        = fmt.Errorf("item lease does not match")
	ErrQueueItemNotLeased            = fmt.Errorf("queue item is not leased")
	ErrConditionalRequeueUnsupported = fmt.Errorf("conditional requeue requires a direct Redis shard")
	ErrQueuePeekMaxExceedsLimits     = fmt.Errorf("peek exceeded the maximum limit of %d", AbsoluteQueuePeekMax)
	ErrQueueItemSingletonExists      = fmt.Errorf("singleton item already exists")
	ErrSingletonMigrationConflict    = fmt.Errorf("singleton migration is owned by another migration")
	ErrSingletonMigrationInProgress  = fmt.Errorf("singleton migration in progress; retry scheduling")
	ErrPriorityTooLow                = fmt.Errorf("priority is too low")
	ErrPriorityTooHigh               = fmt.Errorf("priority is too high")
	ErrPartitionNotFound             = fmt.Errorf("partition not found")
	ErrPartitionAlreadyLeased        = fmt.Errorf("partition already leased")
	ErrPartitionLeaseMismatch        = fmt.Errorf("partition lease no longer owned")
	ErrPartitionPeekMaxExceedsLimits = fmt.Errorf("peek exceeded the maximum limit of %d", PartitionPeekMax)
	ErrAccountPeekMaxExceedsLimits   = fmt.Errorf("account peek exceeded the maximum limit of %d", AccountPeekMax)
	ErrPartitionGarbageCollected     = fmt.Errorf("partition garbage collected")
	ErrPartitionPaused               = fmt.Errorf("partition is paused")
	ErrRoleAlreadyLeased             = fmt.Errorf("role already leased")
	ErrRoleLeaseExceedsLimits        = fmt.Errorf("role lease duration exceeds the maximum of %d seconds", int(RoleLeaseMax.Seconds()))

	ErrAllShardsAlreadyLeased  = fmt.Errorf("all shards in the group are fully allocated")
	ErrShardLeaseNotFound      = fmt.Errorf("shard lease not found")
	ErrShardLeaseExpired       = fmt.Errorf("cannot renew expired shard lease")
	ErrShardLeaseExceedsLimits = fmt.Errorf("shard lease duration exceeds the maximum of %d seconds", int(ShardLeaseMax.Seconds()))

	ErrPartitionConcurrencyLimit = fmt.Errorf("at partition concurrency limit")
	ErrAccountConcurrencyLimit   = fmt.Errorf("at account concurrency limit")

	// ErrSystemConcurrencyLimit represents a concurrency limit for system partitions
	ErrSystemConcurrencyLimit = fmt.Errorf("at system concurrency limit")

	// ErrConcurrencyLimitCustomKey represents a concurrency limit being hit for *some*, but *not all*
	// jobs in a queue, via custom concurrency keys which are evaluated to a specific string.
	ErrConcurrencyLimitCustomKey = fmt.Errorf("at concurrency limit")

	// ErrSemaphoreLimit represents a semaphore capacity limit for a specific queue item.
	// app semaphores are on every item of a connect app, so the iterator stops on the
	// first hit.  fn and fnkey semaphores are only on start items, so the iterator skips
	// the item and keeps scanning.
	ErrSemaphoreLimit = fmt.Errorf("at semaphore capacity limit")
)

var (
	ErrShadowPartitionAlreadyLeased               = fmt.Errorf("shadow partition already leased")
	ErrShadowPartitionLeaseNotFound               = fmt.Errorf("shadow partition lease not found")
	ErrShadowPartitionNotFound                    = fmt.Errorf("shadow partition not found")
	ErrShadowPartitionPaused                      = fmt.Errorf("shadow partition refill is disabled")
	ErrShadowPartitionBacklogPeekMaxExceedsLimits = fmt.Errorf("shadow partition backlog peek exceeded the maximum limit of %d", ShadowPartitionPeekMaxBacklogs)
	ErrShadowPartitionPeekMaxExceedsLimits        = fmt.Errorf("shadow partition peek exceeded the maximum limit of %d", ShadowPartitionPeekMax)
	ErrShadowPartitionAccountPeekMaxExceedsLimits = fmt.Errorf("account peek with shadow partitions exceeded the maximum limit of %d", ShadowPartitionAccountPeekMax)
)

var (
	ErrProcessNoCapacity               = fmt.Errorf("no capacity")
	ErrProcessMissingDispatch          = fmt.Errorf("missing dispatch function")
	ErrQueueScannerMissingLeaser       = fmt.Errorf("missing queue scanner leaser")
	ErrProcessStopIterator             = fmt.Errorf("stop iterator")
	ErrProcessNoUserConstraintCapacity = fmt.Errorf("no user constraint capacity: %w", ErrProcessStopIterator)
)

var (
	ErrBacklogNormalizationLeaseExpired     = fmt.Errorf("backlog normalization lease expired")
	ErrBacklogAlreadyLeasedForNormalization = fmt.Errorf("backlog already leased for normalization")
)

var ErrQueueShardNotFound = fmt.Errorf("could not find queue shard for the specified name")

// ErrQueueShardUnavailable is returned for a queue shard that is configured
// but not connected.  the shard connects again in the background, so the
// caller must retry the work later and must not drop it.
var ErrQueueShardUnavailable = fmt.Errorf("queue shard unavailable")

func ShardLeaseRenewalRetryableError(err error) bool {
	switch {
	case errors.Is(err, ErrShardLeaseNotFound):
		return false
	case errors.Is(err, ErrShardLeaseExpired):
		return false
	}
	return true
}
