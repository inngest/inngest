package executor

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// subscribeOrdersTTL runs one input that subscribes the harness key to the
// test inbox with ttl and commits.  loops.InputTick runs a tick, and any other
// input runs the trigger.
func (h *loopHarness) subscribeOrdersTTL(t *testing.T, input string, ttl string) (sv2.ID, *state.DriverResponse, error) {
	t.Helper()
	d := &loopInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				loopReturnOp(t, state.LoopReturn{
					State: json.RawMessage(`{"n":1}`),
					Subscribe: []state.LoopSubscribe{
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
	if input == loops.InputTick {
		return h.runInbox(t, d, h.tick(t))
	}
	return h.runInbox(t, d, nil)
}

// loadSubscriptionExpire loads the KindLoopSubscriptionExpire item of the
// test inbox subscription sub of the instance with loopID.
func (h *loopHarness) loadSubscriptionExpire(t *testing.T, loopID ulid.ULID, sub loops.Subscription) (*queue.QueueItem, error) {
	t.Helper()
	jobID := loopJobID("expired", loopID, sub.Name+":"+sub.PauseID.String())
	return h.shard.LoadQueueItem(h.ctx, queue.HashID(h.ctx, jobID))
}

// subscriptionExpireItem loads the expiry item of sub the way the queue
// hands it to the service.
func (h *loopHarness) subscriptionExpireItem(t *testing.T, loopID ulid.ULID, sub loops.Subscription) queue.Item {
	t.Helper()
	loaded, err := h.loadSubscriptionExpire(t, loopID, sub)
	require.NoError(t, err)
	item := loaded.Data
	item.At = time.UnixMilli(loaded.AtMS)
	return item
}

func TestLoopSubscriptionTTL(t *testing.T) {
	t.Run("a ttl expires the pause and enqueues the expiry item", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		start := time.Now()
		_, resp, err := h.subscribeOrdersTTL(t, loops.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		loopID := h.instanceLoopID(t)
		sub := h.ordersSubscription(t, loopID)

		pause, err := h.pauseOf(sub)
		require.NoError(t, err)
		require.WithinDuration(t, start.Add(time.Hour), time.Time(pause.Expires), 5*time.Second)

		loaded, err := h.loadSubscriptionExpire(t, loopID, sub)
		require.NoError(t, err)
		require.Equal(t, queue.KindLoopSubscriptionExpire, loaded.Data.Kind)
		require.WithinDuration(t, start.Add(time.Hour), time.UnixMilli(loaded.AtMS), 5*time.Second)
		payload, ok := loaded.Data.Payload.(queue.PayloadLoop)
		require.True(t, ok)
		require.Equal(t, queue.PayloadLoop{
			Key:     "user-1",
			Kind:    loops.InputExpired,
			ID:      testInbox,
			LoopID:  loopID,
			PauseID: sub.PauseID,
		}, payload)
	})

	t.Run("no ttl enqueues no expiry item", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		loopID := h.subscribeOrders(t)
		_, err := h.loadSubscriptionExpire(t, loopID, h.ordersSubscription(t, loopID))
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("a subscribe with the same event and if keeps the expiry", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		_, resp, err := h.subscribeOrdersTTL(t, loops.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		loopID := h.instanceLoopID(t)
		first := h.ordersSubscription(t, loopID)
		firstPause, err := h.pauseOf(first)
		require.NoError(t, err)

		id, resp, err := h.subscribeOrdersTTL(t, loops.InputTick, "2h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)

		require.Equal(t, first, h.ordersSubscription(t, loopID))
		pause, err := h.pauseOf(first)
		require.NoError(t, err)
		require.Equal(t, firstPause.Expires, pause.Expires)

		// the second run's subscription would have its own pause id and item.
		second := first
		second.PauseID = loopInboxPauseID(loopID, id.RunID, loops.Subscription{
			Name:  testInbox,
			Event: testInboxEvent,
			If:    testInboxIf,
		})
		require.NotEqual(t, first.PauseID, second.PauseID)
		_, err = h.loadSubscriptionExpire(t, loopID, second)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("the expiry removes the subscription and starts an expired run", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		_, resp, err := h.subscribeOrdersTTL(t, loops.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		loopID := h.instanceLoopID(t)
		sub := h.ordersSubscription(t, loopID)
		h.pushOrder(t, loopID, 2)
		item := h.subscriptionExpireItem(t, loopID, sub)

		// the service hands the removal to its own executor.
		s, _, _ := h.loopService(t, h.req.Function)
		s.exec = h.e
		require.NoError(t, s.handleLoopSubscriptionExpire(h.ctx, item))

		require.Empty(t, h.subscriptionNames(t, loopID))
		_, err = h.pauseOf(sub)
		require.ErrorIs(t, err, state.ErrPauseNotFound)
		h.requireOrders(t, loopID)

		// the run that follows the removal has the expired event.
		s, exec, _ := h.loopService(t, h.req.Function)
		require.NoError(t, s.handleLoopInput(h.ctx, item))
		require.Len(t, exec.reqs, 1)
		evt := exec.reqs[0].Events[0].GetEvent()
		require.Equal(t, loops.EventExpired, evt.Name)
		require.Equal(t, map[string]any{
			"key":     "user-1",
			"id":      testInbox,
			"loop_id": loopID.String(),
		}, evt.Data)
		require.NotNil(t, exec.mds[0])
	})

	t.Run("the item of a replaced subscription does nothing", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		_, resp, err := h.subscribeOrdersTTL(t, loops.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		loopID := h.instanceLoopID(t)
		old := h.ordersSubscription(t, loopID)
		item := h.subscriptionExpireItem(t, loopID, old)

		_, resp, err = h.runInbox(t, &loopInboxDriver{
			calls: [][]*state.GeneratorOpcode{
				{
					loopReturnOp(t, state.LoopReturn{
						State: json.RawMessage(`{"n":2}`),
						Subscribe: []state.LoopSubscribe{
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
		replaced := h.ordersSubscription(t, loopID)
		require.NotEqual(t, old.PauseID, replaced.PauseID)

		removed, err := h.e.expireLoopSubscription(h.ctx, item)
		require.NoError(t, err)
		require.False(t, removed)
		require.Equal(t, replaced, h.ordersSubscription(t, loopID))
		_, err = h.pauseOf(replaced)
		require.NoError(t, err)
	})

	t.Run("the item after an unsubscribe does nothing", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		_, resp, err := h.subscribeOrdersTTL(t, loops.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		loopID := h.instanceLoopID(t)
		item := h.subscriptionExpireItem(t, loopID, h.ordersSubscription(t, loopID))

		_, resp, err = h.runInbox(t, &loopInboxDriver{
			calls: [][]*state.GeneratorOpcode{
				{
					loopReturnOp(t, state.LoopReturn{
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

		removed, err := h.e.expireLoopSubscription(h.ctx, item)
		require.NoError(t, err)
		require.False(t, removed)
	})

	t.Run("the max ttl comes from the option", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		var tenant domain.Tenant
		h.e.loopSubscriptionMaxTTL = func(_ context.Context, tn domain.Tenant) time.Duration {
			tenant = tn
			return time.Hour
		}

		id, resp, err := h.subscribeOrdersTTL(t, loops.InputEvent, "2h")
		h.requireLoopFailed(t, id, resp, err, "has a ttl of 2h0m0s, the limit is 1h0m0s")
		require.Equal(t, h.loopID("user-1").Tenant, tenant)

		_, resp, err = h.subscribeOrdersTTL(t, loops.InputEvent, "1h")
		require.NoError(t, err)
		require.Nil(t, resp.Err)
	})
}
