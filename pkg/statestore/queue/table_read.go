package queue

import (
	"context"
	"sort"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
)

// IsScopePaused reports whether (level, scopeID) is currently paused.
func (t *Table) IsScopePaused(level uint8, scopeID [16]byte) bool {
	return t.scopeCtrl.IsScopePaused(level, scopeID)
}

// ResolvePriority returns the resolved hierarchical dispatch priority for ptr:
// Pointer -> L4 -> L3 -> L2 -> L1 -> DefaultScopePriority (100).
func (t *Table) ResolvePriority(ptr PointerKey) uint16 {
	return t.scopeCtrl.ResolvePriority(ptr)
}

func storedItemFromCold(ptr PointerKey, ci *coldqueue.ColdItem) StoredItem {
	return StoredItem{
		Pointer:             ptr,
		ItemID:              cloneBytes(ci.ItemID),
		ItemIDHash:          ci.ItemIDHash,
		GroupID:             ci.GroupID,
		AtMS:                ci.AtMS,
		EnqueueLSN:          ci.EnqueueLSN,
		Flags:               ci.Flags,
		ConstraintKeys:      cloneBytes(ci.ConstraintKeys),
		Payload:             cloneBytes(ci.Payload),
		Attempt:             ci.Attempt,
		ScavengeCount:       ci.ScavengeCount,
		ProvisionalExpiries: ci.ProvisionalExpiries,
		Location:            ItemLocCold,
	}
}

// GetItem returns a complete point-in-time snapshot of the live item identified
// by itemIDHash across InProg, HeadWindow, L0 wheel, and ColdQueueStore.
// Returns ErrNotFound when missing or tombstoned.
func (t *Table) GetItem(ctx context.Context, itemIDHash ItemKey) (StoredItem, error) {
	return t.GetItemByReq(ctx, GetItemReq{ItemIDHash: itemIDHash})
}

// GetItemByReq returns a complete point-in-time snapshot of the live item
// identified by req.ItemIDHash across InProg, HeadWindow, L0 wheel, and
// ColdQueueStore. Returns ErrNotFound when missing or tombstoned.
func (t *Table) GetItemByReq(ctx context.Context, req GetItemReq) (StoredItem, error) {
	item, _, err := t.getItemWithMutLSN(ctx, req.ItemIDHash)
	return item, err
}

