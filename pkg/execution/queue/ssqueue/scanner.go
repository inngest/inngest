package ssqueue

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/queue"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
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

		s.processClaimedBatch(ctx, rt, qp, hasQP, qopts, resp)
	}
}

func (s *Shard) processClaimedBatch(
	ctx context.Context,
	rt queue.QueueScannerRuntime,
	qp queue.QueueProcessor,
	hasQP bool,
	qopts *queue.QueueOptions,
	resp ClaimWorkResp,
) {
	items := resp.Items
	ptr := resp.Pointer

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
		// UnpauseScope resumes immediately).
		if s.isPointerScopePaused(ptr) {
			unclaimRemaining(idx, 0)
			return
		}

		// 2b. Check external PartitionPausedGetter (from queueProcessor or shard options).
		if s.isItemPaused(ctx, qi, qopts) {
			unclaimRemaining(idx, now.Add(queue.PartitionPausedRequeueExtension).UnixMilli())
			return
		}

		// 3. Check migration lock.
		scope := queue.ScopeFromQueueItem(qi)
		if lockUntil, err := s.IsMigrationLocked(ctx, scope); err == nil && lockUntil != nil && lockUntil.After(now) {
			unclaimRemaining(idx, lockUntil.UnixMilli())
			return
		}

		// 4. Acquire 1 local worker semaphore slot before constraint check / dispatch.
		if rt.WorkerSemaphore != nil && !rt.WorkerSemaphore.TryAcquire(1) {
			unclaimRemaining(idx, 0)
			return
		}
		releaseSem := func() {
			if rt.WorkerSemaphore != nil {
				rt.WorkerSemaphore.Release(1)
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
		// When CapacityManager is nil, ClaimWork already acquired a confirmed lease
		// with full LeaseTTLMS, skipping an extra per-item WAL fsync round-trip.
		if ci.Provisional {
			if err := s.client.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: ci.ItemIDHash,
				LeaseToken: ci.LeaseToken,
				LeaseTTLMS: s.opts.leaseTTL.Milliseconds(),
				ClientID:   s.opts.clientID,
			}); err != nil {
				releaseSem()
				s.releaseCapacityLeaseBestEffort(qp, hasQP, qi, capLease)
				continue
			}

			confirmedExpiryMS := s.clock.NowMS() + s.opts.leaseTTL.Milliseconds()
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

func (s *Shard) isPointerScopePaused(ptr stqueue.PointerKey) bool {
	return s.client.IsScopePaused(stqueue.ScopeLevelL4, ptr.Scope.L4) ||
		s.client.IsScopePaused(stqueue.ScopeLevelL3, ptr.Scope.L3) ||
		s.client.IsScopePaused(stqueue.ScopeLevelL2, ptr.Scope.L2) ||
		s.client.IsScopePaused(stqueue.ScopeLevelL1, ptr.Scope.L1)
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
