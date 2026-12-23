package ssqueue_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution/debounce"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/singleton"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/inngest"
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

	snap, err := shard.Inspect(context.Background(), ssqueue.InspectOptions{GroupScope: &fnID})
	require.NoError(t, err)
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
		ssqueue.WithFIFOFunc(func(queue.QueueItem) bool { return true }),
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
	ownedBy map[uuid.UUID]ulid.ULID
	blocked atomic.Int32
}

func newSingleSlotCapacityManager() *singleSlotCapacityManager {
	return &singleSlotCapacityManager{ownedBy: make(map[uuid.UUID]ulid.ULID)}
}

func (m *singleSlotCapacityManager) Check(context.Context, *constraintapi.CapacityCheckRequest) (*constraintapi.CapacityCheckResponse, errs.UserError, errs.InternalError) {
	return &constraintapi.CapacityCheckResponse{}, nil, nil
}

func (m *singleSlotCapacityManager) Acquire(_ context.Context, req *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, busy := m.ownedBy[req.FunctionID]; busy {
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
	m.ownedBy[req.FunctionID] = lid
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
	for fnID, lid := range m.ownedBy {
		if lid == req.LeaseID {
			delete(m.ownedBy, fnID)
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
		snap, err := shard.Inspect(ctx, ssqueue.InspectOptions{})
		return err == nil && cm.blocked.Load() >= 1 && snap.Stats.ParkedPointerCount == 1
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

	snap, err := shard.Inspect(ctx, ssqueue.InspectOptions{})
	require.NoError(t, err)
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

	// Now run2 can enqueue and own the singleton lock.
	qi2, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "sgl-2",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        item2,
	}, time.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	// Dequeueing run1 must NOT release run2's lock.
	require.NoError(t, shard.Dequeue(ctx, qi1))
	owner, err := shard.SingletonGetRunID(ctx, scope, sglKey)
	require.NoError(t, err)
	require.NotNil(t, owner)
	require.Equal(t, run2, *owner)

	// Dequeueing run2's last item automatically releases run2's singleton lock.
	lid2, err := shard.Lease(ctx, qi2, 10*time.Second, time.Now())
	require.NoError(t, err)
	qi2.LeaseID = lid2
	require.NoError(t, shard.Dequeue(ctx, qi2))

	owner, err = shard.SingletonGetRunID(ctx, scope, sglKey)
	require.NoError(t, err)
	require.Nil(t, owner)
}

func TestDurableCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	acctID, envID := uuid.New(), uuid.New()
	fn1, fn2 := uuid.New(), uuid.New()

	// open durable embedded shard, enqueue 8 items, checkpoint, enqueue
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

	require.Zero(t, shard1.LocalBackend().QueueGroup().LastCheckpointLSN())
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

	// reopen in the same dir and run queueProcessor; all 12 items must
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

	// Part 1: awaitingConfirm defers ptrA while its unreserved items are
	// provisionally claimed (e.g. during a 10ms constraint check) so another
	// worker immediately grabs ptrB; ConfirmLease releases the deferral.
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "a-0",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnA, ulid.Make(), "a-0", queue.KindStart),
	}, now.Add(-time.Millisecond), queue.EnqueueOpts{})
	require.NoError(t, err)

	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "b-0",
		FunctionID:  fnB,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnB, ulid.Make(), "b-0", queue.KindStart),
	}, now, queue.EnqueueOpts{})
	require.NoError(t, err)

	claim1, err := lb.ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 1, Provisional: true, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	require.Len(t, claim1.Items, 1)
	ptr1 := claim1.Pointer
	require.True(t, hub.IsAwaitingConfirm(ptr1), "provisional ClaimWork must defer pointer in awaitingConfirm")

	// While worker 1 leases ptr1 (e.g. during 10ms constraint check), worker 2
	// must receive the OTHER pointer immediately.
	claim2, err := lb.ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 1, Provisional: true, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	require.Len(t, claim2.Items, 1)
	require.NotEqual(t, ptr1, claim2.Pointer, "worker 2 must grab another pointer while ptr1 is awaitingConfirm")

	// ConfirmLease immediately clears awaitingConfirm on ptr1 so newly arrived
	// work on ptr1 becomes claimable right away.
	_, err = lb.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash:   claim1.Items[0].ItemIDHash,
		LeaseToken:   claim1.Items[0].LeaseToken,
		LogicalToken: claim1.Items[0].LogicalToken,
	})
	require.NoError(t, err)
	require.False(t, hub.IsAwaitingConfirm(ptr1), "ConfirmLease must immediately release awaitingConfirm deferral")

	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "a-1",
		FunctionID:  fnA,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnA, ulid.Make(), "a-1", queue.KindStart),
	}, now.Add(-time.Millisecond), queue.EnqueueOpts{})
	require.NoError(t, err)

	claim3, err := lb.ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 1, Provisional: false, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	require.Len(t, claim3.Items, 1)
	require.Equal(t, ptr1, claim3.Pointer, "ptr1's second item must be immediately claimable after ConfirmLease")

	// Clean up part 1 leases.
	_, err = lb.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash:   claim2.Items[0].ItemIDHash,
		LeaseToken:   claim2.Items[0].LeaseToken,
		LogicalToken: claim2.Items[0].LogicalToken,
	})
	require.NoError(t, err)
	for _, it := range append(append(claim1.Items, claim2.Items...), claim3.Items...) {
		require.NoError(t, lb.AckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
		}))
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

	// Verify account & prod/preview env priority hooks apply cleanly through Shard
	// with both default PriorityProfile (500/350/150; 400/100) and custom overrides.
	require.Equal(t, ssqueue.DefaultPriorityProfile(), shard.PriorityProfile())
	acctEnt := uuid.New()
	acctPro := uuid.New()
	acctFree := uuid.New()
	envProd := uuid.New()
	envPreview := uuid.New()
	require.NoError(t, shard.SetEnterpriseAccountPriority(ctx, acctEnt, 1))
	require.NoError(t, shard.SetProAccountPriority(ctx, acctPro, 1))
	require.NoError(t, shard.SetFreeAccountPriority(ctx, acctFree, 1))
	require.NoError(t, shard.SetProductionEnvPriority(ctx, envProd, 1))
	require.NoError(t, shard.SetPreviewEnvPriority(ctx, envPreview, 1))
	ptrEnt := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: acctEnt, L2: uuid.New(), L4: uuid.New()},
		BucketID: 1,
	}
	ptrFree := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: acctFree, L2: uuid.New(), L4: uuid.New()},
		BucketID: 1,
	}
	ptrProd := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: acctPro, L2: envProd, L4: uuid.New()},
		BucketID: 1,
	}
	ptrPreview := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: acctPro, L2: envPreview, L4: uuid.New()},
		BucketID: 1,
	}
	require.Equal(t, ssqueue.PriorityAccountEnterprise, hub.EffectivePriority(ptrEnt))
	require.Equal(t, ssqueue.PriorityAccountFree, hub.EffectivePriority(ptrFree))
	require.Equal(t, ssqueue.PriorityEnvProduction, hub.EffectivePriority(ptrProd))
	require.Equal(t, ssqueue.PriorityEnvPreview, hub.EffectivePriority(ptrPreview))

	customShard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithReadyHubMaxEntriesPerL1(64),
		ssqueue.WithPriorityProfile(ssqueue.PriorityProfile{
			AccountEnterprise: 800,
			EnvProduction:     600,
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, customShard.Close()) })
	require.Equal(t, ssqueue.PriorityProfile{
		AccountFree:       ssqueue.PriorityAccountFree,
		AccountPro:        ssqueue.PriorityAccountPro,
		AccountEnterprise: 800,
		EnvProduction:     600,
		EnvPreview:        ssqueue.PriorityEnvPreview,
	}, customShard.PriorityProfile())
	customHub := customShard.LocalBackend().ReadyHub()
	require.Equal(t, 64, customHub.MaxEntriesPerL1())
	// Verify FromStoreScopePriorityReq bridges stqueue.PriorityProfile builders
	// and ScopeLevelPointer requests directly into Shard.SetScopePriority.
	customProf := customShard.PriorityProfile()
	require.NoError(t, customShard.SetScopePriority(ctx, ssqueue.FromStoreScopePriorityReq(customProf.EnterpriseAccountPriorityReq(acctEnt, 1))))
	require.NoError(t, customShard.SetScopePriority(ctx, ssqueue.FromStoreScopePriorityReq(customProf.ProductionEnvPriorityReq(envProd, 1))))
	require.NoError(t, customShard.SetPreviewEnvPriority(ctx, envPreview, 1))
	require.Equal(t, uint16(800), customHub.EffectivePriority(ptrEnt))
	require.Equal(t, uint16(600), customHub.EffectivePriority(ptrProd))
	require.Equal(t, ssqueue.PriorityEnvPreview, customHub.EffectivePriority(ptrPreview))
	ptrOverrideReq := ssqueue.FromStoreScopePriorityReq(stqueue.SetScopePriorityReq{
		Level:    stqueue.ScopeLevelPointer,
		Pointer:  ptrPreview,
		Priority: 444,
		Version:  1,
		Explicit: true,
	})
	require.NotNil(t, ptrOverrideReq.Pointer)
	require.Equal(t, ptrPreview, *ptrOverrideReq.Pointer)
	require.NoError(t, customShard.SetScopePriority(ctx, ptrOverrideReq))
	require.Equal(t, uint16(444), customHub.EffectivePriority(ptrPreview))

	// Exercise real SelectNext strict per-tier selection end-to-end through
	// ssqueue.Shard:
	//   - L1: Enterprise (500) / Pro (350) / unset Free (default 150) => 50/35/15%
	//   - L2 inside Enterprise: Prod (400) vs unset Preview (100) => 4:1 (80/20%)
	//   - L4 inside Prod (400): boosted L4 (200) vs unset sibling L4 (100) => 2:1 (66.7/33.3%)
	tierShard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithReadyHubMaxEntriesPerL1(32),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tierShard.Close()) })
	tierHub := tierShard.LocalBackend().ReadyHub()
	require.Equal(t, 32, tierHub.MaxEntriesPerL1())

	tierEnt := uuid.New()
	tierPro := uuid.New()
	tierFreeUnset := uuid.New()
	tierProdEnv := uuid.New()
	tierPrevEnvUnset := uuid.New()
	tierProdApp := uuid.New()
	tierFnBoost := uuid.New()
	tierFnNormal := uuid.New()
	tierFnPrev := uuid.New()
	tierFnPro := uuid.New()
	tierFnFree := uuid.New()

	require.NoError(t, tierShard.SetEnterpriseAccountPriority(ctx, tierEnt, 1))
	require.NoError(t, tierShard.SetProAccountPriority(ctx, tierPro, 1))
	// Intentionally leave tierFreeUnset unset at L1 (defaults to 150) and
	// tierPrevEnvUnset unset at L2 (defaults to 100).
	require.NoError(t, tierShard.SetProductionEnvPriority(ctx, tierProdEnv, 1))
	require.NoError(t, tierShard.SetScopePriority(ctx, ssqueue.FromStoreScopePriorityReq(stqueue.SetScopePriorityReq{
		Level:    stqueue.ScopeLevelL4,
		ScopeID:  tierFnBoost,
		Priority: 200,
		Version:  1,
		Explicit: true,
	})))

	enqTier := func(acct, env, app, fn uuid.UUID, jobID string) {
		runID := ulid.MustNew(ulid.Timestamp(clk.Now()), rand.Reader)
		it := makeItem(acct, env, fn, runID, jobID, queue.KindStart)
		it.Identifier.AppID = app
		_, enqErr := tierShard.EnqueueItem(ctx, queue.QueueItem{
			ID:          jobID,
			FunctionID:  fn,
			WorkspaceID: env,
			Data:        it,
		}, clk.Now().Add(-10*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, enqErr)
	}
	enqTier(tierEnt, tierProdEnv, tierProdApp, tierFnBoost, "tier-ent-prod-boost")
	enqTier(tierEnt, tierProdEnv, tierProdApp, tierFnNormal, "tier-ent-prod-normal")
	enqTier(tierEnt, tierPrevEnvUnset, uuid.New(), tierFnPrev, "tier-ent-prev-unset")
	enqTier(tierPro, uuid.New(), uuid.New(), tierFnPro, "tier-pro")
	enqTier(tierFreeUnset, uuid.New(), uuid.New(), tierFnFree, "tier-free-unset")
	require.NoError(t, tierHub.VerifyInvariants())

	tierNowMS := clk.NowMS()
	var entW, proW, freeW, prodW, prevW, boostW, normW, totTierW int
	for range 20_000 {
		seq := tierHub.SelectSeq()
		p, _, _, _, ok := tierHub.SelectNext(tierNowMS, 0)
		require.True(t, ok)
		if seq%stqueue.EarliestDuePickInterval == 0 {
			continue
		}
		totTierW++
		switch p.Scope.L1 {
		case [16]byte(tierEnt):
			entW++
			switch p.Scope.L2 {
			case [16]byte(tierProdEnv):
				prodW++
				switch p.Scope.L4 {
				case [16]byte(tierFnBoost):
					boostW++
				case [16]byte(tierFnNormal):
					normW++
				}
			case [16]byte(tierPrevEnvUnset):
				prevW++
			}
		case [16]byte(tierPro):
			proW++
		case [16]byte(tierFreeUnset):
			freeW++
		}
	}
	require.InDelta(t, 0.50, float64(entW)/float64(totTierW), 0.025, "Enterprise L1 share should be ~50%%")
	require.InDelta(t, 0.35, float64(proW)/float64(totTierW), 0.025, "Pro L1 share should be ~35%%")
	require.InDelta(t, 0.15, float64(freeW)/float64(totTierW), 0.025, "unset Free L1 share should default to ~15%%")
	require.InDelta(t, 0.80, float64(prodW)/float64(prodW+prevW), 0.03, "Prod (400) vs unset Preview (100) inside Enterprise should be 4:1 (80%%)")
	require.InDelta(t, 2.0/3.0, float64(boostW)/float64(boostW+normW), 0.03, "L4 boost (200) vs unset sibling (100) inside Prod (400) should be 2:1 (66.7%%)")

	// Put ptrLow earlier than ptrHigh so ptrLow is the global earliest-due.
	nowMS := clk.NowMS()
	hub.OnPointerReady(ptrLow, nowMS-5000, 100)
	hub.OnPointerReady(ptrHigh, nowMS-1000, 100)

	const trials = 400
	var lowPicks, highPicks int
	for range trials {
		ptr, _, _, _, ok := hub.SelectNext(nowMS, 0)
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

	// Build a real in-memory pkg/statestore/kvengine.Table to verify
	// NewKVStoreBackend + NewCluster wiring.
	memEng := kvengine.NewMemEngine()
	var kvTbl *kvengine.Table
	var lsn uint64
	log := kvTestLog{
		stage: func() uint64 { lsn++; return lsn },
		finish: func(cur uint64) {
			kvTbl.AdvanceCommit(cur)
			_ = kvTbl.Commit(cur)
		},
	}
	var err error
	kvTbl, err = kvengine.NewTable(kvengine.TableOptions{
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

func (l kvTestLog) Stage(_ []byte) (kvengine.Staged, error) {
	return kvengine.Staged{LSN: l.stage()}, nil
}

func (l kvTestLog) Finish(_ context.Context, s kvengine.Staged) error {
	l.finish(s.LSN)
	return nil
}

func (l kvTestLog) WaitCommitted(_ context.Context, _ uint64) error { return nil }

// -----------------------------------------------------------------------------
// Cold GetItem, PeekPointer, ScopeStats, MutateItemByID,
// Atomic 30m seenRing, Replicated Scope Priority/Pause, and Custom Bucketing
// -----------------------------------------------------------------------------

func TestSSQueue_ColdGetItemAndPeekPointer(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	dir := t.TempDir()

	shard, err := ssqueue.NewEmbedded(dir,
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
	runA := ulid.Make()
	runB := ulid.Make()

	const total = 25
	baseAt := clk.Now()
	enqueued := make([]queue.QueueItem, 0, total)
	for i := range total {
		runID := runA
		if i%2 == 1 {
			runID = runB
		}
		jid := fmt.Sprintf("cold-job-%02d", i)
		it := makeItem(acctID, envID, fnID, runID, jid, queue.KindEdge)
		it.GroupID = fmt.Sprintf("payload-tag-%02d", i)
		at := baseAt.Add(time.Duration(i) * time.Millisecond)
		if i >= 6 {
			at = baseAt.Add(2*time.Minute + time.Duration(i)*time.Millisecond)
		}
		qi, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          jid,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        it,
		}, at, queue.EnqueueOpts{})
		require.NoError(t, err)
		enqueued = append(enqueued, qi)
	}

	// Flush & checkpoint so cold-routed items are durable on disk.
	clk.Advance(time.Second)
	ckptLSN, err := shard.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Greater(t, ckptLSN, uint64(0))

	st, err := shard.Client().Stats(ctx)
	require.NoError(t, err)
	require.Greater(t, st.ColdItemCount, int64(0), "expected far-future items in cold storage")
	require.Equal(t, int64(total), st.BacklogSize)

	// Locate at least one confirmed cold-spilled item and verify LoadQueueItem + ItemExists.
	coldCount := 0
	for i, qi := range enqueued {
		raw, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ssqueue.ItemIDHash(qi.ID)})
		require.NoError(t, err)
		if raw.Location == stqueue.ItemLocCold {
			coldCount++
		}
		loaded, err := shard.LoadQueueItem(ctx, qi.ID)
		require.NoError(t, err)
		require.Equal(t, qi.ID, loaded.ID)
		require.Equal(t, fmt.Sprintf("payload-tag-%02d", i), loaded.Data.GroupID)
		require.Equal(t, qi.Data.Identifier.RunID, loaded.Data.Identifier.RunID)

		exists, err := shard.ItemExists(ctx, scope, qi.ID)
		require.NoError(t, err)
		require.True(t, exists)
	}
	require.Greater(t, coldCount, 0, "expected cold-located items readable via LoadQueueItem")

	missingExists, err := shard.ItemExists(ctx, scope, "does-not-exist")
	require.NoError(t, err)
	require.False(t, missingExists)

	// ItemsByRunID and RunJobs must decode full payloads across Hot and Cold items.
	runAItems, err := shard.ItemsByRunID(ctx, scope, runA)
	require.NoError(t, err)
	require.Len(t, runAItems, 13) // indices 0,2,...,24
	for _, it := range runAItems {
		require.Equal(t, runA, it.Data.Identifier.RunID)
		require.True(t, strings.HasPrefix(it.Data.GroupID, "payload-tag-"))
	}
	jobsB, err := shard.RunJobs(ctx, scope, runB, 50, 0)
	require.NoError(t, err)
	require.Len(t, jobsB, 12) // indices 1,3,...,23
	for _, j := range jobsB {
		rawQI, ok := j.Raw.(*queue.QueueItem)
		require.True(t, ok)
		require.Equal(t, runB, rawQI.Data.Identifier.RunID)
		require.True(t, strings.HasPrefix(rawQI.Data.GroupID, "payload-tag-"))
	}

	// Non-destructive Peek & ItemsByPartition across Hot + Cold.
	part := &queue.QueuePartition{
		ID:         fnID.String(),
		AccountID:  acctID,
		EnvID:      &envID,
		FunctionID: &fnID,
	}
	peeked, err := shard.Peek(ctx, part, clk.Now().Add(time.Hour), 50)
	require.NoError(t, err)
	require.Len(t, peeked, total)
	for i := 1; i < len(peeked); i++ {
		require.LessOrEqual(t, peeked[i-1].AtMS, peeked[i].AtMS, "Peek must return items sorted by AtMS")
	}

	seq, err := shard.ItemsByPartition(ctx, scope, fnID.String(), time.Time{}, time.Time{})
	require.NoError(t, err)
	var iterCount int
	for it := range seq {
		require.NotEmpty(t, it.ID)
		iterCount++
	}
	require.Equal(t, total, iterCount)

	// Verify ScopeStats / PartitionSize / StatusCount / PartitionByID / RunningCount.
	scopePath := ssqueue.ScopePathForScope(scope, "")
	ss, err := shard.ScopeStats(ctx, scopePath, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.Equal(t, int64(total), ss.ReadyCount+ss.ColdCount+ss.FutureCount)
	require.Greater(t, ss.ColdCount, int64(0))
	require.Equal(t, int64(0), ss.InProgCount)

	partSize, err := shard.PartitionSize(ctx, scope, fnID.String(), clk.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, int64(total), partSize)

	readyStatus, err := shard.StatusCount(ctx, scope, "ready")
	require.NoError(t, err)
	require.Equal(t, int64(total), readyStatus)

	// Lease 1 item and check RunningCount & PartitionByID reflect InProgCount == 1.
	lid, err := shard.Lease(ctx, enqueued[0], 10*time.Second, clk.Now())
	require.NoError(t, err)
	running, err := shard.RunningCount(ctx, scope)
	require.NoError(t, err)
	require.Equal(t, int64(1), running)

	partInfo, err := shard.PartitionByID(ctx, scope, fnID.String())
	require.NoError(t, err)
	require.Equal(t, 1, partInfo.InProgress)
	require.Equal(t, total-1, partInfo.Ready)

	// Dequeue the leased item, then drain all remaining 24 items cleanly (proving
	// Peek / LoadQueueItem / ItemsByPartition were 100% non-destructive!).
	enqueued[0].LeaseID = lid
	require.NoError(t, shard.Dequeue(ctx, enqueued[0]))

	// Advance clock past the 2m direct-to-cold lead and promote due cold items
	// before draining all remaining 24 items.
	clk.Advance(3 * time.Minute)
	_, err = shard.PromoteDue(ctx)
	require.NoError(t, err)

	drained := 1
	for drained < total {
		cw, err := shard.Client().ClaimWork(ctx, ssqueue.ClaimWorkReq{
			MaxItems: 8,
			Timeout:  50 * time.Millisecond,
		})
		require.NoError(t, err)
		require.NotEmpty(t, cw.Items, "expected remaining cold+hot items to drain cleanly (drained=%d/%d)", drained, total)
		for _, ci := range cw.Items {
			qi, err := ssqueue.DecodeQueueItem(ci.Payload)
			require.NoError(t, err)
			lid := ssqueue.EncodeLeaseID(ci.LeaseExpiresAtMS, ci.Pointer.Slot(), ci.LeaseToken)
			qi.LeaseID = &lid
			require.NoError(t, shard.Dequeue(ctx, qi))
			drained++
		}
	}
	require.Equal(t, total, drained)

	depth, err := shard.TotalSystemQueueDepth(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), depth)
}

func TestSSQueue_UnleasedMutateItemByID_HotAndCold(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	dir := t.TempDir()

	shard, err := ssqueue.NewEmbedded(dir,
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
	baseAt := clk.Now()

	const total = 14
	rawIDs := make([]string, total)
	items := make([]queue.QueueItem, total)
	for i := range total {
		rawIDs[i] = fmt.Sprintf("mut-job-%02d", i)
		it := makeItem(acctID, envID, fnID, ulid.Make(), rawIDs[i], queue.KindEdge)
		it.Attempt = 2
		it.GroupID = rawIDs[i]
		at := baseAt.Add(time.Duration(i) * time.Millisecond)
		if i >= 6 {
			at = baseAt.Add(2*time.Minute + time.Duration(i)*time.Millisecond)
		}
		qi, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          rawIDs[i],
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        it,
		}, at, queue.EnqueueOpts{})
		require.NoError(t, err)
		items[i] = qi
	}

	clk.Advance(3 * time.Minute)
	_, err = shard.FlushAndCheckpoint(ctx)
	require.NoError(t, err)

	// Partition indices into verified hot vs cold items.
	var hotIdxs, coldIdxs []int
	for i, qi := range items {
		si, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ssqueue.ItemIDHash(qi.ID)})
		require.NoError(t, err)
		switch si.Location {
		case stqueue.ItemLocHot:
			hotIdxs = append(hotIdxs, i)
		case stqueue.ItemLocCold:
			coldIdxs = append(coldIdxs, i)
		}
	}
	require.GreaterOrEqual(t, len(hotIdxs), 3, "need at least 3 hot items")
	require.GreaterOrEqual(t, len(coldIdxs), 4, "need at least 4 cold items")

	hotResched, hotReset, hotRemove := hotIdxs[0], hotIdxs[1], hotIdxs[2]
	coldResched, coldReset, coldDequeue, coldRemove := coldIdxs[0], coldIdxs[1], coldIdxs[2], coldIdxs[3]

	// 1. RequeueByJobID on both hot and cold items pushes AtMS 30s into the future.
	futureAt := clk.Now().Add(30 * time.Second)
	require.NoError(t, shard.RequeueByJobID(ctx, rawIDs[hotResched], futureAt))
	require.NoError(t, shard.RequeueByJobID(ctx, rawIDs[coldResched], futureAt))

	gotHotResched, err := shard.LoadQueueItem(ctx, items[hotResched].ID)
	require.NoError(t, err)
	require.Equal(t, futureAt.UnixMilli(), gotHotResched.AtMS)

	gotColdResched, err := shard.LoadQueueItem(ctx, items[coldResched].ID)
	require.NoError(t, err)
	require.Equal(t, futureAt.UnixMilli(), gotColdResched.AtMS)

	// 2. ResetAttemptsByJobID on both hot and cold items resets Data.Attempt and StoredItem.Attempt to 0.
	require.NoError(t, shard.ResetAttemptsByJobID(ctx, scope, items[hotReset].ID))
	require.NoError(t, shard.ResetAttemptsByJobID(ctx, scope, items[coldReset].ID))

	gotHotReset, err := shard.LoadQueueItem(ctx, items[hotReset].ID)
	require.NoError(t, err)
	require.Equal(t, 0, gotHotReset.Data.Attempt)

	gotColdReset, err := shard.LoadQueueItem(ctx, items[coldReset].ID)
	require.NoError(t, err)
	require.Equal(t, 0, gotColdReset.Data.Attempt)

	// 3. DequeueByJobID (cold) and RemoveQueueItem (hot & cold).
	require.NoError(t, shard.DequeueByJobID(ctx, items[coldDequeue].ID))
	require.NoError(t, shard.RemoveQueueItem(ctx, scope, fnID.String(), items[hotRemove].ID))
	require.NoError(t, shard.RemoveQueueItem(ctx, scope, fnID.String(), items[coldRemove].ID))

	for _, delIdx := range []int{coldDequeue, hotRemove, coldRemove} {
		exists, err := shard.ItemExists(ctx, scope, items[delIdx].ID)
		require.NoError(t, err)
		require.False(t, exists)
		_, err = shard.LoadQueueItem(ctx, items[delIdx].ID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	}

	// 4. Drain all currently due items: rescheduled items must NOT appear yet, deleted must NOT appear.
	deletedSet := map[string]bool{
		rawIDs[coldDequeue]: true,
		rawIDs[hotRemove]:   true,
		rawIDs[coldRemove]:  true,
	}
	reschedSet := map[string]bool{
		rawIDs[hotResched]:  true,
		rawIDs[coldResched]: true,
	}
	seenNow := make(map[string]bool)
	for {
		cw, err := shard.Client().ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 8, Timeout: 20 * time.Millisecond})
		require.NoError(t, err)
		if len(cw.Items) == 0 {
			break
		}
		for _, ci := range cw.Items {
			qi, err := ssqueue.DecodeQueueItem(ci.Payload)
			require.NoError(t, err)
			require.False(t, deletedSet[qi.Data.GroupID], "deleted item %s must not be claimed", qi.Data.GroupID)
			require.False(t, reschedSet[qi.Data.GroupID], "future-rescheduled item %s must not be claimed early", qi.Data.GroupID)
			seenNow[qi.Data.GroupID] = true
			lid := ssqueue.EncodeLeaseID(ci.LeaseExpiresAtMS, ci.Pointer.Slot(), ci.LeaseToken)
			qi.LeaseID = &lid
			require.NoError(t, shard.Dequeue(ctx, qi))
		}
	}
	require.Len(t, seenNow, total-len(deletedSet)-len(reschedSet))

	// 5. Advance clock past futureAt, promote due L0 items, and verify both rescheduled items claim cleanly.
	clk.Advance(31 * time.Second)
	_, err = shard.PromoteDue(ctx)
	require.NoError(t, err)

	seenLater := make(map[string]bool)
	for len(seenLater) < len(reschedSet) {
		cw, err := shard.Client().ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 4, Timeout: 50 * time.Millisecond})
		require.NoError(t, err)
		require.NotEmpty(t, cw.Items, "expected rescheduled items to become due after clock advance")
		for _, ci := range cw.Items {
			qi, err := ssqueue.DecodeQueueItem(ci.Payload)
			require.NoError(t, err)
			seenLater[qi.Data.GroupID] = true
			lid := ssqueue.EncodeLeaseID(ci.LeaseExpiresAtMS, ci.Pointer.Slot(), ci.LeaseToken)
			qi.LeaseID = &lid
			require.NoError(t, shard.Dequeue(ctx, qi))
		}
	}
	require.True(t, seenLater[rawIDs[hotResched]])
	require.True(t, seenLater[rawIDs[coldResched]])

	depth, err := shard.TotalSystemQueueDepth(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), depth)
}

