package manager

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	sq "github.com/doug-martin/goqu/v9"
	_ "github.com/doug-martin/goqu/v9/dialect/postgres"
	_ "github.com/doug-martin/goqu/v9/dialect/sqlite3"
	sqexp "github.com/doug-martin/goqu/v9/exp"
	"github.com/elliotchance/orderedmap/v3"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/dateutil"
	dbpkg "github.com/inngest/inngest/pkg/db"
	"github.com/inngest/inngest/pkg/db/driverhelp"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/history"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/run"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/inngest/inngest/pkg/tracing/metadata"
	"github.com/inngest/inngest/pkg/tracing/metadata/extractors"
	"github.com/inngest/inngest/pkg/util"
	connpb "github.com/inngest/inngest/proto/gen/connect/v1"
	"github.com/oklog/ulid/v2"
)

const (
	forceHTTPS = false
)

var (
	// end represents a ulid ending with 'Z', eg. a far out cursor.
	endULID = ulid.ULID([16]byte{'Z'})
	nilUUID = uuid.UUID{}
)

// adapterWithHelpers extends db.Adapter with dialect-specific SQL helpers.
// Both sqlite.Adapter and postgres.Adapter implement this.
type adapterWithHelpers interface {
	dbpkg.Adapter
	Helpers() driverhelp.DialectHelpers
}

func New(adapter dbpkg.Adapter) cqrs.Manager {
	helperAdapter, ok := adapter.(adapterWithHelpers)
	if !ok {
		panic("bug: manager adapter does not implement dialect helpers")
	}

	// Force goqu to use prepared statements for consistency with sqlc
	sq.SetDefaultPrepared(true)
	return wrapper{
		adapter: helperAdapter,
		q:       helperAdapter.Q(),
	}
}

type wrapper struct {
	adapter adapterWithHelpers
	q       dbpkg.Querier
	tx      *sql.Tx
}

var (
	_ cqrs.Manager   = wrapper{}
	_ cqrs.TxManager = wrapper{}
)

func (w wrapper) dialect() string {
	return w.adapter.Helpers().GoquDialect()
}

func (w wrapper) helpers() driverhelp.DialectHelpers {
	return w.adapter.Helpers()
}

type normalizedSpan interface {
	GetTraceID() string
	GetRunID() string
	GetDynamicSpanID() sql.NullString
	GetParentSpanID() sql.NullString
	GetStartTime() interface{}
	GetEndTime() interface{}
	GetSpanFragments() any
}

func (w wrapper) GetSpansByRunID(ctx context.Context, runID ulid.ULID) (*cqrs.OtelSpan, error) {
	spans, err := w.q.GetSpansByRunID(ctx, runID.String())
	if err != nil {
		logger.StdlibLogger(ctx).Error("error getting spans by run ID", "error", err)
		return nil, err
	}

	return mapRootSpansFromRows(ctx, spans)
}

// GetSpansByRunIDsAndName returns spans by name with their current attribute
// values, merging in any updates applied later via UpdateSpan. The self-join
// on dynamic_span_id picks up follow-up rows (e.g. status flips, post-emit
// attribute stamps) that don't carry the span name and would otherwise be
// filtered out.
func (w wrapper) GetSpansByRunIDsAndName(
	ctx context.Context,
	runIDs []ulid.ULID,
	name string,
) (map[ulid.ULID][]*cqrs.OtelSpan, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}

	strIDs := make([]string, len(runIDs))
	for i, id := range runIDs {
		strIDs[i] = id.String()
	}

	rows, err := w.q.GetSpansByRunIDsAndName(ctx, strIDs, name)
	if err != nil {
		logger.StdlibLogger(ctx).Error("error getting spans by run IDs and name", "error", err)
		return nil, err
	}

	out := make(map[ulid.ULID][]*cqrs.OtelSpan, len(runIDs))
	for _, row := range rows {
		span, err := mapSpanFromRow(ctx, row, nil)
		if err != nil {
			return nil, err
		}
		out[span.RunID] = append(out[span.RunID], span)
	}

	return out, nil
}

var _ normalizedSpan = (*dbpkg.SpanRow)(nil)

func (w wrapper) GetRunSpanByRunID(ctx context.Context, runID ulid.ULID, accountID, workspaceID uuid.UUID) (*cqrs.OtelSpan, error) {
	// Ignore the workspace ID for now.
	span, err := w.q.GetRunSpanByRunID(ctx, dbpkg.GetRunSpanByRunIDParams{
		RunID:     runID.String(),
		AccountID: accountID.String(),
	})
	if err != nil {
		logger.StdlibLogger(ctx).Error("error getting span by run ID", "error", err)
		return nil, err
	}

	return mapSpanFromRow(ctx, span, nil)
}

func (w wrapper) GetStepSpanByStepID(ctx context.Context, runID ulid.ULID, stepID string, accountID, workspaceID uuid.UUID) (*cqrs.OtelSpan, error) {
	// Ignore the workspace ID for now.
	span, err := w.q.GetStepSpanByStepID(ctx, dbpkg.GetStepSpanByStepIDParams{
		RunID:     runID.String(),
		StepID:    stepID,
		AccountID: accountID.String(),
	})
	if err != nil {
		logger.StdlibLogger(ctx).Error("error getting step span by step ID", "error", err)
		return nil, err
	}

	return mapSpanFromRow(ctx, span, nil)
}

func (w wrapper) GetExecutionSpanByStepIDAndAttempt(ctx context.Context, runID ulid.ULID, stepID string, attempt int, accountID, workspaceID uuid.UUID) (*cqrs.OtelSpan, error) {
	// Ignore the workspace ID for now.
	span, err := w.q.GetExecutionSpanByStepIDAndAttempt(ctx, dbpkg.GetExecutionSpanByStepIDAndAttemptParams{
		RunID:       runID.String(),
		StepID:      stepID,
		StepAttempt: int64(attempt),
		AccountID:   accountID.String(),
	})
	if err != nil {
		logger.StdlibLogger(ctx).Error("error getting step execution span by step ID and attempt", "error", err)
		return nil, err
	}

	return mapSpanFromRow(ctx, span, nil)
}

func (w wrapper) GetLatestExecutionSpanByStepID(ctx context.Context, runID ulid.ULID, stepID string, accountID, workspaceID uuid.UUID) (*cqrs.OtelSpan, error) {
	// Ignore the workspace ID for now.
	span, err := w.q.GetLatestExecutionSpanByStepID(ctx, dbpkg.GetLatestExecutionSpanByStepIDParams{
		RunID:     runID.String(),
		StepID:    stepID,
		AccountID: accountID.String(),
	})
	if err != nil {
		logger.StdlibLogger(ctx).Error("error getting step execution span by step ID and attempt", "error", err)
		return nil, err
	}

	return mapSpanFromRow(ctx, span, nil)
}

func (w wrapper) GetSpanBySpanID(ctx context.Context, runID ulid.ULID, spanID string, accountID, workspaceID uuid.UUID) (*cqrs.OtelSpan, error) {
	// Ignore the workspace ID for now.
	span, err := w.q.GetSpanBySpanID(ctx, dbpkg.GetSpanBySpanIDParams{
		RunID:     runID.String(),
		SpanID:    spanID,
		AccountID: accountID.String(),
	})
	if err != nil {
		logger.StdlibLogger(ctx).Error("error getting step span by step ID", "error", err)
		return nil, err
	}

	return mapSpanFromRow(ctx, span, nil)
}

type IODynamicRef struct {
	OutputRef string
	InputRef  string
}

type spanRollupInfo struct {
	metadataByParent map[string][]*cqrs.SpanMetadata
	dynamicRefs      map[string]*IODynamicRef
	// otelToDynamic maps OTEL span IDs to their owning dynamic span ID.
	// This is needed because parent_span_id in the DB is an OTEL span ID,
	// but the span tree is keyed by dynamic_span_id.
	otelToDynamic map[string]string
	// aiEntries collects each rolled-up inngest.ai metadata entry, including
	// entries whose parent span is missing from the tree. Rolled-up values are
	// summed — never raw fragments — because the AI merge opcode makes a later
	// emission a per-key update of the same entry, not a new call.
	aiEntries []*cqrs.SpanMetadata
}

// fragmentAttributesJSON returns the attributes field of a span fragment as
// JSON bytes. The aggregation queries differ between backends: sqlite's
// json_object embeds JSON columns as quoted strings while postgres'
// json_build_object embeds jsonb as nested objects, so the decoded fragment
// can land here as either a string or a map[string]any.
func fragmentAttributesJSON(raw any) ([]byte, bool) {
	switch v := raw.(type) {
	case string:
		if v == "" {
			return nil, false
		}
		return []byte(v), true
	case map[string]any:
		byt, err := json.Marshal(v)
		if err != nil {
			return nil, false
		}
		return byt, true
	default:
		return nil, false
	}
}

func sortSpanFragments(fragments []map[string]any) {
	slices.SortStableFunc(fragments, func(a, b map[string]any) int {
		return cmp.Or(
			compareFragmentTime(a, b, "start_time"),
			compareFragmentTime(a, b, "end_time"),
			cmp.Compare(fragmentString(a, "span_id"), fragmentString(b, "span_id")),
		)
	})
}

func compareFragmentTime(a, b map[string]any, key string) int {
	at, aok := parseFragmentTime(a[key])
	bt, bok := parseFragmentTime(b[key])
	switch {
	case aok && bok:
		return at.Compare(bt)
	case aok:
		return -1
	case bok:
		return 1
	default:
		return 0
	}
}

func parseFragmentTime(raw any) (time.Time, bool) {
	s, ok := raw.(string)
	if !ok || s == "" {
		return time.Time{}, false
	}
	if idx := strings.Index(s, " m="); idx != -1 {
		s = s[:idx]
	}
	t, err := dateutil.ParseString(s)
	return t, err == nil
}

func fragmentString(fragment map[string]any, key string) string {
	if s, ok := fragment[key].(string); ok {
		return s
	}
	return ""
}

func mapSpanFromRow[T normalizedSpan](ctx context.Context, span T, info *spanRollupInfo) (*cqrs.OtelSpan, error) {
	// Use interface methods to get the fields directly
	traceID := span.GetTraceID()
	runIDStr := span.GetRunID()
	dynamicSpanID := span.GetDynamicSpanID()
	parentSpanID := span.GetParentSpanID()
	startTime := span.GetStartTime()
	endTime := span.GetEndTime()
	spanFragments := span.GetSpanFragments()

	var parsedStartTime time.Time
	switch v := startTime.(type) {
	case time.Time:
		parsedStartTime = v
	case string:
		st := strings.Split(v, " m=")[0]
		parsed, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", st)
		if err != nil {
			logger.StdlibLogger(ctx).Error("error parsing start time", "error", err)
			return nil, err
		}
		parsedStartTime = parsed
	default:
		return nil, fmt.Errorf("unexpected start time type: %T", startTime)
	}

	var parsedEndTime time.Time
	switch v := endTime.(type) {
	case time.Time:
		parsedEndTime = v
	case string:
		et := strings.Split(v, " m=")[0]
		parsed, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", et)
		if err != nil {
			logger.StdlibLogger(ctx).Error("error parsing end time", "error", err)
			return nil, err
		}
		parsedEndTime = parsed
	default:
		return nil, fmt.Errorf("unexpected end time type: %T", endTime)
	}

	var parentSpanIDPtr *string
	if parentSpanID.Valid {
		parentSpanIDPtr = &parentSpanID.String
	}

	runID, err := ulid.Parse(runIDStr)
	if err != nil {
		logger.StdlibLogger(ctx).Error("error parsing run ID from span", "error", err)
		return nil, err
	}

	newSpan := &cqrs.OtelSpan{
		RawOtelSpan: cqrs.RawOtelSpan{
			SpanID:       dynamicSpanID.String,
			TraceID:      traceID,
			ParentSpanID: parentSpanIDPtr,
			StartTime:    parsedStartTime,
			// NOTE:
			// The end time is only valid if this span denotes a step end, or the run end.
			// EG. if this is an "Executor.run" span, this would never have an end time.
			// However, this is the actual span commit time.  We must handle this when we
			// parse the spans.
			EndTime:    parsedEndTime,
			Name:       "",
			Attributes: make(map[string]any),
		},
		Status:          enums.StepStatusRunning,
		RunID:           runID,
		MarkedAsDropped: false,
	}

	var (
		outputSpanID *string
		inputSpanID  *string
		fragments    []map[string]any

		isMetadata bool
	)

	var spanFragmentsBytes []byte
	switch v := spanFragments.(type) {
	case string:
		spanFragmentsBytes = []byte(v)
	case json.RawMessage:
		spanFragmentsBytes = []byte(v)
	case []byte:
		spanFragmentsBytes = v
	default:
		return nil, fmt.Errorf("unexpected span fragments type: %T", spanFragments)
	}

	_ = json.Unmarshal(spanFragmentsBytes, &fragments)
	sortSpanFragments(fragments)

fragmentLoop:
	for _, fragment := range fragments {
		// Collect OTEL span IDs from fragments to build the reverse mapping.
		if otelSpanID, ok := fragment["span_id"].(string); ok && otelSpanID != "" && info != nil {
			info.otelToDynamic[otelSpanID] = dynamicSpanID.String
		}

		if name, ok := fragment["name"].(string); ok {
			switch {
			case strings.HasPrefix(name, "executor."):
				newSpan.Name = name
			case name == meta.SpanNameMetadata:
				newSpan.Name = name
				isMetadata = true
				break fragmentLoop
			}
		}

		if attrs, ok := fragmentAttributesJSON(fragment["attributes"]); ok {
			fragmentAttr := map[string]any{}
			if err := json.Unmarshal(attrs, &fragmentAttr); err != nil {
				logger.StdlibLogger(ctx).Error("error unmarshalling span attributes", "error", err)
				return nil, err
			}

			// A tick drawn again is the same span. The first time it was drawn
			// is when it happened, so a later fragment does not move it.
			if name, _ := fragment["name"].(string); name == meta.SpanNameTick {
				for _, key := range []string{meta.Attrs.TickAt.Key(), meta.Attrs.TickReadAt.Key()} {
					if _, seen := newSpan.RawOtelSpan.Attributes[key]; seen {
						delete(fragmentAttr, key)
					}
				}
			}

			maps.Copy(newSpan.RawOtelSpan.Attributes, fragmentAttr)

			if outputRef, ok := fragment["output_span_id"].(string); ok && info != nil {
				outputSpanID = &outputRef
				if io, ok := info.dynamicRefs[dynamicSpanID.String]; ok && io != nil {
					io.OutputRef = outputRef
				} else {
					info.dynamicRefs[dynamicSpanID.String] = &IODynamicRef{OutputRef: outputRef}
				}
			}

			if inputRef, ok := fragment["input_span_id"].(string); ok && info != nil {
				inputSpanID = &inputRef
				if io, ok := info.dynamicRefs[dynamicSpanID.String]; ok && io != nil {
					io.InputRef = inputRef
				} else {
					info.dynamicRefs[dynamicSpanID.String] = &IODynamicRef{InputRef: inputRef}
				}
			}
		}
	}

	if info != nil && isMetadata {
		rolled, err := rollupSpanMetadataFromFragments(ctx, fragments, parsedEndTime)
		if err != nil {
			logger.StdlibLogger(ctx).Error("error rolling up metadata span", "error", err)
		} else {
			if rolled.Kind == extractors.KindInngestAI {
				info.aiEntries = append(info.aiEntries, rolled)
			}
			if parentSpanIDPtr != nil {
				info.metadataByParent[*parentSpanIDPtr] = append(info.metadataByParent[*parentSpanIDPtr], rolled)
			}
		}
	}

	if err := cqrs.ApplyExtractedSpanAttributes(ctx, newSpan); err != nil {
		return nil, err
	}

	// If this span has finished, set a preliminary output ID.
	if (outputSpanID != nil && *outputSpanID != "") || (inputSpanID != nil && *inputSpanID != "") {
		newSpan.OutputID, err = encodeSpanOutputID(newSpan.RunID.String(), outputSpanID, inputSpanID)
		if err != nil {
			logger.StdlibLogger(ctx).Error("error encoding span identifier", "error", err)
			return nil, err
		}
	}

	return newSpan, nil
}

