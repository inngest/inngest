package insights

import "strings"

// Logical table names exposed to Insights SQL queries.
const (
	TableRuns               = "runs"
	TableSteps              = "steps"
	TableStepAttempts       = "step_attempts"
	TableExtendedTraceSpans = "extended_trace_spans"
	TableMetadata           = "metadata"
	TableEvents             = "events"
)

type jsonDecodeKind uint8

const (
	jsonDecodeNone jsonDecodeKind = iota
	// jsonDecodeValue decodes a String/Nullable(String) holding any JSON value
	// (events.data, runs/steps/step_attempts output & error, unnested inputs).
	jsonDecodeValue
	// jsonDecodeStringArray decodes each String element of an Array(String) as
	// JSON (runs.inputs).
	jsonDecodeStringArray
	// jsonDecodeAttrMap decodes Map(String, String) values that are JSON objects
	// or arrays ({...} / [...]) while leaving plain/numeric strings untouched
	// (*.attributes).
	jsonDecodeAttrMap
	// jsonDecodeObjectOrArray decodes a String holding a JSON object or array
	// ({...} / [...]), used for subscripted attribute values like
	// attributes['_inngest.event.ids'].
	jsonDecodeObjectOrArray
)

type knownColumn struct {
	colType     ColumnType
	description string
	pathHints   []PathHint
	jsonDecode  jsonDecodeKind
}

func (c knownColumn) hint() ColumnHint {
	return rootHintOf(c.pathHints)
}

// logicalTable maps a user-facing logical table name (e.g. "runs") to its
// physical parameterized ClickHouse view (e.g. "insights_runs", without any
// _v3 suffix) and documents its projected columns in exact view order.
type logicalTable struct {
	name           string
	view           string
	description    string
	hasRunIDBounds bool
	columnOrder    []string
	columns        map[string]knownColumn
	// orderedColumns holds per-position metadata for derived SELECT/CTE/UNION
	// tables so duplicate or case-distinct aliases (e.g. `payload` vs `Payload`)
	// never overwrite each other's hints, types, or JSON decoders.
	orderedColumns []knownColumn
}

func (t logicalTable) columnAt(i int) knownColumn {
	if i >= 0 && i < len(t.orderedColumns) {
		return t.orderedColumns[i]
	}
	if i >= 0 && i < len(t.columnOrder) {
		return t.columns[t.columnOrder[i]]
	}
	return knownColumn{}
}

func (t logicalTable) column(name string) (knownColumn, bool) {
	if col, ok := t.columns[name]; ok {
		return col, true
	}
	if t.name != "" {
		col, ok := t.columns[strings.ToLower(name)]
		return col, ok
	}
	var (
		found   knownColumn
		matches int
	)
	for k, col := range t.columns {
		if strings.EqualFold(k, name) {
			found = col
			matches++
		}
	}
	if matches == 1 {
		return found, true
	}
	return knownColumn{}, false
}

var spanAttrPathHints = []PathHint{
	hint(HintAppID, seg("_inngest.app.name")),
	hint(HintFunctionID, seg("_inngest.function.slug")),
	hint(HintRunID, seg("_inngest.run.id")),
	hint(HintRunID, seg("_inngest.debug.run.id")),
	hint(HintRunID, seg("_inngest.run.replay_original_run_id")),
	hint(HintRunID, seg("_inngest.defer.child_run_id")),
	hint(HintEventID, seg("_inngest.defer.event_id")),
	hint(HintRunID, seg("_inngest.step.invoke.run.id")),
	hint(HintEventID, seg("_inngest.step.invoke.trigger.event.id")),
	hint(HintEventID, seg("_inngest.step.invoke.finish.event.id")),
	hint(HintFunctionID, seg("_inngest.step.invoke.function.id")),
	hint(HintEventID, seg("_inngest.event.ids"), wc),
	hint(HintSession, seg("_inngest.event.sessions"), wc),
	hint(HintRunID, seg("_inngest.defer.parent_run_ids"), wc),
}

var eventDataHints = []PathHint{
	hint(HintFunctionID, seg("_inngest"), seg("fn_slug")),
	hint(HintRunID, seg("_inngest"), seg("parent_run_id")),
	hint(HintAppID, seg("_inngest"), seg("parent_app_name")),
	hint(HintFunctionID, seg("_inngest"), seg("parent_fn_slug")),
}

var runInputsHints = []PathHint{
	hint(HintRunID, wc, seg("data"), seg("_inngest"), seg("parent_run_id")),
	hint(HintAppID, wc, seg("data"), seg("_inngest"), seg("parent_app_id")),
	hint(HintFunctionID, wc, seg("data"), seg("_inngest"), seg("parent_fn_slug")),
	hint(HintEventID, wc, seg("id")),
	hint(HintSession, wc, seg("meta"), seg("sessions")),
}

