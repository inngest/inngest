package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// A release is answered at commit level primary: the caller has its answer
// before the record leaves the primary's log.  Drain promises that a Close
// after it loses nothing, so the planned move must ship those records before
// it gives the seat away.  A release it loses keeps its capacity on the new
// primary until the lease expires.
func TestDrainKeepsAnsweredReleases(t *testing.T) {
	// the drain loop takes a release from the log on a timer, so whether an
	// unfixed move loses one depends on where the timer is.  several rounds
	// make a pass by luck unlikely.
	const rounds, leases = 6, 4

	for round := range rounds {
		c := newNodeCluster(t, 3, 1, 3)
		rt := &testRouter{c: c}
		a := newTestAccount(t, c, 0, leases)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)

		held := make([]ulid.ULID, 0, leases)
		for range leases {
			lease, err := a.acquire(ctx, rt, constraintapi.CommitLevelAll)
			require.NoError(t, err)
			held = append(held, lease)
		}
		// let the drain loop back off to its longest idle wait.
		time.Sleep(100 * time.Millisecond)

		for _, lease := range held {
			require.NoError(t, a.release(ctx, rt, lease))
		}
		victim := c.Table().Shards[0].Primary
		require.NoError(t, c.Drain(victim))
		c.waitStable(t)
		require.NotEqual(t, victim, c.Table().Shards[0].Primary)

		req := a.acquireReq(constraintapi.CommitLevelDefault)
		resp, uerr, ierr := rt.Check(ctx, &constraintapi.CapacityCheckRequest{
			AccountID:     req.AccountID,
			EnvID:         req.EnvID,
			FunctionID:    req.FunctionID,
			Configuration: req.Configuration,
			Constraints:   req.Constraints,
		})
		require.NoError(t, uerr)
		require.NoError(t, ierr)
		require.Len(t, resp.Usage, 1)
		require.Zerof(t, resp.Usage[0].Used, "round %d: the new primary still counts %d of %d released leases", round, resp.Usage[0].Used, leases)
		cancel()
	}
}
