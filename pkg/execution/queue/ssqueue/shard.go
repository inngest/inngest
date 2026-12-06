package ssqueue

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"iter"
	"math/rand/v2"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/queue"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
)

// InspectOptions configures Shard.Inspect.
type InspectOptions struct {
	TopN          int
	FilterAccount *uuid.UUID
	GroupScope    *uuid.UUID
}

// InspectSnapshot aggregates first-class statestore queue observability for
// debugapi, telemetry, and tests.
type InspectSnapshot struct {
	Stats        stqueue.QueueStats
	Telemetry    stqueue.TopKSnapshot
	ClientDeaths stqueue.ClientDeathSnapshot
	GroupSketch  *stqueue.GroupSketchesSnapshot
}

// Shard implements queue.QueueShard, queue.QueueScanner,
// queue.QueueScannerRoleProvider, and queue.CapacityReleaseNotifier over a
// statestore QueueClient and KVBackend.
//
// Shard is a thin, stateless adapter with zero per-item Go heap maps: all item,
// lease, pointer, and idempotency state lives authoritatively in QueueClient
// (with LeaseToken, Slot, and ExpiresAtMS packed inside LeaseID).
type Shard struct {
	queue.ShadowNoop

	opts    options
	qopts   *queue.QueueOptions
	clock   sys.Clock
	client  QueueClient
	local   *LocalBackend // non-nil for NewEmbedded
	kv      KVBackend
	ownsKV  bool
	ownsCli bool
	ownerID  [16]byte
	claimSeq atomic.Uint64

	ewmaMu sync.RWMutex
	ewma   map[uuid.UUID]int64
}

var (
	_ queue.QueueShard               = (*Shard)(nil)
	_ queue.QueueScanner             = (*Shard)(nil)
	_ queue.QueueScannerRoleProvider = (*Shard)(nil)
	_ queue.CapacityReleaseNotifier  = (*Shard)(nil)
)

// NewEmbedded creates a self-contained ssqueue.Shard.
//
// Pass dir == "" for a zero-disk in-memory shard ideal for unit tests.
// Pass a directory path for a durable shard backed by WAL + coldqueue +
// file-backed KV state that recovers cleanly across restarts.
func NewEmbedded(dir string, opts ...Option) (*Shard, error) {
	o := applyOptions(opts)

	var kv KVBackend
	ownsKV := false
	if o.kv != nil {
		kv = o.kv
	} else if dir == "" {
		kv = NewMemKV(o.clock)
		ownsKV = true
	} else {
		var err error
		kv, err = OpenFileMemKV(filepath.Join(dir, "kv"), o.clock)
		if err != nil {
			return nil, err
		}
		ownsKV = true
	}

	lb, err := newLocalBackendWithOptions(context.Background(), dir, o)
	if err != nil {
		if ownsKV {
			_ = kv.Close()
		}
		return nil, err
	}

	s := newShard(lb, kv, o)
	s.local = lb
	s.ownsCli = true
	s.ownsKV = ownsKV
	return s, nil
}

// NewCluster creates an ssqueue.Shard over a replicated Stage 5 QueueClient
// and KVBackend.
func NewCluster(qClient QueueClient, kvBackend KVBackend, opts ...Option) (*Shard, error) {
	if qClient == nil {
		return nil, fmt.Errorf("ssqueue: queue client is required")
	}
	o := applyOptions(opts)
	kv := kvBackend
	ownsKV := false
	if kv == nil {
		if o.kv != nil {
			kv = o.kv
		} else {
			kv = NewMemKV(o.clock)
			ownsKV = true
		}
	}
	s := newShard(qClient, kv, o)
	s.ownsKV = ownsKV
	return s, nil
}

func newShard(qClient QueueClient, kv KVBackend, o options) *Shard {
	var ownerID [16]byte
	_, _ = crand.Read(ownerID[:])
	return &Shard{
		opts:    o,
		qopts:   queue.NewQueueOptions(o.queueOpts...),
		clock:   o.clock,
		client:  qClient,
		kv:      kv,
		ownerID: ownerID,
		ewma:    make(map[uuid.UUID]int64),
	}
}

// Close shuts down background maintenance loops and releases owned storage
// resources.
func (s *Shard) Close() error {
	var firstErr error
	if s.ownsCli && s.client != nil {
		if err := s.client.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.ownsKV && s.kv != nil {
		if err := s.kv.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Name implements queue.QueueShard.
func (s *Shard) Name() string { return s.opts.name }

// Kind implements queue.QueueShard.
func (s *Shard) Kind() enums.QueueShardKind { return KindQueueShard }

// ShardAssignmentConfig implements queue.QueueShard.
func (s *Shard) ShardAssignmentConfig() queue.ShardAssignmentConfig {
	return s.opts.shardAssignmentConfig
}

// Client returns the underlying QueueClient.
func (s *Shard) Client() QueueClient { return s.client }

// LocalBackend returns the embedded LocalBackend when created via NewEmbedded,
// or nil for cluster shards.
func (s *Shard) LocalBackend() *LocalBackend { return s.local }

// SetScopePriority updates the out-of-band scheduling weight for a scope or
// pointer without altering routing.
func (s *Shard) SetScopePriority(ctx context.Context, req SetScopePriorityReq) error {
	stReq, err := req.toStoreReq()
	if err != nil {
		return err
	}
	return s.client.SetScopePriority(ctx, stReq)
}

// PauseScope pauses dispatch for all pointers under (req.Level, req.ScopeID)
// via the replicated scope control table.
func (s *Shard) PauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	return s.client.PauseScope(ctx, req)
}

// UnpauseScope resumes dispatch for pointers under (req.Level, req.ScopeID).
func (s *Shard) UnpauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	return s.client.UnpauseScope(ctx, req)
}

// IsScopePaused reports whether (level, scopeID) is currently paused.
func (s *Shard) IsScopePaused(level uint8, scopeID [16]byte) bool {
	return s.client.IsScopePaused(level, scopeID)
}

// PauseFunction pauses dispatch for all pointers belonging to scope.FunctionID.
func (s *Shard) PauseFunction(ctx context.Context, scope queue.Scope) error {
	if scope.FunctionID == uuid.Nil {
		return stqueue.ErrInvalidArg
	}
	return s.client.PauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: scope.FunctionID,
	})
}

// ScopeStats returns exact per-scope queue counts across Hot, L0, Cold, and InProg.
func (s *Shard) ScopeStats(scope stqueue.ScopePath, level uint8) stqueue.ScopeStatsResp {
	return s.client.ScopeStats(scope, level)
}

