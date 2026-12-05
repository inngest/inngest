package ssqueue_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution/debounce"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/queue/ssqueue"
	"github.com/inngest/inngest/pkg/execution/singleton"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/util/errs"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func makeItem(acctID, envID, fnID uuid.UUID, runID ulid.ULID, jobID string, kind string) queue.Item {
	id := jobID
	maxAtts := 3
	return queue.Item{
		JobID:       &id,
		WorkspaceID: envID,
		Kind:        kind,
		MaxAttempts: &maxAtts,
		Identifier: state.Identifier{
			AccountID:   acctID,
			WorkspaceID: envID,
			AppID:       envID,
			WorkflowID:  fnID,
			RunID:       runID,
		},
		Payload: queue.PayloadEdge{
			Edge: inngest.Edge{Incoming: "step-a", Outgoing: "step-b"},
		},
	}
}

func makeTestProcessor(t *testing.T, shard *ssqueue.Shard, qopts ...queue.QueueOpt) queue.QueueProcessor {
	t.Helper()
	reg, err := queue.NewSingleShardRegistry(shard)
	require.NoError(t, err)
	baseOpts := []queue.QueueOpt{
		queue.WithNumWorkers(4),
		queue.WithRunMode(queue.QueueRunMode{
			Sequential: false,
			Scavenger:  false,
			Partition:  true,
		}),
	}
	baseOpts = append(baseOpts, qopts...)
	qp, err := queue.New(context.Background(), "test-ssqueue", reg, baseOpts...)
	require.NoError(t, err)
	return qp
}

func TestShadowNoopReturnsErrShadowUnsupported(t *testing.T) {
	ctx := context.Background()
	var n queue.ShadowNoop
	now := time.Now()
	id := ulid.Make()

	require.ErrorIs(t, n.LeaseBacklogForNormalization(ctx, nil), queue.ErrShadowUnsupported)
	require.ErrorIs(t, n.ExtendBacklogNormalizationLease(ctx, now, nil), queue.ErrShadowUnsupported)
	require.ErrorIs(t, n.ShadowPartitionRequeue(ctx, nil, nil), queue.ErrShadowUnsupported)
	_, err := n.ShadowPartitionLease(ctx, nil, time.Second)
	require.ErrorIs(t, err, queue.ErrShadowUnsupported)
	_, err = n.ShadowPartitionExtendLease(ctx, nil, id, time.Second)
	require.ErrorIs(t, err, queue.ErrShadowUnsupported)
	require.ErrorIs(t, n.BacklogPrepareNormalize(ctx, nil, nil), queue.ErrShadowUnsupported)
	_, err = n.BacklogRefill(ctx, nil, nil, now, nil)
	require.ErrorIs(t, err, queue.ErrShadowUnsupported)
	require.ErrorIs(t, n.BacklogRequeue(ctx, nil, nil, now), queue.ErrShadowUnsupported)
	_, err = n.ShadowPartitionPeekNormalizeBacklogs(ctx, nil, 10)
	require.ErrorIs(t, err, queue.ErrShadowUnsupported)
	_, err = n.BacklogNormalizePeek(ctx, nil, 10)
	require.ErrorIs(t, err, queue.ErrShadowUnsupported)
	_, err = n.PeekGlobalNormalizeAccounts(ctx, now, 10)
	require.ErrorIs(t, err, queue.ErrShadowUnsupported)
	_, err = n.PeekGlobalShadowPartitionAccounts(ctx, false, now, 10)
	require.ErrorIs(t, err, queue.ErrShadowUnsupported)
	_, _, err = n.ShadowPartitionPeek(ctx, nil, false, now, 10)
	require.ErrorIs(t, err, queue.ErrShadowUnsupported)
	_, err = n.PeekShadowPartitions(ctx, nil, false, 10, now)
	require.ErrorIs(t, err, queue.ErrShadowUnsupported)
	_, err = n.BacklogPeek(ctx, nil, now, now, 10)
	require.ErrorIs(t, err, queue.ErrShadowUnsupported)
}

func TestLeaseIDCodecRoundTrip(t *testing.T) {
	expMS := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC).UnixMilli()
	slot := uint16(3097)
	tok := uint64(0xdeadbeefcafebabe)

	id := ssqueue.EncodeLeaseID(expMS, slot, tok)
	gotExp, gotSlot, gotTok := ssqueue.DecodeLeaseID(id)
	require.Equal(t, expMS, gotExp)
	require.Equal(t, slot, gotSlot)
	require.Equal(t, tok, gotTok)
	require.Equal(t, expMS, int64(id.Time()))
	require.True(t, (queue.QueueItem{LeaseID: &id}).IsLeased(time.UnixMilli(expMS-1)))
	require.False(t, (queue.QueueItem{LeaseID: &id}).IsLeased(time.UnixMilli(expMS+1)))
}

