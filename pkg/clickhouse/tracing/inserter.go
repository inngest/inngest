package tracing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
)

// ErrDisabled indicates the ClickHouse backend is permanently unavailable for
// the remainder of the process lifetime (e.g. a managed local subprocess exited
// unexpectedly).
var ErrDisabled = errors.New("clickhouse: dual-write permanently disabled")

const (
	insertSpansSQL = "INSERT INTO run_trace_spans (account_id, env_id, run_id, run_queued_at, app_id, function_id, trace_id, span_id, parent_span_id, name, start_time, end_time, attributes, input, output, error)"

	insertRunMetadataSQL = "INSERT INTO run_metadata (account_id, env_id, app_id, function_id, app_name, function_slug, run_id, run_queued_at, span_id, scope, kind, is_user, values, created_at, step_id, step_index, step_attempt, step_type)"

	insertEventsSQL = "INSERT INTO events (internal_id, account_id, workspace_id, ingest_source, ingest_source_id, received_at, event_id, event_name, event_data, event_user_encrypted, event_v, event_ts, metadata)"
)

var (
	_ tracingv3.Inserter             = (*ClickHouseInserter)(nil)
	_ tracingv3.FlushErrorClassifier = (*ClickHouseInserter)(nil)
)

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

// WithAliveCheck registers a liveness probe (e.g. driver.Handle.Alive) so
// IsDisabledFlushError can detect when a managed local ClickHouse subprocess
// has died permanently instead of warning on every subsequent flush.
func WithAliveCheck(fn func() bool) InserterOption {
	return func(i *ClickHouseInserter) {
		i.aliveFn = fn
	}
}