// PeekPointer non-destructively reads queued items for a single PointerKey
// across Hot, L0, and Cold tiers.
func (s *Shard) PeekPointer(ctx context.Context, req stqueue.PeekPointerReq) ([]stqueue.StoredItem, error) {
	return s.client.PeekPointer(ctx, req)
}

// bucketInfoForItem computes the key-queue PointerKey, un-modulo'd raw key
// hash (before WithBucketCountFunc applies % N, so group/per-bucket cardinality
// and heavy-hitter sketches observe true distinct raw keys), optional
// KeySample, and configured bucket count (0 when unbounded) for item.
func (s *Shard) bucketInfoForItem(ctx context.Context, item queue.QueueItem) (ptr stqueue.PointerKey, rawKeyHash uint64, keySample []byte, configuredBuckets uint32) {
	bk := DefaultBucketKeyForItem(item)
	rawKeyHash = bk.KeyHash
	if s.opts.bucketCountFn != nil && bk.KeyHash != 0 {
		if n := s.opts.bucketCountFn(ctx, bk.Scope, item); n > 0 {
			configuredBuckets = n
			bk.KeyHash = bk.KeyHash % uint64(n)
			bk.BucketID = mixBucketCount(bk.BucketID, n)
		}
	}
	if s.opts.bucketFn != nil {
		beforeFnKeyHash := bk.KeyHash
		bk = s.opts.bucketFn(ctx, item, bk)
		if bk.KeyHash != beforeFnKeyHash {
			if bk.KeyHash != 0 {
				rawKeyHash = bk.KeyHash
			} else if len(bk.KeySample) > 0 {
				rawKeyHash = xxhash.Sum64(bk.KeySample)
			} else {
				rawKeyHash = 0
			}
		}
	}
	return bk.PointerKey(), rawKeyHash, bk.KeySample, configuredBuckets
}

// pointerKeyForItem computes the key-queue PointerKey and KeySample for item,
// applying WithBucketCountFunc (for tenant-tier bucket folding) and
// WithBucketFunc (for custom overrides) when configured.
func (s *Shard) pointerKeyForItem(ctx context.Context, item queue.QueueItem) (stqueue.PointerKey, []byte) {
	ptr, _, keySample, _ := s.bucketInfoForItem(ctx, item)
	return ptr, keySample
}

func (s *Shard) groupScopeForItem(ctx context.Context, item queue.QueueItem) [16]byte {
	if s.opts.bucketFn != nil {
		ptr, _ := s.pointerKeyForItem(ctx, item)
		return ptr.Scope.L4
	}
	return ScopePathForItem(item).L4
}

// CancelItem cancels a single queued or in-progress item by its stored job ID
// across Hot, L0, Cold, and InProg tiers.
func (s *Shard) CancelItem(ctx context.Context, itemID string) error {
	err := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash: ItemIDHash(itemID),
		Delete:     true,
	})
	if err != nil && !errors.Is(err, stqueue.ErrNotFound) {
		return err
	}
	return nil
}

// CancelGroup cancels all live items belonging to runID and installs a lazy
// tombstone for cold skipping.
func (s *Shard) CancelGroup(ctx context.Context, runID ulid.ULID) error {
	return s.client.CancelGroup(ctx, stqueue.CancelGroupReq{GroupID: runID})
}

// BulkCancel cancels all items under fnID whose RunID ULID timestamp falls in
// [startAt, endAt] inclusive.
func (s *Shard) BulkCancel(ctx context.Context, fnID uuid.UUID, startAt, endAt time.Time) error {
	return s.client.BulkCancel(ctx, stqueue.BulkCancelReq{
		GroupScope: fnID,
		StartMS:    startAt.UnixMilli(),
		EndMS:      endAt.UnixMilli(),
	})
}

// PromoteDue immediately promotes due timer-wheel items on embedded shards.
func (s *Shard) PromoteDue(ctx context.Context) (int, error) {
	if s.local == nil {
		return 0, nil
	}
	return s.local.PromoteDue(ctx)
}

// UnparkExpired immediately unparks expired pointers on embedded shards.
func (s *Shard) UnparkExpired(ctx context.Context) (int, error) {
	if s.local == nil {
		return 0, nil
	}
	return s.local.UnparkExpired(ctx)
}

// FlushAndCheckpoint flushes WAL commits and writes a 0x13 checkpoint on
// durable embedded shards.
func (s *Shard) FlushAndCheckpoint(ctx context.Context) (uint64, error) {
	if s.local == nil {
		return 0, nil
	}
	return s.local.FlushAndCheckpoint(ctx)
}

// Inspect returns a snapshot of QueueStats, TelemetrySnapshot,
// ClientDeathStats, and optional GroupSketches for debugging and debugapi.
func (s *Shard) Inspect(_ context.Context, opts InspectOptions) InspectSnapshot {
	topOpts := stqueue.TopKOptions{TopN: opts.TopN}
	if opts.FilterAccount != nil {
		a := [16]byte(*opts.FilterAccount)
		topOpts.FilterAccount = &a
	}
	snap := InspectSnapshot{
		Stats:        s.client.Stats(),
		Telemetry:    s.client.TelemetrySnapshot(s.clock.NowMS(), topOpts),
		ClientDeaths: s.client.ClientDeathStats(),
	}
	if opts.GroupScope != nil {
		if gs, ok := s.client.GroupSketches(*opts.GroupScope); ok {
			snap.GroupSketch = &gs
		}
	}
	return snap
}

// -----------------------------------------------------------------------------
// Core ShardOperations
// -----------------------------------------------------------------------------