func TestEmbeddedE2E_BasicEnqueueRunAck(t *testing.T) {
	shard, err := ssqueue.NewEmbedded("", ssqueue.WithName("embedded-basic"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	qp := makeTestProcessor(t, shard)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	const total = 10
	var processed atomic.Int32
	done := make(chan struct{})

	runDone := make(chan error, 1)
	go func() {
		runDone <- qp.Run(ctx, func(_ context.Context, info queue.RunInfo, it queue.Item) (queue.RunResult, error) {
			require.Equal(t, "embedded-basic", info.QueueShardName)
			if processed.Add(1) == total {
				close(done)
			}
			return queue.RunResult{}, nil
		})
	}()

	now := time.Now()
	for i := range total {
		runID := ulid.Make()
		err := qp.Queue().Enqueue(ctx, makeItem(acctID, envID, fnID, runID, fmt.Sprintf("basic-%d", i), queue.KindStart), now, queue.EnqueueOpts{})
		require.NoError(t, err)
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %d items, processed=%d", total, processed.Load())
	}

	cancel()
	require.NoError(t, <-runDone)

	depth, err := shard.TotalSystemQueueDepth(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(0), depth)

	snap := shard.Inspect(context.Background(), ssqueue.InspectOptions{GroupScope: &fnID})
	require.Equal(t, int64(0), snap.Stats.BacklogSize)
	require.Equal(t, int64(0), snap.Stats.InProgCount)
	require.NotNil(t, snap.GroupSketch)
}

func TestEmbeddedE2E_RetriesBackoffAlwaysAndNeverRetry(t *testing.T) {
	shard, err := ssqueue.NewEmbedded("", ssqueue.WithMaintenanceInterval(10*time.Millisecond))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	qp := makeTestProcessor(t, shard, queue.WithBackoffFunc(func(attempt int) time.Time {
		return time.Now().Add(15 * time.Millisecond)
	}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	var (
		mu              sync.Mutex
		normalAttempts  []int
		alwaysAttempts  []int
		neverAttempts   []int
		alwaysFailCount int
	)

	allDone := make(chan struct{})
	var completed atomic.Int32
	markDone := func() {
		if completed.Add(1) == 3 {
			close(allDone)
		}
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- qp.Run(ctx, func(_ context.Context, _ queue.RunInfo, it queue.Item) (queue.RunResult, error) {
			mu.Lock()
			defer mu.Unlock()
			switch it.GroupID {
			case "normal":
				normalAttempts = append(normalAttempts, it.Attempt)
				if it.Attempt < 2 {
					return queue.RunResult{}, errors.New("transient failure")
				}
				markDone()
				return queue.RunResult{}, nil
			case "always":
				alwaysAttempts = append(alwaysAttempts, it.Attempt)
				alwaysFailCount++
				if alwaysFailCount <= 3 {
					return queue.RunResult{}, queue.AlwaysRetryError(errors.New("always retry"))
				}
				markDone()
				return queue.RunResult{}, nil
			case "never":
				neverAttempts = append(neverAttempts, it.Attempt)
				markDone()
				return queue.RunResult{}, queue.NeverRetryError(errors.New("permanent failure"))
			}
			return queue.RunResult{}, nil
		})
	}()

	now := time.Now()
	max1 := 1

	itNormal := makeItem(acctID, envID, fnID, ulid.Make(), "retry-normal", queue.KindStart)
	itNormal.GroupID = "normal"
	require.NoError(t, qp.Queue().Enqueue(ctx, itNormal, now, queue.EnqueueOpts{}))

	itAlways := makeItem(acctID, envID, fnID, ulid.Make(), "retry-always", queue.KindStart)
	itAlways.GroupID = "always"
	itAlways.MaxAttempts = &max1
	require.NoError(t, qp.Queue().Enqueue(ctx, itAlways, now, queue.EnqueueOpts{}))

	itNever := makeItem(acctID, envID, fnID, ulid.Make(), "retry-never", queue.KindStart)
	itNever.GroupID = "never"
	require.NoError(t, qp.Queue().Enqueue(ctx, itNever, now, queue.EnqueueOpts{}))

	select {
	case <-allDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for retry tests")
	}

	// Give the "never" item a moment to ensure it is NOT retried.
	time.Sleep(60 * time.Millisecond)
	cancel()
	require.NoError(t, <-runDone)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []int{0, 1, 2}, normalAttempts)
	require.Equal(t, []int{0, 0, 0, 0}, alwaysAttempts, "AlwaysRetryError must not increment Attempt")
	require.Equal(t, []int{0}, neverAttempts, "NeverRetryError must not retry")
}

func TestEmbeddedE2E_PriorityFactorAndSequentialOrdering(t *testing.T) {
	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithSequentialFunc(func(queue.QueueItem) bool { return true }),
		ssqueue.WithClaimBatchSize(4),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	qp := makeTestProcessor(t, shard)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()

	// Enqueue low-priority first, then high-priority (PriorityFactor=60s earlier)
	// before starting the processor so both are in HeadWindow together.
	lowItem := makeItem(acctID, envID, fnID, ulid.Make(), "prio-low", queue.KindStart)
	lowItem.GroupID = "low"
	require.NoError(t, qp.Queue().Enqueue(ctx, lowItem, now, queue.EnqueueOpts{}))

	pf := int64(60)
	highItem := makeItem(acctID, envID, fnID, ulid.Make(), "prio-high", queue.KindStart)
	highItem.GroupID = "high"
	highItem.PriorityFactor = &pf
	require.NoError(t, qp.Queue().Enqueue(ctx, highItem, now, queue.EnqueueOpts{}))

	var (
		mu       sync.Mutex
		order    []string
		inFlight atomic.Int32
		maxConc  atomic.Int32
		doneCh   = make(chan struct{})
	)

	runDone := make(chan error, 1)
	go func() {
		runDone <- qp.Run(ctx, func(_ context.Context, _ queue.RunInfo, it queue.Item) (queue.RunResult, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxConc.Load()
				if cur <= prev || maxConc.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			inFlight.Add(-1)

			mu.Lock()
			order = append(order, it.GroupID)
			finished := len(order) == 2
			mu.Unlock()
			if finished {
				close(doneCh)
			}
			return queue.RunResult{}, nil
		})
	}()

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for sequential priority items")
	}

	cancel()
	require.NoError(t, <-runDone)

	require.Equal(t, int32(1), maxConc.Load(), "sequential pointer must allow at most 1 in-progress item")
	mu.Lock()
	require.Equal(t, []string{"high", "low"}, order, "higher PriorityFactor item must run first")
	mu.Unlock()
}

// singleSlotCapacityManager is a minimal CapacityManager with capacity=1 per
// function to verify Provisional lease -> UnclaimAndPark -> CapacityReleased
// instant wakeup.
type singleSlotCapacityManager struct {
	mu      sync.Mutex
	heldBy  map[uuid.UUID]ulid.ULID
	blocked atomic.Int32
}

func newSingleSlotCapacityManager() *singleSlotCapacityManager {
	return &singleSlotCapacityManager{heldBy: make(map[uuid.UUID]ulid.ULID)}
}

func (m *singleSlotCapacityManager) Check(context.Context, *constraintapi.CapacityCheckRequest) (*constraintapi.CapacityCheckResponse, errs.UserError, errs.InternalError) {
	return &constraintapi.CapacityCheckResponse{}, nil, nil
}

func (m *singleSlotCapacityManager) Acquire(_ context.Context, req *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, busy := m.heldBy[req.FunctionID]; busy {
		m.blocked.Add(1)
		return &constraintapi.CapacityAcquireResponse{
			RetryAfter: req.CurrentTime.Add(5 * time.Second),
			ExhaustedConstraints: []constraintapi.ConstraintItem{
				{
					Kind: constraintapi.ConstraintKindConcurrency,
					Concurrency: &constraintapi.ConcurrencyConstraint{
						Mode:  enums.ConcurrencyModeStep,
						Scope: enums.ConcurrencyScopeFn,
					},
				},
			},
		}, nil
	}
	lid, err := ulid.New(ulid.Timestamp(req.CurrentTime.Add(req.Duration)), rand.Reader)
	if err != nil {
		return nil, errs.Wrap(0, false, "ulid error: %w", err)
	}
	m.heldBy[req.FunctionID] = lid
	return &constraintapi.CapacityAcquireResponse{
		Leases: []constraintapi.CapacityLease{
			{LeaseID: lid, IdempotencyKey: req.IdempotencyKey},
		},
	}, nil
}

func (m *singleSlotCapacityManager) ExtendLease(_ context.Context, req *constraintapi.CapacityExtendLeaseRequest) (*constraintapi.CapacityExtendLeaseResponse, errs.InternalError) {
	lid, err := ulid.New(ulid.Timestamp(time.Now().Add(req.Duration)), rand.Reader)
	if err != nil {
		return nil, errs.Wrap(0, false, "ulid error: %w", err)
	}
	return &constraintapi.CapacityExtendLeaseResponse{LeaseID: &lid}, nil
}

func (m *singleSlotCapacityManager) Release(_ context.Context, req *constraintapi.CapacityReleaseRequest) (*constraintapi.CapacityReleaseResponse, errs.InternalError) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for fnID, lid := range m.heldBy {
		if lid == req.LeaseID {
			delete(m.heldBy, fnID)
			break
		}
	}
	return &constraintapi.CapacityReleaseResponse{}, nil
}

func TestEmbeddedE2E_ProvisionalUnclaimParkAndCapacityReleasedWake(t *testing.T) {
	shard, err := ssqueue.NewEmbedded("", ssqueue.WithClaimBatchSize(2))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	cm := newSingleSlotCapacityManager()
	qp := makeTestProcessor(t, shard,
		queue.WithCapacityManager(cm),
		queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
			return queue.PartitionConstraintConfig{
				Concurrency: queue.PartitionConcurrency{
					AccountConcurrency:  10,
					FunctionConcurrency: 1,
				},
			}
		}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()
	for i := range 2 {
		it := makeItem(acctID, envID, fnID, ulid.Make(), fmt.Sprintf("cap-%d", i), queue.KindStart)
		require.NoError(t, qp.Queue().Enqueue(ctx, it, now, queue.EnqueueOpts{}))
	}

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondDone := make(chan int, 1)
	var count atomic.Int32

	runDone := make(chan error, 1)
	go func() {
		runDone <- qp.Run(ctx, func(_ context.Context, _ queue.RunInfo, it queue.Item) (queue.RunResult, error) {
			n := count.Add(1)
			if n == 1 {
				close(firstStarted)
				<-releaseFirst
				return queue.RunResult{}, nil
			}
			secondDone <- it.Attempt
			return queue.RunResult{}, nil
		})
	}()

	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first item did not start")
	}

	// Wait until item 2 hits concurrency limit and parks the pointer.
	require.Eventually(t, func() bool {
		return cm.blocked.Load() >= 1 && shard.Inspect(ctx, ssqueue.InspectOptions{}).Stats.ParkedPointerCount == 1
	}, 2*time.Second, 10*time.Millisecond, "expected pointer to park after hitting concurrency limit")

	// Release item 1; CapacityReleased must wake item 2 immediately (well under
	// the 5s RetryAfter park delay) with zero attempt burn!
	releaseAt := time.Now()
	close(releaseFirst)

	select {
	case attempt := <-secondDone:
		elapsed := time.Since(releaseAt)
		require.Less(t, elapsed, 1500*time.Millisecond, "CapacityReleased must wake parked pointer immediately instead of waiting 5s")
		require.Equal(t, 0, attempt, "UnclaimAndPark must not burn attempts")
	case <-time.After(3 * time.Second):
		t.Fatal("second item did not wake after CapacityReleased")
	}

	cancel()
	require.NoError(t, <-runDone)
}

