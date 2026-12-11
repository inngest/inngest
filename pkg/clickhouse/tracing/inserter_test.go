package tracing

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type recordedBatch struct {
	ctx    context.Context
	query  string
	rows   [][]any
	sent   bool
	closed bool

	appendErr error
	sendErr   error
}

type mockBatch struct {
	driver.Batch
	rec *recordedBatch
}

func (b *mockBatch) Append(v ...any) error {
	if b.rec.appendErr != nil {
		return b.rec.appendErr
	}
	row := make([]any, len(v))
	copy(row, v)
	b.rec.rows = append(b.rec.rows, row)
	return nil
}

func (b *mockBatch) Send() error {
	if b.rec.sendErr != nil {
		return b.rec.sendErr
	}
	b.rec.sent = true
	return nil
}

func (b *mockBatch) Close() error {
	b.rec.closed = true
	return nil
}

type mockRow struct {
	driver.Row
	val uint64
	err error
}

func (r mockRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) > 0 {
		if p, ok := dest[0].(*uint64); ok {
			*p = r.val
		}
	}
	return nil
}

func (r mockRow) Err() error { return r.err }

type recordedQuery struct {
	ctx   context.Context
	query string
	args  []any
}

type mockConn struct {
	driver.Conn

	mu            sync.Mutex
	batches       []*recordedBatch
	prepareErr    error
	appendErr     error
	sendErr       error
	execCalls     []string
	execRecords   []recordedQuery
	execErrs      []error
	queryRowCalls []recordedQuery
	queryRowCount uint64
	queryRowErr   error
}

func (c *mockConn) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prepareErr != nil {
		return nil, c.prepareErr
	}
	rec := &recordedBatch{
		ctx:       ctx,
		query:     query,
		appendErr: c.appendErr,
		sendErr:   c.sendErr,
	}
	c.batches = append(c.batches, rec)
	return &mockBatch{rec: rec}, nil
}

func (c *mockConn) Exec(ctx context.Context, query string, args ...any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := len(c.execCalls)
	c.execCalls = append(c.execCalls, query)
	c.execRecords = append(c.execRecords, recordedQuery{ctx: ctx, query: query, args: append([]any(nil), args...)})
	if idx < len(c.execErrs) {
		return c.execErrs[idx]
	}
	return nil
}

func (c *mockConn) QueryRow(ctx context.Context, query string, args ...any) driver.Row {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queryRowCalls = append(c.queryRowCalls, recordedQuery{ctx: ctx, query: query, args: append([]any(nil), args...)})
	return mockRow{val: c.queryRowCount, err: c.queryRowErr}
}

// extractClickHouseSettings inspects the context chain for clickhouse.QueryOptions
// settings so tests can assert exact async_insert settings without internal access.
func extractClickHouseSettings(ctx context.Context) (clickhouse.Settings, bool) {
	v := reflect.ValueOf(ctx)
	for v.IsValid() {
		if v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return nil, false
			}
			v = v.Elem()
			continue
		}
		if v.Kind() != reflect.Struct {
			return nil, false
		}
		valField := v.FieldByName("val")
		if valField.IsValid() && valField.Kind() == reflect.Interface && !valField.IsNil() {
			inner := valField.Elem()
			if inner.Type() == reflect.TypeOf(clickhouse.QueryOptions{}) {
				settingsField := inner.FieldByName("settings")
				if settingsField.IsValid() && settingsField.Kind() == reflect.Map {
					out := make(clickhouse.Settings, settingsField.Len())
					iter := settingsField.MapRange()
					for iter.Next() {
						val := iter.Value().Elem()
						switch val.Kind() {
						case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
							out[iter.Key().String()] = int(val.Int())
						case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
							out[iter.Key().String()] = val.Uint()
						case reflect.Bool:
							out[iter.Key().String()] = val.Bool()
						case reflect.String:
							out[iter.Key().String()] = val.String()
						default:
							out[iter.Key().String()] = val.Kind().String()
						}
					}
					return out, true
				}
			}
		}
		parent := v.FieldByName("Context")
		if !parent.IsValid() {
			return nil, false
		}
		v = parent
	}
	return nil, false
}

