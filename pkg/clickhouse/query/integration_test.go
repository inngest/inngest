package query

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/google/uuid"
	chtracing "github.com/inngest/inngest/pkg/clickhouse/tracing"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution/queue"
	statev1 "github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	v3listener "github.com/inngest/inngest/pkg/tracing/v3/listener"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// TestDualWriteThenClickHouseQueryRoundTrip drives the real execution lifecycle
// listener (v3listener.NewWithInserter wired to
// chtracing.NewClickHouseInserter) through a full scheduled->started->finished
// run and one event, then reads them back through chquery.Wrap -- proving the
// write and read sides agree end to end against real ClickHouse.
func TestDualWriteThenClickHouseQueryRoundTrip(t *testing.T) {
	h := requireClickHouse(t)
	ctx := context.Background()

	queuedAt := time.Now().UTC().Truncate(time.Millisecond)
	startedAt := queuedAt.Add(10 * time.Millisecond)
	endedAt := queuedAt.Add(20 * time.Millisecond)

	evt := event.NewBaseTrackedEvent(event.Event{
		Name: "e2e/clickhouse.test",
		Data: map[string]any{"order_id": "ord-123"},
	}, nil)

	md := sv2.Metadata{
		ID: sv2.ID{
			RunID:      ulid.MustNew(ulid.Timestamp(queuedAt), rand.Reader),
			FunctionID: uuid.New(),
			Tenant: sv2.Tenant{
				AccountID: consts.DevServerAccountID,
				EnvID:     consts.DevServerEnvID,
			},
		},
		Config: *sv2.InitConfig(&sv2.Config{
			StartedAt: startedAt,
			EventIDs:  []ulid.ULID{evt.GetInternalID()},
		}),
	}

	ins := chtracing.NewClickHouseInserter(h.Write)
	l := v3listener.NewWithInserter(ins, v3listener.WithBackendName("clickhouse"))
	t.Cleanup(func() {
		if c, ok := l.(v3listener.Closer); ok {
			_ = c.Close(context.Background())
		}
	})
	l.OnFunctionScheduled(ctx, md, queue.Item{}, nil)
	l.OnFunctionStarted(ctx, md, queue.Item{}, nil)
	l.OnFunctionFinished(ctx, md, queue.Item{}, nil, statev1.DriverResponse{
		Output: map[string]any{"status": "ok"},
	}, endedAt)
	l.OnEventReceived(ctx, evt)

	m := Wrap(nil, h.Read, consts.DevServerAccountID, consts.DevServerEnvID).(*Manager)

	require.Eventually(t, func() bool {
		r, err := m.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: md.ID.RunID})
		return err == nil && r.Status == enums.RunStatusCompleted
	}, 10*time.Second, 50*time.Millisecond, "run should be queryable as Completed after ClickHouse batch flush")

	trun, err := m.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: md.ID.RunID})
	require.NoError(t, err)
	require.Equal(t, []string{evt.GetInternalID().String()}, trun.TriggerIDs)
	require.NotEmpty(t, trun.TraceID)

	require.Eventually(t, func() bool {
		evts, err := m.GetEventsByInternalIDs(ctx, []ulid.ULID{evt.GetInternalID()})
		return err == nil && len(evts) == 1
	}, 10*time.Second, 50*time.Millisecond, "event should be queryable after ClickHouse batch flush")

	// GetTraceRuns + GetTraceRunsCount
	opt := cqrs.GetTraceRunOpt{
		Filter: cqrs.GetTraceRunFilter{
			AccountID: md.ID.Tenant.AccountID, WorkspaceID: md.ID.Tenant.EnvID,
			TimeField: enums.TraceRunTimeQueuedAt,
			From:      queuedAt.Add(-time.Hour), Until: queuedAt.Add(time.Hour),
		},
		Items: 40,
	}
	runs, err := m.GetTraceRuns(ctx, opt)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, md.ID.RunID.String(), runs[0].RunID)
	require.Equal(t, trun.TraceID, runs[0].TraceID)

	count, err := m.GetTraceRunsCount(ctx, opt)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	// GetTraceRunsByTriggerID via event_runs_lookup_mv
	byTrig, err := m.GetTraceRunsByTriggerID(ctx, evt.GetInternalID())
	require.NoError(t, err)
	require.Len(t, byTrig, 1)
	require.Equal(t, md.ID.RunID.String(), byTrig[0].RunID)

	// GetSpansByRunID returns full span tree with root matching trace_id
	root, err := m.GetSpansByRunID(ctx, md.ID.RunID)
	require.NoError(t, err)
	require.Equal(t, trun.TraceID, root.TraceID)
	require.True(t, root.GetIsRoot())

	byIDs, err := m.GetEventsByInternalIDs(ctx, []ulid.ULID{evt.GetInternalID()})
	require.NoError(t, err)
	require.Len(t, byIDs, 1)
	require.Equal(t, "e2e/clickhouse.test", byIDs[0].EventName)
	require.Equal(t, "ord-123", byIDs[0].EventData["order_id"])

	// Event query + count for the same tenant
	evts, err := m.GetEvents(ctx, byIDs[0].AccountID, byIDs[0].WorkspaceID, &cqrs.WorkspaceEventsOpts{
		Limit: 10,
		Names: []string{"e2e/clickhouse.test"},
	})
	require.NoError(t, err)
	require.NotEmpty(t, evts)
	evCount, err := m.GetEventsCount(ctx, byIDs[0].AccountID, byIDs[0].WorkspaceID, cqrs.WorkspaceEventsOpts{
		Limit: 10,
		Names: []string{"e2e/clickhouse.test"},
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, evCount, int64(1))
}