func (t *Table) getItemWithMutLSN(ctx context.Context, itemIDHash ItemKey) (StoredItem, uint64, error) {
	if t.closed.Load() {
		return StoredItem{}, 0, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return StoredItem{}, 0, err
	}

	for attempt := 0; attempt < 5; attempt++ {
		// 1. Fast check in InProg first (read arena bytes under QueueInProg so
		// concurrent AckLease/Cancel/Requeue cannot free or unmap the handle).
		var ip InProgEntry
		var idB, ckB, plB []byte
		var ipReadErr error
		if t.inProg.WithEntry(itemIDHash, func(e InProgEntry) {
			ip = e
			idB, ckB, plB, ipReadErr = t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
		}) && ipReadErr == nil {
			mutLSN := ip.LastMutLSN
			if mutLSN < ip.EnqueueLSN {
				mutLSN = ip.EnqueueLSN
			}
			return StoredItem{
				Pointer:             ip.Pointer,
				ItemID:              idB,
				ItemIDHash:          ip.ItemIDHash,
				GroupID:             ip.GroupID,
				AtMS:                ip.AtMS,
				EnqueueLSN:          ip.EnqueueLSN,
				Flags:               ip.Flags,
				ConstraintKeys:      ckB,
				Payload:             plB,
				Attempt:             ip.Attempt,
				ScavengeCount:       ip.ScavengeCount,
				ProvisionalExpiries: ip.ProvisionalExpiries,
				InProgress:          true,
				LeaseToken:          ip.LeaseToken,
				LeaseExpiresAtMS:    ip.LeaseExpiresAtMS,
				ClientID:            ip.clientIDString(),
				Provisional:         ip.Provisional,
				Location:            ItemLocInProg,
			}, mutLSN, nil
		}

		// 2. Look up live JobRef in GroupJobTracker.
		t.trackerMu.Lock()
		ref, gid, tracked := t.tracker.GetByItem(itemIDHash)
		var ptr PointerKey
		var hasPtr bool
		var canceled bool
		var inTransit inTransitColdItem
		var hasInTransit bool
		if tracked {
			ptr, hasPtr = t.tracker.LookupPointer(ref.PointerHash)
			if hasPtr && t.tombstones.HasAny() {
				canceled = t.tombstones.IsColdItemCanceled(ptr.Scope.L4, ref.PointerHash, gid, itemIDHash, ref.EnqueueLSN)
			}
			if !canceled && ref.StateFlags&jobFlagInCold != 0 {
				inTransit, hasInTransit = t.inTransitCold[itemIDHash]
			}
		}
		t.trackerMu.Unlock()

		if !tracked || !hasPtr || canceled {
			return StoredItem{}, 0, ErrNotFound
		}

		switch {
		case ref.StateFlags&jobFlagInProg != 0:
			// Retry loop will pick up InProg or new tier if it just transitioned.
			continue

		case ref.StateFlags&jobFlagInHot != 0:
			st := t.stripeOf(ptr)
			st.mu.Lock()
			ps := st.ptrs[ptr]
			var entry hotEntry
			var found bool
			var idB, ckB, plB []byte
			var readErr error
			if ps != nil {
				entry, found = ps.hw.GetByID(itemIDHash)
				if found {
					idB, ckB, plB, readErr = t.arena.ReadPackedItemCopy(entry.ArenaHandle, entry.EncodedLen)
				}
			}
			st.mu.Unlock()
			if found && readErr == nil {
				return StoredItem{
					Pointer:             ptr,
					ItemID:              idB,
					ItemIDHash:          entry.ItemIDHash,
					GroupID:             entry.GroupID,
					AtMS:                entry.AtMS,
					EnqueueLSN:          entry.EnqueueLSN,
					Flags:               entry.Flags,
					ConstraintKeys:      ckB,
					Payload:             plB,
					Attempt:             entry.Attempt,
					ScavengeCount:       entry.ScavengeCount,
					ProvisionalExpiries: entry.ProvisionalExpiries,
					Location:            ItemLocHot,
				}, entry.mutLSN(), nil
			}
			continue

		case ref.StateFlags&jobFlagInL0 != 0:
			st := t.stripeOf(ptr)
			st.mu.Lock()
			l0Ent, found := t.l0.Get(itemIDHash)
			var idB, ckB, plB []byte
			var readErr error
			if found {
				idB, ckB, plB, readErr = t.arena.ReadPackedItemCopy(l0Ent.Entry.ArenaHandle, l0Ent.Entry.EncodedLen)
			}
			st.mu.Unlock()
			if found && readErr == nil {
				return StoredItem{
					Pointer:             l0Ent.Pointer,
					ItemID:              idB,
					ItemIDHash:          l0Ent.Entry.ItemIDHash,
					GroupID:             l0Ent.Entry.GroupID,
					AtMS:                l0Ent.Entry.AtMS,
					EnqueueLSN:          l0Ent.Entry.EnqueueLSN,
					Flags:               l0Ent.Entry.Flags,
					ConstraintKeys:      ckB,
					Payload:             plB,
					Attempt:             l0Ent.Entry.Attempt,
					ScavengeCount:       l0Ent.Entry.ScavengeCount,
					ProvisionalExpiries: l0Ent.Entry.ProvisionalExpiries,
					Location:            ItemLocL0,
				}, l0Ent.Entry.mutLSN(), nil
			}
			continue

		case ref.StateFlags&jobFlagInCold != 0:
			if hasInTransit {
				mutLSN := max(ref.mutLSN(), coldItemMutLSN(&inTransit.Item))
				return storedItemFromCold(ptr, &inTransit.Item), mutLSN, nil
			}
			if t.cold == nil {
				return StoredItem{}, 0, ErrNotFound
			}
			ciStore, ok := t.cold.(coldInspectionStore)
			if !ok {
				return StoredItem{}, 0, ErrNotFound
			}
			t.coldGateMu.Lock()
			t.trackerMu.Lock()
			curRef, curGID, stillTracked := t.tracker.GetByItem(itemIDHash)
			var curInTransit inTransitColdItem
			var curHasInTransit bool
			curCanceled := false
			if stillTracked {
				if p2, pok := t.tracker.LookupPointer(curRef.PointerHash); pok {
					ptr = p2
				}
				if t.tombstones.HasAny() {
					curCanceled = t.tombstones.IsColdItemCanceled(ptr.Scope.L4, curRef.PointerHash, curGID, itemIDHash, curRef.EnqueueLSN)
				}
				if !curCanceled && curRef.StateFlags&jobFlagInCold != 0 {
					curInTransit, curHasInTransit = t.inTransitCold[itemIDHash]
				}
			}
			t.trackerMu.Unlock()
			if !stillTracked || curCanceled {
				t.coldGateMu.Unlock()
				return StoredItem{}, 0, ErrNotFound
			}
			if curHasInTransit {
				t.coldGateMu.Unlock()
				mutLSN := max(curRef.mutLSN(), coldItemMutLSN(&curInTransit.Item))
				return storedItemFromCold(ptr, &curInTransit.Item), mutLSN, nil
			}
			if curRef.StateFlags&jobFlagInCold == 0 {
				t.coldGateMu.Unlock()
				continue
			}
			var hint coldqueue.ColdLocHint
			if curRef.StateFlags&jobFlagHasColdLoc != 0 {
				hint = coldqueue.ColdLocHint{
					BlockID:    curRef.ColdBlockID,
					BlockEpoch: curRef.ColdBlockEpoch,
					SlotOrPage: curRef.ColdSlot,
					BlockType:  curRef.ColdBlkType,
					Valid:      true,
				}
			}
			coldItem, found, err := ciStore.ReadItemAt(ctx, t.vshard, curRef.PointerHash, itemIDHash, curRef.EnqueueLSN, curRef.mutLSN(), curRef.AtMS, hint)
			t.coldGateMu.Unlock()
			if err != nil {
				return StoredItem{}, 0, err
			}
			if !found {
				return StoredItem{}, 0, ErrNotFound
			}
			mutLSN := max(curRef.mutLSN(), coldItemMutLSN(&coldItem))
			return storedItemFromCold(ptr, &coldItem), mutLSN, nil

		default:
			return StoredItem{}, 0, ErrNotFound
		}
	}
	return StoredItem{}, 0, ErrNotFound
}

