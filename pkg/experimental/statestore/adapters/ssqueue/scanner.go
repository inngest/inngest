package ssqueue

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/oklog/ulid/v2"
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

	s.wakeCoalescer.Wake(ctx, s.client, ptr.Scope.L4)
	if defScope.L4 != ptr.Scope.L4 {
		s.wakeCoalescer.Wake(ctx, s.client, defScope.L4)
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
	migCache := newMigrationLockCache(s.opts.migrationLockCacheTTL, defaultMigrationLockCacheMaxEntries)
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

		s.processClaimedBatch(ctx, rt, qp, hasQP, qopts, migCache, resp, false, nil)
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
	migCache := newMigrationLockCache(s.opts.migrationLockCacheTTL, defaultMigrationLockCacheMaxEntries)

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
					s.runClusterShardLoop(sctx, rt, qp, hasQP, qopts, migCache, id, parkSlice)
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
	migCache *migrationLockCache,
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

		s.processClaimedBatch(ctx, rt, qp, hasQP, qopts, migCache, resp, true, nil)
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
	migCache := newMigrationLockCache(s.opts.migrationLockCacheTTL, defaultMigrationLockCacheMaxEntries)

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
					s.runClusterNodeLoop(ctx, nctx, rt, qp, hasQP, qopts, migCache, nodeClient, nid, parkSlice, triggerReconcile)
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
	scannerCtx context.Context,
	nodeCtx context.Context,
	rt queue.QueueScannerRuntime,
	qp queue.QueueProcessor,
	hasQP bool,
	qopts *queue.QueueOptions,
	migCache *migrationLockCache,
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

	procConc := s.opts.nodeProcessConcurrency
	var (
		procSem         chan struct{}
		procWG          sync.WaitGroup
		inFlightPending atomic.Int64
		pendingWake     chan struct{}
	)
	if procConc > 1 {
		procSem = make(chan struct{}, procConc)
		pendingWake = make(chan struct{}, 1)
		defer procWG.Wait()
	}

	releaseProcSlot := func() {
		if procSem != nil {
			<-procSem
		}
	}

	for {
		if nodeCtx.Err() != nil {
			return
		}

		// Acquire a per-node processor slot BEFORE issuing ClaimWorkNode so we
		// never park or claim an extra batch while all processor slots are busy.
		if procSem != nil {
			select {
			case procSem <- struct{}{}:
			case <-nodeCtx.Done():
				return
			}
		}

		// Never reserve WorkerSemaphore slots across parked ClaimWorkNode RPCs:
		// idle nodes would otherwise starve hot nodes when freeSlots < numNodes.
		// Subtract items from in-flight async batches still in Phase 1A (prior
		// to sem.TryAcquire) so rapid pipelining does not over-claim.
		maxItems := batchCap
		if sem != nil {
			for {
				avail := sem.Available()
				if avail <= 0 {
					if err := sem.Acquire(nodeCtx, 1); err != nil {
						releaseProcSlot()
						return
					}
					sem.Release(1)
					continue
				}
				eff := avail - inFlightPending.Load()
				if eff <= 0 {
					select {
					case <-pendingWake:
					case <-nodeCtx.Done():
						releaseProcSlot()
						return
					}
					continue
				}
				maxItems = min(batchCap, max(1, int(eff)))
				break
			}
		}

		resp, err := nodeClient.ClaimWorkNode(nodeCtx, ClaimWorkNodeReq{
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
			releaseProcSlot()
			if nodeCtx.Err() != nil {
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
			if err := sleepWithContext(nodeCtx, backoff); err != nil {
				return
			}
			continue
		}
		if len(resp.Items) == 0 {
			releaseProcSlot()
			if resp.PrimaryShardCount == 0 {
				// Node hosts no open primary Queue shards (drained or stepped
				// down); refresh routing immediately and back off briefly so we
				// do not spin while reconcile stops this worker.
				triggerReconcile()
				if err := sleepWithContext(nodeCtx, defaultClusterClosedRetryBackoff); err != nil {
					return
				}
			}
			continue
		}

		if procSem == nil {
			s.processClaimedBatch(scannerCtx, rt, qp, hasQP, qopts, migCache, resp.ClaimWorkResp, true, nil)
			continue
		}

		// Dispatch asynchronously while holding the acquired procSem slot; the
		// poller immediately loops back to ClaimWorkNode. In-flight batches use
		// scannerCtx so removing a drained node lets already-claimed batches
		// confirm/dispatch cleanly while scanner shutdown still cancels them.
		nItems := int64(len(resp.Items))
		inFlightPending.Add(nItems)
		procWG.Add(1)
		go func(batch ClaimWorkResp) {
			defer procWG.Done()
			defer releaseProcSlot()
			var phase1AOnce sync.Once
			markPhase1ADone := func() {
				phase1AOnce.Do(func() {
					inFlightPending.Add(-nItems)
					select {
					case pendingWake <- struct{}{}:
					default:
					}
				})
			}
			defer markPhase1ADone()
			s.processClaimedBatch(scannerCtx, rt, qp, hasQP, qopts, migCache, batch, true, markPhase1ADone)
		}(resp.ClaimWorkResp)
	}
}

type batchCandidate struct {
	ci         stqueue.ClaimedItem
	qi         queue.QueueItem
	slot       uint16
	isFinalize bool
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
	sharedMigCache *migrationLockCache,
	resp ClaimWorkResp,
	isCluster bool,
	onPhase1ADone func(),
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
	storeLocalMig := func(fnID uuid.UUID, entry migCacheEntry) {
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
	}
	checkMigrationLock := func(scope queue.Scope, now time.Time) (*time.Time, error) {
		fnID := scope.FunctionID
		if firstMigSet && fnID == firstMigFnID {
			return firstMigEntry.lockUntil, firstMigEntry.err
		}
		if migCache != nil {
			if e, ok := migCache[fnID]; ok {
				return e.lockUntil, e.err
			}
		}
		if sharedMigCache != nil {
			if lockUntil, hit := sharedMigCache.get(fnID, now); hit {
				storeLocalMig(fnID, migCacheEntry{lockUntil: lockUntil})
				return lockUntil, nil
			}
		}
		queryStart := s.clock.Now()
		lockUntil, err := s.IsMigrationLocked(ctx, scope)
		if err == nil && sharedMigCache != nil {
			sharedMigCache.set(fnID, lockUntil, queryStart)
		}
		storeLocalMig(fnID, migCacheEntry{lockUntil: lockUntil, err: err})
		return lockUntil, err
	}

	type preparedItem struct {
		ci                                    stqueue.ClaimedItem
		qi                                    queue.QueueItem
		slot                                  uint16
		capLease                              *queue.CapacityLease
		archivedWorkspaceAppSemaphoreBypassed bool
		needsConfirm                          bool
		skipped                               bool
	}
	ready := make([]preparedItem, 0, len(items))
	releaseSem := func() {
		if sem != nil {
			sem.Release(1)
		}
	}

	// Phase 1A: run fast per-item decode, filter, pause, migration lock, and
	// WorkerSemaphore checks so compatible items can be batched into
	// CapacityManager.Acquire(Amount: N) in Phase 1B.
	candidates := make([]batchCandidate, 0, len(items))
	var (
		hasTail            bool
		tailStart          = len(items)
		tailParkWakeAtMS   int64
		scopePausedChecked bool
	)
	setTail := func(startIdx int, parkWakeAtMS int64) {
		hasTail = true
		tailStart = startIdx
		tailParkWakeAtMS = parkWakeAtMS
	}

	batchStart := s.clock.Now()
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
			cleanupCtx, cancelCleanup := detachedCleanupCtx(ctx)
			s.unclaimItemsBestEffort(cleanupCtx, ptr, []stqueue.AckLeaseReq{{
				ItemIDHash:   ci.ItemIDHash,
				LeaseToken:   ci.LeaseToken,
				LogicalToken: ci.LogicalToken,
				ClientID:     s.opts.clientID,
			}}, parkWakeAtMS, parkTTLMS)
			cancelCleanup()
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
			setTail(idx, parkWakeAtMS)
			break
		}

		// 2a. Check replicated scope pause (unclaim without parking so
		// UnpauseScope resumes immediately; fail closed on RPC error). In
		// cluster mode, ClaimBatch apply on the primary already enforces scope
		// pauses, avoiding 4 extra client-side IsScopePaused RPCs per item.
		// finalize pointers are immune to scope pause.
		if !isCluster && !stqueue.IsFinalizePointer(ptr) && !scopePausedChecked {
			paused, pauseErr := s.isPointerScopePaused(ctx, ptr)
			if pauseErr != nil {
				s.opts.log.Warn("ssqueue: scope pause check failed; unclaiming batch (fail-closed)",
					"error", pauseErr,
				)
				setTail(idx, now.Add(time.Second).UnixMilli())
				break
			}
			if paused {
				setTail(idx, 0)
				break
			}
			scopePausedChecked = true
		}

		// 2b. Check external PartitionPausedGetter (from queueProcessor or shard options).
		// finalize jobs are immune so paused functions still release manual semaphores.
		if !isFinalize && s.isItemPaused(ctx, qi, qopts) {
			setTail(idx, now.Add(queue.PartitionPausedRequeueExtension).UnixMilli())
			break
		}

		// 3. Check migration lock (cached per FunctionID within this batch and
		// across batches via sharedMigCache). Fail closed on KV errors rather
		// than dispatching a potentially migration-locked job. finalize jobs
		// are immune so finishing runs still release manual semaphores during
		// function migration.
		if !isFinalize {
			scope := queue.ScopeFromQueueItem(qi)
			lockUntil, migErr := checkMigrationLock(scope, now)
			if migErr != nil {
				s.opts.log.Warn("ssqueue: migration lock lookup failed; unclaiming batch (fail-closed)",
					"error", migErr,
					"function_id", scope.FunctionID.String(),
				)
				setTail(idx, now.Add(time.Second).UnixMilli())
				break
			}
			if lockUntil != nil && lockUntil.After(now) {
				setTail(idx, lockUntil.UnixMilli())
				break
			}
		}

		// 4. Acquire 1 local worker semaphore slot right before constraint check /
		// ConfirmLease / dispatch. Any excess items that cannot acquire a slot
		// are immediately unclaimed without parking (ParkTTLMS: 0) so they return
		// to the ready pool immediately.
		if sem != nil && !sem.TryAcquire(1) {
			setTail(idx, 0)
			break
		}

		candidates = append(candidates, batchCandidate{
			ci:         ci,
			qi:         qi,
			slot:       slot,
			isFinalize: isFinalize,
		})
	}

	// All WorkerSemaphore acquisitions for this batch have now happened; let
	// the node poller release its in-flight pending estimate immediately.
	if onPhase1ADone != nil {
		onPhase1ADone()
	}

	releaseCandidateSlots := func(startCand int) {
		if sem != nil {
			for j := startCand; j < len(candidates); j++ {
				sem.Release(1)
			}
		}
	}

	unclaimTailItems := func(startCand int, parkWakeAtMS int64) {
		nTail := 0
		if hasTail && tailStart < len(items) {
			nTail = len(items) - tailStart
		}
		total := (len(candidates) - startCand) + nTail
		if total == 0 && parkWakeAtMS <= 0 {
			return
		}
		effectivePark := parkWakeAtMS
		if stqueue.IsFinalizePointer(ptr) {
			effectivePark = 0
		}
		reqs := make([]stqueue.AckLeaseReq, 0, total)
		for j := startCand; j < len(candidates); j++ {
			reqs = append(reqs, stqueue.AckLeaseReq{
				ItemIDHash:   candidates[j].ci.ItemIDHash,
				LeaseToken:   candidates[j].ci.LeaseToken,
				LogicalToken: candidates[j].ci.LogicalToken,
				ClientID:     s.opts.clientID,
			})
		}
		if hasTail {
			for j := tailStart; j < len(items); j++ {
				reqs = append(reqs, stqueue.AckLeaseReq{
					ItemIDHash:   items[j].ItemIDHash,
					LeaseToken:   items[j].LeaseToken,
					LogicalToken: items[j].LogicalToken,
					ClientID:     s.opts.clientID,
				})
			}
		}
		if len(reqs) == 0 && effectivePark <= 0 {
			return
		}
		cleanupCtx, cancelCleanup := detachedCleanupCtx(ctx)
		s.unclaimItemsBestEffort(cleanupCtx, ptr, reqs, effectivePark, 0)
		cancelCleanup()
	}

	deferredUnclaimStart := -1
	var deferredParkWakeAtMS int64
	deferUnclaimFromCandidate := func(startCand int, parkWakeAtMS int64) {
		releaseCandidateSlots(startCand)
		deferredUnclaimStart = startCand
		if startCand >= len(candidates) {
			deferredParkWakeAtMS = tailParkWakeAtMS
		} else {
			deferredParkWakeAtMS = parkWakeAtMS
		}
	}

	appendReady := func(cand batchCandidate, capLease *queue.CapacityLease, archivedBypass bool) {
		// Volatile provisional claims (cluster ClaimWork and provisional
		// ClaimBatch) require ConfirmLease before dispatch; non-provisional
		// OpClaim already opts FinalizeOnEmpty runs in directly.
		needsConfirm := cand.ci.Provisional
		ready = append(ready, preparedItem{
			ci:                                    cand.ci,
			qi:                                    cand.qi,
			slot:                                  cand.slot,
			capLease:                              capLease,
			archivedWorkspaceAppSemaphoreBypassed: archivedBypass,
			needsConfirm:                          needsConfirm,
		})
	}

	// Phase 1B: Run Constraint API checks (batched via CapacityManager.Acquire
	// up to constraintapi.MaximumAmount for consecutive compatible items, with
	// automatic fallback to qp.ItemLeaseConstraintCheck when needed).
	hasCapMgr := hasQP && qp.Options() != nil && qp.Options().CapacityManager != nil
	if !hasCapMgr {
		for _, cand := range candidates {
			appendReady(cand, nil, false)
		}
		if hasTail {
			deferUnclaimFromCandidate(len(candidates), 0)
		}
	} else {
		type partCacheKey struct {
			accountID uuid.UUID
			envID     uuid.UUID
			fnID      uuid.UUID
		}
		var (
			firstPartKey partCacheKey
			firstPartSet bool
			firstPartCfg queue.PartitionConstraintConfig
			partCfgCache map[partCacheKey]queue.PartitionConstraintConfig
			disableBatch bool
		)
		getConstraints := func(sp *queue.QueueShadowPartition) queue.PartitionConstraintConfig {
			qpOpts := qp.Options()
			if qpOpts == nil || qpOpts.PartitionConstraintConfigGetter == nil {
				return queue.PartitionConstraintConfig{}
			}
			if sp.SystemQueueName == nil && sp.AccountID != nil && sp.EnvID != nil && sp.FunctionID != nil {
				key := partCacheKey{
					accountID: *sp.AccountID,
					envID:     *sp.EnvID,
					fnID:      *sp.FunctionID,
				}
				if firstPartSet && key == firstPartKey {
					return firstPartCfg
				}
				if partCfgCache != nil {
					if cfg, ok := partCfgCache[key]; ok {
						return cfg
					}
				}
				cfg := qpOpts.PartitionConstraintConfigGetter(ctx, sp.Identifier())
				if !firstPartSet {
					firstPartKey = key
					firstPartCfg = cfg
					firstPartSet = true
				} else {
					if partCfgCache == nil {
						partCfgCache = make(map[partCacheKey]queue.PartitionConstraintConfig, 4)
					}
					partCfgCache[key] = cfg
				}
				return cfg
			}
			return qpOpts.PartitionConstraintConfigGetter(ctx, sp.Identifier())
		}

		for i := 0; i < len(candidates); {
			// Guard against provisional lease expiry during slow constraint
			// checks: once half the provisional TTL has elapsed and at least
			// one item is ready, stop checking and jump to Phase 2 so
			// already-checked items confirm in time.
			if len(ready) > 0 && s.opts.provisionalLeaseTTL > 0 && s.clock.Now().Sub(batchStart) >= s.opts.provisionalLeaseTTL/2 {
				deferUnclaimFromCandidate(i, 0)
				break
			}

			cand := candidates[i]
			if queueNameForItem(cand.qi) != "" || cand.isFinalize {
				appendReady(cand, nil, false)
				i++
				continue
			}

			sp := queue.ItemShadowPartition(ctx, cand.qi)
			backlog := queue.ItemBacklog(ctx, cand.qi)
			constraints := getConstraints(&sp)

			// Check if consecutive candidates from i onwards can share one
			// batch CapacityManager.Acquire(Amount: N) call. Skip batching when
			// GCRA constraints (Throttle/RateLimit) apply so each item keeps
			// its own req.IdempotencyKey for skipGCRA retry idempotency.
			end := i + 1
			if !disableBatch &&
				sp.AccountID != nil && sp.EnvID != nil && sp.FunctionID != nil &&
				cand.qi.CapacityLease == nil &&
				!hasGCRAConstraint(&backlog, constraints) &&
				!shouldBypassAppSemaphore(ctx, qp.Options(), *sp.AccountID, *sp.EnvID, cand.qi.Data.Semaphores) {
				maxEnd := min(len(candidates), i+constraintapi.MaximumAmount)
				seenKeys := make(map[string]struct{}, maxEnd-i)
				seenKeys[itemConstraintIdempotencyKey(&cand.qi)] = struct{}{}
				for end < maxEnd {
					next := candidates[end]
					if queueNameForItem(next.qi) != "" || next.isFinalize || next.qi.CapacityLease != nil {
						break
					}
					nextSP := queue.ItemShadowPartition(ctx, next.qi)
					if nextSP.AccountID == nil || nextSP.EnvID == nil || nextSP.FunctionID == nil ||
						*nextSP.AccountID != *sp.AccountID ||
						*nextSP.EnvID != *sp.EnvID ||
						*nextSP.FunctionID != *sp.FunctionID ||
						next.qi.Data.Identifier.AppID != cand.qi.Data.Identifier.AppID {
						break
					}
					nextBacklog := queue.ItemBacklog(ctx, next.qi)
					if !backlogConstraintsEqual(backlog, nextBacklog) || !semaphoresEqual(cand.qi.Data.Semaphores, next.qi.Data.Semaphores) {
						break
					}
					lk := itemConstraintIdempotencyKey(&next.qi)
					if _, dup := seenKeys[lk]; dup {
						break
					}
					seenKeys[lk] = struct{}{}
					end++
				}
			}

			checkNow := s.clock.Now()
			if end-i == 1 {
				res, err := qp.ItemLeaseConstraintCheck(ctx, &sp, &backlog, constraints, &cand.qi, checkNow)
				if err != nil {
					s.opts.log.Error("ssqueue: constraint check failed", "error", err, "item_id", cand.qi.ID)
					deferUnclaimFromCandidate(i, checkNow.Add(time.Second).UnixMilli())
					break
				}
				if res.LimitingConstraint != enums.QueueConstraintNotLimited {
					wakeAtMS := wakeAtMSForConstraint(checkNow, res.LimitingConstraint, res.RetryAfter)
					deferUnclaimFromCandidate(i, wakeAtMS)
					break
				}
				appendReady(cand, res.CapacityLease, res.ArchivedWorkspaceAppSemaphoreBypassed)
				i++
				continue
			}

			// Batch path: 2..MaximumAmount compatible candidates sharing
			// identical partition, backlog constraints, and semaphores.
			chunk := candidates[i:end]
			constraintItems, config := buildBatchConstraintRequest(&backlog, constraints, cand.qi.Data.Semaphores)
			if len(constraintItems) == 0 {
				for _, c := range chunk {
					appendReady(c, nil, false)
				}
				i = end
				continue
			}

			batchRes, err := s.batchAcquireConstraints(ctx, qp, &sp, constraints, constraintItems, config, chunk, checkNow)
			if err != nil {
				s.opts.log.Error("ssqueue: batch constraint check failed", "error", err, "item_id", cand.qi.ID, "batch_len", len(chunk))
				deferUnclaimFromCandidate(i, checkNow.Add(time.Second).UnixMilli())
				break
			}

			for k := 0; k < batchRes.granted; k++ {
				appendReady(chunk[k], batchRes.leases[k], false)
			}
			if batchRes.granted == len(chunk) {
				i = end
				continue
			}

			// Partial or zero grant. Only park on exhausted constraints (or an
			// explicit non-fairness RetryAfter). When FairnessReduction > 0 and
			// no constraint is exhausted, return ungranted items without
			// parking so remaining capacity can still be claimed immediately.
			if batchRes.limiting != enums.QueueConstraintNotLimited {
				wakeAtMS := wakeAtMSForConstraint(checkNow, batchRes.limiting, batchRes.retryAfter)
				deferUnclaimFromCandidate(i+batchRes.granted, wakeAtMS)
				break
			}
			if batchRes.fairnessReduction > 0 {
				deferUnclaimFromCandidate(i+batchRes.granted, 0)
				break
			}
			if !batchRes.retryAfter.IsZero() {
				wakeAtMS := wakeAtMSForConstraint(checkNow, batchRes.limiting, batchRes.retryAfter)
				deferUnclaimFromCandidate(i+batchRes.granted, wakeAtMS)
				break
			}

			// Fallback for single-lease CapacityManager implementations (e.g.
			// test fakes) that ignore Amount > 1 without populating
			// ExhaustedConstraints or RetryAfter.
			i += batchRes.granted
			disableBatch = true
		}

		if deferredUnclaimStart < 0 && hasTail {
			deferUnclaimFromCandidate(len(candidates), 0)
		}
	}

	// Zero-grant path: release all ungranted volatile reservations and write
	// 1 OpParkBucket WAL record when parking (0 WAL when not parking).
	if len(ready) == 0 {
		if deferredUnclaimStart >= 0 {
			unclaimTailItems(deferredUnclaimStart, deferredParkWakeAtMS)
		}
		return
	}

	effectiveDeferredPark := deferredParkWakeAtMS
	if stqueue.IsFinalizePointer(ptr) {
		effectiveDeferredPark = 0
	}

	// Phase 2: Confirm provisional leases in one batch RPC + WAL record so
	// awaitingConfirm clears on readyHub in a single apply pass. When a
	// partial grant also needs to park the pointer, piggyback Park onto the
	// last ConfirmLeaseBatch chunk ([OpClaim(Confirm: true)×k, OpParkBucket])
	// so confirm + park commits in 1 WAL record and releasing the ungranted
	// volatile tail afterwards costs 0 WAL.
	confirmIdx := make([]int, 0, len(ready))
	confirmReqs := make([]stqueue.ConfirmLeaseReq, 0, len(ready))
	leaseTTLMS := s.opts.leaseTTL.Milliseconds()
	for i := range ready {
		if !ready[i].needsConfirm {
			continue
		}
		confirmIdx = append(confirmIdx, i)
		confirmReqs = append(confirmReqs, stqueue.ConfirmLeaseReq{
			ItemIDHash:   ready[i].ci.ItemIDHash,
			LeaseToken:   ready[i].ci.LeaseToken,
			LogicalToken: ready[i].ci.LogicalToken,
			LeaseTTLMS:   leaseTTLMS,
			ClientID:     s.opts.clientID,
		})
	}

	parkedInConfirm := false
	if len(confirmReqs) > 0 {
		var (
			toUnclaim    []stqueue.AckLeaseReq
			checkCtx     context.Context
			cancelCheck  context.CancelFunc
			probeAborted bool
		)
		for start := 0; start < len(confirmReqs); start += stqueue.MaxLeaseBatchItems {
			end := min(start+stqueue.MaxLeaseBatchItems, len(confirmReqs))
			batchReq := stqueue.ConfirmLeaseBatchReq{
				Items: confirmReqs[start:end],
			}
			if end == len(confirmReqs) && effectiveDeferredPark > 0 {
				batchReq.Park = &stqueue.ConfirmLeasePark{
					Pointer:  ptr,
					WakeAtMS: effectiveDeferredPark,
				}
			}
			confirmResp, batchErr := s.client.ConfirmLeaseBatch(ctx, batchReq)
			if batchErr == nil && batchReq.Park != nil {
				parkedInConfirm = true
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
							} else if !stored.Provisional && (stored.LeaseToken == p.ci.LeaseToken ||
								// the shard ID in LeaseToken changes when the partition moves.
								(p.ci.LogicalToken.IsValid() && stored.LogicalToken == p.ci.LogicalToken)) {
								confirmedExpiryMS = stored.LeaseExpiresAtMS
								confirmed = true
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
								ItemIDHash:   p.ci.ItemIDHash,
								LeaseToken:   p.ci.LeaseToken,
								LogicalToken: p.ci.LogicalToken,
								ClientID:     s.opts.clientID,
							})
						}
						continue
					}
				}

				confirmedLeaseID := encodeLease(confirmedExpiryMS, p.slot, p.ci.LeaseToken, p.ci.LogicalToken)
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

	// Release ungranted volatile reservations after Phase 2. When ConfirmLeaseBatch
	// already parked the pointer atomically, pass parkWakeAtMS=0 (0 WAL);
	// otherwise pass effectiveDeferredPark so the pointer still gets parked.
	if deferredUnclaimStart >= 0 {
		remainingPark := effectiveDeferredPark
		if parkedInConfirm {
			remainingPark = 0
		}
		unclaimTailItems(deferredUnclaimStart, remainingPark)
	}

	// Phase 3: Dispatch confirmed/ready items to the worker pool. Once Dispatch
	// succeeds, worker.go owns releasing rt.WorkerSemaphore on ProcessItem exit.
	for i := range ready {
		if ready[i].skipped {
			continue
		}
		processCtx := context.WithoutCancel(ctx)
		if ready[i].archivedWorkspaceAppSemaphoreBypassed {
			processCtx = queue.WithArchivedWorkspaceAppSemaphoreBypass(processCtx)
		}
		_, err := rt.Dispatch(ctx, queue.ProcessItem{
			I:                   ready[i].qi,
			Priority:            priorityFromWeight(resp.Priority),
			CapacityLease:       ready[i].capLease,
			ConditionalTraceCtx: processCtx,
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
					ItemIDHash:   ready[j].ci.ItemIDHash,
					LeaseToken:   ready[j].ci.LeaseToken,
					LogicalToken: ready[j].ci.LogicalToken,
					ClientID:     s.opts.clientID,
				})
			}
			cleanupCtx, cancelCleanup := detachedCleanupCtx(ctx)
			s.unclaimItemsBestEffort(cleanupCtx, ptr, unclaimReqs, 0, 0)
			cancelCleanup()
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

