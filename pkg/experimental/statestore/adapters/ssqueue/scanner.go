package ssqueue

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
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
			var backoff time.Duration
			if errors.Is(err, statestore.ErrLimitExceeded) {
				s.opts.log.Debug("ssqueue: ClaimWork rate/waiter limited; backing off", "error", err, "shard", s.Name())
				backoff = limitExceededBackoff()
			} else {
				s.opts.log.Error("ssqueue: ClaimWork failed", "error", err, "shard", s.Name())
				backoff = 25 * time.Millisecond
			}
			if err := sleepWithContext(ctx, backoff); err != nil {
				return nil
			}
			continue
		}
		if len(resp.Items) == 0 {
			continue
		}

		s.processClaimedBatch(ctx, rt, qp, hasQP, qopts, resp, false)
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
	parkSlice := defaultClusterClaimWorkParkSlice
	if s.opts.claimPollTimeoutSet && s.opts.claimPollTimeout > 0 {
		parkSlice = min(s.opts.claimPollTimeout, defaultClusterClaimWorkParkSlice)
	}

	var wg sync.WaitGroup
	active := make(map[uint32]context.CancelFunc)

	reconcile := func() {
		desired := uniqueShardIDs(clusterClient.QueueShardIDs())
		desiredSet := make(map[uint32]struct{}, len(desired))
		for _, sid := range desired {
			desiredSet[sid] = struct{}{}
			if _, ok := active[sid]; !ok {
				shardCtx, shardCancel := context.WithCancel(ctx)
				active[sid] = shardCancel
				wg.Add(1)
				go func(id uint32, sctx context.Context) {
					defer wg.Done()
					s.runClusterShardLoop(sctx, rt, qp, hasQP, qopts, id, parkSlice)
				}(sid, shardCtx)
			}
		}
		for sid, cancelFn := range active {
			if _, ok := desiredSet[sid]; !ok {
				cancelFn()
				delete(active, sid)
			}
		}
	}

	for {
		if ctx.Err() != nil {
			return nil
		}
		reconcile()
		if len(active) > 0 {
			break
		}
		if err := sleepWithContext(ctx, defaultClusterClosedRetryBackoff); err != nil {
			return nil
		}
	}

	refreshTicker := time.NewTicker(defaultClusterShardRefreshInterval)
	defer refreshTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			for _, cancelFn := range active {
				cancelFn()
			}
			wg.Wait()
			return nil
		case <-refreshTicker.C:
			reconcile()
		}
	}
}

func (s *Shard) runClusterShardLoop(
	ctx context.Context,
	rt queue.QueueScannerRuntime,
	qp queue.QueueProcessor,
	hasQP bool,
	qopts *queue.QueueOptions,
	shardID uint32,
	parkSlice time.Duration,
) {
	sem := rt.WorkerSemaphore
	batchCap := s.opts.claimBatchSize
	if batchCap < 1 {
		batchCap = 1
	}

	for {
		if ctx.Err() != nil {
			return
		}

		// Never hold WorkerSemaphore slots across parked ClaimWork RPCs: idle
		// shards would otherwise starve hot shards when freeSlots < numShards.
		// When saturated, block cleanly on Acquire+Release to wake as soon as a
		// worker finishes without busy-spinning, then claim provisionally with
		// zero slots held and TryAcquire per item inside processClaimedBatch.
		maxItems := batchCap
		if sem != nil {
			avail := sem.Available()
			if avail <= 0 {
				if err := sem.Acquire(ctx, 1); err != nil {
					return
				}
				sem.Release(1)
				avail = sem.Available()
			}
			maxItems = min(batchCap, max(1, int(avail)))
		}

		// Cluster ClaimWork is always provisional on the wire (Stage 5 D5) so
		// lost responses expire within the 2s provisional TTL even when
		// CapacityManager is nil.
		resp, err := s.client.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:    maxItems,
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
			if ctx.Err() != nil {
				return
			}
			var backoff time.Duration
			switch {
			case errors.Is(err, statestore.ErrLimitExceeded):
				s.opts.log.Debug("ssqueue: cluster ClaimWork rate/waiter limited; backing off",
					"error", err, "shard", s.Name(), "queue_shard_id", shardID)
				backoff = limitExceededBackoff()
			case errors.Is(err, stqueue.ErrClosed):
				s.opts.log.Warn("ssqueue: remote ClaimWork returned closed; backing off",
					"error", err, "shard", s.Name(), "queue_shard_id", shardID)
				backoff = defaultClusterClosedRetryBackoff
			default:
				s.opts.log.Error("ssqueue: cluster ClaimWork failed",
					"error", err, "shard", s.Name(), "queue_shard_id", shardID)
				backoff = defaultClusterClosedRetryBackoff
			}
			if err := sleepWithContext(ctx, backoff); err != nil {
				return
			}
			continue
		}
		if len(resp.Items) == 0 {
			continue
		}

		s.processClaimedBatch(ctx, rt, qp, hasQP, qopts, resp, true)
	}
}

