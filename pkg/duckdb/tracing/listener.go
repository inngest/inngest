// Package tracing implements the DuckDB trace v3 Inserter and thin
// compatibility wrappers around the backend-neutral pkg/tracing/v3/listener.
package tracing

import (
	"database/sql"
	"time"

	"github.com/inngest/inngest/pkg/execution"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	v3listener "github.com/inngest/inngest/pkg/tracing/v3/listener"
)

// Type aliases preserved for existing DuckDB callers.
type (
	Option       = v3listener.Option
	Closer       = v3listener.Closer
	BatchingSink = v3listener.BatchingSink
	SpanExporter = v3listener.SpanExporter
)

// WithBatchInterval sets how long each table's batcher buffers before
// flushing (default 200ms).
func WithBatchInterval(d time.Duration) Option {
	return v3listener.WithBatchInterval(d)
}

// NewBatchingSink returns a BatchingSink flushing through ins.
func NewBatchingSink(ins tracingv3.Inserter, opts ...Option) *BatchingSink {
	allOpts := append([]Option{v3listener.WithBackendName("duckdb")}, opts...)
	return v3listener.NewBatchingSink(ins, allOpts...)
}

// NewListener returns an execution.SyncLifecycleListener that dual-writes
// runs/spans/events/metadata into db via DuckDBInserter. Close stops the
// batchers and closes db.
func NewListener(db *sql.DB, opts ...Option) execution.SyncLifecycleListener {
	return NewListenerWithInserter(NewDuckDBInserter(db), opts...)
}

// NewListenerWithInserter returns a listener whose entities are buffered and
// batched in process and flushed through ins.
func NewListenerWithInserter(ins tracingv3.Inserter, opts ...Option) execution.SyncLifecycleListener {
	allOpts := append([]Option{v3listener.WithBackendName("duckdb")}, opts...)
	return v3listener.NewWithInserter(ins, allOpts...)
}

// NewListenerWithSink returns a listener that hands every entity it builds
// directly to sink.
func NewListenerWithSink(sink tracingv3.Sink, opts ...Option) execution.SyncLifecycleListener {
	return v3listener.NewWithSink(sink, opts...)
}
