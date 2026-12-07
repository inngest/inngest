package sim

import (
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// ResourceStats reports engine resource accounting for quiescence conservation
// checks (0 leaked DRAM slabs, 0 leaked 4 MB NVMe blocks, 0 WAL pin leaks).
type ResourceStats = sys.ResourceStats

// ConservationReporter is optionally implemented by storage engines under test
// so the simulation harness can assert zero resource leaks at quiescence.
type ConservationReporter = sys.ConservationReporter

// VerifyConservation asserts that an empty/quiescent engine has leaked zero
// hot slab chunks, cold/jumbo NVMe blocks, or WAL pins.
func VerifyConservation(r ConservationReporter) error {
	st := r.ResourceStats()
	if st.LiveRuns == 0 {
		if st.AllocatedHotChunks != 0 {
			return fmt.Errorf("sim conservation leak: LiveRuns=0 but AllocatedHotChunks=%d", st.AllocatedHotChunks)
		}
		if st.AllocatedColdBlocks != 0 {
			return fmt.Errorf("sim conservation leak: LiveRuns=0 but AllocatedColdBlocks=%d", st.AllocatedColdBlocks)
		}
		if st.AllocatedJumboBlocks != 0 {
			return fmt.Errorf("sim conservation leak: LiveRuns=0 but AllocatedJumboBlocks=%d", st.AllocatedJumboBlocks)
		}
		if st.PinnedWALSegments != 0 {
			return fmt.Errorf("sim conservation leak: LiveRuns=0 but PinnedWALSegments=%d", st.PinnedWALSegments)
		}
	}
	return nil
}
