package executor

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution/driver"
	"github.com/inngest/inngest/pkg/execution/objects"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// scheduleRun schedules one input, saves the steps on the run, and returns
// the run instance that objectRequest reads.
func (h *objectHarness) scheduleRun(t *testing.T, input *event.Event, steps ...string) (sv2.ID, *runInstance) {
	t.Helper()
	req, id := h.request(input)
	_, _, err := h.e.Schedule(h.ctx, req)
	require.NoError(t, err)
	for _, step := range steps {
		_, err := h.e.smv2.SaveStep(h.ctx, id, step, []byte(`{"data":null}`))
		require.NoError(t, err)
	}
	md, err := h.e.smv2.LoadMetadata(h.ctx, id)
	require.NoError(t, err)
	evts, err := h.e.smv2.LoadEvents(h.ctx, id)
	require.NoError(t, err)
	return id, &runInstance{
		md:     md,
		f:      req.Function,
		events: evts,
	}
}

// commitExpiring opens the instance for a scheduled trigger run and commits
// one state from that run that expires after d.
func (h *objectHarness) commitExpiring(t *testing.T, d time.Duration) objects.Snapshot {
	t.Helper()
	_, firstID := h.open(t)
	opened, err := h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	snap, err := h.store.Commit(h.ctx, objects.Commit{
		Base:      opened,
		RunID:     firstID.RunID,
		State:     json.RawMessage(`{"n":1}`),
		ExpiresAt: time.Now().Add(d),
	})
	require.NoError(t, err)
	return snap
}

// TestObjectRequestTouch covers the touch that every request makes.
func TestObjectRequestTouch(t *testing.T) {
	t.Run("a request moves the expiry and not the counter", func(t *testing.T) {
		h := newObjectHarness(t)
		h.req.Function.Object.IdleTTL = time.Hour
		committed := h.commitExpiring(t, 2*time.Minute)

		start := time.Now()
		_, run := h.scheduleRun(t, h.tick(t))
		object, replay, err := h.e.objectRequest(h.ctx, run)
		require.NoError(t, err)
		require.Nil(t, replay)
		require.Equal(t, committed.Counter, object.Version)
		require.JSONEq(t, `{"n":1}`, string(object.State))

		// the new expiry is the idle ttl plus the longest request after the
		// request, and the counter and state did not change.
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, committed.Counter, snap.Counter)
		require.Equal(t, committed.State, snap.State)
		wantExpiry := start.Add(time.Hour + consts.MaxFunctionTimeout)
		require.WithinDuration(t, wantExpiry, snap.ExpiresAt, 5*time.Second)
		require.False(t, snap.IsExpired(start.Add(30*time.Minute)))
		require.False(t, snap.IsExpired(start.Add(30*time.Minute+consts.MaxFunctionTimeout)))
		require.True(t, snap.IsExpired(wantExpiry.Add(time.Minute)))
	})

	t.Run("a request of a run with saved steps moves the expiry", func(t *testing.T) {
		h := newObjectHarness(t)
		h.req.Function.Object.IdleTTL = time.Hour
		committed := h.commitExpiring(t, 2*time.Minute)

		start := time.Now()
		_, run := h.scheduleRun(t, h.tick(t), "step-1")
		object, _, err := h.e.objectRequest(h.ctx, run)
		require.NoError(t, err)
		require.Equal(t, committed.Counter, object.Version)

		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, committed.Counter, snap.Counter)
		require.WithinDuration(t, start.Add(time.Hour+consts.MaxFunctionTimeout), snap.ExpiresAt, 5*time.Second)
	})

	t.Run("an expiry further out is kept", func(t *testing.T) {
		h := newObjectHarness(t)
		h.req.Function.Object.IdleTTL = time.Hour
		committed := h.commitExpiring(t, 6*time.Hour)

		_, run := h.scheduleRun(t, h.tick(t))
		object, _, err := h.e.objectRequest(h.ctx, run)
		require.NoError(t, err)
		require.Equal(t, committed.Counter, object.Version)

		// the touch asks for three hours, the idle ttl plus the longest
		// request.  the record still has the six hours of its commit.
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, committed, snap)
	})

	t.Run("the run commits on the version it was sent", func(t *testing.T) {
		h := newObjectHarness(t)
		h.req.Function.Object.IdleTTL = time.Hour
		committed := h.commitExpiring(t, 2*time.Minute)

		d := &objectReturnDriver{
			echo: true,
			ops: []*state.GeneratorOpcode{
				objectReturnOp(t, state.ObjectReturn{
					State: json.RawMessage(`{"n":2}`),
				}),
			},
		}
		id, resp, err := h.runObject(t, d, h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		require.Equal(t, committed.Counter, d.seen.Version)

		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, committed.Counter+1, snap.Counter)
		require.JSONEq(t, `{"n":2}`, string(snap.State))
		require.Equal(t, id.RunID, *snap.LastRunID)
	})

	t.Run("a record the request opens gets the expiry of a request", func(t *testing.T) {
		// the default idle ttl is 7 days, which is past the one day expiry
		// of an open.
		h := newObjectHarness(t)
		_, run := h.scheduleRun(t, nil)
		_, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.ErrorIs(t, err, objects.ErrNotFound)

		start := time.Now()
		object, _, err := h.e.objectRequest(h.ctx, run)
		require.NoError(t, err)
		require.Equal(t, int64(0), object.Version)
		require.Nil(t, object.State)

		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, int64(0), snap.Counter)
		require.NotEqual(t, ulid.ULID{}, snap.ObjectID)
		require.NotEqual(t, run.md.ID.RunID, snap.ObjectID)
		require.WithinDuration(t, start.Add(consts.DefaultObjectIdleTTL+consts.MaxFunctionTimeout), snap.ExpiresAt, 5*time.Second)
	})

	t.Run("a record another run opened stays at counter 0", func(t *testing.T) {
		h := newObjectHarness(t)
		h.open(t)
		firstObjectID := h.instanceObjectID(t)

		_, run := h.scheduleRun(t, h.tick(t))
		object, _, err := h.e.objectRequest(h.ctx, run)
		require.NoError(t, err)
		require.Equal(t, int64(0), object.Version)
		require.Nil(t, object.State)
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, firstObjectID, snap.ObjectID)
		require.Equal(t, int64(0), snap.Counter)
	})
}

