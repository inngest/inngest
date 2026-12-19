package engine

import (
	"context"
	"errors"
	"math"
	"sort"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func coldIndexDeleteKeysFromColdKeys(keys []coldqueue.ColdIndexKey) []ColdIndexDeleteKey {
	if len(keys) == 0 {
		return nil
	}
	out := make([]ColdIndexDeleteKey, len(keys))
	for i, k := range keys {
		mutLSN := k.LastMutLSN
		if mutLSN < k.EnqueueLSN {
			mutLSN = k.EnqueueLSN
		}
		out[i] = ColdIndexDeleteKey{ItemIDHash: k.ItemIDHash, GroupID: k.GroupID, MaxMutLSN: mutLSN}
	}
	return out
}

// ============================================================================
// Deferred Cold Block Drops (QueueColdGate)
// ============================================================================

// enqueuePendingColdOpLocked records a ColdQueueStore block drop produced
// under cmu so it executes strictly under coldGateMu and only after
// op.lsn <= persistedCommitLSN. Caller locks cmu.
func (t *Table) enqueuePendingColdOpLocked(op pendingColdOp) {
	t.pendingColdOps = append(t.pendingColdOps, op)
	t.hasPendingColdOps.Store(true)
}

// truncatePendingColdOpsLocked drops any deferred cold ops above keepLSN when
// uncommitted records are truncated. Caller locks cmu.
func (t *Table) truncatePendingColdOpsLocked(keepLSN uint64) {
	if len(t.pendingColdOps) == 0 {
		return
	}
	writeIdx := 0
	for _, op := range t.pendingColdOps {
		if op.lsn <= keepLSN {
			t.pendingColdOps[writeIdx] = op
			writeIdx++
		}
	}
	clear(t.pendingColdOps[writeIdx:])
	t.pendingColdOps = t.pendingColdOps[:writeIdx]
	t.hasPendingColdOps.Store(writeIdx > 0)
}

// drainPendingColdOpsUnderGateLocked executes all deferred cold ops whose LSN
// is <= persistedCommitLSN.  the caller locks coldGateMu and must not own cmu.
func (t *Table) drainPendingColdOpsUnderGateLocked() {
	t.drainPendingColdOpsUpToImpl(0, t.readODirectWatermarks)
}

// drainPendingColdOpsUpToUnderGateLocked executes all deferred cold ops whose
// LSN is <= min(persistedCommitLSN, maxLSN) (when maxLSN > 0).
// the caller locks coldGateMu and must not own cmu.
func (t *Table) drainPendingColdOpsUpToUnderGateLocked(maxLSN uint64) {
	t.drainPendingColdOpsUpToImpl(maxLSN, t.readODirectWatermarks)
}

// readODirectWatermarks reads current ODirect Priority/Normal lane watermarks.
// Passed strictly from non-apply maintenance/spill/checkpoint paths so apply
// stays 100% pure (zero ColdWatermarkMS reads reachable from AdvanceCommit).
func (t *Table) readODirectWatermarks(ptrHash coldqueue.PointerHash) (int64, int64) {
	if t.cold == nil {
		return coldqueue.EmptyWatermarkMS, coldqueue.EmptyWatermarkMS
	}
	return t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority),
		t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)
}

func (t *Table) drainPendingColdOpsUpToImpl(maxLSN uint64, readWMFn func(coldqueue.PointerHash) (int64, int64)) {
	if t.cold == nil || !t.hasPendingColdOps.Load() {
		return
	}
	for {
		t.cmu.Lock()
		if len(t.pendingColdOps) == 0 {
			t.hasPendingColdOps.Store(false)
			t.cmu.Unlock()
			return
		}
		pLSN := t.persistedCommitLSN.Load()
		limit := pLSN
		if maxLSN > 0 && maxLSN < limit {
			limit = maxLSN
		}
		var ready []pendingColdOp
		writeIdx := 0
		for _, op := range t.pendingColdOps {
			if op.lsn <= limit {
				ready = append(ready, op)
			} else {
				t.pendingColdOps[writeIdx] = op
				writeIdx++
			}
		}
		clear(t.pendingColdOps[writeIdx:])
		if writeIdx == 0 && cap(t.pendingColdOps) > 1024 {
			t.pendingColdOps = nil
		} else {
			t.pendingColdOps = t.pendingColdOps[:writeIdx]
		}
		t.hasPendingColdOps.Store(writeIdx > 0)
		t.cmu.Unlock()

		var retryOps []pendingColdOp
		for _, op := range ready {
			switch op.kind {
			case coldOpDropPtr:
				if err := t.cancelEvictedPointerUnderColdGateLocked(op.ptr, op.ptrHash, op.lsn); err != nil {
					t.recordColdIdxRetryErr(err)
					retryOps = append(retryOps, op)
					continue
				}
				t.clearPendingEvictedDecsLocked(op.ptrHash)
				if _, sErr := t.dropShallowFIFOPointerUnderColdGateLocked(op.ptrHash, op.lsn); sErr != nil {
					if isRetryableColdIdxErr(sErr) {
						t.recordColdIdxRetryErr(sErr)
					} else {
						t.recordColdIdxFatalErr(sErr)
					}
					retryOps = append(retryOps, op)
					continue
				}
				if _, err := t.cold.DropPointerFIFO(t.vshard, op.ptrHash, op.lsn); err == nil {
					t.raiseUnscrubbedDropLSN(max(uint64(1), op.lsn))
				} else {
					t.recordColdFatalErr(err)
					retryOps = append(retryOps, op)
				}
			case coldOpDropGroupTS:
				var shallowDropped, shallowBytes int64
				var shallowFloorMS int64 = coldqueue.EmptyWatermarkMS
				var shallowEmpty bool
				if t.coldIdx != nil && (t.shallowColdEnabled || t.hasEverUsedShallowCold.Load()) {
					var sErr error
					shallowDropped, shallowBytes, shallowFloorMS, shallowEmpty, sErr = t.dropShallowFIFOGroupTSUnderColdGateLocked(op.ptrHash, op.startMS, op.endMS, op.lsn)
					if sErr != nil {
						if isRetryableColdIdxErr(sErr) {
							t.recordColdIdxRetryErr(sErr)
						} else {
							t.recordColdIdxFatalErr(sErr)
						}
						retryOps = append(retryOps, op)
						continue
					}
					if shallowDropped > 0 {
						t.raiseUnscrubbedDropLSN(max(uint64(1), op.lsn))
					}
				}
				_, itemsDropped, err := t.cold.DropBlocksInGroupTSRange(t.vshard, op.ptrHash, op.startMS, op.endMS, op.lsn)
				if err == nil {
					t.raiseUnscrubbedDropLSN(max(uint64(1), op.lsn))
				} else {
					t.recordColdFatalErr(err)
				}
				totalDropped := itemsDropped + shallowDropped
				if totalDropped > 0 {
					delta := droppedColdFIFODelta{
						ptr:             op.ptr,
						hasPtr:          op.ptr != (queue.PointerKey{}),
						itemsDropped:    totalDropped,
						shallowDropped:  shallowDropped,
						shallowBytes:    shallowBytes,
						hasShallowFloor: shallowDropped > 0,
						shallowFloorMS:  shallowFloorMS,
						shallowEmpty:    shallowEmpty,
						odirectDropped:  itemsDropped,
					}
					if itemsDropped > 0 && readWMFn != nil {
						delta.odirectWM0, delta.odirectWM1 = readWMFn(op.ptrHash)
						delta.hasODirectWM = true
					}
					var events []queue.ReadyEvent
					_ = t.applyConsumedFIFORemovalUnderColdGateLocked(op.ptrHash, delta, &events)
					t.emitEvents(events)
				}
			case coldOpDropScopeGroupTS:
				if t.coldItemCount.Load() > 0 {
					t.raiseUnscrubbedDropLSN(max(uint64(1), op.lsn))
				}
				if t.coldIdx != nil && t.coldEvictedPtrCount.Load() > 0 {
					maxValid, aborted := t.coldIdxReadState()
					var cursor coldqueue.PointerHash
					hasCursor := false
					var scopeErr error
					var scopeEvents []queue.ReadyEvent
					for {
						metas, hasMore, lErr := t.coldIdx.ListPointerMetaByScope(ColdPointerListOptions{
							ScopeL4:     op.groupScope,
							HasCursor:   hasCursor,
							CursorAfter: cursor,
							Limit:       256,
						}, maxValid, aborted)
						if lErr != nil {
							if !(t.closed.Load() && errors.Is(lErr, ErrColdIndexClosed)) {
								t.recordColdIdxRetryErr(lErr)
								scopeErr = lErr
							}
							break
						}
						for _, pm := range metas {
							if queue.IsFinalizePointer(pm.Pointer) {
								continue
							}
							var shallowDropped, shallowBytes int64
							var shallowFloorMS int64 = coldqueue.EmptyWatermarkMS
							var shallowEmpty bool
							if pm.StorageTier == ColdStorageTierPebble && t.coldIdx != nil {
								var sErr error
								shallowDropped, shallowBytes, shallowFloorMS, shallowEmpty, sErr = t.dropShallowFIFOGroupTSUnderColdGateLocked(pm.PointerHash, op.startMS, op.endMS, op.lsn)
								if sErr != nil {
									if isRetryableColdIdxErr(sErr) {
										t.recordColdIdxRetryErr(sErr)
									} else {
										t.recordColdIdxFatalErr(sErr)
									}
									scopeErr = sErr
									continue
								}
								if shallowDropped > 0 {
									t.raiseUnscrubbedDropLSN(max(uint64(1), op.lsn))
								}
							}
							_, odirectDropped, dErr := t.cold.DropBlocksInGroupTSRange(t.vshard, pm.PointerHash, op.startMS, op.endMS, op.lsn)
							if dErr == nil {
								t.raiseUnscrubbedDropLSN(max(uint64(1), op.lsn))
							} else {
								t.recordColdFatalErr(dErr)
							}
							totalDropped := shallowDropped + odirectDropped
							if totalDropped > 0 {
								delta := droppedColdFIFODelta{
									ptr:             pm.Pointer,
									hasPtr:          true,
									itemsDropped:    totalDropped,
									shallowDropped:  shallowDropped,
									shallowBytes:    shallowBytes,
									hasShallowFloor: shallowDropped > 0,
									shallowFloorMS:  shallowFloorMS,
									shallowEmpty:    shallowEmpty,
									odirectDropped:  odirectDropped,
								}
								if odirectDropped > 0 && readWMFn != nil {
									delta.odirectWM0, delta.odirectWM1 = readWMFn(pm.PointerHash)
									delta.hasODirectWM = true
								}
								_ = t.applyConsumedFIFORemovalUnderColdGateLocked(pm.PointerHash, delta, &scopeEvents)
							}
							if pm.StorageTier != ColdStorageTierPebble && pm.ColdCount > pm.ColdWheelCount && odirectDropped < coldMetaFIFOCount(pm) {
								// Mark evicted ODirect pointers dirty whenever items remain
								// (e.g., shared-block BulkCancel where DropBlocksInGroupTSRange
								// dropped 0 blocks, or watermark refresh needed after tryDrainPendingColdOps).
								st := t.stripeOf(pm.Pointer)
								st.mu.Lock()
								st.markColdDirtyLocked(pm.PointerHash)
								st.mu.Unlock()
							}
						}
						if !hasMore || len(metas) == 0 {
							break
						}
						cursor = metas[len(metas)-1].PointerHash
						hasCursor = true
					}
					t.emitEvents(scopeEvents)
					if scopeErr != nil {
						retryOps = append(retryOps, op)
					}
				}
			case coldOpMarkGroupDirty:
				if t.coldItemCount.Load() > 0 && t.coldIdx != nil {
					maxValid, aborted := t.coldIdxReadState()
					ents, err := t.coldIdx.ItemsByGroup(op.groupID, maxValid, aborted)
					if err != nil {
						if !(t.closed.Load() && errors.Is(err, ErrColdIndexClosed)) {
							t.recordColdIdxRetryErr(err)
						}
					} else if len(ents) > 0 {
						seenPtrs := make(map[coldqueue.PointerHash]struct{})
						for i := range ents {
							ph := ents[i].PointerHash
							if _, dup := seenPtrs[ph]; dup {
								continue
							}
							seenPtrs[ph] = struct{}{}
							if ptr, ok, _ := t.resolvePointerKey(ph); ok {
								st := t.stripeOf(ptr)
								st.mu.Lock()
								st.markColdDirtyLocked(ph)
								st.mu.Unlock()
							}
						}
					}
				}
			}
		}
		if len(retryOps) > 0 {
			t.cmu.Lock()
			t.pendingColdOps = append(retryOps, t.pendingColdOps...)
			t.hasPendingColdOps.Store(true)
			t.cmu.Unlock()
			return
		}

		// Re-check once if persistedCommitLSN advanced concurrently while we
		// locked coldGateMu so a racing SetPersistedCommitLSN whose TryLock
		// failed never leaves newly-persisted ops stranded.
		if writeIdx == 0 || (maxLSN > 0 && pLSN >= maxLSN) || t.persistedCommitLSN.Load() <= pLSN {
			return
		}
	}
}

