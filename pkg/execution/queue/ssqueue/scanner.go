package ssqueue

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/queue"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/inngest/inngest/pkg/util"
)

// QueueScannerRoles implements queue.QueueScannerRoleProvider.
//
// ssqueue bypasses Redis's sequential partition scanner role entirely; work is
// pushed via ClaimWork on demand when local worker capacity is available.
func (s *Shard) QueueScannerRoles() []queue.QueueRole {
	return nil
}

// CapacityReleased implements queue.CapacityReleaseNotifier.
//
// When a job releases a Constraint API capacity lease, any parked pointer under
// the function's L4 scope wakes immediately instead of waiting for its retry
// delay (WakeGroup is O(parked-under-L4) and a fast no-op when nothing is
// parked).
func (s *Shard) CapacityReleased(ctx context.Context, item queue.QueueItem) {
	ptr, _ := s.pointerKeyForItem(ctx, item)
	defScope := ScopePathForItem(item)

	_ = s.client.WakeGroup(ctx, stqueue.WakeGroupReq{
		GroupScope: ptr.Scope.L4,
	})
	if defScope.L4 != ptr.Scope.L4 {
		_ = s.client.WakeGroup(ctx, stqueue.WakeGroupReq{
			GroupScope: defScope.L4,
		})
	}
}

// Run implements queue.QueueScanner.
//
// It replaces Redis partition polling with a backpressured push loop:
//
//	wait for WorkerSemaphore -> ClaimWork(Provisional: true)
//	  -> pause / migration / allow-deny checks
//	  -> ItemLeaseConstraintCheck (if CapacityManager configured)
//	  -> ConfirmLease + rt.Dispatch (on capacity granted)
//	  -> UnclaimAndPark (on constraint limit / pause / migration)
func (s *Shard) Run(ctx context.Context, rt queue.QueueScannerRuntime) error {
	if rt.Dispatch == nil {
		return queue.ErrProcessMissingDispatch
	}

	qp, hasQP := rt.Leaser.(queue.QueueProcessor)
	qopts := s.qopts
	if hasQP && qp.Options() != nil {
		qopts = qp.Options()
	}

	if clusterClient, isCluster := s.client.(ClusterQueueClient); isCluster {
		return s.runClusterScanner(ctx, rt, qp, hasQP, qopts, clusterClient)
	}
	return s.runLocalScanner(ctx, rt, qp, hasQP, qopts)
}

func (s *Shard) runLocalScanner(
	ctx context.Context,
	rt queue.QueueScannerRuntime,
	qp queue.QueueProcessor,
	hasQP bool,
	qopts *queue.QueueOptions,
) error {
	for {
		if ctx.Err() != nil {
			return nil
		}

		// Backpressure: do not claim work when all local workers are busy.
		avail := int64(s.opts.claimBatchSize)
		if rt.WorkerSemaphore != nil {
			avail = rt.WorkerSemaphore.Available()
			if avail <= 0 {
				if err := sleepWithContext(ctx, 5*time.Millisecond); err != nil {
					return nil
				}
				continue
			}
		}

		maxItems := min(int(avail), s.opts.claimBatchSize)
		if maxItems < 1 {
			maxItems = 1
		}

		useProvisional := hasQP && qp.Options() != nil && qp.Options().CapacityManager != nil
		claimTTLMS := s.opts.leaseTTL.Milliseconds()
		if useProvisional {
			claimTTLMS = s.opts.provisionalLeaseTTL.Milliseconds()
		}

		resp, err := s.client.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:    maxItems,
			LookaheadMS: 0,
			LeaseTTLMS:  claimTTLMS,
			Provisional: useProvisional,
			OwnerID:     s.ownerID,
			Seq:         s.claimSeq.Add(1),
			ClientID:    s.opts.clientID,
			Timeout:     s.opts.claimPollTimeout,
		})
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, stqueue.ErrClosed) {
				return nil
			}
			s.opts.log.Error("ssqueue: ClaimWork failed", "error", err, "shard", s.Name())
			if err := sleepWithContext(ctx, 25*time.Millisecond); err != nil {
				return nil
			}
			continue
		}
		if len(resp.Items) == 0 {
			continue
		}

		s.processClaimedBatch(ctx, rt, qp, hasQP, qopts, resp, false, 0)
	}
}