// PeekPointer non-destructively collects up to req.MaxItems queued items for
// req.Pointer across HeadWindow, L0 wheel, inTransitCold, and ColdQueueStore
// (both LanePriority and LaneNormal via coldInspectionStore), filtered to
// [FromMS, UntilMS] (0 = unbounded) and sorted by (AtMS, ItemIDHash).
func (t *Table) PeekPointer(ctx context.Context, req PeekPointerReq) ([]StoredItem, error) {
	if t.closed.Load() {
		return nil, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.MaxItems < 0 {
		return nil, ErrInvalidArg
	}
	maxItems := req.MaxItems
	if maxItems == 0 {
		maxItems = 256
	}
	if req.FromMS != 0 && req.UntilMS != 0 && req.UntilMS < req.FromMS {
		return nil, nil
	}

	inRange := func(atMS int64) bool {
		if req.FromMS != 0 && atMS < req.FromMS {
			return false
		}
		if req.UntilMS != 0 && atMS > req.UntilMS {
			return false
		}
		return true
	}

	seen := make(map[ItemKey]struct{})
	var out []StoredItem

	// 1. Collect from HeadWindow and L0 under QueueStripe so ArenaHandles stay pinned.
	st := t.stripeOf(req.Pointer)
	st.mu.Lock()
	ps := st.ptrs[req.Pointer]
	hasCold := ps != nil && ps.coldCount > 0
	hasColdWheel := ps != nil && ps.coldWheelCount > 0
	if ps != nil {
		hwCollected := 0
		ps.hw.ForEach(func(e hotEntry) bool {
			if req.UntilMS != 0 && e.AtMS > req.UntilMS {
				return false
			}
			if !inRange(e.AtMS) {
				return true
			}
			idB, ckB, plB, err := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
			if err != nil {
				return true
			}
			seen[e.ItemIDHash] = struct{}{}
			out = append(out, StoredItem{
				Pointer:             req.Pointer,
				ItemID:              idB,
				ItemIDHash:          e.ItemIDHash,
				GroupID:             e.GroupID,
				AtMS:                e.AtMS,
				EnqueueLSN:          e.EnqueueLSN,
				Flags:               e.Flags,
				ConstraintKeys:      ckB,
				Payload:             plB,
				Attempt:             e.Attempt,
				ScavengeCount:       e.ScavengeCount,
				ProvisionalExpiries: e.ProvisionalExpiries,
				Location:            ItemLocHot,
			})
			hwCollected++
			return hwCollected < maxItems
		})
	}
	l0Ents := t.l0.PeekForPointer(req.Pointer, req.FromMS, req.UntilMS)
	for _, ent := range l0Ents {
		if _, dup := seen[ent.Entry.ItemIDHash]; dup {
			continue
		}
		idB, ckB, plB, err := t.arena.ReadPackedItemCopy(ent.Entry.ArenaHandle, ent.Entry.EncodedLen)
		if err != nil {
			continue
		}
		seen[ent.Entry.ItemIDHash] = struct{}{}
		out = append(out, StoredItem{
			Pointer:             req.Pointer,
			ItemID:              idB,
			ItemIDHash:          ent.Entry.ItemIDHash,
			GroupID:             ent.Entry.GroupID,
			AtMS:                ent.Entry.AtMS,
			EnqueueLSN:          ent.Entry.EnqueueLSN,
			Flags:               ent.Entry.Flags,
			ConstraintKeys:      ckB,
			Payload:             plB,
			Attempt:             ent.Entry.Attempt,
			ScavengeCount:       ent.Entry.ScavengeCount,
			ProvisionalExpiries: ent.Entry.ProvisionalExpiries,
			Location:            ItemLocL0,
		})
	}
	st.mu.Unlock()

	// 2. Collect any inTransitCold items for req.Pointer.
	t.trackerMu.Lock()
	for id, it := range t.inTransitCold {
		if it.Pointer != req.Pointer {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if !inRange(it.Item.AtMS) {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, storedItemFromCold(req.Pointer, &it.Item))
	}
	t.trackerMu.Unlock()

	// 3. Collect from ColdQueueStore (LanePriority + LaneNormal) under coldGateMu.
	if hasCold && t.cold != nil {
		if ciStore, ok := t.cold.(coldInspectionStore); ok {
			ptrHash := req.Pointer.PointerHash()
			// isStale drops canceled items and copies older than the tracked
			// revision inside PeekFIFO, so they do not use up maxItems and the
			// page stays full.
			isStale := func(ci coldqueue.ColdItem) bool {
				return !t.tracker.IsLiveColdItemMut(true, ptrHash, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(&ci))
			}
			t.coldGateMu.Lock()
			prioItems, err := ciStore.PeekFIFO(ctx, t.vshard, ptrHash, coldqueue.LanePriority, req.FromMS, req.UntilMS, maxItems, isStale)
			var normItems []coldqueue.ColdItem
			if err == nil {
				normItems, err = ciStore.PeekFIFO(ctx, t.vshard, ptrHash, coldqueue.LaneNormal, req.FromMS, req.UntilMS, maxItems, isStale)
			}
			t.coldGateMu.Unlock()
			if err != nil {
				return nil, err
			}

			appendCold := func(items []coldqueue.ColdItem) {
				if len(items) == 0 {
					return
				}
				t.trackerMu.Lock()
				for i := range items {
					ci := &items[i]
					if _, dup := seen[ci.ItemIDHash]; dup {
						continue
					}
					if !inRange(ci.AtMS) {
						continue
					}
					ref, _, ok := t.tracker.GetByItem(ci.ItemIDHash)
					if !ok || ref.StateFlags&jobFlagInCold == 0 || ref.EnqueueLSN != ci.EnqueueLSN || coldItemMutLSN(ci) < ref.mutLSN() {
						continue
					}
					seen[ci.ItemIDHash] = struct{}{}
					out = append(out, storedItemFromCold(req.Pointer, ci))
				}
				t.trackerMu.Unlock()
			}
			appendCold(prioItems)
			appendCold(normItems)

			// 4. Collect from ColdQueueStore timing wheel (0x12 / 0x11 wheel slots)
			// when this pointer has far-future (> L0 horizon) cold wheel items.
			if hasColdWheel {
				t.trackerMu.Lock()
				wheelRefs := t.tracker.ColdWheelRefsByPointer(ptrHash, req.FromMS, req.UntilMS)
				t.trackerMu.Unlock()
				if len(wheelRefs) > 0 {
					sort.Slice(wheelRefs, func(i, j int) bool {
						if wheelRefs[i].AtMS != wheelRefs[j].AtMS {
							return wheelRefs[i].AtMS < wheelRefs[j].AtMS
						}
						return wheelRefs[i].ItemIDHash.Less(wheelRefs[j].ItemIDHash)
					})
					var wheelItems []coldqueue.ColdItem
					t.coldGateMu.Lock()
					for _, ref := range wheelRefs {
						if len(wheelItems) >= maxItems {
							break
						}
						if _, dup := seen[ref.ItemIDHash]; dup {
							continue
						}
						var hint coldqueue.ColdLocHint
						if ref.StateFlags&jobFlagHasColdLoc != 0 {
							hint = coldqueue.ColdLocHint{
								BlockID:    ref.ColdBlockID,
								BlockEpoch: ref.ColdBlockEpoch,
								SlotOrPage: ref.ColdSlot,
								BlockType:  ref.ColdBlkType,
								Valid:      true,
							}
						}
						ci, found, rerr := ciStore.ReadItemAt(ctx, t.vshard, ptrHash, ref.ItemIDHash, ref.EnqueueLSN, ref.mutLSN(), ref.AtMS, hint)
						if rerr != nil {
							t.coldGateMu.Unlock()
							return nil, rerr
						}
						if found {
							wheelItems = append(wheelItems, ci)
						}
					}
					t.coldGateMu.Unlock()
					appendCold(wheelItems)
				}
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].AtMS != out[j].AtMS {
			return out[i].AtMS < out[j].AtMS
		}
		return out[i].ItemIDHash.Less(out[j].ItemIDHash)
	})
	if len(out) > maxItems {
		out = out[:maxItems]
	}
	return out, nil
}

// InspectBucket returns a point-in-time diagnostic snapshot for ptr including
// depth, cardinality, heavy-hitter keys, burndown, resolved priority, and
// pause state. Returns (zero, false) when ptr is empty/pruned or table closed.
func (t *Table) InspectBucket(ptr PointerKey) (BucketInspection, bool) {
	if t.closed.Load() {
		return BucketInspection{}, false
	}
	nowMS := t.clock.NowMS()
	funcMeanExecMS, funcCompRate := t.telemetry.FunctionRates(nowMS, ptr.Scope)
	prio := t.scopeCtrl.ResolvePriority(ptr)
	paused := t.scopeCtrl.IsPointerPaused(ptr)

	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps == nil {
		st.mu.Unlock()
		return BucketInspection{}, false
	}
	entry := ps.bucketRankingEntryLocked(nowMS, funcMeanExecMS, funcCompRate, bucketTopKCap)
	st.mu.Unlock()

	return BucketInspection{
		BucketRankingEntry: entry,
		Priority:           prio,
		Paused:             paused,
	}, true
}

// InspectItem returns a point-in-time diagnostic snapshot of the live item
// identified by itemIDHash, including its bucket telemetry, 0-based position
// ahead in its bucket (across Hot, Cold FIFO, L0, or InProg), and estimated
// start and finish ETAs.
func (t *Table) InspectItem(ctx context.Context, itemIDHash ItemKey) (ItemInspection, error) {
	return t.InspectItemByReq(ctx, InspectItemReq{ItemIDHash: itemIDHash})
}

// InspectItemByReq returns a point-in-time diagnostic snapshot of the live item
// identified by req.ItemIDHash, including its bucket telemetry, 0-based position
// ahead in its bucket (across Hot, Cold FIFO, L0, or InProg), and estimated
// start and finish ETAs.
func (t *Table) InspectItemByReq(ctx context.Context, req InspectItemReq) (ItemInspection, error) {
	itemIDHash := req.ItemIDHash
	if t.closed.Load() {
		return ItemInspection{}, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ItemInspection{}, err
	}

	item, err := t.GetItem(ctx, itemIDHash)
	if err != nil {
		return ItemInspection{}, err
	}

	nowMS := t.clock.NowMS()
	bucket, bucketOK := t.InspectBucket(item.Pointer)
	if !bucketOK {
		bucket.Pointer = item.Pointer
	}
	funcMeanExecMS, funcCompRate := t.telemetry.FunctionRates(nowMS, item.Pointer.Scope)
	scheduledWaitMS := max(int64(0), item.AtMS-nowMS)

	resp := ItemInspection{
		Item:            item,
		Bucket:          bucket,
		ScheduledWaitMS: scheduledWaitMS,
	}

	switch item.Location {
	case ItemLocInProg:
		resp.Position = 0
		resp.PositionExact = true
		resp.EstQueueWaitSec = 0
		resp.EstStartETASec = 0

		var elapsedMS int64
		if ip, ok := t.inProg.Get(itemIDHash); ok {
			elapsedMS = max(int64(0), nowMS-ip.ClaimedAtMS)
		}
		conc := float64(max(int64(1), bucket.InProgCount))
		var estExecMS float64
		switch {
		case bucket.MeanExecTimeMS > 0:
			estExecMS = bucket.MeanExecTimeMS
			resp.ETAKnown = true
			resp.ETASource = "bucket_exec_time"
		case funcMeanExecMS > 0:
			estExecMS = funcMeanExecMS
			resp.ETAKnown = true
			resp.ETASource = "function_exec_time"
		case bucket.CompletionRate > 0:
			estExecMS = (conc / bucket.CompletionRate) * 1000.0
			resp.ETAKnown = true
			resp.ETASource = "bucket_rate"
		case funcCompRate > 0:
			estExecMS = (conc / funcCompRate) * 1000.0
			resp.ETAKnown = true
			resp.ETASource = "function_rate"
		default:
			resp.ETAKnown = false
			resp.ETASource = "unknown"
		}
		if resp.ETAKnown {
			remMS := estExecMS - float64(elapsedMS)
			if remMS < 0 {
				remMS = 0
			}
			resp.EstFinishETASec = remMS / 1000.0
		}
		return resp, nil

	case ItemLocHot:
		st := t.stripeOf(item.Pointer)
		st.mu.Lock()
		var ahead int64
		exact := true
		if ps := st.ptrs[item.Pointer]; ps != nil {
			if ps.coldCount > 0 && ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS && ps.hw.coldFloorMS < item.AtMS {
				exact = false
			}
			ps.hw.ForEach(func(e hotEntry) bool {
				if hotEntryCompareKey(e, item.AtMS, item.ItemIDHash) < 0 {
					ahead++
					return true
				}
				return false
			})
		}
		st.mu.Unlock()
		resp.Position = ahead
		resp.PositionExact = exact

	case ItemLocCold:
		st := t.stripeOf(item.Pointer)
		ptrHash := item.Pointer.PointerHash()
		st.mu.Lock()
		var hotAhead, coldCount int64
		_, coldDirty := st.coldDirtyPtrs[ptrHash]
		if ps := st.ptrs[item.Pointer]; ps != nil {
			coldCount = ps.coldCount
			ps.hw.ForEach(func(e hotEntry) bool {
				if hotEntryCompareKey(e, item.AtMS, item.ItemIDHash) < 0 {
					hotAhead++
					return true
				}
				return false
			})
		}
		st.mu.Unlock()

		// Account for any inTransitCold items belonging to item.Pointer (already
		// popped from Cold FIFO and landing into HeadWindow).
		var inTransitSelf bool
		var inTransitAhead int64
		t.trackerMu.Lock()
		if _, ok := t.inTransitCold[itemIDHash]; ok {
			inTransitSelf = true
		}
		for id, it := range t.inTransitCold {
			if it.Pointer != item.Pointer || id == itemIDHash {
				continue
			}
			if it.Item.AtMS < item.AtMS || (it.Item.AtMS == item.AtMS && id.Less(item.ItemIDHash)) {
				inTransitAhead++
			}
		}
		t.trackerMu.Unlock()

		if inTransitSelf {
			resp.Position = hotAhead + inTransitAhead
			resp.PositionExact = true
		} else {
			var coldAhead int64
			var coldExact, found bool
			var estErr error
			if t.cold != nil {
				if ciStore, ok := t.cold.(coldInspectionStore); ok {
					ptrHash := item.Pointer.PointerHash()
					t.coldGateMu.Lock()
					t.trackerMu.Lock()
					ref, _, tracked := t.tracker.GetByItem(itemIDHash)
					var hint coldqueue.ColdLocHint
					if tracked && ref.StateFlags&jobFlagHasColdLoc != 0 {
						hint = coldqueue.ColdLocHint{
							BlockID:    ref.ColdBlockID,
							BlockEpoch: ref.ColdBlockEpoch,
							SlotOrPage: ref.ColdSlot,
							BlockType:  ref.ColdBlkType,
							Valid:      true,
						}
					}
					t.trackerMu.Unlock()

					// Filter against live cold tracker (including mutLSN
					// staleness) via leaf coldLiveMu whenever this pointer may
					// contain unpopped dead/mutated/canceled cold copies. When
					// clean, pass nil so EstimatePositionFIFO stays O(1) exact.
					var isCanceledFn func(coldqueue.ColdItem) bool
					if coldDirty || t.tombstones.HasAny() {
						isCanceledFn = func(ci coldqueue.ColdItem) bool {
							return !t.tracker.IsLiveColdItemMut(true, ptrHash, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(&ci))
						}
					}
					coldAhead, coldExact, found, estErr = ciStore.EstimatePositionFIFO(
						ctx, t.vshard, ptrHash, item.ItemIDHash, item.EnqueueLSN, hint, isCanceledFn,
					)
					t.coldGateMu.Unlock()
				}
			}
			if estErr != nil {
				return ItemInspection{}, estErr
			}
			if found {
				resp.Position = hotAhead + inTransitAhead + coldAhead
				resp.PositionExact = coldExact
			} else {
				// Item is in cold wheel or not matched in cold FIFO: estimate behind
				// hot items and remaining cold items.
				resp.Position = hotAhead + inTransitAhead + max(int64(0), coldCount-1-inTransitAhead)
				resp.PositionExact = false
			}
		}

	case ItemLocL0:
		st := t.stripeOf(item.Pointer)
		st.mu.Lock()
		var hotAhead, coldFIFOCount, l0Ahead int64
		if ps := st.ptrs[item.Pointer]; ps != nil {
			coldFIFOCount = max(int64(0), ps.coldCount-ps.coldWheelCount)
			ps.hw.ForEach(func(e hotEntry) bool {
				if hotEntryCompareKey(e, item.AtMS, item.ItemIDHash) < 0 {
					hotAhead++
					return true
				}
				return false
			})
		}
		l0Ents := t.l0.PeekForPointer(item.Pointer, 0, item.AtMS)
		for _, ent := range l0Ents {
			if ent.Entry.ItemIDHash == item.ItemIDHash {
				continue
			}
			if ent.Entry.AtMS < item.AtMS ||
				(ent.Entry.AtMS == item.AtMS && (ent.Entry.EnqueueLSN < item.EnqueueLSN ||
					(ent.Entry.EnqueueLSN == item.EnqueueLSN && ent.Entry.ItemIDHash.Less(item.ItemIDHash)))) {
				l0Ahead++
			}
		}
		st.mu.Unlock()
		resp.Position = hotAhead + coldFIFOCount + l0Ahead
		resp.PositionExact = (coldFIFOCount == 0)
	}

	// Compute queue wait & start/finish ETA using the same rate/exec hierarchy
	// as computeBurndownLocked.
	conc := float64(max(int64(1), bucket.InProgCount))
	var execSec float64
	switch {
	case bucket.CompletionRate > 0:
		resp.EstQueueWaitSec = float64(resp.Position) / bucket.CompletionRate
		resp.ETAKnown = true
		resp.ETASource = "bucket_rate"
		switch {
		case bucket.MeanExecTimeMS > 0:
			execSec = bucket.MeanExecTimeMS / 1000.0
		case funcMeanExecMS > 0:
			execSec = funcMeanExecMS / 1000.0
		default:
			execSec = conc / bucket.CompletionRate
		}
	case bucket.MeanExecTimeMS > 0:
		execSec = bucket.MeanExecTimeMS / 1000.0
		resp.EstQueueWaitSec = (float64(resp.Position) * execSec) / conc
		resp.ETAKnown = true
		resp.ETASource = "bucket_exec_time"
	case funcCompRate > 0:
		resp.EstQueueWaitSec = float64(resp.Position) / funcCompRate
		resp.ETAKnown = true
		resp.ETASource = "function_rate"
		if funcMeanExecMS > 0 {
			execSec = funcMeanExecMS / 1000.0
		} else {
			execSec = conc / funcCompRate
		}
	case funcMeanExecMS > 0:
		execSec = funcMeanExecMS / 1000.0
		resp.EstQueueWaitSec = (float64(resp.Position) * execSec) / conc
		resp.ETAKnown = true
		resp.ETASource = "function_exec_time"
	default:
		resp.ETAKnown = false
		resp.ETASource = "unknown"
	}

	schedSec := float64(scheduledWaitMS) / 1000.0
	resp.EstStartETASec = max(schedSec, resp.EstQueueWaitSec)
	if resp.ETAKnown {
		resp.EstFinishETASec = resp.EstStartETASec + execSec
	}
	return resp, nil
}

// ScopeStats walks the 256 stripes (locking one stripe at a time) and sums
// queue accounting metrics for all active pointers matching scope at level (L1..L4).
func (t *Table) ScopeStats(scope ScopePath, level uint8) ScopeStatsResp {
	if !isValidScopeLevel(level) {
		return ScopeStatsResp{}
	}
	nowMS := t.clock.NowMS()
	var resp ScopeStatsResp
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !pointerMatchesScopePath(ptr, scope, level) {
				continue
			}
			if ps.backlog() == 0 && ps.inProgCount == 0 && !ps.parked {
				continue
			}
			resp.PointerCount++
			resp.InProgCount += ps.inProgCount
			resp.ColdCount += ps.coldCount
			resp.FutureCount += ps.l0Count
			if ps.parked {
				resp.ParkedCount++
			}
			if ps.hw.Len() > 0 {
				var hwReady, hwFuture int64
				ps.hw.ForEach(func(e hotEntry) bool {
					if e.AtMS <= nowMS {
						hwReady++
					} else {
						hwFuture++
					}
					return true
				})
				resp.ReadyCount += hwReady
				resp.FutureCount += hwFuture
			}
		}
		st.mu.Unlock()
	}
	return resp
}

