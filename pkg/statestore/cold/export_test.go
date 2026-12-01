package cold

// LargeRunCount returns the number of entries currently tracked in s.largeRuns.
// Test-only helper compiled exclusively under `go test`.
func (s *Store) LargeRunCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.largeRuns)
}
