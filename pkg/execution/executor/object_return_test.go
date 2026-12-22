package executor

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/driver"
	"github.com/inngest/inngest/pkg/execution/objects"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/kv"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// objectReturnDriver answers every request the way an SDK answers an object run.
// ops are sent as a 206.  without ops the response is a plain 200 with
// output.  with echo set, every ObjectReturn carries the version from the
// request's object block, the way an SDK copies it.
type objectReturnDriver struct {
	calls  int
	ops    []*state.GeneratorOpcode
	output any
	echo   bool
	seen   *driver.SDKObjectRequest
}

func (d *objectReturnDriver) Name() string {
	return "http"
}

func (d *objectReturnDriver) Execute(ctx context.Context, _ sv2.StateLoader, _ sv2.Metadata, _ queue.Item, _ inngest.Edge, step inngest.Step, _ int, _ int) (*state.DriverResponse, error) {
	d.calls++
	d.seen = driver.ObjectFromContext(ctx)
	resp := &state.DriverResponse{
		Step:       step,
		StatusCode: 200,
		Output:     d.output,
	}
	if len(d.ops) > 0 {
		resp.StatusCode = 206
		resp.Generator = d.ops
	}
	if d.echo && d.seen != nil {
		for i, op := range resp.Generator {
			if op == nil || op.Op != enums.OpcodeObjectReturn {
				continue
			}
			ret, err := op.ObjectReturn()
			if err != nil {
				return nil, err
			}
			ret.Version = d.seen.Version
			data, err := json.Marshal(ret)
			if err != nil {
				return nil, err
			}
			echoed := *op
			echoed.Data = data
			resp.Generator[i] = &echoed
		}
	}
	return resp, nil
}

// crashingStore wraps the object store and fails the first n commits or ends
// after they land, the way a crash between the store write and finalize
// looks to the executor.
type crashingStore struct {
	objects.Store
	commitFails int
	endFails    int
	// endSkips fails the first n ends before the delete, the way a crash
	// between the saved return and the delete looks.
	endSkips int
}

var errStoreCrashed = errors.New("store crashed after the write")

func (s *crashingStore) Commit(ctx context.Context, c objects.Commit) (objects.Snapshot, error) {
	snap, err := s.Store.Commit(ctx, c)
	if err == nil && s.commitFails > 0 {
		s.commitFails--
		return objects.Snapshot{}, errStoreCrashed
	}
	return snap, err
}

func (s *crashingStore) End(ctx context.Context, snap objects.Snapshot) error {
	if s.endSkips > 0 {
		s.endSkips--
		return errStoreCrashed
	}
	err := s.Store.End(ctx, snap)
	if err == nil && s.endFails > 0 {
		s.endFails--
		return errStoreCrashed
	}
	return err
}

func objectReturnOp(t *testing.T, ret state.ObjectReturn) *state.GeneratorOpcode {
	t.Helper()
	data, err := json.Marshal(ret)
	require.NoError(t, err)
	return &state.GeneratorOpcode{
		ID:   "object-return",
		Op:   enums.OpcodeObjectReturn,
		Data: data,
	}
}