var logicalTables = map[string]logicalTable{
	TableRuns: {
		name:           TableRuns,
		view:           "insights_runs",
		description:    "Your function runs, one row per run.",
		hasRunIDBounds: true,
		columnOrder: []string{
			"id",
			"app_id",
			"function_id",
			"queued_at",
			"scheduled_at",
			"started_at",
			"ended_at",
			"triggering_event_name",
			"app_name",
			"function_slug",
			"status",
			"inputs",
			"output",
			"error",
			"attributes",
			"event_ids",
			"is_deferred",
			"defer_parent_fn_slug",
			"defer_parent_run_ids",
			"trace_id",
			"sessions.key",
			"sessions.id",
		},
		columns: map[string]knownColumn{
			"id":                    {colType: ColumnTypeString, pathHints: rootHint(HintRunID), description: "The unique ID of the run (ULID)."},
			"app_id":                {colType: ColumnTypeString, pathHints: rootHint(HintAppID), description: "The UUID of the app that owns this run's function."},
			"function_id":           {colType: ColumnTypeString, pathHints: rootHint(HintFunctionID), description: "The UUID of the function that was run."},
			"queued_at":             {colType: ColumnTypeDatetime, description: "When the run was queued."},
			"scheduled_at":          {colType: ColumnTypeDatetime, description: "When the run was scheduled to start."},
			"started_at":            {colType: ColumnTypeDatetime, description: "When the run started executing."},
			"ended_at":              {colType: ColumnTypeDatetime, description: "When the run finished (completed, failed, or cancelled)."},
			"triggering_event_name": {colType: ColumnTypeString, description: "The name of the event that triggered this run."},
			"app_name":              {colType: ColumnTypeString, pathHints: rootHint(HintAppID), description: "The name of the app that owns this run's function."},
			"function_slug":         {colType: ColumnTypeString, pathHints: rootHint(HintFunctionID), description: "The slug of the function that was run."},
			"status":                {colType: ColumnTypeString, description: "The run's current status: Queued, Running, Completed, Failed, or Cancelled."},
			"inputs":                {colType: ColumnTypeJSON, pathHints: runInputsHints, jsonDecode: jsonDecodeStringArray, description: "The triggering event payload(s) passed to the function."},
			"output":                {colType: ColumnTypeJSON, jsonDecode: jsonDecodeValue, description: "The run's final output (JSON), once it completes successfully."},
			"error":                 {colType: ColumnTypeJSON, jsonDecode: jsonDecodeValue, description: "The error details (JSON) if the run failed."},
			"attributes":            {colType: ColumnTypeJSON, pathHints: spanAttrPathHints, jsonDecode: jsonDecodeAttrMap, description: "Additional span attributes recorded about the run."},
			"event_ids":             {colType: ColumnTypeJSON, pathHints: []PathHint{hint(HintEventID, wc)}, description: "The IDs of the event(s) that triggered this run."},
			"is_deferred":           {colType: ColumnTypeBoolean, description: "Whether this run was deferred from another parent run."},
			"defer_parent_fn_slug":  {colType: ColumnTypeString, pathHints: rootHint(HintFunctionID), description: "The parent function slug that deferred to this run, if any."},
			"defer_parent_run_ids":  {colType: ColumnTypeJSON, pathHints: []PathHint{hint(HintRunID, wc)}, description: "The parent run ID(s) that deferred to this run, if any."},
			"trace_id":              {colType: ColumnTypeString, description: "The OpenTelemetry trace ID for this run."},
			"sessions":              {colType: ColumnTypeJSON, pathHints: []PathHint{hint(HintSession, wc)}, description: "Session (key, id) pairs associated with this run's triggering event(s)."},
			"sessions.key":          {colType: ColumnTypeJSON, pathHints: []PathHint{hint(HintSession, wc)}, description: "Session keys associated with this run's triggering event(s)."},
			"sessions.id":           {colType: ColumnTypeJSON, pathHints: []PathHint{hint(HintSession, wc)}, description: "Session IDs associated with this run's triggering event(s)."},
		},
	},
	TableSteps: {
		name:           TableSteps,
		view:           "insights_steps",
		description:    "The steps run during your functions, showing each step's latest attempt.",
		hasRunIDBounds: true,
		columnOrder:    stepColumnOrder(),
		columns:        stepColumns(true),
	},
	TableStepAttempts: {
		name:           TableStepAttempts,
		view:           "insights_step_attempts",
		description:    "Every execution attempt of every step run during your functions, including retries.",
		hasRunIDBounds: true,
		columnOrder:    stepColumnOrder(),
		columns:        stepColumns(false),
	},
	TableExtendedTraceSpans: {
		name:           TableExtendedTraceSpans,
		view:           "insights_extended_trace_spans",
		description:    "Custom OpenTelemetry trace spans recorded by your code during a run.",
		hasRunIDBounds: true,
		columnOrder: []string{
			"run_id",
			"run_queued_at",
			"app_id",
			"function_id",
			"step_id",
			"step_index",
			"step_attempt",
			"trace_id",
			"span_id",
			"parent_span_id",
			"start_time",
			"end_time",
			"name",
			"kind",
			"scope_name",
			"scope_version",
			"service_name",
			"attributes",
		},
		columns: map[string]knownColumn{
			"run_id":         {colType: ColumnTypeString, pathHints: rootHint(HintRunID), description: "The run this span belongs to."},
			"run_queued_at":  {colType: ColumnTypeDatetime, description: "When the run was queued."},
			"app_id":         {colType: ColumnTypeString, pathHints: rootHint(HintAppID), description: "The UUID of the app this run belongs to."},
			"function_id":    {colType: ColumnTypeString, pathHints: rootHint(HintFunctionID), description: "The UUID of the function this run belongs to."},
			"step_id":        {colType: ColumnTypeString, description: "The userland step ID this span was emitted within, if any."},
			"step_index":     {colType: ColumnTypeNumber, description: "The loop index of the step this span was emitted within."},
			"step_attempt":   {colType: ColumnTypeNumber, description: "The attempt number of the step this span was emitted within."},
			"trace_id":       {colType: ColumnTypeString, description: "The OpenTelemetry trace ID."},
			"span_id":        {colType: ColumnTypeString, description: "The unique OpenTelemetry span ID."},
			"parent_span_id": {colType: ColumnTypeString, description: "The parent span ID this span is nested under, if any."},
			"start_time":     {colType: ColumnTypeDatetime, description: "When this span started."},
			"end_time":       {colType: ColumnTypeDatetime, description: "When this span ended."},
			"name":           {colType: ColumnTypeString, description: "The name of this span."},
			"kind":           {colType: ColumnTypeString, description: "The OpenTelemetry span kind."},
			"scope_name":     {colType: ColumnTypeString, description: "The OpenTelemetry instrumentation scope name."},
			"scope_version":  {colType: ColumnTypeString, description: "The OpenTelemetry instrumentation scope version."},
			"service_name":   {colType: ColumnTypeString, description: "The service name that emitted this span."},
			"attributes":     {colType: ColumnTypeJSON, pathHints: spanAttrPathHints, jsonDecode: jsonDecodeAttrMap, description: "Span attributes as a Map(String, String)."},
		},
	},
	TableMetadata: {
		name:           TableMetadata,
		view:           "insights_metadata",
		description:    "Custom and automatic metadata recorded during runs, steps, and extended trace spans.",
		hasRunIDBounds: true,
		columnOrder: []string{
			"run_id",
			"run_queued_at",
			"updated_at",
			"app_id",
			"function_id",
			"app_name",
			"function_slug",
			"step_id",
			"step_index",
			"step_attempt",
			"span_id",
			"level",
			"step_type",
			"inngest_keys",
			"inngest",
			"metadata",
		},
		columns: map[string]knownColumn{
			"run_id":        {colType: ColumnTypeString, pathHints: rootHint(HintRunID), description: "The run this metadata belongs to."},
			"run_queued_at": {colType: ColumnTypeDatetime, description: "When the run was queued."},
			"updated_at":    {colType: ColumnTypeDatetime, description: "When this metadata row was last updated."},
			"app_id":        {colType: ColumnTypeString, pathHints: rootHint(HintAppID), description: "The UUID of the app this run belongs to."},
			"function_id":   {colType: ColumnTypeString, pathHints: rootHint(HintFunctionID), description: "The UUID of the function this run belongs to."},
			"app_name":      {colType: ColumnTypeString, pathHints: rootHint(HintAppID), description: "The name of the app this run belongs to."},
			"function_slug": {colType: ColumnTypeString, pathHints: rootHint(HintFunctionID), description: "The slug of the function this run belongs to."},
			"step_id":       {colType: ColumnTypeString, description: "The step ID this metadata belongs to, if any."},
			"step_index":    {colType: ColumnTypeNumber, description: "The loop index of the step this metadata belongs to."},
			"step_attempt":  {colType: ColumnTypeNumber, description: "The step attempt number this metadata belongs to."},
			"span_id":       {colType: ColumnTypeString, description: "The extended trace span ID this metadata belongs to, if any."},
			"level":         {colType: ColumnTypeString, description: "The scope level of this metadata: run, step, or extended_trace."},
			"step_type":     {colType: ColumnTypeString, description: "The step type (e.g. run, sleep, wait, invoke), if step-scoped."},
			"inngest_keys":  {colType: ColumnTypeJSON, description: "Array of automatic Inngest metadata kind keys present on this row."},
			"inngest":       {colType: ColumnTypeJSON, description: "Automatic metadata recorded by Inngest, keyed by kind."},
			"metadata":      {colType: ColumnTypeJSON, description: "Custom metadata recorded by your code, keyed by kind."},
		},
	},
	TableEvents: {
		name:           TableEvents,
		view:           "insights_events",
		description:    "Events sent to Inngest.",
		hasRunIDBounds: false,
		columnOrder: []string{
			"id",
			"name",
			"data",
			"v",
			"ts",
			"ts_dt",
			"received_at",
			"received_at_dt",
		},
		columns: map[string]knownColumn{
			"id":             {colType: ColumnTypeString, pathHints: rootHint(HintEventID), description: "The unique ID of the event."},
			"name":           {colType: ColumnTypeString, description: "The event's name."},
			"data":           {colType: ColumnTypeJSON, pathHints: eventDataHints, jsonDecode: jsonDecodeValue, description: "The event's JSON data payload."},
			"v":              {colType: ColumnTypeString, description: "The event's schema version, if set."},
			"ts":             {colType: ColumnTypeNumber, description: "Event timestamp in milliseconds since Unix epoch."},
			"ts_dt":          {colType: ColumnTypeDatetime, description: "Event timestamp as DateTime64."},
			"received_at":    {colType: ColumnTypeNumber, description: "When Inngest received the event in milliseconds since Unix epoch."},
			"received_at_dt": {colType: ColumnTypeDatetime, description: "When Inngest received the event as DateTime64."},
		},
	},
}