func TestClickHouseInserter_EmptyBatches(t *testing.T) {
	conn := &mockConn{}
	ins := NewClickHouseInserter(conn)
	ctx := context.Background()

	require.NoError(t, ins.InsertSpans(ctx, nil))
	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{}))
	require.NoError(t, ins.InsertRunMetadata(ctx, nil))
	require.NoError(t, ins.InsertRunMetadata(ctx, []tracingv3.RunMetadata{}))
	require.NoError(t, ins.InsertEvents(ctx, nil))
	require.NoError(t, ins.InsertEvents(ctx, []tracingv3.Event{}))
	require.Empty(t, conn.batches)
}

func TestClickHouseInserter_InsertSpans(t *testing.T) {
	conn := &mockConn{}
	ins := NewClickHouseInserter(conn)

	est := time.FixedZone("EST", -5*3600)
	queued := time.Date(2026, 12, 9, 12, 0, 0, 123_000_000, est)
	start := time.Date(2026, 12, 9, 12, 0, 1, 0, est)
	end := time.Date(2026, 12, 9, 12, 0, 2, 500_000_000, est)

	acctID := uuid.New()
	envID := uuid.New()
	appID := uuid.New()
	fnID := uuid.New()
	runID := ulid.Make()

	spans := []tracingv3.Span{
		{
			AccountID:    acctID,
			EnvID:        envID,
			AppID:        appID,
			AppName:      "orders-app",
			FunctionID:   fnID,
			FunctionSlug: "orders-app-process",
			RunID:        runID,
			RunQueuedAt:  queued,
			TraceID:      "trace-1",
			SpanID:       "span-root",
			ParentSpanID: "",
			Name:         "executor.run",
			StartTime:    start,
			EndTime:      end,
			Attributes:   json.RawMessage(`{"_inngest.dynamic.status":"Completed","count":3,"ignored":null}`),
			Input:        json.RawMessage(`[{"name":"order/created","data":{"id":1}}]`),
			Output:       json.RawMessage(`{"ok":true}`),
			Error:        nil,
		},
		{
			AccountID:    acctID,
			EnvID:        envID,
			AppID:        appID,
			AppName:      "orders-app",
			FunctionID:   fnID,
			FunctionSlug: "orders-app-process",
			RunID:        runID,
			RunQueuedAt:  queued,
			TraceID:      "trace-1",
			SpanID:       "span-child",
			ParentSpanID: "span-root",
			Name:         "executor.step",
			StartTime:    start,
			EndTime:      end,
			Attributes:   json.RawMessage(`{"_inngest.app.name":"override-app"}`),
			Error:        json.RawMessage(`{"message":"boom"}`),
		},
	}

	require.NoError(t, ins.InsertSpans(context.Background(), spans))
	require.Len(t, conn.batches, 1)

	b := conn.batches[0]
	require.Equal(t,
		"INSERT INTO run_trace_spans (account_id, env_id, run_id, run_queued_at, app_id, function_id, trace_id, span_id, parent_span_id, name, start_time, end_time, attributes, input, output, error)",
		b.query,
	)
	require.NotContains(t, b.query, "_v3")
	require.True(t, b.sent)
	require.True(t, b.closed)
	require.Len(t, b.rows, 2)

	// Row 0: root span
	row0 := b.rows[0]
	require.Len(t, row0, 16)
	require.Equal(t, acctID, row0[0])
	require.Equal(t, envID, row0[1])
	require.Equal(t, runID.String(), row0[2])
	require.Equal(t, queued.UTC(), row0[3])
	require.Equal(t, time.UTC, row0[3].(time.Time).Location())
	require.Equal(t, appID, row0[4])
	require.Equal(t, fnID, row0[5])
	require.Equal(t, "trace-1", row0[6])
	require.Equal(t, "span-root", row0[7])
	parent0, ok := row0[8].(*string)
	require.True(t, ok)
	require.Nil(t, parent0)
	require.Equal(t, "executor.run", row0[9])
	require.Equal(t, start.UTC(), row0[10])
	require.Equal(t, time.UTC, row0[10].(time.Time).Location())
	require.Equal(t, end.UTC(), row0[11])
	require.Equal(t, time.UTC, row0[11].(time.Time).Location())
	require.Equal(t, map[string]string{
		"_inngest.dynamic.status": "Completed",
		"count":                   "3",
		"_inngest.app.name":       "orders-app",
		"_inngest.function.slug":  "orders-app-process",
	}, row0[12])
	inStr, ok := row0[13].(*string)
	require.True(t, ok)
	require.NotNil(t, inStr)
	require.Equal(t, `[{"name":"order/created","data":{"id":1}}]`, *inStr)
	outStr, ok := row0[14].(*string)
	require.True(t, ok)
	require.NotNil(t, outStr)
	require.Equal(t, `{"ok":true}`, *outStr)
	errStr0, ok := row0[15].(*string)
	require.True(t, ok)
	require.Nil(t, errStr0)

	// Row 1: child span
	row1 := b.rows[1]
	require.Len(t, row1, 16)
	parent1, ok := row1[8].(*string)
	require.True(t, ok)
	require.NotNil(t, parent1)
	require.Equal(t, "span-root", *parent1)
	require.Equal(t, map[string]string{
		"_inngest.app.name":      "override-app",
		"_inngest.function.slug": "orders-app-process",
	}, row1[12])
	inStr1, ok := row1[13].(*string)
	require.True(t, ok)
	require.Nil(t, inStr1)
	outStr1, ok := row1[14].(*string)
	require.True(t, ok)
	require.Nil(t, outStr1)
	errStr1, ok := row1[15].(*string)
	require.True(t, ok)
	require.NotNil(t, errStr1)
	require.Equal(t, `{"message":"boom"}`, *errStr1)
}

