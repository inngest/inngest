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
	"time"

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

type liveItemRecord struct {
	item         queue.QueueItem
	ptr          stqueue.PointerKey
	itemIDHash   uint64
	groupID      [16]byte
	reschedGen   uint64
	earliestPeek int64
}

type activeLeaseRecord struct {
	itemID     string
	itemIDHash uint64
	ptr        stqueue.PointerKey
	groupID    [16]byte
	leaseID    ulid.ULID
}

// Shard implements queue.QueueShard, queue.QueueScanner,
// queue.QueueScannerRoleProvider, and queue.CapacityReleaseNotifier over a
// statestore QueueClient and KVBackend.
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
	ownerID [16]byte

	mu           sync.RWMutex
	liveByID     map[string]*liveItemRecord
	liveByHash   map[uint64]string
	activeLeases map[uint64]*activeLeaseRecord // leaseToken -> active lease
	fnWideParked map[[16]byte]bool
	ewma         map[uuid.UUID]int64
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
		opts:         o,
		qopts:        queue.NewQueueOptions(o.queueOpts...),
		clock:        o.clock,
		client:       qClient,
		kv:           kv,
		ownerID:      ownerID,
		liveByID:     make(map[string]*liveItemRecord),
		liveByHash:   make(map[uint64]string),
		activeLeases: make(map[uint64]*activeLeaseRecord),
		fnWideParked: make(map[[16]byte]bool),
		ewma:         make(map[uuid.UUID]int64),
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
	return s.client.SetScopePriority(ctx, req)
}

// CancelItem cancels a single queued or in-progress item by its hashed job ID.
func (s *Shard) CancelItem(ctx context.Context, itemID string) error {
	s.mu.RLock()
	rec := s.liveByID[itemID]
	var ptr stqueue.PointerKey
	var hash uint64
	var groupID [16]byte
	if rec != nil {
		ptr = rec.ptr
		hash = rec.itemIDHash
		groupID = rec.groupID
	} else {
		hash = stqueue.HashItemID([]byte(itemID))
	}
	s.mu.RUnlock()

	if err := s.client.CancelItem(ctx, stqueue.CancelItemReq{
		Pointer:    ptr,
		ItemIDHash: hash,
		GroupID:    groupID,
	}); err != nil {
		return err
	}
	s.deleteLiveByID(itemID)
	return nil
}

// CancelGroup cancels all live items belonging to runID and installs a lazy
// tombstone for cold skipping.
func (s *Shard) CancelGroup(ctx context.Context, runID ulid.ULID) error {
	if err := s.client.CancelGroup(ctx, stqueue.CancelGroupReq{GroupID: runID}); err != nil {
		return err
	}
	s.mu.Lock()
	for id, rec := range s.liveByID {
		if rec.groupID == [16]byte(runID) {
			delete(s.liveByHash, rec.itemIDHash)
			delete(s.liveByID, id)
		}
	}
	for tok, lr := range s.activeLeases {
		if lr.groupID == [16]byte(runID) {
			delete(s.activeLeases, tok)
		}
	}
	s.mu.Unlock()
	return nil
}