// Uses generics to accept slices of any type that implements normalizedSpan interface
func mapRootSpansFromRows[T normalizedSpan](ctx context.Context, spans []T) (*cqrs.OtelSpan, error) {
	// ordered map is required by subsequent gql mapping
	spanMap := orderedmap.NewOrderedMap[string, *cqrs.OtelSpan]()

	metadataByParent := make(map[string][]*cqrs.SpanMetadata)

	// A map of dynamic span IDs to the specific span ID that contains I/O
	dynamicRefs := make(map[string]*IODynamicRef)

	// Maps OTEL span IDs to their owning dynamic span ID.  Parent references
	// in the DB use OTEL span IDs, but the span tree is keyed by dynamic IDs.
	otelToDynamic := make(map[string]string)

	// Lookup maps for reparenting orphaned extended trace (userland) spans.
	// Keyed by stepID+attempt → dynamic span ID, populated during the first pass.
	// executor.step is the preferred parent; executor.execution is the fallback.
	stepSpanByKey := make(map[extendedTraceKey]string)
	execSpanByKey := make(map[extendedTraceKey]string)
	// Dynamic span IDs of all userland spans, used to detect interior nodes of
	// extended trace subtrees during the parent-child pass.
	userlandDynIDs := make(map[string]struct{})

	var root *cqrs.OtelSpan
	var runID ulid.ULID
	var err error
	var ticks []*cqrs.OtelSpan

	info := spanRollupInfo{
		dynamicRefs:      dynamicRefs,
		metadataByParent: metadataByParent,
		otelToDynamic:    otelToDynamic,
	}

	for _, span := range spans {
		newSpan, err := mapSpanFromRow(ctx, span, &info)
		if err != nil {
			return nil, err
		}

		// Skip spans that are read separately and shouldn't appear in the run's
		// trace tree. Metadata is attached to other spans. Defers are surfaced
		// in their own view.
		switch newSpan.Name {
		case meta.SpanNameMetadata, meta.SpanNameDefer:
			continue
		case meta.SpanNameTick:
			// Ticks ride on their parent's row.
			ticks = append(ticks, newSpan)
			continue
		}

		spanMap.Set(newSpan.SpanID, newSpan)

		if newSpan.Attributes != nil {
			// Track all userland spans so we can detect interior subtree nodes later.
			if newSpan.Attributes.IsUserland != nil && *newSpan.Attributes.IsUserland {
				userlandDynIDs[newSpan.SpanID] = struct{}{}
			}

			// Index step and execution spans so orphaned extended trace spans can be
			// reparented to their matching attempt during the parent-child pass below.
			// Both stepID and attempt must be present; without attempt there is no
			// unambiguous target to attach to.
			if newSpan.Attributes.StepID != nil && *newSpan.Attributes.StepID != "" &&
				newSpan.Attributes.StepAttempt != nil {
				key := newExtendedTraceKey(*newSpan.Attributes.StepID, *newSpan.Attributes.StepAttempt)
				switch newSpan.Name {
				case meta.SpanNameStep:
					stepSpanByKey[key] = newSpan.SpanID
				case meta.SpanNameExecution:
					execSpanByKey[key] = newSpan.SpanID
				}
			}
		}
	}

	// resolveDynamic looks up a dynamic span ID for the given ID, which may
	// be either a dynamic span ID (already in the map) or an OTEL span ID
	// that needs resolving via the otelToDynamic mapping.
	resolveDynamic := func(id string) (string, bool) {
		if _, ok := spanMap.Get(id); ok {
			return id, true
		}
		if dynID, ok := otelToDynamic[id]; ok {
			if _, ok := spanMap.Get(dynID); ok {
				return dynID, true
			}
		}
		return "", false
	}

	// Build a reverse lookup map for output references
	outputDynamicRefs := make(map[string]*string)
	for spanID, ioRef := range dynamicRefs {
		if ioRef != nil && ioRef.OutputRef != "" {
			outputDynamicRefs[ioRef.OutputRef] = &spanID
		}
	}

	// Build a reverse map from dynamic span IDs to their OTEL span IDs,
	// so metadata lookups below are O(1) instead of scanning the entire map.
	dynamicToOtelIDs := make(map[string][]string, len(otelToDynamic))
	for otelID, dynID := range otelToDynamic {
		dynamicToOtelIDs[dynID] = append(dynamicToOtelIDs[dynID], otelID)
	}

	// Reparent userland (extended trace) spans by (stepID, attempt).
	//
	// The SDK parents userland spans via OTel context, whose parent_span_id
	// linkage is unreliable across step attempts — e.g. an attempt-0 LLM span
	// can point at the attempt-1 step span, which resolves fine and would
	// otherwise leave the span on the wrong attempt. The trustworthy signal is
	// the (stepID, attempt) attribute pair, so override the parent of each
	// userland subtree ROOT to its matching step span (preferred) or execution
	// span (fallback).
	//
	// Interior nodes of a userland subtree (whose parent is itself a userland
	// span) are left untouched. The resolve-then-reparent loop below then
	// attaches each span to the corrected parent.
	parentIsUserland := func(parentID string) bool {
		if parentID == "" {
			return false
		}
		if _, ok := userlandDynIDs[parentID]; ok {
			return true
		}
		if dynID, ok := otelToDynamic[parentID]; ok {
			_, ok := userlandDynIDs[dynID]
			return ok
		}
		return false
	}
	for _, span := range spanMap.AllFromFront() {
		if span.Attributes == nil ||
			(span.Attributes.IsUserland == nil || !*span.Attributes.IsUserland) ||
			(span.Attributes.StepID == nil || *span.Attributes.StepID == "") ||
			span.Attributes.StepAttempt == nil {
			continue
		}
		// Only reparent roots of userland subtrees; interior nodes keep their parent.
		if span.ParentSpanID != nil && parentIsUserland(*span.ParentSpanID) {
			continue
		}
		key := newExtendedTraceKey(*span.Attributes.StepID, *span.Attributes.StepAttempt)
		target, found := stepSpanByKey[key]
		if !found {
			target, found = execSpanByKey[key]
		}
		if found {
			tid := target
			span.ParentSpanID = &tid
		}
	}

	isRoot := func(span *cqrs.OtelSpan) bool {
		return (span.Attributes.IsUserland == nil || !*span.Attributes.IsUserland) &&
			(span.ParentSpanID == nil || *span.ParentSpanID == "" || *span.ParentSpanID == "0000000000000000")
	}

	for _, span := range spanMap.AllFromFront() {
		// If we have an output reference for this span, set the appropriate
		// target span ID here
		if spanRefStr := span.Attributes.StepOutputRef; spanRefStr != nil && *spanRefStr != "" {
			if targetSpanID, ok := outputDynamicRefs[*spanRefStr]; ok {
				// We've found the span ID that we need to target for
				// this span. So let's use it!
				span.OutputID, err = encodeSpanOutputID(span.RunID.String(), targetSpanID, nil)
				if err != nil {
					logger.StdlibLogger(ctx).Error("error encoding span output ID", "error", err)
					return nil, err
				}
			}
		}

		// Attach metadata to spans. Metadata spans reference their parent by
		// OTEL span ID, so also check the otelToDynamic mapping.
		if metadata, ok := metadataByParent[span.SpanID]; ok {
			span.Metadata = metadata
		} else if otelIDs, ok := dynamicToOtelIDs[span.SpanID]; ok {
			// Check if any metadata references an OTEL span ID that
			// belongs to this dynamic span group.
			for _, otelID := range otelIDs {
				if metadata, ok := metadataByParent[otelID]; ok {
					span.Metadata = append(span.Metadata, metadata...)
				}
			}
		}

		if isRoot(span) {
			root, _ = spanMap.Get(span.SpanID)
			continue
		}

		// Resolve the parent span ID, which may be an OTEL span ID that
		// needs mapping to the parent's dynamic span ID.
		if parentDynID, ok := resolveDynamic(*span.ParentSpanID); ok {
			parent, _ := spanMap.Get(parentDynID)

			if !isRoot(parent) && span.Status != enums.StepStatusUnknown && span.Status != enums.StepStatusRunning && (parent.Status == enums.StepStatusUnknown || parent.Status == enums.StepStatusRunning) {
				parent.Status = span.Status
			}

			item, _ := spanMap.Get(span.SpanID)
			parent.Children = append(parent.Children, item)
		} else if span.Attributes != nil &&
			span.Attributes.IsUserland != nil && *span.Attributes.IsUserland &&
			span.Attributes.StepID != nil && *span.Attributes.StepID != "" &&
			span.Attributes.StepAttempt != nil {
			// Orphaned extended trace (userland) span. Only reparent if this is
			// the root of its subtree: if the unresolvable parent is itself a
			// userland span, this is an interior node and must not be lifted to a
			// step/execution parent.
			parentID := ""
			if span.ParentSpanID != nil {
				parentID = *span.ParentSpanID
			}
			parentIsUserland := false
			if parentID != "" {
				if _, ok := userlandDynIDs[parentID]; ok {
					parentIsUserland = true
				} else if dynID, ok := otelToDynamic[parentID]; ok {
					_, parentIsUserland = userlandDynIDs[dynID]
				}
			}
			if parentIsUserland {
				logger.StdlibLogger(ctx).Warn(
					"lost lineage detected",
					"spanID", span.SpanID,
					"parentSpanID", parentID,
				)
			} else {
				// Subtree root: reparent to the matching step or execution span.
				// Attempt must be present; without it there is no unambiguous target.
				key := newExtendedTraceKey(*span.Attributes.StepID, *span.Attributes.StepAttempt)
				parentDynID, found := stepSpanByKey[key]
				if !found {
					parentDynID, found = execSpanByKey[key]
				}
				if found {
					parent, _ := spanMap.Get(parentDynID)
					item, _ := spanMap.Get(span.SpanID)
					parent.Children = append(parent.Children, item)
				} else {
					logger.StdlibLogger(ctx).Warn(
						"lost lineage detected for extended trace span",
						"spanID", span.SpanID,
						"stepID", *span.Attributes.StepID,
						"stepAttempt", *span.Attributes.StepAttempt,
					)
				}
			}
		} else {
			logger.StdlibLogger(ctx).Warn(
				"lost lineage detected",
				"spanID", span.SpanID,
				"parentSpanID", span.ParentSpanID,
			)
		}
	}

	if root == nil {
		return nil, fmt.Errorf("no root span found for run %s", runID.String())
	}

	rollupTicks(ticks, resolveDynamic, spanMap)
	endWaitingReads(root)

	// Fold order doesn't matter: the builder rounds the summed cost to
	// extractors.RoundCost's granularity, absorbing float addition's order
	// sensitivity, and every other field is order-independent.
	aiUsage := extractors.NewAISummaryBuilder()
	hasStepAI := slices.ContainsFunc(info.aiEntries, func(md *cqrs.SpanMetadata) bool {
		return extractors.AIUsageStepScoped(md.Scope)
	})
	for _, md := range info.aiEntries {
		if !extractors.AIUsageEntryCounted(md.Scope, hasStepAI) {
			continue
		}
		if err := aiUsage.AddCall(md.Values); err != nil {
			logger.StdlibLogger(ctx).Warn(
				"skipping malformed inngest.ai metadata entry",
				"run_id", root.RunID.String(),
				"error", err,
			)
		}
	}

	sorter(root)
	computeAndAttachUsageMetadata(root)
	computeAndAttachAISummaryMetadata(ctx, root, aiUsage)

	return root, nil
}

// rollupTicks turns each tick into a child span of the row it belongs to. A
// message is drawn like an op of its parent: in the parent's group and with its
// origin, so it shows dimmed inside the group. An arrival has no duration. A
// read's message runs from the time it arrived, which it takes from the arrival
// tick of the same message, to the time it was read. A read's row lists the
// ids it took in its metadata.
func rollupTicks(ticks []*cqrs.OtelSpan, resolve func(string) (string, bool), spans *orderedmap.OrderedMap[string, *cqrs.OtelSpan]) {
	arrivals := map[string]time.Time{}
	for _, tick := range ticks {
		if tick.Attributes != nil && tick.Attributes.TickID != nil && tick.Attributes.TickAt != nil {
			arrivals[*tick.Attributes.TickID] = *tick.Attributes.TickAt
		}
	}

	reads := map[string]time.Time{}
	for _, tick := range ticks {
		if tick.Attributes != nil && tick.Attributes.TickID != nil && tick.Attributes.TickReadAt != nil {
			reads[*tick.Attributes.TickID] = *tick.Attributes.TickReadAt
		}
	}

	took := map[string][]string{}
	for _, tick := range ticks {
		attrs := tick.Attributes
		if attrs == nil || attrs.TickID == nil || tick.ParentSpanID == nil {
			continue
		}

		parentID, ok := resolve(*tick.ParentSpanID)
		if !ok {
			continue
		}
		parent, _ := spans.Get(parentID)

		start, end := time.Time{}, time.Time{}
		if attrs.TickAt != nil {
			start, end = *attrs.TickAt, *attrs.TickAt
		}
		if attrs.TickReadAt != nil {
			end = *attrs.TickReadAt
			start = end
			if at, ok := arrivals[*attrs.TickID]; ok {
				start = at
			}

			took[parentID] = append(took[parentID], *attrs.TickID)
		}

		// The tick also stays on its row, for a UI that draws it as a marker.
		rolled := &cqrs.SpanTick{ID: *attrs.TickID, Sources: []string{}, ReadAt: attrs.TickReadAt}
		if attrs.TickSources != nil {
			rolled.Sources = *attrs.TickSources
		}
		if at, ok := arrivals[rolled.ID]; ok {
			rolled.At = at
		}
		if readAt, ok := reads[rolled.ID]; ok && rolled.ReadAt == nil {
			rolled.ReadAt = &readAt
		}
		parent.Ticks = append(parent.Ticks, rolled)

		completed := enums.StepStatusCompleted
		name := *attrs.TickID
		tick.Name = meta.SpanNameStep
		tick.Status = completed
		attrs.StepName = &name
		attrs.StepID = &name
		attrs.DynamicStatus = &completed
		attrs.StartedAt = &start
		attrs.EndedAt = &end
		attrs.QueuedAt = &start
		tick.StartTime = start
		tick.EndTime = end
		if parent.Attributes != nil {
			attrs.StepSpanPath = parent.Attributes.StepSpanPath
			attrs.StepOrigin = parent.Attributes.StepOrigin
		}

		// A message is a sibling of its parent row, so the trace API puts it in
		// the same group. Under the row it would be taken for an attempt.
		holder := parent
		if parent.ParentSpanID != nil {
			if grandparentID, ok := resolve(*parent.ParentSpanID); ok {
				holder, _ = spans.Get(grandparentID)
			}
		}
		tick.ParentSpanID = &holder.SpanID
		holder.Children = append(holder.Children, tick)
	}

	for parentID, ids := range took {
		parent, _ := spans.Get(parentID)
		values, err := json.Marshal(ids)
		if err != nil {
			continue
		}

		parent.Metadata = append(parent.Metadata, &cqrs.SpanMetadata{
			Scope:     enums.MetadataScopeStep,
			Kind:      metadata.KindInngestInbox,
			Values:    metadata.Values{"messages": values},
			UpdatedAt: parent.EndTime,
		})
	}
}

// endWaitingReads draws what a run leaves open as ended once the run has ended:
// a read that is still waiting (it lost a race, so nothing woke it), and an
// inbox or listen row that was never closed. The first ends cancelled, since
// it never got an answer; the second ends with the run.
func endWaitingReads(root *cqrs.OtelSpan) {
	if !root.Status.IsEnded() {
		return
	}

	endedAt := root.EndTime
	if root.Attributes != nil && root.Attributes.EndedAt != nil {
		endedAt = *root.Attributes.EndedAt
	}

	var walk func(span *cqrs.OtelSpan)
	walk = func(span *cqrs.OtelSpan) {
		if span.Attributes != nil && span.Attributes.StepOp != nil {
			switch {
			case span.Status == enums.StepStatusWaiting && *span.Attributes.StepOp == enums.OpcodeSubscribeWait:
				span.Status = enums.StepStatusCancelled
				span.Attributes.DynamicStatus = &span.Status

				if span.Attributes.EndedAt == nil {
					span.Attributes.EndedAt = &endedAt
				}
			case span.Status == enums.StepStatusRunning && *span.Attributes.StepOp == enums.OpcodeSubscribe:
				span.Status = enums.StepStatusCompleted
				span.Attributes.DynamicStatus = &span.Status

				if span.Attributes.EndedAt == nil {
					span.Attributes.EndedAt = &endedAt
				}
			}
		}

		for _, child := range span.Children {
			walk(child)
		}
	}
	walk(root)
}

// rollupSpanMetadataFromFragments folds a (span, kind)'s metadata fragments in
// order. New writes are always set (see tracing.CreateMetadataSpanFromValues),
// so the latest fragment wins. The other ops are legacy, but stored fragments
// still carry them so Combine keeps folding them.
func rollupSpanMetadataFromFragments(ctx context.Context, fragments []map[string]any, updatedAt time.Time) (*cqrs.SpanMetadata, error) {
	ret := &cqrs.SpanMetadata{
		Values:    metadata.Values{},
		UpdatedAt: updatedAt,
	}

	for _, fragment := range fragments {
		attrs, ok := fragmentAttributesJSON(fragment["attributes"])
		if !ok {
			logger.StdlibLogger(ctx).Error("error unmarshalling metadata span kind, no attributes")
			continue
		}

		var fragmentAttr struct {
			Scope  *metadata.Scope  `json:"_inngest.metadata.scope"`
			Kind   *metadata.Kind   `json:"_inngest.metadata.kind"`
			Op     *metadata.Opcode `json:"_inngest.metadata.op"`
			Values *string          `json:"_inngest.metadata.values"`
		}
		if err := json.Unmarshal(attrs, &fragmentAttr); err != nil {
			logger.StdlibLogger(ctx).Error("error unmarshalling metadata span attributes", "error", err)
			return nil, err
		}

		switch {
		case fragmentAttr.Scope == nil:
			logger.StdlibLogger(ctx).Error("error unmarshalling metadata span kind")
			continue // TODO: err
		case fragmentAttr.Kind == nil:
			logger.StdlibLogger(ctx).Error("error unmarshalling metadata span kind")
			continue // TODO: err
		case fragmentAttr.Op == nil:
			logger.StdlibLogger(ctx).Error("error unmarshalling metadata span op")
			continue
		case fragmentAttr.Values == nil:
			logger.StdlibLogger(ctx).Error("error unmarshalling metadata span metadata")
			continue
		}

		if ret.Kind == "" && *fragmentAttr.Kind != "" {
			ret.Kind = *fragmentAttr.Kind
		} else if ret.Kind != *fragmentAttr.Kind {
			logger.StdlibLogger(ctx).Warn(
				"mismatch in metadata kind during rollup, skipping",
				"kinds", []metadata.Kind{ret.Kind, *fragmentAttr.Kind},
			)
			continue
		}

		if ret.Scope == enums.MetadataScopeUnknown && *fragmentAttr.Scope != enums.MetadataScopeUnknown {
			ret.Scope = *fragmentAttr.Scope
		} else if ret.Scope != *fragmentAttr.Scope {
			logger.StdlibLogger(ctx).Warn(
				"mismatch in metadata scope during rollup, skipping",
				"scopes", []metadata.Scope{ret.Scope, *fragmentAttr.Scope},
			)
			continue
		}

		var fragmentMetadata metadata.Values
		err := json.Unmarshal([]byte(*fragmentAttr.Values), &fragmentMetadata)
		if err != nil {
			logger.StdlibLogger(ctx).Error("error unmarshalling span metadata", "error", err)
			return nil, err
		}

		err = ret.Values.Combine(fragmentMetadata, *fragmentAttr.Op)
		if err != nil {
			logger.StdlibLogger(ctx).Error("error rolling up metadata span metadata", "error", err)
			return nil, err
		}
	}

	ret.IsUser = ret.Kind.IsUser()
	return ret, nil
}

// computeAndAttachUsageMetadata walks the span tree, sums the size of all
// non-usage metadata values, and attaches a synthetic "inngest.usage" metadata
// entry to the root span. Any previously stored usage metadata entries are
// removed first so the computed value is always authoritative.
func computeAndAttachUsageMetadata(root *cqrs.OtelSpan) {
	var totalSize int
	removeStoredUsage(root)
	walkMetadataSize(root, &totalSize)

	if totalSize <= 0 {
		return
	}

	ts := root.EndTime
	if ts.IsZero() {
		ts = root.StartTime
	}

	root.Metadata = append(root.Metadata, &cqrs.SpanMetadata{
		Scope:     enums.MetadataScopeRun,
		Kind:      "inngest.usage",
		Values:    metadata.Values{"metadata_bytes": json.RawMessage(strconv.Itoa(totalSize))},
		UpdatedAt: ts,
	})
}

func removeStoredUsage(span *cqrs.OtelSpan) {
	span.Metadata = slices.DeleteFunc(span.Metadata, func(m *cqrs.SpanMetadata) bool {
		return m.Kind == "inngest.usage"
	})
	for _, child := range span.Children {
		removeStoredUsage(child)
	}
}

func walkMetadataSize(span *cqrs.OtelSpan, total *int) {
	for _, md := range span.Metadata {
		*total += md.Values.Size()
	}
	for _, child := range span.Children {
		walkMetadataSize(child, total)
	}
}

