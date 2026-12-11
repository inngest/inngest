package executor

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution/driver"
	"github.com/inngest/inngest/pkg/execution/objects"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// subscribeOrdersTTL runs one input that subscribes the harness key to the
// test inbox with ttl and commits.  objects.InputTick runs a tick, and any other
// input runs the trigger.
func (h *objectHarness) subscribeOrdersTTL(t *testing.T, input string, ttl string) (sv2.ID, *state.DriverResponse, error) {
	t.Helper()
	d := &objectInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				objectReturnOp(t, state.ObjectReturn{
					State: json.RawMessage(`{"n":1}`),
					Subscribe: []state.ObjectSubscribe{
						{
							ID:    testInbox,
							Event: testInboxEvent,
							If:    testInboxIf,
							TTL:   ttl,
						},
					},
				}),
			},
		},
	}
	if input == objects.InputTick {
		return h.runInbox(t, d, h.tick(t))
	}
	return h.runInbox(t, d, nil)
}

// loadSubscriptionExpire loads the KindObjectSubscriptionExpire item of the
// test inbox subscription sub of the instance with objectID.
func (h *objectHarness) loadSubscriptionExpire(t *testing.T, objectID ulid.ULID, sub objects.Subscription) (*queue.QueueItem, error) {
	t.Helper()
	jobID := objectJobID("expired", objectID, sub.Name+":"+sub.PauseID.String())
	return h.shard.LoadQueueItem(h.ctx, queue.HashID(h.ctx, jobID))
}

// subscriptionExpireItem loads the expiry item of sub the way the queue
// hands it to the service.
func (h *objectHarness) subscriptionExpireItem(t *testing.T, objectID ulid.ULID, sub objects.Subscription) queue.Item {
	t.Helper()
	loaded, err := h.loadSubscriptionExpire(t, objectID, sub)
	require.NoError(t, err)
	item := loaded.Data
	item.At = time.UnixMilli(loaded.AtMS)
	return item
}

