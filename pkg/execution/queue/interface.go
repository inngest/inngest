package queue

import (
	"context"
	"iter"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/util"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
)

type DequeueOptionFn func(o *DequeueOptions)

type DequeueOptions struct {
	// CapacityLeased reports that the processed item held a Constraint API
	// capacity lease which the processor releases after this mutation. Shards
	// that wake parked partitions on capacity release should wait for
	// CapacityReleaseNotifier.CapacityReleased instead of waking at dequeue.
	CapacityLeased bool
	// MatchItemLease requires the stored lease to match the item's live lease.
	MatchItemLease bool
}

// DequeueCapacityLeased marks the dequeued item as holding a capacity lease
// that will be released after the dequeue completes.
func DequeueCapacityLeased() DequeueOptionFn {
	return func(o *DequeueOptions) { o.CapacityLeased = true }
}

// DequeueMatchItemLease checks the item's live lease atomically with deletion.
// A missing, replaced or expired lease leaves the item intact.
func DequeueMatchItemLease() DequeueOptionFn {
	return func(o *DequeueOptions) { o.MatchItemLease = true }
}

type RequeueOptions struct {
	// CapacityLeased has the same meaning as DequeueOptions.CapacityLeased.
	CapacityLeased bool
	// MatchItemLease requires the stored lease to match the item's lease.
	// A nil item lease requires no stored lease; expired matching leases are allowed.
	MatchItemLease bool

	// ExpiredCapacityLeasePartition restricts requeue to an expired refill
	// reservation while holding this partition lease. Ineligible or stale
	// snapshots are left unchanged. Only direct Redis shards support it.
	ExpiredCapacityLeasePartition *ulid.ULID
}

// RequeueIfExpiredCapacityLease conditionally repairs a ready item without
// overwriting a newer generation, capacity reservation, or live item lease.
// It also requires key queues and capacity-lease repair to remain enabled. A failed item
// condition is a no-op; lost partition ownership returns ErrPartitionLeaseMismatch.
func RequeueIfExpiredCapacityLease(partitionLeaseID ulid.ULID) RequeueOptionFn {
	return func(o *RequeueOptions) { o.ExpiredCapacityLeasePartition = &partitionLeaseID }
}

// RequeueCapacityLeased marks the requeued item as holding a capacity lease
// that will be released after the requeue completes.
func RequeueCapacityLeased() RequeueOptionFn {
	return func(o *RequeueOptions) { o.CapacityLeased = true }
}

// RequeueMatchItemLease checks the item's observed lease atomically before
// requeueing. Expired leases are allowed; a nil item lease requires no stored lease.
func RequeueMatchItemLease() RequeueOptionFn {
	return func(o *RequeueOptions) { o.MatchItemLease = true }
}

type RequeueOptionFn func(o *RequeueOptions)

// CapacityReleaseNotifier is an optional QueueShard extension. The processor
// calls CapacityReleased after the Constraint API has confirmed the release of
// the capacity lease held by a processed item. A shard that wakes partitions
// parked on a user constraint should emit that wakeup here: the item leaves
// the queue (Dequeue/Requeue) before its capacity is released, so a wakeup
// emitted at dequeue time can be consumed while the constraint is still full,
// which parks the partition again for its full retry delay with no further
// wakeup once the capacity does free.
type CapacityReleaseNotifier interface {
	CapacityReleased(ctx context.Context, item QueueItem)
}

type LeaseOptions struct {
	Backlog         QueueBacklog
	ShadowPartition QueueShadowPartition
	Constraints     PartitionConstraintConfig
}

func LeaseBacklog(b QueueBacklog) LeaseOptionFn {
	return func(o *LeaseOptions) {
		o.Backlog = b
	}
}

func LeaseShadowPartition(sp QueueShadowPartition) LeaseOptionFn {
	return func(o *LeaseOptions) {
		o.ShadowPartition = sp
	}
}

func LeaseConstraints(constraints PartitionConstraintConfig) LeaseOptionFn {
	return func(o *LeaseOptions) {
		o.Constraints = constraints
	}
}

type LeaseOptionFn func(o *LeaseOptions)

type ExtendLeaseOptions struct{}

type ExtendLeaseOptionFn func(o *ExtendLeaseOptions)

type PartitionLeaseOptions struct{}

type PartitionLeaseOpt func(o *PartitionLeaseOptions)