// ListPointers walks all 256 stripes (locking one stripe at a time, zero lock
// nesting) and returns summaries of ALL active live pointers matching scope at
// level (level == 0 returns all active pointers on the shard), including
// L0-only future pointers, parked pointers, paused pointers, and sequential-busy
// pointers.
func (t *Table) ListPointers(scope ScopePath, level uint8) []PointerSummary {
	if level != 0 && !isValidScopeLevel(level) {
		return nil
	}
	var out []PointerSummary
	var wheelOnlyIdxs []int
	var wheelTargets map[coldqueue.PointerHash]struct{}
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if level != 0 && !pointerMatchesScopePath(ptr, scope, level) {
				continue
			}
			if ps.backlog() == 0 && ps.inProgCount == 0 && !ps.parked {
				continue
			}
			minAt, hasMin := ps.minHotOrColdAtMS()
			if ps.l0Count > 0 {
				for _, ent := range t.l0.PeekForPointer(ptr, 0, 0) {
					if !hasMin || ent.Entry.AtMS < minAt {
						minAt = ent.Entry.AtMS
						hasMin = true
					}
				}
			}
			var parkWake int64
			if ps.parked {
				parkWake = ps.wakeAtMS
			}
			idx := len(out)
			out = append(out, PointerSummary{
				Pointer:                 ptr,
				MinAtMS:                 minAt,
				HotCount:                int64(ps.hw.Len()),
				L0Count:                 ps.l0Count,
				ColdCount:               ps.coldCount,
				ColdWheelCount:          ps.coldWheelCount,
				InProgCount:             ps.inProgCount,
				ProvisionalCount:        ps.provisionalCount,
				AwaitingConfirm:         ps.provisionalCount > 0,
				ProvisionalLeaseUntilMS: ps.provisionalLeaseUntilMS,
				Parked:                  ps.parked,
				ParkWakeAtMS:            parkWake,
				Paused:                  t.scopeCtrl.IsPointerPaused(ptr),
				Sequential:              ps.sequential,
			})
			if !hasMin && ps.coldCount > 0 && ps.coldWheelCount == ps.coldCount {
				if wheelTargets == nil {
					wheelTargets = make(map[coldqueue.PointerHash]struct{})
				}
				wheelTargets[ptr.PointerHash()] = struct{}{}
				wheelOnlyIdxs = append(wheelOnlyIdxs, idx)
			}
		}
		st.mu.Unlock()
	}
	if len(wheelTargets) > 0 {
		t.trackerMu.Lock()
		minByPtr := t.tracker.ColdWheelMinAtByPointers(wheelTargets)
		t.trackerMu.Unlock()
		for _, idx := range wheelOnlyIdxs {
			if minAt, ok := minByPtr[out[idx].Pointer.PointerHash()]; ok {
				out[idx].MinAtMS = minAt
			}
		}
	}
	return out
}

