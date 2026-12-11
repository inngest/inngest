package sdkobject

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/driver"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngestgo"
	"github.com/inngest/inngestgo/pkg/checkpoint"
	"github.com/inngest/inngestgo/step"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// objectRequest builds the executor request for an object run of the test
// counter functions.  id is the event key and is sent as the object key.  a
// nil object block is sent as no object key.
func objectRequest(t *testing.T, id string, object *driver.SDKObjectRequest) []byte {
	t.Helper()

	if object != nil {
		keyed := *object
		keyed.Key = id
		object = &keyed
	}
	return request(t, map[string]any{
		"name": "object/tick",
		"data": map[string]any{
			"id": id,
		},
	}, object, nil)
}

// request builds the executor request with the given event, object block,
// and memoized step results.  a nil object block is sent as no object key.
func request(t *testing.T, evt map[string]any, object *driver.SDKObjectRequest, steps map[string]any) []byte {
	t.Helper()

	if steps == nil {
		steps = map[string]any{}
	}
	req := driver.SDKRequest{
		Event:   evt,
		Actions: steps,
		Context: &driver.SDKRequestContext{
			FunctionID: uuid.New(),
			RunID:      ulid.Make(),
			Attempt:    0,
			Stack: &driver.FunctionStack{
				Stack:   []string{},
				Current: 0,
			},
		},
		Object: object,
	}
	byt, err := json.Marshal(req)
	require.NoError(t, err)
	return byt
}

// post sends the request body to the handler for the given function and
// returns the recorded response.
func post(t *testing.T, c inngestgo.Client, fnID string, body []byte) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://localhost/api/inngest?fnId="+c.AppID()+"-"+fnID, bytes.NewReader(body))
	c.Serve().ServeHTTP(rec, req)
	return rec
}

// ops decodes a 206 body.
func ops(t *testing.T, rec *httptest.ResponseRecorder) []state.GeneratorOpcode {
	t.Helper()

	require.Equal(t, http.StatusPartialContent, rec.Code, rec.Body.String())
	var out []state.GeneratorOpcode
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

// objectReturn decodes a 206 body that holds exactly one ObjectReturn.
func objectReturn(t *testing.T, rec *httptest.ResponseRecorder) *state.ObjectReturn {
	t.Helper()

	out := ops(t, rec)
	require.Len(t, out, 1)
	require.Equal(t, enums.OpcodeObjectReturn, out[0].Op)
	require.Equal(t, "object", out[0].Name)
	require.NotEmpty(t, out[0].ID)
	ret, err := out[0].ObjectReturn()
	require.NoError(t, err)
	return ret
}

func newObject(t *testing.T, id string, initial counter, f inngestgo.ObjectFunction[counter, tickData]) inngestgo.Client {
	t.Helper()

	c, _ := captureSync(t)
	_, err := inngestgo.CreateObject(
		c,
		inngestgo.ObjectOpts[counter]{
			FunctionOpts: inngestgo.FunctionOpts{
				ID: id,
			},
			Key:     "event.data.id",
			Initial: initial,
		},
		inngestgo.EventTrigger("object/tick", nil),
		f,
	)
	require.NoError(t, err)
	return c
}

func TestInvokeNullStateUsesInitial(t *testing.T) {
	initial := counter{
		Count: 5,
		Last:  "seed",
	}

	var seen counter
	var seenObject inngestgo.ObjectCtx
	c := newObject(t, "null-state", initial, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
		seen = *state
		seenObject = in.Object
		return nil
	})

	wake := driver.SDKObjectInput{
		Kind: "wake",
		ID:   "soak",
	}

	t.Run("state is null", func(t *testing.T) {
		seen = counter{}
		rec := post(t, c, "null-state", objectRequest(t, "a", &driver.SDKObjectRequest{
			State:   json.RawMessage("null"),
			Version: 7,
			Input:   wake,
		}))
		ret := objectReturn(t, rec)

		require.Equal(t, initial, seen)
		require.Equal(t, inngestgo.ObjectCtx{
			Kind:    inngestgo.ObjectInputWake,
			ID:      "soak",
			Key:     "a",
			Version: 7,
		}, seenObject)
		require.JSONEq(t, `{"count":5,"last":"seed"}`, string(ret.State))
		require.Equal(t, int64(7), ret.Version)
		require.False(t, ret.End)
		require.Nil(t, ret.Wake)
	})

	t.Run("state is absent", func(t *testing.T) {
		seen = counter{}
		body := objectRequest(t, "a", &driver.SDKObjectRequest{
			Version: 3,
			Input:   wake,
		})

		// drop the state key from the object block.
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &raw))
		var object map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw["object"], &object))
		delete(object, "state")
		objectByt, err := json.Marshal(object)
		require.NoError(t, err)
		raw["object"] = objectByt
		body, err = json.Marshal(raw)
		require.NoError(t, err)

		rec := post(t, c, "null-state", body)
		ret := objectReturn(t, rec)

		require.Equal(t, initial, seen)
		require.Equal(t, int64(3), seenObject.Version)
		require.JSONEq(t, `{"count":5,"last":"seed"}`, string(ret.State))
		require.Equal(t, int64(3), ret.Version)
	})

	t.Run("version is absent", func(t *testing.T) {
		seen = counter{}
		body := objectRequest(t, "a", &driver.SDKObjectRequest{
			State:   json.RawMessage("null"),
			Version: 9,
			Input:   wake,
		})

		// drop the version key from the object block.
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &raw))
		var object map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw["object"], &object))
		delete(object, "version")
		objectByt, err := json.Marshal(object)
		require.NoError(t, err)
		raw["object"] = objectByt
		body, err = json.Marshal(raw)
		require.NoError(t, err)

		rec := post(t, c, "null-state", body)
		ret := objectReturn(t, rec)

		require.Equal(t, initial, seen)
		require.Equal(t, int64(0), seenObject.Version)
		require.JSONEq(t, `{"count":5,"last":"seed"}`, string(ret.State))
		require.Equal(t, int64(0), ret.Version)
	})
}