// BulkCancel cancels all items under fnID whose RunID ULID timestamp falls in
// [startAt, endAt] inclusive.
func (s *Shard) BulkCancel(ctx context.Context, fnID uuid.UUID, startAt, endAt time.Time) error {
	startMS := startAt.UnixMilli()
	endMS := endAt.UnixMilli()
	if err := s.client.BulkCancel(ctx, stqueue.BulkCancelReq{
		GroupScope: fnID,
		StartMS:    startMS,
		EndMS:      endMS,
	}); err != nil {
		return err
	}
	s.mu.Lock()
	for id, rec := range s.liveByID {
		if rec.ptr.Scope.L4 == [16]byte(fnID) {
			ts := int64(ulid.ULID(rec.groupID).Time())
			if ts >= startMS && ts <= endMS {
				delete(s.liveByHash, rec.itemIDHash)
				delete(s.liveByID, id)
			}
		}
	}
	s.mu.Unlock()
	return nil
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
// Live item index helpers
// -----------------------------------------------------------------------------

func (s *Shard) lookupLiveItem(itemID string) (queue.QueueItem, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.liveByID[itemID]
	if !ok {
		return queue.QueueItem{}, false
	}
	return rec.item, true
}

func (s *Shard) recordEnqueued(item queue.QueueItem, ptr stqueue.PointerKey, itemHash uint64, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.liveByID[item.ID]; ok && old.itemIDHash != itemHash {
		delete(s.liveByHash, old.itemIDHash)
	}
	s.liveByID[item.ID] = &liveItemRecord{
		item:       item,
		ptr:        ptr,
		itemIDHash: itemHash,
		groupID:    GroupIDForItem(item),
		reschedGen: gen,
	}
	s.liveByHash[itemHash] = item.ID
}

func (s *Shard) recordClaimed(ci stqueue.ClaimedItem, qi queue.QueueItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.liveByID[qi.ID]
	if !ok {
		rec = &liveItemRecord{
			item:       qi,
			ptr:        ci.Pointer,
			itemIDHash: ci.ItemIDHash,
			groupID:    ci.GroupID,
		}
		s.liveByID[qi.ID] = rec
	} else {
		rec.item = qi
		rec.ptr = ci.Pointer
		rec.itemIDHash = ci.ItemIDHash
		rec.groupID = ci.GroupID
	}
	s.liveByHash[ci.ItemIDHash] = qi.ID
	if qi.LeaseID != nil {
		s.activeLeases[ci.LeaseToken] = &activeLeaseRecord{
			itemID:     qi.ID,
			itemIDHash: ci.ItemIDHash,
			ptr:        ci.Pointer,
			groupID:    ci.GroupID,
			leaseID:    *qi.LeaseID,
		}
	}
}

func (s *Shard) updateLeaseRecord(itemID string, itemHash uint64, leaseToken uint64, newLease ulid.ULID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.liveByID[itemID]; ok {
		l := newLease
		rec.item.LeaseID = &l
	}
	if ar, ok := s.activeLeases[leaseToken]; ok {
		ar.leaseID = newLease
	} else {
		var ptr stqueue.PointerKey
		var gid [16]byte
		if rec, ok := s.liveByID[itemID]; ok {
			ptr = rec.ptr
			gid = rec.groupID
		}
		s.activeLeases[leaseToken] = &activeLeaseRecord{
			itemID:     itemID,
			itemIDHash: itemHash,
			ptr:        ptr,
			groupID:    gid,
			leaseID:    newLease,
		}
	}
}

func (s *Shard) deleteLiveByID(itemID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.liveByID[itemID]; ok {
		if rec.item.LeaseID != nil {
			_, _, tok := DecodeLeaseID(*rec.item.LeaseID)
			delete(s.activeLeases, tok)
		}
		delete(s.liveByHash, rec.itemIDHash)
		delete(s.liveByID, itemID)
	}
}

func (s *Shard) resolveItemHashAndPtr(item queue.QueueItem, leaseToken uint64) (uint64, stqueue.PointerKey, [16]byte) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if leaseToken != 0 {
		if ar, ok := s.activeLeases[leaseToken]; ok {
			return ar.itemIDHash, ar.ptr, ar.groupID
		}
	}
	if rec, ok := s.liveByID[item.ID]; ok {
		return rec.itemIDHash, rec.ptr, rec.groupID
	}
	ptr, _ := PointerKeyForItem(item)
	return stqueue.HashItemID([]byte(item.ID)), ptr, GroupIDForItem(item)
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

	if i.WallTimeMS == 0 {
		i.WallTimeMS = at.UnixMilli()
	}
	if at.Before(now) {
		i.WallTimeMS = now.UnixMilli()
	}
	if i.AtMS == 0 {
		i.AtMS = at.UnixMilli()
	}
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

	// 1. Check post-dequeue idempotency tombstone (returns RunID == nil).
	if hit, err := s.hasIdempotencyTombstone(ctx, i.ID); err != nil {
		return i, err
	} else if hit {
		return i, queue.QueueItemExists(i.ID, nil)
	}

	// 2. Check live duplicate in our local index (returns owning RunID).
	if existing, ok := s.lookupLiveItem(i.ID); ok {
		runID := existing.Data.Identifier.RunID
		return i, queue.QueueItemExists(i.ID, &runID)
	}

	// 3. Acquire singleton lock if requested.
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

	ptr, keySample := PointerKeyForItem(i)
	scheduleAtMS := i.AtMS
	if !at.IsZero() {
		scheduleAtMS = at.UnixMilli()
	}
	var prioHint uint16
	if s.opts.priorityWeightFn != nil {
		prioHint = s.opts.priorityWeightFn(ctx, i)
	}
	sequential := false
	if s.opts.sequentialFn != nil {
		sequential = s.opts.sequentialFn(i)
	}

	resp, err := s.client.Enqueue(ctx, EnqueueReq{
		EnqueueReq: stqueue.EnqueueReq{
			Pointer:        ptr,
			ItemID:         []byte(i.ID),
			GroupID:        GroupIDForItem(i),
			AtMS:           scheduleAtMS,
			Sequential:     sequential,
			ConstraintKeys: EncodeConstraintKeys(i),
			Payload:        payload,
			KeySample:      keySample,
		},
		PriorityHint: prioHint,
	})
	if err != nil {
		if acquiredSingleton {
			s.rollbackSingleton(ctx, singleton.Key, i.Data.Identifier.RunID)
		}
		if errors.Is(err, stqueue.ErrDuplicateItem) {
			if existing, ok := s.lookupLiveItem(i.ID); ok {
				runID := existing.Data.Identifier.RunID
				return i, queue.QueueItemExists(i.ID, &runID)
			}
			return i, queue.QueueItemExists(i.ID, nil)
		}
		return i, err
	}

	s.recordEnqueued(i, ptr, resp.ItemIDHash, 0)
	return i, nil
}

