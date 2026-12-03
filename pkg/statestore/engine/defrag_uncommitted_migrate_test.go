package engine

import (
	"testing"
)

// a committed Migrate of a run flushes to cold, then a second Migrate stays
// above the commit point and DefragStep runs.  the snapshot at the commit
// point must still contain the run, so defrag keeps the cold record that the
// uncommitted Migrate replaced.  this seed of the oracle harness runs that
// sequence.
func TestDefragKeepsColdRecordOfUncommittedMigrate(t *testing.T) {
	const seed = 180478079
	h := newOracleEngineHarness(t, seed)
	// draw the operation count the way TestOracleEngineDifferential does, so
	// the seed runs the same operations.
	ops := 200 + h.rng.IntN(301)
	for i := 0; i < ops; i++ {
		h.step()
	}
	h.finish()
}