type KeyQueueProcessor interface {
	ScanShadowPartitions(ctx context.Context, until time.Time, qspc chan ShadowPartitionChanMsg) error
	ProcessShadowPartition(ctx context.Context, shadowPart *QueueShadowPartition, continuationCount uint) error
	ProcessShadowPartitionBacklog(
		ctx context.Context,
		shadowPart *QueueShadowPartition,
		backlog *QueueBacklog,
		refillUntil time.Time,
		constraints PartitionConstraintConfig,
	) (*BacklogRefillResult, enums.QueueConstraint, error)
	NormalizeBacklog(ctx context.Context, backlog *QueueBacklog, sp *QueueShadowPartition, latestConstraints PartitionConstraintConfig) error
	NormalizeItem(
		ctx context.Context,
		sp *QueueShadowPartition,
		latestConstraints PartitionConstraintConfig,
		sourceBacklog *QueueBacklog,
		item QueueItem,
	) (QueueItem, error)
	BacklogRefillConstraintCheck(
		ctx context.Context,
		shadowPart *QueueShadowPartition,
		backlog *QueueBacklog,
		constraints PartitionConstraintConfig,
		items []*QueueItem,
		operationIdempotencyKey string,
		now time.Time,
		keyQueuesEnabled bool,
	) (*BacklogRefillConstraintCheckResult, error)
}

type QueueProcessor interface {
	KeyQueueProcessor

	// Run is a blocking function which listens to the queue and executes the
	// given function each time a new Item becomes available.
	//
	// If the error from RunFunc is of type QuitError, the Run function will
	// always requeue the job as a retry and terminate.
	//
	// If the error from RunFunc is of type RetryableError, the job will be
	// re-enqueued if Retryable() returns true. For all other errors, the
	// job will automatically be retried.
	Run(context.Context, RunFunc) error

	Queue() Queue
	Shard() QueueShard
	Clock() clockwork.Clock
	Semaphore() util.TrackingSemaphore
	Options() *QueueOptions
	Workers() chan ProcessItem

	ShadowPartitionWorkers() chan ShadowPartitionChanMsg
	AddShadowContinue(ctx context.Context, p *QueueShadowPartition, ctr uint)
	GetShadowContinuations() map[string]ShadowContinuation
	ClearShadowContinuations()

	ItemLeaseConstraintCheck(
		ctx context.Context,
		shadowPart *QueueShadowPartition,
		backlog *QueueBacklog,
		constraints PartitionConstraintConfig,
		item *QueueItem,
		now time.Time,
	) (ItemLeaseConstraintCheckResult, error)

	ProcessItem(
		ctx context.Context,
		i ProcessItem,
		f RunFunc,
	) (ProcessItemResult, error)
	ProcessPartition(ctx context.Context, p *QueuePartition, continuationCount uint, randomOffset bool, dispatch DispatchFunc) error
}

// SingletonOperations is the per-shard surface for singleton lock state.
// Construct singleton clients against a shard resolved through ShardRegistry.
type SingletonOperations interface {
	// SingletonGetRunID returns the run ID currently holding the singleton
	// lock for key, or nil if no lock is held.
	SingletonGetRunID(ctx context.Context, scope Scope, key string) (*ulid.ULID, error)
	// SingletonReleaseRunID atomically gets and deletes the singleton lock
	// for key, returning the released run ID or nil if no lock was held.
	SingletonReleaseRunID(ctx context.Context, scope Scope, key string) (*ulid.ULID, error)
}

// SingletonMigrationOperations protects singleton ownership while a function's
// jobs are split across queue shards. It is optional so an unsupported shard
// fails migration before any items are copied.
type SingletonMigrationOperations interface {
	// BeginSingletonMigration is idempotent for migrationID. Holds are durable:
	// a crash or an expired scanner lock must not release singleton ownership.
	BeginSingletonMigration(ctx context.Context, scope Scope, migrationID string) error
	// SingletonMigrationSourceDrained proves this shard owns no remaining work,
	// including backlogs and expired leases awaiting recovery. Destination-owned
	// work in a shared database must not count as source work.
	SingletonMigrationSourceDrained(ctx context.Context, scope Scope) (bool, error)
	// FinishSingletonMigration reconciles a bounded page of deferred releases.
	// Call only after source jobs and leases have drained; repeat until done.
	// A different migrationID cannot remove another migration's protection.
	FinishSingletonMigration(ctx context.Context, scope Scope, migrationID string) (done bool, err error)
}