func TestClickHouseInserter_InsertRunMetadata(t *testing.T) {
	conn := &mockConn{}
	ins := NewClickHouseInserter(conn)

	est := time.FixedZone("EST", -5*3600)
	queued := time.Date(2026, 12, 9, 10, 0, 0, 0, est)
	created := time.Date(2026, 12, 9, 10, 0, 5, 0, est)

	acctID := uuid.New()
	envID := uuid.New()
	appID := uuid.New()
	fnID := uuid.New()
	runID := ulid.Make()
	stepID := "fetch-user"
	stepType := "StepRun"
	stepIdx := 2
	stepAttempt := 1

	entries := []tracingv3.RunMetadata{
		{
			AccountID:    acctID,
			EnvID:        envID,
			AppID:        appID,
			AppName:      "orders-app",
			FunctionID:   fnID,
			FunctionSlug: "orders-app-process",
			RunID:        runID,
			RunQueuedAt:  queued,
			SpanID:       "span-1",
			Scope:        "step",
			Kind:         "userland.metrics",
			IsUser:       true,
			Values:       json.RawMessage(`{"tokens":123,"note":null}`),
			CreatedAt:    created,
			StepID:       &stepID,
			StepIndex:    &stepIdx,
			StepAttempt:  &stepAttempt,
			StepType:     &stepType,
		},
		{
			AccountID:   acctID,
			EnvID:       envID,
			AppID:       appID,
			FunctionID:  fnID,
			RunID:       runID,
			RunQueuedAt: queued,
			SpanID:      "span-run",
			Scope:       "run",
			Kind:        "inngest.ai",
			IsUser:      false,
			Values:      nil,
			CreatedAt:   created,
		},
	}

	require.NoError(t, ins.InsertRunMetadata(context.Background(), entries))
	require.Len(t, conn.batches, 1)

	b := conn.batches[0]
	require.Equal(t,
		"INSERT INTO run_metadata (account_id, env_id, app_id, function_id, app_name, function_slug, run_id, run_queued_at, span_id, scope, kind, is_user, values, created_at, step_id, step_index, step_attempt, step_type)",
		b.query,
	)
	require.NotContains(t, b.query, "_v3")
	require.True(t, b.sent)
	require.True(t, b.closed)
	require.Len(t, b.rows, 2)

	row0 := b.rows[0]
	require.Len(t, row0, 18)
	require.Equal(t, acctID, row0[0])
	require.Equal(t, envID, row0[1])
	require.Equal(t, appID, row0[2])
	require.Equal(t, fnID, row0[3])
	require.Equal(t, "orders-app", row0[4])
	require.Equal(t, "orders-app-process", row0[5])
	require.Equal(t, runID.String(), row0[6])
	require.Equal(t, queued.UTC(), row0[7])
	require.Equal(t, time.UTC, row0[7].(time.Time).Location())
	require.Equal(t, "span-1", row0[8])
	require.Equal(t, "step", row0[9])
	require.Equal(t, "userland.metrics", row0[10])
	require.Equal(t, true, row0[11])
	require.Equal(t, `{"tokens":123,"note":null}`, row0[12])
	require.Equal(t, created.UTC(), row0[13])
	require.Equal(t, time.UTC, row0[13].(time.Time).Location())
	require.Equal(t, &stepID, row0[14])
	idxPtr, ok := row0[15].(*int32)
	require.True(t, ok)
	require.NotNil(t, idxPtr)
	require.Equal(t, int32(2), *idxPtr)
	attPtr, ok := row0[16].(*int32)
	require.True(t, ok)
	require.NotNil(t, attPtr)
	require.Equal(t, int32(1), *attPtr)
	require.Equal(t, &stepType, row0[17])

	row1 := b.rows[1]
	require.Len(t, row1, 18)
	require.Equal(t, "{}", row1[12])
	require.Nil(t, row1[14].(*string))
	require.Nil(t, row1[15].(*int32))
	require.Nil(t, row1[16].(*int32))
	require.Nil(t, row1[17].(*string))
}

