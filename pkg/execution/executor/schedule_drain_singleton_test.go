package executor

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/singleton"
	"github.com/inngest/inngest/pkg/execution/state/redis_state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	telemetrytrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

// A draining function must skip new events without cancelling the run that
// currently holds the singleton lock.  Uses the real singleton, state, and
// queue Lua.
func TestScheduleDrainingKeepsActiveSingletonRun(t *testing.T) {
	for _, tc := range []struct {
		name     string
		debounce *inngest.Debounce
	}{
		{name: "cancel singleton"},
		{name: "cancel singleton with debounce", debounce: &inngest.Debounce{Period: "10s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := logger.WithStdlib(context.Background(), logger.VoidLogger())
			mr := miniredis.RunT(t)
			rc, err := rueidis.NewClient(rueidis.ClientOption{InitAddress: []string{mr.Addr()}, DisableCache: true})
			require.NoError(t, err)
			t.Cleanup(rc.Close)
			uc := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
			sc := redis_state.NewShardedClient(redis_state.ShardedClientOpts{
				UnshardedClient: uc, FunctionRunStateClient: rc, BatchClient: rc,
				StateDefaultKey: redis_state.StateDefaultKey, QueueDefaultKey: redis_state.QueueDefaultKey,
				FnRunIsSharded: redis_state.AlwaysShardOnRun,
			})
			mgr, err := redis_state.New(ctx, redis_state.WithShardedClient(sc), redis_state.WithPauseDeleter(redis_state.NewPauseStore(uc.Pauses())))
			require.NoError(t, err)
			rs := redis_state.MustRunServiceV2(mgr)
			shard := redis_state.NewQueueShard("local", redis_state.NewQueueClient(rc, redis_state.QueueDefaultKey))
			registry, err := queue.NewSingleShardRegistry(shard)
			require.NoError(t, err)
			q, err := queue.New(ctx, "drain-singleton", registry)
			require.NoError(t, err)

			key := "event.data.postId"
			req := capScheduleRequest(&inngest.Singleton{Key: &key, Mode: enums.SingletonModeCancel})
			req.Function.Name = "drain-singleton"
			req.Function.Slug = "drain-singleton"
			evt := req.Events[0].(event.InternalEvent)
			evt.Event.Data = map[string]any{"postId": "local-post"}
			req.Events[0] = evt

			cancels := &recordingCancelLifecycle{cancelled: make(chan sv2.Metadata, 1)}
			skips := &skipReasonLifecycle{skipped: make(chan enums.SkipReason, 1)}
			debouncer := &recordingDebouncer{}
			e := &executor{log: logger.VoidLogger(), smv2: rs, queue: q, shards: registry,
				singletonMgr: singleton.New(ctx, registry), fl: singletonRetryFunctionLoader{fn: &req.Function},
				tracerProvider: newRecordingTracerProvider(), conditionalTracer: telemetrytrace.NoopConditionalTracer(),
				lifecycles:    []execution.LifecycleListener{cancels},
				evtLifecycles: []execution.EventLifecycleListener{skips},
				debouncer:     debouncer,
			}

			// Start a run that owns the singleton lock before the drain begins.
			activeID, md, err := e.Schedule(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, md)
			scope := queue.Scope{AccountID: req.AccountID, EnvID: req.WorkspaceID, FunctionID: req.Function.ID}
			sk, err := singleton.SingletonKey(ctx, req.Function.ID, *req.Function.Singleton, evt.Event.Map())
			require.NoError(t, err)
			owner, err := shard.SingletonGetRunID(ctx, scope, sk)
			require.NoError(t, err)
			require.Equal(t, activeID, owner)

			// A new event for the same singleton key arrives while draining.
			drainedAt := time.Now().Add(-time.Minute)
			next := cloneScheduleRequest(req)
			fresh := evt
			fresh.ID = ulid.Make()
			fresh.Event.ID = fresh.ID.String()
			next.Events = []event.TrackedEvent{fresh}
			next.DrainedAt = &drainedAt
			next.Function.Debounce = tc.debounce

			_, _, err = e.Schedule(ctx, next)
			require.ErrorIs(t, err, ErrFunctionSkipped)
			require.False(t, debouncer.called, "a draining function must not debounce")

			select {
			case reason := <-skips.skipped:
				require.Equal(t, enums.SkipReasonFunctionDrained, reason)
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for skip lifecycle")
			}

			owner, err = shard.SingletonGetRunID(ctx, scope, sk)
			require.NoError(t, err)
			require.Equal(t, activeID, owner, "active run must keep the singleton lock")
			_, err = rs.LoadMetadata(ctx, md.ID)
			require.NoError(t, err, "active run state must remain")
			select {
			case <-cancels.cancelled:
				t.Fatal("active singleton run was cancelled")
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}