func TestEmbedded_ExtendLeaseStaleTokenAndScavenge(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithClientID("worker-A"),
		ssqueue.WithMaintenanceInterval(time.Hour), // manual control via Scavenge
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	ctx := context.Background()
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	qi, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "lease-item",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "lease-item", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	leaseID, err := shard.Lease(ctx, qi, 5*time.Second, clk.Now())
	require.NoError(t, err)
	require.NotNil(t, leaseID)

	// ExtendLease with valid token succeeds.
	clk.Advance(2 * time.Second)
	extLeaseID, err := shard.ExtendLease(ctx, qi, *leaseID, 5*time.Second)
	require.NoError(t, err)
	require.True(t, extLeaseID.Timestamp().After(leaseID.Timestamp()))

	// Wrong token is rejected with ErrQueueItemLeaseMismatch and recorded in ClientDeathStats.
	badLease := ssqueue.EncodeLeaseID(clk.Now().Add(5*time.Second).UnixMilli(), 1, 0x99999999)
	_, err = shard.ExtendLease(ctx, qi, badLease, 5*time.Second)
	require.ErrorIs(t, err, queue.ErrQueueItemLeaseMismatch)

	// Advance past extended lease expiry and Scavenge.
	clk.Advance(10 * time.Second)
	requeued, err := shard.Scavenge(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 1, requeued)

	// Old lease token now fails deterministically.
	_, err = shard.ExtendLease(ctx, qi, *extLeaseID, 5*time.Second)
	require.ErrorIs(t, err, queue.ErrQueueItemLeaseMismatch)

	// Re-claiming after scavenge works cleanly and carries ScavengeCount == 1.
	claimed, err := shard.Client().ClaimWork(ctx, ssqueue.ClaimWorkReq{
		MaxItems: 1,
		Timeout:  100 * time.Millisecond,
	})
	require.NoError(t, err)
	require.Len(t, claimed.Items, 1)
	require.Equal(t, uint32(1), claimed.Items[0].ScavengeCount)

	snap := shard.Inspect(ctx, ssqueue.InspectOptions{})
	require.NotEmpty(t, snap.ClientDeaths.Clients)
}