func TestClickHouseInserter_InsertEvents(t *testing.T) {
	conn := &mockConn{}
	ins := NewClickHouseInserter(conn)

	acctID := uuid.New()
	envID := uuid.New()
	id1 := ulid.Make()
	id2 := ulid.Make()
	srcID := "src-123"
	recv := time.Date(2026, 12, 9, 15, 30, 0, 456_000_000, time.UTC)
	evTS := time.Date(2026, 12, 9, 15, 29, 59, 789_000_000, time.UTC)

	events := []tracingv3.Event{
		{
			AccountID:  acctID,
			EnvID:      envID,
			InternalID: id1,
			ReceivedAt: recv,
			Source:     "api",
			SourceID:   &srcID,
			EventID:    "evt-1",
			EventName:  "order/created",
			EventTS:    evTS,
			EventData:  json.RawMessage(`{"amount":99}`),
			EventMeta:  json.RawMessage(`{"trace":"abc"}`),
			EventV:     "2026-01-01.1",
		},
		{
			AccountID:  acctID,
			EnvID:      envID,
			InternalID: id2,
			ReceivedAt: recv,
			Source:     "webhook",
			SourceID:   nil,
			EventID:    "evt-2",
			EventName:  "order/paid",
			EventTS:    evTS,
			EventData:  nil,
			EventMeta:  json.RawMessage("   "),
			EventV:     "",
		},
	}

	require.NoError(t, ins.InsertEvents(context.Background(), events))
	require.Len(t, conn.batches, 1)

	b := conn.batches[0]
	require.Equal(t,
		"INSERT INTO events (internal_id, account_id, workspace_id, ingest_source, ingest_source_id, received_at, event_id, event_name, event_data, event_user_encrypted, event_v, event_ts, metadata)",
		b.query,
	)
	require.True(t, b.sent)
	require.True(t, b.closed)
	require.Len(t, b.rows, 2)

	row0 := b.rows[0]
	require.Len(t, row0, 13)
	require.Equal(t, id1.String(), row0[0])
	require.Equal(t, acctID, row0[1])
	require.Equal(t, envID, row0[2])
	require.Equal(t, "api", row0[3])
	require.Equal(t, "src-123", row0[4])
	require.Equal(t, recv.UnixMilli(), row0[5])
	require.Equal(t, "evt-1", row0[6])
	require.Equal(t, "order/created", row0[7])
	require.Equal(t, `{"amount":99}`, row0[8])
	require.Equal(t, "", row0[9])
	require.Equal(t, "2026-01-01.1", row0[10])
	require.Equal(t, evTS.UnixMilli(), row0[11])
	require.Equal(t, `{"trace":"abc"}`, row0[12])

	row1 := b.rows[1]
	require.Len(t, row1, 13)
	require.Equal(t, id2.String(), row1[0])
	require.Equal(t, "", row1[4])
	require.Equal(t, "{}", row1[8])
	require.Equal(t, "", row1[9])
	require.Equal(t, "{}", row1[12])
}

