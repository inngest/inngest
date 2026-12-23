package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// Role selects whether a Partition serves primary reads/claims/writes or
// performs metadata-only follower WAL replay.
type Role uint8

const (
	RolePrimary Role = iota + 1
	RoleFollower
)

const (
	DefaultHotHeadMaxItems        = 256
	DefaultDirectColdLeadMS int64 = 60_000
	DefaultMaxParkTTLMS     int64 = 60_000
	DefaultCheckpointFile         = "queue_v2_checkpoint.bin"

	// ScavengeDropLimit is the confirmed scavenge count at which a poison-pill
	// item is dropped rather than re-queued.
	ScavengeDropLimit = 20

	// maxMissingColdRefs bounds the memory of missingColdRefs.
	maxMissingColdRefs = 65_536
	// missingColdScanRows is the number of index rows that one pass checks for
	// missing payloads after the rows that the claim scanned.
	missingColdScanRows = 1024
	// maxColdScanChunk bounds each stateless cursor continuation chunk inside
	// ClaimBatch so scanning past large runs of window-canceled rows stays O(N)
	// with bounded per-chunk allocations.
	maxColdScanChunk = 1024
	// maxMissingColdPasses bounds the passes of one claim.  the next claim
	// continues after the recorded jobs.
	maxMissingColdPasses = 8
)

// Config configures a single-partition Queue engine core.
type Config struct {
	PartitionID    partition.PartitionID
	OwnershipEpoch partition.OwnershipEpoch
	Role           Role

	ColdStore      *coldstore.Store
	Index          coldstore.IndexBackend
	FS             sys.FileStore
	CheckpointPath string
	Clock          sys.Clock
	Logger         *slog.Logger
	ReadySink      ReadySink

	Budget        *ElasticArenaBudget
	Arena         *Arena
	ArenaMaxBytes int64

	HotHeadMaxItems         int
	DirectColdLeadMS        int64
	MaxParkTTLMS            int64
	DefaultProvisionalTTLMS int64
	DefaultLeaseTTLMS       int64
	ScavengeDropLimit       uint32
	DeferEngineApply        bool

	// OnEnvelope is invoked strictly off all lockrank mutexes in strict
	// FirstSeq order when a primary command produces a MutationEnvelope.
	OnEnvelope func(env partition.MutationEnvelope) error

	// StageLocker optionally replaces the internal stageOrderMu with a
	// caller-provided ranked mutex so sibling staging paths share one strict
	// PartitionSeq ordering lock without nested locks.
	StageLocker sync.Locker

	// BeforeStage is optionally invoked under StageLocker before commitMu is
	// acquired in submitPrimaryOps (for example to sync PartitionSeq floors).
	BeforeStage func(ctx context.Context) error

	// HasPendingSequentialEnqueue checks external staging before a claim
	// enters the WAL.  a pending enqueue can make a parallel scan invalid.
	HasPendingSequentialEnqueue func(queue.PointerKey) bool

	// OnStageEnvelope splits primary replication into two phases:
	// Phase 1 runs under StageLocker (off commitMu) to stage into the WAL and
	// enqueue into the ordered apply queue, returning a finish callback.
	// Phase 2 runs finish(ctx) after releasing StageLocker so concurrent writes
	// pipeline across WAL flush and replication RTTs. When externallyApplied is
	// true, the caller's ordered apply loop drives ApplyCommittedBySeq.
	OnStageEnvelope func(ctx context.Context, env partition.MutationEnvelope) (finish func(context.Context) error, externallyApplied bool, err error)

	// OnParkExpiredLag is optionally invoked on primary when a deadline-driven
	// conditional unpark clears FlagParked, receiving the lag in milliseconds
	// between the park deadline and the applied unpark timestamp.
	OnParkExpiredLag func(lagMS int64)
}

func (c *Config) normalize() error {
	if !c.PartitionID.Valid() {
		return partition.ErrInvalidPartitionID
	}
	if !c.OwnershipEpoch.Valid() {
		return partition.ErrInvalidOwnershipEpoch
	}
	if c.Role == 0 {
		c.Role = RolePrimary
	}
	if c.Role != RolePrimary && c.Role != RoleFollower {
		return queue.ErrInvalidArg
	}
	if c.ColdStore == nil {
		return fmt.Errorf("%w: ColdStore is required", queue.ErrInvalidArg)
	}
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	if c.CheckpointPath == "" {
		c.CheckpointPath = DefaultCheckpointFile
	}
	if c.HotHeadMaxItems <= 0 {
		c.HotHeadMaxItems = DefaultHotHeadMaxItems
	}
	if c.DirectColdLeadMS <= 0 {
		c.DirectColdLeadMS = DefaultDirectColdLeadMS
	}
	if c.MaxParkTTLMS <= 0 {
		c.MaxParkTTLMS = DefaultMaxParkTTLMS
	}
	if c.DefaultProvisionalTTLMS <= 0 {
		c.DefaultProvisionalTTLMS = queue.DefaultProvisionalTTLMS
	}
	if c.DefaultLeaseTTLMS <= 0 {
		c.DefaultLeaseTTLMS = queue.DefaultLeaseTTLMS
	}
	if c.ScavengeDropLimit == 0 {
		c.ScavengeDropLimit = ScavengeDropLimit
	}
	return nil
}

// EnqueueResp summarizes one enqueued item.
type EnqueueResp struct {
	Seq             partition.PartitionSeq
	ItemKey         queue.ItemKey
	ExistingGroupID [16]byte
	DirectCold      bool
}

// ClaimBatchReq requests up to MaxItems due items from Pointer.
type ClaimBatchReq struct {
	Pointer     queue.PointerKey
	MaxItems    int
	MaxBytes    int64
	LookaheadMS int64
	LeaseTTLMS  int64
	Provisional bool
	Sequential  bool
	ClientID    string

	// ItemOverheadBytes is added to each item's ID, constraint keys and payload
	// when the claim counts toward MaxBytes.  the first item is always returned,
	// even when it is larger than MaxBytes.
	ItemOverheadBytes int64
}

// ClaimedItem is one item leased or provisionally reserved by ClaimBatch.
type ClaimedItem struct {
	Pointer             queue.PointerKey
	ItemID              []byte
	ItemKey             queue.ItemKey
	GroupID             [16]byte
	AtMS                int64
	EnqueueSeq          uint64
	Flags               uint16
	ConstraintKeys      []byte
	Payload             []byte
	Token               queue.LogicalLeaseToken
	LeaseExpiresAtMS    int64
	ClientID            string
	Provisional         bool
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	IsCold              bool
}

// ClaimBatchResp is returned by ClaimBatch.
type ClaimBatchResp struct {
	Items                   []ClaimedItem
	RemainingCount          int64
	NextAtMS                int64
	AwaitingConfirm         bool
	ProvisionalLeaseUntilMS int64
	ReadinessSeq            uint64
	Parked                  bool
	WakeAtMS                int64
	// RetrySelection keeps the pointer ready after a read collision or
	// a change to sequential order.  neither requires a new ready event.
	RetrySelection bool
}

// ConfirmLeaseReq confirms a volatile provisional reservation into a replicated lease.
type ConfirmLeaseReq struct {
	ItemKey    queue.ItemKey
	Token      queue.LogicalLeaseToken
	LeaseTTLMS int64
	ClientID   string
}

// ConfirmLeaseResp returns the replicated LogicalLeaseToken and deadline.
type ConfirmLeaseResp struct {
	Token            queue.LogicalLeaseToken
	LeaseExpiresAtMS int64
}

// ExtendLeaseReq extends an active confirmed lease fenced by LogicalLeaseToken.
type ExtendLeaseReq struct {
	ItemKey       queue.ItemKey
	Token         queue.LogicalLeaseToken
	NewLeaseTTLMS int64
	ClientID      string
}

// RequeueReq returns an active confirmed lease back to the queue on its
// existing pointer.
type RequeueReq struct {
	ItemKey        queue.ItemKey
	Token          queue.LogicalLeaseToken
	NewAtMS        int64
	Flags          *uint16
	Attempt        *uint32
	Payload        []byte
	ReplacePayload bool
	ClientID       string
}

// AckLeaseReq permanently completes and deletes an active confirmed lease.
type AckLeaseReq struct {
	ItemKey          queue.ItemKey
	Token            queue.LogicalLeaseToken
	ClientID         string
	IdempotencyTTLMS int64
}

// CommitLeaseReq atomically acknowledges Ack and enqueues Next follow-up items
// in one WAL mutation envelope.
type CommitLeaseReq struct {
	Ack  AckLeaseReq
	Next []queue.EnqueueReq
}

// Stats reports point-in-time Queue partition counts and watermarks.
type Stats struct {
	HotItems                 int64
	ColdItems                int64
	InProgItems              int64
	ProvisionalItems         int64
	LivePointers             int64
	AppliedSeq               partition.PartitionSeq
	CommittedSeq             partition.PartitionSeq
	StagedSeq                partition.PartitionSeq
	CheckpointSeq            partition.PartitionSeq
	NextQueueID              uint64
	OwnershipEpoch           partition.OwnershipEpoch
	FollowerColdPayloadReads uint64
	FollowerExactIndexProbes uint64
	PendingFinalizeCount     int64
	ColdSegmentMissing       uint64
	DigestChecks             uint64
	DigestMismatches         uint64
}

// CheckpointInfo summarizes a completed Checkpoint call.
type CheckpointInfo struct {
	CheckpointSeq    partition.PartitionSeq
	CheckpointWALSeq uint64
	NextQueueID      uint64
	OwnershipEpoch   partition.OwnershipEpoch
	Data             []byte
}

type partitionStripe struct {
	mu           lockrank.Mutex[lockrank.QueueStripe]
	store        *desc.Store
	liveQIDs     map[uint64]struct{}
	liveQIDCount atomic.Int64

	// coldMutateGen is incremented whenever a cold item in this stripe is
	// deleted or rewritten in place (Requeue/Unclaim/MutateItemByID/Ack/Cancel).
	// Partition-wide operations (checkpoint cancel pruning, restore) bump all
	// 256 stripes via incrementColdMutateGens. ClaimBatch snapshots and checks
	// its pointer's stripe so unrelated stripes never invalidate each other.
	coldMutateGen atomic.Uint64

	// coldRewriteGen is incremented ONLY when a cold row may be inserted or
	// rewritten to an earlier AtMS ahead of an active scan cursor (cold
	// Requeue/Unclaim/MutateItemByID rewrites, hot->cold spills, restore).
	// Pure cold deletes (AckLease, CommitLease, CancelItem, CancelPointer,
	// Scavenge drop) bump coldMutateGen only so multi-chunk cold scans do not
	// discard their cursor or reading pins on concurrent acks.
	coldRewriteGen atomic.Uint64
}

type queuedEnvelope struct {
	sequentialPointers        []queue.PointerKey
	sequentialPointersChecked bool
	enqItemKeys               []queue.ItemKey
	enqItemKeysChecked        bool
	footprint                 *itemFootprint
	env                       partition.MutationEnvelope
	lastSeq                   partition.PartitionSeq
	stagedInWAL               bool
	externallyApplied         bool
	committed                 bool
	applied                   bool
	aborted                   bool
	uncertainCommit           bool
	closedDone                bool
	done                      chan struct{}
	outcome                   *applyOutcome
	err                       error
}

// closeDoneLocked closes q.done at most once. Caller holds p.commitMu.
func (q *queuedEnvelope) closeDoneLocked() {
	if q.done != nil && !q.closedDone {
		q.closedDone = true
		close(q.done)
	}
}

type applyOutcome struct {
	err                  error
	opErrs               []error
	firstSeq             partition.PartitionSeq
	enqueueResps         []EnqueueResp
	claimTokens          []queue.LogicalLeaseToken
	confirmToken         queue.LogicalLeaseToken
	confirmExpires       int64
	confirmTokens        []queue.LogicalLeaseToken
	confirmExpiresList   []int64
	scavengeResp         queue.ScavengeResp
	unparkedCount        int
	singletonPrevGroupID [16]byte
	singletonReleased    bool
	prevalidatedReject   bool
}

// Partition implements the single-partition Queue engine core combining
// queue/desc descriptors, hot Arena slabs, coldstore/coldlog cold tiering,
// logical-only InProgEntry leases, volatile provisional reservations, and
// deterministic WAL apply and checkpointing.
//
// Lock hierarchy (strict ascending lockrank order):
//
//	QueueColdGate [12] -> QueueCommit [13] -> QueueStripe [14] ->
//	QueueInProg [15] -> QueueTracker [16] -> QueueTombLeaf [32] ->
//	QueueProv [36] -> QueueArenaBudget [37] -> QueueArena [38] ->
//	ColdStoreWrite [44] -> ColdStoreMeta [45] ->
//	ColdLogWrite [46] -> ColdLogMeta [47] -> ColdLogIO [48] -> ColdLogReadPool [49]
//
// A goroutine never holds two QueueStripe locks simultaneously and never holds
// any lockrank mutex across OnEnvelope or ReadySink callbacks.
type Partition struct {
	cfg    Config
	partID partition.PartitionID
	clock  sys.Clock
	cold   *coldstore.Store
	index  coldstore.IndexBackend
	sink   ReadySink

	arena       *Arena
	ownsArena   bool
	budget      *ElasticArenaBudget
	inProg      *inProgStore
	prov        *provStore
	tracker     *trackerStore
	itemPtrHint *itemPtrIndex
	runs        *runLifecycleStore
	seen        *seenRing
	telemetry   *telemetryStore
	stripes     [queue.StripeCount]partitionStripe
	coldGateMu  lockrank.Mutex[lockrank.QueueColdGate]
	commitMu    lockrank.Mutex[lockrank.QueueCommit]

	// stageOrderMu serializes primary staging and OnEnvelope delivery in strict
	// FirstSeq order without holding any lower lockrank mutex across OnEnvelope.
	stageOrderMu lockrank.Mutex[lockrank.QueueGroupPartStage]

	// checkpointMu serializes Checkpoint, RestoreFromCheckpoint, and Close
	// outside coldGateMu and commitMu so checkpoint disk I/O runs off-lock.
	checkpointMu lockrank.Mutex[lockrank.QueueReclaim]

	// Atomic mirrors for lock-free / provStore-synchronized lifecycle checks.
	closedAtomic atomic.Bool
	epochAtomic  atomic.Uint64
	role         atomic.Uint32
	// applyFailed is true when applyErr is set.
	applyFailed atomic.Bool

	// Guarded by commitMu.
	closed            bool
	reclaimPauseDepth int
	// applyErr is the storage error that stopped a mutation halfway.  only a new
	// Partition clears it.  a checkpoint of the current state loses the job that
	// the mutation was moving, and a retry skips it.
	applyErr                 error
	ownershipEpoch           partition.OwnershipEpoch
	seq                      *partition.Sequencer
	qidSeq                   *desc.QueueIDSeq
	stagedSeq                partition.PartitionSeq
	admissionSeq             atomic.Uint64
	committedSeq             partition.PartitionSeq
	appliedSeq               partition.PartitionSeq
	appliedSeqAtomic         atomic.Uint64
	checkpointSeq            partition.PartitionSeq
	checkpointWALSeq         uint64
	lastAppliedWALSeq        uint64
	minUncheckpointedWALSeq  uint64
	hasCheckpointed          bool
	dirtyCheckpoint          bool
	hasExternalSeqGaps       bool
	ckptInFlight             bool
	ckptInFlightMinWALSeq    uint64
	ckptInFlightDirty        bool
	needsUncheckpointedPurge bool
	pendingExternalCut       coldstore.CheckpointCut
	hasPendingExternalCut    bool
	inFlightCutWALSeq        uint64
	beforeCommitCutHook      func() error
	pendingQueue             []*queuedEnvelope
	pendingEnqueueCount      atomic.Int32
	termCounter              uint64
	shardTerm                uint64
	lastAppliedNowMS         int64
	lastAppliedNowMSAtomic   atomic.Int64

	// Lock-free O(1) live state counters for HasLeaderWork, park expiry, and O(1) empty-partition probes.
	liveHotItems       atomic.Int64
	liveColdItems      atomic.Int64
	liveParkedPtrs     atomic.Int64
	liveQIDsTotal      atomic.Int64
	earliestParkWakeMS atomic.Int64

	// readyEventSeq + readySeqEpoch stamp globally process-monotonic EventSeq
	// numbers under st.mu (high 24 bits = per-Open epoch, low 40 bits = local
	// counter) so off-lock dispatch, snapshot resyncs, partition reopens,
	// WipeForInstall/ResetFromSnapshot, and G1->G2->G1 bounce-backs never
	// regress EventSeq or install stale ReadyHub state.
	readySeqEpoch atomic.Uint64
	readyEventSeq atomic.Uint64

	// Derived per-partition park expiry min-heap, guarded by commitMu.
	// Descriptors' FlagParked + ParkSide remain authoritative.
	parked parkedIndex

	// Park expiry observability counters (lock-free atomic reads).
	parkExpiredTotal          atomic.Uint64
	parkExpirySupersededTotal atomic.Uint64
	parkExpiryLagSumMS        atomic.Uint64
	parkExpiryLagCount        atomic.Uint64
	parkExpiryLagMaxMS        atomic.Int64

	// alternate a single slot so neither class can block the other.
	scavengeSingleTurn         atomic.Uint32
	provisionalBudgetExhausted atomic.Uint64
	confirmedBudgetExhausted   atomic.Uint64

	// Observability & invariant counters.
	followerColdPayloadReads atomic.Uint64
	followerExactIndexProbes atomic.Uint64
	coldSegmentMissing       atomic.Uint64
	scavengeDropped          atomic.Int64

	// Runtime enumerable replica digest state (digestSeq, digestAt, and
	// parkedDigest are guarded by commitMu; counters and sequence mirrors are
	// atomic for lock-free Stats/tick inspection).
	parkedDigest           logicalDigest
	digestSeq              uint64
	digestAt               logicalDigest
	digestSeqAtomic        atomic.Uint64
	lastNonDigestSeqAtomic atomic.Uint64
	lastVerifiedDigestSeq  atomic.Uint64
	digestChecks           atomic.Uint64
	digestMismatches       atomic.Uint64

	// missingColdRefs contains the payload refs of index rows whose segment is
	// gone from this replica.  claims pass over those rows and leave them in the
	// index.  it is never replicated, so another replica can deliver the jobs.
	missingColdMu       sync.RWMutex
	missingColdRefs     map[coldlog.PayloadRef]missingColdRow
	missingColdRefCount atomic.Int64 // len(missingColdRefs), read without the lock

	// tierTransitionGen is an atomic seqlock counter (odd during in-memory
	// tier handoffs under commitMu, even at rest) paired with transitioningKeys
	// for items mid-spill/rewrite across cold I/O so lock-free PrevalidateEnqueue
	// never misses an item moving between tiers without stalling unrelated keys.
	tierTransitionGen  atomic.Uint64
	transitioningCount atomic.Int32
	transitioningMu    sync.Mutex
	transitioningKeys  []queue.ItemKey
}

const (
	readyEventSeqLocalBits = 40
	readyEventSeqLocalMask = (uint64(1) << readyEventSeqLocalBits) - 1
)

// globalReadyEventEpoch assigns a strictly increasing epoch to every opened
// Partition instance so EventSeq values remain globally monotonic across
// Partition reopens, WipeForInstall/ResetFromSnapshot, and G1->G2->G1 moves
// without per-event cross-partition atomic contention.
var globalReadyEventEpoch atomic.Uint64

func (p *Partition) nextReadyEventSeq() uint64 {
	ep := p.readySeqEpoch.Load()
	if ep == 0 {
		ep = globalReadyEventEpoch.Add(1)
		if !p.readySeqEpoch.CompareAndSwap(0, ep) {
			ep = p.readySeqEpoch.Load()
		}
	}
	n := p.readyEventSeq.Add(1)
	if n == 0 || n >= (uint64(1)<<readyEventSeqLocalBits) {
		ep = globalReadyEventEpoch.Add(1)
		p.readySeqEpoch.Store(ep)
		p.readyEventSeq.Store(1)
		n = 1
	}
	return (ep << readyEventSeqLocalBits) | (n & readyEventSeqLocalMask)
}