func TestEmbedded_IdempotencyLiveVsPostDequeueTombstone(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithIdempotencyTTL(30*time.Minute),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	ctx := context.Background()
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	run1 := ulid.Make()

	qi1, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "idem-key-1",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, run1, "idem-key-1", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	// 1. Live duplicate returns QueueItemExistsError with owning RunID.
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "idem-key-1",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "idem-key-1", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{})
	var existsErr queue.QueueItemExistsError
	require.ErrorAs(t, err, &existsErr)
	require.ErrorIs(t, err, queue.ErrQueueItemExists)
	require.NotNil(t, existsErr.RunID)
	require.Equal(t, run1, *existsErr.RunID)

	// 2. Lease and dequeue item -> writes 30m post-dequeue tombstone.
	lid, err := shard.Lease(ctx, qi1, 10*time.Second, clk.Now())
	require.NoError(t, err)
	qi1.LeaseID = lid
	require.NoError(t, shard.Dequeue(ctx, qi1))

	// 3. Duplicate within 30m returns QueueItemExistsError with RunID == nil.
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "idem-key-1",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "idem-key-1", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{})
	var tombErr queue.QueueItemExistsError
	require.ErrorAs(t, err, &tombErr)
	require.Nil(t, tombErr.RunID, "post-dequeue tombstone must have nil RunID")

	// 4. Advance clock past 30m -> re-enqueue succeeds.
	clk.Advance(31 * time.Minute)
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "idem-key-1",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "idem-key-1", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	// 5. Item with IdempotencyPeriod == 0 skips tombstone on dequeue.
	zero := time.Duration(0)
	qi2, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "idem-zero",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "idem-zero", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{IdempotencyPeriod: &zero})
	require.NoError(t, err)
	lid2, err := shard.Lease(ctx, qi2, 10*time.Second, clk.Now())
	require.NoError(t, err)
	qi2.LeaseID = lid2
	require.NoError(t, shard.Dequeue(ctx, qi2))

	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "idem-zero",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "idem-zero", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)
}