func TestInvokeReturnsMutatedState(t *testing.T) {
	c := newObject(t, "mutate", counter{}, handler)

	rec := post(t, c, "mutate", objectRequest(t, "b", &driver.SDKObjectRequest{
		State:   json.RawMessage(`{"count":2,"last":"a"}`),
		Version: 1,
		Input: driver.SDKObjectInput{
			Kind: "event",
		},
	}))
	ret := objectReturn(t, rec)

	require.JSONEq(t, `{"count":3,"last":"b"}`, string(ret.State))
	require.Equal(t, int64(1), ret.Version)
	require.False(t, ret.End)
	require.Nil(t, ret.Wake)
	require.Empty(t, ret.Subscribe)
	require.Empty(t, ret.Unsubscribe)
}

func TestInvokePointerSwapIsLost(t *testing.T) {
	t.Run("new pointer is lost", func(t *testing.T) {
		c := newObject(t, "swap", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			other := counter{
				Count: state.Count + 97,
				Last:  "other",
			}
			state = &other
			state.Count++
			return nil
		})

		rec := post(t, c, "swap", objectRequest(t, "a", &driver.SDKObjectRequest{
			State:   json.RawMessage(`{"count":2,"last":"a"}`),
			Version: 1,
			Input: driver.SDKObjectInput{
				Kind: "event",
			},
		}))
		ret := objectReturn(t, rec)

		require.JSONEq(t, `{"count":2,"last":"a"}`, string(ret.State))
	})

	t.Run("assignment through the pointer is committed", func(t *testing.T) {
		c := newObject(t, "assign", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			*state = counter{
				Count: 99,
				Last:  "other",
			}
			return nil
		})

		rec := post(t, c, "assign", objectRequest(t, "a", &driver.SDKObjectRequest{
			State:   json.RawMessage(`{"count":2,"last":"a"}`),
			Version: 1,
			Input: driver.SDKObjectInput{
				Kind: "event",
			},
		}))
		ret := objectReturn(t, rec)

		require.JSONEq(t, `{"count":99,"last":"other"}`, string(ret.State))
	})
}

func TestInvokeHandlerError(t *testing.T) {
	c := newObject(t, "fails", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
		state.Count++
		return errors.New("boom")
	})

	rec := post(t, c, "fails", objectRequest(t, "c", &driver.SDKObjectRequest{
		State: json.RawMessage(`{"count":0,"last":""}`),
		Input: driver.SDKObjectInput{
			Kind: "event",
		},
	}))

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "boom")
	require.NotContains(t, rec.Body.String(), "ObjectReturn")
	require.Empty(t, rec.Header().Get("X-Inngest-No-Retry"))
}

