package query

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	chinsights "github.com/inngest/inngest/pkg/clickhouse/insights"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/run"
	"github.com/oklog/ulid/v2"
)

const (
	eventColumns = "account_id, workspace_id, internal_id, received_at, ingest_source, ingest_source_id, event_id, event_name, event_data, event_v, event_ts"

	// eventULIDPartitionSlack widens the ULID-derived partition pruning window on
	// events.received_at by ±1 day to tolerate clock skew between ULID generation
	// and received_at across weekly partition boundaries.
	eventULIDPartitionSlack = 24 * time.Hour
)

// maxEventsByExprScan caps how many candidate events GetEventsByExpressions
// scans before Go CEL evaluation. The cqrs.EventReader interface signature
// takes only cel []string (with no tenant scope or pagination options), so this
// bound prevents unbounded full-table scans. Overridable in tests.
var (
	maxEventsByExprScan   = 50_000
	maxCELEventsCountScan = 50_000
)

// GetEventsByExpressions returns events matching all of the given CEL
// expressions (ANDed together).
//
// Note: cqrs.EventReader.GetEventsByExpressions only accepts cel []string (no
// accountID/workspaceID or pagination parameters), so callers rely on CEL
// expressions for scoping. To keep queries bounded and deterministic on large
// tables, candidates are ordered by (received_at DESC, internal_id DESC) and
// capped at maxEventsByExprScan rows before Go-side exact CEL evaluation.
//
// The SQL built from cel is a superset prefilter, so every candidate is
// re-checked with run.ExpressionHandler.MatchEventExpressions.
func (m *Manager) GetEventsByExpressions(ctx context.Context, cel []string) ([]*cqrs.Event, error) {
	expHandler, err := run.NewExpressionHandler(ctx, run.WithExpressionHandlerExpressions(cel))
	if err != nil {
		return nil, fmt.Errorf("chquery: parsing CEL filter: %w", err)
	}
	if !expHandler.HasEventFilters() {
		return []*cqrs.Event{}, nil
	}

	filters, err := chinsights.CELEventTableFilters(ctx, cel)
	if err != nil {
		return nil, fmt.Errorf("chquery: converting CEL filter: %w", err)
	}

	where, args, err := chinsights.RenderWhereSQL(filters)
	if err != nil {
		return nil, fmt.Errorf("chquery: rendering CEL filter: %w", err)
	}

	query := fmt.Sprintf("SELECT %s FROM events FINAL", eventColumns)
	if where != "" {
		query += " WHERE " + where
	}
	query += " ORDER BY received_at DESC, internal_id DESC LIMIT ?"
	args = append(args, int64(maxEventsByExprScan))

	out := []*cqrs.Event{}
	err = m.eachEvent(ctx, query, args, func(evt *cqrs.Event) (bool, error) {
		ok, err := expHandler.MatchEventExpressions(ctx, evt.GetEvent())
		if ok {
			out = append(out, evt)
		}
		return true, err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetEventByInternalID implements cqrs.EventReader.GetEventByInternalID (used
// by REST v2 single-event lookups), returning sql.ErrNoRows when the event is
// not found.
func (m *Manager) GetEventByInternalID(ctx context.Context, internalID ulid.ULID) (*cqrs.Event, error) {
	evts, err := m.GetEventsByInternalIDs(ctx, []ulid.ULID{internalID})
	if err != nil {
		return nil, err
	}
	if len(evts) == 0 {
		return nil, sql.ErrNoRows
	}
	return evts[0], nil
}

// GetEventsByInternalIDs looks up events by internal ULID. It first resolves
// (account_id, workspace_id) via events_lookup FINAL (partition-pruned by ULID
// timestamp), then queries events FINAL pruned by both its primary key prefix
// (account_id, workspace_id) and its weekly partition key
// (toYearWeek(fromUnixTimestamp64Milli(received_at)) with ±1 day slack).
func (m *Manager) GetEventsByInternalIDs(ctx context.Context, ids []ulid.ULID) ([]*cqrs.Event, error) {
	if len(ids) == 0 {
		return []*cqrs.Event{}, nil
	}

	minMs, maxMs, hasBounds := ulidTimeBounds(ids)

	var lookupWhere []string
	var lookupArgs []any
	if hasBounds {
		lookupWhere = append(lookupWhere, "toYearWeek(ULIDStringToDateTime(internal_id)) BETWEEN toYearWeek(fromUnixTimestamp64Milli(?)) AND toYearWeek(fromUnixTimestamp64Milli(?))")
		lookupArgs = append(lookupArgs, minMs, maxMs)
	}
	lookupWhere = append(lookupWhere, fmt.Sprintf("internal_id IN (%s)", makePlaceholders(len(ids))))
	for _, id := range ids {
		lookupArgs = append(lookupArgs, id.String())
	}

	lookupQuery := fmt.Sprintf(
		"SELECT DISTINCT account_id, workspace_id FROM events_lookup FINAL WHERE %s",
		strings.Join(lookupWhere, " AND "),
	)
	lrows, err := m.conn.Query(ctx, lookupQuery, lookupArgs...)
	if err != nil {
		return nil, fmt.Errorf("chquery: querying events_lookup: %w", err)
	}
	defer lrows.Close()

	type tenantKey struct {
		accountID   uuid.UUID
		workspaceID uuid.UUID
	}
	var tenants []tenantKey
	for lrows.Next() {
		var tk tenantKey
		if err := lrows.Scan(&tk.accountID, &tk.workspaceID); err != nil {
			return nil, fmt.Errorf("chquery: scanning events_lookup row: %w", err)
		}
		tenants = append(tenants, tk)
	}
	if err := lrows.Err(); err != nil {
		return nil, fmt.Errorf("chquery: reading events_lookup rows: %w", err)
	}
	if len(tenants) == 0 {
		return []*cqrs.Event{}, nil
	}

	var where []string
	var args []any

	if len(tenants) == 1 {
		where = append(where, "account_id = ?", "workspace_id = ?")
		args = append(args, tenants[0].accountID.String(), tenants[0].workspaceID.String())
	} else {
		clauses := make([]string, len(tenants))
		for i, tk := range tenants {
			clauses[i] = "(account_id = ? AND workspace_id = ?)"
			args = append(args, tk.accountID.String(), tk.workspaceID.String())
		}
		where = append(where, "("+strings.Join(clauses, " OR ")+")")
	}

	if hasBounds {
		slackMs := eventULIDPartitionSlack.Milliseconds()
		minSlack := max(minMs-slackMs, 0)
		maxSlack := maxMs + slackMs
		where = append(where, "toYearWeek(fromUnixTimestamp64Milli(received_at)) BETWEEN toYearWeek(fromUnixTimestamp64Milli(?)) AND toYearWeek(fromUnixTimestamp64Milli(?))")
		args = append(args, minSlack, maxSlack)
	}

	where = append(where, fmt.Sprintf("internal_id IN (%s)", makePlaceholders(len(ids))))
	for _, id := range ids {
		args = append(args, id.String())
	}

	query := fmt.Sprintf(
		"SELECT %s FROM events FINAL WHERE %s",
		eventColumns, strings.Join(where, " AND "),
	)
	return m.queryEvents(ctx, query, args...)
}

func (m *Manager) GetEvents(ctx context.Context, accountID, workspaceID uuid.UUID, opts *cqrs.WorkspaceEventsOpts) ([]*cqrs.Event, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}

	query := fmt.Sprintf(
		"SELECT %s FROM events FINAL WHERE account_id = ? AND workspace_id = ? AND received_at <= ? AND received_at >= ?",
		eventColumns,
	)
	args := []any{accountID.String(), workspaceID.String(), opts.Newest.UnixMilli(), opts.Oldest.UnixMilli()}

	if opts.Cursor != nil {
		query += " AND internal_id < ?"
		args = append(args, opts.Cursor.String())
	}
	if len(opts.Names) > 0 {
		for _, name := range opts.Names {
			args = append(args, name)
		}
		query += fmt.Sprintf(" AND event_name IN (%s)", makePlaceholders(len(opts.Names)))
	}
	if !opts.IncludeInternalEvents {
		query += " AND event_name NOT LIKE 'inngest/%'"
	}

	cel, err := eventsCELWhere(ctx, opts.CEL)
	if err != nil {
		return nil, err
	}
	if cel.where != "" {
		query += " AND (" + cel.where + ")"
		args = append(args, cel.args...)
	}

	if cel.matcher == nil {
		return m.queryEvents(ctx, query+" ORDER BY internal_id DESC LIMIT ?", append(args, int64(opts.Limit))...)
	}

	// The CEL SQL is a superset prefilter, so page through candidates in
	// internal_id DESC order until opts.Limit pass the Go matcher or they run out.
	batch := int(celCandidateBatch(uint(opts.Limit)))
	out := []*cqrs.Event{}
	var after *ulid.ULID
	for {
		batchQuery, batchArgs := query, append([]any{}, args...)
		if after != nil {
			batchQuery += " AND internal_id < ?"
			batchArgs = append(batchArgs, after.String())
		}
		scanned := 0
		err := m.eachEvent(ctx, batchQuery+" ORDER BY internal_id DESC LIMIT ?", append(batchArgs, int64(batch)), func(evt *cqrs.Event) (bool, error) {
			scanned++
			id := evt.ID
			after = &id
			ok, err := cel.matcher.MatchEventExpressions(ctx, evt.GetEvent())
			if err != nil || !ok {
				return true, err
			}
			out = append(out, evt)
			return len(out) < opts.Limit, nil
		})
		if err != nil {
			return nil, err
		}
		if len(out) >= opts.Limit || scanned < batch {
			return out, nil
		}
	}
}

// GetEventsCount backs EventsConnection.totalCount. Unlike GetEvents, the
// cursor is never applied here — total count must not shrink as pagination
// advances.
func (m *Manager) GetEventsCount(ctx context.Context, accountID, workspaceID uuid.UUID, opts cqrs.WorkspaceEventsOpts) (int64, error) {
	if err := opts.Validate(); err != nil {
		return 0, err
	}

	whereClause := "FROM events FINAL WHERE account_id = ? AND workspace_id = ? AND received_at <= ? AND received_at >= ?"
	args := []any{accountID.String(), workspaceID.String(), opts.Newest.UnixMilli(), opts.Oldest.UnixMilli()}

	if len(opts.Names) > 0 {
		for _, name := range opts.Names {
			args = append(args, name)
		}
		whereClause += fmt.Sprintf(" AND event_name IN (%s)", makePlaceholders(len(opts.Names)))
	}
	if !opts.IncludeInternalEvents {
		whereClause += " AND event_name NOT LIKE 'inngest/%'"
	}

	cel, err := eventsCELWhere(ctx, opts.CEL)
	if err != nil {
		return 0, err
	}
	if cel.where != "" {
		whereClause += " AND (" + cel.where + ")"
		args = append(args, cel.args...)
	}

	if cel.matcher == nil {
		return scanCount(ctx, m.conn, "SELECT count() AS c "+whereClause, args...)
	}

	var n int64
	countArgs := append(append([]any{}, args...), int64(maxCELEventsCountScan))
	err = m.eachEvent(ctx, "SELECT "+eventColumns+" "+whereClause+" ORDER BY internal_id DESC LIMIT ?", countArgs, func(evt *cqrs.Event) (bool, error) {
		ok, err := cel.matcher.MatchEventExpressions(ctx, evt.GetEvent())
		if ok {
			n++
		}
		return true, err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

type eventsCEL struct {
	where   string
	args    []any
	matcher *run.ExpressionHandler
}

func eventsCELWhere(ctx context.Context, cel string) (eventsCEL, error) {
	expHandler, err := run.NewExpressionHandler(ctx, run.WithExpressionHandlerBlob(cel, "\n"))
	if err != nil {
		return eventsCEL{}, fmt.Errorf("chquery: parsing CEL filter: %w", err)
	}

	res := eventsCEL{}
	if expHandler.HasEventFilters() {
		res.matcher = expHandler
	}

	filters, err := chinsights.CELEventTableFilters(ctx, expHandler.EventExprList)
	if err != nil {
		return eventsCEL{}, fmt.Errorf("chquery: converting CEL filter: %w", err)
	}
	where, args, err := chinsights.RenderWhereSQL(filters)
	if err != nil {
		return eventsCEL{}, fmt.Errorf("chquery: rendering CEL filter: %w", err)
	}
	if where != "" {
		res.where, res.args = where, args
	}
	return res, nil
}

func (m *Manager) queryEvents(ctx context.Context, query string, args ...any) ([]*cqrs.Event, error) {
	out := []*cqrs.Event{}
	err := m.eachEvent(ctx, query, args, func(evt *cqrs.Event) (bool, error) {
		out = append(out, evt)
		return true, nil
	})
	return out, err
}

func (m *Manager) eachEvent(ctx context.Context, query string, args []any, fn func(*cqrs.Event) (bool, error)) error {
	rows, err := m.conn.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("chquery: querying events: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		evt, err := scanEvent(rows)
		if err != nil {
			return fmt.Errorf("chquery: scanning event row: %w", err)
		}
		more, err := fn(evt)
		if err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
	return rows.Err()
}

func scanEvent(rows chdriver.Rows) (*cqrs.Event, error) {
	var (
		accountID     uuid.UUID
		workspaceID   uuid.UUID
		rawInternalID string
		receivedAtMs  int64
		ingestSource  string
		ingestSrcID   string
		eventID       string
		eventName     string
		rawEventData  string
		eventV        string
		eventTSMs     int64
	)
	if err := rows.Scan(
		&accountID, &workspaceID, &rawInternalID, &receivedAtMs,
		&ingestSource, &ingestSrcID, &eventID, &eventName, &rawEventData, &eventV, &eventTSMs,
	); err != nil {
		return nil, err
	}

	internalID, err := parseULID(rawInternalID, "internal_id")
	if err != nil {
		return nil, err
	}
	sourceID, err := nullableUUIDFromString(ingestSrcID, "ingest_source_id")
	if err != nil {
		return nil, err
	}
	data, err := parseJSONObject(rawEventData, "event_data")
	if err != nil {
		return nil, err
	}

	return &cqrs.Event{
		ID:           internalID,
		AccountID:    accountID,
		WorkspaceID:  workspaceID,
		Source:       ingestSource,
		SourceID:     sourceID,
		ReceivedAt:   time.UnixMilli(receivedAtMs).UTC(),
		EventID:      eventID,
		EventName:    eventName,
		EventData:    data,
		EventTS:      eventTSMs,
		EventVersion: eventV,
	}, nil
}