func TestClickHouseInserter_WithAsyncInsert(t *testing.T) {
	span := tracingv3.Span{RunID: ulid.Make(), SpanID: "s1"}
	meta := tracingv3.RunMetadata{RunID: ulid.Make(), SpanID: "s1"}
	ev := tracingv3.Event{InternalID: ulid.Make()}

	t.Run("disabled by default", func(t *testing.T) {
		conn := &mockConn{}
		ins := NewClickHouseInserter(conn)
		baseCtx := context.Background()

		require.NoError(t, ins.InsertSpans(baseCtx, []tracingv3.Span{span}))
		require.NoError(t, ins.InsertRunMetadata(baseCtx, []tracingv3.RunMetadata{meta}))
		require.NoError(t, ins.InsertEvents(baseCtx, []tracingv3.Event{ev}))
		require.Len(t, conn.batches, 3)

		for _, b := range conn.batches {
			_, ok := extractClickHouseSettings(b.ctx)
			require.False(t, ok)
		}
	})

	t.Run("enabled attaches async_insert settings", func(t *testing.T) {
		conn := &mockConn{}
		ins := NewClickHouseInserter(conn, WithAsyncInsert(true))
		baseCtx := context.Background()

		require.NoError(t, ins.InsertSpans(baseCtx, []tracingv3.Span{span}))
		require.NoError(t, ins.InsertRunMetadata(baseCtx, []tracingv3.RunMetadata{meta}))
		require.NoError(t, ins.InsertEvents(baseCtx, []tracingv3.Event{ev}))
		require.Len(t, conn.batches, 3)

		for _, b := range conn.batches {
			settings, ok := extractClickHouseSettings(b.ctx)
			require.True(t, ok)
			require.Equal(t, 1, settings["async_insert"])
			require.Equal(t, 1, settings["wait_for_async_insert"])
		}
	})
}

func TestClickHouseInserter_Close(t *testing.T) {
	ins := NewClickHouseInserter(&mockConn{})
	require.NoError(t, ins.Close())

	called := false
	wantErr := errors.New("close failed")
	insWithHook := NewClickHouseInserter(&mockConn{}, WithCloseFunc(func() error {
		called = true
		return wantErr
	}))
	require.ErrorIs(t, insWithHook.Close(), wantErr)
	require.True(t, called)
}