func TestInvokeStepThenReturn(t *testing.T) {
	c := newObject(t, "stepped", counter{}, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
		n, err := step.Run(ctx, "count", func(ctx context.Context) (int, error) {
			return 10, nil
		})
		if err != nil {
			return err
		}
		state.Count += n
		state.Last = in.Event.Data.ID
		return nil
	})

	object := &driver.SDKObjectRequest{
		State:   json.RawMessage(`{"count":1,"last":""}`),
		Version: 2,
		Input: driver.SDKObjectInput{
			Kind: "tick",
		},
	}

	// the first request hijacks on the step and sends no ObjectReturn.
	first := ops(t, post(t, c, "stepped", objectRequest(t, "d", object)))
	require.Len(t, first, 1)
	require.Equal(t, enums.OpcodeStepRun, first[0].Op)
	require.NotEmpty(t, first[0].ID)

	// the second request replays the step from memory and returns the
	// ObjectReturn.
	body := objectRequest(t, "d", object)
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &raw))
	steps, err := json.Marshal(map[string]json.RawMessage{
		first[0].ID: first[0].Data,
	})
	require.NoError(t, err)
	raw["steps"] = steps
	body, err = json.Marshal(raw)
	require.NoError(t, err)

	ret := objectReturn(t, post(t, c, "stepped", body))
	require.JSONEq(t, `{"count":11,"last":"d"}`, string(ret.State))
	require.Equal(t, object.Version, ret.Version)
	require.False(t, ret.End)
}

func TestInvokeWithoutObjectBlock(t *testing.T) {
	c := newObject(t, "no-block", counter{}, handler)

	rec := post(t, c, "no-block", objectRequest(t, "e", nil))

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Equal(t, "true", rec.Header().Get("X-Inngest-No-Retry"))
	require.Contains(t, rec.Body.String(), "without an object block")
}

// marked uses pointer receivers for both JSON methods.  the wire form adds
// a key that the struct does not hold, which shows the methods ran.
type marked struct {
	N int
}

func (m *marked) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{
		"n":      m.N,
		"marked": true,
	})
}

func (m *marked) UnmarshalJSON(byt []byte) error {
	var raw struct {
		N      int  `json:"n"`
		Marked bool `json:"marked"`
	}
	if err := json.Unmarshal(byt, &raw); err != nil {
		return err
	}
	if !raw.Marked {
		return errors.New("state was not marshalled through marked.MarshalJSON")
	}
	m.N = raw.N
	return nil
}

func TestInvokePointerReceiverMarshalJSON(t *testing.T) {
	c, _ := captureSync(t)
	fn, err := inngestgo.CreateObject(
		c,
		inngestgo.ObjectOpts[marked]{
			FunctionOpts: inngestgo.FunctionOpts{
				ID: "marked",
			},
			Key: "event.data.id",
			Initial: marked{
				N: 1,
			},
		},
		inngestgo.EventTrigger("object/tick", nil),
		func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *marked) error {
			state.N++
			return nil
		},
	)
	require.NoError(t, err)

	initial := fn.(interface{ InitialState() json.RawMessage }).InitialState()
	require.JSONEq(t, `{"n":1,"marked":true}`, string(initial))

	t.Run("initial state", func(t *testing.T) {
		rec := post(t, c, "marked", objectRequest(t, "f", &driver.SDKObjectRequest{
			State: json.RawMessage("null"),
			Input: driver.SDKObjectInput{
				Kind: "event",
			},
		}))
		ret := objectReturn(t, rec)
		require.JSONEq(t, `{"n":2,"marked":true}`, string(ret.State))
		require.Equal(t, int64(0), ret.Version)
	})

	t.Run("committed state", func(t *testing.T) {
		rec := post(t, c, "marked", objectRequest(t, "f", &driver.SDKObjectRequest{
			State:   json.RawMessage(`{"n":5,"marked":true}`),
			Version: 1,
			Input: driver.SDKObjectInput{
				Kind: "event",
			},
		}))
		ret := objectReturn(t, rec)
		require.JSONEq(t, `{"n":6,"marked":true}`, string(ret.State))
	})

	t.Run("state that skipped MarshalJSON is rejected", func(t *testing.T) {
		rec := post(t, c, "marked", objectRequest(t, "f", &driver.SDKObjectRequest{
			State: json.RawMessage(`{"n":5}`),
			Input: driver.SDKObjectInput{
				Kind: "event",
			},
		}))
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		require.Equal(t, "true", rec.Header().Get("X-Inngest-No-Retry"))
	})
}