// tryDrainPendingColdOps attempts a non-blocking drain of persisted pending
// cold ops. If a checkpoint currently has coldGateMu locked, it returns immediately
// without blocking foreground commits; the checkpoint drains them after
// WriteCheckpoint finishes.  the caller must not own cmu or coldGateMu.
func (t *Table) tryDrainPendingColdOps() {
	if t.cold == nil || !t.hasPendingColdOps.Load() || t.closed.Load() {
		return
	}
	if !t.coldGateMu.TryLock() {
		return
	}
	t.drainPendingColdOpsUpToImpl(0, nil)
	t.coldGateMu.Unlock()
}

// ============================================================================
// L0 Promotion, Cold Spill/Refill & Checkpoint/Restore
// ============================================================================

// coldWheelBucketEndMS aligns horizonMS up to the end of its 1-second L0
// cold-wheel bucket so AdvanceWheelWithStats drains the whole 1s edge bucket
// in one pass instead of repeatedly popping, checking, and re-inserting
// deferredSameBucket items on every sub-second PromoteDue call.
func coldWheelBucketEndMS(horizonMS int64) int64 {
	if horizonMS >= math.MaxInt64-1000 {
		return math.MaxInt64
	}
	sec := horizonMS / 1000
	if horizonMS < 0 && horizonMS%1000 != 0 {
		sec--
	}
	return (sec+1)*1000 - 1
}

// PromoteDue promotes up to DefaultMaxL0PromoteBatch due DRAM L0 items
// (AtMS <= nowMS + 5s) into their pointer HeadWindows and advances
// ColdQueueStore's disk timing wheel through the end of the 1s bucket
// containing nowMS + 5s when configured.
func (t *Table) PromoteDue(ctx context.Context, nowMS int64) (int, error) {
	n, _, err := t.promoteDue(ctx, nowMS, false)
	return n, err
}

// PromoteDueForClaim is the claim-path variant of PromoteDue used by
// RunClaimWork and TryClaimWorkOnce. It keeps promotion snappy by always
// promoting due DRAM L0 items and advancing the cold timing wheel as soon as
// nowMS reaches the earliest remaining bucket's 5s lookahead boundary
// (coldNextPromoteMS), while avoiding coldGateMu convoys and checkpoint stalls
// via a lock-free schedule check and non-blocking coldGateMu.TryLock().
//
// coldDeferred is true when the cold timing wheel had due work (or pending
// cold ops/decrements) but coldGateMu was held by another goroutine; callers
// bound their next retry/wake deadline so they do not park indefinitely if the
// holder is a non-promoter such as WriteCheckpoint.
func (t *Table) PromoteDueForClaim(ctx context.Context, nowMS int64) (promoted int, coldDeferred bool, err error) {
	return t.promoteDue(ctx, nowMS, true)
}