func (s *Shard) SetEarliestPeekTime(_ context.Context, item queue.QueueItem, at time.Time) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.liveByID[item.ID]; ok {
		if rec.earliestPeek > 0 {
			return time.UnixMilli(rec.earliestPeek), nil
		}
		rec.earliestPeek = at.UnixMilli()
		rec.item.EarliestPeekTime = rec.earliestPeek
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

	s.mu.RLock()
	rec := s.liveByID[item.ID]
	if rec != nil && rec.item.IsLeased(now) {
		s.mu.RUnlock()
		return nil, queue.ErrQueueItemAlreadyLeased
	}
	var ptr stqueue.PointerKey
	var targetHash uint64
	if rec != nil {
		ptr = rec.ptr
		targetHash = rec.itemIDHash
	} else {
		ptr, _ = PointerKeyForItem(item)
		targetHash = stqueue.HashItemID([]byte(item.ID))
	}
	s.mu.RUnlock()

	// Claim up to a small batch on ptr until we find targetHash (unclaiming any
	// bystanders without parking).
	lookaheadMS := int64(0)
	if item.AtMS > s.clock.NowMS() {
		lookaheadMS = item.AtMS - s.clock.NowMS() + 1000
	}
	resp, err := s.client.ClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    32,
		LookaheadMS: lookaheadMS,
		LeaseTTLMS:  leaseDuration.Milliseconds(),
		Provisional: false,
		OwnerID:     s.ownerID,
		ClientID:    s.opts.ClientID(),
	})
	if err != nil {
		return nil, err
	}

	var matched *stqueue.ClaimedItem
	var unclaim []stqueue.AckLeaseReq
	for idx := range resp.Items {
		ci := &resp.Items[idx]
		if ci.ItemIDHash == targetHash && matched == nil {
			matched = ci
		} else {
			unclaim = append(unclaim, stqueue.AckLeaseReq{
				ItemIDHash: ci.ItemIDHash,
				LeaseToken: ci.LeaseToken,
				ClientID:   s.opts.ClientID(),
			})
		}
	}
	if len(unclaim) > 0 {
		_ = s.client.UnclaimAndPark(ctx, stqueue.UnclaimAndParkReq{
			Pointer:  ptr,
			Items:    unclaim,
			ClientID: s.opts.ClientID(),
		})
	}
	if matched == nil {
		return nil, queue.ErrQueueItemNotFound
	}

	qi, err := DecodeQueueItem(matched.Payload)
	if err != nil {
		qi = item
	}
	leaseID := EncodeLeaseID(matched.LeaseExpiresAtMS, ptr.Slot(), matched.LeaseToken)
	qi.LeaseID = &leaseID
	s.recordClaimed(*matched, qi)
	return &leaseID, nil
}