// checkpointServer returns a server that records each checkpoint POST body
// and answers with the given status.
func checkpointServer(t *testing.T, status int) (*httptest.Server, func() []map[string]any) {
	t.Helper()

	var mu sync.Mutex
	var bodies []map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(ts.Close)

	return ts, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(bodies)
	}
}

// newCheckpointObject builds an object that runs one step and adds its result to
// the count.  the client sends checkpoints to apiURL.
func newCheckpointObject(t *testing.T, apiURL string, cfg *checkpoint.Config) inngestgo.Client {
	t.Helper()

	c, err := inngestgo.NewClient(inngestgo.ClientOpts{
		AppID:      "objects",
		Dev:        new(true),
		APIBaseURL: new(apiURL),
	})
	require.NoError(t, err)

	_, err = inngestgo.CreateObject(
		c,
		inngestgo.ObjectOpts[counter]{
			FunctionOpts: inngestgo.FunctionOpts{
				ID:         "checkpointed",
				Checkpoint: cfg,
			},
			Key: "event.data.id",
		},
		inngestgo.EventTrigger("object/tick", nil),
		func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			n, err := step.Run(ctx, "count", func(ctx context.Context) (int, error) {
				return 10, nil
			})
			if err != nil {
				return err
			}
			state.Count += n
			state.Last = in.Event.Data.ID
			return nil
		},
	)
	require.NoError(t, err)
	return c
}

func TestInvokeCheckpointedStepThenReturn(t *testing.T) {
	ts, received := checkpointServer(t, http.StatusOK)
	c := newCheckpointObject(t, ts.URL, checkpoint.ConfigSafe)

	object := &driver.SDKObjectRequest{
		State:   json.RawMessage(`{"count":1,"last":""}`),
		Version: 2,
		Input: driver.SDKObjectInput{
			Kind: "tick",
		},
	}

	// the step checkpoints in the request, so the response is one ObjectReturn
	// with no StepRun next to it.
	ret := objectReturn(t, post(t, c, "checkpointed", objectRequest(t, "d", object)))
	require.JSONEq(t, `{"count":11,"last":"d"}`, string(ret.State))
	require.Equal(t, object.Version, ret.Version)

	bodies := received()
	require.Len(t, bodies, 1)
	steps, ok := bodies[0]["steps"].([]any)
	require.True(t, ok)
	require.Len(t, steps, 1)
	require.Equal(t, enums.OpcodeStepRun.String(), steps[0].(map[string]any)["op"])
}

func TestInvokeCheckpointFailureYields(t *testing.T) {
	ts, received := checkpointServer(t, http.StatusInternalServerError)
	c := newCheckpointObject(t, ts.URL, checkpoint.ConfigSafe)

	object := &driver.SDKObjectRequest{
		State:   json.RawMessage(`{"count":1,"last":""}`),
		Version: 2,
		Input: driver.SDKObjectInput{
			Kind: "tick",
		},
	}

	// the checkpoint call fails, so the step goes to the executor in the
	// response and no ObjectReturn is sent.
	out := ops(t, post(t, c, "checkpointed", objectRequest(t, "d", object)))
	require.Len(t, out, 1)
	require.Equal(t, enums.OpcodeStepRun, out[0].Op)
	require.NotEmpty(t, received())
}

func TestInvokeBatchedCheckpointReturnsStepThenObjectReturn(t *testing.T) {
	ts, received := checkpointServer(t, http.StatusOK)
	c := newCheckpointObject(t, ts.URL, &checkpoint.Config{
		BatchSteps: 5,
	})

	object := &driver.SDKObjectRequest{
		State:   json.RawMessage(`{"count":1,"last":""}`),
		Version: 2,
		Input: driver.SDKObjectInput{
			Kind: "tick",
		},
	}

	// the batch is not full when the handler returns, so the step is still
	// in the response and the ObjectReturn comes after it.
	out := ops(t, post(t, c, "checkpointed", objectRequest(t, "d", object)))
	require.Len(t, out, 2)
	require.Equal(t, enums.OpcodeStepRun, out[0].Op)
	require.Equal(t, "count", out[0].Name)
	require.Equal(t, enums.OpcodeObjectReturn, out[1].Op)

	ret, err := out[1].ObjectReturn()
	require.NoError(t, err)
	require.JSONEq(t, `{"count":11,"last":"d"}`, string(ret.State))
	require.Equal(t, object.Version, ret.Version)
	require.Empty(t, received())
}
