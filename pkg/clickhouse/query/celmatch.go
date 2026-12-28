package query

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/expressions"
	"github.com/inngest/inngest/pkg/run"
)

// The SQL that pkg/clickhouse/insights' CELEventFilters / CELOutputFilters /
// CELEventTableFilters build from a CEL expression is only a superset
// prefilter: inngest/expr's tree (which it's converted from) can't represent
// every expression, so any predicate that can't be converted soundly is left
// unconstrained. Like pkg/cqrs/manager and pkg/duckdb/query, every candidate
// row is re-checked in Go, and since that breaks LIMIT pushdown, candidates
// are fetched in keyset-paginated batches until the requested page is full or
// the rows run out.

// celCandidateBatch is how many candidate rows a CEL-filtered query fetches
// per round trip for a page of items: a few pages' worth (so a selective
// post-filter doesn't take a round trip per page), but at least
// celMinCandidateBatch.
func celCandidateBatch(items uint) uint {
	if celCandidateBatchOverride > 0 {
		return celCandidateBatchOverride
	}
	return max(items*4, celMinCandidateBatch)
}

const celMinCandidateBatch = 256

var celCandidateBatchOverride uint

// runCELMatcher re-checks a run candidate the same way pkg/cqrs/manager's
// getTraceRunsFromTable does, with the same evaluator (and the same "an
// evaluation error is a non-match" rule) as
// ExpressionHandler.MatchEventExpressions/MatchOutputExpressions:
//
//   - every expression in EventExprList is evaluated with only event bound,
//     and the run matches when some single triggering event satisfies all of
//     them (the manager's GetEventsByExpressions + HasEventIDs), so a run
//     with no triggering event (e.g. a cron run) never matches.
//   - every expression in OutputExprList is evaluated with only output/
//     error bound, and a run with no output yet never matches.
//
// An expression mixing event.* and output.* lands in both lists, so like
// the manager, event.name == "x" || output.ok == true needs both a
// triggering event named "x" and a true output.ok (each half sees the other
// namespace as null), and a mixed && never matches.
type runCELMatcher struct {
	eventEvals, outputEvals []expressions.BooleanEvaluator
}

// newRunCELMatcher returns nil when h has nothing to match.
func newRunCELMatcher(ctx context.Context, h *run.ExpressionHandler) (*runCELMatcher, error) {
	if !h.HasFilters() {
		return nil, nil
	}
	m := &runCELMatcher{}
	var err error
	if m.eventEvals, err = newCELEvaluators(ctx, h.EventExprList); err != nil {
		return nil, err
	}
	if m.outputEvals, err = newCELEvaluators(ctx, h.OutputExprList); err != nil {
		return nil, err
	}
	return m, nil
}

func newCELEvaluators(ctx context.Context, exprs []string) ([]expressions.BooleanEvaluator, error) {
	out := make([]expressions.BooleanEvaluator, 0, len(exprs))
	for _, e := range exprs {
		eval, err := expressions.NewBooleanEvaluator(ctx, e)
		if err != nil {
			return nil, fmt.Errorf("chquery: initializing CEL evaluator for %q: %w", e, err)
		}
		out = append(out, eval)
	}
	return out, nil
}

// match reports whether a run with the given inputs (runs.inputs Array(String),
// each element a raw JSON-encoded triggering event) and output/error (runs'
// output and error columns) passes every expression.
func (m *runCELMatcher) match(ctx context.Context, inputs []string, out runOutput) (bool, error) {
	if len(m.outputEvals) > 0 {
		if len(out.data) == 0 && len(out.err) == 0 {
			return false, nil
		}
		// A column that's NULL (or not JSON) binds nothing, so output.*/
		// error.* see nothing, same as the SQL scope's paths into it would.
		vars := map[string]any{}
		for name, raw := range map[string][]byte{"output": out.data, "error": out.err} {
			var v any
			if len(raw) > 0 && json.Unmarshal(raw, &v) == nil {
				vars[name] = v
			}
		}
		if !matchAll(ctx, m.outputEvals, vars) {
			return false, nil
		}
	}

	if len(m.eventEvals) == 0 {
		return true, nil
	}
	for _, raw := range inputs {
		var evt event.Event
		if err := json.Unmarshal([]byte(raw), &evt); err != nil {
			continue
		}
		if matchAll(ctx, m.eventEvals, map[string]any{"event": evt.Map()}) {
			return true, nil
		}
	}
	return false, nil
}

func matchAll(ctx context.Context, evals []expressions.BooleanEvaluator, vars map[string]any) bool {
	data := expressions.NewData(vars)
	for _, eval := range evals {
		ok, err := eval.Evaluate(ctx, data)
		if err != nil || !ok {
			return false
		}
	}
	return true
}
