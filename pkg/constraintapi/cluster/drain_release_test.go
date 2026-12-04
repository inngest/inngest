package cluster

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/memory"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// A drain must not lose releases the old primary already answered.
func TestDrainKeepsAnsweredReleases(t *testing.T) {
	// releases are shipped on a timer, so one round can pass by luck.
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
		// let the drain loop go idle.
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

// A release that lands while the move is in flight must be refused, not
// answered and then lost.
func TestDrainRefusesAReleaseInFlight(t *testing.T) {
	c := newNodeCluster(t, 3, 1, 3)
	rt := &testRouter{c: c}
	a := newTestAccount(t, c, 0, 4)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	lease, err := a.acquire(ctx, rt, constraintapi.CommitLevelAll)
	require.NoError(t, err)

	victim := c.Table().Shards[0].Primary
	// like a request that got the manager just before the drain started.
	mgr, perr := c.node(victim).Primary(0)
	require.NoError(t, perr)

	c.co.SetProposeDelay(500 * time.Millisecond)
	drained := make(chan error, 1)
	go func() { drained <- c.Drain(victim) }()
	// hold the move in the coordinator and the old primary's records on it.
	eventually(t, 5*time.Second, func() bool { return !c.node(victim).replica(0).open.Load() }, "the drain did not close the seat")
	time.Sleep(100 * time.Millisecond)
	for _, f := range followersOf(c.Table().Shards[0]) {
		c.net.Stall(victim, f)
	}

	a.n++
	_, rerr := mgr.Release(ctx, &constraintapi.CapacityReleaseRequest{
		IdempotencyKey: fmt.Sprintf("%s-release-%d", a.account, a.n),
		AccountID:      a.account,
		LeaseID:        lease,
		Source:         ledgerSource(),
	})

	require.NoError(t, <-drained)
	for _, f := range followersOf(c.Table().Shards[0]) {
		c.net.Unstall(victim, f)
	}
	c.co.SetProposeDelay(0)
	c.waitStable(t)
	require.NotEqual(t, victim, c.Table().Shards[0].Primary)

	if rerr != nil {
		// refused, so the client retries on the new primary.
		require.ErrorIs(t, rerr, memory.ErrFenced)
		require.True(t, rerr.Retryable())
		return
	}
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
	require.Zero(t, resp.Usage[0].Used, "the drain answered a release and lost it")
}

// If a drain can't move the seat, the node must keep taking writes.
func TestFailedDrainServesAgain(t *testing.T) {
	c := newNodeCluster(t, 1, 1, 1)
	rt := &testRouter{c: c}
	a := newTestAccount(t, c, 0, 4)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	lease, err := a.acquire(ctx, rt, constraintapi.CommitLevelDefault)
	require.NoError(t, err)

	primary := c.Table().Shards[0].Primary
	require.Error(t, c.node(primary).Drain(ctx), "a drain with no follower to take the seat must fail")
	require.Equal(t, primary, c.Table().Shards[0].Primary)

	_, err = a.acquire(ctx, rt, constraintapi.CommitLevelDefault)
	require.NoError(t, err)
	require.NoError(t, a.release(ctx, rt, lease))
}

// A drain that gives up must not reopen writes while another drain is still
// moving the seat.
func TestOverlappingDrainKeepsTheFence(t *testing.T) {
	c := newNodeCluster(t, 3, 1, 3)
	rt := &testRouter{c: c}
	a := newTestAccount(t, c, 0, 4)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	lease, err := a.acquire(ctx, rt, constraintapi.CommitLevelAll)
	require.NoError(t, err)

	victim := c.Table().Shards[0].Primary
	node := c.node(victim)
	mgr, perr := node.Primary(0)
	require.NoError(t, perr)

	// hold the first drain's move in the coordinator.
	c.co.SetProposeDelay(time.Second)
	drained := make(chan error, 1)
	go func() { drained <- c.Drain(victim) }()
	eventually(t, 5*time.Second, func() bool { return !node.replica(0).open.Load() }, "the drain did not close the seat")
	time.Sleep(100 * time.Millisecond)

	// a second drain gives up while the first one waits for its move.
	short, cancelShort := context.WithTimeout(ctx, 200*time.Millisecond)
	_ = node.Drain(short)
	cancelShort()

	for _, f := range followersOf(c.Table().Shards[0]) {
		c.net.Stall(victim, f)
	}
	a.n++
	_, rerr := mgr.Release(ctx, &constraintapi.CapacityReleaseRequest{
		IdempotencyKey: fmt.Sprintf("%s-release-%d", a.account, a.n),
		AccountID:      a.account,
		LeaseID:        lease,
		Source:         ledgerSource(),
	})

	require.NoError(t, <-drained)
	for _, f := range followersOf(c.Table().Shards[0]) {
		c.net.Unstall(victim, f)
	}
	c.co.SetProposeDelay(0)
	c.waitStable(t)
	require.NotEqual(t, victim, c.Table().Shards[0].Primary)

	if rerr != nil {
		require.ErrorIs(t, rerr, memory.ErrFenced)
		require.True(t, rerr.Retryable())
		return
	}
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
	require.Zero(t, resp.Usage[0].Used, "an overlapping drain reopened writes and the move lost a release")
}
