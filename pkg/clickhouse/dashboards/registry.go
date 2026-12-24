// Package dashboards is a query-key registry for backend-composed,
// dashboard-shaped queries against the ClickHouse tracing v3 store (the
// `runs` and `open_runs` tables). It mirrors pkg/duckdb/dashboards' API
// shape — a map of named query keys to SQL builder functions dispatched
// through one generic entrypoint — adapted to clickhouse-go/v2's native
// driver.Conn interface.
//
// This file holds the generic machinery every entry shares (the registry
// map, Scope, Result, Get). Domain-specific keys and SQL builders live in
// their own file — see sessions.go for the Sessions entries.
package dashboards

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
)

// Scope carries the caller-provided parameters for one Get call.
// AccountID/EnvID/From/To/Limit/Cursor are read by every entry; SessionKey/
// SessionID/Search are only meaningful to the session-scoped entries
// (sessions.go), FunctionID/ExperimentName to the experiment ones
// (experiments.go), FunctionIDs/ScoreNames/BucketSeconds to the score ones
// (scores.go), and ignored by any entry that doesn't need them.
type Scope struct {
	AccountID uuid.UUID
	EnvID     uuid.UUID
	From, To  time.Time
	Limit     int
	Cursor    string

	SessionKey string
	SessionID  string
	Search     string

	// FunctionID and ExperimentName scope the experiment entries
	// (experiments.go). A zero FunctionID lists every function's.
	FunctionID     uuid.UUID
	ExperimentName string

	// FunctionIDs, ScoreNames, and BucketSeconds scope the score entries
	// (scores.go). Empty FunctionIDs/ScoreNames match all.
	FunctionIDs   []uuid.UUID
	ScoreNames    []string
	BucketSeconds uint32
}

// Result is one query's raw output: column names and every row's values in
// their native decoded Go form (with nullable SQL NULLs normalized to nil).
type Result struct {
	Columns []string
	Rows    [][]any
}

// registryEntry is one registered query: its SQL builder, returning the
// parameterized ClickHouse SQL text and its bound args.
type registryEntry struct {
	build func(scope Scope) (string, []any, error)
}

// registry maps every known query key to its definition. Domain-specific
// entries are added here from their own file (sessions.go's KeySession*
// constants below).
var registry = map[string]registryEntry{
	KeySessionKeys:      {build: buildSessionKeysSQL},
	KeySessions:         {build: buildSessionsSQL},
	KeySessionRuns:      {build: buildSessionRunsSQL},
	KeySessionRunsCount: {build: buildSessionRunsCountSQL},

	KeyExperiments: {build: buildExperimentsSQL},
	KeyExperiment:  {build: buildExperimentSQL},

	KeyScoreNames:      {build: buildScoreNamesSQL},
	KeyScoreTimeSeries: {build: buildScoreTimeSeriesSQL},
}

const (
	defaultLimit = 20
	maxLimit     = 100
)

// getTimeout bounds every Get call. A var rather than a const so tests can
// shrink it.
var getTimeout = 30 * time.Second

// errGetTimeout is the cause Get's own getTimeout deadline cancels its ctx
// with, so a caller's own cancellation or (shorter) deadline isn't reported
// as Get's time limit.
var errGetTimeout = errors.New("dashboards: get timeout")

// Get runs the registry query for one key. An unrecognized key returns
// (nil, nil) rather than erroring — keys are plain strings nothing upstream
// validates ahead of time.
func Get(ctx context.Context, conn driver.Conn, scope Scope, key string) (*Result, error) {
	if err := validateScope(scope); err != nil {
		return nil, err
	}

	entry, ok := registry[key]
	if !ok {
		return nil, nil
	}

	if conn == nil {
		return nil, fmt.Errorf("dashboard query (%s): clickhouse connection is nil", key)
	}

	query, args, err := entry.build(scope)
	if err != nil {
		return nil, fmt.Errorf("dashboard query (%s): %w", key, err)
	}

	ctx, cancel := context.WithTimeoutCause(ctx, getTimeout, errGetTimeout)
	defer cancel()

	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		if errors.Is(context.Cause(ctx), errGetTimeout) {
			return nil, fmt.Errorf("dashboard query (%s): exceeded the %s time limit: %w", key, getTimeout, err)
		}
		return nil, fmt.Errorf("dashboard query (%s): %w", key, err)
	}
	defer rows.Close()

	cols := rows.Columns()
	colTypes := rows.ColumnTypes()

	var out [][]any
	for rows.Next() {
		// clickhouse-go/v2's native driver.Rows.Scan requires typed pointers
		// matching each column's ScanType rather than *any. Allocate one typed
		// slot per column from ColumnTypes() when available, falling back to
		// *any if ScanType is unavailable.
		ptrs := make([]any, len(cols))
		for i := range cols {
			if i < len(colTypes) && colTypes[i] != nil && colTypes[i].ScanType() != nil {
				ptrs[i] = reflect.New(colTypes[i].ScanType()).Interface()
			} else {
				var v any
				ptrs[i] = &v
			}
		}

		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("dashboard query (%s): scanning row: %w", key, err)
		}

		row := make([]any, len(cols))
		for i, ptr := range ptrs {
			rv := reflect.ValueOf(ptr).Elem()
			if rv.Kind() == reflect.Pointer {
				if rv.IsNil() {
					row[i] = nil
				} else {
					row[i] = rv.Elem().Interface()
				}
			} else {
				row[i] = rv.Interface()
			}
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		if errors.Is(context.Cause(ctx), errGetTimeout) {
			return nil, fmt.Errorf("dashboard query (%s): exceeded the %s time limit: %w", key, getTimeout, err)
		}
		return nil, fmt.Errorf("dashboard query (%s): reading rows: %w", key, err)
	}

	return &Result{Columns: cols, Rows: out}, nil
}

func validateScope(scope Scope) error {
	if scope.AccountID == uuid.Nil || scope.EnvID == uuid.Nil {
		return fmt.Errorf("dashboard query: accountID and envID are required")
	}
	if !scope.From.IsZero() && !scope.To.IsZero() && !scope.From.Before(scope.To) {
		return invalidArgumentf("invalid time range: from (%s) must be before until (%s)",
			scope.From.Format(time.RFC3339), scope.To.Format(time.RFC3339))
	}
	return nil
}

// InvalidArgumentError is a caller error (bad cursor, inverted time range,
// missing session key, ...) as opposed to a query/database failure, so an
// API layer can return a 400 w/ Message instead of a 500.
type InvalidArgumentError struct {
	Message string
}

func (e *InvalidArgumentError) Error() string { return e.Message }

func invalidArgumentf(format string, args ...any) error {
	return &InvalidArgumentError{Message: fmt.Sprintf(format, args...)}
}

func resolveLimit(requested int) int {
	if requested <= 0 {
		return defaultLimit
	}
	if requested > maxLimit {
		return maxLimit
	}
	return requested
}

// columnIndex maps a Result's column names to their position, so callers
// that parse rows by name degrade gracefully (rather than reading the
// wrong position) if a builder's SELECT list is ever reordered.
func columnIndex(columns []string) map[string]int {
	m := make(map[string]int, len(columns))
	for i, c := range columns {
		m[c] = i
	}
	return m
}

func col(row []any, idx map[string]int, name string) any {
	if i, ok := idx[name]; ok && i < len(row) {
		return row[i]
	}
	return nil
}
