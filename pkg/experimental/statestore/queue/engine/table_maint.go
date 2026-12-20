package engine

import (
	"context"
	"math"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// DetectExpiredLeases is the pure-read half of lease scavenging (no mutations).
func (t *Table) DetectExpiredLeases(nowMS int64, maxItems int) []ExpiredLease {
	if maxItems <= 0 {
		maxItems = 256
	}
	return t.inProg.DetectExpiredLeases(nowMS, maxItems)
}

// Scavenge releases expired primary-local volatile provisional reservations in
// DRAM (0 WAL) and stages explicit OpRequeue (or OpAckLease for canceled items)
// WAL records for expired confirmed leases so followers never mutate on local
// timers.
func (t *Table) Scavenge(ctx context.Context, req queue.ScavengeReq) (queue.ScavengeResp, error) {
	if t.closed.Load() {
		return queue.ScavengeResp{}, queue.ErrClosed
	}
	if gate, ok := t.log.(runtimeWriteGate); ok {
		if err := gate.checkPrimaryWrite(); err != nil {
			return queue.ScavengeResp{}, err
		}
	}
	maxItems := req.MaxItems
	if maxItems <= 0 {
		maxItems = 256
	}
	nowMS := t.stampedNowMS()

	// reserve part of each pass for confirmed leases.  alternate single
	// slots so a continuous backlog in either heap cannot block the other.
	expired := t.inProg.DetectExpiredLeases(nowMS, maxItems)
	provLimit := maxItems - min(len(expired), maxItems/2)
	if maxItems == 1 && len(expired) > 0 && t.scavengeTurn.Add(1)%2 == 0 {
		provLimit = 0
	}
	var volResp queue.ScavengeResp
	var expiredProv []provEntry
	if provLimit > 0 {
		expiredProv = t.prov.CollectExpired(nowMS, provLimit)
	}
	if len(expiredProv) > 0 {
		byPtr := make(map[queue.PointerKey][]provEntry, len(expiredProv))
		for _, pe := range expiredProv {
			byPtr[pe.Pointer] = append(byPtr[pe.Pointer], pe)
		}
		for ptr, entries := range byPtr {
			var events []queue.ReadyEvent
			var notifyExternal bool
			var deaths []string
			st := t.stripeOf(ptr)
			st.mu.Lock()
			ps := st.ptrs[ptr]
			var wasAwaiting bool
			if ps != nil {
				wasAwaiting = ps.awaitingConfirmLocked()
			}
			releasedAny := false
			for _, pe := range entries {
				deleted, ok := t.prov.DeleteIfExpired(pe.ItemIDHash, pe.LeaseToken, nowMS)
				if !ok {
					continue
				}
				releasedAny = true
				volResp.ProvisionalRequeued++
				volResp.Requeued++
				deaths = append(deaths, deleted.clientIDString())
				if ps != nil {
					ps.decProvisionalLocked()
					ps.hw.UpdateByID(pe.ItemIDHash, func(he *hotEntry) {
						he.ProvisionalExpiries++
					})
				}
			}
			if releasedAny && ps != nil {
				if ps.provisionalCount > 0 {
					ps.provisionalLeaseUntilMS = t.prov.MaxExpiryForPointer(ptr)
				}
				ps.resetProvisionalWindowLocked()
				if t.recordUnhydratedAwaitingTransitionLocked(ps, wasAwaiting, &events) {
					notifyExternal = true
				} else if !ps.coldMetaLoaded && wasAwaiting && !ps.awaitingConfirmLocked() {
					ps.readyEventSeq = t.readyGen.Add(1)
					notifyExternal = true
				}
				t.updatePointerReadinessLocked(ps, &events)
				t.maybePrunePointerLocked(st, ps)
			}
			st.mu.Unlock()
			t.emitEvents(events)
			if notifyExternal {
				t.notifyExternalReady()
			}
			for _, cid := range deaths {
				t.telemetry.RecordScavenge(nowMS, ptr, cid, true)
			}
		}
	}

	expired = expired[:min(len(expired), maxItems-volResp.Requeued)]
	if len(expired) == 0 {
		return volResp, nil
	}

	sim.BuggifyYield("queue.scavenge.before_stage")

	muts := make([]Mutation, 0, len(expired))
	var preResp queue.ScavengeResp
	type deathRec struct {
		itemIDHash queue.ItemKey
		ptr        queue.PointerKey
		clientID   string
	}
	var deaths []deathRec

	for _, ex := range expired {
		canceled := false
		if t.tombstones.HasAny() && !queue.IsFinalizePointer(ex.Pointer) && !queue.IsFinalizeItemKey(ex.GroupID, ex.ItemIDHash) {
			canceled = t.tombstones.IsColdItemCanceled(ex.Pointer.Scope.L4, ex.Pointer.PointerHash(), ex.GroupID, ex.ItemIDHash, ex.EnqueueLSN, ex.LastMutLSN)
		}
		if canceled {
			muts = append(muts, Mutation{
				Op:         OpAckLease,
				ItemIDHash: ex.ItemIDHash,
				LeaseToken: ex.LeaseToken,
				NowMS:      nowMS,
				IsScavenge: true,
			})
			preResp.DroppedCanceled++
		} else {
			// Confirmed lease expiry (executor died mid-execution): increment
			// ScavengeCount; sequential pointers preserve head-of-line AtMS.
			newAt := nowMS + req.RequeueDelayMS
			st := t.stripeOf(ex.Pointer)
			st.mu.Lock()
			if ps := st.ptrs[ex.Pointer]; ps != nil && ps.sequential {
				newAt = ex.AtMS
			}
			st.mu.Unlock()

			muts = append(muts, Mutation{
				Op:                      OpRequeue,
				ItemIDHash:              ex.ItemIDHash,
				LeaseToken:              ex.LeaseToken,
				AtMS:                    newAt,
				NowMS:                   nowMS,
				ConfirmedScavenge:       true,
				IsScavenge:              true,
				ExpectedExpiresAtMS:     ex.LeaseExpiresAtMS,
				HasExpectedLeaseVersion: true,
				ExpectedLeaseVersion:    ex.LeaseVersion,
			})
			preResp.ConfirmedRequeued++
			preResp.Requeued++
			deaths = append(deaths, deathRec{itemIDHash: ex.ItemIDHash, ptr: ex.Pointer, clientID: ex.ClientID})
		}
	}

	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		return volResp, err
	}
	s, err := t.stagePreparedBypassLocked(rec)
	if err != nil {
		return volResp, err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return volResp, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return volResp, out.err
	}

	resp := preResp
	var scavengedSet map[queue.ItemKey]struct{}
	if out != nil {
		resp = queue.ScavengeResp{
			Requeued:          out.confirmedRequeued,
			ConfirmedRequeued: out.confirmedRequeued,
			DroppedCanceled:   out.droppedCanceled,
			ScavengeDropped:   out.scavengeDropped,
		}
		if len(out.scavengedIDs) > 0 {
			scavengedSet = make(map[queue.ItemKey]struct{}, len(out.scavengedIDs))
			for _, id := range out.scavengedIDs {
				scavengedSet[id] = struct{}{}
			}
		}
	}
	for _, d := range deaths {
		if out != nil {
			if _, ok := scavengedSet[d.itemIDHash]; !ok {
				continue
			}
		}
		t.telemetry.RecordScavenge(nowMS, d.ptr, d.clientID, false)
	}
	resp.Requeued += volResp.Requeued
	resp.ProvisionalRequeued += volResp.ProvisionalRequeued
	return resp, nil
}