func (p *Partition) beginTierTransitionLocked() {
	v := p.tierTransitionGen.Add(1)
	assertInvariant(v&1 == 1, "queue/engine: beginTierTransitionLocked expected odd generation")
}

func (p *Partition) endTierTransitionLocked() {
	v := p.tierTransitionGen.Add(1)
	assertInvariant(v&1 == 0, "queue/engine: endTierTransitionLocked expected even generation")
}

func (p *Partition) addTransitioningKey(key queue.ItemKey) {
	p.transitioningMu.Lock()
	p.transitioningKeys = append(p.transitioningKeys, key)
	p.transitioningCount.Add(1)
	p.transitioningMu.Unlock()
}

func (p *Partition) clearTransitioningKey(key queue.ItemKey) {
	p.transitioningMu.Lock()
	for i := len(p.transitioningKeys) - 1; i >= 0; i-- {
		if p.transitioningKeys[i] == key {
			last := len(p.transitioningKeys) - 1
			p.transitioningKeys[i] = p.transitioningKeys[last]
			p.transitioningKeys[last] = queue.ItemKey{}
			p.transitioningKeys = p.transitioningKeys[:last]
			p.transitioningCount.Add(-1)
			break
		}
	}
	p.transitioningMu.Unlock()
}

func (p *Partition) hasTransitioningKey(key queue.ItemKey) bool {
	if p.transitioningCount.Load() == 0 {
		return false
	}
	p.transitioningMu.Lock()
	found := false
	for _, k := range p.transitioningKeys {
		if k == key {
			found = true
			break
		}
	}
	p.transitioningMu.Unlock()
	return found
}

// Open initializes a Queue Partition, restoring any persisted checkpoint
// from cfg.FS, loading durable item-delete tombstones from cfg.Index, and
// reconciling cold counts/watermarks against cfg.ColdStore.
func Open(ctx context.Context, cfg Config) (*Partition, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := cfg.normalize(); err != nil {
		return nil, err
	}

	arena := cfg.Arena
	ownsArena := false
	if arena == nil {
		arena = NewArena(ArenaConfig{
			Budget:   cfg.Budget,
			MaxBytes: cfg.ArenaMaxBytes,
		})
		ownsArena = true
	}

	p := &Partition{
		cfg:            cfg,
		partID:         cfg.PartitionID,
		clock:          cfg.Clock,
		cold:           cfg.ColdStore,
		index:          cfg.Index,
		sink:           cfg.ReadySink,
		arena:          arena,
		ownsArena:      ownsArena,
		budget:         cfg.Budget,
		inProg:         newInProgStore(),
		prov:           newProvStore(1),
		tracker:        newTrackerStore(),
		itemPtrHint:    newItemPtrIndex(),
		runs:           newRunLifecycleStore(),
		seen:           newSeenRing(),
		telemetry:      newTelemetryStore(),
		ownershipEpoch: cfg.OwnershipEpoch,
		seq:            partition.NewSequencer(0),
		qidSeq:         desc.NewQueueIDSeq(0),
		termCounter:    1,
	}
	p.role.Store(uint32(cfg.Role))
	p.epochAtomic.Store(uint64(cfg.OwnershipEpoch))
	p.readySeqEpoch.Store(globalReadyEventEpoch.Add(1))
	p.earliestParkWakeMS.Store(math.MaxInt64)
	for i := range p.stripes {
		p.stripes[i].store = desc.NewStore()
		p.stripes[i].liveQIDs = make(map[uint64]struct{})
	}
	if ownsArena {
		arena.SetEvictor(p)
	}

	cfg.ColdStore.EnableSingleCut(0)

	sm := cfg.ColdStore.StoreMeta()
	if sm.NextQueueID > 0 {
		p.qidSeq.Restore(sm.NextQueueID)
	}
	if maxKnownQIDSeq := desc.QueueIDSeqNum(cfg.ColdStore.MaxKnownQueueID()); maxKnownQIDSeq > 0 {
		p.qidSeq.Restore(maxKnownQIDSeq)
	}

	if cfg.FS != nil {
		if raw, ok, err := readCheckpointFile(cfg.FS, cfg.CheckpointPath); err != nil {
			if ownsArena {
				arena.Close()
			}
			return nil, err
		} else if ok && len(raw) > 0 {
			if rerr := p.restoreFromCheckpoint(ctx, raw, true); rerr != nil {
				if ownsArena {
					arena.Close()
				}
				return nil, rerr
			}
		}
	}

	// If no checkpoint was restored and Pebble has never had a checkpoint
	// committed or staged (AppliedCutSeq == 0 && AppliedWALSeq == 0), purge any
	// pre-first-checkpoint cold rows immediately before reconcileColdCounts.
	// When AppliedCutSeq > 0 || AppliedWALSeq > 0 (e.g. MoveDst or external
	// checkpoint snapshot awaiting RestoreFromCheckpoint), defer purge via
	// needsUncheckpointedPurge inside reconcileColdCounts.
	if !p.hasCheckpointed && cfg.ColdStore.AppliedCutSeq() == 0 && sm.AppliedWALSeq == 0 {
		if p.hasAnyColdStoreData() || cfg.ColdStore.MaxKnownQueueID() > 0 {
			if perr := cfg.ColdStore.PurgeAboveSeq(ctx, 0); perr != nil {
				if ownsArena {
					arena.Close()
				}
				return nil, perr
			}
		}
	}

	if !p.hasCheckpointed {
		if err := p.reconcileColdCounts(ctx); err != nil {
			if ownsArena {
				arena.Close()
			}
			return nil, err
		}
	}

	if cfg.OwnershipEpoch > p.ownershipEpoch {
		p.ownershipEpoch = cfg.OwnershipEpoch
		p.epochAtomic.Store(uint64(cfg.OwnershipEpoch))
	}

	return p, nil
}

// Close closes the Partition, freeing all live hot Arena handles and releasing
// volatile provisional reservations. Caller retains ownership of ColdStore and Budget.
func (p *Partition) Close() error {
	p.checkpointMu.Lock()
	defer p.checkpointMu.Unlock()
	p.coldGateMu.Lock()
	defer p.coldGateMu.Unlock()
	p.commitMu.Lock()
	if p.closed {
		p.commitMu.Unlock()
		return nil
	}
	p.closed = true
	p.closedAtomic.Store(true)
	for _, q := range p.pendingQueue {
		if !q.aborted {
			q.aborted = true
			q.err = queue.ErrClosed
			q.closeDoneLocked()
		}
	}
	p.pendingQueue = nil
	p.pendingEnqueueCount.Store(0)
	if p.hasPendingExternalCut {
		p.hasPendingExternalCut = false
		p.pendingExternalCut = coldstore.CheckpointCut{}
		p.inFlightCutWALSeq = 0
		if p.cold != nil {
			p.cold.AbortCheckpointCut()
		}
	}
	p.inFlightCutWALSeq = 0
	p.needsUncheckpointedPurge = false
	p.liveHotItems.Store(0)
	p.liveColdItems.Store(0)
	p.liveParkedPtrs.Store(0)
	p.parked.Clear()
	p.earliestParkWakeMS.Store(math.MaxInt64)
	p.commitMu.Unlock()

	p.prov.ClearAll()
	p.itemPtrHint.Clear()
	p.runs.Clear()
	p.seen.Clear()
	if p.ownsArena {
		p.arena.Close()
	} else {
		// Release all hot handles from caller-owned shared Arena so no slots leak.
		for _, ip := range p.inProg.Clear() {
			if ip.HotHandle != 0 {
				p.arena.Free(ip.HotHandle)
			}
		}
		for i := range p.stripes {
			st := &p.stripes[i]
			st.mu.Lock()
			for qid := range st.liveQIDs {
				if h, _, ok := st.store.LookupByID(qid); ok {
					_ = st.store.ForEachHot(h, func(it desc.HotItem) bool {
						if it.PayloadRef != 0 {
							p.arena.Free(ArenaHandle(it.PayloadRef))
						}
						return true
					})
				}
			}
			st.store = desc.NewStore()
			p.clearLiveQIDsLocked(st)
			st.mu.Unlock()
		}
	}
	return nil
}

func (p *Partition) addLiveQIDLocked(st *partitionStripe, qid uint64) {
	if _, exists := st.liveQIDs[qid]; !exists {
		st.liveQIDs[qid] = struct{}{}
		st.liveQIDCount.Store(int64(len(st.liveQIDs)))
		p.liveQIDsTotal.Add(1)
	}
}

func (p *Partition) deleteLiveQIDLocked(st *partitionStripe, qid uint64) {
	if _, exists := st.liveQIDs[qid]; exists {
		delete(st.liveQIDs, qid)
		st.liveQIDCount.Store(int64(len(st.liveQIDs)))
		p.liveQIDsTotal.Add(-1)
	}
}

func (p *Partition) clearLiveQIDsLocked(st *partitionStripe) {
	prev := len(st.liveQIDs)
	clear(st.liveQIDs)
	st.liveQIDCount.Store(0)
	if prev > 0 {
		p.liveQIDsTotal.Add(-int64(prev))
	}
}

func (p *Partition) resetLiveQIDsLocked(st *partitionStripe) {
	prev := len(st.liveQIDs)
	st.liveQIDs = make(map[uint64]struct{})
	st.liveQIDCount.Store(0)
	if prev > 0 {
		p.liveQIDsTotal.Add(-int64(prev))
	}
}

func (p *Partition) PartitionID() partition.PartitionID { return p.partID }
func (p *Partition) Arena() *Arena                      { return p.arena }
func (p *Partition) ColdStore() *coldstore.Store        { return p.cold }
func (p *Partition) Role() Role                         { return Role(p.role.Load()) }

// PendingCutSize returns the number of deferred single-cut overlay entries
// buffered in coldstore awaiting the next Checkpoint.
func (p *Partition) PendingCutSize() int {
	if p == nil || p.cold == nil {
		return 0
	}
	return p.cold.PendingCutSize()
}

// SetBeforeCommitCutHookForTest installs a test-only hook invoked strictly
// after checkpoint.bin is atomically renamed (Phase 2b) and before
// CommitCheckpointCut (Phase 2c). Pass nil to clear.
func (p *Partition) SetBeforeCommitCutHookForTest(fn func() error) {
	p.checkpointMu.Lock()
	p.beforeCommitCutHook = fn
	p.checkpointMu.Unlock()
}

func (p *Partition) FollowerColdPayloadReads() uint64 {
	return p.followerColdPayloadReads.Load()
}

func (p *Partition) FollowerExactIndexProbes() uint64 {
	return p.followerExactIndexProbes.Load()
}

// ColdSegmentMissingCount returns the number of primary cold reads that failed
// with ErrColdSegmentMissing after retries exhausted.
func (p *Partition) ColdSegmentMissingCount() uint64 {
	return p.coldSegmentMissing.Load()
}

// HasLeaderWork reports in lock-free O(1) time whether this partition holds any
// queued hot or cold items, parked pointers, active confirmed leases, or
// volatile provisional reservations.
func (p *Partition) HasLeaderWork() bool {
	if p.closedAtomic.Load() {
		return false
	}
	return p.liveHotItems.Load() > 0 ||
		p.liveColdItems.Load() > 0 ||
		p.liveParkedPtrs.Load() > 0 ||
		p.inProg.Len() > 0 ||
		p.prov.Len() > 0
}

func updateColdMin(curMin int64, curHeadSeq uint64, hasCold bool, atMS int64, enqSeq uint64) (int64, uint64) {
	if !hasCold || atMS < curMin ||
		(atMS == curMin && enqSeq > 0 && (curHeadSeq == 0 || enqSeq < curHeadSeq)) {
		return atMS, enqSeq
	}
	return curMin, curHeadSeq
}

func (p *Partition) pushHotLocked(st *partitionStripe, h desc.QueueHandle, hi desc.HotItem) error {
	if err := st.store.PushHot(h, hi); err != nil {
		return err
	}
	p.liveHotItems.Add(1)
	return nil
}

func (p *Partition) deleteHotByIDLocked(st *partitionStripe, h desc.QueueHandle, k queue.ItemKey) (desc.HotItem, bool, error) {
	hi, ok, err := st.store.DeleteByID(h, k)
	if ok {
		p.liveHotItems.Add(-1)
	}
	return hi, ok, err
}

func (p *Partition) popEvictableTailLocked(
	st *partitionStripe,
	h desc.QueueHandle,
	maxItems int,
	maxSeq uint64,
	minAtMS int64,
	afterKey queue.ItemKey,
	hasAfter bool,
	dst []desc.HotItem,
) ([]desc.HotItem, error) {
	popped, err := st.store.PopEvictableTail(h, maxItems, maxSeq, minAtMS, afterKey, hasAfter, dst)
	if len(popped) > 0 {
		p.liveHotItems.Add(-int64(len(popped)))
	}
	return popped, err
}

func (p *Partition) setColdStateLocked(st *partitionStripe, h desc.QueueHandle, d *desc.Descriptor, newCount uint32, minAtMS int64, headSeq uint64) error {
	oldCount := d.ColdCount()
	if err := st.store.SetColdState(h, newCount, minAtMS, headSeq); err != nil {
		return err
	}
	if delta := int64(newCount) - int64(oldCount); delta != 0 {
		p.liveColdItems.Add(delta)
	}
	return nil
}

// incrementColdMutateGens bumps coldMutateGen and coldRewriteGen on every
// stripe so any concurrent ClaimBatch that scanned before a partition-wide
// change (checkpoint cancel-record pruning or RestoreFromCheckpoint) restarts
// or re-verifies.
func (p *Partition) incrementColdMutateGens() {
	for i := range p.stripes {
		p.stripes[i].coldMutateGen.Add(1)
		p.stripes[i].coldRewriteGen.Add(1)
	}
}

// coldMutateGenFor returns the current cold mutation generation for ptr's stripe.
func (p *Partition) coldMutateGenFor(ptr queue.PointerKey) uint64 {
	return p.stripes[ptr.StripeIndex()].coldMutateGen.Load()
}

// coldRewriteGenFor returns the current cold rewrite generation for ptr's stripe.
func (p *Partition) coldRewriteGenFor(ptr queue.PointerKey) uint64 {
	return p.stripes[ptr.StripeIndex()].coldRewriteGen.Load()
}

func (p *Partition) syncEarliestParkWakeLocked() {
	p.earliestParkWakeMS.Store(p.parked.EarliestWakeMS())
}

func (p *Partition) setParkedLocked(st *partitionStripe, h desc.QueueHandle, d *desc.Descriptor, wakeAtMS int64) {
	wasParked := d.HasFlag(desc.FlagParked)
	var oldWakeAtMS int64
	if wasParked {
		if ps, ok := st.store.GetParkSide(h); ok {
			oldWakeAtMS = ps.WakeAtMS
		}
	}
	_ = st.store.SetFlag(h, desc.FlagParked)
	_ = st.store.SetParkSide(h, desc.ParkSide{WakeAtMS: wakeAtMS})
	if ptr, hasPtr := st.store.PointerKeyFor(d); hasPtr {
		ptrHash := ptr.PointerHash()
		if wasParked {
			p.parkedDigest.sub(parkedPointerDigest(ptrHash, oldWakeAtMS))
		}
		p.parkedDigest.add(parkedPointerDigest(ptrHash, wakeAtMS))
		p.parked.Set(ptr, wakeAtMS)
		p.syncEarliestParkWakeLocked()
	}
	if !wasParked {
		p.liveParkedPtrs.Add(1)
	}
}

func (p *Partition) clearParkedLocked(st *partitionStripe, h desc.QueueHandle, d *desc.Descriptor) {
	if !d.HasFlag(desc.FlagParked) {
		return
	}
	var oldWakeAtMS int64
	if ps, ok := st.store.GetParkSide(h); ok {
		oldWakeAtMS = ps.WakeAtMS
	}
	if ptr, hasPtr := st.store.PointerKeyFor(d); hasPtr {
		p.parkedDigest.sub(parkedPointerDigest(ptr.PointerHash(), oldWakeAtMS))
		p.parked.Delete(ptr)
		p.syncEarliestParkWakeLocked()
	}
	_ = st.store.ClearFlag(h, desc.FlagParked)
	_ = st.store.ClearParkSide(h)
	p.liveParkedPtrs.Add(-1)
}

func (p *Partition) OwnershipEpoch() partition.OwnershipEpoch {
	return partition.OwnershipEpoch(p.epochAtomic.Load())
}

// SetOwnershipEpoch monotonically advances the partition's ownership epoch.
func (p *Partition) SetOwnershipEpoch(epoch partition.OwnershipEpoch) error {
	if !epoch.Valid() {
		return partition.ErrInvalidOwnershipEpoch
	}
	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	if p.closed {
		return queue.ErrClosed
	}
	if epoch < p.ownershipEpoch {
		return partition.ErrStaleOwnershipEpoch
	}
	if epoch > p.ownershipEpoch {
		p.ownershipEpoch = epoch
		p.epochAtomic.Store(uint64(epoch))
		p.clearAllProvisionalsLocked()
		p.termCounter++
		if p.shardTerm > 0 {
			p.prov.SetShardTerm(p.shardTerm)
		} else {
			p.prov.SetTerm(p.termCounter)
		}
		p.markDirtyCheckpointLocked()
	}
	return nil
}

// SetRole switches the replica between RolePrimary and RoleFollower, clearing
// primary-local volatile provisional reservations and rotating the volatile
// term tag to fence pre-failover provisional ConfirmLease retries.
func (p *Partition) SetRole(role Role) {
	if role != RolePrimary && role != RoleFollower {
		return
	}
	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	prev := Role(p.role.Swap(uint32(role)))
	if prev != role {
		p.clearAllProvisionalsLocked()
		p.inProg.ClearCachedMetaAll()
		p.termCounter++
		if p.shardTerm > 0 {
			p.prov.SetShardTerm(p.shardTerm)
		} else {
			p.prov.SetTerm(p.termCounter)
		}
		if prev == RoleFollower && role == RolePrimary && p.tracker.hasAnyCancels() {
			var toSeed []uint64
			for i := range p.stripes {
				st := &p.stripes[i]
				st.mu.Lock()
				for qid := range st.liveQIDs {
					if _, d, ok := st.store.LookupByID(qid); ok && d.ColdCount() > 0 {
						if ptr, okPtr := st.store.PointerKeyFor(d); okPtr && !queue.IsFinalizePointer(ptr) {
							toSeed = append(toSeed, packQID(i, qid))
						}
					}
				}
				st.mu.Unlock()
			}
			if len(toSeed) > 0 {
				p.tracker.markDirtyColdCancelQIDs(toSeed)
				p.markDirtyCheckpointLocked()
			}
		}
	}
}

// SetShardTerm propagates the authoritative shard/group Raft term into this
// partition's primary-local volatile provisional lease token generator and
// drops any provisional reservations from an earlier term.
func (p *Partition) SetShardTerm(term uint64) {
	if p.closedAtomic.Load() || term == 0 {
		return
	}
	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	if p.shardTerm != term {
		p.shardTerm = term
		p.clearAllProvisionalsLocked()
		p.prov.SetShardTerm(term)
	}
}

func (p *Partition) clearAllProvisionalsLocked() {
	cleared := p.prov.ClearAll()
	for _, pe := range cleared {
		st := &p.stripes[pe.Pointer.StripeIndex()]
		st.mu.Lock()
		if h, d, ok := st.store.LookupByPointer(pe.Pointer); ok && d.ProvisionalCount() > 0 {
			_, _ = st.store.SubProvisional(h, 1)
		}
		st.mu.Unlock()
	}
}

func (p *Partition) AppliedSeq() partition.PartitionSeq {
	p.commitMu.Lock()
	s := p.appliedSeq
	p.commitMu.Unlock()
	return s
}

