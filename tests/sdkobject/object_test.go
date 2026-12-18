package sdkobject

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/driver"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngestgo"
	"github.com/inngest/inngestgo/object"
	"github.com/inngest/inngestgo/step"
	"github.com/stretchr/testify/require"
	str2duration "github.com/xhit/go-str2duration/v2"
)

// eventObject is the object block for a run started by an event.
func eventObject() *driver.SDKObjectRequest {
	return &driver.SDKObjectRequest{
		State: json.RawMessage(`{"count":0,"last":""}`),
		Input: driver.SDKObjectInput{
			Kind: "event",
		},
	}
}

func newFSM(t *testing.T, id string, f inngestgo.ObjectFunction[counter, tickData]) inngestgo.Client {
	t.Helper()

	c, _ := captureSync(t)
	_, err := inngestgo.CreateFSM(
		c,
		inngestgo.ObjectOpts[counter]{
			FunctionOpts: inngestgo.FunctionOpts{
				ID: id,
			},
			Key: "event.data.id",
		},
		inngestgo.EventTrigger("object/tick", nil),
		f,
	)
	require.NoError(t, err)
	return c
}

// requireNoRetry asserts a 500 that the executor must not retry.
func requireNoRetry(t *testing.T, rec *httptest.ResponseRecorder, text string) {
	t.Helper()

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Equal(t, "true", rec.Header().Get("X-Inngest-No-Retry"))
	require.Contains(t, rec.Body.String(), text)
	require.NotContains(t, rec.Body.String(), "ObjectReturn")
}

func TestObjectWake(t *testing.T) {
	c := newObject(t, "wake", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
		state.Count++
		return object.Wake(ctx, "soak", 30*time.Second)
	})

	ret := objectReturn(t, post(t, c, "wake", objectRequest(t, "a", eventObject())))
	require.JSONEq(t, `{"count":1,"last":""}`, string(ret.State))
	require.False(t, ret.End)
	require.Equal(t, &state.ObjectWake{
		ID:    "soak",
		After: "30s",
	}, ret.Wake)
	require.Empty(t, ret.Subscribe)
	require.Empty(t, ret.Unsubscribe)
}

func TestObjectEndWinsOverWake(t *testing.T) {
	c := newObject(t, "end", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
		if err := object.Wake(ctx, "soak", time.Minute); err != nil {
			return err
		}
		return object.End(ctx)
	})

	ret := objectReturn(t, post(t, c, "end", objectRequest(t, "a", eventObject())))
	require.True(t, ret.End)
	require.Nil(t, ret.Wake)
}

func TestObjectSubscribe(t *testing.T) {
	t.Run("repeated id keeps the last call", func(t *testing.T) {
		c := newObject(t, "sub", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			if _, err := object.Subscribe[any](ctx, "pr", object.SubscribeOpts{
				Event: "github/pr.opened",
			}); err != nil {
				return err
			}
			if _, err := object.Subscribe[any](ctx, "pr", object.SubscribeOpts{
				Event: "github/pr.reviewed",
				If:    "event.data.pr == 123",
			}); err != nil {
				return err
			}
			return object.Unsubscribe(ctx, "stale")
		})

		ret := objectReturn(t, post(t, c, "sub", objectRequest(t, "a", eventObject())))
		require.Equal(t, []state.ObjectSubscribe{
			{
				ID:    "pr",
				Event: "github/pr.reviewed",
				If:    "event.data.pr == 123",
			},
		}, ret.Subscribe)
		require.Equal(t, []string{"stale"}, ret.Unsubscribe)
		require.False(t, ret.End)
		require.Nil(t, ret.Wake)
	})

	t.Run("unsubscribe then subscribe sends only the subscribe", func(t *testing.T) {
		c := newObject(t, "resub", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			if err := object.Unsubscribe(ctx, "pr"); err != nil {
				return err
			}
			_, err := object.Subscribe[any](ctx, "pr", object.SubscribeOpts{
				Event: "github/pr.reviewed",
			})
			return err
		})

		ret := objectReturn(t, post(t, c, "resub", objectRequest(t, "a", eventObject())))
		require.Equal(t, []state.ObjectSubscribe{
			{
				ID:    "pr",
				Event: "github/pr.reviewed",
			},
		}, ret.Subscribe)
		require.Empty(t, ret.Unsubscribe)
	})

	t.Run("ttl", func(t *testing.T) {
		ttl := 7 * 24 * time.Hour
		c := newObject(t, "ttl", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			_, err := object.Subscribe[any](ctx, "pr", object.SubscribeOpts{
				Event: "github/pr.reviewed",
				TTL:   ttl,
			})
			return err
		})

		rec := post(t, c, "ttl", objectRequest(t, "a", eventObject()))
		ret := objectReturn(t, rec)
		require.Len(t, ret.Subscribe, 1)
		parsed, err := str2duration.ParseDuration(ret.Subscribe[0].TTL)
		require.NoError(t, err)
		require.Equal(t, ttl, parsed)
	})

	t.Run("no ttl omits the key", func(t *testing.T) {
		c := newObject(t, "no-ttl", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			_, err := object.Subscribe[any](ctx, "pr", object.SubscribeOpts{
				Event: "github/pr.reviewed",
			})
			return err
		})

		rec := post(t, c, "no-ttl", objectRequest(t, "a", eventObject()))
		ret := objectReturn(t, rec)
		require.Len(t, ret.Subscribe, 1)
		require.Empty(t, ret.Subscribe[0].TTL)
		require.NotContains(t, rec.Body.String(), `"ttl"`)
	})
}