const cleanupTimeout = 5 * time.Second

func detachedCleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return context.WithTimeout(context.Background(), cleanupTimeout)
	}
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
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
	releaseCtx, cancelRelease := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancelRelease()
	_, _ = qp.Options().CapacityManager.Release(releaseCtx, &constraintapi.CapacityReleaseRequest{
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

type batchAcquireResult struct {
	granted           int
	leases            []*queue.CapacityLease
	limiting          enums.QueueConstraint
	retryAfter        time.Time
	fairnessReduction int
}

// batchAcquireConstraints executes a single CapacityManager.Acquire(Amount: N)
// call for a contiguous chunk of compatible items, matching the exact request
// fields, idempotency keys, and error/limit semantics of
// queueProcessor.ItemLeaseConstraintCheck.
func (s *Shard) batchAcquireConstraints(
	ctx context.Context,
	qp queue.QueueProcessor,
	sp *queue.QueueShadowPartition,
	constraints queue.PartitionConstraintConfig,
	constraintItems []constraintapi.ConstraintItem,
	config constraintapi.ConstraintConfig,
	chunk []batchCandidate,
	now time.Time,
) (batchAcquireResult, error) {
	leaseKeys := make([]string, len(chunk))
	leaseRunIDs := make(map[string]ulid.ULID, len(chunk))
	byLeaseKey := make(map[string]int, len(chunk))
	for i := range chunk {
		lk := itemConstraintIdempotencyKey(&chunk[i].qi)
		leaseKeys[i] = lk
		leaseRunIDs[lk] = chunk[i].qi.Data.Identifier.RunID
		byLeaseKey[lk] = i
	}

	// Non-GCRA batches use leaseKeys[0] as the operation idempotency key so
	// single-item test fakes stay compatible while real constraint stores still
	// hash Amount and all LeaseIdempotencyKeys into acqKey. (GCRA items bypass
	// batchAcquireConstraints altogether to preserve per-item skipGCRA keys.)
	opIdemKey := leaseKeys[0]

	res, err := qp.Options().CapacityManager.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
		AccountID:            *sp.AccountID,
		EnvID:                *sp.EnvID,
		AppID:                chunk[0].qi.Data.Identifier.AppID,
		IdempotencyKey:       opIdemKey,
		LeaseIdempotencyKeys: leaseKeys,
		LeaseRunIDs:          leaseRunIDs,
		FunctionID:           *sp.FunctionID,
		CurrentTime:          now,
		Duration:             queue.QueueLeaseDuration,
		Constraints:          constraintItems,
		Configuration:        config,
		Amount:               len(chunk),
		MaximumLifetime:      consts.MaxFunctionTimeout + 30*time.Minute,
		Source: constraintapi.LeaseSource{
			Service:           constraintapi.ServiceExecutor,
			Location:          constraintapi.CallerLocationItemLease,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
	})
	if err != nil {
		if errors.Is(err, constraintapi.ErrAccountNotFound) {
			return batchAcquireResult{
				granted: len(chunk),
				leases:  make([]*queue.CapacityLease, len(chunk)),
			}, nil
		}
		return batchAcquireResult{}, err
	}

	leases := make([]*queue.CapacityLease, len(chunk))
	issuedAtMS := now.UnixMilli()
	for _, l := range res.Leases {
		idx, ok := byLeaseKey[l.IdempotencyKey]
		if !ok && len(res.Leases) == 1 && (l.IdempotencyKey == opIdemKey || l.IdempotencyKey == "") {
			idx = 0
			ok = true
		}
		if !ok || leases[idx] != nil {
			s.releaseCapacityLeaseBestEffort(qp, true, chunk[0].qi, &queue.CapacityLease{
				LeaseID:    l.LeaseID,
				IssuedAtMS: issuedAtMS,
			}, hasManualSemaphore(chunk[0].qi.Data.Semaphores))
			continue
		}
		leases[idx] = &queue.CapacityLease{
			LeaseID:    l.LeaseID,
			IssuedAtMS: issuedAtMS,
		}
	}

	granted := 0
	for granted < len(chunk) && leases[granted] != nil {
		granted++
	}
	for k := granted; k < len(chunk); k++ {
		if leases[k] != nil {
			s.releaseCapacityLeaseBestEffort(qp, true, chunk[k].qi, leases[k], hasManualSemaphore(chunk[k].qi.Data.Semaphores))
			leases[k] = nil
		}
	}

	limiting := enums.QueueConstraintNotLimited
	if len(res.ExhaustedConstraints) > 0 {
		limiting = queue.ConvertLimitingConstraint(constraints, res.ExhaustedConstraints)
	}

	return batchAcquireResult{
		granted:           granted,
		leases:            leases[:granted],
		limiting:          limiting,
		retryAfter:        res.RetryAfter,
		fairnessReduction: res.FairnessReduction,
	}, nil
}

// hasGCRAConstraint reports whether this item/partition carries a GCRA
// constraint (Throttle) whose skipGCRA idempotency check depends on per-item
// req.IdempotencyKey.
func hasGCRAConstraint(backlog *queue.QueueBacklog, constraints queue.PartitionConstraintConfig) bool {
	return backlog.Throttle != nil &&
		constraints.Throttle != nil &&
		backlog.Throttle.ThrottleKeyExpressionHash == constraints.Throttle.ThrottleKeyExpressionHash
}

// itemConstraintIdempotencyKey matches pkg/execution/queue's
// itemConstraintIdempotencyKey verbatim so repeated acquisitions within one
// execution attempt share the same key.
func itemConstraintIdempotencyKey(item *queue.QueueItem) string {
	if item.Data.Attempt == 0 {
		return item.ID
	}
	return fmt.Sprintf("%s:attempt:%d", item.ID, item.Data.Attempt)
}

func shouldBypassAppSemaphore(
	ctx context.Context,
	qopts *queue.QueueOptions,
	accountID, envID uuid.UUID,
	sems []constraintapi.Semaphore,
) bool {
	if qopts == nil || qopts.BypassArchivedWorkspaceAppSemaphore == nil {
		return false
	}
	for _, sem := range sems {
		if sem.Kind() == constraintapi.SemaphoreKindApp {
			return qopts.BypassArchivedWorkspaceAppSemaphore(ctx, accountID, envID)
		}
	}
	return false
}

func backlogConstraintsEqual(a, b queue.QueueBacklog) bool {
	if (a.Throttle == nil) != (b.Throttle == nil) {
		return false
	}
	if a.Throttle != nil {
		if a.Throttle.ThrottleKeyExpressionHash != b.Throttle.ThrottleKeyExpressionHash ||
			a.Throttle.ThrottleKey != b.Throttle.ThrottleKey {
			return false
		}
	}
	if len(a.ConcurrencyKeys) != len(b.ConcurrencyKeys) {
		return false
	}
	for i := range a.ConcurrencyKeys {
		ak, bk := a.ConcurrencyKeys[i], b.ConcurrencyKeys[i]
		if ak.ConcurrencyMode != bk.ConcurrencyMode ||
			ak.Scope != bk.Scope ||
			ak.HashedKeyExpression != bk.HashedKeyExpression ||
			ak.HashedValue != bk.HashedValue {
			return false
		}
	}
	return true
}

func semaphoresEqual(a, b []constraintapi.Semaphore) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID ||
			a[i].EvaluatedKeyHash != b[i].EvaluatedKeyHash ||
			a[i].Weight != b[i].Weight ||
			a[i].Release != b[i].Release {
			return false
		}
	}
	return true
}

