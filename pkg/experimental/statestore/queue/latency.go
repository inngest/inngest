package queue

import "github.com/inngest/inngest/pkg/experimental/statestore/latency"

// ScopeLatency reports queue timings in microseconds.  the oldest eligible
// age also includes due work that has no claim sample yet.
type ScopeLatency struct {
	Scope               ScopePath         `json:"scope"`
	Level               uint8             `json:"level"`
	SystemWait          latency.Histogram `json:"system_wait"`
	SojournWait         latency.Histogram `json:"sojourn_wait"`
	QueueWait           latency.Histogram `json:"queue_wait"`
	Execution           latency.Histogram `json:"execution"`
	OldestEligibleAgeMS int64             `json:"oldest_eligible_age_ms"`
}

// Merge adds job samples and keeps the oldest eligible age.  the receiver
// keeps its own scope so a parent can combine its children's samples.
func (s *ScopeLatency) Merge(other *ScopeLatency) {
	s.SystemWait.Merge(other.SystemWait)
	s.SojournWait.Merge(other.SojournWait)
	s.QueueWait.Merge(other.QueueWait)
	s.Execution.Merge(other.Execution)
	s.OldestEligibleAgeMS = max(s.OldestEligibleAgeMS, other.OldestEligibleAgeMS)
}