// computeAndAttachAISummaryMetadata attaches a synthetic run-scoped
// "inngest.ai.summary" entry to the root span from a builder already seeded
// with every counted inngest.ai entry in the run. Like inngest.usage, the
// summary is recomputed on every read and never persisted. Unlike
// inngest.usage there is no strip-before-attach pass: the kind allowlist
// rejects writes of this kind, so no stored entry can exist to conflict.
//
// The builder is seeded flat rather than by walking the tree so that usage
// whose parent span is missing, dropped, or excluded from the tree still
// counts.
//
// The summary covers only this run. Usage from invoked child runs is never
// folded in, and a run with no in-run usage gets no summary at all.
func computeAndAttachAISummaryMetadata(ctx context.Context, root *cqrs.OtelSpan, builder *extractors.AISummaryBuilder) {
	if builder.Empty() {
		return
	}
	values, err := builder.Summary().Serialize()
	if err != nil {
		logger.StdlibLogger(ctx).Error("error serializing AI summary metadata", "error", err)
		return
	}

	ts := root.EndTime
	if ts.IsZero() {
		ts = root.StartTime
	}

	root.Metadata = append(root.Metadata, &cqrs.SpanMetadata{
		Scope:     enums.MetadataScopeRun,
		Kind:      extractors.KindInngestAISummary,
		Values:    values,
		UpdatedAt: ts,
	})
}

// extendedTraceKey is the map key used when indexing and reparenting orphaned
// extended trace spans. A zero Attempt means no attempt was recorded.
type extendedTraceKey struct {
	StepID  string
	Attempt int
}

func newExtendedTraceKey(stepID string, attempt int) extendedTraceKey {
	return extendedTraceKey{StepID: stepID, Attempt: attempt}
}

func encodeSpanOutputID(runID string, outputSpanID *string, inputSpanID *string) (*string, error) {
	p := true
	osid := ""
	if outputSpanID != nil {
		osid = *outputSpanID
	}

	id := &cqrs.SpanIdentifier{
		RunID:       runID,
		SpanID:      osid,
		InputSpanID: inputSpanID,
		Preview:     &p,
	}

	encoded, err := id.Encode()
	if err != nil {
		return nil, err
	}

	return &encoded, nil
}

func sorter(span *cqrs.OtelSpan) {
	sort.Slice(span.Children, func(i, j int) bool {
		if !span.Children[i].StartTime.Equal(span.Children[j].StartTime) {
			return span.Children[i].StartTime.Before(span.Children[j].StartTime)
		}

		// sort based on SpanID if two spans have equal timestamps
		return span.Children[i].SpanID < span.Children[j].SpanID
	})

	slices.SortFunc(span.Metadata, func(a, b *cqrs.SpanMetadata) int {
		return cmp.Or(
			cmp.Compare(a.Scope, b.Scope),
			cmp.Compare(a.Kind, b.Kind))
	})

	for _, child := range span.Children {
		sorter(child)
	}
}

// LoadFunction implements the state.FunctionLoader interface.
func (w wrapper) LoadFunction(ctx context.Context, envID, fnID uuid.UUID) (*state.ExecutorFunction, error) {
	// XXX: This doesn't store versions, as the dev server is currently ignorant to version.s
	fn, err := w.GetFunctionByInternalUUID(ctx, fnID)
	if err != nil {
		return nil, err
	}
	def, err := fn.InngestFunction()
	if err != nil {
		return nil, err
	}

	return &state.ExecutorFunction{
		Function: def,
		Paused:   false, // dev server does not support pausing
	}, nil
}

func (w wrapper) WithTx(ctx context.Context) (cqrs.TxManager, error) {
	if w.tx != nil {
		// Already in a tx else DB would be present.
		return w, nil
	}
	txAdapter, err := w.adapter.WithTx(ctx)
	if err != nil {
		return nil, err
	}

	// The tx adapter must implement adapterWithHelpers; this is guaranteed by
	// construction (both sqlite and postgres TxAdapter embed Adapter which has
	// Helpers()). A failure here is a programming error, not a runtime condition.
	txWithHelpers, ok := txAdapter.(adapterWithHelpers)
	if !ok {
		panic("bug: tx adapter does not implement adapterWithHelpers — ensure the concrete TxAdapter embeds Adapter")
	}

	return &wrapper{
		adapter: txWithHelpers,
		q:       txAdapter.Q(),
	}, nil
}

func (w wrapper) Commit(ctx context.Context) error {
	txAdapter, ok := w.adapter.(dbpkg.TxAdapter)
	if !ok {
		panic("bug: Commit called on a non-transaction wrapper")
	}
	return txAdapter.Commit(ctx)
}

func (w wrapper) Rollback(ctx context.Context) error {
	txAdapter, ok := w.adapter.(dbpkg.TxAdapter)
	if !ok {
		panic("bug: Rollback called on a non-transaction wrapper")
	}
	return txAdapter.Rollback(ctx)
}

func (w wrapper) GetLatestQueueSnapshot(ctx context.Context) (*cqrs.QueueSnapshot, error) {
	chunks, err := w.q.GetLatestQueueSnapshotChunks(ctx)
	if err != nil {
		return nil, fmt.Errorf("error getting queue snapshot: %w", err)
	}

	var data []byte
	for _, chunk := range chunks {
		data = append(data, chunk.Data...)
	}

	if len(data) == 0 {
		return nil, nil
	}

	var snapshot cqrs.QueueSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, fmt.Errorf("error unmarshalling queue snapshot: %w", err)
	}

	return &snapshot, nil
}

func (w wrapper) GetQueueSnapshot(ctx context.Context, snapshotID cqrs.SnapshotID) (*cqrs.QueueSnapshot, error) {
	chunks, err := w.q.GetQueueSnapshotChunks(ctx, snapshotID.String())
	if err != nil {
		return nil, fmt.Errorf("error getting queue snapshot: %w", err)
	}

	var data []byte
	for _, chunk := range chunks {
		data = append(data, chunk.Data...)
	}

	if len(data) == 0 {
		return nil, nil
	}

	var snapshot cqrs.QueueSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, fmt.Errorf("error unmarshalling queue snapshot: %w", err)
	}

	return &snapshot, nil
}

func (w wrapper) InsertQueueSnapshot(ctx context.Context, params cqrs.InsertQueueSnapshotParams) (cqrs.SnapshotID, error) {
	var snapshotID cqrs.SnapshotID

	byt, err := json.Marshal(params.Snapshot)
	if err != nil {
		return snapshotID, fmt.Errorf("error marshalling snapshot: %w", err)
	}

	var chunks [][]byte
	for len(byt) > 0 {
		if len(byt) > consts.StartMaxQueueChunkSize {
			chunks = append(chunks, byt[:consts.StartMaxQueueChunkSize])
			byt = byt[consts.StartMaxQueueChunkSize:]
		} else {
			chunks = append(chunks, byt)
			break
		}
	}

	snapshotID = ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)

	tx, err := w.WithTx(ctx)
	if err != nil {
		return snapshotID, fmt.Errorf("error starting transaction: %w", err)
	}

	// Insert each chunk of the snapshot.
	for i, chunk := range chunks {
		err = tx.InsertQueueSnapshotChunk(ctx, cqrs.InsertQueueSnapshotChunkParams{
			SnapshotID: snapshotID,
			ChunkID:    i,
			Chunk:      chunk,
		})
		if err != nil {
			return snapshotID, fmt.Errorf("error inserting queue snapshot chunk: %w", err)
		}
	}

	err = tx.Commit(ctx)
	if err != nil {
		return snapshotID, fmt.Errorf("error committing transaction: %w", err)
	}

	// Asynchronously remove old snapshots.
	go func() {
		_, _ = w.q.DeleteOldQueueSnapshots(ctx, consts.StartMaxQueueSnapshots)
	}()

	return snapshotID, nil
}

func (w wrapper) InsertQueueSnapshotChunk(ctx context.Context, params cqrs.InsertQueueSnapshotChunkParams) error {
	err := w.q.InsertQueueSnapshotChunk(ctx, dbpkg.InsertQueueSnapshotChunkParams{
		SnapshotID: params.SnapshotID.String(),
		ChunkID:    int64(params.ChunkID),
		Data:       params.Chunk,
	})
	if err != nil {
		return fmt.Errorf("error inserting queue snapshot chunk: %w", err)
	}

	return nil
}

//
// Apps
//

// GetApps returns active apps unless the filter requests archived apps.
func (w wrapper) GetApps(ctx context.Context, envID uuid.UUID, filter *cqrs.FilterAppParam) ([]*cqrs.App, error) {
	params := dbpkg.GetAppsParams{}
	if filter != nil {
		params.Cursor = filter.Cursor
		params.Limit = filter.Limit
		params.Archived = filter.Archived
		if filter.Method != nil {
			params.Method = filter.Method.String()
		}
	}

	data, err := w.q.GetApps(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("could not get apps: %w", err)
	}
	return domainToCQRSList(data, domainApp), nil
}

func (w wrapper) GetAppFunctionCounts(ctx context.Context, appIDs []uuid.UUID) (map[uuid.UUID]int, error) {
	result := make(map[uuid.UUID]int, len(appIDs))
	if len(appIDs) == 0 {
		return result, nil
	}
	counts, err := w.q.GetAppFunctionCounts(ctx, appIDs)
	if err != nil {
		return nil, fmt.Errorf("could not get function counts: %w", err)
	}
	for _, count := range counts {
		result[count.AppID] = count.FunctionCount
	}
	return result, nil
}

func (w wrapper) GetAppByChecksum(ctx context.Context, envID uuid.UUID, checksum string) (*cqrs.App, error) {
	app, err := w.q.GetAppByChecksum(ctx, checksum)
	if err != nil {
		return nil, err
	}
	return domainToCQRS(app, domainApp), nil
}

func (w wrapper) GetAppByID(ctx context.Context, id uuid.UUID) (*cqrs.App, error) {
	app, err := w.q.GetAppByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return domainToCQRS(app, domainApp), nil
}

func (w wrapper) GetAppByURL(ctx context.Context, envID uuid.UUID, url string) (*cqrs.App, error) {
	// Normalize the URL before inserting into the DB.
	url = util.NormalizeAppURL(url, forceHTTPS)

	app, err := w.q.GetAppByURL(ctx, url)
	if err != nil {
		return nil, err
	}
	return domainToCQRS(app, domainApp), nil
}

func (w wrapper) GetAppByName(ctx context.Context, envID uuid.UUID, name string) (*cqrs.App, error) {
	app, err := w.q.GetAppByName(ctx, name)
	if err != nil {
		return nil, err
	}
	return domainToCQRS(app, domainApp), nil
}

// GetAllApps returns all apps.
func (w wrapper) GetAllApps(ctx context.Context, envID uuid.UUID) ([]*cqrs.App, error) {
	apps, err := w.q.GetAllApps(ctx)
	if err != nil {
		return nil, err
	}
	return domainToCQRSList(apps, domainApp), nil
}

// InsertApp creates a new app.
func (w wrapper) UpsertApp(ctx context.Context, arg cqrs.UpsertAppParams) (*cqrs.App, error) {
	// Normalize the URL before inserting into the DB.
	arg.Url = util.NormalizeAppURL(arg.Url, forceHTTPS)

	if arg.Method == "" {
		arg.Method = enums.AppMethodServe.String()
	}

	app, err := w.q.UpsertApp(ctx, dbpkg.UpsertAppParams{
		ID:          arg.ID,
		Name:        arg.Name,
		SdkLanguage: arg.SdkLanguage,
		SdkVersion:  arg.SdkVersion,
		Framework:   arg.Framework,
		Metadata:    arg.Metadata,
		Status:      arg.Status,
		Error:       arg.Error,
		Checksum:    arg.Checksum,
		Url:         arg.Url,
		Method:      arg.Method,
		AppVersion:  sql.NullString{String: arg.AppVersion, Valid: arg.AppVersion != ""},
	})
	if err != nil {
		return nil, err
	}

	return domainToCQRS(app, domainApp), nil
}

// UpsertAppByName upserts on the partial unique index apps_name_active_key
// (name) WHERE archived_at IS NULL AND name <> "". The id provided in arg is
// only used for fresh inserts; on conflict, the existing row's id is kept,
// so SDK re-syncs adopt legacy URL-derived ids in place.
func (w wrapper) UpsertAppByName(ctx context.Context, arg cqrs.UpsertAppParams) (*cqrs.App, error) {
	arg.Url = util.NormalizeAppURL(arg.Url, forceHTTPS)

	if arg.Method == "" {
		arg.Method = enums.AppMethodServe.String()
	}

	app, err := w.q.UpsertAppByName(ctx, dbpkg.UpsertAppParams{
		ID:          arg.ID,
		Name:        arg.Name,
		SdkLanguage: arg.SdkLanguage,
		SdkVersion:  arg.SdkVersion,
		Framework:   arg.Framework,
		Metadata:    arg.Metadata,
		Status:      arg.Status,
		Error:       arg.Error,
		Checksum:    arg.Checksum,
		Url:         arg.Url,
		Method:      arg.Method,
		AppVersion:  sql.NullString{String: arg.AppVersion, Valid: arg.AppVersion != ""},
	})
	if err != nil {
		return nil, err
	}

	return domainToCQRS(app, domainApp), nil
}

func (w wrapper) UpdateAppError(ctx context.Context, arg cqrs.UpdateAppErrorParams) (*cqrs.App, error) {
	// Use the direct SQL UPDATE query instead of load-then-upsert
	app, err := w.q.UpdateAppError(ctx, dbpkg.UpdateAppErrorParams{
		ID:    arg.ID,
		Error: arg.Error,
	})
	if err != nil {
		return nil, err
	}
	return domainToCQRS(app, domainApp), nil
}

func (w wrapper) UpdateAppURL(ctx context.Context, arg cqrs.UpdateAppURLParams) (*cqrs.App, error) {
	// Normalize the URL before updating in the DB.
	arg.Url = util.NormalizeAppURL(arg.Url, forceHTTPS)

	// Use the direct SQL UPDATE query instead of delete-and-reinsert
	app, err := w.q.UpdateAppURL(ctx, dbpkg.UpdateAppURLParams{
		ID:  arg.ID,
		Url: arg.Url,
	})
	if err != nil {
		return nil, err
	}
	return domainToCQRS(app, domainApp), nil
}

// DeleteApp deletes an app
func (w wrapper) DeleteApp(ctx context.Context, id uuid.UUID) error {
	return w.q.DeleteApp(ctx, id)
}

//
// Functions
//

func (w wrapper) GetAppFunctions(ctx context.Context, appID uuid.UUID) ([]*cqrs.Function, error) {
	fns, err := w.q.GetAppFunctions(ctx, appID)
	if err != nil {
		return nil, err
	}

	return domainToCQRSList(fns, domainFunction), nil
}

func (w wrapper) GetFunctionByExternalID(ctx context.Context, wsID uuid.UUID, appID, fnSlug string) (*cqrs.Function, error) {
	fn, err := w.q.GetFunctionBySlug(ctx, fnSlug)
	if err != nil {
		return nil, err
	}

	return domainToCQRS(fn, domainFunction), nil
}

func (w wrapper) GetFunctionByInternalUUID(ctx context.Context, fnID uuid.UUID) (*cqrs.Function, error) {
	fn, err := w.q.GetFunctionByID(ctx, fnID)
	if err != nil {
		return nil, err
	}

	return domainToCQRS(fn, domainFunction), nil
}

func (w wrapper) GetActiveFunctionByAppAndSlug(ctx context.Context, appName string, slug string) (*cqrs.Function, error) {
	fn, err := w.q.GetFunctionByAppNameAndSlug(ctx, appName, slug)
	if err != nil {
		return nil, err
	}

	return domainToCQRS(fn, domainFunction), nil
}

func (w wrapper) GetFunctions(ctx context.Context) ([]*cqrs.Function, error) {
	fns, err := w.q.GetFunctions(ctx)
	if err != nil {
		return nil, err
	}

	return domainToCQRSList(fns, domainFunction), nil
}

func (w wrapper) GetFunctionsBySlugs(ctx context.Context, slugs []string) ([]*cqrs.Function, error) {
	fns, err := w.q.GetFunctionsBySlugs(ctx, slugs)
	if err != nil {
		return nil, err
	}

	return domainToCQRSList(fns, domainFunction), nil
}

func (w wrapper) GetFunctionsByAppInternalID(ctx context.Context, appID uuid.UUID) ([]*cqrs.Function, error) {
	fns, err := w.q.GetAppFunctions(ctx, appID)
	if err != nil {
		return nil, err
	}

	return domainToCQRSList(fns, domainFunction), nil
}

func (w wrapper) GetFunctionsByAppExternalID(ctx context.Context, workspaceID uuid.UUID, appID string) ([]*cqrs.Function, error) {
	return w.GetFunctionsByApp(ctx, cqrs.GetFunctionsByAppOpts{
		WorkspaceID: workspaceID,
		AppName:     appID,
	})
}

func (w wrapper) GetFunctionsByApp(ctx context.Context, opts cqrs.GetFunctionsByAppOpts) ([]*cqrs.Function, error) {
	// Ignore the workspace ID for now.
	fns, err := w.q.GetFunctionsByApp(ctx, dbpkg.GetFunctionsByAppParams{
		AppID:     opts.AppID,
		AppName:   opts.AppName,
		Cursor:    opts.Cursor,
		LimitRows: int64(opts.Limit),
		Archived:  opts.Archived,
	})
	if err != nil {
		return nil, err
	}

	return domainToCQRSList(fns, domainFunction), nil
}

func (w wrapper) UpsertFunction(ctx context.Context, params cqrs.UpsertFunctionParams) (*cqrs.Function, error) {
	fn, err := w.q.UpsertFunction(ctx, dbpkg.UpsertFunctionParams{
		ID:        params.ID,
		AppID:     params.AppID,
		Name:      params.Name,
		Slug:      params.Slug,
		Config:    params.Config,
		CreatedAt: params.CreatedAt,
	})
	if err != nil {
		return nil, err
	}

	return domainToCQRS(fn, domainFunction), nil
}

func (w wrapper) DeleteFunctionsByAppID(ctx context.Context, appID uuid.UUID) error {
	return w.q.DeleteFunctionsByAppID(ctx, appID)
}

func (w wrapper) DeleteFunctionsByIDs(ctx context.Context, ids []uuid.UUID) error {
	return w.q.DeleteFunctionsByIDs(ctx, ids)
}

func (w wrapper) UpdateFunctionConfig(ctx context.Context, arg cqrs.UpdateFunctionConfigParams) (*cqrs.Function, error) {
	fn, err := w.q.UpdateFunctionConfig(ctx, dbpkg.UpdateFunctionConfigParams{
		ID:     arg.ID,
		Config: arg.Config,
	})
	if err != nil {
		return nil, err
	}

	return domainToCQRS(fn, domainFunction), nil
}

//
// Events
//

func (w wrapper) InsertEvent(ctx context.Context, e cqrs.Event) error {
	data, err := json.Marshal(e.EventData)
	if err != nil {
		return err
	}
	user, err := json.Marshal(e.EventUser)
	if err != nil {
		return err
	}
	evt := dbpkg.InsertEventParams{
		InternalID: e.ID,
		ReceivedAt: time.Now(),
		EventID:    e.EventID,
		EventName:  e.EventName,
		EventData:  string(data),
		EventUser:  string(user),
		EventV: sql.NullString{
			Valid:  e.EventVersion != "",
			String: e.EventVersion,
		},
		EventTs: time.UnixMilli(e.EventTS),
		Pending: sql.NullBool{Bool: e.Pending, Valid: e.Pending},
	}
	return w.q.InsertEvent(ctx, evt)
}