func limitExceededBackoff() time.Duration {
	// Jittered 250ms..1s backoff when ClaimWork hits server waiter/rate limits.
	return 250*time.Millisecond + time.Duration(rand.IntN(751))*time.Millisecond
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

// processClaimedBatch checks constraint capacity after ClaimWork leases the
// items.  if a constraint blocks an item, it calls UnclaimAndPark to return
// that item and the rest of the batch and set the bucket's retry time.
// without a capacity manager, it skips the capacity check and still confirms
// provisional leases before dispatch.
func (s *Shard) processClaimedBatch(
	ctx context.Context,
	rt queue.QueueScannerRuntime,
	qp queue.QueueProcessor,
	hasQP bool,
	qopts *queue.QueueOptions,
	resp ClaimWorkResp,
	isCluster bool,
) {
	items := resp.Items
	ptr := resp.Pointer
	sem := rt.WorkerSemaphore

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
		if stqueue.IsFinalizePointer(ptr) {
			parkWakeAtMS = 0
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
			// NEVER AckLease / delete undecodable items: during a rolling deploy
			// an older binary may encounter payloads written by a newer binary
			// (e.g. a new enum value). Unclaim with a short park backoff so the
			// item stays intact in the queue for a newer binary to process.
			const decodeFailureParkTTLMS int64 = 2_000
			nowMS := s.clock.NowMS()
			parkWakeAtMS := nowMS + decodeFailureParkTTLMS
			parkTTLMS := decodeFailureParkTTLMS
			if stqueue.IsFinalizePointer(ptr) {
				parkWakeAtMS = 0
				parkTTLMS = 0
			}
			s.opts.log.Warn("ssqueue: failed to decode claimed item payload; unclaiming with short park backoff",
				"error", err,
				"item_hash", ci.ItemIDHash.String(),
				"park_ttl_ms", parkTTLMS,
			)
			s.unclaimItemsBestEffort(context.WithoutCancel(ctx), ptr, []stqueue.AckLeaseReq{{
				ItemIDHash: ci.ItemIDHash,
				LeaseToken: ci.LeaseToken,
				ClientID:   s.opts.clientID,
			}}, parkWakeAtMS, parkTTLMS)
			continue
		}
		slot := ci.Pointer.Slot()

		now := s.clock.Now()

		isFinalize := qi.Data.Kind == queue.KindFinalize || stqueue.IsFinalizePointer(ptr)

		// 1. Check AllowQueues / DenyQueues / ExclusiveAccounts.
		if !s.isItemAllowedByFilters(ctx, qi, qopts) {
			parkWakeAtMS := now.Add(queue.PartitionRequeueExtension).UnixMilli()
			if isFinalize {
				parkWakeAtMS = 0
			}
			unclaimRemaining(idx, parkWakeAtMS)
			return
		}

		// 2a. Check replicated scope pause (unclaim without parking so
		// UnpauseScope resumes immediately; fail closed on RPC error). In
		// cluster mode, ClaimBatch apply on the primary already enforces scope
		// pauses (D11), avoiding 4 extra client-side IsScopePaused RPCs per item.
		// finalize pointers are immune to scope pause.
		if !isCluster && !stqueue.IsFinalizePointer(ptr) {
			paused, pauseErr := s.isPointerScopePaused(ctx, ptr)
			if pauseErr != nil {
				s.opts.log.Warn("ssqueue: scope pause check failed; unclaiming batch (fail-closed)",
					"error", pauseErr,
				)
				unclaimRemaining(idx, now.Add(time.Second).UnixMilli())
				return
			}
			if paused {
				unclaimRemaining(idx, 0)
				return
			}
		}

		// 2b. Check external PartitionPausedGetter (from queueProcessor or shard options).
		// finalize jobs are immune so paused functions still release manual semaphores.
		if !isFinalize && s.isItemPaused(ctx, qi, qopts) {
			unclaimRemaining(idx, now.Add(queue.PartitionPausedRequeueExtension).UnixMilli())
			return
		}

		// 3. Check migration lock (cached per FunctionID within this batch).
		// Fail closed on KV errors rather than dispatching a potentially
		// migration-locked job.  finalize jobs are immune so finishing runs still
		// release manual semaphores during function migration.
		if !isFinalize {
			scope := queue.ScopeFromQueueItem(qi)
			lockUntil, migErr := checkMigrationLock(scope)
			if migErr != nil {
				s.opts.log.Warn("ssqueue: migration lock lookup failed; unclaiming batch (fail-closed)",
					"error", migErr,
					"function_id", scope.FunctionID.String(),
				)
				unclaimRemaining(idx, now.Add(time.Second).UnixMilli())
				return
			}
			if lockUntil != nil && lockUntil.After(now) {
				unclaimRemaining(idx, lockUntil.UnixMilli())
				return
			}
		}

		// 4. Acquire 1 local worker semaphore slot right before constraint check /
		// ConfirmLease / dispatch. Any excess items that cannot acquire a slot
		// are immediately unclaimed without parking (ParkTTLMS: 0) so they return
		// to the ready pool immediately.
		if sem != nil && !sem.TryAcquire(1) {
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
		if hasQP && qp.Options() != nil && qp.Options().CapacityManager != nil && queueNameForItem(qi) == "" && !isFinalize {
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
		// confirmed even when CapacityManager is nil.  in embedded mode with
		// CapacityManager == nil, non-provisional FinalizeOnEmpty Start items must
		// still run ConfirmLease so queueengine.Table opts the run into runTracker.
		// use the server-committed lease expiry rather than recomputing from the
		// local clock (D11).
		needsConfirm := ci.Provisional || isCluster ||
			(ci.Flags&stqueue.ItemFlagFinalizeOnEmpty != 0 && ci.Flags&stqueue.ItemFlagFinalize == 0)
		if needsConfirm {
			confirmedExpiryMS, err := s.client.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: ci.ItemIDHash,
				LeaseToken: ci.LeaseToken,
				LeaseTTLMS: s.opts.leaseTTL.Milliseconds(),
				ClientID:   s.opts.clientID,
			})
			if err != nil {
				// an error that also matches ErrMutationOutcomeUnknown came after
				// the confirm was in the WAL, so it is never a definitive reject.
				definitiveReject := !errors.Is(err, stqueue.ErrMutationOutcomeUnknown) &&
					(errors.Is(err, stqueue.ErrInvalidLease) ||
						errors.Is(err, stqueue.ErrNotFound) ||
						errors.Is(err, stqueue.ErrCanceled) ||
						errors.Is(err, stqueue.ErrArenaFull))
				confirmed := false
				if !definitiveReject {
					checkCtx, cancelCheck := confirmCheckCtx(ctx)
					ptrCopy := ptr
					stored, getErr := s.client.GetItem(checkCtx, stqueue.GetItemReq{
						ItemIDHash: ci.ItemIDHash,
						Pointer:    &ptrCopy,
						GroupScope: ptr.Scope.L4,
					})
					if getErr == nil && !stored.Provisional && stored.LeaseToken == ci.LeaseToken {
						if ci.Provisional {
							confirmedExpiryMS = stored.LeaseExpiresAtMS
							confirmed = true
						} else if insp, inspErr := s.client.InspectRun(checkCtx, ptr.Scope.L4, ci.GroupID); inspErr == nil && insp.Tracked {
							confirmedExpiryMS = stored.LeaseExpiresAtMS
							confirmed = true
						}
					}
					cancelCheck()
				}
				if !confirmed {
					releaseSem()
					// Since rt.Dispatch will not run, Execute() never started for this attempt
					// and qi still owns its manual semaphores; always force-release them.
					s.releaseCapacityLeaseBestEffort(qp, hasQP, qi, capLease, hasManualSemaphore(qi.Data.Semaphores))
					// best-effort unclaim without parking unless the lease was already
					// rejected as invalid/missing/canceled so we do not orphan a live lease.
					if !errors.Is(err, stqueue.ErrInvalidLease) &&
						!errors.Is(err, stqueue.ErrNotFound) &&
						!errors.Is(err, stqueue.ErrCanceled) {
						unclaimCtx, cancelUnclaim := freshCheckCtx(ctx)
						s.unclaimItemsBestEffort(unclaimCtx, ptr, []stqueue.AckLeaseReq{{
							ItemIDHash: ci.ItemIDHash,
							LeaseToken: ci.LeaseToken,
							ClientID:   s.opts.clientID,
						}}, 0, 0)
						cancelUnclaim()
					}
					continue
				}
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
			s.releaseCapacityLeaseBestEffort(qp, hasQP, qi, capLease, hasManualSemaphore(qi.Data.Semaphores))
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

func (s *Shard) isPointerScopePaused(ctx context.Context, ptr stqueue.PointerKey) (bool, error) {
	for _, check := range [...]struct {
		level uint8
		id    [16]byte
	}{
		{stqueue.ScopeLevelL4, ptr.Scope.L4},
		{stqueue.ScopeLevelL3, ptr.Scope.L3},
		{stqueue.ScopeLevelL2, ptr.Scope.L2},
		{stqueue.ScopeLevelL1, ptr.Scope.L1},
	} {
		paused, err := s.client.IsScopePaused(ctx, check.level, check.id)
		if err != nil {
			return false, err
		}
		if paused {
			return true, nil
		}
	}
	return false, nil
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

func hasManualSemaphore(sems []constraintapi.Semaphore) bool {
	for _, sem := range sems {
		if sem.Release == constraintapi.SemaphoreReleaseManual {
			return true
		}
	}
	return false
}

func confirmCheckCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil || ctx.Err() != nil {
		return context.WithTimeout(context.Background(), 2*time.Second)
	}
	return context.WithTimeout(ctx, 2*time.Second)
}

func (s *Shard) releaseCapacityLeaseBestEffort(
	qp queue.QueueProcessor,
	hasQP bool,
	qi queue.QueueItem,
	capLease *queue.CapacityLease,
	forceReleaseSemaphores bool,
) {
	if !hasQP || capLease == nil || qp.Options() == nil || qp.Options().CapacityManager == nil {
		return
	}
	_, _ = qp.Options().CapacityManager.Release(context.Background(), &constraintapi.CapacityReleaseRequest{
		AccountID:      qi.Data.Identifier.AccountID,
		IdempotencyKey: capLease.LeaseID.String(),
		LeaseID:        capLease.LeaseID,
		Source: constraintapi.LeaseSource{
			Location:          constraintapi.CallerLocationItemLease,
			Service:           constraintapi.ServiceExecutor,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
		LeaseIssuedAt:          time.UnixMilli(capLease.IssuedAtMS),
		ForceReleaseSemaphores: forceReleaseSemaphores,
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
