package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

var testClientSeq atomic.Int64

// newTestClient returns a client on the cluster's network.  it has its own
// node name there, so a fault that isolates a node also cuts the client off
// from it.
func newTestClient(t testing.TB, c *testCluster) *Client {
	t.Helper()
	cl, err := NewClient(ClientConfig{
		Transport:    c.net.Transport(fmt.Sprintf("client-%d", testClientSeq.Add(1))),
		Seeds:        c.names,
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}

// reencode runs a message through the wire codec and returns the copy and
// both encodings.  equal encodings show the copy carries everything the
// wire carries, with no regard to nil against empty slices.
func reencode(t *testing.T, m Message) (Message, []byte, []byte) {
	t.Helper()
	first, err := EncodeMessage(nil, m)
	require.NoError(t, err)
	out, err := DecodeMessage(first)
	require.NoError(t, err)
	second, err := EncodeMessage(nil, out)
	require.NoError(t, err)
	return out, first, second
}

func TestClientCodecRoundTrip(t *testing.T) {
	at := time.Unix(1_700_000_000, 123_000_000).UTC()
	account, env, fn, app := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	lease := ulid.Make()
	items := ledgerConstraints()
	config := constraintapi.ConstraintConfig{
		FunctionVersion: 3,
		Concurrency: constraintapi.ConcurrencyConfig{
			FunctionConcurrency: 7,
		},
	}
	sem := &SemaphoreArgs{
		AccountID:        account,
		Name:             "app:x",
		EvaluatedKeyHash: "kh",
		IdempotencyKey:   "idem",
		Value:            -42,
	}

	reqs := RequestFrame{Reqs: []Request{
		{
			ID: 1,
			Op: OpAcquire,
			Acquire: &constraintapi.CapacityAcquireRequest{
				IdempotencyKey:       "acq",
				AccountID:            account,
				EnvID:                env,
				FunctionID:           fn,
				AppID:                app,
				Configuration:        config,
				Constraints:          items,
				Amount:               2,
				LeaseIdempotencyKeys: []string{"a", "b"},
				LeaseRunIDs:          map[string]ulid.ULID{"a": lease},
				CurrentTime:          at,
				Duration:             5 * time.Second,
				MaximumLifetime:      time.Hour,
				Source:               ledgerSource(),
				RequestAttempt:       2,
				CommitLevel:          constraintapi.CommitLevelTwo,
			},
		},
		{
			ID: 2,
			Op: OpExtend,
			Extend: &constraintapi.CapacityExtendLeaseRequest{
				IdempotencyKey: "ext",
				AccountID:      account,
				LeaseID:        lease,
				Duration:       3 * time.Second,
				Source:         ledgerSource(),
				LeaseIssuedAt:  at,
				CommitLevel:    constraintapi.CommitLevelAll,
			},
		},
		{
			ID: 3,
			Op: OpRelease,
			Release: &constraintapi.CapacityReleaseRequest{
				IdempotencyKey: "rel",
				AccountID:      account,
				LeaseID:        lease,
				Source:         ledgerSource(),
				CommitLevel:    constraintapi.CommitLevelPrimary,
			},
		},
		{
			ID: 4,
			Op: OpCheck,
			Check: &constraintapi.CapacityCheckRequest{
				AccountID:     account,
				EnvID:         env,
				FunctionID:    fn,
				Configuration: config,
				Constraints:   items,
			},
		},
		{
			ID:        5,
			Op:        OpSetCapacity,
			Semaphore: sem,
		},
		{
			ID:        6,
			Op:        OpAdjustCapacity,
			Semaphore: sem,
		},
		{
			ID:        7,
			Op:        OpGetCapacity,
			Semaphore: sem,
		},
		{
			ID:        1 << 40,
			Op:        OpReleaseSemaphore,
			Semaphore: sem,
		},
	}}
	out, first, second := reencode(t, reqs)
	require.Equal(t, first, second)
	got := out.(RequestFrame)
	require.Len(t, got.Reqs, len(reqs.Reqs))
	for i, q := range got.Reqs {
		require.Equal(t, reqs.Reqs[i].ID, q.ID)
		require.Equal(t, reqs.Reqs[i].Op, q.Op)
	}
	acq := got.Reqs[0].Acquire
	require.Equal(t, constraintapi.CommitLevelTwo, acq.CommitLevel)
	require.Equal(t, account, acq.AccountID)
	require.Equal(t, app, acq.AppID)
	require.Equal(t, []string{"a", "b"}, acq.LeaseIdempotencyKeys)
	require.Equal(t, lease, acq.LeaseRunIDs["a"])
	require.True(t, at.Equal(acq.CurrentTime))
	require.Equal(t, 5*time.Second, acq.Duration)
	require.Equal(t, 7, acq.Configuration.Concurrency.FunctionConcurrency)
	require.Equal(t, items, acq.Constraints)
	require.Equal(t, constraintapi.CommitLevelAll, got.Reqs[1].Extend.CommitLevel)
	require.Equal(t, lease, got.Reqs[1].Extend.LeaseID)
	require.Equal(t, constraintapi.CommitLevelPrimary, got.Reqs[2].Release.CommitLevel)
	require.Equal(t, lease, got.Reqs[2].Release.LeaseID)
	require.Equal(t, fn, got.Reqs[3].Check.FunctionID)
	for _, q := range got.Reqs[4:] {
		require.Equal(t, sem, q.Semaphore)
	}

	usage := []constraintapi.ConstraintUsage{{
		Constraint: items[0],
		Used:       2,
		Limit:      7,
	}}
	resps := ResponseFrame{Ack: true, Resps: []Response{
		{
			ID: 1,
			Acquire: &constraintapi.CapacityAcquireResponse{
				RequestID: lease,
				Leases: []constraintapi.CapacityLease{{
					LeaseID:        lease,
					IdempotencyKey: "a",
				}},
				LimitingConstraints:     items,
				ExhaustedConstraints:    items,
				Usage:                   usage,
				RetryAfter:              at,
				OperationIdempotencyHit: true,
			},
		},
		{
			ID: 2,
			Extend: &constraintapi.CapacityExtendLeaseResponse{
				LeaseID:    &lease,
				AccountID:  account,
				EnvID:      env,
				AppID:      app,
				FunctionID: fn,
				Usage:      usage,
			},
		},
		{
			ID: 3,
			Release: &constraintapi.CapacityReleaseResponse{
				AccountID:      account,
				EnvID:          env,
				AppID:          app,
				FunctionID:     fn,
				CreationSource: ledgerSource(),
				Usage:          usage,
			},
		},
		{
			ID: 4,
			Check: &constraintapi.CapacityCheckResponse{
				AvailableCapacity:    5,
				LimitingConstraints:  items,
				ExhaustedConstraints: items,
				Usage:                usage,
				RetryAfter:           at,
			},
		},
		{
			ID: 5,
			Semaphore: &SemaphoreResult{
				Applied:  true,
				Capacity: 9,
				Usage:    -3,
			},
		},
		{
			ID: 6,
			Err: &ResponseError{
				Message:   "busy",
				Retryable: true,
			},
		},
		{
			ID: 7,
			Err: &ResponseError{
				Message: "bad input",
				User:    true,
			},
		},
		{
			ID: 8,
			Err: &ResponseError{
				Message:   "not the primary",
				Retryable: true,
				NotPrimary: &NotPrimaryError{
					Shard:   3,
					Primary: "n1",
					Addr:    "n1:9000",
					Version: 77,
				},
			},
		},
	}}
	out, first, second = reencode(t, resps)
	require.Equal(t, first, second)
	back := out.(ResponseFrame)
	require.Len(t, back.Resps, len(resps.Resps))
	require.Equal(t, lease, back.Resps[0].Acquire.RequestID)
	require.Equal(t, resps.Resps[0].Acquire.Leases, back.Resps[0].Acquire.Leases)
	require.Equal(t, usage, back.Resps[0].Acquire.Usage)
	require.True(t, back.Resps[0].Acquire.OperationIdempotencyHit)
	require.True(t, at.Equal(back.Resps[0].Acquire.RetryAfter))
	require.Equal(t, lease, *back.Resps[1].Extend.LeaseID)
	require.Equal(t, fn, back.Resps[1].Extend.FunctionID)
	require.Equal(t, ledgerSource(), back.Resps[2].Release.CreationSource)
	require.Equal(t, usage, back.Resps[2].Release.Usage)
	require.Equal(t, 5, back.Resps[3].Check.AvailableCapacity)
	require.Equal(t, resps.Resps[4].Semaphore, back.Resps[4].Semaphore)
	for i := 5; i < 8; i++ {
		require.Equal(t, resps.Resps[i], back.Resps[i])
	}

	out, _, _ = reencode(t, TableRequest{})
	require.Equal(t, TableRequest{}, out)

	tbl := &Table{}
	require.NoError(t, tbl.Apply(Init{
		Shards: 4,
		RF:     2,
		Nodes:  []string{"a", "b", "c"},
	}))
	out, _, _ = reencode(t, TableReply{Table: tbl})
	require.Equal(t, tbl, out.(TableReply).Table)

	_, err := EncodeMessage(nil, RequestFrame{Reqs: []Request{{
		ID: 1,
		Op: OpAcquire,
	}}})
	require.Error(t, err)
	_, err = DecodeMessage(first[:len(first)/2])
	require.Error(t, err)
}

func TestClientRoutesAccountsToTheirShards(t *testing.T) {
	c := newNodeCluster(t, 3, 6, 3)
	cl := newTestClient(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tbl := c.Table()
	seen := map[int]bool{}
	for i := 0; i < 60; i++ {
		a := &testAccount{
			account: uuid.New(),
			env:     uuid.New(),
			fn:      uuid.New(),
			limit:   3,
		}
		shard := tbl.ShardOf(a.account)
		seen[shard] = true
		req := a.acquireReq(constraintapi.CommitLevelAll)
		resp, err := cl.Acquire(ctx, req)
		require.NoError(t, err)
		require.Len(t, resp.Leases, 1)

		// the lease is on the primary of the account's shard, and the
		// primary of another shard has never seen the account.
		check := &constraintapi.CapacityCheckRequest{
			AccountID:     req.AccountID,
			EnvID:         req.EnvID,
			FunctionID:    req.FunctionID,
			Configuration: req.Configuration,
			Constraints:   req.Constraints,
		}
		for s := range tbl.Shards {
			mgr, perr := c.node(c.Table().Shards[s].Primary).Primary(s)
			require.NoError(t, perr)
			got, uerr, ierr := mgr.Check(ctx, check)
			require.NoError(t, uerr)
			require.NoError(t, ierr)
			want := 0
			if s == shard {
				want = 1
			}
			require.Equal(t, want, got.Usage[0].Used, "shard %d for an account of shard %d", s, shard)
		}

		// a check through the client reads the same shard.
		got, uerr, ierr := cl.Check(ctx, check)
		require.NoError(t, uerr)
		require.NoError(t, ierr)
		require.Equal(t, 1, got.Usage[0].Used)
	}
	require.Len(t, seen, 6, "60 accounts did not reach every shard")
}

func TestClientMatchesAnswersUnderPipelining(t *testing.T) {
	c := newNodeCluster(t, 3, 4, 3)
	cl := newTestClient(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const workers, perWorker = 64, 150
	var wg sync.WaitGroup
	errc := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := &testAccount{
				account: uuid.New(),
				env:     uuid.New(),
				fn:      uuid.New(),
				limit:   perWorker,
			}
			for i := 0; i < perWorker; i++ {
				// grants at level primary answer at once, so a stream has
				// more than one frame in flight.
				level := constraintapi.CommitLevelPrimary
				if i%8 == 0 {
					level = constraintapi.CommitLevelAll
				}
				req := a.acquireReq(level)
				resp, err := cl.Acquire(ctx, req)
				if err != nil {
					errc <- err
					return
				}
				if len(resp.Leases) != 1 || resp.Leases[0].IdempotencyKey != req.LeaseIdempotencyKeys[0] {
					errc <- fmt.Errorf("request %s got the answer %+v", req.IdempotencyKey, resp.Leases)
					return
				}
				ext, err := cl.ExtendLease(ctx, &constraintapi.CapacityExtendLeaseRequest{
					IdempotencyKey: req.IdempotencyKey + "-extend",
					AccountID:      a.account,
					LeaseID:        resp.Leases[0].LeaseID,
					Duration:       30 * time.Second,
					Source:         ledgerSource(),
					CommitLevel:    constraintapi.CommitLevelPrimary,
				})
				if err != nil {
					errc <- err
					return
				}
				if ext.LeaseID == nil || ext.AccountID != a.account {
					errc <- fmt.Errorf("extend of %s got the answer %+v", req.IdempotencyKey, ext)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errc)
	for err := range errc {
		require.NoError(t, err)
	}
}

func TestClientRetriesAcrossAFailover(t *testing.T) {
	c := newNodeCluster(t, 3, 1, 3)
	cl := newTestClient(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	a := newTestAccount(t, c, 0, 10)
	first, err := cl.Acquire(ctx, a.acquireReq(constraintapi.CommitLevelAll))
	require.NoError(t, err)
	require.Len(t, first.Leases, 1)

	// the client still has the table that names the dead node.  the call
	// returns no error, the client finds the new primary itself.
	victim := c.Table().Shards[0].Primary
	c.Kill(victim)
	second, err := cl.Acquire(ctx, a.acquireReq(constraintapi.CommitLevelAll))
	require.NoError(t, err)
	require.Len(t, second.Leases, 1)
	require.NotEqual(t, victim, c.Table().Shards[0].Primary)

	// the lease answered before the kill is on the new primary.
	ext, err := cl.ExtendLease(ctx, &constraintapi.CapacityExtendLeaseRequest{
		IdempotencyKey: "extend-after-failover",
		AccountID:      a.account,
		LeaseID:        first.Leases[0].LeaseID,
		Duration:       30 * time.Second,
		Source:         ledgerSource(),
	})
	require.NoError(t, err)
	require.NotNil(t, ext.LeaseID)
}

func TestClientSemaphoreCalls(t *testing.T) {
	c := newNodeCluster(t, 3, 2, 3)
	cl := newTestClient(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	account := accountOn(t, c, 1)
	const name = "app:workers"

	set, err := cl.SetCapacity(ctx, account, name, "set-1", 3)
	require.NoError(t, err)
	require.Equal(t, constraintapi.SetResult{
		Applied:  true,
		Capacity: 3,
	}, set)
	set, err = cl.SetCapacity(ctx, account, name, "set-1", 3)
	require.NoError(t, err)
	require.False(t, set.Applied, "a replay applies nothing")

	adj, err := cl.AdjustCapacity(ctx, account, name, "adj-1", 2)
	require.NoError(t, err)
	require.Equal(t, constraintapi.AdjustResult{
		Applied:  true,
		Capacity: 5,
	}, adj)

	sem := constraintapi.SemaphoreConstraint{
		ID:      name,
		Weight:  2,
		Release: constraintapi.SemaphoreReleaseManual,
	}
	resp, err := cl.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
		IdempotencyKey: "sem-acquire",
		AccountID:      account,
		EnvID:          uuid.New(),
		FunctionID:     uuid.New(),
		Configuration: constraintapi.ConstraintConfig{
			FunctionVersion: 1,
			Semaphores:      []constraintapi.Semaphore{constraintapi.Semaphore(sem)},
		},
		Constraints: []constraintapi.ConstraintItem{{
			Kind:      constraintapi.ConstraintKindSemaphore,
			Semaphore: &sem,
		}},
		Amount:               1,
		LeaseIdempotencyKeys: []string{"sem-lease"},
		LeaseRunIDs:          map[string]ulid.ULID{},
		CurrentTime:          time.Now(),
		Duration:             30 * time.Second,
		MaximumLifetime:      time.Hour,
		Source:               ledgerSource(),
	})
	require.NoError(t, err)
	require.Len(t, resp.Leases, 1)

	capacity, usage, err := cl.GetCapacity(ctx, account, name, "")
	require.NoError(t, err)
	require.Equal(t, int64(5), capacity)
	require.Equal(t, int64(2), usage)

	require.NoError(t, cl.ReleaseSemaphore(ctx, account, name, "", "rel-1", 2))
	require.NoError(t, cl.ReleaseSemaphore(ctx, account, name, "", "rel-1", 2))
	_, usage, err = cl.GetCapacity(ctx, account, name, "")
	require.NoError(t, err)
	require.Equal(t, int64(0), usage)

	// the semaphore writes waited for every replica, so each one has them.
	c.waitCaughtUp(t)
	for _, replica := range c.Table().Shards[1].Replicas {
		got, _, gerr := c.node(replica).Replica(1).GetCapacity(ctx, account, name, "")
		require.NoError(t, gerr)
		require.Equal(t, int64(5), got, "capacity on %s", replica)
	}
}

// frameCall sends one frame on a new stream to a node and collects responses
// until every request ID in f has been answered, returning them in request
// order.
func frameCall(t *testing.T, tr Transport, addr string, f RequestFrame) ResponseFrame {
	t.Helper()
	s, err := tr.Dial(context.Background(), addr)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Send(f))
	byID := make(map[uint64]Response, len(f.Reqs))
	for len(byID) < len(f.Reqs) {
		m, err := s.Recv()
		require.NoError(t, err)
		rf := m.(ResponseFrame)
		for _, r := range rf.Resps {
			byID[r.ID] = r
		}
	}
	ordered := make([]Response, len(f.Reqs))
	for i, q := range f.Reqs {
		r, ok := byID[q.ID]
		require.True(t, ok, "missing response for ID %d", q.ID)
		ordered[i] = r
	}
	return ResponseFrame{Resps: ordered}
}

func TestServerAnswersAMixedFrame(t *testing.T) {
	c := newNodeCluster(t, 3, 3, 3)
	tbl := c.Table()
	node := tbl.Shards[0].Primary
	other := -1
	for s, row := range tbl.Shards {
		if row.Primary != node {
			other = s
		}
	}
	require.GreaterOrEqual(t, other, 0, "one node leads every shard")

	mine := newTestAccount(t, c, 0, 5)
	theirs := newTestAccount(t, c, other, 5)
	check := func(a *testAccount) *constraintapi.CapacityCheckRequest {
		req := a.acquireReq(constraintapi.CommitLevelAll)
		return &constraintapi.CapacityCheckRequest{
			AccountID:     req.AccountID,
			EnvID:         req.EnvID,
			FunctionID:    req.FunctionID,
			Configuration: req.Configuration,
			Constraints:   req.Constraints,
		}
	}
	got := frameCall(t, c.net.Transport("frame-client"), node, RequestFrame{Reqs: []Request{
		{
			ID:      10,
			Op:      OpAcquire,
			Acquire: theirs.acquireReq(constraintapi.CommitLevelAll),
		},
		{
			ID:      11,
			Op:      OpAcquire,
			Acquire: mine.acquireReq(constraintapi.CommitLevelAll),
		},
		{
			ID:    12,
			Op:    OpCheck,
			Check: check(theirs),
		},
		{
			ID: 13,
			Op: OpAcquire,
		},
	}})
	require.Len(t, got.Resps, 4)

	// the shard this node does not lead is refused with the primary named.
	require.Equal(t, uint64(10), got.Resps[0].ID)
	require.NotNil(t, got.Resps[0].Err)
	require.True(t, got.Resps[0].Err.Retryable)
	np := got.Resps[0].Err.NotPrimary
	require.NotNil(t, np)
	require.Equal(t, other, np.Shard)
	require.Equal(t, tbl.Shards[other].Primary, np.Primary)
	require.Equal(t, tbl.Nodes[np.Primary].Addr, np.Addr)

	// the shard it leads is served in the same frame.
	require.Equal(t, uint64(11), got.Resps[1].ID)
	require.Nil(t, got.Resps[1].Err)
	require.Len(t, got.Resps[1].Acquire.Leases, 1)

	// a read of the other shard is served from this node's follower copy.
	require.Equal(t, uint64(12), got.Resps[2].ID)
	require.Nil(t, got.Resps[2].Err)
	require.NotNil(t, got.Resps[2].Check)

	// a request with no body fails alone.
	require.Equal(t, uint64(13), got.Resps[3].ID)
	require.NotNil(t, got.Resps[3].Err)
	require.False(t, got.Resps[3].Err.Retryable)
}

// stalledPrimary returns a one shard cluster whose followers have stopped
// acknowledging and stay in the in-sync set, and a stream to its primary.
// a request that waits for a follower is not answered there.
func stalledPrimary(t *testing.T) (*testCluster, ShardRow, *testAccount, Stream) {
	t.Helper()
	c := newNodeClusterAck(t, 3, 1, 3, 10*time.Second)
	row := c.Table().Shards[0]
	a := newTestAccount(t, c, 0, 5)
	for _, f := range followersOf(row) {
		c.net.Stall(row.Primary, f)
	}
	s, err := c.net.Transport("frame-client").Dial(context.Background(), row.Primary)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return c, row, a, s
}

// answersOf receives every non-empty ResponseFrame of a stream on a channel.
// Empty Ack-only frames are skipped so callers wait for actual responses.
func answersOf(s Stream) <-chan Message {
	ch := make(chan Message, 16)
	go func() {
		defer close(ch)
		for {
			m, err := s.Recv()
			if err != nil {
				return
			}
			if rf, ok := m.(ResponseFrame); ok && len(rf.Resps) == 0 {
				continue
			}
			ch <- m
		}
	}()
	return ch
}

func TestServerRunsLaterFramesWhileOneWaits(t *testing.T) {
	c, row, a, s := stalledPrimary(t)
	waits := a.acquireReq(constraintapi.CommitLevelAll)
	require.NoError(t, s.Send(RequestFrame{Reqs: []Request{{
		ID:      1,
		Op:      OpAcquire,
		Acquire: waits,
	}}}))
	require.NoError(t, s.Send(RequestFrame{Reqs: []Request{{
		ID:      2,
		Op:      OpAcquire,
		Acquire: a.acquireReq(constraintapi.CommitLevelPrimary),
	}}}))

	// the second frame is read and run while the first one waits.
	mgr, perr := c.node(row.Primary).Primary(0)
	require.NoError(t, perr)
	eventually(t, 5*time.Second, func() bool {
		got, uerr, ierr := mgr.Check(context.Background(), &constraintapi.CapacityCheckRequest{
			AccountID:     waits.AccountID,
			EnvID:         waits.EnvID,
			FunctionID:    waits.FunctionID,
			Configuration: waits.Configuration,
			Constraints:   waits.Constraints,
		})
		return uerr == nil && ierr == nil && got.Usage[0].Used == 2
	}, "the second frame was not run while the first waited")

	// the second frame does not wait on a follower, so it is answered
	// immediately without head-of-line blocking behind the first frame.
	answers := answersOf(s)
	select {
	case m, ok := <-answers:
		require.True(t, ok)
		got := m.(ResponseFrame)
		require.Len(t, got.Resps, 1)
		require.Equal(t, uint64(2), got.Resps[0].ID)
		require.Nil(t, got.Resps[0].Err)
		require.Len(t, got.Resps[0].Acquire.Leases, 1)
	case <-time.After(5 * time.Second):
		t.Fatal("the non-waiting second frame was blocked behind the first")
	}

	// the first frame still waits for follower acknowledgement.
	select {
	case m := <-answers:
		t.Fatalf("answered %+v with no follower acknowledgement", m)
	case <-time.After(100 * time.Millisecond):
	}

	for _, f := range followersOf(row) {
		c.net.Unstall(row.Primary, f)
	}
	m, ok := <-answers
	require.True(t, ok)
	got := m.(ResponseFrame)
	require.Len(t, got.Resps, 1)
	require.Equal(t, uint64(1), got.Resps[0].ID)
	require.Nil(t, got.Resps[0].Err)
	require.Len(t, got.Resps[0].Acquire.Leases, 1)
}

func TestServerFailsAWaitWhenThePrimaryLosesItsSeat(t *testing.T) {
	c, row, a, s := stalledPrimary(t)
	require.NoError(t, s.Send(RequestFrame{Reqs: []Request{
		{
			ID:      1,
			Op:      OpAcquire,
			Acquire: a.acquireReq(constraintapi.CommitLevelAll),
		},
		{
			ID:      2,
			Op:      OpAcquire,
			Acquire: a.acquireReq(constraintapi.CommitLevelPrimary),
		},
	}}))
	answers := answersOf(s)
	// the request of the same frame that did not ask to wait is answered
	// immediately without blocking behind the waiting request.
	select {
	case m, ok := <-answers:
		require.True(t, ok)
		fast := m.(ResponseFrame)
		require.Len(t, fast.Resps, 1)
		require.Equal(t, uint64(2), fast.Resps[0].ID)
		require.Nil(t, fast.Resps[0].Err)
		require.Len(t, fast.Resps[0].Acquire.Leases, 1)
	case <-time.After(5 * time.Second):
		t.Fatal("the non-waiting request was blocked behind the waiting request")
	}

	select {
	case m := <-answers:
		t.Fatalf("answered %+v with no follower acknowledgement", m)
	case <-time.After(100 * time.Millisecond):
	}

	// the table gives the seat to a follower.  the old primary can never
	// get the acknowledgement now, so it fails the request that waited.
	next := followersOf(row)[0]
	require.NoError(t, c.co.Node(row.Primary).Propose(context.Background(), ElectPrimary{
		Shard: 0,
		Epoch: c.Table().Shards[0].Epoch,
		Node:  next,
	}))
	var got ResponseFrame
	select {
	case m, ok := <-answers:
		require.True(t, ok)
		got = m.(ResponseFrame)
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting frame was never answered")
	}
	require.Len(t, got.Resps, 1)
	require.Equal(t, uint64(1), got.Resps[0].ID)
	require.NotNil(t, got.Resps[0].Err)
	require.True(t, got.Resps[0].Err.Retryable)
	require.NotNil(t, got.Resps[0].Err.NotPrimary)
	require.Equal(t, next, got.Resps[0].Err.NotPrimary.Primary)
}

func TestServerNoCrossShardHeadOfLineBlocking(t *testing.T) {
	// 3 nodes, 3 shards, RF 2:
	//   shard 0: [n0, n1] (primary n0, follower n1)
	//   shard 2: [n2, n0] (primary n2, follower n0)
	// Move shard 2's primary to n0 so n0 leads two shards with distinct
	// followers (n1 and n2).  Stalling n0<->n1 stalls shard 0 only.
	c := newNodeClusterAck(t, 3, 3, 2, 10*time.Second)
	tbl := c.Table()
	require.NoError(t, c.co.Node("n0").Propose(context.Background(), ElectPrimary{
		Shard: 2,
		Epoch: tbl.Shards[2].Epoch,
		Node:  "n0",
	}))
	eventually(t, 5*time.Second, func() bool {
		_, err := c.node("n0").Primary(2)
		return err == nil
	}, "n0 did not open as primary of shard 2")

	acctStalled := newTestAccount(t, c, 0, 5)
	acctHealthy := newTestAccount(t, c, 2, 20)

	// Force all traffic through a single client stream to n0 with MaxInFlight=2.
	const maxInFlight = 2
	cl, err := NewClient(ClientConfig{
		Transport:      c.net.Transport(fmt.Sprintf("client-%d", testClientSeq.Add(1))),
		Seeds:          c.names,
		StreamsPerNode: 1,
		MaxInFlight:    maxInFlight,
		RetryBackoff:   5 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cl.Close() })

	// Warm the client's table and stream.
	_, err = cl.Acquire(context.Background(), acctHealthy.acquireReq(constraintapi.CommitLevelAll))
	require.NoError(t, err)

	// Stall shard 0's only follower (n1).
	c.net.Stall("n0", "n1")

	// Send MaxInFlight+1 separate frames that contain ONLY stalled shard-0
	// requests.  Wait briefly between sends so each one goes out in its own
	// RequestFrame, verifying that Ack-based flow control does not let
	// MaxInFlight stalled-only frames block the stream.
	const stalledCount = maxInFlight + 1
	stalledDone := make(chan error, stalledCount)
	for range stalledCount {
		req := acctStalled.acquireReq(constraintapi.CommitLevelAll)
		go func(req *constraintapi.CapacityAcquireRequest) {
			_, err := cl.Acquire(context.Background(), req)
			stalledDone <- err
		}(req)
		time.Sleep(10 * time.Millisecond)
	}

	// Healthy shard 2 must keep answering on the exact same stream without
	// waiting for shard 0.
	for range 10 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		resp, err := cl.Acquire(ctx, acctHealthy.acquireReq(constraintapi.CommitLevelAll))
		cancel()
		require.NoError(t, err)
		require.Len(t, resp.Leases, 1)
	}

	// Shard 0 is still blocked until n1 is unstalled.
	select {
	case err := <-stalledDone:
		t.Fatalf("stalled shard 0 returned early: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	c.net.Unstall("n0", "n1")
	for range stalledCount {
		select {
		case err := <-stalledDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("stalled shard 0 did not complete after unstall")
		}
	}
}

func TestClientErrorMapping(t *testing.T) {
	c := newNodeCluster(t, 3, 1, 3)
	cl := newTestClient(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// the store refuses an invalid request.  that is not retryable.
	a := newTestAccount(t, c, 0, 5)
	bad := a.acquireReq(constraintapi.CommitLevelAll)
	bad.Amount = 0
	_, err := cl.Acquire(ctx, bad)
	require.Error(t, err)
	require.False(t, err.Retryable())
	require.Contains(t, err.Error(), "invalid request")

	_, uerr, ierr := cl.Check(ctx, &constraintapi.CapacityCheckRequest{AccountID: a.account})
	require.NoError(t, uerr)
	require.Error(t, ierr)
	require.False(t, ierr.Retryable())

	// no node answers.  the call ends with its context and is retryable.
	for _, name := range c.names {
		c.Kill(name)
	}
	short, done := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer done()
	_, err = cl.Acquire(short, a.acquireReq(constraintapi.CommitLevelAll))
	require.Error(t, err)
	require.True(t, err.Retryable())
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// a closed client is retryable too, so a caller with a new client can
	// send the request again.
	require.NoError(t, cl.Close())
	_, err = cl.Acquire(ctx, a.acquireReq(constraintapi.CommitLevelAll))
	require.Error(t, err)
	require.True(t, err.Retryable())
}

// countingTransport counts the request frames, and the requests in them,
// that go out on the streams it dials.
type countingTransport struct {
	Transport
	frames atomic.Int64
	reqs   atomic.Int64
}

func (ct *countingTransport) Dial(ctx context.Context, addr string) (Stream, error) {
	s, err := ct.Transport.Dial(ctx, addr)
	if err != nil {
		return nil, err
	}
	return &countingStream{
		Stream: s,
		ct:     ct,
	}, nil
}

type countingStream struct {
	Stream
	ct *countingTransport
}

func (cs *countingStream) Send(m Message) error {
	if f, ok := m.(RequestFrame); ok {
		cs.ct.frames.Add(1)
		cs.ct.reqs.Add(int64(len(f.Reqs)))
	}
	return cs.Stream.Send(m)
}

// startAnswerNode listens at name on the network.  it answers a table
// request with a table of one shard whose primary is name, and every request
// frame with one empty acquire answer per request.  with a gate it answers no
// request frame before the gate is closed.  it has no store, no timer and no
// other goroutine, so a test can run it on the clock of synctest.
func startAnswerNode(t *testing.T, net *MemNetwork, name string, gate chan struct{}) {
	t.Helper()
	tbl := &Table{}
	require.NoError(t, tbl.Apply(RegisterNode{
		ID:     name,
		Addr:   name,
		BootID: "boot",
	}))
	require.NoError(t, tbl.Apply(Init{
		Shards: 1,
		RF:     1,
		Nodes:  []string{name},
	}))
	ln, err := net.Transport(name).Listen(name, func(s Stream) {
		defer s.Close()
		for {
			m, err := s.Recv()
			if err != nil {
				return
			}
			switch f := m.(type) {
			case TableRequest:
				_ = s.Send(TableReply{Table: tbl})
				return
			case RequestFrame:
				if gate != nil {
					<-gate
				}
				resps := make([]Response, len(f.Reqs))
				for i := range f.Reqs {
					resps[i] = Response{
						ID:      f.Reqs[i].ID,
						Acquire: &constraintapi.CapacityAcquireResponse{},
					}
				}
				if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
					return
				}
			}
		}
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
}

func TestClientFramesCarryManyRequestsUnderLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const streams, inFlight, callers = 2, 2, 200
		net := NewMemNetwork()
		gate := make(chan struct{})
		startAnswerNode(t, net, "n0", gate)
		tr := &countingTransport{Transport: net.Transport("client")}
		cl, err := NewClient(ClientConfig{
			Transport:      tr,
			Seeds:          []string{"n0"},
			StreamsPerNode: streams,
			MaxInFlight:    inFlight,
		})
		require.NoError(t, err)
		defer cl.Close()

		var wg sync.WaitGroup
		errc := make(chan error, callers)
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := cl.Acquire(context.Background(), &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()}); err != nil {
					errc <- err
				}
			}()
		}

		// Wait returns when every caller is queued and waits for its answer.
		// the node has answered nothing.  the checks run after the gate is
		// open, so a failed check leaves no goroutine blocked.
		synctest.Wait()
		unanswered := tr.frames.Load()
		close(gate)
		wg.Wait()
		close(errc)
		for err := range errc {
			require.NoError(t, err)
		}

		// no stream sent more frames than it may have in flight.
		require.LessOrEqual(t, unanswered, int64(streams*inFlight))
		// the first answer on a stream lets its writer send one more frame.
		// that frame carries every request that queued in the meantime.
		frames, reqs := tr.frames.Load(), tr.reqs.Load()
		require.Equal(t, int64(callers), reqs)
		require.LessOrEqual(t, frames, int64(streams*(inFlight+1)))
		require.Greater(t, float64(reqs)/float64(frames), 1.0)
	})
}

func TestClientAnswersALoneCallerAfterOneRoundTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const calls = 100
		net := NewMemNetwork()
		startAnswerNode(t, net, "n0", nil)
		tr := &countingTransport{Transport: net.Transport("client")}
		cl, err := NewClient(ClientConfig{
			Transport: tr,
			Seeds:     []string{"n0"},
		})
		require.NoError(t, err)
		defer cl.Close()

		ctx := context.Background()
		req := &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()}
		// the first call fetches the table and dials a stream.
		_, err = cl.Acquire(ctx, req)
		require.NoError(t, err)

		frames, start := tr.frames.Load(), time.Now()
		for range calls {
			_, err = cl.Acquire(ctx, req)
			require.NoError(t, err)
		}
		// the clock of synctest moves only while every goroutine waits.  a
		// call that waited on a timer moves it.  a round trip on MemNetwork
		// does not.
		require.Zero(t, time.Since(start))
		// every request left at once, alone in its frame.
		require.Equal(t, int64(calls), tr.frames.Load()-frames)
		require.Equal(t, int64(calls+1), tr.reqs.Load())
	})
}

