package queue

import (
	"context"
	"errors"
	"math"
)

// Sentinel errors returned by QueueStore, Table, and Shard operations.
var (
	ErrNotFound               = errors.New("statestore/queue: not found")
	ErrDuplicateItem          = errors.New("statestore/queue: duplicate item")
	ErrIdempotentDuplicate    = errors.New("statestore/queue: idempotent duplicate item")
	ErrInvalidLease           = errors.New("statestore/queue: invalid or expired lease")
	ErrItemLeased             = errors.New("statestore/queue: item is actively leased")
	ErrOverlayFull            = errors.New("statestore/queue: overlay budget exhausted")
	ErrArenaFull              = errors.New("statestore/queue: arena capacity exhausted")
	ErrInvalidArg             = errors.New("statestore/queue: invalid argument")
	ErrCanceled               = errors.New("statestore/queue: item or group canceled")
	ErrClosed                 = errors.New("statestore/queue: store closed")
	ErrFenced                 = errors.New("statestore/queue: shard fenced")
	ErrNotFenced              = errors.New("statestore/queue: shard must be fenced")
	ErrTruncateBelowCommitted = errors.New("statestore/queue: truncate LSN below committed or applied floor")
	ErrMutationOutcomeUnknown = errors.New("statestore/queue: mutation outcome unknown")
	ErrSuffixAlreadyApplied   = errors.New("statestore/queue: truncation anchor already applied")
	ErrNeedCatchup            = errors.New("statestore/queue: cold or applied state exceeds rollback LSN; catchup required")
	ErrSingletonExists        = errors.New("statestore/queue: singleton lock already held by another group")
)

const (
	// MaxItemIDBytes is the maximum allowed byte length of an opaque ItemID.
	MaxItemIDBytes = 256
	// MaxClientIDBytes is the maximum allowed byte length of an opaque ClientID.
	MaxClientIDBytes = 64
	// MaxConstraintKeysBytes is the maximum allowed byte length of ConstraintKeys,
	// aligned with coldqueue.MaxColdConstraintKeysBytes (65535).
	MaxConstraintKeysBytes = math.MaxUint16
	// MaxItemPayloadBytes is the maximum allowed byte length of a single item
	// payload (3 MiB), guaranteed to fit inside coldqueue.MaxColdItemRecordBytes
	// even with maximum header, ItemID, and ConstraintKeys.
	MaxItemPayloadBytes = 3 << 20
	// MaxLeaseBatchItems bounds the number of items in a single
	// ConfirmLeaseBatch or AckLeaseBatch request so both the encoded WAL record
	// and wire RPC payload remain well below MaxSmallFrameBytes.
	MaxLeaseBatchItems = 512
)

// EnqueueReq enqueues one opaque item onto Pointer at scheduled time AtMS.
type EnqueueReq struct {
	Pointer        PointerKey
	ItemID         []byte
	GroupID        [16]byte
	AtMS           int64
	Flags          uint16
	Attempt        uint32
	PointerFlags   uint16
	Sequential     bool
	ConstraintKeys []byte
	Payload        []byte
	// RawKeyHash optionally provides the un-modulo'd 64-bit hash of the raw
	// concurrency/throttle key before bucketing (e.g. when Pointer.KeyHash =
	// rawKeyHash % N for bounded N-bucket key queues). When 0, observability
	// falls back to xxhash(KeySample) if non-empty, else Pointer.KeyHash.
	RawKeyHash uint64
	// KeySample is an optional opaque key representation recorded in the
	// group's Top-K observability sketch (defaults to Pointer.KeyHash when empty).
	KeySample []byte
	// PriorityHint optionally piggybacks a non-explicit scope priority hint
	// when > 0. Pre-stage deduplication emits 0 extra WAL mutations if unchanged
	// or superseded by an explicit override.
	PriorityHint uint16
	// PriorityVersion is the monotonic version associated with PriorityHint.
	PriorityVersion uint64
	// PriorityScopeLevel selects the scope level for PriorityHint (defaults to
	// ScopeLevelL4 when 0 and PriorityHint > 0). Only shard-local levels
	// (ScopeLevelL4 and ScopeLevelPointer) are permitted on EnqueueReq; use
	// SetScopePriority (which fans out across all shards) for L1..L3 tiers.
	PriorityScopeLevel uint8
	// SingletonKeyHash optionally carries the 128-bit hash of the singleton key
	// scoped by Pointer.Scope.L4 when HasSingletonKey is true.
	SingletonKeyHash [16]byte
	// HasSingletonKey acquires/verifies the atomic singleton lock
	// (Pointer.Scope.L4, SingletonKeyHash) -> GroupID inside the WAL apply.
	HasSingletonKey bool
	// TrackSingleton marks non-system items so follow-up steps of a
	// GroupID that owns the lock are tracked until all live items complete/cancel.
	TrackSingleton bool
	// FinalizeOnEmpty marks a Start job.  when the lease of this job is
	// confirmed, the queue tracks its run and atomically enqueues a finalize
	// job F when the run has no normal jobs left.
	FinalizeOnEmpty bool
}