func TestObjectRejectsWaitingSteps(t *testing.T) {
	t.Run("step.Sleep", func(t *testing.T) {
		c := newObject(t, "sleep", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			step.Sleep(ctx, "nap", time.Second)
			return nil
		})
		rec := post(t, c, "sleep", objectRequest(t, "a", eventObject()))
		requireNoRetry(t, rec, "step.Sleep is not allowed in an object handler")
		require.Contains(t, rec.Body.String(), "object.Wake")
	})

	t.Run("step.SleepUntil", func(t *testing.T) {
		c := newObject(t, "sleep-until", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			step.SleepUntil(ctx, "nap", time.Now().Add(time.Second))
			return nil
		})
		rec := post(t, c, "sleep-until", objectRequest(t, "a", eventObject()))
		requireNoRetry(t, rec, "step.Sleep is not allowed in an object handler")
		require.Contains(t, rec.Body.String(), "object.Wake")
	})

	t.Run("step.WaitForEvent", func(t *testing.T) {
		c := newObject(t, "wait-event", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			_, err := step.WaitForEvent[any](ctx, "wait", step.WaitForEventOpts{
				Event:   "object/other",
				Timeout: time.Second,
			})
			return err
		})
		rec := post(t, c, "wait-event", objectRequest(t, "a", eventObject()))
		requireNoRetry(t, rec, "step.WaitForEvent is not allowed in an object handler")
		require.Contains(t, rec.Body.String(), "object.Wake")
	})

	t.Run("step.WaitForSignal", func(t *testing.T) {
		c := newObject(t, "wait-signal", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			_, err := step.WaitForSignal[any](ctx, "wait", step.WaitForSignalOpts{
				Signal:  "go",
				Timeout: time.Second,
			})
			return err
		})
		rec := post(t, c, "wait-signal", objectRequest(t, "a", eventObject()))
		requireNoRetry(t, rec, "step.WaitForSignal is not allowed in an object handler")
		require.Contains(t, rec.Body.String(), "object.Wake")
	})
}

func TestObjectSubscribeInFSM(t *testing.T) {
	c := newFSM(t, "fsm-sub", func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
		_, err := object.Subscribe[any](ctx, "pr", object.SubscribeOpts{
			Event: "github/pr.reviewed",
		})
		return err
	})

	rec := post(t, c, "fsm-sub", objectRequest(t, "a", eventObject()))
	requireNoRetry(t, rec, "fsm")
}

func TestObjectWakeOutsideObject(t *testing.T) {
	c, _ := captureSync(t)
	_, err := inngestgo.CreateFunction(
		c,
		inngestgo.FunctionOpts{
			ID: "plain",
		},
		inngestgo.EventTrigger("object/tick", nil),
		func(ctx context.Context, in inngestgo.Input[tickData]) (any, error) {
			return nil, object.Wake(ctx, "soak", time.Second)
		},
	)
	require.NoError(t, err)

	rec := post(t, c, "plain", objectRequest(t, "a", nil))
	requireNoRetry(t, rec, "object.Wake called outside an object function")
}

func TestObjectHijackWithoutOpFailsRun(t *testing.T) {
	c := newObject(t, "cancelled", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
		state.Count++
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		_, err := step.Run(ctx, "never", func(ctx context.Context) (int, error) {
			return 1, nil
		})
		return err
	})

	rec := post(t, c, "cancelled", objectRequest(t, "a", eventObject()))

	// a hijack with no op and no error is a 500 the executor retries.
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Empty(t, rec.Header().Get("X-Inngest-No-Retry"))
	require.Contains(t, rec.Body.String(), "object run ended without an ObjectReturn")
	require.NotContains(t, rec.Body.String(), `"op":"ObjectReturn"`)
}

func TestObjectCallInsideStep(t *testing.T) {
	c := newObject(t, "wake-in-step", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
		_, err := step.Run(ctx, "work", func(ctx context.Context) (int, error) {
			return 1, object.Wake(ctx, "soak", time.Second)
		})
		return err
	})

	rec := post(t, c, "wake-in-step", objectRequest(t, "a", eventObject()))
	requireNoRetry(t, rec, "object.Wake called inside a step.  call it from the handler body")
}