func (o options) ClientID() string {
	return o.clientID
}

func (s *Shard) ExtendLease(ctx context.Context, i queue.QueueItem, leaseID ulid.ULID, duration time.Duration, _ ...queue.ExtendLeaseOptionFn) (*ulid.ULID, error) {
	_, slot, leaseToken := DecodeLeaseID(leaseID)
	if leaseToken == 0 {
		return nil, queue.ErrQueueItemLeaseMismatch
	}
	itemHash, _, _ := s.resolveItemHashAndPtr(i, leaseToken)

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
	s.updateLeaseRecord(i.ID, itemHash, leaseToken, nextLease)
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

	if origLease != nil {
		_, _, leaseToken := DecodeLeaseID(*origLease)
		itemHash, oldPtr, _ := s.resolveItemHashAndPtr(i, leaseToken)
		payload, err := EncodeQueueItem(i)
		if err != nil {
			return err
		}
		newPtr, _ := PointerKeyForItem(i)
		var newPtrArg *stqueue.PointerKey
		if newPtr != oldPtr {
			newPtrArg = &newPtr
		}
		err = s.client.Requeue(ctx, stqueue.RequeueReq{
			ItemIDHash:     itemHash,
			LeaseToken:     leaseToken,
			NewAtMS:        at.UnixMilli(),
			NewPointer:     newPtrArg,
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
		s.mu.Lock()
		delete(s.activeLeases, leaseToken)
		if rec, ok := s.liveByID[i.ID]; ok {
			rec.item = i
			rec.ptr = newPtr
		}
		s.mu.Unlock()
		return nil
	}

	// Unleased requeue: verify MatchItemLease if requested, then reschedule.
	if o.MatchItemLease {
		if live, ok := s.lookupLiveItem(i.ID); !ok {
			return queue.ErrQueueItemNotFound
		} else if live.IsLeased(s.clock.Now()) {
			return queue.ErrQueueItemLeaseMismatch
		}
	}
	return s.rescheduleUnleased(ctx, i.ID, func(cur *queue.QueueItem) error {
		*cur = i
		return nil
	}, at)
}

func (s *Shard) RequeueByJobID(ctx context.Context, jobID string, at time.Time) error {
	hashed := queue.HashID(ctx, jobID)
	now := s.clock.Now()
	if at.Before(now) {
		at = now
	}
	return s.rescheduleUnleased(ctx, hashed, func(cur *queue.QueueItem) error {
		cur.AtMS = at.UnixMilli()
		cur.WallTimeMS = at.UnixMilli()
		cur.GenerationID++
		return nil
	}, at)
}

func (s *Shard) ResetAttemptsByJobID(ctx context.Context, _ queue.Scope, jobID string) error {
	s.mu.RLock()
	rec, ok := s.liveByID[jobID]
	if !ok {
		s.mu.RUnlock()
		return queue.ErrQueueItemNotFound
	}
	cur := rec.item
	s.mu.RUnlock()

	if cur.IsLeased(s.clock.Now()) {
		// In-progress item: mutate local snapshot; next Requeue carries Attempt=0.
		s.mu.Lock()
		if rec, ok := s.liveByID[jobID]; ok {
			rec.item.Data.Attempt = 0
		}
		s.mu.Unlock()
		return nil
	}

	return s.rescheduleUnleased(ctx, jobID, func(item *queue.QueueItem) error {
		item.Data.Attempt = 0
		return nil
	}, time.UnixMilli(cur.AtMS))
}

// rescheduleUnleased replaces an unleased item's schedule/payload by canceling
// its current internal stqueue ItemID and enqueuing a fresh internal generation
// (carrying the exact same QueueItem.ID in its payload) until Stage 6.1 adds
// native MutateItemByID to stqueue.Table.
func (s *Shard) rescheduleUnleased(ctx context.Context, hashedJobID string, mutate func(*queue.QueueItem) error, at time.Time) error {
	s.mu.RLock()
	rec, ok := s.liveByID[hashedJobID]
	if !ok {
		s.mu.RUnlock()
		return queue.ErrQueueItemNotFound
	}
	if rec.item.IsLeased(s.clock.Now()) {
		s.mu.RUnlock()
		return queue.ErrQueueItemAlreadyLeased
	}
	itemCopy := rec.item
	oldPtr := rec.ptr
	oldHash := rec.itemIDHash
	oldGroup := rec.groupID
	nextGen := rec.reschedGen + 1
	s.mu.RUnlock()

	if err := mutate(&itemCopy); err != nil {
		return err
	}
	itemCopy.LeaseID = nil
	payload, err := EncodeQueueItem(itemCopy)
	if err != nil {
		return err
	}
	newPtr, keySample := PointerKeyForItem(itemCopy)

	if err := s.client.CancelItem(ctx, stqueue.CancelItemReq{
		Pointer:    oldPtr,
		ItemIDHash: oldHash,
		GroupID:    oldGroup,
	}); err != nil {
		return err
	}

	internalID := fmt.Sprintf("%s#g%d", itemCopy.ID, nextGen)
	sequential := false
	if s.opts.sequentialFn != nil {
		sequential = s.opts.sequentialFn(itemCopy)
	}
	resp, err := s.client.Enqueue(ctx, EnqueueReq{
		EnqueueReq: stqueue.EnqueueReq{
			Pointer:        newPtr,
			ItemID:         []byte(internalID),
			GroupID:        GroupIDForItem(itemCopy),
			AtMS:           at.UnixMilli(),
			Sequential:     sequential,
			ConstraintKeys: EncodeConstraintKeys(itemCopy),
			Payload:        payload,
			KeySample:      keySample,
		},
	})
	if err != nil {
		return err
	}
	s.recordEnqueued(itemCopy, newPtr, resp.ItemIDHash, nextGen)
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
	} else if o.MatchItemLease {
		return queue.ErrQueueItemLeaseMismatch
	}

	itemHash, ptr, groupID := s.resolveItemHashAndPtr(i, leaseToken)
	if leaseToken != 0 {
		err := s.client.AckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: itemHash,
			LeaseToken: leaseToken,
			ClientID:   s.opts.clientID,
		})
		if err != nil {
			if errors.Is(err, stqueue.ErrInvalidLease) {
				if o.MatchItemLease {
					return queue.ErrQueueItemLeaseMismatch
				}
				// Fall back to CancelItem if the item is still live unleased.
				if _, exists := s.lookupLiveItem(i.ID); exists {
					if cerr := s.client.CancelItem(ctx, stqueue.CancelItemReq{
						Pointer:    ptr,
						ItemIDHash: itemHash,
						GroupID:    groupID,
					}); cerr != nil {
						return cerr
					}
				} else {
					return queue.ErrQueueItemNotFound
				}
			} else {
				return err
			}
		}
	} else {
		if err := s.client.CancelItem(ctx, stqueue.CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: itemHash,
			GroupID:    groupID,
		}); err != nil {
			return err
		}
	}

	// Set post-dequeue idempotency tombstone before releasing live index entry.
	s.setIdempotencyTombstone(ctx, i)
	s.deleteLiveByID(i.ID)
	if leaseToken != 0 {
		s.mu.Lock()
		delete(s.activeLeases, leaseToken)
		s.mu.Unlock()
	}

	s.maybeReleaseSingletonForRun(ctx, queue.ScopeFromQueueItem(i), i.Data.Identifier.RunID)
	return nil
}

