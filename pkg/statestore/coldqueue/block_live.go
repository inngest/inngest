package coldqueue

// BlockLiveItems returns the LiveItems count of the active or sealed block
// with blockID and epoch.  ok is false when that block is freed or now contains a
// newer epoch.  simulation tests compare the count with the tracker refs that
// name the block, because a count below that number frees the block while one
// of those items is unread.
func (s *ODirectFIFOWheelStore) BlockLiveItems(blockID uint32, epoch uint64) (live int32, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	meta, found := s.blocks[blockID]
	if !found || meta.BlockEpoch != epoch {
		return 0, false
	}
	if meta.State != BlockStateActive && meta.State != BlockStateSealed {
		return 0, false
	}
	return meta.LiveItems, true
}

// SetLocUpdateHandler registers or removes the ColdLocUpdate callback for
// vshard. Callbacks are invoked strictly outside QueueCold (s.mu).
func (s *ODirectFIFOWheelStore) SetLocUpdateHandler(vshard VShardID, fn func(updates []ColdLocUpdate)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn == nil {
		delete(s.locHandlers, vshard)
		return
	}
	if s.locHandlers == nil {
		s.locHandlers = make(map[VShardID]func([]ColdLocUpdate))
	}
	s.locHandlers[vshard] = fn
}

func (s *ODirectFIFOWheelStore) hasLocHandlerLocked(vshard VShardID) bool {
	if len(s.locHandlers) == 0 {
		return false
	}
	_, ok := s.locHandlers[vshard]
	return ok
}

func (s *ODirectFIFOWheelStore) recordLocUpdateLocked(u ColdLocUpdate) {
	if !s.hasLocHandlerLocked(u.VShard) {
		return
	}
	s.pendingLocUpdates = append(s.pendingLocUpdates, u)
}

// recordItemMoveLocked records that item it moved out of the old block to
// the location in hint.
func (s *ODirectFIFOWheelStore) recordItemMoveLocked(vshard VShardID, ownerKind uint8, it ColdItem, oldBlockID uint32, oldBlockEpoch uint64, hint ColdLocHint) {
	s.recordLocUpdateLocked(ColdLocUpdate{
		VShard:        vshard,
		OwnerKind:     ownerKind,
		ItemIDHash:    it.ItemIDHash,
		EnqueueLSN:    it.EnqueueLSN,
		MutLSN:        effectiveItemLSN(it),
		OldBlockID:    oldBlockID,
		OldBlockEpoch: oldBlockEpoch,
		Hint:          hint,
	})
}

// recordItemLocLocked records the new location of item it, with no old block.
func (s *ODirectFIFOWheelStore) recordItemLocLocked(vshard VShardID, ownerKind uint8, it ColdItem, hint ColdLocHint) {
	s.recordLocUpdateLocked(ColdLocUpdate{
		VShard:     vshard,
		OwnerKind:  ownerKind,
		ItemIDHash: it.ItemIDHash,
		EnqueueLSN: it.EnqueueLSN,
		MutLSN:     effectiveItemLSN(it),
		Hint:       hint,
	})
}

type locUpdateBatch struct {
	updates  []ColdLocUpdate
	singleVS VShardID
	singleFn func([]ColdLocUpdate)
	multi    map[VShardID]func([]ColdLocUpdate)
}

func (s *ODirectFIFOWheelStore) takePendingLocUpdatesLocked() locUpdateBatch {
	if len(s.pendingLocUpdates) == 0 {
		return locUpdateBatch{}
	}
	updates := s.pendingLocUpdates
	s.pendingLocUpdates = nil

	firstVS := updates[0].VShard
	allSame := true
	for i := 1; i < len(updates); i++ {
		if updates[i].VShard != firstVS {
			allSame = false
			break
		}
	}
	if allSame {
		return locUpdateBatch{
			updates:  updates,
			singleVS: firstVS,
			singleFn: s.locHandlers[firstVS],
		}
	}
	multi := make(map[VShardID]func([]ColdLocUpdate), len(s.locHandlers))
	for vs, fn := range s.locHandlers {
		multi[vs] = fn
	}
	return locUpdateBatch{
		updates: updates,
		multi:   multi,
	}
}

func (s *ODirectFIFOWheelStore) dispatchLocUpdates(b locUpdateBatch) {
	if len(b.updates) == 0 {
		return
	}
	if b.singleFn != nil {
		b.singleFn(b.updates)
		return
	}
	if len(b.multi) == 0 {
		return
	}
	start := 0
	for start < len(b.updates) {
		vs := b.updates[start].VShard
		end := start + 1
		for end < len(b.updates) && b.updates[end].VShard == vs {
			end++
		}
		if fn := b.multi[vs]; fn != nil {
			fn(b.updates[start:end])
		}
		start = end
	}
}

// unlockAndDispatchLocked unlocks s.mu and then sends the location updates
// recorded while s.mu was locked to their vshard handlers.  this keeps the
// SetLocUpdateHandler contract that handlers run outside s.mu.
func (s *ODirectFIFOWheelStore) unlockAndDispatchLocked() {
	locUpdates := s.takePendingLocUpdatesLocked()
	s.mu.Unlock()
	s.dispatchLocUpdates(locUpdates)
}
