package admin

import "time"

// SetMaxDrainTimeout overrides the server's drain timeout cap for tests.
func (s *Server) SetMaxDrainTimeout(d time.Duration) {
	s.maxDrainTimeout = d
}