type spyingKV struct {
	inner    ssqueue.KVBackend
	idemGets atomic.Int64
	idemPuts atomic.Int64
}

func (s *spyingKV) Get(ctx context.Context, key string) (ssqueue.KVEntry, bool, error) {
	if strings.HasPrefix(key, "idemp:") {
		s.idemGets.Add(1)
	}
	return s.inner.Get(ctx, key)
}

func (s *spyingKV) Put(ctx context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error) {
	if strings.HasPrefix(key, "idemp:") {
		s.idemPuts.Add(1)
	}
	return s.inner.Put(ctx, key, value, ttl, expectedVersion)
}

func (s *spyingKV) Delete(ctx context.Context, key string, expectedVersion int64) error {
	return s.inner.Delete(ctx, key, expectedVersion)
}

func (s *spyingKV) Close() error { return s.inner.Close() }

func TestSSQueue_AtomicSeenRingSurvivesCrashRecovery(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	dir := t.TempDir()

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	runLive := ulid.Make()
	runCkpt := ulid.Make()
	runWAL := ulid.Make()

	// Session 1: enqueue + live dup check + atomic 30m seenRing ack (both checkpointed & WAL-only).
	kv1 := &spyingKV{inner: ssqueue.NewMemKV(clk)}
	shard1, err := ssqueue.NewEmbedded(dir,
		ssqueue.WithClock(clk),
		ssqueue.WithKV(kv1),
		ssqueue.WithIdempotencyTTL(30*time.Minute),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)

	// 1. Live item duplicate returns QueueItemExistsError with existing RunID.
	_, err = shard1.EnqueueItem(ctx, queue.QueueItem{
		ID:          "seen-live",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, runLive, "seen-live", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	_, err = shard1.EnqueueItem(ctx, queue.QueueItem{
		ID:          "seen-live",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "seen-live", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{})
	var liveDupErr queue.QueueItemExistsError
	require.ErrorAs(t, err, &liveDupErr)
	require.ErrorIs(t, err, queue.ErrQueueItemExists)
	require.NotNil(t, liveDupErr.RunID)
	require.Equal(t, runLive, *liveDupErr.RunID)

	// 2. Enqueue -> Lease -> Dequeue "seen-ckpt" (30m seenRing) -> Checkpoint.
	qiCkpt, err := shard1.EnqueueItem(ctx, queue.QueueItem{
		ID:          "seen-ckpt",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, runCkpt, "seen-ckpt", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)
	lidCkpt, err := shard1.Lease(ctx, qiCkpt, 10*time.Second, clk.Now())
	require.NoError(t, err)
	qiCkpt.LeaseID = lidCkpt
	require.NoError(t, shard1.Dequeue(ctx, qiCkpt))

	_, err = shard1.FlushAndCheckpoint(ctx)
	require.NoError(t, err)

	// 3. Enqueue -> Lease -> Dequeue "seen-wal" in WAL tail after checkpoint.
	qiWAL, err := shard1.EnqueueItem(ctx, queue.QueueItem{
		ID:          "seen-wal",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, runWAL, "seen-wal", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)
	lidWAL, err := shard1.Lease(ctx, qiWAL, 10*time.Second, clk.Now())
	require.NoError(t, err)
	qiWAL.LeaseID = lidWAL
	require.NoError(t, shard1.Dequeue(ctx, qiWAL))

	// Zero KV reads and zero KV writes for <=1h post-dequeue idempotency!
	require.Equal(t, int64(0), kv1.idemPuts.Load(), "30m seenRing must not write KV tombstones")
	require.Equal(t, int64(0), kv1.idemGets.Load(), "30m seenRing must not read KV on enqueue")

	require.NoError(t, shard1.Close())

	// Session 2: reopen same dir with a brand-new empty KV (proving recovery is 100% from WAL/checkpoint seenRing).
	kv2 := &spyingKV{inner: ssqueue.NewMemKV(clk)}
	shard2, err := ssqueue.NewEmbedded(dir,
		ssqueue.WithClock(clk),
		ssqueue.WithKV(kv2),
		ssqueue.WithIdempotencyTTL(30*time.Minute),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard2.Close()) })

	for _, jid := range []string{"seen-ckpt", "seen-wal"} {
		_, err := shard2.EnqueueItem(ctx, queue.QueueItem{
			ID:          jid,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, ulid.Make(), jid, queue.KindStart),
		}, clk.Now(), queue.EnqueueOpts{})
		var idemErr queue.QueueItemExistsError
		require.ErrorAs(t, err, &idemErr)
		require.ErrorIs(t, err, queue.ErrQueueItemExists)
		require.Nil(t, idemErr.RunID, "seenRing duplicate %s must have nil RunID", jid)
	}
	require.Equal(t, int64(0), kv2.idemGets.Load(), "seenRing recovery check must require 0 KV reads")

	// Live item also still reports its original RunID after recovery.
	_, err = shard2.EnqueueItem(ctx, queue.QueueItem{
		ID:          "seen-live",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "seen-live", queue.KindStart),
	}, clk.Now(), queue.EnqueueOpts{})
	var liveDupAfter queue.QueueItemExistsError
	require.ErrorAs(t, err, &liveDupAfter)
	require.NotNil(t, liveDupAfter.RunID)
	require.Equal(t, runLive, *liveDupAfter.RunID)

	// Advance past 30m TTL -> both seenRing entries expire and can be re-enqueued.
	clk.Advance(31 * time.Minute)
	for _, jid := range []string{"seen-ckpt", "seen-wal"} {
		_, err := shard2.EnqueueItem(ctx, queue.QueueItem{
			ID:          jid,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, ulid.Make(), jid, queue.KindStart),
		}, clk.Now(), queue.EnqueueOpts{})
		require.NoError(t, err, "expired seenRing item %s should re-enqueue after 31m", jid)
	}
}

