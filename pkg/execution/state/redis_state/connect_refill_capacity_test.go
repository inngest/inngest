package redis_state

import (
	"context"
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

func TestConnectRefillCapacityLease(t *testing.T) {
	for _, expireBeforeDispatch := range []bool{false, true} {
		name := "release"
		if expireBeforeDispatch {
			name = "expiry"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			clock := clockwork.NewFakeClock()
			r := miniredis.RunT(t)
			r.SetTime(clock.Now())
			rc, err := rueidis.NewClient(rueidis.ClientOption{InitAddress: []string{r.Addr()}, DisableCache: true})
			require.NoError(t, err)
			t.Cleanup(rc.Close)
			cm, err := constraintapi.NewRedisCapacityManager(constraintapi.WithClient(rc), constraintapi.WithShardName("test"), constraintapi.WithClock(clock))
			require.NoError(t, err)

			accountID, envID, fnID, appID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			sem := constraintapi.Semaphore{ID: constraintapi.SemaphoreIDApp(appID), Weight: 1}
			sm := constraintapi.NewRedisSemaphoreManager(rc)
			_, err = sm.SetCapacity(ctx, accountID, sem.ID, "online", 1)
			require.NoError(t, err)

			config := osqueue.PartitionConstraintConfig{FunctionVersion: 1, Concurrency: osqueue.PartitionConcurrency{AccountConcurrency: 10, FunctionConcurrency: 10}}
			q, shard := newQueue(t, rc, osqueue.WithClock(clock), osqueue.WithCapacityManager(cm),
				osqueue.WithAllowKeyQueues(func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) bool { return true }),
				osqueue.WithAcquireCapacityLeaseOnBacklogRefill(true), osqueue.WithAcquireAppSemaphoreOnBacklogRefill(true))

			enqueue := func() *osqueue.QueueItem {
				t.Helper()
				item, err := shard.EnqueueItem(ctx, osqueue.QueueItem{FunctionID: fnID, WorkspaceID: envID, Data: osqueue.Item{
					Kind: osqueue.KindStart, Payload: json.RawMessage(`{"test":"payload"}`),
					Identifier: state.Identifier{AccountID: accountID, WorkspaceID: envID, WorkflowID: fnID, AppID: appID, RunID: ulid.Make()},
					Semaphores: []constraintapi.Semaphore{sem},
				}}, clock.Now(), osqueue.EnqueueOpts{})
				require.NoError(t, err)
				return &item
			}
			first, second := enqueue(), enqueue()
			backlog, part := osqueue.ItemBacklog(ctx, *first), osqueue.ItemShadowPartition(ctx, *first)
			refill, err := q.BacklogRefillConstraintCheck(ctx, &part, &backlog, config, []*osqueue.QueueItem{first, second}, "refill", clock.Now(), true)
			require.NoError(t, err)
			require.Equal(t, []string{first.ID}, refill.ItemsToRefill)
			require.Equal(t, enums.QueueConstraintSemaphore, refill.LimitingConstraint)
			require.Equal(t, sem.ID, refill.ItemCapacityLeases[0].AppSemaphoreID)

			_, err = shard.BacklogRefill(ctx, &backlog, &part, clock.Now().Add(time.Second), refill.ItemsToRefill,
				osqueue.WithBacklogRefillItemCapacityLeases(refill.ItemCapacityLeases))
			require.NoError(t, err)
			loaded, err := shard.LoadQueueItem(ctx, first.ID)
			require.NoError(t, err)
			require.Equal(t, sem.ID, loaded.CapacityLease.AppSemaphoreID)
			roundTripped, err := osqueue.CapacityLeaseFromProto(osqueue.CapacityLeaseToProto(loaded.CapacityLease))
			require.NoError(t, err)
			require.Equal(t, loaded.CapacityLease, roundTripped)

			advance := func(d time.Duration) {
				clock.Advance(d)
				r.FastForward(d)
			}
			if expireBeforeDispatch {
				// The executor dies before dispatch. The scavenger returns the app slot.
				advance(osqueue.QueueLeaseDuration + time.Second)
				res, err := cm.Scavenge(ctx)
				require.NoError(t, err)
				require.EqualValues(t, 1, res.ReclaimedLeases)
			} else {
				// Capacity can shrink after reservation. Dispatch can still use its grant.
				_, err = sm.SetCapacity(ctx, accountID, sem.ID, "offline", 0)
				require.NoError(t, err)
				advance(20 * time.Second)
				admitted, err := q.ItemLeaseConstraintCheck(ctx, &part, &backlog, config, loaded, clock.Now())
				require.NoError(t, err)
				require.NotNil(t, admitted.CapacityLease)
				require.Equal(t, sem.ID, admitted.CapacityLease.AppSemaphoreID)
				require.NotEqual(t, refill.ItemCapacityLeases[0].LeaseID, admitted.CapacityLease.LeaseID)

				// Renew past the original refill deadline without consuming another slot.
				advance(15 * time.Second)
				renewed, err := cm.ExtendLease(ctx, &constraintapi.CapacityExtendLeaseRequest{
					AccountID: accountID, LeaseID: admitted.CapacityLease.LeaseID, IdempotencyKey: "renew", Duration: osqueue.QueueLeaseDuration,
				})
				require.NoError(t, err)
				require.NotNil(t, renewed.LeaseID)
				_, used, err := sm.GetCapacity(ctx, accountID, sem.ID, "")
				require.NoError(t, err)
				require.EqualValues(t, 1, used)
				_, err = cm.Release(ctx, &constraintapi.CapacityReleaseRequest{AccountID: accountID, LeaseID: *renewed.LeaseID, IdempotencyKey: "complete"})
				require.NoError(t, err)
			}
			_, used, err := sm.GetCapacity(ctx, accountID, sem.ID, "")
			require.NoError(t, err)
			require.Zero(t, used)
		})
	}
}