func (s *Shard) runClusterScanner(
	ctx context.Context,
	rt queue.QueueScannerRuntime,
	qp queue.QueueProcessor,
	hasQP bool,
	qopts *queue.QueueOptions,
	clusterClient ClusterQueueClient,
) error {
	var shardIDs []uint32
	for {
		if ctx.Err() != nil {
			return nil
		}
		shardIDs = uniqueShardIDs(clusterClient.QueueShardIDs())
		if len(shardIDs) > 0 {
			break
		}
		if err := sleepWithContext(ctx, defaultClusterClosedRetryBackoff); err != nil {
			return nil
		}
	}

	// Cap each shard's greedy pre-reservation to a fair share of the shared
	// WorkerSemaphore when total capacity is tight so one parked shard cannot
	// monopolize all worker slots and starve sibling shards.
	perShardMax := s.opts.claimBatchSize
	if perShardMax < 1 {
		perShardMax = 1
	}
	if rt.WorkerSemaphore != nil && len(shardIDs) > 1 {
		totalCap := rt.WorkerSemaphore.Count() + rt.WorkerSemaphore.Available()
		if totalCap > 0 {
			fairShare := int(totalCap / int64(len(shardIDs)))
			if fairShare < 1 {
				fairShare = 1
			}
			perShardMax = min(perShardMax, fairShare)
		}
	}

	parkSlice := defaultClusterClaimWorkParkSlice
	if s.opts.claimPollTimeoutSet && s.opts.claimPollTimeout > 0 {
		parkSlice = min(s.opts.claimPollTimeout, defaultClusterClaimWorkParkSlice)
	}

	var wg sync.WaitGroup
	for _, shardID := range shardIDs {
		wg.Add(1)
		go func(sid uint32) {
			defer wg.Done()
			s.runClusterShardLoop(ctx, rt, qp, hasQP, qopts, sid, perShardMax, parkSlice)
		}(shardID)
	}
	wg.Wait()
	return nil
}

func (s *Shard) runClusterShardLoop(
	ctx context.Context,
	rt queue.QueueScannerRuntime,
	qp queue.QueueProcessor,
	hasQP bool,
	qopts *queue.QueueOptions,
	shardID uint32,
	perShardMax int,
	parkSlice time.Duration,
) {
	sem := rt.WorkerSemaphore
	for {
		if ctx.Err() != nil {
			return
		}

		reserved, err := reserveWorkerSlots(ctx, sem, perShardMax)
		if err != nil {
			return
		}

		// Cluster ClaimWork is always provisional on the wire (Stage 5 D5) so
		// lost responses expire within the 2s provisional TTL even when
		// CapacityManager is nil.
		resp, err := s.client.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:    reserved,
			LookaheadMS: 0,
			LeaseTTLMS:  s.opts.provisionalLeaseTTL.Milliseconds(),
			Provisional: true,
			OwnerID:     s.ownerID,
			Seq:         s.claimSeq.Add(1),
			ClientID:    s.opts.clientID,
			Timeout:     parkSlice,
			ShardID:     shardID,
		})
		if err != nil {
			if sem != nil {
				sem.Release(int64(reserved))
			}
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, stqueue.ErrClosed) {
				s.opts.log.Warn("ssqueue: remote ClaimWork returned closed; backing off",
					"error", err, "shard", s.Name(), "queue_shard_id", shardID)
			} else {
				s.opts.log.Error("ssqueue: cluster ClaimWork failed",
					"error", err, "shard", s.Name(), "queue_shard_id", shardID)
			}
			if err := sleepWithContext(ctx, defaultClusterClosedRetryBackoff); err != nil {
				return
			}
			continue
		}
		if len(resp.Items) == 0 {
			if sem != nil {
				sem.Release(int64(reserved))
			}
			continue
		}

		preReserved := 0
		if sem != nil {
			preReserved = min(reserved, len(resp.Items))
			if unused := reserved - preReserved; unused > 0 {
				sem.Release(int64(unused))
			}
		}

		s.processClaimedBatch(ctx, rt, qp, hasQP, qopts, resp, true, preReserved)
	}
}