func (s *Shard) DequeueByJobID(ctx context.Context, jobID string) error {
	item, err := s.LoadQueueItem(ctx, jobID)
	if errors.Is(err, queue.ErrQueueItemNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.Dequeue(ctx, *item)
}

func (s *Shard) RemoveQueueItem(ctx context.Context, _ queue.Scope, _ string, itemID string) error {
	return s.CancelItem(ctx, itemID)
}

func (s *Shard) Scavenge(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = queue.ScavengePeekSize
	}
	resp, err := s.client.Scavenge(ctx, stqueue.ScavengeReq{MaxItems: limit})
	if err != nil {
		return 0, err
	}
	// Clean expired active lease entries from local cache.
	nowMS := s.clock.NowMS()
	s.mu.Lock()
	for tok, ar := range s.activeLeases {
		if int64(ar.leaseID.Time()) <= nowMS {
			delete(s.activeLeases, tok)
			if rec, ok := s.liveByID[ar.itemID]; ok && rec.item.LeaseID != nil && *rec.item.LeaseID == ar.leaseID {
				rec.item.LeaseID = nil
			}
		}
	}
	s.mu.Unlock()
	return resp.Requeued, nil
}

func (s *Shard) UnpauseFunction(ctx context.Context, scope queue.Scope) error {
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
	// Park known pointers for this partition.
	ptrs := s.pointersForPartition(p.Queue())
	for _, ptr := range ptrs {
		_ = s.client.ParkBucket(ctx, stqueue.ParkBucketReq{
			Pointer:  ptr,
			WakeAtMS: at.UnixMilli(),
		})
	}
	return nil
}