// SingletonMigrationRunProtector registers durable ownership and cleanup for
// Redis runs still executing on the source, even if no job reaches destination.
type SingletonMigrationRunProtector interface {
	ProtectSingletonMigrationRun(ctx context.Context, scope Scope, migrationID, key string, runID ulid.ULID) error
}

// SingletonAdmissionOperations checks migration protection atomically with the
// skip/cancel lock decision, without adding a scheduling round trip.
type SingletonAdmissionOperations interface {
	SingletonAdmission(ctx context.Context, scope Scope, key string, mode enums.SingletonMode) (*ulid.ULID, error)
}

// DebounceUpdateStatus describes the outcome of DebounceUpdate.
type DebounceUpdateStatus int

const (
	// DebounceUpdateOK indicates the debounce was updated; the returned TTL
	// (in seconds) is the new lifetime to requeue against.
	DebounceUpdateOK DebounceUpdateStatus = iota
	// DebounceUpdateInProgress indicates the debounce has begun executing
	// or is just about to; the caller should retry.
	DebounceUpdateInProgress
	// DebounceUpdateOutOfOrder indicates a newer event has already updated
	// the debounce; the caller should drop the update.
	DebounceUpdateOutOfOrder
	// DebounceUpdateNotFound indicates the timeout queue item is missing;
	// the caller should enqueue a fresh timeout job. Implementations may
	// return ttlSeconds when they can preserve the debounce's capped timeout.
	DebounceUpdateNotFound
)

// DebounceStartStatus describes the outcome of DebounceStartExecution.
type DebounceStartStatus int

const (
	// DebounceStartStarted indicates execution started successfully.
	DebounceStartStarted DebounceStartStatus = iota
	// DebounceStartMigrating indicates a concurrent migration disabled
	// execution on this shard; the caller must abort.
	DebounceStartMigrating
)

// DebounceOperations is the per-shard surface for debounce state. Each
// debounce lives on a single shard alongside its timeout queue item; route
// to the right shard via ShardRegistry before invoking these.
type DebounceOperations interface {
	// DebounceCreate atomically creates a new debounce for scope/key. If a
	// debounce already exists, it returns the existing debounce ID and
	// no error.
	DebounceCreate(ctx context.Context, scope Scope, key string, debounceID ulid.ULID, item []byte, ttl time.Duration) (existingID *ulid.ULID, err error)

	// DebounceUpdate atomically updates the currently pending debounce.
	// On status DebounceUpdateOK, ttlSeconds is the new TTL to requeue
	// against. Other statuses describe special outcomes; ttlSeconds is
	// undefined for those.
	DebounceUpdate(ctx context.Context, scope Scope, key string, debounceID ulid.ULID, item []byte, ttl time.Duration, jobID string, now time.Time, eventTimestamp int64) (ttlSeconds int64, status DebounceUpdateStatus, err error)

	// DebounceStartExecution atomically begins execution of a debounce,
	// rotating the pointer to newDebounceID.
	DebounceStartExecution(ctx context.Context, scope Scope, key string, newDebounceID, debounceID ulid.ULID) (DebounceStartStatus, error)

	// DebouncePrepareMigration atomically replaces the debounce pointer
	// with fakeDebounceID to disable execution on this shard, returning
	// the existing debounce ID, timeout (millis), and pointer TTL so the
	// caller can re-create or restore the debounce on another shard.
	// Returns (nil, 0, 0, nil) when no debounce exists.
	DebouncePrepareMigration(ctx context.Context, scope Scope, key string, fakeDebounceID ulid.ULID) (existingID *ulid.ULID, timeoutMillis int64, pointerTTL time.Duration, err error)

	// DebounceGetItem retrieves the serialized debounce item from the
	// hash. Returns ErrDebounceNotFound when absent.
	DebounceGetItem(ctx context.Context, scope Scope, debounceID ulid.ULID) ([]byte, error)

	// DebounceDeleteItems removes one or more debounce items from the
	// hash. A no-op on an empty list.
	DebounceDeleteItems(ctx context.Context, scope Scope, debounceIDs ...ulid.ULID) error

	// DebounceDeleteMigratingFlag clears the in-progress migration flag
	// for debounceID.
	DebounceDeleteMigratingFlag(ctx context.Context, scope Scope, debounceID ulid.ULID) error

	// DebounceGetPointer reads the current debounce ID for scope/key.
	// Returns ErrDebounceNotFound when no debounce is active.
	DebounceGetPointer(ctx context.Context, scope Scope, key string) (string, error)

	// DebounceSetPointer sets the pointer for scope/key, optionally
	// preserving the previous TTL when ttl is greater than zero.
	DebounceSetPointer(ctx context.Context, scope Scope, key string, debounceID ulid.ULID, ttl time.Duration) error

	// DebounceDeletePointer removes the pointer for scope/key.
	DebounceDeletePointer(ctx context.Context, scope Scope, key string) error
}