// ReleaseSingletonReq atomically releases a singleton lock scoped by ScopeL4.
type ReleaseSingletonReq struct {
	ScopeL4         [16]byte
	KeyHash         [16]byte
	ExpectedGroupID [16]byte // if non-zero, CAS release only if currently held by ExpectedGroupID; if zero, unconditional release
}

// EnqueueResp is returned by Enqueue and CommitLease.
type EnqueueResp struct {
	LSN        uint64
	ItemIDHash ItemKey
	// ExistingGroupID is populated when Enqueue rejects a live duplicate with
	// ErrDuplicateItem (zero on ErrIdempotentDuplicate or successful enqueue).
	ExistingGroupID [16]byte
}

// ClaimBatchReq leases up to MaxItems due items from Pointer.
type ClaimBatchReq struct {
	Pointer     PointerKey
	MaxItems    int
	LookaheadMS int64
	// LeaseTTLMS is the lease duration in milliseconds. When <= 0, defaults to
	// DefaultProvisionalTTLMS (if Provisional) or DefaultLeaseTTLMS.
	LeaseTTLMS  int64
	Provisional bool
	Sequential  bool
	OwnerID     [16]byte
	ClientID    string
}

// ClaimedItem is one item leased by ClaimBatch.
type ClaimedItem struct {
	Pointer             PointerKey
	ItemID              []byte
	ItemIDHash          ItemKey
	GroupID             [16]byte
	AtMS                int64
	EnqueueLSN          uint64
	Flags               uint16
	ConstraintKeys      []byte
	Payload             []byte
	LeaseToken          uint64
	LogicalToken        LogicalLeaseToken
	LeaseExpiresAtMS    int64
	ClientID            string
	Provisional         bool
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	SystemLatencyMS     int64
	SojournLatencyMS    int64
}

// ClaimBatchResp is returned by ClaimBatch.
type ClaimBatchResp struct {
	Items          []ClaimedItem
	RemainingCount int64
	NextAtMS       int64
	Parked         bool
	WakeAtMS       int64
	// RetrySelection is true when ClaimBatch returned zero items because head
	// candidates were transiently skipped/pruned (e.g. canceled items, cold read
	// collision, or sequential-mode flip) and callers should retry selection
	// rather than treating the pointer as drained or blocked.
	RetrySelection bool
}

// ExtendLeaseReq extends (and optionally confirms) an active lease.
type ExtendLeaseReq struct {
	ItemIDHash    ItemKey
	LeaseToken    uint64
	LogicalToken  LogicalLeaseToken
	NewLeaseTTLMS int64
	Confirm       bool
	ClientID      string
}

