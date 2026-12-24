package redis_state

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	osqueue "github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

func TestOwnedSemaphoreDispatchAfterScavenge(t *testing.T) {
	ctx := t.Context()
	clock := clockwork.NewFakeClock()
	r := miniredis.RunT(t)
	r.SetTime(clock.Now())
	rc, err := rueidis.NewClient(rueidis.ClientOption{InitAddress: []string{r.Addr()}, DisableCache: true})
	require.NoError(t, err)
	t.Cleanup(rc.Close)
	cm, err := constraintapi.NewRedisCapacityManager(constraintapi.WithClient(rc), constraintapi.WithShardName("test"), constraintapi.WithClock(clock))
	require.NoError(t, err)
	q, _ := newQueue(t, rc, osqueue.WithClock(clock), osqueue.WithCapacityManager(cm),
		osqueue.WithAcquireCapacityLeaseOnBacklogRefill(true))

	accountID, envID, fnID, appID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	app := constraintapi.Semaphore{ID: constraintapi.SemaphoreIDApp(appID), Weight: 1}
	run := constraintapi.Semaphore{ID: constraintapi.SemaphoreIDFn(fnID), Weight: 1, Release: constraintapi.SemaphoreReleaseManual}
	config := osqueue.PartitionConstraintConfig{FunctionVersion: 1, Concurrency: osqueue.PartitionConcurrency{AccountConcurrency: 10, FunctionConcurrency: 10}}
	sm := constraintapi.NewRedisSemaphoreManager(rc)
	for _, sem := range []constraintapi.Semaphore{app, run} {
		_, err := sm.SetCapacity(ctx, accountID, sem.ID, sem.ID, 1)
		require.NoError(t, err)
	}

	item := &osqueue.QueueItem{ID: "start", FunctionID: fnID, WorkspaceID: envID, Data: osqueue.Item{
		Kind: osqueue.KindStart, Identifier: state.Identifier{
			AccountID: accountID, WorkspaceID: envID, WorkflowID: fnID, AppID: appID, RunID: ulid.Make(),
		}, Semaphores: []constraintapi.Semaphore{app, run},
	}}
	owner := constraintapi.RunSemaphoreOwner(item.Data.Identifier.RunID)
	item.Data.SemaphoreOwner = &owner

	encoded, err := json.Marshal(item.Data)
	require.NoError(t, err)
	item.Data = osqueue.Item{}
	require.NoError(t, json.Unmarshal(encoded, &item.Data))

	wire, err := osqueue.ItemToProto(item.Data)
	require.NoError(t, err)
	item.Data, err = osqueue.ItemFromProto(wire)
	require.NoError(t, err)
	require.Equal(t, &owner, item.Data.SemaphoreOwner)
	require.Equal(t, []constraintapi.Semaphore{app, run}, item.Data.Semaphores)
	part, backlog := osqueue.ItemShadowPartition(ctx, *item), osqueue.ItemBacklog(ctx, *item)
	refill, err := q.BacklogRefillConstraintCheck(ctx, &part, &backlog, config, []*osqueue.QueueItem{item}, "refill", clock.Now(), true)
	require.NoError(t, err)
	require.Len(t, refill.ItemCapacityLeases, 1)
	item.CapacityLease = &refill.ItemCapacityLeases[0]

	first, err := q.ItemLeaseConstraintCheck(ctx, &part, &backlog, config, item, clock.Now())
	require.NoError(t, err)
	require.NotNil(t, first.CapacityLease)

	clock.Advance(osqueue.QueueLeaseDuration + time.Second)
	r.FastForward(osqueue.QueueLeaseDuration + time.Second)
	scavenged, err := cm.Scavenge(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, scavenged.ReclaimedLeases)
	_, used, err := sm.GetCapacity(ctx, accountID, run.ID, "")
	require.NoError(t, err)
	require.EqualValues(t, 1, used)

	item.CapacityLease = nil
	retry, err := q.ItemLeaseConstraintCheck(ctx, &part, &backlog, config, item, clock.Now())
	require.NoError(t, err)
	require.Equal(t, enums.QueueConstraintNotLimited, retry.LimitingConstraint)
	require.NotNil(t, retry.CapacityLease)
	_, used, err = sm.GetCapacity(ctx, accountID, run.ID, "")
	require.NoError(t, err)
	require.EqualValues(t, 1, used)

	require.NoError(t, cm.CloseSemaphoreOwner(ctx, accountID, constraintapi.RunSemaphoreOwner(item.Data.Identifier.RunID)))
	_, err = q.ItemLeaseConstraintCheck(ctx, &part, &backlog, config, item, clock.Now())
	require.ErrorIs(t, err, constraintapi.ErrSemaphoreOwnerClosed)
}