// ReadyPointers returns a snapshot of all currently ready, non-parked,
// non-paused pointers across the 256 stripes with their MinAtMS, Count,
// resolved hierarchical Priority, and provisional-lease state.
func (t *Table) ReadyPointers() []ReadyEvent {
	var out []ReadyEvent
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !ps.isReady || ps.parked {
				continue
			}
			if t.scopeCtrl.IsPointerPaused(ptr) {
				continue
			}
			if !ps.canBeReady() {
				continue
			}
			minAt, hasMin := ps.minHotOrColdAtMS()
			if !hasMin {
				continue
			}
			out = append(out, ReadyEvent{
				Kind:                    ReadyEventReady,
				Pointer:                 ptr,
				MinAtMS:                 minAt,
				Count:                   ps.backlog(),
				Priority:                t.scopeCtrl.ResolvePriority(ptr),
				ProvisionalCount:        ps.provisionalCount,
				AwaitingConfirm:         ps.provisionalCount > 0,
				ProvisionalLeaseUntilMS: ps.provisionalLeaseUntilMS,
			})
		}
		st.mu.Unlock()
	}
	return out
}

// ItemsByGroup returns all live tracked jobs for groupID in O(1).
func (t *Table) ItemsByGroup(_ context.Context, groupID [16]byte) (ItemsByGroupResp, error) {
	if t.closed.Load() {
		return ItemsByGroupResp{}, ErrClosed
	}
	t.trackerMu.Lock()
	refs := t.tracker.GetGroup(groupID)
	items := make([]GroupJobSummary, 0, len(refs))
	for _, r := range refs {
		ptr, _ := t.tracker.LookupPointer(r.PointerHash)
		var loc coldqueue.ColdLocHint
		if r.StateFlags&jobFlagHasColdLoc != 0 {
			loc = coldqueue.ColdLocHint{
				BlockID:    r.ColdBlockID,
				BlockEpoch: r.ColdBlockEpoch,
				SlotOrPage: r.ColdSlot,
				BlockType:  r.ColdBlkType,
				Valid:      true,
			}
		}
		items = append(items, GroupJobSummary{
			ItemIDHash:  r.ItemIDHash,
			PointerHash: r.PointerHash,
			Pointer:     ptr,
			AtMS:        r.AtMS,
			EnqueueLSN:  r.EnqueueLSN,
			InProg:      r.StateFlags&jobFlagInProg != 0,
			InL0:        r.StateFlags&jobFlagInL0 != 0,
			InCold:      r.StateFlags&jobFlagInCold != 0,
			ColdLoc:     loc,
		})
	}
	t.trackerMu.Unlock()
	return ItemsByGroupResp{GroupID: groupID, Items: items}, nil
}

