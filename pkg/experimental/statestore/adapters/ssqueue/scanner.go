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
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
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

	if nodeClusterClient, isNodeCluster := s.client.(NodeClusterQueueClient); isNodeCluster {
		return s.runClusterNodeScanner(ctx, rt, qp, hasQP, qopts, nodeClusterClient)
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

		// never reserve WorkerSemaphore slots across parked ClaimWork RPCs: idle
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

		// Cluster ClaimWork is always provisional on the wire so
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

func uniqueNodeIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || slices.Contains(out, id) {
			continue
		}
		out = append(out, id)
	}
	return out
}

type primaryNodeRefresher interface {
	RefreshQueuePrimaryNodeIDs(ctx context.Context) ([]string, error)
}

func (s *Shard) runClusterNodeScanner(
	ctx context.Context,
	rt queue.QueueScannerRuntime,
	qp queue.QueueProcessor,
	hasQP bool,
	qopts *queue.QueueOptions,
	nodeClient NodeClusterQueueClient,
) error {
	parkSlice := defaultClusterClaimWorkParkSlice
	if s.opts.claimPollTimeoutSet && s.opts.claimPollTimeout > 0 {
		parkSlice = min(s.opts.claimPollTimeout, defaultClusterClaimWorkParkSlice)
	}

	refresher, hasRefresher := nodeClient.(primaryNodeRefresher)

	var wg sync.WaitGroup
	active := make(map[string]context.CancelFunc)
	reconcileWake := make(chan struct{}, 1)
	triggerReconcile := func() {
		select {
		case reconcileWake <- struct{}{}:
		default:
		}
	}

	reconcile := func(forceRefresh bool) {
		var rawNodes []string
		if forceRefresh && hasRefresher {
			refCtx, refCancel := context.WithTimeout(ctx, 2*time.Second)
			nodes, err := refresher.RefreshQueuePrimaryNodeIDs(refCtx)
			refCancel()
			if len(nodes) > 0 || err == nil {
				rawNodes = nodes
			} else {
				rawNodes = nodeClient.QueuePrimaryNodeIDs()
			}
		} else {
			rawNodes = nodeClient.QueuePrimaryNodeIDs()
		}
		desired := uniqueNodeIDs(rawNodes)
		desiredSet := make(map[string]struct{}, len(desired))
		for _, nodeID := range desired {
			desiredSet[nodeID] = struct{}{}
			if _, ok := active[nodeID]; !ok {
				nodeCtx, nodeCancel := context.WithCancel(ctx)
				active[nodeID] = nodeCancel
				wg.Add(1)
				go func(nid string, nctx context.Context) {
					defer wg.Done()
					s.runClusterNodeLoop(nctx, rt, qp, hasQP, qopts, nodeClient, nid, parkSlice, triggerReconcile)
				}(nodeID, nodeCtx)
			}
		}
		for nodeID, cancelFn := range active {
			if _, ok := desiredSet[nodeID]; !ok {
				cancelFn()
				delete(active, nodeID)
			}
		}
	}

	firstAttempt := true
	for {
		if ctx.Err() != nil {
			return nil
		}
		reconcile(!firstAttempt)
		firstAttempt = false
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
			reconcile(true)
		case <-reconcileWake:
			reconcile(true)
		}
	}
}