func reserveWorkerSlots(ctx context.Context, sem util.TrackingSemaphore, maxBatch int) (int, error) {
	if maxBatch < 1 {
		maxBatch = 1
	}
	if sem == nil {
		return maxBatch, nil
	}
	if err := sem.Acquire(ctx, 1); err != nil {
		return 0, err
	}
	reserved := 1
	for reserved < maxBatch {
		if !sem.TryAcquire(1) {
			break
		}
		reserved++
	}
	return reserved, nil
}

func uniqueShardIDs(ids []uint32) []uint32 {
	if len(ids) == 0 {
		return nil
	}
	out := make([]uint32, 0, len(ids))
	for _, id := range ids {
		if id == 0 || slices.Contains(out, id) {
			continue
		}
		out = append(out, id)
	}
	return out
}

func (s *Shard) processClaimedBatch(
	ctx context.Context,
	rt queue.QueueScannerRuntime,
	qp queue.QueueProcessor,
	hasQP bool,
	qopts *queue.QueueOptions,
	resp ClaimWorkResp,
	isCluster bool,
	preReservedSlots int,
) {
	items := resp.Items
	ptr := resp.Pointer
	sem := rt.WorkerSemaphore
	if sem == nil {
		preReservedSlots = 0
	}
	remainingPreReserved := preReservedSlots
	defer func() {
		if sem != nil && remainingPreReserved > 0 {
			sem.Release(int64(remainingPreReserved))
		}
	}()

	type migCacheEntry struct {
		lockUntil *time.Time
		err       error
	}
	var (
		migCache      map[uuid.UUID]migCacheEntry
		firstMigFnID  uuid.UUID
		firstMigSet   bool
		firstMigEntry migCacheEntry
	)
	checkMigrationLock := func(scope queue.Scope) (*time.Time, error) {
		fnID := scope.FunctionID
		if firstMigSet && fnID == firstMigFnID {
			return firstMigEntry.lockUntil, firstMigEntry.err
		}
		if migCache != nil {
			if e, ok := migCache[fnID]; ok {
				return e.lockUntil, e.err
			}
		}
		lockUntil, err := s.IsMigrationLocked(ctx, scope)
		entry := migCacheEntry{lockUntil: lockUntil, err: err}
		if !firstMigSet {
			firstMigFnID = fnID
			firstMigEntry = entry
			firstMigSet = true
		} else {
			if migCache == nil {
				migCache = make(map[uuid.UUID]migCacheEntry, 4)
			}
			migCache[fnID] = entry
		}
		return lockUntil, err
	}

	unclaimRemaining := func(startIdx int, parkWakeAtMS int64) {
		if startIdx >= len(items) {
			return
		}
		reqs := make([]stqueue.AckLeaseReq, 0, len(items)-startIdx)
		for j := startIdx; j < len(items); j++ {
			reqs = append(reqs, stqueue.AckLeaseReq{
				ItemIDHash: items[j].ItemIDHash,
				LeaseToken: items[j].LeaseToken,
				ClientID:   s.opts.clientID,
			})
		}
		s.unclaimItemsBestEffort(context.WithoutCancel(ctx), ptr, reqs, parkWakeAtMS, 0)
	}

	for idx, ci := range items {
		qi, err := DecodeClaimedItem(ci)
		if err != nil {
			if remainingPreReserved > 0 {
				remainingPreReserved--
				sem.Release(1)
			}
			s.opts.log.Error("ssqueue: failed to decode claimed item payload", "error", err, "item_hash", ci.ItemIDHash.String())
			_ = s.client.AckLease(context.WithoutCancel(ctx), stqueue.AckLeaseReq{
				ItemIDHash: ci.ItemIDHash,
				LeaseToken: ci.LeaseToken,
				ClientID:   s.opts.clientID,
			})
			continue
		}
		slot := ci.Pointer.Slot()

		now := s.clock.Now()

		// 1. Check AllowQueues / DenyQueues / ExclusiveAccounts.
		if !s.isItemAllowedByFilters(ctx, qi, qopts) {
			unclaimRemaining(idx, now.Add(queue.PartitionRequeueExtension).UnixMilli())
			return
		}

		// 2a. Check replicated scope pause (unclaim without parking so
		// UnpauseScope resumes immediately). In cluster mode, ClaimBatch apply
		// on the primary already enforces scope pauses (D11), avoiding 4 extra
		// client-side IsScopePaused RPCs per item.
		if !isCluster && s.isPointerScopePaused(ctx, ptr) {
			unclaimRemaining(idx, 0)
			return
		}

		// 2b. Check external PartitionPausedGetter (from queueProcessor or shard options).
		if s.isItemPaused(ctx, qi, qopts) {
			unclaimRemaining(idx, now.Add(queue.PartitionPausedRequeueExtension).UnixMilli())
			return
		}

		// 3. Check migration lock (cached per FunctionID within this batch).
		scope := queue.ScopeFromQueueItem(qi)
		if lockUntil, err := checkMigrationLock(scope); err == nil && lockUntil != nil && lockUntil.After(now) {
			unclaimRemaining(idx, lockUntil.UnixMilli())
			return
		}

		// 4. Acquire 1 local worker semaphore slot before constraint check / dispatch
		// (or consume an already pre-reserved slot in cluster mode).
		if remainingPreReserved > 0 {
			remainingPreReserved--
		} else if sem != nil && !sem.TryAcquire(1) {
			unclaimRemaining(idx, 0)
			return
		}
		releaseSem := func() {
			if sem != nil {
				sem.Release(1)
			}
		}

		// 5. Run Constraint API check (if CapacityManager is wired on QueueProcessor).
		var capLease *queue.CapacityLease
		if hasQP && qp.Options() != nil && qp.Options().CapacityManager != nil && queueNameForItem(qi) == "" {
			backlog := queue.ItemBacklog(ctx, qi)
			sp := queue.ItemShadowPartition(ctx, qi)
			constraints := qp.Options().PartitionConstraintConfigGetter(ctx, sp.Identifier())

			res, err := qp.ItemLeaseConstraintCheck(ctx, &sp, &backlog, constraints, &qi, now)
			if err != nil {
				releaseSem()
				s.opts.log.Error("ssqueue: constraint check failed", "error", err, "item_id", qi.ID)
				unclaimRemaining(idx, now.Add(time.Second).UnixMilli())
				return
			}
			if res.LimitingConstraint != enums.QueueConstraintNotLimited {
				releaseSem()
				wakeAtMS := wakeAtMSForConstraint(now, res.LimitingConstraint, res.RetryAfter)
				unclaimRemaining(idx, wakeAtMS)
				return
			}
			capLease = res.CapacityLease
		}

		// 6. Confirm the provisional lease (clears awaitingConfirm deferral on readyHub).
		// In cluster mode ClaimWork is always provisional (D5), so every item is
		// confirmed even when CapacityManager is nil. Use the server-committed
		// lease expiry rather than recomputing from the local clock (D11).
		if ci.Provisional || isCluster {
			confirmedExpiryMS, err := s.client.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: ci.ItemIDHash,
				LeaseToken: ci.LeaseToken,
				LeaseTTLMS: s.opts.leaseTTL.Milliseconds(),
				ClientID:   s.opts.clientID,
			})
			if err != nil {
				releaseSem()
				s.releaseCapacityLeaseBestEffort(qp, hasQP, qi, capLease)
				continue
			}

			confirmedLeaseID := EncodeLeaseID(confirmedExpiryMS, slot, ci.LeaseToken)
			qi.LeaseID = &confirmedLeaseID
		}

		// 7. Dispatch to queueProcessor worker pool. Once Dispatch succeeds,
		// worker.go owns releasing rt.WorkerSemaphore on ProcessItem exit.
		_, err = rt.Dispatch(ctx, queue.ProcessItem{
			I:                   qi,
			Priority:            priorityFromWeight(resp.Priority),
			CapacityLease:       capLease,
			ConditionalTraceCtx: context.WithoutCancel(ctx),
		})
		if err != nil {
			releaseSem()
			s.releaseCapacityLeaseBestEffort(qp, hasQP, qi, capLease)
			unclaimRemaining(idx, 0)
			return
		}
	}
}

