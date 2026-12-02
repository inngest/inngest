package memory_test

import (
	"testing"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"
)

func TestUsageCountsLeasesAndIdempotencyRecords(t *testing.T) {
	clock := clockwork.NewFakeClockAt(testStart)
	m := newMemoryManager(t, clock)
	leases, idem := m.Usage()
	require.Zero(t, leases)
	require.Zero(t, idem)

	id := newIDs()
	sem := constraintapi.SemaphoreConstraint{
		ID:      "app:usage",
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseAuto,
	}
	setCapacity(t, m, id.account, sem.ID, 10)
	req := withAmount(acquireRequest(id, clock, semaphoreConfig(sem), []constraintapi.ConstraintItem{semaphoreItem(&sem)}, "usage"), 3)
	resp := acquire(t, m, req)
	require.Len(t, resp.Leases, 3)
	leases, idem = m.Usage()
	require.Equal(t, 3, leases)
	require.Positive(t, idem)

	release(t, m, id.account, resp.Leases[0].LeaseID, "usage-release")
	leases, _ = m.Usage()
	require.Equal(t, 2, leases)
}