// CollectExpiredParks returns parked pointers whose WakeAtMS <= nowMS (pure read).
func (t *Table) CollectExpiredParks(nowMS int64) []queue.PointerKey {
	return t.l0.CollectExpiredParks(nowMS)
}

// CollectExpiredParksLimit returns up to maxItems earliest parked pointers
// whose WakeAtMS <= nowMS (all if maxItems <= 0) without mutating state (pure read).
func (t *Table) CollectExpiredParksLimit(nowMS int64, maxItems int) []queue.PointerKey {
	return t.l0.CollectExpiredParksLimit(nowMS, maxItems)
}

// maxUnparkExpiredBatch bounds the number of OpUnparkBucket mutations per WAL
// record so huge expired-park sweeps stay well below the 32 MiB WAL record cap.
const maxUnparkExpiredBatch = 4096

// UnparkExpired stages explicit OpUnparkBucket WAL records for every parked
// pointer whose WakeAtMS <= nowMS, chunking large sweeps into bounded WAL
// batches of at most maxUnparkExpiredBatch pointers each.
func (t *Table) UnparkExpired(ctx context.Context, nowMS int64) (int, error) {
	return t.UnparkExpiredLimit(ctx, nowMS, 0)
}

// UnparkExpiredLimit stages explicit OpUnparkBucket WAL records for up to
// maxPointers earliest parked pointers whose WakeAtMS <= nowMS (all expired
// pointers when maxPointers <= 0), chunking large sweeps into bounded WAL
// batches of at most maxUnparkExpiredBatch pointers each.
func (t *Table) UnparkExpiredLimit(ctx context.Context, nowMS int64, maxPointers int) (int, error) {
	if t.closed.Load() {
		return 0, queue.ErrClosed
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
	if floor := t.lastAppliedNowMS.Load(); floor > nowMS {
		nowMS = floor
	}
	expired := t.l0.CollectExpiredParksLimit(nowMS, maxPointers)
	if len(expired) == 0 {
		return 0, nil
	}
	unparked := 0
	muts := make([]Mutation, 0, min(len(expired), maxUnparkExpiredBatch))
	for start := 0; start < len(expired); start += maxUnparkExpiredBatch {
		if t.closed.Load() {
			return unparked, queue.ErrClosed
		}
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return unparked, err
			}
		}
		end := min(start+maxUnparkExpiredBatch, len(expired))
		muts = muts[:0]
		for _, ptr := range expired[start:end] {
			muts = append(muts, Mutation{
				Op:                  OpUnparkBucket,
				GroupScope:          ptr.Scope.L4,
				Pointer:             ptr,
				HasPointer:          true,
				ConditionalOnExpiry: true,
				NowMS:               nowMS,
			})
		}
		rec, err := t.prepareOverlayRec(muts, true)
		if err != nil {
			return unparked, err
		}
		s, err := t.stagePreparedBypassLocked(rec)
		if err != nil {
			return unparked, err
		}
		finErr := t.log.Finish(ctx, s)
		if finErr != nil {
			t.releaseOverlayRec(rec)
			return unparked, finErr
		}
		out := t.waitOverlayOutcome(s.LSN, rec)
		t.releaseOverlayRec(rec)
		if out != nil && out.err != nil {
			return unparked, out.err
		}
		unparked += end - start
	}
	return unparked, nil
}

// RotateSketches rotates cur -> prev on all active HyperLogLog windows.
func (t *Table) RotateSketches() {
	t.telemetry.RotateHLL()
}

// GCTombstones purges tombstones, BulkCancelRules, and superseded entries
// older than all live cold segments, retained WAL segments, and active catchup
// snapshots.
func (t *Table) GCTombstones(minLiveColdSegLSN, walOldestRetainedLSN, minCatchupSnapLSN uint64) int {
	return t.gcTombstonesAt(t.restoreGen.Load(), minLiveColdSegLSN, walOldestRetainedLSN, minCatchupSnapLSN)
}

// gcTombstonesAt does nothing if a restore ran after the caller read gen.  the
// restore brings back records and tombstones that the limits do not cover.
func (t *Table) gcTombstonesAt(gen, minLiveColdSegLSN, walOldestRetainedLSN, minCatchupSnapLSN uint64) int {
	t.reclaimMu.Lock()
	defer t.reclaimMu.Unlock()

	if t.restoreGen.Load() != gen || walOldestRetainedLSN == 0 || t.shallowSpillInFlight.Load() > 0 {
		return 0
	}
	if t.hasPendingIdxDeletes.Load() {
		// a reader can get a record before a refill retires it and check the
		// tombstones after this GC.  without the limit, a canceled item reads
		// as live.
		safe := t.ckptTombSafeLSN.Load()
		if safe == 0 {
			return 0
		}
		walOldestRetainedLSN = min(walOldestRetainedLSN, safe)
	}
	if minShallow := t.minShallowTombSafeLSN(); minShallow > 0 && (minLiveColdSegLSN == 0 || minShallow < minLiveColdSegLSN) {
		minLiveColdSegLSN = minShallow
	}
	var maxPtrRuleSafe uint64
	if t.unscrubbedDropLSN.Load() > 0 {
		maxPtrRuleSafe = math.MaxUint64
	}
	// Bump coldPrefetchGen unconditionally BEFORE GC removes tombstones so any
	// prefetched cold item read prior to GC cannot pass both IsColdItemDead and
	// coldPrefetchGen validation after its tombstone is pruned.
	t.coldPrefetchGen.Add(1)
	n := t.tombstones.GCWithBounds(minLiveColdSegLSN, walOldestRetainedLSN, minCatchupSnapLSN, maxPtrRuleSafe)
	t.coldGate.lastTombGC.Store(int64(t.clock.MonoNow()))
	return n
}

const maintainColdIdxScrubBudget = 4096

