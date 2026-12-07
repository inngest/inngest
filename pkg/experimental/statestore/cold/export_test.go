package cold

// LargeRunCount returns the number of entries currently tracked in s.largeRuns.
// Test-only helper compiled exclusively under `go test`.
func (s *Store) LargeRunCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.largeRuns)
}

// SetFlushWaitHook sets fn to run each time a tombstone flush caller must
// wait for writeMu.  call it before any concurrent use of s.
func (s *Store) SetFlushWaitHook(fn func()) {
	s.flushWaitHook = fn
}