// PeekOperations is the per-shard surface for queue peeking.
type PeekOperations interface {
	Peek(ctx context.Context, partition *QueuePartition, until time.Time, limit int64) ([]*QueueItem, error)
	PeekRandom(ctx context.Context, partition *QueuePartition, until time.Time, limit int64) ([]*QueueItem, error)
	PartitionPeek(ctx context.Context, sequential bool, until time.Time, limit int64) ([]*QueuePartition, error)
	PeekEWMA(ctx context.Context, fnID uuid.UUID) (int64, error)
	SetPeekEWMA(ctx context.Context, fnID *uuid.UUID, val int64) error
	AccountPeek(ctx context.Context, sequential bool, until time.Time, limit int64) ([]uuid.UUID, error)
	PeekAccountPartitions(
		ctx context.Context,
		accountID uuid.UUID,
		peekLimit int64,
		peekUntil time.Time,
		sequential bool,
	) ([]*QueuePartition, error)
}

// ShadowProcessingOperations is the per-shard surface for shadow partition,
// backlog, and backlog normalization processing.
type ShadowProcessingOperations interface {
	LeaseBacklogForNormalization(ctx context.Context, bl *QueueBacklog) error
	ExtendBacklogNormalizationLease(ctx context.Context, now time.Time, bl *QueueBacklog) error

	ShadowPartitionRequeue(ctx context.Context, sp *QueueShadowPartition, requeueAt *time.Time) error
	ShadowPartitionLease(ctx context.Context, sp *QueueShadowPartition, duration time.Duration) (*ulid.ULID, error)
	ShadowPartitionExtendLease(ctx context.Context, sp *QueueShadowPartition, leaseID ulid.ULID, duration time.Duration) (*ulid.ULID, error)

	BacklogPrepareNormalize(ctx context.Context, b *QueueBacklog, sp *QueueShadowPartition) error
	BacklogRefill(
		ctx context.Context,
		b *QueueBacklog,
		sp *QueueShadowPartition,
		refillUntil time.Time,
		refillItems []string,
		options ...BacklogRefillOptionFn,
	) (*BacklogRefillResult, error)
	BacklogRequeue(ctx context.Context, backlog *QueueBacklog, sp *QueueShadowPartition, requeueAt time.Time) error
	ShadowPartitionPeekNormalizeBacklogs(ctx context.Context, sp *QueueShadowPartition, limit int64) ([]*QueueBacklog, error)
	BacklogNormalizePeek(ctx context.Context, b *QueueBacklog, limit int64) (*PeekResult[QueueItem], error)
	PeekGlobalNormalizeAccounts(ctx context.Context, until time.Time, limit int64) ([]uuid.UUID, error)
	PeekGlobalShadowPartitionAccounts(ctx context.Context, sequential bool, until time.Time, limit int64) ([]uuid.UUID, error)
	ShadowPartitionPeek(ctx context.Context, sp *QueueShadowPartition, sequential bool, until time.Time, limit int64, opts ...PeekOpt) ([]*QueueBacklog, int, error)
	PeekShadowPartitions(ctx context.Context, accountID *uuid.UUID, sequential bool, peekLimit int64, until time.Time) ([]*QueueShadowPartition, error)
	BacklogPeek(ctx context.Context, b *QueueBacklog, from time.Time, until time.Time, limit int64, opts ...PeekOpt) (*BacklogPeekResult, error)
}

