package ssqueue

import (
	"context"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// ScopePriorityLevel identifies the hierarchy level of a SetScopePriority call.
type ScopePriorityLevel uint8

const (
	ScopePriorityL1 ScopePriorityLevel = ScopePriorityLevel(stqueue.ScopeLevelL1) // Account
	ScopePriorityL2 ScopePriorityLevel = ScopePriorityLevel(stqueue.ScopeLevelL2) // Env / Workspace
	ScopePriorityL3 ScopePriorityLevel = ScopePriorityLevel(stqueue.ScopeLevelL3) // App

	// ScopePriorityL4 sets the weight for a function or system queue.
	// each bucket in that scope inherits the weight unless it has its own
	// override.
	ScopePriorityL4 ScopePriorityLevel = ScopePriorityLevel(stqueue.ScopeLevelL4)

	// ScopePriorityPointer overrides the scope weight for one key-queue bucket
	// identified by its full PointerKey.  if a function routes different
	// concurrency keys to separate buckets, use it to give one of those
	// buckets its own weight.
	ScopePriorityPointer ScopePriorityLevel = ScopePriorityLevel(stqueue.ScopeLevelPointer)
)

// SetScopePriorityReq sets or clears the weight used to choose which ready
// key-queue bucket supplies work next.  in a weighted pick, a larger weight
// gives a bucket a better chance of being chosen.
// [stqueue.EarliestDuePickInterval] sets how often the scheduler picks the
// bucket with the earliest due work so older work still gets a turn.
//
// the store keeps the weight outside PointerKey so queued items stay in the
// same bucket.  the scheduler uses the first nonzero weight from the pointer,
// L4, L3, L2, or L1, in that order (fns > apps > envs > accounts).
//
// if none is set, it uses DefaultPriorityWeight.
//
// pass a struct literal to Shard.SetScopePriority.  for L1 through L4, set
// ScopeID to the ID at that level and leave Pointer nil.  the weight applies
// to every bucket with that scope ID unless a more specific weight is set.
//
// for a function override, set Level to ScopePriorityL4, ScopeID to the
// function's L4 ID, Priority to a weight such as 200, and Explicit to true.
// for one bucket, set Level to ScopePriorityPointer and Pointer to the
// address of the bucket's key from QueueClient.ListPointers.
//
// to clear either override, send the same target with Priority set to zero
// and Explicit set to true.
type SetScopePriorityReq struct {
	// Level selects an account, workspace, app, or function using
	// ScopePriorityL1 through ScopePriorityL4.  use ScopePriorityL4 for a
	// system queue and ScopePriorityPointer for one exact bucket.
	Level ScopePriorityLevel
	// ScopeID is required for L1 through L4 and takes the nonzero 16-byte ID
	// at the selected level of ScopePath.
	// default routing uses the corresponding UUID, or the result of
	// SystemScopeID at L4 for a system queue.  ScopePriorityPointer ignores
	// ScopeID.
	ScopeID [16]byte
	// Pointer is required for ScopePriorityPointer.  it must point to the exact
	// bucket key, including its scope, bucket version, bucket ID, and key hash.
	// scope updates ignore Pointer.
	Pointer *stqueue.PointerKey
	// Priority is a weight from 1 to 65535, and zero requests a clear at this
	// level.
	//
	// in a weighted pick within one L4 scope, each candidate's chance
	// is its weight divided by the sum of the candidate weights.  if the only
	// two candidates have weights of 1 and 65535, their chances in that pick
	// are about 0.0015% and 99.9985%, respectively.
	Priority uint16
	// Version orders updates to the same target so the store can ignore lower
	// nonzero versions.  the cluster client assigns a version when this field
	// is zero.  the local backend applies explicit version-zero updates without
	// comparing versions.
	Version uint64
	// Explicit marks an override when true and a hint when false.  a hint
	// needs a higher Version to change an explicit entry.  an explicit clear
	// with a nonzero Version keeps that version so hints at that version or
	// earlier cannot restore the weight.
	Explicit bool
}

func (r SetScopePriorityReq) toStoreReq() (stqueue.SetScopePriorityReq, error) {
	if r.Level == ScopePriorityPointer && r.Pointer == nil {
		return stqueue.SetScopePriorityReq{}, stqueue.ErrInvalidArg
	}
	req := stqueue.SetScopePriorityReq{
		Level:    uint8(r.Level),
		ScopeID:  r.ScopeID,
		Priority: r.Priority,
		Version:  r.Version,
		Explicit: r.Explicit,
	}
	if r.Pointer != nil {
		req.Pointer = *r.Pointer
	}
	return req, nil
}

// EnqueueReq aliases stqueue.EnqueueReq (which carries optional out-of-band
// PriorityHint / PriorityVersion / PriorityScopeLevel with pre-stage dedup).
type EnqueueReq = stqueue.EnqueueReq

// ClaimWorkReq asks [QueueClient.ClaimWork] to lease due items from one
// key-queue bucket.  [stqueue.ReadyHub.SelectNext] chooses the bucket by
// weight or due time.  if no bucket has eligible work before the wait ends,
// the call returns an empty batch.
//
// the scanner builds one request per poll and limits MaxItems to the
// configured batch size and available worker slots.  it uses a new Seq for
// each claim.  in a cluster it polls each queue shard separately.
//
// for an immediate local claim of up to eight items due now, set MaxItems to
// 8 and leave LookaheadMS and Timeout at zero.  set Timeout to
// 100 * time.Millisecond to wait up to 100 milliseconds for work.
type ClaimWorkReq struct {
	// MaxItems limits the number of items leased from the chosen bucket.
	// zero or less requests one item.  a sequential bucket leases at most
	// one item at a time.
	//
	// the scanner uses defaultClaimBatchSize (16) unless WithClaimBatchSize
	// sets a different limit.
	//
	// [stqueue.Table.ClaimBatch] budgets 16 MiB for the encoded claim records,
	// including item payloads, IDs, and lease metadata.  after the first item,
	// it stops before the next item would exceed that budget and leaves the
	// rest queued.  a request for 100 items with 3 MiB payloads returns at
	// most five items in one claim.
	MaxItems int
	// LookaheadMS adds milliseconds to the current time when checking which
	// items are due.  zero includes only items due now or earlier, and 250
	// also includes items due up to 250 milliseconds from now.
	LookaheadMS int64
	// LeaseTTLMS sets the initial lease duration in milliseconds.  zero or
	// less uses the local backend's default for the lease type, or the
	// millisecond value of [stqueue.DefaultProvisionalLeaseTTL] in a cluster.
	LeaseTTLMS int64
	// Provisional reserves items so another worker cannot claim them during
	// the capacity check.  the worker calls [QueueClient.ConfirmLease] before
	// running the items.
	//
	// the scanner defaults to a 2-second provisional lease
	// ([stqueue.DefaultProvisionalLeaseTTL]) and a 30-second confirmed lease.
	// [WithProvisionalLeaseTTL] and [WithLeaseTTL] set those durations.
	//
	// a local claim with Provisional false starts with a confirmed lease.
	// cluster claims are always provisional so items from a lost reply are
	// eligible for requeue when the initial lease expires.
	Provisional bool
	// OwnerID is the ID a scanner reuses across claims.  the queue saves it on
	// each lease and uses it with Seq to identify a claim on retry.  the
	// cluster client supplies its own ID when OwnerID is zero.
	OwnerID [16]byte
	// Seq is the request number for a cluster claim.  use a higher number
	// for each new claim with the same OwnerID.  if a call times out or its
	// reply is lost, retry with the same OwnerID, Seq, and ShardID so the
	// queue can return the original items and leases.
	//
	// the tuple (OwnerID, Seq, ShardID) acts as an idempotency key while the
	// original primary has the cached reply and each lease in it has at least
	// 200 milliseconds left ([stqueue.DefaultClaimWorkReplayMinRemainingMS]).
	//
	// the cache uses the expiry from ClaimWork even after ConfirmLease.
	// a 2-second initial lease gives up to 1.8 seconds of replay, and a
	// 30-second initial lease gives up to 29.8 seconds.
	//
	// with Seq zero, the cluster client assigns a number and keeps it for
	// its own retries.  a separate call with Seq zero gets a new number.
	// to retry a call yourself, set nonzero OwnerID and Seq on the first call.
	Seq uint64
	// ClientID is an optional worker label recorded on the leases for
	// diagnostics such as expired leases.  workers with the same label appear
	// together in those stats.  the limit is [stqueue.MaxClientIDBytes] bytes.
	ClientID string
	// Timeout is how long to wait for due work.  zero or less skips that wait.
	// the context deadline can shorten the wait, and the cluster caps each
	// server wait at [stqueue.MaxClaimWorkParkSlice].
	Timeout time.Duration
	// ShardID selects one queue shard from [ClusterQueueClient.QueueShardIDs].
	// the local backend uses its own shard and ignores ShardID.
	ShardID uint32
}

// ClaimWorkResp is returned by ClaimWork. Items is empty when Timeout elapses
// without any due work becoming available.
type ClaimWorkResp struct {
	Pointer        stqueue.PointerKey
	Items          []stqueue.ClaimedItem
	RemainingCount int64
	NextAtMS       int64
	Priority       uint16
}

// QueueClient is the queue backend used by Shard.  [NewEmbedded] uses
// [LocalBackend] in the same process.  [NewClusterQueueClient] wraps a cluster
// client that routes requests to replicated queue shards.
//
// use the item's LeaseToken from the claim for lease operations.  expiry
// makes the lease eligible for Scavenge, and the token stays valid until
// the queue removes or replaces it.
type QueueClient interface {
	// Enqueue adds the item to its bucket at the requested time.  a live
	// duplicate returns ErrDuplicateItem and the existing item's GroupID in
	// ExistingGroupID.
	Enqueue(ctx context.Context, req EnqueueReq) (stqueue.EnqueueResp, error)
	// ClaimWork waits for the scheduler to select a bucket and leases up to
	// MaxItems from that bucket.  if the wait ends without eligible work,
	// the response has no items.
	ClaimWork(ctx context.Context, req ClaimWorkReq) (ClaimWorkResp, error)
	// ClaimBatch leases eligible items from the specified bucket without
	// waiting for more work to become due.
	ClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error)
	// ConfirmLease turns a provisional reservation into a confirmed lease
	// and returns the expiry set by the queue in unix milliseconds.
	ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error)
	// ExtendLease sets a new expiry relative to the queue's current time and
	// returns that expiry in unix milliseconds.  Confirm also confirms the lease.
	ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error)
	// AckLease completes and removes a leased item.  IdempotencyTTLMS sets
	// how long the queue rejects enqueues with the same item ID, up to
	// [stqueue.MaxSeenRingTTLMS].
	AckLease(ctx context.Context, req stqueue.AckLeaseReq) error
	// CommitLease completes the leased item and enqueues its follow-up items
	// in one write.  all follow-up items must route to the same queue shard.
	CommitLease(ctx context.Context, req stqueue.CommitLeaseReq) ([]stqueue.EnqueueResp, error)
	// UnclaimAndPark returns a batch of leased items to one bucket and
	// optionally stops new claims from that bucket until its wake time.
	// all items must have valid lease tokens and belong to the given bucket.
	UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error
	// Requeue returns a leased item at a new due time.  the request can also
	// move it to another bucket on the same shard or replace its payload.
	Requeue(ctx context.Context, req stqueue.RequeueReq) error
	// CancelItem cancels one item by ItemIDHash, including one in cold storage.
	CancelItem(ctx context.Context, req stqueue.CancelItemReq) error
	// CancelPointer cancels the jobs in one bucket, including cold jobs.
	CancelPointer(ctx context.Context, ptr stqueue.PointerKey) error
	// CancelGroup cancels a run's jobs by GroupID and preserves its finalize
	// job.  set GroupScope to the run's L4 ID to route to a single shard.
	CancelGroup(ctx context.Context, req stqueue.CancelGroupReq) error
	// BulkCancel cancels jobs whose GroupID timestamp is within the given
	// inclusive time range.  GroupScope narrows the cancellation to one L4
	// scope when set.
	BulkCancel(ctx context.Context, req stqueue.BulkCancelReq) error
	// ParkBucket stops new claims from one bucket until its wake time or a
	// call to WakeGroup.
	ParkBucket(ctx context.Context, req stqueue.ParkBucketReq) error
	// WakeGroup makes work eligible for dispatch again if it is due.
	// set Pointer to wake one parked bucket or GroupScope to wake parked
	// buckets in an L4 scope.
	WakeGroup(ctx context.Context, req stqueue.WakeGroupReq) error
	// Scavenge processes expired leases and reports the number of items
	// requeued or dropped.  in a cluster, MaxItems limits the work per shard.
	Scavenge(ctx context.Context, req stqueue.ScavengeReq) (stqueue.ScavengeResp, error)
	// ItemsByGroup lists live jobs for a run, including queued and leased
	// jobs.  set GroupScope to the run's L4 ID to route to a single shard.
	ItemsByGroup(ctx context.Context, req stqueue.ItemsByGroupReq) (stqueue.ItemsByGroupResp, error)
	// Stats reports queue counts and storage usage.  the cluster sums the
	// counts and byte totals and leaves per-shard fields such as LSNs at zero.
	Stats(ctx context.Context) (stqueue.QueueStats, error)
	// GroupSketches returns estimates of distinct keys, frequent keys, and
	// queue depth for one L4 scope.  the boolean reports whether stats exist.
	GroupSketches(ctx context.Context, groupScope [16]byte) (stqueue.GroupSketchesSnapshot, bool, error)
	// TelemetrySnapshot returns recent queue rates and bucket rankings.
	// TopKOptions controls the filters and how many ranked entries to return.
	TelemetrySnapshot(ctx context.Context, nowMS int64, opts stqueue.TopKOptions) (stqueue.TopKSnapshot, error)
	// ClientDeathStats reports expired leases, stale token rejections, and
	// active leases by ClientID.
	ClientDeathStats(ctx context.Context) (stqueue.ClientDeathSnapshot, error)
	// InspectBucket returns one bucket's depth, effective priority, pause
	// state, and estimates.  the boolean reports whether the bucket was found.
	InspectBucket(ctx context.Context, ptr stqueue.PointerKey) (stqueue.BucketInspection, bool, error)
	// InspectItem returns a live item's position in its bucket and estimated
	// start and finish times.
	InspectItem(ctx context.Context, req stqueue.InspectItemReq) (stqueue.ItemInspection, error)
	// SetScopePriority sets or clears the scheduling weight for a scope or
	// exact bucket.  see [SetScopePriorityReq] for the target and weight rules.
	SetScopePriority(ctx context.Context, req stqueue.SetScopePriorityReq) error
	// PauseScope blocks new claims for buckets under the scope.  workers with
	// existing leases can still finish.
	PauseScope(ctx context.Context, req stqueue.PauseScopeReq) error
	// UnpauseScope lifts the pause at this scope.  buckets still respect
	// pauses set at other levels.
	UnpauseScope(ctx context.Context, req stqueue.PauseScopeReq) error
	// IsScopePaused checks for a pause at the exact level and ID supplied.
	// check ancestor levels when deciding if a bucket can dispatch.
	IsScopePaused(ctx context.Context, level uint8, scopeID [16]byte) (bool, error)
	// GetItem reads a live item by ItemIDHash, including its current lease
	// if it has one.  a missing or canceled item returns ErrNotFound.
	GetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error)
	// PeekPointer reads queued items in due-time order without leasing them.
	// if Truncated is true, use the last item's time and ID hash as the
	// cursor for the next page.
	PeekPointer(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error)
	// ScopeStats counts due, scheduled, cold, and leased items under the
	// given scope at the selected level.
	ScopeStats(ctx context.Context, scope stqueue.ScopePath, level uint8) (stqueue.ScopeStatsResp, error)
	// ListPointers lists active buckets, including parked, paused, and
	// future buckets.  level zero lists all active buckets.
	ListPointers(ctx context.Context, scope stqueue.ScopePath, level uint8) ([]stqueue.PointerSummary, error)
	// ReadyPointers returns a snapshot of buckets marked ready with their
	// next due times and effective priorities.
	ReadyPointers(ctx context.Context) ([]stqueue.ReadyEvent, error)
	// MutateItemByID reschedules, resets the attempt count for, or deletes
	// an item by its ID hash.  UnleasedOnly protects work another caller has
	// already leased.
	MutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error
	// GetSingleton returns the GroupID that owns the key within an L4 scope.
	// the boolean reports whether the lock exists.
	GetSingleton(ctx context.Context, scopeL4, keyHash [16]byte) ([16]byte, bool, error)
	// ReleaseSingleton releases the lock and returns the former owner's
	// GroupID.  set ExpectedGroupID to release only that run's lock.
	ReleaseSingleton(ctx context.Context, req stqueue.ReleaseSingletonReq) ([16]byte, bool, error)
	// InspectRun reads a run's tracked queue state.  ErrRunNotTracked reports
	// a failed lookup, so callers cannot use it to conclude the run has
	// finished all its work.
	InspectRun(ctx context.Context, scopeL4, groupID [16]byte) (stqueue.InspectRunResp, error)
	// Close shuts down a local backend and closes its storage.  the cluster
	// adapter leaves the shared client open for its owner to close.
	Close() error
}

// ClusterQueueClient lists the queue shards for a cluster-backed QueueClient.
// the scanner starts a separate ClaimWork loop for each shard so an idle
// shard can wait for work while other shards keep dispatching.
type ClusterQueueClient interface {
	QueueShardIDs() []uint32
}

// QueueBackend is an alias for QueueClient for readability when wiring storage
// backends.
type QueueBackend = QueueClient
