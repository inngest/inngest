package v3

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/oklog/ulid/v2"
)

// Span is one flat trace v3 span produced by the lifecycle listener.
type Span struct {
	AccountID    uuid.UUID `json:"account_id"`
	EnvID        uuid.UUID `json:"env_id"`
	AppID        uuid.UUID `json:"app_id"`
	AppName      string    `json:"app_name"`
	FunctionID   uuid.UUID `json:"function_id"`
	FunctionSlug string    `json:"function_slug"`
	RunID        ulid.ULID `json:"run_id"`
	RunQueuedAt  time.Time `json:"run_queued_at"`

	TraceID      string    `json:"trace_id"`
	SpanID       string    `json:"span_id"`
	ParentSpanID string    `json:"parent_span_id"`
	Name         string    `json:"name"`
	StartTime    time.Time `json:"start_time"`
	EndTime      time.Time `json:"end_time"`

	// Attributes is always set (a JSON object).
	Attributes json.RawMessage `json:"attributes"`
	// Output and Error are the span's output envelope split
	// (cqrs.SplitSpanOutputEnvelope): Output is its data value and Error its
	// error value, nil unless the span failed. Output, Error and Input are
	// nil when the span carries none.
	Output json.RawMessage `json:"output,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
}

// Event is one received event produced by OnEventReceived.
type Event struct {
	AccountID  uuid.UUID `json:"account_id"`
	EnvID      uuid.UUID `json:"env_id"`
	InternalID ulid.ULID `json:"internal_id"`
	ReceivedAt time.Time `json:"received_at"`
	Source     string    `json:"source"`
	// SourceID is nil when the event has no ingest source ID.
	SourceID  *string   `json:"source_id,omitempty"`
	EventID   string    `json:"event_id"`
	EventName string    `json:"event_name"`
	EventTS   time.Time `json:"event_ts"`
	// EventData and EventMeta are always set (EventData defaults to {}).
	EventData json.RawMessage `json:"event_data"`
	EventMeta json.RawMessage `json:"event_meta"`
	EventV    string          `json:"event_v"`
}

// RunMetadata is one metadata emission produced by OnMetadataEntry.
type RunMetadata struct {
	AccountID    uuid.UUID       `json:"account_id"`
	EnvID        uuid.UUID       `json:"env_id"`
	AppID        uuid.UUID       `json:"app_id"`
	AppName      string          `json:"app_name,omitempty"`
	FunctionID   uuid.UUID       `json:"function_id"`
	FunctionSlug string          `json:"function_slug,omitempty"`
	RunID        ulid.ULID       `json:"run_id"`
	RunQueuedAt  time.Time       `json:"run_queued_at"`
	SpanID       string          `json:"span_id"`
	Scope        string          `json:"scope"`
	Kind         string          `json:"kind"`
	IsUser       bool            `json:"is_user"`
	Values       json.RawMessage `json:"values"`
	CreatedAt    time.Time       `json:"created_at"`
	// Step fields are nil for run-scoped metadata.
	StepID      *string `json:"step_id,omitempty"`
	StepIndex   *int    `json:"step_index,omitempty"`
	StepAttempt *int    `json:"step_attempt,omitempty"`
	StepType    *string `json:"step_type,omitempty"`
}

// Sink receives every entity the trace v3 listener produces, one call per entity.
//
// Calls happen synchronously on the calling hook's goroutine, which is the
// executor's and runner's critical path, so implementations must never block
// on I/O: buffer and drop, or hand off asynchronously (e.g. an async Kafka
// producer). A Sink may also implement interface{ Close(context.Context) error },
// which the listener's Close calls.
type Sink interface {
	SendSpan(ctx context.Context, s Span)
	SendEvent(ctx context.Context, e Event)
	SendRunMetadata(ctx context.Context, m RunMetadata)
}

// Inserter persists batches of trace v3 entities. Implementations must be safe
// for concurrent calls across methods. If an Inserter also implements
// interface{ Close() error }, the batching sink's Close calls it after every
// batcher has drained. If it implements FlushErrorClassifier, the batcher uses
// those hooks to decide which flush failures are safe to retry or permanently
// disable the backend.
type Inserter interface {
	InsertSpans(ctx context.Context, spans []Span) error
	InsertEvents(ctx context.Context, events []Event) error
	InsertRunMetadata(ctx context.Context, entries []RunMetadata) error
}

// PartialFlushError wraps a flush error after part of a batch already
// committed. Retrying the full batch would duplicate the committed subset, so
// the batcher retries only Retry instead.
type PartialFlushError struct {
	Err   error
	Retry func(ctx context.Context) error
}

func (e *PartialFlushError) Error() string { return e.Err.Error() }
func (e *PartialFlushError) Unwrap() error { return e.Err }

// FlushErrorClassifier is an optional interface an Inserter may implement to
// classify backend-specific flush failures for the batcher.
type FlushErrorClassifier interface {
	// IsRetryableFlushError reports whether err is a transient failure where
	// the batch definitely did not commit and retrying is safe without risking
	// duplicate rows.
	IsRetryableFlushError(err error) bool
	// IsDisabledFlushError reports whether err indicates the backend is
	// permanently unavailable for the remainder of the process lifetime.
	IsDisabledFlushError(err error) bool
}