// runObject schedules one input and drives its start item through Execute.
// a nil input schedules the trigger, and the first request of its run
// opens the instance.
func (h *objectHarness) runObject(t *testing.T, d *objectReturnDriver, input *event.Event) (sv2.ID, *state.DriverResponse, error) {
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

// retry drives the run's start item through Execute again as attempt n.
func (h *objectHarness) retry(t *testing.T, id sv2.ID, attempt int) (*state.DriverResponse, error) {
	t.Helper()
	scope := queue.Scope{
		AccountID:  id.Tenant.AccountID,
		EnvID:      id.Tenant.EnvID,
		FunctionID: id.FunctionID,
	}
	items, err := h.q.ItemsByRunID(h.ctx, h.shard, scope, id.RunID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	item := items[0].Data
	item.Attempt = attempt
	edge, err := queue.GetEdge(item)
	require.NoError(t, err)
	return h.e.Execute(h.ctx, item.Identifier, item, edge.Edge)
}

func (h *objectHarness) requireRunGone(t *testing.T, id sv2.ID) {
	t.Helper()
	_, err := h.e.smv2.LoadMetadata(h.ctx, id)
	require.ErrorIs(t, err, state.ErrRunNotFound)
}

// requireObjectFailed asserts the run finished as failed without retry and
// that the run output names msg.
func (h *objectHarness) requireObjectFailed(t *testing.T, id sv2.ID, resp *state.DriverResponse, err error, msg string) {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.NotNil(t, resp.Err)
	require.Equal(t, state.InngestErrObjectInvalid, *resp.Err)
	require.True(t, resp.NoRetry)
	out, ok := resp.Output.(string)
	require.True(t, ok, "output is %T", resp.Output)
	require.Contains(t, out, msg)
	h.requireRunGone(t, id)
	require.Equal(t, event.FnFailedName, h.lastFinished(t, event.FnFailedName).Name)
}

// lastFinished returns the last event Finalize published with the name.
func (h *objectHarness) lastFinished(t *testing.T, name string) event.Event {
	t.Helper()
	for i := len(h.finished) - 1; i >= 0; i-- {
		if h.finished[i].Name == name {
			return h.finished[i]
		}
	}
	require.Failf(t, "no event published", "want %s in %d events", name, len(h.finished))
	return event.Event{}
}

// finishedResult returns the result of the last function finished event as
// JSON.
func (h *objectHarness) finishedResult(t *testing.T) string {
	t.Helper()
	evt := h.lastFinished(t, event.FnFinishedName)
	switch v := evt.Data["result"].(type) {
	case json.RawMessage:
		return string(v)
	case []byte:
		return string(v)
	default:
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return string(b)
	}
}

// objectTTL returns the time left until the expiry of the object record.  it
// also checks that the kv entry of the record in the harness redis stays
// objects.ExpiredTTL past that expiry.
func (h *objectHarness) objectTTL(t *testing.T) time.Duration {
	t.Helper()
	id := h.objectID("user-1")
	iid := id.InstanceID()
	key := kv.Key{
		Tenant:    id.Tenant,
		Namespace: objects.Namespace,
		Key:       hex.EncodeToString(iid[:]),
	}.String()
	require.True(t, h.mr.Exists(key))
	snap, err := h.store.Load(h.ctx, id)
	require.NoError(t, err)
	left := time.Until(snap.ExpiresAt)
	require.InDelta(t, left+objects.ExpiredTTL, h.mr.TTL(key), float64(10*time.Second))
	return left
}

// loadTimer loads the tick item or the wake item of the harness key that
// names the record with objectID.  kind is objects.InputTick or objects.InputWake.
func (h *objectHarness) loadTimer(t *testing.T, kind string, objectID ulid.ULID, wakeID string) (*queue.QueueItem, error) {
	t.Helper()
	jobID := objectTimerJobID(objectID, kind, wakeID)
	return h.shard.LoadQueueItem(h.ctx, queue.HashID(h.ctx, jobID))
}

// loadWake loads the wake item of the record the harness key has now.
func (h *objectHarness) loadWake(t *testing.T, wakeID string) (*queue.QueueItem, error) {
	t.Helper()
	return h.loadTimer(t, objects.InputWake, h.instanceObjectID(t), wakeID)
}

// loadTick loads the tick item of the record the harness key has now.
func (h *objectHarness) loadTick(t *testing.T) (*queue.QueueItem, error) {
	t.Helper()
	return h.loadTimer(t, objects.InputTick, h.instanceObjectID(t), "")
}

// setTick gives the harness function a tick and reloads it.
func (h *objectHarness) setTick(t *testing.T, tick time.Duration) {
	t.Helper()
	h.req.Function.Object.Tick = tick
	fn := h.req.Function
	h.e.fl = singletonRetryFunctionLoader{fn: &fn}
}

func requireWithin(t *testing.T, want time.Time, gotMS int64, tolerance time.Duration) {
	t.Helper()
	got := time.UnixMilli(gotMS)
	require.WithinDuration(t, want, got, tolerance)
}

func TestObjectReturnCommit(t *testing.T) {
	h := newObjectHarness(t)

	// the trigger opens the instance at counter 0 and commits the first
	// state.  the driver copies the version from the request.
	d := &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State:   json.RawMessage(`{"n":1}`),
				Version: 99,
			}),
		},
	}
	id, resp, err := h.runObject(t, d, nil)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Nil(t, resp.Err)
	require.Equal(t, 1, d.calls)
	require.NotNil(t, d.seen)
	require.Equal(t, int64(0), d.seen.Version)

	snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(1), snap.Counter)
	require.JSONEq(t, `{"n":1}`, string(snap.State))
	require.NotNil(t, snap.LastRunID)
	require.Equal(t, id.RunID, *snap.LastRunID)
	// the harness function has no idle_ttl, so the commit uses the default.
	require.InDelta(t, consts.DefaultObjectIdleTTL, h.objectTTL(t), float64(10*time.Second))

	h.requireRunGone(t, id)
	require.JSONEq(t, `{"n":1}`, h.finishedResult(t))

	// the next input sees version 1 and the state carries over.
	d = &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State:   json.RawMessage(`{"n":2}`),
				Version: 99,
			}),
		},
	}
	id, resp, err = h.runObject(t, d, h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	require.Equal(t, int64(1), d.seen.Version)
	require.JSONEq(t, `{"n":1}`, string(d.seen.State))
	require.Equal(t, driver.SDKObjectInput{
		Kind: objects.InputTick,
	}, d.seen.Input)

	snap, err = h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(2), snap.Counter)
	require.JSONEq(t, `{"n":2}`, string(snap.State))
	require.Equal(t, id.RunID, *snap.LastRunID)
	h.requireRunGone(t, id)
	require.JSONEq(t, `{"n":2}`, h.finishedResult(t))
}

func TestObjectReturnMaxState(t *testing.T) {
	h := newObjectHarness(t)
	data, err := json.Marshal(strings.Repeat("x", 4*1024*1024-2))
	require.NoError(t, err)
	op := objectReturnOp(t, state.ObjectReturn{State: data})
	require.NoError(t, op.Validate())
	d := &objectReturnDriver{echo: true, ops: []*state.GeneratorOpcode{op}}
	_, resp, err := h.runObject(t, d, nil)
	require.NoError(t, err)
	require.Nil(t, resp.Err)

	d = &objectReturnDriver{echo: true, ops: []*state.GeneratorOpcode{
		objectReturnOp(t, state.ObjectReturn{State: json.RawMessage(`{}`)}),
	}}
	_, resp, err = h.runObject(t, d, h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	require.Equal(t, data, []byte(d.seen.State))
}

func TestObjectReturnIdleTTL(t *testing.T) {
	h := newObjectHarness(t)
	h.req.Function.Object.IdleTTL = time.Hour
	fn := h.req.Function
	h.e.fl = singletonRetryFunctionLoader{fn: &fn}

	d := &objectReturnDriver{
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State:   json.RawMessage(`{}`),
				Version: 0,
			}),
		},
	}
	_, resp, err := h.runObject(t, d, nil)
	require.NoError(t, err)
	require.Nil(t, resp.Err)

	require.InDelta(t, time.Hour, h.objectTTL(t), float64(10*time.Second))
}

