package ssqueue

import (
	"context"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// ScopePriorityLevel identifies the hierarchy level of a SetScopePriority call.
type ScopePriorityLevel uint8

const (
	ScopePriorityL1      ScopePriorityLevel = ScopePriorityLevel(stqueue.ScopeLevelL1)      // Account
	ScopePriorityL2      ScopePriorityLevel = ScopePriorityLevel(stqueue.ScopeLevelL2)      // Env / Workspace
	ScopePriorityL3      ScopePriorityLevel = ScopePriorityLevel(stqueue.ScopeLevelL3)      // App
	ScopePriorityL4      ScopePriorityLevel = ScopePriorityLevel(stqueue.ScopeLevelL4)      // Function / System queue
	ScopePriorityPointer ScopePriorityLevel = ScopePriorityLevel(stqueue.ScopeLevelPointer) // Exact PointerKey override
)

// SetScopePriorityReq updates the out-of-band scheduling weight for a scope or
// pointer without mutating PointerKey routing bytes.
//
// Setting Priority == 0 with Explicit == true clears an explicit override so
// resolution falls back to the parent scope level or DefaultPriorityWeight.
type SetScopePriorityReq struct {
	Level    ScopePriorityLevel
	ScopeID  [16]byte
	Pointer  *stqueue.PointerKey
	Priority uint16
	Version  uint64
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

// ClaimWorkReq long-polls the backend for ready work from the highest-priority
// or earliest-due ready pointer selected by readyHub's 25/75 policy.
type ClaimWorkReq struct {
	MaxItems    int
	LookaheadMS int64
	LeaseTTLMS  int64
	Provisional bool
	OwnerID     [16]byte
	Seq         uint64
	ClientID    string
	Timeout     time.Duration
	ShardID     uint32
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

// QueueClient is the narrow backend contract consumed by ssqueue.Shard.
//
// It is satisfied in-process by LocalBackend (for ssqueue.NewEmbedded) and is
// designed to be satisfied directly by Stage 5's replicated cluster.Client
// (for ssqueue.NewCluster) with zero changes to ssqueue.
type QueueClient interface {
	Enqueue(ctx context.Context, req EnqueueReq) (stqueue.EnqueueResp, error)
	ClaimWork(ctx context.Context, req ClaimWorkReq) (ClaimWorkResp, error)
	ClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error)
	ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error)
	ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error)
	AckLease(ctx context.Context, req stqueue.AckLeaseReq) error
	CommitLease(ctx context.Context, req stqueue.CommitLeaseReq) ([]stqueue.EnqueueResp, error)
	UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error
	Requeue(ctx context.Context, req stqueue.RequeueReq) error
	CancelItem(ctx context.Context, req stqueue.CancelItemReq) error
	CancelPointer(ctx context.Context, ptr stqueue.PointerKey) error
	CancelGroup(ctx context.Context, req stqueue.CancelGroupReq) error
	BulkCancel(ctx context.Context, req stqueue.BulkCancelReq) error
	ParkBucket(ctx context.Context, req stqueue.ParkBucketReq) error
	WakeGroup(ctx context.Context, req stqueue.WakeGroupReq) error
	Scavenge(ctx context.Context, req stqueue.ScavengeReq) (stqueue.ScavengeResp, error)
	ItemsByGroup(ctx context.Context, req stqueue.ItemsByGroupReq) (stqueue.ItemsByGroupResp, error)
	Stats(ctx context.Context) (stqueue.QueueStats, error)
	GroupSketches(ctx context.Context, groupScope [16]byte) (stqueue.GroupSketchesSnapshot, bool, error)
	TelemetrySnapshot(ctx context.Context, nowMS int64, opts stqueue.TopKOptions) (stqueue.TopKSnapshot, error)
	ClientDeathStats(ctx context.Context) (stqueue.ClientDeathSnapshot, error)
	InspectBucket(ctx context.Context, ptr stqueue.PointerKey) (stqueue.BucketInspection, bool, error)
	InspectItem(ctx context.Context, req stqueue.InspectItemReq) (stqueue.ItemInspection, error)
	SetScopePriority(ctx context.Context, req stqueue.SetScopePriorityReq) error
	PauseScope(ctx context.Context, req stqueue.PauseScopeReq) error
	UnpauseScope(ctx context.Context, req stqueue.PauseScopeReq) error
	IsScopePaused(ctx context.Context, level uint8, scopeID [16]byte) (bool, error)
	GetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error)
	PeekPointer(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error)
	ScopeStats(ctx context.Context, scope stqueue.ScopePath, level uint8) (stqueue.ScopeStatsResp, error)
	ListPointers(ctx context.Context, scope stqueue.ScopePath, level uint8) ([]stqueue.PointerSummary, error)
	ReadyPointers(ctx context.Context) ([]stqueue.ReadyEvent, error)
	MutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error
	GetSingleton(ctx context.Context, scopeL4, keyHash [16]byte) ([16]byte, bool, error)
	ReleaseSingleton(ctx context.Context, req stqueue.ReleaseSingletonReq) ([16]byte, bool, error)
	InspectRun(ctx context.Context, scopeL4, groupID [16]byte) (stqueue.InspectRunResp, error)
	Close() error
}

// ClusterQueueClient is optionally implemented by cluster-backed QueueClient
// implementations so Scanner runs one ClaimWork loop per queue shard and uses
// cluster-mode provisional claiming and backoff semantics.
type ClusterQueueClient interface {
	QueueShardIDs() []uint32
}

// QueueBackend is an alias for QueueClient for readability when wiring storage
// backends.
type QueueBackend = QueueClient