// ConfirmLeaseReq confirms a provisional lease (Provisional: true -> false)
// and extends its deadline by LeaseTTLMS (defaults to DefaultLeaseTTLMS).
type ConfirmLeaseReq struct {
	ItemIDHash   ItemKey
	LeaseToken   uint64
	LogicalToken LogicalLeaseToken
	LeaseTTLMS   int64
	ClientID     string
}

// AckLeaseReq permanently completes and removes an active lease.
type AckLeaseReq struct {
	ItemIDHash   ItemKey
	LeaseToken   uint64
	LogicalToken LogicalLeaseToken
	ClientID     string
	// IdempotencyTTLMS optionally records ItemIDHash in the replicated seenRing
	// atomically with the ack (capped at MaxSeenRingTTLMS) so post-ack retries
	// fail deterministically with ErrIdempotentDuplicate.
	IdempotencyTTLMS int64
}

// ConfirmLeasePark optionally parks a pointer atomically in the same WAL
// record as ConfirmLeaseBatch ([OpClaim(Confirm: true)×k, OpParkBucket]).
// Ignored for finalize pointers.
type ConfirmLeasePark struct {
	Pointer  PointerKey
	WakeAtMS int64
	TTLMS    int64
}

// ConfirmLeaseBatchReq confirms multiple provisional leases in a single WAL
// record per shard, optionally parking a constrained pointer atomically in the
// same WAL record, returning per-item results preserving input order.
type ConfirmLeaseBatchReq struct {
	Items []ConfirmLeaseReq
	Park  *ConfirmLeasePark
}

// ConfirmLeaseItemResult reports the per-item outcome for ConfirmLeaseBatch.
// When Err is nil, LeaseExpiresAtMS is the server-committed lease deadline.
type ConfirmLeaseItemResult struct {
	LeaseExpiresAtMS int64
	Err              error
}

// ConfirmLeaseBatchResp is returned by ConfirmLeaseBatch.
// On a nil top-level error, len(Results) == len(req.Items). On a multi-shard
// partial RPC failure, the top-level error is non-nil while Results still
// contains per-shard outcomes (including committed shards).
type ConfirmLeaseBatchResp struct {
	Results []ConfirmLeaseItemResult
}

// AckLeaseBatchReq acknowledges multiple active leases in a single WAL record
// per shard, returning per-item results preserving input order.
type AckLeaseBatchReq struct {
	Items []AckLeaseReq
}

// AckLeaseItemResult reports the per-item outcome for AckLeaseBatch.
type AckLeaseItemResult struct {
	Err error
}

// AckLeaseBatchResp is returned by AckLeaseBatch.
// On a nil top-level error, len(Results) == len(req.Items). On a multi-shard
// partial RPC failure, the top-level error is non-nil while Results still
// contains per-shard outcomes (including committed shards).
type AckLeaseBatchResp struct {
	Results []AckLeaseItemResult
}

// CommitLeaseReq acknowledges an active lease and enqueues zero or more
// follow-up items in one WAL record.  one commit keeps a crash from recording
// completion of the current item without its follow-up work.
type CommitLeaseReq struct {
	Ack  AckLeaseReq
	Next []EnqueueReq
}

// UnclaimAndParkReq returns one or more leased items back to the queue and
// optionally parks the pointer until ParkWakeAtMS (or now + ParkTTLMS).
type UnclaimAndParkReq struct {
	Pointer      PointerKey
	Items        []AckLeaseReq
	ParkWakeAtMS int64
	ParkTTLMS    int64
	// RequeueAtMS optionally overrides the returned confirmed items' AtMS when > 0.
	// Volatile provisional items are never mutated on UnclaimAndPark; they are
	// simply unreserved at their existing AtMS.
	RequeueAtMS int64
	ClientID    string
}

// RequeueReq returns a leased item back into the queue at NewAtMS, optionally
// moving pointers or updating flags/payload.
type RequeueReq struct {
	ItemIDHash     ItemKey
	LeaseToken     uint64
	LogicalToken   LogicalLeaseToken
	NewAtMS        int64
	NewPointer     *PointerKey
	Flags          *uint16
	Attempt        *uint32
	Payload        []byte
	ReplacePayload bool
	ClientID       string
}