func TestObjectReturnWakeIdleTTL(t *testing.T) {
	// commit returns a driver whose ObjectReturn commits version 0 and wakes
	// after the duration.
	commit := func(after string) *objectReturnDriver {
		return &objectReturnDriver{
			ops: []*state.GeneratorOpcode{
				objectReturnOp(t, state.ObjectReturn{
					State:   json.RawMessage(`{}`),
					Version: 0,
					Wake: &state.ObjectWake{
						ID:    "w1",
						After: after,
					},
				}),
			},
		}
	}
	harness := func(t *testing.T, ttl time.Duration) *objectHarness {
		h := newObjectHarness(t)
		h.req.Function.Object.IdleTTL = ttl
		fn := h.req.Function
		h.e.fl = singletonRetryFunctionLoader{fn: &fn}
		return h
	}

	t.Run("wake past the idle ttl rejected", func(t *testing.T) {
		h := harness(t, time.Hour)
		id, resp, err := h.runObject(t, commit("61m"), nil)
		h.requireObjectFailed(t, id, resp, err, "the limit is the idle_ttl of 1h0m0s")

		_, err = h.loadWake(t, "w1")
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("wake at the idle ttl expires one hour after the wake", func(t *testing.T) {
		h := harness(t, time.Hour)
		_, resp, err := h.runObject(t, commit("1h"), nil)
		require.NoError(t, err)
		require.Nil(t, resp.Err)

		item, err := h.loadWake(t, "w1")
		require.NoError(t, err)
		requireWithin(t, time.Now().Add(time.Hour), item.AtMS, 5*time.Second)

		require.InDelta(t, 2*time.Hour, h.objectTTL(t), float64(10*time.Second))
	})

	t.Run("short wake expires one idle ttl after the commit", func(t *testing.T) {
		h := harness(t, 3*time.Hour)
		_, resp, err := h.runObject(t, commit("30m"), nil)
		require.NoError(t, err)
		require.Nil(t, resp.Err)

		require.InDelta(t, 3*time.Hour, h.objectTTL(t), float64(10*time.Second))
	})
}

func TestObjectReturnVersionMismatch(t *testing.T) {
	h := newObjectHarness(t)
	d := &objectReturnDriver{
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State:   json.RawMessage(`{"n":1}`),
				Version: 7,
			}),
		},
	}
	id, resp, err := h.runObject(t, d, nil)
	h.requireObjectFailed(t, id, resp, err, "object state moved under the run")

	snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(0), snap.Counter)
	require.Nil(t, snap.State)
	require.Nil(t, snap.LastRunID)
}

func TestObjectReturnEnd(t *testing.T) {
	h := newObjectHarness(t)
	h.openAndCommit(t)
	objectID := h.instanceObjectID(t)

	d := &objectReturnDriver{
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State:   json.RawMessage(`{"done":true}`),
				Version: 1,
				End:     true,
				Wake: &state.ObjectWake{
					ID:    "w1",
					After: "30s",
				},
			}),
		},
	}
	id, resp, err := h.runObject(t, d, h.wake(t, "w0"))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	require.Equal(t, "user-1", d.seen.Key)
	require.Equal(t, driver.SDKObjectInput{
		Kind: objects.InputWake,
		ID:   "w0",
	}, d.seen.Input)

	_, err = h.store.Load(h.ctx, h.objectID("user-1"))
	require.ErrorIs(t, err, objects.ErrNotFound)
	h.requireRunGone(t, id)
	require.JSONEq(t, `{"done":true}`, h.finishedResult(t))

	_, err = h.loadTimer(t, objects.InputWake, objectID, "w1")
	require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
}

func TestObjectReturnWake(t *testing.T) {
	h := newObjectHarness(t)

	d := &objectReturnDriver{
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State:   json.RawMessage(`{"n":1}`),
				Version: 0,
				Wake: &state.ObjectWake{
					ID:    "w1",
					After: "30s",
				},
			}),
		},
	}
	id, resp, err := h.runObject(t, d, nil)
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	h.requireRunGone(t, id)

	item, err := h.loadWake(t, "w1")
	require.NoError(t, err)
	requireWithin(t, time.Now().Add(30*time.Second), item.AtMS, 5*time.Second)
	require.Equal(t, queue.KindObjectWake, item.Data.Kind)
	require.Equal(t, queue.PayloadObject{
		Key:    "user-1",
		Kind:   objects.InputWake,
		ID:     "w1",
		ObjectID: h.instanceObjectID(t),
	}, item.Data.Payload)
	require.Equal(t, id.FunctionID, item.Data.Identifier.WorkflowID)
	require.Equal(t, id.Tenant.AccountID, item.Data.Identifier.AccountID)
	require.Equal(t, id.Tenant.EnvID, item.Data.Identifier.WorkspaceID)
	require.Equal(t, id.Tenant.AppID, item.Data.Identifier.AppID)
	require.Equal(t, ulid.ULID{}, item.Data.Identifier.RunID)
	require.Empty(t, item.Data.Semaphores)
	require.Empty(t, item.Data.CustomConcurrencyKeys)

	// the same wake id from the next run moves the item to the new time.
	d = &objectReturnDriver{
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State:   json.RawMessage(`{"n":2}`),
				Version: 1,
				Wake: &state.ObjectWake{
					ID:    "w1",
					After: "5m",
				},
			}),
		},
	}
	_, resp, err = h.runObject(t, d, h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)

	moved, err := h.loadWake(t, "w1")
	require.NoError(t, err)
	require.Equal(t, item.ID, moved.ID)
	requireWithin(t, time.Now().Add(5*time.Minute), moved.AtMS, 5*time.Second)

	// a different wake id is a second item.
	d = &objectReturnDriver{
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State:   json.RawMessage(`{"n":3}`),
				Version: 2,
				Wake: &state.ObjectWake{
					ID:    "w2",
					After: "1m",
				},
			}),
		},
	}
	_, resp, err = h.runObject(t, d, h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	other, err := h.loadWake(t, "w2")
	require.NoError(t, err)
	require.NotEqual(t, item.ID, other.ID)
	requireWithin(t, time.Now().Add(time.Minute), other.AtMS, 5*time.Second)
}

