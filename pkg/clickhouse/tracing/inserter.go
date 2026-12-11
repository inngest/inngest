package tracing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
)

const (
	insertSpansSQL = "INSERT INTO run_trace_spans (account_id, env_id, run_id, run_queued_at, app_id, function_id, trace_id, span_id, parent_span_id, name, start_time, end_time, attributes, input, output, error)"

	insertRunMetadataSQL = "INSERT INTO run_metadata (account_id, env_id, app_id, function_id, app_name, function_slug, run_id, run_queued_at, span_id, scope, kind, is_user, values, created_at, step_id, step_index, step_attempt, step_type)"

	insertEventsSQL = "INSERT INTO events (internal_id, account_id, workspace_id, ingest_source, ingest_source_id, received_at, event_id, event_name, event_data, event_user_encrypted, event_v, event_ts, metadata)"
)

var _ tracingv3.Inserter = (*ClickHouseInserter)(nil)

// InserterOption configures a ClickHouseInserter.
type InserterOption func(*ClickHouseInserter)

// WithAsyncInsert enables ClickHouse server-side async inserts (with
// wait_for_async_insert=1) on all batch writes, intended for ClickHouse Cloud.
func WithAsyncInsert(enabled bool) InserterOption {
	return func(i *ClickHouseInserter) {
		i.asyncInsert = enabled
	}
}

// WithCloseFunc sets an optional close hook invoked by ClickHouseInserter.Close.
// When omitted, Close is a no-op (for callers that own conn).
func WithCloseFunc(fn func() error) InserterOption {
	return func(i *ClickHouseInserter) {
		i.closeFn = fn
	}
}

// ClickHouseInserter persists batches of trace v3 spans, events, and run
// metadata to ClickHouse via clickhouse-go/v2 native batches. It is safe for
// concurrent use across methods.
type ClickHouseInserter struct {
	conn        driver.Conn
	asyncInsert bool
	closeFn     func() error
}

// NewClickHouseInserter constructs a ClickHouseInserter writing to conn.
func NewClickHouseInserter(conn driver.Conn, opts ...InserterOption) *ClickHouseInserter {
	ins := &ClickHouseInserter{
		conn: conn,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(ins)
		}
	}
	return ins
}

// Close invokes the configured close hook if any, or is a no-op when the caller
// owns the underlying connection.
func (i *ClickHouseInserter) Close() error {
	if i.closeFn != nil {
		return i.closeFn()
	}
	return nil
}

func (i *ClickHouseInserter) insertContext(ctx context.Context) context.Context {
	if !i.asyncInsert {
		return ctx
	}
	return clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"async_insert":          1,
		"wait_for_async_insert": 1,
	}))
}

// InsertSpans writes a batch of trace v3 spans to run_trace_spans.
func (i *ClickHouseInserter) InsertSpans(ctx context.Context, spans []tracingv3.Span) error {
	if len(spans) == 0 {
		return nil
	}

	type encodedSpan struct {
		span   tracingv3.Span
		attrs  map[string]string
		input  *string
		output *string
		errVal *string
	}
	encoded := make([]encodedSpan, 0, len(spans))
	for _, s := range spans {
		attrs, err := AttributesToMap(s.Attributes, s.AppName, s.FunctionSlug)
		if err != nil {
			slog.WarnContext(ctx, "skipping clickhouse span with invalid attributes",
				"run_id", s.RunID.String(),
				"span_id", s.SpanID,
				"error", err,
			)
			continue
		}
		encoded = append(encoded, encodedSpan{
			span:   s,
			attrs:  attrs,
			input:  NullableJSONString(s.Input),
			output: NullableJSONString(s.Output),
			errVal: NullableJSONString(s.Error),
		})
	}
	if len(encoded) == 0 {
		return nil
	}

	batch, err := i.conn.PrepareBatch(i.insertContext(ctx), insertSpansSQL)
	if err != nil {
		return fmt.Errorf("prepare run_trace_spans batch: %w", err)
	}
	defer func() { _ = batch.Close() }()

	for idx, enc := range encoded {
		s := enc.span
		var parentSpanID *string
		if s.ParentSpanID != "" {
			p := s.ParentSpanID
			parentSpanID = &p
		}
		if err := batch.Append(
			s.AccountID,
			s.EnvID,
			s.RunID.String(),
			s.RunQueuedAt.UTC(),
			s.AppID,
			s.FunctionID,
			s.TraceID,
			s.SpanID,
			parentSpanID,
			s.Name,
			s.StartTime.UTC(),
			s.EndTime.UTC(),
			enc.attrs,
			enc.input,
			enc.output,
			enc.errVal,
		); err != nil {
			return fmt.Errorf("append run_trace_spans row %d: %w", idx, err)
		}
	}

	if err := batch.Send(); err != nil {
		return fmt.Errorf("send run_trace_spans batch: %w", err)
	}
	return nil
}