func TestClientConfigNeedsASeed(t *testing.T) {
	_, err := NewClient(ClientConfig{Transport: NewMemNetwork().Transport("x")})
	require.Error(t, err)
	_, err = NewClient(ClientConfig{Seeds: []string{"n0"}})
	require.Error(t, err)
}

func TestClientCodecForceReleaseSemaphores(t *testing.T) {
	account := uuid.New()
	lease := ulid.Make()
	for _, force := range []bool{false, true} {
		in := RequestFrame{Reqs: []Request{{
			ID: 1,
			Op: OpRelease,
			Release: &constraintapi.CapacityReleaseRequest{
				IdempotencyKey:         "rel-force",
				AccountID:              account,
				LeaseID:                lease,
				Source:                 ledgerSource(),
				CommitLevel:            constraintapi.CommitLevelAll,
				ForceReleaseSemaphores: force,
			},
		}}}
		out, first, second := reencode(t, in)
		require.Equal(t, first, second)
		got := out.(RequestFrame)
		require.Len(t, got.Reqs, 1)
		require.Equal(t, force, got.Reqs[0].Release.ForceReleaseSemaphores)
	}
}

func TestClientCodecRejectsHugeCount(t *testing.T) {
	// Crafted RequestFrame with a huge count varint (1<<30) and a tiny payload.
	// Must fail immediately without OOMing.
	reqBody := binary.AppendUvarint(nil, 1<<30)
	reqWire := append([]byte{MessageIDClient, 1}, reqBody...)
	_, err := DecodeMessage(reqWire)
	require.Error(t, err)

	// Crafted ResponseFrame with ack=1 and huge count varint (1<<30).
	respBody := append([]byte{1}, binary.AppendUvarint(nil, 1<<30)...)
	respWire := append([]byte{MessageIDClient + 1, 1}, respBody...)
	_, err = DecodeMessage(respWire)
	require.Error(t, err)

	// Crafted RequestFrame where count fits 1-byte-per-entry but violates the
	// 18-byte minimum per Request entry.
	smallBuf := make([]byte, 100)
	n := binary.PutUvarint(smallBuf, 50)
	reqWire2 := append([]byte{MessageIDClient, 1}, smallBuf[:n+60]...)
	_, err = DecodeMessage(reqWire2)
	require.Error(t, err)
}

