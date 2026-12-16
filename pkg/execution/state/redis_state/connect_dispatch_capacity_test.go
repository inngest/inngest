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

func TestConnectDispatchUsesOneCapacityLease(t *testing.T) {
	for _, ending := range []string{"short", "renewed", "abandoned", "replayed"} {
		t.Run(ending, func(t *testing.T) {
			ctx := t.Context()
			clock := clockwork.NewFakeClock()
			r := miniredis.RunT(t)
			r.SetTime(clock.Now())
			rc, err := rueidis.NewClient(rueidis.ClientOption{InitAddress: []string{r.Addr()}, DisableCache: true})
			require.NoError(t, err)
			t.Cleanup(rc.Close)
			cm, err := constraintapi.NewRedisCapacityManager(constraintapi.WithClient(rc), constraintapi.WithShardName("test"), constraintapi.WithClock(clock))
			require.NoError(t, err)
			q, shard := newQueue(t, rc, osqueue.WithClock(clock), osqueue.WithCapacityManager(cm),
				osqueue.WithAllowKeyQueues(func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) bool { return true }),
				osqueue.WithAcquireCapacityLeaseOnBacklogRefill(true))

			accountID, envID, fnID, appID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			app := constraintapi.Semaphore{ID: constraintapi.SemaphoreIDApp(appID), Weight: 1}
			sm := constraintapi.NewRedisSemaphoreManager(rc)
			config := osqueue.PartitionConstraintConfig{FunctionVersion: 1, Concurrency: osqueue.PartitionConcurrency{AccountConcurrency: 10, FunctionConcurrency: 1}}
			item := osqueue.QueueItem{FunctionID: fnID, WorkspaceID: envID, Data: osqueue.Item{
				Kind: osqueue.KindStart, Payload: json.RawMessage(`{"test":"payload"}`),
				Identifier: state.Identifier{AccountID: accountID, WorkspaceID: envID, WorkflowID: fnID, AppID: appID, RunID: ulid.Make()},
				Semaphores: []constraintapi.Semaphore{app},
			}}
			first, err := shard.EnqueueItem(ctx, item, clock.Now(), osqueue.EnqueueOpts{})
			require.NoError(t, err)
			part, backlog := osqueue.ItemShadowPartition(ctx, first), osqueue.ItemBacklog(ctx, first)
			refill, err := q.BacklogRefillConstraintCheck(ctx, &part, &backlog, config, []*osqueue.QueueItem{&first}, "refill", clock.Now(), true)
			require.NoError(t, err)
			require.Len(t, refill.ItemCapacityLeases, 1, "refill can reserve concurrency while no workers are connected")
			_, err = shard.BacklogRefill(ctx, &backlog, &part, clock.Now().Add(time.Second), refill.ItemsToRefill,
				osqueue.WithBacklogRefillItemCapacityLeases(refill.ItemCapacityLeases))
			require.NoError(t, err)
			loaded, err := shard.LoadQueueItem(ctx, first.ID)
			require.NoError(t, err)
			original := loaded.CapacityLease.LeaseID

			advance := func(d time.Duration) {
				clock.Advance(d)
				r.FastForward(d)
			}
			checkWorkerUsage := func(want int64) {
				t.Helper()
				_, used, err := sm.GetCapacity(ctx, accountID, app.ID, "")
				require.NoError(t, err)
				require.Equal(t, want, used)
			}

			checkWorkerUsage(0)
			denied, err := q.ItemLeaseConstraintCheck(ctx, &part, &backlog, config, loaded, clock.Now())
			require.NoError(t, err)
			require.Equal(t, enums.QueueConstraintSemaphore, denied.LimitingConstraint)
			require.Nil(t, denied.CapacityLease)
			checkWorkerUsage(0)

			_, err = sm.SetCapacity(ctx, accountID, app.ID, "worker-online", 1)
			require.NoError(t, err)
			if ending == "abandoned" {
				advance(osqueue.QueueLeaseDuration + time.Second)
				scavenged, err := cm.Scavenge(ctx)
				require.NoError(t, err)
				require.EqualValues(t, 1, scavenged.ReclaimedLeases)
				checkWorkerUsage(0)
				// The stored refill lease is stale. Dispatch can acquire all
				// capacity in one request and release it immediately.
			}

			if ending == "replayed" {
				advance(11 * time.Second)
			}
			admitted, err := q.ItemLeaseConstraintCheck(ctx, &part, &backlog, config, loaded, clock.Now())
			require.NoError(t, err)
			require.NotNil(t, admitted.CapacityLease)
			id := admitted.CapacityLease.LeaseID
			require.NotEqual(t, original, id)
			checkWorkerUsage(1)

			if ending == "replayed" {
				// Dispatch succeeded, but the caller lost its response. The
				// queue still only knows the original refill lease ID.
				advance(20 * time.Second)
				require.True(t, clock.Now().After(original.Timestamp()))
				require.Equal(t, 10*time.Second, id.Timestamp().Sub(clock.Now().Truncate(time.Millisecond)))

				replayed, err := q.ItemLeaseConstraintCheck(ctx, &part, &backlog, config, loaded, clock.Now())
				require.NoError(t, err)
				require.NotNil(t, replayed.CapacityLease)
				require.Equal(t, admitted.CapacityLease.IssuedAtMS, replayed.CapacityLease.IssuedAtMS)
				require.Greater(t, replayed.CapacityLease.LeaseID.Timestamp().Sub(clock.Now()), 17*time.Second)
				id = replayed.CapacityLease.LeaseID
				checkWorkerUsage(1)
			}

			if ending == "renewed" {
				for range 3 {
					advance(15 * time.Second)
					renewed, err := cm.ExtendLease(ctx, &constraintapi.CapacityExtendLeaseRequest{
						AccountID: accountID, LeaseID: id, IdempotencyKey: id.String(), Duration: osqueue.QueueLeaseDuration,
					})
					require.NoError(t, err)
					require.NotNil(t, renewed.LeaseID)
					id = *renewed.LeaseID
				}
				require.True(t, clock.Now().After(original.Timestamp()))
				checkWorkerUsage(1)
				_, err = sm.SetCapacity(ctx, accountID, app.ID, "second-worker-online", 2)
				require.NoError(t, err)
				item.ID = "other-item"
				blocked, err := q.ItemLeaseConstraintCheck(ctx, &part, &backlog, config, &item, clock.Now())
				require.NoError(t, err)
				require.Equal(t, enums.QueueConstraintFunctionConcurrency, blocked.LimitingConstraint)
			}

			_, err = cm.Release(ctx, &constraintapi.CapacityReleaseRequest{AccountID: accountID, LeaseID: id, IdempotencyKey: "complete"})
			require.NoError(t, err)
			checkWorkerUsage(0)
			item.ID = "next"
			next, err := q.ItemLeaseConstraintCheck(ctx, &part, &backlog, config, &item, clock.Now())
			require.NoError(t, err)
			require.NotNil(t, next.CapacityLease, "completion releases the function slot as well as the worker slot")
		})
	}
}
