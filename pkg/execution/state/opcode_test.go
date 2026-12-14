package state

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeneratorOpcode_StepType(t *testing.T) {
	t.Run("RunType takes precedence over Op", func(t *testing.T) {
		// OpcodeStepRun with a RunType should return the RunType-derived step type,
		// not StepTypeRun.
		op := GeneratorOpcode{
			Op:   enums.OpcodeStepRun,
			Opts: map[string]any{"type": "step.sendEvent"},
		}
		assert.Equal(t, enums.StepTypeSendEvent, op.StepType())
	})

	t.Run("by RunType", func(t *testing.T) {
		cases := []struct {
			runType  string
			expected enums.StepType
		}{
			{"step.sendEvent", enums.StepTypeSendEvent},
			{"step.sendSignal", enums.StepTypeSendSignal},
			{"step.ai.wrap", enums.StepTypeAiWrap},
			{"step.ai.infer", enums.StepTypeAiInfer},
			{"step.fetch", enums.StepTypeFetch},
			{"step.realtime.publish", enums.StepTypeRealtimePublish},
			{"group.experiment", enums.StepTypeGroupExperiment},
		}
		for _, tc := range cases {
			t.Run(tc.runType, func(t *testing.T) {
				op := GeneratorOpcode{
					Op:   enums.OpcodeStepRun,
					Opts: map[string]any{"type": tc.runType},
				}
				assert.Equal(t, tc.expected, op.StepType())
			})
		}
	})

	t.Run("by Op when no RunType", func(t *testing.T) {
		cases := []struct {
			op       enums.Opcode
			expected enums.StepType
		}{
			{enums.OpcodeStepRun, enums.StepTypeRun},
			{enums.OpcodeStepError, enums.StepTypeRun},
			{enums.OpcodeStepFailed, enums.StepTypeRun},
			{enums.OpcodeSleep, enums.StepTypeSleep},
			{enums.OpcodeWaitForEvent, enums.StepTypeWaitForEvent},
			{enums.OpcodeWaitForSignal, enums.StepTypeWaitForSignal},
			{enums.OpcodeInvokeFunction, enums.StepTypeInvoke},
			{enums.OpcodeGateway, enums.StepTypeFetch},
			{enums.OpcodeAIGateway, enums.StepTypeAiInfer},
		}
		for _, tc := range cases {
			t.Run(tc.op.String(), func(t *testing.T) {
				op := GeneratorOpcode{Op: tc.op}
				assert.Equal(t, tc.expected, op.StepType())
			})
		}
	})

	t.Run("unknown for unhandled opcodes", func(t *testing.T) {
		op := GeneratorOpcode{Op: enums.OpcodeStep}
		assert.Equal(t, enums.StepTypeUnknown, op.StepType())
	})
}

func TestWaitForEventOpts_Expires(t *testing.T) {
	t.Run("accepts duration", func(t *testing.T) {
		opts := WaitForEventOpts{Timeout: "3d"}
		now := time.Now()
		got, err := opts.Expires()
		require.NoError(t, err)
		assert.WithinDuration(t, now.Add(3*24*time.Hour), got, time.Second)
	})

	t.Run("empty timeout returns now", func(t *testing.T) {
		opts := WaitForEventOpts{Timeout: ""}
		got, err := opts.Expires()
		require.NoError(t, err)
		assert.WithinDuration(t, time.Now(), got, time.Second)
	})

	t.Run("accepts a timeout of exactly one leap year", func(t *testing.T) {
		opts := WaitForEventOpts{Timeout: "366d"}
		now := time.Now()
		got, err := opts.Expires()
		require.NoError(t, err)
		assert.WithinDuration(t, now.Add(consts.MaxWaitForEventTimeout), got, time.Second)
	})

	t.Run("rejects a duration beyond one leap year", func(t *testing.T) {
		opts := WaitForEventOpts{Timeout: "367d"}
		_, err := opts.Expires()
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrTimeoutTooLong)
	})

	t.Run("rejects an RFC 3339 timestamp beyond one year", func(t *testing.T) {
		opts := WaitForEventOpts{
			Timeout: time.Now().AddDate(2, 0, 0).Format(time.RFC3339),
		}
		_, err := opts.Expires()
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrTimeoutTooLong)
	})
}