func (w wrapper) FinishPendingEvent(ctx context.Context, internalID ulid.ULID) error {
	return w.q.FinishPendingEvent(ctx, internalID)
}

func (w wrapper) FinishPendingEventsBefore(ctx context.Context, t time.Time) error {
	return w.q.FinishPendingEventsBefore(ctx, ulidAt(t))
}

func (w wrapper) GetPendingEventsBefore(ctx context.Context, t time.Time) ([]*cqrs.Event, error) {
	objs, err := w.q.GetPendingEventsBefore(ctx, ulidAt(t))
	if err != nil {
		return nil, err
	}

	return domainToCQRSList(objs, domainEvent), nil
}

// ulidAt returns the lowest ULID for the given time.
func ulidAt(t time.Time) (id ulid.ULID) {
	_ = id.SetTime(ulid.Timestamp(t))
	return id
}

func (w wrapper) InsertEventBatch(ctx context.Context, eb cqrs.EventBatch) error {
	evtIDs := make([]string, len(eb.Events))
	for i, evt := range eb.Events {
		evtIDs[i] = evt.GetInternalID().String()
	}

	batch := dbpkg.InsertEventBatchParams{
		ID:          eb.ID,
		AccountID:   eb.AccountID,
		WorkspaceID: eb.WorkspaceID,
		AppID:       eb.AppID,
		WorkflowID:  eb.FunctionID,
		RunID:       eb.RunID,
		StartedAt:   eb.StartedAt(),
		ExecutedAt:  eb.ExecutedAt(),
		EventIds:    []byte(strings.Join(evtIDs, ",")),
	}

	return w.q.InsertEventBatch(ctx, batch)
}

func (w wrapper) GetEventByInternalID(ctx context.Context, internalID ulid.ULID) (*cqrs.Event, error) {
	obj, err := w.q.GetEventByInternalID(ctx, internalID)
	if err != nil {
		return nil, err
	}

	return domainToCQRS(obj, domainEvent), nil
}

func (w wrapper) GetEventBatchesByEventID(ctx context.Context, eventID ulid.ULID) ([]*cqrs.EventBatch, error) {
	batches, err := w.q.GetEventBatchesByEventID(ctx, eventID.String())
	if err != nil {
		return nil, err
	}

	return domainToCQRSList(batches, domainEventBatch), nil
}

func (w wrapper) GetEventBatchByRunID(ctx context.Context, runID ulid.ULID) (*cqrs.EventBatch, error) {
	obj, err := w.q.GetEventBatchByRunID(ctx, runID)
	if err != nil {
		return nil, err
	}

	return domainToCQRS(obj, domainEventBatch), nil
}

func (w wrapper) GetEventsByInternalIDs(ctx context.Context, ids []ulid.ULID) ([]*cqrs.Event, error) {
	objs, err := w.q.GetEventsByInternalIDs(ctx, ids)
	if err != nil {
		return nil, err
	}

	return domainToCQRSList(objs, domainEvent), nil
}

func (w wrapper) GetEventsByExpressions(ctx context.Context, cel []string) ([]*cqrs.Event, error) {
	expHandler, err := run.NewExpressionHandler(ctx,
		run.WithExpressionHandlerExpressions(cel),
	)
	if err != nil {
		return nil, err
	}
	prefilters, err := expHandler.ToSQLFilters(ctx)
	if err != nil {
		return nil, err
	}

	sql, args, err := sq.Dialect(w.dialect()).
		From("events").
		Select(
			"internal_id",
			"account_id",
			"workspace_id",
			"source",
			"source_id",
			"received_at",
			"event_id",
			"event_name",
			"event_data",
			"event_user",
			"event_v",
			"event_ts",
		).
		Where(prefilters...).
		Order(sq.C("received_at").Desc()).
		ToSQL()
	if err != nil {
		return nil, err
	}

	rows, err := w.adapter.Conn().QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := []*cqrs.Event{}
	for rows.Next() {
		data := dbpkg.Event{}
		if err := rows.Scan(
			&data.InternalID,
			&data.AccountID,
			&data.WorkspaceID,
			&data.Source,
			&data.SourceID,
			&data.ReceivedAt,
			&data.EventID,
			&data.EventName,
			&data.EventData,
			&data.EventUser,
			&data.EventV,
			&data.EventTs,
		); err != nil {
			return nil, err
		}

		evt := domainEvent(&data)

		ok, err := expHandler.MatchEventExpressions(ctx, evt.GetEvent())
		if err != nil {
			return nil, err
		}
		if ok {
			res = append(res, evt)
		}
	}

	return res, nil
}

func (w wrapper) GetEvent(ctx context.Context, internalID ulid.ULID, accountID uuid.UUID, workspaceID uuid.UUID) (*cqrs.Event, error) {
	return w.GetEventByInternalID(ctx, internalID)
}

func (w wrapper) GetEvents(ctx context.Context, accountID uuid.UUID, workspaceID uuid.UUID, opts *cqrs.WorkspaceEventsOpts) ([]*cqrs.Event, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	var exactEventID string
	var hasExactEventID bool
	if opts.CEL != "" {
		exactEventID, hasExactEventID = parseExactEventIDCEL(opts.CEL)
		if !hasExactEventID {
			return nil, fmt.Errorf("CEL event search requires --clickhouse-reads or --duckdb-reads")
		}
	}
	if opts.Cursor == nil {
		opts.Cursor = &endULID
	}

	builder := newEventsQueryBuilder(ctx, *opts)
	filter := builder.filter
	if hasExactEventID {
		filter = append(filter, sq.C("event_id").Eq(exactEventID))
	}
	order := builder.order

	sql, args, err := sq.Dialect(w.dialect()).
		From("events").
		Select(
			"internal_id",
			"account_id",
			"workspace_id",
			"source",
			"source_id",
			"received_at",
			"event_id",
			"event_name",
			"event_data",
			"event_user",
			"event_v",
			"event_ts",
		).
		Where(filter...).
		Order(order...).
		Limit(uint(opts.Limit)).
		ToSQL()
	if err != nil {
		return nil, err
	}

	rows, err := w.adapter.Conn().QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*cqrs.Event, 0, opts.Limit)
	for rows.Next() {
		data := dbpkg.Event{}
		if err := rows.Scan(
			&data.InternalID,
			&data.AccountID,
			&data.WorkspaceID,
			&data.Source,
			&data.SourceID,
			&data.ReceivedAt,
			&data.EventID,
			&data.EventName,
			&data.EventData,
			&data.EventUser,
			&data.EventV,
			&data.EventTs,
		); err != nil {
			return nil, err
		}
		out = append(out, domainToCQRS(&data, domainEvent))
	}

	return out, nil
}

