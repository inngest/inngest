package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/driver"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/execution/pauses"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/inngest/inngest/pkg/execution/state/kv/kvredis"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

// loopInboxDriver answers request n with calls[n].  it copies the version
// from the request's loop block into a LoopReturn, the way an SDK does, and
// records the inbox metadata that each request was given.
type loopInboxDriver struct {
	calls [][]*state.GeneratorOpcode
	n     int
	// inboxes has loop.Inboxes of each request, or nil when the request had
	// none.
	inboxes []map[string]driver.SDKLoopInbox
}

func (d *loopInboxDriver) Name() string {
	return "http"
}

func (d *loopInboxDriver) Execute(ctx context.Context, _ sv2.StateLoader, _ sv2.Metadata, _ queue.Item, _ inngest.Edge, step inngest.Step, _ int, _ int) (*state.DriverResponse, error) {
	loop := driver.LoopFromContext(ctx)
	if loop != nil {
		d.inboxes = append(d.inboxes, loop.Inboxes)
	} else {
		d.inboxes = append(d.inboxes, nil)
	}

	ops := d.calls[d.n]
	d.n++
	for i, op := range ops {
		if op.Op != enums.OpcodeLoopReturn || loop == nil {
			continue
		}
		ret, err := op.LoopReturn()
		if err != nil {
			return nil, err
		}
		ret.Version = loop.Version
		data, err := json.Marshal(ret)
		if err != nil {
			return nil, err
		}
		echoed := *op
		echoed.Data = data
		ops[i] = &echoed
	}
	return &state.DriverResponse{
		Step:       step,
		StatusCode: 206,
		Generator:  ops,
	}, nil
}

// runInbox schedules one input and drives its start item with d.
func (h *loopHarness) runInbox(t *testing.T, d *loopInboxDriver, input *event.Event) (sv2.ID, *state.DriverResponse, error) {
	t.Helper()
	h.e.driverv1 = map[string]driver.DriverV1{
		d.Name(): d,
	}
	req, id := h.request(input)
	_, _, err := h.e.Schedule(h.ctx, req)
	require.NoError(t, err)
	resp, err := h.execute(t, id)
	return id, resp, err
}

// executeEdge drives the run's one edge item, which a step enqueues after
// the start item.
func (h *loopHarness) executeEdge(t *testing.T, id sv2.ID) (*state.DriverResponse, error) {
	t.Helper()
	scope := queue.Scope{
		AccountID:  id.Tenant.AccountID,
		EnvID:      id.Tenant.EnvID,
		FunctionID: id.FunctionID,
	}
	items, err := h.q.ItemsByRunID(h.ctx, h.shard, scope, id.RunID)
	require.NoError(t, err)
	var edges []queue.Item
	for _, it := range items {
		if it.Data.Kind == queue.KindEdge {
			edges = append(edges, it.Data)
		}
	}
	require.Len(t, edges, 1)
	edge, err := queue.GetEdge(edges[0])
	require.NoError(t, err)
	return h.e.Execute(h.ctx, edges[0].Identifier, edges[0], edge.Edge)
}

const (
	testInbox      = "orders"
	testInboxEvent = "app/order"
	testInboxIf    = "async.data.n > 1"
)

// subscribeOrders runs a trigger that subscribes the harness key to the
// test inbox and commits.  it returns the LoopID of the instance.
func (h *loopHarness) subscribeOrders(t *testing.T) ulid.ULID {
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
						},
					},
				}),
			},
		},
	}
	_, resp, err := h.runInbox(t, d, nil)
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	require.Equal(t, []map[string]driver.SDKLoopInbox{nil}, d.inboxes)
	return h.instanceLoopID(t)
}

// loopSubscriptionNames returns the names of subs, in order.
func loopSubscriptionNames(subs []loops.Subscription) []string {
	names := make([]string, len(subs))
	for i, sub := range subs {
		names[i] = sub.Name
	}
	return names
}

