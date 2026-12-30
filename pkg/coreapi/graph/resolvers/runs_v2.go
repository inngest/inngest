package resolvers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	loader "github.com/inngest/inngest/pkg/coreapi/graph/loaders"
	"github.com/inngest/inngest/pkg/coreapi/graph/models"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
)

const (
	defaultRunItems = 40
	maxRunItems     = 400
)

func (qr *queryResolver) Runs(ctx context.Context, num int, cur *string, order []*models.RunsV2OrderBy, filter models.RunsFilterV2) (*models.RunsV2Connection, error) {
	opts := toRunsQueryOpt(num, cur, order, filter)
	runs, err := qr.Data.GetTraceRuns(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("error retrieving runs: %w", err)
	}

	var (
		scursor *string
		ecursor *string
	)
	// eventID to run map
	evtRunMap := map[ulid.ULID][]*models.FunctionRunV2{}
	// used for retrieving eventIDs
	evtIDs := []ulid.ULID{}

	edges := []*models.FunctionRunV2Edge{}
	total := len(runs)
	for i, r := range runs {
		c := r.Cursor
		if i == 0 {
			scursor = &c // start cursor
		}
		if i == total-1 {
			ecursor = &c // end cursor
		}

		// If this run ID is the same as the starting cursor, do not include it.
		if scursor != nil && r.RunID == *scursor {
			continue
		}

		node, err := models.MakeFunctionRunV2(r)
		if err != nil {
			return nil, fmt.Errorf("error converting run: %w", err)
		}

		for _, id := range node.TriggerIDs {
			// track evtID only if it's not batch nor cron
			if !r.IsBatch && r.CronSchedule == nil {
				if _, ok := evtRunMap[id]; !ok {
					evtRunMap[id] = []*models.FunctionRunV2{}
				}
				evtRunMap[id] = append(evtRunMap[id], node)
				evtIDs = append(evtIDs, id)
			}
		}

		edges = append(edges, &models.FunctionRunV2Edge{
			Node:   node,
			Cursor: r.Cursor,
		})
	}

	evts, err := qr.Data.GetEventsByInternalIDs(ctx, evtIDs)
	if err != nil {
		return nil, fmt.Errorf("error retrieving events associated with runs: %w", err)
	}
	var wg sync.WaitGroup
	for _, e := range evts {
		wg.Add(1)
		go func(evt *cqrs.Event) {
			defer wg.Done()

			runs, ok := evtRunMap[evt.GetInternalID()]
			if !ok {
				return
			}
			for _, run := range runs {
				run.EventName = &evt.EventName
			}
		}(e)
	}
	wg.Wait()

	pageInfo := &models.PageInfo{
		HasNextPage: total == int(opts.Items),
		StartCursor: scursor,
		EndCursor:   ecursor,
	}

	return &models.RunsV2Connection{
		Edges:    edges,
		PageInfo: pageInfo,
		After:    cur,
		Filter:   filter,
		OrderBy:  order,
	}, nil
}

func (qr *queryResolver) Run(ctx context.Context, runID string) (*models.FunctionRunV2, error) {
	runid, err := ulid.Parse(runID)
	if err != nil {
		return nil, fmt.Errorf("error parsing runID: %w", err)
	}

	run, err := qr.Data.GetTraceRun(ctx, cqrs.TraceRunIdentifier{
		AccountID:   consts.DevServerAccountID,
		WorkspaceID: consts.DevServerEnvID,
		RunID:       runid,
	})
	if err != nil {
		return nil, fmt.Errorf("error retrieving run: %w", err)
	}

	res, err := models.MakeFunctionRunV2(run)
	if err != nil {
		return nil, fmt.Errorf("error converting run: %w", err)
	}
	return res, nil
}

func (qr *queryResolver) RunTrace(ctx context.Context, runID string) (*models.RunTraceSpan, error) {
	runid, err := ulid.Parse(runID)
	if err != nil {
		return nil, fmt.Errorf("error parsing runID: %w", err)
	}

	span, err := loader.LoadOne[models.RunTraceSpan](
		ctx,
		loader.FromCtx(ctx).RunTraceLoader,
		&loader.TraceRequestKey{TraceRunIdentifier: &cqrs.TraceRunIdentifier{RunID: runid}},
	)
	if err != nil {
		return nil, err
	}
	if span == nil {
		return nil, fmt.Errorf("run trace not found")
	}
	return span, nil
}