// buildBatchConstraintRequest mirrors queueProcessor.ItemLeaseConstraintCheck's
// constraintItemsFromBacklog + ConstraintConfigFromConstraints + semaphore
// assembly so batch Acquire requests carry the exact same constraints/config.
func buildBatchConstraintRequest(
	backlog *queue.QueueBacklog,
	latestConstraints queue.PartitionConstraintConfig,
	sems []constraintapi.Semaphore,
) ([]constraintapi.ConstraintItem, constraintapi.ConstraintConfig) {
	items := make([]constraintapi.ConstraintItem, 0, 2+len(backlog.ConcurrencyKeys)+len(sems))

	if latestConstraints.Concurrency.AccountConcurrency != queue.NoConcurrencyLimit {
		items = append(items, constraintapi.ConstraintItem{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:  enums.ConcurrencyModeStep,
				Scope: enums.ConcurrencyScopeAccount,
			},
		})
	}

	if latestConstraints.Concurrency.FunctionConcurrency != queue.NoConcurrencyLimit {
		items = append(items, constraintapi.ConstraintItem{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:  enums.ConcurrencyModeStep,
				Scope: enums.ConcurrencyScopeFn,
			},
		})
	}

	if backlog.Throttle != nil && latestConstraints.Throttle != nil &&
		backlog.Throttle.ThrottleKeyExpressionHash == latestConstraints.Throttle.ThrottleKeyExpressionHash {
		items = append(items, constraintapi.ConstraintItem{
			Kind: constraintapi.ConstraintKindThrottle,
			Throttle: &constraintapi.ThrottleConstraint{
				KeyExpressionHash: backlog.Throttle.ThrottleKeyExpressionHash,
				EvaluatedKeyHash:  backlog.Throttle.ThrottleKey,
			},
		})
	}

	for _, bck := range backlog.ConcurrencyKeys {
		var found bool
		for _, cc := range latestConstraints.Concurrency.CustomConcurrencyKeys {
			if cc.Mode == bck.ConcurrencyMode && cc.Scope == bck.Scope && cc.HashedKeyExpression == bck.HashedKeyExpression {
				found = true
				break
			}
		}
		if !found {
			continue
		}
		items = append(items, constraintapi.ConstraintItem{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:              bck.ConcurrencyMode,
				Scope:             bck.Scope,
				KeyExpressionHash: bck.HashedKeyExpression,
				EvaluatedKeyHash:  bck.HashedValue,
			},
		})
	}

	config := queue.ConstraintConfigFromConstraints(latestConstraints)
	for _, sem := range sems {
		items = append(items, constraintapi.ConstraintItem{
			Kind: constraintapi.ConstraintKindSemaphore,
			Semaphore: &constraintapi.SemaphoreConstraint{
				ID:               sem.ID,
				EvaluatedKeyHash: sem.EvaluatedKeyHash,
				Weight:           sem.Weight,
				Release:          sem.Release,
			},
		})
		config.Semaphores = append(config.Semaphores, sem)
	}

	return items, config
}