func TestClickHouseInserter_Errors(t *testing.T) {
	ctx := context.Background()

	t.Run("malformed input/output/error JSON passes through verbatim as Nullable(String)", func(t *testing.T) {
		conn := &mockConn{}
		ins := NewClickHouseInserter(conn)
		err := ins.InsertSpans(ctx, []tracingv3.Span{
			{
				RunID:  ulid.Make(),
				SpanID: "s-malformed-payloads",
				Input:  json.RawMessage(`{bad-in`),
				Output: json.RawMessage(`{bad-out`),
				Error:  json.RawMessage(`{bad-err`),
			},
		})
		require.NoError(t, err)
		require.Len(t, conn.batches, 1)
		require.Len(t, conn.batches[0].rows, 1)

		row := conn.batches[0].rows[0]
		inStr, ok := row[13].(*string)
		require.True(t, ok)
		require.NotNil(t, inStr)
		require.Equal(t, `{bad-in`, *inStr)

		outStr, ok := row[14].(*string)
		require.True(t, ok)
		require.NotNil(t, outStr)
		require.Equal(t, `{bad-out`, *outStr)

		errStr, ok := row[15].(*string)
		require.True(t, ok)
		require.NotNil(t, errStr)
		require.Equal(t, `{bad-err`, *errStr)
	})

	t.Run("malformed attributes skips bad row without dropping batch", func(t *testing.T) {
		conn := &mockConn{}
		ins := NewClickHouseInserter(conn)
		err := ins.InsertSpans(ctx, []tracingv3.Span{
			{RunID: ulid.Make(), SpanID: "s-bad-attrs", Attributes: json.RawMessage(`{bad`)},
			{RunID: ulid.Make(), SpanID: "s-good", Attributes: json.RawMessage(`{"ok":"yes"}`)},
		})
		require.NoError(t, err)
		require.Len(t, conn.batches, 1)
		require.True(t, conn.batches[0].sent)
		require.Len(t, conn.batches[0].rows, 1)
		require.Equal(t, "s-good", conn.batches[0].rows[0][7])
	})

	t.Run("batch with only malformed attributes returns nil without PrepareBatch", func(t *testing.T) {
		conn := &mockConn{}
		ins := NewClickHouseInserter(conn)
		err := ins.InsertSpans(ctx, []tracingv3.Span{
			{RunID: ulid.Make(), SpanID: "s-bad-only", Attributes: json.RawMessage(`{bad`)},
		})
		require.NoError(t, err)
		require.Empty(t, conn.batches)
	})

	t.Run("PrepareBatch error", func(t *testing.T) {
		want := errors.New("prepare boom")
		conn := &mockConn{prepareErr: want}
		ins := NewClickHouseInserter(conn)

		require.ErrorIs(t, ins.InsertSpans(ctx, []tracingv3.Span{{}}), want)
		require.ErrorIs(t, ins.InsertRunMetadata(ctx, []tracingv3.RunMetadata{{}}), want)
		require.ErrorIs(t, ins.InsertEvents(ctx, []tracingv3.Event{{}}), want)
	})

	t.Run("Append error closes batch without sending", func(t *testing.T) {
		want := errors.New("append boom")
		conn := &mockConn{appendErr: want}
		ins := NewClickHouseInserter(conn)

		require.ErrorIs(t, ins.InsertSpans(ctx, []tracingv3.Span{{}}), want)
		require.ErrorIs(t, ins.InsertRunMetadata(ctx, []tracingv3.RunMetadata{{}}), want)
		require.ErrorIs(t, ins.InsertEvents(ctx, []tracingv3.Event{{}}), want)
		require.Len(t, conn.batches, 3)
		for _, b := range conn.batches {
			require.False(t, b.sent)
			require.True(t, b.closed)
		}
	})

	t.Run("Send error closes batch", func(t *testing.T) {
		want := errors.New("send boom")
		conn := &mockConn{sendErr: want}
		ins := NewClickHouseInserter(conn)

		require.ErrorIs(t, ins.InsertSpans(ctx, []tracingv3.Span{{}}), want)
		require.ErrorIs(t, ins.InsertRunMetadata(ctx, []tracingv3.RunMetadata{{}}), want)
		require.ErrorIs(t, ins.InsertEvents(ctx, []tracingv3.Event{{}}), want)
		require.Len(t, conn.batches, 3)
		for _, b := range conn.batches {
			require.False(t, b.sent)
			require.True(t, b.closed)
		}
	})
}

func TestClickHouseInserter_Concurrent(t *testing.T) {
	conn := &mockConn{}
	ins := NewClickHouseInserter(conn, WithAsyncInsert(true))
	ctx := context.Background()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{{RunID: ulid.Make(), SpanID: "s"}}))
		}()
		go func() {
			defer wg.Done()
			require.NoError(t, ins.InsertRunMetadata(ctx, []tracingv3.RunMetadata{{RunID: ulid.Make(), SpanID: "s"}}))
		}()
		go func() {
			defer wg.Done()
			require.NoError(t, ins.InsertEvents(ctx, []tracingv3.Event{{InternalID: ulid.Make()}}))
		}()
	}
	wg.Wait()
	require.Len(t, conn.batches, 24)
}