func TestGeneratorOpcode_SleepDuration(t *testing.T) {
	sleepOp := func(duration string) GeneratorOpcode {
		return GeneratorOpcode{
			Op:   enums.OpcodeSleep,
			Opts: map[string]any{"duration": duration},
		}
	}

	t.Run("accepts a duration of exactly one leap year", func(t *testing.T) {
		dur, err := sleepOp("366d").SleepDuration()
		require.NoError(t, err)
		assert.Equal(t, consts.MaxSleepDuration, dur)
	})

	t.Run("rejects a duration beyond one leap year", func(t *testing.T) {
		_, err := sleepOp("367d").SleepDuration()
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrTimeoutTooLong)
	})

	t.Run("rejects a date beyond one year", func(t *testing.T) {
		at := time.Now().AddDate(2, 0, 0).Format(time.RFC3339)
		_, err := sleepOp(at).SleepDuration()
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrTimeoutTooLong)
	})

	t.Run("accepts a date within one year", func(t *testing.T) {
		at := time.Now().Add(30 * 24 * time.Hour)
		dur, err := sleepOp(at.Format(time.RFC3339)).SleepDuration()
		require.NoError(t, err)
		assert.WithinDuration(t, at, time.Now().Add(dur), time.Second)
	})
}

func TestSignalOpts_Expires(t *testing.T) {
	t.Run("accepts duration", func(t *testing.T) {
		opts := SignalOpts{Timeout: "3d"}
		now := time.Now()
		got, err := opts.Expires()
		require.NoError(t, err)
		assert.WithinDuration(t, now.Add(3*24*time.Hour), got, time.Second)
	})

	t.Run("accepts RFC 3339", func(t *testing.T) {
		opts := SignalOpts{Timeout: "2030-01-02T03:04:05Z"}
		want, err := time.Parse(time.RFC3339, "2030-01-02T03:04:05Z")
		require.NoError(t, err)
		got, err := opts.Expires()
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("empty defaults to ~1 year", func(t *testing.T) {
		opts := SignalOpts{}
		now := time.Now()
		got, err := opts.Expires()
		require.NoError(t, err)
		assert.WithinDuration(t, now.AddDate(1, 0, 0), got, time.Second)
	})
}

func TestInvokeFunctionOpts_Expires(t *testing.T) {
	t.Run("accepts duration", func(t *testing.T) {
		opts := InvokeFunctionOpts{Timeout: "3d"}
		now := time.Now()
		got, err := opts.Expires()
		require.NoError(t, err)
		assert.WithinDuration(t, now.Add(3*24*time.Hour), got, time.Second)
	})

	t.Run("accepts RFC 3339", func(t *testing.T) {
		opts := InvokeFunctionOpts{Timeout: "2030-01-02T03:04:05Z"}
		want, err := time.Parse(time.RFC3339, "2030-01-02T03:04:05Z")
		require.NoError(t, err)
		got, err := opts.Expires()
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("empty defaults to ~1 year", func(t *testing.T) {
		opts := InvokeFunctionOpts{}
		now := time.Now()
		got, err := opts.Expires()
		require.NoError(t, err)
		assert.WithinDuration(t, now.AddDate(1, 0, 0), got, time.Second)
	})
}

func TestInvokeFunctionOpts_Validate(t *testing.T) {
	t.Run("accepts nil payload", func(t *testing.T) {
		opts := InvokeFunctionOpts{}
		require.NoError(t, opts.Validate())
	})

	t.Run("accepts valid payload sessions", func(t *testing.T) {
		opts := InvokeFunctionOpts{
			Payload: &event.Event{
				Meta: event.EventMeta{
					Sessions: event.Sessions{"conversation_id": "conversation_1234"},
				},
			},
		}
		require.NoError(t, opts.Validate())
	})

	t.Run("rejects too many payload sessions", func(t *testing.T) {
		opts := InvokeFunctionOpts{
			Payload: &event.Event{
				Meta: event.EventMeta{
					Sessions: event.Sessions{"a": "1", "b": "2", "c": "3", "d": "4", "e": "5", "f": "6"},
				},
			},
		}
		require.EqualError(t, opts.Validate(), "event sessions can include at most 5 entries")
	})
}

func TestDeferAddOpts_Validate(t *testing.T) {
	t.Run("rejects empty FnSlug", func(t *testing.T) {
		opts := DeferAddOpts{Input: json.RawMessage(`{}`)}
		require.Error(t, opts.Validate())
	})

	t.Run("rejects empty Input", func(t *testing.T) {
		opts := DeferAddOpts{FnSlug: "fn"}
		require.Error(t, opts.Validate())
	})

	t.Run("accepts valid opts", func(t *testing.T) {
		opts := DeferAddOpts{FnSlug: "fn", Input: json.RawMessage(`{"k":"v"}`)}
		require.NoError(t, opts.Validate())
	})

	t.Run("rejects Input larger than MaxDeferInputSize", func(t *testing.T) {
		// Build an Input one byte over the limit. Padding is filler — the
		// validator only cares about byte length.
		oversized, _ := json.Marshal(map[string]any{
			"msg": string(bytes.Repeat([]byte("x"), consts.MaxDeferInputSize+1)),
		})
		opts := DeferAddOpts{FnSlug: "fn", Input: json.RawMessage(oversized)}
		err := opts.Validate()
		require.ErrorIs(t, err, ErrDeferInputTooLarge,
			"oversized defer Input must be rejected at validation, not silently stored in Redis")
	})

	t.Run("accepts Input at exactly MaxDeferInputSize", func(t *testing.T) {
		// Boundary: equal-to-limit must pass; only strictly greater fails.
		atLimit, _ := json.Marshal(map[string]any{
			"msg": string(bytes.Repeat([]byte("x"), consts.MaxDeferInputSize-10)),
		})
		require.Equal(t, consts.MaxDeferInputSize, len(atLimit))
		opts := DeferAddOpts{FnSlug: "fn", Input: json.RawMessage(atLimit)}
		require.NoError(t, opts.Validate())
	})

	t.Run("accepts object Meta", func(t *testing.T) {
		opts := DeferAddOpts{
			FnSlug: "fn",
			Input:  json.RawMessage(`{}`),
			Meta:   json.RawMessage(`{"sessions":{"conversation_id":"conversation_1234"}}`),
		}
		require.NoError(t, opts.Validate())
	})

	t.Run("accepts a whole-field sessions tombstone", func(t *testing.T) {
		// `sessions: null` clears every inherited session (RFC 7386). The
		// envelope is still an object, so it must pass the shape check.
		opts := DeferAddOpts{
			FnSlug: "fn",
			Input:  json.RawMessage(`{}`),
			Meta:   json.RawMessage(`{"sessions":null}`),
		}
		require.NoError(t, opts.Validate())
	})

	t.Run("accepts absent and null Meta", func(t *testing.T) {
		// Meta is optional, and a literal `null` is equivalent to absent.
		for _, meta := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(" null ")} {
			opts := DeferAddOpts{FnSlug: "fn", Input: json.RawMessage(`{}`), Meta: meta}
			require.NoError(t, opts.Validate(), "Meta %q must be treated as absent", meta)
		}
	})

	t.Run("rejects non-object Meta", func(t *testing.T) {
		// Valid JSON that isn't an object would persist fine and then fail to
		// unmarshal into event.EventMeta at finalize, where the only remaining
		// outcome is silently dropping the deferred run. Reject at op receipt so
		// it becomes a soft rejection the caller can see.
		for _, meta := range []string{`3`, `"sessions"`, `[{"sessions":{}}]`, `true`} {
			opts := DeferAddOpts{
				FnSlug: "fn",
				Input:  json.RawMessage(`{}`),
				Meta:   json.RawMessage(meta),
			}
			require.ErrorIs(t, opts.Validate(), ErrDeferMetaInvalid,
				"non-object Meta %s must be rejected at validation, not dropped at finalize", meta)
		}
	})

	t.Run("rejects Meta larger than MaxEventMetaSize", func(t *testing.T) {
		oversized, _ := json.Marshal(map[string]any{
			"sessions": map[string]string{"k": string(bytes.Repeat([]byte("x"), consts.MaxEventMetaSize))},
		})
		opts := DeferAddOpts{
			FnSlug: "fn",
			Input:  json.RawMessage(`{}`),
			Meta:   json.RawMessage(oversized),
		}
		require.ErrorIs(t, opts.Validate(), ErrDeferMetaTooLarge,
			"Meta is persisted unparsed until finalize, so the byte cap is its only bound")
	})

	t.Run("accepts Meta at exactly MaxEventMetaSize", func(t *testing.T) {
		// Boundary: equal-to-limit must pass; only strictly greater fails.
		envelope := `{"sessions":{"k":""}}`
		atLimit := json.RawMessage(`{"sessions":{"k":"` +
			string(bytes.Repeat([]byte("x"), consts.MaxEventMetaSize-len(envelope))) + `"}}`)
		require.Equal(t, consts.MaxEventMetaSize, len(atLimit))
		opts := DeferAddOpts{
			FnSlug: "fn",
			Input:  json.RawMessage(`{}`),
			Meta:   json.RawMessage(atLimit),
		}
		require.NoError(t, opts.Validate())
	})
}

// TestInvokeFunctionOptsPreservesSessionNulls pins that RFC 7386 null
// tombstones on the invoke payload survive decoding into InvokeFunctionOpts.
//
// GeneratorOpcode.Opts is `any`, so UnmarshalAny round-trips through a generic
// map where a JSON null stays nil and re-marshals as null, reaching
// EventMeta.UnmarshalJSON intact. A typed intermediate would silently drop the
// tombstones — EventMeta holds them in unexported fields and has no
// MarshalJSON — which would both break clearing and understate the executor's
// session adoption metric.
func TestInvokeFunctionOptsPreservesSessionNulls(t *testing.T) {
	cases := []struct {
		name        string
		sessions    string
		wantNulling bool
	}{
		{name: "per-key tombstone", sessions: `{"conv_id":null}`, wantNulling: true},
		{name: "whole-field null", sessions: `null`, wantNulling: true},
		{name: "concrete keys only", sessions: `{"conv_id":"123"}`, wantNulling: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)

			// Decode the SDK's opcode the way the executor does: into the
			// generic `Opts any` field, then through InvokeFunctionOpts.
			raw := `{"op":"InvokeFunction","id":"1","opts":{"function_id":"fn",` +
				`"payload":{"name":"evt","meta":{"sessions":` + tc.sessions +
				`,"propagated_sessions":{"conv_id":"inherited"}}}}}`
			var gen GeneratorOpcode
			r.NoError(json.Unmarshal([]byte(raw), &gen))

			opts, err := gen.InvokeFunctionOpts()
			r.NoError(err)
			r.NotNil(opts.Payload)

			res := opts.Payload.Meta.ResolveSessions()
			r.Equal(tc.wantNulling, res.Nulling)
			r.True(res.Propagated)
			if tc.wantNulling {
				r.NotContains(opts.Payload.Meta.Sessions, "conv_id",
					"the inherited key is cut by the tombstone")
			}
		})
	}
}

func TestGeneratorOpcode_SetOpt(t *testing.T) {
	// Interpolating a waitForEvent `if` must keep the SDK's other opts.
	raw := `{"if":"async.data.id == event.data.id","stackLine":"fn.ts:12","parallelMode":"race"}`
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &decoded))

	for _, opts := range []any{[]byte(raw), decoded} {
		op := GeneratorOpcode{Op: enums.OpcodeWaitForEvent, Opts: opts}
		require.NoError(t, op.SetOpt("if", "async.data.id == 'u_1'"))
		assert.Equal(t, map[string]any{
			"if":           "async.data.id == 'u_1'",
			"stackLine":    "fn.ts:12",
			"parallelMode": "race",
		}, op.Opts)
	}

	empty := GeneratorOpcode{}
	require.NoError(t, empty.SetOpt("if", "true"))
	assert.Equal(t, map[string]any{"if": "true"}, empty.Opts)
}