// subscriptionNames returns the inbox names in the subscription index of the
// instance of the harness key with loopID.
func (h *loopHarness) subscriptionNames(t *testing.T, loopID ulid.ULID) []string {
	t.Helper()
	subs, err := h.e.loopInbox.Subscriptions(h.ctx, h.loopID("user-1").Tenant, loopID)
	require.NoError(t, err)
	return loopSubscriptionNames(subs)
}

// ordersInbox returns the test inbox of the instance with loopID.
func (h *loopHarness) ordersInbox(loopID ulid.ULID) loops.Inbox {
	return loops.Inbox{
		Tenant: h.loopID("user-1").Tenant,
		LoopID: loopID,
		Name:   testInbox,
	}
}

// ordersSubscription returns the index entry of the test inbox of the
// instance with loopID.  the test fails when the inbox is not subscribed.
func (h *loopHarness) ordersSubscription(t *testing.T, loopID ulid.ULID) loops.Subscription {
	t.Helper()
	subs, err := h.e.loopInbox.Subscriptions(h.ctx, h.loopID("user-1").Tenant, loopID)
	require.NoError(t, err)
	for _, sub := range subs {
		if sub.Name == testInbox {
			return sub
		}
	}
	require.FailNow(t, "the test inbox is not subscribed")
	return loops.Subscription{}
}

// pauseOf loads the pause that the index entry sub names.
func (h *loopHarness) pauseOf(sub loops.Subscription) (*state.Pause, error) {
	return h.e.pm.PauseByID(h.ctx, pauses.Index{
		WorkspaceID: h.req.WorkspaceID,
		EventName:   sub.Event,
	}, sub.PauseID)
}

// pushOrder pushes one event with data n to the test inbox and returns it.
func (h *loopHarness) pushOrder(t *testing.T, loopID ulid.ULID, n int) loops.InboxEvent {
	t.Helper()
	ev := loops.InboxEvent{
		ID:    ulid.Make(),
		Event: json.RawMessage(fmt.Sprintf(`{"name":%q,"data":{"n":%d}}`, testInboxEvent, n)),
	}
	require.NoError(t, h.e.loopInbox.Push(h.ctx, h.ordersInbox(loopID), ev))
	return ev
}

