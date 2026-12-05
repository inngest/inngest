package ssqueue

import (
	"context"
	"time"

	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
)

// ScopePriorityLevel identifies the hierarchy level of a SetScopePriority call.
type ScopePriorityLevel uint8

const (
	ScopePriorityL1      ScopePriorityLevel = 1 // Account
	ScopePriorityL2      ScopePriorityLevel = 2 // Env / Workspace
	ScopePriorityL3      ScopePriorityLevel = 3 // App
	ScopePriorityL4      ScopePriorityLevel = 4 // Function / System queue
	ScopePriorityPointer ScopePriorityLevel = 5 // Exact PointerKey override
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

// EnqueueReq extends stqueue.EnqueueReq with an optional out-of-band L4
// priority hint deduplicated on the primary with zero extra WAL overhead when
// unchanged.
type EnqueueReq struct {
	stqueue.EnqueueReq
	PriorityHint    uint16
	PriorityVersion uint64
}

// ClaimWorkReq long-polls the backend for ready work from the highest-priority
// or earliest-due ready pointer selected by readyHub's 25/75 policy.
type ClaimWorkReq struct {
	MaxItems    int
	LookaheadMS int64
	LeaseTTLMS  int64
	Provisional bool
	OwnerID     [16]byte
	ClientID    string
	Timeout     time.Duration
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
	ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) error
	ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) error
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
	ItemsByGroup(ctx context.Context, groupID [16]byte) (stqueue.ItemsByGroupResp, error)
	Stats() stqueue.QueueStats
	GroupSketches(groupScope [16]byte) (stqueue.GroupSketchesSnapshot, bool)
	TelemetrySnapshot(nowMS int64, opts stqueue.TopKOptions) stqueue.TopKSnapshot
	ClientDeathStats() stqueue.ClientDeathSnapshot
	SetScopePriority(ctx context.Context, req SetScopePriorityReq) error
	Close() error
}

// QueueBackend is an alias for QueueClient for readability when wiring storage
// backends.
type QueueBackend = QueueClient
