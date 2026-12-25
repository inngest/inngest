package runner

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/cqrs/manager"
	"github.com/inngest/inngest/pkg/db/sqlite"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/pauses"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type noPauses struct{ pauses.Manager }

func (noPauses) IndexExists(context.Context, pauses.Index) (bool, error) { return false, nil }

// failingData fails to load the functions of "test/fail" events.
type failingData struct{ cqrs.Manager }

func (d failingData) FunctionsByTrigger(ctx context.Context, name string) ([]inngest.Function, error) {
	if name == "test/fail" {
		return nil, errors.New("unavailable")
	}
	return d.Manager.FunctionsByTrigger(ctx, name)
}

type receivedIDs struct {
	execution.NoopSyncLifecycleListener
	mu  sync.Mutex
	ids []ulid.ULID
}

func (r *receivedIDs) OnEventReceived(_ context.Context, evt event.TrackedEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, evt.GetInternalID())
}

func TestRecoverEvents(t *testing.T) {
	ctx := context.Background()
	conn, err := sqlite.Open(ctx, sqlite.Options{ForTest: true})
	require.NoError(t, err)
	defer conn.Close()
	cm := manager.New(sqlite.New(conn))

	now := time.Now()
	insert := func(name string, at time.Time) ulid.ULID {
		id := ulid.MustNew(ulid.Timestamp(at), ulid.DefaultEntropy())
		require.NoError(t, cm.InsertEvent(ctx, cqrs.Event{ID: id, EventName: name, EventTS: at.UnixMilli(), Pending: true}))
		return id
	}
	insert("test/expired", now.Add(-25*time.Hour))
	ok := insert("test/ok", now.Add(-time.Minute))
	failed := insert("test/fail", now.Add(-time.Minute))
	insert("test/new", now.Add(time.Second))

	received := &receivedIDs{}
	s := &svc{cqrs: cm, data: failingData{cm}, pm: noPauses{}, log: logger.StdlibLogger(ctx)}
	WithSyncLifecycleListeners(received)(s)

	require.Error(t, s.recoverEvents(ctx, now))
	require.ElementsMatch(t, []ulid.ULID{ok, failed}, received.ids)

	// Only the failed event and the new one are still pending.
	pending, err := cm.GetPendingEventsBefore(ctx, now.Add(time.Minute))
	require.NoError(t, err)
	names := []string{}
	for _, evt := range pending {
		names = append(names, evt.EventName)
	}
	require.Equal(t, []string{"test/fail", "test/new"}, names)
}