func (p *Partition) CommittedSeq() partition.PartitionSeq {
	p.commitMu.Lock()
	s := p.committedSeq
	p.commitMu.Unlock()
	return s
}

// AdmissionSeq returns the staged sequence for follower gap checks.
// it includes unapplied records, so it cannot certify a durable cut.
func (p *Partition) AdmissionSeq() partition.PartitionSeq {
	return partition.PartitionSeq(p.admissionSeq.Load())
}

func (p *Partition) setStagedSeqLocked(seq partition.PartitionSeq) {
	p.stagedSeq = seq
	p.admissionSeq.Store(uint64(seq))
}

func (p *Partition) setAppliedSeqLocked(seq partition.PartitionSeq) {
	p.appliedSeq = seq
	p.appliedSeqAtomic.Store(uint64(seq))
}

func (p *Partition) StagedSeq() partition.PartitionSeq {
	p.commitMu.Lock()
	s := p.stagedSeq
	p.commitMu.Unlock()
	return s
}

func (p *Partition) CheckpointSeq() partition.PartitionSeq {
	p.commitMu.Lock()
	s := p.checkpointSeq
	p.commitMu.Unlock()
	return s
}

func (p *Partition) NextQueueID() uint64 {
	p.commitMu.Lock()
	n := p.qidSeq.HighWater()
	p.commitMu.Unlock()
	return n
}

// WALReclaimFloor returns the lowest non-zero WAL sequence (GroupLSN) still
// needed for crash recovery across coldstore and un-checkpointed hot/metadata
// mutations. Returns 0 only when all state is durably persisted.
func (p *Partition) WALReclaimFloor() uint64 {
	p.commitMu.Lock()
	hotFloor := p.minUncheckpointedWALSeq
	p.commitMu.Unlock()

	coldFloor := p.cold.WALReclaimFloor()
	return minNonZero(coldFloor, hotFloor)
}

func minNonZero(a, b uint64) uint64 {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	if a < b {
		return a
	}
	return b
}

func addClampedMS(base, delta int64) int64 {
	if delta > 0 && base > math.MaxInt64-delta {
		return math.MaxInt64
	}
	if delta < 0 && base < math.MinInt64-delta {
		return math.MinInt64
	}
	return base + delta
}

// Stats returns a point-in-time snapshot of Partition counts and watermarks.
func (p *Partition) Stats() Stats {
	p.commitMu.Lock()
	st := Stats{
		AppliedSeq:               p.appliedSeq,
		CommittedSeq:             p.committedSeq,
		StagedSeq:                p.stagedSeq,
		CheckpointSeq:            p.checkpointSeq,
		NextQueueID:              p.qidSeq.HighWater(),
		OwnershipEpoch:           p.ownershipEpoch,
		InProgItems:              int64(p.inProg.Len()),
		ProvisionalItems:         p.prov.Len(),
		FollowerColdPayloadReads: p.followerColdPayloadReads.Load(),
		FollowerExactIndexProbes: p.followerExactIndexProbes.Load(),
		PendingFinalizeCount:     p.runs.PendingFinalizeCount(),
		ColdSegmentMissing:       p.coldSegmentMissing.Load(),
		DigestChecks:             p.digestChecks.Load(),
		DigestMismatches:         p.digestMismatches.Load(),
	}
	p.commitMu.Unlock()

	for i := range p.stripes {
		s := &p.stripes[i]
		s.mu.Lock()
		for qid := range s.liveQIDs {
			if _, d, ok := s.store.LookupByID(qid); ok {
				st.LivePointers++
				st.HotItems += int64(d.HotLen())
				st.ColdItems += int64(d.ColdCount())
			}
		}
		s.mu.Unlock()
	}
	return st
}

// LookupQueueID returns the deterministic durable QueueID for ptr if live.
func (p *Partition) LookupQueueID(ptr queue.PointerKey) (uint64, bool) {
	st := &p.stripes[ptr.StripeIndex()]
	st.mu.Lock()
	_, d, ok := st.store.LookupByPointer(ptr)
	var qid uint64
	if ok {
		qid = d.QueueID()
	}
	st.mu.Unlock()
	return qid, ok
}

func (p *Partition) lookupPointerByPackedQID(packed uint64) (queue.PointerKey, bool) {
	if packed == 0 {
		return queue.PointerKey{}, false
	}
	stripeIdx, qid := unpackQID(packed)
	st := &p.stripes[stripeIdx]
	st.mu.Lock()
	_, d, ok := st.store.LookupByID(qid)
	var ptr queue.PointerKey
	var hasPtr bool
	if ok {
		ptr, hasPtr = st.store.PointerKeyFor(d)
	}
	st.mu.Unlock()
	return ptr, hasPtr
}

func (p *Partition) hasAnyColdStoreData() bool {
	return p.cold != nil && p.cold.HasAnyData()
}

// PointerCounts returns descriptor counts and park status for ptr.
func (p *Partition) PointerCounts(ptr queue.PointerKey) (hotLen, coldCount, inProgCount uint32, provCount uint16, parked bool, ok bool) {
	hotLen, coldCount, inProgCount, provCount, parked, _, ok = p.PointerCountsWithFIFO(ptr)
	return hotLen, coldCount, inProgCount, provCount, parked, ok
}

// PointerCountsWithFIFO returns descriptor counts, park status, and whether ptr
// is currently subject to sequential/FIFO head-of-line serialization.
func (p *Partition) PointerCountsWithFIFO(ptr queue.PointerKey) (hotLen, coldCount, inProgCount uint32, provCount uint16, parked, sequential, ok bool) {
	st := &p.stripes[ptr.StripeIndex()]
	st.mu.Lock()
	_, d, found := st.store.LookupByPointer(ptr)
	if found {
		hotLen = d.HotLen()
		coldCount = d.ColdCount()
		inProgCount = d.InProgCount()
		provCount = d.ProvisionalCount()
		parked = d.HasFlag(desc.FlagParked)
		sequential = d.HasFlag(desc.FlagSequential) || p.tracker.isFIFOAt(ptr, msToSec(p.lastAppliedNowMSAtomic.Load()))
	}
	st.mu.Unlock()
	return hotLen, coldCount, inProgCount, provCount, parked, sequential, found
}

// GetInProg returns a copy of the logical InProgEntry for itemKey, if leased.
func (p *Partition) GetInProg(itemKey queue.ItemKey) (InProgEntry, bool) {
	return p.inProg.Get(itemKey)
}

func (p *Partition) IsScopePaused(level uint8, scopeID [16]byte) bool {
	return p.tracker.isScopePaused(level, scopeID)
}

func (p *Partition) ResolvePriority(ptr queue.PointerKey) uint16 {
	return p.tracker.resolvePriority(ptr)
}

func (p *Partition) ResolveScopePriority(level uint8, scope queue.ScopePath) uint16 {
	return p.tracker.resolveScopePriority(level, scope)
}

func (p *Partition) ResolveExplicitPriority(ptr queue.PointerKey) (uint16, bool) {
	return p.tracker.resolveExplicitPriority(ptr)
}

func (p *Partition) ResolveExplicitScopePriority(level uint8, scope queue.ScopePath) (uint16, bool) {
	return p.tracker.resolveExplicitScopePriority(level, scope)
}

// Instrumented choke points enforcing zero follower cold reads and zero
// follower exact-index probes.

func (p *Partition) resolveExactItem(ctx context.Context, queueID uint64, itemKey queue.ItemKey, enqueueSeq uint64) (coldlog.PayloadRef, bool, error) {
	if p.Role() == RoleFollower {
		p.followerExactIndexProbes.Add(1)
		assertInvariant(false, "follower performed ResolveExactItem exact-index probe")
	}
	return p.cold.ResolveExactItem(ctx, queueID, itemKey, enqueueSeq)
}

func (p *Partition) lookupColdByItemKey(ctx context.Context, queueID uint64, itemKey queue.ItemKey) (coldstore.ColdItem, bool, error) {
	if p.Role() == RoleFollower {
		p.followerExactIndexProbes.Add(1)
		assertInvariant(false, "follower performed LookupByItemKey exact-index probe")
	}
	return p.cold.LookupByItemKey(ctx, queueID, itemKey)
}

func (p *Partition) lookupColdExactByItemKey(ctx context.Context, itemKey queue.ItemKey) (coldstore.ColdItem, bool, error) {
	if p.Role() == RoleFollower {
		p.followerExactIndexProbes.Add(1)
		assertInvariant(false, "follower performed LookupExactByItemKey exact-index probe")
	}
	return p.cold.LookupExactByItemKey(ctx, itemKey)
}

// checkHotDuplicateAcrossPartition checks whether itemKey currently exists in
// the hot tier of ANY pointer in this partition (closing A5 cross-pointer hot
// duplicates in O(1) via itemPtrHint + direct stripe lookup). Never holds two
// stripe locks simultaneously.
func (p *Partition) checkHotDuplicateAcrossPartition(reqPtr queue.PointerKey, itemKey queue.ItemKey) (dup bool, existingGID [16]byte) {
	reqStripeIdx := int(reqPtr.StripeIndex())
	var hintStripeIdx = -1
	var hintQID uint64
	if packed, ok := p.itemPtrHint.Get(itemKey); ok {
		hintStripeIdx, hintQID = unpackQID(packed)
	}
	if hintStripeIdx >= 0 && hintStripeIdx != reqStripeIdx {
		hst := &p.stripes[hintStripeIdx]
		hst.mu.Lock()
		if h, _, ok := hst.store.LookupByID(hintQID); ok {
			if hi, exists, _ := hst.store.GetByID(h, itemKey); exists {
				hst.mu.Unlock()
				return true, hi.GroupID
			}
		}
		hst.mu.Unlock()
	}
	st := &p.stripes[reqStripeIdx]
	st.mu.Lock()
	if h, _, exists := st.store.LookupByPointer(reqPtr); exists {
		if hi, found, _ := st.store.GetByID(h, itemKey); found {
			st.mu.Unlock()
			return true, hi.GroupID
		}
	}
	if hintStripeIdx == reqStripeIdx {
		if h, _, ok := st.store.LookupByID(hintQID); ok {
			if hi, exists, _ := st.store.GetByID(h, itemKey); exists {
				st.mu.Unlock()
				return true, hi.GroupID
			}
		}
	}
	st.mu.Unlock()
	return false, [16]byte{}
}

func isTransientSegmentNotFound(err error) bool {
	return err != nil && errors.Is(err, coldlog.ErrSegmentNotFound) && !errors.Is(err, coldlog.ErrColdHalted)
}

// prevOrderCursor returns the immediate predecessor of (atMS, key) in the
// ascending (AtMS, ItemKey) scheduling order, so ScanDueOrderAfterInto with
// the returned cursor begins strictly at (atMS, key). When (atMS, key) is the
// global minimum (math.MinInt64, zeroKey), hasCursor is false so the scan
// starts from the head.
func prevOrderCursor(atMS int64, key queue.ItemKey) (int64, queue.ItemKey, bool) {
	for i := len(key) - 1; i >= 0; i-- {
		if key[i] > 0 {
			key[i]--
			for j := i + 1; j < len(key); j++ {
				key[j] = 0xff
			}
			return atMS, key, true
		}
	}
	if atMS > math.MinInt64 {
		return atMS - 1, queue.ItemKey{
			0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
			0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		}, true
	}
	return 0, queue.ItemKey{}, false
}

// missingColdRow is the index row of one recorded payload ref.
type missingColdRow struct {
	queueID    uint64
	itemKey    queue.ItemKey
	enqueueSeq uint64
}

// recordMissingColdRefs records the due jobs of one pointer whose payload is
// gone from this replica.  it records a job only when a second scan, started
// after the segment was gone, returns the same place.  relocation moves the
// index row before it removes the segment, so the second scan of a moved job
// returns the new place.  scanLimit is the row limit of the failed claim, so
// the scan reaches the job that failed.  the result is false when the records
// are full and a new scan by the claim would fail again.
func (p *Partition) recordMissingColdRefs(
	ctx context.Context,
	ptr queue.PointerKey,
	qid uint64,
	cutoffMS int64,
	afterAtMS int64,
	afterItemKey queue.ItemKey,
	hasCursor bool,
	scanLimit int,
) (bool, error) {
	known := int(p.missingColdRefCount.Load())
	if known >= maxMissingColdRefs {
		return false, nil
	}
	limit := max(scanLimit, known) + missingColdScanRows
	// a claim does not read canceled or leased jobs.  GC can delete the segment
	// of a canceled job, so a record of it would only use up space.
	scan := func() ([]coldstore.ColdItem, error) {
		items, err := p.cold.ScanDueOrderAfterInto(ctx, qid, afterAtMS, afterItemKey, hasCursor, cutoffMS, limit, nil)
		if err != nil {
			return nil, err
		}
		items, _ = p.tracker.filterColdCandidatesMeta(ptr, items, items[:0])
		items, _ = p.dropMissingColdRefs(items)
		return slices.DeleteFunc(items, func(ci coldstore.ColdItem) bool {
			return p.inProg.Contains(ci.ItemKey) || p.prov.IsReserved(ci.ItemKey)
		}), nil
	}
	items, err := scan()
	if err != nil {
		return false, err
	}
	refs := make([]coldlog.PayloadRef, len(items))
	for i := range items {
		refs[i] = items[i].Ref
	}
	gone := make(map[coldlog.PayloadRef]struct{})
	for _, ref := range p.cold.MissingRefs(refs) {
		gone[ref] = struct{}{}
	}
	if len(gone) == 0 {
		return true, nil
	}
	if items, err = scan(); err != nil {
		return false, err
	}
	full := false
	p.missingColdMu.Lock()
	if p.missingColdRefs == nil {
		p.missingColdRefs = make(map[coldlog.PayloadRef]missingColdRow)
	}
	before := len(p.missingColdRefs)
	for i := range items {
		ci := &items[i]
		if _, ok := gone[ci.Ref]; !ok {
			continue
		}
		if len(p.missingColdRefs) >= maxMissingColdRefs {
			full = true
			break
		}
		p.missingColdRefs[ci.Ref] = missingColdRow{
			queueID:    ci.QueueID,
			itemKey:    ci.ItemKey,
			enqueueSeq: ci.EnqueueSeq,
		}
	}
	added := len(p.missingColdRefs) - before
	p.missingColdRefCount.Store(int64(len(p.missingColdRefs)))
	p.missingColdMu.Unlock()
	if added == 0 {
		// the jobs moved or a concurrent claim recorded them, unless it is full.
		return !full, nil
	}
	log := p.cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	log.Error("queue/engine: claims skip jobs whose payload is gone from this replica",
		"partition_id", p.partID,
		"pointer", ptr.PointerHash(),
		"jobs", added,
	)
	return true, nil
}

// dropMissingColdRefs removes the candidates whose payload is recorded as
// missing.  it filters items in place and reports whether it removed a job that
// is not leased.  it looks for each recorded payload again, because an install
// can add the segment back and the job must then be delivered.
func (p *Partition) dropMissingColdRefs(items []coldstore.ColdItem) ([]coldstore.ColdItem, bool) {
	if p.missingColdRefCount.Load() == 0 {
		return items, false
	}
	var recorded []coldlog.PayloadRef
	p.missingColdMu.RLock()
	for i := range items {
		if _, ok := p.missingColdRefs[items[i].Ref]; ok {
			recorded = append(recorded, items[i].Ref)
		}
	}
	p.missingColdMu.RUnlock()
	if len(recorded) == 0 {
		return items, false
	}
	missing := make(map[coldlog.PayloadRef]struct{}, len(recorded))
	for _, ref := range p.cold.MissingRefs(recorded) {
		missing[ref] = struct{}{}
	}
	if len(missing) < len(recorded) {
		p.forgetMissingColdRefs(slices.DeleteFunc(recorded, func(ref coldlog.PayloadRef) bool {
			_, ok := missing[ref]
			return ok
		}))
	}
	skipped := false
	kept := items[:0]
	for _, ci := range items {
		if _, ok := missing[ci.Ref]; ok {
			skipped = skipped || !p.inProg.Contains(ci.ItemKey)
			continue
		}
		kept = append(kept, ci)
	}
	return kept, skipped
}

func (p *Partition) forgetMissingColdRefs(refs []coldlog.PayloadRef) {
	p.missingColdMu.Lock()
	for _, ref := range refs {
		delete(p.missingColdRefs, ref)
	}
	p.missingColdRefCount.Store(int64(len(p.missingColdRefs)))
	p.missingColdMu.Unlock()
}

// forgetRemovedMissingColdRefs drops the records whose index row was deleted or
// names another place.  without it the records of canceled, acked and requeued
// jobs fill the map, and no new missing job can be recorded.  a record stays
// when its row cannot be read, because the checkpoint must not fail for it.
func (p *Partition) forgetRemovedMissingColdRefs(ctx context.Context) {
	if p.missingColdRefCount.Load() == 0 {
		return
	}
	p.missingColdMu.RLock()
	rows := maps.Clone(p.missingColdRefs)
	p.missingColdMu.RUnlock()
	var removed []coldlog.PayloadRef
	for ref, row := range rows {
		cur, ok, err := p.cold.ResolveExactItem(ctx, row.queueID, row.itemKey, row.enqueueSeq)
		if err == nil && (!ok || cur != ref) {
			removed = append(removed, ref)
		}
	}
	p.forgetMissingColdRefs(removed)
}

func (p *Partition) readColdPayloadBatch(ctx context.Context, tenantID uint64, refs []coldlog.PayloadRef) (*coldstore.PayloadBatchLease, error) {
	if p.Role() == RoleFollower {
		p.followerColdPayloadReads.Add(1)
		assertInvariant(false, "follower performed cold ReadPayloadBatch read")
	}
	return p.cold.ReadPayloadBatch(ctx, tenantID, refs)
}

// ReadLeasedPayload returns the payload bytes of an actively leased item on
// the Primary. For cold items (including after failover promotion), this lazily
// resolves the replica-local PayloadRef via coldstore.ResolveExactItem and
// reads via coldstore.ReadPayloadBatch without allocating hot Arena bytes.
func (p *Partition) ReadLeasedPayload(ctx context.Context, itemKey queue.ItemKey) ([]byte, error) {
	if p.closedAtomic.Load() {
		return nil, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return nil, ErrNotPrimary
	}
	entry, ok := p.inProg.Get(itemKey)
	if !ok {
		return nil, queue.ErrNotFound
	}
	body, err := p.readEntryBodyPrimary(ctx, entry)
	if err != nil {
		return nil, err
	}
	return body.Payload, nil
}

// GetItemPayload reads a queued or leased item's payload on the Primary without
// mutating queue state and without allocating hot Arena bytes for cold items.
func (p *Partition) GetItemPayload(ctx context.Context, ptr queue.PointerKey, itemKey queue.ItemKey) ([]byte, bool, error) {
	if p.closedAtomic.Load() {
		return nil, false, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return nil, false, ErrNotPrimary
	}
	if entry, ok := p.inProg.Get(itemKey); ok {
		body, err := p.readEntryBodyPrimary(ctx, entry)
		if err != nil {
			return nil, false, err
		}
		return body.Payload, true, nil
	}

	st := &p.stripes[ptr.StripeIndex()]
	st.mu.Lock()
	h, d, found := st.store.LookupByPointer(ptr)
	if !found {
		st.mu.Unlock()
		return nil, false, nil
	}
	qid := d.QueueID()
	coldCount := d.ColdCount()
	hotItem, inHot, _ := st.store.GetByID(h, itemKey)
	st.mu.Unlock()

	if inHot {
		raw, ok := p.arena.BytesCopy(ArenaHandle(hotItem.PayloadRef))
		if !ok {
			return nil, false, queue.ErrNotFound
		}
		body, err := decodeItemBody(raw)
		if err != nil {
			return nil, false, err
		}
		return body.Payload, true, nil
	}

	if coldCount == 0 {
		return nil, false, nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		ci, ok, err := p.lookupColdByItemKey(ctx, qid, itemKey)
		if err != nil || !ok {
			return nil, false, err
		}
		if !queue.IsFinalizePointer(ptr) && p.tracker.isItemCanceledAt(ci.ItemKey, ci.EnqueueSeq) {
			return nil, false, nil
		}
		body, err := func() (itemBody, error) {
			lease, rerr := p.readColdPayloadBatch(ctx, tenantIDFromL1(ptr.Scope.L1), []coldlog.PayloadRef{ci.Ref})
			if rerr != nil {
				return itemBody{}, rerr
			}
			defer lease.Release()
			return decodeItemBody(lease.Payload(0))
		}()
		if err != nil {
			if isTransientSegmentNotFound(err) {
				if attempt == 0 {
					continue
				}
				p.coldSegmentMissing.Add(1)
				return nil, false, fmt.Errorf("%w: %w", ErrColdSegmentMissing, err)
			}
			return nil, false, err
		}
		if !isFinalizeItem(body.Flags, ptr, body.GroupID, ci.ItemKey) &&
			p.tracker.isCanceled(ci.ItemKey, body.GroupID, ptr.Scope.L4, ci.EnqueueSeq) {
			return nil, false, nil
		}
		return body.Payload, true, nil
	}
	return nil, false, nil
}

