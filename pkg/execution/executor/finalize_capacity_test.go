package executor

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/redis_state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/service"
	"github.com/inngest/inngest/pkg/util/errs"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

// recordingCapacityManager records the leases it is asked to release.
type recordingCapacityManager struct {
	mu       sync.Mutex
	released []ulid.ULID
}

func (*recordingCapacityManager) Check(context.Context, *constraintapi.CapacityCheckRequest) (*constraintapi.CapacityCheckResponse, errs.UserError, errs.InternalError) {
	return nil, nil, nil
}

func (*recordingCapacityManager) Acquire(context.Context, *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
	return nil, nil
}

func (*recordingCapacityManager) ExtendLease(context.Context, *constraintapi.CapacityExtendLeaseRequest) (*constraintapi.CapacityExtendLeaseResponse, errs.InternalError) {
	return nil, nil
}

func (m *recordingCapacityManager) Release(_ context.Context, req *constraintapi.CapacityReleaseRequest) (*constraintapi.CapacityReleaseResponse, errs.InternalError) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.released = append(m.released, req.LeaseID)
	return &constraintapi.CapacityReleaseResponse{}, nil
}

func TestFinalizeRemoveJobsReleasesCapacityOfUnstartedItems(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	leaseAt := func(at time.Time) ulid.ULID { return ulid.MustNew(ulid.Timestamp(at), nil) }

	capacityLease := leaseAt(now.Add(20 * time.Second))
	liveItemLease := leaseAt(now.Add(5 * time.Second))
	expiredItemLease := leaseAt(now.Add(-5 * time.Second))

	for _, tc := range []struct {
		name string
		item queue.QueueItem
		// inQueue is false when another caller removed the item first.
		inQueue        bool
		noCapacityMgr  bool
		expectReleased []ulid.ULID
	}{
		{
			name:           "refilled item no worker picked up",
			item:           queue.QueueItem{ID: "item", CapacityLease: &queue.CapacityLease{LeaseID: capacityLease, IssuedAtMS: now.UnixMilli()}},
			inQueue:        true,
			expectReleased: []ulid.ULID{capacityLease},
		},
		{
			name:           "item whose worker lease expired",
			item:           queue.QueueItem{ID: "item", LeaseID: &expiredItemLease, CapacityLease: &queue.CapacityLease{LeaseID: capacityLease, IssuedAtMS: now.UnixMilli()}},
			inQueue:        true,
			expectReleased: []ulid.ULID{capacityLease},
		},
		{
			name:    "item a worker is processing keeps its lease",
			item:    queue.QueueItem{ID: "item", LeaseID: &liveItemLease, CapacityLease: &queue.CapacityLease{LeaseID: capacityLease, IssuedAtMS: now.UnixMilli()}},
			inQueue: true,
		},
		{
			name:    "item without a capacity lease",
			item:    queue.QueueItem{ID: "item"},
			inQueue: true,
		},
		{
			name: "item already removed by another caller",
			item: queue.QueueItem{ID: "item", CapacityLease: &queue.CapacityLease{LeaseID: capacityLease, IssuedAtMS: now.UnixMilli()}},
		},
		{
			name:          "no capacity manager",
			item:          queue.QueueItem{ID: "item", CapacityLease: &queue.CapacityLease{LeaseID: capacityLease, IssuedAtMS: now.UnixMilli()}},
			inQueue:       true,
			noCapacityMgr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := tc.item
			shard := &listedShard{racingShard: &racingShard{items: map[string]*queue.QueueItem{}}, listed: []*queue.QueueItem{&item}}
			if tc.inQueue {
				shard.items[item.ID] = &item
			}
			queueShard := &racingQueueShard{racingShard: shard.racingShard}

			cm := &recordingCapacityManager{}
			e := &executor{
				log:    logger.VoidLogger(),
				clock:  clockwork.NewFakeClockAt(now),
				shards: &racingShardRegistry{shard: queueShard},
				queue:  &listedQueue{shard: shard},
			}
			if !tc.noCapacityMgr {
				e.capacityManager = cm
			}

			e.doRemoveRunJobs(context.Background(), logger.VoidLogger(), queueShard, finalizeOptsFor(uuid.New(), uuid.New(), uuid.New(), ulid.Make()))
			service.Wait()

			require.Equal(t, tc.expectReleased, cm.released)
		})
	}
}

