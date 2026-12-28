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
	eventColumns       = "account_id, workspace_id, internal_id, received_at, ingest_source, ingest_source_id, event_id, event_name, event_data, event_v, event_ts"
	eventColumnsNoData = "account_id, workspace_id, internal_id, received_at, ingest_source, ingest_source_id, event_id, event_name, '{}' AS event_data, event_v, event_ts"

	// eventULIDPartitionSlack widens the ULID-derived partition pruning window on
	// events.received_at by ±1 day to tolerate clock skew between ULID generation
	// and received_at across weekly partition boundaries.
	eventULIDPartitionSlack = 24 * time.Hour
)

// maxEventsByExprScan, maxCELEventsScan, and maxCELEventsCountScan cap how
// many candidate events Go-side CEL evaluation scans before failing with
// ErrCELScanLimitExceeded instead of silently truncating results. Overridable
// in tests.
var (
	maxEventsByExprScan   = 50_000
	maxCELEventsScan      = 50_000
	maxCELEventsCountScan = 50_000
)

// GetEventsByExpressions returns events matching all of the given CEL
// expressions (ANDed together) within the manager's bound tenant scope.
//
// Candidates are ordered by (received_at DESC, internal_id DESC) and capped at
// maxEventsByExprScan rows; if additional candidate rows exist beyond the cap,
// ErrCELScanLimitExceeded is returned rather than silently truncating.
//
// The SQL built from cel is a superset prefilter, so every candidate is
// re-checked with run.ExpressionHandler.MatchEventExpressions.
func (m *Manager) GetEventsByExpressions(ctx context.Context, cel []string) ([]*cqrs.Event, error) {
	accountID, envID, err := m.requireTenant()
	if err != nil {
		return nil, err
	}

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

	where, celArgs, err := chinsights.RenderWhereSQL(filters)
	if err != nil {
		return nil, fmt.Errorf("chquery: rendering CEL filter: %w", err)
	}

	query := fmt.Sprintf("SELECT %s FROM events FINAL WHERE account_id = ? AND workspace_id = ?", eventColumns)
	args := []any{accountID.String(), envID.String()}
	if where != "" {
		query += " AND (" + where + ")"
		args = append(args, celArgs...)
	}
	query += " ORDER BY received_at DESC, internal_id DESC"
	if maxEventsByExprScan > 0 {
		query += " LIMIT ?"
		args = append(args, int64(maxEventsByExprScan+1))
	}

	out := []*cqrs.Event{}
	scanned := 0
	err = m.eachEvent(ctx, query, args, func(evt *cqrs.Event) (bool, error) {
		scanned++
		if maxEventsByExprScan > 0 && scanned > maxEventsByExprScan {
			return false, fmt.Errorf("%w: scanned more than %d candidate events; narrow the filter", ErrCELScanLimitExceeded, maxEventsByExprScan)
		}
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

// GetEventsByInternalIDs looks up events by internal ULID within the manager's
// bound tenant scope. It queries events FINAL pruned by both its primary key
// prefix (account_id, workspace_id) and its weekly partition key
// (toYearWeek(fromUnixTimestamp64Milli(received_at)) with ±1 day slack).
func (m *Manager) GetEventsByInternalIDs(ctx context.Context, ids []ulid.ULID) ([]*cqrs.Event, error) {
	accountID, envID, err := m.requireTenant()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []*cqrs.Event{}, nil
	}

	minMs, maxMs, hasBounds := ulidTimeBounds(ids)

	where := []string{"account_id = ?", "workspace_id = ?"}
	args := []any{accountID.String(), envID.String()}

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
	acct, env, ok, err := m.resolveTenant(accountID, workspaceID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []*cqrs.Event{}, nil
	}

	cel, err := eventsCELWhere(ctx, opts.CEL)
	if err != nil {
		return nil, err
	}

	innerCols := eventColumns
	if opts.OmitEventData && cel.matcher == nil {
		innerCols = eventColumnsNoData
	}

	innerWhere := "account_id = ? AND workspace_id = ? AND received_at <= ? AND received_at >= ?"
	args := []any{acct.String(), env.String(), opts.Newest.UnixMilli(), opts.Oldest.UnixMilli()}

	if opts.Cursor != nil {
		innerWhere += " AND internal_id < ?"
		args = append(args, opts.Cursor.String())
	}
	if len(opts.Names) > 0 {
		for _, name := range opts.Names {
			args = append(args, name)
		}
		innerWhere += fmt.Sprintf(" AND event_name IN (%s)", makePlaceholders(len(opts.Names)))
	}
	if !opts.IncludeInternalEvents {
		innerWhere += " AND event_name NOT LIKE 'inngest/%'"
	}

	// Collapse deterministically per internal_id (matching GetEventsCount) so
	// multiple event_name rows sharing one seeded internal_id can never be split
	// across internal_id cursor pages.
	buildDedupQuery := func(extraInnerWhere string, extraInnerArgs []any) (string, []any) {
		where := innerWhere + extraInnerWhere
		qArgs := append(append([]any{}, args...), extraInnerArgs...)
		q := fmt.Sprintf(`
SELECT %s
FROM (
  SELECT %s
  FROM events FINAL
  WHERE %s
  ORDER BY received_at DESC, event_name DESC
  LIMIT 1 BY internal_id
)`, eventColumns, innerCols, where)
		if cel.where != "" {
			q += "\nWHERE (" + cel.where + ")"
			qArgs = append(qArgs, cel.args...)
		}
		return q, qArgs
	}

	if cel.matcher == nil {
		q, qArgs := buildDedupQuery("", nil)
		evts, err := m.queryEvents(ctx, q+"\nORDER BY internal_id DESC\nLIMIT ?", append(qArgs, int64(opts.Limit))...)
		if err != nil {
			return nil, err
		}
		if opts.OmitEventData {
			for _, evt := range evts {
				evt.EventData = nil
			}
		}
		return evts, nil
	}

	// The CEL SQL is a superset prefilter, so page through candidates in
	// internal_id DESC order until opts.Limit pass the Go matcher or they run out.
	batch := int(celCandidateBatch(uint(opts.Limit)))
	out := []*cqrs.Event{}
	var after *ulid.ULID
	totalScanned := 0
	for {
		batchLimit := batch
		if maxCELEventsScan > 0 {
			remaining := maxCELEventsScan - totalScanned
			if batchLimit > remaining+1 {
				batchLimit = remaining + 1
			}
		}
		extraWhere := ""
		var extraArgs []any
		if after != nil {
			extraWhere = " AND internal_id < ?"
			extraArgs = []any{after.String()}
		}
		batchQuery, batchArgs := buildDedupQuery(extraWhere, extraArgs)
		scanned := 0
		err := m.eachEvent(ctx, batchQuery+"\nORDER BY internal_id DESC\nLIMIT ?", append(batchArgs, int64(batchLimit)), func(evt *cqrs.Event) (bool, error) {
			scanned++
			if maxCELEventsScan > 0 && totalScanned+scanned > maxCELEventsScan {
				return false, fmt.Errorf("%w: scanned more than %d candidate events; narrow the time range or filter", ErrCELScanLimitExceeded, maxCELEventsScan)
			}
			id := evt.ID
			after = &id
			ok, err := cel.matcher.MatchEventExpressions(ctx, evt.GetEvent())
			if err != nil || !ok {
				return true, err
			}
			if opts.OmitEventData {
				evt.EventData = nil
			}
			out = append(out, evt)
			return len(out) < opts.Limit, nil
		})
		if err != nil {
			return nil, err
		}
		totalScanned += scanned
		if len(out) >= opts.Limit || scanned < batchLimit {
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
	acct, env, ok, err := m.resolveTenant(accountID, workspaceID)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, nil
	}

	innerWhere := "account_id = ? AND workspace_id = ? AND received_at <= ? AND received_at >= ?"
	args := []any{acct.String(), env.String(), opts.Newest.UnixMilli(), opts.Oldest.UnixMilli()}

	if len(opts.Names) > 0 {
		for _, name := range opts.Names {
			args = append(args, name)
		}
		innerWhere += fmt.Sprintf(" AND event_name IN (%s)", makePlaceholders(len(opts.Names)))
	}
	if !opts.IncludeInternalEvents {
		innerWhere += " AND event_name NOT LIKE 'inngest/%'"
	}

	cel, err := eventsCELWhere(ctx, opts.CEL)
	if err != nil {
		return 0, err
	}

	if cel.matcher == nil {
		countSQL := fmt.Sprintf(`
SELECT count() AS c
FROM (
  SELECT internal_id
  FROM events FINAL
  WHERE %s
  ORDER BY received_at DESC, event_name DESC
  LIMIT 1 BY internal_id
)`, innerWhere)
		return scanCount(ctx, m.conn, countSQL, args...)
	}

	countQuery := fmt.Sprintf(`
SELECT %s
FROM (
  SELECT %s
  FROM events FINAL
  WHERE %s
  ORDER BY received_at DESC, event_name DESC
  LIMIT 1 BY internal_id
)`, eventColumns, eventColumns, innerWhere)
	countArgs := append([]any{}, args...)
	if cel.where != "" {
		countQuery += "\nWHERE (" + cel.where + ")"
		countArgs = append(countArgs, cel.args...)
	}
	countQuery += "\nORDER BY internal_id DESC"
	if maxCELEventsCountScan > 0 {
		countQuery += "\nLIMIT ?"
		countArgs = append(countArgs, int64(maxCELEventsCountScan+1))
	}

	var n int64
	scanned := 0
	err = m.eachEvent(ctx, countQuery, countArgs, func(evt *cqrs.Event) (bool, error) {
		scanned++
		if maxCELEventsCountScan > 0 && scanned > maxCELEventsCountScan {
			return false, fmt.Errorf("%w: scanned more than %d candidate events; narrow the time range or filter", ErrCELScanLimitExceeded, maxCELEventsCountScan)
		}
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