func TestGenericOptsMalformedSpanKeepsStackLine(t *testing.T) {
	var opts GenericOpts
	require.NoError(t, opts.UnmarshalAny([]byte(`{"stackLine":"fn.ts:1","span":"nope","origin":1}`)))
	assert.Equal(t, "fn.ts:1", opts.StackLine)
	assert.Empty(t, opts.Span.Value)
	assert.Empty(t, opts.Origin.Value)
}

func TestGeneratorOpcode_ObjectReturn(t *testing.T) {
	t.Run("decodes the data", func(t *testing.T) {
		op := GeneratorOpcode{
			Op:   enums.OpcodeObjectReturn,
			ID:   "hash",
			Name: "object",
			Data: json.RawMessage(`{
				"state": {"n": 1},
				"version": 7,
				"wake": {"id": "soak", "after": "30s"},
				"end": false,
				"subscribe": [{"id": "pr-review", "event": "github/pr.reviewed", "if": "event.data.pr == 123", "ttl": "7d"}],
				"unsubscribe": ["stale"]
			}`),
		}

		ret, err := op.ObjectReturn()
		require.NoError(t, err)
		require.JSONEq(t, `{"n": 1}`, string(ret.State))
		require.Equal(t, int64(7), ret.Version)
		require.Equal(t, &ObjectWake{
			ID:    "soak",
			After: "30s",
		}, ret.Wake)
		require.False(t, ret.End)
		require.Equal(t, []ObjectSubscribe{
			{
				ID:    "pr-review",
				Event: "github/pr.reviewed",
				If:    "event.data.pr == 123",
				TTL:   "7d",
			},
		}, ret.Subscribe)
		require.Equal(t, []string{"stale"}, ret.Unsubscribe)
	})

	t.Run("minimal data with a null state", func(t *testing.T) {
		op := GeneratorOpcode{
			Op:   enums.OpcodeObjectReturn,
			Data: json.RawMessage(`{"state": null, "version": 0, "end": true}`),
		}
		ret, err := op.ObjectReturn()
		require.NoError(t, err)
		require.Equal(t, int64(0), ret.Version)
		require.True(t, ret.End)
		require.Nil(t, ret.Wake)
		require.Empty(t, ret.Subscribe)
		require.Empty(t, ret.Unsubscribe)
	})

	t.Run("rejects a missing state key", func(t *testing.T) {
		op := GeneratorOpcode{
			Op:   enums.OpcodeObjectReturn,
			Data: json.RawMessage(`{"version": 1, "end": true}`),
		}
		_, err := op.ObjectReturn()
		require.Error(t, err)
		require.Contains(t, err.Error(), "missing the state key")
	})

	t.Run("rejects a missing version key", func(t *testing.T) {
		op := GeneratorOpcode{
			Op:   enums.OpcodeObjectReturn,
			Data: json.RawMessage(`{"state": null, "end": true}`),
		}
		_, err := op.ObjectReturn()
		require.Error(t, err)
		require.Contains(t, err.Error(), "missing the version key")
	})

	t.Run("round trips through json", func(t *testing.T) {
		in := ObjectReturn{
			State:   json.RawMessage(`{"n":1}`),
			Version: 42,
			Wake: &ObjectWake{
				ID:    "soak",
				After: "30s",
			},
		}
		byt, err := json.Marshal(in)
		require.NoError(t, err)
		require.JSONEq(t, `{"state":{"n":1},"version":42,"wake":{"id":"soak","after":"30s"},"end":false}`, string(byt))

		op := GeneratorOpcode{
			Op:   enums.OpcodeObjectReturn,
			Data: byt,
		}
		out, err := op.ObjectReturn()
		require.NoError(t, err)
		require.Equal(t, int64(42), out.Version)
	})

	t.Run("rejects other opcodes", func(t *testing.T) {
		op := GeneratorOpcode{
			Op:   enums.OpcodeStepRun,
			Data: json.RawMessage(`{"state": {}}`),
		}
		_, err := op.ObjectReturn()
		require.Error(t, err)
		require.Contains(t, err.Error(), "StepRun")
	})

	t.Run("rejects invalid data", func(t *testing.T) {
		op := GeneratorOpcode{
			Op:   enums.OpcodeObjectReturn,
			Data: json.RawMessage(`not json`),
		}
		_, err := op.ObjectReturn()
		require.Error(t, err)
	})
}