func (s *Shard) runClusterNodeLoop(
	ctx context.Context,
	rt queue.QueueScannerRuntime,
	qp queue.QueueProcessor,
	hasQP bool,
	qopts *queue.QueueOptions,
	nodeClient NodeClusterQueueClient,
	nodeID string,
	parkSlice time.Duration,
	triggerReconcile func(),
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

		// Never reserve WorkerSemaphore slots across parked ClaimWorkNode RPCs:
		// idle nodes would otherwise starve hot nodes when freeSlots < numNodes.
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

		resp, err := nodeClient.ClaimWorkNode(ctx, ClaimWorkNodeReq{
			NodeID:      nodeID,
			MaxItems:    maxItems,
			LookaheadMS: 0,
			LeaseTTLMS:  s.opts.provisionalLeaseTTL.Milliseconds(),
			Provisional: true,
			OwnerID:     s.ownerID,
			Seq:         s.claimSeq.Add(1),
			ClientID:    s.opts.clientID,
			Timeout:     parkSlice,
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			var backoff time.Duration
			switch {
			case errors.Is(err, statestore.ErrLimitExceeded):
				s.opts.log.Debug("ssqueue: cluster ClaimWorkNode rate/waiter limited; backing off",
					"error", err, "shard", s.Name(), "node_id", nodeID)
				backoff = limitExceededBackoff()
			case errors.Is(err, stqueue.ErrClosed):
				s.opts.log.Warn("ssqueue: remote ClaimWorkNode returned closed; triggering reconcile",
					"error", err, "shard", s.Name(), "node_id", nodeID)
				triggerReconcile()
				backoff = defaultClusterClosedRetryBackoff
			default:
				s.opts.log.Error("ssqueue: cluster ClaimWorkNode failed; triggering reconcile",
					"error", err, "shard", s.Name(), "node_id", nodeID)
				triggerReconcile()
				backoff = defaultClusterClosedRetryBackoff
			}
			if err := sleepWithContext(ctx, backoff); err != nil {
				return
			}
			continue
		}
		if len(resp.Items) == 0 {
			if resp.PrimaryShardCount == 0 {
				// Node hosts no open primary Queue shards (drained or stepped
				// down); refresh routing immediately and back off briefly so we
				// do not spin while reconcile stops this worker.
				triggerReconcile()
				if err := sleepWithContext(ctx, defaultClusterClosedRetryBackoff); err != nil {
					return
				}
			}
			continue
		}

		s.processClaimedBatch(ctx, rt, qp, hasQP, qopts, resp.ClaimWorkResp, true)
	}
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

	type preparedItem struct {
		ci           stqueue.ClaimedItem
		qi           queue.QueueItem
		slot         uint16
		capLease     *queue.CapacityLease
		needsConfirm bool
		skipped      bool
	}
	ready := make([]preparedItem, 0, len(items))
	releaseSem := func() {
		if sem != nil {
			sem.Release(1)
		}
	}

	// Phase 1: run per-item decode, filter, pause, migration, semaphore, and
	// constraint checks before confirming leases in a single batch RPC.
	hasCapMgr := hasQP && qp.Options() != nil && qp.Options().CapacityManager != nil
	batchStart := s.clock.Now()
	for idx, ci := range items {
		// Guard against provisional lease expiry during slow sequential
		// ItemLeaseConstraintCheck RPCs: once half the provisional TTL has
		// elapsed and at least one item is ready, unclaim the remaining tail
		// and jump to Phase 2 so already-checked items confirm in time.
		if hasCapMgr && len(ready) > 0 && s.opts.provisionalLeaseTTL > 0 && s.clock.Now().Sub(batchStart) >= s.opts.provisionalLeaseTTL/2 {
			unclaimRemaining(idx, 0)
			break
		}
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
			break
		}

		// 2a. Check replicated scope pause (unclaim without parking so
		// UnpauseScope resumes immediately; fail closed on RPC error). In
		// cluster mode, ClaimBatch apply on the primary already enforces scope
		// pauses, avoiding 4 extra client-side IsScopePaused RPCs per item.
		// finalize pointers are immune to scope pause.
		if !isCluster && !stqueue.IsFinalizePointer(ptr) {
			paused, pauseErr := s.isPointerScopePaused(ctx, ptr)
			if pauseErr != nil {
				s.opts.log.Warn("ssqueue: scope pause check failed; unclaiming batch (fail-closed)",
					"error", pauseErr,
				)
				unclaimRemaining(idx, now.Add(time.Second).UnixMilli())
				break
			}
			if paused {
				unclaimRemaining(idx, 0)
				break
			}
		}

		// 2b. Check external PartitionPausedGetter (from queueProcessor or shard options).
		// finalize jobs are immune so paused functions still release manual semaphores.
		if !isFinalize && s.isItemPaused(ctx, qi, qopts) {
			unclaimRemaining(idx, now.Add(queue.PartitionPausedRequeueExtension).UnixMilli())
			break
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
				break
			}
			if lockUntil != nil && lockUntil.After(now) {
				unclaimRemaining(idx, lockUntil.UnixMilli())
				break
			}
		}

		// 4. Acquire 1 local worker semaphore slot right before constraint check /
		// ConfirmLease / dispatch. Any excess items that cannot acquire a slot
		// are immediately unclaimed without parking (ParkTTLMS: 0) so they return
		// to the ready pool immediately.
		if sem != nil && !sem.TryAcquire(1) {
			unclaimRemaining(idx, 0)
			break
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
				break
			}
			if res.LimitingConstraint != enums.QueueConstraintNotLimited {
				releaseSem()
				wakeAtMS := wakeAtMSForConstraint(now, res.LimitingConstraint, res.RetryAfter)
				unclaimRemaining(idx, wakeAtMS)
				break
			}
			capLease = res.CapacityLease
		}

		// In cluster mode ClaimWork is always provisional, so every item is
		// confirmed even when CapacityManager is nil.  in embedded mode with
		// CapacityManager == nil, non-provisional FinalizeOnEmpty Start items must
		// still run ConfirmLease so queueengine.Table opts the run into runTracker.
		needsConfirm := ci.Provisional || isCluster ||
			(ci.Flags&stqueue.ItemFlagFinalizeOnEmpty != 0 && ci.Flags&stqueue.ItemFlagFinalize == 0)

		ready = append(ready, preparedItem{
			ci:           ci,
			qi:           qi,
			slot:         slot,
			capLease:     capLease,
			needsConfirm: needsConfirm,
		})
	}

	if len(ready) == 0 {
		return
	}

	// Phase 2: Confirm provisional leases in one batch RPC + WAL record so
	// awaitingConfirm clears on readyHub in a single apply pass.
	confirmIdx := make([]int, 0, len(ready))
	confirmReqs := make([]stqueue.ConfirmLeaseReq, 0, len(ready))
	leaseTTLMS := s.opts.leaseTTL.Milliseconds()
	for i := range ready {
		if !ready[i].needsConfirm {
			continue
		}
		confirmIdx = append(confirmIdx, i)
		confirmReqs = append(confirmReqs, stqueue.ConfirmLeaseReq{
			ItemIDHash: ready[i].ci.ItemIDHash,
			LeaseToken: ready[i].ci.LeaseToken,
			LeaseTTLMS: leaseTTLMS,
			ClientID:   s.opts.clientID,
		})
	}

	if len(confirmReqs) > 0 {
		var (
			toUnclaim    []stqueue.AckLeaseReq
			checkCtx     context.Context
			cancelCheck  context.CancelFunc
			probeAborted bool
		)
		for start := 0; start < len(confirmReqs); start += stqueue.MaxLeaseBatchItems {
			end := min(start+stqueue.MaxLeaseBatchItems, len(confirmReqs))
			confirmResp, batchErr := s.client.ConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
				Items: confirmReqs[start:end],
			})
			// Rolling-upgrade fallback: older servers reject MsgQueueConfirmLeaseBatch
			// with ErrInvalidMessage; fall back to per-item ConfirmLease for this chunk
			// instead of spinning in a claim/unclaim loop.
			if batchErr != nil && errors.Is(batchErr, cluster.ErrInvalidMessage) {
				fallbackResults := make([]stqueue.ConfirmLeaseItemResult, end-start)
				for k := 0; k < end-start; k++ {
					exp, err := s.client.ConfirmLease(ctx, confirmReqs[start+k])
					fallbackResults[k] = stqueue.ConfirmLeaseItemResult{
						LeaseExpiresAtMS: exp,
						Err:              err,
					}
				}
				confirmResp = stqueue.ConfirmLeaseBatchResp{Results: fallbackResults}
				batchErr = nil
			}
			for k := 0; k < end-start; k++ {
				p := &ready[confirmIdx[start+k]]
				var (
					confirmedExpiryMS int64
					itemErr           error
				)
				if batchErr != nil {
					itemErr = batchErr
				} else if k < len(confirmResp.Results) {
					confirmedExpiryMS = confirmResp.Results[k].LeaseExpiresAtMS
					itemErr = confirmResp.Results[k].Err
				} else {
					itemErr = stqueue.ErrMutationOutcomeUnknown
				}

				if itemErr != nil {
					// an error that also matches ErrMutationOutcomeUnknown came after
					// the confirm was in the WAL, so it is never a definitive reject.
					definitiveReject := !errors.Is(itemErr, stqueue.ErrMutationOutcomeUnknown) &&
						(errors.Is(itemErr, stqueue.ErrInvalidLease) ||
							errors.Is(itemErr, stqueue.ErrNotFound) ||
							errors.Is(itemErr, stqueue.ErrCanceled) ||
							errors.Is(itemErr, stqueue.ErrArenaFull))
					confirmed := false
					if !definitiveReject && !probeAborted {
						if checkCtx == nil {
							checkCtx, cancelCheck = confirmCheckCtx(ctx)
						}
						if checkCtx.Err() != nil {
							probeAborted = true
						} else {
							ptrCopy := ptr
							stored, getErr := s.client.GetItem(checkCtx, stqueue.GetItemReq{
								ItemIDHash: p.ci.ItemIDHash,
								Pointer:    &ptrCopy,
								GroupScope: ptr.Scope.L4,
							})
							if getErr != nil {
								if checkCtx.Err() != nil || isConfirmProbeAbortErr(getErr) {
									probeAborted = true
								}
							} else if !stored.Provisional && stored.LeaseToken == p.ci.LeaseToken {
								if p.ci.Provisional {
									confirmedExpiryMS = stored.LeaseExpiresAtMS
									confirmed = true
								} else if insp, inspErr := s.client.InspectRun(checkCtx, ptr.Scope.L4, p.ci.GroupID); inspErr == nil && insp.Tracked {
									confirmedExpiryMS = stored.LeaseExpiresAtMS
									confirmed = true
								} else if inspErr != nil && (checkCtx.Err() != nil || isConfirmProbeAbortErr(inspErr)) {
									probeAborted = true
								}
							}
						}
					}
					if !confirmed {
						p.skipped = true
						releaseSem()
						// Since rt.Dispatch will not run, Execute() never started for this attempt
						// and qi still owns its manual semaphores; always force-release them.
						s.releaseCapacityLeaseBestEffort(qp, hasQP, p.qi, p.capLease, hasManualSemaphore(p.qi.Data.Semaphores))
						// best-effort unclaim without parking unless the lease was already
						// rejected as invalid/missing/canceled so we do not orphan a live lease.
						if !errors.Is(itemErr, stqueue.ErrInvalidLease) &&
							!errors.Is(itemErr, stqueue.ErrNotFound) &&
							!errors.Is(itemErr, stqueue.ErrCanceled) {
							toUnclaim = append(toUnclaim, stqueue.AckLeaseReq{
								ItemIDHash: p.ci.ItemIDHash,
								LeaseToken: p.ci.LeaseToken,
								ClientID:   s.opts.clientID,
							})
						}
						continue
					}
				}

				confirmedLeaseID := EncodeLeaseID(confirmedExpiryMS, p.slot, p.ci.LeaseToken)
				p.qi.LeaseID = &confirmedLeaseID
			}
		}
		if cancelCheck != nil {
			cancelCheck()
		}
		if len(toUnclaim) > 0 {
			unclaimCtx, cancelUnclaim := freshCheckCtx(ctx)
			s.unclaimItemsBestEffort(unclaimCtx, ptr, toUnclaim, 0, 0)
			cancelUnclaim()
		}
	}

	// Phase 3: Dispatch confirmed/ready items to the worker pool. Once Dispatch
	// succeeds, worker.go owns releasing rt.WorkerSemaphore on ProcessItem exit.
	for i := range ready {
		if ready[i].skipped {
			continue
		}
		_, err := rt.Dispatch(ctx, queue.ProcessItem{
			I:                   ready[i].qi,
			Priority:            priorityFromWeight(resp.Priority),
			CapacityLease:       ready[i].capLease,
			ConditionalTraceCtx: context.WithoutCancel(ctx),
		})
		if err != nil {
			unclaimReqs := make([]stqueue.AckLeaseReq, 0, len(ready)-i)
			for j := i; j < len(ready); j++ {
				if ready[j].skipped {
					continue
				}
				releaseSem()
				s.releaseCapacityLeaseBestEffort(qp, hasQP, ready[j].qi, ready[j].capLease, hasManualSemaphore(ready[j].qi.Data.Semaphores))
				unclaimReqs = append(unclaimReqs, stqueue.AckLeaseReq{
					ItemIDHash: ready[j].ci.ItemIDHash,
					LeaseToken: ready[j].ci.LeaseToken,
					ClientID:   s.opts.clientID,
				})
			}
			s.unclaimItemsBestEffort(context.WithoutCancel(ctx), ptr, unclaimReqs, 0, 0)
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

// isConfirmProbeAbortErr reports whether a Phase 2 confirm-recovery GetItem /
// InspectRun error indicates a shard-wide, context, or transport failure rather
// than a per-item absence/cancellation so probing stops immediately.
func isConfirmProbeAbortErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, stqueue.ErrNotFound) ||
		errors.Is(err, stqueue.ErrCanceled) ||
		errors.Is(err, stqueue.ErrInvalidArg) {
		return false
	}
	return true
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