func (t *Table) promoteDue(ctx context.Context, nowMS int64, claimFastPath bool) (int, bool, error) {
	if t.closed.Load() {
		return 0, false, queue.ErrClosed
	}
	if floor := t.lastAppliedNowMS.Load(); floor > nowMS {
		nowMS = floor
	}
	horizonMS := nowMS + L0ImmediateHorizonMS
	due := t.l0.CollectDueL0Limit(horizonMS, DefaultMaxL0PromoteBatch)
	if len(due) > 0 {
		sim.BuggifyYield("queue.l0.after_detach")
	}
	promoted := 0
	if len(due) > 0 {
		n, err := t.insertPromotedL0Batch(ctx, due)
		promoted += n
		if err != nil {
			return promoted, false, err
		}
	}

	if t.cold != nil {
		if claimFastPath {
			if !t.hasPendingColdOps.Load() && t.pendingWheelDecCount.Load() == 0 && t.pendingFIFODecCount.Load() == 0 {
				if nextMS := t.coldNextPromoteMS.Load(); nowMS < nextMS {
					return promoted, false, nil
				}
			}
			// Never convoy-block ClaimWork callers behind another promoter or a
			// background checkpoint holding coldGateMu; signal coldDeferred so
			// callers bound their park retry if a non-promoter holds the gate.
			if !t.coldGateMu.TryLock() {
				return promoted, true, nil
			}
			if !t.hasPendingColdOps.Load() && t.pendingWheelDecCount.Load() == 0 && t.pendingFIFODecCount.Load() == 0 {
				if nextMS := t.coldNextPromoteMS.Load(); nowMS < nextMS {
					t.coldGateMu.Unlock()
					return promoted, false, nil
				}
			}
		} else {
			t.coldGateMu.Lock()
		}
		var promotedDelKeys []ColdIndexDeleteKey
		if t.closed.Load() {
			t.coldGateMu.Unlock()
			return promoted, false, queue.ErrClosed
		}
		t.drainPendingColdOpsUnderGateLocked()
		var preWheelEvents []queue.ReadyEvent
		_ = t.drainPendingWheelDecsUnderColdGateLocked(&preWheelEvents)
		_ = t.drainPendingFIFODecsUnderColdGateLocked(&preWheelEvents)
		t.emitEvents(preWheelEvents)
		tombCheck := t.makeWheelCopyCheck()
		if len(t.stormPromotedInFlight) > 0 {
			baseCheck := tombCheck
			tombCheck = func(ci *coldqueue.ColdItem) bool {
				if prevMut, inFlight := t.stormPromotedInFlight[ci.ItemIDHash]; inFlight && prevMut >= coldItemMutLSN(ci) {
					// Already moved to ColdFIFO on a prior failed storm attempt;
					// let insertPromotedColdBatch skip it cleanly without
					// double-decrementing coldWheelCount/coldCount/backlogSize.
					return false
				}
				return baseCheck(ci)
			}
		}
		budget := coldqueue.CascadeBudget{
			MaxItems:          4096,
			MaxBytes:          16 << 20,
			PromoteDeadlineMS: coldWheelBucketEndMS(horizonMS),
		}
		onDue := func(batch []coldqueue.ColdItem, stormMode bool) error {
			n, bErr := t.insertPromotedColdBatch(batch, stormMode, &promotedDelKeys)
			promoted += n
			return bErr
		}
		var err error
		if ms, ok := t.cold.(coldqueue.ColdMaintenanceStore); ok {
			awStats, awErr := ms.AdvanceWheelWithStats(ctx, t.vshard, nowMS, budget, tombCheck, onDue)
			err = awErr
			if len(awStats.SkippedByPtr) > 0 {
				var skipEvents []queue.ReadyEvent
				for ptrHash, skippedN := range awStats.SkippedByPtr {
					if skippedN <= 0 {
						continue
					}
					_ = t.applyConsumedWheelRemovalUnderColdGateLocked(ptrHash, skippedN, &skipEvents)
				}
				t.emitEvents(skipEvents)
			}
			if len(awStats.SkippedKeys) > 0 {
				promotedDelKeys = append(promotedDelKeys, coldIndexDeleteKeysFromColdKeys(awStats.SkippedKeys)...)
			}
			if err == nil && awStats.ScheduleKnown && !awStats.BudgetHit && nowMS >= 0 && horizonMS >= 0 && !t.hasPendingColdOps.Load() && t.pendingWheelDecCount.Load() == 0 && t.pendingFIFODecCount.Load() == 0 {
				if !awStats.HasNextBucket {
					t.coldNextPromoteMS.Store(math.MaxInt64)
				} else if awStats.NextPromoteDeadlineSec > (math.MaxInt64-L0ImmediateHorizonMS)/1000 {
					t.coldNextPromoteMS.Store(math.MaxInt64)
				} else if awStats.NextPromoteDeadlineSec < (math.MinInt64+L0ImmediateHorizonMS)/1000 {
					t.coldNextPromoteMS.Store(0)
				} else {
					nextMS := awStats.NextPromoteDeadlineSec*1000 - L0ImmediateHorizonMS
					if awStats.Promoted == 0 && nextMS <= nowMS {
						if nowMS <= math.MaxInt64-10 {
							nextMS = nowMS + 10
						} else {
							nextMS = math.MaxInt64
						}
					}
					t.coldNextPromoteMS.Store(nextMS)
				}
			} else {
				t.coldNextPromoteMS.Store(0)
			}
		} else {
			_, _, err = t.cold.AdvanceWheel(ctx, t.vshard, nowMS, budget, tombCheck, onDue)
			t.coldNextPromoteMS.Store(0)
		}
		if err == nil && len(t.stormPromotedInFlight) > 0 {
			clear(t.stormPromotedInFlight)
		}
		t.queuePendingIdxDeletesLocked(promotedDelKeys)
		if t.hasPendingColdOps.Load() {
			// Drain any persisted CancelPointer/BulkCancel ops that raced while
			// coldGateMu was held (whose tryDrainPendingColdOps TryLock skipped).
			t.drainPendingColdOpsUnderGateLocked()
		}
		t.coldGateMu.Unlock()
		if err != nil {
			if isRetryableColdIdxErr(err) || (t.closed.Load() && errors.Is(err, ErrColdIndexClosed)) {
				t.recordColdIdxRetryErr(err)
			} else {
				t.recordColdFatalErr(err)
			}
			return promoted, false, err
		}
	}
	return promoted, false, nil
}

const maxL0PromoteStripeChunk = 256

func (t *Table) promoteDueForPointer(ptr queue.PointerKey, horizonMS int64) int {
	due := t.l0.CollectDueForPointer(ptr, horizonMS)
	if len(due) > 0 {
		sim.BuggifyYield("queue.l0.after_detach")
	}
	if len(due) == 0 {
		return 0
	}
	promoted, _ := t.insertPromotedL0Batch(nil, due)
	return promoted
}

// insertPromotedL0Batch groups detached L0 entries by stripe and promotes them
// in bounded chunks (<= maxL0PromoteStripeChunk) each time the worker locks QueueCommit.  If ctx
// cancels between chunks, any remaining unclaimed in-transit entries are
// returned to L0 so nothing is stranded.
func (t *Table) insertPromotedL0Batch(ctx context.Context, due []l0Entry) (int, error) {
	if len(due) == 0 {
		return 0, nil
	}
	if len(due) == 1 {
		if ctx != nil && ctx.Err() != nil {
			t.l0.PutBackInTransitToL0(due[0])
			return 0, ctx.Err()
		}
		var idsArr [1]queue.ItemKey
		var claimedArr [1]l0Entry
		var eventsArr [1]queue.ReadyEvent
		idsBuf := idsArr[:0]
		claimedBuf := claimedArr[:0]
		eventsBuf := eventsArr[:0]
		n := t.insertPromotedL0StripeChunk(due[0].Pointer.StripeIndex(), due, &idsBuf, &claimedBuf, &eventsBuf)
		return n, nil
	}

	var counts [queue.StripeCount]int
	activeStripes := 0
	for i := range due {
		si := due[i].Pointer.StripeIndex()
		if counts[si] == 0 {
			activeStripes++
		}
		counts[si]++
	}

	bufCap := len(due)
	if bufCap > maxL0PromoteStripeChunk {
		bufCap = maxL0PromoteStripeChunk
	}
	idsBuf := make([]queue.ItemKey, 0, bufCap)
	claimedBuf := make([]l0Entry, 0, bufCap)
	eventsBuf := make([]queue.ReadyEvent, 0, 8)

	promoted := 0
	if activeStripes == 1 {
		si := due[0].Pointer.StripeIndex()
		for off := 0; off < len(due); off += maxL0PromoteStripeChunk {
			if ctx != nil && ctx.Err() != nil {
				t.l0.PutBackInTransitToL0Batch(due[off:])
				return promoted, ctx.Err()
			}
			end := off + maxL0PromoteStripeChunk
			if end > len(due) {
				end = len(due)
			}
			promoted += t.insertPromotedL0StripeChunk(si, due[off:end], &idsBuf, &claimedBuf, &eventsBuf)
		}
		return promoted, nil
	}

	var offsets [queue.StripeCount]int
	var ends [queue.StripeCount]int
	var stripeOrder [queue.StripeCount]uint8
	numStripes := 0
	pos := 0
	for s := 0; s < queue.StripeCount; s++ {
		if counts[s] > 0 {
			offsets[s] = pos
			ends[s] = pos + counts[s]
			pos += counts[s]
			stripeOrder[numStripes] = uint8(s)
			numStripes++
		}
	}
	grouped := make([]l0Entry, len(due))
	writePos := offsets
	for i := range due {
		si := due[i].Pointer.StripeIndex()
		grouped[writePos[si]] = due[i]
		writePos[si]++
	}

	for k := 0; k < numStripes; k++ {
		si := stripeOrder[k]
		start, stop := offsets[si], ends[si]
		for off := start; off < stop; off += maxL0PromoteStripeChunk {
			if ctx != nil && ctx.Err() != nil {
				t.l0.PutBackInTransitToL0Batch(grouped[off:])
				return promoted, ctx.Err()
			}
			end := off + maxL0PromoteStripeChunk
			if end > stop {
				end = stop
			}
			promoted += t.insertPromotedL0StripeChunk(si, grouped[off:end], &idsBuf, &claimedBuf, &eventsBuf)
		}
	}
	return promoted, nil
}

