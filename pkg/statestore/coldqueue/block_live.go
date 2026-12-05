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