func TestSSQueue_ReplicatedScopePriorityAndPauseSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	dir := t.TempDir()

	acctID, envID := uuid.New(), uuid.New()
	fnPaused, fnLow, fnHigh, fnHinted := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	// Session 1: configure priorities (via hint & explicit) + pause fnPaused, enqueue, checkpoint, close.
	shard1, err := ssqueue.NewEmbedded(dir,
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
		ssqueue.WithPriorityWeightFunc(func(_ context.Context, item queue.QueueItem) uint16 {
			if item.FunctionID == fnHinted {
				return 333
			}
			return 0
		}),
	)
	require.NoError(t, err)

	now := clk.Now()
	enqueueFn := func(sh *ssqueue.Shard, fn uuid.UUID, jid string) {
		it := makeItem(acctID, envID, fn, ulid.Make(), jid, queue.KindStart)
		it.GroupID = jid
		_, err := sh.EnqueueItem(ctx, queue.QueueItem{
			ID:          jid,
			FunctionID:  fn,
			WorkspaceID: envID,
			Data:        it,
		}, now, queue.EnqueueOpts{})
		require.NoError(t, err)
	}

	enqueueFn(shard1, fnPaused, "job-paused")
	enqueueFn(shard1, fnLow, "job-low")
	enqueueFn(shard1, fnHigh, "job-high")
	enqueueFn(shard1, fnHinted, "job-hinted-1")

	// Verify WithPriorityWeightFunc set fnHinted's priority via EnqueueReq.PriorityHint.
	ptrHinted, _ := ssqueue.PointerKeyForItem(queue.QueueItem{
		FunctionID:  fnHinted,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnHinted, ulid.Make(), "job-hinted-1", queue.KindStart),
	})
	require.Equal(t, uint16(333), shard1.LocalBackend().ReadyHub().EffectivePriority(ptrHinted))

	// Explicit override beats hint, and subsequent lower-version hint does NOT clobber explicit override.
	require.NoError(t, shard1.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityL1, ScopeID: acctID, Priority: 50, Explicit: true,
	}))
	require.NoError(t, shard1.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityL4, ScopeID: fnLow, Priority: 10, Explicit: true,
	}))
	require.NoError(t, shard1.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityL4, ScopeID: fnHigh, Priority: 1000, Explicit: true,
	}))
	require.NoError(t, shard1.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityL4, ScopeID: fnHinted, Priority: 500, Version: 10, Explicit: true,
	}))
	enqueueFn(shard1, fnHinted, "job-hinted-2") // hint=333 (version 0) must not overwrite explicit 500 (version 10)
	require.Equal(t, uint16(500), shard1.LocalBackend().ReadyHub().EffectivePriority(ptrHinted))

	// Pause fnPaused via replicated PauseScope.
	require.NoError(t, shard1.PauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: fnPaused,
	}))
	paused1, err := shard1.IsScopePaused(ctx, stqueue.ScopeLevelL4, fnPaused)
	require.NoError(t, err)
	require.True(t, paused1)

	_, err = shard1.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.NoError(t, shard1.Close())

	// Session 2: reopen same dir; paused state & priorities must survive restart!
	shard2, err := ssqueue.NewEmbedded(dir,
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard2.Close()) })

	paused2, err := shard2.IsScopePaused(ctx, stqueue.ScopeLevelL4, fnPaused)
	require.NoError(t, err)
	require.True(t, paused2)
	hub2 := shard2.LocalBackend().ReadyHub()
	require.Equal(t, uint16(10), hub2.EffectivePriority(stqueue.PointerKey{Scope: stqueue.ScopePath{L1: acctID, L2: envID, L4: fnLow}}))
	require.Equal(t, uint16(1000), hub2.EffectivePriority(stqueue.PointerKey{Scope: stqueue.ScopePath{L1: acctID, L2: envID, L4: fnHigh}}))
	require.Equal(t, uint16(500), hub2.EffectivePriority(stqueue.PointerKey{Scope: stqueue.ScopePath{L1: acctID, L2: envID, L4: fnHinted}}))
	require.Equal(t, uint16(50), hub2.EffectivePriority(stqueue.PointerKey{Scope: stqueue.ScopePath{L1: acctID, L2: envID, L4: uuid.New()}}))

	// Drain all ready items: fnLow, fnHigh, fnHinted dispatch; fnPaused MUST NOT dispatch!
	claimed := make(map[string]bool)
	for {
		cw, err := shard2.Client().ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 8, Timeout: 30 * time.Millisecond})
		require.NoError(t, err)
		if len(cw.Items) == 0 {
			break
		}
		for _, ci := range cw.Items {
			qi, err := ssqueue.DecodeQueueItem(ci.Payload)
			require.NoError(t, err)
			require.NotEqual(t, fnPaused, qi.FunctionID, "paused function must not dispatch before UnpauseScope")
			claimed[qi.Data.GroupID] = true
			lid := ssqueue.EncodeLeaseID(ci.LeaseExpiresAtMS, ci.Pointer.Slot(), ci.LeaseToken)
			qi.LeaseID = &lid
			require.NoError(t, shard2.Dequeue(ctx, qi))
		}
	}
	require.Equal(t, map[string]bool{
		"job-low":      true,
		"job-high":     true,
		"job-hinted-1": true,
		"job-hinted-2": true,
	}, claimed)

	// Unpause fnPaused via UnpauseFunction -> immediately dispatches!
	require.NoError(t, shard2.UnpauseFunction(ctx, queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnPaused}))
	pausedAfter, err := shard2.IsScopePaused(ctx, stqueue.ScopeLevelL4, fnPaused)
	require.NoError(t, err)
	require.False(t, pausedAfter)

	cw, err := shard2.Client().ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 4, Timeout: 100 * time.Millisecond})
	require.NoError(t, err)
	require.Len(t, cw.Items, 1)
	qi, err := ssqueue.DecodeQueueItem(cw.Items[0].Payload)
	require.NoError(t, err)
	require.Equal(t, "job-paused", qi.Data.GroupID)
	lid := ssqueue.EncodeLeaseID(cw.Items[0].LeaseExpiresAtMS, cw.Items[0].Pointer.Slot(), cw.Items[0].LeaseToken)
	qi.LeaseID = &lid
	require.NoError(t, shard2.Dequeue(ctx, qi))

	depth, err := shard2.TotalSystemQueueDepth(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), depth)
}