// listedShard returns a fixed RunJobs listing, so that a test can list an item
// another caller has already removed.
type listedShard struct {
	*racingShard
	listed []*queue.QueueItem
}

type listedQueue struct {
	queue.Queue
	shard *listedShard
}

func (q *listedQueue) Dequeue(ctx context.Context, _ string, i queue.QueueItem, opts ...queue.DequeueOptionFn) error {
	return q.shard.Dequeue(ctx, i, opts...)
}

func (q *listedQueue) RunJobs(context.Context, string, queue.Scope, ulid.ULID, int64, int64) ([]queue.JobResponse, error) {
	jobs := make([]queue.JobResponse, 0, len(q.shard.listed))
	for _, qi := range q.shard.listed {
		jobs = append(jobs, queue.JobResponse{JobID: qi.ID, Raw: qi})
	}
	return jobs, nil
}

func finalizeOptsFor(accountID, envID, fnID uuid.UUID, runID ulid.ULID) execution.FinalizeOpts {
	return execution.FinalizeOpts{
		Metadata: sv2.Metadata{
			ID: sv2.ID{
				RunID:      runID,
				FunctionID: fnID,
				Tenant:     sv2.Tenant{AccountID: accountID, EnvID: envID},
			},
		},
	}
}

// shardQueue routes the two queue calls finalizeRemoveJobs makes to one shard.
type shardQueue struct {
	queue.Queue
	shard queue.QueueShard
}

func (q *shardQueue) Dequeue(ctx context.Context, _ string, i queue.QueueItem, opts ...queue.DequeueOptionFn) error {
	return q.shard.Dequeue(ctx, i, opts...)
}

func (q *shardQueue) RunJobs(ctx context.Context, _ string, scope queue.Scope, runID ulid.ULID, limit, offset int64) ([]queue.JobResponse, error) {
	return q.shard.RunJobs(ctx, scope, runID, limit, offset)
}