func (qr *queryResolver) RunTraceSpanOutputByID(ctx context.Context, outputID string) (*models.RunTraceSpanOutput, error) {
	id := &cqrs.SpanIdentifier{}
	if err := id.Decode(outputID); err != nil {
		return nil, fmt.Errorf("error parsing span identifier: %w", err)
	}

	var (
		spanData *cqrs.SpanOutput
		err      error
	)

	if id.Preview == nil || !*id.Preview {
		spanData, err = qr.Data.LegacyGetSpanOutput(ctx, *id)
	} else {
		spanData, err = qr.Data.GetSpanOutput(ctx, *id)
	}
	if err != nil {
		return nil, err
	}

	resp := models.RunTraceSpanOutput{}
	if spanData.IsError {
		var stepErr models.StepError
		err := json.Unmarshal(spanData.Data, &stepErr)
		if err != nil {
			logger.StdlibLogger(ctx).Error("error deserializing step error", "error", err)

			// This may have been the `cause`, as that's any JSON value, but
			// needs to be a string when parsed here. Let's try to save it.
			if stepErr.Cause == nil {
				var rawErr map[string]any
				if err := json.Unmarshal(spanData.Data, &rawErr); err == nil {
					var causeStr *string
					if cause, ok := rawErr["cause"]; ok {
						if byt, err := json.Marshal(cause); err == nil {
							s := string(byt)
							causeStr = &s
						}
					}

					stepErr.Cause = causeStr
				}
			}
		}

		if stepErr.Message == "" {
			stack := string(spanData.Data)
			stepErr.Stack = &stack
		}

		resp.Error = &stepErr
	} else {
		d := string(spanData.Data)
		resp.Data = &d
	}

	if len(spanData.Input) > 0 {
		input := string(spanData.Input)
		resp.Input = &input
	}

	return &resp, nil
}

func (qr *queryResolver) RunTrigger(ctx context.Context, runID string) (*models.RunTraceTrigger, error) {
	runid, err := ulid.Parse(runID)
	if err != nil {
		return nil, fmt.Errorf("error parsing runID: %w", err)
	}

	run, err := qr.Data.GetTraceRun(ctx, cqrs.TraceRunIdentifier{
		AccountID:   consts.DevServerAccountID,
		WorkspaceID: consts.DevServerEnvID,
		RunID:       runid,
	})
	if err != nil {
		return nil, fmt.Errorf("error retrieving run: %w", err)
	}

	var (
		evtName *string
		ts      time.Time
	)

	evtIDs := []ulid.ULID{}
	for _, id := range run.TriggerIDs {
		if evtID, err := ulid.Parse(id); err == nil {
			evtIDs = append(evtIDs, evtID)

			// use the earliest
			evtTime := ulid.Time(evtID.Time())
			if ts.IsZero() {
				ts = evtTime
			}
			if evtTime.Before(ts) {
				ts = evtTime
			}
		}
	}

	// timestamp is a non-nullable Time! in the schema. It's normally the
	// earliest trigger event's own ID timestamp (above), but evtIDs is
	// empty whenever run.TriggerIDs can't be resolved — always true for
	// DuckDB-backed runs today (a known gap: TriggerIDs isn't captured yet)
	// — leaving ts at its zero value, which fails to serialize against the
	// non-nullable schema type and crashes the whole query rather than just
	// leaving a field blank.
	// Falling back to the run's own QueuedAt keeps this field always valid.
	if ts.IsZero() {
		ts = run.QueuedAt
	}

	events, err := qr.Data.GetEventsByInternalIDs(ctx, evtIDs)
	if err != nil {
		return nil, fmt.Errorf("error retrieving events: %w", err)
	}

	payloads := []string{}
	for _, evt := range events {
		byt, err := json.Marshal(evt.GetEvent())
		if err != nil {
			return nil, fmt.Errorf("error parsing event payload: %w", err)
		}
		payloads = append(payloads, string(byt))
	}

	// only parse event name if it's not cron
	if run.CronSchedule == nil {
		// just need the first one
		var name string
		for _, evt := range events {
			if name == "" {
				name = evt.EventName
			}
			// finish early if  it's not a batch and there's already a value
			if run.BatchID == nil && name != "" {
				break
			}

			// if there are multiple events and they are not identical,
			// set event name to nil
			if evt.EventName != name {
				name = ""
				break
			}
		}

		if name != "" {
			evtName = &name
		}
	}

	resp := models.RunTraceTrigger{
		EventName: evtName,
		Timestamp: ts,
		IDs:       evtIDs,
		Payloads:  payloads,
		BatchID:   run.BatchID,
		IsBatch:   run.BatchID != nil,
		Cron:      run.CronSchedule,
	}

	return &resp, nil
}