// ClickHouseInserter persists batches of trace v3 spans, events, and run
// metadata to ClickHouse via clickhouse-go/v2 native batches. It is safe for
// concurrent use across methods.
type ClickHouseInserter struct {
	conn        driver.Conn
	asyncInsert bool
	closeFn     func() error
	aliveFn     func() bool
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

func (i *ClickHouseInserter) insertContext(ctx context.Context, dedupToken string) context.Context {
	settings := clickhouse.Settings{}
	if dedupToken != "" {
		settings["insert_deduplication_token"] = dedupToken
	}
	if i.asyncInsert {
		settings["async_insert"] = 1
		settings["wait_for_async_insert"] = 1
	}
	if len(settings) == 0 {
		return ctx
	}
	return clickhouse.Context(ctx, clickhouse.WithSettings(settings))
}

func spansDedupToken(spans []tracingv3.Span) string {
	h := sha256.New()
	_, _ = h.Write([]byte("spans:"))
	var buf [8]byte
	for _, s := range spans {
		_, _ = h.Write(s.AccountID[:])
		_, _ = h.Write(s.EnvID[:])
		_, _ = h.Write(s.RunID[:])
		_, _ = h.Write([]byte(s.SpanID))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(s.Name))
		_, _ = h.Write([]byte{0})
		binary.BigEndian.PutUint64(buf[:], uint64(s.StartTime.UnixNano()))
		_, _ = h.Write(buf[:])
		binary.BigEndian.PutUint64(buf[:], uint64(s.EndTime.UnixNano()))
		_, _ = h.Write(buf[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func metadataDedupToken(entries []tracingv3.RunMetadata) string {
	h := sha256.New()
	_, _ = h.Write([]byte("metadata:"))
	var buf [8]byte
	for _, m := range entries {
		_, _ = h.Write(m.AccountID[:])
		_, _ = h.Write(m.EnvID[:])
		_, _ = h.Write(m.RunID[:])
		_, _ = h.Write([]byte(m.SpanID))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(m.Scope))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(m.Kind))
		_, _ = h.Write([]byte{0})
		if m.IsUser {
			_, _ = h.Write([]byte{1})
		} else {
			_, _ = h.Write([]byte{0})
		}
		binary.BigEndian.PutUint64(buf[:], uint64(m.CreatedAt.UnixNano()))
		_, _ = h.Write(buf[:])
		_, _ = h.Write(m.Values)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func eventsDedupToken(events []tracingv3.Event) string {
	h := sha256.New()
	_, _ = h.Write([]byte("events:"))
	var buf [8]byte
	for _, e := range events {
		_, _ = h.Write(e.InternalID[:])
		_, _ = h.Write(e.AccountID[:])
		_, _ = h.Write(e.EnvID[:])
		_, _ = h.Write([]byte(e.EventName))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(e.EventID))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(e.Source))
		_, _ = h.Write([]byte{0})
		if e.SourceID != nil {
			_, _ = h.Write([]byte(*e.SourceID))
		}
		_, _ = h.Write([]byte{0})
		binary.BigEndian.PutUint64(buf[:], uint64(e.ReceivedAt.UnixMilli()))
		_, _ = h.Write(buf[:])
		binary.BigEndian.PutUint64(buf[:], uint64(e.EventTS.UnixMilli()))
		_, _ = h.Write(buf[:])
		_, _ = h.Write([]byte(e.EventV))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(e.EventData)
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(e.EventMeta)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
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

	batch, err := i.conn.PrepareBatch(i.insertContext(ctx, spansDedupToken(spans)), insertSpansSQL)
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

	batch, err := i.conn.PrepareBatch(i.insertContext(ctx, metadataDedupToken(entries)), insertRunMetadataSQL)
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

	batch, err := i.conn.PrepareBatch(i.insertContext(ctx, eventsDedupToken(events)), insertEventsSQL)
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
	var n int32
	switch {
	case *v > math.MaxInt32:
		n = math.MaxInt32
	case *v < math.MinInt32:
		n = math.MinInt32
	default:
		n = int32(*v)
	}
	return &n
}

// IsDisabledFlushError implements tracingv3.FlushErrorClassifier.
func (i *ClickHouseInserter) IsDisabledFlushError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrDisabled) {
		return true
	}
	return i.aliveFn != nil && !i.aliveFn()
}

// IsRetryableFlushError implements tracingv3.FlushErrorClassifier.
//
// Plain MergeTree tables (run_trace_spans, run_metadata) do not deduplicate on
// write, so only failures that definitely occurred before the server committed
// a part are retried:
//   - local pool wait timeout (clickhouse.ErrAcquireConnTimeout)
//   - pre-send TCP dial errors (*net.OpError with Op == "dial")
//   - structured *clickhouse.Exception codes where ClickHouse explicitly
//     rejected the INSERT pre-commit due to transient overload, merge backlog,
//     or Keeper/replica failover.
//
// Ambiguous failures (post-send EOF/reset, context timeouts, code 319
// UNKNOWN_STATUS_OF_INSERT) and deterministic errors (syntax/type/schema,
// RBAC 497, readonly 164, auth 516) are never retried.
func (i *ClickHouseInserter) IsRetryableFlushError(err error) bool {
	if err == nil || i.IsDisabledFlushError(err) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, clickhouse.ErrAcquireConnTimeout) {
		return true
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) && netErr.Op == "dial" {
		return true
	}
	var chErr *clickhouse.Exception
	if errors.As(err, &chErr) {
		return isRetryableClickHouseCode(chErr.Code)
	}
	return false
}

// isRetryableClickHouseCode reports whether a ClickHouse server exception code
// represents a transient pre-commit rejection safe to retry.
func isRetryableClickHouseCode(code int32) bool {
	switch code {
	case 173, // CANNOT_ALLOCATE_MEMORY
		202, // TOO_MANY_SIMULTANEOUS_QUERIES
		225, // NO_ZOOKEEPER
		236, // ABORTED
		241, // MEMORY_LIMIT_EXCEEDED
		242, // TABLE_IS_READ_ONLY (transient replica/Keeper failover)
		252, // TOO_MANY_PARTS
		285, // TOO_FEW_LIVE_REPLICAS
		369, // ALL_CONNECTION_TRIES_FAILED
		439, // CANNOT_SCHEDULE_TASK
		999: // KEEPER_EXCEPTION
		return true
	default:
		return false
	}
}