// InsertRunMetadata writes a batch of trace v3 metadata entries to run_metadata.
func (i *ClickHouseInserter) InsertRunMetadata(ctx context.Context, entries []tracingv3.RunMetadata) error {
	if len(entries) == 0 {
		return nil
	}

	batch, err := i.conn.PrepareBatch(i.insertContext(ctx), insertRunMetadataSQL)
	if err != nil {
		return fmt.Errorf("prepare run_metadata batch: %w", err)
	}
	defer func() { _ = batch.Close() }()

	for idx, m := range entries {
		if err := batch.Append(
			m.AccountID,
			m.EnvID,
			m.AppID,
			m.FunctionID,
			m.AppName,
			m.FunctionSlug,
			m.RunID.String(),
			m.RunQueuedAt.UTC(),
			m.SpanID,
			m.Scope,
			m.Kind,
			m.IsUser,
			jsonStringOrDefault(m.Values, "{}"),
			m.CreatedAt.UTC(),
			m.StepID,
			intPtrToInt32Ptr(m.StepIndex),
			intPtrToInt32Ptr(m.StepAttempt),
			m.StepType,
		); err != nil {
			return fmt.Errorf("append run_metadata row %d: %w", idx, err)
		}
	}

	if err := batch.Send(); err != nil {
		return fmt.Errorf("send run_metadata batch: %w", err)
	}
	return nil
}

// InsertEvents writes a batch of trace v3 events to events.
func (i *ClickHouseInserter) InsertEvents(ctx context.Context, events []tracingv3.Event) error {
	if len(events) == 0 {
		return nil
	}

	batch, err := i.conn.PrepareBatch(i.insertContext(ctx), insertEventsSQL)
	if err != nil {
		return fmt.Errorf("prepare events batch: %w", err)
	}
	defer func() { _ = batch.Close() }()

	for idx, e := range events {
		var sourceID string
		if e.SourceID != nil {
			sourceID = *e.SourceID
		}
		if err := batch.Append(
			e.InternalID.String(),
			e.AccountID,
			e.EnvID,
			e.Source,
			sourceID,
			e.ReceivedAt.UnixMilli(),
			e.EventID,
			e.EventName,
			jsonStringOrDefault(e.EventData, "{}"),
			"",
			e.EventV,
			e.EventTS.UnixMilli(),
			jsonStringOrDefault(e.EventMeta, "{}"),
		); err != nil {
			return fmt.Errorf("append events row %d: %w", idx, err)
		}
	}

	if err := batch.Send(); err != nil {
		return fmt.Errorf("send events batch: %w", err)
	}
	return nil
}

func jsonStringOrDefault(raw json.RawMessage, fallback string) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return fallback
	}
	return string(raw)
}

func intPtrToInt32Ptr(v *int) *int32 {
	if v == nil {
		return nil
	}
	n := int32(*v)
	return &n
}