// requireOrders checks the data of the events in the test inbox, in order.
func (h *loopHarness) requireOrders(t *testing.T, loopID ulid.ULID, want ...int) {
	t.Helper()
	events, err := h.e.loopInbox.Peek(h.ctx, h.ordersInbox(loopID), 0)
	require.NoError(t, err)
	got := make([]int, len(events))
	for i, ev := range events {
		var evt struct {
			Data struct {
				N int `json:"n"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(ev.Event, &evt))
		got[i] = evt.Data.N
	}
	if len(want) == 0 {
		want = []int{}
	}
	require.Equal(t, want, got)
}

func TestLoopSubscribe(t *testing.T) {
	h := newLoopHarness(t)
	h.withLoopCleanup(t)
	loopID := h.subscribeOrders(t)

	require.Equal(t, []string{testInbox}, h.subscriptionNames(t, loopID))

	// the pause belongs to the instance, so the cleanup of the loop id
	// deletes it.
	orders := h.ordersSubscription(t, loopID)
	pause, err := h.pauseOf(orders)
	require.NoError(t, err)
	require.Equal(t, loopID, pause.Identifier.RunID)
	require.Equal(t, h.req.Function.ID, pause.Identifier.FunctionID)
	require.Equal(t, testInboxEvent, *pause.Event)
	require.Equal(t, testInboxIf, *pause.Expression)
	require.Equal(t, &state.PauseSubscribe{
		Inbox:   testInbox,
		LoopKey: "user-1",
	}, pause.Subscribe)

	// subscribing again to the same inbox writes nothing new.
	d := &loopInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				loopReturnOp(t, state.LoopReturn{
					State: json.RawMessage(`{"n":2}`),
					Subscribe: []state.LoopSubscribe{
						{
							ID:    testInbox,
							Event: testInboxEvent,
							If:    testInboxIf,
						},
					},
				}),
			},
		},
	}
	_, resp, err := h.runInbox(t, d, h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	require.Equal(t, []string{testInbox}, h.subscriptionNames(t, loopID))
	require.Equal(t, orders, h.ordersSubscription(t, loopID))

	// an end cleans up the pause and the inbox.
	d = &loopInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				loopReturnOp(t, state.LoopReturn{
					State: json.RawMessage(`{"n":3}`),
					End:   true,
				}),
			},
		},
	}
	_, resp, err = h.runInbox(t, d, h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	_, err = h.pauseOf(orders)
	require.ErrorIs(t, err, state.ErrPauseNotFound)
	require.Empty(t, h.subscriptionNames(t, loopID))
}

func TestLoopInboxRead(t *testing.T) {
	h := newLoopHarness(t)
	h.withLoopCleanup(t)
	loopID := h.subscribeOrders(t)
	first := h.pushOrder(t, loopID, 1)
	h.pushOrder(t, loopID, 2)
	wantMeta := map[string]driver.SDKLoopInbox{
		testInbox: {Count: 2},
	}

	// the first request runs a step.  an event that arrives before the
	// second request is not in the second request's watermark, so both
	// requests see the same count without copying event payloads into run
	// state.
	d := &loopInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				{
					ID:   "count",
					Op:   enums.OpcodeStepRun,
					Name: "count",
					Data: json.RawMessage(`{"data":10}`),
				},
			},
			{
				loopReturnOp(t, state.LoopReturn{
					State: json.RawMessage(`{"n":2}`),
					Read: map[string][]ulid.ULID{
						testInbox: {
							first.ID,
						},
					},
				}),
			},
		},
	}
	id, resp, err := h.runInbox(t, d, h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)

	// InboxStore holds the per-run watermark snapshot (not run state actions/stack).
	tenant := h.loopID("user-1").Tenant
	inStat, err := h.e.loopInbox.Stat(h.ctx, loops.Inbox{
		Tenant: tenant,
		LoopID: loopID,
		Name:   testInbox,
	})
	require.NoError(t, err)
	savedSnap, err := h.e.loopInbox.LoadSnapshot(h.ctx, tenant, id.RunID)
	require.NoError(t, err)
	require.Equal(t, loops.InboxSnapshot{
		LoopID: loopID,
		Inboxes: map[string]loops.InboxWatermark{
			testInbox: {
				Count:  2,
				MaxSeq: inStat.LastSeq,
			},
		},
	}, savedSnap)

	h.pushOrder(t, loopID, 3)
	resp, err = h.executeEdge(t, id)
	require.NoError(t, err)
	require.Nil(t, resp.Err)

	require.Len(t, d.inboxes, 2)
	require.Equal(t, wantMeta, d.inboxes[0])
	require.Equal(t, wantMeta, d.inboxes[1])
	h.requireRunGone(t, id)

	// the LoopReturn handler deletes the snapshot of a run that completes.
	_, err = h.e.loopInbox.LoadSnapshot(h.ctx, tenant, id.RunID)
	require.ErrorIs(t, err, loops.ErrSnapshotNotFound)

	// the commit removed the one event the run read.
	h.requireOrders(t, loopID, 2, 3)
	snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(2), snap.Counter)

	// a second commit of the same run removes the same ids again.  the
	// events that arrived since stay.
	require.NoError(t, h.e.removeLoopInboxReads(h.ctx, h.loopID("user-1").Tenant, loopID, map[string][]ulid.ULID{
		testInbox: {
			first.ID,
		},
	}))
	h.requireOrders(t, loopID, 2, 3)
}

func TestLoopInboxArrival(t *testing.T) {
	h := newLoopHarness(t)
	h.withLoopCleanup(t)
	loopID := h.subscribeOrders(t)
	orders := h.ordersSubscription(t, loopID)
	pause, err := h.pauseOf(orders)
	require.NoError(t, err)

	evt := event.NewBaseTrackedEvent(event.Event{
		Name: testInboxEvent,
		Data: map[string]any{
			"n": 2,
		},
		Timestamp: time.Now().UnixMilli(),
	}, nil)
	arrive := func() {
		ctx, arrivals := withInboxArrivals(h.ctx)
		res := execution.HandlePauseResult{}
		require.NoError(t, h.e.handlePause(ctx, evt, evt.GetInternalID(), pause, &res, logger.VoidLogger()))
		require.NoError(t, h.e.saveInboxMessages(ctx, evt, arrivals))
	}

	// the event goes into the inbox, and an item that starts a run to read
	// it is enqueued.  the pause stays.
	arrive()
	h.requireOrders(t, loopID, 2)
	_, err = h.pauseOf(orders)
	require.NoError(t, err)

	jobID := fmt.Sprintf("inbox:%s:%s", loopID, testInbox)
	item, err := h.shard.LoadQueueItem(h.ctx, queue.HashID(h.ctx, jobID))
	require.NoError(t, err)
	require.Equal(t, queue.KindLoopInbox, item.Data.Kind)
	require.Equal(t, queue.PayloadLoop{
		Key:    "user-1",
		Kind:   loops.InputSubscription,
		ID:     testInbox,
		LoopID: loopID,
	}, item.Data.Payload)

	// the same event again adds no event, and the item with the same job id
	// is kept.
	arrive()
	h.requireOrders(t, loopID, 2)
	again, err := h.shard.LoadQueueItem(h.ctx, queue.HashID(h.ctx, jobID))
	require.NoError(t, err)
	require.Equal(t, item.AtMS, again.AtMS)

	// a full inbox drops the event and does not fail the arrival.
	for n := 1; n < consts.MaxLoopInboxEvents; n++ {
		h.pushOrder(t, loopID, 100+n)
	}
	other := event.NewBaseTrackedEvent(event.Event{
		Name: testInboxEvent,
		Data: map[string]any{
			"n": 3,
		},
	}, nil)
	ctx, arrivals := withInboxArrivals(h.ctx)
	res := execution.HandlePauseResult{}
	require.NoError(t, h.e.handlePause(ctx, other, other.GetInternalID(), pause, &res, logger.VoidLogger()))
	require.NoError(t, h.e.saveInboxMessages(ctx, other, arrivals))
	events, err := h.e.loopInbox.Peek(h.ctx, h.ordersInbox(loopID), 0)
	require.NoError(t, err)
	require.Len(t, events, consts.MaxLoopInboxEvents)
}

func TestLoopSubscriptionLimit(t *testing.T) {
	h := newLoopHarness(t)
	h.withLoopCleanup(t)
	loopID := h.subscribeOrders(t)

	// subscribe returns a run that subscribes to n new inboxes and to the
	// test inbox again.
	subscribe := func(n int) *loopInboxDriver {
		subs := []state.LoopSubscribe{
			{
				ID:    testInbox,
				Event: testInboxEvent,
				If:    testInboxIf,
			},
		}
		for i := range n {
			subs = append(subs, state.LoopSubscribe{
				ID:    fmt.Sprintf("extra-%d", i),
				Event: "app/extra",
			})
		}
		return &loopInboxDriver{
			calls: [][]*state.GeneratorOpcode{
				{
					loopReturnOp(t, state.LoopReturn{
						State:     json.RawMessage(`{"n":2}`),
						Subscribe: subs,
					}),
				},
			},
		}
	}
	names := func() []string {
		return h.subscriptionNames(t, loopID)
	}

	// one inbox and the limit of new ones are past the limit.  the run fails
	// and nothing is written.
	id, resp, err := h.runInbox(t, subscribe(consts.MaxLoopSubscriptions), h.tick(t))
	h.requireLoopFailed(t, id, resp, err, fmt.Sprintf("loop subscribes to %d inboxes, the limit is %d", consts.MaxLoopSubscriptions+1, consts.MaxLoopSubscriptions))
	require.Equal(t, []string{testInbox}, names())
	snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(1), snap.Counter)

	// the inbox that exists counts once, so one less than the limit of new
	// ones reaches the limit.
	_, resp, err = h.runInbox(t, subscribe(consts.MaxLoopSubscriptions-1), h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	require.Len(t, names(), consts.MaxLoopSubscriptions)
}

func TestLoopUnsubscribe(t *testing.T) {
	h := newLoopHarness(t)
	h.withLoopCleanup(t)
	loopID := h.subscribeOrders(t)
	first := h.pushOrder(t, loopID, 1)
	h.pushOrder(t, loopID, 2)

	// unsubscribe returns a run that reads ids and ends the test inbox.
	unsubscribe := func(read ...ulid.ULID) *loopInboxDriver {
		ret := state.LoopReturn{
			State: json.RawMessage(`{"n":2}`),
			Unsubscribe: []string{
				testInbox,
			},
		}
		if len(read) > 0 {
			ret.Read = map[string][]ulid.ULID{
				testInbox: read,
			}
		}
		return &loopInboxDriver{
			calls: [][]*state.GeneratorOpcode{
				{
					loopReturnOp(t, ret),
				},
			},
		}
	}

	// a run that reads one event and ends the inbox commits.  the pause,
	// the inbox with its other event, and the index entry are gone.
	orders := h.ordersSubscription(t, loopID)
	_, resp, err := h.runInbox(t, unsubscribe(first.ID), h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	_, err = h.pauseOf(orders)
	require.ErrorIs(t, err, state.ErrPauseNotFound)
	h.requireOrders(t, loopID)
	require.Empty(t, h.subscriptionNames(t, loopID))
	snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(2), snap.Counter)

	// ending an inbox that is gone does nothing.
	_, resp, err = h.runInbox(t, unsubscribe(), h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	snap, err = h.store.Load(h.ctx, h.loopID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(3), snap.Counter)
}

func TestLoopUnsubscribeFreesLimit(t *testing.T) {
	h := newLoopHarness(t)
	h.withLoopCleanup(t)
	loopID := h.subscribeOrders(t)

	subs := []state.LoopSubscribe{}
	for i := range consts.MaxLoopSubscriptions - 1 {
		subs = append(subs, state.LoopSubscribe{
			ID:    fmt.Sprintf("extra-%d", i),
			Event: "app/extra",
		})
	}
	run := func(ret state.LoopReturn) {
		t.Helper()
		_, resp, err := h.runInbox(t, &loopInboxDriver{
			calls: [][]*state.GeneratorOpcode{
				{
					loopReturnOp(t, ret),
				},
			},
		}, h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)
	}
	run(state.LoopReturn{
		State:     json.RawMessage(`{"n":2}`),
		Subscribe: subs,
	})
	require.Len(t, h.subscriptionNames(t, loopID), consts.MaxLoopSubscriptions)

	// a new inbox and an end of the test inbox in one return stay at the
	// limit.
	run(state.LoopReturn{
		State: json.RawMessage(`{"n":3}`),
		Subscribe: []state.LoopSubscribe{
			{
				ID:    "replacement",
				Event: "app/extra",
			},
		},
		Unsubscribe: []string{
			testInbox,
		},
	})
	names := h.subscriptionNames(t, loopID)
	require.Len(t, names, consts.MaxLoopSubscriptions)
	require.NotContains(t, names, testInbox)
	require.Contains(t, names, "replacement")

	// unsubscribing and re-subscribing the same name plus a new one exceeds
	// the limit because unsubscribes run before subscribes.
	id, resp, err := h.runInbox(t, &loopInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				loopReturnOp(t, state.LoopReturn{
					State: json.RawMessage(`{"n":4}`),
					Unsubscribe: []string{
						"replacement",
					},
					Subscribe: []state.LoopSubscribe{
						{
							ID:    "replacement",
							Event: "app/extra.v2",
						},
						{
							ID:    "over-limit",
							Event: "app/extra",
						},
					},
				}),
			},
		},
	}, h.tick(t))
	h.requireLoopFailed(t, id, resp, err, fmt.Sprintf("loop subscribes to %d inboxes, the limit is %d", consts.MaxLoopSubscriptions+1, consts.MaxLoopSubscriptions))
}

func TestLoopSubscribeReplace(t *testing.T) {
	h := newLoopHarness(t)
	h.withLoopCleanup(t)
	loopID := h.subscribeOrders(t)
	h.pushOrder(t, loopID, 1)
	orders := h.ordersSubscription(t, loopID)

	// subscribing to the same id with a different event and expression replaces
	// the old pause, inbox, and index entry.
	next := loops.Subscription{
		Name:  testInbox,
		Event: "app/order.updated",
		If:    "async.data.status == 'paid'",
	}
	_, resp, err := h.runInbox(t, &loopInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				loopReturnOp(t, state.LoopReturn{
					State: json.RawMessage(`{"n":2}`),
					Subscribe: []state.LoopSubscribe{
						{
							ID:    next.Name,
							Event: next.Event,
							If:    next.If,
						},
					},
				}),
			},
		},
	}, h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)

	_, err = h.pauseOf(orders)
	require.ErrorIs(t, err, state.ErrPauseNotFound)
	h.requireOrders(t, loopID)

	next.PauseID = h.ordersSubscription(t, loopID).PauseID
	pause, err := h.pauseOf(next)
	require.NoError(t, err)
	require.Equal(t, next.Event, *pause.Event)
	require.Equal(t, next.If, *pause.Expression)

	subs, err := h.e.loopInbox.Subscriptions(h.ctx, h.loopID("user-1").Tenant, loopID)
	require.NoError(t, err)
	require.Equal(t, []loops.Subscription{next}, subs)

	// unsubscribing and subscribing to the same id in one return applies the
	// unsubscribe first and leaves the new subscription active.
	third := loops.Subscription{
		Name:  testInbox,
		Event: "app/order.shipped",
	}
	_, resp, err = h.runInbox(t, &loopInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				loopReturnOp(t, state.LoopReturn{
					State: json.RawMessage(`{"n":3}`),
					Unsubscribe: []string{
						testInbox,
					},
					Subscribe: []state.LoopSubscribe{
						{
							ID:    third.Name,
							Event: third.Event,
						},
					},
				}),
			},
		},
	}, h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)

	_, err = h.pauseOf(next)
	require.ErrorIs(t, err, state.ErrPauseNotFound)
	third.PauseID = h.ordersSubscription(t, loopID).PauseID
	pause, err = h.pauseOf(third)
	require.NoError(t, err)
	require.Equal(t, third.Event, *pause.Event)
	require.Nil(t, pause.Expression)

	subs, err = h.e.loopInbox.Subscriptions(h.ctx, h.loopID("user-1").Tenant, loopID)
	require.NoError(t, err)
	require.Equal(t, []loops.Subscription{third}, subs)

	// unsubscribing deletes the replacement pause cleanly.
	_, resp, err = h.runInbox(t, &loopInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				loopReturnOp(t, state.LoopReturn{
					State: json.RawMessage(`{"n":4}`),
					Unsubscribe: []string{
						testInbox,
					},
				}),
			},
		},
	}, h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)

	_, err = h.pauseOf(third)
	require.ErrorIs(t, err, state.ErrPauseNotFound)
	require.Empty(t, h.subscriptionNames(t, loopID))
}

// TestLoopResubscribeNewPauseID checks that a subscribe in a later run writes
// its pause with a new id, even with the same event and expression.  the pause
// store keeps a deleted id for a while, and a pause written again with that id
// cannot be deleted later.
func TestLoopResubscribeNewPauseID(t *testing.T) {
	h := newLoopHarness(t)
	h.withLoopCleanup(t)
	loopID := h.subscribeOrders(t)
	first := h.ordersSubscription(t, loopID)

	run := func(ret state.LoopReturn) {
		t.Helper()
		_, resp, err := h.runInbox(t, &loopInboxDriver{
			calls: [][]*state.GeneratorOpcode{
				{
					loopReturnOp(t, ret),
				},
			},
		}, h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)
	}
	run(state.LoopReturn{
		State: json.RawMessage(`{"n":2}`),
		Unsubscribe: []string{
			testInbox,
		},
	})
	_, err := h.pauseOf(first)
	require.ErrorIs(t, err, state.ErrPauseNotFound)

	run(state.LoopReturn{
		State: json.RawMessage(`{"n":3}`),
		Subscribe: []state.LoopSubscribe{
			{
				ID:    testInbox,
				Event: testInboxEvent,
				If:    testInboxIf,
			},
		},
	})
	again := h.ordersSubscription(t, loopID)
	require.NotEqual(t, first.PauseID, again.PauseID)
	pause, err := h.pauseOf(again)
	require.NoError(t, err)
	require.Equal(t, testInboxIf, *pause.Expression)
	_, err = h.pauseOf(first)
	require.ErrorIs(t, err, state.ErrPauseNotFound)
}

// TestLoopInboxSnapshotDeletedOnFailure checks that a loop run that fails
// deletes its inbox snapshot when it finishes.
func TestLoopInboxSnapshotDeletedOnFailure(t *testing.T) {
	h := newLoopHarness(t)
	h.withLoopCleanup(t)
	loopID := h.subscribeOrders(t)
	h.pushOrder(t, loopID, 1)

	// the run saves a snapshot on its request, then fails, since a
	// subscription without an event is invalid.
	d := &loopInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				loopReturnOp(t, state.LoopReturn{
					State: json.RawMessage(`{"n":2}`),
					Subscribe: []state.LoopSubscribe{
						{
							ID: "no-event",
						},
					},
				}),
			},
		},
	}
	id, resp, err := h.runInbox(t, d, h.tick(t))
	h.requireLoopFailed(t, id, resp, err, "has no event")
	require.Equal(t, map[string]driver.SDKLoopInbox{
		testInbox: {
			Count: 1,
		},
	}, d.inboxes[0])

	_, err = h.e.loopInbox.LoadSnapshot(h.ctx, h.loopID("user-1").Tenant, id.RunID)
	require.ErrorIs(t, err, loops.ErrSnapshotNotFound)
}

type instrumentedInboxKV struct {
	kv.Store
	kv.ListStore
}

// TestLoopReturnSingleSubReadAndBlindCAS verifies end-to-end KV operation
// counts during loop runs:
//   - Touch uses Extend (0 Get, 0 Set on loops).
//   - Happy-path Commit and End use blind CAS (no extra Get on loops).
//   - loopInboxMeta uses Stat instead of Peek on loop_inbox.
//   - LoopReturn with both Subscribe and Unsubscribe reads loop_subs at most once.
func TestLoopReturnSingleSubReadAndBlindCAS(t *testing.T) {
	h := newLoopHarness(t)
	h.withLoopCleanup(t)
	loopID := h.subscribeOrders(t)
	h.pushOrder(t, loopID, 1)

	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{h.mr.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(rc.Close)

	type opKey struct {
		ns string
		op kv.Op
	}
	counts := map[opKey]int{}
	hook := kv.HookFunc(func(_ context.Context, op kv.Operation) {
		counts[opKey{ns: op.Namespace, op: op.Op}]++
	})
	rawKV := kvredis.New(rc, "")
	h.e.loops = loops.NewStore(kv.Instrument(rawKV, hook))
	h.store = h.e.loops
	h.e.loopInbox = loops.NewInboxStore(instrumentedInboxKV{
		Store:     kv.Instrument(rawKV, hook),
		ListStore: kv.InstrumentList(rawKV, hook),
	})

	// Run 1: tick run that both unsubscribes and subscribes (including
	// re-subscribing the unsubscribed inbox name).
	tick := h.tick(t)
	req, id := h.request(tick)
	_, _, err = h.e.Schedule(h.ctx, req)
	require.NoError(t, err)

	clear(counts)
	d := &loopInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				loopReturnOp(t, state.LoopReturn{
					State:       json.RawMessage(`{"n":2}`),
					Unsubscribe: []string{testInbox},
					Subscribe: []state.LoopSubscribe{
						{
							ID:    testInbox,
							Event: testInboxEvent,
							If:    testInboxIf,
						},
						{
							ID:    "shipments",
							Event: "app/shipment.created",
						},
					},
				}),
			},
		},
	}
	h.e.driverv1 = map[string]driver.DriverV1{d.Name(): d}
	resp, err := h.execute(t, id)
	require.NoError(t, err)
	require.Nil(t, resp.Err)

	// Loop record: 1 Get in loopRequest, 1 Extend in Touch, 1 Set in blind Commit.
	require.Equal(t, 1, counts[opKey{ns: loops.Namespace, op: kv.OpGet}])
	require.Equal(t, 1, counts[opKey{ns: loops.Namespace, op: kv.OpExtend}])
	require.Equal(t, 1, counts[opKey{ns: loops.Namespace, op: kv.OpSet}])

	// Inbox metadata: 1 Stat, 0 Peek on loop_inbox.
	require.Equal(t, 1, counts[opKey{ns: loops.InboxNamespace, op: kv.OpStat}])
	require.Equal(t, 0, counts[opKey{ns: loops.InboxNamespace, op: kv.OpPeek}])

	// Subscriptions: 1 read in loopInboxMeta + 1 single read in LoopReturn
	// (despite having checkLoopSubscriptionCount, Unsubscribe, and Subscribe).
	require.Equal(t, 2, counts[opKey{ns: loops.SubscriptionNamespace, op: kv.OpPeek}])
	require.Equal(t, []string{testInbox, "shipments"}, h.subscriptionNames(t, loopID))

	// Run 2: End the loop; verify 1 Get in loopRequest, 1 Extend in Touch,
	// and 1 blind Delete in End (0 extra Gets).
	tick2 := h.tick(t)
	req2, id2 := h.request(tick2)
	_, _, err = h.e.Schedule(h.ctx, req2)
	require.NoError(t, err)

	clear(counts)
	d2 := &loopInboxDriver{
		calls: [][]*state.GeneratorOpcode{
			{
				loopReturnOp(t, state.LoopReturn{
					State: json.RawMessage(`{"done":true}`),
					End:   true,
				}),
			},
		},
	}
	h.e.driverv1 = map[string]driver.DriverV1{d2.Name(): d2}
	resp2, err := h.execute(t, id2)
	require.NoError(t, err)
	require.Nil(t, resp2.Err)

	require.Equal(t, 1, counts[opKey{ns: loops.Namespace, op: kv.OpGet}])
	require.Equal(t, 1, counts[opKey{ns: loops.Namespace, op: kv.OpExtend}])
	require.Equal(t, 0, counts[opKey{ns: loops.Namespace, op: kv.OpSet}])
	require.Equal(t, 1, counts[opKey{ns: loops.Namespace, op: kv.OpDelete}])
}