func TestEmbedded_CancelGroupAndBulkCancel(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	shard, err := ssqueue.NewEmbedded("", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	ctx := context.Background()
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	t0 := clk.Now()
	r1 := ulid.MustNew(ulid.Timestamp(t0), rand.Reader)
	r2 := ulid.MustNew(ulid.Timestamp(t0.Add(10*time.Second)), rand.Reader)
	r3 := ulid.MustNew(ulid.Timestamp(t0.Add(60*time.Second)), rand.Reader)

	for _, tc := range []struct {
		runID ulid.ULID
		jobID string
	}{
		{r1, "r1-step1"},
		{r1, "r1-step2"},
		{r2, "r2-step1"},
		{r3, "r3-step1"},
	} {
		_, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          tc.jobID,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, tc.runID, tc.jobID, queue.KindEdge),
		}, t0, queue.EnqueueOpts{})
		require.NoError(t, err)
	}

	cnt, err := shard.OutstandingJobCount(ctx, scope, r1)
	require.NoError(t, err)
	require.Equal(t, 2, cnt)

	// CancelGroup cancels all r1 items.
	require.NoError(t, shard.CancelGroup(ctx, r1))
	cnt, err = shard.OutstandingJobCount(ctx, scope, r1)
	require.NoError(t, err)
	require.Equal(t, 0, cnt)

	// BulkCancel cancels r2 in [t0+5s, t0+20s] while keeping r3.
	require.NoError(t, shard.BulkCancel(ctx, fnID, t0.Add(5*time.Second), t0.Add(20*time.Second)))
	cnt2, err := shard.OutstandingJobCount(ctx, scope, r2)
	require.NoError(t, err)
	require.Equal(t, 0, cnt2)

	cnt3, err := shard.OutstandingJobCount(ctx, scope, r3)
	require.NoError(t, err)
	require.Equal(t, 1, cnt3)

	// Only r3 is claimed.
	claimed, err := shard.Client().ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 10, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	require.Len(t, claimed.Items, 1)
	decoded, err := ssqueue.DecodeQueueItem(claimed.Items[0].Payload)
	require.NoError(t, err)
	require.Equal(t, r3, decoded.Data.Identifier.RunID)
}

func TestDebounceOperationsLifecycle(t *testing.T) {
	fakeClk := clockwork.NewFakeClockAt(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClockwork(fakeClk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	reg, err := queue.NewSingleShardRegistry(shard)
	require.NoError(t, err)
	q, err := queue.New(context.Background(), "dbc-test", reg, queue.WithClock(fakeClk))
	require.NoError(t, err)

	debouncer, err := debounce.NewDebouncerWithMigration(debounce.DebouncerOpts{
		Shards:           reg,
		PrimaryShardName: shard.Name(),
		Queue:            q,
		Clock:            fakeClk,
	})
	require.NoError(t, err)

	ctx := context.Background()
	acctID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
	timeoutStr := "12s"
	fn := inngest.Function{
		ID: fnID,
		Debounce: &inngest.Debounce{
			Period:  "5s",
			Timeout: &timeoutStr,
		},
	}

	// 1. First event creates debounce and enqueues timeout job.
	evt1ID := ulid.MustNew(ulid.Timestamp(fakeClk.Now()), rand.Reader)
	di1 := debounce.DebounceItem{
		AccountID:   acctID,
		WorkspaceID: envID,
		AppID:       appID,
		FunctionID:  fnID,
		EventID:     evt1ID,
		Event:       event.Event{Name: "test/dbc", ID: evt1ID.String(), Timestamp: fakeClk.Now().UnixMilli()},
	}
	dbcID, err := debouncer.Debounce(ctx, di1, fn)
	require.NoError(t, err)
	require.NotNil(t, dbcID)

	ptrVal, err := shard.DebounceGetPointer(ctx, scope, fnID.String())
	require.NoError(t, err)
	require.Equal(t, dbcID.String(), ptrVal)

	// 2. Second newer event updates debounce item and reschedules timeout job.
	fakeClk.Advance(2 * time.Second)
	evt2ID := ulid.MustNew(ulid.Timestamp(fakeClk.Now()), rand.Reader)
	di2 := di1
	di2.EventID = evt2ID
	di2.Event = event.Event{Name: "test/dbc", ID: evt2ID.String(), Timestamp: fakeClk.Now().UnixMilli()}
	dbcID2, err := debouncer.Debounce(ctx, di2, fn)
	require.NoError(t, err)
	require.Equal(t, *dbcID, *dbcID2)

	got, err := debouncer.GetDebounceItem(ctx, scope, *dbcID)
	require.NoError(t, err)
	require.Equal(t, evt2ID, got.EventID)

	// 3. Out-of-order older event does not overwrite evt2.
	oldEvtID := ulid.MustNew(ulid.Timestamp(fakeClk.Now().Add(-10*time.Second)), rand.Reader)
	diOld := di1
	diOld.EventID = oldEvtID
	diOld.Event = event.Event{Name: "test/dbc", ID: oldEvtID.String(), Timestamp: fakeClk.Now().Add(-10 * time.Second).UnixMilli()}
	_, err = debouncer.Debounce(ctx, diOld, fn)
	require.NoError(t, err)
	gotAfterOld, err := debouncer.GetDebounceItem(ctx, scope, *dbcID)
	require.NoError(t, err)
	require.Equal(t, evt2ID, gotAfterOld.EventID)

	// 4. PrepareMigration disables StartExecution until migrating flag is deleted.
	fakeID := ulid.Make()
	migID, timeoutMS, ptrTTL, err := shard.DebouncePrepareMigration(ctx, scope, fnID.String(), fakeID)
	require.NoError(t, err)
	require.NotNil(t, migID)
	require.Equal(t, *dbcID, *migID)
	require.Greater(t, timeoutMS, int64(0))
	require.Greater(t, ptrTTL, time.Duration(0))

	status, err := shard.DebounceStartExecution(ctx, scope, fnID.String(), ulid.Make(), *dbcID)
	require.NoError(t, err)
	require.Equal(t, queue.DebounceStartMigrating, status)

	require.NoError(t, shard.DebounceDeleteMigratingFlag(ctx, scope, *dbcID))
	require.NoError(t, shard.DebounceSetPointer(ctx, scope, fnID.String(), *dbcID, 5*time.Second))

	// 5. StartExecution rotates pointer, DeleteItems + DeletePointer clean up.
	nextID := ulid.Make()
	status, err = shard.DebounceStartExecution(ctx, scope, fnID.String(), nextID, *dbcID)
	require.NoError(t, err)
	require.Equal(t, queue.DebounceStartStarted, status)

	rotated, err := shard.DebounceGetPointer(ctx, scope, fnID.String())
	require.NoError(t, err)
	require.Equal(t, nextID.String(), rotated)

	require.NoError(t, shard.DebounceDeleteItems(ctx, scope, *dbcID))
	_, err = shard.DebounceGetItem(ctx, scope, *dbcID)
	require.ErrorIs(t, err, queue.ErrDebounceNotFound)

	require.NoError(t, shard.DebounceDeletePointer(ctx, scope, fnID.String()))
	_, err = shard.DebounceGetPointer(ctx, scope, fnID.String())
	require.ErrorIs(t, err, queue.ErrDebounceNotFound)
}

func TestSingletonOperationsSkipCancelRelease(t *testing.T) {
	shard, err := ssqueue.NewEmbedded("")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	reg, err := queue.NewSingleShardRegistry(shard)
	require.NoError(t, err)
	sgl := singleton.New(context.Background(), reg)

	ctx := context.Background()
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
	sglKey := fnID.String() + "-user-42"

	run1 := ulid.Make()
	item1 := makeItem(acctID, envID, fnID, run1, "sgl-1", queue.KindStart)
	item1.Singleton = &queue.Singleton{Key: sglKey, Mode: enums.SingletonModeSkip}

	qi1, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "sgl-1",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        item1,
	}, time.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	// Skip mode returns active run1.
	gotRun, err := sgl.HandleSingleton(ctx, scope, sglKey, inngest.Singleton{Mode: enums.SingletonModeSkip})
	require.NoError(t, err)
	require.NotNil(t, gotRun)
	require.Equal(t, run1, *gotRun)

	// Second enqueue with same singleton key fails with ErrQueueItemSingletonExists.
	run2 := ulid.Make()
	item2 := makeItem(acctID, envID, fnID, run2, "sgl-2", queue.KindStart)
	item2.Singleton = &queue.Singleton{Key: sglKey, Mode: enums.SingletonModeSkip}
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "sgl-2",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        item2,
	}, time.Now(), queue.EnqueueOpts{})
	require.ErrorIs(t, err, queue.ErrQueueItemSingletonExists)

	// Cancel mode atomically releases lock and returns run1.
	released, err := sgl.HandleSingleton(ctx, scope, sglKey, inngest.Singleton{Mode: enums.SingletonModeCancel})
	require.NoError(t, err)
	require.NotNil(t, released)
	require.Equal(t, run1, *released)

	// Now run2 can enqueue and hold the singleton lock.
	qi2, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "sgl-2",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        item2,
	}, time.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	// Dequeueing run1 must NOT release run2's lock.
	require.NoError(t, shard.Dequeue(ctx, qi1))
	holder, err := shard.SingletonGetRunID(ctx, scope, sglKey)
	require.NoError(t, err)
	require.NotNil(t, holder)
	require.Equal(t, run2, *holder)

	// Dequeueing run2's last item automatically releases run2's singleton lock.
	lid2, err := shard.Lease(ctx, qi2, 10*time.Second, time.Now())
	require.NoError(t, err)
	qi2.LeaseID = lid2
	require.NoError(t, shard.Dequeue(ctx, qi2))

	holder, err = shard.SingletonGetRunID(ctx, scope, sglKey)
	require.NoError(t, err)
	require.Nil(t, holder)
}

func TestDurableCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	acctID, envID := uuid.New(), uuid.New()
	fn1, fn2 := uuid.New(), uuid.New()

	// Phase 1: open durable embedded shard, enqueue 8 items, checkpoint, enqueue
	// 4 more WAL-only items, then close without processing any of them.
	shard1, err := ssqueue.NewEmbedded(dir, ssqueue.WithName("durable-shard"))
	require.NoError(t, err)

	now := time.Now()
	expected := make(map[string]bool)
	for i := range 8 {
		fn := fn1
		if i%2 == 1 {
			fn = fn2
		}
		jid := fmt.Sprintf("ckpt-item-%d", i)
		expected[jid] = true
		it := makeItem(acctID, envID, fn, ulid.Make(), jid, queue.KindStart)
		it.GroupID = jid
		_, err := shard1.EnqueueItem(ctx, queue.QueueItem{
			ID:          jid,
			FunctionID:  fn,
			WorkspaceID: envID,
			Data:        it,
		}, now, queue.EnqueueOpts{})
		require.NoError(t, err)
	}

	ckptLSN, err := shard1.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Greater(t, ckptLSN, uint64(0))

	for i := range 4 {
		jid := fmt.Sprintf("wal-item-%d", i)
		expected[jid] = true
		it := makeItem(acctID, envID, fn1, ulid.Make(), jid, queue.KindEdge)
		it.GroupID = jid
		_, err := shard1.EnqueueItem(ctx, queue.QueueItem{
			ID:          jid,
			FunctionID:  fn1,
			WorkspaceID: envID,
			Data:        it,
		}, now, queue.EnqueueOpts{})
		require.NoError(t, err)
	}
	require.NoError(t, shard1.Close())

	// Phase 2: reopen in the same dir and run queueProcessor; all 12 items must
	// recover from 0x13 checkpoint + WAL replay and execute cleanly!
	shard2, err := ssqueue.NewEmbedded(dir, ssqueue.WithName("durable-shard"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard2.Close()) })

	qp := makeTestProcessor(t, shard2)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu   sync.Mutex
		seen = make(map[string]int)
		done = make(chan struct{})
	)
	runDone := make(chan error, 1)
	go func() {
		runDone <- qp.Run(runCtx, func(_ context.Context, _ queue.RunInfo, it queue.Item) (queue.RunResult, error) {
			mu.Lock()
			seen[it.GroupID]++
			finished := len(seen) == len(expected)
			mu.Unlock()
			if finished {
				close(done)
			}
			return queue.RunResult{}, nil
		})
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		mu.Lock()
		t.Fatalf("timed out recovering durable items: got %d/%d", len(seen), len(expected))
		mu.Unlock()
	}

	cancel()
	require.NoError(t, <-runDone)

	mu.Lock()
	for k := range expected {
		require.Equal(t, 1, seen[k], "item %s must execute exactly once after recovery", k)
	}
	mu.Unlock()

	depth, err := shard2.TotalSystemQueueDepth(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), depth)
}