func (t *Table) insertPromotedL0StripeChunk(
	stripeIdx uint8,
	chunk []l0Entry,
	idsBuf *[]queue.ItemKey,
	claimedBuf *[]l0Entry,
	eventsBuf *[]queue.ReadyEvent,
) int {
	ids := (*idsBuf)[:0]
	for i := range chunk {
		ids = append(ids, chunk[i].Entry.ItemIDHash)
	}
	*idsBuf = ids

	claimed := (*claimedBuf)[:0]
	events := (*eventsBuf)[:0]

	t.cmu.Lock()
	if t.closed.Load() {
		t.cmu.Unlock()
		return 0
	}
	st := &t.stripes[stripeIdx]
	st.mu.Lock()

	// Atomically claim all in-transit L0 entries in this stripe chunk under
	// QueueCommit [18] -> QueueStripe [19] -> QueueTracker [21] -> QueueWheel [22].
	// If a concurrent Cancel or Claim already removed an item during
	// queue.l0.after_detach, TakeInTransitBatch skips it so we never double-free
	// or double-decrement.
	t.trackerMu.Lock()
	claimed = t.l0.TakeInTransitBatch(ids, claimed)
	*claimedBuf = claimed
	if len(claimed) == 0 {
		t.trackerMu.Unlock()
		st.mu.Unlock()
		t.cmu.Unlock()
		return 0
	}

	hasTombstones := t.tombstones.HasAny()
	var (
		promoted    int
		l0Dec       int64
		hotInc      int64
		l0FinDec    int64
		hotFinInc   int64
		backlogDec  int64
		needsPrune  bool
		toFree      []ArenaHandle
		touchedArr  [8]*pointerState
		touchedList = touchedArr[:0]
		touchedSet  map[*pointerState]struct{}
	)
	markTouched := func(ps *pointerState) {
		if touchedSet != nil {
			if _, ok := touchedSet[ps]; !ok {
				touchedSet[ps] = struct{}{}
				touchedList = append(touchedList, ps)
			}
			return
		}
		for _, existing := range touchedList {
			if existing == ps {
				return
			}
		}
		if len(touchedList) < len(touchedArr) {
			touchedList = append(touchedList, ps)
			return
		}
		touchedSet = make(map[*pointerState]struct{}, 16)
		for _, existing := range touchedList {
			touchedSet[existing] = struct{}{}
		}
		touchedSet[ps] = struct{}{}
		touchedList = append(touchedList, ps)
	}

	for i := range claimed {
		claimedEnt := claimed[i]
		ps := t.getOrCreatePointerLocked(st, claimedEnt.Pointer)
		if ps.l0Count > 0 {
			ps.l0Count--
		}
		l0Dec++
		isFin := claimedEnt.Entry.Flags&queue.ItemFlagFinalize != 0
		if isFin {
			l0FinDec++
		}

		_, _, stillTracked := t.tracker.GetByItem(claimedEnt.Entry.ItemIDHash)
		canceled := !stillTracked
		if !canceled && hasTombstones && !isFinalizeJob(claimedEnt.Entry.Flags, claimedEnt.Pointer, claimedEnt.Entry.GroupID, claimedEnt.Entry.ItemIDHash) {
			canceled = t.tombstones.IsColdItemCanceled(
				claimedEnt.Pointer.Scope.L4,
				claimedEnt.Pointer.PointerHash(),
				claimedEnt.Entry.GroupID,
				claimedEnt.Entry.ItemIDHash,
				claimedEnt.Entry.EnqueueLSN,
				claimedEnt.Entry.mutLSN(),
			)
		}
		if canceled {
			if stillTracked {
				t.tracker.RemoveItem(claimedEnt.Entry.ItemIDHash)
			}
			toFree = append(toFree, claimedEnt.Entry.ArenaHandle)
			backlogDec++
			needsPrune = true
			markTouched(ps)
			continue
		}

		if !ps.hw.Insert(claimedEnt.Entry) {
			toFree = append(toFree, claimedEnt.Entry.ArenaHandle)
			backlogDec++
			needsPrune = true
			markTouched(ps)
			continue
		}
		hotInc++
		if isFin {
			hotFinInc++
		}
		promoted++
		st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
		t.tracker.UpdateItem(claimedEnt.Entry.ItemIDHash, func(ref *JobRef) {
			ref.StateFlags = jobFlagInHot
		})
		markTouched(ps)
	}
	if l0Dec != 0 {
		t.l0ItemCount.Add(-l0Dec)
	}
	if hotInc != 0 {
		t.hotItemCount.Add(hotInc)
	}
	if l0FinDec != 0 {
		t.l0FinCount.Add(-l0FinDec)
	}
	if hotFinInc != 0 {
		t.hotFinCount.Add(hotFinInc)
	}
	t.trackerMu.Unlock()

	for _, h := range toFree {
		_ = t.arena.Free(h)
	}
	if backlogDec != 0 {
		t.backlogSize.Add(-backlogDec)
	}
	for _, ps := range touchedList {
		t.syncHotFinPointerLocked(ps)
		t.updatePointerReadinessLocked(ps, &events)
		if needsPrune {
			t.maybePrunePointerLocked(st, ps)
		}
	}
	st.mu.Unlock()
	t.emitEvents(events)
	t.cmu.Unlock()
	*eventsBuf = events
	return promoted
}

// retirePendingIdxMasksLocked masks ColdIndex entries in memory while cmu is
// still held so a freshly-promoted hot item that is immediately claimed and
// acked before PromoteDue finishes calling queuePendingIdxDeletesLocked can
// never reappear as a ghost item in ColdIndex lookups. Caller locks coldGateMu
// and cmu.
func (t *Table) retirePendingIdxMasksLocked(keys []ColdIndexDeleteKey) {
	if t.coldIdx == nil || len(keys) == 0 {
		return
	}
	curEpoch := t.currentSpillEpoch.Load()
	t.pendingIdxRetiredMu.Lock()
	if t.pendingIdxRetired == nil {
		t.pendingIdxRetired = make(map[queue.ItemKey]retiredIdxItem, len(keys))
	}
	for _, k := range keys {
		it := t.pendingIdxRetired[k.ItemIDHash]
		it.masks = append(it.masks, retiredIdxMask{
			upToEpoch: curEpoch,
			maxMutLSN: k.MaxMutLSN,
		})
		t.pendingIdxRetired[k.ItemIDHash] = it
	}
	t.pendingIdxRetiredMu.Unlock()
	t.hasPendingIdxDeletes.Store(true)
}