// CancelGroupReq cancels every live item belonging to GroupID and installs a
// tombstone for lazy cold skipping. GroupScope and ExtraGroupScopes are
// optional authoritative L4 routing hints for cluster mode:
//   - When GroupScope is zero and ExtraGroupScopes contains no non-zero
//     scopes, cluster mode fans out across all queue shards.
//   - When one or more non-zero scopes are provided, cluster mode resolves
//     each scope to its owning queue shard, deduplicates target shard IDs, and
//     sends MsgQueueCancelGroup only to those distinct shards (O(1) RPCs).
//
// ExtraGroupScopes is client-side routing metadata only; the server and WAL
// OpCancelGroup record depend only on GroupID on each receiving shard.
type CancelGroupReq struct {
	GroupID          [16]byte
	GroupScope       [16]byte
	ExtraGroupScopes [][16]byte
}

// CancelItemReq cancels one specific item by ItemIDHash.
type CancelItemReq struct {
	Pointer    PointerKey
	ItemIDHash ItemKey
	GroupID    [16]byte
}

// BulkCancelReq cancels all items under GroupScope whose GroupID ULID
// timestamp lies within [StartMS, EndMS] inclusive.
type BulkCancelReq struct {
	GroupScope [16]byte
	StartMS    int64
	EndMS      int64
}

// ParkBucketReq parks Pointer out of ready dispatch until WakeAtMS (or now +
// TTLMS), clamped to MaxParkTTLMS.
type ParkBucketReq struct {
	Pointer  PointerKey
	WakeAtMS int64
	TTLMS    int64
}

// WakeGroupReq unparks either a specific Pointer (when non-nil) or all parked
// pointers matching GroupScope.
type WakeGroupReq struct {
	GroupScope [16]byte
	Pointer    *PointerKey
}

// ScavengeReq limits the total number of expired provisional and confirmed
// leases per partition.  a nonpositive MaxItems selects 256.
type ScavengeReq struct {
	MaxItems       int
	RequeueDelayMS int64
}

// ScavengeResp summarizes one Scavenge pass.
type ScavengeResp struct {
	Requeued            int
	ProvisionalRequeued int
	ConfirmedRequeued   int
	DroppedCanceled     int
	// ScavengeDropped counts items deleted because this scavenge raised their
	// ScavengeCount to ScavengeDropLimit.  Requeued does not include them.
	ScavengeDropped int
}

// GroupJobSummary describes one tracked live job for a GroupID.
type GroupJobSummary struct {
	ItemIDHash  ItemKey
	PointerHash PointerHash
	Pointer     PointerKey
	AtMS        int64
	EnqueueLSN  uint64
	InProg      bool
	InL0        bool
	InCold      bool
	ColdLoc     ColdLocHint
}

// ItemsByGroupReq requests all live tracked jobs for GroupID, with an optional
// authoritative L4 GroupScope routing hint for cluster mode (zero means
// fan-out to all queue shards).
type ItemsByGroupReq struct {
	GroupID    [16]byte
	GroupScope [16]byte
}

// ItemsByGroupResp is returned by ItemsByGroup.
type ItemsByGroupResp struct {
	GroupID   [16]byte
	Items     []GroupJobSummary
	Truncated bool
}

// TopKeyEntry is one heavy-hitter entry from a group's Top-K sketch.
type TopKeyEntry struct {
	KeyHash   uint64
	KeySample []byte
	Count     uint64
	Error     uint64
}

// GroupSketchesSnapshot is a mergeable snapshot of a group's DRAM observability
// sketches (HyperLogLog, Space-Saving Top-K, and log-scale depth histogram).
type GroupSketchesSnapshot struct {
	GroupScope          [16]byte
	HLLCur              [HLLRegisters]uint8
	HLLPrev             [HLLRegisters]uint8
	EstimatedUniqueKeys float64
	TopKeys             []TopKeyEntry
	TotalObserved       uint64
	DepthHistogram      [DepthHistBins]uint64
	BacklogSize         int64
}