func (s *Shard) EnqueueItem(ctx context.Context, i queue.QueueItem, at time.Time, opts queue.EnqueueOpts) (queue.QueueItem, error) {
	singleton := i.Data.Singleton
	if opts.SingletonMigrationKey != "" {
		if !opts.PassthroughJobId || opts.NormalizeFromBacklogID != "" {
			return i, fmt.Errorf("singleton migration requires a preserved job ID and no normalization")
		}
		singleton = &queue.Singleton{Key: opts.SingletonMigrationKey}
	}

	now := s.clock.Now()
	if len(i.ID) == 0 {
		i.SetID(ctx, ulid.MustNew(ulid.Timestamp(now), crand.Reader).String())
	} else if !opts.PassthroughJobId {
		i.SetID(ctx, i.ID)
	}

	scheduleAtMS := i.AtMS
	if !at.IsZero() {
		scheduleAtMS = at.UnixMilli()
	}
	if i.WallTimeMS == 0 {
		if !at.IsZero() {
			i.WallTimeMS = at.UnixMilli()
		} else {
			i.WallTimeMS = now.UnixMilli()
		}
	}
	if !at.IsZero() && at.Before(now) {
		i.WallTimeMS = now.UnixMilli()
	}
	i.AtMS = scheduleAtMS
	if i.EnqueuedAt == 0 {
		i.EnqueuedAt = now.UnixMilli()
	}
	idCopy := i.ID
	i.Data.JobID = &idCopy
	if i.GenerationID == 0 {
		i.GenerationID = 1
	}
	if opts.IdempotencyPeriod != nil {
		i.IdempotencyPeriod = opts.IdempotencyPeriod
	}

	// Acquire singleton lock if requested.
	var acquiredSingleton bool
	if singleton != nil && singleton.Key != "" {
		var err error
		acquiredSingleton, err = s.acquireSingleton(ctx, singleton.Key, i.Data.Identifier.RunID)
		if err != nil {
			return i, err
		}
	}

	payload, err := EncodeQueueItem(i)
	if err != nil {
		if acquiredSingleton {
			s.rollbackSingleton(ctx, singleton.Key, i.Data.Identifier.RunID)
		}
		return i, err
	}

	ptr, rawKeyHash, keySample, _ := s.bucketInfoForItem(ctx, i)
	var prioHint uint16
	if s.opts.priorityWeightFn != nil {
		prioHint = s.opts.priorityWeightFn(ctx, i)
	}
	sequential := false
	if s.opts.sequentialFn != nil {
		sequential = s.opts.sequentialFn(i)
	}
	var attempt uint32
	if i.Data.Attempt > 0 {
		attempt = uint32(i.Data.Attempt)
	}

	enqReq := stqueue.EnqueueReq{
		Pointer:        ptr,
		ItemID:         []byte(i.ID),
		GroupID:        GroupIDForItem(i),
		AtMS:           scheduleAtMS,
		Attempt:        attempt,
		Sequential:     sequential,
		ConstraintKeys: EncodeConstraintKeys(i),
		Payload:        payload,
		RawKeyHash:     rawKeyHash,
		KeySample:      keySample,
	}
	if prioHint > 0 {
		enqReq.PriorityHint = prioHint
		enqReq.PriorityScopeLevel = stqueue.ScopeLevelL4
	}

	resp, err := s.client.Enqueue(ctx, enqReq)
	if err != nil {
		if acquiredSingleton {
			s.rollbackSingleton(ctx, singleton.Key, i.Data.Identifier.RunID)
		}
		if errors.Is(err, stqueue.ErrDuplicateItem) {
			var zero [16]byte
			if resp.ExistingGroupID != zero {
				runID := ulid.ULID(resp.ExistingGroupID)
				return i, queue.QueueItemExists(i.ID, &runID)
			}
			return i, queue.QueueItemExists(i.ID, nil)
		}
		if errors.Is(err, stqueue.ErrIdempotentDuplicate) {
			return i, queue.QueueItemExists(i.ID, nil)
		}
		return i, err
	}

	return i, nil
}

func (s *Shard) SetEarliestPeekTime(_ context.Context, item queue.QueueItem, at time.Time) (time.Time, error) {
	if item.EarliestPeekTime > 0 {
		return time.UnixMilli(item.EarliestPeekTime), nil
	}
	return at, nil
}

func (s *Shard) Lease(ctx context.Context, item queue.QueueItem, leaseDuration time.Duration, now time.Time, _ ...queue.LeaseOptionFn) (*ulid.ULID, error) {
	if now.IsZero() {
		now = s.clock.Now()
	}
	if leaseDuration <= 0 {
		leaseDuration = s.opts.leaseTTL
	}

	targetHash := ItemIDHash(item.ID)
	stored, err := s.client.GetItem(ctx, targetHash)
	if err != nil {
		if errors.Is(err, stqueue.ErrNotFound) {
			return nil, queue.ErrQueueItemNotFound
		}
		return nil, err
	}
	if stored.InProgress {
		return nil, queue.ErrQueueItemAlreadyLeased
	}
	ptr := stored.Pointer

	// Claim batches on ptr until targetHash is matched, keeping bystanders
	// temporarily leased so subsequent iterations advance past them, then
	// always returning all bystanders without parking.
	lookaheadMS := int64(0)
	atMS := stored.AtMS
	if atMS == 0 {
		atMS = item.AtMS
	}
	if atMS > s.clock.NowMS() {
		lookaheadMS = atMS - s.clock.NowMS() + 1000
	}

	var matched *stqueue.ClaimedItem
	var bystanders []stqueue.AckLeaseReq
	defer func() {
		if len(bystanders) > 0 {
			s.unclaimItemsBestEffort(context.WithoutCancel(ctx), ptr, bystanders, 0, 0)
		}
	}()

	provTTLMS := s.opts.provisionalLeaseTTL.Milliseconds()
	if provTTLMS <= 0 {
		provTTLMS = leaseDuration.Milliseconds()
	}

	const (
		leaseScanBatch = 32
		leaseScanCap   = int(queue.AbsoluteQueuePeekMax)
	)
	for scanned := 0; scanned < leaseScanCap && matched == nil; {
		resp, err := s.client.ClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    leaseScanBatch,
			LookaheadMS: lookaheadMS,
			LeaseTTLMS:  provTTLMS,
			Provisional: true,
			OwnerID:     s.ownerID,
			ClientID:    s.opts.ClientID(),
		})
		if err != nil {
			return nil, err
		}
		if len(resp.Items) == 0 || resp.Parked {
			break
		}
		scanned += len(resp.Items)
		for idx := range resp.Items {
			ci := &resp.Items[idx]
			if ci.ItemIDHash == targetHash && matched == nil {
				cp := *ci
				matched = &cp
			} else {
				bystanders = append(bystanders, stqueue.AckLeaseReq{
					ItemIDHash: ci.ItemIDHash,
					LeaseToken: ci.LeaseToken,
					ClientID:   s.opts.ClientID(),
				})
			}
		}
	}

	if matched == nil {
		return nil, queue.ErrQueueItemNotFound
	}

	if err := s.client.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: matched.ItemIDHash,
		LeaseToken: matched.LeaseToken,
		LeaseTTLMS: leaseDuration.Milliseconds(),
		ClientID:   s.opts.ClientID(),
	}); err != nil {
		if errors.Is(err, stqueue.ErrInvalidLease) {
			return nil, queue.ErrQueueItemAlreadyLeased
		}
		if errors.Is(err, stqueue.ErrNotFound) || errors.Is(err, stqueue.ErrCanceled) {
			return nil, queue.ErrQueueItemNotFound
		}
		return nil, err
	}

	confirmedExpiryMS := s.clock.NowMS() + leaseDuration.Milliseconds()
	leaseID := EncodeLeaseID(confirmedExpiryMS, ptr.Slot(), matched.LeaseToken)
	return &leaseID, nil
}

