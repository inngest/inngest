package executor

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/config"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/objects"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/pubsub"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// objectInputData answers the function lookup the object input handler makes.
type objectInputData struct {
	cqrs.Manager
	fn *cqrs.Function
}

func (d objectInputData) GetFunctionByInternalUUID(context.Context, uuid.UUID) (*cqrs.Function, error) {
	return d.fn, nil
}

// objectInputExecutor records every schedule request the handler makes and
// passes it on to the real executor.
type objectInputExecutor struct {
	execution.Executor
	reqs []execution.ScheduleRequest
	mds  []*sv2.Metadata
}

func (e *objectInputExecutor) Schedule(ctx context.Context, req execution.ScheduleRequest) (*ulid.ULID, *sv2.Metadata, error) {
	e.reqs = append(e.reqs, req)
	runID, md, err := e.Executor.Schedule(ctx, req)
	e.mds = append(e.mds, md)
	return runID, md, err
}

type objectInputPublisher struct {
	mu   sync.Mutex
	msgs []pubsub.Message
	err  error
}

func (p *objectInputPublisher) Publish(_ context.Context, _ string, m pubsub.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.msgs = append(p.msgs, m)
	return p.err
}

func (p *objectInputPublisher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.msgs)
}

type objectInputTopic struct{}

func (objectInputTopic) Backend() string                        { return "test" }
func (objectInputTopic) TopicURL(string, config.URLType) string { return "" }
func (objectInputTopic) TopicName() string                      { return "events" }

// objectService builds the executor service around the harness executor.
func (h *objectHarness) objectService(t *testing.T, fn inngest.Function) (*Service, *objectInputExecutor, *objectInputPublisher) {
	t.Helper()
	conf, err := json.Marshal(fn)
	require.NoError(t, err)
	exec := &objectInputExecutor{Executor: h.e}
	pub := &objectInputPublisher{}
	s := &Service{
		exec:      exec,
		publisher: pub,
		log:       logger.VoidLogger(),
		data: objectInputData{
			fn: &cqrs.Function{
				ID:     fn.ID,
				EnvID:  h.req.WorkspaceID,
				AppID:  h.req.AppID,
				Slug:   fn.Slug,
				Name:   fn.Name,
				Config: conf,
			},
		},
	}
	s.config.EventStream.Service.Set(objectInputTopic{})
	return s, exec, pub
}

// timerItem enqueues one tick or wake item for the record the harness key
// has now and loads it back the way the queue hands it to the service.
func (h *objectHarness) timerItem(t *testing.T, kind string, input string, inputID string) queue.Item {
	t.Helper()
	return h.timerItemOf(t, h.instanceObjectID(t), kind, input, inputID)
}

// timerItemOf enqueues one tick or wake item that names the record with
// objectID, and loads it back the way the queue hands it to the service.
func (h *objectHarness) timerItemOf(t *testing.T, objectID ulid.ULID, kind string, input string, inputID string) queue.Item {
	t.Helper()
	id := h.objectID("user-1")
	jobID := objectTimerJobID(objectID, input, inputID)
	md := sv2.Metadata{
		ID: sv2.ID{
			RunID:      ulid.Make(),
			FunctionID: h.req.Function.ID,
			Tenant: sv2.Tenant{
				AccountID: h.req.AccountID,
				EnvID:     h.req.WorkspaceID,
				AppID:     h.req.AppID,
			},
		},
	}
	item := objectTimerItem(md, id, objectID, jobID, kind, input, inputID)
	require.NoError(t, h.q.Enqueue(h.ctx, item, time.Now(), queue.EnqueueOpts{}))
	loaded, err := h.shard.LoadQueueItem(h.ctx, queue.HashID(h.ctx, jobID))
	require.NoError(t, err)
	item = loaded.Data
	item.At = time.UnixMilli(loaded.AtMS)
	return item
}

// objectInputProcessor hands each item to the service's run function the way
// the queue does.
type objectInputProcessor struct {
	queue.QueueProcessor
	items []queue.Item
}

func (p objectInputProcessor) Run(ctx context.Context, f queue.RunFunc) error {
	for _, item := range p.items {
		if _, err := f(ctx, queue.RunInfo{}, item); err != nil {
			return err
		}
	}
	return nil
}