func tenantIDFromL1(l1 [16]byte) uint64 {
	return binary.BigEndian.Uint64(l1[0:8])
}

func (p *Partition) readEntryBodyPrimary(ctx context.Context, entry InProgEntry) (itemBody, error) {
	return p.readEntryBody(ctx, entry, false)
}

func (p *Partition) readEntryBody(ctx context.Context, entry InProgEntry, allowFollowerProbe bool) (itemBody, error) {
	overlayMeta := func(body itemBody) itemBody {
		body.Attempt = entry.Attempt
		body.Flags = entry.Flags
		body.ScavengeCount = entry.ScavengeCount
		body.ProvisionalExpiries = entry.ProvisionalExpiries
		return body
	}
	if !entry.IsCold && entry.HotHandle != 0 {
		raw, ok := p.arena.BytesCopy(entry.HotHandle)
		if !ok {
			return itemBody{}, queue.ErrNotFound
		}
		body, err := decodeItemBody(raw)
		if err != nil {
			return itemBody{}, err
		}
		return overlayMeta(body), nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		var (
			ref coldlog.PayloadRef
			ok  bool
			err error
		)
		if allowFollowerProbe {
			ref, ok, err = p.cold.ResolveExactItem(ctx, entry.QueueID, entry.ItemKey, entry.EnqueueSeq)
		} else {
			ref, ok, err = p.resolveExactItem(ctx, entry.QueueID, entry.ItemKey, entry.EnqueueSeq)
		}
		if err != nil {
			return itemBody{}, err
		}
		if !ok {
			return itemBody{}, queue.ErrNotFound
		}
		body, err := func() (itemBody, error) {
			var (
				lease *coldstore.PayloadBatchLease
				rerr  error
			)
			if allowFollowerProbe {
				lease, rerr = p.cold.ReadPayloadBatch(ctx, tenantIDFromL1(entry.Pointer.Scope.L1), []coldlog.PayloadRef{ref})
			} else {
				lease, rerr = p.readColdPayloadBatch(ctx, tenantIDFromL1(entry.Pointer.Scope.L1), []coldlog.PayloadRef{ref})
			}
			if rerr != nil {
				return itemBody{}, rerr
			}
			defer lease.Release()
			return decodeItemBody(lease.Payload(0))
		}()
		if err != nil {
			if isTransientSegmentNotFound(err) {
				if attempt == 0 {
					continue
				}
				p.coldSegmentMissing.Add(1)
				return itemBody{}, fmt.Errorf("%w: %w", ErrColdSegmentMissing, err)
			}
			return itemBody{}, err
		}
		return overlayMeta(body), nil
	}
	return itemBody{}, queue.ErrNotFound
}

// Primary mutation commands.

func validateEnqueueReq(req *queue.EnqueueReq) (queue.ItemKey, error) {
	if len(req.ItemID) == 0 || len(req.ItemID) > queue.MaxItemIDBytes {
		return queue.ItemKey{}, queue.ErrInvalidArg
	}
	if queue.IsFinalizeItemID(req.ItemID) {
		return queue.ItemKey{}, queue.ErrInvalidArg
	}
	if queue.IsFinalizePointer(req.Pointer) {
		return queue.ItemKey{}, queue.ErrInvalidArg
	}
	if len(req.ConstraintKeys) > queue.MaxConstraintKeysBytes {
		return queue.ItemKey{}, queue.ErrInvalidArg
	}
	if len(req.Payload) > queue.MaxItemPayloadBytes {
		return queue.ItemKey{}, queue.ErrInvalidArg
	}
	if req.HasSingletonKey || req.FinalizeOnEmpty || (req.Flags&queue.ItemFlagFinalizeOnEmpty != 0) {
		if req.GroupID == ([16]byte{}) {
			return queue.ItemKey{}, queue.ErrInvalidArg
		}
	}
	if req.PriorityHint > 0 {
		lvl := req.PriorityScopeLevel
		if lvl == 0 {
			lvl = queue.ScopeLevelL4
		}
		if lvl != queue.ScopeLevelL4 && lvl != queue.ScopeLevelPointer {
			return queue.ItemKey{}, queue.ErrInvalidArg
		}
	}
	return queue.HashItemID(req.ItemID), nil
}

func makeEnqueueWALOp(req queue.EnqueueReq, itemKey queue.ItemKey, nowMS int64) WALOp {
	flags := req.Flags &^ queue.ItemFlagFinalize
	if req.FinalizeOnEmpty {
		flags |= queue.ItemFlagFinalizeOnEmpty
	}
	return WALOp{
		Kind:               OpEnqueue,
		NowMS:              nowMS,
		Pointer:            req.Pointer,
		ItemID:             slices.Clone(req.ItemID),
		ItemKey:            itemKey,
		GroupID:            req.GroupID,
		AtMS:               req.AtMS,
		Flags:              flags,
		Attempt:            req.Attempt,
		PointerFlags:       req.PointerFlags,
		Sequential:         req.Sequential || (req.PointerFlags&queue.PointerFlagSequential != 0),
		ConstraintKeys:     slices.Clone(req.ConstraintKeys),
		Payload:            slices.Clone(req.Payload),
		SingletonKeyHash:   req.SingletonKeyHash,
		HasSingletonKey:    req.HasSingletonKey,
		TrackSingleton:     req.TrackSingleton,
		FinalizeOnEmpty:    req.FinalizeOnEmpty || (flags&queue.ItemFlagFinalizeOnEmpty != 0),
		PriorityHint:       req.PriorityHint,
		PriorityVersion:    req.PriorityVersion,
		PriorityScopeLevel: req.PriorityScopeLevel,
	}
}

func (p *Partition) observeEnqueueTelemetry(nowMS int64, req queue.EnqueueReq) {
	rawKeyHash := observabilityKeyHash(req)
	var depth int64
	st := &p.stripes[req.Pointer.StripeIndex()]
	st.mu.Lock()
	if h, d, found := st.store.LookupByPointer(req.Pointer); found {
		observePointerSketchLocked(st, h, rawKeyHash, req.KeySample)
		depth = int64(d.HotLen()) + int64(d.ColdCount())
	}
	st.mu.Unlock()
	p.telemetry.recordEnqueue(nowMS, req.Pointer, rawKeyHash, req.KeySample, depth)
}

// ClampedNowMS returns the current wall-clock timestamp in milliseconds,
// clamped monotonically to at least the highest applied WAL NowMS.
// This prevents lease expiry regressions and premature scavenging after
// failover onto a replica whose local wall clock lags the previous primary.
func (p *Partition) ClampedNowMS() int64 {
	now := p.clock.NowMS()
	if floor := p.lastAppliedNowMSAtomic.Load(); floor > now {
		return floor
	}
	return now
}

// Enqueue appends one item onto req.Pointer.
func (p *Partition) Enqueue(ctx context.Context, req queue.EnqueueReq) (EnqueueResp, error) {
	if p.closedAtomic.Load() {
		return EnqueueResp{}, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return EnqueueResp{}, ErrNotPrimary
	}
	itemKey, err := validateEnqueueReq(&req)
	if err != nil {
		return EnqueueResp{}, err
	}

	nowMS := p.ClampedNowMS()
	op := makeEnqueueWALOp(req, itemKey, nowMS)
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return EnqueueResp{}, err
	}
	if out.err != nil {
		if len(out.enqueueResps) > 0 {
			return out.enqueueResps[0], out.err
		}
		return EnqueueResp{ItemKey: itemKey}, out.err
	}
	p.observeEnqueueTelemetry(nowMS, req)
	if len(out.enqueueResps) == 0 {
		return EnqueueResp{Seq: out.firstSeq, ItemKey: itemKey}, nil
	}
	return out.enqueueResps[0], nil
}

// EnqueueBatch appends multiple items atomically in one OpEnqueueBatch op.
func (p *Partition) EnqueueBatch(ctx context.Context, reqs []queue.EnqueueReq) ([]EnqueueResp, error) {
	if p.closedAtomic.Load() {
		return nil, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return nil, ErrNotPrimary
	}
	if len(reqs) == 0 {
		return nil, nil
	}
	nowMS := p.ClampedNowMS()
	children := make([]WALOp, len(reqs))
	seen := make(map[queue.ItemKey]struct{}, len(reqs))
	for i, req := range reqs {
		itemKey, err := validateEnqueueReq(&req)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[itemKey]; dup {
			return nil, queue.ErrDuplicateItem
		}
		seen[itemKey] = struct{}{}
		children[i] = makeEnqueueWALOp(req, itemKey, nowMS)
	}
	op := WALOp{
		Kind:  OpEnqueueBatch,
		NowMS: nowMS,
		Items: children,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return nil, err
	}
	if out.err != nil {
		return out.enqueueResps, out.err
	}
	for _, req := range reqs {
		p.observeEnqueueTelemetry(nowMS, req)
	}
	return out.enqueueResps, nil
}

// checkColdDuplicateCommitLocked checks coldstore partition-wide (A5) for an
// existing live copy of itemKey across ANY pointer in this partition. During
// WAL apply (replayEnqSeq > 0) and on RoleFollower, it performs zero coldstore
// exact-index probes and zero coldlog payload reads (Primary prevalidates cold
// duplicates before WAL append).
func (p *Partition) checkColdDuplicateCommitLocked(
	ctx context.Context,
	ptr queue.PointerKey,
	itemKey queue.ItemKey,
	opGroupID [16]byte,
	replayEnqSeq uint64,
) (dup bool, existingGID [16]byte, err error) {
	if replayEnqSeq > 0 {
		// WAL apply executes identically on Primary and Follower with zero
		// coldstore exact-index probes and zero coldlog payload reads; Primary
		// prevalidates cold duplicates before WAL append (replayEnqSeq == 0).
		return false, [16]byte{}, nil
	}

	if p.Role() == RoleFollower {
		return false, [16]byte{}, nil
	}

	if p.cold == nil || !p.cold.HasItemAny(itemKey) {
		return false, [16]byte{}, nil
	}

	ci, found, err := p.lookupColdExactByItemKey(ctx, itemKey)
	if err != nil || !found {
		return false, [16]byte{}, err
	}
	ownerPtr, hasOwner := p.lookupPointerByPackedQID(ci.QueueID)
	if !hasOwner {
		return false, [16]byte{}, nil
	}
	isFin := isFinalizeItem(ci.Flags, ownerPtr, ci.GroupID, ci.ItemKey)
	if !isFin && (p.tracker.isCanceled(ci.ItemKey, ci.GroupID, ownerPtr.Scope.L4, ci.EnqueueSeq) ||
		p.tracker.isPointerCanceledAt(ownerPtr, ci.EnqueueSeq)) {
		return false, [16]byte{}, nil
	}
	// B5: Track missing coldlog segment telemetry without performing any
	// payload read (exact 16B GroupID is stored directly in 0x7B value).
	if ci.Ref.SegmentID != 0 && len(p.cold.MissingRefs([]coldlog.PayloadRef{ci.Ref})) > 0 {
		p.coldSegmentMissing.Add(1)
	}
	return true, ci.GroupID, nil
}

// only cold index fields go into this pool.  keeping decoded payloads
// here would retain queue data after the lease ends.
var coldScanPool = sync.Pool{New: func() any { return new([]coldstore.ColdItem) }}

type dueCandidate struct {
	atMS                int64
	itemKey             queue.ItemKey
	enqueueSeq          uint64
	isCold              bool
	bodyDecoded         bool
	hotEvicted          bool
	hotItem             desc.HotItem
	coldItem            coldstore.ColdItem
	body                itemBody
	scavengeCount       uint32
	provisionalExpiries uint32
	encodedLen          uint32
}

func compareDueCandidate(a, b dueCandidate) int {
	if a.atMS < b.atMS {
		return -1
	}
	if a.atMS > b.atMS {
		return 1
	}
	if c := bytes.Compare(a.itemKey[:], b.itemKey[:]); c != 0 {
		return c
	}
	return cmp.Compare(a.enqueueSeq, b.enqueueSeq)
}