func (s *Shard) isItemAllowedByFilters(ctx context.Context, qi queue.QueueItem, qopts *queue.QueueOptions) bool {
	check := func(o *queue.QueueOptions) bool {
		if o == nil {
			return true
		}
		part := queue.ItemPartition(ctx, qi)
		matches := func(pattern string) bool {
			return pattern == part.Queue() || (strings.HasSuffix(pattern, "*") && strings.HasPrefix(part.Queue(), strings.TrimSuffix(pattern, "*")))
		}
		if len(o.AllowQueues) > 0 && !slices.ContainsFunc(o.AllowQueues, matches) {
			return false
		}
		if len(o.DenyQueues) > 0 && slices.ContainsFunc(o.DenyQueues, matches) {
			return false
		}
		return true
	}
	if !check(qopts) {
		return false
	}
	if s.qopts != qopts && !check(s.qopts) {
		return false
	}
	return true
}

func (s *Shard) isPointerScopePaused(ctx context.Context, ptr stqueue.PointerKey) bool {
	for _, check := range [...]struct {
		level uint8
		id    [16]byte
	}{
		{stqueue.ScopeLevelL4, ptr.Scope.L4},
		{stqueue.ScopeLevelL3, ptr.Scope.L3},
		{stqueue.ScopeLevelL2, ptr.Scope.L2},
		{stqueue.ScopeLevelL1, ptr.Scope.L1},
	} {
		if paused, err := s.client.IsScopePaused(ctx, check.level, check.id); err == nil && paused {
			return true
		}
	}
	return false
}

