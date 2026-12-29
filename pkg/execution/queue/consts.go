package queue

import (
	"time"
)

const (
	// PartitionSelectionMax caps the partitions returned by each sequential Redis
	// partition peek. A higher peek limit still increases the fetch, decode, and
	// paused-function checks performed before truncating the result to this cap.
	// Non-sequential peeks return all eligible partitions from the peek window.
	PartitionSelectionMax    = int64(100)
	PartitionPeekMax         = PartitionSelectionMax * 3
	AbsolutePartitionPeekMax = int64(1500)
	AccountPeekMax           = int64(30)

	// PartitionLeaseDuration dictates how long a worker holds the lease for
	// a partition.  This gives the worker a right to scan all queue items
	// for that partition to schedule the execution of jobs.
	//
	// Right now, this must be short enough to reduce contention but long enough
	// to account for the latency of peeking QueuePeekMax jobs from Redis.
	PartitionLeaseDuration = 4 * time.Second
	// PartitionRequeueExtension is the length of time that we extend a partition's
	// vesting time when requeueing by default.
	PartitionRequeueExtension = 30 * time.Second
	// PartitionRequeueMaxJitter is the maximum positive jitter added to default
	// partition requeues to avoid waking many idle partitions at the same time.
	PartitionRequeueMaxJitter = 30 * time.Second

	// PartitionConcurrencyLimitRequeueExtension is the length of time that a partition
	// is requeued if there is no global or partition(function) capacity because of
	// concurrency limits.
	//
	// This is short, as there are still functions that are due to run (ie vesting < now),
	// but long enough to reduce thrash.
	//
	// This means that jobs not started because of concurrency limits incur up to this amount
	// of additional latency.
	//
	// NOTE: This must be greater than PartitionLookahead
	// NOTE: This is the maximum latency introduced into concurrnecy limited partitions in the
	//       worst case.
	PartitionConcurrencyLimitRequeueExtension = 5 * time.Second
	PartitionSemaphoreLimitRequeueExtension   = 3 * time.Second
	PartitionThrottleLimitRequeueExtension    = 2 * time.Second // Must exceed PartitionLookahead or the next scan can retry immediately.
	PartitionPausedRequeueExtension           = 5 * time.Minute
	PartitionDeletedAccountRequeueExtension   = 7 * 24 * time.Hour
	PartitionLookahead                        = time.Second

	ShadowPartitionLeaseDuration  = 4 * time.Second // same as PartitionLeaseDuration
	BacklogNormalizeLeaseDuration = 4 * time.Second // same as PartitionLeaseDuration

	ShadowPartitionRefillCapacityReachedRequeueExtension = 1 * time.Second
	ShadowPartitionRefillPausedRequeueExtension          = 5 * time.Minute
	ShadowPartitionRefillDisabledRequeueExtension        = 5 * time.Second
	BacklogDefaultRequeueExtension                       = 2 * time.Second

	// default values
	DefaultQueuePeekMin  int64 = 300
	DefaultQueuePeekMax  int64 = 750
	AbsoluteQueuePeekMax int64 = 5000

	QueuePeekCurrMultiplier        int64 = 4 // threshold 25%
	QueuePeekEWMALen               int   = 10
	QueueLeaseDuration                   = 30 * time.Second
	QueueContinuationResultTimeout       = 10 * time.Minute
	QueueItemEarliestPeekTimeTTL         = 7 * 24 * time.Hour
	RoleLeaseDuration                    = 10 * time.Second
	RoleLeaseMax                         = 20 * time.Second
	ShardLeaseDuration                   = 10 * time.Second
	ShardLeaseMax                        = 20 * time.Second

	PriorityMax     uint = 0
	PriorityDefault uint = 5
	PriorityMin     uint = 9

	// FunctionStartScoreBufferTime is the grace period used to compare function start
	// times to edge enqueue times.
	FunctionStartScoreBufferTime = 10 * time.Second
)

const (
	AbsoluteShadowPartitionPeekMax int64 = 10 * ShadowPartitionPeekMaxBacklogs

	ShadowPartitionAccountPeekMax  = int64(30)
	ShadowPartitionPeekMax         = int64(300) // same as PartitionPeekMax for now
	ShadowPartitionPeekMinBacklogs = int64(10)
	ShadowPartitionPeekMaxBacklogs = int64(100)

	ShadowPartitionRequeueExtendedDuration = 3 * time.Second

	ShadowPartitionLookahead = 2 * PartitionLookahead

	BacklogForceRequeueMaxBackoff = 5 * time.Minute
)

const (
	// NormalizeAccountPeekMax sets the maximum number of accounts that can be peeked from the global normalization index.
	NormalizeAccountPeekMax = int64(30)
	// NormalizePartitionPeekMax sets the maximum number of backlogs that can be peeked from the shadow partition.
	NormalizePartitionPeekMax = int64(100)
	// NormalizeBacklogPeekMax sets the maximum number of items that can be peeked from a backlog during normalization.
	NormalizeBacklogPeekMax = int64(100) // same as ShadowPartitionPeekMax

	// BacklogRefillHardLimit sets the maximum number of items that can be refilled in a single backlogRefill operation.
	BacklogRefillHardLimit = int64(1000)

	// BacklogNormalizeHardLimit sets the batch size of items to be reenqueued into the appropriate backlogs durign normalization
	BacklogNormalizeHardLimit = int64(1000)
)

const (
	defaultNumWorkers                            = 100
	defaultNumShadowWorkers                      = 100
	defaultNumPartitionWorkers             int32 = 50
	defaultBacklogNormalizationWorkers           = 10
	defaultBacklogNormalizeConcurrency           = int64(20)
	defaultPartitionBacklogSizeConcurrency       = int64(20)
)

const (
	defaultPollTick                 = 10 * time.Millisecond
	defaultShadowPollTick           = 100 * time.Millisecond
	defaultBacklogNormalizePollTick = 250 * time.Millisecond

	defaultIdempotencyTTL = 12 * time.Hour
	DefaultConcurrency    = 1000 // TODO: add function to override.

	DefaultInstrumentInterval = 10 * time.Second

	NoConcurrencyLimit = -1
)

const (
	// dbReadTimeout is the maximum time to wait for database/config getter operations
	// like checking paused status or fetching partition constraints.
	DatabaseReadTimeout = 30 * time.Second
)

const (
	minWorkersFree = 5
)

const (
	ScavengePeekSize                 = 100
	ScavengeConcurrencyQueuePeekSize = 100
)