// ClaimBatch leases up to req.MaxItems due items from req.Pointer in exact
// ascending (AtMS, ItemKey) order across both hot and cold tiers.
// Cold items are read exclusively via coldstore.ReadPayloadBatch (zero hot
// Arena bytes allocated).
func (p *Partition) ClaimBatch(ctx context.Context, req ClaimBatchReq) (ClaimBatchResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	readGen := p.prov.readGen.Load()
	if p.closedAtomic.Load() {
		return ClaimBatchResp{}, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ClaimBatchResp{}, ErrNotPrimary
	}
	if req.MaxItems <= 0 {
		return ClaimBatchResp{}, nil
	}
	if len(req.ClientID) > queue.MaxClientIDBytes {
		return ClaimBatchResp{}, queue.ErrInvalidArg
	}

	nowMS := p.ClampedNowMS()
	cutoffMS := nowMS
	if req.LookaheadMS > 0 {
		cutoffMS = addClampedMS(nowMS, req.LookaheadMS)
	}

	ttlMS := req.LeaseTTLMS
	if ttlMS <= 0 {
		if req.Provisional {
			ttlMS = p.cfg.DefaultProvisionalTTLMS
		} else {
			ttlMS = p.cfg.DefaultLeaseTTLMS
		}
	}
	expiresAtMS := addClampedMS(nowMS, ttlMS)

	// Step 1: Snapshot pointer metadata & due hot candidates under QueueStripe.
	// Expired FlagParked is cleared deterministically via WAL apply rather than
	// mutated locally on Primary alone.
	st := &p.stripes[req.Pointer.StripeIndex()]
	st.mu.Lock()
	if p.tracker.isPointerPaused(req.Pointer) {
		seq := p.nextReadyEventSeq()
		st.mu.Unlock()
		return ClaimBatchResp{ReadinessSeq: seq}, nil
	}
	h, d, found := st.store.LookupByPointer(req.Pointer)
	if !found {
		seq := p.nextReadyEventSeq()
		st.mu.Unlock()
		return ClaimBatchResp{ReadinessSeq: seq}, nil
	}
	if d.HasFlag(desc.FlagParked) {
		ps, hasPark := st.store.GetParkSide(h)
		assertInvariant(hasPark, "parked descriptor missing ParkSide in ClaimBatch")
		if !hasPark || nowMS < ps.WakeAtMS {
			seq := p.nextReadyEventSeq()
			st.mu.Unlock()
			return ClaimBatchResp{Parked: true, WakeAtMS: ps.WakeAtMS, ReadinessSeq: seq}, nil
		}
	}
	seqMode := req.Sequential || d.HasFlag(desc.FlagSequential) || p.tracker.isFIFOAt(req.Pointer, msToSec(p.lastAppliedNowMSAtomic.Load()))
	if seqMode && (d.InProgCount() > 0 || d.ProvisionalCount() > 0) {
		if d.InProgCount() == 0 && d.ProvisionalCount() > 0 {
			minAt := p.pointerMinAtLocked(st, h, d)
			untilMS := p.prov.MaxExpiryForPointer(req.Pointer)
			seq := p.nextReadyEventSeq()
			st.mu.Unlock()
			return ClaimBatchResp{
				AwaitingConfirm:         true,
				NextAtMS:                minAt,
				ProvisionalLeaseUntilMS: untilMS,
				ReadinessSeq:            seq,
			}, nil
		}
		seq := p.nextReadyEventSeq()
		st.mu.Unlock()
		return ClaimBatchResp{ReadinessSeq: seq}, nil
	}

	maxItems := req.MaxItems
	if seqMode && maxItems > 1 {
		maxItems = 1
	}

	qid := d.QueueID()
	coldCount := d.ColdCount()
	hotLen := d.HotLen()
	var hotItems []desc.HotItem
	if hotLen > 0 {
		hotItems, _ = st.store.PeekDueBatch(h, maxItems+32, cutoffMS, func(k queue.ItemKey) bool {
			return p.prov.IsReserved(k) || p.inProg.Contains(k)
		}, nil)
	}
	st.mu.Unlock()

	// Step 2: Merge hot + cold metadata in ascending (AtMS, ItemKey) order and
	// fetch cold payloads in small batches so unneeded cold payloads are never
	// read and expanding cold scans memoize already-decoded prefixes instead of
	// re-reading canceled items from disk.
	var hotCandidates []dueCandidate
	var hotKeys map[queue.ItemKey]struct{}
	if len(hotItems) > 0 {
		hotCandidates = make([]dueCandidate, 0, len(hotItems))
		hotKeys = make(map[queue.ItemKey]struct{}, len(hotItems))
		for _, hi := range hotItems {
			if p.inProg.Contains(hi.ItemKey) || p.prov.IsReserved(hi.ItemKey) {
				continue
			}
			if !isFinalizeHotItem(req.Pointer, hi) &&
				(p.tracker.isCanceled(hi.ItemKey, hi.GroupID, req.Pointer.Scope.L4, hi.EnqueueSeq) ||
					p.tracker.isPointerCanceledAt(req.Pointer, hi.EnqueueSeq)) {
				continue
			}
			hotKeys[hi.ItemKey] = struct{}{}
			hotCandidates = append(hotCandidates, dueCandidate{
				atMS:                hi.AtMS,
				itemKey:             hi.ItemKey,
				enqueueSeq:          hi.EnqueueSeq,
				isCold:              false,
				hotItem:             hi,
				scavengeCount:       uint32(hi.ScavengeCount),
				provisionalExpiries: uint32(hi.ProvisionalExpiries),
			})
		}
	}

	var live []dueCandidate
	inProgPtr := p.inProg.CountByPointer(req.Pointer)
	provPtr := p.prov.CountByPointer(req.Pointer)
	parallelCold := coldCount > 0 && !seqMode && hotLen == 0
	var scanBuf *[]coldstore.ColdItem
	if coldCount > 0 {
		scanBuf = coldScanPool.Get().(*[]coldstore.ColdItem)
		defer func() {
			if cap(*scanBuf) <= 512 {
				coldScanPool.Put(scanBuf)
			}
		}()
	}
	var reading []coldstore.ColdItem
	var readBusy bool
	if parallelCold {
		provPtr += p.prov.readingCount(qid)
		defer func() { p.prov.releaseColdReads(qid, readGen, reading) }()
	}
	slack := 2
	if p.tracker.hasAnyCancels() {
		slack = 32
	} else if inProgPtr > 0 || provPtr > 0 {
		slack = 16
	}
	scanLimit := maxItems + len(hotKeys) + inProgPtr + provPtr + slack
	if scanLimit > maxColdScanChunk {
		scanLimit = maxColdScanChunk
	}

	var (
		filteredCold       []coldstore.ColdItem
		chunkCands         []dueCandidate
		coldLive           []dueCandidate
		coldLiveKeys       map[queue.ItemKey]struct{}
		inProgKeys         map[queue.ItemKey]struct{}
		provKeys           map[queue.ItemKey]struct{}
		hotRawBuf          []byte
		segNotFoundRetries int
		missingPasses      int
		skippedMissing     bool
		coldMutGen         = st.coldMutateGen.Load()
		coldRewriteGen     = st.coldRewriteGen.Load()
		coldCursorAtMS     int64
		coldCursorItemKey  queue.ItemKey
		hasColdCursor      bool
		chunkLimit         = scanLimit
		parallelActive     = parallelCold
	)

	// decodeHotAt lazily decodes hotCandidates[idx] from p.arena at most once
	// across multi-chunk cold cursor iterations.
	decodeHotAt := func(idx int) (bool, error) {
		c := &hotCandidates[idx]
		if c.hotEvicted {
			return false, nil
		}
		if c.bodyDecoded {
			return true, nil
		}
		var ok bool
		hotRawBuf, ok = p.arena.ReadInto(ArenaHandle(c.hotItem.PayloadRef), hotRawBuf[:0])
		if !ok {
			c.hotEvicted = true
			return false, nil
		}
		body, derr := decodeItemBody(hotRawBuf)
		if derr != nil {
			return false, derr
		}
		c.body = body
		c.encodedLen = uint32(len(hotRawBuf))
		if body.ScavengeCount > c.scavengeCount {
			c.scavengeCount = body.ScavengeCount
		}
		if body.ProvisionalExpiries > c.provisionalExpiries {
			c.provisionalExpiries = body.ProvisionalExpiries
		}
		c.bodyDecoded = true
		return true, nil
	}

	// mergeLive merges already-sorted hotCandidates and decoded coldLive into
	// live (up to maxItems and req.MaxBytes), returning whether the byte budget
	// filled before reaching maxItems.
	mergeLive := func() (bool, error) {
		live = slices.Grow(live[:0], min(maxItems, len(hotCandidates)+len(coldLive)))
		var liveBytes int64
		byteBudgetFull := false
		var liveKeys map[queue.ItemKey]struct{}
		if maxItems > 1 && !parallelActive {
			liveKeys = make(map[queue.ItemKey]struct{}, min(maxItems, len(hotCandidates)+len(coldLive)))
		}
		hi, ci := 0, 0
		for len(live) < maxItems && (hi < len(hotCandidates) || ci < len(coldLive)) {
			pickHot := false
			if hi < len(hotCandidates) && ci < len(coldLive) {
				pickHot = compareDueCandidate(hotCandidates[hi], coldLive[ci]) <= 0
			} else if hi < len(hotCandidates) {
				pickHot = true
			}
			var cand dueCandidate
			if pickHot {
				ok, err := decodeHotAt(hi)
				if err != nil {
					return false, err
				}
				cand = hotCandidates[hi]
				hi++
				if !ok {
					continue
				}
			} else {
				cand = coldLive[ci]
				ci++
			}
			if liveKeys != nil {
				if _, dup := liveKeys[cand.itemKey]; dup {
					continue
				}
			}
			itemBytes := req.ItemOverheadBytes + cand.body.dataLen()
			if req.MaxBytes > 0 && len(live) > 0 && liveBytes+itemBytes > req.MaxBytes {
				byteBudgetFull = true
				break
			}
			if liveKeys != nil {
				liveKeys[cand.itemKey] = struct{}{}
			}
			live = append(live, cand)
			liveBytes += itemBytes
		}
		return byteBudgetFull, nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return ClaimBatchResp{}, err
		}
		if coldCount == 0 {
			if _, err := mergeLive(); err != nil {
				return ClaimBatchResp{}, err
			}
			break
		}

		rewriteGen := st.coldRewriteGen.Load()
		mutGen := st.coldMutateGen.Load()
		if !hasColdCursor && len(coldLive) == 0 && len(reading) == 0 && !readBusy && !skippedMissing {
			// Before scanning the first chunk, refresh both generation
			// snapshots so unrelated mutations prior to ScanDueOrderAfterInto
			// do not trigger unnecessary per-item verification later.
			coldRewriteGen = rewriteGen
			coldMutGen = mutGen
		} else if rewriteGen != coldRewriteGen || (skippedMissing && mutGen != coldMutGen) {
			// A concurrent cold rewrite/spill/restore may have inserted or
			// moved a row ahead of our cursor (or a skipped missing-segment
			// row may have been deleted); restart cleanly from the head.
			// Pure deletes (AckLease, CancelItem) bump coldMutateGen only and
			// cannot place a row ahead of the cursor, so healthy multi-chunk
			// scans keep their cursor/pins while preserving coldMutGen for
			// Step 3 per-item verification.
			coldRewriteGen = rewriteGen
			coldMutGen = mutGen
			p.prov.releaseColdReads(qid, readGen, reading)
			reading = nil
			hasColdCursor = false
			coldCursorAtMS = 0
			coldCursorItemKey = queue.ItemKey{}
			coldLive = coldLive[:0]
			clear(coldLiveKeys)
			chunkLimit = scanLimit
			parallelActive = parallelCold
			readBusy = false
			skippedMissing = false
		}

		coldItems, err := p.cold.ScanDueOrderAfterInto(
			ctx, qid, coldCursorAtMS, coldCursorItemKey, hasColdCursor, cutoffMS, chunkLimit, *scanBuf,
		)
		*scanBuf = coldItems[:0]
		if err != nil {
			return ClaimBatchResp{}, err
		}

		coldLen := len(coldItems)
		exhausted := coldLen < chunkLimit
		var lastCold coldstore.ColdItem
		if coldLen > 0 {
			lastCold = coldItems[coldLen-1]
		}
		var needPayloadCancelCheck bool
		filteredCold, needPayloadCancelCheck = p.tracker.filterColdCandidatesMeta(req.Pointer, coldItems, coldItems[:0])
		// a sequential pointer must stop at the missing job.  a later job must
		// not run before it.
		if !seqMode {
			var chunkSkipped bool
			filteredCold, chunkSkipped = p.dropMissingColdRefs(filteredCold)
			if chunkSkipped {
				skippedMissing = true
			}
		}

		// A windowed cancel needs the group ID in the payload, so scans must
		// keep other versions of the same key until decode.
		if parallelActive && needPayloadCancelCheck {
			if len(reading) > 0 || hasColdCursor {
				p.prov.releaseColdReads(qid, readGen, reading)
				reading = nil
				hasColdCursor = false
				coldCursorAtMS = 0
				coldCursorItemKey = queue.ItemKey{}
				coldLive = coldLive[:0]
				clear(coldLiveKeys)
				chunkLimit = scanLimit
				parallelActive = false
				readBusy = false
				skippedMissing = false
				continue
			}
			parallelActive = false
		}

		if parallelActive {
			sel, busy := p.selectColdReads(qid, readGen, filteredCold, maxItems-len(reading))
			if len(sel) > 0 {
				// Copy into reading (separate from *scanBuf) so subsequent
				// cursor chunks do not overwrite reserved items.
				reading = append(reading, sel...)
			}
			if busy {
				readBusy = true
			}
			if len(reading) < maxItems && !exhausted {
				coldCursorAtMS = lastCold.AtMS
				coldCursorItemKey = lastCold.ItemKey
				hasColdCursor = true
				chunkLimit = min(maxColdScanChunk, max(chunkLimit*2, 256))
				continue
			}
			filteredCold = reading
			inProgKeys, provKeys = nil, nil
		} else if coldLen > 0 {
			if inProgKeys != nil {
				clear(inProgKeys)
			}
			if p.inProg.Len() > 0 {
				inProgKeys = p.inProg.CopyKeysByPointer(req.Pointer, inProgKeys)
			}
			if provKeys != nil {
				clear(provKeys)
			}
			if p.prov.Len() > 0 {
				provKeys = p.prov.CopyKeysByPointer(req.Pointer, provKeys)
			}
		}

		chunkCands = slices.Grow(chunkCands[:0], len(filteredCold))
		for _, ci := range filteredCold {
			if hotKeys != nil {
				if _, dup := hotKeys[ci.ItemKey]; dup {
					continue
				}
			}
			if inProgKeys != nil {
				if _, leased := inProgKeys[ci.ItemKey]; leased {
					continue
				}
			}
			if provKeys != nil {
				if _, res := provKeys[ci.ItemKey]; res {
					continue
				}
			}
			if coldLiveKeys != nil {
				if _, dup := coldLiveKeys[ci.ItemKey]; dup {
					continue
				}
			}
			chunkCands = append(chunkCands, dueCandidate{
				atMS:       ci.AtMS,
				itemKey:    ci.ItemKey,
				enqueueSeq: ci.EnqueueSeq,
				isCold:     true,
				coldItem:   ci,
				encodedLen: ci.EncodedLen,
			})
		}

		// Decode cold candidates in this chunk lazily so unneeded cold payloads
		// are never read, while coalescing batches when skipping runs of
		// window-canceled rows (A8).
		var batchColdRefs []coldlog.PayloadRef
		var batchColdPos []int
		var batchColdCanceled []bool
		retrySegNotFound := false
		coldBudgetFull := false
		coldLiveBase := len(coldLive)
		var coldLiveBytes int64
		if req.MaxBytes > 0 && len(hotCandidates) == 0 {
			for i := range coldLive {
				coldLiveBytes += req.ItemOverheadBytes + coldLive[i].body.dataLen()
			}
		}
		chunkBatchSize := max(maxItems-len(coldLive), 1)
		for offset := 0; offset < len(chunkCands) && len(coldLive) < maxItems; {
			need := maxItems - len(coldLive)
			step := need
			if needPayloadCancelCheck && chunkBatchSize > step {
				step = chunkBatchSize
			}
			chunkEnd := min(offset+step, len(chunkCands))
			if req.MaxBytes > 0 && len(hotCandidates) == 0 && !needPayloadCancelCheck {
				var projBytes int64
				limitEnd := offset
				for idx := offset; idx < chunkEnd; idx++ {
					est := int64(chunkCands[idx].encodedLen)
					if est > itemBodyHdrLen {
						est -= itemBodyHdrLen
					}
					est += req.ItemOverheadBytes
					if (limitEnd > offset || len(coldLive) > 0) && coldLiveBytes+projBytes+est > req.MaxBytes {
						break
					}
					projBytes += est
					limitEnd = idx + 1
				}
				if limitEnd == offset {
					coldBudgetFull = true
					break
				}
				chunkEnd = limitEnd
			}
			batchColdRefs = batchColdRefs[:0]
			batchColdPos = batchColdPos[:0]
			for idx := offset; idx < chunkEnd; idx++ {
				batchColdRefs = append(batchColdRefs, chunkCands[idx].coldItem.Ref)
				batchColdPos = append(batchColdPos, idx)
			}
			if cap(batchColdCanceled) < len(batchColdPos) {
				batchColdCanceled = make([]bool, len(batchColdPos))
			} else {
				batchColdCanceled = batchColdCanceled[:len(batchColdPos)]
				clear(batchColdCanceled)
			}
			if len(batchColdRefs) > 0 {
				if err := func() error {
					lease, rerr := p.readColdPayloadBatch(ctx, tenantIDFromL1(req.Pointer.Scope.L1), batchColdRefs)
					if rerr != nil {
						return rerr
					}
					defer lease.Release()
					for i, pos := range batchColdPos {
						rawPay := lease.Payload(i)
						if needPayloadCancelCheck {
							flags, gid, herr := decodeItemBodyHeader(rawPay)
							if herr != nil {
								return herr
							}
							if !isFinalizeItem(flags, req.Pointer, gid, chunkCands[pos].itemKey) &&
								p.tracker.isCanceled(chunkCands[pos].itemKey, gid, req.Pointer.Scope.L4, chunkCands[pos].enqueueSeq) {
								batchColdCanceled[i] = true
								chunkCands[pos].bodyDecoded = true
								continue
							}
						}
						body, derr := decodeItemBody(rawPay)
						if derr != nil {
							return derr
						}
						chunkCands[pos].body = body
						chunkCands[pos].bodyDecoded = true
						chunkCands[pos].scavengeCount = body.ScavengeCount
						chunkCands[pos].provisionalExpiries = body.ProvisionalExpiries
					}
					return nil
				}(); err != nil {
					if isTransientSegmentNotFound(err) {
						if segNotFoundRetries == 3 && !seqMode && missingPasses < maxMissingColdPasses {
							missingPasses++
							recAfterAtMS, recAfterKey, recHasCursor := coldCursorAtMS, coldCursorItemKey, hasColdCursor
							if parallelActive {
								if len(batchColdPos) > 0 {
									// Anchor directly before the first missing item in
									// batchColdPos so recordMissingColdRefs lands on
									// the failing row even when >2048 busy or
									// same-AtMS rows precede it.
									firstMissing := chunkCands[batchColdPos[0]].coldItem
									if missingRefs := p.cold.MissingRefs(batchColdRefs); len(missingRefs) > 0 {
										missingSet := make(map[coldlog.PayloadRef]struct{}, len(missingRefs))
										for _, ref := range missingRefs {
											missingSet[ref] = struct{}{}
										}
										for i, pos := range batchColdPos {
											if _, ok := missingSet[batchColdRefs[i]]; ok {
												firstMissing = chunkCands[pos].coldItem
												break
											}
										}
									}
									recAfterAtMS, recAfterKey, recHasCursor = prevOrderCursor(firstMissing.AtMS, firstMissing.ItemKey)
								} else {
									recAfterAtMS, recAfterKey, recHasCursor = 0, queue.ItemKey{}, false
								}
							}
							retry, rerr := p.recordMissingColdRefs(ctx, req.Pointer, qid, cutoffMS, recAfterAtMS, recAfterKey, recHasCursor, chunkLimit)
							if rerr != nil {
								return ClaimBatchResp{}, rerr
							}
							if retry {
								segNotFoundRetries = 0
							}
						}
						if segNotFoundRetries < 3 {
							segNotFoundRetries++
							// Roll back any partial coldLive entries added from
							// this chunk so retrying the chunk preserves strict
							// ascending (AtMS, ItemKey) order even if a concurrent
							// earlier-AtMS cold enqueue arrives before the retry.
							for i := coldLiveBase; i < len(coldLive); i++ {
								delete(coldLiveKeys, coldLive[i].itemKey)
							}
							coldLive = coldLive[:coldLiveBase]
							p.prov.releaseColdReads(qid, readGen, reading)
							reading = nil
							if parallelActive {
								hasColdCursor = false
								coldCursorAtMS = 0
								coldCursorItemKey = queue.ItemKey{}
								chunkLimit = scanLimit
								readBusy = false
								skippedMissing = false
							}
							retrySegNotFound = true
							break
						}
						p.coldSegmentMissing.Add(1)
						return ClaimBatchResp{}, fmt.Errorf("%w: %w", ErrColdSegmentMissing, err)
					}
					return ClaimBatchResp{}, err
				}
			}
			liveInBatch := 0
			for i, pos := range batchColdPos {
				if len(coldLive) >= maxItems {
					break
				}
				c := chunkCands[pos]
				canceled := batchColdCanceled[i]
				if !canceled && needPayloadCancelCheck &&
					!isFinalizeItem(c.body.Flags, req.Pointer, c.body.GroupID, c.itemKey) &&
					p.tracker.isCanceled(c.itemKey, c.body.GroupID, req.Pointer.Scope.L4, c.enqueueSeq) {
					canceled = true
				}
				if canceled {
					continue
				}
				if coldLiveKeys != nil {
					if _, dup := coldLiveKeys[c.itemKey]; dup {
						continue
					}
				}
				itemBytes := req.ItemOverheadBytes + c.body.dataLen()
				if req.MaxBytes > 0 && len(hotCandidates) == 0 && len(coldLive) > 0 && coldLiveBytes+itemBytes > req.MaxBytes {
					coldBudgetFull = true
					break
				}
				if maxItems > 1 && !parallelActive {
					if coldLiveKeys == nil {
						coldLiveKeys = make(map[queue.ItemKey]struct{}, maxItems)
					}
					coldLiveKeys[c.itemKey] = struct{}{}
				}
				coldLive = append(coldLive, c)
				coldLiveBytes += itemBytes
				liveInBatch++
			}
			if coldBudgetFull {
				break
			}
			if needPayloadCancelCheck && liveInBatch == 0 {
				// Coalesce subsequent reads while scanning past a run of
				// window-canceled rows.
				chunkBatchSize = min(64, max(chunkBatchSize*2, 16))
			}
			offset = chunkEnd
		}
		if retrySegNotFound {
			continue
		}

		byteBudgetFull, err := mergeLive()
		if err != nil {
			return ClaimBatchResp{}, err
		}

		// Continue scanning via stateless cursor whenever this chunk saturated
		// and either we still need more items or unscanned cold items may sort
		// strictly before the tail of live (e.g., when canceled cold items
		// preceded a live cold item while a later hot item filled live).
		needMoreCold := false
		if !parallelActive && !exhausted && !coldBudgetFull && coldCount > 0 && coldLen > 0 {
			if len(live) < maxItems && !byteBudgetFull {
				needMoreCold = true
			} else if len(live) > 0 {
				lastLive := live[len(live)-1]
				if lastCold.AtMS < lastLive.atMS ||
					(lastCold.AtMS == lastLive.atMS && bytes.Compare(lastCold.ItemKey[:], lastLive.itemKey[:]) < 0) {
					needMoreCold = true
				}
			}
		}
		if needMoreCold {
			coldCursorAtMS = lastCold.AtMS
			coldCursorItemKey = lastCold.ItemKey
			hasColdCursor = true
			chunkLimit = min(maxColdScanChunk, max(chunkLimit*2, 256))
			continue
		}
		break
	}

	if readGen != p.prov.readGen.Load() {
		return ClaimBatchResp{}, queue.ErrFenced
	}
	if skippedMissing {
		p.coldSegmentMissing.Add(1)
		if len(live) == 0 && !readBusy {
			return ClaimBatchResp{}, fmt.Errorf("%w: every due job of the pointer has no payload on this replica", ErrColdSegmentMissing)
		}
	}
	if len(live) == 0 {
		rem, nextAt, awaitingConfirm, provUntil, readSeq := p.pointerRemainingAndNextAt(ctx, req.Pointer)
		return ClaimBatchResp{
			RemainingCount:          rem,
			NextAtMS:                nextAt,
			AwaitingConfirm:         awaitingConfirm,
			ProvisionalLeaseUntilMS: provUntil,
			ReadinessSeq:            readSeq,
			RetrySelection:          readBusy,
		}, nil
	}

	// Step 3a: Volatile provisional reservation path (0 WAL, 0 hot Arena for cold).
	if req.Provisional {
		epoch := p.OwnershipEpoch()
		claimed := make([]ClaimedItem, 0, len(live))
		var coldRefsBuf [32]coldlog.PayloadRef
		coldRefs := coldRefsBuf[:0]
		hasReservedCold := false
		allowReserve := func() bool {
			return !p.closedAtomic.Load() &&
				p.Role() == RolePrimary &&
				readGen == p.prov.readGen.Load() &&
				p.epochAtomic.Load() == uint64(epoch)
		}

		pendingSeq := false
		// dropped is set when a job of the selection was left out.  other due jobs
		// can remain, so an empty result must not remove the queue from the hub.
		dropped := false
		droppedByCancel := false
		if p.cfg.DeferEngineApply || p.AdmissionSeq() > partition.PartitionSeq(p.appliedSeqAtomic.Load()) {
			ptrHash := req.Pointer.PointerHash()
			p.commitMu.Lock()
			pendingSeq = !seqMode && p.hasPendingSequentialEnqueueLocked(req.Pointer)
			if len(p.pendingQueue) > 0 {
				kept := live[:0]
				for _, c := range live {
					// a confirm of this job is rejected until the cancel is applied.
					if p.isPendingCanceledLocked(req.Pointer, ptrHash, c.itemKey, c.body.GroupID, c.body.Flags, c.enqueueSeq) {
						dropped = true
						droppedByCancel = true
						continue
					}
					kept = append(kept, c)
				}
				live = kept
			}
			p.commitMu.Unlock()
		}

		st.mu.Lock()
		if !allowReserve() {
			st.mu.Unlock()
			return ClaimBatchResp{}, queue.ErrFenced
		}
		h, d, found = st.store.LookupByPointer(req.Pointer)
		// A parallel scan can skip a busy head. If a pending or applied enqueue
		// made the pointer sequential during the read, even the first item can be wrong.
		becameSequential := found && !seqMode && (d.HasFlag(desc.FlagSequential) ||
			pendingSeq ||
			(p.cfg.HasPendingSequentialEnqueue != nil && p.cfg.HasPendingSequentialEnqueue(req.Pointer)))
		if found && d.QueueID() == qid && !becameSequential &&
			!p.tracker.isPointerPaused(req.Pointer) {
			if !d.HasFlag(desc.FlagParked) || func() bool {
				ps, has := st.store.GetParkSide(h)
				assertInvariant(has, "parked descriptor missing ParkSide in ClaimBatch provisional reserve")
				return has && nowMS >= ps.WakeAtMS
			}() {
				for _, c := range live {
					if seqMode && (d.InProgCount() > 0 || d.ProvisionalCount() > 0) {
						break
					}
					if p.inProg.Contains(c.itemKey) {
						continue
					}
					var hotHandle ArenaHandle
					if !c.isCold {
						hi, exists, _ := st.store.GetByID(h, c.itemKey)
						if !exists || hi.EnqueueSeq != c.enqueueSeq || ArenaHandle(hi.PayloadRef) != ArenaHandle(c.hotItem.PayloadRef) {
							continue
						}
						hotHandle = ArenaHandle(hi.PayloadRef)
					} else if d.ColdCount() == 0 {
						continue
					}
					tok, reserved, rerr := p.prov.ReserveIf(p.partID, epoch, allowReserve, provEntry{
						QueueID:             qid,
						Pointer:             req.Pointer,
						ItemKey:             c.itemKey,
						EnqueueSeq:          c.enqueueSeq,
						GroupID:             c.body.GroupID,
						AtMS:                c.atMS,
						Flags:               c.body.Flags,
						Attempt:             c.body.Attempt,
						ScavengeCount:       c.scavengeCount,
						ProvisionalExpiries: c.provisionalExpiries,
						EncodedLen:          c.encodedLen,
						ClaimedAtMS:         nowMS,
						LeaseExpiresAtMS:    expiresAtMS,
						ClientID:            req.ClientID,
						ItemID:              slices.Clone(c.body.ItemID),
						ConstraintKeys:      slices.Clone(c.body.ConstraintKeys),
						HotHandle:           hotHandle,
						IsCold:              c.isCold,
					})
					if rerr != nil {
						st.mu.Unlock()
						return ClaimBatchResp{}, rerr
					}
					if !reserved {
						if !allowReserve() {
							st.mu.Unlock()
							return ClaimBatchResp{}, queue.ErrFenced
						}
						continue
					}
					// a cancel records itself and then deletes the reservation.  this
					// check is after the reservation, so one of the two sees the other
					// and no reservation of a canceled job remains.
					if !isFinalizeItem(c.body.Flags, req.Pointer, c.body.GroupID, c.itemKey) &&
						(p.tracker.isCanceled(c.itemKey, c.body.GroupID, req.Pointer.Scope.L4, c.enqueueSeq) ||
							p.tracker.isPointerCanceledAt(req.Pointer, c.enqueueSeq)) {
						dropped = true
						if _, deleted := p.prov.DeleteIfRawToken(c.itemKey, tok.Token); !deleted {
							// the cancel deleted the reservation and waits for st.mu to
							// lower the count.
							_, _ = st.store.AddProvisional(h, 1)
						}
						continue
					}
					_, _ = st.store.AddProvisional(h, 1)
					coldRefs = append(coldRefs, c.coldItem.Ref)
					if c.isCold {
						hasReservedCold = true
					}
					claimed = append(claimed, ClaimedItem{
						Pointer:             req.Pointer,
						ItemID:              c.body.ItemID,
						ItemKey:             c.itemKey,
						GroupID:             c.body.GroupID,
						AtMS:                c.atMS,
						EnqueueSeq:          c.enqueueSeq,
						Flags:               c.body.Flags,
						ConstraintKeys:      c.body.ConstraintKeys,
						Payload:             c.body.Payload,
						Token:               tok,
						LeaseExpiresAtMS:    expiresAtMS,
						ClientID:            req.ClientID,
						Provisional:         true,
						Attempt:             c.body.Attempt,
						ScavengeCount:       c.scavengeCount,
						ProvisionalExpiries: c.provisionalExpiries,
						IsCold:              c.isCold,
					})
				}
			}
		}
		// Check coldMutateGen AFTER every ReserveIf completed so any cold
		// delete, rewrite, or cancel-pruning that completed before ReserveIf is
		// guaranteed to trigger per-item exact-index verification off st.mu
		// instead of blindly discarding unaffected live jobs in the batch.
		needColdVerify := hasReservedCold && st.coldMutateGen.Load() != coldMutGen
		st.mu.Unlock()

		if needColdVerify {
			releaseClaimed := func(items []ClaimedItem) {
				if len(items) == 0 {
					return
				}
				var notifications []readyNotification
				st.mu.Lock()
				var removed int
				for i := range items {
					if _, deleted := p.prov.DeleteIfRawToken(items[i].ItemKey, items[i].Token.Token); deleted {
						removed++
					}
				}
				if removed > 0 {
					if h2, d2, ok := st.store.LookupByPointer(req.Pointer); ok {
						if d2.ProvisionalCount() > 0 {
							sub := uint16(min(removed, int(d2.ProvisionalCount())))
							_, _ = st.store.SubProvisional(h2, sub)
						}
						if p.sink != nil {
							p.recordPointerReadyNotificationLocked(st, h2, d2, req.Pointer, &notifications)
						}
						p.maybeReleaseEmptyPointerLocked(st, h2, d2)
					}
				}
				st.mu.Unlock()
				p.dispatchReadyNotifications(notifications)
			}

			verifyDone := false
			defer func() {
				if !verifyDone {
					releaseClaimed(claimed)
				}
			}()

			var invalid []ClaimedItem
			var invalidMask []bool
			for i := range claimed {
				it := &claimed[i]
				if !it.IsCold {
					if !allowReserve() {
						return ClaimBatchResp{}, queue.ErrFenced
					}
					if pe, ok := p.prov.Lookup(it.ItemKey); !ok || pe.Token.Token != it.Token.Token {
						dropped = true
						if invalidMask == nil {
							invalidMask = make([]bool, len(claimed))
						}
						invalidMask[i] = true
						invalid = append(invalid, *it)
					}
					continue
				}
				row, found, lerr := p.cold.LookupExactItem(ctx, qid, it.ItemKey, it.EnqueueSeq)
				if lerr != nil {
					return ClaimBatchResp{}, lerr
				}
				if !allowReserve() {
					return ClaimBatchResp{}, queue.ErrFenced
				}
				pe, okProv := p.prov.Lookup(it.ItemKey)
				canceled := !isFinalizeItem(it.Flags, req.Pointer, it.GroupID, it.ItemKey) &&
					(p.tracker.isCanceled(it.ItemKey, it.GroupID, req.Pointer.Scope.L4, it.EnqueueSeq) ||
						p.tracker.isPointerCanceledAt(req.Pointer, it.EnqueueSeq))
				valid := !canceled && found && row.AtMS == it.AtMS && row.Ref == coldRefs[i] && okProv && pe.Token.Token == it.Token.Token
				if !valid {
					dropped = true
					if invalidMask == nil {
						invalidMask = make([]bool, len(claimed))
					}
					invalidMask[i] = true
					invalid = append(invalid, *it)
				}
			}
			if len(invalid) > 0 {
				releaseClaimed(invalid)
				kept := claimed[:0]
				for i := range claimed {
					if !invalidMask[i] {
						kept = append(kept, claimed[i])
					}
				}
				claimed = kept
			}
			verifyDone = true
		}

		for i := range claimed {
			p.telemetry.recordClaim(nowMS, req.Pointer, claimed[i].AtMS, req.ClientID, true)
		}

		rem, nextAt, awaitingConfirm, provUntil, readSeq := p.pointerRemainingAndNextAt(ctx, req.Pointer)
		if len(claimed) > 0 && awaitingConfirm && p.sink != nil {
			minAt := nextAt
			if minAt == 0 {
				minAt = nowMS
			}
			p.dispatchReadyNotifications([]readyNotification{{
				kind: notifyAwaitingConfirm,
				ptr:  req.Pointer,
				event: queue.ReadyEvent{
					Kind:                    queue.ReadyEventReady,
					Pointer:                 req.Pointer,
					MinAtMS:                 minAt,
					Count:                   0,
					Priority:                p.ResolvePriority(req.Pointer),
					AwaitingConfirm:         true,
					ProvisionalLeaseUntilMS: provUntil,
					EventSeq:                readSeq,
				},
			}})
		}
		return ClaimBatchResp{
			Items:                   claimed,
			RemainingCount:          rem,
			NextAtMS:                nextAt,
			AwaitingConfirm:         awaitingConfirm,
			ProvisionalLeaseUntilMS: provUntil,
			ReadinessSeq:            readSeq,
			RetrySelection:          becameSequential || droppedByCancel || (dropped && len(claimed) == 0),
		}, nil
	}

	// Step 3b: Replicated confirmed Claim path (logical-only WALOp, zero PayloadRef).
	ops := make([]WALOp, len(live))
	for i, c := range live {
		ops[i] = WALOp{
			Kind:                OpClaim,
			NowMS:               nowMS,
			Pointer:             req.Pointer,
			ItemKey:             c.itemKey,
			GroupID:             c.body.GroupID,
			AtMS:                c.atMS,
			EnqueueSeq:          c.enqueueSeq,
			Flags:               c.body.Flags,
			Attempt:             c.body.Attempt,
			LeaseExpiresAtMS:    expiresAtMS,
			ClientID:            req.ClientID,
			ScavengeCount:       c.scavengeCount,
			ProvisionalExpiries: c.provisionalExpiries,
		}
	}

	selection := &claimSelection{
		readGen:    readGen,
		qid:        qid,
		sequential: seqMode,
		live:       live,
		coldMutGen: coldMutGen,
	}
	var out *applyOutcome
	for {
		var err error
		out, err = p.submitPrimaryOpsWithSelection(ctx, ops, selection)
		if err != nil {
			return ClaimBatchResp{}, err
		}
		live = selection.live
		if len(live) == len(ops) || len(live) == 0 {
			break
		}
		// some jobs changed after the selection.  claim the others.
		ops = ops[:len(live)]
	}

	claimed := make([]ClaimedItem, 0, len(live))
	for i, c := range live {
		if i >= len(out.claimTokens) || !out.claimTokens[i].IsValid() {
			continue
		}
		p.inProg.SetCachedMeta(c.itemKey, out.claimTokens[i], c.body.ItemID, c.body.ConstraintKeys)
		claimed = append(claimed, ClaimedItem{
			Pointer:             req.Pointer,
			ItemID:              c.body.ItemID,
			ItemKey:             c.itemKey,
			GroupID:             c.body.GroupID,
			AtMS:                c.atMS,
			EnqueueSeq:          c.enqueueSeq,
			Flags:               c.body.Flags,
			ConstraintKeys:      c.body.ConstraintKeys,
			Payload:             c.body.Payload,
			Token:               out.claimTokens[i],
			LeaseExpiresAtMS:    expiresAtMS,
			ClientID:            req.ClientID,
			Provisional:         false,
			Attempt:             c.body.Attempt,
			ScavengeCount:       c.scavengeCount,
			ProvisionalExpiries: c.provisionalExpiries,
			IsCold:              c.isCold,
		})
	}

	rem, nextAt, awaitingConfirm, provUntil, readSeq := p.pointerRemainingAndNextAt(ctx, req.Pointer)
	return ClaimBatchResp{
		Items:                   claimed,
		RemainingCount:          rem,
		NextAtMS:                nextAt,
		AwaitingConfirm:         awaitingConfirm,
		ProvisionalLeaseUntilMS: provUntil,
		ReadinessSeq:            readSeq,
		RetrySelection:          out.prevalidatedReject || selection.droppedByCancel,
	}, nil
}