func TestObjectReturnRetryAfterCommit(t *testing.T) {
	h := newObjectHarness(t)
	h.setTick(t, time.Minute)
	cs := &crashingStore{
		Store:       h.store,
		commitFails: 1,
	}
	h.e.objects = cs

	// the commit lands and the attempt fails after it.
	d := &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State: json.RawMessage(`{"n":1}`),
				Wake: &state.ObjectWake{
					ID:    "w1",
					After: "30s",
				},
			}),
		},
	}
	id, _, err := h.runObject(t, d, nil)
	require.ErrorIs(t, err, errStoreCrashed)
	require.Equal(t, 1, d.calls)
	snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(1), snap.Counter)
	require.Equal(t, id.RunID, *snap.LastRunID)
	_, err = h.e.smv2.LoadMetadata(h.ctx, id)
	require.NoError(t, err)
	wake, err := h.loadWake(t, "w1")
	require.NoError(t, err)

	// the tick ran before the retry, so the queue dropped it.
	tick, err := h.loadTick(t)
	require.NoError(t, err)
	require.NoError(t, h.shard.Dequeue(h.ctx, *tick))

	// the retry never reaches the driver.  the counter stays, the wake
	// item stays, no tick is enqueued again, and the run finishes with
	// the committed state.
	resp, err := h.retry(t, id, 1)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Nil(t, resp.Err)
	require.Equal(t, 1, d.calls)
	snap, err = h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(1), snap.Counter)
	require.JSONEq(t, `{"n":1}`, string(snap.State))
	same, err := h.loadWake(t, "w1")
	require.NoError(t, err)
	require.Equal(t, wake.AtMS, same.AtMS)
	_, err = h.loadTick(t)
	require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	h.requireRunGone(t, id)
	require.JSONEq(t, `{"n":1}`, h.finishedResult(t))
	require.Len(t, resp.Generator, 1)
	require.Equal(t, enums.OpcodeRunComplete, resp.Generator[0].Op)
	require.JSONEq(t, `{"n":1}`, string(resp.Generator[0].Data))
}

func TestObjectReturnRetryAfterEnd(t *testing.T) {
	h := newObjectHarness(t)
	h.setTick(t, time.Minute)
	h.openAndCommit(t)
	objectID := h.instanceObjectID(t)
	cs := &crashingStore{
		Store:    h.store,
		endFails: 1,
	}
	h.e.objects = cs

	d := &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State: json.RawMessage(`{"done":true}`),
				End:   true,
			}),
		},
	}
	id, _, err := h.runObject(t, d, h.tick(t))
	require.ErrorIs(t, err, errStoreCrashed)
	require.Equal(t, 1, d.calls)
	_, err = h.store.Load(h.ctx, h.objectID("user-1"))
	require.ErrorIs(t, err, objects.ErrNotFound)

	// the return is saved in run state before the end.
	steps, err := h.e.smv2.LoadStepsWithIDs(h.ctx, id, []string{objects.ReturnStepID})
	require.NoError(t, err)
	require.Contains(t, steps, objects.ReturnStepID)

	// a new trigger opens a fresh instance before the retry.
	_, err = h.store.Open(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)

	// the retry replays the saved return and never reaches the driver.
	// the attempt counter is not read.  the fresh instance is left alone
	// and no tick is enqueued for the ended instance or the fresh one.
	resp, err := h.retry(t, id, 0)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Nil(t, resp.Err)
	require.Equal(t, 1, d.calls)
	h.requireRunGone(t, id)
	require.JSONEq(t, `{"done":true}`, h.finishedResult(t))
	snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(0), snap.Counter)
	_, err = h.loadTimer(t, objects.InputTick, objectID, "")
	require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	_, err = h.loadTick(t)
	require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
}

// TestObjectReturnRetryBeforeEnd crashes between the saved return and the
// delete.  the retry deletes the record the run saved, and leaves a record
// a later trigger created.
func TestObjectReturnRetryBeforeEnd(t *testing.T) {
	end := func(t *testing.T, h *objectHarness) sv2.ID {
		t.Helper()
		h.openAndCommit(t)
		h.e.objects = &crashingStore{
			Store:    h.store,
			endSkips: 1,
		}
		d := &objectReturnDriver{
			echo: true,
			ops: []*state.GeneratorOpcode{
				objectReturnOp(t, state.ObjectReturn{
					State: json.RawMessage(`{"done":true}`),
					End:   true,
				}),
			},
		}
		id, _, err := h.runObject(t, d, h.tick(t))
		require.ErrorIs(t, err, errStoreCrashed)
		require.Equal(t, 1, d.calls)
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, int64(1), snap.Counter)
		return id
	}

	t.Run("the retry deletes the record", func(t *testing.T) {
		h := newObjectHarness(t)
		id := end(t, h)

		resp, err := h.retry(t, id, 0)
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		h.requireRunGone(t, id)
		require.JSONEq(t, `{"done":true}`, h.finishedResult(t))
		_, err = h.store.Load(h.ctx, h.objectID("user-1"))
		require.ErrorIs(t, err, objects.ErrNotFound)
	})

	t.Run("a reopened record is kept", func(t *testing.T) {
		h := newObjectHarness(t)
		id := end(t, h)

		// a later trigger ends and reopens the instance before the retry.
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.NoError(t, h.store.End(h.ctx, snap))
		reopened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)

		resp, err := h.retry(t, id, 0)
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		h.requireRunGone(t, id)
		require.JSONEq(t, `{"done":true}`, h.finishedResult(t))
		fresh, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, reopened.ObjectID, fresh.ObjectID)
		require.Equal(t, int64(0), fresh.Counter)
	})
}

// TestResolveObjectSnapshot covers loading the object snapshot when the handler
// has none from its run instance.
func TestResolveObjectSnapshot(t *testing.T) {
	h := newObjectHarness(t)
	id := h.objectID("user-1")

	// a missing record gives nil.
	got, err := h.e.resolveObjectSnapshot(h.ctx, id, nil)
	require.NoError(t, err)
	require.Nil(t, got)

	// a nil snapshot is read from the record.
	opened, err := h.store.Open(h.ctx, id)
	require.NoError(t, err)
	got, err = h.e.resolveObjectSnapshot(h.ctx, id, nil)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, opened, *got)

	// a known snapshot is kept without reading the store.
	known := &objects.Snapshot{ID: id, ObjectID: ulid.Make(), Version: 42}
	got, err = h.e.resolveObjectSnapshot(h.ctx, id, known)
	require.NoError(t, err)
	require.Equal(t, known, got)
}

