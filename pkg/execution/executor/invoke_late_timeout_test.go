package executor

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/pauses"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/redis_state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

// Model an older queue proxy that requires an explicit shard name.
type legacyPauseTimeoutQueue struct {
	stubQueue
	dequeuedShards []string
}

func (q *legacyPauseTimeoutQueue) Dequeue(_ context.Context, shardName string, _ queue.QueueItem, _ ...queue.DequeueOptionFn) error {
	q.dequeuedShards = append(q.dequeuedShards, shardName)
	if shardName == "" {
		return queue.ErrQueueShardNotFound
	}
	return nil
}

func TestLateInvokeTimeoutPreservesCompletedSpan(t *testing.T) {
	ctx := t.Context()
	redis := miniredis.RunT(t)
	client, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{redis.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(client.Close)

	unsharded := redis_state.NewUnshardedClient(client, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
	store := redis_state.NewPauseStore(unsharded.Pauses())
	manager, err := redis_state.New(ctx,
		redis_state.WithShardedClient(redis_state.NewShardedClient(redis_state.ShardedClientOpts{
			UnshardedClient: unsharded, FunctionRunStateClient: client, BatchClient: client,
			StateDefaultKey: redis_state.StateDefaultKey, QueueDefaultKey: redis_state.QueueDefaultKey,
			FnRunIsSharded: redis_state.AlwaysShardOnRun,
		})),
		redis_state.WithPauseDeleter(store),
	)
	require.NoError(t, err)
	runState := redis_state.MustRunServiceV2(manager)
	pauseManager := pauses.NewPauseStoreManager(unsharded)

	pause, finished := invokePauseFixture()
	clock := clockwork.NewFakeClockAt(time.Now())
	pause.Expires = state.Time(clock.Now().Add(time.Minute))
	span := newSpanRef()
	carrier, err := json.Marshal(span)
	require.NoError(t, err)
	pause.Metadata = map[string]any{meta.PropagationKey: string(carrier)}

	md := sv2.Metadata{
		ID: sv2.ID{RunID: pause.Identifier.RunID, FunctionID: pause.Identifier.FunctionID,
			Tenant: sv2.Tenant{AccountID: pause.Identifier.AccountID, EnvID: pause.WorkspaceID, AppID: uuid.New()}},
		Config: *sv2.InitConfig(&sv2.Config{EventIDs: []ulid.ULID{ulid.Make()}, Idempotency: uuid.NewString()}),
	}
	_, err = runState.Create(ctx, sv2.CreateState{
		Metadata: md,
		Events:   []json.RawMessage{json.RawMessage(`{"name":"test"}`)},
	})
	require.NoError(t, err)
	_, err = store.SavePause(ctx, pause)
	require.NoError(t, err)

	q := &legacyPauseTimeoutQueue{}
	shards, err := queue.NewSingleShardRegistry(&racingQueueShard{})
	require.NoError(t, err)
	tracer := newRecordingTracerProvider()
	e := &executor{pm: pauseManager, smv2: runState, queue: q, log: logger.From(ctx),
		tracerProvider: tracer, clock: clock, shards: shards}

	// The child finishes successfully before its deadline.
	require.NoError(t, e.HandleInvokeFinish(ctx, finished))
	require.Len(t, tracer.updateCalls, 1)
	require.Equal(t, enums.StepStatusCompleted, tracer.updateCalls[0].Status)
	require.Equal(t, span, tracer.updateCalls[0].TargetSpan)
	require.Len(t, q.enqueued, 1)
	require.Equal(t, []string{"", "test"}, q.dequeuedShards)
	steps, err := runState.LoadSteps(ctx, md.ID)
	require.NoError(t, err)
	require.JSONEq(t, `{"data":"child result"}`, string(steps[pause.DataKey]))
	_, err = pauseManager.PauseByID(ctx, pauses.Index{WorkspaceID: pause.WorkspaceID, EventName: event.FnFinishedName}, pause.ID)
	require.ErrorIs(t, err, state.ErrPauseNotFound)

	// Cloud's timeout handler can receive an embedded copy of the consumed pause.
	// This reproduces delivery of that stale timer at the scheduled deadline.
	clock.Advance(time.Minute)
	timeout := execution.ResumeRequest{IsTimeout: true, IdempotencyKey: uuid.NewString()}
	timeout.SetInvokeTimeoutError()
	require.NoError(t, e.Resume(ctx, pause, timeout))

	// The durable result stays successful and no second discovery is queued.
	steps, err = runState.LoadSteps(ctx, md.ID)
	require.NoError(t, err)
	require.JSONEq(t, `{"data":"child result"}`, string(steps[pause.DataKey]))
	require.Len(t, q.enqueued, 1)

	var statuses []enums.StepStatus
	for _, update := range tracer.updateCalls {
		require.Equal(t, span, update.TargetSpan)
		statuses = append(statuses, update.Status)
	}
	require.Equal(t, []enums.StepStatus{enums.StepStatusCompleted}, statuses,
		"a stale timer must not overwrite a successful invocation span")
}