func (s *Shard) pointersForPartition(partitionID string) []stqueue.PointerKey {
	seen := make(map[stqueue.PointerKey]struct{})
	s.mu.RLock()
	for _, rec := range s.liveByID {
		if partitionIDForItem(rec.item) == partitionID {
			seen[rec.ptr] = struct{}{}
		}
	}
	s.mu.RUnlock()
	out := make([]stqueue.PointerKey, 0, len(seen))
	for ptr := range seen {
		out = append(out, ptr)
	}
	return out
}

func partitionIDForItem(item queue.QueueItem) string {
	if qn := queueNameForItem(item); qn != "" {
		return qn
	}
	if item.FunctionID != uuid.Nil {
		return item.FunctionID.String()
	}
	return item.Data.Identifier.WorkflowID.String()
}

// -----------------------------------------------------------------------------
// Readers & InsightsOperations
// -----------------------------------------------------------------------------

func (s *Shard) LoadQueueItem(_ context.Context, itemID string) (*queue.QueueItem, error) {
	item, ok := s.lookupLiveItem(itemID)
	if !ok {
		return nil, queue.ErrQueueItemNotFound
	}
	return &item, nil
}

func (s *Shard) ItemExists(_ context.Context, _ queue.Scope, jobID string) (bool, error) {
	_, ok := s.lookupLiveItem(jobID)
	return ok, nil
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
	s.mu.RLock()
	for _, summary := range resp.Items {
		if id, ok := s.liveByHash[summary.ItemIDHash]; ok {
			if rec, ok := s.liveByID[id]; ok {
				cp := rec.item
				out = append(out, &cp)
				continue
			}
		}
		// Fallback minimal QueueItem when restored from disk before re-claim.
		out = append(out, &queue.QueueItem{
			AtMS:       summary.AtMS,
			FunctionID: uuid.UUID(summary.Pointer.Scope.L4),
		})
	}
	s.mu.RUnlock()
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
	if scope.FunctionID == uuid.Nil && !scope.IsSystem {
		return s.client.Stats().InProgCount, nil
	}
	now := s.clock.Now()
	var n int64
	s.mu.RLock()
	for _, rec := range s.liveByID {
		if rec.item.FunctionID == scope.FunctionID && rec.item.IsLeased(now) {
			n++
		}
	}
	s.mu.RUnlock()
	return n, nil
}