// QueueStats reports exact queue accounting and resource conservation metrics.
type QueueStats struct {
	BacklogSize          int64
	InProgCount          int64
	ReadyPointerCount    int64
	ParkedPointerCount   int64
	HotItemCount         int64
	L0ItemCount          int64
	ColdItemCount        int64
	PendingFinalizeCount int64
	AllocatedHotChunks   int64
	AllocatedHotBytes    int64
	AdaptiveKHot         int
	OverlayBytes         int64
	CommittedLSN         uint64
	PersistedCommitLSN   uint64
	AppliedLSN           uint64
	CheckpointLSN        uint64
	CanceledGroups       int64
	CanceledItems        int64
	CanceledPointers     int64
	BulkCancelRules      int64
	// ScavengeDropped counts items that a confirmed scavenge deleted at
	// ScavengeDropLimit since the table opened.  it starts at 0 after a restart.
	ScavengeDropped int64
}

// ClientDeathEntry contains bounded DRAM lease-expiry and zombie-rejection
// telemetry for one opaque ClientID.
type ClientDeathEntry struct {
	ClientID          string
	ConfirmedDeaths   uint64
	ProvisionalDeaths uint64
	StaleTokenRejects uint64
	ActiveLeases      int64
	LastDeathAtMS     int64
}

// ClientDeathSnapshot is a mergeable snapshot of per-client death metrics and
// bounded Space-Saving Top-K sketches (pure DRAM, 0 NVMe/WAL).
type ClientDeathSnapshot struct {
	TopDeadClients             []TopKeyEntry
	TopProvisionalDeathClients []TopKeyEntry
	TopZombieClients           []TopKeyEntry
	Clients                    []ClientDeathEntry
}

// SetScopePriorityReq configures or clears a replicated dispatch priority for a
// scope (ScopeLevelL1..ScopeLevelL4 via ScopeID) or pointer (ScopeLevelPointer via Pointer).
type SetScopePriorityReq struct {
	Level    uint8
	ScopeID  [16]byte
	Pointer  PointerKey
	Priority uint16
	Version  uint64
	Explicit bool
}

// PauseScopeReq pauses or unpauses readiness dispatch for a scope (ScopeLevelL1..ScopeLevelL4).
// When Version > 0, last-writer-wins (LWW) ignores stale updates whose Version
// is strictly below the latest version applied on (Level, ScopeID); Version == 0
// applies unconditionally for backward compatibility.
type PauseScopeReq struct {
	Level   uint8
	ScopeID [16]byte
	Version uint64
}

// ItemLocation identifies which storage tier currently contains a live StoredItem.
type ItemLocation uint8

const (
	ItemLocHot ItemLocation = iota + 1
	ItemLocL0
	ItemLocCold
	ItemLocInProg
)

// StoredItem is a complete read snapshot of one live queue item across any tier
// (HeadWindow, L0 wheel, ColdQueueStore, or InProg).
type StoredItem struct {
	Pointer             PointerKey
	ItemID              []byte
	ItemIDHash          ItemKey
	GroupID             [16]byte
	AtMS                int64
	EnqueueLSN          uint64
	Flags               uint16
	ConstraintKeys      []byte
	Payload             []byte
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	InProgress          bool
	LeaseToken          uint64
	LogicalToken        LogicalLeaseToken
	LeaseExpiresAtMS    int64
	ClientID            string
	Provisional         bool
	Location            ItemLocation
}

// PeekPointerReq requests a non-destructive sorted slice of queued items for Pointer.
type PeekPointerReq struct {
	Pointer         PointerKey
	FromMS          int64
	UntilMS         int64
	MaxItems        int
	HasAfterCursor  bool
	AfterAtMS       int64
	AfterItemIDHash ItemKey
}