func TestSSQueue_WithBucketFunc_TenantOverrideAndFreeToPaidUpgrade(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	vipAcctID, vipFnID := uuid.New(), uuid.New()

	var tierBuckets atomic.Uint32
	tierBuckets.Store(4) // Start on Free plan: 4 buckets

	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
		ssqueue.WithBucketCountFunc(func(_ context.Context, scope stqueue.ScopePath, _ queue.QueueItem) uint32 {
			if uuid.UUID(scope.L1) == acctID {
				return tierBuckets.Load()
			}
			return 0
		}),
		ssqueue.WithBucketFunc(func(_ context.Context, _ queue.QueueItem, def ssqueue.BucketKey) ssqueue.BucketKey {
			if uuid.UUID(def.Scope.L1) == vipAcctID {
				def.BucketVer = 42
				return def
			}
			return def
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	enqueueKeyed := func(acct, fn uuid.UUID, rawID, concKey string, at time.Time) queue.QueueItem {
		it := makeItem(acct, envID, fn, ulid.Make(), rawID, queue.KindStart)
		it.GroupID = rawID
		it.CustomConcurrencyKeys = []state.CustomConcurrency{
			{Key: concKey, Hash: "event.data.tenant", Limit: 1},
		}
		qi, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          rawID,
			FunctionID:  fn,
			WorkspaceID: envID,
			Data:        it,
		}, at, queue.EnqueueOpts{})
		require.NoError(t, err)
		return qi
	}

	now := clk.Now()
	fnScope := stqueue.ScopePath{L1: acctID, L2: envID, L4: fnID}

	// Verify WithBucketFunc custom tenant override sets BucketVer=42 for vipAcctID.
	vipQI := enqueueKeyed(vipAcctID, vipFnID, "vip-job", "vip-key-1", now)
	vipStored, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ssqueue.ItemIDHash(vipQI.ID)})
	require.NoError(t, err)
	require.Equal(t, uint32(42), vipStored.Pointer.BucketVer)
	require.NoError(t, shard.DequeueByJobID(ctx, vipQI.ID))

	// Free plan (4 buckets) — enqueue 20 distinct concurrency keys.
	const freeCount = 20
	freeRawIDs := make([]string, freeCount)
	freeItems := make([]queue.QueueItem, freeCount)
	for i := range freeCount {
		freeRawIDs[i] = fmt.Sprintf("free-job-%02d", i)
		freeItems[i] = enqueueKeyed(acctID, fnID, freeRawIDs[i], fmt.Sprintf("tenant-key-%02d", i), now)
	}

	freeStats, err := shard.ScopeStats(ctx, fnScope, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.LessOrEqual(t, freeStats.PointerCount, int64(4), "Free plan (N=4) must fold 20 distinct keys into <= 4 buckets")
	require.Greater(t, freeStats.PointerCount, int64(0))
	freePtrCount := freeStats.PointerCount

	// Park one of the Free-tier pointers (simulating constraint exhaustion under Free tier).
	freeStored0, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ssqueue.ItemIDHash(freeItems[0].ID)})
	require.NoError(t, err)
	parkedFreePtr := freeStored0.Pointer
	require.NoError(t, shard.Client().ParkBucket(ctx, stqueue.ParkBucketReq{
		Pointer:  parkedFreePtr,
		WakeAtMS: clk.Now().Add(10 * time.Minute).UnixMilli(),
	}))
	parkedStats, err := shard.ScopeStats(ctx, fnScope, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.Equal(t, int64(1), parkedStats.ParkedCount)

	// upgrade to $99 plan (16 buckets) and enqueue 4 distinct keys.
	tierBuckets.Store(16)
	const proCount = 4
	for i := range proCount {
		enqueueKeyed(acctID, fnID, fmt.Sprintf("pro-job-%02d", i), fmt.Sprintf("pro-key-%02d", i), now)
	}
	proStats, err := shard.ScopeStats(ctx, fnScope, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.LessOrEqual(t, proStats.PointerCount, freePtrCount+proCount)

	// upgrade to Enterprise plan (2^21 = 2,097,152 buckets!) and enqueue 5 distinct keys.
	tierBuckets.Store(1 << 21)
	const entCount = 5
	var lastEntItem queue.QueueItem
	for i := range entCount {
		lastEntItem = enqueueKeyed(acctID, fnID, fmt.Sprintf("ent-job-%02d", i), fmt.Sprintf("ent-key-%02d", i), now)
	}
	entStats, err := shard.ScopeStats(ctx, fnScope, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.LessOrEqual(t, entStats.PointerCount, proStats.PointerCount+entCount,
		"Enterprise 2^21 bucket space must allocate pointers lazily (<= 5 new pointers for 5 keys, 0 cost for empty buckets)")

	// Verify MutateItemByID operations (RequeueByJobID & DequeueByJobID) still work
	// on legacy Free-tier items even after upgrading to Enterprise tier!
	require.NoError(t, shard.RequeueByJobID(ctx, freeRawIDs[1], now.Add(time.Millisecond)))
	gotFree1, err := shard.LoadQueueItem(ctx, freeItems[1].ID)
	require.NoError(t, err)
	require.Equal(t, now.Add(time.Millisecond).UnixMilli(), gotFree1.AtMS)

	require.NoError(t, shard.DequeueByJobID(ctx, freeItems[2].ID))
	existsFree2, err := shard.ItemExists(ctx, queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}, freeItems[2].ID)
	require.NoError(t, err)
	require.False(t, existsFree2)

	// CapacityReleased called with an Enterprise-tier item MUST wake the
	// parked legacy Free-tier bucket immediately!
	shard.CapacityReleased(ctx, lastEntItem)
	unparkedStats, err := shard.ScopeStats(ctx, fnScope, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.Equal(t, int64(0), unparkedStats.ParkedCount,
		"CapacityReleased must wake parked legacy Free-tier buckets after plan upgrade")

	// Advance clock by 2ms so rescheduled free-job-01 is also due, then drain ALL items.
	clk.Advance(5 * time.Millisecond)
	expectedTotal := (freeCount - 1) + proCount + entCount
	seen := make(map[string]bool)
	for len(seen) < expectedTotal {
		cw, err := shard.Client().ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 16, Timeout: 50 * time.Millisecond})
		require.NoError(t, err)
		require.NotEmpty(t, cw.Items, "expected all legacy Free + $99 + Enterprise items to drain (got %d/%d)", len(seen), expectedTotal)
		for _, ci := range cw.Items {
			qi, err := ssqueue.DecodeQueueItem(ci.Payload)
			require.NoError(t, err)
			seen[qi.Data.GroupID] = true
			lid := ssqueue.EncodeLeaseID(ci.LeaseExpiresAtMS, ci.Pointer.Slot(), ci.LeaseToken)
			qi.LeaseID = &lid
			require.NoError(t, shard.Dequeue(ctx, qi))
		}
	}
	require.Len(t, seen, expectedTotal)
	require.False(t, seen[freeRawIDs[2]], "dequeued legacy item must not execute")
	require.True(t, seen[freeRawIDs[0]], "unparked legacy item must execute")
	require.True(t, seen[freeRawIDs[1]], "rescheduled legacy item must execute")

	// All legacy and new buckets must auto-prune back to 0 active pointers!
	finalStats, err := shard.ScopeStats(ctx, fnScope, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.Equal(t, int64(0), finalStats.PointerCount, "drained legacy + upgraded buckets must prune to 0 pointers")
	require.Equal(t, int64(0), finalStats.ReadyCount+finalStats.ColdCount+finalStats.FutureCount+finalStats.InProgCount)
}

func TestSSQueue_FirstClassAttemptLifecycleAndResetWithoutPayloadRewrite(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC))

	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
	now := clk.Now()

	// 1. EnqueueItem with Attempt == 2 -> StoredItem.Attempt & LoadQueueItem & InspectItem all match 2.
	it := makeItem(acctID, envID, fnID, ulid.Make(), "attempt-job-1", queue.KindEdge)
	it.Attempt = 2
	qi, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "attempt-job-1",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        it,
	}, now, queue.EnqueueOpts{})
	require.NoError(t, err)

	loaded, err := shard.LoadQueueItem(ctx, qi.ID)
	require.NoError(t, err)
	require.Equal(t, 2, loaded.Data.Attempt)

	insp, err := shard.InspectItem(ctx, ssqueue.InspectItemReq{JobID: qi.ID})
	require.NoError(t, err)
	require.Equal(t, uint32(2), insp.Attempt)
	require.Equal(t, 2, insp.Item.Data.Attempt)

	// 2. Leased Requeue incrementing Attempt (2 -> 3).
	lid, err := shard.Lease(ctx, *loaded, 30*time.Second, clk.Now())
	require.NoError(t, err)
	loaded.LeaseID = lid
	loaded.Data.Attempt = 3
	requeueAt1 := now.Add(5 * time.Second)
	require.NoError(t, shard.Requeue(ctx, *loaded, requeueAt1))

	loaded, err = shard.LoadQueueItem(ctx, qi.ID)
	require.NoError(t, err)
	require.Equal(t, 3, loaded.Data.Attempt)
	require.Equal(t, requeueAt1.UnixMilli(), loaded.AtMS)
	require.Equal(t, requeueAt1.UnixMilli(), loaded.WallTimeMS)

	insp, err = shard.InspectItem(ctx, ssqueue.InspectItemReq{JobID: qi.ID})
	require.NoError(t, err)
	require.Equal(t, uint32(3), insp.Attempt)
	require.Equal(t, 3, insp.Item.Data.Attempt)

	// 3. Leased Requeue with unchanged Attempt (simulating AlwaysRetryError: stays 3).
	clk.Advance(6 * time.Second)
	lid2, err := shard.Lease(ctx, *loaded, 30*time.Second, clk.Now())
	require.NoError(t, err)
	loaded.LeaseID = lid2
	requeueAt2 := clk.Now().Add(2 * time.Second)
	require.NoError(t, shard.Requeue(ctx, *loaded, requeueAt2))

	loaded, err = shard.LoadQueueItem(ctx, qi.ID)
	require.NoError(t, err)
	require.Equal(t, 3, loaded.Data.Attempt)

	// 4. ResetAttemptsByJobID updates authoritative Attempt -> 0 without payload rewrite,
	//    and DecodeStoredItem / InspectItem / DecodeClaimedItem all surface Attempt == 0.
	beforeRaw, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ssqueue.ItemIDHash(qi.ID)})
	require.NoError(t, err)

	require.NoError(t, shard.ResetAttemptsByJobID(ctx, scope, qi.ID))

	afterRaw, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ssqueue.ItemIDHash(qi.ID)})
	require.NoError(t, err)
	require.Equal(t, uint32(0), afterRaw.Attempt)
	require.Equal(t, beforeRaw.Payload, afterRaw.Payload, "ResetAttemptsByJobID must not rewrite payload bytes")

	loaded, err = shard.LoadQueueItem(ctx, qi.ID)
	require.NoError(t, err)
	require.Equal(t, 0, loaded.Data.Attempt)

	insp, err = shard.InspectItem(ctx, ssqueue.InspectItemReq{JobID: qi.ID})
	require.NoError(t, err)
	require.Equal(t, uint32(0), insp.Attempt)
	require.Equal(t, 0, insp.Item.Data.Attempt)

	// Claim and decode via DecodeClaimedItem -> Attempt is 0.
	clk.Advance(3 * time.Second)
	cw, err := shard.Client().ClaimWork(ctx, ssqueue.ClaimWorkReq{MaxItems: 1, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	require.Len(t, cw.Items, 1)
	claimedQI, err := ssqueue.DecodeClaimedItem(cw.Items[0])
	require.NoError(t, err)
	require.Equal(t, 0, claimedQI.Data.Attempt)
}

func TestSSQueue_PauseNilUUID_LeaseOver32_IdempotencyCap_UTF8Sample(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC))
	kv := &spyingKV{inner: ssqueue.NewMemKV(clk)}

	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithKV(kv),
		ssqueue.WithIdempotencyTTL(2*time.Hour), // Exceeds 30m cap -> must cap at 30m in seenRing with 0 KV ops.
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	// 1. PauseFunction / UnpauseFunction reject uuid.Nil.
	require.ErrorIs(t, shard.PauseFunction(ctx, queue.Scope{FunctionID: uuid.Nil}), stqueue.ErrInvalidArg)
	require.ErrorIs(t, shard.UnpauseFunction(ctx, queue.Scope{FunctionID: uuid.Nil}), stqueue.ErrInvalidArg)

	// 2. Lease item positioned beyond 32 items in a shared bucket (verifies 32-item ceiling fix).
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	now := clk.Now()
	var items []queue.QueueItem
	for i := range 45 {
		it := makeItem(acctID, envID, fnID, ulid.Make(), fmt.Sprintf("deep-lease-%02d", i), queue.KindEdge)
		qi, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          fmt.Sprintf("deep-lease-%02d", i),
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        it,
		}, now.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)
		items = append(items, qi)
	}
	target := items[40]
	lid, err := shard.Lease(ctx, target, 30*time.Second, clk.Now())
	require.NoError(t, err)
	require.NotNil(t, lid)

	// All 44 bystanders must have been unclaimed back into the queue (InProgCount == 1).
	stDeep, err := shard.Client().Stats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), stDeep.InProgCount)
	require.Equal(t, int64(44), stDeep.BacklogSize)

	// 3. Dequeue with WithIdempotencyTTL(2h) caps at 30m in seenRing with ZERO KV idemp: calls.
	target.LeaseID = lid
	require.NoError(t, shard.Dequeue(ctx, target))
	require.Equal(t, int64(0), kv.idemPuts.Load(), "idempotency must never write KV idemp: keys")
	require.Equal(t, int64(0), kv.idemGets.Load(), "idempotency must never read KV idemp: keys")

	// Within 30m -> duplicate rejected.
	clk.Advance(25 * time.Minute)
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "deep-lease-40",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "deep-lease-40", queue.KindEdge),
	}, clk.Now(), queue.EnqueueOpts{})
	require.ErrorIs(t, err, queue.ErrQueueItemExists)

	// Past 30m cap (at 32m, even though WithIdempotencyTTL was 2h) -> allowed.
	clk.Advance(7 * time.Minute)
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "deep-lease-40",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "deep-lease-40", queue.KindEdge),
	}, clk.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)
	require.Equal(t, int64(0), kv.idemPuts.Load())
	require.Equal(t, int64(0), kv.idemGets.Load())

	// 4. DefaultBucketKeyForItem trims multi-byte UTF-8 KeySample cleanly on rune boundaries <= 64 bytes.
	longUTF8Key := strings.Repeat("a", 62) + "€€€"
	itUTF8 := makeItem(acctID, envID, fnID, ulid.Make(), "utf8-job", queue.KindStart)
	itUTF8.CustomConcurrencyKeys = []state.CustomConcurrency{
		{Key: longUTF8Key, Hash: "event.data.k", Limit: 1},
	}
	bk := ssqueue.DefaultBucketKeyForItem(queue.QueueItem{
		ID:          "utf8-job",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        itUTF8,
	})
	require.LessOrEqual(t, len(bk.KeySample), 64)
	require.True(t, utf8.Valid(bk.KeySample), "KeySample must never split a multi-byte UTF-8 rune")
	require.Equal(t, strings.Repeat("a", 62), string(bk.KeySample))
}

