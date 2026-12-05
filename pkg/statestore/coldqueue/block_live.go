package coldqueue

// BlockLiveItems returns the LiveItems count of the active or sealed block
// with blockID and epoch.  ok is false when that block is freed or now holds a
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