func TestReadyHub25_75PriorityAndAwaitingConfirm(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	lb := shard.LocalBackend()
	hub := lb.ReadyHub()

	acctID, envID := uuid.New(), uuid.New()
	fnA, fnB := uuid.New(), uuid.New()
	now := clk.Now()

	// Part 1: awaitingConfirm holds ptrA during a 10ms constraint check while
	// another worker immediately grabs ptrB; ConfirmLease releases the hold.
	for i := range 2 {
		_, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          fmt.Sprintf("a-%d", i),
			FunctionID:  fnA,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnA, ulid.Make(), fmt.Sprintf("a-%d", i), queue.KindStart),
		}, now.Add(-time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)

		_, err = shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          fmt.Sprintf("b-%d", i),
			FunctionID:  fnB,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnB, ulid.Make(), fmt.Sprintf("b-%d", i), queue.KindStart),
		}, now, queue.EnqueueOpts{})
		require.NoError(t, err)
	}

	claim1, err := lb.ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 1, Provisional: true, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	require.Len(t, claim1.Items, 1)
	ptr1 := claim1.Pointer
	require.True(t, hub.IsAwaitingConfirm(ptr1), "provisional ClaimWork must hold pointer in awaitingConfirm")

	// While worker 1 holds ptr1 (e.g. during 10ms constraint check), worker 2
	// must receive the OTHER pointer immediately.
	claim2, err := lb.ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 1, Provisional: true, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	require.Len(t, claim2.Items, 1)
	require.NotEqual(t, ptr1, claim2.Pointer, "worker 2 must grab another pointer while ptr1 is awaitingConfirm")

	// ConfirmLease immediately clears awaitingConfirm on ptr1 so its 2nd item
	// becomes claimable right away.
	require.NoError(t, lb.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: claim1.Items[0].ItemIDHash,
		LeaseToken: claim1.Items[0].LeaseToken,
	}))
	require.False(t, hub.IsAwaitingConfirm(ptr1), "ConfirmLease must immediately release awaitingConfirm hold")

	claim3, err := lb.ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 1, Provisional: false, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	require.Len(t, claim3.Items, 1)
	require.Equal(t, ptr1, claim3.Pointer, "ptr1's second item must be immediately claimable after ConfirmLease")

	// Clean up part 1 leases.
	require.NoError(t, lb.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: claim2.Items[0].ItemIDHash,
		LeaseToken: claim2.Items[0].LeaseToken,
	}))
	claim4, err := lb.ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 1, Provisional: false, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	for _, it := range append(append(claim1.Items, claim2.Items...), append(claim3.Items, claim4.Items...)...) {
		require.NoError(t, lb.AckLease(ctx, stqueue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}))
	}

	// Part 2: 25% earliest-due prevents starvation of low-priority oldest work,
	// while 75% weighted-priority favors high-priority function.
	fnLow, fnHigh := uuid.New(), uuid.New()
	ptrLow := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: acctID, L2: envID, L4: fnLow},
		BucketID: 1,
	}
	ptrHigh := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: acctID, L2: envID, L4: fnHigh},
		BucketID: 1,
	}

	// Verify hierarchical priority resolution: L1 -> L4 -> Pointer -> clear override.
	require.NoError(t, shard.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityL1, ScopeID: acctID, Priority: 50, Explicit: true,
	}))
	require.Equal(t, uint16(50), hub.EffectivePriority(ptrLow))

	require.NoError(t, shard.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityL4, ScopeID: fnLow, Priority: 10, Explicit: true,
	}))
	require.NoError(t, shard.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityL4, ScopeID: fnHigh, Priority: 1000, Explicit: true,
	}))
	require.Equal(t, uint16(10), hub.EffectivePriority(ptrLow))
	require.Equal(t, uint16(1000), hub.EffectivePriority(ptrHigh))

	// Pointer override beats L4, and Priority=0 explicit clears it back to L4.
	require.NoError(t, shard.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityPointer, Pointer: &ptrLow, Priority: 777, Explicit: true,
	}))
	require.Equal(t, uint16(777), hub.EffectivePriority(ptrLow))
	require.NoError(t, shard.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityPointer, Pointer: &ptrLow, Priority: 0, Explicit: true,
	}))
	require.Equal(t, uint16(10), hub.EffectivePriority(ptrLow))

	// Put ptrLow earlier than ptrHigh so ptrLow is the global earliest-due.
	nowMS := clk.NowMS()
	hub.OnPointerReady(ptrLow, nowMS-5000, 100)
	hub.OnPointerReady(ptrHigh, nowMS-1000, 100)

	const trials = 400
	var lowPicks, highPicks int
	for range trials {
		ptr, _, _, ok := hub.SelectNext(nowMS, 0)
		require.True(t, ok)
		switch ptr {
		case ptrLow:
			lowPicks++
		case ptrHigh:
			highPicks++
		default:
			t.Fatalf("unexpected pointer %+v", ptr)
		}
	}

	// 25% of 400 = 100 guaranteed oldest-first picks for ptrLow, plus ~1% of 300 weighted picks (~103 total).
	// High-priority gets ~99% of 300 weighted picks (~297 total).
	require.GreaterOrEqual(t, lowPicks, 100, "25%% earliest-due SLA must prevent low-priority starvation (got %d/%d)", lowPicks, trials)
	require.LessOrEqual(t, lowPicks, 130, "low-priority should not dominate weighted 75%% share (got %d/%d)", lowPicks, trials)
	require.GreaterOrEqual(t, highPicks, 270, "75%% weighted-priority must favor high-priority function (got %d/%d)", highPicks, trials)
}