func (p *Partition) pointerRemainingAndNextAt(ctx context.Context, ptr queue.PointerKey) (rem int64, nextAt int64, awaitingConfirm bool, provUntilMS int64, readSeq uint64) {
	st := &p.stripes[ptr.StripeIndex()]
	st.mu.Lock()
	if p.closedAtomic.Load() {
		st.mu.Unlock()
		return 0, 0, false, 0, 0
	}
	h, d, found := st.store.LookupByPointer(ptr)
	if !found {
		readSeq = p.nextReadyEventSeq()
		st.mu.Unlock()
		return 0, 0, false, 0, readSeq
	}
	hotLen := int64(d.HotLen())
	coldCnt := int64(d.ColdCount())
	provCnt := int64(d.ProvisionalCount())
	seq := d.HasFlag(desc.FlagSequential) || p.tracker.isFIFOAt(ptr, msToSec(p.lastAppliedNowMSAtomic.Load()))
	inProgCnt := d.InProgCount()
	seqBlocked := seq && (inProgCnt > 0 || provCnt > 0)
	qid := d.QueueID()
	hotMin, hasHot := d.HotMinAtMS()
	coldMin, _, hasCold := st.store.ColdMeta(h)
	total := hotLen + coldCnt
	parkedActive := false
	if d.HasFlag(desc.FlagParked) {
		ps, hasPark := st.store.GetParkSide(h)
		if !hasPark || p.ClampedNowMS() < ps.WakeAtMS {
			parkedActive = true
		}
	}
	if !parkedActive && !p.tracker.isPointerPaused(ptr) {
		if seq && provCnt > 0 && inProgCnt == 0 && total > 0 {
			awaitingConfirm = true
			provUntilMS = p.prov.MaxExpiryForPointer(ptr)
		} else if !seq && total > 0 && total-provCnt <= 0 && provCnt > 0 {
			awaitingConfirm = true
			provUntilMS = p.prov.MaxExpiryForPointer(ptr)
		}
	}
	readSeq = p.nextReadyEventSeq()
	st.mu.Unlock()

	rem = total - provCnt
	if seqBlocked || rem < 0 {
		rem = 0
	}
	hasNext := false
	if hasHot {
		nextAt = hotMin
		hasNext = true
	}
	if hasCold && coldCnt > 0 && coldMin != desc.EmptyWatermarkMS {
		if !hasNext || coldMin < nextAt {
			nextAt = coldMin
			hasNext = true
		}
	} else if coldCnt > 0 && !hasNext && ctx != nil {
		if items, err := p.cold.ScanDueOrder(ctx, qid, math.MaxInt64, 1); err == nil && len(items) > 0 {
			nextAt = items[0].AtMS
		}
	}
	return rem, nextAt, awaitingConfirm, provUntilMS, readSeq
}

// ConfirmLease promotes a volatile provisional reservation into a replicated
// confirmed lease fenced by LogicalLeaseToken.
func (p *Partition) ConfirmLease(ctx context.Context, req ConfirmLeaseReq) (ConfirmLeaseResp, error) {
	if p.closedAtomic.Load() {
		return ConfirmLeaseResp{}, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ConfirmLeaseResp{}, ErrNotPrimary
	}
	if err := req.Token.ValidateForPartition(p.partID, p.OwnershipEpoch()); err != nil {
		return ConfirmLeaseResp{}, err
	}
	// Idempotent retry: item already confirmed into replicated inProg.
	if cur, inIP := p.inProg.Get(req.ItemKey); inIP {
		if cur.Token == req.Token || (cur.ProvToken != 0 && cur.ProvToken == req.Token.Token) {
			if !isFinalizeItem(cur.Flags, cur.Pointer, cur.GroupID, cur.ItemKey) &&
				(p.tracker.isCanceled(cur.ItemKey, cur.GroupID, cur.Pointer.Scope.L4, cur.EnqueueSeq) ||
					p.tracker.isPointerCanceledAt(cur.Pointer, cur.EnqueueSeq)) {
				return ConfirmLeaseResp{}, queue.ErrCanceled
			}
			return ConfirmLeaseResp{
				Token:            cur.Token,
				LeaseExpiresAtMS: cur.LeaseExpiresAtMS,
			}, nil
		}
		cid := req.ClientID
		if cid == "" {
			cid = cur.ClientID
		}
		p.telemetry.recordStaleTokenReject(p.ClampedNowMS(), cid)
		return ConfirmLeaseResp{}, queue.ErrInvalidLease
	}
	if !queue.IsLocalVolatileToken(req.Token.Token) {
		return ConfirmLeaseResp{}, queue.ErrInvalidLease
	}
	pe, ok := p.prov.Lookup(req.ItemKey)
	if !ok || pe.Token != req.Token {
		if !ok && p.tracker.hasItemCancel(req.ItemKey) {
			return ConfirmLeaseResp{}, queue.ErrCanceled
		}
		cid := req.ClientID
		if cid == "" && ok {
			cid = pe.ClientID
		}
		p.telemetry.recordStaleTokenReject(p.ClampedNowMS(), cid)
		return ConfirmLeaseResp{}, queue.ErrInvalidLease
	}

	nowMS := p.ClampedNowMS()
	ttlMS := req.LeaseTTLMS
	if ttlMS <= 0 {
		ttlMS = p.cfg.DefaultLeaseTTLMS
	}
	clientID := req.ClientID
	if clientID == "" {
		clientID = pe.ClientID
	}

	op := WALOp{
		Kind:                OpConfirmLease,
		NowMS:               nowMS,
		Pointer:             pe.Pointer,
		ItemKey:             pe.ItemKey,
		GroupID:             pe.GroupID,
		AtMS:                pe.AtMS,
		EnqueueSeq:          pe.EnqueueSeq,
		Flags:               pe.Flags,
		Attempt:             pe.Attempt,
		HasToken:            true,
		Token:               req.Token,
		LeaseExpiresAtMS:    addClampedMS(nowMS, ttlMS),
		ClientID:            clientID,
		ScavengeCount:       pe.ScavengeCount,
		ProvisionalExpiries: pe.ProvisionalExpiries,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return ConfirmLeaseResp{}, err
	}
	if out.err != nil {
		if errors.Is(out.err, queue.ErrCanceled) || errors.Is(out.err, queue.ErrNotFound) {
			p.releaseCanceledConfirm(op.ItemKey, op.Token.Token)
		}
		return ConfirmLeaseResp{}, out.err
	}
	if len(pe.ItemID) > 0 || len(pe.ConstraintKeys) > 0 {
		p.inProg.SetCachedMeta(pe.ItemKey, out.confirmToken, pe.ItemID, pe.ConstraintKeys)
	}
	return ConfirmLeaseResp{
		Token:            out.confirmToken,
		LeaseExpiresAtMS: out.confirmExpires,
	}, nil
}

// ResolveLeaseToken resolves a raw v2 local lease token (either replicated
// LogicalLeaseToken.Token or a confirmed lease's original ProvToken, or an
// active volatile provisional token) into its full LogicalLeaseToken, pointer
// scope, and expiry.
func (p *Partition) ResolveLeaseToken(itemKey queue.ItemKey, rawTok uint64) (tok queue.LogicalLeaseToken, scope queue.ScopePath, expiresAtMS int64, isProvisional bool, ok bool) {
	if rawTok == 0 || p.closedAtomic.Load() {
		return queue.LogicalLeaseToken{}, queue.ScopePath{}, 0, false, false
	}
	if entry, found := p.inProg.ValidateRawToken(itemKey, rawTok); found {
		return entry.Token, entry.Pointer.Scope, entry.LeaseExpiresAtMS, false, true
	}
	if pe, found := p.prov.Lookup(itemKey); found && pe.Token.Token == rawTok {
		return pe.Token, pe.Pointer.Scope, pe.LeaseExpiresAtMS, true, true
	}
	return queue.LogicalLeaseToken{}, queue.ScopePath{}, 0, false, false
}

