package queue

import (
	"context"
	"errors"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
)

// Sentinel errors returned by QueueStore, Table, and Shard operations.
var (
	ErrNotFound      = errors.New("statestore/queue: not found")
	ErrDuplicateItem = errors.New("statestore/queue: duplicate item")
	ErrInvalidLease  = errors.New("statestore/queue: invalid or expired lease")
	ErrOverlayFull   = errors.New("statestore/queue: overlay budget exhausted")
	ErrArenaFull     = errors.New("statestore/queue: arena capacity exhausted")
	ErrInvalidArg    = errors.New("statestore/queue: invalid argument")
	ErrCanceled      = errors.New("statestore/queue: item or group canceled")
	ErrClosed        = errors.New("statestore/queue: store closed")
	ErrFenced                 = errors.New("statestore/queue: shard fenced")
	ErrNotFenced              = errors.New("statestore/queue: shard must be fenced")
	ErrTruncateBelowCommitted = errors.New("statestore/queue: truncate LSN below committed or applied floor")
)

const (
	// MaxItemIDBytes is the maximum allowed byte length of an opaque ItemID.
	MaxItemIDBytes = 256
	// MaxClientIDBytes is the maximum allowed byte length of an opaque ClientID.
	MaxClientIDBytes = 64
	// MaxConstraintKeysBytes is the maximum allowed byte length of ConstraintKeys,
	// aligned with coldqueue.MaxColdConstraintKeysBytes (65535).
	MaxConstraintKeysBytes = coldqueue.MaxColdConstraintKeysBytes
	// MaxItemPayloadBytes is the maximum allowed byte length of a single item
	// payload (3 MiB), guaranteed to fit inside coldqueue.MaxColdItemRecordBytes
	// even with maximum header, ItemID, and ConstraintKeys.
	MaxItemPayloadBytes = 3 << 20
)

// EnqueueReq enqueues one opaque item onto Pointer at scheduled time AtMS.
type EnqueueReq struct {
	Pointer        PointerKey
	ItemID         []byte
	GroupID        [16]byte
	AtMS           int64
	Flags          uint16
	PointerFlags   uint16
	Sequential     bool
	ConstraintKeys []byte
	Payload        []byte
	// KeySample is an optional opaque key representation recorded in the
	// group's Top-K observability sketch (defaults to Pointer.KeyHash when empty).
	KeySample []byte
}

// EnqueueResp is returned by Enqueue and CommitLease.
type EnqueueResp struct {
	LSN        uint64
	ItemIDHash uint64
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
	Pointer          PointerKey
	ItemID           []byte
	ItemIDHash       uint64
	GroupID          [16]byte
	AtMS             int64
	EnqueueLSN       uint64
	Flags            uint16
	ConstraintKeys   []byte
	Payload          []byte
	LeaseToken          uint64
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
}

// ExtendLeaseReq extends (and optionally confirms) an active lease.
type ExtendLeaseReq struct {
	ItemIDHash    uint64
	LeaseToken    uint64
	NewLeaseTTLMS int64
	Confirm       bool
	ClientID      string
}

// ConfirmLeaseReq confirms a provisional lease (Provisional: true -> false)
// and extends its deadline by LeaseTTLMS (defaults to DefaultLeaseTTLMS).
type ConfirmLeaseReq struct {
	ItemIDHash uint64
	LeaseToken uint64
	LeaseTTLMS int64
	ClientID   string
}

// AckLeaseReq permanently completes and removes an active lease.
type AckLeaseReq struct {
	ItemIDHash uint64
	LeaseToken uint64
	ClientID   string
}

// CommitLeaseReq atomically acknowledges an active lease and enqueues zero or
// more follow-up items in a single WAL record.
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
	// RequeueAtMS optionally overrides the returned items' AtMS when > 0.
	RequeueAtMS int64
	ClientID    string
}

// RequeueReq returns a leased item back into the queue at NewAtMS, optionally
// moving pointers or updating flags/payload.
type RequeueReq struct {
	ItemIDHash     uint64
	LeaseToken     uint64
	NewAtMS        int64
	NewPointer     *PointerKey
	Flags          *uint16
	Payload        []byte
	ReplacePayload bool
	ClientID       string
}

// CancelGroupReq cancels every live item belonging to GroupID and installs a
// tombstone for lazy cold skipping.
type CancelGroupReq struct {
	GroupID [16]byte
}

// CancelItemReq cancels one specific item by ItemIDHash.
type CancelItemReq struct {
	Pointer    PointerKey
	ItemIDHash uint64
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

// ScavengeReq scans expired active leases and stages explicit requeue/ack WAL
// records for up to MaxItems expired leases.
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
}

// GroupJobSummary describes one tracked live job for a GroupID.
type GroupJobSummary struct {
	ItemIDHash  uint64
	PointerHash coldqueue.PointerHash
	Pointer     PointerKey
	AtMS        int64
	EnqueueLSN  uint64
	InProg      bool
	InL0        bool
	InCold      bool
	ColdLoc     coldqueue.ColdLocHint
}

// ItemsByGroupResp is returned by ItemsByGroup.
type ItemsByGroupResp struct {
	GroupID [16]byte
	Items   []GroupJobSummary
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
	DepthHistogram      [DepthHistBins]uint64
	BacklogSize         int64
}

// QueueStats reports exact queue accounting and resource conservation metrics.
type QueueStats struct {
	BacklogSize        int64
	InProgCount        int64
	ReadyPointerCount  int64
	ParkedPointerCount int64
	HotItemCount       int64
	L0ItemCount        int64
	ColdItemCount      int64
	AllocatedHotChunks int64
	AllocatedHotBytes  int64
	AdaptiveKHot       int
	OverlayBytes       int64
	CommittedLSN       uint64
	PersistedCommitLSN uint64
	AppliedLSN         uint64
	CheckpointLSN      uint64
	CanceledGroups     int64
	CanceledItems      int64
	CanceledPointers   int64
	BulkCancelRules    int64
}

// ClientDeathEntry holds bounded DRAM lease-expiry and zombie-rejection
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
	AckLease(ctx context.Context, req AckLeaseReq) error
	CommitLease(ctx context.Context, req CommitLeaseReq) ([]EnqueueResp, error)
	UnclaimAndPark(ctx context.Context, req UnclaimAndParkReq) error
	Requeue(ctx context.Context, req RequeueReq) error
	CancelGroup(ctx context.Context, req CancelGroupReq) error
	CancelItem(ctx context.Context, req CancelItemReq) error
	BulkCancel(ctx context.Context, req BulkCancelReq) error
	ParkBucket(ctx context.Context, req ParkBucketReq) error
	WakeGroup(ctx context.Context, req WakeGroupReq) error
	Scavenge(ctx context.Context, req ScavengeReq) (ScavengeResp, error)
	ItemsByGroup(ctx context.Context, groupID [16]byte) (ItemsByGroupResp, error)
	GroupSketches(groupScope [16]byte) (GroupSketchesSnapshot, bool)
	ClientDeathStats() ClientDeathSnapshot
	TelemetrySnapshot(nowMS int64, opts TopKOptions) TopKSnapshot
	Stats() QueueStats
	Close() error
}