// TestObjectReturnTriggerBehindEnd runs a trigger whose instance ended after
// the trigger was scheduled.  the run opens a fresh instance at counter 0.
func TestObjectReturnTriggerBehindEnd(t *testing.T) {
	h := newObjectHarness(t)
	h.openAndCommit(t)
	d := &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State: json.RawMessage(`{"n":1}`),
			}),
		},
	}
	h.e.driverv1 = map[string]driver.DriverV1{
		d.Name(): d,
	}
	req, id := h.request(nil)
	_, _, err := h.e.Schedule(h.ctx, req)
	require.NoError(t, err)
	snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(1), snap.Counter)
	require.NoError(t, h.store.End(h.ctx, snap))

	resp, err := h.execute(t, id)
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	require.Equal(t, 1, d.calls)
	require.Equal(t, int64(0), d.seen.Version)
	require.Nil(t, d.seen.State)
	require.Equal(t, objects.InputEvent, d.seen.Input.Kind)

	snap, err = h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(1), snap.Counter)
	require.JSONEq(t, `{"n":1}`, string(snap.State))
	require.Equal(t, id.RunID, *snap.LastRunID)
	h.requireRunGone(t, id)
	require.JSONEq(t, `{"n":1}`, h.finishedResult(t))
}

// TestObjectReturnTickAfterEnd runs a tick whose instance ended after the
// tick was scheduled.  the run is cancelled without a request.
func TestObjectReturnTickAfterEnd(t *testing.T) {
	h := newObjectHarness(t)
	h.openAndCommit(t)
	d := &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State: json.RawMessage(`{"n":1}`),
			}),
		},
	}
	h.e.driverv1 = map[string]driver.DriverV1{
		d.Name(): d,
	}
	req, id := h.request(h.tick(t))
	_, _, err := h.e.Schedule(h.ctx, req)
	require.NoError(t, err)
	snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.NoError(t, h.store.End(h.ctx, snap))

	resp, err := h.execute(t, id)
	require.ErrorIs(t, err, state.ErrFunctionCancelled)
	require.Nil(t, resp)
	require.Equal(t, 0, d.calls)
	h.requireRunGone(t, id)
	require.Equal(t, event.FnCancelledName, h.lastFinished(t, event.FnCancelledName).Name)
	_, err = h.store.Load(h.ctx, h.objectID("user-1"))
	require.ErrorIs(t, err, objects.ErrNotFound)
}

func TestObjectReturnWakeIDReused(t *testing.T) {
	h := newObjectHarness(t)

	d := &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State: json.RawMessage(`{"n":1}`),
				Wake: &state.ObjectWake{
					ID:    "w1",
					After: "30s",
				},
			}),
		},
	}
	_, resp, err := h.runObject(t, d, nil)
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	item, err := h.loadWake(t, "w1")
	require.NoError(t, err)

	// the wake item runs, so the queue drops it.
	require.NoError(t, h.shard.Dequeue(h.ctx, *item))
	_, err = h.loadWake(t, "w1")
	require.ErrorIs(t, err, queue.ErrQueueItemNotFound)

	// the same wake id from the next run is a new item.
	d = &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State: json.RawMessage(`{"n":2}`),
				Wake: &state.ObjectWake{
					ID:    "w1",
					After: "5m",
				},
			}),
		},
	}
	_, resp, err = h.runObject(t, d, h.wake(t, "w1"))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	again, err := h.loadWake(t, "w1")
	require.NoError(t, err)
	requireWithin(t, time.Now().Add(5*time.Minute), again.AtMS, 5*time.Second)
}

