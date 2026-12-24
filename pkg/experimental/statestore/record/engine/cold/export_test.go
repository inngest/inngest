package cold

import "github.com/inngest/inngest/pkg/experimental/statestore/coldlog"

// LargeRunCount returns the number of entries currently tracked in s.largeRuns.
// Test-only helper compiled exclusively under `go test`.
func (s *Store) LargeRunCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.largeRuns)
}

// SetFlushWaitHook sets fn to run each time a tombstone flush caller must
// wait for writeMu. Call it before any concurrent use of s.
func (s *Store) SetFlushWaitHook(fn func()) {
	s.flushWaitHook = fn
}

// ColdLogForTest returns the underlying *coldlog.Store for raw-storage invariant checks in tests.
func (s *Store) ColdLogForTest() *coldlog.Store {
	return s.clog
}

// RunSegIndexLenForTest returns the number of (runID, segID) entries in coldRunSegIndex.
func (s *Store) RunSegIndexLenForTest() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.runSegIdx.len()
}

// TombSegIndexLenForTest returns the number of (runID, segID) entries in coldTombSegIndex.
func (s *Store) TombSegIndexLenForTest() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tombSegIdx.len()
}

// PendingPruneCountForTest returns the number of pin-deferred segments awaiting reconcile.
func (s *Store) PendingPruneCountForTest() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.pendingPruneSegs)
}

// SegMetaCountForTest returns the number of entries in s.segMeta.
func (s *Store) SegMetaCountForTest() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.segMeta)
}