// With key queues, backlog refill reserves capacity for each item it moves
// into the ready queue.  Runs cancelled before they start must give that
// capacity back at once, or the next run waits for the reservations to expire
// while nothing is running.  Uses the real queue and constraint scripts.
func TestFinalizeRemoveJobsFreesRefillCapacityOfCancelledRuns(t *testing.T) {
	const limit = 5
	ctx := t.Context()

	r := miniredis.RunT(t)
	clock := clockwork.NewFakeClockAt(time.Now().Truncate(time.Second))
	advance := func(d time.Duration) {
		clock.Advance(d)
		r.FastForward(d)
	}

	rc, err := rueidis.NewClient(rueidis.ClientOption{InitAddress: []string{r.Addr()}, DisableCache: true})
	require.NoError(t, err)
	t.Cleanup(rc.Close)
	// Releases run in the background; join them before the client closes.
	t.Cleanup(service.Wait)

	cm, err := constraintapi.NewRedisCapacityManager(
		constraintapi.WithShardName("test"), constraintapi.WithClient(rc), constraintapi.WithClock(clock),
	)
	require.NoError(t, err)

	constraints := queue.PartitionConstraintConfig{
		FunctionVersion: 1,
		Concurrency:     queue.PartitionConcurrency{AccountConcurrency: 10000, FunctionConcurrency: limit},
	}
	accountID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	shadow := queue.QueueShadowPartition{PartitionID: fnID.String(), AccountID: &accountID, EnvID: &envID, FunctionID: &fnID}
	backlog := *shadow.DefaultBacklog(constraints, true)

	opts := []queue.QueueOpt{
		queue.WithClock(clock),
		queue.WithAllowKeyQueues(func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) bool { return true }),
		queue.WithCapacityManager(cm), queue.WithAcquireCapacityLeaseOnBacklogRefill(true),
		queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig { return constraints }),
	}
	shard := redis_state.NewQueueShard("test", redis_state.NewQueueClient(rc, "{q:v1}"), opts...)
	registry, err := queue.NewSingleShardRegistry(shard)
	require.NoError(t, err)
	processor, err := queue.New(ctx, "test", registry, opts...)
	require.NoError(t, err)

	e := &executor{
		log:             logger.VoidLogger(),
		clock:           clock,
		shards:          registry,
		queue:           &shardQueue{shard: shard},
		capacityManager: cm,
	}

	enqueue := func(id string) ulid.ULID {
		runID := ulid.Make()
		_, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID: id, FunctionID: fnID, WorkspaceID: envID,
			Data: queue.Item{Kind: queue.KindStart, WorkspaceID: envID, Identifier: state.Identifier{
				AccountID: accountID, WorkspaceID: envID, WorkflowID: fnID, RunID: runID, WorkflowVersion: 1,
			}},
		}, clock.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
		return runID
	}
	refill := func() {
		_, _, err := processor.ProcessShadowPartitionBacklog(ctx, &shadow, &backlog, clock.Now().Add(2*time.Second), constraints)
		require.NoError(t, err)
	}
	ready := func() int {
		kg := shard.Client().KeyGenerator()
		key := kg.PartitionQueueSet(enums.PartitionTypeDefault, shadow.PartitionID, "")
		n, err := rc.Do(ctx, rc.B().Zcard().Key(key).Build()).AsInt64()
		require.NoError(t, err)
		return int(n)
	}
	used := func() int {
		res, userErr, err := cm.Check(ctx, &constraintapi.CapacityCheckRequest{
			AccountID: accountID, EnvID: envID, FunctionID: fnID,
			Configuration: queue.ConstraintConfigFromConstraints(constraints),
			Constraints: []constraintapi.ConstraintItem{{Kind: constraintapi.ConstraintKindConcurrency,
				Concurrency: &constraintapi.ConcurrencyConstraint{Scope: enums.ConcurrencyScopeFn}}},
		})
		require.NoError(t, err)
		require.Nil(t, userErr)
		require.Len(t, res.Usage, 1)
		return res.Usage[0].Used
	}

	// Fill the limit with runs that are refilled but not yet started.
	runIDs := make([]ulid.ULID, 0, limit)
	for i := range limit {
		runIDs = append(runIDs, enqueue(fmt.Sprintf("cancelled-%d", i)))
	}
	advance(time.Second)
	for attempt := 0; attempt < 3 && ready() < limit; attempt++ {
		refill()
		advance(time.Millisecond)
	}
	require.Equal(t, limit, ready())
	require.Equal(t, limit, used(), "each refilled item reserves capacity")

	// Cancel every run before it starts.
	for _, runID := range runIDs {
		e.finalizeRemoveJobs(ctx, finalizeOptsFor(accountID, envID, fnID, runID))
	}
	service.Wait()
	require.Zero(t, ready())
	require.Zero(t, used(), "cancelled runs must not keep their reserved capacity")

	// The next run starts at once instead of waiting for the reservations to expire.
	enqueue("next")
	advance(time.Second)
	refill()
	require.Equal(t, 1, ready(), "the next run must be refilled without waiting")
}

func (*recordingCapacityManager) AddLeaseConstraints(context.Context, *constraintapi.CapacityExtendLeaseRequest, []constraintapi.ConstraintItem) (*constraintapi.CapacityExtendLeaseResponse, []constraintapi.ConstraintItem, errs.InternalError) {
	panic("unexpected AddLeaseConstraints")
}
