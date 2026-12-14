package cluster

// SetOverlayLimitsForTest overrides the Pebble overlay flush-wake and hard-cap
// item limits on an IdemStore for tiny-limits testing. Callers must invoke it
// before foreground traffic or while the owning node is isolated from peer RPCs
// so background maybePersistOverlay/flushLoop checks cannot observe a concurrent
// write.
func (s *IdemStore) SetOverlayLimitsForTest(overlayMax, hardMax int) {
	if s == nil || s.pebble == nil {
		return
	}
	// Follow the documented IdemStore lock order:
	//   reclaimMu -> applyMu -> stripes[i].mu
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	for i := range s.stripes {
		s.stripes[i].mu.Lock()
	}
	defer func() {
		for i := len(s.stripes) - 1; i >= 0; i-- {
			s.stripes[i].mu.Unlock()
		}
	}()
	s.pebble.overlayMaxItems = overlayMax
	s.pebble.hardOverlayMaxItems = hardMax
}

// SetTailAndCatchupLimitsForTest overrides a Replica's replication Tail record
// cap and live catchup subscriber buffer size for fault-amplifying chaos tests.
// Callers must invoke it while no HandleCatchupStart RPC can concurrently read
// r.cfg.CatchupLiveBufSize (for example before starting the controller/writers
// or while the restarted node is still isolated on MemTransport).
func (r *Replica) SetTailAndCatchupLimitsForTest(tailMaxRecords, catchupLiveBufSize int) {
	if r == nil {
		return
	}
	if tailMaxRecords > 0 && r.tail != nil {
		r.tail.mu.Lock()
		r.tail.maxRecords = tailMaxRecords
		r.tail.mu.Unlock()
	}
	if catchupLiveBufSize > 0 {
		r.cfg.CatchupLiveBufSize = catchupLiveBufSize
	}
}