func (s *Shard) StatusCount(_ context.Context, scope queue.Scope, status string) (int64, error) {
	now := s.clock.Now()
	nowMS := now.UnixMilli()
	var n int64
	s.mu.RLock()
	for _, rec := range s.liveByID {
		if scope.FunctionID != uuid.Nil && rec.item.FunctionID != scope.FunctionID {
			continue
		}
		switch status {
		case "in-progress":
			if rec.item.IsLeased(now) {
				n++
			}
		case "ready":
			if !rec.item.IsLeased(now) && rec.item.AtMS <= nowMS {
				n++
			}
		case "future":
			if !rec.item.IsLeased(now) && rec.item.AtMS > nowMS {
				n++
			}
		case "start":
			if rec.item.Data.Kind == queue.KindStart {
				n++
			}
		default:
			n++
		}
	}
	s.mu.RUnlock()
	return n, nil
}

func (s *Shard) PartitionSize(_ context.Context, _ queue.Scope, partitionID string, until time.Time) (int64, error) {
	untilMS := until.UnixMilli()
	var n int64
	s.mu.RLock()
	for _, rec := range s.liveByID {
		if partitionIDForItem(rec.item) == partitionID && (until.IsZero() || rec.item.AtMS <= untilMS) {
			n++
		}
	}
	s.mu.RUnlock()
	return n, nil
}

func (s *Shard) PartitionByID(ctx context.Context, scope queue.Scope, partitionID string) (*queue.PartitionInspectionResult, error) {
	now := s.clock.Now()
	nowMS := now.UnixMilli()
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

	if s.qopts != nil && s.qopts.PartitionPausedGetter != nil && scope.FunctionID != uuid.Nil {
		res.Paused = s.qopts.PartitionPausedGetter(ctx, scope.FunctionID).Paused
	}
	if locked, err := s.IsMigrationLocked(ctx, scope); err == nil && locked != nil && locked.After(now) {
		res.Migrate = true
	}

	s.mu.RLock()
	for _, rec := range s.liveByID {
		if scope.AccountID != uuid.Nil && rec.item.Data.Identifier.AccountID == scope.AccountID && rec.item.IsLeased(now) {
			res.AccountInProgress++
		}
		if partitionIDForItem(rec.item) != partitionID {
			continue
		}
		if rec.item.IsLeased(now) {
			res.InProgress++
		} else if rec.item.AtMS <= nowMS {
			res.Ready++
		} else {
			res.Future++
		}
	}
	s.mu.RUnlock()
	return res, nil
}

func (s *Shard) TotalSystemQueueDepth(_ context.Context) (int64, error) {
	st := s.client.Stats()
	return st.BacklogSize + st.InProgCount, nil
}

func (s *Shard) Instrument(_ context.Context) error { return nil }