func TestRoleLeaseShardLeaseAndMigrationLock(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	shard, err := ssqueue.NewEmbedded("", ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	ctx := context.Background()

	// RoleLease: exclusive acquisition, contention, renewal, expiry takeover.
	r1, err := shard.RoleLease(ctx, "scavenger", 10*time.Second)
	require.NoError(t, err)
	require.NotNil(t, r1)

	_, err = shard.RoleLease(ctx, "scavenger", 10*time.Second)
	require.ErrorIs(t, err, queue.ErrRoleAlreadyLeased)

	r2, err := shard.RoleLease(ctx, "scavenger", 10*time.Second, r1)
	require.NoError(t, err)
	require.NotNil(t, r2)

	clk.Advance(11 * time.Second)
	r3, err := shard.RoleLease(ctx, "scavenger", 10*time.Second)
	require.NoError(t, err)
	require.NotNil(t, r3)

	// ShardLease: maxLeases=2, 3rd contends, release frees slot.
	s1, err := shard.ShardLease(ctx, "default-exec", 10*time.Second, 2)
	require.NoError(t, err)
	s2, err := shard.ShardLease(ctx, "default-exec", 10*time.Second, 2)
	require.NoError(t, err)
	_, err = shard.ShardLease(ctx, "default-exec", 10*time.Second, 2)
	require.ErrorIs(t, err, queue.ErrAllShardsAlreadyLeased)

	s1Renewed, err := shard.ShardLease(ctx, "default-exec", 10*time.Second, 2, s1)
	require.NoError(t, err)
	require.NotNil(t, s1Renewed)

	require.NoError(t, shard.ReleaseShardLease(ctx, "default-exec", *s2))
	s3, err := shard.ShardLease(ctx, "default-exec", 10*time.Second, 2)
	require.NoError(t, err)
	require.NotNil(t, s3)

	// Migration lock set / check / clear.
	scope := queue.Scope{AccountID: uuid.New(), EnvID: uuid.New(), FunctionID: uuid.New()}
	until := clk.Now().Add(time.Minute)
	require.NoError(t, shard.SetFunctionMigrate(ctx, scope, &until))
	got, err := shard.IsMigrationLocked(ctx, scope)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, until.UnixMilli(), got.UnixMilli())

	require.NoError(t, shard.SetFunctionMigrate(ctx, scope, nil))
	got, err = shard.IsMigrationLocked(ctx, scope)
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestNewClusterWithKVStoreBackend(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))

	// Build a real in-memory pkg/statestore/kvstore.Table to verify
	// NewKVStoreBackend + NewCluster wiring.
	memEng := kvstore.NewMemEngine()
	var kvTbl *kvstore.Table
	var lsn uint64
	log := kvTestLog{
		stage: func() uint64 { lsn++; return lsn },
		finish: func(cur uint64) {
			kvTbl.AdvanceCommit(cur)
			_ = kvTbl.Commit(cur)
		},
	}
	var err error
	kvTbl, err = kvstore.NewTable(kvstore.TableOptions{
		Engine: memEng,
		Log:    log,
		Clock:  clk,
	})
	require.NoError(t, err)

	lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lb.Close() })

	shard, err := ssqueue.NewCluster(lb, ssqueue.NewKVStoreBackend(kvTbl), ssqueue.WithName("cluster-sim"), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { _ = shard.Close() })

	scope := queue.Scope{AccountID: uuid.New(), EnvID: uuid.New(), FunctionID: uuid.New()}
	dbcID := ulid.Make()
	existing, err := shard.DebounceCreate(ctx, scope, "k1", dbcID, []byte(`{"e":{"ts":1}}`), 10*time.Second)
	require.NoError(t, err)
	require.Nil(t, existing)

	existing2, err := shard.DebounceCreate(ctx, scope, "k1", ulid.Make(), []byte(`{"e":{"ts":2}}`), 10*time.Second)
	require.NoError(t, err)
	require.NotNil(t, existing2)
	require.Equal(t, dbcID, *existing2)
}

type kvTestLog struct {
	stage  func() uint64
	finish func(uint64)
}

func (l kvTestLog) Stage(_ []byte) (kvstore.Staged, error) {
	return kvstore.Staged{LSN: l.stage()}, nil
}

func (l kvTestLog) Finish(_ context.Context, s kvstore.Staged) error {
	l.finish(s.LSN)
	return nil
}

func (l kvTestLog) WaitCommitted(_ context.Context, _ uint64) error { return nil }