// TestObjectReturnReopened ends an instance that has a pending tick and a
// pending wake, and then opens the key again with a new trigger.  an end
// does not delete the timers of the instance.  the new instance gets its
// own tick item and its own wake item for the same wake id, and the items
// of the ended instance start no run on it.
func TestObjectReturnReopened(t *testing.T) {
	h := newObjectHarness(t)
	h.setTick(t, time.Minute)
	wakeIn := func(after string, end bool) *objectReturnDriver {
		ret := state.ObjectReturn{
			State: json.RawMessage(`{"n":1}`),
			End:   end,
		}
		if after != "" {
			ret.Wake = &state.ObjectWake{
				ID:    "w1",
				After: after,
			}
		}
		return &objectReturnDriver{
			echo: true,
			ops: []*state.GeneratorOpcode{
				objectReturnOp(t, ret),
			},
		}
	}

	// the first instance commits with a tick and a wake pending.
	first, resp, err := h.runObject(t, wakeIn("30s", false), nil)
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	firstObjectID := h.instanceObjectID(t)
	oldTick, err := h.loadTick(t)
	require.NoError(t, err)
	oldWake, err := h.loadWake(t, "w1")
	require.NoError(t, err)
	// a run of the old tick is scheduled while its instance is open.
	late, lateID := h.request(h.tick(t))
	_, _, err = h.e.Schedule(h.ctx, late)
	require.NoError(t, err)

	// a tick run ends the instance.  both timers stay in the queue.
	_, resp, err = h.runObject(t, wakeIn("", true), h.tick(t))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	_, err = h.store.Load(h.ctx, h.objectID("user-1"))
	require.ErrorIs(t, err, objects.ErrNotFound)
	_, err = h.loadTimer(t, objects.InputTick, firstObjectID, "")
	require.NoError(t, err)
	_, err = h.loadTimer(t, objects.InputWake, firstObjectID, "w1")
	require.NoError(t, err)

	// a new trigger opens the key again and asks for the same wake id.
	second, resp, err := h.runObject(t, wakeIn("5m", false), nil)
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	require.NotEqual(t, first.RunID, second.RunID)
	secondObjectID := h.instanceObjectID(t)
	require.NotEqual(t, firstObjectID, secondObjectID)

	// the new instance has its own tick.  the old tick did not stop it.
	newTick, err := h.loadTick(t)
	require.NoError(t, err)
	require.NotEqual(t, oldTick.ID, newTick.ID)
	require.Equal(t, queue.PayloadObject{
		Key:    "user-1",
		Kind:   objects.InputTick,
		ObjectID: secondObjectID,
	}, newTick.Data.Payload)

	// the new wake is a second item.  the old item is not moved and still
	// names the ended instance.
	newWake, err := h.loadWake(t, "w1")
	require.NoError(t, err)
	require.NotEqual(t, oldWake.ID, newWake.ID)
	requireWithin(t, time.Now().Add(5*time.Minute), newWake.AtMS, 5*time.Second)
	require.Equal(t, queue.PayloadObject{
		Key:    "user-1",
		Kind:   objects.InputWake,
		ID:     "w1",
		ObjectID: secondObjectID,
	}, newWake.Data.Payload)
	same, err := h.loadTimer(t, objects.InputWake, firstObjectID, "w1")
	require.NoError(t, err)
	require.Equal(t, oldWake.AtMS, same.AtMS)
	require.Equal(t, queue.PayloadObject{
		Key:    "user-1",
		Kind:   objects.InputWake,
		ID:     "w1",
		ObjectID: firstObjectID,
	}, same.Data.Payload)

	// the old wake and the old tick start no run on the new instance.
	for _, evt := range []event.Event{
		objects.NewWakeEvent("user-1", "w1", firstObjectID),
		objects.NewTickEvent("user-1", firstObjectID),
	} {
		req, id := h.request(&evt)
		_, _, err = h.e.Schedule(h.ctx, req)
		require.ErrorIs(t, err, ErrObjectEnded)
		h.requireRunGone(t, id)
	}

	// the run of the old tick that was scheduled before the end is
	// cancelled without a request.  it enqueues no tick for the new
	// instance, whose own tick stays at its time.
	d := wakeIn("", false)
	h.e.driverv1 = map[string]driver.DriverV1{
		d.Name(): d,
	}
	resp, err = h.execute(t, lateID)
	require.ErrorIs(t, err, state.ErrFunctionCancelled)
	require.Nil(t, resp)
	require.Equal(t, 0, d.calls)
	h.requireRunGone(t, lateID)
	kept, err := h.loadTick(t)
	require.NoError(t, err)
	require.Equal(t, newTick.ID, kept.ID)
	require.Equal(t, newTick.AtMS, kept.AtMS)
	snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, secondObjectID, snap.ObjectID)
	require.Equal(t, int64(1), snap.Counter)
	require.Equal(t, second.RunID, *snap.LastRunID)

	// the wake of the new instance is delivered with the same wake id.
	d = wakeIn("", false)
	_, resp, err = h.runObject(t, d, h.wake(t, "w1"))
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	require.Equal(t, 1, d.calls)
	require.Equal(t, driver.SDKObjectInput{
		Kind: objects.InputWake,
		ID:   "w1",
	}, d.seen.Input)
	require.Equal(t, int64(1), d.seen.Version)
	snap, err = h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, secondObjectID, snap.ObjectID)
	require.Equal(t, int64(2), snap.Counter)
}

func TestValidateObjectResponseStepOps(t *testing.T) {
	fn := inngest.Function{
		Object: &inngest.Object{
			Kind: "object",
			Key:  objectTestKeyExpr,
		},
	}
	resp := &state.DriverResponse{
		Generator: []*state.GeneratorOpcode{
			{
				ID:   "a",
				Op:   enums.OpcodeStepPlanned,
				Name: "a",
			},
			{
				ID:   "b",
				Op:   enums.OpcodeStepRun,
				Name: "b",
			},
		},
	}
	require.NoError(t, validateObjectResponse(fn, resp))
	resp.Generator = []*state.GeneratorOpcode{
		{
			ID: "sleep",
			Op: enums.OpcodeSleep,
		},
	}
	require.NoError(t, validateObjectResponse(fn, resp))
}