func (w wrapper) GetEventsCount(ctx context.Context, accountID uuid.UUID, workspaceID uuid.UUID, opts cqrs.WorkspaceEventsOpts) (int64, error) {
	if err := opts.Validate(); err != nil {
		return 0, err
	}
	var exactEventID string
	var hasExactEventID bool
	if opts.CEL != "" {
		exactEventID, hasExactEventID = parseExactEventIDCEL(opts.CEL)
		if !hasExactEventID {
			return 0, fmt.Errorf("CEL event search requires --clickhouse-reads or --duckdb-reads")
		}
	}

	// We don't want to consider cursor pagination for total count, so overwrite input param
	opts.Cursor = &endULID

	builder := newEventsQueryBuilder(ctx, opts)
	filter := builder.filter
	if hasExactEventID {
		filter = append(filter, sq.C("event_id").Eq(exactEventID))
	}
	// ignore builder.order for count queries, it will error on Postgres

	sql, args, err := sq.Dialect(w.dialect()).
		From("events").
		Select(sq.COUNT("*").As("count")).
		Where(filter...).
		ToSQL()
	if err != nil {
		return 0, err
	}

	var count int64
	err = w.adapter.Conn().QueryRowContext(ctx, sql, args...).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

type eventsQueryBuilder struct {
	filter []sq.Expression
	order  []sqexp.OrderedExpression
}

func newEventsQueryBuilder(ctx context.Context, opt cqrs.WorkspaceEventsOpts) *eventsQueryBuilder {
	filter := []sq.Expression{}

	filter = append(filter, sq.C("received_at").Lte(opt.Newest))
	filter = append(filter, sq.C("received_at").Gte(opt.Oldest))
	if opt.Cursor != nil {
		filter = append(filter, sq.C("internal_id").Lt(*opt.Cursor))
	}

	if len(opt.Names) > 0 {
		filter = append(filter, sq.C("event_name").In(opt.Names))
	}
	if !opt.IncludeInternalEvents {
		filter = append(filter, sq.C("event_name").NotLike("inngest/%"))
	}

	order := []sqexp.OrderedExpression{}
	order = append(order, sq.C("internal_id").Desc())

	return &eventsQueryBuilder{
		filter: filter,
		order:  order,
	}
}

// parseExactEventIDCEL recognizes a single exact equality filter of the form
// `event.id == "<value>"` (issued when resolving external event ID deep links
// to an internal ULID) so SQLite/Postgres managers can resolve external event
// IDs even without --clickhouse-reads or --duckdb-reads.
func parseExactEventIDCEL(cel string) (string, bool) {
	s := strings.TrimSpace(cel)
	rest, ok := strings.CutPrefix(s, "event.id")
	if !ok {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	rest, ok = strings.CutPrefix(rest, "==")
	if !ok {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if len(rest) < 2 || rest[0] != '"' {
		return "", false
	}
	var value string
	if err := json.Unmarshal([]byte(rest), &value); err != nil {
		return "", false
	}
	return value, true
}

func (w wrapper) GetEventsIDbound(
	ctx context.Context,
	ids cqrs.IDBound,
	limit int,
	includeInternal bool,
) ([]*cqrs.Event, error) {
	if ids.Before == nil {
		ids.Before = &endULID
	}

	if ids.After == nil {
		ids.After = &ulid.Zero
	}

	evts, err := w.q.GetEventsIDbound(ctx, dbpkg.GetEventsIDboundParams{
		After:           *ids.After,
		Before:          *ids.Before,
		IncludeInternal: strconv.FormatBool(includeInternal),
		Limit:           int64(limit),
	})
	if err != nil {
		return []*cqrs.Event{}, err
	}

	return domainToCQRSList(evts, domainEvent), nil
}

//
// Function runs
//

func (w wrapper) InsertFunctionRun(ctx context.Context, e cqrs.FunctionRun) error {
	run := dbpkg.InsertFunctionRunParams{
		RunID:           e.RunID,
		RunStartedAt:    e.RunStartedAt,
		FunctionID:      e.FunctionID,
		FunctionVersion: e.FunctionVersion,
		TriggerType:     "event",
		EventID:         e.EventID,
		WorkspaceID:     e.WorkspaceID,
	}

	// Handle nullable fields
	if e.BatchID != nil {
		run.BatchID = *e.BatchID
	}
	if e.OriginalRunID != nil {
		run.OriginalRunID = *e.OriginalRunID
	}
	if e.Cron != nil {
		run.Cron = sql.NullString{
			Valid:  true,
			String: *e.Cron,
		}
	}

	return w.q.InsertFunctionRun(ctx, run)
}

func (w wrapper) GetFunctionRunsFromEvents(
	ctx context.Context,
	accountID uuid.UUID,
	workspaceID uuid.UUID,
	eventIDs []ulid.ULID,
) ([]*cqrs.FunctionRun, error) {
	runs, err := w.q.GetFunctionRunsFromEvents(ctx, eventIDs)
	if err != nil {
		return nil, err
	}
	result := []*cqrs.FunctionRun{}
	for _, item := range runs {
		result = append(result, toCQRSRun(item.FunctionRun, item.FunctionFinish))
	}
	return result, nil
}

func (w wrapper) GetFunctionRun(
	ctx context.Context,
	accountID uuid.UUID,
	workspaceID uuid.UUID,
	id ulid.ULID,
) (*cqrs.FunctionRun, error) {
	item, err := w.q.GetFunctionRun(ctx, id)
	if err != nil {
		return nil, err
	}
	return toCQRSRun(item.FunctionRun, item.FunctionFinish), nil
}

func (w wrapper) GetFunctionRunsTimebound(ctx context.Context, t cqrs.Timebound, limit int) ([]*cqrs.FunctionRun, error) {
	after := time.Time{}                           // after the beginning of time, eg all
	before := time.Now().Add(time.Hour * 24 * 365) // before 1 year in the future, eg all
	if t.After != nil {
		after = *t.After
	}
	if t.Before != nil {
		before = *t.Before
	}

	runs, err := w.q.GetFunctionRunsTimebound(ctx, dbpkg.GetFunctionRunsTimeboundParams{
		Before: before,
		After:  after,
		Limit:  int64(limit),
	})
	if err != nil {
		return nil, err
	}
	result := []*cqrs.FunctionRun{}
	for _, item := range runs {
		result = append(result, toCQRSRun(item.FunctionRun, item.FunctionFinish))
	}
	return result, nil
}

func (w wrapper) GetFunctionRunFinishesByRunIDs(
	ctx context.Context,
	accountID uuid.UUID,
	workspaceID uuid.UUID,
	runIDs []ulid.ULID,
) ([]*cqrs.FunctionRunFinish, error) {
	finish, err := w.q.GetFunctionRunFinishesByRunIDs(ctx, runIDs)
	if err != nil {
		return nil, err
	}
	return domainToCQRSList(finish, domainFunctionFinish), nil
}

//
// History
//

func (w wrapper) InsertHistory(ctx context.Context, h history.History) error {
	params, err := convertHistoryToWriter(h)
	if err != nil {
		return err
	}
	return w.q.InsertHistory(ctx, *params)
}

func (w wrapper) GetFunctionRunHistory(ctx context.Context, runID ulid.ULID) ([]*history.History, error) {
	_, err := w.q.GetFunctionRunHistory(ctx, runID)
	// TODO: Convert history
	return nil, err
}

func toCQRSRun(run dbpkg.FunctionRun, finish dbpkg.FunctionFinish) *cqrs.FunctionRun {
	copied := cqrs.FunctionRun{
		RunID:           run.RunID,
		RunStartedAt:    run.RunStartedAt,
		FunctionID:      run.FunctionID,
		FunctionVersion: run.FunctionVersion,
		EventID:         run.EventID,
		WorkspaceID:     run.WorkspaceID,
	}
	if !run.BatchID.IsZero() {
		copied.BatchID = &run.BatchID
	}
	if !run.OriginalRunID.IsZero() {
		copied.OriginalRunID = &run.OriginalRunID
	}
	if run.Cron.Valid {
		copied.Cron = &run.Cron.String
	}
	if finish.Status.Valid {
		copied.Status, _ = enums.RunStatusString(finish.Status.String)
		copied.Output = util.EnsureJSON(json.RawMessage(finish.Output.String))
		copied.EndedAt = &finish.CreatedAt.Time
	}
	return &copied
}

//
// Trace
//

func (w wrapper) InsertSpan(ctx context.Context, span *cqrs.Span) error {
	params := &dbpkg.InsertTraceParams{
		Timestamp:       span.Timestamp,
		TimestampUnixMs: span.Timestamp.UnixMilli(),
		TraceID:         span.TraceID,
		SpanID:          span.SpanID,
		SpanName:        span.SpanName,
		SpanKind:        span.SpanKind,
		ServiceName:     span.ServiceName,
		ScopeName:       span.ScopeName,
		ScopeVersion:    span.ScopeVersion,
		Duration:        int64(span.Duration / time.Millisecond),
		StatusCode:      span.StatusCode,
	}

	if span.RunID != nil {
		params.RunID = *span.RunID
	}
	if span.ParentSpanID != nil {
		params.ParentSpanID = sql.NullString{String: *span.ParentSpanID, Valid: true}
	}
	if span.TraceState != nil {
		params.TraceState = sql.NullString{String: *span.TraceState, Valid: true}
	}
	if byt, err := json.Marshal(span.ResourceAttributes); err == nil {
		params.ResourceAttributes = byt
	}
	if byt, err := json.Marshal(span.SpanAttributes); err == nil {
		params.SpanAttributes = byt
	}
	if byt, err := json.Marshal(span.Events); err == nil {
		params.Events = byt
	}
	if byt, err := json.Marshal(span.Links); err == nil {
		params.Links = byt
	}
	if span.StatusMessage != nil {
		params.StatusMessage = sql.NullString{String: *span.StatusMessage, Valid: true}
	}

	return w.q.InsertTrace(ctx, *params)
}

func (w wrapper) InsertTraceRun(ctx context.Context, run *cqrs.TraceRun) error {
	runid, err := ulid.Parse(run.RunID)
	if err != nil {
		return fmt.Errorf("error parsing runID as ULID: %w", err)
	}

	params := dbpkg.InsertTraceRunParams{
		AccountID:   run.AccountID,
		WorkspaceID: run.WorkspaceID,
		AppID:       run.AppID,
		FunctionID:  run.FunctionID,
		TraceID:     []byte(run.TraceID),
		SourceID:    run.SourceID,
		RunID:       runid,
		QueuedAt:    run.QueuedAt.UnixMilli(),
		StartedAt:   run.StartedAt.UnixMilli(),
		EndedAt:     run.EndedAt.UnixMilli(),
		Status:      run.Status.ToCode(),
		TriggerIds:  []byte{},
		Output:      run.Output,
		IsDebounce:  run.IsDebounce,
		HasAi:       run.HasAI,
	}

	if run.BatchID != nil {
		params.BatchID = *run.BatchID
	}
	if run.CronSchedule != nil {
		params.CronSchedule = sql.NullString{String: *run.CronSchedule, Valid: true}
	}
	if len(run.TriggerIDs) > 0 {
		params.TriggerIds = []byte(strings.Join(run.TriggerIDs, ","))
	}

	return w.q.InsertTraceRun(ctx, params)
}

func traceRunStatusFromDB(status int64) enums.RunStatus {
	if decoded := enums.RunCodeToStatus(status); decoded != enums.RunStatusUnknown {
		return decoded
	}
	raw := enums.RunStatus(status)
	if raw.IsARunStatus() {
		return raw
	}
	return enums.RunStatusUnknown
}

func runStatusFromSpanStatus(status *string) (enums.RunStatus, bool) {
	if status == nil || *status == "" {
		return enums.RunStatusUnknown, false
	}
	if stepStatus, err := enums.StepStatusString(*status); err == nil && stepStatus != enums.StepStatusUnknown {
		return enums.StepStatusToRunStatus(stepStatus), true
	}
	if runStatus, err := enums.RunStatusString(*status); err == nil && runStatus != enums.RunStatusUnknown {
		return runStatus, true
	}
	return enums.RunStatusUnknown, false
}

func traceRunStatusDBValues(status enums.RunStatus) []int64 {
	values := []int64{status.ToCode()}
	raw := int64(status)
	if raw != values[0] {
		values = append(values, raw)
	}
	return values
}

type traceRunCursorFilter struct {
	ID    string
	Value int64
}

func (w wrapper) FindOrBuildTraceRun(ctx context.Context, opts cqrs.FindOrCreateTraceRunOpt) (*cqrs.TraceRun, error) {
	run, err := w.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: opts.RunID})
	if err == nil {
		return run, nil
	}

	new := cqrs.TraceRun{
		AccountID:   opts.AccountID,
		WorkspaceID: opts.WorkspaceID,
		AppID:       opts.AppID,
		FunctionID:  opts.FunctionID,
		RunID:       opts.RunID.String(),
		TraceID:     opts.TraceID,
		QueuedAt:    ulid.Time(opts.RunID.Time()),
		TriggerIDs:  []string{},
		Status:      enums.RunStatusUnknown,
	}

	return &new, nil
}

func (w wrapper) GetTraceRunsByTriggerID(ctx context.Context, triggerID ulid.ULID) ([]*cqrs.TraceRun, error) {
	// convert db.TraceRun{} to cqrs.TraceRun{}
	sqlcTraceRuns, err := w.q.GetTraceRunsByTriggerId(ctx, triggerID.String())
	if err != nil {
		return nil, err
	}
	cqrsTraceRuns := make([]*cqrs.TraceRun, len(sqlcTraceRuns))
	for i, run := range sqlcTraceRuns {
		cqrsTraceRuns[i] = traceRunToCQRS(run)
	}
	return cqrsTraceRuns, nil
}

func (w wrapper) GetTraceRun(ctx context.Context, id cqrs.TraceRunIdentifier) (*cqrs.TraceRun, error) {
	run, err := w.q.GetTraceRun(ctx, id.RunID)
	if err != nil {
		return nil, err
	}

	trun := traceRunToCQRS(run)
	if err := w.applySpanDetailsToTraceRuns(ctx, []*cqrs.TraceRun{trun}, false); err != nil {
		return nil, err
	}

	return trun, nil
}

func traceRunToCQRS(run *dbpkg.TraceRun) *cqrs.TraceRun {
	start := time.UnixMilli(run.StartedAt)
	end := time.UnixMilli(run.EndedAt)

	var (
		isBatch bool
		batchID *ulid.ULID
		cron    *string
	)

	if !run.BatchID.IsZero() {
		isBatch = true
		batchID = &run.BatchID
	}

	if run.CronSchedule.Valid {
		cron = &run.CronSchedule.String
	}

	return &cqrs.TraceRun{
		AccountID:    run.AccountID,
		WorkspaceID:  run.WorkspaceID,
		AppID:        run.AppID,
		FunctionID:   run.FunctionID,
		TraceID:      string(run.TraceID),
		RunID:        run.RunID.String(),
		QueuedAt:     time.UnixMilli(run.QueuedAt),
		StartedAt:    start,
		EndedAt:      end,
		Duration:     end.Sub(start),
		SourceID:     run.SourceID,
		TriggerIDs:   run.EventIDs(),
		Output:       run.Output,
		Status:       traceRunStatusFromDB(run.Status),
		BatchID:      batchID,
		IsBatch:      isBatch,
		CronSchedule: cron,
		HasAI:        run.HasAi,
	}
}

type traceRunSpanDetail struct {
	endedAt *time.Time
	status  *enums.RunStatus
}

// applySpanDetailsToTraceRuns enriches trace_runs rows with final span status
// (and span end_time when preserveEndedAt is false or EndedAt is missing).
// When preserveEndedAt is true, non-zero trace_runs.ended_at values are kept
// intact so results remain ordered consistently with SQL ORDER BY ended_at and
// pagination cursors.
func (w wrapper) applySpanDetailsToTraceRuns(ctx context.Context, runs []*cqrs.TraceRun, preserveEndedAt bool) error {
	runIDs := make([]string, 0, len(runs))
	for _, run := range runs {
		if run != nil && run.RunID != "" {
			runIDs = append(runIDs, run.RunID)
		}
	}
	if len(runIDs) == 0 {
		return nil
	}

	details, err := w.loadTraceRunSpanDetails(ctx, runIDs)
	if err != nil {
		return err
	}
	for _, run := range runs {
		detail, ok := details[run.RunID]
		if !ok {
			continue
		}
		if detail.status != nil {
			run.Status = *detail.status
		}
		if detail.endedAt != nil && (!preserveEndedAt || run.EndedAt.UnixMilli() <= 0) {
			run.EndedAt = *detail.endedAt
			run.Duration = run.EndedAt.Sub(run.StartedAt)
		}
	}
	return nil
}

func (w wrapper) loadTraceRunSpanDetails(ctx context.Context, runIDs []string) (map[string]traceRunSpanDetail, error) {
	l := logger.StdlibLogger(ctx)
	h := w.helpers()

	q := sq.Dialect(h.GoquDialect()).
		From("spans").
		Select(
			"run_id",
			sq.L(`(SELECT s2.end_time FROM spans s2
				WHERE s2.run_id = spans.run_id
					AND s2.dynamic_span_id = spans.dynamic_span_id
					AND s2.debug_run_id IS NULL
					AND (s2.status IS NULL OR s2.status <> ?)
				ORDER BY s2.end_time DESC NULLS LAST, s2.span_id DESC LIMIT 1)`, enums.RunStatusSkipped.String()).As("end_time"),
			sq.L(`(SELECT s2.status FROM spans s2
				WHERE s2.run_id = spans.run_id
					AND s2.dynamic_span_id = spans.dynamic_span_id
					AND s2.debug_run_id IS NULL
					AND (s2.status IS NULL OR s2.status <> ?)
				ORDER BY s2.end_time DESC NULLS LAST, s2.span_id DESC LIMIT 1)`, enums.RunStatusSkipped.String()).As("status"),
		).
		Where(
			sq.C("run_id").In(runIDs),
			sq.C("name").Eq(meta.SpanNameRun),
			sq.C("debug_run_id").IsNull(),
			sq.Or(
				sq.C("status").IsNull(),
				sq.C("status").Neq(enums.RunStatusSkipped.String()),
			),
		)

	sqlQuery, args, err := q.ToSQL()
	if err != nil {
		return nil, err
	}

	l.Debug("GetTraceRun span details query", "sql", sqlQuery, "args", args)

	rows, err := w.adapter.Conn().QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	details := map[string]traceRunSpanDetail{}
	for rows.Next() {
		var runID string
		var endTime, status *string
		if err := rows.Scan(&runID, &endTime, &status); err != nil {
			return nil, err
		}

		detail := traceRunSpanDetail{}
		if endTime != nil && *endTime != "" {
			if parsed, err := h.ParseTime(*endTime); err == nil {
				detail.endedAt = &parsed
			}
		}
		if status != nil && *status != "" {
			if parsed, ok := runStatusFromSpanStatus(status); ok {
				detail.status = &parsed
			}
		}
		details[runID] = detail
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return details, nil
}

func (w wrapper) GetSpanOutput(ctx context.Context, opts cqrs.SpanIdentifier) (*cqrs.SpanOutput, error) {
	ids := []string{}
	if opts.SpanID != "" {
		ids = append(ids, opts.SpanID)
	}
	if opts.InputSpanID != nil && *opts.InputSpanID != "" {
		ids = append(ids, *opts.InputSpanID)
	}

	if len(ids) == 0 {
		return nil, fmt.Errorf("span ID or input span ID is required to retrieve output")
	}

	if opts.RunID == "" {
		return nil, fmt.Errorf("run ID is required to retrieve span output")
	}

	rows, err := w.q.GetSpanOutput(ctx, opts.RunID, ids)
	if err != nil {
		return nil, fmt.Errorf("error retrieving span output: %w", err)
	}

	so := &cqrs.SpanOutput{}
	for _, row := range rows {
		if cqrs.UnwrapSpanOutputEnvelope(so, row.Output, row.Input) {
			break
		}
	}
	return so, nil
}

func (w wrapper) LegacyGetSpanOutput(ctx context.Context, opts cqrs.SpanIdentifier) (*cqrs.SpanOutput, error) {
	if opts.TraceID == "" {
		return nil, fmt.Errorf("traceID is required to retrieve output")
	}
	if opts.SpanID == "" {
		return nil, fmt.Errorf("spanID is required to retrieve output")
	}

	// query spans in descending order
	spans, err := w.q.GetTraceSpanOutput(ctx, dbpkg.GetTraceSpanOutputParams{
		TraceID: opts.TraceID,
		SpanID:  opts.SpanID,
	})
	if err != nil {
		return nil, fmt.Errorf("error retrieving spans for output: %w", err)
	}

	for _, s := range spans {
		var evts []cqrs.SpanEvent
		err := json.Unmarshal(s.Events, &evts)
		if err != nil {
			return nil, fmt.Errorf("error parsing span outputs: %w", err)
		}

		var (
			input      []byte
			spanOutput *cqrs.SpanOutput
		)

		for _, evt := range evts {
			if spanOutput == nil {
				_, isFnOutput := evt.Attributes[consts.OtelSysFunctionOutput]
				_, isStepOutput := evt.Attributes[consts.OtelSysStepOutput]
				if isFnOutput || isStepOutput {
					var isError bool
					switch strings.ToUpper(s.StatusCode) {
					case "ERROR", "STATUS_CODE_ERROR":
						isError = true
					}

					spanOutput = &cqrs.SpanOutput{
						Data:             []byte(evt.Name),
						Timestamp:        evt.Timestamp,
						Attributes:       evt.Attributes,
						IsError:          isError,
						IsFunctionOutput: isFnOutput,
						IsStepOutput:     isStepOutput,
					}
				}
			}

			if _, isInput := evt.Attributes[consts.OtelSysStepInput]; isInput && input == nil {
				input = []byte(evt.Name)
			}

			if spanOutput != nil && input != nil {
				break
			}
		}

		if spanOutput != nil {
			spanOutput.Input = input
			return spanOutput, nil
		}
	}

	return nil, fmt.Errorf("no output found")
}

type runsQueryBuilder struct {
	filter       []sq.Expression
	order        []sqexp.OrderedExpression
	cursor       *cqrs.TracePageCursor
	cursorLayout *cqrs.TracePageCursor
	// Split out so root-page scans can paginate without duplicating root filters.
	cursorPred []sq.Expression
}

func newRunsQueryBuilder(ctx context.Context, opt cqrs.GetTraceRunOpt) *runsQueryBuilder {
	l := logger.StdlibLogger(ctx)

	// filters
	filter := []sq.Expression{}
	if opt.Filter.AccountID != uuid.Nil {
		filter = append(filter, sq.C("account_id").Eq(opt.Filter.AccountID))
	}
	if opt.Filter.WorkspaceID != uuid.Nil {
		filter = append(filter, sq.C("workspace_id").Eq(opt.Filter.WorkspaceID))
	}
	if len(opt.Filter.AppID) > 0 {
		filter = append(filter, sq.C("app_id").In(opt.Filter.AppID))
	}
	if len(opt.Filter.FunctionID) > 0 {
		filter = append(filter, sq.C("function_id").In(opt.Filter.FunctionID))
	}
	if len(opt.Filter.Status) > 0 {
		status := []int64{}
		for _, s := range opt.Filter.Status {
			switch s {
			case enums.RunStatusUnknown, enums.RunStatusOverflowed:
				continue
			}
			status = append(status, traceRunStatusDBValues(s)...)
		}
		filter = append(filter, sq.C("status").In(status))
	}
	// Skipped runs should only be visible when explicitly requested (e.g.
	// status=[SKIPPED] or replay selection), not in ordinary run lists.
	if !opt.IncludeSkipped {
		for _, skipped := range traceRunStatusDBValues(enums.RunStatusSkipped) {
			filter = append(filter, sq.C("status").Neq(skipped))
		}
	}
	tsfield := strings.ToLower(opt.Filter.TimeField.String())
	filter = append(filter, sq.C(tsfield).Gte(opt.Filter.From.UnixMilli()))

	until := opt.Filter.Until
	if until.UnixMilli() <= 0 {
		until = time.Now()
	}
	filter = append(filter, sq.C(tsfield).Lt(until.UnixMilli()))

	// Layout to be used for the response cursors
	resCursorLayout := cqrs.TracePageCursor{
		Cursors: map[string]cqrs.TraceCursor{},
	}

	reqcursor := &cqrs.TracePageCursor{}
	if opt.Cursor != "" {
		if err := reqcursor.Decode(opt.Cursor); err != nil {
			l.Error("error decoding function run cursor", "error", err, "cursor", util.SanitizeLogField(opt.Cursor))
		}
	}

	// order by
	//
	// When going through the sorting fields, construct
	// - response pagination cursor layout
	// - update filter with op against sorted fields for pagination
	sortOrder := []enums.TraceRunTime{}
	sortDir := map[enums.TraceRunTime]enums.TraceRunOrder{}
	cursorFilter := map[enums.TraceRunTime]traceRunCursorFilter{}
	for _, f := range opt.Order {
		sortDir[f.Field] = f.Direction
		found := false
		for _, field := range sortOrder {
			if f.Field == field {
				found = true
				break
			}
		}
		if !found {
			sortOrder = append(sortOrder, f.Field)
		}

		rc := reqcursor.Find(f.Field.String())
		if rc != nil {
			cursorFilter[f.Field] = traceRunCursorFilter{ID: reqcursor.ID, Value: rc.Value}
		}
		resCursorLayout.Add(f.Field.String())
	}

	order := []sqexp.OrderedExpression{}
	for _, f := range sortOrder {
		var o sqexp.OrderedExpression
		field := strings.ToLower(f.String())
		if d, ok := sortDir[f]; ok {
			switch d {
			case enums.TraceRunOrderAsc:
				o = sq.C(field).Asc()
			case enums.TraceRunOrderDesc:
				o = sq.C(field).Desc()
			default:
				l.Error("invalid direction specified for sorting", "field", field, "direction", d.String())
				continue
			}

			order = append(order, o)
		}
	}
	order = append(order, sq.C("run_id").Asc())

	// cursor filter
	for k, cf := range cursorFilter {
		ord, ok := sortDir[k]
		if !ok {
			continue
		}

		var compare sq.Expression
		field := strings.ToLower(k.String())
		switch ord {
		case enums.TraceRunOrderAsc:
			compare = sq.C(field).Gt(cf.Value)
		case enums.TraceRunOrderDesc:
			compare = sq.C(field).Lt(cf.Value)
		default:
			continue
		}

		filter = append(filter, sq.Or(
			compare,
			sq.And(
				sq.C(field).Eq(cf.Value),
				sq.C("run_id").Gt(cf.ID),
			),
		))
	}

	return &runsQueryBuilder{
		filter:       filter,
		order:        order,
		cursor:       reqcursor,
		cursorLayout: &resCursorLayout,
	}
}

func (w wrapper) GetTraceRunsCount(ctx context.Context, opt cqrs.GetTraceRunOpt) (int, error) {
	opt.Cursor = ""
	opt.Items = 0
	if opt.Preview && !canReadEndedAtFromTraceRuns(opt) {
		return w.getSpanRunsCount(ctx, opt)
	}
	if opt.Filter.CEL == "" {
		return w.countTraceRunsFromTable(ctx, opt)
	}

	res, err := w.getTraceRunsFromTable(ctx, opt)
	if err != nil {
		return 0, err
	}

	return len(res), nil
}

func (w wrapper) GetTraceRuns(ctx context.Context, opt cqrs.GetTraceRunOpt) ([]*cqrs.TraceRun, error) {
	if opt.Preview && !canReadEndedAtFromTraceRuns(opt) {
		return w.GetRuns(ctx, opt)
	}

	return w.getTraceRunsFromTable(ctx, opt)
}

// trace_runs is complete for ended runs and avoids span aggregation.
func canReadEndedAtFromTraceRuns(opt cqrs.GetTraceRunOpt) bool {
	return opt.Filter.TimeField == enums.TraceRunTimeEndedAt && opt.Filter.CEL == ""
}

func (w wrapper) countTraceRunsFromTable(ctx context.Context, opt cqrs.GetTraceRunOpt) (int, error) {
	l := logger.StdlibLogger(ctx)
	builder := newRunsQueryBuilder(ctx, opt)

	sql, args, err := sq.Dialect(w.dialect()).
		From("trace_runs").
		Select(sq.COUNT("*").As("count")).
		Where(builder.filter...).
		ToSQL()
	if err != nil {
		return 0, err
	}

	l.Debug("GetTraceRunsCount query", "sql", sql, "args", args)

	var count int
	if err := w.adapter.Conn().QueryRowContext(ctx, sql, args...).Scan(&count); err != nil {
		return 0, err
	}

	return count, nil
}

func (w wrapper) getTraceRunsFromTable(ctx context.Context, opt cqrs.GetTraceRunOpt) ([]*cqrs.TraceRun, error) {
	l := logger.StdlibLogger(ctx)

	// use evtIDs as post query filter
	evtIDs := []string{}
	expHandler, err := run.NewExpressionHandler(ctx,
		run.WithExpressionHandlerBlob(opt.Filter.CEL, "\n"),
	)
	if err != nil {
		return nil, err
	}
	if expHandler.HasEventFilters() {
		evts, err := w.GetEventsByExpressions(ctx, expHandler.EventExprList)
		if err != nil {
			return nil, err
		}
		for _, e := range evts {
			evtIDs = append(evtIDs, e.ID.String())
		}
	}

	builder := newRunsQueryBuilder(ctx, opt)
	filter := builder.filter
	order := builder.order
	reqcursor := builder.cursor
	resCursorLayout := builder.cursorLayout

	q := sq.Dialect(w.dialect()).
		From("trace_runs").
		Select(
			"account_id",
			"workspace_id",
			"app_id",
			"function_id",
			"trace_id",
			"run_id",
			"queued_at",
			"started_at",
			"ended_at",
			"status",
			"source_id",
			"trigger_ids",
			"output",
			"batch_id",
			"is_debounce",
			"cron_schedule",
			"has_ai",
		).
		Where(filter...).
		Order(order...)
	if opt.Items > 0 && !expHandler.HasEventFilters() && !expHandler.HasOutputFilters() {
		q = q.Limit(opt.Items + 1)
	}

	sql, args, err := q.ToSQL()
	if err != nil {
		return nil, err
	}

	rows, err := w.adapter.Conn().QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := []*cqrs.TraceRun{}
	var count uint
	for rows.Next() {
		data := dbpkg.TraceRun{}
		err := rows.Scan(
			&data.AccountID,
			&data.WorkspaceID,
			&data.AppID,
			&data.FunctionID,
			&data.TraceID,
			&data.RunID,
			&data.QueuedAt,
			&data.StartedAt,
			&data.EndedAt,
			&data.Status,
			&data.SourceID,
			&data.TriggerIds,
			&data.Output,
			&data.BatchID,
			&data.IsDebounce,
			&data.CronSchedule,
			&data.HasAi,
		)
		if err != nil {
			return nil, err
		}

		// filter out runs that doesn't have the event IDs
		if len(evtIDs) > 0 && !data.HasEventIDs(evtIDs) {
			continue
		}

		// the cursor target should be skipped
		if reqcursor.ID == data.RunID.String() {
			continue
		}

		if expHandler.HasOutputFilters() {
			ok, err := expHandler.MatchOutputExpressions(ctx, data.Output)
			if err != nil {
				l.Error("error inspecting run for output match",
					"error", err,
					"output", string(data.Output),
					"acctID", data.AccountID,
					"wsID", data.WorkspaceID,
					"appID", data.AppID,
					"wfID", data.FunctionID,
					"runID", data.RunID,
				)
				continue
			}
			if !ok {
				continue
			}
		}

		// copy layout
		pc := resCursorLayout
		// construct the needed fields to generate a cursor representing this run
		pc.ID = data.RunID.String()
		for k := range pc.Cursors {
			switch k {
			case strings.ToLower(enums.TraceRunTimeQueuedAt.String()):
				pc.Cursors[k] = cqrs.TraceCursor{Field: k, Value: data.QueuedAt}
			case strings.ToLower(enums.TraceRunTimeStartedAt.String()):
				pc.Cursors[k] = cqrs.TraceCursor{Field: k, Value: data.StartedAt}
			case strings.ToLower(enums.TraceRunTimeEndedAt.String()):
				pc.Cursors[k] = cqrs.TraceCursor{Field: k, Value: data.EndedAt}
			default:
				l.Warn("unknown field registered as cursor", "field", k)
				delete(pc.Cursors, k)
			}
		}

		cursor, err := pc.Encode()
		if err != nil {
			l.Error("error encoding cursor", "error", err, "page_cursor", pc)
		}
		var cron *string
		if data.CronSchedule.Valid {
			cron = &data.CronSchedule.String
		}
		var batchID *ulid.ULID
		isBatch := !data.BatchID.IsZero()
		if isBatch {
			batchID = &data.BatchID
		}

		res = append(res, &cqrs.TraceRun{
			AccountID:    data.AccountID,
			WorkspaceID:  data.WorkspaceID,
			AppID:        data.AppID,
			FunctionID:   data.FunctionID,
			TraceID:      string(data.TraceID),
			RunID:        data.RunID.String(),
			QueuedAt:     time.UnixMilli(data.QueuedAt),
			StartedAt:    time.UnixMilli(data.StartedAt),
			EndedAt:      time.UnixMilli(data.EndedAt),
			SourceID:     data.SourceID,
			TriggerIDs:   data.EventIDs(),
			Triggers:     [][]byte{},
			Output:       data.Output,
			Status:       traceRunStatusFromDB(data.Status),
			IsBatch:      isBatch,
			BatchID:      batchID,
			IsDebounce:   data.IsDebounce,
			HasAI:        data.HasAi,
			CronSchedule: cron,
			Cursor:       cursor,
		})
		count++
		// enough items, don't need to proceed anymore
		if opt.Items > 0 && count >= opt.Items {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if opt.Preview && canReadEndedAtFromTraceRuns(opt) {
		if err := w.applySpanDetailsToTraceRuns(ctx, res, true); err != nil {
			return nil, err
		}
	}

	return res, nil
}

// OTel traces are hard coded to true for dev server until we move
// entitlements here.
func (w wrapper) OtelTracesEnabled(ctx context.Context, accountID uuid.UUID) (bool, error) {
	return true, nil
}

// For the API - CQRS return
func (w wrapper) GetEventRuns(
	ctx context.Context,
	eventID ulid.ULID,
	accountID uuid.UUID,
	workspaceID uuid.UUID,
) ([]*cqrs.FunctionRun, error) {
	runs, err := w.q.GetFunctionRunsFromEvents(ctx, []ulid.ULID{eventID})
	if err != nil {
		return nil, fmt.Errorf("failed to get function runs: %w", err)
	}

	result := []*cqrs.FunctionRun{}
	for _, rawRun := range runs {
		run, err := sqlToRun(&rawRun.FunctionRun, &rawRun.FunctionFinish)
		if err != nil {
			return nil, fmt.Errorf("failed to convert run: %w", err)
		}

		result = append(result, run.ToCQRS())
	}

	return result, nil
}

func (w wrapper) GetRun(
	ctx context.Context,
	runID ulid.ULID,
	accountID uuid.UUID,
	workspaceID uuid.UUID,
) (*cqrs.FunctionRun, error) {
	return w.GetFunctionRun(ctx, accountID, workspaceID, runID)
}

//
// Connect
//

func (w wrapper) InsertWorkerConnection(ctx context.Context, conn *cqrs.WorkerConnection) error {
	appVersion := sql.NullString{}
	if conn.AppVersion != nil {
		appVersion.Valid = true
		appVersion.String = *conn.AppVersion
	}

	var lastHeartbeatAt, disconnectedAt sql.NullInt64

	if conn.LastHeartbeatAt != nil {
		lastHeartbeatAt = sql.NullInt64{
			Int64: conn.LastHeartbeatAt.UnixMilli(),
			Valid: true,
		}
	}

	if conn.DisconnectedAt != nil {
		lastHeartbeatAt = sql.NullInt64{
			Int64: conn.DisconnectedAt.UnixMilli(),
			Valid: true,
		}
	}

	var disconnectReason sql.NullString
	if conn.DisconnectReason != nil {
		disconnectReason = sql.NullString{
			String: *conn.DisconnectReason,
			Valid:  true,
		}
	}

	params := dbpkg.InsertWorkerConnectionParams{
		AccountID:   conn.AccountID,
		WorkspaceID: conn.WorkspaceID,
		AppID:       conn.AppID,
		AppName:     conn.AppName,

		ID:                   conn.Id,
		GatewayID:            conn.GatewayId,
		InstanceID:           conn.InstanceId,
		Status:               int64(conn.Status),
		WorkerIp:             conn.WorkerIP,
		MaxWorkerConcurrency: conn.MaxWorkerConcurrency,

		ConnectedAt:     conn.ConnectedAt.UnixMilli(),
		LastHeartbeatAt: lastHeartbeatAt,
		DisconnectedAt:  disconnectedAt,
		RecordedAt:      conn.RecordedAt.UnixMilli(),
		InsertedAt:      time.Now().UnixMilli(),

		DisconnectReason: disconnectReason,

		GroupHash:     []byte(conn.GroupHash),
		SdkLang:       conn.SDKLang,
		SdkVersion:    conn.SDKVersion,
		SdkPlatform:   conn.SDKPlatform,
		SyncID:        conn.SyncID,
		AppVersion:    appVersion,
		FunctionCount: int64(conn.FunctionCount),

		CpuCores: int64(conn.CpuCores),
		MemBytes: conn.MemBytes,
		Os:       conn.Os,
	}

	return w.q.InsertWorkerConnection(ctx, params)
}

type WorkerConnectionCursorFilter struct {
	ID    string
	Value int64
}

func (w wrapper) GetWorkerConnection(ctx context.Context, id cqrs.WorkerConnectionIdentifier) (*cqrs.WorkerConnection, error) {
	conn, err := w.q.GetWorkerConnection(ctx, dbpkg.GetWorkerConnectionParams{
		AccountID:    id.AccountID,
		WorkspaceID:  id.WorkspaceID,
		ConnectionID: id.ConnectionID,
	})
	if err != nil {
		return nil, err
	}

	connectedAt := time.UnixMilli(conn.ConnectedAt)

	var disconnectedAt, lastHeartbeatAt *time.Time
	if conn.DisconnectedAt.Valid {
		disconnectedAt = new(time.UnixMilli(conn.DisconnectedAt.Int64))
	}

	if conn.LastHeartbeatAt.Valid {
		lastHeartbeatAt = new(time.UnixMilli(conn.LastHeartbeatAt.Int64))
	}

	var appVersion *string
	if conn.AppVersion.Valid {
		appVersion = &conn.AppVersion.String
	}

	var disconnectReason *string
	if conn.DisconnectReason.Valid {
		disconnectReason = &conn.DisconnectReason.String
	}

	workerConn := cqrs.WorkerConnection{
		AccountID:   conn.AccountID,
		WorkspaceID: conn.WorkspaceID,
		AppID:       conn.AppID,

		Id:                   conn.ID,
		GatewayId:            conn.GatewayID,
		InstanceId:           conn.InstanceID,
		Status:               connpb.ConnectionStatus(conn.Status),
		WorkerIP:             conn.WorkerIp,
		MaxWorkerConcurrency: conn.MaxWorkerConcurrency,

		LastHeartbeatAt: lastHeartbeatAt,
		ConnectedAt:     connectedAt,
		DisconnectedAt:  disconnectedAt,
		RecordedAt:      time.UnixMilli(conn.RecordedAt),
		InsertedAt:      time.UnixMilli(conn.InsertedAt),

		DisconnectReason: disconnectReason,

		GroupHash:     string(conn.GroupHash),
		SDKLang:       conn.SdkLang,
		SDKVersion:    conn.SdkVersion,
		SDKPlatform:   conn.SdkPlatform,
		SyncID:        conn.SyncID,
		AppVersion:    appVersion,
		FunctionCount: int(conn.FunctionCount),

		CpuCores: int32(conn.CpuCores),
		MemBytes: conn.MemBytes,
		Os:       conn.Os,
	}

	return &workerConn, nil
}

type workerConnectionsQueryBuilder struct {
	filter       []sq.Expression
	order        []sqexp.OrderedExpression
	cursor       *cqrs.WorkerConnectionPageCursor
	cursorLayout *cqrs.WorkerConnectionPageCursor
}

func newWorkerConnectionsQueryBuilder(ctx context.Context, opt cqrs.GetWorkerConnectionOpt) *workerConnectionsQueryBuilder {
	l := logger.StdlibLogger(ctx)

	// filters
	filter := []sq.Expression{}
	if len(opt.Filter.AppID) > 0 {
		filter = append(filter, sq.C("app_id").In(opt.Filter.AppID))
	}
	if len(opt.Filter.Status) > 0 {
		status := []int64{}
		for _, s := range opt.Filter.Status {
			status = append(status, int64(s))
		}
		filter = append(filter, sq.C("status").In(status))
	}
	tsfield := strings.ToLower(opt.Filter.TimeField.String())
	filter = append(filter, sq.C(tsfield).Gte(opt.Filter.From.UnixMilli()))

	until := opt.Filter.Until
	if until.UnixMilli() <= 0 {
		until = time.Now()
	}
	filter = append(filter, sq.C(tsfield).Lt(until.UnixMilli()))

	// Layout to be used for the response cursors
	resCursorLayout := cqrs.WorkerConnectionPageCursor{
		Cursors: map[string]cqrs.WorkerConnectionCursor{},
	}

	reqcursor := &cqrs.WorkerConnectionPageCursor{}
	if opt.Cursor != "" {
		if err := reqcursor.Decode(opt.Cursor); err != nil {
			l.Error("error decoding worker connection history cursor", "error", err, "cursor", util.SanitizeLogField(opt.Cursor))
		}
	}

	// order by
	//
	// When going through the sorting fields, construct
	// - response pagination cursor layout
	// - update filter with op against sorted fields for pagination
	sortOrder := []enums.WorkerConnectionTimeField{}
	sortDir := map[enums.WorkerConnectionTimeField]enums.WorkerConnectionSortOrder{}
	cursorFilter := map[enums.WorkerConnectionTimeField]WorkerConnectionCursorFilter{}
	for _, f := range opt.Order {
		sortDir[f.Field] = f.Direction
		found := false
		for _, field := range sortOrder {
			if f.Field == field {
				found = true
				break
			}
		}
		if !found {
			sortOrder = append(sortOrder, f.Field)
		}

		rc := reqcursor.Find(f.Field.String())
		if rc != nil {
			cursorFilter[f.Field] = WorkerConnectionCursorFilter{ID: reqcursor.ID, Value: rc.Value}
		}
		resCursorLayout.Add(f.Field.String())
	}

	order := []sqexp.OrderedExpression{}
	for _, f := range sortOrder {
		var o sqexp.OrderedExpression
		field := strings.ToLower(f.String())
		if d, ok := sortDir[f]; ok {
			switch d {
			case enums.WorkerConnectionSortOrderAsc:
				o = sq.C(field).Asc()
			case enums.WorkerConnectionSortOrderDesc:
				o = sq.C(field).Desc()
			default:
				l.Error("invalid direction specified for sorting", "field", field, "direction", d.String())
				continue
			}

			order = append(order, o)
		}
	}
	order = append(order, sq.C("id").Asc())

	// cursor filter
	for k, cf := range cursorFilter {
		ord, ok := sortDir[k]
		if !ok {
			continue
		}

		var compare sq.Expression
		field := strings.ToLower(k.String())
		switch ord {
		case enums.WorkerConnectionSortOrderAsc:
			compare = sq.C(field).Gt(cf.Value)
		case enums.WorkerConnectionSortOrderDesc:
			compare = sq.C(field).Lt(cf.Value)
		default:
			continue
		}

		filter = append(filter, sq.Or(
			compare,
			sq.And(
				sq.C(field).Eq(cf.Value),
				sq.C("id").Gt(cf.ID),
			),
		))
	}

	return &workerConnectionsQueryBuilder{
		filter:       filter,
		order:        order,
		cursor:       reqcursor,
		cursorLayout: &resCursorLayout,
	}
}

func (w wrapper) GetWorkerConnectionsCount(ctx context.Context, opt cqrs.GetWorkerConnectionOpt) (int, error) {
	// explicitly set it to zero so it would not attempt to paginate
	opt.Items = 0
	res, err := w.GetWorkerConnections(ctx, opt)
	if err != nil {
		return 0, err
	}

	return len(res), nil
}

func (w wrapper) GetWorkerConnections(ctx context.Context, opt cqrs.GetWorkerConnectionOpt) ([]*cqrs.WorkerConnection, error) {
	l := logger.StdlibLogger(ctx)

	builder := newWorkerConnectionsQueryBuilder(ctx, opt)
	filter := builder.filter
	order := builder.order
	reqcursor := builder.cursor
	resCursorLayout := builder.cursorLayout

	// read from database
	// TODO:
	// change this to a continuous loop with limits instead of just attempting to grab everything.
	// might not matter though since this is primarily meant for local development
	sql, args, err := sq.Dialect(w.dialect()).
		From("worker_connections").
		Select(
			"account_id",
			"workspace_id",
			"app_id",
			"app_name",

			"id",
			"gateway_id",
			"instance_id",
			"status",
			"worker_ip",
			"max_worker_concurrency",

			"connected_at",
			"last_heartbeat_at",
			"disconnected_at",
			"recorded_at",
			"inserted_at",

			"disconnect_reason",

			"group_hash",
			"sdk_lang",
			"sdk_version",
			"sdk_platform",
			"sync_id",
			"app_version",
			"function_count",

			"cpu_cores",
			"mem_bytes",
			"os",
		).
		Where(filter...).
		Order(order...).
		ToSQL()
	if err != nil {
		return nil, err
	}

	rows, err := w.adapter.Conn().QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := []*cqrs.WorkerConnection{}
	var count uint
	for rows.Next() {
		data := dbpkg.WorkerConnection{}
		err := rows.Scan(
			&data.AccountID,
			&data.WorkspaceID,
			&data.AppID,
			&data.AppName,

			&data.ID,
			&data.GatewayID,
			&data.InstanceID,
			&data.Status,
			&data.WorkerIp,
			&data.MaxWorkerConcurrency,

			&data.ConnectedAt,
			&data.LastHeartbeatAt,
			&data.DisconnectedAt,
			&data.RecordedAt,
			&data.InsertedAt,

			&data.DisconnectReason,

			&data.GroupHash,
			&data.SdkLang,
			&data.SdkVersion,
			&data.SdkPlatform,
			&data.SyncID,
			&data.AppVersion,
			&data.FunctionCount,

			&data.CpuCores,
			&data.MemBytes,
			&data.Os,
		)
		if err != nil {
			return nil, err
		}

		// the cursor target should be skipped
		if reqcursor.ID == data.ID.String() {
			continue
		}

		// copy layout
		pc := resCursorLayout
		// construct the needed fields to generate a cursor representing this run
		pc.ID = data.ID.String()
		for k := range pc.Cursors {
			switch k {
			case strings.ToLower(enums.WorkerConnectionTimeFieldConnectedAt.String()):
				pc.Cursors[k] = cqrs.WorkerConnectionCursor{Field: k, Value: data.ConnectedAt}
			case strings.ToLower(enums.WorkerConnectionTimeFieldLastHeartbeatAt.String()):
				pc.Cursors[k] = cqrs.WorkerConnectionCursor{Field: k, Value: data.LastHeartbeatAt.Int64}
			case strings.ToLower(enums.WorkerConnectionTimeFieldDisconnectedAt.String()):
				pc.Cursors[k] = cqrs.WorkerConnectionCursor{Field: k, Value: data.DisconnectedAt.Int64}
			default:
				l.Warn("unknown field registered as cursor", "field", k)
				delete(pc.Cursors, k)
			}
		}

		cursor, err := pc.Encode()
		if err != nil {
			l.Error("error encoding cursor", "error", err, "page_cursor", pc)
		}

		connectedAt := time.UnixMilli(data.ConnectedAt)

		var disconnectedAt, lastHeartbeatAt *time.Time
		if data.DisconnectedAt.Valid {
			disconnectedAt = new(time.UnixMilli(data.DisconnectedAt.Int64))
		}
		if data.LastHeartbeatAt.Valid {
			lastHeartbeatAt = new(time.UnixMilli(data.LastHeartbeatAt.Int64))
		}

		var appVersion *string
		if data.AppVersion.Valid {
			appVersion = &data.AppVersion.String
		}

		var disconnectReason *string
		if data.DisconnectReason.Valid {
			disconnectReason = &data.DisconnectReason.String
		}

		res = append(res, &cqrs.WorkerConnection{
			AccountID:   data.AccountID,
			WorkspaceID: data.WorkspaceID,
			AppID:       data.AppID,
			AppName:     data.AppName,

			Id:                   data.ID,
			GatewayId:            data.GatewayID,
			InstanceId:           data.InstanceID,
			Status:               connpb.ConnectionStatus(data.Status),
			WorkerIP:             data.WorkerIp,
			MaxWorkerConcurrency: data.MaxWorkerConcurrency,

			LastHeartbeatAt: lastHeartbeatAt,
			ConnectedAt:     connectedAt,
			DisconnectedAt:  disconnectedAt,
			RecordedAt:      time.UnixMilli(data.RecordedAt),
			InsertedAt:      time.UnixMilli(data.InsertedAt),

			DisconnectReason: disconnectReason,

			GroupHash:     string(data.GroupHash),
			SDKLang:       data.SdkLang,
			SDKVersion:    data.SdkVersion,
			SDKPlatform:   data.SdkPlatform,
			SyncID:        data.SyncID,
			FunctionCount: int(data.FunctionCount),
			AppVersion:    appVersion,

			CpuCores: int32(data.CpuCores),
			MemBytes: data.MemBytes,
			Os:       data.Os,

			Cursor: cursor,
		})
		count++
		// enough items, don't need to proceed anymore
		if opt.Items > 0 && count >= opt.Items {
			break
		}
	}

	return res, nil
}

// GetRuns loads runs from spans.  querying by start time can use executor.run
// spans (which have start embedded).  everything else needs an aggregation...
func (w wrapper) GetRuns(ctx context.Context, opt cqrs.GetTraceRunOpt) ([]*cqrs.TraceRun, error) {
	if err := validateSpanRunFilters(opt); err != nil {
		return nil, err
	}
	if canPushDownRootPage(opt) {
		return w.getSpanRunsPushdown(ctx, opt)
	}
	return w.getSpanRunsFullAggregate(ctx, opt)
}

func validateSpanRunFilters(opt cqrs.GetTraceRunOpt) error {
	if len(opt.Filter.FunctionSlug) > 0 && len(opt.Filter.AppName) == 0 {
		return fmt.Errorf("app name is required when filtering by function slug")
	}
	return nil
}

// Required for ended_at ordering and CEL filters, which depend on data outside
// the root span.
func (w wrapper) getSpanRunsFullAggregate(ctx context.Context, opt cqrs.GetTraceRunOpt) ([]*cqrs.TraceRun, error) {
	l := logger.StdlibLogger(ctx)
	h := w.helpers()

	builder := newSpanRunsQueryBuilder(ctx, opt)

	celFilters, useJoin, err := spanRunCELFilters(ctx, opt, h)
	if err != nil {
		return nil, err
	}

	selectCols := []interface{}{
		"spans.run_id",
		"spans.dynamic_span_id",
		"spans.account_id",
		"spans.env_id",
		"spans.app_id",
		"spans.function_id",
		"spans.trace_id",
		sq.L("MIN(spans.start_time)").As("start_time"),
		sq.L("MAX(spans.end_time)").As("end_time"),
		// subselect for argmax(status, end_time)
		// not the most efficient but it'll do for now
		sq.L(`(SELECT s2.status FROM spans s2
			WHERE s2.run_id = spans.run_id AND s2.dynamic_span_id = spans.dynamic_span_id
			ORDER BY s2.end_time DESC NULLS LAST, s2.span_id DESC LIMIT 1)`).As("status"),
		// Only executor.run rows carry is_deferred (EXTEND rows leave it NULL),
		// so a subselect anchored on that row gives an unambiguous boolean.
		sq.L(`(SELECT s3.is_deferred FROM spans s3
			WHERE s3.run_id = spans.run_id AND s3.name = ?
			ORDER BY s3.start_time ASC LIMIT 1)`, meta.SpanNameRun).As("is_deferred"),
		sq.L(`(SELECT CAST(s4.attributes AS TEXT) FROM spans s4
			WHERE s4.run_id = spans.run_id AND s4.name = ?
			ORDER BY s4.start_time ASC LIMIT 1)`, meta.SpanNameRun).As("attributes"),
		h.EventIDsExpr(), // DB-specific due to storage differences
		"run_apps.name",
		h.RunFunctionSlugExpr().As("function_slug"),
		h.RunFunctionNameExpr().As("function_name"),
	}

	groupByCols := []interface{}{
		"spans.run_id",
		"spans.dynamic_span_id",
		"spans.account_id",
		"spans.env_id",
		"spans.app_id",
		"spans.function_id",
		"spans.trace_id",
		"run_apps.name",
		"run_functions.slug",
		"run_functions.name",
		"run_functions.config",
	}

	// Build ORDER BY for aggregated columns
	var orderExprs []sqexp.OrderedExpression
	for _, o := range opt.Order {
		var aggExpr sqexp.LiteralExpression
		switch o.Field {
		case enums.TraceRunTimeQueuedAt, enums.TraceRunTimeStartedAt:
			aggExpr = sq.L("MIN(spans.start_time)")
		case enums.TraceRunTimeEndedAt:
			aggExpr = sq.L("MAX(spans.end_time)")
		default:
			aggExpr = sq.L("MIN(spans.start_time)")
		}
		if o.Direction == enums.TraceRunOrderAsc {
			orderExprs = append(orderExprs, aggExpr.Asc())
		} else {
			orderExprs = append(orderExprs, aggExpr.Desc())
		}
	}
	if len(orderExprs) == 0 {
		orderExprs = append(orderExprs, sq.L("MIN(spans.start_time)").Desc())
	}
	// always add run_id at the end for stable sorting
	orderExprs = append(orderExprs, sq.C("run_id").Asc())

	q := spanRunsWithMetadata(sq.Dialect(h.GoquDialect()).From("spans"))
	if useJoin {
		// database specific join syntax needed because event_ids is an array of ids to the events table,
		// so we need to unpack that and perform the join before the spans are grouped back together by run_id
		q = h.BuildEventJoin(q)
	}

	allFilters := append(builder.filter, celFilters...)
	allFilters = append(allFilters, spanRunFinalStatusPredicates(opt)...)
	q = q.Select(selectCols...).
		Where(sq.L("spans.dynamic_span_id").In(spanRunRootQuery(opt, h).Select("spans.dynamic_span_id").Where(spanRunRootPredicates(opt, h)...))).
		Where(allFilters...).
		GroupBy(groupByCols...).
		Having(spanRunAggregatePredicates(opt, builder.cursor)...).
		Order(orderExprs...)

	if opt.Items > 0 {
		q = q.Limit(opt.Items + 1) // fetch one more item than requested to determine hasNextPage
	}

	sqlQuery, args, err := q.ToSQL()
	if err != nil {
		return nil, err
	}

	l.Debug("GetRuns query", "sql", sqlQuery, "args", args)

	rows, err := w.adapter.Conn().QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		l.Debug("GetRuns query error", "error", err)
		return nil, err
	}
	defer rows.Close()

	runs, err := w.convertSpanRunRows(ctx, rows, builder.cursorLayout, h, opt.Items)
	if err != nil {
		return nil, err
	}
	if err := w.loadSpanRunPageOutput(ctx, runs, opt.IncludeOutput); err != nil {
		return nil, err
	}
	return runs, nil
}

func (w wrapper) getSpanRunsCount(ctx context.Context, opt cqrs.GetTraceRunOpt) (int, error) {
	// Total counts should ignore pagination state.
	opt.Cursor = ""
	opt.Items = 0
	if err := validateSpanRunFilters(opt); err != nil {
		return 0, err
	}

	if canPushDownRootPage(opt) {
		return w.countSpanRunRoots(ctx, opt)
	}
	return w.getSpanRunsCountFullAggregate(ctx, opt)
}

// One executor.run root is one run, so counts can avoid grouping spans.
func (w wrapper) countSpanRunRoots(ctx context.Context, opt cqrs.GetTraceRunOpt) (int, error) {
	l := logger.StdlibLogger(ctx)
	h := w.helpers()

	preds := spanRunRootPredicates(opt, h)
	preds = append(preds, spanRunFinalStatusPredicates(opt)...)

	q := spanRunRootQuery(opt, h).
		Select(sq.COUNT("*")).
		Where(preds...)
	sqlQuery, args, err := q.ToSQL()
	if err != nil {
		return 0, err
	}

	l.Debug("GetRuns count root query", "sql", sqlQuery, "args", args)

	var count int
	if err := w.adapter.Conn().QueryRowContext(ctx, sqlQuery, args...).Scan(&count); err != nil {
		l.Debug("GetRuns count root query error", "error", err)
		return 0, err
	}

	return count, nil
}

// getSpanRunsCountFullAggregate is a complex query that has to aggregate spans based
// off of filters to get accurate counts
func (w wrapper) getSpanRunsCountFullAggregate(ctx context.Context, opt cqrs.GetTraceRunOpt) (int, error) {
	l := logger.StdlibLogger(ctx)
	h := w.helpers()

	builder := newSpanRunsQueryBuilder(ctx, opt)
	celFilters, useJoin, err := spanRunCELFilters(ctx, opt, h)
	if err != nil {
		return 0, err
	}

	q := sq.Dialect(h.GoquDialect()).From("spans")
	if useJoin {
		q = h.BuildEventJoin(q)
	}

	groupedFilters := append(builder.filter, celFilters...)
	groupedFilters = append(groupedFilters, spanRunFinalStatusPredicates(opt)...)

	grouped := q.Select(sq.L("1")).
		Where(sq.L("spans.dynamic_span_id").In(
			spanRunRootQuery(opt, h).Select("spans.dynamic_span_id").Where(spanRunRootPredicates(opt, h)...),
		)).
		Where(groupedFilters...).
		GroupBy(spanRunGroupByCols()...).
		Having(spanRunAggregatePredicates(opt, nil)...)

	sqlQuery, args, err := sq.Dialect(h.GoquDialect()).
		From(grouped.As("span_runs")).
		Select(sq.COUNT("*").As("count")).
		ToSQL()
	if err != nil {
		return 0, err
	}

	l.Debug("GetRuns count query", "sql", sqlQuery, "args", args)

	var count int
	if err := w.adapter.Conn().QueryRowContext(ctx, sqlQuery, args...).Scan(&count); err != nil {
		l.Debug("GetRuns count query error", "error", err)
		return 0, err
	}

	return count, nil
}

// getSpanRunsPushdown pages executor spans first so we ignore work outside of the page size
func (w wrapper) getSpanRunsPushdown(ctx context.Context, opt cqrs.GetTraceRunOpt) ([]*cqrs.TraceRun, error) {
	l := logger.StdlibLogger(ctx)
	h := w.helpers()

	builder := newSpanRunsQueryBuilder(ctx, opt)

	rootPreds := spanRunRootPredicates(opt, h)
	rootPreds = append(rootPreds, spanRunFinalStatusPredicates(opt)...)

	rootQuery := sq.Dialect(h.GoquDialect()).
		From("spans").
		Select(
			"spans.run_id",
			"spans.dynamic_span_id",
			"spans.account_id",
			"spans.env_id",
			"spans.app_id",
			"spans.function_id",
			"spans.trace_id",
			"spans.start_time",
			"spans.end_time",
			"spans.status",
			"spans.is_deferred",
			sq.L("CAST(attributes AS TEXT)").As("attributes"),
			h.RootEventIDsExpr(),
			"run_apps.name",
			h.RunFunctionSlugExpr().As("function_slug"),
			h.RunFunctionNameExpr().As("function_name"),
		)
	rootQuery = spanRunsWithMetadata(rootQuery).
		Where(rootPreds...).
		Where(builder.cursorPred...).
		Order(spanRunRootOrder(opt)...)
	if opt.Items > 0 {
		rootQuery = rootQuery.Limit(opt.Items + 1)
	}

	sqlQuery, args, err := rootQuery.ToSQL()
	if err != nil {
		return nil, err
	}

	l.Debug("GetRuns root-page query", "sql", sqlQuery, "args", args)

	rows, err := w.adapter.Conn().QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		l.Debug("GetRuns root-page query error", "error", err)
		return nil, err
	}

	pageRows := []spanRunRow{}
	for rows.Next() {
		row, err := scanSpanRunRow(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		pageRows = append(pageRows, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if len(pageRows) == 0 {
		return []*cqrs.TraceRun{}, nil
	}

	if err := w.loadSpanRunPageDetails(ctx, h, pageRows, opt.IncludeSkipped); err != nil {
		return nil, err
	}

	res := make([]*cqrs.TraceRun, 0, len(pageRows))
	var count uint
	for i := range pageRows {
		traceRun, ok := convertSpanRunRow(ctx, pageRows[i], builder.cursorLayout, h)
		if !ok {
			continue
		}
		res = append(res, traceRun)
		count++
		if opt.Items > 0 && count >= opt.Items {
			break
		}
	}
	if err := w.loadSpanRunPageOutput(ctx, res, opt.IncludeOutput); err != nil {
		return nil, err
	}

	return res, nil
}

func (w wrapper) loadSpanRunPageOutput(
	ctx context.Context,
	runs []*cqrs.TraceRun,
	includeOutput bool,
) error {
	if len(runs) == 0 || !includeOutput {
		return nil
	}

	runIDs := make([]string, len(runs))
	byID := make(map[string]*cqrs.TraceRun, len(runs))
	for i, run := range runs {
		runIDs[i] = run.RunID
		byID[run.RunID] = run
	}

	q := sq.Dialect(w.dialect()).
		From("spans").
		Select("spans.run_id", w.helpers().RunOutputExpr()).
		Where(
			sq.C("name").Eq(meta.SpanNameRun),
			sq.C("debug_run_id").IsNull(),
			sq.C("run_id").In(runIDs),
		).
		Order(sq.C("start_time").Asc())

	sqlQuery, args, err := q.ToSQL()
	if err != nil {
		return err
	}
	rows, err := w.adapter.Conn().QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var runID string
		var output *string
		err = rows.Scan(&runID, &output)
		if err != nil {
			return err
		}

		run := byID[runID]
		if run == nil {
			continue
		}
		if output != nil && *output != "" {
			run.Output = []byte(*output)
		}
	}
	return rows.Err()
}

func decodeSpanAttributes(raw *string) map[string]any {
	if raw == nil || *raw == "" {
		return nil
	}

	var decoded any
	if err := json.Unmarshal([]byte(*raw), &decoded); err != nil {
		return nil
	}
	if encoded, ok := decoded.(string); ok {
		if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
			return nil
		}
	}
	attrs, _ := decoded.(map[string]any)
	return attrs
}

func stringAttribute(attrs map[string]any, key string) (string, bool) {
	value, ok := attrs[key].(string)
	return value, ok && value != ""
}

// loadSpanRunPageDetails fills in end_time and status for the selected roots.
func (w wrapper) loadSpanRunPageDetails(
	ctx context.Context,
	h driverhelp.DialectHelpers,
	pageRows []spanRunRow,
	includeSkipped bool,
) error {
	l := logger.StdlibLogger(ctx)

	// Root dynamic_span_id is unique to a run and shared by its EXTEND spans.
	runIDs := make([]string, 0, len(pageRows))
	dynamicSpanIDs := make([]string, 0, len(pageRows))
	for _, p := range pageRows {
		runIDs = append(runIDs, p.RunID)
		dynamicSpanIDs = append(dynamicSpanIDs, p.DynamicSpanID)
	}

	q := sq.Dialect(h.GoquDialect()).
		From("spans").
		Select(
			"spans.run_id",
			"spans.dynamic_span_id",
			sq.L("MAX(spans.end_time)").As("end_time"),
			// Final status ignores the page window, matching the aggregate path.
			sq.L(`(SELECT s2.status FROM spans s2
				WHERE s2.run_id = spans.run_id AND s2.dynamic_span_id = spans.dynamic_span_id
				ORDER BY s2.end_time DESC NULLS LAST, s2.span_id DESC LIMIT 1)`).As("status"),
		).
		Where(
			sq.C("run_id").In(runIDs),
			sq.C("dynamic_span_id").In(dynamicSpanIDs),
		).
		Where(sq.C("debug_run_id").IsNull()).
		GroupBy("spans.run_id", "spans.dynamic_span_id")
	if !includeSkipped {
		q = q.Where(sq.Or(
			sq.C("status").IsNull(),
			sq.C("status").Neq(enums.RunStatusSkipped.String()),
		))
	}

	sqlQuery, args, err := q.ToSQL()
	if err != nil {
		return err
	}

	l.Debug("GetRuns enrich query", "sql", sqlQuery, "args", args)

	rows, err := w.adapter.Conn().QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		l.Debug("GetRuns enrich query error", "error", err)
		return err
	}
	defer rows.Close()

	type enriched struct {
		endTime *string
		status  *string
	}
	byKey := make(map[string]enriched, len(pageRows))
	for rows.Next() {
		var runID, dynID string
		var endTime, status *string
		if err := rows.Scan(&runID, &dynID, &endTime, &status); err != nil {
			return err
		}
		byKey[runID+"\x00"+dynID] = enriched{endTime: endTime, status: status}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for i := range pageRows {
		if e, ok := byKey[pageRows[i].RunID+"\x00"+pageRows[i].DynamicSpanID]; ok {
			pageRows[i].EndTime = e.endTime
			pageRows[i].Status = e.status
		}
	}

	return nil
}

func spanRunCELFilters(
	ctx context.Context,
	opt cqrs.GetTraceRunOpt,
	h driverhelp.DialectHelpers,
) ([]sq.Expression, bool, error) {
	var celFilters []sq.Expression
	var useJoin bool

	if opt.Filter.CEL == "" {
		return celFilters, useJoin, nil
	}

	expHandler, err := run.NewExpressionHandler(ctx,
		run.WithExpressionHandlerBlob(opt.Filter.CEL, "\n"),
		run.WithExpressionSQLConverter(h.CELConverter()),
	)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", cqrs.ErrInvalidRunExpression, err)
	}
	// CEL parsing can succeed for identifiers this SQL backend cannot filter on.
	// Reject those expressions instead of silently returning unfiltered runs.
	if !expHandler.HasFilters() {
		return nil, false, fmt.Errorf("%w: expression has no supported predicates", cqrs.ErrInvalidRunExpression)
	}

	celFilters, err = expHandler.ToSQLFilters(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", cqrs.ErrInvalidRunExpression, err)
	}
	useJoin = needsEventJoin(opt.Filter.CEL)

	return celFilters, useJoin, nil
}

func spanRunRootPredicates(opt cqrs.GetTraceRunOpt, h driverhelp.DialectHelpers) []sq.Expression {
	// the root subquery is bounded by Until (an executor.run always exists,
	// before any EXTEND that adds finalization, etc.)
	//
	// for start_time-based windows we also apply the From rnage so the
	// inner scan stops growing O(total executor.run history) as runs grow...
	// at the cost of excluding runs whose root started before From but
	// was EXTENDed inside the window.  that's fine, given start time shit.
	//
	// Convert times to UTC to match spans storage format in SQLite
	// We currently store SQLite timestamps as Go's time.Time string: "2025-07-13 19:32:24.939517 +0000 UTC m=+..."
	// SQLite compares these as strings, so filter times must also serialize with "+0000 UTC" suffix to correctly use
	// lexicographic comparisons.
	// The UTC conversion was not strictly necessary for Postgres because the timestamp columns are timestamptz, so
	// type and timezone conversion were handled for us
	preds := []sq.Expression{
		sq.I("spans.name").Eq(meta.SpanNameRun),
		sq.I("spans.debug_run_id").IsNull(),
		sq.I("spans.start_time").Lte(opt.Filter.Until.UTC()),
	}
	if !opt.IncludeSkipped {
		preds = append(preds, sq.Or(
			sq.I("spans.status").IsNull(),
			sq.I("spans.status").Neq(enums.RunStatusSkipped.String()),
		))
	}
	if opt.Filter.AccountID != uuid.Nil {
		preds = append(preds, sq.I("spans.account_id").Eq(opt.Filter.AccountID))
	}
	if opt.Filter.WorkspaceID != uuid.Nil {
		preds = append(preds, sq.I("spans.env_id").Eq(opt.Filter.WorkspaceID))
	}
	if len(opt.Filter.AppID) > 0 {
		preds = append(preds, sq.I("spans.app_id").In(opt.Filter.AppID))
	}
	if len(opt.Filter.FunctionID) > 0 {
		preds = append(preds, sq.I("spans.function_id").In(opt.Filter.FunctionID))
	}
	if len(opt.Filter.AppName) > 0 {
		preds = append(preds, sq.I("run_apps.name").In(opt.Filter.AppName))
	}
	if len(opt.Filter.FunctionSlug) > 0 {
		preds = append(preds, h.RunFunctionSlugExpr().In(opt.Filter.FunctionSlug))
	}
	if len(opt.Filter.EventID) > 0 {
		eventIDs := make([]string, len(opt.Filter.EventID))
		for i, id := range opt.Filter.EventID {
			eventIDs[i] = id.String()
		}
		preds = append(preds, h.EventIDsContain(eventIDs))
	}
	if opt.Filter.IsDeferred != nil {
		if *opt.Filter.IsDeferred {
			preds = append(preds, sq.I("spans.is_deferred").IsTrue())
		} else {
			preds = append(preds, sq.I("spans.is_deferred").IsNull())
		}
	}
	if opt.Filter.TimeField != enums.TraceRunTimeEndedAt {
		preds = append(preds, sq.I("spans.start_time").Gte(opt.Filter.From.UTC()))
	}

	return preds
}

func spanRunGroupByCols() []interface{} {
	return []interface{}{
		"spans.run_id",
		"spans.dynamic_span_id",
		"spans.account_id",
		"spans.env_id",
		"spans.app_id",
		"spans.function_id",
		"spans.trace_id",
	}
}

func spanRunsWithMetadata(q *sq.SelectDataset) *sq.SelectDataset {
	return q.
		LeftJoin(
			sq.T("apps").As("run_apps"),
			sq.On(sq.I("run_apps.id").Eq(sq.I("spans.app_id"))),
		).
		LeftJoin(
			sq.T("functions").As("run_functions"),
			sq.On(sq.I("run_functions.id").Eq(sq.I("spans.function_id"))),
		)
}

func spanRunRootQuery(opt cqrs.GetTraceRunOpt, h driverhelp.DialectHelpers) *sq.SelectDataset {
	q := sq.Dialect(h.GoquDialect()).From("spans")
	if len(opt.Filter.AppName) > 0 {
		return spanRunsWithMetadata(q)
	}
	return q
}

func spanRunAggregatePredicates(opt cqrs.GetTraceRunOpt, cursor *cqrs.TracePageCursor) []sq.Expression {
	fieldName := "start_time"
	aggregate := sq.L("MIN(spans.start_time)")
	preds := []sq.Expression{}
	if opt.Filter.TimeField == enums.TraceRunTimeEndedAt {
		fieldName = "end_time"
		aggregate = sq.L("MAX(spans.end_time)")
		//
		// UTC preserves the SQLite timestamp ordering described in spanRunRootPredicates.
		preds = append(preds,
			aggregate.Gte(opt.Filter.From.UTC()),
			aggregate.Lte(opt.Filter.Until.UTC()),
		)
	}
	if cursor == nil {
		return preds
	}
	fieldCursor := cursor.Find(fieldName)
	if fieldCursor == nil {
		return preds
	}

	cursorTime := spanRunCursorTime(fieldCursor)
	direction := enums.TraceRunOrderDesc
	for _, order := range opt.Order {
		if (fieldName == "end_time" && order.Field == enums.TraceRunTimeEndedAt) ||
			(fieldName == "start_time" && order.Field != enums.TraceRunTimeEndedAt) {
			direction = order.Direction
			break
		}
	}
	var after sq.Expression
	if direction == enums.TraceRunOrderAsc {
		after = aggregate.Gt(cursorTime)
	} else {
		after = aggregate.Lt(cursorTime)
	}
	if cursor.ID != "" {
		after = sq.Or(
			after,
			sq.And(aggregate.Eq(cursorTime), sq.C("run_id").Gt(cursor.ID)),
		)
	}
	return append(preds, after)
}

// ended_at and CEL depend on data outside the root span.
func canPushDownRootPage(opt cqrs.GetTraceRunOpt) bool {
	if opt.Filter.CEL != "" {
		return false
	}
	if opt.Filter.TimeField == enums.TraceRunTimeEndedAt {
		return false
	}
	for _, o := range opt.Order {
		switch o.Field {
		case enums.TraceRunTimeQueuedAt, enums.TraceRunTimeStartedAt:
			// ignore and fall through
		default:
			return false
		}
	}
	return true
}

// Status filters use final run status, not any matching span row.
func spanRunFinalStatusPredicates(opt cqrs.GetTraceRunOpt) []sq.Expression {
	if len(opt.Filter.Status) == 0 {
		return nil
	}
	statusStrings := make([]string, 0, len(opt.Filter.Status)*2)
	includeMissing := false
	for _, s := range opt.Filter.Status {
		switch s {
		case enums.RunStatusScheduled:
			statusStrings = append(statusStrings, enums.StepStatusScheduled.String(), enums.StepStatusQueued.String())
		case enums.RunStatusRunning:
			statusStrings = append(statusStrings,
				enums.StepStatusUnknown.String(),
				enums.StepStatusRunning.String(),
				enums.StepStatusWaiting.String(),
				enums.StepStatusSleeping.String(),
				enums.StepStatusInvoking.String(),
			)
			includeMissing = true
		case enums.RunStatusCompleted:
			statusStrings = append(statusStrings, enums.StepStatusCompleted.String())
		case enums.RunStatusFailed, enums.RunStatusOverflowed:
			statusStrings = append(statusStrings, enums.StepStatusFailed.String(), enums.StepStatusErrored.String())
		case enums.RunStatusCancelled:
			statusStrings = append(statusStrings, enums.StepStatusCancelled.String(), enums.StepStatusTimedOut.String())
		case enums.RunStatusSkipped:
			statusStrings = append(statusStrings, enums.StepStatusSkipped.String())
		}
	}
	statusExpr := sq.L(`(SELECT s2.status FROM spans s2
			WHERE s2.run_id = spans.run_id AND s2.dynamic_span_id = spans.dynamic_span_id
			ORDER BY s2.end_time DESC NULLS LAST, s2.span_id DESC LIMIT 1)`)
	predicate := sq.Expression(statusExpr.In(statusStrings))
	if includeMissing {
		predicate = sq.Or(statusExpr.IsNull(), predicate)
	}
	return []sq.Expression{predicate}
}

// queued_at and started_at both map to root start_time.
func spanRunRootOrder(opt cqrs.GetTraceRunOpt) []sqexp.OrderedExpression {
	order := make([]sqexp.OrderedExpression, 0, len(opt.Order)+1)
	for _, o := range opt.Order {
		if o.Direction == enums.TraceRunOrderAsc {
			order = append(order, sq.C("start_time").Asc())
		} else {
			order = append(order, sq.C("start_time").Desc())
		}
	}
	if len(order) == 0 {
		order = append(order, sq.C("start_time").Desc())
	}
	order = append(order, sq.C("run_id").Asc())
	return order
}

type spanRunRow struct {
	RunID         string
	DynamicSpanID string
	AccountID     string
	EnvID         string
	AppID         string
	FunctionID    string
	TraceID       string
	StartTime     string
	EndTime       *string
	Status        *string
	IsDeferred    sql.NullBool
	Attributes    *string
	EventIDs      *string
	AppName       *string
	FunctionSlug  *string
	FunctionName  *string
}

func scanSpanRunRow(rows *sql.Rows) (spanRunRow, error) {
	var row spanRunRow
	err := rows.Scan(
		&row.RunID,
		&row.DynamicSpanID,
		&row.AccountID,
		&row.EnvID,
		&row.AppID,
		&row.FunctionID,
		&row.TraceID,
		&row.StartTime,
		&row.EndTime,
		&row.Status,
		&row.IsDeferred,
		&row.Attributes,
		&row.EventIDs,
		&row.AppName,
		&row.FunctionSlug,
		&row.FunctionName,
	)
	return row, err
}

func spanRunTimeCursor(field string, timestamp time.Time) cqrs.TraceCursor {
	return cqrs.TraceCursor{
		Field: field, Value: timestamp.UnixMicro(),
		NanosecondRemainder: int64(timestamp.Nanosecond()) % int64(time.Microsecond),
	}
}

// spanRunCursorTime decodes a client-supplied cursor. The nanosecond remainder
// is only meaningful in [0, 1000); anything else is ignored so a crafted cursor
// cannot move the page boundary by more than the sub-microsecond remainder.
func spanRunCursorTime(cursor *cqrs.TraceCursor) time.Time {
	ns := cursor.NanosecondRemainder
	if ns < 0 || ns >= int64(time.Microsecond) {
		ns = 0
	}
	return time.UnixMicro(cursor.Value).Add(time.Duration(ns)).UTC()
}

func convertSpanRunRow(
	ctx context.Context,
	row spanRunRow,
	cursorLayout *cqrs.TracePageCursor,
	h driverhelp.DialectHelpers,
) (*cqrs.TraceRun, bool) {
	l := logger.StdlibLogger(ctx)

	startTime, err := h.ParseTime(row.StartTime)
	if err != nil {
		l.Debug("invalid start_time", "start_time", row.StartTime, "error", err)
		return nil, false
	}
	var endTime *time.Time
	if row.EndTime != nil && *row.EndTime != "" {
		if t, err := h.ParseTime(*row.EndTime); err == nil {
			endTime = &t
		}
	}

	accountUUID, err := uuid.Parse(row.AccountID)
	if err != nil {
		l.Debug("invalid account ID", "account_id", row.AccountID, "error", err)
		return nil, false
	}
	workspaceUUID, err := uuid.Parse(row.EnvID)
	if err != nil {
		l.Debug("invalid workspace ID", "env_id", row.EnvID, "error", err)
		return nil, false
	}
	appUUID, err := uuid.Parse(row.AppID)
	if err != nil {
		l.Debug("invalid app ID", "app_id", row.AppID, "error", err)
		return nil, false
	}
	functionUUID, err := uuid.Parse(row.FunctionID)
	if err != nil {
		l.Debug("invalid function ID", "function_id", row.FunctionID, "error", err)
		return nil, false
	}

	status := enums.RunStatusRunning
	if row.Status != nil && *row.Status != "" {
		if stepStatus, err := enums.StepStatusString(*row.Status); err == nil && stepStatus != enums.StepStatusUnknown {
			status = enums.StepStatusToRunStatus(stepStatus)
		}
	}

	triggerIDs := h.ParseEventIDs(row.EventIDs)

	var duration time.Duration
	if endTime != nil {
		duration = endTime.Sub(startTime)
	}

	var cursor string
	if cursorLayout != nil {
		c := &cqrs.TracePageCursor{
			ID:      row.RunID,
			Cursors: map[string]cqrs.TraceCursor{},
		}
		for field := range cursorLayout.Cursors {
			switch field {
			case "start_time":
				c.Cursors[field] = spanRunTimeCursor(field, startTime)
			case "end_time":
				if endTime != nil {
					c.Cursors[field] = spanRunTimeCursor(field, *endTime)
				}
			}
		}
		if encoded, err := c.Encode(); err == nil {
			cursor = encoded
		}
	}

	traceRun := &cqrs.TraceRun{
		AccountID:   accountUUID,
		WorkspaceID: workspaceUUID,
		AppID:       appUUID,
		FunctionID:  functionUUID,
		TraceID:     row.TraceID,
		RunID:       row.RunID,
		QueuedAt:    startTime,
		StartedAt:   startTime,
		Duration:    duration,
		Status:      status,
		IsDeferred:  row.IsDeferred.Valid && row.IsDeferred.Bool,
		Cursor:      cursor,
		TriggerIDs:  triggerIDs,
	}
	if row.AppName != nil {
		traceRun.AppName = *row.AppName
	}
	if row.FunctionSlug != nil {
		traceRun.FunctionSlug = *row.FunctionSlug
	}
	if row.FunctionName != nil {
		traceRun.FunctionName = *row.FunctionName
	}
	attrs := decodeSpanAttributes(row.Attributes)
	if reason, ok := stringAttribute(attrs, meta.Attrs.SkipReason.Key()); ok {
		if parsed, err := enums.SkipReasonString(reason); err == nil {
			traceRun.SkipReason = &parsed
		}
	}
	if batchID, ok := stringAttribute(attrs, meta.Attrs.BatchID.Key()); ok {
		if parsed, err := ulid.Parse(batchID); err == nil {
			traceRun.BatchID = &parsed
			traceRun.IsBatch = true
		}
	}
	if cron, ok := stringAttribute(attrs, meta.Attrs.CronSchedule.Key()); ok {
		traceRun.CronSchedule = &cron
	}
	if slug, ok := stringAttribute(attrs, meta.Attrs.DeferParentFnSlug.Key()); ok {
		traceRun.DeferParentFunctionSlug = slug
	}

	if endTime != nil {
		traceRun.EndedAt = *endTime
	}

	return traceRun, true
}

// convertSpanRunRows converts database rows to TraceRun structs
func (w wrapper) convertSpanRunRows(
	ctx context.Context,
	rows *sql.Rows,
	cursorLayout *cqrs.TracePageCursor,
	h driverhelp.DialectHelpers,
	itemLimit uint,
) ([]*cqrs.TraceRun, error) {
	res := []*cqrs.TraceRun{}
	var count uint

	for rows.Next() {
		row, err := scanSpanRunRow(rows)
		if err != nil {
			return nil, err
		}

		traceRun, ok := convertSpanRunRow(ctx, row, cursorLayout, h)
		if !ok {
			continue
		}

		res = append(res, traceRun)
		count++

		// We have filled a page's worth of requests, so break
		if itemLimit > 0 && count >= itemLimit {
			break
		}
	}

	return res, nil
}

// newSpanRunsQueryBuilder creates a query builder for span-based runs Similar
// to newRunsQueryBuilder but adapted for spans table structure
func newSpanRunsQueryBuilder(ctx context.Context, opt cqrs.GetTraceRunOpt) *runsQueryBuilder {
	l := logger.StdlibLogger(ctx)

	// filters
	filter := []sq.Expression{}
	//
	// debug runs are a special kind of run that should not be included in the main runs list
	filter = append(filter, sq.I("spans.debug_run_id").IsNull())
	if opt.Filter.AccountID != uuid.Nil {
		filter = append(filter, sq.I("spans.account_id").Eq(opt.Filter.AccountID))
	}
	if opt.Filter.WorkspaceID != uuid.Nil {
		filter = append(filter, sq.I("spans.env_id").Eq(opt.Filter.WorkspaceID))
	}
	if len(opt.Filter.AppID) > 0 {
		filter = append(filter, sq.I("spans.app_id").In(opt.Filter.AppID))
	}
	if len(opt.Filter.FunctionID) > 0 {
		filter = append(filter, sq.I("spans.function_id").In(opt.Filter.FunctionID))
	}
	// Status filters use final run status; this only excludes skipped span rows.
	// Replay selection may opt into skipped runs; ordinary run lists omit them.
	// status is nullable in spans, so we must also accept NULL.
	if !opt.IncludeSkipped {
		filter = append(filter, sq.Or(
			sq.I("spans.status").IsNull(),
			sq.I("spans.status").Neq(enums.RunStatusSkipped.String()),
		))
	}

	// cursor
	resCursorLayout := &cqrs.TracePageCursor{
		Cursors: map[string]cqrs.TraceCursor{},
	}

	// decode request cursor if there's one
	var reqCursor *cqrs.TracePageCursor
	if len(opt.Cursor) > 0 {
		reqCursor = &cqrs.TracePageCursor{Cursors: map[string]cqrs.TraceCursor{}}
		if err := reqCursor.Decode(opt.Cursor); err != nil {
			l.Debug("cursor decode failed", "error", err)
			reqCursor = nil
		}
	}

	// orders
	order := []sqexp.OrderedExpression{}
	for _, o := range opt.Order {
		// Map enum field names to column names
		var field string
		switch o.Field {
		case enums.TraceRunTimeQueuedAt, enums.TraceRunTimeStartedAt:
			field = "start_time"
		case enums.TraceRunTimeEndedAt:
			field = "end_time"
		default:
			field = "start_time"
		}

		resCursorLayout.Add(field)

		switch o.Direction {
		case enums.TraceRunOrderAsc:
			order = append(order, sq.C(field).Asc())
		case enums.TraceRunOrderDesc:
			order = append(order, sq.C(field).Desc())
		}
	}

	// Always add run_id as final sort field for stable pagination
	order = append(order, sq.C("run_id").Asc())
	resCursorLayout.Add("run_id")

	// cursor-based pagination filter
	var cursorPred []sq.Expression
	if reqCursor != nil {
		cursorFilters := []sq.Expression{}
		for i, o := range opt.Order {
			// Map field names same as above
			var field string
			switch o.Field {
			case enums.TraceRunTimeQueuedAt, enums.TraceRunTimeStartedAt:
				field = "start_time"
			case enums.TraceRunTimeEndedAt:
				field = "end_time"
			default:
				field = "start_time"
			}

			if cursor := reqCursor.Find(field); cursor != nil {
				// Build cursor condition for this field
				cursorTime := spanRunCursorTime(cursor)
				var baseCondition sq.Expression
				if o.Direction == enums.TraceRunOrderAsc {
					baseCondition = sq.C(field).Gt(cursorTime)
				} else {
					baseCondition = sq.C(field).Lt(cursorTime)
				}

				// Build compound condition for tie-breaking
				equalityConditions := []sq.Expression{sq.C(field).Eq(cursorTime)}

				// Add conditions for all subsequent fields in sort order
				for j := i + 1; j < len(opt.Order); j++ {
					var nextField string
					switch opt.Order[j].Field {
					case enums.TraceRunTimeQueuedAt, enums.TraceRunTimeStartedAt:
						nextField = "start_time"
					case enums.TraceRunTimeEndedAt:
						nextField = "end_time"
					default:
						nextField = "start_time"
					}

					if nextCursor := reqCursor.Find(nextField); nextCursor != nil {
						nextCursorTime := spanRunCursorTime(nextCursor)
						if opt.Order[j].Direction == enums.TraceRunOrderAsc {
							equalityConditions = append(equalityConditions, sq.C(nextField).Gt(nextCursorTime))
						} else {
							equalityConditions = append(equalityConditions, sq.C(nextField).Lt(nextCursorTime))
						}
					}
				}

				// Add run_id tie-breaker
				if reqCursor.ID != "" {
					equalityConditions = append(equalityConditions, sq.C("run_id").Gt(reqCursor.ID))
				}

				// Combine: (field > cursor_value) OR (field = cursor_value AND next_conditions)
				tieBreakingCondition := sq.And(equalityConditions...)
				cursorFilters = append(cursorFilters, sq.Or(baseCondition, tieBreakingCondition))
			}
		}

		if len(cursorFilters) > 0 {
			cursorPred = []sq.Expression{sq.Or(cursorFilters...)}
		}
	}

	return &runsQueryBuilder{
		filter:       filter,
		order:        order,
		cursor:       reqCursor,
		cursorLayout: resCursorLayout,
		cursorPred:   cursorPred,
	}
}

// needsEventJoin checks if CEL expression references event.* fields
func needsEventJoin(cel string) bool {
	return strings.Contains(cel, "event.")
}