// ReleaseVolatileTokens drops primary-local volatile provisional reservations
// for items whose tokens match rawTok (used to roll back volatile claims if a
// post-claim primary lease continuity check fails).
func (p *Partition) ReleaseVolatileTokens(items []queue.ClaimedItem) {
	if p.closedAtomic.Load() || len(items) == 0 {
		return
	}
	var notifications []readyNotification
	for i := range items {
		it := &items[i]
		if it.LeaseToken == 0 {
			continue
		}
		pe, found := p.prov.Lookup(it.ItemIDHash)
		if !found || pe.Token.Token != it.LeaseToken {
			continue
		}
		st := &p.stripes[pe.Pointer.StripeIndex()]
		st.mu.Lock()
		deletedPE, deleted := p.prov.DeleteIfRawToken(it.ItemIDHash, it.LeaseToken)
		if deleted {
			if h, d, ok := st.store.LookupByPointer(deletedPE.Pointer); ok {
				if d.ProvisionalCount() > 0 {
					_, _ = st.store.SubProvisional(h, 1)
				}
				if p.sink != nil {
					p.recordPointerReadyNotificationLocked(st, h, d, deletedPE.Pointer, &notifications)
				}
				p.maybeReleaseEmptyPointerLocked(st, h, d)
			}
		}
		st.mu.Unlock()
	}
	p.dispatchReadyNotifications(notifications)
}

// releaseCanceledConfirm releases the reservation of a job whose confirm was
// rejected.  the cancel can still fail in replication, and the caller does not
// release a job that it sees as canceled.
func (p *Partition) releaseCanceledConfirm(key queue.ItemKey, token uint64) {
	p.ReleaseVolatileTokens([]queue.ClaimedItem{{
		ItemIDHash: key,
		LeaseToken: token,
	}})
}

// ExtendLease extends an active replicated lease fenced by LogicalLeaseToken.
func (p *Partition) ExtendLease(ctx context.Context, req ExtendLeaseReq) error {
	_, err := p.ExtendLeaseWithExpiry(ctx, req)
	return err
}

// ExtendLeaseWithExpiry extends an active replicated lease fenced by
// LogicalLeaseToken and returns the updated lease expiry timestamp in ms.
func (p *Partition) ExtendLeaseWithExpiry(ctx context.Context, req ExtendLeaseReq) (int64, error) {
	if p.closedAtomic.Load() {
		return 0, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return 0, ErrNotPrimary
	}
	if err := req.Token.ValidateForPartition(p.partID, p.OwnershipEpoch()); err != nil {
		return 0, err
	}
	entry, ok := p.inProg.Validate(req.ItemKey, req.Token)
	if !ok {
		if !p.inProg.Contains(req.ItemKey) && p.tracker.hasItemCancel(req.ItemKey) {
			return 0, queue.ErrCanceled
		}
		p.telemetry.recordStaleTokenReject(p.ClampedNowMS(), req.ClientID)
		return 0, queue.ErrInvalidLease
	}

	nowMS := p.ClampedNowMS()
	ttlMS := req.NewLeaseTTLMS
	if ttlMS <= 0 {
		ttlMS = p.cfg.DefaultLeaseTTLMS
	}
	expMS := addClampedMS(nowMS, ttlMS)
	op := WALOp{
		Kind:             OpExtendLease,
		NowMS:            nowMS,
		Pointer:          entry.Pointer,
		ItemKey:          req.ItemKey,
		EnqueueSeq:       entry.EnqueueSeq,
		HasToken:         true,
		Token:            req.Token,
		LeaseExpiresAtMS: expMS,
		ClientID:         req.ClientID,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return 0, err
	}
	if out.err != nil {
		return 0, out.err
	}
	return expMS, nil
}

// Requeue returns an actively leased item back to the queue.
func (p *Partition) Requeue(ctx context.Context, req RequeueReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	if err := req.Token.ValidateForPartition(p.partID, p.OwnershipEpoch()); err != nil {
		return err
	}
	if req.ReplacePayload && len(req.Payload) > queue.MaxItemPayloadBytes {
		return queue.ErrInvalidArg
	}
	entry, ok := p.inProg.Validate(req.ItemKey, req.Token)
	if !ok {
		p.telemetry.recordStaleTokenReject(p.ClampedNowMS(), req.ClientID)
		return queue.ErrInvalidLease
	}

	nowMS := p.ClampedNowMS()
	op := WALOp{
		Kind:                OpRequeue,
		NowMS:               nowMS,
		Pointer:             entry.Pointer,
		ItemKey:             req.ItemKey,
		GroupID:             entry.GroupID,
		AtMS:                req.NewAtMS,
		EnqueueSeq:          entry.EnqueueSeq,
		HasToken:            true,
		Token:               req.Token,
		ReplacePayload:      req.ReplacePayload,
		ClientID:            req.ClientID,
		ScavengeCount:       entry.ScavengeCount,
		ProvisionalExpiries: entry.ProvisionalExpiries,
	}
	isFin := isFinalizeItem(entry.Flags, entry.Pointer, entry.GroupID, entry.ItemKey)
	if isFin && req.ReplacePayload {
		return queue.ErrInvalidArg
	}
	if req.Flags != nil {
		if (*req.Flags&queue.ItemFlagFinalizeOnEmpty) != (entry.Flags&queue.ItemFlagFinalizeOnEmpty) ||
			(*req.Flags&queue.ItemFlagFinalize) != (entry.Flags&queue.ItemFlagFinalize) {
			return queue.ErrInvalidArg
		}
		op.HasFlags = true
		op.Flags = *req.Flags
	}
	newAttempt := entry.Attempt + 1
	if req.Attempt != nil {
		newAttempt = *req.Attempt
		op.HasAttempt = true
		op.Attempt = *req.Attempt
	} else {
		op.HasAttempt = true
		op.Attempt = newAttempt
	}
	// Whenever AtMS, Flags, Attempt, Payload, or in-place BodyDirty changes,
	// Primary always carries (ItemID, ConstraintKeys, Payload) regardless of
	// Primary's local hot/cold placement so Followers whose local tier differs
	// replay with zero cold reads and zero exact-index probes. When
	// ReplacePayload is true and ItemID/ConstraintKeys were cached at claim
	// time, skip reading and discarding the old cold payload.
	needsRewrite := req.ReplacePayload || req.NewAtMS != entry.AtMS || op.HasFlags || newAttempt != entry.Attempt || entry.BodyDirty
	if needsRewrite {
		if req.ReplacePayload && entry.HasCachedMeta {
			finalFlags := entry.Flags
			if op.HasFlags {
				finalFlags = op.Flags
			}
			op.ItemID = entry.CachedItemID
			op.ConstraintKeys = entry.CachedConstraintKeys
			op.Payload = req.Payload
			op.Flags = finalFlags
			op.Attempt = newAttempt
			op.HasCarriedPayload = true
		} else {
			body, err := p.readEntryBodyPrimary(ctx, entry)
			if err != nil {
				return err
			}
			if req.ReplacePayload {
				body.Payload = req.Payload
			}
			if op.HasFlags {
				body.Flags = op.Flags
			}
			if op.HasAttempt {
				body.Attempt = op.Attempt
			}
			op.ItemID = body.ItemID
			op.ConstraintKeys = body.ConstraintKeys
			op.Payload = body.Payload
			op.Flags = body.Flags
			op.Attempt = body.Attempt
			op.HasCarriedPayload = true
		}
	}

	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	return out.err
}