func (s *Shard) isItemPaused(ctx context.Context, qi queue.QueueItem, qopts *queue.QueueOptions) bool {
	if qi.FunctionID == uuid.Nil || queueNameForItem(qi) != "" {
		return false
	}
	if qopts != nil && qopts.PartitionPausedGetter != nil && qopts.PartitionPausedGetter(ctx, qi.FunctionID).Paused {
		return true
	}
	if s.qopts != nil && s.qopts != qopts && s.qopts.PartitionPausedGetter != nil && s.qopts.PartitionPausedGetter(ctx, qi.FunctionID).Paused {
		return true
	}
	return false
}

func (s *Shard) releaseCapacityLeaseBestEffort(qp queue.QueueProcessor, hasQP bool, qi queue.QueueItem, capLease *queue.CapacityLease) {
	if !hasQP || capLease == nil || qp.Options() == nil || qp.Options().CapacityManager == nil {
		return
	}
	_, _ = qp.Options().CapacityManager.Release(context.Background(), &constraintapi.CapacityReleaseRequest{
		AccountID:      qi.Data.Identifier.AccountID,
		IdempotencyKey: qi.ID,
		LeaseID:        capLease.LeaseID,
		Source: constraintapi.LeaseSource{
			Location:          constraintapi.CallerLocationItemLease,
			Service:           constraintapi.ServiceExecutor,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
		LeaseIssuedAt: time.UnixMilli(capLease.IssuedAtMS),
	})
}

func wakeAtMSForConstraint(now time.Time, c enums.QueueConstraint, retryAfter time.Time) int64 {
	if !retryAfter.IsZero() && retryAfter.After(now) {
		return retryAfter.UnixMilli()
	}
	switch c {
	case enums.QueueConstraintThrottle:
		return now.Add(queue.PartitionThrottleLimitRequeueExtension).UnixMilli()
	case enums.QueueConstraintSemaphore:
		return now.Add(queue.PartitionSemaphoreLimitRequeueExtension).UnixMilli()
	default:
		return now.Add(queue.PartitionConcurrencyLimitRequeueExtension).UnixMilli()
	}
}

// priorityFromWeight maps a readyHub weight (1..65535, default 100) to
// queue.PriorityMax (0) .. queue.PriorityMin (9) for RunInfo reporting.
func priorityFromWeight(weight uint16) uint {
	if weight == 0 || weight == DefaultPriorityWeight {
		return queue.PriorityDefault
	}
	if weight >= 1000 {
		return queue.PriorityMax
	}
	if weight > DefaultPriorityWeight {
		return 2
	}
	if weight <= 10 {
		return queue.PriorityMin
	}
	return 7
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
