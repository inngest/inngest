package ssqueue

import (
	"context"
	"github.com/inngest/inngest/pkg/experimental/statestore/clients/queue"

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

	// Default L1 (account/tenant) billing-tier weights (50% Enterprise / 35% Pro / 15% Free).
	// Override at runtime via PriorityProfile and WithPriorityProfile.
	PriorityAccountFree       uint16 = stqueue.PriorityAccountFree
	PriorityAccountPro        uint16 = stqueue.PriorityAccountPro
	PriorityAccountEnterprise uint16 = stqueue.PriorityAccountEnterprise

	// Default L2 (environment) weights (4:1 / 80%-20% Production vs Non-Production
	// within the same account). Override at runtime via PriorityProfile and WithPriorityProfile.
	PriorityEnvProduction uint16 = stqueue.PriorityEnvProduction
	PriorityEnvPreview    uint16 = stqueue.PriorityEnvPreview
)

// PriorityProfile aliases stqueue.PriorityProfile for tunable L1 account-tier
// and L2 environment priority weights.
type PriorityProfile = stqueue.PriorityProfile

// DefaultPriorityProfile returns the default multi-tenant PriorityProfile
// (Enterprise=500, Pro=350, Free=150; Production=400, Preview=100).
func DefaultPriorityProfile() PriorityProfile {
	return stqueue.DefaultPriorityProfile()
}

// SetScopePriorityReq sets or clears the weight used to choose which ready
// key-queue bucket supplies work next.  in a weighted pick, a larger weight
// gives a bucket a better chance of being chosen.
// [stqueue.EarliestDuePickInterval] sets how often the scheduler picks the
// bucket with the earliest due work so older work still gets a turn.
//
// the store keeps the weight outside PointerKey so queued items stay in the
// same bucket.  weighted selection resolves each hierarchy tier strictly
// level-locally (zero upward ancestor fallthrough and zero downward leaf
// leakage):
//   - L1 (accounts) compares accounts strictly by L1 -> PriorityAccountFree (150)
//     for non-zero L1 so unset accounts automatically match Free tier share.
//   - L2 (environments) compares envs within an account strictly by L2 ->
//     DefaultPriorityWeight (100 = PriorityEnvPreview), so Production (400)
//     beats both tagged and unset Preview envs 4:1 across all account tiers.
//   - L3 (apps) compares apps within an env strictly by L3 -> DefaultPriorityWeight (100).
//   - L4 (functions) compares functions within an app strictly by L4 ->
//     DefaultPriorityWeight (100), so L4 boosts (e.g., 200 for 2:1) apply
//     uniformly relative to 100 in both Production and Preview environments.
//   - L5 (key-queue buckets) compares buckets within a function by Pointer ->
//     L4 -> L3 -> L2 -> L1 -> DefaultPriorityWeight (100).
//
// this guarantees that function or bucket overrides never escalate a free
// account's L1 share over paying accounts, high L1/L2 weights never invert or
// dilute lower-tier comparisons, and low-priority preview envs or backfill
// functions never drag a paying account's L1 weight down.
//
// for multi-tenant setups, use [SetAccountPriorityReq] at L1 (with
// PriorityAccountFree / PriorityAccountPro / PriorityAccountEnterprise, or
// WithPriorityProfile for runtime-tuned weights) and
// [SetProductionEnvPriorityReq] / [SetPreviewEnvPriorityReq] at L2 so
// production environments receive 4:1 share over non-production environments
// within the same account.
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

// FromStoreScopePriorityReq converts a low-level stqueue.SetScopePriorityReq
// (such as one constructed by PriorityProfile.FreeAccountPriorityReq or
// PriorityProfile.ProductionEnvPriorityReq) into an ssqueue.SetScopePriorityReq
// suitable for Shard.SetScopePriority.
func FromStoreScopePriorityReq(req stqueue.SetScopePriorityReq) SetScopePriorityReq {
	out := SetScopePriorityReq{
		Level:    ScopePriorityLevel(req.Level),
		ScopeID:  req.ScopeID,
		Priority: req.Priority,
		Version:  req.Version,
		Explicit: req.Explicit,
	}
	if req.Level == stqueue.ScopeLevelPointer {
		ptr := req.Pointer
		out.Pointer = &ptr
	}
	return out
}

// SetAccountPriorityReq returns an explicit L1 (account/tenant) priority
// request for billing-tier dispatch scheduling (e.g., PriorityAccountFree,
// PriorityAccountPro, PriorityAccountEnterprise).
func SetAccountPriorityReq(accountID [16]byte, priority uint16, version uint64) SetScopePriorityReq {
	return SetScopePriorityReq{
		Level:    ScopePriorityL1,
		ScopeID:  accountID,
		Priority: priority,
		Version:  version,
		Explicit: true,
	}
}

// SetProductionEnvPriorityReq returns an explicit L2 (environment) priority
// request assigning PriorityEnvProduction (400) so production environments
// receive 4:1 (80%/20%) dispatch preference over non-production environments
// within the same account without affecting cross-account L1 fairness.
func SetProductionEnvPriorityReq(envID [16]byte, version uint64) SetScopePriorityReq {
	return SetScopePriorityReq{
		Level:    ScopePriorityL2,
		ScopeID:  envID,
		Priority: PriorityEnvProduction,
		Version:  version,
		Explicit: true,
	}
}