// GroupSketches returns a snapshot of the DRAM observability sketches for groupScope.
func (t *Table) GroupSketches(groupScope [16]byte) (GroupSketchesSnapshot, bool) {
	return t.telemetry.GroupSketches(groupScope)
}

// ClientDeathStats returns a mergeable snapshot of per-client death metrics and
// bounded Top-K death/zombie sketches (pure DRAM, 0 NVMe/WAL).
func (t *Table) ClientDeathStats() ClientDeathSnapshot {
	return t.telemetry.ClientDeathSnapshot()
}

// Stats returns exact queue accounting and resource conservation metrics.
func (t *Table) Stats() QueueStats {
	t.trackerMu.Lock()
	cg := int64(t.tombstones.groups.occupied)
	ci := int64(t.tombstones.items.occupied)
	cp := int64(t.tombstones.pointers.occupied)
	br := int64(len(t.tombstones.rules))
	t.trackerMu.Unlock()

	return QueueStats{
		BacklogSize:        t.backlogSize.Load(),
		InProgCount:        t.inProgCount.Load(),
		ReadyPointerCount:  t.readyPointerCount.Load(),
		ParkedPointerCount: t.l0.ParkedCount(),
		HotItemCount:       t.hotItemCount.Load(),
		L0ItemCount:        t.l0ItemCount.Load(),
		ColdItemCount:      t.coldItemCount.Load(),
		AllocatedHotChunks: t.arena.AllocatedChunks(),
		AllocatedHotBytes:  t.arena.AllocatedBytes(),
		AdaptiveKHot:       t.AdaptiveKHot(),
		OverlayBytes:       t.overlayUsed.Load(),
		CommittedLSN:       t.committed.Load(),
		PersistedCommitLSN: t.persistedCommitLSN.Load(),
		AppliedLSN:         t.appliedLSN.Load(),
		CheckpointLSN:      t.checkpointLSN.Load(),
		CanceledGroups:     cg,
		CanceledItems:      ci,
		CanceledPointers:   cp,
		BulkCancelRules:    br,
		ScavengeDropped:    t.scavengeDropped.Load(),
	}
}