func stepColumnOrder() []string {
	return []string{
		"run_id",
		"run_queued_at",
		"app_id",
		"function_id",
		"queued_at",
		"started_at",
		"ended_at",
		"name",
		"type",
		"id",
		"loop_index",
		"attempt",
		"status",
		"output",
		"error",
		"attributes",
	}
}

func stepColumns(latestOnly bool) map[string]knownColumn {
	scope := "this step attempt"
	if latestOnly {
		scope = "this step's latest attempt"
	}
	return map[string]knownColumn{
		"run_id":        {colType: ColumnTypeString, pathHints: rootHint(HintRunID), description: "The run this step belongs to."},
		"run_queued_at": {colType: ColumnTypeDatetime, description: "When the parent run was queued."},
		"app_id":        {colType: ColumnTypeString, pathHints: rootHint(HintAppID), description: "The UUID of the app this run belongs to."},
		"function_id":   {colType: ColumnTypeString, pathHints: rootHint(HintFunctionID), description: "The UUID of the function this run belongs to."},
		"queued_at":     {colType: ColumnTypeDatetime, description: "When " + scope + " was queued."},
		"started_at":    {colType: ColumnTypeDatetime, description: "When " + scope + " started executing."},
		"ended_at":      {colType: ColumnTypeDatetime, description: "When " + scope + " finished."},
		"name":          {colType: ColumnTypeString, description: "The display name of this step."},
		"type":          {colType: ColumnTypeString, description: "The kind of step (e.g. run, sleep, wait, invoke)."},
		"id":            {colType: ColumnTypeString, description: "The userland step ID, shared across attempts."},
		"loop_index":    {colType: ColumnTypeNumber, description: "Zero-based repetition index for steps executed in a loop."},
		"attempt":       {colType: ColumnTypeNumber, description: "Zero-based attempt number for " + scope + "."},
		"status":        {colType: ColumnTypeString, description: "The status of " + scope + "."},
		"output":        {colType: ColumnTypeJSON, jsonDecode: jsonDecodeValue, description: "The output (JSON) of " + scope + ", once completed."},
		"error":         {colType: ColumnTypeJSON, jsonDecode: jsonDecodeValue, description: "The error details (JSON) of " + scope + ", if failed."},
		"attributes":    {colType: ColumnTypeJSON, pathHints: spanAttrPathHints, jsonDecode: jsonDecodeAttrMap, description: "Additional span attributes recorded for " + scope + "."},
	}
}
