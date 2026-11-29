package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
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
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// loopInboxDriver answers request n with calls[n].  it copies the version
// from the request's loop block into a LoopReturn, the way an SDK does, and
// records the inbox step that each request was given.
type loopInboxDriver struct {
	calls [][]*state.GeneratorOpcode
	n     int
	// inboxes has the inbox step of each request, or nil when the request
	// had none.
	inboxes []json.RawMessage
}

func (d *loopInboxDriver) Name() string {
	return "http"
}

func (d *loopInboxDriver) Execute(ctx context.Context, sl sv2.StateLoader, md sv2.Metadata, _ queue.Item, _ inngest.Edge, step inngest.Step, _ int, _ int) (*state.DriverResponse, error) {
	var saved json.RawMessage
	if slices.Contains(md.Stack, loops.InboxStepID) {
		steps, err := sl.LoadSteps(ctx, md.ID)
		if err != nil {
			return nil, err
		}
		saved = steps[loops.InboxStepID]
	}
	d.inboxes = append(d.inboxes, saved)

	ops := d.calls[d.n]
	d.n++
	loop := driver.LoopFromContext(ctx)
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
	require.Equal(t, []json.RawMessage{nil}, d.inboxes)
	return h.instanceLoopID(t)
}

// ordersInbox returns the test inbox of the instance with loopID.
func (h *loopHarness) ordersInbox(loopID ulid.ULID) loops.Inbox {
	return loops.Inbox{
		Tenant: h.loopID("user-1").Tenant,
		LoopID: loopID,
		Name:   testInbox,
	}
}

// ordersPause loads the pause of the test inbox of the instance with loopID.
func (h *loopHarness) ordersPause(loopID ulid.ULID) (*state.Pause, error) {
	pauseID := inngest.DeterministicSha1UUID(loopID.String() + "\x00" + testInbox + "\x00" + testInboxEvent + "\x00" + testInboxIf)
	return h.e.pm.PauseByID(h.ctx, pauses.Index{
		WorkspaceID: h.req.WorkspaceID,
		EventName:   testInboxEvent,
	}, pauseID)
}

// pushOrder pushes one event with data n to the test inbox and returns it as
// the inbox step has it.
func (h *loopHarness) pushOrder(t *testing.T, loopID ulid.ULID, n int) loopInboxEvent {
	t.Helper()
	ev := loopInboxEvent{
		ID:    ulid.Make(),
		Event: json.RawMessage(fmt.Sprintf(`{"name":%q,"data":{"n":%d}}`, testInboxEvent, n)),
	}
	require.NoError(t, h.e.loopInbox.Push(h.ctx, h.ordersInbox(loopID), loops.InboxEvent{
		ID:    ev.ID,
		Event: ev.Event,
	}))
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

	names, err := h.e.loopInbox.Subscriptions(h.ctx, h.loopID("user-1").Tenant, loopID)
	require.NoError(t, err)
	require.Equal(t, []string{testInbox}, names)

	// the pause belongs to the instance, so the cleanup of the loop id
	// deletes it.
	pause, err := h.ordersPause(loopID)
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
	names, err = h.e.loopInbox.Subscriptions(h.ctx, h.loopID("user-1").Tenant, loopID)
	require.NoError(t, err)
	require.Equal(t, []string{testInbox}, names)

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
	_, err = h.ordersPause(loopID)
	require.ErrorIs(t, err, state.ErrPauseNotFound)
	names, err = h.e.loopInbox.Subscriptions(h.ctx, h.loopID("user-1").Tenant, loopID)
	require.NoError(t, err)
	require.Empty(t, names)
}

func TestLoopInboxRead(t *testing.T) {
	h := newLoopHarness(t)
	h.withLoopCleanup(t)
	loopID := h.subscribeOrders(t)
	first := h.pushOrder(t, loopID, 1)
	second := h.pushOrder(t, loopID, 2)
	want, err := json.Marshal(loopInboxesStep{
		Data: map[string][]loopInboxEvent{
			testInbox: {
				first,
				second,
			},
		},
	})
	require.NoError(t, err)

	// the first request runs a step.  an event that arrives before the
	// second request is not in the second request's inbox step, so both
	// requests see the same events.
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
	h.pushOrder(t, loopID, 3)
	resp, err = h.executeEdge(t, id)
	require.NoError(t, err)
	require.Nil(t, resp.Err)

	require.Len(t, d.inboxes, 2)
	require.JSONEq(t, string(want), string(d.inboxes[0]))
	require.JSONEq(t, string(want), string(d.inboxes[1]))
	h.requireRunGone(t, id)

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
	pause, err := h.ordersPause(loopID)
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
	_, err = h.ordersPause(loopID)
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
		names, err := h.e.loopInbox.Subscriptions(h.ctx, h.loopID("user-1").Tenant, loopID)
		require.NoError(t, err)
		return names
	}

	// one inbox and five new ones are past the limit.  the run fails and
	// nothing is written.
	id, resp, err := h.runInbox(t, subscribe(consts.MaxLoopSubscriptions), h.tick(t))
	h.requireLoopFailed(t, id, resp, err, "loop subscribes to 6 inboxes, the limit is 5")
	require.Equal(t, []string{testInbox}, names())
	snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(1), snap.Counter)

	// the inbox that exists counts once, so four new ones reach the limit.
	_, resp, err = h.runInbox(t, subscribe(consts.MaxLoopSubscriptions-1), h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	require.Len(t, names(), consts.MaxLoopSubscriptions)
}