func TestSSQueue_RequeueByJobIDRejectsActiveLease(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)

	shard, err := ssqueue.NewEmbedded("", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	defer func() { _ = shard.Close() }()

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	rawID := "requeue-active-lease-job"
	qi, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          rawID,
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), rawID, queue.KindEdge),
	}, baseTime, queue.EnqueueOpts{})
	require.NoError(t, err)

	// Worker 1 leases the item.
	lid, err := shard.Lease(ctx, qi, 30*time.Second, clk.Now())
	require.NoError(t, err)
	require.NotNil(t, lid)

	// RequeueByJobID MUST reject an actively leased item (both raw and hashed IDs).
	require.ErrorIs(t, shard.RequeueByJobID(ctx, rawID, baseTime.Add(time.Minute)), queue.ErrQueueItemAlreadyLeased)
	require.ErrorIs(t, shard.RequeueByJobID(ctx, qi.ID, baseTime.Add(time.Minute)), queue.ErrQueueItemAlreadyLeased)

	// Unleased Requeue (LeaseID == nil) MUST also reject an actively leased item.
	unleased := qi
	unleased.LeaseID = nil
	require.ErrorIs(t, shard.Requeue(ctx, unleased, baseTime.Add(time.Minute)), queue.ErrQueueItemAlreadyLeased)
	require.ErrorIs(t, shard.Requeue(ctx, unleased, baseTime.Add(time.Minute), queue.RequeueMatchItemLease()), queue.ErrQueueItemLeaseMismatch)

	// No second concurrent lease may be issued.
	_, err = shard.Lease(ctx, qi, 30*time.Second, clk.Now())
	require.ErrorIs(t, err, queue.ErrQueueItemAlreadyLeased)
	cw, err := shard.Client().ClaimWork(ctx, ssqueue.ClaimWorkReq{
		MaxItems:   1,
		LeaseTTLMS: 5000,
		ClientID:   "w2",
		Timeout:    25 * time.Millisecond,
	})
	require.NoError(t, err)
	require.Empty(t, cw.Items)

	// Original worker's ExtendLease and Dequeue(MatchItemLease) MUST still succeed!
	nextLid, err := shard.ExtendLease(ctx, qi, *lid, 45*time.Second)
	require.NoError(t, err)
	require.NotNil(t, nextLid)

	qi.LeaseID = nextLid
	require.NoError(t, shard.Dequeue(ctx, qi, queue.DequeueMatchItemLease()))
	stEnd, err := shard.Client().Stats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), stEnd.InProgCount)
	require.Equal(t, int64(0), stEnd.BacklogSize)
}