func TestObjectReturnTick(t *testing.T) {
	ret := func() *objectReturnDriver {
		return &objectReturnDriver{
			echo: true,
			ops: []*state.GeneratorOpcode{
				objectReturnOp(t, state.ObjectReturn{
					State: json.RawMessage(`{"n":1}`),
				}),
			},
		}
	}

	t.Run("a return without end enqueues the tick", func(t *testing.T) {
		h := newObjectHarness(t)
		h.setTick(t, time.Minute)
		_, resp, err := h.runObject(t, ret(), nil)
		require.NoError(t, err)
		require.Nil(t, resp.Err)

		item, err := h.loadTick(t)
		require.NoError(t, err)
		requireWithin(t, time.Now().Add(time.Minute), item.AtMS, 5*time.Second)
		require.Equal(t, queue.KindObjectTick, item.Data.Kind)
		require.Equal(t, queue.PayloadObject{
			Key:    "user-1",
			Kind:   objects.InputTick,
			ObjectID: h.instanceObjectID(t),
		}, item.Data.Payload)
		require.Equal(t, h.req.Function.ID, item.Data.Identifier.WorkflowID)
		require.Equal(t, ulid.ULID{}, item.Data.Identifier.RunID)

		// a pending tick is kept by the next return, at its first time.
		_, resp, err = h.runObject(t, ret(), h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		same, err := h.loadTick(t)
		require.NoError(t, err)
		require.Equal(t, item.AtMS, same.AtMS)
		require.Equal(t, item.Data.Payload, same.Data.Payload)
	})

	t.Run("no tick when the function has none", func(t *testing.T) {
		h := newObjectHarness(t)
		_, resp, err := h.runObject(t, ret(), nil)
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		_, err = h.loadTick(t)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("no tick when the return ends the object", func(t *testing.T) {
		h := newObjectHarness(t)
		h.setTick(t, time.Minute)
		d := &objectReturnDriver{
			echo: true,
			ops: []*state.GeneratorOpcode{
				objectReturnOp(t, state.ObjectReturn{
					State: json.RawMessage(`{"n":1}`),
					End:   true,
				}),
			},
		}
		h.open(t)
		firstObjectID := h.instanceObjectID(t)
		_, resp, err := h.runObject(t, d, nil)
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		_, err = h.store.Load(h.ctx, h.objectID("user-1"))
		require.ErrorIs(t, err, objects.ErrNotFound)
		_, err = h.loadTimer(t, objects.InputTick, firstObjectID, "")
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("a run that fails validation still ticks", func(t *testing.T) {
		h := newObjectHarness(t)
		h.setTick(t, time.Minute)
		d := &objectReturnDriver{
			output: map[string]any{"ok": true},
		}
		id, resp, err := h.runObject(t, d, nil)
		h.requireObjectFailed(t, id, resp, err, "object run ended without an ObjectReturn")
		item, err := h.loadTick(t)
		require.NoError(t, err)
		requireWithin(t, time.Now().Add(time.Minute), item.AtMS, 5*time.Second)
	})

	t.Run("a cancelled run still ticks", func(t *testing.T) {
		h := newObjectHarness(t)
		h.setTick(t, time.Minute)
		_, id := h.open(t)
		objectID := h.instanceObjectID(t)

		require.NoError(t, h.e.Cancel(h.ctx, id, execution.CancelRequest{}))
		h.requireRunGone(t, id)
		require.Equal(t, event.FnCancelledName, h.lastFinished(t, event.FnCancelledName).Name)
		item, err := h.loadTick(t)
		require.NoError(t, err)
		requireWithin(t, time.Now().Add(time.Minute), item.AtMS, 5*time.Second)
		require.Equal(t, queue.PayloadObject{
			Key:    "user-1",
			Kind:   objects.InputTick,
			ObjectID: objectID,
		}, item.Data.Payload)
	})

	t.Run("a cancelled run without a record enqueues no tick", func(t *testing.T) {
		h := newObjectHarness(t)
		h.setTick(t, time.Minute)
		req, id := h.request(nil)
		_, _, err := h.e.Schedule(h.ctx, req)
		require.NoError(t, err)

		require.NoError(t, h.e.Cancel(h.ctx, id, execution.CancelRequest{}))
		h.requireRunGone(t, id)
		for _, objectID := range []ulid.ULID{
			id.RunID,
			{},
		} {
			_, err = h.loadTimer(t, objects.InputTick, objectID, "")
			require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
		}
	})

	t.Run("a cancelled tick run of an ended instance enqueues no tick for a reopened instance", func(t *testing.T) {
		h := newObjectHarness(t)
		h.setTick(t, time.Minute)
		h.openAndCommit(t)
		objectID := h.instanceObjectID(t)
		d := ret()
		h.e.driverv1 = map[string]driver.DriverV1{
			d.Name(): d,
		}
		req, id := h.request(h.tick(t))
		_, _, err := h.e.Schedule(h.ctx, req)
		require.NoError(t, err)

		// the instance ends and a later trigger opens the key again before
		// the tick run starts.
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.NoError(t, h.store.End(h.ctx, snap))
		reopened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)

		_, err = h.execute(t, id)
		require.ErrorIs(t, err, state.ErrFunctionCancelled)
		require.Equal(t, 0, d.calls)
		h.requireRunGone(t, id)
		for _, lid := range []ulid.ULID{
			objectID,
			reopened.ObjectID,
		} {
			_, err = h.loadTimer(t, objects.InputTick, lid, "")
			require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
		}
	})

	t.Run("a run that fails permanently still ticks", func(t *testing.T) {
		h := newObjectHarness(t)
		h.setTick(t, time.Minute)
		_, id := h.open(t)
		scope := queue.Scope{
			AccountID:  id.Tenant.AccountID,
			EnvID:      id.Tenant.EnvID,
			FunctionID: id.FunctionID,
		}
		items, err := h.q.ItemsByRunID(h.ctx, h.shard, scope, id.RunID)
		require.NoError(t, err)
		require.Len(t, items, 1)

		require.NoError(t, h.e.FinalizePermanentlyFailedRun(h.ctx, items[0].Data, nil, errors.New("gave up")))
		h.requireRunGone(t, id)
		item, err := h.loadTick(t)
		require.NoError(t, err)
		requireWithin(t, time.Now().Add(time.Minute), item.AtMS, 5*time.Second)
	})
}

func TestObjectReturnWithStepRun(t *testing.T) {
	h := newObjectHarness(t)
	cs := &crashingStore{
		Store:       h.store,
		commitFails: 1,
	}
	h.e.objects = cs

	d := &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			{
				ID:   "count",
				Op:   enums.OpcodeStepRun,
				Name: "count",
				Data: json.RawMessage(`{"data":10}`),
			},
			objectReturnOp(t, state.ObjectReturn{
				State: json.RawMessage(`{"n":1}`),
			}),
		},
	}

	// the commit lands and the attempt fails after it.  the step output is
	// saved and no discovery item is enqueued next to the start item.
	id, _, err := h.runObject(t, d, nil)
	require.ErrorIs(t, err, errStoreCrashed)
	require.Equal(t, 1, d.calls)
	steps, err := h.e.smv2.LoadStepsWithIDs(h.ctx, id, []string{"count"})
	require.NoError(t, err)
	require.Contains(t, steps, "count")
	scope := queue.Scope{
		AccountID:  id.Tenant.AccountID,
		EnvID:      id.Tenant.EnvID,
		FunctionID: id.FunctionID,
	}
	items, err := h.q.ItemsByRunID(h.ctx, h.shard, scope, id.RunID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(1), snap.Counter)

	// the retry finishes the run with the committed state.
	resp, err := h.retry(t, id, 1)
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	h.requireRunGone(t, id)
	require.JSONEq(t, `{"n":1}`, h.finishedResult(t))
}

func TestObjectReturnWithStepRunCommit(t *testing.T) {
	h := newObjectHarness(t)
	d := &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			{
				ID:   "count",
				Op:   enums.OpcodeStepRun,
				Name: "count",
				Data: json.RawMessage(`{"data":10}`),
			},
			objectReturnOp(t, state.ObjectReturn{
				State: json.RawMessage(`{"n":1}`),
			}),
		},
	}
	id, resp, err := h.runObject(t, d, nil)
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	require.Equal(t, 1, d.calls)

	snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	require.Equal(t, int64(1), snap.Counter)
	require.JSONEq(t, `{"n":1}`, string(snap.State))
	h.requireRunGone(t, id)
	require.JSONEq(t, `{"n":1}`, h.finishedResult(t))
	require.Len(t, resp.Generator, 2)
	require.Equal(t, enums.OpcodeStepRun, resp.Generator[0].Op)
	require.Equal(t, enums.OpcodeRunComplete, resp.Generator[1].Op)
}