func TestObjectArgumentChecks(t *testing.T) {
	cases := []struct {
		name string
		call func(ctx context.Context) error
		text string
	}{
		{
			name: "empty wake id",
			call: func(ctx context.Context) error {
				return object.Wake(ctx, "", time.Second)
			},
			text: "object.Wake requires a non-empty id",
		},
		{
			name: "zero wake duration",
			call: func(ctx context.Context) error {
				return object.Wake(ctx, "soak", 0)
			},
			text: "object.Wake requires a duration above zero",
		},
		{
			name: "negative wake duration",
			call: func(ctx context.Context) error {
				return object.Wake(ctx, "soak", -time.Second)
			},
			text: "object.Wake requires a duration above zero",
		},
		{
			name: "empty subscribe id",
			call: func(ctx context.Context) error {
				_, err := object.Subscribe[any](ctx, "", object.SubscribeOpts{
					Event: "github/pr.reviewed",
				})
				return err
			},
			text: "object.Subscribe requires a non-empty id",
		},
		{
			name: "empty subscribe event",
			call: func(ctx context.Context) error {
				_, err := object.Subscribe[any](ctx, "pr", object.SubscribeOpts{})
				return err
			},
			text: "object.Subscribe requires a non-empty event",
		},
		{
			name: "negative subscribe ttl",
			call: func(ctx context.Context) error {
				_, err := object.Subscribe[any](ctx, "pr", object.SubscribeOpts{
					Event: "github/pr.reviewed",
					TTL:   -time.Second,
				})
				return err
			},
			text: "object.Subscribe requires a ttl of zero or above",
		},
		{
			name: "zero batch limit",
			call: func(ctx context.Context) error {
				inbox, err := object.Subscribe[any](ctx, "pr", object.SubscribeOpts{
					Event: "github/pr.reviewed",
				})
				if err != nil {
					return err
				}
				_, err = inbox.Batch(ctx, 0)
				return err
			},
			text: "inbox.Batch requires one limit above zero, or no limit",
		},
		{
			name: "empty unsubscribe id",
			call: func(ctx context.Context) error {
				return object.Unsubscribe(ctx, "")
			},
			text: "object.Unsubscribe requires a non-empty id",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			call := tc.call
			c := newObject(t, "args", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
				return call(ctx)
			})
			rec := post(t, c, "args", objectRequest(t, "a", eventObject()))
			requireNoRetry(t, rec, tc.text)
		})
	}
}

func TestObjectAllowsRunAndInvoke(t *testing.T) {
	t.Run("step.Run", func(t *testing.T) {
		c := newObject(t, "run", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			_, err := step.Run(ctx, "work", func(ctx context.Context) (int, error) {
				return 1, nil
			})
			return err
		})

		out := ops(t, post(t, c, "run", objectRequest(t, "a", eventObject())))
		require.Len(t, out, 1)
		require.Equal(t, enums.OpcodeStepRun, out[0].Op)
	})

	t.Run("step.Invoke", func(t *testing.T) {
		c := newObject(t, "invoke", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			_, err := step.Invoke[any](ctx, "start", step.InvokeOpts{
				FunctionId: "other-start",
			})
			return err
		})

		out := ops(t, post(t, c, "invoke", objectRequest(t, "a", eventObject())))
		require.Len(t, out, 1)
		require.Equal(t, enums.OpcodeInvokeFunction, out[0].Op)
	})
}

// TestWaitingStepsOutsideObject keeps the step tools an object rejects working
// in a plain function.
func TestWaitingStepsOutsideObject(t *testing.T) {
	cases := []struct {
		name string
		op   enums.Opcode
		f    inngestgo.SDKFunction[tickData]
	}{
		{
			name: "step.Sleep",
			op:   enums.OpcodeSleep,
			f: func(ctx context.Context, in inngestgo.Input[tickData]) (any, error) {
				step.Sleep(ctx, "nap", time.Second)
				return nil, nil
			},
		},
		{
			name: "step.WaitForEvent",
			op:   enums.OpcodeWaitForEvent,
			f: func(ctx context.Context, in inngestgo.Input[tickData]) (any, error) {
				return step.WaitForEvent[any](ctx, "wait", step.WaitForEventOpts{
					Event:   "object/other",
					Timeout: time.Second,
				})
			},
		},
		{
			name: "step.WaitForSignal",
			op:   enums.OpcodeWaitForSignal,
			f: func(ctx context.Context, in inngestgo.Input[tickData]) (any, error) {
				return step.WaitForSignal[any](ctx, "wait", step.WaitForSignalOpts{
					Signal:  "go",
					Timeout: time.Second,
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := captureSync(t)
			_, err := inngestgo.CreateFunction(
				c,
				inngestgo.FunctionOpts{
					ID: "plain",
				},
				inngestgo.EventTrigger("object/tick", nil),
				tc.f,
			)
			require.NoError(t, err)

			out := ops(t, post(t, c, "plain", objectRequest(t, "a", nil)))
			require.Len(t, out, 1)
			require.Equal(t, tc.op, out[0].Op)
			require.NotEmpty(t, out[0].ID)
		})
	}
}

func TestObjectPanicFailsRun(t *testing.T) {
	c := newObject(t, "panics", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
		state.Count++
		panic("boom")
	})

	rec := post(t, c, "panics", objectRequest(t, "a", eventObject()))
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "function panicked: boom")

	// the body is an error object.  an ObjectReturn would be an opcode array.
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotContains(t, body["message"], `"op":"ObjectReturn"`)
}