func TestSSQueue_ItemsByPartition_YieldsOver5000Items(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)

	t.Run("distinct_and_clustered_5500_items", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		shard, err := ssqueue.NewEmbedded("",
			ssqueue.WithClock(clk),
			ssqueue.WithMaintenanceInterval(time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = shard.Close() }()

		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		const total = 5500
		expected := make(map[string]struct{}, total)
		for i := 0; i < total; i++ {
			// Cluster 10 items per millisecond so boundary deduplication is exercised too.
			at := baseTime.Add(time.Duration(i/10) * time.Millisecond)
			jobID := fmt.Sprintf("iter-5500-%05d", i)
			qi, err := shard.EnqueueItem(ctx, queue.QueueItem{
				ID:          jobID,
				FunctionID:  fnID,
				WorkspaceID: envID,
				Data:        makeItem(acctID, envID, fnID, ulid.Make(), jobID, queue.KindEdge),
			}, at, queue.EnqueueOpts{})
			require.NoError(t, err)
			expected[qi.ID] = struct{}{}
		}

		scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
		seq, err := shard.ItemsByPartition(ctx, scope, fnID.String(), time.Time{}, baseTime.Add(time.Hour))
		require.NoError(t, err)

		seen := make(map[string]struct{}, total)
		for it := range seq {
			_, dup := seen[it.ID]
			require.False(t, dup, "duplicate item %q yielded by ItemsByPartition", it.ID)
			seen[it.ID] = struct{}{}
		}
		require.Equal(t, total, len(seen), "ItemsByPartition must yield all %d items without 5,000 truncation", total)
		for id := range expected {
			_, ok := seen[id]
			require.True(t, ok, "missing item %q", id)
		}

		// Verify early termination stops cleanly.
		seq2, err := shard.ItemsByPartition(ctx, scope, fnID.String(), time.Time{}, baseTime.Add(time.Hour))
		require.NoError(t, err)
		earlyCount := 0
		for range seq2 {
			earlyCount++
			if earlyCount == 10 {
				break
			}
		}
		require.Equal(t, 10, earlyCount)
	})

	t.Run("same_millisecond_over_5000_items", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		shard, err := ssqueue.NewEmbedded("",
			ssqueue.WithClock(clk),
			ssqueue.WithMaintenanceInterval(time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = shard.Close() }()

		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		const total = 5200
		for i := 0; i < total; i++ {
			jobID := fmt.Sprintf("same-ms-%05d", i)
			_, err := shard.EnqueueItem(ctx, queue.QueueItem{
				ID:          jobID,
				FunctionID:  fnID,
				WorkspaceID: envID,
				Data:        makeItem(acctID, envID, fnID, ulid.Make(), jobID, queue.KindEdge),
			}, baseTime, queue.EnqueueOpts{})
			require.NoError(t, err)
		}

		scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
		seq, err := shard.ItemsByPartition(ctx, scope, fnID.String(), time.Time{}, baseTime.Add(time.Second))
		require.NoError(t, err)

		seen := make(map[string]struct{}, total)
		for it := range seq {
			_, dup := seen[it.ID]
			require.False(t, dup, "duplicate item %q yielded in same-ms pagination", it.ID)
			seen[it.ID] = struct{}{}
		}
		require.Equal(t, total, len(seen), "ItemsByPartition must yield all %d same-millisecond items", total)
	})
}

func TestSSQueue_DequeueByJobIDReleasesSingletonAndMatchItemLease(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)

	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithIdempotencyTTL(30*time.Minute),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = shard.Close() }()

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

	// 1. DequeueByJobID releases singleton lock AND honors per-item IdempotencyPeriod.
	run1 := ulid.Make()
	item1 := makeItem(acctID, envID, fnID, run1, "sgl-job-1", queue.KindStart)
	item1.Singleton = &queue.Singleton{Key: "sgl-dequeue-by-id"}
	shortTTL := 2 * time.Second
	qi1, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "sgl-job-1",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        item1,
	}, baseTime, queue.EnqueueOpts{IdempotencyPeriod: &shortTTL})
	require.NoError(t, err)

	// Competing run with same singleton key is blocked while run1 is live.
	run2 := ulid.Make()
	item2 := makeItem(acctID, envID, fnID, run2, "sgl-job-2", queue.KindStart)
	item2.Singleton = &queue.Singleton{Key: "sgl-dequeue-by-id"}
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "sgl-job-2",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        item2,
	}, baseTime, queue.EnqueueOpts{})
	require.ErrorIs(t, err, queue.ErrQueueItemSingletonExists)

	// Dequeue run1 via DequeueByJobID -> MUST release singleton lock!
	require.NoError(t, shard.DequeueByJobID(ctx, qi1.ID))

	// Competing run2 now succeeds!
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "sgl-job-2",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        item2,
	}, baseTime, queue.EnqueueOpts{})
	require.NoError(t, err)

	// Per-item IdempotencyPeriod (2s) was honored (not overwritten with 30m default).
	clk.Advance(1 * time.Second)
	item1Retry := makeItem(acctID, envID, fnID, ulid.Make(), "sgl-job-1", queue.KindStart)
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "sgl-job-1",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        item1Retry,
	}, clk.Now(), queue.EnqueueOpts{})
	require.ErrorIs(t, err, queue.ErrQueueItemExists)

	clk.Advance(3 * time.Second)
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "sgl-job-1",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        item1Retry,
	}, clk.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	// 2. MatchItemLease edge cases:
	//    - Dequeue / Requeue with leaseToken == 0 & MatchItemLease MUST return ErrQueueItemLeaseMismatch
	//      (never delete an actively leased item or leak raw stqueue.ErrInvalidArg).
	//    - Unleased Requeue with MatchItemLease succeeds on an unleased item.
	qi3, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "match-lease-job-3",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "match-lease-job-3", queue.KindEdge),
	}, clk.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	// Unleased Requeue + MatchItemLease succeeds on an unleased item!
	qi3Unleased := qi3
	qi3Unleased.LeaseID = nil
	reschedAt := clk.Now().Add(5 * time.Second)
	require.NoError(t, shard.Requeue(ctx, qi3Unleased, reschedAt, queue.RequeueMatchItemLease()))
	loaded3, err := shard.LoadQueueItem(ctx, qi3.ID)
	require.NoError(t, err)
	require.Equal(t, reschedAt.UnixMilli(), loaded3.AtMS)

	// Lease qi3, then attempt Dequeue & Requeue with a future ULID whose leaseToken == 0.
	clk.Advance(6 * time.Second)
	realLid, err := shard.Lease(ctx, qi3, 30*time.Second, clk.Now())
	require.NoError(t, err)
	require.NotNil(t, realLid)

	zeroTokenLease := ssqueue.EncodeLeaseID(clk.Now().Add(time.Minute).UnixMilli(), 0, 0)
	fakeItem := qi3
	fakeItem.LeaseID = &zeroTokenLease

	require.ErrorIs(t, shard.Dequeue(ctx, fakeItem, queue.DequeueMatchItemLease()), queue.ErrQueueItemLeaseMismatch)
	require.ErrorIs(t, shard.Requeue(ctx, fakeItem, clk.Now().Add(time.Minute), queue.RequeueMatchItemLease()), queue.ErrQueueItemLeaseMismatch)
	require.ErrorIs(t, shard.Requeue(ctx, fakeItem, clk.Now().Add(time.Minute)), queue.ErrQueueItemNotFound)

	// The real lease MUST still be intact!
	qi3.LeaseID = realLid
	require.NoError(t, shard.Dequeue(ctx, qi3, queue.DequeueMatchItemLease()))
}

