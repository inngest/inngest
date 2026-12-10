// Package query implements a ClickHouse-backed cqrs.Manager decorator for
// the GQL/REST runs, events, and run-trace read paths, reading the tracing v3
// schema tables (runs, open_runs, run_trace_spans, run_metadata,
// event_runs_lookup, events).
//
// Manager embeds the underlying cqrs.Manager and overrides only the read
// methods this package can answer from ClickHouse; everything else falls
// through unchanged.
package query

import (
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/inngest/inngest/pkg/cqrs"
)

type Manager struct {
	cqrs.Manager
	conn chdriver.Conn
}

// Wrap returns a cqrs.Manager that reads runs/events/run-trace data from
// conn (a ClickHouse native connection) and falls through to underlying for
// everything else.
func Wrap(underlying cqrs.Manager, conn chdriver.Conn) cqrs.Manager {
	return &Manager{Manager: underlying, conn: conn}
}

// FlatSpans reports a flat (non-dynamic, non-fragment-merged) span tree —
// see pkg/coreapi/graph/loaders' flatSpanSource, which selects the
// simplified GQL span converter based on this.
func (m *Manager) FlatSpans() bool { return true }