// BacklogOperations is the optional per-shard read surface for key-queue
// backlogs. Queue shards without key-queue support need not implement it.
type BacklogOperations interface {
	PartitionBacklogSize(ctx context.Context, scope Scope, partitionID string) (int64, error)
	BacklogsByPartition(ctx context.Context, partitionID string, from time.Time, until time.Time, opts ...QueueIterOpt) (iter.Seq[*QueueBacklog], error)
	BacklogSize(ctx context.Context, backlogID string) (int64, error)
	BacklogByID(ctx context.Context, backlogID string) (*QueueBacklog, error)
	ItemsByBacklog(ctx context.Context, backlogID string, from time.Time, until time.Time, opts ...QueueIterOpt) (iter.Seq[*QueueItem], error)
}

// InsightsOperations is the per-shard surface for queue inspection and metrics.
type InsightsOperations interface {
	Instrument(ctx context.Context) error
	ItemsByPartition(ctx context.Context, scope Scope, partitionID string, from time.Time, until time.Time, opts ...QueueIterOpt) (iter.Seq[*QueueItem], error)

	// Total queue depth of all partitions including backlog and ready state items
	TotalSystemQueueDepth(ctx context.Context) (int64, error)

	OutstandingJobCount(ctx context.Context, scope Scope, runID ulid.ULID) (int, error)
	RunningCount(ctx context.Context, scope Scope) (int64, error)
	StatusCount(ctx context.Context, scope Scope, status string) (int64, error)
	RunJobs(ctx context.Context, scope Scope, runID ulid.ULID, limit, offset int64) ([]JobResponse, error)
}

type ShardOperations interface {
	SingletonOperations
	DebounceOperations
	PeekOperations
	ShadowProcessingOperations
	InsightsOperations

	EnqueueItem(ctx context.Context, i QueueItem, at time.Time, opts EnqueueOpts) (QueueItem, error)

	SetEarliestPeekTime(ctx context.Context, item QueueItem, at time.Time) (time.Time, error)

	Lease(ctx context.Context, item QueueItem, leaseDuration time.Duration, now time.Time, options ...LeaseOptionFn) (*ulid.ULID, error)
	ExtendLease(ctx context.Context, i QueueItem, leaseID ulid.ULID, duration time.Duration, opts ...ExtendLeaseOptionFn) (*ulid.ULID, error)

	Requeue(ctx context.Context, i QueueItem, at time.Time, opts ...RequeueOptionFn) error
	RequeueByJobID(ctx context.Context, jobID string, at time.Time) error

	Dequeue(ctx context.Context, i QueueItem, opts ...DequeueOptionFn) error
	DequeueByJobID(ctx context.Context, jobID string) error

	PartitionLease(ctx context.Context, p *QueuePartition, duration time.Duration, opts ...PartitionLeaseOpt) (*ulid.ULID, error)
	PartitionRequeue(ctx context.Context, p *QueuePartition, at time.Time, forceAt bool) error

	Scavenge(ctx context.Context, limit int) (int, error)

	RemoveQueueItem(ctx context.Context, scope Scope, partitionID string, itemID string) error

	SetFunctionMigrate(ctx context.Context, scope Scope, migrateLockUntil *time.Time) error
	ResetAttemptsByJobID(ctx context.Context, scope Scope, jobID string) error

	PartitionSize(ctx context.Context, scope Scope, partitionID string, until time.Time) (int64, error)

	RoleLease(ctx context.Context, key string, duration time.Duration, existingLeaseID ...*ulid.ULID) (*ulid.ULID, error)
	ShardLease(ctx context.Context, key string, duration time.Duration, maxLeases int, existingLeaseID ...*ulid.ULID) (*ulid.ULID, error)
	ReleaseShardLease(ctx context.Context, key string, existingLeaseID ulid.ULID) error

	LoadQueueItem(ctx context.Context, itemID string) (*QueueItem, error)

	IsMigrationLocked(ctx context.Context, scope Scope) (*time.Time, error)

	ItemExists(ctx context.Context, scope Scope, jobID string) (bool, error)
	ItemsByRunID(ctx context.Context, scope Scope, runID ulid.ULID) ([]*QueueItem, error)
	PartitionByID(ctx context.Context, scope Scope, partitionID string) (*PartitionInspectionResult, error)

	UnpauseFunction(ctx context.Context, scope Scope) error
}

type BacklogRefillOptions struct {
	CapacityLeases []CapacityLease
}

type BacklogRefillOptionFn func(o *BacklogRefillOptions)

func WithBacklogRefillItemCapacityLeases(itemCapacityLeases []CapacityLease) BacklogRefillOptionFn {
	return func(o *BacklogRefillOptions) {
		o.CapacityLeases = itemCapacityLeases
	}
}
