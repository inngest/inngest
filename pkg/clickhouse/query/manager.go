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
	"errors"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
)

var (
	// ErrTenantScopeRequired is returned when a Manager was constructed without
	// a non-nil (accountID, envID) tenant binding.
	ErrTenantScopeRequired = errors.New("chquery: manager tenant scope is required")

	// ErrCELScanLimitExceeded is returned when a Go-evaluated CEL query
	// exhausts its candidate scan budget while additional candidate rows remain,
	// preventing silent truncation of paginated results or counts.
	ErrCELScanLimitExceeded = errors.New("chquery: CEL filter exceeded maximum candidate scan limit")
)

type Manager struct {
	cqrs.Manager
	conn      chdriver.Conn
	accountID uuid.UUID
	envID     uuid.UUID
}

// Wrap returns a cqrs.Manager scoped to (accountID, envID) that reads
// runs/events/run-trace data from conn (a ClickHouse native connection) and
// falls through to underlying for everything else.
func Wrap(underlying cqrs.Manager, conn chdriver.Conn, accountID, envID uuid.UUID) cqrs.Manager {
	return &Manager{
		Manager:   underlying,
		conn:      conn,
		accountID: accountID,
		envID:     envID,
	}
}

// requireTenant returns the manager's bound (accountID, envID), failing closed
// if either is uuid.Nil so no query can ever execute without tenant scoping.
func (m *Manager) requireTenant() (uuid.UUID, uuid.UUID, error) {
	if m.accountID == uuid.Nil || m.envID == uuid.Nil {
		return uuid.Nil, uuid.Nil, ErrTenantScopeRequired
	}
	return m.accountID, m.envID, nil
}

// resolveTenant validates optional caller-supplied tenant IDs against the
// manager's bound tenant scope. When the caller specifies a non-Nil ID that
// differs from the bound tenant, ok is false so callers return empty/not-found
// instead of crossing tenant boundaries.
func (m *Manager) resolveTenant(reqAccountID, reqEnvID uuid.UUID) (accountID, envID uuid.UUID, ok bool, err error) {
	accountID, envID, err = m.requireTenant()
	if err != nil {
		return uuid.Nil, uuid.Nil, false, err
	}
	if reqAccountID != uuid.Nil && reqAccountID != accountID {
		return uuid.Nil, uuid.Nil, false, nil
	}
	if reqEnvID != uuid.Nil && reqEnvID != envID {
		return uuid.Nil, uuid.Nil, false, nil
	}
	return accountID, envID, true, nil
}

// FlatSpans reports a flat (non-dynamic, non-fragment-merged) span tree —
// see pkg/coreapi/graph/loaders' flatSpanSource, which selects the
// simplified GQL span converter based on this.
func (m *Manager) FlatSpans() bool { return true }