// objectInputFailingExecutor fails every schedule request with err.
type objectInputFailingExecutor struct {
	execution.Executor
	err error
}

func (e objectInputFailingExecutor) Schedule(context.Context, execution.ScheduleRequest) (*ulid.ULID, *sv2.Metadata, error) {
	return nil, nil, e.err
}

// requireObjectTickRequeued checks that err makes the queue run item again
// one tick interval after start, on any attempt, without a new attempt
// counted.
func requireObjectTickRequeued(t *testing.T, err error, item queue.Item, start time.Time, tick time.Duration) {
	t.Helper()
	require.True(t, queue.ShouldRetry(err, item.Attempt, item.GetMaxAttempts()))
	require.True(t, queue.IsAlwaysRetryable(err))
	at := queue.AsRetryAtError(err)
	require.NotNil(t, at)
	require.NotNil(t, at.NextRetryAt())
	require.WithinDuration(t, start.Add(tick), *at.NextRetryAt(), 5*time.Second)
}

func TestHandleObjectInput(t *testing.T) {
	t.Run("tick starts a run with the tick event", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		objectID := h.instanceObjectID(t)
		s, exec, pub := h.objectService(t, h.req.Function)

		item := h.timerItem(t, queue.KindObjectTick, objects.InputTick, "")
		payload := item.Payload.(queue.PayloadObject)
		require.Equal(t, "user-1", payload.Key)
		require.Equal(t, objects.InputTick, payload.Kind)
		require.Equal(t, objectID, payload.ObjectID)
		require.NoError(t, s.handleObjectInput(h.ctx, item))

		require.Len(t, exec.reqs, 1)
		req := exec.reqs[0]
		require.Equal(t, h.req.AccountID, req.AccountID)
		require.Equal(t, h.req.WorkspaceID, req.WorkspaceID)
		require.Equal(t, h.req.AppID, req.AppID)
		require.Equal(t, h.req.Function.ID, req.Function.ID)
		require.Len(t, req.Events, 1)
		evt := req.Events[0].GetEvent()
		require.Equal(t, objects.EventTick, evt.Name)
		require.Equal(t, map[string]any{
			"key":     "user-1",
			"object_id": objectID.String(),
		}, evt.Data)
		require.NotEmpty(t, evt.ID)

		require.NotNil(t, exec.mds[0])
		md, err := h.e.smv2.LoadMetadata(h.ctx, exec.mds[0].ID)
		require.NoError(t, err)
		h.requireStartSemaphore(t, md.ID, "user-1")
		evts, err := h.e.smv2.LoadEvents(h.ctx, md.ID)
		require.NoError(t, err)
		require.Len(t, evts, 1)
		stored := event.Event{}
		require.NoError(t, json.Unmarshal(evts[0], &stored))
		require.Equal(t, objects.EventTick, stored.Name)

		require.Eventually(t, func() bool { return pub.count() == 1 }, 2*time.Second, 10*time.Millisecond)
		require.Equal(t, event.EventReceivedName, pub.msgs[0].Name)
		require.Contains(t, pub.msgs[0].Data, objects.EventTick)
	})

	t.Run("wake starts a run with the wake event", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		s, exec, _ := h.objectService(t, h.req.Function)

		item := h.timerItem(t, queue.KindObjectWake, objects.InputWake, "w1")
		require.NoError(t, s.handleObjectInput(h.ctx, item))

		require.Len(t, exec.reqs, 1)
		evt := exec.reqs[0].Events[0].GetEvent()
		require.Equal(t, objects.EventWake, evt.Name)
		require.Equal(t, map[string]any{
			"key":     "user-1",
			"id":      "w1",
			"object_id": h.instanceObjectID(t).String(),
		}, evt.Data)
		require.NotNil(t, exec.mds[0])
		_, err := h.e.smv2.LoadMetadata(h.ctx, exec.mds[0].ID)
		require.NoError(t, err)
	})

	t.Run("inbox item starts a run with the inbox event", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		s, exec, _ := h.objectService(t, h.req.Function)

		item := h.timerItem(t, queue.KindObjectInbox, objects.InputSubscription, "orders")
		require.NoError(t, s.handleObjectInput(h.ctx, item))

		require.Len(t, exec.reqs, 1)
		require.Equal(t, h.req.AppID, exec.reqs[0].AppID)
		evt := exec.reqs[0].Events[0].GetEvent()
		require.Equal(t, objects.EventInbox, evt.Name)
		require.Equal(t, map[string]any{
			"key":     "user-1",
			"id":      "orders",
			"object_id": h.instanceObjectID(t).String(),
		}, evt.Data)
		require.NotNil(t, exec.mds[0])
		_, err := h.e.smv2.LoadMetadata(h.ctx, exec.mds[0].ID)
		require.NoError(t, err)
	})

	t.Run("tick for an ended instance schedules nothing", func(t *testing.T) {
		h := newObjectHarness(t)
		s, exec, pub := h.objectService(t, h.req.Function)

		item := h.timerItemOf(t, ulid.Make(), queue.KindObjectTick, objects.InputTick, "")
		require.NoError(t, s.handleObjectInput(h.ctx, item))

		require.Len(t, exec.reqs, 1)
		require.Nil(t, exec.mds[0])
		_, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.ErrorIs(t, err, objects.ErrNotFound)
		require.Equal(t, 0, pub.count())
	})

	// the key ends and a later trigger opens a new instance before the
	// timers of the ended instance run.  the old items start no run and the
	// new record does not change.  an item of the new instance with the
	// same wake id is a second queue item and starts a run.
	for _, tt := range []struct {
		name    string
		kind    string
		input   string
		inputID string
	}{
		{
			name:  "tick of an ended instance does not reach a reopened instance",
			kind:  queue.KindObjectTick,
			input: objects.InputTick,
		},
		{
			name:    "wake of an ended instance does not reach a reopened instance",
			kind:    queue.KindObjectWake,
			input:   objects.InputWake,
			inputID: "w1",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newObjectHarness(t)
			h.openAndCommit(t)
			s, exec, pub := h.objectService(t, h.req.Function)

			old := h.timerItem(t, tt.kind, tt.input, tt.inputID)
			snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
			require.NoError(t, err)
			require.NoError(t, h.store.End(h.ctx, snap))
			reopened, err := h.store.Open(h.ctx, h.objectID("user-1"))
			require.NoError(t, err)

			require.NoError(t, s.handleObjectInput(h.ctx, old))
			require.Len(t, exec.reqs, 1)
			require.Nil(t, exec.mds[0])
			require.Equal(t, 0, pub.count())
			fresh, err := h.store.Load(h.ctx, h.objectID("user-1"))
			require.NoError(t, err)
			require.Equal(t, reopened.ObjectID, fresh.ObjectID)
			require.Equal(t, int64(0), fresh.Counter)

			// the queue rejects a second item with the job id of a pending
			// one, so this enqueue shows the two instances have two items.
			item := h.timerItem(t, tt.kind, tt.input, tt.inputID)
			require.NotEqual(t, *old.JobID, *item.JobID)
			require.NoError(t, s.handleObjectInput(h.ctx, item))
			require.Len(t, exec.reqs, 2)
			require.NotNil(t, exec.mds[1])
			evts, err := h.e.smv2.LoadEvents(h.ctx, exec.mds[1].ID)
			require.NoError(t, err)
			in, err := objectInput(h.ctx, h.req.Function, evts)
			require.NoError(t, err)
			require.Equal(t, objects.Input{
				Kind:   tt.input,
				Key:    "user-1",
				ID:     tt.inputID,
				ObjectID: reopened.ObjectID,
			}, in)
			require.Eventually(t, func() bool { return pub.count() == 1 }, 2*time.Second, 10*time.Millisecond)
		})
	}

	t.Run("an item without an object id schedules nothing", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		s, exec, pub := h.objectService(t, h.req.Function)

		// the item is decoded from JSON whose payload has no object_id field.
		item := queue.Item{}
		require.NoError(t, json.Unmarshal([]byte(`{"kind":"object-wake","payload":{"key":"user-1","kind":"wake","id":"w1"}}`), &item))
		require.Equal(t, queue.PayloadObject{
			Key:  "user-1",
			Kind: objects.InputWake,
			ID:   "w1",
		}, item.Payload)
		item.WorkspaceID = h.req.WorkspaceID
		item.Identifier = state.Identifier{
			AccountID:   h.req.AccountID,
			WorkspaceID: h.req.WorkspaceID,
			AppID:       h.req.AppID,
			WorkflowID:  h.req.Function.ID,
		}
		require.NoError(t, s.handleObjectInput(h.ctx, item))
		require.Len(t, exec.reqs, 1)
		require.Nil(t, exec.mds[0])
		require.Equal(t, 0, pub.count())
	})

	t.Run("a publish error does not fail the item", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		s, exec, pub := h.objectService(t, h.req.Function)
		pub.err = errors.New("publish failed")

		item := h.timerItem(t, queue.KindObjectTick, objects.InputTick, "")
		require.NoError(t, s.handleObjectInput(h.ctx, item))
		require.Len(t, exec.reqs, 1)
		require.Eventually(t, func() bool { return pub.count() == 1 }, 2*time.Second, 10*time.Millisecond)
	})

	// the queue runs an item twice when a worker stops after the schedule
	// and before the dequeue.  each run of the item starts its own object run,
	// so a tick is never dropped as a duplicate.
	for _, tt := range []struct {
		name    string
		kind    string
		input   string
		inputID string
	}{
		{
			name:  "the same tick item twice starts two runs",
			kind:  queue.KindObjectTick,
			input: objects.InputTick,
		},
		{
			name:    "the same wake item twice starts two runs",
			kind:    queue.KindObjectWake,
			input:   objects.InputWake,
			inputID: "w1",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newObjectHarness(t)
			h.openAndCommit(t)
			s, exec, pub := h.objectService(t, h.req.Function)

			item := h.timerItem(t, tt.kind, tt.input, tt.inputID)
			require.NoError(t, s.handleObjectInput(h.ctx, item))
			require.NoError(t, s.handleObjectInput(h.ctx, item))

			require.Len(t, exec.reqs, 2)
			first := exec.reqs[0].Events[0]
			second := exec.reqs[1].Events[0]
			require.NotEqual(t, first.GetEvent().ID, second.GetEvent().ID)
			require.NotEqual(t, first.GetInternalID(), second.GetInternalID())
			require.Nil(t, exec.reqs[0].IdempotencyKey)
			require.Nil(t, exec.reqs[1].IdempotencyKey)
			require.NotNil(t, exec.mds[0])
			require.NotNil(t, exec.mds[1])
			require.NotEqual(t, exec.mds[0].ID.RunID, exec.mds[1].ID.RunID)
			require.Eventually(t, func() bool { return pub.count() == 2 }, 2*time.Second, 10*time.Millisecond)
		})
	}

	t.Run("the service run object dispatches both kinds", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		s, exec, _ := h.objectService(t, h.req.Function)
		s.queueProcessor = objectInputProcessor{
			items: []queue.Item{
				h.timerItem(t, queue.KindObjectTick, objects.InputTick, ""),
				h.timerItem(t, queue.KindObjectWake, objects.InputWake, "w1"),
			},
		}

		require.NoError(t, s.Run(h.ctx))
		require.Len(t, exec.reqs, 2)
		require.Equal(t, objects.EventTick, exec.reqs[0].Events[0].GetEvent().Name)
		require.Equal(t, objects.EventWake, exec.reqs[1].Events[0].GetEvent().Name)
		require.NotNil(t, exec.mds[0])
		require.NotNil(t, exec.mds[1])
	})

	// the account is over its execution cap, so every schedule is skipped
	// and no run exists to enqueue the next tick.
	t.Run("a skipped tick runs again one tick interval later", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		h.setTick(t, 30*time.Second)
		h.e.accountExecutionCap = capDecision(ExecutionCapLimitDecision{
			Exceeded: true,
			Enforce:  true,
		})
		s, exec, pub := h.objectService(t, h.req.Function)

		item := h.timerItem(t, queue.KindObjectTick, objects.InputTick, "")
		item.Attempt = item.GetMaxAttempts() - 1
		start := time.Now()
		err := s.handleObjectInput(h.ctx, item)
		require.ErrorIs(t, err, ErrFunctionSkipped)
		requireObjectTickRequeued(t, err, item, start, 30*time.Second)

		require.Len(t, exec.reqs, 1)
		require.Nil(t, exec.mds[0])
		require.Equal(t, 0, pub.count())
	})

	t.Run("a skipped wake is dropped", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		h.setTick(t, 30*time.Second)
		h.e.accountExecutionCap = capDecision(ExecutionCapLimitDecision{
			Exceeded: true,
			Enforce:  true,
		})
		s, exec, _ := h.objectService(t, h.req.Function)

		item := h.timerItem(t, queue.KindObjectWake, objects.InputWake, "w1")
		require.NoError(t, s.handleObjectInput(h.ctx, item))
		require.Len(t, exec.reqs, 1)
		require.Nil(t, exec.mds[0])
	})

	t.Run("a skipped tick of a function without a tick is dropped", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		h.e.accountExecutionCap = capDecision(ExecutionCapLimitDecision{
			Exceeded: true,
			Enforce:  true,
		})
		s, _, _ := h.objectService(t, h.req.Function)

		item := h.timerItem(t, queue.KindObjectTick, objects.InputTick, "")
		require.NoError(t, s.handleObjectInput(h.ctx, item))
	})

	// the ended instance is found before the skip, so the item is dropped
	// and does not run again while the skip lasts.
	t.Run("a skipped tick of an ended instance is dropped", func(t *testing.T) {
		h := newObjectHarness(t)
		h.setTick(t, 30*time.Second)
		h.e.accountExecutionCap = capDecision(ExecutionCapLimitDecision{
			Exceeded: true,
			Enforce:  true,
		})
		s, exec, _ := h.objectService(t, h.req.Function)

		item := h.timerItemOf(t, ulid.Make(), queue.KindObjectTick, objects.InputTick, "")
		require.NoError(t, s.handleObjectInput(h.ctx, item))
		require.Len(t, exec.reqs, 1)
	})

	t.Run("a tick that fails to schedule uses its attempts and then runs again one tick interval later", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		h.setTick(t, 30*time.Second)
		s, _, _ := h.objectService(t, h.req.Function)
		cause := errors.New("schedule failed")
		s.exec = objectInputFailingExecutor{
			Executor: h.e,
			err:      cause,
		}

		item := h.timerItem(t, queue.KindObjectTick, objects.InputTick, "")
		err := s.handleObjectInput(h.ctx, item)
		require.ErrorIs(t, err, cause)
		require.False(t, queue.IsAlwaysRetryable(err))
		require.Nil(t, queue.AsRetryAtError(err))
		require.True(t, queue.ShouldRetry(err, item.Attempt, item.GetMaxAttempts()))

		item.Attempt = item.GetMaxAttempts() - 1
		start := time.Now()
		err = s.handleObjectInput(h.ctx, item)
		require.ErrorIs(t, err, cause)
		requireObjectTickRequeued(t, err, item, start, 30*time.Second)
	})

	t.Run("a wake that fails to schedule on its last attempt is not run again", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		h.setTick(t, 30*time.Second)
		s, _, _ := h.objectService(t, h.req.Function)
		cause := errors.New("schedule failed")
		s.exec = objectInputFailingExecutor{
			Executor: h.e,
			err:      cause,
		}

		item := h.timerItem(t, queue.KindObjectWake, objects.InputWake, "w1")
		item.Attempt = item.GetMaxAttempts() - 1
		err := s.handleObjectInput(h.ctx, item)
		require.ErrorIs(t, err, cause)
		require.False(t, queue.ShouldRetry(err, item.Attempt, item.GetMaxAttempts()))
	})

	t.Run("function that is no longer an object drops the item", func(t *testing.T) {
		h := newObjectHarness(t)
		h.openAndCommit(t)
		fn := h.req.Function
		fn.Object = nil
		s, exec, _ := h.objectService(t, fn)

		item := h.timerItem(t, queue.KindObjectTick, objects.InputTick, "")
		require.NoError(t, s.handleObjectInput(h.ctx, item))
		require.Empty(t, exec.reqs)
	})

	t.Run("bad payload never retries", func(t *testing.T) {
		h := newObjectHarness(t)
		s, _, _ := h.objectService(t, h.req.Function)
		err := s.handleObjectInput(h.ctx, queue.Item{
			Kind:       queue.KindObjectTick,
			Identifier: state.Identifier{WorkflowID: h.req.Function.ID},
			Payload:    json.RawMessage(`{}`),
		})
		require.Error(t, err)
		require.False(t, queue.ShouldRetry(err, 0, 3))
	})
}