// unclaimItemsBestEffort returns leased items to ptr (and optionally parks ptr).
// Because batch UnclaimAndPark is atomic and fails with ErrInvalidLease if any
// single item was concurrently canceled or scavenged, this falls back to
// per-item UnclaimAndPark (ignoring individual ErrInvalidLease) followed by
// ParkBucket so healthy sibling leases never leak.
func (s *Shard) unclaimItemsBestEffort(ctx context.Context, ptr stqueue.PointerKey, items []stqueue.AckLeaseReq, parkWakeAtMS, parkTTLMS int64) {
	if len(items) == 0 {
		if parkWakeAtMS > 0 || parkTTLMS > 0 {
			_ = s.client.ParkBucket(ctx, stqueue.ParkBucketReq{
				Pointer:  ptr,
				WakeAtMS: parkWakeAtMS,
				TTLMS:    parkTTLMS,
			})
		}
		return
	}
	err := s.client.UnclaimAndPark(ctx, stqueue.UnclaimAndParkReq{
		Pointer:      ptr,
		Items:        items,
		ParkWakeAtMS: parkWakeAtMS,
		ParkTTLMS:    parkTTLMS,
		ClientID:     s.opts.clientID,
	})
	if !errors.Is(err, stqueue.ErrInvalidLease) {
		return
	}
	for _, item := range items {
		_ = s.client.UnclaimAndPark(ctx, stqueue.UnclaimAndParkReq{
			Pointer:  ptr,
			Items:    []stqueue.AckLeaseReq{item},
			ClientID: s.opts.clientID,
		})
	}
	if parkWakeAtMS > 0 || parkTTLMS > 0 {
		_ = s.client.ParkBucket(ctx, stqueue.ParkBucketReq{
			Pointer:  ptr,
			WakeAtMS: parkWakeAtMS,
			TTLMS:    parkTTLMS,
		})
	}
}

func (o options) ClientID() string {
	return o.clientID
}

func (s *Shard) ExtendLease(ctx context.Context, i queue.QueueItem, leaseID ulid.ULID, duration time.Duration, _ ...queue.ExtendLeaseOptionFn) (*ulid.ULID, error) {
	_, slot, leaseToken := DecodeLeaseID(leaseID)
	if leaseToken == 0 {
		return nil, queue.ErrQueueItemLeaseMismatch
	}
	itemHash := ItemIDHash(i.ID)

	err := s.client.ExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    itemHash,
		LeaseToken:    leaseToken,
		NewLeaseTTLMS: duration.Milliseconds(),
		ClientID:      s.opts.clientID,
	})
	if err != nil {
		if errors.Is(err, stqueue.ErrInvalidLease) {
			return nil, queue.ErrQueueItemLeaseMismatch
		}
		if errors.Is(err, stqueue.ErrCanceled) || errors.Is(err, stqueue.ErrNotFound) {
			return nil, queue.ErrQueueItemNotFound
		}
		return nil, err
	}

	newExpiryMS := s.clock.NowMS() + duration.Milliseconds()
	nextLease := EncodeLeaseID(newExpiryMS, slot, leaseToken)
	return &nextLease, nil
}

func (s *Shard) Requeue(ctx context.Context, i queue.QueueItem, at time.Time, opts ...queue.RequeueOptionFn) error {
	var o queue.RequeueOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	if o.ExpiredCapacityLeasePartition != nil {
		return queue.ErrConditionalRequeueUnsupported
	}

	origLease := i.LeaseID
	i.AtMS = at.UnixMilli()
	i.WallTimeMS = at.UnixMilli()
	i.GenerationID++
	i.LeaseID = nil
	idCopy := i.ID
	i.Data.JobID = &idCopy

	itemHash := ItemIDHash(i.ID)
	if origLease != nil {
		_, _, leaseToken := DecodeLeaseID(*origLease)
		if leaseToken == 0 {
			if o.MatchItemLease {
				return queue.ErrQueueItemLeaseMismatch
			}
			return queue.ErrQueueItemNotFound
		}
		payload, err := EncodeQueueItem(i)
		if err != nil {
			return err
		}
		var att uint32
		if i.Data.Attempt > 0 {
			att = uint32(i.Data.Attempt)
		}
		// Keep NewPointer nil on leased requeue so legacy buckets drain cleanly
		// and preserve sequential mode and per-bucket telemetry.
		err = s.client.Requeue(ctx, stqueue.RequeueReq{
			ItemIDHash:     itemHash,
			LeaseToken:     leaseToken,
			NewAtMS:        at.UnixMilli(),
			NewPointer:     nil,
			Attempt:        &att,
			Payload:        payload,
			ReplacePayload: true,
			ClientID:       s.opts.clientID,
		})
		if err != nil {
			if errors.Is(err, stqueue.ErrInvalidLease) {
				if o.MatchItemLease {
					return queue.ErrQueueItemLeaseMismatch
				}
				return queue.ErrQueueItemNotFound
			}
			return err
		}
		return nil
	}

	// Unleased requeue via pure metadata MutateItemByID across Hot, L0, and Cold.
	// UnleasedOnly ensures an actively leased item is never revoked out from under
	// its lease owner.
	if err := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash:   itemHash,
		GroupScope:   s.groupScopeForItem(ctx, i),
		HasAtMS:      true,
		NewAtMS:      at.UnixMilli(),
		UnleasedOnly: true,
	}); err != nil {
		if errors.Is(err, stqueue.ErrItemLeased) {
			if o.MatchItemLease {
				return queue.ErrQueueItemLeaseMismatch
			}
			return queue.ErrQueueItemAlreadyLeased
		}
		if errors.Is(err, stqueue.ErrNotFound) {
			return queue.ErrQueueItemNotFound
		}
		return err
	}
	return nil
}

func (s *Shard) RequeueByJobID(ctx context.Context, jobID string, at time.Time) error {
	now := s.clock.Now()
	if at.Before(now) {
		at = now
	}

	hashed := queue.HashID(ctx, jobID)
	err := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash:   ItemIDHash(hashed),
		HasAtMS:      true,
		NewAtMS:      at.UnixMilli(),
		UnleasedOnly: true,
	})
	if errors.Is(err, stqueue.ErrNotFound) && jobID != hashed {
		// Also accept an already-hashed / passthrough stored job ID.
		err = s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
			ItemIDHash:   ItemIDHash(jobID),
			HasAtMS:      true,
			NewAtMS:      at.UnixMilli(),
			UnleasedOnly: true,
		})
	}
	if err != nil {
		if errors.Is(err, stqueue.ErrItemLeased) {
			return queue.ErrQueueItemAlreadyLeased
		}
		if errors.Is(err, stqueue.ErrNotFound) {
			return queue.ErrQueueItemNotFound
		}
		return err
	}
	return nil
}