func TestClientCanceledCallerIsNotSent(t *testing.T) {
	net := NewMemNetwork()
	gate := make(chan struct{})

	tbl := &Table{}
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "boot"}))
	require.NoError(t, tbl.Apply(Init{Shards: 1, RF: 1, Nodes: []string{"n0"}}))

	var seenMu sync.Mutex
	seenKeys := map[string]bool{}
	firstArrived := make(chan struct{}, 1)

	ln, err := net.Transport("n0").Listen("n0", func(s Stream) {
		defer s.Close()
		for {
			m, err := s.Recv()
			if err != nil {
				return
			}
			switch f := m.(type) {
			case TableRequest:
				_ = s.Send(TableReply{Table: tbl})
				return
			case RequestFrame:
				select {
				case firstArrived <- struct{}{}:
				default:
				}
				<-gate
				resps := make([]Response, len(f.Reqs))
				seenMu.Lock()
				for i, q := range f.Reqs {
					if q.Acquire != nil {
						seenKeys[q.Acquire.IdempotencyKey] = true
					}
					resps[i] = Response{
						ID:      q.ID,
						Acquire: &constraintapi.CapacityAcquireResponse{},
					}
				}
				seenMu.Unlock()
				if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
					return
				}
			}
		}
	})
	require.NoError(t, err)
	defer ln.Close()

	cl, err := NewClient(ClientConfig{
		Transport:      net.Transport("client"),
		Seeds:          []string{"n0"},
		StreamsPerNode: 1,
		MaxInFlight:    1,
		RetryBackoff:   5 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	// Saturate the single in-flight frame so subsequent requests sit in st.queue.
	blockerDone := make(chan error, 1)
	go func() {
		_, err := cl.Acquire(context.Background(), &constraintapi.CapacityAcquireRequest{
			AccountID:      uuid.New(),
			IdempotencyKey: "blocker",
		})
		blockerDone <- err
	}()
	select {
	case <-firstArrived:
	case <-time.After(5 * time.Second):
		t.Fatal("blocker frame never reached server")
	}

	// Enqueue a request that cancels while sitting in st.queue.
	cancelCtx, cancel := context.WithCancel(context.Background())
	canceledDone := make(chan error, 1)
	go func() {
		_, err := cl.Acquire(cancelCtx, &constraintapi.CapacityAcquireRequest{
			AccountID:      uuid.New(),
			IdempotencyKey: "canceled-zombie",
		})
		canceledDone <- err
	}()

	// Wait until the canceled request is queued on the stream.
	eventually(t, 5*time.Second, func() bool {
		cn := (*cl.conns.Load())["n0"]
		if cn == nil {
			return false
		}
		st := cn.slots[0].st.Load()
		if st == nil {
			return false
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.queue) == 1
	}, "canceled request did not enter stream queue")

	cancel()
	require.ErrorIs(t, <-canceledDone, context.Canceled)

	// Enqueue a live request behind it so the queue drains when gate opens.
	liveDone := make(chan error, 1)
	go func() {
		_, err := cl.Acquire(context.Background(), &constraintapi.CapacityAcquireRequest{
			AccountID:      uuid.New(),
			IdempotencyKey: "live-after-cancel",
		})
		liveDone <- err
	}()

	close(gate)
	require.NoError(t, <-blockerDone)
	require.NoError(t, <-liveDone)

	seenMu.Lock()
	defer seenMu.Unlock()
	require.True(t, seenKeys["blocker"])
	require.True(t, seenKeys["live-after-cancel"])
	require.False(t, seenKeys["canceled-zombie"], "canceled caller's request must not be sent on the wire")
}

func TestClientBlackholedStreamFailsOverAndRefreshes(t *testing.T) {
	net := NewMemNetwork()
	tblV1 := &Table{}
	require.NoError(t, tblV1.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "b0"}))
	require.NoError(t, tblV1.Apply(RegisterNode{ID: "n1", Addr: "n1", BootID: "b1"}))
	require.NoError(t, tblV1.Apply(Init{Shards: 1, RF: 2, Nodes: []string{"n0", "n1"}}))

	// Ensure n0 is primary in v1.
	tblV2 := tblV1.Clone()
	oldPrimary := tblV1.Shards[0].Primary
	newPrimary := "n1"
	if oldPrimary == "n1" {
		newPrimary = "n0"
	}
	require.NoError(t, tblV2.Apply(ElectPrimary{
		Shard: 0,
		Epoch: tblV1.Shards[0].Epoch,
		Node:  newPrimary,
	}))

	var tablePtr atomic.Pointer[Table]
	tablePtr.Store(tblV1)

	var newPrimaryReqs atomic.Int32
	// Old primary answers normally until stalled (blackholed).
	serveNode := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					_ = s.Send(TableReply{Table: tablePtr.Load()})
					return
				case RequestFrame:
					if name == newPrimary {
						newPrimaryReqs.Add(int32(len(f.Reqs)))
					}
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						resps[i] = Response{
							ID:      q.ID,
							Acquire: &constraintapi.CapacityAcquireResponse{},
						}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serveNode("n0")
	serveNode("n1")

	cl, err := NewClient(ClientConfig{
		Transport:          net.Transport("client"),
		Seeds:              []string{oldPrimary, newPrimary},
		StreamsPerNode:     1,
		RetryBackoff:       5 * time.Millisecond,
		StreamStaleTimeout: 120 * time.Millisecond,
		// Disable fast-switch so this test specifically exercises
		// watchStreams / StreamStaleTimeout recovery.
		FastSwitchTimeout: -1,
	})
	require.NoError(t, err)
	defer cl.Close()

	// Warm table + stream to oldPrimary.
	_, err = cl.Acquire(context.Background(), &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.NoError(t, err)

	// Blackhole client <-> oldPrimary (messages hang, stream stays open) and
	// promote newPrimary in the table served by newPrimary.
	tablePtr.Store(tblV2)
	net.Stall("client", oldPrimary)

	// A caller whose deadline is shorter than StreamStaleTimeout hits the
	// blackholed stream and times out cleanly.
	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	_, ierr := cl.Acquire(shortCtx, &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	cancel()
	require.ErrorIs(t, ierr, context.DeadlineExceeded)

	// The next caller waits past StreamStaleTimeout; watchStreams fails the
	// blackholed stream, refreshes the table, and fails over to newPrimary.
	ctx, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	_, ierr = cl.Acquire(ctx, &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.NoError(t, ierr)
	require.Positive(t, newPrimaryReqs.Load(), "failover request must be served by newPrimary")
}

func TestClientShortDeadlineDoesNotPoisonRefresh(t *testing.T) {
	net := NewMemNetwork()
	tbl := &Table{}
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "b0"}))
	require.NoError(t, tbl.Apply(Init{Shards: 1, RF: 1, Nodes: []string{"n0"}}))

	// Delay replies from n0 by 40ms so a 5ms caller times out during refresh.
	net.SetDelay("client", "n0", 40*time.Millisecond)
	startAnswerNode(t, net, "n0", nil)

	cl, err := NewClient(ClientConfig{
		Transport:    net.Transport("client"),
		Seeds:        []string{"n0"},
		RetryBackoff: 200 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	// Short-deadline caller aborts before the 40ms table fetch finishes.
	shortCtx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	_, ierr := cl.Acquire(shortCtx, &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	cancel()
	require.ErrorIs(t, ierr, context.DeadlineExceeded)

	// Immediately follow with a healthy caller: the detached refresh completes
	// and populates the table without being poisoned by RetryBackoff=200ms.
	healthyCtx, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	_, ierr = cl.Acquire(healthyCtx, &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.NoError(t, ierr)
}

func TestMuxAcceptStopsTheProcessOnPanic(t *testing.T) {
	exited := make(chan int, 1)
	exitOnPanic = func(code int) { exited <- code }
	t.Cleanup(func() { exitOnPanic = os.Exit })

	net := NewMemNetwork()
	mux := NewMux()
	mux.Handle(TableRequest{}, func(first Message, s Stream) {
		panic("boom")
	})
	ln, err := net.Transport("srv").Listen("srv", mux.Accept)
	require.NoError(t, err)
	defer ln.Close()

	s, err := net.Transport("cli").Dial(context.Background(), "srv")
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Send(TableRequest{}))

	select {
	case code := <-exited:
		require.Equal(t, 2, code)
	case <-time.After(5 * time.Second):
		t.Fatal("a panic in a stream handler did not stop the process")
	}
}

// TestClientQueueFullIsOverload checks that a full queue to a slow primary
// gives ErrQueueFull.  the client must not report the primary as down.
func TestClientQueueFullIsOverload(t *testing.T) {
	net := NewMemNetwork()
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	startAnswerNode(t, net, "n0", gate)
	cl, err := NewClient(ClientConfig{
		Transport:      net.Transport("client"),
		Seeds:          []string{"n0"},
		StreamsPerNode: 1,
		MaxInFlight:    1,
		MaxFrame:       1,
		MaxQueue:       2,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cl.Close() })

	acquire := func(ctx context.Context) error {
		_, err := cl.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
			IdempotencyKey: "k",
			AccountID:      uuid.New(),
			Amount:         1,
		})
		return err
	}
	// one call goes out and waits at the gate, and two fill the queue.
	for range 3 {
		go func() { _ = acquire(context.Background()) }()
	}
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		err := acquire(ctx)
		return errors.Is(err, ErrQueueFull) && strings.Contains(err.Error(), "the primary is overloaded")
	}, 5*time.Second, 10*time.Millisecond)
}