// insertPromotedColdBatch promotes due wheel items into hot HeadWindows
// (and, when stormMode is true, caps per-pointer HeadWindow insertions at K_hot
// while streaming excess due items directly into ColdFIFO via AppendFIFO with
// zero hot Arena allocations).
//
// All disk I/O (ColdIndex lookups, storm-mode AppendFIFO + PutBatch) and Arena
// pre-allocations run strictly OFF QueueCommit (t.cmu); t.cmu is acquired only
// for the fast RAM HeadWindow/accounting/ReadyEvent commit phase.
//
// In non-storm mode, returning ErrArenaFull before any mutation ensures
// ColdQueueStore.AdvanceWheel does NOT consume or retire the wheel segment.
// caller locks coldGateMu (QueueColdGate) and must not own cmu (QueueCommit).
func (t *Table) insertPromotedColdBatch(batch []coldqueue.ColdItem, stormMode bool, delKeys *[]ColdIndexDeleteKey) (int, error) {
	type livePromo struct {
		ptr    queue.PointerKey
		ci     *coldqueue.ColdItem
		handle ArenaHandle
		encLen uint32
	}
	type deadPromo struct {
		ptr queue.PointerKey
		ci  *coldqueue.ColdItem
	}
	// Resolve PointerKey for every item in batch strictly OFF trackerMu/cmu
	// (falling back to ColdIndex 'h' for evicted pointers).
	resolvedPtrs := make([]queue.PointerKey, len(batch))
	resolvedOK := make([]bool, len(batch))
	for i := range batch {
		ptr, ok, rErr := t.resolvePointerKey(batch[i].PointerHash)
		if rErr != nil {
			return 0, rErr
		}
		resolvedPtrs[i] = ptr
		resolvedOK[i] = ok
	}

	cands := make([]livePromo, 0, len(batch))
	var deadItems []deadPromo
	t.trackerMu.Lock()
	for i := range batch {
		ci := &batch[i]
		mutLSN := coldItemMutLSN(ci)
		if prevMut, inFlight := t.stormPromotedInFlight[ci.ItemIDHash]; inFlight && prevMut >= mutLSN {
			// Already physically written to ColdFIFO (with coldWheelCount
			// decremented) during an earlier failed storm-mode attempt; skip
			// without resurrecting acked items or double-decrementing counters.
			continue
		}
		if !resolvedOK[i] {
			continue
		}
		ptr := resolvedPtrs[i]
		if t.tombstones.IsColdItemDead(ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN) {
			deadItems = append(deadItems, deadPromo{ptr: ptr, ci: ci})
			continue
		}
		if t.tracker.HasItem(ci.ItemIDHash) {
			// Already promoted to Hot/L0/InProg (e.g. from an earlier storm-mode
			// retry after a partial AppendFIFO error); skip without double-decrementing.
			continue
		}
		cands = append(cands, livePromo{ptr: ptr, ci: ci})
	}
	t.trackerMu.Unlock()

	// Filter out items already moved from Cold Wheel -> Cold FIFO on an earlier
	// storm-mode retry strictly OFF trackerMu and cmu so ColdIndex reads never
	// stall foreground WAL commits.
	live := cands[:0]
	for _, lp := range cands {
		ent, _, ok, err := t.lookupLiveColdItemErr(lp.ci.ItemIDHash)
		if err != nil {
			return 0, err
		}
		if ok && !ent.IsWheel {
			continue
		}
		live = append(live, lp)
	}

	// Decrement dead wheel items against whichever layer currently owns each
	// pointer (DRAM ps or Pebble 'p') strictly OFF cmu, retaining any failed
	// pointer deltas in pendingEvictedWheelDecs for exactly-once retry so
	// AdvanceWheel consumption can never lose or double-decrement accounting.
	finishEvictedDeadOffCmu := func(evictedDead []deadPromo) {
		if len(evictedDead) == 0 {
			return
		}
		var postEvents []queue.ReadyEvent
		var postDelKeys []ColdIndexDeleteKey
		deadByPtr := make(map[queue.PointerKey]int64, len(evictedDead))
		var deadOrder []queue.PointerKey
		for _, dp := range evictedDead {
			if _, seen := deadByPtr[dp.ptr]; !seen {
				deadOrder = append(deadOrder, dp.ptr)
			}
			deadByPtr[dp.ptr]++
			postDelKeys = append(postDelKeys, ColdIndexDeleteKey{
				ItemIDHash: dp.ci.ItemIDHash,
				GroupID:    dp.ci.GroupID,
				MaxMutLSN:  coldItemMutLSN(dp.ci),
			})
		}
		for _, ptr := range deadOrder {
			cnt := deadByPtr[ptr]
			if err := t.decEvictedWheelCountUnderColdGateLocked(ptr, cnt, &postEvents); err != nil {
				t.recordPendingWheelDecLocked(ptr.PointerHash(), ptr, true, cnt)
				t.recordColdIdxRetryErr(err)
			}
		}
		t.cmu.Lock()
		t.retirePendingIdxMasksLocked(postDelKeys)
		t.emitEvents(postEvents)
		t.cmu.Unlock()
		*delKeys = append(*delKeys, postDelKeys...)
	}

	if len(live) == 0 {
		finishEvictedDeadOffCmu(deadItems)
		return 0, nil
	}

	// Hydrate any evicted or unhydrated-delta pointers for live promoted items
	// strictly OFF cmu before inserting into HeadWindow or ColdFIFO so ptrReg
	// and st.ptrs have authoritative cold counts and watermarks.
	if t.coldEvictedPtrCount.Load() > 0 || t.unhydratedDeltaCount.Load() > 0 {
		seenHyd := make(map[queue.PointerKey]struct{}, len(live))
		for _, lp := range live {
			if _, dup := seenHyd[lp.ptr]; dup {
				continue
			}
			seenHyd[lp.ptr] = struct{}{}
			if _, hErr := t.hydratePointerUnderColdGateLocked(lp.ptr); hErr != nil {
				return 0, hErr
			}
		}
	}

	// applyDeadLocked decrements dead wheel items whose pointers are currently
	// DRAM-owned under cmu, returning any dead items still belonging to evicted
	// (or unhydrated-delta) pointers so they are applied strictly OFF cmu AFTER
	// live commits and never before fallible allocations/appends.
	applyDeadLocked := func(batchEvents *[]queue.ReadyEvent, batchDelKeys *[]ColdIndexDeleteKey) []deadPromo {
		var evictedDead []deadPromo
		for _, dp := range deadItems {
			st := t.stripeOf(dp.ptr)
			st.mu.Lock()
			ps := st.ptrs[dp.ptr]
			if ps != nil && ps.coldMetaLoaded {
				t.decPointerColdCountLocked(ps, 0, 1, true)
				ps.stateRev++
				t.updatePointerReadinessLocked(ps, batchEvents)
				t.maybePrunePointerLocked(st, ps)
				st.mu.Unlock()
				*batchDelKeys = append(*batchDelKeys, ColdIndexDeleteKey{
					ItemIDHash: dp.ci.ItemIDHash,
					GroupID:    dp.ci.GroupID,
					MaxMutLSN:  coldItemMutLSN(dp.ci),
				})
				continue
			}
			st.mu.Unlock()
			evictedDead = append(evictedDead, dp)
		}
		return evictedDead
	}

	if stormMode && t.cold != nil {
		// Group by pointer and sort each pointer's due items ascending so the
		// earliest items fill HeadWindow up to K_hot and excess items stream
		// directly into ColdFIFO without allocating hot arena pages.
		//
		// Two-phase commit: execute ALL ColdFIFO AppendFIFO + ColdIndex PutBatch
		// writes across ALL pointers strictly OFF cmu BEFORE acquiring cmu to
		// commit ANY HeadWindow items, so foreground commits never stall behind
		// cold I/O and a partial AppendFIFO failure on pointer B can NEVER
		// expose pointer A's HeadWindow items before AdvanceWheel retries.
		byPtr := make(map[queue.PointerKey][]livePromo)
		ptrOrder := make([]queue.PointerKey, 0, 8)
		for _, lp := range live {
			if _, exists := byPtr[lp.ptr]; !exists {
				ptrOrder = append(ptrOrder, lp.ptr)
			}
			byPtr[lp.ptr] = append(byPtr[lp.ptr], lp)
		}

		kHot := t.AdaptiveKHot()
		if kHot < 1 {
			kHot = 1
		}

		type stormPtrPlan struct {
			ptr                 queue.PointerKey
			ptrHash             coldqueue.PointerHash
			parked              bool
			curTier             ColdStorageTier
			curShallowBytes     int64
			targetTier          ColdStorageTier
			addedShallow        int64
			shadowedShallow     int64
			shadowedShallowByts int64
			shallowMinMutLSN    uint64
			promoDeadSkipped    int64
			hotSlice            []livePromo
			coldSlice           []livePromo
			prioItems           []coldqueue.ColdItem
			normItems           []coldqueue.ColdItem
			prioHints           []coldqueue.ColdLocHint
			normHints           []coldqueue.ColdLocHint
			minColdAtMS         int64
			maxNormAtMS         int64
			prioWritten         bool
			normWritten         bool
			shallowWritten      bool
			promotedWritten     bool
		}
		plans := make([]stormPtrPlan, 0, len(ptrOrder))
		var unregDelKeys []ColdIndexDeleteKey
		freeAllPlanHandles := func() {
			for i := range plans {
				for j := range plans[i].hotSlice {
					if plans[i].hotSlice[j].handle != InvalidArenaHandle {
						_ = t.arena.Free(plans[i].hotSlice[j].handle)
						plans[i].hotSlice[j].handle = InvalidArenaHandle
					}
				}
			}
		}

		totalHot := 0
		for _, ptr := range ptrOrder {
			items := byPtr[ptr]
			sort.Slice(items, func(i, j int) bool {
				if items[i].ci.AtMS != items[j].ci.AtMS {
					return items[i].ci.AtMS < items[j].ci.AtMS
				}
				return items[i].ci.ItemIDHash.Less(items[j].ci.ItemIDHash)
			})

			ptrHash := ptr.PointerHash()
			st := t.stripeOf(ptr)
			st.mu.Lock()
			_, ptrRegistered := t.ptrReg.Lookup(ptrHash)
			if !ptrRegistered {
				st.mu.Unlock()
				for i := range items {
					ci := items[i].ci
					unregDelKeys = append(unregDelKeys, ColdIndexDeleteKey{
						ItemIDHash: ci.ItemIDHash,
						GroupID:    ci.GroupID,
						MaxMutLSN:  coldItemMutLSN(ci),
					})
				}
				continue
			}
			var hwLen int
			var parked bool
			var curTier ColdStorageTier
			var curShallowBytes int64
			coldFloor := coldqueue.EmptyWatermarkMS
			coldTailMax := emptyColdTailMaxMS
			normPoppedMax := emptyColdTailMaxMS
			if ps := st.ptrs[ptr]; ps != nil {
				hwLen = ps.hw.Len()
				parked = ps.parked
				curTier = ps.coldStorageTier
				curShallowBytes = ps.shallowFIFOBytes
				coldFloor = ps.hw.coldFloorMS
				coldTailMax = ps.hw.coldTailMaxAtMS
				normPoppedMax = ps.normPoppedMaxAtMS
			}
			st.mu.Unlock()

			ptrKHot := kHot
			if parked {
				ptrKHot = 0
			}
			hotRoom := ptrKHot - hwLen
			if hotRoom < 0 {
				hotRoom = 0
			}
			if hotRoom > len(items) {
				hotRoom = len(items)
			}

			hotSlice := items[:hotRoom]
			coldSlice := items[hotRoom:]

			// Allocate hot arena handles up to hotRoom; if arena headroom runs
			// out in storm mode, overflow the remainder directly to coldSlice.
			for i := range hotSlice {
				ci := hotSlice[i].ci
				h, encLen, err := t.arena.AllocPackedItemRespectingReserved(ci.ItemID, ci.ConstraintKeys, ci.Payload)
				if err != nil {
					if errors.Is(err, errArenaOutOfMemory) {
						rem := make([]livePromo, 0, len(hotSlice)-i+len(coldSlice))
						rem = append(rem, hotSlice[i:]...)
						rem = append(rem, coldSlice...)
						hotSlice = hotSlice[:i]
						coldSlice = rem
						break
					}
					for j := 0; j < i; j++ {
						_ = t.arena.Free(hotSlice[j].handle)
					}
					freeAllPlanHandles()
					return 0, err
				}
				hotSlice[i].handle = h
				hotSlice[i].encLen = encLen
			}
			totalHot += len(hotSlice)

			plan := stormPtrPlan{
				ptr:             ptr,
				ptrHash:         ptrHash,
				parked:          parked,
				curTier:         curTier,
				curShallowBytes: curShallowBytes,
				hotSlice:        hotSlice,
				coldSlice:       coldSlice,
				minColdAtMS:     coldqueue.EmptyWatermarkMS,
				maxNormAtMS:     emptyColdTailMaxMS,
			}
			for i := range coldSlice {
				ci := *coldSlice[i].ci
				routePriority := (coldFloor != coldqueue.EmptyWatermarkMS && ci.AtMS < coldFloor) ||
					(coldTailMax != emptyColdTailMaxMS && ci.AtMS < coldTailMax) ||
					(normPoppedMax != emptyColdTailMaxMS && ci.AtMS < normPoppedMax)
				if routePriority {
					plan.prioItems = append(plan.prioItems, ci)
				} else {
					plan.normItems = append(plan.normItems, ci)
					if ci.AtMS > coldTailMax {
						coldTailMax = ci.AtMS
					}
					if ci.AtMS > plan.maxNormAtMS {
						plan.maxNormAtMS = ci.AtMS
					}
				}
				if ci.AtMS < plan.minColdAtMS {
					plan.minColdAtMS = ci.AtMS
				}
				if ci.AtMS < coldFloor {
					coldFloor = ci.AtMS
				}
			}
			plans = append(plans, plan)
		}

		if totalHot > 0 {
			t.trackerMu.Lock()
			capErr := t.tracker.EnsureCapacity(totalHot)
			t.trackerMu.Unlock()
			if capErr != nil {
				freeAllPlanHandles()
				return 0, capErr
			}
		}

		recordStormInFlight := func(cis []coldqueue.ColdItem) {
			if len(cis) == 0 {
				return
			}
			if t.stormPromotedInFlight == nil {
				t.stormPromotedInFlight = make(map[queue.ItemKey]uint64, len(cis))
			}
			for i := range cis {
				ci := &cis[i]
				mut := coldItemMutLSN(ci)
				if prev, exists := t.stormPromotedInFlight[ci.ItemIDHash]; !exists || mut > prev {
					t.stormPromotedInFlight[ci.ItemIDHash] = mut
				}
			}
		}

		commitWrittenColdPlan := func(p *stormPtrPlan, writeIdx bool, markDirty bool) error {
			var idxEntries []ColdIndexEntry
			var moved int64
			minAt := coldqueue.EmptyWatermarkMS
			maxNorm := emptyColdTailMaxMS
			appendWritten := func(cis []coldqueue.ColdItem, hints []coldqueue.ColdLocHint, isNorm bool) {
				recordStormInFlight(cis)
				for i := range cis {
					ci := &cis[i]
					moved++
					if ci.AtMS < minAt {
						minAt = ci.AtMS
					}
					if isNorm && ci.AtMS > maxNorm {
						maxNorm = ci.AtMS
					}
					if writeIdx && t.coldIdx != nil {
						var hint coldqueue.ColdLocHint
						if i < len(hints) {
							hint = hints[i]
						}
						idxEntries = append(idxEntries, ColdIndexEntry{
							ItemIDHash:  ci.ItemIDHash,
							GroupID:     ci.GroupID,
							PointerHash: p.ptrHash,
							AtMS:        ci.AtMS,
							EnqueueLSN:  ci.EnqueueLSN,
							MutLSN:      coldItemMutLSN(ci),
							ColdLoc:     hint,
							IsWheel:     false,
							ItemID:      ci.ItemID,
						})
					}
				}
			}
			if p.shallowWritten || p.promotedWritten {
				allCold := make([]coldqueue.ColdItem, 0, len(p.prioItems)+len(p.normItems))
				allCold = append(allCold, p.prioItems...)
				allCold = append(allCold, p.normItems...)
				recordStormInFlight(allCold)
				moved = int64(len(allCold))
				minAt = p.minColdAtMS
				maxNorm = p.maxNormAtMS
			} else {
				if p.prioWritten {
					appendWritten(p.prioItems, p.prioHints, false)
				}
				if p.normWritten {
					appendWritten(p.normItems, p.normHints, true)
				}
			}
			if moved == 0 {
				return nil
			}
			var putErr error
			if writeIdx && t.coldIdx != nil && len(idxEntries) > 0 {
				t.coldItemBloomAddEntries(idxEntries)
				putErr = t.coldIdx.PutBatch(t.currentSpillEpoch.Load(), idxEntries)
				if putErr != nil {
					t.recordColdIdxFatalErr(putErr)
				} else {
					t.coldSpillSeq.Add(1)
				}
			}
			var rollbackEvents []queue.ReadyEvent
			t.cmu.Lock()
			st := t.stripeOf(p.ptr)
			st.mu.Lock()
			if psCur := st.ptrs[p.ptr]; psCur != nil {
				if p.promoDeadSkipped > 0 {
					t.decPointerColdCountLocked(psCur, p.promoDeadSkipped, 0, true)
				}
				if p.shadowedShallow > 0 {
					t.decPointerColdCountLocked(psCur, p.shadowedShallow, 0, true)
				}
				if psCur.coldWheelCount >= moved {
					psCur.coldWheelCount -= moved
				} else {
					psCur.coldWheelCount = 0
				}
				if psCur.coldWheelCount == 0 {
					psCur.coldWheelMinAtMS = coldqueue.EmptyWatermarkMS
				}
				if psCur.coldCount > psCur.coldWheelCount {
					if p.targetTier != ColdStorageTierNone {
						psCur.setColdStorageTierLocked(t, p.targetTier)
						if p.targetTier == ColdStorageTierPebble {
							psCur.shallowFIFOBytes = max(int64(0), psCur.shallowFIFOBytes-p.shadowedShallowByts) + p.addedShallow
							psCur.noteShallowWriteLocked(p.shallowMinMutLSN)
						} else {
							psCur.shallowFIFOBytes = 0
							psCur.shallowTombSafeLSN = 0
							if p.promotedWritten {
								psCur.normPoppedMaxAtMS = emptyColdTailMaxMS
							}
						}
					}
					if p.promotedWritten {
						if minAt != coldqueue.EmptyWatermarkMS {
							psCur.hw.coldFloorMS = minAt
						}
						if maxNorm != emptyColdTailMaxMS {
							psCur.hw.coldTailMaxAtMS = maxNorm
						}
					} else {
						if minAt < psCur.hw.coldFloorMS {
							psCur.hw.coldFloorMS = minAt
						}
						if maxNorm > psCur.hw.coldTailMaxAtMS {
							psCur.hw.coldTailMaxAtMS = maxNorm
						}
					}
				}
				psCur.stateRev++
				t.updatePointerReadinessLocked(psCur, &rollbackEvents)
			} else {
				markDirty = true
			}
			if markDirty {
				st.markColdDirtyLocked(p.ptrHash)
			}
			st.mu.Unlock()
			t.emitEvents(rollbackEvents)
			t.cmu.Unlock()
			return putErr
		}

		// execute ALL Cold FIFO writes (shallow
		// Pebble 'q', atomic Pebble->ODirect promotion, or direct ODirect
		// AppendFIFO) across ALL pointers.
		stormShallowPinned := false
		defer func() {
			if stormShallowPinned {
				t.shallowSpillInFlight.Add(-1)
			}
		}()
		for pi := range plans {
			p := &plans[pi]
			if len(p.prioItems) == 0 && len(p.normItems) == 0 {
				continue
			}
			if t.coldIdx != nil && p.curTier != ColdStorageTierODirect {
				coldBytes := shallowBatchBytes(p.prioItems, p.normItems)
				canStayShallow := t.shallowColdEnabled &&
					((p.curTier == ColdStorageTierNone && coldBytes < t.shallowColdMaxBytes && t.odirectFIFOEmptyLocked(p.ptrHash)) ||
						(p.curTier == ColdStorageTierPebble && p.curShallowBytes+coldBytes < t.shallowColdMaxBytes))
				if canStayShallow {
					if !stormShallowPinned {
						t.shallowSpillInFlight.Add(1)
						stormShallowPinned = true
					}
					allCold := make([]coldqueue.ColdItem, 0, len(p.prioItems)+len(p.normItems))
					allCold = append(allCold, p.prioItems...)
					allCold = append(allCold, p.normItems...)
					wRes, wErr := t.writeShallowSpillUnderColdGateLocked(p.ptrHash, allCold, p.curTier == ColdStorageTierPebble)
					if wErr != nil {
						freeAllPlanHandles()
						for pj := 0; pj < pi; pj++ {
							_ = commitWrittenColdPlan(&plans[pj], true, true)
						}
						return 0, wErr
					}
					p.shallowWritten = true
					p.addedShallow = wRes.addedBytes
					p.shadowedShallow = wRes.shadowedCount
					p.shadowedShallowByts = wRes.shadowedBytes
					p.shallowMinMutLSN = wRes.minMutLSN
					p.targetTier = ColdStorageTierPebble
					t.hasEverSpilled.Store(true)
					continue
				}
				if p.curTier == ColdStorageTierPebble {
					allCold := make([]coldqueue.ColdItem, 0, len(p.prioItems)+len(p.normItems))
					allCold = append(allCold, p.prioItems...)
					allCold = append(allCold, p.normItems...)
					pRes, pErr := t.promoteShallowAndAppendODirectUnderColdGateLocked(p.ptr, p.parked, allCold)
					if pRes.appendedODirect {
						p.promotedWritten = true
						p.promoDeadSkipped = pRes.deadSkipped
						p.targetTier = ColdStorageTierODirect
						if pRes.minAtMS < p.minColdAtMS {
							p.minColdAtMS = pRes.minAtMS
						}
						if pRes.maxAtMS > p.maxNormAtMS {
							p.maxNormAtMS = pRes.maxAtMS
						}
						t.hasEverSpilled.Store(true)
					}
					if pErr != nil {
						freeAllPlanHandles()
						endIdx := pi
						if pRes.appendedODirect {
							endIdx = pi + 1
						}
						for pj := 0; pj < endIdx; pj++ {
							_ = commitWrittenColdPlan(&plans[pj], true, true)
						}
						return 0, pErr
					}
					continue
				}
			}
			p.targetTier = ColdStorageTierODirect
			if len(p.prioItems) > 0 {
				hints, err := t.cold.AppendFIFO(t.vshard, p.ptrHash, coldqueue.LanePriority, p.parked, p.prioItems)
				if err != nil {
					t.recordColdFatalErr(err)
					freeAllPlanHandles()
					for pj := 0; pj < pi; pj++ {
						_ = commitWrittenColdPlan(&plans[pj], true, true)
					}
					return 0, err
				}
				p.prioHints = hints
				p.prioWritten = true
				t.hasEverSpilled.Store(true)
			}
			if len(p.normItems) > 0 {
				hints, err := t.cold.AppendFIFO(t.vshard, p.ptrHash, coldqueue.LaneNormal, p.parked, p.normItems)
				if err != nil {
					t.recordColdFatalErr(err)
					freeAllPlanHandles()
					for pj := 0; pj <= pi; pj++ {
						_ = commitWrittenColdPlan(&plans[pj], true, true)
					}
					return 0, err
				}
				p.normHints = hints
				p.normWritten = true
				t.hasEverSpilled.Store(true)
			}
		}

		// Write ColdIndex entries for all ColdFIFO-appended items strictly OFF
		// cmu BEFORE acquiring cmu to commit any HeadWindow items.
		if t.coldIdx != nil {
			var allEntries []ColdIndexEntry
			for pi := range plans {
				p := &plans[pi]
				appendIdxEntries := func(cis []coldqueue.ColdItem, hints []coldqueue.ColdLocHint) {
					for i := range cis {
						ci := &cis[i]
						var hint coldqueue.ColdLocHint
						if i < len(hints) {
							hint = hints[i]
						}
						allEntries = append(allEntries, ColdIndexEntry{
							ItemIDHash:  ci.ItemIDHash,
							GroupID:     ci.GroupID,
							PointerHash: p.ptrHash,
							AtMS:        ci.AtMS,
							EnqueueLSN:  ci.EnqueueLSN,
							MutLSN:      coldItemMutLSN(ci),
							ColdLoc:     hint,
							IsWheel:     false,
							ItemID:      ci.ItemID,
						})
					}
				}
				if p.prioWritten {
					appendIdxEntries(p.prioItems, p.prioHints)
				}
				if p.normWritten {
					appendIdxEntries(p.normItems, p.normHints)
				}
			}
			if len(allEntries) > 0 {
				t.coldItemBloomAddEntries(allEntries)
				if putErr := t.coldIdx.PutBatch(t.currentSpillEpoch.Load(), allEntries); putErr != nil {
					t.recordColdIdxFatalErr(putErr)
					freeAllPlanHandles()
					for pi := range plans {
						_ = commitWrittenColdPlan(&plans[pi], false, true)
					}
					return 0, putErr
				}
				t.coldSpillSeq.Add(1)
			}
		}

		// all ColdFIFO and ColdIndex
		// writes succeeded — commit HeadWindow insertions, wheel->FIFO
		// accounting, dead item cleanup, and ReadyEvent emission atomically.
		t.cmu.Lock()
		if totalHot > 0 {
			t.trackerMu.Lock()
			capErr := t.tracker.EnsureCapacity(totalHot)
			t.trackerMu.Unlock()
			if capErr != nil {
				t.cmu.Unlock()
				freeAllPlanHandles()
				for pi := range plans {
					_ = commitWrittenColdPlan(&plans[pi], false, true)
				}
				return 0, capErr
			}
		}

		var batchEvents []queue.ReadyEvent
		var batchDelKeys []ColdIndexDeleteKey
		promoted := 0
		for pi := range plans {
			p := &plans[pi]
			st := t.stripeOf(p.ptr)
			st.mu.Lock()

			for i := range p.hotSlice {
				hp := &p.hotSlice[i]
				ci := hp.ci
				mutLSN := coldItemMutLSN(ci)
				t.trackerMu.Lock()
				_, ptrRegistered := t.ptrReg.Lookup(ci.PointerHash)
				deadOrTracked := !ptrRegistered ||
					t.tracker.HasItem(ci.ItemIDHash) ||
					t.tombstones.IsColdItemDead(p.ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN)
				if deadOrTracked {
					t.trackerMu.Unlock()
					_ = t.arena.Free(hp.handle)
					if psCur := st.ptrs[p.ptr]; psCur != nil {
						t.decPointerColdCountLocked(psCur, 0, 1, true)
					}
					batchDelKeys = append(batchDelKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
					continue
				}
				ps := t.getOrCreatePointerLocked(st, p.ptr)
				if !ps.hw.Insert(hotEntry{
					AtMS:                ci.AtMS,
					ItemIDHash:          ci.ItemIDHash,
					GroupID:             ci.GroupID,
					EnqueueLSN:          ci.EnqueueLSN,
					LastMutLSN:          mutLSN,
					Flags:               ci.Flags,
					Attempt:             ci.Attempt,
					ScavengeCount:       ci.ScavengeCount,
					ProvisionalExpiries: ci.ProvisionalExpiries,
					ArenaHandle:         hp.handle,
					EncodedLen:          hp.encLen,
				}) {
					t.trackerMu.Unlock()
					_ = t.arena.Free(hp.handle)
					t.decPointerColdCountLocked(ps, 0, 1, true)
					batchDelKeys = append(batchDelKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
					continue
				}
				t.decPointerColdCountLocked(ps, 0, 1, false)
				t.hotItemCount.Add(1)
				st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
				_ = t.tracker.Upsert(ci.GroupID, JobRef{
					ItemIDHash:  ci.ItemIDHash,
					PointerHash: ci.PointerHash,
					AtMS:        ci.AtMS,
					EnqueueLSN:  ci.EnqueueLSN,
					LastMutLSN:  mutLSN,
					StateFlags:  jobFlagInHot,
				})
				t.trackerMu.Unlock()
				batchDelKeys = append(batchDelKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
				promoted++
			}

			if len(p.coldSlice) > 0 {
				liveCold := 0
				hadDead := false
				for i := range p.coldSlice {
					ci := p.coldSlice[i].ci
					if t.tombstones.IsColdItemDead(p.ptr.Scope.L4, p.ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci)) {
						hadDead = true
					} else {
						liveCold++
					}
				}
				if psCur := st.ptrs[p.ptr]; psCur != nil {
					if p.promoDeadSkipped > 0 {
						t.decPointerColdCountLocked(psCur, p.promoDeadSkipped, 0, true)
					}
					if p.shadowedShallow > 0 {
						t.decPointerColdCountLocked(psCur, p.shadowedShallow, 0, true)
					}
					moved := int64(len(p.coldSlice))
					if psCur.coldWheelCount >= moved {
						psCur.coldWheelCount -= moved
					} else {
						psCur.coldWheelCount = 0
					}
					if psCur.coldWheelCount == 0 {
						psCur.coldWheelMinAtMS = coldqueue.EmptyWatermarkMS
					}
					if psCur.coldCount > psCur.coldWheelCount {
						if p.targetTier != ColdStorageTierNone {
							psCur.setColdStorageTierLocked(t, p.targetTier)
							if p.targetTier == ColdStorageTierPebble {
								psCur.shallowFIFOBytes = max(int64(0), psCur.shallowFIFOBytes-p.shadowedShallowByts) + p.addedShallow
								psCur.noteShallowWriteLocked(p.shallowMinMutLSN)
							} else {
								psCur.shallowFIFOBytes = 0
								psCur.shallowTombSafeLSN = 0
								if p.promotedWritten {
									psCur.normPoppedMaxAtMS = emptyColdTailMaxMS
								}
							}
						}
						if p.promotedWritten {
							if p.minColdAtMS != coldqueue.EmptyWatermarkMS {
								psCur.hw.coldFloorMS = p.minColdAtMS
							}
							if p.maxNormAtMS != emptyColdTailMaxMS {
								psCur.hw.coldTailMaxAtMS = p.maxNormAtMS
							}
						} else {
							if p.minColdAtMS < psCur.hw.coldFloorMS {
								psCur.hw.coldFloorMS = p.minColdAtMS
							}
							if p.maxNormAtMS > psCur.hw.coldTailMaxAtMS {
								psCur.hw.coldTailMaxAtMS = p.maxNormAtMS
							}
						}
					}
					psCur.stateRev++
					promoted += liveCold
				} else {
					// Pointer was canceled/pruned concurrently during the FIFO write;
					// do not resurrect ps — mark dirty so coldOpDropPtr drops
					// the newly appended FIFO blocks.
					hadDead = true
				}
				if hadDead {
					st.markColdDirtyLocked(p.ptrHash)
				}
			}

			if psCur := st.ptrs[p.ptr]; psCur != nil {
				t.updatePointerReadinessLocked(psCur, &batchEvents)
				t.maybePrunePointerLocked(st, psCur)
			}
			st.mu.Unlock()
		}
		evictedDead := applyDeadLocked(&batchEvents, &batchDelKeys)
		if len(unregDelKeys) > 0 {
			batchDelKeys = append(batchDelKeys, unregDelKeys...)
		}
		t.retirePendingIdxMasksLocked(batchDelKeys)
		t.emitEvents(batchEvents)
		t.cmu.Unlock()
		*delKeys = append(*delKeys, batchDelKeys...)
		finishEvictedDeadOffCmu(evictedDead)
		return promoted, nil
	}

	// Non-storm path: pre-allocate ALL arena handles strictly OFF cmu before
	// mutating ANY item, honoring bytes pre-reserved for staged primary
	// Enqueue/CommitLease/Requeue mutations.
	for i := range live {
		ci := live[i].ci
		h, encLen, err := t.arena.AllocPackedItemRespectingReserved(ci.ItemID, ci.ConstraintKeys, ci.Payload)
		if err != nil {
			for j := 0; j < i; j++ {
				_ = t.arena.Free(live[j].handle)
			}
			if errors.Is(err, errArenaOutOfMemory) {
				err = queue.ErrArenaFull
			}
			return 0, err
		}
		live[i].handle = h
		live[i].encLen = encLen
	}

	// Acquire cmu ONLY for the fast RAM commit + ReadyEvent emission phase.
	t.cmu.Lock()
	t.trackerMu.Lock()
	capErr := t.tracker.EnsureCapacity(len(live))
	t.trackerMu.Unlock()
	if capErr != nil {
		t.cmu.Unlock()
		for j := range live {
			_ = t.arena.Free(live[j].handle)
		}
		return 0, capErr
	}

	var batchEvents []queue.ReadyEvent
	var batchDelKeys []ColdIndexDeleteKey
	evictedDead := applyDeadLocked(&batchEvents, &batchDelKeys)

	promoted := 0
	for i := range live {
		p := &live[i]
		ci := p.ci
		mutLSN := coldItemMutLSN(ci)
		st := t.stripeOf(p.ptr)
		st.mu.Lock()

		t.trackerMu.Lock()
		_, ptrRegistered := t.ptrReg.Lookup(ci.PointerHash)
		deadOrTracked := !ptrRegistered ||
			t.tracker.HasItem(ci.ItemIDHash) ||
			t.tombstones.IsColdItemDead(p.ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN)
		if deadOrTracked {
			t.trackerMu.Unlock()
			_ = t.arena.Free(p.handle)
			if ps := st.ptrs[p.ptr]; ps != nil {
				t.decPointerColdCountLocked(ps, 0, 1, true)
				t.updatePointerReadinessLocked(ps, &batchEvents)
				t.maybePrunePointerLocked(st, ps)
			}
			st.mu.Unlock()
			batchDelKeys = append(batchDelKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
			continue
		}

		ps := t.getOrCreatePointerLocked(st, p.ptr)
		inserted := ps.hw.Insert(hotEntry{
			AtMS:                ci.AtMS,
			ItemIDHash:          ci.ItemIDHash,
			GroupID:             ci.GroupID,
			EnqueueLSN:          ci.EnqueueLSN,
			LastMutLSN:          mutLSN,
			Flags:               ci.Flags,
			Attempt:             ci.Attempt,
			ScavengeCount:       ci.ScavengeCount,
			ProvisionalExpiries: ci.ProvisionalExpiries,
			ArenaHandle:         p.handle,
			EncodedLen:          p.encLen,
		})
		if !inserted {
			t.trackerMu.Unlock()
			_ = t.arena.Free(p.handle)
			t.decPointerColdCountLocked(ps, 0, 1, true)
			t.updatePointerReadinessLocked(ps, &batchEvents)
			t.maybePrunePointerLocked(st, ps)
			st.mu.Unlock()
			batchDelKeys = append(batchDelKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
			continue
		}
		st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
		t.decPointerColdCountLocked(ps, 0, 1, false)
		t.hotItemCount.Add(1)
		_ = t.tracker.Upsert(ci.GroupID, JobRef{
			ItemIDHash:  ci.ItemIDHash,
			PointerHash: ci.PointerHash,
			AtMS:        ci.AtMS,
			EnqueueLSN:  ci.EnqueueLSN,
			LastMutLSN:  mutLSN,
			StateFlags:  jobFlagInHot,
		})
		t.trackerMu.Unlock()
		batchDelKeys = append(batchDelKeys, ColdIndexDeleteKey{ItemIDHash: ci.ItemIDHash, GroupID: ci.GroupID, MaxMutLSN: mutLSN})
		t.updatePointerReadinessLocked(ps, &batchEvents)
		st.mu.Unlock()
		promoted++
	}
	t.retirePendingIdxMasksLocked(batchDelKeys)
	t.emitEvents(batchEvents)
	t.cmu.Unlock()
	*delKeys = append(*delKeys, batchDelKeys...)
	finishEvictedDeadOffCmu(evictedDead)
	return promoted, nil
}

// makeWheelCopyCheck returns the single-goroutine tombstone/superseded check
// used by AdvanceWheel / AdvanceWheelWithStats (resolving evicted pointers via
// ColdIndex 'h', lock rank 25/26 -> 27/28). Positive PointerHash->PointerKey
// hits from ColdIndex are memoized for the duration of the single pass because
// PointerHash->PointerKey mappings are immutable; live tombstones are still
// checked on every item.
func (t *Table) makeWheelCopyCheck() coldqueue.ItemTombstoneCheck {
	var ptrCache map[coldqueue.PointerHash]queue.PointerKey
	return func(ci *coldqueue.ColdItem) bool {
		ptr, ok := t.ptrReg.Lookup(ci.PointerHash)
		if !ok && ptrCache != nil {
			ptr, ok = ptrCache[ci.PointerHash]
		}
		if !ok {
			var err error
			ptr, ok, err = t.resolvePointerKey(ci.PointerHash)
			if err != nil {
				// Conservative on transient read error: never drop a live item.
				return false
			}
			if !ok {
				return true
			}
			if ptrCache == nil {
				ptrCache = make(map[coldqueue.PointerHash]queue.PointerKey, 64)
			}
			ptrCache[ci.PointerHash] = ptr
		}
		return t.tombstones.IsColdItemDead(ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci))
	}
}

// makeWheelCopyCheckUpTo returns a tombstone/superseded check for cold
// maintenance (TrimDeadWheel, DefragStepItems) that ignores unpersisted
// tombstones/rules/superseded entries committed above maxTombLSN.
func (t *Table) makeWheelCopyCheckUpTo(maxTombLSN uint64) coldqueue.ItemTombstoneCheck {
	return t.makeWheelCopyCheckUpToTracked(maxTombLSN, nil)
}

// makeWheelCopyCheckUpToTracked is like makeWheelCopyCheckUpTo, but sets
// inconclusive when an unregistered pointer cannot be proven dead at
// maxTombLSN (e.g. a BulkCancelRule requires Scope.L4 while newer unpersisted
// commits are still in flight). Callers such as DefragStepItems MUST NOT stamp
// ScrubBarrierLSN when inconclusive is set, preventing dead items from being
// copied forward under a higher barrier and resurrected after tombstone GC.
func (t *Table) makeWheelCopyCheckUpToTracked(maxTombLSN uint64, inconclusive *atomic.Bool) coldqueue.ItemTombstoneCheck {
	if maxTombLSN == 0 {
		return func(_ *coldqueue.ColdItem) bool {
			if inconclusive != nil {
				inconclusive.Store(true)
			}
			return false
		}
	}
	return func(ci *coldqueue.ColdItem) bool {
		mutLSN := coldItemMutLSN(ci)
		ptr, ok, err := t.resolvePointerKey(ci.PointerHash)
		if err != nil {
			if inconclusive != nil {
				inconclusive.Store(true)
			}
			return false
		}
		if !ok {
			if t.tombstones.IsColdItemDeadUpTo([16]byte{}, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN, maxTombLSN) {
				return true
			}
			// Only treat an unregistered pointer as dead once all committed and
			// applied mutations (including any in-flight CancelPointer) are
			// durably persisted.
			if t.committed.Load() <= maxTombLSN && t.appliedLSN.Load() <= maxTombLSN {
				return true
			}
			if inconclusive != nil {
				inconclusive.Store(true)
			}
			return false
		}
		return t.tombstones.IsColdItemDeadUpTo(ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN, maxTombLSN)
	}
}

// makePointerCopyCheck returns the leaf-locked tombstone/superseded check used
// by PopFIFO for ptr's cold FIFO.
func (t *Table) makePointerCopyCheck(ptr queue.PointerKey) coldqueue.ItemTombstoneCheck {
	ptrHash := ptr.PointerHash()
	scope := ptr.Scope.L4
	return func(ci *coldqueue.ColdItem) bool {
		return t.tombstones.IsColdItemDead(scope, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci))
	}
}

// makePointerCopyCheckUpTo returns a persisted-LSN-gated tombstone/superseded
// check for TrimDeadHead on ptr's cold FIFO.
func (t *Table) makePointerCopyCheckUpTo(ptr queue.PointerKey, maxTombLSN uint64) coldqueue.ItemTombstoneCheck {
	if maxTombLSN == 0 {
		return func(_ *coldqueue.ColdItem) bool { return false }
	}
	ptrHash := ptr.PointerHash()
	scope := ptr.Scope.L4
	return func(ci *coldqueue.ColdItem) bool {
		return t.tombstones.IsColdItemDeadUpTo(scope, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci), maxTombLSN)
	}
}