func (s *Shard) ResetAttemptsByJobID(ctx context.Context, scope queue.Scope, jobID string) error {
	var groupScope [16]byte
	if scope.FunctionID != uuid.Nil {
		groupScope = [16]byte(scope.FunctionID)
	}
	err := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash:   ItemIDHash(jobID),
		GroupScope:   groupScope,
		ResetAttempt: true,
	})
	if errors.Is(err, stqueue.ErrNotFound) {
		if hashed := queue.HashID(ctx, jobID); hashed != jobID {
			err = s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
				ItemIDHash:   ItemIDHash(hashed),
				GroupScope:   groupScope,
				ResetAttempt: true,
			})
		}
	}
	if err != nil {
		if errors.Is(err, stqueue.ErrNotFound) {
			return queue.ErrQueueItemNotFound
		}
		return err
	}
	return nil
}

func (s *Shard) Dequeue(ctx context.Context, i queue.QueueItem, opts ...queue.DequeueOptionFn) error {
	var o queue.DequeueOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}

	var leaseToken uint64
	if i.LeaseID != nil {
		if o.MatchItemLease && !i.IsLeased(s.clock.Now()) {
			return queue.ErrQueueItemLeaseMismatch
		}
		_, _, leaseToken = DecodeLeaseID(*i.LeaseID)
		if leaseToken == 0 && o.MatchItemLease {
			return queue.ErrQueueItemLeaseMismatch
		}
	} else if o.MatchItemLease {
		return queue.ErrQueueItemLeaseMismatch
	}

	seenTTLMS := s.idempotencyTTLMSForItem(ctx, i)
	itemHash := ItemIDHash(i.ID)

	if leaseToken != 0 {
		err := s.client.AckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash:       itemHash,
			LeaseToken:       leaseToken,
			ClientID:         s.opts.clientID,
			IdempotencyTTLMS: seenTTLMS,
		})
		if errors.Is(err, stqueue.ErrInvalidLease) {
			if o.MatchItemLease {
				return queue.ErrQueueItemLeaseMismatch
			}
			// Fall back to unleased deletion if the item is still live unleased.
			merr := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
				ItemIDHash:       itemHash,
				GroupScope:       s.groupScopeForItem(ctx, i),
				Delete:           true,
				IdempotencyTTLMS: seenTTLMS,
			})
			if errors.Is(merr, stqueue.ErrNotFound) {
				return queue.ErrQueueItemNotFound
			}
			if merr != nil {
				return merr
			}
		} else if err != nil {
			return err
		}
	} else {
		merr := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
			ItemIDHash:       itemHash,
			GroupScope:       s.groupScopeForItem(ctx, i),
			Delete:           true,
			IdempotencyTTLMS: seenTTLMS,
		})
		if merr != nil && !errors.Is(merr, stqueue.ErrNotFound) {
			return merr
		}
	}

	s.maybeReleaseSingletonForRun(ctx, queue.ScopeFromQueueItem(i), i.Data.Identifier.RunID)
	return nil
}

func (s *Shard) DequeueByJobID(ctx context.Context, jobID string) error {
	item, err := s.LoadQueueItem(ctx, jobID)
	if errors.Is(err, queue.ErrQueueItemNotFound) {
		if hashed := queue.HashID(ctx, jobID); hashed != jobID {
			item, err = s.LoadQueueItem(ctx, hashed)
		}
	}
	if err != nil {
		if errors.Is(err, queue.ErrQueueItemNotFound) {
			return nil
		}
		return err
	}
	if err := s.Dequeue(ctx, *item); err != nil && !errors.Is(err, queue.ErrQueueItemNotFound) {
		return err
	}
	return nil
}

func (s *Shard) RemoveQueueItem(ctx context.Context, scope queue.Scope, _ string, itemID string) error {
	var groupScope [16]byte
	if scope.FunctionID != uuid.Nil {
		groupScope = [16]byte(scope.FunctionID)
	}
	err := s.client.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash: ItemIDHash(itemID),
		GroupScope: groupScope,
		Delete:     true,
	})
	if err != nil && !errors.Is(err, stqueue.ErrNotFound) {
		return err
	}
	return nil
}

func (s *Shard) Scavenge(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = queue.ScavengePeekSize
	}
	resp, err := s.client.Scavenge(ctx, stqueue.ScavengeReq{MaxItems: limit})
	if err != nil {
		return 0, err
	}
	return resp.Requeued, nil
}

func (s *Shard) UnpauseFunction(ctx context.Context, scope queue.Scope) error {
	if scope.FunctionID == uuid.Nil {
		return stqueue.ErrInvalidArg
	}
	if err := s.client.UnpauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: scope.FunctionID,
	}); err != nil {
		return err
	}
	return s.client.WakeGroup(ctx, stqueue.WakeGroupReq{
		GroupScope: scope.FunctionID,
	})
}