// ColdMaintStats summarizes one MaintainCold pass (safe on both leaders and followers).
type ColdMaintStats struct {
	FIFOItemsTrimmed    int
	WheelItemsTrimmed   int
	DefragReclaimed     int
	BlocksFreed         int
	TombstonesGCd       int
	ColdIdxScrubbedKeys int
	ColdIdxScrubPasses  int
}

func appendColdIndexDeleteKeys(dst []ColdIndexDeleteKey, keys []coldqueue.ColdIndexKey) []ColdIndexDeleteKey {
	for _, k := range keys {
		mutLSN := k.LastMutLSN
		if mutLSN < k.EnqueueLSN {
			mutLSN = k.EnqueueLSN
		}
		dst = append(dst, ColdIndexDeleteKey{
			ItemIDHash: k.ItemIDHash,
			GroupID:    k.GroupID,
			MaxMutLSN:  mutLSN,
		})
	}
	return dst
}

// MaintainCold performs replica-local cold storage reclamation and tombstone
// garbage collection without requiring leader ClaimBatch/PromoteDue:
//  1. Trims dead head prefixes on dirty cold FIFO pointers (TrimDeadHead).
//  2. Trims dead items from due/past cold wheel buckets (TrimDeadWheel).
//  3. Runs a bounded DefragStepItems pass across 0x10/0x11/0x12 blocks.
//  4. If unscrubbed cold pointer/bulk drops exist and cold storage is empty
//     past the latest durable checkpoint, advances ColdIndex aborted epochs
//     in O(1) so PointerTombstones and BulkCancelRules can be GC'd.
//  5. Runs LSN-safe GCTombstones bounded by cold.MinLiveSegmentLSN,
//     walOldestRetainedLSN, and minCatchupSnapLSN.
func (t *Table) MaintainCold(ctx context.Context, nowMS int64, walOldestRetainedLSN, minCatchupSnapLSN uint64) (ColdMaintStats, error) {
	if t.closed.Load() {
		return ColdMaintStats{}, queue.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ColdMaintStats{}, err
	}
	nowMS = t.EffectiveNowMS(nowMS)
	t.cmu.Lock()
	if !t.closed.Load() {
		t.runs.CompactIfSparse()
	}
	t.cmu.Unlock()
	if !t.closed.Load() {
		t.l0.CompactIfSparse()
		t.arena.ReclaimEmptySlabs(16)
	}
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if t.HasMaterializablePendingFinalizes() {
		if _, mErr := t.MaterializePendingFinalizes(256); mErr != nil {
			t.recordColdIdxErr(mErr)
			recordErr(mErr)
		}
	}
	if t.cold == nil && t.coldIdx == nil {
		return ColdMaintStats{
			TombstonesGCd: t.GCTombstones(0, walOldestRetainedLSN, minCatchupSnapLSN),
		}, firstErr
	}

	var stats ColdMaintStats
	var allDelKeys []ColdIndexDeleteKey
	var allEvents []queue.ReadyEvent
	var maintErr error
	recordMaintErr := func(err error) {
		if err != nil {
			t.recordColdMaintErr(err)
			if maintErr == nil {
				maintErr = err
			}
			recordErr(err)
		}
	}

	maintStore, hasMaint := t.cold.(coldqueue.ColdMaintenanceStore)

	t.coldGateMu.Lock()
	lockedAt := t.clock.MonoNow()
	if t.closed.Load() {
		t.coldGateMu.Unlock()
		return stats, queue.ErrClosed
	}
	t.drainPendingColdOpsUnderGateLocked()
	if wErr := t.drainPendingWheelDecsUnderColdGateLocked(&allEvents); wErr != nil {
		recordErr(wErr)
	}
	if fErr := t.drainPendingFIFODecsUnderColdGateLocked(&allEvents); fErr != nil {
		recordErr(fErr)
	}
	persistedLSN := t.persistedCommitLSN.Load()

	type dirtyPtr struct {
		stripeIdx int
		ptrHash   coldqueue.PointerHash
		dirtyGen  uint64
	}
	const maxDirtyPtrsPerPass = 64
	var dirty []dirtyPtr
	needShallowBarrierScan := t.shallowColdPtrCount.Load() > 0 && t.tombstones.HasAny() && walOldestRetainedLSN > 0
	for i := range t.stripes {
		if len(dirty) >= maxDirtyPtrsPerPass {
			break
		}
		st := &t.stripes[i]
		st.mu.Lock()
		for h := range st.coldDirtyPtrs {
			dirty = append(dirty, dirtyPtr{stripeIdx: i, ptrHash: h, dirtyGen: st.coldDirtyGen})
			if len(dirty) >= maxDirtyPtrsPerPass {
				break
			}
		}
		if needShallowBarrierScan && len(dirty) < maxDirtyPtrsPerPass {
			for ptr, ps := range st.ptrs {
				if ps.coldStorageTier != ColdStorageTierPebble || ps.coldFIFOCount() == 0 {
					continue
				}
				if ps.shallowTombSafeLSN > 0 && ps.shallowTombSafeLSN >= walOldestRetainedLSN {
					continue
				}
				ph := ptr.PointerHash()
				if _, alreadyDirty := st.coldDirtyPtrs[ph]; alreadyDirty {
					continue
				}
				dirty = append(dirty, dirtyPtr{stripeIdx: i, ptrHash: ph, dirtyGen: st.coldDirtyGen})
				if len(dirty) >= maxDirtyPtrsPerPass {
					break
				}
			}
		}
		st.mu.Unlock()
	}

	// 1. Trim dead head prefixes on dirty cold FIFO pointers (strictly gated on
	//    persistedCommitLSN so unpersisted commits never physically drop data).
	if (hasMaint || t.shallowColdEnabled || t.shallowColdPtrCount.Load() > 0 || t.evictedShallowPtrCount.Load() > 0) && persistedLSN > 0 && len(dirty) > 0 {
		for _, dp := range dirty {
			if err := ctx.Err(); err != nil {
				recordErr(err)
				break
			}
			st := &t.stripes[dp.stripeIdx]
			ptr, hasPtr := t.ptrReg.Lookup(dp.ptrHash)
			var curTier ColdStorageTier
			if hasPtr {
				st.mu.Lock()
				ps := st.ptrs[ptr]
				needHydrate := ps != nil && !ps.coldMetaLoaded
				hasDRAM := ps != nil
				if ps != nil {
					curTier = ps.coldStorageTier
				}
				st.mu.Unlock()
				if needHydrate {
					if _, hErr := t.hydratePointerUnderColdGateLocked(ptr); hErr != nil {
						if isRetryableColdIdxErr(hErr) {
							t.recordColdIdxRetryErr(hErr)
						} else {
							t.recordColdIdxFatalErr(hErr)
						}
						recordErr(hErr)
						continue
					}
					st.mu.Lock()
					ps = st.ptrs[ptr]
					hasDRAM = ps != nil
					stillUnhydrated := ps != nil && !ps.coldMetaLoaded
					if ps != nil {
						curTier = ps.coldStorageTier
					} else {
						curTier = ColdStorageTierNone
					}
					st.mu.Unlock()
					if stillUnhydrated {
						continue
					}
				}
				if !hasDRAM {
					hasPtr = false
				}
			}
			if !hasPtr {
				if t.coldEvictedPtrCount.Load() > 0 && t.coldIdx != nil {
					maxValid, aborted := t.coldIdxReadState()
					if ePtr, ok, rErr := t.resolvePointerKeyAt(dp.ptrHash, maxValid, aborted); rErr != nil {
						recordErr(rErr)
						continue
					} else if ok {
						if meta, hasMeta, mErr := t.coldIdx.GetPointerMeta(ePtr.Scope.L4, dp.ptrHash, maxValid, aborted); mErr != nil {
							recordErr(mErr)
							continue
						} else if hasMeta && meta.ColdCount > 0 {
							// Live evicted pointer: handle wheel-only vs FIFO tiers.
							if meta.ColdCount == meta.ColdWheelCount {
								// Clear its coldDirtyPtrs entry once no Cold-FIFO lanes exist so
								// dirty evicted wheel pointers cannot starve TrimDeadHead's 64-ptr cap.
								if t.cold.ColdWatermarkMS(t.vshard, dp.ptrHash, coldqueue.LanePriority) == coldqueue.EmptyWatermarkMS &&
									t.cold.ColdWatermarkMS(t.vshard, dp.ptrHash, coldqueue.LaneNormal) == coldqueue.EmptyWatermarkMS {
									st.mu.Lock()
									if st.coldDirtyGen == dp.dirtyGen {
										delete(st.coldDirtyPtrs, dp.ptrHash)
									}
									st.mu.Unlock()
								}
								continue
							}
							if meta.StorageTier == ColdStorageTierPebble {
								safeTrimLSN := min(persistedLSN, t.appliedLSN.Load())
								if safeTrimLSN == 0 {
									continue
								}
								trimmed, trimmedBytes, newFloorMS, shallowEmpty, sErr := t.trimDeadShallowFIFOUnderColdGateLocked(ePtr, dp.ptrHash, safeTrimLSN)
								if sErr != nil {
									if isRetryableColdIdxErr(sErr) {
										t.recordColdIdxRetryErr(sErr)
									} else {
										t.recordColdIdxFatalErr(sErr)
									}
									recordErr(sErr)
									continue
								}
								stats.FIFOItemsTrimmed += int(trimmed)
								applyErr := t.applyConsumedFIFORemovalUnderColdGateLocked(dp.ptrHash, droppedColdFIFODelta{
									ptr:               ePtr,
									hasPtr:            true,
									itemsDropped:      trimmed,
									shallowDropped:    trimmed,
									shallowBytes:      trimmedBytes,
									hasShallowFloor:   true,
									shallowFloorMS:    newFloorMS,
									shallowEmpty:      shallowEmpty,
									shallowTombSafeTo: safeTrimLSN + 1,
								}, &allEvents)
								if applyErr != nil {
									recordErr(applyErr)
									continue
								}
								if shallowEmpty || (trimmed == 0 && t.tombstones.MaxDeadLSN() <= safeTrimLSN) {
									st.mu.Lock()
									if st.coldDirtyGen == dp.dirtyGen {
										delete(st.coldDirtyPtrs, dp.ptrHash)
									}
									st.mu.Unlock()
								}
								continue
							}
							if hasMaint {
								isDead := t.makePointerCopyCheckUpTo(ePtr, persistedLSN)
								ts0, err0 := maintStore.TrimDeadHead(ctx, t.vshard, dp.ptrHash, coldqueue.LanePriority, 4096, isDead)
								recordMaintErr(err0)
								ts1, err1 := maintStore.TrimDeadHead(ctx, t.vshard, dp.ptrHash, coldqueue.LaneNormal, 4096, isDead)
								recordMaintErr(err1)
								trimmed := ts0.ItemsTrimmed + ts1.ItemsTrimmed
								stats.FIFOItemsTrimmed += trimmed
								stats.BlocksFreed += ts0.BlocksFreed + ts1.BlocksFreed
								allDelKeys = appendColdIndexDeleteKeys(allDelKeys, ts0.TrimmedKeys)
								allDelKeys = appendColdIndexDeleteKeys(allDelKeys, ts1.TrimmedKeys)
								newWM0 := t.cold.ColdWatermarkMS(t.vshard, dp.ptrHash, coldqueue.LanePriority)
								newWM1 := t.cold.ColdWatermarkMS(t.vshard, dp.ptrHash, coldqueue.LaneNormal)
								effWM1 := newWM1
								if effWM1 != coldqueue.EmptyWatermarkMS && meta.NormPoppedMaxAtMS != emptyColdTailMaxMS && meta.NormPoppedMaxAtMS > effWM1 {
									effWM1 = meta.NormPoppedMaxAtMS
								}
								effFloor := min(newWM0, effWM1)
								var applyErr error
								if trimmed > 0 || effFloor != meta.ColdFloorMS {
									applyErr = t.applyConsumedFIFORemovalUnderColdGateLocked(dp.ptrHash, droppedColdFIFODelta{
										ptr:            ePtr,
										hasPtr:         true,
										itemsDropped:   int64(trimmed),
										odirectDropped: int64(trimmed),
										hasODirectWM:   true,
										odirectWM0:     newWM0,
										odirectWM1:     newWM1,
									}, &allEvents)
									if applyErr != nil {
										recordErr(applyErr)
									}
								}
								if applyErr == nil &&
									((newWM0 == coldqueue.EmptyWatermarkMS && newWM1 == coldqueue.EmptyWatermarkMS) ||
										(trimmed == 0 && err0 == nil && err1 == nil && t.tombstones.MaxDeadLSN() <= persistedLSN)) {
									st.mu.Lock()
									if st.coldDirtyGen == dp.dirtyGen {
										delete(st.coldDirtyPtrs, dp.ptrHash)
									}
									st.mu.Unlock()
								}
							}
							continue
						}
					}
				}
				if t.committed.Load() > persistedLSN || t.appliedLSN.Load() > persistedLSN {
					// An unpersisted CancelPointer (in-flight in drainCommittedLocked
					// or already applied) may have unregistered ptr; defer physical
					// DropPointerFIFO until persisted.
					continue
				}
				bf, dropErr := t.cold.DropPointerFIFO(t.vshard, dp.ptrHash, math.MaxUint64)
				t.recordColdFatalErr(dropErr)
				recordErr(dropErr)
				if _, sErr := t.dropShallowFIFOPointerUnderColdGateLocked(dp.ptrHash, math.MaxUint64); sErr != nil {
					if isRetryableColdIdxErr(sErr) {
						t.recordColdIdxRetryErr(sErr)
					} else {
						t.recordColdIdxFatalErr(sErr)
					}
					recordErr(sErr)
				}
				if dropErr == nil {
					t.raiseUnscrubbedDropLSN(max(uint64(1), t.appliedLSN.Load()))
					if bf > 0 {
						stats.BlocksFreed += bf
					}
					st.mu.Lock()
					if st.coldDirtyGen == dp.dirtyGen {
						delete(st.coldDirtyPtrs, dp.ptrHash)
					}
					st.mu.Unlock()
				}
				continue
			}

			if curTier == ColdStorageTierPebble && t.coldIdx != nil {
				// Clamp trim/advance watermark to appliedLSN captured BEFORE
				// scanning 'q' so unapplied persisted tombstones (when
				// persistedCommitLSN > appliedLSN) never advance
				// shallowTombSafeLSN past a tombstone not yet in tombstones.
				safeTrimLSN := min(persistedLSN, t.appliedLSN.Load())
				if safeTrimLSN == 0 {
					continue
				}
				trimmed, trimmedBytes, newFloorMS, shallowEmpty, sErr := t.trimDeadShallowFIFOUnderColdGateLocked(ptr, dp.ptrHash, safeTrimLSN)
				if sErr != nil {
					if isRetryableColdIdxErr(sErr) {
						t.recordColdIdxRetryErr(sErr)
					} else {
						t.recordColdIdxFatalErr(sErr)
					}
					recordErr(sErr)
					continue
				}
				stats.FIFOItemsTrimmed += int(trimmed)
				st.mu.Lock()
				if ps := st.ptrs[ptr]; ps != nil {
					if trimmed > 0 {
						t.decPointerColdCountLocked(ps, trimmed, 0, true)
					}
					if ps.coldStorageTier == ColdStorageTierPebble {
						if shallowEmpty || ps.coldFIFOCount() == 0 {
							ps.setColdStorageTierLocked(t, ColdStorageTierNone)
							ps.shallowFIFOBytes = 0
							ps.shallowTombSafeLSN = 0
							ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
							ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
							ps.normPoppedMaxAtMS = emptyColdTailMaxMS
						} else {
							ps.shallowFIFOBytes = max(int64(0), ps.shallowFIFOBytes-trimmedBytes)
							ps.hw.coldFloorMS = newFloorMS
							if nextSafe := safeTrimLSN + 1; nextSafe > ps.shallowTombSafeLSN {
								ps.shallowTombSafeLSN = nextSafe
							}
						}
					}
					ps.stateRev++
					t.updatePointerReadinessLocked(ps, &allEvents)
					t.maybePrunePointerLocked(st, ps)
				}
				if st.coldDirtyGen == dp.dirtyGen &&
					(shallowEmpty || (trimmed == 0 && t.tombstones.MaxDeadLSN() <= safeTrimLSN)) {
					delete(st.coldDirtyPtrs, dp.ptrHash)
				}
				st.mu.Unlock()
				continue
			}

			if !hasMaint {
				continue
			}
			isDead := t.makePointerCopyCheckUpTo(ptr, persistedLSN)
			ts0, err0 := maintStore.TrimDeadHead(ctx, t.vshard, dp.ptrHash, coldqueue.LanePriority, 4096, isDead)
			recordMaintErr(err0)
			ts1, err1 := maintStore.TrimDeadHead(ctx, t.vshard, dp.ptrHash, coldqueue.LaneNormal, 4096, isDead)
			recordMaintErr(err1)

			trimmed := ts0.ItemsTrimmed + ts1.ItemsTrimmed
			stats.FIFOItemsTrimmed += trimmed
			stats.BlocksFreed += ts0.BlocksFreed + ts1.BlocksFreed
			allDelKeys = appendColdIndexDeleteKeys(allDelKeys, ts0.TrimmedKeys)
			allDelKeys = appendColdIndexDeleteKeys(allDelKeys, ts1.TrimmedKeys)

			newWM0 := t.cold.ColdWatermarkMS(t.vshard, dp.ptrHash, coldqueue.LanePriority)
			newWM1 := t.cold.ColdWatermarkMS(t.vshard, dp.ptrHash, coldqueue.LaneNormal)

			st.mu.Lock()
			if ps := st.ptrs[ptr]; ps != nil {
				if trimmed > 0 {
					t.decPointerColdCountLocked(ps, int64(trimmed), 0, true)
				}
				if ps.coldCount > ps.coldWheelCount {
					if newWM1 == coldqueue.EmptyWatermarkMS {
						ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
						ps.normPoppedMaxAtMS = emptyColdTailMaxMS
					}
					ps.hw.coldFloorMS = min(newWM0, ps.effectiveNormalWatermarkMS(newWM1))
				}
				t.updatePointerReadinessLocked(ps, &allEvents)
				t.maybePrunePointerLocked(st, ps)
			}
			if st.coldDirtyGen == dp.dirtyGen &&
				((newWM0 == coldqueue.EmptyWatermarkMS && newWM1 == coldqueue.EmptyWatermarkMS) ||
					(trimmed == 0 && err0 == nil && err1 == nil && t.tombstones.MaxDeadLSN() <= persistedLSN)) {
				delete(st.coldDirtyPtrs, dp.ptrHash)
			}
			st.mu.Unlock()
		}
	}

	// 2. Trim dead items from due/past cold wheel buckets (persisted tombstones only).
	if hasMaint && persistedLSN > 0 && ctx.Err() == nil {
		twStats, err := maintStore.TrimDeadWheel(
			ctx,
			t.vshard,
			nowMS/1000,
			coldqueue.CascadeBudget{MaxItems: 4096, MaxBytes: 16 << 20},
			t.makeWheelCopyCheckUpTo(persistedLSN),
		)
		recordMaintErr(err)
		stats.WheelItemsTrimmed += twStats.ItemsTrimmed
		stats.BlocksFreed += twStats.BlocksFreed
		allDelKeys = appendColdIndexDeleteKeys(allDelKeys, twStats.TrimmedKeys)
		for ptrHash, n := range twStats.TrimmedByPtr {
			if n <= 0 {
				continue
			}
			if dErr := t.applyConsumedWheelRemovalUnderColdGateLocked(ptrHash, n, &allEvents); dErr != nil {
				recordErr(dErr)
			}
		}
	}

	// 3. Bounded defrag pass across 0x10/0x11/0x12 blocks (persisted tombstones only).
	var dStats coldqueue.DefragStats
	if hasMaint && ctx.Err() == nil {
		var minAgeRewriteLSN, scrubBarrierLSN uint64
		if persistedLSN > 0 {
			scrubBarrierLSN = persistedLSN
			if t.defragAgeRewriteLSNWindow > 0 && persistedLSN > t.defragAgeRewriteLSNWindow {
				minAgeRewriteLSN = persistedLSN - t.defragAgeRewriteLSNWindow
			}
			// Trigger age-based rewrite earlier if tombstones are accumulating
			// behind walOldestRetainedLSN so 0x13 checkpoints stay bounded.
			if walOldestRetainedLSN > 0 && walOldestRetainedLSN <= persistedLSN {
				g, it, p, r, sup := t.tombstones.Counts()
				if g+it+p+r+sup >= 4096 && walOldestRetainedLSN > minAgeRewriteLSN {
					minAgeRewriteLSN = walOldestRetainedLSN
				}
			}
		}
		var defragInconclusive atomic.Bool
		var err error
		var maxMoves int
		if t.coldIdx != nil {
			maxMoves = maxColdRelocations
		}
		dStats, err = maintStore.DefragStepItems(
			ctx,
			coldqueue.DefragOptions{
				NowMS:                nowMS,
				MaxDeadLSN:           min(t.tombstones.MaxDeadLSN(), persistedLSN),
				MinAgeRewriteLSN:     minAgeRewriteLSN,
				ScrubBarrierLSN:      scrubBarrierLSN,
				CanStampScrubBarrier: func() bool { return !defragInconclusive.Load() },
				MaxScrubBlocks:       4,
				MaxRelocations:       maxMoves,
				WheelScrubCooldownMS: 5000,
			},
			t.makeWheelCopyCheckUpToTracked(persistedLSN, &defragInconclusive),
		)
		recordMaintErr(err)
		stats.DefragReclaimed += dStats.BlocksReclaimed
		stats.BlocksFreed += dStats.BlocksReclaimed
		allDelKeys = appendColdIndexDeleteKeys(allDelKeys, dStats.DroppedKeys)
		for ptrHash, n := range dStats.DroppedFIFOByPtr {
			if n <= 0 {
				continue
			}
			newWM0 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
			newWM1 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)
			if dErr := t.applyConsumedFIFORemovalUnderColdGateLocked(ptrHash, droppedColdFIFODelta{
				itemsDropped:   n,
				odirectDropped: n,
				hasODirectWM:   true,
				odirectWM0:     newWM0,
				odirectWM1:     newWM1,
			}, &allEvents); dErr != nil {
				recordErr(dErr)
			}
		}
		for ptrHash, n := range dStats.DroppedWheelByPtr {
			if n <= 0 {
				continue
			}
			if dErr := t.applyConsumedWheelRemovalUnderColdGateLocked(ptrHash, n, &allEvents); dErr != nil {
				recordErr(dErr)
			}
		}
	}

	t.queuePendingIdxDeletesLocked(allDelKeys)
	recordMaintErr(t.finishDefragLocked(ctx, dStats))
	if hasMaint && ctx.Err() == nil && maintErr == nil {
		t.clearColdMaintErr()
	}

	// 3b. Conservative evictedShallowTombSafeLSN reset & bounded cursor-resumable
	//     sweep so evicted shallow 'q' pointers never pin tombstone GC forever
	//     while strictly advancing only after a full sweep + durable Flush.
	if t.evictedShallowPtrCount.Load() == 0 {
		t.resetEvictedShallowSweepLocked()
		if t.evictedShallowTombSafeLSN > 0 &&
			t.unscrubbedDropLSN.Load() == 0 &&
			!t.hasPendingColdOps.Load() {
			t.setEvictedShallowTombSafeLSNLocked(0)
		}
	} else if t.coldIdx != nil && walOldestRetainedLSN > 0 && persistedLSN > 0 && ctx.Err() == nil &&
		(t.evictedShallowTombSafeLSN == 0 || t.evictedShallowTombSafeLSN < walOldestRetainedLSN) {
		safeTrimLSN := min(persistedLSN, t.appliedLSN.Load())
		if safeTrimLSN > 0 {
			const evictedShallowSweepBatch = 64
			if !t.evictedShallowSweepActive {
				t.evictedShallowSweepActive = true
				t.evictedShallowSweepReadyToFlush = false
				t.evictedShallowSweepHasCursor = false
				t.evictedShallowSweepCursorL4 = [16]byte{}
				t.evictedShallowSweepCursorHash = coldqueue.PointerHash{}
				t.evictedShallowSweepMinSafeLSN = 0
				t.evictedShallowSweepTargetLSN = safeTrimLSN + 1
			}
			if !t.evictedShallowSweepReadyToFlush {
				maxValid, aborted := t.coldIdxReadState()
				metas, hasMore, lErr := t.coldIdx.ListPointerMetaAll(ColdPointerListAllOptions{
					HasCursor:              t.evictedShallowSweepHasCursor,
					CursorAfterScopeL4:     t.evictedShallowSweepCursorL4,
					CursorAfterPointerHash: t.evictedShallowSweepCursorHash,
					Limit:                  evictedShallowSweepBatch,
				}, maxValid, aborted)
				if lErr != nil {
					recordErr(lErr)
					t.recordColdIdxErr(lErr)
				} else {
					var stepErr error
					for _, pm := range metas {
						if err := ctx.Err(); err != nil {
							stepErr = err
							recordErr(err)
							break
						}
						if isColdMetaShallow(pm) {
							curPtrSafe := pm.ShallowTombSafeLSN
							targetPtrSafe := safeTrimLSN + 1
							if curPtrSafe < targetPtrSafe {
								trimmed, trimmedBytes, newFloorMS, shallowEmpty, sErr := t.trimDeadShallowFIFOUnderColdGateLocked(pm.Pointer, pm.PointerHash, safeTrimLSN)
								if sErr != nil {
									if isRetryableColdIdxErr(sErr) {
										t.recordColdIdxRetryErr(sErr)
									} else {
										t.recordColdIdxFatalErr(sErr)
									}
									recordErr(sErr)
									stepErr = sErr
									break
								}
								stats.FIFOItemsTrimmed += int(trimmed)
								applyErr := t.applyConsumedFIFORemovalUnderColdGateLocked(pm.PointerHash, droppedColdFIFODelta{
									ptr:               pm.Pointer,
									hasPtr:            true,
									itemsDropped:      trimmed,
									shallowDropped:    trimmed,
									shallowBytes:      trimmedBytes,
									hasShallowFloor:   true,
									shallowFloorMS:    newFloorMS,
									shallowEmpty:      shallowEmpty,
									shallowTombSafeTo: targetPtrSafe,
								}, &allEvents)
								if applyErr != nil {
									recordErr(applyErr)
									stepErr = applyErr
									break
								}
								if !shallowEmpty {
									if t.evictedShallowSweepMinSafeLSN == 0 || targetPtrSafe < t.evictedShallowSweepMinSafeLSN {
										t.evictedShallowSweepMinSafeLSN = targetPtrSafe
									}
								}
							} else {
								if t.evictedShallowSweepMinSafeLSN == 0 || curPtrSafe < t.evictedShallowSweepMinSafeLSN {
									t.evictedShallowSweepMinSafeLSN = curPtrSafe
								}
							}
						}
						t.evictedShallowSweepHasCursor = true
						t.evictedShallowSweepCursorL4 = pm.Pointer.Scope.L4
						t.evictedShallowSweepCursorHash = pm.PointerHash
					}
					if stepErr == nil && (!hasMore || len(metas) == 0) {
						t.evictedShallowSweepReadyToFlush = true
					}
				}
			}
			if t.evictedShallowSweepReadyToFlush {
				if flushErr := t.coldIdx.Flush(ctx); flushErr != nil {
					recordErr(flushErr)
					t.recordColdIdxErr(flushErr)
				} else {
					if t.evictedShallowPtrCount.Load() == 0 {
						if t.unscrubbedDropLSN.Load() == 0 && !t.hasPendingColdOps.Load() {
							t.setEvictedShallowTombSafeLSNLocked(0)
						}
					} else {
						newBound := t.evictedShallowSweepMinSafeLSN
						if newBound == 0 {
							newBound = t.evictedShallowSweepTargetLSN
						}
						if newBound > t.evictedShallowTombSafeLSN {
							t.setEvictedShallowTombSafeLSNLocked(newBound)
						}
					}
					t.resetEvictedShallowSweepLocked()
				}
			}
		}
	}

	// 3c. Bounded cold run eviction, pending-finalize spill, and deferred
	//     ColdRunDeleteKeys drain (capped at committedSpillEpoch).
	if t.coldIdx != nil && ctx.Err() == nil {
		if t.coldRunEvictionEnabled {
			if _, evErr := t.evictEligibleColdRunsUnderColdGateLocked(t.coldRunEvictBatchSize); evErr != nil {
				recordErr(evErr)
				t.recordColdIdxErr(evErr)
			}
			if _, spErr := t.spillPendingFinalizesUnderColdGateLocked(t.coldRunEvictBatchSize); spErr != nil {
				recordErr(spErr)
				t.recordColdIdxErr(spErr)
			}
		}
		if cEp := t.committedSpillEpoch.Load(); cEp > 0 {
			t.drainPendingRunIdxDeletesUpToLocked(cEp)
		}
	}

	// 4. O(1) unscrubbed drop clearance when cold items, evicted tracked runs,
	//    and spilled pending finalizes are all completely empty BOTH now AND at
	//    the latest durable 0x13 checkpoint cut, with no staged wide-cancel epoch.
	//    Never abort epochs <= committedSpillEpoch while the durable 0x13 cut
	//    still references live cold items, runs, or pending finalizes, and abort
	//    through max(curEpoch, maxStagedEpoch) so failed staged epochs stay invisible.
	if dropLSN := t.unscrubbedDropLSN.Load(); dropLSN > 0 &&
		t.ckptCutPending == 0 &&
		t.ckptColdItemCount == 0 &&
		t.coldItemCount.Load() == 0 &&
		(t.cold == nil || t.cold.Stats().LiveItems == 0) &&
		t.evictedRunCount.Load() == 0 &&
		t.evictedPendingFinCount.Load() == 0 &&
		t.ckptEvictedRunCount == 0 &&
		t.ckptEvictedPendingFinCount == 0 &&
		t.stagedRunCancelEpochLoad() == 0 &&
		t.checkpointLSN.Load() >= dropLSN {
		maxEp := max(t.currentSpillEpoch.Load(), t.maxStagedEpoch)
		if maxEp > 0 {
			t.setColdIdxAborted([]EpochRange{{From: 1, To: maxEp}})
			t.coldIdxAbortedPruneGen++
			nextEp := t.allocStagedEpochLocked()
			t.setCurrentSpillEpoch(nextEp)
		}
		t.unscrubbedDropLSN.CompareAndSwap(dropLSN, 0)
		t.resetColdScrubLocked()
	}

	// 4b. Cursor-resumable ColdIndex background scrub pass (under coldGateMu,
	//     off cmu) to physically reclaim dead keys (from DropPointerFIFO /
	//     BulkCancel, aborted epochs, committed MarkDeleted markers, superseded
	//     'h'/'p' pointer-metadata versions, and retired 't'/'u'/'l'/'f'/'k'
	//     run-tracker versions), clear unscrubbedDropLSN, and prune scrubbed
	//     abortedEpochs even while other cold state stays live.
	if t.coldIdx != nil && ctx.Err() == nil {
		if !t.coldScrubActive.Load() {
			committedEpoch := t.committedSpillEpoch.Load()
			aborted := t.coldIdxRawAbortedState()
			dropLSN := t.unscrubbedDropLSN.Load()
			ckptLSN := t.checkpointLSN.Load()
			// Never evaluate isDead above ckptLSN: on power loss before the next
			// 0x13 checkpoint, coldqueue rolls back to ckptLSN and WAL replays
			// (ckptLSN, DurableLSN] against PebbleColdIndex.
			scrubSafeLSN := min(persistedLSN, ckptLSN)
			canScrubDrop := dropLSN > 0 && scrubSafeLSN >= dropLSN
			canScrubAborted := hasAbortedUpTo(aborted, committedEpoch)
			ptrVerSeq := t.coldPtrVersionWriteSeq.Load()
			ptrScrubbedSeq := t.coldPtrVersionScrubbedSeq.Load()
			canScrubPtrVersions := ptrVerSeq >= ptrScrubbedSeq && ptrVerSeq-ptrScrubbedSeq >= coldPtrVersionScrubThreshold
			runVerSeq := t.coldRunVersionWriteSeq.Load()
			runScrubbedSeq := t.coldRunVersionScrubbedSeq.Load()
			canScrubRunVersions := runVerSeq >= runScrubbedSeq && runVerSeq-runScrubbedSeq >= coldPtrVersionScrubThreshold
			if ckptLSN > 0 && committedEpoch > 0 && scrubSafeLSN > 0 && (canScrubDrop || canScrubAborted || canScrubPtrVersions || canScrubRunVersions) {
				t.coldScrubActive.Store(true)
				t.coldScrubDeferred = false
				if canScrubDrop {
					t.coldScrubTargetDropLSN = dropLSN
				} else {
					t.coldScrubTargetDropLSN = 0
				}
				t.coldScrubMaxEpoch = committedEpoch
				t.coldScrubPersistedLSN = scrubSafeLSN
				t.coldScrubCursor = ColdIndexScrubCursor{}
				// Pin the exact DRAM checkpoint liveness map matching
				// committedEpoch so resuming this pass after a newer checkpoint
				// moves a pointer to Pebble never mixes liveness views.
				t.coldScrubCkptLivePtrs = t.ckptLiveColdPtrs
				t.coldScrubStartPtrVerSeq = ptrVerSeq
				t.coldScrubStartRunVerSeq = runVerSeq
				if len(aborted) > 0 {
					t.coldScrubAborted = append([]EpochRange(nil), aborted...)
				} else {
					t.coldScrubAborted = nil
				}
			}
		}

		if t.coldScrubActive.Load() {
			scrubSafeLSN := t.coldScrubPersistedLSN
			pinnedCkptLive := t.coldScrubCkptLivePtrs
			isDead := func(e ColdIndexEntry, ptrInfo ColdIndexScrubPtrInfo) bool {
				mutLSN := e.MutLSN
				if mutLSN < e.EnqueueLSN {
					mutLSN = e.EnqueueLSN
				}
				ptr, hasPtr := t.ptrReg.Lookup(e.PointerHash)
				if !hasPtr && ptrInfo.HasPointerKey {
					ptr = ptrInfo.Pointer
					hasPtr = true
				}
				// Pointer was live in cold at the pinned checkpoint cut (either
				// DRAM-owned in pinnedCkptLive or Pebble-owned in 'p' at
				// coldScrubMaxEpoch).
				_, liveInDRAMCkpt := pinnedCkptLive[e.PointerHash]
				if ptrInfo.IsShallowQueue {
					// Never delete an un-retired 'q' primary record solely due to
					// an item/group/bulk tombstone while its pointer still had
					// ColdCount > 0 at the pinned checkpoint cut: TrimDeadHead,
					// refill, and BulkCancel retire 'q' and decrement ps.coldCount
					// together so counts never drift across power loss or quiescence.
					if ptrInfo.HasLivePtrMeta {
						return false
					}
					if liveInDRAMCkpt {
						if !hasPtr {
							t.coldScrubDeferred = true
						}
						return false
					}
					return true
				}
				if hasPtr {
					if t.tombstones.IsColdItemDeadUpTo(ptr.Scope.L4, e.PointerHash, e.GroupID, e.ItemIDHash, e.EnqueueLSN, mutLSN, scrubSafeLSN) {
						return true
					}
				} else if t.tombstones.IsColdItemDeadUpTo([16]byte{}, e.PointerHash, e.GroupID, e.ItemIDHash, e.EnqueueLSN, mutLSN, scrubSafeLSN) {
					return true
				}
				if ptrInfo.HasLivePtrMeta {
					return false
				}
				if liveInDRAMCkpt {
					if !hasPtr {
						// Live in cold at ckptLSN and pruned afterwards; defer
						// deletion until the next 0x13 checkpoint commits.
						t.coldScrubDeferred = true
					}
					return false
				}
				// Pointer had zero cold items at the pinned committed 0x13 cut
				// (neither in DRAM checkpoint nor in Pebble 'p' at
				// coldScrubMaxEpoch), so deleting its ep <= coldScrubMaxEpoch
				// key is crash-safe.
				return true
			}

			sStats, sErr := t.coldIdx.ScrubStepWithPtrMeta(
				ctx,
				&t.coldScrubCursor,
				maintainColdIdxScrubBudget,
				t.coldScrubMaxEpoch,
				t.coldScrubAborted,
				isDead,
			)
			if sErr != nil {
				recordErr(sErr)
				t.recordColdIdxErr(sErr)
			} else {
				stats.ColdIdxScrubbedKeys += sStats.Deleted
				if sStats.Done {
					// PebbleColdIndex runs with DisableWAL=true; Flush MUST
					// succeed durably before clearing unscrubbedDropLSN or
					// pruning abortedEpochs so tombstones are never GC'd ahead
					// of durable key reclamation.
					if flushErr := t.coldIdx.Flush(ctx); flushErr != nil {
						recordErr(flushErr)
						t.recordColdIdxErr(flushErr)
					} else {
						if t.coldScrubTargetDropLSN > 0 && !t.coldScrubDeferred {
							t.unscrubbedDropLSN.CompareAndSwap(t.coldScrubTargetDropLSN, 0)
						}
						if !t.coldScrubDeferred && t.coldScrubStartPtrVerSeq > t.coldPtrVersionScrubbedSeq.Load() {
							t.coldPtrVersionScrubbedSeq.Store(t.coldScrubStartPtrVerSeq)
						}
						if !t.coldScrubDeferred && t.coldScrubStartRunVerSeq > t.coldRunVersionScrubbedSeq.Load() {
							t.coldRunVersionScrubbedSeq.Store(t.coldScrubStartRunVerSeq)
						}
						if len(t.coldScrubAborted) > 0 {
							t.pruneAbortedEpochsUpToLocked(t.coldScrubAborted, t.coldScrubMaxEpoch)
						}
						t.resetColdScrubLocked()
						stats.ColdIdxScrubPasses++
					}
				}
			}
		}
	}

	// 4c. O(1) empty-family cold Bloom reclamation under coldGateMu (zero I/O);
	//     full live-key seeding/rebuild scans run strictly off coldGateMu below.
	t.resetEmptyColdBloomsUnderColdGateLocked()

	var minLiveColdSegLSN uint64
	if hasMaint {
		minLiveColdSegLSN = maintStore.MinLiveSegmentLSN(t.vshard)
	}
	// read both limits while coldGateMu is locked.  a refill removes a cold
	// block before it queues the index key, and GC must not run between them.
	if lsn := t.minShallowTombSafeLSN(); lsn > 0 && (minLiveColdSegLSN == 0 || lsn < minLiveColdSegLSN) {
		minLiveColdSegLSN = lsn
	}
	t.emitEvents(allEvents)
	t.observeColdGate(ColdGateMaintain, lockedAt)
	gen := t.restoreGen.Load()
	t.coldGateMu.Unlock()

	t.maintainPendingIdxDeletes(ctx)

	// 4d. Off-gate cold Bloom seeding & threshold rebuilds (strictly off
	//     coldGateMu so Pebble prefix scans never stall refills, spills, or checkpoints).
	if bErr := t.maintainColdBloomsOffGate(ctx); bErr != nil {
		recordErr(bErr)
	}

	// 5. Post-clearance tombstone GC (reclaims pointer tombstones and bulk rules
	//    immediately once step 4/4b clears unscrubbedDropLSN and no deletes are pending).
	stats.TombstonesGCd += t.gcTombstonesAt(gen, minLiveColdSegLSN, walOldestRetainedLSN, minCatchupSnapLSN)
	return stats, firstErr
}