func TestSSQueue_WallTimeEnvPauseSystemPeekAndPartitionSizeHorizon(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)

	shard, err := ssqueue.NewEmbedded("", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	defer func() { _ = shard.Close() }()

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

	// 1. EnqueueItem preserves caller's distinct WallTimeMS even when input i.AtMS != at.
	schedAt := baseTime.Add(10 * time.Second)
	wallMS := baseTime.Add(25 * time.Second).UnixMilli()
	qiWall, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "walltime-preserve-1",
		FunctionID:  fnID,
		WorkspaceID: envID,
		AtMS:        baseTime.UnixMilli(), // differs from schedAt
		WallTimeMS:  wallMS,               // distinct from schedAt
		Data:        makeItem(acctID, envID, fnID, ulid.Make(), "walltime-preserve-1", queue.KindEdge),
	}, schedAt, queue.EnqueueOpts{})
	require.NoError(t, err)
	loadedWall, err := shard.LoadQueueItem(ctx, qiWall.ID)
	require.NoError(t, err)
	require.Equal(t, schedAt.UnixMilli(), loadedWall.AtMS)
	require.Equal(t, wallMS, loadedWall.WallTimeMS, "caller WallTimeMS must be preserved on initial enqueue")

	// 2. PartitionByID checks L2 (EnvID) pause alongside L4 and L1.
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
	infoBefore, err := shard.PartitionByID(ctx, scope, fnID.String())
	require.NoError(t, err)
	require.False(t, infoBefore.Paused)

	require.NoError(t, shard.PauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL2,
		ScopeID: envID,
	}))
	infoL2Paused, err := shard.PartitionByID(ctx, scope, fnID.String())
	require.NoError(t, err)
	require.True(t, infoL2Paused.Paused, "PartitionByID must report Paused when L2 EnvID scope is paused")
	require.NoError(t, shard.UnpauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL2,
		ScopeID: envID,
	}))

	// 3. PartitionPeek recovers system queue metadata (ID, QueueName, FunctionID == nil).
	sysName := "sys-cron-queue"
	sysItem := queue.Item{
		Kind:      queue.KindScheduleBatch,
		QueueName: &sysName,
		Identifier: state.Identifier{
			RunID: ulid.Make(),
		},
	}
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:        "sys-job-1",
		QueueName: &sysName,
		Data:      sysItem,
	}, baseTime, queue.EnqueueOpts{})
	require.NoError(t, err)

	parts, err := shard.PartitionPeek(ctx, false, baseTime.Add(time.Minute), 100)
	require.NoError(t, err)
	var foundSys *queue.QueuePartition
	for _, p := range parts {
		if p.Queue() == sysName {
			foundSys = p
			break
		}
	}
	require.NotNil(t, foundSys, "PartitionPeek must discover system queue by canonical QueueName")
	require.Equal(t, sysName, foundSys.ID)
	require.NotNil(t, foundSys.QueueName)
	require.Equal(t, sysName, *foundSys.QueueName)
	require.Nil(t, foundSys.FunctionID)

	// 4. PartitionSize with bounded until=now does NOT count far-future Cold-Wheel items.
	dir := t.TempDir()
	coldShard, err := ssqueue.NewEmbedded(dir, ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	defer func() { _ = coldShard.Close() }()

	coldFn := uuid.New()
	coldScope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: coldFn}
	// Enqueue 1 far-future item (> 1h into the future -> Cold Timing Wheel 0x12).
	farFuture := baseTime.Add(2 * time.Hour)
	_, err = coldShard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "cold-wheel-future-1",
		FunctionID:  coldFn,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, coldFn, ulid.Make(), "cold-wheel-future-1", queue.KindSleep),
	}, farFuture, queue.EnqueueOpts{})
	require.NoError(t, err)

	dueNow, err := coldShard.PartitionSize(ctx, coldScope, coldFn.String(), baseTime)
	require.NoError(t, err)
	require.Equal(t, int64(0), dueNow, "far-future Cold-Wheel item must not be counted as due at until=now")

	totalUnbounded, err := coldShard.PartitionSize(ctx, coldScope, coldFn.String(), time.Time{})
	require.NoError(t, err)
	require.Equal(t, int64(1), totalUnbounded)
}