func TestObjectReturnValidation(t *testing.T) {
	bigState, err := json.Marshal(strings.Repeat("x", consts.MaxObjectStateSize-1))
	require.NoError(t, err)

	tests := []struct {
		name string
		// noObject runs the function without an object config.
		noObject bool
		driver *objectReturnDriver
		want   string
	}{
		{
			name: "two ObjectReturns",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
					}),
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
					}),
				},
			},
			want: "one ObjectReturn",
		},
		{
			name: "Sleep with an ObjectReturn",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					{
						ID:   "nap",
						Op:   enums.OpcodeSleep,
						Name: "nap",
					},
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
					}),
				},
			},
			want: "an ObjectReturn may only be returned with step.run outputs, got Sleep",
		},
		{
			name:   "function without Object",
			noObject: true,
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
					}),
				},
			},
			want: "is not an object",
		},
		{
			name: "subscribe without an id",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
						Subscribe: []state.ObjectSubscribe{
							{
								Event: "app/event",
							},
						},
					}),
				},
			},
			want: "object subscription has no id",
		},
		{
			name: "subscribe without an event",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
						Subscribe: []state.ObjectSubscribe{
							{
								ID: "s1",
							},
						},
					}),
				},
			},
			want: "has no event",
		},
		{
			name: "subscribe with an invalid ttl",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
						Subscribe: []state.ObjectSubscribe{
							{
								ID:    "s1",
								Event: "app/event",
								TTL:   "-1h",
							},
						},
					}),
				},
			},
			want: "has an invalid ttl",
		},
		{
			name: "subscribe with a ttl above the limit",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
						Subscribe: []state.ObjectSubscribe{
							{
								ID:    "s1",
								Event: "app/event",
								TTL:   "31d",
							},
						},
					}),
				},
			},
			want: "has a ttl of 744h0m0s, the limit is 720h0m0s",
		},
		{
			name: "subscribe with a ttl below the minimum",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
						Subscribe: []state.ObjectSubscribe{
							{
								ID:    "s1",
								Event: "app/event",
								TTL:   "30s",
							},
						},
					}),
				},
			},
			want: "has a ttl of 30s, the minimum is 1m0s",
		},
		{
			name: "subscribe with an invalid if",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
						Subscribe: []state.ObjectSubscribe{
							{
								ID:    "s1",
								Event: "app/event",
								If:    "async.data.n >",
							},
						},
					}),
				},
			},
			want: "has an invalid if expression",
		},
		{
			name: "unsubscribe without an id",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:       json.RawMessage(`{}`),
						Version:     0,
						Unsubscribe: []string{""},
					}),
				},
			},
			want: "object unsubscribe has no id",
		},
		{
			name: "state over the cap",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   bigState,
						Version: 0,
					}),
				},
			},
			want: fmt.Sprintf("the limit is %d bytes", consts.MaxObjectStateSize),
		},
		{
			name: "wake with a zero duration",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
						Wake: &state.ObjectWake{
							ID:    "w1",
							After: "0s",
						},
					}),
				},
			},
			want: "invalid duration",
		},
		{
			name: "wake with a negative duration",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
						Wake: &state.ObjectWake{
							ID:    "w1",
							After: "-5s",
						},
					}),
				},
			},
			want: "invalid duration",
		},
		{
			name: "wake past the limit",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
						Wake: &state.ObjectWake{
							ID:    "w1",
							After: "169h",
						},
					}),
				},
			},
			want: "the limit is the idle_ttl of 168h0m0s",
		},
		{
			name: "wake with a bad duration",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					objectReturnOp(t, state.ObjectReturn{
						State:   json.RawMessage(`{}`),
						Version: 0,
						Wake: &state.ObjectWake{
							ID:    "w1",
							After: "soon",
						},
					}),
				},
			},
			want: "invalid duration",
		},
		{
			name: "return without a version",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					{
						ID:   "object-return",
						Op:   enums.OpcodeObjectReturn,
						Data: json.RawMessage(`{"state":{}}`),
					},
				},
			},
			want: "invalid ObjectReturn",
		},
		{
			name: "plain 200",
			driver: &objectReturnDriver{
				output: map[string]any{"ok": true},
			},
			want: "object run ended without an ObjectReturn",
		},
		{
			name: "SyncRunComplete from a object",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					{
						ID:   "done",
						Op:   enums.OpcodeSyncRunComplete,
						Data: json.RawMessage(`{"data":{"status":200}}`),
					},
				},
			},
			want: "object run ended without an ObjectReturn",
		},
		{
			name: "RunComplete from a object",
			driver: &objectReturnDriver{
				ops: []*state.GeneratorOpcode{
					{
						ID:   "done",
						Op:   enums.OpcodeRunComplete,
						Data: json.RawMessage(`{"ok":true}`),
					},
				},
			},
			want: "object run ended without an ObjectReturn",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newObjectHarness(t)
			if tt.noObject {
				h.req.Function.Object = nil
				h.req.Function.Concurrency = nil
				fn := h.req.Function
				h.e.fl = singletonRetryFunctionLoader{fn: &fn}
			}

			id, resp, err := h.runObject(t, tt.driver, nil)
			h.requireObjectFailed(t, id, resp, err, tt.want)
			require.Equal(t, 1, tt.driver.calls)

			if tt.noObject {
				_, err := h.store.Load(h.ctx, h.objectID("user-1"))
				require.ErrorIs(t, err, objects.ErrNotFound)
				return
			}
			snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
			require.NoError(t, err)
			require.Equal(t, int64(0), snap.Counter)
			require.Nil(t, snap.State)
			_, err = h.loadWake(t, "w1")
			require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
		})
	}
}