func TestClientRefreshPrefersLiveTableAndPrunesRemovedConns(t *testing.T) {
	net := NewMemNetwork()
	tblV1 := &Table{
		Version: 1,
		RF:      2,
		Nodes: map[string]NodeInfo{
			"n0": {Addr: "n0", BootID: "b0"},
			"n1": {Addr: "n1", BootID: "b1"},
		},
		Shards: []ShardRow{{Nonce: 1, Epoch: 1, Term: 1, Primary: "n0", Replicas: []string{"n0", "n1"}, InSync: []string{"n0", "n1"}}},
	}
	tblV2 := &Table{
		Version: 2,
		RF:      1,
		Nodes: map[string]NodeInfo{
			"n1": {Addr: "n1", BootID: "b1"},
		},
		Shards: []ShardRow{{Nonce: 1, Epoch: 2, Term: 2, Primary: "n1", Replicas: []string{"n1"}, InSync: []string{"n1"}}},
	}

	var curTbl atomic.Pointer[Table]
	curTbl.Store(tblV1)

	serve := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					_ = s.Send(TableReply{Table: curTbl.Load()})
					return
				case RequestFrame:
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						resps[i] = Response{ID: q.ID, Acquire: &constraintapi.CapacityAcquireResponse{}}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serve("n0")
	serve("n1")
	// Three stalled static seeds that would exhaust the 3s refresh budget if
	// queried ahead of live cur.Nodes.
	for _, dead := range []string{"dead-seed-1", "dead-seed-2", "dead-seed-3"} {
		serve(dead)
		net.Stall("client", dead)
	}

	cl, err := NewClient(ClientConfig{
		Transport:      net.Transport("client"),
		Seeds:          []string{"dead-seed-1", "dead-seed-2", "dead-seed-3", "n0"},
		StreamsPerNode: 1,
		RetryBackoff:   5 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	// Seed initial table (v1) and open a stream to n0.
	cl.table.Store(tblV1)
	_, ierr := cl.Acquire(context.Background(), &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.NoError(t, ierr)
	require.Contains(t, *cl.conns.Load(), "n0")

	// Advance table to v2 (n0 removed), stall n0 so refresh must query live n1
	// ahead of the three dead static seeds, and verify refresh completes quickly
	// and prunes n0 from cl.conns.
	curTbl.Store(tblV2)
	net.Stall("client", "n0")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cl.doRefresh(ctx, "", "n0", tblV1)

	got := cl.table.Load()
	require.Equal(t, uint64(2), got.Version, "refresh should query live cur.Nodes before dead static seeds")
	require.NotContains(t, *cl.conns.Load(), "n0", "removed node address should be pruned from conns")
}

func TestClientFastSwitchFailsOverOnBlackholedPrimary(t *testing.T) {
	net := NewMemNetwork()
	tblV1 := &Table{}
	require.NoError(t, tblV1.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "b0"}))
	require.NoError(t, tblV1.Apply(RegisterNode{ID: "n1", Addr: "n1", BootID: "b1"}))
	require.NoError(t, tblV1.Apply(Init{Shards: 1, RF: 2, Nodes: []string{"n0", "n1"}}))

	oldPrimary := tblV1.Shards[0].Primary
	newPrimary := "n1"
	if oldPrimary == "n1" {
		newPrimary = "n0"
	}
	tblV2 := tblV1.Clone()
	require.NoError(t, tblV2.Apply(ElectPrimary{
		Shard: 0,
		Epoch: tblV1.Shards[0].Epoch,
		Node:  newPrimary,
	}))

	var tablePtr atomic.Pointer[Table]
	tablePtr.Store(tblV1)

	var newPrimaryReqs atomic.Int32
	serveNode := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					_ = s.Send(TableReply{Table: tablePtr.Load()})
					return
				case RequestFrame:
					if name == newPrimary {
						newPrimaryReqs.Add(int32(len(f.Reqs)))
					}
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						resps[i] = Response{ID: q.ID, Acquire: &constraintapi.CapacityAcquireResponse{}}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serveNode("n0")
	serveNode("n1")

	cl, err := NewClient(ClientConfig{
		Transport:          net.Transport("client"),
		Seeds:              []string{oldPrimary, newPrimary},
		StreamsPerNode:     1,
		RetryBackoff:       5 * time.Millisecond,
		StreamStaleTimeout: 5 * time.Second,
		FastSwitchTimeout:  25 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	// Warm table and stream to oldPrimary.
	_, ierr := cl.Acquire(context.Background(), &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.NoError(t, ierr)

	// Blackhole oldPrimary and elect newPrimary in the table.
	tablePtr.Store(tblV2)
	net.Stall("client", oldPrimary)

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, ierr = cl.Acquire(ctx, &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.NoError(t, ierr)
	require.Less(t, time.Since(start), 200*time.Millisecond, "fast-switch must fail over well before StreamStaleTimeout")
	require.Equal(t, int32(1), newPrimaryReqs.Load())
	require.Equal(t, int64(1), cl.metrics.retries[retryFastSwitch].Load())
}

func TestClientFastSwitchHedgesReadsToFollower(t *testing.T) {
	net := NewMemNetwork()
	tbl := &Table{}
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "b0"}))
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n1", Addr: "n1", BootID: "b1"}))
	require.NoError(t, tbl.Apply(Init{Shards: 1, RF: 2, Nodes: []string{"n0", "n1"}}))

	primary := tbl.Shards[0].Primary
	follower := "n1"
	if primary == "n1" {
		follower = "n0"
	}

	var primaryDelay atomic.Int64
	var followerChecks, followerAcquires atomic.Int32
	serveNode := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					_ = s.Send(TableReply{Table: tbl})
					return
				case RequestFrame:
					if name == primary {
						if d := time.Duration(primaryDelay.Load()); d > 0 {
							time.Sleep(d)
						}
					}
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						switch q.Op {
						case OpCheck:
							if name == follower {
								followerChecks.Add(1)
							}
							resps[i] = Response{ID: q.ID, Check: &constraintapi.CapacityCheckResponse{AvailableCapacity: 7}}
						case OpAcquire:
							if name == follower {
								followerAcquires.Add(1)
							}
							resps[i] = Response{ID: q.ID, Acquire: &constraintapi.CapacityAcquireResponse{}}
						}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serveNode("n0")
	serveNode("n1")

	cl, err := NewClient(ClientConfig{
		Transport:         net.Transport("client"),
		Seeds:             []string{primary, follower},
		StreamsPerNode:    1,
		RetryBackoff:      5 * time.Millisecond,
		FastSwitchTimeout: 25 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	// Warm table + primary stream.
	_, uerr, ierr := cl.Check(context.Background(), &constraintapi.CapacityCheckRequest{AccountID: uuid.New()})
	require.NoError(t, uerr)
	require.NoError(t, ierr)

	// Make primary slow (150ms); primary does NOT change in the table.
	primaryDelay.Store(int64(150 * time.Millisecond))

	// Read-only Check hedges to the follower after 25ms.
	start := time.Now()
	resp, uerr, ierr := cl.Check(context.Background(), &constraintapi.CapacityCheckRequest{AccountID: uuid.New()})
	require.NoError(t, uerr)
	require.NoError(t, ierr)
	require.Equal(t, 7, resp.AvailableCapacity)
	require.Less(t, time.Since(start), 120*time.Millisecond, "slow Check should hedge to follower")
	require.Equal(t, int32(1), followerChecks.Load())

	// Mutation (Acquire) must NOT hedge to a follower when primary did not move.
	_, ierr = cl.Acquire(context.Background(), &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.NoError(t, ierr)
	require.Zero(t, followerAcquires.Load(), "mutations must not hedge to a non-primary")
}

func TestClientFastSwitchOnlyFiresOnce(t *testing.T) {
	net := NewMemNetwork()
	tblV1 := &Table{}
	require.NoError(t, tblV1.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "b0"}))
	require.NoError(t, tblV1.Apply(RegisterNode{ID: "n1", Addr: "n1", BootID: "b1"}))
	require.NoError(t, tblV1.Apply(RegisterNode{ID: "n2", Addr: "n2", BootID: "b2"}))
	require.NoError(t, tblV1.Apply(Init{Shards: 1, RF: 3, Nodes: []string{"n0", "n1", "n2"}}))

	oldPrimary := tblV1.Shards[0].Primary
	other := make([]string, 0, 2)
	for _, n := range []string{"n0", "n1", "n2"} {
		if n != oldPrimary {
			other = append(other, n)
		}
	}
	newPrimary, helper := other[0], other[1]

	tblV2 := tblV1.Clone()
	require.NoError(t, tblV2.Apply(ElectPrimary{
		Shard: 0,
		Epoch: tblV1.Shards[0].Epoch,
		Node:  newPrimary,
	}))

	var tablePtr atomic.Pointer[Table]
	tablePtr.Store(tblV1)

	serveNode := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					_ = s.Send(TableReply{Table: tablePtr.Load()})
					return
				case RequestFrame:
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						resps[i] = Response{ID: q.ID, Acquire: &constraintapi.CapacityAcquireResponse{}}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serveNode(oldPrimary)
	serveNode(newPrimary)
	serveNode(helper)

	cl, err := NewClient(ClientConfig{
		Transport:          net.Transport("client"),
		Seeds:              []string{oldPrimary, newPrimary, helper},
		StreamsPerNode:     1,
		RetryBackoff:       5 * time.Millisecond,
		StreamStaleTimeout: 5 * time.Second,
		FastSwitchTimeout:  20 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	_, ierr := cl.Acquire(context.Background(), &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.NoError(t, ierr)

	// Stall both oldPrimary and newPrimary while helper serves tblV2.
	tablePtr.Store(tblV2)
	net.Stall("client", oldPrimary)
	net.Stall("client", newPrimary)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, ierr = cl.Acquire(ctx, &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.ErrorIs(t, ierr, context.DeadlineExceeded)
	require.Equal(t, int64(1), cl.metrics.retries[retryFastSwitch].Load(), "fast-switch must fire at most once per call")
}

func TestClientFollowsNotPrimaryHintWithoutBackoff(t *testing.T) {
	net := NewMemNetwork()
	tbl := &Table{}
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "b0"}))
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n1", Addr: "n1", BootID: "b1"}))
	require.NoError(t, tbl.Apply(Init{Shards: 1, RF: 2, Nodes: []string{"n0", "n1"}}))

	oldPrimary := tbl.Shards[0].Primary
	newPrimary := "n1"
	if oldPrimary == "n1" {
		newPrimary = "n0"
	}

	var oldHits, newHits atomic.Int32
	serveNode := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					// Intentionally keep serving stale v1 so the caller must
					// rely on the NotPrimary hint rather than a newer table.
					_ = s.Send(TableReply{Table: tbl})
					return
				case RequestFrame:
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						if name == oldPrimary {
							oldHits.Add(1)
							resps[i] = Response{
								ID: q.ID,
								Err: &ResponseError{
									Retryable:  true,
									NotPrimary: &NotPrimaryError{Primary: newPrimary, Addr: newPrimary},
								},
							}
						} else {
							newHits.Add(1)
							resps[i] = Response{ID: q.ID, Acquire: &constraintapi.CapacityAcquireResponse{}}
						}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serveNode("n0")
	serveNode("n1")

	cl, err := NewClient(ClientConfig{
		Transport:    net.Transport("client"),
		Seeds:        []string{oldPrimary, newPrimary},
		RetryBackoff: 200 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	cl.table.Store(tbl)
	start := time.Now()
	_, ierr := cl.Acquire(context.Background(), &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.NoError(t, ierr)
	require.Less(t, time.Since(start), 100*time.Millisecond, "explicit NotPrimary hint should bypass 200ms RetryBackoff")
	require.Equal(t, int32(1), oldHits.Load())
	require.Equal(t, int32(1), newHits.Load())
}

func TestClientParallelRefreshBypassesDeadPeers(t *testing.T) {
	net := NewMemNetwork()
	tblV1 := &Table{
		Version: 1,
		RF:      3,
		Nodes: map[string]NodeInfo{
			"dead-1": {Addr: "dead-1", BootID: "b1"},
			"dead-2": {Addr: "dead-2", BootID: "b2"},
			"alive":  {Addr: "alive", BootID: "b3"},
		},
		Shards: []ShardRow{{Nonce: 1, Epoch: 1, Term: 1, Primary: "dead-1", Replicas: []string{"dead-1", "dead-2", "alive"}, InSync: []string{"dead-1", "dead-2", "alive"}}},
	}
	tblV2 := &Table{
		Version: 2,
		RF:      3,
		Nodes:   tblV1.Nodes,
		Shards:  []ShardRow{{Nonce: 1, Epoch: 2, Term: 2, Primary: "alive", Replicas: []string{"dead-1", "dead-2", "alive"}, InSync: []string{"alive"}}},
	}

	serve := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				if _, ok := m.(TableRequest); ok {
					_ = s.Send(TableReply{Table: tblV2})
					return
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serve("dead-1")
	serve("dead-2")
	serve("alive")
	net.Stall("client", "dead-1")
	net.Stall("client", "dead-2")

	cl, err := NewClient(ClientConfig{
		Transport:    net.Transport("client"),
		Seeds:        []string{"dead-1", "dead-2", "alive"},
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cl.doRefresh(ctx, "", "", tblV1)

	require.Equal(t, uint64(2), cl.table.Load().Version)
	require.Less(t, time.Since(start), 200*time.Millisecond, "parallel wave refresh must not block 1s per dead peer")
}

func TestClientHedgeBudgetPreventsReadStorm(t *testing.T) {
	net := NewMemNetwork()
	tbl := &Table{}
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "b0"}))
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n1", Addr: "n1", BootID: "b1"}))
	require.NoError(t, tbl.Apply(Init{Shards: 1, RF: 2, Nodes: []string{"n0", "n1"}}))

	primary := tbl.Shards[0].Primary
	follower := "n1"
	if primary == "n1" {
		follower = "n0"
	}

	var followerReqs atomic.Int32
	serveNode := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					_ = s.Send(TableReply{Table: tbl})
					return
				case RequestFrame:
					if name == follower {
						followerReqs.Add(int32(len(f.Reqs)))
					}
					// Simulate cluster-wide slowdown (> FastSwitchTimeout).
					time.Sleep(45 * time.Millisecond)
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						resps[i] = Response{ID: q.ID, Check: &constraintapi.CapacityCheckResponse{AvailableCapacity: 3}}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serveNode("n0")
	serveNode("n1")

	cl, err := NewClient(ClientConfig{
		Transport:         net.Transport("client"),
		Seeds:             []string{primary, follower},
		StreamsPerNode:    2,
		RetryBackoff:      5 * time.Millisecond,
		FastSwitchTimeout: 15 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	cl.table.Store(tbl)

	// Fire 40 concurrent slow reads across the whole cluster.  With initial
	// budget 50 and cost 10, at most 5 burst hedges + ~4 refilled hedges may
	// fire rather than all 40 doubling cluster traffic.
	const total = 40
	var wg sync.WaitGroup
	wg.Add(total)
	for range total {
		go func() {
			defer wg.Done()
			_, uerr, ierr := cl.Check(context.Background(), &constraintapi.CapacityCheckRequest{AccountID: uuid.New()})
			require.NoError(t, uerr)
			require.NoError(t, ierr)
		}()
	}
	wg.Wait()

	hedges := followerReqs.Load()
	require.Positive(t, hedges, "budget should allow initial tail hedges")
	require.LessOrEqual(t, hedges, int32(10), "hedge budget must cap speculative read amplification under slowdown")
}

func TestServerStreamWriterPiggybacksAckAndFlushesStalled(t *testing.T) {
	net := NewMemNetwork()
	accepted := make(chan Stream, 1)
	ln, err := net.Transport("srv").Listen("srv", func(s Stream) {
		accepted <- s
	})
	require.NoError(t, err)
	defer ln.Close()

	cli, err := net.Transport("cli").Dial(context.Background(), "srv")
	require.NoError(t, err)
	defer cli.Close()
	srv := <-accepted
	defer srv.Close()

	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newStreamWriter(srv, cancel)
	defer w.close()

	// Fast shard completion: Ack and response piggyback into a single frame.
	w.enqueue(nil, true)
	w.enqueue([]Response{{ID: 42, Acquire: &constraintapi.CapacityAcquireResponse{}}}, false)

	m, err := cli.Recv()
	require.NoError(t, err)
	f, ok := m.(ResponseFrame)
	require.True(t, ok)
	require.True(t, f.Ack, "Ack must piggyback onto fast shard response")
	require.Len(t, f.Resps, 1)
	require.Equal(t, uint64(42), f.Resps[0].ID)

	// Stalled shard: no response arrives, so Ack-only frame flushes after ackDeferDelay.
	w.enqueue(nil, true)
	m, err = cli.Recv()
	require.NoError(t, err)
	f, ok = m.(ResponseFrame)
	require.True(t, ok)
	require.True(t, f.Ack, "stalled frame must still receive Ack")
	require.Empty(t, f.Resps)
}

type blockingSendStream struct {
	block chan struct{}
}

func (b *blockingSendStream) Send(Message) error {
	<-b.block
	return ErrStreamClosed
}

func (b *blockingSendStream) Recv() (Message, error) { return nil, ErrStreamClosed }
func (b *blockingSendStream) Close() error           { return nil }

func TestServerStreamWriterCancelsWhenQueueOverflows(t *testing.T) {
	st := &blockingSendStream{block: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		close(st.block)
		cancel()
	}()
	w := newStreamWriter(st, cancel)

	// Put writer into its blocking Send call.
	w.enqueue([]Response{{ID: 1}}, true)
	eventually(t, time.Second, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.resps) == 0 && w.pendingAcks == 0
	}, "writer did not start sending initial frame")

	// Exceed maxWriterQueuedResps while Send is blocked; writer must cancel
	// the stream and drop buffered replies rather than growing without bound.
	chunk := make([]Response, 1024)
	for range (maxWriterQueuedResps / len(chunk)) + 2 {
		w.enqueue(chunk, false)
	}
	require.ErrorIs(t, ctx.Err(), context.Canceled, "overflowing streamWriter must cancel the stream")
	w.mu.Lock()
	require.True(t, w.closed)
	require.Empty(t, w.resps)
	w.mu.Unlock()
}

func TestClientFastSwitchReadHedgesOnBlackholedPrimarySameVersion(t *testing.T) {
	net := NewMemNetwork()
	tbl := &Table{}
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "b0"}))
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n1", Addr: "n1", BootID: "b1"}))
	require.NoError(t, tbl.Apply(Init{Shards: 1, RF: 2, Nodes: []string{"n0", "n1"}}))

	primary := tbl.Shards[0].Primary
	follower := "n1"
	if primary == "n1" {
		follower = "n0"
	}

	var followerChecks atomic.Int32
	serveNode := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					// Both nodes have the same table version; failover has not happened yet.
					_ = s.Send(TableReply{Table: tbl})
					return
				case RequestFrame:
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						if name == follower {
							followerChecks.Add(1)
						}
						resps[i] = Response{ID: q.ID, Check: &constraintapi.CapacityCheckResponse{AvailableCapacity: 9}}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serveNode("n0")
	serveNode("n1")

	cl, err := NewClient(ClientConfig{
		Transport:          net.Transport("client"),
		Seeds:              []string{primary, follower},
		StreamsPerNode:     1,
		RetryBackoff:       5 * time.Millisecond,
		StreamStaleTimeout: 5 * time.Second,
		FastSwitchTimeout:  25 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	// Warm table + established stream to primary.
	_, uerr, ierr := cl.Check(context.Background(), &constraintapi.CapacityCheckRequest{AccountID: uuid.New()})
	require.NoError(t, uerr)
	require.NoError(t, ierr)

	// Blackhole primary while follower still serves the same table version.
	net.Stall("client", primary)

	// Read with a 250ms deadline must hedge to the healthy follower quickly
	// instead of waiting 1s on doRefresh probing the blackholed primary.
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	resp, uerr, ierr := cl.Check(ctx, &constraintapi.CapacityCheckRequest{AccountID: uuid.New()})
	require.NoError(t, uerr)
	require.NoError(t, ierr)
	require.Equal(t, 9, resp.AvailableCapacity)
	require.Less(t, time.Since(start), 150*time.Millisecond)
	require.Equal(t, int32(1), followerChecks.Load())
}

func TestClientNotPrimaryHintDoesNotPingPongWithoutBackoff(t *testing.T) {
	net := NewMemNetwork()
	tbl := &Table{}
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "b0"}))
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n1", Addr: "n1", BootID: "b1"}))
	require.NoError(t, tbl.Apply(Init{Shards: 1, RF: 2, Nodes: []string{"n0", "n1"}}))

	var totalHits atomic.Int32
	serveNode := func(name, other string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					_ = s.Send(TableReply{Table: tbl})
					return
				case RequestFrame:
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						totalHits.Add(1)
						resps[i] = Response{
							ID: q.ID,
							Err: &ResponseError{
								Retryable:  true,
								NotPrimary: &NotPrimaryError{Primary: other, Addr: other},
							},
						}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serveNode("n0", "n1")
	serveNode("n1", "n0")

	cl, err := NewClient(ClientConfig{
		Transport:         net.Transport("client"),
		Seeds:             []string{"n0", "n1"},
		RetryBackoff:      50 * time.Millisecond,
		FastSwitchTimeout: -1,
	})
	require.NoError(t, err)
	defer cl.Close()

	cl.table.Store(tbl)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, ierr := cl.Acquire(ctx, &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.ErrorIs(t, ierr, context.DeadlineExceeded)
	// First attempt hits A, one immediate redirect hits B, then subsequent
	// retries must enter backoff rather than spinning A -> B -> A.
	require.LessOrEqual(t, totalHits.Load(), int32(10), "A -> B -> A hints must not spin without backoff")
}

func TestClientFastSwitchReadUsesRefreshedPrimaryAfterFailedHedge(t *testing.T) {
	net := NewMemNetwork()
	tblV1 := &Table{
		Version: 1,
		RF:      3,
		Nodes: map[string]NodeInfo{
			"n0": {Addr: "n0", BootID: "b0"},
			"n1": {Addr: "n1", BootID: "b1"},
			"n2": {Addr: "n2", BootID: "b2"},
		},
		Shards: []ShardRow{{
			Nonce:    1,
			Epoch:    1,
			Term:     1,
			Primary:  "n0",
			Replicas: []string{"n0", "n1", "n2"},
			InSync:   []string{"n0", "n1"}, // only n1 is in-sync in v1 so immediate hedge picks n1
		}},
	}
	tblV2 := &Table{
		Version: 2,
		RF:      3,
		Nodes:   tblV1.Nodes,
		Shards: []ShardRow{{
			Nonce:    1,
			Epoch:    2,
			Term:     2,
			Primary:  "n2",
			Replicas: []string{"n0", "n1", "n2"},
			InSync:   []string{"n2"},
		}},
	}

	var curTbl atomic.Pointer[Table]
	curTbl.Store(tblV1)

	var n2Checks atomic.Int32
	serveNode := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					// Delay table reply slightly so n1's failed hedge returns before refresh finishes.
					if name == "n2" {
						time.Sleep(15 * time.Millisecond)
					}
					_ = s.Send(TableReply{Table: curTbl.Load()})
					return
				case RequestFrame:
					if name == "n1" {
						// Fail the hedged read on n1 by dropping the stream.
						return
					}
					if name == "n2" {
						n2Checks.Add(int32(len(f.Reqs)))
					}
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						resps[i] = Response{ID: q.ID, Check: &constraintapi.CapacityCheckResponse{AvailableCapacity: 11}}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serveNode("n0")
	serveNode("n1")
	serveNode("n2")

	cl, err := NewClient(ClientConfig{
		Transport:          net.Transport("client"),
		Seeds:              []string{"n0", "n1", "n2"},
		StreamsPerNode:     1,
		RetryBackoff:       5 * time.Millisecond,
		StreamStaleTimeout: 5 * time.Second,
		FastSwitchTimeout:  20 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	cl.table.Store(tblV1)
	// Warm established stream to n0.
	_, uerr, ierr := cl.Check(context.Background(), &constraintapi.CapacityCheckRequest{AccountID: uuid.New()})
	require.NoError(t, uerr)
	require.NoError(t, ierr)

	// Blackhole n0, elect n2 in tblV2, and keep n1 dropping request streams.
	curTbl.Store(tblV2)
	net.Stall("client", "n0")

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	resp, uerr, ierr := cl.Check(ctx, &constraintapi.CapacityCheckRequest{AccountID: uuid.New()})
	require.NoError(t, uerr)
	require.NoError(t, ierr)
	require.Equal(t, 11, resp.AvailableCapacity)
	require.Equal(t, int32(1), n2Checks.Load(), "must route to refreshed primary n2 after n1 hedge fails")
}

func TestClientLosingHedgeDoesNotReadCallerMutatedRequest(t *testing.T) {
	net := NewMemNetwork()
	tbl := &Table{}
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "b0"}))
	require.NoError(t, tbl.Apply(RegisterNode{ID: "n1", Addr: "n1", BootID: "b1"}))
	require.NoError(t, tbl.Apply(Init{Shards: 1, RF: 2, Nodes: []string{"n0", "n1"}}))

	primary := tbl.Shards[0].Primary
	follower := "n1"
	if primary == "n1" {
		follower = "n0"
	}

	origAccount := uuid.New()
	replacementAccount := uuid.New()

	primaryGate := make(chan struct{})
	followerArrived := make(chan struct{}, 1)
	followerGate := make(chan struct{})
	followerAccount := make(chan uuid.UUID, 1)

	serveNode := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					_ = s.Send(TableReply{Table: tbl})
					return
				case RequestFrame:
					if name == primary {
						<-primaryGate
					} else {
						select {
						case followerArrived <- struct{}{}:
						default:
						}
						<-followerGate
						if len(f.Reqs) > 0 && f.Reqs[0].Check != nil {
							followerAccount <- f.Reqs[0].Check.AccountID
						}
					}
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						resps[i] = Response{ID: q.ID, Check: &constraintapi.CapacityCheckResponse{AvailableCapacity: 5}}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serveNode("n0")
	serveNode("n1")

	cl, err := NewClient(ClientConfig{
		Transport:         net.Transport("client"),
		Seeds:             []string{primary, follower},
		StreamsPerNode:    1,
		RetryBackoff:      5 * time.Millisecond,
		FastSwitchTimeout: 15 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()
	cl.table.Store(tbl)

	req := &constraintapi.CapacityCheckRequest{AccountID: origAccount}
	done := make(chan error, 1)
	go func() {
		_, uerr, ierr := cl.Check(context.Background(), req)
		if uerr != nil {
			done <- uerr
			return
		}
		done <- ierr
	}()

	// Wait until the hedged attempt reaches the follower, then let the primary
	// win and return to the caller.
	select {
	case <-followerArrived:
	case <-time.After(2 * time.Second):
		t.Fatal("hedged check never reached follower")
	}
	close(primaryGate)
	require.NoError(t, <-done)

	// Caller immediately mutates and reuses req after Check returned.
	req.AccountID = replacementAccount
	close(followerGate)

	select {
	case got := <-followerAccount:
		require.Equal(t, origAccount, got, "losing hedge must observe original request snapshot, not caller's mutated req")
	case <-time.After(2 * time.Second):
		t.Fatal("follower did not report observed account ID")
	}
}

func TestServerStreamWriterCloseDiscardsQueuedOnClosedStream(t *testing.T) {
	st := &blockingSendStream{block: make(chan struct{})}
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newStreamWriter(st, cancel)

	// Block writer in Send, queue more responses behind it, then unblock Send
	// (simulating s.Close() before writer.close()) and ensure close returns
	// immediately without attempting another Send for queued replies.
	w.enqueue([]Response{{ID: 1}}, true)
	eventually(t, time.Second, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.resps) == 0
	}, "writer did not start initial Send")

	w.enqueue([]Response{{ID: 2}}, true)
	close(st.block)
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.close()
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("writer.close() hung")
	}
}

func TestClientFastSwitchWakesWhenTableAdvancesAfterRefresh(t *testing.T) {
	net := NewMemNetwork()
	tblV1 := &Table{}
	require.NoError(t, tblV1.Apply(RegisterNode{ID: "n0", Addr: "n0", BootID: "b0"}))
	require.NoError(t, tblV1.Apply(RegisterNode{ID: "n1", Addr: "n1", BootID: "b1"}))
	require.NoError(t, tblV1.Apply(Init{Shards: 1, RF: 2, Nodes: []string{"n0", "n1"}}))

	oldPrimary := tblV1.Shards[0].Primary
	newPrimary := "n1"
	if oldPrimary == "n1" {
		newPrimary = "n0"
	}
	tblV2 := tblV1.Clone()
	require.NoError(t, tblV2.Apply(ElectPrimary{
		Shard: 0,
		Epoch: tblV1.Shards[0].Epoch,
		Node:  newPrimary,
	}))

	var tablePtr atomic.Pointer[Table]
	tablePtr.Store(tblV1)

	var newPrimaryReqs atomic.Int32
	serveNode := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				switch f := m.(type) {
				case TableRequest:
					_ = s.Send(TableReply{Table: tablePtr.Load()})
					return
				case RequestFrame:
					if name == newPrimary {
						newPrimaryReqs.Add(int32(len(f.Reqs)))
					}
					resps := make([]Response, len(f.Reqs))
					for i, q := range f.Reqs {
						resps[i] = Response{ID: q.ID, Acquire: &constraintapi.CapacityAcquireResponse{}}
					}
					if err := s.Send(ResponseFrame{Ack: true, Resps: resps}); err != nil {
						return
					}
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serveNode("n0")
	serveNode("n1")

	cl, err := NewClient(ClientConfig{
		Transport:          net.Transport("client"),
		Seeds:              []string{oldPrimary, newPrimary},
		StreamsPerNode:     1,
		RetryBackoff:       5 * time.Millisecond,
		StreamStaleTimeout: 5 * time.Second,
		FastSwitchTimeout:  20 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	// Warm established stream to oldPrimary.
	_, ierr := cl.Acquire(context.Background(), &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.NoError(t, ierr)

	// Blackhole oldPrimary while table is STILL v1 so the initial fastSwitch
	// refresh completes with v1 (pre-failover).
	net.Stall("client", oldPrimary)

	// After 60ms (past fastSwitch + pre-failover refresh, well before 5s
	// StreamStaleTimeout), advance the table to v2 via storeTable.
	go func() {
		time.Sleep(60 * time.Millisecond)
		tablePtr.Store(tblV2)
		cl.storeTable(tblV2)
	}()

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, ierr = cl.Acquire(ctx, &constraintapi.CapacityAcquireRequest{AccountID: uuid.New()})
	require.NoError(t, ierr)
	require.Less(t, time.Since(start), 300*time.Millisecond, "stalled fastSwitch caller must wake immediately when table advances")
	require.Equal(t, int32(1), newPrimaryReqs.Load())
}

func TestClientDoRefreshSkipsDeadSeedsWhenLiveAnswered(t *testing.T) {
	net := NewMemNetwork()
	tblV1 := &Table{
		Version: 1,
		RF:      2,
		Nodes: map[string]NodeInfo{
			"n0": {Addr: "n0", BootID: "b0"},
			"n1": {Addr: "n1", BootID: "b1"},
		},
		Shards: []ShardRow{{Nonce: 1, Epoch: 1, Term: 1, Primary: "n0", Replicas: []string{"n0", "n1"}, InSync: []string{"n0", "n1"}}},
	}

	serve := func(name string) {
		ln, err := net.Transport(name).Listen(name, func(s Stream) {
			defer s.Close()
			for {
				m, err := s.Recv()
				if err != nil {
					return
				}
				if _, ok := m.(TableRequest); ok {
					_ = s.Send(TableReply{Table: tblV1})
					return
				}
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
	}
	serve("n0")
	serve("n1")
	serve("dead-seed")
	net.Stall("client", "n0")
	net.Stall("client", "dead-seed")

	cl, err := NewClient(ClientConfig{
		Transport:    net.Transport("client"),
		Seeds:        []string{"dead-seed", "n0"},
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	defer cl.Close()

	// n1 answers v1 (same version); doRefresh must NOT probe dead-seed for 1s.
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cl.doRefresh(ctx, "", "n0", tblV1)
	require.Less(t, time.Since(start), 150*time.Millisecond, "doRefresh must skip dead static seeds once a live peer answered")
}