// PeekPointerResp is returned by paginated PeekPointer RPCs. When Truncated is
// true, the response stopped before the wire bulk response ceiling (always
// returning at least one item) and the caller should advance its cursor.
type PeekPointerResp struct {
	Items     []StoredItem
	Truncated bool
}

// ScopeStatsResp aggregates per-scope queue counts across all 256 stripes.
// ReadyCount counts hot items due at or before nowMS; FutureCount counts hot
// future items plus L0 items; ColdCount counts cold-tier items; InProgCount
// counts actively leased items; ParkedCount counts parked pointers; PointerCount
// counts active pointers matching the scope.
type ScopeStatsResp struct {
	ReadyCount   int64
	FutureCount  int64
	InProgCount  int64
	ParkedCount  int64
	ColdCount    int64
	PointerCount int64
}

// PointerSummary describes one active queue pointer on a shard.
type PointerSummary struct {
	Pointer                 PointerKey
	MinAtMS                 int64
	HotCount                int64
	L0Count                 int64
	ColdCount               int64
	ColdWheelCount          int64
	InProgCount             int64
	ProvisionalCount        int64
	AwaitingConfirm         bool
	ProvisionalLeaseUntilMS int64
	Parked                  bool
	ParkWakeAtMS            int64
	Paused                  bool
	Sequential              bool
}

// GetItemReq requests a point-in-time snapshot of one item by ItemIDHash, with
// optional Pointer / GroupScope routing hints for cluster mode.
type GetItemReq struct {
	ItemIDHash ItemKey
	Pointer    *PointerKey
	GroupScope [16]byte
}

// InspectItemReq requests a diagnostic snapshot of one item by ItemIDHash, with
// optional Pointer / GroupScope routing hints for cluster mode.
type InspectItemReq struct {
	ItemIDHash ItemKey
	Pointer    *PointerKey
	GroupScope [16]byte
}

// MutateItemByIDReq mutates or deletes an item by ItemIDHash without requiring
// a LeaseToken or PointerKey, across HeadWindow, L0, Cold, or InProg.
// Optional Pointer / GroupScope hints allow cluster routing without
// scatter-gather.
//
// MutateItemByID intentionally does NOT support payload replacement; callers
// needing to replace an item's payload must have an active LeaseToken and use
// Requeue(ReplacePayload: true).
type MutateItemByIDReq struct {
	ItemIDHash       ItemKey
	Pointer          *PointerKey
	GroupScope       [16]byte
	Delete           bool
	IdempotencyTTLMS int64
	HasAtMS          bool
	NewAtMS          int64
	ResetAttempt     bool
	UnleasedOnly     bool
}

// BucketInspection is a point-in-time diagnostic snapshot of one active queue
// bucket (pointer), combining depth/cardinality/burndown telemetry with
// resolved hierarchical priority and pause state.
type BucketInspection struct {
	BucketRankingEntry
	Priority uint16
	Paused   bool
}

// ItemInspection is a point-in-time diagnostic snapshot of one live item
// combining its StoredItem, its bucket's telemetry, its 0-based queue position
// ahead in its bucket, and estimated start/finish ETAs.
type ItemInspection struct {
	Item            StoredItem
	Bucket          BucketInspection
	Position        int64 // 0-based items ahead of this item in its bucket (0 if InProg)
	PositionExact   bool
	ScheduledWaitMS int64   // max(0, Item.AtMS - nowMS)
	EstQueueWaitSec float64 // estimated wait due to items ahead in bucket
	EstStartETASec  float64 // max(ScheduledWaitMS/1000, EstQueueWaitSec)
	EstFinishETASec float64 // EstStartETASec + estExecSec
	ETAKnown        bool
	ETASource       string
}