func (s *Shard) PartitionLease(_ context.Context, _ *queue.QueuePartition, duration time.Duration, _ ...queue.PartitionLeaseOpt) (*ulid.ULID, error) {
	id, err := ulid.New(ulid.Timestamp(s.clock.Now().Add(duration)), crand.Reader)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func (s *Shard) PartitionRequeue(ctx context.Context, p *queue.QueuePartition, at time.Time, forceAt bool) error {
	if !forceAt || p == nil {
		return nil
	}
	nowMS := s.clock.NowMS()
	if at.UnixMilli() <= nowMS {
		return nil
	}
	var scope queue.Scope
	scope.AccountID = p.AccountID
	if p.EnvID != nil {
		scope.EnvID = *p.EnvID
	}
	if p.FunctionID != nil {
		scope.FunctionID = *p.FunctionID
	}
	if p.QueueName != nil && *p.QueueName != "" {
		scope.IsSystem = true
	}
	// Park known + ready pointers for this partition.
	ptrs := s.pointersForPartition(scope, p.Queue())
	for _, ptr := range ptrs {
		_ = s.client.ParkBucket(ctx, stqueue.ParkBucketReq{
			Pointer:  ptr,
			WakeAtMS: at.UnixMilli(),
		})
	}
	return nil
}

func scopeForPartitionID(scope queue.Scope, partitionID string) (stqueue.ScopePath, uint8) {
	if scope.IsSystem {
		sp := ScopePathForScope(scope, partitionID)
		return sp, stqueue.ScopeLevelL4
	}
	if partitionID != "" {
		if fnID, err := uuid.Parse(partitionID); err == nil && fnID != uuid.Nil {
			sp := ScopePathForScope(scope, "")
			sp.L4 = fnID
			return sp, stqueue.ScopeLevelL4
		}
		sp := ScopePathForScope(scope, partitionID)
		sp.L4 = SystemScopeID(partitionID)
		return sp, stqueue.ScopeLevelL4
	}
	if scope.FunctionID != uuid.Nil {
		return ScopePathForScope(scope, ""), stqueue.ScopeLevelL4
	}
	if scope.EnvID != uuid.Nil {
		return ScopePathForScope(scope, ""), stqueue.ScopeLevelL2
	}
	if scope.AccountID != uuid.Nil {
		return ScopePathForScope(scope, ""), stqueue.ScopeLevelL1
	}
	return stqueue.ScopePath{}, 0
}

func (s *Shard) pointersForPartition(scope queue.Scope, partitionID string) []stqueue.PointerKey {
	sp, level := scopeForPartitionID(scope, partitionID)
	if level == 0 {
		return nil
	}
	summaries := s.client.ListPointers(sp, level)
	out := make([]stqueue.PointerKey, 0, len(summaries))
	for _, sum := range summaries {
		out = append(out, sum.Pointer)
	}
	return out
}

// -----------------------------------------------------------------------------
// Readers & InsightsOperations
// -----------------------------------------------------------------------------

func (s *Shard) LoadQueueItem(ctx context.Context, itemID string) (*queue.QueueItem, error) {
	stored, err := s.client.GetItem(ctx, ItemIDHash(itemID))
	if err != nil {
		if errors.Is(err, stqueue.ErrNotFound) {
			return nil, queue.ErrQueueItemNotFound
		}
		return nil, err
	}
	return DecodeStoredItem(stored)
}

func (s *Shard) ItemExists(ctx context.Context, _ queue.Scope, jobID string) (bool, error) {
	_, err := s.client.GetItem(ctx, ItemIDHash(jobID))
	if err != nil {
		if errors.Is(err, stqueue.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *Shard) OutstandingJobCount(ctx context.Context, _ queue.Scope, runID ulid.ULID) (int, error) {
	resp, err := s.client.ItemsByGroup(ctx, runID)
	if err != nil {
		return 0, err
	}
	return len(resp.Items), nil
}

func (s *Shard) ItemsByRunID(ctx context.Context, _ queue.Scope, runID ulid.ULID) ([]*queue.QueueItem, error) {
	resp, err := s.client.ItemsByGroup(ctx, runID)
	if err != nil {
		return nil, err
	}
	out := make([]*queue.QueueItem, 0, len(resp.Items))
	for _, summary := range resp.Items {
		stored, err := s.client.GetItem(ctx, summary.ItemIDHash)
		if err != nil {
			if errors.Is(err, stqueue.ErrNotFound) {
				continue
			}
			return nil, err
		}
		qi, err := DecodeStoredItem(stored)
		if err != nil {
			return nil, err
		}
		out = append(out, qi)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AtMS < out[j].AtMS })
	return out, nil
}

func (s *Shard) RunJobs(ctx context.Context, scope queue.Scope, runID ulid.ULID, limit, offset int64) ([]queue.JobResponse, error) {
	items, err := s.ItemsByRunID(ctx, scope, runID)
	if err != nil {
		return nil, err
	}
	if offset < 0 {
		offset = 0
	}
	if int(offset) >= len(items) {
		return nil, nil
	}
	end := len(items)
	if limit > 0 && int(offset+limit) < end {
		end = int(offset + limit)
	}
	slice := items[offset:end]
	out := make([]queue.JobResponse, 0, len(slice))
	for idx, it := range slice {
		out = append(out, queue.JobResponse{
			JobID:    it.ID,
			At:       time.UnixMilli(it.AtMS),
			Position: offset + int64(idx),
			Kind:     it.Data.Kind,
			Attempt:  it.Data.Attempt,
			Raw:      it,
		})
	}
	return out, nil
}

func (s *Shard) RunningCount(_ context.Context, scope queue.Scope) (int64, error) {
	sp, level := scopeForPartitionID(scope, "")
	if level == 0 {
		return s.client.Stats().InProgCount, nil
	}
	return s.client.ScopeStats(sp, level).InProgCount, nil
}

func (s *Shard) StatusCount(ctx context.Context, scope queue.Scope, status string) (int64, error) {
	sp, level := scopeForPartitionID(scope, "")
	if status == "start" {
		summaries := s.client.ListPointers(sp, level)
		var n int64
		for _, sum := range summaries {
			if sum.HotCount+sum.L0Count+sum.ColdCount == 0 {
				continue
			}
			var decErr error
			if err := s.forEachPointerStoredItem(ctx, sum.Pointer, 0, 0, func(si stqueue.StoredItem) bool {
				qi, derr := DecodeStoredItem(si)
				if derr != nil {
					decErr = derr
					return false
				}
				if qi.Data.Kind == queue.KindStart {
					n++
				}
				return true
			}); err != nil {
				return 0, err
			}
			if decErr != nil {
				return 0, decErr
			}
		}
		return n, nil
	}

	if level == 0 {
		st := s.client.Stats()
		switch status {
		case "in-progress":
			return st.InProgCount, nil
		case "ready":
			return st.HotItemCount + st.ColdItemCount, nil
		case "future":
			return st.L0ItemCount, nil
		default:
			return st.BacklogSize + st.InProgCount, nil
		}
	}

	st := s.client.ScopeStats(sp, level)
	switch status {
	case "in-progress":
		return st.InProgCount, nil
	case "ready":
		return st.ReadyCount + st.ColdCount, nil
	case "future":
		return st.FutureCount, nil
	default:
		return st.ReadyCount + st.FutureCount + st.ColdCount + st.InProgCount, nil
	}
}

func (s *Shard) PartitionSize(ctx context.Context, scope queue.Scope, partitionID string, until time.Time) (int64, error) {
	sp, level := scopeForPartitionID(scope, partitionID)
	if level == 0 {
		return 0, nil
	}
	st := s.client.ScopeStats(sp, level)
	if until.IsZero() {
		return st.ReadyCount + st.FutureCount + st.ColdCount, nil
	}
	if until.UnixMilli() >= s.clock.NowMS() && st.FutureCount == 0 && st.ColdCount == 0 {
		return st.ReadyCount, nil
	}
	ptrs := s.pointersForPartition(scope, partitionID)
	untilMS := until.UnixMilli()
	var count int64
	for _, ptr := range ptrs {
		if err := s.forEachPointerStoredItem(ctx, ptr, 0, untilMS, func(_ stqueue.StoredItem) bool {
			count++
			return true
		}); err != nil {
			return 0, err
		}
	}
	return count, nil
}

func (s *Shard) PartitionByID(ctx context.Context, scope queue.Scope, partitionID string) (*queue.PartitionInspectionResult, error) {
	now := s.clock.Now()
	res := &queue.PartitionInspectionResult{
		QueuePartition: &queue.QueuePartition{
			ID:        partitionID,
			AccountID: scope.AccountID,
		},
	}
	if scope.FunctionID != uuid.Nil {
		fnID := scope.FunctionID
		res.QueuePartition.FunctionID = &fnID
	}
	if scope.EnvID != uuid.Nil {
		envID := scope.EnvID
		res.QueuePartition.EnvID = &envID
	}

	sp, level := scopeForPartitionID(scope, partitionID)
	if level == stqueue.ScopeLevelL4 && s.client.IsScopePaused(stqueue.ScopeLevelL4, sp.L4) {
		res.Paused = true
	}
	if !res.Paused && scope.EnvID != uuid.Nil && s.client.IsScopePaused(stqueue.ScopeLevelL2, scope.EnvID) {
		res.Paused = true
	}
	if !res.Paused && scope.AccountID != uuid.Nil && s.client.IsScopePaused(stqueue.ScopeLevelL1, scope.AccountID) {
		res.Paused = true
	}
	if !res.Paused && s.qopts != nil && s.qopts.PartitionPausedGetter != nil && scope.FunctionID != uuid.Nil {
		res.Paused = s.qopts.PartitionPausedGetter(ctx, scope.FunctionID).Paused
	}
	if locked, err := s.IsMigrationLocked(ctx, scope); err == nil && locked != nil && locked.After(now) {
		res.Migrate = true
	}

	if level != 0 {
		st := s.client.ScopeStats(sp, level)
		res.InProgress = int(st.InProgCount)
		res.Ready = int(st.ReadyCount + st.ColdCount)
		res.Future = int(st.FutureCount)
	}
	if scope.AccountID != uuid.Nil {
		acctSt := s.client.ScopeStats(stqueue.ScopePath{L1: scope.AccountID}, stqueue.ScopeLevelL1)
		res.AccountInProgress = int(acctSt.InProgCount)
	}
	return res, nil
}

func (s *Shard) TotalSystemQueueDepth(_ context.Context) (int64, error) {
	st := s.client.Stats()
	return st.BacklogSize + st.InProgCount, nil
}

func (s *Shard) Instrument(_ context.Context) error { return nil }

func (s *Shard) peekPartitionItems(ctx context.Context, scope queue.Scope, partitionID string, fromMS, untilMS int64, limit int) ([]*queue.QueueItem, error) {
	ptrs := s.pointersForPartition(scope, partitionID)
	if len(ptrs) == 0 {
		return nil, nil
	}
	perPtrLimit := limit
	if perPtrLimit <= 0 {
		perPtrLimit = int(queue.AbsoluteQueuePeekMax)
	}

	seen := make(map[stqueue.ItemKey]struct{})
	var out []*queue.QueueItem
	for _, ptr := range ptrs {
		storedItems, err := s.client.PeekPointer(ctx, stqueue.PeekPointerReq{
			Pointer:  ptr,
			FromMS:   fromMS,
			UntilMS:  untilMS,
			MaxItems: perPtrLimit,
		})
		if err != nil {
			return nil, err
		}
		for _, si := range storedItems {
			if _, dup := seen[si.ItemIDHash]; dup {
				continue
			}
			qi, err := DecodeStoredItem(si)
			if err != nil {
				return nil, err
			}
			seen[si.ItemIDHash] = struct{}{}
			out = append(out, qi)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AtMS != out[j].AtMS {
			return out[i].AtMS < out[j].AtMS
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// forEachPointerStoredItem paginates through every stored item on ptr within
// [fromMS, untilMS] using PeekPointer cursors, without truncating at
// AbsoluteQueuePeekMax and with O(tie-count) memory for boundary deduplication.
func (s *Shard) forEachPointerStoredItem(
	ctx context.Context,
	ptr stqueue.PointerKey,
	fromMS, untilMS int64,
	yield func(stqueue.StoredItem) bool,
) error {
	batchLimit := int(queue.AbsoluteQueuePeekMax)
	curFromMS := fromMS
	curLimit := batchLimit

	var tieAtMS int64
	hasTieAt := false
	tieSeen := make(map[stqueue.ItemKey]struct{})

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := s.client.PeekPointer(ctx, stqueue.PeekPointerReq{
			Pointer:  ptr,
			FromMS:   curFromMS,
			UntilMS:  untilMS,
			MaxItems: curLimit,
		})
		if err != nil {
			return err
		}
		for _, si := range raw {
			if hasTieAt && si.AtMS == tieAtMS {
				if _, dup := tieSeen[si.ItemIDHash]; dup {
					continue
				}
			}
			if !yield(si) {
				return nil
			}
		}
		if len(raw) < curLimit {
			return nil
		}

		lastAtMS := raw[len(raw)-1].AtMS
		firstAtMS := raw[0].AtMS
		if hasTieAt && lastAtMS == tieAtMS {
			for _, si := range raw {
				if si.AtMS == lastAtMS {
					tieSeen[si.ItemIDHash] = struct{}{}
				}
			}
		} else {
			clear(tieSeen)
			tieAtMS = lastAtMS
			hasTieAt = true
			for _, si := range raw {
				if si.AtMS == lastAtMS {
					tieSeen[si.ItemIDHash] = struct{}{}
				}
			}
		}

		if lastAtMS > curFromMS && firstAtMS < lastAtMS {
			curFromMS = lastAtMS
			curLimit = batchLimit
		} else {
			if lastAtMS > curFromMS {
				curFromMS = lastAtMS
			}
			curLimit *= 2
		}
	}
}

func (s *Shard) ItemsByPartition(ctx context.Context, scope queue.Scope, partitionID string, from time.Time, until time.Time, _ ...queue.QueueIterOpt) (iter.Seq[*queue.QueueItem], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var fromMS, untilMS int64
	if !from.IsZero() {
		fromMS = from.UnixMilli()
	}
	if !until.IsZero() {
		untilMS = until.UnixMilli()
	}
	ptrs := s.pointersForPartition(scope, partitionID)
	return func(yield func(*queue.QueueItem) bool) {
		for _, ptr := range ptrs {
			stopped := false
			err := s.forEachPointerStoredItem(ctx, ptr, fromMS, untilMS, func(si stqueue.StoredItem) bool {
				qi, derr := DecodeStoredItem(si)
				if derr != nil {
					stopped = true
					return false
				}
				if !yield(qi) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil || stopped {
				return
			}
		}
	}, nil
}

// -----------------------------------------------------------------------------
// PeekOperations
// -----------------------------------------------------------------------------

func (s *Shard) Peek(ctx context.Context, partition *queue.QueuePartition, until time.Time, limit int64) ([]*queue.QueueItem, error) {
	if limit > queue.AbsoluteQueuePeekMax {
		return nil, queue.ErrQueuePeekMaxExceedsLimits
	}
	if partition == nil {
		return nil, nil
	}
	var scope queue.Scope
	scope.AccountID = partition.AccountID
	if partition.EnvID != nil {
		scope.EnvID = *partition.EnvID
	}
	if partition.FunctionID != nil {
		scope.FunctionID = *partition.FunctionID
	}
	if partition.QueueName != nil && *partition.QueueName != "" {
		scope.IsSystem = true
	}
	var untilMS int64
	if !until.IsZero() {
		untilMS = until.UnixMilli()
	}
	return s.peekPartitionItems(ctx, scope, partition.Queue(), 0, untilMS, int(limit))
}

func (s *Shard) PeekRandom(ctx context.Context, partition *queue.QueuePartition, until time.Time, limit int64) ([]*queue.QueueItem, error) {
	items, err := s.Peek(ctx, partition, until, limit)
	if err != nil {
		return nil, err
	}
	rand.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
	return items, nil
}

func (s *Shard) PartitionPeek(ctx context.Context, _ bool, until time.Time, limit int64) ([]*queue.QueuePartition, error) {
	if limit > queue.PartitionPeekMax {
		return nil, queue.ErrPartitionPeekMaxExceedsLimits
	}
	untilMS := until.UnixMilli()
	seen := make(map[string]*queue.QueuePartition)
	earliest := make(map[string]int64)
	var zero [16]byte

	for _, sum := range s.client.ListPointers(stqueue.ScopePath{}, 0) {
		if sum.HotCount+sum.L0Count+sum.ColdCount == 0 {
			continue
		}
		if !until.IsZero() && sum.MinAtMS > untilMS {
			continue
		}
		var p *queue.QueuePartition
		var pid string
		if sum.Pointer.Scope.L1 == zero && sum.Pointer.Scope.L2 == zero {
			if raw, err := s.client.PeekPointer(ctx, stqueue.PeekPointerReq{
				Pointer:  sum.Pointer,
				MaxItems: 1,
			}); err == nil && len(raw) > 0 {
				if qi, derr := DecodeStoredItem(raw[0]); derr == nil {
					if qi.QueueName == nil && qi.Data.QueueName != nil {
						qi.QueueName = qi.Data.QueueName
					}
					qp := queue.ItemPartition(ctx, *qi)
					p = &qp
					pid = p.Queue()
				}
			}
		}
		if p == nil {
			fnID := uuid.UUID(sum.Pointer.Scope.L4)
			envID := uuid.UUID(sum.Pointer.Scope.L2)
			pid = fnID.String()
			p = &queue.QueuePartition{
				ID:         pid,
				AccountID:  uuid.UUID(sum.Pointer.Scope.L1),
				FunctionID: &fnID,
			}
			if envID != uuid.Nil {
				p.EnvID = &envID
			}
		}
		if prev, ok := earliest[pid]; !ok || sum.MinAtMS < prev {
			earliest[pid] = sum.MinAtMS
			seen[pid] = p
		}
	}

	out := make([]*queue.QueuePartition, 0, len(seen))
	for _, p := range seen {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return earliest[out[i].Queue()] < earliest[out[j].Queue()] })
	if limit > 0 && int64(len(out)) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *Shard) PeekEWMA(_ context.Context, fnID uuid.UUID) (int64, error) {
	s.ewmaMu.RLock()
	defer s.ewmaMu.RUnlock()
	return s.ewma[fnID], nil
}

func (s *Shard) SetPeekEWMA(_ context.Context, fnID *uuid.UUID, val int64) error {
	if fnID == nil {
		return nil
	}
	s.ewmaMu.Lock()
	defer s.ewmaMu.Unlock()
	s.ewma[*fnID] = val
	return nil
}

func (s *Shard) AccountPeek(_ context.Context, _ bool, until time.Time, limit int64) ([]uuid.UUID, error) {
	if limit > queue.AccountPeekMax {
		return nil, queue.ErrAccountPeekMaxExceedsLimits
	}
	untilMS := until.UnixMilli()
	seen := make(map[uuid.UUID]int64)

	for _, sum := range s.client.ListPointers(stqueue.ScopePath{}, 0) {
		if sum.HotCount+sum.L0Count+sum.ColdCount == 0 {
			continue
		}
		if !until.IsZero() && sum.MinAtMS > untilMS {
			continue
		}
		aid := uuid.UUID(sum.Pointer.Scope.L1)
		if aid == uuid.Nil {
			continue
		}
		if prev, ok := seen[aid]; !ok || sum.MinAtMS < prev {
			seen[aid] = sum.MinAtMS
		}
	}

	out := make([]uuid.UUID, 0, len(seen))
	for aid := range seen {
		out = append(out, aid)
	}
	sort.Slice(out, func(i, j int) bool { return seen[out[i]] < seen[out[j]] })
	if limit > 0 && int64(len(out)) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *Shard) PeekAccountPartitions(_ context.Context, accountID uuid.UUID, peekLimit int64, peekUntil time.Time, _ bool) ([]*queue.QueuePartition, error) {
	untilMS := peekUntil.UnixMilli()
	seen := make(map[string]*queue.QueuePartition)
	earliest := make(map[string]int64)

	for _, sum := range s.client.ListPointers(stqueue.ScopePath{L1: accountID}, stqueue.ScopeLevelL1) {
		if sum.HotCount+sum.L0Count+sum.ColdCount == 0 {
			continue
		}
		if !peekUntil.IsZero() && sum.MinAtMS > untilMS {
			continue
		}
		fnID := uuid.UUID(sum.Pointer.Scope.L4)
		envID := uuid.UUID(sum.Pointer.Scope.L2)
		pid := fnID.String()
		if prev, ok := earliest[pid]; !ok || sum.MinAtMS < prev {
			earliest[pid] = sum.MinAtMS
			p := &queue.QueuePartition{
				ID:         pid,
				AccountID:  accountID,
				FunctionID: &fnID,
			}
			if envID != uuid.Nil {
				p.EnvID = &envID
			}
			seen[pid] = p
		}
	}

	out := make([]*queue.QueuePartition, 0, len(seen))
	for _, p := range seen {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return earliest[out[i].Queue()] < earliest[out[j].Queue()] })
	if peekLimit > 0 && int64(len(out)) > peekLimit {
		out = out[:peekLimit]
	}
	return out, nil
}
