package v3

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// jsonKeys returns the top-level keys of a marshaled JSON object.
func jsonKeys(t *testing.T, b []byte) []string {
	t.Helper()
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(b, &raw))
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	return keys
}

func TestSpanJSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 123000000, time.UTC)
	runID := ulid.MustNew(ulid.Timestamp(now), nil)
	in := Span{
		AccountID:    uuid.New(),
		EnvID:        uuid.New(),
		AppID:        uuid.New(),
		AppName:      "my-app",
		FunctionID:   uuid.New(),
		FunctionSlug: "my-fn",
		RunID:        runID,
		RunQueuedAt:  now,
		TraceID:      "trace-1",
		SpanID:       "span-1",
		ParentSpanID: "parent-1",
		Name:         SpanNameStep,
		StartTime:    now,
		EndTime:      now.Add(time.Second),
		Attributes:   json.RawMessage(`{"k":"v"}`),
		Output:       json.RawMessage(`{"ok":true}`),
		Input:        json.RawMessage(`[{"name":"evt"}]`),
	}

	b, err := json.Marshal(in)
	require.NoError(t, err)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(b, &raw))
	require.Equal(t, in.AccountID.String(), raw["account_id"])
	require.Equal(t, in.RunID.String(), raw["run_id"])
	require.NotContains(t, raw, "error")
	require.ElementsMatch(t, []string{
		"account_id", "env_id", "app_id", "app_name", "function_id", "function_slug",
		"run_id", "run_queued_at", "trace_id", "span_id", "parent_span_id", "name",
		"start_time", "end_time", "attributes", "output", "input",
	}, jsonKeys(t, b))

	var out Span
	require.NoError(t, json.Unmarshal(b, &out))
	require.Equal(t, in, out)
}

func TestEventJSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	in := Event{
		AccountID:  uuid.New(),
		EnvID:      uuid.New(),
		InternalID: ulid.MustNew(ulid.Timestamp(now), nil),
		ReceivedAt: now,
		Source:     "api",
		EventID:    "evt-1",
		EventName:  "app/created",
		EventTS:    now,
		EventData:  json.RawMessage(`{"id":1}`),
		EventMeta:  json.RawMessage(`{}`),
		EventV:     "1",
	}

	b, err := json.Marshal(in)
	require.NoError(t, err)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(b, &raw))
	require.Equal(t, in.InternalID.String(), raw["internal_id"])
	require.NotContains(t, raw, "source_id")
	require.ElementsMatch(t, []string{
		"account_id", "env_id", "internal_id", "received_at", "source", "event_id",
		"event_name", "event_ts", "event_data", "event_meta", "event_v",
	}, jsonKeys(t, b))

	var out Event
	require.NoError(t, json.Unmarshal(b, &out))
	require.Equal(t, in, out)
}

func TestRunMetadataJSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	stepID := "step-1"
	stepIdx := 0
	stepAtt := 1
	stepType := "run"
	in := RunMetadata{
		AccountID:    uuid.New(),
		EnvID:        uuid.New(),
		AppID:        uuid.New(),
		AppName:      "my-app",
		FunctionID:   uuid.New(),
		FunctionSlug: "my-fn",
		RunID:        ulid.MustNew(ulid.Timestamp(now), nil),
		RunQueuedAt:  now,
		SpanID:       "span-1",
		Scope:        "step",
		Kind:         "inngest.ai",
		IsUser:       false,
		Values:       json.RawMessage(`{"tokens":42}`),
		CreatedAt:    now,
		StepID:       &stepID,
		StepIndex:    &stepIdx,
		StepAttempt:  &stepAtt,
		StepType:     &stepType,
	}

	b, err := json.Marshal(in)
	require.NoError(t, err)

	// The round trip alone can't catch a renamed/dropped tag since both sides
	// use the same struct, so pin the wire names.
	require.ElementsMatch(t, []string{
		"account_id", "env_id", "app_id", "app_name", "function_id", "function_slug",
		"run_id", "run_queued_at", "span_id", "scope", "kind", "is_user", "values",
		"created_at", "step_id", "step_index", "step_attempt", "step_type",
	}, jsonKeys(t, b))

	var out RunMetadata
	require.NoError(t, json.Unmarshal(b, &out))
	require.Equal(t, in, out)

	// Run-scoped metadata omits nil step fields.
	runScoped := in
	runScoped.StepID = nil
	runScoped.StepIndex = nil
	runScoped.StepAttempt = nil
	runScoped.StepType = nil
	b2, err := json.Marshal(runScoped)
	require.NoError(t, err)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(b2, &raw))
	require.NotContains(t, raw, "step_id")
	require.NotContains(t, raw, "step_index")
	require.NotContains(t, raw, "step_attempt")
	require.NotContains(t, raw, "step_type")
}