func TestReadyHub_DeferredHeapAndTwoLevelScopeFairness(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 5, 19, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)

	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
		ssqueue.WithReadySelectorConfig(64, 4),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	hub := shard.LocalBackend().ReadyHub()
	acctID, envID := uuid.New(), uuid.New()
	nowMS := clk.NowMS()

	// 1. Expired deferrals release in strict ascending confirmDeadlineMS order, and
	//    deferredHeap stays in sync across OnReadyEvent / EvictIfVersion /
	//    DeferTransientIfVersion / SyncReady.
	fnDeferred := uuid.New()
	mkPtr := func(fn uuid.UUID, bucketID uint64) stqueue.PointerKey {
		return stqueue.PointerKey{
			Scope:    stqueue.ScopePath{L1: acctID, L2: envID, L4: fn},
			BucketID: bucketID,
		}
	}

	deadlines := []int64{nowMS + 500, nowMS + 100, nowMS + 300, nowMS + 200, nowMS + 400}
	ptrs := make([]stqueue.PointerKey, len(deadlines))
	for i, dl := range deadlines {
		ptrs[i] = mkPtr(fnDeferred, uint64(i+1))
		hub.OnReadyEvent(stqueue.ReadyEvent{
			Kind:                    stqueue.ReadyEventReady,
			Pointer:                 ptrs[i],
			MinAtMS:                 nowMS - 1000,
			Count:                   1,
			AwaitingConfirm:         true,
			ProvisionalLeaseUntilMS: dl,
		})
		require.NoError(t, hub.VerifyInvariants())
	}

	// Nothing due yet; nextWakeMS must equal the earliest confirmDeadlineMS (nowMS + 100).
	_, _, nextWakeMS, _, ok := hub.SelectNext(nowMS, 0)
	require.False(t, ok)
	require.Equal(t, nowMS+100, nextWakeMS)

	// Extend ptrs[1] (deadline nowMS+100) to nowMS+350 via OnReadyEvent -> earliest becomes nowMS+200.
	hub.OnReadyEvent(stqueue.ReadyEvent{
		Kind:                    stqueue.ReadyEventReady,
		Pointer:                 ptrs[1],
		MinAtMS:                 nowMS - 1000,
		Count:                   1,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: nowMS + 350,
	})
	require.NoError(t, hub.VerifyInvariants())
	_, _, nextWakeMS, _, ok = hub.SelectNext(nowMS, 0)
	require.False(t, ok)
	require.Equal(t, nowMS+200, nextWakeMS)

	// Advance to nowMS+200 -> only ptrs[3] (deadline nowMS+200) releases.
	gotPtr, _, _, snapVer, ok := hub.SelectNext(nowMS+200, 0)
	require.True(t, ok)
	require.Equal(t, ptrs[3], gotPtr)
	require.False(t, hub.IsAwaitingConfirm(ptrs[3]))
	require.NoError(t, hub.VerifyInvariants())

	// Stale version EvictIfVersion must be a no-op; matching version evicts cleanly.
	require.False(t, hub.EvictIfVersion(ptrs[3], snapVer+999))
	require.True(t, hub.EvictIfVersion(ptrs[3], snapVer))
	require.NoError(t, hub.VerifyInvariants())

	// Release remaining deferrals one by one in strict confirmDeadlineMS order:
	// ptrs[2] (+300), ptrs[1] (+350), ptrs[4] (+400), ptrs[0] (+500).
	expectedOrder := []struct {
		atMS int64
		ptr  stqueue.PointerKey
	}{
		{nowMS + 300, ptrs[2]},
		{nowMS + 350, ptrs[1]},
		{nowMS + 400, ptrs[4]},
		{nowMS + 500, ptrs[0]},
	}
	for _, step := range expectedOrder {
		p, _, _, ver, selected := hub.SelectNext(step.atMS, 0)
		require.True(t, selected, "expected deferral release at %d", step.atMS)
		require.Equal(t, step.ptr, p)
		require.NoError(t, hub.VerifyInvariants())
		require.True(t, hub.EvictIfVersion(p, ver))
		require.NoError(t, hub.VerifyInvariants())
	}

	// Verify DeferTransientIfVersion + extending awaitingConfirm deferral + OnReadyEvent(Empty) while deferred.
	pA := mkPtr(fnDeferred, 100)
	pB := mkPtr(fnDeferred, 101)
	hub.OnPointerReady(pA, nowMS-500, 1)
	pSel, _, _, verA, ok := hub.SelectNext(nowMS, 0)
	require.True(t, ok)
	require.Equal(t, pA, pSel)
	require.True(t, hub.DeferTransientIfVersion(pA, nowMS+250, verA))
	require.NoError(t, hub.VerifyInvariants())
	require.False(t, hub.HasDueWork(nowMS, 0))

	// Put pB in awaitingConfirm with deadline +100, then bump via DeferTransient to +600.
	hub.OnReadyEvent(stqueue.ReadyEvent{
		Kind:                    stqueue.ReadyEventReady,
		Pointer:                 pB,
		MinAtMS:                 nowMS - 500,
		Count:                   1,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: nowMS + 100,
	})
	hub.DeferTransient(pB, nowMS+600)
	require.NoError(t, hub.VerifyInvariants())
	_, _, nextWakeMS, _, ok = hub.SelectNext(nowMS, 0)
	require.False(t, ok)
	require.Equal(t, nowMS+250, nextWakeMS, "pB deadline was bumped to +600 so pA (+250) must be earliest")

	// Empty event while deferred removes from both deferred map and deferredHeap.
	hub.OnReadyEvent(stqueue.ReadyEvent{Kind: stqueue.ReadyEventEmpty, Pointer: pB})
	require.NoError(t, hub.VerifyInvariants())
	require.False(t, hub.IsAwaitingConfirm(pB))

	// SyncReady replaces mixed deferred/selectable state cleanly and preserves invariants.
	hub.SyncReady([]stqueue.ReadyEvent{
		{Kind: stqueue.ReadyEventReady, Pointer: pA, MinAtMS: nowMS - 100, Count: 1, AwaitingConfirm: true, ProvisionalLeaseUntilMS: nowMS + 900},
		{Kind: stqueue.ReadyEventReady, Pointer: pB, MinAtMS: nowMS - 200, Count: 1},
	})
	require.NoError(t, hub.VerifyInvariants())
	require.True(t, hub.IsAwaitingConfirm(pA))
	require.True(t, hub.HasDueWork(nowMS, 0))

	// Clear everything via SyncReady(nil).
	hub.SyncReady(nil)
	require.NoError(t, hub.VerifyInvariants())
	require.False(t, hub.HasDueWork(nowMS, 0))

	// 2. Two-level 25/75 priority fairness + scopeCap across multi-function workloads.
	//    fnFlood has 100 ready pointers (prio=100, scopeCap=4 -> capped group weight=400).
	//    fnSingle has 1 ready pointer (prio=100 -> group weight=100).
	//    fnOldLow has 1 earliest-due pointer (prio=10 -> guaranteed 25% SLA).
	fnFlood, fnSingle, fnOldLow := uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, shard.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityL4, ScopeID: fnFlood, Priority: 100, Explicit: true,
	}))
	require.NoError(t, shard.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityL4, ScopeID: fnSingle, Priority: 100, Explicit: true,
	}))
	require.NoError(t, shard.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityL4, ScopeID: fnOldLow, Priority: 10, Explicit: true,
	}))

	for i := range 100 {
		hub.OnPointerReady(mkPtr(fnFlood, uint64(i+1)), nowMS-1000+int64(i), 1)
	}
	hub.OnPointerReady(mkPtr(fnSingle, 1), nowMS-1000, 1)
	hub.OnPointerReady(mkPtr(fnOldLow, 1), nowMS-5000, 1) // globally earliest
	require.NoError(t, hub.VerifyInvariants())

	const trials = 4000
	var floodPicks, singlePicks, oldLowPicks int
	for range trials {
		p, _, _, _, selected := hub.SelectNext(nowMS, 0)
		require.True(t, selected)
		switch p.Scope.L4 {
		case [16]byte(fnFlood):
			floodPicks++
		case [16]byte(fnSingle):
			singlePicks++
		case [16]byte(fnOldLow):
			oldLowPicks++
		default:
			t.Fatalf("unexpected scope %x", p.Scope.L4)
		}
	}
	require.NoError(t, hub.VerifyInvariants())

	// Expected shares out of 4000:
	// - 25% earliest-due SLA = 1000 picks for fnOldLow (+ ~10/510 of 3000 ≈ 59 -> ~1059).
	// - 75% weighted shuffle (3000 picks, total weight = 400 + 100 + 10 = 510):
	//   - fnFlood: ~400/510 * 3000 ≈ 2353 (capped by scopeCap=4, NOT 100:1!)
	//   - fnSingle: ~100/510 * 3000 ≈ 588
	require.GreaterOrEqual(t, oldLowPicks, 1000, "25%% earliest-due SLA must prevent starvation (got %d/%d)", oldLowPicks, trials)
	require.LessOrEqual(t, oldLowPicks, 1150, "low-priority should not dominate weighted share (got %d/%d)", oldLowPicks, trials)
	require.GreaterOrEqual(t, singlePicks, 450, "scopeCap=4 must protect 1-pointer function against 100-pointer flood (got %d/%d)", singlePicks, trials)
	require.LessOrEqual(t, singlePicks, 750, "singlePicks outside expected scopeCap=4 range (got %d/%d)", singlePicks, trials)
	require.GreaterOrEqual(t, floodPicks, 2150, "floodPicks outside expected scopeCap=4 range (got %d/%d)", floodPicks, trials)
	require.LessOrEqual(t, floodPicks, 2550, "floodPicks outside expected scopeCap=4 range (got %d/%d)", floodPicks, trials)

	// 3. Per-pointer priority override within a multi-pointer function.
	hub.SyncReady(nil)
	fnIntra := uuid.New()
	pBoost := mkPtr(fnIntra, 1)
	require.NoError(t, shard.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityL4, ScopeID: fnIntra, Priority: 10, Explicit: true,
	}))
	require.NoError(t, shard.SetScopePriority(ctx, ssqueue.SetScopePriorityReq{
		Level: ssqueue.ScopePriorityPointer, Pointer: &pBoost, Priority: 1000, Explicit: true,
	}))
	// Put pBoost slightly later than bucket 2 so bucket 2 gets the 25% earliest SLA
	// while pBoost dominates the 75% weighted intra-group picks.
	hub.OnPointerReady(mkPtr(fnIntra, 2), nowMS-2000, 1)
	hub.OnPointerReady(pBoost, nowMS-1500, 1)
	hub.OnPointerReady(mkPtr(fnIntra, 3), nowMS-1400, 1)
	hub.OnPointerReady(mkPtr(fnIntra, 4), nowMS-1300, 1)
	require.NoError(t, hub.VerifyInvariants())

	var boostPicks int
	for range 400 {
		p, _, _, _, selected := hub.SelectNext(nowMS, 0)
		require.True(t, selected)
		if p == pBoost {
			boostPicks++
		}
	}
	require.NoError(t, hub.VerifyInvariants())
	// ~1000/1030 * 300 ≈ 291 picks for pBoost.
	require.GreaterOrEqual(t, boostPicks, 250, "per-pointer priority override must dominate intra-group weighted picks (got %d/400)", boostPicks)
}

type mutateSpyQueueClient struct {
	ssqueue.QueueClient
	mu   sync.Mutex
	reqs []stqueue.MutateItemByIDReq
}

func (m *mutateSpyQueueClient) MutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error {
	m.mu.Lock()
	m.reqs = append(m.reqs, req)
	m.mu.Unlock()
	return m.QueueClient.MutateItemByID(ctx, req)
}

func TestSSQueue_ItemKeyAndMutateGroupScopeHint(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC))

	k1 := ssqueue.ItemIDHash("job-item-key-1")
	k2 := ssqueue.ItemIDHash("job-item-key-2")
	require.False(t, k1.IsZero())
	require.Equal(t, stqueue.HashItemID([]byte("job-item-key-1")), k1)
	require.NotEqual(t, k1, k2)

	lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lb.Close() })

	spy := &mutateSpyQueueClient{QueueClient: lb}
	shard, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
	wantScope := [16]byte(fnID)

	enq := func(rawID string) queue.QueueItem {
		qi, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          rawID,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, ulid.Make(), rawID, queue.KindEdge),
		}, clk.Now(), queue.EnqueueOpts{})
		require.NoError(t, err)
		return qi
	}

	qi1 := enq("gs-reset")
	require.NoError(t, shard.ResetAttemptsByJobID(ctx, scope, qi1.ID))

	qi2 := enq("gs-requeue")
	require.NoError(t, shard.Requeue(ctx, qi2, clk.Now().Add(time.Minute)))

	qi3 := enq("gs-dequeue")
	require.NoError(t, shard.Dequeue(ctx, qi3))

	qi4 := enq("gs-remove")
	require.NoError(t, shard.RemoveQueueItem(ctx, scope, fnID.String(), qi4.ID))

	spy.mu.Lock()
	defer spy.mu.Unlock()
	require.Len(t, spy.reqs, 4)
	for i, r := range spy.reqs {
		require.False(t, r.ItemIDHash.IsZero(), "req %d must carry non-zero ItemKey", i)
		require.Equal(t, wantScope, r.GroupScope, "req %d must populate GroupScope from FunctionID", i)
	}
}

func BenchmarkReadyHub_SelectNext_20kPointersOneFn(b *testing.B) {
	baseTime := time.Date(2026, 12, 5, 19, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
		ssqueue.WithReadySelectorConfig(64, 4),
	)
	require.NoError(b, err)
	defer func() { _ = shard.Close() }()

	hub := shard.LocalBackend().ReadyHub()
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	nowMS := clk.NowMS()

	for i := range 20_000 {
		ptr := stqueue.PointerKey{
			Scope:    stqueue.ScopePath{L1: acctID, L2: envID, L4: fnID},
			BucketID: uint64(i + 1),
		}
		hub.OnPointerReady(ptr, nowMS-int64(20_000-i), 1)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			b.Fatal("expected ready pointer")
		}
	}
}

func BenchmarkReadyHub_SelectNext_5kDeferredPointers(b *testing.B) {
	baseTime := time.Date(2026, 12, 5, 19, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
		ssqueue.WithReadySelectorConfig(64, 4),
	)
	require.NoError(b, err)
	defer func() { _ = shard.Close() }()

	hub := shard.LocalBackend().ReadyHub()
	acctID, envID := uuid.New(), uuid.New()
	nowMS := clk.NowMS()

	for i := range 5_000 {
		fnID := uuid.New()
		ptr := stqueue.PointerKey{
			Scope:    stqueue.ScopePath{L1: acctID, L2: envID, L4: fnID},
			BucketID: uint64(i + 1),
		}
		hub.OnReadyEvent(stqueue.ReadyEvent{
			Kind:                    stqueue.ReadyEventReady,
			Pointer:                 ptr,
			MinAtMS:                 nowMS - 1000,
			Count:                   1,
			AwaitingConfirm:         true,
			ProvisionalLeaseUntilMS: nowMS + 60_000 + int64(i),
		})
	}
	for i := range 100 {
		fnID := uuid.New()
		ptr := stqueue.PointerKey{
			Scope:    stqueue.ScopePath{L1: acctID, L2: envID, L4: fnID},
			BucketID: uint64(i + 1),
		}
		hub.OnPointerReady(ptr, nowMS-int64(100-i), 1)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, _, _, _, ok := hub.SelectNext(nowMS, 0)
		if !ok {
			b.Fatal("expected ready pointer")
		}
	}
}