func (s *Shard) ItemsByPartition(_ context.Context, _ queue.Scope, partitionID string, from time.Time, until time.Time, _ ...queue.QueueIterOpt) (iter.Seq[*queue.QueueItem], error) {
	fromMS := from.UnixMilli()
	untilMS := until.UnixMilli()
	var items []*queue.QueueItem
	s.mu.RLock()
	for _, rec := range s.liveByID {
		if partitionIDForItem(rec.item) != partitionID {
			continue
		}
		if !from.IsZero() && rec.item.AtMS < fromMS {
			continue
		}
		if !until.IsZero() && rec.item.AtMS > untilMS {
			continue
		}
		cp := rec.item
		items = append(items, &cp)
	}
	s.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool { return items[i].AtMS < items[j].AtMS })
	return func(yield func(*queue.QueueItem) bool) {
		for _, it := range items {
			if !yield(it) {
				return
			}
		}
	}, nil
}

// -----------------------------------------------------------------------------
// PeekOperations
// -----------------------------------------------------------------------------

func (s *Shard) Peek(_ context.Context, partition *queue.QueuePartition, until time.Time, limit int64) ([]*queue.QueueItem, error) {
	if limit > queue.AbsoluteQueuePeekMax {
		return nil, queue.ErrQueuePeekMaxExceedsLimits
	}
	if partition == nil {
		return nil, nil
	}
	partID := partition.Queue()
	untilMS := until.UnixMilli()
	var out []*queue.QueueItem
	s.mu.RLock()
	for _, rec := range s.liveByID {
		if partitionIDForItem(rec.item) == partID && (until.IsZero() || rec.item.AtMS <= untilMS) {
			cp := rec.item
			out = append(out, &cp)
		}
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].AtMS < out[j].AtMS })
	if limit > 0 && int64(len(out)) > limit {
		out = out[:limit]
	}
	return out, nil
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
	s.mu.RLock()
	for _, rec := range s.liveByID {
		if !until.IsZero() && rec.item.AtMS > untilMS {
			continue
		}
		p := queue.ItemPartition(ctx, rec.item)
		pid := p.Queue()
		if prev, ok := earliest[pid]; !ok || rec.item.AtMS < prev {
			earliest[pid] = rec.item.AtMS
			pCopy := p
			seen[pid] = &pCopy
		}
	}
	s.mu.RUnlock()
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ewma[fnID], nil
}

func (s *Shard) SetPeekEWMA(_ context.Context, fnID *uuid.UUID, val int64) error {
	if fnID == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ewma[*fnID] = val
	return nil
}

func (s *Shard) AccountPeek(_ context.Context, _ bool, until time.Time, limit int64) ([]uuid.UUID, error) {
	if limit > queue.AccountPeekMax {
		return nil, queue.ErrAccountPeekMaxExceedsLimits
	}
	untilMS := until.UnixMilli()
	seen := make(map[uuid.UUID]int64)
	s.mu.RLock()
	for _, rec := range s.liveByID {
		if !until.IsZero() && rec.item.AtMS > untilMS {
			continue
		}
		aid := rec.item.Data.Identifier.AccountID
		if aid == uuid.Nil {
			continue
		}
		if prev, ok := seen[aid]; !ok || rec.item.AtMS < prev {
			seen[aid] = rec.item.AtMS
		}
	}
	s.mu.RUnlock()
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

func (s *Shard) PeekAccountPartitions(ctx context.Context, accountID uuid.UUID, peekLimit int64, peekUntil time.Time, _ bool) ([]*queue.QueuePartition, error) {
	untilMS := peekUntil.UnixMilli()
	seen := make(map[string]*queue.QueuePartition)
	earliest := make(map[string]int64)
	s.mu.RLock()
	for _, rec := range s.liveByID {
		if rec.item.Data.Identifier.AccountID != accountID {
			continue
		}
		if !peekUntil.IsZero() && rec.item.AtMS > untilMS {
			continue
		}
		p := queue.ItemPartition(ctx, rec.item)
		pid := p.Queue()
		if prev, ok := earliest[pid]; !ok || rec.item.AtMS < prev {
			earliest[pid] = rec.item.AtMS
			pCopy := p
			seen[pid] = &pCopy
		}
	}
	s.mu.RUnlock()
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