// QueueStore is the domain-agnostic per-shard hot queue storage interface.
//
// Post-Deadline Lease Contract (Option A — Token-Fenced Until Scavenge Commits):
// AckLease, ExtendLease, ConfirmLease, CommitLease, UnclaimAndPark, and Requeue
// are strictly fenced by LeaseToken rather than wall-clock deadline alone. A
// matching LeaseToken continues to succeed even after nowMS >= LeaseExpiresAtMS
// until Scavenge commits a requeue/ack WAL record that removes or re-tokenizes
// the lease. Once Scavenge commits, any stale token fails deterministically
// with ErrInvalidLease. Conversely, if ExtendLease commits before a racing
// Scavenge commits, the stale Scavenge is a clean no-op and does not evict the
// renewed lease.
type QueueStore interface {
	Enqueue(ctx context.Context, req EnqueueReq) (EnqueueResp, error)
	ClaimBatch(ctx context.Context, req ClaimBatchReq) (ClaimBatchResp, error)
	ExtendLease(ctx context.Context, req ExtendLeaseReq) error
	ConfirmLease(ctx context.Context, req ConfirmLeaseReq) error
	ConfirmLeaseBatch(ctx context.Context, req ConfirmLeaseBatchReq) (ConfirmLeaseBatchResp, error)
	AckLease(ctx context.Context, req AckLeaseReq) error
	AckLeaseBatch(ctx context.Context, req AckLeaseBatchReq) (AckLeaseBatchResp, error)
	CommitLease(ctx context.Context, req CommitLeaseReq) ([]EnqueueResp, error)
	UnclaimAndPark(ctx context.Context, req UnclaimAndParkReq) error
	Requeue(ctx context.Context, req RequeueReq) error
	CancelGroup(ctx context.Context, req CancelGroupReq) error
	CancelItem(ctx context.Context, req CancelItemReq) error
	BulkCancel(ctx context.Context, req BulkCancelReq) error
	ParkBucket(ctx context.Context, req ParkBucketReq) error
	WakeGroup(ctx context.Context, req WakeGroupReq) error
	SetScopePriority(ctx context.Context, req SetScopePriorityReq) error
	PauseScope(ctx context.Context, req PauseScopeReq) error
	UnpauseScope(ctx context.Context, req PauseScopeReq) error
	IsScopePaused(level uint8, scopeID [16]byte) bool
	GetItem(ctx context.Context, itemIDHash ItemKey) (StoredItem, error)
	PeekPointer(ctx context.Context, req PeekPointerReq) ([]StoredItem, error)
	ScopeStats(scope ScopePath, level uint8) ScopeStatsResp
	ListPointers(scope ScopePath, level uint8) []PointerSummary
	ReadyPointers() []ReadyEvent
	MutateItemByID(ctx context.Context, req MutateItemByIDReq) error
	Scavenge(ctx context.Context, req ScavengeReq) (ScavengeResp, error)
	ItemsByGroup(ctx context.Context, groupID [16]byte) (ItemsByGroupResp, error)
	GroupSketches(groupScope [16]byte) (GroupSketchesSnapshot, bool)
	ClientDeathStats() ClientDeathSnapshot
	TelemetrySnapshot(nowMS int64, opts TopKOptions) TopKSnapshot
	InspectBucket(ptr PointerKey) (BucketInspection, bool)
	InspectItem(ctx context.Context, itemIDHash ItemKey) (ItemInspection, error)
	GetSingletonRunID(scopeL4, keyHash [16]byte) ([16]byte, bool, error)
	ReleaseSingleton(ctx context.Context, req ReleaseSingletonReq) ([16]byte, bool, error)
	InspectRun(scopeL4, groupID [16]byte) InspectRunResp
	Stats() QueueStats
	Close() error
}

// ErrRunNotTracked reports that the run tracker has no entry for a GroupID, or
// has one under another L4.  a caller that reads it as "no jobs" can finalize
// a run that still has jobs, so it must retry or fail instead.
var ErrRunNotTracked = errors.New("statestore/queue: run not tracked")