// TestObjectRequestMissingInstance runs inputs whose instance is gone.  a
// run with saved steps fails without retry.  the first request of a
// trigger opens a fresh instance, and the first request of a tick is
// cancelled.  a tick whose key has a new instance by then gets the same
// result, and the new record does not change.
func TestObjectRequestMissingInstance(t *testing.T) {
	tests := []struct {
		name string
		// tick schedules a tick of the instance in place of a trigger.
		tick  bool
		steps []string
		// reopen opens a new instance of the key after the end, the way a
		// later trigger does.
		reopen bool
		opens  bool
		cancel bool
	}{
		{
			name:  "trigger with saved steps fails",
			steps: []string{"step-1"},
		},
		{
			name:  "tick with saved steps fails",
			tick:  true,
			steps: []string{"step-1"},
		},
		{
			name:  "first request of a trigger opens",
			opens: true,
		},
		{
			name:   "first request of a tick cancels",
			tick:   true,
			cancel: true,
		},
		{
			name:   "tick with saved steps fails on a reopened instance",
			tick:   true,
			steps:  []string{"step-1"},
			reopen: true,
		},
		{
			name:   "first request of a tick cancels on a reopened instance",
			tick:   true,
			reopen: true,
			cancel: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newObjectHarness(t)
			h.openAndCommit(t)
			d := &objectDriverV1{}
			h.e.driverv1 = map[string]driver.DriverV1{
				d.Name(): d,
			}
			var input *event.Event
			if tt.tick {
				input = h.tick(t)
			}
			id, _ := h.scheduleRun(t, input, tt.steps...)
			snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
			require.NoError(t, err)
			require.NoError(t, h.store.End(h.ctx, snap))
			var reopened ulid.ULID
			if tt.reopen {
				fresh, err := h.store.Open(h.ctx, h.objectID("user-1"))
				require.NoError(t, err)
				reopened = fresh.ObjectID
			}

			resp, err := h.execute(t, id)
			switch {
			case tt.opens:
				require.ErrorContains(t, err, "object driver stub")
				require.Equal(t, 1, d.calls)
				require.Equal(t, int64(0), d.seen.Version)
				snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
				require.NoError(t, err)
				require.NotEqual(t, ulid.ULID{}, snap.ObjectID)
				require.NotEqual(t, id.RunID, snap.ObjectID)
				return
			case tt.cancel:
				require.ErrorIs(t, err, state.ErrFunctionCancelled)
			default:
				require.ErrorContains(t, err, "expired or was removed while run")
				require.ErrorContains(t, err, `"user-1"`)
				require.False(t, queue.ShouldRetry(err, 0, 3))
			}
			require.Nil(t, resp)
			require.Equal(t, 0, d.calls)
			if tt.reopen {
				// the new instance is as the later trigger opened it.
				snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
				require.NoError(t, err)
				require.Equal(t, reopened, snap.ObjectID)
				require.Equal(t, int64(0), snap.Counter)
				require.Nil(t, snap.LastRunID)
				return
			}
			_, err = h.store.Load(h.ctx, h.objectID("user-1"))
			require.ErrorIs(t, err, objects.ErrNotFound)
		})
	}
}
