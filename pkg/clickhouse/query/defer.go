package query

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/tracing/meta"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
)

// GetRunDefers returns the deferred child runs each of runIDs scheduled,
// reconstructed from run_trace_spans FINAL's executor.defer rows. Multiple
// physical rows can back one logical defer (an Add row, then later an Abort
// row), grouped by the defer.hashed_id attribute.
//
// ClickHouse argMaxIf(..., (start_time, ingested_at), val != '') merges each
// field independently from the latest row that set it, so an Abort row's
// absent fn_slug/userland_id preserves values from the earlier Add row while
// its status overwrites Add's.
//
// Child run IDs are resolved in a single batched lookup via event_runs_lookup
// FINAL using each defer's deterministic defer.event_id.
func (m *Manager) GetRunDefers(ctx context.Context, runIDs []ulid.ULID) (map[ulid.ULID][]cqrs.RunDefer, error) {
	accountID, envID, err := m.requireTenant()
	if err != nil {
		return nil, err
	}
	if len(runIDs) == 0 {
		return map[ulid.ULID][]cqrs.RunDefer{}, nil
	}

	hashedKey := meta.Attrs.DeferHashedID.Key()
	userlandKey := meta.Attrs.DeferUserlandID.Key()
	fnSlugKey := meta.Attrs.DeferFnSlug.Key()
	statusKey := meta.Attrs.DeferStatus.Key()
	eventIDKey := meta.Attrs.DeferEventID.Key()

	var where []string
	var args []any

	// SELECT list binds: hashedKey, userlandKey x2, fnSlugKey x2, statusKey x2, eventIDKey x2
	args = append(args,
		hashedKey,
		userlandKey, userlandKey,
		fnSlugKey, fnSlugKey,
		statusKey, statusKey,
		eventIDKey, eventIDKey,
	)

	if minMs, maxMs, ok := ulidTimeBounds(runIDs); ok {
		where = append(where, "toYearWeek(run_queued_at) BETWEEN toYearWeek(fromUnixTimestamp64Milli(?)) AND toYearWeek(fromUnixTimestamp64Milli(?))")
		args = append(args, minMs, maxMs)
	}
	where = append(
		where,
		"account_id = ?",
		"env_id = ?",
		"name = ?",
		fmt.Sprintf("run_id IN (%s)", makePlaceholders(len(runIDs))),
		"attributes[?] != ''",
	)
	args = append(args, accountID.String(), envID.String(), meta.SpanNameDefer)
	for _, id := range runIDs {
		args = append(args, id.String())
	}
	args = append(args, hashedKey)

	// GROUP BY hashed_id
	args = append(args, hashedKey)

	query := fmt.Sprintf(`
SELECT
  run_id,
  attributes[?] AS hashed_id,
  argMaxIf(attributes[?], (start_time, ingested_at), attributes[?] != '') AS userland_id,
  argMaxIf(attributes[?], (start_time, ingested_at), attributes[?] != '') AS fn_slug,
  argMaxIf(attributes[?], (start_time, ingested_at), attributes[?] != '') AS status,
  argMaxIf(attributes[?], (start_time, ingested_at), attributes[?] != '') AS event_id
FROM run_trace_spans
WHERE %s
GROUP BY run_id, attributes[?]`,
		strings.Join(where, " AND "),
	)

	rows, err := m.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chquery: querying defer spans: %w", err)
	}
	defer rows.Close()

	type pendingChildLink struct {
		runID   ulid.ULID
		idx     int
		eventID ulid.ULID
	}
	var pending []pendingChildLink
	seenEventIDs := make(map[ulid.ULID]struct{})

	out := make(map[ulid.ULID][]cqrs.RunDefer)
	for rows.Next() {
		var rawRunID, hashedID, userlandID, fnSlug, status, eventID string
		if err := rows.Scan(&rawRunID, &hashedID, &userlandID, &fnSlug, &status, &eventID); err != nil {
			return nil, fmt.Errorf("chquery: scanning defer span row: %w", err)
		}
		runID, err := parseULID(rawRunID, "run_id")
		if err != nil {
			return nil, err
		}
		if status == "" {
			continue
		}
		deferStatus, err := enums.DeferStatusString(status)
		if err != nil {
			return nil, fmt.Errorf("chquery: parsing defer.status %q: %w", status, err)
		}

		out[runID] = append(out[runID], cqrs.RunDefer{
			HashedDeferID:   hashedID,
			UserlandDeferID: userlandID,
			FnSlug:          fnSlug,
			Status:          deferStatus,
		})

		if eventID != "" {
			if eid, err := ulid.Parse(eventID); err == nil {
				seenEventIDs[eid] = struct{}{}
				pending = append(pending, pendingChildLink{runID: runID, idx: len(out[runID]) - 1, eventID: eid})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chquery: reading defer span rows: %w", err)
	}

	if len(pending) > 0 {
		childRunIDs, err := m.resolveDeferChildRunIDs(ctx, accountID, envID, seenEventIDs)
		if err != nil {
			return nil, err
		}
		for _, p := range pending {
			if id, ok := childRunIDs[p.eventID]; ok {
				out[p.runID][p.idx].RunID = &id
			}
		}
	}

	for runID := range out {
		slices.SortFunc(out[runID], func(a, b cqrs.RunDefer) int {
			return cmp.Compare(a.HashedDeferID, b.HashedDeferID)
		})
	}
	return out, nil
}

// resolveDeferChildRunIDs resolves every deterministic defer event ID in
// eventIDs to the child run recorded as triggered by that event.
//
// In runtime, finalize.go publishes inngest/deferred.schedule with the
// deterministic DeferEventID as the public event_id, while executor/service.go
// wraps it via NewBaseTrackedEvent with a separate random internal_id ULID
// that the child's executor.run.queued span records in event_runs_lookup.
// We resolve public event_id -> internal_id via the events table (indexed by
// (account_id, workspace_id, event_name, internal_id)) while also keeping a
// direct internal_id match for events whose internal_id equals event_id.
func (m *Manager) resolveDeferChildRunIDs(ctx context.Context, accountID, envID uuid.UUID, eventIDs map[ulid.ULID]struct{}) (map[ulid.ULID]ulid.ULID, error) {
	if len(eventIDs) == 0 {
		return nil, nil
	}

	publicIDs := make([]ulid.ULID, 0, len(eventIDs))
	internalToPublic := make(map[ulid.ULID]ulid.ULID, len(eventIDs)*2)
	for id := range eventIDs {
		publicIDs = append(publicIDs, id)
		internalToPublic[id] = id
	}

	// Resolve public DeferEventID -> internal_id via events table.
	evtArgs := make([]any, 0, 3+len(publicIDs))
	evtArgs = append(evtArgs, accountID.String(), envID.String(), consts.FnDeferScheduleName)
	for _, id := range publicIDs {
		evtArgs = append(evtArgs, id.String())
	}
	evtQuery := fmt.Sprintf(
		"SELECT event_id, internal_id FROM events WHERE account_id = ? AND workspace_id = ? AND event_name = ? AND event_id IN (%s)",
		makePlaceholders(len(publicIDs)),
	)
	evtRows, err := m.conn.Query(ctx, evtQuery, evtArgs...)
	if err != nil {
		return nil, fmt.Errorf("chquery: querying events for defer child linkage: %w", err)
	}
	for evtRows.Next() {
		var rawPublicID, rawInternalID string
		if err := evtRows.Scan(&rawPublicID, &rawInternalID); err != nil {
			_ = evtRows.Close()
			return nil, fmt.Errorf("chquery: scanning events row for defer child linkage: %w", err)
		}
		pubID, err := ulid.Parse(rawPublicID)
		if err != nil {
			continue
		}
		intID, err := ulid.Parse(rawInternalID)
		if err != nil {
			continue
		}
		if _, ok := eventIDs[pubID]; ok {
			internalToPublic[intID] = pubID
		}
	}
	if err := evtRows.Err(); err != nil {
		_ = evtRows.Close()
		return nil, fmt.Errorf("chquery: reading events rows for defer child linkage: %w", err)
	}
	_ = evtRows.Close()

	lookupIDs := make([]ulid.ULID, 0, len(internalToPublic))
	for id := range internalToPublic {
		lookupIDs = append(lookupIDs, id)
	}

	var where []string
	var args []any
	if minMs, maxMs, ok := ulidTimeBounds(lookupIDs); ok {
		where = append(where, "toYearWeek(event_ts) BETWEEN toYearWeek(fromUnixTimestamp64Milli(?)) AND toYearWeek(fromUnixTimestamp64Milli(?))")
		args = append(args, minMs, maxMs)
	}
	where = append(where, "account_id = ?", "env_id = ?", fmt.Sprintf("internal_id IN (%s)", makePlaceholders(len(lookupIDs))))
	args = append(args, accountID.String(), envID.String())
	for _, id := range lookupIDs {
		args = append(args, id.String())
	}

	query := fmt.Sprintf(
		"SELECT internal_id, run_id FROM event_runs_lookup WHERE %s",
		strings.Join(where, " AND "),
	)
	rows, err := m.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chquery: querying event_runs_lookup for defer child linkage: %w", err)
	}
	defer rows.Close()

	out := make(map[ulid.ULID]ulid.ULID, len(eventIDs))
	for rows.Next() {
		var rawEventID, rawRunID string
		if err := rows.Scan(&rawEventID, &rawRunID); err != nil {
			return nil, fmt.Errorf("chquery: scanning event_runs_lookup row for defer child linkage: %w", err)
		}
		eid, err := ulid.Parse(rawEventID)
		if err != nil {
			continue
		}
		runID, err := parseULID(rawRunID, "run_id")
		if err != nil {
			return nil, err
		}
		if pubID, ok := internalToPublic[eid]; ok {
			out[pubID] = runID
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chquery: reading event_runs_lookup rows for defer child linkage: %w", err)
	}
	return out, nil
}

// GetRunDeferredFrom returns the parent run(s) that scheduled each of runIDs
// via defer(), read from each child's executor.run.queued marker span.
func (m *Manager) GetRunDeferredFrom(ctx context.Context, runIDs []ulid.ULID) (map[ulid.ULID][]cqrs.RunDeferredFrom, error) {
	accountID, envID, err := m.requireTenant()
	if err != nil {
		return nil, err
	}
	if len(runIDs) == 0 {
		return map[ulid.ULID][]cqrs.RunDeferredFrom{}, nil
	}

	var where []string
	var args []any
	if minMs, maxMs, ok := ulidTimeBounds(runIDs); ok {
		where = append(where, "toYearWeek(run_queued_at) BETWEEN toYearWeek(fromUnixTimestamp64Milli(?)) AND toYearWeek(fromUnixTimestamp64Milli(?))")
		args = append(args, minMs, maxMs)
	}
	where = append(
		where,
		"account_id = ?",
		"env_id = ?",
		"name = ?",
		fmt.Sprintf("run_id IN (%s)", makePlaceholders(len(runIDs))),
	)
	args = append(args, accountID.String(), envID.String(), tracingv3.SpanNameRunQueued)
	for _, id := range runIDs {
		args = append(args, id.String())
	}

	query := fmt.Sprintf(
		"SELECT run_id, attributes FROM run_trace_spans WHERE %s",
		strings.Join(where, " AND "),
	)
	rows, err := m.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chquery: querying run-queued spans for defer linkage: %w", err)
	}
	defer rows.Close()

	out := make(map[ulid.ULID][]cqrs.RunDeferredFrom)
	fnSlugKey := meta.Attrs.DeferParentFnSlug.Key()
	parentIDsKey := meta.Attrs.DeferParentRunIDs.Key()

	for rows.Next() {
		var (
			rawRunID string
			attrs    map[string]string
		)
		if err := rows.Scan(&rawRunID, &attrs); err != nil {
			return nil, fmt.Errorf("chquery: scanning run-queued span row: %w", err)
		}
		runID, err := parseULID(rawRunID, "run_id")
		if err != nil {
			return nil, err
		}

		fnSlug := attrs[fnSlugKey]
		rawParentIDs := attrs[parentIDsKey]
		if fnSlug == "" || rawParentIDs == "" {
			continue
		}

		var parentIDStrs []string
		if err := json.Unmarshal([]byte(rawParentIDs), &parentIDStrs); err != nil || len(parentIDStrs) == 0 {
			continue
		}

		parents := make([]cqrs.RunDeferredFrom, 0, len(parentIDStrs))
		for _, s := range parentIDStrs {
			parentRunID, err := ulid.Parse(s)
			if err != nil {
				continue
			}
			parents = append(parents, cqrs.RunDeferredFrom{RunID: parentRunID, FnSlug: fnSlug})
		}
		if len(parents) > 0 {
			out[runID] = parents
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chquery: reading run-queued span rows: %w", err)
	}
	return out, nil
}