// SetPreviewEnvPriorityReq returns an explicit L2 (environment) priority
// request assigning PriorityEnvPreview (100) for non-production (preview or
// branch) environments.  unset L2 environments also default to 100 during
// strict level-local selection.
func SetPreviewEnvPriorityReq(envID [16]byte, version uint64) SetScopePriorityReq {
	return SetScopePriorityReq{
		Level:    ScopePriorityL2,
		ScopeID:  envID,
		Priority: PriorityEnvPreview,
		Version:  version,
		Explicit: true,
	}
}

// EnqueueReq aliases stqueue.EnqueueReq (which carries optional out-of-band
// PriorityHint / PriorityVersion / PriorityScopeLevel with pre-stage dedup).
type EnqueueReq = stqueue.EnqueueReq

// ClaimWorkReq sets the item limit and wait time for a queue claim.
type ClaimWorkReq = queueclient.ClaimWorkReq

// ClaimWorkResp returns the selected bucket and its leases.
type ClaimWorkResp = queueclient.ClaimWorkResp

// ClaimWorkNodeReq sets the target node, optional shard filter, and wait budget
// for node-level multi-shard ClaimWork.
type ClaimWorkNodeReq = queueclient.ClaimWorkNodeReq

// ClaimWorkNodeResp returns the winning shard ID, selected bucket, and leases.
type ClaimWorkNodeResp = queueclient.ClaimWorkNodeResp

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
	// ClaimWork waits for the scheduler to select a bucket and leases a
	// batch from that bucket.  if the wait ends without eligible work, the
	// response has no items.
	ClaimWork(ctx context.Context, req ClaimWorkReq) (ClaimWorkResp, error)
	// ClaimBatch leases eligible items from the specified bucket without
	// waiting for more work to become due.
	ClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error)
	// ConfirmLease turns a provisional reservation into a confirmed lease
	// and returns the expiry set by the queue in unix milliseconds.
	ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error)
	// ConfirmLeaseBatch turns multiple provisional reservations into confirmed
	// leases in one WAL record per shard, returning per-item results in input order.
	ConfirmLeaseBatch(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error)
	// ExtendLease sets a new expiry relative to the queue's current time and
	// returns that expiry in unix milliseconds.  Confirm also confirms the lease.
	ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error)
	// AckLease completes and removes a leased item.  IdempotencyTTLMS sets
	// how long the queue rejects enqueues with the same item ID, up to
	// [stqueue.MaxSeenRingTTLMS].
	AckLease(ctx context.Context, req stqueue.AckLeaseReq) error
	// AckLeaseBatch completes and removes multiple leased items in one WAL
	// record per shard, returning per-item results in input order.
	AckLeaseBatch(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error)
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
	// finalize buckets are exempt so their jobs can release run resources.
	CancelPointer(ctx context.Context, ptr stqueue.PointerKey) error
	// CancelGroup cancels a run's jobs by GroupID and preserves its finalize
	// job.  set GroupScope to the run's L4 ID to route to a single shard.
	CancelGroup(ctx context.Context, req stqueue.CancelGroupReq) error
	// BulkCancel cancels jobs in GroupScope whose GroupID timestamp is
	// within the given time range, including both endpoints.
	BulkCancel(ctx context.Context, req stqueue.BulkCancelReq) error
	// ParkBucket stops new claims from one bucket until its wake time or a
	// call to WakeGroup.
	ParkBucket(ctx context.Context, req stqueue.ParkBucketReq) error
	// WakeGroup clears a park so the scheduler can claim due items.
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
	// exact bucket.  use ScopeID to target a scope or Pointer to target a bucket.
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
	// MutateItemByID changes an item's due time or attempt count, or deletes
	// it, using its ID hash.  UnleasedOnly protects work another caller has
	// already leased.
	MutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error
	// GetSingleton returns the GroupID that owns the key within an L4 scope.
	// the boolean reports whether the lock exists.
	GetSingleton(ctx context.Context, scopeL4, keyHash [16]byte) ([16]byte, bool, error)
	// ReleaseSingleton returns the former owner's GroupID and true when it
	// releases the lock.  set ExpectedGroupID to release only that run's lock.
	ReleaseSingleton(ctx context.Context, req stqueue.ReleaseSingletonReq) ([16]byte, bool, error)
	// InspectRun reads a run's tracked queue state.  ErrRunNotTracked means
	// the queue has no tracked state for that run, so its remaining work is
	// unknown.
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

// NodeClusterQueueClient is an optional interface implemented by cluster-backed
// QueueClients that support node-level multi-shard ClaimWorkNode. When
// implemented, the scanner runs one polling loop per Queue-primary node instead
// of one per Queue shard.
type NodeClusterQueueClient interface {
	ClusterQueueClient
	QueuePrimaryNodeIDs() []string
	ClaimWorkNode(ctx context.Context, req ClaimWorkNodeReq) (ClaimWorkNodeResp, error)
}

// QueueBackend is an alias for QueueClient for readability when wiring storage
// backends.
type QueueBackend = QueueClient
