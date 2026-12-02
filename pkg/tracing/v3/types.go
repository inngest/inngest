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
	AccountID    uuid.UUID
	EnvID        uuid.UUID
	AppID        uuid.UUID
	AppName      string
	FunctionID   uuid.UUID
	FunctionSlug string
	RunID        ulid.ULID
	RunQueuedAt  time.Time

	TraceID      string
	SpanID       string
	ParentSpanID string
	Name         string
	StartTime    time.Time
	EndTime      time.Time

	// Attributes is always set (a JSON object).
	Attributes json.RawMessage
	// Output and Error are the span's output envelope split
	// (cqrs.SplitSpanOutputEnvelope): Output is its data value and Error its
	// error value, nil unless the span failed. Output, Error and Input are
	// nil when the span carries none.
	Output json.RawMessage
	Error  json.RawMessage
	Input  json.RawMessage
}

// Event is one received event produced by OnEventReceived.
type Event struct {
	AccountID  uuid.UUID
	EnvID      uuid.UUID
	InternalID ulid.ULID
	ReceivedAt time.Time
	Source     string
	// SourceID is nil when the event has no ingest source ID.
	SourceID  *string
	EventID   string
	EventName string
	EventTS   time.Time
	// EventData and EventMeta are always set (EventData defaults to {}).
	EventData json.RawMessage
	EventMeta json.RawMessage
	EventV    string
}

// RunMetadata is one metadata emission produced by OnMetadataEntry.
type RunMetadata struct {
	AccountID    uuid.UUID
	EnvID        uuid.UUID
	AppID        uuid.UUID
	AppName      string
	FunctionID   uuid.UUID
	FunctionSlug string
	RunID        ulid.ULID
	RunQueuedAt  time.Time
	SpanID       string
	Scope        string
	Kind         string
	IsUser       bool
	Values       json.RawMessage
	CreatedAt    time.Time
	// Step fields are nil for run-scoped metadata.
	StepID      *string
	StepIndex   *int
	StepAttempt *int
	StepType    *string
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
// batcher has drained.
type Inserter interface {
	InsertSpans(ctx context.Context, spans []Span) error
	InsertEvents(ctx context.Context, events []Event) error
	InsertRunMetadata(ctx context.Context, entries []RunMetadata) error
}