func (r *runsV2ConnResolver) TotalCount(ctx context.Context, obj *models.RunsV2Connection) (int, error) {
	opts := toRunsQueryOpt(0, obj.After, obj.OrderBy, obj.Filter)
	count, err := r.Data.GetTraceRunsCount(ctx, opts)
	if err != nil {
		return 0, fmt.Errorf("error retrieving count for runs: %w", err)
	}

	return count, nil
}

func toRunsQueryOpt(
	num int,
	cur *string,
	order []*models.RunsV2OrderBy,
	filter models.RunsFilterV2,
) cqrs.GetTraceRunOpt {
	tsfield := enums.TraceRunTimeQueuedAt
	switch *filter.TimeField {
	case models.RunsV2OrderByFieldStartedAt:
		tsfield = enums.TraceRunTimeStartedAt
	case models.RunsV2OrderByFieldEndedAt:
		tsfield = enums.TraceRunTimeEndedAt
	}

	statuses := []enums.RunStatus{}
	if len(filter.Status) > 0 {
		for _, s := range filter.Status {
			var status enums.RunStatus
			switch s {
			case models.FunctionRunStatusQueued:
				status = enums.RunStatusScheduled
			case models.FunctionRunStatusRunning:
				status = enums.RunStatusRunning
			case models.FunctionRunStatusCompleted:
				status = enums.RunStatusCompleted
			case models.FunctionRunStatusCancelled:
				status = enums.RunStatusCancelled
			case models.FunctionRunStatusFailed:
				status = enums.RunStatusFailed
			case models.FunctionRunStatusSkipped:
				status = enums.RunStatusSkipped
			default:
				// unknown status
				continue
			}
			statuses = append(statuses, status)
		}
	}

	orderBy := []cqrs.GetTraceRunOrder{}
	for _, o := range order {
		var (
			field enums.TraceRunTime
			dir   enums.TraceRunOrder
		)

		switch o.Field {
		case models.RunsV2OrderByFieldQueuedAt:
			field = enums.TraceRunTimeQueuedAt
		case models.RunsV2OrderByFieldStartedAt:
			field = enums.TraceRunTimeStartedAt
		case models.RunsV2OrderByFieldEndedAt:
			field = enums.TraceRunTimeEndedAt
		default: // unknown, skip
			continue
		}

		switch o.Direction {
		case models.RunsOrderByDirectionAsc:
			dir = enums.TraceRunOrderAsc
		case models.RunsOrderByDirectionDesc:
			dir = enums.TraceRunOrderDesc
		default: // unknown, skip
			continue
		}

		orderBy = append(orderBy, cqrs.GetTraceRunOrder{Field: field, Direction: dir})
	}

	var cursor string
	if cur != nil {
		cursor = *cur
	}

	var cel string
	if filter.Query != nil {
		cel = *filter.Query
	}

	until := time.Now()
	if filter.Until != nil {
		until = *filter.Until
	}

	items := defaultRunItems
	if num > 0 && num < maxRunItems {
		items = num
	}

	return cqrs.GetTraceRunOpt{
		Filter: cqrs.GetTraceRunFilter{
			AccountID:   consts.DevServerAccountID,
			WorkspaceID: consts.DevServerEnvID,
			AppID:       filter.AppIDs,
			FunctionID:  filter.FunctionIDs,
			TimeField:   tsfield,
			From:        filter.From,
			Until:       until,
			Status:      statuses,
			CEL:         cel,
			IsDeferred:  filter.IsDeferred,
		},
		Order:          orderBy,
		Cursor:         cursor,
		Items:          uint(items),
		Preview:        true,
		IncludeSkipped: slices.Contains(statuses, enums.RunStatusSkipped),
	}
}