func TestObjectSubscriptionTTL(t *testing.T) {
	t.Run("a ttl expires the pause and enqueues the expiry item", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		start := time.Now()
		_, resp, err := h.subscribeOrdersTTL(t, objects.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		objectID := h.instanceObjectID(t)
		sub := h.ordersSubscription(t, objectID)

		pause, err := h.pauseOf(sub)
		require.NoError(t, err)
		require.WithinDuration(t, start.Add(time.Hour), time.Time(pause.Expires), 5*time.Second)

		loaded, err := h.loadSubscriptionExpire(t, objectID, sub)
		require.NoError(t, err)
		require.Equal(t, queue.KindObjectSubscriptionExpire, loaded.Data.Kind)
		require.WithinDuration(t, start.Add(time.Hour), time.UnixMilli(loaded.AtMS), 5*time.Second)
		payload, ok := loaded.Data.Payload.(queue.PayloadObject)
		require.True(t, ok)
		require.Equal(t, queue.PayloadObject{
			Key:     "user-1",
			Kind:    objects.InputExpired,
			ID:      testInbox,
			ObjectID:  objectID,
			PauseID: sub.PauseID,
		}, payload)
	})

	t.Run("no ttl enqueues no expiry item", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		objectID := h.subscribeOrders(t)
		_, err := h.loadSubscriptionExpire(t, objectID, h.ordersSubscription(t, objectID))
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("a subscribe with the same event and if keeps the expiry", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		_, resp, err := h.subscribeOrdersTTL(t, objects.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		objectID := h.instanceObjectID(t)
		first := h.ordersSubscription(t, objectID)
		firstPause, err := h.pauseOf(first)
		require.NoError(t, err)

		id, resp, err := h.subscribeOrdersTTL(t, objects.InputTick, "2h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)

		require.Equal(t, first, h.ordersSubscription(t, objectID))
		pause, err := h.pauseOf(first)
		require.NoError(t, err)
		require.Equal(t, firstPause.Expires, pause.Expires)

		// the second run's subscription would have its own pause id and item.
		second := first
		second.PauseID = objectInboxPauseID(objectID, id.RunID, objects.Subscription{
			Name:  testInbox,
			Event: testInboxEvent,
			If:    testInboxIf,
		})
		require.NotEqual(t, first.PauseID, second.PauseID)
		_, err = h.loadSubscriptionExpire(t, objectID, second)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("the expiry removes the subscription and starts an expired run", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		_, resp, err := h.subscribeOrdersTTL(t, objects.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		objectID := h.instanceObjectID(t)
		sub := h.ordersSubscription(t, objectID)
		h.pushOrder(t, objectID, 2)
		item := h.subscriptionExpireItem(t, objectID, sub)

		// the service hands the removal to its own executor.
		s, _, _ := h.objectService(t, h.req.Function)
		s.exec = h.e
		require.NoError(t, s.handleObjectSubscriptionExpire(h.ctx, item))

		require.Empty(t, h.subscriptionNames(t, objectID))
		_, err = h.pauseOf(sub)
		require.ErrorIs(t, err, state.ErrPauseNotFound)
		h.requireOrders(t, objectID)

		// the run that follows the removal has the expired event.
		s, exec, _ := h.objectService(t, h.req.Function)
		require.NoError(t, s.handleObjectInput(h.ctx, item))
		require.Len(t, exec.reqs, 1)
		evt := exec.reqs[0].Events[0].GetEvent()
		require.Equal(t, objects.EventExpired, evt.Name)
		require.Equal(t, map[string]any{
			"key":     "user-1",
			"id":      testInbox,
			"object_id": objectID.String(),
		}, evt.Data)
		require.NotNil(t, exec.mds[0])
	})

	t.Run("the item of a replaced subscription does nothing", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		_, resp, err := h.subscribeOrdersTTL(t, objects.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		objectID := h.instanceObjectID(t)
		old := h.ordersSubscription(t, objectID)
		item := h.subscriptionExpireItem(t, objectID, old)

		_, resp, err = h.runInbox(t, &objectInboxDriver{
			calls: [][]*state.GeneratorOpcode{
				{
					objectReturnOp(t, state.ObjectReturn{
						State: json.RawMessage(`{"n":2}`),
						Subscribe: []state.ObjectSubscribe{
							{
								ID:    testInbox,
								Event: "app/order.updated",
								TTL:   "1h",
							},
						},
					}),
				},
			},
		}, h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		replaced := h.ordersSubscription(t, objectID)
		require.NotEqual(t, old.PauseID, replaced.PauseID)

		removed, err := h.e.expireObjectSubscription(h.ctx, item)
		require.NoError(t, err)
		require.False(t, removed)
		require.Equal(t, replaced, h.ordersSubscription(t, objectID))
		_, err = h.pauseOf(replaced)
		require.NoError(t, err)
	})

	t.Run("the item after an unsubscribe does nothing", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		_, resp, err := h.subscribeOrdersTTL(t, objects.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		objectID := h.instanceObjectID(t)
		item := h.subscriptionExpireItem(t, objectID, h.ordersSubscription(t, objectID))

		_, resp, err = h.runInbox(t, &objectInboxDriver{
			calls: [][]*state.GeneratorOpcode{
				{
					objectReturnOp(t, state.ObjectReturn{
						State: json.RawMessage(`{"n":2}`),
						Unsubscribe: []string{
							testInbox,
						},
					}),
				},
			},
		}, h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)

		removed, err := h.e.expireObjectSubscription(h.ctx, item)
		require.NoError(t, err)
		require.False(t, removed)
	})

	// runExpired schedules and runs the expired run of the test inbox with d.
	runExpired := func(t *testing.T, h *objectHarness, objectID ulid.ULID, d *objectReturnDriver) (sv2.ID, *state.DriverResponse, error) {
		t.Helper()
		h.e.driverv1 = map[string]driver.DriverV1{
			d.Name(): d,
		}
		ev := objects.NewExpiredEvent("user-1", testInbox, objectID)
		req, id := h.request(&ev)
		_, _, err := h.e.Schedule(h.ctx, req)
		require.NoError(t, err)
		resp, err := h.execute(t, id)
		return id, resp, err
	}

	t.Run("an expired run is cancelled when a run subscribed again", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		_, resp, err := h.subscribeOrdersTTL(t, objects.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		objectID := h.instanceObjectID(t)
		item := h.subscriptionExpireItem(t, objectID, h.ordersSubscription(t, objectID))
		removed, err := h.e.expireObjectSubscription(h.ctx, item)
		require.NoError(t, err)
		require.True(t, removed)

		// a run that was in progress at the ttl commits its subscribe after
		// the removal.
		_, resp, err = h.subscribeOrdersTTL(t, objects.InputTick, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		renewed := h.ordersSubscription(t, objectID)

		d := &objectReturnDriver{
			echo: true,
			ops: []*state.GeneratorOpcode{
				objectReturnOp(t, state.ObjectReturn{
					State: json.RawMessage(`{"n":2}`),
				}),
			},
		}
		id, resp, err := runExpired(t, h, objectID, d)
		require.ErrorIs(t, err, state.ErrFunctionCancelled)
		require.Nil(t, resp)
		require.Equal(t, 0, d.calls)
		h.requireRunGone(t, id)
		require.Equal(t, event.FnCancelledName, h.lastFinished(t, event.FnCancelledName).Name)
		require.Equal(t, renewed, h.ordersSubscription(t, objectID))
	})

	t.Run("an expired run calls the SDK when the subscription is gone", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		_, resp, err := h.subscribeOrdersTTL(t, objects.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		objectID := h.instanceObjectID(t)
		item := h.subscriptionExpireItem(t, objectID, h.ordersSubscription(t, objectID))
		removed, err := h.e.expireObjectSubscription(h.ctx, item)
		require.NoError(t, err)
		require.True(t, removed)

		d := &objectReturnDriver{
			echo: true,
			ops: []*state.GeneratorOpcode{
				objectReturnOp(t, state.ObjectReturn{
					State: json.RawMessage(`{"n":2}`),
				}),
			},
		}
		_, resp, err = runExpired(t, h, objectID, d)
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		require.Equal(t, 1, d.calls)
		require.Empty(t, h.subscriptionNames(t, objectID))
	})

	t.Run("the max ttl comes from the option", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		var tenant domain.Tenant
		h.e.objectSubscriptionMaxTTL = func(_ context.Context, tn domain.Tenant) time.Duration {
			tenant = tn
			return time.Hour
		}

		id, resp, err := h.subscribeOrdersTTL(t, objects.InputEvent, "2h")
		h.requireObjectFailed(t, id, resp, err, "has a ttl of 2h0m0s, the limit is 1h0m0s")
		require.Equal(t, h.objectID("user-1").Tenant, tenant)

		_, resp, err = h.subscribeOrdersTTL(t, objects.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
	})
}