// AckLease permanently completes and removes an actively leased item.
func (p *Partition) AckLease(ctx context.Context, req AckLeaseReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	if req.IdempotencyTTLMS < 0 {
		return queue.ErrInvalidArg
	}
	if err := req.Token.ValidateForPartition(p.partID, p.OwnershipEpoch()); err != nil {
		return err
	}
	entry, ok := p.inProg.Validate(req.ItemKey, req.Token)
	if !ok {
		p.telemetry.recordStaleTokenReject(p.ClampedNowMS(), req.ClientID)
		return queue.ErrInvalidLease
	}

	nowMS := p.ClampedNowMS()
	op := WALOp{
		Kind:             OpAckLease,
		NowMS:            nowMS,
		Pointer:          entry.Pointer,
		ItemKey:          req.ItemKey,
		GroupID:          entry.GroupID,
		AtMS:             entry.AtMS,
		EnqueueSeq:       entry.EnqueueSeq,
		HasToken:         true,
		Token:            req.Token,
		ClientID:         req.ClientID,
		IdempotencyTTLMS: req.IdempotencyTTLMS,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	if out.err != nil {
		return out.err
	}
	p.telemetry.recordAck(nowMS, entry.Pointer, maxInt64(0, nowMS-entry.ClaimedAtMS))
	return nil
}

// CommitLease atomically acknowledges req.Ack and enqueues req.Next in one
// replicated WAL mutation envelope.
func (p *Partition) CommitLease(ctx context.Context, req CommitLeaseReq) ([]EnqueueResp, error) {
	if p.closedAtomic.Load() {
		return nil, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return nil, ErrNotPrimary
	}
	if req.Ack.IdempotencyTTLMS < 0 {
		return nil, queue.ErrInvalidArg
	}
	if err := req.Ack.Token.ValidateForPartition(p.partID, p.OwnershipEpoch()); err != nil {
		return nil, err
	}
	entry, ok := p.inProg.Validate(req.Ack.ItemKey, req.Ack.Token)
	if !ok {
		p.telemetry.recordStaleTokenReject(p.ClampedNowMS(), req.Ack.ClientID)
		return nil, queue.ErrInvalidLease
	}

	nowMS := p.ClampedNowMS()
	children := make([]WALOp, len(req.Next))
	seen := make(map[queue.ItemKey]struct{}, len(req.Next))
	for i, nextReq := range req.Next {
		if nextReq.FinalizeOnEmpty || nextReq.Flags&queue.ItemFlagFinalizeOnEmpty != 0 {
			return nil, queue.ErrInvalidArg
		}
		itemKey, err := validateEnqueueReq(&nextReq)
		if err != nil {
			return nil, err
		}
		if itemKey == req.Ack.ItemKey {
			return nil, queue.ErrDuplicateItem
		}
		if _, dup := seen[itemKey]; dup {
			return nil, queue.ErrDuplicateItem
		}
		seen[itemKey] = struct{}{}
		children[i] = makeEnqueueWALOp(nextReq, itemKey, nowMS)
	}

	op := WALOp{
		Kind:             OpCommitLease,
		NowMS:            nowMS,
		Pointer:          entry.Pointer,
		ItemKey:          req.Ack.ItemKey,
		GroupID:          entry.GroupID,
		AtMS:             entry.AtMS,
		EnqueueSeq:       entry.EnqueueSeq,
		HasToken:         true,
		Token:            req.Ack.Token,
		ClientID:         req.Ack.ClientID,
		IdempotencyTTLMS: req.Ack.IdempotencyTTLMS,
		Items:            children,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return nil, err
	}
	if out.err != nil {
		return nil, out.err
	}
	p.telemetry.recordAck(nowMS, entry.Pointer, maxInt64(0, nowMS-entry.ClaimedAtMS))
	for _, nextReq := range req.Next {
		p.observeEnqueueTelemetry(nowMS, nextReq)
	}
	return out.enqueueResps, nil
}

// CancelItem cancels a specific item across hot, cold, inProg, and provStore.
// Authoritative (Pointer, AtMS, EnqueueSeq, Flags, GroupID) coordinates are
// resolved under commitMu inside prevalidatePrimaryOpsLocked before staging.
func (p *Partition) CancelItem(ctx context.Context, req queue.CancelItemReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	op := WALOp{
		Kind:    OpCancelItem,
		NowMS:   p.ClampedNowMS(),
		Pointer: req.Pointer,
		ItemKey: req.ItemIDHash,
		GroupID: req.GroupID,
	}

	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	return out.err
}

// CancelGroup cancels all live items belonging to req.GroupID and installs a
// lazy tombstone in both trackerStore and coldstore.
func (p *Partition) CancelGroup(ctx context.Context, req queue.CancelGroupReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	op := WALOp{
		Kind:    OpCancelGroup,
		NowMS:   p.ClampedNowMS(),
		GroupID: req.GroupID,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	return out.err
}

// BulkCancel cancels all items under req.GroupScope whose GroupID ULID
// timestamp lies within [req.StartMS, req.EndMS] inclusive.
func (p *Partition) BulkCancel(ctx context.Context, req queue.BulkCancelReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	op := WALOp{
		Kind:    OpBulkCancel,
		NowMS:   p.ClampedNowMS(),
		ScopeID: req.GroupScope,
		StartMS: req.StartMS,
		EndMS:   req.EndMS,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	return out.err
}

// ParkBucket parks req.Pointer out of ready dispatch until WakeAtMS (or now+TTLMS).
func (p *Partition) ParkBucket(ctx context.Context, req queue.ParkBucketReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	if queue.IsFinalizePointer(req.Pointer) {
		return nil
	}
	nowMS := p.ClampedNowMS()
	wakeAt := clampParkWakeAtMS(nowMS, req.WakeAtMS, req.TTLMS, p.cfg.MaxParkTTLMS)

	op := WALOp{
		Kind:         OpParkBucket,
		NowMS:        nowMS,
		Pointer:      req.Pointer,
		ParkWakeAtMS: wakeAt,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	if out.err == nil {
		p.telemetry.recordPark(nowMS, req.Pointer)
	}
	return out.err
}

// WakeGroup unparks a specific pointer (if req.Pointer != nil) or all parked
// pointers matching req.GroupScope.
func (p *Partition) WakeGroup(ctx context.Context, req queue.WakeGroupReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	// O(1) zero-WAL fast path for scoped/targeted wakes when nothing in this
	// partition (or the targeted pointer) is currently parked. Fencing, epoch,
	// and primary lease checks already ran in the caller (QueueGroup /
	// MsgQueueWakeGroup) and any pending deferred-apply WAL records were flushed
	// before reaching here. Keep unscoped empty WakeGroupReq{} writing a WAL op
	// so callers/tests that use an empty WakeGroup to advance lastAppliedNowMS
	// continue to work.
	if req.Pointer != nil || req.GroupScope != ([16]byte{}) {
		if p.liveParkedPtrs.Load() == 0 {
			return nil
		}
		if req.Pointer != nil {
			st := &p.stripes[req.Pointer.StripeIndex()]
			st.mu.Lock()
			_, d, ok := st.store.LookupByPointer(*req.Pointer)
			parked := ok && d.HasFlag(desc.FlagParked)
			st.mu.Unlock()
			if !parked {
				return nil
			}
		}
	}
	op := WALOp{
		Kind:    OpWakeGroup,
		NowMS:   p.ClampedNowMS(),
		ScopeID: req.GroupScope,
	}
	if req.Pointer != nil {
		op.HasWakePointer = true
		op.WakePointer = *req.Pointer
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	return out.err
}

// DefaultMaxUnparkExpiredBatch caps the number of conditional OpWakeGroup ops
// packed into a single replicated WAL envelope during expired-park sweeps.
const DefaultMaxUnparkExpiredBatch = 512

// ParkExpiryMetrics reports lock-free per-partition park expiry observability.
type ParkExpiryMetrics struct {
	ParkedPointers       int64
	OldestOverdueMS      int64
	ParkExpiredTotal     uint64
	ParkExpirySuperseded uint64
	ParkExpiryLagSumMS   uint64
	ParkExpiryLagCount   uint64
	ParkExpiryLagMaxMS   int64
}

// ParkedPointerCount returns the current number of parked pointers in O(1)
// without acquiring any lock.
func (p *Partition) ParkedPointerCount() int64 {
	if p == nil || p.closedAtomic.Load() {
		return 0
	}
	return p.liveParkedPtrs.Load()
}

// HasExpiredLeases reports in O(1) time whether at least one provisional
// reservation or confirmed lease has LeaseExpiresAtMS <= nowMS.
func (p *Partition) HasExpiredLeases(nowMS int64) bool {
	if p == nil || p.closedAtomic.Load() {
		return false
	}
	return p.prov.HasExpired(nowMS) || p.inProg.HasExpired(nowMS)
}

// OldestExpiredLeaseAgesMS reports how long the oldest reservation and
// confirmed lease have waited for expiry processing.  use the same clock
// floor as Scavenge so a clock adjustment cannot hide overdue work.
func (p *Partition) OldestExpiredLeaseAgesMS(nowMS int64) (provisional, confirmed int64) {
	if p == nil || p.closedAtomic.Load() {
		return 0, 0
	}
	nowMS = max(nowMS, p.lastAppliedNowMSAtomic.Load())
	provisional, _ = p.prov.oldestExpiredAgeMS(nowMS)
	confirmed, _ = p.inProg.oldestExpiredAgeMS(nowMS)
	return provisional, confirmed
}

// ScavengeBudgetExhaustions counts full passes that left expired leases
// outside the budget.  a pass can leave work in both heaps.
func (p *Partition) ScavengeBudgetExhaustions() (provisional, confirmed uint64) {
	return p.provisionalBudgetExhausted.Load(), p.confirmedBudgetExhausted.Load()
}

// HasExpiredParks reports in lock-free O(1) time whether at least one parked
// pointer has WakeAtMS <= nowMS.
func (p *Partition) HasExpiredParks(nowMS int64) bool {
	if p == nil || p.closedAtomic.Load() {
		return false
	}
	return p.liveParkedPtrs.Load() > 0 && p.earliestParkWakeMS.Load() <= nowMS
}

// OldestOverdueParkMS returns max(0, nowMS - earliestWakeAtMS) in lock-free O(1)
// time, or 0 when no parked pointers are overdue.
func (p *Partition) OldestOverdueParkMS(nowMS int64) int64 {
	if p == nil || p.closedAtomic.Load() {
		return 0
	}
	if p.liveParkedPtrs.Load() <= 0 {
		return 0
	}
	earliest := p.earliestParkWakeMS.Load()
	if earliest == math.MaxInt64 || nowMS <= earliest {
		return 0
	}
	return nowMS - earliest
}

// ParkExpiryMetrics returns a lock-free snapshot of park-expiry gauges and
// counters evaluated at nowMS.
func (p *Partition) ParkExpiryMetrics(nowMS int64) ParkExpiryMetrics {
	if p == nil || p.closedAtomic.Load() {
		return ParkExpiryMetrics{}
	}
	return ParkExpiryMetrics{
		ParkedPointers:       p.liveParkedPtrs.Load(),
		OldestOverdueMS:      p.OldestOverdueParkMS(nowMS),
		ParkExpiredTotal:     p.parkExpiredTotal.Load(),
		ParkExpirySuperseded: p.parkExpirySupersededTotal.Load(),
		ParkExpiryLagSumMS:   p.parkExpiryLagSumMS.Load(),
		ParkExpiryLagCount:   p.parkExpiryLagCount.Load(),
		ParkExpiryLagMaxMS:   p.parkExpiryLagMaxMS.Load(),
	}
}

// ParkedPointersSnapshot returns a copy of all currently parked pointers and
// their wakeup deadlines in O(parked) time without scanning descriptor stripes.
func (p *Partition) ParkedPointersSnapshot() []ParkedPointerInfo {
	if p == nil || p.closedAtomic.Load() || p.liveParkedPtrs.Load() == 0 {
		return nil
	}
	p.commitMu.Lock()
	snap := p.parked.Snapshot()
	p.commitMu.Unlock()
	return snap
}

func (p *Partition) recordParkExpiryLagAtomics(lagMS int64) int64 {
	if lagMS < 0 {
		lagMS = 0
	}
	p.parkExpiryLagSumMS.Add(uint64(lagMS))
	p.parkExpiryLagCount.Add(1)
	for {
		cur := p.parkExpiryLagMaxMS.Load()
		if lagMS <= cur || p.parkExpiryLagMaxMS.CompareAndSwap(cur, lagMS) {
			break
		}
	}
	return lagMS
}

// UnparkExpiredResult summarizes one bounded UnparkExpiredLimitStats sweep.
type UnparkExpiredResult struct {
	Staged   int  // number of conditional OpWakeGroup WAL ops submitted
	Unparked int  // number of pointers whose FlagParked was actually cleared
	HasMore  bool // true if additional expired parks remain
}

// UnparkExpired stages conditional pointer-scoped OpWakeGroup WAL records for
// every parked pointer whose WakeAtMS <= nowMS.
func (p *Partition) UnparkExpired(ctx context.Context, nowMS int64) (int, error) {
	res, err := p.UnparkExpiredLimitStats(ctx, nowMS, 0)
	return res.Unparked, err
}

// UnparkExpiredLimit stages conditional pointer-scoped OpWakeGroup WAL records
// for up to maxPointers earliest parked pointers whose WakeAtMS <= nowMS.
func (p *Partition) UnparkExpiredLimit(ctx context.Context, nowMS int64, maxPointers int) (int, bool, error) {
	res, err := p.UnparkExpiredLimitStats(ctx, nowMS, maxPointers)
	return res.Unparked, res.HasMore, err
}

// UnparkExpiredLimitStats stages conditional pointer-scoped OpWakeGroup WAL
// records for up to maxPointers earliest parked pointers whose WakeAtMS <= nowMS
// (all expired pointers when maxPointers <= 0), chunked into envelopes of at
// most DefaultMaxUnparkExpiredBatch ops.
//
// Collection is strictly non-destructive: expired entries remain in the heap
// until the replicated WAL op applies via clearParkedLocked, so timeout,
// cancellation, or ownership change never strands an expired park.
func (p *Partition) UnparkExpiredLimitStats(ctx context.Context, nowMS int64, maxPointers int) (UnparkExpiredResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if p.closedAtomic.Load() {
		return UnparkExpiredResult{}, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return UnparkExpiredResult{}, ErrNotPrimary
	}
	if nowMS <= 0 {
		nowMS = p.ClampedNowMS()
	}
	if err := ctx.Err(); err != nil {
		return UnparkExpiredResult{HasMore: p.HasExpiredParks(nowMS)}, err
	}
	if !p.HasExpiredParks(nowMS) {
		return UnparkExpiredResult{}, nil
	}

	p.commitMu.Lock()
	if p.closed {
		p.commitMu.Unlock()
		return UnparkExpiredResult{}, queue.ErrClosed
	}
	expired, hasMore := p.parked.CollectExpired(nowMS, maxPointers)
	p.commitMu.Unlock()
	if len(expired) == 0 {
		return UnparkExpiredResult{}, nil
	}

	var res UnparkExpiredResult
	res.HasMore = hasMore
	ops := make([]WALOp, 0, min(len(expired), DefaultMaxUnparkExpiredBatch))
	for start := 0; start < len(expired); start += DefaultMaxUnparkExpiredBatch {
		if p.closedAtomic.Load() {
			res.HasMore = true
			return res, queue.ErrClosed
		}
		if p.Role() != RolePrimary {
			res.HasMore = true
			return res, ErrNotPrimary
		}
		if err := ctx.Err(); err != nil {
			res.HasMore = true
			return res, err
		}
		end := min(start+DefaultMaxUnparkExpiredBatch, len(expired))
		ops = ops[:0]
		for _, ptr := range expired[start:end] {
			ops = append(ops, WALOp{
				Kind:                OpWakeGroup,
				NowMS:               nowMS,
				ScopeID:             ptr.Scope.L4,
				HasWakePointer:      true,
				WakePointer:         ptr,
				ConditionalOnExpiry: true,
			})
		}
		res.Staged += len(ops)
		out, err := p.submitPrimaryOps(ctx, ops)
		if err != nil {
			res.HasMore = true
			return res, err
		}
		if out != nil {
			res.Unparked += out.unparkedCount
			if out.err != nil {
				res.HasMore = hasMore || end < len(expired) || p.HasExpiredParks(nowMS)
				return res, out.err
			}
		}
	}
	if !res.HasMore && p.HasExpiredParks(nowMS) {
		res.HasMore = true
	}
	return res, nil
}

// releaseExpiredProvisionals updates pointer counts and wakes readers.
// reservations have no WAL records to trigger these updates on apply.
func (p *Partition) releaseExpiredProvisionals(nowMS int64, limit int) int {
	expProv := p.prov.PopExpired(nowMS, limit)
	var notifications []readyNotification
	for _, pe := range expProv {
		st := &p.stripes[pe.Pointer.StripeIndex()]
		st.mu.Lock()
		if h, d, ok := st.store.LookupByPointer(pe.Pointer); ok {
			if d.ProvisionalCount() > 0 {
				_, _ = st.store.SubProvisional(h, 1)
			}
			if !pe.IsCold {
				_, _ = st.store.UpdateByID(h, pe.ItemKey, func(it *desc.HotItem) {
					if it.ProvisionalExpiries < math.MaxUint8 {
						it.ProvisionalExpiries++
					}
				})
			}
			if p.sink != nil {
				p.recordPointerReadyNotificationLocked(st, h, d, pe.Pointer, &notifications)
			}
			p.maybeReleaseEmptyPointerLocked(st, h, d)
		}
		st.mu.Unlock()
		p.telemetry.recordScavengeDeath(nowMS, pe.Pointer, pe.ClientID, true)
	}
	p.dispatchReadyNotifications(notifications)
	return len(expProv)
}

// Scavenge shares MaxItems between expired reservations and confirmed leases.
// either class can use the other class's unused slots.
func (p *Partition) Scavenge(ctx context.Context, req queue.ScavengeReq) (queue.ScavengeResp, error) {
	if p.closedAtomic.Load() {
		return queue.ScavengeResp{}, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return queue.ScavengeResp{}, ErrNotPrimary
	}
	maxItems := req.MaxItems
	if maxItems <= 0 {
		maxItems = 256
	}
	nowMS := p.ClampedNowMS()

	provLimit := maxItems
	if p.inProg.HasExpired(nowMS) {
		provLimit = maxItems / 2
		if maxItems == 1 && p.prov.HasExpired(nowMS) && p.scavengeSingleTurn.Add(1)%2 == 0 {
			provLimit = 1
		}
	}
	released := p.releaseExpiredProvisionals(nowMS, provLimit)
	expired, moreConfirmed := p.inProg.DetectExpired(nowMS, maxItems-released)
	if spare := maxItems - released - len(expired); spare > 0 && released == provLimit {
		released += p.releaseExpiredProvisionals(nowMS, spare)
	}
	if moreConfirmed {
		p.confirmedBudgetExhausted.Add(1)
	}
	if released+len(expired) == maxItems && p.prov.HasExpired(nowMS) {
		p.provisionalBudgetExhausted.Add(1)
	}

	resp := queue.ScavengeResp{Requeued: released, ProvisionalRequeued: released}
	if len(expired) == 0 {
		return resp, nil
	}

	missingSegs := 0
	var missingRowErr error
	ops := make([]WALOp, 0, len(expired))
	for _, ex := range expired {
		isFin := isFinalizeItem(ex.Flags, ex.Pointer, ex.GroupID, ex.ItemKey)
		canceled := !isFin && (p.tracker.isCanceled(ex.ItemKey, ex.GroupID, ex.Pointer.Scope.L4, ex.EnqueueSeq) ||
			p.tracker.isPointerCanceledAt(ex.Pointer, ex.EnqueueSeq))
		dropLimit := !isFin && p.cfg.ScavengeDropLimit > 0 && ex.ScavengeCount+1 >= p.cfg.ScavengeDropLimit

		newAt := addClampedMS(nowMS, req.RequeueDelayMS)
		st := &p.stripes[ex.Pointer.StripeIndex()]
		st.mu.Lock()
		if _, d, ok := st.store.LookupByPointer(ex.Pointer); ok && (d.HasFlag(desc.FlagSequential) || p.tracker.isFIFOAt(ex.Pointer, msToSec(p.lastAppliedNowMSAtomic.Load()))) {
			newAt = ex.AtMS
		}
		st.mu.Unlock()

		op := WALOp{
			Kind:                OpScavenge,
			NowMS:               nowMS,
			Pointer:             ex.Pointer,
			ItemKey:             ex.ItemKey,
			GroupID:             ex.GroupID,
			AtMS:                newAt,
			EnqueueSeq:          ex.EnqueueSeq,
			Flags:               ex.Flags,
			Attempt:             ex.Attempt,
			HasToken:            true,
			Token:               ex.Token,
			ClientID:            ex.ClientID,
			ScavengeCount:       ex.ScavengeCount + 1,
			ProvisionalExpiries: ex.ProvisionalExpiries,
			IsScavenge:          true,
			DropItem:            canceled || dropLimit,
		}

		// Always carry item body for non-drop scavenges regardless of Primary's
		// local hot/cold placement so Followers whose local tier is cold (including
		// Sequential pointers where newAt == ex.AtMS) rewrite cleanly with zero
		// follower cold reads.
		if !op.DropItem {
			body, err := p.readEntryBodyPrimary(ctx, ex)
			if err != nil {
				if errors.Is(err, queue.ErrNotFound) {
					// A18 Fix C: Never silently continue forever stranding
					// inProg=1 across all replicas (which deadlocks FIFO
					// pointers). Re-check live lease status, cancellation, and
					// unfiltered cold index presence:
					//   - If lease was already released concurrently: skip.
					//   - If canceled/pre-deleted/covered by coldstore cancel
					//     watermark: emit OpScavenge(DropItem=true).
					//   - Otherwise (unexpected missing 0x7B row on a live
					//     lease): continue processing healthy leases and fail
					//     closed with ErrMissingColdRow (shard.ErrNeedsCatchup).
					cur, stillLeased := p.inProg.Validate(ex.ItemKey, ex.Token)
					if !stillLeased || cur.LeaseExpiresAtMS > nowMS {
						continue
					}
					if !cur.IsCold {
						if cur.HotHandle != ex.HotHandle {
							body, rerr := p.readEntryBodyPrimary(ctx, cur)
							if rerr == nil {
								op.ItemID = body.ItemID
								op.ConstraintKeys = body.ConstraintKeys
								op.Payload = body.Payload
								op.Flags = body.Flags
								op.Attempt = body.Attempt
								op.HasCarriedPayload = true
								ops = append(ops, op)
								continue
							}
							if !errors.Is(rerr, queue.ErrNotFound) {
								return resp, rerr
							}
						}
						continue
					}
					isFinCur := isFinalizeItem(cur.Flags, cur.Pointer, cur.GroupID, cur.ItemKey)
					canceledNow := !isFinCur && (p.tracker.isCanceled(cur.ItemKey, cur.GroupID, cur.Pointer.Scope.L4, cur.EnqueueSeq) ||
						p.tracker.isPointerCanceledAt(cur.Pointer, cur.EnqueueSeq) ||
						(cur.IsCold && cur.QueueID != 0 && p.cold.IsBulkCanceled(cur.QueueID, cur.EnqueueSeq)))
					if !isFinCur && (canceledNow || cur.RecoveryPreDeleted) {
						op.DropItem = true
						ops = append(ops, op)
						continue
					}
					if cur.IsCold && cur.QueueID != 0 {
						_, present, uerr := p.cold.LookupExactItemUnfiltered(ctx, cur.QueueID, cur.ItemKey, cur.EnqueueSeq)
						if uerr != nil {
							return resp, uerr
						}
						if present {
							// Row exists unfiltered, meaning ResolveExactItem
							// filtered it solely due to a cancel watermark.
							if !isFinCur {
								op.DropItem = true
								ops = append(ops, op)
								continue
							}
						}
					}
					if missingRowErr == nil {
						missingRowErr = fmt.Errorf("%w: partition=%d qid=%d item=%x enqSeq=%d",
							ErrMissingColdRow, p.partID, cur.QueueID, cur.ItemKey, cur.EnqueueSeq)
					}
					continue
				}
				if ex.IsCold && errors.Is(err, ErrColdSegmentMissing) {
					// A7: End the expired lease in-place without a body and
					// leave the cold row unchanged so healthy expired leases
					// scavenge promptly, claims on this replica skip the job,
					// and another replica that has the segment can deliver it.
					op.AtMS = ex.AtMS
					missingSegs++
				} else {
					return resp, err
				}
			} else {
				op.ItemID = body.ItemID
				op.ConstraintKeys = body.ConstraintKeys
				op.Payload = body.Payload
				op.Flags = body.Flags
				op.Attempt = body.Attempt
				op.HasCarriedPayload = true
			}
		}
		ops = append(ops, op)
	}

	if len(ops) == 0 {
		return resp, missingRowErr
	}
	out, err := p.submitPrimaryOps(ctx, ops)
	if err != nil {
		return resp, err
	}
	resp.Requeued += out.scavengeResp.Requeued
	resp.ConfirmedRequeued += out.scavengeResp.ConfirmedRequeued
	resp.DroppedCanceled += out.scavengeResp.DroppedCanceled
	resp.ScavengeDropped += out.scavengeResp.ScavengeDropped
	if missingSegs > 0 {
		log := p.cfg.Logger
		if log == nil {
			log = slog.Default()
		}
		log.Error("queue/engine: expired leases ended for jobs whose payload is gone from this replica",
			"partition_id", p.partID,
			"jobs", missingSegs,
		)
	}
	if out.err != nil {
		return resp, out.err
	}
	return resp, missingRowErr
}

// SetScopePriority configures a replicated priority for a scope or pointer.
func (p *Partition) SetScopePriority(ctx context.Context, req queue.SetScopePriorityReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	op := WALOp{
		Kind:       OpSetScopePriority,
		NowMS:      p.ClampedNowMS(),
		ScopeLevel: req.Level,
		ScopeID:    req.ScopeID,
		Pointer:    req.Pointer,
		Priority:   req.Priority,
		Version:    req.Version,
		Explicit:   req.Explicit,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	return out.err
}

// PauseScope pauses readiness dispatch for (req.Level, req.ScopeID).
func (p *Partition) PauseScope(ctx context.Context, req queue.PauseScopeReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	op := WALOp{
		Kind:       OpPauseScope,
		NowMS:      p.ClampedNowMS(),
		ScopeLevel: req.Level,
		ScopeID:    req.ScopeID,
		Version:    req.Version,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	return out.err
}

// UnpauseScope unpauses readiness dispatch for (req.Level, req.ScopeID).
func (p *Partition) UnpauseScope(ctx context.Context, req queue.PauseScopeReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	op := WALOp{
		Kind:       OpUnpauseScope,
		NowMS:      p.ClampedNowMS(),
		ScopeLevel: req.Level,
		ScopeID:    req.ScopeID,
		Version:    req.Version,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	return out.err
}

// PauseReclaim prevents ElasticArenaBudget's background reclaimLoop from
// spilling hot items to coldstore via TryReclaimBytes until the matching
// ResumeReclaim call. Acquires coldGateMu -> commitMu so any in-flight
// TryReclaimBytes completes before PauseReclaim returns.
func (p *Partition) PauseReclaim() {
	p.coldGateMu.Lock()
	p.commitMu.Lock()
	p.reclaimPauseDepth++
	p.commitMu.Unlock()
	p.coldGateMu.Unlock()
}

// ResumeReclaim releases one PauseReclaim hold.
func (p *Partition) ResumeReclaim() {
	p.commitMu.Lock()
	if p.reclaimPauseDepth > 0 {
		p.reclaimPauseDepth--
	}
	p.commitMu.Unlock()
}

// TryReclaimBytes implements ArenaEvictor by spilling highest-AtMS hot tail
// items into coldstore and freeing their Arena handles. Invoked strictly off
// ElasticArenaBudget.mu and Arena.mu. Holds QueueColdGate -> QueueCommit so
// spills cannot race with concurrent Apply, Claim, or Checkpoint, and writes
// to coldstore before freeing handles so storage errors never lose items.
func (p *Partition) TryReclaimBytes(targetBytes int64) int64 {
	if targetBytes <= 0 {
		return 0
	}
	p.coldGateMu.Lock()
	defer p.coldGateMu.Unlock()

	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	if p.closed || p.reclaimPauseDepth > 0 || p.cold == nil || p.cold.IsFrozen() {
		return 0
	}
	appliedSeq := uint64(p.appliedSeq)
	walSeq := p.lastAppliedWALSeq
	if walSeq == 0 {
		walSeq = appliedSeq
	}

	var freed int64
	ctx := context.Background()
	for i := range p.stripes {
		if freed >= targetBytes {
			break
		}
		st := &p.stripes[i]
		type spillCandidate struct {
			qid  uint64
			item desc.HotItem
			raw  []byte
		}
		var batch []spillCandidate

		st.mu.Lock()
		projected := freed
		for qid := range st.liveQIDs {
			if projected >= targetBytes {
				break
			}
			h, d, ok := st.store.LookupByID(qid)
			if !ok || d.HotLen() == 0 || d.ProvisionalCount() > 0 {
				continue
			}
			p.beginTierTransitionLocked()
			popped, _ := p.popEvictableTailLocked(st, h, 8, appliedSeq, 0, queue.ItemKey{}, false, nil)
			for _, hi := range popped {
				raw, exists := p.arena.BytesCopy(ArenaHandle(hi.PayloadRef))
				if !exists {
					continue
				}
				p.addTransitioningKey(hi.ItemKey)
				batch = append(batch, spillCandidate{qid: qid, item: hi, raw: raw})
				projected += int64(len(raw))
			}
			p.endTierTransitionLocked()
		}
		st.mu.Unlock()

		func() {
			nextClear := 0
			defer func() {
				for idx := nextClear; idx < len(batch); idx++ {
					p.clearTransitioningKey(batch[idx].item.ItemKey)
				}
			}()
			for idx, c := range batch {
				body, derr := decodeItemBody(c.raw)
				if derr != nil {
					st.mu.Lock()
					if h, _, ok := st.store.LookupByID(c.qid); ok {
						_ = p.pushHotLocked(st, h, c.item)
					}
					st.mu.Unlock()
					p.clearTransitioningKey(c.item.ItemKey)
					nextClear = idx + 1
					continue
				}
				if _, serr := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
					QueueID:    c.qid,
					AtMS:       c.item.AtMS,
					ItemKey:    c.item.ItemKey,
					EnqueueSeq: c.item.EnqueueSeq,
					MutSeq:     c.item.LastMutSeq,
					WALSeq:     walSeq,
					Attempt:    uint16(min(body.Attempt, math.MaxUint16)),
					Flags:      body.Flags,
					EncodedLen: uint32(len(c.raw)),
					GroupID:    body.GroupID,
					Payload:    c.raw,
				}); serr != nil {
					// Restore item back to hot on storage error without leaking ArenaHandle.
					st.mu.Lock()
					if h, _, ok := st.store.LookupByID(c.qid); ok {
						_ = p.pushHotLocked(st, h, c.item)
					}
					st.mu.Unlock()
					p.clearTransitioningKey(c.item.ItemKey)
					nextClear = idx + 1
					continue
				}

				st.coldRewriteGen.Add(1)
				st.mu.Lock()
				if h, d, ok := st.store.LookupByID(c.qid); ok {
					coldCount := d.ColdCount() + 1
					coldMin, coldHeadSeq, hasCold := st.store.ColdMeta(h)
					coldMin, coldHeadSeq = updateColdMin(coldMin, coldHeadSeq, hasCold, c.item.AtMS, c.item.EnqueueSeq)
					_ = p.setColdStateLocked(st, h, d, coldCount, coldMin, coldHeadSeq)
				}
				st.mu.Unlock()
				p.clearTransitioningKey(c.item.ItemKey)
				nextClear = idx + 1

				if p.arena.Free(ArenaHandle(c.item.PayloadRef)) {
					freed += int64(len(c.raw))
				}
				p.itemPtrHint.Delete(c.item.ItemKey)
				p.markDirtyCheckpointLocked()
			}
		}()
	}
	return freed
}
